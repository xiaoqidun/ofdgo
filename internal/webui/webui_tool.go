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
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/xiaoqidun/ofdgo"
)

// toolFileOutput 保存多文件输出场景下的单个生成文件元信息与内容
type toolFileOutput struct {
	name      string
	extension string
	mime      string
	data      []byte
}

// stitchStreamDirWriter 按流首魔数延迟确定拼图流式写盘的目标扩展名，区分裸单图与多图ZIP
type stitchStreamDirWriter struct {
	dir        OutputDirWriter
	baseName   string
	defaultExt string
	sniffZIP   bool
	head       [4]byte
	headLen    int
	finalName  string
	wc         io.WriteCloser
	size       int64
	closed     bool
}

// toolPaperFromJS 从前端选项对象读取与新建文档对齐的纸张规格参数
// 入参: raw 纸张选项对象
// 返回: ofdgo.PaperOptions 规范化纸张配置
func toolPaperFromJS(raw platformValue) ofdgo.PaperOptions {
	if isNilValue(raw) || raw.Type() != platformTypeObject {
		return ofdgo.PaperOptions{}
	}
	opts := ofdgo.PaperOptions{
		Preset:    ofdgo.PaperPreset(optionalString(raw.Get("preset"))),
		Direction: ofdgo.PaperDirection(optionalString(raw.Get("direction"))),
	}
	if v := raw.Get("width"); v.Type() == platformTypeNumber {
		opts.Width = v.Float()
	}
	if v := raw.Get("height"); v.Type() == platformTypeNumber {
		opts.Height = v.Float()
	}
	if v := raw.Get("margin"); v.Type() == platformTypeNumber {
		opts.Margin = v.Float()
	}
	if v := raw.Get("dpi"); v.Type() == platformTypeNumber {
		opts.DPI = v.Float()
	}
	return opts
}

// toolOutlinesToJS 递归将引擎目录树转换为前端JSON结构
// 入参: nodes 目录节点切片
// 返回: []any 前端数组结构
func toolOutlinesToJS(nodes []ofdgo.OutlineNode) []any {
	if len(nodes) == 0 {
		return []any{}
	}
	out := make([]any, len(nodes))
	for i, n := range nodes {
		item := map[string]any{
			"title": n.Title,
			"page":  n.Page,
			"level": n.Level,
		}
		if len(n.Children) > 0 {
			item["children"] = toolOutlinesToJS(n.Children)
		}
		out[i] = item
	}
	return out
}

// toolFilesToJS 将多文件写出列表打包为含Uint8Array载荷的前端结果数组
// 入参: files 生成文件列表
// 返回: []any 前端对象数组
func toolFilesToJS(files []toolFileOutput) []any {
	out := make([]any, len(files))
	for i, f := range files {
		out[i] = map[string]any{
			"name":      f.name,
			"extension": f.extension,
			"mime":      f.mime,
			"size":      len(f.data),
			"bytes":     bytesToJS(f.data),
		}
	}
	return out
}

// toolOptionalInt 读取可选整数字段，缺省、非数字或非有限值时返回默认值
// 入参: v 平台参数值, fallback 默认值
// 返回: int 整数结果
func toolOptionalInt(v platformValue, fallback int) int {
	if v.Type() == platformTypeNumber {
		f := v.Float()
		if !math.IsNaN(f) && !math.IsInf(f, 0) && f >= float64(math.MinInt32) && f <= float64(math.MaxInt32) {
			return int(f)
		}
	}
	return fallback
}

// toolOptionalFloat 读取可选浮点字段，缺省、非数字或非有限值时返回默认值
// 入参: v 平台参数值, fallback 默认值
// 返回: float64 浮点结果
func toolOptionalFloat(v platformValue, fallback float64) float64 {
	if v.Type() == platformTypeNumber {
		f := v.Float()
		if !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f
		}
	}
	return fallback
}

// toolIntSliceFromJS 读取整数数组参数
// 入参: v 平台数组值
// 返回: []int 整数切片
func toolIntSliceFromJS(v platformValue) []int {
	if !isArrayValue(v) || v.Length() == 0 {
		return nil
	}
	out := make([]int, 0, v.Length())
	for i := 0; i < v.Length(); i++ {
		if el := v.Index(i); el.Type() == platformTypeNumber {
			f := el.Float()
			if !math.IsNaN(f) && !math.IsInf(f, 0) && f >= float64(math.MinInt32) && f <= float64(math.MaxInt32) {
				out = append(out, int(f))
			}
		}
	}
	return out
}

// toolDiagnosticsToJS 将引擎诊断警告列表转换为前端JSON数组结构
// 入参: list 诊断切片
// 返回: []any 前端数组
func toolDiagnosticsToJS(list []ofdgo.Diagnostic) []any {
	if len(list) == 0 {
		return []any{}
	}
	out := make([]any, len(list))
	for i, d := range list {
		item := map[string]any{"message": d.Message}
		if d.Document != 0 {
			item["document"] = d.Document
		}
		if d.Page != 0 {
			item["page"] = d.Page
		}
		if d.Offset != 0 {
			item["offset"] = d.Offset
		}
		if d.Part != "" {
			item["part"] = d.Part
		}
		if d.Element != "" {
			item["element"] = d.Element
		}
		out[i] = item
	}
	return out
}

// toolOnFileCallback 提取选项对象中可选的流式单文件回调函数
// 入参: settings 前端配置对象
// 返回: platformValue 回调函数值, bool 是否提供了有效回调
func toolOnFileCallback(settings platformValue) (platformValue, bool) {
	if isNilValue(settings) || settings.Type() != platformTypeObject {
		return platformNull(), false
	}
	fn := settings.Get("onFile")
	if isNilValue(fn) || fn.Type() != platformTypeFunction {
		return platformNull(), false
	}
	return fn, true
}

// invokeToolOnFileDefault 默认同步调用流式单文件回调，供原生与测试环境使用
// 入参: ctx 取消上下文, fn 回调函数, name 文件名, ext 扩展名, mime 媒体类型, data 文件字节, index 零基序号, total 总数（未知时为0）
// 返回: error 取消或回调执行错误
func invokeToolOnFileDefault(ctx context.Context, fn platformValue, name, ext, mime string, data []byte, index, total int) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	payload := map[string]any{
		"name":      name,
		"extension": ext,
		"mime":      mime,
		"bytes":     bytesToJS(data),
		"size":      len(data),
		"index":     index,
		"total":     total,
	}
	_, err := invokePlatform(fn, payload)
	return err
}

// toolRendererOptions 收集当前引擎与会话已注册的字体目录、字体文件系统及渲染后端供拼拆复用
// 入参: backends 可选显式渲染后端覆盖
// 返回: []ofdgo.RendererOption 渲染器配置选项列表
func (e *businessEngine) toolRendererOptions(backends *ofdgo.RenderBackends) []ofdgo.RendererOption {
	var opts []ofdgo.RendererOption
	if len(e.fontDirs) > 0 {
		opts = append(opts, ofdgo.WithFontDirs(e.fontDirs...))
	}
	if e.batchFontFS != nil {
		opts = append(opts, ofdgo.WithFontFS(e.batchFontFS))
	}
	if e.currentSession != nil && e.currentSession.Renderer != nil {
		dirs, sources := e.currentSession.Renderer.FontSources()
		if len(dirs) > 0 {
			opts = append(opts, ofdgo.WithFontDirs(dirs...))
		}
		if len(sources) > 0 {
			opts = append(opts, ofdgo.WithFontFS(sources...))
		}
	}
	if backends != nil {
		opts = append(opts, ofdgo.WithRenderBackends(*backends))
	}
	return opts
}

// toolRenderBackends 解析前端传入或当前会话选定的渲染后端组合
// 入参: settings 前端配置对象
// 返回: *ofdgo.RenderBackends 渲染后端指针, error 后端名称错误
func (e *businessEngine) toolRenderBackends(settings platformValue) (*ofdgo.RenderBackends, error) {
	if !isNilValue(settings) && settings.Type() == platformTypeObject {
		if name := optionalString(settings.Get("backend")); name != "" {
			b, err := ofdgo.NewRenderBackends(name)
			if err != nil {
				return nil, fmt.Errorf("不支持的渲染后端%q", name)
			}
			return &b, nil
		}
	}
	if e.currentSession != nil && e.currentSession.Renderer != nil {
		b := e.currentSession.Renderer.Backends()
		return &b, nil
	}
	return nil, nil
}

// toolCredentialsFromJS 校验并解析可选凭据对象，非对象参数返回明确错误
// 入参: credVal 凭据字段值
// 返回: *ofdgo.Credentials 凭据指针（缺省时为nil）, error 参数错误
func (e *businessEngine) toolCredentialsFromJS(credVal platformValue) (*ofdgo.Credentials, error) {
	if isNilValue(credVal) {
		return nil, nil
	}
	if credVal.Type() != platformTypeObject {
		return nil, fmt.Errorf("凭据参数格式无效")
	}
	cred, err := e.credentialsFromJS(credVal)
	if err != nil {
		return nil, err
	}
	return &cred, nil
}

// toolProbe 探测文档或全格式图像的页数、格式、子文档数、每页尺寸与目录树
// 入参: args 输入源与可选配置对象
// 返回: any 探测结果对象, error 探测或取消错误
func (e *businessEngine) toolProbe(args []platformValue) (any, error) {
	if len(args) < 1 || isNilValue(args[0]) {
		return nil, fmt.Errorf("缺少待探测的输入文件")
	}
	input, err := e.inputFromValue(args[0])
	if err != nil {
		return nil, err
	}
	defer input.Close()
	opts := ofdgo.ProbeOptions{
		Runtime:       e.runtime,
		Compatibility: e.compatibility,
	}
	if len(args) > 1 && !isNilValue(args[1]) && args[1].Type() == platformTypeObject {
		s := args[1]
		opts.InputFormat = optionalString(s.Get("inputFormat"))
		opts.DocumentIndex = toolOptionalInt(s.Get("documentIndex"), 0)
		cred, cErr := e.toolCredentialsFromJS(s.Get("credentials"))
		if cErr != nil {
			return nil, cErr
		}
		if cred != nil {
			defer clear(cred.Password)
			opts.Credentials = cred
			opts.PasswordUTF8 = true
		}
	}
	info, err := ofdgo.ProbeSource(e.operationContext(), input, opts)
	if err != nil {
		return nil, err
	}
	sizes := make([]any, len(info.PageSizes))
	for i, sz := range info.PageSizes {
		sizes[i] = map[string]any{
			"width":       sz.WidthMM,
			"height":      sz.HeightMM,
			"pixelWidth":  sz.PixelWidth,
			"pixelHeight": sz.PixelHeight,
		}
	}
	return successResult(map[string]any{
		"format":        info.Format,
		"isImage":       info.IsImage,
		"pages":         info.Pages,
		"documentCount": info.DocumentCount,
		"bytes":         info.Bytes,
		"encrypted":     info.Encrypted,
		"pageSizes":     sizes,
		"outlines":      toolOutlinesToJS(info.Outlines),
	}), nil
}

// toolThumb 按需渲染指定页的PNG缩略图，供页面编排与可视化切刀视图懒加载
// 入参: args 输入源、零基页码及可选尺寸配置对象
// 返回: any 缩略图字节与MIME, error 渲染或取消错误
func (e *businessEngine) toolThumb(args []platformValue) (any, error) {
	if len(args) < 2 || isNilValue(args[0]) {
		return nil, fmt.Errorf("缺少缩略图渲染参数")
	}
	input, err := e.inputFromValue(args[0])
	if err != nil {
		return nil, err
	}
	defer input.Close()
	if args[1].Type() != platformTypeNumber {
		return nil, fmt.Errorf("页码参数无效")
	}
	pageFloat := args[1].Float()
	if math.IsNaN(pageFloat) || math.IsInf(pageFloat, 0) || pageFloat != math.Trunc(pageFloat) || pageFloat < 0 || pageFloat > float64(math.MaxInt32) {
		return nil, fmt.Errorf("页码参数%v超出范围", pageFloat)
	}
	pageIndex := int(pageFloat)
	var thumbSettings platformValue
	if len(args) > 2 {
		thumbSettings = args[2]
	}
	backends, err := e.toolRenderBackends(thumbSettings)
	if err != nil {
		return nil, err
	}
	opts := ofdgo.ThumbnailOptions{
		MaxSide:         200,
		Runtime:         e.runtime,
		Compatibility:   e.compatibility,
		RendererOptions: e.toolRendererOptions(backends),
	}
	if len(args) > 2 && !isNilValue(args[2]) && args[2].Type() == platformTypeObject {
		s := args[2]
		opts.MaxSide = toolOptionalInt(s.Get("maxSide"), 200)
		opts.InputFormat = optionalString(s.Get("inputFormat"))
		opts.DocumentIndex = toolOptionalInt(s.Get("documentIndex"), 0)
		cred, cErr := e.toolCredentialsFromJS(s.Get("credentials"))
		if cErr != nil {
			return nil, cErr
		}
		if cred != nil {
			defer clear(cred.Password)
			opts.Credentials = cred
			opts.PasswordUTF8 = true
		}
	}
	data, mime, err := ofdgo.RenderThumbnail(e.operationContext(), input, pageIndex, opts)
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{
		"mime":  mime,
		"bytes": bytesToJS(data),
	}), nil
}

// toolMerge 执行全格式文档与图像合并，返回成品文件字节与统计报告
// 入参: args 输入项数组与合并选项对象
// 返回: any 合并结果字节与统计, error 合并或取消错误
func (e *businessEngine) toolMerge(args []platformValue) (any, error) {
	if len(args) < 2 || !isArrayValue(args[0]) {
		return nil, fmt.Errorf("缺少合并参数")
	}
	itemsArg := args[0]
	settings := args[1]
	count := itemsArg.Length()
	items := make([]ofdgo.MergeItem, count)
	var cleanups []func()
	defer func() {
		for _, fn := range cleanups {
			fn()
		}
	}()
	for i := range count {
		entry := itemsArg.Index(i)
		if isNilValue(entry) || entry.Type() != platformTypeObject {
			return nil, fmt.Errorf("第%d个合并项参数无效", i+1)
		}
		input, err := e.inputFromValue(entry.Get("input"))
		if err != nil {
			return nil, fmt.Errorf("第%d个合并项读取失败：%w", i+1, err)
		}
		cleanups = append(cleanups, func() { _ = input.Close() })
		item := ofdgo.MergeItem{
			Name:          optionalString(entry.Get("name")),
			Input:         input,
			InputFormat:   optionalString(entry.Get("inputFormat")),
			DocumentIndex: toolOptionalInt(entry.Get("documentIndex"), 0),
			Pages:         toolIntSliceFromJS(entry.Get("pages")),
			PageRange:     optionalString(entry.Get("pageRange")),
			Rotate:        toolOptionalInt(entry.Get("rotate"), 0),
		}
		cred, cErr := e.toolCredentialsFromJS(entry.Get("credentials"))
		if cErr != nil {
			return nil, cErr
		}
		if cred != nil {
			cleanups = append(cleanups, func() { clear(cred.Password) })
			item.Credentials = cred
			item.PasswordUTF8 = true
		}
		items[i] = item
	}
	backends, err := e.toolRenderBackends(settings)
	if err != nil {
		return nil, err
	}
	opts := ofdgo.MergeOptions{
		OutputFormat:    ofdgo.FormatOFD,
		Runtime:         e.runtime,
		Compatibility:   e.compatibility,
		Backends:        backends,
		RendererOptions: e.toolRendererOptions(backends),
	}
	if !isNilValue(settings) && settings.Type() == platformTypeObject {
		if v := optionalString(settings.Get("format")); v != "" {
			opts.OutputFormat = v
		}
		opts.Structure = ofdgo.MergeStructure(optionalString(settings.Get("structure")))
		opts.OutlineMode = ofdgo.MergeOutlineMode(optionalString(settings.Get("outlineMode")))
		opts.Paper = toolPaperFromJS(settings.Get("paper"))
		opts.PadEvenPages = optionalBool(settings.Get("padEvenPages"))
		opts.ContinuousPageNumbers = optionalBool(settings.Get("continuousPageNumbers"))
		opts.DPI = toolOptionalFloat(settings.Get("dpi"), 150)
		opts.AllowDecrypted = optionalBool(settings.Get("allowDecrypted"))
		if v := settings.Get("fontMode"); v.Type() == platformTypeNumber {
			f := v.Float()
			if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < 0 || f > float64(ofdgo.FontExternal) {
				return nil, fmt.Errorf("字体处理模式%v无效", f)
			}
			opts.FontMode = ofdgo.FontMode(int(f))
		}
		if compVal := settings.Get("compression"); !isNilValue(compVal) {
			if err := e.compressionFromJS(compVal, &opts.Compression); err != nil {
				return nil, err
			}
		}
		if pwdVal := settings.Get("outputPassword"); !isNilValue(pwdVal) {
			pwd, pErr := e.passwordBytesFromJS(pwdVal)
			if pErr != nil {
				return nil, pErr
			}
			if len(pwd) > 0 {
				cleanups = append(cleanups, func() { clear(pwd) })
				opts.OutputPassword = pwd
			}
		}
		if planVal := settings.Get("pagePlan"); isArrayValue(planVal) && planVal.Length() > 0 {
			plan := make([]ofdgo.MergePageSpec, planVal.Length())
			for i := 0; i < planVal.Length(); i++ {
				sp := planVal.Index(i)
				if isNilValue(sp) || sp.Type() != platformTypeObject {
					return nil, fmt.Errorf("第%d条页面编排参数无效", i+1)
				}
				plan[i] = ofdgo.MergePageSpec{
					ItemIndex: toolOptionalInt(sp.Get("itemIndex"), 0),
					PageIndex: toolOptionalInt(sp.Get("pageIndex"), 0),
					Rotate:    toolOptionalInt(sp.Get("rotate"), 0),
					Blank:     optionalBool(sp.Get("blank")),
					WidthMM:   toolOptionalFloat(sp.Get("width"), 0),
					HeightMM:  toolOptionalFloat(sp.Get("height"), 0),
				}
			}
			opts.PagePlan = plan
		}
	}
	ctx := e.operationContext()
	if dirWriter := outputDirWriterFromContext(ctx); dirWriter != nil {
		mergeName := "merged"
		if !isNilValue(settings) && settings.Type() == platformTypeObject {
			if v := strings.TrimSpace(optionalString(settings.Get("name"))); v != "" {
				mergeName = v
			}
		}
		targetExt := ofdgo.FormatExtension(opts.OutputFormat)
		finalName, wc, openErr := dirWriter.OpenWriter(outputFileNameWithExt(mergeName, targetExt))
		if openErr != nil {
			return nil, openErr
		}
		cw := &countingWriter{w: wc}
		rep, err := ofdgo.Merge(ctx, items, cw, opts)
		if err != nil {
			if aborter, ok := wc.(interface{ Abort() error }); ok {
				_ = aborter.Abort()
			} else {
				_ = wc.Close()
			}
			return nil, err
		}
		if closeErr := wc.Close(); closeErr != nil {
			return nil, closeErr
		}
		ext := ofdgo.FormatExtension(rep.OutputFormat)
		mime := ofdgo.FormatMIME(rep.OutputFormat)
		return successResult(map[string]any{
			"format":         rep.OutputFormat,
			"extension":      ext,
			"mime":           mime,
			"pages":          rep.Pages,
			"documents":      rep.Documents,
			"name":           finalName,
			"size":           cw.n,
			"written":        true,
			"files":          []any{map[string]any{"name": finalName, "extension": ext, "mime": mime, "size": cw.n, "written": true}},
			"streamedToDisk": true,
			"warnings":       toolDiagnosticsToJS(rep.Warnings),
		}), nil
	}
	var outBuf bytes.Buffer
	rep, err := ofdgo.Merge(ctx, items, &outBuf, opts)
	if err != nil {
		return nil, err
	}
	ext := ofdgo.FormatExtension(rep.OutputFormat)
	mime := ofdgo.FormatMIME(rep.OutputFormat)
	return successResult(map[string]any{
		"format":    rep.OutputFormat,
		"extension": ext,
		"mime":      mime,
		"pages":     rep.Pages,
		"documents": rep.Documents,
		"size":      outBuf.Len(),
		"bytes":     bytesToJS(outBuf.Bytes()),
		"warnings":  toolDiagnosticsToJS(rep.Warnings),
	}), nil
}

// toolSplit 执行拆分预算(planOnly)或8模式文档与图像拆分，支持打包ZIP与多文件目录双输出
// 入参: args 输入源与拆分选项对象
// 返回: any 预算计划或拆分产出文件集合, error 拆分或取消错误
func (e *businessEngine) toolSplit(args []platformValue) (any, error) {
	if len(args) < 2 || isNilValue(args[0]) {
		return nil, fmt.Errorf("缺少拆分参数")
	}
	input, err := e.inputFromValue(args[0])
	if err != nil {
		return nil, err
	}
	defer input.Close()
	settings := args[1]
	backends, err := e.toolRenderBackends(settings)
	if err != nil {
		return nil, err
	}
	opts := ofdgo.SplitOptions{
		Runtime:         e.runtime,
		Compatibility:   e.compatibility,
		Backends:        backends,
		RendererOptions: e.toolRendererOptions(backends),
	}
	var planOnly, archive bool
	if !isNilValue(settings) && settings.Type() == platformTypeObject {
		opts.Mode = ofdgo.SplitMode(optionalString(settings.Get("mode")))
		opts.Name = optionalString(settings.Get("name"))
		opts.InputFormat = optionalString(settings.Get("inputFormat"))
		opts.OutputFormat = optionalString(settings.Get("format"))
		opts.RangeExpr = optionalString(settings.Get("rangeExpr"))
		opts.PageCount = toolOptionalInt(settings.Get("pageCount"), 0)
		opts.PartCount = toolOptionalInt(settings.Get("partCount"), 0)
		opts.OutlineLevel = toolOptionalInt(settings.Get("outlineLevel"), 1)
		if mbVal := settings.Get("maxMB"); mbVal.Type() == platformTypeNumber {
			mb := mbVal.Float()
			if math.IsNaN(mb) || math.IsInf(mb, 0) || mb < 0 || mb*1024*1024 > float64(math.MaxInt64/2) {
				return nil, fmt.Errorf("分卷体积上限%v无效", mb)
			}
			if mb > 0 {
				opts.MaxBytes = int64(mb * 1024 * 1024)
			}
		} else if maxBytesVal := settings.Get("maxBytes"); maxBytesVal.Type() == platformTypeNumber {
			maxBytes := maxBytesVal.Float()
			if math.IsNaN(maxBytes) || math.IsInf(maxBytes, 0) || maxBytes < 0 || maxBytes > float64(math.MaxInt64/2) {
				return nil, fmt.Errorf("分卷字节上限%v无效", maxBytes)
			}
			if maxBytes > 0 {
				opts.MaxBytes = int64(maxBytes)
			}
		}
		opts.TilePreset = ofdgo.SplitTilePreset(optionalString(settings.Get("tilePreset")))
		opts.TileCols = toolOptionalInt(settings.Get("tileCols"), 0)
		opts.TileRows = toolOptionalInt(settings.Get("tileRows"), 0)
		opts.NamingPattern = optionalString(settings.Get("naming"))
		opts.DPI = toolOptionalFloat(settings.Get("dpi"), 150)
		opts.Quality = toolOptionalInt(settings.Get("quality"), 90)
		opts.DocumentIndex = toolOptionalInt(settings.Get("documentIndex"), 0)
		opts.KeepPassword = optionalBool(settings.Get("keepPassword"))
		opts.AllowDecrypted = optionalBool(settings.Get("allowDecrypted"))
		if rangesVal := settings.Get("ranges"); isArrayValue(rangesVal) && rangesVal.Length() > 0 {
			opts.Ranges = e.stringsFromJS(rangesVal)
		}
		planOnly = optionalBool(settings.Get("planOnly"))
		archive = optionalBool(settings.Get("archive"))
		if compVal := settings.Get("compression"); !isNilValue(compVal) {
			if err := e.compressionFromJS(compVal, &opts.Compression); err != nil {
				return nil, err
			}
		}
		if pwdVal := settings.Get("outputPassword"); !isNilValue(pwdVal) {
			outPwd, pErr := e.passwordBytesFromJS(pwdVal)
			if pErr != nil {
				return nil, pErr
			}
			if len(outPwd) > 0 {
				defer clear(outPwd)
				opts.OutputPassword = outPwd
			}
		}
		cred, cErr := e.toolCredentialsFromJS(settings.Get("credentials"))
		if cErr != nil {
			return nil, cErr
		}
		if cred != nil {
			defer clear(cred.Password)
			opts.Credentials = cred
			opts.PasswordUTF8 = true
		}
	}
	if planOnly {
		plans, err := ofdgo.PlanSplit(e.operationContext(), input, opts)
		if err != nil {
			return nil, err
		}
		list := make([]any, len(plans))
		for i, pl := range plans {
			pages := make([]any, len(pl.Pages))
			for j, p := range pl.Pages {
				pages[j] = p
			}
			list[i] = map[string]any{
				"index":          pl.Index,
				"name":           pl.Name,
				"title":          pl.Title,
				"pages":          pages,
				"rangeText":      pl.RangeText,
				"documentIndex":  pl.DocumentIndex,
				"estimatedBytes": pl.EstimatedBytes,
				"tileRow":        pl.TileRow,
				"tileCol":        pl.TileCol,
				"tileRows":       pl.TileRows,
				"tileCols":       pl.TileCols,
			}
		}
		return successResult(map[string]any{"plans": list}), nil
	}
	if archive {
		ctx := e.operationContext()
		if dirWriter := outputDirWriterFromContext(ctx); dirWriter != nil {
			zipBase := strings.TrimSpace(opts.Name)
			if zipBase == "" {
				zipBase = "split"
			}
			var rep ofdgo.SplitReport
			finalName, n, wErr := writeStreamToDir(dirWriter, outputFileNameWithExt(zipBase, "zip"), func(w io.Writer) error {
				var err error
				rep, err = ofdgo.Split(ctx, input, w, opts)
				return err
			})
			if wErr != nil {
				return nil, wErr
			}
			return successResult(map[string]any{
				"archive":        true,
				"format":         rep.OutputFormat,
				"extension":      "zip",
				"mime":           "application/zip",
				"count":          len(rep.Parts),
				"name":           finalName,
				"size":           n,
				"written":        true,
				"files":          []any{map[string]any{"name": finalName, "extension": "zip", "mime": "application/zip", "size": n, "written": true}},
				"streamedToDisk": true,
				"warnings":       toolDiagnosticsToJS(rep.Warnings),
			}), nil
		}
		var zipBuf bytes.Buffer
		rep, err := ofdgo.Split(ctx, input, &zipBuf, opts)
		if err != nil {
			return nil, err
		}
		return successResult(map[string]any{
			"archive":   true,
			"format":    rep.OutputFormat,
			"extension": "zip",
			"mime":      "application/zip",
			"count":     len(rep.Parts),
			"size":      zipBuf.Len(),
			"bytes":     bytesToJS(zipBuf.Bytes()),
			"warnings":  toolDiagnosticsToJS(rep.Warnings),
		}), nil
	}
	ctx := e.operationContext()
	if dirWriter := outputDirWriterFromContext(ctx); dirWriter != nil {
		var writtenFiles []any
		opts.PartOutput = func(part ofdgo.SplitPartInfo, export func(io.Writer) error) error {
			finalName, n, wErr := writeStreamToDir(dirWriter, outputFileNameWithExt(part.Name, part.Extension), export)
			if wErr != nil {
				return wErr
			}
			writtenFiles = append(writtenFiles, map[string]any{
				"name":      finalName,
				"extension": part.Extension,
				"mime":      part.MIME,
				"size":      n,
				"written":   true,
			})
			return nil
		}
		rep, err := ofdgo.Split(ctx, input, nil, opts)
		if err != nil {
			return nil, err
		}
		if writtenFiles == nil {
			writtenFiles = []any{}
		}
		return successResult(map[string]any{
			"archive":        false,
			"format":         rep.OutputFormat,
			"count":          len(writtenFiles),
			"files":          writtenFiles,
			"streamedToDisk": true,
			"warnings":       toolDiagnosticsToJS(rep.Warnings),
		}), nil
	}
	if onFileFn, hasOnFile := toolOnFileCallback(settings); hasOnFile {
		var streamedFiles []any
		idx := 0
		opts.PartOutput = func(part ofdgo.SplitPartInfo, export func(io.Writer) error) error {
			var buf bytes.Buffer
			if err := export(&buf); err != nil {
				return err
			}
			raw := buf.Bytes()
			n := len(raw)
			if err := toolOnFileInvoker(ctx, onFileFn, part.Name, part.Extension, part.MIME, raw, idx, 0); err != nil {
				return err
			}
			idx++
			streamedFiles = append(streamedFiles, map[string]any{
				"name":      part.Name,
				"extension": part.Extension,
				"mime":      part.MIME,
				"size":      n,
				"streamed":  true,
			})
			return nil
		}
		rep, err := ofdgo.Split(ctx, input, nil, opts)
		if err != nil {
			return nil, err
		}
		if streamedFiles == nil {
			streamedFiles = []any{}
		}
		return successResult(map[string]any{
			"archive":            false,
			"format":             rep.OutputFormat,
			"count":              len(streamedFiles),
			"files":              streamedFiles,
			"streamedToCallback": true,
			"warnings":           toolDiagnosticsToJS(rep.Warnings),
		}), nil
	}
	var files []toolFileOutput
	opts.PartOutput = func(part ofdgo.SplitPartInfo, export func(io.Writer) error) error {
		var buf bytes.Buffer
		if err := export(&buf); err != nil {
			return err
		}
		files = append(files, toolFileOutput{
			name:      part.Name,
			extension: part.Extension,
			mime:      part.MIME,
			data:      buf.Bytes(),
		})
		return nil
	}
	rep, err := ofdgo.Split(ctx, input, nil, opts)
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{
		"archive":  false,
		"format":   rep.OutputFormat,
		"count":    len(files),
		"files":    toolFilesToJS(files),
		"warnings": toolDiagnosticsToJS(rep.Warnings),
	}), nil
}

// toolStitch 执行竖拼、横拼长图与宫格N-Up拼版，返回单文件成品或分段文件集
// 入参: args 素材列表与拼图配置对象
// 返回: any 成品字节或文件列表, error 拼图或取消错误
func (e *businessEngine) toolStitch(args []platformValue) (any, error) {
	if len(args) < 2 || !isArrayValue(args[0]) {
		return nil, fmt.Errorf("缺少拼图参数")
	}
	itemsArg := args[0]
	settings := args[1]
	count := itemsArg.Length()
	items := make([]ofdgo.StitchItem, count)
	var cleanups []func()
	defer func() {
		for _, fn := range cleanups {
			fn()
		}
	}()
	for i := range count {
		entry := itemsArg.Index(i)
		if isNilValue(entry) || entry.Type() != platformTypeObject {
			return nil, fmt.Errorf("第%d个拼图素材参数无效", i+1)
		}
		input, err := e.inputFromValue(entry.Get("input"))
		if err != nil {
			return nil, fmt.Errorf("第%d个拼图素材读取失败：%w", i+1, err)
		}
		cleanups = append(cleanups, func() { _ = input.Close() })
		item := ofdgo.StitchItem{
			Name:          optionalString(entry.Get("name")),
			Input:         input,
			InputFormat:   optionalString(entry.Get("inputFormat")),
			DocumentIndex: toolOptionalInt(entry.Get("documentIndex"), 0),
			Pages:         toolIntSliceFromJS(entry.Get("pages")),
			PageRange:     optionalString(entry.Get("pageRange")),
			Rotate:        toolOptionalInt(entry.Get("rotate"), 0),
		}
		cred, cErr := e.toolCredentialsFromJS(entry.Get("credentials"))
		if cErr != nil {
			return nil, cErr
		}
		if cred != nil {
			cleanups = append(cleanups, func() { clear(cred.Password) })
			item.Credentials = cred
			item.PasswordUTF8 = true
		}
		items[i] = item
	}
	backends, err := e.toolRenderBackends(settings)
	if err != nil {
		return nil, err
	}
	opts := ofdgo.StitchOptions{
		Runtime:         e.runtime,
		Compatibility:   e.compatibility,
		Backends:        backends,
		RendererOptions: e.toolRendererOptions(backends),
	}
	if !isNilValue(settings) && settings.Type() == platformTypeObject {
		opts.Name = optionalString(settings.Get("name"))
		opts.Layout = ofdgo.StitchLayout(optionalString(settings.Get("layout")))
		opts.OutputFormat = optionalString(settings.Get("format"))
		opts.Columns = toolOptionalInt(settings.Get("columns"), 2)
		opts.Rows = toolOptionalInt(settings.Get("rows"), 2)
		opts.LongSizeMode = ofdgo.StitchLongSizeMode(optionalString(settings.Get("longSizeMode")))
		opts.LongTargetPx = toolOptionalInt(settings.Get("longTargetPx"), 0)
		opts.MaxSegmentPx = toolOptionalInt(settings.Get("maxSegmentPx"), 0)
		opts.Gap = toolOptionalInt(settings.Get("gap"), 10)
		opts.Margin = toolOptionalInt(settings.Get("margin"), 12)
		opts.Background = optionalString(settings.Get("background"))
		opts.Align = ofdgo.StitchAlign(optionalString(settings.Get("align")))
		opts.ScaleMode = ofdgo.StitchScaleMode(optionalString(settings.Get("scaleMode")))
		opts.CutLine = ofdgo.StitchCutLine(optionalString(settings.Get("cutLine")))
		opts.Paging = ofdgo.StitchPaging(optionalString(settings.Get("paging")))
		opts.Paper = toolPaperFromJS(settings.Get("paper"))
		opts.DPI = toolOptionalFloat(settings.Get("dpi"), 300)
		opts.Quality = toolOptionalInt(settings.Get("quality"), 90)
		if compVal := settings.Get("compression"); !isNilValue(compVal) {
			if err := e.compressionFromJS(compVal, &opts.Compression); err != nil {
				return nil, err
			}
		}
		opts.AllowDecrypted = optionalBool(settings.Get("allowDecrypted"))
		if pwdVal := settings.Get("outputPassword"); !isNilValue(pwdVal) {
			outPwd, pErr := e.passwordBytesFromJS(pwdVal)
			if pErr != nil {
				return nil, pErr
			}
			if len(outPwd) > 0 {
				cleanups = append(cleanups, func() { clear(outPwd) })
				opts.OutputPassword = outPwd
			}
		}
	}
	ctx := e.operationContext()
	archive := !isNilValue(settings) && settings.Type() == platformTypeObject && optionalBool(settings.Get("archive"))
	if archive {
		if dirWriter := outputDirWriterFromContext(ctx); dirWriter != nil {
			zipBase := strings.TrimSpace(opts.Name)
			if zipBase == "" {
				zipBase = "stitch"
			}
			normFmt := ofdgo.NormalizeFormat(opts.OutputFormat)
			if normFmt == "" {
				normFmt = ofdgo.FormatPNG
			}
			defaultExt := ofdgo.FormatExtension(normFmt)
			if defaultExt == "" {
				defaultExt = "png"
			}
			sniffZIP := true
			switch normFmt {
			case ofdgo.FormatOFD, ofdgo.FormatPDF, ofdgo.FormatTIFF, ofdgo.FormatJB2, ofdgo.FormatJXR:
				sniffZIP = false
			}
			sw := &stitchStreamDirWriter{
				dir:        dirWriter,
				baseName:   zipBase,
				defaultExt: defaultExt,
				sniffZIP:   sniffZIP,
			}
			defer sw.abort()
			rep, sErr := ofdgo.Stitch(ctx, items, sw, opts)
			if sErr != nil {
				sw.abort()
				return nil, sErr
			}
			finalName, n, fErr := sw.finish()
			if fErr != nil {
				return nil, fErr
			}
			isArchive := len(rep.Parts) > 1
			ext := ofdgo.FormatExtension(rep.OutputFormat)
			mime := ofdgo.FormatMIME(rep.OutputFormat)
			if isArchive {
				ext = "zip"
				mime = "application/zip"
			}
			return successResult(map[string]any{
				"archive":        isArchive,
				"format":         rep.OutputFormat,
				"extension":      ext,
				"mime":           mime,
				"pages":          rep.Pages,
				"width":          rep.Width,
				"height":         rep.Height,
				"name":           finalName,
				"size":           n,
				"written":        true,
				"files":          []any{map[string]any{"name": finalName, "extension": ext, "mime": mime, "size": n, "written": true}},
				"streamedToDisk": true,
			}), nil
		}
	}
	if !archive {
		if dirWriter := outputDirWriterFromContext(ctx); dirWriter != nil {
			var writtenFiles []any
			var totalSize int64
			opts.PartOutput = func(part ofdgo.StitchPartInfo, export func(io.Writer) error) error {
				finalName, n, wErr := writeStreamToDir(dirWriter, outputFileNameWithExt(part.Name, part.Extension), export)
				if wErr != nil {
					return wErr
				}
				totalSize += n
				writtenFiles = append(writtenFiles, map[string]any{
					"name":      finalName,
					"extension": part.Extension,
					"mime":      part.MIME,
					"size":      n,
					"written":   true,
				})
				return nil
			}
			rep, err := ofdgo.Stitch(ctx, items, nil, opts)
			if err != nil {
				return nil, err
			}
			if writtenFiles == nil {
				writtenFiles = []any{}
			}
			return successResult(map[string]any{
				"archive":        false,
				"format":         rep.OutputFormat,
				"extension":      ofdgo.FormatExtension(rep.OutputFormat),
				"mime":           ofdgo.FormatMIME(rep.OutputFormat),
				"pages":          rep.Pages,
				"width":          rep.Width,
				"height":         rep.Height,
				"count":          len(writtenFiles),
				"size":           totalSize,
				"files":          writtenFiles,
				"streamedToDisk": true,
			}), nil
		}
		if onFileFn, hasOnFile := toolOnFileCallback(settings); hasOnFile {
			var streamedFiles []any
			var totalSize int64
			idx := 0
			opts.PartOutput = func(part ofdgo.StitchPartInfo, export func(io.Writer) error) error {
				var buf bytes.Buffer
				if err := export(&buf); err != nil {
					return err
				}
				raw := buf.Bytes()
				n := len(raw)
				if err := toolOnFileInvoker(ctx, onFileFn, part.Name, part.Extension, part.MIME, raw, idx, 0); err != nil {
					return err
				}
				idx++
				totalSize += int64(n)
				streamedFiles = append(streamedFiles, map[string]any{
					"name":      part.Name,
					"extension": part.Extension,
					"mime":      part.MIME,
					"size":      n,
					"streamed":  true,
				})
				return nil
			}
			rep, err := ofdgo.Stitch(ctx, items, nil, opts)
			if err != nil {
				return nil, err
			}
			if streamedFiles == nil {
				streamedFiles = []any{}
			}
			return successResult(map[string]any{
				"archive":            false,
				"format":             rep.OutputFormat,
				"extension":          ofdgo.FormatExtension(rep.OutputFormat),
				"mime":               ofdgo.FormatMIME(rep.OutputFormat),
				"pages":              rep.Pages,
				"width":              rep.Width,
				"height":             rep.Height,
				"count":              len(streamedFiles),
				"size":               totalSize,
				"files":              streamedFiles,
				"streamedToCallback": true,
			}), nil
		}
	}
	var outBuf bytes.Buffer
	rep, err := ofdgo.Stitch(ctx, items, &outBuf, opts)
	if err != nil {
		return nil, err
	}
	isArchive := len(rep.Parts) > 1
	ext := ofdgo.FormatExtension(rep.OutputFormat)
	mime := ofdgo.FormatMIME(rep.OutputFormat)
	if isArchive {
		ext = "zip"
		mime = "application/zip"
	}
	return successResult(map[string]any{
		"archive":   isArchive,
		"format":    rep.OutputFormat,
		"extension": ext,
		"mime":      mime,
		"pages":     rep.Pages,
		"width":     rep.Width,
		"height":    rep.Height,
		"size":      outBuf.Len(),
		"bytes":     bytesToJS(outBuf.Bytes()),
	}), nil
}

// toolExtract 执行内嵌原图扫描(inspectOnly)、原图无损提取或页面出图与专业图像转码
// 入参: args 输入源与提取配置对象
// 返回: any 扫描图集或导出文件集合, error 提取或取消错误
func (e *businessEngine) toolExtract(args []platformValue) (any, error) {
	if len(args) < 2 || isNilValue(args[0]) {
		return nil, fmt.Errorf("缺少提图参数")
	}
	input, err := e.inputFromValue(args[0])
	if err != nil {
		return nil, err
	}
	defer input.Close()
	settings := args[1]
	inspectOnly := false
	archive := false
	if !isNilValue(settings) && settings.Type() == platformTypeObject {
		inspectOnly = optionalBool(settings.Get("inspectOnly"))
		archive = optionalBool(settings.Get("archive"))
	}
	if inspectOnly {
		opts := ofdgo.ImageInspectOptions{
			Deduplicate:   true,
			IncludeThumb:  true,
			ThumbMaxSide:  160,
			Runtime:       e.runtime,
			Compatibility: e.compatibility,
		}
		if !isNilValue(settings) && settings.Type() == platformTypeObject {
			opts.InputFormat = optionalString(settings.Get("inputFormat"))
			opts.PageRange = optionalString(settings.Get("pageRange"))
			opts.DocumentIndex = toolOptionalInt(settings.Get("documentIndex"), 0)
			if v := settings.Get("deduplicate"); v.Type() == platformTypeBoolean {
				opts.Deduplicate = v.Bool()
			}
			minPx := toolOptionalInt(settings.Get("minPx"), 0)
			opts.MinWidth = minPx
			opts.MinHeight = minPx
			cred, cErr := e.toolCredentialsFromJS(settings.Get("credentials"))
			if cErr != nil {
				return nil, cErr
			}
			if cred != nil {
				defer clear(cred.Password)
				opts.Credentials = cred
				opts.PasswordUTF8 = true
			}
		}
		infos, err := ofdgo.InspectImages(e.operationContext(), input, opts)
		if err != nil {
			return nil, err
		}
		list := make([]any, len(infos))
		for i, info := range infos {
			pages := make([]any, len(info.Pages))
			for j, p := range info.Pages {
				pages[j] = p
			}
			item := map[string]any{
				"id":          info.ID,
				"name":        info.Name,
				"format":      info.Format,
				"mime":        info.MIME,
				"extension":   info.Extension,
				"width":       info.Width,
				"height":      info.Height,
				"bytes":       info.Bytes,
				"pages":       pages,
				"occurrences": info.Occurrences,
			}
			if len(info.ThumbnailPNG) > 0 {
				item["thumb"] = bytesToJS(info.ThumbnailPNG)
			}
			list[i] = item
		}
		return successResult(map[string]any{"images": list}), nil
	}
	backends, err := e.toolRenderBackends(settings)
	if err != nil {
		return nil, err
	}
	opts := ofdgo.ImageExtractOptions{
		Deduplicate:     true,
		Runtime:         e.runtime,
		Compatibility:   e.compatibility,
		Backends:        backends,
		RendererOptions: e.toolRendererOptions(backends),
	}
	if !isNilValue(settings) && settings.Type() == platformTypeObject {
		opts.Mode = ofdgo.ImageExtractMode(optionalString(settings.Get("mode")))
		opts.Name = optionalString(settings.Get("name"))
		opts.InputFormat = optionalString(settings.Get("inputFormat"))
		opts.OutputFormat = optionalString(settings.Get("format"))
		opts.NamingPattern = optionalString(settings.Get("naming"))
		opts.PageRange = optionalString(settings.Get("pageRange"))
		opts.DPI = toolOptionalFloat(settings.Get("dpi"), 300)
		opts.Quality = toolOptionalInt(settings.Get("quality"), 90)
		opts.ColorMode = ofdgo.ImageColorMode(optionalString(settings.Get("colorMode")))
		opts.AllowDecrypted = optionalBool(settings.Get("allowDecrypted"))
		opts.DocumentIndex = toolOptionalInt(settings.Get("documentIndex"), 0)
		if v := settings.Get("deduplicate"); v.Type() == platformTypeBoolean {
			opts.Deduplicate = v.Bool()
		}
		minPx := toolOptionalInt(settings.Get("minPx"), 0)
		opts.MinWidth = minPx
		opts.MinHeight = minPx
		if selVal := settings.Get("selectedIds"); isArrayValue(selVal) {
			if selVal.Length() == 0 {
				opts.SelectedIDs = []string{}
			} else {
				opts.SelectedIDs = e.stringsFromJS(selVal)
			}
		}
		cred, cErr := e.toolCredentialsFromJS(settings.Get("credentials"))
		if cErr != nil {
			return nil, cErr
		}
		if cred != nil {
			defer clear(cred.Password)
			opts.Credentials = cred
			opts.PasswordUTF8 = true
		}
	}
	if archive {
		ctx := e.operationContext()
		if dirWriter := outputDirWriterFromContext(ctx); dirWriter != nil {
			zipBase := strings.TrimSpace(opts.Name)
			if zipBase == "" {
				zipBase = "images"
			}
			var rep ofdgo.ImageExtractReport
			finalName, n, wErr := writeStreamToDir(dirWriter, outputFileNameWithExt(zipBase, "zip"), func(w io.Writer) error {
				var err error
				rep, err = ofdgo.ExtractImages(ctx, input, w, opts)
				return err
			})
			if wErr != nil {
				return nil, wErr
			}
			return successResult(map[string]any{
				"archive":        true,
				"mode":           string(rep.Mode),
				"count":          len(rep.Images),
				"extension":      "zip",
				"mime":           "application/zip",
				"name":           finalName,
				"size":           n,
				"written":        true,
				"files":          []any{map[string]any{"name": finalName, "extension": "zip", "mime": "application/zip", "size": n, "written": true}},
				"streamedToDisk": true,
			}), nil
		}
		var zipBuf bytes.Buffer
		rep, err := ofdgo.ExtractImages(ctx, input, &zipBuf, opts)
		if err != nil {
			return nil, err
		}
		return successResult(map[string]any{
			"archive":   true,
			"mode":      string(rep.Mode),
			"count":     len(rep.Images),
			"extension": "zip",
			"mime":      "application/zip",
			"size":      zipBuf.Len(),
			"bytes":     bytesToJS(zipBuf.Bytes()),
		}), nil
	}
	ctx := e.operationContext()
	if dirWriter := outputDirWriterFromContext(ctx); dirWriter != nil {
		var writtenFiles []any
		opts.ImageOutput = func(info ofdgo.ExtractedImageInfo, export func(io.Writer) error) error {
			finalName, n, wErr := writeStreamToDir(dirWriter, outputFileNameWithExt(info.Name, info.Extension), export)
			if wErr != nil {
				return wErr
			}
			writtenFiles = append(writtenFiles, map[string]any{
				"name":      finalName,
				"extension": info.Extension,
				"mime":      info.MIME,
				"size":      n,
				"written":   true,
			})
			return nil
		}
		rep, err := ofdgo.ExtractImages(ctx, input, nil, opts)
		if err != nil {
			return nil, err
		}
		if writtenFiles == nil {
			writtenFiles = []any{}
		}
		return successResult(map[string]any{
			"archive":        false,
			"mode":           string(rep.Mode),
			"count":          len(writtenFiles),
			"files":          writtenFiles,
			"streamedToDisk": true,
		}), nil
	}
	if onFileFn, hasOnFile := toolOnFileCallback(settings); hasOnFile {
		var streamedFiles []any
		idx := 0
		opts.ImageOutput = func(info ofdgo.ExtractedImageInfo, export func(io.Writer) error) error {
			var buf bytes.Buffer
			if err := export(&buf); err != nil {
				return err
			}
			raw := buf.Bytes()
			n := len(raw)
			if err := toolOnFileInvoker(ctx, onFileFn, info.Name, info.Extension, info.MIME, raw, idx, 0); err != nil {
				return err
			}
			idx++
			streamedFiles = append(streamedFiles, map[string]any{
				"name":      info.Name,
				"extension": info.Extension,
				"mime":      info.MIME,
				"size":      n,
				"streamed":  true,
			})
			return nil
		}
		rep, err := ofdgo.ExtractImages(ctx, input, nil, opts)
		if err != nil {
			return nil, err
		}
		if streamedFiles == nil {
			streamedFiles = []any{}
		}
		return successResult(map[string]any{
			"archive":            false,
			"mode":               string(rep.Mode),
			"count":              len(streamedFiles),
			"files":              streamedFiles,
			"streamedToCallback": true,
		}), nil
	}
	var files []toolFileOutput
	opts.ImageOutput = func(info ofdgo.ExtractedImageInfo, export func(io.Writer) error) error {
		var buf bytes.Buffer
		if err := export(&buf); err != nil {
			return err
		}
		files = append(files, toolFileOutput{
			name:      info.Name,
			extension: info.Extension,
			mime:      info.MIME,
			data:      buf.Bytes(),
		})
		return nil
	}
	rep, err := ofdgo.ExtractImages(ctx, input, nil, opts)
	if err != nil {
		return nil, err
	}
	return successResult(map[string]any{
		"archive": false,
		"mode":    string(rep.Mode),
		"count":   len(files),
		"files":   toolFilesToJS(files),
	}), nil
}

// openTarget 按目标扩展名在授权目录内打开延迟流式写入器
// 入参: ext 目标文件扩展名
// 返回: error 打开错误
func (w *stitchStreamDirWriter) openTarget(ext string) error {
	finalName, wc, err := w.dir.OpenWriter(outputFileNameWithExt(w.baseName, ext))
	if err != nil {
		return err
	}
	w.finalName = finalName
	w.wc = wc
	return nil
}

// Write 缓冲首部魔数以判定实际文件扩展名，确认后直接流式透传底层写入器
// 入参: p 待写入字节切片
// 返回: int 已写入字节数, error 写入错误
func (w *stitchStreamDirWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.wc == nil {
		if !w.sniffZIP {
			if err := w.openTarget(w.defaultExt); err != nil {
				return 0, err
			}
		} else {
			n := copy(w.head[w.headLen:], p)
			w.headLen += n
			if w.headLen < len(w.head) {
				return n, nil
			}
			ext := w.defaultExt
			if w.head == [4]byte{'P', 'K', 0x03, 0x04} {
				ext = "zip"
			}
			if err := w.openTarget(ext); err != nil {
				return 0, err
			}
			written, err := w.wc.Write(w.head[:w.headLen])
			w.size += int64(written)
			if err != nil {
				return 0, err
			}
			if written < w.headLen {
				return 0, io.ErrShortWrite
			}
			w.headLen = 0
			if n < len(p) {
				rem, remErr := w.wc.Write(p[n:])
				w.size += int64(rem)
				return n + rem, remErr
			}
			return n, nil
		}
	}
	written, err := w.wc.Write(p)
	w.size += int64(written)
	return written, err
}

// finish 刷出不足首部长度的残留字节并原子提交底层流式写入器
// 返回: string 最终落盘文件名, int64 写入字节数, error 提交错误
func (w *stitchStreamDirWriter) finish() (string, int64, error) {
	if w.closed {
		return w.finalName, w.size, nil
	}
	w.closed = true
	if w.wc == nil {
		if err := w.openTarget(w.defaultExt); err != nil {
			return "", 0, err
		}
		if w.headLen > 0 {
			written, err := w.wc.Write(w.head[:w.headLen])
			w.size += int64(written)
			w.headLen = 0
			if err != nil {
				if aborter, ok := w.wc.(interface{ Abort() error }); ok {
					_ = aborter.Abort()
				} else {
					_ = w.wc.Close()
				}
				return "", 0, err
			}
		}
	}
	if err := w.wc.Close(); err != nil {
		return "", 0, err
	}
	return w.finalName, w.size, nil
}

// abort 在拼图出错或取消时中止写入并清理未提交的目标文件
func (w *stitchStreamDirWriter) abort() {
	if w.closed {
		return
	}
	w.closed = true
	if w.wc == nil {
		return
	}
	if aborter, ok := w.wc.(interface{ Abort() error }); ok {
		_ = aborter.Abort()
	} else {
		_ = w.wc.Close()
	}
}
