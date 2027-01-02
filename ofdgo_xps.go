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
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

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
	transferred       bool
}

// xpsImportedFont 缓存单个已拆包并注册至编辑器的字体资源与度量
type xpsImportedFont struct {
	id         string
	metrics    FontMetrics
	fast       *xpsFontFastMetrics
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

// xpsImageCacheKey 以值类型复合键索引XPS图像部件与可选ICC配置部件，消除字符串拼接堆分配
type xpsImageCacheKey struct {
	imagePart   string
	profilePart string
}

// xpsProfileCacheKey 按基准部件、ICC配置URI与颜色空间模型缓存已注册的颜色空间ID
type xpsProfileCacheKey struct {
	basePart   string
	profileURI string
	model      string
}

// xpsImporter 保存单次XPS或OpenXPS导入会话的源、编辑器、缓存与统计状态
type xpsImporter struct {
	runtime            *Runtime
	ctx                context.Context
	inputReader        *xpsImportInput
	reader             *xpsgo.Reader
	source             xpsgo.SceneSource
	colorResolver      *xpsgo.ColorResolver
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
	pagePartLower      map[string]int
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
	images             map[xpsImageCacheKey]string
	imageByHash        map[[32]byte]string
	colorSpaces        map[[32]byte]string
	iccProfileCS       map[xpsProfileCacheKey]string
	report             ImportReport
	warningMu          sync.Mutex
	warningSeen        map[Diagnostic]bool
	stage              *xpsPageStage
	hub                *xpsSharedResHub
	shared             *xpsSharedParseCache
	workerFonts        map[string]*xpsCachedFont
	trackFontUsage     bool
	serialScratch      xpsTextScratch
	serialClipCache    map[xpsClipCacheKey]xpsClipCacheEntry
	serialGlyphBounds  map[xpsImportGlyphBoundsKey]xpsUnitBox
}

// xpsImportInput 为渐进XPS读取器提供可随操作动态切换的取消Context封装
type xpsImportInput struct {
	mu    sync.RWMutex
	ctx   context.Context
	input *Input
}

// xpsOutlineNode 暂存选页裁剪阶段的XPS目录层级节点
type xpsOutlineNode struct {
	level      int32
	title      string
	hadTarget  bool
	targetPage int
	actions    []Action
	children   []*xpsOutlineNode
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
	editor.setBackendState(renderer.backendState)
	editor.fontDirs, editor.fontFS = renderer.FontSources()
	editor.fontSourcesCache = renderer.fontSourcesCache
	imp := &xpsImporter{
		runtime:         options.Runtime,
		ctx:             ctx,
		reader:          reader,
		source:          source,
		editor:          editor,
		renderer:        renderer,
		fontResources:   editor.backendState.fontResource(),
		fontBackend:     editor.backendState.font(),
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
		pagePartLower:   make(map[string]int, len(selRefs)),
		pageIDs:         make([]string, len(selRefs)),
		pageRefs:        selRefs,
		pageHeadersDone: make([]bool, len(selRefs)),
		rasterDPI:       rasterDPI,
		strict:          options.Strict,
		compression:     options.Compression,
		fonts:           make(map[string]*xpsImportedFont),
		fontByHash:      make(map[[32]byte]*xpsImportedFont),
		images:          make(map[xpsImageCacheKey]string),
		imageByHash:     make(map[[32]byte]string),
		colorSpaces:     make(map[[32]byte]string),
		iccProfileCS:    make(map[xpsProfileCacheKey]string),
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
		imp.pagePartLower[strings.ToLower(cleanXPSPartPath(ref.Part))] = i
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
	editor.enablePrecollectedFontUsage()
	imp.trackFontUsage = true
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
	editor.setBackendState(renderer.backendState)
	editor.fontDirs, editor.fontFS = renderer.FontSources()
	editor.fontSourcesCache = renderer.fontSourcesCache
	imp := &xpsImporter{
		runtime:         options.Runtime,
		ctx:             ctx,
		reader:          reader,
		source:          source,
		editor:          editor,
		renderer:        renderer,
		fontResources:   editor.backendState.fontResource(),
		fontBackend:     editor.backendState.font(),
		format:          xpsFormatString(source.Format()),
		docIndex:        docIndex,
		allDocuments:    allDocs,
		pageOffset:      pageOffset,
		pageCount:       len(doc.Pages),
		pagePartIndex:   make(map[string]int, len(doc.Pages)),
		pagePartLower:   make(map[string]int, len(doc.Pages)),
		pageIDs:         make([]string, len(doc.Pages)),
		pageRefs:        doc.Pages,
		pageHeadersDone: make([]bool, len(doc.Pages)),
		rasterDPI:       rasterDPI,
		strict:          options.Strict,
		compression:     options.Compression,
		fonts:           make(map[string]*xpsImportedFont),
		fontByHash:      make(map[[32]byte]*xpsImportedFont),
		images:          make(map[xpsImageCacheKey]string),
		imageByHash:     make(map[[32]byte]string),
		colorSpaces:     make(map[[32]byte]string),
		iccProfileCS:    make(map[xpsProfileCacheKey]string),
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
		imp.pagePartLower[strings.ToLower(cleanXPSPartPath(ref.Part))] = i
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
	editor.enablePrecollectedFontUsage()
	imp.trackFontUsage = true
	return imp, nil
}

// xpsContextError 判断错误或Context状态是否属于取消或超时
// 入参: ctx 取消Context, err 返回错误
// 返回: bool 是否为取消或超时错误
func xpsContextError(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (ctx != nil && ctx.Err() != nil)
}

// rollbackActiveSubPage 在取消或超时时恢复子文档单页转换前的页面、报告与告警状态，截断尾部告警免全量拷贝
// 入参: subImp 子文档导入器, pageIdx 零基页码, savedPage 原页面快照, savedHeaderDone 原页头完成标志, savedReport 原报告统计快照, savedWarnLen 原告警条数
func rollbackActiveSubPage(subImp *xpsImporter, pageIdx int, savedPage PageContent, savedHeaderDone bool, savedReport ImportReport, savedWarnLen int) {
	subImp.editor.pages[pageIdx] = savedPage
	subImp.editor.previewPages = nil
	subImp.editor.precollectedFontValid = false
	if pageIdx < len(subImp.pageHeadersDone) {
		subImp.pageHeadersDone[pageIdx] = savedHeaderDone
	}
	subImp.rollbackReportWarnings(savedReport, savedWarnLen)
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

// applyXPSCoreProperties 将CoreProperties字段映射到OFD DocInfo，日期与PDF导入一致仅保留日精度，缺失时清空
// 入参: info 目标文档信息, props 源核心属性，nil表示无核心属性
func applyXPSCoreProperties(info *DocInfo, props *xpsgo.CoreProperties) {
	if props == nil {
		props = &xpsgo.CoreProperties{}
	}
	if props.Title != nil && *props.Title != "" {
		info.Title = *props.Title
	}
	if props.Creator != nil && *props.Creator != "" {
		info.Author = *props.Creator
	}
	if props.Subject != nil && *props.Subject != "" {
		info.Subject = *props.Subject
	}
	if props.Description != nil && *props.Description != "" {
		info.Abstract = *props.Description
	}
	if props.Category != nil && *props.Category != "" {
		info.DocUsage = *props.Category
	}
	info.CreationDate, info.ModDate = "", ""
	if props.Created != nil {
		info.CreationDate = xpsCoreDate(*props.Created)
	}
	if props.Modified != nil {
		info.ModDate = xpsCoreDate(*props.Modified)
	}
	var keywords []string
	if len(props.KeywordValues) > 0 {
		for _, kw := range props.KeywordValues {
			if v := strings.TrimSpace(kw.Value); v != "" {
				keywords = append(keywords, v)
			}
		}
	} else if props.Keywords != nil && *props.Keywords != "" {
		for _, part := range strings.FieldsFunc(*props.Keywords, func(r rune) bool { return r == ',' || r == ';' || r == '；' || r == '，' }) {
			if v := strings.TrimSpace(part); v != "" {
				keywords = append(keywords, v)
			}
		}
	}
	if len(keywords) > 0 {
		info.Keywords = keywords
	}
}

// xpsCoreDate 将W3CDTF日期时间按声明时区转换为OFD日期，缺少日精度或格式无效时返回空
// 入参: value W3CDTF日期时间
// 返回: string OFD日期
func xpsCoreDate(value string) string {
	text := strings.TrimSpace(value)
	if text == "" || strings.Contains(text, ",") {
		return ""
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04Z07:00", "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02"} {
		date, err := time.Parse(layout, text)
		if err != nil {
			continue
		}
		if strings.Contains(layout, "Z07:00") && !strings.HasSuffix(text, "Z") && !strings.HasSuffix(text, "z") {
			zone := text[len(text)-6:]
			if zone[1:3] > "23" || zone[4:] > "59" {
				return ""
			}
		}
		if len(text) < 10 || date.Year() <= 0 {
			return ""
		}
		return date.Format("2006-01-02")
	}
	return ""
}

// pruneXPSOutlineNodes 自底向上剪枝指向未选页且无有效子节点的XPS目录条目
// 入参: nodes 同级目录节点切片
// 返回: []*xpsOutlineNode 过滤后的节点切片
func pruneXPSOutlineNodes(nodes []*xpsOutlineNode) []*xpsOutlineNode {
	kept := nodes[:0]
	for _, node := range nodes {
		node.children = pruneXPSOutlineNodes(node.children)
		if len(node.actions) > 0 || !node.hadTarget || len(node.children) > 0 {
			kept = append(kept, node)
		}
	}
	return kept
}

// cleanXPSPartPath 将XPS包内部件路径规范化为以斜杠开头的清理路径
// 入参: part 原始部件路径
// 返回: string 规范化路径
func cleanXPSPartPath(part string) string {
	cleaned := path.Clean(part)
	if cleaned == "." || cleaned == "" {
		return "/"
	}
	if !strings.HasPrefix(cleaned, "/") {
		return "/" + cleaned
	}
	return cleaned
}

// resolveXPSPartURI 将相对或绝对XPS包内路径按基准部件规范化为绝对部件路径
// 入参: basePart 基准部件路径, rawPath 目标部件路径
// 返回: string 规范化包内绝对路径, bool 是否可确定解析
func resolveXPSPartURI(basePart, rawPath string) (string, bool) {
	if rawPath == "" {
		if basePart == "" {
			return "", false
		}
		return cleanXPSPartPath(basePart), true
	}
	if strings.HasPrefix(rawPath, "/") {
		return cleanXPSPartPath(rawPath), true
	}
	if basePart == "" {
		return "", false
	}
	return cleanXPSPartPath(path.Join(path.Dir(cleanXPSPartPath(basePart)), rawPath)), true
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

// rollbackReportWarnings 按已提交告警长度O(新增告警数)原地回滚报告计数与告警去重表，消除逐页O(P×W)克隆
// 入参: savedReport 已提交的统计字段快照, savedWarnLen 已提交的告警条数
func (p *xpsImporter) rollbackReportWarnings(savedReport ImportReport, savedWarnLen int) {
	p.warningMu.Lock()
	if savedWarnLen < len(p.report.Warnings) {
		for _, w := range p.report.Warnings[savedWarnLen:] {
			delete(p.warningSeen, w)
		}
		clear(p.report.Warnings[savedWarnLen:])
		savedReport.Warnings = p.report.Warnings[:savedWarnLen]
	} else {
		savedReport.Warnings = p.report.Warnings
	}
	p.report = savedReport
	p.warningMu.Unlock()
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

// editorPageIndex 将XPS文档内页序号映射到当前编辑器页面切片中的实时下标，已删除页返回-1
// 入参: localPage XPS文档内零基页序号
// 返回: int 编辑器实时下标，未找到时返回-1
func (p *xpsImporter) editorPageIndex(localPage int) int {
	if p == nil || p.editor == nil || localPage < 0 {
		return -1
	}
	if localPage < len(p.pageIDs) {
		targetID := p.pageIDs[localPage]
		if targetID != "" {
			if localPage < len(p.editor.pages) && p.editor.pages[localPage].ID == targetID {
				return localPage
			}
			for i := range p.editor.pages {
				if p.editor.pages[i].ID == targetID {
					return i
				}
			}
			return -1
		}
	}
	if localPage < len(p.editor.pages) {
		return localPage
	}
	return -1
}

// applyPageHeader 按页面根元素元数据回填OFD页面物理框、内容框与出血框
// 入参: ctx 取消Context, localPage 零基文档内页序号, header 已读取的页面头, herr 读取错误
// 返回: error 严格模式或取消错误
func (p *xpsImporter) applyPageHeader(ctx context.Context, localPage int, header *xpsgo.PageHeader, herr error) error {
	targetIdx := p.editorPageIndex(localPage)
	if targetIdx < 0 {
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
		p.editor.pages[targetIdx].Area.PhysicalBox = fmt.Sprintf("0 0 %s %s", ofdNumber(widthMM), ofdNumber(heightMM))
	}
	if header.HasContentBox && header.ContentBox.Width > 0 && header.ContentBox.Height > 0 {
		p.editor.pages[targetIdx].Area.ContentBox = codecxps.FormatNumbers(header.ContentBox.X*codecxps.MMPerUnit, header.ContentBox.Y*codecxps.MMPerUnit, header.ContentBox.Width*codecxps.MMPerUnit, header.ContentBox.Height*codecxps.MMPerUnit)
	}
	if header.HasBleedBox && header.BleedBox.Width > 0 && header.BleedBox.Height > 0 {
		p.editor.pages[targetIdx].Area.BleedBox = codecxps.FormatNumbers(header.BleedBox.X*codecxps.MMPerUnit, header.BleedBox.Y*codecxps.MMPerUnit, header.BleedBox.Width*codecxps.MMPerUnit, header.BleedBox.Height*codecxps.MMPerUnit)
	}
	return nil
}

// convertReaderPage 遍历并转换随机阅读器中的单页到编辑器对应页
// 入参: ctx 取消Context, localPage 零基文档内页序号
// 返回: error 遍历或提交错误
func (p *xpsImporter) convertReaderPage(ctx context.Context, localPage int) error {
	globalPage := p.globalPageIndex(localPage)
	if p.serialClipCache == nil {
		p.serialClipCache = make(map[xpsClipCacheKey]xpsClipCacheEntry, 16)
	} else {
		clear(p.serialClipCache)
	}
	if p.serialGlyphBounds == nil {
		p.serialGlyphBounds = make(map[xpsImportGlyphBoundsKey]xpsUnitBox, 64)
	}
	conv := &xpsSceneConverter{
		importer:    p,
		ctx:         ctx,
		pageIndex:   localPage,
		objects:     make([]GraphicObject, 0, 128),
		scratch:     &p.serialScratch,
		clipCache:   p.serialClipCache,
		glyphBounds: p.serialGlyphBounds,
	}
	visitor := conv.visitor()
	walkOpts := &xpsgo.WalkOptions{
		ExpandVisualBrush:      true,
		ExpandTiledVisualBrush: false,
		ResolveGlyphOutlines:   false,
		IncludeInvisible:       true,
		RenderFallbackDPI:      p.rasterDPI,
	}
	walkErr := p.reader.Walk(ctx, globalPage, visitor, walkOpts)
	clear(p.serialClipCache)
	conv.clearPendingImageLink()
	if walkErr != nil {
		return walkErr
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

// importMetadata 将XPS核心属性元数据映射并写入OFD DocInfo
// 入参: ctx 取消Context
// 返回: error 读取错误
func (p *xpsImporter) importMetadata(ctx context.Context) error {
	if p.reader == nil {
		return nil
	}
	props, err := p.reader.CorePropertiesWithOptions(ctx, &xpsgo.CorePropertiesOptions{RelaxInvalidDates: !p.strict})
	if err != nil && !errors.Is(err, xpsgo.ErrNotFound) {
		if p.strict || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return err
		}
		p.addWarning(Diagnostic{Document: p.docIndex + 1, Message: err.Error()})
	}
	if props != nil {
		for _, diag := range props.Diagnostics {
			p.addWarning(Diagnostic{Document: p.docIndex + 1, Part: diag.Part, Element: diag.Element, Message: diag.Message})
		}
	}
	applyXPSCoreProperties(&p.editor.Info, props)
	return nil
}

// importOutlines 将XPS DocumentStructure目录大纲树转换为OFD多级书签
// 入参: ctx 取消Context
// 返回: error 读取或构建错误
func (p *xpsImporter) importOutlines(ctx context.Context) error {
	if p.reader == nil {
		return nil
	}
	docs := p.involvedDocs
	if len(docs) == 0 {
		docs = []int{p.docIndex}
	}
	for _, docIdx := range docs {
		ds, err := p.reader.DocumentStructure(ctx, docIdx)
		if err != nil {
			if errors.Is(err, xpsgo.ErrNotFound) {
				continue
			}
			if p.strict || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				return err
			}
			p.addWarning(Diagnostic{Document: docIdx + 1, Message: err.Error()})
			continue
		}
		if ds == nil || ds.Outline == nil || len(ds.Outline.Entries) == 0 {
			continue
		}
		if err := p.applyDocumentOutline(ctx, docIdx, ds.Part, ds.Outline); err != nil {
			return err
		}
	}
	return nil
}

// applyDocumentOutline 按Level层级将DocumentOutline条目写入编辑器大纲树
// 入参: ctx 取消Context, docIdx 源文档零基索引, basePart 结构部件URI, outline 源目录树
// 返回: error 添加错误
func (p *xpsImporter) applyDocumentOutline(ctx context.Context, docIdx int, basePart string, outline *xpsgo.DocumentOutline) error {
	if p.selectedOnly {
		var roots []*xpsOutlineNode
		var stack []*xpsOutlineNode
		for _, entry := range outline.Entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			title := strings.TrimSpace(entry.Description)
			if title == "" {
				title = entry.Target
			}
			if title == "" {
				continue
			}
			targetPage := -1
			var actions []Action
			if entry.Target != "" {
				actions = p.resolveLinkAction(ctx, basePart, entry.Target)
				if len(actions) > 0 && actions[0].Goto != nil && actions[0].Goto.Dest != nil {
					for idx, pid := range p.pageIDs {
						if pid == actions[0].Goto.Dest.PageID {
							targetPage = idx
							break
						}
					}
				}
			}
			for len(stack) > 0 && stack[len(stack)-1].level >= entry.Level {
				stack = stack[:len(stack)-1]
			}
			node := &xpsOutlineNode{
				level:      entry.Level,
				title:      title,
				hadTarget:  entry.Target != "",
				targetPage: targetPage,
				actions:    actions,
			}
			if len(stack) == 0 {
				roots = append(roots, node)
			} else {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, node)
			}
			stack = append(stack, node)
		}
		roots = pruneXPSOutlineNodes(roots)
		var emit func(parent []int, list []*xpsOutlineNode) error
		emit = func(parent []int, list []*xpsOutlineNode) error {
			for _, node := range list {
				if err := ctx.Err(); err != nil {
					return err
				}
				nodePath, err := p.editor.AddOutline(parent, node.title, node.targetPage)
				if err != nil {
					if p.strict {
						return err
					}
					continue
				}
				if len(node.actions) > 0 {
					if err := p.editor.SetOutlineActions(nodePath, node.actions); err != nil {
						if p.strict {
							return err
						}
						p.addWarning(Diagnostic{Document: docIdx + 1, Part: basePart, Element: "OutlineEntry", Message: err.Error()})
					}
				}
				if err := emit(nodePath, node.children); err != nil {
					return err
				}
			}
			return nil
		}
		return emit(nil, roots)
	}
	type stackFrame struct {
		level int32
		path  []int
	}
	var stack []stackFrame
	for _, entry := range outline.Entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		title := strings.TrimSpace(entry.Description)
		if title == "" {
			title = entry.Target
		}
		if title == "" {
			continue
		}
		targetPage := -1
		var actions []Action
		if entry.Target != "" {
			actions = p.resolveLinkAction(ctx, basePart, entry.Target)
			if len(actions) > 0 && actions[0].Goto != nil && actions[0].Goto.Dest != nil {
				for idx, pid := range p.pageIDs {
					if pid == actions[0].Goto.Dest.PageID {
						targetPage = idx
						break
					}
				}
			}
		}
		for len(stack) > 0 && stack[len(stack)-1].level >= entry.Level {
			stack = stack[:len(stack)-1]
		}
		var parent []int
		if len(stack) > 0 {
			parent = stack[len(stack)-1].path
		}
		nodePath, err := p.editor.AddOutline(parent, title, targetPage)
		if err != nil {
			if p.strict {
				return err
			}
			continue
		}
		if len(actions) > 0 {
			if err := p.editor.SetOutlineActions(nodePath, actions); err != nil {
				if p.strict {
					return err
				}
				p.addWarning(Diagnostic{Document: docIdx + 1, Part: basePart, Element: "OutlineEntry", Message: err.Error()})
			}
		}
		stack = append(stack, stackFrame{level: entry.Level, path: nodePath})
	}
	return nil
}

// resolveLinkAction 将XPS内部或外部NavigateURI解析为OFD动作列表，对常见外部URI与无锚点包内路径走O(1)直查快路
// 入参: ctx 取消Context, basePart 源部件URI, uri 目标URI
// 返回: []Action OFD动作列表
func (p *xpsImporter) resolveLinkAction(ctx context.Context, basePart, uri string) []Action {
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return nil
	}
	if p.reader == nil {
		return p.resolveStreamLinkAction(basePart, uri)
	}
	if !strings.Contains(uri, "#") && !strings.ContainsAny(uri, ":%?") {
		if targetPart, ok := resolveXPSPartURI(basePart, uri); ok {
			if localIdx, hit := p.pagePartIndex[targetPart]; hit && localIdx >= 0 && localIdx < len(p.pageIDs) {
				return []Action{{Event: "CLICK", Goto: &Goto{Dest: &Dest{Type: "Fit", PageID: p.pageIDs[localIdx]}}}}
			}
			if len(p.pagePartLower) > 0 {
				if localIdx, hit := p.pagePartLower[strings.ToLower(targetPart)]; hit && localIdx >= 0 && localIdx < len(p.pageIDs) {
					return []Action{{Event: "CLICK", Goto: &Goto{Dest: &Dest{Type: "Fit", PageID: p.pageIDs[localIdx]}}}}
				}
			}
		}
	}
	target, bounds, hasBounds, err := p.reader.ResolveLinkBounds(ctx, basePart, uri)
	if err != nil {
		resolved, rErr := p.reader.ResolveLink(ctx, basePart, uri)
		if rErr != nil {
			lower := strings.ToLower(uri)
			if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "mailto:") {
				return []Action{{Event: "CLICK", URI: &URI{URI: uri}}}
			}
			return nil
		}
		target = &resolved
		hasBounds = false
	}
	if target == nil {
		return nil
	}
	if target.External {
		if target.URI == "" {
			return nil
		}
		return []Action{{Event: "CLICK", URI: &URI{URI: target.URI}}}
	}
	localIdx, ok := p.pagePartIndex[target.Part]
	if !ok {
		if p.sourcePages != nil {
			localIdx, ok = p.globalToLocal[target.Page]
		} else if target.Page >= p.pageOffset && target.Page < p.pageOffset+len(p.pageIDs) {
			localIdx = target.Page - p.pageOffset
			ok = true
		}
	}
	if !ok || localIdx < 0 || localIdx >= len(p.pageIDs) {
		return nil
	}
	dest := &Dest{Type: "Fit", PageID: p.pageIDs[localIdx]}
	if hasBounds && target.Element != nil {
		left := bounds.X * codecxps.MMPerUnit
		top := bounds.Y * codecxps.MMPerUnit
		dest.Type = "XYZ"
		dest.Left = &left
		dest.Top = &top
	}
	return []Action{{Event: "CLICK", Goto: &Goto{Dest: dest}}}
}

// resolveStreamLinkAction 在流式导入模式下结合已登记锚点与页面部件表解析内部与外部跳转动作
// 入参: basePart 源部件URI, uri 目标URI
// 返回: []Action OFD动作列表
func (p *xpsImporter) resolveStreamLinkAction(basePart, uri string) []Action {
	lower := strings.ToLower(uri)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "mailto:") {
		return []Action{{Event: "CLICK", URI: &URI{URI: uri}}}
	}
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Scheme != "" {
		return nil
	}
	targetPageIdx := -1
	if parsed.Path != "" {
		targetPart := parsed.Path
		if !strings.HasPrefix(targetPart, "/") {
			targetPart = path.Join(path.Dir(basePart), targetPart)
		}
		targetPart = path.Clean(targetPart)
		if !strings.HasPrefix(targetPart, "/") {
			targetPart = "/" + targetPart
		}
		if idx, ok := p.pagePartIndex[targetPart]; ok {
			targetPageIdx = idx
		} else {
			for part, idx := range p.pagePartIndex {
				if strings.EqualFold(part, targetPart) {
					targetPageIdx = idx
					break
				}
			}
		}
	}
	if parsed.Fragment != "" {
		if anchors := p.streamAnchors[parsed.Fragment]; len(anchors) > 0 {
			isPagePath := strings.HasSuffix(strings.ToLower(parsed.Path), ".fpage")
			var matched *xpsStreamAnchor
			if targetPageIdx >= 0 {
				for i := range anchors {
					if anchors[i].pageIdx == targetPageIdx && anchors[i].pageIdx < len(p.pageIDs) {
						matched = &anchors[i]
						break
					}
				}
			} else if !isPagePath {
				for i := range anchors {
					if anchors[i].pageIdx >= 0 && anchors[i].pageIdx < len(p.pageIDs) {
						matched = &anchors[i]
						break
					}
				}
			}
			if matched != nil {
				dest := &Dest{Type: "Fit", PageID: p.pageIDs[matched.pageIdx]}
				if matched.hasPos {
					left := matched.x
					top := matched.y
					dest.Type = "XYZ"
					dest.Left = &left
					dest.Top = &top
				}
				return []Action{{Event: "CLICK", Goto: &Goto{Dest: dest}}}
			}
		}
	}
	if targetPageIdx >= 0 && targetPageIdx < len(p.pageIDs) {
		return []Action{{Event: "CLICK", Goto: &Goto{Dest: &Dest{Type: "Fit", PageID: p.pageIDs[targetPageIdx]}}}}
	}
	return nil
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

// needsReset 判断XPS导入会话是否因不可恢复错误而需要Reset重建
// 返回: bool 是否需要重置会话
func (x *xpsImport) needsReset() bool {
	return x != nil && x.err != nil
}

// convertPages 批量转换指定零基页码列表，多页未就绪时自动多核并行，遇取消回滚未提交页并保留已完成页
// 入参: ctx 取消Context, pages 目标零基页码列表
// 返回: error 转换或取消错误
func (x *xpsImport) convertPages(ctx context.Context, pages []int) error {
	if x.importer == nil {
		return fmt.Errorf("XPS import is closed")
	}
	if x.finished || x.importer.editor == nil {
		return fmt.Errorf("XPS import is finished")
	}
	if x.err != nil {
		return x.err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	seen := make(map[int]bool, len(pages))
	pending := make([]int, 0, len(pages))
	for _, index := range pages {
		if index < 0 || index >= len(x.ready) {
			return fmt.Errorf("invalid page index: %d", index)
		}
		if seen[index] || x.ready[index] {
			continue
		}
		seen[index] = true
		pending = append(pending, index)
	}
	if len(pending) == 0 {
		return nil
	}
	return x.convertPendingPages(ctx, pending)
}

// convertPendingPages 转换一组已校验的未就绪页面，多页时启用多核并行并对未提交页执行取消事务回滚
// 入参: ctx 取消Context, pending 去重后的未就绪零基页码列表
// 返回: error 转换或取消错误
func (x *xpsImport) convertPendingPages(ctx context.Context, pending []int) error {
	if len(pending) == 0 {
		return ctx.Err()
	}
	if len(pending) == 1 {
		return x.ConvertPage(ctx, pending[0])
	}
	imp := x.importer
	runCtx := imp.runtime.context(ctx)
	imp.setContext(runCtx)
	if conversionWorkers(runCtx) <= 1 {
		for _, i := range pending {
			if err := x.ConvertPage(ctx, i); err != nil {
				return err
			}
		}
		return nil
	}
	savedPages := make(map[int]PageContent, len(pending))
	savedHeaders := make(map[int]bool, len(pending))
	for _, idx := range pending {
		if targetIdx := imp.editorPageIndex(idx); targetIdx >= 0 {
			savedPages[idx] = cloneEditorData(imp.editor.pages[targetIdx])
		}
		if idx < len(imp.pageHeadersDone) {
			savedHeaders[idx] = imp.pageHeadersDone[idx]
		}
	}
	imp.warningMu.Lock()
	committedReport := imp.report
	committedWarnLen := len(imp.report.Warnings)
	imp.warningMu.Unlock()
	progress := editorProgress(x.options.OnProgress).withContext(runCtx)
	total := x.progressTotal()
	err := imp.convertPagesParallel(runCtx, pending, func(localPage int) error {
		imp.report.Pages++
		x.ready[localPage] = true
		imp.warningMu.Lock()
		committedReport = imp.report
		committedWarnLen = len(imp.report.Warnings)
		imp.warningMu.Unlock()
		return progress.report("convert", imp.report.Pages, total)
	})
	if err != nil {
		if xpsContextError(ctx, err) {
			for _, idx := range pending {
				if !x.ready[idx] {
					if targetIdx := imp.editorPageIndex(idx); targetIdx >= 0 {
						imp.editor.pages[targetIdx] = savedPages[idx]
					}
					if idx < len(imp.pageHeadersDone) {
						imp.pageHeadersDone[idx] = savedHeaders[idx]
					}
				}
			}
			imp.editor.previewPages = nil
			imp.editor.precollectedFontValid = false
			imp.rollbackReportWarnings(committedReport, committedWarnLen)
		} else {
			x.err = err
		}
		return err
	}
	return nil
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
	targetIdx := imp.editorPageIndex(index)
	if x.transferred && targetIdx < 0 {
		x.ready[index] = true
		return nil
	}
	savedPage := cloneEditorData(imp.editor.pages[targetIdx])
	savedHeaderDone := index < len(imp.pageHeadersDone) && imp.pageHeadersDone[index]
	imp.warningMu.Lock()
	savedReport := imp.report
	savedWarnLen := len(imp.report.Warnings)
	imp.warningMu.Unlock()
	defer func() {
		if err == nil {
			return
		}
		if xpsContextError(ctx, err) {
			if curIdx := imp.editorPageIndex(index); curIdx >= 0 {
				imp.editor.pages[curIdx] = savedPage
			}
			imp.editor.previewPages = nil
			imp.editor.precollectedFontValid = false
			if index < len(imp.pageHeadersDone) {
				imp.pageHeadersDone[index] = savedHeaderDone
			}
			imp.rollbackReportWarnings(savedReport, savedWarnLen)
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

// SyncReaderPages 批量按需转换指定页面并单次原子同步至目标常驻阅读器
// 入参: ctx 取消Context, target 常驻阅读器, pages 目标零基页索引列表
// 返回: error 转换或同步错误
func (x *xpsImport) SyncReaderPages(ctx context.Context, target *Reader, pages []int) error {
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
	if err := ctx.Err(); err != nil {
		return err
	}
	seen := make(map[int]bool, len(pages))
	valid := make([]int, 0, len(pages))
	for _, index := range pages {
		if index < 0 || index >= len(target.doc.Pages.Page) {
			return fmt.Errorf("invalid page index: %d", index)
		}
		if seen[index] {
			continue
		}
		seen[index] = true
		valid = append(valid, index)
	}
	if len(valid) > 0 {
		if err := x.convertPages(ctx, valid); err != nil {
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
	return x.targetSync.syncPages(ctx, x.importer.editor, valid)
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
	ready := target.currentPageReady()
	return ready != nil && ready[target.doc.Pages.Page[index].ID]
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
		if err := x.convertPendingPages(ctx, pending); err != nil {
			return nil, ImportReport{}, err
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

// IsEncrypted 返回当前XPS源文档是否受加密保护
// 返回: bool 固定返回false
func (x *xpsImport) IsEncrypted() bool {
	return false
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
	if !x.finished && !x.transferred && x.importer.editor != nil {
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
		savedHeaderDone := pageIdx < len(subImp.pageHeadersDone) && subImp.pageHeadersDone[pageIdx]
		subImp.warningMu.Lock()
		savedReport := subImp.report
		savedWarnLen := len(subImp.report.Warnings)
		subImp.warningMu.Unlock()
		if err := subImp.convertReaderPage(runCtx, pageIdx); err != nil {
			if xpsContextError(ctx, err) {
				rollbackActiveSubPage(subImp, pageIdx, savedPage, savedHeaderDone, savedReport, savedWarnLen)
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
				rollbackActiveSubPage(subImp, pageIdx, savedPage, savedHeaderDone, savedReport, savedWarnLen)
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

// takeEditor 转换指定就绪XPS页面并将底层导入会话移交为编辑器的按需懒加载后备源
// 入参: ctx 取消上下文, readyPages 需预先转换的页索引列表
// 返回: *Editor 编辑器实例, error 转换或状态错误
func (x *xpsImport) takeEditor(ctx context.Context, readyPages []int) (*Editor, error) {
	if x.importer == nil {
		return nil, fmt.Errorf("XPS import is closed")
	}
	if x.finished || x.transferred || x.importer.editor == nil {
		return nil, fmt.Errorf("XPS import is finished")
	}
	if x.err != nil {
		return nil, x.err
	}
	if len(readyPages) > 0 {
		if err := x.convertPages(ctx, readyPages); err != nil {
			return nil, err
		}
	}
	editor := x.importer.editor
	editor.precollectedFontValid = false
	sourceByID := make(map[string]int, len(x.importer.pageIDs))
	for i, id := range x.importer.pageIDs {
		if id != "" {
			sourceByID[id] = i
		}
	}
	x.transferred = true
	if !x.hasPendingWork() {
		x.finished = true
		_ = x.Close()
		return editor, nil
	}
	editor.attachPendingImport(&editorPendingImport{
		session:        x,
		lazy:           x,
		sourcePageByID: sourceByID,
		baseRevision:   editor.revision,
	})
	editor.syncPendingReadySeq()
	return editor, nil
}

// hasPendingWork 判断已移交的XPS导入会话是否仍有未转换页面或未合并子文档
// 返回: bool 是否仍有未完成的导入工作
func (x *xpsImport) hasPendingWork() bool {
	if x == nil || x.importer == nil || x.finished {
		return false
	}
	for i := range x.ready {
		if !x.ready[i] {
			if !x.transferred || x.importer.editorPageIndex(i) >= 0 {
				return true
			}
		}
	}
	return x.hasRemainingDocuments()
}

// materializePage 按需物化单个尚未转换的XPS源页面
// 入参: ctx 取消上下文, sourceIndex 源页面零基索引
// 返回: error 转换错误
func (x *xpsImport) materializePage(ctx context.Context, sourceIndex int) error {
	if x == nil || x.importer == nil || x.finished {
		return nil
	}
	if sourceIndex < 0 || sourceIndex >= len(x.ready) || x.ready[sourceIndex] {
		return nil
	}
	return x.ConvertPage(ctx, sourceIndex)
}

// materializePages 批量按需物化多个尚未转换的XPS源页面
// 入参: ctx 取消上下文, sourceIndices 源页面零基索引列表
// 返回: error 转换错误
func (x *xpsImport) materializePages(ctx context.Context, sourceIndices []int) error {
	if x == nil || x.importer == nil || x.finished {
		return nil
	}
	pending := make([]int, 0, len(sourceIndices))
	for _, idx := range sourceIndices {
		if idx >= 0 && idx < len(x.ready) && !x.ready[idx] {
			if x.importer.editorPageIndex(idx) < 0 {
				x.ready[idx] = true
				continue
			}
			pending = append(pending, idx)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	return x.convertPendingPages(ctx, pending)
}

// ensurePendingNavigation XPS导入在打开阶段已完成大纲与元数据解析，直接返回nil
// 入参: ctx 取消上下文
// 返回: error 上下文取消错误
func (x *xpsImport) ensurePendingNavigation(ctx context.Context) error {
	return ctx.Err()
}

// stepPending 按单页或子文档分片推进懒加载编辑态的XPS导入任务
// 入参: ctx 取消上下文
// 返回: bool 是否全部完成, error 推进错误
func (x *xpsImport) stepPending(ctx context.Context) (bool, error) {
	if x == nil || x.importer == nil || x.finished {
		return true, nil
	}
	for i := range x.ready {
		if !x.ready[i] {
			if x.importer.editorPageIndex(i) < 0 {
				x.ready[i] = true
				continue
			}
			if err := x.ConvertPage(ctx, i); err != nil {
				return false, err
			}
			return !x.hasPendingWork(), nil
		}
	}
	if x.hasRemainingDocuments() {
		done, err := x.stepRemainingDocuments(ctx)
		if err != nil {
			return false, err
		}
		return done && !x.hasPendingWork(), nil
	}
	return true, nil
}

// completePending 补齐全部剩余未删除XPS页面及多文档子文档并标记完成
// 入参: ctx 取消上下文
// 返回: error 转换错误
func (x *xpsImport) completePending(ctx context.Context, _ bool) error {
	if x == nil || x.importer == nil || x.finished {
		return nil
	}
	if x.err != nil {
		return x.err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var pending []int
	for i := range x.ready {
		if !x.ready[i] {
			if x.importer.editorPageIndex(i) < 0 {
				x.ready[i] = true
				continue
			}
			pending = append(pending, i)
		}
	}
	if len(pending) > 0 {
		if err := x.convertPendingPages(ctx, pending); err != nil {
			return err
		}
	}
	if x.hasRemainingDocuments() {
		if err := x.appendRemainingDocuments(ctx); err != nil {
			return err
		}
	}
	x.finished = true
	return nil
}
