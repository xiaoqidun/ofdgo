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
	"bytes"

	"github.com/xiaoqidun/pdfgo"
)

// SameImage 核对完整编码与有效图像属性，不以摘要相同代替内容相同
// 入参: left 已缓存图像, right 待复用图像，二者须包含有效编码流
// 返回: bool 是否可使用同一图像资源
func SameImage(left, right *pdfgo.Image) bool {
	return left.Width == right.Width && left.Height == right.Height && left.BitsPerComponent == right.BitsPerComponent &&
		left.ImageMask == right.ImageMask && left.Interpolate == right.Interpolate &&
		bytes.Equal(left.Stream.Data, right.Stream.Data) && pdfgo.EqualObject(left.Stream.Dictionary, right.Stream.Dictionary) &&
		pdfgo.EqualObject(left.ColorSpace, right.ColorSpace) && pdfgo.EqualObject(left.Decode, right.Decode) &&
		pdfgo.EqualObject(left.Mask, right.Mask) && pdfgo.EqualObject(left.SoftMask, right.SoftMask)
}
