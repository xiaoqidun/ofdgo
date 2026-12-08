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
	"encoding/xml"
	"fmt"
	"image/color"
	"math"
	"slices"
	"strconv"
	"strings"
)

// GouraudShd 高洛德渐变，按EdgeFlag连接三角形
type GouraudShd struct {
	Extend    int        `xml:"Extend,attr,omitempty"`
	Point     []ShdPoint `xml:"Point"`
	BackColor *ShdColor  `xml:"BackColor,omitempty"`
}

// LaGouraudShd 格构高洛德渐变，按行排列控制点
type LaGouraudShd struct {
	VerticesPerRow int        `xml:"VerticesPerRow,attr"`
	Extend         int        `xml:"Extend,attr,omitempty"`
	Point          []ShdPoint `xml:"Point"`
	BackColor      *ShdColor  `xml:"BackColor,omitempty"`
}

// ShdPoint 网格控制点及基本颜色
type ShdPoint struct {
	X        float64  `xml:"X,attr"`
	Y        float64  `xml:"Y,attr"`
	EdgeFlag int      `xml:"EdgeFlag,attr,omitempty"`
	Color    ShdColor `xml:"Color"`
}

// MeshVertex 保存局部毫米坐标、原颜色分量及非预乘透明度
type MeshVertex struct {
	Point   Point
	Space   string
	Values  [4]float64
	Alpha   float64
	profile *colorProfile
}

// MeshShading 保存后端无关的三角网格，后出现的三角形覆盖先出现的三角形
type MeshShading struct {
	Triangles  [][3]MeshVertex
	Background color.RGBA
}

// MeshSampler 保存独立网格快照、预计算重心参数和空间索引，支持并发采样
type MeshSampler struct {
	mesh  MeshShading
	tris  []meshPrecompTri
	nodes []meshSampleNode
}

// meshPrecompTri 保存预计算重心线性系数、外扩包围盒与原始绘制顺序
type meshPrecompTri struct {
	cx, cy                 float64
	uX, uY, vX, vY         float64
	minX, minY, maxX, maxY float64
	centX, centY           float64
	order                  int
	fallback               bool
	tri                    [3]MeshVertex
}

// meshSampleNode 保存空间BVH节点包围盒、叶子区间、右子树与最大绘制顺序
type meshSampleNode struct {
	minX, minY, maxX, maxY float64
	first, count           int
	right                  int
	maxOrder               int
}

// meshSAHBucket 保存SAH分桶划分时的包围盒与三角形计数
type meshSAHBucket struct {
	minX, minY, maxX, maxY float64
	count                  int
}

// meshTriangleColor 按面积权重采样单个三角形，范围外不产生颜色
// 入参: triangle 三角形顶点, x 横坐标, y 纵坐标
// 返回: color.RGBA 预乘颜色, bool 是否位于三角形内
func meshTriangleColor(triangle *[3]MeshVertex, x, y float64) (color.RGBA, bool) {
	a, b, c := triangle[0].Point, triangle[1].Point, triangle[2].Point
	d := (b.Y-c.Y)*(a.X-c.X) + (c.X-b.X)*(a.Y-c.Y)
	if d == 0 {
		return color.RGBA{}, false
	}
	u := ((b.Y-c.Y)*(x-c.X) + (c.X-b.X)*(y-c.Y)) / d
	v := ((c.Y-a.Y)*(x-c.X) + (a.X-c.X)*(y-c.Y)) / d
	w := 1 - u - v
	if u < -1e-12 || v < -1e-12 || w < -1e-12 {
		return color.RGBA{}, false
	}
	return meshInterpolateColor(triangle, u, v, w), true
}

// meshInterpolateColor 按重心权重插值三角形顶点颜色分量并预乘输出
// 入参: triangle 三角形顶点, u 顶点0权重, v 顶点1权重, w 顶点2权重
// 返回: color.RGBA 预乘颜色
func meshInterpolateColor(triangle *[3]MeshVertex, u, v, w float64) color.RGBA {
	v0, v1, v2 := &triangle[0], &triangle[1], &triangle[2]
	alpha := u*v0.Alpha + v*v1.Alpha + w*v2.Alpha
	values := [4]float64{
		u*v0.Values[0] + v*v1.Values[0] + w*v2.Values[0],
		u*v0.Values[1] + v*v1.Values[1] + w*v2.Values[1],
		u*v0.Values[2] + v*v1.Values[2] + w*v2.Values[2],
		u*v0.Values[3] + v*v1.Values[3] + w*v2.Values[3],
	}
	red, green, blue := v0.rgb(values)
	return color.RGBA{meshByte(red * alpha), meshByte(green * alpha), meshByte(blue * alpha), meshByte(alpha)}
}

// sample 使用预计算重心系数无除法采样单个三角形，异常尺度自动回退精确公式
// 入参: x 横坐标, y 纵坐标
// 返回: color.RGBA 预乘颜色, bool 是否位于三角形内
func (t *meshPrecompTri) sample(x, y float64) (color.RGBA, bool) {
	if x < t.minX || x > t.maxX || y < t.minY || y > t.maxY {
		return color.RGBA{}, false
	}
	if t.fallback {
		return meshTriangleColor(&t.tri, x, y)
	}
	dx, dy := x-t.cx, y-t.cy
	u := t.uX*dx + t.uY*dy
	if u < -1e-12 {
		return color.RGBA{}, false
	}
	v := t.vX*dx + t.vY*dy
	if v < -1e-12 {
		return color.RGBA{}, false
	}
	w := 1 - u - v
	if w < -1e-12 {
		return color.RGBA{}, false
	}
	return meshInterpolateColor(&t.tri, u, v, w), true
}

// buildPrecompTri 预计算单个三角形的重心线性边缘向量、逆分母与容差包围盒
// 入参: tri 三角形顶点, order 原始绘制顺序索引
// 返回: meshPrecompTri 预计算三角形, bool 是否非退化有效
func buildPrecompTri(tri [3]MeshVertex, order int) (meshPrecompTri, bool) {
	a, b, c := tri[0].Point, tri[1].Point, tri[2].Point
	e0x, e0y := b.Y-c.Y, c.X-b.X
	e1x, e1y := c.Y-a.Y, a.X-c.X
	d := e0x*(a.X-c.X) + e0y*(a.Y-c.Y)
	if d == 0 {
		return meshPrecompTri{}, false
	}
	pt := meshPrecompTri{cx: c.X, cy: c.Y, order: order, tri: tri}
	if !finite(d) {
		pt.minX, pt.minY, pt.maxX, pt.maxY = math.Inf(-1), math.Inf(-1), math.Inf(1), math.Inf(1)
		pt.fallback = true
		return pt, true
	}
	minX := min(a.X, min(b.X, c.X))
	maxX := max(a.X, max(b.X, c.X))
	minY := min(a.Y, min(b.Y, c.Y))
	maxY := max(a.Y, max(b.Y, c.Y))
	if finite(minX) && finite(minY) && finite(maxX) && finite(maxY) {
		dx := 2e-12*(maxX-minX) + 1e-14*math.Max(math.Abs(minX), math.Abs(maxX))
		dy := 2e-12*(maxY-minY) + 1e-14*math.Max(math.Abs(minY), math.Abs(maxY))
		pt.minX, pt.maxX = math.Nextafter(minX-dx, math.Inf(-1)), math.Nextafter(maxX+dx, math.Inf(1))
		pt.minY, pt.maxY = math.Nextafter(minY-dy, math.Inf(-1)), math.Nextafter(maxY+dy, math.Inf(1))
		pt.centX = (a.X + b.X + c.X) * (1.0 / 3.0)
		pt.centY = (a.Y + b.Y + c.Y) * (1.0 / 3.0)
	} else {
		pt.minX, pt.minY, pt.maxX, pt.maxY = math.Inf(-1), math.Inf(-1), math.Inf(1), math.Inf(1)
	}
	invD := 1.0 / d
	uX, uY := e0x*invD, e0y*invD
	vX, vY := e1x*invD, e1y*invD
	if !finite(invD) || invD == 0 || !finite(uX) || !finite(uY) || !finite(vX) || !finite(vY) {
		pt.fallback = true
		return pt, true
	}
	pt.uX, pt.uY, pt.vX, pt.vY = uX, uY, vX, vY
	return pt, true
}

// meshTriangleIndices 校验控制点并生成共享边或格构三角形编号
// 入参: points 控制点, columns 每行点数，零表示非格构, extend 延伸标志
// 返回: [][3]int 三角形顶点编号, error 非法拓扑
func meshTriangleIndices(points []ShdPoint, columns, extend int) ([][3]int, error) {
	if len(points) < 3 || extend < 0 || extend > 1 {
		return nil, fmt.Errorf("invalid mesh shading")
	}
	if columns != 0 && (columns < 2 || columns > len(points)/2 || len(points)%columns != 0) {
		return nil, fmt.Errorf("invalid lattice shading dimensions")
	}
	for i, p := range points {
		if !finite(p.X) || !finite(p.Y) || p.EdgeFlag < 0 || p.EdgeFlag > 2 {
			return nil, fmt.Errorf("invalid mesh shading point %d", i)
		}
	}
	var result [][3]int
	if columns != 0 {
		for i := columns; i < len(points); i++ {
			if i%columns != 0 {
				result = append(result, [3]int{i - columns - 1, i - columns, i - 1}, [3]int{i - columns, i - 1, i})
			}
		}
		return result, nil
	}
	var triangle [3]int
	for i := 0; i < len(points); {
		switch points[i].EdgeFlag {
		case 0:
			if len(points)-i < 3 {
				return nil, fmt.Errorf("incomplete mesh shading triangle")
			}
			triangle = [3]int{i, i + 1, i + 2}
			i += 3
		case 1, 2:
			if i == 0 {
				return nil, fmt.Errorf("mesh shading starts with a shared edge")
			}
			if points[i].EdgeFlag == 1 {
				triangle[0] = triangle[1]
			}
			triangle[1], triangle[2] = triangle[2], i
			i++
		}
		result = append(result, triangle)
	}
	return result, nil
}

// meshRGB 将插值后的颜色分量转换为RGB
// 入参: space 颜色模型, values 分量
// 返回: float64 红、绿、蓝分量
func meshRGB(space string, values [4]float64) (float64, float64, float64) {
	return (MeshVertex{Space: space}).rgb(values)
}

// meshByte 将归一化颜色分量量化为八位整数
// 入参: value 分量
// 返回: uint8 量化结果
func meshByte(value float64) uint8 { return uint8(math.Round(math.Max(0, math.Min(1, value)) * 255)) }

// UnmarshalXML 解析高洛德渐变的控制点和背景色
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (s *GouraudShd) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*s = GouraudShd{}
	if value := strings.TrimSpace(attrValue(start, "Extend")); value != "" {
		number, err := strconv.Atoi(value)
		if err != nil {
			return err
		}
		s.Extend = number
	}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		switch node.Name.Local {
		case "Point":
			return d.DecodeElement(&s.Point, &node)
		case "BackColor":
			return d.DecodeElement(&s.BackColor, &node)
		default:
			return d.Skip()
		}
	})
}

// UnmarshalXML 解析格构高洛德渐变的每行控制点数、控制点和背景色
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (s *LaGouraudShd) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*s = LaGouraudShd{}
	for _, field := range []struct {
		name   string
		target *int
	}{
		{"Extend", &s.Extend}, {"VerticesPerRow", &s.VerticesPerRow},
	} {
		if value := strings.TrimSpace(attrValue(start, field.name)); value != "" {
			number, err := strconv.Atoi(value)
			if err != nil {
				return err
			}
			*field.target = number
		}
	}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		switch node.Name.Local {
		case "Point":
			return d.DecodeElement(&s.Point, &node)
		case "BackColor":
			return d.DecodeElement(&s.BackColor, &node)
		default:
			return d.Skip()
		}
	})
}

// UnmarshalXML 解析网格控制点坐标、连接标志和基本颜色
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (p *ShdPoint) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*p = ShdPoint{}
	for _, field := range []struct {
		name   string
		target *float64
	}{
		{"X", &p.X}, {"Y", &p.Y},
	} {
		if value := strings.TrimSpace(attrValue(start, field.name)); value != "" {
			number, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return err
			}
			*field.target = number
		}
	}
	if value := strings.TrimSpace(attrValue(start, "EdgeFlag")); value != "" {
		number, err := strconv.Atoi(value)
		if err != nil {
			return err
		}
		p.EdgeFlag = number
	}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		if node.Name.Local == "Color" {
			return d.DecodeElement(&p.Color, &node)
		}
		return d.Skip()
	})
}

// At 按三角形面积权重插值原颜色分量，返回预乘RGBA
// 入参: x 横坐标, y 纵坐标
// 返回: color.RGBA 采样颜色
func (m *MeshShading) At(x, y float64) color.RGBA {
	for i := len(m.Triangles) - 1; i >= 0; i-- {
		if value, ok := meshTriangleColor(&m.Triangles[i], x, y); ok {
			return value
		}
	}
	return m.Background
}

// NewSampler 创建网格快照并预计算三角形重心与SAH空间索引，后续修改原网格不影响采样结果
// 返回: *MeshSampler 只读采样器
func (m *MeshShading) NewSampler() *MeshSampler {
	s := &MeshSampler{}
	if m == nil {
		return s
	}
	s.mesh = MeshShading{Background: m.Background}
	if len(m.Triangles) == 0 {
		return s
	}
	s.tris = make([]meshPrecompTri, 0, len(m.Triangles))
	for i, tri := range m.Triangles {
		if pt, ok := buildPrecompTri(tri, i); ok {
			s.tris = append(s.tris, pt)
		}
	}
	if len(s.tris) > 4 {
		s.nodes = make([]meshSampleNode, 0, len(s.tris))
		s.build(0, len(s.tris))
	}
	return s
}

// At 采样快照中的预乘颜色，按最长轴SAH空间BVH与最大绘制顺序剪枝，后绘制的三角形优先
// 入参: x 横坐标, y 纵坐标
// 返回: color.RGBA 预乘颜色
func (s *MeshSampler) At(x, y float64) color.RGBA {
	if len(s.tris) == 0 || !finite(x) || !finite(y) {
		return s.mesh.Background
	}
	if len(s.nodes) == 0 {
		for i := len(s.tris) - 1; i >= 0; i-- {
			if value, ok := s.tris[i].sample(x, y); ok {
				return value
			}
		}
		return s.mesh.Background
	}
	root := s.nodes[0]
	if x < root.minX || x > root.maxX || y < root.minY || y > root.maxY {
		return s.mesh.Background
	}
	var stack [64]int
	stack[0] = 0
	top := 1
	bestOrder := -1
	var bestColor color.RGBA
	for top > 0 {
		top--
		idx := stack[top]
		node := s.nodes[idx]
		if node.maxOrder <= bestOrder || x < node.minX || x > node.maxX || y < node.minY || y > node.maxY {
			continue
		}
		if node.count > 0 {
			for i := node.first + node.count - 1; i >= node.first; i-- {
				t := &s.tris[i]
				if t.order <= bestOrder {
					break
				}
				if value, ok := t.sample(x, y); ok {
					bestOrder = t.order
					bestColor = value
					break
				}
			}
			continue
		}
		leftIdx, rightIdx := idx+1, node.right
		leftNode, rightNode := s.nodes[leftIdx], s.nodes[rightIdx]
		leftHit := leftNode.maxOrder > bestOrder && x >= leftNode.minX && x <= leftNode.maxX && y >= leftNode.minY && y <= leftNode.maxY
		rightHit := rightNode.maxOrder > bestOrder && x >= rightNode.minX && x <= rightNode.maxX && y >= rightNode.minY && y <= rightNode.maxY
		if leftHit && rightHit {
			if top+2 <= len(stack) {
				if rightNode.maxOrder >= leftNode.maxOrder {
					stack[top] = leftIdx
					stack[top+1] = rightIdx
				} else {
					stack[top] = rightIdx
					stack[top+1] = leftIdx
				}
				top += 2
			} else {
				if rightNode.maxOrder >= leftNode.maxOrder {
					s.sampleRecursive(rightIdx, x, y, &bestOrder, &bestColor)
					s.sampleRecursive(leftIdx, x, y, &bestOrder, &bestColor)
				} else {
					s.sampleRecursive(leftIdx, x, y, &bestOrder, &bestColor)
					s.sampleRecursive(rightIdx, x, y, &bestOrder, &bestColor)
				}
			}
		} else if leftHit {
			stack[top] = leftIdx
			top++
		} else if rightHit {
			stack[top] = rightIdx
			top++
		}
	}
	if bestOrder >= 0 {
		return bestColor
	}
	return s.mesh.Background
}

// outline 返回方向一致的三角形轮廓，供绘制裁剪和对象度量共用
// 返回: GeometryPath 非零绕数填充轮廓
func (m *MeshShading) outline() GeometryPath {
	var path GeometryPath
	for _, t := range m.Triangles {
		a, b, c := t[0].Point, t[1].Point, t[2].Point
		cross := (b.X-a.X)*(c.Y-a.Y) - (b.Y-a.Y)*(c.X-a.X)
		if cross == 0 {
			continue
		}
		if cross < 0 {
			b, c = c, b
		}
		path = append(path, GeometrySegment{Verb: GeometryMove, End: a}, GeometrySegment{Verb: GeometryLine, End: b}, GeometrySegment{Verb: GeometryLine, End: c}, GeometrySegment{Verb: GeometryClose})
	}
	return path
}

// resolveMesh 按GB/T33190的三角形连接规则解析网格
// 入参: fill 网格颜色
// 返回: *MeshShading 网格画刷, error 无效控制点
func (r *Renderer) resolveMesh(fill *FillColor) (*MeshShading, error) {
	var points []ShdPoint
	var back *ShdColor
	var extend, columns int
	if node := fill.GouraudShd; node != nil {
		points, back, extend = node.Point, node.BackColor, node.Extend
	} else {
		node := fill.LaGouraudShd
		points, back, extend, columns = node.Point, node.BackColor, node.Extend, node.VerticesPerRow
		if columns == 0 {
			return nil, fmt.Errorf("invalid lattice shading dimensions")
		}
	}
	indices, err := meshTriangleIndices(points, columns, extend)
	if err != nil {
		return nil, err
	}
	vertices := make([]MeshVertex, len(points))
	for i, point := range points {
		space := point.Color.ColorSpace
		kind, values, err := r.colorComponents(point.Color.Value, point.Color.Index, space)
		if err != nil {
			return nil, err
		}
		profile, err := r.reader.colorProfile(r.colorDefinition(space))
		if err != nil {
			return nil, err
		}
		alpha := 1.0
		if value := mergeAlpha(point.Color.Alpha, fill.Alpha); value != nil {
			alpha = float64(*value) / 255
		}
		vertices[i] = MeshVertex{Point: Point{X: point.X, Y: point.Y}, Space: kind, Values: values, Alpha: alpha, profile: profile}
	}
	mesh := &MeshShading{}
	if extend == 1 && back != nil {
		space := back.ColorSpace
		var err error
		mesh.Background, err = r.ResolveColor(back.Value, back.Index, space, mergeAlpha(back.Alpha, fill.Alpha))
		if err != nil {
			return nil, err
		}
	}
	for _, triangle := range indices {
		mesh.Triangles = append(mesh.Triangles, [3]MeshVertex{vertices[triangle[0]], vertices[triangle[1]], vertices[triangle[2]]})
	}
	for i := range mesh.Triangles {
		t := &mesh.Triangles[i]
		if !t[0].sameSpace(t[1]) || !t[0].sameSpace(t[2]) {
			for j := range t {
				r, g, b := t[j].rgb(t[j].Values)
				t[j].Space, t[j].Values = "RGB", [4]float64{r, g, b}
				t[j].profile = nil
			}
		}
	}
	return mesh, nil
}

// sameSpace 判断分量能否在原颜色空间内插值，不混合不同ICC定义的分量
// 入参: other 另一顶点
// 返回: bool 模型及配置是否相同
func (v MeshVertex) sameSpace(other MeshVertex) bool {
	if v.Space != other.Space {
		return false
	}
	if v.profile == other.profile {
		return true
	}
	return v.profile != nil && other.profile != nil && v.profile.space.Equal(other.profile.space)
}

// rgb 转换采样分量，插值浮点误差裁切到源空间单位区间
// 入参: values 插值分量
// 返回: float64 红、绿、蓝分量
func (v MeshVertex) rgb(values [4]float64) (float64, float64, float64) {
	for i := range values {
		values[i] = math.Max(0, math.Min(1, values[i]))
	}
	rgb, err := displayColor(v.Space, values, v.profile)
	if err != nil {
		return 0, 0, 0
	}
	return rgb[0], rgb[1], rgb[2]
}

// meshBoxArea 计算二维包围盒表面积权重供SAH划分评估
// 入参: minX 最小X, minY 最小Y, maxX 最大X, maxY 最大Y
// 返回: float64 有效面积权重
func meshBoxArea(minX, minY, maxX, maxY float64) float64 {
	dx, dy := maxX-minX, maxY-minY
	if dx <= 0 || dy <= 0 || !finite(dx) || !finite(dy) {
		return 0
	}
	return dx*dy + 1e-12*(dx+dy)
}

// build 按最长轴SAH分桶或质心中位划分空间BVH，保留每个三角形的原始绘制顺序索引
// 入参: first 起始三角形, end 结束位置
// 返回: int 节点位置
func (s *MeshSampler) build(first, end int) int {
	index := len(s.nodes)
	s.nodes = append(s.nodes, meshSampleNode{})
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	cMinX, cMinY := math.Inf(1), math.Inf(1)
	cMaxX, cMaxY := math.Inf(-1), math.Inf(-1)
	maxOrder := -1
	for i := first; i < end; i++ {
		t := &s.tris[i]
		minX, minY = math.Min(minX, t.minX), math.Min(minY, t.minY)
		maxX, maxY = math.Max(maxX, t.maxX), math.Max(maxY, t.maxY)
		if finite(t.centX) && finite(t.centY) {
			cMinX, cMinY = math.Min(cMinX, t.centX), math.Min(cMinY, t.centY)
			cMaxX, cMaxY = math.Max(cMaxX, t.centX), math.Max(cMaxY, t.centY)
		}
		if t.order > maxOrder {
			maxOrder = t.order
		}
	}
	count := end - first
	if count <= 4 {
		slices.SortFunc(s.tris[first:end], func(a, b meshPrecompTri) int {
			if a.order < b.order {
				return -1
			}
			if a.order > b.order {
				return 1
			}
			return 0
		})
		s.nodes[index] = meshSampleNode{minX: minX, minY: minY, maxX: maxX, maxY: maxY, first: first, count: count, maxOrder: maxOrder}
		return index
	}
	spanX, spanY := cMaxX-cMinX, cMaxY-cMinY
	axisY := finite(spanY) && (!finite(spanX) || spanY > spanX)
	cMin, span := cMinX, spanX
	if axisY {
		cMin, span = cMinY, spanY
	}
	middle := first + count/2
	if finite(span) && span > 0 {
		const numBuckets = 8
		var buckets [numBuckets]meshSAHBucket
		for i := range buckets {
			buckets[i] = meshSAHBucket{minX: math.Inf(1), minY: math.Inf(1), maxX: math.Inf(-1), maxY: math.Inf(-1)}
		}
		scale := float64(numBuckets) / span
		for i := first; i < end; i++ {
			t := &s.tris[i]
			c := t.centX
			if axisY {
				c = t.centY
			}
			b := int((c - cMin) * scale)
			if b < 0 {
				b = 0
			} else if b >= numBuckets {
				b = numBuckets - 1
			}
			bk := &buckets[b]
			bk.count++
			bk.minX, bk.minY = math.Min(bk.minX, t.minX), math.Min(bk.minY, t.minY)
			bk.maxX, bk.maxY = math.Max(bk.maxX, t.maxX), math.Max(bk.maxY, t.maxY)
		}
		var leftCost [numBuckets - 1]float64
		var leftCount [numBuckets - 1]int
		lMinX, lMinY, lMaxX, lMaxY, lCnt := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1), 0
		for i := range numBuckets - 1 {
			bk := buckets[i]
			if bk.count > 0 {
				lMinX, lMinY = math.Min(lMinX, bk.minX), math.Min(lMinY, bk.minY)
				lMaxX, lMaxY = math.Max(lMaxX, bk.maxX), math.Max(lMaxY, bk.maxY)
				lCnt += bk.count
			}
			leftCount[i] = lCnt
			leftCost[i] = float64(lCnt) * meshBoxArea(lMinX, lMinY, lMaxX, lMaxY)
		}
		bestSplit := -1
		bestCost := math.Inf(1)
		rMinX, rMinY, rMaxX, rMaxY, rCnt := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1), 0
		for i := numBuckets - 1; i > 0; i-- {
			bk := buckets[i]
			if bk.count > 0 {
				rMinX, rMinY = math.Min(rMinX, bk.minX), math.Min(rMinY, bk.minY)
				rMaxX, rMaxY = math.Max(rMaxX, bk.maxX), math.Max(rMaxY, bk.maxY)
				rCnt += bk.count
			}
			if leftCount[i-1] > 0 && rCnt > 0 {
				cost := leftCost[i-1] + float64(rCnt)*meshBoxArea(rMinX, rMinY, rMaxX, rMaxY)
				if cost < bestCost {
					bestCost = cost
					bestSplit = i
				}
			}
		}
		if bestSplit > 0 {
			i, j := first, end-1
			for i <= j {
				c := s.tris[i].centX
				if axisY {
					c = s.tris[i].centY
				}
				b := int((c - cMin) * scale)
				if b < 0 {
					b = 0
				} else if b >= numBuckets {
					b = numBuckets - 1
				}
				if b < bestSplit {
					i++
				} else {
					s.tris[i], s.tris[j] = s.tris[j], s.tris[i]
					j--
				}
			}
			if i > first && i < end {
				middle = i
			}
		} else {
			slices.SortFunc(s.tris[first:end], func(a, b meshPrecompTri) int {
				ca, cb := a.centX, b.centX
				if axisY {
					ca, cb = a.centY, b.centY
				}
				if ca < cb {
					return -1
				}
				if ca > cb {
					return 1
				}
				if a.order < b.order {
					return -1
				}
				if a.order > b.order {
					return 1
				}
				return 0
			})
		}
	}
	left := s.build(first, middle)
	right := s.build(middle, end)
	a, b := s.nodes[left], s.nodes[right]
	s.nodes[index] = meshSampleNode{minX: math.Min(a.minX, b.minX), minY: math.Min(a.minY, b.minY), maxX: math.Max(a.maxX, b.maxX), maxY: math.Max(a.maxY, b.maxY), right: right, maxOrder: max(a.maxOrder, b.maxOrder)}
	return index
}

// sampleRecursive 在极深退化树超出固定栈深时回退递归采样，保持最大绘制顺序剪枝
// 入参: idx 节点索引, x 横坐标, y 纵坐标, bestOrder 当前最高绘制顺序指针, bestColor 当前命中颜色指针
func (s *MeshSampler) sampleRecursive(idx int, x, y float64, bestOrder *int, bestColor *color.RGBA) {
	node := s.nodes[idx]
	if node.maxOrder <= *bestOrder || x < node.minX || x > node.maxX || y < node.minY || y > node.maxY {
		return
	}
	if node.count > 0 {
		for i := node.first + node.count - 1; i >= node.first; i-- {
			t := &s.tris[i]
			if t.order <= *bestOrder {
				break
			}
			if value, ok := t.sample(x, y); ok {
				*bestOrder = t.order
				*bestColor = value
				break
			}
		}
		return
	}
	leftIdx, rightIdx := idx+1, node.right
	if s.nodes[rightIdx].maxOrder >= s.nodes[leftIdx].maxOrder {
		s.sampleRecursive(rightIdx, x, y, bestOrder, bestColor)
		s.sampleRecursive(leftIdx, x, y, bestOrder, bestColor)
	} else {
		s.sampleRecursive(leftIdx, x, y, bestOrder, bestColor)
		s.sampleRecursive(rightIdx, x, y, bestOrder, bestColor)
	}
}
