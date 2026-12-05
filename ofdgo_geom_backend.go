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
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/xiaoqidun/gfxgo"
)

// 路径填充区域的交集、并集、差集和异或运算
const (
	GeometryIntersect GeometryOperation = iota
	GeometryUnion
	GeometrySubtract
	GeometryXor
)

// 几何路径连通分量分治阈值与包围盒重叠容差
const (
	geometrySplitThreshold = 64
	geometryOverlapEpsilon = 1e-4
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

// geometrySubpath 保存按Move拆分的单个子路径及其保守包围盒
type geometrySubpath struct {
	path      GeometryPath
	box       Box
	fromRight bool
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

// Curves 在输出边界将椭圆弧转换为高精度三次贝塞尔曲线，其他指令保持原样
// 入参: path 页面路径
// 返回: GeometryPath 贝塞尔路径, error 路径错误
func (DefaultBackend) Curves(path GeometryPath) (GeometryPath, error) {
	if err := path.validate(); err != nil {
		return nil, err
	}
	for _, seg := range path {
		if seg.Verb == GeometryArc {
			return path.Curves(0.001)
		}
	}
	return slices.Clone(path), nil
}

// Path 解析对象的标准紧缩路径并转换到页面坐标
// 入参: object 路径对象
// 返回: GeometryPath 页面路径, error 无效路径错误
func (b DefaultBackend) Path(object PathObject) (GeometryPath, error) {
	if object.Boundary == "0 0 1 1" && object.CTM == "" {
		path, err := ParseGeometryPath(object.AbbreviatedData)
		if err != nil || len(path) == 0 {
			return path, err
		}
		hasArc := false
		for _, s := range path {
			if s.Verb == GeometryArc {
				hasArc = true
				break
			}
		}
		if !hasArc {
			var start Point
			for i := range path {
				if path[i].Verb == GeometryMove {
					start = path[i].End
				} else if path[i].Verb == GeometryClose {
					path[i].End = start
				}
			}
			return path, nil
		}
		return path.Transform(IdentityMatrix())
	}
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
	if geometryEqual(matrix.a*matrix.d-matrix.b*matrix.c, 0) {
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
func (b DefaultBackend) Normalize(path GeometryPath, evenOdd bool) (GeometryPath, error) {
	if len(path) == 0 {
		return nil, nil
	}
	if len(path) > geometrySplitThreshold {
		subs, err := geometrySplitSubpaths(path, false)
		if err != nil {
			return nil, err
		}
		if len(subs) > 1 {
			groups := geometryConnectedComponents(subs)
			if len(groups) > 1 {
				out := make(GeometryPath, 0, len(path))
				for _, group := range groups {
					var part GeometryPath
					if len(group) == 1 {
						part = subs[group[0]].path
					} else {
						for _, idx := range group {
							part = append(part, subs[idx].path...)
						}
					}
					norm, err := normalizeSingleGfx(part, evenOdd)
					if err != nil {
						return nil, err
					}
					out = append(out, norm...)
				}
				return out, nil
			}
		}
	}
	return normalizeSingleGfx(path, evenOdd)
}

// Combine 计算两个非零填充区域的布尔运算
// 入参: left 左路径, right 右路径, operation 运算类型
// 返回: GeometryPath 结果路径, error 运算错误
func (b DefaultBackend) Combine(left, right GeometryPath, operation GeometryOperation) (GeometryPath, error) {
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
	if len(left) == 0 {
		if op == gfxgo.BoolUnion || op == gfxgo.BoolXor {
			return b.Normalize(right, false)
		}
		return nil, right.validate()
	}
	if len(right) == 0 {
		if op == gfxgo.BoolIntersect {
			return nil, left.validate()
		}
		return b.Normalize(left, false)
	}
	if len(left)+len(right) > geometrySplitThreshold {
		leftSubs, err := geometrySplitSubpaths(left, false)
		if err != nil {
			return nil, err
		}
		rightSubs, err := geometrySplitSubpaths(right, true)
		if err != nil {
			return nil, err
		}
		if len(leftSubs) == 0 {
			if op == gfxgo.BoolUnion || op == gfxgo.BoolXor {
				return b.Normalize(right, false)
			}
			return nil, nil
		}
		if len(rightSubs) == 0 {
			if op == gfxgo.BoolIntersect {
				return nil, nil
			}
			return b.Normalize(left, false)
		}
		if len(leftSubs)+len(rightSubs) > 1 {
			all := make([]geometrySubpath, 0, len(leftSubs)+len(rightSubs))
			all = append(all, leftSubs...)
			all = append(all, rightSubs...)
			groups := geometryConnectedComponents(all)
			if len(groups) > 1 {
				var out GeometryPath
				for _, group := range groups {
					var subL, subR GeometryPath
					for _, idx := range group {
						if all[idx].fromRight {
							subR = append(subR, all[idx].path...)
						} else {
							subL = append(subL, all[idx].path...)
						}
					}
					var part GeometryPath
					switch {
					case len(subL) == 0:
						if op == gfxgo.BoolUnion || op == gfxgo.BoolXor {
							part, err = normalizeSingleGfx(subR, false)
						}
					case len(subR) == 0:
						if op != gfxgo.BoolIntersect {
							part, err = normalizeSingleGfx(subL, false)
						}
					default:
						part, err = combineSingleGfx(subL, subR, op)
					}
					if err != nil {
						return nil, err
					}
					out = append(out, part...)
				}
				return out, nil
			}
		}
	}
	return combineSingleGfx(left, right, op)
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
	gp, err := geometryToGfxPath(path)
	if err != nil {
		return nil, err
	}
	if gp.Empty() {
		return nil, nil
	}
	style := gfxStrokeStyleFromOptions(options)
	if style.Tolerance <= 0 {
		style.Tolerance = 0.005
	}
	outline, err := gfxgo.StrokePath(gp, style)
	if err != nil {
		return nil, err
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
	positioned, err := r.positionText(clean, RenderState{Defaults: r.drawParamDefaults(drawParam, nil), Parent: &parent, BoundaryInCTM: true}, textPosGlyphsOnly)
	if err != nil {
		return nil, err
	}
	shouldFill := obj.Fill == nil || *obj.Fill
	shouldStroke := obj.Stroke != nil && *obj.Stroke
	var result GeometryPath
	var strokeOpts StrokeOptions
	if shouldStroke {
		_, linear := renderObjectMatrix(obj.Boundary, local, RenderState{Parent: &parent, BoundaryInCTM: true})
		c := semanticCompiler{renderer: r, geometry: b}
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
		if len(path) == 0 {
			return nil, nil
		}
		rectRight, rectBottom := rect.X+rect.W, rect.Y+rect.H
		contained := true
		hasArc := false
		minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
		for _, segment := range path {
			if segment.Verb == GeometryArc {
				contained = false
				hasArc = true
				break
			}
			if segment.Verb == GeometryClose {
				continue
			}
			points := [3]Point{segment.End, segment.Control1, segment.Control2}
			count := 1
			if segment.Verb == GeometryQuad {
				count = 2
			} else if segment.Verb == GeometryCubic {
				count = 3
			}
			for _, point := range points[:count] {
				if point.X < minX {
					minX = point.X
				}
				if point.X > maxX {
					maxX = point.X
				}
				if point.Y < minY {
					minY = point.Y
				}
				if point.Y > maxY {
					maxY = point.Y
				}
				if contained && (point.X < rect.X || point.Y < rect.Y || point.X > rectRight || point.Y > rectBottom) {
					contained = false
				}
			}
		}
		if !hasArc {
			if contained {
				return path, nil
			}
			if maxX <= rect.X || minX >= rectRight || maxY <= rect.Y || minY >= rectBottom {
				return nil, nil
			}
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

// geometryBoxesOverlap 判断两个轴对齐包围盒在容差内是否重叠
// 入参: a 首包围盒, b 次包围盒, eps 容差
// 返回: bool 是否重叠
func geometryBoxesOverlap(a, b Box, eps float64) bool {
	return a.X <= b.X+b.W+eps && a.X+a.W+eps >= b.X && a.Y <= b.Y+b.H+eps && a.Y+a.H+eps >= b.Y
}

// geometryBoxContains 判断外层包围盒是否完整包含内层包围盒
// 入参: outer 外层包围盒, inner 内层包围盒
// 返回: bool 是否完全包含
func geometryBoxContains(outer, inner Box) bool {
	return outer.X <= inner.X && outer.Y <= inner.Y && outer.X+outer.W >= inner.X+inner.W && outer.Y+outer.H >= inner.Y+inner.H
}

// geometryBoxUnion 合并两个轴对齐包围盒
// 入参: a 首包围盒, b 次包围盒, hasA 首包围盒是否有效
// 返回: Box 合并后的包围盒
func geometryBoxUnion(a, b Box, hasA bool) Box {
	if !hasA {
		return b
	}
	minX := min(a.X, b.X)
	minY := min(a.Y, b.Y)
	maxX := max(a.X+a.W, b.X+b.W)
	maxY := max(a.Y+a.H, b.Y+b.H)
	return Box{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}
}

// geometryFastBounds 单遍校验并计算路径的保守包围盒，无弧线时直接取控制点凸包
// 入参: path 页面路径
// 返回: Box 保守包围盒, error 路径校验错误
func geometryFastBounds(path GeometryPath) (Box, error) {
	if len(path) == 0 {
		return Box{}, nil
	}
	minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	started := false
	hasArc := false
	for _, s := range path {
		switch s.Verb {
		case GeometryMove:
			if !finite(s.End.X) || !finite(s.End.Y) {
				return Box{}, fmt.Errorf("non-finite geometry coordinate")
			}
			started = true
			minX, minY = min(minX, s.End.X), min(minY, s.End.Y)
			maxX, maxY = max(maxX, s.End.X), max(maxY, s.End.Y)
		case GeometryLine:
			if !started {
				return Box{}, fmt.Errorf("geometry path must start with move")
			}
			if !finite(s.End.X) || !finite(s.End.Y) {
				return Box{}, fmt.Errorf("non-finite geometry coordinate")
			}
			minX, minY = min(minX, s.End.X), min(minY, s.End.Y)
			maxX, maxY = max(maxX, s.End.X), max(maxY, s.End.Y)
		case GeometryQuad:
			if !started {
				return Box{}, fmt.Errorf("geometry path must start with move")
			}
			if !finite(s.End.X) || !finite(s.End.Y) || !finite(s.Control1.X) || !finite(s.Control1.Y) {
				return Box{}, fmt.Errorf("non-finite geometry coordinate")
			}
			minX = min(minX, min(s.End.X, s.Control1.X))
			minY = min(minY, min(s.End.Y, s.Control1.Y))
			maxX = max(maxX, max(s.End.X, s.Control1.X))
			maxY = max(maxY, max(s.End.Y, s.Control1.Y))
		case GeometryCubic:
			if !started {
				return Box{}, fmt.Errorf("geometry path must start with move")
			}
			if !finite(s.End.X) || !finite(s.End.Y) || !finite(s.Control1.X) || !finite(s.Control1.Y) || !finite(s.Control2.X) || !finite(s.Control2.Y) {
				return Box{}, fmt.Errorf("non-finite geometry coordinate")
			}
			minX = min(minX, min(s.End.X, min(s.Control1.X, s.Control2.X)))
			minY = min(minY, min(s.End.Y, min(s.Control1.Y, s.Control2.Y)))
			maxX = max(maxX, max(s.End.X, max(s.Control1.X, s.Control2.X)))
			maxY = max(maxY, max(s.End.Y, max(s.Control1.Y, s.Control2.Y)))
		case GeometryArc:
			if !started {
				return Box{}, fmt.Errorf("geometry path must start with move")
			}
			if !finite(s.RadiusX) || !finite(s.RadiusY) || !finite(s.Rotation) || s.RadiusX < 0 || s.RadiusY < 0 || !finite(s.End.X) || !finite(s.End.Y) {
				return Box{}, fmt.Errorf("invalid arc parameters")
			}
			hasArc = true
		case GeometryClose:
			if !started {
				return Box{}, fmt.Errorf("geometry path must start with move")
			}
		default:
			return Box{}, fmt.Errorf("unsupported geometry command %d", s.Verb)
		}
	}
	if hasArc {
		return path.Bounds()
	}
	if !started || !finite(maxX-minX) || !finite(maxY-minY) {
		return Box{}, fmt.Errorf("geometry bounds overflow")
	}
	return Box{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}, nil
}

// geometrySplitSubpaths 单遍校验路径并按Move拆分为带保守包围盒的子路径切片
// 入参: path 源几何路径, fromRight 是否归属右操作数
// 返回: []geometrySubpath 子路径列表, error 路径校验错误
func geometrySplitSubpaths(path GeometryPath, fromRight bool) ([]geometrySubpath, error) {
	if len(path) == 0 {
		return nil, nil
	}
	if path[0].Verb != GeometryMove {
		return nil, fmt.Errorf("geometry path must start with move")
	}
	var subs []geometrySubpath
	start := 0
	minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	hasArc := false
	flush := func(end int) error {
		sub := path[start:end]
		if len(sub) < 2 {
			return nil
		}
		var box Box
		if hasArc {
			var err error
			box, err = sub.Bounds()
			if err != nil {
				return err
			}
		} else {
			if !finite(maxX-minX) || !finite(maxY-minY) {
				return fmt.Errorf("geometry bounds overflow")
			}
			box = Box{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}
		}
		subs = append(subs, geometrySubpath{path: sub, box: box, fromRight: fromRight})
		return nil
	}
	for i, s := range path {
		switch s.Verb {
		case GeometryMove:
			if !finite(s.End.X) || !finite(s.End.Y) {
				return nil, fmt.Errorf("non-finite geometry coordinate")
			}
			if i > 0 {
				if err := flush(i); err != nil {
					return nil, err
				}
			}
			start = i
			minX, maxX = s.End.X, s.End.X
			minY, maxY = s.End.Y, s.End.Y
			hasArc = false
		case GeometryLine:
			if !finite(s.End.X) || !finite(s.End.Y) {
				return nil, fmt.Errorf("non-finite geometry coordinate")
			}
			minX, minY = min(minX, s.End.X), min(minY, s.End.Y)
			maxX, maxY = max(maxX, s.End.X), max(maxY, s.End.Y)
		case GeometryQuad:
			if !finite(s.End.X) || !finite(s.End.Y) || !finite(s.Control1.X) || !finite(s.Control1.Y) {
				return nil, fmt.Errorf("non-finite geometry coordinate")
			}
			minX = min(minX, min(s.End.X, s.Control1.X))
			minY = min(minY, min(s.End.Y, s.Control1.Y))
			maxX = max(maxX, max(s.End.X, s.Control1.X))
			maxY = max(maxY, max(s.End.Y, s.Control1.Y))
		case GeometryCubic:
			if !finite(s.End.X) || !finite(s.End.Y) || !finite(s.Control1.X) || !finite(s.Control1.Y) || !finite(s.Control2.X) || !finite(s.Control2.Y) {
				return nil, fmt.Errorf("non-finite geometry coordinate")
			}
			minX = min(minX, min(s.End.X, min(s.Control1.X, s.Control2.X)))
			minY = min(minY, min(s.End.Y, min(s.Control1.Y, s.Control2.Y)))
			maxX = max(maxX, max(s.End.X, max(s.Control1.X, s.Control2.X)))
			maxY = max(maxY, max(s.End.Y, max(s.Control1.Y, s.Control2.Y)))
		case GeometryArc:
			if !finite(s.RadiusX) || !finite(s.RadiusY) || !finite(s.Rotation) || s.RadiusX < 0 || s.RadiusY < 0 || !finite(s.End.X) || !finite(s.End.Y) {
				return nil, fmt.Errorf("invalid arc parameters")
			}
			hasArc = true
		case GeometryClose:
		default:
			return nil, fmt.Errorf("unsupported geometry command %d", s.Verb)
		}
	}
	if err := flush(len(path)); err != nil {
		return nil, err
	}
	return subs, nil
}

// geometryConnectedComponents 按包围盒扫描重叠关系划分独立连通分量
// 入参: subs 子路径列表
// 返回: [][]int 各连通分量包含的原下标集合
func geometryConnectedComponents(subs []geometrySubpath) [][]int {
	n := len(subs)
	if n <= 1 {
		if n == 0 {
			return nil
		}
		return [][]int{{0}}
	}
	order := make([]int, n)
	parent := make([]int, n)
	for i := range n {
		order[i] = i
		parent[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		if c := cmp.Compare(subs[a].box.X, subs[b].box.X); c != 0 {
			return c
		}
		return cmp.Compare(subs[a].box.Y, subs[b].box.Y)
	})
	find := func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	for i := range n {
		ia := order[i]
		ba := subs[ia].box
		maxXA := ba.X + ba.W + geometryOverlapEpsilon
		minYA := ba.Y - geometryOverlapEpsilon
		maxYA := ba.Y + ba.H + geometryOverlapEpsilon
		for j := i + 1; j < n; j++ {
			ib := order[j]
			bb := subs[ib].box
			if bb.X > maxXA {
				break
			}
			if bb.Y+bb.H < minYA || bb.Y > maxYA {
				continue
			}
			ra, rb := find(ia), find(ib)
			if ra != rb {
				parent[rb] = ra
			}
		}
	}
	rootToComp := make([]int, n)
	for i := range rootToComp {
		rootToComp[i] = -1
	}
	var groups [][]int
	for i := range n {
		r := find(i)
		ci := rootToComp[r]
		if ci < 0 {
			ci = len(groups)
			rootToComp[r] = ci
			groups = append(groups, nil)
		}
		groups[ci] = append(groups[ci], i)
	}
	return groups
}

// geometryConvexNormalize 对单圈非退化凸多边形直接输出标准正向轮廓，免去平面求交
// 入参: gp 不可变矢量路径
// 返回: GeometryPath 规范轮廓, bool 是否命中凸多边形快路径
func geometryConvexNormalize(gp gfxgo.Path) (GeometryPath, bool) {
	pts, ok := gp.ConvexPolygon()
	if !ok || len(pts) < 3 {
		return nil, false
	}
	area2 := 0.0
	for i := range pts {
		next := pts[(i+1)%len(pts)]
		area2 += pts[i].X*next.Y - next.X*pts[i].Y
	}
	if !finite(area2) || math.Abs(area2) <= 1e-12 {
		return nil, false
	}
	out := make(GeometryPath, 0, len(pts)+1)
	if area2 > 0 {
		out = append(out, GeometrySegment{Verb: GeometryMove, End: Point{X: pts[0].X, Y: pts[0].Y}})
		for i := 1; i < len(pts); i++ {
			out = append(out, GeometrySegment{Verb: GeometryLine, End: Point{X: pts[i].X, Y: pts[i].Y}})
		}
	} else {
		last := len(pts) - 1
		out = append(out, GeometrySegment{Verb: GeometryMove, End: Point{X: pts[last].X, Y: pts[last].Y}})
		for i := last - 1; i >= 0; i-- {
			out = append(out, GeometrySegment{Verb: GeometryLine, End: Point{X: pts[i].X, Y: pts[i].Y}})
		}
	}
	out = append(out, GeometrySegment{Verb: GeometryClose})
	return out, true
}

// normalizeSingleGfx 对单个连通分量执行凸多边形快速归整或平面布尔归整
// 入参: path 几何路径, evenOdd 是否采用奇偶规则
// 返回: GeometryPath 标准非零轮廓, error 几何错误
func normalizeSingleGfx(path GeometryPath, evenOdd bool) (GeometryPath, error) {
	gp, err := geometryToGfxPath(path)
	if err != nil || gp.Empty() {
		return nil, err
	}
	if norm, ok := geometryConvexNormalize(gp); ok {
		return norm, nil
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

// combineSingleGfx 对单个连通分量执行gfxgo布尔集合运算
// 入参: left 左路径, right 右路径, op 布尔运算类型
// 返回: GeometryPath 结果路径, error 几何错误
func combineSingleGfx(left, right GeometryPath, op gfxgo.BoolOp) (GeometryPath, error) {
	a, err := geometryToGfxPath(left)
	if err != nil {
		return nil, err
	}
	b, err := geometryToGfxPath(right)
	if err != nil {
		return nil, err
	}
	res, err := gfxgo.Combine(a, b, op, 0.01)
	if err != nil || res.Empty() {
		return nil, err
	}
	return gfxPathToGeometry(res), nil
}

// validateStrokeOptions 校验描边选项的合法性
// 入参: options 描边样式
// 返回: error 参数错误
func validateStrokeOptions(options StrokeOptions) error {
	if !finite(options.Width) || options.Width <= 0 || !finite(options.Tolerance) || options.Tolerance < 0 || !finite(options.DashOffset) || !finite(options.MiterLimit) || options.MiterLimit < 0 {
		return fmt.Errorf("invalid stroke width or tolerance")
	}
	if options.Cap != "" && options.Cap != "Butt" && options.Cap != "Round" && options.Cap != "Square" {
		return fmt.Errorf("invalid stroke cap %q", options.Cap)
	}
	if options.Join != "" && options.Join != "Miter" && options.Join != "Round" && options.Join != "Bevel" {
		return fmt.Errorf("invalid stroke join %q", options.Join)
	}
	for _, dash := range options.Dashes {
		if !finite(dash) || dash < 0 {
			return fmt.Errorf("invalid stroke dash")
		}
	}
	return nil
}

// geometryToGfxPath 单遍校验并将页面坐标GeometryPath转换为不可变gfxgo.Path
// 入参: path 几何路径
// 返回: gfxgo.Path 矢量路径, error 路径校验错误
func geometryToGfxPath(path GeometryPath) (gfxgo.Path, error) {
	if len(path) == 0 {
		return gfxgo.Path{}, nil
	}
	var b gfxgo.PathBuilder
	started := false
	for _, s := range path {
		switch s.Verb {
		case GeometryMove:
			started = true
			if !finite(s.End.X) || !finite(s.End.Y) {
				return gfxgo.Path{}, fmt.Errorf("non-finite geometry coordinate")
			}
			b.MoveTo(gfxgo.Pt(s.End.X, s.End.Y))
		case GeometryLine:
			if !started {
				return gfxgo.Path{}, fmt.Errorf("geometry path must start with move")
			}
			if !finite(s.End.X) || !finite(s.End.Y) {
				return gfxgo.Path{}, fmt.Errorf("non-finite geometry coordinate")
			}
			b.LineTo(gfxgo.Pt(s.End.X, s.End.Y))
		case GeometryQuad:
			if !started {
				return gfxgo.Path{}, fmt.Errorf("geometry path must start with move")
			}
			if !finite(s.End.X) || !finite(s.End.Y) || !finite(s.Control1.X) || !finite(s.Control1.Y) {
				return gfxgo.Path{}, fmt.Errorf("non-finite geometry coordinate")
			}
			b.QuadTo(gfxgo.Pt(s.Control1.X, s.Control1.Y), gfxgo.Pt(s.End.X, s.End.Y))
		case GeometryCubic:
			if !started {
				return gfxgo.Path{}, fmt.Errorf("geometry path must start with move")
			}
			if !finite(s.End.X) || !finite(s.End.Y) || !finite(s.Control1.X) || !finite(s.Control1.Y) || !finite(s.Control2.X) || !finite(s.Control2.Y) {
				return gfxgo.Path{}, fmt.Errorf("non-finite geometry coordinate")
			}
			b.CubicTo(gfxgo.Pt(s.Control1.X, s.Control1.Y), gfxgo.Pt(s.Control2.X, s.Control2.Y), gfxgo.Pt(s.End.X, s.End.Y))
		case GeometryArc:
			if !finite(s.RadiusX) || !finite(s.RadiusY) || !finite(s.Rotation) || s.RadiusX < 0 || s.RadiusY < 0 {
				return gfxgo.Path{}, fmt.Errorf("invalid arc parameters")
			}
			if !started {
				return gfxgo.Path{}, fmt.Errorf("geometry path must start with move")
			}
			if !finite(s.End.X) || !finite(s.End.Y) {
				return gfxgo.Path{}, fmt.Errorf("non-finite geometry coordinate")
			}
			b.ArcTo(s.RadiusX, s.RadiusY, s.Rotation, s.Large, s.Sweep, gfxgo.Pt(s.End.X, s.End.Y))
		case GeometryClose:
			if !started {
				return gfxgo.Path{}, fmt.Errorf("geometry path must start with move")
			}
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

// gfxBoldGlyphPath 直接在gfxgo路径空间内完成伪粗体圆角描边与并集，免去中间路径往返转换
// 入参: path 原始字形轮廓, width 伪粗体描边宽度
// 返回: GeometryPath 加粗后的字形轮廓, error 几何错误
func gfxBoldGlyphPath(path GeometryPath, width float64) (GeometryPath, error) {
	if !finite(width) || width <= 0 {
		return nil, fmt.Errorf("invalid stroke width or tolerance")
	}
	gp, err := geometryToGfxPath(path)
	if err != nil || gp.Empty() {
		return nil, err
	}
	tol := max(0.015, width*0.08)
	outline, err := gfxgo.StrokePath(gp, gfxgo.StrokeStyle{
		Width:      width,
		Cap:        gfxgo.CapRound,
		Join:       gfxgo.JoinRound,
		MiterLimit: new(defaultMiterLimit),
		Tolerance:  tol,
	})
	if err != nil {
		return nil, err
	}
	res, err := gfxgo.Combine(gp, outline, gfxgo.BoolUnion, tol)
	if err != nil || res.Empty() {
		return nil, err
	}
	return gfxPathToGeometry(res), nil
}

// gfxStrokeStyleFromOptions 将OFD描边参数转换为gfxgo.StrokeStyle
// 入参: options 公共描边参数
// 返回: gfxgo.StrokeStyle 引擎描边样式
func gfxStrokeStyleFromOptions(options StrokeOptions) gfxgo.StrokeStyle {
	style := gfxgo.StrokeStyle{
		Width:     options.Width,
		Cap:       gfxgo.CapButt,
		Join:      gfxgo.JoinMiter,
		Tolerance: options.Tolerance,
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
	if options.MiterLimitSet || options.MiterLimit > 0 {
		style.MiterLimit = new(options.MiterLimit)
	} else {
		style.MiterLimit = new(defaultMiterLimit)
	}
	if len(options.Dashes) > 0 {
		style.DashOffset, style.Dashes = normalizeDashPattern(options.DashOffset, options.Dashes)
	}
	return style
}
