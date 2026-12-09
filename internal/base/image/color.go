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
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"io"
	"math"

	"github.com/xiaoqidun/pdfgo"
)

// tiffRawSource 保存按需重解原始未变换TIFF像素的轻量引用
type tiffRawSource struct {
	data   []byte
	layout TIFFLayout
}

// colorImage 保存独立十六位显示像素与不透明标记，不长期滞留源像素缓冲
type colorImage struct {
	*image.NRGBA64
	opaque  bool
	rawTIFF *tiffRawSource
}

// pngColor 保存PNG校准空间及缺省sRGB传递函数
type pngColor struct {
	space      *pdfgo.ColorSpace
	linearSRGB bool
}

// pngColorProfile 读取PNG颜色元数据，ICC优先于sRGB及独立校准参数
// 入参: ctx 取消上下文, data 原始编码
// 返回: []byte ICC编码, *pngColor 校准参数, error 格式或配置错误
func pngColorProfile(ctx context.Context, data []byte) ([]byte, *pngColor, error) {
	const profileLimit = 16 << 20
	chunks := make(map[string][]byte)
	for at := 8; at < len(data); {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if len(data)-at < 8 {
			return nil, nil, fmt.Errorf("truncated PNG chunk")
		}
		kind := string(data[at+4 : at+8])
		if kind == "IDAT" || kind == "PLTE" {
			break
		}
		if len(data)-at < 12 {
			return nil, nil, fmt.Errorf("truncated PNG chunk")
		}
		size := uint64(binary.BigEndian.Uint32(data[at:]))
		if size > uint64(len(data)-at-12) {
			return nil, nil, fmt.Errorf("invalid PNG chunk length")
		}
		end := at + 8 + int(size)
		switch kind {
		case "iCCP", "sRGB", "gAMA", "cHRM":
			if _, ok := chunks[kind]; ok {
				return nil, nil, fmt.Errorf("invalid PNG %s chunk order", kind)
			}
			if crc32.ChecksumIEEE(data[at+4:end]) != binary.BigEndian.Uint32(data[end:]) {
				return nil, nil, fmt.Errorf("invalid PNG %s checksum", kind)
			}
			chunks[kind] = data[at+8 : end]
		}
		at = end + 4
		if kind == "IEND" {
			break
		}
	}
	if chunk, ok := chunks["iCCP"]; ok {
		name := bytes.IndexByte(chunk, 0)
		if name < 1 || name > 79 || len(chunk) < name+3 || chunk[name+1] != 0 {
			return nil, nil, fmt.Errorf("invalid PNG ICC header")
		}
		for i, c := range chunk[:name] {
			if c < 32 || c > 126 && c < 161 || c == 32 && (i == 0 || i == name-1 || chunk[i-1] == 32) {
				return nil, nil, fmt.Errorf("invalid PNG ICC name")
			}
		}
		input := bytes.NewReader(chunk[name+2:])
		reader, err := zlib.NewReader(input)
		if err != nil {
			return nil, nil, err
		}
		profile, err := io.ReadAll(io.LimitReader(contextInput{ReadCloser: reader, ctx: ctx}, profileLimit+1))
		closeErr := reader.Close()
		if err != nil {
			return nil, nil, err
		}
		if closeErr != nil {
			return nil, nil, closeErr
		}
		if len(profile) > profileLimit {
			return nil, nil, fmt.Errorf("PNG ICC profile exceeds size limit")
		}
		if input.Len() != 0 {
			return nil, nil, fmt.Errorf("trailing PNG ICC data")
		}
		kind := "RGB "
		if len(data) > 25 && (data[25] == 0 || data[25] == 4) {
			kind = "GRAY"
		}
		if len(profile) < 132 || string(profile[16:20]) != kind {
			return nil, nil, fmt.Errorf("ICC source model does not match PNG color space %q", kind)
		}
		return profile, nil, nil
	}
	if chunk, ok := chunks["sRGB"]; ok {
		if len(chunk) != 1 || chunk[0] > 3 {
			return nil, nil, fmt.Errorf("invalid PNG sRGB intent")
		}
		return nil, nil, nil
	}
	if len(chunks) == 0 {
		return nil, nil, nil
	}
	var rawChrm [8]uint32
	hasChrm := false
	coordinates := [8]float64{0.3127, 0.3290, 0.6400, 0.3300, 0.3000, 0.6000, 0.1500, 0.0600}
	if chunk, ok := chunks["cHRM"]; ok {
		if len(chunk) != 32 {
			return nil, nil, fmt.Errorf("invalid PNG chromaticities")
		}
		hasChrm = true
		for i := range coordinates {
			rawChrm[i] = binary.BigEndian.Uint32(chunk[i*4:])
			coordinates[i] = float64(rawChrm[i]) / 100000
		}
	}
	var rawGamma uint32
	hasGamma := false
	if chunk, ok := chunks["gAMA"]; ok {
		if len(chunk) != 4 || binary.BigEndian.Uint32(chunk) == 0 {
			return nil, nil, fmt.Errorf("invalid PNG gamma")
		}
		hasGamma = true
		rawGamma = binary.BigEndian.Uint32(chunk)
	}
	if !hasChrm && hasGamma && rawGamma == 45455 {
		return nil, nil, nil
	}
	if hasChrm && rawChrm == [8]uint32{31270, 32900, 64000, 33000, 30000, 60000, 15000, 6000} && (!hasGamma || rawGamma == 45455) {
		return nil, nil, nil
	}
	var xyz [4][3]float64
	for i := range xyz {
		x, y := coordinates[2*i], coordinates[2*i+1]
		if y <= 0 || x < 0 || x+y > 1 {
			return nil, nil, fmt.Errorf("invalid PNG chromaticities")
		}
		xyz[i] = [3]float64{x / y, 1, (1 - x - y) / y}
	}
	white := xyz[0]
	det := func(a, b, c [3]float64) float64 {
		return a[0]*(b[1]*c[2]-b[2]*c[1]) - b[0]*(a[1]*c[2]-a[2]*c[1]) + c[0]*(a[1]*b[2]-a[2]*b[1])
	}
	d := det(xyz[1], xyz[2], xyz[3])
	if math.Abs(d) < 1e-12 {
		return nil, nil, fmt.Errorf("degenerate PNG chromaticities")
	}
	scale := [3]float64{det(white, xyz[2], xyz[3]) / d, det(xyz[1], white, xyz[3]) / d, det(xyz[1], xyz[2], white) / d}
	var matrix [9]float64
	for i := range 3 {
		for j := range 3 {
			matrix[3*i+j] = xyz[i+1][j] * scale[i]
		}
	}
	gamma := [3]float64{1, 1, 1}
	linear := true
	if hasGamma {
		g := 100000 / float64(rawGamma)
		gamma = [3]float64{g, g, g}
		linear = false
	}
	space, err := pdfgo.NewCalRGBColorSpace(white, [3]float64{}, gamma, matrix)
	if err != nil {
		return nil, nil, err
	}
	return nil, &pngColor{space: space, linearSRGB: linear}, nil
}

// jpegColorProfile 读取JPEG分段ICC配置，拒绝缺段、重复及模型不匹配
// 入参: ctx 取消上下文, data JPEG编码, model 源颜色模型
// 返回: []byte 独立配置编码，未声明时为nil, error 配置或取消错误
func jpegColorProfile(ctx context.Context, data []byte, model color.Model) ([]byte, error) {
	var parts [255][]byte
	count, found, total := 0, 0, 0
	for at := 2; at < len(data); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if data[at] != 0xff {
			return nil, fmt.Errorf("invalid JPEG marker")
		}
		for at < len(data) && data[at] == 0xff {
			at++
		}
		if at == len(data) {
			return nil, fmt.Errorf("truncated JPEG marker")
		}
		marker := data[at]
		at++
		if marker == 0xda || marker == 0xd9 {
			break
		}
		if marker == 0x01 || marker >= 0xd0 && marker <= 0xd7 {
			continue
		}
		if len(data)-at < 2 {
			return nil, fmt.Errorf("truncated JPEG segment")
		}
		size := int(binary.BigEndian.Uint16(data[at:]))
		if size < 2 || size > len(data)-at {
			return nil, fmt.Errorf("invalid JPEG segment length")
		}
		segment := data[at+2 : at+size]
		at += size
		if marker != 0xe2 || !bytes.HasPrefix(segment, []byte("ICC_PROFILE\x00")) {
			continue
		}
		if len(segment) <= 14 {
			return nil, fmt.Errorf("truncated JPEG color profile")
		}
		index, n := int(segment[12]), int(segment[13])
		if index == 0 || index > n || count != 0 && count != n || parts[index-1] != nil {
			return nil, fmt.Errorf("invalid JPEG color profile sequence")
		}
		count, found = n, found+1
		parts[index-1] = segment[14:]
		total += len(segment) - 14
	}
	if found == 0 {
		return nil, nil
	}
	if found != count {
		return nil, fmt.Errorf("incomplete JPEG color profile")
	}
	profile := make([]byte, 0, total)
	for _, part := range parts[:count] {
		profile = append(profile, part...)
	}
	kind := "RGB "
	if model == color.CMYKModel {
		kind = "CMYK"
	} else if model == color.GrayModel {
		kind = "GRAY"
	}
	if len(profile) < 132 || string(profile[16:20]) != kind {
		return nil, fmt.Errorf("ICC source model does not match JPEG color space %q", kind)
	}
	return profile, nil
}

// jpegDisplayImage 统一JPEG显示变换，按行块并行调用批量ColorConverter直写Pix
// 入参: ctx 取消上下文, source 源像素, profile 颜色配置，可为nil
// 返回: image.Image 显示像素, error 变换或取消错误
func jpegDisplayImage(ctx context.Context, source image.Image, profile *pdfgo.ColorSpace) (image.Image, error) {
	cmyk, ok := source.(*image.CMYK)
	if !ok {
		if profile != nil {
			out, err := applyTIFFColorProfile(ctx, source, profile)
			if err == nil {
				if ci, isColor := out.(*colorImage); isColor {
					ci.opaque = true
				}
			}
			return out, err
		}
		return source, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	bounds := cmyk.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 || w > math.MaxInt/8/h {
		return nil, fmt.Errorf("JPEG color image dimensions exceed capacity")
	}
	srcSpace := profile
	var intent pdfgo.Name
	if srcSpace == nil {
		srcSpace = &pdfgo.ColorSpace{Model: "DeviceCMYK"}
	} else {
		intent = srcSpace.DefaultIntent()
	}
	dstSpace := &pdfgo.ColorSpace{Model: "DeviceRGB"}
	conv, err := dstSpace.PrepareConversion(srcSpace, intent, pdfgo.ColorConversion{})
	if err != nil {
		return nil, err
	}
	pixels := image.NewNRGBA64(bounds)
	rowSrcBytes := w * 4
	err = parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
		rgbRow := make([]byte, w*3)
		for y := y0; y < y1; y++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			srcOff := y * cmyk.Stride
			if err := conv.ConvertRow(rgbRow, cmyk.Pix[srcOff:srcOff+rowSrcBytes]); err != nil {
				return err
			}
			dstRow := pixels.Pix[y*pixels.Stride:]
			for x := range w {
				so, do := x*3, x*8
				rv, gv, bv := rgbRow[so], rgbRow[so+1], rgbRow[so+2]
				dstRow[do], dstRow[do+1] = rv, rv
				dstRow[do+2], dstRow[do+3] = gv, gv
				dstRow[do+4], dstRow[do+5] = bv, bv
				dstRow[do+6], dstRow[do+7] = 0xff, 0xff
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &colorImage{NRGBA64: pixels, opaque: true}, nil
}

// colorWord 将归一化颜色舍入为十六位分量
// 入参: value 颜色分量
// 返回: uint16 十六位分量
func colorWord(value float64) uint16 {
	return uint16(math.Round(max(0, min(1, value)) * 65535))
}

// cmykGrayAt 从原始四色采样计算蒙版灰度，不应用显示配置
// 入参: x 横坐标, y 纵坐标
// 返回: color.Gray 蒙版灰度
func (p *planarTIFFImage) cmykGrayAt(x, y int) color.Gray {
	if !image.Pt(x, y).In(p.bounds) {
		return color.Gray{}
	}
	ink := p.inksAt(x, y)
	maximum := uint32(65535)
	if p.alpha == 1 {
		maximum = uint32(ink[4])
		if maximum == 0 {
			return color.Gray{}
		}
	}
	black := maximum - min(uint32(ink[3]), maximum)
	var rgb [3]uint32
	for i := range rgb {
		rgb[i] = (maximum - min(uint32(ink[i]), maximum)) * black / maximum
		if p.alpha != 1 {
			rgb[i] = rgb[i] * uint32(ink[4]) / 65535
		}
	}
	return color.Gray{Y: uint8((19595*rgb[0] + 38470*rgb[1] + 7471*rgb[2] + 1<<15) >> 24)}
}
