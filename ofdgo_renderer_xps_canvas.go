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
	"image/color"
	"io"
	"math"

	"github.com/tdewolff/canvas"
	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// xpsExportOptions 配置OFD导出XPS 1.0或OpenXPS的方言、流式交错策略与字体保持策略
type xpsExportOptions struct {
	Format            string
	EarlyContentTypes bool
	KeepEmbeddedFonts bool
}

// xpsFontCacheKey 按字体字节摘要与完整嵌入策略唯一标识已注册XPS字体
type xpsFontCacheKey struct {
	digest   [32]byte
	keepFull bool
}

// xpsStreamSession 管理单次XPS或OpenXPS流式写出期间共享的字体与图像去重缓存
type xpsStreamSession struct {
	ctx               context.Context
	writer            *xpsgo.StreamWriter
	renderer          *Renderer
	compression       CompressionOptions
	keepEmbeddedFonts bool
	fonts             map[xpsFontCacheKey]*xpsExportFont
	images            map[[32]byte]xpsExportImage
	pageAnchors       map[int][]xpsPageAnchor
	anchorSeen        map[string]bool
	err               error
}

// xpsPageAnchor 记录目标页面需注入的命名坐标锚点
type xpsPageAnchor struct {
	name string
	x    float64
	y    float64
}

// xpsExportFont 缓存延迟子集化注册后的字体URI及解析模型
type xpsExportFont struct {
	uri      string
	resource *xpsgo.FontResource
}

// xpsExportImage 缓存已写入流式写出器的图像URI与96DPI逻辑视图框尺寸
type xpsExportImage struct {
	uri      string
	viewboxW float64
	viewboxH float64
}

// xpsPageRenderer 实现canvas.Renderer并直接向xpsgo.Page追加矢量图元与隔离透明组
type xpsPageRenderer struct {
	session    *xpsStreamSession
	page       *xpsgo.Page
	widthMM    float64
	heightMM   float64
	groupStack []*xpsgo.Canvas
	imageClip  *canvas.Path
	err        error
}

// RenderXPS 按指定方言流式输出多页XPS 1.0或OpenXPS文档，保留文字、矢量、图像、书签、链接与元数据
// 入参: ctx 取消Context, r 渲染器, format 格式标识xps或oxps, pages 待输出页面列表, writer 输出流, progress 进度回调
// 返回: error 导出或取消错误
func (DefaultBackend) RenderXPS(ctx context.Context, r *Renderer, format string, pages []RenderDocumentPage, writer io.Writer, progress func(int, int) error) error {
	return renderXPSPagesWithOptions(ctx, r, xpsExportOptions{Format: format, KeepEmbeddedFonts: r != nil && r.xpsKeepEmbeddedFonts}, pages, writer, progress)
}

// renderXPSPagesWithOptions 按导出选项将单文档页面序列流式写出为XPS或OpenXPS
// 入参: ctx 取消Context, r 渲染器, options XPS导出选项, pages 页面列表, writer 输出流, progress 进度回调
// 返回: error 导出或取消错误
func renderXPSPagesWithOptions(ctx context.Context, r *Renderer, options xpsExportOptions, pages []RenderDocumentPage, writer io.Writer, progress func(int, int) error) error {
	if r == nil {
		return fmt.Errorf("renderer is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(pages) == 0 {
		return fmt.Errorf("no pages found")
	}
	xpsFormat, err := codecxps.OutputFormat(options.Format)
	if err != nil {
		return err
	}
	for i, page := range pages {
		if !rasterPositive(page.Box.W) || !rasterPositive(page.Box.H) {
			return fmt.Errorf("invalid XPS page %d size: %g x %g", i+1, page.Box.W, page.Box.H)
		}
	}
	swOpts := xpsStreamWriteOptions(r.compression, options)
	sw, err := xpsgo.NewStreamWriter(ctx, writer, xpsFormat, &swOpts)
	if err != nil {
		return err
	}
	session := &xpsStreamSession{
		ctx:               ctx,
		writer:            sw,
		renderer:          r,
		compression:       r.compression,
		keepEmbeddedFonts: options.KeepEmbeddedFonts,
		fonts:             make(map[xpsFontCacheKey]*xpsExportFont),
		images:            make(map[[32]byte]xpsExportImage),
	}
	if err := session.writeDocumentPages(ctx, r, pages, progress); err != nil {
		return err
	}
	if !r.printing {
		if err := session.writeMetadata(ctx, r); err != nil {
			return err
		}
	}
	return sw.Close(ctx)
}

// xpsStreamWriteOptions 根据OFD压缩策略与导出参数构造xpsgo.StreamWriteOptions
// 入参: compression OFD压缩选项, options XPS导出选项
// 返回: xpsgo.StreamWriteOptions 流式写出选项
func xpsStreamWriteOptions(compression CompressionOptions, options xpsExportOptions) xpsgo.StreamWriteOptions {
	swOpts := xpsgo.DefaultStreamWriteOptions()
	swOpts.AutoDiscard = true
	swOpts.Compact = true
	swOpts.EarlyContentTypes = options.EarlyContentTypes
	switch compression.Mode {
	case CompressionLossless, CompressionLossy:
		swOpts.Compression = xpsgo.CompressionOptimize
	default:
		swOpts.Compression = xpsgo.CompressionDeflate
	}
	return swOpts
}

// writeDocumentPages 在当前StreamWriter中开启一个固定文档并逐页写出全部内容与大纲
// 入参: ctx 取消Context, r 渲染器, pages 页面列表, progress 进度回调
// 返回: error 写出错误
func (s *xpsStreamSession) writeDocumentPages(ctx context.Context, r *Renderer, pages []RenderDocumentPage, progress func(int, int) error) error {
	docIdx, err := s.writer.BeginDocument(ctx)
	if err != nil {
		return err
	}
	docPart, _ := s.writer.DocumentPart(docIdx)
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	pageIDToIndex := make(map[string]int, len(pages))
	for i, p := range pages {
		if p.Source.ID != "" {
			pageIDToIndex[p.Source.ID] = i
		} else if p.Content != nil && p.Content.ID != "" {
			pageIDToIndex[p.Content.ID] = i
		}
	}
	s.pageAnchors = make(map[int][]xpsPageAnchor)
	s.anchorSeen = make(map[string]bool)
	var cachedLinks map[int][]PageLink
	if !r.printing {
		cachedLinks, err = s.collectNavigationAnchors(ctx, r, docIdx, pages, pageIDToIndex)
		if err != nil {
			return err
		}
	}
	pageParts := make([]string, len(pages))
	for i := range pages {
		if err := ctx.Err(); err != nil {
			return err
		}
		content, err := pages[i].ReadContent(ctx, r.reader)
		if err != nil {
			return fmt.Errorf("failed to read page %d: %w", i+1, err)
		}
		wXPS := pages[i].Box.W * codecxps.UnitPerMM
		hXPS := pages[i].Box.H * codecxps.UnitPerMM
		xpsPage := xpsgo.NewPage(wXPS, hXPS, "zh-CN")
		anchorName := fmt.Sprintf("page_%d_%d", docIdx+1, i+1)
		xpsPage.Name = anchorName
		xpsPage.LinkTargets = append(xpsPage.LinkTargets, anchorName)
		pr := &xpsPageRenderer{
			session:  s,
			page:     xpsPage,
			widthMM:  pages[i].Box.W,
			heightMM: pages[i].Box.H,
		}
		if err := r.renderCanvasPageToContext(canvas.NewContext(pr), content, !r.transparentBackground); err != nil {
			return fmt.Errorf("failed to render XPS page %d: %w", i+1, err)
		}
		if pr.err != nil {
			return fmt.Errorf("failed to render XPS page %d: %w", i+1, pr.err)
		}
		if s.err != nil {
			return fmt.Errorf("failed to render XPS page %d: %w", i+1, s.err)
		}
		if !r.printing {
			s.appendPageAnchors(xpsPage, i)
			s.appendPageLinks(cachedLinks[i], xpsPage, docIdx, docPart, pages, pageIDToIndex)
		}
		pagePart, err := s.writer.AddPage(ctx, xpsPage)
		if err != nil {
			return fmt.Errorf("failed to write XPS page %d: %w", i+1, err)
		}
		pageParts[i] = pagePart
		pages[i].Content = nil
		if progress != nil {
			if err := progress(i+1, len(pages)); err != nil {
				return err
			}
		}
	}
	if !r.printing {
		if err := s.writeOutlines(ctx, r, docIdx, docPart, pages, pageParts, pageIDToIndex); err != nil {
			return err
		}
	}
	return s.writer.EndDocument(ctx)
}

// Size 返回当前页面毫米尺寸，实现canvas.Renderer
// 返回: float64 宽(mm), float64 高(mm)
func (r *xpsPageRenderer) Size() (float64, float64) {
	return r.widthMM, r.heightMM
}

// appendElement 将XPS元素追加到当前隔离组或页面根节点
// 入参: elem 待追加的视觉元素
func (r *xpsPageRenderer) appendElement(elem xpsgo.Element) {
	if len(r.groupStack) > 0 {
		top := r.groupStack[len(r.groupStack)-1]
		top.Elements = append(top.Elements, elem)
		return
	}
	r.page.Elements = append(r.page.Elements, elem)
}

// beginTransparencyGroup 在XPS页面上压入带Opacity的隔离Canvas组
// 入参: alpha 0-255整体透明度
// 返回: bool 是否成功开启
func (r *xpsPageRenderer) beginTransparencyGroup(alpha uint8) bool {
	if r.err != nil {
		return false
	}
	group := xpsgo.NewCanvas()
	if alpha < 255 {
		group.Opacity = float64(alpha) / 255.0
	}
	r.appendElement(group)
	r.groupStack = append(r.groupStack, group)
	return true
}

// endTransparencyGroup 弹出当前透明隔离组
func (r *xpsPageRenderer) endTransparencyGroup() {
	if len(r.groupStack) > 0 {
		r.groupStack = r.groupStack[:len(r.groupStack)-1]
	}
}

// RenderPath 将canvas路径与填充/描边样式转换为XPS Path元素，实现canvas.Renderer
// 入参: path 路径, style 绘制样式, m 变换矩阵
func (r *xpsPageRenderer) RenderPath(path *canvas.Path, style canvas.Style, m canvas.Matrix) {
	if r.err != nil || path == nil || path.Empty() {
		return
	}
	if style.HasFill() {
		r.emitFillPath(path, style.Fill, style.FillRule, m)
	}
	if style.HasStroke() && r.err == nil {
		r.emitStrokePath(path, style, m)
	}
}

// emitFillPath 将单次填充路径输出为XPS Path
// 入参: path 源路径, paint 填充画刷, rule 填充规则, m 变换矩阵
func (r *xpsPageRenderer) emitFillPath(path *canvas.Path, paint canvas.Paint, rule canvas.FillRule, m canvas.Matrix) {
	fillRule := xpsgo.GeometryNonZero
	if rule == canvas.EvenOdd {
		fillRule = xpsgo.GeometryEvenOdd
	}
	geo, err := canvasPathToXPSGeometry(path, m, r.heightMM, fillRule)
	if err != nil || geo == nil || len(geo.Figures) == 0 {
		if err != nil {
			r.err = err
		}
		return
	}
	brush := r.buildXPSBrush(paint, m)
	if brush == nil {
		return
	}
	p := xpsgo.NewPath(geo)
	p.Fill = brush
	r.appendElement(p)
}

// emitStrokePath 将单次描边路径输出为XPS Path，非均匀变换自动展开为轮廓
// 入参: path 源路径, style 描边样式, m 变换矩阵
func (r *xpsPageRenderer) emitStrokePath(path *canvas.Path, style canvas.Style, m canvas.Matrix) {
	sx := math.Hypot(m[0][0], m[1][0])
	sy := math.Hypot(m[0][1], m[1][1])
	uniform := sx > 1e-12 && sy > 1e-12 && math.Abs(sx-sy) <= 1e-4*max(sx, sy) && math.Abs(m[0][0]*m[0][1]+m[1][0]*m[1][1]) <= 1e-4*sx*sy
	if !uniform || style.StrokeWidth <= 0 {
		options := canvasStrokeOptions(style.StrokeWidth, style.StrokeCapper, style.StrokeJoiner, canvas.Tolerance)
		if len(style.Dashes) > 0 {
			if offset, dashes := normalizeDashPattern(style.DashOffset, style.Dashes); len(dashes) > 0 {
				options.DashOffset, options.Dashes = canvas.ScaleDash(style.StrokeWidth, offset, dashes)
				options.DashOffset, options.Dashes = normalizeDashPattern(options.DashOffset, options.Dashes)
			}
		}
		geomBackend, err := r.session.renderer.Geometry()
		if err != nil {
			r.err = err
			return
		}
		stroked, err := canvasStrokeFillPath(geomBackend, path, options)
		if err != nil {
			r.err = err
			return
		}
		r.emitFillPath(stroked, style.Stroke, canvas.NonZero, m)
		return
	}
	geo, err := canvasPathToXPSGeometry(path, m, r.heightMM, xpsgo.GeometryNonZero)
	if err != nil || geo == nil || len(geo.Figures) == 0 {
		if err != nil {
			r.err = err
		}
		return
	}
	for i := range geo.Figures {
		geo.Figures[i].IsFilled = false
	}
	brush := r.buildXPSBrush(style.Stroke, m)
	if brush == nil {
		return
	}
	scale := (sx + sy) * 0.5
	thickness := style.StrokeWidth * scale * codecxps.UnitPerMM
	if thickness <= 0 {
		return
	}
	p := xpsgo.NewPath(geo)
	p.Stroke = brush
	p.StrokeThickness = thickness
	capStyle := canvasCapToXPS(style.StrokeCapper)
	p.StrokeStartLineCap = capStyle
	p.StrokeEndLineCap = capStyle
	p.StrokeDashCap = capStyle
	joinStyle, miter := canvasJoinToXPS(style.StrokeJoiner)
	if joinStyle == xpsgo.LineJoinMiter && miter > 0 && miter < 1 {
		joinStyle = xpsgo.LineJoinBevel
		miter = 0
	}
	p.StrokeLineJoin = joinStyle
	if miter >= 1 {
		p.StrokeMiterLimit = miter
	}
	if len(style.Dashes) > 0 {
		if offset, dashes := normalizeDashPattern(style.DashOffset, style.Dashes); len(dashes) > 0 {
			if len(dashes)%2 == 1 {
				dashes = append(dashes, dashes...)
			}
			p.StrokeDashArray = dashes
			if offset != 0 {
				p.StrokeDashOffset = offset
			}
		}
	}
	r.appendElement(p)
}

// buildXPSBrush 将canvas.Paint转换为XPS Brush
// 入参: paint 画刷, m 变换矩阵
// 返回: *xpsgo.Brush XPS画刷
func (r *xpsPageRenderer) buildXPSBrush(paint canvas.Paint, m canvas.Matrix) *xpsgo.Brush {
	if paint.Gradient != nil {
		return r.buildXPSGradientBrush(paint.Gradient, m)
	}
	if paint.Color.A == 0 {
		return nil
	}
	return xpsgo.SolidBrush(unpremultiplyRGBA(paint.Color))
}

// buildXPSGradientBrush 将线性或同心径向渐变转换为XPS画刷
// 入参: grad canvas渐变, m 变换矩阵
// 返回: *xpsgo.Brush XPS画刷
func (r *xpsPageRenderer) buildXPSGradientBrush(grad canvas.Gradient, m canvas.Matrix) *xpsgo.Brush {
	toXPS := func(pt canvas.Point) xpsgo.Point {
		tp := m.Dot(pt)
		return xpsgo.Point{X: tp.X * codecxps.UnitPerMM, Y: (r.heightMM - tp.Y) * codecxps.UnitPerMM}
	}
	axisAligned := math.Abs(m[0][1]) <= 1e-9 && math.Abs(m[1][0]) <= 1e-9 && m[0][0] > 0 && m[1][1] > 0
	buildRadial := func(c1, c0 canvas.Point, radius float64, stops []xpsgo.GradientStop) *xpsgo.Brush {
		if axisAligned {
			sx := math.Hypot(m[0][0], m[1][0]) * codecxps.UnitPerMM
			sy := math.Hypot(m[0][1], m[1][1]) * codecxps.UnitPerMM
			return xpsgo.RadialGradientBrush(toXPS(c1), toXPS(c0), max(1e-6, radius*sx), max(1e-6, radius*sy), stops)
		}
		rad := max(1e-6, radius)
		b := xpsgo.RadialGradientBrush(xpsgo.Point{X: c1.X, Y: c1.Y}, xpsgo.Point{X: c0.X, Y: c0.Y}, rad, rad, stops)
		mat := xpsgo.Matrix{
			A: m[0][0] * codecxps.UnitPerMM,
			B: -m[1][0] * codecxps.UnitPerMM,
			C: m[0][1] * codecxps.UnitPerMM,
			D: -m[1][1] * codecxps.UnitPerMM,
			E: m[0][2] * codecxps.UnitPerMM,
			F: (r.heightMM - m[1][2]) * codecxps.UnitPerMM,
		}
		b.Transform = &mat
		return b
	}
	reverseXPSStops := func(stops []xpsgo.GradientStop) []xpsgo.GradientStop {
		rev := make([]xpsgo.GradientStop, len(stops))
		for i, stop := range stops {
			rev[len(stops)-1-i] = xpsgo.GradientStop{
				Offset: clampUnit(1.0 - stop.Offset),
				Color:  stop.Color,
			}
		}
		return rev
	}
	remapConcentricStops := func(stops []xpsgo.GradientStop, r0Ratio float64) []xpsgo.GradientStop {
		out := make([]xpsgo.GradientStop, 0, len(stops)+1)
		out = append(out, xpsgo.GradientStop{Offset: 0, Color: stops[0].Color})
		for _, stop := range stops {
			out = append(out, xpsgo.GradientStop{
				Offset: clampUnit(r0Ratio + stop.Offset*(1.0-r0Ratio)),
				Color:  stop.Color,
			})
		}
		return out
	}
	buildRadialWithInner := func(c0, c1 canvas.Point, r0, r1 float64, stops []xpsgo.GradientStop, spread xpsgo.SpreadMethod) (*xpsgo.Brush, bool) {
		if r0 > r1 {
			c0, c1 = c1, c0
			r0, r1 = r1, r0
			stops = reverseXPSStops(stops)
		}
		if r1 <= 1e-6 {
			return &xpsgo.Brush{Kind: xpsgo.BrushSolidColor, Opacity: 1, Color: stops[len(stops)-1].Color}, true
		}
		if r0 > 1e-6 {
			if math.Hypot(c1.X-c0.X, c1.Y-c0.Y) > 1e-6 {
				return nil, false
			}
			r0Ratio := clampUnit(r0 / r1)
			stops = remapConcentricStops(stops, r0Ratio)
		}
		b := buildRadial(c1, c0, r1, stops)
		b.SpreadMethod = spread
		return b, true
	}
	switch src := grad.(type) {
	case *canvas.LinearGradient:
		stops := canvasStopsToXPS(src.Grad)
		if len(stops) == 0 {
			return nil
		}
		if len(stops) == 1 {
			return &xpsgo.Brush{Kind: xpsgo.BrushSolidColor, Opacity: 1, Color: stops[0].Color}
		}
		sx := math.Hypot(m[0][0], m[1][0])
		sy := math.Hypot(m[0][1], m[1][1])
		conformal := sx > 1e-12 && sy > 1e-12 && math.Abs(sx-sy) <= 1e-4*max(sx, sy) && math.Abs(m[0][0]*m[0][1]+m[1][0]*m[1][1]) <= 1e-4*sx*sy
		if conformal {
			return xpsgo.LinearGradientBrush(toXPS(src.Start), toXPS(src.End), stops)
		}
		b := xpsgo.LinearGradientBrush(xpsgo.Point{X: src.Start.X, Y: src.Start.Y}, xpsgo.Point{X: src.End.X, Y: src.End.Y}, stops)
		mat := xpsgo.Matrix{
			A: m[0][0] * codecxps.UnitPerMM,
			B: -m[1][0] * codecxps.UnitPerMM,
			C: m[0][1] * codecxps.UnitPerMM,
			D: -m[1][1] * codecxps.UnitPerMM,
			E: m[0][2] * codecxps.UnitPerMM,
			F: (r.heightMM - m[1][2]) * codecxps.UnitPerMM,
		}
		b.Transform = &mat
		return b
	case *canvas.RadialGradient:
		stops := canvasStopsToXPS(src.Grad)
		if len(stops) == 0 {
			return nil
		}
		if len(stops) == 1 {
			return &xpsgo.Brush{Kind: xpsgo.BrushSolidColor, Opacity: 1, Color: stops[0].Color}
		}
		if b, ok := buildRadialWithInner(src.C0, src.C1, src.R0, src.R1, stops, xpsgo.SpreadPad); ok {
			return b
		}
		return nil
	default:
		return nil
	}
}

// canvasPathToXPSGeometry 将canvas.Path经矩阵变换并翻转Y轴转换为XPS Geometry
// 入参: path 源路径, m 变换矩阵, pageH 页面高度(mm), rule 填充规则
// 返回: *xpsgo.Geometry XPS路径几何, error 构建错误
func canvasPathToXPSGeometry(path *canvas.Path, m canvas.Matrix, pageH float64, rule xpsgo.GeometryFillRule) (*xpsgo.Geometry, error) {
	if path == nil || path.Empty() {
		return nil, nil
	}
	transformed := path.Copy().Transform(m).ReplaceArcs()
	mapPt := func(pt canvas.Point) xpsgo.Point {
		return xpsgo.Point{X: pt.X * codecxps.UnitPerMM, Y: (pageH - pt.Y) * codecxps.UnitPerMM}
	}
	gb := xpsgo.NewGeometryBuilder(rule)
	scanner := transformed.Scanner()
	hasFigure := false
	for scanner.Scan() {
		switch scanner.Cmd() {
		case canvas.MoveToCmd:
			gb.MoveTo(mapPt(scanner.End()))
			hasFigure = true
		case canvas.LineToCmd:
			gb.LineTo(mapPt(scanner.End()))
		case canvas.QuadToCmd:
			gb.QuadTo(mapPt(scanner.CP1()), mapPt(scanner.End()))
		case canvas.CubeToCmd:
			gb.CubicTo(mapPt(scanner.CP1()), mapPt(scanner.CP2()), mapPt(scanner.End()))
		case canvas.CloseCmd:
			gb.Close()
		}
	}
	if !hasFigure {
		return nil, nil
	}
	return gb.Build()
}

// unpremultiplyRGBA 将预乘color.RGBA还原为非预乘color.NRGBA
// 入参: c 预乘RGBA颜色
// 返回: color.NRGBA 非预乘颜色
func unpremultiplyRGBA(c color.RGBA) color.NRGBA {
	if c.A == 0 {
		return color.NRGBA{}
	}
	if c.A == 255 {
		return color.NRGBA{R: c.R, G: c.G, B: c.B, A: 255}
	}
	a := uint32(c.A)
	return color.NRGBA{
		R: uint8(min(255, (uint32(c.R)*255+a/2)/a)),
		G: uint8(min(255, (uint32(c.G)*255+a/2)/a)),
		B: uint8(min(255, (uint32(c.B)*255+a/2)/a)),
		A: c.A,
	}
}

// canvasStopsToXPS 将canvas渐变色标转换为XPS GradientStop列表
// 入参: stops canvas色标
// 返回: []xpsgo.GradientStop XPS色标
func canvasStopsToXPS(stops canvas.Grad) []xpsgo.GradientStop {
	out := make([]xpsgo.GradientStop, 0, len(stops))
	for _, s := range stops {
		out = append(out, xpsgo.GradientStop{
			Offset: clampUnit(s.Offset),
			Color:  xpsgo.SolidBrush(unpremultiplyRGBA(s.Color)).Color,
		})
	}
	return out
}

// canvasCapToXPS 将canvas线帽类型映射为XPS LineCap
// 入参: capper canvas线帽Interface
// 返回: xpsgo.LineCap XPS线帽
func canvasCapToXPS(capper canvas.Capper) xpsgo.LineCap {
	switch capper.(type) {
	case canvas.RoundCapper:
		return xpsgo.LineCapRound
	case canvas.SquareCapper:
		return xpsgo.LineCapSquare
	default:
		return xpsgo.LineCapFlat
	}
}

// canvasJoinToXPS 将canvas连接类型映射为XPS LineJoin及斜接上限
// 入参: joiner canvas连接Interface
// 返回: xpsgo.LineJoin XPS连接样式, float64 斜接上限
func canvasJoinToXPS(joiner canvas.Joiner) (xpsgo.LineJoin, float64) {
	switch j := joiner.(type) {
	case canvas.RoundJoiner:
		return xpsgo.LineJoinRound, 0
	case canvas.BevelJoiner:
		return xpsgo.LineJoinBevel, 0
	case canvas.MiterJoiner:
		return xpsgo.LineJoinMiter, j.Limit
	default:
		return xpsgo.LineJoinMiter, 10
	}
}
