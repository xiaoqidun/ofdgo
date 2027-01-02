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
	"fmt"
	"math"
	"strings"
)

// 基本图形标识，用于创建线条和框体矢量图形
const (
	ShapeLine             ShapeKind = "line"
	ShapeArrow            ShapeKind = "arrow"
	ShapeDoubleArrow      ShapeKind = "double-arrow"
	ShapeRectangle        ShapeKind = "rectangle"
	ShapeRoundedRectangle ShapeKind = "rounded-rectangle"
	ShapeEllipse          ShapeKind = "ellipse"
	ShapeTriangle         ShapeKind = "triangle"
	ShapeDiamond          ShapeKind = "diamond"
	ShapeHexagon          ShapeKind = "hexagon"
	ShapeStar             ShapeKind = "star"
	ShapeCallout          ShapeKind = "callout"
	ShapeCheck            ShapeKind = "check"
	ShapeCross            ShapeKind = "cross"
	ShapeCheckbox         ShapeKind = "checkbox"
	ShapeCrossbox         ShapeKind = "crossbox"
)

// starUnitPoints 归一化至单位矩形的标准五角星顶点坐标
var starUnitPoints = initStarUnitPoints()

// ShapeKind 基本图形类型
type ShapeKind string

// InkPoint 手写采样点，X和Y为毫米，Pressure为0到1的压力
type InkPoint struct {
	X        float64
	Y        float64
	Pressure float64
}

// initStarUnitPoints 计算顶点正朝上的单位五角星十顶点坐标
// 返回: [10]Point 归一化到[0,1]x[0,1]的顶点坐标
func initStarUnitPoints() [10]Point {
	var raw [10]Point
	for i := range 6 {
		angle := float64(i) * math.Pi / 5
		radius := 1.0
		if i%2 == 1 {
			radius = 0.382
		}
		x, y := math.Sin(angle)*radius, -math.Cos(angle)*radius
		if i == 0 || i == 5 {
			x = 0
		}
		raw[i] = Point{X: x, Y: y}
	}
	for i := 6; i < 10; i++ {
		mirror := raw[10-i]
		raw[i] = Point{X: -mirror.X, Y: mirror.Y}
	}
	minX, maxX := raw[8].X, raw[2].X
	minY, maxY := raw[0].Y, raw[4].Y
	var unit [10]Point
	for i, pt := range raw {
		unit[i] = Point{X: (pt.X - minX) / (maxX - minX), Y: (pt.Y - minY) / (maxY - minY)}
	}
	return unit
}

// roundedRectPath 生成指定圆角半径的标准圆角矩形路径
// 入参: w 宽度, h 高度, r 圆角半径
// 返回: string OFD紧缩路径数据
func roundedRectPath(w, h, r float64) string {
	rs, ws, hs, wr, hr := ofdNumber(r), ofdNumber(w), ofdNumber(h), ofdNumber(w-r), ofdNumber(h-r)
	return "M " + rs + " 0 L " + wr + " 0 A " + rs + " " + rs + " 0 0 1 " + ws + " " + rs +
		" L " + ws + " " + hr + " A " + rs + " " + rs + " 0 0 1 " + wr + " " + hs +
		" L " + rs + " " + hs + " A " + rs + " " + rs + " 0 0 1 0 " + hr +
		" L 0 " + rs + " A " + rs + " " + rs + " 0 0 1 " + rs + " 0 C"
}

// starPath 生成撑满指定宽高的五角星路径
// 入参: w 宽度, h 高度
// 返回: string OFD紧缩路径数据
func starPath(w, h float64) string {
	var data strings.Builder
	for i, pt := range starUnitPoints {
		if i == 0 {
			data.WriteString("M ")
		} else {
			data.WriteString(" L ")
		}
		data.WriteString(ofdNumber(pt.X * w))
		data.WriteByte(' ')
		data.WriteString(ofdNumber(pt.Y * h))
	}
	data.WriteString(" C")
	return data.String()
}

// newShapeGeometry 构造基本图形的原始紧缩路径与紧贴几何范围，不扩展描边边界
// 入参: kind 图形类型, box 图形范围；直线从(X,Y)到(X+W,Y+H)，W、H可为负或零
// 返回: PathObject 路径对象, error 错误信息
func newShapeGeometry(kind ShapeKind, box Box) (PathObject, error) {
	if !finite(box.X) || !finite(box.Y) || !finite(box.W) || !finite(box.H) || !finite(box.X+box.W) || !finite(box.Y+box.H) {
		return PathObject{}, fmt.Errorf("shape coordinates must be finite")
	}
	object := PathObject{LineWidth: defaultPathLineWidth}
	switch {
	case kind.IsLine():
		if box.W == 0 && box.H == 0 {
			return PathObject{}, fmt.Errorf("line endpoints must differ")
		}
		points := []Point{{}, {X: box.W, Y: box.H}}
		if kind != ShapeLine {
			length := math.Hypot(box.W, box.H)
			head := math.Min(4, length/3)
			x, y := box.W/length*head, box.H/length*head
			points = append(points, Point{X: box.W - x - y*0.45, Y: box.H - y + x*0.45}, Point{X: box.W, Y: box.H}, Point{X: box.W - x + y*0.45, Y: box.H - y - x*0.45})
			if kind == ShapeDoubleArrow {
				points = append(points, Point{X: x - y*0.45, Y: y + x*0.45}, Point{}, Point{X: x + y*0.45, Y: y - x*0.45})
			}
		}
		left, top, right, bottom := 0.0, 0.0, 0.0, 0.0
		for _, point := range points {
			left, top, right, bottom = math.Min(left, point.X), math.Min(top, point.Y), math.Max(right, point.X), math.Max(bottom, point.Y)
		}
		left, top, right, bottom = left-defaultPathLineWidth/2, top-defaultPathLineWidth/2, right+defaultPathLineWidth/2, bottom+defaultPathLineWidth/2
		var data strings.Builder
		for i, point := range points {
			command := "L"
			if i == 0 || i == 2 || i == 5 {
				command = "M"
			}
			if i > 0 {
				data.WriteByte(' ')
			}
			data.WriteString(command)
			data.WriteByte(' ')
			data.WriteString(ofdNumber(point.X - left))
			data.WriteByte(' ')
			data.WriteString(ofdNumber(point.Y - top))
		}
		object.AbbreviatedData = data.String()
		box = Box{X: box.X + left, Y: box.Y + top, W: right - left, H: bottom - top}
	case kind.IsFramed():
		if box.W <= 0 || box.H <= 0 {
			return PathObject{}, fmt.Errorf("shape dimensions must be positive")
		}
		w, h := ofdNumber(box.W), ofdNumber(box.H)
		switch kind {
		case ShapeRectangle:
			object.AbbreviatedData = "M 0 0 L " + w + " 0 L " + w + " " + h + " L 0 " + h + " C"
		case ShapeRoundedRectangle:
			object.AbbreviatedData = roundedRectPath(box.W, box.H, math.Min(box.W, box.H)*0.2)
		case ShapeEllipse:
			rx, ry := ofdNumber(box.W/2), ofdNumber(box.H/2)
			object.AbbreviatedData = "M 0 " + ry + " A " + rx + " " + ry + " 0 0 1 " + w + " " + ry + " A " + rx + " " + ry + " 0 0 1 0 " + ry + " C"
		case ShapeTriangle:
			object.AbbreviatedData = "M " + ofdNumber(box.W/2) + " 0 L " + w + " " + h + " L 0 " + h + " C"
		case ShapeDiamond:
			hw, hh := ofdNumber(box.W/2), ofdNumber(box.H/2)
			object.AbbreviatedData = "M " + hw + " 0 L " + w + " " + hh + " L " + hw + " " + h + " L 0 " + hh + " C"
		case ShapeHexagon:
			w1, w3, hh := ofdNumber(box.W*0.25), ofdNumber(box.W*0.75), ofdNumber(box.H*0.5)
			object.AbbreviatedData = "M " + w1 + " 0 L " + w3 + " 0 L " + w + " " + hh + " L " + w3 + " " + h + " L " + w1 + " " + h + " L 0 " + hh + " C"
		case ShapeStar:
			object.AbbreviatedData = starPath(box.W, box.H)
		case ShapeCallout:
			y := ofdNumber(box.H * 0.78)
			object.AbbreviatedData = "M 0 0 L " + w + " 0 L " + w + " " + y + " L " + ofdNumber(box.W*0.42) + " " + y + " L " + ofdNumber(box.W*0.20) + " " + h + " L " + ofdNumber(box.W*0.24) + " " + y + " L 0 " + y + " C"
		case ShapeCheck:
			object.AbbreviatedData = "M " + ofdNumber(box.W*0.12) + " " + ofdNumber(box.H*0.54) + " L " + ofdNumber(box.W*0.38) + " " + ofdNumber(box.H*0.82) + " L " + ofdNumber(box.W*0.88) + " " + ofdNumber(box.H*0.18)
		case ShapeCross:
			x1, x2, y1, y2 := ofdNumber(box.W*0.15), ofdNumber(box.W*0.85), ofdNumber(box.H*0.15), ofdNumber(box.H*0.85)
			object.AbbreviatedData = "M " + x1 + " " + y1 + " L " + x2 + " " + y2 + " M " + x2 + " " + y1 + " L " + x1 + " " + y2
		case ShapeCheckbox:
			object.AbbreviatedData = roundedRectPath(box.W, box.H, math.Min(box.W, box.H)*0.14) + " M " + ofdNumber(box.W*0.20) + " " + ofdNumber(box.H*0.52) + " L " + ofdNumber(box.W*0.42) + " " + ofdNumber(box.H*0.76) + " L " + ofdNumber(box.W*0.82) + " " + ofdNumber(box.H*0.26)
		case ShapeCrossbox:
			x1, x2, y1, y2 := ofdNumber(box.W*0.25), ofdNumber(box.W*0.75), ofdNumber(box.H*0.25), ofdNumber(box.H*0.75)
			object.AbbreviatedData = roundedRectPath(box.W, box.H, math.Min(box.W, box.H)*0.14) + " M " + x1 + " " + y1 + " L " + x2 + " " + y2 + " M " + x2 + " " + y1 + " L " + x1 + " " + y2
		}
	default:
		return PathObject{}, fmt.Errorf("unsupported shape %q", kind)
	}
	object.Boundary = editorBoxString(box)
	return object, nil
}

// newClipRectPath 创建无描边且Boundary紧贴几何的矩形路径，用于裁剪区域和交互热区
// 入参: box 矩形范围, fill 是否填充
// 返回: PathObject 矩形路径, error 错误信息
func newClipRectPath(box Box, fill bool) (PathObject, error) {
	object, err := newShapeGeometry(ShapeRectangle, box)
	if err != nil {
		return PathObject{}, err
	}
	stroke := false
	object.Fill, object.Stroke = &fill, &stroke
	return object, nil
}

// NewShape 创建使用标准紧缩路径的图形，默认黑色描边、不填充
// Boundary自动包含完整描边轮廓并通过CTM保持几何定位，可配合StylePath调整样式后写入
// 水平、垂直直线使用正尺寸边界，路径端点不变
// 入参: kind 图形类型, box 图形范围；直线从(X,Y)到(X+W,Y+H)，W、H可为负或零
// 返回: PathObject 路径对象, error 错误信息
func NewShape(kind ShapeKind, box Box) (PathObject, error) {
	object, err := newShapeGeometry(kind, box)
	if err != nil {
		return PathObject{}, err
	}
	fitShapeBoundary(&object)
	return object, nil
}

// sameShapePath 比较基本路径的命令与数值，忽略数值格式差异
// 入参: a 第一个路径词元, b 第二个路径词元
// 返回: bool 是否相同
func sameShapePath(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i, token := range a {
		if token == b[i] {
			continue
		}
		x, okX := parseOFDFloat(token)
		y, okY := parseOFDFloat(b[i])
		if !okX || !okY || math.Abs(x-y) > 1e-10*math.Max(1, math.Max(math.Abs(x), math.Abs(y))) {
			return false
		}
	}
	return true
}

// compensateReshapeOrigin 在路径重塑导致Boundary原点偏移时同步补偿非随CTM裁剪及局部对象着色
// 入参: p 重塑后的路径对象指针, before 重塑前Boundary, after 重塑后Boundary
func compensateReshapeOrigin(p *PathObject, before, after Box) {
	dx, dy := before.X-after.X, before.Y-after.Y
	if math.Abs(dx) <= 1e-9 && math.Abs(dy) <= 1e-9 {
		return
	}
	shift := TranslationMatrix(dx, dy)
	transformColorShading(p.FillColor, shift)
	if p.StrokeColor != nil {
		transformColorShading((*FillColor)(p.StrokeColor), shift)
	}
	if p.Clips != nil && !p.Clips.usesObjectMatrix() {
		p.Clips = transformObjectClips(p.Clips, shift)
	}
}

// fitShapeBoundaryGeometry 根据当前描边属性重算未被原Boundary裁切的基本图形的Boundary与CTM，不补偿裁剪和着色原点
// 入参: p 路径对象指针, before 当前Boundary
// 返回: Box 新Boundary, bool 是否发生变化
func fitShapeBoundaryGeometry(p *PathObject, before Box) (Box, bool) {
	if p == nil || before.W <= 0 || before.H <= 0 {
		return before, false
	}
	kind, _ := p.Shape()
	var frameBox Box
	if kind == "" {
		kind, frameBox, _ = p.ShapeFrame()
	} else if kind.IsFramed() {
		_, frameBox, _ = p.ShapeFrame()
	}
	if kind == "" {
		return before, false
	}
	beforeCTM := NewMatrix(p.CTM)
	raw, err := ParseGeometryPath(p.AbbreviatedData)
	if err != nil || len(raw) == 0 {
		return before, false
	}
	rawBox, err := raw.Bounds()
	if err != nil {
		return before, false
	}
	mappedPath, err := raw.Transform(beforeCTM)
	if err != nil {
		return before, false
	}
	mappedBox, err := mappedPath.Bounds()
	if err != nil {
		return before, false
	}
	eps := math.Max(1e-3, 1e-4*math.Max(before.W, before.H))
	if mappedBox.X < -eps || mappedBox.Y < -eps || mappedBox.X+mappedBox.W > before.W+eps || mappedBox.Y+mappedBox.H > before.H+eps {
		return before, false
	}
	fullMatrix := TranslationMatrix(before.X, before.Y).Multiply(beforeCTM)
	targetPath, err := raw.Transform(fullMatrix)
	if err != nil {
		return before, false
	}
	targetBox, err := targetPath.Bounds()
	if err != nil {
		return before, false
	}
	if kind.IsFramed() && frameBox.W > 0 && frameBox.H > 0 {
		targetBox = unionTextBox(targetBox, fullMatrix.TransformBox(frameBox))
	}
	if opts, hasStroke := pathStrokeOptions(p, beforeCTM, nil, ""); hasStroke {
		strokeOpts := opts
		strokeOpts.Tolerance = math.Max(0.005, strokeOpts.Width*1e-3)
		var strokeBounds Box
		hasExact := false
		if outline, sErr := raw.Stroke(strokeOpts); sErr == nil && len(outline) > 0 {
			if mappedOutline, tErr := outline.Transform(fullMatrix); tErr == nil {
				if exact, bErr := mappedOutline.Bounds(); bErr == nil && exact.W > 0 && exact.H > 0 {
					strokeBounds = exact
					hasExact = true
				}
			}
		}
		if !hasExact {
			pad := opts.Width * 0.5
			if strings.EqualFold(opts.Cap, "Square") {
				pad = math.Max(pad, opts.Width*0.5*math.Sqrt2)
			}
			if (opts.Join == "" || strings.EqualFold(opts.Join, "Miter")) && pathHasJoin(raw) {
				ml := opts.MiterLimit
				if !opts.MiterLimitSet && ml <= 0 {
					ml = defaultMiterLimit
				}
				if finite(ml) && ml > 1 {
					pad = math.Max(pad, opts.Width*0.5*ml)
				}
			}
			strokeBounds = fullMatrix.TransformBox(Box{X: rawBox.X - pad, Y: rawBox.Y - pad, W: rawBox.W + 2*pad, H: rawBox.H + 2*pad})
		}
		margin := math.Max(1e-4, opts.Width*editorStrokeScale(p.CTM)*1e-3)
		strokeBounds = Box{X: strokeBounds.X - margin, Y: strokeBounds.Y - margin, W: strokeBounds.W + 2*margin, H: strokeBounds.H + 2*margin}
		targetBox = unionTextBox(targetBox, strokeBounds)
	}
	if !finite(targetBox.X) || !finite(targetBox.Y) || !finite(targetBox.W) || !finite(targetBox.H) || targetBox.W <= 0 || targetBox.H <= 0 {
		return before, false
	}
	if math.Abs(targetBox.X-before.X) <= 1e-9 && math.Abs(targetBox.Y-before.Y) <= 1e-9 && math.Abs(targetBox.W-before.W) <= 1e-9 && math.Abs(targetBox.H-before.H) <= 1e-9 {
		return before, false
	}
	nextCTM := TranslationMatrix(-targetBox.X, -targetBox.Y).Multiply(fullMatrix)
	p.Boundary = editorBoxString(targetBox)
	if nextCTM == IdentityMatrix() {
		p.CTM = ""
	} else {
		p.CTM = nextCTM.String()
	}
	return targetBox, true
}

// fitShapeBoundary 调整未被原Boundary裁切的基本图形的Boundary与CTM以完整包裹描边，并同步补偿裁剪和着色原点
// 入参: p 路径对象指针
func fitShapeBoundary(p *PathObject) {
	if p == nil {
		return
	}
	before, err := ParseBox(p.Boundary)
	if err != nil {
		return
	}
	if after, changed := fitShapeBoundaryGeometry(p, before); changed {
		compensateReshapeOrigin(p, before, after)
	}
}

// NewInk 将采样点转为标准矢量路径，等宽笔保留中心线，压感笔使用一次填充的连续轮廓
// 不推测笔压、不修改输入；单点生成圆点，页面外路径由页面边界裁切
// 入参: points 采样点, width 等宽线宽或压感最大线宽，单位毫米, pressure 是否使用压力
// 返回: PathObject 黑色笔迹，可修改颜色和透明度后插入页面或注解, error 错误信息
func NewInk(points []InkPoint, width float64, pressure bool) (PathObject, error) {
	if len(points) == 0 || !finite(width) || width <= 0 {
		return PathObject{}, fmt.Errorf("ink requires points and a positive finite width")
	}
	var path GeometryPath
	stationary := true
	x0, y0, x1, y1 := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for i, point := range points {
		if !finite(point.X) || !finite(point.Y) || !finite(point.Pressure) || point.Pressure < 0 || point.Pressure > 1 {
			return PathObject{}, fmt.Errorf("invalid ink point %d", i)
		}
		stationary = stationary && point.X == points[0].X && point.Y == points[0].Y
		radius := 0.0
		if pressure {
			radius = width * point.Pressure / 2
		}
		x0, y0 = math.Min(x0, point.X-radius), math.Min(y0, point.Y-radius)
		x1, y1 = math.Max(x1, point.X+radius), math.Max(y1, point.Y+radius)
		if !pressure {
			verb := GeometryLine
			if i == 0 {
				verb = GeometryMove
			}
			path = append(path, GeometrySegment{Verb: verb, End: Point{X: point.X, Y: point.Y}})
			continue
		}
		if radius > 0 {
			path = append(path, inkCircle(point.X, point.Y, radius)...)
		}
		if i == 0 {
			continue
		}
		previous := points[i-1]
		r := width * previous.Pressure / 2
		dx, dy := point.X-previous.X, point.Y-previous.Y
		length := math.Hypot(dx, dy)
		if radius == 0 && r == 0 || length <= math.Abs(radius-r) {
			continue
		}
		x, y := dx/length, dy/length
		a := (r - radius) / length
		b := math.Sqrt(1 - a*a)
		nx, ny, mx, my := a*x-b*y, a*y+b*x, a*x+b*y, a*y-b*x
		start := Point{X: previous.X + r*mx, Y: previous.Y + r*my}
		path = append(path,
			GeometrySegment{Verb: GeometryMove, End: start},
			GeometrySegment{Verb: GeometryLine, End: Point{X: point.X + radius*mx, Y: point.Y + radius*my}},
			GeometrySegment{Verb: GeometryLine, End: Point{X: point.X + radius*nx, Y: point.Y + radius*ny}},
			GeometrySegment{Verb: GeometryLine, End: Point{X: previous.X + r*nx, Y: previous.Y + r*ny}},
			GeometrySegment{Verb: GeometryClose, End: start})
	}
	filled := pressure || stationary
	if !pressure && stationary {
		path = inkCircle(points[0].X, points[0].Y, width/2)
		x0, y0, x1, y1 = x0-width/2, y0-width/2, x1+width/2, y1+width/2
	}
	if len(path) == 0 {
		return PathObject{}, fmt.Errorf("ink has no visible stroke")
	}
	padding := width / 2
	boundary := Box{X: x0 - padding, Y: y0 - padding, W: math.Max(x1-x0, width) + width, H: math.Max(y1-y0, width) + width}
	for i := range path {
		path[i].End.X -= boundary.X
		path[i].End.Y -= boundary.Y
	}
	data, err := path.OFD()
	if err != nil {
		return PathObject{}, err
	}
	object := PathObject{Boundary: editorBoxString(boundary), AbbreviatedData: data}
	stroke := !filled
	object.Fill, object.Stroke = &filled, &stroke
	object.Cap, object.Join, object.LineWidth = "Round", "Round", width
	if filled {
		object.FillColor = &FillColor{Value: "0 0 0"}
	} else {
		object.StrokeColor = &StrokeColor{Value: "0 0 0"}
	}
	return object, nil
}

// inkCircle 使用两个半圆弧构造笔迹圆点，不扁平化圆形轮廓
// 入参: x 圆心横坐标, y 圆心纵坐标, radius 半径
// 返回: GeometryPath 圆形路径
func inkCircle(x, y, radius float64) GeometryPath {
	start := Point{X: x + radius, Y: y}
	return GeometryPath{
		{Verb: GeometryMove, End: start},
		{Verb: GeometryArc, End: Point{X: x - radius, Y: y}, RadiusX: radius, RadiusY: radius, Sweep: true},
		{Verb: GeometryArc, End: start, RadiusX: radius, RadiusY: radius, Sweep: true},
		{Verb: GeometryClose, End: start},
	}
}

// IsLine 判断基本图形是否为直线或箭头
// 返回: bool 是否为线条类图形
func (k ShapeKind) IsLine() bool {
	return k == ShapeLine || k == ShapeArrow || k == ShapeDoubleArrow
}

// IsFramed 判断基本图形是否为框体类图形
// 返回: bool 是否为12种框体图形之一
func (k ShapeKind) IsFramed() bool {
	switch k {
	case ShapeRectangle, ShapeRoundedRectangle, ShapeEllipse, ShapeTriangle, ShapeDiamond, ShapeHexagon, ShapeStar, ShapeCallout, ShapeCheck, ShapeCross, ShapeCheckbox, ShapeCrossbox:
		return true
	}
	return false
}

// IsOpen 判断基本图形是否为非闭合开放路径
// 返回: bool 是否默认不填充
func (k ShapeKind) IsOpen() bool {
	return k.IsLine() || k == ShapeCheck || k == ShapeCross || k == ShapeCheckbox || k == ShapeCrossbox
}

// Outline 使用默认几何后端获取SVG轮廓，自定义后端使用Renderer.PathOutline
// 返回: string SVG路径数据, error 错误信息
func (p PathObject) Outline() (string, error) {
	r := &Renderer{backendState: defaultRenderBackendState()}
	return r.PathOutline(p)
}

// Shape 识别NewShape生成的基本路径，直线支持可逆仿射变换，框体图形要求轴对齐
// 直线范围以起点和有符号的端点位移表示；非基本路径或不支持的变换返回空类型
// 返回: ShapeKind 图形类型, Box 几何范围（不含描边）
func (p PathObject) Shape() (ShapeKind, Box) {
	tokens := strings.Fields(p.AbbreviatedData)
	var commands string
	var values []float64
	for _, token := range tokens {
		if token == "M" || token == "L" || token == "A" || token == "C" {
			commands += token
			continue
		}
		value, ok := parseOFDFloat(token)
		if !ok {
			return "", Box{}
		}
		values = append(values, value)
	}
	var kind ShapeKind
	var box Box
	switch {
	case (commands == "MLMLL" && len(values) == 10) || (commands == "MLMLLMLL" && len(values) == 16):
		kind = ShapeArrow
		if commands == "MLMLLMLL" {
			kind = ShapeDoubleArrow
		}
		box = Box{X: values[0], Y: values[1], W: values[2] - values[0], H: values[3] - values[1]}
		shape, err := newShapeGeometry(kind, Box{W: box.W, H: box.H})
		if err != nil || !sameShapePath(tokens, strings.Fields(shape.AbbreviatedData)) {
			return "", Box{}
		}
	case commands == "ML" && len(values) == 4 && len(tokens) == 6 && tokens[0] == "M" && tokens[3] == "L":
		kind, box = ShapeLine, Box{X: values[0], Y: values[1], W: values[2] - values[0], H: values[3] - values[1]}
	case commands == "MLLLC" && len(values) == 8:
		box = Box{W: values[2], H: values[5]}
		if values[0] == 0 {
			kind = ShapeRectangle
		} else {
			kind = ShapeDiamond
		}
	case commands == "MLALALALAC" && len(values) == 38:
		kind, box = ShapeRoundedRectangle, Box{W: values[9], H: values[19]}
	case commands == "MAAC" && len(values) == 16:
		kind, box = ShapeEllipse, Box{W: values[7], H: values[1] * 2}
	case commands == "MLLC" && len(values) == 6:
		kind, box = ShapeTriangle, Box{W: values[2], H: values[3]}
	case commands == "MLLLLLC" && len(values) == 12:
		kind, box = ShapeHexagon, Box{W: values[4], H: values[7]}
	case commands == "MLLLLLLLLLC" && len(values) == 20:
		kind, box = ShapeStar, Box{W: values[4], H: values[9]}
	case commands == "MLLLLLLC" && len(values) == 14:
		kind, box = ShapeCallout, Box{W: values[2], H: values[9]}
	case commands == "MLL" && len(values) == 6:
		kind, box = ShapeCheck, Box{W: values[0] + values[4], H: values[3] + values[5]}
	case commands == "MLML" && len(values) == 8:
		kind, box = ShapeCross, Box{W: values[0] + values[2], H: values[1] + values[3]}
	case commands == "MLALALALACMLL" && len(values) == 44:
		kind, box = ShapeCheckbox, Box{W: values[9], H: values[19]}
	case commands == "MLALALALACMLML" && len(values) == 46:
		kind, box = ShapeCrossbox, Box{W: values[9], H: values[19]}
	default:
		return "", Box{}
	}
	line := kind.IsLine()
	if !line {
		shape, err := newShapeGeometry(kind, box)
		if err != nil || !sameShapePath(tokens, strings.Fields(shape.AbbreviatedData)) {
			return "", Box{}
		}
	} else if box.W == 0 && box.H == 0 {
		return "", Box{}
	}
	if p.CTM != "" {
		if _, err := creationNumbers(p.CTM, 6); err != nil {
			return "", Box{}
		}
	}
	boundary, err := ParseBox(p.Boundary)
	m := NewMatrix(p.CTM)
	_, invertible := m.Invert()
	if err != nil || !matrixAxisAligned(m) && (!line || !invertible) {
		return "", Box{}
	}
	if line {
		x, y := m.Transform(box.X, box.Y)
		w, h := matrixVector(m, box.W, box.H)
		box = Box{X: boundary.X + x, Y: boundary.Y + y, W: w, H: h}
	} else {
		box = TranslationMatrix(boundary.X, boundary.Y).Multiply(m).TransformBox(box)
	}
	if !finite(box.X) || !finite(box.Y) || !finite(box.W) || !finite(box.H) || !finite(box.X+box.W) || !finite(box.Y+box.H) {
		return "", Box{}
	}
	return kind, box
}

// ShapeFrame 获取框体图形的局部几何及到所在坐标系的变换
// 返回: ShapeKind 图形类型, Box 局部范围, Matrix 坐标变换，非基本框体图形返回空类型
func (p PathObject) ShapeFrame() (ShapeKind, Box, Matrix) {
	if p.CTM != "" {
		if _, err := creationNumbers(p.CTM, 6); err != nil {
			return "", Box{}, Matrix{}
		}
	}
	boundary, err := ParseBox(p.Boundary)
	matrix := TranslationMatrix(boundary.X, boundary.Y).Multiply(NewMatrix(p.CTM))
	if _, ok := matrix.Invert(); err != nil || !ok {
		return "", Box{}, Matrix{}
	}
	p.Boundary, p.CTM = "0 0 1 1", ""
	kind, box := p.Shape()
	if !kind.IsFramed() {
		return "", Box{}, Matrix{}
	}
	return kind, box, matrix
}

// ReshapeFrame 沿框体图形自身方向调整局部范围，保留样式、变换方向和裁剪
// 入参: box ShapeFrame坐标系中的目标范围
// 返回: PathObject 调整后的路径, error 错误信息
func (p PathObject) ReshapeFrame(box Box) (PathObject, error) {
	kind, previous, matrix := p.ShapeFrame()
	if kind == "" {
		return PathObject{}, fmt.Errorf("path is not a supported framed shape")
	}
	if box == previous {
		return p, nil
	}
	if err := validateCreationBox(box); err != nil {
		return PathObject{}, err
	}
	shape, err := newShapeGeometry(kind, Box{W: box.W, H: box.H})
	if err != nil {
		return PathObject{}, err
	}
	matrix = matrix.Multiply(TranslationMatrix(box.X, box.Y))
	bounds := matrix.TransformBox(Box{W: box.W, H: box.H})
	if err := validateCreationBox(bounds); err != nil {
		return PathObject{}, err
	}
	origBox, _ := ParseBox(p.Boundary)
	p.Boundary = editorBoxString(bounds)
	p.CTM = TranslationMatrix(-bounds.X, -bounds.Y).Multiply(matrix).String()
	p.AbbreviatedData = shape.AbbreviatedData
	finalBox := bounds
	if fitted, changed := fitShapeBoundaryGeometry(&p, bounds); changed {
		finalBox = fitted
	}
	compensateReshapeOrigin(&p, origBox, finalBox)
	return p, nil
}

// Reshape 调整基本路径在所在坐标系中的几何范围，保留对象标识、方向、缩放和绘制属性，不缩放线宽
// 返回对象可通过Editor.UpdateObject写入；仅支持Shape可识别的路径
// 入参: box 新几何范围，直线使用起点和有符号的端点位移
// 返回: PathObject 调整后的对象, error 错误信息
func (p PathObject) Reshape(box Box) (PathObject, error) {
	kind, _ := p.Shape()
	return p.reshape(kind, box)
}

// ReshapeLine 调整直线端点及箭头类型，保留绘制样式、变换及裁剪
// 入参: kind 为ShapeLine、ShapeArrow或ShapeDoubleArrow, box 起点及有符号端点位移
// 返回: PathObject 调整后的直线, error 错误信息
func (p PathObject) ReshapeLine(kind ShapeKind, box Box) (PathObject, error) {
	before, _ := p.Shape()
	if !before.IsLine() || !kind.IsLine() {
		return PathObject{}, fmt.Errorf("path is not a supported line")
	}
	return p.reshape(kind, box)
}

// reshape 在原坐标变换下重建已识别基本图形的几何，不改写样式
// 入参: kind 目标类型, box 新几何范围
// 返回: PathObject 调整后的对象, error 错误信息
func (p PathObject) reshape(kind ShapeKind, box Box) (PathObject, error) {
	before, previous := p.Shape()
	if kind == "" {
		return PathObject{}, fmt.Errorf("path is not a supported basic shape")
	}
	if box == previous && kind == before {
		return p, nil
	}
	if !finite(box.X) || !finite(box.Y) || !finite(box.W) || !finite(box.H) || !finite(box.X+box.W) || !finite(box.Y+box.H) {
		return PathObject{}, fmt.Errorf("shape coordinates must be finite")
	}
	line := kind.IsLine()
	if !line && (box.W <= 0 || box.H <= 0) {
		return PathObject{}, fmt.Errorf("shape dimensions must be positive")
	}
	m := NewMatrix(p.CTM)
	var w, h float64
	if m.b == 0 && m.c == 0 {
		w, h = box.W/m.a, box.H/m.d
	} else if m.a == 0 && m.d == 0 {
		w, h = box.H/m.b, box.W/m.c
	} else {
		inverse, _ := m.Invert()
		w, h = matrixVector(inverse, box.W, box.H)
	}
	if !line {
		w, h = math.Abs(w), math.Abs(h)
	}
	shape, err := newShapeGeometry(kind, Box{W: w, H: h})
	if err != nil {
		return PathObject{}, err
	}
	origBox, _ := ParseBox(p.Boundary)
	boundary, _ := ParseBox(shape.Boundary)
	if m.a > 0 && m.d > 0 && m.b == 0 && m.c == 0 && m.e == 0 && m.f == 0 {
		p.Boundary = editorBoxString(Box{X: box.X + boundary.X*m.a, Y: box.Y + boundary.Y*m.d, W: boundary.W * m.a, H: boundary.H * m.d})
	} else {
		m.e, m.f = 0, 0
		var x, y float64
		if line {
			x, y = m.Transform(-boundary.X, -boundary.Y)
		} else {
			bounds := m.TransformBox(boundary)
			x, y = bounds.X, bounds.Y
		}
		m = TranslationMatrix(box.X-x, box.Y-y).Multiply(m)
		bounds := m.TransformBox(Box{W: boundary.W, H: boundary.H})
		p.Boundary = editorBoxString(bounds)
		p.CTM = TranslationMatrix(-bounds.X, -bounds.Y).Multiply(m).String()
	}
	p.AbbreviatedData = shape.AbbreviatedData
	if nextBox, parseErr := ParseBox(p.Boundary); parseErr == nil {
		if fitted, changed := fitShapeBoundaryGeometry(&p, nextBox); changed {
			nextBox = fitted
		}
		compensateReshapeOrigin(&p, origBox, nextBox)
	}
	return p, nil
}
