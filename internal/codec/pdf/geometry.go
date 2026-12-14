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

package pdf

import (
	"context"
	"math"
	"strconv"

	"github.com/xiaoqidun/pdfgo"
)

// mmTwoDigitTable 预存00至99两位十进制数字查找表用于无除法小数展开
const mmTwoDigitTable = "00010203040506070809101112131415161718192021222324252627282930313233343536373839404142434445464748495051525354555657585960616263646566676869707172737475767778798081828384858687888990919293949596979899"

// AppendMM 以纳米级6位小数精度零分配追加毫米数值，四舍五入去尾零并消除负零，超范围或非常规数回退strconv
// 入参: dst 目标字节切片, v 毫米浮点值
// 返回: []byte 追加后的字节切片
func AppendMM(dst []byte, v float64) []byte {
	if !finite(v) {
		return strconv.AppendFloat(dst, v, 'g', -1, 64)
	}
	if v == 0 {
		return append(dst, '0')
	}
	neg := v < 0
	abs := v
	if neg {
		abs = -v
	}
	if abs >= 1e12 {
		return strconv.AppendFloat(dst, v, 'g', -1, 64)
	}
	var intPart, fracPart uint64
	if abs < 1e9 {
		scaled := uint64(math.Round(abs * 1e6))
		if scaled == 0 {
			return append(dst, '0')
		}
		intPart = scaled / 1_000_000
		fracPart = scaled % 1_000_000
	} else {
		intPart = uint64(abs)
		fracPart = uint64(math.Round((abs - float64(intPart)) * 1e6))
		if fracPart >= 1_000_000 {
			intPart++
			fracPart = 0
		}
	}
	if neg {
		dst = append(dst, '-')
	}
	if intPart < 10 {
		dst = append(dst, byte('0'+intPart))
	} else if intPart < 100 {
		p := intPart * 2
		dst = append(dst, mmTwoDigitTable[p], mmTwoDigitTable[p+1])
	} else {
		dst = strconv.AppendUint(dst, intPart, 10)
	}
	if fracPart == 0 {
		return dst
	}
	var frac [7]byte
	frac[0] = '.'
	hi := (fracPart / 10_000) * 2
	rem := fracPart % 10_000
	mid := (rem / 100) * 2
	lo := (rem % 100) * 2
	frac[1], frac[2] = mmTwoDigitTable[hi], mmTwoDigitTable[hi+1]
	frac[3], frac[4] = mmTwoDigitTable[mid], mmTwoDigitTable[mid+1]
	frac[5], frac[6] = mmTwoDigitTable[lo], mmTwoDigitTable[lo+1]
	end := 7
	for end > 2 && frac[end-1] == '0' {
		end--
	}
	return append(dst, frac[:end]...)
}

// FormatMM 以纳米级6位小数精度格式化毫米数值，四舍五入去尾零并消除负零
// 入参: v 毫米浮点值
// 返回: string 格式化后的数值文本
func FormatMM(v float64) string {
	var buf [32]byte
	return string(AppendMM(buf[:0], v))
}

// PathBounds 逐段计算变换后的控制点边界，不创建临时点集合
// 入参: ctx 取消上下文, path PDF路径, matrix 坐标变换
// 返回: float64 左上角X, float64 左上角Y, float64 宽度, float64 高度, error 取消错误
func PathBounds(ctx context.Context, path pdfgo.Path, matrix pdfgo.Matrix) (float64, float64, float64, float64, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, 0, 0, err
	}
	minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	found := false
	ptOff := 0
	for i, op := range path.Ops {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return 0, 0, 0, 0, err
			}
		}
		var count int
		switch op {
		case pdfgo.PathMoveTo, pdfgo.PathLineTo:
			count = 1
		case pdfgo.PathCurveTo:
			count = 3
		default:
			continue
		}
		if ptOff+count > len(path.Points) {
			break
		}
		for j := range count {
			point := matrix.Apply(path.Points[ptOff+j])
			minX, minY = math.Min(minX, point.X), math.Min(minY, point.Y)
			maxX, maxY = math.Max(maxX, point.X), math.Max(maxY, point.Y)
			found = true
		}
		ptOff += count
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, 0, 0, err
	}
	if !found {
		return 0, 0, 0, 0, nil
	}
	return minX, minY, math.Max(maxX-minX, 1e-6), math.Max(maxY-minY, 1e-6), nil
}

// PathData 转换路径并在分段处理时检查取消，使用纳米级毫米格式化减少XML体积与分配
// 入参: ctx 取消上下文, path PDF路径, matrix 坐标变换, originX 原点X, originY 原点Y
// 返回: string OFD路径数据, error 取消错误
func PathData(ctx context.Context, path pdfgo.Path, matrix pdfgo.Matrix, originX, originY float64) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	data := make([]byte, 0, len(path.Ops)*2+len(path.Points)*22)
	ptOff := 0
	for index, op := range path.Ops {
		if index&63 == 0 {
			if err := ctx.Err(); err != nil {
				return "", err
			}
		}
		if index != 0 {
			data = append(data, ' ')
		}
		var count int
		switch op {
		case pdfgo.PathMoveTo:
			data = append(data, 'M')
			count = 1
		case pdfgo.PathLineTo:
			data = append(data, 'L')
			count = 1
		case pdfgo.PathCurveTo:
			data = append(data, 'B')
			count = 3
		case pdfgo.PathClose:
			data = append(data, 'C')
		}
		if ptOff+count > len(path.Points) {
			break
		}
		for j := range count {
			point := matrix.Apply(path.Points[ptOff+j])
			data = append(data, ' ')
			data = AppendMM(data, point.X-originX)
			data = append(data, ' ')
			data = AppendMM(data, point.Y-originY)
		}
		ptOff += count
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return string(data), nil
}
