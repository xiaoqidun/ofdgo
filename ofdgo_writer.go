// Copyright 2025-2026 肖其顿 (XIAO QI DUN)
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package ofdgo

import (
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"compress/flate"
	"context"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"math"
	"os"
	"path"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"weak"

	"github.com/emmansun/gmsm/sm4"
	basefile "github.com/xiaoqidun/ofdgo/internal/base/file"
)

// editorSnapshotArchiveLimit 限制编辑器常驻的快照压缩包字节数
const editorSnapshotArchiveLimit = 32 << 20

// editorSnapshotChunkSize 指定快照压缩数据的分块大小
const editorSnapshotChunkSize = 256 << 10

// editorOwnedTemplatePrefix 标记新建文档中由内部托管的模板页资源前缀
const editorOwnedTemplatePrefix = "TemplatePage|"

// editorStreamPageBufferLimit 限制流式写出页面XML时复用的单页缓冲上限
const editorStreamPageBufferLimit = 4 << 20

// ofdParallelPageMinCount 定义启用并行页XML编码与Deflate流水线的最小页数阈值
const ofdParallelPageMinCount = 4

// ofdParallelPageMaxWorkers 定义并行页XML编码与Deflate流水线的最大工作协程数
const ofdParallelPageMaxWorkers = 8

// ofdParallelPageMemBudget 定义并行页编码与暂存累计允许驻留堆内存的上限
const ofdParallelPageMemBudget = 64 << 20

// ofdTwoDigitTable 预存00至99两位十进制数字表用于无除法小数展开
const ofdTwoDigitTable = "00010203040506070809101112131415161718192021222324252627282930313233343536373839404142434445464748495051525354555657585960616263646566676869707172737475767778798081828384858687888990919293949596979899"

// ofdPow10Table 预存10^0至10^15精确双精度幂表用于无分配快速十进制浮点解析
var ofdPow10Table = [16]float64{
	1e0, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7,
	1e8, 1e9, 1e10, 1e11, 1e12, 1e13, 1e14, 1e15,
}

// defaultDeflaterPool 复用默认压缩级别的Deflate压缩器，消除并发页写出反复初始化哈希表与窗口的堆分配
var defaultDeflaterPool = sync.Pool{
	New: func() any {
		w, _ := flate.NewWriter(io.Discard, flate.DefaultCompression)
		return w
	},
}

// ofdXMLAttrSafe 标记可直接整段写出而无需XML转义的ASCII安全字节
var ofdXMLAttrSafe = func() [256]uint8 {
	var table [256]uint8
	for i := 0x20; i < 0x80; i++ {
		table[i] = 1
	}
	table['&'] = 0
	table['<'] = 0
	table['>'] = 0
	table['"'] = 0
	table['\''] = 0
	return table
}()

// ErrSaveTarget 表示编辑器尚未绑定保存目标
var ErrSaveTarget = errors.New("save target is not set")

// ErrSaveConflict 表示保存目标在打开或最近保存后被其他操作修改
var ErrSaveConflict = basefile.ErrChanged

// ErrSaveBusy 表示保存目标已有其他写入事务
var ErrSaveBusy = basefile.ErrBusy

// outputBufWriterPool 复用256KiB输出缓冲写入器，归还前重置为io.Discard防止滞留底层流引用
var outputBufWriterPool = sync.Pool{
	New: func() any {
		return bufio.NewWriterSize(io.Discard, 256<<10)
	},
}

// ofdXMLPool 复用XML编码器及其内部缓冲区与属性切片
var ofdXMLPool = sync.Pool{
	New: func() any {
		x := &ofdXML{attrs: make(ofdAttrs, 0, 24)}
		x.ownedBuf.Grow(4096)
		return x
	},
}

// Output 创建完整文档的输出事务，可用于文件或远程存储
// 实现需支持并发调用Begin，按目标协调并发写入并校验版本冲突
// Begin失败时由实现释放资源；事务持有ctx，提交前应检查取消状态
type Output interface {
	Begin(ctx context.Context) (WriteTransaction, error)
}

// WriteTransaction 暂存文档并提交完整内容，不直接覆盖已提交版本
// Commit成功后释放资源并更新目标版本；失败时不得自动重试提交
// Abort释放未提交资源且可重复调用，不撤销已提交内容
// 远程提交结果不确定时，由实现返回可识别错误并重新确认目标版本
type WriteTransaction interface {
	io.Writer
	Commit() error
	Abort() error
}

// fileOutput 使用本地文件事务保存文档
type fileOutput struct {
	target *basefile.Target
}

// editorSnapshotArchive 复用独立压缩包，超预算时仅在已有快照存活期间共享
type editorSnapshotArchive struct {
	files    []*zip.File
	archive  weak.Pointer[zip.Reader]
	retained *renderCache[int, *zip.Reader]
}

// snapshotTempHandle 管理溢出快照临时文件的并发读取、可选一次性密流加解密与原子防双关清理
type snapshotTempHandle struct {
	closed atomic.Bool
	mu     sync.RWMutex
	file   *os.File
	name   string
	key    []byte
	nonce  [8]byte
	block  cipher.Block
}

// snapshotReaderAt 封装快照随机读取器作为ZIP条目共同持有的底层ReaderAt对象
type snapshotReaderAt struct {
	buf *editorSnapshotBuffer
}

// editorSnapshotBuffer 分块保存压缩数据，超预算时自动溢出至临时文件并支持并发随机读取
type editorSnapshotBuffer struct {
	chunks       [][]byte
	size         int64
	spillLimit   int64
	encryptSpill bool
	temp         *snapshotTempHandle
	err          error
}

// editorProgress 编辑与保存阶段的进度回调，nil表示不回报进度
type editorProgress func(stage string, completed, total int) error

// ofdCountingWriter 记录实际输出字节数
type ofdCountingWriter struct {
	writer io.Writer
	count  int64
}

// ofdXML 使用标准ofd命名空间写出XML
type ofdXML struct {
	w           io.Writer
	buf         *bytes.Buffer
	ownedBuf    bytes.Buffer
	direct      bool
	references  *editorReferenceScan
	glyphRemaps map[string]map[uint16]uint16
	ctx         context.Context
	attrs       ofdAttrs
	ctxOps      uint32
	err         error
}

// ofdAttrs OFD节点属性
type ofdAttrs []xml.Attr

// editorResourceSelection 保存单次输出中同一编辑快照的资源筛选结果
type editorResourceSelection struct {
	owner         *Editor
	fonts, images []editorResource
	spaces        []ColorSpace
	files         map[string]bool
	extra         map[string][]byte
}

// ofdParallelPageResult 保存单页并行XML编码、引用扫描与Deflate预压缩结果
type ofdParallelPageResult struct {
	name   string
	staged *editorStagedPage
	scan   *editorReferenceScan
	err    error
}

// acquireDefaultDeflater 从对象池借用默认级别Deflate压缩器并重置输出目标
// 入参: writer 目标输出流
// 返回: *flate.Writer 压缩器
func acquireDefaultDeflater(writer io.Writer) *flate.Writer {
	w := defaultDeflaterPool.Get().(*flate.Writer)
	w.Reset(writer)
	return w
}

// releaseDefaultDeflater 清空输出引用并将默认级别Deflate压缩器归还对象池
// 入参: w 待归还压缩器
func releaseDefaultDeflater(w *flate.Writer) {
	if w == nil {
		return
	}
	w.Reset(io.Discard)
	defaultDeflaterPool.Put(w)
}

// NewFileOutput 创建本地保存目标并记录当前文件状态，不创建或修改文件
// 同一目标应复用返回值，以便后续保存检测外部修改
// 替换前比较文件标识、大小和修改时间，不提供跨进程排他锁
// 入参: name 文件路径
// 返回: Output 保存目标, error 路径或文件状态错误
func NewFileOutput(name string) (Output, error) {
	target, err := basefile.NewTarget(name)
	if err != nil {
		return nil, err
	}
	return &fileOutput{target: target}, nil
}

// isMemoryOutputWriter 判断目标输出流剥离计数与取消包装后是否为纯内存或已缓冲写入器
// 入参: writer 目标输出流
// 返回: bool 是否无需额外包装256KiB缓冲
func isMemoryOutputWriter(writer io.Writer) bool {
	for {
		switch w := writer.(type) {
		case *bufio.Writer, *bytes.Buffer:
			return true
		case *ofdCountingWriter:
			writer = w.writer
		case convertWriter:
			writer = w.writer
		case *convertWriter:
			writer = w.writer
		default:
			return writer == io.Discard
		}
	}
}

// wrapBufferedOutput 为非缓冲输出流包装256KiB写入缓冲，降低小块写入系统调用
// 入参: writer 目标输出流
// 返回: io.Writer 包装后输出流, *bufio.Writer 需在结束时冲刷的缓冲写入器
func wrapBufferedOutput(writer io.Writer) (io.Writer, *bufio.Writer) {
	if isMemoryOutputWriter(writer) {
		return writer, nil
	}
	bw := bufio.NewWriterSize(writer, 256<<10)
	return bw, bw
}

// acquireBufferedOutput 从对象池借用256KiB输出缓冲写入器，纯内存或已缓冲流直接透传
// 入参: writer 目标输出流
// 返回: io.Writer 包装后输出流, *bufio.Writer 待冲刷与归还的缓冲写入器
func acquireBufferedOutput(writer io.Writer) (io.Writer, *bufio.Writer) {
	if isMemoryOutputWriter(writer) {
		return writer, nil
	}
	bw := outputBufWriterPool.Get().(*bufio.Writer)
	bw.Reset(writer)
	return bw, bw
}

// releaseBufferedOutput 清除底层流引用并将缓冲写入器归还对象池
// 入参: bw 待归还缓冲写入器
func releaseBufferedOutput(bw *bufio.Writer) {
	if bw == nil {
		return
	}
	bw.Reset(io.Discard)
	outputBufWriterPool.Put(bw)
}

// acquireOFDXML 从对象池借用XML编码器，目标为*bytes.Buffer时直写以消除二次拷贝
// 入参: writer 输出流, withHeader 是否写入XML声明头
// 返回: *ofdXML 编码器
func acquireOFDXML(writer io.Writer, withHeader bool) *ofdXML {
	x := ofdXMLPool.Get().(*ofdXML)
	x.w = writer
	x.references = nil
	x.glyphRemaps = nil
	x.ctx = nil
	x.ctxOps = 0
	x.err = nil
	x.attrs = x.attrs[:0]
	if target, ok := writer.(*bytes.Buffer); ok {
		x.buf = target
		x.direct = true
		if target.Cap() < 4096 {
			target.Grow(4096)
		}
	} else {
		x.ownedBuf.Reset()
		if x.ownedBuf.Cap() < 4096 {
			x.ownedBuf.Grow(4096)
		}
		x.buf = &x.ownedBuf
		x.direct = false
	}
	if withHeader {
		x.buf.WriteString(xml.Header)
	}
	return x
}

// releaseOFDXML 清理引用并将XML编码器归还对象池
// 入参: x 待归还编码器
func releaseOFDXML(x *ofdXML) {
	if x == nil {
		return
	}
	x.w = nil
	x.buf = nil
	x.direct = false
	x.references = nil
	x.glyphRemaps = nil
	x.ctx = nil
	x.ctxOps = 0
	x.err = nil
	if cap(x.attrs) > 128 {
		x.attrs = nil
	} else {
		clear(x.attrs[:cap(x.attrs)])
		x.attrs = x.attrs[:0]
	}
	if x.ownedBuf.Cap() > 256<<10 {
		x.ownedBuf = bytes.Buffer{}
	} else {
		x.ownedBuf.Reset()
	}
	ofdXMLPool.Put(x)
}

// newOFDXML 创建XML编码器
// 入参: writer 输出流
// 返回: *ofdXML 编码器
func newOFDXML(writer io.Writer) *ofdXML {
	x := &ofdXML{w: writer}
	if target, ok := writer.(*bytes.Buffer); ok {
		x.buf = target
		x.direct = true
		if target.Cap() < 4096 {
			target.Grow(4096)
		}
	} else {
		x.ownedBuf.Grow(4096)
		x.buf = &x.ownedBuf
	}
	x.buf.WriteString(xml.Header)
	return x
}

// parseOwnedTemplateResource 解析托管模板页资源元数据
// 入参: resource 编辑器资源条目
// 返回: TemplatePage 模板定义, bool 是否为托管模板页
func parseOwnedTemplateResource(resource editorResource) (TemplatePage, bool) {
	if resource.draw != nil || !strings.HasPrefix(resource.drawSource, editorOwnedTemplatePrefix) {
		return TemplatePage{}, false
	}
	rest := strings.TrimPrefix(resource.drawSource, editorOwnedTemplatePrefix)
	parts := strings.SplitN(rest, "|", 3)
	if len(parts) != 3 || parts[0] == "" {
		return TemplatePage{}, false
	}
	return TemplatePage{ID: parts[0], ZOrder: parts[1], Name: parts[2], BaseLoc: "/" + resource.name}, true
}

// newSnapshotZipReader 用快照缓冲构造ZIP阅读器并将临时文件清理绑定至所有条目共享的ReaderAt
// 入参: data 快照缓冲
// 返回: *zip.Reader ZIP阅读器, error 打开错误
func newSnapshotZipReader(data *editorSnapshotBuffer) (*zip.Reader, error) {
	if data == nil {
		return nil, fmt.Errorf("snapshot buffer is nil")
	}
	ra := &snapshotReaderAt{buf: data}
	reader, err := zip.NewReader(ra, data.size)
	if err != nil {
		return nil, err
	}
	if data.temp != nil {
		runtime.AddCleanup(ra, cleanupSnapshotHandle, data.temp)
	}
	return reader, nil
}

// pruneReaderZip 按保留条件裁剪阅读器ZIP条目并同步刷新归档缓存标识与最大标识缓存
// 入参: r 目标阅读器, keep 保留条目判定函数
func pruneReaderZip(r *Reader, keep func(*zip.File) bool) {
	if r == nil || r.zip == nil {
		return
	}
	files := make([]*zip.File, 0, len(r.zip.File))
	for _, file := range r.zip.File {
		if keep(file) {
			files = append(files, file)
		}
	}
	r.zip = &zip.Reader{Comment: r.zip.Comment, File: files}
	r.archiveID = nextReaderArchiveID.Add(1)
	r.maxIDCache = &archiveMaxIDCache{}
	r.fileIndex = nil
	r.fileNames = nil
	r.archiveLower = nil
	r.pageHeaderCache = nil
	r.pageHeaders = nil
}

// cleanupSnapshotHandle 在最后一个持有共享ReaderAt的ZIP对象回收后原子关闭并删除临时文件
// 入参: handle 待清理的临时文件句柄
func cleanupSnapshotHandle(handle *snapshotTempHandle) {
	if handle != nil {
		_ = handle.Close()
	}
}

// encodeOFDXML 编码文档节点，用于保存和独立副本
// 入参: encode 节点写入方法
// 返回: []byte XML数据, error 错误信息
func encodeOFDXML(encode func(*ofdXML)) ([]byte, error) {
	return encodeOFDXMLContext(nil, encode)
}

// encodeOFDXMLContext 编码文档节点，失败时不返回部分数据
// 入参: ctx 取消Context，可为nil, encode 节点写入方法
// 返回: []byte XML数据, error 编码或取消错误
func encodeOFDXMLContext(ctx context.Context, encode func(*ofdXML)) ([]byte, error) {
	var data bytes.Buffer
	x := acquireOFDXML(&data, true)
	defer releaseOFDXML(x)
	x.ctx = ctx
	if !x.checkContext() {
		return nil, x.err
	}
	encode(x)
	if err := x.finish(); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

// shadingAttrs 编码轴向和径向渐变的共同属性
// 入参: mapType 映射方式, mapUnit 映射周期, extend 延伸方式, start 渐变起点, end 渐变终点
// 返回: ofdAttrs 属性集合
func shadingAttrs(mapType string, mapUnit float64, extend, start, end string) ofdAttrs {
	var attrs ofdAttrs
	attrs.add("MapType", mapType)
	attrs.number("MapUnit", mapUnit)
	attrs.add("Extend", extend)
	attrs.add("StartPoint", start)
	attrs.add("EndPoint", end)
	return attrs
}

// readerHasUncompactedFonts 判断阅读器是否由含未裁剪字体或待整理资源的编辑器快照产出
// 入参: reader 待检查阅读器
// 返回: bool 是否需要执行资源整理与字体裁剪
func readerHasUncompactedFonts(reader *Reader) bool {
	if reader == nil {
		return false
	}
	return reader.uncompactedFonts || reader.zip == nil && reader.encryptedSource() == nil && len(reader.files) != 0
}

// hasEmbeddedSessionFonts 判断当前会话资源列表是否包含内嵌字体文件
// 返回: bool 是否存在内嵌字体
func (e *Editor) hasEmbeddedSessionFonts() bool {
	for _, resource := range e.resources {
		if resource.font != nil && resource.font.FontFile != "" {
			return true
		}
	}
	return false
}

// Snapshot 创建独立编辑快照，完成后可与原编辑器并行使用
// 创建过程需与原实例串行，保留修订、附件清理状态及保存目标，不复制撤销记录和进度回调
// 保存目标与原实例共享，由输出实现协调并发事务及提交版本
// 原包压缩数据独立复制并在快照间复用，超预算数据随最后一个快照释放
// 自定义后端及字体文件系统仍由调用方提供，需支持并行读取
// 入参: ctx 取消Context
// 返回: *Editor 独立快照, error 准备或取消错误
func (e *Editor) Snapshot(ctx context.Context) (*Editor, error) {
	if err := e.EnsureComplete(ctx); err != nil {
		return nil, err
	}
	mayShrink := e.source == nil || !e.canSkipResourceCompaction(e.source.reader)
	reader, retiredTags, err := e.snapshotReader(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	next := &Reader{files: make(map[string][]byte, len(reader.files)), documentIndex: reader.documentIndex, selectedVersion: cloneEditorData(reader.selectedVersion), runtime: e.runtime, pdfDestinations: reader.pdfDestinations.clone(), uncompactedFonts: reader.uncompactedFonts, compatibility: e.compatibility}
	if reader.encryption != nil {
		next.encryption = newEncryptionState(cloneEditorData(reader.encryption.info), cloneEncryptionOptions(reader.encryption.options), nil)
		next.adoptEncryptionHold()
	}
	defer next.Close()
	if reader.zip != nil {
		next.zip, err = e.copySnapshotArchive(ctx, reader.zip)
		if err != nil {
			return nil, err
		}
	}
	for name, data := range reader.files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		next.files[name] = bytes.Clone(data)
	}
	if err := next.initRootContext(ctx); err != nil {
		return nil, err
	}
	snapshot, err := next.EditorContext(ctx)
	if err != nil {
		return nil, err
	}
	snapshot.revision, snapshot.serial, snapshot.saveTarget = e.revision, e.serial, e.saveTarget
	snapshot.backends, snapshot.fontDirs, snapshot.fontFS = e.backends, slices.Clone(e.fontDirs), slices.Clone(e.fontFS)
	hasMaterialized, err := snapshot.retainMaterializedFonts(ctx, e)
	if err != nil {
		return nil, err
	}
	snapshot.source.mayShrinkResources = mayShrink || hasMaterialized
	if e.source != nil {
		snapshot.source.retiredAttachments = maps.Clone(e.source.retiredAttachments)
		if len(retiredTags) != 0 {
			if snapshot.source.retiredAttachments == nil {
				snapshot.source.retiredAttachments = make(map[string]bool, len(retiredTags))
			}
			maps.Copy(snapshot.source.retiredAttachments, retiredTags)
		}
		snapshot.source.removedAttachments = maps.Clone(e.source.removedAttachments)
	}
	return snapshot, nil
}

// SetOutput 绑定保存目标，不读取或修改编辑内容，nil解除绑定
// 调用需与编辑操作串行，目标生命周期由调用方管理
// 入参: output 保存目标
func (e *Editor) SetOutput(output Output) {
	e.saveTarget = output
}

// Output 返回当前保存目标，未绑定时返回nil
// 返回: Output 保存目标
func (e *Editor) Output() Output {
	return e.saveTarget
}

// Save 将当前完整OFD文档写回已绑定目标，不改变编辑状态及撤销记录
// 调用需与编辑操作串行；后台保存应先创建Snapshot，成功后可继续编辑和保存
// 入参: ctx 取消Context, options 输出配置
// 返回: int64 输出字节数, error 保存错误
func (e *Editor) Save(ctx context.Context, options WriteOptions) (int64, error) {
	format, err := normalizeDocumentFormat(options.Format)
	if err != nil {
		return 0, err
	}
	if format != FormatOFD {
		return 0, fmt.Errorf("Save only supports OFD format; use SaveAs for %s", format)
	}
	return e.saveOutput(ctx, e.saveTarget, options)
}

// SaveAs 将完整文档另存为指定固定版式格式（OFD、PDF、XPS或OpenXPS），仅OFD格式成功后切换保存目标，不改变撤销记录
// 调用需与编辑操作串行，取消或失败时保持原目标
// 入参: ctx 取消Context, output 保存目标, options 输出配置
// 返回: int64 输出字节数, error 保存错误
func (e *Editor) SaveAs(ctx context.Context, output Output, options WriteOptions) (int64, error) {
	format, err := normalizeDocumentFormat(options.Format)
	if err != nil {
		return 0, err
	}
	n, err := e.saveOutput(ctx, output, options)
	if err == nil && format == FormatOFD {
		e.saveTarget = output
	}
	return n, err
}

// WriteTo 逐个条目写出OFD，不关闭调用方输出流，出错时应丢弃本次输出
// 新增资源仅写入实际引用的部分，静态轮廓字体按实际文字生成子集
// 原有字体在全包引用可确定时保留字形编号裁剪；编辑资源、复杂字体及无法确定的引用保持原样
// 制作软件统一为xiaoqidun/ofdgo，未修改的文档保留原制作软件及版本
// 重开子集文档后通过AddFont注册同源完整字体时，在安全兼容条件下自动合并升级，其余情况分配新字体引用
// 入参: writer 输出流
// 返回: int64 已写入字节数, error 错误信息
func (e *Editor) WriteTo(writer io.Writer) (int64, error) {
	if err := e.EnsureComplete(context.Background()); err != nil {
		return 0, err
	}
	if err := sameOutputFile(e.sourceFile, writer); err != nil {
		return 0, err
	}
	if e.encryption != nil {
		return e.writeEncrypted(writer)
	}
	return e.writePlaintext(writer)
}

// Reader 获取当前文档的独立内存快照，不进行ZIP压缩，后续修改不影响已有快照
// 优先以内存页面直挂避免全书XML预编码，返回的Reader可用于渲染、搜索和导出，二进制数据内部共享只读
// 失败时不返回部分结果，不改变当前编辑状态或撤销记录
// 入参: ctx 取消Context
// 返回: *Reader 阅读器, error 准备或取消错误
func (e *Editor) Reader(ctx context.Context) (*Reader, error) {
	return e.readerContext(ctx, nil)
}

// SyncPreviewReader 增量覆写指定脏页与新增资源至已有预览阅读器，仅重编脏页而不扫描全书usedResources
// 页面总数或页面标识顺序发生结构变化时返回错误，调用方应通过Reader重新创建快照
// 入参: ctx 取消Context, target 目标预览阅读器, dirtyPages 发生修改的零基页码列表
// 返回: error 同步、结构失配或取消错误
func (e *Editor) SyncPreviewReader(ctx context.Context, target *Reader, dirtyPages []int) error {
	if e == nil {
		return fmt.Errorf("editor is nil")
	}
	if target == nil || target.doc == nil {
		return fmt.Errorf("target reader is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(e.pages) != len(target.doc.Pages.Page) {
		return fmt.Errorf("preview reader page structure changed")
	}
	for i := range e.pages {
		if e.pages[i].ID != target.doc.Pages.Page[i].ID {
			return fmt.Errorf("preview reader page structure changed")
		}
	}
	seen := make(map[int]bool, len(dirtyPages))
	validDirty := make([]int, 0, len(dirtyPages))
	for _, idx := range dirtyPages {
		if idx < 0 || idx >= len(e.pages) {
			return fmt.Errorf("page index %d out of range", idx)
		}
		if seen[idx] {
			continue
		}
		seen[idx] = true
		validDirty = append(validDirty, idx)
	}
	if len(validDirty) > 0 && e.pendingImport != nil {
		if err := e.ensurePendingPagesContext(ctx, validDirty); err != nil {
			return err
		}
	}
	var baseSnap readerLiveSnapshot
	if prev := target.activeLiveSnapshot(); prev != nil {
		baseSnap = *prev
	} else {
		baseSnap = target.captureLiveSnapshot()
	}
	docResPath := target.ResPath("DocumentRes.xml")
	var nextFiles map[string][]byte
	var nextNames map[string]bool
	var nextReady map[string]bool
	var nextMemPages map[string]*PageContent
	ensureFiles := func() {
		if nextFiles == nil {
			nextFiles = maps.Clone(baseSnap.files)
			if nextFiles == nil {
				nextFiles = make(map[string][]byte)
			}
		}
		if nextNames == nil {
			nextNames = maps.Clone(target.ensureFileNames())
			if nextNames == nil {
				nextNames = make(map[string]bool)
			}
		}
	}
	ensureReady := func() {
		if nextReady == nil && baseSnap.pageReady != nil {
			nextReady = maps.Clone(baseSnap.pageReady)
		}
	}
	ensureMemPages := func() {
		if nextMemPages == nil {
			nextMemPages = maps.Clone(baseSnap.memPages)
			if nextMemPages == nil {
				nextMemPages = make(map[string]*PageContent)
			}
		}
	}
	type dirtyHeaderItem struct {
		path   string
		header PageContent
		source []byte
	}
	var dirtyHeaders []dirtyHeaderItem
	overwroteMemPage := false
	directMemoryOK := e.source == nil && len(e.origins) == 0 && len(e.removedPages) == 0 && len(e.writeGlyphRemaps) == 0
	for _, idx := range validDirty {
		if err := ctx.Err(); err != nil {
			return err
		}
		pageRef := target.doc.Pages.Page[idx]
		pagePath := cleanPackagePath(target.ResPath(pageRef.BaseLoc))
		page := e.pages[idx]
		useMemory := directMemoryOK
		if !useMemory && e.source != nil && e.source.pages[page.ID] == nil && len(e.origins) == 0 && len(e.removedPages) == 0 && len(e.writeGlyphRemaps) == 0 {
			useMemory = true
		}
		if useMemory {
			memPage, err := cloneMemoryPageContent(ctx, page)
			if err != nil {
				return err
			}
			ensureFiles()
			ensureMemPages()
			ensureReady()
			if baseSnap.memPages[pagePath] != nil {
				overwroteMemPage = true
			}
			delete(nextFiles, pagePath)
			nextNames[pagePath] = true
			nextMemPages[pagePath] = memPage
			if nextReady != nil {
				nextReady[pageRef.ID] = true
			}
			dirtyHeaders = append(dirtyHeaders, dirtyHeaderItem{
				path:   pagePath,
				header: PageContent{Area: memPage.Area, Template: slices.Clone(memPage.Template), PageRes: slices.Clone(memPage.PageRes)},
			})
			continue
		}
		var pageXML []byte
		var err error
		if e.source != nil {
			if srcPage := e.source.pages[page.ID]; srcPage != nil {
				if srcPage.original == nil {
					if err := e.loadSourcePageContext(ctx, idx); err != nil {
						return err
					}
					srcPage = e.source.pages[page.ID]
				}
				if err := e.ensureSourcePageXMLContext(ctx, idx); err != nil {
					return err
				}
				srcPage = e.source.pages[page.ID]
				pageXML, err = e.sourcePageXML(idx, srcPage)
			} else {
				pageXML, err = e.sourceNewPageXML(page)
			}
		} else {
			pageXML, err = e.sourceNewPageXML(page)
		}
		if err != nil {
			return err
		}
		if len(e.removedPages) != 0 && bytes.Contains(pageXML, []byte("PageID")) {
			pageXML, err = pruneCreatedPageReferences(ctx, pageXML, e.removedPages)
			if err != nil {
				return err
			}
		}
		ensureFiles()
		ensureReady()
		if baseSnap.memPages[pagePath] != nil {
			ensureMemPages()
			delete(nextMemPages, pagePath)
			overwroteMemPage = true
		}
		nextFiles[pagePath] = pageXML
		nextNames[pagePath] = true
		if nextReady != nil {
			nextReady[pageRef.ID] = true
		}
		dirtyHeaders = append(dirtyHeaders, dirtyHeaderItem{
			path:   pagePath,
			header: PageContent{Area: page.Area, Template: slices.Clone(page.Template), PageRes: slices.Clone(page.PageRes)},
			source: pageXML,
		})
	}
	var pendingFonts []*Font
	var pendingMedias []MultiMedia
	var pendingSpaces []*ColorSpace
	var pendingTemplates []TemplatePage
	var defPaths []string
	var writtenFiles []string
	defSeen := make(map[string]bool)
	addDefPath := func(loc string) {
		full := cleanPackagePath(target.ResPath(loc))
		if full == "" || full == "." || defSeen[full] {
			return
		}
		defSeen[full] = true
		defPaths = append(defPaths, loc)
	}
	overwroteRes := false
	for _, res := range e.resources {
		if err := ctx.Err(); err != nil {
			return err
		}
		clean := ""
		resFileChanged := false
		if res.name != "" {
			clean = cleanPackagePath(res.name)
			if res.data != nil {
				if prev, ok := baseSnap.files[clean]; !ok || (!sameByteSlice(prev, res.data) && !bytes.Equal(prev, res.data)) {
					ensureFiles()
					nextFiles[clean] = res.data
					nextNames[clean] = true
					writtenFiles = append(writtenFiles, clean)
					resFileChanged = true
					if ok {
						overwroteRes = true
					}
				}
			}
		}
		if tpl, ok := parseOwnedTemplateResource(res); ok {
			pendingTemplates = append(pendingTemplates, tpl)
		}
		if res.font != nil {
			f := *res.font
			if f.FontFile != "" {
				f.FontFile = target.resourceLocation(docResPath, "Res", f.FontFile)
			}
			if existing := baseSnap.fontCache[f.ID]; existing == nil || *existing != f {
				pendingFonts = append(pendingFonts, &f)
			}
		}
		if res.image != nil {
			mm := *res.image
			if mm.MediaFile != "" {
				if finalPath := target.resourceLocation(docResPath, "Res", mm.MediaFile); finalPath != "" {
					mm.MediaFile = finalPath
					if existing, ok := baseSnap.mediaCache[mm.ID]; !ok || existing != mm {
						pendingMedias = append(pendingMedias, mm)
					}
				}
			}
		}
		if res.space != nil {
			cs := *res.space
			if cs.Profile != "" {
				cs.Profile = target.resourceLocation(docResPath, "Res", cs.Profile)
			}
			if existing := baseSnap.colorSpaceCache[cs.ID]; existing == nil || existing.Profile != cs.Profile || existing.Type != cs.Type {
				pendingSpaces = append(pendingSpaces, &cs)
			}
		}
		if res.definition() != "" && clean != "" {
			fullPath := target.ResPath("/" + clean)
			if !baseSnap.resourcesRead[fullPath] || resFileChanged {
				addDefPath("/" + clean)
			}
		}
	}
	updateAnnotations := false
	var pendingAnnotations string
	if e.source != nil && e.source.reader != nil {
		pageLocs := make(map[string]bool, len(target.doc.Pages.Page))
		for _, p := range target.doc.Pages.Page {
			pageLocs[cleanPackagePath(target.ResPath(p.BaseLoc))] = true
		}
		srcChanged := false
		var srcChangedFiles map[string]bool
		for name, data := range e.source.reader.currentFiles() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if pageLocs[name] || name == "OFD.xml" || name == "Doc_0/Document.xml" || name == target.documentRoot {
				continue
			}
			if prev, ok := baseSnap.files[name]; ok && (sameByteSlice(prev, data) || bytes.Equal(prev, data)) {
				continue
			}
			ensureFiles()
			if _, existed := baseSnap.files[name]; existed {
				overwroteRes = true
			}
			nextFiles[name] = data
			nextNames[name] = true
			writtenFiles = append(writtenFiles, name)
			if srcChangedFiles == nil {
				srcChangedFiles = make(map[string]bool)
			}
			srcChangedFiles[name] = true
			srcChanged = true
		}
		if srcDoc := e.source.document; srcDoc != nil {
			for _, loc := range srcDoc.CommonData.DocumentRes {
				if !slices.Contains(target.doc.CommonData.DocumentRes, loc) {
					target.doc.CommonData.DocumentRes = append(target.doc.CommonData.DocumentRes, loc)
					addDefPath(loc)
				} else if srcChangedFiles[cleanPackagePath(target.ResPath(loc))] {
					addDefPath(loc)
					overwroteRes = true
				}
			}
			for _, loc := range srcDoc.CommonData.PublicRes {
				if !slices.Contains(target.doc.CommonData.PublicRes, loc) {
					target.doc.CommonData.PublicRes = append(target.doc.CommonData.PublicRes, loc)
					addDefPath(loc)
				} else if srcChangedFiles[cleanPackagePath(target.ResPath(loc))] {
					addDefPath(loc)
					overwroteRes = true
				}
			}
			if target.doc.Annotations != srcDoc.Annotations || (srcDoc.Annotations != "" && srcChanged) {
				updateAnnotations = true
				pendingAnnotations = srcDoc.Annotations
			}
		}
	}
	var pendingParsed []*parsedRes
	if len(defPaths) > 0 {
		parseFiles := baseSnap.files
		if nextFiles != nil {
			parseFiles = nextFiles
		}
		parseView := Reader{
			ofd:           target.ofd,
			zip:           target.zip,
			rootDir:       target.rootDir,
			documentIndex: target.documentIndex,
			documentRoot:  target.documentRoot,
			files:         parseFiles,
			fileIndex:     target.fileIndex,
			encrypted:     target.encryptedSource(),
			runtime:       target.runtime,
			compatibility: target.compatibility,
			archiveLower:  target.archiveLower,
			resFileCache:  make(map[string]*parsedRes, len(defPaths)),
		}
		for _, defPath := range defPaths {
			fullPath := target.ResPath(defPath)
			parsed, err := parseView.parseResFileContext(ctx, fullPath)
			if err != nil {
				return err
			}
			if parsed != nil {
				pendingParsed = append(pendingParsed, parsed)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	nextSnap := baseSnap
	snapChanged := false
	if len(pendingFonts) != 0 || len(pendingMedias) != 0 || len(pendingSpaces) != 0 || len(pendingParsed) != 0 {
		snapChanged = true
		nextByKind := cloneResourceFilesByKind(baseSnap.resourceFilesByKind)
		recordKind := func(kind, id string) {
			bucket := nextByKind[kind]
			if bucket == nil {
				bucket = make(map[string]string)
				nextByKind[kind] = bucket
			}
			bucket[id] = docResPath
		}
		if len(pendingFonts) != 0 || len(pendingParsed) != 0 {
			nextDocFonts := baseSnap.docFonts.clone()
			if nextDocFonts == nil {
				nextDocFonts = &resourceIndex[*Font]{}
			}
			nextFontCache := maps.Clone(baseSnap.fontCache)
			if nextFontCache == nil {
				nextFontCache = make(map[string]*Font, len(pendingFonts))
			}
			for _, f := range pendingFonts {
				nextDocFonts.put(f.ID, f)
				nextFontCache[f.ID] = f
				recordKind("Font", f.ID)
			}
			nextSnap.docFonts = nextDocFonts
			nextSnap.fontCache = nextFontCache
		}
		if len(pendingMedias) != 0 || len(pendingParsed) != 0 {
			nextDocMedias := baseSnap.docMedias.clone()
			if nextDocMedias == nil {
				nextDocMedias = &resourceIndex[MultiMedia]{}
			}
			nextMediaCache := maps.Clone(baseSnap.mediaCache)
			if nextMediaCache == nil {
				nextMediaCache = make(map[string]MultiMedia, len(pendingMedias))
			}
			nextDocResPaths := baseSnap.docResPaths.clone()
			if nextDocResPaths == nil {
				nextDocResPaths = &resourceIndex[string]{}
			}
			nextResMap := maps.Clone(baseSnap.resMap)
			if nextResMap == nil {
				nextResMap = make(map[string]string, len(pendingMedias))
			}
			for _, mm := range pendingMedias {
				nextDocMedias.put(mm.ID, mm)
				nextMediaCache[mm.ID] = mm
				nextDocResPaths.put(mm.ID, mm.MediaFile)
				nextResMap[mm.ID] = mm.MediaFile
				recordKind("MultiMedia", mm.ID)
			}
			nextSnap.docMedias = nextDocMedias
			nextSnap.mediaCache = nextMediaCache
			nextSnap.docResPaths = nextDocResPaths
			nextSnap.resMap = nextResMap
		}
		if len(pendingSpaces) != 0 || len(pendingParsed) != 0 {
			nextDocSpaces := baseSnap.docColorSpaces.clone()
			if nextDocSpaces == nil {
				nextDocSpaces = &resourceIndex[*ColorSpace]{}
			}
			nextSpaceCache := maps.Clone(baseSnap.colorSpaceCache)
			if nextSpaceCache == nil {
				nextSpaceCache = make(map[string]*ColorSpace, len(pendingSpaces))
			}
			for _, cs := range pendingSpaces {
				nextDocSpaces.put(cs.ID, cs)
				nextSpaceCache[cs.ID] = cs
				recordKind("ColorSpace", cs.ID)
			}
			nextSnap.docColorSpaces = nextDocSpaces
			nextSnap.colorSpaceCache = nextSpaceCache
		}
		nextSnap.resourceFilesByKind = nextByKind
		if len(pendingParsed) != 0 {
			nextDocDrawParams := baseSnap.docDrawParams.clone()
			if nextDocDrawParams == nil {
				nextDocDrawParams = &resourceIndex[*DrawParam]{}
			}
			nextDrawParamCache := maps.Clone(baseSnap.drawParamCache)
			nextDocComposites := baseSnap.docComposites.clone()
			if nextDocComposites == nil {
				nextDocComposites = &resourceIndex[*CompositeGraphicUnit]{}
			}
			nextCompositeCache := maps.Clone(baseSnap.compositeUnitCache)
			nextResourcesRead := maps.Clone(baseSnap.resourcesRead)
			nextResFileCache := maps.Clone(target.resFileCache)
			resView := Reader{
				resFileCache:              nextResFileCache,
				resourcesRead:             nextResourcesRead,
				resourceFilesByKind:       nextByKind,
				docColorSpaces:            nextSnap.docColorSpaces,
				colorSpaceCache:           nextSnap.colorSpaceCache,
				docMedias:                 nextSnap.docMedias,
				mediaCache:                nextSnap.mediaCache,
				docResPaths:               nextSnap.docResPaths,
				resMap:                    nextSnap.resMap,
				docFonts:                  nextSnap.docFonts,
				fontCache:                 nextSnap.fontCache,
				docDrawParams:             nextDocDrawParams,
				drawParamCache:            nextDrawParamCache,
				docComposites:             nextDocComposites,
				compositeGraphicUnitCache: nextCompositeCache,
			}
			loadState := &resLoadState{}
			for _, parsed := range pendingParsed {
				resView.applyParsedRes(parsed, loadState)
			}
			target.resFileCache = resView.resFileCache
			nextSnap.resourcesRead = resView.resourcesRead
			nextSnap.resourceFilesByKind = resView.resourceFilesByKind
			nextSnap.docColorSpaces = resView.docColorSpaces
			nextSnap.colorSpaceCache = resView.colorSpaceCache
			nextSnap.docMedias = resView.docMedias
			nextSnap.mediaCache = resView.mediaCache
			nextSnap.docResPaths = resView.docResPaths
			nextSnap.resMap = resView.resMap
			nextSnap.docFonts = resView.docFonts
			nextSnap.fontCache = resView.fontCache
			nextSnap.docDrawParams = resView.docDrawParams
			nextSnap.drawParamCache = resView.drawParamCache
			nextSnap.docComposites = resView.docComposites
			nextSnap.compositeUnitCache = resView.compositeGraphicUnitCache
		}
	}
	overwroteTemplates := false
	var desiredTemplates []TemplatePage
	if e.source != nil && e.source.document != nil {
		desiredTemplates = slices.Clone(e.source.document.CommonData.TemplatePage)
	} else {
		desiredTemplates = slices.Clone(baseSnap.templates)
	}
	if len(pendingTemplates) != 0 {
		existingTpl := make(map[string]bool, len(desiredTemplates))
		for _, tpl := range desiredTemplates {
			existingTpl[tpl.ID] = true
		}
		for _, tpl := range pendingTemplates {
			if !existingTpl[tpl.ID] {
				desiredTemplates = append(desiredTemplates, tpl)
				existingTpl[tpl.ID] = true
			}
		}
	}
	if !slices.Equal(desiredTemplates, baseSnap.templates) {
		if len(desiredTemplates) < len(baseSnap.templates) || !slices.Equal(desiredTemplates[:len(baseSnap.templates)], baseSnap.templates) {
			overwroteTemplates = true
		}
		target.doc.CommonData.TemplatePage = desiredTemplates
		nextSnap.templates = desiredTemplates
		snapChanged = true
	}
	if updateAnnotations {
		target.doc.Annotations = pendingAnnotations
		target.relatedPending = true
		target.annotIndexLoaded = false
		target.annots = nil
		target.pageAnnotsLoaded = nil
		target.annotationFiles = nil
		target.pageAnnotFiles = nil
		target.pageAnnotCanon = nil
		target.annotCanon = nil
		target.annotCanonLen = 0
	}
	if !samePDFDestinations(baseSnap.pdfDestinations, e.pdfDestinations) {
		nextSnap.pdfDestinations = e.pdfDestinations.clone()
		snapChanged = true
	}
	target.encryption = e.encryption
	target.bindEncryptionHold()
	if nextMemPages != nil {
		nextSnap.memPages = nextMemPages
		snapChanged = true
	}
	if nextFiles != nil {
		nextSnap.files = nextFiles
		nextSnap.fileNames = nextNames
		if nextReady != nil {
			nextSnap.pageReady = nextReady
		}
		snapChanged = true
		target.imageCatalog = nil
		target.resourceInfoCache = nil
		target.sharedResourceList = nil
		target.declaredFonts = nil
		target.resFiles = nil
		target.fontResourcesRead = false
		parsedPaths := make(map[string]bool, len(pendingParsed))
		for _, parsed := range pendingParsed {
			if parsed != nil {
				parsedPaths[cleanPackagePath(parsed.path)] = true
			}
		}
		for _, name := range writtenFiles {
			target.deleteCachedFontFaces(name)
			if target.resFileCache != nil && !parsedPaths[name] {
				delete(target.resFileCache, name)
			}
		}
	} else if len(pendingFonts) != 0 || len(pendingParsed) != 0 || updateAnnotations || overwroteTemplates {
		target.declaredFonts = nil
		target.resFiles = nil
		target.fontResourcesRead = false
	}
	for _, item := range dirtyHeaders {
		delete(target.pageHeaderCache, item.path)
		if target.pageHeaders != nil {
			target.pageHeaders.put(item.path, item.header, item.source)
		}
	}
	if snapChanged || updateAnnotations {
		target.publishLiveSnapshotOverwrite(&nextSnap, overwroteMemPage || overwroteTemplates || overwroteRes || updateAnnotations)
	}
	return nil
}

// Begin 创建本地文件写入事务
// 入参: ctx 取消Context
// 返回: WriteTransaction 写入事务, error 文件状态错误
func (o *fileOutput) Begin(ctx context.Context) (WriteTransaction, error) {
	return o.target.Begin(ctx)
}

// xorSnapshotCTR 使用SM4-CTR一次性密流在任意字节偏移执行无状态并发安全异或加解密
// 入参: block 分组密码, nonce 随机现时, offset 字节偏移, dst 输出缓冲, src 输入数据
func xorSnapshotCTR(block cipher.Block, nonce [8]byte, offset int64, dst, src []byte) {
	var counter [sm4.BlockSize]byte
	copy(counter[:8], nonce[:])
	blockIndex := uint64(offset / sm4.BlockSize)
	blockOffset := int(offset % sm4.BlockSize)
	var keystream [sm4.BlockSize]byte
	pos := 0
	for pos < len(src) {
		binary.BigEndian.PutUint64(counter[8:], blockIndex)
		block.Encrypt(keystream[:], counter[:])
		take := min(len(src)-pos, sm4.BlockSize-blockOffset)
		for j := range take {
			dst[pos+j] = src[pos+j] ^ keystream[blockOffset+j]
		}
		pos += take
		blockIndex++
		blockOffset = 0
	}
	clear(keystream[:])
	clear(counter[:])
}

// writeSnapshotFile 将切片直接或经SM4-CTR加密写入临时文件，不修改调用方输入缓冲
// 入参: file 临时文件, block 分组密码, nonce 随机现时, offset 字节偏移, data 待写数据
// 返回: int 写入字节数, error 写入错误
func writeSnapshotFile(file *os.File, block cipher.Block, nonce [8]byte, offset int64, data []byte) (int, error) {
	if block == nil {
		return file.Write(data)
	}
	var buf [32 * 1024]byte
	defer clear(buf[:])
	written := 0
	for written < len(data) {
		chunk := min(len(buf), len(data)-written)
		xorSnapshotCTR(block, nonce, offset+int64(written), buf[:chunk], data[written:written+chunk])
		n, err := file.Write(buf[:chunk])
		written += n
		if err != nil {
			return written, err
		}
		if n != chunk {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

// ReadAt 在读锁保护下从临时文件随机读取指定字节区间
// 入参: data 目标缓冲, offset 数据偏移, limit 读取长度上限
// 返回: int 读取字节数, error 读取或关闭错误
func (h *snapshotTempHandle) ReadAt(data []byte, offset, limit int64) (int, error) {
	if h == nil || h.closed.Load() {
		return 0, os.ErrClosed
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.file == nil {
		return 0, os.ErrClosed
	}
	n, err := h.file.ReadAt(data[:limit], offset)
	if n > 0 && h.block != nil {
		xorSnapshotCTR(h.block, h.nonce, offset, data[:n], data[:n])
	}
	if err == nil && n < len(data) {
		err = io.EOF
	}
	return n, err
}

// Close 原子关闭并删除底层快照临时文件同时清零临时密钥，重复调用安全
// 返回: error 关闭或删除错误
func (h *snapshotTempHandle) Close() error {
	if h == nil || !h.closed.CompareAndSwap(false, true) {
		return nil
	}
	h.mu.Lock()
	file, name := h.file, h.name
	h.file, h.name = nil, ""
	clear(h.key)
	h.key = nil
	clear(h.nonce[:])
	h.block = nil
	h.mu.Unlock()
	if file == nil {
		return nil
	}
	err := file.Close()
	if name != "" {
		if rmErr := os.Remove(name); err == nil && !errors.Is(rmErr, os.ErrNotExist) {
			err = rmErr
		}
	}
	return err
}

// ReadAt 从底层快照缓冲随机读取字节
// 入参: data 目标缓冲, offset 数据偏移
// 返回: int 读取字节数, error 偏移或结束错误
func (r *snapshotReaderAt) ReadAt(data []byte, offset int64) (int, error) {
	return r.buf.ReadAt(data, offset)
}

// Write 追加快照数据，超出内存阈值时自动迁移至临时文件并在敏感模式下以一次性密钥加密落盘
// 入参: data 待写数据
// 返回: int 写入字节数, error 写入错误
func (b *editorSnapshotBuffer) Write(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	limit := b.spillLimit
	if limit < 0 {
		limit = 0
	} else if limit == 0 {
		limit = editorSnapshotArchiveLimit
	}
	if b.temp == nil && b.err == nil && b.size+int64(len(data)) > limit {
		var key []byte
		var nonce [8]byte
		var block cipher.Block
		var initErr error
		if b.encryptSpill {
			key = make([]byte, sm4.BlockSize)
			if _, err := rand.Read(key); err != nil {
				initErr = err
			} else if _, err := rand.Read(nonce[:]); err != nil {
				initErr = err
			} else if block, err = sm4.NewCipher(key); err != nil {
				initErr = err
			}
		}
		if initErr != nil {
			clear(key)
			clear(nonce[:])
			b.err = initErr
		} else {
			temp, err := os.CreateTemp("", "ofdgo-snapshot-*.tmp")
			if err != nil {
				clear(key)
				clear(nonce[:])
				b.err = err
			} else {
				written := int64(0)
				var spillErr error
				for i, chunk := range b.chunks {
					valid := len(chunk)
					if i == len(b.chunks)-1 {
						if rem := int(b.size % editorSnapshotChunkSize); rem != 0 {
							valid = rem
						}
					}
					if _, wErr := writeSnapshotFile(temp, block, nonce, written, chunk[:valid]); wErr != nil {
						spillErr = wErr
						break
					}
					written += int64(valid)
				}
				if spillErr == nil && written == b.size {
					for _, chunk := range b.chunks {
						clear(chunk)
					}
					b.temp = &snapshotTempHandle{file: temp, name: temp.Name(), key: key, nonce: nonce, block: block}
					b.chunks = nil
				} else {
					if spillErr == nil {
						spillErr = io.ErrShortWrite
					}
					clear(key)
					clear(nonce[:])
					b.err = spillErr
					name := temp.Name()
					_ = temp.Close()
					_ = os.Remove(name)
				}
			}
		}
	}
	if b.temp != nil {
		b.temp.mu.RLock()
		file, block, nonce := b.temp.file, b.temp.block, b.temp.nonce
		if file == nil {
			b.temp.mu.RUnlock()
			return 0, os.ErrClosed
		}
		n, err := writeSnapshotFile(file, block, nonce, b.size, data)
		b.temp.mu.RUnlock()
		b.size += int64(n)
		return n, err
	}
	size := len(data)
	for len(data) > 0 {
		offset := int(b.size % editorSnapshotChunkSize)
		if offset == 0 {
			b.chunks = append(b.chunks, make([]byte, editorSnapshotChunkSize))
		}
		n := copy(b.chunks[len(b.chunks)-1][offset:], data)
		b.size += int64(n)
		data = data[n:]
	}
	return size, nil
}

// ReadAt 跨块或从溢出临时文件读取快照，支持并发随机读取
// 入参: data 目标缓冲, offset 数据偏移
// 返回: int 读取字节数, error 偏移或结束错误
func (b *editorSnapshotBuffer) ReadAt(data []byte, offset int64) (int, error) {
	if offset < 0 {
		return 0, fmt.Errorf("negative snapshot offset")
	}
	if b.temp != nil {
		if offset >= b.size {
			return 0, io.EOF
		}
		limit := min(int64(len(data)), b.size-offset)
		return b.temp.ReadAt(data, offset, limit)
	}
	read := 0
	for len(data) > 0 {
		if offset >= b.size {
			return read, io.EOF
		}
		block := b.chunks[offset/editorSnapshotChunkSize]
		start := int(offset % editorSnapshotChunkSize)
		size := min(int64(len(block)-start), b.size-offset, int64(len(data)))
		n := copy(data, block[start:start+int(size)])
		read += n
		offset += int64(n)
		data = data[n:]
	}
	return read, nil
}

// Close 释放内存分块并原子关闭删除溢出的临时文件
// 返回: error 关闭或删除错误
func (b *editorSnapshotBuffer) Close() error {
	for _, chunk := range b.chunks {
		clear(chunk)
	}
	b.chunks = nil
	if b.temp == nil {
		return nil
	}
	return b.temp.Close()
}

// report 回报进度并原样传递调用方停止原因
// 入参: stage 阶段, completed 已处理项, total 总项数
// 返回: error 调用方停止原因
func (progress editorProgress) report(stage string, completed, total int) error {
	if progress != nil {
		return progress(stage, completed, total)
	}
	return nil
}

// withContext 在进度回调前后检查取消，保留回调的原始错误
// 入参: ctx 取消Context
// 返回: editorProgress 可取消的进度回调
func (progress editorProgress) withContext(ctx context.Context) editorProgress {
	return func(stage string, completed, total int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := progress.report(stage, completed, total); err != nil {
			return err
		}
		return ctx.Err()
	}
}

// Write 写入并累计字节数
// 入参: data 数据
// 返回: int 字节数, error 错误信息
func (w *ofdCountingWriter) Write(data []byte) (int, error) {
	n, err := w.writer.Write(data)
	w.count += int64(n)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return n, err
}

// page 按标准顺序写出页面定义、图层、对象及动作
// 入参: page 页面内容
func (x *ofdXML) page(page PageContent) {
	x.root("Page", nil)
	x.pageHeader(page)
	if len(page.Content.Layer) > 0 {
		x.start("Content", nil)
		for _, layer := range page.Content.Layer {
			if x.err != nil {
				return
			}
			x.layer(layer)
		}
		x.end("Content")
	}
	x.actions(page.Actions)
	x.end("Page")
}

// pageHeader 写出模板、页资源及页面区域
// 入参: page 页面内容
func (x *ofdXML) pageHeader(page PageContent) {
	for _, template := range page.Template {
		attrs := ofdAttrs{{Name: xml.Name{Local: "TemplateID"}, Value: template.TemplateID}}
		attrs.add("ZOrder", template.ZOrder)
		x.start("Template", attrs)
		x.end("Template")
	}
	for _, resource := range page.PageRes {
		x.text("PageRes", resource)
	}
	if page.Area != (PageArea{}) && page.Area.PhysicalBox != "" {
		x.pageArea("Area", page.Area)
	}
}

// pageArea 写出物理、显示、版心及出血区域，省略未定义的可选区域
// 入参: name 区域容器名称, area 页面区域
func (x *ofdXML) pageArea(name string, area PageArea) {
	x.start(name, nil)
	x.text("PhysicalBox", area.PhysicalBox)
	for _, field := range [][2]string{{"ApplicationBox", area.ApplicationBox}, {"ContentBox", area.ContentBox}, {"BleedBox", area.BleedBox}} {
		if field[1] != "" {
			x.text(field[0], field[1])
		}
	}
	x.end(name)
}

// layer 写出新建图层及其对象，恢复嵌套PageBlock结构与ID
// 入参: layer 图层对象
func (x *ofdXML) layer(layer Layer) {
	var attrs ofdAttrs
	attrs.add("ID", layer.ID)
	attrs.add("Type", layer.Type)
	attrs.add("DrawParam", layer.DrawParam)
	x.start("Layer", attrs)
	x.graphicObjects(layer.Objects, layer.PageBlock)
	x.end("Layer")
}

// graphicObjects 按嵌套PageBlock路径栈写出图形对象序列并保留空页块
// 入参: objects 图形对象序列, blocks 页块列表
func (x *ofdXML) graphicObjects(objects []GraphicObject, blocks []PageBlock) {
	if len(objects) == 0 {
		for _, block := range blocks {
			if x.err != nil {
				return
			}
			x.pageBlock(block)
		}
		return
	}
	var open []string
	var emitted map[string]bool
	trackEmitted := len(blocks) > 0
	for _, object := range objects {
		if x.err != nil {
			return
		}
		target := object.pageBlocks
		common := 0
		for common < len(open) && common < len(target) && open[common] == target[common] {
			common++
		}
		for i := len(open) - 1; i >= common; i-- {
			x.end("PageBlock")
		}
		for i := common; i < len(target); i++ {
			var attrs ofdAttrs
			attrs.add("ID", target[i])
			x.start("PageBlock", attrs)
			if trackEmitted {
				if emitted == nil {
					emitted = make(map[string]bool, len(blocks))
				}
				emitted[target[i]] = true
			}
		}
		open = target
		x.object(object, false)
	}
	for range open {
		x.end("PageBlock")
	}
	if trackEmitted {
		x.emitEmptyPageBlocks(blocks, emitted)
	}
}

// pageBlock 递归写出结构化PageBlock节点及其内部对象
// 入参: block 页块对象
func (x *ofdXML) pageBlock(block PageBlock) {
	var attrs ofdAttrs
	attrs.add("ID", block.ID)
	x.start("PageBlock", attrs)
	if len(block.Objects) != 0 {
		trimmed := make([]GraphicObject, len(block.Objects))
		for i, object := range block.Objects {
			if len(object.pageBlocks) > 0 && object.pageBlocks[0] == block.ID {
				object.pageBlocks = object.pageBlocks[1:]
			}
			trimmed[i] = object
		}
		x.graphicObjects(trimmed, block.PageBlock)
	} else {
		for i := range block.TextObject {
			x.object(GraphicObject{Type: "TextObject", TextObject: &block.TextObject[i]}, false)
		}
		for i := range block.PathObject {
			x.object(GraphicObject{Type: "PathObject", PathObject: &block.PathObject[i]}, false)
		}
		for i := range block.ImageObject {
			x.object(GraphicObject{Type: "ImageObject", ImageObject: &block.ImageObject[i]}, false)
		}
		for i := range block.CompositeObject {
			x.object(GraphicObject{Type: "CompositeObject", CompositeObject: &block.CompositeObject[i]}, false)
		}
		for _, child := range block.PageBlock {
			x.pageBlock(child)
		}
	}
	x.end("PageBlock")
}

// emitEmptyPageBlocks 补写未在扁平对象序列中出现的空PageBlock节点
// 入参: blocks 页块列表, emitted 已输出页块集合
func (x *ofdXML) emitEmptyPageBlocks(blocks []PageBlock, emitted map[string]bool) {
	for _, block := range blocks {
		if x.err != nil {
			return
		}
		if len(block.Objects) == 0 && len(block.TextObject) == 0 && len(block.PathObject) == 0 && len(block.ImageObject) == 0 && len(block.CompositeObject) == 0 {
			if !emitted[block.ID] {
				var attrs ofdAttrs
				attrs.add("ID", block.ID)
				x.start("PageBlock", attrs)
				x.emitEmptyPageBlocks(block.PageBlock, emitted)
				x.end("PageBlock")
			}
			continue
		}
		x.emitEmptyPageBlocks(block.PageBlock, emitted)
	}
}

// resources 写出文档资源索引
// 入参: fonts 字体资源, images 图片资源, spaces 颜色空间
func (x *ofdXML) resources(fonts, images []editorResource, spaces []ColorSpace) {
	x.root("Res", ofdAttrs{{Name: xml.Name{Local: "BaseLoc"}, Value: "Res"}})
	if len(spaces) != 0 {
		x.start("ColorSpaces", nil)
		for _, space := range spaces {
			if x.err != nil {
				return
			}
			bits := space.BitsPerComponent
			if bits <= 0 {
				bits = 8
			}
			attrs := ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: space.ID}, {Name: xml.Name{Local: "Type"}, Value: space.Type}, {Name: xml.Name{Local: "BitsPerComponent"}, Value: strconv.Itoa(bits)}}
			attrs.add("Profile", space.Profile)
			x.start("ColorSpace", attrs)
			if len(space.Palette) != 0 {
				x.start("Palette", nil)
				for _, entry := range space.Palette {
					x.text("CV", entry)
				}
				x.end("Palette")
			}
			x.end("ColorSpace")
		}
		x.end("ColorSpaces")
	}
	if len(fonts) != 0 {
		x.start("Fonts", nil)
		for _, resource := range fonts {
			if x.err != nil {
				return
			}
			font := resource.font
			var attrs ofdAttrs
			attrs.add("ID", font.ID)
			attrs.add("FontName", font.FontName)
			attrs.add("FamilyName", font.FamilyName)
			attrs.add("Charset", font.Charset)
			if font.Bold {
				attrs.add("Bold", "true")
			}
			if font.Italic {
				attrs.add("Italic", "true")
			}
			if font.Serif {
				attrs.add("Serif", "true")
			}
			if font.FixedWidth {
				attrs.add("FixedWidth", "true")
			}
			x.start("Font", attrs)
			if font.FontFile != "" {
				x.text("FontFile", font.FontFile)
			}
			x.end("Font")
		}
		x.end("Fonts")
	}
	if len(images) != 0 {
		x.start("MultiMedias", nil)
		for _, resource := range images {
			if x.err != nil {
				return
			}
			image := resource.image
			var attrs ofdAttrs
			attrs.add("ID", image.ID)
			attrs.add("Type", image.Type)
			attrs.add("Format", image.Format)
			x.start("MultiMedia", attrs)
			x.text("MediaFile", image.MediaFile)
			x.end("MultiMedia")
		}
		x.end("MultiMedias")
	}
	x.end("Res")
}

// flushIfNeeded 当内部缓冲达到阈值时刷写到底层输出流
func (x *ofdXML) flushIfNeeded() {
	if !x.direct && x.err == nil && x.buf.Len() >= 16384 {
		_, x.err = x.w.Write(x.buf.Bytes())
		x.buf.Reset()
	}
}

// parseOFDFastFloat 零分配解析常规ASCII十进制浮点数，15位有效数字内与strconv.ParseFloat逐bit一致
// 入参: s 数值文本
// 返回: float64 浮点数值, bool 是否命中快速路径
func parseOFDFastFloat(s string) (float64, bool) {
	n := len(s)
	if n == 0 {
		return 0, false
	}
	i := 0
	neg := false
	switch s[0] {
	case '-':
		neg = true
		i = 1
	case '+':
		i = 1
	}
	if i == n {
		return 0, false
	}
	var mant uint64
	sigDigits := 0
	fracDigits := 0
	seenDigit := false
	seenDot := false
	for ; i < n; i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			seenDigit = true
			d := uint64(c - '0')
			if mant != 0 || d != 0 {
				sigDigits++
				if sigDigits > 15 {
					return 0, false
				}
				mant = mant*10 + d
			}
			if seenDot {
				fracDigits++
				if fracDigits > 15 {
					return 0, false
				}
			}
			continue
		}
		if c == '.' && !seenDot {
			seenDot = true
			continue
		}
		return 0, false
	}
	if !seenDigit {
		return 0, false
	}
	v := float64(mant)
	if fracDigits > 0 {
		v /= ofdPow10Table[fracDigits]
	}
	if neg {
		v = -v
	}
	return v, true
}

// parseOFDFloat 解析OFD浮点数值，常规十进制走无分配快速路径，复杂格式回退strconv.ParseFloat
// 入参: s 数值文本
// 返回: float64 有限数值, bool 是否解析成功且为有限数
func parseOFDFloat(s string) (float64, bool) {
	if v, ok := parseOFDFastFloat(s); ok {
		return v, true
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || !finite(v) {
		return 0, false
	}
	return v, true
}

// isCompactNumberToken 纯字节检验单个数值文本是否已符合6位小数去尾零无负零紧凑规范
// 入参: s 单个数值文本
// 返回: bool 是否已归一化
func isCompactNumberToken(s string) bool {
	n := len(s)
	if n == 0 {
		return false
	}
	i := 0
	neg := false
	if s[0] == '-' {
		neg = true
		i = 1
		if i == n {
			return false
		}
	}
	intStart := i
	for i < n && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	intLen := i - intStart
	if intLen == 0 || intLen > 11 {
		return false
	}
	if intLen > 1 && s[intStart] == '0' {
		return false
	}
	if i == n {
		if neg && intLen == 1 && s[intStart] == '0' {
			return false
		}
		return true
	}
	if s[i] != '.' {
		return false
	}
	i++
	fracStart := i
	for i < n && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	fracLen := i - fracStart
	if i != n || fracLen == 0 || fracLen > 6 || s[n-1] == '0' {
		return false
	}
	return true
}

// isCompactCTMLinearToken 检验CTM前4个线性缩放分量是否已等价于strconv的g格式紧凑输出
// 入参: s 单个分量文本
// 返回: bool 是否无需重解析
func isCompactCTMLinearToken(s string) bool {
	if !isCompactNumberToken(s) {
		return false
	}
	start := 0
	if s[0] == '-' {
		start = 1
	}
	dot := strings.IndexByte(s[start:], '.')
	if dot < 0 {
		return len(s)-start <= 6
	}
	if dot > 6 {
		return false
	}
	if dot == 1 && s[start] == '0' {
		zeros := 0
		for i := start + 2; i < len(s) && s[i] == '0'; i++ {
			zeros++
		}
		return zeros <= 3
	}
	return true
}

// isCompactNumberList 纯字节检验空格分隔数值串是否已完全归一化
// 入参: s 空格分隔数值串
// 返回: bool 是否可直接原样写出
func isCompactNumberList(s string) bool {
	n := len(s)
	if n == 0 || s[0] == ' ' || s[n-1] == ' ' {
		return false
	}
	start := 0
	for i := 0; i <= n; i++ {
		if i == n || s[i] == ' ' {
			if i == start || !isCompactNumberToken(s[start:i]) {
				return false
			}
			start = i + 1
		}
	}
	return true
}

// isCompactCTMString 纯字节检验6参数变换矩阵串是否已完全归一化，返回是否可跳过重解析及是否应省略
// 入参: value 变换矩阵文本, omitIdentity 是否省略单位矩阵
// 返回: bool 是否已归一化, bool 是否为空或应省略单位阵
func isCompactCTMString(value string, omitIdentity bool) (bool, bool) {
	if value == "" {
		return true, true
	}
	if omitIdentity && value == "1 0 0 1 0 0" {
		return true, true
	}
	n := len(value)
	if value[0] == ' ' || value[n-1] == ' ' {
		return false, false
	}
	start, count := 0, 0
	for i := 0; i <= n; i++ {
		if i == n || value[i] == ' ' {
			if i == start || count >= 6 {
				return false, false
			}
			tok := value[start:i]
			if count < 4 {
				if !isCompactCTMLinearToken(tok) {
					return false, false
				}
			} else if !isCompactNumberToken(tok) {
				return false, false
			}
			count++
			start = i + 1
		}
	}
	return count == 6, false
}

// appendCompactNumber 按1纳米精度将毫米数值零分配追加至目标字节切片，去除尾零与负零
// 入参: dst 目标切片, value 毫米数值
// 返回: []byte 追加后的切片
func appendCompactNumber(dst []byte, value float64) []byte {
	if !finite(value) {
		return strconv.AppendFloat(dst, value, 'g', -1, 64)
	}
	if value == 0 {
		return append(dst, '0')
	}
	neg := value < 0
	abs := value
	if neg {
		abs = -value
	}
	if abs >= 1e12 {
		return strconv.AppendFloat(dst, value, 'g', -1, 64)
	}
	var intPart, fracPart uint64
	if abs < 1e9 {
		scaled := uint64(math.Round(abs * 1e6))
		if scaled == 0 {
			return append(dst, '0')
		}
		intPart = scaled / 1_000_000
		fracPart = scaled % 1_000_000
	} else {
		intPart = uint64(abs)
		fracPart = uint64(math.Round((abs - float64(intPart)) * 1e6))
		if fracPart >= 1_000_000 {
			intPart++
			fracPart = 0
		}
	}
	if neg {
		dst = append(dst, '-')
	}
	if intPart < 10 {
		dst = append(dst, byte('0'+intPart))
	} else if intPart < 100 {
		p := intPart * 2
		dst = append(dst, ofdTwoDigitTable[p], ofdTwoDigitTable[p+1])
	} else {
		dst = strconv.AppendUint(dst, intPart, 10)
	}
	if fracPart == 0 {
		return dst
	}
	var frac [7]byte
	frac[0] = '.'
	hi := (fracPart / 10_000) * 2
	rem := fracPart % 10_000
	mid := (rem / 100) * 2
	lo := (rem % 100) * 2
	frac[1], frac[2] = ofdTwoDigitTable[hi], ofdTwoDigitTable[hi+1]
	frac[3], frac[4] = ofdTwoDigitTable[mid], ofdTwoDigitTable[mid+1]
	frac[5], frac[6] = ofdTwoDigitTable[lo], ofdTwoDigitTable[lo+1]
	end := 7
	for end > 2 && frac[end-1] == '0' {
		end--
	}
	return append(dst, frac[:end]...)
}

// ofdCompactNumber 按1纳米精度量化毫米数值至至多6位小数，去除多余尾零和负零
// 入参: value 毫米数值
// 返回: string 紧凑数值文本
func ofdCompactNumber(value float64) string {
	var buf [32]byte
	return string(appendCompactNumber(buf[:0], value))
}

// appendCompactList 将空格分隔毫米数值序列零分配追加至dst，含非数字字段时返回false
// 入参: dst 目标切片, value 坐标或矩形文本
// 返回: []byte 追加后切片, bool 是否合法数字序列
func appendCompactList(dst []byte, value string) ([]byte, bool) {
	base := len(dst)
	first := true
	for i := 0; i < len(value); {
		field, next := nextField(value, i, true)
		i = next
		if field == "" {
			break
		}
		if !first {
			dst = append(dst, ' ')
		}
		first = false
		if isCompactNumberToken(field) {
			dst = append(dst, field...)
			continue
		}
		num, ok := parseOFDFloat(field)
		if !ok {
			return dst[:base], false
		}
		dst = appendCompactNumber(dst, num)
	}
	return dst, true
}

// ofdCompactList 将空格分隔的毫米数值序列量化至至多6位小数并去尾零，含非数字字段时原样保留
// 入参: value 坐标或矩形文本
// 返回: string 紧凑文本
func ofdCompactList(value string) string {
	if value == "" || isCompactNumberList(value) {
		return value
	}
	var stack [128]byte
	out, ok := appendCompactList(stack[:0], value)
	if !ok {
		return value
	}
	if len(out) == 0 {
		return ""
	}
	return string(out)
}

// appendCompactCTM 将紧凑变换矩阵零分配追加至dst，返回是否保留输出以及是否有效6参数矩阵
// 入参: dst 目标切片, value 变换矩阵文本, omitIdentity 是否省略单位矩阵
// 返回: []byte 追加后切片, bool 是否为合法6参数矩阵, bool 是否应省略单位阵
func appendCompactCTM(dst []byte, value string, omitIdentity bool) ([]byte, bool, bool) {
	var vals [6]float64
	count := 0
	for i := 0; i < len(value); {
		field, next := nextField(value, i, true)
		i = next
		if field == "" {
			break
		}
		if count >= 6 {
			return dst, false, false
		}
		num, ok := parseOFDFloat(field)
		if !ok {
			return dst, false, false
		}
		vals[count] = num
		count++
	}
	if count != 6 {
		return dst, false, false
	}
	if omitIdentity && vals[0] == 1 && vals[1] == 0 && vals[2] == 0 && vals[3] == 1 && vals[4] == 0 && vals[5] == 0 {
		return dst, true, true
	}
	for idx, num := range vals {
		if idx > 0 {
			dst = append(dst, ' ')
		}
		if idx >= 4 {
			dst = appendCompactNumber(dst, num)
		} else if num == 0 {
			dst = append(dst, '0')
		} else {
			dst = strconv.AppendFloat(dst, num, 'g', -1, 64)
		}
	}
	return dst, true, false
}

// ofdCompactCTM 按需省略单位变换矩阵，平移分量量化至至多6位小数并保留线性缩放分量精度
// 入参: value 变换矩阵文本, omitIdentity 是否省略单位矩阵（ImageObject必须保留单位阵以区分自动撑满边界）
// 返回: string 紧凑变换矩阵
func ofdCompactCTM(value string, omitIdentity bool) string {
	if compact, omit := isCompactCTMString(value, omitIdentity); compact {
		if omit {
			return ""
		}
		return value
	}
	var stack [128]byte
	out, valid, omit := appendCompactCTM(stack[:0], value, omitIdentity)
	if !valid {
		return value
	}
	if omit {
		return ""
	}
	return string(out)
}

// appendCompactDelta 零分配将DeltaX或DeltaY量化并执行GB/T 33190标准g N V游程压缩后追加至dst
// 入参: dst 目标切片, value 原始位移数组文本
// 返回: []byte 追加后切片, bool 是否合法数字序列
func appendCompactDelta(dst []byte, value string) ([]byte, bool) {
	base := len(dst)
	first := true
	var runBuf [32]byte
	var runSlice []byte
	var curBuf [32]byte
	runCount := 0
	flush := func() {
		if runCount == 0 {
			return
		}
		if !first {
			dst = append(dst, ' ')
		}
		first = false
		if runCount >= 3 {
			var nBuf [20]byte
			nBytes := strconv.AppendInt(nBuf[:0], int64(runCount), 10)
			if 3+len(nBytes)+len(runSlice) < runCount*(len(runSlice)+1)-1 {
				dst = append(dst, 'g', ' ')
				dst = append(dst, nBytes...)
				dst = append(dst, ' ')
				dst = append(dst, runSlice...)
				runCount = 0
				return
			}
		}
		for k := range runCount {
			if k > 0 {
				dst = append(dst, ' ')
			}
			dst = append(dst, runSlice...)
		}
		runCount = 0
	}
	for i := 0; i < len(value); {
		field, next := nextField(value, i, true)
		i = next
		if field == "" {
			break
		}
		repeat := 1
		if field == "g" {
			cntField, next2 := nextField(value, i, true)
			valField, next3 := nextField(value, next2, true)
			cnt, err := strconv.Atoi(cntField)
			if err != nil || cnt <= 0 || valField == "" {
				return dst[:base], false
			}
			repeat = cnt
			field = valField
			i = next3
		}
		var formatted []byte
		if isCompactNumberToken(field) {
			if runCount > 0 && len(runSlice) == len(field) && string(runSlice) == field {
				if repeat > math.MaxInt-runCount {
					return dst[:base], false
				}
				runCount += repeat
				continue
			}
			flush()
			if len(field) <= len(runBuf) {
				runSlice = append(runBuf[:0], field...)
			} else {
				runSlice = []byte(field)
			}
			runCount = repeat
			continue
		}
		num, ok := parseOFDFloat(field)
		if !ok {
			return dst[:base], false
		}
		formatted = appendCompactNumber(curBuf[:0], num)
		if runCount > 0 && bytes.Equal(runSlice, formatted) {
			if repeat > math.MaxInt-runCount {
				return dst[:base], false
			}
			runCount += repeat
		} else {
			flush()
			if len(formatted) <= len(runBuf) {
				runSlice = append(runBuf[:0], formatted...)
			} else {
				runSlice = slices.Clone(formatted)
			}
			runCount = repeat
		}
	}
	flush()
	return dst, true
}

// isCompactDeltaFast 纯字节检验位移数组是否已全部紧凑且无3连及以上可折叠游程
// 入参: value 原始位移数组文本
// 返回: bool 是否可直接原样写出
func isCompactDeltaFast(value string) bool {
	n := len(value)
	if n == 0 || value[0] == ' ' || value[n-1] == ' ' {
		return false
	}
	prev := ""
	runCount := 0
	start := 0
	for i := 0; i <= n; i++ {
		if i == n || value[i] == ' ' {
			if i == start {
				return false
			}
			tok := value[start:i]
			if !isCompactNumberToken(tok) {
				return false
			}
			if tok == prev {
				runCount++
				if runCount >= 3 {
					return false
				}
			} else {
				prev = tok
				runCount = 1
			}
			start = i + 1
		}
	}
	return true
}

// ofdCompactDelta 按1纳米精度量化DeltaX或DeltaY并启用GB/T 33190标准g N V游程压缩
// 入参: value 原始位移数组文本
// 返回: string 紧凑位移数组文本
func ofdCompactDelta(value string) string {
	if value == "" || isCompactDeltaFast(value) {
		return value
	}
	var stack [256]byte
	out, ok := appendCompactDelta(stack[:0], value)
	if !ok {
		return value
	}
	return string(out)
}

// writeEscapedTextCode 仅对首尾及连续空格转义为&#x20;，单个中间空格保持原字符
// 入参: value 文本编码内容
func (x *ofdXML) writeEscapedTextCode(value string) {
	n := len(value)
	if n == 0 {
		return
	}
	fast := true
	if value[0] == ' ' || value[n-1] == ' ' {
		fast = false
	} else {
		for i := range n {
			b := value[i]
			if ofdXMLAttrSafe[b] == 0 || (b == ' ' && value[i-1] == ' ') {
				fast = false
				break
			}
		}
	}
	if fast {
		x.buf.WriteString(value)
		return
	}
	last := 0
	for i := 0; i < n; {
		b := value[i]
		if b < utf8.RuneSelf {
			var esc string
			switch b {
			case '&':
				esc = "&amp;"
			case '<':
				esc = "&lt;"
			case '>':
				esc = "&gt;"
			case '"':
				esc = "&#34;"
			case '\'':
				esc = "&#39;"
			case '\t':
				esc = "&#x9;"
			case '\n':
				esc = "&#xA;"
			case '\r':
				esc = "&#xD;"
			case ' ':
				if i == 0 || i == n-1 || value[i-1] == ' ' || value[i+1] == ' ' {
					esc = "&#x20;"
				}
			default:
				if b < 0x20 {
					esc = "\uFFFD"
				}
			}
			if esc != "" {
				if i > last {
					x.buf.WriteString(value[last:i])
				}
				x.buf.WriteString(esc)
				last = i + 1
			}
			i++
			continue
		}
		r, width := utf8.DecodeRuneInString(value[i:])
		if (r == utf8.RuneError && width == 1) || r == 0xFFFE || r == 0xFFFF {
			if i > last {
				x.buf.WriteString(value[last:i])
			}
			x.buf.WriteString("\uFFFD")
			last = i + width
		}
		i += width
	}
	if last < n {
		x.buf.WriteString(value[last:])
	}
}

// writeEscaped 按XML 1.0规范单遍高速转义文本至内部缓冲，纯安全ASCII整段直写
// 入参: value 原始文本, escapeSpace 是否将空格转为&#x20;
func (x *ofdXML) writeEscaped(value string, escapeSpace bool) {
	n := len(value)
	if n == 0 {
		return
	}
	i := 0
	if !escapeSpace {
		for i < n && ofdXMLAttrSafe[value[i]] != 0 {
			i++
		}
		if i == n {
			x.buf.WriteString(value)
			return
		}
	}
	last := 0
	for i < n {
		b := value[i]
		if b < utf8.RuneSelf {
			if ofdXMLAttrSafe[b] != 0 && (!escapeSpace || b != ' ') {
				i++
				continue
			}
			var esc string
			switch b {
			case '&':
				esc = "&amp;"
			case '<':
				esc = "&lt;"
			case '>':
				esc = "&gt;"
			case '"':
				esc = "&#34;"
			case '\'':
				esc = "&#39;"
			case '\t':
				esc = "&#x9;"
			case '\n':
				esc = "&#xA;"
			case '\r':
				esc = "&#xD;"
			case ' ':
				if escapeSpace {
					esc = "&#x20;"
				}
			default:
				if b < 0x20 {
					esc = "\uFFFD"
				}
			}
			if esc != "" {
				if i > last {
					x.buf.WriteString(value[last:i])
				}
				x.buf.WriteString(esc)
				last = i + 1
			}
			i++
			continue
		}
		r, width := utf8.DecodeRuneInString(value[i:])
		if (r == utf8.RuneError && width == 1) || r == 0xFFFE || r == 0xFFFF {
			if i > last {
				x.buf.WriteString(value[last:i])
			}
			x.buf.WriteString("\uFFFD")
			last = i + width
		}
		i += width
	}
	if last < n {
		x.buf.WriteString(value[last:])
	}
}

// writeAttrRaw 零转义直写已知安全属性（数值、枚举、布尔及已检验紧凑列表）
// 入参: name 属性名, value 安全属性值
func (x *ofdXML) writeAttrRaw(name, value string) {
	if value == "" {
		return
	}
	x.buf.WriteByte(' ')
	x.buf.WriteString(name)
	x.buf.WriteString(`="`)
	x.buf.WriteString(value)
	x.buf.WriteByte('"')
}

// writeAttrEscaped 写出需要XML转义的非空属性
// 入参: name 属性名, value 属性值
func (x *ofdXML) writeAttrEscaped(name, value string) {
	if value == "" {
		return
	}
	x.buf.WriteByte(' ')
	x.buf.WriteString(name)
	x.buf.WriteString(`="`)
	x.writeEscaped(value, false)
	x.buf.WriteByte('"')
}

// writeCompactListAttr 零分配写出紧凑数值列表属性
// 入参: name 属性名, value 坐标或矩形文本
func (x *ofdXML) writeCompactListAttr(name, value string) {
	if value == "" {
		return
	}
	if isCompactNumberList(value) {
		x.writeAttrRaw(name, value)
		return
	}
	var stack [128]byte
	out, ok := appendCompactList(stack[:0], value)
	if !ok {
		x.writeAttrEscaped(name, value)
		return
	}
	if len(out) == 0 {
		return
	}
	x.buf.WriteByte(' ')
	x.buf.WriteString(name)
	x.buf.WriteString(`="`)
	x.buf.Write(out)
	x.buf.WriteByte('"')
}

// writeCompactCTMAttr 零分配写出紧凑变换矩阵属性
// 入参: value 变换矩阵文本, omitIdentity 是否省略单位阵
func (x *ofdXML) writeCompactCTMAttr(value string, omitIdentity bool) {
	if compact, omit := isCompactCTMString(value, omitIdentity); compact {
		if !omit {
			x.writeAttrRaw("CTM", value)
		}
		return
	}
	var stack [128]byte
	out, valid, omit := appendCompactCTM(stack[:0], value, omitIdentity)
	if !valid {
		x.writeAttrEscaped("CTM", value)
		return
	}
	if omit {
		return
	}
	x.buf.WriteString(` CTM="`)
	x.buf.Write(out)
	x.buf.WriteByte('"')
}

// writeCompactDeltaAttr 零分配写出紧凑位移数组属性
// 入参: name 属性名, value 位移数组文本
func (x *ofdXML) writeCompactDeltaAttr(name, value string) {
	if value == "" {
		return
	}
	if isCompactDeltaFast(value) {
		x.writeAttrRaw(name, value)
		return
	}
	var stack [256]byte
	out, ok := appendCompactDelta(stack[:0], value)
	if !ok {
		x.writeAttrEscaped(name, value)
		return
	}
	if len(out) == 0 {
		return
	}
	x.buf.WriteByte(' ')
	x.buf.WriteString(name)
	x.buf.WriteString(`="`)
	x.buf.Write(out)
	x.buf.WriteByte('"')
}

// writeCompactNumAttr 零分配写出量化至6位小数的非零毫米属性
// 入参: name 属性名, value 数值
func (x *ofdXML) writeCompactNumAttr(name string, value float64) {
	if value == 0 {
		return
	}
	var buf [32]byte
	out := appendCompactNumber(buf[:0], value)
	x.buf.WriteByte(' ')
	x.buf.WriteString(name)
	x.buf.WriteString(`="`)
	x.buf.Write(out)
	x.buf.WriteByte('"')
}

// writeNumAttr 零分配写出非零双精度属性
// 入参: name 属性名, value 数值
func (x *ofdXML) writeNumAttr(name string, value float64) {
	if value == 0 {
		return
	}
	var buf [32]byte
	out := strconv.AppendFloat(buf[:0], value, 'g', -1, 64)
	x.buf.WriteByte(' ')
	x.buf.WriteString(name)
	x.buf.WriteString(`="`)
	x.buf.Write(out)
	x.buf.WriteByte('"')
}

// writeIntAttr 零分配写出整数属性
// 入参: name 属性名, value 整数值
func (x *ofdXML) writeIntAttr(name string, value int) {
	var buf [24]byte
	out := strconv.AppendInt(buf[:0], int64(value), 10)
	x.buf.WriteByte(' ')
	x.buf.WriteString(name)
	x.buf.WriteString(`="`)
	x.buf.Write(out)
	x.buf.WriteByte('"')
}

// writeFlagAttr 写出显式布尔属性
// 入参: name 属性名, value 布尔指针
func (x *ofdXML) writeFlagAttr(name string, value *bool) {
	if value != nil {
		if *value {
			x.writeAttrRaw(name, "true")
		} else {
			x.writeAttrRaw(name, "false")
		}
	}
}

// writeFlagDefaultAttr 省略等于规范默认值的布尔属性
// 入参: name 属性名, value 布尔指针, def 标准默认值
func (x *ofdXML) writeFlagDefaultAttr(name string, value *bool, def bool) {
	if value != nil && *value != def {
		if *value {
			x.writeAttrRaw(name, "true")
		} else {
			x.writeAttrRaw(name, "false")
		}
	}
}

// writeAlphaDefaultAttr 省略等于规范默认值255的透明度属性
// 入参: value 透明度指针
func (x *ofdXML) writeAlphaDefaultAttr(value *int) {
	if value != nil && *value != 255 {
		x.writeIntAttr("Alpha", *value)
	}
}

// token 写入XML标记并保留首个错误
// 入参: token XML标记
func (x *ofdXML) token(token xml.Token) {
	if !x.checkContext() {
		return
	}
	switch v := token.(type) {
	case xml.StartElement:
		x.buf.WriteByte('<')
		x.buf.WriteString(v.Name.Local)
		for _, attr := range v.Attr {
			x.buf.WriteByte(' ')
			x.buf.WriteString(attr.Name.Local)
			x.buf.WriteString(`="`)
			x.writeEscaped(attr.Value, false)
			x.buf.WriteByte('"')
		}
		x.buf.WriteByte('>')
		x.flushIfNeeded()
		if x.references != nil {
			x.referenceToken(v)
		}
	case xml.EndElement:
		x.buf.WriteString("</")
		x.buf.WriteString(v.Name.Local)
		x.buf.WriteByte('>')
		x.flushIfNeeded()
		if x.references != nil {
			x.referenceToken(v)
		}
	case xml.CharData:
		x.writeEscaped(string(v), false)
		x.flushIfNeeded()
		if x.references != nil {
			x.referenceToken(v)
		}
	}
}

// checkContext 保留首个编码或取消错误，高频调用每64步检查一次上下文以降低接口调度开销
// 返回: bool 是否可以继续编码
func (x *ofdXML) checkContext() bool {
	if x.err != nil {
		return false
	}
	if x.ctx != nil {
		x.ctxOps++
		if x.ctxOps&63 == 1 {
			x.err = x.ctx.Err()
		}
	}
	return x.err == nil
}

// checkContextNow 立即检查上下文是否取消
// 返回: bool 是否可以继续编码
func (x *ofdXML) checkContextNow() bool {
	if x.err == nil && x.ctx != nil {
		x.err = x.ctx.Err()
	}
	return x.err == nil
}

// referenceStart 零装箱记录标准OFD命名空间起始元素，消除ofd前缀拼接与xml.Token装箱
// 入参: localName 不含ofd前缀的元素名, attrs 元素属性列表
func (x *ofdXML) referenceStart(localName string, attrs ofdAttrs) {
	s := x.references
	if s == nil || x.err != nil {
		return
	}
	s.ctx = x.ctx
	if !s.safe {
		x.references = nil
		return
	}
	if len(s.stack) > 0 && (s.stack[0] == "RichText" || s.stack[0] == "Text" || s.stack[0] == "Table") {
		s.safe = false
		x.references = nil
		return
	}
	if localName == "CustomTags" {
		if !(len(s.stack) == 0 || len(s.stack) == 1 && s.stack[0] == "Document") {
			s.safe = false
			x.references = nil
			return
		}
	}
	ctDepth := s.customTagsDepth()
	if ctDepth >= 0 {
		if !(len(s.stack) == ctDepth+1 && localName == "CustomTag" || len(s.stack) == ctDepth+2 && s.stack[ctDepth+1] == "CustomTag" && (localName == "FileLoc" || localName == "SchemaLoc")) {
			s.safe = false
			x.references = nil
			return
		}
	} else if localName == "CustomTag" {
		s.safe = false
		x.references = nil
		return
	}
	if localName == "Extensions" || localName == "ExtendData" || localName == "Data" {
		s.safe = false
		x.references = nil
		return
	}
	if localName == "CustomTag" {
		var kind, namespace string
		for _, attr := range attrs {
			if attr.Name.Space == "" && attr.Name.Local == "TypeID" {
				kind = attr.Value
			}
			if attr.Name.Space == "" && attr.Name.Local == "NameSpace" {
				namespace = attr.Value
			}
		}
		tag := CustomTag{TypeID: kind, NameSpace: namespace}
		internalFontSafe := kind == textTagType && namespace == textNamespace || kind == richTextTagType && namespace == richTextNamespace || kind == tableTagType && namespace == tableNamespace
		if !internalFontSafe && !isKnownResourceSafeTagMeta(tag) {
			s.safe = false
			x.references = nil
			return
		}
		s.currentCustomTag = tag
		s.externalCustomTag = !internalFontSafe
	}
	if len(s.stack) == 0 {
		if s.seen {
			s.safe = false
			x.references = nil
			return
		}
		s.seen = true
		if localName == "Document" {
			if s.refs.documents == nil {
				s.refs.documents = make(map[string]bool)
			}
			s.refs.documents[s.name] = true
		}
		s.resource = localName == "Res"
		if s.resource {
			for _, attr := range attrs {
				if attr.Name.Local == "BaseLoc" {
					s.base = attr.Value
				}
			}
		}
	}
	var usage *editorFontUsage
	switch localName {
	case "Template", "PageRes", "CompositeObject", "CompositeGraphicUnit", "PageBlock":
		s.graphicIDs = nil
	}
	if len(s.fonts) != 0 {
		usage = s.fonts[len(s.fonts)-1]
		if usage != nil && (s.stack[len(s.stack)-1] == "TextCode" || s.stack[len(s.stack)-1] == "Glyphs") {
			usage.unsafe = true
		}
	}
	custom := localName == "CustomTags" || ctDepth >= 0
	root, parent := localName, ""
	if len(s.stack) != 0 {
		root, parent = s.stack[0], s.stack[len(s.stack)-1]
	}
	for _, attr := range attrs {
		attrName := attr.Name.Local
		if attr.Name.Space == "xmlns" || attrName == "xmlns" || attrName == "xmlns:ofd" || attr.Name.Space == XMLNamespace {
			continue
		}
		if attr.Name.Space != "" || custom && (localName != "CustomTag" || attrName != "TypeID" && attrName != "NameSpace") {
			s.safe = false
			x.references = nil
			return
		}
		if editorResourceReferenceKind(attrName, s.resource) != editorReferenceNone && !editorReferenceTextSafe(attr.Value) {
			s.safe = false
			x.references = nil
			return
		}
		if attrName != "ID" {
			s.refs.reference(s.name, s.base, attrName, attr.Value, s.resource)
		} else if s.resource && len(s.stack) == 2 && editorResourceElement(s.stack[1]) == localName {
			if id := editorResourceID(attr.Value); id != "" {
				if s.refs.definedIDs == nil {
					s.refs.definedIDs = make(map[string]int)
				}
				s.refs.definedIDs[id]++
			}
		} else if s.graphicIDs != nil {
			switch localName {
			case "TextObject", "PathObject", "ImageObject":
				if id := editorResourceID(attr.Value); id != "" {
					s.graphicIDs[id] = true
				}
			}
		}
		s.fileReference(root, parent, localName, attrName, attr.Value)
		if s.objects != nil && editorObjectReference(attrName) {
			id := attr.Value
			if key := editorResourceID(id); key != "" {
				id = key
			}
			s.objects[id] = true
		}
		if attrName == "Font" {
			usage = s.refs.fontUsage(attr.Value)
			if localName != "TextObject" && localName != "Text" {
				usage.unsafe = true
			}
		}
		if localName == "TextCode" && attrName == "Index" && attr.Value != "" && usage != nil {
			if err := usage.index(s.ctx, attr.Value); err != nil {
				s.safe = false
				x.references = nil
				x.checkContextNow()
				return
			}
		}
	}
	s.stack = append(s.stack, localName)
	s.fonts = append(s.fonts, usage)
	s.text.Reset()
	s.capture = editorResourceReferenceKind(localName, s.resource) != editorReferenceNone || usage != nil && (localName == "TextCode" || localName == "Glyphs")
	if len(s.stack) >= 2 && packageReference(s.stack[0], s.stack[len(s.stack)-2], localName, "") != packageReferenceNone {
		s.capture = true
	}
}

// referenceEnd 零装箱记录标准OFD命名空间结束元素
// 入参: localName 不含ofd前缀的元素名
func (x *ofdXML) referenceEnd(localName string) {
	s := x.references
	if s == nil || x.err != nil {
		return
	}
	s.ctx = x.ctx
	if !s.safe {
		x.references = nil
		return
	}
	if len(s.stack) == 0 || s.stack[len(s.stack)-1] != localName {
		s.safe = false
		x.references = nil
		return
	}
	ctDepth := s.customTagsDepth()
	if ctDepth >= 0 && len(s.stack) == ctDepth+3 && s.stack[ctDepth+1] == "CustomTag" && localName == "SchemaLoc" {
		schema := strings.TrimSpace(s.text.String())
		if schema != "" {
			if !s.externalCustomTag {
				s.safe = false
				x.references = nil
				return
			}
			s.currentCustomTag.SchemaLoc = schema
		}
	}
	if ctDepth >= 0 && len(s.stack) == ctDepth+3 && s.stack[ctDepth+1] == "CustomTag" && localName == "FileLoc" {
		if target := cleanPackagePath(resolveResourcePath(s.name, s.base, s.text.String())); target != "" {
			s.refs.addCustomTagFile(target, s.currentCustomTag)
		}
	}
	if ctDepth >= 0 && len(s.stack) == ctDepth+2 && localName == "CustomTag" {
		s.currentCustomTag = CustomTag{}
		s.externalCustomTag = false
	}
	textVal := s.text.String()
	s.refs.reference(s.name, s.base, localName, textVal, s.resource)
	if len(s.stack) >= 2 {
		root := s.stack[0]
		if ctDepth >= 0 && len(s.stack) == ctDepth+3 {
			root = "CustomTags"
		}
		s.fileReference(root, s.stack[len(s.stack)-2], localName, "", textVal)
	}
	if len(s.stack) == 3 && s.stack[0] == "DocVersion" && s.stack[1] == "FileList" && localName == "File" {
		if name := editorResourceLocation(s.name, "", textVal); name != "" {
			if s.refs.versions == nil {
				s.refs.versions = make(map[string]bool)
			}
			s.refs.versions[name] = true
		}
	}
	if s.objects != nil && (localName == "Thumbnail" || localName == "Substitution") {
		if id := editorResourceID(textVal); id != "" {
			s.objects[id] = true
		}
	}
	if localName == "Font" && strings.TrimSpace(textVal) != "" {
		s.refs.fontUsage(textVal).unsafe = true
	}
	if usage := s.fonts[len(s.fonts)-1]; usage != nil {
		if err := usage.text(s.ctx, localName, textVal); err != nil {
			s.safe = false
			x.references = nil
			x.checkContextNow()
			return
		}
	}
	s.stack = s.stack[:len(s.stack)-1]
	s.fonts = s.fonts[:len(s.fonts)-1]
	s.text.Reset()
	s.capture = false
	if len(s.stack) != 0 {
		key, usage := s.stack[len(s.stack)-1], s.fonts[len(s.fonts)-1]
		s.capture = editorResourceReferenceKind(key, s.resource) != editorReferenceNone || usage != nil && (key == "TextCode" || key == "Glyphs")
	}
}

// referenceText 零装箱记录标准OFD文本叶子元素，跳过路径指令等无引用叶子并避免CharData拷贝
// 入参: localName 不含ofd前缀的元素名, value 文本内容
func (x *ofdXML) referenceText(localName, value string) {
	s := x.references
	if s == nil || x.err != nil {
		return
	}
	if localName == "AbbreviatedData" && s.safe && len(s.stack) > 0 && s.stack[0] != "RichText" && s.stack[0] != "Text" && s.customTagsDepth() < 0 {
		top := s.stack[len(s.stack)-1]
		if top != "TextCode" && top != "Glyphs" {
			return
		}
	}
	if localName == "Glyphs" && s.safe && len(s.stack) > 0 && s.stack[0] != "RichText" && s.stack[0] != "Text" && s.customTagsDepth() < 0 {
		top := s.stack[len(s.stack)-1]
		if top != "TextCode" && top != "Glyphs" {
			if len(s.fonts) != 0 {
				if usage := s.fonts[len(s.fonts)-1]; usage != nil {
					if !editorReferenceTextSafe(value) {
						s.safe = false
						x.references = nil
						return
					}
					if err := usage.text(x.ctx, "Glyphs", value); err != nil {
						s.safe = false
						x.references = nil
						x.checkContextNow()
					}
				}
			}
			return
		}
	}
	x.referenceStart(localName, nil)
	if x.references == nil {
		return
	}
	if s.capture {
		if !editorReferenceTextSafe(value) {
			s.safe = false
			x.references = nil
			return
		}
		s.text.WriteString(value)
	}
	x.referenceEnd(localName)
}

// referenceTextCode 零装箱记录TextCode节点字体用字与可选索引属性，彻底消除CharData切片分配
// 入参: attrs 节点属性, value 已规范化的文本内容
func (x *ofdXML) referenceTextCode(attrs ofdAttrs, value string) {
	s := x.references
	if s == nil || x.err != nil {
		return
	}
	if s.safe && len(s.stack) > 0 && s.stack[0] != "RichText" && s.stack[0] != "Text" && s.customTagsDepth() < 0 {
		top := s.stack[len(s.stack)-1]
		if top != "TextCode" && top != "Glyphs" {
			var usage *editorFontUsage
			if len(s.fonts) != 0 {
				usage = s.fonts[len(s.fonts)-1]
			}
			if usage == nil {
				return
			}
			for _, attr := range attrs {
				if attr.Name.Local == "Index" && attr.Value != "" {
					if err := usage.index(x.ctx, attr.Value); err != nil {
						s.safe = false
						x.references = nil
						x.checkContextNow()
						return
					}
				}
			}
			if !editorReferenceTextSafe(value) {
				s.safe = false
				x.references = nil
				return
			}
			if err := usage.text(x.ctx, "TextCode", value); err != nil {
				s.safe = false
				x.references = nil
				x.checkContextNow()
			}
			return
		}
	}
	x.referenceStart("TextCode", attrs)
	if x.references == nil {
		return
	}
	if s.capture {
		if !editorReferenceTextSafe(value) {
			s.safe = false
			x.references = nil
			return
		}
		s.text.WriteString(value)
	}
	x.referenceEnd("TextCode")
}

// root 写入声明命名空间的根节点
// 入参: name 节点名, attrs 属性
func (x *ofdXML) root(name string, attrs ofdAttrs) {
	attrs.add("xmlns:ofd", ofdNamespace2016)
	x.start(name, attrs)
}

// start 写入节点起始标记
// 入参: name 节点名, attrs 属性
func (x *ofdXML) start(name string, attrs ofdAttrs) {
	if !x.checkContext() {
		return
	}
	x.buf.WriteString("<ofd:")
	x.buf.WriteString(name)
	for _, attr := range attrs {
		x.buf.WriteByte(' ')
		x.buf.WriteString(attr.Name.Local)
		x.buf.WriteString(`="`)
		x.writeEscaped(attr.Value, false)
		x.buf.WriteByte('"')
	}
	x.buf.WriteByte('>')
	x.flushIfNeeded()
	if x.references != nil {
		x.referenceStart(name, attrs)
	}
}

// end 写入节点结束标记
// 入参: name 节点名
func (x *ofdXML) end(name string) {
	if !x.checkContext() {
		return
	}
	x.buf.WriteString("</ofd:")
	x.buf.WriteString(name)
	x.buf.WriteByte('>')
	x.flushIfNeeded()
	if x.references != nil {
		x.referenceEnd(name)
	}
}

// text 写入文本节点
// 入参: name 节点名, value 文本
func (x *ofdXML) text(name, value string) {
	if !x.checkContext() {
		return
	}
	x.buf.WriteString("<ofd:")
	x.buf.WriteString(name)
	x.buf.WriteByte('>')
	x.writeEscaped(value, false)
	x.buf.WriteString("</ofd:")
	x.buf.WriteString(name)
	x.buf.WriteByte('>')
	x.flushIfNeeded()
	if x.references != nil {
		x.referenceText(name, value)
	}
}

// finish 完成XML输出
// 返回: error 错误信息
func (x *ofdXML) finish() error {
	if !x.checkContextNow() {
		return x.err
	}
	if !x.direct && x.buf.Len() > 0 {
		_, x.err = x.w.Write(x.buf.Bytes())
		x.buf.Reset()
	}
	return x.err
}

// object 按OFD规定顺序写出基本对象，数值与紧凑列表直写缓冲消除中间字符串分配
// 入参: object 图形对象, root 是否为根节点
func (x *ofdXML) object(object GraphicObject, root bool) {
	if !x.checkContext() {
		return
	}
	var fill, stroke *FillColor
	var actions []Action
	tagName := object.Type
	x.buf.WriteString("<ofd:")
	x.buf.WriteString(tagName)
	if root {
		x.writeAttrRaw("xmlns:ofd", ofdNamespace2016)
	}
	var refAttrs ofdAttrs
	if x.references != nil {
		refAttrs = x.attrs[:0]
	}
	switch object.Type {
	case "TextObject", "Text":
		obj := object.TextObject
		if object.Type == "TextObject" {
			x.writeAttrEscaped("ID", obj.ID)
			if x.references != nil {
				refAttrs.add("ID", obj.ID)
			}
		}
		x.writeAttrEscaped("Name", obj.Name)
		x.writeAttrEscaped("DrawParam", obj.DrawParam)
		x.writeCompactListAttr("Boundary", obj.Boundary)
		x.writeCompactCTMAttr(obj.CTM, true)
		x.writeAttrEscaped("Font", obj.Font)
		x.writeCompactNumAttr("Size", obj.Size)
		if obj.HScale != 0 && obj.HScale != 1 {
			x.writeNumAttr("HScale", obj.HScale)
		}
		if obj.WeightSet && obj.Weight == 0 {
			x.writeAttrRaw("Weight", "0")
		} else if obj.Weight != 0 {
			x.writeIntAttr("Weight", obj.Weight)
		}
		if obj.ReadDirection != 0 {
			x.writeIntAttr("ReadDirection", obj.ReadDirection)
		}
		if obj.CharDirection != 0 {
			x.writeIntAttr("CharDirection", obj.CharDirection)
		}
		if obj.LineWidth != 0 {
			x.writeNumAttr("LineWidth", obj.LineWidth)
		} else if obj.LineWidthSet {
			x.writeAttrRaw("LineWidth", "0")
		}
		if obj.MiterLimit != 0 {
			x.writeNumAttr("MiterLimit", obj.MiterLimit)
		} else if obj.MiterLimitSet {
			x.writeAttrRaw("MiterLimit", "0")
		}
		x.writeAttrEscaped("Join", obj.Join)
		x.writeAttrEscaped("Cap", obj.Cap)
		if obj.DashPatternSet {
			x.buf.WriteString(` DashPattern="`)
			x.writeEscaped(obj.DashPattern, false)
			x.buf.WriteByte('"')
		} else {
			x.writeAttrEscaped("DashPattern", obj.DashPattern)
		}
		if obj.DashOffset != nil {
			var numBuf [32]byte
			out := strconv.AppendFloat(numBuf[:0], *obj.DashOffset, 'g', -1, 64)
			x.buf.WriteString(` DashOffset="`)
			x.buf.Write(out)
			x.buf.WriteByte('"')
		}
		if obj.Italic {
			x.writeAttrRaw("Italic", "true")
		} else if obj.ItalicSet {
			x.writeAttrRaw("Italic", "false")
		}
		x.writeFlagDefaultAttr("Visible", obj.Visible, true)
		x.writeFlagDefaultAttr("Stroke", obj.Stroke, false)
		x.writeFlagDefaultAttr("Fill", obj.Fill, true)
		x.writeAlphaDefaultAttr(obj.Alpha)
		if x.references != nil {
			refAttrs.add("DrawParam", obj.DrawParam)
			refAttrs.add("Font", obj.Font)
		}
		fill, stroke = obj.FillColor, (*FillColor)(obj.StrokeColor)
		actions = obj.Actions
	case "PathObject", "Path":
		obj := object.PathObject
		if object.Type == "PathObject" {
			x.writeAttrEscaped("ID", obj.ID)
			if x.references != nil {
				refAttrs.add("ID", obj.ID)
			}
		}
		x.writeAttrEscaped("Name", obj.Name)
		x.writeAttrEscaped("DrawParam", obj.DrawParam)
		x.writeCompactListAttr("Boundary", obj.Boundary)
		x.writeCompactCTMAttr(obj.CTM, true)
		if obj.LineWidth != 0 {
			x.writeNumAttr("LineWidth", obj.LineWidth)
		} else if obj.LineWidthSet {
			x.writeAttrRaw("LineWidth", "0")
		}
		if obj.MiterLimit != 0 {
			x.writeNumAttr("MiterLimit", obj.MiterLimit)
		} else if obj.MiterLimitSet {
			x.writeAttrRaw("MiterLimit", "0")
		}
		x.writeAttrEscaped("Join", obj.Join)
		x.writeAttrEscaped("Cap", obj.Cap)
		x.writeAttrEscaped("Rule", obj.Rule)
		if obj.DashPatternSet {
			x.buf.WriteString(` DashPattern="`)
			x.writeEscaped(obj.DashPattern, false)
			x.buf.WriteByte('"')
		} else {
			x.writeAttrEscaped("DashPattern", obj.DashPattern)
		}
		if obj.DashOffset != nil {
			var numBuf [32]byte
			out := strconv.AppendFloat(numBuf[:0], *obj.DashOffset, 'g', -1, 64)
			x.buf.WriteString(` DashOffset="`)
			x.buf.Write(out)
			x.buf.WriteByte('"')
		}
		x.writeFlagDefaultAttr("Visible", obj.Visible, true)
		if object.Type == "PathObject" {
			x.writeFlagDefaultAttr("Stroke", obj.Stroke, true)
			x.writeFlagDefaultAttr("Fill", obj.Fill, false)
		} else {
			x.writeFlagAttr("Stroke", obj.Stroke)
			x.writeFlagAttr("Fill", obj.Fill)
		}
		x.writeAlphaDefaultAttr(obj.Alpha)
		if x.references != nil {
			refAttrs.add("DrawParam", obj.DrawParam)
		}
		fill, stroke = obj.FillColor, (*FillColor)(obj.StrokeColor)
		actions = obj.Actions
	case "ImageObject":
		obj := object.ImageObject
		x.writeAttrEscaped("ID", obj.ID)
		x.writeAttrEscaped("Name", obj.Name)
		x.writeCompactListAttr("Boundary", obj.Boundary)
		x.writeCompactCTMAttr(obj.CTM, false)
		x.writeAttrEscaped("ResourceID", obj.ResourceID)
		x.writeAttrEscaped("ImageMask", obj.ImageMask)
		x.writeAttrEscaped("Substitution", obj.Substitution)
		x.writeAttrEscaped("DrawParam", obj.DrawParam)
		if obj.LineWidth != 0 {
			x.writeNumAttr("LineWidth", obj.LineWidth)
		} else if obj.LineWidthSet {
			x.writeAttrRaw("LineWidth", "0")
		}
		if obj.MiterLimit != 0 {
			x.writeNumAttr("MiterLimit", obj.MiterLimit)
		} else if obj.MiterLimitSet {
			x.writeAttrRaw("MiterLimit", "0")
		}
		x.writeAttrEscaped("Join", obj.Join)
		x.writeAttrEscaped("Cap", obj.Cap)
		if obj.DashPatternSet {
			x.buf.WriteString(` DashPattern="`)
			x.writeEscaped(obj.DashPattern, false)
			x.buf.WriteByte('"')
		} else {
			x.writeAttrEscaped("DashPattern", obj.DashPattern)
		}
		if obj.DashOffset != nil {
			var numBuf [32]byte
			out := strconv.AppendFloat(numBuf[:0], *obj.DashOffset, 'g', -1, 64)
			x.buf.WriteString(` DashOffset="`)
			x.buf.Write(out)
			x.buf.WriteByte('"')
		}
		x.writeFlagDefaultAttr("Visible", obj.Visible, true)
		x.writeAlphaDefaultAttr(obj.Alpha)
		if x.references != nil {
			refAttrs.add("ID", obj.ID)
			refAttrs.add("ResourceID", obj.ResourceID)
			refAttrs.add("ImageMask", obj.ImageMask)
			refAttrs.add("Substitution", obj.Substitution)
			refAttrs.add("DrawParam", obj.DrawParam)
		}
		actions = obj.Actions
	case "CompositeObject":
		obj := object.CompositeObject
		x.writeAttrEscaped("ID", obj.ID)
		x.writeAttrEscaped("Name", obj.Name)
		x.writeCompactListAttr("Boundary", obj.Boundary)
		x.writeCompactCTMAttr(obj.CTM, true)
		x.writeAttrEscaped("ResourceID", obj.ResourceID)
		x.writeAttrEscaped("DrawParam", obj.DrawParam)
		if obj.LineWidth != 0 {
			x.writeNumAttr("LineWidth", obj.LineWidth)
		} else if obj.LineWidthSet {
			x.writeAttrRaw("LineWidth", "0")
		}
		if obj.MiterLimit != 0 {
			x.writeNumAttr("MiterLimit", obj.MiterLimit)
		} else if obj.MiterLimitSet {
			x.writeAttrRaw("MiterLimit", "0")
		}
		x.writeAttrEscaped("Join", obj.Join)
		x.writeAttrEscaped("Cap", obj.Cap)
		if obj.DashPatternSet {
			x.buf.WriteString(` DashPattern="`)
			x.writeEscaped(obj.DashPattern, false)
			x.buf.WriteByte('"')
		} else {
			x.writeAttrEscaped("DashPattern", obj.DashPattern)
		}
		if obj.DashOffset != nil {
			var numBuf [32]byte
			out := strconv.AppendFloat(numBuf[:0], *obj.DashOffset, 'g', -1, 64)
			x.buf.WriteString(` DashOffset="`)
			x.buf.Write(out)
			x.buf.WriteByte('"')
		}
		x.writeFlagDefaultAttr("Visible", obj.Visible, true)
		x.writeAlphaDefaultAttr(obj.Alpha)
		if x.references != nil {
			refAttrs.add("ID", obj.ID)
			refAttrs.add("ResourceID", obj.ResourceID)
			refAttrs.add("DrawParam", obj.DrawParam)
		}
		actions = obj.Actions
	}
	x.buf.WriteByte('>')
	x.flushIfNeeded()
	if x.references != nil {
		x.attrs = refAttrs
		x.referenceStart(tagName, refAttrs)
	}
	x.actions(actions)
	if object.Type == "ImageObject" {
		ctm := object.ImageObject.CTM
		if ctm == "" && object.ImageObject.Clips.usesObjectMatrix() {
			box, _ := ParseBox(object.ImageObject.Boundary)
			ctm = (Matrix{a: box.W, d: box.H}).String()
		}
		x.clips(object.ImageObject.Clips, ctm)
		x.border(object.ImageObject.Border)
	} else if object.Type == "CompositeObject" {
		x.clips(object.CompositeObject.Clips, object.CompositeObject.CTM)
	} else if object.Type == "PathObject" || object.Type == "Path" {
		if object.Type == "PathObject" {
			x.clips(object.PathObject.Clips, object.PathObject.CTM)
		}
		x.color("StrokeColor", stroke)
		x.color("FillColor", fill)
		x.text("AbbreviatedData", object.PathObject.AbbreviatedData)
	} else if object.Type == "TextObject" || object.Type == "Text" {
		if object.Type == "TextObject" {
			x.clips(object.TextObject.Clips, object.TextObject.CTM)
		}
		x.color("FillColor", fill)
		x.color("StrokeColor", stroke)
		transforms := object.TextObject.CGTransform
		preserveLayoutText := object.TextObject.layout != nil
		if len(transforms) == 0 {
			for _, code := range object.TextObject.TextCode {
				if x.err != nil {
					return
				}
				x.writeTextCodeDirect(code, preserveLayoutText)
			}
		} else {
			if len(transforms) > 1 {
				sorted := true
				for i := 1; i < len(transforms); i++ {
					if transforms[i].CodePosition < transforms[i-1].CodePosition {
						sorted = false
						break
					}
				}
				if !sorted {
					transforms = slices.Clone(transforms)
					slices.SortStableFunc(transforms, func(a, b CGTransform) int {
						return cmp.Compare(a.CodePosition, b.CodePosition)
					})
				}
			}
			offset, index := 0, 0
			for _, code := range object.TextObject.TextCode {
				if x.err != nil {
					return
				}
				end := offset + textCodeRuneCount(code.Value)
				for index < len(transforms) && transforms[index].CodePosition < offset {
					index++
				}
				for index < len(transforms) && transforms[index].CodePosition < end {
					if x.err != nil {
						return
					}
					transform := transforms[index]
					codeCount := transform.CodeCount
					if codeCount <= 0 {
						codeCount = 1
					}
					if maxCount := end - transform.CodePosition; maxCount > 0 && codeCount > maxCount {
						codeCount = maxCount
					}
					glyphCount := transform.GlyphCount
					if glyphCount <= 0 {
						if fields := len(strings.Fields(transform.Glyphs)); fields > 0 {
							glyphCount = fields
						} else {
							glyphCount = 1
						}
					}
					x.buf.WriteString("<ofd:CGTransform")
					x.writeIntAttr("CodePosition", transform.CodePosition-offset)
					x.writeIntAttr("CodeCount", codeCount)
					x.writeIntAttr("GlyphCount", glyphCount)
					x.buf.WriteByte('>')
					x.flushIfNeeded()
					if x.references != nil {
						x.referenceStart("CGTransform", nil)
					}
					glyphs := transform.Glyphs
					if x.glyphRemaps != nil {
						if remap := x.glyphRemaps[editorResourceID(object.TextObject.Font)]; len(remap) > 0 {
							glyphs = remapCGTransformGlyphs(glyphs, remap)
						}
					}
					x.text("Glyphs", glyphs)
					x.end("CGTransform")
					index++
				}
				x.writeTextCodeDirect(code, preserveLayoutText)
				offset = end
			}
		}
	}
	x.end(tagName)
}

// writeTextCodeDirect 零分配直写TextCode标签及其定位属性与文本内容
// 入参: code 文本编码项, preserveLayoutText 是否保留原始排版定位属性
func (x *ofdXML) writeTextCodeDirect(code TextCode, preserveLayoutText bool) {
	if !x.checkContext() {
		return
	}
	value := textCodeXMLValue(code.Value)
	x.buf.WriteString("<ofd:TextCode")
	if preserveLayoutText {
		x.writeAttrEscaped("X", code.X)
		x.writeAttrEscaped("Y", code.Y)
		x.writeAttrEscaped("DeltaX", code.DeltaX)
		x.writeAttrEscaped("DeltaY", code.DeltaY)
	} else {
		x.writeCompactListAttr("X", code.X)
		x.writeCompactListAttr("Y", code.Y)
		x.writeCompactDeltaAttr("DeltaX", code.DeltaX)
		x.writeCompactDeltaAttr("DeltaY", code.DeltaY)
	}
	x.buf.WriteByte('>')
	x.writeEscapedTextCode(value)
	x.buf.WriteString("</ofd:TextCode>")
	x.flushIfNeeded()
	if x.references != nil {
		x.referenceTextCode(nil, value)
	}
}

// clips 写出标准裁剪，将旧式随动裁剪折算为区域变换
// 入参: clips 裁剪集合，nil不输出节点, ctm 对象变换矩阵
func (x *ofdXML) clips(clips *Clips, ctm string) {
	if clips == nil || !x.checkContext() {
		return
	}
	matrix := IdentityMatrix()
	if clips.usesObjectMatrix() {
		matrix = NewMatrix(ctm)
	}
	x.start("Clips", nil)
	for _, clip := range clips.Clip {
		if x.err != nil {
			return
		}
		x.start("Clip", nil)
		for _, area := range clip.Area {
			if x.err != nil {
				return
			}
			var attrs ofdAttrs
			if clips.usesObjectMatrix() {
				area.CTM = matrix.Multiply(NewMatrix(area.CTM)).String()
			}
			attrs.add("CTM", area.CTM)
			attrs.add("DrawParam", area.DrawParam)
			for i := range area.Path {
				if x.err != nil {
					return
				}
				x.start("Area", attrs)
				x.object(GraphicObject{Type: "Path", PathObject: &area.Path[i]}, false)
				x.end("Area")
			}
			for i := range area.Text {
				if x.err != nil {
					return
				}
				x.start("Area", attrs)
				x.object(GraphicObject{Type: "Text", TextObject: &area.Text[i]}, false)
				x.end("Area")
			}
		}
		x.end("Clip")
	}
	x.end("Clips")
}

// color 写出纯色、渐变和图案，保留颜色空间与透明度
// 入参: name 节点名, color 颜色
func (x *ofdXML) color(name string, color *FillColor) {
	if color == nil || !x.checkContext() {
		return
	}
	x.buf.WriteString("<ofd:")
	x.buf.WriteString(name)
	x.writeAttrEscaped("Value", color.Value)
	x.writeAttrEscaped("ColorSpace", color.ColorSpace)
	if color.Index != nil {
		x.writeIntAttr("Index", *color.Index)
	}
	x.writeAlphaDefaultAttr(color.Alpha)
	x.buf.WriteByte('>')
	x.flushIfNeeded()
	if x.references != nil {
		var attrBuf [1]xml.Attr
		attrs := ofdAttrs(attrBuf[:0])
		attrs.add("ColorSpace", color.ColorSpace)
		x.referenceStart(name, attrs)
	}
	if color.AxialShd != nil {
		shading := color.AxialShd
		x.shading("AxialShd", shadingAttrs(shading.MapType, shading.MapUnit, shading.Extend, shading.StartPoint, shading.EndPoint), shading.Segment)
	}
	if color.RadialShd != nil {
		shading := color.RadialShd
		attrs := shadingAttrs(shading.MapType, shading.MapUnit, shading.Extend, shading.StartPoint, shading.EndPoint)
		attrs.add("StartRadius", ofdNumber(shading.StartRadius))
		attrs.add("EndRadius", ofdNumber(shading.EndRadius))
		attrs.number("Eccentricity", shading.Eccentricity)
		attrs.number("Angle", shading.Angle)
		x.shading("RadialShd", attrs, shading.Segment)
	}
	if color.Pattern != nil {
		x.pattern(color.Pattern)
	}
	if color.GouraudShd != nil {
		node := color.GouraudShd
		x.meshShading("GouraudShd", node.Extend, 0, node.Point, node.BackColor)
	}
	if color.LaGouraudShd != nil {
		node := color.LaGouraudShd
		x.meshShading("LaGouraudShd", node.Extend, node.VerticesPerRow, node.Point, node.BackColor)
	}
	x.end(name)
}

// meshShading 写出网格控制点，仅非格构渐变保存共享边标志
// 入参: name 元素名称, extend 延伸标志, columns 格构列数, points 控制点, back 背景颜色
func (x *ofdXML) meshShading(name string, extend, columns int, points []ShdPoint, back *ShdColor) {
	var attrs ofdAttrs
	if extend != 0 {
		attrs.add("Extend", strconv.Itoa(extend))
	}
	if columns != 0 {
		attrs.add("VerticesPerRow", strconv.Itoa(columns))
	}
	x.start(name, attrs)
	for _, point := range points {
		if x.err != nil {
			return
		}
		var attrs ofdAttrs
		attrs.add("X", ofdNumber(point.X))
		attrs.add("Y", ofdNumber(point.Y))
		if columns == 0 && point.EdgeFlag != 0 {
			attrs.add("EdgeFlag", strconv.Itoa(point.EdgeFlag))
		}
		x.start("Point", attrs)
		x.element("Color", point.Color)
		x.end("Point")
	}
	if back != nil {
		x.element("BackColor", *back)
	}
	x.end(name)
}

// shading 写出渐变分段，保留未显式设置的位置
// 入参: name 渐变类型, attrs 属性, segments 色标
func (x *ofdXML) shading(name string, attrs ofdAttrs, segments []ShdSegment) {
	x.start(name, attrs)
	for _, segment := range segments {
		if x.err != nil {
			return
		}
		var attrs ofdAttrs
		if !segment.positionMissing {
			attrs.add("Position", ofdNumber(segment.Position))
		}
		x.start("Segment", attrs)
		x.element("Color", segment.Color)
		x.end("Segment")
	}
	x.end(name)
}

// element 写出具有标准ofd前缀的叶子节点并同步记录资源引用
// 入参: name 元素名称, value 元素内容
func (x *ofdXML) element(name string, value any) {
	if !x.checkContext() {
		return
	}
	var attrs ofdAttrs
	switch value := value.(type) {
	case ShdColor:
		attrs.add("Value", value.Value)
		attrs.add("ColorSpace", value.ColorSpace)
		if value.Index != nil {
			attrs.add("Index", strconv.Itoa(*value.Index))
		}
		attrs.alphaDefault(value.Alpha)
	case *Dest:
		var err error
		attrs, err = value.attributes()
		if err != nil {
			x.err = err
			return
		}
	case *GotoBookmark:
		attrs = ofdAttrs{{Name: xml.Name{Local: "Name"}, Value: value.Name}}
	case *URI:
		attrs = ofdAttrs{{Name: xml.Name{Local: "URI"}, Value: value.URI}}
		attrs.add("Base", value.Base)
		attrs.add("Target", value.Target)
	case *GotoA:
		attrs = ofdAttrs{{Name: xml.Name{Local: "AttachID"}, Value: value.AttachID}}
		attrs.flag("NewWindow", value.NewWindow)
	case *Sound:
		attrs = ofdAttrs{{Name: xml.Name{Local: "ResourceID"}, Value: value.ResourceID}}
		if value.Volume != nil {
			attrs.add("Volume", strconv.Itoa(*value.Volume))
		}
		if value.Repeat {
			attrs.add("Repeat", "true")
		}
		if value.Synchronous {
			attrs.add("Synchronous", "true")
		}
	case *Movie:
		attrs = ofdAttrs{{Name: xml.Name{Local: "ResourceID"}, Value: value.ResourceID}}
		attrs.add("Operator", value.Operator)
	default:
		x.err = fmt.Errorf("unsupported OFD XML element %s (%T)", name, value)
		return
	}
	x.start(name, attrs)
	x.end(name)
}

// border 写出图片边框及其绘制颜色
// 入参: border 边框，nil不输出节点
func (x *ofdXML) border(border *ImageBorder) {
	if border == nil || !x.checkContext() {
		return
	}
	var attrs ofdAttrs
	if border.LineWidth != nil {
		attrs.add("LineWidth", ofdNumber(*border.LineWidth))
	}
	attrs.number("HorizonalCornerRadius", border.HorizonalCornerRadius)
	attrs.number("VerticalCornerRadius", border.VerticalCornerRadius)
	attrs.number("DashOffset", border.DashOffset)
	attrs.add("DashPattern", border.DashPattern)
	x.start("Border", attrs)
	x.color("BorderColor", (*FillColor)(border.BorderColor))
	x.end("Border")
}

// pattern 写出图案单元，保留对象绘制顺序
// 入参: pattern 图案
func (x *ofdXML) pattern(pattern *Pattern) {
	if !x.checkContext() {
		return
	}
	var attrs ofdAttrs
	attrs.number("Width", pattern.Width)
	attrs.number("Height", pattern.Height)
	attrs.number("XStep", pattern.XStep)
	attrs.number("YStep", pattern.YStep)
	attrs.add("ReflectMethod", pattern.ReflectMethod)
	attrs.add("RelativeTo", pattern.RelativeTo)
	attrs.add("CTM", pattern.CTM)
	x.start("Pattern", attrs)
	var content ofdAttrs
	content.add("Thumbnail", pattern.CellContent.Thumbnail)
	x.start("CellContent", content)
	if len(pattern.CellContent.Objects) != 0 {
		x.graphicObjects(pattern.CellContent.Objects, pattern.CellContent.PageBlock)
	} else {
		for i := range pattern.CellContent.TextObject {
			x.object(GraphicObject{Type: "TextObject", TextObject: &pattern.CellContent.TextObject[i]}, false)
		}
		for i := range pattern.CellContent.PathObject {
			x.object(GraphicObject{Type: "PathObject", PathObject: &pattern.CellContent.PathObject[i]}, false)
		}
		for i := range pattern.CellContent.ImageObject {
			x.object(GraphicObject{Type: "ImageObject", ImageObject: &pattern.CellContent.ImageObject[i]}, false)
		}
		for i := range pattern.CellContent.CompositeObject {
			x.object(GraphicObject{Type: "CompositeObject", CompositeObject: &pattern.CellContent.CompositeObject[i]}, false)
		}
		x.graphicObjects(nil, pattern.CellContent.PageBlock)
	}
	x.end("CellContent")
	x.end("Pattern")
}

// actions 写出对象动作及精确点击区域，不检查链接可达性
// 入参: actions 动作列表
func (x *ofdXML) actions(actions []Action) {
	if len(actions) == 0 || !x.checkContext() {
		return
	}
	x.start("Actions", nil)
	for _, action := range actions {
		if x.err != nil {
			return
		}
		var attrs ofdAttrs
		attrs.add("Event", action.Event)
		x.start("Action", attrs)
		if action.Region != nil {
			x.start("Region", nil)
			for _, area := range action.Region.Area {
				if x.err != nil {
					return
				}
				x.start("Area", ofdAttrs{{Name: xml.Name{Local: "Start"}, Value: area.Start}})
				for _, command := range area.Command {
					if x.err != nil {
						return
					}
					if !validRegionCommandType(command.Type) {
						x.err = fmt.Errorf("invalid region command type: %q", command.Type)
						return
					}
					var attrs ofdAttrs
					if command.Type == "Arc" && command.EllipseSize == "" {
						attrs = append(attrs, xml.Attr{Name: xml.Name{Local: "EllipseSize"}})
					}
					for _, pair := range [][2]string{{"Point1", command.Point1}, {"Point2", command.Point2}, {"Point3", command.Point3}, {"EllipseSize", command.EllipseSize}, {"RotationAngle", command.RotationAngle}, {"LargeArc", command.LargeArc}, {"SweepDirection", command.SweepDirection}, {"EndPoint", command.EndPoint}} {
						attrs.add(pair[0], pair[1])
					}
					x.start(command.Type, attrs)
					x.end(command.Type)
				}
				x.end("Area")
			}
			x.end("Region")
		}
		if action.Goto != nil {
			x.start("Goto", nil)
			if dest := action.Goto.Dest; dest != nil {
				x.element("Dest", dest)
			}
			if action.Goto.Bookmark != nil {
				x.element("Bookmark", action.Goto.Bookmark)
			}
			x.end("Goto")
		}
		if action.URI != nil {
			x.element("URI", action.URI)
		}
		if action.GotoA != nil {
			x.element("GotoA", action.GotoA)
		}
		if action.Sound != nil {
			x.element("Sound", action.Sound)
		}
		if action.Movie != nil {
			x.element("Movie", action.Movie)
		}
		x.end("Action")
	}
	x.end("Actions")
}

// add 添加非空属性
// 入参: name 属性名, value 属性值
func (a *ofdAttrs) add(name, value string) {
	if value != "" {
		*a = append(*a, xml.Attr{Name: xml.Name{Local: name}, Value: value})
	}
}

// number 添加非零数值属性
// 入参: name 属性名, value 数值
func (a *ofdAttrs) number(name string, value float64) {
	if value != 0 {
		a.add(name, ofdNumber(value))
	}
}

// compactNumber 添加量化至至多6位小数的非零毫米数值属性
// 入参: name 属性名, value 毫米数值
func (a *ofdAttrs) compactNumber(name string, value float64) {
	if value != 0 {
		a.add(name, ofdCompactNumber(value))
	}
}

// flag 添加显式布尔属性
// 入参: name 属性名, value 布尔值
func (a *ofdAttrs) flag(name string, value *bool) {
	if value != nil {
		a.add(name, strconv.FormatBool(*value))
	}
}

// flagDefault 省略等于GB/T 33190规范默认值的布尔属性
// 入参: name 属性名, value 布尔值, def 标准默认值
func (a *ofdAttrs) flagDefault(name string, value *bool, def bool) {
	if value != nil && *value != def {
		a.add(name, strconv.FormatBool(*value))
	}
}

// alpha 添加显式透明度
// 入参: value 透明度
func (a *ofdAttrs) alpha(value *int) {
	if value != nil {
		a.add("Alpha", strconv.Itoa(*value))
	}
}

// alphaDefault 省略等于规范默认值255的不透明度属性
// 入参: value 透明度
func (a *ofdAttrs) alphaDefault(value *int) {
	if value != nil && *value != 255 {
		a.add("Alpha", strconv.Itoa(*value))
	}
}

// copySnapshotArchive 复用条目未变的独立压缩包，取消或失败不发布缓存
// 入参: ctx 取消Context, source 原压缩包
// 返回: *zip.Reader 独立压缩包, error 复制错误
func (e *Editor) copySnapshotArchive(ctx context.Context, source *zip.Reader) (*zip.Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cached := e.snapshotArchive; cached != nil && slices.Equal(cached.files, source.File) {
		if cached.retained != nil {
			if archive, ok := cached.retained.get(0); ok {
				return archive, nil
			}
		}
		if archive := cached.archive.Value(); archive != nil {
			return archive, nil
		}
	}
	limit := e.runtime.snapshotSpillLimit()
	data := &editorSnapshotBuffer{spillLimit: limit, encryptSpill: e.encryption != nil}
	cleanupData := true
	defer func() {
		if cleanupData {
			_ = data.Close()
		}
	}()
	var count int64
	archive := zip.NewWriter(convertWriter{ctx: ctx, writer: data, count: &count})
	configureArchive(archive, CompressionOptions{})
	for _, file := range source.File {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if strings.HasSuffix(file.Name, "/") {
			continue
		}
		if err := archive.Copy(file); err != nil {
			return nil, err
		}
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	reader, err := newSnapshotZipReader(data)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanupData = false
	cached := &editorSnapshotArchive{files: slices.Clone(source.File), archive: weak.Make(reader)}
	if limit > 0 && data.temp == nil && int64(len(data.chunks)) <= limit/editorSnapshotChunkSize {
		cached.retained = newRenderCache[int, *zip.Reader](e.runtime, editorSnapshotArchiveLimit)
		cached.retained.limit = int(min(limit, int64(int(^uint(0)>>1)-1)))
		cached.retained.put(0, reader, len(data.chunks)*editorSnapshotChunkSize)
	}
	e.snapshotArchive = cached
	return reader, nil
}

// saveOutput 使用输出事务提交文档并释放失败事务
// 入参: ctx 取消Context, target 保存目标, options 输出配置
// 返回: int64 输出字节数, error 保存错误
func (e *Editor) saveOutput(ctx context.Context, target Output, options WriteOptions) (n int64, err error) {
	if target == nil {
		return 0, ErrSaveTarget
	}
	if _, err := normalizeDocumentFormat(options.Format); err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	writer, err := target.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, writer.Abort())
		}
	}()
	n, err = e.WriteToWithOptions(ctx, writer, options)
	if err != nil {
		return n, err
	}
	if err = ctx.Err(); err != nil {
		return n, err
	}
	return n, writer.Commit()
}

// writePagesTo 按指定顺序将页面另存为独立OFD，不修改当前文档或撤销记录
// 保留描述信息并生成新文档标识，迁移相关资源、目录、注释和签章外观，移除指向未选页面的跳转
// 快照只准备所选页面，关联引用由页面导入流程统一筛选，沿用当前后端及字体来源
// 签名凭据不代表另存文件验签有效；进度与取消复用OnWriteProgress，另含snapshot、ids和commit阶段
// 入参: writer 输出流, indexes 从0开始的页面索引，不可重复或为空
// 返回: int64 已写入字节数, error 错误信息
func (e *Editor) writePagesTo(writer io.Writer, indexes []int) (int64, error) {
	ctx := context.Background()
	if e.output != nil {
		ctx = e.output.ctx
	}
	if len(indexes) == 0 {
		return 0, fmt.Errorf("no pages selected")
	}
	if err := e.validatePageIndexes(indexes); err != nil {
		return 0, err
	}
	progress := editorProgress(e.OnWriteProgress).withContext(ctx)
	if err := progress.report("snapshot", 0, 0); err != nil {
		return 0, err
	}
	snapshot := *e
	snapshot.pages = make([]PageContent, len(indexes))
	if e.source != nil {
		source := *e.source
		source.pages = make(map[string]*editorSourcePage, len(indexes))
		source.annotationPages = nil
		for _, index := range indexes {
			id := e.pages[index].ID
			if page := e.source.pages[id]; page != nil {
				source.pages[id] = page
			}
		}
		snapshot.source = &source
	}
	positions := make([]int, len(indexes))
	for i, index := range indexes {
		snapshot.pages[i] = e.pages[index]
		positions[i] = i
	}
	if err := snapshot.compressPatternPaints(); err != nil {
		return 0, err
	}
	reader, _, err := snapshot.snapshotReader(ctx, progress)
	if err != nil {
		return 0, err
	}
	defer reader.Close()
	selected := NewEditor()
	selected.SetCompatibility(e.compatibility)
	selected.SetRenderBackends(e.backends)
	selected.SetFontDirs(e.fontDirs...)
	selected.SetFontFS(e.fontFS...)
	selected.encryption = e.encryption
	selected.syncEncryptionHold()
	defer selected.Close()
	selected.optimizedImages = maps.Clone(e.optimizedImages)
	id := selected.Info.DocID
	selected.Info = cloneEditorData(e.Info)
	selected.Info.DocID = id
	selected.Info.Cover = ""
	selected.OnWriteProgress = e.OnWriteProgress
	if _, err := selected.ImportPagesContext(ctx, reader, positions, 0, PageImportOptions{Outlines: true, OnProgress: e.OnWriteProgress}); err != nil {
		return 0, err
	}
	if e.Info.Cover != "" {
		coverPath := cleanPackagePath(resolveResourcePath("OFD.xml", "", e.Info.Cover))
		if validPackagePath(coverPath) {
			if coverData, coverErr := reader.readFileViewContext(ctx, coverPath); coverErr == nil {
				targetCover := packageAvailableName(selected.source.reader, selected.source.reader.files, selected.packageName(path.Join("Res", path.Base(coverPath))))
				selected.source.reader.files[targetCover] = bytes.Clone(coverData)
				selected.source.reader.ensureFileNames()[targetCover] = true
				selected.Info.Cover = "/" + targetCover
			}
		}
	}
	if e.output != nil {
		return selected.WriteToWithOptions(e.output.ctx, writer, WriteOptions{Compression: e.output.options})
	}
	return selected.WriteTo(writer)
}

// spillStagedBytes 将单页编码结果流式落盘至临时文件并释放堆内存，敏感模式下以一次性SM4-CTR密流落盘
// 入参: raw 待落盘字节, method ZIP存储方式, size 未压缩字节数, checksum IEEE CRC32校验值, encrypt 是否加密落盘
// 返回: *editorStagedPage 落盘句柄, error 创建或写入错误
func spillStagedBytes(raw []byte, method uint16, size uint64, checksum uint32, encrypt bool) (*editorStagedPage, error) {
	var key []byte
	var nonce [8]byte
	var block cipher.Block
	if encrypt {
		key = make([]byte, sm4.BlockSize)
		if _, err := rand.Read(key); err != nil {
			clear(key)
			return nil, err
		}
		if _, err := rand.Read(nonce[:]); err != nil {
			clear(key)
			clear(nonce[:])
			return nil, err
		}
		var err error
		if block, err = sm4.NewCipher(key); err != nil {
			clear(key)
			clear(nonce[:])
			return nil, err
		}
	}
	f, err := os.CreateTemp("", "ofdgo-stage-*.tmp")
	if err != nil {
		clear(key)
		clear(nonce[:])
		return nil, err
	}
	filePath := f.Name()
	var writeErr error
	if block != nil {
		_, writeErr = writeSnapshotFile(f, block, nonce, 0, raw)
	} else {
		_, writeErr = f.Write(raw)
	}
	closeErr := f.Close()
	if writeErr != nil {
		clear(key)
		clear(nonce[:])
		_ = os.Remove(filePath)
		return nil, writeErr
	}
	if closeErr != nil {
		clear(key)
		clear(nonce[:])
		_ = os.Remove(filePath)
		return nil, closeErr
	}
	return &editorStagedPage{
		filePath: filePath,
		key:      key,
		nonce:    nonce,
		block:    block,
		method:   method,
		size:     size,
		compSize: uint64(len(raw)),
		checksum: checksum,
	}, nil
}

// encodeParallelPage 在工作协程内完成单页XML编码、可选引用扫描、CRC32校验及Deflate压缩，超预算自动落盘
// 入参: ctx 取消上下文, e 编辑器只读快照, page 页面内容, name 包内路径, withHeader 是否写XML头, needScan 是否同步引用扫描, boundGraphicIDs 是否采集图元编号, storeOnly 是否仅存储不压缩, deflater 复用压缩器, xmlBuf 复用XML缓冲, compBuf 复用压缩缓冲, inFlight 累计堆内存计数
// 返回: *editorStagedPage 预压缩页句柄, *editorReferenceScan 引用扫描结果, error 编码或取消错误
func encodeParallelPage(ctx context.Context, e *Editor, page PageContent, name string, withHeader, needScan, boundGraphicIDs, storeOnly bool, deflater *flate.Writer, xmlBuf, compBuf *bytes.Buffer, inFlight *atomic.Int64) (*editorStagedPage, *editorReferenceScan, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var scan *editorReferenceScan
	if needScan {
		scan = &editorReferenceScan{
			refs: &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)},
			name: name,
			safe: true,
		}
		if boundGraphicIDs {
			scan.graphicIDs = make(map[string]bool)
		}
	}
	checkRemoved := len(e.removedPages) != 0
	var rawComp []byte
	var size uint64
	var checksum uint32
	method := uint16(zip.Deflate)
	if storeOnly || checkRemoved {
		if xmlBuf.Cap() > editorStreamPageBufferLimit {
			*xmlBuf = bytes.Buffer{}
		} else {
			xmlBuf.Reset()
		}
		x := acquireOFDXML(xmlBuf, withHeader)
		x.ctx = ctx
		x.references = scan
		x.glyphRemaps = e.writeGlyphRemaps
		x.page(page)
		err := x.finish()
		releaseOFDXML(x)
		if err != nil {
			return nil, nil, err
		}
		raw := xmlBuf.Bytes()
		if checkRemoved && bytes.Contains(raw, []byte("PageID")) {
			pruned, pruneErr := pruneCreatedPageReferences(ctx, raw, e.removedPages)
			if pruneErr != nil {
				return nil, nil, pruneErr
			}
			if !bytes.Equal(pruned, raw) {
				raw = pruned
				if scan != nil {
					rescan := &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}
					_, safe := rescan.scanContext(ctx, bytes.NewReader(raw), name)
					scan.refs, scan.safe, scan.seen, scan.stack = rescan, safe, safe, nil
				}
			}
		}
		size = uint64(len(raw))
		checksum = crc32.ChecksumIEEE(raw)
		if storeOnly {
			method = zip.Store
			rawComp = raw
		} else {
			if compBuf.Cap() > editorStreamPageBufferLimit {
				*compBuf = bytes.Buffer{}
			} else {
				compBuf.Reset()
			}
			deflater.Reset(compBuf)
			if _, err := deflater.Write(raw); err != nil {
				return nil, nil, err
			}
			if err := deflater.Close(); err != nil {
				return nil, nil, err
			}
			rawComp = compBuf.Bytes()
		}
	} else {
		if compBuf.Cap() > editorStreamPageBufferLimit {
			*compBuf = bytes.Buffer{}
		} else {
			compBuf.Reset()
		}
		deflater.Reset(compBuf)
		output := editorPageEncoding{writer: deflater}
		x := acquireOFDXML(&output, withHeader)
		x.ctx = ctx
		x.references = scan
		x.glyphRemaps = e.writeGlyphRemaps
		x.page(page)
		err := x.finish()
		releaseOFDXML(x)
		if err != nil {
			return nil, nil, err
		}
		if err := deflater.Close(); err != nil {
			return nil, nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		size = output.size
		checksum = output.checksum
		rawComp = compBuf.Bytes()
	}
	outLen := int64(len(rawComp))
	if outLen >= editorStagedFileThreshold || inFlight.Load()+outLen > ofdParallelPageMemBudget {
		staged, err := spillStagedBytes(rawComp, method, size, checksum, e.disallowPlaintextSpill())
		if err != nil {
			return nil, nil, err
		}
		return staged, scan, nil
	}
	copied := bytes.Clone(rawComp)
	inFlight.Add(outLen)
	return &editorStagedPage{
		data:     copied,
		method:   method,
		size:     size,
		compSize: uint64(outLen),
		checksum: checksum,
	}, scan, nil
}

// encodePagesParallel 在有界并发滑动窗口内并行执行页XML编码与Deflate压缩，并严格按确定页序交付主协程拼装
// 入参: ctx 取消上下文, pages 待编码页面切片, names 对应包内路径切片, withHeader 是否写XML头, needScan 是否执行引用扫描, boundMask 可选页级图元编号采集掩码, progress 进度回调, onPage 确定页序消费回调
// 返回: error 首个编码、写入或取消错误
func (e *Editor) encodePagesParallel(ctx context.Context, pages []PageContent, names []string, withHeader, needScan bool, boundMask []bool, progress editorProgress, onPage func(index int, name string, staged *editorStagedPage, scan *editorReferenceScan) error) error {
	total := len(pages)
	if total == 0 {
		return nil
	}
	workers := min(conversionWorkers(ctx), ofdParallelPageMaxWorkers)
	if workers < 1 {
		workers = 1
	}
	if workers > total {
		workers = total
	}
	window := min(total, workers*2)
	storeOnly := e.output != nil && e.output.storeOnly
	optimize := e.output != nil && e.output.options.Mode != CompressionUnchanged
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int, window)
	slots := make([]chan ofdParallelPageResult, window)
	for i := range slots {
		slots[i] = make(chan ofdParallelPageResult, 1)
	}
	var inFlight atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var deflater *flate.Writer
			if !storeOnly {
				if optimize {
					deflater = acquireOutputDeflater(io.Discard)
					defer releaseOutputDeflater(deflater)
				} else {
					deflater = acquireDefaultDeflater(io.Discard)
					defer releaseDefaultDeflater(deflater)
				}
			}
			var xmlBuf, compBuf bytes.Buffer
			for idx := range jobs {
				bound := boundMask != nil && boundMask[idx]
				staged, scan, err := encodeParallelPage(runCtx, e, pages[idx], names[idx], withHeader, needScan, bound, storeOnly, deflater, &xmlBuf, &compBuf, &inFlight)
				slots[idx%window] <- ofdParallelPageResult{name: names[idx], staged: staged, scan: scan, err: err}
			}
		}()
	}
	submitted := 0
	for submitted < window {
		jobs <- submitted
		submitted++
	}
	var firstErr error
	for i := 0; i < submitted; i++ {
		res := <-slots[i%window]
		if firstErr == nil {
			if progress != nil {
				if err := progress.report("pages", i, total); err != nil {
					firstErr = err
					cancel()
				}
			}
			if firstErr == nil {
				if res.err != nil {
					firstErr = res.err
					cancel()
				} else if err := onPage(i, res.name, res.staged, res.scan); err != nil {
					firstErr = err
					cancel()
				}
			}
		}
		if res.staged != nil {
			if len(res.staged.data) > 0 {
				inFlight.Add(-int64(len(res.staged.data)))
			}
			if firstErr != nil {
				res.staged.cleanup()
			}
		}
		if firstErr == nil && submitted < total {
			jobs <- submitted
			submitted++
		}
	}
	close(jobs)
	wg.Wait()
	return firstErr
}

// writePlaintext 写出未加密包，供显式明文输出与加密封装共用
// 入参: writer 输出流
// 返回: int64 写入字节数, error 错误信息
func (e *Editor) writePlaintext(writer io.Writer) (int64, error) {
	ctx := context.Background()
	if e.output != nil {
		ctx = e.output.ctx
	}
	if err := e.validate(); err != nil {
		return 0, err
	}
	progress := editorProgress(e.OnWriteProgress)
	defer func() { e.writeGlyphRemaps = nil }()
	fonts, err := e.subsetFontsWithTemplates(progress)
	if err != nil {
		return 0, err
	}
	if e.source != nil {
		return e.writeSource(writer, fonts, progress)
	}
	if err := progress.report("write", 0, 0); err != nil {
		return 0, err
	}
	output := &ofdCountingWriter{writer: writer}
	buffered, bw := acquireBufferedOutput(output)
	defer releaseBufferedOutput(bw)
	archive := zip.NewWriter(buffered)
	var compOpts CompressionOptions
	if e.output != nil {
		compOpts = e.output.options
	}
	configureArchive(archive, compOpts)
	flushOutput := func(err error) (int64, error) {
		if err == nil && bw != nil {
			err = bw.Flush()
		}
		return output.count, err
	}
	if e.output != nil && e.output.options.Mode != CompressionUnchanged {
		if len(e.origins) == 0 {
			_, err := e.writeStreamingCompressed(ctx, archive, output, fonts, progress)
			return flushOutput(err)
		}
		parts := make(map[string][]byte)
		err := e.writeParts(ctx, func(name string, data []byte, _ bool) error {
			if subset, ok := fonts[name]; ok {
				data = subset
			}
			parts[name] = bytes.Clone(data)
			return nil
		}, progress)
		if err != nil {
			return 0, err
		}
		removed := make(map[string]bool)
		if err := e.compressResourceParts(parts, nil, removed); err != nil {
			return 0, err
		}
		partCount := 0
		var partBytes uint64
		for name, data := range parts {
			if removed[cleanPackagePath(name)] {
				continue
			}
			partCount++
			partBytes += uint64(len(data))
		}
		pipeline := newZipParallelWriterWithHint(e, archive, ctx, true, partCount, partBytes, true)
		defer pipeline.close()
		for _, name := range slices.Sorted(maps.Keys(parts)) {
			if removed[cleanPackagePath(name)] {
				continue
			}
			header := zip.FileHeader{Name: name, Method: outputEntryMethod(name, parts[name])}
			if pipeline != nil {
				if err := pipeline.submitEntry(header, parts[name]); err != nil {
					return output.count, err
				}
			} else if err := e.writeOutputEntry(archive, header, parts[name]); err != nil {
				return output.count, err
			}
		}
		if pipeline != nil {
			if err := pipeline.flush(); err != nil {
				return output.count, err
			}
			pipeline.close()
		}
		err = archive.Close()
		return flushOutput(err)
	}
	pipeline := newZipParallelWriterAll(e, archive, ctx)
	defer pipeline.close()
	var parallelPages func(context.Context, editorProgress) error
	if len(e.origins) == 0 && len(e.pages) >= ofdParallelPageMinCount && conversionWorkers(ctx) > 1 {
		parallelPages = func(pageCtx context.Context, pageProgress editorProgress) error {
			if pipeline != nil {
				if err := pipeline.flush(); err != nil {
					return err
				}
			}
			dir := e.packageDirectory()
			names := make([]string, len(e.pages))
			for i, page := range e.pages {
				names[i] = packagePagePath(dir, page.ID)
			}
			if err := e.encodePagesParallel(pageCtx, e.pages, names, true, false, nil, pageProgress, func(_ int, name string, staged *editorStagedPage, _ *editorReferenceScan) error {
				defer staged.cleanup()
				return e.writeStagedPage(archive, zip.FileHeader{Name: name}, staged)
			}); err != nil {
				return err
			}
			return pageProgress.report("pages", len(e.pages), len(e.pages))
		}
	}
	err = e.writePartsWithPageWriter(ctx, func(name string, data []byte, compressed bool) error {
		if subset, ok := fonts[name]; ok {
			data = subset
		}
		method := uint16(zip.Deflate)
		if e.output != nil && e.output.storeOnly || compressed || isPrecompressedOutputData(name, data) {
			method = zip.Store
		}
		header := zip.FileHeader{Name: name, Method: method}
		if pipeline != nil {
			return pipeline.submitEntry(header, data)
		}
		return e.writeOutputEntry(archive, header, data)
	}, progress, true, false, nil, parallelPages)
	if err == nil && pipeline != nil {
		err = pipeline.flush()
		pipeline.close()
	}
	if err == nil {
		err = archive.Close()
	}
	return flushOutput(err)
}

// reader 生成内存快照，保存时复用准备进度，预览时不触发回调
// 入参: progress 准备进度回调
// 返回: *Reader 阅读器, error 错误信息
func (e *Editor) reader(progress editorProgress) (*Reader, error) {
	ctx := context.Background()
	if e.output != nil {
		ctx = e.output.ctx
	}
	if e.pendingImport != nil {
		if err := e.EnsureComplete(ctx); err != nil {
			return nil, err
		}
	}
	return e.readerContext(ctx, progress)
}

// readerContext 准备可取消的内存快照，版本隔离沿用调用方Context
// 入参: ctx 取消Context, progress 准备进度回调
// 返回: *Reader 独立快照, error 准备或取消错误
func (e *Editor) readerContext(ctx context.Context, progress editorProgress) (result *Reader, err error) {
	result, _, err = e.readerWithOptions(ctx, progress, false)
	return result, err
}

// snapshotReader 准备包含普通文字排版标引同步结果的导出快照
// 入参: ctx 取消Context, progress 准备进度回调
// 返回: *Reader 独立快照, map[string]bool 已淘汰的旧标引路径, error 准备或取消错误
func (e *Editor) snapshotReader(ctx context.Context, progress editorProgress) (*Reader, map[string]bool, error) {
	return e.readerWithOptions(ctx, progress, true)
}

// readerWithOptions 按预览或导出要求生成内存快照，预览模式保持原CustomTags下标不变
// 入参: ctx 取消Context, progress 准备进度回调, syncText 是否同步普通文字标引
// 返回: *Reader 独立快照, map[string]bool 已淘汰的旧标引路径, error 准备或取消错误
func (e *Editor) readerWithOptions(ctx context.Context, progress editorProgress, syncText bool) (result *Reader, retired map[string]bool, err error) {
	uncompacted := e.source == nil || !e.canSkipResourceCompaction(e.source.reader) || e.hasEmbeddedSessionFonts()
	defer func() {
		if result != nil {
			result.pdfDestinations = e.pdfDestinations.clone()
			result.bindEncryptionHold()
			result.uncompactedFonts = uncompacted
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	progress = progress.withContext(ctx)
	if err := e.validate(); err != nil {
		return nil, nil, err
	}
	if e.source != nil {
		res, ret, srcErr := e.sourceReader(ctx, progress, syncText)
		if srcErr == nil && res != nil && !syncText && e.pendingImport != nil {
			hasPending := false
			for _, page := range e.pages {
				if !e.isPendingPageReady(page.ID) {
					hasPending = true
					break
				}
			}
			if hasPending {
				ready := make(map[string]bool, len(e.pages))
				for _, page := range e.pages {
					if e.isPendingPageReady(page.ID) {
						ready[page.ID] = true
					}
				}
				res.pageReady = ready
			}
		}
		return res, ret, srcErr
	}
	r := &Reader{files: make(map[string][]byte), memoryID: e.ensureMemoryID(), encryption: e.encryption, runtime: e.runtime, compatibility: e.compatibility}
	if !syncText && len(e.origins) == 0 && len(e.removedPages) == 0 && len(e.writeGlyphRemaps) == 0 {
		if err := e.writePartsWithOptions(ctx, func(name string, data []byte, _ bool) error {
			r.files[name] = data
			return nil
		}, progress, true, true, nil); err != nil {
			return nil, nil, err
		}
		if err := r.initRootContext(ctx); err != nil {
			return nil, nil, err
		}
		if _, err := r.docContext(ctx); err != nil {
			return nil, nil, err
		}
		fileNames := r.ensureFileNames()
		r.memPages = make(map[string]*PageContent, len(r.doc.Pages.Page))
		hasPending := false
		if e.pendingImport != nil {
			for _, page := range e.pages {
				if !e.isPendingPageReady(page.ID) {
					hasPending = true
					break
				}
			}
		}
		if hasPending {
			r.pageReady = make(map[string]bool, len(r.doc.Pages.Page))
		}
		for i, page := range r.doc.Pages.Page {
			name := cleanPackagePath(r.ResPath(page.BaseLoc))
			if hasPending && !e.isPendingPageReady(e.pages[i].ID) {
				r.pageHeaders.put(name, PageContent{Area: e.pages[i].Area, Template: slices.Clone(e.pages[i].Template), PageRes: slices.Clone(e.pages[i].PageRes)}, nil)
				continue
			}
			memPage, err := cloneMemoryPageContent(ctx, e.pages[i])
			if err != nil {
				return nil, nil, err
			}
			r.memPages[name] = memPage
			fileNames[name] = true
			if hasPending {
				r.pageReady[page.ID] = true
			}
			r.pageHeaders.put(name, PageContent{Area: memPage.Area, Template: slices.Clone(memPage.Template), PageRes: slices.Clone(memPage.PageRes)}, nil)
		}
		return r, nil, nil
	}
	pages := maps.Clone(e.previewPages)
	if pages == nil {
		pages = make(map[string][]byte)
	}
	if err := e.writePartsWithPages(ctx, func(name string, data []byte, _ bool) error {
		r.files[name] = data
		return nil
	}, progress, true, pages); err != nil {
		return nil, nil, err
	}
	if err := r.initRootContext(ctx); err != nil {
		return nil, nil, err
	}
	if _, err := r.docContext(ctx); err != nil {
		return nil, nil, err
	}
	for i, page := range r.doc.Pages.Page {
		name := r.ResPath(page.BaseLoc)
		r.pageHeaders.put(name, PageContent{Area: e.pages[i].Area, Template: slices.Clone(e.pages[i].Template), PageRes: slices.Clone(e.pages[i].PageRes)}, r.files[name])
	}
	e.previewPages = pages
	return r, nil, nil
}

// skeletonReader 为渐进PDF导入创建不含未就绪页面XML的常驻骨架阅读器
// 入参: ctx 取消Context
// 返回: *Reader 骨架阅读器, error 构建或取消错误
func (e *Editor) skeletonReader(ctx context.Context) (*Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := e.validate(); err != nil {
		return nil, err
	}
	if e.source != nil || len(e.origins) != 0 {
		return e.readerContext(ctx, nil)
	}
	r := &Reader{files: make(map[string][]byte), memoryID: e.ensureMemoryID(), encryption: e.encryption, runtime: e.runtime, compatibility: e.compatibility}
	if err := e.writePartsWithPages(ctx, func(name string, data []byte, _ bool) error {
		r.files[name] = data
		return nil
	}, nil, false, nil); err != nil {
		return nil, err
	}
	if err := r.initRootContext(ctx); err != nil {
		return nil, err
	}
	if _, err := r.docStructureContext(ctx); err != nil {
		return nil, err
	}
	r.pdfDestinations = e.pdfDestinations.clone()
	for i, page := range r.doc.Pages.Page {
		name := r.ResPath(page.BaseLoc)
		r.pageHeaders.put(name, PageContent{Area: e.pages[i].Area, Template: slices.Clone(e.pages[i].Template), PageRes: slices.Clone(e.pages[i].PageRes)}, nil)
	}
	r.bindEncryptionHold()
	return r, nil
}

// invalidatePreviewPages 失效受影响页面的预览编码，保留事务和历史快照的独立缓存
// 入参: changes 页面或文档变化范围
func (e *Editor) invalidatePreviewPages(changes EditorChanges) {
	if changes.All {
		e.previewPages = nil
		return
	}
	if len(e.previewPages) == 0 {
		return
	}
	e.previewPages = maps.Clone(e.previewPages)
	for _, index := range changes.Pages {
		delete(e.previewPages, e.pages[index].ID)
	}
}

// resourceReader 为临时图元编译准备资源索引，不序列化页面或作为公共快照
// 入参: ctx 取消Context
// 返回: *Reader 资源阅读器, error 资源错误
func (e *Editor) resourceReader(ctx context.Context) (*Reader, error) {
	if e.source != nil || len(e.origins) != 0 {
		return nil, fmt.Errorf("resource reader requires created objects")
	}
	if err := e.validate(); err != nil {
		return nil, err
	}
	r := &Reader{files: make(map[string][]byte), memoryID: e.ensureMemoryID(), runtime: e.runtime, compatibility: e.compatibility}
	if err := e.writePartsWithPages(ctx, func(name string, data []byte, _ bool) error {
		r.files[name] = data
		return nil
	}, nil, false, nil); err != nil {
		return nil, err
	}
	if err := r.initRootContext(ctx); err != nil {
		return nil, err
	}
	if _, err := r.docContext(ctx); err != nil {
		return nil, err
	}
	return r, nil
}

// validate 校验文档保存条件
// 返回: error 错误信息
func (e *Editor) validate() error {
	if len(e.pages) == 0 {
		return fmt.Errorf("document must contain at least one page")
	}
	if e.source == nil || e.Info.DocID != e.source.info.DocID {
		if data, err := hex.DecodeString(e.Info.DocID); err != nil || len(data) != 16 {
			return fmt.Errorf("DocID must contain 32 hexadecimal characters")
		}
	}
	for i, date := range []string{e.Info.CreationDate, e.Info.ModDate} {
		if e.source != nil && date == []string{e.source.info.CreationDate, e.source.info.ModDate}[i] {
			continue
		}
		if date != "" {
			if _, err := time.Parse("2006-01-02", date); err != nil {
				return fmt.Errorf("invalid document date: %w", err)
			}
		}
	}
	if e.maxID > maxUnitID {
		return fmt.Errorf("MaxUnitID %d exceeds uint32 range", e.maxID)
	}
	return nil
}

// writeParts 生成根节点、文档、资源索引、页面及二进制资源
// 入参: ctx 取消Context, write 条目写入方法, progress 保存进度回调，预览时为nil
// 返回: error 错误信息
func (e *Editor) writeParts(ctx context.Context, write func(string, []byte, bool) error, progress editorProgress) error {
	return e.writePartsWithPages(ctx, write, progress, true, nil)
}

// writePartsWithPages 统一生成包条目，临时编译可省去页面XML和自定义标引
// 入参: ctx 取消Context, write 条目写入方法, progress 保存进度回调, includePages 是否写出页面, previews 预览页面编码缓存
// 返回: error 写入错误
func (e *Editor) writePartsWithPages(ctx context.Context, write func(string, []byte, bool) error, progress editorProgress, includePages bool, previews map[string][]byte) error {
	return e.writePartsWithOptions(ctx, write, progress, includePages, false, previews)
}

// writePartsWithOptions 统一生成包条目，支持跳过页面XML落地以便调用方按页流式写出ZIP
// 入参: ctx 取消Context, write 条目写入方法, progress 保存进度回调, includePages 是否包含页面语义, skipPageEntries 是否由调用方流式写出页面条目, previews 预览页面编码缓存
// 返回: error 写入错误
func (e *Editor) writePartsWithOptions(ctx context.Context, write func(string, []byte, bool) error, progress editorProgress, includePages, skipPageEntries bool, previews map[string][]byte) error {
	return e.writePartsWithPageWriter(ctx, write, progress, includePages, skipPageEntries, previews, nil)
}

// writePartsWithPageWriter 统一生成包条目，支持注入并行页编码回调以零重压顺序写出页面
// 入参: ctx 取消Context, write 条目写入方法, progress 保存进度回调, includePages 是否包含页面语义, skipPageEntries 是否跳过页面条目, previews 预览页面编码缓存, customPages 可选自定义页面写出回调
// 返回: error 写入错误
func (e *Editor) writePartsWithPageWriter(ctx context.Context, write func(string, []byte, bool) error, progress editorProgress, includePages, skipPageEntries bool, previews map[string][]byte, customPages func(context.Context, editorProgress) error) error {
	progress = progress.withContext(ctx)
	if len(e.removedPages) != 0 {
		output := write
		write = func(name string, data []byte, binary bool) error {
			if !binary && strings.EqualFold(path.Ext(name), ".xml") {
				var err error
				data, err = pruneCreatedPageReferences(ctx, data, e.removedPages)
				if err != nil {
					return err
				}
			}
			return output(name, data, binary)
		}
	}
	var textGroups []textLayoutGroup
	if includePages {
		var err error
		textGroups, err = e.collectTextLayoutGroups(ctx, e.pages, nil)
		if err != nil {
			return err
		}
	}
	fonts, images, spaces, definitions, extraParts, err := e.usedResources(ctx)
	if err != nil {
		return err
	}
	templates, templateFiles := e.usedOwnedTemplates()
	writeXML := func(name string, encode func(*ofdXML)) error {
		data, err := encodeOFDXMLContext(ctx, encode)
		if err != nil {
			return err
		}
		if name == "Doc_0/Document.xml" {
			data, err = e.withOutlines(data)
			if err != nil {
				return err
			}
		}
		return write(name, data, false)
	}
	if err := writeXML("OFD.xml", func(x *ofdXML) {
		x.root("OFD", ofdAttrs{{Name: xml.Name{Local: "Version"}, Value: "1.0"}, {Name: xml.Name{Local: "DocType"}, Value: "OFD"}})
		x.start("DocBody", nil)
		x.start("DocInfo", nil)
		for _, field := range [][2]string{
			{"DocID", e.Info.DocID}, {"Title", e.Info.Title}, {"Author", e.Info.Author},
			{"Subject", e.Info.Subject}, {"Abstract", e.Info.Abstract},
			{"CreationDate", e.Info.CreationDate}, {"ModDate", e.Info.ModDate},
			{"DocUsage", e.Info.DocUsage}, {"Cover", e.Info.Cover},
		} {
			if field[1] != "" {
				x.text(field[0], field[1])
			}
		}
		if len(e.Info.Keywords) != 0 {
			x.start("Keywords", nil)
			for _, keyword := range e.Info.Keywords {
				x.text("Keyword", keyword)
			}
			x.end("Keywords")
		}
		for _, field := range [][2]string{{"Creator", e.Info.Creator}, {"CreatorVersion", e.Info.CreatorVersion}} {
			if field[1] != "" {
				x.text(field[0], field[1])
			}
		}
		if e.Info.CustomDatas != nil && len(e.Info.CustomDatas.CustomData) != 0 {
			x.start("CustomDatas", nil)
			for _, item := range e.Info.CustomDatas.CustomData {
				attrs := ofdAttrs{{Name: xml.Name{Local: "Name"}, Value: item.Name}}
				x.start("CustomData", attrs)
				x.token(xml.CharData(item.Value))
				x.end("CustomData")
			}
			x.end("CustomDatas")
		}
		x.end("DocInfo")
		x.text("DocRoot", "Doc_0/Document.xml")
		x.end("DocBody")
		x.end("OFD")
	}); err != nil {
		return err
	}
	if err := writeXML("Doc_0/Document.xml", func(x *ofdXML) {
		x.root("Document", nil)
		x.start("CommonData", nil)
		x.text("MaxUnitID", formatUnitID(e.maxID))
		x.pageArea("PageArea", e.pages[0].Area)
		if len(fonts)+len(images)+len(spaces) != 0 {
			x.text("DocumentRes", "DocumentRes.xml")
		}
		for _, name := range slices.Sorted(maps.Keys(definitions)) {
			x.text("DocumentRes", "/"+name)
		}
		for _, tpl := range templates {
			attrs := ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: tpl.ID}, {Name: xml.Name{Local: "BaseLoc"}, Value: tpl.BaseLoc}}
			attrs.add("Name", tpl.Name)
			attrs.add("ZOrder", tpl.ZOrder)
			x.start("TemplatePage", attrs)
			x.end("TemplatePage")
		}
		x.end("CommonData")
		x.start("Pages", nil)
		for _, page := range e.pages {
			var attrs ofdAttrs
			attrs.add("ID", page.ID)
			attrs.add("BaseLoc", packagePagePath("", page.ID))
			x.start("Page", attrs)
			x.end("Page")
		}
		x.end("Pages")
		if len(textGroups) != 0 {
			x.text("CustomTags", "CustomTags.xml")
		}
		x.end("Document")
	}); err != nil {
		return err
	}
	if len(fonts)+len(images)+len(spaces) != 0 {
		if err := writeXML("Doc_0/DocumentRes.xml", func(x *ofdXML) { x.resources(fonts, images, spaces) }); err != nil {
			return err
		}
	}
	if len(textGroups) != 0 {
		if err := writeXML("Doc_0/CustomTags.xml", func(x *ofdXML) {
			x.root("CustomTags", nil)
			for i := range textGroups {
				x.start("CustomTag", ofdAttrs{{Name: xml.Name{Local: "TypeID"}, Value: textTagType}, {Name: xml.Name{Local: "NameSpace"}, Value: textNamespace}})
				x.text("FileLoc", fmt.Sprintf("Tags/Tag_%d.xml", i+1))
				x.end("CustomTag")
			}
			x.end("CustomTags")
		}); err != nil {
			return err
		}
		for i, group := range textGroups {
			tagData, encErr := encodeStructureNodeContext(ctx, buildTextLayoutNode(group))
			if encErr != nil {
				return encErr
			}
			if err := write(fmt.Sprintf("Doc_0/Tags/Tag_%d.xml", i+1), tagData, false); err != nil {
				return err
			}
		}
	}
	if includePages && !skipPageEntries {
		if customPages != nil {
			if err := customPages(ctx, progress); err != nil {
				return err
			}
		} else {
			var pageBuf bytes.Buffer
			for i, page := range e.pages {
				if err := progress.report("pages", i, len(e.pages)); err != nil {
					return err
				}
				name := packagePagePath(e.packageDirectory(), page.ID)
				if len(e.origins) == 0 {
					data := previews[page.ID]
					if data == nil {
						if previews == nil {
							if pageBuf.Cap() > editorStreamPageBufferLimit {
								pageBuf = bytes.Buffer{}
							} else {
								pageBuf.Reset()
							}
							x := acquireOFDXML(&pageBuf, true)
							x.ctx = ctx
							x.glyphRemaps = e.writeGlyphRemaps
							x.page(page)
							err = x.finish()
							releaseOFDXML(x)
							if err != nil {
								return err
							}
							data = bytes.Clone(pageBuf.Bytes())
						} else {
							data, err = encodeOFDXMLContext(ctx, func(x *ofdXML) {
								x.glyphRemaps = e.writeGlyphRemaps
								x.page(page)
							})
							if err != nil {
								return err
							}
							previews[page.ID] = data
						}
					}
					if err := write(name, data, false); err != nil {
						return err
					}
				} else {
					data := previews[page.ID]
					if data == nil {
						var err error
						data, err = e.sourceNewPageXML(page)
						if err != nil {
							return err
						}
						if previews != nil {
							previews[page.ID] = data
						}
					}
					if err := write(name, data, false); err != nil {
						return err
					}
				}
			}
			if err := progress.report("pages", len(e.pages), len(e.pages)); err != nil {
				return err
			}
		}
	}
	written := make(map[string]bool)
	for _, resources := range [][]editorResource{fonts, images} {
		for _, resource := range resources {
			if resource.name == "" || written[resource.name] {
				continue
			}
			if err := write(resource.name, resource.data, isPrecompressedOutputData(resource.name, resource.data)); err != nil {
				return err
			}
			written[resource.name] = true
		}
	}
	for _, resource := range e.resources {
		mediaUsed := resource.mediaFileUsed(images)
		if resource.definition() != "" && definitions[resource.name] || resource.colorProfileUsed(spaces) || templateFiles[resource.name] || mediaUsed {
			if written[resource.name] {
				continue
			}
			if err := write(resource.name, resource.data, isPrecompressedOutputData(resource.name, resource.data)); err != nil {
				return err
			}
			written[resource.name] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(extraParts)) {
		if written[name] {
			continue
		}
		if err := write(name, extraParts[name], isPrecompressedOutputData(name, extraParts[name])); err != nil {
			return err
		}
		written[name] = true
	}
	return nil
}

// mediaFileUsed 判断新增媒体底层文件是否被已引用的共享媒体副本指向
// 入参: images 当前使用的多媒体资源列表
// 返回: bool 是否需要写出该底层媒体文件
func (r editorResource) mediaFileUsed(images []editorResource) bool {
	if r.image == nil || r.name == "" || len(r.data) == 0 {
		return false
	}
	target := cleanPackagePath(r.name)
	if target == "" || target == "." {
		return false
	}
	return slices.ContainsFunc(images, func(item editorResource) bool {
		return item.image != nil && item.image.MediaFile != "" && cleanPackagePath(item.image.MediaFile) == target
	})
}

// usedResources 沿图层、对象及资源依赖筛选新增资源、共享文件及提升生成的附加资源条目，不修改资源池
// 入参: ctx 取消Context
// 返回: []editorResource 新增字体, []editorResource 新增图片, []ColorSpace 新增颜色空间, map[string]bool 独立资源文件集合, map[string][]byte 附加资源条目, error 取消错误
func (e *Editor) usedResources(ctx context.Context) (fonts, images []editorResource, spaces []ColorSpace, sourceFiles map[string]bool, extraParts map[string][]byte, err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, nil, nil, err
	}
	if e.output != nil && e.output.resources != nil && e.output.resources.owner == e {
		cached := e.output.resources
		return slices.Clone(cached.fonts), slices.Clone(cached.images), slices.Clone(cached.spaces), maps.Clone(cached.files), maps.Clone(cached.extra), nil
	}
	used := make(map[string]bool)
	promoted := make(map[string]bool)
	files := make(map[string]bool)
	retainAll := false
	if len(e.outlines) != 0 {
		refs := editorResourceRefs{ids: used, files: make(map[string]bool)}
		if _, safe := refs.scanContext(ctx, bytes.NewReader(e.outlines), e.packageName("Document.xml")); !safe {
			retainAll = true
		}
	}
	normPageID := func(id string) string {
		if key := editorResourceID(id); key != "" {
			return key
		}
		return id
	}
	var editorPageRes map[string][]*parsedRes
	var sourcePageRefs map[string]Page
	localResCache := make(map[string][]*parsedRes)
	localResForPageID := func(pageID string) ([]*parsedRes, error) {
		key := normPageID(pageID)
		if cached, ok := localResCache[key]; ok {
			return cached, nil
		}
		if editorPageRes == nil {
			editorPageRes = make(map[string][]*parsedRes)
			for _, p := range e.pages {
				if len(p.pageResources) == 0 {
					continue
				}
				pk := normPageID(p.ID)
				if _, exists := editorPageRes[pk]; !exists {
					editorPageRes[pk] = p.pageResources
				}
			}
		}
		if res, ok := editorPageRes[key]; ok {
			localResCache[key] = res
			return res, nil
		}
		if e.source == nil {
			localResCache[key] = nil
			return nil, nil
		}
		if sp := e.source.pages[pageID]; sp != nil {
			if sp.original != nil && len(sp.original.pageResources) > 0 {
				localResCache[key] = sp.original.pageResources
				return sp.original.pageResources, nil
			}
			hdr, hdrErr := e.source.reader.readPageHeaderContext(ctx, sp.ref)
			if hdrErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				localResCache[key] = nil
				return nil, nil
			}
			if len(hdr.PageRes) == 0 {
				localResCache[key] = nil
				return nil, nil
			}
			res, resErr := e.source.reader.collectPageResourcesContext(ctx, e.source.reader.ResPath(sp.ref.BaseLoc), &hdr)
			if resErr != nil {
				return nil, resErr
			}
			localResCache[key] = res
			return res, nil
		}
		if sourcePageRefs == nil {
			sourcePageRefs = make(map[string]Page, len(e.source.document.Pages.Page))
			for _, p := range e.source.document.Pages.Page {
				pk := normPageID(p.ID)
				if _, exists := sourcePageRefs[pk]; !exists {
					sourcePageRefs[pk] = p
				}
			}
		}
		if p, ok := sourcePageRefs[key]; ok {
			hdr, hdrErr := e.source.reader.readPageHeaderContext(ctx, p)
			if hdrErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				localResCache[key] = nil
				return nil, nil
			}
			if len(hdr.PageRes) == 0 {
				localResCache[key] = nil
				return nil, nil
			}
			res, resErr := e.source.reader.collectPageResourcesContext(ctx, e.source.reader.ResPath(p.BaseLoc), &hdr)
			if resErr != nil {
				return nil, resErr
			}
			localResCache[key] = res
			return res, nil
		}
		localResCache[key] = nil
		return nil, nil
	}
	pageOrigins := make(map[string][]*parsedRes)
	if e.source != nil {
		collectActionReferences(e.source.document.Actions, used)
		maps.Copy(promoted, used)
		for _, name := range e.annotationFiles() {
			if err := ctx.Err(); err != nil {
				return nil, nil, nil, nil, nil, err
			}
			data, changed := e.source.reader.files[name]
			if !changed {
				continue
			}
			annotUsed := make(map[string]bool)
			refs := editorResourceRefs{ids: annotUsed, files: make(map[string]bool)}
			if _, safe := refs.scanContext(ctx, bytes.NewReader(data), name); !safe {
				retainAll = true
			}
			maps.Copy(used, annotUsed)
			var ownerPages []string
			for _, pid := range e.source.reader.annotationFiles[name] {
				if norm := editorResourceID(pid); norm != "" && !slices.Contains(ownerPages, norm) {
					ownerPages = append(ownerPages, norm)
				}
			}
			if len(ownerPages) == 1 {
				annotLocal, locErr := localResForPageID(ownerPages[0])
				if locErr != nil {
					return nil, nil, nil, nil, nil, locErr
				}
				normalizeResourceReferences(annotUsed)
				for ref := range annotUsed {
					if !slices.ContainsFunc(annotLocal, func(parsed *parsedRes) bool { return parsedHasResource(parsed, ref, "") }) {
						promoted[ref] = true
					}
				}
			} else {
				maps.Copy(promoted, annotUsed)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, nil, nil, err
	}
	if retainAll {
		for _, resource := range e.resources {
			if resource.font != nil {
				used[resource.font.ID] = true
			}
			if resource.image != nil {
				used[resource.image.ID] = true
			}
			if resource.space != nil {
				used[resource.space.ID] = true
			}
			used[resource.definition()] = true
		}
		if e.source != nil {
			maps.Copy(promoted, used)
		}
	}
	usedTemplates := make(map[string]bool)
	for i, page := range e.pages {
		if i&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, nil, nil, nil, nil, err
			}
		}
		var srcPage *editorSourcePage
		if e.source != nil {
			srcPage = e.source.pages[page.ID]
			if srcPage != nil && srcPage.original == nil {
				continue
			}
		}
		for _, tpl := range page.Template {
			if id := editorResourceID(tpl.TemplateID); id != "" {
				usedTemplates[id] = true
			}
		}
		if e.source != nil && sourcePageUntouched(page, srcPage) {
			collectActionReferences(page.Actions, used)
			for _, layer := range page.Content.Layer {
				if layer.DrawParam != "" {
					used[layer.DrawParam] = true
				}
				for _, object := range layer.Objects {
					if err := ctx.Err(); err != nil {
						return nil, nil, nil, nil, nil, err
					}
					collectObjectReferences(object, used)
					e.collectInlineCompositeReferences(object, used)
				}
			}
			continue
		}
		var localRes []*parsedRes
		localResLoaded := false
		getLocalRes := func() ([]*parsedRes, error) {
			if !localResLoaded {
				localResLoaded = true
				if len(page.pageResources) > 0 {
					localRes = page.pageResources
				} else if e.source != nil {
					var locErr error
					localRes, locErr = localResForPageID(page.ID)
					if locErr != nil {
						return nil, locErr
					}
				}
			}
			return localRes, nil
		}
		actionRefs := make(map[string]bool)
		collectActionReferences(page.Actions, actionRefs)
		maps.Copy(used, actionRefs)
		if e.source != nil && len(actionRefs) > 0 {
			if srcPage == nil || srcPage.original == nil || !reflect.DeepEqual(page.Actions, srcPage.original.Actions) {
				resList, locErr := getLocalRes()
				if locErr != nil {
					return nil, nil, nil, nil, nil, locErr
				}
				normalizeResourceReferences(actionRefs)
				for ref := range actionRefs {
					if !slices.ContainsFunc(resList, func(parsed *parsedRes) bool { return parsedHasResource(parsed, ref, "") }) {
						promoted[ref] = true
					}
				}
			}
		}
		var original map[string]GraphicObject
		var originalLayers map[string]string
		if e.source != nil {
			original = make(map[string]GraphicObject)
			originalLayers = make(map[string]string)
			if srcPage != nil && srcPage.original != nil {
				for _, layer := range srcPage.original.Content.Layer {
					originalLayers[layer.ID] = layer.DrawParam
					for _, object := range layer.Objects {
						original[editorObjectID(object)] = object
					}
				}
			}
		}
		for _, layer := range page.Content.Layer {
			if layer.DrawParam != "" {
				used[layer.DrawParam] = true
				if e.source != nil && originalLayers[layer.ID] != layer.DrawParam {
					resList, locErr := getLocalRes()
					if locErr != nil {
						return nil, nil, nil, nil, nil, locErr
					}
					key := editorResourceID(layer.DrawParam)
					if key == "" {
						key = layer.DrawParam
					}
					if !slices.ContainsFunc(resList, func(parsed *parsedRes) bool { return parsedHasResource(parsed, key, "") }) {
						promoted[key] = true
					}
				}
			}
			for _, object := range layer.Objects {
				if err := ctx.Err(); err != nil {
					return nil, nil, nil, nil, nil, err
				}
				before, exists := original[editorObjectID(object)]
				collectObjectReferences(object, used)
				e.collectInlineCompositeReferences(object, used)
				origin := e.objectOrigin(editorObjectID(object))
				inlineModified := object.Type == "CompositeObject" && object.CompositeObject != nil && object.CompositeObject.ResourceID == "" && origin != nil && origin.page == nil
				if e.source != nil && (!exists || inlineModified || !reflect.DeepEqual(before, object)) {
					resList, locErr := getLocalRes()
					if locErr != nil {
						return nil, nil, nil, nil, nil, locErr
					}
					refs := make(map[string]bool)
					collectObjectReferences(object, refs)
					e.collectInlineCompositeReferences(object, refs)
					normalizeResourceReferences(refs)
					for ref := range refs {
						if !slices.ContainsFunc(resList, func(parsed *parsedRes) bool { return parsedHasResource(parsed, ref, "") }) {
							promoted[ref] = true
							if origin != nil && origin.page != nil && origin.page.original != nil && len(origin.page.original.pageResources) > 0 {
								pageOrigins[ref] = origin.page.original.pageResources
							}
						}
					}
				}
			}
		}
	}
	for _, resource := range e.resources {
		tpl, ok := parseOwnedTemplateResource(resource)
		if !ok {
			continue
		}
		if retainAll || usedTemplates[editorResourceID(tpl.ID)] {
			for _, reference := range resource.references {
				used[reference] = true
				if e.source != nil {
					promoted[reference] = true
				}
			}
		}
	}
	normalizeResourceReferences(used)
	normalizeResourceReferences(promoted)
	definitions := make(map[string]int)
	var pending []string
	for index, resource := range e.resources {
		if id := resource.definition(); id != "" {
			definitions[id] = index
			if used[id] {
				pending = append(pending, id)
			}
		}
	}
	for len(pending) != 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, nil, nil, err
		}
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		index, ok := definitions[id]
		if !ok {
			continue
		}
		delete(definitions, id)
		for _, reference := range e.resources[index].references {
			used[reference] = true
			if e.source != nil {
				promoted[reference] = true
			}
			if _, ok := definitions[reference]; ok {
				pending = append(pending, reference)
			}
		}
	}
	for _, resource := range e.resources {
		if resource.definition() != "" && used[resource.definition()] {
			files[resource.name] = true
			delete(promoted, resource.definition())
		}
		if resource.font != nil && used[resource.font.ID] {
			fonts = append(fonts, resource)
			delete(promoted, resource.font.ID)
		}
		if resource.image != nil && used[resource.image.ID] {
			images = append(images, resource)
			delete(promoted, resource.image.ID)
		}
		if resource.space != nil && used[resource.space.ID] {
			spaces = append(spaces, *resource.space)
			delete(promoted, resource.space.ID)
		}
	}
	extraParts = make(map[string][]byte)
	promoQueue := slices.Sorted(maps.Keys(promoted))
	promoVisited := make(map[string]bool)
	for len(promoQueue) != 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, nil, nil, err
		}
		id := promoQueue[0]
		promoQueue = promoQueue[1:]
		if id == "" || promoVisited[id] {
			continue
		}
		promoVisited[id] = true
		var found string
		for _, parsed := range slices.Backward(pageOrigins[id]) {
			if parsedHasResource(parsed, id, "") {
				found = parsed.path
				break
			}
		}
		if found == "" {
			if name, _ := e.source.reader.resourceFileByKind("", id); name != "" {
				files[name] = true
				continue
			}
		}
		if found == "" && e.resolveScopeResourceFile(nil, id) == "" {
			allPageRes, resErr := e.ensureSourcePageResourcesContext(ctx)
			if resErr != nil {
				return nil, nil, nil, nil, nil, resErr
			}
			matches := 0
			for _, candidate := range allPageRes {
				if parsedHasResource(candidate, id, "") {
					found = candidate.path
					matches++
				}
			}
			if matches != 1 {
				found = ""
			}
		}
		if found == "" || files[found] {
			continue
		}
		parsed, err := e.source.reader.parseResFileContext(ctx, found)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		if parsed == nil {
			continue
		}
		safe, err := e.pageResSafeForDocument(ctx, parsed)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		if safe {
			files[found] = true
			continue
		}
		unconflicted, err := e.pageResItemUnconflicted(ctx, parsed, id)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		if !unconflicted {
			continue
		}
		subRefs, err := e.appendUnconflictedPageResItem(ctx, parsed, id, &fonts, &images, &spaces, files, extraParts)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		for _, subRef := range subRefs {
			if norm := editorResourceID(subRef); norm != "" {
				used[norm] = true
				if !promoVisited[norm] {
					if len(pageOrigins[norm]) == 0 {
						pageOrigins[norm] = []*parsedRes{parsed}
					}
					promoQueue = append(promoQueue, norm)
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, nil, nil, err
	}
	if e.output != nil {
		e.output.resources = &editorResourceSelection{owner: e, fonts: slices.Clone(fonts), images: slices.Clone(images), spaces: slices.Clone(spaces), files: maps.Clone(files), extra: maps.Clone(extraParts)}
	}
	return fonts, images, spaces, files, extraParts, nil
}

// pageResItemUnconflicted 检查单个页级资源标识是否不与公共资源或其他页级资源同名冲突
// 入参: ctx 取消Context, parsed 所属页级资源, id 资源标识
// 返回: bool 是否无冲突, error 读取或解析错误
func (e *Editor) pageResItemUnconflicted(ctx context.Context, parsed *parsedRes, id string) (bool, error) {
	if e.resolveScopeResourceFile(nil, id) != "" {
		return false, nil
	}
	allPageRes, err := e.ensureSourcePageResourcesContext(ctx)
	if err != nil {
		return false, err
	}
	for _, other := range allPageRes {
		if other.path != parsed.path && parsedHasResource(other, id, "") {
			return false, nil
		}
	}
	return true, nil
}

// pageResSafeForDocument 检查页级资源文件是否不含与公共资源或其他页级资源同名的冲突标识
// 入参: ctx 取消Context, parsed 已解析页级资源
// 返回: bool 是否可安全挂入文档级资源, error 读取或解析错误
func (e *Editor) pageResSafeForDocument(ctx context.Context, parsed *parsedRes) (bool, error) {
	allPageRes, err := e.ensureSourcePageResourcesContext(ctx)
	if err != nil {
		return false, err
	}
	ids := make(map[string]bool)
	for id := range parsed.fonts.exact {
		ids[id] = true
	}
	for id := range parsed.medias.exact {
		ids[id] = true
	}
	for id := range parsed.colorSpaces.exact {
		ids[id] = true
	}
	for id := range parsed.drawParams.exact {
		ids[id] = true
	}
	for id := range parsed.composites.exact {
		ids[id] = true
	}
	for id := range ids {
		if e.resolveScopeResourceFile(nil, id) != "" {
			return false, nil
		}
		for _, other := range allPageRes {
			if other.path != parsed.path && parsedHasResource(other, id, "") {
				return false, nil
			}
		}
	}
	return true, nil
}

// appendUnconflictedPageResItem 提取不含标识冲突的单个页级资源声明及嵌套引用供输出写入
// 入参: ctx 取消Context, parsed 已解析页级资源, id 资源标识, fonts 待输出字体切片, images 待输出图片切片, spaces 待输出颜色空间切片, files 独立资源文件集合, extraParts 附加资源文件内容
// 返回: []string 传递引用的资源标识, error 读取或编码错误
func (e *Editor) appendUnconflictedPageResItem(ctx context.Context, parsed *parsedRes, id string, fonts, images *[]editorResource, spaces *[]ColorSpace, files map[string]bool, extraParts map[string][]byte) ([]string, error) {
	reader := e.source.reader
	if fontDef, ok := parsed.fonts.get(id); ok {
		f := *fontDef
		if f.FontFile != "" {
			f.FontFile = "/" + reader.ResPath(f.FontFile)
		}
		*fonts = append(*fonts, editorResource{font: &f})
		return nil, nil
	}
	if mediaDef, ok := parsed.medias.get(id); ok {
		if mediaDef.MediaFile != "" {
			mediaDef.MediaFile = "/" + reader.ResPath(mediaDef.MediaFile)
		}
		*images = append(*images, editorResource{image: &mediaDef})
		return nil, nil
	}
	if csDef, ok := parsed.colorSpaces.get(id); ok {
		cs := *csDef
		if cs.Profile != "" {
			cs.Profile = "/" + reader.ResPath(cs.Profile)
		}
		*spaces = append(*spaces, cs)
		return nil, nil
	}
	groupName, elemName, locAttr := "", "", ""
	if _, ok := parsed.drawParams.get(id); ok {
		groupName, elemName, locAttr = "DrawParams", "DrawParam", "Link"
	} else if _, ok := parsed.composites.get(id); ok {
		groupName, elemName, locAttr = "CompositeGraphicUnits", "CompositeGraphicUnit", "BaseLoc"
	}
	if groupName == "" {
		return nil, nil
	}
	raw, err := reader.readFileViewContext(ctx, parsed.path)
	if err != nil {
		return nil, err
	}
	resRoot, err := parseEditorXMLContext(ctx, raw)
	if err != nil {
		return nil, err
	}
	node := editorResourceNode(resRoot, groupName, elemName, id)
	if node == nil {
		return nil, nil
	}
	fragment, err := editorXMLStandaloneContext(ctx, raw[node.start:node.end], node)
	if err != nil {
		return nil, err
	}
	if loc := strings.TrimSpace(node.attr(locAttr)); loc != "" {
		fragRoot, err := parseEditorXMLContext(ctx, fragment)
		if err != nil {
			return nil, err
		}
		resolved := "/" + cleanPackagePath(resolveResourcePath(parsed.path, resRoot.attr("BaseLoc"), loc))
		fragment, err = editorXMLAttribute(fragment, fragRoot, locAttr, resolved)
		if err != nil {
			return nil, err
		}
	}
	wrapped, err := editorXMLContainer(groupName, nil, fragment)
	if err != nil {
		return nil, err
	}
	wrapped, err = editorXMLContainer("Res", ofdAttrs{{Name: xml.Name{Local: "BaseLoc"}, Value: "."}}, wrapped)
	if err != nil {
		return nil, err
	}
	refs, err := editorResourceReferences(wrapped)
	if err != nil {
		return nil, err
	}
	genName := packageAvailableName(reader, extraParts, e.packageName("Res/Promoted_"+id+".xml"))
	extraParts[genName] = wrapped
	files[genName] = true
	return refs, nil
}

// encodeXML 按本次保存Context编码，不改变普通快照的输出
// 入参: encode 节点写入方法
// 返回: []byte XML数据, error 编码或取消错误
func (e *Editor) encodeXML(encode func(*ofdXML)) ([]byte, error) {
	var ctx context.Context
	if e.output != nil {
		ctx = e.output.ctx
	}
	return encodeOFDXMLContext(ctx, encode)
}

// writeConvertedPDF 为PDF导入文档提供低内存流式写出，跳过重复全页快照扫描
// 入参: ctx 取消Context, writer 输出流, options 输出压缩配置
// 返回: int64 已写入字节数, error 写出或取消错误
func (e *Editor) writeConvertedPDF(ctx context.Context, writer io.Writer, options CompressionOptions) (int64, error) {
	if err := sameOutputFile(e.sourceFile, writer); err != nil {
		return 0, err
	}
	ctx = e.runtime.context(ctx)
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := options.Validate(); err != nil {
		return 0, err
	}
	snapshot := *e
	snapshot.OnWriteProgress = editorProgress(e.OnWriteProgress).withContext(ctx)
	snapshot.output = &outputOptimization{ctx: ctx, options: options}
	defer snapshot.output.release()
	if options.Mode == CompressionLossy {
		snapshot.output.images = snapshot.convertedLossyImages()
		if options.ImageDPI() > 0 && snapshot.hasUnoptimizedLossyImages(snapshot.output.images, options) {
			reader, err := e.readerContext(ctx, editorProgress(snapshot.OnWriteProgress))
			if err != nil {
				return 0, err
			}
			defer reader.Close()
			_, snapshot.output.sizes, err = reader.compressionImagePlanProtected(ctx, options, nil, nil)
			if err != nil {
				return 0, err
			}
		}
	}
	if options.Mode != CompressionUnchanged {
		if err := snapshot.compressPatternPaints(); err != nil {
			return 0, err
		}
	}
	var count int64
	return snapshot.WriteTo(convertWriter{ctx: ctx, writer: writer, count: &count})
}

// hasUnoptimizedLossyImages 判断新导入文档是否存在尚未按目标有损配置预优化的允许有损图像
// 入参: allowed 允许有损压缩的图像包路径集合, options 目标压缩配置
// 返回: bool 是否需要补充计算页面显示尺寸需求
func (e *Editor) hasUnoptimizedLossyImages(allowed map[string]bool, options CompressionOptions) bool {
	if len(allowed) == 0 {
		return false
	}
	for i := range e.resources {
		res := e.resources[i]
		if res.image == nil || res.name == "" || len(res.data) == 0 {
			continue
		}
		if !allowed[cleanPackagePath(res.name)] {
			continue
		}
		if !e.imageAlreadyOptimized(sha256.Sum256(res.data), options) {
			return true
		}
	}
	return false
}

// convertedLossyImages 统计新导入文档中允许有损压缩的非蒙版图像包路径集合
// 返回: map[string]bool 允许有损压缩的图像包路径映射
func (e *Editor) convertedLossyImages() map[string]bool {
	masked := make(map[string]bool)
	var markColor func(color *FillColor)
	var markPageBlock func(block *PageBlock)
	var markObjects func(objects []GraphicObject)
	markImage := func(img ImageObject) {
		if img.Border != nil {
			markColor((*FillColor)(img.Border.BorderColor))
		}
		if img.ImageMask == "" {
			return
		}
		masked[editorResourceID(img.ImageMask)] = true
		if img.ResourceID != "" {
			masked[editorResourceID(img.ResourceID)] = true
		}
		if img.Substitution != "" {
			masked[editorResourceID(img.Substitution)] = true
		}
	}
	markColor = func(color *FillColor) {
		if color == nil || color.Pattern == nil {
			return
		}
		cell := &color.Pattern.CellContent
		markObjects(cell.Objects)
		for i := range cell.ImageObject {
			markImage(cell.ImageObject[i])
		}
		for i := range cell.TextObject {
			markColor(cell.TextObject[i].FillColor)
			markColor((*FillColor)(cell.TextObject[i].StrokeColor))
		}
		for i := range cell.PathObject {
			markColor(cell.PathObject[i].FillColor)
			markColor((*FillColor)(cell.PathObject[i].StrokeColor))
		}
		for i := range cell.PageBlock {
			markPageBlock(&cell.PageBlock[i])
		}
	}
	markPageBlock = func(block *PageBlock) {
		markObjects(block.Objects)
		for i := range block.ImageObject {
			markImage(block.ImageObject[i])
		}
		for i := range block.TextObject {
			markColor(block.TextObject[i].FillColor)
			markColor((*FillColor)(block.TextObject[i].StrokeColor))
		}
		for i := range block.PathObject {
			markColor(block.PathObject[i].FillColor)
			markColor((*FillColor)(block.PathObject[i].StrokeColor))
		}
		for i := range block.PageBlock {
			markPageBlock(&block.PageBlock[i])
		}
	}
	markObjects = func(objects []GraphicObject) {
		for i := range objects {
			switch objects[i].Type {
			case "ImageObject":
				markImage(*objects[i].ImageObject)
			case "TextObject", "Text":
				markColor(objects[i].TextObject.FillColor)
				markColor((*FillColor)(objects[i].TextObject.StrokeColor))
			case "PathObject", "Path":
				markColor(objects[i].PathObject.FillColor)
				markColor((*FillColor)(objects[i].PathObject.StrokeColor))
			}
		}
	}
	markXML := func(data []byte) {
		if !bytes.Contains(data, []byte("ImageMask")) {
			return
		}
		if fastMasks, ok := scanImageMasksFast(data); ok {
			for _, id := range fastMasks {
				masked[id] = true
			}
			return
		}
		decoder := xml.NewDecoder(bytes.NewReader(data))
		for {
			tok, err := decoder.Token()
			if err != nil {
				return
			}
			start, ok := tok.(xml.StartElement)
			if !ok || start.Name.Local != "ImageObject" {
				continue
			}
			var resourceID, substitution string
			hasMask := false
			for _, attr := range start.Attr {
				switch attr.Name.Local {
				case "ResourceID":
					resourceID = editorResourceID(attr.Value)
				case "Substitution":
					substitution = editorResourceID(attr.Value)
				case "ImageMask":
					if id := editorResourceID(attr.Value); id != "" {
						masked[id] = true
						hasMask = true
					}
				}
			}
			if hasMask {
				if resourceID != "" {
					masked[resourceID] = true
				}
				if substitution != "" {
					masked[substitution] = true
				}
			}
		}
	}
	for i := range e.pages {
		for j := range e.pages[i].Content.Layer {
			layer := &e.pages[i].Content.Layer[j]
			markObjects(layer.Objects)
			for k := range layer.ImageObject {
				markImage(layer.ImageObject[k])
			}
			for k := range layer.TextObject {
				markColor(layer.TextObject[k].FillColor)
				markColor((*FillColor)(layer.TextObject[k].StrokeColor))
			}
			for k := range layer.PathObject {
				markColor(layer.PathObject[k].FillColor)
				markColor((*FillColor)(layer.PathObject[k].StrokeColor))
			}
			for k := range layer.PageBlock {
				markPageBlock(&layer.PageBlock[k])
			}
		}
	}
	for i := range e.resources {
		if strings.HasSuffix(strings.ToLower(e.resources[i].name), ".xml") && len(e.resources[i].data) > 0 {
			markXML(e.resources[i].data)
		}
	}
	if e.source != nil && e.source.reader != nil {
		for name, data := range e.source.reader.files {
			if strings.HasSuffix(strings.ToLower(name), ".xml") && len(data) > 0 {
				markXML(data)
			}
		}
	}
	allowed := make(map[string]bool, len(e.resources))
	for i := range e.resources {
		res := e.resources[i]
		if res.image == nil || res.name == "" {
			continue
		}
		if masked[editorResourceID(res.image.ID)] {
			continue
		}
		allowed[cleanPackagePath(res.name)] = true
	}
	return allowed
}

// writeStreamingCompressed 按页流式编码直写ZIP并仅对非页面资源执行压缩去重，避免万页XML驻留内存
// 入参: ctx 取消Context, archive 目标ZIP写出器, output 字节计数包装器, fonts 字体子集表, progress 进度回调
// 返回: int64 已写入字节数, error 编码或写入错误
func (e *Editor) writeStreamingCompressed(ctx context.Context, archive *zip.Writer, output *ofdCountingWriter, fonts map[string][]byte, progress editorProgress) (int64, error) {
	parts := make(map[string][]byte)
	err := e.writePartsWithOptions(ctx, func(name string, data []byte, _ bool) error {
		if subset, ok := fonts[name]; ok {
			data = subset
		}
		parts[name] = data
		return nil
	}, progress, true, true, nil)
	if err != nil {
		return 0, err
	}
	generated := make(map[string]editorGeneratedReferences, len(e.pages))
	defer func() {
		cleanupStagedFiles(generated)
		if e.output != nil && e.output.scan != nil {
			e.output.scan.cleanupStagedFiles()
		}
	}()
	progressCtx := progress.withContext(ctx)
	pipeline := newZipParallelWriter(e, archive, ctx)
	defer pipeline.close()
	if len(e.pages) >= ofdParallelPageMinCount && conversionWorkers(ctx) > 1 {
		dir := e.packageDirectory()
		names := make([]string, len(e.pages))
		for i, page := range e.pages {
			names[i] = packagePagePath(dir, page.ID)
		}
		if err := e.encodePagesParallel(ctx, e.pages, names, true, true, nil, progressCtx, func(_ int, name string, staged *editorStagedPage, scan *editorReferenceScan) error {
			defer staged.cleanup()
			if scan != nil && scan.safe && scan.seen && len(scan.stack) == 0 {
				if err := e.writeStagedPage(archive, zip.FileHeader{Name: name}, staged); err != nil {
					return err
				}
				parts[name] = nil
				generated[name] = editorGeneratedReferences{refs: scan.refs}
				return nil
			}
			input := imageInput{ReadCloser: staged.open(), ctx: ctx}
			raw, readErr := io.ReadAll(input)
			_ = input.Close()
			if readErr != nil {
				return readErr
			}
			parts[name] = raw
			return nil
		}); err != nil {
			return output.count, err
		}
	} else {
		var pageBuf bytes.Buffer
		for i, page := range e.pages {
			if err := progressCtx.report("pages", i, len(e.pages)); err != nil {
				return output.count, err
			}
			name := packagePagePath(e.packageDirectory(), page.ID)
			if pageBuf.Cap() > editorStreamPageBufferLimit {
				pageBuf = bytes.Buffer{}
			} else {
				pageBuf.Reset()
			}
			scan := &editorReferenceScan{refs: &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}, name: name, safe: true}
			x := acquireOFDXML(&pageBuf, true)
			x.ctx = ctx
			x.references = scan
			x.glyphRemaps = e.writeGlyphRemaps
			x.page(page)
			err = x.finish()
			releaseOFDXML(x)
			if err != nil {
				return output.count, err
			}
			data := pageBuf.Bytes()
			if len(e.removedPages) != 0 && bytes.Contains(data, []byte("PageID")) {
				pruned, pruneErr := pruneCreatedPageReferences(ctx, data, e.removedPages)
				if pruneErr != nil {
					return output.count, pruneErr
				}
				if !bytes.Equal(pruned, data) {
					data = pruned
					rescan := &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}
					_, safe := rescan.scanContext(ctx, bytes.NewReader(data), name)
					scan.refs, scan.safe, scan.seen, scan.stack = rescan, safe, safe, nil
				}
			}
			if scan.safe && scan.seen && len(scan.stack) == 0 {
				method := uint16(zip.Deflate)
				if e.output != nil && e.output.storeOnly {
					method = zip.Store
				}
				header := zip.FileHeader{Name: name, Method: method}
				if pipeline != nil {
					if err := pipeline.submitEntry(header, bytes.Clone(data)); err != nil {
						return output.count, err
					}
				} else if err := e.writeOutputEntry(archive, header, data); err != nil {
					return output.count, err
				}
				parts[name] = nil
				generated[name] = editorGeneratedReferences{refs: scan.refs}
			} else {
				parts[name] = bytes.Clone(data)
			}
		}
	}
	if err := progressCtx.report("pages", len(e.pages), len(e.pages)); err != nil {
		return output.count, err
	}
	removed := make(map[string]bool)
	if e.output != nil && !e.output.protected {
		unused, err := e.compactResourceReferences(parts, nil, editorProgress(e.OnWriteProgress), generated, nil)
		if err != nil {
			return output.count, err
		}
		maps.Copy(removed, unused)
	}
	if err := e.compressResourceReferences(parts, nil, removed, generated); err != nil {
		return output.count, err
	}
	for _, name := range slices.Sorted(maps.Keys(parts)) {
		if removed[cleanPackagePath(name)] {
			continue
		}
		if parts[name] == nil {
			if staged := generated[name].staged; staged != nil {
				header := zip.FileHeader{Name: name}
				if pipeline != nil {
					if err := pipeline.submitStaged(header, staged); err != nil {
						return output.count, err
					}
				} else if err := e.writeStagedPage(archive, header, staged); err != nil {
					return output.count, err
				}
			}
			continue
		}
		header := zip.FileHeader{Name: name, Method: outputEntryMethod(name, parts[name])}
		if pipeline != nil {
			if err := pipeline.submitEntry(header, parts[name]); err != nil {
				return output.count, err
			}
		} else if err := e.writeOutputEntry(archive, header, parts[name]); err != nil {
			return output.count, err
		}
	}
	if pipeline != nil {
		if err := pipeline.flush(); err != nil {
			return output.count, err
		}
		pipeline.close()
	}
	err = archive.Close()
	return output.count, err
}

// subsetFontsWithTemplates 在裁剪新增字体时纳入托管模板页用字，避免模板字符被裁除
// 入参: progress 写出进度回调
// 返回: map[string][]byte 字体子集表, error 扫描或裁剪错误
func (e *Editor) subsetFontsWithTemplates(progress editorProgress) (map[string][]byte, error) {
	_, templateFiles := e.usedOwnedTemplates()
	if len(templateFiles) == 0 {
		return e.subsetFonts(progress)
	}
	subsetEditor := *e
	subsetEditor.pages = slices.Clone(e.pages)
	for _, resource := range e.resources {
		if !templateFiles[resource.name] {
			continue
		}
		var tplPage PageContent
		if err := xml.Unmarshal(resource.data, &tplPage); err != nil {
			return nil, err
		}
		subsetEditor.pages = append(subsetEditor.pages, tplPage)
	}
	result, err := subsetEditor.subsetNewFonts(progress)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	if e.output != nil {
		ctx = e.output.ctx
	}
	source, err := e.subsetSnapshotFonts(ctx, progress.withContext(ctx))
	if err != nil {
		return nil, err
	}
	if result == nil {
		return source, nil
	}
	maps.Copy(result, source)
	return result, nil
}

// addOwnedTemplatePage 将本库生成的对象注册为标准OFD模板页，同时兼容纯内存与源文档模式
// 入参: ctx 取消Context, area 模板页面区域, objects 模板图元对象, zOrder 模板层次, title 可选模板名称
// 返回: string 模板标识, error 校验、编码或取消错误
func (e *Editor) addOwnedTemplatePage(ctx context.Context, area PageArea, objects []GraphicObject, zOrder, title string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := e.prepareSourceIDsContext(ctx); err != nil {
		return "", err
	}
	savedMaxID := e.maxID
	committed := false
	defer func() {
		if !committed {
			e.maxID = savedMaxID
		}
	}()
	zOrder = editorTemplateOrder(zOrder)
	validation := &editorValidation{Editor: e}
	prepared := make([]GraphicObject, len(objects))
	for i, object := range objects {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		objID, err := e.nextID()
		if err != nil {
			return "", err
		}
		item, err := validation.prepareObject(objID, object)
		if err != nil {
			return "", err
		}
		prepared[i] = item
	}
	tplID, err := e.nextID()
	if err != nil {
		return "", err
	}
	layerID, err := e.nextID()
	if err != nil {
		return "", err
	}
	tplPage := PageContent{
		Area:    area,
		Content: Content{Layer: []Layer{{ID: layerID, Type: "Body", Objects: prepared}}},
	}
	loc := e.packageName("Templates/Template_" + tplID + "/Content.xml")
	scan := &editorReferenceScan{refs: &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}, objects: make(map[string]bool), name: loc, safe: true}
	data, err := encodeOFDXMLContext(ctx, func(x *ofdXML) {
		x.references = scan
		x.page(tplPage)
	})
	if err != nil {
		return "", err
	}
	var refs []string
	var usage *editorVectorUsage
	if scan.safe && scan.seen && len(scan.stack) == 0 {
		refs = slices.Sorted(maps.Keys(scan.objects))
		usage = scan.vectorUsage(data)
	} else {
		refs, err = editorResourceReferences(data)
		if err != nil {
			return "", err
		}
	}
	tag := editorOwnedTemplatePrefix + tplID + "|" + zOrder + "|" + title
	resource := editorResource{
		name:       loc,
		data:       data,
		drawSource: tag,
		references: refs,
		usage:      usage,
	}
	if e.source != nil {
		baseSource := e.source
		baseReader := baseSource.reader
		docData, err := baseReader.readFileViewContext(ctx, baseReader.documentRoot)
		if err != nil {
			return "", err
		}
		root, err := parseEditorXMLContext(ctx, docData)
		if err != nil {
			return "", err
		}
		common := root.child("CommonData")
		if common == nil {
			return "", fmt.Errorf("document has no CommonData")
		}
		attrs := ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: tplID}, {Name: xml.Name{Local: "BaseLoc"}, Value: "/" + loc}, {Name: xml.Name{Local: "ZOrder"}, Value: zOrder}}
		attrs.add("Name", title)
		fragment, err := common.containerXML("TemplatePage", attrs, nil)
		if err != nil {
			return "", err
		}
		var patched []byte
		if common.open == common.end {
			patched = editorAppendStructure(docData, common, fragment)
		} else {
			at := common.close
			if node := common.child("DefaultCS"); node != nil {
				at = node.start
			}
			patched = editorPatchXML(docData, []editorXMLPatch{{at, at, fragment}})
		}
		docPath := baseReader.resolvePackagePath(baseReader.documentRoot)
		nextReader := *baseReader
		nextReader.encHold = nil
		nextReader.files = maps.Clone(baseReader.files)
		if nextReader.files == nil {
			nextReader.files = make(map[string][]byte, 2)
		}
		nextReader.fileNames = maps.Clone(baseReader.ensureFileNames())
		if nextReader.fileNames == nil {
			nextReader.fileNames = make(map[string]bool, 2)
		}
		nextReader.files[loc] = data
		nextReader.fileNames[loc] = true
		nextReader.files[docPath] = patched
		nextReader.fileNames[docPath] = true
		nextDoc := *baseSource.document
		nextDoc.CommonData.TemplatePage = append(slices.Clone(baseSource.document.CommonData.TemplatePage), TemplatePage{ID: tplID, Name: title, BaseLoc: "/" + loc, ZOrder: zOrder})
		nextReader.doc = &nextDoc
		nextSource := *baseSource
		nextSource.reader = &nextReader
		nextSource.document = &nextDoc
		nextSource.appendOnlyFiles = maps.Clone(baseSource.appendOnlyFiles)
		nextSource.recordAppendOnlyFiles(map[string][]byte{loc: data, docPath: patched})
		e.resources = append(e.resources, resource)
		e.source = &nextSource
		if e.ownedReader == baseReader {
			e.ownedReader = &nextReader
			e.ownedOwner = e
			e.ownedTx = e.transactionChanges
		}
		committed = true
		return tplID, nil
	}
	e.resources = append(e.resources, resource)
	committed = true
	return tplID, nil
}

// usedOwnedTemplates 返回当前文档页面实际引用的托管模板页定义与文件路径集合
// 返回: []TemplatePage 模板定义清单, map[string]bool 模板文件路径集合
func (e *Editor) usedOwnedTemplates() ([]TemplatePage, map[string]bool) {
	usedIDs := make(map[string]bool)
	for _, page := range e.pages {
		for _, tpl := range page.Template {
			if id := editorResourceID(tpl.TemplateID); id != "" {
				usedIDs[id] = true
			}
		}
	}
	if len(usedIDs) == 0 {
		return nil, nil
	}
	var list []TemplatePage
	files := make(map[string]bool)
	for _, resource := range e.resources {
		tpl, ok := parseOwnedTemplateResource(resource)
		if !ok || !usedIDs[editorResourceID(tpl.ID)] {
			continue
		}
		list = append(list, tpl)
		files[resource.name] = true
	}
	return list, files
}

// scanImageMasksFast 单遍零反射扫描UTF-8 XML中ImageObject的蒙版与关联资源标识，遇特殊编码或异常语法返回false回退标准库
// 入参: data XML原始字节
// 返回: []string 需禁止有损处理的规范资源ID列表, bool 是否完成快速扫描
func scanImageMasksFast(data []byte) ([]string, bool) {
	if len(data) < 12 {
		return nil, false
	}
	pos := 0
	if data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		pos = 3
	} else if data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0 {
		return nil, false
	}
	s := fastDocScanner{ctx: context.Background(), data: data, pos: pos}
	var masked []string
	n := len(data)
	for s.pos < n {
		lt := bytes.IndexByte(data[s.pos:], '<')
		if lt < 0 {
			break
		}
		s.pos += lt
		if s.pos+1 >= n {
			return nil, false
		}
		next := data[s.pos+1]
		if next == '!' {
			if s.pos+4 <= n && data[s.pos+2] == '-' && data[s.pos+3] == '-' {
				s.pos += 4
				if !s.skipComment() {
					return nil, false
				}
				continue
			}
			if s.pos+9 <= n && bytes.Equal(data[s.pos:s.pos+9], []byte("<![CDATA[")) {
				idx := bytes.Index(data[s.pos+9:], []byte("]]>"))
				if idx < 0 {
					return nil, false
				}
				s.pos += 9 + idx + 3
				continue
			}
			return nil, false
		}
		if next == '?' {
			s.pos += 2
			if !s.skipPI() {
				return nil, false
			}
			continue
		}
		if next == '/' {
			gt := bytes.IndexByte(data[s.pos+2:], '>')
			if gt < 0 {
				return nil, false
			}
			s.pos += 2 + gt + 1
			continue
		}
		p := s.pos + 1
		nameStart := p
		colon := -1
		for p < n {
			c := data[p]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
				break
			}
			if c == ':' {
				if colon >= 0 {
					return nil, false
				}
				colon = p
			}
			p++
		}
		if p == nameStart || p >= n {
			return nil, false
		}
		local := data[nameStart:p]
		if colon >= 0 {
			local = data[colon+1 : p]
		}
		if len(local) != 11 || string(local) != "ImageObject" {
			endPos, _, ok := scanXMLTagEnd(data, p)
			if !ok {
				return nil, false
			}
			s.pos = endPos
			continue
		}
		var resourceID, substitution string
		hasMask := false
		for {
			for p < n && isXMLSpace(data[p]) {
				p++
			}
			if p >= n {
				return nil, false
			}
			if data[p] == '>' {
				p++
				break
			}
			if data[p] == '/' {
				if p+1 >= n || data[p+1] != '>' {
					return nil, false
				}
				p += 2
				break
			}
			aStart := p
			aColon := -1
			for p < n {
				c := data[p]
				if c == '=' || c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
					break
				}
				if c == ':' {
					aColon = p
				}
				p++
			}
			aEnd := p
			for p < n && isXMLSpace(data[p]) {
				p++
			}
			if aEnd == aStart || p >= n || data[p] != '=' {
				return nil, false
			}
			p++
			for p < n && isXMLSpace(data[p]) {
				p++
			}
			if p >= n || (data[p] != '"' && data[p] != '\'') {
				return nil, false
			}
			quote := data[p]
			p++
			vStart := p
			for p < n && data[p] != quote {
				if data[p] == '<' {
					return nil, false
				}
				p++
			}
			if p >= n {
				return nil, false
			}
			val := data[vStart:p]
			p++
			aLocal := data[aStart:aEnd]
			if aColon >= 0 {
				aLocal = data[aColon+1 : aEnd]
			}
			switch string(aLocal) {
			case "ResourceID":
				v, ok := decodeXMLAttrValue(val)
				if !ok {
					return nil, false
				}
				resourceID = editorResourceID(v)
			case "Substitution":
				v, ok := decodeXMLAttrValue(val)
				if !ok {
					return nil, false
				}
				substitution = editorResourceID(v)
			case "ImageMask":
				v, ok := decodeXMLAttrValue(val)
				if !ok {
					return nil, false
				}
				if id := editorResourceID(v); id != "" {
					masked = append(masked, id)
					hasMask = true
				}
			}
		}
		if hasMask {
			if resourceID != "" {
				masked = append(masked, resourceID)
			}
			if substitution != "" {
				masked = append(masked, substitution)
			}
		}
		s.pos = p
	}
	return masked, true
}
