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
	"encoding/binary"
	"image"
	"image/color"
	"sync/atomic"
)

// div255Mul16 为16位通道除以255的40位定点乘法魔数，在[0, 65535*255+254]内与整数除法精确等价
const div255Mul16 = 4311810306

// div255Mul8 为8位通道除以255的23位定点乘法魔数，在[0, 65279]内与整数除法精确等价
const div255Mul8 = 0x8081

// unmultiplyWhiteMul 预建256项白底反预乘定点数乘法右移表，与整数除法逐bit等价
var unmultiplyWhiteMul [256]uint32

// init 预计算白底反预乘20位定点乘法系数表
func init() {
	for a := 1; a <= 254; a++ {
		unmultiplyWhiteMul[a] = (uint32(255)<<20 + uint32(a) - 1) / uint32(a)
	}
}

// ycbcrToRGBExact 按与标准库color.YCbCrToRGB逐bit等价的整数公式转换YCbCr像素
// 入参: y 亮度, cb 蓝色色度, cr 红色色度
// 返回: uint8 红色, uint8 绿色, uint8 蓝色
func ycbcrToRGBExact(y, cb, cr uint8) (uint8, uint8, uint8) {
	yy1 := int32(y) * 0x10101
	cb1 := int32(cb) - 128
	cr1 := int32(cr) - 128
	r := yy1 + 91881*cr1
	if uint32(r)&0xff000000 == 0 {
		r >>= 16
	} else {
		r = ^(r >> 31)
	}
	g := yy1 - 22554*cb1 - 46802*cr1
	if uint32(g)&0xff000000 == 0 {
		g >>= 16
	} else {
		g = ^(g >> 31)
	}
	b := yy1 + 116130*cb1
	if uint32(b)&0xff000000 == 0 {
		b >>= 16
	} else {
		b = ^(b >> 31)
	}
	return uint8(r), uint8(g), uint8(b)
}

// IsFullyOpaque 判断图像全部像素是否均为完全不透明
// 入参: ctx 取消上下文，可为空, img 图像对象
// 返回: bool 是否全图不透明, error 取消错误
func IsFullyOpaque(ctx context.Context, img image.Image) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if img == nil {
		return false, nil
	}
	if isOpaqueImage(img) {
		return true, nil
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return false, nil
	}
	switch src := img.(type) {
	case *image.NRGBA:
		return scanOpaque4(ctx, src.Pix, src.Stride, w, h)
	case *image.RGBA:
		return scanOpaque4(ctx, src.Pix, src.Stride, w, h)
	case *image.NRGBA64:
		return scanOpaque8(ctx, src.Pix, src.Stride, w, h)
	case *image.RGBA64:
		return scanOpaque8(ctx, src.Pix, src.Stride, w, h)
	case *image.Alpha:
		return scanOpaque1(ctx, src.Pix, src.Stride, w, h)
	case *image.Alpha16:
		return scanOpaque2(ctx, src.Pix, src.Stride, w, h)
	case *image.Paletted:
		return scanPalettedOpaque(ctx, src, w, h)
	}
	hasCancel := ctx.Done() != nil
	fast, isRGBA64 := img.(image.RGBA64Image)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		if hasCancel {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			var a uint32
			if isRGBA64 {
				a = uint32(fast.RGBA64At(x, y).A)
			} else {
				_, _, _, a = img.At(x, y).RGBA()
			}
			if a < 65535 {
				return false, nil
			}
		}
	}
	return true, ctx.Err()
}

// scanOpaque4 使用SWAR与多核条带扫描四字节切片判断是否全部不透明
// 入参: ctx 取消上下文, pix 像素缓冲, stride 行步长, w 宽度, h 高度
// 返回: bool 是否全图不透明, error 取消错误
func scanOpaque4(ctx context.Context, pix []byte, stride, w, h int) (bool, error) {
	rowBytes := w * 4
	if stride < rowBytes || len(pix) < (h-1)*stride+rowBytes {
		return false, ctx.Err()
	}
	hasCancel := ctx.Done() != nil
	var notOpaque atomic.Bool
	const alphaMask64 = uint64(0xFF000000FF000000)
	err := parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
		for y := y0; y < y1; y++ {
			if notOpaque.Load() {
				return nil
			}
			if hasCancel && (y&31) == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			row := pix[y*stride : y*stride+rowBytes]
			i := 0
			for ; i+32 <= rowBytes; i += 32 {
				w0 := binary.LittleEndian.Uint64(row[i:])
				w1 := binary.LittleEndian.Uint64(row[i+8:])
				w2 := binary.LittleEndian.Uint64(row[i+16:])
				w3 := binary.LittleEndian.Uint64(row[i+24:])
				if (w0 & w1 & w2 & w3 & alphaMask64) != alphaMask64 {
					notOpaque.Store(true)
					return nil
				}
			}
			for ; i+8 <= rowBytes; i += 8 {
				if (binary.LittleEndian.Uint64(row[i:]) & alphaMask64) != alphaMask64 {
					notOpaque.Store(true)
					return nil
				}
			}
			for i += 3; i < rowBytes; i += 4 {
				if row[i] != 255 {
					notOpaque.Store(true)
					return nil
				}
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return !notOpaque.Load(), ctx.Err()
}

// scanOpaque8 使用SWAR与多核条带扫描八字节十六位切片判断是否全部不透明
// 入参: ctx 取消上下文, pix 像素缓冲, stride 行步长, w 宽度, h 高度
// 返回: bool 是否全图不透明, error 取消错误
func scanOpaque8(ctx context.Context, pix []byte, stride, w, h int) (bool, error) {
	rowBytes := w * 8
	if stride < rowBytes || len(pix) < (h-1)*stride+rowBytes {
		return false, ctx.Err()
	}
	hasCancel := ctx.Done() != nil
	var notOpaque atomic.Bool
	const alphaMask16 = uint64(0xFFFF000000000000)
	err := parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
		for y := y0; y < y1; y++ {
			if notOpaque.Load() {
				return nil
			}
			if hasCancel && (y&31) == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			row := pix[y*stride : y*stride+rowBytes]
			i := 0
			for ; i+32 <= rowBytes; i += 32 {
				w0 := binary.LittleEndian.Uint64(row[i:])
				w1 := binary.LittleEndian.Uint64(row[i+8:])
				w2 := binary.LittleEndian.Uint64(row[i+16:])
				w3 := binary.LittleEndian.Uint64(row[i+24:])
				if (w0 & w1 & w2 & w3 & alphaMask16) != alphaMask16 {
					notOpaque.Store(true)
					return nil
				}
			}
			for ; i < rowBytes; i += 8 {
				if row[i+6] != 255 || row[i+7] != 255 {
					notOpaque.Store(true)
					return nil
				}
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return !notOpaque.Load(), ctx.Err()
}

// scanOpaque1 使用SWAR与多核条带扫描单通道Alpha切片判断是否全部不透明
// 入参: ctx 取消上下文, pix 像素缓冲, stride 行步长, w 宽度, h 高度
// 返回: bool 是否全图不透明, error 取消错误
func scanOpaque1(ctx context.Context, pix []byte, stride, w, h int) (bool, error) {
	if stride < w || len(pix) < (h-1)*stride+w {
		return false, ctx.Err()
	}
	hasCancel := ctx.Done() != nil
	var notOpaque atomic.Bool
	const allOnes = ^uint64(0)
	err := parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
		for y := y0; y < y1; y++ {
			if notOpaque.Load() {
				return nil
			}
			if hasCancel && (y&31) == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			row := pix[y*stride : y*stride+w]
			x := 0
			for ; x+32 <= w; x += 32 {
				w0 := binary.LittleEndian.Uint64(row[x:])
				w1 := binary.LittleEndian.Uint64(row[x+8:])
				w2 := binary.LittleEndian.Uint64(row[x+16:])
				w3 := binary.LittleEndian.Uint64(row[x+24:])
				if (w0 & w1 & w2 & w3) != allOnes {
					notOpaque.Store(true)
					return nil
				}
			}
			for ; x+8 <= w; x += 8 {
				if binary.LittleEndian.Uint64(row[x:]) != allOnes {
					notOpaque.Store(true)
					return nil
				}
			}
			for ; x < w; x++ {
				if row[x] != 255 {
					notOpaque.Store(true)
					return nil
				}
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return !notOpaque.Load(), ctx.Err()
}

// scanOpaque2 使用SWAR与多核条带扫描十六位单通道Alpha切片判断是否全部不透明
// 入参: ctx 取消上下文, pix 像素缓冲, stride 行步长, w 宽度, h 高度
// 返回: bool 是否全图不透明, error 取消错误
func scanOpaque2(ctx context.Context, pix []byte, stride, w, h int) (bool, error) {
	rowBytes := w * 2
	if stride < rowBytes || len(pix) < (h-1)*stride+rowBytes {
		return false, ctx.Err()
	}
	hasCancel := ctx.Done() != nil
	var notOpaque atomic.Bool
	const allOnes = ^uint64(0)
	err := parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
		for y := y0; y < y1; y++ {
			if notOpaque.Load() {
				return nil
			}
			if hasCancel && (y&31) == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			row := pix[y*stride : y*stride+rowBytes]
			i := 0
			for ; i+8 <= rowBytes; i += 8 {
				if binary.LittleEndian.Uint64(row[i:]) != allOnes {
					notOpaque.Store(true)
					return nil
				}
			}
			for ; i < rowBytes; i += 2 {
				if row[i] != 255 || row[i+1] != 255 {
					notOpaque.Store(true)
					return nil
				}
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return !notOpaque.Load(), ctx.Err()
}

// scanPalettedOpaque 通过调色板与索引字节判断调色板图像是否全部不透明
// 入参: ctx 取消上下文, src 调色板图像, w 宽度, h 高度
// 返回: bool 是否全图不透明, error 取消错误
func scanPalettedOpaque(ctx context.Context, src *image.Paletted, w, h int) (bool, error) {
	if len(src.Palette) == 0 || src.Stride < w || len(src.Pix) < (h-1)*src.Stride+w {
		return false, ctx.Err()
	}
	var transparentIdx [256]bool
	hasTransparent := false
	for i := 0; i < len(src.Palette) && i < 256; i++ {
		_, _, _, a := src.Palette[i].RGBA()
		if a < 65535 {
			transparentIdx[i] = true
			hasTransparent = true
		}
	}
	if !hasTransparent {
		return true, nil
	}
	hasCancel := ctx.Done() != nil
	for y := 0; y < h; y++ {
		if hasCancel {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		row := src.Pix[y*src.Stride : y*src.Stride+w]
		for x := 0; x < w; x++ {
			if transparentIdx[row[x]] {
				return false, nil
			}
		}
	}
	return true, ctx.Err()
}

// ApplyStampCompatibility 按非标准兼容选项单遍处理印章白色背景透明化及整体不透明度缩放
// 仅对全图完全不透明图像执行白底反预乘，保留原透明印章色彩并在无需改动时零拷贝返回
// 入参: ctx 取消上下文，可为空, src 印章图像, transparentWhite 是否将白色背景转为透明, alpha 目标不透明度字节
// 返回: image.Image 处理后图像, error 解码或取消错误
func ApplyStampCompatibility(ctx context.Context, src image.Image, transparentWhite bool, alpha uint8) (image.Image, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if src == nil || (!transparentWhite && alpha == 255) {
		return src, nil
	}
	pixels, err := PixelDataContext(ctx, src)
	if err != nil {
		return nil, err
	}
	bounds := pixels.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return src, nil
	}
	unmultiply := false
	if transparentWhite {
		opaque, opaqueErr := IsFullyOpaque(ctx, pixels)
		if opaqueErr != nil {
			return nil, opaqueErr
		}
		unmultiply = opaque
	}
	if !unmultiply && alpha == 255 {
		return src, nil
	}
	hasCancel := ctx.Done() != nil
	if !unmultiply && HighPrecision(pixels) {
		out := image.NewNRGBA64(bounds)
		aFactor64 := uint64(alpha)
		err := parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			for y := y0; y < y1; y++ {
				if hasCancel && (y&15) == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				sy := bounds.Min.Y + y
				for x := 0; x < w; x++ {
					c := NRGBA64At(pixels, bounds.Min.X+x, sy)
					c.A = uint16(((uint64(c.A)*aFactor64 + 127) * div255Mul16) >> 40)
					out.SetNRGBA64(bounds.Min.X+x, sy, c)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		return out, ctx.Err()
	}
	out := image.NewNRGBA(bounds)
	scaleAlpha := alpha < 255
	aFactor := uint32(alpha)
	var alphaLUT [256]uint8
	if scaleAlpha {
		for v := range 256 {
			alphaLUT[v] = uint8(((uint32(v)*aFactor + 127) * div255Mul8) >> 23)
		}
	}
	rowBytes := w * 4
	switch typed := pixels.(type) {
	case *image.NRGBA:
		const whitePair = ^uint64(0)
		const alphaMask64 = uint64(0xFF000000FF000000)
		err := parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			for y := y0; y < y1; y++ {
				if hasCancel && (y&31) == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				dstRow := out.Pix[y*out.Stride : y*out.Stride+rowBytes]
				srcOff := typed.PixOffset(bounds.Min.X, bounds.Min.Y+y)
				srcRow := typed.Pix[srcOff : srcOff+rowBytes]
				i := 0
				if unmultiply {
					for ; i+8 <= rowBytes; i += 8 {
						pair := binary.LittleEndian.Uint64(srcRow[i:])
						if pair == whitePair {
							continue
						}
						r0, g0, b0, a0 := unmultiplyWhitePixel(srcRow[i], srcRow[i+1], srcRow[i+2])
						r1, g1, b1, a1 := unmultiplyWhitePixel(srcRow[i+4], srcRow[i+5], srcRow[i+6])
						if scaleAlpha {
							a0 = alphaLUT[a0]
							a1 = alphaLUT[a1]
						}
						dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = r0, g0, b0, a0
						dstRow[i+4], dstRow[i+5], dstRow[i+6], dstRow[i+7] = r1, g1, b1, a1
					}
					for ; i < rowBytes; i += 4 {
						r, g, b, a := unmultiplyWhitePixel(srcRow[i], srcRow[i+1], srcRow[i+2])
						if scaleAlpha {
							a = alphaLUT[a]
						}
						dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = r, g, b, a
					}
				} else {
					for ; i+8 <= rowBytes; i += 8 {
						pair := binary.LittleEndian.Uint64(srcRow[i:])
						if (pair & alphaMask64) == 0 {
							binary.LittleEndian.PutUint64(dstRow[i:], pair)
							continue
						}
						dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = srcRow[i], srcRow[i+1], srcRow[i+2], alphaLUT[srcRow[i+3]]
						dstRow[i+4], dstRow[i+5], dstRow[i+6], dstRow[i+7] = srcRow[i+4], srcRow[i+5], srcRow[i+6], alphaLUT[srcRow[i+7]]
					}
					for ; i < rowBytes; i += 4 {
						dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = srcRow[i], srcRow[i+1], srcRow[i+2], alphaLUT[srcRow[i+3]]
					}
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		return out, ctx.Err()
	case *image.RGBA:
		const whitePair = ^uint64(0)
		const alphaMask64 = uint64(0xFF000000FF000000)
		err := parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			for y := y0; y < y1; y++ {
				if hasCancel && (y&31) == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				dstRow := out.Pix[y*out.Stride : y*out.Stride+rowBytes]
				srcOff := typed.PixOffset(bounds.Min.X, bounds.Min.Y+y)
				srcRow := typed.Pix[srcOff : srcOff+rowBytes]
				i := 0
				if unmultiply {
					for ; i+8 <= rowBytes; i += 8 {
						if binary.LittleEndian.Uint64(srcRow[i:]) == whitePair {
							continue
						}
						r0, g0, b0, a0 := unmultiplyWhitePixel(srcRow[i], srcRow[i+1], srcRow[i+2])
						r1, g1, b1, a1 := unmultiplyWhitePixel(srcRow[i+4], srcRow[i+5], srcRow[i+6])
						if scaleAlpha {
							a0 = alphaLUT[a0]
							a1 = alphaLUT[a1]
						}
						dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = r0, g0, b0, a0
						dstRow[i+4], dstRow[i+5], dstRow[i+6], dstRow[i+7] = r1, g1, b1, a1
					}
					for ; i < rowBytes; i += 4 {
						r, g, b, a := unmultiplyWhitePixel(srcRow[i], srcRow[i+1], srcRow[i+2])
						if scaleAlpha {
							a = alphaLUT[a]
						}
						dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = r, g, b, a
					}
				} else {
					for ; i+8 <= rowBytes; i += 8 {
						pair := binary.LittleEndian.Uint64(srcRow[i:])
						if (pair & alphaMask64) == 0 {
							binary.LittleEndian.PutUint64(dstRow[i:], 0)
							continue
						}
						if (pair & alphaMask64) == alphaMask64 {
							dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = srcRow[i], srcRow[i+1], srcRow[i+2], alpha
							dstRow[i+4], dstRow[i+5], dstRow[i+6], dstRow[i+7] = srcRow[i+4], srcRow[i+5], srcRow[i+6], alpha
							continue
						}
						for k := i; k < i+8; k += 4 {
							r, g, b, a := srcRow[k], srcRow[k+1], srcRow[k+2], srcRow[k+3]
							if a == 0 {
								dstRow[k], dstRow[k+1], dstRow[k+2], dstRow[k+3] = 0, 0, 0, 0
								continue
							}
							if a != 255 {
								da := uint32(a)
								mul := unmultiplyWhiteMul[a]
								r = uint8((min(uint32(r), da)*mul + 1<<19) >> 20)
								g = uint8((min(uint32(g), da)*mul + 1<<19) >> 20)
								b = uint8((min(uint32(b), da)*mul + 1<<19) >> 20)
							}
							dstRow[k], dstRow[k+1], dstRow[k+2], dstRow[k+3] = r, g, b, alphaLUT[a]
						}
					}
					for ; i < rowBytes; i += 4 {
						r, g, b, a := srcRow[i], srcRow[i+1], srcRow[i+2], srcRow[i+3]
						if a == 0 {
							dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = 0, 0, 0, 0
							continue
						}
						if a != 255 {
							da := uint32(a)
							mul := unmultiplyWhiteMul[a]
							r = uint8((min(uint32(r), da)*mul + 1<<19) >> 20)
							g = uint8((min(uint32(g), da)*mul + 1<<19) >> 20)
							b = uint8((min(uint32(b), da)*mul + 1<<19) >> 20)
						}
						dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = r, g, b, alphaLUT[a]
					}
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		return out, ctx.Err()
	case *image.YCbCr:
		sub := typed.SubsampleRatio
		fast1x := sub == image.YCbCrSubsampleRatio444 || sub == image.YCbCrSubsampleRatio440
		fast2x := (sub == image.YCbCrSubsampleRatio422 || sub == image.YCbCrSubsampleRatio420) && (bounds.Min.X&1) == 0
		err := parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			for y := y0; y < y1; y++ {
				if hasCancel && (y&31) == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				sy := bounds.Min.Y + y
				dstRow := out.Pix[y*out.Stride : y*out.Stride+rowBytes]
				yOff := typed.YOffset(bounds.Min.X, sy)
				yRow := typed.Y[yOff : yOff+w]
				if fast1x {
					cOff := typed.COffset(bounds.Min.X, sy)
					cbRow := typed.Cb[cOff : cOff+w]
					crRow := typed.Cr[cOff : cOff+w]
					for x := 0; x < w; x++ {
						r, g, b := ycbcrToRGBExact(yRow[x], cbRow[x], crRow[x])
						a := uint8(255)
						if unmultiply {
							r, g, b, a = unmultiplyWhitePixel(r, g, b)
						}
						if scaleAlpha {
							a = alphaLUT[a]
						}
						i := x * 4
						dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = r, g, b, a
					}
				} else if fast2x {
					cOff := typed.COffset(bounds.Min.X, sy)
					cw := (w + 1) >> 1
					cbRow := typed.Cb[cOff : cOff+cw]
					crRow := typed.Cr[cOff : cOff+cw]
					for x := 0; x < w; x++ {
						cx := x >> 1
						r, g, b := ycbcrToRGBExact(yRow[x], cbRow[cx], crRow[cx])
						a := uint8(255)
						if unmultiply {
							r, g, b, a = unmultiplyWhitePixel(r, g, b)
						}
						if scaleAlpha {
							a = alphaLUT[a]
						}
						i := x * 4
						dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = r, g, b, a
					}
				} else {
					for x := 0; x < w; x++ {
						ci := typed.COffset(bounds.Min.X+x, sy)
						r, g, b := ycbcrToRGBExact(yRow[x], typed.Cb[ci], typed.Cr[ci])
						a := uint8(255)
						if unmultiply {
							r, g, b, a = unmultiplyWhitePixel(r, g, b)
						}
						if scaleAlpha {
							a = alphaLUT[a]
						}
						i := x * 4
						dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = r, g, b, a
					}
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		return out, ctx.Err()
	case *image.Paletted:
		var lut [256][4]byte
		for idx := 0; idx < len(typed.Palette) && idx < 256; idx++ {
			c := color.NRGBAModel.Convert(typed.Palette[idx]).(color.NRGBA)
			r, g, b, a := c.R, c.G, c.B, c.A
			if unmultiply {
				r, g, b, a = unmultiplyWhitePixel(r, g, b)
			}
			if scaleAlpha {
				a = alphaLUT[a]
			}
			lut[idx] = [4]byte{r, g, b, a}
		}
		err := parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			for y := y0; y < y1; y++ {
				if hasCancel && (y&31) == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				dstRow := out.Pix[y*out.Stride : y*out.Stride+rowBytes]
				srcOff := typed.PixOffset(bounds.Min.X, bounds.Min.Y+y)
				srcRow := typed.Pix[srcOff : srcOff+w]
				for x := 0; x < w; x++ {
					px := lut[srcRow[x]]
					i := x * 4
					dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = px[0], px[1], px[2], px[3]
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		return out, ctx.Err()
	case *image.Gray:
		var lut [256][4]byte
		for v := 0; v < 256; v++ {
			r, g, b, a := uint8(v), uint8(v), uint8(v), uint8(255)
			if unmultiply {
				r, g, b, a = unmultiplyWhitePixel(r, g, b)
			}
			if scaleAlpha {
				a = alphaLUT[a]
			}
			lut[v] = [4]byte{r, g, b, a}
		}
		err := parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			for y := y0; y < y1; y++ {
				if hasCancel && (y&31) == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				dstRow := out.Pix[y*out.Stride : y*out.Stride+rowBytes]
				srcOff := typed.PixOffset(bounds.Min.X, bounds.Min.Y+y)
				srcRow := typed.Pix[srcOff : srcOff+w]
				for x := 0; x < w; x++ {
					px := lut[srcRow[x]]
					i := x * 4
					dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = px[0], px[1], px[2], px[3]
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		return out, ctx.Err()
	}
	err = parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
		for y := y0; y < y1; y++ {
			if hasCancel && (y&31) == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			dstRow := out.Pix[y*out.Stride : y*out.Stride+rowBytes]
			sy := bounds.Min.Y + y
			for x := 0; x < w; x++ {
				c := NRGBAAt(pixels, bounds.Min.X+x, sy)
				r, g, b, a := c.R, c.G, c.B, c.A
				if unmultiply {
					r, g, b, a = unmultiplyWhitePixel(r, g, b)
				}
				if scaleAlpha {
					a = alphaLUT[a]
				}
				i := x * 4
				dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = r, g, b, a
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, ctx.Err()
}

// unmultiplyWhitePixel 将不透明RGB像素按白色背景反预乘为带抗锯齿透明度的纯色像素
// 入参: r 红色分量, g 绿色分量, b 蓝色分量
// 返回: uint8 还原红色, uint8 还原绿色, uint8 还原蓝色, uint8 透明度
func unmultiplyWhitePixel(r, g, b uint8) (uint8, uint8, uint8, uint8) {
	w := min(r, min(g, b))
	a := 255 - w
	if a == 0 {
		return 0, 0, 0, 0
	}
	if w == 0 {
		return r, g, b, 255
	}
	mul := unmultiplyWhiteMul[a]
	return uint8((uint32(r-w)*mul + 1<<19) >> 20), uint8((uint32(g-w)*mul + 1<<19) >> 20), uint8((uint32(b-w)*mul + 1<<19) >> 20), a
}

// IsAlphaOnlyMask 判断蒙版图像是否为全黑RGB且仅靠Alpha通道表达可见区域的剪影蒙版
// 入参: ctx 取消上下文，可为空, mask 蒙版像素图像
// 返回: bool 是否为纯Alpha剪影蒙版, error 取消错误
func IsAlphaOnlyMask(ctx context.Context, mask image.Image) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if mask == nil || isOpaqueImage(mask) {
		return false, nil
	}
	bounds := mask.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return false, nil
	}
	hasCancel := ctx.Done() != nil
	hasAlpha := false
	hasTransparent := false
	switch src := mask.(type) {
	case *image.NRGBA:
		rowBytes := w * 4
		var rejected, anyAlpha, anyTrans atomic.Bool
		const rgbMask64 = uint64(0x00FFFFFF00FFFFFF)
		const alphaMask64 = uint64(0xFF000000FF000000)
		err := parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			localAlpha := false
			localTrans := false
			for y := y0; y < y1; y++ {
				if rejected.Load() {
					return nil
				}
				if hasCancel && (y&31) == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				off := src.PixOffset(bounds.Min.X, bounds.Min.Y+y)
				row := src.Pix[off : off+rowBytes]
				i := 0
				for ; i+8 <= rowBytes; i += 8 {
					pair := binary.LittleEndian.Uint64(row[i:])
					if (pair & alphaMask64) == 0 {
						localTrans = true
						continue
					}
					if (pair & rgbMask64) == 0 {
						if (pair & alphaMask64) != alphaMask64 {
							localTrans = true
						}
						localAlpha = true
						continue
					}
					if (row[i+3] > 0 && (row[i] != 0 || row[i+1] != 0 || row[i+2] != 0)) ||
						(row[i+7] > 0 && (row[i+4] != 0 || row[i+5] != 0 || row[i+6] != 0)) {
						rejected.Store(true)
						return nil
					}
					if row[i+3] > 0 || row[i+7] > 0 {
						localAlpha = true
					}
					if row[i+3] < 255 || row[i+7] < 255 {
						localTrans = true
					}
				}
				for ; i < rowBytes; i += 4 {
					a := row[i+3]
					if a > 0 {
						if row[i] != 0 || row[i+1] != 0 || row[i+2] != 0 {
							rejected.Store(true)
							return nil
						}
						localAlpha = true
					}
					if a < 255 {
						localTrans = true
					}
				}
			}
			if localAlpha {
				anyAlpha.Store(true)
			}
			if localTrans {
				anyTrans.Store(true)
			}
			return nil
		})
		if err != nil {
			return false, err
		}
		return !rejected.Load() && anyAlpha.Load() && anyTrans.Load(), ctx.Err()
	case *image.RGBA:
		rowBytes := w * 4
		var rejected, anyAlpha, anyTrans atomic.Bool
		const rgbMask64 = uint64(0x00FFFFFF00FFFFFF)
		const alphaMask64 = uint64(0xFF000000FF000000)
		err := parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			localAlpha := false
			localTrans := false
			for y := y0; y < y1; y++ {
				if rejected.Load() {
					return nil
				}
				if hasCancel && (y&31) == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				off := src.PixOffset(bounds.Min.X, bounds.Min.Y+y)
				row := src.Pix[off : off+rowBytes]
				i := 0
				for ; i+8 <= rowBytes; i += 8 {
					pair := binary.LittleEndian.Uint64(row[i:])
					if (pair & rgbMask64) != 0 {
						rejected.Store(true)
						return nil
					}
					a := pair & alphaMask64
					if a != 0 {
						localAlpha = true
					}
					if a != alphaMask64 {
						localTrans = true
					}
				}
				for ; i < rowBytes; i += 4 {
					if row[i] != 0 || row[i+1] != 0 || row[i+2] != 0 {
						rejected.Store(true)
						return nil
					}
					a := row[i+3]
					if a > 0 {
						localAlpha = true
					}
					if a < 255 {
						localTrans = true
					}
				}
			}
			if localAlpha {
				anyAlpha.Store(true)
			}
			if localTrans {
				anyTrans.Store(true)
			}
			return nil
		})
		if err != nil {
			return false, err
		}
		return !rejected.Load() && anyAlpha.Load() && anyTrans.Load(), ctx.Err()
	}
	if fast, ok := mask.(image.RGBA64Image); ok {
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			if hasCancel {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			for x := bounds.Min.X; x < bounds.Max.X; x++ {
				p := fast.RGBA64At(x, y)
				if p.R != 0 || p.G != 0 || p.B != 0 {
					return false, nil
				}
				if p.A > 0 {
					hasAlpha = true
				}
				if p.A < 65535 {
					hasTransparent = true
				}
			}
		}
		return hasAlpha && hasTransparent, ctx.Err()
	}
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		if hasCancel {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r, g, b, a := mask.At(x, y).RGBA()
			if r != 0 || g != 0 || b != 0 {
				return false, nil
			}
			if a > 0 {
				hasAlpha = true
			}
			if a < 65535 {
				hasTransparent = true
			}
		}
	}
	return hasAlpha && hasTransparent, ctx.Err()
}

// RelaxedMaskAlphaAt 读取放宽校验模式下的图像蒙版透明度值，兼容二值、灰阶及带透明通道蒙版
// 入参: mask 蒙版图像, x 横坐标, y 纵坐标, alphaOnly 是否为纯Alpha剪影蒙版
// 返回: uint8 蒙版不透明度(0为透明遮挡，255为完全显示)
func RelaxedMaskAlphaAt(mask image.Image, x, y int, alphaOnly bool) uint8 {
	var r, g, b, a uint32
	if source, ok := mask.(image.RGBA64Image); ok {
		p := source.RGBA64At(x, y)
		r, g, b, a = uint32(p.R), uint32(p.G), uint32(p.B), uint32(p.A)
	} else {
		r, g, b, a = mask.At(x, y).RGBA()
	}
	if alphaOnly {
		return uint8((a + 128) / 257)
	}
	luma := (299*r + 587*g + 114*b + 500) / 1000
	return uint8((luma + 128) / 257)
}
