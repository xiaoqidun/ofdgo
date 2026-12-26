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
	"unicode"
	"unicode/utf8"

	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	"github.com/xiaoqidun/pdfgo"
)

// 画刷类型，区分纯色、渐变和图案填充
const (
	PaintNone PaintKind = iota
	PaintSolid
	PaintLinear
	PaintRadial
	PaintPattern
	PaintMesh
)

// ofdDeviceRGBSpace 保存包级只读DeviceRGB目标颜色空间
var ofdDeviceRGBSpace = &pdfgo.ColorSpace{Model: "DeviceRGB"}

// PatternPaint 底纹画刷
type PatternPaint struct {
	*Pattern
	Color FillColor
	Alpha *int
}

// ColorStop 保存渐变区间位置及预乘RGBA颜色节点
type ColorStop struct {
	Offset float64
	Color  color.RGBA
}

// PaintKind 区分无画刷、纯色、轴向渐变、径向渐变、图案和网格渐变
type PaintKind uint8

// Paint 保存后端无关的颜色、渐变和图案，不修改源节点
type Paint struct {
	Kind     PaintKind
	Color    color.RGBA
	Gradient *Shading
	Pattern  *PatternPaint
	Mesh     *MeshShading
}

// Shading 保存OFD对象局部坐标中的渐变，单位为毫米，纵轴向下
// Extend、MapType和MapUnit保留标准的延伸及重复语义
// Sample存在时按单位区间采样源颜色变换，Stops仍保存各段的显示颜色
type Shading struct {
	Start, End                   Point
	StartRadius, EndRadius       float64
	Stops                        []ColorStop
	Extend, MapType              string
	MapUnit, Eccentricity, Angle float64
	Sample                       func(float64) color.RGBA
}

// profileGradient 保存独立色标和只读配置，延伸及重复由几何采样器处理
type profileGradient struct {
	positions []float64
	colors    []MeshVertex
}

// colorProfileKey 按颜色模型与包内路径标识ICC解析缓存
type colorProfileKey struct {
	kind string
	name string
}

// colorProfile 保存包内配置的不可变解析结果，不跨阅读器或文档共享
type colorProfile struct {
	space *pdfgo.ColorSpace
	conv  pdfgo.ColorConverter
	ready bool
	err   error
}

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

// parseColorComponent 解析颜色分量
// 入参: s 颜色分量
// 返回: int 颜色分量值, error 错误信息
func parseColorComponent(s string) (int, error) {
	if strings.HasPrefix(s, "#") {
		v, err := strconv.ParseInt(s[1:], 16, 0)
		return int(v), err
	}
	return strconv.Atoi(s)
}

// clampColor 限制颜色分量范围
// 入参: v 颜色分量
// 返回: int 颜色分量
func clampColor(v int) int {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return v
}

// clampUnitByte 将[0,1]浮点值夹紧量化为0-255整数通道值
// 入参: v 浮点值
// 返回: int 整数通道值
func clampUnitByte(v float64) int {
	if math.IsNaN(v) || v <= 0 {
		return 0
	}
	if v >= 1 {
		return 255
	}
	return int(math.Round(v * 255))
}

// mergeAlpha 合并透明度
// 入参: colorAlpha 颜色透明度, objectAlpha 对象透明度
// 返回: *int 合并后的透明度
func mergeAlpha(colorAlpha, objectAlpha *int) *int {
	if colorAlpha == nil && objectAlpha == nil {
		return nil
	}
	for _, value := range []*int{colorAlpha, objectAlpha} {
		if value != nil && (*value < 0 || *value > 255) {
			alpha := *value
			return &alpha
		}
	}
	alpha := 255
	if colorAlpha != nil {
		alpha = *colorAlpha
	}
	if objectAlpha != nil {
		alpha = alpha * *objectAlpha / 255
	}
	return &alpha
}

// withFillAlpha 合并填充色透明度
// 入参: fillColor 填充颜色节点, alpha 对象透明度
// 返回: *FillColor 合并后的填充颜色节点
func withFillAlpha(fillColor *FillColor, alpha *int) *FillColor {
	if fillColor == nil || alpha == nil {
		return fillColor
	}
	merged := *fillColor
	merged.Alpha = mergeAlpha(fillColor.Alpha, alpha)
	return &merged
}

// parsePatternPaint 解析底纹画刷
// 入参: fill 填充颜色节点
// 返回: *PatternPaint 底纹画刷
func parsePatternPaint(fill *FillColor) *PatternPaint {
	if fill.Pattern == nil {
		return nil
	}
	return &PatternPaint{Pattern: fill.Pattern, Color: FillColor{Value: fill.Value, Index: fill.Index, ColorSpace: fill.ColorSpace}, Alpha: fill.Alpha}
}

// cmykGradientStops 按印刷颜色非线性误差自适应细分色标，保持矢量渐变平滑过渡
// 入参: left 左端分量, right 右端分量, start 左端色标, end 右端色标
// 返回: []ColorStop 不含端点的显示色标
func cmykGradientStops(left, right [4]float64, start, end ColorStop) []ColorStop {
	a0, a1 := float64(start.Color.A)/255, float64(end.Color.A)/255
	var result []ColorStop
	var subdivide func(t0, t1 float64, c0, c1 color.RGBA, depth int)
	subdivide = func(t0, t1 float64, c0, c1 color.RGBA, depth int) {
		if depth >= 4 {
			return
		}
		tm := (t0 + t1) / 2
		var values [4]float64
		for i := range values {
			values[i] = left[i]*(1-tm) + right[i]*tm
		}
		r, g, b := meshRGB("CMYK", values)
		actual := profileColor([3]float64{r, g, b}, a0*(1-tm)+a1*tm)
		expected := color.RGBA{
			R: uint8((uint16(c0.R) + uint16(c1.R) + 1) / 2),
			G: uint8((uint16(c0.G) + uint16(c1.G) + 1) / 2),
			B: uint8((uint16(c0.B) + uint16(c1.B) + 1) / 2),
			A: uint8((uint16(c0.A) + uint16(c1.A) + 1) / 2),
		}
		if colorChannelDiff(actual, expected) <= 1 {
			return
		}
		subdivide(t0, tm, c0, actual, depth+1)
		result = append(result, ColorStop{Offset: start.Offset*(1-tm) + end.Offset*tm, Color: actual})
		subdivide(tm, t1, actual, c1, depth+1)
	}
	subdivide(0, 1, start.Color, end.Color, 0)
	return result
}

// colorChannelDiff 返回两预乘颜色各通道最大绝对差值
// 入参: a 第一颜色, b 第二颜色
// 返回: int 最大通道差值
func colorChannelDiff(a, b color.RGBA) int {
	diff := func(x, y uint8) int {
		if x > y {
			return int(x - y)
		}
		return int(y - x)
	}
	return max(diff(a.R, b.R), diff(a.G, b.G), diff(a.B, b.B), diff(a.A, b.A))
}

// gradientPositions 按显式锚点补全渐变分段位置，保留原顺序
// 入参: segments 渐变分段
// 返回: []float64 分段位置
func gradientPositions(segments []ShdSegment) []float64 {
	positions := make([]float64, len(segments))
	position, step := 0.0, 0.0
	for i, segment := range segments {
		if !segment.positionMissing {
			position = segment.Position
		} else if i == len(segments)-1 {
			position = 1
		}
		if i == 0 || !segment.positionMissing {
			next := i + 1
			for next < len(segments)-1 && segments[next].positionMissing {
				next++
			}
			end := 1.0
			if next < len(segments) && !segments[next].positionMissing {
				end = segments[next].Position
			}
			step = (end - position) / float64(next-i)
		}
		positions[i] = position
		position += step
	}
	return positions
}

// colorToRGBA 转换颜色对象
// 入参: c 颜色对象
// 返回: color.RGBA RGBA颜色
func colorToRGBA(c color.Color) color.RGBA {
	if rgba, ok := c.(color.RGBA); ok {
		return rgba
	}
	r, g, b, a := c.RGBA()
	return color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: uint8(a >> 8)}
}

// splitColorFields 零分配扫描最多4个空白分隔色值分量，语义与strings.Fields完全等价
// 入参: s 色值文本
// 返回: [4]string 分量切片数组, int 有效分量数, bool 是否超出4个分量
func splitColorFields(s string) ([4]string, int, bool) {
	var fields [4]string
	count := 0
	n := len(s)
	i := 0
	for i < n {
		for i < n {
			b := s[i]
			if b < utf8.RuneSelf {
				if b == ' ' || b == '\t' || b == '\n' || b == '\v' || b == '\f' || b == '\r' {
					i++
					continue
				}
				break
			}
			ch, sz := utf8.DecodeRuneInString(s[i:])
			if unicode.IsSpace(ch) {
				i += sz
				continue
			}
			break
		}
		if i >= n {
			break
		}
		start := i
		for i < n {
			b := s[i]
			if b < utf8.RuneSelf {
				if b == ' ' || b == '\t' || b == '\n' || b == '\v' || b == '\f' || b == '\r' {
					break
				}
				i++
				continue
			}
			ch, sz := utf8.DecodeRuneInString(s[i:])
			if unicode.IsSpace(ch) {
				break
			}
			i += sz
		}
		if count >= 4 {
			return fields, count, true
		}
		fields[count] = s[start:i]
		count++
	}
	return fields, count, false
}

// parseColorProfile 验证OFD模型与ICC源模型一致，不以设备色替代声明的配置
// 入参: kind OFD颜色模型, data ICC文件
// 返回: *colorProfile 解析结果, error 模型或配置错误
func parseColorProfile(kind string, data []byte) (*colorProfile, error) {
	model := map[string]string{"GRAY": "GRAY", "RGB": "RGB ", "CMYK": "CMYK"}[strings.ToUpper(kind)]
	if len(data) < 132 || model == "" || string(data[16:20]) != model {
		return nil, fmt.Errorf("ICC source model does not match OFD color space %q", kind)
	}
	space, err := baseimage.CachedICCColorSpace(data)
	if err != nil {
		return nil, err
	}
	prof := &colorProfile{space: space}
	if conv, convErr := ofdDeviceRGBSpace.PrepareConversion(space, space.DefaultIntent(), pdfgo.ColorConversion{}); convErr == nil {
		prof.conv = conv
		prof.ready = true
	}
	return prof, nil
}

// displayColor 按源模型及配置转换显示颜色，保持源分量精度
// 入参: kind 源模型, values 归一化分量, profile 可选ICC配置
// 返回: [3]float64 sRGB分量, error 模型或转换错误
func displayColor(kind string, values [4]float64, profile *colorProfile) ([3]float64, error) {
	if profile != nil {
		return profile.srgb(values)
	}
	switch kind {
	case "GRAY":
		return [3]float64{values[0], values[0], values[0]}, nil
	case "RGB":
		return [3]float64{values[0], values[1], values[2]}, nil
	case "CMYK":
		return pdfgo.DeviceCMYKToSRGB(values[0], values[1], values[2], values[3]), nil
	default:
		return [3]float64{}, fmt.Errorf("unsupported color space %q", kind)
	}
}

// profileColor 将显示分量一次量化并按透明度预乘
// 入参: rgb sRGB分量, alpha 非预乘透明度
// 返回: color.RGBA 预乘颜色
func profileColor(rgb [3]float64, alpha float64) color.RGBA {
	alpha = math.Max(0, math.Min(1, alpha))
	return color.RGBA{meshByte(rgb[0] * alpha), meshByte(rgb[1] * alpha), meshByte(rgb[2] * alpha), meshByte(alpha)}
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

// ResolveColor 按文档颜色空间和调色板解析颜色，返回预乘透明度的RGBA
// 入参: value 颜色分量, index 调色板索引, space 颜色空间标识, alpha 透明度
// 返回: color.RGBA 标准颜色, error 颜色定义或配置错误
func (r *Renderer) ResolveColor(value string, index *int, space string, alpha *int) (color.RGBA, error) {
	cs := r.colorDefinition(space)
	kind, values, err := r.colorComponentsWithSpace(value, index, space, cs)
	if err != nil {
		return color.RGBA{}, err
	}
	if alpha != nil && (*alpha < 0 || *alpha > 255) {
		return color.RGBA{}, fmt.Errorf("color alpha must be between 0 and 255")
	}
	profile, err := r.reader.colorProfile(cs)
	if err != nil {
		return color.RGBA{}, err
	}
	rgb, err := displayColor(kind, values, profile)
	if err != nil {
		return color.RGBA{}, err
	}
	a := 1.0
	if alpha != nil {
		a = float64(*alpha) / 255
	}
	return profileColor(rgb, a), nil
}

// GradientStops 解析OFD渐变分段的位置与透明度，返回独立数据并保留原分段顺序
// 入参: segments 渐变分段, alpha 透明度
// 返回: []ColorStop 后端无关的渐变色标, error 颜色定义或配置错误
func (r *Renderer) GradientStops(segments []ShdSegment, alpha *int) ([]ColorStop, error) {
	var gradient []ColorStop
	positions := gradientPositions(segments)
	for i, segment := range segments {
		segmentAlpha := mergeAlpha(segment.Color.Alpha, alpha)
		value, err := r.ResolveColor(segment.Color.Value, segment.Color.Index, segment.Color.ColorSpace, segmentAlpha)
		if err != nil {
			return nil, err
		}
		gradient = append(gradient, ColorStop{Offset: positions[i], Color: value})
	}
	return gradient, nil
}

// ResolvePaint 解析颜色、透明度、渐变分段和图案，不依赖绘图库
// 入参: fill 填充或转换后的描边节点
// 返回: Paint 只读画刷, error 无效渐变
func (r *Renderer) ResolvePaint(fill *FillColor) (Paint, error) {
	previous := r.renderError
	r.renderError = nil
	defer func() { r.renderError = previous }()
	if fill == nil {
		return Paint{}, nil
	}
	if fill.Pattern != nil {
		return Paint{Kind: PaintPattern, Pattern: parsePatternPaint(fill)}, nil
	}
	if fill.GouraudShd != nil || fill.LaGouraudShd != nil {
		mesh, err := r.resolveMesh(fill)
		if err != nil {
			return Paint{}, err
		}
		if r.renderError != nil {
			return Paint{}, r.renderError
		}
		return Paint{Kind: PaintMesh, Mesh: mesh}, nil
	}
	base, ok := r.parseFillColorRGBA(fill)
	if r.renderError != nil {
		return Paint{}, r.renderError
	}
	if !ok {
		return Paint{}, nil
	}
	paint := Paint{Kind: PaintSolid, Color: base}
	if node := fill.AxialShd; node != nil {
		start, end := parseFloats(node.StartPoint), parseFloats(node.EndPoint)
		stops := r.renderGradientStops(node.Segment, fill.Alpha)
		if r.renderError != nil {
			return Paint{}, r.renderError
		}
		sample, err := r.profileGradient(node.Segment, fill.Alpha)
		if err != nil {
			return Paint{}, err
		}
		if len(start) >= 2 && len(end) >= 2 && len(stops) != 0 && (!geometryEqual(start[0], end[0]) || !geometryEqual(start[1], end[1])) {
			paint.Kind = PaintLinear
			paint.Gradient = &Shading{Start: Point{X: start[0], Y: start[1]}, End: Point{X: end[0], Y: end[1]}, Stops: stops, Extend: node.Extend, MapType: node.MapType, MapUnit: node.MapUnit}
			paint.Gradient.Sample = sample
			return paint, nil
		}
	}
	if node := fill.RadialShd; node != nil && node.StartRadius >= 0 && node.EndRadius >= 0 && (node.StartRadius > 0 || node.EndRadius > 0) {
		start, end := parseFloats(node.StartPoint), parseFloats(node.EndPoint)
		stops := r.renderGradientStops(node.Segment, fill.Alpha)
		if r.renderError != nil {
			return Paint{}, r.renderError
		}
		sample, err := r.profileGradient(node.Segment, fill.Alpha)
		if err != nil {
			return Paint{}, err
		}
		if len(start) >= 2 && len(end) >= 2 && len(stops) != 0 {
			paint.Kind = PaintRadial
			paint.Gradient = &Shading{Start: Point{X: start[0], Y: start[1]}, End: Point{X: end[0], Y: end[1]}, StartRadius: node.StartRadius, EndRadius: node.EndRadius, Stops: stops, Extend: node.Extend, MapType: node.MapType, MapUnit: node.MapUnit, Eccentricity: node.Eccentricity, Angle: node.Angle}
			paint.Gradient.Sample = sample
		}
	}
	return paint, nil
}

// At 在相同源空间内插值，不同空间先转换为sRGB，保留重复位置的右侧色标
// 入参: t 单位区间位置
// 返回: color.RGBA 预乘采样颜色
func (g *profileGradient) At(t float64) color.RGBA {
	if len(g.colors) == 0 || math.IsNaN(t) {
		return color.RGBA{}
	}
	first := g.colors[0]
	if t < g.positions[0] {
		r, green, b := first.rgb(first.Values)
		return profileColor([3]float64{r, green, b}, first.Alpha)
	}
	for i := 1; i < len(g.colors); i++ {
		if t < g.positions[i] {
			before, after := g.colors[i-1], g.colors[i]
			x := (t - g.positions[i-1]) / (g.positions[i] - g.positions[i-1])
			if before.sameSpace(after) {
				var values [4]float64
				for j := range values {
					values[j] = before.Values[j]*(1-x) + after.Values[j]*x
				}
				r, green, b := before.rgb(values)
				return profileColor([3]float64{r, green, b}, before.Alpha*(1-x)+after.Alpha*x)
			}
			r0, g0, b0 := before.rgb(before.Values)
			r1, g1, b1 := after.rgb(after.Values)
			return color.RGBA{meshByte(r0*before.Alpha*(1-x) + r1*after.Alpha*x), meshByte(g0*before.Alpha*(1-x) + g1*after.Alpha*x), meshByte(b0*before.Alpha*(1-x) + b1*after.Alpha*x), meshByte(before.Alpha*(1-x) + after.Alpha*x)}
		}
	}
	last := g.colors[len(g.colors)-1]
	r, green, b := last.rgb(last.Values)
	return profileColor([3]float64{r, green, b}, last.Alpha)
}

// parseColorWithAlpha 解析带透明度的颜色，直接返回值类型消除color.Color接口装箱
// 入参: value 色值, index 调色板索引, space 颜色空间标识, alpha 透明度
// 返回: color.RGBA 预乘颜色值, bool 是否有效
func (r *Renderer) parseColorWithAlpha(value string, index *int, space string, alpha *int) (color.RGBA, bool) {
	result, err := r.ResolveColor(value, index, space, alpha)
	if err != nil {
		r.renderError = err
	}
	return result, true
}

// colorComponents 读取颜色空间及归一化分量，保留源位深供渐变插值
// 入参: value 色值, index 调色板索引, space 颜色空间标识
// 返回: string 颜色模型, [4]float64 单位分量, error 颜色定义错误
func (r *Renderer) colorComponents(value string, index *int, space string) (string, [4]float64, error) {
	return r.colorComponentsWithSpace(value, index, space, r.colorDefinition(space))
}

// colorComponentsWithSpace 复用已查得的颜色空间定义并零分配解析归一化色值分量
// 入参: value 色值, index 调色板索引, space 颜色空间标识, cs 已查得的颜色空间指针
// 返回: string 颜色模型, [4]float64 单位分量, error 颜色定义错误
func (r *Renderer) colorComponentsWithSpace(value string, index *int, space string, cs *ColorSpace) (string, [4]float64, error) {
	fields, fieldCount, overflow := splitColorFields(value)
	defaultSpace := r.reader != nil && r.reader.doc != nil && r.reader.doc.CommonData.DefaultCS != 0
	if cs == nil && (defaultSpace || space != "" && (index != nil || overflow || fieldCount != 3)) {
		if space == "" {
			space = formatUnitID(r.reader.doc.CommonData.DefaultCS)
		}
		return "", [4]float64{}, fmt.Errorf("color space %q not found", space)
	}
	kind, bits, count := "RGB", 8, 3
	if cs != nil {
		kind = strings.ToUpper(cs.Type)
		switch {
		case cs.BitsPerComponent == 0 && !cs.bitsSet:
		case cs.BitsPerComponent == 1, cs.BitsPerComponent == 2, cs.BitsPerComponent == 4, cs.BitsPerComponent == 8, cs.BitsPerComponent == 16:
			bits = cs.BitsPerComponent
		default:
			return "", [4]float64{}, fmt.Errorf("unsupported color depth %d", cs.BitsPerComponent)
		}
	}
	if fieldCount == 0 && !overflow && index != nil {
		if cs == nil || *index < 0 || *index >= len(cs.Palette) {
			return "", [4]float64{}, fmt.Errorf("color palette index out of range")
		}
		value = cs.Palette[*index]
		fields, fieldCount, overflow = splitColorFields(value)
	}
	switch kind {
	case "RGB":
	case "GRAY":
		count = 1
	case "CMYK":
		count = 4
	default:
		return "", [4]float64{}, fmt.Errorf("unsupported color space %q", kind)
	}
	var components [4]float64
	limit := 1<<bits - 1
	if overflow || (fieldCount != 0 && fieldCount != count) {
		return "", components, fmt.Errorf("expected %d color components", count)
	}
	invLimit := 1.0 / float64(limit)
	for i := range fieldCount {
		part := fields[i]
		v, err := parseColorComponent(part)
		if err != nil || v < 0 || limit < v {
			return "", [4]float64{}, fmt.Errorf("invalid color component %q", part)
		}
		components[i] = float64(v) * invLimit
	}
	return kind, components, nil
}

// parseFillColorRGBA 零装箱解析填充颜色为预乘RGBA值
// 入参: fillColor 填充颜色节点
// 返回: color.RGBA 颜色值, bool 是否存在基础纯色
func (r *Renderer) parseFillColorRGBA(fillColor *FillColor) (color.RGBA, bool) {
	if fillColor == nil {
		return color.RGBA{}, false
	}
	if fillColor.Pattern != nil || fillColor.GouraudShd != nil || fillColor.LaGouraudShd != nil {
		return color.RGBA{}, false
	}
	if fillColor.AxialShd != nil {
		return r.parseShdColorRGBA(fillColor.AxialShd.Segment, fillColor.Alpha)
	}
	if fillColor.RadialShd != nil {
		return r.parseShdColorRGBA(fillColor.RadialShd.Segment, fillColor.Alpha)
	}
	if fillColor.unsupported && strings.TrimSpace(fillColor.Value) == "" && fillColor.Index == nil {
		return color.RGBA{}, false
	}
	return r.parseColorWithAlpha(fillColor.Value, fillColor.Index, fillColor.ColorSpace, fillColor.Alpha)
}

// parseShdColorRGBA 零装箱解析渐变首段基础颜色
// 入参: segments 渐变分段, alpha 透明度
// 返回: color.RGBA 颜色值, bool 是否有效
func (r *Renderer) parseShdColorRGBA(segments []ShdSegment, alpha *int) (color.RGBA, bool) {
	if len(segments) == 0 {
		return color.RGBA{A: 255}, true
	}
	c := segments[0].Color
	return r.parseColorWithAlpha(c.Value, c.Index, c.ColorSpace, mergeAlpha(c.Alpha, alpha))
}

// parseFillColor 解析填充颜色
// 入参: fillColor 填充颜色节点
// 返回: color.Color 颜色对象
func (r *Renderer) parseFillColor(fillColor *FillColor) color.Color {
	c, ok := r.parseFillColorRGBA(fillColor)
	if !ok {
		return nil
	}
	return c
}

// renderGradientStops 在源CMYK空间插值，保留截断边界及透明度变化
// 入参: segments 原始颜色分段, alpha 对象透明度
// 返回: []ColorStop 仅供绘制的颜色节点，不改变原始分段
func (r *Renderer) renderGradientStops(segments []ShdSegment, alpha *int) []ColorStop {
	stops, err := r.GradientStops(segments, alpha)
	if err != nil {
		r.renderError = err
		return nil
	}
	if len(stops) < 2 {
		return stops
	}
	var result []ColorStop
	for i, stop := range stops {
		if i > 0 && stops[i-1].Offset < stop.Offset {
			a, b := segments[i-1].Color, segments[i].Color
			leftKind, left, _ := r.colorComponents(a.Value, a.Index, a.ColorSpace)
			rightKind, right, _ := r.colorComponents(b.Value, b.Index, b.ColorSpace)
			leftSpace, rightSpace := r.colorDefinition(a.ColorSpace), r.colorDefinition(b.ColorSpace)
			if leftKind == "CMYK" && rightKind == "CMYK" && (leftSpace == nil || leftSpace.Profile == "") && (rightSpace == nil || rightSpace.Profile == "") {
				if result == nil {
					result = append([]ColorStop(nil), stops[:i]...)
				}
				result = append(result, cmykGradientStops(left, right, stops[i-1], stop)...)
			}
		}
		if result != nil {
			result = append(result, stop)
		}
	}
	if result == nil {
		return stops
	}
	return result
}

// profileGradient 准备ICC渐变的源分量采样，不用转换后的端点近似非线性色彩变换
// 入参: segments 原色标, alpha 外层透明度
// 返回: func(float64) color.RGBA 单位区间采样器，无ICC时为nil, error 配置错误
func (r *Renderer) profileGradient(segments []ShdSegment, alpha *int) (func(float64) color.RGBA, error) {
	profiled := false
	for _, segment := range segments {
		if space := r.colorDefinition(segment.Color.ColorSpace); space != nil && space.Profile != "" {
			profiled = true
			break
		}
	}
	if !profiled {
		return nil, nil
	}
	gradient := &profileGradient{positions: gradientPositions(segments), colors: make([]MeshVertex, len(segments))}
	for i, segment := range segments {
		cs := r.colorDefinition(segment.Color.ColorSpace)
		kind, values, err := r.colorComponentsWithSpace(segment.Color.Value, segment.Color.Index, segment.Color.ColorSpace, cs)
		if err != nil {
			return nil, err
		}
		profile, err := r.reader.colorProfile(cs)
		if err != nil {
			return nil, err
		}
		opacity := 1.0
		if value := mergeAlpha(segment.Color.Alpha, alpha); value != nil {
			opacity = float64(clampColor(*value)) / 255
		}
		gradient.colors[i] = MeshVertex{Space: kind, Values: values, Alpha: opacity, profile: profile}
	}
	return gradient.At, nil
}

// srgb 转换归一化源分量，不在ICC变换前量化为8位
// 入参: values 源分量
// 返回: [3]float64 sRGB分量, error 变换错误
func (p *colorProfile) srgb(values [4]float64) ([3]float64, error) {
	if p.ready {
		out, err := p.conv.Convert(values[:p.space.Components()])
		return [3]float64{out[0], out[1], out[2]}, err
	}
	return p.space.SRGB(values[:p.space.Components()], p.space.DefaultIntent())
}

// colorProfileUsed 判断新增ICC文件是否被颜色空间引用，不作为资源XML登记
// 入参: spaces 当前使用的新增颜色空间
// 返回: bool 是否保留文件
func (r editorResource) colorProfileUsed(spaces []ColorSpace) bool {
	return r.space != nil && r.name != "" && r.space.Profile != "" && slices.ContainsFunc(spaces, func(space ColorSpace) bool { return space.Profile == r.space.Profile })
}

// colorProfile 按文件及模型在阅读器内复用只读配置，不修改共享的颜色空间定义
// 入参: space 颜色空间
// 返回: *colorProfile 配置，未声明时为nil, error 读取或配置错误
func (r *Reader) colorProfile(space *ColorSpace) (*colorProfile, error) {
	if space == nil {
		return nil, nil
	}
	if space.profile != nil {
		return space.profile, space.profile.err
	}
	if space.Profile == "" {
		return nil, nil
	}
	if r == nil {
		return nil, fmt.Errorf("color profile %q is unavailable", space.Profile)
	}
	key := colorProfileKey{kind: strings.ToUpper(space.Type), name: r.ResPath(space.Profile)}
	if cached := r.colorProfiles[key]; cached != nil {
		return cached, cached.err
	}
	for _, other := range r.colorSpaceCache {
		if other != nil && other.profile != nil && strings.EqualFold(other.Type, space.Type) && r.ResPath(other.Profile) == key.name {
			if r.colorProfiles == nil {
				r.colorProfiles = make(map[colorProfileKey]*colorProfile)
			}
			r.colorProfiles[key] = other.profile
			return other.profile, other.profile.err
		}
	}
	var parsed *colorProfile
	data, err := r.readFile(key.name)
	if err == nil {
		parsed, err = parseColorProfile(space.Type, data)
	}
	if err != nil {
		parsed = &colorProfile{err: fmt.Errorf("color profile %q: %w", space.Profile, err)}
	}
	if r.colorProfiles == nil {
		r.colorProfiles = make(map[colorProfileKey]*colorProfile)
	}
	r.colorProfiles[key] = parsed
	return parsed, parsed.err
}

// colorDefinition 获取页面局部优先或文档默认颜色空间，统一资源标识别名
// 入参: id 颜色空间标识
// 返回: *ColorSpace 已加载定义，未声明时为nil
func (r *Renderer) colorDefinition(id string) *ColorSpace {
	if r == nil || r.reader == nil {
		return nil
	}
	if id == "" && r.reader.doc != nil {
		id = formatUnitID(r.reader.doc.CommonData.DefaultCS)
	}
	space, _ := r.reader.resolveColorSpaceScoped(r.pageResources, id)
	return space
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
			if number, ok := parseOFDFastFloat(value); ok {
				*field.target = number
			} else {
				number, err := strconv.ParseFloat(value, 64)
				if err != nil {
					return err
				}
				*field.target = number
			}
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
