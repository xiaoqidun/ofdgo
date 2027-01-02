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
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/xiaoqidun/gfxgo"
)

// 几何路径指令，包括直线、曲线、椭圆弧和闭合
const (
	GeometryMove GeometryVerb = iota
	GeometryLine
	GeometryQuad
	GeometryCubic
	GeometryArc
	GeometryClose
)

// Box 矩形区域
type Box struct {
	X, Y, W, H float64
}

// Point 平面坐标点
type Point struct {
	X, Y float64
}

// Matrix 2D仿射变换矩阵
type Matrix struct {
	a, b, c, d, e, f float64
}

// GeometryVerb 表示几何路径指令
type GeometryVerb uint8

// GeometryPath 保存独立于绘图库的几何路径，不扁平化曲线或舍入坐标
// 坐标以左上角为原点，单位为毫米，子路径从Move开始，Close回到当前子路径起点
type GeometryPath []GeometrySegment

// GeometrySegment 保存路径端点、贝塞尔控制点或端点式椭圆弧参数
// 弧线Rotation单位为度，Sweep为true表示顺时针，Large表示大弧
type GeometrySegment struct {
	Verb               GeometryVerb
	End                Point
	Control1, Control2 Point
	RadiusX, RadiusY   float64
	Rotation           float64
	Large, Sweep       bool
}

// geometryArc 保存中心式椭圆及有向参数区间
type geometryArc struct {
	center, u, v Point
	theta, delta float64
}

// directStrokeBoundsTracker 单遍路径遍历中零分配追踪描边精确保守外接矩形，语义等价于strokePathConservativeBounds
type directStrokeBoundsTracker struct {
	opts       StrokeOptions
	half       float64
	endPad     float64
	active     bool
	segOnly    bool
	expectLine bool
	segInvalid bool
	segCount   int
	m0x, m0y   float64
	sMinX      float64
	sMinY      float64
	sMaxX      float64
	sMaxY      float64
	rectOK     bool
	rectClosed bool
	rectN      int
	rectPts    [5]Point
}

// IdentityMatrix 返回2D单位仿射变换矩阵
// 返回: Matrix 单位矩阵
func IdentityMatrix() Matrix {
	return Matrix{1, 0, 0, 1, 0, 0}
}

// ParseBox 解析Box字符串
// 入参: s 字符串
// 返回: Box 矩形对象, error 错误信息
func ParseBox(s string) (Box, error) {
	var values [4]float64
	i, pos := 0, 0
	for {
		part, next := nextField(s, pos, false)
		if part == "" {
			break
		}
		pos = next
		if i == len(values) {
			return Box{}, fmt.Errorf("invalid box: %s", s)
		}
		value, ok := parseOFDFloat(part)
		if !ok {
			return Box{}, fmt.Errorf("invalid box: %s", s)
		}
		values[i] = value
		i++
	}
	if i != len(values) {
		return Box{}, fmt.Errorf("invalid box: %s", s)
	}
	return Box{X: values[0], Y: values[1], W: values[2], H: values[3]}, nil
}

// MatrixFromValues 从a、b、c、d、e、f构造矩阵，不经过文本格式化
// 入参: values 矩阵分量
// 返回: Matrix 变换矩阵
func MatrixFromValues(values [6]float64) Matrix {
	return Matrix{a: values[0], b: values[1], c: values[2], d: values[3], e: values[4], f: values[5]}
}

// NewMatrix 解析CTM字符串
// 入参: s 字符串
// 返回: Matrix 矩阵对象
func NewMatrix(s string) Matrix {
	if s == "" {
		return IdentityMatrix()
	}
	if strings.Contains(s, "g") {
		floats := parseFloatsWithG(s)
		if len(floats) != 6 {
			return IdentityMatrix()
		}
		return Matrix{a: floats[0], b: floats[1], c: floats[2], d: floats[3], e: floats[4], f: floats[5]}
	}
	var values [6]float64
	count, pos := 0, 0
	for {
		part, next := nextField(s, pos, true)
		if part == "" {
			break
		}
		pos = next
		if v, ok := parseOFDFloat(part); ok {
			if count == len(values) {
				return IdentityMatrix()
			}
			values[count] = v
			count++
		}
	}
	if count != len(values) {
		return IdentityMatrix()
	}
	return Matrix{a: values[0], b: values[1], c: values[2], d: values[3], e: values[4], f: values[5]}
}

// TranslationMatrix 构造平移矩阵
// 入参: x X轴偏移, y Y轴偏移
// 返回: Matrix 平移矩阵
func TranslationMatrix(x, y float64) Matrix {
	return Matrix{a: 1, d: 1, e: x, f: y}
}

// appendOFDNumber 将有限浮点数零分配追加到字节切片，与ofdNumber格式完全一致
// 入参: buf 目标切片, value 数值
// 返回: []byte 追加后的字节切片
func appendOFDNumber(buf []byte, value float64) []byte {
	return strconv.AppendFloat(buf, value, 'f', -1, 64)
}

// appendMatrix 将六个仿射矩阵分量以空格分隔零分配追加到字节切片
// 入参: buf 目标切片, m 仿射变换矩阵
// 返回: []byte 追加后的字节切片
func appendMatrix(buf []byte, m Matrix) []byte {
	buf = appendOFDNumber(buf, m.a)
	buf = append(buf, ' ')
	buf = appendOFDNumber(buf, m.b)
	buf = append(buf, ' ')
	buf = appendOFDNumber(buf, m.c)
	buf = append(buf, ' ')
	buf = appendOFDNumber(buf, m.d)
	buf = append(buf, ' ')
	buf = appendOFDNumber(buf, m.e)
	buf = append(buf, ' ')
	return appendOFDNumber(buf, m.f)
}

// geometryEqual 比较毫米坐标，使用固定绝对误差
// 入参: a 第一个坐标, b 第二个坐标
// 返回: bool 是否在容差内相等
func geometryEqual(a, b float64) bool {
	return math.Abs(a-b) <= 1e-10
}

// matrixAxisAligned 判断变换是否保持坐标轴平行，含直角旋转与镜像
// 入参: m 仿射变换矩阵
// 返回: bool 是否为非退化的轴对齐变换
func matrixAxisAligned(m Matrix) bool {
	return m.b == 0 && m.c == 0 && m.a != 0 && m.d != 0 || m.a == 0 && m.d == 0 && m.b != 0 && m.c != 0
}

// matrixVector 变换位移，不包含平移分量
// 入参: m 仿射变换矩阵, x 原始横向位移, y 原始纵向位移
// 返回: float64 变换后的X位移, float64 变换后的Y位移
func matrixVector(m Matrix, x, y float64) (float64, float64) {
	return m.a*x + m.c*y, m.b*x + m.d*y
}

// matrixProductDifference 补偿乘积相减的舍入残差，检查溢出、下溢及严重相消
// 入参: a 第一个乘数, b 第二个乘数, c 第三个乘数, d 第四个乘数
// 返回: float64 乘积之差, bool 是否可直接用于求逆
func matrixProductDifference(a, b, c, d float64) (float64, bool) {
	x, y := a*b, c*d
	value := x - y
	if !finite(value) || x == 0 && a != 0 && b != 0 || y == 0 && c != 0 && d != 0 {
		return value, false
	}
	if x != 0 && y != 0 {
		value = math.FMA(a, b, -y) + math.FMA(-c, d, y)
	}
	return value, x == 0 && y == 0 || math.Abs(value) >= 0x1p-1022 && math.Abs(value) >= 0x1p-48*math.Max(math.Abs(x), math.Abs(y))
}

// matrixProductSum 以尾数及指数累加两个乘积，保留乘法舍入残差
// 入参: a 第一个乘数, b 第二个乘数, c 第三个乘数, d 第四个乘数
// 返回: float64 结果尾数, int 二进制指数
func matrixProductSum(a, b, c, d float64) (float64, int) {
	a, ae := math.Frexp(a)
	b, be := math.Frexp(b)
	c, ce := math.Frexp(c)
	d, de := math.Frexp(d)
	x, y := a*b, c*d
	xe, ye := ae+be, ce+de
	power := max(xe, ye)
	if x == 0 {
		power = ye
	} else if y == 0 {
		power = xe
	}
	value := math.Ldexp(x, xe-power) + math.Ldexp(y, ye-power)
	value += math.Ldexp(math.FMA(a, b, -x), xe-power) + math.Ldexp(math.FMA(c, d, -y), ye-power)
	value, shift := math.Frexp(value)
	return value, power + shift
}

// nextField 按空白与可选逗号零分配读取下一个词元，ASCII输入走单字节快路径
// 入参: s 源字符串, pos 起始字节偏移, comma 是否将逗号视为分隔符
// 返回: string 词元切片, int 下次起始字节偏移
func nextField(s string, pos int, comma bool) (string, int) {
	n := len(s)
	for pos < n {
		c := s[pos]
		if c < utf8.RuneSelf {
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' || (comma && c == ',') {
				pos++
				continue
			}
			break
		}
		r, sz := utf8.DecodeRuneInString(s[pos:])
		if !unicode.IsSpace(r) {
			break
		}
		pos += sz
	}
	if pos >= n {
		return "", n
	}
	start := pos
	for pos < n {
		c := s[pos]
		if c < utf8.RuneSelf {
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' || (comma && c == ',') {
				break
			}
			pos++
			continue
		}
		r, sz := utf8.DecodeRuneInString(s[pos:])
		if unicode.IsSpace(r) {
			break
		}
		pos += sz
	}
	return s[start:pos], pos
}

// parseFloats 解析浮点数数组，支持空格与逗号分隔并过滤非有限数
// 入参: s 字符串
// 返回: []float64 浮点数数组
func parseFloats(s string) []float64 {
	if s == "" {
		return nil
	}
	if strings.Contains(s, "g") {
		return parseFloatsWithG(s)
	}
	var result []float64
	pos := 0
	for {
		p, next := nextField(s, pos, true)
		if p == "" {
			break
		}
		pos = next
		if v, ok := parseOFDFloat(p); ok {
			if result == nil {
				result = make([]float64, 0, min(max(len(s)/6, 4), 64))
			}
			result = append(result, v)
		}
	}
	return result
}

// parseFloatsWithG 解析带g的压缩浮点数数组，支持空格与逗号分隔并过滤非有限数，不实施人为数量截断
// 入参: s 字符串
// 返回: []float64 浮点数数组
func parseFloatsWithG(s string) []float64 {
	values, err := parseFloatsWithGStrict(s)
	if err != nil {
		return nil
	}
	return values
}

// parseFloatsWithGStrict 严格解析带g的压缩浮点数数组，遇整数计数溢出或非法重复计数时返回错误且不静默截断
// 入参: s 字符串
// 返回: []float64 浮点数数组, error 计数溢出或畸形错误
func parseFloatsWithGStrict(s string) ([]float64, error) {
	var result []float64
	gFlag := false
	gCount := 0
	pos := 0
	for {
		p, next := nextField(s, pos, true)
		if p == "" {
			break
		}
		pos = next
		if p == "g" {
			gFlag = true
			continue
		}
		if gFlag {
			var err error
			gCount, err = strconv.Atoi(p)
			if err != nil || gCount < 0 {
				return nil, fmt.Errorf("invalid compressed float repeat count %q", p)
			}
			gFlag = false
			continue
		}
		if gCount > 0 {
			if v, ok := parseOFDFloat(p); ok {
				maxLen := int(min(uint64(math.MaxInt)/8, uint64(1)<<36))
				if gCount > maxLen-len(result) {
					return nil, fmt.Errorf("compressed float count overflow: %d", gCount)
				}
				result = slices.Grow(result, gCount)
				for j := 0; j < gCount; j++ {
					result = append(result, v)
				}
			}
			gCount = 0
		} else {
			if v, ok := parseOFDFloat(p); ok {
				result = append(result, v)
			}
		}
	}
	return result, nil
}

// parseInts 解析整数数组
// 入参: s 字符串
// 返回: []int 整数数组
func parseInts(s string) []int {
	if s == "" {
		return nil
	}
	var result []int
	pos := 0
	for {
		p, next := nextField(s, pos, true)
		if p == "" {
			break
		}
		pos = next
		if v, err := strconv.Atoi(p); err == nil {
			if result == nil {
				result = make([]int, 0, min(max(len(s)/4, 4), 64))
			}
			result = append(result, v)
		}
	}
	return result
}

// parsePageAreaBox 按OFD页面区域回退规则解析正有限尺寸的页面边界框
// 入参: area 页面区域声明
// 返回: Box 页面边界框, error 解析或尺寸无效错误
func parsePageAreaBox(area PageArea) (Box, error) {
	raw := cmp.Or(strings.TrimSpace(area.PhysicalBox), strings.TrimSpace(area.ApplicationBox), strings.TrimSpace(area.ContentBox), "0 0 210 297")
	box, err := ParseBox(raw)
	if err != nil || box.W <= 0 || box.H <= 0 {
		return Box{}, fmt.Errorf("invalid page box: %s", raw)
	}
	return box, nil
}

// ParseGeometryPath 解析标准OFD紧缩路径，保留弧线和原始数值精度
// 入参: data 紧缩路径
// 返回: GeometryPath 独立路径, error 指令或参数错误
func ParseGeometryPath(data string) (GeometryPath, error) {
	if data == "" {
		return nil, nil
	}
	var result GeometryPath
	count, err := walkGeometryPath(data, func(segment GeometrySegment) {
		if result == nil {
			result = make(GeometryPath, 0, min(max(len(data)/12, 4), 256))
		}
		result = append(result, segment)
	})
	if err != nil || count == 0 {
		return nil, err
	}
	return result, nil
}

// appendGeometryPath 按目标格式零分配追加几何路径到字节切片，不保留尾随空格
// 入参: buf 目标切片, p 几何路径, svg 是否使用SVG指令
// 返回: []byte 追加后的字节切片, error 非有限坐标或不支持指令错误
func appendGeometryPath(buf []byte, p GeometryPath, svg bool) ([]byte, error) {
	first := true
	for _, segment := range p {
		switch segment.Verb {
		case GeometryMove, GeometryLine:
			if !finite(segment.End.X) || !finite(segment.End.Y) {
				return buf, fmt.Errorf("invalid non-finite geometry coordinate")
			}
		case GeometryQuad:
			if !finite(segment.Control1.X) || !finite(segment.Control1.Y) || !finite(segment.End.X) || !finite(segment.End.Y) {
				return buf, fmt.Errorf("invalid non-finite geometry coordinate")
			}
		case GeometryCubic:
			if !finite(segment.Control1.X) || !finite(segment.Control1.Y) || !finite(segment.Control2.X) || !finite(segment.Control2.Y) || !finite(segment.End.X) || !finite(segment.End.Y) {
				return buf, fmt.Errorf("invalid non-finite geometry coordinate")
			}
		case GeometryArc:
			if !finite(segment.RadiusX) || !finite(segment.RadiusY) || !finite(segment.Rotation) || !finite(segment.End.X) || !finite(segment.End.Y) {
				return buf, fmt.Errorf("invalid non-finite geometry coordinate")
			}
		}
		if !first {
			buf = append(buf, ' ')
		}
		first = false
		switch segment.Verb {
		case GeometryMove:
			buf = append(buf, 'M', ' ')
			buf = appendOFDNumber(buf, segment.End.X)
			buf = append(buf, ' ')
			buf = appendOFDNumber(buf, segment.End.Y)
		case GeometryLine:
			buf = append(buf, 'L', ' ')
			buf = appendOFDNumber(buf, segment.End.X)
			buf = append(buf, ' ')
			buf = appendOFDNumber(buf, segment.End.Y)
		case GeometryQuad:
			buf = append(buf, 'Q', ' ')
			buf = appendOFDNumber(buf, segment.Control1.X)
			buf = append(buf, ' ')
			buf = appendOFDNumber(buf, segment.Control1.Y)
			buf = append(buf, ' ')
			buf = appendOFDNumber(buf, segment.End.X)
			buf = append(buf, ' ')
			buf = appendOFDNumber(buf, segment.End.Y)
		case GeometryCubic:
			if svg {
				buf = append(buf, 'C', ' ')
			} else {
				buf = append(buf, 'B', ' ')
			}
			buf = appendOFDNumber(buf, segment.Control1.X)
			buf = append(buf, ' ')
			buf = appendOFDNumber(buf, segment.Control1.Y)
			buf = append(buf, ' ')
			buf = appendOFDNumber(buf, segment.Control2.X)
			buf = append(buf, ' ')
			buf = appendOFDNumber(buf, segment.Control2.Y)
			buf = append(buf, ' ')
			buf = appendOFDNumber(buf, segment.End.X)
			buf = append(buf, ' ')
			buf = appendOFDNumber(buf, segment.End.Y)
		case GeometryArc:
			buf = append(buf, 'A', ' ')
			buf = appendOFDNumber(buf, segment.RadiusX)
			buf = append(buf, ' ')
			buf = appendOFDNumber(buf, segment.RadiusY)
			buf = append(buf, ' ')
			buf = appendOFDNumber(buf, segment.Rotation)
			buf = append(buf, ' ')
			if segment.Large {
				buf = append(buf, '1')
			} else {
				buf = append(buf, '0')
			}
			buf = append(buf, ' ')
			if segment.Sweep {
				buf = append(buf, '1')
			} else {
				buf = append(buf, '0')
			}
			buf = append(buf, ' ')
			buf = appendOFDNumber(buf, segment.End.X)
			buf = append(buf, ' ')
			buf = appendOFDNumber(buf, segment.End.Y)
		case GeometryClose:
			if svg {
				buf = append(buf, 'Z')
			} else {
				buf = append(buf, 'C')
			}
		default:
			return buf, fmt.Errorf("unsupported geometry command %d", segment.Verb)
		}
	}
	return buf, nil
}

// appendGeometryPathSVG 将几何路径按SVG路径语法零分配追加到字节切片
// 入参: buf 目标切片, p 几何路径
// 返回: []byte 追加后的字节切片, error 非有限坐标或不支持指令错误
func appendGeometryPathSVG(buf []byte, p GeometryPath) ([]byte, error) {
	return appendGeometryPath(buf, p, true)
}

// walkGeometryPath 逐指令解析紧缩路径，纯校验时不分配路径或词元列表
// 入参: data 紧缩路径, visit 指令访问器，nil仅校验
// 返回: int 指令数量, error 指令或参数错误
func walkGeometryPath(data string, visit func(GeometrySegment)) (int, error) {
	var args [7]string
	command := ""
	count, read, segments, pos := 0, 0, 0, 0
	for {
		token, next := nextField(data, pos, false)
		if token == "" {
			break
		}
		pos = next
		if command == "" {
			if segments == 0 && token != "M" && token != "S" {
				return 0, fmt.Errorf("path must start with M or S")
			}
			command, read = token, 0
			switch command {
			case "M", "S", "L":
				count = 2
			case "Q":
				count = 4
			case "B":
				count = 6
			case "A":
				count = 7
			case "C":
				count = 0
			default:
				return 0, fmt.Errorf("invalid path command %q", command)
			}
		} else {
			args[read] = token
			read++
		}
		if read != count {
			continue
		}
		segment, err := geometryPathSegment(command, args[:count])
		if err != nil {
			return 0, err
		}
		if visit != nil {
			visit(segment)
		}
		segments++
		command = ""
	}
	if command != "" {
		return 0, fmt.Errorf("missing arguments for path command %s", command)
	}
	return segments, nil
}

// geometryPathSegment 校验单条指令参数并保留原始数值精度
// 入参: command 标准指令, args 已按指令数量收集的参数
// 返回: GeometrySegment 路径段, error 参数错误
func geometryPathSegment(command string, args []string) (GeometrySegment, error) {
	var values [7]float64
	for i, token := range args {
		if command == "A" && (i == 3 || i == 4) && (token == "true" || token == "false") {
			if token == "true" {
				values[i] = 1
			}
			continue
		}
		value, ok := parseOFDFastFloat(token)
		if !ok {
			var err error
			value, err = strconv.ParseFloat(token, 64)
			if err != nil || !finite(value) || strings.ContainsAny(token, "xX_") {
				return GeometrySegment{}, fmt.Errorf("invalid number %q", token)
			}
		}
		values[i] = value
	}
	segment := GeometrySegment{}
	switch command {
	case "M", "S":
		segment.Verb, segment.End = GeometryMove, Point{X: values[0], Y: values[1]}
	case "L":
		segment.Verb, segment.End = GeometryLine, Point{X: values[0], Y: values[1]}
	case "Q":
		segment.Verb, segment.Control1, segment.End = GeometryQuad, Point{X: values[0], Y: values[1]}, Point{X: values[2], Y: values[3]}
	case "B":
		segment.Verb, segment.Control1, segment.Control2, segment.End = GeometryCubic, Point{X: values[0], Y: values[1]}, Point{X: values[2], Y: values[3]}, Point{X: values[4], Y: values[5]}
	case "A":
		if values[3] != 0 && values[3] != 1 || values[4] != 0 && values[4] != 1 {
			return GeometrySegment{}, fmt.Errorf("invalid arc radii or flags")
		}
		segment = GeometrySegment{Verb: GeometryArc, RadiusX: math.Abs(values[0]), RadiusY: math.Abs(values[1]), Rotation: values[2], Large: values[3] != 0, Sweep: values[4] != 0, End: Point{X: values[5], Y: values[6]}}
	case "C":
		segment.Verb = GeometryClose
	}
	return segment, nil
}

// objectGeometryPath 解析对象路径并由当前几何实现应用页面变换
// 入参: geometry 几何后端, object 路径对象
// 返回: GeometryPath 页面路径, error 参数或变换错误
func objectGeometryPath(geometry GeometryBackend, object PathObject) (GeometryPath, error) {
	path, err := ParseGeometryPath(object.AbbreviatedData)
	if err != nil {
		return nil, err
	}
	box, err := creationBox(object.Boundary)
	if err != nil {
		return nil, err
	}
	if object.CTM != "" {
		if _, err := creationNumbers(object.CTM, 6); err != nil {
			return nil, err
		}
	}
	return geometry.Transform(path, TranslationMatrix(box.X, box.Y).Multiply(NewMatrix(object.CTM)))
}

// geometryClipPath 将页面路径转换为标准填充裁剪对象
// 入参: path 页面毫米路径
// 返回: PathObject 裁剪路径, error 无效指令错误
func geometryClipPath(path GeometryPath) (PathObject, error) {
	box, err := path.Bounds()
	if err != nil {
		return PathObject{}, err
	}
	data, err := path.OFD()
	if err != nil {
		return PathObject{}, err
	}
	fill, stroke := true, false
	box.W, box.H = max(box.W, 1e-6), max(box.H, 1e-6)
	return PathObject{Boundary: editorBoxString(box), CTM: TranslationMatrix(-box.X, -box.Y).String(), Fill: &fill, Stroke: &stroke, AbbreviatedData: data}, nil
}

// geometryRectangle 构造矩形对应的闭合公开几何路径
// 入参: box 矩形范围
// 返回: GeometryPath 矩形路径
func geometryRectangle(box Box) GeometryPath {
	return GeometryPath{
		{Verb: GeometryMove, End: Point{X: box.X, Y: box.Y}},
		{Verb: GeometryLine, End: Point{X: box.X + box.W, Y: box.Y}},
		{Verb: GeometryLine, End: Point{X: box.X + box.W, Y: box.Y + box.H}},
		{Verb: GeometryLine, End: Point{X: box.X, Y: box.Y + box.H}},
		{Verb: GeometryClose, End: Point{X: box.X, Y: box.Y}},
	}
}

// geometryRectangleBounds 检测路径是否为轴对齐矩形并返回其范围
// 入参: path 公开几何路径
// 返回: Box 矩形范围, bool 是否为轴对齐矩形
func geometryRectangleBounds(path GeometryPath) (Box, bool) {
	if len(path) > 0 && path[len(path)-1].Verb == GeometryClose {
		path = path[:len(path)-1]
	}
	if len(path) == 5 && path[4].Verb == GeometryLine && path[4].End == path[0].End {
		path = path[:4]
	}
	if len(path) != 4 || path[0].Verb != GeometryMove || path[1].Verb != GeometryLine || path[2].Verb != GeometryLine || path[3].Verb != GeometryLine {
		return Box{}, false
	}
	a, b, c, d := path[0].End, path[1].End, path[2].End, path[3].End
	if !finite(a.X) || !finite(a.Y) || !finite(b.X) || !finite(b.Y) || !finite(c.X) || !finite(c.Y) || !finite(d.X) || !finite(d.Y) {
		return Box{}, false
	}
	if a.X == c.X || a.Y == c.Y {
		return Box{}, false
	}
	if !(a.X == b.X && b.Y == c.Y && c.X == d.X && d.Y == a.Y || a.Y == b.Y && b.X == c.X && c.Y == d.Y && d.X == a.X) {
		return Box{}, false
	}
	width, height := math.Abs(c.X-a.X), math.Abs(c.Y-a.Y)
	if !finite(width) || !finite(height) {
		return Box{}, false
	}
	return Box{X: min(a.X, c.X), Y: min(a.Y, c.Y), W: width, H: height}, true
}

// strokePathConservativeBounds 计算路径描边后的精确保守外接矩形，用于裁剪冗余判定
// 入参: path 公开几何路径, options 描边样式
// 返回: Box 描边保守外接矩形, bool 是否成功计算有限范围
func strokePathConservativeBounds(path GeometryPath, options StrokeOptions) (Box, bool) {
	if len(path) == 0 || !finite(options.Width) || options.Width < 0 {
		return Box{}, false
	}
	if options.Width == 0 {
		pb, err := path.Bounds()
		if err != nil {
			return Box{}, false
		}
		return pb, true
	}
	half := options.Width / 2
	if len(path)%2 == 0 {
		segmentsOnly := true
		var minX, minY, maxX, maxY float64
		endPad := 0.0
		if options.Cap == "Round" || options.Cap == "Square" {
			endPad = half
		}
		for i := 0; i < len(path); i += 2 {
			if path[i].Verb != GeometryMove || path[i+1].Verb != GeometryLine {
				segmentsOnly = false
				break
			}
			p0, p1 := path[i].End, path[i+1].End
			if !finite(p0.X) || !finite(p0.Y) || !finite(p1.X) || !finite(p1.Y) {
				return Box{}, false
			}
			dx, dy := p1.X-p0.X, p1.Y-p0.Y
			var sx0, sy0, sx1, sy1 float64
			switch {
			case dx == 0 && dy == 0:
				sx0, sy0, sx1, sy1 = p0.X-endPad, p0.Y-endPad, p0.X+endPad, p0.Y+endPad
			case dy == 0:
				sx0, sx1 = min(p0.X, p1.X)-endPad, max(p0.X, p1.X)+endPad
				sy0, sy1 = p0.Y-half, p0.Y+half
			case dx == 0:
				sx0, sx1 = p0.X-half, p0.X+half
				sy0, sy1 = min(p0.Y, p1.Y)-endPad, max(p0.Y, p1.Y)+endPad
			default:
				length := math.Hypot(dx, dy)
				if !finite(length) || length == 0 {
					return Box{}, false
				}
				tx, ty := dx/length, dy/length
				radX, radY := math.Abs(ty)*half, math.Abs(tx)*half
				switch options.Cap {
				case "Round":
					radX, radY = half, half
				case "Square":
					radX += math.Abs(tx) * half
					radY += math.Abs(ty) * half
				}
				sx0, sx1 = min(p0.X, p1.X)-radX, max(p0.X, p1.X)+radX
				sy0, sy1 = min(p0.Y, p1.Y)-radY, max(p0.Y, p1.Y)+radY
			}
			if i == 0 {
				minX, minY, maxX, maxY = sx0, sy0, sx1, sy1
			} else {
				minX, minY = min(minX, sx0), min(minY, sy0)
				maxX, maxY = max(maxX, sx1), max(maxY, sy1)
			}
		}
		if segmentsOnly {
			w, h := maxX-minX, maxY-minY
			if !finite(minX) || !finite(minY) || !finite(w) || !finite(h) {
				return Box{}, false
			}
			return Box{X: minX, Y: minY, W: w, H: h}, true
		}
	}
	if rect, ok := geometryRectangleBounds(path); ok {
		out := Box{X: rect.X - half, Y: rect.Y - half, W: rect.W + options.Width, H: rect.H + options.Width}
		if !finite(out.X) || !finite(out.Y) || !finite(out.W) || !finite(out.H) {
			return Box{}, false
		}
		return out, true
	}
	pb, err := path.Bounds()
	if err != nil {
		return Box{}, false
	}
	factor := 1.0
	if options.Cap == "Square" {
		factor = math.Sqrt2
	}
	if options.Join != "Round" && options.Join != "Bevel" {
		ml := options.MiterLimit
		if ml <= 0 && !options.MiterLimitSet {
			ml = defaultMiterLimit
		} else if !finite(ml) {
			return Box{}, false
		} else if ml < 1 {
			ml = max(defaultMiterLimit, 10.0)
		}
		if ml > factor {
			factor = ml
		}
	}
	margin := half * factor
	if !finite(margin) {
		return Box{}, false
	}
	out := Box{X: pb.X - margin, Y: pb.Y - margin, W: pb.W + 2*margin, H: pb.H + 2*margin}
	if !finite(out.X) || !finite(out.Y) || !finite(out.W) || !finite(out.H) {
		return Box{}, false
	}
	return out, true
}

// simplifyStrokeGeometryClip 在矩形裁剪完整包含描边保守外接矩形时返回nil以省略冗余裁剪
// 入参: path 页面几何路径, options 描边样式, clip 可选裁剪路径, eps 边界容差
// 返回: *GeometryPath 化简后的裁剪路径
func simplifyStrokeGeometryClip(path GeometryPath, options StrokeOptions, clip *GeometryPath, eps float64) *GeometryPath {
	if clip == nil || len(*clip) == 0 {
		return clip
	}
	if rect, ok := geometryRectangleBounds(*clip); ok {
		if sb, ok := strokePathConservativeBounds(path, options); ok {
			if sb.X >= rect.X-eps && sb.Y >= rect.Y-eps && sb.X+sb.W <= rect.X+rect.W+eps && sb.Y+sb.H <= rect.Y+rect.H+eps {
				return nil
			}
		}
	}
	return clip
}

// geometryClose 确保所有开放子路径闭合，不改变源路径
// 入参: path 公开几何路径
// 返回: GeometryPath 闭合后的几何路径
func geometryClose(path GeometryPath) GeometryPath {
	open, missing := false, false
	for _, segment := range path {
		if segment.Verb == GeometryMove && open {
			missing = true
			break
		}
		open = segment.Verb != GeometryClose
	}
	if !missing && !open {
		return path
	}
	result := make(GeometryPath, 0, len(path)+1)
	open = false
	for _, segment := range path {
		if segment.Verb == GeometryMove && open {
			result = append(result, GeometrySegment{Verb: GeometryClose})
		}
		result = append(result, segment)
		open = segment.Verb != GeometryClose
	}
	if open {
		result = append(result, GeometrySegment{Verb: GeometryClose})
	}
	return result
}

// geometryConvexContains 判断单个非退化凸直线区域是否完全包含另一闭合直线区域
// 入参: clip 裁剪路径, outline 目标轮廓
// 返回: bool 是否完全包含
func geometryConvexContains(clip, outline GeometryPath) bool {
	if !isClosedLinearContour(clip) || !isClosedLinearContour(outline) {
		return false
	}
	a, b := clip[:len(clip)-1], outline[:len(outline)-1]
	nondegenerate := false
	for i := range a {
		start := a[i].End
		end := a[(i+1)%len(a)].End
		dx, dy := end.X-start.X, end.Y-start.Y
		length := math.Hypot(dx, dy)
		if !finite(length) {
			return false
		}
		if length == 0 {
			continue
		}
		dx, dy = dx/length, dy/length
		distance := func(point Point) float64 {
			x, y := point.X-start.X, point.Y-start.Y
			value := math.FMA(dx, y, -dy*x)
			bound := (math.Abs(dx*y) + math.Abs(dy*x) + math.Abs(dx)*(math.Abs(point.Y)+math.Abs(start.Y)) + math.Abs(dy)*(math.Abs(point.X)+math.Abs(start.X))) * 0x1p-49
			if finite(bound) && math.Abs(value) <= bound {
				return 0
			}
			return value
		}
		sign := 0.0
		for j := range a {
			value := distance(a[j].End)
			if !finite(value) || sign*value < 0 {
				return false
			}
			if value != 0 {
				sign, nondegenerate = math.Copysign(1, value), true
			}
		}
		for j := range b {
			value := distance(b[j].End)
			if !finite(value) || sign*value < 0 {
				return false
			}
		}
	}
	return nondegenerate
}

// isClosedLinearContour 判断路径是否为至少三个顶点的单个显式闭合直线轮廓
// 入参: path 待检几何路径
// 返回: bool 是否合法
func isClosedLinearContour(path GeometryPath) bool {
	if len(path) < 4 || path[0].Verb != GeometryMove || path[len(path)-1].Verb != GeometryClose {
		return false
	}
	for i, segment := range path[:len(path)-1] {
		if i > 0 && segment.Verb != GeometryLine || !finite(segment.End.X) || !finite(segment.End.Y) {
			return false
		}
	}
	return true
}

// lerpPoint 线性插值坐标
// 入参: a 起点, b 终点, t 插值比例
// 返回: Point 插值坐标
func lerpPoint(a, b Point, t float64) Point {
	return Point{(1-t)*a.X + t*b.X, (1-t)*a.Y + t*b.Y}
}

// geometryRoots 稳定求解一元二次方程的实根，零堆分配返回至多两个实根
// 入参: a 二次项系数, b 一次项系数, c 常数项
// 返回: [2]float64 实根数组, int 实根个数
func geometryRoots(a, b, c float64) ([2]float64, int) {
	scale := math.Max(math.Abs(a), math.Max(math.Abs(b), math.Abs(c)))
	if scale == 0 {
		return [2]float64{}, 0
	}
	a, b, c = a/scale, b/scale, c/scale
	if a == 0 {
		if b == 0 {
			return [2]float64{}, 0
		}
		return [2]float64{-c / b}, 1
	}
	d := b*b - 4*a*c
	if d < 0 {
		return [2]float64{}, 0
	}
	q := -.5 * (b + math.Copysign(math.Sqrt(d), b))
	if q == 0 {
		return [2]float64{-b / (2 * a)}, 1
	}
	return [2]float64{q / a, c / q}, 2
}

// arcCurves 按标准端点参数求椭圆中心，只在绘制边界近似弧线
// 入参: start 起点, arc 弧线, tolerance 毫米误差上限
// 返回: GeometryPath 贝塞尔片段, error 无效弧线
func arcCurves(start Point, arc GeometrySegment, tolerance float64) (GeometryPath, error) {
	a, err := centerArc(start, arc)
	if err != nil {
		return nil, err
	}
	if start == arc.End {
		return nil, nil
	}
	if arc.RadiusX == 0 || arc.RadiusY == 0 {
		return GeometryPath{{Verb: GeometryLine, End: arc.End}}, nil
	}
	radius := math.Max(math.Hypot(a.u.X, a.u.Y), math.Hypot(a.v.X, a.v.Y))
	step := math.Min(math.Pi/2, math.Pow(tolerance/radius*40000, 1.0/6))
	n := math.Ceil(math.Abs(a.delta) / step)
	if !finite(n) || n < 1 || n > float64(math.MaxInt) {
		return nil, fmt.Errorf("invalid arc subdivision count")
	}
	count := int(n)
	step = a.delta / float64(count)
	point := func(x, y float64) Point {
		return Point{a.center.X + a.u.X*x + a.v.X*y, a.center.Y + a.u.Y*x + a.v.Y*y}
	}
	result := make(GeometryPath, 0, count)
	for i := 0; i < count; i++ {
		sa, ca := math.Sincos(a.theta + float64(i)*step)
		sb, cb := math.Sincos(a.theta + float64(i+1)*step)
		k := 4.0 / 3 * math.Tan(step/4)
		result = append(result, GeometrySegment{Verb: GeometryCubic, Control1: point(ca-k*sa, sa+k*ca), Control2: point(cb+k*sb, sb-k*cb), End: point(cb, sb)})
	}
	result[len(result)-1].End = arc.End
	return result, nil
}

// centerArc 将端点式圆弧解析为中心式，统一半径修正和方向语义
// 入参: start 起点, arc 弧线
// 返回: geometryArc 中心式参数, error 无效参数或数值溢出
func centerArc(start Point, arc GeometrySegment) (geometryArc, error) {
	rx, ry := arc.RadiusX, arc.RadiusY
	if !finite(rx) || !finite(ry) || rx < 0 || ry < 0 || !finite(arc.Rotation) ||
		!finite(start.X) || !finite(start.Y) || !finite(arc.End.X) || !finite(arc.End.Y) {
		return geometryArc{}, fmt.Errorf("invalid arc parameters")
	}
	if start == arc.End || rx == 0 || ry == 0 {
		return geometryArc{}, nil
	}
	angle := math.Mod(arc.Rotation, 360) * math.Pi / 180
	sine, cosine := math.Sincos(angle)
	dx, dy := arcCoordinateMean(start.X, -arc.End.X), arcCoordinateMean(start.Y, -arc.End.Y)
	x, y := cosine*dx+sine*dy, -sine*dx+cosine*dy
	scale := math.Hypot(x/rx, y/ry)
	if scale > 1 {
		rx *= scale
		ry *= scale
	}
	u, v := x/rx, y/ry
	chord := math.Hypot(u, v)
	if !finite(chord) || chord == 0 {
		return geometryArc{}, fmt.Errorf("invalid arc extent")
	}
	root := math.Sqrt(math.Max(0, (1-chord)*(1+chord)))
	sign := 1.0
	if arc.Large == arc.Sweep {
		sign = -1
	}
	cx, cy := sign*root*(v/chord)*rx, -sign*root*(u/chord)*ry
	theta := math.Atan2((y-cy)/ry, (x-cx)/rx)
	delta := 2 * math.Atan2(chord, root)
	if arc.Large {
		delta = 2*math.Pi - delta
	}
	if !arc.Sweep {
		delta = -delta
	}
	center := Point{cosine*cx - sine*cy + arcCoordinateMean(start.X, arc.End.X), sine*cx + cosine*cy + arcCoordinateMean(start.Y, arc.End.Y)}
	if !finite(center.X) || !finite(center.Y) || !finite(rx) || !finite(ry) || !finite(delta) || !finite(theta) || delta == 0 {
		return geometryArc{}, fmt.Errorf("invalid arc extent")
	}
	return geometryArc{center, Point{rx * cosine, rx * sine}, Point{-ry * sine, ry * cosine}, theta, delta}, nil
}

// arcCoordinateMean 计算有限坐标均值，仅在求和溢出时先减半，避免微小坐标提前下溢
// 入参: a 第一个坐标, b 第二个坐标
// 返回: float64 坐标均值
func arcCoordinateMean(a, b float64) float64 {
	value := (a + b) / 2
	if math.IsInf(value, 0) {
		return a/2 + b/2
	}
	return value
}

// clipLinearFillGeometry 按凸窗口裁剪直线填充轮廓，保留原填充规则且不依赖绘图库
// 入参: path 闭合绘制轮廓, clip 凸裁剪窗口
// 返回: GeometryPath 填充轮廓, bool 是否适用, error 路径错误
func clipLinearFillGeometry(path, clip GeometryPath) (GeometryPath, bool, error) {
	if err := path.validate(); err != nil {
		return nil, false, err
	}
	if err := clip.validate(); err != nil {
		return nil, false, err
	}
	window, ok := convexGeometryPolygon(clip)
	if !ok {
		return nil, false, nil
	}
	polygons, ok := geometryLinearContours(path)
	if !ok {
		return nil, false, nil
	}
	result := make(GeometryPath, 0, len(path))
	for _, polygon := range polygons {
		points, clippedOK := gfxgo.ClipConvexPolygon(polygon, window)
		if !clippedOK {
			return nil, false, nil
		}
		if len(points) >= 3 {
			first := Point{X: points[0].X, Y: points[0].Y}
			result = append(result, GeometrySegment{Verb: GeometryMove, End: first})
			for _, point := range points[1:] {
				result = append(result, GeometrySegment{Verb: GeometryLine, End: Point{X: point.X, Y: point.Y}})
			}
			result = append(result, GeometrySegment{Verb: GeometryClose, End: first})
		}
	}
	return result, true, nil
}

// geometryLinearContours 提取纯直线闭合子路径顶点序列，含曲线或未闭合子路径时返回false
// 入参: path 待提取路径
// 返回: [][]gfxgo.Point 独立闭合多边形列表, bool 是否全部为合法直线闭合轮廓
func geometryLinearContours(path GeometryPath) ([][]gfxgo.Point, bool) {
	var polygons [][]gfxgo.Point
	var current []gfxgo.Point
	var start gfxgo.Point
	hasContour := false
	closed := true
	flush := func() bool {
		if !hasContour {
			return true
		}
		if !closed {
			if len(current) > 1 && current[len(current)-1] == start {
				closed = true
			} else if len(current) <= 1 {
				return true
			} else {
				return false
			}
		}
		if len(current) > 1 && current[len(current)-1] == current[0] {
			current = current[:len(current)-1]
		}
		if len(current) >= 3 {
			polygons = append(polygons, current)
		}
		return true
	}
	for _, seg := range path {
		switch seg.Verb {
		case GeometryMove:
			if !flush() {
				return nil, false
			}
			if !finite(seg.End.X) || !finite(seg.End.Y) {
				return nil, false
			}
			start = gfxgo.Point{X: seg.End.X, Y: seg.End.Y}
			current = []gfxgo.Point{start}
			hasContour = true
			closed = false
		case GeometryLine:
			if !hasContour || !finite(seg.End.X) || !finite(seg.End.Y) {
				return nil, false
			}
			if closed {
				if !flush() {
					return nil, false
				}
				current = []gfxgo.Point{start}
				hasContour = true
				closed = false
			}
			pt := gfxgo.Point{X: seg.End.X, Y: seg.End.Y}
			if pt != current[len(current)-1] {
				current = append(current, pt)
			}
		case GeometryClose:
			if !hasContour {
				return nil, false
			}
			closed = true
		default:
			return nil, false
		}
	}
	if !flush() {
		return nil, false
	}
	return polygons, true
}

// convexGeometryPolygon 检查单个闭合直线轮廓的所有顶点是否位于各边同侧
// 入参: path 待检查裁剪路径
// 返回: []gfxgo.Point 独立凸多边形顶点, bool 是否为单个非退化凸多边形
func convexGeometryPolygon(path GeometryPath) ([]gfxgo.Point, bool) {
	moves := 0
	for _, seg := range path {
		if seg.Verb == GeometryMove {
			moves++
			if moves > 1 {
				return nil, false
			}
		}
	}
	polygons, ok := geometryLinearContours(path)
	if !ok || len(polygons) != 1 || len(polygons[0]) < 3 || !gfxgo.IsConvexPolygon(polygons[0]) {
		return nil, false
	}
	return polygons[0], true
}

// Values 返回a、b、c、d、e、f的独立副本，保留原始浮点精度
// 返回: [6]float64 矩阵分量
func (m Matrix) Values() [6]float64 {
	return [6]float64{m.a, m.b, m.c, m.d, m.e, m.f}
}

// Multiply 矩阵乘法 (m * o)
// 入参: o 右侧矩阵
// 返回: Matrix 结果矩阵
func (m Matrix) Multiply(o Matrix) Matrix {
	return Matrix{
		a: m.a*o.a + m.c*o.b,
		b: m.b*o.a + m.d*o.b,
		c: m.a*o.c + m.c*o.d,
		d: m.b*o.c + m.d*o.d,
		e: m.a*o.e + m.c*o.f + m.e,
		f: m.b*o.e + m.d*o.f + m.f,
	}
}

// Transform 应用变换矩阵
// 入参: x X坐标, y Y坐标
// 返回: float64 变换后X, float64 变换后Y
func (m Matrix) Transform(x, y float64) (float64, float64) {
	return m.a*x + m.c*y + m.e, m.b*x + m.d*y + m.f
}

// TransformBox 获取矩形经仿射变换后的轴对齐边界
// 入参: box 原始矩形范围
// 返回: Box 变换后的轴对齐边界
func (m Matrix) TransformBox(box Box) Box {
	x, y := m.Transform(box.X, box.Y)
	left, top, right, bottom := x, y, x, y
	corners := [3][2]float64{{box.X + box.W, box.Y}, {box.X, box.Y + box.H}, {box.X + box.W, box.Y + box.H}}
	for _, point := range corners {
		x, y = m.Transform(point[0], point[1])
		left, top, right, bottom = math.Min(left, x), math.Min(top, y), math.Max(right, x), math.Max(bottom, y)
	}
	return Box{X: left, Y: top, W: right - left, H: bottom - top}
}

// String 返回标准CTM属性值
// 返回: string 六个空格分隔的矩阵分量
func (m Matrix) String() string {
	var tmp [160]byte
	return string(appendMatrix(tmp[:0], m))
}

// Invert 求仿射矩阵的逆变换
// 返回: Matrix 逆矩阵，失败时返回单位矩阵, bool 是否存在有限逆矩阵
func (m Matrix) Invert() (Matrix, bool) {
	if !finite(m.a) || !finite(m.b) || !finite(m.c) || !finite(m.d) || !finite(m.e) || !finite(m.f) {
		return IdentityMatrix(), false
	}
	det, ds := matrixProductDifference(m.a, m.d, m.b, m.c)
	x, xs := matrixProductDifference(m.c, m.f, m.d, m.e)
	y, ys := matrixProductDifference(m.b, m.e, m.a, m.f)
	if det != 0 && ds && xs && ys {
		n := Matrix{a: m.d / det, b: -m.b / det, c: -m.c / det, d: m.a / det, e: x / det, f: y / det}
		if finite(n.a) && finite(n.b) && finite(n.c) && finite(n.d) && finite(n.e) && finite(n.f) {
			return n, true
		}
	}
	determinant, exponent := matrixProductSum(m.a, m.d, -m.b, m.c)
	if determinant == 0 {
		return IdentityMatrix(), false
	}
	divide := func(value float64, power int) float64 {
		mantissa, shift := math.Frexp(value)
		return math.Ldexp(mantissa/determinant, power+shift-exponent)
	}
	x, xe := matrixProductSum(m.c, m.f, -m.d, m.e)
	y, ye := matrixProductSum(m.b, m.e, -m.a, m.f)
	n := Matrix{a: divide(m.d, 0), b: divide(-m.b, 0), c: divide(-m.c, 0), d: divide(m.a, 0), e: divide(x, xe), f: divide(y, ye)}
	if !finite(n.a) || !finite(n.b) || !finite(n.c) || !finite(n.d) || !finite(n.e) || !finite(n.f) {
		return IdentityMatrix(), false
	}
	return n, true
}

// YScale 获取Y轴缩放比例
// 返回: float64 缩放比例
func (m Matrix) YScale() float64 {
	return math.Hypot(m.c, m.d)
}

// SVG 将几何路径编码为SVG路径，不改变曲线或坐标精度
// 返回: string SVG路径, error 不支持的路径指令
func (p GeometryPath) SVG() (string, error) {
	return p.encode(true)
}

// OFD 将几何路径编码为OFD紧缩路径
// 返回: string 紧缩路径, error 不支持的路径指令
func (p GeometryPath) OFD() (string, error) {
	return p.encode(false)
}

// Bounds 通过解析极值计算直线、贝塞尔和椭圆弧的轴对齐边界
// 不进行曲线展开且不使用Tolerance，结果受float64舍入误差影响，不保证向外舍入
// 返回: Box 浮点路径范围, error 无效路径、弧线或数值溢出
func (p GeometryPath) Bounds() (Box, error) {
	if len(p) == 0 {
		return Box{}, nil
	}
	left, top, right, bottom := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	started := false
	var current, start Point
	for _, s := range p {
		switch s.Verb {
		case GeometryMove:
			if !finite(s.End.X) || !finite(s.End.Y) {
				return Box{}, fmt.Errorf("non-finite geometry coordinate")
			}
			started = true
			start = s.End
		case GeometryLine:
			if !started {
				return Box{}, fmt.Errorf("geometry path must start with move")
			}
			if !finite(s.End.X) || !finite(s.End.Y) {
				return Box{}, fmt.Errorf("non-finite geometry coordinate")
			}
		case GeometryClose:
			if !started {
				return Box{}, fmt.Errorf("geometry path must start with move")
			}
			s.End = start
		case GeometryArc:
			if !finite(s.RadiusX) || !finite(s.RadiusY) || !finite(s.Rotation) || s.RadiusX < 0 || s.RadiusY < 0 {
				return Box{}, fmt.Errorf("invalid arc parameters")
			}
			if !started {
				return Box{}, fmt.Errorf("geometry path must start with move")
			}
			if !finite(s.End.X) || !finite(s.End.Y) {
				return Box{}, fmt.Errorf("non-finite geometry coordinate")
			}
			a, err := centerArc(current, s)
			if err != nil {
				return Box{}, err
			}
			if a.delta != 0 {
				angles := [2]float64{math.Atan2(a.v.X, a.u.X), math.Atan2(a.v.Y, a.u.Y)}
				for _, base := range angles {
					if f := a.fraction(base); f > 0 && f < 1 {
						pt := a.point(base)
						left, top = math.Min(left, pt.X), math.Min(top, pt.Y)
						right, bottom = math.Max(right, pt.X), math.Max(bottom, pt.Y)
					}
					if f := a.fraction(base + math.Pi); f > 0 && f < 1 {
						pt := a.point(base + math.Pi)
						left, top = math.Min(left, pt.X), math.Min(top, pt.Y)
						right, bottom = math.Max(right, pt.X), math.Max(bottom, pt.Y)
					}
				}
			}
		case GeometryQuad, GeometryCubic:
			if !started {
				return Box{}, fmt.Errorf("geometry path must start with move")
			}
			if !finite(s.End.X) || !finite(s.End.Y) || !finite(s.Control1.X) || !finite(s.Control1.Y) {
				return Box{}, fmt.Errorf("non-finite geometry coordinate")
			}
			if s.Verb == GeometryCubic && (!finite(s.Control2.X) || !finite(s.Control2.Y)) {
				return Box{}, fmt.Errorf("non-finite geometry coordinate")
			}
			if s.End.X < left {
				left = s.End.X
			}
			if s.End.X > right {
				right = s.End.X
			}
			if s.End.Y < top {
				top = s.End.Y
			}
			if s.End.Y > bottom {
				bottom = s.End.Y
			}
			needX := s.Control1.X < left || s.Control1.X > right || (s.Verb == GeometryCubic && (s.Control2.X < left || s.Control2.X > right))
			needY := s.Control1.Y < top || s.Control1.Y > bottom || (s.Verb == GeometryCubic && (s.Control2.Y < top || s.Control2.Y > bottom))
			if needX || needY {
				for axisIdx := range 2 {
					if axisIdx == 0 && !needX || axisIdx == 1 && !needY {
						continue
					}
					var axis [4]float64
					if axisIdx == 0 {
						axis = [4]float64{current.X, s.Control1.X, s.Control2.X, s.End.X}
					} else {
						axis = [4]float64{current.Y, s.Control1.Y, s.Control2.Y, s.End.Y}
					}
					if s.Verb == GeometryQuad {
						axis[2] = 0
					}
					scale := math.Max(math.Abs(axis[0]), math.Max(math.Abs(axis[1]), math.Max(math.Abs(axis[2]), math.Abs(axis[3]))))
					if scale != 0 {
						inv := 1 / scale
						axis[0] *= inv
						axis[1] *= inv
						axis[2] *= inv
						axis[3] *= inv
					}
					var roots [2]float64
					var n int
					if s.Verb == GeometryQuad {
						roots, n = geometryRoots(0, axis[0]-2*axis[1]+axis[3], axis[1]-axis[0])
					} else {
						roots, n = geometryRoots(-axis[0]+3*axis[1]-3*axis[2]+axis[3], 2*(axis[0]-2*axis[1]+axis[2]), axis[1]-axis[0])
					}
					for i := range n {
						t := roots[i]
						if t > 0 && t < 1 {
							q := lerpPoint(current, s.Control1, t)
							if s.Verb == GeometryQuad {
								q = lerpPoint(q, lerpPoint(s.Control1, s.End, t), t)
							} else {
								r := lerpPoint(s.Control1, s.Control2, t)
								q = lerpPoint(lerpPoint(q, r, t), lerpPoint(r, lerpPoint(s.Control2, s.End, t), t), t)
							}
							if q.X < left {
								left = q.X
							}
							if q.X > right {
								right = q.X
							}
							if q.Y < top {
								top = q.Y
							}
							if q.Y > bottom {
								bottom = q.Y
							}
						}
					}
				}
			}
			current = s.End
			continue
		default:
			return Box{}, fmt.Errorf("unsupported geometry command %d", s.Verb)
		}
		if s.End.X < left {
			left = s.End.X
		}
		if s.End.X > right {
			right = s.End.X
		}
		if s.End.Y < top {
			top = s.End.Y
		}
		if s.End.Y > bottom {
			bottom = s.End.Y
		}
		current = s.End
	}
	if !finite(left) || !finite(top) || !finite(right-left) || !finite(bottom-top) {
		return Box{}, fmt.Errorf("geometry bounds overflow")
	}
	return Box{left, top, right - left, bottom - top}, nil
}

// Curves 按毫米误差上限将端点式椭圆弧转换为三次贝塞尔曲线，其他指令保持原样
// 入参: tolerance 正有限误差上限
// 返回: GeometryPath 独立路径, error 参数错误
func (p GeometryPath) Curves(tolerance float64) (GeometryPath, error) {
	if err := p.validate(); err != nil {
		return nil, err
	}
	if tolerance <= 0 || !finite(tolerance) {
		return nil, fmt.Errorf("invalid curve tolerance")
	}
	result := make(GeometryPath, 0, len(p))
	var current, start Point
	for _, s := range p {
		switch s.Verb {
		case GeometryMove:
			start = s.End
		case GeometryArc:
			curves, err := arcCurves(current, s, tolerance)
			if err != nil {
				return nil, err
			}
			result = append(result, curves...)
			current = s.End
			continue
		case GeometryClose:
			result = append(result, s)
			current = start
			continue
		case GeometryLine, GeometryQuad, GeometryCubic:
		default:
			return nil, fmt.Errorf("unsupported geometry command %d", s.Verb)
		}
		result = append(result, s)
		current = s.End
	}
	return result, nil
}

// Stroke 按端点和转角样式将曲线、虚线转换为非零填充轮廓
// 入参: options 描边样式
// 返回: GeometryPath 描边轮廓, error 无效参数或精度限制
func (p GeometryPath) Stroke(options StrokeOptions) (GeometryPath, error) {
	if options.MiterLimit == 0 && !options.MiterLimitSet {
		options.MiterLimit = defaultMiterLimit
	}
	return (DefaultBackend{}).Stroke(p, options)
}

// Transform 精确变换控制点和椭圆轴，退化弧沿投影极值分段保留折返
// 入参: matrix 仿射变换
// 返回: GeometryPath 独立路径, error 无效路径或数值溢出
func (p GeometryPath) Transform(matrix Matrix) (GeometryPath, error) {
	if err := p.validate(); err != nil {
		return nil, err
	}
	if !finite(matrix.a) || !finite(matrix.b) || !finite(matrix.c) || !finite(matrix.d) || !finite(matrix.e) || !finite(matrix.f) {
		return nil, fmt.Errorf("invalid geometry transform")
	}
	if len(p) == 0 {
		return nil, nil
	}
	if matrix == IdentityMatrix() {
		hasArc := false
		for _, s := range p {
			if s.Verb == GeometryArc {
				hasArc = true
				break
			}
		}
		if !hasArc {
			result := make(GeometryPath, len(p))
			var start Point
			for i, s := range p {
				if s.Verb == GeometryMove {
					start = s.End
				} else if s.Verb == GeometryClose {
					s.End = start
				}
				result[i] = s
			}
			return result, nil
		}
	}
	matrixScale := math.Max(math.Max(math.Abs(matrix.a), math.Abs(matrix.b)), math.Max(math.Abs(matrix.c), math.Abs(matrix.d)))
	determinant, _ := matrixProductSum(matrix.a, matrix.d, -matrix.b, matrix.c)
	transform := func(pt Point) Point {
		x, y := matrix.Transform(pt.X, pt.Y)
		return Point{x, y}
	}
	result := make(GeometryPath, 0, len(p))
	var current, start Point
	for _, s := range p {
		originalSegment := s
		original := s.End
		s.End = transform(s.End)
		switch s.Verb {
		case GeometryMove:
			start = original
		case GeometryQuad:
			s.Control1 = transform(s.Control1)
		case GeometryCubic:
			s.Control1, s.Control2 = transform(s.Control1), transform(s.Control2)
		case GeometryClose:
			original, s.End = start, transform(start)
		case GeometryArc:
			a, err := centerArc(current, originalSegment)
			if err != nil {
				return nil, err
			}
			if current == original {
				current = original
				continue
			}
			if s.RadiusX == 0 || s.RadiusY == 0 {
				s = GeometrySegment{Verb: GeometryLine, End: s.End}
			} else {
				a.center = transform(a.center)
				a.u.X, a.u.Y = matrixVector(matrix, a.u.X, a.u.Y)
				a.v.X, a.v.Y = matrixVector(matrix, a.v.X, a.v.Y)
				scale := math.Max(math.Hypot(a.u.X, a.u.Y), math.Hypot(a.v.X, a.v.Y))
				if !finite(scale) {
					return nil, fmt.Errorf("arc transform overflow")
				}
				if scale == 0 {
					if matrixScale != 0 {
						return nil, fmt.Errorf("arc transform precision exhausted")
					}
					s = GeometrySegment{Verb: GeometryLine, End: s.End}
				} else {
					ux, uy, vx, vy := a.u.X/scale, a.u.Y/scale, a.v.X/scale, a.v.Y/scale
					det := ux*vy - uy*vx
					if determinant != 0 && det == 0 {
						return nil, fmt.Errorf("arc transform precision exhausted")
					}
					if determinant == 0 {
						var fractions []float64
						angles := [2]float64{math.Atan2(a.v.X, a.u.X), math.Atan2(a.v.Y, a.u.Y)}
						for _, base := range angles {
							if f := a.fraction(base); f > 0 && f < 1 {
								fractions = append(fractions, f)
							}
							if f := a.fraction(base + math.Pi); f > 0 && f < 1 {
								fractions = append(fractions, f)
							}
						}
						slices.Sort(fractions)
						for _, f := range slices.Compact(fractions) {
							result = append(result, GeometrySegment{Verb: GeometryLine, End: a.point(a.theta + f*a.delta)})
						}
						s = GeometrySegment{Verb: GeometryLine, End: s.End}
					} else {
						xx, yy, xy := ux*ux+vx*vx, uy*uy+vy*vy, ux*uy+vx*vy
						radius := math.Sqrt((xx + yy + math.Hypot(xx-yy, 2*xy)) / 2)
						s.RadiusX, s.RadiusY = scale*radius, scale*math.Abs(det)/radius
						if s.RadiusY == 0 {
							return nil, fmt.Errorf("arc transform precision exhausted")
						}
						s.Rotation = math.Atan2(2*xy, xx-yy) * 90 / math.Pi
						if det < 0 {
							s.Sweep = !s.Sweep
						}
					}
				}
			}
		}
		result = append(result, s)
		current = original
	}
	if err := result.validate(); err != nil {
		return nil, err
	}
	return result, nil
}

// encode 按目标格式写入路径，圆弧标志采用两种格式均支持的0和1
// 入参: svg 是否使用SVG指令
// 返回: string 路径数据, error 不支持的路径指令
func (p GeometryPath) encode(svg bool) (string, error) {
	if len(p) == 0 {
		return "", nil
	}
	buf := make([]byte, 0, len(p)*24)
	out, err := appendGeometryPath(buf, p, svg)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// validate 校验公共路径指令、子路径起点和有限坐标
// 返回: error 无效路径
func (p GeometryPath) validate() error {
	started := false
	for _, s := range p {
		switch s.Verb {
		case GeometryMove:
			started = true
			if !finite(s.End.X) || !finite(s.End.Y) {
				return fmt.Errorf("non-finite geometry coordinate")
			}
		case GeometryLine:
			if !started {
				return fmt.Errorf("geometry path must start with move")
			}
			if !finite(s.End.X) || !finite(s.End.Y) {
				return fmt.Errorf("non-finite geometry coordinate")
			}
		case GeometryQuad:
			if !started {
				return fmt.Errorf("geometry path must start with move")
			}
			if !finite(s.End.X) || !finite(s.End.Y) || !finite(s.Control1.X) || !finite(s.Control1.Y) {
				return fmt.Errorf("non-finite geometry coordinate")
			}
		case GeometryCubic:
			if !started {
				return fmt.Errorf("geometry path must start with move")
			}
			if !finite(s.End.X) || !finite(s.End.Y) || !finite(s.Control1.X) || !finite(s.Control1.Y) || !finite(s.Control2.X) || !finite(s.Control2.Y) {
				return fmt.Errorf("non-finite geometry coordinate")
			}
		case GeometryArc:
			if !finite(s.RadiusX) || !finite(s.RadiusY) || !finite(s.Rotation) || s.RadiusX < 0 || s.RadiusY < 0 {
				return fmt.Errorf("invalid arc parameters")
			}
			if !started {
				return fmt.Errorf("geometry path must start with move")
			}
			if !finite(s.End.X) || !finite(s.End.Y) {
				return fmt.Errorf("non-finite geometry coordinate")
			}
		case GeometryClose:
			if !started {
				return fmt.Errorf("geometry path must start with move")
			}
		default:
			return fmt.Errorf("unsupported geometry command %d", s.Verb)
		}
	}
	return nil
}

// point 计算椭圆参数对应的坐标
// 入参: angle 参数角
// 返回: Point 椭圆上的点
func (a geometryArc) point(angle float64) Point {
	s, c := math.Sincos(angle)
	return Point{a.center.X + a.u.X*c + a.v.X*s, a.center.Y + a.u.Y*c + a.v.Y*s}
}

// fraction 判断参数角是否位于有向弧段内
// 入参: angle 参数角
// 返回: float64 弧段比例
func (a geometryArc) fraction(angle float64) float64 {
	d := math.Mod(angle-a.theta, 2*math.Pi)
	if a.delta > 0 && d < 0 {
		d += 2 * math.Pi
	} else if a.delta < 0 && d > 0 {
		d -= 2 * math.Pi
	}
	return d / a.delta
}

// init 初始化描边保守外接矩形单遍追踪器
// 入参: opts 描边选项
func (t *directStrokeBoundsTracker) init(opts StrokeOptions) {
	t.opts = opts
	t.active = true
	t.half = opts.Width / 2
	t.endPad = 0
	if opts.Cap == "Round" || opts.Cap == "Square" {
		t.endPad = t.half
	}
	t.segOnly = true
	t.expectLine = false
	t.segInvalid = false
	t.segCount = 0
	t.rectOK = true
	t.rectClosed = false
	t.rectN = 0
}

// moveTo 记录变换后的MoveTo顶点
// 入参: x 横坐标, y 纵坐标
func (t *directStrokeBoundsTracker) moveTo(x, y float64) {
	if !t.active {
		return
	}
	if t.segOnly {
		if t.expectLine {
			t.segOnly = false
		} else {
			t.m0x, t.m0y = x, y
			t.expectLine = true
		}
	}
	if t.rectOK {
		if t.rectN == 0 && !t.rectClosed {
			t.rectPts[0] = Point{X: x, Y: y}
			t.rectN = 1
		} else {
			t.rectOK = false
		}
	}
}

// lineTo 记录变换后的LineTo顶点并增量累积独立线段描边外接矩形
// 入参: x 横坐标, y 纵坐标
func (t *directStrokeBoundsTracker) lineTo(x, y float64) {
	if !t.active {
		return
	}
	if t.segOnly {
		if !t.expectLine {
			t.segOnly = false
		} else {
			t.expectLine = false
			dx, dy := x-t.m0x, y-t.m0y
			var sx0, sy0, sx1, sy1 float64
			switch {
			case dx == 0 && dy == 0:
				sx0, sy0, sx1, sy1 = t.m0x-t.endPad, t.m0y-t.endPad, t.m0x+t.endPad, t.m0y+t.endPad
			case dy == 0:
				sx0, sx1 = min(t.m0x, x)-t.endPad, max(t.m0x, x)+t.endPad
				sy0, sy1 = t.m0y-t.half, t.m0y+t.half
			case dx == 0:
				sx0, sx1 = t.m0x-t.half, t.m0x+t.half
				sy0, sy1 = min(t.m0y, y)-t.endPad, max(t.m0y, y)+t.endPad
			default:
				length := math.Hypot(dx, dy)
				if !finite(length) || length == 0 {
					t.segInvalid = true
					t.segOnly = false
				} else {
					tx, ty := dx/length, dy/length
					radX, radY := math.Abs(ty)*t.half, math.Abs(tx)*t.half
					switch t.opts.Cap {
					case "Round":
						radX, radY = t.half, t.half
					case "Square":
						radX += math.Abs(tx) * t.half
						radY += math.Abs(ty) * t.half
					}
					sx0, sx1 = min(t.m0x, x)-radX, max(t.m0x, x)+radX
					sy0, sy1 = min(t.m0y, y)-radY, max(t.m0y, y)+radY
				}
			}
			if t.segOnly {
				if t.segCount == 0 {
					t.sMinX, t.sMinY, t.sMaxX, t.sMaxY = sx0, sy0, sx1, sy1
				} else {
					t.sMinX, t.sMinY = min(t.sMinX, sx0), min(t.sMinY, sy0)
					t.sMaxX, t.sMaxY = max(t.sMaxX, sx1), max(t.sMaxY, sy1)
				}
				t.segCount++
			}
		}
	}
	if t.rectOK {
		if !t.rectClosed && t.rectN >= 1 && t.rectN < 5 {
			t.rectPts[t.rectN] = Point{X: x, Y: y}
			t.rectN++
		} else {
			t.rectOK = false
		}
	}
}

// curveTo 标记路径含曲线段，退出纯线段与轴对齐矩形快路
func (t *directStrokeBoundsTracker) curveTo() {
	if !t.active {
		return
	}
	t.segOnly = false
	t.rectOK = false
}

// closePath 标记子路径闭合
func (t *directStrokeBoundsTracker) closePath() {
	if !t.active {
		return
	}
	t.segOnly = false
	if t.rectOK {
		if !t.rectClosed && (t.rectN == 4 || t.rectN == 5) {
			t.rectClosed = true
		} else {
			t.rectOK = false
		}
	}
}

// finish 结合路径控制点范围输出最终精确保守描边外接矩形
// 入参: minX 最小横坐标, minY 最小纵坐标, maxX 最大横坐标, maxY 最大纵坐标
// 返回: Box 描边保守外接矩形, bool 是否成功计算有限范围
func (t *directStrokeBoundsTracker) finish(minX, minY, maxX, maxY float64) (Box, bool) {
	if !t.active || !finite(t.opts.Width) || t.opts.Width < 0 || t.segInvalid {
		return Box{}, false
	}
	if t.opts.Width == 0 {
		out := Box{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}
		if !finite(out.X) || !finite(out.Y) || !finite(out.W) || !finite(out.H) {
			return Box{}, false
		}
		return out, true
	}
	if t.segOnly && !t.expectLine && t.segCount > 0 {
		w, h := t.sMaxX-t.sMinX, t.sMaxY-t.sMinY
		if !finite(t.sMinX) || !finite(t.sMinY) || !finite(w) || !finite(h) {
			return Box{}, false
		}
		return Box{X: t.sMinX, Y: t.sMinY, W: w, H: h}, true
	}
	if t.rectOK && (t.rectN == 4 || t.rectN == 5 && t.rectPts[4] == t.rectPts[0]) {
		a, p1, c, d := t.rectPts[0], t.rectPts[1], t.rectPts[2], t.rectPts[3]
		if a.X != c.X && a.Y != c.Y && (a.X == p1.X && p1.Y == c.Y && c.X == d.X && d.Y == a.Y || a.Y == p1.Y && p1.X == c.X && c.Y == d.Y && d.X == a.X) {
			rw, rh := math.Abs(c.X-a.X), math.Abs(c.Y-a.Y)
			out := Box{X: min(a.X, c.X) - t.half, Y: min(a.Y, c.Y) - t.half, W: rw + t.opts.Width, H: rh + t.opts.Width}
			if !finite(rw) || !finite(rh) || !finite(out.X) || !finite(out.Y) || !finite(out.W) || !finite(out.H) {
				return Box{}, false
			}
			return out, true
		}
	}
	factor := 1.0
	if t.opts.Cap == "Square" {
		factor = math.Sqrt2
	}
	if t.opts.Join != "Round" && t.opts.Join != "Bevel" {
		ml := t.opts.MiterLimit
		if ml <= 0 && !t.opts.MiterLimitSet {
			ml = defaultMiterLimit
		} else if !finite(ml) {
			return Box{}, false
		} else if ml < 1 {
			ml = max(defaultMiterLimit, 10.0)
		}
		if ml > factor {
			factor = ml
		}
	}
	margin := t.half * factor
	if !finite(margin) {
		return Box{}, false
	}
	out := Box{X: minX - margin, Y: minY - margin, W: (maxX - minX) + 2*margin, H: (maxY - minY) + 2*margin}
	if !finite(out.X) || !finite(out.Y) || !finite(out.W) || !finite(out.H) {
		return Box{}, false
	}
	return out, true
}
