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
	"crypto/sha256"
	"encoding/binary"
	"math"

	"github.com/xiaoqidun/pdfgo"
)

// ClipPathKey 按路径完整内容与变换生成键，不依赖可变切片的地址
// 入参: ctx 取消上下文, path 裁剪路径, matrix 页面变换
// 返回: [32]byte 内容摘要, error 取消错误
func ClipPathKey(ctx context.Context, path pdfgo.Path, matrix pdfgo.Matrix) ([32]byte, error) {
	if err := ctx.Err(); err != nil {
		return [32]byte{}, err
	}
	hash := sha256.New()
	var value [16]byte
	for _, number := range matrix {
		binary.LittleEndian.PutUint64(value[:8], math.Float64bits(number))
		hash.Write(value[:8])
	}
	binary.LittleEndian.PutUint64(value[:8], uint64(len(path.Ops)))
	binary.LittleEndian.PutUint64(value[8:], uint64(len(path.Points)))
	hash.Write(value[:])
	value[0] = 0
	if path.EvenOdd {
		value[0] = 1
	}
	hash.Write(value[:1])
	var opBuf [64]byte
	for i := 0; i < len(path.Ops); i += len(opBuf) {
		if err := ctx.Err(); err != nil {
			return [32]byte{}, err
		}
		end := min(i+len(opBuf), len(path.Ops))
		for j := i; j < end; j++ {
			opBuf[j-i] = byte(path.Ops[j])
		}
		hash.Write(opBuf[:end-i])
	}
	for index, point := range path.Points {
		if index&255 == 0 {
			if err := ctx.Err(); err != nil {
				return [32]byte{}, err
			}
		}
		binary.LittleEndian.PutUint64(value[:8], math.Float64bits(point.X))
		binary.LittleEndian.PutUint64(value[8:], math.Float64bits(point.Y))
		hash.Write(value[:])
	}
	if err := ctx.Err(); err != nil {
		return [32]byte{}, err
	}
	var key [32]byte
	hash.Sum(key[:0])
	return key, nil
}

// ClipContainsBoundary 判断单一矩形裁剪是否完整覆盖对象边界，不近似曲线或斜边
// 入参: path PDF裁剪路径, matrix 页面变换, x 左上角X, y 左上角Y, w 宽度, h 高度
// 返回: bool 是否可由对象边界代替裁剪
func ClipContainsBoundary(path pdfgo.Path, matrix pdfgo.Matrix, x, y, w, h float64) bool {
	if len(path.Text) != 0 || len(path.Ops) < 4 || len(path.Ops) > 6 || len(path.Points) < 4 || !finite(x) || !finite(y) || !finite(w) || !finite(h) || w <= 0 || h <= 0 {
		return false
	}
	var points [4]pdfgo.Point
	for index := range 4 {
		operator := pdfgo.PathLineTo
		if index == 0 {
			operator = pdfgo.PathMoveTo
		}
		if path.Ops[index] != operator {
			return false
		}
		points[index] = matrix.Apply(path.Points[index])
		if !finite(points[index].X) || !finite(points[index].Y) {
			return false
		}
	}
	end, ptIdx := 4, 4
	if end < len(path.Ops) && path.Ops[end] == pdfgo.PathLineTo {
		if ptIdx >= len(path.Points) || matrix.Apply(path.Points[ptIdx]) != points[0] {
			return false
		}
		end++
		ptIdx++
	}
	if end < len(path.Ops) {
		if path.Ops[end] != pdfgo.PathClose {
			return false
		}
		end++
	}
	if end != len(path.Ops) || ptIdx != len(path.Points) {
		return false
	}
	a, b, c, d := points[0], points[1], points[2], points[3]
	if !(a.Y == b.Y && b.X == c.X && c.Y == d.Y && d.X == a.X || a.X == b.X && b.Y == c.Y && c.X == d.X && d.Y == a.Y) {
		return false
	}
	left, right := math.Min(a.X, c.X), math.Max(a.X, c.X)
	top, bottom := math.Min(a.Y, c.Y), math.Max(a.Y, c.Y)
	return left < right && top < bottom && x >= left && y >= top && x+w <= right && y+h <= bottom
}
