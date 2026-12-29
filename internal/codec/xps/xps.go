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
	"math"
	"strconv"

	"github.com/xiaoqidun/xpsgo"
)

// XPS逻辑单位与毫米换算常量
const (
	// MMPerUnit 表示单个XPS逻辑单位对应的毫米数
	MMPerUnit = 25.4 / 96.0
	// UnitPerMM 表示一毫米对应的XPS逻辑单位数
	UnitPerMM = 96.0 / 25.4
)

// Identity 返回二维单位仿射矩阵
// 返回: xpsgo.Matrix 单位矩阵
func Identity() xpsgo.Matrix {
	return xpsgo.Matrix{A: 1, D: 1}
}

// Multiply 计算两个仿射矩阵乘积a*b
// 入参: a 左矩阵, b 右矩阵
// 返回: xpsgo.Matrix 乘积矩阵
func Multiply(a, b xpsgo.Matrix) xpsgo.Matrix {
	return xpsgo.Matrix{
		A: a.A*b.A + a.C*b.B,
		B: a.B*b.A + a.D*b.B,
		C: a.A*b.C + a.C*b.D,
		D: a.B*b.C + a.D*b.D,
		E: a.A*b.E + a.C*b.F + a.E,
		F: a.B*b.E + a.D*b.F + a.F,
	}
}

// Scale 返回按x、y比例缩放的仿射矩阵
// 入参: sx 横向比例, sy 纵向比例
// 返回: xpsgo.Matrix 缩放矩阵
func Scale(sx, sy float64) xpsgo.Matrix {
	return xpsgo.Matrix{A: sx, D: sy}
}

// Invert 求二维仿射矩阵的逆矩阵，奇异矩阵返回false
// 入参: m 待求逆矩阵
// 返回: xpsgo.Matrix 逆矩阵, bool 是否可逆
func Invert(m xpsgo.Matrix) (xpsgo.Matrix, bool) {
	det := m.A*m.D - m.B*m.C
	if math.IsNaN(det) || math.IsInf(det, 0) || math.Abs(det) <= 1e-12 {
		return xpsgo.Matrix{}, false
	}
	inv := 1.0 / det
	return xpsgo.Matrix{
		A: m.D * inv,
		B: -m.B * inv,
		C: -m.C * inv,
		D: m.A * inv,
		E: (m.C*m.F - m.D*m.E) * inv,
		F: (m.B*m.E - m.A*m.F) * inv,
	}, true
}

// ApplyPoint 使用仿射矩阵变换二维点
// 入参: m 仿射矩阵, p 源坐标点
// 返回: xpsgo.Point 变换后的点
func ApplyPoint(m xpsgo.Matrix, p xpsgo.Point) xpsgo.Point {
	return xpsgo.Point{
		X: m.A*p.X + m.C*p.Y + m.E,
		Y: m.B*p.X + m.D*p.Y + m.F,
	}
}

// TransformRect 计算矩形经仿射矩阵变换后的轴对齐外接矩形
// 入参: m 仿射矩阵, r 源矩形
// 返回: xpsgo.Rect 外接矩形
func TransformRect(m xpsgo.Matrix, r xpsgo.Rect) xpsgo.Rect {
	corners := [4]xpsgo.Point{
		ApplyPoint(m, xpsgo.Point{X: r.X, Y: r.Y}),
		ApplyPoint(m, xpsgo.Point{X: r.X + r.Width, Y: r.Y}),
		ApplyPoint(m, xpsgo.Point{X: r.X, Y: r.Y + r.Height}),
		ApplyPoint(m, xpsgo.Point{X: r.X + r.Width, Y: r.Y + r.Height}),
	}
	minX, maxX := corners[0].X, corners[0].X
	minY, maxY := corners[0].Y, corners[0].Y
	for i := 1; i < 4; i++ {
		minX = min(minX, corners[i].X)
		maxX = max(maxX, corners[i].X)
		minY = min(minY, corners[i].Y)
		maxY = max(maxY, corners[i].Y)
	}
	return xpsgo.Rect{X: minX, Y: minY, Width: maxX - minX, Height: maxY - minY}
}

// IsUniformScale 判断矩阵线性部分是否为非退化各向同性缩放或旋转，返回尺度因子
// 入参: m 仿射矩阵
// 返回: float64 缩放比例, bool 是否各向同性
func IsUniformScale(m xpsgo.Matrix) (float64, bool) {
	sx := math.Hypot(m.A, m.B)
	sy := math.Hypot(m.C, m.D)
	if sx <= 1e-12 || sy <= 1e-12 {
		return 0, false
	}
	dot := m.A*m.C + m.B*m.D
	if math.Abs(sx-sy) > 1e-4*max(sx, sy) || math.Abs(dot) > 1e-4*sx*sy {
		return 0, false
	}
	return (sx + sy) * 0.5, true
}

// IsIdentity 判断仿射矩阵是否等价于单位矩阵
// 入参: m 仿射矩阵
// 返回: bool 是否为单位矩阵
func IsIdentity(m xpsgo.Matrix) bool {
	return math.Abs(m.A-1) <= 1e-9 && math.Abs(m.B) <= 1e-9 && math.Abs(m.C) <= 1e-9 && math.Abs(m.D-1) <= 1e-9 && math.Abs(m.E) <= 1e-9 && math.Abs(m.F) <= 1e-9
}

// appendTrimmedCoord 使用固定6位小数追加毫米坐标并去除尾部多余零与小数点，保留纳米级精度
// 入参: dst 目标字节缓冲, v 坐标值
// 返回: []byte 追加后的字节缓冲
func appendTrimmedCoord(dst []byte, v float64) []byte {
	if math.Abs(v) < 1e-12 {
		return append(dst, '0')
	}
	if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) >= 1e12 {
		return strconv.AppendFloat(dst, v, 'g', -1, 64)
	}
	start := len(dst)
	dst = strconv.AppendFloat(dst, v, 'f', 6, 64)
	end := len(dst)
	for end > start && dst[end-1] == '0' {
		end--
	}
	if end > start && dst[end-1] == '.' {
		end--
	}
	dst = dst[:end]
	if len(dst)-start == 2 && dst[start] == '-' && dst[start+1] == '0' {
		dst[start] = '0'
		dst = dst[:start+1]
	}
	return dst
}

// appendTrimmedNumber 追加通用数值，对常规毫米坐标保留6位小数并去尾零，对极小非零比例保留足够有效精度
// 入参: dst 目标字节缓冲, v 浮点数值
// 返回: []byte 追加后的字节缓冲
func appendTrimmedNumber(dst []byte, v float64) []byte {
	if math.Abs(v) < 1e-12 {
		return append(dst, '0')
	}
	av := math.Abs(v)
	if math.IsNaN(v) || math.IsInf(v, 0) || av >= 1e12 {
		return strconv.AppendFloat(dst, v, 'g', -1, 64)
	}
	if av < 1e-4 {
		return strconv.AppendFloat(dst, v, 'g', 9, 64)
	}
	return appendTrimmedCoord(dst, v)
}

// FormatNumbers 按OFD数值词法序列化空格分隔的浮点列表
// 入参: values 浮点值列表
// 返回: string 空格分隔字符串
func FormatNumbers(values ...float64) string {
	var buf [128]byte
	out := buf[:0]
	for i, v := range values {
		if i != 0 {
			out = append(out, ' ')
		}
		out = appendTrimmedNumber(out, v)
	}
	return string(out)
}

// FormatMatrix 按OFD六参数顺序格式化仿射矩阵并保留完整有效精度
// 入参: m 仿射矩阵
// 返回: string OFD CTM属性文本
func FormatMatrix(m xpsgo.Matrix) string {
	var buf [160]byte
	out := buf[:0]
	vals := [6]float64{m.A, m.B, m.C, m.D, m.E, m.F}
	for i, v := range vals {
		if i != 0 {
			out = append(out, ' ')
		}
		if math.Abs(v) < 1e-12 {
			out = append(out, '0')
			continue
		}
		if i < 4 {
			out = strconv.AppendFloat(out, v, 'g', 12, 64)
		} else {
			out = appendTrimmedNumber(out, v)
		}
	}
	return string(out)
}

// EffectiveMatrix 合并几何自身变换与外部累积变换
// 入参: geo XPS几何, stateMatrix 外部累积矩阵
// 返回: xpsgo.Matrix 合成后的变换矩阵
func EffectiveMatrix(geo *xpsgo.Geometry, stateMatrix xpsgo.Matrix) xpsgo.Matrix {
	if geo != nil && geo.Transform != nil {
		return Multiply(stateMatrix, *geo.Transform)
	}
	return stateMatrix
}

// GeometryBounds 计算几何经仿射变换后的毫米包围盒，支持直接将圆弧展开为贝塞尔采样
// 入参: geo XPS几何, matrix 变换矩阵
// 返回: xpsgo.Rect 轴对齐外接框, bool 是否包含有效坐标
func GeometryBounds(geo *xpsgo.Geometry, matrix xpsgo.Matrix) (xpsgo.Rect, bool) {
	if geo == nil || len(geo.Figures) == 0 {
		return xpsgo.Rect{}, false
	}
	m := EffectiveMatrix(geo, matrix)
	var minX, minY, maxX, maxY float64
	found := false
	addPt := func(pt xpsgo.Point) {
		if !found {
			minX, maxX, minY, maxY, found = pt.X, pt.X, pt.Y, pt.Y, true
			return
		}
		minX, maxX = min(minX, pt.X), max(maxX, pt.X)
		minY, maxY = min(minY, pt.Y), max(maxY, pt.Y)
	}
	for _, fig := range geo.Figures {
		cur := fig.StartPoint
		addPt(ApplyPoint(m, cur))
		for _, seg := range fig.Segments {
			switch seg.Kind {
			case xpsgo.GeometryLine:
				addPt(ApplyPoint(m, seg.Point))
			case xpsgo.GeometryQuadratic:
				addPt(ApplyPoint(m, seg.Control1))
				addPt(ApplyPoint(m, seg.Point))
			case xpsgo.GeometryCubic:
				addPt(ApplyPoint(m, seg.Control1))
				addPt(ApplyPoint(m, seg.Control2))
				addPt(ApplyPoint(m, seg.Point))
			case xpsgo.GeometryArc:
				cubics := arcToCubics(cur, seg)
				if len(cubics) == 0 {
					addPt(ApplyPoint(m, seg.Point))
				}
				for _, c := range cubics {
					addPt(ApplyPoint(m, c[0]))
					addPt(ApplyPoint(m, c[1]))
					addPt(ApplyPoint(m, c[2]))
				}
			}
			cur = seg.Point
		}
	}
	if !found {
		return xpsgo.Rect{}, false
	}
	return xpsgo.Rect{X: minX, Y: minY, Width: maxX - minX, Height: maxY - minY}, true
}

// AxisAlignedRect 判断单闭合填充几何经变换后是否为严格轴对齐矩形并返回归一化外接框
// 入参: geo XPS几何, matrix 变换矩阵
// 返回: xpsgo.Rect 轴对齐矩形, bool 是否为轴对齐矩形
func AxisAlignedRect(geo *xpsgo.Geometry, matrix xpsgo.Matrix) (xpsgo.Rect, bool) {
	if geo == nil || len(geo.Figures) != 1 {
		return xpsgo.Rect{}, false
	}
	fig := geo.Figures[0]
	if !fig.IsClosed || !fig.IsFilled || len(fig.Segments) < 3 {
		return xpsgo.Rect{}, false
	}
	m := EffectiveMatrix(geo, matrix)
	var pts [5]xpsgo.Point
	n := 1
	pts[0] = ApplyPoint(m, fig.StartPoint)
	for _, seg := range fig.Segments {
		if seg.Kind != xpsgo.GeometryLine {
			return xpsgo.Rect{}, false
		}
		pt := ApplyPoint(m, seg.Point)
		prev := pts[n-1]
		if math.Abs(pt.X-prev.X) <= 1e-6 && math.Abs(pt.Y-prev.Y) <= 1e-6 {
			continue
		}
		if n >= len(pts) {
			return xpsgo.Rect{}, false
		}
		pts[n] = pt
		n++
	}
	if n == 5 && math.Abs(pts[4].X-pts[0].X) <= 1e-6 && math.Abs(pts[4].Y-pts[0].Y) <= 1e-6 {
		n = 4
	}
	if n != 4 {
		return xpsgo.Rect{}, false
	}
	var prevHoriz bool
	for i := range 4 {
		a, b := pts[i], pts[(i+1)%4]
		dx, dy := math.Abs(b.X-a.X), math.Abs(b.Y-a.Y)
		horiz := dy <= 1e-5 && dx > 1e-6
		vert := dx <= 1e-5 && dy > 1e-6
		if !horiz && !vert {
			return xpsgo.Rect{}, false
		}
		if i > 0 && horiz == prevHoriz {
			return xpsgo.Rect{}, false
		}
		prevHoriz = horiz
	}
	minX, maxX := pts[0].X, pts[0].X
	minY, maxY := pts[0].Y, pts[0].Y
	for i := 1; i < 4; i++ {
		minX, maxX = min(minX, pts[i].X), max(maxX, pts[i].X)
		minY, maxY = min(minY, pts[i].Y), max(maxY, pts[i].Y)
	}
	if maxX <= minX || maxY <= minY {
		return xpsgo.Rect{}, false
	}
	return xpsgo.Rect{X: minX, Y: minY, Width: maxX - minX, Height: maxY - minY}, true
}

// GeometryToAbbreviatedData 将XPS几何转换为OFD AbbreviatedData，坐标相对于(offsetX, offsetY)平移
// 入参: geo XPS几何, matrix 变换到目标坐标系的矩阵, offsetX 原点横坐标, offsetY 原点纵坐标, fillOnly 是否仅输出填充子路径
// 返回: string OFD路径简写指令, bool 路径是否非空
func GeometryToAbbreviatedData(geo *xpsgo.Geometry, matrix xpsgo.Matrix, offsetX, offsetY float64, fillOnly bool) (string, bool) {
	if geo == nil || len(geo.Figures) == 0 {
		return "", false
	}
	m := EffectiveMatrix(geo, matrix)
	est := 0
	for _, fig := range geo.Figures {
		if !fillOnly || fig.IsFilled {
			est += 24 + len(fig.Segments)*28
		}
	}
	buf := make([]byte, 0, est)
	writeCoord := func(p xpsgo.Point) {
		buf = append(buf, ' ')
		buf = appendTrimmedCoord(buf, p.X-offsetX)
		buf = append(buf, ' ')
		buf = appendTrimmedCoord(buf, p.Y-offsetY)
	}
	written := false
	for _, fig := range geo.Figures {
		if fillOnly && !fig.IsFilled {
			continue
		}
		if written {
			buf = append(buf, ' ')
		}
		cur := fig.StartPoint
		buf = append(buf, 'M')
		writeCoord(ApplyPoint(m, cur))
		written = true
		for _, seg := range fig.Segments {
			switch seg.Kind {
			case xpsgo.GeometryLine:
				buf = append(buf, ' ', 'L')
				writeCoord(ApplyPoint(m, seg.Point))
			case xpsgo.GeometryQuadratic:
				buf = append(buf, ' ', 'Q')
				writeCoord(ApplyPoint(m, seg.Control1))
				writeCoord(ApplyPoint(m, seg.Point))
			case xpsgo.GeometryCubic:
				buf = append(buf, ' ', 'B')
				writeCoord(ApplyPoint(m, seg.Control1))
				writeCoord(ApplyPoint(m, seg.Control2))
				writeCoord(ApplyPoint(m, seg.Point))
			case xpsgo.GeometryArc:
				cubics := arcToCubics(cur, seg)
				if len(cubics) == 0 {
					buf = append(buf, ' ', 'L')
					writeCoord(ApplyPoint(m, seg.Point))
				} else {
					for _, c := range cubics {
						buf = append(buf, ' ', 'B')
						writeCoord(ApplyPoint(m, c[0]))
						writeCoord(ApplyPoint(m, c[1]))
						writeCoord(ApplyPoint(m, c[2]))
					}
				}
			}
			cur = seg.Point
		}
		if fig.IsClosed {
			buf = append(buf, ' ', 'C')
		}
	}
	return string(buf), written
}

// arcToCubics 将XPS端点参数椭圆弧精确分解为最多四段三次贝塞尔曲线
// 入参: start 起点坐标, seg 圆弧段定义
// 返回: [][3]xpsgo.Point 各三次贝塞尔段的控制点与终点
func arcToCubics(start xpsgo.Point, seg xpsgo.GeometrySegment) [][3]xpsgo.Point {
	isFinite := func(v float64) bool {
		return !math.IsNaN(v) && !math.IsInf(v, 0)
	}
	end := seg.Point
	if !isFinite(start.X) || !isFinite(start.Y) || !isFinite(end.X) || !isFinite(end.Y) || !isFinite(seg.RadiusX) || !isFinite(seg.RadiusY) || !isFinite(seg.RotationAngle) {
		return nil
	}
	if start == end {
		return nil
	}
	rx := math.Abs(seg.RadiusX)
	ry := math.Abs(seg.RadiusY)
	if rx <= 1e-12 || ry <= 1e-12 {
		return nil
	}
	phi := seg.RotationAngle * math.Pi / 180.0
	cosPhi, sinPhi := math.Cos(phi), math.Sin(phi)
	dx2 := (start.X - end.X) * 0.5
	dy2 := (start.Y - end.Y) * 0.5
	x1p := cosPhi*dx2 + sinPhi*dy2
	y1p := -sinPhi*dx2 + cosPhi*dy2
	rxSq, rySq := rx*rx, ry*ry
	x1pSq, y1pSq := x1p*x1p, y1p*y1p
	lambda := x1pSq/rxSq + y1pSq/rySq
	if !isFinite(lambda) {
		return nil
	}
	if lambda > 1 {
		scale := math.Sqrt(lambda)
		rx *= scale
		ry *= scale
		rxSq, rySq = rx*rx, ry*ry
		if !isFinite(rx) || !isFinite(ry) || !isFinite(rxSq) || !isFinite(rySq) {
			return nil
		}
	}
	num := rxSq*rySq - rxSq*y1pSq - rySq*x1pSq
	den := rxSq*y1pSq + rySq*x1pSq
	if !isFinite(num) || !isFinite(den) || den <= 1e-24 {
		return nil
	}
	factor := 0.0
	if num > 0 {
		factor = math.Sqrt(num / den)
	}
	if seg.IsLargeArc == seg.SweepClockwise {
		factor = -factor
	}
	cxp := factor * rx * y1p / ry
	cyp := -factor * ry * x1p / rx
	cx := cosPhi*cxp - sinPhi*cyp + (start.X+end.X)*0.5
	cy := sinPhi*cxp + cosPhi*cyp + (start.Y+end.Y)*0.5
	ux, uy := (x1p-cxp)/rx, (y1p-cyp)/ry
	vx, vy := (-x1p-cxp)/rx, (-y1p-cyp)/ry
	theta1 := vectorAngle(1, 0, ux, uy)
	dTheta := vectorAngle(ux, uy, vx, vy)
	if !seg.SweepClockwise && dTheta > 0 {
		dTheta -= 2 * math.Pi
	} else if seg.SweepClockwise && dTheta < 0 {
		dTheta += 2 * math.Pi
	}
	if !isFinite(cx) || !isFinite(cy) || !isFinite(theta1) || !isFinite(dTheta) {
		return nil
	}
	steps := max(1, int(math.Ceil(math.Abs(dTheta)/(math.Pi*0.5))))
	delta := dTheta / float64(steps)
	alpha := (4.0 / 3.0) * math.Tan(delta*0.25)
	if !isFinite(alpha) {
		return nil
	}
	result := make([][3]xpsgo.Point, 0, steps)
	for i := range steps {
		t1 := theta1 + float64(i)*delta
		t2 := t1 + delta
		cos1, sin1 := math.Cos(t1), math.Sin(t1)
		cos2, sin2 := math.Cos(t2), math.Sin(t2)
		p1x, p1y := cos1-alpha*sin1, sin1+alpha*cos1
		p2x, p2y := cos2+alpha*sin2, sin2-alpha*cos2
		mapPt := func(px, py float64) xpsgo.Point {
			return xpsgo.Point{
				X: cx + cosPhi*rx*px - sinPhi*ry*py,
				Y: cy + sinPhi*rx*px + cosPhi*ry*py,
			}
		}
		p1 := mapPt(p1x, p1y)
		p2 := mapPt(p2x, p2y)
		endPt := mapPt(cos2, sin2)
		if i == steps-1 {
			endPt = end
		}
		if !isFinite(p1.X) || !isFinite(p1.Y) || !isFinite(p2.X) || !isFinite(p2.Y) || !isFinite(endPt.X) || !isFinite(endPt.Y) {
			return nil
		}
		result = append(result, [3]xpsgo.Point{p1, p2, endPt})
	}
	return result
}

// vectorAngle 计算二维向量u到v的有向夹角
// 入参: ux, uy 向量u分量, vx, vy 向量v分量
// 返回: float64 弧度夹角
func vectorAngle(ux, uy, vx, vy float64) float64 {
	dot := ux*vx + uy*vy
	det := ux*vy - uy*vx
	return math.Atan2(det, dot)
}

// MapLineCap 将XPS线帽枚举转换为OFD标准线帽名称
// 入参: cap XPS线帽
// 返回: string OFD线帽名称
func MapLineCap(cap xpsgo.LineCap) string {
	switch cap {
	case xpsgo.LineCapRound:
		return "Round"
	case xpsgo.LineCapSquare:
		return "Square"
	default:
		return "Butt"
	}
}

// MapLineJoin 将XPS折角连接样式转换为OFD标准连接名称
// 入参: join XPS折角连接
// 返回: string OFD连接名称
func MapLineJoin(join xpsgo.LineJoin) string {
	switch join {
	case xpsgo.LineJoinRound:
		return "Round"
	case xpsgo.LineJoinBevel:
		return "Bevel"
	default:
		return "Miter"
	}
}

// MapReflectMethod 将XPS平铺翻转模式转换为OFD图案反射方式
// 入参: mode XPS平铺模式
// 返回: string OFD反射方式
func MapReflectMethod(mode xpsgo.TileMode) string {
	switch mode {
	case xpsgo.TileFlipX:
		return "Column"
	case xpsgo.TileFlipY:
		return "Row"
	case xpsgo.TileFlipXY:
		return "RowAndColumn"
	default:
		return "Normal"
	}
}

// MapSpreadMethod 将XPS渐变延展方式转换为OFD渐变映射类型
// 入参: method XPS渐变延展方式
// 返回: string OFD MapType取值
func MapSpreadMethod(method xpsgo.SpreadMethod) string {
	switch method {
	case xpsgo.SpreadRepeat:
		return "Repeat"
	case xpsgo.SpreadReflect:
		return "Reflect"
	default:
		return "Direct"
	}
}

// NeedsStrokeOutline 判断路径描边是否因异形线帽、三角帽、部分未描边段或非均匀变换而需展开为填充几何
// 入参: ev XPS路径绘制事件, matrix 有效变换矩阵
// 返回: bool 是否需要描边展开
func NeedsStrokeOutline(ev xpsgo.WalkPathEvent, matrix xpsgo.Matrix) bool {
	if ev.Stroke == nil || ev.StrokeThickness <= 0 {
		return false
	}
	if ev.StrokeStartLineCap == xpsgo.LineCapTriangle || ev.StrokeEndLineCap == xpsgo.LineCapTriangle || ev.StrokeDashCap == xpsgo.LineCapTriangle {
		return true
	}
	if ev.StrokeStartLineCap != ev.StrokeEndLineCap {
		return true
	}
	if len(ev.StrokeDashArray) > 0 && ev.StrokeDashCap != "" && ev.StrokeDashCap != ev.StrokeStartLineCap {
		return true
	}
	if _, uniform := IsUniformScale(matrix); !uniform {
		return true
	}
	if ev.Data != nil {
		for _, fig := range ev.Data.Figures {
			for _, seg := range fig.Segments {
				if !seg.IsStroked {
					return true
				}
			}
		}
	}
	return false
}
