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
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// xpsImportConfig 配置XPS内部按需选页下推参数
type xpsImportConfig struct {
	pages     []int
	pageRange string
}

// xpsImport 按页渐进转换XPS或OpenXPS文档，实例需串行使用，输入源由调用方持有至Close
// 页面阅读快照独立于后续转换，Finish完成全部页面、多文档与全局结构后交付独立编辑文档
type xpsImport struct {
	input             *Input
	importer          *xpsImporter
	options           ImportOptions
	docID             string
	encryptionOptions *EncryptionOptions
	ready             []bool
	nextDocIndex      int
	activeSubDoc      *xpsImporter
	activeSubDocIdx   int
	activeSubPageIdx  int
	syncMu            *sync.RWMutex
	live              *pdfLiveReader
	targetSync        *pdfLiveReader
	err               error
	finished          bool
}

// xpsImportedFont 缓存单个已拆包并注册至编辑器的字体资源与度量
type xpsImportedFont struct {
	id         string
	metrics    FontMetrics
	fontName   string
	familyName string
	bold       bool
}

// xpsStreamAnchor 记录流式导入期间已登记的命名锚点所属页序与可选坐标
type xpsStreamAnchor struct {
	pageIdx int
	hasPos  bool
	x       float64
	y       float64
}

// xpsDeferredStreamLink 记录流式导入期间目标页尚未到达的待解析跳转热区
type xpsDeferredStreamLink struct {
	pageIdx  int
	basePart string
	uri      string
	box      Box
	clips    *Clips
}

// xpsImporter 保存单次XPS或OpenXPS导入会话的源、编辑器、缓存与统计状态
type xpsImporter struct {
	runtime            *Runtime
	ctx                context.Context
	inputReader        *xpsImportInput
	reader             *xpsgo.Reader
	source             xpsgo.SceneSource
	editor             *Editor
	renderer           *Renderer
	fontResources      FontResourceBackend
	fontBackend        FontBackend
	format             string
	docIndex           int
	allDocuments       bool
	pageOffset         int
	pageCount          int
	sourcePages        []int
	sourceDocs         []int
	involvedDocs       []int
	globalToLocal      map[int]int
	selectedOnly       bool
	collectStreamLinks bool
	pagePartIndex      map[string]int
	streamAnchors      map[string][]xpsStreamAnchor
	deferredLinks      []xpsDeferredStreamLink
	pageIDs            []string
	pageRefs           []xpsgo.PageReference
	pageHeadersDone    []bool
	rasterDPI          float64
	strict             bool
	compression        CompressionOptions
	fonts              map[string]*xpsImportedFont
	fontByHash         map[[32]byte]*xpsImportedFont
	images             map[string]string
	imageByHash        map[[32]byte]string
	colorSpaces        map[[32]byte]string
	report             ImportReport
	warningMu          sync.Mutex
	warningSeen        map[Diagnostic]bool
	stage              *xpsPageStage
	shared             *xpsSharedParseCache
}

// xpsImportInput 为渐进XPS读取器提供可随操作动态切换的取消Context封装
type xpsImportInput struct {
	mu    sync.RWMutex
	ctx   context.Context
	input *Input
}

// setContext 更新底层随机读取所使用的取消Context
// 入参: ctx 新取消Context
func (r *xpsImportInput) setContext(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	r.ctx = ctx
	r.mu.Unlock()
}

// ReadAt 使用当前活动Context从输入源随机读取指定偏移字节
// 入参: p 目标缓冲区, off 起始字节偏移
// 返回: int 实际读取字节数, error 读取或取消错误
func (r *xpsImportInput) ReadAt(p []byte, off int64) (int, error) {
	r.mu.RLock()
	ctx := r.ctx
	r.mu.RUnlock()
	return convertReader{ctx: ctx, input: r.input}.ReadAt(p, off)
}

// setContext 同步更新导入器及底层输入读取器的活动Context
// 入参: ctx 活动取消Context
func (p *xpsImporter) setContext(ctx context.Context) {
	p.ctx = ctx
	if p.inputReader != nil {
		p.inputReader.setContext(ctx)
	}
}

// xpsFormatString 将xpsgo方言枚举映射为ofdgo标准格式标识
// 入参: format xpsgo方言
// 返回: string 格式标识xps或oxps
func xpsFormatString(format xpsgo.Format) string {
	switch format {
	case xpsgo.FormatXPS:
		return "xps"
	case xpsgo.FormatOpenXPS:
		return "oxps"
	default:
		return ""
	}
}

// globalPageIndex 返回局部页序号对应的源XPS包全局零基页索引
// 入参: localPage 编辑器内零基页序号
// 返回: int 源XPS全局零基页序号
func (p *xpsImporter) globalPageIndex(localPage int) int {
	if p.sourcePages != nil && localPage >= 0 && localPage < len(p.sourcePages) {
		return p.sourcePages[localPage]
	}
	return p.pageOffset + localPage
}

// pageDocIndex 返回局部页序号对应的源XPS文档零基索引
// 入参: localPage 编辑器内零基页序号
// 返回: int 源XPS文档零基索引
func (p *xpsImporter) pageDocIndex(localPage int) int {
	if p.sourceDocs != nil && localPage >= 0 && localPage < len(p.sourceDocs) {
		return p.sourceDocs[localPage]
	}
	return p.docIndex
}

// newXPSImport 建立XPS或OpenXPS页面索引与文档元数据，不立即转换页面绘制图元
// 入参: ctx 取消Context, input 调用方持有的随机输入源, options 导入选项
// 返回: *xpsImport 渐进导入会话, error 读取或校验错误
func newXPSImport(ctx context.Context, input *Input, options ImportOptions) (*xpsImport, error) {
	return newXPSImportWithConfig(ctx, input, options, xpsImportConfig{})
}

// importXPSForConvert 在Convert路径下前置校验页码并按需下推至XPS导入，跳过未选页解析与二次重打包
// 入参: ctx 取消Context, input 随机输入源, options 导入选项, pages 零基页索引，可为nil, pageRange 一基页码表达式
// 返回: *Editor 编辑文档, ImportReport 导入报告, bool 是否已下推完成选页, error 导入或页码校验错误
func importXPSForConvert(ctx context.Context, input *Input, options ImportOptions, pages []int, pageRange string) (*Editor, ImportReport, bool, error) {
	hasSelection := len(pages) > 0 || strings.TrimSpace(pageRange) != ""
	session, err := newXPSImportWithConfig(ctx, input, options, xpsImportConfig{
		pages:     pages,
		pageRange: pageRange,
	})
	if err != nil {
		return nil, ImportReport{}, hasSelection, err
	}
	defer session.Close()
	editor, report, err := session.Finish(ctx)
	return editor, report, hasSelection, err
}

// newXPSImportWithConfig 建立XPS或OpenXPS页面索引与文档元数据，支持按需选页前置校验下推
// 入参: ctx 取消Context, input 调用方持有的随机输入源, options 导入选项, cfg 内部选页配置
// 返回: *xpsImport 渐进导入会话, error 读取或校验错误
func newXPSImportWithConfig(ctx context.Context, input *Input, options ImportOptions, cfg xpsImportConfig) (*xpsImport, error) {
	if options.Runtime == nil {
		options.Runtime, _ = NewRuntime(RuntimeOptions{})
	}
	ctx = options.Runtime.context(ctx)
	if input == nil || input.Size() <= 0 {
		return nil, fmt.Errorf("missing XPS source")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := options.Compression.Validate(); err != nil {
		return nil, err
	}
	if !finite(options.FallbackRasterDPI) || options.FallbackRasterDPI < 0 {
		return nil, fmt.Errorf("invalid XPS fallback raster DPI")
	}
	if options.DocumentIndex < 0 {
		return nil, fmt.Errorf("document index %d out of range", options.DocumentIndex)
	}
	renderer := NewRenderer(&Reader{runtime: options.Runtime}, options.RendererOptions...)
	if err := renderer.compatibility.Validate(); err != nil {
		return nil, err
	}
	if options.FallbackRasterDPI != 0 {
		renderer.dpi = options.FallbackRasterDPI
	}
	rasterDPI := renderer.dpi
	if options.FallbackRasterDPI == 0 && options.Compression.Mode == CompressionLossy && options.Compression.ImageDPI() > 0 {
		rasterDPI = min(rasterDPI, float64(options.Compression.ImageDPI()))
	}
	progress := editorProgress(options.OnProgress).withContext(ctx)
	if err := progress.report("open", 0, 0); err != nil {
		return nil, err
	}
	inputReader := &xpsImportInput{ctx: ctx, input: input}
	readerOpts := xpsgo.DefaultReaderOptions()
	var openWarnMu sync.Mutex
	var openWarnings []Diagnostic
	var warnTarget *xpsImporter
	if !options.Strict {
		readerOpts.Warning = func(diag xpsgo.Diagnostic) {
			entry := Diagnostic{Part: diag.Part, Element: diag.Element, Message: diag.Message}
			openWarnMu.Lock()
			target := warnTarget
			if target == nil {
				openWarnings = append(openWarnings, entry)
				openWarnMu.Unlock()
				return
			}
			openWarnMu.Unlock()
			target.addWarning(entry)
		}
	}
	xpsReader, err := xpsgo.NewReader(ctx, inputReader, input.Size(), &readerOpts)
	if err != nil {
		return nil, fmt.Errorf("open XPS: %w", err)
	}
	keep := false
	defer func() {
		if !keep {
			_ = xpsReader.Close()
		}
	}()
	if xpsReader.DocumentCount() == 0 || options.DocumentIndex >= xpsReader.DocumentCount() {
		return nil, fmt.Errorf("XPS document index %d out of range", options.DocumentIndex)
	}
	hasSelection := len(cfg.pages) > 0 || strings.TrimSpace(cfg.pageRange) != ""
	allDocs := !hasSelection && !options.ExtractDocument && options.DocumentIndex == 0 && xpsReader.DocumentCount() > 1
	var importer *xpsImporter
	if hasSelection {
		importer, err = newXPSSelectedImporter(ctx, xpsReader, xpsReader, options, renderer, rasterDPI, progress, cfg)
	} else {
		importer, err = newXPSDocumentImporter(ctx, xpsReader, xpsReader, options.DocumentIndex, allDocs, options, renderer, rasterDPI, progress)
	}
	if err != nil {
		return nil, err
	}
	if !options.Strict {
		openWarnMu.Lock()
		warnTarget = importer
		queued := openWarnings
		openWarnings = nil
		openWarnMu.Unlock()
		for _, diag := range queued {
			importer.addWarning(diag)
		}
	}
	importer.inputReader = inputReader
	defer func() {
		if !keep && importer.editor != nil {
			_ = importer.editor.Close()
		}
	}()
	progressTotal := importer.pageCount
	if allDocs && xpsReader.PageCount() > progressTotal {
		progressTotal = xpsReader.PageCount()
	}
	if err := progress.report("convert", 0, progressTotal); err != nil {
		return nil, err
	}
	keep = true
	return &xpsImport{
		input:        input,
		importer:     importer,
		options:      options,
		docID:        importer.editor.Info.DocID,
		ready:        make([]bool, importer.pageCount),
		nextDocIndex: 1,
		syncMu:       &sync.RWMutex{},
	}, nil
}

// newXPSSelectedImporter 前置校验页码并仅针对选中页构建单文档XPS导入器，支持单文档与跨文档连续页号选页
// 入参: ctx 取消Context, reader XPS阅读器, source 场景资源源, options 导入选项, renderer 渲染器配置, rasterDPI 光栅回退精度, progress 进度回调, cfg 选页配置
// 返回: *xpsImporter 选页导入器, error 页码越界或初始化错误
func newXPSSelectedImporter(ctx context.Context, reader *xpsgo.Reader, source xpsgo.SceneSource, options ImportOptions, renderer *Renderer, rasterDPI float64, progress editorProgress, cfg xpsImportConfig) (*xpsImporter, error) {
	extractSingle := options.ExtractDocument || options.DocumentIndex > 0
	var allRefs []xpsgo.PageReference
	var allGlobal []int
	var allDocs []int
	if extractSingle {
		doc, err := reader.Document(options.DocumentIndex)
		if err != nil {
			return nil, fmt.Errorf("read XPS document %d: %w", options.DocumentIndex+1, err)
		}
		if len(doc.Pages) == 0 {
			return nil, fmt.Errorf("XPS document %d contains no pages", options.DocumentIndex+1)
		}
		offset := 0
		for i := range options.DocumentIndex {
			prev, prevErr := reader.Document(i)
			if prevErr != nil {
				return nil, prevErr
			}
			offset += len(prev.Pages)
		}
		allRefs = doc.Pages
		allGlobal = make([]int, len(doc.Pages))
		allDocs = make([]int, len(doc.Pages))
		for i := range doc.Pages {
			allGlobal[i] = offset + i
			allDocs[i] = options.DocumentIndex
		}
	} else {
		globalIdx := 0
		for docIdx := range reader.DocumentCount() {
			doc, err := reader.Document(docIdx)
			if err != nil {
				return nil, fmt.Errorf("read XPS document %d: %w", docIdx+1, err)
			}
			for _, ref := range doc.Pages {
				allRefs = append(allRefs, ref)
				allGlobal = append(allGlobal, globalIdx)
				allDocs = append(allDocs, docIdx)
				globalIdx++
			}
		}
		if len(allRefs) == 0 {
			return nil, fmt.Errorf("XPS document 1 contains no pages")
		}
	}
	selected := cfg.pages
	var err error
	if strings.TrimSpace(cfg.pageRange) != "" {
		selected, err = ParsePageRange(cfg.pageRange, len(allRefs))
		if err != nil {
			return nil, err
		}
	}
	indices, err := exportPageIndices(len(allRefs), selected)
	if err != nil {
		return nil, err
	}
	selRefs := make([]xpsgo.PageReference, len(indices))
	selGlobal := make([]int, len(indices))
	selDocs := make([]int, len(indices))
	globalToLocal := make(map[int]int, len(indices))
	docSeen := make(map[int]bool)
	var involvedDocs []int
	for i, srcIdx := range indices {
		selRefs[i] = allRefs[srcIdx]
		selGlobal[i] = allGlobal[srcIdx]
		selDocs[i] = allDocs[srcIdx]
		globalToLocal[selGlobal[i]] = i
		if !docSeen[selDocs[i]] {
			docSeen[selDocs[i]] = true
			involvedDocs = append(involvedDocs, selDocs[i])
		}
	}
	editor := NewEditor()
	editor.runtime = options.Runtime
	editor.SetCompatibility(renderer.Compatibility())
	editor.SetRenderBackends(renderer.Backends())
	editor.fontDirs, editor.fontFS = renderer.FontSources()
	editor.fontSourcesCache = renderer.fontSourcesCache
	imp := &xpsImporter{
		runtime:         options.Runtime,
		ctx:             ctx,
		reader:          reader,
		source:          source,
		editor:          editor,
		renderer:        renderer,
		fontResources:   editor.backends.FontResources,
		fontBackend:     editor.backends.Fonts,
		format:          xpsFormatString(source.Format()),
		docIndex:        options.DocumentIndex,
		allDocuments:    false,
		pageCount:       len(selRefs),
		sourcePages:     selGlobal,
		sourceDocs:      selDocs,
		involvedDocs:    involvedDocs,
		globalToLocal:   globalToLocal,
		selectedOnly:    len(indices) < len(allRefs),
		pagePartIndex:   make(map[string]int, len(selRefs)),
		pageIDs:         make([]string, len(selRefs)),
		pageRefs:        selRefs,
		pageHeadersDone: make([]bool, len(selRefs)),
		rasterDPI:       rasterDPI,
		strict:          options.Strict,
		compression:     options.Compression,
		fonts:           make(map[string]*xpsImportedFont),
		fontByHash:      make(map[[32]byte]*xpsImportedFont),
		images:          make(map[string]string),
		imageByHash:     make(map[[32]byte]string),
		colorSpaces:     make(map[[32]byte]string),
		warningSeen:     make(map[Diagnostic]bool),
		report:          ImportReport{InputFormat: xpsFormatString(source.Format()), Documents: 1},
	}
	if err := progress.report("pages", 0, len(selRefs)); err != nil {
		_ = editor.Close()
		return nil, err
	}
	var missing []int
	for i, ref := range selRefs {
		if ref.Width <= 0 || ref.Height <= 0 {
			missing = append(missing, i)
		}
	}
	var loadedHeaders []*xpsgo.PageHeader
	var loadedErrs []error
	if len(missing) > 0 {
		loadedHeaders = make([]*xpsgo.PageHeader, len(selRefs))
		loadedErrs = make([]error, len(selRefs))
		workers := min(len(missing), conversionWorkers(ctx))
		if workers <= 1 {
			for _, idx := range missing {
				if err := ctx.Err(); err != nil {
					_ = editor.Close()
					return nil, err
				}
				loadedHeaders[idx], loadedErrs[idx] = reader.PageHeader(ctx, selGlobal[idx])
			}
		} else {
			jobs := make(chan int, workers*2)
			var wg sync.WaitGroup
			for range workers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for idx := range jobs {
						if ctx.Err() != nil {
							loadedErrs[idx] = ctx.Err()
							continue
						}
						loadedHeaders[idx], loadedErrs[idx] = reader.PageHeader(ctx, selGlobal[idx])
					}
				}()
			}
			for _, idx := range missing {
				if ctx.Err() != nil {
					break
				}
				jobs <- idx
			}
			close(jobs)
			wg.Wait()
			if err := ctx.Err(); err != nil {
				_ = editor.Close()
				return nil, err
			}
		}
	}
	for i, ref := range selRefs {
		if err := ctx.Err(); err != nil {
			_ = editor.Close()
			return nil, err
		}
		w, h := ref.Width, ref.Height
		var contentBox, bleedBox xpsgo.Rect
		hasContent, hasBleed := false, false
		if loadedHeaders != nil && (ref.Width <= 0 || ref.Height <= 0) {
			imp.pageHeadersDone[i] = true
			header, herr := loadedHeaders[i], loadedErrs[i]
			if herr != nil {
				if ctx.Err() != nil {
					_ = editor.Close()
					return nil, ctx.Err()
				}
				if options.Strict {
					_ = editor.Close()
					return nil, fmt.Errorf("read XPS page %d header: %w", i+1, herr)
				}
				imp.addWarning(Diagnostic{Document: selDocs[i] + 1, Page: i + 1, Part: ref.Part, Element: "FixedPage", Message: herr.Error()})
			} else if header != nil {
				if header.Width > 0 {
					w = header.Width
				}
				if header.Height > 0 {
					h = header.Height
				}
				contentBox, hasContent = header.ContentBox, header.HasContentBox
				bleedBox, hasBleed = header.BleedBox, header.HasBleedBox
			}
		}
		if w <= 0 {
			w = 816
		}
		if h <= 0 {
			h = 1056
		}
		widthMM := w * codecxps.MMPerUnit
		heightMM := h * codecxps.MMPerUnit
		if _, err := editor.AddPage(widthMM, heightMM); err != nil {
			_ = editor.Close()
			return nil, err
		}
		if hasContent && contentBox.Width > 0 && contentBox.Height > 0 {
			editor.pages[i].Area.ContentBox = codecxps.FormatNumbers(contentBox.X*codecxps.MMPerUnit, contentBox.Y*codecxps.MMPerUnit, contentBox.Width*codecxps.MMPerUnit, contentBox.Height*codecxps.MMPerUnit)
		}
		if hasBleed && bleedBox.Width > 0 && bleedBox.Height > 0 {
			editor.pages[i].Area.BleedBox = codecxps.FormatNumbers(bleedBox.X*codecxps.MMPerUnit, bleedBox.Y*codecxps.MMPerUnit, bleedBox.Width*codecxps.MMPerUnit, bleedBox.Height*codecxps.MMPerUnit)
		}
		imp.pageIDs[i] = editor.pages[i].ID
		imp.pagePartIndex[ref.Part] = i
		if err := progress.report("pages", i+1, len(selRefs)); err != nil {
			_ = editor.Close()
			return nil, err
		}
	}
	if err := imp.importMetadata(ctx); err != nil {
		_ = editor.Close()
		return nil, fmt.Errorf("import XPS metadata: %w", err)
	}
	if err := imp.importOutlines(ctx); err != nil {
		_ = editor.Close()
		return nil, fmt.Errorf("import XPS outlines: %w", err)
	}
	return imp, nil
}

// newXPSDocumentImporter 为指定XPS固定文档初始化OFD编辑器、页面骨架、大纲与元数据
// 入参: ctx 取消Context, reader XPS阅读器, source 场景资源源, docIndex 目标文档索引, allDocs 是否保留全部文档, options 导入选项, renderer 渲染器配置, rasterDPI 光栅回退精度, progress 进度回调
// 返回: *xpsImporter 文档导入器, error 初始化错误
func newXPSDocumentImporter(ctx context.Context, reader *xpsgo.Reader, source xpsgo.SceneSource, docIndex int, allDocs bool, options ImportOptions, renderer *Renderer, rasterDPI float64, progress editorProgress) (*xpsImporter, error) {
	doc, err := reader.Document(docIndex)
	if err != nil {
		return nil, fmt.Errorf("read XPS document %d: %w", docIndex+1, err)
	}
	if len(doc.Pages) == 0 {
		return nil, fmt.Errorf("XPS document %d contains no pages", docIndex+1)
	}
	pageOffset := 0
	for i := range docIndex {
		prev, prevErr := reader.Document(i)
		if prevErr != nil {
			return nil, prevErr
		}
		pageOffset += len(prev.Pages)
	}
	editor := NewEditor()
	editor.runtime = options.Runtime
	editor.SetCompatibility(renderer.Compatibility())
	editor.SetRenderBackends(renderer.Backends())
	editor.fontDirs, editor.fontFS = renderer.FontSources()
	editor.fontSourcesCache = renderer.fontSourcesCache
	imp := &xpsImporter{
		runtime:         options.Runtime,
		ctx:             ctx,
		reader:          reader,
		source:          source,
		editor:          editor,
		renderer:        renderer,
		fontResources:   editor.backends.FontResources,
		fontBackend:     editor.backends.Fonts,
		format:          xpsFormatString(source.Format()),
		docIndex:        docIndex,
		allDocuments:    allDocs,
		pageOffset:      pageOffset,
		pageCount:       len(doc.Pages),
		pagePartIndex:   make(map[string]int, len(doc.Pages)),
		pageIDs:         make([]string, len(doc.Pages)),
		pageRefs:        doc.Pages,
		pageHeadersDone: make([]bool, len(doc.Pages)),
		rasterDPI:       rasterDPI,
		strict:          options.Strict,
		compression:     options.Compression,
		fonts:           make(map[string]*xpsImportedFont),
		fontByHash:      make(map[[32]byte]*xpsImportedFont),
		images:          make(map[string]string),
		imageByHash:     make(map[[32]byte]string),
		colorSpaces:     make(map[[32]byte]string),
		warningSeen:     make(map[Diagnostic]bool),
		report:          ImportReport{InputFormat: xpsFormatString(source.Format()), Documents: 1},
	}
	if err := progress.report("pages", 0, len(doc.Pages)); err != nil {
		_ = editor.Close()
		return nil, err
	}
	var missing []int
	for i, ref := range doc.Pages {
		if ref.Width <= 0 || ref.Height <= 0 {
			missing = append(missing, i)
		}
	}
	var loadedHeaders []*xpsgo.PageHeader
	var loadedErrs []error
	if len(missing) > 0 {
		loadedHeaders = make([]*xpsgo.PageHeader, len(doc.Pages))
		loadedErrs = make([]error, len(doc.Pages))
		workers := min(len(missing), conversionWorkers(ctx))
		if workers <= 1 {
			for _, idx := range missing {
				if err := ctx.Err(); err != nil {
					_ = editor.Close()
					return nil, err
				}
				loadedHeaders[idx], loadedErrs[idx] = reader.PageHeader(ctx, pageOffset+idx)
			}
		} else {
			jobs := make(chan int, workers*2)
			var wg sync.WaitGroup
			for range workers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for idx := range jobs {
						if ctx.Err() != nil {
							loadedErrs[idx] = ctx.Err()
							continue
						}
						loadedHeaders[idx], loadedErrs[idx] = reader.PageHeader(ctx, pageOffset+idx)
					}
				}()
			}
			for _, idx := range missing {
				if ctx.Err() != nil {
					break
				}
				jobs <- idx
			}
			close(jobs)
			wg.Wait()
			if err := ctx.Err(); err != nil {
				_ = editor.Close()
				return nil, err
			}
		}
	}
	for i, ref := range doc.Pages {
		if err := ctx.Err(); err != nil {
			_ = editor.Close()
			return nil, err
		}
		w, h := ref.Width, ref.Height
		var contentBox, bleedBox xpsgo.Rect
		hasContent, hasBleed := false, false
		if loadedHeaders != nil && (ref.Width <= 0 || ref.Height <= 0) {
			imp.pageHeadersDone[i] = true
			header, herr := loadedHeaders[i], loadedErrs[i]
			if herr != nil {
				if ctx.Err() != nil {
					_ = editor.Close()
					return nil, ctx.Err()
				}
				if options.Strict {
					_ = editor.Close()
					return nil, fmt.Errorf("read XPS page %d header: %w", i+1, herr)
				}
				imp.addWarning(Diagnostic{Document: docIndex + 1, Page: i + 1, Part: ref.Part, Element: "FixedPage", Message: herr.Error()})
			} else if header != nil {
				if header.Width > 0 {
					w = header.Width
				}
				if header.Height > 0 {
					h = header.Height
				}
				contentBox, hasContent = header.ContentBox, header.HasContentBox
				bleedBox, hasBleed = header.BleedBox, header.HasBleedBox
			}
		}
		if w <= 0 {
			w = 816
		}
		if h <= 0 {
			h = 1056
		}
		widthMM := w * codecxps.MMPerUnit
		heightMM := h * codecxps.MMPerUnit
		if _, err := editor.AddPage(widthMM, heightMM); err != nil {
			_ = editor.Close()
			return nil, err
		}
		if hasContent && contentBox.Width > 0 && contentBox.Height > 0 {
			editor.pages[i].Area.ContentBox = codecxps.FormatNumbers(contentBox.X*codecxps.MMPerUnit, contentBox.Y*codecxps.MMPerUnit, contentBox.Width*codecxps.MMPerUnit, contentBox.Height*codecxps.MMPerUnit)
		}
		if hasBleed && bleedBox.Width > 0 && bleedBox.Height > 0 {
			editor.pages[i].Area.BleedBox = codecxps.FormatNumbers(bleedBox.X*codecxps.MMPerUnit, bleedBox.Y*codecxps.MMPerUnit, bleedBox.Width*codecxps.MMPerUnit, bleedBox.Height*codecxps.MMPerUnit)
		}
		imp.pageIDs[i] = editor.pages[i].ID
		imp.pagePartIndex[ref.Part] = i
		if err := progress.report("pages", i+1, len(doc.Pages)); err != nil {
			_ = editor.Close()
			return nil, err
		}
	}
	if err := imp.importMetadata(ctx); err != nil {
		_ = editor.Close()
		return nil, fmt.Errorf("import XPS metadata: %w", err)
	}
	if err := imp.importOutlines(ctx); err != nil {
		_ = editor.Close()
		return nil, fmt.Errorf("import XPS outlines: %w", err)
	}
	return imp, nil
}

// Format 返回源文档方言标识xps或oxps
// 返回: string 文档方言
func (x *xpsImport) Format() string {
	if x.importer == nil {
		return ""
	}
	return x.importer.format
}

// DocumentCount 返回源包包含的固定文档数量
// 返回: int 文档数量
func (x *xpsImport) DocumentCount() int {
	if x.importer == nil || x.importer.reader == nil {
		return 0
	}
	return x.importer.reader.DocumentCount()
}

// PageCount 返回当前会话文档的页面总数
// 返回: int 页面总数
func (x *xpsImport) PageCount() int {
	return len(x.ready)
}

// Ready 返回指定页是否已转换完成
// 入参: index 零基页索引
// 返回: bool 页面是否就绪
func (x *xpsImport) Ready(index int) bool {
	return index >= 0 && index < len(x.ready) && x.ready[index]
}

// progressTotal 返回转换阶段进度报告的总页数，多文档全包模式下使用源包总页数避免阶段跳变
// 返回: int 总页数
func (x *xpsImport) progressTotal() int {
	total := len(x.ready)
	if x.importer != nil && x.importer.allDocuments && x.importer.reader != nil && x.importer.reader.PageCount() > total {
		total = x.importer.reader.PageCount()
	}
	return total
}

// SetEncryption 设置输出OFD文档的加密配置
// 入参: options 加密配置，nil取消加密
// 返回: error 配置错误
func (x *xpsImport) SetEncryption(options *EncryptionOptions) error {
	if x.importer == nil {
		return fmt.Errorf("XPS import is closed")
	}
	if x.finished || x.importer.editor == nil {
		return fmt.Errorf("XPS import is finished")
	}
	if err := x.importer.editor.SetEncryption(options); err != nil {
		return err
	}
	if x.encryptionOptions != nil {
		clear(x.encryptionOptions.Password)
	}
	x.encryptionOptions = cloneEncryptionOptions(options)
	return nil
}

// ConvertPage 转换指定索引的页面，已就绪页面不重复转换
// 入参: ctx 取消Context, index 零基页索引
// 返回: error 转换或取消错误
func (x *xpsImport) ConvertPage(ctx context.Context, index int) (err error) {
	if x.importer == nil {
		return fmt.Errorf("XPS import is closed")
	}
	if x.finished || x.importer.editor == nil {
		return fmt.Errorf("XPS import is finished")
	}
	if x.err != nil {
		return x.err
	}
	if index < 0 || index >= len(x.ready) {
		return fmt.Errorf("invalid page index: %d", index)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if x.ready[index] {
		return nil
	}
	imp := x.importer
	savedPage := cloneEditorData(imp.editor.pages[index])
	imp.warningMu.Lock()
	savedReport := imp.report
	savedReport.Warnings = slices.Clone(imp.report.Warnings)
	savedWarnings := maps.Clone(imp.warningSeen)
	imp.warningMu.Unlock()
	defer func() {
		if err == nil {
			return
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			imp.editor.pages[index] = savedPage
			imp.editor.previewPages = nil
			imp.warningMu.Lock()
			imp.report = savedReport
			imp.warningSeen = savedWarnings
			imp.warningMu.Unlock()
			x.ready[index] = false
			return
		}
		x.err = err
	}()
	ctx = imp.runtime.context(ctx)
	imp.setContext(ctx)
	if err := imp.convertReaderPage(ctx, index); err != nil {
		return fmt.Errorf("import XPS page %d: %w", index+1, err)
	}
	imp.report.Pages++
	if err := editorProgress(x.options.OnProgress).withContext(ctx).report("convert", imp.report.Pages, x.progressTotal()); err != nil {
		return err
	}
	x.ready[index] = true
	return nil
}

// Reader 创建包含指定页的独立阅读快照，index小于0时仅返回文档骨架
// 入参: ctx 取消Context, index 零基页索引或负值
// 返回: *Reader 阅读器快照, error 转换或构建错误
func (x *xpsImport) Reader(ctx context.Context, index int) (*Reader, error) {
	if x.importer == nil {
		return nil, fmt.Errorf("XPS import is closed")
	}
	if x.finished || x.importer.editor == nil {
		return nil, fmt.Errorf("XPS import is finished")
	}
	if x.err != nil {
		return nil, x.err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if index >= 0 {
		if err := x.ConvertPage(ctx, index); err != nil {
			return nil, err
		}
	}
	if x.live == nil {
		skeleton, err := x.importer.editor.skeletonReader(ctx)
		if err != nil {
			return nil, err
		}
		next := &pdfLiveReader{}
		next.bind(skeleton)
		x.syncMu.Lock()
		x.live = next
		x.syncMu.Unlock()
	}
	if err := x.live.sync(ctx, x.importer.editor, index); err != nil {
		return nil, err
	}
	return x.live.snapshot(index), nil
}

// SyncReader 按页增量同步已转换页面与新增资源到常驻阅读器
// 入参: ctx 取消Context, target 常驻阅读器, index 零基页索引或负值
// 返回: error 转换或同步错误
func (x *xpsImport) SyncReader(ctx context.Context, target *Reader, index int) error {
	if x.importer == nil {
		return fmt.Errorf("XPS import is closed")
	}
	if x.finished || x.importer.editor == nil {
		return fmt.Errorf("XPS import is finished")
	}
	if x.err != nil {
		return x.err
	}
	if target == nil || target.doc == nil {
		return fmt.Errorf("target reader is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if index >= 0 {
		if index >= len(target.doc.Pages.Page) {
			return fmt.Errorf("invalid page index: %d", index)
		}
		if err := x.ConvertPage(ctx, index); err != nil {
			return err
		}
	}
	if x.targetSync == nil || x.targetSync.reader != target {
		next := &pdfLiveReader{}
		next.bind(target)
		x.syncMu.Lock()
		x.targetSync = next
		x.syncMu.Unlock()
	}
	return x.targetSync.sync(ctx, x.importer.editor, index)
}

// PageSynced 返回指定页是否已增量同步至目标常驻阅读器
// 入参: target 常驻阅读器, index 零基页索引
// 返回: bool 是否已同步
func (x *xpsImport) PageSynced(target *Reader, index int) bool {
	if target == nil || target.doc == nil || index < 0 || index >= len(target.doc.Pages.Page) {
		return false
	}
	x.syncMu.RLock()
	targetSync := x.targetSync
	x.syncMu.RUnlock()
	if targetSync != nil {
		if matched, synced := targetSync.pageSynced(target, index); matched {
			return synced
		}
	}
	return target.pageReady != nil && target.pageReady[target.doc.Pages.Page[index].ID]
}

// PageText 转换指定页面并提取页面文字
// 入参: ctx 取消Context, index 零基页索引, renderer 渲染器，nil时沿用导入配置
// 返回: *PageText 页面文字, error 转换或提取错误
func (x *xpsImport) PageText(ctx context.Context, index int, renderer *Renderer) (*PageText, error) {
	if x.importer == nil {
		return nil, fmt.Errorf("XPS import is closed")
	}
	if x.finished || x.importer.editor == nil {
		return nil, fmt.Errorf("XPS import is finished")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := x.ConvertPage(ctx, index); err != nil {
		return nil, err
	}
	if x.live == nil {
		skeleton, err := x.importer.editor.skeletonReader(ctx)
		if err != nil {
			return nil, err
		}
		next := &pdfLiveReader{}
		next.bind(skeleton)
		x.syncMu.Lock()
		x.live = next
		x.syncMu.Unlock()
	}
	if err := x.live.sync(ctx, x.importer.editor, index); err != nil {
		return nil, err
	}
	if renderer == nil {
		renderer = x.importer.renderer
	}
	targetRenderer := renderer.childRenderer(x.live.reader)
	return targetRenderer.PageTextContext(ctx, &x.importer.editor.pages[index])
}

// Step 渐进推进单步XPS转换：优先完成第0文档剩余页，随后按子文档单页及合并分片推进第2..N个文档
// 入参: ctx 取消Context
// 返回: bool 全部页面及多文档子文档是否均已就绪, error 转换或取消错误
func (x *xpsImport) Step(ctx context.Context) (bool, error) {
	if x.importer == nil {
		return false, fmt.Errorf("XPS import is closed")
	}
	if x.finished || x.importer.editor == nil {
		return false, fmt.Errorf("XPS import is finished")
	}
	if x.err != nil {
		return false, x.err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	for i := range x.ready {
		if !x.ready[i] {
			if err := x.ConvertPage(ctx, i); err != nil {
				return false, err
			}
			for j := i + 1; j < len(x.ready); j++ {
				if !x.ready[j] {
					return false, nil
				}
			}
			return !x.hasRemainingDocuments(), nil
		}
	}
	if !x.hasRemainingDocuments() {
		return true, nil
	}
	return x.stepRemainingDocuments(ctx)
}

// Finish 转换全部剩余页面并在多文档模式下合并全部固定文档，返回独立编辑文档与报告
// 入参: ctx 取消Context
// 返回: *Editor 独立编辑文档, ImportReport 导入报告, error 转换错误
func (x *xpsImport) Finish(ctx context.Context) (*Editor, ImportReport, error) {
	if x.importer == nil {
		return nil, ImportReport{}, fmt.Errorf("XPS import is closed")
	}
	if x.finished || x.importer.editor == nil {
		return nil, ImportReport{}, fmt.Errorf("XPS import is finished")
	}
	if x.err != nil {
		return nil, ImportReport{}, x.err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, ImportReport{}, err
	}
	var pending []int
	for i := range x.ready {
		if !x.ready[i] {
			pending = append(pending, i)
		}
	}
	if len(pending) > 0 {
		imp := x.importer
		runCtx := imp.runtime.context(ctx)
		imp.setContext(runCtx)
		if len(pending) >= 2 && conversionWorkers(runCtx) > 1 {
			progress := editorProgress(x.options.OnProgress).withContext(runCtx)
			total := x.progressTotal()
			err := imp.convertPagesParallel(runCtx, pending, func(localPage int) error {
				imp.report.Pages++
				x.ready[localPage] = true
				return progress.report("convert", imp.report.Pages, total)
			})
			if err != nil {
				if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
					x.err = err
				}
				return nil, ImportReport{}, err
			}
		} else {
			for _, i := range pending {
				if err := x.ConvertPage(ctx, i); err != nil {
					return nil, ImportReport{}, err
				}
			}
		}
	}
	if x.importer.allDocuments && x.importer.reader.DocumentCount() > 1 {
		if err := x.appendRemainingDocuments(ctx); err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				x.err = err
			}
			return nil, ImportReport{}, err
		}
	}
	editor := x.importer.editor
	x.docID = editor.Info.DocID
	x.finished = true
	x.importer.editor = nil
	return editor, x.importer.report, nil
}

// Reset 放弃已转换内容并重建导入会话，保留文档标识与加密配置
// 入参: ctx 取消Context
// 返回: error 重建错误
func (x *xpsImport) Reset(ctx context.Context) error {
	if x.importer == nil {
		return fmt.Errorf("XPS import is closed")
	}
	next, err := newXPSImport(ctx, x.input, x.options)
	if err != nil {
		return err
	}
	next.docID = x.docID
	next.importer.editor.Info.DocID = x.docID
	if x.encryptionOptions != nil {
		if err := next.SetEncryption(x.encryptionOptions); err != nil {
			_ = next.Close()
			return err
		}
	}
	_ = x.Close()
	*x = *next
	return nil
}

// Close 释放XPS阅读器、增量快照及未交付的编辑器资源，不关闭调用方的输入源
// 返回: error 关闭错误
func (x *xpsImport) Close() error {
	if x == nil || x.importer == nil {
		return nil
	}
	x.syncMu.Lock()
	live := x.live
	x.live = nil
	x.targetSync = nil
	x.syncMu.Unlock()
	if live != nil && live.reader != nil {
		_ = live.reader.Close()
	}
	if x.activeSubDoc != nil && x.activeSubDoc.editor != nil {
		_ = x.activeSubDoc.editor.Close()
		x.activeSubDoc = nil
		x.activeSubPageIdx = 0
	}
	if !x.finished && x.importer.editor != nil {
		_ = x.importer.editor.Close()
	}
	var err error
	if x.importer.reader != nil {
		err = x.importer.reader.Close()
	}
	x.importer = nil
	x.input = nil
	if x.encryptionOptions != nil {
		clear(x.encryptionOptions.Password)
		x.encryptionOptions = nil
	}
	clear(x.options.Password)
	x.options = ImportOptions{}
	x.ready = nil
	return err
}

// xpsContextError 判断错误或Context状态是否属于取消或超时
// 入参: ctx 取消Context, err 返回错误
// 返回: bool 是否为取消或超时错误
func xpsContextError(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (ctx != nil && ctx.Err() != nil)
}

// closeActiveSubDocument 释放并清空当前活动子文档导入器状态
func (x *xpsImport) closeActiveSubDocument() {
	if x.activeSubDoc != nil && x.activeSubDoc.editor != nil {
		_ = x.activeSubDoc.editor.Close()
	}
	x.activeSubDoc = nil
	x.activeSubPageIdx = 0
}

// startActiveSubDocument 为指定子文档索引初始化活动子文档导入器
// 入参: runCtx 取消Context, docIdx 零基固定文档索引
// 返回: error 初始化错误
func (x *xpsImport) startActiveSubDocument(runCtx context.Context, docIdx int) error {
	imp := x.importer
	subOpts := x.options
	subOpts.DocumentIndex = docIdx
	subOpts.ExtractDocument = true
	subImp, err := newXPSDocumentImporter(runCtx, imp.reader, imp.source, docIdx, false, subOpts, imp.renderer, imp.rasterDPI, editorProgress(nil))
	if err != nil {
		return err
	}
	x.activeSubDoc = subImp
	x.activeSubDocIdx = docIdx
	x.activeSubPageIdx = 0
	return nil
}

// rollbackActiveSubPage 在取消或超时时恢复子文档单页转换前的页面、报告与告警状态
// 入参: subImp 子文档导入器, pageIdx 零基页码, savedPage 原页面快照, savedReport 原报告快照, savedWarnings 原告警去重集合
func rollbackActiveSubPage(subImp *xpsImporter, pageIdx int, savedPage PageContent, savedReport ImportReport, savedWarnings map[Diagnostic]bool) {
	subImp.editor.pages[pageIdx] = savedPage
	subImp.editor.previewPages = nil
	subImp.warningMu.Lock()
	subImp.report = savedReport
	subImp.warningSeen = savedWarnings
	subImp.warningMu.Unlock()
}

// hasRemainingDocuments 判断多文档XPS是否尚有未并入主编辑器的第2..N个固定文档
// 返回: bool 是否还有待转换或待合并的固定文档
func (x *xpsImport) hasRemainingDocuments() bool {
	if x.importer == nil || !x.importer.allDocuments || x.importer.reader == nil {
		return false
	}
	totalDocs := x.importer.reader.DocumentCount()
	return totalDocs > 1 && (x.activeSubDoc != nil || max(1, x.nextDocIndex) < totalDocs)
}

// stepRemainingDocuments 以子文档单页和独立文档合并为粒度分片推进多文档XPS转换，避免长时间持锁阻塞
// 入参: ctx 取消Context
// 返回: bool 全部剩余固定文档是否已完成合并, error 转换或合并错误
func (x *xpsImport) stepRemainingDocuments(ctx context.Context) (bool, error) {
	imp := x.importer
	runCtx := imp.runtime.context(ctx)
	imp.setContext(runCtx)
	totalDocs := imp.reader.DocumentCount()
	totalPages := imp.reader.PageCount()
	progress := editorProgress(x.options.OnProgress).withContext(runCtx)
	if x.activeSubDoc == nil {
		docIdx := max(1, x.nextDocIndex)
		if docIdx >= totalDocs {
			return true, nil
		}
		if err := runCtx.Err(); err != nil {
			return false, err
		}
		if err := x.startActiveSubDocument(runCtx, docIdx); err != nil {
			if !xpsContextError(ctx, err) {
				x.err = err
			}
			return false, err
		}
	}
	subImp := x.activeSubDoc
	subImp.setContext(runCtx)
	if x.activeSubPageIdx < subImp.pageCount {
		pageIdx := x.activeSubPageIdx
		savedPage := cloneEditorData(subImp.editor.pages[pageIdx])
		subImp.warningMu.Lock()
		savedReport := subImp.report
		savedReport.Warnings = slices.Clone(subImp.report.Warnings)
		savedWarnings := maps.Clone(subImp.warningSeen)
		subImp.warningMu.Unlock()
		if err := subImp.convertReaderPage(runCtx, pageIdx); err != nil {
			if xpsContextError(ctx, err) {
				rollbackActiveSubPage(subImp, pageIdx, savedPage, savedReport, savedWarnings)
				return false, err
			}
			docNum := x.activeSubDocIdx + 1
			x.closeActiveSubDocument()
			wrapped := fmt.Errorf("import XPS document %d: %w", docNum, err)
			x.err = wrapped
			return false, wrapped
		}
		subImp.report.Pages++
		if err := progress.report("convert", imp.report.Pages+subImp.report.Pages, totalPages); err != nil {
			if xpsContextError(ctx, err) {
				rollbackActiveSubPage(subImp, pageIdx, savedPage, savedReport, savedWarnings)
				return false, err
			}
			x.closeActiveSubDocument()
			x.err = err
			return false, err
		}
		x.activeSubPageIdx++
		return false, nil
	}
	if err := x.mergeActiveSubDocument(runCtx); err != nil {
		if !xpsContextError(ctx, err) {
			x.err = err
		}
		return false, err
	}
	return !x.hasRemainingDocuments(), nil
}

// mergeActiveSubDocument 将已完成页面转换的当前活动子文档合并至主编辑器并恢复第0文档选中态
// 入参: ctx 取消Context
// 返回: error 导出或合并错误
func (x *xpsImport) mergeActiveSubDocument(ctx context.Context) error {
	imp := x.importer
	subImp := x.activeSubDoc
	docIdx := x.activeSubDocIdx
	if subImp == nil {
		return nil
	}
	defer func() {
		if imp.editor != nil && imp.editor.DocumentIndex() != 0 {
			_ = imp.editor.SelectDocumentContext(context.Background(), 0)
		}
	}()
	subReader, err := subImp.editor.Reader(ctx)
	if err != nil {
		if !xpsContextError(ctx, err) {
			x.closeActiveSubDocument()
		}
		return err
	}
	_, importErr := imp.editor.ImportDocumentsContext(ctx, subReader, []int{0}, imp.editor.DocumentCount(), DocumentImportOptions{})
	_ = subReader.Close()
	if importErr != nil {
		if !xpsContextError(ctx, importErr) {
			x.closeActiveSubDocument()
		}
		return importErr
	}
	x.closeActiveSubDocument()
	imp.report.Documents++
	imp.report.Pages += subImp.report.Pages
	imp.report.TextObjects += subImp.report.TextObjects
	imp.report.PathObjects += subImp.report.PathObjects
	imp.report.ImageObjects += subImp.report.ImageObjects
	imp.report.Links += subImp.report.Links
	for _, w := range subImp.report.Warnings {
		imp.addWarning(w)
	}
	x.nextDocIndex = docIdx + 1
	if imp.editor.DocumentIndex() != 0 {
		_ = imp.editor.SelectDocumentContext(context.Background(), 0)
	}
	return nil
}

// appendRemainingDocuments 将多文档XPS中第2至末尾固定文档合并为目标编辑器的多个OFD文档节点
// 入参: ctx 取消Context
// 返回: error 转换或合并错误
func (x *xpsImport) appendRemainingDocuments(ctx context.Context) error {
	imp := x.importer
	runCtx := imp.runtime.context(ctx)
	imp.setContext(runCtx)
	totalDocs := imp.reader.DocumentCount()
	totalPages := imp.reader.PageCount()
	progress := editorProgress(x.options.OnProgress).withContext(runCtx)
	for x.activeSubDoc != nil || max(1, x.nextDocIndex) < totalDocs {
		if x.activeSubDoc == nil {
			if err := runCtx.Err(); err != nil {
				return err
			}
			if err := x.startActiveSubDocument(runCtx, max(1, x.nextDocIndex)); err != nil {
				return err
			}
		}
		subImp := x.activeSubDoc
		subImp.setContext(runCtx)
		if x.activeSubPageIdx < subImp.pageCount {
			subPending := make([]int, 0, subImp.pageCount-x.activeSubPageIdx)
			for i := x.activeSubPageIdx; i < subImp.pageCount; i++ {
				subPending = append(subPending, i)
			}
			if err := subImp.convertPagesParallel(runCtx, subPending, func(localPage int) error {
				subImp.report.Pages++
				x.activeSubPageIdx = localPage + 1
				return progress.report("convert", imp.report.Pages+subImp.report.Pages, totalPages)
			}); err != nil {
				if xpsContextError(ctx, err) {
					return err
				}
				docNum := x.activeSubDocIdx + 1
				x.closeActiveSubDocument()
				return fmt.Errorf("import XPS document %d: %w", docNum, err)
			}
		}
		if err := x.mergeActiveSubDocument(runCtx); err != nil {
			return err
		}
	}
	if imp.editor.DocumentIndex() != 0 {
		_ = imp.editor.SelectDocumentContext(context.Background(), 0)
	}
	return nil
}

// addWarning 去重记录XPS导入诊断告警
// 入参: diag 诊断条目
func (p *xpsImporter) addWarning(diag Diagnostic) {
	if diag.Message == "" {
		return
	}
	p.warningMu.Lock()
	defer p.warningMu.Unlock()
	if p.warningSeen[diag] {
		return
	}
	p.warningSeen[diag] = true
	p.report.Warnings = append(p.report.Warnings, diag)
}

// applyPageHeader 按页面根元素元数据回填OFD页面物理框、内容框与出血框
// 入参: ctx 取消Context, localPage 零基文档内页序号, header 已读取的页面头, herr 读取错误
// 返回: error 严格模式或取消错误
func (p *xpsImporter) applyPageHeader(ctx context.Context, localPage int, header *xpsgo.PageHeader, herr error) error {
	if localPage < 0 || localPage >= len(p.editor.pages) {
		return nil
	}
	if localPage < len(p.pageHeadersDone) {
		p.pageHeadersDone[localPage] = true
	}
	if herr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if p.strict {
			return fmt.Errorf("read XPS page %d header: %w", localPage+1, herr)
		}
		part := ""
		if localPage < len(p.pageRefs) {
			part = p.pageRefs[localPage].Part
		}
		p.addWarning(Diagnostic{Document: p.pageDocIndex(localPage) + 1, Page: localPage + 1, Part: part, Element: "FixedPage", Message: herr.Error()})
		return nil
	}
	if header == nil {
		return nil
	}
	if header.Width > 0 && header.Height > 0 {
		widthMM := header.Width * codecxps.MMPerUnit
		heightMM := header.Height * codecxps.MMPerUnit
		p.editor.pages[localPage].Area.PhysicalBox = fmt.Sprintf("0 0 %s %s", ofdNumber(widthMM), ofdNumber(heightMM))
	}
	if header.HasContentBox && header.ContentBox.Width > 0 && header.ContentBox.Height > 0 {
		p.editor.pages[localPage].Area.ContentBox = codecxps.FormatNumbers(header.ContentBox.X*codecxps.MMPerUnit, header.ContentBox.Y*codecxps.MMPerUnit, header.ContentBox.Width*codecxps.MMPerUnit, header.ContentBox.Height*codecxps.MMPerUnit)
	}
	if header.HasBleedBox && header.BleedBox.Width > 0 && header.BleedBox.Height > 0 {
		p.editor.pages[localPage].Area.BleedBox = codecxps.FormatNumbers(header.BleedBox.X*codecxps.MMPerUnit, header.BleedBox.Y*codecxps.MMPerUnit, header.BleedBox.Width*codecxps.MMPerUnit, header.BleedBox.Height*codecxps.MMPerUnit)
	}
	return nil
}

// convertReaderPage 遍历并转换随机阅读器中的单页到编辑器对应页
// 入参: ctx 取消Context, localPage 零基文档内页序号
// 返回: error 遍历或提交错误
func (p *xpsImporter) convertReaderPage(ctx context.Context, localPage int) error {
	globalPage := p.globalPageIndex(localPage)
	conv := &xpsSceneConverter{
		importer:  p,
		ctx:       ctx,
		pageIndex: localPage,
		objects:   make([]GraphicObject, 0, 128),
		scratch:   &xpsTextScratch{},
	}
	visitor := conv.visitor()
	walkOpts := &xpsgo.WalkOptions{
		ExpandVisualBrush:      true,
		ExpandTiledVisualBrush: false,
		ResolveGlyphOutlines:   false,
		IncludeInvisible:       true,
		RenderFallbackDPI:      p.rasterDPI,
	}
	if err := p.reader.Walk(ctx, globalPage, visitor, walkOpts); err != nil {
		return err
	}
	if localPage >= 0 && localPage < len(p.pageHeadersDone) && !p.pageHeadersDone[localPage] {
		header := conv.capturedPageHeader()
		var herr error
		if header == nil {
			header, herr = p.reader.PageHeader(ctx, globalPage)
		}
		if err := p.applyPageHeader(ctx, localPage, header, herr); err != nil {
			return err
		}
	}
	return conv.commit()
}

// xpsRectToBox 根据对象边界生成标准化Box，过滤非法或退化值
// 入参: r 毫米矩形
// 返回: Box 标准化外接框
func xpsRectToBox(r xpsgo.Rect) Box {
	w, h := r.Width, r.Height
	if w < 1e-6 {
		w = 1e-6
	}
	if h < 1e-6 {
		h = 1e-6
	}
	return Box{X: r.X, Y: r.Y, W: w, H: h}
}
