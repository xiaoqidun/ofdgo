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

// Package ofdgo 首个原生、全平台、纯 Go 语言高性能 OFD 引擎
package ofdgo

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"io/fs"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	basefile "github.com/xiaoqidun/ofdgo/internal/base/file"
)

// 非标准OFD兼容模式枚举取值
const (
	PathCaseStrict PathCaseMode = "strict"
	PathCaseIgnore PathCaseMode = "ignore"

	ImageMaskStrict  ImageMaskMode = "strict"
	ImageMaskRelaxed ImageMaskMode = "relaxed"

	StampBackgroundKeep        StampBackgroundMode = "keep"
	StampBackgroundTransparent StampBackgroundMode = "transparent"

	StampBlendNormal   StampBlendMode = "normal"
	StampBlendMultiply StampBlendMode = "multiply"
)

// ErrSameFile 表示输出流指向当前正在读取的输入文件
var ErrSameFile = errors.New("output refers to the active input file")

// inputMemReader 封装纯内存只读随机读取器，供无锁原子快路读取
type inputMemReader struct {
	reader io.ReaderAt
}

// Input 统一文件、内存及顺序流的随机读取，可并发读取和关闭，不可复制
// 调用方应在阅读、编辑及转换结束后调用Close，借入的数据需在此期间保持不变
// 借入的随机读取器应支持并发ReadAt，Close不会关闭调用方传入的读取器
type Input struct {
	mem      atomic.Pointer[inputMemReader]
	mu       sync.RWMutex
	reader   io.ReaderAt
	size     int64
	path     string
	file     *os.File
	info     os.FileInfo
	temp     bool
	readPool *inputReadPool
}

// InputOptions 设置顺序输入的内存缓冲阈值（字节）与临时目录
// MemoryLimit为0时使用8MiB，浏览器WASM仅用内存；负值表示仅用内存
// TempDir为空时使用系统临时目录，不自动创建调用方指定的目录
type InputOptions struct {
	MemoryLimit int64
	TempDir     string
}

// PathCaseMode 配置OFD包内资源路径的大小写匹配方式，零值严格区分大小写
type PathCaseMode string

// ImageMaskMode 配置图像蒙版的尺寸与格式校验方式，零值严格遵循标准
type ImageMaskMode string

// StampBackgroundMode 配置印章白色背景的处理方式，零值保留原始白色背景
type StampBackgroundMode string

// StampBlendMode 配置印章与底层页面内容的混合方式，零值采用正常覆盖绘制
type StampBlendMode string

// CompatibilityOptions 配置非标准OFD文件的兼容选项，零值严格遵循GB/T 33190标准
// PathCase控制包内资源路径匹配方式，PathCaseIgnore在精确路径未命中且忽略大小写匹配唯一时回退至实际包内路径
// ImageMask控制图像蒙版校验方式，ImageMaskRelaxed放宽尺寸一致性与格式限制
// StampBackground控制印章白色背景处理方式，StampBackgroundTransparent将印章白色背景转换为透明
// StampBlend控制印章与底层页面内容的混合方式，StampBlendMultiply在光栅、PDF与SVG中采用正片叠底混合，不支持混合模式的格式保持正常覆盖
// StampOpacity设置印章整体不透明度百分比(1至100)，0或100保持原始不透明度
type CompatibilityOptions struct {
	PathCase        PathCaseMode
	ImageMask       ImageMaskMode
	StampBackground StampBackgroundMode
	StampBlend      StampBlendMode
	StampOpacity    int
}

// multiCloser 顺序关闭多个关联资源并聚合全部关闭错误
type multiCloser struct {
	closers []io.Closer
}

// OpenFile 打开文件输入，不复制文件内容，Close释放文件句柄
// 入参: ctx 取消上下文, path 文件路径, _ 预留输入选项
// 返回: *Input 输入源, error 打开或取消错误
func OpenFile(ctx context.Context, path string, _ InputOptions) (*Input, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := basefile.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("input is not a regular file")
	}
	size := info.Size()
	if size < 0 {
		f.Close()
		return nil, fmt.Errorf("invalid input")
	}
	input := &Input{reader: f, size: size, path: path, file: f, info: info}
	if err := ctx.Err(); err != nil {
		input.Close()
		return nil, err
	}
	input.initReadPool()
	return input, nil
}

// NewInput 借用指定长度的随机读取源，不复制数据或接管其生命周期
// 入参: reader 随机读取器, size 数据大小
// 返回: *Input 输入源, error 参数错误
func NewInput(reader io.ReaderAt, size int64) (*Input, error) {
	if reader == nil || size < 0 {
		return nil, fmt.Errorf("invalid input")
	}
	var fileInfo os.FileInfo
	if stated, ok := reader.(interface{ Stat() (os.FileInfo, error) }); ok {
		if info, err := stated.Stat(); err == nil && info.Mode().IsRegular() {
			fileInfo = info
		}
	}
	return &Input{reader: reader, size: size, info: fileInfo}, nil
}

// ReadInput 从当前位置接收顺序输入，超过内存阈值后转入临时文件
// 已知大小且支持随机访问的可定位读取器直接复用，不移动其当前位置
// 不关闭传入流；取消无法中断阻塞的Read，调用方应自行设置超时或关闭流
// 入参: ctx 取消上下文, reader 输入流, options 输入选项
// 返回: *Input 输入源, error 读取、缓存或取消错误
func ReadInput(ctx context.Context, reader io.Reader, options InputOptions) (*Input, error) {
	if reader == nil {
		return nil, fmt.Errorf("invalid input options")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if random, ok := reader.(io.ReaderAt); ok {
		if seeker, ok := reader.(io.Seeker); ok {
			var size int64 = -1
			var fileInfo os.FileInfo
			if sized, ok := reader.(interface{ Size() int64 }); ok {
				size = sized.Size()
			} else if stated, ok := reader.(interface{ Stat() (os.FileInfo, error) }); ok {
				info, err := stated.Stat()
				if err != nil {
					return nil, err
				}
				if info.Mode().IsRegular() {
					size = info.Size()
					fileInfo = info
				}
			}
			if size >= 0 {
				offset, err := seeker.Seek(0, io.SeekCurrent)
				if err != nil {
					return nil, err
				}
				if offset < 0 || offset > size {
					return nil, fmt.Errorf("invalid input offset")
				}
				source := random
				if offset != 0 {
					source = io.NewSectionReader(random, offset, size-offset)
					fileInfo = nil
				}
				input := &Input{reader: source, size: size - offset, info: fileInfo}
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return input, nil
			}
		}
	}
	limit := options.MemoryLimit
	if limit == 0 {
		limit = 8 << 20
		if runtime.GOARCH == "wasm" {
			limit = -1
		}
	}
	input := &Input{}
	success := false
	defer func() {
		if !success {
			input.Close()
		}
	}()
	var memory bytes.Buffer
	buffer := make([]byte, 64<<10)
	empty := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := reader.Read(buffer)
		if n < 0 || n > len(buffer) {
			return nil, fmt.Errorf("invalid input read count")
		}
		if err != nil && err != io.EOF {
			return nil, err
		}
		if failure := ctx.Err(); failure != nil {
			return nil, failure
		}
		if n > 0 {
			empty = 0
			if input.size > int64(^uint64(0)>>1)-int64(n) {
				return nil, fmt.Errorf("input size overflow")
			}
			if input.file == nil && limit >= 0 && input.size+int64(n) > limit {
				file, failure := basefile.NewTemp(options.TempDir)
				if failure != nil {
					return nil, failure
				}
				input.file, input.temp = file, true
				if _, failure = file.Write(memory.Bytes()); failure != nil {
					return nil, failure
				}
				memory = bytes.Buffer{}
			}
			var output io.Writer = &memory
			if input.file != nil {
				output = input.file
			}
			if _, failure := output.Write(buffer[:n]); failure != nil {
				return nil, failure
			}
			input.size += int64(n)
		} else if err == nil {
			empty++
			if empty >= 100 {
				return nil, io.ErrNoProgress
			}
		}
		if err != nil {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if input.file != nil {
		input.reader = input.file
	} else {
		memReader := bytes.NewReader(memory.Bytes())
		input.reader = memReader
		input.mem.Store(&inputMemReader{reader: memReader})
	}
	success = true
	return input, nil
}

// NewReader 从统一输入源创建OFD阅读器，不接管输入源生命周期
// 阅读器及其派生编辑器使用结束后，调用方再关闭输入源
// 入参: input 输入源, options 阅读选项
// 返回: *Reader 阅读器实例, error 错误信息
func NewReader(input *Input, options ...ReaderOption) (*Reader, error) {
	return NewReaderContext(context.Background(), input, options...)
}

// NewReaderContext 按取消上下文从统一输入源创建OFD阅读器，不接管输入源生命周期
// 入参: ctx 取消上下文，nil使用后台上下文, input 输入源, options 阅读选项
// 返回: *Reader 阅读器实例, error 打开或取消错误
func NewReaderContext(ctx context.Context, input *Input, options ...ReaderOption) (*Reader, error) {
	return newReaderWithZipHintContext(ctx, input, nil, options...)
}

// newReaderWithZipHintContext 复用格式探测阶段已读取的ZIP中央目录提示创建OFD阅读器
// 入参: ctx 取消上下文, input 输入源, hint 可选ZIP目录提示, options 阅读选项
// 返回: *Reader 阅读器实例, error 打开或取消错误
func newReaderWithZipHintContext(ctx context.Context, input *Input, hint *fastZipOpenHint, options ...ReaderOption) (*Reader, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if input == nil {
		return nil, fmt.Errorf("missing input")
	}
	fz, err := newFastZipReaderWithHintContext(ctx, input, input.Size(), hint)
	if err != nil {
		return nil, err
	}
	reader := &Reader{
		path:       input.path,
		fastZip:    fz,
		sourceFile: input.info,
	}
	if err := reader.openContext(ctx, options); err != nil {
		return nil, err
	}
	return reader, nil
}

// OpenFileReader 直接从本地文件路径打开OFD阅读器，调用Close时自动关闭底层文件句柄
// 入参: path 文件路径, options 阅读选项
// 返回: *Reader 阅读器实例, error 打开或解析错误
func OpenFileReader(path string, options ...ReaderOption) (*Reader, error) {
	return OpenFileReaderContext(context.Background(), path, options...)
}

// OpenFileReaderContext 按取消上下文直接从本地文件路径打开OFD阅读器，调用Close时自动关闭底层文件句柄
// 入参: ctx 取消上下文，nil使用后台上下文, path 文件路径, options 阅读选项
// 返回: *Reader 阅读器实例, error 打开、解析或取消错误
func OpenFileReaderContext(ctx context.Context, path string, options ...ReaderOption) (*Reader, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	input, err := OpenFile(ctx, path, InputOptions{})
	if err != nil {
		return nil, err
	}
	var merged []ReaderOption
	merged = append(merged, options...)
	var probe readerOptions
	for _, option := range options {
		if option != nil {
			option(&probe)
		}
	}
	for i := range probe.credentials {
		clear(probe.credentials[i].Password)
	}
	if probe.closer != nil {
		merged = append(merged, WithCloser(multiCloser{closers: []io.Closer{probe.closer, input}}))
	} else {
		merged = append(merged, WithCloser(input))
	}
	reader, err := NewReaderContext(ctx, input, merged...)
	if err != nil {
		_ = input.Close()
		return nil, err
	}
	return reader, nil
}

// OpenBytes 直接从内存字节切片打开OFD阅读器，数据在阅读器使用期间不得被调用方原地修改
// 入参: data OFD字节数据, options 阅读选项
// 返回: *Reader 阅读器实例, error 解析错误
func OpenBytes(data []byte, options ...ReaderOption) (*Reader, error) {
	return OpenBytesContext(context.Background(), data, options...)
}

// OpenBytesContext 按取消上下文直接从内存字节切片打开OFD阅读器，数据在阅读器使用期间不得被调用方原地修改
// 入参: ctx 取消上下文，nil使用后台上下文, data OFD字节数据, options 阅读选项
// 返回: *Reader 阅读器实例, error 解析或取消错误
func OpenBytesContext(ctx context.Context, data []byte, options ...ReaderOption) (*Reader, error) {
	input, err := NewInput(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	return NewReaderContext(ctx, input, options...)
}

// NewRenderer 创建渲染器
// 入参: reader 阅读器，nil时创建空阅读器, opts 渲染选项
// 返回: *Renderer 渲染器实例
func NewRenderer(reader *Reader, opts ...RendererOption) *Renderer {
	if reader == nil {
		reader = &Reader{}
	}
	if reader.runtime == nil {
		reader.runtime, _ = NewRuntime(RuntimeOptions{})
	}
	r := &Renderer{
		reader:                reader,
		dpi:                   300.0,
		renderAnnotations:     true,
		compatibility:         reader.Compatibility(),
		drawParams:            reader.drawParamCache,
		compositeGraphicUnits: reader.compositeGraphicUnitCache,
		templatePageCache:     make(map[string]*PageContent),
		imageCache:            newRenderCache[string, image.Image](reader.runtime, imageCacheLimit),
		svgPathMerge:          SVGPathMergeOptions{}.normalize(),
		backendState:          defaultRenderBackendState(),
		backendStates:         make(map[any]any),
	}
	r.resetFontCache()
	r.syncBoundSnapshot(reader)
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

// WithDPI 设置渲染DPI，忽略非正数或非有限值
// 入参: dpi DPI值
// 返回: RendererOption 渲染选项
func WithDPI(dpi float64) RendererOption {
	return func(r *Renderer) {
		if finite(dpi) && dpi > 0 {
			r.dpi = dpi
		}
	}
}

// WithAnnotations 设置是否渲染注释外观
// 入参: enable 是否渲染
// 返回: RendererOption 渲染选项
func WithAnnotations(enable bool) RendererOption {
	return func(r *Renderer) {
		r.renderAnnotations = enable
	}
}

// WithCompression 设置导出编码压缩选项
// 入参: options 压缩选项
// 返回: RendererOption 渲染选项
func WithCompression(options CompressionOptions) RendererOption {
	return func(r *Renderer) {
		r.compression = options
	}
}

// WithContentMode 设置固定版式文档导出的内容形态（矢量、纯图、灰度或黑白）
// 入参: mode 内容形态
// 返回: RendererOption 渲染选项
func WithContentMode(mode ContentMode) RendererOption {
	return func(r *Renderer) {
		r.contentMode = mode
	}
}

// WithOOXExport 设置Office三格式导出的版面模式与资源策略
// 入参: options Office导出选项
// 返回: RendererOption 渲染选项
func WithOOXExport(options OOXExportOptions) RendererOption {
	cloned := cloneOOXExportOptions(options)
	return func(r *Renderer) {
		r.ooxExport = cloneOOXExportOptions(cloned)
	}
}

// WithHTML 设置HTML导出的版面模式与交互选项
// 入参: options HTML导出选项
// 返回: RendererOption 渲染选项
func WithHTML(options HTMLOptions) RendererOption {
	cloned := cloneHTMLOptions(options)
	return func(r *Renderer) {
		r.htmlOptions = cloneHTMLOptions(cloned)
	}
}

// WithOutputPassword 设置PDF/DOCX/XLSX/PPTX加密导出格式的输出口令，传空切片清除口令
// 入参: password 导出加密口令字节切片
// 返回: RendererOption 渲染选项
func WithOutputPassword(password []byte) RendererOption {
	cloned := slices.Clone(password)
	return func(r *Renderer) {
		r.SetOutputPassword(cloned)
	}
}

// WithTransparentBackground 设置是否关闭页面白色背景
// 入参: enabled 是否透明背景
// 返回: RendererOption 渲染选项
func WithTransparentBackground(enabled bool) RendererOption {
	return func(r *Renderer) {
		r.transparentBackground = enabled
	}
}

// WithSVGPathMerge 设置SVG纯色填充路径合并选项
// 入参: options 路径合并选项
// 返回: RendererOption 渲染选项
func WithSVGPathMerge(options SVGPathMergeOptions) RendererOption {
	return func(r *Renderer) {
		r.svgPathMerge = options.normalize()
	}
}

// WithFontDirs 设置外部字体查找目录
// 入参: dirs 字体目录列表
// 返回: RendererOption 渲染选项
func WithFontDirs(dirs ...string) RendererOption {
	return func(r *Renderer) {
		r.fontDirs = append(r.fontDirs, dirs...)
	}
}

// WithFontFS 设置外部字体文件系统
// 入参: fs 字体文件系统
// 返回: RendererOption 渲染选项
func WithFontFS(fs ...fs.FS) RendererOption {
	return func(r *Renderer) {
		r.fontFS = append(r.fontFS, fs...)
	}
}

// readBoundedAt 在固定长度区间内执行随机读取，避免构造临时SectionReader
// 入参: reader 底层随机读取器, limit 数据长度上限, data 目标缓冲区, offset 字节偏移
// 返回: int 读取字节数, error 读取或越界错误
func readBoundedAt(reader io.ReaderAt, limit int64, data []byte, offset int64) (int, error) {
	if offset < 0 || offset >= limit {
		return 0, io.EOF
	}
	maxLen := limit - offset
	if int64(len(data)) > maxLen {
		n, err := reader.ReadAt(data[:maxLen], offset)
		if err == nil {
			err = io.EOF
		}
		return n, err
	}
	return reader.ReadAt(data, offset)
}

// sameOutputFile 检查输出流是否与活动输入指向同一底层文件
// 入参: source 源文件信息, writer 输出流
// 返回: error 指向同一文件时返回ErrSameFile
func sameOutputFile(source os.FileInfo, writer io.Writer) error {
	if source == nil || writer == nil {
		return nil
	}
	stated, ok := writer.(interface{ Stat() (os.FileInfo, error) })
	if !ok {
		return nil
	}
	target, err := stated.Stat()
	if err != nil || target == nil || !target.Mode().IsRegular() {
		return nil
	}
	if os.SameFile(source, target) {
		return ErrSameFile
	}
	return nil
}

// mergeCompatibility 合并两组非标准兼容选项，非零字段以primary优先，零值字段回退至secondary
// 入参: primary 主兼容选项, secondary 补充兼容选项
// 返回: CompatibilityOptions 合并后的兼容选项
func mergeCompatibility(primary, secondary CompatibilityOptions) CompatibilityOptions {
	merged := primary
	if merged.PathCase == "" {
		merged.PathCase = secondary.PathCase
	}
	if merged.ImageMask == "" {
		merged.ImageMask = secondary.ImageMask
	}
	if merged.StampBackground == "" {
		merged.StampBackground = secondary.StampBackground
	}
	if merged.StampBlend == "" {
		merged.StampBlend = secondary.StampBlend
	}
	if merged.StampOpacity == 0 {
		merged.StampOpacity = secondary.StampOpacity
	}
	return merged
}

// WithCompatibility 设置阅读器及派生编辑器、渲染器与验签默认继承的非标准兼容选项
// 入参: options 非标准兼容选项
// 返回: ReaderOption 阅读选项
func WithCompatibility(options CompatibilityOptions) ReaderOption {
	return func(settings *readerOptions) { settings.compatibility = options }
}

// WithRenderCompatibility 覆盖渲染器使用的非标准兼容选项
// 入参: options 非标准兼容选项
// 返回: RendererOption 渲染选项
func WithRenderCompatibility(options CompatibilityOptions) RendererOption {
	return func(r *Renderer) { r.compatibility = options }
}

// WithSignatureCompatibility 覆盖单次签名验证使用的非标准兼容选项
// 入参: options 非标准兼容选项
// 返回: SignatureVerifyOption 签名验证选项
func WithSignatureCompatibility(options CompatibilityOptions) SignatureVerifyOption {
	return func(o *signatureVerifyOptions) {
		o.compatibility = options
		o.hasCompatibility = true
	}
}

// ParsePageRange 解析一基页码及闭区间，返回升序去重的零基页面索引
// 入参: value 页码表达式，如1-6,7,8-10, count 文档总页数
// 返回: []int 页面索引, error 错误信息
func ParsePageRange(value string, count int) ([]int, error) {
	var intervals [][2]int
	for _, part := range strings.Split(strings.ReplaceAll(value, "，", ","), ",") {
		first, last, interval := strings.Cut(strings.TrimSpace(part), "-")
		start, err := strconv.Atoi(strings.TrimSpace(first))
		if err != nil {
			return nil, fmt.Errorf("invalid page range %q", part)
		}
		end := start
		if interval {
			end, err = strconv.Atoi(strings.TrimSpace(last))
			if err != nil {
				return nil, fmt.Errorf("invalid page range %q", part)
			}
		}
		if start < 1 || end < start || end > count {
			return nil, fmt.Errorf("page range %q outside 1-%d", part, count)
		}
		intervals = append(intervals, [2]int{start - 1, end})
	}
	slices.SortFunc(intervals, func(a, b [2]int) int { return cmp.Compare(a[0], b[0]) })
	merged := intervals[:0]
	for _, interval := range intervals {
		if len(merged) != 0 && interval[0] <= merged[len(merged)-1][1] {
			merged[len(merged)-1][1] = max(merged[len(merged)-1][1], interval[1])
		} else {
			merged = append(merged, interval)
		}
	}
	length := 0
	for _, interval := range merged {
		length += interval[1] - interval[0]
	}
	indices := make([]int, 0, length)
	for _, interval := range merged {
		for index := interval[0]; index < interval[1]; index++ {
			indices = append(indices, index)
		}
	}
	return indices, nil
}

// exportPageIndices 校验导出索引并按原页序去重，省略索引时选取全部页面
// 入参: count 文档总页数, indices 零基页面索引
// 返回: []int 页面索引, error 错误信息
func exportPageIndices(count int, indices []int) ([]int, error) {
	if count == 0 {
		return nil, fmt.Errorf("no pages found")
	}
	if len(indices) == 0 {
		indices = make([]int, count)
		for index := range indices {
			indices[index] = index
		}
		return indices, nil
	}
	for _, index := range indices {
		if index < 0 || index >= count {
			return nil, fmt.Errorf("page index %d out of range", index)
		}
	}
	indices = slices.Clone(indices)
	slices.Sort(indices)
	return slices.Compact(indices), nil
}

// Size 返回输入字节数，关闭后仍可查询
// 返回: int64 数据大小
func (s *Input) Size() int64 {
	return s.size
}

// ReadAt 读取指定位置的数据，自有不可变内存源走无锁快路，关闭后返回os.ErrClosed
// 入参: data 目标缓冲区, offset 字节偏移
// 返回: int 读取字节数, error 读取错误
func (s *Input) ReadAt(data []byte, offset int64) (int, error) {
	if holder := s.mem.Load(); holder != nil {
		return readBoundedAt(holder.reader, s.size, data, offset)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.reader == nil {
		return 0, os.ErrClosed
	}
	return s.readAtLocked(data, offset)
}

// Close 释放自有文件和缓存，等待正在进行的读取结束，可重复调用
// 返回: error 文件关闭或临时文件删除错误
func (s *Input) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mem.Store(nil)
	s.reader = nil
	poolErr := s.closeReadPool()
	if s.file == nil {
		return poolErr
	}
	file := s.file
	s.file = nil
	err := errors.Join(poolErr, file.Close())
	if s.temp {
		err = errors.Join(err, os.Remove(file.Name()))
	}
	return err
}

// Validate 检查非标准兼容选项的参数范围与枚举合法性
// 返回: error 参数错误
func (o CompatibilityOptions) Validate() error {
	if o.PathCase != "" && o.PathCase != PathCaseStrict && o.PathCase != PathCaseIgnore {
		return fmt.Errorf("compatibility path case mode %q is invalid", o.PathCase)
	}
	if o.ImageMask != "" && o.ImageMask != ImageMaskStrict && o.ImageMask != ImageMaskRelaxed {
		return fmt.Errorf("compatibility image mask mode %q is invalid", o.ImageMask)
	}
	if o.StampBackground != "" && o.StampBackground != StampBackgroundKeep && o.StampBackground != StampBackgroundTransparent {
		return fmt.Errorf("compatibility stamp background mode %q is invalid", o.StampBackground)
	}
	if o.StampBlend != "" && o.StampBlend != StampBlendNormal && o.StampBlend != StampBlendMultiply {
		return fmt.Errorf("compatibility stamp blend mode %q is invalid", o.StampBlend)
	}
	if o.StampOpacity < 0 || o.StampOpacity > 100 {
		return fmt.Errorf("compatibility stamp opacity must be between 0 and 100")
	}
	return nil
}

// Normalize 归一化合法默认取值，将显式标准默认值与零值统一便于比较和缓存隔离
// 返回: CompatibilityOptions 归一化后的非标准兼容选项
func (o CompatibilityOptions) Normalize() CompatibilityOptions {
	if o.PathCase == PathCaseStrict {
		o.PathCase = ""
	}
	if o.ImageMask == ImageMaskStrict {
		o.ImageMask = ""
	}
	if o.StampBackground == StampBackgroundKeep {
		o.StampBackground = ""
	}
	if o.StampBlend == StampBlendNormal {
		o.StampBlend = ""
	}
	if o.StampOpacity == 100 {
		o.StampOpacity = 0
	}
	return o
}

// ignorePathCase 返回是否启用忽略包内路径大小写兼容回退
// 返回: bool 是否忽略包内路径大小写
func (o CompatibilityOptions) ignorePathCase() bool {
	return o.PathCase == PathCaseIgnore
}

// relaxImageMask 返回是否启用放宽图像蒙版尺寸与格式限制
// 返回: bool 是否放宽图像蒙版校验
func (o CompatibilityOptions) relaxImageMask() bool {
	return o.ImageMask == ImageMaskRelaxed
}

// transparentStampBackground 返回是否启用印章白色背景透明化
// 返回: bool 是否透明化印章白色背景
func (o CompatibilityOptions) transparentStampBackground() bool {
	return o.StampBackground == StampBackgroundTransparent
}

// multiplyStampBlend 返回是否启用印章正片叠底混合模式
// 返回: bool 是否采用正片叠底混合
func (o CompatibilityOptions) multiplyStampBlend() bool {
	return o.StampBlend == StampBlendMultiply
}

// stampAlphaByte 返回印章整体不透明度对应的单字节透明度因子
// 返回: uint8 不透明度字节(255表示保持原样)
func (o CompatibilityOptions) stampAlphaByte() uint8 {
	if o.StampOpacity <= 0 || o.StampOpacity >= 100 {
		return 255
	}
	return uint8((o.StampOpacity*255 + 50) / 100)
}

// detachedCopy 派生阅读器浅拷贝并分离ZIP暂存缓冲与解压器，避免与原实例共享或重复归还池对象
// 返回: *Reader 独立持有ZIP暂存缓冲的只读副本
func (r *Reader) detachedCopy() *Reader {
	if r == nil {
		return nil
	}
	copied := *r
	copied.detachZipScratch()
	return &copied
}

// Compatibility 返回阅读器当前的非标准兼容选项
// 返回: CompatibilityOptions 非标准兼容选项
func (r *Reader) Compatibility() CompatibilityOptions {
	if r == nil {
		return CompatibilityOptions{}
	}
	return r.compatibility
}

// SetCompatibility 同步更新阅读器的非标准兼容选项并在路径规则变更时清理受影响的只读缓存
// 入参: options 非标准兼容选项
func (r *Reader) SetCompatibility(options CompatibilityOptions) {
	if r == nil {
		return
	}
	prev := r.compatibility
	r.compatibility = options
	if options.ignorePathCase() {
		r.ensureArchiveLower()
	}
	if prev.ignorePathCase() != options.ignorePathCase() && r.memPages == nil {
		r.pageContents = newRenderCache[pageContentKey, PageContent](r.runtime, defaultPageContentCacheBytes)
		clear(r.pageHeaderCache)
		if r.pageHeaders != nil {
			r.pageHeaders = &pageHeaderStore{items: make(map[string]pageHeaderEntry)}
		}
		if r.stampSealCache != nil {
			r.stampSealCache = newStampSealCache(r.runtime)
		}
		r.resFileCache = make(map[string]*parsedRes)
		r.resFiles = newRenderCache[string, *parsedRes](r.runtime, defaultResFileCacheBytes)
		r.declaredFonts = &declaredFontsStore{}
		r.sharedFontFaces = &fontFaceStore{ignoreCase: options.ignorePathCase()}
		r.sharedResourceList = &resourceListStore{}
		r.sigIndex = &signatureIndexStore{}
		r.resourcesRead = make(map[string]bool)
		r.fontResourcesRead = false
		r.imageCatalog = nil
		r.resourceInfoCache = nil
		r.annotIndexLoaded = false
		r.annots, r.annotationFiles, r.pageAnnotFiles, r.pageAnnotsLoaded = nil, nil, nil, nil
		r.pageAnnotCanon, r.annotCanon, r.annotCanonLen = nil, nil, 0
		r.sigIndexLoaded = false
		r.stamps, r.pendingStamps, r.pageStampsLoaded = nil, nil, nil
		r.pendingStampKeys, r.stampCanon, r.stampCanonLen = nil, nil, 0
		if r.doc != nil {
			if strings.TrimSpace(r.doc.Attachments.Path) != "" {
				r.doc.Attachments.Attachment = nil
			}
			r.relatedPending = true
			if r.ofd != nil && r.documentRoot != "" {
				_ = r.reloadDocumentResourcesContext(context.Background(), r.doc)
			}
		}
	}
}

// Compatibility 返回渲染器当前的非标准兼容选项
// 返回: CompatibilityOptions 非标准兼容选项
func (r *Renderer) Compatibility() CompatibilityOptions {
	if r == nil {
		return CompatibilityOptions{}
	}
	return r.compatibility
}

// SetCompatibility 更新渲染器当前的非标准兼容选项并重置受影响的缓存
// 入参: options 非标准兼容选项
func (r *Renderer) SetCompatibility(options CompatibilityOptions) {
	if r == nil {
		return
	}
	prev := r.compatibility
	r.compatibility = options
	if prev.Normalize() != options.Normalize() {
		r.resetCompatibilityCaches(prev.ignorePathCase() != options.ignorePathCase())
	}
}

// resetCompatibilityCaches 清理渲染器中依赖非标准兼容选项的局部状态与路径缓存
// 入参: pathCaseChanged 是否变更包路径大小写兼容模式
func (r *Renderer) resetCompatibilityCaches(pathCaseChanged bool) {
	if r.backendStates != nil {
		for _, state := range r.backendStates {
			if resetter, ok := state.(backendCompatibilityResetter); ok && resetter != nil {
				resetter.resetCompatibility()
			}
		}
		delete(r.backendStates, stampContentStateKey{})
	}
	if pathCaseChanged {
		if r.reader != nil {
			r.drawParams = r.reader.drawParamCache
			r.resolvedDrawParams = nil
			r.compositeGraphicUnits = r.reader.compositeGraphicUnitCache
			r.hasBaseScope = false
			r.scopedDrawParams = nil
			r.scopedComposites = nil
		}
		r.imageCache = newRenderCache[string, image.Image](r.runtime(), imageCacheLimit)
		clear(r.templatePageCache)
		r.sharedBackendMu.Lock()
		r.templatePages = nil
		var nextShared map[any]any
		if r.sharedBackendStates != nil {
			nextShared = make(map[any]any, len(r.sharedBackendStates))
			for key, val := range r.sharedBackendStates {
				if _, ok := key.(sharedPathCacheKey); !ok {
					nextShared[key] = val
				}
			}
		}
		r.sharedBackendMu.Unlock()
		r.resetFontCache()
		if nextShared != nil {
			r.sharedBackendMu.Lock()
			r.sharedBackendStates = nextShared
			r.sharedBackendMu.Unlock()
		}
	}
}

// Compatibility 返回编辑器当前的非标准兼容选项
// 返回: CompatibilityOptions 非标准兼容选项
func (e *Editor) Compatibility() CompatibilityOptions {
	if e == nil {
		return CompatibilityOptions{}
	}
	return e.compatibility
}

// SetCompatibility 更新编辑器及其源阅读器快照使用的非标准兼容选项
// 入参: options 非标准兼容选项
func (e *Editor) SetCompatibility(options CompatibilityOptions) {
	if e == nil {
		return
	}
	e.compatibility = options
	e.fontRenderer = nil
	if e.source != nil && e.source.reader != nil {
		e.source.reader.SetCompatibility(options)
	}
	if e.ownedReader != nil {
		e.ownedReader.SetCompatibility(options)
	}
}

// Close 依次关闭聚合的底层关闭器并汇总全部错误
// 返回: error 关闭错误
func (c multiCloser) Close() error {
	var err error
	for _, item := range c.closers {
		if item != nil {
			err = errors.Join(err, item.Close())
		}
	}
	return err
}
