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
	"image"

	"github.com/xiaoqidun/pdfgo"
)

// PtPerMM 为毫米到PDF点的换算系数
const PtPerMM = 72.0 / 25.4

// RawImage 保存直通写入PDF的原始压缩图像流及元信息
type RawImage struct {
	Key              image.Image
	Filter           string
	Width            int
	Height           int
	BitsPerComponent int
	ColorSpace       string
	ColorSpaceObj    pdfgo.Object
	DecodeParms      pdfgo.Dictionary
	Data             []byte
	Interpolate      *bool
}
