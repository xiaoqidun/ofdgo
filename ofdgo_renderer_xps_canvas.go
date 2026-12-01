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
	"image"
	"image/color"
	"io"
	"math"
	"strings"

	"github.com/tdewolff/canvas"
	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// XPSExportOptions 配置OFD导出XPS 1.0或OpenXPS的方言、流式交错策略与可选PrintTicket打印票据
type XPSExportOptions struct {
	Format                string
	InterleaveBytes       int64
	EarlyContentTypes     bool
	JobPrintSettings      *xpsgo.PrintSettings
	DocumentPrintSettings *xpsgo.PrintSettings
	PagePrintSettings     func(pageIndex int) *xpsgo.PrintSettings
}

// xpsStreamSession 管理单次XPS或OpenXPS流式写出期间共享的字体与图像去重缓存
type xpsStreamSession struct {
	ctx         context.Context
	writer      *xpsgo.StreamWriter
	renderer    *Renderer
	compression CompressionOptions
	fonts       map[[32]byte]*xpsExportFont
	images      map[[32]byte]xpsExportImage
	docIndex    int
	pageAnchors map[int][]xpsPageAnchor
	anchorSeen  map[string]bool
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

// xpsExportImage 缓存已写入流式写出器的图像URI及其像素尺寸
type xpsExportImage struct {
	uri    string
	width  int
	height int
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

// xpsOutputFormat 将格式字符串解析为xpsgo.Format
// 入参: format 格式标识xps、oxps或openxps
// 返回: xpsgo.Format 方言枚举, error 不支持的格式错误
func xpsOutputFormat(format string) (xpsgo.Format, error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "xps":
		return xpsgo.FormatXPS, nil
	case "oxps", "openxps":
		return xpsgo.FormatOpenXPS, nil
	default:
		return xpsgo.FormatUnknown, fmt.Errorf("unsupported XPS format %q", format)
	}
}

// RenderXPS 按指定方言流式输出多页XPS 1.0或OpenXPS文档，保留文字、矢量、图像、书签、链接与元数据
// 入参: ctx 取消上下文, r 渲染器, format 格式标识xps或oxps, pages 待输出页面列表, writer 输出流, progress 进度回调
// 返回: error 导出或取消错误
func (DefaultBackend) RenderXPS(ctx context.Context, r *Renderer, format string, pages []RenderDocumentPage, writer io.Writer, progress func(int, int) error) error {
	return renderXPSPagesWithOptions(ctx, r, XPSExportOptions{Format: format}, pages, writer, progress)
}

// renderXPSPagesWithOptions 按导出选项与可选PrintTicket将单文档页面序列流式写出为XPS或OpenXPS
// 入参: ctx 取消上下文, r 渲染器, options XPS导出选项, pages 页面列表, writer 输出流, progress 进度回调
// 返回: error 导出或取消错误
func renderXPSPagesWithOptions(ctx context.Context, r *Renderer, options XPSExportOptions, pages []RenderDocumentPage, writer io.Writer, progress func(int, int) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(pages) == 0 {
		return fmt.Errorf("no pages found")
	}
	xpsFormat, err := xpsOutputFormat(options.Format)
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
	if options.JobPrintSettings != nil {
		if _, err := sw.SetPrintTicket(ctx, "", options.JobPrintSettings); err != nil {
			return err
		}
	}
	session := &xpsStreamSession{
		ctx:         ctx,
		writer:      sw,
		renderer:    r,
		compression: r.compression,
		fonts:       make(map[[32]byte]*xpsExportFont),
		images:      make(map[[32]byte]xpsExportImage),
	}
	if err := session.writeDocumentPages(ctx, r, options, pages, progress); err != nil {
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
func xpsStreamWriteOptions(compression CompressionOptions, options XPSExportOptions) xpsgo.StreamWriteOptions {
	swOpts := xpsgo.DefaultStreamWriteOptions()
	swOpts.AutoDiscard = true
	swOpts.Compact = true
	swOpts.InterleaveBytes = options.InterleaveBytes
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
// 入参: ctx 取消上下文, r 渲染器, options 导出选项, pages 页面列表, progress 进度回调
// 返回: error 写出错误
func (s *xpsStreamSession) writeDocumentPages(ctx context.Context, r *Renderer, options XPSExportOptions, pages []RenderDocumentPage, progress func(int, int) error) error {
	docIdx, err := s.writer.BeginDocument(ctx)
	if err != nil {
		return err
	}
	s.docIndex = docIdx
	docPart, _ := s.writer.DocumentPart(docIdx)
	if options.DocumentPrintSettings != nil && docPart != "" {
		if _, err := s.writer.SetPrintTicket(ctx, docPart, options.DocumentPrintSettings); err != nil {
			return err
		}
	}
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
	if !r.printing {
		s.collectNavigationAnchors(ctx, r, docIdx, pages, pageIDToIndex)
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
		if err := r.renderCanvasContext(canvas.NewContext(pr), content); err != nil {
			return fmt.Errorf("failed to render XPS page %d: %w", i+1, err)
		}
		if pr.err != nil {
			return fmt.Errorf("failed to render XPS page %d: %w", i+1, pr.err)
		}
		if !r.printing {
			s.appendPageAnchors(xpsPage, i)
			s.appendPageLinks(ctx, r, content, xpsPage, docIdx, docPart, pages, pageIDToIndex)
		}
		pagePart, err := s.writer.AddPage(ctx, xpsPage)
		if err != nil {
			return fmt.Errorf("failed to write XPS page %d: %w", i+1, err)
		}
		pageParts[i] = pagePart
		if options.PagePrintSettings != nil {
			if pageSettings := options.PagePrintSettings(i); pageSettings != nil {
				if _, err := s.writer.SetPrintTicket(ctx, pagePart, pageSettings); err != nil {
					return err
				}
			}
		}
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
	brush, err := r.buildXPSBrush(paint, m, geo)
	if err != nil {
		r.err = err
		return
	}
	if brush == nil {
		return
	}
	p := xpsgo.NewPath(geo)
	p.Fill = brush
	r.appendElement(p)
}

// emitStrokePath 将单次描边路径输出为XPS Path，非均匀变换或渐变描边自动展开为轮廓
// 入参: path 源路径, style 描边样式, m 变换矩阵
func (r *xpsPageRenderer) emitStrokePath(path *canvas.Path, style canvas.Style, m canvas.Matrix) {
	sx := math.Hypot(m[0][0], m[1][0])
	sy := math.Hypot(m[0][1], m[1][1])
	uniform := sx > 1e-12 && sy > 1e-12 && math.Abs(sx-sy) <= 1e-4*max(sx, sy) && math.Abs(m[0][0]*m[0][1]+m[1][0]*m[1][1]) <= 1e-4*sx*sy
	if !uniform || style.StrokeWidth <= 0 {
		options := canvasStrokeOptions(style.StrokeWidth, style.StrokeCapper, style.StrokeJoiner, canvas.Tolerance)
		if len(style.Dashes) > 0 {
			if offset, dashes := normalizeCanvasDash(style.DashOffset, style.Dashes); len(dashes) > 0 {
				options.DashOffset, options.Dashes = canvas.ScaleDash(style.StrokeWidth, offset, dashes)
				options.DashOffset, options.Dashes = normalizeCanvasDash(options.DashOffset, options.Dashes)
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
	brush, err := r.buildXPSBrush(style.Stroke, m, geo)
	if err != nil {
		r.err = err
		return
	}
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
	p.StrokeLineJoin = joinStyle
	if miter > 0 {
		p.StrokeMiterLimit = miter
	}
	if len(style.Dashes) > 0 && style.StrokeWidth > 0 {
		dashes := make([]float64, len(style.Dashes))
		for i, d := range style.Dashes {
			dashes[i] = max(0, d/style.StrokeWidth)
		}
		p.StrokeDashArray = dashes
		if style.DashOffset != 0 {
			p.StrokeDashOffset = style.DashOffset / style.StrokeWidth
		}
	}
	r.appendElement(p)
}

// buildXPSBrush 将canvas.Paint转换为XPS Brush，网格渐变自动光栅化为裁剪ImageBrush
// 入参: paint 画刷, m 变换矩阵, geo 目标几何（用于网格包围盒采样）
// 返回: *xpsgo.Brush XPS画刷, error 构建错误
func (r *xpsPageRenderer) buildXPSBrush(paint canvas.Paint, m canvas.Matrix, geo *xpsgo.Geometry) (*xpsgo.Brush, error) {
	if paint.Gradient != nil {
		return r.buildXPSGradientBrush(paint.Gradient, m, geo)
	}
	if paint.Color.A == 0 {
		return nil, nil
	}
	return xpsgo.SolidBrush(unpremultiplyRGBA(paint.Color)), nil
}

// buildXPSGradientBrush 将线性、径向或网格渐变转换为XPS画刷
// 入参: grad canvas渐变, m 变换矩阵, geo 目标几何
// 返回: *xpsgo.Brush XPS画刷, error 构建错误
func (r *xpsPageRenderer) buildXPSGradientBrush(grad canvas.Gradient, m canvas.Matrix, geo *xpsgo.Geometry) (*xpsgo.Brush, error) {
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
	switch src := grad.(type) {
	case *canvas.LinearGradient:
		stops := canvasStopsToXPS(src.Grad)
		if len(stops) == 0 {
			return nil, nil
		}
		return xpsgo.LinearGradientBrush(toXPS(src.Start), toXPS(src.End), stops), nil
	case *canvas.RadialGradient:
		stops := canvasStopsToXPS(src.Grad)
		if len(stops) == 0 {
			return nil, nil
		}
		return buildRadial(src.C1, src.C0, src.R1, stops), nil
	case rasterGradientCanvas:
		if src.gradient == nil {
			return nil, nil
		}
		if src.gradient.Kind == RasterMesh || src.gradient.Sample != nil {
			return r.rasterizeGradientToBrush(src.gradient, m, geo)
		}
		stops := colorStopsToXPS(src.gradient.Stops)
		if len(stops) == 0 {
			return nil, nil
		}
		spread := xpsgo.SpreadPad
		if src.gradient.Spread != nil {
			switch src.gradient.Spread.MapType {
			case "Repeat":
				spread = xpsgo.SpreadRepeat
			case "Reflect":
				spread = xpsgo.SpreadReflect
			}
		}
		if src.gradient.Kind == RasterLinear {
			s := canvas.Point{X: src.gradient.Start.X, Y: src.gradient.Start.Y}
			e := canvas.Point{X: src.gradient.End.X, Y: src.gradient.End.Y}
			b := xpsgo.LinearGradientBrush(toXPS(s), toXPS(e), stops)
			b.SpreadMethod = spread
			return b, nil
		}
		if src.gradient.Kind == RasterRadial && src.gradient.R0 <= 1e-6 {
			c0 := canvas.Point{X: src.gradient.Start.X, Y: src.gradient.Start.Y}
			c1 := canvas.Point{X: src.gradient.End.X, Y: src.gradient.End.Y}
			b := buildRadial(c1, c0, src.gradient.R1, stops)
			b.SpreadMethod = spread
			return b, nil
		}
		return r.rasterizeGradientToBrush(src.gradient, m, geo)
	default:
		return nil, nil
	}
}

// rasterizeGradientToBrush 将网格渐变或双圆径向渐变光栅采样为精确包围盒的XPS ImageBrush
// 入参: g 光栅渐变定义, m 变换矩阵, geo 目标几何
// 返回: *xpsgo.Brush XPS图像画刷, error 采样或编码错误
func (r *xpsPageRenderer) rasterizeGradientToBrush(g *RasterGradient, m canvas.Matrix, geo *xpsgo.Geometry) (*xpsgo.Brush, error) {
	bounds, ok := codecxps.GeometryBounds(geo, codecxps.Identity())
	if !ok || bounds.Width <= 1e-6 || bounds.Height <= 1e-6 {
		return nil, nil
	}
	dpi := max(96.0, r.session.renderer.dpi)
	if r.session.compression.Mode == CompressionLossy && r.session.compression.ImageDPI() > 0 {
		dpi = min(dpi, float64(r.session.compression.ImageDPI()))
	}
	pxW := max(1, min(4096, int(math.Ceil(bounds.Width*dpi/96.0))))
	pxH := max(1, min(4096, int(math.Ceil(bounds.Height*dpi/96.0))))
	invM := m.Inv()
	img := image.NewNRGBA(image.Rect(0, 0, pxW, pxH))
	var sampler *MeshSampler
	if g.Kind == RasterMesh && g.Mesh != nil {
		sampler = g.Mesh.NewSampler()
	}
	for py := range pxH {
		yXPS := bounds.Y + (float64(py)+0.5)*bounds.Height/float64(pxH)
		yMM := r.heightMM - yXPS*codecxps.MMPerUnit
		for px := range pxW {
			xXPS := bounds.X + (float64(px)+0.5)*bounds.Width/float64(pxW)
			xMM := xXPS * codecxps.MMPerUnit
			local := invM.Dot(canvas.Point{X: xMM, Y: yMM})
			var c color.RGBA
			if sampler != nil {
				c = sampler.At(local.X, local.Y)
			} else {
				c = sampleRasterGradientPoint(g, local.X, local.Y)
			}
			img.SetNRGBA(px, py, unpremultiplyRGBA(c))
		}
	}
	info, err := r.session.addGoImage(img)
	if err != nil {
		return nil, err
	}
	vb := xpsgo.Rect{Width: float64(info.width), Height: float64(info.height)}
	return xpsgo.ImageBrush(info.uri, vb, bounds), nil
}

// sampleRasterGradientPoint 计算局部点在轴向或双圆径向渐变中的颜色采样
// 入参: g 渐变模型, x, y 局部坐标
// 返回: color.RGBA 预乘RGBA颜色
func sampleRasterGradientPoint(g *RasterGradient, x, y float64) color.RGBA {
	t := 0.0
	if g.Kind == RasterLinear {
		dx, dy := g.End.X-g.Start.X, g.End.Y-g.Start.Y
		l2 := dx*dx + dy*dy
		if l2 > 1e-12 {
			t = ((x-g.Start.X)*dx + (y-g.Start.Y)*dy) / l2
		}
	} else {
		dist := math.Hypot(x-g.End.X, y-g.End.Y)
		denom := g.R1 - g.R0
		if math.Abs(denom) > 1e-12 {
			t = (dist - g.R0) / denom
		}
	}
	if g.Spread != nil {
		switch g.Spread.MapType {
		case "Repeat":
			t = t - math.Floor(t)
		case "Reflect":
			p := math.Mod(math.Abs(t), 2)
			if p > 1 {
				t = 2 - p
			} else {
				t = p
			}
		default:
			t = clampUnit(t)
		}
	} else {
		t = clampUnit(t)
	}
	if g.Sample != nil {
		return g.Sample(t)
	}
	if len(g.Stops) == 0 {
		return color.RGBA{}
	}
	if t <= g.Stops[0].Offset {
		return g.Stops[0].Color
	}
	last := g.Stops[len(g.Stops)-1]
	if t >= last.Offset {
		return last.Color
	}
	for i := 1; i < len(g.Stops); i++ {
		a, b := g.Stops[i-1], g.Stops[i]
		if t <= b.Offset {
			span := b.Offset - a.Offset
			f := 0.0
			if span > 1e-12 {
				f = (t - a.Offset) / span
			}
			lerp := func(u, v uint8) uint8 {
				return uint8(math.Round(float64(u)*(1-f) + float64(v)*f))
			}
			return color.RGBA{R: lerp(a.Color.R, b.Color.R), G: lerp(a.Color.G, b.Color.G), B: lerp(a.Color.B, b.Color.B), A: lerp(a.Color.A, b.Color.A)}
		}
	}
	return last.Color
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

// colorStopsToXPS 将OFD内部ColorStop切片转换为XPS GradientStop列表
// 入参: stops 颜色停靠点
// 返回: []xpsgo.GradientStop XPS色标
func colorStopsToXPS(stops []ColorStop) []xpsgo.GradientStop {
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
// 入参: capper canvas线帽接口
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
// 入参: joiner canvas连接接口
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
