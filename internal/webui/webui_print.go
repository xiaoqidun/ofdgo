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

//go:build !wasm || js

package webui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/ofdgo"
)

// xlsxPrintOptions 保存前端打印弹窗传入的电子表格排版覆盖选项
type xlsxPrintOptions struct {
	layout        string
	autoLandscape bool
}

// xlsxPagedPrintKey 标识未编辑整表模式XLSX回退分页打印缓存的配置指纹
type xlsxPagedPrintKey struct {
	sourceInput                 *ofdgo.Input
	fontGen                     uint64
	compatibility               ofdgo.CompatibilityOptions
	compression                 ofdgo.CompressionOptions
	dpi                         float64
	backends                    ofdgo.RenderBackends
	renderAnnotations           bool
	svgPathMerge                ofdgo.SVGPathMergeOptions
	fontDirs                    string
	excelFitToWidth             int
	excelAutoLandscape          bool
	excelShowGridLinesSet       bool
	excelShowGridLines          bool
	excelEvaluateAutoFilter     bool
	excelEvaluateFormulasOnOpen bool
	sheetFilter                 []string
	showCommentsSet             bool
	showComments                bool
	sourceFileName              string
}

// xlsxPagedPrintCache 并发安全缓存未编辑整表模式XLSX对应的分页打印阅读器与页面尺寸
type xlsxPagedPrintCache struct {
	mu     sync.Mutex
	key    xlsxPagedPrintKey
	reader *ofdgo.Reader
	boxes  []ofdgo.Box
	valid  bool
	closed bool
}

// printPageBoxFromJS 解析打印布局规划中的单页尺寸，x与y省略时默认0
// 入参: item 页面尺寸对象
// 返回: ofdgo.Box 页面区域, error 格式错误
func printPageBoxFromJS(item platformValue) (ofdgo.Box, error) {
	if isNilValue(item) || item.Type() != platformTypeObject {
		return ofdgo.Box{}, fmt.Errorf("页面尺寸参数无效")
	}
	var x, y float64
	if xv := item.Get("x"); !isNilValue(xv) {
		if xv.Type() != platformTypeNumber {
			return ofdgo.Box{}, fmt.Errorf("页面尺寸参数无效")
		}
		x = xv.Float()
	}
	if yv := item.Get("y"); !isNilValue(yv) {
		if yv.Type() != platformTypeNumber {
			return ofdgo.Box{}, fmt.Errorf("页面尺寸参数无效")
		}
		y = yv.Float()
	}
	wv := item.Get("w")
	if isNilValue(wv) {
		wv = item.Get("width")
	}
	hv := item.Get("h")
	if isNilValue(hv) {
		hv = item.Get("height")
	}
	if wv.Type() != platformTypeNumber || hv.Type() != platformTypeNumber {
		return ofdgo.Box{}, fmt.Errorf("页面尺寸参数无效")
	}
	return ofdgo.Box{X: x, Y: y, W: wv.Float(), H: hv.Float()}, nil
}

// parsePrintOptionsFromJS 解析标准打印排版选项及可选的电子表格排版覆盖项
// 入参: value 前端传入的打印选项对象
// 返回: ofdgo.PrintOptions 标准打印选项, xlsxPrintOptions 电子表格排版选项, error 参数错误
func parsePrintOptionsFromJS(value platformValue) (ofdgo.PrintOptions, xlsxPrintOptions, error) {
	if isNilValue(value) {
		return ofdgo.PrintOptions{}, xlsxPrintOptions{}, nil
	}
	if value.Type() != platformTypeObject || isArrayValue(value) {
		return ofdgo.PrintOptions{}, xlsxPrintOptions{}, fmt.Errorf("打印选项无效")
	}
	var options ofdgo.PrintOptions
	if err := json.Unmarshal([]byte(platformJSON(value)), &options); err != nil {
		return ofdgo.PrintOptions{}, xlsxPrintOptions{}, err
	}
	var excelOpts xlsxPrintOptions
	if lv := value.Get("excelLayout"); !isNilValue(lv) {
		if lv.Type() != platformTypeString {
			return ofdgo.PrintOptions{}, xlsxPrintOptions{}, fmt.Errorf("电子表格打印排版方式无效")
		}
		layout := strings.TrimSpace(lv.String())
		switch layout {
		case "":
		case "fitWidth", "paged", "sheet":
			excelOpts.layout = layout
		default:
			return ofdgo.PrintOptions{}, xlsxPrintOptions{}, fmt.Errorf("电子表格打印排版方式无效")
		}
	}
	if av := value.Get("excelAutoLandscape"); !isNilValue(av) {
		if av.Type() != platformTypeBoolean {
			return ofdgo.PrintOptions{}, xlsxPrintOptions{}, fmt.Errorf("电子表格自动横向参数无效")
		}
		excelOpts.autoLandscape = av.Bool()
	}
	if excelOpts.layout == "sheet" {
		excelOpts.autoLandscape = false
	}
	return options, excelOpts, nil
}

// usesSheet 判断当前打印请求是否直接使用当前整表预览页面而不重排分页
// 返回: bool 是否使用整表页面
func (o xlsxPrintOptions) usesSheet() bool {
	return o.layout == "sheet"
}

// applyToImport 将电子表格打印排版选项合并至分页导入配置中
// 入参: base 源会话的OOX导入选项
// 返回: ofdgo.OOXImportOptions 合并后的分页导入选项
func (o xlsxPrintOptions) applyToImport(base ofdgo.OOXImportOptions) ofdgo.OOXImportOptions {
	out := cloneWebUIOOXImportOptions(base)
	out.ExcelSheetLayout = ofdgo.OOXSheetLayoutPaged
	switch o.layout {
	case "fitWidth":
		out.ExcelFitToWidth = 1
		out.ExcelAutoLandscape = o.autoLandscape
	case "paged":
		out.ExcelFitToWidth = 0
		out.ExcelAutoLandscape = o.autoLandscape
	default:
		if o.autoLandscape {
			out.ExcelAutoLandscape = true
		}
	}
	return out
}

// equal 判断两个XLSX分页打印配置指纹是否完全一致
// 入参: other 待比较配置指纹
// 返回: bool 是否一致
func (k xlsxPagedPrintKey) equal(other xlsxPagedPrintKey) bool {
	return k.sourceInput == other.sourceInput && k.fontGen == other.fontGen && k.compatibility.Normalize() == other.compatibility.Normalize() && k.compression == other.compression && k.dpi == other.dpi && sameRenderBackends(k.backends, other.backends) && k.renderAnnotations == other.renderAnnotations && k.svgPathMerge == other.svgPathMerge && k.fontDirs == other.fontDirs && k.excelFitToWidth == other.excelFitToWidth && k.excelAutoLandscape == other.excelAutoLandscape && k.excelShowGridLinesSet == other.excelShowGridLinesSet && k.excelShowGridLines == other.excelShowGridLines && k.excelEvaluateAutoFilter == other.excelEvaluateAutoFilter && k.excelEvaluateFormulasOnOpen == other.excelEvaluateFormulasOnOpen && slices.Equal(k.sheetFilter, other.sheetFilter) && k.showCommentsSet == other.showCommentsSet && k.showComments == other.showComments && k.sourceFileName == other.sourceFileName
}

// reset 释放当前缓存的分页打印阅读器并允许后续再次打印时重建
// 返回: error 阅读器关闭错误
func (c *xlsxPagedPrintCache) reset() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	reader := c.reader
	c.reader = nil
	c.boxes = nil
	c.valid = false
	c.mu.Unlock()
	if reader != nil {
		return reader.Close()
	}
	return nil
}

// closePermanent 永久关闭分页打印缓存并阻止滞后构建结果重新入驻
// 返回: error 阅读器关闭错误
func (c *xlsxPagedPrintCache) closePermanent() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	c.closed = true
	reader := c.reader
	c.reader = nil
	c.boxes = nil
	c.valid = false
	c.mu.Unlock()
	if reader != nil {
		return reader.Close()
	}
	return nil
}

// uneditedSheetXLSXPrintSource 判断当前会话是否为未编辑的整表模式XLSX源文档并返回其原始输入源
// 返回: *ofdgo.Input 原始XLSX输入源, bool 是否应自动回退纸张分页打印
func (e *businessEngine) uneditedSheetXLSXPrintSource() (*ofdgo.Input, bool) {
	sess := e.currentSession
	if sess == nil || sess.Renderer == nil {
		return nil, false
	}
	if sess.sourceOOXImport.ExcelSheetLayout != ofdgo.OOXSheetLayoutSheet {
		return nil, false
	}
	if e.editorEncryptionSet || sess.editorEncryptionSet {
		return nil, false
	}
	if e.currentEditor != nil {
		if e.currentEditor.Revision() != 0 || e.currentEditor.FontRevision() != 0 || e.currentEditor.CanUndo() {
			return nil, false
		}
	}
	sourceInput := sess.sourceInput
	sourceFormat := sess.sourceFormat
	if sourceInput == nil && e.source != nil {
		sourceInput = e.source.input
		sourceFormat = e.source.format
	}
	if sourceInput == nil || sourceFormat != ofdgo.FormatXLSX {
		return nil, false
	}
	return sourceInput, true
}

// xlsxPagedPrintRendererOptions 组装复用当前会话字体、兼容、后端、压缩与DPI的分页打印渲染选项
// 返回: []ofdgo.RendererOption 渲染器选项切片, string 字体目录拼接键
func (e *businessEngine) xlsxPagedPrintRendererOptions() ([]ofdgo.RendererOption, string) {
	sess := e.currentSession
	source := sess.Renderer
	dirs, sources := source.FontSources()
	if e.source == nil && sess.sourceFontFS == nil && len(sess.sourceFontNames) != 0 && (e.loadFont != nil || e.sourceFont.Type() == platformTypeFunction) {
		fontCallback := e.sourceFont
		sources = append(slices.Clone(sources), ofdgo.NewLazyFontFS(sess.sourceFontNames, func(name string) ([]byte, error) {
			if e.loadFont != nil {
				return e.loadFont(name)
			}
			return e.loadConversionFont(fontCallback, name)
		}))
	}
	opts := []ofdgo.RendererOption{
		ofdgo.WithRenderBackends(source.Backends()),
		ofdgo.WithRenderCompatibility(source.Compatibility()),
		ofdgo.WithCompression(source.Compression()),
		ofdgo.WithSVGPathMerge(source.SVGPathMerge()),
		ofdgo.WithAnnotations(source.RenderAnnotations()),
	}
	if source.DPI() > 0 {
		opts = append(opts, ofdgo.WithDPI(source.DPI()))
	}
	if len(dirs) > 0 {
		opts = append(opts, ofdgo.WithFontDirs(dirs...))
	}
	if len(sources) > 0 {
		opts = append(opts, ofdgo.WithFontFS(sources...))
	}
	return opts, strings.Join(dirs, "\x00")
}

// xlsxPagedPrintKey 生成未编辑整表模式XLSX分页打印缓存的当前配置指纹
// 入参: sourceInput 原始XLSX输入源, fontDirsKey 字体目录拼接键, importOpts 本次生效的OOX导入选项
// 返回: xlsxPagedPrintKey 配置指纹
func (e *businessEngine) xlsxPagedPrintKey(sourceInput *ofdgo.Input, fontDirsKey string, importOpts ofdgo.OOXImportOptions) xlsxPagedPrintKey {
	sess := e.currentSession
	source := sess.Renderer
	return xlsxPagedPrintKey{
		sourceInput:                 sourceInput,
		fontGen:                     sess.fontGen,
		compatibility:               source.Compatibility(),
		compression:                 source.Compression(),
		dpi:                         source.DPI(),
		backends:                    source.Backends(),
		renderAnnotations:           source.RenderAnnotations(),
		svgPathMerge:                source.SVGPathMerge(),
		fontDirs:                    fontDirsKey,
		excelFitToWidth:             importOpts.ExcelFitToWidth,
		excelAutoLandscape:          importOpts.ExcelAutoLandscape,
		excelShowGridLinesSet:       importOpts.ExcelShowGridLines != nil,
		excelShowGridLines:          importOpts.ExcelShowGridLines != nil && *importOpts.ExcelShowGridLines,
		excelEvaluateAutoFilter:     importOpts.ExcelEvaluateAutoFilter,
		excelEvaluateFormulasOnOpen: importOpts.ExcelEvaluateFormulasOnOpen,
		sheetFilter:                 slices.Clone(importOpts.SheetFilter),
		showCommentsSet:             importOpts.ShowComments != nil,
		showComments:                importOpts.ShowComments != nil && *importOpts.ShowComments,
		sourceFileName:              strings.TrimSpace(importOpts.SourceFileName),
	}
}

// buildXLSXPagedPrintReader 按指定分页导入选项导入未编辑XLSX并提取全部页面物理尺寸
// 入参: ctx 取消上下文, sourceInput 原始XLSX输入源, rendererOpts 渲染器选项, ooxImport 生效的OOX导入选项
// 返回: *ofdgo.Reader 分页打印阅读器, []ofdgo.Box 页面物理尺寸列表, error 导入或读取错误
func (e *businessEngine) buildXLSXPagedPrintReader(ctx context.Context, sourceInput *ofdgo.Input, rendererOpts []ofdgo.RendererOption, ooxImport ofdgo.OOXImportOptions) (*ofdgo.Reader, []ofdgo.Box, error) {
	sess := e.currentSession
	var srcPwd []byte
	if len(e.sourcePassword) > 0 {
		srcPwd = slices.Clone(e.sourcePassword)
		defer clear(srcPwd)
	}
	importOpts := ofdgo.ImportOptions{
		Runtime:          e.runtime,
		InputFormat:      ofdgo.FormatXLSX,
		Password:         srcPwd,
		PasswordUTF8:     true,
		SkipHiddenSlides: sess.sourceSkipHiddenSlides,
		Compression:      sess.Renderer.Compression(),
		OOXImport:        ooxImport,
		RendererOptions:  rendererOpts,
	}
	if e.sourceDecrypter != nil || len(srcPwd) > 0 {
		importOpts.Credentials = &ofdgo.Credentials{Password: srcPwd, Decrypter: e.sourceDecrypter}
	}
	imp, err := ofdgo.NewImporter(ctx, sourceInput, importOpts)
	if err != nil {
		return nil, nil, err
	}
	defer imp.Close()
	ed, _, err := imp.Finish(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer ed.Close()
	reader, err := ed.Reader(ctx)
	if err != nil {
		return nil, nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = reader.Close()
		}
	}()
	doc, err := reader.DocStructureContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	areas, err := reader.PageAreasContext(ctx, doc.Pages.Page)
	if err != nil {
		return nil, nil, err
	}
	renderer := ofdgo.NewRenderer(reader, rendererOpts...)
	boxes := make([]ofdgo.Box, len(areas))
	for i, area := range areas {
		box, boxErr := renderer.PageBoxContext(ctx, &ofdgo.PageContent{Area: area})
		if boxErr != nil {
			return nil, nil, boxErr
		}
		boxes[i] = box
	}
	keep = true
	return reader, boxes, nil
}

// withXLSXPagedPrint 命中或构建会话级XLSX分页打印缓存并在互斥保护下执行消费回调
// 入参: ctx 取消上下文, sourceInput 原始XLSX输入源, excelOpts 电子表格打印排版选项, fn 消费分页阅读器、页面尺寸与渲染选项的回调
// 返回: error 导入或回调错误
func (e *businessEngine) withXLSXPagedPrint(ctx context.Context, sourceInput *ofdgo.Input, excelOpts xlsxPrintOptions, fn func(*ofdgo.Reader, []ofdgo.Box, []ofdgo.RendererOption) error) error {
	rendererOpts, fontDirsKey := e.xlsxPagedPrintRendererOptions()
	ooxImport := excelOpts.applyToImport(e.currentSession.sourceOOXImport)
	key := e.xlsxPagedPrintKey(sourceInput, fontDirsKey, ooxImport)
	cache := e.currentSession.xlsxPagedPrint
	if cache == nil {
		reader, boxes, err := e.buildXLSXPagedPrintReader(ctx, sourceInput, rendererOpts, ooxImport)
		if err != nil {
			return err
		}
		defer reader.Close()
		return fn(reader, boxes, rendererOpts)
	}
	cache.mu.Lock()
	if cache.valid && !cache.closed && cache.reader != nil && cache.key.equal(key) {
		err := fn(cache.reader, cache.boxes, rendererOpts)
		cache.mu.Unlock()
		return err
	}
	cache.mu.Unlock()
	reader, boxes, err := e.buildXLSXPagedPrintReader(ctx, sourceInput, rendererOpts, ooxImport)
	if err != nil {
		return err
	}
	cache.mu.Lock()
	if cache.closed {
		cache.mu.Unlock()
		_ = reader.Close()
		return fmt.Errorf("OFD文档已关闭")
	}
	if cache.valid && cache.reader != nil && cache.key.equal(key) {
		err = fn(cache.reader, cache.boxes, rendererOpts)
		cache.mu.Unlock()
		_ = reader.Close()
		return err
	}
	oldReader := cache.reader
	cache.key = key
	cache.reader = reader
	cache.boxes = boxes
	cache.valid = true
	err = fn(cache.reader, cache.boxes, rendererOpts)
	cache.mu.Unlock()
	if oldReader != nil {
		_ = oldReader.Close()
	}
	return err
}

// planPrint 按页面尺寸与排版选项计算打印布局，不创建打印快照也不修改会话状态
// 入参: args 页面尺寸数组或null沿用当前文档、排版选项
// 返回: any 纸面布局, error 参数或排版错误
func (e *businessEngine) planPrint(args []platformValue) (any, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("缺少打印排版规划参数")
	}
	options, excelOpts, err := parsePrintOptionsFromJS(args[1])
	if err != nil {
		return nil, err
	}
	var pages []ofdgo.Box
	if isNilValue(args[0]) {
		if e.currentSession == nil || e.currentSession.doc == nil {
			return nil, fmt.Errorf("OFD文档未打开")
		}
		if sourceInput, ok := e.uneditedSheetXLSXPrintSource(); ok && !excelOpts.usesSheet() {
			if err := e.withXLSXPagedPrint(e.operationContext(), sourceInput, excelOpts, func(_ *ofdgo.Reader, boxes []ofdgo.Box, _ []ofdgo.RendererOption) error {
				pages = slices.Clone(boxes)
				return nil
			}); err != nil {
				return nil, err
			}
		} else {
			count := len(e.currentSession.doc.Pages.Page)
			pages = make([]ofdgo.Box, count)
			for i := range count {
				box, err := e.currentSession.pageBox(i, nil)
				if err != nil {
					return nil, err
				}
				pages[i] = box
			}
		}
	} else {
		if !isArrayValue(args[0]) {
			return nil, fmt.Errorf("打印页面列表无效")
		}
		n := args[0].Length()
		pages = make([]ofdgo.Box, n)
		for i := range n {
			item := args[0].Index(i)
			box, err := printPageBoxFromJS(item)
			if err != nil {
				return nil, err
			}
			pages[i] = box
		}
	}
	layout, err := ofdgo.PlanPrint(pages, options)
	if err != nil {
		return nil, err
	}
	data, err := MarshalJSON(layout)
	if err != nil {
		return nil, err
	}
	return successResult(platformParseJSON(data)), nil
}

// preparePrint 从当前编辑入口创建独立打印快照，业务选项由公开库统一校验
// 入参: args 排版选项及可选输出任务标识
// 返回: any 纸面布局, error 快照、权限或排版错误
func (e *businessEngine) preparePrint(args []platformValue) (any, error) {
	if e.currentSession == nil || len(args) == 0 {
		return nil, fmt.Errorf("OFD文档未打开")
	}
	options, excelOpts, err := parsePrintOptionsFromJS(args[0])
	if err != nil {
		return nil, err
	}
	ctx := e.operationContext()
	if len(args) > 1 {
		operation := e.newOutputContext(args[1])
		defer operation.cancel()
		ctx = operation
	}
	source := e.currentSession.Renderer
	if options.Contents == "" && source != nil && !source.RenderAnnotations() {
		options.Contents = ofdgo.PrintContentsDocument
	}
	var document *ofdgo.PrintDocument
	var appliedExcelOpts xlsxPrintOptions
	if sourceInput, ok := e.uneditedSheetXLSXPrintSource(); ok {
		appliedExcelOpts = excelOpts
		if !excelOpts.usesSheet() {
			err = e.withXLSXPagedPrint(ctx, sourceInput, excelOpts, func(reader *ofdgo.Reader, _ []ofdgo.Box, rendererOpts []ofdgo.RendererOption) error {
				renderer := ofdgo.NewRenderer(reader, rendererOpts...)
				var prepErr error
				document, prepErr = renderer.PreparePrint(ctx, options)
				return prepErr
			})
		} else {
			document, err = source.PreparePrint(ctx, options)
		}
	} else if e.currentEditor == nil {
		document, err = source.PreparePrint(ctx, options)
	} else {
		if err = e.currentEditor.EnsureComplete(ctx); err != nil {
			return nil, err
		}
		var reader *ofdgo.Reader
		reader, err = e.currentEditor.Reader(ctx)
		if err != nil {
			return nil, err
		}
		defer func() {
			if reader != nil {
				_ = reader.Close()
			}
		}()
		mismatch, mismatchErr := e.editorTargetMismatch()
		if mismatchErr != nil {
			return nil, mismatchErr
		}
		if mismatch {
			docIndex := e.currentSession.Reader.DocumentIndex()
			verID, verErr := e.currentSession.Reader.DocumentVersionID()
			if verErr != nil {
				return nil, verErr
			}
			if reader.DocumentIndex() != docIndex {
				next, docErr := reader.DocumentContext(ctx, docIndex)
				if docErr != nil {
					return nil, docErr
				}
				_ = reader.Close()
				reader = next
			}
			curVer, curVerErr := reader.DocumentVersionID()
			if curVerErr != nil {
				return nil, curVerErr
			}
			if curVer != verID {
				next, switchErr := reader.DocumentVersionContext(ctx, verID)
				if switchErr != nil {
					return nil, switchErr
				}
				_ = reader.Close()
				reader = next
			}
		}
		dirs, fonts := source.FontSources()
		renderer := ofdgo.NewRenderer(
			reader,
			ofdgo.WithRenderBackends(source.Backends()),
			ofdgo.WithRenderCompatibility(source.Compatibility()),
			ofdgo.WithCompression(source.Compression()),
			ofdgo.WithDPI(source.DPI()),
			ofdgo.WithSVGPathMerge(source.SVGPathMerge()),
			ofdgo.WithAnnotations(source.RenderAnnotations()),
			ofdgo.WithFontDirs(dirs...),
			ofdgo.WithFontFS(fonts...),
		)
		document, err = renderer.PreparePrint(ctx, options)
	}
	if err != nil {
		return nil, err
	}
	if e.printDocument != nil {
		_ = e.printDocument.Close()
	}
	e.printDocument = document
	e.printExcelOpts = appliedExcelOpts
	data, err := MarshalJSON(document.Layout())
	if err != nil {
		return nil, err
	}
	return successResult(platformParseJSON(data)), nil
}

// layoutPrint 在既有快照上调整排版，预览期间不重复复制源包；电子表格排版切换时自动重建快照
// 入参: args 新排版选项及可选输出任务标识
// 返回: any 新纸面布局, error 状态、权限或排版错误
func (e *businessEngine) layoutPrint(args []platformValue) (any, error) {
	if e.printDocument == nil || len(args) == 0 {
		return nil, fmt.Errorf("打印文档尚未准备就绪")
	}
	options, excelOpts, err := parsePrintOptionsFromJS(args[0])
	if err != nil {
		return nil, err
	}
	if _, ok := e.uneditedSheetXLSXPrintSource(); ok && excelOpts != e.printExcelOpts {
		return e.preparePrint(args)
	}
	if options.Contents == "" && e.currentSession != nil && e.currentSession.Renderer != nil && !e.currentSession.Renderer.RenderAnnotations() {
		options.Contents = ofdgo.PrintContentsDocument
	}
	ctx := e.operationContext()
	if len(args) > 1 {
		operation := e.newOutputContext(args[1])
		defer operation.cancel()
		ctx = operation
	}
	next, err := e.printDocument.Reconfigure(ctx, options)
	if err != nil {
		return nil, err
	}
	_ = e.printDocument.Close()
	e.printDocument = next
	data, err := MarshalJSON(next.Layout())
	if err != nil {
		return nil, err
	}
	return successResult(platformParseJSON(data)), nil
}

// printSide 按需输出一个纸面，不使用阅读区缓存或缩略图
// 入参: args 零基纸面索引及可选输出任务标识
// 返回: any 内嵌资源的SVG纸面, error 状态或渲染错误
func (e *businessEngine) printSide(args []platformValue) (any, error) {
	if e.printDocument == nil || len(args) == 0 {
		return nil, fmt.Errorf("打印文档尚未准备就绪")
	}
	ctx := e.operationContext()
	if len(args) > 1 {
		operation := e.newOutputContext(args[1])
		defer operation.cancel()
		ctx = operation
	}
	var output bytes.Buffer
	if err := e.printDocument.WriteSVG(ctx, args[0].Int(), &output); err != nil {
		return nil, err
	}
	return successResult(map[string]any{"svg": output.String()}), nil
}

// printSideImage 按指定DPI输出单个打印纸面的光栅图像字节，支持PNG与JPEG格式
// 入参: args 零基纸面索引及可选DPI、图像格式、JPEG质量和取消检查回调
// 返回: any 图像字节、媒体类型及像素宽高, error 状态、参数或渲染错误
func (e *businessEngine) printSideImage(args []platformValue) (any, error) {
	if e.printDocument == nil || len(args) == 0 {
		return nil, fmt.Errorf("打印文档尚未准备就绪")
	}
	side := args[0].Int()
	dpi := 0.0
	format := "png"
	quality := 0
	ctx := e.operationContext()
	if len(args) > 1 && !isNilValue(args[1]) {
		if args[1].Type() == platformTypeFunction {
			operation := e.newOutputContext(args[1])
			defer operation.cancel()
			ctx = operation
		} else if args[1].Type() == platformTypeNumber {
			dpi = args[1].Float()
		}
	}
	if len(args) > 2 && !isNilValue(args[2]) {
		if args[2].Type() == platformTypeFunction {
			operation := e.newOutputContext(args[2])
			defer operation.cancel()
			ctx = operation
		} else if args[2].Type() == platformTypeString {
			if value := strings.ToLower(strings.TrimSpace(args[2].String())); value != "" {
				format = value
			}
		}
	}
	if len(args) > 3 && !isNilValue(args[3]) {
		if args[3].Type() == platformTypeFunction {
			operation := e.newOutputContext(args[3])
			defer operation.cancel()
			ctx = operation
		} else if args[3].Type() == platformTypeNumber {
			quality = args[3].Int()
		}
	}
	if len(args) > 4 && args[4].Type() == platformTypeFunction {
		operation := e.newOutputContext(args[4])
		defer operation.cancel()
		ctx = operation
	}
	img, err := e.printDocument.RenderImage(ctx, side, dpi)
	if err != nil {
		return nil, err
	}
	var output bytes.Buffer
	var mime string
	switch format {
	case "png":
		mime = "image/png"
		err = gfxgo.EncodePNGContext(ctx, &output, img, gfxgo.PNGEncodeOptions{CompressionLevel: 5, TextChunks: webuiPNGTextChunks})
	case "jpg", "jpeg":
		mime = "image/jpeg"
		q := 75
		if quality > 0 {
			q = min(100, quality)
		}
		err = gfxgo.EncodeJPEGContext(ctx, &output, img, gfxgo.JPEGEncodeOptions{Quality: q, ExtraSegments: webuiJPEGExtraSegments})
	default:
		return nil, fmt.Errorf("不支持的打印图像格式%q", format)
	}
	if err != nil {
		return nil, err
	}
	bounds := img.Bounds()
	return successResult(map[string]any{"bytes": bytesToJS(output.Bytes()), "mime": mime, "width": bounds.Dx(), "height": bounds.Dy()}), nil
}

// printHTML 流式输出不含应用脚本的独立打印HTML文档
// 入参: args 可选标题、数据写出回调及可选取消检查回调
// 返回: any 结果及媒体类型, error 状态或输出错误
func (e *businessEngine) printHTML(args []platformValue) (any, error) {
	if e.printDocument == nil {
		return nil, fmt.Errorf("打印文档尚未准备就绪")
	}
	title := ""
	if len(args) > 0 {
		if args[0].Type() == platformTypeString {
			title = args[0].String()
			args = args[1:]
		} else if isNilValue(args[0]) {
			args = args[1:]
		}
	}
	if len(args) == 0 || args[0].Type() != platformTypeFunction {
		return nil, fmt.Errorf("缺少输出回调函数")
	}
	ctx := e.operationContext()
	if len(args) > 1 && !isNilValue(args[1]) {
		operation := e.newOutputContext(args[1])
		defer operation.cancel()
		ctx = operation
	}
	writer := bufio.NewWriterSize(exportWriter{ctx: ctx, write: args[0]}, 1<<20)
	if err := e.printDocument.WriteHTML(ctx, writer, title); err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	return successResult(map[string]any{"mime": "text/html; charset=utf-8"}), nil
}

// printPDF 流式输出和预览相同的打印布局，支持PDF、XPS与OpenXPS格式另存或交给第三方打印系统
// 入参: args 可选格式标识、数据写出回调及可选取消检查回调
// 返回: any 结果及媒体类型, error 状态、格式或输出错误
func (e *businessEngine) printPDF(args []platformValue) (any, error) {
	if e.printDocument == nil {
		return nil, fmt.Errorf("打印文档尚未准备就绪")
	}
	format := "pdf"
	if len(args) > 0 {
		if args[0].Type() == platformTypeString {
			if value := strings.ToLower(strings.TrimSpace(args[0].String())); value != "" {
				format = value
			}
			args = args[1:]
		} else if isNilValue(args[0]) {
			args = args[1:]
		}
	}
	if len(args) == 0 || args[0].Type() != platformTypeFunction {
		return nil, fmt.Errorf("缺少输出回调函数")
	}
	ctx := e.operationContext()
	if len(args) > 1 && !isNilValue(args[1]) {
		operation := e.newOutputContext(args[1])
		defer operation.cancel()
		ctx = operation
	}
	writer := bufio.NewWriterSize(exportWriter{ctx: ctx, write: args[0]}, 1<<20)
	var err error
	var mime string
	switch format {
	case "pdf":
		mime = "application/pdf"
		err = e.printDocument.WritePDF(ctx, writer)
	case "xps":
		mime = "application/vnd.ms-xpsdocument"
		err = e.printDocument.WriteXPS(ctx, writer)
	case "oxps", "openxps":
		mime = "application/oxps"
		err = e.printDocument.WriteOpenXPS(ctx, writer)
	default:
		return nil, fmt.Errorf("不支持的打印导出格式%q", format)
	}
	if err != nil {
		return nil, err
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	return successResult(map[string]any{"mime": mime}), nil
}

// discardPrint 释放当前打印快照，可重复调用
// 入参: _ 忽略参数
// 返回: any 空结果, error 资源释放错误
func (e *businessEngine) discardPrint(_ []platformValue) (any, error) {
	var err error
	if e.printDocument != nil {
		err = e.printDocument.Close()
		e.printDocument = nil
	}
	e.printExcelOpts = xlsxPrintOptions{}
	if e.currentSession != nil && e.currentSession.xlsxPagedPrint != nil {
		err = errors.Join(err, e.currentSession.xlsxPagedPrint.reset())
	}
	if err != nil {
		return nil, err
	}
	return successResult(nil), nil
}
