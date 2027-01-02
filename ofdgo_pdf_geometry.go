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
	"fmt"
	"image/color"
	"math"
	"slices"
	"strconv"

	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	"github.com/xiaoqidun/pdfgo"
)

// pdfPointBounds 逐点汇总边界，不保留文字或路径的临时坐标数组
type pdfPointBounds struct {
	minX, minY, maxX, maxY float64
	found                  bool
}

// pdfClipPath 保存导入器只读的裁剪几何，不缓存对象位移或文字裁剪
type pdfClipPath struct {
	box  Box
	data string
	path *[1]PathObject
}

// pdfGeometryPath 直接转换PDF路径坐标，不经文本编码或曲线展平
// 入参: ctx 取消Context, source PDF路径, matrix 坐标变换
// 返回: GeometryPath 独立几何路径, error 指令、坐标或取消错误
func pdfGeometryPath(ctx context.Context, source pdfgo.Path, matrix pdfgo.Matrix) (GeometryPath, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := make(GeometryPath, len(source.Ops))
	ptOff := 0
	for i, op := range source.Ops {
		if i&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		var count int
		switch op {
		case pdfgo.PathMoveTo:
			path[i].Verb, count = GeometryMove, 1
		case pdfgo.PathLineTo:
			path[i].Verb, count = GeometryLine, 1
		case pdfgo.PathCurveTo:
			path[i].Verb, count = GeometryCubic, 3
		case pdfgo.PathClose:
			path[i].Verb = GeometryClose
		default:
			return nil, fmt.Errorf("invalid PDF path operator %d", op)
		}
		if ptOff+count > len(source.Points) {
			return nil, fmt.Errorf("invalid PDF path operands for %d", op)
		}
		if count == 1 {
			pt := matrix.Apply(source.Points[ptOff])
			path[i].End = Point{X: pt.X, Y: pt.Y}
		} else if count == 3 {
			c1 := matrix.Apply(source.Points[ptOff])
			c2 := matrix.Apply(source.Points[ptOff+1])
			end := matrix.Apply(source.Points[ptOff+2])
			path[i].Control1 = Point{X: c1.X, Y: c1.Y}
			path[i].Control2 = Point{X: c2.X, Y: c2.Y}
			path[i].End = Point{X: end.X, Y: end.Y}
		}
		ptOff += count
	}
	if err := path.validate(); err != nil {
		return nil, err
	}
	return path, ctx.Err()
}

// pdfGlyphPath 将字形轮廓变换到PDF页面坐标，二次曲线精确转换为三次曲线
// 入参: outline 字形轮廓, matrix 字形到页面的变换
// 返回: pdfgo.Path 页面路径, error 非字体轮廓指令
func pdfGlyphPath(outline GeometryPath, matrix pdfgo.Matrix) (pdfgo.Path, error) {
	path := pdfgo.Path{Ops: make([]pdfgo.PathOp, 0, len(outline)), Points: make([]pdfgo.Point, 0, len(outline)*2)}
	var current, start Point
	point := func(p Point) pdfgo.Point { return matrix.Apply(pdfgo.Point{X: p.X, Y: p.Y}) }
	for _, segment := range outline {
		switch segment.Verb {
		case GeometryMove:
			start = segment.End
			path.Ops = append(path.Ops, pdfgo.PathMoveTo)
			path.Points = append(path.Points, point(segment.End))
		case GeometryLine:
			path.Ops = append(path.Ops, pdfgo.PathLineTo)
			path.Points = append(path.Points, point(segment.End))
		case GeometryQuad:
			c1 := Point{X: current.X + (segment.Control1.X-current.X)*2/3, Y: current.Y + (segment.Control1.Y-current.Y)*2/3}
			c2 := Point{X: segment.End.X + (segment.Control1.X-segment.End.X)*2/3, Y: segment.End.Y + (segment.Control1.Y-segment.End.Y)*2/3}
			path.Ops = append(path.Ops, pdfgo.PathCurveTo)
			path.Points = append(path.Points, point(c1), point(c2), point(segment.End))
		case GeometryCubic:
			path.Ops = append(path.Ops, pdfgo.PathCurveTo)
			path.Points = append(path.Points, point(segment.Control1), point(segment.Control2), point(segment.End))
		case GeometryClose:
			path.Ops = append(path.Ops, pdfgo.PathClose)
			current = start
			continue
		default:
			return pdfgo.Path{}, fmt.Errorf("unsupported PDF glyph geometry verb %d", segment.Verb)
		}
		current = segment.End
	}
	return path, nil
}

// pdfRoundMM 将常规毫米浮点字段量化至纳米级6位小数，极小非零值保持原精度避免退化为零
// 入参: v 毫米浮点数值
// 返回: float64 量化后的毫米数值
func pdfRoundMM(v float64) float64 {
	if v == 0 || !finite(v) || math.Abs(v) >= 1e9 || math.Abs(v) < 1e-3 {
		return v
	}
	return math.Round(v*1e6) / 1e6
}

// pdfNumbers 按纳米级毫米精度序列化OFD数值，去尾零并消除负零
// 入参: values 数值列表
// 返回: string 空格分隔的数值
func pdfNumbers(values ...float64) string {
	if len(values) == 1 {
		return codecpdf.FormatMM(values[0])
	}
	var buffer [128]byte
	data := buffer[:0]
	for n, v := range values {
		if n != 0 {
			data = append(data, ' ')
		}
		data = codecpdf.AppendMM(data, v)
	}
	return string(data)
}

// pdfMatrixNumbers 序列化6参数OFD变换矩阵，平移分量用纳米级毫米格式，极小线性缩放分量保留7位有效数字防止退化
// 入参: values 6参数仿射矩阵分量
// 返回: string 空格分隔的矩阵字符串
func pdfMatrixNumbers(values ...float64) string {
	var buffer [128]byte
	data := buffer[:0]
	for n, v := range values {
		if n != 0 {
			data = append(data, ' ')
		}
		if n < 4 && v != 0 && math.Abs(v) < 0.01 && finite(v) {
			data = strconv.AppendFloat(data, v, 'g', 7, 64)
		} else {
			data = codecpdf.AppendMM(data, v)
		}
	}
	return string(data)
}

// pdfDashPattern 换算PDF虚线长度，将单值数组展开为等长线段与间隔
// 入参: dash PDF虚线数组, scale 坐标缩放比例
// 返回: string OFD虚线数组
func pdfDashPattern(dash []float64, scale float64) string {
	if len(dash) == 0 {
		return ""
	}
	values := make([]float64, max(2, len(dash)))
	for i, value := range dash {
		values[i] = value * scale
	}
	if len(dash) == 1 {
		values[1] = values[0]
	}
	return pdfNumbers(values...)
}

// pdfBoundary 序列化对象边界
// 入参: b 对象边界
// 返回: string OFD边界数据
func pdfBoundary(b Box) string { return pdfNumbers(b.X, b.Y, b.W, b.H) }

// pdfBounds 计算点集合的包围框
// 入参: points 坐标点集合
// 返回: Box 包围框
func pdfBounds(points []pdfgo.Point) Box {
	var bounds pdfPointBounds
	for _, point := range points {
		bounds.add(point)
	}
	return bounds.box()
}

// pdfPaintedPathEmpty 判断无坐标路径，不排除具有坐标的退化描边
// 入参: path PDF路径
// 返回: bool 是否没有坐标
func pdfPaintedPathEmpty(path pdfgo.Path) bool {
	if len(path.Points) != 0 {
		return false
	}
	for _, op := range path.Ops {
		if op != pdfgo.PathClose {
			return false
		}
	}
	return true
}

// pdfPageClip 将导入裁剪区还原到页面坐标，仅提取包含大量重复路径数据的裁剪
// 入参: object 导入对象
// 返回: *Clips 页面坐标裁剪，不满足提取条件时为空
func pdfPageClip(object GraphicObject) *Clips {
	if object.Type != "TextObject" && object.Type != "PathObject" && object.Type != "ImageObject" {
		return nil
	}
	clips := *editorObjectClips(&object)
	if clips == nil || clips.usesObjectMatrix() || len(clips.Clip) == 0 {
		return nil
	}
	boundary, _ := editorGeometry(object)
	box, err := ParseBox(boundary)
	if err != nil {
		return nil
	}
	translation := ""
	if box.X != 0 || box.Y != 0 {
		translation = pdfNumbers(1, 0, 0, 1, -box.X, -box.Y)
	}
	bytes := 0
	result := &Clips{Clip: make([]Clip, len(clips.Clip))}
	for index, clip := range clips.Clip {
		if len(clip.Area) != 1 || clip.Area[0].CTM != translation {
			return nil
		}
		area := clip.Area[0]
		area.CTM = ""
		result.Clip[index].Area = []ClipArea{area}
		for _, path := range area.Path {
			bytes += len(path.AbbreviatedData)
		}
	}
	if bytes < 2048 {
		return nil
	}
	return result
}

// pdfIntPtrEqual 比较两个整数指针是否同空或值相等
// 入参: a 左指针, b 右指针
// 返回: bool 是否相等
func pdfIntPtrEqual(a, b *int) bool {
	if a == b {
		return true
	}
	return a != nil && b != nil && *a == *b
}

// pdfShdColorEqual 零反射比较两个渐变颜色值是否相等
// 入参: a 左颜色, b 右颜色
// 返回: bool 是否相等
func pdfShdColorEqual(a, b ShdColor) bool {
	return a.Value == b.Value && a.ColorSpace == b.ColorSpace && pdfIntPtrEqual(a.Index, b.Index) && pdfIntPtrEqual(a.Alpha, b.Alpha)
}

// pdfShdSegmentsEqual 零反射比较两个渐变分段切片是否相等
// 入参: a 左切片, b 右切片
// 返回: bool 是否相等
func pdfShdSegmentsEqual(a, b []ShdSegment) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Position != b[i].Position || a[i].positionMissing != b[i].positionMissing || !pdfShdColorEqual(a[i].Color, b[i].Color) {
			return false
		}
	}
	return true
}

// pdfShdPointsEqual 零反射比较两个网格控制点切片是否相等
// 入参: a 左切片, b 右切片
// 返回: bool 是否相等
func pdfShdPointsEqual(a, b []ShdPoint) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].X != b[i].X || a[i].Y != b[i].Y || a[i].EdgeFlag != b[i].EdgeFlag || !pdfShdColorEqual(a[i].Color, b[i].Color) {
			return false
		}
	}
	return true
}

// pdfShdColorPtrEqual 零反射比较两个渐变颜色指针是否相等
// 入参: a 左指针, b 右指针
// 返回: bool 是否相等
func pdfShdColorPtrEqual(a, b *ShdColor) bool {
	if a == b {
		return true
	}
	return a != nil && b != nil && pdfShdColorEqual(*a, *b)
}

// pdfActionsEqual 零反射比较两个OFD动作切片是否相等
// 入参: a 左切片, b 右切片
// 返回: bool 是否相等
func pdfActionsEqual(a, b []Action) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := &a[i], &b[i]
		if x.Event != y.Event {
			return false
		}
		if x.Region != y.Region {
			if x.Region == nil || y.Region == nil || (x.Region.Area == nil) != (y.Region.Area == nil) || len(x.Region.Area) != len(y.Region.Area) {
				return false
			}
			for j := range x.Region.Area {
				xa, ya := &x.Region.Area[j], &y.Region.Area[j]
				if xa.Start != ya.Start || (xa.Command == nil) != (ya.Command == nil) || !slices.Equal(xa.Command, ya.Command) {
					return false
				}
			}
		}
		if x.Goto != y.Goto {
			if x.Goto == nil || y.Goto == nil {
				return false
			}
			if x.Goto.Dest != y.Goto.Dest {
				if x.Goto.Dest == nil || y.Goto.Dest == nil {
					return false
				}
				xd, yd := x.Goto.Dest, y.Goto.Dest
				if xd.Type != yd.Type || xd.PageID != yd.PageID || !pdfFloatPtrEqual(xd.Left, yd.Left) || !pdfFloatPtrEqual(xd.Right, yd.Right) || !pdfFloatPtrEqual(xd.Top, yd.Top) || !pdfFloatPtrEqual(xd.Bottom, yd.Bottom) || !pdfFloatPtrEqual(xd.Zoom, yd.Zoom) {
					return false
				}
			}
			if x.Goto.Bookmark != y.Goto.Bookmark && (x.Goto.Bookmark == nil || y.Goto.Bookmark == nil || *x.Goto.Bookmark != *y.Goto.Bookmark) {
				return false
			}
		}
		if x.URI != y.URI && (x.URI == nil || y.URI == nil || *x.URI != *y.URI) {
			return false
		}
		if x.GotoA != y.GotoA && (x.GotoA == nil || y.GotoA == nil || x.GotoA.AttachID != y.GotoA.AttachID || !pdfBoolPtrEqual(x.GotoA.NewWindow, y.GotoA.NewWindow)) {
			return false
		}
		if x.Sound != y.Sound && (x.Sound == nil || y.Sound == nil || x.Sound.ResourceID != y.Sound.ResourceID || !pdfIntPtrEqual(x.Sound.Volume, y.Sound.Volume) || x.Sound.Repeat != y.Sound.Repeat || x.Sound.Synchronous != y.Sound.Synchronous) {
			return false
		}
		if x.Movie != y.Movie && (x.Movie == nil || y.Movie == nil || *x.Movie != *y.Movie) {
			return false
		}
	}
	return true
}

// pdfFillColorEqual 零反射递归比较两个OFD填充颜色指针是否完全等价
// 入参: a 左颜色, b 右颜色
// 返回: bool 是否完全等价
func pdfFillColorEqual(a, b *FillColor) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.Value != b.Value || a.ColorSpace != b.ColorSpace || a.unsupported != b.unsupported || !pdfIntPtrEqual(a.Index, b.Index) || !pdfIntPtrEqual(a.Alpha, b.Alpha) {
		return false
	}
	if a.Pattern != b.Pattern {
		if a.Pattern == nil || b.Pattern == nil || !pdfPatternEqual(a.Pattern, b.Pattern) {
			return false
		}
	}
	if a.AxialShd != b.AxialShd {
		if a.AxialShd == nil || b.AxialShd == nil {
			return false
		}
		ax, bx := a.AxialShd, b.AxialShd
		if ax.MapType != bx.MapType || ax.MapUnit != bx.MapUnit || ax.Extend != bx.Extend || ax.StartPoint != bx.StartPoint || ax.EndPoint != bx.EndPoint || !pdfShdSegmentsEqual(ax.Segment, bx.Segment) {
			return false
		}
	}
	if a.RadialShd != b.RadialShd {
		if a.RadialShd == nil || b.RadialShd == nil {
			return false
		}
		ar, br := a.RadialShd, b.RadialShd
		if ar.MapType != br.MapType || ar.MapUnit != br.MapUnit || ar.Eccentricity != br.Eccentricity || ar.Angle != br.Angle || ar.Extend != br.Extend || ar.StartPoint != br.StartPoint || ar.StartRadius != br.StartRadius || ar.EndPoint != br.EndPoint || ar.EndRadius != br.EndRadius || !pdfShdSegmentsEqual(ar.Segment, br.Segment) {
			return false
		}
	}
	if a.GouraudShd != b.GouraudShd {
		if a.GouraudShd == nil || b.GouraudShd == nil || a.GouraudShd.Extend != b.GouraudShd.Extend || !pdfShdPointsEqual(a.GouraudShd.Point, b.GouraudShd.Point) || !pdfShdColorPtrEqual(a.GouraudShd.BackColor, b.GouraudShd.BackColor) {
			return false
		}
	}
	if a.LaGouraudShd != b.LaGouraudShd {
		if a.LaGouraudShd == nil || b.LaGouraudShd == nil || a.LaGouraudShd.VerticesPerRow != b.LaGouraudShd.VerticesPerRow || a.LaGouraudShd.Extend != b.LaGouraudShd.Extend || !pdfShdPointsEqual(a.LaGouraudShd.Point, b.LaGouraudShd.Point) || !pdfShdColorPtrEqual(a.LaGouraudShd.BackColor, b.LaGouraudShd.BackColor) {
			return false
		}
	}
	return true
}

// pdfPatternEqual 零反射比较两个OFD图案是否等价
// 入参: a 左图案, b 右图案
// 返回: bool 是否等价
func pdfPatternEqual(a, b *Pattern) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.Width != b.Width || a.Height != b.Height || a.XStep != b.XStep || a.YStep != b.YStep || a.ReflectMethod != b.ReflectMethod || a.RelativeTo != b.RelativeTo || a.CTM != b.CTM || a.CellContent.Thumbnail != b.CellContent.Thumbnail {
		return false
	}
	return pdfGraphicObjectsEqual(a.CellContent.Objects, b.CellContent.Objects) &&
		pdfTextObjectsEqual(a.CellContent.TextObject, b.CellContent.TextObject) &&
		pdfPathObjectsEqual(a.CellContent.PathObject, b.CellContent.PathObject) &&
		pdfImageObjectsEqual(a.CellContent.ImageObject, b.CellContent.ImageObject) &&
		pdfCompositeObjectsEqual(a.CellContent.CompositeObject, b.CellContent.CompositeObject) &&
		pdfPageBlocksEqual(a.CellContent.PageBlock, b.CellContent.PageBlock)
}

// pdfClipsEqual 零反射比较两个OFD裁剪集合是否完全等价
// 入参: a 左裁剪集合, b 右裁剪集合
// 返回: bool 是否完全等价
func pdfClipsEqual(a, b *Clips) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil || !pdfBoolPtrEqual(a.TransFlag, b.TransFlag) || (a.Clip == nil) != (b.Clip == nil) || len(a.Clip) != len(b.Clip) {
		return false
	}
	for i := range a.Clip {
		ca, cb := &a.Clip[i], &b.Clip[i]
		if (ca.Area == nil) != (cb.Area == nil) || len(ca.Area) != len(cb.Area) {
			return false
		}
		for j := range ca.Area {
			aa, ba := &ca.Area[j], &cb.Area[j]
			if aa.DrawParam != ba.DrawParam || aa.CTM != ba.CTM || !pdfPathObjectsEqual(aa.Path, ba.Path) || !pdfTextObjectsEqual(aa.Text, ba.Text) {
				return false
			}
		}
	}
	return true
}

// pdfPathObjectEqual 零反射比较两个OFD路径对象是否完全等价
// 入参: a 左路径对象, b 右路径对象
// 返回: bool 是否完全等价
func pdfPathObjectEqual(a, b *PathObject) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.ID != b.ID || a.Name != b.Name || a.Boundary != b.Boundary || a.DrawParam != b.DrawParam || a.LineWidth != b.LineWidth || a.Join != b.Join || a.Cap != b.Cap || a.DashPattern != b.DashPattern || a.MiterLimit != b.MiterLimit || a.CTM != b.CTM || a.Rule != b.Rule || a.AbbreviatedData != b.AbbreviatedData || a.LineWidthSet != b.LineWidthSet || a.MiterLimitSet != b.MiterLimitSet || a.DashPatternSet != b.DashPatternSet {
		return false
	}
	return pdfFloatPtrEqual(a.DashOffset, b.DashOffset) &&
		pdfIntPtrEqual(a.Alpha, b.Alpha) &&
		pdfBoolPtrEqual(a.Visible, b.Visible) &&
		pdfBoolPtrEqual(a.Stroke, b.Stroke) &&
		pdfBoolPtrEqual(a.Fill, b.Fill) &&
		pdfFillColorEqual((*FillColor)(a.StrokeColor), (*FillColor)(b.StrokeColor)) &&
		pdfFillColorEqual(a.FillColor, b.FillColor) &&
		pdfClipsEqual(a.Clips, b.Clips) &&
		pdfActionsEqual(a.Actions, b.Actions)
}

// pdfPathObjectsEqual 零反射比较两个OFD路径对象切片是否完全等价
// 入参: a 左切片, b 右切片
// 返回: bool 是否完全等价
func pdfPathObjectsEqual(a, b []PathObject) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		if !pdfPathObjectEqual(&a[i], &b[i]) {
			return false
		}
	}
	return true
}

// pdfTextObjectEqual 零反射比较两个OFD文本对象是否完全等价
// 入参: a 左文本对象, b 右文本对象
// 返回: bool 是否完全等价
func pdfTextObjectEqual(a, b *TextObject) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.ID != b.ID || a.Name != b.Name || a.Boundary != b.Boundary || a.DrawParam != b.DrawParam || a.LineWidth != b.LineWidth || a.Cap != b.Cap || a.DashPattern != b.DashPattern || a.Join != b.Join || a.MiterLimit != b.MiterLimit || a.Font != b.Font || a.Size != b.Size || a.Weight != b.Weight || a.Italic != b.Italic || a.HScale != b.HScale || a.ReadDirection != b.ReadDirection || a.CharDirection != b.CharDirection || a.CTM != b.CTM || a.LineWidthSet != b.LineWidthSet || a.MiterLimitSet != b.MiterLimitSet || a.WeightSet != b.WeightSet || a.ItalicSet != b.ItalicSet || a.DashPatternSet != b.DashPatternSet || a.layout != b.layout {
		return false
	}
	if (a.CGTransform == nil) != (b.CGTransform == nil) || !slices.Equal(a.CGTransform, b.CGTransform) {
		return false
	}
	if (a.TextCode == nil) != (b.TextCode == nil) || !slices.Equal(a.TextCode, b.TextCode) {
		return false
	}
	return pdfFloatPtrEqual(a.DashOffset, b.DashOffset) &&
		pdfIntPtrEqual(a.Alpha, b.Alpha) &&
		pdfBoolPtrEqual(a.Visible, b.Visible) &&
		pdfBoolPtrEqual(a.Fill, b.Fill) &&
		pdfBoolPtrEqual(a.Stroke, b.Stroke) &&
		pdfFillColorEqual((*FillColor)(a.StrokeColor), (*FillColor)(b.StrokeColor)) &&
		pdfFillColorEqual(a.FillColor, b.FillColor) &&
		pdfClipsEqual(a.Clips, b.Clips) &&
		pdfActionsEqual(a.Actions, b.Actions)
}

// pdfTextObjectsEqual 零反射比较两个OFD文本对象切片是否完全等价
// 入参: a 左切片, b 右切片
// 返回: bool 是否完全等价
func pdfTextObjectsEqual(a, b []TextObject) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		if !pdfTextObjectEqual(&a[i], &b[i]) {
			return false
		}
	}
	return true
}

// pdfImageObjectsEqual 零反射比较两个OFD图像对象切片是否完全等价
// 入参: a 左切片, b 右切片
// 返回: bool 是否完全等价
func pdfImageObjectsEqual(a, b []ImageObject) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := &a[i], &b[i]
		if x.ID != y.ID || x.Name != y.Name || x.Boundary != y.Boundary || x.DrawParam != y.DrawParam || x.LineWidth != y.LineWidth || x.Cap != y.Cap || x.Join != y.Join || x.MiterLimit != y.MiterLimit || x.DashPattern != y.DashPattern || x.ResourceID != y.ResourceID || x.Substitution != y.Substitution || x.ImageMask != y.ImageMask || x.CTM != y.CTM || x.LineWidthSet != y.LineWidthSet || x.MiterLimitSet != y.MiterLimitSet || x.DashPatternSet != y.DashPatternSet {
			return false
		}
		if !pdfFloatPtrEqual(x.DashOffset, y.DashOffset) || !pdfIntPtrEqual(x.Alpha, y.Alpha) || !pdfBoolPtrEqual(x.Visible, y.Visible) || !pdfBoolPtrEqual(x.interpolate, y.interpolate) {
			return false
		}
		if x.Border != y.Border {
			if x.Border == nil || y.Border == nil || !pdfFloatPtrEqual(x.Border.LineWidth, y.Border.LineWidth) || x.Border.HorizonalCornerRadius != y.Border.HorizonalCornerRadius || x.Border.VerticalCornerRadius != y.Border.VerticalCornerRadius || x.Border.DashOffset != y.Border.DashOffset || x.Border.DashPattern != y.Border.DashPattern || !pdfFillColorEqual((*FillColor)(x.Border.BorderColor), (*FillColor)(y.Border.BorderColor)) {
				return false
			}
		}
		if !pdfClipsEqual(x.Clips, y.Clips) || !pdfActionsEqual(x.Actions, y.Actions) {
			return false
		}
	}
	return true
}

// pdfCompositeObjectsEqual 零反射比较两个OFD复合图元对象切片是否完全等价
// 入参: a 左切片, b 右切片
// 返回: bool 是否完全等价
func pdfCompositeObjectsEqual(a, b []CompositeObject) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := &a[i], &b[i]
		if x.ID != y.ID || x.Name != y.Name || x.Boundary != y.Boundary || x.CTM != y.CTM || x.ResourceID != y.ResourceID || x.DrawParam != y.DrawParam || x.LineWidth != y.LineWidth || x.Cap != y.Cap || x.Join != y.Join || x.MiterLimit != y.MiterLimit || x.DashPattern != y.DashPattern || x.LineWidthSet != y.LineWidthSet || x.MiterLimitSet != y.MiterLimitSet || x.DashPatternSet != y.DashPatternSet {
			return false
		}
		if !pdfFloatPtrEqual(x.DashOffset, y.DashOffset) || !pdfIntPtrEqual(x.Alpha, y.Alpha) || !pdfBoolPtrEqual(x.Visible, y.Visible) || !pdfClipsEqual(x.Clips, y.Clips) || !pdfActionsEqual(x.Actions, y.Actions) {
			return false
		}
	}
	return true
}

// pdfCompositeStateEqual 零反射比较两个复合对象会话状态指针是否完全等价
// 入参: a 左状态, b 右状态
// 返回: bool 是否完全等价
func pdfCompositeStateEqual(a, b *editorCompositeState) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.origin != b.origin || a.layout != b.layout {
		return false
	}
	if a.crop == b.crop {
		return true
	}
	return a.crop != nil && b.crop != nil && a.crop.exists == b.crop.exists && (a.crop.indexes == nil) == (b.crop.indexes == nil) && slices.Equal(a.crop.indexes, b.crop.indexes)
}

// pdfGraphicObjectsEqual 零反射比较两个OFD图形对象切片是否完全等价
// 入参: a 左切片, b 右切片
// 返回: bool 是否完全等价
func pdfGraphicObjectsEqual(a, b []GraphicObject) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := &a[i], &b[i]
		if x.Type != y.Type || x.origin != y.origin || x.richText != y.richText || !pdfCompositeStateEqual(x.state, y.state) || (x.pageBlocks == nil) != (y.pageBlocks == nil) || !slices.Equal(x.pageBlocks, y.pageBlocks) || !pdfTextObjectEqual(x.TextObject, y.TextObject) || !pdfPathObjectEqual(x.PathObject, y.PathObject) {
			return false
		}
		if x.ImageObject != y.ImageObject && (x.ImageObject == nil || y.ImageObject == nil || !pdfImageObjectsEqual([]ImageObject{*x.ImageObject}, []ImageObject{*y.ImageObject})) {
			return false
		}
		if x.CompositeObject != y.CompositeObject && (x.CompositeObject == nil || y.CompositeObject == nil || !pdfCompositeObjectsEqual([]CompositeObject{*x.CompositeObject}, []CompositeObject{*y.CompositeObject})) {
			return false
		}
	}
	return true
}

// pdfPageBlocksEqual 零反射递归比较两个OFD页块切片是否完全等价
// 入参: a 左切片, b 右切片
// 返回: bool 是否完全等价
func pdfPageBlocksEqual(a, b []PageBlock) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := &a[i], &b[i]
		if x.ID != y.ID || !pdfGraphicObjectsEqual(x.Objects, y.Objects) || !pdfTextObjectsEqual(x.TextObject, y.TextObject) || !pdfPathObjectsEqual(x.PathObject, y.PathObject) || !pdfImageObjectsEqual(x.ImageObject, y.ImageObject) || !pdfCompositeObjectsEqual(x.CompositeObject, y.CompositeObject) || !pdfPageBlocksEqual(x.PageBlock, y.PageBlock) {
			return false
		}
	}
	return true
}

// pdfMatchesPageClip 比较页面坐标裁剪，不将相同外接矩形视为相同路径
// 入参: object 导入对象, pageClip 已还原的裁剪区
// 返回: bool 是否可共享裁剪区
func pdfMatchesPageClip(object GraphicObject, pageClip *Clips) bool {
	if object.Type != "TextObject" && object.Type != "PathObject" && object.Type != "ImageObject" {
		return false
	}
	clips := *editorObjectClips(&object)
	if clips == nil || clips.usesObjectMatrix() || len(clips.Clip) != len(pageClip.Clip) {
		return false
	}
	boundary, _ := editorGeometry(object)
	box, err := ParseBox(boundary)
	if err != nil {
		return false
	}
	translation := ""
	if box.X != 0 || box.Y != 0 {
		translation = pdfNumbers(1, 0, 0, 1, -box.X, -box.Y)
	}
	for index, clip := range clips.Clip {
		if len(clip.Area) != 1 || clip.Area[0].CTM != translation {
			return false
		}
		area, expected := clip.Area[0], pageClip.Clip[index].Area[0]
		if area.DrawParam != expected.DrawParam || !pdfPathObjectsEqual(area.Path, expected.Path) || !pdfTextObjectsEqual(area.Text, expected.Text) {
			return false
		}
	}
	return true
}

// pdfStrokeOptions 按OFD路径编译器规则换算PDF描边样式与虚线参数
// 入参: style PDF图形样式, scale 坐标缩放比例
// 返回: StrokeOptions 描边选项
func pdfStrokeOptions(style pdfgo.Style, scale float64) StrokeOptions {
	opts := StrokeOptions{Width: style.LineWidth * scale, Cap: "Butt", Join: "Miter", MiterLimit: defaultMiterLimit}
	if capName := pdfLineCapName(style.Cap); capName != "" {
		opts.Cap = capName
	}
	if joinName := pdfLineJoinName(style.Join); joinName != "" {
		opts.Join = joinName
	}
	if style.MiterLimit > 0 {
		opts.MiterLimit = style.MiterLimit
	}
	if len(style.Dash) > 0 {
		dashes := make([]float64, max(2, len(style.Dash)))
		for i, value := range style.Dash {
			dashes[i] = value * scale
		}
		if len(style.Dash) == 1 {
			dashes[1] = dashes[0]
		}
		opts.DashOffset, opts.Dashes = scaleDashPattern(style.DashPhase*scale, dashes, 1)
	}
	return opts
}

// appendCoverageCommand 将单条已关闭覆盖轮廓按裁剪策略提交到语义编译器
// 入参: compiler 语义编译器, geometry 几何后端, clip 目标裁剪区, deferredClip 是否保留延迟裁剪, path 待提交轮廓, evenOdd 是否奇偶填充
// 返回: error 裁剪或编译错误
func appendCoverageCommand(compiler *semanticCompiler, geometry GeometryBackend, clip *pdfCompositeClip, deferredClip bool, path GeometryPath, evenOdd bool) error {
	if len(path) == 0 {
		return nil
	}
	pathBox := pdfGeometryPathBounds(path)
	cb := clip.box
	if pathBox.W <= 0 || pathBox.H <= 0 || cb.W <= 0 || cb.H <= 0 || pathBox.X >= cb.X+cb.W || pathBox.Y >= cb.Y+cb.H || pathBox.X+pathBox.W <= cb.X || pathBox.Y+pathBox.H <= cb.Y {
		return nil
	}
	white := Paint{Color: color.RGBA{255, 255, 255, 255}}
	if !clip.isRect && len(clip.path) > 64 {
		return compiler.command(path, white, evenOdd, nil, IdentityMatrix(), nil)
	}
	if clip.isRect {
		rect := clip.rect
		if pathBox.X >= rect.X && pathBox.Y >= rect.Y && pathBox.X+pathBox.W <= rect.X+rect.W && pathBox.Y+pathBox.H <= rect.Y+rect.H {
			return compiler.command(path, white, evenOdd, nil, IdentityMatrix(), nil)
		}
		left, top := math.Max(rect.X, pathBox.X), math.Max(rect.Y, pathBox.Y)
		right, bottom := math.Min(rect.X+rect.W, pathBox.X+pathBox.W), math.Min(rect.Y+rect.H, pathBox.Y+pathBox.H)
		rectClip := geometryRectangle(Box{X: left, Y: top, W: right - left, H: bottom - top})
		if !evenOdd {
			clipped, linear, clipErr := clipLinearFillGeometry(path, rectClip)
			if clipErr != nil {
				return clipErr
			}
			if linear {
				return compiler.command(clipped, white, false, nil, IdentityMatrix(), nil)
			}
		}
		if deferredClip {
			return compiler.command(path, white, evenOdd, &rectClip, IdentityMatrix(), nil)
		}
		var err error
		if evenOdd {
			path, err = geometry.Normalize(path, true)
			if err != nil {
				return err
			}
			evenOdd = false
		}
		clipped, linear, clipErr := clipLinearFillGeometry(path, rectClip)
		if clipErr != nil {
			return clipErr
		}
		if linear {
			path = clipped
		} else {
			path, err = clipGeometry(geometry, path, &rectClip)
			if err != nil {
				return err
			}
		}
		return compiler.command(path, white, evenOdd, nil, IdentityMatrix(), nil)
	}
	boundary := geometryRectangle(pathBox)
	clipPath, err := clipGeometry(geometry, clip.path, &boundary)
	if err != nil {
		return err
	}
	if deferredClip {
		return compiler.command(path, white, evenOdd, &clipPath, IdentityMatrix(), nil)
	}
	box, err := geometry.Bounds(path)
	if err != nil {
		return err
	}
	rect, rectangle := geometryRectangleBounds(clipPath)
	if !rectangle || box.X < rect.X || box.Y < rect.Y || box.X+box.W > rect.X+rect.W || box.Y+box.H > rect.Y+rect.H {
		if evenOdd {
			path, err = geometry.Normalize(path, true)
			if err != nil {
				return err
			}
			evenOdd = false
		}
		var clipped GeometryPath
		var linear bool
		var clipErr error
		if rectangle {
			clipped, linear, clipErr = clipLinearFillGeometry(path, clipPath)
		}
		if clipErr != nil {
			return clipErr
		}
		if linear {
			path = clipped
		} else {
			path, err = clipGeometry(geometry, path, &clipPath)
			if err != nil {
				return err
			}
		}
	}
	return compiler.command(path, white, evenOdd, nil, IdentityMatrix(), nil)
}

// pdfGeometryPathBounds 计算几何路径控制点外接框，用于快速跳过冗余矩形裁剪
// 入参: path 几何路径
// 返回: Box 外接框
func pdfGeometryPathBounds(path GeometryPath) Box {
	if rect, ok := geometryRectangleBounds(path); ok {
		return rect
	}
	var bounds pdfPointBounds
	for _, segment := range path {
		if segment.Verb != GeometryClose {
			bounds.add(pdfgo.Point{X: segment.End.X, Y: segment.End.Y})
		}
		if segment.Verb == GeometryCubic {
			bounds.add(pdfgo.Point{X: segment.Control1.X, Y: segment.Control1.Y})
			bounds.add(pdfgo.Point{X: segment.Control2.X, Y: segment.Control2.Y})
		}
	}
	return bounds.box()
}

// pdfClipAxisBox 提取无文字单矩形裁剪在页面坐标下的轴对齐包围框
// 入参: path PDF裁剪路径, matrix 页面变换
// 返回: Box 页面矩形, bool 是否为轴对齐矩形
func pdfClipAxisBox(path pdfgo.Path, matrix pdfgo.Matrix) (Box, bool) {
	if len(path.Text) != 0 || len(path.Ops) < 4 || len(path.Ops) > 6 || len(path.Points) < 4 {
		return Box{}, false
	}
	var points [4]pdfgo.Point
	for index := range 4 {
		operator := pdfgo.PathLineTo
		if index == 0 {
			operator = pdfgo.PathMoveTo
		}
		if path.Ops[index] != operator {
			return Box{}, false
		}
		points[index] = matrix.Apply(path.Points[index])
		if !finite(points[index].X) || !finite(points[index].Y) {
			return Box{}, false
		}
	}
	end, ptIdx := 4, 4
	if end < len(path.Ops) && path.Ops[end] == pdfgo.PathLineTo {
		if ptIdx >= len(path.Points) || matrix.Apply(path.Points[ptIdx]) != points[0] {
			return Box{}, false
		}
		end++
		ptIdx++
	}
	if end < len(path.Ops) {
		if path.Ops[end] != pdfgo.PathClose {
			return Box{}, false
		}
		end++
	}
	if end != len(path.Ops) || ptIdx != len(path.Points) {
		return Box{}, false
	}
	a, b, c, d := points[0], points[1], points[2], points[3]
	if !(a.Y == b.Y && b.X == c.X && c.Y == d.Y && d.X == a.X || a.X == b.X && b.Y == c.Y && c.X == d.X && d.Y == a.Y) {
		return Box{}, false
	}
	left, right := math.Min(a.X, c.X), math.Max(a.X, c.X)
	top, bottom := math.Min(a.Y, c.Y), math.Max(a.Y, c.Y)
	if left >= right || top >= bottom {
		return Box{}, false
	}
	return Box{X: left, Y: top, W: right - left, H: bottom - top}, true
}

// pdfClipPolygonEdge 按单条轴对齐半平面裁剪闭合多边形，以较小绝对值端点作插值基准防止极端坐标精度损失
// 入参: poly 多边形顶点, axis 裁剪方向(0左1右2上3下), edge 边界值
// 返回: []pdfgo.Point 裁剪后顶点
func pdfClipPolygonEdge(poly []pdfgo.Point, axis int, edge float64) []pdfgo.Point {
	if len(poly) == 0 {
		return nil
	}
	inside := func(pt pdfgo.Point) bool {
		switch axis {
		case 0:
			return pt.X >= edge
		case 1:
			return pt.X <= edge
		case 2:
			return pt.Y >= edge
		default:
			return pt.Y <= edge
		}
	}
	intersect := func(a, b pdfgo.Point) pdfgo.Point {
		if axis <= 1 {
			if a.X == b.X {
				return pdfgo.Point{X: edge, Y: a.Y}
			}
			if math.Abs(a.X) <= math.Abs(b.X) {
				t := (edge - a.X) / (b.X - a.X)
				return pdfgo.Point{X: edge, Y: a.Y + t*(b.Y-a.Y)}
			}
			t := (edge - b.X) / (a.X - b.X)
			return pdfgo.Point{X: edge, Y: b.Y + t*(a.Y-b.Y)}
		}
		if a.Y == b.Y {
			return pdfgo.Point{X: a.X, Y: edge}
		}
		if math.Abs(a.Y) <= math.Abs(b.Y) {
			t := (edge - a.Y) / (b.Y - a.Y)
			return pdfgo.Point{X: a.X + t*(b.X-a.X), Y: edge}
		}
		t := (edge - b.Y) / (a.Y - b.Y)
		return pdfgo.Point{X: b.X + t*(a.X-b.X), Y: edge}
	}
	out := make([]pdfgo.Point, 0, len(poly)+2)
	prev := poly[len(poly)-1]
	prevIn := inside(prev)
	for _, curr := range poly {
		currIn := inside(curr)
		if currIn {
			if !prevIn {
				out = append(out, intersect(prev, curr))
			}
			out = append(out, curr)
		} else if prevIn {
			out = append(out, intersect(prev, curr))
		}
		prev, prevIn = curr, currIn
	}
	return out
}

// pdfClipExtremeLinearPath 对坐标绝对值极端越界的纯直线闭合填充路径按生效矩形裁剪框预先裁剪
// 入参: path PDF路径, matrix 页面变换, clips 当前裁剪链, pageWidth 页面宽, pageHeight 页面高
// 返回: pdfgo.Path 裁剪后路径, bool 是否执行了裁剪, bool 裁剪后是否为空
func pdfClipExtremeLinearPath(path pdfgo.Path, matrix pdfgo.Matrix, clips *pdfgo.ClipNode, pageWidth, pageHeight float64) (pdfgo.Path, bool, bool) {
	if pageWidth <= 0 || pageHeight <= 0 || len(path.Ops) < 3 {
		return path, false, false
	}
	const extremeLimit = 1e6
	extreme := false
	ptOff := 0
	for _, op := range path.Ops {
		switch op {
		case pdfgo.PathMoveTo, pdfgo.PathLineTo:
			if ptOff >= len(path.Points) {
				return path, false, false
			}
			pt := matrix.Apply(path.Points[ptOff])
			ptOff++
			if !finite(pt.X) || !finite(pt.Y) {
				return path, false, false
			}
			if math.Abs(pt.X) > extremeLimit || math.Abs(pt.Y) > extremeLimit {
				extreme = true
			}
		case pdfgo.PathClose:
		default:
			return path, false, false
		}
	}
	if ptOff != len(path.Points) || !extreme {
		return path, false, false
	}
	inverse, ok := matrix.Inverse()
	if !ok {
		return path, false, false
	}
	x0, y0, x1, y1 := 0.0, 0.0, pageWidth, pageHeight
	for cur := clips; cur != nil; cur = cur.Parent {
		if rect, isRect := pdfClipAxisBox(cur.Path, matrix); isRect {
			x0, y0 = math.Max(x0, rect.X), math.Max(y0, rect.Y)
			x1, y1 = math.Min(x1, rect.X+rect.W), math.Min(y1, rect.Y+rect.H)
		}
	}
	if x1 <= x0 || y1 <= y0 {
		return pdfgo.Path{EvenOdd: path.EvenOdd}, true, true
	}
	var resOps []pdfgo.PathOp
	var resPts []pdfgo.Point
	var poly []pdfgo.Point
	flush := func() {
		if len(poly) < 3 {
			poly = poly[:0]
			return
		}
		clipped := pdfClipPolygonEdge(poly, 0, x0)
		clipped = pdfClipPolygonEdge(clipped, 1, x1)
		clipped = pdfClipPolygonEdge(clipped, 2, y0)
		clipped = pdfClipPolygonEdge(clipped, 3, y1)
		if len(clipped) >= 3 {
			for i, pt := range clipped {
				op := pdfgo.PathLineTo
				if i == 0 {
					op = pdfgo.PathMoveTo
				}
				resOps = append(resOps, op)
				resPts = append(resPts, inverse.Apply(pt))
			}
			resOps = append(resOps, pdfgo.PathClose)
		}
		poly = poly[:0]
	}
	ptOff = 0
	for _, op := range path.Ops {
		switch op {
		case pdfgo.PathMoveTo:
			flush()
			poly = append(poly, matrix.Apply(path.Points[ptOff]))
			ptOff++
		case pdfgo.PathLineTo:
			poly = append(poly, matrix.Apply(path.Points[ptOff]))
			ptOff++
		case pdfgo.PathClose:
			flush()
		}
	}
	flush()
	return pdfgo.Path{EvenOdd: path.EvenOdd, Ops: resOps, Points: resPts}, true, len(resOps) == 0
}

// pdfDegenerateFillSubpath 零分配判定单个填充子路径是否为共线零面积退化细线
// 入参: ops 子路径操作切片, pts 子路径点切片, matrix 页面变换矩阵
// 返回: pdfgo.Point 投影最小端点原始坐标, pdfgo.Point 投影最大端点原始坐标, bool 是否为共线细线
func pdfDegenerateFillSubpath(ops []pdfgo.PathOp, pts []pdfgo.Point, matrix pdfgo.Matrix) (pdfgo.Point, pdfgo.Point, bool) {
	var p0, farthestPt pdfgo.Point
	var p0Raw pdfgo.Point
	ptCount := 0
	maxDist := 0.0
	for _, op := range ops {
		switch op {
		case pdfgo.PathMoveTo, pdfgo.PathLineTo:
			if ptCount >= len(pts) {
				return pdfgo.Point{}, pdfgo.Point{}, false
			}
			raw := pts[ptCount]
			pt := matrix.Apply(raw)
			if !finite(pt.X) || !finite(pt.Y) {
				return pdfgo.Point{}, pdfgo.Point{}, false
			}
			if ptCount == 0 {
				p0, p0Raw = pt, raw
			} else if d := math.Hypot(pt.X-p0.X, pt.Y-p0.Y); d > maxDist {
				maxDist = d
				farthestPt = pt
			}
			ptCount++
		case pdfgo.PathClose:
		default:
			return pdfgo.Point{}, pdfgo.Point{}, false
		}
	}
	if ptCount < 2 || ptCount != len(pts) || maxDist <= 1e-6 {
		return pdfgo.Point{}, pdfgo.Point{}, false
	}
	dx, dy := farthestPt.X-p0.X, farthestPt.Y-p0.Y
	minProj, maxProj := 0.0, 0.0
	minRaw, maxRaw := p0Raw, p0Raw
	for _, raw := range pts {
		pt := matrix.Apply(raw)
		perp := math.Abs((pt.X-p0.X)*dy-(pt.Y-p0.Y)*dx) / maxDist
		if perp > 1e-6 {
			return pdfgo.Point{}, pdfgo.Point{}, false
		}
		proj := ((pt.X-p0.X)*dx + (pt.Y-p0.Y)*dy) / maxDist
		if proj < minProj {
			minProj, minRaw = proj, raw
		}
		if proj > maxProj {
			maxProj, maxRaw = proj, raw
		}
	}
	if maxProj-minProj <= 1e-6 {
		return pdfgo.Point{}, pdfgo.Point{}, false
	}
	return minRaw, maxRaw, true
}

// pdfSplitDegenerateFillPath 分离零面积共线填充子路径为极细线段，常规路径零分配直接返回
// 入参: path PDF路径, matrix 页面变换矩阵
// 返回: pdfgo.Path 保留原填充的子路径, pdfgo.Path 需按极细描边绘制的退化线段
func pdfSplitDegenerateFillPath(path pdfgo.Path, matrix pdfgo.Matrix) (pdfgo.Path, pdfgo.Path) {
	ops, pts := path.Ops, path.Points
	if len(ops) < 2 {
		return path, pdfgo.Path{}
	}
	var remOps, hairOps []pdfgo.PathOp
	var remPts, hairPts []pdfgo.Point
	hasHairline := false
	subOpStart, subPtStart := 0, 0
	process := func(opStart, opEnd, ptStart, ptEnd int) {
		if opEnd <= opStart || ptEnd > len(pts) {
			return
		}
		if minRaw, maxRaw, ok := pdfDegenerateFillSubpath(ops[opStart:opEnd], pts[ptStart:ptEnd], matrix); ok {
			if !hasHairline {
				hasHairline = true
				remOps = make([]pdfgo.PathOp, 0, len(ops)-(opEnd-opStart))
				remOps = append(remOps, ops[:opStart]...)
				remPts = make([]pdfgo.Point, 0, len(pts)-(ptEnd-ptStart))
				remPts = append(remPts, pts[:ptStart]...)
				hairOps = make([]pdfgo.PathOp, 0, 4)
				hairPts = make([]pdfgo.Point, 0, 4)
			}
			hairOps = append(hairOps, pdfgo.PathMoveTo, pdfgo.PathLineTo)
			hairPts = append(hairPts, minRaw, maxRaw)
			return
		}
		if hasHairline {
			remOps = append(remOps, ops[opStart:opEnd]...)
			remPts = append(remPts, pts[ptStart:ptEnd]...)
		}
	}
	ptOff := 0
	for i, op := range ops {
		if op == pdfgo.PathMoveTo && i > subOpStart {
			process(subOpStart, i, subPtStart, ptOff)
			subOpStart, subPtStart = i, ptOff
		}
		switch op {
		case pdfgo.PathMoveTo, pdfgo.PathLineTo:
			ptOff++
		case pdfgo.PathCurveTo:
			ptOff += 3
		case pdfgo.PathClose:
			process(subOpStart, i+1, subPtStart, ptOff)
			subOpStart, subPtStart = i+1, ptOff
		}
	}
	process(subOpStart, len(ops), subPtStart, ptOff)
	if !hasHairline {
		return path, pdfgo.Path{}
	}
	return pdfgo.Path{EvenOdd: path.EvenOdd, Ops: remOps, Points: remPts}, pdfgo.Path{Ops: hairOps, Points: hairPts}
}

// newPDFCompositeClip 封装规范化裁剪轮廓及其外接框与矩形判定
// 入参: key 裁剪缓存键, path 规范化裁剪路径
// 返回: *pdfCompositeClip 缓存裁剪对象
func newPDFCompositeClip(key [32]byte, path GeometryPath) *pdfCompositeClip {
	if len(path) == 0 {
		return &pdfCompositeClip{key: key}
	}
	if rect, ok := geometryRectangleBounds(path); ok {
		return &pdfCompositeClip{path: path, box: rect, rect: rect, isRect: true, key: key}
	}
	return &pdfCompositeClip{path: path, box: pdfGeometryPathBounds(path), key: key}
}

// pdfLineCapName 将PDF线帽编号安全映射为OFD线帽名称
// 入参: cap PDF线帽编号
// 返回: string OFD线帽名称
func pdfLineCapName(cap int) string {
	switch cap {
	case 1:
		return "Round"
	case 2:
		return "Square"
	default:
		return "Butt"
	}
}

// pdfLineJoinName 将PDF线连接编号安全映射为OFD连接名称
// 入参: join PDF线连接编号
// 返回: string OFD连接名称
func pdfLineJoinName(join int) string {
	switch join {
	case 1:
		return "Round"
	case 2:
		return "Bevel"
	default:
		return "Miter"
	}
}

// add 按原顺序累计一个控制点的最小和最大坐标
// 入参: point 坐标点
func (b *pdfPointBounds) add(point pdfgo.Point) {
	if !b.found {
		b.minX, b.minY, b.maxX, b.maxY = point.X, point.Y, point.X, point.Y
		b.found = true
	}
	b.minX, b.minY = math.Min(b.minX, point.X), math.Min(b.minY, point.Y)
	b.maxX, b.maxY = math.Max(b.maxX, point.X), math.Max(b.maxY, point.Y)
}

// box 取得原精度边界，空集合仍返回零值
// 返回: Box 坐标范围
func (b *pdfPointBounds) box() Box {
	if !b.found {
		return Box{}
	}
	return Box{X: b.minX, Y: b.minY, W: math.Max(b.maxX-b.minX, 1e-6), H: math.Max(b.maxY-b.minY, 1e-6)}
}

// finalizeCoverageScene 汇总覆盖场景边界并保留复杂裁剪的延迟光栅蒙版引用
// 入参: page 已编译场景, clip 目标裁剪区
// 返回: pdfCompositeGeometry 覆盖场景与边界, error 度量错误
func (p *pdfImporter) finalizeCoverageScene(page *RasterPage, clip *pdfCompositeClip) (pdfCompositeGeometry, error) {
	if page == nil || len(page.Commands) == 0 {
		return pdfCompositeGeometry{}, nil
	}
	scene, box, err := p.groupSceneBounds(page)
	if err != nil || scene == nil {
		return pdfCompositeGeometry{}, err
	}
	if !clip.isRect && len(clip.path) > 64 {
		cb := clip.box
		left, top := math.Max(box.X, cb.X), math.Max(box.Y, cb.Y)
		right, bottom := math.Min(box.X+box.W, cb.X+cb.W), math.Min(box.Y+box.H, cb.Y+cb.H)
		if right <= left || bottom <= top {
			return pdfCompositeGeometry{}, nil
		}
		step := 25.4 / p.rasterDPI
		x, y := math.Max(0, math.Floor(left/step)*step), math.Max(0, math.Floor(top/step)*step)
		xend, yend := math.Ceil(math.Min(p.pageWidth, right)/step)*step, math.Ceil(math.Min(p.pageHeight, bottom)/step)*step
		box = Box{X: x, Y: y, W: xend - x, H: yend - y}
		if box.W <= 0 || box.H <= 0 {
			return pdfCompositeGeometry{}, nil
		}
		return pdfCompositeGeometry{scene: scene, box: box, clip: clip}, nil
	}
	return pdfCompositeGeometry{scene: scene, box: box}, nil
}

// compileCoverage 直接编译无文字裁剪的路径、图像与文本覆盖，其他语义交给配置的页面编译器
// 入参: node 图元, stroke 是否描边
// 返回: pdfCompositeGeometry 覆盖场景与延迟裁剪, error 编译错误
func (p *pdfImporter) compileCoverage(node pdfCompositeNode, stroke bool) (pdfCompositeGeometry, error) {
	if node.path != nil && pdfPaintedPathEmpty(node.path.Path) {
		return pdfCompositeGeometry{}, p.emptyPaintedPath()
	}
	fallback := func() (pdfCompositeGeometry, error) {
		scene, box, err := p.compileGroup(func(local *pdfImporter) error { return node.coverage(local, stroke) })
		return pdfCompositeGeometry{scene: scene, box: box}, err
	}
	if node.path == nil && node.image == nil && node.text == nil {
		return fallback()
	}
	if stroke && node.image != nil {
		return fallback()
	}
	if !stroke && node.path != nil && node.path.Fill && !node.path.Stroke && node.path.StrokeMatrix == (pdfgo.Matrix{}) {
		if _, hairlines := pdfSplitDegenerateFillPath(node.path.Path, p.matrix); len(hairlines.Ops) != 0 {
			return fallback()
		}
	}
	deferredClip := false
	if !p.editor.backendState.isCompilerDefault() {
		if isAnyOFDCompilerValue(p.editor.backendState.backends.Compiler) {
			deferredClip = true
		} else if !isAnyDefaultBackendValue(p.editor.backendState.backends.Compiler) {
			return fallback()
		}
	}
	style, _, _ := node.style()
	for cur := style.Clips; cur != nil; cur = cur.Parent {
		if len(cur.Path.Text) != 0 {
			return fallback()
		}
	}
	geometry, err := p.renderer.Geometry()
	if err != nil {
		return pdfCompositeGeometry{}, err
	}
	switch geometry.(type) {
	case DefaultBackend, *DefaultBackend:
	default:
		return fallback()
	}
	if node.text != nil {
		outlines, transforms, handled, err := p.resolveDirectTextOutlines(*node.text, stroke)
		if err != nil {
			return pdfCompositeGeometry{}, err
		}
		if !handled {
			return fallback()
		}
		if len(outlines) == 0 {
			return pdfCompositeGeometry{}, nil
		}
		var strokeOpts StrokeOptions
		if stroke {
			strokeMatrix := node.text.StrokeMatrix
			if strokeMatrix == (pdfgo.Matrix{}) {
				strokeMatrix = pdfgo.Identity()
			}
			if !pdfMatrixSimilarity(p.matrix) || !pdfMatrixSimilarity(strokeMatrix) {
				return fallback()
			}
			strokeScale := math.Hypot(p.matrix[0], p.matrix[1]) * math.Hypot(strokeMatrix[0], strokeMatrix[1])
			strokeOpts = pdfStrokeOptions(node.text.Style, strokeScale)
			strokeOpts.Width = p.renderer.deviceLineWidth(strokeOpts.Width)
		}
		clip, err := p.coverageClip(style.Clips, geometry)
		if err != nil || clip == nil || len(clip.path) == 0 {
			return pdfCompositeGeometry{}, err
		}
		compiler := semanticCompiler{geometry: geometry, page: &RasterPage{Width: p.pageWidth, Height: p.pageHeight, DPI: p.rasterDPI}}
		for i, gPath := range outlines {
			if err := p.ctx.Err(); err != nil {
				return pdfCompositeGeometry{}, err
			}
			pagePath, err := geometry.Transform(gPath, MatrixFromValues([6]float64(p.matrix.Mul(transforms[i]))))
			if err != nil {
				return pdfCompositeGeometry{}, err
			}
			if stroke {
				pagePath, err = geometry.Stroke(pagePath, strokeOpts)
				if err != nil {
					return pdfCompositeGeometry{}, err
				}
			} else {
				pagePath = geometryClose(pagePath)
			}
			if err := appendCoverageCommand(&compiler, geometry, clip, deferredClip, pagePath, false); err != nil {
				return pdfCompositeGeometry{}, err
			}
		}
		return p.finalizeCoverageScene(compiler.page, clip)
	}
	if node.path != nil && stroke {
		mark := *node.path
		var strokePath GeometryPath
		var strokeOpts *StrokeOptions
		if mark.StrokeMatrix == (pdfgo.Matrix{}) {
			strokePath, err = pdfGeometryPath(p.ctx, mark.Path, p.matrix)
			if err != nil {
				return pdfCompositeGeometry{}, err
			}
			if len(strokePath) == 0 {
				return pdfCompositeGeometry{}, p.emptyPaintedPath()
			}
			scale := math.Hypot(p.matrix[0], p.matrix[1])
			opts := pdfStrokeOptions(mark.Style, scale)
			opts.Width = p.renderer.deviceLineWidth(opts.Width)
			strokeOpts = &opts
		} else {
			inverse, ok := mark.StrokeMatrix.Inverse()
			if !ok {
				return pdfCompositeGeometry{}, fmt.Errorf("invalid PDF stroke matrix")
			}
			localPath, err := pdfGeometryPath(p.ctx, mark.Path, inverse)
			if err != nil {
				return pdfCompositeGeometry{}, err
			}
			if len(localPath) == 0 {
				return pdfCompositeGeometry{}, p.emptyPaintedPath()
			}
			m := p.matrix.Mul(mark.StrokeMatrix)
			mat := MatrixFromValues([6]float64(m))
			linear := Matrix{a: m[0], b: m[1], c: m[2], d: m[3]}
			opts := pdfStrokeOptions(mark.Style, 1)
			if matrixIsSimilarity(linear) {
				strokePath, err = geometry.Transform(localPath, mat)
				if err != nil {
					return pdfCompositeGeometry{}, err
				}
				if s := math.Sqrt(math.Abs(linear.a*linear.d - linear.b*linear.c)); s > 0 {
					opts.Width *= s
					opts.DashOffset, opts.Dashes = scaleDashPattern(opts.DashOffset, opts.Dashes, s)
				}
				opts.Width = p.renderer.deviceLineWidth(opts.Width)
				strokeOpts = &opts
			} else {
				opts.Width = p.renderer.localStrokeWidth(opts.Width, linear)
				outline, err := geometry.Stroke(localPath, opts)
				if err != nil {
					return pdfCompositeGeometry{}, err
				}
				strokePath, err = geometry.Transform(outline, mat)
				if err != nil {
					return pdfCompositeGeometry{}, err
				}
			}
		}
		if len(strokePath) == 0 {
			return pdfCompositeGeometry{}, nil
		}
		clip, err := p.coverageClip(style.Clips, geometry)
		if err != nil || clip == nil || len(clip.path) == 0 {
			return pdfCompositeGeometry{}, err
		}
		compiler := semanticCompiler{geometry: geometry, page: &RasterPage{Width: p.pageWidth, Height: p.pageHeight, DPI: p.rasterDPI}}
		if strokeOpts == nil {
			if err := appendCoverageCommand(&compiler, geometry, clip, deferredClip, strokePath, false); err != nil {
				return pdfCompositeGeometry{}, err
			}
			return p.finalizeCoverageScene(compiler.page, clip)
		}
		pathBox := pdfGeometryPathBounds(strokePath)
		margin := strokeOpts.Width / 2 * math.Max(1, strokeOpts.MiterLimit)
		pathBox = Box{X: pathBox.X - margin, Y: pathBox.Y - margin, W: pathBox.W + 2*margin, H: pathBox.H + 2*margin}
		cb := clip.box
		if pathBox.W <= 0 || pathBox.H <= 0 || cb.W <= 0 || cb.H <= 0 || pathBox.X >= cb.X+cb.W || pathBox.Y >= cb.Y+cb.H || pathBox.X+pathBox.W <= cb.X || pathBox.Y+pathBox.H <= cb.Y {
			return pdfCompositeGeometry{}, nil
		}
		var cmdClip *GeometryPath
		if !(!clip.isRect && len(clip.path) > 64) {
			if !clip.isRect || pathBox.X < clip.rect.X || pathBox.Y < clip.rect.Y || pathBox.X+pathBox.W > clip.rect.X+clip.rect.W || pathBox.Y+pathBox.H > clip.rect.Y+clip.rect.H {
				clipCopy := clip.path
				cmdClip = &clipCopy
			}
		}
		if err := compiler.command(strokePath, Paint{Color: color.RGBA{255, 255, 255, 255}}, false, cmdClip, IdentityMatrix(), strokeOpts); err != nil {
			return pdfCompositeGeometry{}, err
		}
		return p.finalizeCoverageScene(compiler.page, clip)
	}
	var path GeometryPath
	evenOdd := false
	if node.path != nil {
		path, err = pdfGeometryPath(p.ctx, node.path.Path, p.matrix)
		evenOdd = node.path.Path.EvenOdd
	} else {
		path, err = geometry.Transform(geometryRectangle(Box{W: 1, H: 1}), MatrixFromValues([6]float64(p.matrix.Mul(node.image.Matrix))))
	}
	if err != nil {
		return pdfCompositeGeometry{}, err
	}
	if len(path) == 0 {
		return pdfCompositeGeometry{}, p.emptyPaintedPath()
	}
	path = geometryClose(path)
	clip, err := p.coverageClip(style.Clips, geometry)
	if err != nil || clip == nil || len(clip.path) == 0 {
		return pdfCompositeGeometry{}, err
	}
	compiler := semanticCompiler{geometry: geometry, page: &RasterPage{Width: p.pageWidth, Height: p.pageHeight, DPI: p.rasterDPI}}
	if err := appendCoverageCommand(&compiler, geometry, clip, deferredClip, path, evenOdd); err != nil {
		return pdfCompositeGeometry{}, err
	}
	return p.finalizeCoverageScene(compiler.page, clip)
}

// coverageClip 按完整路径、变换和页面范围复用只读裁剪，前缀增量缓存并跳过冗余矩形裁剪
// 入参: paths 无文字裁剪的路径集合, geometry 几何后端
// 返回: *pdfCompositeClip 共享只读轮廓与外接框, error 几何或取消错误
func (p *pdfImporter) coverageClip(paths *pdfgo.ClipNode, geometry GeometryBackend) (*pdfCompositeClip, error) {
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	pageBox := Box{W: p.pageWidth, H: p.pageHeight}
	clip := &pdfCompositeClip{path: geometryRectangle(pageBox), box: pageBox, rect: pageBox, isRect: true}
	if paths == nil {
		return clip, nil
	}
	var effStack [16]pdfgo.Path
	effective := effStack[:0]
	paths.ForEach(func(path pdfgo.Path) bool {
		if pageBox.W > 0 && pageBox.H > 0 && codecpdf.ClipContainsBoundary(path, p.matrix, pageBox.X, pageBox.Y, pageBox.W, pageBox.H) {
			return true
		}
		effective = append(effective, path)
		return true
	})
	if len(effective) == 0 {
		return clip, nil
	}
	compositeCache := p.compositingCache()
	hash := sha256.New()
	var size [16]byte
	binary.LittleEndian.PutUint64(size[:8], math.Float64bits(p.pageWidth))
	binary.LittleEndian.PutUint64(size[8:], math.Float64bits(p.pageHeight))
	hash.Write(size[:])
	prefixKeys := make([][32]byte, len(effective))
	for i, path := range effective {
		var stepKey [32]byte
		cachedStep := false
		var refKey pdfClipPathRefKey
		if len(path.Ops) > 0 && len(path.Text) == 0 {
			var ptsPtr *pdfgo.Point
			if len(path.Points) > 0 {
				ptsPtr = &path.Points[0]
			}
			refKey = pdfClipPathRefKey{ops: &path.Ops[0], opsLen: len(path.Ops), points: ptsPtr, ptsLen: len(path.Points), evenOdd: path.EvenOdd, matrix: p.matrix}
			if compositeCache.clipPathKeys != nil {
				stepKey, cachedStep = compositeCache.clipPathKeys[refKey]
			}
		}
		if !cachedStep {
			var err error
			stepKey, err = codecpdf.ClipPathKey(p.ctx, path, p.matrix)
			if err != nil {
				return nil, err
			}
			if refKey.ops != nil {
				if compositeCache.clipPathKeys == nil {
					compositeCache.clipPathKeys = make(map[pdfClipPathRefKey][32]byte)
				}
				compositeCache.clipPathKeys[refKey] = stepKey
			}
		}
		hash.Write(stepKey[:])
		hash.Sum(prefixKeys[i][:0])
	}
	cache := compositeCache.clipCache()
	start := 0
	for i := len(effective) - 1; i >= 0; i-- {
		if cached, ok := cache.get(prefixKeys[i]); ok {
			clip = cached
			start = i + 1
			break
		}
	}
	if start == len(effective) {
		return clip, nil
	}
	for i := start; i < len(effective); i++ {
		if len(clip.path) == 0 {
			empty := &pdfCompositeClip{key: prefixKeys[i]}
			cache.put(prefixKeys[i], empty, 128)
			clip = empty
			continue
		}
		source := effective[i]
		curBox := clip.box
		if curBox.W > 0 && curBox.H > 0 && codecpdf.ClipContainsBoundary(source, p.matrix, curBox.X, curBox.Y, curBox.W, curBox.H) {
			if len(clip.path) <= (cache.limit-128)/112 {
				cache.put(prefixKeys[i], clip, 128+len(clip.path)*112)
			}
			continue
		}
		if clip.isRect {
			if srcRect, ok := pdfClipAxisBox(source, p.matrix); ok {
				left, top := math.Max(clip.rect.X, srcRect.X), math.Max(clip.rect.Y, srcRect.Y)
				right, bottom := math.Min(clip.rect.X+clip.rect.W, srcRect.X+srcRect.W), math.Min(clip.rect.Y+clip.rect.H, srcRect.Y+srcRect.H)
				if right <= left || bottom <= top {
					clip = &pdfCompositeClip{key: prefixKeys[i]}
				} else {
					inter := Box{X: left, Y: top, W: right - left, H: bottom - top}
					clip = &pdfCompositeClip{path: geometryRectangle(inter), box: inter, rect: inter, isRect: true, key: prefixKeys[i]}
				}
				cache.put(prefixKeys[i], clip, 128+len(clip.path)*112)
				continue
			}
		}
		part, err := pdfGeometryPath(p.ctx, source, p.matrix)
		if err != nil {
			return nil, err
		}
		part = geometryClose(part)
		if _, rectangle := geometryRectangleBounds(part); source.EvenOdd && !rectangle {
			part, err = geometry.Normalize(part, true)
			if err != nil {
				return nil, err
			}
		}
		nextPath, err := clipGeometry(geometry, part, &clip.path)
		if err != nil {
			return nil, err
		}
		if err := p.ctx.Err(); err != nil {
			return nil, err
		}
		clip = newPDFCompositeClip(prefixKeys[i], nextPath)
		if len(clip.path) <= (cache.limit-128)/112 {
			cache.put(prefixKeys[i], clip, 128+len(clip.path)*112)
		}
	}
	return clip, nil
}

// path 保留每次路径绘制操作，重叠描边不合并为单次绘制
// 入参: mark PDF路径绘制信息
// 返回: error 错误信息
func (p *pdfImporter) path(mark pdfgo.PathMark) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	if pdfPaintedPathEmpty(mark.Path) {
		return p.emptyPaintedPath()
	}
	if mark.Style.BlendMode != "" && mark.Style.BlendMode != "Normal" && mark.Style.BlendMode != "Compatible" {
		return &pdfgo.UnsupportedError{Feature: "path blend mode " + string(mark.Style.BlendMode)}
	}
	return p.appendPath(mark)
}

// appendPath 添加独立可编辑路径
// 入参: mark PDF路径绘制信息
// 返回: error 错误信息
func (p *pdfImporter) appendPath(mark pdfgo.PathMark) error {
	if pdfPaintedPathEmpty(mark.Path) {
		return p.emptyPaintedPath()
	}
	var err error
	mark.Style, err = p.maskStyle(mark.Style)
	if err != nil {
		if p.rasterMaskAllowed(err) {
			mask := mark.Style.SoftMask
			copied := mark
			copied.Path = mark.Path.Clone()
			copied.Style.SoftMask = nil
			return p.rasterGroup(pdfgo.GroupMark{Alpha: 1, SoftMask: mask}, func(v pdfgo.Visitor) error { return v.Path(copied) })
		}
		return err
	}
	if mark.Fill && mark.Style.FillOverprint && codecpdf.OverprintNeedsSeparation(mark.Style.Fill) || mark.Stroke && mark.Style.StrokeOverprint && codecpdf.OverprintNeedsSeparation(mark.Style.Stroke) {
		return &pdfgo.UnsupportedError{Feature: "color separation overprint"}
	}
	if p.warning != nil && (mark.Fill && p.gradientError(mark.Style.Fill) != nil || mark.Stroke && p.gradientError(mark.Style.Stroke) != nil) {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		return p.gradientPath(mark)
	}
	if mark.Fill && !mark.Stroke && mark.StrokeMatrix == (pdfgo.Matrix{}) {
		clippedPath, clipped, empty := pdfClipExtremeLinearPath(mark.Path, p.matrix, mark.Style.Clips, p.pageWidth, p.pageHeight)
		if empty {
			return nil
		}
		if clipped {
			mark.Path = clippedPath
		}
		remaining, hairlines := pdfSplitDegenerateFillPath(mark.Path, p.matrix)
		if len(hairlines.Ops) != 0 {
			hairlineStyle := mark.Style
			hairlineStyle.Stroke = mark.Style.Fill
			hairlineStyle.StrokeOverprint = mark.Style.FillOverprint
			hairlineStyle.LineWidth = 0
			hairlineStyle.Cap = 0
			hairlineStyle.Join = 0
			hairlineStyle.MiterLimit = 4
			hairlineStyle.Dash = nil
			hairlineStyle.DashPhase = 0
			hairlineMark := pdfgo.PathMark{Sequence: mark.Sequence, Path: hairlines, Style: hairlineStyle, Fill: false, Stroke: true}
			if len(remaining.Ops) == 0 {
				mark = hairlineMark
			} else {
				mark.Path = remaining
				if err := p.appendPath(mark); err != nil {
					return err
				}
				return p.appendPath(hairlineMark)
			}
		}
	}
	bx, by, bw, bh, err := codecpdf.PathBounds(p.ctx, mark.Path, p.matrix)
	if err != nil {
		return err
	}
	box := Box{X: bx, Y: by, W: bw, H: bh}
	scale := math.Hypot(p.matrix[0], p.matrix[1])
	pathMatrix, origin, ctm := p.matrix, box, ""
	marginScale := scale
	if mark.StrokeMatrix != (pdfgo.Matrix{}) {
		inverse, ok := mark.StrokeMatrix.Inverse()
		if !ok {
			return fmt.Errorf("invalid PDF stroke matrix")
		}
		pathMatrix, origin, scale = inverse, Box{}, 1
		m := p.matrix.Mul(mark.StrokeMatrix)
		marginScale = math.Max(math.Hypot(m[0], m[2]), math.Hypot(m[1], m[3]))
	}
	if mark.Stroke {
		margin := mark.Style.LineWidth * marginScale / 2 * math.Max(1, mark.Style.MiterLimit)
		if mark.Style.LineWidth == 0 {
			margin = math.Max(margin, 0.25)
		}
		box = Box{X: box.X - margin, Y: box.Y - margin, W: box.W + 2*margin, H: box.H + 2*margin}
	}
	if mark.StrokeMatrix == (pdfgo.Matrix{}) {
		origin = box
	} else {
		m := p.matrix.Mul(mark.StrokeMatrix)
		m[4], m[5] = m[4]-box.X, m[5]-box.Y
		ctm = pdfMatrixNumbers(m[:]...)
	}
	var objectAlpha *int
	fillSource, strokeSource := mark.Style.Fill, mark.Style.Stroke
	if mark.Fill && mark.Stroke && fillSource.Alpha == strokeSource.Alpha && fillSource.Alpha < 1 {
		alpha := int(math.Round(fillSource.Alpha * 255))
		objectAlpha = &alpha
		fillSource.Alpha, strokeSource.Alpha = 1, 1
	}
	var fillColor *FillColor
	if mark.Fill {
		fillColor, err = p.pathPaintColor(fillSource, box, mark.Style.RenderingIntent)
		if err != nil {
			return err
		}
	}
	var strokeColor *StrokeColor
	if mark.Stroke {
		strokePaint, err := p.pathPaintColor(strokeSource, box, mark.Style.RenderingIntent)
		if err != nil {
			return err
		}
		color := StrokeColor(*strokePaint)
		strokeColor = &color
	}
	clips, err := p.clips(mark.Style.Clips, box)
	if err != nil {
		return err
	}
	data, err := codecpdf.PathData(p.ctx, mark.Path, pathMatrix, origin.X, origin.Y)
	if err != nil {
		return err
	}
	fillFlag, strokeFlag := mark.Fill, mark.Stroke
	object := PathObject{Boundary: pdfBoundary(box), CTM: ctm, AbbreviatedData: data, Fill: &fillFlag, Stroke: &strokeFlag, FillColor: fillColor, StrokeColor: strokeColor, Alpha: objectAlpha, LineWidth: pdfRoundMM(mark.Style.LineWidth * scale), Cap: pdfLineCapName(mark.Style.Cap), Join: pdfLineJoinName(mark.Style.Join), MiterLimit: mark.Style.MiterLimit, Clips: clips}
	object.LineWidthSet = object.LineWidth == 0
	if mark.Path.EvenOdd {
		object.Rule = "Even-Odd"
	}
	if len(mark.Style.Dash) > 0 {
		object.DashPattern = pdfDashPattern(mark.Style.Dash, scale)
		phase := pdfRoundMM(mark.Style.DashPhase * scale)
		object.DashOffset = &phase
	}
	p.appendSequenceObject(GraphicObject{Type: "PathObject", PathObject: &object}, mark.Sequence)
	p.report.PathObjects++
	return nil
}

// pathPaintColor 按纯色或渐变底纹分支转换路径画刷颜色，避免调用处闭包捕获引发堆逃逸
// 入参: value PDF画刷, box 路径边界, intent 渲染意图
// 返回: *FillColor OFD填充颜色, error 转换错误
func (p *pdfImporter) pathPaintColor(value pdfgo.Paint, box Box, intent pdfgo.Name) (*FillColor, error) {
	if value.Tiling == nil && value.Axial == nil && value.Radial == nil && value.Mesh == nil && value.Function == nil && value.Shading == nil {
		return p.color(value, intent)
	}
	return p.paintColor(value, box, intent)
}

// emptyPaintedPath 按诊断策略忽略不绘制内容的空路径，严格模式仍拒绝
// 返回: error 严格模式或取消错误
func (p *pdfImporter) emptyPaintedPath() error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	if p.warning == nil {
		return fmt.Errorf("empty PDF painted path")
	}
	p.warning(pdfgo.Diagnostic{Message: "empty PDF painted path ignored"})
	return p.ctx.Err()
}

// clipPath 复用页面内重复路径编码，按估算字节预算淘汰且不缓存错误
// 入参: path 裁剪路径
// 返回: pdfClipPath 变换后的边界及编码, error 取消错误
func (p *pdfImporter) clipPath(path pdfgo.Path) (pdfClipPath, error) {
	key, err := codecpdf.ClipPathKey(p.ctx, path, p.matrix)
	if err != nil {
		return pdfClipPath{}, err
	}
	if p.clipPaths == nil {
		p.clipPaths = newRenderCache[[32]byte, pdfClipPath](p.runtime, 8<<20)
	}
	if cached, ok := p.clipPaths.get(key); ok {
		return cached, nil
	}
	bx, by, bw, bh, err := codecpdf.PathBounds(p.ctx, path, p.matrix)
	if err != nil {
		return pdfClipPath{}, err
	}
	box := Box{X: bx, Y: by, W: bw, H: bh}
	data, err := codecpdf.PathData(p.ctx, path, p.matrix, box.X, box.Y)
	if err != nil {
		return pdfClipPath{}, err
	}
	rule := "NonZero"
	if path.EvenOdd {
		rule = "Even-Odd"
	}
	boundary := pdfBoundary(box)
	fill, stroke := true, false
	result := pdfClipPath{box: box, data: data, path: &[1]PathObject{{Boundary: boundary, AbbreviatedData: data, Rule: rule, Fill: &fill, Stroke: &stroke}}}
	p.clipPaths.put(key, result, len(data)+len(boundary)+512)
	return result, nil
}

// sharedClipObjects 将连续重复的大裁剪区提取为复合对象，同步缓冲区及来源区段
// 入参: objects 本库生成且尚未分配标识的对象
// 返回: []GraphicObject 提取后的对象, error 资源创建或取消错误
func (p *pdfImporter) sharedClipObjects(objects []GraphicObject) ([]GraphicObject, error) {
	var output []GraphicObject
	var mapped pdfObjectBuffer
	for start := 0; start < len(objects); {
		if err := p.ctx.Err(); err != nil {
			return nil, err
		}
		clips := pdfPageClip(objects[start])
		end := start + 1
		if clips != nil {
			for end < len(objects) && p.objects.origin(start).equal(p.objects.origin(end)) && pdfMatchesPageClip(objects[end], clips) {
				if err := p.ctx.Err(); err != nil {
					return nil, err
				}
				end++
			}
		}
		if end-start < 2 {
			if output != nil {
				mapped.recordOrigin(len(output), p.objects.origin(start))
				output = append(output, objects[start])
			}
			start = end
			continue
		}
		if output == nil {
			output = append(make([]GraphicObject, 0, len(objects)), objects[:start]...)
			if p.objects != nil {
				for _, run := range p.objects.sequences {
					if run.start >= start {
						break
					}
					mapped.sequences = append(mapped.sequences, run)
				}
			}
		}
		members := objects[start:end:end]
		for index := range members {
			*editorObjectClips(&members[index]) = nil
		}
		var saved []GraphicObject
		if p.recordForms {
			saved = cloneEditorData(members)
		}
		id, err := p.objectValidation().addOwnedVector(p.ctx, members, p.pageWidth, p.pageHeight)
		if err != nil {
			return nil, err
		}
		if p.recordForms {
			if p.formRecords == nil {
				p.formRecords = make(map[string]pdfFormRecord)
			}
			p.formRecords[id] = pdfFormRecord{objects: saved, width: p.pageWidth, height: p.pageHeight}
		}
		mapped.recordOrigin(len(output), p.objects.origin(start))
		output = append(output, GraphicObject{Type: "CompositeObject", CompositeObject: &CompositeObject{
			Boundary: pdfBoundary(Box{W: p.pageWidth, H: p.pageHeight}), ResourceID: id, Clips: clips,
		}})
		start = end
	}
	if output == nil {
		return objects, nil
	}
	if p.objects != nil {
		mapped.parts = [][]GraphicObject{output}
		mapped.size = len(output)
		*p.objects = mapped
	}
	return output, nil
}

// clips 省略覆盖对象边界的矩形裁剪，复用其余几何并保留位移及路径交集
// 入参: paths 裁剪路径, origin 对象边界
// 返回: *Clips OFD裁剪区域，无裁剪时为空, error 未解析的裁剪字形
func (p *pdfImporter) clips(paths *pdfgo.ClipNode, origin Box) (*Clips, error) {
	n := paths.Len()
	if n == 0 {
		return nil, nil
	}
	var clips *Clips
	var areas []ClipArea
	translation := ""
	var clipErr error
	paths.ForEach(func(path pdfgo.Path) bool {
		if err := p.ctx.Err(); err != nil {
			clipErr = err
			return false
		}
		if codecpdf.ClipContainsBoundary(path, p.matrix, origin.X, origin.Y, origin.W, origin.H) {
			return true
		}
		if clips == nil {
			clips = &Clips{Clip: make([]Clip, 0, n)}
			areas = make([]ClipArea, n)
			if origin.X != 0 || origin.Y != 0 {
				translation = pdfNumbers(1, 0, 0, 1, -origin.X, -origin.Y)
			}
		}
		index := len(clips.Clip)
		area := &areas[index]
		area.CTM = translation
		if len(path.Ops) != 0 {
			encoded, err := p.clipPath(path)
			if err != nil {
				clipErr = err
				return false
			}
			area.Path = encoded.path[:1:1]
		}
		for _, mark := range path.Text {
			entry, ok := p.clipTexts[mark]
			if !ok {
				count := p.objects.len()
				textCount := p.report.TextObjects
				if err := p.text(pdfgo.TextMark{Font: mark.Font, Glyphs: mark.Glyphs, Positions: mark.Positions, Matrix: mark.Matrix, Size: mark.Size, HorizontalScale: mark.HorizontalScale, Mode: 7, Clip: mark, Style: pdfgo.Style{Fill: pdfgo.Paint{Alpha: 1}}}); err != nil {
					clipErr = err
					return false
				}
				p.objects.truncate(count)
				p.report.TextObjects = textCount
				entry = p.clipTexts[mark]
			}
			if len(entry.paths) != 0 {
				area.Path = append(area.Path, entry.paths...)
			}
			if len(entry.texts) != 0 {
				area.Text = append(area.Text, entry.texts...)
			}
		}
		if len(area.Path)+len(area.Text) == 0 {
			fill, stroke := true, false
			area.Path = []PathObject{{Boundary: "0 0 1 1", AbbreviatedData: "M 0 0 C", Fill: &fill, Stroke: &stroke}}
		}
		clips.Clip = append(clips.Clip, Clip{Area: areas[index : index+1 : index+1]})
		return true
	})
	if clipErr != nil {
		return nil, clipErr
	}
	return clips, nil
}
