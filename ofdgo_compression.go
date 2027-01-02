// Copyright 2025-2027 肖其顿 (XIAO QI DUN)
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
	"compress/flate"
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"io"
	"maps"
	"math"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/pdfgo"
)

// outputOptimizationBufferLimit 限制压缩时的单个输出缓冲，单位为字节
const outputOptimizationBufferLimit = 64 << 20

// 输出压缩模式：原始、无损和有损
const (
	// CompressionUnchanged 保持原始图像与流压缩方式不变
	CompressionUnchanged CompressionMode = iota
	// CompressionLossless 启用无损压缩优化输出体积
	CompressionLossless
	// CompressionLossy 启用有损图像压缩与重采样优化
	CompressionLossy
)

// 有损压缩预设：轻压、均衡和强压
const (
	// CompressionLight 轻度有损压缩，优先保留清晰度
	CompressionLight CompressionLevel = iota
	// CompressionMedium 均衡有损压缩，兼顾清晰度与体积
	CompressionMedium
	// CompressionStrong 强力有损压缩，优先减小文件体积
	CompressionStrong
)

// 并行预压缩条目的写出方式枚举
const (
	zipPreparedBytes zipPreparedKind = iota
	zipPreparedRawFile
	zipPreparedStoreFile
	zipPreparedDir
	zipPreparedStaged
	zipPreparedLargeEntry
)

// zipParallelMinEntries与zipParallelMinBytes定义启用并行ZIP压缩的最小条目与字节阈值，低于阈值走单线程同步直压
const (
	zipParallelMinEntries = 8
	zipParallelMinBytes   = 256 << 10
	maxOutputPooledBuf    = 2 << 20
)

// compressionImageSafety 扫描结构XML时收集的内容特征标志位
const (
	safetyFlagHasImageLike uint8 = 1 << iota
	safetyFlagHasPattern
	safetyFlagHasDrawParam
)

// zipCopyBufPool 复用ZIP流式读取与复制所需的32KiB缓冲
var zipCopyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 32*1024)
		return &buf
	},
}

// outputBytesBufPool 复用ZIP预压缩与有界图像编码的临时输出缓冲，消除翻倍扩容与早停废弃垃圾
var outputBytesBufPool = sync.Pool{
	New: func() any {
		return new(bytes.Buffer)
	},
}

// CompressionMode 选择原始、无损或有损输出策略
type CompressionMode uint8

// CompressionLevel 选择轻压、均衡或强压，仅用于有损模式
type CompressionLevel uint8

// CompressionOptions 配置输出压缩，原始模式沿用现有输出策略，不额外优化
// Quality为有损质量1至100，0按Level使用85、60或40
// MaxDPI为图片降采样目标1至9600，0按Level使用不限、150或96，不改变页面尺寸或整页导出精度
// 无损表示不引入额外损失，不保证跨格式转换可逆；有损不光栅化文字和矢量
type CompressionOptions struct {
	Mode    CompressionMode
	Level   CompressionLevel
	Quality int
	MaxDPI  int
}

// WriteOptions 配置OFD文档输出副本的压缩策略、输出加密口令与脱密许可，不修改编辑资源和撤销记录
// OutputPassword非空时对输出OFD启用口令加密，留空时沿用编辑器原有加密策略；AllowDecrypted为true时允许明文输出加密文档
type WriteOptions struct {
	Compression    CompressionOptions
	OutputPassword []byte
	AllowDecrypted bool
}

// ExportOptions 配置编辑文档的跨格式导出目标、压缩策略、Office/HTML选项、输出加密口令与脱密许可，Format为空默认OFD，不修改编辑资源和撤销记录
// OutputPassword非空时对支持加密的输出格式(OFD/PDF/DOCX/XLSX/PPTX)启用口令加密，留空时沿用编辑器原有加密策略
// 源文档受加密保护且目标无法保留加密时默认返回ErrEncryptionPolicyRequired，设置AllowDecrypted为true可显式允许明文或脱密导出
type ExportOptions struct {
	Format         string
	Compression    CompressionOptions
	OOXExport      OOXExportOptions
	HTML           HTMLOptions
	OutputPassword []byte
	AllowDecrypted bool
}

// packageScanSnapshot 维护单次输出会话级不可变扫描快照，将多遍全包XML重解收敛为单遍
type packageScanSnapshot struct {
	preservedReady bool
	preservedFiles map[string]bool
	resScanReady   bool
	resScanKey     [32]byte
	resScanCollect bool
	resRefs        *editorResourceRefs
	resResources   []string
	resReferences  map[string]*editorResourceRefs
	resSafe        bool
	stagedFiles    []string
}

// outputOptimization 保存单次写出的配置、图片路径及压缩进度，复用压缩器与单趟扫描快照
type outputOptimization struct {
	ctx              context.Context
	options          CompressionOptions
	images           map[string]bool
	sizes            map[string]image.Point
	protectionReady  bool
	protected        bool
	protectedDocs    map[int]bool
	protectedFiles   map[string]bool
	completed        int
	deflater         *gfxgo.FlateWriter
	resources        *editorResourceSelection
	references       *renderCache[editorScanKey, editorScanValue]
	scan             *packageScanSnapshot
	outputPassword   []byte
	allowDecrypted   bool
	storeOnly        bool
	noPlaintextSpill bool
}

// outputCompressionBuffer 限制候选ZIP编码，不能缩小时终止本次压缩
type outputCompressionBuffer struct {
	buffer   *bytes.Buffer
	limit    int
	exceeded bool
}

// zipPreparedKind 标识并行预压缩条目的最终写出方式
type zipPreparedKind uint8

// zipPreparedEntry 保存单个ZIP条目的预压缩输入、结果、池化输入输出缓冲与同步信号
type zipPreparedEntry struct {
	kind       zipPreparedKind
	header     zip.FileHeader
	data       []byte
	dataBuf    *bytes.Buffer
	payload    []byte
	payloadBuf *bytes.Buffer
	file       *zip.File
	staged     *editorStagedPage
	estBytes   int64
	err        error
	done       chan struct{}
}

// zipParallelWriter 在有界滑动窗口与内存预算内并行预压缩ZIP条目，小文档自动切换单线程同步直压零Goroutine写出
type zipParallelWriter struct {
	editor     *Editor
	archive    *zip.Writer
	ctx        context.Context
	cancel     context.CancelFunc
	jobs       chan *zipPreparedEntry
	ring       []*zipPreparedEntry
	head       int
	count      int
	window     int
	maxBytes   int64
	inFlight   int64
	copyBufPtr *[]byte
	copyBuf    []byte
	deflater   *gfxgo.FlateWriter
	group      sync.WaitGroup
	optimize   bool
	syncDirect bool
	closed     bool
}

// acquireZipCopyBuf 从对象池借用32KiB复制缓冲
// 返回: *[]byte 池化句柄, []byte 字节切片
func acquireZipCopyBuf() (*[]byte, []byte) {
	ptr := zipCopyBufPool.Get().(*[]byte)
	return ptr, *ptr
}

// releaseZipCopyBuf 将32KiB复制缓冲归还对象池
// 入参: ptr 池化句柄
func releaseZipCopyBuf(ptr *[]byte) {
	if ptr != nil {
		zipCopyBufPool.Put(ptr)
	}
}

// estimateZipWriteScale 快速估算本次ZIP写出的条目数与总未压缩字节数，超出小文档阈值后立即早停
// 入参: editor 编辑器快照
// 返回: int 估算条目数, uint64 估算未压缩字节数, bool 是否可确定规模
func estimateZipWriteScale(editor *Editor) (int, uint64, bool) {
	if editor == nil {
		return 0, 0, false
	}
	entries := 0
	var total uint64
	addResourceSizes := func() bool {
		for i := range editor.resources {
			if editor.resources[i].name == "" {
				continue
			}
			entries++
			total += uint64(len(editor.resources[i].data))
			if entries > zipParallelMinEntries || total > zipParallelMinBytes {
				return false
			}
		}
		return true
	}
	if editor.source != nil && editor.source.reader != nil {
		reader := editor.source.reader
		if reader.fastZip != nil && reader.zip == nil {
			totalCount := reader.fastZip.fileCount()
			for i := range totalCount {
				entries++
				total += reader.fastZip.entry(i).uncompSize
				if entries > zipParallelMinEntries || total > zipParallelMinBytes {
					return max(entries, totalCount), total, true
				}
			}
		} else if reader.zip != nil {
			totalCount := len(reader.zip.File)
			for _, f := range reader.zip.File {
				if isZipDirEntry(f) {
					continue
				}
				entries++
				total += f.UncompressedSize64
				if entries > zipParallelMinEntries || total > zipParallelMinBytes {
					return max(entries, totalCount), total, true
				}
			}
		} else if src := reader.encryptedSource(); src != nil {
			srcNames := src.names()
			for _, name := range srcNames {
				entries++
				if sz, ok := src.size(name); ok {
					total += sz
				}
				if entries > zipParallelMinEntries || total > zipParallelMinBytes {
					return max(entries, len(srcNames)), total, true
				}
			}
		}
		for name, data := range reader.files {
			if !reader.hasArchivePath(name) {
				entries++
			}
			total += uint64(len(data))
			if entries > zipParallelMinEntries || total > zipParallelMinBytes {
				return max(entries, len(reader.files)), total, true
			}
		}
		if !addResourceSizes() {
			return max(entries, len(editor.resources)+len(editor.pages)), total, true
		}
		return entries, total, true
	}
	if len(editor.pages) == 0 {
		return 0, 0, true
	}
	entries = len(editor.pages) + 3
	if entries > zipParallelMinEntries {
		return entries, total, true
	}
	if !addResourceSizes() {
		return entries, total, true
	}
	for i := range editor.pages {
		total += 512
		for j := range editor.pages[i].Content.Layer {
			total += uint64(len(editor.pages[i].Content.Layer[j].Objects)) * 256
			if total > zipParallelMinBytes {
				return entries, total, true
			}
		}
	}
	return entries, total, true
}

// newZipParallelWriter 在压缩写包且具备多核预算时创建有界并行预压缩流水线，小文档走同步直压快路
// 入参: editor 编辑器快照, archive 输出归档, ctx 取消上下文
// 返回: *zipParallelWriter 预压缩流水线，单核时返回nil
func newZipParallelWriter(editor *Editor, archive *zip.Writer, ctx context.Context) *zipParallelWriter {
	if editor.output == nil || editor.output.storeOnly || editor.output.options.Mode == CompressionUnchanged {
		return nil
	}
	return newZipParallelWriterWithMode(editor, archive, ctx, true)
}

// newZipParallelWriterAll 为原始及优化压缩写包创建有界并行预压缩流水线，小文档走同步直压快路
// 入参: editor 编辑器快照, archive 输出归档, ctx 取消上下文
// 返回: *zipParallelWriter 预压缩流水线，单核时返回nil
func newZipParallelWriterAll(editor *Editor, archive *zip.Writer, ctx context.Context) *zipParallelWriter {
	if editor.output != nil && editor.output.storeOnly {
		return nil
	}
	optimize := editor.output != nil && editor.output.options.Mode != CompressionUnchanged
	return newZipParallelWriterWithMode(editor, archive, ctx, optimize)
}

// newZipParallelWriterWithMode 按压缩模式与文档规模初始化同步直压或有界并行预压缩流水线
// 入参: editor 编辑器快照, archive 输出归档, ctx 取消上下文, optimize 是否执行体积优化重压
// 返回: *zipParallelWriter 预压缩流水线，单核时返回nil
func newZipParallelWriterWithMode(editor *Editor, archive *zip.Writer, ctx context.Context, optimize bool) *zipParallelWriter {
	entries, estBytes, known := estimateZipWriteScale(editor)
	return newZipParallelWriterWithHint(editor, archive, ctx, optimize, entries, estBytes, known)
}

// newZipParallelWriterWithHint 按已知或估算的条目与字节规模初始化同步直压或有界并行预压缩流水线
// 入参: editor 编辑器快照, archive 输出归档, ctx 取消上下文, optimize 是否执行体积优化重压, entries 估算条目数, estBytes 估算字节数, known 是否已确定规模
// 返回: *zipParallelWriter 预压缩流水线，单核时返回nil
func newZipParallelWriterWithHint(editor *Editor, archive *zip.Writer, ctx context.Context, optimize bool, entries int, estBytes uint64, known bool) *zipParallelWriter {
	workers := conversionWorkers(ctx)
	if workers <= 1 {
		return nil
	}
	if known && entries <= zipParallelMinEntries && estBytes <= zipParallelMinBytes {
		return &zipParallelWriter{
			editor:     editor,
			archive:    archive,
			ctx:        ctx,
			optimize:   optimize,
			syncDirect: true,
		}
	}
	if known && entries > 0 && entries < workers {
		workers = entries
	}
	window := min(workers*2, 32)
	maxBytes := int64(min(int64(workers)*(8<<20), 64<<20))
	if pool, _ := ctx.Value(conversionPoolKey{}).(*ConversionPool); pool != nil {
		if available := pool.memoryLimit(); available > 0 {
			maxBytes = max(int64(8<<20), min(maxBytes, available/2))
		}
	}
	runCtx, cancel := context.WithCancel(ctx)
	writer := &zipParallelWriter{
		editor:   editor,
		archive:  archive,
		ctx:      runCtx,
		cancel:   cancel,
		jobs:     make(chan *zipPreparedEntry, window),
		ring:     make([]*zipPreparedEntry, window),
		window:   window,
		maxBytes: maxBytes,
		optimize: optimize,
	}
	for range workers {
		writer.group.Go(writer.workerLoop)
	}
	return writer
}

// acquireOutputDeflater 从gfxgo全局强热池借用最高等级DEFLATE压缩器
// 入参: writer 编码目标
// 返回: *gfxgo.FlateWriter 压缩器
func acquireOutputDeflater(writer io.Writer) *gfxgo.FlateWriter {
	return gfxgo.AcquireFlateWriter(writer, 9)
}

// releaseOutputDeflater 归还最高等级DEFLATE压缩器到gfxgo全局强热池
// 入参: deflater 压缩器
func releaseOutputDeflater(deflater *gfxgo.FlateWriter) {
	gfxgo.ReleaseFlateWriter(deflater)
}

// isPrecompressedOutputExt 判断条目扩展名是否属于已高度压缩的媒体或归档格式
// 入参: name 条目路径
// 返回: bool 是否属于已压缩后缀
func isPrecompressedOutputExt(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".jb2", ".jbig2", ".jp2", ".j2k", ".jxl", ".jxr", ".wdp", ".hdp", ".zip", ".pdf", ".ofd":
		return true
	}
	return false
}

// isCompressedTIFF 依据TIFF6.0与BigTIFF标准解析IFD的Compression标签，全部页面均为压缩编码时返回true
// 入参: data TIFF原始字节
// 返回: bool 内部是否均为压缩编码
func isCompressedTIFF(data []byte) bool {
	if len(data) < 8 {
		return false
	}
	var order binary.ByteOrder
	switch {
	case data[0] == 'I' && data[1] == 'I':
		order = binary.LittleEndian
	case data[0] == 'M' && data[1] == 'M':
		order = binary.BigEndian
	default:
		return false
	}
	version := order.Uint16(data[2:4])
	if version == 42 {
		offset := uint64(order.Uint32(data[4:8]))
		if offset == 0 {
			return false
		}
		var visited map[uint64]bool
		for steps := 0; offset != 0 && steps < 64; steps++ {
			if offset+2 > uint64(len(data)) {
				return false
			}
			if steps > 0 {
				if visited == nil {
					visited = make(map[uint64]bool, 4)
				}
				if visited[offset] {
					break
				}
				visited[offset] = true
			}
			count := uint64(order.Uint16(data[offset : offset+2]))
			entriesEnd := offset + 2 + count*12
			if entriesEnd+4 > uint64(len(data)) {
				return false
			}
			compression := uint16(1)
			for i := uint64(0); i < count; i++ {
				pos := offset + 2 + i*12
				tag := order.Uint16(data[pos : pos+2])
				if tag == 259 {
					fieldType := order.Uint16(data[pos+2 : pos+4])
					fieldCount := order.Uint32(data[pos+4 : pos+8])
					if fieldType == 3 && fieldCount == 1 {
						compression = order.Uint16(data[pos+8 : pos+10])
					}
					break
				}
				if tag > 259 {
					break
				}
			}
			if compression == 1 || compression == 32771 {
				return false
			}
			offset = uint64(order.Uint32(data[entriesEnd : entriesEnd+4]))
		}
		return true
	}
	if version == 43 && len(data) >= 16 && order.Uint16(data[4:6]) == 8 && order.Uint16(data[6:8]) == 0 {
		offset := order.Uint64(data[8:16])
		if offset == 0 {
			return false
		}
		var visited map[uint64]bool
		for steps := 0; offset != 0 && steps < 64; steps++ {
			if offset+8 > uint64(len(data)) {
				return false
			}
			if steps > 0 {
				if visited == nil {
					visited = make(map[uint64]bool, 4)
				}
				if visited[offset] {
					break
				}
				visited[offset] = true
			}
			count := order.Uint64(data[offset : offset+8])
			if count > (uint64(len(data))-offset-8)/20 {
				return false
			}
			entriesEnd := offset + 8 + count*20
			if entriesEnd+8 > uint64(len(data)) {
				return false
			}
			compression := uint16(1)
			for i := uint64(0); i < count; i++ {
				pos := offset + 8 + i*20
				tag := order.Uint16(data[pos : pos+2])
				if tag == 259 {
					fieldType := order.Uint16(data[pos+2 : pos+4])
					fieldCount := order.Uint64(data[pos+4 : pos+12])
					if fieldType == 3 && fieldCount == 1 {
						compression = order.Uint16(data[pos+12 : pos+14])
					}
					break
				}
				if tag > 259 {
					break
				}
			}
			if compression == 1 || compression == 32771 {
				return false
			}
			offset = order.Uint64(data[entriesEnd : entriesEnd+8])
		}
		return true
	}
	return false
}

// isPrecompressedOutputData 结合扩展名与TIFF内容编码判断条目是否应采用zip.Store直写
// 入参: name 条目路径, data 条目原始字节
// 返回: bool 是否属于已压缩内容
func isPrecompressedOutputData(name string, data []byte) bool {
	if isPrecompressedOutputExt(name) {
		return true
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".tif", ".tiff":
		return isCompressedTIFF(data)
	}
	return false
}

// outputEntryMethod 统一按内容与扩展名决定条目的ZIP存储方式
// 入参: name 条目路径, data 条目原始字节
// 返回: uint16 zip.Store或zip.Deflate
func outputEntryMethod(name string, data []byte) uint16 {
	if isPrecompressedOutputData(name, data) {
		return zip.Store
	}
	return zip.Deflate
}

// acquireOutputBytesBuf 从对象池借用有界输出缓冲并按需预增长以消除多轮翻倍扩容
// 入参: hint 预估输出字节数
// 返回: *bytes.Buffer 可写缓冲
func acquireOutputBytesBuf(hint int) *bytes.Buffer {
	buf := outputBytesBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	if hint > 0 {
		want := min(hint, maxOutputPooledBuf)
		if buf.Cap() < want {
			buf.Grow(want)
		}
	}
	return buf
}

// releaseOutputBytesBuf 重置并归还不超过上限的输出缓冲，避免超大块常驻对象池
// 入参: buf 待归还缓冲
func releaseOutputBytesBuf(buf *bytes.Buffer) {
	if buf == nil {
		return
	}
	if buf.Cap() <= maxOutputPooledBuf {
		buf.Reset()
		outputBytesBufPool.Put(buf)
	}
}

// compressDefaultBytesWithDeflater 使用默认压缩器完整压缩内存数据并响应取消，返回池化缓冲由调用方写出后归还
// 入参: ctx 取消上下文, deflater 压缩器, data 未压缩数据
// 返回: []byte DEFLATE编码字节, *bytes.Buffer 池化缓冲, error 取消或编码错误
func compressDefaultBytesWithDeflater(ctx context.Context, deflater *gfxgo.FlateWriter, data []byte) ([]byte, *bytes.Buffer, error) {
	compressed := acquireOutputBytesBuf(min(len(data)/3+256, 256<<10))
	deflater.Reset(compressed)
	for offset := 0; offset < len(data); {
		if err := ctx.Err(); err != nil {
			deflater.Reset(io.Discard)
			releaseOutputBytesBuf(compressed)
			return nil, nil, err
		}
		end := min(offset+64<<10, len(data))
		if _, err := deflater.Write(data[offset:end]); err != nil {
			deflater.Reset(io.Discard)
			releaseOutputBytesBuf(compressed)
			return nil, nil, err
		}
		offset = end
	}
	if err := deflater.Close(); err != nil {
		deflater.Reset(io.Discard)
		releaseOutputBytesBuf(compressed)
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		releaseOutputBytesBuf(compressed)
		return nil, nil, err
	}
	return compressed.Bytes(), compressed, nil
}

// compressOutputBytesWithDeflater 使用指定压缩器压缩内存数据并限制候选体积，超限即归还池化缓冲零垃圾退出
// 入参: ctx 取消上下文, deflater 压缩器, data 未压缩数据, limit 候选体积上限
// 返回: []byte 更小的DEFLATE编码, *bytes.Buffer 池化缓冲, error 取消或编码错误
func compressOutputBytesWithDeflater(ctx context.Context, deflater *gfxgo.FlateWriter, data []byte, limit int) ([]byte, *bytes.Buffer, error) {
	bound := min(limit, outputOptimizationBufferLimit)
	compressed := acquireOutputBytesBuf(min(bound/2+256, 256<<10))
	output := &outputCompressionBuffer{buffer: compressed, limit: bound}
	deflater.Reset(output)
	for offset := 0; offset < len(data); {
		if err := ctx.Err(); err != nil {
			deflater.Reset(io.Discard)
			releaseOutputBytesBuf(compressed)
			return nil, nil, err
		}
		end := min(offset+64<<10, len(data))
		if _, err := deflater.Write(data[offset:end]); err != nil {
			deflater.Reset(io.Discard)
			releaseOutputBytesBuf(compressed)
			if err == io.ErrShortBuffer {
				return nil, nil, ctx.Err()
			}
			return nil, nil, err
		}
		offset = end
	}
	if err := deflater.Close(); err != nil {
		deflater.Reset(io.Discard)
		releaseOutputBytesBuf(compressed)
		if err == io.ErrShortBuffer {
			return nil, nil, ctx.Err()
		}
		return nil, nil, err
	}
	if compressed.Len() >= limit {
		releaseOutputBytesBuf(compressed)
		return nil, nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		releaseOutputBytesBuf(compressed)
		return nil, nil, err
	}
	return compressed.Bytes(), compressed, nil
}

// compressOutputFileWithDeflater 分块重压缩ZIP条目，超过体积上限时立即早停并归还池化缓冲
// 入参: ctx 取消上下文, deflater 压缩器, file 原始条目, buffer 读取缓冲, limit 候选体积上限
// 返回: []byte 更小的DEFLATE编码, *bytes.Buffer 池化缓冲, error 读取、编码或取消错误
func compressOutputFileWithDeflater(ctx context.Context, deflater *gfxgo.FlateWriter, file *zip.File, buffer []byte, limit int) ([]byte, *bytes.Buffer, error) {
	input, err := file.Open()
	if err != nil {
		return nil, nil, err
	}
	defer input.Close()
	bound := min(limit, outputOptimizationBufferLimit)
	hint := min(bound/3+256, 256<<10)
	if file.Method == zip.Deflate {
		hint = min(bound, 512<<10)
	}
	compressed := acquireOutputBytesBuf(hint)
	output := &outputCompressionBuffer{buffer: compressed, limit: bound}
	deflater.Reset(output)
	source := imageInput{ReadCloser: input, ctx: ctx}
	_, err = io.CopyBuffer(deflater, source, buffer)
	if output.exceeded {
		deflater.Reset(io.Discard)
		releaseOutputBytesBuf(compressed)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, nil, ctxErr
		}
		return nil, nil, nil
	}
	closeErr := deflater.Close()
	if ctxErr := ctx.Err(); ctxErr != nil {
		deflater.Reset(io.Discard)
		releaseOutputBytesBuf(compressed)
		return nil, nil, ctxErr
	}
	if err != nil {
		deflater.Reset(io.Discard)
		releaseOutputBytesBuf(compressed)
		return nil, nil, err
	}
	if output.exceeded {
		deflater.Reset(io.Discard)
		releaseOutputBytesBuf(compressed)
		return nil, nil, nil
	}
	if closeErr != nil {
		deflater.Reset(io.Discard)
		releaseOutputBytesBuf(compressed)
		return nil, nil, closeErr
	}
	if compressed.Len() >= limit {
		releaseOutputBytesBuf(compressed)
		return nil, nil, nil
	}
	return compressed.Bytes(), compressed, nil
}

// prepareOutputHeader 更新原始ZIP编码属性，保留名称、备注和字符集标记
// 入参: header 条目属性, method 编码方法, size 原始尺寸, packed 编码尺寸, checksum 校验值
func prepareOutputHeader(header *zip.FileHeader, method uint16, size, packed uint64, checksum uint32) {
	header.Method, header.ReaderVersion = method, 20
	header.CreatorVersion = header.CreatorVersion&0xff00 | 20
	header.CRC32, header.UncompressedSize64, header.CompressedSize64 = checksum, size, packed
	header.Flags &^= 8
	header.Extra = outputZIPExtra(header.Extra)
	if header.NonUTF8 {
		header.Flags &^= 0x800
	} else if utf8.ValidString(header.Name) && utf8.ValidString(header.Comment) {
		for _, value := range header.Name + header.Comment {
			if value < 0x20 || value > 0x7d || value == 0x5c {
				header.Flags |= 0x800
				break
			}
		}
	}
}

// outputZIPExtra 保留扩展属性，移除由新归档重新生成的ZIP64尺寸及偏移
// 入参: extra 原始扩展属性
// 返回: []byte 输出扩展属性，不修改原始缓冲
func outputZIPExtra(extra []byte) []byte {
	var output []byte
	start := 0
	for offset := 0; offset+4 <= len(extra); {
		size := 4 + int(binary.LittleEndian.Uint16(extra[offset+2:]))
		if size > len(extra)-offset {
			break
		}
		if binary.LittleEndian.Uint16(extra[offset:]) == 1 {
			if output == nil {
				output = make([]byte, 0, len(extra))
			}
			output = append(output, extra[start:offset]...)
			start = offset + size
		}
		offset += size
	}
	if output == nil {
		return extra
	}
	return append(output, extra[start:]...)
}

// isCompressedTIFFFile 仅读取ZIP内TIFF前部字节判定是否已压缩，避免全量解压重压已压缩TIFF
// 入参: file 原始ZIP条目
// 返回: bool 是否为已压缩TIFF
func isCompressedTIFFFile(file *zip.File) bool {
	ext := strings.ToLower(path.Ext(file.Name))
	if ext != ".tif" && ext != ".tiff" {
		return false
	}
	rc, err := file.Open()
	if err != nil {
		return false
	}
	defer rc.Close()
	buf := make([]byte, int(min(file.UncompressedSize64, uint64(64<<10))))
	n, _ := io.ReadFull(rc, buf)
	if n < 8 {
		return false
	}
	return isCompressedTIFF(buf[:n])
}

// scanCompressionImageSafetyFast 单遍零反射扫描结构XML以收集蒙版关联图像并校验命名空间与结构安全性
// 入参: ctx 取消上下文, data 文件字节, name 文件路径, structured 是否结构化XML模式
// 返回: []string 需保护的规范资源ID列表, bool 是否安全, bool 是否由快速扫描器完成, error 取消错误
func scanCompressionImageSafetyFast(ctx context.Context, data []byte, name string, structured bool) ([]string, bool, bool, error) {
	masks, safe, _, handled, err := scanCompressionImageSafetyDetail(ctx, data, name, structured)
	return masks, safe, handled, err
}

// scanCompressionImageSafetyDetail 单遍零反射扫描结构XML，除蒙版与安全性外同时收集含图/底纹/复合对象/绘制参数特征
// 入参: ctx 取消上下文, data 文件字节, name 文件路径, structured 是否结构化XML模式
// 返回: []string 需保护的规范资源ID列表, bool 是否安全, uint8 内容特征标志位, bool 是否由快速扫描器完成, error 取消错误
func scanCompressionImageSafetyDetail(ctx context.Context, data []byte, name string, structured bool) ([]string, bool, uint8, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, 0, false, err
	}
	pos := 0
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		pos = 3
	} else if len(data) >= 2 && (data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0) {
		return nil, false, 0, false, nil
	}
	n := len(data)
	for pos < n && isXMLSpace(data[pos]) {
		pos++
	}
	if pos >= n || data[pos] != '<' {
		return nil, !structured && !strings.EqualFold(path.Ext(name), ".xml"), 0, true, nil
	}
	type safetyFrame struct {
		fullName []byte
		local    string
		space    string
		nsMark   int
	}
	s := fastDocScanner{ctx: ctx, data: data, pos: pos, ns: make([]fastXMLNSBinding, 0, 8)}
	stack := make([]safetyFrame, 0, 16)
	var masks []string
	var flags uint8
	seen := false
	for {
		s.steps++
		if s.steps&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, false, 0, false, err
			}
		}
		if len(stack) == 0 {
			s.skipWS()
			if s.pos >= n {
				return masks, seen, flags, true, nil
			}
			if data[s.pos] != '<' {
				return nil, false, 0, true, nil
			}
		} else {
			lt := bytes.IndexByte(data[s.pos:], '<')
			if lt < 0 {
				return nil, false, 0, false, nil
			}
			if lt > 0 && !validFastXMLCharData(data[s.pos:s.pos+lt]) {
				return nil, false, 0, false, nil
			}
			s.pos += lt
		}
		if s.pos+1 >= n {
			return nil, false, 0, false, nil
		}
		next := data[s.pos+1]
		if next == '!' {
			if s.pos+4 <= n && data[s.pos+2] == '-' && data[s.pos+3] == '-' {
				s.pos += 4
				if !s.skipComment() {
					return nil, false, 0, false, nil
				}
				continue
			}
			if len(stack) > 0 && s.pos+9 <= n && bytes.Equal(data[s.pos:s.pos+9], []byte("<![CDATA[")) {
				idx := bytes.Index(data[s.pos+9:], []byte("]]>"))
				if idx < 0 {
					return nil, false, 0, false, nil
				}
				s.pos += 9 + idx + 3
				continue
			}
			return nil, false, 0, false, nil
		}
		if next == '?' {
			s.pos += 2
			if !s.skipPI() {
				return nil, false, 0, false, nil
			}
			continue
		}
		if next == '/' {
			if len(stack) == 0 {
				return nil, false, 0, false, nil
			}
			endStart := s.pos + 2
			gt := bytes.IndexByte(data[endStart:], '>')
			if gt < 0 {
				return nil, false, 0, false, nil
			}
			endName := trimRightASCIIWhitespace(data[endStart : endStart+gt])
			top := stack[len(stack)-1]
			if !bytes.Equal(endName, top.fullName) {
				return nil, false, 0, false, nil
			}
			s.pos = endStart + gt + 1
			s.popNS(top.nsMark)
			stack = stack[:len(stack)-1]
			continue
		}
		p := s.pos + 1
		if p >= n || !validFastXMLNameStart(data[p]) {
			return nil, false, 0, false, nil
		}
		nameStart := p
		colon := -1
		for p < n {
			c := data[p]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
				break
			}
			if c == ':' {
				if colon >= 0 {
					return nil, false, 0, false, nil
				}
				colon = p
			} else if c == '<' || c == '"' || c == '\'' || c == '=' || c < 0x20 {
				return nil, false, 0, false, nil
			}
			p++
		}
		if p == nameStart || p >= n {
			return nil, false, 0, false, nil
		}
		fullName := data[nameStart:p]
		var prefix, localBytes []byte
		if colon >= 0 {
			prefix = data[nameStart:colon]
			localBytes = data[colon+1 : p]
			if len(prefix) == 0 || len(localBytes) == 0 || !validFastXMLNameStart(localBytes[0]) {
				return nil, false, 0, false, nil
			}
		} else {
			localBytes = fullName
		}
		nsMark := len(s.ns)
		var resRaw, subRaw, maskRaw []byte
		var hasRes, hasSub, hasMask, selfEnd bool
		var seenAttrs [16][]byte
		seenCount := 0
		needSpace := false
		for {
			wsStart := p
			for p < n && (data[p] == ' ' || data[p] == '\t' || data[p] == '\n' || data[p] == '\r') {
				p++
			}
			if p >= n {
				return nil, false, 0, false, nil
			}
			if data[p] == '>' {
				p++
				break
			}
			if data[p] == '/' {
				if p+1 >= n || data[p+1] != '>' {
					return nil, false, 0, false, nil
				}
				selfEnd = true
				p += 2
				break
			}
			if needSpace && p == wsStart {
				return nil, false, 0, false, nil
			}
			if !validFastXMLNameStart(data[p]) {
				return nil, false, 0, false, nil
			}
			aStart := p
			aColon := -1
			for p < n {
				c := data[p]
				if c == '=' || c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
					break
				}
				if c == ':' {
					if aColon >= 0 {
						return nil, false, 0, false, nil
					}
					aColon = p
				} else if c == '<' || c == '"' || c == '\'' || c < 0x20 {
					return nil, false, 0, false, nil
				}
				p++
			}
			aEnd := p
			for p < n && (data[p] == ' ' || data[p] == '\t' || data[p] == '\n' || data[p] == '\r') {
				p++
			}
			if aEnd == aStart || p >= n || data[p] != '=' {
				return nil, false, 0, false, nil
			}
			p++
			for p < n && (data[p] == ' ' || data[p] == '\t' || data[p] == '\n' || data[p] == '\r') {
				p++
			}
			if p >= n || (data[p] != '"' && data[p] != '\'') {
				return nil, false, 0, false, nil
			}
			quote := data[p]
			p++
			vStart := p
			hasAmp := false
			for p < n && data[p] != quote {
				b := data[p]
				if b == '<' || b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
					return nil, false, 0, false, nil
				}
				if b == '&' {
					hasAmp = true
				}
				p++
			}
			if p >= n {
				return nil, false, 0, false, nil
			}
			val := data[vStart:p]
			p++
			needSpace = true
			fullAttr := data[aStart:aEnd]
			if seenCount >= len(seenAttrs) {
				return nil, false, 0, false, nil
			}
			for i := 0; i < seenCount; i++ {
				if bytes.Equal(seenAttrs[i], fullAttr) {
					return nil, false, 0, false, nil
				}
			}
			seenAttrs[seenCount] = fullAttr
			seenCount++
			if aColon >= 0 {
				aPrefix := data[aStart:aColon]
				aLocal := data[aColon+1 : aEnd]
				if len(aPrefix) == 0 || len(aLocal) == 0 || !validFastXMLNameStart(aLocal[0]) {
					return nil, false, 0, false, nil
				}
				if len(aPrefix) == 5 && string(aPrefix) == "xmlns" {
					uri, ok := decodeXMLAttrValue(val)
					if !ok {
						return nil, false, 0, false, nil
					}
					s.ns = append(s.ns, fastXMLNSBinding{prefix: string(aLocal), uri: uri})
					continue
				}
				if len(aPrefix) != 3 || aPrefix[0] != 'x' || aPrefix[1] != 'm' || aPrefix[2] != 'l' {
					return nil, false, 0, false, nil
				}
				if hasAmp {
					if _, ok := decodeXMLAttrValue(val); !ok {
						return nil, false, 0, false, nil
					}
				}
				continue
			}
			aLocal := data[aStart:aEnd]
			if len(aLocal) == 5 && string(aLocal) == "xmlns" {
				uri, ok := decodeXMLAttrValue(val)
				if !ok {
					return nil, false, 0, false, nil
				}
				s.ns = append(s.ns, fastXMLNSBinding{prefix: "", uri: uri})
				continue
			}
			switch string(aLocal) {
			case "ResourceID":
				resRaw = val
				hasRes = true
			case "Substitution":
				subRaw = val
				hasSub = true
			case "ImageMask":
				maskRaw = val
				hasMask = true
			case "DrawParam":
				flags |= safetyFlagHasDrawParam
				if hasAmp {
					if _, ok := decodeXMLAttrValue(val); !ok {
						return nil, false, 0, false, nil
					}
				}
			default:
				if hasAmp {
					if _, ok := decodeXMLAttrValue(val); !ok {
						return nil, false, 0, false, nil
					}
				}
			}
		}
		space, bound := s.lookupNS(prefix)
		if !bound {
			return nil, false, 0, false, nil
		}
		s.pos = p
		if len(stack) == 0 && seen {
			return nil, false, 0, true, nil
		}
		seen = true
		if len(stack) != 0 && classifyOFDNamespace(space) == ofdXMLUnknown && space != stack[len(stack)-1].space {
			return nil, false, 0, true, nil
		}
		local := ""
		switch string(localBytes) {
		case "Extension":
			local = "Extension"
		case "Data":
			local = "Data"
		case "ImageObject", "CompositeObject":
			flags |= safetyFlagHasImageLike
		case "Pattern":
			flags |= safetyFlagHasImageLike | safetyFlagHasPattern
		}
		if len(stack) != 0 && stack[len(stack)-1].local == "Extension" && local == "Data" {
			if !selfEnd && !s.skipElement(fullName) {
				return nil, false, 0, false, nil
			}
			s.popNS(nsMark)
			continue
		}
		if hasMask {
			flags |= safetyFlagHasImageLike
			mv, ok := decodeXMLAttrValue(maskRaw)
			if !ok {
				return nil, false, 0, false, nil
			}
			masks = append(masks, editorResourceID(mv))
			resID := ""
			if hasRes {
				rv, ok := decodeXMLAttrValue(resRaw)
				if !ok {
					return nil, false, 0, false, nil
				}
				resID = editorResourceID(rv)
			}
			masks = append(masks, resID)
			if hasSub {
				sv, ok := decodeXMLAttrValue(subRaw)
				if !ok {
					return nil, false, 0, false, nil
				}
				if subID := editorResourceID(sv); subID != "" {
					masks = append(masks, subID)
				}
			}
		} else {
			if hasRes && bytes.IndexByte(resRaw, '&') >= 0 {
				if _, ok := decodeXMLAttrValue(resRaw); !ok {
					return nil, false, 0, false, nil
				}
			}
			if hasSub && bytes.IndexByte(subRaw, '&') >= 0 {
				if _, ok := decodeXMLAttrValue(subRaw); !ok {
					return nil, false, 0, false, nil
				}
			}
		}
		if selfEnd {
			s.popNS(nsMark)
			continue
		}
		stack = append(stack, safetyFrame{fullName: fullName, local: local, space: space, nsMark: nsMark})
	}
}

// Validate 检查压缩档位、画质及精度范围
// 返回: error 参数错误
func (o CompressionOptions) Validate() error {
	if o.Mode > CompressionLossy {
		return fmt.Errorf("invalid compression mode %d", o.Mode)
	}
	if o.Level > CompressionStrong {
		return fmt.Errorf("invalid compression level %d", o.Level)
	}
	if o.Quality < 0 || o.Quality > 100 {
		return fmt.Errorf("compression quality must be between 0 and 100")
	}
	if o.MaxDPI < 0 {
		return fmt.Errorf("compression max DPI must not be negative")
	}
	return nil
}

// ImageQuality 返回有损编码使用的画质
// 返回: int 编码画质
func (o CompressionOptions) ImageQuality() int {
	if o.Quality > 0 {
		return o.Quality
	}
	switch o.Level {
	case CompressionMedium:
		return 60
	case CompressionStrong:
		return 40
	default:
		return 85
	}
}

// ImageDPI 返回嵌入图片的降采样目标精度，0表示不降采样
// 返回: int 目标精度
func (o CompressionOptions) ImageDPI() int {
	if o.MaxDPI > 0 {
		return o.MaxDPI
	}
	switch o.Level {
	case CompressionMedium:
		return 150
	case CompressionStrong:
		return 96
	default:
		return 0
	}
}

// pdfOptions 转换为PDF底层压缩配置
// 返回: pdfgo.CompressionOptions PDF压缩选项
func (o CompressionOptions) pdfOptions() pdfgo.CompressionOptions {
	return pdfgo.CompressionOptions{
		Mode:    pdfgo.CompressionMode(o.Mode),
		Level:   pdfgo.CompressionLevel(o.Level),
		Quality: o.Quality,
		MaxDPI:  o.MaxDPI,
	}
}

// pngLevel 根据压缩模式与强弱等级映射无损PNG压缩等级(3至9)
// 返回: int PNG压缩等级
func (o CompressionOptions) pngLevel() int {
	switch o.Mode {
	case CompressionLossless:
		return 9
	case CompressionLossy:
		switch o.Level {
		case CompressionStrong:
			return 9
		case CompressionMedium:
			return 6
		default:
			return 4
		}
	default:
		return 3
	}
}

// zipFlateLevel 根据压缩模式与强弱等级映射ZIP/OOXML包DEFLATE压缩等级
// 返回: int DEFLATE压缩等级, bool 是否显式启用了压缩覆写
func (o CompressionOptions) zipFlateLevel() (int, bool) {
	switch o.Mode {
	case CompressionLossless:
		return flate.BestCompression, true
	case CompressionLossy:
		switch o.Level {
		case CompressionStrong:
			return flate.BestCompression, true
		case CompressionMedium:
			return 6, true
		default:
			return flate.DefaultCompression, true
		}
	default:
		return flate.DefaultCompression, false
	}
}

// trackStagedFile 登记本次写出产生的落盘暂存文件路径以便统一清理
// 入参: path 临时文件路径
func (s *packageScanSnapshot) trackStagedFile(path string) {
	if s != nil && path != "" {
		s.stagedFiles = append(s.stagedFiles, path)
	}
}

// cleanupStagedFiles 删除本次写出登记的全部落盘暂存文件
func (s *packageScanSnapshot) cleanupStagedFiles() {
	if s == nil {
		return
	}
	for _, p := range s.stagedFiles {
		_ = os.Remove(p)
	}
	s.stagedFiles = nil
}

// cleanupStaged 清理当前写出会话关联的全部落盘暂存文件
func (o *outputOptimization) cleanupStaged() {
	if o != nil && o.scan != nil {
		o.scan.cleanupStagedFiles()
	}
}

// compressor 获取当前输出独占的压缩器，重置后不复用上一次编码状态
// 入参: writer 编码目标
// 返回: *gfxgo.FlateWriter 压缩器
func (o *outputOptimization) compressor(writer io.Writer) *gfxgo.FlateWriter {
	if o.deflater == nil {
		o.deflater = acquireOutputDeflater(writer)
		return o.deflater
	}
	o.deflater.Reset(writer)
	return o.deflater
}

// release 释放输出目标、归还压缩器并清零临时输出口令，由对象池按需复用或回收
func (o *outputOptimization) release() {
	if len(o.outputPassword) > 0 {
		clear(o.outputPassword)
		o.outputPassword = nil
	}
	if o.deflater == nil {
		return
	}
	releaseOutputDeflater(o.deflater)
	o.deflater = nil
}

// WriteToWithOptions 按指定压缩与加密策略写出OFD文档，签名文档不额外改写OFD资源内容
// 入参: ctx 取消上下文, writer 输出流, options 输出配置
// 返回: int64 已写入字节数, error 错误信息
func (e *Editor) WriteToWithOptions(ctx context.Context, writer io.Writer, options WriteOptions) (int64, error) {
	if e == nil {
		return 0, fmt.Errorf("editor is nil")
	}
	if writer == nil {
		return 0, fmt.Errorf("missing output writer")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := sameOutputFile(e.sourceFile, writer); err != nil {
		return 0, err
	}
	if err := options.Compression.Validate(); err != nil {
		return 0, err
	}
	if err := e.EnsureComplete(ctx); err != nil {
		return 0, err
	}
	snapshot, err := e.outputSnapshot(ctx, options)
	if err != nil {
		return 0, err
	}
	defer snapshot.output.release()
	var count int64
	return snapshot.WriteTo(convertWriter{ctx: ctx, writer: writer, count: &count})
}

// WritePagesTo 按指定顺序另存页面为独立OFD，仅为所选页面准备资源和压缩计划
// 保留关联资源、目录、注释和签章外观，生成新文档标识，不改变原文档和撤销记录
// 签章外观不代表原签名在导出文档中仍有效，页码不可重复或为空
// 入参: ctx 取消上下文, writer 输出流, indexes 零基页码, options 输出配置
// 返回: int64 已写入字节数, error 错误信息
func (e *Editor) WritePagesTo(ctx context.Context, writer io.Writer, indexes []int, options WriteOptions) (int64, error) {
	if e == nil {
		return 0, fmt.Errorf("editor is nil")
	}
	if writer == nil {
		return 0, fmt.Errorf("missing output writer")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = e.runtime.context(ctx)
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(indexes) == 0 {
		return 0, fmt.Errorf("no pages selected")
	}
	if err := e.validatePageIndexes(indexes); err != nil {
		return 0, err
	}
	if err := sameOutputFile(e.sourceFile, writer); err != nil {
		return 0, err
	}
	if err := options.Compression.Validate(); err != nil {
		return 0, err
	}
	if err := e.ensurePendingPagesContext(ctx, indexes); err != nil {
		return 0, err
	}
	if err := e.ensurePendingNavigationContext(ctx); err != nil {
		return 0, err
	}
	snapshot := *e
	snapshot.OnWriteProgress = editorProgress(e.OnWriteProgress).withContext(ctx)
	snapshot.output = &outputOptimization{ctx: ctx, options: options.Compression, outputPassword: slices.Clone(options.OutputPassword), allowDecrypted: options.AllowDecrypted}
	defer snapshot.output.release()
	var count int64
	return snapshot.writePagesTo(convertWriter{ctx: ctx, writer: writer, count: &count}, indexes)
}

// WritePagesToOutput 通过输出事务原子另存指定页面为OFD，取消或失败时自动回滚事务
// 入参: ctx 取消上下文, target 保存目标, indexes 零基页码, options 输出配置
// 返回: int64 已写入字节数, error 错误信息
func (e *Editor) WritePagesToOutput(ctx context.Context, target Output, indexes []int, options WriteOptions) (n int64, err error) {
	if e == nil {
		return 0, fmt.Errorf("editor is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if target == nil {
		return 0, ErrSaveTarget
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(indexes) == 0 {
		return 0, fmt.Errorf("no pages selected")
	}
	if err := e.validatePageIndexes(indexes); err != nil {
		return 0, err
	}
	if err := options.Compression.Validate(); err != nil {
		return 0, err
	}
	tx, err := target.Begin(ctx)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			abortErr := tx.Abort()
			if err != nil {
				err = errors.Join(err, abortErr)
			}
		}
	}()
	n, err = e.WritePagesTo(ctx, tx, indexes, options)
	if err != nil {
		return n, err
	}
	if err = ctx.Err(); err != nil {
		return n, err
	}
	err = tx.Commit()
	committed = true
	return n, err
}

// ExportTo 将当前完整文档导出为指定格式（OFD、PDF、XPS、OpenXPS、DOCX、XLSX、PPTX或HTML），Format为空默认OFD，不修改编辑状态及撤销记录
// 入参: ctx 取消上下文, writer 输出流, options 导出配置
// 返回: int64 已写入字节数, error 导出或写入错误
func (e *Editor) ExportTo(ctx context.Context, writer io.Writer, options ExportOptions) (int64, error) {
	if e == nil {
		return 0, fmt.Errorf("editor is nil")
	}
	if writer == nil {
		return 0, fmt.Errorf("missing output writer")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	format, err := normalizeDocumentFormat(options.Format)
	if err != nil {
		return 0, err
	}
	if err := sameOutputFile(e.sourceFile, writer); err != nil {
		return 0, err
	}
	if err := options.Compression.Validate(); err != nil {
		return 0, err
	}
	if format == FormatOFD {
		return e.WriteToWithOptions(ctx, writer, WriteOptions{
			Compression:    options.Compression,
			OutputPassword: options.OutputPassword,
			AllowDecrypted: options.AllowDecrypted,
		})
	}
	outPwd, err := e.resolveDocumentFormatPassword(format, options)
	if err != nil {
		return 0, err
	}
	if err := e.EnsureComplete(ctx); err != nil {
		return 0, err
	}
	return e.writeDocumentFormat(ctx, writer, format, nil, outPwd, options)
}

// ExportPagesTo 按指定顺序将所选页面导出为指定格式，Format为空默认OFD，页码不可重复或为空，不修改原文档和撤销记录
// 入参: ctx 取消上下文, writer 输出流, indexes 零基页码, options 导出配置
// 返回: int64 已写入字节数, error 导出或写入错误
func (e *Editor) ExportPagesTo(ctx context.Context, writer io.Writer, indexes []int, options ExportOptions) (int64, error) {
	if e == nil {
		return 0, fmt.Errorf("editor is nil")
	}
	if writer == nil {
		return 0, fmt.Errorf("missing output writer")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	format, err := normalizeDocumentFormat(options.Format)
	if err != nil {
		return 0, err
	}
	if len(indexes) == 0 {
		return 0, fmt.Errorf("no pages selected")
	}
	if err := e.validatePageIndexes(indexes); err != nil {
		return 0, err
	}
	if err := sameOutputFile(e.sourceFile, writer); err != nil {
		return 0, err
	}
	if err := options.Compression.Validate(); err != nil {
		return 0, err
	}
	if format == FormatOFD {
		return e.WritePagesTo(ctx, writer, indexes, WriteOptions{
			Compression:    options.Compression,
			OutputPassword: options.OutputPassword,
			AllowDecrypted: options.AllowDecrypted,
		})
	}
	outPwd, err := e.resolveDocumentFormatPassword(format, options)
	if err != nil {
		return 0, err
	}
	if err := e.ensurePendingPagesContext(ctx, indexes); err != nil {
		return 0, err
	}
	if err := e.ensurePendingNavigationContext(ctx); err != nil {
		return 0, err
	}
	return e.writeDocumentFormat(ctx, writer, format, indexes, outPwd, options)
}

// ExportToOutput 通过输出事务原子导出完整文档或指定页面为目标格式，indexes为nil表示全部页面，空非nil切片返回错误，不改变Editor保存目标
// 入参: ctx 取消上下文, target 保存目标, indexes 可选零基页码，nil表示全部页面, options 导出配置
// 返回: int64 已写入字节数, error 导出或提交错误
func (e *Editor) ExportToOutput(ctx context.Context, target Output, indexes []int, options ExportOptions) (n int64, err error) {
	if e == nil {
		return 0, fmt.Errorf("editor is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if target == nil {
		return 0, ErrSaveTarget
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	format, err := normalizeDocumentFormat(options.Format)
	if err != nil {
		return 0, err
	}
	if err := options.Compression.Validate(); err != nil {
		return 0, err
	}
	if indexes != nil {
		if len(indexes) == 0 {
			return 0, fmt.Errorf("no pages selected")
		}
		if err := e.validatePageIndexes(indexes); err != nil {
			return 0, err
		}
	}
	var outPwd []byte
	if format != FormatOFD {
		outPwd, err = e.resolveDocumentFormatPassword(format, options)
		if err != nil {
			return 0, err
		}
	}
	tx, err := target.Begin(ctx)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			abortErr := tx.Abort()
			if err != nil {
				err = errors.Join(err, abortErr)
			}
		}
	}()
	if format == FormatOFD {
		writeOpts := WriteOptions{
			Compression:    options.Compression,
			OutputPassword: options.OutputPassword,
			AllowDecrypted: options.AllowDecrypted,
		}
		if indexes == nil {
			n, err = e.WriteToWithOptions(ctx, tx, writeOpts)
		} else {
			n, err = e.WritePagesTo(ctx, tx, indexes, writeOpts)
		}
	} else {
		if indexes == nil {
			err = e.EnsureComplete(ctx)
		} else {
			err = e.ensurePendingPagesContext(ctx, indexes)
			if err == nil {
				err = e.ensurePendingNavigationContext(ctx)
			}
		}
		if err == nil {
			n, err = e.writeDocumentFormat(ctx, tx, format, indexes, outPwd, options)
		}
	}
	if err != nil {
		return n, err
	}
	if err = ctx.Err(); err != nil {
		return n, err
	}
	err = tx.Commit()
	committed = true
	return n, err
}

// resolveDocumentFormatPassword 按源加密状态与目标格式解析非OFD导出的有效加密口令并拦截静默明文泄露
// 入参: format 规范化非OFD目标格式, options 导出配置
// 返回: []byte 生效输出口令，无需加密时返回nil, error 加密策略拒绝错误
func (e *Editor) resolveDocumentFormatPassword(format string, options ExportOptions) ([]byte, error) {
	if len(options.OutputPassword) > 0 {
		if !formatSupportsPasswordEncryption(format) {
			return nil, fmt.Errorf("output format %s does not support encryption: %w", format, ErrEncryptionPolicyRequired)
		}
		return options.OutputPassword, nil
	}
	if e.encryption == nil || options.AllowDecrypted {
		return nil, nil
	}
	if !formatSupportsPasswordEncryption(format) {
		return nil, fmt.Errorf("cannot preserve encryption when exporting to %s: %w", format, ErrEncryptionPolicyRequired)
	}
	if e.encryption.options != nil && len(e.encryption.options.Password) > 0 {
		return e.encryption.options.Password, nil
	}
	if e.encryption.lease != nil && len(e.encryption.lease.password) > 0 {
		return e.encryption.lease.password, nil
	}
	return nil, fmt.Errorf("cannot preserve non-password encryption when exporting to %s: %w", format, ErrEncryptionPolicyRequired)
}

// writeDocumentFormat 从内存快照直接渲染并写出PDF、XPS、OpenXPS、Office(DOCX/XLSX/PPTX)或HTML文档
// 入参: ctx 取消上下文, writer 输出流, format 目标文档格式, indexes 可选零基页码列表，nil表示全部页面, outPwd 已解析的输出口令, options 导出配置
// 返回: int64 已写入字节数, error 渲染或写入错误
func (e *Editor) writeDocumentFormat(ctx context.Context, writer io.Writer, format string, indexes []int, outPwd []byte, options ExportOptions) (int64, error) {
	if err := sameOutputFile(e.sourceFile, writer); err != nil {
		return 0, err
	}
	ctx = e.runtime.context(ctx)
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	progress := editorProgress(e.OnWriteProgress).withContext(ctx)
	reader, err := e.readerContext(ctx, progress)
	if err != nil {
		return 0, err
	}
	defer reader.Close()
	var count int64
	counting := convertWriter{ctx: ctx, writer: writer, count: &count}
	bw := acquireConvertBufioWriter(counting)
	defer releaseConvertBufioWriter(bw)
	renderer := e.newRenderer(reader)
	defer renderer.Close()
	renderer.SetCompression(options.Compression)
	if ooxExportOptionsActive(options.OOXExport) {
		renderer.SetOOXExport(options.OOXExport)
	}
	if htmlOptionsActive(options.HTML) {
		renderer.SetHTML(options.HTML)
	}
	renderer.OnExportProgress = func(completed, total int) error {
		return progress("export", completed, total)
	}
	pages, err := renderer.collectExportPagesOrdered(ctx, indexes)
	if err != nil {
		return 0, err
	}
	if len(outPwd) > 0 {
		renderer.SetOutputPassword(outPwd)
		defer renderer.SetOutputPassword(nil)
	}
	switch format {
	case FormatPDF:
		err = renderer.renderPDFPagesContext(ctx, pages, bw, renderer.OnExportProgress)
	case FormatXPS:
		err = renderer.renderXPSPagesContext(ctx, "xps", pages, bw, renderer.OnExportProgress)
	case FormatOXPS:
		err = renderer.renderXPSPagesContext(ctx, "oxps", pages, bw, renderer.OnExportProgress)
	case FormatDOCX:
		err = renderer.renderMultiPageDOCXPagesContext(ctx, pages, bw)
	case FormatXLSX:
		err = renderer.renderMultiPageXLSXPagesContext(ctx, pages, bw)
	case FormatPPTX:
		err = renderer.renderMultiPagePPTXPagesContext(ctx, pages, bw)
	case FormatHTML:
		err = renderer.renderHTMLPagesContext(ctx, pages, bw)
	default:
		return 0, fmt.Errorf("unsupported document format %q", format)
	}
	if err == nil {
		err = bw.Flush()
	}
	return count, err
}

// outputSnapshot 创建只读输出配置，原签名存在时仅调整ZIP封装
// 入参: ctx 取消上下文, options 输出配置
// 返回: *Editor 输出快照, error 配置或资源错误
func (e *Editor) outputSnapshot(ctx context.Context, options WriteOptions) (*Editor, error) {
	ctx = e.runtime.context(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := options.Compression.Validate(); err != nil {
		return nil, err
	}
	snapshot := *e
	snapshot.OnWriteProgress = editorProgress(e.OnWriteProgress).withContext(ctx)
	outPassword := slices.Clone(options.OutputPassword)
	snapshot.output = &outputOptimization{ctx: ctx, options: options.Compression, scan: &packageScanSnapshot{}, outputPassword: outPassword, allowDecrypted: options.AllowDecrypted}
	delivered := false
	defer func() {
		if !delivered {
			snapshot.output.release()
		}
	}()
	if len(outPassword) > 0 {
		snapshot.encryption = &encryptionState{
			info:    EncryptionInfo{Encrypted: true},
			options: &EncryptionOptions{Password: outPassword, Runtime: e.runtime},
		}
	} else if options.AllowDecrypted {
		snapshot.encryption = nil
	}
	if options.Compression.Mode == CompressionUnchanged {
		delivered = true
		return &snapshot, nil
	}
	if e.source != nil {
		protectedDocs, protectedFiles, protected, err := e.source.reader.outputSignatureProtection(ctx)
		if err != nil {
			return nil, err
		}
		snapshot.output.protectionReady = true
		snapshot.output.protected = protected
		snapshot.output.protectedDocs = protectedDocs
		snapshot.output.protectedFiles = protectedFiles
		if protected {
			delivered = true
			return &snapshot, nil
		}
	}
	if options.Compression.Mode == CompressionLossy {
		if e.source == nil {
			if images, sizes, ok := e.planMemoryLossyImages(ctx, options.Compression); ok {
				snapshot.output.images, snapshot.output.sizes = images, sizes
			} else {
				reader, err := e.readerContext(ctx, editorProgress(snapshot.OnWriteProgress))
				if err != nil {
					return nil, err
				}
				defer reader.Close()
				snapshot.output.images, snapshot.output.sizes, err = reader.compressionImagePlanProtected(ctx, options.Compression, snapshot.output.protectedFiles)
				if err != nil {
					return nil, err
				}
			}
		} else {
			reader, err := e.readerContext(ctx, editorProgress(snapshot.OnWriteProgress))
			if err != nil {
				return nil, err
			}
			defer reader.Close()
			snapshot.output.images, snapshot.output.sizes, err = reader.compressionImagePlanProtected(ctx, options.Compression, snapshot.output.protectedFiles)
			if err != nil {
				return nil, err
			}
		}
	}
	skipPattern := false
	if e.source != nil {
		var preErr error
		skipPattern, preErr = snapshot.prescanSourceOutputResources(ctx)
		if preErr != nil {
			return nil, preErr
		}
	}
	if !skipPattern {
		if err := snapshot.compressPatternPaints(); err != nil {
			return nil, err
		}
	}
	delivered = true
	return &snapshot, nil
}

// planMemoryLossyImages 在无源包新建模式下直接统计内存页面模型与资源映射，免建整包快照
// 入参: ctx 取消上下文, options 压缩配置
// 返回: map[string]bool 允许有损压缩的图片路径, map[string]image.Point 最大显示像素需求, bool 是否可直接复用内存规划
func (e *Editor) planMemoryLossyImages(ctx context.Context, options CompressionOptions) (map[string]bool, map[string]image.Point, bool) {
	if e.source != nil || len(e.origins) != 0 {
		return nil, nil, false
	}
	idToPath := make(map[string]string, len(e.resources))
	images := make(map[string]bool, len(e.resources))
	for _, res := range e.resources {
		if res.definition() != "" && len(res.data) > 0 {
			return nil, nil, false
		}
		if res.image != nil && res.image.Type == "Image" && res.name != "" {
			clean := cleanPackagePath(res.name)
			idToPath[editorResourceID(res.image.ID)] = clean
			images[clean] = true
		}
	}
	if len(images) == 0 {
		return nil, nil, true
	}
	dpi := options.ImageDPI()
	var sizes map[string]image.Point
	if dpi > 0 {
		sizes = make(map[string]image.Point, len(images))
	}
	protected := make(map[string]bool)
	recordImage := func(obj ImageObject, parent Matrix) bool {
		if obj.ImageMask != "" {
			if p := idToPath[editorResourceID(obj.ImageMask)]; p != "" {
				protected[p] = true
			}
			if p := idToPath[editorResourceID(obj.ResourceID)]; p != "" {
				protected[p] = true
			}
		}
		if obj.Substitution != "" {
			if p := idToPath[editorResourceID(obj.Substitution)]; p != "" {
				protected[p] = true
			}
		}
		if dpi <= 0 {
			return true
		}
		loc := idToPath[editorResourceID(obj.ResourceID)]
		if loc == "" {
			return true
		}
		box, err := ParseBox(obj.Boundary)
		if err != nil {
			return false
		}
		m := parent.Multiply(TranslationMatrix(box.X, box.Y))
		if obj.CTM != "" {
			m = m.Multiply(NewMatrix(obj.CTM))
		} else {
			m = m.Multiply(Matrix{a: box.W, d: box.H})
		}
		w := math.Hypot(m.a, m.b)
		h := math.Hypot(m.c, m.d)
		pt := compressionImageSize(w, h, dpi)
		if pt.X <= 0 || pt.Y <= 0 {
			return false
		}
		old := sizes[loc]
		sizes[loc] = image.Pt(max(old.X, pt.X), max(old.Y, pt.Y))
		return true
	}
	var walkObj func(obj GraphicObject, m Matrix) bool
	walkColor := func(c *FillColor, m Matrix) bool {
		if c == nil || c.Pattern == nil {
			return true
		}
		return false
	}
	walkObj = func(obj GraphicObject, m Matrix) bool {
		switch obj.Type {
		case "ImageObject", "Image":
			return recordImage(*obj.ImageObject, m)
		case "CompositeObject", "Composite":
			return false
		case "PathObject", "Path":
			return walkColor(obj.PathObject.FillColor, m) && walkColor((*FillColor)(obj.PathObject.StrokeColor), m)
		case "TextObject", "Text":
			return walkColor(obj.TextObject.FillColor, m) && walkColor((*FillColor)(obj.TextObject.StrokeColor), m)
		}
		return true
	}
	for _, page := range e.pages {
		if ctx.Err() != nil {
			return nil, nil, false
		}
		if len(page.Template) > 0 || len(page.pageResources) > 0 {
			return nil, nil, false
		}
		for _, layer := range page.Content.Layer {
			for _, obj := range layer.Objects {
				if !walkObj(obj, IdentityMatrix()) {
					return nil, nil, false
				}
			}
		}
	}
	for p := range protected {
		delete(images, p)
	}
	return images, sizes, true
}

// writeOutputEntry 优化ZIP编码，保留资源名称及条目的未压缩字节
// 入参: archive 归档写入器, header 条目属性, data 原始数据
// 返回: error 优化或写入错误
func (e *Editor) writeOutputEntry(archive *zip.Writer, header zip.FileHeader, data []byte) error {
	header.Extra = outputZIPExtra(header.Extra)
	if e.output != nil && e.output.storeOnly {
		header.Method = zip.Store
		entry, err := archive.CreateHeader(&header)
		if err != nil {
			return err
		}
		return e.writeOutputBytes(entry, data)
	}
	precompressed := isPrecompressedOutputData(header.Name, data)
	if precompressed {
		header.Method = zip.Store
	}
	if e.output == nil || e.output.options.Mode == CompressionUnchanged || len(data) > outputOptimizationBufferLimit {
		entry, err := archive.CreateHeader(&header)
		if err != nil {
			return err
		}
		if e.output != nil {
			return e.writeOutputBytes(entry, data)
		}
		_, err = entry.Write(data)
		return err
	}
	if err := editorProgress(e.OnWriteProgress).report("compress", e.output.completed, 0); err != nil {
		return err
	}
	payload := data
	header.Method = zip.Store
	var compressedBuf *bytes.Buffer
	if !precompressed {
		compressed, buf, err := e.compressOutputBytes(data, len(data))
		if err != nil {
			return err
		}
		if compressed != nil {
			payload = compressed
			compressedBuf = buf
			header.Method = zip.Deflate
		}
	}
	defer releaseOutputBytesBuf(compressedBuf)
	prepareOutputHeader(&header, header.Method, uint64(len(data)), uint64(len(payload)), crc32.ChecksumIEEE(data))
	entry, err := archive.CreateRaw(&header)
	if err != nil {
		return err
	}
	if err = e.writeOutputBytes(entry, payload); err != nil {
		return err
	}
	e.output.completed++
	return editorProgress(e.OnWriteProgress).report("compress", e.output.completed, 0)
}

// writeOutputBytes 分块写出已编码数据，不额外分配复制缓冲
// 入参: writer 输出流, data 已编码字节
// 返回: error 写入或取消错误
func (e *Editor) writeOutputBytes(writer io.Writer, data []byte) error {
	for offset := 0; offset < len(data); {
		if err := e.output.ctx.Err(); err != nil {
			return err
		}
		end := min(offset+64<<10, len(data))
		n, err := writer.Write(data[offset:end])
		if err != nil {
			return err
		}
		if n != end-offset {
			return io.ErrShortWrite
		}
		offset = end
	}
	return e.output.ctx.Err()
}

// compressOutputBytes 复用压缩器并限制候选体积，无收益时返回空值
// 入参: data 未压缩数据, limit 候选体积上限
// 返回: []byte 更小的DEFLATE编码, *bytes.Buffer 池化缓冲, error 取消或编码错误
func (e *Editor) compressOutputBytes(data []byte, limit int) ([]byte, *bytes.Buffer, error) {
	return compressOutputBytesWithDeflater(e.output.ctx, e.output.compressor(io.Discard), data, limit)
}

// compressOutputFile 分块重压缩ZIP条目，超过体积上限且可回退时立即早停
// 入参: file 原始条目, buffer 读取缓冲, limit 候选体积上限
// 返回: []byte 更小的DEFLATE编码, *bytes.Buffer 池化缓冲, error 读取、编码或取消错误
func (e *Editor) compressOutputFile(file *zip.File, buffer []byte, limit int) ([]byte, *bytes.Buffer, error) {
	return compressOutputFileWithDeflater(e.output.ctx, e.output.compressor(io.Discard), file, buffer, limit)
}

// writeOutputFile 重压缩未修改条目，已压缩媒体后缀直通，只采用优于原ZIP编码的结果
// 入参: archive 输出归档, file 原始条目, buffer 流式复制缓冲
// 返回: error 读取、写入或取消错误
func (e *Editor) writeOutputFile(archive *zip.Writer, file *zip.File, buffer []byte) error {
	if e.output != nil && e.output.storeOnly {
		header := file.FileHeader
		header.Extra = outputZIPExtra(header.Extra)
		payload, err := file.OpenRaw()
		if err != nil {
			return err
		}
		entry, err := archive.CreateRaw(&header)
		if err != nil {
			return err
		}
		_, err = io.CopyBuffer(entry, imageInput{ReadCloser: io.NopCloser(payload), ctx: e.output.ctx}, buffer)
		return err
	}
	if err := editorProgress(e.OnWriteProgress).report("compress", e.output.completed, 0); err != nil {
		return err
	}
	header := file.FileHeader
	header.Extra = outputZIPExtra(header.Extra)
	var payload io.Reader
	var compressedBuf *bytes.Buffer
	defer func() {
		releaseOutputBytesBuf(compressedBuf)
	}()
	if file.UncompressedSize64 <= outputOptimizationBufferLimit {
		if isPrecompressedOutputExt(file.Name) || isCompressedTIFFFile(file) {
			if file.UncompressedSize64 < file.CompressedSize64 {
				input, err := file.Open()
				if err != nil {
					return err
				}
				defer input.Close()
				prepareOutputHeader(&header, zip.Store, file.UncompressedSize64, file.UncompressedSize64, file.CRC32)
				payload = input
			}
		} else {
			limit := min(file.CompressedSize64, file.UncompressedSize64)
			compressed, buf, err := e.compressOutputFile(file, buffer, int(limit))
			if err != nil {
				return err
			}
			if compressed != nil {
				compressedBuf = buf
				prepareOutputHeader(&header, zip.Deflate, file.UncompressedSize64, uint64(len(compressed)), file.CRC32)
				payload = bytes.NewReader(compressed)
			} else if file.UncompressedSize64 < file.CompressedSize64 {
				input, err := file.Open()
				if err != nil {
					return err
				}
				defer input.Close()
				prepareOutputHeader(&header, zip.Store, file.UncompressedSize64, file.UncompressedSize64, file.CRC32)
				payload = input
			}
		}
	}
	if payload == nil {
		var err error
		payload, err = file.OpenRaw()
		if err != nil {
			return err
		}
	}
	entry, err := archive.CreateRaw(&header)
	if err != nil {
		return err
	}
	if _, err := io.CopyBuffer(entry, imageInput{ReadCloser: io.NopCloser(payload), ctx: e.output.ctx}, buffer); err != nil {
		return err
	}
	e.output.completed++
	return editorProgress(e.OnWriteProgress).report("compress", e.output.completed, 0)
}

// Write 写入有界候选编码，超过体积上限时返回短缓冲错误
// 入参: data 编码数据
// 返回: int 写入字节数, error 容量错误
func (b *outputCompressionBuffer) Write(data []byte) (int, error) {
	if len(data) > b.limit-b.buffer.Len() {
		b.exceeded = true
		return 0, io.ErrShortBuffer
	}
	return b.buffer.Write(data)
}

// ensureCopyBuf 按需从对象池借用单份32KiB流式复制缓冲，在close时统一归还
// 返回: []byte 32KiB复制缓冲
func (w *zipParallelWriter) ensureCopyBuf() []byte {
	if w.copyBufPtr == nil {
		w.copyBufPtr, w.copyBuf = acquireZipCopyBuf()
	}
	return w.copyBuf
}

// ensureDeflater 在单线程同步直压模式下按需从强热池借用单个gfxgo.FlateWriter，在close时归还
// 返回: *gfxgo.FlateWriter 复用的压缩器
func (w *zipParallelWriter) ensureDeflater() *gfxgo.FlateWriter {
	if w.deflater != nil {
		return w.deflater
	}
	if w.optimize {
		w.deflater = acquireOutputDeflater(io.Discard)
	} else {
		w.deflater = acquireDefaultDeflater(io.Discard)
	}
	return w.deflater
}

// workerLoop 复用池化压缩器与32KiB读取缓冲并行处理预压缩任务
func (w *zipParallelWriter) workerLoop() {
	var deflater *gfxgo.FlateWriter
	if w.optimize {
		deflater = acquireOutputDeflater(io.Discard)
		defer releaseOutputDeflater(deflater)
	} else {
		deflater = acquireDefaultDeflater(io.Discard)
		defer releaseDefaultDeflater(deflater)
	}
	bufPtr, buffer := acquireZipCopyBuf()
	defer releaseZipCopyBuf(bufPtr)
	for entry := range w.jobs {
		if err := w.ctx.Err(); err != nil {
			entry.err = err
			close(entry.done)
			continue
		}
		w.prepareEntry(entry, deflater, buffer)
		close(entry.done)
	}
}

// prepareEntry 执行单个内存或原ZIP条目的预压缩与校验和计算
// 入参: entry 任务条目, deflater 复用压缩器, buffer 读取缓冲
func (w *zipParallelWriter) prepareEntry(entry *zipPreparedEntry, deflater *gfxgo.FlateWriter, buffer []byte) {
	if entry.file != nil {
		file := entry.file
		if isCompressedTIFFFile(file) {
			if file.UncompressedSize64 < file.CompressedSize64 {
				entry.kind = zipPreparedStoreFile
			} else {
				entry.kind = zipPreparedRawFile
			}
			return
		}
		limit := min(file.CompressedSize64, file.UncompressedSize64)
		compressed, buf, err := compressOutputFileWithDeflater(w.ctx, deflater, file, buffer, int(limit))
		if err != nil {
			entry.err = err
			return
		}
		if compressed != nil {
			prepareOutputHeader(&entry.header, zip.Deflate, file.UncompressedSize64, uint64(len(compressed)), file.CRC32)
			entry.kind = zipPreparedBytes
			entry.payload = compressed
			entry.payloadBuf = buf
			entry.file = nil
		} else if file.UncompressedSize64 < file.CompressedSize64 {
			entry.kind = zipPreparedStoreFile
		} else {
			entry.kind = zipPreparedRawFile
		}
		return
	}
	data := entry.data
	if !w.optimize {
		method := entry.header.Method
		if isPrecompressedOutputData(entry.header.Name, data) {
			method = zip.Store
		}
		payload := data
		var payloadBuf *bytes.Buffer
		if method == zip.Deflate {
			compressed, buf, err := compressDefaultBytesWithDeflater(w.ctx, deflater, data)
			if err != nil {
				entry.err = err
				return
			}
			payload = compressed
			payloadBuf = buf
		}
		prepareOutputHeader(&entry.header, method, uint64(len(data)), uint64(len(payload)), crc32.ChecksumIEEE(data))
		entry.kind = zipPreparedBytes
		entry.payload = payload
		entry.payloadBuf = payloadBuf
		entry.data = nil
		if entry.dataBuf != nil && payloadBuf != nil {
			releaseOutputBytesBuf(entry.dataBuf)
			entry.dataBuf = nil
		}
		return
	}
	payload := data
	var payloadBuf *bytes.Buffer
	method := uint16(zip.Store)
	if !isPrecompressedOutputData(entry.header.Name, data) {
		compressed, buf, err := compressOutputBytesWithDeflater(w.ctx, deflater, data, len(data))
		if err != nil {
			entry.err = err
			return
		}
		if compressed != nil {
			payload = compressed
			payloadBuf = buf
			method = zip.Deflate
		}
	}
	prepareOutputHeader(&entry.header, method, uint64(len(data)), uint64(len(payload)), crc32.ChecksumIEEE(data))
	entry.kind = zipPreparedBytes
	entry.payload = payload
	entry.payloadBuf = payloadBuf
	entry.data = nil
	if entry.dataBuf != nil && payloadBuf != nil {
		releaseOutputBytesBuf(entry.dataBuf)
		entry.dataBuf = nil
	}
}

// pushRing 将待写出条目写入环形缓冲尾部
// 入参: entry 待写出条目
func (w *zipParallelWriter) pushRing(entry *zipPreparedEntry) {
	tail := (w.head + w.count) % len(w.ring)
	w.ring[tail] = entry
	w.count++
}

// drainReady 非阻塞写出环形队列头部所有已就绪条目并释放内存
// 返回: error 写出或取消错误
func (w *zipParallelWriter) drainReady() error {
	for w.count > 0 {
		head := w.ring[w.head]
		if head.done != nil {
			select {
			case <-head.done:
			default:
				return nil
			}
		}
		if err := w.writeHead(); err != nil {
			return err
		}
	}
	return nil
}

// waitCapacity 按滑动窗口与在途字节预算等待队首写出，避免无界排队与内存膨胀
// 入参: estBytes 新任务估算字节数
// 返回: error 写出或取消错误
func (w *zipParallelWriter) waitCapacity(estBytes int64) error {
	if err := w.drainReady(); err != nil {
		return err
	}
	for w.count >= w.window || w.count > 0 && w.inFlight+estBytes > w.maxBytes {
		if err := w.writeHead(); err != nil {
			return err
		}
		if err := w.drainReady(); err != nil {
			return err
		}
	}
	return w.ctx.Err()
}

// writeHead 等待环形队首条目完成并按原序写入归档
// 返回: error 写出或取消错误
func (w *zipParallelWriter) writeHead() error {
	entry := w.ring[w.head]
	w.ring[w.head] = nil
	w.head = (w.head + 1) % len(w.ring)
	w.count--
	if entry.done != nil {
		<-entry.done
	}
	w.inFlight -= entry.estBytes
	return w.writePreparedEntry(entry)
}

// writePreparedEntry 将已预处理的条目写入目标ZIP归档并触发一致的进度与取消检查
// 入参: entry 已就绪条目
// 返回: error 写出或取消错误
func (w *zipParallelWriter) writePreparedEntry(entry *zipPreparedEntry) error {
	defer entry.release()
	if entry.err != nil {
		return entry.err
	}
	runCtx := w.ctx
	if w.editor.output != nil && w.editor.output.ctx != nil {
		runCtx = w.editor.output.ctx
	}
	if err := runCtx.Err(); err != nil {
		return err
	}
	switch entry.kind {
	case zipPreparedDir:
		_, err := w.archive.CreateHeader(&entry.header)
		return err
	case zipPreparedStaged:
		return w.editor.writeStagedPage(w.archive, entry.header, entry.staged)
	case zipPreparedLargeEntry:
		out, err := w.archive.CreateHeader(&entry.header)
		if err != nil {
			return err
		}
		if w.editor.output != nil {
			err = w.editor.writeOutputBytes(out, entry.data)
		} else {
			_, err = out.Write(entry.data)
		}
		entry.data = nil
		return err
	case zipPreparedBytes:
		if w.optimize {
			if err := editorProgress(w.editor.OnWriteProgress).report("compress", w.editor.output.completed, 0); err != nil {
				return err
			}
		}
		out, err := w.archive.CreateRaw(&entry.header)
		if err != nil {
			return err
		}
		if w.editor.output != nil {
			err = w.editor.writeOutputBytes(out, entry.payload)
		} else {
			_, err = out.Write(entry.payload)
		}
		entry.payload = nil
		if err != nil {
			return err
		}
		if w.optimize {
			w.editor.output.completed++
			return editorProgress(w.editor.OnWriteProgress).report("compress", w.editor.output.completed, 0)
		}
		return nil
	case zipPreparedRawFile:
		if w.optimize {
			if err := editorProgress(w.editor.OnWriteProgress).report("compress", w.editor.output.completed, 0); err != nil {
				return err
			}
		}
		payload, err := entry.file.OpenRaw()
		if err != nil {
			return err
		}
		out, err := w.archive.CreateRaw(&entry.header)
		if err != nil {
			return err
		}
		if _, err := io.CopyBuffer(out, imageInput{ReadCloser: io.NopCloser(payload), ctx: runCtx}, w.ensureCopyBuf()); err != nil {
			return err
		}
		if w.optimize {
			w.editor.output.completed++
			return editorProgress(w.editor.OnWriteProgress).report("compress", w.editor.output.completed, 0)
		}
		return nil
	case zipPreparedStoreFile:
		if w.optimize {
			if err := editorProgress(w.editor.OnWriteProgress).report("compress", w.editor.output.completed, 0); err != nil {
				return err
			}
		}
		input, err := entry.file.Open()
		if err != nil {
			return err
		}
		defer input.Close()
		prepareOutputHeader(&entry.header, zip.Store, entry.file.UncompressedSize64, entry.file.UncompressedSize64, entry.file.CRC32)
		out, err := w.archive.CreateRaw(&entry.header)
		if err != nil {
			return err
		}
		if _, err := io.CopyBuffer(out, imageInput{ReadCloser: io.NopCloser(input), ctx: runCtx}, w.ensureCopyBuf()); err != nil {
			return err
		}
		if w.optimize {
			w.editor.output.completed++
			return editorProgress(w.editor.OnWriteProgress).report("compress", w.editor.output.completed, 0)
		}
		return nil
	}
	return nil
}

// submitDir 按序提交目录条目，同步模式直写、并行模式不阻塞后台预压缩
// 入参: header 目录条目属性
// 返回: error 写出或取消错误
func (w *zipParallelWriter) submitDir(header zip.FileHeader) error {
	header.Extra = outputZIPExtra(header.Extra)
	if w.syncDirect {
		entry := zipPreparedEntry{kind: zipPreparedDir, header: header}
		return w.writePreparedEntry(&entry)
	}
	if err := w.waitCapacity(0); err != nil {
		return err
	}
	w.pushRing(&zipPreparedEntry{kind: zipPreparedDir, header: header})
	return nil
}

// submitStaged 按序提交已预压缩的自产页面或落盘大图条目
// 入参: header 条目属性, staged 暂存句柄
// 返回: error 写出或取消错误
func (w *zipParallelWriter) submitStaged(header zip.FileHeader, staged *editorStagedPage) error {
	if w.syncDirect {
		entry := zipPreparedEntry{kind: zipPreparedStaged, header: header, staged: staged}
		return w.writePreparedEntry(&entry)
	}
	if err := w.waitCapacity(0); err != nil {
		return err
	}
	w.pushRing(&zipPreparedEntry{kind: zipPreparedStaged, header: header, staged: staged})
	return nil
}

// submitEntryBuf 接管池化输入缓冲并按序提交压缩写出，压缩或写出完成后自动归还对象池以消除bytes.Clone
// 入参: header 条目属性, buf 池化输入缓冲
// 返回: error 写出或取消错误
func (w *zipParallelWriter) submitEntryBuf(header zip.FileHeader, buf *bytes.Buffer) error {
	if buf == nil {
		return w.submitEntry(header, nil)
	}
	data := buf.Bytes()
	header.Extra = outputZIPExtra(header.Extra)
	precompressed := isPrecompressedOutputData(header.Name, data)
	if precompressed {
		header.Method = zip.Store
	}
	if len(data) > outputOptimizationBufferLimit {
		if w.syncDirect {
			entry := zipPreparedEntry{kind: zipPreparedLargeEntry, header: header, data: data, dataBuf: buf}
			return w.writePreparedEntry(&entry)
		}
		if err := w.waitCapacity(0); err != nil {
			releaseOutputBytesBuf(buf)
			return err
		}
		w.pushRing(&zipPreparedEntry{kind: zipPreparedLargeEntry, header: header, data: data, dataBuf: buf})
		return nil
	}
	if w.syncDirect {
		entry := zipPreparedEntry{kind: zipPreparedBytes, header: header, data: data, dataBuf: buf}
		if (!w.optimize && header.Method == zip.Store) || (w.optimize && precompressed) {
			prepareOutputHeader(&entry.header, zip.Store, uint64(len(data)), uint64(len(data)), crc32.ChecksumIEEE(data))
			entry.payload = data
			entry.data = nil
		} else {
			w.prepareEntry(&entry, w.ensureDeflater(), nil)
		}
		return w.writePreparedEntry(&entry)
	}
	est := int64(len(data)) + 4096
	if err := w.waitCapacity(est); err != nil {
		releaseOutputBytesBuf(buf)
		return err
	}
	entry := &zipPreparedEntry{
		kind:     zipPreparedBytes,
		header:   header,
		data:     data,
		dataBuf:  buf,
		estBytes: est,
		done:     make(chan struct{}),
	}
	w.pushRing(entry)
	w.inFlight += est
	w.jobs <- entry
	return nil
}

// submitEntry 按序提交内存条目，同步模式单线程复用池化压缩器直写，并行模式交由worker预压缩
// 入参: header 条目属性, data 原始数据
// 返回: error 写出或取消错误
func (w *zipParallelWriter) submitEntry(header zip.FileHeader, data []byte) error {
	header.Extra = outputZIPExtra(header.Extra)
	precompressed := isPrecompressedOutputData(header.Name, data)
	if precompressed {
		header.Method = zip.Store
	}
	if len(data) > outputOptimizationBufferLimit {
		if w.syncDirect {
			entry := zipPreparedEntry{kind: zipPreparedLargeEntry, header: header, data: data}
			return w.writePreparedEntry(&entry)
		}
		if err := w.waitCapacity(0); err != nil {
			return err
		}
		w.pushRing(&zipPreparedEntry{kind: zipPreparedLargeEntry, header: header, data: data})
		return nil
	}
	if w.syncDirect {
		entry := zipPreparedEntry{kind: zipPreparedBytes, header: header, data: data}
		if (!w.optimize && header.Method == zip.Store) || (w.optimize && precompressed) {
			prepareOutputHeader(&entry.header, zip.Store, uint64(len(data)), uint64(len(data)), crc32.ChecksumIEEE(data))
			entry.payload = data
			entry.data = nil
		} else {
			w.prepareEntry(&entry, w.ensureDeflater(), nil)
		}
		return w.writePreparedEntry(&entry)
	}
	est := int64(len(data)) + 4096
	if err := w.waitCapacity(est); err != nil {
		return err
	}
	entry := &zipPreparedEntry{
		kind:     zipPreparedBytes,
		header:   header,
		data:     data,
		estBytes: est,
		done:     make(chan struct{}),
	}
	w.pushRing(entry)
	w.inFlight += est
	w.jobs <- entry
	return nil
}

// submitFile 按序提交未修改的原ZIP条目，非优化模式、已压缩后缀与已压缩TIFF零解压直通，其余按模式同步或并行预压缩
// 入参: file 原始ZIP条目
// 返回: error 写出或取消错误
func (w *zipParallelWriter) submitFile(file *zip.File) error {
	header := file.FileHeader
	header.Extra = outputZIPExtra(header.Extra)
	if !w.optimize || file.UncompressedSize64 > outputOptimizationBufferLimit {
		if w.syncDirect {
			entry := zipPreparedEntry{kind: zipPreparedRawFile, header: header, file: file}
			return w.writePreparedEntry(&entry)
		}
		if err := w.waitCapacity(0); err != nil {
			return err
		}
		w.pushRing(&zipPreparedEntry{kind: zipPreparedRawFile, header: header, file: file})
		return nil
	}
	if isPrecompressedOutputExt(file.Name) {
		kind := zipPreparedRawFile
		if file.UncompressedSize64 < file.CompressedSize64 {
			kind = zipPreparedStoreFile
		}
		if w.syncDirect {
			entry := zipPreparedEntry{kind: kind, header: header, file: file}
			return w.writePreparedEntry(&entry)
		}
		if err := w.waitCapacity(0); err != nil {
			return err
		}
		w.pushRing(&zipPreparedEntry{kind: kind, header: header, file: file})
		return nil
	}
	if w.syncDirect {
		entry := zipPreparedEntry{kind: zipPreparedRawFile, header: header, file: file}
		w.prepareEntry(&entry, w.ensureDeflater(), w.ensureCopyBuf())
		return w.writePreparedEntry(&entry)
	}
	est := int64(min(file.UncompressedSize64, file.CompressedSize64)) + 4096
	if err := w.waitCapacity(est); err != nil {
		return err
	}
	entry := &zipPreparedEntry{
		kind:     zipPreparedRawFile,
		header:   header,
		file:     file,
		estBytes: est,
		done:     make(chan struct{}),
	}
	w.pushRing(entry)
	w.inFlight += est
	w.jobs <- entry
	return nil
}

// flush 排空并按序写出环形队列中全部剩余条目
// 返回: error 写出或取消错误
func (w *zipParallelWriter) flush() error {
	if !w.syncDirect {
		for w.count > 0 {
			if err := w.writeHead(); err != nil {
				return err
			}
		}
	}
	if w.editor.output != nil && w.editor.output.ctx != nil {
		return w.editor.output.ctx.Err()
	}
	return w.ctx.Err()
}

// close 取消并等待全部后台预压缩工作Goroutine退出并归还池化压缩器与缓冲，可重复调用
func (w *zipParallelWriter) close() {
	if w == nil || w.closed {
		return
	}
	w.closed = true
	if !w.syncDirect {
		w.cancel()
		close(w.jobs)
		w.group.Wait()
		for w.count > 0 {
			entry := w.ring[w.head]
			w.ring[w.head] = nil
			w.head = (w.head + 1) % len(w.ring)
			w.count--
			entry.release()
		}
	}
	if w.deflater != nil {
		gfxgo.ReleaseFlateWriter(w.deflater)
		w.deflater = nil
	}
	if w.copyBufPtr != nil {
		releaseZipCopyBuf(w.copyBufPtr)
		w.copyBufPtr = nil
		w.copyBuf = nil
	}
}

// release 归还条目的池化预压缩输出缓冲并清空切片引用，支持幂等调用
func (e *zipPreparedEntry) release() {
	if e == nil {
		return
	}
	e.payload = nil
	e.data = nil
	if e.dataBuf != nil {
		releaseOutputBytesBuf(e.dataBuf)
		e.dataBuf = nil
	}
	if e.payloadBuf != nil {
		releaseOutputBytesBuf(e.payloadBuf)
		e.payloadBuf = nil
	}
}

// compressionImageSafety 按当前入口保护蒙版及其原图和替换图像，不完整的文档结构不参与降采样
// 入参: ctx 取消上下文, images 图片资源
// 返回: map[string]bool 只能无损处理的资源路径, bool 是否可分析尺寸, error 读取或取消错误
func (r *Reader) compressionImageSafety(ctx context.Context, images []ImageInfo) (map[string]bool, bool, error) {
	paths, safe, _, err := r.compressionImageSafetyWithPages(ctx, images)
	return paths, safe, err
}

// compressionImageSafetyWithPages 在安全检查同时记录含图/底纹/复合对象的结构文件集合以跳过纯文本页分析
// 入参: ctx 取消上下文, images 图片资源
// 返回: map[string]bool 只能无损处理的资源路径, bool 是否可分析尺寸, map[string]bool 含图/底纹/复合对象文件集合, error 读取或取消错误
func (r *Reader) compressionImageSafetyWithPages(ctx context.Context, images []ImageInfo) (map[string]bool, bool, map[string]bool, error) {
	names := make(map[string]bool)
	safe := true
	structured := len(r.ofd.DocBody) != 0
	if structured {
		entry, err := r.DocumentRootContext(ctx)
		if err != nil {
			return nil, false, nil, err
		}
		dependencies, structures, err := r.versionDependencies(ctx, entry, nil, nil)
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, nil, ctx.Err()
			}
			safe = false
		}
		for name := range dependencies {
			if !r.hasPackageFile(name) {
				safe = false
				break
			}
		}
		names = structures
	} else {
		r.forEachArchivePath(func(name string) bool {
			names[name] = true
			return true
		})
		for name := range r.files {
			names[name] = true
		}
	}
	masks := make(map[string]bool)
	fileFlags := make(map[string]uint8, len(names))
	docHasPattern := false
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if !safe {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, false, nil, err
		}
		if strings.HasSuffix(name, "/") {
			continue
		}
		data, release, readErr := r.readFileViewPooledContext(ctx, name)
		if readErr != nil {
			return nil, false, nil, readErr
		}
		fastMasks, fastSafe, fastFlags, handled, fastErr := scanCompressionImageSafetyDetail(ctx, data, name, structured)
		release()
		if fastErr != nil {
			return nil, false, nil, fastErr
		}
		if handled {
			if !fastSafe {
				safe = false
				break
			}
			for _, id := range fastMasks {
				masks[id] = true
			}
			if fastFlags != 0 {
				fileFlags[cleanPackagePath(name)] = fastFlags
				if fastFlags&safetyFlagHasPattern != 0 {
					docHasPattern = true
				}
			}
			continue
		}
		input, err := r.openFile(name)
		if err != nil {
			return nil, false, nil, err
		}
		buffer := bufio.NewReader(imageInput{ReadCloser: input, ctx: ctx})
		found, err := editorXMLPrefix(buffer)
		if err != nil || !found && (structured || strings.EqualFold(path.Ext(name), ".xml")) {
			safe = false
		}
		var slowFlags uint8
		if safe && found {
			decoder := xml.NewDecoder(buffer)
			var stack []xml.Name
			seen := false
			for {
				token, err := decoder.Token()
				if err == io.EOF {
					safe = seen && len(stack) == 0
					break
				}
				if err != nil {
					safe = false
					break
				}
				switch element := token.(type) {
				case xml.StartElement:
					if len(stack) == 0 && seen {
						safe = false
						break
					}
					seen = true
					if len(stack) != 0 && classifyOFDNamespace(element.Name.Space) == ofdXMLUnknown && element.Name.Space != stack[len(stack)-1].Space {
						safe = false
						break
					}
					if len(stack) != 0 && stack[len(stack)-1].Local == "Extension" && element.Name.Local == "Data" {
						if err := decoder.Skip(); err != nil {
							safe = false
						}
						break
					}
					switch element.Name.Local {
					case "ImageObject", "CompositeObject":
						slowFlags |= safetyFlagHasImageLike
					case "Pattern":
						slowFlags |= safetyFlagHasImageLike | safetyFlagHasPattern
					}
					stack = append(stack, element.Name)
					resource, substitution, masked := "", "", false
					for _, attr := range element.Attr {
						if attr.Name.Space != "" {
							continue
						}
						if attr.Name.Local == "ResourceID" {
							resource = editorResourceID(attr.Value)
						}
						if attr.Name.Local == "Substitution" {
							substitution = editorResourceID(attr.Value)
						}
						if attr.Name.Local == "ImageMask" {
							masks[editorResourceID(attr.Value)] = true
							masked = true
							slowFlags |= safetyFlagHasImageLike
						}
						if attr.Name.Local == "DrawParam" {
							slowFlags |= safetyFlagHasDrawParam
						}
					}
					if masked {
						masks[resource] = true
						if substitution != "" {
							masks[substitution] = true
						}
					}
				case xml.EndElement:
					stack = stack[:len(stack)-1]
				case xml.CharData:
					if len(stack) == 0 && len(bytes.Trim(element, " \t\r\n")) != 0 {
						safe = false
					}
				case xml.Directive:
					safe = false
				}
				if !safe {
					break
				}
			}
		}
		input.Close()
		if !safe {
			break
		}
		if slowFlags != 0 {
			fileFlags[cleanPackagePath(name)] = slowFlags
			if slowFlags&safetyFlagHasPattern != 0 {
				docHasPattern = true
			}
		}
	}
	paths := make(map[string]bool)
	for _, img := range images {
		if !safe || masks[editorResourceID(img.ID)] {
			paths[cleanPackagePath(img.Location)] = true
		}
	}
	var activeFiles map[string]bool
	if safe && structured {
		activeFiles = make(map[string]bool, len(fileFlags))
		for file, flags := range fileFlags {
			if flags&safetyFlagHasImageLike != 0 || docHasPattern && flags&safetyFlagHasDrawParam != 0 {
				activeFiles[file] = true
			}
		}
	}
	return paths, safe, activeFiles, ctx.Err()
}

// signatureReferenceFiles 收集包内活动签名列表及版本独立签名列表中全部签名文件、签名值、印章及Reference保护集路径
// excludeDoc大于等于0时跳过该索引对应的文档
// 入参: ctx 取消上下文, excludeDoc 排除文档索引
// 返回: map[string]bool 受保护文件路径, error 读取或取消错误
func (r *Reader) signatureReferenceFiles(ctx context.Context, excludeDoc int) (map[string]bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil || r.ofd == nil {
		return nil, nil
	}
	type parsedSig struct {
		path      string
		owned     []string
		refs      []string
		signedVal string
		sealLoc   string
	}
	protected := make(map[string]bool)
	strictLists := make(map[string]bool)
	nonSigLists := make(map[string]bool)
	parsedLists := make(map[string][]Signature)
	parsedSigs := make(map[string]*parsedSig)
	addedSigs := make(map[string]bool)
	loadSig := func(sigListPath string, item Signature) (*parsedSig, error) {
		sigPath := cleanPackagePath(resolveResourcePath(sigListPath, "", item.BaseLoc))
		if !validPackagePath(sigPath) {
			return nil, fmt.Errorf("invalid signature path: %s", item.BaseLoc)
		}
		if cached, ok := parsedSigs[sigPath]; ok {
			return cached, nil
		}
		sigData, err := r.readFileViewContext(ctx, sigPath)
		if err != nil {
			return nil, err
		}
		sigFile, err := parseSignatureFile(sigData)
		if err != nil {
			return nil, err
		}
		entry := &parsedSig{path: sigPath, owned: []string{sigPath}}
		if strings.TrimSpace(sigFile.SignedValue) != "" {
			if target := cleanPackagePath(resolveResourcePath(sigPath, "", sigFile.SignedValue)); validPackagePath(target) {
				entry.signedVal = target
				entry.owned = append(entry.owned, target)
			}
		}
		if strings.TrimSpace(sigFile.SignedInfo.Seal.BaseLoc) != "" {
			if target := cleanPackagePath(resolveResourcePath(sigPath, "", sigFile.SignedInfo.Seal.BaseLoc)); validPackagePath(target) {
				entry.sealLoc = target
				entry.owned = append(entry.owned, target)
			}
		}
		for _, ref := range sigFile.SignedInfo.References.Reference {
			if strings.TrimSpace(ref.FileRef) == "" {
				continue
			}
			if target := cleanPackagePath(resolveResourcePath(sigPath, "", ref.FileRef)); validPackagePath(target) {
				entry.refs = append(entry.refs, target)
			}
		}
		parsedSigs[sigPath] = entry
		return entry, nil
	}
	markProtected := func(name string) {
		protected[name] = true
		if resolved := r.resolvePackagePath(name); validPackagePath(resolved) {
			protected[resolved] = true
		}
	}
	addSig := func(sig *parsedSig) {
		if addedSigs[sig.path] {
			return
		}
		addedSigs[sig.path] = true
		for _, name := range sig.owned {
			markProtected(name)
		}
		for _, name := range sig.refs {
			markProtected(name)
		}
	}
	loadList := func(rawPath string, strict bool) (string, []Signature, bool, error) {
		sigListPath := cleanPackagePath(rawPath)
		if !validPackagePath(sigListPath) {
			if strict {
				return "", nil, false, fmt.Errorf("invalid signatures path: %s", rawPath)
			}
			return "", nil, false, nil
		}
		if strictLists[sigListPath] {
			return sigListPath, nil, false, nil
		}
		if !strict && nonSigLists[sigListPath] {
			return "", nil, false, nil
		}
		if cached, ok := parsedLists[sigListPath]; ok {
			if strict {
				strictLists[sigListPath] = true
			}
			return sigListPath, cached, true, nil
		}
		sigListData, err := r.readFileViewContext(ctx, sigListPath)
		if err != nil {
			if strict || ctx.Err() != nil {
				return "", nil, false, err
			}
			nonSigLists[sigListPath] = true
			return "", nil, false, nil
		}
		if !strict {
			rootName, ok, probeErr := r.probeRootElementContext(ctx, sigListPath)
			if probeErr != nil {
				return "", nil, false, probeErr
			}
			if !ok || rootName.Local != "Signatures" || classifyOFDNamespace(rootName.Space) == ofdXMLUnknown {
				nonSigLists[sigListPath] = true
				return "", nil, false, nil
			}
		}
		var sigs Signatures
		if strict {
			if err := xml.Unmarshal(sigListData, &sigs); err != nil {
				return "", nil, false, err
			}
			strictLists[sigListPath] = true
		} else {
			var probe struct {
				XMLName xml.Name `xml:"Signatures"`
				Signatures
			}
			if xml.Unmarshal(sigListData, &probe) != nil || probe.XMLName.Local != "Signatures" || classifyOFDNamespace(probe.XMLName.Space) == ofdXMLUnknown {
				nonSigLists[sigListPath] = true
				return "", nil, false, nil
			}
			sigs = probe.Signatures
		}
		parsedLists[sigListPath] = sigs.List
		return sigListPath, sigs.List, true, nil
	}
	sigMatchesVersion := func(sigListPath string, sig *parsedSig, verFiles map[string]bool) bool {
		if verFiles[sig.path] {
			return true
		}
		for _, ref := range sig.refs {
			if ref == "OFD.xml" || ref == sigListPath || ref == sig.path || ref == sig.signedVal || ref == sig.sealLoc {
				continue
			}
			if verFiles[ref] {
				return true
			}
		}
		return false
	}
	for docIndex, body := range r.ofd.DocBody {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if docIndex == excludeDoc {
			continue
		}
		if strings.TrimSpace(body.Signatures) != "" {
			rawSigPath := resolveResourcePath("OFD.xml", "", body.Signatures)
			if !validPackagePath(cleanPackagePath(rawSigPath)) {
				return nil, fmt.Errorf("invalid signatures path: %s", body.Signatures)
			}
			sigListPath, items, ok, err := loadList(rawSigPath, true)
			if err != nil {
				return nil, err
			}
			if ok {
				protected[sigListPath] = true
				for _, item := range items {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					sig, err := loadSig(sigListPath, item)
					if err != nil {
						return nil, err
					}
					addSig(sig)
				}
			}
		}
		if !body.versioned {
			continue
		}
		versions, err := r.documentVersionsForIndex(ctx, docIndex)
		if err != nil {
			return nil, err
		}
		for _, ver := range versions {
			verFiles := make(map[string]bool, len(ver.Files)+2)
			if loc := cleanPackagePath(ver.Location); validPackagePath(loc) {
				verFiles[loc] = true
			}
			if dr := cleanPackagePath(ver.DocRoot); validPackagePath(dr) {
				verFiles[dr] = true
			}
			for _, file := range ver.Files {
				if loc := cleanPackagePath(file.Location); validPackagePath(loc) && loc != "OFD.xml" {
					verFiles[loc] = true
				}
			}
			for _, file := range ver.Files {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				loc := cleanPackagePath(file.Location)
				if !validPackagePath(loc) || loc == "OFD.xml" || !strings.EqualFold(path.Ext(loc), ".xml") {
					continue
				}
				sigListPath, items, ok, err := loadList(loc, false)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
				matchedAny := false
				for _, item := range items {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					sigPath := cleanPackagePath(resolveResourcePath(sigListPath, "", item.BaseLoc))
					sig, err := loadSig(sigListPath, item)
					if err != nil {
						if ctx.Err() != nil || validPackagePath(sigPath) && verFiles[sigPath] {
							return nil, err
						}
						continue
					}
					if !sigMatchesVersion(sigListPath, sig, verFiles) {
						continue
					}
					matchedAny = true
					addSig(sig)
				}
				if matchedAny {
					protected[sigListPath] = true
				}
			}
		}
	}
	return protected, ctx.Err()
}

// documentVersionsForIndex 读取指定文档索引的全部具名版本清单
// 入参: ctx 取消上下文, docIndex 文档索引
// 返回: []DocumentVersionInfo 版本信息列表, error 读取、解析或取消错误
func (r *Reader) documentVersionsForIndex(ctx context.Context, docIndex int) ([]DocumentVersionInfo, error) {
	if docIndex == r.documentIndex {
		return r.DocumentVersionsContext(ctx)
	}
	view := r.deriveView(nil, docIndex, nil)
	defer view.releaseZipScratch()
	view.fileIndex, view.fileNames, view.ofd = r.fileIndex, r.fileNames, r.ofd
	view.archiveLower = r.archiveLower
	return view.DocumentVersionsContext(ctx)
}

// versionHasIndependentSignatureList 流式检查具名版本清单中是否存在有效的独立签名列表文件
// 入参: ctx 取消上下文, versions 文档具名版本列表
// 返回: bool 是否存在独立签名列表, error 取消错误
func (r *Reader) versionHasIndependentSignatureList(ctx context.Context, versions []DocumentVersionInfo) (bool, error) {
	seen := make(map[string]bool)
	for _, ver := range versions {
		for _, file := range ver.Files {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			loc := cleanPackagePath(file.Location)
			if !validPackagePath(loc) || loc == "OFD.xml" || seen[loc] || !strings.EqualFold(path.Ext(loc), ".xml") {
				continue
			}
			seen[loc] = true
			rootName, ok, probeErr := r.probeRootElementContext(ctx, loc)
			if probeErr != nil {
				return false, probeErr
			}
			if ok && rootName.Local == "Signatures" && classifyOFDNamespace(rootName.Space) != ofdXMLUnknown {
				return true, nil
			}
		}
	}
	return false, ctx.Err()
}

// hasOutputSignatures 检查全部文档的活动签名入口与具名版本独立签名列表，不受当前文档或版本选择影响
// 入参: ctx 取消上下文
// 返回: bool 是否存在签名入口, error 取消错误
func (r *Reader) hasOutputSignatures(ctx context.Context) (bool, error) {
	if r == nil || r.ofd == nil {
		return false, ctx.Err()
	}
	for index, body := range r.ofd.DocBody {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if body.Signatures != "" {
			return true, nil
		}
		if !body.versioned {
			continue
		}
		versions, err := r.documentVersionsForIndex(ctx, index)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return true, nil
		}
		found, err := r.versionHasIndependentSignatureList(ctx, versions)
		if err != nil {
			return false, err
		}
		if found {
			return true, nil
		}
	}
	return false, ctx.Err()
}

// outputSignatureProtection 细化多文档包的签名保护范围，未签名子文档允许正常压缩
// 入参: ctx 取消上下文
// 返回: map[int]bool 受签名文档索引, map[string]bool 受保护文件路径, bool 是否整包受保护, error 取消错误
func (r *Reader) outputSignatureProtection(ctx context.Context) (map[int]bool, map[string]bool, bool, error) {
	if r == nil || r.ofd == nil {
		return nil, nil, false, ctx.Err()
	}
	var protectedDocs map[int]bool
	var docVersions map[int][]DocumentVersionInfo
	for index, body := range r.ofd.DocBody {
		if err := ctx.Err(); err != nil {
			return nil, nil, false, err
		}
		if body.Signatures != "" {
			if protectedDocs == nil {
				protectedDocs = make(map[int]bool)
			}
			protectedDocs[index] = true
			continue
		}
		if !body.versioned {
			continue
		}
		versions, err := r.documentVersionsForIndex(ctx, index)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, false, ctx.Err()
			}
			if protectedDocs == nil {
				protectedDocs = make(map[int]bool)
			}
			protectedDocs[index] = true
			return protectedDocs, nil, true, nil
		}
		found, err := r.versionHasIndependentSignatureList(ctx, versions)
		if err != nil {
			return nil, nil, false, err
		}
		if found {
			if protectedDocs == nil {
				protectedDocs = make(map[int]bool)
			}
			protectedDocs[index] = true
			if docVersions == nil {
				docVersions = make(map[int][]DocumentVersionInfo)
			}
			docVersions[index] = versions
		}
	}
	if len(protectedDocs) == 0 {
		return nil, nil, false, ctx.Err()
	}
	if len(protectedDocs) == len(r.ofd.DocBody) {
		return protectedDocs, nil, true, ctx.Err()
	}
	protectedFiles := make(map[string]bool)
	signedRefs := make(map[string]bool)
	markProtected := func(p string, signed bool) {
		clean := cleanPackagePath(p)
		if !validPackagePath(clean) {
			return
		}
		protectedFiles[clean] = true
		if signed {
			signedRefs[clean] = true
		}
		if actual := r.resolvePackagePath(clean); validPackagePath(actual) {
			protectedFiles[actual] = true
			if signed {
				signedRefs[actual] = true
			}
		}
		if strings.EqualFold(clean, "OFD.xml") {
			protectedFiles["OFD.xml"] = true
			if signed {
				signedRefs["OFD.xml"] = true
			}
		}
	}
	seenLists := make(map[string]uint8)
	scanList := func(rawPath string, strict bool) (bool, error) {
		sigListPath := r.resolvePackagePath(rawPath)
		if !validPackagePath(sigListPath) {
			return strict, nil
		}
		if seenLists[sigListPath]&2 != 0 || !strict && seenLists[sigListPath]&1 != 0 {
			return false, nil
		}
		if !strict {
			rootName, ok, probeErr := r.probeRootElementContext(ctx, sigListPath)
			if probeErr != nil {
				return false, probeErr
			}
			if !ok || rootName.Local != "Signatures" || classifyOFDNamespace(rootName.Space) == ofdXMLUnknown {
				seenLists[sigListPath] |= 1
				return false, nil
			}
		}
		sigListData, err := r.readFileViewContext(ctx, sigListPath)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if !strict {
				seenLists[sigListPath] |= 1
			}
			return strict, nil
		}
		var sigs Signatures
		if strict {
			if err := xml.Unmarshal(sigListData, &sigs); err != nil {
				return true, nil
			}
		} else {
			var probe struct {
				XMLName xml.Name `xml:"Signatures"`
				Signatures
			}
			if xml.Unmarshal(sigListData, &probe) != nil || probe.XMLName.Local != "Signatures" || classifyOFDNamespace(probe.XMLName.Space) == ofdXMLUnknown {
				seenLists[sigListPath] |= 1
				return false, nil
			}
			sigs = probe.Signatures
		}
		seenLists[sigListPath] |= 2
		markProtected(sigListPath, true)
		for _, item := range sigs.List {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			sigPath := cleanPackagePath(resolveResourcePath(sigListPath, "", item.BaseLoc))
			if !validPackagePath(sigPath) {
				return true, nil
			}
			sigData, err := r.readFileViewContext(ctx, sigPath)
			if err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				return true, nil
			}
			sigFile, err := parseSignatureFile(sigData)
			if err != nil {
				return true, nil
			}
			markProtected(sigPath, true)
			if strings.TrimSpace(sigFile.SignedValue) != "" {
				target := cleanPackagePath(resolveResourcePath(sigPath, "", sigFile.SignedValue))
				if !validPackagePath(target) {
					return true, nil
				}
				markProtected(target, true)
			}
			if strings.TrimSpace(sigFile.SignedInfo.Seal.BaseLoc) != "" {
				target := cleanPackagePath(resolveResourcePath(sigPath, "", sigFile.SignedInfo.Seal.BaseLoc))
				if !validPackagePath(target) {
					return true, nil
				}
				markProtected(target, true)
			}
			for _, ref := range sigFile.SignedInfo.References.Reference {
				if strings.TrimSpace(ref.FileRef) == "" {
					continue
				}
				target := cleanPackagePath(resolveResourcePath(sigPath, "", ref.FileRef))
				if !validPackagePath(target) {
					return true, nil
				}
				markProtected(target, true)
			}
		}
		return false, nil
	}
	docIndexes := slices.Sorted(maps.Keys(protectedDocs))
	allDocStructures := make(map[string]bool)
	for _, docIndex := range docIndexes {
		if err := ctx.Err(); err != nil {
			return nil, nil, false, err
		}
		body := r.ofd.DocBody[docIndex]
		if body.Signatures != "" {
			fallback, err := scanList(resolveResourcePath("OFD.xml", "", body.Signatures), true)
			if err != nil {
				return nil, nil, false, err
			}
			if fallback {
				return protectedDocs, nil, true, nil
			}
		}
		entries := make(map[string]bool)
		entry, err := r.documentEntryContext(ctx, docIndex)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, false, ctx.Err()
			}
			return protectedDocs, nil, true, nil
		}
		entries[cleanPackagePath(entry)] = true
		if body.DocRoot != "" {
			if mainRoot := cleanPackagePath(resolveResourcePath("OFD.xml", "", body.DocRoot)); validPackagePath(mainRoot) {
				entries[mainRoot] = true
			}
		}
		if body.versioned {
			versions, ok := docVersions[docIndex]
			if !ok {
				versions, err = r.documentVersionsForIndex(ctx, docIndex)
				if err != nil {
					if ctx.Err() != nil {
						return nil, nil, false, ctx.Err()
					}
					return protectedDocs, nil, true, nil
				}
			}
			for _, ver := range versions {
				if err := ctx.Err(); err != nil {
					return nil, nil, false, err
				}
				if verLoc := cleanPackagePath(ver.Location); validPackagePath(verLoc) {
					markProtected(verLoc, false)
				}
				if verRoot := cleanPackagePath(ver.DocRoot); validPackagePath(verRoot) {
					entries[verRoot] = true
				}
				for _, file := range ver.Files {
					if err := ctx.Err(); err != nil {
						return nil, nil, false, err
					}
					loc := cleanPackagePath(file.Location)
					if !validPackagePath(loc) || strings.EqualFold(loc, "OFD.xml") || !strings.EqualFold(path.Ext(loc), ".xml") {
						continue
					}
					fallback, err := scanList(loc, false)
					if err != nil {
						return nil, nil, false, err
					}
					if fallback {
						return protectedDocs, nil, true, nil
					}
				}
			}
		}
		for _, docEntry := range slices.Sorted(maps.Keys(entries)) {
			if err := ctx.Err(); err != nil {
				return nil, nil, false, err
			}
			deps, structures, err := r.versionDependencies(ctx, docEntry, nil, nil)
			if err != nil {
				if ctx.Err() != nil {
					return nil, nil, false, ctx.Err()
				}
				return protectedDocs, nil, true, nil
			}
			for dep := range deps {
				markProtected(dep, false)
			}
			for structure := range structures {
				allDocStructures[r.resolvePackagePath(structure)] = true
			}
		}
	}
	for _, clean := range slices.Sorted(maps.Keys(allDocStructures)) {
		if err := ctx.Err(); err != nil {
			return nil, nil, false, err
		}
		if !signedRefs[clean] {
			continue
		}
		data, err := r.readFileViewContext(ctx, clean)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, false, ctx.Err()
			}
			return protectedDocs, nil, true, nil
		}
		root, err := parseEditorXMLContext(ctx, data)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, false, ctx.Err()
			}
			return protectedDocs, nil, true, nil
		}
		if root.name.Local != "Res" {
			continue
		}
		baseLoc := root.attr("BaseLoc")
		for _, group := range root.children {
			for _, node := range group.children {
				for _, field := range [2]string{"FontFile", "MediaFile"} {
					child := node.child(field)
					if child == nil {
						continue
					}
					value, err := decodeEditorXMLElementText(data, child)
					if err != nil {
						return protectedDocs, nil, true, nil
					}
					target := editorResourceLocation(clean, baseLoc, value)
					if target != "" && !signedRefs[target] && !signedRefs[r.resolvePackagePath(target)] {
						return protectedDocs, nil, true, nil
					}
				}
			}
		}
	}
	return protectedDocs, protectedFiles, false, ctx.Err()
}

// outputContext 返回当前渲染上下文，未设置时返回后台上下文
// 返回: context.Context 取消上下文
func (r *Renderer) outputContext() context.Context {
	if r != nil && r.pageContext != nil {
		return r.pageContext
	}
	return context.Background()
}
