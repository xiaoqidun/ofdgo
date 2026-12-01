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
	"io"

	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// XPSStreamOptions 配置前向流式XPS或OpenXPS导入与虚拟打印机拼版消费参数
// Print为nil时按源文档原页序调用xpsgo.ConsumeStream转换；Print非nil时调用xpsgo.ConsumeStreamPrintPlan按物理纸面拼版转换
// PinParts指定流式消费全程锁定的常驻资源部件URI列表，OnSheet可选接收每个拼版物理纸面完成后的扩展回调
type XPSStreamOptions struct {
	Import   XPSImportOptions
	Stream   xpsgo.StreamReadOptions
	Print    *xpsgo.PrintPlanOptions
	PinParts []string
	OnSheet  func(ctx context.Context, sheetIndex int, back bool, editor *Editor, pageIndex int) error
}

// ConvertXPSStream 从前向不可回溯流实时转换XPS或OpenXPS（含虚拟打印机PrintTicket拼版）并写入OFD输出流
// 入参: ctx 取消上下文, stream 前向输入流, output OFD输出流, options 流式导入选项
// 返回: XPSImportReport 导入报告, error 转换或写出错误
func ConvertXPSStream(ctx context.Context, stream io.Reader, output io.Writer, options XPSStreamOptions) (XPSImportReport, error) {
	editor, report, err := ImportXPSStream(ctx, stream, options)
	if err != nil {
		return XPSImportReport{}, err
	}
	defer editor.Close()
	if err := ctx.Err(); err != nil {
		return XPSImportReport{}, err
	}
	_, err = editor.WriteToWithOptions(ctx, output, WriteOptions{Compression: options.Import.Compression})
	return report, err
}

// ImportXPSStream 从前向不可回溯流导入XPS或OpenXPS为独立OFD编辑文档，支持PrintTicket流式拼版
// 入参: ctx 取消上下文, stream 前向输入流, options 流式导入选项
// 返回: *Editor 独立编辑文档, XPSImportReport 导入报告, error 导入错误
func ImportXPSStream(ctx context.Context, stream io.Reader, options XPSStreamOptions) (*Editor, XPSImportReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if stream == nil {
		return nil, XPSImportReport{}, fmt.Errorf("missing XPS stream")
	}
	if options.Import.Resources == nil {
		options.Import.Resources, _ = NewResources(ResourceOptions{})
	}
	ctx = options.Import.Resources.context(ctx)
	if err := options.Import.Compression.Validate(); err != nil {
		return nil, XPSImportReport{}, err
	}
	if !finite(options.Import.RasterDPI) || options.Import.RasterDPI < 0 {
		return nil, XPSImportReport{}, fmt.Errorf("invalid XPS raster DPI")
	}
	renderer := NewRenderer(&Reader{resources: options.Import.Resources}, options.Import.RendererOptions...)
	if options.Import.RasterDPI != 0 {
		renderer.dpi = options.Import.RasterDPI
	}
	rasterDPI := renderer.dpi
	if options.Import.RasterDPI == 0 && options.Import.Compression.Mode == CompressionLossy && options.Import.Compression.ImageDPI() > 0 {
		rasterDPI = min(rasterDPI, float64(options.Import.Compression.ImageDPI()))
	}
	if options.Print != nil {
		return importXPSStreamPrintPlan(ctx, stream, options, renderer, rasterDPI)
	}
	return importXPSStreamDirect(ctx, stream, options, renderer, rasterDPI)
}

// newXPSStreamImporter 创建流式导入使用的干净编辑器与场景导入状态
// 入参: ctx 取消上下文, options 导入选项, renderer 渲染器配置, rasterDPI 光栅回退精度
// 返回: *xpsImporter 导入器状态
func newXPSStreamImporter(ctx context.Context, options XPSImportOptions, renderer *Renderer, rasterDPI float64) *xpsImporter {
	editor := NewEditor()
	editor.runtimeResources = options.Resources
	editor.SetRenderBackends(renderer.Backends())
	editor.fontDirs, editor.fontFS = renderer.FontSources()
	editor.fontSourcesCache = renderer.fontSourcesCache
	return &xpsImporter{
		resources:     options.Resources,
		ctx:           ctx,
		editor:        editor,
		renderer:      renderer,
		pagePartIndex: make(map[string]int),
		streamAnchors: make(map[string]xpsStreamAnchor),
		rasterDPI:     rasterDPI,
		strict:        options.Strict,
		compression:   options.Compression,
		fonts:         make(map[string]*xpsImportedFont),
		fontByHash:    make(map[[32]byte]*xpsImportedFont),
		images:        make(map[string]string),
		imageByHash:   make(map[[32]byte]string),
		colorSpaces:   make(map[[32]byte]string),
		warningSeen:   make(map[XPSDiagnostic]bool),
		report:        XPSImportReport{Documents: 1},
	}
}

// importXPSStreamDirect 通过xpsgo.ConsumeStream按页序前向消费并转换为OFD文档
// 入参: ctx 取消上下文, stream 前向输入流, options 流式选项, renderer 渲染器配置, rasterDPI 光栅回退精度
// 返回: *Editor 编辑文档, XPSImportReport 报告, error 错误
func importXPSStreamDirect(ctx context.Context, stream io.Reader, options XPSStreamOptions, renderer *Renderer, rasterDPI float64) (*Editor, XPSImportReport, error) {
	var docs []*xpsImporter
	docByIndex := make(map[int]*xpsImporter)
	var detectedFormat string
	var props *xpsgo.CoreProperties
	var propsWarnings []XPSDiagnostic
	propsChecked := false
	outlines := make(map[int]*xpsgo.DocumentStructure)
	cleanup := func() {
		for _, imp := range docs {
			if imp != nil && imp.editor != nil {
				_ = imp.editor.Close()
			}
		}
	}
	coreOpts := xpsgo.CorePropertiesOptions{RelaxInvalidDates: !options.Import.Strict}
	userOnCore := options.Stream.OnCoreProperties
	userOnStruct := options.Stream.OnDocumentStructure
	streamOpts := options.Stream
	streamOpts.CoreProperties = coreOpts
	streamOpts.OnCoreProperties = func(cbCtx context.Context, cp *xpsgo.CoreProperties) error {
		props = cp
		propsChecked = true
		if userOnCore != nil {
			return userOnCore(cbCtx, cp)
		}
		return nil
	}
	streamOpts.OnDocumentStructure = func(cbCtx context.Context, docIdx int, ds *xpsgo.DocumentStructure) error {
		if ds != nil {
			outlines[docIdx] = ds
		}
		if userOnStruct != nil {
			return userOnStruct(cbCtx, docIdx, ds)
		}
		return nil
	}
	streamOpts.OnPage = func(pageCtx context.Context, sp *xpsgo.StreamPage) error {
		if detectedFormat == "" {
			detectedFormat = xpsFormatString(sp.Format())
		}
		if !propsChecked {
			cp, cpErr := sp.CorePropertiesWithOptions(pageCtx, &coreOpts)
			if cpErr != nil {
				if options.Import.Strict {
					return cpErr
				}
				propsWarnings = append(propsWarnings, XPSDiagnostic{Message: cpErr.Error()})
				propsChecked = true
			} else if cp != nil {
				props = cp
				propsChecked = true
			}
		}
		docIdx := max(0, sp.DocumentIndex())
		if options.Import.ExtractDocument && docIdx != options.Import.DocumentIndex {
			return nil
		}
		imp := docByIndex[docIdx]
		if imp == nil {
			imp = newXPSStreamImporter(pageCtx, options.Import, renderer, rasterDPI)
			imp.docIndex = docIdx
			imp.format = detectedFormat
			imp.report.Format = detectedFormat
			docByIndex[docIdx] = imp
			docs = append(docs, imp)
		}
		imp.ctx = pageCtx
		imp.source = sp.SceneSource()
		if _, ok := outlines[docIdx]; !ok {
			if ds, err := sp.DocumentStructure(pageCtx); err == nil && ds != nil {
				outlines[docIdx] = ds
			}
		}
		w, h := sp.Reference.Width, sp.Reference.Height
		if header, err := sp.PageHeader(pageCtx); err == nil && header != nil {
			if header.Width > 0 {
				w = header.Width
			}
			if header.Height > 0 {
				h = header.Height
			}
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
		imp.pageIDs = append(imp.pageIDs, imp.editor.pages[localIdx].ID)
		imp.pagePartIndex[sp.Part()] = localIdx
		imp.recordStreamPageAnchors(pageCtx, sp, localIdx)
		conv := &xpsSceneConverter{importer: imp, ctx: pageCtx, pageIndex: localIdx}
		walkOpts := &xpsgo.WalkOptions{
			ExpandVisualBrush:      true,
			ExpandTiledVisualBrush: false,
			ResolveGlyphOutlines:   true,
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
		return nil
	}
	if err := xpsgo.ConsumeStream(ctx, stream, &streamOpts); err != nil {
		cleanup()
		return nil, XPSImportReport{}, fmt.Errorf("consume XPS stream: %w", err)
	}
	if len(docs) == 0 {
		return nil, XPSImportReport{}, fmt.Errorf("XPS stream contains no pages")
	}
	mainImp := docs[0]
	mainImp.report.Format = detectedFormat
	for _, w := range propsWarnings {
		mainImp.addWarning(w)
	}
	if props != nil {
		for _, diag := range props.Diagnostics {
			mainImp.addWarning(XPSDiagnostic{Document: mainImp.docIndex + 1, Part: diag.Part, Element: diag.Element, Message: diag.Message})
		}
	}
	applyXPSCoreProperties(&mainImp.editor.Info, props)
	if err := mainImp.resolveDeferredStreamLinks(ctx); err != nil {
		cleanup()
		return nil, XPSImportReport{}, err
	}
	if ds := outlines[mainImp.docIndex]; ds != nil && ds.Outline != nil {
		_ = mainImp.applyDocumentOutline(ctx, ds.Part, ds.Outline)
	}
	for i := 1; i < len(docs); i++ {
		sub := docs[i]
		applyXPSCoreProperties(&sub.editor.Info, props)
		if err := sub.resolveDeferredStreamLinks(ctx); err != nil {
			cleanup()
			return nil, XPSImportReport{}, err
		}
		if ds := outlines[sub.docIndex]; ds != nil && ds.Outline != nil {
			_ = sub.applyDocumentOutline(ctx, ds.Part, ds.Outline)
		}
		subReader, err := sub.editor.Reader(ctx)
		if err != nil {
			cleanup()
			return nil, XPSImportReport{}, err
		}
		_, importErr := mainImp.editor.ImportDocumentsContext(ctx, subReader, []int{0}, mainImp.editor.DocumentCount(), DocumentImportOptions{})
		_ = subReader.Close()
		_ = sub.editor.Close()
		sub.editor = nil
		if importErr != nil {
			cleanup()
			return nil, XPSImportReport{}, importErr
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
	}
	return mainImp.editor, mainImp.report, nil
}

// importXPSStreamPrintPlan 通过xpsgo.ConsumeStreamPrintPlan流式消费PrintTicket拼版物理纸面并转换为OFD
// 入参: ctx 取消上下文, stream 前向输入流, options 流式拼版选项, renderer 渲染器配置, rasterDPI 光栅回退精度
// 返回: *Editor 编辑文档, XPSImportReport 报告, error 错误
func importXPSStreamPrintPlan(ctx context.Context, stream io.Reader, options XPSStreamOptions, renderer *Renderer, rasterDPI float64) (*Editor, XPSImportReport, error) {
	imp := newXPSStreamImporter(ctx, options.Import, renderer, rasterDPI)
	keep := false
	defer func() {
		if !keep && imp.editor != nil {
			_ = imp.editor.Close()
		}
	}()
	convertSide := func(sheetCtx context.Context, sheet *xpsgo.StreamPrintSheet, side xpsgo.PrintSide, back bool) error {
		if imp.format == "" {
			imp.format = xpsFormatString(sheet.Format())
			imp.report.Format = imp.format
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
		conv := &xpsSceneConverter{importer: imp, ctx: sheetCtx, pageIndex: pageIdx}
		walkOpts := &xpsgo.WalkOptions{
			ExpandVisualBrush:      true,
			ExpandTiledVisualBrush: false,
			ResolveGlyphOutlines:   true,
			IncludeInvisible:       true,
			RenderFallbackDPI:      rasterDPI,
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
		if options.OnSheet != nil {
			if err := options.OnSheet(sheetCtx, sheet.Index, back, imp.editor, pageIdx); err != nil {
				return err
			}
		}
		return nil
	}
	printOpts := &xpsgo.StreamPrintOptions{
		Stream:   options.Stream,
		Plan:     *options.Print,
		PinParts: options.PinParts,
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
			for _, diag := range summary.Diagnostics {
				imp.addWarning(XPSDiagnostic{Part: diag.Part, Element: diag.Element, Message: diag.Message})
			}
			return nil
		},
	}
	if err := xpsgo.ConsumeStreamPrintPlan(ctx, stream, printOpts); err != nil {
		return nil, XPSImportReport{}, fmt.Errorf("consume XPS print plan stream: %w", err)
	}
	if imp.report.Pages == 0 {
		return nil, XPSImportReport{}, fmt.Errorf("XPS print plan stream produced no pages")
	}
	keep = true
	return imp.editor, imp.report, nil
}

// recordStreamPageAnchors 采集流式页面及其命名元素的页序与坐标，供目录与跳转动作解析
// 入参: ctx 取消上下文, sp 当前流式页面, localIdx 本地页索引
func (p *xpsImporter) recordStreamPageAnchors(ctx context.Context, sp *xpsgo.StreamPage, localIdx int) {
	page, err := sp.Page(ctx)
	if err != nil || page == nil {
		return
	}
	if page.Name != "" {
		p.streamAnchors[page.Name] = xpsStreamAnchor{pageIdx: localIdx}
	}
	var walk func(elems []xpsgo.Element, parentMat xpsgo.Matrix)
	walk = func(elems []xpsgo.Element, parentMat xpsgo.Matrix) {
		for _, elem := range elems {
			switch v := elem.(type) {
			case *xpsgo.Canvas:
				mat := parentMat
				if v.RenderTransform != nil {
					mat = codecxps.Multiply(mat, *v.RenderTransform)
				}
				if v.Name != "" {
					p.streamAnchors[v.Name] = xpsStreamAnchor{pageIdx: localIdx}
				}
				walk(v.Elements, mat)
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
				p.streamAnchors[v.Name] = anchor
			case *xpsgo.Glyphs:
				if v.Name == "" {
					continue
				}
				mat := parentMat
				if v.RenderTransform != nil {
					mat = codecxps.Multiply(mat, *v.RenderTransform)
				}
				pt := codecxps.ApplyPoint(mat, v.Origin)
				p.streamAnchors[v.Name] = xpsStreamAnchor{
					pageIdx: localIdx,
					hasPos:  true,
					x:       pt.X * codecxps.MMPerUnit,
					y:       pt.Y * codecxps.MMPerUnit,
				}
			}
		}
	}
	walk(page.Elements, codecxps.Identity())
}

// resolveDeferredStreamLinks 在全流消费结束后回填前向内部跳转热区并追加至对应OFD页面
// 入参: ctx 取消上下文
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
		byPage[item.pageIdx] = append(byPage[item.pageIdx], GraphicObject{Type: "PathObject", PathObject: hotspot})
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
