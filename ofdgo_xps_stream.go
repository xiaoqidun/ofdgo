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
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// XPSStreamPrintOptions 配置前向流式XPS或OpenXPS虚拟打印机的物理纸面拼版参数，物理尺寸单位为毫米
// DefaultPrintTicket为可选作业级PrintTicket XML字节，PaperWidth与PaperHeight零值沿用票据或源页尺寸
// WatermarkFont为可选水印字体字节，PinParts指定全程锁定的常驻资源部件URI列表，OnSheet接收每个拼版纸面完成回调
type XPSStreamPrintOptions struct {
	DefaultPrintTicket        []byte
	PaperWidth                float64
	PaperHeight               float64
	PrintableArea             *Box
	WatermarkFont             []byte
	PinParts                  []string
	IgnoreUnsupportedFeatures bool
	MaxSheets                 int
	MaxPlacements             int
	OnSheet                   func(ctx context.Context, sheetIndex int, back bool, editor *Editor, pageIndex int) error
}

// XPSStreamOptions 配置前向流式XPS或OpenXPS导入与虚拟打印机拼版消费参数
// Print为nil时按源文档原页序转换，Print非nil时按物理纸面拼版转换
type XPSStreamOptions struct {
	Import             ImportOptions
	Print              *XPSStreamPrintOptions
	InterleavedTickets bool
	MaxInputBytes      int64
	MaxMemoryBytes     int64
	MaxCacheBytes      int64
}

// ConvertXPSStreamToOFD 从前向不可回溯流实时转换XPS或OpenXPS（含虚拟打印机PrintTicket拼版）并写入OFD输出流
// 入参: ctx 取消Context, stream 前向输入流, writer OFD输出流, options 流式导入选项
// 返回: ConvertReport 转换报告, error 转换或写出错误
func ConvertXPSStreamToOFD(ctx context.Context, stream io.Reader, writer io.Writer, options XPSStreamOptions) (ConvertReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	report := ConvertReport{OutputFormat: outputFormatInfo(FormatOFD)}
	if writer == nil {
		return report, fmt.Errorf("missing output writer")
	}
	editor, imported, err := ImportXPSStream(ctx, stream, options)
	report.InputFormat = imported.InputFormat
	report.Pages = imported.Pages
	report.Warnings = imported.Warnings
	if err != nil {
		return report, err
	}
	defer editor.Close()
	if err := ctx.Err(); err != nil {
		return report, err
	}
	editor.OnWriteProgress = func(stage string, completed, total int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if options.Import.OnProgress != nil {
			if stage == "write" {
				return options.Import.OnProgress(stage, completed, total)
			}
			return options.Import.OnProgress("write."+stage, completed, total)
		}
		return nil
	}
	written, err := editor.WriteToWithOptions(ctx, writer, WriteOptions{Compression: options.Import.Compression})
	report.Bytes = written
	return report, err
}

// ImportXPSStream 从前向不可回溯流导入XPS或OpenXPS为独立OFD编辑文档，支持PrintTicket流式拼版
// 入参: ctx 取消Context, stream 前向输入流, options 流式导入选项
// 返回: *Editor 独立编辑文档, ImportReport 导入报告, error 导入错误
func ImportXPSStream(ctx context.Context, stream io.Reader, options XPSStreamOptions) (*Editor, ImportReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if stream == nil {
		return nil, ImportReport{}, fmt.Errorf("missing XPS stream")
	}
	if inputFormat := strings.ToLower(strings.TrimSpace(options.Import.InputFormat)); inputFormat != "" && inputFormat != FormatXPS && inputFormat != FormatOXPS && inputFormat != "openxps" {
		return nil, ImportReport{}, fmt.Errorf("unsupported XPS stream input format: %s", options.Import.InputFormat)
	}
	if options.Import.Runtime == nil {
		options.Import.Runtime, _ = NewRuntime(RuntimeOptions{})
	}
	ctx = options.Import.Runtime.context(ctx)
	if err := ctx.Err(); err != nil {
		return nil, ImportReport{}, err
	}
	if err := options.Import.Compression.Validate(); err != nil {
		return nil, ImportReport{}, err
	}
	if !finite(options.Import.FallbackRasterDPI) || options.Import.FallbackRasterDPI < 0 {
		return nil, ImportReport{}, fmt.Errorf("invalid XPS fallback raster DPI")
	}
	if options.Import.DocumentIndex < 0 {
		return nil, ImportReport{}, fmt.Errorf("document index %d out of range", options.Import.DocumentIndex)
	}
	if options.MaxInputBytes < 0 || options.MaxMemoryBytes < 0 || options.MaxCacheBytes < 0 {
		return nil, ImportReport{}, fmt.Errorf("invalid XPS stream limits")
	}
	if options.Print != nil && (options.Import.DocumentIndex != 0 || options.Import.ExtractDocument) {
		return nil, ImportReport{}, fmt.Errorf("XPS stream print plan does not support document selection")
	}
	renderer := NewRenderer(&Reader{runtime: options.Import.Runtime}, options.Import.RendererOptions...)
	if err := renderer.compatibility.Validate(); err != nil {
		return nil, ImportReport{}, err
	}
	if options.Import.FallbackRasterDPI != 0 {
		renderer.dpi = options.Import.FallbackRasterDPI
	}
	rasterDPI := renderer.dpi
	if options.Import.FallbackRasterDPI == 0 && options.Import.Compression.Mode == CompressionLossy && options.Import.Compression.ImageDPI() > 0 {
		rasterDPI = min(rasterDPI, float64(options.Import.Compression.ImageDPI()))
	}
	progress := editorProgress(options.Import.OnProgress).withContext(ctx)
	if err := progress.report("open", 0, 0); err != nil {
		return nil, ImportReport{}, err
	}
	if options.Print != nil {
		return importXPSStreamPrintPlan(ctx, stream, options, renderer, rasterDPI, progress)
	}
	return importXPSStreamDirect(ctx, stream, options, renderer, rasterDPI, progress)
}

// buildXPSStreamReadOptions 根据流式导入选项构造底层前向读取配置
// 入参: options 流式导入选项, coreOpts 核心属性解析选项
// 返回: xpsgo.StreamReadOptions 底层流读取配置
func buildXPSStreamReadOptions(options XPSStreamOptions, coreOpts xpsgo.CorePropertiesOptions) xpsgo.StreamReadOptions {
	streamOpts := xpsgo.DefaultStreamReadOptions()
	streamOpts.CoreProperties = coreOpts
	if options.MaxInputBytes > 0 {
		streamOpts.MaxInputBytes = options.MaxInputBytes
	}
	if options.MaxMemoryBytes > 0 {
		streamOpts.MaxMemoryBytes = options.MaxMemoryBytes
	}
	if options.MaxCacheBytes > 0 {
		streamOpts.MaxCacheBytes = options.MaxCacheBytes
	}
	if options.InterleavedTickets {
		streamOpts.TicketPolicy = xpsgo.StreamTicketsInterleaved
	}
	return streamOpts
}

// buildXPSStreamPrintPlanOptions 将OFD毫米拼版选项转换为底层PrintPlanOptions
// 入参: ctx 取消Context, opts 拼版选项
// 返回: xpsgo.PrintPlanOptions 底层拼版配置, error 参数或票据解析错误
func buildXPSStreamPrintPlanOptions(ctx context.Context, opts *XPSStreamPrintOptions) (xpsgo.PrintPlanOptions, error) {
	plan := xpsgo.DefaultPrintPlanOptions()
	if opts == nil {
		return plan, nil
	}
	if !finite(opts.PaperWidth) || opts.PaperWidth < 0 || !finite(opts.PaperHeight) || opts.PaperHeight < 0 {
		return plan, fmt.Errorf("invalid XPS stream print paper size")
	}
	if opts.MaxSheets < 0 || opts.MaxPlacements < 0 {
		return plan, fmt.Errorf("invalid XPS stream print limits")
	}
	if len(opts.DefaultPrintTicket) > 0 {
		settings, err := xpsgo.ParsePrintSettings(ctx, opts.DefaultPrintTicket, nil)
		if err != nil {
			return plan, fmt.Errorf("parse default print ticket: %w", err)
		}
		plan.Print.Defaults = settings
	}
	if opts.PaperWidth > 0 {
		plan.Print.Media.Width = opts.PaperWidth * codecxps.UnitPerMM
	}
	if opts.PaperHeight > 0 {
		plan.Print.Media.Height = opts.PaperHeight * codecxps.UnitPerMM
	}
	if opts.PrintableArea != nil {
		area := *opts.PrintableArea
		if !finite(area.X) || !finite(area.Y) || !finite(area.W) || !finite(area.H) || area.X < 0 || area.Y < 0 || area.W <= 0 || area.H <= 0 {
			return plan, fmt.Errorf("invalid XPS stream printable area")
		}
		plan.Print.Media.ImageableArea = &xpsgo.Rect{
			X:      area.X * codecxps.UnitPerMM,
			Y:      area.Y * codecxps.UnitPerMM,
			Width:  area.W * codecxps.UnitPerMM,
			Height: area.H * codecxps.UnitPerMM,
		}
	}
	plan.Print.IgnoreUnsupportedFeatures = opts.IgnoreUnsupportedFeatures
	if opts.MaxSheets > 0 {
		plan.MaxSheets = opts.MaxSheets
	}
	if opts.MaxPlacements > 0 {
		plan.MaxPlacements = opts.MaxPlacements
	}
	return plan, nil
}

// newXPSStreamImporter 创建流式导入使用的干净编辑器与场景导入状态
// 入参: ctx 取消Context, options 导入选项, renderer 渲染器配置, rasterDPI 光栅回退精度
// 返回: *xpsImporter 导入器状态
func newXPSStreamImporter(ctx context.Context, options ImportOptions, renderer *Renderer, rasterDPI float64) *xpsImporter {
	editor := NewEditor()
	editor.runtime = options.Runtime
	editor.SetCompatibility(renderer.Compatibility())
	editor.SetRenderBackends(renderer.Backends())
	editor.fontDirs, editor.fontFS = renderer.FontSources()
	editor.fontSourcesCache = renderer.fontSourcesCache
	return &xpsImporter{
		runtime:           options.Runtime,
		ctx:               ctx,
		editor:            editor,
		renderer:          renderer,
		fontResources:     editor.backends.FontResources,
		fontBackend:       editor.backends.Fonts,
		pagePartIndex:     make(map[string]int),
		streamAnchors:     make(map[string][]xpsStreamAnchor),
		rasterDPI:         rasterDPI,
		strict:            options.Strict,
		compression:       options.Compression,
		fonts:             make(map[string]*xpsImportedFont),
		fontByHash:        make(map[[32]byte]*xpsImportedFont),
		images:            make(map[xpsImageCacheKey]string),
		imageByHash:       make(map[[32]byte]string),
		colorSpaces:       make(map[[32]byte]string),
		iccProfileCS:      make(map[xpsProfileCacheKey]string),
		warningSeen:       make(map[Diagnostic]bool),
		serialClipCache:   make(map[xpsClipCacheKey]xpsClipCacheEntry, 16),
		serialGlyphBounds: make(map[xpsImportGlyphBoundsKey]xpsUnitBox, 64),
		report:            ImportReport{Documents: 1},
	}
}

// importXPSStreamDirect 按页序前向消费XPS或OpenXPS流并转换为OFD文档
// 入参: ctx 取消Context, stream 前向输入流, options 流式选项, renderer 渲染器配置, rasterDPI 光栅回退精度, progress 进度回调
// 返回: *Editor 编辑文档, ImportReport 报告, error 错误
func importXPSStreamDirect(ctx context.Context, stream io.Reader, options XPSStreamOptions, renderer *Renderer, rasterDPI float64, progress editorProgress) (*Editor, ImportReport, error) {
	var docs []*xpsImporter
	docByIndex := make(map[int]*xpsImporter)
	var detectedFormat string
	var props *xpsgo.CoreProperties
	outlines := make(map[int]*xpsgo.DocumentStructure)
	cleanup := func() {
		for _, imp := range docs {
			if imp != nil && imp.editor != nil {
				_ = imp.editor.Close()
			}
		}
	}
	coreOpts := xpsgo.CorePropertiesOptions{RelaxInvalidDates: !options.Import.Strict}
	var streamWarnMu sync.Mutex
	var streamWarnings []Diagnostic
	streamOpts := buildXPSStreamReadOptions(options, coreOpts)
	if options.Import.Strict {
		streamOpts.Warning = nil
	} else {
		streamOpts.Warning = func(diag xpsgo.Diagnostic) {
			if diag.Message == "" {
				return
			}
			streamWarnMu.Lock()
			streamWarnings = append(streamWarnings, Diagnostic{Part: diag.Part, Element: diag.Element, Message: diag.Message})
			streamWarnMu.Unlock()
		}
	}
	streamOpts.OnCoreProperties = func(_ context.Context, cp *xpsgo.CoreProperties) error {
		props = cp
		return nil
	}
	streamOpts.OnDocumentStructure = func(_ context.Context, docIdx int, ds *xpsgo.DocumentStructure) error {
		if ds != nil {
			outlines[docIdx] = ds
		}
		return nil
	}
	seenPages := 0
	convertedPages := 0
	streamOpts.OnPage = func(pageCtx context.Context, sp *xpsgo.StreamPage) error {
		seenPages++
		if detectedFormat == "" {
			detectedFormat = xpsFormatString(sp.Format())
		}
		docIdx := max(0, sp.DocumentIndex())
		if (options.Import.ExtractDocument || options.Import.DocumentIndex > 0) && docIdx != options.Import.DocumentIndex {
			return nil
		}
		imp := docByIndex[docIdx]
		if imp == nil {
			imp = newXPSStreamImporter(pageCtx, options.Import, renderer, rasterDPI)
			imp.collectStreamLinks = true
			imp.docIndex = docIdx
			imp.format = detectedFormat
			imp.report.InputFormat = detectedFormat
			docByIndex[docIdx] = imp
			docs = append(docs, imp)
		}
		imp.ctx = pageCtx
		imp.source = sp.SceneSource()
		imp.colorResolver = nil
		w, h := sp.Reference.Width, sp.Reference.Height
		var contentBox, bleedBox xpsgo.Rect
		hasContent, hasBleed := false, false
		header, hErr := sp.PageHeader(pageCtx)
		if hErr != nil {
			if pageCtx.Err() != nil {
				return pageCtx.Err()
			}
			if options.Import.Strict {
				return fmt.Errorf("read XPS stream page header: %w", hErr)
			}
			imp.addWarning(Diagnostic{Document: docIdx + 1, Page: len(imp.editor.pages) + 1, Part: sp.Part(), Element: "FixedPage", Message: hErr.Error()})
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
		if w <= 0 {
			w = 816
		}
		if h <= 0 {
			h = 1056
		}
		if _, err := imp.editor.AddPage(w*codecxps.MMPerUnit, h*codecxps.MMPerUnit); err != nil {
			return err
		}
		localIdx := len(imp.editor.pages) - 1
		if hasContent && contentBox.Width > 0 && contentBox.Height > 0 {
			imp.editor.pages[localIdx].Area.ContentBox = codecxps.FormatNumbers(contentBox.X*codecxps.MMPerUnit, contentBox.Y*codecxps.MMPerUnit, contentBox.Width*codecxps.MMPerUnit, contentBox.Height*codecxps.MMPerUnit)
		}
		if hasBleed && bleedBox.Width > 0 && bleedBox.Height > 0 {
			imp.editor.pages[localIdx].Area.BleedBox = codecxps.FormatNumbers(bleedBox.X*codecxps.MMPerUnit, bleedBox.Y*codecxps.MMPerUnit, bleedBox.Width*codecxps.MMPerUnit, bleedBox.Height*codecxps.MMPerUnit)
		}
		imp.pageIDs = append(imp.pageIDs, imp.editor.pages[localIdx].ID)
		imp.pagePartIndex[sp.Part()] = localIdx
		if header != nil && header.Name != "" {
			imp.streamAnchors[header.Name] = append(imp.streamAnchors[header.Name], xpsStreamAnchor{pageIdx: localIdx})
		}
		clear(imp.serialClipCache)
		conv := &xpsSceneConverter{
			importer:    imp,
			ctx:         pageCtx,
			pageIndex:   localIdx,
			objects:     make([]GraphicObject, 0, 128),
			scratch:     &imp.serialScratch,
			clipCache:   imp.serialClipCache,
			glyphBounds: imp.serialGlyphBounds,
		}
		walkOpts := &xpsgo.WalkOptions{
			ExpandVisualBrush:      true,
			ExpandTiledVisualBrush: false,
			ResolveGlyphOutlines:   false,
			IncludeInvisible:       true,
			RenderFallbackDPI:      rasterDPI,
		}
		if err := sp.Walk(pageCtx, conv.visitor(), walkOpts); err != nil {
			return err
		}
		if err := conv.commit(); err != nil {
			return err
		}
		imp.report.Pages++
		convertedPages++
		return progress.report("convert", convertedPages, 0)
	}
	partialReport := func() ImportReport {
		rep := ImportReport{InputFormat: detectedFormat}
		seen := make(map[Diagnostic]bool)
		addDiag := func(d Diagnostic) {
			if d.Message == "" || seen[d] {
				return
			}
			seen[d] = true
			rep.Warnings = append(rep.Warnings, d)
		}
		streamWarnMu.Lock()
		for _, w := range streamWarnings {
			addDiag(w)
		}
		streamWarnMu.Unlock()
		if props != nil {
			docNum := 1
			for _, d := range docs {
				if d != nil {
					docNum = d.docIndex + 1
					break
				}
			}
			for _, diag := range props.Diagnostics {
				addDiag(Diagnostic{Document: docNum, Part: diag.Part, Element: diag.Element, Message: diag.Message})
			}
		}
		for _, d := range docs {
			if d == nil {
				continue
			}
			rep.Documents += max(1, d.report.Documents)
			rep.Pages += d.report.Pages
			rep.TextObjects += d.report.TextObjects
			rep.PathObjects += d.report.PathObjects
			rep.ImageObjects += d.report.ImageObjects
			rep.Links += d.report.Links
			for _, w := range d.report.Warnings {
				addDiag(w)
			}
		}
		return rep
	}
	if err := xpsgo.ConsumeStream(ctx, stream, &streamOpts); err != nil {
		rep := partialReport()
		cleanup()
		return nil, rep, fmt.Errorf("consume XPS stream: %w", err)
	}
	if len(docs) == 0 {
		rep := partialReport()
		if seenPages > 0 && (options.Import.ExtractDocument || options.Import.DocumentIndex > 0) {
			return nil, rep, fmt.Errorf("XPS document index %d out of range", options.Import.DocumentIndex)
		}
		return nil, rep, fmt.Errorf("XPS stream contains no pages")
	}
	slices.SortFunc(docs, func(a, b *xpsImporter) int {
		return cmp.Compare(a.docIndex, b.docIndex)
	})
	mainImp := docs[0]
	mainImp.report.InputFormat = detectedFormat
	streamWarnMu.Lock()
	collectedWarnings := streamWarnings
	streamWarnMu.Unlock()
	for _, w := range collectedWarnings {
		mainImp.addWarning(w)
	}
	if props != nil {
		for _, diag := range props.Diagnostics {
			mainImp.addWarning(Diagnostic{Document: mainImp.docIndex + 1, Part: diag.Part, Element: diag.Element, Message: diag.Message})
		}
	}
	applyXPSCoreProperties(&mainImp.editor.Info, props)
	if err := mainImp.resolveDeferredStreamLinks(ctx); err != nil {
		rep := partialReport()
		cleanup()
		return nil, rep, err
	}
	if ds := outlines[mainImp.docIndex]; ds != nil && ds.Outline != nil {
		if err := mainImp.applyDocumentOutline(ctx, mainImp.docIndex, ds.Part, ds.Outline); err != nil {
			if options.Import.Strict || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				rep := partialReport()
				cleanup()
				return nil, rep, fmt.Errorf("import XPS outlines: %w", err)
			}
			mainImp.addWarning(Diagnostic{Document: mainImp.docIndex + 1, Part: ds.Part, Message: err.Error()})
		}
	}
	for i := 1; i < len(docs); i++ {
		sub := docs[i]
		applyXPSCoreProperties(&sub.editor.Info, props)
		if err := sub.resolveDeferredStreamLinks(ctx); err != nil {
			rep := partialReport()
			cleanup()
			return nil, rep, err
		}
		if ds := outlines[sub.docIndex]; ds != nil && ds.Outline != nil {
			if err := sub.applyDocumentOutline(ctx, sub.docIndex, ds.Part, ds.Outline); err != nil {
				if options.Import.Strict || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
					rep := partialReport()
					cleanup()
					return nil, rep, fmt.Errorf("import XPS outlines: %w", err)
				}
				sub.addWarning(Diagnostic{Document: sub.docIndex + 1, Part: ds.Part, Message: err.Error()})
			}
		}
		subReader, err := sub.editor.Reader(ctx)
		if err != nil {
			rep := partialReport()
			cleanup()
			return nil, rep, err
		}
		_, importErr := mainImp.editor.ImportDocumentsContext(ctx, subReader, []int{0}, mainImp.editor.DocumentCount(), DocumentImportOptions{})
		_ = subReader.Close()
		_ = sub.editor.Close()
		sub.editor = nil
		if importErr != nil {
			rep := partialReport()
			cleanup()
			return nil, rep, importErr
		}
		mainImp.report.Documents++
		mainImp.report.Pages += sub.report.Pages
		mainImp.report.TextObjects += sub.report.TextObjects
		mainImp.report.PathObjects += sub.report.PathObjects
		mainImp.report.ImageObjects += sub.report.ImageObjects
		mainImp.report.Links += sub.report.Links
		for _, w := range sub.report.Warnings {
			mainImp.addWarning(w)
		}
		docs[i] = nil
	}
	if mainImp.editor.DocumentIndex() != 0 {
		if err := mainImp.editor.SelectDocumentContext(ctx, 0); err != nil {
			rep := partialReport()
			cleanup()
			return nil, rep, err
		}
	}
	return mainImp.editor, mainImp.report, nil
}

// importXPSStreamPrintPlan 流式消费PrintTicket拼版物理纸面并转换为OFD
// 入参: ctx 取消Context, stream 前向输入流, options 流式拼版选项, renderer 渲染器配置, rasterDPI 光栅回退精度, progress 进度回调
// 返回: *Editor 编辑文档, ImportReport 报告, error 错误
func importXPSStreamPrintPlan(ctx context.Context, stream io.Reader, options XPSStreamOptions, renderer *Renderer, rasterDPI float64, progress editorProgress) (*Editor, ImportReport, error) {
	plan, err := buildXPSStreamPrintPlanOptions(ctx, options.Print)
	if err != nil {
		return nil, ImportReport{}, err
	}
	imp := newXPSStreamImporter(ctx, options.Import, renderer, rasterDPI)
	keep := false
	defer func() {
		if !keep && imp.editor != nil {
			_ = imp.editor.Close()
		}
	}()
	var props *xpsgo.CoreProperties
	coreOpts := xpsgo.CorePropertiesOptions{RelaxInvalidDates: !options.Import.Strict}
	convertSide := func(sheetCtx context.Context, sheet *xpsgo.StreamPrintSheet, side xpsgo.PrintSide, back bool) error {
		if imp.format == "" {
			imp.format = xpsFormatString(sheet.Format())
			imp.report.InputFormat = imp.format
		}
		imp.ctx = sheetCtx
		imp.source = sheet
		w, h := side.Width, side.Height
		if w <= 0 {
			w = 816
		}
		if h <= 0 {
			h = 1056
		}
		if _, err := imp.editor.AddPage(w*codecxps.MMPerUnit, h*codecxps.MMPerUnit); err != nil {
			return err
		}
		pageIdx := len(imp.editor.pages) - 1
		imp.pageIDs = append(imp.pageIDs, imp.editor.pages[pageIdx].ID)
		conv := &xpsSceneConverter{importer: imp, ctx: sheetCtx, pageIndex: pageIdx, objects: make([]GraphicObject, 0, 128), scratch: &xpsTextScratch{}}
		walkOpts := &xpsgo.WalkOptions{
			ExpandVisualBrush:      true,
			ExpandTiledVisualBrush: false,
			ResolveGlyphOutlines:   false,
			IncludeInvisible:       true,
			RenderFallbackDPI:      rasterDPI,
		}
		if len(options.Print.WatermarkFont) > 0 {
			walkOpts.Watermark = &xpsgo.PrintWatermarkOptions{FontData: options.Print.WatermarkFont}
		}
		if back {
			flip := sheet.Sheet.BackFlipTransform()
			if !codecxps.IsIdentity(flip) {
				walkOpts.Transform = &flip
			}
		}
		if err := sheet.WalkPrintSide(sheetCtx, &side, conv.visitor(), walkOpts); err != nil {
			return err
		}
		if err := conv.commit(); err != nil {
			return err
		}
		imp.report.Pages++
		if err := progress.report("convert", imp.report.Pages, 0); err != nil {
			return err
		}
		if options.Print.OnSheet != nil {
			if err := options.Print.OnSheet(sheetCtx, sheet.Index, back, imp.editor, pageIdx); err != nil {
				return err
			}
		}
		return nil
	}
	streamOpts := buildXPSStreamReadOptions(options, coreOpts)
	if options.Import.Strict {
		streamOpts.Warning = nil
	} else {
		streamOpts.Warning = func(diag xpsgo.Diagnostic) {
			imp.addWarning(Diagnostic{Part: diag.Part, Element: diag.Element, Message: diag.Message})
		}
	}
	streamOpts.OnCoreProperties = func(_ context.Context, cp *xpsgo.CoreProperties) error {
		props = cp
		return nil
	}
	printOpts := &xpsgo.StreamPrintOptions{
		Stream:   streamOpts,
		Plan:     plan,
		PinParts: options.Print.PinParts,
		OnSheet: func(sheetCtx context.Context, sheet *xpsgo.StreamPrintSheet) error {
			if err := convertSide(sheetCtx, sheet, sheet.Sheet.Front, false); err != nil {
				return err
			}
			if sheet.Sheet.Back != nil {
				if err := convertSide(sheetCtx, sheet, *sheet.Sheet.Back, true); err != nil {
					return err
				}
			}
			return nil
		},
		OnComplete: func(_ context.Context, summary xpsgo.StreamPrintSummary) error {
			if !options.Import.Strict {
				for _, diag := range summary.Diagnostics {
					imp.addWarning(Diagnostic{Part: diag.Part, Element: diag.Element, Message: diag.Message})
				}
			}
			return nil
		},
	}
	mergePropsDiagnostics := func() {
		if props != nil {
			for _, diag := range props.Diagnostics {
				imp.addWarning(Diagnostic{Document: 1, Part: diag.Part, Element: diag.Element, Message: diag.Message})
			}
		}
	}
	if err := xpsgo.ConsumeStreamPrintPlan(ctx, stream, printOpts); err != nil {
		mergePropsDiagnostics()
		return nil, imp.report, fmt.Errorf("consume XPS print plan stream: %w", err)
	}
	mergePropsDiagnostics()
	if imp.report.Pages == 0 {
		return nil, imp.report, fmt.Errorf("XPS print plan stream produced no pages")
	}
	applyXPSCoreProperties(&imp.editor.Info, props)
	keep = true
	return imp.editor, imp.report, nil
}

// recordStreamCanvasChildrenAnchors 为局部光栅化跳过的Canvas子树补录内部命名元素锚点
// 入参: elems 子元素列表, parentMat 父矩阵, localIdx 本地页索引
func (p *xpsImporter) recordStreamCanvasChildrenAnchors(elems []xpsgo.Element, parentMat xpsgo.Matrix, localIdx int) {
	for _, elem := range elems {
		switch v := elem.(type) {
		case *xpsgo.Canvas:
			mat := parentMat
			if v.RenderTransform != nil {
				mat = codecxps.Multiply(mat, *v.RenderTransform)
			}
			if v.Name != "" {
				p.streamAnchors[v.Name] = append(p.streamAnchors[v.Name], xpsStreamAnchor{pageIdx: localIdx})
			}
			p.recordStreamCanvasChildrenAnchors(v.Elements, mat, localIdx)
		case *xpsgo.Path:
			if v.Name == "" {
				continue
			}
			mat := parentMat
			if v.RenderTransform != nil {
				mat = codecxps.Multiply(mat, *v.RenderTransform)
			}
			anchor := xpsStreamAnchor{pageIdx: localIdx}
			if bounds, ok := codecxps.GeometryBounds(v.Data, mat); ok {
				anchor.hasPos = true
				anchor.x = bounds.X * codecxps.MMPerUnit
				anchor.y = bounds.Y * codecxps.MMPerUnit
			}
			p.streamAnchors[v.Name] = append(p.streamAnchors[v.Name], anchor)
		case *xpsgo.Glyphs:
			if v.Name == "" {
				continue
			}
			mat := parentMat
			if v.RenderTransform != nil {
				mat = codecxps.Multiply(mat, *v.RenderTransform)
			}
			pt := codecxps.ApplyPoint(mat, v.Origin)
			p.streamAnchors[v.Name] = append(p.streamAnchors[v.Name], xpsStreamAnchor{
				pageIdx: localIdx,
				hasPos:  true,
				x:       pt.X * codecxps.MMPerUnit,
				y:       pt.Y * codecxps.MMPerUnit,
			})
		}
	}
}

// resolveDeferredStreamLinks 在全流消费结束后回填前向内部跳转热区并追加至对应OFD页面
// 入参: ctx 取消Context
// 返回: error 对象提交错误
func (p *xpsImporter) resolveDeferredStreamLinks(ctx context.Context) error {
	if len(p.deferredLinks) == 0 {
		return nil
	}
	byPage := make(map[int][]GraphicObject)
	var pageOrder []int
	for _, item := range p.deferredLinks {
		if item.pageIdx < 0 || item.pageIdx >= len(p.editor.pages) {
			continue
		}
		actions := p.resolveStreamLinkAction(item.basePart, item.uri)
		if len(actions) == 0 {
			continue
		}
		fillFalse := false
		strokeFalse := false
		wStr := codecxps.FormatNumbers(item.box.W)
		hStr := codecxps.FormatNumbers(item.box.H)
		hotspot := PathObject{
			Boundary:        codecxps.FormatNumbers(item.box.X, item.box.Y, item.box.W, item.box.H),
			Fill:            &fillFalse,
			Stroke:          &strokeFalse,
			AbbreviatedData: fmt.Sprintf("M 0 0 L %s 0 L %s %s L 0 %s C", wStr, wStr, hStr, hStr),
			Actions:         actions,
			Clips:           item.clips,
		}
		if _, exists := byPage[item.pageIdx]; !exists {
			pageOrder = append(pageOrder, item.pageIdx)
		}
		byPage[item.pageIdx] = append(byPage[item.pageIdx], GraphicObject{Type: "PathObject", PathObject: &hotspot})
		p.report.PathObjects++
		p.report.Links += len(actions)
	}
	p.deferredLinks = nil
	if len(byPage) == 0 {
		return nil
	}
	val := &editorValidation{Editor: p.editor}
	for _, pageIdx := range pageOrder {
		if err := val.appendOwnedObjects(ctx, pageIdx, byPage[pageIdx]); err != nil {
			return err
		}
	}
	return nil
}
