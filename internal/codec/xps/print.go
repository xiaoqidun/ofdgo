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

package xps

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"io"
	"math"
	"slices"
	"strings"

	"github.com/xiaoqidun/xpsgo"
	"golang.org/x/image/font/gofont/goregular"
)

// PrintPlacement 保存源XPS页索引及毫米纸面上的变换矩阵和裁剪区域
type PrintPlacement struct {
	Page   int
	Matrix [6]float64
	Clip   [4]float64
}

// PrintSheet 保存一个打印纸面的毫米物理尺寸、页面放置、辅助线和拼接标签
type PrintSheet struct {
	Width, Height  float64
	Placements     []PrintPlacement
	Lines          [][4]float64
	Label          string
	LabelX, LabelY float64
}

// printXPSCopier 将源XPS页面元素树及其引用资源深拷贝并重写URI至目标StreamWriter
type printXPSCopier struct {
	ctx      context.Context
	reader   *xpsgo.Reader
	writer   *xpsgo.StreamWriter
	fonts    map[string]string
	images   map[string]string
	profiles map[string]string
	dicts    map[string]string
	visiting map[string]bool
}

// printLabelFont 缓存打印流式输出期间共用的海报标签字体注册信息
type printLabelFont struct {
	uri      string
	resource *xpsgo.FontResource
}

// OutputFormat 将格式字符串解析为xpsgo.Format方言枚举
// 入参: format 格式标识xps、oxps或openxps
// 返回: xpsgo.Format 方言枚举, error 不支持的格式错误
func OutputFormat(format string) (xpsgo.Format, error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "xps":
		return xpsgo.FormatXPS, nil
	case "oxps", "openxps":
		return xpsgo.FormatOpenXPS, nil
	default:
		return xpsgo.FormatUnknown, fmt.Errorf("unsupported XPS format %q", format)
	}
}

// WritePrintImages 逐纸面流式写出光栅打印XPS或OpenXPS，内嵌作业级PrintTicket
// 入参: ctx 取消上下文, writer 输出流, format 目标方言, swOpts 流式写出选项, ticket 作业级打印票据, quality 图像质量, lossy 是否启用有损压缩, sheets 有序纸面, render 按纸面索引渲染光栅图像
// 返回: error 渲染、编码、写入或取消错误
func WritePrintImages(ctx context.Context, writer io.Writer, format xpsgo.Format, swOpts xpsgo.StreamWriteOptions, ticket *xpsgo.PrintSettings, quality int, lossy bool, sheets []PrintSheet, render func(int) (image.Image, error)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sw, err := xpsgo.NewStreamWriter(ctx, writer, format, &swOpts)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			canceledCtx, cancel := context.WithCancel(context.Background())
			cancel()
			_ = sw.Close(canceledCtx)
		}
	}()
	if ticket != nil {
		if _, err := sw.SetPrintTicket(ctx, "", ticket); err != nil {
			return err
		}
	}
	if _, err := sw.BeginDocument(ctx); err != nil {
		return err
	}
	for i, sheet := range sheets {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !printFinitePositive(sheet.Width) || !printFinitePositive(sheet.Height) {
			return fmt.Errorf("invalid print XPS sheet size")
		}
		wXPS, hXPS := sheet.Width*UnitPerMM, sheet.Height*UnitPerMM
		img, err := render(i)
		if err != nil {
			return err
		}
		if img == nil {
			return fmt.Errorf("print XPS image is nil")
		}
		b := img.Bounds()
		if b.Dx() <= 0 || b.Dy() <= 0 {
			return fmt.Errorf("invalid print XPS image bounds")
		}
		encOpts := &xpsgo.ImageEncodeOptions{
			Format:      xpsgo.ImageFormatPNG,
			DPIX:        96,
			DPIY:        96,
			Deduplicate: true,
		}
		if lossy && isOpaqueImage(img) {
			encOpts.Format = xpsgo.ImageFormatJPEG
			encOpts.Quality = quality
		}
		uri, err := sw.AddGoImage(ctx, img, encOpts)
		if err != nil {
			return err
		}
		xpsPage := xpsgo.NewPage(wXPS, hXPS, "zh-CN")
		xpsPage.AddImage(uri, xpsgo.Rect{Width: float64(b.Dx()), Height: float64(b.Dy())}, xpsgo.Rect{Width: wXPS, Height: hXPS})
		if _, err := sw.AddPage(ctx, xpsPage); err != nil {
			return err
		}
	}
	if err := sw.EndDocument(ctx); err != nil {
		return err
	}
	closed = true
	return sw.Close(ctx)
}

// WritePrintXPS 从后端生成的源XPS随机读取流组装矢量打印纸面，保留文字、矢量、资源与透明组
// 入参: ctx 取消上下文, writer 输出流, format 目标方言, swOpts 流式写出选项, ticket 作业级打印票据, source 源XPS随机读取流, size 源字节长度, sheets 有序纸面
// 返回: error 读取、拼版、写入或取消错误
func WritePrintXPS(ctx context.Context, writer io.Writer, format xpsgo.Format, swOpts xpsgo.StreamWriteOptions, ticket *xpsgo.PrintSettings, source io.ReaderAt, size int64, sheets []PrintSheet) error {
	return WritePrintXPSWithOptions(ctx, writer, format, swOpts, ticket, source, size, sheets, nil)
}

// WritePrintXPSWithOptions 从源XPS随机读取流组装矢量打印纸面并透传自定义阅读器限额选项
// 入参: ctx 取消上下文, writer 输出流, format 目标方言, swOpts 流式写出选项, ticket 作业级打印票据, source 源XPS随机读取流, size 源字节长度, sheets 有序纸面, readerOpts 可选XPS阅读器配置
// 返回: error 读取、拼版、写入或取消错误
func WritePrintXPSWithOptions(ctx context.Context, writer io.Writer, format xpsgo.Format, swOpts xpsgo.StreamWriteOptions, ticket *xpsgo.PrintSettings, source io.ReaderAt, size int64, sheets []PrintSheet, readerOpts *xpsgo.ReaderOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var reader *xpsgo.Reader
	if size > 0 {
		var err error
		reader, err = xpsgo.NewReader(ctx, source, size, readerOpts)
		if err != nil {
			return err
		}
		defer reader.Close()
	}
	sw, err := xpsgo.NewStreamWriter(ctx, writer, format, &swOpts)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			canceledCtx, cancel := context.WithCancel(context.Background())
			cancel()
			_ = sw.Close(canceledCtx)
		}
	}()
	if ticket != nil {
		if _, err := sw.SetPrintTicket(ctx, "", ticket); err != nil {
			return err
		}
	}
	if _, err := sw.BeginDocument(ctx); err != nil {
		return err
	}
	copier := &printXPSCopier{
		ctx:      ctx,
		reader:   reader,
		writer:   sw,
		fonts:    make(map[string]string),
		images:   make(map[string]string),
		profiles: make(map[string]string),
		dicts:    make(map[string]string),
		visiting: make(map[string]bool),
	}
	srcPages := make(map[int]*xpsgo.Page)
	var labelFont *printLabelFont
	for _, sheet := range sheets {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !printFinitePositive(sheet.Width) || !printFinitePositive(sheet.Height) {
			return fmt.Errorf("invalid print XPS sheet size")
		}
		wXPS, hXPS := sheet.Width*UnitPerMM, sheet.Height*UnitPerMM
		xpsPage := xpsgo.NewPage(wXPS, hXPS, "zh-CN")
		for _, placement := range sheet.Placements {
			if err := ctx.Err(); err != nil {
				return err
			}
			if placement.Clip[2] <= 0 || placement.Clip[3] <= 0 {
				continue
			}
			if reader == nil || placement.Page < 0 || placement.Page >= reader.PageCount() {
				return fmt.Errorf("print XPS page outside source")
			}
			srcPage, ok := srcPages[placement.Page]
			if !ok {
				var readErr error
				srcPage, readErr = reader.Page(ctx, placement.Page)
				if readErr != nil {
					return readErr
				}
				srcPages[placement.Page] = srcPage
			}
			cx0 := placement.Clip[0] * UnitPerMM
			cy0 := placement.Clip[1] * UnitPerMM
			cx1 := (placement.Clip[0] + placement.Clip[2]) * UnitPerMM
			cy1 := (placement.Clip[1] + placement.Clip[3]) * UnitPerMM
			clipGeo, clipErr := xpsgo.NewGeometryBuilder(xpsgo.GeometryNonZero).
				MoveTo(xpsgo.Point{X: cx0, Y: cy0}).
				LineTo(xpsgo.Point{X: cx1, Y: cy0}).
				LineTo(xpsgo.Point{X: cx1, Y: cy1}).
				LineTo(xpsgo.Point{X: cx0, Y: cy1}).
				Close().
				Build()
			if clipErr != nil {
				return clipErr
			}
			clipCanvas := xpsgo.NewCanvas()
			clipCanvas.Clip = clipGeo
			placeCanvas := xpsgo.NewCanvas()
			m := placement.Matrix
			mat := xpsgo.Matrix{
				A: m[0],
				B: m[1],
				C: m[2],
				D: m[3],
				E: m[4] * UnitPerMM,
				F: m[5] * UnitPerMM,
			}
			placeCanvas.RenderTransform = &mat
			basePart := srcPage.Part
			if srcPage.Resources != nil {
				res, resErr := copier.cloneResourceDict(basePart, srcPage.Resources)
				if resErr != nil {
					return resErr
				}
				placeCanvas.Resources = res
			}
			for _, elem := range srcPage.Elements {
				cloned, elemErr := copier.cloneElement(basePart, elem)
				if elemErr != nil {
					return elemErr
				}
				if cloned != nil {
					placeCanvas.Elements = append(placeCanvas.Elements, cloned)
				}
			}
			clipCanvas.Elements = append(clipCanvas.Elements, placeCanvas)
			xpsPage.Elements = append(xpsPage.Elements, clipCanvas)
		}
		for _, line := range sheet.Lines {
			geo, gErr := xpsgo.NewGeometryBuilder(xpsgo.GeometryNonZero).
				MoveTo(xpsgo.Point{X: line[0] * UnitPerMM, Y: line[1] * UnitPerMM}).
				LineTo(xpsgo.Point{X: line[2] * UnitPerMM, Y: line[3] * UnitPerMM}).
				Build()
			if gErr != nil {
				return gErr
			}
			if geo != nil {
				lp := xpsgo.NewPath(geo)
				lp.Stroke = xpsgo.SolidBrush(color.RGBA{A: 255})
				lp.StrokeThickness = 0.15 * UnitPerMM
				xpsPage.Elements = append(xpsPage.Elements, lp)
			}
		}
		if sheet.Label != "" {
			if labelFont == nil {
				lf, lfErr := registerPrintLabelFont(ctx, sw)
				if lfErr != nil {
					return lfErr
				}
				labelFont = lf
			}
			if err := appendPrintLabel(ctx, labelFont, xpsPage, sheet.Label, sheet.LabelX, sheet.LabelY); err != nil {
				return err
			}
		}
		if _, err := sw.AddPage(ctx, xpsPage); err != nil {
			return err
		}
	}
	if err := sw.EndDocument(ctx); err != nil {
		return err
	}
	closed = true
	return sw.Close(ctx)
}

// registerPrintLabelFont 注册海报拼接标签使用的内嵌GoRegular延迟子集化字体
// 入参: ctx 取消上下文, sw 流式写出器
// 返回: *printLabelFont 标签字体记录, error 解析或注册错误
func registerPrintLabelFont(ctx context.Context, sw *xpsgo.StreamWriter) (*printLabelFont, error) {
	parsed, err := xpsgo.ParseFontResource(ctx, goregular.TTF, 0)
	if err != nil {
		return nil, fmt.Errorf("parse print label font failed: %w", err)
	}
	obfuscate := true
	uri, err := sw.RegisterDeferredFont(ctx, goregular.TTF, &xpsgo.AddFontOptions{Obfuscate: &obfuscate})
	if err != nil {
		return nil, err
	}
	return &printLabelFont{uri: uri, resource: parsed}, nil
}

// appendPrintLabel 向XPS打印纸面绘制海报拼接标签原生Glyphs
// 入参: ctx 取消上下文, lf 标签字体, page 目标XPS页, label 标签文本, xMM, yMM 基线毫米坐标
// 返回: error 字形构建错误
func appendPrintLabel(ctx context.Context, lf *printLabelFont, page *xpsgo.Page, label string, xMM, yMM float64) error {
	emSize := 2.8 * UnitPerMM
	origin := xpsgo.Point{X: xMM * UnitPerMM, Y: yMM * UnitPerMM}
	opts := &xpsgo.GlyphsBuildOptions{
		Fill:                    xpsgo.SolidBrush(color.RGBA{A: 255}),
		OmitDefaultAdvanceWidth: true,
	}
	gb := xpsgo.NewGlyphsBuilder(lf.uri, lf.resource, emSize)
	glyphs, err := gb.BuildText(ctx, label, origin, opts)
	if err != nil {
		return err
	}
	if glyphs != nil {
		page.Elements = append(page.Elements, glyphs)
	}
	return nil
}

// printFinitePositive 判断浮点尺寸是否有限且严格大于零
// 入参: v 待检测数值
// 返回: bool 是否有效正数
func printFinitePositive(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
}

// isOpaqueImage 检查图像全部像素是否均完全不透明
// 入参: img 待检测图像
// 返回: bool 是否完全不透明
func isOpaqueImage(img image.Image) bool {
	if op, ok := img.(interface{ Opaque() bool }); ok {
		return op.Opaque()
	}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			_, _, _, a := img.At(x, y).RGBA()
			if a != 0xffff {
				return false
			}
		}
	}
	return true
}

// cloneGeometry 深拷贝XPS路径几何模型，定义项清空ResourceKey，引用项保留静态资源键并清除内联字段
// 入参: src 源几何, isDefinition 是否作为资源字典定义项
// 返回: *xpsgo.Geometry 独立几何副本
func cloneGeometry(src *xpsgo.Geometry, isDefinition bool) *xpsgo.Geometry {
	if src == nil {
		return nil
	}
	if !isDefinition && src.ResourceKey != "" {
		return &xpsgo.Geometry{ResourceKey: src.ResourceKey}
	}
	dst := &xpsgo.Geometry{
		FillRule:          src.FillRule,
		TransformResource: src.TransformResource,
	}
	if src.TransformResource == "" && src.Transform != nil {
		m := *src.Transform
		dst.Transform = &m
	}
	if len(src.Figures) > 0 {
		dst.Figures = make([]xpsgo.GeometryFigure, len(src.Figures))
		for i, fig := range src.Figures {
			dst.Figures[i] = fig
			if len(fig.Segments) > 0 {
				dst.Figures[i].Segments = slices.Clone(fig.Segments)
			}
		}
	}
	return dst
}

// copyFont 复制源字体部件至目标StreamWriter并保留原集合索引与字形编号
// 入参: basePart 当前基准部件URI, fontPart 已解析字体部件路径, fontURI 源字体URI, hasColl 是否显式指定集合索引, collIdx 集合字面索引
// 返回: string 目标字体URI, error 读取或写入错误
func (c *printXPSCopier) copyFont(basePart, fontPart, fontURI string, hasColl bool, collIdx uint32) (string, error) {
	partURI := fontPart
	if partURI == "" {
		var uriIdx uint32
		var uriHasColl bool
		var err error
		partURI, uriIdx, uriHasColl, err = xpsgo.ParseFontURI(fontURI)
		if err != nil {
			return "", err
		}
		if !hasColl {
			collIdx, hasColl = uriIdx, uriHasColl
		}
	}
	resolvedPart, err := xpsgo.ResolvePartURI(basePart, partURI)
	if err != nil {
		return "", err
	}
	key := resolvedPart
	if hasColl {
		key = fmt.Sprintf("%s#%d", resolvedPart, collIdx)
	}
	if dst, ok := c.fonts[key]; ok {
		return dst, nil
	}
	fontRes, err := c.reader.Font(c.ctx, key)
	if err != nil {
		return "", err
	}
	obfuscate := true
	dst, err := c.writer.AddFontWithOptions(c.ctx, fontRes.Data, &xpsgo.AddFontOptions{
		Obfuscate:       &obfuscate,
		Deduplicate:     true,
		CollectionIndex: int(fontRes.CollectionIndex),
	})
	if err != nil {
		return "", err
	}
	c.fonts[key] = dst
	return dst, nil
}

// copyImage 原样复制源图像部件至目标StreamWriter并按内容去重
// 入参: basePart 当前基准部件URI, imageURI 源图像URI
// 返回: string 目标图像URI, error 读取或写入错误
func (c *printXPSCopier) copyImage(basePart, imageURI string) (string, error) {
	resolved, err := xpsgo.ResolvePartURI(basePart, imageURI)
	if err != nil {
		return "", err
	}
	if dst, ok := c.images[resolved]; ok {
		return dst, nil
	}
	data, err := c.reader.ReadPart(c.ctx, resolved)
	if err != nil {
		return "", err
	}
	dst, err := c.writer.AddImageWithOptions(c.ctx, data, &xpsgo.AddImageOptions{Deduplicate: true})
	if err != nil {
		return "", err
	}
	c.images[resolved] = dst
	return dst, nil
}

// copyProfile 复制源ICC色彩配置部件至目标StreamWriter并按内容去重
// 入参: basePart 当前基准部件URI, profileURI 源配置URI
// 返回: string 目标配置URI, error 读取或写入错误
func (c *printXPSCopier) copyProfile(basePart, profileURI string) (string, error) {
	if profileURI == "" {
		return "", nil
	}
	resolved, err := xpsgo.ResolvePartURI(basePart, profileURI)
	if err != nil {
		return "", err
	}
	if dst, ok := c.profiles[resolved]; ok {
		return dst, nil
	}
	data, err := c.reader.ColorProfileFrom(c.ctx, basePart, profileURI)
	if err != nil {
		return "", err
	}
	dst, err := c.writer.AddColorProfileWithOptions(c.ctx, data, true)
	if err != nil {
		return "", err
	}
	c.profiles[resolved] = dst
	return dst, nil
}

// cloneElementProps 复制通用元素公开属性并剥离Name与NavigateURI防止拼版冲突
// 入参: basePart 基准部件URI, src 源属性
// 返回: xpsgo.ElementProperties 新属性, error 资源复制错误
func (c *printXPSCopier) cloneElementProps(basePart string, src xpsgo.ElementProperties) (xpsgo.ElementProperties, error) {
	if src.Part != "" {
		basePart = src.Part
	}
	dst := xpsgo.ElementProperties{
		RenderTransformResource: src.RenderTransformResource,
		Opacity:                 src.Opacity,
	}
	if src.RenderTransformResource == "" && src.RenderTransform != nil {
		m := *src.RenderTransform
		dst.RenderTransform = &m
	}
	if src.Clip != nil {
		dst.Clip = cloneGeometry(src.Clip, false)
	}
	if src.OpacityMask != nil {
		mask, err := c.cloneBrush(basePart, src.OpacityMask, false)
		if err != nil {
			return xpsgo.ElementProperties{}, err
		}
		dst.OpacityMask = mask
	}
	if src.Language != nil {
		lang := *src.Language
		dst.Language = &lang
	}
	return dst, nil
}

// cloneColor 深拷贝XPS颜色并重写可选ICC配置引用
// 入参: basePart 基准部件URI, src 源颜色
// 返回: xpsgo.Color 新颜色, error 配置复制错误
func (c *printXPSCopier) cloneColor(basePart string, src xpsgo.Color) (xpsgo.Color, error) {
	dst := src
	if len(src.Components) > 0 {
		dst.Components = slices.Clone(src.Components)
	}
	if src.ProfileURI != "" {
		prof, err := c.copyProfile(basePart, src.ProfileURI)
		if err != nil {
			return xpsgo.Color{}, err
		}
		dst.ProfileURI = prof
		dst.Raw = ""
	}
	return dst, nil
}

// cloneBrush 深拷贝XPS画刷并重写图像、ICC与视觉元素引用，避免静态资源键与内联对象冲突
// 入参: basePart 基准部件URI, src 源画刷, isDefinition 是否作为资源字典定义项
// 返回: *xpsgo.Brush 新画刷, error 资源复制错误
func (c *printXPSCopier) cloneBrush(basePart string, src *xpsgo.Brush, isDefinition bool) (*xpsgo.Brush, error) {
	if src == nil {
		return nil, nil
	}
	if !isDefinition && src.ResourceKey != "" {
		return &xpsgo.Brush{Kind: src.Kind, ResourceKey: src.ResourceKey}, nil
	}
	if src.Part != "" {
		basePart = src.Part
	}
	dst := xpsgo.NewBrush(src.Kind)
	dst.Opacity = src.Opacity
	dst.TransformResource = src.TransformResource
	if src.TransformResource == "" && src.Transform != nil {
		m := *src.Transform
		dst.Transform = &m
	}
	col, err := c.cloneColor(basePart, src.Color)
	if err != nil {
		return nil, err
	}
	dst.Color = col
	if len(src.Stops) > 0 {
		dst.Stops = make([]xpsgo.GradientStop, len(src.Stops))
		for i, stop := range src.Stops {
			stopColor, sErr := c.cloneColor(basePart, stop.Color)
			if sErr != nil {
				return nil, sErr
			}
			dst.Stops[i] = xpsgo.GradientStop{Offset: stop.Offset, Color: stopColor}
		}
	}
	dst.ColorInterpolationMode = src.ColorInterpolationMode
	dst.SpreadMethod = src.SpreadMethod
	dst.StartPoint = src.StartPoint
	dst.EndPoint = src.EndPoint
	dst.Center = src.Center
	dst.GradientOrigin = src.GradientOrigin
	dst.RadiusX = src.RadiusX
	dst.RadiusY = src.RadiusY
	dst.Viewbox = src.Viewbox
	dst.Viewport = src.Viewport
	dst.TileMode = src.TileMode
	if src.ImageSource != "" {
		imgURI, imgErr := c.copyImage(basePart, src.ImageSource)
		if imgErr != nil {
			return nil, imgErr
		}
		dst.ImageSource = imgURI
	}
	if src.ImageProfileURI != "" {
		profURI, pErr := c.copyProfile(basePart, src.ImageProfileURI)
		if pErr != nil {
			return nil, pErr
		}
		dst.ImageProfileURI = profURI
	}
	if src.VisualReference != "" {
		dst.VisualReference = src.VisualReference
	} else if src.Visual != nil {
		vis, vErr := c.cloneElement(basePart, src.Visual)
		if vErr != nil {
			return nil, vErr
		}
		dst.Visual = vis
	}
	return dst, nil
}

// cloneResourceDict 深拷贝内联或远程资源字典并重写内部资源引用，拦截远程字典循环引用
// 入参: basePart 基准部件URI, src 源资源字典
// 返回: *xpsgo.ResourceDictionary 新资源字典, error 读取或复制错误
func (c *printXPSCopier) cloneResourceDict(basePart string, src *xpsgo.ResourceDictionary) (*xpsgo.ResourceDictionary, error) {
	if src == nil {
		return nil, nil
	}
	if src.Source != "" {
		resolved, err := xpsgo.ResolvePartURI(basePart, src.Source)
		if err != nil {
			return nil, err
		}
		if dstURI, ok := c.dicts[resolved]; ok {
			return &xpsgo.ResourceDictionary{Source: dstURI}, nil
		}
		if c.visiting[resolved] {
			return nil, fmt.Errorf("cyclic XPS resource dictionary reference: %s", resolved)
		}
		c.visiting[resolved] = true
		defer delete(c.visiting, resolved)
		remote, err := c.reader.ResourceDictionary(c.ctx, resolved)
		if err != nil {
			return nil, err
		}
		cloned, err := c.cloneResourceDict(resolved, remote)
		if err != nil {
			return nil, err
		}
		dstURI, err := c.writer.AddResourceDictionaryWithOptions(c.ctx, cloned, true)
		if err != nil {
			return nil, err
		}
		c.dicts[resolved] = dstURI
		return &xpsgo.ResourceDictionary{Source: dstURI}, nil
	}
	dst := &xpsgo.ResourceDictionary{}
	if len(src.Entries) > 0 {
		dst.Entries = make([]xpsgo.ResourceEntry, 0, len(src.Entries))
		for _, entry := range src.Entries {
			var val any
			var err error
			switch v := entry.Value.(type) {
			case *xpsgo.Brush:
				val, err = c.cloneBrush(basePart, v, true)
			case *xpsgo.Geometry:
				val = cloneGeometry(v, true)
			case *xpsgo.Matrix:
				if v != nil {
					m := *v
					val = &m
				}
			case xpsgo.Matrix:
				val = v
			case xpsgo.Element:
				val, err = c.cloneElement(basePart, v)
			default:
				val = v
			}
			if err != nil {
				return nil, err
			}
			dst.Entries = append(dst.Entries, xpsgo.ResourceEntry{Key: entry.Key, Value: val})
		}
	}
	return dst, nil
}

// cloneElement 递归深拷贝XPS视觉元素树并重写所有外部部件引用
// 入参: basePart 基准部件URI, elem 源元素
// 返回: xpsgo.Element 新元素副本, error 复制错误
func (c *printXPSCopier) cloneElement(basePart string, elem xpsgo.Element) (xpsgo.Element, error) {
	switch src := elem.(type) {
	case *xpsgo.Canvas:
		if src == nil {
			return nil, nil
		}
		if src.Part != "" {
			basePart = src.Part
		}
		props, err := c.cloneElementProps(basePart, src.ElementProperties)
		if err != nil {
			return nil, err
		}
		dst := xpsgo.NewCanvas()
		dst.ElementProperties = props
		dst.EdgeMode = src.EdgeMode
		dst.AutomationName = src.AutomationName
		dst.AutomationHelpText = src.AutomationHelpText
		if src.Resources != nil {
			res, resErr := c.cloneResourceDict(basePart, src.Resources)
			if resErr != nil {
				return nil, resErr
			}
			dst.Resources = res
		}
		if len(src.Elements) > 0 {
			dst.Elements = make([]xpsgo.Element, 0, len(src.Elements))
			for _, child := range src.Elements {
				cloned, childErr := c.cloneElement(basePart, child)
				if childErr != nil {
					return nil, childErr
				}
				if cloned != nil {
					dst.Elements = append(dst.Elements, cloned)
				}
			}
		}
		return dst, nil
	case *xpsgo.Path:
		if src == nil {
			return nil, nil
		}
		if src.Part != "" {
			basePart = src.Part
		}
		props, err := c.cloneElementProps(basePart, src.ElementProperties)
		if err != nil {
			return nil, err
		}
		dst := xpsgo.NewPath(cloneGeometry(src.Data, false))
		dst.ElementProperties = props
		if src.Fill != nil {
			fill, fErr := c.cloneBrush(basePart, src.Fill, false)
			if fErr != nil {
				return nil, fErr
			}
			dst.Fill = fill
		}
		if src.Stroke != nil {
			stroke, sErr := c.cloneBrush(basePart, src.Stroke, false)
			if sErr != nil {
				return nil, sErr
			}
			dst.Stroke = stroke
		}
		dst.StrokeThickness = src.StrokeThickness
		if len(src.StrokeDashArray) > 0 {
			dst.StrokeDashArray = slices.Clone(src.StrokeDashArray)
		}
		dst.StrokeDashOffset = src.StrokeDashOffset
		dst.StrokeDashCap = src.StrokeDashCap
		dst.StrokeStartLineCap = src.StrokeStartLineCap
		dst.StrokeEndLineCap = src.StrokeEndLineCap
		dst.StrokeLineJoin = src.StrokeLineJoin
		dst.StrokeMiterLimit = src.StrokeMiterLimit
		if src.SnapsToDevicePixels != nil {
			v := *src.SnapsToDevicePixels
			dst.SnapsToDevicePixels = &v
		}
		dst.AutomationName = src.AutomationName
		dst.AutomationHelpText = src.AutomationHelpText
		return dst, nil
	case *xpsgo.Glyphs:
		if src == nil {
			return nil, nil
		}
		if src.Part != "" {
			basePart = src.Part
		}
		props, err := c.cloneElementProps(basePart, src.ElementProperties)
		if err != nil {
			return nil, err
		}
		fontURI, err := c.copyFont(basePart, src.FontPart, src.FontURI, src.HasCollectionIndex, src.CollectionIndex)
		if err != nil {
			return nil, err
		}
		dst := xpsgo.NewGlyphs(fontURI, src.FontRenderingEmSize, src.Text)
		dst.ElementProperties = props
		dst.Origin = src.Origin
		dst.BidiLevel = src.BidiLevel
		dst.IsSideways = src.IsSideways
		dst.StyleSimulations = src.StyleSimulations
		dst.CaretStops = src.CaretStops
		dst.DeviceFontName = src.DeviceFontName
		if len(src.Indices) > 0 {
			dst.Indices = slices.Clone(src.Indices)
		}
		if src.Fill != nil {
			fill, fErr := c.cloneBrush(basePart, src.Fill, false)
			if fErr != nil {
				return nil, fErr
			}
			dst.Fill = fill
		}
		return dst, nil
	default:
		return nil, nil
	}
}
