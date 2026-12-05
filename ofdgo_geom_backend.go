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
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/xiaoqidun/gfxgo"
	basegeom "github.com/xiaoqidun/ofdgo/internal/base/geom"
)

// 路径填充区域的交集、并集、差集和异或运算
const (
	GeometryIntersect GeometryOperation = iota
	GeometryUnion
	GeometrySubtract
	GeometryXor
)

// GeometryOperation 指定路径填充区域的布尔运算
type GeometryOperation uint8

// StrokeOptions 描述描边参数，长度单位为毫米
// Width须为正有限数；Cap和Join使用OFD名称，空值分别采用Butt和Miter
// MiterLimit为尖角长度与半线宽的比值上限，MiterLimitSet区分显式零值与默认值
// DashOffset为虚线起始偏移，允许负值；Dashes交替指定实线段和间隔长度，奇数项按重复一遍处理
// Tolerance为曲线展开的误差目标，0采用后端默认精度
type StrokeOptions struct {
	Width         float64
	Cap, Join     string
	MiterLimit    float64
	MiterLimitSet bool
	DashOffset    float64
	Tolerance     float64
	Dashes        []float64
}

// GeometryBackend 操作库自有路径，坐标以页面左上角为原点，不修改任何输入
// Clip返回nil表示不裁剪，空路径指针表示完全裁去，矩阵将裁剪坐标映射到页面坐标
type GeometryBackend interface {
	Backend
	Path(object PathObject) (GeometryPath, error)
	Region(region *Region, matrix Matrix) (GeometryPath, error)
	Bounds(path GeometryPath) (Box, error)
	Transform(path GeometryPath, matrix Matrix) (GeometryPath, error)
	Normalize(path GeometryPath, evenOdd bool) (GeometryPath, error)
	Combine(left, right GeometryPath, operation GeometryOperation) (GeometryPath, error)
	Stroke(path GeometryPath, options StrokeOptions) (GeometryPath, error)
	Clip(renderer *Renderer, clips *Clips, matrix Matrix, parent *GeometryPath) (*GeometryPath, error)
}

// GeometryCurves 将椭圆弧转换为光栅后端可消费的贝塞尔曲线，不改变源路径
type GeometryCurves interface {
	Curves(path GeometryPath) (GeometryPath, error)
}

// clipGeometry 将非零填充路径与页面裁剪相交
// 入参: geometry 几何后端, path 页面路径, clip 页面裁剪
// 返回: GeometryPath 裁剪路径, error 几何错误
func clipGeometry(geometry GeometryBackend, path GeometryPath, clip *GeometryPath) (GeometryPath, error) {
	if clip == nil {
		return path, nil
	}
	if len(*clip) == 0 {
		return nil, nil
	}
	if rect, ok := geometryRectangleBounds(*clip); ok {
		if bounds, ok := geometryRectangleBounds(path); ok {
			left, top := max(rect.X, bounds.X), max(rect.Y, bounds.Y)
			right, bottom := min(rect.X+rect.W, bounds.X+bounds.W), min(rect.Y+rect.H, bounds.Y+bounds.H)
			if right <= left || bottom <= top {
				return nil, nil
			}
			return geometryRectangle(Box{X: left, Y: top, W: right - left, H: bottom - top}), nil
		}
		if err := path.validate(); err != nil {
			return nil, err
		}
		contained := true
		for _, segment := range path {
			if segment.Verb == GeometryArc {
				contained = false
				break
			}
			points := [3]Point{segment.End, segment.Control1, segment.Control2}
			count := 1
			if segment.Verb == GeometryQuad {
				count = 2
			} else if segment.Verb == GeometryCubic {
				count = 3
			} else if segment.Verb == GeometryClose {
				continue
			}
			for _, point := range points[:count] {
				if point.X < rect.X || point.Y < rect.Y || point.X > rect.X+rect.W || point.Y > rect.Y+rect.H {
					contained = false
					break
				}
			}
			if !contained {
				break
			}
		}
		if contained {
			return path, nil
		}
	}
	if rect, ok := geometryRectangleBounds(path); ok {
		bounds, err := geometry.Bounds(*clip)
		if err != nil {
			return nil, err
		}
		if bounds.X >= rect.X && bounds.Y >= rect.Y && bounds.X+bounds.W <= rect.X+rect.W && bounds.Y+bounds.H <= rect.Y+rect.H {
			return *clip, nil
		}
	}
	return geometry.Combine(path, *clip, GeometryIntersect)
}

// validateStrokeOptions 校验描边选项的合法性
// 入参: options 描边样式
// 返回: error 参数错误
func validateStrokeOptions(options StrokeOptions) error {
	return basegeom.ValidateStroke(basegeom.StrokeOptions(options))
}

// Geometry 返回当前几何后端，不隐式恢复默认实现
// 返回: GeometryBackend 几何后端, error 未配置错误
func (r *Renderer) Geometry() (GeometryBackend, error) {
	if r == nil || r.backends.Geometry == nil {
		return nil, fmt.Errorf("geometry: %w", ErrBackendUnavailable)
	}
	return r.backends.Geometry, nil
}

// PathOutline 使用配置的几何后端生成页面坐标中的SVG轮廓
// 入参: object 路径对象
// 返回: string SVG路径, error 几何或编码错误
func (r *Renderer) PathOutline(object PathObject) (string, error) {
	geometry, err := r.Geometry()
	if err != nil {
		return "", err
	}
	path, err := geometry.Path(object)
	if err != nil {
		return "", err
	}
	return path.SVG()
}

// Geometry 返回编辑器配置的几何后端
// 返回: GeometryBackend 几何后端, error 未配置错误
func (e *Editor) Geometry() (GeometryBackend, error) {
	if e == nil || e.backends.Geometry == nil {
		return nil, fmt.Errorf("geometry: %w", ErrBackendUnavailable)
	}
	return e.backends.Geometry, nil
}

// geometryToGfxPath 将页面坐标GeometryPath转换为不可变gfxgo.Path
// 入参: path 几何路径
// 返回: gfxgo.Path 矢量路径, error 路径校验错误
func geometryToGfxPath(path GeometryPath) (gfxgo.Path, error) {
	if err := path.validate(); err != nil {
		return gfxgo.Path{}, err
	}
	if len(path) == 0 {
		return gfxgo.Path{}, nil
	}
	var b gfxgo.PathBuilder
	for _, s := range path {
		switch s.Verb {
		case GeometryMove:
			b.MoveTo(gfxgo.Pt(s.End.X, s.End.Y))
		case GeometryLine:
			b.LineTo(gfxgo.Pt(s.End.X, s.End.Y))
		case GeometryQuad:
			b.QuadTo(gfxgo.Pt(s.Control1.X, s.Control1.Y), gfxgo.Pt(s.End.X, s.End.Y))
		case GeometryCubic:
			b.CubicTo(gfxgo.Pt(s.Control1.X, s.Control1.Y), gfxgo.Pt(s.Control2.X, s.Control2.Y), gfxgo.Pt(s.End.X, s.End.Y))
		case GeometryArc:
			b.ArcTo(s.RadiusX, s.RadiusY, s.Rotation, s.Large, s.Sweep, gfxgo.Pt(s.End.X, s.End.Y))
		case GeometryClose:
			b.Close()
		default:
			return gfxgo.Path{}, fmt.Errorf("unsupported geometry command %d", s.Verb)
		}
	}
	return b.Build(), nil
}

// gfxPathToGeometry 将gfxgo.Path转换为GeometryPath，有理二次弧自动转为高精度三次曲线
// 入参: path 不可变矢量路径
// 返回: GeometryPath 几何路径
func gfxPathToGeometry(path gfxgo.Path) GeometryPath {
	if path.Empty() {
		return nil
	}
	curves := path.ToCurves(0.001)
	out := make(GeometryPath, 0, curves.Len())
	for seg := range curves.Segments() {
		switch seg.Verb {
		case gfxgo.VerbMove:
			out = append(out, GeometrySegment{Verb: GeometryMove, End: Point{X: seg.P0.X, Y: seg.P0.Y}})
		case gfxgo.VerbLine:
			out = append(out, GeometrySegment{Verb: GeometryLine, End: Point{X: seg.P0.X, Y: seg.P0.Y}})
		case gfxgo.VerbQuad:
			out = append(out, GeometrySegment{Verb: GeometryQuad, Control1: Point{X: seg.P0.X, Y: seg.P0.Y}, End: Point{X: seg.P1.X, Y: seg.P1.Y}})
		case gfxgo.VerbCubic:
			out = append(out, GeometrySegment{Verb: GeometryCubic, Control1: Point{X: seg.P0.X, Y: seg.P0.Y}, Control2: Point{X: seg.P1.X, Y: seg.P1.Y}, End: Point{X: seg.P2.X, Y: seg.P2.Y}})
		case gfxgo.VerbClose:
			out = append(out, GeometrySegment{Verb: GeometryClose})
		}
	}
	return out
}

// gfxStrokeStyleFromOptions 将OFD描边参数转换为gfxgo.StrokeStyle
// 入参: options 公共描边参数
// 返回: gfxgo.StrokeStyle 引擎描边样式
func gfxStrokeStyleFromOptions(options StrokeOptions) gfxgo.StrokeStyle {
	style := gfxgo.StrokeStyle{
		Width:         options.Width,
		MiterLimit:    options.MiterLimit,
		MiterLimitSet: options.MiterLimitSet,
		Cap:           gfxgo.CapButt,
		Join:          gfxgo.JoinMiter,
		Tolerance:     options.Tolerance,
	}
	switch options.Cap {
	case "Round":
		style.Cap = gfxgo.CapRound
	case "Square":
		style.Cap = gfxgo.CapSquare
	}
	switch options.Join {
	case "Round":
		style.Join = gfxgo.JoinRound
	case "Bevel":
		style.Join = gfxgo.JoinBevel
	}
	if !style.MiterLimitSet && style.MiterLimit == 0 {
		style.MiterLimit = defaultMiterLimit
	}
	if len(options.Dashes) > 0 {
		style.DashOffset, style.Dashes = normalizeDashPattern(options.DashOffset, options.Dashes)
	}
	return style
}

// gfxPointPath 保留普通闭合轮廓并将闭合单点转换为零长绘制段
// 入参: path 原始几何路径
// 返回: GeometryPath 转换后的路径, bool 是否含单点绘制子路径
func gfxPointPath(path GeometryPath) (GeometryPath, bool) {
	result := path
	var start Point
	point, drawn, active, found, copied := false, false, false, false, false
	for i, segment := range path {
		switch segment.Verb {
		case GeometryMove:
			found = found || point && drawn
			start = segment.End
			point, drawn, active = true, false, true
		case GeometryClose:
			if point && active {
				if !copied {
					result = slices.Clone(path)
					copied = true
				}
				result[i] = GeometrySegment{Verb: GeometryLine, End: start}
				found = true
			}
			point, drawn, active = true, false, false
		case GeometryLine:
			point = point && segment.End == start
			drawn, active = true, true
		case GeometryQuad:
			point = point && segment.End == start && segment.Control1 == start
			drawn, active = true, true
		case GeometryCubic:
			point = point && segment.End == start && segment.Control1 == start && segment.Control2 == start
			drawn, active = true, true
		default:
			point, drawn, active = false, true, true
		}
	}
	return result, found || point && drawn
}

// Curves 在输出边界将椭圆弧转换为高精度三次贝塞尔曲线，其他指令保持原样
// 入参: path 页面路径
// 返回: GeometryPath 贝塞尔路径, error 路径错误
func (DefaultBackend) Curves(path GeometryPath) (GeometryPath, error) {
	if err := path.validate(); err != nil {
		return nil, err
	}
	hasArc := false
	for _, seg := range path {
		if seg.Verb == GeometryArc {
			hasArc = true
			break
		}
	}
	if !hasArc {
		return slices.Clone(path), nil
	}
	return path.Curves(0.001)
}

// Path 解析对象的标准紧缩路径并转换到页面坐标
// 入参: object 路径对象
// 返回: GeometryPath 页面路径, error 无效路径错误
func (b DefaultBackend) Path(object PathObject) (GeometryPath, error) {
	return objectGeometryPath(b, object)
}

// Region 解析动作区域并保持椭圆弧与退化变换的标准处理
// 入参: region 动作区域, matrix 页面变换
// 返回: GeometryPath 页面路径, error 解析错误
func (b DefaultBackend) Region(region *Region, matrix Matrix) (GeometryPath, error) {
	if region == nil {
		return nil, nil
	}
	var path GeometryPath
	for _, area := range region.Area {
		start := parseFloats(area.Start)
		if len(start) != 2 || !finite(start[0]) || !finite(start[1]) {
			continue
		}
		cur := Point{X: start[0], Y: start[1]}
		subStart := cur
		path = append(path, GeometrySegment{Verb: GeometryMove, End: cur})
		for _, command := range area.Command {
			p1, p2, p3 := parseFloats(command.Point1), parseFloats(command.Point2), parseFloats(command.Point3)
			switch command.Type {
			case "Move":
				if len(p1) == 2 && finite(p1[0]) && finite(p1[1]) {
					path = append(path, GeometrySegment{Verb: GeometryClose})
					cur = Point{X: p1[0], Y: p1[1]}
					subStart = cur
					path = append(path, GeometrySegment{Verb: GeometryMove, End: cur})
				}
			case "Line":
				if len(p1) == 2 && finite(p1[0]) && finite(p1[1]) {
					cur = Point{X: p1[0], Y: p1[1]}
					path = append(path, GeometrySegment{Verb: GeometryLine, End: cur})
				}
			case "QuadraticBezier":
				if len(p1) == 2 && len(p2) == 2 && finite(p1[0]) && finite(p1[1]) && finite(p2[0]) && finite(p2[1]) {
					cur = Point{X: p2[0], Y: p2[1]}
					path = append(path, GeometrySegment{Verb: GeometryQuad, Control1: Point{X: p1[0], Y: p1[1]}, End: cur})
				}
			case "CubicBezier":
				if len(p3) == 2 && finite(p3[0]) && finite(p3[1]) {
					first, second := cur, Point{X: p3[0], Y: p3[1]}
					if len(p1) == 2 && finite(p1[0]) && finite(p1[1]) {
						first = Point{X: p1[0], Y: p1[1]}
					}
					if len(p2) == 2 && finite(p2[0]) && finite(p2[1]) {
						second = Point{X: p2[0], Y: p2[1]}
					}
					cur = Point{X: p3[0], Y: p3[1]}
					path = append(path, GeometrySegment{Verb: GeometryCubic, Control1: first, Control2: second, End: cur})
				}
			case "Arc":
				size, end := parseFloats(command.EllipseSize), parseFloats(command.EndPoint)
				angle, err := strconv.ParseFloat(command.RotationAngle, 64)
				large, largeErr := strconv.ParseBool(command.LargeArc)
				sweep, sweepErr := strconv.ParseBool(command.SweepDirection)
				if len(end) == 2 && finite(end[0]) && finite(end[1]) && err == nil && finite(angle) && largeErr == nil && sweepErr == nil {
					rx, ry := 0.0, 0.0
					if len(size) == 1 {
						rx, ry = math.Abs(size[0])/2, math.Abs(size[0])/2
					} else if len(size) >= 2 {
						rx, ry = math.Abs(size[0])/2, math.Abs(size[1])/2
					}
					if finite(rx) && finite(ry) {
						cur = Point{X: end[0], Y: end[1]}
						if rx == 0 || ry == 0 {
							path = append(path, GeometrySegment{Verb: GeometryLine, End: cur})
						} else {
							path = append(path, GeometrySegment{Verb: GeometryArc, RadiusX: rx, RadiusY: ry, Rotation: math.Mod(angle, 360), Large: large, Sweep: sweep, End: cur})
						}
					}
				}
			case "Close":
				path = append(path, GeometrySegment{Verb: GeometryClose})
				cur = subStart
			}
		}
		path = append(path, GeometrySegment{Verb: GeometryClose})
	}
	if len(path) == 0 {
		return nil, nil
	}
	if basegeom.Equal(matrix.a*matrix.d-matrix.b*matrix.c, 0) {
		var err error
		path, err = b.Curves(path)
		if err != nil {
			return nil, err
		}
	}
	return b.Transform(path, matrix)
}

// Bounds 计算曲线路径的精确范围
// 入参: path 页面路径
// 返回: Box 路径范围, error 无效路径错误
func (DefaultBackend) Bounds(path GeometryPath) (Box, error) {
	if err := path.validate(); err != nil {
		return Box{}, err
	}
	if len(path) == 0 {
		return Box{}, nil
	}
	return path.Bounds()
}

// Transform 变换路径并保持曲线与椭圆弧，不修改源路径
// 入参: path 页面路径, matrix 页面变换
// 返回: GeometryPath 新路径, error 无效路径错误
func (DefaultBackend) Transform(path GeometryPath, matrix Matrix) (GeometryPath, error) {
	return path.Transform(matrix)
}

// Normalize 按填充规则整理自交区域为标准非零填充轮廓
// 入参: path 页面路径, evenOdd 是否采用奇偶规则
// 返回: GeometryPath 非零填充路径, error 无效路径错误
func (DefaultBackend) Normalize(path GeometryPath, evenOdd bool) (GeometryPath, error) {
	gp, err := geometryToGfxPath(path)
	if err != nil {
		return nil, err
	}
	if gp.Empty() {
		return nil, nil
	}
	rule := gfxgo.FillNonZero
	if evenOdd {
		rule = gfxgo.FillEvenOdd
	}
	res, err := gfxgo.Simplify(gp, rule, 0.01)
	if err != nil || res.Empty() {
		return nil, err
	}
	return gfxPathToGeometry(res), nil
}

// Combine 计算两个非零填充区域的布尔运算，优先命中矩形与凸多边形快速路径
// 入参: left 左路径, right 右路径, operation 运算类型
// 返回: GeometryPath 结果路径, error 运算错误
func (DefaultBackend) Combine(left, right GeometryPath, operation GeometryOperation) (GeometryPath, error) {
	if err := left.validate(); err != nil {
		return nil, err
	}
	if err := right.validate(); err != nil {
		return nil, err
	}
	if operation == GeometryIntersect {
		if len(left) == 0 || len(right) == 0 {
			return nil, nil
		}
		if lr, lok := geometryRectangleBounds(left); lok {
			if rr, rok := geometryRectangleBounds(right); rok {
				x0, y0 := max(lr.X, rr.X), max(lr.Y, rr.Y)
				x1, y1 := min(lr.X+lr.W, rr.X+rr.W), min(lr.Y+lr.H, rr.Y+rr.H)
				if x1 <= x0 || y1 <= y0 {
					return nil, nil
				}
				return geometryRectangle(Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}), nil
			}
			if rb, err := right.Bounds(); err == nil {
				if rb.X >= lr.X && rb.Y >= lr.Y && rb.X+rb.W <= lr.X+lr.W && rb.Y+rb.H <= lr.Y+lr.H {
					return slices.Clone(right), nil
				}
				if rb.X+rb.W <= lr.X || lr.X+lr.W <= rb.X || rb.Y+rb.H <= lr.Y || lr.Y+lr.H <= rb.Y {
					return nil, nil
				}
			}
		} else if rr, rok := geometryRectangleBounds(right); rok {
			if lb, err := left.Bounds(); err == nil {
				if lb.X >= rr.X && lb.Y >= rr.Y && lb.X+lb.W <= rr.X+rr.W && lb.Y+lb.H <= rr.Y+rr.H {
					return slices.Clone(left), nil
				}
				if lb.X+lb.W <= rr.X || rr.X+rr.W <= lb.X || lb.Y+lb.H <= rr.Y || rr.Y+rr.H <= lb.Y {
					return nil, nil
				}
			}
		}
		if lp, lok := convexGeometryPolygon(left); lok {
			if rp, rok := convexGeometryPolygon(right); rok {
				if pts, ok := basegeom.ClipPolygon(lp, rp); ok {
					if len(pts) < 3 {
						return nil, nil
					}
					res := make(GeometryPath, 0, len(pts)+2)
					res = append(res, GeometrySegment{Verb: GeometryMove, End: pts[0]})
					for _, pt := range pts[1:] {
						res = append(res, GeometrySegment{Verb: GeometryLine, End: pt})
					}
					res = append(res, GeometrySegment{Verb: GeometryClose, End: pts[0]})
					return res, nil
				}
			}
		}
		if clipped, ok, err := clipLinearFillGeometry(left, right); ok && err == nil {
			if len(clipped) == 0 {
				return nil, nil
			}
			gp, gerr := geometryToGfxPath(clipped)
			if gerr == nil {
				if res, serr := gfxgo.Simplify(gp, gfxgo.FillNonZero, 0.01); serr == nil {
					return gfxPathToGeometry(res), nil
				}
			}
		}
		if clipped, ok, err := clipLinearFillGeometry(right, left); ok && err == nil {
			if len(clipped) == 0 {
				return nil, nil
			}
			gp, gerr := geometryToGfxPath(clipped)
			if gerr == nil {
				if res, serr := gfxgo.Simplify(gp, gfxgo.FillNonZero, 0.01); serr == nil {
					return gfxPathToGeometry(res), nil
				}
			}
		}
	} else if operation == GeometryUnion {
		if lr, lok := geometryRectangleBounds(left); lok {
			if rr, rok := geometryRectangleBounds(right); rok {
				x0, y0 := min(lr.X, rr.X), min(lr.Y, rr.Y)
				x1, y1 := max(lr.X+lr.W, rr.X+rr.W), max(lr.Y+lr.H, rr.Y+rr.H)
				ox0, oy0 := max(lr.X, rr.X), max(lr.Y, rr.Y)
				ox1, oy1 := min(lr.X+lr.W, rr.X+rr.W), min(lr.Y+lr.H, rr.Y+rr.H)
				overlap := 0.0
				if ox1 > ox0 && oy1 > oy0 {
					overlap = (ox1 - ox0) * (oy1 - oy0)
				}
				if basegeom.Equal(lr.W*lr.H+rr.W*rr.H-overlap, (x1-x0)*(y1-y0)) {
					return geometryRectangle(Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}), nil
				}
			}
		}
	}
	a, err := geometryToGfxPath(left)
	if err != nil {
		return nil, err
	}
	b, err := geometryToGfxPath(right)
	if err != nil {
		return nil, err
	}
	var op gfxgo.BoolOp
	switch operation {
	case GeometryIntersect:
		op = gfxgo.BoolIntersect
	case GeometryUnion:
		op = gfxgo.BoolUnion
	case GeometrySubtract:
		op = gfxgo.BoolSubtract
	case GeometryXor:
		op = gfxgo.BoolXor
	default:
		return nil, fmt.Errorf("unsupported geometry operation %d", operation)
	}
	res, err := gfxgo.Combine(a, b, op, 0.01)
	if err != nil || res.Empty() {
		return nil, err
	}
	return gfxPathToGeometry(res), nil
}

// Stroke 将绝对长度虚线与描边转换为非零填充区域
// 入参: path 页面路径, options 描边样式
// 返回: GeometryPath 描边区域, error 样式或路径错误
func (DefaultBackend) Stroke(path GeometryPath, options StrokeOptions) (GeometryPath, error) {
	if err := validateStrokeOptions(options); err != nil {
		return nil, err
	}
	if len(path) == 0 {
		return nil, nil
	}
	if slices.Contains(options.Dashes, 0) {
		return path.Stroke(options)
	}
	if options.Cap == "Round" {
		if pointPath, found := gfxPointPath(path); found {
			return pointPath.Stroke(options)
		}
	}
	gp, err := geometryToGfxPath(path)
	if err != nil {
		return nil, err
	}
	if gp.Empty() {
		if options.Cap == "Round" {
			return path.Stroke(options)
		}
		return nil, nil
	}
	style := gfxStrokeStyleFromOptions(options)
	if style.Tolerance <= 0 {
		style.Tolerance = 0.005
	}
	outline, err := gfxgo.StrokePath(gp, style)
	if err != nil {
		return path.Stroke(options)
	}
	return gfxPathToGeometry(outline), nil
}

// Clip 解析对象裁剪并与父裁剪相交，保留未裁剪与完全裁去的区别
// 入参: r 渲染器, clips OFD裁剪, matrix 裁剪坐标到页面的变换, parent 父裁剪
// 返回: *GeometryPath 页面裁剪, error 无效父路径或几何错误
func (b DefaultBackend) Clip(r *Renderer, clips *Clips, matrix Matrix, parent *GeometryPath) (*GeometryPath, error) {
	if parent != nil {
		if err := parent.validate(); err != nil {
			return nil, err
		}
	}
	if clips == nil {
		return parent, nil
	}
	var current *GeometryPath
	if parent != nil {
		cp := slices.Clone(*parent)
		current = &cp
	}
	for _, clip := range clips.Clip {
		var areaUnion GeometryPath
		hasArea := false
		for _, area := range clip.Area {
			areaCTM := matrix.Multiply(NewMatrix(area.CTM))
			for _, pathObj := range area.Path {
				part, err := b.clipAreaPath(r, pathObj, area.DrawParam, areaCTM)
				if err != nil {
					return nil, err
				}
				if len(part) == 0 {
					continue
				}
				if !hasArea {
					areaUnion = part
					hasArea = true
				} else {
					areaUnion, err = b.Combine(areaUnion, part, GeometryUnion)
					if err != nil {
						return nil, err
					}
				}
			}
			for _, textObj := range area.Text {
				part, err := b.clipAreaText(r, textObj, area.DrawParam, areaCTM)
				if err != nil {
					return nil, err
				}
				if len(part) == 0 {
					continue
				}
				if !hasArea {
					areaUnion = part
					hasArea = true
				} else {
					areaUnion, err = b.Combine(areaUnion, part, GeometryUnion)
					if err != nil {
						return nil, err
					}
				}
			}
		}
		if !hasArea || len(areaUnion) == 0 {
			empty := GeometryPath{}
			return &empty, nil
		}
		if current == nil {
			cp := areaUnion
			current = &cp
		} else {
			inter, err := clipGeometry(b, *current, &areaUnion)
			if err != nil {
				return nil, err
			}
			if len(inter) == 0 {
				empty := GeometryPath{}
				return &empty, nil
			}
			current = &inter
		}
	}
	return current, nil
}

// clipAreaPath 构建单个路径裁剪轮廓并应用区域变换与嵌套对象裁剪
// 入参: r 渲染器, obj 裁剪路径, drawParam 区域绘制参数, parent 区域变换
// 返回: GeometryPath 页面坐标裁剪轮廓, error 几何错误
func (b DefaultBackend) clipAreaPath(r *Renderer, obj PathObject, drawParam string, parent Matrix) (GeometryPath, error) {
	if obj.Visible != nil && !*obj.Visible {
		return nil, nil
	}
	box, _ := ParseBox(obj.Boundary)
	local := NewMatrix(obj.CTM)
	m := parent.Multiply(TranslationMatrix(box.X, box.Y)).Multiply(local)
	subClip, err := r.objectGeometryClip(obj.Clips, obj.Boundary, local, RenderState{Parent: &parent, BoundaryInCTM: true})
	if err != nil {
		return nil, err
	}
	raw, err := ParseGeometryPath(obj.AbbreviatedData)
	if err != nil {
		return nil, err
	}
	var result GeometryPath
	stroke := obj.Stroke != nil && *obj.Stroke
	fill := obj.Fill != nil && *obj.Fill || !stroke
	if fill && len(raw) > 0 {
		closed := geometryClose(raw)
		if obj.Rule == "Even-Odd" {
			closed, err = b.Normalize(closed, true)
			if err != nil {
				return nil, err
			}
		}
		result = closed
	}
	if stroke && len(raw) > 0 {
		dp := r.drawParamDefaults(obj.DrawParam, r.drawParamDefaults(drawParam, nil))
		options := StrokeOptions{Width: defaultPathLineWidth, Cap: "Butt", Join: "Miter", MiterLimit: defaultMiterLimit}
		if dp != nil {
			if dp.LineWidth > 0 || dp.LineWidthSet {
				options.Width = dp.LineWidth
			}
			if dp.Cap != "" {
				options.Cap = dp.Cap
			}
			if dp.Join != "" {
				options.Join = dp.Join
			}
			if dp.MiterLimit > 0 || dp.MiterLimitSet {
				options.MiterLimit = dp.MiterLimit
				options.MiterLimitSet = dp.MiterLimitSet
			}
			options.Dashes = parseFloats(dp.DashPattern)
			if dp.DashOffset != nil {
				options.DashOffset = *dp.DashOffset
			}
		}
		if obj.LineWidth > 0 || obj.LineWidthSet {
			options.Width = obj.LineWidth
		}
		if obj.Cap != "" {
			options.Cap = obj.Cap
		}
		if obj.Join != "" {
			options.Join = obj.Join
		}
		if obj.MiterLimit > 0 || obj.MiterLimitSet {
			options.MiterLimit = obj.MiterLimit
			options.MiterLimitSet = obj.MiterLimitSet
		}
		if obj.DashPattern != "" || obj.DashPatternSet {
			options.Dashes = parseFloats(obj.DashPattern)
		}
		if obj.DashOffset != nil {
			options.DashOffset = *obj.DashOffset
		}
		if scale := math.Sqrt(math.Abs(m.a*m.d - m.b*m.c)); scale > 0 {
			options.Width = r.deviceLineWidth(options.Width*scale) / scale
		} else {
			options.Width = r.deviceLineWidth(options.Width)
		}
		stroked, err := b.Stroke(raw, options)
		if err != nil {
			return nil, err
		}
		if len(result) == 0 {
			result = stroked
		} else if len(stroked) > 0 {
			result, err = b.Combine(result, stroked, GeometryUnion)
			if err != nil {
				return nil, err
			}
		}
	}
	if len(result) == 0 {
		return nil, nil
	}
	result, err = b.Transform(result, m)
	if err != nil {
		return nil, err
	}
	return clipGeometry(b, result, subClip)
}

// clipAreaText 构建单个文字裁剪轮廓并应用区域变换与嵌套对象裁剪
// 入参: r 渲染器, obj 裁剪文字, drawParam 区域绘制参数, parent 区域变换
// 返回: GeometryPath 页面坐标裁剪轮廓, error 字体或几何错误
func (b DefaultBackend) clipAreaText(r *Renderer, obj TextObject, drawParam string, parent Matrix) (GeometryPath, error) {
	if obj.Visible != nil && !*obj.Visible {
		return nil, nil
	}
	local := NewMatrix(obj.CTM)
	subClip, err := r.objectGeometryClip(obj.Clips, obj.Boundary, local, RenderState{Parent: &parent, BoundaryInCTM: true})
	if err != nil {
		return nil, err
	}
	clean := obj
	clean.Clips = nil
	clean.Alpha = nil
	clean.FillColor = nil
	clean.StrokeColor = nil
	positioned, err := r.positionText(clean, RenderState{Defaults: r.drawParamDefaults(drawParam, nil), Parent: &parent, BoundaryInCTM: true}, false)
	if err != nil {
		return nil, err
	}
	shouldFill := obj.Fill == nil || *obj.Fill
	shouldStroke := obj.Stroke != nil && *obj.Stroke
	var result GeometryPath
	var strokeOpts StrokeOptions
	if shouldStroke {
		_, linear := renderObjectMatrix(obj.Boundary, local, RenderState{Parent: &parent, BoundaryInCTM: true})
		c := &semanticCompiler{renderer: r, geometry: b}
		style := c.objectStyle(obj.pathStyle(), r.drawParamDefaults(drawParam, nil), linear)
		strokeOpts = style.options
	}
	for _, g := range positioned.Glyphs {
		if len(g.Path) == 0 {
			continue
		}
		if shouldFill {
			if len(result) == 0 {
				result = g.Path
			} else {
				result, err = b.Combine(result, g.Path, GeometryUnion)
				if err != nil {
					return nil, err
				}
			}
		}
		if shouldStroke {
			stroked, err := b.Stroke(g.Path, strokeOpts)
			if err != nil {
				return nil, err
			}
			if len(stroked) > 0 {
				if len(result) == 0 {
					result = stroked
				} else {
					result, err = b.Combine(result, stroked, GeometryUnion)
					if err != nil {
						return nil, err
					}
				}
			}
		}
	}
	if len(result) == 0 {
		return nil, nil
	}
	return clipGeometry(b, result, subClip)
}
