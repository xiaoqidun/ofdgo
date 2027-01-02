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
	"bytes"
	"encoding/xml"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// editorTransformSession 在单次批量变换期间惰性共享读取器与页面渲染器
type editorTransformSession struct {
	editor   *Editor
	reader   *Reader
	renderer *Renderer
	restore  func()
}

// editorRotationAngle 返回顺时针任意角度的旋转矩阵，90度整数倍使用精确直角矩阵
// 入参: degrees 顺时针角度，单位为度
// 返回: Matrix 旋转, error 角度错误
func editorRotationAngle(degrees float64) (Matrix, error) {
	if !finite(degrees) {
		return Matrix{}, fmt.Errorf("rotation angle must be finite")
	}
	normalized := math.Mod(degrees, 360)
	if normalized < 0 {
		normalized += 360
	}
	quarter := math.Round(normalized / 90)
	if math.Abs(normalized-quarter*90) <= 1e-12 {
		turn := int(quarter) % 4
		return [...]Matrix{IdentityMatrix(), {b: 1, c: -1}, {a: -1, d: -1}, {b: -1, c: 1}}[turn], nil
	}
	rad := normalized * math.Pi / 180
	cos, sin := math.Cos(rad), math.Sin(rad)
	return Matrix{a: cos, b: sin, c: -sin, d: cos}, nil
}

// clipsContainedInBox 判断既有裁剪集合是否已将绘制范围严格约束在指定边界内
// 入参: clips 变换前的裁剪集合, objectCTM 对象变换前的CTM, before 对象变换前的尺寸边界
// 返回: bool 是否已被更紧裁剪包含，为true时追加外框裁剪数学等价冗余
func clipsContainedInBox(clips *Clips, objectCTM Matrix, before Box) bool {
	if clips == nil || len(clips.Clip) == 0 || before.W <= 0 || before.H <= 0 {
		return false
	}
	eps := math.Max(1e-5, 1e-6*math.Max(before.W, before.H))
	usesObj := clips.usesObjectMatrix()
	for _, clip := range clips.Clip {
		if len(clip.Area) != 1 || len(clip.Area[0].Path) != 1 || len(clip.Area[0].Text) != 0 {
			continue
		}
		area := clip.Area[0]
		path := area.Path[0]
		bounds, err := ParseBox(path.Boundary)
		if err != nil || bounds.W <= 0 || bounds.H <= 0 {
			continue
		}
		m := NewMatrix(area.CTM)
		if usesObj {
			m = objectCTM.Multiply(m)
		}
		inBefore := func(b Box) bool {
			return finite(b.X) && finite(b.Y) && finite(b.W) && finite(b.H) && b.X >= -eps && b.Y >= -eps && b.X+b.W <= before.W+eps && b.Y+b.H <= before.H+eps
		}
		box := m.TransformBox(bounds)
		if path.CTM != "" {
			pathBox := m.Multiply(TranslationMatrix(bounds.X, bounds.Y)).Multiply(NewMatrix(path.CTM)).TransformBox(Box{W: bounds.W, H: bounds.H})
			if !inBefore(pathBox) {
				continue
			}
			x1 := math.Max(box.X, pathBox.X)
			y1 := math.Max(box.Y, pathBox.Y)
			x2 := math.Min(box.X+box.W, pathBox.X+pathBox.W)
			y2 := math.Min(box.Y+box.H, pathBox.Y+pathBox.H)
			if x2 <= x1 || y2 <= y1 {
				continue
			}
			box = Box{X: x1, Y: y1, W: x2 - x1, H: y2 - y1}
		}
		if inBefore(box) {
			return true
		}
	}
	return false
}

// clipRectCorners 提取单矩形路径裁剪在对象边界坐标系下的四个顶点
// 入参: clip 单个裁剪项, usesObj 是否随对象CTM变化, objectCTM 对象CTM
// 返回: [4]Point 四个角点, bool 是否为简单单矩形路径裁剪
func clipRectCorners(clip Clip, usesObj bool, objectCTM Matrix) ([4]Point, bool) {
	if len(clip.Area) != 1 || len(clip.Area[0].Path) != 1 || len(clip.Area[0].Text) != 0 {
		return [4]Point{}, false
	}
	area := clip.Area[0]
	path := area.Path[0]
	bounds, err := ParseBox(path.Boundary)
	if err != nil || bounds.W <= 0 || bounds.H <= 0 {
		return [4]Point{}, false
	}
	kind, localBox, _ := path.ShapeFrame()
	if kind != ShapeRectangle || localBox.W <= 0 || localBox.H <= 0 {
		return [4]Point{}, false
	}
	m := NewMatrix(area.CTM)
	if usesObj {
		m = objectCTM.Multiply(m)
	}
	pathCTM := NewMatrix(path.CTM)
	localRaw := [4]Point{
		{localBox.X, localBox.Y},
		{localBox.X + localBox.W, localBox.Y},
		{localBox.X + localBox.W, localBox.Y + localBox.H},
		{localBox.X, localBox.Y + localBox.H},
	}
	if path.CTM != "" || localBox.X != 0 || localBox.Y != 0 || localBox.W != bounds.W || localBox.H != bounds.H {
		eps := math.Max(1e-4, 1e-5*math.Max(bounds.W, bounds.H))
		var transformed [4]Point
		for i, pt := range localRaw {
			x, y := pathCTM.Transform(pt.X, pt.Y)
			if !finite(x) || !finite(y) || x < -eps || y < -eps || x > bounds.W+eps || y > bounds.H+eps {
				return [4]Point{}, false
			}
			transformed[i] = Point{X: x, Y: y}
		}
		localRaw = transformed
	}
	toObj := m.Multiply(TranslationMatrix(bounds.X, bounds.Y))
	var out [4]Point
	for i, pt := range localRaw {
		x, y := toObj.Transform(pt.X, pt.Y)
		if !finite(x) || !finite(y) {
			return [4]Point{}, false
		}
		out[i] = Point{X: x, Y: y}
	}
	return out, true
}

// pointsBounds 计算有限点集的最小轴对齐包围盒
// 入参: pts 顶点切片
// 返回: Box 最小外接矩形, bool 是否有效
func pointsBounds(pts []Point) (Box, bool) {
	if len(pts) == 0 {
		return Box{}, false
	}
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	for _, pt := range pts {
		if !finite(pt.X) || !finite(pt.Y) {
			return Box{}, false
		}
		minX, minY = math.Min(minX, pt.X), math.Min(minY, pt.Y)
		maxX, maxY = math.Max(maxX, pt.X), math.Max(maxY, pt.Y)
	}
	return Box{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}, true
}

// cornersMatchBox 判断四个顶点是否在容差内恰好构成[0,w]x[0,h]轴对齐矩形
// 入参: corners 四个角点, w 目标宽度, h 目标高度
// 返回: bool 是否与目标矩形等价
func cornersMatchBox(corners [4]Point, w, h float64) bool {
	eps := math.Max(1e-4, 1e-5*math.Max(w, h))
	targets := [4]Point{{0, 0}, {w, 0}, {w, h}, {0, h}}
	matched := [4]bool{}
	for _, c := range corners {
		found := false
		for j, t := range targets {
			if !matched[j] && math.Abs(c.X-t.X) <= eps && math.Abs(c.Y-t.Y) <= eps {
				matched[j] = true
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// pathStrokeOptions 解析路径对象合并图层与对象绘制参数后的局部描边样式
// 入参: p 路径对象, beforeCTM 原CTM, renderer 资源解析器（可为nil）, layerDrawParam 所在图层绘制参数
// 返回: StrokeOptions 局部描边样式, bool 是否存在有效正宽描边
func pathStrokeOptions(p *PathObject, beforeCTM Matrix, renderer *Renderer, layerDrawParam string) (StrokeOptions, bool) {
	if p == nil || (p.Stroke != nil && !*p.Stroke) {
		return StrokeOptions{}, false
	}
	var merged *DrawParam
	if renderer != nil {
		merged = renderer.drawParamDefaults(p.DrawParam, renderer.drawParamDefaults(layerDrawParam, nil))
	}
	opts := StrokeOptions{Width: defaultPathLineWidth, Cap: "Butt", Join: "Miter", MiterLimit: defaultMiterLimit}
	if merged != nil {
		if merged.LineWidthSet || merged.LineWidth > 0 {
			opts.Width = merged.LineWidth
		}
		if merged.Cap != "" {
			opts.Cap = merged.Cap
		}
		if merged.Join != "" {
			opts.Join = merged.Join
		}
		if merged.MiterLimitSet || merged.MiterLimit > 0 {
			opts.MiterLimit = merged.MiterLimit
			opts.MiterLimitSet = merged.MiterLimitSet
		}
	}
	if p.LineWidthSet || p.LineWidth > 0 {
		opts.Width = p.LineWidth
	}
	if p.Cap != "" {
		opts.Cap = p.Cap
	}
	if p.Join != "" {
		opts.Join = p.Join
	}
	if p.MiterLimitSet || p.MiterLimit > 0 {
		opts.MiterLimit = p.MiterLimit
		opts.MiterLimitSet = p.MiterLimitSet
	}
	if !finite(opts.Width) || opts.Width < 0 {
		return StrokeOptions{}, false
	}
	if opts.Width == 0 {
		if renderer != nil {
			opts.Width = renderer.localStrokeWidth(0, beforeCTM)
		} else {
			scale := math.Sqrt(math.Abs(beforeCTM.a*beforeCTM.d - beforeCTM.b*beforeCTM.c))
			if scale > 0 {
				opts.Width = (25.4 / 96.0) / scale
			} else {
				opts.Width = 25.4 / 96.0
			}
		}
	} else if renderer != nil {
		opts.Width = renderer.localStrokeWidth(opts.Width, beforeCTM)
	}
	if !finite(opts.Width) || opts.Width <= 0 {
		return StrokeOptions{}, false
	}
	if !opts.MiterLimitSet && opts.MiterLimit <= 0 {
		opts.MiterLimit = defaultMiterLimit
	}
	return opts, true
}

// pathHasJoin 判断路径是否存在至少一个需按Join连接的连续段拐角
// 入参: path 几何路径
// 返回: bool 是否存在段连接拐角
func pathHasJoin(path GeometryPath) bool {
	segments := 0
	for _, s := range path {
		switch s.Verb {
		case GeometryMove:
			segments = 0
		case GeometryClose:
			if segments >= 2 {
				return true
			}
			segments = 0
		default:
			segments++
			if segments >= 2 {
				return true
			}
		}
	}
	return false
}

// pathIntrinsicBounds 计算路径对象在自身CTM之前局部空间中的自然外接框，并判定原Boundary是否实质裁切了路径几何
// 入参: p 路径对象, before 原边界, beforeCTM 原CTM, renderer 资源解析器（可为nil）, layerDrawParam 所在图层绘制参数
// 返回: Box 局部自然外接框, bool 是否被原Boundary裁切, bool 是否解析成功
func pathIntrinsicBounds(p *PathObject, before Box, beforeCTM Matrix, renderer *Renderer, layerDrawParam string) (Box, bool, bool) {
	if p == nil {
		return Box{}, false, false
	}
	raw, err := ParseGeometryPath(p.AbbreviatedData)
	if err != nil || len(raw) == 0 {
		return Box{}, false, false
	}
	rawBox, err := raw.Bounds()
	if err != nil {
		return Box{}, false, false
	}
	mappedPath, err := raw.Transform(beforeCTM)
	if err != nil {
		return Box{}, false, false
	}
	mappedBox, err := mappedPath.Bounds()
	if err != nil {
		return Box{}, false, false
	}
	eps := math.Max(1e-3, 1e-4*math.Max(before.W, before.H))
	if mappedBox.X < -eps || mappedBox.Y < -eps || mappedBox.X+mappedBox.W > before.W+eps || mappedBox.Y+mappedBox.H > before.H+eps {
		return Box{}, true, true
	}
	if opts, hasStroke := pathStrokeOptions(p, beforeCTM, renderer, layerDrawParam); hasStroke {
		basePad := opts.Width * 0.5
		if strings.EqualFold(opts.Cap, "Square") {
			basePad = opts.Width * 0.5 * math.Sqrt2
		}
		hasMiter := (opts.Join == "" || strings.EqualFold(opts.Join, "Miter")) && pathHasJoin(raw)
		stroked := Box{X: rawBox.X - basePad, Y: rawBox.Y - basePad, W: rawBox.W + 2*basePad, H: rawBox.H + 2*basePad}
		mappedStroked := beforeCTM.TransformBox(stroked)
		inside := mappedStroked.X >= -eps && mappedStroked.Y >= -eps && mappedStroked.X+mappedStroked.W <= before.W+eps && mappedStroked.Y+mappedStroked.H <= before.H+eps
		if hasMiter || rawBox.W <= 0 || rawBox.H <= 0 || !inside {
			strokeOpts := opts
			strokeOpts.Tolerance = math.Max(0.005, strokeOpts.Width*1e-3)
			exactDone := false
			if outline, sErr := raw.Stroke(strokeOpts); sErr == nil && len(outline) > 0 {
				if exactLocal, bErr := outline.Bounds(); bErr == nil && exactLocal.W > 0 && exactLocal.H > 0 {
					if mappedOutline, tErr := outline.Transform(beforeCTM); tErr == nil {
						if exactMapped, mbErr := mappedOutline.Bounds(); mbErr == nil {
							stroked = unionTextBox(rawBox, exactLocal)
							mappedStroked = unionTextBox(mappedBox, exactMapped)
							inside = mappedStroked.X >= -eps && mappedStroked.Y >= -eps && mappedStroked.X+mappedStroked.W <= before.W+eps && mappedStroked.Y+mappedStroked.H <= before.H+eps
							exactDone = true
						}
					}
				}
			}
			if !exactDone && hasMiter {
				worstPad := basePad
				ml := opts.MiterLimit
				if !opts.MiterLimitSet && ml <= 0 {
					ml = defaultMiterLimit
				}
				if finite(ml) && ml > 1 {
					worstPad = math.Max(worstPad, opts.Width*0.5*ml)
				}
				stroked = Box{X: rawBox.X - worstPad, Y: rawBox.Y - worstPad, W: rawBox.W + 2*worstPad, H: rawBox.H + 2*worstPad}
				mappedStroked = beforeCTM.TransformBox(stroked)
				inside = mappedStroked.X >= -eps && mappedStroked.Y >= -eps && mappedStroked.X+mappedStroked.W <= before.W+eps && mappedStroked.Y+mappedStroked.H <= before.H+eps
			}
		}
		if inside {
			return stroked, false, true
		}
		if kind, _ := p.Shape(); kind == ShapeArrow || kind == ShapeDoubleArrow {
			return stroked, false, true
		}
		if kind, _, _ := p.ShapeFrame(); kind.IsFramed() {
			return stroked, false, true
		}
		return Box{}, true, true
	}
	if rawBox.W <= 0 || rawBox.H <= 0 {
		return Box{}, false, false
	}
	return rawBox, false, true
}

// textProbeExtent 根据原边界逆变换与TextCode坐标极值动态计算文字局部度量探测半径
// 入参: t 文字对象, before 原边界, beforeCTM 原CTM
// 返回: float64 探测半宽，坐标非有限或溢出时返回0
func textProbeExtent(t *TextObject, before Box, beforeCTM Matrix) float64 {
	maxCoord := 0.0
	bump := func(v float64) {
		if finite(v) {
			if a := math.Abs(v); a > maxCoord {
				maxCoord = a
			}
		}
	}
	if inv, ok := beforeCTM.Invert(); ok {
		invBox := inv.TransformBox(Box{W: before.W, H: before.H})
		bump(invBox.X)
		bump(invBox.Y)
		bump(invBox.X + invBox.W)
		bump(invBox.Y + invBox.H)
	}
	size := t.Size
	if !finite(size) || size <= 0 {
		size = 3.5
	}
	hScale := t.HScale
	if !finite(hScale) || hScale <= 0 {
		hScale = 1
	}
	glyphUnit := size * math.Max(1, hScale)
	curX, curY := 0.0, 0.0
	for _, code := range t.TextCode {
		if s := strings.TrimSpace(code.X); s != "" {
			if v, err := strconv.ParseFloat(s, 64); err == nil && finite(v) {
				curX = v
			}
		}
		if s := strings.TrimSpace(code.Y); s != "" {
			if v, err := strconv.ParseFloat(s, 64); err == nil && finite(v) {
				curY = v
			}
		}
		bump(curX)
		bump(curY)
		x, y := curX, curY
		dxs := parseFloats(code.DeltaX)
		for _, d := range dxs {
			x += d
			bump(x)
		}
		dys := parseFloats(code.DeltaY)
		for _, d := range dys {
			y += d
			bump(y)
		}
		n := max(1, utf8.RuneCountInString(code.Value))
		margin := glyphUnit * 2
		if len(dxs) < n && len(dys) < n {
			margin = glyphUnit * float64(n) * 2
		}
		bump(curX + margin)
		bump(curX - margin)
		bump(curY + margin)
		bump(curY - margin)
		bump(x + margin)
		bump(x - margin)
		bump(y + margin)
		bump(y - margin)
	}
	extent := math.Max(1e5, math.Ceil(maxCoord*2+glyphUnit*4))
	if !finite(extent) || !finite(2*extent) || extent > 1e15 {
		return 0
	}
	return extent
}

// textIntrinsicBounds 度量文字对象在自身CTM之前局部空间中的真实字形外接框，并判定原Boundary是否显著裁切了文字
// 入参: t 文字对象, before 原边界, beforeCTM 原CTM, renderer 资源度量器, layerDrawParam 所在图层绘制参数
// 返回: Box 局部紧致外接框, bool 是否被原Boundary显著裁切, bool 是否度量成功
func textIntrinsicBounds(t *TextObject, before Box, beforeCTM Matrix, renderer *Renderer, layerDrawParam string) (Box, bool, bool) {
	if t == nil || renderer == nil {
		return Box{}, false, false
	}
	probeExtent := textProbeExtent(t, before, beforeCTM)
	if probeExtent <= 0 {
		return Box{}, false, false
	}
	probe := *t
	probe.Boundary = editorBoxString(Box{X: -probeExtent, Y: -probeExtent, W: 2 * probeExtent, H: 2 * probeExtent})
	probe.CTM = TranslationMatrix(probeExtent, probeExtent).String()
	probe.Clips = nil
	probe.Visible = nil
	probe.Alpha = nil
	probe.Fill = nil
	probe.FillColor = nil
	rawBox, err := renderer.ObjectBounds(GraphicObject{Type: "TextObject", TextObject: &probe}, layerDrawParam)
	if err != nil || rawBox.W <= 0 || rawBox.H <= 0 {
		return Box{}, false, false
	}
	mapped := beforeCTM.TransformBox(rawBox)
	scale := math.Max(math.Hypot(beforeCTM.a, beforeCTM.b), math.Hypot(beforeCTM.c, beforeCTM.d))
	if !finite(scale) || scale <= 1e-12 {
		scale = 1
	}
	size := t.Size
	if !finite(size) || size <= 0 {
		size = 3.5
	}
	tol := math.Max(0.25, 0.25*size*scale)
	if mapped.X < -tol || mapped.Y < -tol || mapped.X+mapped.W > before.W+tol || mapped.Y+mapped.H > before.H+tol {
		return Box{}, true, true
	}
	pad := math.Min(0.5, 0.1*size)
	tight := Box{X: rawBox.X - pad, Y: rawBox.Y - pad, W: rawBox.W + 2*pad, H: rawBox.H + 2*pad}
	if t.layout != nil && matrixAxisAligned(beforeCTM) {
		if frame, fErr := t.TextFrame(); fErr == nil && frame.W > 0 && frame.H > 0 {
			tight = unionTextBox(tight, frame)
		}
	}
	return tight, false, true
}

// objectIntrinsicBounds 判定对象在变换前是否依赖原Boundary裁切超界内容，并返回局部紧致外接框及裁切标记
// 入参: object 图形对象, matrix 目标变换, renderer 资源度量器（可为nil）, layerDrawParam 所在图层绘制参数, unitExtent 复合资源尺寸
// 返回: Box 局部紧致外接框, bool 原Boundary是否裁切了内容, bool 是否需封装复合资源以无歧义保留斜裁剪
func objectIntrinsicBounds(object GraphicObject, matrix Matrix, renderer *Renderer, layerDrawParam string, unitExtent Box) (Box, bool, bool) {
	rawBoundary, rawCTM := editorGeometry(object)
	before, err := ParseBox(rawBoundary)
	if err != nil || before.W <= 0 || before.H <= 0 {
		return unitExtent, false, false
	}
	beforeCTM := NewMatrix(rawCTM)
	if object.Type == "ImageObject" && rawCTM == "" {
		beforeCTM = Matrix{a: before.W, d: before.H}
	}
	beforeClipped := clipsContainedInBox(*editorObjectClips(&object), beforeCTM, before)
	eps := math.Max(1e-4, 1e-5*math.Max(before.W, before.H))
	var intrinsic Box
	clipped := false
	switch object.Type {
	case "ImageObject":
		intrinsic = Box{W: 1, H: 1}
		mapped := beforeCTM.TransformBox(intrinsic)
		clipped = mapped.X < -eps || mapped.Y < -eps || mapped.X+mapped.W > before.W+eps || mapped.Y+mapped.H > before.H+eps
	case "CompositeObject":
		if unitExtent.W > 0 && unitExtent.H > 0 {
			intrinsic = unitExtent
			mapped := beforeCTM.TransformBox(intrinsic)
			clipped = mapped.X < -eps || mapped.Y < -eps || mapped.X+mapped.W > before.W+eps || mapped.Y+mapped.H > before.H+eps
		}
	case "PathObject":
		intrinsic, clipped, _ = pathIntrinsicBounds(object.PathObject, before, beforeCTM, renderer, layerDrawParam)
	case "TextObject":
		intrinsic, clipped, _ = textIntrinsicBounds(object.TextObject, before, beforeCTM, renderer, layerDrawParam)
	}
	return intrinsic, clipped, !matrixAxisAligned(matrix) && !beforeClipped && clipped
}

// objectClippedByBoundary 判定对象在非轴对齐变换前是否依赖原Boundary裁切超界内容，并返回局部紧致外接框
// 入参: object 图形对象, matrix 目标变换, renderer 资源度量器（可为nil）, layerDrawParam 所在图层绘制参数, unitExtent 复合资源尺寸
// 返回: Box 局部紧致外接框, bool 是否需封装复合资源以无歧义保留斜裁剪
func objectClippedByBoundary(object GraphicObject, matrix Matrix, renderer *Renderer, layerDrawParam string, unitExtent Box) (Box, bool) {
	intrinsic, _, needsClipContainer := objectIntrinsicBounds(object, matrix, renderer, layerDrawParam, unitExtent)
	return intrinsic, needsClipContainer
}

// tightTransformedBoundsResolved 计算对象变换后的紧致外接框，支持跳过已判定的路径重算并在已裁切时直接回退整框
// 入参: object 原对象, before 原边界, beforeCTM 原CTM, matrix 父坐标系变换, intrinsic 对象自身CTM前的局部外接框, resolved 是否已完成局部外框判定, clipped 原Boundary是否已裁切对象
// 返回: Box 紧致变换后外接框
func tightTransformedBoundsResolved(object GraphicObject, before Box, beforeCTM Matrix, matrix Matrix, intrinsic Box, resolved, clipped bool) Box {
	fallback := matrix.TransformBox(before)
	if before.W <= 0 || before.H <= 0 || matrixAxisAligned(matrix) {
		return fallback
	}
	eps := math.Max(1e-4, 1e-5*math.Max(before.W, before.H))
	toParent := matrix.Multiply(TranslationMatrix(before.X, before.Y))
	if clips := *editorObjectClips(&object); clips != nil && len(clips.Clip) > 0 {
		usesObj := clips.usesObjectMatrix()
		var tight Box
		hasTight := false
		for _, clip := range clips.Clip {
			corners, ok := clipRectCorners(clip, usesObj, beforeCTM)
			if !ok {
				continue
			}
			localBox, ok := pointsBounds(corners[:])
			if !ok || localBox.X < -eps || localBox.Y < -eps || localBox.X+localBox.W > before.W+eps || localBox.Y+localBox.H > before.H+eps {
				continue
			}
			var mapped [4]Point
			for i, pt := range corners {
				x, y := toParent.Transform(pt.X, pt.Y)
				mapped[i] = Point{X: x, Y: y}
			}
			if box, ok := pointsBounds(mapped[:]); ok && box.W > 0 && box.H > 0 {
				if !hasTight || box.W*box.H < tight.W*tight.H {
					tight, hasTight = box, true
				}
			}
		}
		if hasTight {
			return tight
		}
	}
	if clipped {
		return fallback
	}
	if !resolved && (intrinsic.W <= 0 || intrinsic.H <= 0) {
		switch object.Type {
		case "ImageObject":
			intrinsic = Box{W: 1, H: 1}
		case "PathObject":
			if box, pathClipped, ok := pathIntrinsicBounds(object.PathObject, before, beforeCTM, nil, ""); ok && !pathClipped {
				intrinsic = box
			}
		}
	}
	if intrinsic.W > 0 && intrinsic.H > 0 {
		raw := [4]Point{
			{intrinsic.X, intrinsic.Y},
			{intrinsic.X + intrinsic.W, intrinsic.Y},
			{intrinsic.X + intrinsic.W, intrinsic.Y + intrinsic.H},
			{intrinsic.X, intrinsic.Y + intrinsic.H},
		}
		var localPts [4]Point
		for i, pt := range raw {
			x, y := beforeCTM.Transform(pt.X, pt.Y)
			localPts[i] = Point{X: x, Y: y}
		}
		localBox, ok := pointsBounds(localPts[:])
		if ok && (object.Type == "PathObject" || object.Type == "TextObject" || localBox.X >= -eps && localBox.Y >= -eps && localBox.X+localBox.W <= before.W+eps && localBox.Y+localBox.H <= before.H+eps) {
			var mapped [4]Point
			for i, pt := range localPts {
				x, y := toParent.Transform(pt.X, pt.Y)
				mapped[i] = Point{X: x, Y: y}
			}
			if box, ok := pointsBounds(mapped[:]); ok && box.W > 0 && box.H > 0 {
				return box
			}
		}
	}
	return fallback
}

// editorMatrixSimilarity 判断矩阵线性部分是否为旋转、镜像与均匀缩放组成的相似变换
// 入参: m 变换矩阵
// 返回: float64 均匀缩放因子, bool 是否为相似变换
func editorMatrixSimilarity(m Matrix) (float64, bool) {
	s1 := math.Hypot(m.a, m.b)
	s2 := math.Hypot(m.c, m.d)
	if !finite(s1) || !finite(s2) || s1 <= 1e-12 {
		return 0, false
	}
	if math.Abs(s1-s2) > 1e-5*math.Max(1, s1) {
		return 0, false
	}
	dot := m.a*m.c + m.b*m.d
	if math.Abs(dot) > 1e-5*s1*s2 {
		return 0, false
	}
	return (s1 + s2) / 2, true
}

// colorNeedsContainerTransform 判断单个颜色定义在给定非纯平移变换下是否必须封装复合资源以保真着色
// 入参: color 填充或勾边颜色, matrix 变换矩阵
// 返回: bool 是否需要复合容器封装
func colorNeedsContainerTransform(color *FillColor, matrix Matrix) bool {
	if color == nil {
		return false
	}
	if color.RadialShd != nil {
		if _, ok := editorMatrixSimilarity(matrix); !ok {
			return true
		}
	}
	return false
}

// objectNeedsContainerTransform 判断对象在指定变换下是否需封装为复合资源以保留边框、动作、非相似径向渐变或DrawParam继承着色
// 入参: object 图形对象, matrix 所在坐标系变换, renderer 资源解析器（可为nil）
// 返回: bool 是否需要复合容器封装
func objectNeedsContainerTransform(object GraphicObject, matrix Matrix, renderer *Renderer) bool {
	if object.Type == "ImageObject" {
		return imageTransformNeedsContainer(*object.ImageObject, matrix)
	}
	if matrix.a == 1 && matrix.b == 0 && matrix.c == 0 && matrix.d == 1 {
		return false
	}
	var fillColor *FillColor
	var strokeColor *StrokeColor
	var drawParamID string
	switch object.Type {
	case "PathObject":
		fillColor, strokeColor, drawParamID = object.PathObject.FillColor, object.PathObject.StrokeColor, object.PathObject.DrawParam
	case "TextObject":
		fillColor, strokeColor, drawParamID = object.TextObject.FillColor, object.TextObject.StrokeColor, object.TextObject.DrawParam
	default:
		return false
	}
	if colorNeedsContainerTransform(fillColor, matrix) {
		return true
	}
	if strokeColor != nil && colorNeedsContainerTransform((*FillColor)(strokeColor), matrix) {
		return true
	}
	if drawParamID != "" && renderer != nil {
		if dp := renderer.getDrawParam(drawParamID, nil); dp != nil {
			if fillColor == nil && dp.FillColor != nil && colorHasLocalShading(dp.FillColor) {
				return true
			}
			if strokeColor == nil && dp.StrokeColor != nil && colorHasLocalShading((*FillColor)(dp.StrokeColor)) {
				return true
			}
		}
	}
	return false
}

// colorHasLocalShading 判断颜色是否携带依赖对象Boundary坐标系的渐变或对象相对底纹
// 入参: color 颜色定义
// 返回: bool 是否包含对象相对着色
func colorHasLocalShading(color *FillColor) bool {
	if color == nil {
		return false
	}
	if color.AxialShd != nil || color.RadialShd != nil || color.GouraudShd != nil || color.LaGouraudShd != nil {
		return true
	}
	return color.Pattern != nil && !strings.EqualFold(color.Pattern.RelativeTo, "Page")
}

// transformColorShading 对颜色携带的对象相对渐变与底纹施加与对象同步的局部变换
// 入参: color 颜色指针, local 从原Boundary局部坐标到新Boundary局部坐标的变换矩阵
func transformColorShading(color *FillColor, local Matrix) {
	if color == nil || local == IdentityMatrix() {
		return
	}
	transformPointStr := func(raw string) (Point, Point, bool) {
		vals := parseFloats(raw)
		if len(vals) < 2 {
			return Point{}, Point{}, false
		}
		nx, ny := local.Transform(vals[0], vals[1])
		return Point{X: vals[0], Y: vals[1]}, Point{X: nx, Y: ny}, finite(nx) && finite(ny)
	}
	if color.Pattern != nil && !strings.EqualFold(color.Pattern.RelativeTo, "Page") {
		color.Pattern.CTM = local.Multiply(NewMatrix(color.Pattern.CTM)).String()
	}
	if shd := color.AxialShd; shd != nil {
		s0, s1, ok1 := transformPointStr(shd.StartPoint)
		e0, e1, ok2 := transformPointStr(shd.EndPoint)
		if ok1 && ok2 {
			shd.StartPoint = fmt.Sprintf("%s %s", ofdNumber(s1.X), ofdNumber(s1.Y))
			shd.EndPoint = fmt.Sprintf("%s %s", ofdNumber(e1.X), ofdNumber(e1.Y))
			if shd.MapUnit > 0 {
				if oldLen := math.Hypot(e0.X-s0.X, e0.Y-s0.Y); oldLen > 1e-9 {
					shd.MapUnit *= math.Hypot(e1.X-s1.X, e1.Y-s1.Y) / oldLen
				}
			}
		}
	}
	if shd := color.RadialShd; shd != nil {
		if scale, ok := editorMatrixSimilarity(local); ok {
			_, s1, ok1 := transformPointStr(shd.StartPoint)
			_, e1, ok2 := transformPointStr(shd.EndPoint)
			if ok1 && ok2 {
				shd.StartPoint = fmt.Sprintf("%s %s", ofdNumber(s1.X), ofdNumber(s1.Y))
				shd.EndPoint = fmt.Sprintf("%s %s", ofdNumber(e1.X), ofdNumber(e1.Y))
				shd.StartRadius *= scale
				shd.EndRadius *= scale
				if shd.MapUnit > 0 {
					shd.MapUnit *= scale
				}
				if shd.Eccentricity != 0 {
					rot := math.Atan2(local.b, local.a) * 180 / math.Pi
					if local.a*local.d-local.b*local.c < 0 {
						shd.Angle = -shd.Angle + rot
					} else {
						shd.Angle += rot
					}
				}
			}
		}
	}
	if shd := color.GouraudShd; shd != nil {
		for i := range shd.Point {
			nx, ny := local.Transform(shd.Point[i].X, shd.Point[i].Y)
			if finite(nx) && finite(ny) {
				shd.Point[i].X, shd.Point[i].Y = nx, ny
			}
		}
	}
	if shd := color.LaGouraudShd; shd != nil {
		for i := range shd.Point {
			nx, ny := local.Transform(shd.Point[i].X, shd.Point[i].Y)
			if finite(nx) && finite(ny) {
				shd.Point[i].X, shd.Point[i].Y = nx, ny
			}
		}
	}
}

// pruneRedundantOuterClips 剥离与变换后对象Boundary完全重合的单矩形冗余外框裁剪
// 入参: clips 裁剪集合指针, objectCTM 新对象CTM, after 新对象尺寸边界
func pruneRedundantOuterClips(clips **Clips, objectCTM Matrix, after Box) {
	if clips == nil || *clips == nil || len((*clips).Clip) == 0 || after.W <= 0 || after.H <= 0 {
		return
	}
	usesObj := (*clips).usesObjectMatrix()
	orig := (*clips).Clip
	var kept []Clip
	changed := false
	for i, clip := range orig {
		if corners, ok := clipRectCorners(clip, usesObj, objectCTM); ok && cornersMatchBox(corners, after.W, after.H) {
			if !changed {
				changed = true
				if i > 0 {
					kept = make([]Clip, i, len(orig)-1)
					copy(kept, orig[:i])
				}
			}
			continue
		}
		if changed {
			kept = append(kept, clip)
		}
	}
	if !changed {
		return
	}
	if len(kept) == 0 {
		*clips = nil
		return
	}
	copyClips := **clips
	copyClips.Clip = kept
	*clips = &copyClips
}

// editorFlip 返回指定方向的镜像矩阵
// 入参: axis 为horizontal或vertical
// 返回: Matrix 镜像, error 方向错误
func editorFlip(axis string) (Matrix, error) {
	matrix := IdentityMatrix()
	switch axis {
	case "horizontal":
		matrix.a = -1
	case "vertical":
		matrix.d = -1
	default:
		return Matrix{}, fmt.Errorf("invalid flip axis %q", axis)
	}
	return matrix, nil
}

// imageTransformNeedsContainer 判断图片变换是否需保留边框或隐式坐标中的动作
// 入参: object 图片对象, matrix 所在坐标系中的变换
// 返回: bool 是否需要复合资源
func imageTransformNeedsContainer(object ImageObject, matrix Matrix) bool {
	return object.Border != nil || object.CTM == "" && len(object.Actions) != 0 && (matrix.a != 1 || matrix.b != 0 || matrix.c != 0 || matrix.d != 1 || object.Clips != nil)
}

// transformEditorMatrix 在所在坐标系中变换对象，保留局部绘制数据和裁剪
// 入参: object 对象, matrix 所在坐标系中的变换
// 返回: GraphicObject 变换后的独立对象
func transformEditorMatrix(object GraphicObject, matrix Matrix) GraphicObject {
	return transformEditorMatrixWithExtent(object, matrix, Box{})
}

// transformEditorMatrixWithExtent 在所在坐标系中变换对象，利用紧致几何外框抑制连续旋转膨胀并同步变换对象着色
// 入参: object 对象, matrix 所在坐标系中的变换, intrinsic 对象自身CTM前的局部外接框（未知时为零值）
// 返回: GraphicObject 变换后的独立对象
func transformEditorMatrixWithExtent(object GraphicObject, matrix Matrix, intrinsic Box) GraphicObject {
	return transformEditorMatrixResolved(object, matrix, intrinsic, false, false)
}

// transformEditorMatrixResolved 在所在坐标系中变换对象，支持传入已解析局部外框与裁切状态避免重复计算
// 入参: object 对象, matrix 所在坐标系中的变换, intrinsic 对象自身CTM前的局部外接框, resolved 是否已完成局部外框判定, clipped 原Boundary是否已裁切对象
// 返回: GraphicObject 变换后的独立对象
func transformEditorMatrixResolved(object GraphicObject, matrix Matrix, intrinsic Box, resolved, clipped bool) GraphicObject {
	var boundary, ctm *string
	switch object.Type {
	case "TextObject":
		boundary, ctm = &object.TextObject.Boundary, &object.TextObject.CTM
	case "PathObject":
		boundary, ctm = &object.PathObject.Boundary, &object.PathObject.CTM
	case "ImageObject":
		boundary, ctm = &object.ImageObject.Boundary, &object.ImageObject.CTM
	case "CompositeObject":
		boundary, ctm = &object.CompositeObject.Boundary, &object.CompositeObject.CTM
	}
	before, _ := ParseBox(*boundary)
	beforeCTM := NewMatrix(*ctm)
	if object.Type == "ImageObject" && *ctm == "" {
		beforeCTM = Matrix{a: before.W, d: before.H}
	}
	after := tightTransformedBoundsResolved(object, before, beforeCTM, matrix, intrinsic, resolved, clipped)
	if object.Type == "ImageObject" && *ctm == "" {
		if matrix.a == 1 && matrix.b == 0 && matrix.c == 0 && matrix.d == 1 &&
			math.Abs(after.X-(before.X+matrix.e)) <= 1e-9 &&
			math.Abs(after.Y-(before.Y+matrix.f)) <= 1e-9 &&
			math.Abs(after.W-before.W) <= 1e-9 &&
			math.Abs(after.H-before.H) <= 1e-9 {
			*boundary = editorBoxString(after)
			return object
		}
		*ctm = Matrix{a: before.W, d: before.H}.String()
	}
	local := TranslationMatrix(-after.X, -after.Y).Multiply(matrix).Multiply(TranslationMatrix(before.X, before.Y))
	afterCTM := local.Multiply(NewMatrix(*ctm))
	*ctm = afterCTM.String()
	*boundary = editorBoxString(after)
	switch object.Type {
	case "PathObject":
		transformColorShading(object.PathObject.FillColor, local)
		if object.PathObject.StrokeColor != nil {
			transformColorShading((*FillColor)(object.PathObject.StrokeColor), local)
		}
	case "TextObject":
		transformColorShading(object.TextObject.FillColor, local)
		if object.TextObject.StrokeColor != nil {
			transformColorShading((*FillColor)(object.TextObject.StrokeColor), local)
		}
	}
	if clips := editorObjectClips(&object); *clips != nil && !(*clips).usesObjectMatrix() {
		*clips = transformObjectClips(*clips, local)
	}
	pruneRedundantOuterClips(editorObjectClips(&object), afterCTM, after)
	return object
}

// transformObjectClips 变换裁剪区域，不修改原始裁剪数据
// 入参: clips 裁剪集合, matrix 对象边界坐标中的变换
// 返回: *Clips 变换后的裁剪集合
func transformObjectClips(clips *Clips, matrix Matrix) *Clips {
	result := *clips
	result.Clip = slices.Clone(clips.Clip)
	for i := range result.Clip {
		result.Clip[i].Area = slices.Clone(clips.Clip[i].Area)
		for j := range result.Clip[i].Area {
			area := &result.Clip[i].Area[j]
			area.CTM = matrix.Multiply(NewMatrix(area.CTM)).String()
		}
	}
	return &result
}

// cropImageObject 更新图片副本的裁剪和局部坐标，不修改资源
// 入参: image 图片对象副本, box 页面毫米坐标中的保留范围
// 返回: error 错误信息
func cropImageObject(image *ImageObject, box Box) error {
	full, err := image.ImageBounds()
	if err != nil {
		return err
	}
	if err := validateCreationBox(box); err != nil {
		return err
	}
	if box.X < full.X-1e-9 || box.Y < full.Y-1e-9 || box.X+box.W > full.X+full.W+1e-9 || box.Y+box.H > full.Y+full.H+1e-9 {
		return fmt.Errorf("crop must stay within the image bounds")
	}
	before, _ := ParseBox(image.Boundary)
	matrix := NewMatrix(image.CTM)
	if image.CTM == "" {
		matrix = Matrix{a: before.W, d: before.H}
	}
	if box.X != before.X || box.Y != before.Y {
		x, y := matrix.e+(before.X-box.X), matrix.f+(before.Y-box.Y)
		if !finite(x) {
			x = before.X + matrix.e - box.X
		}
		if !finite(y) {
			y = before.Y + matrix.f - box.Y
		}
		matrix.e, matrix.f = x, y
	}
	if !finite(matrix.e) || !finite(matrix.f) {
		return fmt.Errorf("crop transform exceeds finite range")
	}
	next := *image
	if image.CTM == "" || box.X != before.X || box.Y != before.Y {
		next.CTM = matrix.String()
	}
	next.Boundary, next.Clips = editorBoxString(box), nil
	if box != full {
		path, err := newClipRectPath(Box{W: box.W, H: box.H}, true)
		if err != nil {
			return err
		}
		next.Clips = &Clips{Clip: []Clip{{Area: []ClipArea{{Path: []PathObject{path}}}}}}
	}
	*image = next
	return nil
}

// imageFitBasis 提取图片变换的单位轴方向，保留旋转、镜像和斜切夹角
// 入参: ctm 原始变换，空值使用默认方向
// 返回: Matrix 单位轴矩阵, error 无效或退化变换
func imageFitBasis(ctm string) (Matrix, error) {
	if ctm != "" {
		if _, err := creationNumbers(ctm, 6); err != nil {
			return Matrix{}, err
		}
	}
	m := NewMatrix(ctm)
	x, y := math.Hypot(m.a, m.b), math.Hypot(m.c, m.d)
	if x == 0 || y == 0 || !finite(x) || !finite(y) {
		return Matrix{}, fmt.Errorf("image fitting requires nonzero finite axes")
	}
	m.a, m.b, m.c, m.d = m.a/x, m.b/x, m.c/y, m.d/y
	m.e, m.f = 0, 0
	if _, ok := m.Invert(); !ok {
		return Matrix{}, fmt.Errorf("image fitting requires an invertible transform")
	}
	return m, nil
}

// editorBoxString 使用统一精度序列化创作边界
// 入参: box 矩形范围
// 返回: string 标准Boundary属性值
func editorBoxString(box Box) string {
	return fmt.Sprintf("%s %s %s %s", ofdNumber(box.X), ofdNumber(box.Y), ofdNumber(box.W), ofdNumber(box.H))
}

// transformPagePatternShading 在整页旋转或裁剪时同步变换对象携带的页面坐标系底纹
// 入参: object 图形对象指针, matrix 页面级变换矩阵
// 返回: bool 是否修改了底纹变换
func transformPagePatternShading(object *GraphicObject, matrix Matrix) bool {
	applyColor := func(color *FillColor) bool {
		if color == nil || color.Pattern == nil || !strings.EqualFold(color.Pattern.RelativeTo, "Page") {
			return false
		}
		color.Pattern.CTM = matrix.Multiply(NewMatrix(color.Pattern.CTM)).String()
		return true
	}
	changed := false
	switch object.Type {
	case "PathObject":
		if applyColor(object.PathObject.FillColor) {
			changed = true
		}
		if object.PathObject.StrokeColor != nil && applyColor((*FillColor)(object.PathObject.StrokeColor)) {
			changed = true
		}
	case "TextObject":
		if applyColor(object.TextObject.FillColor) {
			changed = true
		}
		if object.TextObject.StrokeColor != nil && applyColor((*FillColor)(object.TextObject.StrokeColor)) {
			changed = true
		}
	}
	return changed
}

// get 惰性创建并复用绑定当前页面资源作用域的渲染器
// 返回: *Renderer 页面渲染器, error 打开错误
func (s *editorTransformSession) get() (*Renderer, error) {
	if s.renderer != nil {
		return s.renderer, nil
	}
	reader, err := s.editor.reader(nil)
	if err != nil {
		return nil, err
	}
	renderer := s.editor.newRenderer(reader)
	s.reader = reader
	s.renderer = renderer
	s.restore = renderer.bindParsedResources(s.editor.pageScope)
	return renderer, nil
}

// close 释放会话持有的页面资源绑定与临时读取器
func (s *editorTransformSession) close() {
	if s.restore != nil {
		s.restore()
		s.restore = nil
	}
	if s.reader != nil {
		_ = s.reader.Close()
		s.reader = nil
	}
	s.renderer = nil
}

// TransformObjectsMatrix 对同页对象施加可逆页面变换，保留原文、资源与裁剪
// 入参: page 页面索引, ids 对象标识, matrix 页面变换
// 返回: error 错误信息
func (e *Editor) TransformObjectsMatrix(page int, ids []string, matrix Matrix) error {
	if _, ok := matrix.Invert(); !ok {
		return fmt.Errorf("object transform must be finite and invertible")
	}
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil || len(objects) == 0 || matrix == IdentityMatrix() {
		return err
	}
	return e.transformObjectsWithSession(page, objects, func(session *editorTransformSession, object GraphicObject) (GraphicObject, error) {
		return e.transformMatrixWithRenderer(object, matrix, true, "", session)
	})
}

// RotateObject 绕对象可见范围中心旋转
// 入参: page 页面索引, id 对象标识, degrees 顺时针角度
// 返回: error 错误信息
func (e *Editor) RotateObject(page int, id string, degrees int) error {
	return e.RotateObjectsAngle(page, []string{id}, float64(degrees))
}

// RotateObjectAngle 绕对象可见范围中心按任意角度旋转
// 入参: page 页面索引, id 对象标识, degrees 顺时针角度，单位为度
// 返回: error 错误信息
func (e *Editor) RotateObjectAngle(page int, id string, degrees float64) error {
	return e.RotateObjectsAngle(page, []string{id}, degrees)
}

// RotateObjects 绕同页选区的可见范围中心旋转
// 保留相对位置及资源，一次撤销恢复全部
// 必要时将图片转为复合对象，保留原内容及标识
// 入参: page 页面索引, ids 对象标识, degrees 顺时针角度
// 返回: error 错误信息
func (e *Editor) RotateObjects(page int, ids []string, degrees int) error {
	return e.RotateObjectsAngle(page, ids, float64(degrees))
}

// RotateObjectsAngle 绕同页选区的可见范围中心按任意角度旋转
// 保留相对位置及资源，90度整数倍保持零浮点误差，一次撤销恢复全部
// 必要时将图片转为复合对象，保留原内容及标识
// 入参: page 页面索引, ids 对象标识, degrees 顺时针角度，单位为度
// 返回: error 错误信息
func (e *Editor) RotateObjectsAngle(page int, ids []string, degrees float64) error {
	matrix, err := editorRotationAngle(degrees)
	if err != nil {
		return err
	}
	return e.orientObjects(page, ids, matrix)
}

// FlipObject 绕对象可见范围中心镜像
// 入参: page 页面索引, id 对象标识, axis 为horizontal或vertical
// 返回: error 错误信息
func (e *Editor) FlipObject(page int, id, axis string) error {
	return e.FlipObjects(page, []string{id}, axis)
}

// FlipObjects 以同页选区中心镜像，保留资源及绘制顺序，一次撤销恢复全部
// 以对象可见范围计算选区
// 入参: page 页面索引, ids 对象标识, axis 为horizontal或vertical
// 返回: error 错误信息
func (e *Editor) FlipObjects(page int, ids []string, axis string) error {
	matrix, err := editorFlip(axis)
	if err != nil {
		return err
	}
	return e.orientObjects(page, ids, matrix)
}

// ResizeObjects 按选区可见范围计算目标矩形的变换，图片及纯图片资源支持独立宽高，描边遵循OFD变换规则
// 不重排文字或重采样图片，一次撤销恢复全部；基本图形独立调整宽高可使用PathObject.Reshape
// 入参: page 页面索引, ids 对象标识, box 页面毫米坐标中的目标范围
// 返回: error 错误信息
func (e *Editor) ResizeObjects(page int, ids []string, box Box) error {
	defer e.bindPageIndex(page)()
	if err := validateCreationBox(box); err != nil {
		return err
	}
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil || len(objects) == 0 {
		return err
	}
	boxes, err := e.objectBounds(page, objects)
	if err != nil {
		return err
	}
	var before Box
	for _, bounds := range boxes {
		before = unionTextBox(before, bounds)
	}
	if before.W <= 0 || before.H <= 0 {
		return fmt.Errorf("selection has no visible bounds")
	}
	sx, sy := box.W/before.W, box.H/before.H
	uniform := math.Abs(sx-sy) <= 1e-9*math.Max(sx, sy)
	matrix := Matrix{a: sx, d: sy, e: box.X - before.X*sx, f: box.Y - before.Y*sy}
	return e.transformObjectsWithSession(page, objects, func(session *editorTransformSession, object GraphicObject) (GraphicObject, error) {
		if uniform {
			return e.transformObjectWithSession(session, object, matrix.e, matrix.f, sx)
		} else if e.objectStretchable(object, make(map[string]bool)) {
			return e.transformMatrixWithRenderer(object, matrix, true, "", session)
		}
		return GraphicObject{}, fmt.Errorf("nonuniform resizing requires images or image-only groups")
	})
}

// CropImage 按页面毫米坐标重设图片裁剪，保留原始资源及像素，可再次扩大裁剪区域
// 使用ImageObject.ImageBounds返回的范围可还原完整图片；提交一次撤销记录
// 入参: page 页面索引, id 图片对象标识, box 页面毫米坐标中的保留范围
// 返回: error 错误信息
func (e *Editor) CropImage(page int, id string, box Box) error {
	defer e.bindPageIndex(page)()
	object, err := e.Object(page, id)
	if err != nil {
		return err
	}
	if object.Type != "ImageObject" {
		return fmt.Errorf("object %q is not an image", id)
	}
	image := object.ImageObject
	if err := cropImageObject(image, box); err != nil {
		return err
	}
	if object.state != nil {
		object.state.crop = nil
	}
	return e.UpdateObject(page, id, object)
}

// FitImage 按原始像素比例居中适应或填充当前Boundary，保留旋转、镜像及斜切方向
// 保留原始图片，不重采样；重设裁剪，一次撤销恢复原布局
// 入参: page 页面索引, id 图片对象标识, mode 为contain（完整显示）或cover（填满裁剪）
// 返回: error 错误信息
func (e *Editor) FitImage(page int, id, mode string) error {
	defer e.bindPageIndex(page)()
	object, err := e.Object(page, id)
	if err != nil {
		return err
	}
	if object.Type != "ImageObject" {
		return fmt.Errorf("object %q is not an image", id)
	}
	if err := e.fitImage(object.ImageObject, mode); err != nil {
		return err
	}
	if object.state != nil {
		object.state.crop = nil
	}
	return e.UpdateObject(page, id, object)
}

// transformObject 对原有复杂对象仅更新变换，不重建其文字、画刷或其他局部属性
// 入参: object 对象, dx 页面横向位移, dy 页面纵向位移, scale 缩放比例
// 返回: GraphicObject 新对象, error 错误信息
func (e *Editor) transformObject(object GraphicObject, dx, dy, scale float64) (GraphicObject, error) {
	return e.transformObjectWithSession(nil, object, dx, dy, scale)
}

// transformObjectWithSession 在可选共享变换会话内执行对象缩放与平移
// 入参: session 共享变换会话，可为nil, object 对象, dx 页面横向位移, dy 页面纵向位移, scale 缩放比例
// 返回: GraphicObject 新对象, error 错误信息
func (e *Editor) transformObjectWithSession(session *editorTransformSession, object GraphicObject, dx, dy, scale float64) (GraphicObject, error) {
	if scale != 1 {
		matrix := Matrix{a: scale, d: scale, e: dx, f: dy}
		hasShading := false
		hasDrawParam := false
		switch object.Type {
		case "ImageObject":
			if imageTransformNeedsContainer(*object.ImageObject, Matrix{a: scale, d: scale}) {
				return e.transformMatrixWithRenderer(object, matrix, true, "", session)
			}
		case "PathObject":
			hasShading = colorHasLocalShading(object.PathObject.FillColor) || object.PathObject.StrokeColor != nil && colorHasLocalShading((*FillColor)(object.PathObject.StrokeColor))
			hasDrawParam = object.PathObject.DrawParam != ""
		case "TextObject":
			hasShading = colorHasLocalShading(object.TextObject.FillColor) || object.TextObject.StrokeColor != nil && colorHasLocalShading((*FillColor)(object.TextObject.StrokeColor))
			hasDrawParam = object.TextObject.DrawParam != ""
		}
		if hasShading || hasDrawParam {
			return e.transformMatrixWithRenderer(object, matrix, true, "", session)
		}
	}
	if origin := e.objectOrigin(editorObjectID(object)); origin != nil && (!editorXMLSupported(origin.node) || origin.reason != nil) {
		return transformEditorMatrix(object, Matrix{a: scale, d: scale, e: dx, f: dy}), nil
	}
	return transformEditorObject(object, dx, dy, scale)
}

// orientObjects 更新Boundary与CTM，不重排文字或重采样图片
// 入参: page 页面索引, ids 对象标识, matrix 直角旋转或镜像矩阵
// 返回: error 错误信息
func (e *Editor) orientObjects(page int, ids []string, matrix Matrix) error {
	defer e.bindPageIndex(page)()
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil || len(objects) == 0 || matrix == IdentityMatrix() {
		return err
	}
	boxes, err := e.objectBounds(page, objects)
	if err != nil {
		return err
	}
	var box Box
	for _, item := range boxes {
		box = unionTextBox(box, item)
	}
	if box.W <= 0 || box.H <= 0 {
		return fmt.Errorf("selection has no visible bounds")
	}
	x, y := box.X+box.W/2, box.Y+box.H/2
	matrix = TranslationMatrix(x, y).Multiply(matrix).Multiply(TranslationMatrix(-x, -y))
	return e.transformObjectsWithSession(page, objects, func(session *editorTransformSession, object GraphicObject) (GraphicObject, error) {
		return e.transformMatrixWithRenderer(object, matrix, true, "", session)
	})
}

// transformObjects 原子变换对象副本，失败不保留新复合资源及其标识
// 入参: page 页面索引, objects 选区快照, transform 单对象变换
// 返回: error 错误信息
func (e *Editor) transformObjects(page int, objects []GraphicObject, transform func(GraphicObject) (GraphicObject, error)) (err error) {
	return e.transformObjectsWithSession(page, objects, func(_ *editorTransformSession, object GraphicObject) (GraphicObject, error) {
		return transform(object)
	})
}

// transformObjectsWithSession 在单次批量变换中惰性共享读取器与渲染器并原子提交副本
// 入参: page 页面索引, objects 选区快照, transform 单对象变换回调
// 返回: error 错误信息
func (e *Editor) transformObjectsWithSession(page int, objects []GraphicObject, transform func(*editorTransformSession, GraphicObject) (GraphicObject, error)) (err error) {
	defer e.bindPageIndex(page)()
	rollback := e.snapshotResources()
	defer func() {
		if err != nil {
			e.restoreResources(rollback)
		}
	}()
	session := &editorTransformSession{editor: e}
	defer session.close()
	after := make([]GraphicObject, len(objects))
	for i, object := range objects {
		object, err = cloneEditorObject(object)
		if err != nil {
			return err
		}
		after[i], err = transform(session, object)
		if err != nil {
			return err
		}
	}
	return e.updateObjects(page, after, true)
}

// transformMatrix 在需要保留边框、非相似径向渐变或DrawParam继承着色时封装为复合资源后整体变换，其余直接应用紧致矩阵变换
// 入参: object 对象, matrix 页面变换
// 返回: GraphicObject 变换后的对象, error 错误信息
func (e *Editor) transformMatrix(object GraphicObject, matrix Matrix) (GraphicObject, error) {
	return e.transformMatrixWithRenderer(object, matrix, true, "", nil)
}

// transformMatrixWithOrigin 按是否允许查询主页面来源执行对象矩阵变换，模板对象调用时禁用主页面来源查询
// 入参: object 对象, matrix 页面变换, lookupOrigin 是否允许从主页面origins查找原文, layerDrawParam 所在图层绘制参数标识
// 返回: GraphicObject 变换后的对象, error 错误信息
func (e *Editor) transformMatrixWithOrigin(object GraphicObject, matrix Matrix, lookupOrigin bool, layerDrawParam string) (GraphicObject, error) {
	return e.transformMatrixWithRenderer(object, matrix, lookupOrigin, layerDrawParam, nil)
}

// transformMatrixWithRenderer 复用可选共享渲染会话执行对象矩阵变换并在必要时封装复合资源
// 入参: object 对象, matrix 页面变换, lookupOrigin 是否允许从主页面origins查找原文, layerDrawParam 所在图层绘制参数标识, session 共享变换会话，可为nil
// 返回: GraphicObject 变换后的对象, error 错误信息
func (e *Editor) transformMatrixWithRenderer(object GraphicObject, matrix Matrix, lookupOrigin bool, layerDrawParam string, session *editorTransformSession) (GraphicObject, error) {
	pureTranslate := matrix.a == 1 && matrix.b == 0 && matrix.c == 0 && matrix.d == 1
	var unitExtent Box
	if object.Type == "CompositeObject" {
		if resource, err := e.compositeDefinition(object.CompositeObject.ResourceID); err == nil && resource.unit != nil && resource.unit.Width > 0 && resource.unit.Height > 0 {
			unitExtent = Box{W: resource.unit.Width, H: resource.unit.Height}
		}
		intrinsic, clipped, needsClipContainer := objectIntrinsicBounds(object, matrix, nil, "", unitExtent)
		if !needsClipContainer {
			return transformEditorMatrixResolved(object, matrix, intrinsic, true, clipped), nil
		}
	}
	needCheckDrawParam := (object.Type == "PathObject" && object.PathObject.DrawParam != "" || object.Type == "TextObject" && object.TextObject.DrawParam != "") && !pureTranslate
	needRenderer := needCheckDrawParam || !matrixAxisAligned(matrix) || objectNeedsContainerTransform(object, matrix, nil)
	if object.Type != "CompositeObject" && !needRenderer {
		return transformEditorMatrix(object, matrix), nil
	}
	if session == nil {
		localSession := &editorTransformSession{editor: e}
		defer localSession.close()
		session = localSession
	}
	renderer, err := session.get()
	if err != nil {
		return GraphicObject{}, err
	}
	var origin *editorObjectOrigin
	if lookupOrigin {
		origin = e.objectOrigin(editorObjectID(object))
		if layerDrawParam == "" {
			layerDrawParam = e.objectLayerDrawParam(editorObjectID(object), origin)
		}
	}
	intrinsic, clipped, needsClipContainer := objectIntrinsicBounds(object, matrix, renderer, layerDrawParam, unitExtent)
	if !needsClipContainer && !objectNeedsContainerTransform(object, matrix, renderer) {
		return transformEditorMatrixResolved(object, matrix, intrinsic, true, clipped), nil
	}
	return e.transformObjectResource(object, matrix, origin, renderer, layerDrawParam)
}

// objectLayerDrawParam 查找页面对象所属图层的绘制参数标识，优先读取已加载页面再回退原文父图层
// 入参: id 对象标识, origin 原文来源
// 返回: string 图层绘制参数标识
func (e *Editor) objectLayerDrawParam(id string, origin *editorObjectOrigin) string {
	if id != "" {
		for i := range e.pages {
			if isUnloadedSourcePagePtr(&e.pages[i]) {
				continue
			}
			if pos, ok := e.objectPositions(&e.pages[i])[id]; ok && pos.layer >= 0 && pos.layer < len(e.pages[i].Content.Layer) {
				return e.pages[i].Content.Layer[pos.layer].DrawParam
			}
		}
	}
	if origin != nil && origin.node != nil {
		for parent := origin.node.parent; parent != nil; parent = parent.parent {
			if parent.name.Local == "Layer" {
				return parent.attr("DrawParam")
			}
		}
	}
	return ""
}

// objectStretchable 允许图片及纯图片资源独立调整宽高
// 入参: object 对象, visiting 当前资源链
// 返回: bool 是否支持独立宽高
func (e *Editor) objectStretchable(object GraphicObject, visiting map[string]bool) bool {
	if object.Type != "ImageObject" && (object.Type != "CompositeObject" || object.CompositeObject.ResourceID == "") {
		return false
	}
	return e.objectImagesOnly(object, visiting)
}

// objectImagesOnly 检查资源链中是否只有图片，保留原边框与裁剪语义
// 入参: object 对象, visiting 当前资源链
// 返回: bool 是否只包含图片
func (e *Editor) objectImagesOnly(object GraphicObject, visiting map[string]bool) bool {
	if object.Type == "ImageObject" {
		return true
	}
	if object.Type != "CompositeObject" {
		return false
	}
	id := object.CompositeObject.ResourceID
	if id == "" || visiting[id] {
		return false
	}
	visiting[id] = true
	defer delete(visiting, id)
	resource, err := e.compositeDefinition(id)
	if err != nil || resource.unit == nil || len(resource.unit.Objects) == 0 {
		return false
	}
	for _, child := range resource.unit.Objects {
		if !e.objectImagesOnly(child, visiting) {
			return false
		}
	}
	return true
}

// transformObjectResource 将需整体着色或带边框的对象封装为复合资源，透传图层线宽并保留段落排版状态
// 入参: object 基本对象, matrix 变换, origin 原文来源，可为空, renderer 资源度量器, layerDrawParam 所在图层或容器绘制参数
// 返回: GraphicObject 变换结果, error 错误信息
func (e *Editor) transformObjectResource(object GraphicObject, matrix Matrix, origin *editorObjectOrigin, renderer *Renderer, layerDrawParam string) (GraphicObject, error) {
	if err := e.prepareSourceIDs(); err != nil {
		return GraphicObject{}, err
	}
	rawBoundary, _ := editorGeometry(object)
	box, err := objectBox(rawBoundary)
	if err != nil {
		return GraphicObject{}, err
	}
	probe := cloneEditorData(object)
	switch probe.Type {
	case "ImageObject":
		probe.ImageObject.Visible, probe.ImageObject.Alpha = nil, nil
	case "PathObject":
		probe.PathObject.Visible, probe.PathObject.Alpha = nil, nil
	case "TextObject":
		probe.TextObject.Visible, probe.TextObject.Alpha = nil, nil
	case "CompositeObject":
		probe.CompositeObject.Visible, probe.CompositeObject.Alpha = nil, nil
	}
	visible, err := renderer.ObjectBounds(probe, layerDrawParam)
	if err != nil {
		return GraphicObject{}, err
	}
	extent := unionTextBox(box, visible)
	if err := validateCreationBox(extent); err != nil {
		return GraphicObject{}, err
	}
	child := cloneEditorData(object)
	origID := editorObjectID(object)
	childID, err := e.nextID()
	if err != nil {
		return GraphicObject{}, err
	}
	shifted := editorBoxString(Box{X: box.X - extent.X, Y: box.Y - extent.Y, W: box.W, H: box.H})
	var liftedVisible *bool
	var liftedAlpha *int
	switch child.Type {
	case "ImageObject":
		liftedVisible, liftedAlpha = child.ImageObject.Visible, child.ImageObject.Alpha
		child.ImageObject.ID, child.ImageObject.Boundary, child.ImageObject.Visible, child.ImageObject.Alpha = childID, shifted, nil, nil
	case "PathObject":
		liftedVisible, liftedAlpha = child.PathObject.Visible, child.PathObject.Alpha
		child.PathObject.ID, child.PathObject.Boundary, child.PathObject.Visible, child.PathObject.Alpha = childID, shifted, nil, nil
	case "TextObject":
		liftedVisible, liftedAlpha = child.TextObject.Visible, child.TextObject.Alpha
		child.TextObject.ID, child.TextObject.Boundary, child.TextObject.Visible, child.TextObject.Alpha = childID, shifted, nil, nil
	case "CompositeObject":
		liftedVisible, liftedAlpha = child.CompositeObject.Visible, child.CompositeObject.Alpha
		child.CompositeObject.ID, child.CompositeObject.Boundary, child.CompositeObject.Visible, child.CompositeObject.Alpha = childID, shifted, nil, nil
	}
	var data []byte
	if origin == nil {
		data, err = editorObjectXML(child)
	} else {
		data, err = editorXMLObject(origin.data, origin.node, origin.object, child)
		if err == nil {
			data, err = editorXMLStandalone(data, origin.node)
		}
	}
	if err != nil {
		return GraphicObject{}, err
	}
	content, err := editorXMLContainer("Content", nil, data)
	if err != nil {
		return GraphicObject{}, err
	}
	id, err := e.nextID()
	if err != nil {
		return GraphicObject{}, err
	}
	attrs := ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: id}, {Name: xml.Name{Local: "Width"}, Value: ofdNumber(extent.W)}, {Name: xml.Name{Local: "Height"}, Value: ofdNumber(extent.H)}}
	data, err = editorXMLContainer("CompositeGraphicUnit", attrs, bytes.TrimPrefix(content, []byte(xml.Header)))
	if err != nil {
		return GraphicObject{}, err
	}
	data, err = editorXMLContainer("CompositeGraphicUnits", nil, bytes.TrimPrefix(data, []byte(xml.Header)))
	if err != nil {
		return GraphicObject{}, err
	}
	data, err = editorXMLContainer("Res", ofdAttrs{{Name: xml.Name{Local: "BaseLoc"}, Value: "."}}, bytes.TrimPrefix(data, []byte(xml.Header)))
	if err != nil {
		return GraphicObject{}, err
	}
	resource, err := e.compositeResource(id, data)
	if err != nil {
		return GraphicObject{}, err
	}
	state := object.compositeState()
	if object.Type == "TextObject" && object.TextObject.layout != nil && !textLayoutPtrEqual(state.layout, object.TextObject.layout) {
		state.layout = cloneEditorData(object.TextObject.layout)
		if originPt, originErr := e.textLayoutOrigin(*object.TextObject); originErr == nil {
			state.origin = originPt
		} else if len(object.TextObject.TextCode) > 0 {
			y, _ := strconv.ParseFloat(object.TextObject.TextCode[0].Y, 64)
			state.origin = [2]float64{0, y}
		}
	}
	resource.states = map[string]editorCompositeState{childID: state}
	if object.Type == "CompositeObject" && object.CompositeObject != nil && len(object.CompositeObject.states) != 0 {
		for k, v := range object.CompositeObject.states {
			copied := v
			if v.layout != nil {
				layout := *v.layout
				copied.layout = &layout
			}
			if v.crop != nil {
				crop := *v.crop
				crop.indexes = slices.Clone(v.crop.indexes)
				copied.crop = &crop
			}
			if k == origID && origID != "" {
				if state == (editorCompositeState{}) {
					resource.states[childID] = copied
				}
				continue
			}
			resource.states[k] = copied
		}
	}
	e.resources = append(e.resources, resource)
	object = GraphicObject{Type: "CompositeObject", CompositeObject: &CompositeObject{ID: origID, ResourceID: id, Boundary: editorBoxString(extent), Visible: liftedVisible, Alpha: liftedAlpha}}
	return transformEditorMatrixWithExtent(object, matrix, Box{W: extent.W, H: extent.H}), nil
}

// fitImage 按原像素比例和轴方向布局，适应使用变换后边界，填充使用逆变换后的框范围
// 入参: obj 图片对象副本, mode 为contain或cover
// 返回: error 错误信息
func (e *Editor) fitImage(obj *ImageObject, mode string) error {
	if mode != "contain" && mode != "cover" {
		return fmt.Errorf("invalid image fit %q", mode)
	}
	box, err := creationBox(obj.Boundary)
	if err != nil {
		return err
	}
	m, err := imageFitBasis(obj.CTM)
	if err != nil {
		return err
	}
	size, err := e.editorImage(obj.ResourceID)
	if err != nil {
		return err
	}
	w, h := float64(size.X), float64(size.Y)
	m.a, m.b, m.c, m.d = m.a*w, m.b*w, m.c*h, m.d*h
	full := m.TransformBox(Box{W: 1, H: 1})
	scale := math.Min(box.W/full.W, box.H/full.H)
	if mode == "cover" {
		inverse, _ := m.Invert()
		frame := inverse.TransformBox(Box{W: box.W, H: box.H})
		scale = math.Max(frame.W, frame.H)
	}
	m.a, m.b, m.c, m.d = m.a*scale, m.b*scale, m.c*scale, m.d*scale
	full = m.TransformBox(Box{W: 1, H: 1})
	m.e, m.f = (box.W-full.W)/2-full.X, (box.H-full.H)/2-full.Y
	values, original := m.Values(), NewMatrix(obj.CTM).Values()
	for _, value := range values {
		if !finite(value) {
			return fmt.Errorf("image fit exceeds finite range")
		}
	}
	if obj.CTM == "" || !slices.EqualFunc(values[:], original[:], func(a, b float64) bool {
		return math.Abs(a-b) <= 1e-12*max(box.W, box.H, math.Abs(a), math.Abs(b))
	}) {
		obj.CTM = m.String()
	}
	obj.Clips = nil
	if mode == "cover" {
		return cropImageObject(obj, box)
	}
	return nil
}

// ImageBounds 返回完整图片经Boundary位移及CTM变换后的轴对齐边界，不应用裁剪或父级变换
// 返回: Box 所在坐标系中的完整图片边界, error 错误信息
func (obj ImageObject) ImageBounds() (Box, error) {
	box, err := creationBox(obj.Boundary)
	if err != nil {
		return Box{}, err
	}
	if obj.CTM == "" {
		return box, nil
	}
	values, err := creationNumbers(obj.CTM, 6)
	if err != nil {
		return Box{}, err
	}
	box = TranslationMatrix(box.X, box.Y).Multiply(MatrixFromValues([6]float64(values))).TransformBox(Box{W: 1, H: 1})
	if !finite(box.X) || !finite(box.Y) || !finite(box.W) || !finite(box.H) || !finite(box.X+box.W) || !finite(box.Y+box.H) {
		return Box{}, fmt.Errorf("image bounds exceed finite range")
	}
	return box, nil
}

// TextFrame 将对象Boundary逆变换到本地坐标并返回轴对齐边界
// 直角旋转与翻转不改变本地段落宽度
// 返回: Box 对象本地坐标中的边界, error 错误信息
func (obj TextObject) TextFrame() (Box, error) {
	box, err := creationBox(obj.Boundary)
	if err != nil {
		return Box{}, err
	}
	if obj.CTM != "" {
		if _, err := creationNumbers(obj.CTM, 6); err != nil {
			return Box{}, err
		}
	}
	m, ok := NewMatrix(obj.CTM).Invert()
	if !ok {
		return Box{}, fmt.Errorf("text transform is not invertible")
	}
	frame := m.TransformBox(Box{W: box.W, H: box.H})
	if !finite(frame.X) || !finite(frame.Y) || !finite(frame.W) || !finite(frame.H) || frame.W <= 0 || frame.H <= 0 {
		return Box{}, fmt.Errorf("text frame exceeds finite range")
	}
	return frame, nil
}

// ResizeTextFrame 调整文字本地坐标的左侧偏移及宽度，保留页面方向；重新排版后通过UpdateObject提交
// 支持轴向缩放、直角旋转与镜像，不支持斜切或其他角度旋转
// 入参: offset 本地左侧位移, width 新的本地排版宽度，单位为毫米
// 返回: TextObject 调整后的文字对象, error 错误信息
func (obj TextObject) ResizeTextFrame(offset, width float64) (TextObject, error) {
	frame, err := obj.TextFrame()
	if err != nil {
		return TextObject{}, err
	}
	if !matrixAxisAligned(NewMatrix(obj.CTM)) {
		return TextObject{}, fmt.Errorf("text frame resizing requires an axis-aligned transform")
	}
	if !finite(offset) || !finite(width) || width <= 0 {
		return TextObject{}, fmt.Errorf("text frame requires a finite offset and a positive width")
	}
	boundary, _ := ParseBox(obj.Boundary)
	m := TranslationMatrix(boundary.X, boundary.Y).Multiply(NewMatrix(obj.CTM))
	frame.X += offset
	frame.W = width
	box := m.TransformBox(frame)
	if !finite(box.X) || !finite(box.Y) || !finite(box.W) || !finite(box.H) || box.W <= 0 || box.H <= 0 {
		return TextObject{}, fmt.Errorf("resized text frame exceeds finite range")
	}
	obj.CTM = TranslationMatrix(-box.X, -box.Y).Multiply(m).Multiply(TranslationMatrix(offset, 0)).String()
	if _, err := creationNumbers(obj.CTM, 6); err != nil {
		return TextObject{}, err
	}
	obj.Boundary = editorBoxString(box)
	return obj, nil
}
