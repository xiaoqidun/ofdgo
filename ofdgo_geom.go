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
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxCompressedFloats 限制单个带g数组展开后的最大元素数量
const maxCompressedFloats = 1 << 20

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
		value, err := strconv.ParseFloat(part, 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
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
		if v, err := strconv.ParseFloat(part, 64); err == nil && finite(v) {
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
		if v, err := strconv.ParseFloat(p, 64); err == nil && finite(v) {
			if result == nil {
				result = make([]float64, 0, min(max(len(s)/6, 4), 64))
			}
			result = append(result, v)
		}
	}
	return result
}

// parseFloatsWithG 解析带g的压缩浮点数数组，支持空格与逗号分隔并过滤非有限数
// 入参: s 字符串
// 返回: []float64 浮点数数组
func parseFloatsWithG(s string) []float64 {
	var result []float64
	gFlag := false
	gCount := 0
	pos := 0
	for {
		if len(result) >= maxCompressedFloats {
			break
		}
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
				gCount = 0
			}
			gFlag = false
			continue
		}
		if gCount > 0 {
			if v, err := strconv.ParseFloat(p, 64); err == nil && finite(v) {
				count := min(gCount, maxCompressedFloats-len(result))
				result = slices.Grow(result, count)
				for j := 0; j < count; j++ {
					result = append(result, v)
				}
			}
			gCount = 0
		} else {
			if v, err := strconv.ParseFloat(p, 64); err == nil && finite(v) {
				result = append(result, v)
			}
		}
	}
	return result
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
