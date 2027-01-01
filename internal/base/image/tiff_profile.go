// Copyright 2025-2027 肖其顿 (XIAO QI DUN)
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
	"fmt"
	"image"
	"image/color"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/xiaoqidun/pdfgo"
)

// srgbLinearTable 预计算八位sRGB分量到线性光强度的查找表
var srgbLinearTable [256]float64

// init 初始化八位sRGB到线性光强度的查找表
func init() {
	for i := range srgbLinearTable {
		v := float64(i) / 255
		if v <= 0.04045 {
			srgbLinearTable[i] = v / 12.92
		} else {
			srgbLinearTable[i] = math.Pow((v+0.055)/1.055, 2.4)
		}
	}
}

// parseTIFFColorProfile 校验ICC源模型，并通过全局SHA-256 LRU缓存复用只读颜色变换
// 入参: kind 源颜色模型, data ICC编码
// 返回: *pdfgo.ColorSpace 颜色变换, error 模型或配置错误
func parseTIFFColorProfile(kind string, data []byte) (*pdfgo.ColorSpace, error) {
	model := map[string]string{"GRAY": "GRAY", "RGB": "RGB ", "CMYK": "CMYK"}[strings.ToUpper(kind)]
	if len(data) < 132 || model == "" || string(data[16:20]) != model {
		return nil, fmt.Errorf("ICC source model does not match image color space %q", kind)
	}
	return CachedICCColorSpace(data)
}

// readTIFFColorProfile 读取主图的ICC配置，校验颜色模型和数据范围
// 入参: ctx 取消上下文，可为nil, data TIFF编码, layout 主图布局
// 返回: *pdfgo.ColorSpace 颜色配置，未声明时为nil, error 配置或取消错误
func readTIFFColorProfile(ctx context.Context, data []byte, layout TIFFLayout) (*pdfgo.ColorSpace, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if layout.profileSize == 0 {
		return nil, nil
	}
	at, size := uint64(layout.profileOffset), uint64(layout.profileSize)
	if at+size > uint64(len(data)) {
		return nil, fmt.Errorf("truncated TIFF color profile")
	}
	kind := ""
	switch layout.photometric {
	case 0, 1:
		kind = "GRAY"
	case 2, 3:
		kind = "RGB"
	case 5:
		kind = "CMYK"
	default:
		return nil, fmt.Errorf("unsupported TIFF profile color model")
	}
	profile, err := parseTIFFColorProfile(kind, data[at:at+size])
	if cancelErr := ctx.Err(); cancelErr != nil {
		return nil, cancelErr
	}
	return profile, err
}

// applyTIFFColorProfile 将源颜色转换为十六位sRGB，保留独立透明度和隐藏颜色
// 入参: ctx 取消上下文，可为nil, source 解码图像, profile 已校验的颜色配置
// 返回: image.Image 独立透明度图像, error 颜色变换或取消错误
func applyTIFFColorProfile(ctx context.Context, source image.Image, profile *pdfgo.ColorSpace) (image.Image, error) {
	return applyImageColorProfile(ctx, source, profile, false)
}

// ParallelScanlineStrips 按扫描行块并行执行图像变换并在取消或出错时提前终止
// 入参: ctx 取消上下文, height 图像高度, width 图像宽度, fn 行区间处理回调
// 返回: error 首个处理或取消错误
func ParallelScanlineStrips(ctx context.Context, height, width int, fn func(y0, y1 int) error) error {
	return parallelScanlineStrips(ctx, height, width, fn)
}

// parallelScanlineStrips 按扫描行块并行执行图像变换并在取消或出错时提前终止
// 入参: ctx 取消上下文, height 图像高度, width 图像宽度, fn 行区间处理回调
// 返回: error 首个处理或取消错误
func parallelScanlineStrips(ctx context.Context, height, width int, fn func(y0, y1 int) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	workers := runtime.GOMAXPROCS(0)
	if workers <= 1 || height < 16 || width*height < 16384 {
		return fn(0, height)
	}
	if workers > height/8 {
		workers = max(1, height/8)
	}
	if workers <= 1 {
		return fn(0, height)
	}
	stripHeight := max(8, (height+workers*4-1)/(workers*4))
	var nextRow atomic.Int64
	var failed atomic.Bool
	var firstErr error
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if failed.Load() || ctx.Err() != nil {
					return
				}
				y0 := int(nextRow.Add(int64(stripHeight))) - stripHeight
				if y0 >= height {
					return
				}
				y1 := min(y0+stripHeight, height)
				if err := fn(y0, y1); err != nil {
					if failed.CompareAndSwap(false, true) {
						firstErr = err
					}
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

// applyImageColorProfile 按源配置并行批量转换显示像素，直写NRGBA64像素切片
// 入参: ctx 取消上下文, source 源像素, profile 颜色空间, linearSRGB 是否先解码sRGB传递函数
// 返回: image.Image 十六位显示图像, error 变换或取消错误
func applyImageColorProfile(ctx context.Context, source image.Image, profile *pdfgo.ColorSpace, linearSRGB bool) (image.Image, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	bounds := source.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 || w > math.MaxInt/8/h {
		return nil, fmt.Errorf("TIFF profile image dimensions exceed capacity")
	}
	if isEightBitRGBImage(source) && isEquivalentSRGBSpace(profile, linearSRGB) {
		return source, nil
	}
	components, intent := profile.Components(), profile.DefaultIntent()
	dstSpace := &pdfgo.ColorSpace{Model: "DeviceRGB"}
	conv, err := dstSpace.PrepareConversion(profile, intent, pdfgo.ColorConversion{})
	if err != nil {
		return nil, err
	}
	result := image.NewNRGBA64(bounds)
	opaque := isOpaqueImage(source)
	if handled, err := applyDiscreteProfileLUT(ctx, source, result, &conv, components, linearSRGB); handled || err != nil {
		if err != nil {
			return nil, err
		}
		return &colorImage{NRGBA64: result, opaque: opaque}, nil
	}
	model := source.ColorModel()
	premultiplied := model == color.RGBAModel || model == color.RGBA64Model
	if !linearSRGB && model != color.RGBA64Model {
		if handled, err := applyEightBitProfileRows(ctx, source, result, &conv, components); handled || err != nil {
			if err != nil {
				return nil, err
			}
			return &colorImage{NRGBA64: result, opaque: opaque}, nil
		}
	}
	cmyk, _ := source.(*planarTIFFImage)
	if cmyk != nil && !cmyk.cmyk {
		cmyk = nil
	}
	minX, minY := bounds.Min.X, bounds.Min.Y
	const inv65535 = 1.0 / 65535.0
	err = parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
		srcFloat := make([]float64, w*components)
		dstFloat := make([]float64, w*3)
		alphas := make([]uint16, w)
		active := make([]int, w)
		for rowIdx := y0; rowIdx < y1; rowIdx++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			y := minY + rowIdx
			count := 0
			for col := range w {
				x := minX + col
				var v [4]float64
				var alpha uint16
				if cmyk != nil {
					ink := cmyk.inksAt(x, y)
					alpha = ink[4]
					if cmyk.alpha == 1 && alpha == 0 {
						continue
					}
					invMax := inv65535
					if cmyk.alpha == 1 {
						invMax = 1.0 / float64(alpha)
					}
					v[0] = min(1, float64(ink[0])*invMax)
					v[1] = min(1, float64(ink[1])*invMax)
					v[2] = min(1, float64(ink[2])*invMax)
					v[3] = min(1, float64(ink[3])*invMax)
				} else if premultiplied {
					var pixel color.RGBA64
					if native, ok := source.(image.RGBA64Image); ok {
						pixel = native.RGBA64At(x, y)
					} else {
						pixel = color.RGBA64Model.Convert(source.At(x, y)).(color.RGBA64)
					}
					alpha = pixel.A
					if alpha == 0 {
						continue
					}
					invA := 1.0 / float64(alpha)
					v[0] = min(1, float64(pixel.R)*invA)
					v[1] = min(1, float64(pixel.G)*invA)
					v[2] = min(1, float64(pixel.B)*invA)
				} else {
					pixel := NRGBA64At(source, x, y)
					alpha = pixel.A
					v[0] = float64(pixel.R) * inv65535
					v[1] = float64(pixel.G) * inv65535
					v[2] = float64(pixel.B) * inv65535
				}
				if linearSRGB {
					v[0] = srgbToLinear(v[0])
					v[1] = srgbToLinear(v[1])
					v[2] = srgbToLinear(v[2])
				}
				base := count * components
				for c := range components {
					srcFloat[base+c] = v[c]
				}
				alphas[count] = alpha
				active[count] = col
				count++
			}
			if count == 0 {
				continue
			}
			if err := conv.ConvertSlice(dstFloat[:count*3], srcFloat[:count*components]); err != nil {
				return err
			}
			dstRow := result.Pix[rowIdx*result.Stride:]
			for i := range count {
				do := active[i] * 8
				so := i * 3
				r16 := colorWord(dstFloat[so])
				g16 := colorWord(dstFloat[so+1])
				b16 := colorWord(dstFloat[so+2])
				a16 := alphas[i]
				dstRow[do], dstRow[do+1] = byte(r16>>8), byte(r16)
				dstRow[do+2], dstRow[do+3] = byte(g16>>8), byte(g16)
				dstRow[do+4], dstRow[do+5] = byte(b16>>8), byte(b16)
				dstRow[do+6], dstRow[do+7] = byte(a16>>8), byte(a16)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &colorImage{NRGBA64: result, opaque: opaque}, nil
}

// applyDiscreteProfileLUT 预编译离散索引色彩表并按行直写NRGBA64像素切片
// 入参: ctx 取消上下文, source 源图像, result 目标图像, conv 转换器, components 源通道数, linearSRGB 是否先解码sRGB
// 返回: bool 是否已处理, error 转换或取消错误
func applyDiscreteProfileLUT(ctx context.Context, source image.Image, result *image.NRGBA64, conv *pdfgo.ColorConverter, components int, linearSRGB bool) (bool, error) {
	bounds := source.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	totalPixels := w * h
	buildGrayLUT := func(count int, invert bool) ([][6]byte, error) {
		srcFloat := make([]float64, count*components)
		dstFloat := make([]float64, count*3)
		denom := float64(max(count-1, 1))
		for i := range count {
			v := float64(i) / denom
			if invert {
				v = 1 - v
			}
			if linearSRGB {
				v = srgbToLinear(v)
			}
			base := i * components
			for c := range components {
				srcFloat[base+c] = v
			}
		}
		if err := conv.ConvertSlice(dstFloat, srcFloat); err != nil {
			return nil, err
		}
		lut := make([][6]byte, count)
		for i := range count {
			so := i * 3
			r16, g16, b16 := colorWord(dstFloat[so]), colorWord(dstFloat[so+1]), colorWord(dstFloat[so+2])
			lut[i] = [6]byte{byte(r16 >> 8), byte(r16), byte(g16 >> 8), byte(g16), byte(b16 >> 8), byte(b16)}
		}
		return lut, nil
	}
	switch src := source.(type) {
	case *image.Gray:
		if 256 >= totalPixels {
			return false, nil
		}
		lut, err := buildGrayLUT(256, false)
		if err != nil {
			return true, err
		}
		return true, parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			for y := y0; y < y1; y++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				sRow := src.Pix[y*src.Stride:]
				dRow := result.Pix[y*result.Stride:]
				for x := range w {
					entry := lut[sRow[x]]
					do := x * 8
					dRow[do], dRow[do+1], dRow[do+2], dRow[do+3], dRow[do+4], dRow[do+5] = entry[0], entry[1], entry[2], entry[3], entry[4], entry[5]
					dRow[do+6], dRow[do+7] = 0xff, 0xff
				}
			}
			return nil
		})
	case *image.Gray16:
		if 65536 >= totalPixels {
			return false, nil
		}
		lut, err := buildGrayLUT(65536, false)
		if err != nil {
			return true, err
		}
		return true, parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			for y := y0; y < y1; y++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				sRow := src.Pix[y*src.Stride:]
				dRow := result.Pix[y*result.Stride:]
				for x := range w {
					idx := uint16(sRow[x*2])<<8 | uint16(sRow[x*2+1])
					entry := lut[idx]
					do := x * 8
					dRow[do], dRow[do+1], dRow[do+2], dRow[do+3], dRow[do+4], dRow[do+5] = entry[0], entry[1], entry[2], entry[3], entry[4], entry[5]
					dRow[do+6], dRow[do+7] = 0xff, 0xff
				}
			}
			return nil
		})
	case *image.Paletted:
		count := min(len(src.Palette), 256)
		if count == 0 || count >= totalPixels {
			return false, nil
		}
		srcFloat := make([]float64, count*components)
		dstFloat := make([]float64, count*3)
		alphas := make([][2]byte, count)
		for i := range count {
			c := src.Palette[i]
			n64 := color.NRGBA64Model.Convert(c).(color.NRGBA64)
			alphas[i] = [2]byte{byte(n64.A >> 8), byte(n64.A)}
			rgb := [3]float64{float64(n64.R) / 65535, float64(n64.G) / 65535, float64(n64.B) / 65535}
			if linearSRGB {
				rgb[0], rgb[1], rgb[2] = srgbToLinear(rgb[0]), srgbToLinear(rgb[1]), srgbToLinear(rgb[2])
			}
			base := i * components
			for ch := range min(components, 3) {
				srcFloat[base+ch] = rgb[ch]
			}
		}
		if err := conv.ConvertSlice(dstFloat, srcFloat); err != nil {
			return true, err
		}
		lut := make([][8]byte, count)
		for i := range count {
			so := i * 3
			r16, g16, b16 := colorWord(dstFloat[so]), colorWord(dstFloat[so+1]), colorWord(dstFloat[so+2])
			lut[i] = [8]byte{byte(r16 >> 8), byte(r16), byte(g16 >> 8), byte(g16), byte(b16 >> 8), byte(b16), alphas[i][0], alphas[i][1]}
		}
		minX, minY := bounds.Min.X, bounds.Min.Y
		return true, parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			for y := y0; y < y1; y++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				sRow := src.Pix[src.PixOffset(minX, minY+y):]
				dRow := result.Pix[y*result.Stride:]
				for x := range w {
					idx := int(sRow[x])
					if idx < len(lut) {
						entry := lut[idx]
						copy(dRow[x*8:x*8+8], entry[:])
					} else {
						clear(dRow[x*8 : x*8+8])
					}
				}
			}
			return nil
		})
	case *planarTIFFImage:
		if src.alpha == 1 || src.cmyk {
			return false, nil
		}
		if len(src.palette) != 0 {
			count := len(src.palette)
			if count >= totalPixels {
				return false, nil
			}
			srcFloat := make([]float64, count*components)
			dstFloat := make([]float64, count*3)
			for i, c := range src.palette {
				rgb := [3]float64{float64(c.R) / 65535, float64(c.G) / 65535, float64(c.B) / 65535}
				if linearSRGB {
					rgb[0], rgb[1], rgb[2] = srgbToLinear(rgb[0]), srgbToLinear(rgb[1]), srgbToLinear(rgb[2])
				}
				base := i * components
				for ch := range min(components, 3) {
					srcFloat[base+ch] = rgb[ch]
				}
			}
			if err := conv.ConvertSlice(dstFloat, srcFloat); err != nil {
				return true, err
			}
			lut := make([][6]byte, count)
			for i := range count {
				so := i * 3
				r16, g16, b16 := colorWord(dstFloat[so]), colorWord(dstFloat[so+1]), colorWord(dstFloat[so+2])
				lut[i] = [6]byte{byte(r16 >> 8), byte(r16), byte(g16 >> 8), byte(g16), byte(b16 >> 8), byte(b16)}
			}
			minX, minY := bounds.Min.X, bounds.Min.Y
			hasAlpha := src.alpha != 0
			scaleIdx := uint32(count - 1)
			return true, parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
				for rowIdx := y0; rowIdx < y1; rowIdx++ {
					if err := ctx.Err(); err != nil {
						return err
					}
					y := minY + rowIdx
					dRow := result.Pix[rowIdx*result.Stride:]
					for x := range w {
						sx := minX + x
						idx := int(uint32(src.sampleAt(0, sx, y)) * scaleIdx / 65535)
						entry := lut[idx]
						do := x * 8
						dRow[do], dRow[do+1], dRow[do+2], dRow[do+3], dRow[do+4], dRow[do+5] = entry[0], entry[1], entry[2], entry[3], entry[4], entry[5]
						if hasAlpha {
							a16 := src.sampleAt(1, sx, y)
							dRow[do+6], dRow[do+7] = byte(a16>>8), byte(a16)
						} else {
							dRow[do+6], dRow[do+7] = 0xff, 0xff
						}
					}
				}
				return nil
			})
		}
		if src.gray {
			count := 256
			if src.packed[0] != 0 {
				count = 1 << src.packed[0]
			} else if _, ok := src.planes[0].(*image.Gray16); ok {
				count = 65536
			}
			if count >= totalPixels {
				return false, nil
			}
			lut, err := buildGrayLUT(count, src.invert)
			if err != nil {
				return true, err
			}
			minX, minY := bounds.Min.X, bounds.Min.Y
			hasAlpha := src.alpha != 0
			scaleIdx := uint32(count - 1)
			return true, parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
				for rowIdx := y0; rowIdx < y1; rowIdx++ {
					if err := ctx.Err(); err != nil {
						return err
					}
					y := minY + rowIdx
					dRow := result.Pix[rowIdx*result.Stride:]
					for x := range w {
						sx := minX + x
						idx := int(uint32(src.sampleAt(0, sx, y)) * scaleIdx / 65535)
						entry := lut[idx]
						do := x * 8
						dRow[do], dRow[do+1], dRow[do+2], dRow[do+3], dRow[do+4], dRow[do+5] = entry[0], entry[1], entry[2], entry[3], entry[4], entry[5]
						if hasAlpha {
							a16 := src.sampleAt(1, sx, y)
							dRow[do+6], dRow[do+7] = byte(a16>>8), byte(a16)
						} else {
							dRow[do+6], dRow[do+7] = 0xff, 0xff
						}
					}
				}
				return nil
			})
		}
	}
	return false, nil
}

// applyEightBitProfileRows 对8位非预乘图像并行调用ConvertRow批量转换并直写NRGBA64像素
// 入参: ctx 取消上下文, source 源图像, result 目标图像, conv 转换器, components 源通道数
// 返回: bool 是否已处理, error 转换或取消错误
func applyEightBitProfileRows(ctx context.Context, source image.Image, result *image.NRGBA64, conv *pdfgo.ColorConverter, components int) (bool, error) {
	bounds := source.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	switch src := source.(type) {
	case *image.CMYK:
		if components != 4 {
			return false, nil
		}
		rowSrcBytes := w * 4
		return true, parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			rgbRow := make([]byte, w*3)
			for y := y0; y < y1; y++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				srcOff := y * src.Stride
				if err := conv.ConvertRow(rgbRow, src.Pix[srcOff:srcOff+rowSrcBytes]); err != nil {
					return err
				}
				dRow := result.Pix[y*result.Stride:]
				for x := range w {
					so, do := x*3, x*8
					rv, gv, bv := rgbRow[so], rgbRow[so+1], rgbRow[so+2]
					dRow[do], dRow[do+1] = rv, rv
					dRow[do+2], dRow[do+3] = gv, gv
					dRow[do+4], dRow[do+5] = bv, bv
					dRow[do+6], dRow[do+7] = 0xff, 0xff
				}
			}
			return nil
		})
	case *image.RGBA:
		if components != 3 {
			return false, nil
		}
		return true, parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			srcRow := make([]byte, w*3)
			rgbRow := make([]byte, w*3)
			for y := y0; y < y1; y++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				sRow := src.Pix[y*src.Stride:]
				for x := range w {
					so, to := x*4, x*3
					a := sRow[so+3]
					if a == 255 {
						srcRow[to], srcRow[to+1], srcRow[to+2] = sRow[so], sRow[so+1], sRow[so+2]
					} else if a == 0 {
						srcRow[to], srcRow[to+1], srcRow[to+2] = 0, 0, 0
					} else {
						da := uint32(a)
						srcRow[to] = uint8((min(uint32(sRow[so]), da) * 0xffff / da) >> 8)
						srcRow[to+1] = uint8((min(uint32(sRow[so+1]), da) * 0xffff / da) >> 8)
						srcRow[to+2] = uint8((min(uint32(sRow[so+2]), da) * 0xffff / da) >> 8)
					}
				}
				if err := conv.ConvertRow(rgbRow, srcRow); err != nil {
					return err
				}
				dRow := result.Pix[y*result.Stride:]
				for x := range w {
					so, do := x*3, x*8
					rv, gv, bv, av := rgbRow[so], rgbRow[so+1], rgbRow[so+2], sRow[x*4+3]
					if av == 0 {
						clear(dRow[do : do+8])
						continue
					}
					dRow[do], dRow[do+1] = rv, rv
					dRow[do+2], dRow[do+3] = gv, gv
					dRow[do+4], dRow[do+5] = bv, bv
					dRow[do+6], dRow[do+7] = av, av
				}
			}
			return nil
		})
	case *image.NRGBA:
		if components != 3 {
			return false, nil
		}
		return true, parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			srcRow := make([]byte, w*3)
			rgbRow := make([]byte, w*3)
			for y := y0; y < y1; y++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				sRow := src.Pix[y*src.Stride:]
				for x := range w {
					so, to := x*4, x*3
					srcRow[to], srcRow[to+1], srcRow[to+2] = sRow[so], sRow[so+1], sRow[so+2]
				}
				if err := conv.ConvertRow(rgbRow, srcRow); err != nil {
					return err
				}
				dRow := result.Pix[y*result.Stride:]
				for x := range w {
					so, do := x*3, x*8
					rv, gv, bv, av := rgbRow[so], rgbRow[so+1], rgbRow[so+2], sRow[x*4+3]
					dRow[do], dRow[do+1] = rv, rv
					dRow[do+2], dRow[do+3] = gv, gv
					dRow[do+4], dRow[do+5] = bv, bv
					dRow[do+6], dRow[do+7] = av, av
				}
			}
			return nil
		})
	case *image.YCbCr:
		if components != 3 {
			return false, nil
		}
		minX, minY := bounds.Min.X, bounds.Min.Y
		sub := src.SubsampleRatio
		return true, parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			srcRow := make([]byte, w*3)
			rgbRow := make([]byte, w*3)
			for rowIdx := y0; rowIdx < y1; rowIdx++ {
				if rowIdx&31 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				y := minY + rowIdx
				yBase := src.YOffset(minX, y)
				yRow := src.Y[yBase : yBase+w]
				if sub == image.YCbCrSubsampleRatio444 || sub == image.YCbCrSubsampleRatio440 {
					cOff := src.COffset(minX, y)
					cbRow := src.Cb[cOff : cOff+w]
					crRow := src.Cr[cOff : cOff+w]
					for x := range w {
						rv, gv, bv := ycbcrToRGBExact(yRow[x], cbRow[x], crRow[x])
						to := x * 3
						srcRow[to], srcRow[to+1], srcRow[to+2] = rv, gv, bv
					}
				} else if (sub == image.YCbCrSubsampleRatio422 || sub == image.YCbCrSubsampleRatio420) && (minX&1) == 0 {
					cOff := src.COffset(minX, y)
					cw := (w + 1) >> 1
					cbRow := src.Cb[cOff : cOff+cw]
					crRow := src.Cr[cOff : cOff+cw]
					for x := range w {
						cx := x >> 1
						rv, gv, bv := ycbcrToRGBExact(yRow[x], cbRow[cx], crRow[cx])
						to := x * 3
						srcRow[to], srcRow[to+1], srcRow[to+2] = rv, gv, bv
					}
				} else {
					for x := range w {
						ci := src.COffset(minX+x, y)
						rv, gv, bv := ycbcrToRGBExact(yRow[x], src.Cb[ci], src.Cr[ci])
						to := x * 3
						srcRow[to], srcRow[to+1], srcRow[to+2] = rv, gv, bv
					}
				}
				if err := conv.ConvertRow(rgbRow, srcRow); err != nil {
					return err
				}
				dRow := result.Pix[rowIdx*result.Stride:]
				for x := range w {
					so, do := x*3, x*8
					rv, gv, bv := rgbRow[so], rgbRow[so+1], rgbRow[so+2]
					dRow[do], dRow[do+1] = rv, rv
					dRow[do+2], dRow[do+3] = gv, gv
					dRow[do+4], dRow[do+5] = bv, bv
					dRow[do+6], dRow[do+7] = 0xff, 0xff
				}
			}
			return nil
		})
	case *image.NYCbCrA:
		if components != 3 {
			return false, nil
		}
		minX, minY := bounds.Min.X, bounds.Min.Y
		sub := src.SubsampleRatio
		return true, parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			srcRow := make([]byte, w*3)
			rgbRow := make([]byte, w*3)
			for rowIdx := y0; rowIdx < y1; rowIdx++ {
				if rowIdx&31 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				y := minY + rowIdx
				yBase := src.YOffset(minX, y)
				aBase := src.AOffset(minX, y)
				yRow := src.Y[yBase : yBase+w]
				aRow := src.A[aBase : aBase+w]
				if sub == image.YCbCrSubsampleRatio444 || sub == image.YCbCrSubsampleRatio440 {
					cOff := src.COffset(minX, y)
					cbRow := src.Cb[cOff : cOff+w]
					crRow := src.Cr[cOff : cOff+w]
					for x := range w {
						rv, gv, bv := ycbcrToRGBExact(yRow[x], cbRow[x], crRow[x])
						to := x * 3
						srcRow[to], srcRow[to+1], srcRow[to+2] = rv, gv, bv
					}
				} else if (sub == image.YCbCrSubsampleRatio422 || sub == image.YCbCrSubsampleRatio420) && (minX&1) == 0 {
					cOff := src.COffset(minX, y)
					cw := (w + 1) >> 1
					cbRow := src.Cb[cOff : cOff+cw]
					crRow := src.Cr[cOff : cOff+cw]
					for x := range w {
						cx := x >> 1
						rv, gv, bv := ycbcrToRGBExact(yRow[x], cbRow[cx], crRow[cx])
						to := x * 3
						srcRow[to], srcRow[to+1], srcRow[to+2] = rv, gv, bv
					}
				} else {
					for x := range w {
						ci := src.COffset(minX+x, y)
						rv, gv, bv := ycbcrToRGBExact(yRow[x], src.Cb[ci], src.Cr[ci])
						to := x * 3
						srcRow[to], srcRow[to+1], srcRow[to+2] = rv, gv, bv
					}
				}
				if err := conv.ConvertRow(rgbRow, srcRow); err != nil {
					return err
				}
				dRow := result.Pix[rowIdx*result.Stride:]
				for x := range w {
					so, do := x*3, x*8
					rv, gv, bv, av := rgbRow[so], rgbRow[so+1], rgbRow[so+2], aRow[x]
					dRow[do], dRow[do+1] = rv, rv
					dRow[do+2], dRow[do+3] = gv, gv
					dRow[do+4], dRow[do+5] = bv, bv
					dRow[do+6], dRow[do+7] = av, av
				}
			}
			return nil
		})
	case *planarTIFFImage:
		if src.alpha == 1 || src.depth > 8 || len(src.palette) != 0 {
			return false, nil
		}
		if src.cmyk && (components != 4 || !src.defaultDotRange) {
			return false, nil
		}
		if !src.cmyk && (src.gray || components != 3) {
			return false, nil
		}
		hasAlpha := src.alpha != 0
		minY := bounds.Min.Y
		return true, parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			srcRow := make([]byte, w*components)
			rgbRow := make([]byte, w*3)
			var alphaRow []byte
			if hasAlpha {
				alphaRow = make([]byte, w)
			}
			for rowIdx := y0; rowIdx < y1; rowIdx++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				src.sampleColorRow8(srcRow, alphaRow, minY+rowIdx, components)
				if err := conv.ConvertRow(rgbRow, srcRow); err != nil {
					return err
				}
				dRow := result.Pix[rowIdx*result.Stride:]
				if hasAlpha {
					for x := range w {
						so, do := x*3, x*8
						rv, gv, bv, av := rgbRow[so], rgbRow[so+1], rgbRow[so+2], alphaRow[x]
						dRow[do], dRow[do+1] = rv, rv
						dRow[do+2], dRow[do+3] = gv, gv
						dRow[do+4], dRow[do+5] = bv, bv
						dRow[do+6], dRow[do+7] = av, av
					}
				} else {
					for x := range w {
						so, do := x*3, x*8
						rv, gv, bv := rgbRow[so], rgbRow[so+1], rgbRow[so+2]
						dRow[do], dRow[do+1] = rv, rv
						dRow[do+2], dRow[do+3] = gv, gv
						dRow[do+4], dRow[do+5] = bv, bv
						dRow[do+6], dRow[do+7] = 0xff, 0xff
					}
				}
			}
			return nil
		})
	}
	return false, nil
}

// srgbToLinear 将归一化sRGB分量转为线性光，八位量化输入直接查表
// 入参: value 归一化sRGB分量
// 返回: float64 线性光分量
func srgbToLinear(value float64) float64 {
	index := int(math.Round(value * 255))
	if index >= 0 && index <= 255 && math.Abs(value-float64(index)/255) <= 1e-12 {
		return srgbLinearTable[index]
	}
	if value <= 0.04045 {
		return value / 12.92
	}
	return math.Pow((value+0.055)/1.055, 2.4)
}

// isEightBitRGBModel 判断颜色模型是否为八位RGB或八位调色板模型
// 入参: model 颜色模型
// 返回: bool 是否为八位RGB模型
func isEightBitRGBModel(model color.Model) bool {
	if palette, ok := model.(color.Palette); ok {
		for _, value := range palette {
			switch value.(type) {
			case color.RGBA, color.NRGBA, color.Gray, color.Alpha, color.CMYK, color.YCbCr, color.NYCbCrA:
			default:
				pixel := color.NRGBA64Model.Convert(value).(color.NRGBA64)
				if pixel.R%257 != 0 || pixel.G%257 != 0 || pixel.B%257 != 0 || pixel.A%257 != 0 {
					return false
				}
			}
		}
		return true
	}
	return model == color.RGBAModel || model == color.NRGBAModel || model == color.YCbCrModel || model == color.NYCbCrAModel
}

// isEightBitRGBImage 判断解码像素是否为可直接短路的八位RGB图像
// 入参: source 解码图像
// 返回: bool 是否为八位RGB图像
func isEightBitRGBImage(source image.Image) bool {
	switch src := source.(type) {
	case *image.RGBA, *image.NRGBA, *image.YCbCr, *image.NYCbCrA:
		return true
	case *image.Paletted:
		return !HighPrecision(src)
	case *planarTIFFImage:
		return !src.gray && !src.cmyk && src.depth <= 8
	default:
		return false
	}
}

// isEquivalentSRGBSpace 判断三通道颜色空间在八位量化容差内是否等价于标准sRGB并复用缓存结果
// 入参: profile 颜色空间, linearSRGB 是否先解码sRGB传递函数
// 返回: bool 是否与标准sRGB等价
func isEquivalentSRGBSpace(profile *pdfgo.ColorSpace, linearSRGB bool) bool {
	return cachedEquivalentSRGB(profile, linearSRGB)
}

// computeEquivalentSRGBSpace 抽样校验三通道颜色空间在八位量化容差内是否等价于标准sRGB
// 入参: profile 颜色空间, linearSRGB 是否先解码sRGB传递函数
// 返回: bool 是否与标准sRGB等价
func computeEquivalentSRGBSpace(profile *pdfgo.ColorSpace, linearSRGB bool) bool {
	if profile == nil || profile.Components() != 3 {
		return false
	}
	intent := profile.DefaultIntent()
	if intent != "" && intent != "RelativeColorimetric" {
		return false
	}
	if !linearSRGB && !profile.SRGBEquivalent() {
		return false
	}
	const tolerance = 0.49 / 255
	check := func(r, g, b uint8) bool {
		in := [3]float64{float64(r) / 255, float64(g) / 255, float64(b) / 255}
		if linearSRGB {
			in = [3]float64{srgbLinearTable[r], srgbLinearTable[g], srgbLinearTable[b]}
		}
		out, err := profile.SRGB(in[:], intent)
		if err != nil {
			return false
		}
		return math.Abs(out[0]-float64(r)/255) <= tolerance && math.Abs(out[1]-float64(g)/255) <= tolerance && math.Abs(out[2]-float64(b)/255) <= tolerance
	}
	for channel := range 3 {
		for i := range 256 {
			var c [3]uint8
			c[channel] = uint8(i)
			if !check(c[0], c[1], c[2]) {
				return false
			}
		}
	}
	steps := [5]uint8{0, 64, 128, 191, 255}
	for _, r := range steps {
		for _, g := range steps {
			for _, b := range steps {
				if !check(r, g, b) {
					return false
				}
			}
		}
	}
	return true
}
