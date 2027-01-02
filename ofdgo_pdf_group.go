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
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"io"
	"maps"
	"math"
	"slices"
	"sort"

	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	"github.com/xiaoqidun/pdfgo"
)

// errPDFGroupRaster 表示透明组需要按指定精度局部合成
var errPDFGroupRaster = errors.New("PDF transparency group requires local compositing")

// pdfGroupShape 保存已规范化的独立路径区域及其轴对齐边界
type pdfGroupShape struct {
	path GeometryPath
	box  Box
	rect bool
}

// pdfShapeIndex 按X轴区间索引上层覆盖区域以加速相交查询
type pdfShapeIndex struct {
	shapes     []pdfGroupShape
	prefixMaxX []float64
	bounds     Box
	dirty      bool
}

// pdfPaintRegion 保存透明组内的单色填充区域
type pdfPaintRegion struct {
	paint  pdfgo.Paint
	shapes []pdfGroupShape
	box    Box
	intent pdfgo.Name
	origin pdfObjectOrigin
}

// pdfNewGroupShapes 将已规范化路径封装为带包围盒的独立形状单元，必要时按连通分量拆分
// 入参: outline 已规范化的非零路径
// 返回: []pdfGroupShape 形状列表, error 路径边界错误
func pdfNewGroupShapes(outline GeometryPath) ([]pdfGroupShape, error) {
	if len(outline) == 0 {
		return nil, nil
	}
	if len(outline) > geometrySplitThreshold {
		subs, err := geometrySplitSubpaths(outline)
		if err != nil {
			return nil, err
		}
		if len(subs) > 1 {
			comps := geometryConnectedComponents(subs)
			if len(comps) > 1 {
				shapes := make([]pdfGroupShape, 0, len(comps))
				for _, comp := range comps {
					var path GeometryPath
					var box Box
					if len(comp) == 1 {
						sub := subs[comp[0]]
						path, box = sub.path, sub.box
					} else {
						total := 0
						for _, idx := range comp {
							total += len(subs[idx].path)
						}
						path = make(GeometryPath, 0, total)
						for i, idx := range comp {
							path = append(path, subs[idx].path...)
							box = geometryBoxUnion(box, subs[idx].box, i != 0)
						}
					}
					rectBox, isRect := geometryRectangleBounds(path)
					if isRect {
						box = rectBox
					}
					shapes = append(shapes, pdfGroupShape{path: path, box: box, rect: isRect})
				}
				return shapes, nil
			}
		}
	}
	if rectBox, isRect := geometryRectangleBounds(outline); isRect {
		return []pdfGroupShape{{path: outline, box: rectBox, rect: true}}, nil
	}
	box, err := geometryFastBounds(outline)
	if err != nil {
		return nil, err
	}
	return []pdfGroupShape{{path: outline, box: box}}, nil
}

// pdfSubtractNormalized 从已规范化路径中减去单个覆盖区域，对默认后端剥离与减数不重叠的子路径
// 入参: geometry 几何后端, isDefault 是否为默认几何后端, cur 当前路径, coverPath 覆盖路径, coverBox 覆盖包围盒
// 返回: GeometryPath 差集路径, error 几何错误
func pdfSubtractNormalized(geometry GeometryBackend, isDefault bool, cur, coverPath GeometryPath, coverBox Box) (GeometryPath, error) {
	if !isDefault || len(cur) <= geometrySplitThreshold {
		return geometry.Combine(cur, coverPath, GeometrySubtract)
	}
	subs, err := geometrySplitSubpaths(cur)
	if err != nil {
		return nil, err
	}
	if len(subs) <= 1 {
		return geometry.Combine(cur, coverPath, GeometrySubtract)
	}
	var active, untouched GeometryPath
	for _, sub := range subs {
		if geometryBoxesOverlap(sub.box, coverBox, geometryOverlapEpsilon) {
			active = append(active, sub.path...)
		} else {
			untouched = append(untouched, sub.path...)
		}
	}
	if len(active) == 0 {
		return cur, nil
	}
	if len(untouched) == 0 {
		return geometry.Combine(cur, coverPath, GeometrySubtract)
	}
	diff, err := geometry.Combine(active, coverPath, GeometrySubtract)
	if err != nil {
		return nil, err
	}
	if len(diff) == 0 {
		return untouched, nil
	}
	return append(diff, untouched...), nil
}

// pdfSubtractShape 利用覆盖区域空间索引计算单个形状的可见差集
// 入参: ctx 取消上下文, geometry 几何后端, shape 当前形状, covered 上层覆盖索引
// 返回: GeometryPath 可见路径, error 取消或几何错误
func pdfSubtractShape(ctx context.Context, geometry GeometryBackend, shape pdfGroupShape, covered *pdfShapeIndex) (GeometryPath, error) {
	if len(shape.path) == 0 || len(covered.shapes) == 0 {
		return shape.path, nil
	}
	if !geometryBoxesOverlap(shape.box, covered.bounds, geometryOverlapEpsilon) {
		return shape.path, nil
	}
	_, isDefault := geometry.(DefaultBackend)
	cur := shape.path
	curBox := shape.box
	err := covered.query(shape.box, func(cover pdfGroupShape) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if !geometryBoxesOverlap(curBox, cover.box, geometryOverlapEpsilon) {
			return true, nil
		}
		if cover.rect && geometryBoxContains(cover.box, curBox) {
			cur = nil
			return false, nil
		}
		next, err := pdfSubtractNormalized(geometry, isDefault, cur, cover.path, cover.box)
		if err != nil {
			return false, err
		}
		cur = next
		if len(cur) == 0 {
			return false, nil
		}
		curBox, err = geometryFastBounds(cur)
		if err != nil {
			return false, err
		}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return cur, nil
}

// pdfOpaqueVisitor 验证组内没有透明混合，允许独立的已校准颜色保留为矢量
// 入参: visitor 正式访问器，语义提示由正式遍历交付
// 返回: pdfgo.Visitor 不透明性检查器
func pdfOpaqueVisitor(visitor pdfgo.Visitor) pdfgo.Visitor {
	check := func(s pdfgo.Style, fill, stroke bool) error {
		if s.SoftMask != nil || fill && s.Fill.Alpha != 1 || stroke && s.Stroke.Alpha != 1 || s.BlendMode != "" && s.BlendMode != "Normal" && s.BlendMode != "Compatible" {
			return &pdfgo.UnsupportedError{Feature: "non-sRGB transparent group content"}
		}
		return nil
	}
	v := pdfgo.Visitor{
		Reference:       visitor.Reference,
		OptionalContent: visitor.OptionalContent,
		Halftones:       visitor.Halftones,
		PostScript:      visitor.PostScript,
		Path:            func(m pdfgo.PathMark) error { return check(m.Style, m.Fill, m.Stroke) },
		Text: func(m pdfgo.TextMark) error {
			return check(m.Style, m.Mode%4 == 0 || m.Mode%4 == 2, m.Mode%4 == 1 || m.Mode%4 == 2)
		},
		Image: func(m pdfgo.ImageMark) error {
			masked, err := m.Image.HasMask()
			if err != nil {
				return err
			}
			if masked {
				return &pdfgo.UnsupportedError{Feature: "non-sRGB masked group image"}
			}
			return check(m.Style, true, false)
		},
	}
	if visitor.Warning != nil {
		v.Warning = func(pdfgo.Diagnostic) {}
	}
	if visitor.MarkedContent != nil {
		v.MarkedContent = func(pdfgo.MarkedContentMark) error { return nil }
	}
	v.Group = func(mark pdfgo.GroupMark, walk func(pdfgo.Visitor) error) error {
		if mark.Alpha != 1 || mark.SoftMask != nil || mark.BlendMode != "" && mark.BlendMode != "Normal" && mark.BlendMode != "Compatible" {
			return &pdfgo.UnsupportedError{Feature: "non-sRGB nested transparent group"}
		}
		return walk(v)
	}
	return v
}

// pdfCompositeRegions 按正常混合计算互不重叠的区域，组透明度由调用方统一应用
// 入参: ctx 取消上下文, geometry 几何后端, regions 按绘制顺序排列的区域
// 返回: []pdfPaintRegion 合成区域, error 取消或几何错误
func pdfCompositeRegions(ctx context.Context, geometry GeometryBackend, regions []pdfPaintRegion) ([]pdfPaintRegion, error) {
	var result []pdfPaintRegion
	for _, source := range regions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sourcePath := source.flatPath()
		if len(sourcePath) == 0 {
			continue
		}
		remaining := sourcePath
		remainingBox := source.box
		var next []pdfPaintRegion
		for _, backdrop := range result {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !geometryBoxesOverlap(backdrop.box, source.box, geometryOverlapEpsilon) {
				next = append(next, backdrop)
				continue
			}
			backdropPath := backdrop.flatPath()
			overlap, err := geometry.Combine(backdropPath, sourcePath, GeometryIntersect)
			if err != nil {
				return nil, err
			}
			if len(overlap) == 0 {
				next = append(next, backdrop)
				continue
			}
			overlapBox, err := geometryFastBounds(overlap)
			if err != nil {
				return nil, err
			}
			outside, err := geometry.Combine(backdropPath, overlap, GeometrySubtract)
			if err != nil {
				return nil, err
			}
			if len(outside) != 0 {
				outsideBox, err := geometryFastBounds(outside)
				if err != nil {
					return nil, err
				}
				next = append(next, pdfPaintRegion{paint: backdrop.paint, shapes: []pdfGroupShape{{path: outside, box: outsideBox}}, box: outsideBox, intent: backdrop.intent, origin: backdrop.origin})
			}
			paint := pdfgo.Paint{Alpha: source.paint.Alpha + backdrop.paint.Alpha*(1-source.paint.Alpha)}
			for i := range paint.RGB {
				paint.RGB[i] = (source.paint.RGB[i]*source.paint.Alpha + backdrop.paint.RGB[i]*backdrop.paint.Alpha*(1-source.paint.Alpha)) / paint.Alpha
			}
			origin := source.origin
			if source.paint.Alpha != 1 {
				origin = backdrop.origin.merge(origin)
			}
			next = append(next, pdfPaintRegion{paint: paint, shapes: []pdfGroupShape{{path: overlap, box: overlapBox}}, box: overlapBox, origin: origin})
			if len(remaining) != 0 && geometryBoxesOverlap(remainingBox, overlapBox, geometryOverlapEpsilon) {
				remaining, err = geometry.Combine(remaining, overlap, GeometrySubtract)
				if err != nil {
					return nil, err
				}
				if len(remaining) != 0 {
					remainingBox, err = geometryFastBounds(remaining)
					if err != nil {
						return nil, err
					}
				}
			}
		}
		if len(remaining) != 0 {
			next = append(next, pdfPaintRegion{paint: source.paint, shapes: []pdfGroupShape{{path: remaining, box: remainingBox}}, box: remainingBox, intent: source.intent, origin: source.origin})
		}
		result = next
	}
	return result, nil
}

// pdfClippedVisitor 为图元及嵌套组附加裁剪，保留未提供的访问能力
// 入参: visitor 图元访问器, clip 页面坐标裁剪
// 返回: pdfgo.Visitor 裁剪访问器
func pdfClippedVisitor(visitor pdfgo.Visitor, clip pdfgo.Path) pdfgo.Visitor {
	result := visitor
	if visitor.Path != nil {
		result.Path = func(mark pdfgo.PathMark) error {
			mark.Style.Clips = mark.Style.Clips.Append(clip)
			return visitor.Path(mark)
		}
	}
	if visitor.Text != nil {
		result.Text = func(mark pdfgo.TextMark) error {
			mark.Style.Clips = mark.Style.Clips.Append(clip)
			return visitor.Text(mark)
		}
	}
	if visitor.Image != nil {
		result.Image = func(mark pdfgo.ImageMark) error {
			mark.Style.Clips = mark.Style.Clips.Append(clip)
			return visitor.Image(mark)
		}
	}
	if visitor.Group != nil {
		result.Group = func(mark pdfgo.GroupMark, walk func(pdfgo.Visitor) error) error {
			return visitor.Group(mark, func(v pdfgo.Visitor) error { return walk(pdfClippedVisitor(v, clip)) })
		}
	}
	return result
}

// pdfNumbersPathBox 编码PDF坐标矩形的闭合路径
// 入参: box 矩形边界
// 返回: string 紧缩路径
func pdfNumbersPathBox(box pdfgo.Rectangle) string {
	return "M " + pdfNumbers(box.XMin, box.YMin) + " L " + pdfNumbers(box.XMax, box.YMin) + " L " + pdfNumbers(box.XMax, box.YMax) + " L " + pdfNumbers(box.XMin, box.YMax) + " C"
}

// pdfSameGroupPaint 零反射零分配比较两个纯色画刷是否等价
// 入参: a 首画刷, b 次画刷
// 返回: bool 是否完全等价
func pdfSameGroupPaint(a, b pdfgo.Paint) bool {
	if a.RGB != b.RGB || a.Alpha != b.Alpha || a.Values != b.Values || a.None != b.None || a.SourceSpace != b.SourceSpace || !codecpdf.EqualProcessColorants(a.Process, b.Process) || !pdfSameColorSpace(a.Space, b.Space) {
		return false
	}
	if a.HasCMYK != b.HasCMYK || a.HasCMYK && a.CMYK != b.CMYK {
		return false
	}
	return codecpdf.EqualColorantPaint(a.Colorant, b.Colorant)
}

// pdfSingleSegmentStroke 解析构造单直线段无虚线描边的正绕向严格凸闭合轮廓及精确包围盒，跳过平面布尔归一化
// 入参: shape 单条几何路径, width 描边线宽, capName 线帽样式名
// 返回: GeometryPath 正绕向闭合轮廓, Box 精确包围盒, bool 是否命中快路
func pdfSingleSegmentStroke(shape GeometryPath, width float64, capName string) (GeometryPath, Box, bool) {
	if len(shape) != 2 || shape[0].Verb != GeometryMove || shape[1].Verb != GeometryLine || width <= 0 || !finite(width) {
		return nil, Box{}, false
	}
	p0, p1 := shape[0].End, shape[1].End
	dx, dy := p1.X-p0.X, p1.Y-p0.Y
	dist := math.Hypot(dx, dy)
	if dist <= 1e-9 || !finite(dist) {
		return nil, Box{}, false
	}
	half := width * 0.5
	tx, ty := dx/dist, dy/dist
	nx, ny := -ty*half, tx*half
	if capName == "Round" {
		const kappa = 0.5522847498307936
		rx, ry := tx*half, ty*half
		kx, ky := rx*kappa, ry*kappa
		knx, kny := nx*kappa, ny*kappa
		q0 := Point{X: p0.X - nx, Y: p0.Y - ny}
		q1 := Point{X: p1.X - nx, Y: p1.Y - ny}
		q2 := Point{X: p1.X + rx, Y: p1.Y + ry}
		q3 := Point{X: p1.X + nx, Y: p1.Y + ny}
		q4 := Point{X: p0.X + nx, Y: p0.Y + ny}
		q5 := Point{X: p0.X - rx, Y: p0.Y - ry}
		out := GeometryPath{
			{Verb: GeometryMove, End: q0},
			{Verb: GeometryLine, End: q1},
			{Verb: GeometryCubic, Control1: Point{X: q1.X + kx, Y: q1.Y + ky}, Control2: Point{X: q2.X - knx, Y: q2.Y - kny}, End: q2},
			{Verb: GeometryCubic, Control1: Point{X: q2.X + knx, Y: q2.Y + kny}, Control2: Point{X: q3.X + kx, Y: q3.Y + ky}, End: q3},
			{Verb: GeometryLine, End: q4},
			{Verb: GeometryCubic, Control1: Point{X: q4.X - kx, Y: q4.Y - ky}, Control2: Point{X: q5.X + knx, Y: q5.Y + kny}, End: q5},
			{Verb: GeometryCubic, Control1: Point{X: q5.X - knx, Y: q5.Y - kny}, Control2: Point{X: q0.X - kx, Y: q0.Y - ky}, End: q0},
			{Verb: GeometryClose},
		}
		minX, maxX := math.Min(p0.X, p1.X)-half, math.Max(p0.X, p1.X)+half
		minY, maxY := math.Min(p0.Y, p1.Y)-half, math.Max(p0.Y, p1.Y)+half
		return out, Box{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}, true
	}
	if capName == "Square" {
		p0 = Point{X: p0.X - tx*half, Y: p0.Y - ty*half}
		p1 = Point{X: p1.X + tx*half, Y: p1.Y + ty*half}
	} else if capName != "Butt" {
		return nil, Box{}, false
	}
	v0 := Point{X: p0.X - nx, Y: p0.Y - ny}
	v1 := Point{X: p1.X - nx, Y: p1.Y - ny}
	v2 := Point{X: p1.X + nx, Y: p1.Y + ny}
	v3 := Point{X: p0.X + nx, Y: p0.Y + ny}
	minX := math.Min(math.Min(v0.X, v1.X), math.Min(v2.X, v3.X))
	maxX := math.Max(math.Max(v0.X, v1.X), math.Max(v2.X, v3.X))
	minY := math.Min(math.Min(v0.Y, v1.Y), math.Min(v2.Y, v3.Y))
	maxY := math.Max(math.Max(v0.Y, v1.Y), math.Max(v2.Y, v3.Y))
	out := GeometryPath{
		{Verb: GeometryMove, End: v0},
		{Verb: GeometryLine, End: v1},
		{Verb: GeometryLine, End: v2},
		{Verb: GeometryLine, End: v3},
		{Verb: GeometryClose},
	}
	return out, Box{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}, true
}

// pdfEnsurePositiveConvex 零分配检测单圈纯直线严格凸多边形并统一为正有向面积绕向，免去布尔简化开销
// 入参: path 待检路径, inPlace 是否允许原地翻转独占切片
// 返回: GeometryPath 正绕向闭合凸路径, bool 是否为严格凸单圈多边形
func pdfEnsurePositiveConvex(path GeometryPath, inPlace bool) (GeometryPath, bool) {
	if len(path) < 3 || path[0].Verb != GeometryMove {
		return nil, false
	}
	var stack [64]Point
	pts := stack[:0]
	closed := false
	for i, seg := range path {
		switch seg.Verb {
		case GeometryMove:
			if i != 0 {
				return nil, false
			}
			pts = append(pts, seg.End)
		case GeometryLine:
			if closed {
				return nil, false
			}
			last := pts[len(pts)-1]
			if math.Abs(seg.End.X-last.X) > 1e-12 || math.Abs(seg.End.Y-last.Y) > 1e-12 {
				pts = append(pts, seg.End)
			}
		case GeometryClose:
			if closed {
				return nil, false
			}
			closed = true
		default:
			return nil, false
		}
	}
	if len(pts) > 1 && math.Abs(pts[len(pts)-1].X-pts[0].X) <= 1e-12 && math.Abs(pts[len(pts)-1].Y-pts[0].Y) <= 1e-12 {
		pts = pts[:len(pts)-1]
	}
	n := len(pts)
	if n < 3 {
		return nil, false
	}
	sign := 0
	area2 := 0.0
	for i := range n {
		a := pts[i]
		b := pts[(i+1)%n]
		c := pts[(i+2)%n]
		area2 += a.X*b.Y - b.X*a.Y
		cross := (b.X-a.X)*(c.Y-b.Y) - (b.Y-a.Y)*(c.X-b.X)
		if math.Abs(cross) <= 1e-12 {
			continue
		}
		curSign := 1
		if cross < 0 {
			curSign = -1
		}
		if sign == 0 {
			sign = curSign
		} else if sign != curSign {
			return nil, false
		}
	}
	if sign == 0 || math.Abs(area2) <= 1e-12 {
		return nil, false
	}
	if area2 > 0 && closed {
		return path, true
	}
	if inPlace && len(path) == n+1 && closed {
		path[0] = GeometrySegment{Verb: GeometryMove, End: pts[0]}
		for i := 1; i < n; i++ {
			path[i] = GeometrySegment{Verb: GeometryLine, End: pts[n-i]}
		}
		path[n] = GeometrySegment{Verb: GeometryClose}
		return path, true
	}
	out := make(GeometryPath, n+1)
	if area2 > 0 {
		out[0] = GeometrySegment{Verb: GeometryMove, End: pts[0]}
		for i := 1; i < n; i++ {
			out[i] = GeometrySegment{Verb: GeometryLine, End: pts[i]}
		}
	} else {
		out[0] = GeometrySegment{Verb: GeometryMove, End: pts[0]}
		for i := 1; i < n; i++ {
			out[i] = GeometrySegment{Verb: GeometryLine, End: pts[n-i]}
		}
	}
	out[n] = GeometrySegment{Verb: GeometryClose}
	return out, true
}

// pdfGroupPathsBounds 无需拼接切片即可计算多段几何路径的精确并集外接框
// 入参: geometry 几何后端, isDefault 是否默认后端, paths 几何路径列表
// 返回: Box 精确外接框, error 边界度量错误
func pdfGroupPathsBounds(geometry GeometryBackend, isDefault bool, paths []GeometryPath) (Box, error) {
	var total Box
	hasTotal := false
	for _, path := range paths {
		if len(path) == 0 {
			continue
		}
		var box Box
		linear := isDefault
		if linear {
			for _, seg := range path {
				if seg.Verb != GeometryMove && seg.Verb != GeometryLine && seg.Verb != GeometryClose {
					linear = false
					break
				}
			}
		}
		if linear {
			var b pdfPointBounds
			for _, seg := range path {
				if seg.Verb != GeometryClose {
					b.add(pdfgo.Point{X: seg.End.X, Y: seg.End.Y})
				}
			}
			if !b.found {
				continue
			}
			box = Box{X: b.minX, Y: b.minY, W: b.maxX - b.minX, H: b.maxY - b.minY}
		} else {
			var err error
			box, err = geometry.Bounds(path)
			if err != nil {
				return Box{}, err
			}
		}
		total = geometryBoxUnion(total, box, hasTotal)
		hasTotal = true
	}
	return total, nil
}

// pdfEncodeGeometryPathsOFD 将多条几何路径按统一原点偏移直接以纳米级毫米精度流式编码为OFD路径数据
// 入参: paths 几何路径列表, offsetX 原点X, offsetY 原点Y
// 返回: string OFD紧缩路径数据, error 非有限坐标或不支持指令错误
func pdfEncodeGeometryPathsOFD(paths []GeometryPath, offsetX, offsetY float64) (string, error) {
	estBytes := 0
	for _, p := range paths {
		for _, seg := range p {
			switch seg.Verb {
			case GeometryMove, GeometryLine:
				estBytes += 26
			case GeometryQuad:
				estBytes += 46
			case GeometryCubic:
				estBytes += 68
			case GeometryArc:
				estBytes += 60
			case GeometryClose:
				estBytes += 2
			}
		}
	}
	if estBytes == 0 {
		return "", nil
	}
	buf := make([]byte, 0, estBytes)
	first := true
	for _, p := range paths {
		for _, seg := range p {
			if !first {
				buf = append(buf, ' ')
			}
			first = false
			switch seg.Verb {
			case GeometryMove:
				if !finite(seg.End.X) || !finite(seg.End.Y) {
					return "", fmt.Errorf("invalid non-finite geometry coordinate")
				}
				buf = append(buf, 'M', ' ')
				buf = codecpdf.AppendMM(buf, seg.End.X-offsetX)
				buf = append(buf, ' ')
				buf = codecpdf.AppendMM(buf, seg.End.Y-offsetY)
			case GeometryLine:
				if !finite(seg.End.X) || !finite(seg.End.Y) {
					return "", fmt.Errorf("invalid non-finite geometry coordinate")
				}
				buf = append(buf, 'L', ' ')
				buf = codecpdf.AppendMM(buf, seg.End.X-offsetX)
				buf = append(buf, ' ')
				buf = codecpdf.AppendMM(buf, seg.End.Y-offsetY)
			case GeometryQuad:
				if !finite(seg.Control1.X) || !finite(seg.Control1.Y) || !finite(seg.End.X) || !finite(seg.End.Y) {
					return "", fmt.Errorf("invalid non-finite geometry coordinate")
				}
				buf = append(buf, 'Q', ' ')
				buf = codecpdf.AppendMM(buf, seg.Control1.X-offsetX)
				buf = append(buf, ' ')
				buf = codecpdf.AppendMM(buf, seg.Control1.Y-offsetY)
				buf = append(buf, ' ')
				buf = codecpdf.AppendMM(buf, seg.End.X-offsetX)
				buf = append(buf, ' ')
				buf = codecpdf.AppendMM(buf, seg.End.Y-offsetY)
			case GeometryCubic:
				if !finite(seg.Control1.X) || !finite(seg.Control1.Y) || !finite(seg.Control2.X) || !finite(seg.Control2.Y) || !finite(seg.End.X) || !finite(seg.End.Y) {
					return "", fmt.Errorf("invalid non-finite geometry coordinate")
				}
				buf = append(buf, 'B', ' ')
				buf = codecpdf.AppendMM(buf, seg.Control1.X-offsetX)
				buf = append(buf, ' ')
				buf = codecpdf.AppendMM(buf, seg.Control1.Y-offsetY)
				buf = append(buf, ' ')
				buf = codecpdf.AppendMM(buf, seg.Control2.X-offsetX)
				buf = append(buf, ' ')
				buf = codecpdf.AppendMM(buf, seg.Control2.Y-offsetY)
				buf = append(buf, ' ')
				buf = codecpdf.AppendMM(buf, seg.End.X-offsetX)
				buf = append(buf, ' ')
				buf = codecpdf.AppendMM(buf, seg.End.Y-offsetY)
			case GeometryArc:
				if !finite(seg.RadiusX) || !finite(seg.RadiusY) || !finite(seg.Rotation) || !finite(seg.End.X) || !finite(seg.End.Y) {
					return "", fmt.Errorf("invalid non-finite geometry coordinate")
				}
				buf = append(buf, 'A', ' ')
				buf = codecpdf.AppendMM(buf, seg.RadiusX)
				buf = append(buf, ' ')
				buf = codecpdf.AppendMM(buf, seg.RadiusY)
				buf = append(buf, ' ')
				buf = codecpdf.AppendMM(buf, seg.Rotation)
				buf = append(buf, ' ')
				if seg.Large {
					buf = append(buf, '1')
				} else {
					buf = append(buf, '0')
				}
				buf = append(buf, ' ')
				if seg.Sweep {
					buf = append(buf, '1')
				} else {
					buf = append(buf, '0')
				}
				buf = append(buf, ' ')
				buf = codecpdf.AppendMM(buf, seg.End.X-offsetX)
				buf = append(buf, ' ')
				buf = codecpdf.AppendMM(buf, seg.End.Y-offsetY)
			case GeometryClose:
				buf = append(buf, 'C')
			default:
				return "", fmt.Errorf("unsupported geometry command %d", seg.Verb)
			}
		}
	}
	return string(buf), nil
}

// collectLiveOwnerResourceIDs 统计父级编辑器链中仍持有有效字节数据或无需文件载荷的资源ID集合
// 入参: owners 父级编辑器列表
// 返回: map[string]bool 可安全复用的资源ID集合, bool 是否存在任意图像资源数据已清空
func collectLiveOwnerResourceIDs(owners []*Editor) (map[string]bool, bool) {
	namedData := make(map[string]bool)
	for _, owner := range owners {
		for _, res := range owner.resources {
			if res.name != "" && len(res.data) != 0 {
				namedData[cleanPackagePath(res.name)] = true
			}
		}
	}
	live := make(map[string]bool)
	hasClearedImage := false
	for _, owner := range owners {
		for _, res := range owner.resources {
			switch {
			case res.font != nil:
				if res.font.FontFile == "" || len(res.data) != 0 || (owner.fonts[res.font.ID] != nil && len(owner.fonts[res.font.ID].Data) != 0) {
					live[res.font.ID] = true
				}
			case res.image != nil:
				if len(res.data) != 0 || (res.image.MediaFile != "" && namedData[cleanPackagePath(res.image.MediaFile)]) {
					live[res.image.ID] = true
				} else {
					hasClearedImage = true
				}
			case res.space != nil:
				if res.space.Profile == "" || len(res.data) != 0 || namedData[cleanPackagePath(res.space.Profile)] {
					live[res.space.ID] = true
				}
			}
		}
	}
	return live, hasClearedImage
}

// add 将新的覆盖形状列表加入索引
// 入参: shapes 新增的覆盖形状
func (idx *pdfShapeIndex) add(shapes []pdfGroupShape) {
	for _, shape := range shapes {
		if len(shape.path) == 0 {
			continue
		}
		idx.bounds = geometryBoxUnion(idx.bounds, shape.box, len(idx.shapes) != 0)
		idx.shapes = append(idx.shapes, shape)
		idx.dirty = true
	}
}

// query 遍历与指定包围盒在容差内重叠的所有覆盖形状
// 入参: box 查询包围盒, visit 命中回调，返回false时提前终止
// 返回: error 回调错误
func (idx *pdfShapeIndex) query(box Box, visit func(pdfGroupShape) (bool, error)) error {
	if len(idx.shapes) == 0 || !geometryBoxesOverlap(box, idx.bounds, geometryOverlapEpsilon) {
		return nil
	}
	if idx.dirty {
		slices.SortFunc(idx.shapes, func(a, b pdfGroupShape) int {
			if c := cmp.Compare(a.box.X, b.box.X); c != 0 {
				return c
			}
			return cmp.Compare(a.box.Y, b.box.Y)
		})
		if cap(idx.prefixMaxX) < len(idx.shapes) {
			idx.prefixMaxX = make([]float64, len(idx.shapes))
		} else {
			idx.prefixMaxX = idx.prefixMaxX[:len(idx.shapes)]
		}
		maxX := math.Inf(-1)
		for i, shape := range idx.shapes {
			right := shape.box.X + shape.box.W
			if right > maxX {
				maxX = right
			}
			idx.prefixMaxX[i] = maxX
		}
		idx.dirty = false
	}
	limitX := box.X + box.W + geometryOverlapEpsilon
	end := sort.Search(len(idx.shapes), func(i int) bool {
		return idx.shapes[i].box.X > limitX
	})
	minX := box.X - geometryOverlapEpsilon
	for i := end - 1; i >= 0; i-- {
		if idx.prefixMaxX[i] < minX {
			break
		}
		shape := idx.shapes[i]
		if !geometryBoxesOverlap(box, shape.box, geometryOverlapEpsilon) {
			continue
		}
		cont, err := visit(shape)
		if err != nil || !cont {
			return err
		}
	}
	return nil
}

// flatPath 将区域内所有形状拼接为单个非零填充路径
// 返回: GeometryPath 合并路径
func (r pdfPaintRegion) flatPath() GeometryPath {
	if len(r.shapes) == 0 {
		return nil
	}
	if len(r.shapes) == 1 {
		return r.shapes[0].path
	}
	total := 0
	for _, shape := range r.shapes {
		total += len(shape.path)
	}
	out := make(GeometryPath, 0, total)
	for _, shape := range r.shapes {
		out = append(out, shape.path...)
	}
	return out
}

// group 将单色图元的透明组转换为互不重叠的填充区域，保留矢量与组不透明度
// 入参: mark 组边界状态, walk 组内容访问函数, visitor 页面访问器
// 返回: error 不支持的组内容或转换错误
func (p *pdfImporter) group(mark pdfgo.GroupMark, walk func(pdfgo.Visitor) error, visitor pdfgo.Visitor) error {
	if mark.Knockout {
		return &pdfgo.UnsupportedError{Feature: "knockout group outside page compositing"}
	}
	if mark.BlendMode != "" && mark.BlendMode != "Normal" && mark.BlendMode != "Compatible" {
		return &pdfgo.UnsupportedError{Feature: "group blend mode " + string(mark.BlendMode)}
	}
	if mark.ColorSpace != nil && !mark.ColorSpace.SRGBEquivalent() {
		if mark.Alpha != 1 || mark.SoftMask != nil {
			return &pdfgo.UnsupportedError{Feature: "non-sRGB group color space"}
		}
		if err := walk(pdfOpaqueVisitor(visitor)); err != nil {
			return err
		}
	}
	if mark.SoftMask != nil {
		clip, err := p.maskClip(mark.SoftMask)
		if err != nil {
			if p.rasterMaskAllowed(err) {
				return p.rasterGroup(mark, walk)
			}
			return err
		}
		original := walk
		walk = func(v pdfgo.Visitor) error {
			return original(pdfClippedVisitor(v, clip))
		}
	}
	if mark.Alpha == 1 {
		return walk(visitor)
	}
	err := p.groupPaths(mark, walk, visitor)
	if errors.Is(err, errPDFGroupRaster) {
		if mark.Isolated && !mark.Knockout && !mark.AlphaIsShape && codecpdf.NormalBlend(mark.BlendMode) && (mark.ColorSpace == nil || mark.ColorSpace.SRGBEquivalent()) {
			handled, dErr := p.tryDirectDisjointGroupWalk(mark, walk, visitor)
			if dErr != nil {
				return dErr
			}
			if handled {
				return nil
			}
		}
		if p.warning != nil {
			return p.rasterGroup(mark, walk)
		}
	}
	return err
}

// tryDirectDisjointGroupWalk 对已解除软蒙版的隔离半透明组检测子节点不相交并直接乘入不透明度输出原生对象
// 入参: mark 组状态, walk 组内容访问函数, visitor 目标访问器
// 返回: bool 是否已完成矢量直通输出, error 转换或几何错误
func (p *pdfImporter) tryDirectDisjointGroupWalk(mark pdfgo.GroupMark, walk func(pdfgo.Visitor) error, visitor pdfgo.Visitor) (bool, error) {
	nodes, err := p.collectNodes(walk, false, false)
	if err != nil {
		return false, err
	}
	if len(nodes) == 0 {
		return true, nil
	}
	space := p.compositeSpace
	if space == nil {
		space = &pdfgo.ColorSpace{Model: "DeviceRGB"}
	}
	if !space.SRGBEquivalent() {
		return false, nil
	}
	for i := range nodes {
		ok, err := p.canPushAlphaIntoNode(&nodes[i], space)
		if err != nil || !ok {
			return false, err
		}
	}
	if len(nodes) > 1 {
		boundsCalc := pdfCompositor{importer: p, cache: p.compositingCache()}
		boxes := make([]Box, len(nodes))
		for i := range nodes {
			if nodes[i].group != nil {
				boxes[i], err = boundsCalc.groupBounds(nodes[i])
			} else {
				boxes[i], err = boundsCalc.markBounds(nodes[i])
			}
			if err != nil {
				return false, err
			}
		}
		if !pdfBoxesDisjoint(boxes, 2*(25.4/p.rasterDPI)) {
			return false, nil
		}
	}
	scaled := make([]pdfCompositeNode, len(nodes))
	for i := range nodes {
		scaled[i] = scaleCompositeNodeAlpha(nodes[i], mark.Alpha)
	}
	if err := p.emitDirectNodes(scaled, visitor); err != nil {
		return false, err
	}
	return true, nil
}

// groupPaths 将正常混合的透明路径组分解为标准矢量区域
// 入参: mark 组状态, walk 内容访问函数, visitor 页面访问器
// 返回: error 无法矢量表达或几何错误
func (p *pdfImporter) groupPaths(mark pdfgo.GroupMark, walk func(pdfgo.Visitor) error, visitor pdfgo.Visitor) error {
	geometry, err := p.editor.Geometry()
	if err != nil {
		return err
	}
	_, isDefault := geometry.(DefaultBackend)
	var regions []pdfPaintRegion
	var combined []pdfGroupShape
	var combinedBox Box
	var paint *pdfgo.Paint
	var intent pdfgo.Name
	var origin pdfObjectOrigin
	var clips *pdfgo.ClipNode
	opaque := true
	scale := math.Hypot(p.matrix[0], p.matrix[1])
	var pendingEvents []func() error
	collect := pdfgo.Visitor{
		Reference:       visitor.Reference,
		OptionalContent: visitor.OptionalContent,
		Halftones:       visitor.Halftones,
		BorrowPaths:     true,
		Text:            func(pdfgo.TextMark) error { return errPDFGroupRaster },
		Image:           func(pdfgo.ImageMark) error { return errPDFGroupRaster },
		Group:           func(pdfgo.GroupMark, func(pdfgo.Visitor) error) error { return errPDFGroupRaster },
	}
	if visitor.PostScript != nil {
		collect.PostScript = func(mark pdfgo.PostScriptMark) error {
			pendingEvents = append(pendingEvents, func() error { return visitor.PostScript(mark) })
			return nil
		}
	}
	if visitor.Warning != nil {
		collect.Warning = func(warning pdfgo.Diagnostic) {
			pendingEvents = append(pendingEvents, func() error {
				visitor.Warning(warning)
				return nil
			})
		}
	}
	collect.Path = func(path pdfgo.PathMark) error {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		if path.Style.SoftMask != nil || path.Style.BlendMode != "" && path.Style.BlendMode != "Normal" && path.Style.BlendMode != "Compatible" {
			return &pdfgo.UnsupportedError{Feature: "masked or blended transparent group content"}
		}
		shape, err := pdfGeometryPath(p.ctx, path.Path, p.matrix)
		if err != nil {
			return err
		}
		for _, stroke := range [2]bool{false, true} {
			if stroke && !path.Stroke || !stroke && !path.Fill {
				continue
			}
			color, overprint := path.Style.Fill, path.Style.FillOverprint
			if stroke {
				color, overprint = path.Style.Stroke, path.Style.StrokeOverprint
			}
			if color.Tiling != nil || color.Shading != nil || color.Axial != nil || color.Radial != nil || color.Function != nil || color.Mesh != nil || overprint && codecpdf.OverprintNeedsSeparation(color) {
				return fmt.Errorf("%w: patterned or overprinted group content", errPDFGroupRaster)
			}
			if color.Alpha == 0 {
				continue
			}
			opaque = opaque && color.Alpha == 1
			if paint == nil {
				c := color
				paint, clips = &c, path.Style.Clips
				intent = path.Style.RenderingIntent
				origin = pdfObjectOrigin{sequence: path.Sequence}
			} else if !sameClipChain(clips, path.Style.Clips) {
				return fmt.Errorf("%w: independently clipped group content", errPDFGroupRaster)
			} else if color.Alpha != 1 || !pdfSameGroupPaint(*paint, color) || intent != path.Style.RenderingIntent {
				if len(combined) != 0 {
					regions = append(regions, pdfPaintRegion{paint: *paint, shapes: combined, box: combinedBox, intent: intent, origin: origin})
					combined = nil
					combinedBox = Box{}
				}
				c := color
				paint = &c
				intent = path.Style.RenderingIntent
				origin = pdfObjectOrigin{sequence: path.Sequence}
			}
			outline := shape
			evenOdd := path.Path.EvenOdd
			preNormalized := false
			var preBox Box
			hasPreBox := false
			if stroke {
				if path.Style.LineWidth == 0 {
					return fmt.Errorf("%w: zero-width group stroke", errPDFGroupRaster)
				}
				capName := pdfLineCapName(path.Style.Cap)
				if isDefault && len(path.Style.Dash) == 0 && path.StrokeMatrix == (pdfgo.Matrix{}) {
					if fastOutline, fastBox, ok := pdfSingleSegmentStroke(shape, path.Style.LineWidth*scale, capName); ok {
						outline = fastOutline
						preBox, hasPreBox = fastBox, true
						preNormalized = true
					}
				}
				if !preNormalized {
					strokeShape, strokeScale, tolerance := shape, scale, 0.001
					var strokeTransform pdfgo.Matrix
					if path.StrokeMatrix != (pdfgo.Matrix{}) {
						inverse, ok := path.StrokeMatrix.Inverse()
						if !ok {
							return fmt.Errorf("invalid PDF stroke matrix")
						}
						strokeShape, err = pdfGeometryPath(p.ctx, path.Path, inverse)
						if err != nil {
							return err
						}
						strokeScale = 1
						strokeTransform = p.matrix.Mul(path.StrokeMatrix)
						tolerance /= math.Max(math.Hypot(strokeTransform[0], strokeTransform[2]), math.Hypot(strokeTransform[1], strokeTransform[3]))
					}
					var dashes []float64
					if len(path.Style.Dash) != 0 {
						dashes = make([]float64, len(path.Style.Dash))
						for i, dash := range path.Style.Dash {
							dashes[i] = dash * strokeScale
						}
					}
					outline, err = geometry.Stroke(strokeShape, StrokeOptions{Width: path.Style.LineWidth * strokeScale, Cap: capName, Join: pdfLineJoinName(path.Style.Join), MiterLimit: path.Style.MiterLimit, DashOffset: path.Style.DashPhase * strokeScale, Dashes: dashes, Tolerance: tolerance})
					if err != nil {
						return err
					}
					if strokeTransform != (pdfgo.Matrix{}) {
						outline, err = geometry.Transform(outline, MatrixFromValues([6]float64(strokeTransform)))
						if err != nil {
							return err
						}
					}
					evenOdd = false
				}
			}
			if !preNormalized && isDefault {
				if convex, ok := pdfEnsurePositiveConvex(outline, stroke); ok {
					outline = convex
					preNormalized = true
				}
			}
			if !preNormalized {
				outline, err = geometry.Normalize(outline, evenOdd)
				if err != nil {
					return err
				}
			}
			if err := p.ctx.Err(); err != nil {
				return err
			}
			if len(outline) != 0 {
				if hasPreBox {
					rectBox, isRect := geometryRectangleBounds(outline)
					box := preBox
					if isRect {
						box = rectBox
					}
					if len(combined) == 0 {
						origin = pdfObjectOrigin{sequence: path.Sequence}
					} else {
						origin = origin.merge(pdfObjectOrigin{sequence: path.Sequence})
					}
					combinedBox = geometryBoxUnion(combinedBox, box, len(combined) != 0)
					combined = append(combined, pdfGroupShape{path: outline, box: box, rect: isRect})
					continue
				}
				shapes, err := pdfNewGroupShapes(outline)
				if err != nil {
					return err
				}
				if len(shapes) != 0 {
					if len(combined) == 0 {
						origin = pdfObjectOrigin{sequence: path.Sequence}
					} else {
						origin = origin.merge(pdfObjectOrigin{sequence: path.Sequence})
					}
					for _, shape := range shapes {
						combinedBox = geometryBoxUnion(combinedBox, shape.box, len(combined) != 0)
						combined = append(combined, shape)
					}
				}
			}
		}
		return nil
	}
	if err := walk(collect); err != nil {
		return err
	}
	if err := p.ctx.Err(); err != nil {
		return err
	}
	for _, replay := range pendingEvents {
		if err := replay(); err != nil {
			return err
		}
	}
	if len(combined) != 0 {
		regions = append(regions, pdfPaintRegion{paint: *paint, shapes: combined, box: combinedBox, intent: intent, origin: origin})
	}
	if len(regions) == 0 {
		return nil
	}
	if !opaque {
		regions, err = pdfCompositeRegions(p.ctx, geometry, regions)
		if err != nil {
			return err
		}
	}
	type emittedRegion struct {
		object GraphicObject
		origin pdfObjectOrigin
	}
	emitted := make([]emittedRegion, 0, len(regions))
	var covered pdfShapeIndex
	var parts []GeometryPath
	for i := len(regions) - 1; i >= 0; i-- {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		region := regions[i]
		parts = parts[:0]
		if cap(parts) < len(region.shapes) {
			parts = make([]GeometryPath, 0, len(region.shapes))
		}
		if opaque {
			if len(covered.shapes) == 0 || !geometryBoxesOverlap(region.box, covered.bounds, geometryOverlapEpsilon) {
				for _, shape := range region.shapes {
					if len(shape.path) != 0 {
						parts = append(parts, shape.path)
					}
				}
			} else {
				for _, shape := range region.shapes {
					if err := p.ctx.Err(); err != nil {
						return err
					}
					part, err := pdfSubtractShape(p.ctx, geometry, shape, &covered)
					if err != nil {
						return err
					}
					if len(part) != 0 {
						parts = append(parts, part)
					}
				}
			}
			if i > 0 {
				covered.add(region.shapes)
			}
		} else {
			for _, shape := range region.shapes {
				if len(shape.path) != 0 {
					parts = append(parts, shape.path)
				}
			}
		}
		if len(parts) == 0 {
			continue
		}
		box, err := pdfGroupPathsBounds(geometry, isDefault, parts)
		if err != nil {
			return err
		}
		if box.W == 0 || box.H == 0 {
			continue
		}
		data, err := pdfEncodeGeometryPathsOFD(parts, box.X, box.Y)
		if err != nil {
			return err
		}
		region.paint.Alpha *= mark.Alpha
		fill, stroke := true, false
		objectClips, err := p.clips(clips, box)
		if err != nil {
			return err
		}
		color, err := p.color(region.paint, region.intent)
		if err != nil {
			return err
		}
		object := PathObject{Boundary: pdfBoundary(box), AbbreviatedData: data, Fill: &fill, Stroke: &stroke, FillColor: color, Clips: objectClips}
		emitted = append(emitted, emittedRegion{object: GraphicObject{Type: "PathObject", PathObject: &object}, origin: region.origin})
	}
	for i := len(emitted) - 1; i >= 0; i-- {
		p.appendOriginObject(emitted[i].object, emitted[i].origin)
		p.report.PathObjects++
	}
	return nil
}

// rasterGroup 在透明背景上合成局部图元，组透明度应用于合成结果，保留组外对象
// 入参: mark 组状态, walk 内容访问函数
// 返回: error 转换或渲染错误
func (p *pdfImporter) rasterGroup(mark pdfgo.GroupMark, walk func(pdfgo.Visitor) error) error {
	var origin pdfObjectOrigin
	img, box, err := p.renderGroup(func(local *pdfImporter) error {
		if err := walk(local.visitor()); err != nil {
			return err
		}
		var err error
		origin, err = local.objects.combinedOrigin(local.ctx)
		return err
	}, nil)
	if err != nil || img == nil {
		return err
	}
	if mark.SoftMask != nil {
		masked, pooled, mErr := p.applySoftMask(img, box, mark.SoftMask)
		if mErr != nil {
			return mErr
		}
		defer p.releaseCompositeNRGBA(masked, pooled)
		img = masked
	}
	return p.appendRasterGroup(img, box, mark.Alpha, origin)
}

// visitor 绑定当前导入器的图元与透明组访问函数
// 返回: pdfgo.Visitor 页面访问器
func (p *pdfImporter) visitor() pdfgo.Visitor {
	v := p.newBaseVisitor()
	v.BorrowPaths = true
	v.Path, v.Text, v.Image = p.path, p.text, p.image
	v.Group = func(mark pdfgo.GroupMark, walk func(pdfgo.Visitor) error) error { return p.group(mark, walk, v) }
	return v
}

// renderGroup 按统一像素网格渲染局部内容，保留裁剪及后端选择
// 入参: build 局部图元构建函数, viewport 指定裁取区域，nil时按图元边界计算
// 返回: image.Image 透明图像, Box 页面区域, error 构建或渲染错误
func (p *pdfImporter) renderGroup(build func(*pdfImporter) error, viewport *Box) (image.Image, Box, error) {
	scene, box, err := p.compileGroup(build)
	if err != nil || scene == nil && viewport == nil {
		return nil, box, err
	}
	if viewport != nil {
		box = *viewport
	}
	if scene == nil {
		scene = &RasterPage{DPI: p.rasterDPI}
	}
	img, err := p.renderGroupScene(scene, box)
	return img, box, err
}

// syncReferencedResources 按需从父级编辑器零拷贝同步局部对象实际引用的外部资源及其传递依赖
func (p *pdfImporter) syncReferencedResources() {
	if len(p.resourceOwners) == 0 {
		return
	}
	present := make(map[string]bool, len(p.editor.resources))
	presentNames := make(map[string]bool, len(p.editor.resources))
	for _, res := range p.editor.resources {
		if res.font != nil {
			present[res.font.ID] = true
		} else if res.image != nil {
			present[res.image.ID] = true
		} else if res.space != nil {
			present[res.space.ID] = true
		} else if res.draw != nil {
			present[res.draw.ID] = true
		} else if res.composite != "" {
			present[res.composite] = true
		}
		if res.name != "" {
			presentNames[cleanPackagePath(res.name)] = true
		}
	}
	attachNamed := func(rawName string) {
		target := cleanPackagePath(rawName)
		if target == "" || target == "." || presentNames[target] {
			return
		}
		for _, owner := range p.resourceOwners {
			for _, item := range owner.resources {
				if item.name != "" && cleanPackagePath(item.name) == target && len(item.data) != 0 {
					p.editor.resources = append(p.editor.resources, editorResource{name: item.name, data: item.data})
					presentNames[target] = true
					return
				}
			}
		}
	}
	type ownerRes struct {
		owner *Editor
		res   editorResource
	}
	var ownerIndex map[string]ownerRes
	buildOwnerIndex := func() {
		if ownerIndex != nil {
			return
		}
		total := 0
		for _, owner := range p.resourceOwners {
			total += len(owner.resources)
		}
		ownerIndex = make(map[string]ownerRes, total)
		for _, owner := range p.resourceOwners {
			for _, res := range owner.resources {
				var rid string
				switch {
				case res.font != nil:
					rid = res.font.ID
				case res.image != nil:
					rid = res.image.ID
				case res.space != nil:
					rid = res.space.ID
				case res.draw != nil:
					rid = res.draw.ID
				case res.composite != "":
					rid = res.composite
				}
				if rid != "" {
					if _, exists := ownerIndex[rid]; !exists {
						ownerIndex[rid] = ownerRes{owner: owner, res: res}
					}
				}
			}
		}
	}
	var visitColor func(c *FillColor)
	var ensureID func(id string)
	ensureID = func(id string) {
		if id == "" || present[id] {
			return
		}
		buildOwnerIndex()
		entry, ok := ownerIndex[id]
		if !ok {
			return
		}
		owner, res := entry.owner, entry.res
		switch {
		case res.font != nil:
			if parsed := owner.fonts[id]; parsed != nil {
				if p.editor.fonts == nil {
					p.editor.fonts = make(map[string]*FontResource)
				}
				p.editor.fonts[id] = parsed
				if res.font.FontFile != "" && len(res.data) == 0 && len(parsed.Data) != 0 {
					res.data = parsed.Data
				}
			}
			if metrics, ok := owner.fontMetrics[id]; ok {
				if p.editor.fontMetrics == nil {
					p.editor.fontMetrics = make(map[string]FontMetrics)
				}
				p.editor.fontMetrics[id] = metrics
			}
		case res.image != nil:
			if dim, ok := owner.images[id]; ok {
				if p.editor.images == nil {
					p.editor.images = make(map[string]image.Point)
				}
				p.editor.images[id] = dim
			}
		}
		present[id] = true
		p.editor.resources = append(p.editor.resources, res)
		if res.name != "" && len(res.data) != 0 {
			presentNames[cleanPackagePath(res.name)] = true
		}
		if res.image != nil && res.image.MediaFile != "" && len(res.data) == 0 {
			attachNamed(res.image.MediaFile)
		}
		if res.space != nil && res.space.Profile != "" && len(res.data) == 0 {
			attachNamed(res.space.Profile)
		}
		if res.composite != "" {
			for _, ref := range res.references {
				ensureID(ref)
			}
		}
		if res.draw != nil {
			ensureID(res.draw.Relative)
			visitColor(res.draw.FillColor)
			visitColor((*FillColor)(res.draw.StrokeColor))
		}
	}
	var visitClips func(clips *Clips)
	var visitText func(t *TextObject)
	var visitPath func(pt *PathObject)
	var visitImage func(im *ImageObject)
	var visitComposite func(cp *CompositeObject)
	var visitBlock func(blk *PageBlock)
	var visitObj func(obj *GraphicObject)
	visitShd := func(c *ShdColor) {
		if c != nil {
			ensureID(c.ColorSpace)
		}
	}
	visitColor = func(c *FillColor) {
		if c == nil {
			return
		}
		ensureID(c.ColorSpace)
		if c.AxialShd != nil {
			for i := range c.AxialShd.Segment {
				visitShd(&c.AxialShd.Segment[i].Color)
			}
		}
		if c.RadialShd != nil {
			for i := range c.RadialShd.Segment {
				visitShd(&c.RadialShd.Segment[i].Color)
			}
		}
		if c.GouraudShd != nil {
			for i := range c.GouraudShd.Point {
				visitShd(&c.GouraudShd.Point[i].Color)
			}
			visitShd(c.GouraudShd.BackColor)
		}
		if c.LaGouraudShd != nil {
			for i := range c.LaGouraudShd.Point {
				visitShd(&c.LaGouraudShd.Point[i].Color)
			}
			visitShd(c.LaGouraudShd.BackColor)
		}
		if c.Pattern != nil {
			cell := &c.Pattern.CellContent
			ensureID(cell.Thumbnail)
			for i := range cell.Objects {
				visitObj(&cell.Objects[i])
			}
			for i := range cell.TextObject {
				visitText(&cell.TextObject[i])
			}
			for i := range cell.PathObject {
				visitPath(&cell.PathObject[i])
			}
			for i := range cell.ImageObject {
				visitImage(&cell.ImageObject[i])
			}
			for i := range cell.CompositeObject {
				visitComposite(&cell.CompositeObject[i])
			}
			for i := range cell.PageBlock {
				visitBlock(&cell.PageBlock[i])
			}
		}
	}
	visitClips = func(clips *Clips) {
		if clips == nil {
			return
		}
		for i := range clips.Clip {
			for j := range clips.Clip[i].Area {
				area := &clips.Clip[i].Area[j]
				ensureID(area.DrawParam)
				for k := range area.Path {
					visitPath(&area.Path[k])
				}
				for k := range area.Text {
					visitText(&area.Text[k])
				}
			}
		}
	}
	visitText = func(t *TextObject) {
		ensureID(t.Font)
		ensureID(t.DrawParam)
		visitColor(t.FillColor)
		visitColor((*FillColor)(t.StrokeColor))
		visitClips(t.Clips)
	}
	visitPath = func(pt *PathObject) {
		ensureID(pt.DrawParam)
		visitColor(pt.FillColor)
		visitColor((*FillColor)(pt.StrokeColor))
		visitClips(pt.Clips)
	}
	visitImage = func(im *ImageObject) {
		ensureID(im.ResourceID)
		ensureID(im.ImageMask)
		ensureID(im.Substitution)
		ensureID(im.DrawParam)
		visitClips(im.Clips)
		if im.Border != nil {
			visitColor((*FillColor)(im.Border.BorderColor))
		}
	}
	visitComposite = func(cp *CompositeObject) {
		ensureID(cp.ResourceID)
		ensureID(cp.DrawParam)
		visitClips(cp.Clips)
	}
	visitBlock = func(blk *PageBlock) {
		for i := range blk.Objects {
			visitObj(&blk.Objects[i])
		}
		for i := range blk.TextObject {
			visitText(&blk.TextObject[i])
		}
		for i := range blk.PathObject {
			visitPath(&blk.PathObject[i])
		}
		for i := range blk.ImageObject {
			visitImage(&blk.ImageObject[i])
		}
		for i := range blk.CompositeObject {
			visitComposite(&blk.CompositeObject[i])
		}
		for i := range blk.PageBlock {
			visitBlock(&blk.PageBlock[i])
		}
	}
	visitObj = func(obj *GraphicObject) {
		switch obj.Type {
		case "TextObject", "Text":
			visitText(obj.TextObject)
		case "PathObject", "Path":
			visitPath(obj.PathObject)
		case "ImageObject":
			visitImage(obj.ImageObject)
		case "CompositeObject":
			visitComposite(obj.CompositeObject)
		}
	}
	if p.objects != nil {
		for _, part := range p.objects.parts {
			for i := range part {
				visitObj(&part[i])
			}
		}
	}
	for i := 0; i < len(p.editor.resources); i++ {
		for _, ref := range p.editor.resources[i].references {
			ensureID(ref)
		}
	}
}

// compileGroup 编译局部图元并计算页面内的像素对齐边界
// 入参: build 局部图元构建函数
// 返回: *RasterPage 中立绘制场景, Box 页面区域, error 编译错误
func (p *pdfImporter) compileGroup(build func(*pdfImporter) error) (*RasterPage, Box, error) {
	var box Box
	if err := p.ctx.Err(); err != nil {
		return nil, box, err
	}
	editor := NewEditor()
	defer editor.Close()
	editor.SetRuntime(p.runtime)
	editor.setBackendState(p.editor.backendState)
	editor.SetFontDirs(p.editor.fontDirs...)
	editor.SetFontFS(p.editor.fontFS...)
	editor.fontSourcesCache = p.renderer.fontSourcesCache
	editor.validatedPaths = p.editor.pathValidationCache()
	shareEditorIDs := p.editor.source == nil && p.sharedHub == nil && p.editor.tempIDPrefix == "" && p.editor.maxID < maxUnitID-100000
	if shareEditorIDs {
		editor.maxID = p.editor.maxID
	}
	if _, err := editor.AddPage(p.pageWidth, p.pageHeight); err != nil {
		return nil, box, err
	}
	if p.fonts == nil {
		p.fonts = make(map[*pdfgo.Font]*pdfImportedFont)
	}
	if p.symbolFonts == nil {
		p.symbolFonts = make(map[*pdfgo.Font]*pdfImportedFont)
	}
	if p.fontPrograms == nil {
		p.fontPrograms = make(map[pdfFontProgramKey]*pdfImportedFont)
	}
	if p.clipPaths == nil {
		p.clipPaths = newRenderCache[[32]byte, pdfClipPath](p.runtime, 8<<20)
	}
	if p.sharedFonts == nil {
		p.sharedFonts = newPDFSharedFontCache()
	}
	if p.sharedImages == nil {
		p.sharedImages = newPDFSharedImageCacheWithRuntime(p.runtime)
	}
	if p.maskClips == nil {
		p.maskClips = make(map[*pdfgo.SoftMask]pdfgo.Path)
	}
	if p.maskClipFailed == nil {
		p.maskClipFailed = make(map[*pdfgo.SoftMask]error)
	}
	local := pdfImporter{
		runtime:          p.runtime,
		ctx:              p.ctx,
		reader:           p.reader,
		editor:           editor,
		renderer:         p.renderer,
		matrix:           p.matrix,
		patternOffset:    p.patternOffset,
		pageBox:          p.pageBox,
		pageWidth:        p.pageWidth,
		pageHeight:       p.pageHeight,
		rasterDPI:        p.rasterDPI,
		warning:          p.warning,
		rasterWarned:     true,
		compositeSpace:   p.compositeSpace,
		resolveFile:      p.resolveFile,
		resolveReference: p.resolveReference,
		references:       p.references,
		usedReferences:   p.usedReferences,
		fontIDs:          map[*pdfgo.Font]string{},
		fonts:            p.fonts,
		fontPrograms:     p.fontPrograms,
		symbolFonts:      p.symbolFonts,
		clipPaths:        p.clipPaths,
		textOrigins:      maps.Clone(p.textOrigins),
		sharedFonts:      p.sharedFonts,
		sharedImages:     p.sharedImages,
		maskClips:        p.maskClips,
		maskClipFailed:   p.maskClipFailed,
		fastPreview:      p.fastPreview,
		ephemeral:        true,
	}
	if shareEditorIDs {
		owners := make([]*Editor, 0, len(p.resourceOwners)+1)
		owners = append(owners, p.editor)
		owners = append(owners, p.resourceOwners...)
		local.resourceOwners = owners
		liveIDs, hasClearedImage := collectLiveOwnerResourceIDs(owners)
		if p.cmykSpace != "" && liveIDs[p.cmykSpace] {
			local.cmykSpace = p.cmykSpace
		}
		if p.rgbSpace != "" && liveIDs[p.rgbSpace] {
			local.rgbSpace = p.rgbSpace
		}
		if len(p.iccSpaces) != 0 {
			local.iccSpaces = make(map[pdfICCKey]string, len(p.iccSpaces))
			for k, id := range p.iccSpaces {
				if liveIDs[id] {
					local.iccSpaces[k] = id
				}
			}
		}
		if len(p.imageIDs) != 0 {
			local.imageIDs = make(map[pdfImageKey][]pdfImageResource, len(p.imageIDs))
			for k, list := range p.imageIDs {
				var kept []pdfImageResource
				for _, item := range list {
					if liveIDs[item.id] {
						kept = append(kept, item)
					}
				}
				if len(kept) != 0 {
					local.imageIDs[k] = kept
				}
			}
		}
		if !hasClearedImage {
			local.imageContents = p.imageContents
		}
		local.patternCells = p.patternCells
		local.clipTexts = maps.Clone(p.clipTexts)
		if len(p.fontIDs) != 0 {
			for f, id := range p.fontIDs {
				if liveIDs[id] {
					local.fontIDs[f] = id
				}
			}
		}
		if len(p.externalFonts) != 0 {
			local.externalFonts = maps.Clone(p.externalFonts)
		}
	}
	defer p.mergeReferences(&local)
	if err := build(&local); err != nil {
		return nil, box, err
	}
	if err := p.ctx.Err(); err != nil {
		return nil, box, err
	}
	if local.objects.len() == 0 {
		return nil, box, nil
	}
	local.syncReferencedResources()
	if err := local.commitObjects(); err != nil {
		return nil, box, err
	}
	reader, err := local.temporaryReader()
	if err != nil {
		return nil, box, err
	}
	defer reader.Close()
	page := &editor.pages[0]
	renderer := p.renderer.syncChildRenderer(reader)
	renderer.transparentBackground = true
	scene, err := renderer.CompilePageContext(p.ctx, page)
	if canceled := p.ctx.Err(); canceled != nil {
		return nil, box, canceled
	}
	if err != nil {
		return nil, box, err
	}
	if scene == nil {
		return nil, box, fmt.Errorf("PDF local compositing: invalid compiled scene")
	}
	return p.groupSceneBounds(scene)
}

// temporaryReader 为局部编译准备资源，带有保留信息时使用完整快照
// 返回: *Reader 独立阅读器, error 准备或取消错误
func (p *pdfImporter) temporaryReader() (*Reader, error) {
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	if p.editor.source != nil || len(p.editor.origins) != 0 {
		return p.editor.readerContext(p.ctx, nil)
	}
	return p.editor.resourceReader(p.ctx)
}

// groupSceneBounds 计算已编译场景在页面内的像素对齐区域
// 入参: scene 中立绘制场景
// 返回: *RasterPage 非空场景, Box 页面区域, error 度量错误
func (p *pdfImporter) groupSceneBounds(scene *RasterPage) (*RasterPage, Box, error) {
	geometry, err := p.renderer.Geometry()
	if err != nil {
		return nil, Box{}, err
	}
	box, err := scene.BoundsContext(p.ctx, geometry)
	if err != nil {
		return nil, Box{}, err
	}
	if box.W <= 0 || box.H <= 0 {
		return nil, box, nil
	}
	step := 25.4 / p.rasterDPI
	x, y := math.Max(0, math.Floor(box.X/step)*step), math.Max(0, math.Floor(box.Y/step)*step)
	xend, yend := math.Ceil(math.Min(p.pageWidth, box.X+box.W)/step)*step, math.Ceil(math.Min(p.pageHeight, box.Y+box.H)/step)*step
	box = Box{X: x, Y: y, W: xend - x, H: yend - y}
	if box.W <= 0 || box.H <= 0 {
		return nil, box, nil
	}
	return scene, box, nil
}

// renderGroupScene 在指定区域渲染已编译场景，不修改缓存的命令与裁剪
// 入参: source 原始场景, box 页面裁取区域
// 返回: image.Image 透明图像, error 后端渲染错误
func (p *pdfImporter) renderGroupScene(source *RasterPage, box Box) (image.Image, error) {
	return p.renderGroupSceneInto(source, box, nil)
}

// renderGroupSceneInto 在指定区域绘制场景，按所选后端能力复用独占目标
// 入参: source 原始场景, box 页面裁取区域, target 可选目标缓冲
// 返回: image.Image 透明图像, error 后端渲染错误
func (p *pdfImporter) renderGroupSceneInto(source *RasterPage, box Box, target *image.RGBA) (image.Image, error) {
	scene := *source
	scene.DPI = p.rasterDPI
	scene.Commands = append([]RasterCommand(nil), source.Commands...)
	scene.Width, scene.Height = box.W, box.H
	for i := range scene.Commands {
		command := &scene.Commands[i]
		command.Transform[4] -= box.X
		command.Transform[5] -= box.Y
		if command.Clip != nil {
			command.Clip = append([]RasterSegment{}, command.Clip...)
			for j := range command.Clip {
				segment := &command.Clip[j]
				segment.End.X, segment.End.Y = segment.End.X-box.X, segment.End.Y-box.Y
				segment.Control1.X, segment.Control1.Y = segment.Control1.X-box.X, segment.Control1.Y-box.Y
				segment.Control2.X, segment.Control2.Y = segment.Control2.X-box.X, segment.Control2.Y-box.Y
			}
		}
	}
	backend := p.editor.backendState.raster()
	if backend == nil {
		return nil, fmt.Errorf("PDF local compositing: %w", ErrBackendUnavailable)
	}
	if target != nil {
		if buffered, ok := backend.(RasterBufferBackend); ok {
			if err := buffered.RenderInto(p.ctx, &scene, target); err != nil {
				return nil, err
			}
			return target, nil
		}
	}
	return backend.Render(p.ctx, &scene)
}

// appendRasterGroup 保存局部合成结果并记录输出精度
// 入参: img 透明图像, box 页面区域, opacity 组透明度, origin 来源区段
// 返回: error 保存错误
func (p *pdfImporter) appendRasterGroup(img image.Image, box Box, opacity float64, origin pdfObjectOrigin) error {
	var encoded []byte
	decoded := img
	optimized := false
	prepared := false
	if p.compression.Mode == CompressionLossy {
		var err error
		encoded, err = pdfgo.EncodeImageResource(p.ctx, img, p.compression.pdfOptions())
		if err != nil && !errors.Is(err, io.ErrShortBuffer) {
			return err
		}
		if err == nil {
			optimized = true
			decoded = nil
		}
	}
	if len(encoded) == 0 {
		stats := pdfInspectImage(img)
		var data bytes.Buffer
		if err := encodePDFPNGInspectContext(p.ctx, &data, img, stats, max(1, p.imageWorkers), p.pngCompressionLevel(), p.fastPreview); err != nil {
			return err
		}
		encoded = data.Bytes()
		prepared = !stats.binary
	}
	if err := p.ctx.Err(); err != nil {
		return err
	}
	var id string
	var err error
	var checksum [32]byte
	prevResLen := len(p.editor.resources)
	if p.sharedHub != nil && prepared {
		checksum = sha256.Sum256(encoded)
		id, err = p.registerHubPreparedImage(encoded, img.Bounds().Size(), "png", checksum, optimized)
		if err == nil && optimized {
			prevResLen = len(p.editor.resources)
		}
	} else if prepared {
		checksum = sha256.Sum256(encoded)
		id, err = p.editor.addOwnedPreparedImageContext(p.ctx, encoded, img.Bounds().Size(), "png", checksum)
		if err == nil && p.workerImageChecksums != nil {
			p.workerImageChecksums[id] = checksum
		}
	} else {
		id, err = p.editor.addDecodedImageContext(p.ctx, encoded, decoded)
	}
	if err != nil {
		return err
	}
	if optimized && len(p.editor.resources) > prevResLen {
		p.editor.markOptimizedImage(id, p.compression)
	}
	alpha := int(math.Round(opacity * 255))
	object := ImageObject{ResourceID: id, Boundary: pdfBoundary(box), CTM: pdfMatrixNumbers(box.W, 0, 0, box.H, 0, 0), Alpha: &alpha}
	p.appendOriginObject(GraphicObject{Type: "ImageObject", ImageObject: &object}, origin)
	p.report.ImageObjects++
	if !p.rasterWarned {
		p.warning(pdfgo.Diagnostic{Message: fmt.Sprintf("PDF effect locally composited at %g DPI; other objects retained", p.rasterDPI)})
		p.rasterWarned = true
	}
	return nil
}

// maskClip 将二值亮度或透明度软蒙版转换为标准矢量裁剪，不光栅化原图元
// 入参: mask PDF蒙版
// 返回: pdfgo.Path 页面坐标裁剪路径, error 不可精确转换或几何错误
func (p *pdfImporter) maskClip(mask *pdfgo.SoftMask) (pdfgo.Path, error) {
	if err := p.ctx.Err(); err != nil {
		return pdfgo.Path{}, err
	}
	if clip, ok := p.maskClips[mask]; ok {
		return clip, nil
	}
	if cachedErr, ok := p.maskClipFailed[mask]; ok {
		return pdfgo.Path{}, cachedErr
	}
	cacheFail := func(err error) (pdfgo.Path, error) {
		var unsupported *pdfgo.UnsupportedError
		if p.ctx.Err() == nil && errors.As(err, &unsupported) {
			if p.maskClipFailed == nil {
				p.maskClipFailed = make(map[*pdfgo.SoftMask]error)
			}
			p.maskClipFailed[mask] = err
		}
		return pdfgo.Path{}, err
	}
	isAlpha := mask.Subtype == "Alpha"
	if !isAlpha {
		if mask.Subtype != "Luminosity" || mask.ColorSpace == nil || mask.ColorSpace.Model != "DeviceGray" || mask.ColorSpace.Calibrated() {
			return cacheFail(&pdfgo.UnsupportedError{Feature: "nonbinary luminosity mask"})
		}
	}
	geometry, err := p.editor.Geometry()
	if err != nil {
		return pdfgo.Path{}, err
	}
	opacity := func(v float64) (bool, error) {
		v, err := mask.Transfer(v)
		if err != nil {
			return false, err
		}
		if v != 0 && v != 1 {
			if isAlpha {
				return false, &pdfgo.UnsupportedError{Feature: "nonbinary alpha mask"}
			}
			return false, &pdfgo.UnsupportedError{Feature: "nonbinary luminosity mask"}
		}
		return v == 1, nil
	}
	var background bool
	var alphaOneVisible bool
	if isAlpha {
		background, err = opacity(0)
		if err != nil {
			return cacheFail(err)
		}
		alphaOneVisible, err = opacity(1)
		if err != nil {
			return cacheFail(err)
		}
	} else {
		luminosity, err := mask.ColorSpace.Luminosity(mask.Backdrop, "RelativeColorimetric")
		if err != nil {
			return pdfgo.Path{}, err
		}
		background, err = opacity(luminosity)
		if err != nil {
			return cacheFail(err)
		}
	}
	box := p.pageBox
	var region GeometryPath
	if background {
		region, err = ParseGeometryPath(pdfNumbersPathBox(box))
		if err != nil {
			return pdfgo.Path{}, err
		}
		region, err = geometry.Normalize(region, false)
		if err != nil {
			return pdfgo.Path{}, err
		}
	}
	identity := pdfImporter{matrix: pdfgo.Identity()}
	visitor := p.newBaseVisitor()
	visitor.PostScript = func(pdfgo.PostScriptMark) error {
		return &pdfgo.UnsupportedError{Feature: "PostScript mask graphic"}
	}
	visitor.Text = func(pdfgo.TextMark) error {
		return &pdfgo.UnsupportedError{Feature: "text mask graphic"}
	}
	visitor.Image = func(pdfgo.ImageMark) error {
		return &pdfgo.UnsupportedError{Feature: "image mask graphic"}
	}
	visitor.BorrowPaths = true
	visitor.Group = func(mark pdfgo.GroupMark, walk func(pdfgo.Visitor) error) error {
		if mark.Knockout || mark.Alpha != 1 || mark.AlphaIsShape || mark.SoftMask != nil || !codecpdf.NormalBlend(mark.BlendMode) {
			return &pdfgo.UnsupportedError{Feature: "transparent mask group"}
		}
		if !isAlpha && mark.ColorSpace != nil && !mark.ColorSpace.Equal(mask.ColorSpace) {
			return &pdfgo.UnsupportedError{Feature: "transparent mask group"}
		}
		return walk(visitor)
	}
	visitor.Path = func(mark pdfgo.PathMark) error {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		paint := mark.Style.Fill
		var visible bool
		if isAlpha {
			if mark.Stroke || mark.Style.SoftMask != nil || mark.Style.AlphaIsShape || !codecpdf.NormalBlend(mark.Style.BlendMode) {
				return &pdfgo.UnsupportedError{Feature: "nonbinary mask graphic"}
			}
			if !mark.Fill || paint.Alpha == 0 {
				return nil
			}
			if paint.Alpha != 1 || paint.Axial != nil || paint.Radial != nil || paint.Function != nil || paint.Mesh != nil || paint.Tiling != nil || paint.Shading != nil {
				return &pdfgo.UnsupportedError{Feature: "nonbinary mask graphic"}
			}
			visible = alphaOneVisible
		} else {
			if !mark.Fill || mark.Stroke || paint.Alpha != 1 || paint.HasCMYK || paint.Axial != nil || paint.Radial != nil || paint.Function != nil || paint.Mesh != nil || paint.Tiling != nil || paint.Shading != nil || paint.Space != nil && paint.Space.Calibrated() || paint.RGB[0] != paint.RGB[1] || paint.RGB[1] != paint.RGB[2] || mark.Style.SoftMask != nil || mark.Style.AlphaIsShape || !codecpdf.NormalBlend(mark.Style.BlendMode) {
				return &pdfgo.UnsupportedError{Feature: "nonbinary mask graphic"}
			}
			var oErr error
			visible, oErr = opacity(paint.RGB[0])
			if oErr != nil {
				return oErr
			}
		}
		data, err := codecpdf.PathData(p.ctx, mark.Path, identity.matrix, 0, 0)
		if err != nil {
			return err
		}
		shape, err := ParseGeometryPath(data)
		if err != nil {
			return err
		}
		shape, err = geometry.Normalize(shape, mark.Path.EvenOdd)
		if err != nil {
			return err
		}
		if len(shape) == 0 {
			return nil
		}
		var clipErr error
		mark.Style.Clips.ForEach(func(clip pdfgo.Path) bool {
			if len(clip.Text) != 0 {
				clipErr = &pdfgo.UnsupportedError{Feature: "text-clipped binary mask"}
				return false
			}
			data, err := codecpdf.PathData(p.ctx, clip, identity.matrix, 0, 0)
			if err != nil {
				clipErr = err
				return false
			}
			c, err := ParseGeometryPath(data)
			if err != nil {
				clipErr = err
				return false
			}
			c, err = geometry.Normalize(c, clip.EvenOdd)
			if err != nil {
				clipErr = err
				return false
			}
			shape, err = geometry.Combine(shape, c, GeometryIntersect)
			if err != nil {
				clipErr = err
				return false
			}
			return len(shape) != 0
		})
		if clipErr != nil {
			return clipErr
		}
		if len(shape) == 0 {
			return nil
		}
		if len(region) == 0 {
			if visible {
				region = shape
			}
			return nil
		}
		operation := GeometrySubtract
		if visible {
			operation = GeometryUnion
		}
		region, err = geometry.Combine(region, shape, operation)
		return err
	}
	if err := mask.Walk(p.ctx, visitor); err != nil {
		return cacheFail(err)
	}
	path := pdfgo.Path{Ops: make([]pdfgo.PathOp, 0, len(region)), Points: make([]pdfgo.Point, 0, len(region))}
	for _, segment := range region {
		if err := p.ctx.Err(); err != nil {
			return pdfgo.Path{}, err
		}
		switch segment.Verb {
		case GeometryMove:
			path.Ops = append(path.Ops, pdfgo.PathMoveTo)
			path.Points = append(path.Points, pdfgo.Point{X: segment.End.X, Y: segment.End.Y})
		case GeometryLine:
			path.Ops = append(path.Ops, pdfgo.PathLineTo)
			path.Points = append(path.Points, pdfgo.Point{X: segment.End.X, Y: segment.End.Y})
		case GeometryCubic:
			path.Ops = append(path.Ops, pdfgo.PathCurveTo)
			path.Points = append(path.Points, pdfgo.Point{X: segment.Control1.X, Y: segment.Control1.Y}, pdfgo.Point{X: segment.Control2.X, Y: segment.Control2.Y}, pdfgo.Point{X: segment.End.X, Y: segment.End.Y})
		case GeometryClose:
			path.Ops = append(path.Ops, pdfgo.PathClose)
		default:
			return pdfgo.Path{}, fmt.Errorf("unsupported mask geometry verb %d", segment.Verb)
		}
	}
	if p.maskClips == nil {
		p.maskClips = make(map[*pdfgo.SoftMask]pdfgo.Path)
	}
	p.maskClips[mask] = path
	return path, nil
}

// maskStyle 将独立图元的二值蒙版附加到裁剪链
// 入参: style 图形状态
// 返回: pdfgo.Style 转换后的状态, error 蒙版转换错误
func (p *pdfImporter) maskStyle(style pdfgo.Style) (pdfgo.Style, error) {
	if style.SoftMask == nil {
		return style, nil
	}
	clip, err := p.maskClip(style.SoftMask)
	if err != nil {
		return style, err
	}
	style.Clips = style.Clips.Append(clip)
	style.SoftMask = nil
	return style, nil
}

// rasterMaskAllowed 仅对不可矢量表达的蒙版启用显式局部合成，格式错误仍返回
// 入参: err 蒙版转换错误
// 返回: bool 是否允许局部合成
func (p *pdfImporter) rasterMaskAllowed(err error) bool {
	var unsupported *pdfgo.UnsupportedError
	return p.warning != nil && errors.As(err, &unsupported)
}

// applySoftMask 按单精度三态软蒙版与池化NRGBA缓冲逐块调制图像透明度，复用暂存器避免双精度分配
// 入参: source 源图像, box 页面区域, mask PDF软蒙版
// 返回: *image.NRGBA 合成图像, bool 是否来自池化缓冲, error 蒙版解释或渲染错误
func (p *pdfImporter) applySoftMask(source image.Image, box Box, mask *pdfgo.SoftMask) (*image.NRGBA, bool, error) {
	if err := p.ctx.Err(); err != nil {
		return nil, false, err
	}
	inverse, ok := p.matrix.Inverse()
	if !ok {
		return nil, false, fmt.Errorf("invalid PDF mask transform")
	}
	srcBounds := source.Bounds()
	w, h := srcBounds.Dx(), srcBounds.Dy()
	out, pooled, dirty := p.acquireCompositeNRGBA(w, h, false)
	step := 25.4 / p.rasterDPI
	cache := p.compositingCache()
	scratch, pooledScratch := p.acquireCompositeScratch()
	defer p.releaseCompositeScratch(scratch, pooledScratch)
	space := &pdfgo.ColorSpace{Model: "DeviceRGB"}
	srcNRGBA, isNRGBA := source.(*image.NRGBA)
	srcRGBA, isRGBA := source.(*image.RGBA)
	for y := 0; y < h; y += pdfCompositeTileSize {
		for x := 0; x < w; x += pdfCompositeTileSize {
			if err := p.ctx.Err(); err != nil {
				p.releaseCompositeNRGBA(out, pooled)
				return nil, false, err
			}
			width, height := min(pdfCompositeTileSize, w-x), min(pdfCompositeTileSize, h-y)
			c := pdfCompositor{importer: p, box: Box{X: box.X + float64(x)*step, Y: box.Y + float64(y)*step, W: float64(width) * step, H: float64(height) * step}, width: width, height: height, inverse: inverse, cache: cache, scratch: scratch}
			alpha, constVal, isConst, err := c.mask32Tri(mask, space)
			if err != nil {
				c.releaseMasks()
				p.releaseCompositeNRGBA(out, pooled)
				return nil, false, err
			}
			if isConst && constVal <= 0 {
				if dirty {
					for ry := range height {
						dstOff := (y+ry)*out.Stride + x*4
						clear(out.Pix[dstOff : dstOff+width*4])
					}
				}
				c.releaseMasks()
				continue
			}
			if isConst && constVal >= 1 {
				for ry := range height {
					dstRow := out.Pix[(y+ry)*out.Stride+x*4 : (y+ry)*out.Stride+(x+width)*4]
					if isNRGBA {
						sOff := srcNRGBA.PixOffset(srcBounds.Min.X+x, srcBounds.Min.Y+y+ry)
						copy(dstRow, srcNRGBA.Pix[sOff:sOff+width*4])
						continue
					}
					if isRGBA {
						sOff := srcRGBA.PixOffset(srcBounds.Min.X+x, srcBounds.Min.Y+y+ry)
						sRow := srcRGBA.Pix[sOff : sOff+width*4]
						for rx := range width {
							o := rx * 4
							a := sRow[o+3]
							if a == 255 {
								dstRow[o], dstRow[o+1], dstRow[o+2], dstRow[o+3] = sRow[o], sRow[o+1], sRow[o+2], 255
							} else if a == 0 {
								dstRow[o], dstRow[o+1], dstRow[o+2], dstRow[o+3] = 0, 0, 0, 0
							} else {
								a32 := uint32(a)
								dstRow[o] = uint8(min((uint32(sRow[o])*255+a32/2)/a32, 255))
								dstRow[o+1] = uint8(min((uint32(sRow[o+1])*255+a32/2)/a32, 255))
								dstRow[o+2] = uint8(min((uint32(sRow[o+2])*255+a32/2)/a32, 255))
								dstRow[o+3] = a
							}
						}
						continue
					}
					for rx := range width {
						px := baseimage.NRGBAAt(source, srcBounds.Min.X+x+rx, srcBounds.Min.Y+y+ry)
						o := rx * 4
						dstRow[o], dstRow[o+1], dstRow[o+2], dstRow[o+3] = px.R, px.G, px.B, px.A
					}
				}
				c.releaseMasks()
				continue
			}
			for ry := range height {
				if ry&15 == 0 {
					if err := p.ctx.Err(); err != nil {
						c.releaseMasks()
						p.releaseCompositeNRGBA(out, pooled)
						return nil, false, err
					}
				}
				dstRow := out.Pix[(y+ry)*out.Stride+x*4 : (y+ry)*out.Stride+(x+width)*4]
				var mRow []float32
				if !isConst {
					mRow = alpha[ry*width : (ry+1)*width]
				}
				if isNRGBA {
					sOff := srcNRGBA.PixOffset(srcBounds.Min.X+x, srcBounds.Min.Y+y+ry)
					sRow := srcNRGBA.Pix[sOff : sOff+width*4]
					for rx := range width {
						op := constVal
						if mRow != nil {
							op = mRow[rx]
						}
						o := rx * 4
						a := sRow[o+3]
						if a == 0 || op <= 0 {
							dstRow[o], dstRow[o+1], dstRow[o+2], dstRow[o+3] = 0, 0, 0, 0
							continue
						}
						outA := uint8(min(max(float32(a)*op+0.5, 0), 255))
						dstRow[o], dstRow[o+1], dstRow[o+2], dstRow[o+3] = sRow[o], sRow[o+1], sRow[o+2], outA
					}
					continue
				}
				if isRGBA {
					sOff := srcRGBA.PixOffset(srcBounds.Min.X+x, srcBounds.Min.Y+y+ry)
					sRow := srcRGBA.Pix[sOff : sOff+width*4]
					for rx := range width {
						op := constVal
						if mRow != nil {
							op = mRow[rx]
						}
						o := rx * 4
						a := sRow[o+3]
						if a == 0 || op <= 0 {
							dstRow[o], dstRow[o+1], dstRow[o+2], dstRow[o+3] = 0, 0, 0, 0
							continue
						}
						outA := uint8(min(max(float32(a)*op+0.5, 0), 255))
						if a == 255 {
							dstRow[o], dstRow[o+1], dstRow[o+2], dstRow[o+3] = sRow[o], sRow[o+1], sRow[o+2], outA
						} else {
							a32 := uint32(a)
							dstRow[o] = uint8(min((uint32(sRow[o])*255+a32/2)/a32, 255))
							dstRow[o+1] = uint8(min((uint32(sRow[o+1])*255+a32/2)/a32, 255))
							dstRow[o+2] = uint8(min((uint32(sRow[o+2])*255+a32/2)/a32, 255))
							dstRow[o+3] = outA
						}
					}
					continue
				}
				for rx := range width {
					op := constVal
					if mRow != nil {
						op = mRow[rx]
					}
					px := baseimage.NRGBAAt(source, srcBounds.Min.X+x+rx, srcBounds.Min.Y+y+ry)
					outA := uint8(min(max(float32(px.A)*op+0.5, 0), 255))
					o := rx * 4
					dstRow[o], dstRow[o+1], dstRow[o+2], dstRow[o+3] = px.R, px.G, px.B, outA
				}
			}
			c.releaseMasks()
		}
	}
	return out, pooled, nil
}
