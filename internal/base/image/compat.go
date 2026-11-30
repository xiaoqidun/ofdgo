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
)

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
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			if (x-bounds.Min.X)&255 == 0 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			var a uint32
			if fast, ok := img.(image.RGBA64Image); ok {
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

// scanOpaque4 直接扫描四字节切片判断是否全部不透明
// 入参: ctx 取消上下文, pix 像素缓冲, stride 行步长, w 宽度, h 高度
// 返回: bool 是否全图不透明, error 取消错误
func scanOpaque4(ctx context.Context, pix []byte, stride, w, h int) (bool, error) {
	rowBytes := w * 4
	if stride < rowBytes || len(pix) < (h-1)*stride+rowBytes {
		return false, ctx.Err()
	}
	for y := 0; y < h; y++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		row := pix[y*stride : y*stride+rowBytes]
		for i := 3; i < rowBytes; i += 4 {
			if i&1023 == 3 && i > 3 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			if row[i] != 255 {
				return false, nil
			}
		}
	}
	return true, ctx.Err()
}

// scanOpaque8 直接扫描八字节十六位切片判断是否全部不透明
// 入参: ctx 取消上下文, pix 像素缓冲, stride 行步长, w 宽度, h 高度
// 返回: bool 是否全图不透明, error 取消错误
func scanOpaque8(ctx context.Context, pix []byte, stride, w, h int) (bool, error) {
	rowBytes := w * 8
	if stride < rowBytes || len(pix) < (h-1)*stride+rowBytes {
		return false, ctx.Err()
	}
	for y := 0; y < h; y++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		row := pix[y*stride : y*stride+rowBytes]
		for i := 6; i < rowBytes; i += 8 {
			if i&2047 == 6 && i > 6 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			if row[i] != 255 || row[i+1] != 255 {
				return false, nil
			}
		}
	}
	return true, ctx.Err()
}

// scanOpaque1 直接扫描单通道Alpha切片判断是否全部不透明
// 入参: ctx 取消上下文, pix 像素缓冲, stride 行步长, w 宽度, h 高度
// 返回: bool 是否全图不透明, error 取消错误
func scanOpaque1(ctx context.Context, pix []byte, stride, w, h int) (bool, error) {
	if stride < w || len(pix) < (h-1)*stride+w {
		return false, ctx.Err()
	}
	for y := 0; y < h; y++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		row := pix[y*stride : y*stride+w]
		for x := 0; x < w; x++ {
			if x&255 == 0 && x > 0 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			if row[x] != 255 {
				return false, nil
			}
		}
	}
	return true, ctx.Err()
}

// scanOpaque2 直接扫描十六位单通道Alpha切片判断是否全部不透明
// 入参: ctx 取消上下文, pix 像素缓冲, stride 行步长, w 宽度, h 高度
// 返回: bool 是否全图不透明, error 取消错误
func scanOpaque2(ctx context.Context, pix []byte, stride, w, h int) (bool, error) {
	rowBytes := w * 2
	if stride < rowBytes || len(pix) < (h-1)*stride+rowBytes {
		return false, ctx.Err()
	}
	for y := 0; y < h; y++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		row := pix[y*stride : y*stride+rowBytes]
		for i := 0; i < rowBytes; i += 2 {
			if i&511 == 0 && i > 0 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			if row[i] != 255 || row[i+1] != 255 {
				return false, nil
			}
		}
	}
	return true, ctx.Err()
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
	for y := 0; y < h; y++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		row := src.Pix[y*src.Stride : y*src.Stride+w]
		for x := 0; x < w; x++ {
			if x&255 == 0 && x > 0 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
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
	if !unmultiply && HighPrecision(pixels) {
		out := image.NewNRGBA64(bounds)
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			for x := bounds.Min.X; x < bounds.Max.X; x++ {
				if (x-bounds.Min.X)&255 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				c := NRGBA64At(pixels, x, y)
				c.A = uint16((uint32(c.A)*uint32(alpha) + 127) / 255)
				out.SetNRGBA64(x, y, c)
			}
		}
		return out, ctx.Err()
	}
	out := image.NewNRGBA(bounds)
	srcNRGBA, isNRGBA := pixels.(*image.NRGBA)
	srcRGBA, isRGBA := pixels.(*image.RGBA)
	scaleAlpha := alpha < 255
	aFactor := uint32(alpha)
	for y := 0; y < h; y++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dstRow := out.Pix[y*out.Stride : y*out.Stride+w*4]
		sy := bounds.Min.Y + y
		if isNRGBA {
			srcOff := srcNRGBA.PixOffset(bounds.Min.X, sy)
			srcRow := srcNRGBA.Pix[srcOff : srcOff+w*4]
			for x := 0; x < w; x++ {
				if x&255 == 0 && x > 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				i := x * 4
				r, g, b, a := srcRow[i], srcRow[i+1], srcRow[i+2], srcRow[i+3]
				if unmultiply {
					r, g, b, a = unmultiplyWhitePixel(r, g, b)
				}
				if scaleAlpha {
					a = uint8((uint32(a)*aFactor + 127) / 255)
				}
				dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = r, g, b, a
			}
			continue
		}
		if isRGBA {
			srcOff := srcRGBA.PixOffset(bounds.Min.X, sy)
			srcRow := srcRGBA.Pix[srcOff : srcOff+w*4]
			for x := 0; x < w; x++ {
				if x&255 == 0 && x > 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				i := x * 4
				r, g, b, a := srcRow[i], srcRow[i+1], srcRow[i+2], srcRow[i+3]
				if unmultiply {
					r, g, b, a = unmultiplyWhitePixel(r, g, b)
				} else if a != 0 && a != 255 {
					r = uint8(min(uint32(255), (uint32(r)*255+uint32(a)/2)/uint32(a)))
					g = uint8(min(uint32(255), (uint32(g)*255+uint32(a)/2)/uint32(a)))
					b = uint8(min(uint32(255), (uint32(b)*255+uint32(a)/2)/uint32(a)))
				}
				if scaleAlpha {
					a = uint8((uint32(a)*aFactor + 127) / 255)
				}
				dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = r, g, b, a
			}
			continue
		}
		for x := 0; x < w; x++ {
			if x&255 == 0 && x > 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			c := NRGBAAt(pixels, bounds.Min.X+x, sy)
			r, g, b, a := c.R, c.G, c.B, c.A
			if unmultiply {
				r, g, b, a = unmultiplyWhitePixel(r, g, b)
			}
			if scaleAlpha {
				a = uint8((uint32(a)*aFactor + 127) / 255)
			}
			i := x * 4
			dstRow[i], dstRow[i+1], dstRow[i+2], dstRow[i+3] = r, g, b, a
		}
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
	da := uint32(a)
	half := da / 2
	return uint8((uint32(r-w)*255 + half) / da), uint8((uint32(g-w)*255 + half) / da), uint8((uint32(b-w)*255 + half) / da), a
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
	hasAlpha := false
	hasTransparent := false
	if fast, ok := mask.(image.RGBA64Image); ok {
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			for x := bounds.Min.X; x < bounds.Max.X; x++ {
				if (x-bounds.Min.X)&255 == 0 {
					if err := ctx.Err(); err != nil {
						return false, err
					}
				}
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
		if err := ctx.Err(); err != nil {
			return false, err
		}
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			if (x-bounds.Min.X)&255 == 0 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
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
