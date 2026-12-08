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

package image

import (
	"context"
	"image"
	"math"

	"github.com/xiaoqidun/gfxgo"
)

// UseNearestNeighbor 判断当前图像绘制是否应采用最近邻放大采样
// 入参: b 源图像边界, m 像素变换矩阵, interpolate 可选插值开关
// 返回: bool 是否使用最近邻采样
func UseNearestNeighbor(b image.Rectangle, m [6]float64, interpolate *bool) bool {
	if b.Empty() || interpolate != nil && *interpolate {
		return false
	}
	sx, sy := math.Hypot(m[0], m[1]), math.Hypot(m[2], m[3])
	if math.IsNaN(sx) || math.IsInf(sx, 0) || math.IsNaN(sy) || math.IsInf(sy, 0) {
		return false
	}
	if interpolate != nil && !*interpolate {
		return sx >= 1 && sy >= 1 && (sx > 1 || sy > 1)
	}
	return b.Dx() <= 8 && b.Dy() <= 8 && sx >= 4 && sy >= 4
}

// ResizeImageContext 复用gfxgo高精度缩放器将图像缩放至目标尺寸并响应Context取消
// 入参: ctx 取消Context, src 源图像, dstW 目标宽度, dstH 目标高度, nearest 是否采用最近邻过滤
// 返回: *image.RGBA 缩放结果图像, error 参数或取消错误
func ResizeImageContext(ctx context.Context, src image.Image, dstW, dstH int, nearest bool) (*image.RGBA, error) {
	filter := gfxgo.FilterBicubic
	if nearest {
		filter = gfxgo.FilterNearest
	}
	return gfxgo.ResizeImageContext(ctx, src, dstW, dstH, filter)
}
