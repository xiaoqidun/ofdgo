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
	"context"
	"fmt"
	"strings"
	"sync"
)

// Diagnostic 记录文档导入或转换过程中可恢复的问题或语义诊断，Document与Page从1开始，未知时为0
type Diagnostic struct {
	Document int    `json:"document,omitempty"`
	Page     int    `json:"page,omitempty"`
	Offset   int64  `json:"offset,omitempty"`
	Part     string `json:"part,omitempty"`
	Element  string `json:"element,omitempty"`
	Message  string `json:"message"`
}

// ImportOptions 配置外部文档导入的源格式、文档范围、解码凭据、运行时预算、渲染后端、严格模式、局部光栅精度、压缩、延后导航与进度回调
// InputFormat为空时自动识别输入格式（pdf、xps或oxps）；DocumentIndex与ExtractDocument用于多文档包的目标文档选择
// Password与PasswordUTF8用于受保护PDF解密；ResolveFile与ResolveReference用于PDF外部文件及引用表单解析
// Strict为true时严格遵循标准并禁用非无损回退；为false时执行可恢复兼容并记录诊断警告
// FallbackRasterDPI指定局部合成或复杂画刷回退精度，0沿用渲染器DPI默认300dpi
// LazyNavigation为true时PDF打开阶段跳过大纲、附件与文档打开动作解析，于EnsureNavigation、Step或Finish时补齐
// FastPreview为true时PDF渐进转换启用无损PNG快速压缩档、跳过JPEG二次Huffman与照片双遍PNG对比，普通导入与另存保持默认最优编码
type ImportOptions struct {
	Runtime           *Runtime
	InputFormat       string
	DocumentIndex     int
	ExtractDocument   bool
	Password          []byte
	PasswordUTF8      bool
	RendererOptions   []RendererOption
	OnProgress        func(stage string, completed, total int) error
	Strict            bool
	LazyNavigation    bool
	FastPreview       bool
	FallbackRasterDPI float64
	Compression       CompressionOptions
	ResolveFile       PDFFileResolver
	ResolveReference  PDFReferenceResolver
}

// ImportReport 汇总外部文档导入的源格式、文档数、页数、对象数、链接数及诊断警告
type ImportReport struct {
	InputFormat  string       `json:"inputFormat,omitempty"`
	Documents    int          `json:"documents,omitempty"`
	Pages        int          `json:"pages,omitempty"`
	TextObjects  int          `json:"textObjects,omitempty"`
	PathObjects  int          `json:"pathObjects,omitempty"`
	ImageObjects int          `json:"imageObjects,omitempty"`
	Links        int          `json:"links,omitempty"`
	Warnings     []Diagnostic `json:"warnings,omitempty"`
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

// Importer 统一按页渐进导入PDF、XPS或OpenXPS文档，入口内建串行互斥护栏，输入源由调用方持有至Close
// 页面阅读快照独立于后续转换，Finish完成全部页面与全局结构后交付独立编辑文档
// 转换失败后可用Reset重建，输入及回调在会话存续期间须保持有效
type Importer struct {
	opMu    sync.Mutex
	session importSession
}

// NewImporter 建立PDF、XPS或OpenXPS渐进导入会话与页面索引，不提前转换页面图元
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
	if format == "" {
		probeInput := &Input{reader: convertReader{ctx: ctx, input: input}, size: input.Size()}
		var err error
		format, err = detectFormatContext(ctx, probeInput, CompatibilityOptions{})
		if err != nil {
			return nil, err
		}
	}
	if format == "openxps" {
		format = FormatOXPS
	}
	switch format {
	case FormatPDF:
		if options.DocumentIndex != 0 {
			return nil, fmt.Errorf("PDF input does not support document index")
		}
		session, err := newPDFImport(ctx, input, options)
		if err != nil {
			return nil, err
		}
		return &Importer{session: session}, nil
	case FormatXPS, FormatOXPS:
		session, err := newXPSImport(ctx, input, options)
		if err != nil {
			return nil, err
		}
		return &Importer{session: session}, nil
	default:
		return nil, fmt.Errorf("unsupported import format: %s", format)
	}
}

// Import 将PDF、XPS或OpenXPS文档转换为独立OFD编辑文档，失败时不返回部分结果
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

// InputFormat 返回检测到的源文档格式标识（pdf、xps或oxps）
// 返回: string 格式标识
func (m *Importer) InputFormat() string {
	if m == nil {
		return ""
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.session == nil {
		return ""
	}
	return m.session.Format()
}

// DocumentCount 返回源文档包内固定文档数量
// 返回: int 文档数量
func (m *Importer) DocumentCount() int {
	if m == nil {
		return 0
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.session == nil {
		return 0
	}
	return m.session.DocumentCount()
}

// PageCount 返回当前目标文档总页数
// 返回: int 总页数
func (m *Importer) PageCount() int {
	if m == nil {
		return 0
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.session == nil {
		return 0
	}
	return m.session.PageCount()
}

// Ready 查询指定零基页码是否已完成转换
// 入参: index 零基页码
// 返回: bool 是否已就绪
func (m *Importer) Ready(index int) bool {
	if m == nil {
		return false
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.session == nil {
		return false
	}
	return m.session.Ready(index)
}

// ConvertPage 按需转换单个页面，重复调用已就绪页面直接返回nil
// 入参: ctx 取消Context, index 零基页码
// 返回: error 转换错误
func (m *Importer) ConvertPage(ctx context.Context, index int) error {
	if m == nil {
		return fmt.Errorf("import session is closed")
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.session == nil {
		return fmt.Errorf("import session is closed")
	}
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
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.session == nil {
		return fmt.Errorf("import session is closed")
	}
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
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.session == nil {
		return false
	}
	return m.session.needsReset()
}

// EnsureNavigation 补齐启用LazyNavigation时延后解析的大纲、附件与文档打开动作，已加载或非延后会话直接返回nil
// 入参: ctx 取消Context
// 返回: error 解析或取消错误
func (m *Importer) EnsureNavigation(ctx context.Context) error {
	if m == nil {
		return fmt.Errorf("import session is closed")
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.session == nil {
		return fmt.Errorf("import session is closed")
	}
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
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.session == nil {
		return nil, fmt.Errorf("import session is closed")
	}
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
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.session == nil {
		return fmt.Errorf("import session is closed")
	}
	if ctx == nil {
		ctx = context.Background()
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
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.session == nil {
		return fmt.Errorf("import session is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return m.session.SyncReaderPages(ctx, target, pages)
}

// PageSynced 判断目标阅读器是否已同步指定零基页面内容
// 入参: target 目标阅读器, index 零基页码
// 返回: bool 是否已同步
func (m *Importer) PageSynced(target *Reader, index int) bool {
	if m == nil {
		return false
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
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
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.session == nil {
		return nil, fmt.Errorf("import session is closed")
	}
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
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.session == nil {
		return PDFDestinationTarget{}, false, fmt.Errorf("import session is closed")
	}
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
	m.opMu.Lock()
	defer m.opMu.Unlock()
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
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.session == nil {
		return fmt.Errorf("import session is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return m.session.Reset(ctx)
}

// Step 渐进推进单步转换工作（单页或多文档子文档分片），返回true表示已就绪可快速Finish
// 入参: ctx 取消Context
// 返回: bool 全部转换与多文档合并是否均已就绪, error 转换或取消错误
func (m *Importer) Step(ctx context.Context) (bool, error) {
	if m == nil {
		return false, fmt.Errorf("import session is closed")
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.session == nil {
		return false, fmt.Errorf("import session is closed")
	}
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
	m.opMu.Lock()
	defer m.opMu.Unlock()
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
			return nil, err
		}
		session := m.session
		m.session = nil
		_ = session.Close()
		return editor, nil
	}
	pages := readyPages
	if len(pages) == 0 && m.session.PageCount() > 0 {
		pages = []int{0}
	}
	editor, err := lazy.takeEditor(ctx, pages)
	if err != nil {
		return nil, err
	}
	m.session = nil
	return editor, nil
}

// Finish 转换剩余页面并补全全局结构，返回独立编辑文档与导入报告
// 入参: ctx 取消Context
// 返回: *Editor 独立编辑文档, ImportReport 导入报告, error 转换错误
func (m *Importer) Finish(ctx context.Context) (*Editor, ImportReport, error) {
	if m == nil {
		return nil, ImportReport{}, fmt.Errorf("import session is closed")
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.session == nil {
		return nil, ImportReport{}, fmt.Errorf("import session is closed")
	}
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
	m.opMu.Lock()
	session := m.session
	m.session = nil
	m.opMu.Unlock()
	if session == nil {
		return nil
	}
	return session.Close()
}
