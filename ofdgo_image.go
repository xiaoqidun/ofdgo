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
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/jbig2"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
)

// imageCacheLimit 限制图片缓存的编码数据及预计解码内存
const imageCacheLimit = 64 << 20

// errPNGFastPathUnsupported 标记当前PNG含非8位、交错或色彩配置等需走标准解码回退的特性
var errPNGFastPathUnsupported = errors.New("png fast surface decode unsupported")

// pngRowBufPool 池化PNG解码期间复用的双扫描行缓冲，超限大行直接由GC回收
var pngRowBufPool sync.Pool

// pngIDATReader 零拷贝串联PNG多个IDAT块供zlib流式读取
type pngIDATReader struct {
	chunks [][]byte
	idx    int
	off    int
}

// EncodedImage 保留PNG或JPEG原始编码，首次读取像素时解码
// Bytes返回只读数据，Image返回共享只读像素，解码错误由Image返回
type EncodedImage struct {
	inner *baseimage.EncodedImage
}

// imageEffectKey 按归档标识、覆盖内容摘要、图片路径、蒙版路径、透明度与非标准兼容开关去重合成后的只读图像
type imageEffectKey struct {
	archiveID        uint64
	overrideDigest   [32]byte
	hasOverride      bool
	resPath          string
	maskPath         string
	alpha            uint8
	ignorePathCase   bool
	relaxMask        bool
	transparentStamp bool
}

// resampledImageMask 按目标图尺寸读取蒙版，不分配缩放像素
type resampledImageMask struct {
	source   image.Image
	original image.Rectangle
	bounds   image.Rectangle
	relaxed  bool
}

// ImageInfo 描述文档内的原始图片资源，独立蒙版保留为独立资源
// 不包含对象裁剪、旋转、透明度及显示尺寸，不代表页面合成后的外观
type ImageInfo struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Format   string `json:"format"`
	Location string `json:"-"`
}

// imageDedupKey 按规范化资源标识与包内文件路径对图片清单去重
type imageDedupKey struct {
	id       string
	location string
}

// imageOutput 在分块写出图片时检查调用方取消状态
type imageOutput struct {
	ctx    context.Context
	writer io.Writer
}

// imageInput 在读取资源数据时检查调用方取消状态
type imageInput struct {
	io.ReadCloser
	ctx context.Context
}

// NewEncodedImage 复制输入数据并读取PNG或JPEG头信息，不解码像素
// 入参: data 原始编码
// 返回: *EncodedImage 惰性图片, error 头信息或格式错误
func NewEncodedImage(data []byte) (*EncodedImage, error) {
	img, err := baseimage.NewEncodedImage(data)
	if err != nil {
		return nil, err
	}
	return &EncodedImage{inner: img}, nil
}

// wrapEncodedImage 将内部编码图像包装为根包公开编码图像
// 入参: img 图像实例
// 返回: image.Image 包装后的图像
func wrapEncodedImage(img image.Image) image.Image {
	if encoded, ok := img.(*baseimage.EncodedImage); ok {
		if encoded == nil {
			return nil
		}
		return &EncodedImage{inner: encoded}
	}
	return img
}

// unwrapEncodedImage 将根包公开编码图像解包为内部编码图像供内部处理复用
// 入参: img 图像实例
// 返回: image.Image 解包后的图像
func unwrapEncodedImage(img image.Image) image.Image {
	if encoded, ok := img.(*EncodedImage); ok && encoded != nil && encoded.inner != nil {
		return encoded.inner
	}
	return img
}

// packedBitmapMaskRowReader 构造JBIG2压缩位图蒙版的逐行Alpha读取函数
// 入参: m 压缩位图, minX 起始横坐标, minY 起始纵坐标, w 行宽
// 返回: func(int, []uint8) error 按零基行索引填充蒙版Alpha切片的读取函数
func packedBitmapMaskRowReader(m *jbig2.PackedBitmap, minX, minY, w int) func(int, []uint8) error {
	if m == nil {
		return func(y int, dst []uint8) error {
			clear(dst[:w])
			return nil
		}
	}
	needBytes := (minX + w + 7) >> 3
	return func(y int, dst []uint8) error {
		sy := minY + y
		rb := m.Row(sy)
		if minX < 0 || len(rb) < needBytes {
			for x := 0; x < w; x++ {
				dst[x] = m.GrayAt(minX+x, sy).Y
			}
			return nil
		}
		for x := 0; x < w; x++ {
			sx := minX + x
			bit := (rb[sx>>3] >> uint(7-(sx&7))) & 1
			if m.Inverted {
				dst[x] = bit - 1
			} else {
				dst[x] = -bit
			}
		}
		return nil
	}
}

// buildMaskRowReader 循环外单次按蒙版具体像素类型特化生成行读取器
// 入参: mask 蒙版像素图像, maskBounds 蒙版边界, w 行宽, relaxMask 是否放宽二值限制, alphaOnly 是否纯Alpha剪影蒙版
// 返回: func(int, []uint8) error 按零基行索引填充蒙版Alpha切片的读取函数
func buildMaskRowReader(mask image.Image, maskBounds image.Rectangle, w int, relaxMask, alphaOnly bool) func(int, []uint8) error {
	minX, minY := maskBounds.Min.X, maskBounds.Min.Y
	switch m := mask.(type) {
	case *jbig2.Image:
		return func(y int, dst []uint8) error {
			rb := m.RowBytes(minY + y)
			if len(rb) == 0 {
				clear(dst[:w])
				return nil
			}
			for x := 0; x < w; x++ {
				sx := minX + x
				bit := (rb[sx>>3] >> uint(7-(sx&7))) & 1
				dst[x] = bit - 1
			}
			return nil
		}
	case *jbig2.PackedBitmap:
		return packedBitmapMaskRowReader(m, minX, minY, w)
	case jbig2.PackedBitmap:
		return packedBitmapMaskRowReader(&m, minX, minY, w)
	case *image.Gray:
		if relaxMask {
			return func(y int, dst []uint8) error {
				off := m.PixOffset(minX, minY+y)
				copy(dst[:w], m.Pix[off:off+w])
				return nil
			}
		}
		return func(y int, dst []uint8) error {
			sy := minY + y
			off := m.PixOffset(minX, sy)
			row := m.Pix[off : off+w]
			for x := 0; x < w; x++ {
				v := row[x]
				if v != 0 && v != 255 {
					return fmt.Errorf("image mask contains non-binary pixel at (%d, %d)", minX+x, sy)
				}
				dst[x] = v
			}
			return nil
		}
	case *image.NRGBA:
		if !relaxMask {
			return func(y int, dst []uint8) error {
				sy := minY + y
				off := m.PixOffset(minX, sy)
				row := m.Pix[off : off+w*4]
				for x := 0; x < w; x++ {
					i := x * 4
					r := row[i]
					if row[i+3] != 255 || r != row[i+1] || r != row[i+2] || (r != 0 && r != 255) {
						return fmt.Errorf("image mask contains non-binary pixel at (%d, %d)", minX+x, sy)
					}
					dst[x] = r
				}
				return nil
			}
		}
		if alphaOnly {
			return func(y int, dst []uint8) error {
				off := m.PixOffset(minX, minY+y)
				row := m.Pix[off : off+w*4]
				for x := 0; x < w; x++ {
					dst[x] = row[x*4+3]
				}
				return nil
			}
		}
		return func(y int, dst []uint8) error {
			off := m.PixOffset(minX, minY+y)
			row := m.Pix[off : off+w*4]
			for x := 0; x < w; x++ {
				i := x * 4
				a := uint32(row[i+3])
				var r16, g16, b16 uint32
				if a == 255 {
					r16 = uint32(row[i]) * 257
					g16 = uint32(row[i+1]) * 257
					b16 = uint32(row[i+2]) * 257
				} else if a != 0 {
					r16 = uint32(row[i]) * 0x101 * a / 0xff
					g16 = uint32(row[i+1]) * 0x101 * a / 0xff
					b16 = uint32(row[i+2]) * 0x101 * a / 0xff
				}
				luma := (299*r16 + 587*g16 + 114*b16 + 500) / 1000
				dst[x] = uint8((luma + 128) / 257)
			}
			return nil
		}
	case *image.RGBA:
		if !relaxMask {
			return func(y int, dst []uint8) error {
				sy := minY + y
				off := m.PixOffset(minX, sy)
				row := m.Pix[off : off+w*4]
				for x := 0; x < w; x++ {
					i := x * 4
					r := row[i]
					if row[i+3] != 255 || r != row[i+1] || r != row[i+2] || (r != 0 && r != 255) {
						return fmt.Errorf("image mask contains non-binary pixel at (%d, %d)", minX+x, sy)
					}
					dst[x] = r
				}
				return nil
			}
		}
		if alphaOnly {
			return func(y int, dst []uint8) error {
				off := m.PixOffset(minX, minY+y)
				row := m.Pix[off : off+w*4]
				for x := 0; x < w; x++ {
					dst[x] = row[x*4+3]
				}
				return nil
			}
		}
		return func(y int, dst []uint8) error {
			off := m.PixOffset(minX, minY+y)
			row := m.Pix[off : off+w*4]
			for x := 0; x < w; x++ {
				i := x * 4
				r16 := uint32(row[i]) * 257
				g16 := uint32(row[i+1]) * 257
				b16 := uint32(row[i+2]) * 257
				luma := (299*r16 + 587*g16 + 114*b16 + 500) / 1000
				dst[x] = uint8((luma + 128) / 257)
			}
			return nil
		}
	default:
		if relaxMask {
			return func(y int, dst []uint8) error {
				sy := minY + y
				for x := 0; x < w; x++ {
					dst[x] = baseimage.RelaxedMaskAlphaAt(mask, minX+x, sy, alphaOnly)
				}
				return nil
			}
		}
		return func(y int, dst []uint8) error {
			sy := minY + y
			for x := 0; x < w; x++ {
				v, err := imageMaskAlpha(mask, minX+x, sy)
				if err != nil {
					return err
				}
				dst[x] = v
			}
			return nil
		}
	}
}

// copySourceRowToNRGBA 按源图具体像素类型单遍拷贝一行像素至目标NRGBA行缓冲
// 入参: source 解包源图像, bounds 源图像边界, dstRow 目标NRGBA行切片, y 零基行号, w 宽度, palLUT 调色板缓存表
func copySourceRowToNRGBA(source image.Image, bounds image.Rectangle, dstRow []byte, y, w int, palLUT *[256][4]byte) {
	sy := bounds.Min.Y + y
	switch src := source.(type) {
	case *image.NRGBA:
		off := src.PixOffset(bounds.Min.X, sy)
		copy(dstRow, src.Pix[off:off+w*4])
	case *image.RGBA:
		off := src.PixOffset(bounds.Min.X, sy)
		srcRow := src.Pix[off : off+w*4]
		for i := 0; i < w*4; i += 4 {
			a := srcRow[i+3]
			if a == 255 {
				dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = srcRow[i], srcRow[i+1], srcRow[i+2], 255
			} else if a == 0 {
				dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = 0, 0, 0, 0
			} else {
				da := uint32(a)
				r := min(uint32(srcRow[i]), da) * 0xffff / da
				g := min(uint32(srcRow[i+1]), da) * 0xffff / da
				b := min(uint32(srcRow[i+2]), da) * 0xffff / da
				dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = uint8(r>>8), uint8(g>>8), uint8(b>>8), a
			}
		}
	case *image.YCbCr:
		sub := src.SubsampleRatio
		yOff := src.YOffset(bounds.Min.X, sy)
		yRow := src.Y[yOff : yOff+w]
		if sub == image.YCbCrSubsampleRatio444 || sub == image.YCbCrSubsampleRatio440 {
			cOff := src.COffset(bounds.Min.X, sy)
			cbRow := src.Cb[cOff : cOff+w]
			crRow := src.Cr[cOff : cOff+w]
			for x := 0; x < w; x++ {
				r, g, b := color.YCbCrToRGB(yRow[x], cbRow[x], crRow[x])
				i := x * 4
				dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = r, g, b, 255
			}
		} else if (sub == image.YCbCrSubsampleRatio422 || sub == image.YCbCrSubsampleRatio420) && (bounds.Min.X&1) == 0 {
			cOff := src.COffset(bounds.Min.X, sy)
			cw := (w + 1) >> 1
			cbRow := src.Cb[cOff : cOff+cw]
			crRow := src.Cr[cOff : cOff+cw]
			for x := 0; x < w; x++ {
				cx := x >> 1
				r, g, b := color.YCbCrToRGB(yRow[x], cbRow[cx], crRow[cx])
				i := x * 4
				dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = r, g, b, 255
			}
		} else {
			for x := 0; x < w; x++ {
				ci := src.COffset(bounds.Min.X+x, sy)
				r, g, b := color.YCbCrToRGB(yRow[x], src.Cb[ci], src.Cr[ci])
				i := x * 4
				dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = r, g, b, 255
			}
		}
	case *image.Paletted:
		off := src.PixOffset(bounds.Min.X, sy)
		srcRow := src.Pix[off : off+w]
		for x := 0; x < w; x++ {
			px := palLUT[srcRow[x]]
			i := x * 4
			dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = px[0], px[1], px[2], px[3]
		}
	case *image.Gray:
		off := src.PixOffset(bounds.Min.X, sy)
		srcRow := src.Pix[off : off+w]
		for x := 0; x < w; x++ {
			v := srcRow[x]
			i := x * 4
			dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = v, v, v, 255
		}
	case *jbig2.PackedBitmap:
		baseimage.CopyPackedBitmapRowToNRGBA(dstRow, src, bounds, sy, w)
	case jbig2.PackedBitmap:
		baseimage.CopyPackedBitmapRowToNRGBA(dstRow, &src, bounds, sy, w)
	default:
		for x := 0; x < w; x++ {
			c := baseimage.NRGBAAt(source, bounds.Min.X+x, sy)
			i := x * 4
			dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = c.R, c.G, c.B, c.A
		}
	}
}

// imageWithEffectsCompat 合并图像蒙版、对象透明度与非标准兼容效果，保留原图采样精度及只读像素
// 入参: ctx 取消上下文，nil使用后台上下文, img 原图, mask 蒙版图像，可为空, alpha 对象透明度，可为空, relaxMask 是否放宽蒙版校验, transparentStamp 是否将印章白色背景转为透明
// 返回: image.Image 处理后的图片, error 蒙版、解码或取消错误
func imageWithEffectsCompat(ctx context.Context, img, mask image.Image, alpha *int, relaxMask, transparentStamp bool) (image.Image, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a := 255
	if alpha != nil {
		a = clampColor(*alpha)
	}
	if img == nil {
		return nil, nil
	}
	var inPlaceOut *image.NRGBA
	if transparentStamp {
		rawImg := unwrapEncodedImage(img)
		processed, err := baseimage.ApplyStampCompatibility(ctx, rawImg, true, 255)
		if err != nil {
			return nil, err
		}
		if nrgba, ok := processed.(*image.NRGBA); ok && processed != rawImg {
			inPlaceOut = nrgba
		}
		img = wrapEncodedImage(processed)
	}
	if mask == nil && a == 255 {
		return img, nil
	}
	var source image.Image
	var err error
	if inPlaceOut != nil {
		source = inPlaceOut
	} else {
		source, err = baseimage.PixelDataContext(ctx, unwrapEncodedImage(img))
		if err != nil {
			return nil, err
		}
	}
	bounds := source.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	var maskBounds image.Rectangle
	var readMaskRow func(int, []uint8) error
	if mask != nil {
		mask, err = baseimage.RawPixelDataContext(ctx, unwrapEncodedImage(mask))
		if err != nil {
			return nil, err
		}
		maskBounds = mask.Bounds()
		if bounds.Empty() || bounds.Size() != maskBounds.Size() {
			return nil, fmt.Errorf("image mask dimensions differ from source")
		}
		alphaOnly := false
		if relaxMask {
			alphaOnly, err = baseimage.IsAlphaOnlyMask(ctx, mask)
			if err != nil {
				return nil, err
			}
		}
		readMaskRow = buildMaskRowReader(mask, maskBounds, w, relaxMask, alphaOnly)
	}
	hasCancel := ctx.Done() != nil
	var maskRow []uint8
	if readMaskRow != nil && w > 0 {
		maskRow = make([]uint8, w)
	}
	if inPlaceOut == nil && baseimage.HighPrecision(source) {
		out := image.NewNRGBA64(bounds)
		ua := uint64(a)
		for y := 0; y < h; y++ {
			if hasCancel {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			if readMaskRow != nil {
				if err := readMaskRow(y, maskRow); err != nil {
					return nil, err
				}
			}
			sy := bounds.Min.Y + y
			for x := 0; x < w; x++ {
				pixel := baseimage.NRGBA64At(source, bounds.Min.X+x, sy)
				if readMaskRow != nil {
					pixel.A = uint16((uint64(pixel.A)*ua*uint64(maskRow[x]) + 32512) / 65025)
				} else {
					pixel.A = uint16(uint32(pixel.A) * uint32(a) / 255)
				}
				out.SetNRGBA64(bounds.Min.X+x, sy, pixel)
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return out, nil
	}
	out := inPlaceOut
	var palLUT [256][4]byte
	if out == nil {
		out = image.NewNRGBA(bounds)
		if pal, ok := source.(*image.Paletted); ok {
			for idx := 0; idx < len(pal.Palette) && idx < 256; idx++ {
				c := color.NRGBAModel.Convert(pal.Palette[idx]).(color.NRGBA)
				palLUT[idx] = [4]byte{c.R, c.G, c.B, c.A}
			}
		}
	}
	ua := uint32(a)
	for y := 0; y < h; y++ {
		if hasCancel {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		row := out.Pix[y*out.Stride : y*out.Stride+w*4]
		if inPlaceOut == nil {
			copySourceRowToNRGBA(source, bounds, row, y, w, &palLUT)
		}
		if readMaskRow != nil {
			if err := readMaskRow(y, maskRow); err != nil {
				return nil, err
			}
			for x := 0; x < w; x++ {
				i := x*4 + 3
				row[i] = uint8((uint32(row[i])*ua*uint32(maskRow[x]) + 32512) / 65025)
			}
		} else {
			for x := 0; x < w; x++ {
				i := x*4 + 3
				row[i] = uint8(int(row[i]) * a / 255)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// imageMaskAlpha 读取二值蒙版，拒绝灰阶、彩色及带透明度的像素
// 入参: mask 蒙版图像, x 横坐标, y 纵坐标
// 返回: uint8 透明度，黑色为0、白色为255, error 非二值像素错误
func imageMaskAlpha(mask image.Image, x, y int) (uint8, error) {
	var r, g, b, a uint32
	if source, ok := mask.(image.RGBA64Image); ok {
		pixel := source.RGBA64At(x, y)
		r, g, b, a = uint32(pixel.R), uint32(pixel.G), uint32(pixel.B), uint32(pixel.A)
	} else {
		r, g, b, a = mask.At(x, y).RGBA()
	}
	if a != 65535 || r != g || r != b || r != 0 && r != 65535 {
		return 0, fmt.Errorf("image mask contains non-binary pixel at (%d, %d)", x, y)
	}
	return uint8(r >> 8), nil
}

// validateImageMask 校验二值蒙版尺寸及像素，不分配合成图像
// 入参: ctx 取消上下文, mask 蒙版图像, size 原图尺寸
// 返回: error 解码、尺寸、像素或取消错误
func validateImageMask(ctx context.Context, mask image.Image, size image.Point) error {
	return validateImageMaskCompat(ctx, mask, size, false)
}

// validateImageMaskCompat 按严格标准或放宽校验模式检查图像蒙版
// 入参: ctx 取消上下文, mask 蒙版图像, size 原图尺寸, relax 是否放宽尺寸与二值像素限制
// 返回: error 解码、尺寸、像素或取消错误
func validateImageMaskCompat(ctx context.Context, mask image.Image, size image.Point, relax bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if size.X <= 0 || size.Y <= 0 {
		return fmt.Errorf("image mask dimensions differ from source")
	}
	if !relax && mask.Bounds().Size() != size {
		return fmt.Errorf("image mask dimensions differ from source")
	}
	mask, err := baseimage.RawPixelDataContext(ctx, unwrapEncodedImage(mask))
	if err != nil {
		return err
	}
	bounds := mask.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return fmt.Errorf("image mask dimensions differ from source")
	}
	if relax {
		return ctx.Err()
	}
	hasCancel := ctx.Done() != nil
	switch m := mask.(type) {
	case *jbig2.Image, *jbig2.PackedBitmap, jbig2.PackedBitmap:
		return ctx.Err()
	case *image.Gray:
		for y := 0; y < h; y++ {
			if hasCancel {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			sy := bounds.Min.Y + y
			off := m.PixOffset(bounds.Min.X, sy)
			row := m.Pix[off : off+w]
			for x := 0; x < w; x++ {
				if row[x] != 0 && row[x] != 255 {
					return fmt.Errorf("image mask contains non-binary pixel at (%d, %d)", bounds.Min.X+x, sy)
				}
			}
		}
		return ctx.Err()
	case *image.NRGBA:
		for y := 0; y < h; y++ {
			if hasCancel {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			sy := bounds.Min.Y + y
			off := m.PixOffset(bounds.Min.X, sy)
			row := m.Pix[off : off+w*4]
			for x := 0; x < w; x++ {
				i := x * 4
				r := row[i]
				if row[i+3] != 255 || r != row[i+1] || r != row[i+2] || (r != 0 && r != 255) {
					return fmt.Errorf("image mask contains non-binary pixel at (%d, %d)", bounds.Min.X+x, sy)
				}
			}
		}
		return ctx.Err()
	case *image.RGBA:
		for y := 0; y < h; y++ {
			if hasCancel {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			sy := bounds.Min.Y + y
			off := m.PixOffset(bounds.Min.X, sy)
			row := m.Pix[off : off+w*4]
			for x := 0; x < w; x++ {
				i := x * 4
				r := row[i]
				if row[i+3] != 255 || r != row[i+1] || r != row[i+2] || (r != 0 && r != 255) {
					return fmt.Errorf("image mask contains non-binary pixel at (%d, %d)", bounds.Min.X+x, sy)
				}
			}
		}
		return ctx.Err()
	}
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		if hasCancel {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			if _, err := imageMaskAlpha(mask, x, y); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// imageResourceKey 合并有效十进制标识，非标准标识保留原值，不相互混淆
// 入参: id 图片标识
// 返回: string 查找键
func imageResourceKey(id string) string {
	if key := editorResourceID(id); key != "" {
		return key
	}
	return id
}

// Bytes 返回共享只读的原始编码字节，不得修改返回值
// 返回: []byte 原始编码字节
func (img *EncodedImage) Bytes() []byte {
	if img == nil || img.inner == nil {
		return nil
	}
	return img.inner.Bytes()
}

// MIME 返回原始编码的MIME类型
// 返回: string MIME类型
func (img *EncodedImage) MIME() string {
	if img == nil || img.inner == nil {
		return ""
	}
	return img.inner.MIME()
}

// ContentMeta 返回原始编码字节的SHA-256摘要与MIME类型
// 返回: [32]byte 内容摘要, string MIME类型
func (img *EncodedImage) ContentMeta() ([32]byte, string) {
	if img == nil || img.inner == nil {
		return [32]byte{}, ""
	}
	return img.inner.ContentMeta()
}

// ColorModel 返回解码图像的颜色模型
// 返回: color.Model 颜色模型
func (img *EncodedImage) ColorModel() color.Model {
	if img == nil || img.inner == nil {
		return color.RGBAModel
	}
	return img.inner.ColorModel()
}

// Bounds 返回头信息中的像素边界
// 返回: image.Rectangle 图像边界
func (img *EncodedImage) Bounds() image.Rectangle {
	if img == nil || img.inner == nil {
		return image.Rectangle{}
	}
	return img.inner.Bounds()
}

// At 按需解码像素并读取指定坐标颜色
// 入参: x 横坐标, y 纵坐标
// 返回: color.Color 像素颜色
func (img *EncodedImage) At(x, y int) color.Color {
	if img == nil || img.inner == nil {
		return color.RGBA{}
	}
	return img.inner.At(x, y)
}

// Image 按需解码并返回共享只读像素图像
// 返回: image.Image 像素图像, error 解码错误
func (img *EncodedImage) Image() (image.Image, error) {
	if img == nil || img.inner == nil {
		return nil, fmt.Errorf("nil encoded image")
	}
	return img.inner.Image()
}

// ImageContext 按需解码像素并在取消时中止解码，返回共享只读图像
// 入参: ctx 取消上下文，nil使用后台上下文
// 返回: image.Image 像素图像, error 解码或取消错误
func (img *EncodedImage) ImageContext(ctx context.Context) (image.Image, error) {
	if img == nil || img.inner == nil {
		return nil, fmt.Errorf("nil encoded image")
	}
	return img.inner.ImageContext(ctx)
}

// Bounds 返回替换图对应的蒙版范围
// 返回: image.Rectangle 像素区域
func (s *resampledImageMask) Bounds() image.Rectangle { return s.bounds }

// ColorModel 返回蒙版的颜色模型
// 返回: color.Model 颜色模型
func (s *resampledImageMask) ColorModel() color.Model {
	if s.relaxed {
		return color.RGBA64Model
	}
	return color.GrayModel
}

// GrayAt 按像素中心读取原蒙版，区域外返回黑色
// 入参: x 横坐标, y 纵坐标
// 返回: color.Gray 二值灰度
func (s *resampledImageMask) GrayAt(x, y int) color.Gray {
	if !image.Pt(x, y).In(s.bounds) {
		return color.Gray{}
	}
	bounds, size := s.original, s.bounds.Size()
	sx := bounds.Min.X + int((uint64(x-s.bounds.Min.X)*uint64(bounds.Dx())+uint64(bounds.Dx()/2))/uint64(size.X))
	sy := bounds.Min.Y + int((uint64(y-s.bounds.Min.Y)*uint64(bounds.Dy())+uint64(bounds.Dy()/2))/uint64(size.Y))
	return baseimage.GrayAt(unwrapEncodedImage(s.source), sx, sy)
}

// At 返回采样后的蒙版像素颜色
// 入参: x 横坐标, y 纵坐标
// 返回: color.Color 像素颜色
func (s *resampledImageMask) At(x, y int) color.Color {
	if s.relaxed {
		return s.RGBA64At(x, y)
	}
	return s.GrayAt(x, y)
}

// BackingImage 返回共享只读蒙版，供图像缓存计算底层存储
// 返回: image.Image 共享只读蒙版
func (s *resampledImageMask) BackingImage() image.Image { return s.source }

// RGBA64At 返回采样后的十六位像素颜色，放宽模式下保留源蒙版灰阶与透明度
// 入参: x 横坐标, y 纵坐标
// 返回: color.RGBA64 像素颜色
func (s *resampledImageMask) RGBA64At(x, y int) color.RGBA64 {
	if s.relaxed {
		if !image.Pt(x, y).In(s.bounds) {
			return color.RGBA64{}
		}
		bounds, size := s.original, s.bounds.Size()
		sx := bounds.Min.X + int((uint64(x-s.bounds.Min.X)*uint64(bounds.Dx())+uint64(bounds.Dx()/2))/uint64(size.X))
		sy := bounds.Min.Y + int((uint64(y-s.bounds.Min.Y)*uint64(bounds.Dy())+uint64(bounds.Dy()/2))/uint64(size.Y))
		src := unwrapEncodedImage(s.source)
		if fast, ok := src.(image.RGBA64Image); ok {
			return fast.RGBA64At(sx, sy)
		}
		r, g, b, a := src.At(sx, sy).RGBA()
		return color.RGBA64{R: uint16(r), G: uint16(g), B: uint16(b), A: uint16(a)}
	}
	value := uint16(s.GrayAt(x, y).Y) * 257
	return color.RGBA64{R: value, G: value, B: value, A: 65535}
}

// ImageResource 按页面局部优先资源标识读取只读图片，PNG和JPEG保留原始编码并惰性解码
// 应先读取源页面以加载页面资源，返回EncodedImage时通过Image检查像素解码错误
// 入参: id 图片资源标识
// 返回: image.Image 图片资源, error 读取错误
func (r *Renderer) ImageResource(id string) (image.Image, error) {
	if r == nil || r.reader == nil {
		return nil, fmt.Errorf("image resource %q not found", id)
	}
	path, ok := r.reader.resolveResPathScoped(r.pageResources, id)
	if !ok {
		return nil, fmt.Errorf("image resource %q not found", id)
	}
	return r.cachedImageResource(path)
}

// imageObjectResourceWithPath 读取图像对象并返回实际选用的规范化包路径
// 入参: object 图像对象
// 返回: image.Image 图片资源, string 规范化资源路径, error 读取或解码错误
func (r *Renderer) imageObjectResourceWithPath(object ImageObject) (image.Image, string, error) {
	primary, fallback := object.ResourceID, object.Substitution
	if object.Substitution != "" && !sameResourceID(object.Substitution, object.ResourceID) && (r.printing || r.dpi >= 300) {
		primary, fallback = object.Substitution, object.ResourceID
	}
	hasFallback := fallback != "" && !sameResourceID(fallback, primary)
	read := func(id string) (image.Image, string, error) {
		var cleanPath string
		if r != nil && r.reader != nil {
			if resolved, ok := r.reader.resolveResPathScoped(r.pageResources, id); ok {
				cleanPath = cleanPackagePath(r.reader.ResPath(resolved))
			}
		}
		img, err := r.ImageResource(id)
		if err == nil && hasFallback {
			_, err = baseimage.PixelDataContext(r.pageContext, unwrapEncodedImage(img))
		}
		return img, cleanPath, err
	}
	img, path, err := read(primary)
	if err == nil || !hasFallback {
		return img, path, err
	}
	if r.pageContext != nil && r.pageContext.Err() != nil {
		return nil, "", r.pageContext.Err()
	}
	img, fallbackPath, fallbackErr := read(fallback)
	if fallbackErr != nil {
		return nil, "", fmt.Errorf("image resource %q: %w; fallback %q: %w", primary, err, fallback, fallbackErr)
	}
	return img, fallbackPath, nil
}

// imageObjectWithEffects 读取图像对象并按路径、蒙版和透明度去重缓存合成结果
// 入参: object 图像对象, alpha 对象透明度，可为空
// 返回: image.Image 合成后图像, imageEffectKey 去重键, bool 是否具有稳定去重键, error 读取或合成错误
func (r *Renderer) imageObjectWithEffects(object ImageObject, alpha *int) (image.Image, imageEffectKey, bool, error) {
	img, resPath, err := r.imageObjectResourceWithPath(object)
	if err != nil {
		return nil, imageEffectKey{}, false, err
	}
	effAlpha := uint8(255)
	if alpha != nil {
		effAlpha = uint8(clampColor(*alpha))
	}
	relaxMask := r.compatibility.RelaxImageMask
	transparentStamp := r.renderingStamp && r.compatibility.TransparentStampBackground
	if object.ImageMask == "" && effAlpha == 255 && !transparentStamp {
		return img, imageEffectKey{}, false, nil
	}
	var maskPath string
	if object.ImageMask != "" && r.reader != nil {
		if resolved, ok := r.reader.resolveResPathScoped(r.pageResources, object.ImageMask); ok {
			maskPath = cleanPackagePath(r.reader.ResPath(resolved))
		}
	}
	if resPath != "" && (object.ImageMask == "" || maskPath != "") && r.reader != nil {
		if key, ok := r.buildImageEffectKey(img, resPath, maskPath, effAlpha, relaxMask && object.ImageMask != "", transparentStamp); ok {
			cache := r.imageEffectCache()
			result, loadErr := cache.load(r.pageContext, key, func() (image.Image, int, error) {
				mask, maskErr := r.imageObjectMask(object, img)
				if maskErr != nil {
					return nil, 0, maskErr
				}
				applied, effectErr := imageWithEffectsCompat(r.pageContext, img, mask, alpha, relaxMask, transparentStamp)
				if effectErr != nil {
					return nil, 0, effectErr
				}
				return applied, baseimage.StorageCost(unwrapEncodedImage(applied), cache.limit), nil
			})
			if loadErr != nil {
				return nil, imageEffectKey{}, false, loadErr
			}
			return result, key, true, nil
		}
	}
	mask, err := r.imageObjectMask(object, img)
	if err != nil {
		return nil, imageEffectKey{}, false, err
	}
	applied, err := imageWithEffectsCompat(r.pageContext, img, mask, alpha, relaxMask, transparentStamp)
	if err != nil {
		return nil, imageEffectKey{}, false, err
	}
	return applied, imageEffectKey{}, false, nil
}

// buildImageEffectKey 生成不持有Reader指针的跨Fork共享效果图像缓存键，覆盖资源按内容摘要隔离
// 入参: img 原图, resPath 规范化图片路径, maskPath 规范化蒙版路径, alpha 透明度, relaxMask 是否放宽蒙版校验, transparentStamp 是否透明化印章白底
// 返回: imageEffectKey 去重键, bool 是否具备稳定缓存键
func (r *Renderer) buildImageEffectKey(img image.Image, resPath, maskPath string, alpha uint8, relaxMask, transparentStamp bool) (imageEffectKey, bool) {
	actualRes := r.reader.resolvePackagePath(resPath)
	actualMask := ""
	if maskPath != "" {
		actualMask = r.reader.resolvePackagePath(maskPath)
	}
	files := r.reader.currentFiles()
	resData, resOver := files[actualRes]
	var maskData []byte
	var maskOver bool
	if actualMask != "" {
		maskData, maskOver = files[actualMask]
	}
	aid := r.reader.effectiveArchiveID()
	key := imageEffectKey{
		resPath:          actualRes,
		maskPath:         actualMask,
		alpha:            alpha,
		ignorePathCase:   r.compatibility.IgnorePathCase,
		relaxMask:        relaxMask,
		transparentStamp: transparentStamp,
	}
	if !resOver && !maskOver {
		if aid == 0 {
			return imageEffectKey{}, false
		}
		key.archiveID = aid
		return key, true
	}
	if (!resOver || (actualMask != "" && !maskOver)) && aid == 0 {
		return imageEffectKey{}, false
	}
	if !resOver || (actualMask != "" && !maskOver) {
		key.archiveID = aid
	}
	key.hasOverride = true
	if resOver && !maskOver {
		if enc, ok := img.(*EncodedImage); ok && enc != nil && enc.inner != nil {
			key.overrideDigest, _ = enc.ContentMeta()
			return key, true
		}
		key.overrideDigest = sha256.Sum256(resData)
		return key, true
	}
	h := sha256.New()
	var lenBuf [8]byte
	if resOver {
		h.Write([]byte{1})
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(resData)))
		h.Write(lenBuf[:])
		h.Write(resData)
	} else {
		h.Write([]byte{0})
	}
	if maskOver {
		h.Write([]byte{1})
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(maskData)))
		h.Write(lenBuf[:])
		h.Write(maskData)
	} else {
		h.Write([]byte{0})
	}
	h.Sum(key.overrideDigest[:0])
	return key, true
}

// imageObjectMask 校验原图蒙版，替换图分辨率不同或启用蒙版兼容时按像素中心进行最近邻采样
// 入参: object 图片对象, target 实际绘制图像
// 返回: image.Image 蒙版图像，无蒙版时为nil, error 资源或蒙版错误
func (r *Renderer) imageObjectMask(object ImageObject, target image.Image) (image.Image, error) {
	if object.ImageMask == "" {
		return nil, nil
	}
	mask, err := r.ImageResource(object.ImageMask)
	if err != nil {
		return nil, err
	}
	size := target.Bounds().Size()
	if mask.Bounds().Size() == size {
		return mask, nil
	}
	if r.compatibility.RelaxImageMask {
		ctx := r.pageContext
		if ctx == nil {
			ctx = context.Background()
		}
		if size.X <= 0 || size.Y <= 0 {
			return nil, fmt.Errorf("image mask dimensions differ from source")
		}
		mask, err = baseimage.RawPixelDataContext(ctx, unwrapEncodedImage(mask))
		if err != nil {
			return nil, err
		}
		if mask.Bounds().Dx() <= 0 || mask.Bounds().Dy() <= 0 {
			return nil, fmt.Errorf("image mask dimensions differ from source")
		}
		return &resampledImageMask{source: mask, original: mask.Bounds(), bounds: image.Rectangle{Max: size}, relaxed: true}, ctx.Err()
	}
	if object.Substitution == "" {
		return nil, fmt.Errorf("image mask dimensions differ from source")
	}
	original, err := r.ImageResource(object.ResourceID)
	if err != nil {
		return nil, fmt.Errorf("cannot verify image mask dimensions: %w", err)
	}
	if mask.Bounds().Size() != original.Bounds().Size() {
		return nil, fmt.Errorf("image mask dimensions differ from source")
	}
	ctx := r.pageContext
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateImageMask(ctx, mask, original.Bounds().Size()); err != nil {
		return nil, err
	}
	mask, err = baseimage.RawPixelDataContext(ctx, unwrapEncodedImage(mask))
	if err != nil {
		return nil, err
	}
	return &resampledImageMask{source: mask, original: mask.Bounds(), bounds: image.Rectangle{Max: size}}, ctx.Err()
}

// Read 从串联的PNG IDAT块序列流式读取字节
// 入参: p 目标缓冲区
// 返回: int 已读取字节数, error 结束或读取错误
func (r *pngIDATReader) Read(p []byte) (int, error) {
	for r.idx < len(r.chunks) {
		chunk := r.chunks[r.idx]
		if r.off >= len(chunk) {
			r.idx++
			r.off = 0
			continue
		}
		n := copy(p, chunk[r.off:])
		r.off += n
		return n, nil
	}
	return 0, io.EOF
}

// pngDiv255 执行与gfxgo一致的精确除255四舍五入预乘运算
// 入参: v 通道值与不透明度的乘积[0..65025]
// 返回: byte 预乘后的8位通道值
func pngDiv255(v uint32) byte {
	t := v + 128
	return byte((t + (t >> 8)) >> 8)
}

// acquirePNGRowBuf 借用可容纳两个PNG扫描行(共2*(1+rowBytes)字节)的池化缓冲
// 入参: need 所需字节数
// 返回: *[]byte 池化切片指针，大尺寸直接分配
func acquirePNGRowBuf(need int) *[]byte {
	if need <= 256<<10 {
		if v := pngRowBufPool.Get(); v != nil {
			p := v.(*[]byte)
			if cap(*p) >= need {
				*p = (*p)[:need]
				return p
			}
			pngRowBufPool.Put(p)
		}
	}
	b := make([]byte, need)
	return &b
}

// releasePNGRowBuf 归还常规尺寸PNG扫描行缓冲至对象池
// 入参: p 扫描行切片指针
func releasePNGRowBuf(p *[]byte) {
	if p == nil || cap(*p) > 256<<10 {
		return
	}
	pngRowBufPool.Put(p)
}

// decodePNGToSurfacePooledContext 将标准8位非交错PNG直接流式解码至池化gfxgo.Surface，免除中间NRGBA拷贝
// 调用方用毕须调用返回Surface的Release方法归还像素缓冲
// 入参: ctx 取消Context, raw 原始PNG字节
// 返回: *gfxgo.Surface 池化预乘像素表面, error 解码、不支持快路或取消错误
func decodePNGToSurfacePooledContext(ctx context.Context, raw []byte) (*gfxgo.Surface, error) {
	return decodePNGToSurface(ctx, raw, true)
}

// decodePNGToSurfaceContext 将标准8位非交错PNG直接流式解码至独立gfxgo.Surface，免除中间NRGBA拷贝
// 入参: ctx 取消Context, raw 原始PNG字节
// 返回: *gfxgo.Surface 预乘像素表面, error 解码、不支持快路或取消错误
func decodePNGToSurfaceContext(ctx context.Context, raw []byte) (*gfxgo.Surface, error) {
	return decodePNGToSurface(ctx, raw, false)
}

// decodePNGToSurface 按RFC2083逐行解压、逆滤波并原地预乘写入gfxgo.Surface
// 入参: ctx 取消Context, raw 原始PNG字节, pooled 是否借用池化Surface
// 返回: *gfxgo.Surface 像素表面, error 解码或取消错误
func decodePNGToSurface(ctx context.Context, raw []byte, pooled bool) (*gfxgo.Surface, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(raw) < 33 || string(raw[:8]) != "\x89PNG\r\n\x1a\n" {
		return nil, errPNGFastPathUnsupported
	}
	pos := 8
	var w, h int
	var bitDepth, colorType byte
	var hasIHDR, hasPLTE, hasTRNS, hasIEND bool
	var plte []byte
	var trns []byte
	var idatStack [8][]byte
	idats := idatStack[:0]
	seenIDAT := false
	endedIDAT := false
	for pos+12 <= len(raw) {
		chunkLen := int(binary.BigEndian.Uint32(raw[pos : pos+4]))
		if chunkLen < 0 || pos+12+chunkLen > len(raw) {
			return nil, fmt.Errorf("invalid png chunk length")
		}
		tag := string(raw[pos+4 : pos+8])
		data := raw[pos+8 : pos+8+chunkLen]
		pos += 12 + chunkLen
		if !hasIHDR {
			if tag != "IHDR" || chunkLen != 13 {
				return nil, fmt.Errorf("missing png IHDR")
			}
			w = int(binary.BigEndian.Uint32(data[0:4]))
			h = int(binary.BigEndian.Uint32(data[4:8]))
			bitDepth = data[8]
			colorType = data[9]
			if w <= 0 || h <= 0 || bitDepth != 8 || data[10] != 0 || data[11] != 0 || data[12] != 0 {
				return nil, errPNGFastPathUnsupported
			}
			switch colorType {
			case 0, 2, 3, 4, 6:
			default:
				return nil, errPNGFastPathUnsupported
			}
			hasIHDR = true
			continue
		}
		if seenIDAT && tag != "IDAT" {
			endedIDAT = true
		}
		switch tag {
		case "PLTE":
			if chunkLen == 0 || chunkLen%3 != 0 || chunkLen > 768 {
				return nil, fmt.Errorf("invalid png PLTE")
			}
			plte = data
			hasPLTE = true
		case "tRNS":
			trns = data
			hasTRNS = true
		case "iCCP", "acTL":
			return nil, errPNGFastPathUnsupported
		case "IDAT":
			if endedIDAT {
				return nil, fmt.Errorf("non-contiguous png IDAT")
			}
			seenIDAT = true
			if chunkLen > 0 {
				idats = append(idats, data)
			}
		case "IEND":
			hasIEND = true
			pos = len(raw)
		default:
			if tag[0]&0x20 == 0 {
				return nil, errPNGFastPathUnsupported
			}
		}
	}
	if !hasIHDR || !hasIEND || len(idats) == 0 {
		return nil, errPNGFastPathUnsupported
	}
	if colorType == 3 && !hasPLTE {
		return nil, fmt.Errorf("missing png PLTE")
	}
	var palPremul [256][4]byte
	palCount := 0
	palAllOpaque := true
	if colorType == 3 {
		palCount = len(plte) / 3
		if hasTRNS && len(trns) > palCount {
			return nil, fmt.Errorf("invalid png tRNS")
		}
		for i := range palCount {
			r, g, b := plte[i*3], plte[i*3+1], plte[i*3+2]
			a := byte(255)
			if hasTRNS && i < len(trns) {
				a = trns[i]
			}
			if a == 255 {
				palPremul[i] = [4]byte{r, g, b, 255}
			} else if a == 0 {
				palAllOpaque = false
				palPremul[i] = [4]byte{0, 0, 0, 0}
			} else {
				palAllOpaque = false
				ua := uint32(a)
				palPremul[i] = [4]byte{pngDiv255(uint32(r) * ua), pngDiv255(uint32(g) * ua), pngDiv255(uint32(b) * ua), a}
			}
		}
	}
	var trnsGray byte
	var trnsR, trnsG, trnsB byte
	if hasTRNS {
		switch colorType {
		case 0:
			if len(trns) != 2 {
				return nil, fmt.Errorf("invalid png gray tRNS")
			}
			v := binary.BigEndian.Uint16(trns)
			if v > 255 {
				hasTRNS = false
			} else {
				trnsGray = byte(v)
			}
		case 2:
			if len(trns) != 6 {
				return nil, fmt.Errorf("invalid png rgb tRNS")
			}
			r16 := binary.BigEndian.Uint16(trns[0:2])
			g16 := binary.BigEndian.Uint16(trns[2:4])
			b16 := binary.BigEndian.Uint16(trns[4:6])
			if r16 > 255 || g16 > 255 || b16 > 255 {
				hasTRNS = false
			} else {
				trnsR, trnsG, trnsB = byte(r16), byte(g16), byte(b16)
			}
		case 4, 6:
			return nil, errPNGFastPathUnsupported
		}
	}
	bpp := 1
	switch colorType {
	case 2:
		bpp = 3
	case 4:
		bpp = 2
	case 6:
		bpp = 4
	}
	rowBytes := w * bpp
	if rowBytes/bpp != w || uint64(w) > (1<<30)/4/uint64(h) {
		return nil, errPNGFastPathUnsupported
	}
	idatReader := pngIDATReader{chunks: idats}
	zr, zErr := gfxgo.AcquireZlibReader(&idatReader)
	if zErr != nil {
		return nil, zErr
	}
	putZlib := func() {
		if zr != nil {
			gfxgo.ReleaseZlibReader(zr)
			zr = nil
		}
	}
	format := gfxgo.PixelRGBA8Premul
	if colorType == 0 && !hasTRNS {
		format = gfxgo.PixelGray8
	}
	var surf *gfxgo.Surface
	var sErr error
	if pooled {
		surf, sErr = gfxgo.AcquireSurface(w, h, format, gfxgo.SRGB())
	} else {
		surf, sErr = gfxgo.NewSurface(w, h, format, gfxgo.SRGB())
	}
	if sErr != nil {
		_ = zr.Close()
		putZlib()
		return nil, sErr
	}
	strideRow := 1 + rowBytes
	rowBufPtr := acquirePNGRowBuf(strideRow * 2)
	defer releasePNGRowBuf(rowBufPtr)
	rowPair := *rowBufPtr
	cur := rowPair[:strideRow]
	prev := rowPair[strideRow : strideRow*2]
	allOpaque := true
	for y := range h {
		if y&31 == 0 {
			if err := ctx.Err(); err != nil {
				surf.Release()
				_ = zr.Close()
				putZlib()
				return nil, err
			}
		}
		if _, err := io.ReadFull(zr, cur); err != nil {
			surf.Release()
			putZlib()
			return nil, err
		}
		ft := cur[0]
		if ft > 4 {
			surf.Release()
			_ = zr.Close()
			putZlib()
			return nil, fmt.Errorf("invalid png filter %d", ft)
		}
		row := cur[1:]
		var pRow []byte
		if y > 0 {
			pRow = prev[1:]
		}
		gfxgo.UnfilterPNGRow(ft, row, pRow, bpp)
		if format == gfxgo.PixelGray8 {
			copy(surf.Data[y*surf.Stride:y*surf.Stride+w], row)
			cur, prev = prev, cur
			continue
		}
		dst := surf.Data[y*surf.Stride : y*surf.Stride+w*4]
		switch colorType {
		case 6:
			rowOpaque := true
			for i := 3; i < rowBytes; i += 4 {
				if row[i] != 255 {
					rowOpaque = false
					break
				}
			}
			if rowOpaque {
				copy(dst, row)
			} else {
				allOpaque = false
				for i := 0; i < rowBytes; i += 4 {
					a := row[i+3]
					if a == 255 {
						dst[i], dst[i+1], dst[i+2], dst[i+3] = row[i], row[i+1], row[i+2], 255
					} else if a == 0 {
						dst[i], dst[i+1], dst[i+2], dst[i+3] = 0, 0, 0, 0
					} else {
						ua := uint32(a)
						dst[i] = pngDiv255(uint32(row[i]) * ua)
						dst[i+1] = pngDiv255(uint32(row[i+1]) * ua)
						dst[i+2] = pngDiv255(uint32(row[i+2]) * ua)
						dst[i+3] = a
					}
				}
			}
		case 2:
			if !hasTRNS {
				for x := range w {
					si, di := x*3, x*4
					dst[di], dst[di+1], dst[di+2], dst[di+3] = row[si], row[si+1], row[si+2], 255
				}
			} else {
				for x := range w {
					si, di := x*3, x*4
					r, g, b := row[si], row[si+1], row[si+2]
					if r == trnsR && g == trnsG && b == trnsB {
						allOpaque = false
						dst[di], dst[di+1], dst[di+2], dst[di+3] = 0, 0, 0, 0
					} else {
						dst[di], dst[di+1], dst[di+2], dst[di+3] = r, g, b, 255
					}
				}
			}
		case 0:
			if !hasTRNS {
				for x := range w {
					v := row[x]
					di := x * 4
					dst[di], dst[di+1], dst[di+2], dst[di+3] = v, v, v, 255
				}
			} else {
				for x := range w {
					v := row[x]
					di := x * 4
					if v == trnsGray {
						allOpaque = false
						dst[di], dst[di+1], dst[di+2], dst[di+3] = 0, 0, 0, 0
					} else {
						dst[di], dst[di+1], dst[di+2], dst[di+3] = v, v, v, 255
					}
				}
			}
		case 4:
			for x := range w {
				si, di := x*2, x*4
				v, a := row[si], row[si+1]
				if a == 255 {
					dst[di], dst[di+1], dst[di+2], dst[di+3] = v, v, v, 255
				} else if a == 0 {
					allOpaque = false
					dst[di], dst[di+1], dst[di+2], dst[di+3] = 0, 0, 0, 0
				} else {
					allOpaque = false
					p := pngDiv255(uint32(v) * uint32(a))
					dst[di], dst[di+1], dst[di+2], dst[di+3] = p, p, p, a
				}
			}
		case 3:
			if !palAllOpaque {
				allOpaque = false
			}
			for x := range w {
				idx := int(row[x])
				if idx >= palCount {
					surf.Release()
					putZlib()
					return nil, fmt.Errorf("png palette index %d out of range", idx)
				}
				c := palPremul[idx]
				di := x * 4
				dst[di], dst[di+1], dst[di+2], dst[di+3] = c[0], c[1], c[2], c[3]
			}
		}
		cur, prev = prev, cur
	}
	var trailing [1]byte
	if n, err := zr.Read(trailing[:]); err != io.EOF || n != 0 {
		surf.Release()
		putZlib()
		if err == nil {
			return nil, fmt.Errorf("unexpected trailing png data")
		}
		return nil, err
	}
	if err := zr.Close(); err != nil {
		surf.Release()
		putZlib()
		return nil, err
	}
	putZlib()
	surf.Opaque = allOpaque
	return surf, nil
}

// cachedImageResource 复用原始图片资源，批导出单页独享图避免污染共享图像缓存
// 入参: resPath 图片资源路径
// 返回: image.Image 图片对象, error 读取错误
func (r *Renderer) cachedImageResource(resPath string) (image.Image, error) {
	if r.pageContext != nil {
		if err := r.pageContext.Err(); err != nil {
			return nil, err
		}
	}
	resPath = cleanPackagePath(r.reader.ResPath(resPath))
	if batchRasterExportFromContext(r.pageContext) && !r.renderingTemplate {
		if img, ok := r.imageCache.get(resPath); ok {
			return img, nil
		}
		if !r.gfxSurfaceCache().isSeen(resPath) {
			return r.readImageResource(resPath)
		}
	}
	return r.imageCache.load(r.pageContext, resPath, func() (image.Image, int, error) {
		img, err := r.readImageResource(resPath)
		if err != nil {
			return nil, 0, err
		}
		return img, baseimage.StorageCost(unwrapEncodedImage(img), r.imageCache.limit), nil
	})
}

// readImageResource 按页面上下文读取图片，借用已加载的只读编码
// 入参: resPath 图片资源路径
// 返回: image.Image 图片对象, error 读取或解码错误
func (r *Renderer) readImageResource(resPath string) (image.Image, error) {
	ctx := r.pageContext
	if ctx == nil {
		ctx = context.Background()
	}
	data, err := r.reader.readFileViewContext(ctx, resPath)
	if err != nil {
		return nil, err
	}
	img, _, err := baseimage.DecodeContext(ctx, data)
	return wrapEncodedImage(img), err
}

// Images 列出文档、页面和模板声明的图片资源，不解码图片像素
// 包含未使用及重复引用的资源声明，同一资源标识与路径组合只返回一次，不加载注解或签名
// 入参: ctx 取消上下文
// 返回: []ImageInfo 图片资源, error 读取或取消错误
func (r *Reader) Images(ctx context.Context) ([]ImageInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.imageCatalog != nil {
		return slices.Clone(r.imageCatalog), nil
	}
	doc, err := r.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	parsedDoc := make(map[string][]ImageInfo)
	docMediaTypes := make(map[string]map[string]string)
	docEffectiveFile := make(map[string]string)
	for _, rawName := range append(slices.Clone(doc.CommonData.PublicRes), doc.CommonData.DocumentRes...) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := cleanPackagePath(r.ResPath(rawName))
		if name == "" || name == "." {
			continue
		}
		if _, loaded := parsedDoc[name]; !loaded {
			fileItems, mediaTypes, err := r.parseImageResFileContext(ctx, name)
			if err != nil {
				return nil, err
			}
			parsedDoc[name] = fileItems
			docMediaTypes[name] = mediaTypes
		}
		for key, mediaType := range docMediaTypes[name] {
			if isImageMediaType(mediaType) {
				docEffectiveFile[key] = name
			} else {
				delete(docEffectiveFile, key)
			}
		}
	}
	seen := make(map[string]bool)
	emitted := make(map[imageDedupKey]bool)
	items := make([]ImageInfo, 0)
	for _, rawName := range append(slices.Clone(doc.CommonData.DocumentRes), doc.CommonData.PublicRes...) {
		name := cleanPackagePath(r.ResPath(rawName))
		if name == "" || name == "." || seen[name] {
			continue
		}
		seen[name] = true
		for _, item := range parsedDoc[name] {
			key := imageResourceKey(item.ID)
			if docEffectiveFile[key] != name {
				continue
			}
			dedup := imageDedupKey{id: key, location: item.Location}
			if !emitted[dedup] {
				emitted[dedup] = true
				items = append(items, item)
			}
		}
	}
	pages := slices.Clone(doc.Pages.Page)
	for _, template := range doc.CommonData.TemplatePage {
		pages = append(pages, Page{BaseLoc: template.BaseLoc})
	}
	pageResources := make([]string, 0)
	for _, page := range pages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		header, err := r.readPageHeaderContext(ctx, page)
		if err != nil {
			return nil, err
		}
		for _, name := range header.PageRes {
			pageResources = append(pageResources, cleanPackagePath(resolveResourcePath(r.ResPath(page.BaseLoc), "", name)))
		}
	}
	for _, name := range pageResources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if name == "" || name == "." || seen[name] {
			continue
		}
		seen[name] = true
		fileItems, _, err := r.parseImageResFileContext(ctx, name)
		if err != nil {
			return nil, err
		}
		for _, item := range fileItems {
			key := imageResourceKey(item.ID)
			dedup := imageDedupKey{id: key, location: item.Location}
			if !emitted[dedup] {
				emitted[dedup] = true
				items = append(items, item)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.imageCatalog = items
	return slices.Clone(items), nil
}

// Image 查找指定图片，复用媒体索引或图片清单，尚未建立索引时读取资源声明
// 入参: ctx 取消上下文, id 图片资源标识
// 返回: ImageInfo 图片资源, error 读取或取消错误
func (r *Reader) Image(ctx context.Context, id string) (ImageInfo, error) {
	if err := ctx.Err(); err != nil {
		return ImageInfo{}, err
	}
	name, _ := r.resourceFileByKind("MultiMedia", id)
	if name != "" {
		if r.resourcesRead[name] {
			media, ok := r.docMedias.get(id)
			if !ok {
				media, ok = resourceValue(r.mediaCache, id)
			}
			if ok && isImageMediaType(media.Type) && media.MediaFile != "" {
				location := r.ResPath(media.MediaFile)
				return ImageInfo{ID: id, Name: path.Base(location), Format: media.Format, Location: location}, nil
			}
		} else {
			data, err := r.readFileViewContext(ctx, name)
			if err != nil {
				return ImageInfo{}, err
			}
			var res Res
			decoder := xml.NewDecoder(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx})
			if err := decoder.Decode(&res); err != nil {
				return ImageInfo{}, err
			}
			for _, media := range res.MultiMedias.MultiMedia {
				if err := ctx.Err(); err != nil {
					return ImageInfo{}, err
				}
				if imageResourceKey(media.ID) == imageResourceKey(id) && isImageMediaType(media.Type) && media.MediaFile != "" {
					location := resolveResourcePath(name, res.BaseLoc, media.MediaFile)
					return ImageInfo{ID: id, Name: path.Base(location), Format: media.Format, Location: location}, nil
				}
			}
		}
	}
	items := r.imageCatalog
	if items == nil {
		var err error
		items, err = r.Images(ctx)
		if err != nil {
			return ImageInfo{}, err
		}
	}
	key := imageResourceKey(id)
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return ImageInfo{}, err
		}
		if imageResourceKey(item.ID) == key {
			return item, nil
		}
	}
	return ImageInfo{}, fmt.Errorf("image resource %q not found", id)
}

// OpenImage 打开原始图片资源流，不解码、不重采样或重新压缩
// 加密文档返回解密后的资源，调用方负责关闭并完整读取以校验ZIP数据
// 入参: ctx 取消上下文, id 图片资源标识
// 返回: io.ReadCloser 原始图片流, error 读取错误
func (r *Reader) OpenImage(ctx context.Context, id string) (io.ReadCloser, error) {
	item, err := r.Image(ctx, id)
	if err != nil {
		return nil, err
	}
	input, err := r.openFile(item.Location)
	if err != nil {
		return nil, err
	}
	return imageInput{ReadCloser: input, ctx: ctx}, nil
}

// ImageAt 按页面或模板局部PageRes优先查找指定图片资源，避免被文档级重名标识遮蔽
// 入参: ctx 取消Context，nil使用后台Context, page 零基页面索引, target 目标对象路径, id 图片资源标识
// 返回: ImageInfo 图片资源, error 路径、资源或取消错误
func (r *Reader) ImageAt(ctx context.Context, page int, target ObjectPath, id string) (ImageInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ImageInfo{}, err
	}
	var local []*parsedRes
	if target.Template != "" {
		tpl, err := editorTemplateDefinitionContext(ctx, r, target.Template)
		if err != nil {
			return ImageInfo{}, err
		}
		header, err := r.readPageHeaderContext(ctx, Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc})
		if err != nil {
			return ImageInfo{}, err
		}
		if len(target.Children) > 0 && len(header.Template) != 0 {
			chain, err := r.resolveTemplateMemberChainContext(ctx, tpl.ID, target.Children[0])
			if err != nil {
				return ImageInfo{}, err
			}
			for i, item := range chain {
				itemHeader := header
				if i > 0 {
					itemHeader, err = r.readPageHeaderContext(ctx, Page{ID: item.ID, BaseLoc: item.BaseLoc})
					if err != nil {
						return ImageInfo{}, err
					}
				}
				if len(itemHeader.PageRes) == 0 {
					continue
				}
				itemPath := r.resolvePackagePath(r.ResPath(item.BaseLoc))
				resList, err := r.collectPageResourcesContext(ctx, itemPath, &itemHeader)
				if err != nil {
					return ImageInfo{}, err
				}
				local = append(local, resList...)
			}
		} else if len(header.PageRes) != 0 {
			tplPath := r.resolvePackagePath(r.ResPath(tpl.BaseLoc))
			local, err = r.collectPageResourcesContext(ctx, tplPath, &header)
			if err != nil {
				return ImageInfo{}, err
			}
		}
	} else if page >= 0 {
		doc, err := r.docStructureContext(ctx)
		if err != nil {
			return ImageInfo{}, err
		}
		if page >= len(doc.Pages.Page) {
			return ImageInfo{}, fmt.Errorf("page index %d out of range", page)
		}
		ref := doc.Pages.Page[page]
		header, err := r.readPageHeaderContext(ctx, ref)
		if err != nil {
			return ImageInfo{}, err
		}
		if len(header.PageRes) != 0 {
			pagePath := r.resolvePackagePath(r.ResPath(ref.BaseLoc))
			local, err = r.collectPageResourcesContext(ctx, pagePath, &header)
			if err != nil {
				return ImageInfo{}, err
			}
		}
	}
	for i := len(local) - 1; i >= 0; i-- {
		parsed := local[i]
		if parsed == nil {
			continue
		}
		if media, ok := parsed.medias.get(id); ok {
			if !isImageMediaType(media.Type) {
				return ImageInfo{}, fmt.Errorf("image resource %q not found", id)
			}
			if rel, ok := parsed.resPaths.get(id); ok && rel != "" {
				location := r.resolvePackagePath(r.ResPath(rel))
				return ImageInfo{ID: id, Name: path.Base(location), Format: media.Format, Location: location}, nil
			}
			return ImageInfo{}, fmt.Errorf("image resource %q not found", id)
		}
	}
	return r.Image(ctx, id)
}

// OpenImageAt 按页面或模板局部PageRes优先打开原始图片资源流，不解码、不重采样或重新压缩
// 入参: ctx 取消Context，nil使用后台Context, page 零基页面索引, target 目标对象路径, id 图片资源标识
// 返回: io.ReadCloser 原始图片流, error 读取或取消错误
func (r *Reader) OpenImageAt(ctx context.Context, page int, target ObjectPath, id string) (io.ReadCloser, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	item, err := r.ImageAt(ctx, page, target, id)
	if err != nil {
		return nil, err
	}
	input, err := r.openFile(item.Location)
	if err != nil {
		return nil, err
	}
	return imageInput{ReadCloser: input, ctx: ctx}, nil
}

// WriteImagesZIP 将原始图片逐个写入ZIP，不改变图片编码，文件序号避免同名覆盖
// 入参: ctx 取消上下文, writer 输出流, ids 资源标识，省略则导出全部
// 返回: error 读取、写出或取消错误
func (r *Reader) WriteImagesZIP(ctx context.Context, writer io.Writer, ids ...string) error {
	catalog, err := r.Images(ctx)
	if err != nil {
		return err
	}
	var items []ImageInfo
	if len(ids) == 0 {
		items = catalog
	} else {
		seen := make(map[string]bool, len(ids))
		for _, id := range ids {
			key := imageResourceKey(id)
			if seen[key] {
				continue
			}
			seen[key] = true
			matched := false
			for _, item := range catalog {
				if err := ctx.Err(); err != nil {
					return err
				}
				if imageResourceKey(item.ID) == key {
					items = append(items, item)
					matched = true
				}
			}
			if !matched {
				return fmt.Errorf("image resource %q not found", id)
			}
		}
	}
	archive := zip.NewWriter(imageOutput{ctx, writer})
	for i, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := strings.Map(func(c rune) rune {
			if c < 32 || strings.ContainsRune(`<>:"/\|?*`, c) {
				return '_'
			}
			return c
		}, item.Name)
		header := &zip.FileHeader{Name: fmt.Sprintf("%04d-%s", i+1, name), Method: zip.Store}
		output, err := archive.CreateHeader(header)
		if err != nil {
			return err
		}
		input, err := r.openFile(item.Location)
		if err != nil {
			return err
		}
		_, err = io.Copy(imageOutput{ctx, output}, input)
		closeErr := input.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return archive.Close()
}

// parseImageResFileContext 解析单个资源文件内的图片声明并校验同一文件内的标识冲突
// 入参: ctx 取消上下文, name 规范化资源XML包内路径
// 返回: []ImageInfo 图片列表, map[string]string 多媒体类型映射, error 读取、冲突或取消错误
func (r *Reader) parseImageResFileContext(ctx context.Context, name string) ([]ImageInfo, map[string]string, error) {
	data, err := r.readFileViewContext(ctx, name)
	if err != nil {
		return nil, nil, err
	}
	var res Res
	decoder := xml.NewDecoder(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx})
	if err := decoder.Decode(&res); err != nil {
		return nil, nil, err
	}
	scoped := make(map[string]ImageInfo)
	mediaTypes := make(map[string]string)
	items := make([]ImageInfo, 0, len(res.MultiMedias.MultiMedia))
	for _, media := range res.MultiMedias.MultiMedia {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		key := imageResourceKey(media.ID)
		normType := strings.TrimSpace(media.Type)
		if isImageMediaType(normType) {
			normType = "Image"
		}
		if prevType, exists := mediaTypes[key]; exists && prevType != normType {
			return nil, nil, fmt.Errorf("conflicting image resource %q", media.ID)
		}
		if !isImageMediaType(media.Type) {
			if key != "" {
				mediaTypes[key] = normType
			}
			continue
		}
		location := cleanPackagePath(resolveResourcePath(name, res.BaseLoc, media.MediaFile))
		if media.ID == "" || location == "" || location == "." {
			return nil, nil, fmt.Errorf("invalid image resource")
		}
		item := ImageInfo{ID: media.ID, Name: path.Base(location), Format: media.Format, Location: location}
		if prev, exists := scoped[key]; exists {
			if prev.Name != item.Name || prev.Format != item.Format || prev.Location != item.Location {
				return nil, nil, fmt.Errorf("conflicting image resource %q", item.ID)
			}
			continue
		}
		mediaTypes[key] = normType
		scoped[key] = item
		items = append(items, item)
	}
	return items, mediaTypes, ctx.Err()
}

// Write 检查取消状态后写出原始数据
// 入参: data 数据块
// 返回: int 写入字节数, error 写入或取消错误
func (w imageOutput) Write(data []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.writer.Write(data)
}

// Read 检查取消状态后读取原始数据
// 入参: data 数据缓冲区
// 返回: int 读取字节数, error 读取或取消错误
func (r imageInput) Read(data []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.ReadCloser.Read(data)
}
