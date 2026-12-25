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

//go:build !wasm || js

package webui

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/ofdgo"
)

// printPageBoxFromJS 解析打印布局规划中的单页尺寸，x与y省略时默认0
// 入参: item 页面尺寸对象
// 返回: ofdgo.Box 页面区域, error 格式错误
func printPageBoxFromJS(item platformValue) (ofdgo.Box, error) {
	if isNilValue(item) || item.Type() != platformTypeObject {
		return ofdgo.Box{}, fmt.Errorf("invalid page box")
	}
	var x, y float64
	if xv := item.Get("x"); !isNilValue(xv) {
		if xv.Type() != platformTypeNumber {
			return ofdgo.Box{}, fmt.Errorf("invalid page box")
		}
		x = xv.Float()
	}
	if yv := item.Get("y"); !isNilValue(yv) {
		if yv.Type() != platformTypeNumber {
			return ofdgo.Box{}, fmt.Errorf("invalid page box")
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
		return ofdgo.Box{}, fmt.Errorf("invalid page box")
	}
	return ofdgo.Box{X: x, Y: y, W: wv.Float(), H: hv.Float()}, nil
}

// planPrint 按页面尺寸与排版选项计算打印布局，不创建打印快照也不修改会话状态
// 入参: args 页面尺寸数组或null沿用当前文档、排版选项
// 返回: any 纸面布局, error 参数或排版错误
func (e *businessEngine) planPrint(args []platformValue) (any, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("missing print plan arguments")
	}
	var pages []ofdgo.Box
	if isNilValue(args[0]) {
		if e.currentSession == nil || e.currentSession.doc == nil {
			return nil, fmt.Errorf("ofd document is not opened")
		}
		count := len(e.currentSession.doc.Pages.Page)
		pages = make([]ofdgo.Box, count)
		for i := range count {
			box, err := e.currentSession.pageBox(i, nil)
			if err != nil {
				return nil, err
			}
			pages[i] = box
		}
	} else {
		if !isArrayValue(args[0]) {
			return nil, fmt.Errorf("invalid print pages")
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
	var options ofdgo.PrintOptions
	if !isNilValue(args[1]) {
		if args[1].Type() != platformTypeObject || isArrayValue(args[1]) {
			return nil, fmt.Errorf("invalid print options")
		}
		if err := json.Unmarshal([]byte(platformJSON(args[1])), &options); err != nil {
			return nil, err
		}
	}
	layout, err := ofdgo.PlanPrint(pages, options)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(layout)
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
		return nil, fmt.Errorf("ofd document is not opened")
	}
	var options ofdgo.PrintOptions
	if err := json.Unmarshal([]byte(platformJSON(args[0])), &options); err != nil {
		return nil, err
	}
	ctx := e.operationContext()
	if len(args) > 1 {
		operation := e.newOutputContext(args[1])
		defer operation.cancel()
		ctx = operation
	}
	source := e.currentSession.Renderer
	var document *ofdgo.PrintDocument
	var err error
	if e.currentEditor == nil {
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
	data, err := json.Marshal(document.Layout())
	if err != nil {
		return nil, err
	}
	return successResult(platformParseJSON(data)), nil
}

// layoutPrint 在既有快照上调整排版，预览期间不重复复制源包
// 入参: args 新排版选项及可选输出任务标识
// 返回: any 新纸面布局, error 状态、权限或排版错误
func (e *businessEngine) layoutPrint(args []platformValue) (any, error) {
	if e.printDocument == nil || len(args) == 0 {
		return nil, fmt.Errorf("print document is not prepared")
	}
	var options ofdgo.PrintOptions
	if err := json.Unmarshal([]byte(platformJSON(args[0])), &options); err != nil {
		return nil, err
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
	data, err := json.Marshal(next.Layout())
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
		return nil, fmt.Errorf("print document is not prepared")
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
		return nil, fmt.Errorf("print document is not prepared")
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
		return nil, fmt.Errorf("unsupported print image format %q", format)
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
		return nil, fmt.Errorf("print document is not prepared")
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
		return nil, fmt.Errorf("missing output callback")
	}
	ctx := e.operationContext()
	if len(args) > 1 && args[1].Type() == platformTypeFunction {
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
		return nil, fmt.Errorf("print document is not prepared")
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
		return nil, fmt.Errorf("missing output callback")
	}
	ctx := e.operationContext()
	if len(args) > 1 && args[1].Type() == platformTypeFunction {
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
		return nil, fmt.Errorf("unsupported print export format %q", format)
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
	if e.printDocument != nil {
		err := e.printDocument.Close()
		e.printDocument = nil
		if err != nil {
			return nil, err
		}
	}
	return successResult(nil), nil
}
