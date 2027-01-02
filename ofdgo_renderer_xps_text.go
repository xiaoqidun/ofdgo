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
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"image/color"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// xpsElementSink 抽象DirectPageBuilder与内存Canvas录制器共用的四项流式元素输出接口
type xpsElementSink interface {
	PushCanvas(opts *xpsgo.DirectCanvasOptions) error
	PopCanvas() error
	WritePathDirect(data *xpsgo.Geometry, opts *xpsgo.DirectPathOptions) error
	WriteGlyphsDirect(fontURI string, font *xpsgo.FontResource, emSize float64, origin xpsgo.Point, clusters []xpsgo.GlyphBuildCluster, opts *xpsgo.DirectGlyphsOptions) error
}

// xpsCanvasSink 将流式元素调用录制为标准*xpsgo.Canvas对象树，供原生VisualBrush底纹与远程ResourceDictionary模板复用
type xpsCanvasSink struct {
	ctx       context.Context
	root      *xpsgo.Canvas
	stack     []*xpsgo.Canvas
	elemCount int
	maxElems  int
	hasVisual bool
	limitHit  bool
}

// xpsPageRenderer 实现PageVisitor并向xpsElementSink流式输出矢量图元、文字与隔离透明组
type xpsPageRenderer struct {
	ctx               context.Context
	session           *xpsStreamSession
	renderer          *Renderer
	geometry          GeometryBackend
	builder           xpsElementSink
	scratch           *xpsPageScratch
	widthMM           float64
	heightMM          float64
	canvasDepth       int
	pattern           bool
	patternPage       *Matrix
	patternReferences map[*Pattern]bool
	glyphBounds       map[xpsGlyphBoundsKey]Box
	pendingGlyphs     *xpsPendingGlyphRun
	text              PageText
	collectLinks      bool
	actionSources     []actionSource
}

// xpsPendingGlyphRun 暂存同容器同样式相邻文本行以便按ECMA-388 Indices标准合批为单个Glyphs元素
type xpsPendingGlyphRun struct {
	font      *xpsExportFont
	emSizeXPS float64
	fill      color.NRGBA
	fauxBold  bool
	hasLin    bool
	hasText   bool
	xpsLin    xpsgo.Matrix
	invLin    xpsgo.Matrix
	glyphs    []xpsPositionedGlyph
	clusters  []xpsPositionedCluster
}

// xpsPositionedGlyph 保存单个已定位字形的编号与双坐标系坐标
type xpsPositionedGlyph struct {
	gid  uint16
	xpsX float64
	xpsY float64
	mmX  float64
	mmY  float64
}

// xpsPositionedCluster 保存单个字形簇的真实原文及在连续定位切片中的区间索引
type xpsPositionedCluster struct {
	text  string
	start int
	end   int
}

// newXPSCanvasSink 创建带元素数量上限的XPS画布录制器
// 入参: ctx 取消上下文, clip 可选根画布裁剪几何, maxElems 最大录制元素数
// 返回: *xpsCanvasSink 录制器实例
func newXPSCanvasSink(ctx context.Context, clip *xpsgo.Geometry, maxElems int) *xpsCanvasSink {
	root := &xpsgo.Canvas{ElementProperties: xpsgo.ElementProperties{Opacity: 1, Clip: cloneXPSGeometry(clip)}}
	return &xpsCanvasSink{ctx: ctx, root: root, stack: []*xpsgo.Canvas{root}, maxElems: maxElems}
}

// cloneXPSMatrix 复制可选XPS仿射矩阵指针
// 入参: m 源矩阵指针
// 返回: *xpsgo.Matrix 独立矩阵副本
func cloneXPSMatrix(m *xpsgo.Matrix) *xpsgo.Matrix {
	if m == nil {
		return nil
	}
	v := *m
	return &v
}

// cloneXPSGeometry 深拷贝XPS几何视图，避免后续复用的GeometryBuilder覆写其切片
// 入参: g 源几何视图
// 返回: *xpsgo.Geometry 独立几何副本
func cloneXPSGeometry(g *xpsgo.Geometry) *xpsgo.Geometry {
	if g == nil {
		return nil
	}
	out := &xpsgo.Geometry{
		ResourceKey:       g.ResourceKey,
		FillRule:          g.FillRule,
		Transform:         cloneXPSMatrix(g.Transform),
		TransformResource: g.TransformResource,
	}
	if len(g.Figures) > 0 {
		out.Figures = make([]xpsgo.GeometryFigure, len(g.Figures))
		for i, fig := range g.Figures {
			fig.Segments = slices.Clone(fig.Segments)
			out.Figures[i] = fig
		}
	}
	return out
}

// directBrushToModel 将值类型DirectBrush转换为独立*xpsgo.Brush模型
// 入参: b 流式画刷值
// 返回: *xpsgo.Brush 画刷模型指针
func directBrushToModel(b xpsgo.DirectBrush) *xpsgo.Brush {
	switch b.Kind {
	case xpsgo.DirectBrushNone:
		return nil
	case xpsgo.DirectBrushSolid8:
		brush := xpsgo.SolidBrush(b.Solid)
		if b.Opacity != 0 {
			brush.Opacity = b.Opacity
		}
		brush.Transform = cloneXPSMatrix(b.Transform)
		return brush
	case xpsgo.DirectBrushColor:
		c := b.Color
		c.Components = slices.Clone(c.Components)
		return &xpsgo.Brush{Kind: xpsgo.BrushSolidColor, Opacity: b.Opacity, Transform: cloneXPSMatrix(b.Transform), Color: c}
	case xpsgo.DirectBrushImage:
		return &xpsgo.Brush{
			Kind:            xpsgo.BrushImage,
			Opacity:         b.Opacity,
			Transform:       cloneXPSMatrix(b.Transform),
			ImageSource:     b.ImageSource,
			ImageProfileURI: b.ImageProfileURI,
			Viewbox:         b.Viewbox,
			Viewport:        b.Viewport,
			TileMode:        b.TileMode,
		}
	case xpsgo.DirectBrushLinearGradient:
		stops := make([]xpsgo.GradientStop, len(b.Stops))
		for i, st := range b.Stops {
			st.Color.Components = slices.Clone(st.Color.Components)
			stops[i] = st
		}
		return &xpsgo.Brush{
			Kind:                   xpsgo.BrushLinearGradient,
			Opacity:                b.Opacity,
			Transform:              cloneXPSMatrix(b.Transform),
			StartPoint:             b.StartPoint,
			EndPoint:               b.EndPoint,
			SpreadMethod:           b.SpreadMethod,
			ColorInterpolationMode: b.ColorSpace,
			Stops:                  stops,
		}
	case xpsgo.DirectBrushRadialGradient:
		stops := make([]xpsgo.GradientStop, len(b.Stops))
		for i, st := range b.Stops {
			st.Color.Components = slices.Clone(st.Color.Components)
			stops[i] = st
		}
		return &xpsgo.Brush{
			Kind:                   xpsgo.BrushRadialGradient,
			Opacity:                b.Opacity,
			Transform:              cloneXPSMatrix(b.Transform),
			Center:                 b.Center,
			GradientOrigin:         b.GradientOrigin,
			RadiusX:                b.RadiusX,
			RadiusY:                b.RadiusY,
			SpreadMethod:           b.SpreadMethod,
			ColorInterpolationMode: b.ColorSpace,
			Stops:                  stops,
		}
	case xpsgo.DirectBrushModel:
		return b.Model
	default:
		return nil
	}
}

// xpsRunHasText 判断单段字形簇是否包含清洗后非空的可搜索原文
// 入参: run 字形簇列表
// 返回: bool 是否含有效文本
func xpsRunHasText(run []xpsPositionedCluster) bool {
	for _, cl := range run {
		if cleanGlyphText(cl.text) != "" {
			return true
		}
	}
	return false
}

// xpsRunCanBuildGlyphs 前置校验单段同行字形推进是否有限且单调非负，避免合批延迟阶段才发现不可构建
// 入参: emSizeXPS DIP字号, hasLin 是否有线性变换, invLin 逆线性矩阵, allGlyphs 字形切片, run 字形簇切片
// 返回: bool 是否满足单元素Glyphs前置构建约束
func xpsRunCanBuildGlyphs(emSizeXPS float64, hasLin bool, invLin xpsgo.Matrix, allGlyphs []xpsPositionedGlyph, run []xpsPositionedCluster) bool {
	if len(run) == 0 || !finite(emSizeXPS) || emSizeXPS <= 0 {
		return false
	}
	var origin xpsgo.Point
	var prevX float64
	started := false
	for _, cl := range run {
		for _, g := range allGlyphs[cl.start:cl.end] {
			if !started {
				origin = xpsgo.Point{X: g.xpsX, Y: g.xpsY}
				prevX = 0
				started = true
				continue
			}
			dx, dy := g.xpsX-origin.X, g.xpsY-origin.Y
			if hasLin {
				dx = invLin.A*dx + invLin.C*dy
			}
			adv := (dx - prevX) * 100.0 / emSizeXPS
			if !finite(adv) || adv < -1e-4 {
				return false
			}
			prevX = dx
		}
	}
	return true
}

// canMergePendingGlyphRun 判断新文本行是否与当前暂存行样式、文本态一致且位于同一单调递增基线上
// 入参: pending 当前暂存行, font 字体, emSizeXPS 字号, fill 非预乘色, fauxBold 伪粗体, hasLin 线性标志, runHasText 新行是否含原文, xpsLin 线性矩阵, first 新行首字形, lastNew 新行尾字形, addClusters 新增簇数, addGlyphs 新增字形数
// 返回: bool 是否可安全合批
func canMergePendingGlyphRun(
	pending *xpsPendingGlyphRun,
	font *xpsExportFont,
	emSizeXPS float64,
	fill color.NRGBA,
	fauxBold bool,
	hasLin bool,
	runHasText bool,
	xpsLin xpsgo.Matrix,
	first, lastNew xpsPositionedGlyph,
	addClusters, addGlyphs int,
) bool {
	if pending == nil || len(pending.glyphs) == 0 || len(pending.clusters) == 0 {
		return false
	}
	if pending.font != font || pending.fill != fill || pending.fauxBold != fauxBold || pending.hasLin != hasLin || pending.hasText != runHasText {
		return false
	}
	if math.Abs(pending.emSizeXPS-emSizeXPS) > 1e-6 {
		return false
	}
	if hasLin && (math.Abs(pending.xpsLin.A-xpsLin.A) > 1e-6 || math.Abs(pending.xpsLin.B-xpsLin.B) > 1e-6 || math.Abs(pending.xpsLin.C-xpsLin.C) > 1e-6 || math.Abs(pending.xpsLin.D-xpsLin.D) > 1e-6) {
		return false
	}
	if len(pending.clusters)+addClusters > 4096 || len(pending.glyphs)+addGlyphs > 4096 {
		return false
	}
	last := pending.glyphs[len(pending.glyphs)-1]
	dx, dy := first.xpsX-last.xpsX, first.xpsY-last.xpsY
	if hasLin {
		dx, dy = pending.invLin.A*dx+pending.invLin.C*dy, pending.invLin.B*dx+pending.invLin.D*dy
	}
	if math.Abs(dy) > 1e-2 || dx < 0 || dx > emSizeXPS*12 {
		return false
	}
	origin := pending.glyphs[0]
	dx0, dy0 := first.xpsX-origin.xpsX, first.xpsY-origin.xpsY
	dx1, dy1 := lastNew.xpsX-origin.xpsX, lastNew.xpsY-origin.xpsY
	if hasLin {
		dx0, dy0 = pending.invLin.A*dx0+pending.invLin.C*dy0, pending.invLin.B*dx0+pending.invLin.D*dy0
		dx1, dy1 = pending.invLin.A*dx1+pending.invLin.C*dy1, pending.invLin.B*dx1+pending.invLin.D*dy1
	}
	return math.Abs(dy0) <= 1e-2 && dx0 >= 0 && math.Abs(dy1) <= 1e-2 && dx1 >= dx0
}

// buildNativeXPSDirectGradientBrush 按OFD渐变几何与矩阵构造值类型XPS原生流式渐变画刷，避免*xpsgo.Brush堆分配
// 入参: kind 渐变类型, start 起点或起始圆心, end 终点或结束圆心, r0 起始半径, r1 结束半径, stops XPS色标, spread 延展模式, m 局部到页面毫米变换矩阵, matStorage 调用方栈上矩阵存储指针
// 返回: xpsgo.DirectBrush XPS流式画刷值, bool 是否可原生表示
func buildNativeXPSDirectGradientBrush(kind PaintKind, start, end Point, r0, r1 float64, stops []xpsgo.GradientStop, spread xpsgo.SpreadMethod, m Matrix, matStorage *xpsgo.Matrix) (xpsgo.DirectBrush, bool) {
	if len(stops) == 0 {
		return xpsgo.DirectBrush{}, false
	}
	if len(stops) == 1 {
		return xpsgo.ColorDirectBrush(stops[0].Color), true
	}
	u := codecxps.UnitPerMM
	toXPS := func(pt Point) xpsgo.Point {
		tx, ty := m.Transform(pt.X, pt.Y)
		return xpsgo.Point{X: tx * u, Y: ty * u}
	}
	*matStorage = xpsgo.Matrix{A: m.a * u, B: m.b * u, C: m.c * u, D: m.d * u, E: m.e * u, F: m.f * u}
	if kind == PaintLinear {
		var b xpsgo.DirectBrush
		if matrixIsSimilarity(m) {
			b = xpsgo.LinearGradientDirectBrush(toXPS(start), toXPS(end), stops)
		} else {
			b = xpsgo.LinearGradientDirectBrush(xpsgo.Point{X: start.X, Y: start.Y}, xpsgo.Point{X: end.X, Y: end.Y}, stops)
			b.Transform = matStorage
		}
		b.SpreadMethod = spread
		return b, true
	}
	c0, c1 := start, end
	if r0 > r1 {
		c0, c1 = c1, c0
		r0, r1 = r1, r0
		rev := make([]xpsgo.GradientStop, len(stops))
		for i, st := range stops {
			rev[len(stops)-1-i] = xpsgo.GradientStop{Offset: clampUnit(1.0 - st.Offset), Color: st.Color}
		}
		stops = rev
	}
	if r1 <= 1e-6 {
		return xpsgo.ColorDirectBrush(stops[len(stops)-1].Color), true
	}
	if r0 > 1e-6 {
		if math.Hypot(c1.X-c0.X, c1.Y-c0.Y) > 1e-6 {
			return xpsgo.DirectBrush{}, false
		}
		r0Ratio := clampUnit(r0 / r1)
		remapped := make([]xpsgo.GradientStop, 0, len(stops)+1)
		remapped = append(remapped, xpsgo.GradientStop{Offset: 0, Color: stops[0].Color})
		for _, st := range stops {
			remapped = append(remapped, xpsgo.GradientStop{
				Offset: clampUnit(r0Ratio + st.Offset*(1.0-r0Ratio)),
				Color:  st.Color,
			})
		}
		stops = remapped
	}
	axisAligned := math.Abs(m.b) <= 1e-9 && math.Abs(m.c) <= 1e-9 && m.a > 0 && m.d > 0
	var b xpsgo.DirectBrush
	if axisAligned {
		sx := math.Hypot(m.a, m.b) * u
		sy := math.Hypot(m.c, m.d) * u
		b = xpsgo.RadialGradientDirectBrush(toXPS(c1), toXPS(c0), max(1e-6, r1*sx), max(1e-6, r1*sy), stops)
	} else {
		rad := max(1e-6, r1)
		b = xpsgo.RadialGradientDirectBrush(xpsgo.Point{X: c1.X, Y: c1.Y}, xpsgo.Point{X: c0.X, Y: c0.Y}, rad, rad, stops)
		b.Transform = matStorage
	}
	b.SpreadMethod = spread
	return b, true
}

// isPackedGlyphRune 判断码点是否落入内部打包字形私用区范围
// 入参: ch Unicode码点
// 返回: bool 是否为内部打包私用区码点
func isPackedGlyphRune(ch rune) bool {
	return ch >= 0xF0000 && ch <= 0xFFFFF
}

// cleanGlyphText 过滤内部打包私用区码点、非法UTF-8与XML 1.0禁止字符，并将换行规范为空格以符合XPS UnicodeString约束
// 入参: s 候选文本
// 返回: string 清洗后文本
func cleanGlyphText(s string) string {
	if s == "" {
		return ""
	}
	clean := true
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b < 0x20 && b != '\t' {
				clean = false
				break
			}
			i++
			continue
		}
		ch, size := utf8.DecodeRuneInString(s[i:])
		if (ch == utf8.RuneError && size == 1) || isPackedGlyphRune(ch) || !((ch >= 0x20 && ch <= 0xD7FF) || (ch >= 0xE000 && ch <= 0xFFFD) || (ch >= 0x10000 && ch <= 0x10FFFF)) {
			if isPackedGlyphRune(ch) {
				return ""
			}
			clean = false
			break
		}
		i += size
	}
	if clean {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		ch, size := utf8.DecodeRuneInString(s[i:])
		if ch == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if isPackedGlyphRune(ch) {
			return ""
		}
		if ch == '\r' || ch == '\n' {
			b.WriteByte(' ')
		} else if ch == '\t' || (ch >= 0x20 && ch <= 0xD7FF) || (ch >= 0xE000 && ch <= 0xFFFD) || (ch >= 0x10000 && ch <= 0x10FFFF) {
			b.WriteRune(ch)
		}
		i += size
	}
	return b.String()
}

// xpsTextNeedsClip 判断文本对象是否需要外层XPS裁剪，已完整覆盖全部字形的矩形裁剪可直接省略
// 入参: boundsCache 单工作Goroutine归一化EM字形包围盒缓存, scratch 可选页级复用缓冲, r 渲染器, geometry 几何后端, prepared 已准备字体, metrics 字体度量, sizeMM 字号(毫米), glyphs 已定位字形列表, gm 字形线性矩阵, fauxBold 伪粗体, rc 已解析页面裁剪
// 返回: bool 是否需要输出裁剪容器
func xpsTextNeedsClip(boundsCache map[xpsGlyphBoundsKey]Box, scratch *xpsPageScratch, r *Renderer, geometry GeometryBackend, prepared *PreparedFont, metrics FontMetrics, sizeMM float64, glyphs []xpsPositionedGlyph, gm Matrix, fauxBold float64, rc *resolvedClip) bool {
	if rc == nil || rc.none() {
		return false
	}
	if !rc.hasRect {
		return true
	}
	rect := rc.rect
	if prepared == nil || metrics == nil || len(glyphs) == 0 {
		return true
	}
	boldPad := 0.0
	if fauxBold > 0 {
		boldPad = sizeMM * fauxBold * 2
	}
	const tol = 1e-4
	minX, minY := rect.X-tol, rect.Y-tol
	maxX, maxY := rect.X+rect.W+tol, rect.Y+rect.H+tol
	var isDefaultGeom bool
	switch geometry.(type) {
	case DefaultBackend, *DefaultBackend:
		isDefaultGeom = true
	}
	if boundsCache != nil && isDefaultGeom {
		key := xpsGlyphBoundsKey{digest: prepared.digest}
		if key.digest == ([32]byte{}) {
			key.font = prepared
		}
		sfnt, hasSFNT := asSFNTFontMetrics(metrics)
		invUPEM := 0.0
		if hasSFNT && sfnt.UnitsPerEm() > 0 {
			invUPEM = 1.0 / float64(sfnt.UnitsPerEm())
		}
		glyphExceeds := func(emBox Box, g xpsPositionedGlyph) bool {
			if emBox == (Box{}) {
				return false
			}
			lb := Box{X: emBox.X * sizeMM, Y: emBox.Y * sizeMM, W: emBox.W * sizeMM, H: emBox.H * sizeMM}
			if boldPad > 0 {
				lb.X -= boldPad
				lb.Y -= boldPad
				lb.W += boldPad * 2
				lb.H += boldPad * 2
			}
			box := gm.TransformBox(lb)
			box.X += g.mmX
			box.Y += g.mmY
			return box.X < minX || box.Y < minY || box.X+box.W > maxX || box.Y+box.H > maxY
		}
		var missing []uint16
		var pending []int
		var seen map[uint16]struct{}
		for i, g := range glyphs {
			key.gid = g.gid
			if emBox, hit := boundsCache[key]; hit {
				if glyphExceeds(emBox, g) {
					return true
				}
				continue
			}
			if invUPEM > 0 {
				if xMin, yMin, xMax, yMax, empty, ok := sfnt.outlines.FastGlyphBounds(g.gid); ok {
					if empty {
						boundsCache[key] = Box{}
						continue
					}
					fastBox := Box{
						X: float64(xMin) * invUPEM,
						Y: -float64(yMax) * invUPEM,
						W: float64(xMax-xMin) * invUPEM,
						H: float64(yMax-yMin) * invUPEM,
					}
					if !glyphExceeds(fastBox, g) {
						continue
					}
				}
			}
			pending = append(pending, i)
			if seen == nil {
				seen = make(map[uint16]struct{})
			}
			if _, dup := seen[g.gid]; !dup {
				seen[g.gid] = struct{}{}
				missing = append(missing, g.gid)
			}
		}
		if len(pending) == 0 {
			return false
		}
		var dst []GeometryPath
		if scratch != nil {
			dst = scratch.scratchOutlines[:0]
		}
		outlines, err := r.preparedOutlinesEM(prepared, metrics, missing, dst)
		if scratch != nil {
			scratch.scratchOutlines = outlines
		}
		if err != nil {
			return true
		}
		for i, gid := range missing {
			var lb Box
			if len(outlines[i]) > 0 {
				lb, err = geometry.Bounds(outlines[i])
				if err != nil {
					return true
				}
			}
			key.gid = gid
			boundsCache[key] = lb
		}
		for _, idx := range pending {
			g := glyphs[idx]
			key.gid = g.gid
			if glyphExceeds(boundsCache[key], g) {
				return true
			}
		}
		return false
	}
	gids := make([]uint16, len(glyphs))
	for i, g := range glyphs {
		gids[i] = g.gid
	}
	outlines, err := r.preparedOutlines(prepared, metrics, gids, sizeMM)
	if err != nil {
		return true
	}
	for i, g := range glyphs {
		if len(outlines[i]) == 0 {
			continue
		}
		lb, err := geometry.Bounds(outlines[i])
		if err != nil {
			return true
		}
		if boldPad > 0 {
			lb.X -= boldPad
			lb.Y -= boldPad
			lb.W += boldPad * 2
			lb.H += boldPad * 2
		}
		box := gm.TransformBox(lb)
		box.X += g.mmX
		box.Y += g.mmY
		if box.X < minX || box.Y < minY || box.X+box.W > maxX || box.Y+box.H > maxY {
			return true
		}
	}
	return false
}

// xpsResolveRuneGID 零分配解析单个Unicode码点对应的字体GID，空白字符缺失时回退空格字形
// 入参: metrics 字体度量, numGlyphs 字体总字形数, ch Unicode码点
// 返回: uint16 字形编号, bool 是否成功解析
func xpsResolveRuneGID(metrics FontMetrics, numGlyphs int, ch rune) (uint16, bool) {
	if gid := metrics.GlyphIndex(ch); gid != 0 && (numGlyphs <= 0 || int(gid) < numGlyphs) {
		return gid, true
	}
	if unicode.IsSpace(ch) {
		if spaceID := metrics.GlyphIndex(' '); spaceID != 0 && (numGlyphs <= 0 || int(spaceID) < numGlyphs) {
			return spaceID, true
		}
	}
	return 0, false
}

// xpsResolveGlyphID 解析OFD字形对应的唯一字体GID，空白字符缺失时回退空格字形
// 入参: metrics 字体度量, numGlyphs 字体总字形数, glyph OFD字形描述
// 返回: uint16 字形编号, bool 是否成功解析
func xpsResolveGlyphID(metrics FontMetrics, numGlyphs int, glyph textGlyph) (uint16, bool) {
	if glyph.GlyphID > 0 && glyph.GlyphID <= 0xFFFF && (numGlyphs <= 0 || glyph.GlyphID < numGlyphs) {
		return uint16(glyph.GlyphID), true
	}
	if glyph.GlyphID < 0 {
		if ch, sz := utf8.DecodeRuneInString(glyph.Text); sz > 0 && sz == len(glyph.Text) {
			if gid := metrics.GlyphIndex(ch); gid != 0 && (numGlyphs <= 0 || int(gid) < numGlyphs) {
				return gid, true
			}
		}
	}
	if strings.TrimSpace(glyph.Text) == "" {
		if spaceID := metrics.GlyphIndex(' '); spaceID != 0 && (numGlyphs <= 0 || int(spaceID) < numGlyphs) {
			return spaceID, true
		}
	}
	return 0, false
}

// xpsCapFromString 将OFD线帽字符串映射为XPS LineCap
// 入参: cap 线帽名
// 返回: xpsgo.LineCap XPS线帽
func xpsCapFromString(cap string) xpsgo.LineCap {
	switch cap {
	case "Round":
		return xpsgo.LineCapRound
	case "Square":
		return xpsgo.LineCapSquare
	default:
		return xpsgo.LineCapFlat
	}
}

// xpsJoinFromOptions 将OFD线段连接与斜接上限映射为XPS LineJoin与有效MiterLimit
// 入参: join 连接样式名, limit 斜接上限
// 返回: xpsgo.LineJoin XPS连接样式, float64 斜接上限
func xpsJoinFromOptions(join string, limit float64) (xpsgo.LineJoin, float64) {
	switch join {
	case "Round":
		return xpsgo.LineJoinRound, 0
	case "Bevel":
		return xpsgo.LineJoinBevel, 0
	default:
		if limit > 0 && limit < 1 {
			return xpsgo.LineJoinBevel, 0
		}
		if limit <= 0 {
			limit = 10
		}
		return xpsgo.LineJoinMiter, limit
	}
}

// xpsNativePatternTileMode 判断无重叠OFD底纹的反射策略能否无损映射为XPS原生VisualBrush的TileMode
// 入参: reflect 反射方式, w 单元格宽, h 单元格高, xstep 横向步进, ystep 纵向步进
// 返回: xpsgo.TileMode 原生平铺模式, bool 是否支持无损原生映射
func xpsNativePatternTileMode(reflect string, w, h, xstep, ystep float64) (xpsgo.TileMode, bool) {
	switch reflect {
	case "", "Normal":
		return xpsgo.TileRepeat, true
	case "Column":
		return xpsgo.TileFlipX, math.Abs(xstep-w) <= 1e-5
	case "Row":
		return xpsgo.TileFlipY, math.Abs(ystep-h) <= 1e-5
	case "RowAndColumn":
		return xpsgo.TileFlipXY, math.Abs(xstep-w) <= 1e-5 && math.Abs(ystep-h) <= 1e-5
	default:
		return xpsgo.TileNone, false
	}
}

// xpsReadSFNTUnitsPerEm 轻量读取单面SFNT的head表unitsPerEm字段，零整字体解析与克隆
// 入参: data SFNT字节
// 返回: uint16 unitsPerEm值，不可读时返回0
func xpsReadSFNTUnitsPerEm(data []byte) uint16 {
	if len(data) < 12 {
		return 0
	}
	numTables := int(binary.BigEndian.Uint16(data[4:6]))
	if 12+numTables*16 > len(data) {
		return 0
	}
	for i := range numTables {
		off := 12 + i*16
		if data[off] == 'h' && data[off+1] == 'e' && data[off+2] == 'a' && data[off+3] == 'd' {
			tblOff := int(binary.BigEndian.Uint32(data[off+8 : off+12]))
			tblLen := int(binary.BigEndian.Uint32(data[off+12 : off+16]))
			if tblOff >= 0 && tblLen >= 20 && tblOff+20 <= len(data) {
				return binary.BigEndian.Uint16(data[tblOff+18 : tblOff+20])
			}
			return 0
		}
	}
	return 0
}

// PushCanvas 向录制树压入新的Canvas子容器
// 入参: opts 画布属性选项
// 返回: error 预算或状态错误
func (s *xpsCanvasSink) PushCanvas(opts *xpsgo.DirectCanvasOptions) error {
	if s.maxElems > 0 && s.elemCount >= s.maxElems {
		s.limitHit = true
		return nil
	}
	s.elemCount++
	c := &xpsgo.Canvas{ElementProperties: xpsgo.ElementProperties{Opacity: 1}}
	if opts != nil {
		c.Name = opts.Name
		c.Language = opts.Language
		c.NavigateURI = opts.NavigateURI
		if opts.Opacity != nil {
			c.Opacity = *opts.Opacity
		}
		c.RenderTransform = cloneXPSMatrix(opts.RenderTransform)
		c.RenderTransformResource = opts.RenderTransformResource
		c.Clip = cloneXPSGeometry(opts.Clip)
		c.OpacityMask = opts.OpacityMask
		c.EdgeMode = opts.EdgeMode
		c.AutomationName = opts.AutomationName
		c.AutomationHelpText = opts.AutomationHelpText
		c.Resources = opts.Resources
	}
	parent := s.stack[len(s.stack)-1]
	parent.Elements = append(parent.Elements, c)
	s.stack = append(s.stack, c)
	return nil
}

// PopCanvas 弹出当前录制的Canvas容器
// 返回: error 栈平衡错误
func (s *xpsCanvasSink) PopCanvas() error {
	if s.limitHit {
		return nil
	}
	if len(s.stack) > 1 {
		s.stack = s.stack[:len(s.stack)-1]
	}
	return nil
}

// WritePathDirect 将流式路径录制为*xpsgo.Path元素并附加到当前Canvas
// 入参: data 路径几何视图, opts 路径属性选项
// 返回: error 构建错误
func (s *xpsCanvasSink) WritePathDirect(data *xpsgo.Geometry, opts *xpsgo.DirectPathOptions) error {
	if s.maxElems > 0 && s.elemCount >= s.maxElems {
		s.limitHit = true
		return nil
	}
	s.elemCount++
	p := &xpsgo.Path{
		ElementProperties: xpsgo.ElementProperties{Opacity: 1},
		Data:              cloneXPSGeometry(data),
	}
	if opts != nil {
		p.Name = opts.Name
		p.Language = opts.Language
		p.NavigateURI = opts.NavigateURI
		if opts.Opacity != nil {
			p.Opacity = *opts.Opacity
		}
		p.RenderTransform = cloneXPSMatrix(opts.RenderTransform)
		p.RenderTransformResource = opts.RenderTransformResource
		p.Clip = cloneXPSGeometry(opts.Clip)
		p.OpacityMask = opts.OpacityMask
		p.Fill = directBrushToModel(opts.Fill)
		p.Stroke = directBrushToModel(opts.Stroke)
		if p.Fill != nil && p.Fill.Kind == xpsgo.BrushVisual || p.Stroke != nil && p.Stroke.Kind == xpsgo.BrushVisual {
			s.hasVisual = true
		}
		p.StrokeThickness = opts.StrokeThickness
		if len(opts.StrokeDashArray) > 0 {
			p.StrokeDashArray = slices.Clone(opts.StrokeDashArray)
		}
		p.StrokeDashOffset = opts.StrokeDashOffset
		p.StrokeDashCap = opts.StrokeDashCap
		p.StrokeStartLineCap = opts.StrokeStartLineCap
		p.StrokeEndLineCap = opts.StrokeEndLineCap
		p.StrokeLineJoin = opts.StrokeLineJoin
		p.StrokeMiterLimit = opts.StrokeMiterLimit
		p.SnapsToDevicePixels = opts.SnapsToDevicePixels
		p.AutomationName = opts.AutomationName
		p.AutomationHelpText = opts.AutomationHelpText
	}
	parent := s.stack[len(s.stack)-1]
	parent.Elements = append(parent.Elements, p)
	return nil
}

// WriteGlyphsDirect 将流式字形序列录制为*xpsgo.Glyphs元素并附加到当前Canvas
// 入参: fontURI 字体URI, font 可选解析字体资源, emSize 96DPI字号, origin 起始基线坐标, clusters 字形簇切片, opts 字形属性选项
// 返回: error 构建错误
func (s *xpsCanvasSink) WriteGlyphsDirect(fontURI string, font *xpsgo.FontResource, emSize float64, origin xpsgo.Point, clusters []xpsgo.GlyphBuildCluster, opts *xpsgo.DirectGlyphsOptions) error {
	if s.maxElems > 0 && s.elemCount >= s.maxElems {
		s.limitHit = true
		return nil
	}
	s.elemCount++
	var bo xpsgo.GlyphsBuildOptions
	if opts != nil {
		bo = xpsgo.GlyphsBuildOptions{
			BidiLevel:               opts.BidiLevel,
			IsSideways:              opts.IsSideways,
			StyleSimulations:        opts.StyleSimulations,
			Fill:                    directBrushToModel(opts.Fill),
			CaretStops:              opts.CaretStops,
			DeviceFontName:          opts.DeviceFontName,
			Name:                    opts.Name,
			Language:                opts.Language,
			NavigateURI:             opts.NavigateURI,
			Opacity:                 opts.Opacity,
			RenderTransform:         cloneXPSMatrix(opts.RenderTransform),
			RenderTransformResource: opts.RenderTransformResource,
			Clip:                    cloneXPSGeometry(opts.Clip),
			OpacityMask:             opts.OpacityMask,
			Tracking:                opts.Tracking,
			OmitDefaultAdvanceWidth: opts.OmitDefaultAdvanceWidth,
			RejectMissingGlyphs:     opts.RejectMissingGlyphs,
		}
	}
	g, err := xpsgo.NewGlyphsBuilder(fontURI, font, emSize).BuildClusters(s.ctx, clusters, origin, &bo)
	if err != nil {
		return err
	}
	parent := s.stack[len(s.stack)-1]
	parent.Elements = append(parent.Elements, g)
	return nil
}

// ensureScratch 返回当前渲染器可复用的临时缓冲集合，缺省时按需惰性创建
// 返回: *xpsPageScratch 复用缓冲集合
func (r *xpsPageRenderer) ensureScratch() *xpsPageScratch {
	if r.scratch == nil {
		r.scratch = newXPSPageScratch()
		if r.glyphBounds != nil {
			r.scratch.glyphBounds = r.glyphBounds
		} else {
			r.glyphBounds = r.scratch.glyphBounds
		}
	}
	return r.scratch
}

// renderPage 遍历单页OFD语义并流式输出原生XPS页面内容
// 入参: page 页面内容, fillWhite 是否绘制不透明白色页面背景
// 返回: error 渲染或编码错误
func (r *xpsPageRenderer) renderPage(page *PageContent, fillWhite bool) error {
	if page == nil {
		return nil
	}
	if box, err := r.renderer.PageBoxContext(r.ctx, page); err == nil && (box.X != 0 || box.Y != 0) {
		shift := TranslationMatrix(-box.X, -box.Y)
		r.patternPage = &shift
	}
	if fillWhite {
		w := r.widthMM * codecxps.UnitPerMM
		h := r.heightMM * codecxps.UnitPerMM
		geo, err := r.ensureScratch().pathGB.Reset(xpsgo.GeometryNonZero).
			Rect(xpsgo.Rect{Width: w, Height: h}).
			View()
		if err != nil {
			return err
		}
		if err := r.builder.WritePathDirect(geo, &xpsgo.DirectPathOptions{
			Fill: xpsgo.SolidDirectBrush(color.NRGBA{R: 255, G: 255, B: 255, A: 255}),
		}); err != nil {
			return err
		}
	}
	prevCtx := r.renderer.pageContext
	r.renderer.pageContext = r.ctx
	defer func() { r.renderer.pageContext = prevCtx }()
	if err := r.renderer.WalkPageContext(r.ctx, page, r); err != nil {
		return err
	}
	r.flushPendingGlyphs()
	if r.renderer.OnPageText != nil {
		r.renderer.OnPageText(page, &r.text)
	}
	return nil
}

// BeginTransparencyGroup 在XPS页面上压入带Opacity的隔离Canvas组，实现PageTransparencyGroups
// 入参: alpha 0-255整体透明度
// 返回: bool 是否成功开启
func (r *xpsPageRenderer) BeginTransparencyGroup(alpha uint8) bool {
	if r.session.sessionErr() != nil {
		return false
	}
	r.flushPendingGlyphs()
	var opts xpsgo.DirectCanvasOptions
	if alpha < 255 {
		op := float64(alpha) / 255.0
		opts.Opacity = &op
	}
	if err := r.builder.PushCanvas(&opts); err != nil {
		r.session.recordErr(err)
		return false
	}
	r.canvasDepth++
	return true
}

// EndTransparencyGroup 弹出当前透明隔离组，实现PageTransparencyGroups
func (r *xpsPageRenderer) EndTransparencyGroup() {
	r.flushPendingGlyphs()
	if r.canvasDepth > 0 {
		r.canvasDepth--
		if err := r.builder.PopCanvas(); err != nil {
			r.session.recordErr(err)
		}
	}
}

// writeXPSTextGlyphsDirect 复用页级scratch切片直接向DirectPageBuilder流式写出标准XPS Glyphs元素
// 入参: font 已注册字体, emSizeXPS DIP字号, fill 非预乘填充色, fauxBold 是否伪粗体, hasLin 是否有线性变换, xpsLin 线性矩阵, invLin 逆线性矩阵, allGlyphs 字形切片, run 字形簇切片
// 返回: bool 是否满足推进约束并完成写出, error 流式写出错误
func (r *xpsPageRenderer) writeXPSTextGlyphsDirect(
	font *xpsExportFont,
	emSizeXPS float64,
	fill color.NRGBA,
	fauxBold bool,
	hasLin bool,
	xpsLin, invLin xpsgo.Matrix,
	allGlyphs []xpsPositionedGlyph,
	run []xpsPositionedCluster,
) (bool, error) {
	if len(run) == 0 {
		return true, nil
	}
	scratch := r.ensureScratch()
	totalGlyphs := 0
	hasAnyText := false
	if cap(scratch.scratchTexts) < len(run) {
		scratch.scratchTexts = make([]string, len(run))
	} else {
		scratch.scratchTexts = scratch.scratchTexts[:len(run)]
	}
	textsBuf := scratch.scratchTexts
	for i, cl := range run {
		totalGlyphs += cl.end - cl.start
		textsBuf[i] = cleanGlyphText(cl.text)
		if textsBuf[i] != "" {
			hasAnyText = true
		}
	}
	if totalGlyphs == 0 {
		return true, nil
	}
	first := allGlyphs[run[0].start]
	origin := xpsgo.Point{X: first.xpsX, Y: first.xpsY}
	localXsBuf := scratch.scratchLocalXs[:0]
	if cap(localXsBuf) < totalGlyphs {
		localXsBuf = make([]float64, 0, totalGlyphs)
	}
	for _, cl := range run {
		for _, g := range allGlyphs[cl.start:cl.end] {
			dx, dy := g.xpsX-origin.X, g.xpsY-origin.Y
			if hasLin {
				dx = invLin.A*dx + invLin.C*dy
			}
			localXsBuf = append(localXsBuf, dx)
		}
	}
	scratch.scratchLocalXs = localXsBuf
	if cap(scratch.scratchClusters) < len(run) {
		scratch.scratchClusters = make([]xpsgo.GlyphBuildCluster, len(run))
	} else {
		scratch.scratchClusters = scratch.scratchClusters[:len(run)]
	}
	clustersBuf := scratch.scratchClusters
	if cap(scratch.scratchItems) < totalGlyphs {
		scratch.scratchItems = make([]xpsgo.GlyphBuildItem, totalGlyphs)
	} else {
		scratch.scratchItems = scratch.scratchItems[:totalGlyphs]
	}
	itemsBuf := scratch.scratchItems
	gIdx := 0
	boldExtra := 0.0
	if fauxBold {
		boldExtra = 2
	}
	canOmitAdv := font != nil && font.metrics != nil && font.unitsPerEm > 0
	invUpem100 := 0.0
	if canOmitAdv {
		invUpem100 = 100.0 / float64(font.unitsPerEm)
	}
	for ci, cl := range run {
		txt := textsBuf[ci]
		if hasAnyText && txt == "" {
			txt = " "
		}
		itemStart := gIdx
		for _, g := range allGlyphs[cl.start:cl.end] {
			item := xpsgo.GlyphBuildItem{GlyphID: g.gid}
			if gIdx+1 < totalGlyphs {
				adv := (localXsBuf[gIdx+1] - localXsBuf[gIdx]) * 100.0 / emSizeXPS
				if !finite(adv) || adv < -1e-4 {
					return false, nil
				}
				if adv < 0 {
					adv = 0
				}
				if !canOmitAdv || math.Abs(adv-(float64(font.metrics.GlyphAdvance(g.gid))*invUpem100+boldExtra)) > 1e-6 {
					item.AdvanceWidth = adv
					item.HasAdvanceWidth = true
				}
			}
			itemsBuf[gIdx] = item
			gIdx++
		}
		clustersBuf[ci] = xpsgo.GlyphBuildCluster{Text: txt, Glyphs: itemsBuf[itemStart:gIdx]}
	}
	opts := xpsgo.DirectGlyphsOptions{
		Fill:                    xpsgo.SolidDirectBrush(fill),
		OmitDefaultAdvanceWidth: true,
	}
	if fauxBold {
		opts.StyleSimulations = xpsgo.StyleSimulationBold
	}
	emitOrigin := origin
	var mat xpsgo.Matrix
	if hasLin {
		emitOrigin = xpsgo.Point{}
		mat = xpsgo.Matrix{A: xpsLin.A, B: xpsLin.B, C: xpsLin.C, D: xpsLin.D, E: origin.X, F: origin.Y}
		opts.RenderTransform = &mat
	}
	if err := r.builder.WriteGlyphsDirect(font.uri, nil, emSizeXPS, emitOrigin, clustersBuf, &opts); err != nil {
		return false, err
	}
	return true, nil
}

// flushPendingGlyphs 将暂存的合批文本行提交为单个XPS Glyphs元素并清空暂存状态
func (r *xpsPageRenderer) flushPendingGlyphs() {
	pending := r.pendingGlyphs
	if pending == nil || len(pending.clusters) == 0 {
		r.pendingGlyphs = nil
		return
	}
	r.pendingGlyphs = nil
	ok, err := r.writeXPSTextGlyphsDirect(
		pending.font,
		pending.emSizeXPS,
		pending.fill,
		pending.fauxBold,
		pending.hasLin,
		pending.xpsLin,
		pending.invLin,
		pending.glyphs,
		pending.clusters,
	)
	if !ok {
		if err != nil {
			r.session.recordErr(err)
		} else if r.ctx.Err() != nil {
			r.session.recordErr(r.ctx.Err())
		} else {
			r.session.recordErr(fmt.Errorf("failed to build XPS glyphs element"))
		}
	}
}

// observeCompositeAction 在单遍遍历中同步采集复合图元自身的点击动作，消除二次全页遍历
// 入参: object 复合图元对象, state 继承状态
func (r *xpsPageRenderer) observeCompositeAction(object *CompositeObject, state RenderState) {
	if r.pattern || !r.collectLinks || object == nil || len(object.Actions) == 0 {
		return
	}
	goObj := GraphicObject{Type: "CompositeObject", CompositeObject: object}
	r.actionSources = appendWalkActionSource(r.actionSources, &goObj, state)
}

// renderTemplatePage 在多页导出时将无子模板的模板页注册为共享远程ResourceDictionary并通过VisualBrush跨页复用
// 入参: template 模板页内容, offsetX 页面视口横偏移, offsetY 页面视口纵偏移, pageOrigin 页面原点变换
// 返回: bool 是否已由共享字典复用处理, error 录制或写入错误
func (r *xpsPageRenderer) renderTemplatePage(template *PageContent, offsetX, offsetY float64, pageOrigin *Matrix) (bool, error) {
	if r.session == nil || r.session.totalPages <= 1 || r.renderer == nil || r.renderer.OnPageText != nil || r.renderer.stampBgPending || r.pattern || r.canvasDepth != 0 || template == nil {
		return false, nil
	}
	if r.widthMM <= 0 || r.heightMM <= 0 {
		return false, nil
	}
	key := xpsTemplateKey{
		template:      template,
		widthMM:       r.widthMM,
		heightMM:      r.heightMM,
		offsetX:       offsetX,
		offsetY:       offsetY,
		printing:      r.renderer.printing,
		printContents: r.renderer.printContents,
		compat:        r.renderer.compatibility.Normalize(),
	}
	entry, err := r.session.getOrBuildTemplateDictionary(r.ctx, key, func() (*xpsCachedTemplate, error) {
		sink := newXPSCanvasSink(r.ctx, nil, 4096)
		subScratch := newXPSPageScratch()
		sub := &xpsPageRenderer{
			ctx:          r.ctx,
			session:      r.session,
			renderer:     r.renderer,
			geometry:     r.geometry,
			builder:      sink,
			scratch:      subScratch,
			widthMM:      r.widthMM,
			heightMM:     r.heightMM,
			patternPage:  r.patternPage,
			glyphBounds:  subScratch.glyphBounds,
			collectLinks: !r.renderer.printing,
		}
		unbind := r.renderer.bindPageResources(template)
		defer unbind()
		for order := range 3 {
			if err := r.renderer.walkLayers(template.Content.Layer, order, pageOrigin, sub); err != nil {
				return nil, err
			}
		}
		sub.flushPendingGlyphs()
		if sessErr := r.session.sessionErr(); sessErr != nil {
			return nil, sessErr
		}
		if sink.limitHit || sink.hasVisual {
			return &xpsCachedTemplate{unsupported: true}, nil
		}
		if len(sink.root.Elements) == 0 {
			return &xpsCachedTemplate{empty: true, actionSources: slices.Clone(sub.actionSources)}, nil
		}
		dict := &xpsgo.ResourceDictionary{
			Entries: []xpsgo.ResourceEntry{{Key: "T", Value: sink.root}},
		}
		dictURI, err := r.session.writer.AddResourceDictionaryWithOptions(r.ctx, dict, true)
		if err != nil {
			return nil, err
		}
		return &xpsCachedTemplate{dictURI: dictURI, actionSources: slices.Clone(sub.actionSources)}, nil
	})
	if err != nil {
		return true, err
	}
	if entry == nil || entry.unsupported {
		return false, nil
	}
	if r.collectLinks && len(entry.actionSources) > 0 {
		r.actionSources = append(r.actionSources, entry.actionSources...)
	}
	if entry.empty || entry.dictURI == "" {
		return true, nil
	}
	r.flushPendingGlyphs()
	u := codecxps.UnitPerMM
	pageRect := xpsgo.Rect{Width: r.widthMM * u, Height: r.heightMM * u}
	if err := r.builder.PushCanvas(&xpsgo.DirectCanvasOptions{
		Resources: &xpsgo.ResourceDictionary{Source: entry.dictURI},
	}); err != nil {
		return true, err
	}
	rectGeo, err := r.ensureScratch().pathGB.Reset(xpsgo.GeometryNonZero).Rect(pageRect).View()
	if err != nil {
		_ = r.builder.PopCanvas()
		return true, err
	}
	vb := &xpsgo.Brush{
		Kind:            xpsgo.BrushVisual,
		Opacity:         1,
		Viewbox:         pageRect,
		Viewport:        pageRect,
		TileMode:        xpsgo.TileNone,
		VisualReference: "T",
	}
	if err := r.builder.WritePathDirect(rectGeo, &xpsgo.DirectPathOptions{
		Fill: xpsgo.ModelDirectBrush(vb),
	}); err != nil {
		_ = r.builder.PopCanvas()
		return true, err
	}
	return true, r.builder.PopCanvas()
}

// getOrBuildTemplateDictionary 按模板键单飞构建并缓存共享远程资源字典
// 入参: ctx 取消上下文, key 模板缓存键, build 首次录制落盘回调
// 返回: *xpsCachedTemplate 缓存条目, error 构建或写入错误
func (s *xpsStreamSession) getOrBuildTemplateDictionary(ctx context.Context, key xpsTemplateKey, build func() (*xpsCachedTemplate, error)) (*xpsCachedTemplate, error) {
	for {
		s.tplMu.Lock()
		if existing, ok := s.tplEntries[key]; ok {
			s.tplMu.Unlock()
			return existing, nil
		}
		if call, ok := s.tplInflight[key]; ok {
			s.tplMu.Unlock()
			select {
			case <-call.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if call.err == nil {
				return call.entry, nil
			}
			if errors.Is(call.err, context.Canceled) || errors.Is(call.err, context.DeadlineExceeded) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				continue
			}
			return nil, call.err
		}
		call := &xpsTemplateCall{done: make(chan struct{})}
		if s.tplInflight == nil {
			s.tplInflight = make(map[xpsTemplateKey]*xpsTemplateCall)
		}
		s.tplInflight[key] = call
		s.tplMu.Unlock()
		var entry *xpsCachedTemplate
		var err error
		func() {
			defer func() {
				call.entry, call.err = entry, err
				s.tplMu.Lock()
				if err == nil && entry != nil {
					if s.tplEntries == nil {
						s.tplEntries = make(map[xpsTemplateKey]*xpsCachedTemplate)
					}
					if len(s.tplEntries) >= xpsTemplateMaxEntries {
						clear(s.tplEntries)
					}
					s.tplEntries[key] = entry
				}
				if s.tplInflight[key] == call {
					delete(s.tplInflight, key)
				}
				s.tplMu.Unlock()
				close(call.done)
			}()
			entry, err = build()
		}()
		return entry, err
	}
}

// DrawObject 将单个OFD图形对象按类型分发写入XPS页面并在单遍遍历中同步采集点击动作，实现PageVisitor
// 入参: object 图形对象, state 继承状态
// 返回: error 渲染或编码错误
func (r *xpsPageRenderer) DrawObject(object *GraphicObject, state RenderState) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if err := r.session.sessionErr(); err != nil {
		return err
	}
	if !r.pattern && r.collectLinks {
		r.actionSources = appendWalkActionSource(r.actionSources, object, state)
	}
	if state.Hidden {
		return nil
	}
	switch object.Type {
	case "PathObject":
		return r.drawPathObject(*object.PathObject, state)
	case "TextObject":
		return r.drawTextObject(*object.TextObject, state)
	case "ImageObject":
		return r.drawImageObject(*object.ImageObject, state)
	default:
		return fmt.Errorf("unsupported graphic object %q", object.Type)
	}
}

// DrawStamp 将签章外观写入XPS页面，OFD矢量印章嵌入Canvas组、位图印章按指纹跨页复用，实现PageVisitor
// 入参: stamp 印章定义
// 返回: error 渲染或编码错误
func (r *xpsPageRenderer) DrawStamp(stamp Stamp) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if len(stamp.Data) == 0 {
		return nil
	}
	if !rasterPositive(stamp.Box.W) || !rasterPositive(stamp.Box.H) || (stamp.Clip != nil && (!rasterPositive(stamp.Clip.W) || !rasterPositive(stamp.Clip.H))) {
		return nil
	}
	if stamp.Type == "ofd" {
		return r.drawOFDStamp(stamp)
	}
	transparentWhite := r.renderer.compatibility.transparentStampBackground()
	alpha := r.renderer.compatibility.stampAlphaByte()
	cached, err := r.session.getOrEncodeBitmapStamp(r.ctx, stamp.Data, transparentWhite, alpha)
	if err != nil {
		return err
	}
	if cached.img.uri == "" || cached.pixelW <= 0 || cached.pixelH <= 0 {
		return nil
	}
	var clip *GeometryPath
	if stamp.Clip != nil {
		x0 := max(stamp.Box.X, stamp.Box.X+stamp.Clip.X)
		y0 := max(stamp.Box.Y, stamp.Box.Y+stamp.Clip.Y)
		x1 := min(stamp.Box.X+stamp.Box.W, stamp.Box.X+stamp.Clip.X+stamp.Clip.W)
		y1 := min(stamp.Box.Y+stamp.Box.H, stamp.Box.Y+stamp.Clip.Y+stamp.Clip.H)
		if x1 <= x0 || y1 <= y0 {
			return nil
		}
		rect := geometryRectangle(Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0})
		clip = &rect
	}
	placed := TranslationMatrix(stamp.Box.X, stamp.Box.Y).Multiply(Matrix{a: stamp.Box.W / float64(cached.pixelW), d: stamp.Box.H / float64(cached.pixelH)})
	return r.emitExportedImage(cached.img, cached.pixelW, cached.pixelH, placed, clip)
}

// drawOFDStamp 将OFD矢量印章渲染为带缩放定位、骑缝裁剪与透明度隔离的XPS Canvas子树，并跨页复用已解析印章
// 入参: s 印章定义
// 返回: error 渲染或解析错误
func (r *xpsPageRenderer) drawOFDStamp(s Stamp) error {
	clipBox := s.Box
	if s.Clip != nil {
		x0 := max(clipBox.X, s.Box.X+s.Clip.X)
		y0 := max(clipBox.Y, s.Box.Y+s.Clip.Y)
		x1 := min(clipBox.X+clipBox.W, s.Box.X+s.Clip.X+s.Clip.W)
		y1 := min(clipBox.Y+clipBox.H, s.Box.Y+s.Clip.Y+s.Clip.H)
		if x1 <= x0 || y1 <= y0 {
			return nil
		}
		clipBox = Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
	}
	cached, err := r.session.getOrLoadOFDStamp(r.ctx, r.renderer, s.Data)
	if err != nil {
		return err
	}
	if len(cached.pages) == 0 {
		return nil
	}
	child := cached.template
	if r.session.pageWorkers > 1 {
		forked, fErr := cached.template.Fork(r.ctx)
		if fErr != nil {
			return fErr
		}
		forked.transparentBackground = true
		forked.compatibility = cached.template.compatibility
		forked.renderingStamp = true
		defer forked.Close()
		child = forked
	}
	u := codecxps.UnitPerMM
	alpha := r.renderer.compatibility.stampAlphaByte()
	r.flushPendingGlyphs()
	pushedOuter := false
	for _, pg := range cached.pages {
		sealBox := pg.box
		if !pushedOuter {
			clipGeo, err := r.ensureScratch().clipGB.Reset(xpsgo.GeometryNonZero).
				Rect(xpsgo.Rect{X: clipBox.X * u, Y: clipBox.Y * u, Width: clipBox.W * u, Height: clipBox.H * u}).
				View()
			if err != nil {
				return err
			}
			outerOpts := xpsgo.DirectCanvasOptions{Clip: clipGeo}
			if alpha < 255 {
				op := float64(alpha) / 255.0
				outerOpts.Opacity = &op
			}
			if err := r.builder.PushCanvas(&outerOpts); err != nil {
				return err
			}
			pushedOuter = true
		}
		mat := xpsgo.Matrix{
			A: s.Box.W / sealBox.W,
			D: s.Box.H / sealBox.H,
			E: s.Box.X * u,
			F: s.Box.Y * u,
		}
		if err := r.builder.PushCanvas(&xpsgo.DirectCanvasOptions{RenderTransform: &mat}); err != nil {
			_ = r.builder.PopCanvas()
			return err
		}
		subPR := &xpsPageRenderer{
			ctx:         r.ctx,
			session:     r.session,
			renderer:    child,
			geometry:    r.geometry,
			builder:     r.builder,
			scratch:     r.scratch,
			widthMM:     sealBox.W,
			heightMM:    sealBox.H,
			glyphBounds: r.glyphBounds,
		}
		renderErr := subPR.renderPage(pg.content, false)
		popErr := r.builder.PopCanvas()
		if renderErr != nil {
			_ = r.builder.PopCanvas()
			return renderErr
		}
		if popErr != nil {
			_ = r.builder.PopCanvas()
			return popErr
		}
	}
	if pushedOuter {
		return r.builder.PopCanvas()
	}
	return nil
}

// drawPathObject 将OFD路径对象写入XPS页面，保留原生填充、描边、矢量渐变与底纹平铺
// 入参: object 路径对象, state 继承状态
// 返回: error 渲染或编码错误
func (r *xpsPageRenderer) drawPathObject(object PathObject, state RenderState) error {
	if object.Visible != nil && !*object.Visible {
		return nil
	}
	shouldFill := object.Fill != nil && *object.Fill
	shouldStroke := object.Stroke == nil || *object.Stroke
	if !shouldFill && !shouldStroke {
		return nil
	}
	objAlpha := fillAlphaByte(object.Alpha)
	if objAlpha == 0 {
		return nil
	}
	matrix, linear := renderObjectMatrix(object.Boundary, NewMatrix(object.CTM), state)
	rc, err := r.renderer.resolveObjectClip(object.Clips, object.Boundary, NewMatrix(object.CTM), state)
	if err != nil {
		return err
	}
	if rc.empty {
		return nil
	}
	useGroup := shouldFill && shouldStroke && objAlpha < 255
	styleObj := object
	if useGroup {
		styleObj.Alpha = nil
	}
	compiler := semanticCompiler{renderer: r.renderer, geometry: r.geometry}
	style := compiler.objectStyle(styleObj, state.Defaults, linear)
	shading, _ := renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
	var fillPaint Paint
	if shouldFill {
		fillPaint, err = r.renderer.ResolvePaint(style.fill)
		if err != nil {
			return err
		}
	}
	var strokePaint Paint
	if shouldStroke {
		strokePaint = Paint{Kind: PaintSolid, Color: color.RGBA{A: fillAlphaByte(styleObj.Alpha)}}
		if style.stroke != nil {
			strokePaint, err = r.renderer.ResolvePaint(style.stroke)
			if err != nil {
				return err
			}
		}
	}
	if useGroup && (!paintVisible(fillPaint) || !paintVisible(strokePaint)) {
		useGroup = false
		style = compiler.objectStyle(object, state.Defaults, linear)
		if shouldFill {
			fillPaint, err = r.renderer.ResolvePaint(style.fill)
			if err != nil {
				return err
			}
		}
		if shouldStroke {
			strokePaint = Paint{Kind: PaintSolid, Color: color.RGBA{A: objAlpha}}
			if style.stroke != nil {
				strokePaint, err = r.renderer.ResolvePaint(style.stroke)
				if err != nil {
					return err
				}
			}
		}
	}
	if useGroup {
		if r.BeginTransparencyGroup(objAlpha) {
			defer r.EndTransparencyGroup()
		}
	}
	if handled, directErr := r.tryEmitDirectSimplePathXPS(object, matrix, linear, &rc, fillPaint, strokePaint, shouldFill, shouldStroke, style.options); handled || directErr != nil {
		return directErr
	}
	local := object
	local.Boundary = "0 0 1 1"
	local.CTM = ""
	localPath, err := r.geometry.Path(local)
	if err != nil {
		return err
	}
	path, err := r.geometry.Transform(localPath, matrix)
	if err != nil {
		return err
	}
	var pathBox Box
	hasPathBox := false
	if rc.hasRect {
		pathBox, hasPathBox = pathControlBoundsFast(path)
	}
	if shouldFill && paintVisible(fillPaint) {
		var fillClip *GeometryPath
		if !rc.none() && !(rc.hasRect && hasPathBox && boxContainsBoxTol(rc.rect, pathBox, 1e-5)) {
			fillClip = rc.materialize()
		}
		if err := r.fillGeometry(path, fillPaint, object.Rule == "Even-Odd", fillClip, shading, shading); err != nil {
			return err
		}
	}
	if shouldStroke && paintVisible(strokePaint) && len(localPath) > 0 {
		if !matrixIsSimilarity(linear) {
			outline, err := r.geometry.Stroke(localPath, style.localOptions)
			if err != nil {
				return err
			}
			outline, err = r.geometry.Transform(outline, matrix)
			if err != nil {
				return err
			}
			var outlineClip *GeometryPath
			if !rc.none() {
				if outBox, ok := pathControlBoundsFast(outline); !(rc.hasRect && ok && boxContainsBoxTol(rc.rect, outBox, 1e-5)) {
					outlineClip = rc.materialize()
				}
			}
			return r.fillGeometry(outline, strokePaint, false, outlineClip, shading, shading)
		}
		var strokeClip *GeometryPath
		if !rc.none() {
			skipStrokeClip := false
			if rc.hasRect && hasPathBox {
				miter := max(style.options.MiterLimit, 2.0)
				pad := style.options.Width*miter*0.5 + 1e-4
				expanded := Box{X: pathBox.X - pad, Y: pathBox.Y - pad, W: pathBox.W + 2*pad, H: pathBox.H + 2*pad}
				skipStrokeClip = boxContainsBoxTol(rc.rect, expanded, 0)
			}
			if !skipStrokeClip {
				strokeClip = rc.materialize()
			}
		}
		return r.strokeGeometry(path, strokePaint, style.options, strokeClip, shading, shading)
	}
	return nil
}

// tryEmitDirectSimplePathXPS 对默认几何后端的无弧纯色路径走单遍walkGeometryPath直出scratch.pathGB快路，跳过中间路径分配与拷贝
// 入参: object 路径对象, matrix 页面变换矩阵, linear 线性矩阵, rc 已解析裁剪, fillPaint 填充画刷, strokePaint 描边画刷, shouldFill 是否填充, shouldStroke 是否描边, options 描边选项
// 返回: bool 是否已由直出快路处理, error 解析或构建错误
func (r *xpsPageRenderer) tryEmitDirectSimplePathXPS(object PathObject, matrix, linear Matrix, rc *resolvedClip, fillPaint, strokePaint Paint, shouldFill, shouldStroke bool, options StrokeOptions) (bool, error) {
	switch r.geometry.(type) {
	case DefaultBackend, *DefaultBackend:
	default:
		return false, nil
	}
	if object.AbbreviatedData == "" {
		return false, nil
	}
	doFill := shouldFill && paintVisible(fillPaint)
	doStroke := shouldStroke && paintVisible(strokePaint)
	if !doFill && !doStroke {
		if _, err := walkGeometryPath(object.AbbreviatedData, nil); err != nil {
			return true, err
		}
		return true, nil
	}
	if doFill && fillPaint.Kind != PaintSolid {
		return false, nil
	}
	if doStroke {
		if strokePaint.Kind != PaintSolid || !matrixIsSimilarity(linear) || options.Width <= 0 || validateStrokeOptions(options) != nil || slices.Contains(options.Dashes, 0) {
			return false, nil
		}
	}
	scratch := r.ensureScratch()
	u := codecxps.UnitPerMM
	buildDirect := func(filled bool, rule xpsgo.GeometryFillRule) (*xpsgo.Geometry, Box, bool, bool, bool, error) {
		gb := scratch.pathGB
		gb.Reset(rule)
		hasArc := false
		hasNonFinite := false
		minX, minY := math.Inf(1), math.Inf(1)
		maxX, maxY := math.Inf(-1), math.Inf(-1)
		var strokeTracker directStrokeBoundsTracker
		if !filled && rc != nil && !rc.none() {
			strokeTracker.init(options)
		}
		var startX, startY float64
		point, drawn, active, pointSubpath := false, false, false, false
		var movePt xpsgo.Point
		pendingMove := false
		hasFigure := false
		hasSeg := false
		updateBounds := func(x, y float64) {
			if x < minX {
				minX = x
			}
			if x > maxX {
				maxX = x
			}
			if y < minY {
				minY = y
			}
			if y > maxY {
				maxY = y
			}
		}
		commitMove := func() bool {
			if pendingMove {
				gb.MoveTo(movePt)
				if !filled {
					gb.SetFilled(false)
				}
				pendingMove = false
				hasFigure = true
				hasSeg = false
				return true
			}
			return hasFigure
		}
		_, err := walkGeometryPath(object.AbbreviatedData, func(s GeometrySegment) {
			if hasArc || hasNonFinite {
				return
			}
			switch s.Verb {
			case GeometryMove:
				if filled && hasSeg {
					gb.Close()
					hasSeg = false
				}
				if point && drawn {
					pointSubpath = true
				}
				px, py := matrix.Transform(s.End.X, s.End.Y)
				if !finite(px) || !finite(py) {
					hasNonFinite = true
					return
				}
				updateBounds(px, py)
				strokeTracker.moveTo(px, py)
				startX, startY = px, py
				point, drawn, active = true, false, true
				movePt = xpsgo.Point{X: px * u, Y: py * u}
				pendingMove = true
				hasSeg = false
			case GeometryLine:
				px, py := matrix.Transform(s.End.X, s.End.Y)
				if !finite(px) || !finite(py) {
					hasNonFinite = true
					return
				}
				updateBounds(px, py)
				strokeTracker.lineTo(px, py)
				point = point && px == startX && py == startY
				drawn, active = true, true
				if commitMove() {
					gb.LineTo(xpsgo.Point{X: px * u, Y: py * u})
					hasSeg = true
				}
			case GeometryQuad:
				cx, cy := matrix.Transform(s.Control1.X, s.Control1.Y)
				px, py := matrix.Transform(s.End.X, s.End.Y)
				if !finite(cx) || !finite(cy) || !finite(px) || !finite(py) {
					hasNonFinite = true
					return
				}
				updateBounds(cx, cy)
				updateBounds(px, py)
				strokeTracker.curveTo()
				point = point && px == startX && py == startY && cx == startX && cy == startY
				drawn, active = true, true
				if commitMove() {
					gb.QuadTo(xpsgo.Point{X: cx * u, Y: cy * u}, xpsgo.Point{X: px * u, Y: py * u})
					hasSeg = true
				}
			case GeometryCubic:
				c1x, c1y := matrix.Transform(s.Control1.X, s.Control1.Y)
				c2x, c2y := matrix.Transform(s.Control2.X, s.Control2.Y)
				px, py := matrix.Transform(s.End.X, s.End.Y)
				if !finite(c1x) || !finite(c1y) || !finite(c2x) || !finite(c2y) || !finite(px) || !finite(py) {
					hasNonFinite = true
					return
				}
				updateBounds(c1x, c1y)
				updateBounds(c2x, c2y)
				updateBounds(px, py)
				strokeTracker.curveTo()
				point = point && px == startX && py == startY && c1x == startX && c1y == startY && c2x == startX && c2y == startY
				drawn, active = true, true
				if commitMove() {
					gb.CubicTo(xpsgo.Point{X: c1x * u, Y: c1y * u}, xpsgo.Point{X: c2x * u, Y: c2y * u}, xpsgo.Point{X: px * u, Y: py * u})
					hasSeg = true
				}
			case GeometryClose:
				if point && active {
					pointSubpath = true
				}
				point, drawn, active = true, false, false
				strokeTracker.closePath()
				if hasSeg {
					gb.Close()
					hasSeg = false
					pendingMove = true
				}
			case GeometryArc:
				hasArc = true
			}
		})
		if err != nil {
			return nil, Box{}, false, false, false, err
		}
		if point && drawn {
			pointSubpath = true
		}
		if hasArc || hasNonFinite {
			return nil, Box{}, false, false, pointSubpath, nil
		}
		if filled && hasSeg {
			gb.Close()
		}
		if !hasFigure {
			return nil, Box{}, true, false, pointSubpath, nil
		}
		geo, gErr := gb.View()
		if gErr != nil {
			return nil, Box{}, true, false, pointSubpath, gErr
		}
		if geo == nil || len(geo.Figures) == 0 {
			return nil, Box{}, true, false, pointSubpath, nil
		}
		bounds := Box{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}
		if strokeTracker.active {
			if sb, okSB := strokeTracker.finish(minX, minY, maxX, maxY); okSB {
				bounds = sb
			} else {
				bounds = Box{W: -1, H: -1}
			}
		}
		return geo, bounds, true, true, pointSubpath, nil
	}
	resolveClip := func(target Box) (*xpsgo.Geometry, bool, error) {
		if rc == nil || rc.none() {
			return nil, false, nil
		}
		if rc.hasRect {
			if target.W >= 0 && target.H >= 0 && boxContainsBoxTol(rc.rect, target, 1e-5) {
				return nil, false, nil
			}
			cg, cgErr := scratch.clipGB.Reset(xpsgo.GeometryNonZero).Rect(xpsgo.Rect{X: rc.rect.X * u, Y: rc.rect.Y * u, Width: rc.rect.W * u, Height: rc.rect.H * u}).View()
			if cgErr != nil {
				return nil, false, cgErr
			}
			if cg == nil || len(cg.Figures) == 0 {
				return nil, true, nil
			}
			return cg, false, nil
		}
		return r.buildClipGeometry(rc.materialize(), target)
	}
	if doFill {
		rule := xpsgo.GeometryNonZero
		if object.Rule == "Even-Odd" {
			rule = xpsgo.GeometryEvenOdd
		}
		geo, pathBox, ok, hasFig, pointSubpath, err := buildDirect(true, rule)
		if err != nil {
			return true, err
		}
		if !ok || (doStroke && options.Cap == "Round" && pointSubpath) {
			return false, nil
		}
		if hasFig {
			clipGeo, empty, cErr := resolveClip(pathBox)
			if cErr != nil {
				return true, cErr
			}
			if !empty {
				r.flushPendingGlyphs()
				if err := r.builder.WritePathDirect(geo, &xpsgo.DirectPathOptions{
					Fill: xpsgo.SolidDirectBrush(unpremultiplyRGBA(fillPaint.Color)),
					Clip: clipGeo,
				}); err != nil {
					return true, err
				}
			}
		}
	}
	if doStroke {
		thickness := options.Width * u
		if thickness <= 0 {
			return true, nil
		}
		geo, pathBox, ok, hasFig, pointSubpath, err := buildDirect(false, xpsgo.GeometryNonZero)
		if err != nil {
			return true, err
		}
		if !ok || (options.Cap == "Round" && pointSubpath) {
			return false, nil
		}
		if !hasFig {
			return true, nil
		}
		clipGeo, empty, cErr := resolveClip(pathBox)
		if cErr != nil {
			return true, cErr
		}
		if empty {
			return true, nil
		}
		capStyle := xpsCapFromString(options.Cap)
		joinStyle, miter := xpsJoinFromOptions(options.Join, options.MiterLimit)
		opts := xpsgo.DirectPathOptions{
			Stroke:             xpsgo.SolidDirectBrush(unpremultiplyRGBA(strokePaint.Color)),
			StrokeThickness:    thickness,
			StrokeStartLineCap: capStyle,
			StrokeEndLineCap:   capStyle,
			StrokeDashCap:      capStyle,
			StrokeLineJoin:     joinStyle,
			Clip:               clipGeo,
		}
		if miter >= 1 {
			opts.StrokeMiterLimit = miter
		}
		if len(options.Dashes) > 0 {
			if offset, okDash := normalizeDashOffset(options.DashOffset, options.Dashes); okDash {
				scaled := scratch.scratchDashes[:0]
				for _, v := range options.Dashes {
					scaled = append(scaled, v/options.Width)
				}
				if len(scaled)%2 == 1 {
					scaled = append(scaled, scaled...)
				}
				scratch.scratchDashes = scaled
				opts.StrokeDashArray = scaled
				if offset != 0 {
					opts.StrokeDashOffset = offset / options.Width
				}
			}
		}
		r.flushPendingGlyphs()
		return true, r.builder.WritePathDirect(geo, &opts)
	}
	return true, nil
}

// buildClipGeometry 在裁剪未完整覆盖目标边界时生成XPS裁剪几何
// 入参: clip 页面裁剪路径, targetBounds 目标外接矩形(毫米)
// 返回: *xpsgo.Geometry 裁剪几何, bool 是否完全被裁空, error 转换错误
func (r *xpsPageRenderer) buildClipGeometry(clip *GeometryPath, targetBounds Box) (*xpsgo.Geometry, bool, error) {
	if clip == nil {
		return nil, false, nil
	}
	if len(*clip) == 0 {
		return nil, true, nil
	}
	if rect, ok := geometryRectangleBounds(*clip); ok {
		if targetBounds.W >= 0 && targetBounds.H >= 0 &&
			targetBounds.X >= rect.X-1e-5 && targetBounds.Y >= rect.Y-1e-5 &&
			targetBounds.X+targetBounds.W <= rect.X+rect.W+1e-5 && targetBounds.Y+targetBounds.H <= rect.Y+rect.H+1e-5 {
			return nil, false, nil
		}
	}
	gp, err := geometryToGfxPath(*clip)
	if err != nil {
		return nil, false, err
	}
	geo, err := fillXPSGeometryBuilder(r.ensureScratch().clipGB, gp, xpsgo.GeometryNonZero, true, true)
	if err != nil {
		return nil, false, err
	}
	if geo == nil || len(geo.Figures) == 0 {
		return nil, true, nil
	}
	return geo, false, nil
}

// fillGeometry 向XPS页面写入填充路径，按画刷类型处理纯色、原生渐变、网格光栅或底纹平铺
// 入参: path 页面路径, paint 画刷, evenOdd 是否奇偶规则, clip 可选裁剪, patMatrix 底纹矩阵, shdMatrix 渐变矩阵
// 返回: error 渲染或编码错误
func (r *xpsPageRenderer) fillGeometry(path GeometryPath, paint Paint, evenOdd bool, clip *GeometryPath, patMatrix, shdMatrix Matrix) error {
	if len(path) == 0 || !paintVisible(paint) {
		return nil
	}
	if clip != nil && len(*clip) == 0 {
		return nil
	}
	path = geometryClose(path)
	if paint.Kind == PaintPattern {
		return r.fillPattern(path, evenOdd, clip, paint.Pattern, patMatrix)
	}
	if paint.Kind == PaintLinear || paint.Kind == PaintRadial {
		return r.fillGradient(path, paint, evenOdd, clip, shdMatrix)
	}
	if paint.Kind == PaintMesh {
		return r.fillRasterizedShading(path, paint, evenOdd, clip, shdMatrix)
	}
	return r.emitSolidFill(path, paint.Color, evenOdd, clip)
}

// emitSolidFill 输出纯色填充的XPS Path元素
// 入参: path 页面闭合路径, col 预乘RGBA颜色, evenOdd 是否奇偶规则, clip 可选裁剪
// 返回: error 转换或构建错误
func (r *xpsPageRenderer) emitSolidFill(path GeometryPath, col color.RGBA, evenOdd bool, clip *GeometryPath) error {
	if col.A == 0 {
		return nil
	}
	gp, err := geometryToGfxPath(path)
	if err != nil || gp.Empty() {
		return err
	}
	rule := xpsgo.GeometryNonZero
	if evenOdd {
		rule = xpsgo.GeometryEvenOdd
	}
	geo, err := fillXPSGeometryBuilder(r.ensureScratch().pathGB, gp, rule, true, true)
	if err != nil || geo == nil || len(geo.Figures) == 0 {
		return err
	}
	var clipGeo *xpsgo.Geometry
	if clip != nil {
		b := gp.Bounds()
		var empty bool
		clipGeo, empty, err = r.buildClipGeometry(clip, Box{X: b.Min.X, Y: b.Min.Y, W: b.Width(), H: b.Height()})
		if err != nil || empty {
			return err
		}
	}
	r.flushPendingGlyphs()
	return r.builder.WritePathDirect(geo, &xpsgo.DirectPathOptions{
		Fill: xpsgo.SolidDirectBrush(unpremultiplyRGBA(col)),
		Clip: clipGeo,
	})
}

// strokeGeometry 向XPS页面写入描边路径，常规纯色描边直出原生XPS描边，其余展开为填充轮廓
// 入参: path 页面路径, paint 描边画刷, options 描边选项, clip 可选裁剪, patMatrix 底纹矩阵, shdMatrix 渐变矩阵
// 返回: error 渲染或编码错误
func (r *xpsPageRenderer) strokeGeometry(path GeometryPath, paint Paint, options StrokeOptions, clip *GeometryPath, patMatrix, shdMatrix Matrix) error {
	if len(path) == 0 || !paintVisible(paint) {
		return nil
	}
	if clip != nil && len(*clip) == 0 {
		return nil
	}
	if err := validateStrokeOptions(options); err != nil {
		return err
	}
	if paint.Kind == PaintSolid && options.Width > 0 && !slices.Contains(options.Dashes, 0) && (options.Cap != "Round" || !hasPointSubpath(path)) {
		gp, err := geometryToGfxPath(path)
		if err != nil || gp.Empty() {
			return err
		}
		thickness := options.Width * codecxps.UnitPerMM
		if thickness <= 0 {
			return nil
		}
		scratch := r.ensureScratch()
		geo, err := fillXPSGeometryBuilder(scratch.pathGB, gp, xpsgo.GeometryNonZero, false, true)
		if err != nil || geo == nil || len(geo.Figures) == 0 {
			return err
		}
		var clipGeo *xpsgo.Geometry
		if clip != nil {
			sb, ok := strokePathConservativeBounds(path, options)
			if !ok {
				sb = Box{W: -1, H: -1}
			}
			var empty bool
			clipGeo, empty, err = r.buildClipGeometry(clip, sb)
			if err != nil || empty {
				return err
			}
		}
		capStyle := xpsCapFromString(options.Cap)
		joinStyle, miter := xpsJoinFromOptions(options.Join, options.MiterLimit)
		opts := xpsgo.DirectPathOptions{
			Stroke:             xpsgo.SolidDirectBrush(unpremultiplyRGBA(paint.Color)),
			StrokeThickness:    thickness,
			StrokeStartLineCap: capStyle,
			StrokeEndLineCap:   capStyle,
			StrokeDashCap:      capStyle,
			StrokeLineJoin:     joinStyle,
			Clip:               clipGeo,
		}
		if miter >= 1 {
			opts.StrokeMiterLimit = miter
		}
		if len(options.Dashes) > 0 {
			if offset, okDash := normalizeDashOffset(options.DashOffset, options.Dashes); okDash {
				scaled := scratch.scratchDashes[:0]
				for _, v := range options.Dashes {
					scaled = append(scaled, v/options.Width)
				}
				if len(scaled)%2 == 1 {
					scaled = append(scaled, scaled...)
				}
				scratch.scratchDashes = scaled
				opts.StrokeDashArray = scaled
				if offset != 0 {
					opts.StrokeDashOffset = offset / options.Width
				}
			}
		}
		r.flushPendingGlyphs()
		return r.builder.WritePathDirect(geo, &opts)
	}
	outline, err := r.geometry.Stroke(path, options)
	if err != nil {
		return err
	}
	return r.fillGeometry(outline, paint, false, clip, patMatrix, shdMatrix)
}

// fillGradient 将轴向或径向渐变写入原生XPS渐变画刷，复杂周期、截断或偏心双圆时回退紧致光栅采样
// 入参: path 页面路径, paint 渐变画刷, evenOdd 是否奇偶填充, clip 可选裁剪, shdMatrix 渐变矩阵
// 返回: error 渲染或编码错误
func (r *xpsPageRenderer) fillGradient(path GeometryPath, paint Paint, evenOdd bool, clip *GeometryPath, shdMatrix Matrix) error {
	s := paint.Gradient
	if s == nil || len(s.Stops) == 0 {
		return nil
	}
	extend, _ := strconv.Atoi(s.Extend)
	if s.Extend == "" {
		extend = 3
	}
	spread := xpsgo.SpreadPad
	switch s.MapType {
	case "", "Direct":
		spread = xpsgo.SpreadPad
	case "Repeat":
		spread = xpsgo.SpreadRepeat
	case "Reflect":
		spread = xpsgo.SpreadReflect
	default:
		return r.fillRasterizedShading(path, paint, evenOdd, clip, shdMatrix)
	}
	canNative := s.Sample == nil && extend == 3
	effStart, effEnd := s.Start, s.End
	effMat := shdMatrix
	if canNative && paint.Kind == PaintLinear && s.MapUnit > 0 && (spread == xpsgo.SpreadRepeat || spread == xpsgo.SpreadReflect) {
		dx, dy := effEnd.X-effStart.X, effEnd.Y-effStart.Y
		dist := math.Hypot(dx, dy)
		if dist <= 1e-9 {
			canNative = false
		} else if math.Abs(s.MapUnit-dist) > 1e-6 {
			ratio := s.MapUnit / dist
			effEnd = Point{X: effStart.X + dx*ratio, Y: effStart.Y + dy*ratio}
		}
	}
	if canNative && paint.Kind == PaintRadial {
		if s.Eccentricity > 0 && s.Eccentricity < 1 {
			angle := s.Angle * math.Pi / 180
			view := TranslationMatrix(s.Start.X, s.Start.Y).
				Multiply(Matrix{a: math.Cos(angle), b: math.Sin(angle), c: -math.Sin(angle), d: math.Cos(angle)}).
				Multiply(Matrix{a: 1, d: math.Sqrt(1 - s.Eccentricity*s.Eccentricity)}).
				Multiply(TranslationMatrix(-s.Start.X, -s.Start.Y))
			invView, ok := view.Invert()
			if !ok {
				canNative = false
			} else {
				effEnd.X, effEnd.Y = invView.Transform(effEnd.X, effEnd.Y)
				effMat = effMat.Multiply(view)
			}
		}
		centerDist := math.Hypot(s.End.X-s.Start.X, s.End.Y-s.Start.Y)
		if min(s.StartRadius, s.EndRadius) > 1e-6 && math.Hypot(effEnd.X-effStart.X, effEnd.Y-effStart.Y) > 1e-6 {
			canNative = false
		}
		mapBase := max(s.StartRadius, s.EndRadius)
		if centerDist > 1e-9 {
			mapBase = centerDist
		}
		if spread != xpsgo.SpreadPad && (min(s.StartRadius, s.EndRadius) > 1e-6 || (s.MapUnit > 0 && math.Abs(s.MapUnit-mapBase) > 1e-6)) {
			canNative = false
		}
	}
	if !canNative {
		return r.fillRasterizedShading(path, paint, evenOdd, clip, shdMatrix)
	}
	scratch := r.ensureScratch()
	needComps := len(s.Stops) * 3
	if cap(scratch.scratchStopComps) < needComps {
		scratch.scratchStopComps = make([]float64, needComps)
	} else {
		scratch.scratchStopComps = scratch.scratchStopComps[:needComps]
	}
	stops := scratch.scratchStops[:0]
	for i, st := range s.Stops {
		c := unpremultiplyRGBA(st.Color)
		comp := scratch.scratchStopComps[i*3 : i*3+3]
		var alpha float64
		if c.A == 0 {
			comp[0], comp[1], comp[2] = 0, 0, 0
		} else {
			alpha = float64(c.A) / 255
			comp[0] = float64(c.R) / 255
			comp[1] = float64(c.G) / 255
			comp[2] = float64(c.B) / 255
		}
		stops = append(stops, xpsgo.GradientStop{
			Offset: clampUnit(st.Offset),
			Color:  xpsgo.Color{Space: xpsgo.ColorSRGB, Alpha: alpha, Components: comp},
		})
	}
	scratch.scratchStops = stops
	var xpsMat xpsgo.Matrix
	directBrush, ok := buildNativeXPSDirectGradientBrush(paint.Kind, effStart, effEnd, s.StartRadius, s.EndRadius, stops, spread, effMat, &xpsMat)
	if !ok {
		return r.fillRasterizedShading(path, paint, evenOdd, clip, shdMatrix)
	}
	gp, err := geometryToGfxPath(path)
	if err != nil || gp.Empty() {
		return err
	}
	rule := xpsgo.GeometryNonZero
	if evenOdd {
		rule = xpsgo.GeometryEvenOdd
	}
	geo, err := fillXPSGeometryBuilder(scratch.pathGB, gp, rule, true, true)
	if err != nil || geo == nil || len(geo.Figures) == 0 {
		return err
	}
	var clipGeo *xpsgo.Geometry
	if clip != nil {
		b := gp.Bounds()
		var empty bool
		clipGeo, empty, err = r.buildClipGeometry(clip, Box{X: b.Min.X, Y: b.Min.Y, W: b.Width(), H: b.Height()})
		if err != nil || empty {
			return err
		}
	}
	r.flushPendingGlyphs()
	return r.builder.WritePathDirect(geo, &xpsgo.DirectPathOptions{
		Fill: directBrush,
		Clip: clipGeo,
	})
}

// fillRasterizedShading 使用光栅后端局部采样复杂渐变或网格为XPS图像画刷
// 入参: path 填充路径, paint 渐变或网格画刷, evenOdd 是否奇偶填充, clip 可选裁剪, shdMatrix 渐变矩阵
// 返回: error 渲染或编码错误
func (r *xpsPageRenderer) fillRasterizedShading(path GeometryPath, paint Paint, evenOdd bool, clip *GeometryPath, shdMatrix Matrix) error {
	backend := r.renderer.internalRasterBackend()
	if backend == nil {
		return fmt.Errorf("xps shading raster: %w", ErrBackendUnavailable)
	}
	workPath := path
	if clip != nil {
		var err error
		if evenOdd {
			workPath, err = r.geometry.Normalize(workPath, true)
			if err != nil {
				return err
			}
			evenOdd = false
		}
		workPath, err = clipGeometry(r.geometry, workPath, clip)
		if err != nil || len(workPath) == 0 {
			return err
		}
	}
	box, err := r.geometry.Bounds(workPath)
	if err != nil || !rasterPositive(box.W) || !rasterPositive(box.H) {
		return err
	}
	dpi := max(r.renderer.dpi, 150.0)
	maxSide := 2048.0
	if wPx, hPx := box.W*dpi/25.4, box.H*dpi/25.4; wPx > maxSide || hPx > maxSide {
		dpi *= maxSide / max(wPx, hPx)
	}
	shift := TranslationMatrix(-box.X, -box.Y)
	localPath, err := r.geometry.Transform(workPath, shift)
	if err != nil {
		return err
	}
	compiler := &semanticCompiler{renderer: r.renderer, geometry: r.geometry, page: &RasterPage{Width: box.W, Height: box.H, DPI: dpi}}
	if err := compiler.command(localPath, paint, evenOdd, nil, shift.Multiply(shdMatrix), nil); err != nil {
		return err
	}
	img, err := backend.Render(r.ctx, compiler.page)
	if err != nil {
		return err
	}
	bounds := img.Bounds()
	if bounds.Empty() {
		return nil
	}
	placed := TranslationMatrix(box.X, box.Y).Multiply(Matrix{a: box.W / float64(bounds.Dx()), d: box.H / float64(bounds.Dy())})
	return r.emitImage(img, placed, nil)
}

// fillPattern 在裁剪路径内展开OFD底纹单元并输出至XPS页面
// 入参: path 填充区域, evenOdd 是否奇偶规则, clip 可选裁剪, pattern 底纹定义, object 对象原点矩阵
// 返回: error 渲染或编码错误
func (r *xpsPageRenderer) fillPattern(path GeometryPath, evenOdd bool, clip *GeometryPath, pattern *PatternPaint, object Matrix) error {
	if pattern == nil || pattern.Width <= 0 || pattern.Height <= 0 || pattern.CellContent.empty() {
		return nil
	}
	if r.patternReferences[pattern.Pattern] {
		return nil
	}
	xstep, ystep := pattern.XStep, pattern.YStep
	if xstep <= 0 {
		xstep = pattern.Width
	}
	if ystep <= 0 {
		ystep = pattern.Height
	}
	if xstep <= 0 || ystep <= 0 {
		return fmt.Errorf("invalid pattern cell size")
	}
	area := path
	var err error
	if evenOdd {
		area, err = r.geometry.Normalize(area, true)
		if err != nil {
			return err
		}
	}
	if clip != nil {
		area, err = clipGeometry(r.geometry, area, clip)
		if err != nil || len(area) == 0 {
			return err
		}
	}
	matrix := NewMatrix(pattern.CTM)
	if pattern.RelativeTo != "Page" {
		matrix = object.Multiply(matrix)
	} else if r.patternPage != nil {
		matrix = r.patternPage.Multiply(matrix)
	}
	inverse, ok := matrix.Invert()
	if !ok {
		return fmt.Errorf("invalid pattern transform")
	}
	box, err := r.geometry.Bounds(area)
	if err != nil {
		return err
	}
	box = inverse.TransformBox(box)
	startXF := math.Floor((box.X-pattern.Width)/xstep) - 1
	endXF := math.Ceil((box.X+box.W)/xstep) + 1
	startYF := math.Floor((box.Y-pattern.Height)/ystep) - 1
	endYF := math.Ceil((box.Y+box.H)/ystep) + 1
	if !patternTileBoundsValid(startXF, endXF, startYF, endYF) {
		return fmt.Errorf("invalid pattern bounds")
	}
	countX, countY := endXF-startXF+1, endYF-startYF+1
	if countX <= 0 || countY <= 0 {
		return nil
	}
	if !finite(countX * countY) {
		return fmt.Errorf("invalid pattern bounds")
	}
	patternAlpha := fillAlphaByte(pattern.Alpha)
	if patternAlpha == 0 {
		return nil
	}
	if !r.pattern && xstep >= pattern.Width-1e-6 && ystep >= pattern.Height-1e-6 {
		if tileMode, nativeOK := xpsNativePatternTileMode(pattern.ReflectMethod, pattern.Width, pattern.Height, xstep, ystep); nativeOK {
			if emitted, vErr := r.tryEmitNativePatternVisualBrush(area, matrix, pattern, xstep, ystep, patternAlpha, tileMode); emitted || vErr != nil {
				return vErr
			}
		}
	}
	if patternAlpha < 255 {
		if r.BeginTransparencyGroup(patternAlpha) {
			defer r.EndTransparencyGroup()
		}
	}
	if r.patternReferences == nil {
		r.patternReferences = make(map[*Pattern]bool)
	}
	r.flushPendingGlyphs()
	r.patternReferences[pattern.Pattern] = true
	prevPattern := r.pattern
	r.pattern = true
	defer func() {
		r.pattern = prevPattern
		delete(r.patternReferences, pattern.Pattern)
	}()
	cellClip := geometryRectangle(Box{W: pattern.Width, H: pattern.Height})
	for x, endX := int(startXF), int(endXF); x <= endX; x++ {
		for y, endY := int(startYF), int(endYF); y <= endY; y++ {
			if err := r.ctx.Err(); err != nil {
				return err
			}
			tile := matrix.Multiply(TranslationMatrix(float64(x)*xstep, float64(y)*ystep))
			if x%2 != 0 && (pattern.ReflectMethod == "Column" || pattern.ReflectMethod == "RowAndColumn") {
				tile = tile.Multiply(Matrix{a: -1, d: 1, e: pattern.Width})
			}
			if y%2 != 0 && (pattern.ReflectMethod == "Row" || pattern.ReflectMethod == "RowAndColumn") {
				tile = tile.Multiply(Matrix{a: 1, d: -1, f: pattern.Height})
			}
			tileClip, err := r.geometry.Transform(cellClip, tile)
			if err != nil {
				return err
			}
			combinedClip, err := clipGeometry(r.geometry, tileClip, &area)
			if err != nil || len(combinedClip) == 0 {
				if err != nil {
					return err
				}
				continue
			}
			for obj := range pattern.CellContent.objects() {
				copyObj := obj
				if err := r.renderer.WalkObjectContext(r.ctx, &copyObj, RenderState{Parent: &tile, BoundaryInCTM: true, Clip: &combinedClip}, r); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// tryEmitNativePatternVisualBrush 将无重叠OFD底纹单元格录制为XPS原生VisualBrush并按TileMode直出平铺填充
// 入参: area 已裁剪填充区域, matrix 底纹空间到页面毫米矩阵, pattern 底纹定义, xstep 横向步进, ystep 纵向步进, patternAlpha 不透明度, tileMode 平铺模式
// 返回: bool 是否已由原生VisualBrush输出, error 录制或写入错误
func (r *xpsPageRenderer) tryEmitNativePatternVisualBrush(area GeometryPath, matrix Matrix, pattern *PatternPaint, xstep, ystep float64, patternAlpha uint8, tileMode xpsgo.TileMode) (bool, error) {
	u := codecxps.UnitPerMM
	cellClipGeo, err := r.ensureScratch().clipGB.Reset(xpsgo.GeometryNonZero).
		Rect(xpsgo.Rect{Width: pattern.Width * u, Height: pattern.Height * u}).
		View()
	if err != nil {
		return false, nil
	}
	sink := newXPSCanvasSink(r.ctx, cellClipGeo, 512)
	subScratch := newXPSPageScratch()
	if r.patternReferences == nil {
		r.patternReferences = make(map[*Pattern]bool)
	}
	r.patternReferences[pattern.Pattern] = true
	defer delete(r.patternReferences, pattern.Pattern)
	sub := &xpsPageRenderer{
		ctx:               r.ctx,
		session:           r.session,
		renderer:          r.renderer,
		geometry:          r.geometry,
		builder:           sink,
		scratch:           subScratch,
		widthMM:           pattern.Width,
		heightMM:          pattern.Height,
		pattern:           true,
		patternPage:       r.patternPage,
		patternReferences: r.patternReferences,
		glyphBounds:       subScratch.glyphBounds,
	}
	idMat := IdentityMatrix()
	for obj := range pattern.CellContent.objects() {
		copyObj := obj
		if err := r.renderer.WalkObjectContext(r.ctx, &copyObj, RenderState{Parent: &idMat, BoundaryInCTM: true}, sub); err != nil {
			return false, nil
		}
		if sink.limitHit || sink.hasVisual {
			return false, nil
		}
	}
	sub.flushPendingGlyphs()
	if r.session.sessionErr() != nil {
		return true, r.session.sessionErr()
	}
	if sink.limitHit || sink.hasVisual {
		return false, nil
	}
	if len(sink.root.Elements) == 0 {
		return true, nil
	}
	gp, err := geometryToGfxPath(area)
	if err != nil {
		return false, err
	}
	geo, err := fillXPSGeometryBuilder(r.ensureScratch().pathGB, gp, xpsgo.GeometryNonZero, true, true)
	if err != nil || geo == nil || len(geo.Figures) == 0 {
		return false, err
	}
	r.flushPendingGlyphs()
	vbMat := xpsgo.Matrix{A: matrix.a, B: matrix.b, C: matrix.c, D: matrix.d, E: matrix.e * u, F: matrix.f * u}
	vb := &xpsgo.Brush{
		Kind:      xpsgo.BrushVisual,
		Opacity:   float64(patternAlpha) / 255.0,
		Transform: &vbMat,
		Viewbox:   xpsgo.Rect{Width: xstep * u, Height: ystep * u},
		Viewport:  xpsgo.Rect{Width: xstep * u, Height: ystep * u},
		TileMode:  tileMode,
		Visual:    sink.root,
	}
	return true, r.builder.WritePathDirect(geo, &xpsgo.DirectPathOptions{
		Fill: xpsgo.ModelDirectBrush(vb),
	})
}

// drawImageObject 将OFD图像对象与可选边框写入XPS页面，保留PNG/JPEG零重编码直通
// 入参: object 图像对象, state 继承状态
// 返回: error 渲染或编码错误
func (r *xpsPageRenderer) drawImageObject(object ImageObject, state RenderState) error {
	if object.Visible != nil && !*object.Visible || object.Alpha != nil && *object.Alpha == 0 {
		return nil
	}
	box, _ := ParseBox(object.Boundary)
	local := NewMatrix(object.CTM)
	if object.CTM == "" {
		local = Matrix{a: box.W, d: box.H}
	}
	matrix, _ := renderObjectMatrix(object.Boundary, local, state)
	rc, err := r.renderer.resolveObjectClip(object.Clips, object.Boundary, local, state)
	if err != nil {
		return err
	}
	var border PathObject
	hasBorder := object.Border != nil
	if hasBorder {
		border = imageBorderObject(object, box)
		if border.LineWidth == 0 {
			hasBorder = false
		}
	}
	useGroup := hasBorder && object.Alpha != nil && clampColor(*object.Alpha) < 255
	imgAlpha := object.Alpha
	if useGroup {
		if r.BeginTransparencyGroup(uint8(clampColor(*object.Alpha))) {
			defer r.EndTransparencyGroup()
			imgAlpha = nil
			border.Alpha = nil
		}
	}
	if !rc.empty {
		var clip *GeometryPath
		if !rc.none() {
			imgBox := matrix.TransformBox(Box{W: 1, H: 1})
			if !(rc.hasRect && boxContainsBoxTol(rc.rect, imgBox, 1e-5)) {
				clip = rc.materialize()
			}
		}
		img, _, _, err := r.renderer.imageObjectWithEffects(object, imgAlpha)
		if err != nil {
			return err
		}
		bounds := img.Bounds()
		if !bounds.Empty() {
			placed := matrix.Multiply(Matrix{a: 1 / float64(bounds.Dx()), d: 1 / float64(bounds.Dy())})
			if err := r.emitImage(img, placed, clip); err != nil {
				return err
			}
		}
	}
	if hasBorder {
		borderClip, err := r.renderer.imageBorderClip(object.Clips, object.Boundary, local, state)
		if err != nil {
			return err
		}
		origin, _ := renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
		border.Boundary = ""
		return r.drawPathObject(border, RenderState{Parent: &origin, BoundaryInCTM: true, Clip: borderClip})
	}
	return nil
}

// drawTextObject 将OFD文字对象优先编码为原生可搜索XPS Glyphs元素，复杂字形或样式回退矢量路径
// 入参: object 文字对象, state 继承状态
// 返回: error 渲染或编码错误
func (r *xpsPageRenderer) drawTextObject(object TextObject, state RenderState) error {
	if object.Visible != nil && !*object.Visible {
		return nil
	}
	shouldFill := object.Fill == nil || *object.Fill
	shouldStroke := object.Stroke != nil && *object.Stroke
	if !shouldFill && !shouldStroke {
		return nil
	}
	objAlpha := fillAlphaByte(object.Alpha)
	if objAlpha == 0 {
		return nil
	}
	sizeMM := object.Size
	if !finite(sizeMM) || sizeMM <= 0 {
		sizeMM = 3.5
	}
	effectiveObj := object
	effectiveObj.Size = sizeMM
	hScale := object.HScale
	if !finite(hScale) || hScale <= 0 {
		hScale = 1
	}
	effectiveObj.HScale = hScale
	localCTM := NewMatrix(object.CTM)
	matrix, linear := renderObjectMatrix(object.Boundary, localCTM, state)
	rc, err := r.renderer.resolveObjectClip(object.Clips, object.Boundary, localCTM, state)
	if err != nil {
		return err
	}
	if rc.empty {
		return nil
	}
	useGroup := shouldFill && shouldStroke && objAlpha < 255
	styleObj := object.pathStyle()
	if useGroup {
		styleObj.Alpha = nil
	}
	compiler := semanticCompiler{renderer: r.renderer, geometry: r.geometry}
	style := compiler.objectStyle(styleObj, state.Defaults, linear)
	shading, _ := renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
	fillPaint := Paint{Kind: PaintSolid, Color: color.RGBA{A: fillAlphaByte(styleObj.Alpha)}}
	if style.fill != nil {
		fillPaint, err = r.renderer.ResolvePaint(style.fill)
		if err != nil {
			return err
		}
	}
	var strokePaint Paint
	if shouldStroke {
		strokePaint, err = r.renderer.ResolvePaint(style.stroke)
		if err != nil {
			return err
		}
	}
	if useGroup && (!paintVisible(fillPaint) || !paintVisible(strokePaint)) {
		useGroup = false
		style = compiler.objectStyle(object.pathStyle(), state.Defaults, linear)
		fillPaint = Paint{Kind: PaintSolid, Color: color.RGBA{A: objAlpha}}
		if style.fill != nil {
			fillPaint, err = r.renderer.ResolvePaint(style.fill)
			if err != nil {
				return err
			}
		}
		if shouldStroke {
			strokePaint, err = r.renderer.ResolvePaint(style.stroke)
			if err != nil {
				return err
			}
		}
	}
	prepared, err := r.renderer.prepareFontNative(object.Font)
	if err != nil {
		return err
	}
	var metrics FontMetrics
	var fauxBold, fauxItalic float64
	if prepared.available() {
		metrics, err = r.renderer.preparedMetricsLazy(prepared)
		if err != nil {
			return err
		}
		def := r.renderer.fontDefinition(object.Font)
		bold := object.Weight >= 600 && !textObjectSameColorStroke(r.renderer, object)
		italic := object.Italic
		if def != nil {
			if bold && basefont.NoSyntheticBold(def.FontName, def.FamilyName) {
				bold = false
			}
			if def.Bold {
				bold = true
			}
			if def.Italic {
				italic = true
			}
		}
		if bold && !preparedFontBold(prepared, metrics) {
			fauxBold = 0.02
		}
		if italic && !preparedFontItalic(prepared, metrics) {
			fauxItalic = 0.3
		}
		ascent, _, _ := metrics.VerticalMetrics()
		unit := sizeMM / float64(metrics.UnitsPerEm())
		effectiveObj.TextCode = textCodeOrigins(object.TextCode, float64(ascent)*unit)
	}
	if !r.pattern && r.renderer.OnPageText != nil {
		if positioned, posErr := r.renderer.positionText(effectiveObj, state, textPosFull); posErr == nil && positioned.Run.Text != "" {
			r.text.Runs = append(r.text.Runs, positioned.Run)
		}
	}
	if useGroup {
		if r.BeginTransparencyGroup(objAlpha) {
			defer r.EndTransparencyGroup()
		}
	}
	if shouldFill && !shouldStroke && fillPaint.Kind == PaintSolid && fillPaint.Color.A > 0 && object.CharDirection == 0 && prepared.available() && metrics != nil {
		var trCursor textGlyphTransformCursor
		if len(effectiveObj.CGTransform) > 0 {
			scratch := r.ensureScratch()
			var entries []textGlyphTransformEntry
			var pool []textGlyph
			trCursor, entries, pool = r.renderer.textObjectGlyphTransformCursorInto(object.Font, effectiveObj, scratch.trEntryBuf[:0], scratch.trGlyphBuf[:0])
			scratch.trEntryBuf, scratch.trGlyphBuf = entries, pool
		}
		if r.emitNativeXPSText(effectiveObj, object.Font, prepared, metrics, trCursor, sizeMM, hScale, matrix, linear, fauxBold, fauxItalic, fillPaint.Color, &rc) {
			return r.session.sessionErr()
		}
		if err := r.session.sessionErr(); err != nil {
			return err
		}
	}
	positioned, err := r.renderer.positionText(effectiveObj, state, textPosGlyphsOnly)
	if err != nil {
		return err
	}
	nonUniform := shouldStroke && !matrixIsSimilarity(linear)
	var invLinear Matrix
	if nonUniform {
		var ok bool
		invLinear, ok = linear.Invert()
		if !ok {
			nonUniform = false
		}
	}
	for _, g := range positioned.Glyphs {
		if len(g.Path) == 0 {
			continue
		}
		if shouldFill && paintVisible(fillPaint) {
			if err := r.fillGeometry(g.Path, fillPaint, false, positioned.Clip, shading, shading); err != nil {
				return err
			}
		}
		if shouldStroke && paintVisible(strokePaint) {
			if nonUniform {
				localGlyph, err := r.geometry.Transform(g.Path, invLinear)
				if err != nil {
					return err
				}
				outline, err := r.geometry.Stroke(localGlyph, style.localOptions)
				if err != nil {
					return err
				}
				outline, err = r.geometry.Transform(outline, linear)
				if err != nil {
					return err
				}
				if err := r.fillGeometry(outline, strokePaint, false, positioned.Clip, shading, shading); err != nil {
					return err
				}
				continue
			}
			if err := r.strokeGeometry(g.Path, strokePaint, style.options, positioned.Clip, shading, shading); err != nil {
				return err
			}
		}
	}
	return nil
}

// emitNativeXPSText 将OFD横排纯色文本直接编码为原生可搜索可复制的XPS Glyphs元素，不支持时返回false回退矢量路径
// 入参: obj 文字对象, fontID 字体标识, prepared 已准备字体, metrics 字体度量, trCursor 有序字形映射游标, sizeMM 毫米字号, hScale 水平缩放, matrix 页面矩阵, linear 线性矩阵, fauxBold 伪粗体, fauxItalic 伪斜体, fillRGBA 填充色, rc 已解析页面裁剪
// 返回: bool 是否已以原生Glyphs完成输出
func (pr *xpsPageRenderer) emitNativeXPSText(
	obj TextObject,
	fontID string,
	prepared *PreparedFont,
	metrics FontMetrics,
	trCursor textGlyphTransformCursor,
	sizeMM, hScale float64,
	matrix, linear Matrix,
	fauxBold, fauxItalic float64,
	fillRGBA color.RGBA,
	rc *resolvedClip,
) bool {
	if pr.session.sessionErr() != nil {
		return true
	}
	emSizeXPS := sizeMM * codecxps.UnitPerMM
	if !finite(emSizeXPS) || emSizeXPS <= 1e-4 {
		return false
	}
	exportedFont, ok := pr.session.registerPreparedFont(pr.ctx, pr.renderer, prepared, metrics)
	if pr.session.sessionErr() != nil {
		return true
	}
	if !ok || exportedFont == nil || exportedFont.unitsPerEm == 0 {
		return false
	}
	numGlyphs := 0
	if sfnt, ok := metrics.(*sfntFontMetrics); ok && sfnt != nil && sfnt.SFNT != nil {
		numGlyphs = int(sfnt.SFNT.NumGlyphs())
	}
	gm := Matrix{a: linear.a, b: linear.b, c: linear.c, d: linear.d}
	if hScale != 1 {
		gm = gm.Multiply(Matrix{a: hScale, d: 1})
	}
	if fauxItalic != 0 {
		gm = gm.Multiply(Matrix{a: 1, c: -fauxItalic, d: 1})
	}
	xpsLin := xpsgo.Matrix{A: gm.a, B: gm.b, C: gm.c, D: gm.d}
	hasLin := !codecxps.IsIdentity(xpsLin)
	invLin := codecxps.Identity()
	if hasLin {
		var invOK bool
		invLin, invOK = codecxps.Invert(xpsLin)
		if !invOK {
			return false
		}
	}
	scratch := pr.ensureScratch()
	allGlyphs := scratch.scratchAllGlyphs[:0]
	allClusters := scratch.scratchRun[:0]
	runSpans := scratch.scratchRunSpans[:0]
	runStart := 0
	var lastGlyph xpsPositionedGlyph
	hasLast := false
	sameRun := func(prev, cur xpsPositionedGlyph) bool {
		dx, dy := cur.xpsX-prev.xpsX, cur.xpsY-prev.xpsY
		if hasLin {
			dx, dy = invLin.A*dx+invLin.C*dy, invLin.B*dx+invLin.D*dy
		}
		return math.Abs(dy) <= 1e-2 && dx >= 0
	}
	commitRun := func() {
		if len(allClusters) <= runStart {
			return
		}
		runSpans = append(runSpans, [2]int{runStart, len(allClusters)})
		runStart = len(allClusters)
		hasLast = false
	}
	resolveGlyph := func(glyph textGlyph, pos Point) (int, bool) {
		gid, resolved := xpsResolveGlyphID(metrics, numGlyphs, glyph)
		if !resolved {
			return -1, false
		}
		px, py := matrix.Transform(pos.X, pos.Y)
		pg := xpsPositionedGlyph{
			gid:  gid,
			xpsX: px * codecxps.UnitPerMM,
			xpsY: py * codecxps.UnitPerMM,
			mmX:  px,
			mmY:  py,
		}
		idx := len(allGlyphs)
		allGlyphs = append(allGlyphs, pg)
		return idx, true
	}
	lookupCmapRune := func(gid uint16) string {
		if gid == 0 {
			return ""
		}
		if sfnt, ok := asSFNTFontMetrics(metrics); ok && sfnt.SFNT != nil {
			if ch, found := sfnt.SFNT.LookupGlyphUnicode(gid); found && !isPackedGlyphRune(ch) {
				return string(ch)
			}
			return ""
		}
		fontData, err := prepared.materializeData()
		if err != nil || len(fontData) == 0 {
			return ""
		}
		if ch, ok := exportedFont.reverseCmapTable(metrics, fontData)[gid]; ok && !isPackedGlyphRune(ch) {
			return string(ch)
		}
		return ""
	}
	pushSegment := func(seg xpsPositionedCluster) {
		if seg.end <= seg.start {
			return
		}
		firstGlyph := allGlyphs[seg.start]
		if hasLast && (!sameRun(lastGlyph, firstGlyph) || !sameRun(allGlyphs[allClusters[runStart].start], firstGlyph)) {
			commitRun()
		}
		allClusters = append(allClusters, seg)
		lastGlyph = allGlyphs[seg.end-1]
		hasLast = true
	}
	pushCluster := func(text string, startIdx, endIdx int) {
		if endIdx <= startIdx {
			return
		}
		segStart := startIdx
		for k := startIdx + 1; k < endIdx; k++ {
			if !sameRun(allGlyphs[k-1], allGlyphs[k]) {
				segText := ""
				if segStart == startIdx {
					segText = text
				}
				pushSegment(xpsPositionedCluster{text: segText, start: segStart, end: k})
				segStart = k
			}
		}
		segText := ""
		if segStart == startIdx {
			segText = text
		}
		pushSegment(xpsPositionedCluster{text: segText, start: segStart, end: endIdx})
	}
	codePos := 0
	for _, tc := range obj.TextCode {
		positioner := NewTextPositioner(tc, obj.ReadDirection)
		if tc.Index == "" && len(trCursor.entries) == 0 && !strings.ContainsAny(tc.Value, "\r\n\\") {
			runeCount := 0
			for bytePos := 0; bytePos < len(tc.Value); {
				ch, size := utf8.DecodeRuneInString(tc.Value[bytePos:])
				gid, resolved := xpsResolveRuneGID(metrics, numGlyphs, ch)
				if !resolved {
					scratch.scratchAllGlyphs = allGlyphs
					scratch.scratchRun = allClusters
					scratch.scratchRunSpans = runSpans
					return false
				}
				pos := positioner.Next()
				px, py := matrix.Transform(pos.X, pos.Y)
				idx := len(allGlyphs)
				allGlyphs = append(allGlyphs, xpsPositionedGlyph{
					gid:  gid,
					xpsX: px * codecxps.UnitPerMM,
					xpsY: py * codecxps.UnitPerMM,
					mmX:  px,
					mmY:  py,
				})
				pushCluster(tc.Value[bytePos:bytePos+size], idx, idx+1)
				bytePos += size
				runeCount++
			}
			codePos += runeCount
			continue
		}
		runes := textCodeRunes(tc.Value)
		if tc.Index != "" {
			glyphs := pr.renderer.parseIndexGlyphs(tc.Index, fontID)
			var idxBuf [64]int
			resolvedIdxs := idxBuf[:0]
			if len(glyphs) > len(idxBuf) {
				resolvedIdxs = make([]int, 0, len(glyphs))
			}
			for _, glyph := range glyphs {
				idx, ok := resolveGlyph(glyph, positioner.Next())
				if !ok {
					scratch.scratchAllGlyphs = allGlyphs
					scratch.scratchRun = allClusters
					scratch.scratchRunSpans = runSpans
					return false
				}
				resolvedIdxs = append(resolvedIdxs, idx)
			}
			var batchGIDsBuf [64]uint16
			var batchRunesBuf [64]rune
			var batchRunes []rune
			if len(runes) != len(glyphs) {
				if sfnt, ok := asSFNTFontMetrics(metrics); ok && sfnt.SFNT != nil {
					missingGIDs := batchGIDsBuf[:0]
					for i, glyph := range glyphs {
						if cleanGlyphText(glyph.Text) == "" {
							if g := allGlyphs[resolvedIdxs[i]].gid; g != 0 {
								missingGIDs = append(missingGIDs, g)
							}
						}
					}
					if len(missingGIDs) > 0 {
						batchRunes = sfnt.SFNT.LookupGlyphUnicodes(missingGIDs, batchRunesBuf[:0])
					}
				}
			}
			missPos := 0
			for i, glyph := range glyphs {
				idx := resolvedIdxs[i]
				txt := ""
				if len(runes) == len(glyphs) {
					txt = string(runes[i])
				} else if cleaned := cleanGlyphText(glyph.Text); cleaned != "" {
					txt = cleaned
				} else if batchRunes != nil {
					if g := allGlyphs[idx].gid; g != 0 {
						ch := batchRunes[missPos]
						missPos++
						if ch >= 0 && !isPackedGlyphRune(ch) {
							txt = string(ch)
						}
					}
				} else {
					txt = lookupCmapRune(allGlyphs[idx].gid)
				}
				pushCluster(txt, idx, idx+1)
			}
		} else {
			for i := 0; i < len(runes); {
				if tr, ok := trCursor.lookup(codePos + i); ok && i+tr.CodeCount <= len(runes) {
					chunk := runes[i : i+tr.CodeCount]
					if len(chunk) == len(tr.Glyphs) {
						for k, g := range tr.Glyphs {
							idx, resolved := resolveGlyph(g, positioner.Next())
							if !resolved {
								scratch.scratchAllGlyphs = allGlyphs
								scratch.scratchRun = allClusters
								scratch.scratchRunSpans = runSpans
								return false
							}
							pushCluster(string(chunk[k]), idx, idx+1)
						}
					} else {
						startIdx := len(allGlyphs)
						for _, g := range tr.Glyphs {
							if _, resolved := resolveGlyph(g, positioner.Next()); !resolved {
								scratch.scratchAllGlyphs = allGlyphs
								scratch.scratchRun = allClusters
								scratch.scratchRunSpans = runSpans
								return false
							}
						}
						pushCluster(string(chunk), startIdx, len(allGlyphs))
					}
					i += tr.CodeCount
					continue
				}
				gid, resolved := xpsResolveRuneGID(metrics, numGlyphs, runes[i])
				if !resolved {
					scratch.scratchAllGlyphs = allGlyphs
					scratch.scratchRun = allClusters
					scratch.scratchRunSpans = runSpans
					return false
				}
				pos := positioner.Next()
				px, py := matrix.Transform(pos.X, pos.Y)
				idx := len(allGlyphs)
				allGlyphs = append(allGlyphs, xpsPositionedGlyph{
					gid:  gid,
					xpsX: px * codecxps.UnitPerMM,
					xpsY: py * codecxps.UnitPerMM,
					mmX:  px,
					mmY:  py,
				})
				pushCluster(string(runes[i]), idx, idx+1)
				i++
			}
		}
		codePos += len(runes)
	}
	commitRun()
	scratch.scratchAllGlyphs = allGlyphs
	scratch.scratchRun = allClusters
	scratch.scratchRunSpans = runSpans
	if len(runSpans) == 0 {
		return true
	}
	if pr.glyphBounds == nil {
		pr.glyphBounds = scratch.glyphBounds
	}
	fillNRGBA := unpremultiplyRGBA(fillRGBA)
	isFauxBold := fauxBold > 0
	if xpsTextNeedsClip(pr.glyphBounds, scratch, pr.renderer, pr.geometry, prepared, metrics, sizeMM, allGlyphs, gm, fauxBold, rc) {
		hasGlyphRun := false
		for _, sp := range runSpans {
			r := allClusters[sp[0]:sp[1]]
			if len(r) == 0 {
				continue
			}
			if !xpsRunCanBuildGlyphs(emSizeXPS, hasLin, invLin, allGlyphs, r) {
				return false
			}
			hasGlyphRun = true
		}
		if !hasGlyphRun {
			return true
		}
		clip := rc.materialize()
		gp, err := geometryToGfxPath(*clip)
		if err != nil {
			return false
		}
		clipGeo, err := fillXPSGeometryBuilder(scratch.clipGB, gp, xpsgo.GeometryNonZero, true, true)
		if err != nil {
			return false
		}
		if clipGeo == nil || len(clipGeo.Figures) == 0 {
			return true
		}
		pr.flushPendingGlyphs()
		if err := pr.builder.PushCanvas(&xpsgo.DirectCanvasOptions{Clip: clipGeo}); err != nil {
			pr.session.recordErr(err)
			return true
		}
		for _, sp := range runSpans {
			r := allClusters[sp[0]:sp[1]]
			if len(r) == 0 {
				continue
			}
			if ok, wErr := pr.writeXPSTextGlyphsDirect(exportedFont, emSizeXPS, fillNRGBA, isFauxBold, hasLin, xpsLin, invLin, allGlyphs, r); !ok {
				if wErr != nil {
					pr.session.recordErr(wErr)
				} else if pr.ctx.Err() != nil {
					pr.session.recordErr(pr.ctx.Err())
				} else {
					pr.session.recordErr(fmt.Errorf("failed to write clipped XPS glyphs"))
				}
				_ = pr.builder.PopCanvas()
				return true
			}
		}
		if err := pr.builder.PopCanvas(); err != nil {
			pr.session.recordErr(err)
		}
		return true
	}
	for _, sp := range runSpans {
		r := allClusters[sp[0]:sp[1]]
		if len(r) == 0 {
			continue
		}
		if !xpsRunCanBuildGlyphs(emSizeXPS, hasLin, invLin, allGlyphs, r) {
			return false
		}
	}
	for _, sp := range runSpans {
		r := allClusters[sp[0]:sp[1]]
		if len(r) == 0 {
			continue
		}
		totalGlyphs := 0
		for _, cl := range r {
			totalGlyphs += cl.end - cl.start
		}
		if totalGlyphs == 0 {
			continue
		}
		first := allGlyphs[r[0].start]
		lastNew := allGlyphs[r[len(r)-1].end-1]
		runHasText := xpsRunHasText(r)
		if canMergePendingGlyphRun(pr.pendingGlyphs, exportedFont, emSizeXPS, fillNRGBA, isFauxBold, hasLin, runHasText, xpsLin, first, lastNew, len(r), totalGlyphs) {
			pending := pr.pendingGlyphs
			for _, cl := range r {
				base := len(pending.glyphs)
				pending.glyphs = append(pending.glyphs, allGlyphs[cl.start:cl.end]...)
				pending.clusters = append(pending.clusters, xpsPositionedCluster{
					text:  cl.text,
					start: base,
					end:   len(pending.glyphs),
				})
			}
			continue
		}
		pr.flushPendingGlyphs()
		next := &scratch.pendingBuf
		next.font = exportedFont
		next.emSizeXPS = emSizeXPS
		next.fill = fillNRGBA
		next.fauxBold = isFauxBold
		next.hasLin = hasLin
		next.hasText = runHasText
		next.xpsLin = xpsLin
		next.invLin = invLin
		next.glyphs = next.glyphs[:0]
		next.clusters = next.clusters[:0]
		for _, cl := range r {
			base := len(next.glyphs)
			next.glyphs = append(next.glyphs, allGlyphs[cl.start:cl.end]...)
			next.clusters = append(next.clusters, xpsPositionedCluster{
				text:  cl.text,
				start: base,
				end:   len(next.glyphs),
			})
		}
		pr.pendingGlyphs = next
	}
	return true
}

// reverseCmapTable 惰性解析并并发安全缓存字体GID到Unicode的反向映射表
// 入参: metrics 字体度量, data 原始SFNT字体字节
// 返回: map[uint16]rune 反向映射表
func (f *xpsExportFont) reverseCmapTable(metrics FontMetrics, data []byte) map[uint16]rune {
	f.reverseOnce.Do(func() {
		if sfnt, ok := metrics.(*sfntFontMetrics); ok && sfnt != nil && sfnt.SFNT != nil {
			f.reverseCmap = basefont.ReverseCmap(sfnt.Tables["cmap"])
			return
		}
		if tables, err := basefont.FileTables(data, 0); err == nil {
			f.reverseCmap = basefont.ReverseCmap(tables["cmap"])
		}
	})
	return f.reverseCmap
}

// registerPreparedFont 优先按已备字体摘要零物化命中已注册字体，未命中时单次注册延迟子集字体免二次解析与整字体克隆
// 入参: ctx 取消Context, r 渲染器, prepared 已准备字体, metrics 可选已解析字体度量
// 返回: *xpsExportFont 已注册字体, bool 是否成功
func (s *xpsStreamSession) registerPreparedFont(ctx context.Context, r *Renderer, prepared *PreparedFont, metrics FontMetrics) (*xpsExportFont, bool) {
	if !prepared.available() {
		return nil, false
	}
	if prepared.digest != ([32]byte{}) {
		shard := &s.fontShards[prepared.digest[0]&(xpsStreamShardCount-1)]
		shard.mu.Lock()
		existing, hit := shard.entries[prepared.digest]
		shard.mu.Unlock()
		if hit {
			return existing, existing != nil
		}
	}
	data, err := prepared.materializeData()
	if err != nil || len(data) == 0 {
		return nil, false
	}
	key := prepared.digest
	if key == ([32]byte{}) {
		key = r.fontDigest(data)
		prepared.digest = key
	}
	if metrics == nil && prepared.lazyMetrics != nil {
		metrics = prepared.lazyMetrics
	}
	return s.registerSFNTDataWithMetrics(ctx, data, key, metrics)
}

// registerSFNTData 按内容哈希分片singleflight去重注册原始SFNT字体数据为延迟子集化混淆字体
// 入参: ctx 取消Context, data SFNT字体字节, key 可选预计算SHA-256摘要
// 返回: *xpsExportFont 已注册字体, bool 是否成功
func (s *xpsStreamSession) registerSFNTData(ctx context.Context, data []byte, key [32]byte) (*xpsExportFont, bool) {
	return s.registerSFNTDataWithMetrics(ctx, data, key, nil)
}

// registerSFNTDataWithMetrics 按内容哈希分片singleflight去重单次注册延迟子集化混淆字体，复用已有FontMetrics免二次解析与整字体拷贝
// 入参: ctx 取消Context, data SFNT字体字节, key 可选预计算SHA-256摘要, metrics 可选已解析字体度量
// 返回: *xpsExportFont 已注册字体, bool 是否成功
func (s *xpsStreamSession) registerSFNTDataWithMetrics(ctx context.Context, data []byte, key [32]byte, metrics FontMetrics) (*xpsExportFont, bool) {
	if len(data) == 0 {
		return nil, false
	}
	if err := ctx.Err(); err != nil {
		s.recordErr(err)
		return nil, false
	}
	if key == ([32]byte{}) {
		key = sha256.Sum256(data)
	}
	shard := &s.fontShards[key[0]&(xpsStreamShardCount-1)]
	for {
		shard.mu.Lock()
		if existing, ok := shard.entries[key]; ok {
			shard.mu.Unlock()
			return existing, existing != nil
		}
		if call, ok := shard.inflight[key]; ok {
			shard.mu.Unlock()
			select {
			case <-call.done:
			case <-ctx.Done():
				s.recordErr(ctx.Err())
				return nil, false
			}
			if call.canceled && ctx.Err() == nil {
				continue
			}
			return call.entry, call.ok
		}
		call := &xpsFontCall{done: make(chan struct{})}
		if shard.inflight == nil {
			shard.inflight = make(map[[32]byte]*xpsFontCall)
		}
		shard.inflight[key] = call
		shard.mu.Unlock()
		var entry *xpsExportFont
		cacheNeg := false
		canceled := false
		func() {
			defer func() {
				call.entry, call.ok, call.canceled = entry, entry != nil, canceled
				shard.mu.Lock()
				if entry != nil || cacheNeg {
					if shard.entries == nil {
						shard.entries = make(map[[32]byte]*xpsExportFont)
					}
					shard.entries[key] = entry
				}
				if shard.inflight[key] == call {
					delete(shard.inflight, key)
				}
				shard.mu.Unlock()
				close(call.done)
			}()
			upem := uint16(0)
			if metrics != nil {
				upem = metrics.UnitsPerEm()
			}
			if upem == 0 {
				upem = xpsReadSFNTUnitsPerEm(data)
			}
			if upem == 0 {
				return
			}
			obfuscate := true
			uri, regErr := s.writer.RegisterDeferredFont(ctx, data, &xpsgo.AddFontOptions{
				Obfuscate: &obfuscate,
			})
			if regErr != nil {
				if ctx.Err() != nil {
					canceled = true
					s.recordErr(ctx.Err())
				} else if errors.Is(regErr, xpsgo.ErrUnsupported) {
					cacheNeg = true
				} else {
					s.recordErr(regErr)
				}
				return
			}
			entry = &xpsExportFont{uri: uri, unitsPerEm: upem, metrics: metrics}
		}()
		return entry, entry != nil
	}
}
