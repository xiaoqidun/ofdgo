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
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
)

// Diagnostic 记录文档导入或转换过程中可恢复的问题或语义诊断，Document与Page从1开始，未知时为0
type Diagnostic struct {
	Document int
	Page     int
	Offset   int64
	Part     string
	Element  string
	Message  string
}

// ImportOptions 配置外部文档导入的源格式、文档范围、解码凭据、运行时预算、渲染后端、严格模式、局部光栅精度、压缩、Office分页、延后导航与进度回调
// InputFormat为空时自动识别输入格式（pdf、xps、oxps、docx、xlsx或pptx）；DocumentIndex与ExtractDocument用于多文档包的目标文档选择
// Password、PasswordUTF8与Credentials用于受保护PDF及Office文档口令或X.509私钥解密；ResolveFile与ResolveReference用于PDF外部文件及引用表单解析
// Strict为true时严格遵循标准并禁用非无损回退；为false时执行可恢复兼容并记录诊断警告
// FallbackRasterDPI指定局部合成或复杂画刷回退精度，0沿用渲染器DPI默认300dpi
// LazyNavigation为true时PDF打开阶段跳过大纲、附件与文档打开动作解析，于EnsureNavigation、Step或Finish时补齐
// FastPreview为true时PDF渐进转换启用无损PNG快速压缩档、跳过JPEG二次Huffman与照片双遍PNG对比，普通导入与另存保持默认最优编码
// SkipHiddenSlides为true时跳过PPTX隐藏幻灯片；OOXImport配置Excel自适应分页、工作表筛选、PPTX备注页与数字签名证书链校验
type ImportOptions struct {
	Runtime           *Runtime
	InputFormat       string
	DocumentIndex     int
	ExtractDocument   bool
	Password          []byte
	PasswordUTF8      bool
	Credentials       *Credentials
	RendererOptions   []RendererOption
	OnProgress        func(stage string, completed, total int) error
	Strict            bool
	LazyNavigation    bool
	FastPreview       bool
	SkipHiddenSlides  bool
	FallbackRasterDPI float64
	Compression       CompressionOptions
	OOXImport         OOXImportOptions
	ResolveFile       PDFFileResolver
	ResolveReference  PDFReferenceResolver
}

// ImportReport 汇总外部文档导入的源格式、文档数、页数、对象数、链接数及诊断警告
type ImportReport struct {
	InputFormat  string
	Documents    int
	Pages        int
	TextObjects  int
	PathObjects  int
	ImageObjects int
	Links        int
	Signatures   []ImportedSignature
	Warnings     []Diagnostic
}

// importSession 定义具体格式渐进导入实现的内部行为
type importSession interface {
	Format() string
	DocumentCount() int
	PageCount() int
	Ready(index int) bool
	ConvertPage(ctx context.Context, index int) error
	convertPages(ctx context.Context, pages []int) error
	needsReset() bool
	Reader(ctx context.Context, index int) (*Reader, error)
	SyncReader(ctx context.Context, target *Reader, index int) error
	SyncReaderPages(ctx context.Context, target *Reader, pages []int) error
	PageSynced(target *Reader, index int) bool
	PageText(ctx context.Context, index int, renderer *Renderer) (*PageText, error)
	SetEncryption(options *EncryptionOptions) error
	IsEncrypted() bool
	Reset(ctx context.Context) error
	Finish(ctx context.Context) (*Editor, ImportReport, error)
	Close() error
}

// pdfDestinationSession 定义支持PDF原始定位目标查询的内部导入会话扩展
type pdfDestinationSession interface {
	PDFDestination(ctx context.Context, index int, dest Dest) (PDFDestinationTarget, bool, error)
}

// steppableImportSession 定义支持按步分片推进渐进导入的内部会话扩展
type steppableImportSession interface {
	Step(ctx context.Context) (bool, error)
}

// navigationImportSession 定义支持延后补齐大纲、附件与文档打开动作的内部会话扩展
type navigationImportSession interface {
	ensureNavigation(ctx context.Context) error
}

// lazyEditImportSession 定义支持按页懒加载编辑态接管与渐进补齐的内部会话扩展
type lazyEditImportSession interface {
	takeEditor(ctx context.Context, readyPages []int) (*Editor, error)
	materializePage(ctx context.Context, sourceIndex int) error
	materializePages(ctx context.Context, sourceIndices []int) error
	ensurePendingNavigation(ctx context.Context) error
	stepPending(ctx context.Context) (bool, error)
	completePending(ctx context.Context, mutated bool) error
	hasPendingWork() bool
}

// importMetaSnapshot 保存导入会话的不可变元信息与原子页面就绪状态快照
type importMetaSnapshot struct {
	format        string
	documentCount int
	pageCount     int
	ready         []atomic.Bool
	needsReset    atomic.Bool
}

// Importer 统一按页渐进导入PDF、XPS、OpenXPS或Office(DOCX/XLSX/PPTX)文档，采用读写分离与无锁元信息快照支持无阻塞查询及前台抢占，输入源由调用方持有至Close
// 页面阅读快照独立于后续转换，Finish完成全部页面与全局结构后交付独立编辑文档
// 转换失败后可用Reset重建，输入及回调在会话存续期间须保持有效
type Importer struct {
	sessionMu sync.RWMutex
	workMu    sync.Mutex
	meta      atomic.Pointer[importMetaSnapshot]
	session   importSession
}

// newImportMetaSnapshot 根据当前导入会话构造不可变元信息与原子状态快照
// 入参: session 底层格式导入会话
// 返回: *importMetaSnapshot 元信息与状态快照
func newImportMetaSnapshot(session importSession) *importMetaSnapshot {
	if session == nil {
		return nil
	}
	pageCount := max(0, session.PageCount())
	snap := &importMetaSnapshot{
		format:        session.Format(),
		documentCount: session.DocumentCount(),
		pageCount:     pageCount,
		ready:         make([]atomic.Bool, pageCount),
	}
	for i := range pageCount {
		if session.Ready(i) {
			snap.ready[i].Store(true)
		}
	}
	snap.needsReset.Store(session.needsReset())
	return snap
}

// syncPageReady 同步指定单页的原子就绪标记与会话重置标记
// 入参: meta 目标元信息快照, session 底层导入会话, index 零基页码
func syncPageReady(meta *importMetaSnapshot, session importSession, index int) {
	if meta == nil || session == nil {
		return
	}
	if index >= 0 && index < len(meta.ready) {
		meta.ready[index].Store(session.Ready(index))
	}
	meta.needsReset.Store(session.needsReset())
}

// syncPagesReady 批量同步指定页码列表的原子就绪标记与会话重置标记
// 入参: meta 目标元信息快照, session 底层导入会话, pages 目标零基页码列表
func syncPagesReady(meta *importMetaSnapshot, session importSession, pages []int) {
	if meta == nil || session == nil {
		return
	}
	for _, index := range pages {
		if index >= 0 && index < len(meta.ready) {
			meta.ready[index].Store(session.Ready(index))
		}
	}
	meta.needsReset.Store(session.needsReset())
}

// syncAllReady 同步全部页面的原子就绪标记与会话重置标记
// 入参: meta 目标元信息快照, session 底层导入会话
func syncAllReady(meta *importMetaSnapshot, session importSession) {
	if meta == nil || session == nil {
		return
	}
	for i := range meta.ready {
		meta.ready[i].Store(session.Ready(i))
	}
	meta.needsReset.Store(session.needsReset())
}

// newImporter 构造初始化元信息快照的渐进导入会话包装器
// 入参: session 底层格式导入会话
// 返回: *Importer 渐进导入会话
func newImporter(session importSession) *Importer {
	imp := &Importer{session: session}
	imp.meta.Store(newImportMetaSnapshot(session))
	return imp
}

// NewPDFImporter 建立PDF渐进导入会话，仅链接PDF导入能力且不提前转换页面图元
// 入参: ctx 取消Context, input 调用方持有的PDF输入源, options 导入选项
// 返回: *Importer 渐进导入会话, error 读取或格式错误
func NewPDFImporter(ctx context.Context, input *Input, options ImportOptions) (*Importer, error) {
	if input == nil {
		return nil, fmt.Errorf("missing source")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if format := strings.ToLower(strings.TrimSpace(options.InputFormat)); format != "" && format != FormatPDF {
		return nil, fmt.Errorf("unsupported PDF import format: %s", format)
	}
	if options.DocumentIndex != 0 {
		return nil, fmt.Errorf("PDF input does not support document index")
	}
	session, err := newPDFImport(ctx, input, options)
	if err != nil {
		return nil, err
	}
	return newImporter(session), nil
}

// ImportPDF 将PDF文档转换为独立OFD编辑文档，失败时不返回部分结果
// 入参: ctx 取消Context, input PDF输入源, options 导入选项
// 返回: *Editor 独立编辑文档, ImportReport 导入报告, error 导入错误
func ImportPDF(ctx context.Context, input *Input, options ImportOptions) (*Editor, ImportReport, error) {
	pending, err := NewPDFImporter(ctx, input, options)
	if err != nil {
		return nil, ImportReport{}, err
	}
	defer pending.Close()
	return pending.Finish(ctx)
}

// NewXPSImporter 建立XPS或OpenXPS渐进导入会话，仅链接XPS导入能力且不提前转换页面图元
// 入参: ctx 取消Context, input 调用方持有的XPS/OpenXPS输入源, options 导入选项
// 返回: *Importer 渐进导入会话, error 读取或格式错误
func NewXPSImporter(ctx context.Context, input *Input, options ImportOptions) (*Importer, error) {
	if input == nil {
		return nil, fmt.Errorf("missing source")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if format := strings.ToLower(strings.TrimSpace(options.InputFormat)); format != "" && format != FormatXPS && format != FormatOXPS && format != "openxps" {
		return nil, fmt.Errorf("unsupported XPS import format: %s", format)
	}
	session, err := newXPSImport(ctx, input, options)
	if err != nil {
		return nil, err
	}
	return newImporter(session), nil
}

// ImportXPS 将XPS或OpenXPS文档转换为独立OFD编辑文档，失败时不返回部分结果
// 入参: ctx 取消Context, input XPS/OpenXPS输入源, options 导入选项
// 返回: *Editor 独立编辑文档, ImportReport 导入报告, error 导入错误
func ImportXPS(ctx context.Context, input *Input, options ImportOptions) (*Editor, ImportReport, error) {
	pending, err := NewXPSImporter(ctx, input, options)
	if err != nil {
		return nil, ImportReport{}, err
	}
	defer pending.Close()
	return pending.Finish(ctx)
}

// NewOOXImporter 建立Office(DOCX/XLSX/PPTX)渐进导入会话，仅链接Office导入能力且不提前转换页面图元
// 入参: ctx 取消Context, input 调用方持有的Office输入源, options 导入选项
// 返回: *Importer 渐进导入会话, error 读取或格式错误
func NewOOXImporter(ctx context.Context, input *Input, options ImportOptions) (*Importer, error) {
	if input == nil {
		return nil, fmt.Errorf("missing source")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if format := strings.ToLower(strings.TrimSpace(options.InputFormat)); format != "" && format != FormatDOCX && format != FormatXLSX && format != FormatPPTX {
		return nil, fmt.Errorf("unsupported Office import format: %s", format)
	}
	if options.DocumentIndex != 0 {
		return nil, fmt.Errorf("Office input does not support document index")
	}
	session, err := newOOXImport(ctx, input, options)
	if err != nil {
		return nil, err
	}
	return newImporter(session), nil
}

// ImportOOX 将Office(DOCX/XLSX/PPTX)文档转换为独立OFD编辑文档，失败时不返回部分结果
// 入参: ctx 取消Context, input Office输入源, options 导入选项
// 返回: *Editor 独立编辑文档, ImportReport 导入报告, error 导入错误
func ImportOOX(ctx context.Context, input *Input, options ImportOptions) (*Editor, ImportReport, error) {
	pending, err := NewOOXImporter(ctx, input, options)
	if err != nil {
		return nil, ImportReport{}, err
	}
	defer pending.Close()
	return pending.Finish(ctx)
}

// NewImporter 建立PDF、XPS、OpenXPS或Office(DOCX/XLSX/PPTX)渐进导入会话与页面索引，不提前转换页面图元
// InputFormat为空时自动识别源格式；输入源由调用方持有至Close
// 入参: ctx 取消Context, input 调用方持有的输入源, options 导入选项
// 返回: *Importer 渐进导入会话, error 读取或格式错误
func NewImporter(ctx context.Context, input *Input, options ImportOptions) (*Importer, error) {
	if input == nil {
		return nil, fmt.Errorf("missing source")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	format := strings.ToLower(strings.TrimSpace(options.InputFormat))
	encryptedOOX := false
	if format == "" {
		probeInput := &Input{reader: convertReader{ctx: ctx, input: input}, size: input.Size()}
		var err error
		format, err = detectFormatContext(ctx, probeInput, CompatibilityOptions{})
		if errors.Is(err, ErrOOXPassword) {
			encryptedOOX = true
			err = nil
		}
		if err != nil {
			return nil, err
		}
	}
	if format == "openxps" {
		format = FormatOXPS
	}
	switch {
	case format == FormatPDF:
		return NewPDFImporter(ctx, input, options)
	case format == FormatXPS || format == FormatOXPS:
		return NewXPSImporter(ctx, input, options)
	case format == FormatDOCX || format == FormatXLSX || format == FormatPPTX || encryptedOOX:
		return NewOOXImporter(ctx, input, options)
	default:
		return nil, fmt.Errorf("unsupported import format: %s", format)
	}
}

// Import 将PDF、XPS、OpenXPS或Office(DOCX/XLSX/PPTX)文档转换为独立OFD编辑文档，失败时不返回部分结果
// 返回的编辑文档独立于输入源，函数返回后可关闭输入源
// 入参: ctx 取消Context, input 输入源, options 导入选项
// 返回: *Editor 独立编辑文档, ImportReport 导入报告, error 导入错误
func Import(ctx context.Context, input *Input, options ImportOptions) (*Editor, ImportReport, error) {
	pending, err := NewImporter(ctx, input, options)
	if err != nil {
		return nil, ImportReport{}, err
	}
	defer pending.Close()
	return pending.Finish(ctx)
}

// InputFormat 返回检测到的源文档格式标识（pdf、xps、oxps、docx、xlsx或pptx）
// 返回: string 格式标识
func (m *Importer) InputFormat() string {
	if m == nil {
		return ""
	}
	meta := m.meta.Load()
	if meta == nil {
		return ""
	}
	return meta.format
}

// DocumentCount 返回源文档包内固定文档数量
// 返回: int 文档数量
func (m *Importer) DocumentCount() int {
	if m == nil {
		return 0
	}
	meta := m.meta.Load()
	if meta == nil {
		return 0
	}
	return meta.documentCount
}

// PageCount 返回当前目标文档总页数
// 返回: int 总页数
func (m *Importer) PageCount() int {
	if m == nil {
		return 0
	}
	meta := m.meta.Load()
	if meta == nil {
		return 0
	}
	return meta.pageCount
}

// Ready 查询指定零基页码是否已完成转换
// 入参: index 零基页码
// 返回: bool 是否已就绪
func (m *Importer) Ready(index int) bool {
	if m == nil {
		return false
	}
	meta := m.meta.Load()
	if meta == nil || index < 0 || index >= len(meta.ready) {
		return false
	}
	return meta.ready[index].Load()
}

// ConvertPage 按需转换单个页面，重复调用已就绪页面直接返回nil
// 入参: ctx 取消Context, index 零基页码
// 返回: error 转换错误
func (m *Importer) ConvertPage(ctx context.Context, index int) error {
	if m == nil {
		return fmt.Errorf("import session is closed")
	}
	m.workMu.Lock()
	defer m.workMu.Unlock()
	m.sessionMu.RLock()
	defer m.sessionMu.RUnlock()
	if m.session == nil {
		return fmt.Errorf("import session is closed")
	}
	meta := m.meta.Load()
	defer syncPageReady(meta, m.session, index)
	if ctx == nil {
		ctx = context.Background()
	}
	return m.session.ConvertPage(ctx, index)
}

// ConvertPages 批量转换指定零基页码列表，多页未就绪时自动多核并行，遇取消回滚未提交页并保留已完成页
// 入参: ctx 取消Context, pages 目标零基页码列表
// 返回: error 转换或取消错误
func (m *Importer) ConvertPages(ctx context.Context, pages []int) error {
	if m == nil {
		return fmt.Errorf("import session is closed")
	}
	m.workMu.Lock()
	defer m.workMu.Unlock()
	m.sessionMu.RLock()
	defer m.sessionMu.RUnlock()
	if m.session == nil {
		return fmt.Errorf("import session is closed")
	}
	meta := m.meta.Load()
	defer syncPagesReady(meta, m.session, pages)
	if ctx == nil {
		ctx = context.Background()
	}
	if len(pages) == 0 {
		return ctx.Err()
	}
	return m.session.convertPages(ctx, pages)
}

// NeedsReset 判断导入会话是否因不可恢复错误而需要Reset重建，正常取消回滚后返回false
// 返回: bool 是否需要重置会话
func (m *Importer) NeedsReset() bool {
	if m == nil {
		return false
	}
	meta := m.meta.Load()
	if meta == nil {
		return false
	}
	return meta.needsReset.Load()
}

// EnsureNavigation 补齐启用LazyNavigation时延后解析的大纲、附件与文档打开动作，已加载或非延后会话直接返回nil
// 入参: ctx 取消Context
// 返回: error 解析或取消错误
func (m *Importer) EnsureNavigation(ctx context.Context) error {
	if m == nil {
		return fmt.Errorf("import session is closed")
	}
	m.workMu.Lock()
	defer m.workMu.Unlock()
	m.sessionMu.RLock()
	defer m.sessionMu.RUnlock()
	if m.session == nil {
		return fmt.Errorf("import session is closed")
	}
	meta := m.meta.Load()
	defer func() {
		if meta != nil {
			meta.needsReset.Store(m.session.needsReset())
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	if nav, ok := m.session.(navigationImportSession); ok {
		return nav.ensureNavigation(ctx)
	}
	return ctx.Err()
}

// Reader 准备指定页面并返回独立可读的增量快照，index小于0时仅返回索引骨架
// 入参: ctx 取消Context, index 目标零基页码
// 返回: *Reader 增量阅读器快照, error 转换或构造错误
func (m *Importer) Reader(ctx context.Context, index int) (*Reader, error) {
	if m == nil {
		return nil, fmt.Errorf("import session is closed")
	}
	m.workMu.Lock()
	defer m.workMu.Unlock()
	m.sessionMu.RLock()
	defer m.sessionMu.RUnlock()
	if m.session == nil {
		return nil, fmt.Errorf("import session is closed")
	}
	meta := m.meta.Load()
	defer syncPageReady(meta, m.session, index)
	if ctx == nil {
		ctx = context.Background()
	}
	return m.session.Reader(ctx, index)
}

// SyncReader 按需转换目标页面并将新增资源与页面内容原地同步至已有阅读器
// 入参: ctx 取消Context, target 目标阅读器, index 零基页码
// 返回: error 转换或同步错误
func (m *Importer) SyncReader(ctx context.Context, target *Reader, index int) error {
	if m == nil {
		return fmt.Errorf("import session is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.workMu.Lock()
	defer m.workMu.Unlock()
	if index >= 0 && !m.Ready(index) {
		m.sessionMu.RLock()
		if m.session == nil {
			m.sessionMu.RUnlock()
			return fmt.Errorf("import session is closed")
		}
		meta := m.meta.Load()
		err := m.session.ConvertPage(ctx, index)
		syncPageReady(meta, m.session, index)
		m.sessionMu.RUnlock()
		if err != nil {
			return err
		}
	}
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if m.session == nil {
		return fmt.Errorf("import session is closed")
	}
	meta := m.meta.Load()
	if index >= 0 {
		defer syncPageReady(meta, m.session, index)
	}
	return m.session.SyncReader(ctx, target, index)
}

// SyncReaderPages 批量按需转换目标页面并将新增资源与多页内容单次原子同步至已有阅读器
// 入参: ctx 取消Context, target 目标阅读器, pages 目标零基页码列表
// 返回: error 转换或同步错误
func (m *Importer) SyncReaderPages(ctx context.Context, target *Reader, pages []int) error {
	if m == nil {
		return fmt.Errorf("import session is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.workMu.Lock()
	defer m.workMu.Unlock()
	var needConvert []int
	for _, p := range pages {
		if !m.Ready(p) {
			needConvert = append(needConvert, p)
		}
	}
	if len(needConvert) > 0 {
		m.sessionMu.RLock()
		if m.session == nil {
			m.sessionMu.RUnlock()
			return fmt.Errorf("import session is closed")
		}
		meta := m.meta.Load()
		var err error
		if len(needConvert) == 1 {
			err = m.session.ConvertPage(ctx, needConvert[0])
		} else {
			err = m.session.convertPages(ctx, needConvert)
		}
		syncPagesReady(meta, m.session, needConvert)
		m.sessionMu.RUnlock()
		if err != nil {
			return err
		}
	}
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if m.session == nil {
		return fmt.Errorf("import session is closed")
	}
	meta := m.meta.Load()
	defer syncPagesReady(meta, m.session, pages)
	return m.session.SyncReaderPages(ctx, target, pages)
}

// PageSynced 判断目标阅读器是否已同步指定零基页面内容
// 入参: target 目标阅读器, index 零基页码
// 返回: bool 是否已同步
func (m *Importer) PageSynced(target *Reader, index int) bool {
	if m == nil {
		return false
	}
	m.sessionMu.RLock()
	defer m.sessionMu.RUnlock()
	if m.session == nil {
		return false
	}
	return m.session.PageSynced(target, index)
}

// PageText 按需转换指定页面并提取该页文本层
// 入参: ctx 取消Context, index 零基页码, renderer 渲染器
// 返回: *PageText 页面文本, error 转换或提取错误
func (m *Importer) PageText(ctx context.Context, index int, renderer *Renderer) (*PageText, error) {
	if m == nil {
		return nil, fmt.Errorf("import session is closed")
	}
	m.workMu.Lock()
	defer m.workMu.Unlock()
	m.sessionMu.RLock()
	defer m.sessionMu.RUnlock()
	if m.session == nil {
		return nil, fmt.Errorf("import session is closed")
	}
	meta := m.meta.Load()
	defer syncPageReady(meta, m.session, index)
	if ctx == nil {
		ctx = context.Background()
	}
	return m.session.PageText(ctx, index, renderer)
}

// PDFDestination 准备链接来源页并查询PDF原始定位语义，非PDF源返回false
// 入参: ctx 取消Context, index 链接来源页零基索引, dest OFD跳转目标
// 返回: PDFDestinationTarget 定位目标, bool 是否存在, error 页面转换或关闭错误
func (m *Importer) PDFDestination(ctx context.Context, index int, dest Dest) (PDFDestinationTarget, bool, error) {
	if m == nil {
		return PDFDestinationTarget{}, false, fmt.Errorf("import session is closed")
	}
	m.workMu.Lock()
	defer m.workMu.Unlock()
	m.sessionMu.RLock()
	defer m.sessionMu.RUnlock()
	if m.session == nil {
		return PDFDestinationTarget{}, false, fmt.Errorf("import session is closed")
	}
	meta := m.meta.Load()
	defer syncPageReady(meta, m.session, index)
	if ctx == nil {
		ctx = context.Background()
	}
	pdfSession, ok := m.session.(pdfDestinationSession)
	if !ok {
		return PDFDestinationTarget{}, false, ctx.Err()
	}
	return pdfSession.PDFDestination(ctx, index, dest)
}

// SetEncryption 设置Finish返回文档的输出加密策略，传nil清除策略
// 入参: options 输出加密选项
// 返回: error 会话关闭或策略错误
func (m *Importer) SetEncryption(options *EncryptionOptions) error {
	if m == nil {
		return fmt.Errorf("import session is closed")
	}
	m.workMu.Lock()
	defer m.workMu.Unlock()
	m.sessionMu.RLock()
	defer m.sessionMu.RUnlock()
	if m.session == nil {
		return fmt.Errorf("import session is closed")
	}
	return m.session.SetEncryption(options)
}

// Reset 放弃已转换内容并重建导入会话索引
// 入参: ctx 取消Context
// 返回: error 重建错误
func (m *Importer) Reset(ctx context.Context) error {
	if m == nil {
		return fmt.Errorf("import session is closed")
	}
	m.workMu.Lock()
	defer m.workMu.Unlock()
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if m.session == nil {
		return fmt.Errorf("import session is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	err := m.session.Reset(ctx)
	if err == nil {
		m.meta.Store(newImportMetaSnapshot(m.session))
	} else if meta := m.meta.Load(); meta != nil {
		meta.needsReset.Store(m.session.needsReset())
	}
	return err
}

// Step 渐进推进单步转换工作（单页或多文档子文档分片），返回true表示已就绪可快速Finish
// 入参: ctx 取消Context
// 返回: bool 全部转换与多文档合并是否均已就绪, error 转换或取消错误
func (m *Importer) Step(ctx context.Context) (bool, error) {
	if m == nil {
		return false, fmt.Errorf("import session is closed")
	}
	m.workMu.Lock()
	defer m.workMu.Unlock()
	m.sessionMu.RLock()
	defer m.sessionMu.RUnlock()
	if m.session == nil {
		return false, fmt.Errorf("import session is closed")
	}
	meta := m.meta.Load()
	defer syncAllReady(meta, m.session)
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if steppable, ok := m.session.(steppableImportSession); ok {
		return steppable.Step(ctx)
	}
	total := m.session.PageCount()
	next := -1
	for i := 0; i < total; i++ {
		if !m.session.Ready(i) {
			next = i
			break
		}
	}
	if next < 0 {
		return true, nil
	}
	if err := m.session.ConvertPage(ctx, next); err != nil {
		return false, err
	}
	for i := next + 1; i < total; i++ {
		if !m.session.Ready(i) {
			return false, nil
		}
	}
	return true, nil
}

// Editor 转换指定页面后立即返回可编辑文档，未转换页面挂接为按需懒加载后备源
// readyPages为空时默认转换第0页；返回的Editor接管底层导入会话生命周期，原Importer移交后不再持有会话
// 调用方仍须保持输入源有效至EnsureComplete完成或Editor.Close，Editor.Close自动释放接管的导入资源
// 入参: ctx 取消Context, readyPages 立即转换的零基页码列表
// 返回: *Editor 可编辑文档, error 转换或会话错误
func (m *Importer) Editor(ctx context.Context, readyPages ...int) (*Editor, error) {
	if m == nil {
		return nil, fmt.Errorf("import session is closed")
	}
	m.workMu.Lock()
	defer m.workMu.Unlock()
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if m.session == nil {
		return nil, fmt.Errorf("import session is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lazy, ok := m.session.(lazyEditImportSession)
	if !ok {
		editor, _, err := m.session.Finish(ctx)
		if err != nil {
			syncAllReady(m.meta.Load(), m.session)
			return nil, err
		}
		session := m.session
		m.session = nil
		m.meta.Store(nil)
		_ = session.Close()
		return editor, nil
	}
	pages := readyPages
	if len(pages) == 0 && m.session.PageCount() > 0 {
		pages = []int{0}
	}
	editor, err := lazy.takeEditor(ctx, pages)
	if err != nil {
		syncPagesReady(m.meta.Load(), m.session, pages)
		return nil, err
	}
	m.session = nil
	m.meta.Store(nil)
	return editor, nil
}

// Finish 转换剩余页面并补全全局结构，返回独立编辑文档与导入报告
// 入参: ctx 取消Context
// 返回: *Editor 独立编辑文档, ImportReport 导入报告, error 转换错误
func (m *Importer) Finish(ctx context.Context) (*Editor, ImportReport, error) {
	if m == nil {
		return nil, ImportReport{}, fmt.Errorf("import session is closed")
	}
	m.workMu.Lock()
	defer m.workMu.Unlock()
	m.sessionMu.RLock()
	defer m.sessionMu.RUnlock()
	if m.session == nil {
		return nil, ImportReport{}, fmt.Errorf("import session is closed")
	}
	meta := m.meta.Load()
	defer syncAllReady(meta, m.session)
	if ctx == nil {
		ctx = context.Background()
	}
	return m.session.Finish(ctx)
}

// Close 释放导入会话持有的临时资源，不关闭调用方持有的输入源
// 返回: error 关闭错误
func (m *Importer) Close() error {
	if m == nil {
		return nil
	}
	m.workMu.Lock()
	m.sessionMu.Lock()
	session := m.session
	m.session = nil
	m.meta.Store(nil)
	m.sessionMu.Unlock()
	m.workMu.Unlock()
	if session == nil {
		return nil
	}
	return session.Close()
}
