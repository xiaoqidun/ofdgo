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
	"compress/zlib"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"sync"

	"github.com/xiaoqidun/gfxgo"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	"github.com/xiaoqidun/pdfgo"
)

// PDF图像导出像素与单缓冲分配上限，防止恶意超大尺寸触发内存耗尽或32位乘法溢出
const (
	maxExportImagePixels       uint64 = 128 << 20
	maxExportImageResizePixels uint64 = 16 << 20
	maxExportImageBuffer       uint64 = 256 << 20
)

// EncodedImageStream 保存已编码待流式写出的PDF图像及可选软蒙版数据
type EncodedImageStream struct {
	Dict      pdfgo.Dictionary
	Data      []byte
	SMaskDict pdfgo.Dictionary
	SMaskData []byte
}

// rgba8ProbeResult 保存8位RGBA图像零分配单遍扫描得到的色彩、透明度与预测器特征
type rgba8ProbeResult struct {
	hasAlpha      bool
	isGray        bool
	isBinary      bool
	alphaBinary   bool
	rgbPreferUp   bool
	alphaPreferUp bool
}

// pdfImageZlibPools 按zlib压缩级别复用预测器流式压缩写入器
var pdfImageZlibPools [12]sync.Pool

// EncodeRawImageStream 按压缩配置编码直通JPEG、JPX或JBIG2原始流，无更小候选时零重编码直通
// 入参: ctx 取消上下文, raw 原始图像流, compression 压缩配置, target 目标降采样尺寸
// 返回: EncodedImageStream 编码结果, error 编码或取消错误
func EncodeRawImageStream(ctx context.Context, raw *RawImage, compression pdfgo.CompressionOptions, target image.Point) (EncodedImageStream, error) {
	if err := ctx.Err(); err != nil {
		return EncodedImageStream{}, err
	}
	data := raw.Data
	width, height := raw.Width, raw.Height
	bpc := raw.BitsPerComponent
	colorSpace := raw.ColorSpace
	filter := raw.Filter
	if filter == "DCTDecode" && compression.Mode != pdfgo.CompressionUnchanged {
		if compression.Mode == pdfgo.CompressionLossless {
			if optimized, err := pdfgo.OptimizeJPEG(ctx, data); err == nil && len(optimized) < len(data) {
				data = optimized
			}
		} else if compression.Mode == pdfgo.CompressionLossy {
			needsResize := target.X > 0 && target.Y > 0 && (target.X < width || target.Y < height)
			cfg, cfgErr := jpeg.DecodeConfig(bytes.NewReader(data))
			if cfgErr == nil && checkImagePixels(cfg.Width, cfg.Height) == nil && (!needsResize || checkImagePixels(target.X, target.Y) == nil) {
				decoded, err := jpeg.Decode(bytes.NewReader(data))
				if err == nil {
					candidateImg := decoded
					if needsResize {
						if resized, rerr := pdfgo.ResizeImage(ctx, decoded, target); rerr == nil && resized != nil {
							candidateImg = resized
						}
					}
					var jbuf bytes.Buffer
					if jerr := gfxgo.EncodeJPEGContext(ctx, &jbuf, candidateImg, gfxgo.JPEGEncodeOptions{Quality: compression.ImageQuality(), OptimizeCoding: true}); jerr == nil {
						cand := jbuf.Bytes()
						if len(cand) < len(data) {
							data = cand
							b := candidateImg.Bounds()
							width, height = b.Dx(), b.Dy()
							if _, ok := candidateImg.(*image.Gray); ok {
								colorSpace = "DeviceGray"
							} else {
								colorSpace = "DeviceRGB"
							}
							bpc = 8
						}
					}
				}
			}
		}
	}
	dict := pdfgo.Dictionary{
		"Type":    pdfgo.Name("XObject"),
		"Subtype": pdfgo.Name("Image"),
		"Width":   pdfgo.Integer(width),
		"Height":  pdfgo.Integer(height),
		"Filter":  pdfgo.Name(filter),
	}
	setImageDictInterpolate(dict, bpc, filter, raw.Interpolate)
	if bpc > 0 {
		dict["BitsPerComponent"] = pdfgo.Integer(bpc)
	}
	if raw.ColorSpaceObj != nil {
		dict["ColorSpace"] = raw.ColorSpaceObj
	} else if colorSpace != "" {
		dict["ColorSpace"] = pdfgo.Name(colorSpace)
	}
	if len(raw.DecodeParms) > 0 {
		dict["DecodeParms"] = raw.DecodeParms
	}
	return EncodedImageStream{Dict: dict, Data: data}, ctx.Err()
}

// EncodePDFImageStreamInterpolate 按插值开关将图像编码为PDF图像流及可选软蒙版
// 入参: ctx 取消上下文, src 源图像, compression 压缩配置, target 目标降采样尺寸, level zlib级别, interpolate 可选插值开关
// 返回: EncodedImageStream 编码结果, error 解码、编码或取消错误
func EncodePDFImageStreamInterpolate(ctx context.Context, src image.Image, compression pdfgo.CompressionOptions, target image.Point, level int, interpolate *bool) (EncodedImageStream, error) {
	if err := ctx.Err(); err != nil {
		return EncodedImageStream{}, err
	}
	if src == nil {
		return EncodedImageStream{}, fmt.Errorf("PDF output image pixel bounds differ")
	}
	origBounds := src.Bounds()
	origW, origH := origBounds.Dx(), origBounds.Dy()
	if origW <= 0 || origH <= 0 {
		return EncodedImageStream{}, fmt.Errorf("PDF output image pixel bounds differ")
	}
	lossy := compression.Mode == pdfgo.CompressionLossy
	oversized := checkImagePixels(origW, origH) != nil
	pixels, err := decodeExportImage(ctx, src, lossy && !oversized)
	if err != nil {
		return EncodedImageStream{}, err
	}
	b := pixels.Bounds()
	w, h := b.Dx(), b.Dy()
	resizeTarget := target
	if checkImagePixels(w, h) != nil {
		if resizeTarget.X <= 0 || resizeTarget.Y <= 0 || checkImagePixels(resizeTarget.X, resizeTarget.Y) != nil || uint64(resizeTarget.X)*uint64(resizeTarget.Y) > maxExportImageResizePixels {
			resizeTarget = fitExportImagePixels(w, h, maxExportImageResizePixels)
		}
	}
	if resizeTarget.X > 0 && resizeTarget.Y > 0 && (resizeTarget.X < w || resizeTarget.Y < h) {
		if err := checkImagePixels(resizeTarget.X, resizeTarget.Y); err != nil {
			return EncodedImageStream{}, err
		}
		resized, rerr := pdfgo.ResizeImage(ctx, pixels, resizeTarget)
		if rerr != nil {
			return EncodedImageStream{}, rerr
		}
		pixels = resized
		b = pixels.Bounds()
		w, h = b.Dx(), b.Dy()
		if checkImagePixels(w, h) != nil {
			fallback := fitExportImagePixels(w, h, maxExportImageResizePixels)
			resized, rerr = pdfgo.ResizeImage(ctx, pixels, fallback)
			if rerr != nil {
				return EncodedImageStream{}, rerr
			}
			pixels = resized
			b = pixels.Bounds()
			w, h = b.Dx(), b.Dy()
		}
	}
	if err := checkImagePixels(w, h); err != nil {
		return EncodedImageStream{}, err
	}
	if lossy && oversized {
		pixels, err = normalizeLossyImage(ctx, pixels)
		if err != nil {
			return EncodedImageStream{}, err
		}
		b = pixels.Bounds()
		w, h = b.Dx(), b.Dy()
	}
	tryBoth := compression.Mode == pdfgo.CompressionLossless
	switch img := pixels.(type) {
	case *image.CMYK:
		return encodeCMYKPDFImage(ctx, img, level, tryBoth, interpolate)
	case *image.Gray16:
		if !lossy && gray16Needs16Bit(img) {
			return encodeGray16PDFImage(ctx, img, level, tryBoth, interpolate)
		}
	case *image.NRGBA64:
		if !lossy && nrgba64Needs16Bit(img) {
			return encodeNRGBA64PDFImage(ctx, img, level, tryBoth, interpolate)
		}
	}
	if !lossy && (pixels.ColorModel() == color.NRGBA64Model || pixels.ColorModel() == color.RGBA64Model) {
		if n64, ok := pixels.(interface{ NRGBA64At(int, int) color.NRGBA64 }); ok {
			if has16BitPrecision(ctx, b, n64) {
				return encodeGeneric16PDFImage(ctx, b, n64, level, tryBoth, interpolate)
			}
		}
	}
	return encode8BitPDFImage(ctx, pixels, compression, level, interpolate)
}

// TargetImageSize 按图像在页面上的毫米渲染尺寸与目标DPI计算降采样像素尺寸
// 入参: widthMM 渲染宽度(毫米), heightMM 渲染高度(毫米), dpi 目标DPI
// 返回: image.Point 目标像素尺寸，无需降采样或超限时为零值
func TargetImageSize(widthMM, heightMM float64, dpi int) image.Point {
	if dpi <= 0 || !finite(widthMM) || !finite(heightMM) || widthMM <= 0 || heightMM <= 0 {
		return image.Point{}
	}
	fw := math.Ceil(widthMM * float64(dpi) / 25.4)
	fh := math.Ceil(heightMM * float64(dpi) / 25.4)
	if !finite(fw) || !finite(fh) || fw <= 0 || fh <= 0 || fw > float64(math.MaxInt32) || fh > float64(math.MaxInt32) {
		return image.Point{}
	}
	tw, th := max(1, int(fw)), max(1, int(fh))
	if checkImagePixels(tw, th) != nil {
		return image.Point{}
	}
	return image.Point{X: tw, Y: th}
}

// fitExportImagePixels 按像素上限等比计算安全降采样目标尺寸
// 入参: w 原宽, h 原高, limit 像素上限
// 返回: image.Point 目标尺寸
func fitExportImagePixels(w, h int, limit uint64) image.Point {
	if w <= 0 || h <= 0 || limit == 0 {
		return image.Point{}
	}
	scale := math.Sqrt(float64(limit) / (float64(w) * float64(h)))
	if !finite(scale) || scale >= 1 {
		return image.Point{X: w, Y: h}
	}
	tw := max(1, int(math.Floor(float64(w)*scale)))
	th := max(1, int(math.Floor(float64(h)*scale)))
	for uint64(tw)*uint64(th) > limit && (tw > 1 || th > 1) {
		if tw >= th && tw > 1 {
			tw--
		} else if th > 1 {
			th--
		}
	}
	return image.Point{X: tw, Y: th}
}

// checkImagePixels 校验图像宽高为正且像素总量不溢出、不超过导出像素上限
// 入参: w 宽度, h 高度
// 返回: error 尺寸非法或超限错误
func checkImagePixels(w, h int) error {
	if w <= 0 || h <= 0 {
		return fmt.Errorf("PDF output image pixel bounds differ")
	}
	uw, uh := uint64(w), uint64(h)
	if uw > maxExportImagePixels/uh {
		return fmt.Errorf("PDF image pixels exceed limit")
	}
	return nil
}

// checkedSampleBytes 用64位除法校验并计算样本缓冲区字节数，防止32位乘法溢出与超额内存分配
// 入参: w 宽度, h 高度, bytesPerPixel 单像素字节数
// 返回: int 总字节数, error 尺寸或内存预算错误
func checkedSampleBytes(w, h, bytesPerPixel int) (int, error) {
	if err := checkImagePixels(w, h); err != nil {
		return 0, err
	}
	if bytesPerPixel <= 0 {
		return 0, fmt.Errorf("invalid PDF image sample bytes")
	}
	limit := min(maxExportImageBuffer, uint64(math.MaxInt))
	uw, uh, ub := uint64(w), uint64(h), uint64(bytesPerPixel)
	if uw > limit/ub || uh > limit/(uw*ub) {
		return 0, fmt.Errorf("PDF image buffer exceeds limit")
	}
	return int(uw * uh * ub), nil
}

// encodeCMYKPDFImage 将CMYK图像按原始四通道无损编码为PDF图像流，连续步幅零拷贝复用像素
// 入参: ctx 取消上下文, img CMYK图像, level zlib级别, tryBoth 是否双压择优, interpolate 可选插值开关
// 返回: EncodedImageStream 编码结果, error 压缩或取消错误
func encodeCMYKPDFImage(ctx context.Context, img *image.CMYK, level int, tryBoth bool, interpolate *bool) (EncodedImageStream, error) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	rawSize, err := checkedSampleBytes(w, h, 4)
	if err != nil {
		return EncodedImageStream{}, err
	}
	var raw []byte
	start := img.PixOffset(b.Min.X, b.Min.Y)
	if img.Stride == w*4 && start >= 0 && start+rawSize <= len(img.Pix) {
		raw = img.Pix[start : start+rawSize]
	} else {
		raw = make([]byte, rawSize)
		for y := range h {
			if err := ctx.Err(); err != nil {
				return EncodedImageStream{}, err
			}
			srcRow := img.Pix[img.PixOffset(b.Min.X, b.Min.Y+y):]
			copy(raw[y*w*4:(y+1)*w*4], srcRow[:w*4])
		}
	}
	data, parms, err := compressImageSamples(raw, w, h, 4, 8, level, tryBoth)
	if err != nil {
		return EncodedImageStream{}, err
	}
	dict := makeImageDict(w, h, "DeviceCMYK", 8, "FlateDecode", parms, interpolate)
	return EncodedImageStream{Dict: dict, Data: data}, nil
}

// encodeGray16PDFImage 保留16位灰度精度编码为PDF图像流，连续步幅零拷贝复用像素
// 入参: ctx 取消上下文, img 16位灰度图, level zlib级别, tryBoth 是否双压择优, interpolate 可选插值开关
// 返回: EncodedImageStream 编码结果, error 压缩或取消错误
func encodeGray16PDFImage(ctx context.Context, img *image.Gray16, level int, tryBoth bool, interpolate *bool) (EncodedImageStream, error) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	rawSize, err := checkedSampleBytes(w, h, 2)
	if err != nil {
		return EncodedImageStream{}, err
	}
	var raw []byte
	start := img.PixOffset(b.Min.X, b.Min.Y)
	if img.Stride == w*2 && start >= 0 && start+rawSize <= len(img.Pix) {
		raw = img.Pix[start : start+rawSize]
	} else {
		raw = make([]byte, rawSize)
		for y := range h {
			if err := ctx.Err(); err != nil {
				return EncodedImageStream{}, err
			}
			srcRow := img.Pix[img.PixOffset(b.Min.X, b.Min.Y+y):]
			copy(raw[y*w*2:(y+1)*w*2], srcRow[:w*2])
		}
	}
	data, parms, err := compressImageSamples(raw, w, h, 1, 16, level, tryBoth)
	if err != nil {
		return EncodedImageStream{}, err
	}
	dict := makeImageDict(w, h, "DeviceGray", 16, "FlateDecode", parms, interpolate)
	return EncodedImageStream{Dict: dict, Data: data}, nil
}

// encodeNRGBA64PDFImage 保留16位非预乘RGB与软蒙版精度编码为PDF图像流
// 入参: ctx 取消上下文, img 16位非预乘图, level zlib级别, tryBoth 是否双压择优, interpolate 可选插值开关
// 返回: EncodedImageStream 编码结果, error 压缩或取消错误
func encodeNRGBA64PDFImage(ctx context.Context, img *image.NRGBA64, level int, tryBoth bool, interpolate *bool) (EncodedImageStream, error) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if _, err := checkedSampleBytes(w, h, 8); err != nil {
		return EncodedImageStream{}, err
	}
	rgb := make([]byte, w*h*6)
	alpha := make([]byte, w*h*2)
	hasAlpha := false
	for y := range h {
		if err := ctx.Err(); err != nil {
			return EncodedImageStream{}, err
		}
		srcRow := img.Pix[img.PixOffset(b.Min.X, b.Min.Y+y):]
		rgbRow := rgb[y*w*6:]
		aRow := alpha[y*w*2:]
		for x := range w {
			si, ri, ai := x*8, x*6, x*2
			aHi, aLo := srcRow[si+6], srcRow[si+7]
			if aHi != 255 || aLo != 255 {
				hasAlpha = true
			}
			aRow[ai], aRow[ai+1] = aHi, aLo
			if aHi != 0 || aLo != 0 {
				copy(rgbRow[ri:ri+6], srcRow[si:si+6])
			}
		}
	}
	rgbData, rgbParms, err := compressImageSamples(rgb, w, h, 3, 16, level, tryBoth)
	if err != nil {
		return EncodedImageStream{}, err
	}
	res := EncodedImageStream{
		Dict: makeImageDict(w, h, "DeviceRGB", 16, "FlateDecode", rgbParms, interpolate),
		Data: rgbData,
	}
	if hasAlpha {
		aData, aParms, err := compressImageSamples(alpha, w, h, 1, 16, level, tryBoth)
		if err != nil {
			return EncodedImageStream{}, err
		}
		res.SMaskDict = makeImageDict(w, h, "DeviceGray", 16, "FlateDecode", aParms, interpolate)
		res.SMaskData = aData
	}
	return res, nil
}

// encodeGeneric16PDFImage 保留任意16位非预乘图像视图精度编码为PDF图像流
// 入参: ctx 取消上下文, b 图像范围, src 16位像素访问器, level zlib级别, tryBoth 是否双压择优, interpolate 可选插值开关
// 返回: EncodedImageStream 编码结果, error 压缩或取消错误
func encodeGeneric16PDFImage(ctx context.Context, b image.Rectangle, src interface{ NRGBA64At(int, int) color.NRGBA64 }, level int, tryBoth bool, interpolate *bool) (EncodedImageStream, error) {
	w, h := b.Dx(), b.Dy()
	if _, err := checkedSampleBytes(w, h, 8); err != nil {
		return EncodedImageStream{}, err
	}
	rgb := make([]byte, w*h*6)
	alpha := make([]byte, w*h*2)
	hasAlpha := false
	for y := range h {
		if err := ctx.Err(); err != nil {
			return EncodedImageStream{}, err
		}
		rgbRow := rgb[y*w*6:]
		aRow := alpha[y*w*2:]
		for x := range w {
			c := src.NRGBA64At(b.Min.X+x, b.Min.Y+y)
			if c.A != 65535 {
				hasAlpha = true
			}
			ai := x * 2
			aRow[ai], aRow[ai+1] = byte(c.A>>8), byte(c.A)
			if c.A != 0 {
				ri := x * 6
				rgbRow[ri], rgbRow[ri+1] = byte(c.R>>8), byte(c.R)
				rgbRow[ri+2], rgbRow[ri+3] = byte(c.G>>8), byte(c.G)
				rgbRow[ri+4], rgbRow[ri+5] = byte(c.B>>8), byte(c.B)
			}
		}
	}
	rgbData, rgbParms, err := compressImageSamples(rgb, w, h, 3, 16, level, tryBoth)
	if err != nil {
		return EncodedImageStream{}, err
	}
	res := EncodedImageStream{
		Dict: makeImageDict(w, h, "DeviceRGB", 16, "FlateDecode", rgbParms, interpolate),
		Data: rgbData,
	}
	if hasAlpha {
		aData, aParms, err := compressImageSamples(alpha, w, h, 1, 16, level, tryBoth)
		if err != nil {
			return EncodedImageStream{}, err
		}
		res.SMaskDict = makeImageDict(w, h, "DeviceGray", 16, "FlateDecode", aParms, interpolate)
		res.SMaskData = aData
	}
	return res, nil
}

// encode8BitPDFImage 单遍提取8位颜色与透明度样本，按压缩档位择优输出二值、灰度、RGB或JPEG流
// 入参: ctx 取消上下文, pixels 源图像像素, compression 压缩配置, level zlib级别, interpolate 可选插值开关
// 返回: EncodedImageStream 编码结果, error 编码或取消错误
func encode8BitPDFImage(ctx context.Context, pixels image.Image, compression pdfgo.CompressionOptions, level int, interpolate *bool) (EncodedImageStream, error) {
	b := pixels.Bounds()
	w, h := b.Dx(), b.Dy()
	if _, err := checkedSampleBytes(w, h, 4); err != nil {
		return EncodedImageStream{}, err
	}
	n := w * h
	tryBoth := compression.Mode == pdfgo.CompressionLossless
	if src, ok := pixels.(*image.Gray); ok {
		var gray []byte
		start := src.PixOffset(b.Min.X, b.Min.Y)
		isBinary := true
		if src.Stride == w && start >= 0 && start+n <= len(src.Pix) {
			gray = src.Pix[start : start+n]
			for y := range h {
				if err := ctx.Err(); err != nil {
					return EncodedImageStream{}, err
				}
				row := gray[y*w : (y+1)*w]
				for _, v := range row {
					if v != 0 && v != 255 {
						isBinary = false
						break
					}
				}
				if !isBinary {
					break
				}
			}
		} else {
			gray = make([]byte, n)
			for y := range h {
				if err := ctx.Err(); err != nil {
					return EncodedImageStream{}, err
				}
				srcRow := src.Pix[src.PixOffset(b.Min.X, b.Min.Y+y) : src.PixOffset(b.Min.X, b.Min.Y+y)+w]
				dstRow := gray[y*w : (y+1)*w]
				copy(dstRow, srcRow)
				if isBinary {
					for _, v := range srcRow {
						if v != 0 && v != 255 {
							isBinary = false
							break
						}
					}
				}
			}
		}
		if isBinary {
			packed := pack1BitSamples(gray, w, h)
			comp, _, err := pdfgo.CompressFlate(nil, nil, level, packed)
			if err != nil {
				return EncodedImageStream{}, err
			}
			return EncodedImageStream{Dict: makeImageDict(w, h, "DeviceGray", 1, "FlateDecode", nil, interpolate), Data: comp}, nil
		}
		comp, parms, err := compressImageSamples(gray, w, h, 1, 8, level, tryBoth)
		if err != nil {
			return EncodedImageStream{}, err
		}
		mainData := comp
		mainDict := makeImageDict(w, h, "DeviceGray", 8, "FlateDecode", parms, interpolate)
		if compression.Mode == pdfgo.CompressionLossy {
			grayImg := &image.Gray{Pix: gray, Stride: w, Rect: image.Rect(0, 0, w, h)}
			if jpg, ok := tryLossyJPEG(ctx, grayImg, compression.ImageQuality(), len(mainData)); ok {
				mainData = jpg
				mainDict = makeImageDict(w, h, "DeviceGray", 8, "DCTDecode", nil, interpolate)
			}
		}
		return EncodedImageStream{Dict: mainDict, Data: mainData}, nil
	}
	switch pixels.(type) {
	case *image.NRGBA, *image.RGBA:
		return encodeRGBA8Streaming(ctx, pixels, compression, level, interpolate)
	}
	rgb := make([]byte, n*3)
	var alpha []byte
	hasAlpha := false
	isGray := true
	isBinary := true
	alphaBinary := true
	ensureAlpha := func(pos int) {
		if alpha == nil {
			alpha = make([]byte, n)
			for i := range pos {
				alpha[i] = 255
			}
		}
	}
	for y := range h {
		if err := ctx.Err(); err != nil {
			return EncodedImageStream{}, err
		}
		dstOff := y * w
		for x := range w {
			if x&4095 == 4095 {
				if err := ctx.Err(); err != nil {
					return EncodedImageStream{}, err
				}
			}
			c := baseimage.NRGBAAt(pixels, b.Min.X+x, b.Min.Y+y)
			idx := dstOff + x
			if c.A != 255 {
				if !hasAlpha {
					ensureAlpha(idx)
					hasAlpha = true
				}
				if c.A != 0 {
					alphaBinary = false
				}
				alpha[idx] = c.A
			} else if hasAlpha {
				alpha[idx] = 255
			}
			if c.A != 0 {
				ri := idx * 3
				rgb[ri], rgb[ri+1], rgb[ri+2] = c.R, c.G, c.B
				if c.R != c.G || c.G != c.B {
					isGray = false
					isBinary = false
				} else if c.R != 0 && c.R != 255 {
					isBinary = false
				}
			}
		}
	}
	var mainData []byte
	var mainDict pdfgo.Dictionary
	if isGray {
		for i := range n {
			rgb[i] = rgb[i*3]
		}
		gray := rgb[:n]
		if isBinary {
			packed := pack1BitSamples(gray, w, h)
			comp, _, err := pdfgo.CompressFlate(nil, nil, level, packed)
			if err != nil {
				return EncodedImageStream{}, err
			}
			mainData = comp
			mainDict = makeImageDict(w, h, "DeviceGray", 1, "FlateDecode", nil, interpolate)
		} else {
			comp, parms, err := compressImageSamples(gray, w, h, 1, 8, level, tryBoth)
			if err != nil {
				return EncodedImageStream{}, err
			}
			mainData = comp
			mainDict = makeImageDict(w, h, "DeviceGray", 8, "FlateDecode", parms, interpolate)
			if compression.Mode == pdfgo.CompressionLossy && !hasAlpha {
				grayImg := &image.Gray{Pix: gray, Stride: w, Rect: image.Rect(0, 0, w, h)}
				if jpg, ok := tryLossyJPEG(ctx, grayImg, compression.ImageQuality(), len(mainData)); ok {
					mainData = jpg
					mainDict = makeImageDict(w, h, "DeviceGray", 8, "DCTDecode", nil, interpolate)
				}
			}
		}
	} else {
		comp, parms, err := compressImageSamples(rgb, w, h, 3, 8, level, tryBoth)
		if err != nil {
			return EncodedImageStream{}, err
		}
		mainData = comp
		mainDict = makeImageDict(w, h, "DeviceRGB", 8, "FlateDecode", parms, interpolate)
		if compression.Mode == pdfgo.CompressionLossy && !hasAlpha {
			if jpg, ok := tryLossyJPEG(ctx, pixels, compression.ImageQuality(), len(mainData)); ok {
				mainData = jpg
				mainDict = makeImageDict(w, h, "DeviceRGB", 8, "DCTDecode", nil, interpolate)
			}
		}
	}
	res := EncodedImageStream{Dict: mainDict, Data: mainData}
	if hasAlpha {
		if alphaBinary {
			packed := pack1BitSamples(alpha, w, h)
			comp, _, err := pdfgo.CompressFlate(nil, nil, level, packed)
			if err != nil {
				return EncodedImageStream{}, err
			}
			res.SMaskDict = makeImageDict(w, h, "DeviceGray", 1, "FlateDecode", nil, interpolate)
			res.SMaskData = comp
		} else {
			comp, parms, err := compressImageSamples(alpha, w, h, 1, 8, level, tryBoth)
			if err != nil {
				return EncodedImageStream{}, err
			}
			res.SMaskDict = makeImageDict(w, h, "DeviceGray", 8, "FlateDecode", parms, interpolate)
			res.SMaskData = comp
		}
	}
	return res, nil
}

// acquireImageZlibWriter 从对象池借用并绑定目标缓冲的zlib压缩写入器
// 入参: dst 输出缓冲, level zlib压缩级别
// 返回: *zlib.Writer 压缩写入器, int 池槽位, error 级别错误
func acquireImageZlibWriter(dst io.Writer, level int) (*zlib.Writer, int, error) {
	slot := zlibPoolSlot(level)
	if slot >= 0 {
		if cached := pdfImageZlibPools[slot].Get(); cached != nil {
			zw := cached.(*zlib.Writer)
			zw.Reset(dst)
			return zw, slot, nil
		}
	}
	zw, err := zlib.NewWriterLevel(dst, level)
	if err != nil {
		return nil, -1, err
	}
	return zw, slot, nil
}

// releaseImageZlibWriter 将已关闭的zlib压缩写入器解除输出引用并归还对象池
// 入参: zw 压缩写入器, slot 池槽位
func releaseImageZlibWriter(zw *zlib.Writer, slot int) {
	if zw == nil || slot < 0 {
		return
	}
	zw.Reset(io.Discard)
	pdfImageZlibPools[slot].Put(zw)
}

// extractRGBA8Row 将*image.NRGBA或*image.RGBA单行像素分离为非预乘RGB与Alpha行缓冲
// 入参: pixels 源图像, y 行号, w 宽度, isNRGBA 是否为NRGBA, rgbDst RGB目标行, aDst Alpha目标行
func extractRGBA8Row(pixels image.Image, y, w int, isNRGBA bool, rgbDst, aDst []byte) {
	if isNRGBA {
		src := pixels.(*image.NRGBA)
		b := src.Bounds()
		srcRow := src.Pix[src.PixOffset(b.Min.X, b.Min.Y+y):]
		for x := range w {
			si, ri := x*4, x*3
			a := srcRow[si+3]
			if aDst != nil {
				aDst[x] = a
			}
			if a != 0 {
				rgbDst[ri], rgbDst[ri+1], rgbDst[ri+2] = srcRow[si], srcRow[si+1], srcRow[si+2]
			} else {
				rgbDst[ri], rgbDst[ri+1], rgbDst[ri+2] = 0, 0, 0
			}
		}
		return
	}
	src := pixels.(*image.RGBA)
	b := src.Bounds()
	srcRow := src.Pix[src.PixOffset(b.Min.X, b.Min.Y+y):]
	for x := range w {
		si, ri := x*4, x*3
		pr, pg, pb, a := srcRow[si], srcRow[si+1], srcRow[si+2], srcRow[si+3]
		if aDst != nil {
			aDst[x] = a
		}
		if a == 255 {
			rgbDst[ri], rgbDst[ri+1], rgbDst[ri+2] = pr, pg, pb
		} else if a != 0 {
			ua := uint32(a)
			half := ua >> 1
			rgbDst[ri] = byte(min(255, (uint32(pr)*255+half)/ua))
			rgbDst[ri+1] = byte(min(255, (uint32(pg)*255+half)/ua))
			rgbDst[ri+2] = byte(min(255, (uint32(pb)*255+half)/ua))
		} else {
			rgbDst[ri], rgbDst[ri+1], rgbDst[ri+2] = 0, 0, 0
		}
	}
}

// probeRGBA8Image 零分配单遍扫描8位RGBA图像，检测灰度、二值、透明通道与PNG Up预测器收益
// 入参: ctx 取消上下文, pixels 源*image.NRGBA或*image.RGBA
// 返回: rgba8ProbeResult 探测结果, error 取消错误
func probeRGBA8Image(ctx context.Context, pixels image.Image) (rgba8ProbeResult, error) {
	b := pixels.Bounds()
	w, h := b.Dx(), b.Dy()
	res := rgba8ProbeResult{isGray: true, isBinary: true, alphaBinary: true}
	stepY := max(1, h/32)
	var rgbPlain, rgbUp, aPlain, aUp uint64
	absI8 := func(v byte) uint64 {
		d := int(int8(v))
		if d < 0 {
			d = -d
		}
		return uint64(d)
	}
	if src, ok := pixels.(*image.NRGBA); ok {
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return res, err
				}
			}
			row := src.Pix[src.PixOffset(b.Min.X, b.Min.Y+y):]
			samplePred := h > 1 && y > 0 && (y-1)%stepY == 0
			var prevRow []byte
			if samplePred {
				prevRow = src.Pix[src.PixOffset(b.Min.X, b.Min.Y+y-1):]
			}
			for x := range w {
				si := x * 4
				r, g, bl, a := row[si], row[si+1], row[si+2], row[si+3]
				if a != 255 {
					res.hasAlpha = true
					if a != 0 {
						res.alphaBinary = false
					}
				}
				if a != 0 && (res.isGray || res.isBinary) {
					if r != g || g != bl {
						res.isGray = false
						res.isBinary = false
					} else if r != 0 && r != 255 {
						res.isBinary = false
					}
				}
				if samplePred && x&7 == 0 {
					var pr, pa byte
					if prevRow[si+3] != 0 {
						pr = prevRow[si]
					}
					pa = prevRow[si+3]
					curR := byte(0)
					if a != 0 {
						curR = r
					}
					rgbPlain += absI8(curR)
					rgbUp += absI8(curR - pr)
					aPlain += absI8(a)
					aUp += absI8(a - pa)
				}
			}
		}
	} else {
		src := pixels.(*image.RGBA)
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return res, err
				}
			}
			row := src.Pix[src.PixOffset(b.Min.X, b.Min.Y+y):]
			samplePred := h > 1 && y > 0 && (y-1)%stepY == 0
			var prevRow []byte
			if samplePred {
				prevRow = src.Pix[src.PixOffset(b.Min.X, b.Min.Y+y-1):]
			}
			for x := range w {
				si := x * 4
				pr, pg, pb, a := row[si], row[si+1], row[si+2], row[si+3]
				if a != 255 {
					res.hasAlpha = true
					if a != 0 {
						res.alphaBinary = false
					}
				}
				var r byte
				if a == 255 {
					r = pr
					if res.isGray || res.isBinary {
						if pr != pg || pg != pb {
							res.isGray = false
							res.isBinary = false
						} else if pr != 0 && pr != 255 {
							res.isBinary = false
						}
					}
				} else if a != 0 {
					ua := uint32(a)
					half := ua >> 1
					r = byte(min(255, (uint32(pr)*255+half)/ua))
					if res.isGray || res.isBinary {
						g := byte(min(255, (uint32(pg)*255+half)/ua))
						bl := byte(min(255, (uint32(pb)*255+half)/ua))
						if r != g || g != bl {
							res.isGray = false
							res.isBinary = false
						} else if r != 0 && r != 255 {
							res.isBinary = false
						}
					}
				}
				if samplePred && x&7 == 0 {
					var prevR byte
					pa := prevRow[si+3]
					if pa == 255 {
						prevR = prevRow[si]
					} else if pa != 0 {
						prevR = byte(min(255, (uint32(prevRow[si])*255+uint32(pa)/2)/uint32(pa)))
					}
					rgbPlain += absI8(r)
					rgbUp += absI8(r - prevR)
					aPlain += absI8(a)
					aUp += absI8(a - pa)
				}
			}
		}
	}
	res.rgbPreferUp = h > 1 && w*h*3 >= 64 && rgbUp < rgbPlain
	res.alphaPreferUp = h > 1 && w*h >= 64 && aUp < aPlain
	return res, nil
}

// writeStreamRow 将单行样本按原始或PNG Up预测器直喂zlib写入器
// 入参: zw zlib写入器, cur 当前行样本, prev 上一行样本(首行为nil), enc 预测输出行(长度len(cur)+1), useUp 是否启用Up预测器
// 返回: error 写入错误
func writeStreamRow(zw *zlib.Writer, cur, prev, enc []byte, useUp bool) error {
	if !useUp {
		_, err := zw.Write(cur)
		return err
	}
	enc[0] = 2
	if prev == nil {
		copy(enc[1:], cur)
	} else {
		for i, v := range cur {
			enc[1+i] = v - prev[i]
		}
	}
	_, err := zw.Write(enc)
	return err
}

// pack1BitRow 将单行0/255灰度样本打包进预分配的1位大端行缓冲
// 入参: src 单行灰度样本, dst 目标1位行缓冲
func pack1BitRow(src, dst []byte) {
	clear(dst)
	for x, v := range src {
		if v != 0 {
			dst[x>>3] |= 0x80 >> uint(x&7)
		}
	}
}

// makeUpDecodeParms 构造PNG Up(Predictor=12)标准PDF解码参数字典
// 入参: width 图像宽, colors 通道数, bpc 位深
// 返回: pdfgo.Dictionary 解码参数字典
func makeUpDecodeParms(width, colors, bpc int) pdfgo.Dictionary {
	return pdfgo.Dictionary{
		"Predictor":        pdfgo.Integer(12),
		"Colors":           pdfgo.Integer(colors),
		"BitsPerComponent": pdfgo.Integer(bpc),
		"Columns":          pdfgo.Integer(width),
	}
}

// encodeRGBA8Streaming 对8位NRGBA/RGBA图像执行行级流式RGB+Alpha分流，消除整图RGB/Alpha大缓冲分配
// 入参: ctx 取消上下文, pixels 源*image.NRGBA或*image.RGBA, compression 压缩配置, level zlib级别, interpolate 可选插值开关
// 返回: EncodedImageStream 编码结果, error 编码或取消错误
func encodeRGBA8Streaming(ctx context.Context, pixels image.Image, compression pdfgo.CompressionOptions, level int, interpolate *bool) (EncodedImageStream, error) {
	b := pixels.Bounds()
	w, h := b.Dx(), b.Dy()
	_, isNRGBA := pixels.(*image.NRGBA)
	probe, err := probeRGBA8Image(ctx, pixels)
	if err != nil {
		return EncodedImageStream{}, err
	}
	tryBoth := compression.Mode == pdfgo.CompressionLossless
	streamPass := func(useMainUp, useAlphaUp, needMain, needAlpha bool) ([]byte, []byte, error) {
		var mainBuf, alphaBuf bytes.Buffer
		var mainZW, alphaZW *zlib.Writer
		mainSlot, alphaSlot := -1, -1
		if needMain {
			mainZW, mainSlot, err = acquireImageZlibWriter(&mainBuf, level)
			if err != nil {
				return nil, nil, err
			}
			defer func() {
				if mainZW != nil {
					_ = mainZW.Close()
				}
			}()
		}
		if needAlpha {
			alphaZW, alphaSlot, err = acquireImageZlibWriter(&alphaBuf, level)
			if err != nil {
				return nil, nil, err
			}
			defer func() {
				if alphaZW != nil {
					_ = alphaZW.Close()
				}
			}()
		}
		rgbCur := make([]byte, w*3)
		var mainPrev, mainEnc, grayCur, mainPack []byte
		if needMain {
			if probe.isGray {
				grayCur = make([]byte, w)
				if probe.isBinary {
					mainPack = make([]byte, (w+7)/8)
				} else if useMainUp {
					mainPrev = make([]byte, w)
					mainEnc = make([]byte, w+1)
				}
			} else if useMainUp {
				mainPrev = make([]byte, w*3)
				mainEnc = make([]byte, w*3+1)
			}
		}
		var aCur, aPrev, aEnc, aPack []byte
		if needAlpha {
			aCur = make([]byte, w)
			if probe.alphaBinary {
				aPack = make([]byte, (w+7)/8)
			} else if useAlphaUp {
				aPrev = make([]byte, w)
				aEnc = make([]byte, w+1)
			}
		}
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
			}
			extractRGBA8Row(pixels, y, w, isNRGBA, rgbCur, aCur)
			if needMain {
				if probe.isGray {
					for x := range w {
						grayCur[x] = rgbCur[x*3]
					}
					if probe.isBinary {
						pack1BitRow(grayCur, mainPack)
						if _, err := mainZW.Write(mainPack); err != nil {
							return nil, nil, err
						}
					} else {
						var prev []byte
						if y > 0 {
							prev = mainPrev
						}
						if err := writeStreamRow(mainZW, grayCur, prev, mainEnc, useMainUp); err != nil {
							return nil, nil, err
						}
						if useMainUp {
							mainPrev, grayCur = grayCur, mainPrev
						}
					}
				} else {
					var prev []byte
					if y > 0 {
						prev = mainPrev
					}
					if err := writeStreamRow(mainZW, rgbCur, prev, mainEnc, useMainUp); err != nil {
						return nil, nil, err
					}
					if useMainUp {
						mainPrev, rgbCur = rgbCur, mainPrev
					}
				}
			}
			if needAlpha {
				if probe.alphaBinary {
					pack1BitRow(aCur, aPack)
					if _, err := alphaZW.Write(aPack); err != nil {
						return nil, nil, err
					}
				} else {
					var prev []byte
					if y > 0 {
						prev = aPrev
					}
					if err := writeStreamRow(alphaZW, aCur, prev, aEnc, useAlphaUp); err != nil {
						return nil, nil, err
					}
					if useAlphaUp {
						aPrev, aCur = aCur, aPrev
					}
				}
			}
		}
		if mainZW != nil {
			if err := mainZW.Close(); err != nil {
				return nil, nil, err
			}
			releaseImageZlibWriter(mainZW, mainSlot)
			mainZW = nil
		}
		if alphaZW != nil {
			if err := alphaZW.Close(); err != nil {
				return nil, nil, err
			}
			releaseImageZlibWriter(alphaZW, alphaSlot)
			alphaZW = nil
		}
		return mainBuf.Bytes(), alphaBuf.Bytes(), nil
	}
	canMainUp := h > 1 && !probe.isBinary && ((probe.isGray && w*h >= 64) || (!probe.isGray && w*h*3 >= 64))
	canAlphaUp := probe.hasAlpha && h > 1 && !probe.alphaBinary && w*h >= 64
	var mainData, alphaData []byte
	var mainUp, alphaUp bool
	if !tryBoth {
		mainUp = canMainUp && probe.rgbPreferUp
		alphaUp = canAlphaUp && probe.alphaPreferUp
		mainData, alphaData, err = streamPass(mainUp, alphaUp, true, probe.hasAlpha)
		if err != nil {
			return EncodedImageStream{}, err
		}
	} else {
		plainMain, plainAlpha, pErr := streamPass(false, false, true, probe.hasAlpha)
		if pErr != nil {
			return EncodedImageStream{}, pErr
		}
		mainData, alphaData = plainMain, plainAlpha
		if canMainUp || canAlphaUp {
			upMain, upAlpha, uErr := streamPass(canMainUp, canAlphaUp, canMainUp, canAlphaUp)
			if uErr != nil {
				return EncodedImageStream{}, uErr
			}
			if canMainUp && len(upMain) < len(mainData) {
				mainData = upMain
				mainUp = true
			}
			if canAlphaUp && len(upAlpha) < len(alphaData) {
				alphaData = upAlpha
				alphaUp = true
			}
		}
	}
	var mainDict pdfgo.Dictionary
	if probe.isGray {
		if probe.isBinary {
			mainDict = makeImageDict(w, h, "DeviceGray", 1, "FlateDecode", nil, interpolate)
		} else {
			var parms pdfgo.Dictionary
			if mainUp {
				parms = makeUpDecodeParms(w, 1, 8)
			}
			mainDict = makeImageDict(w, h, "DeviceGray", 8, "FlateDecode", parms, interpolate)
			if compression.Mode == pdfgo.CompressionLossy && !probe.hasAlpha {
				grayImg := image.NewGray(image.Rect(0, 0, w, h))
				rgbRow := make([]byte, w*3)
				for y := range h {
					extractRGBA8Row(pixels, y, w, isNRGBA, rgbRow, nil)
					dstRow := grayImg.Pix[y*grayImg.Stride:]
					for x := range w {
						dstRow[x] = rgbRow[x*3]
					}
				}
				if jpg, ok := tryLossyJPEG(ctx, grayImg, compression.ImageQuality(), len(mainData)); ok {
					mainData = jpg
					mainDict = makeImageDict(w, h, "DeviceGray", 8, "DCTDecode", nil, interpolate)
				}
			}
		}
	} else {
		var parms pdfgo.Dictionary
		if mainUp {
			parms = makeUpDecodeParms(w, 3, 8)
		}
		mainDict = makeImageDict(w, h, "DeviceRGB", 8, "FlateDecode", parms, interpolate)
		if compression.Mode == pdfgo.CompressionLossy && !probe.hasAlpha {
			if jpg, ok := tryLossyJPEG(ctx, pixels, compression.ImageQuality(), len(mainData)); ok {
				mainData = jpg
				mainDict = makeImageDict(w, h, "DeviceRGB", 8, "DCTDecode", nil, interpolate)
			}
		}
	}
	res := EncodedImageStream{Dict: mainDict, Data: mainData}
	if probe.hasAlpha {
		if probe.alphaBinary {
			res.SMaskDict = makeImageDict(w, h, "DeviceGray", 1, "FlateDecode", nil, interpolate)
		} else {
			var parms pdfgo.Dictionary
			if alphaUp {
				parms = makeUpDecodeParms(w, 1, 8)
			}
			res.SMaskDict = makeImageDict(w, h, "DeviceGray", 8, "FlateDecode", parms, interpolate)
		}
		res.SMaskData = alphaData
	}
	return res, nil
}

// tryLossyJPEG 尝试以gfxgo最优Huffman表编码有损JPEG，仅当体积小于既有无损流时采纳
// 入参: ctx 取消上下文, img 源图像, quality JPEG质量, maxBytes 现有无损流字节数
// 返回: []byte JPEG字节, bool 是否更小可采纳
func tryLossyJPEG(ctx context.Context, img image.Image, quality, maxBytes int) ([]byte, bool) {
	var buf bytes.Buffer
	if err := gfxgo.EncodeJPEGContext(ctx, &buf, img, gfxgo.JPEGEncodeOptions{Quality: quality, OptimizeCoding: true}); err != nil {
		return nil, false
	}
	cand := buf.Bytes()
	if len(cand) < maxBytes {
		return cand, true
	}
	return nil, false
}

// zlibPoolSlot 将zlib压缩级别映射到池槽位索引
// 入参: level zlib压缩级别
// 返回: int 池槽位索引，非法级别返回-1
func zlibPoolSlot(level int) int {
	slot := level + 2
	if slot < 0 || slot >= len(pdfImageZlibPools) {
		return -1
	}
	return slot
}

// preferUpPredictor 通过8步长低开销行采样提前判定PNG Up预测器是否优于纯Flate
// 入参: raw 紧凑样本字节, height 高度, rowBytes 单行字节数
// 返回: bool 是否优先选择PNG Up预测器
func preferUpPredictor(raw []byte, height, rowBytes int) bool {
	stepY := max(1, height/32)
	var plainScore, upScore uint64
	for y := 1; y < height; y += stepY {
		src := raw[y*rowBytes : (y+1)*rowBytes]
		prev := raw[(y-1)*rowBytes : y*rowBytes]
		for j := 0; j < rowBytes; j += 8 {
			pv := int(int8(src[j]))
			if pv < 0 {
				pv = -pv
			}
			uv := int(int8(src[j] - prev[j]))
			if uv < 0 {
				uv = -uv
			}
			plainScore += uint64(pv)
			upScore += uint64(uv)
		}
	}
	return upScore < plainScore
}

// compressImageSamplesUp 单行流式应用PNG Up预测器并写入池化zlib压缩器，避免整图临时缓冲分配
// 入参: raw 紧凑样本字节, height 高度, rowBytes 单行字节数, level zlib级别
// 返回: []byte 压缩载荷, error 压缩错误
func compressImageSamplesUp(raw []byte, height, rowBytes, level int) ([]byte, error) {
	var zbuf bytes.Buffer
	var zw *zlib.Writer
	slot := zlibPoolSlot(level)
	if slot >= 0 {
		if cached := pdfImageZlibPools[slot].Get(); cached != nil {
			zw = cached.(*zlib.Writer)
			zw.Reset(&zbuf)
		}
	}
	if zw == nil {
		var err error
		zw, err = zlib.NewWriterLevel(&zbuf, level)
		if err != nil {
			return nil, err
		}
	}
	rowBuf := make([]byte, rowBytes+1)
	rowBuf[0] = 2
	var prev []byte
	for y := range height {
		src := raw[y*rowBytes : (y+1)*rowBytes]
		if prev == nil {
			copy(rowBuf[1:], src)
		} else {
			for j := range rowBytes {
				rowBuf[1+j] = src[j] - prev[j]
			}
		}
		if _, err := zw.Write(rowBuf); err != nil {
			_ = zw.Close()
			return nil, err
		}
		prev = src
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	if slot >= 0 {
		zw.Reset(io.Discard)
		pdfImageZlibPools[slot].Put(zw)
	}
	return zbuf.Bytes(), nil
}

// compressImageSamples 压缩图像样本，默认模式按8步长采样单遍择优，显式无损模式双压择最小
// 入参: raw 紧凑样本字节, width 宽度, height 高度, colors 通道数, bpc 位深, level zlib级别, tryBoth 是否双压择优
// 返回: []byte 压缩载荷, pdfgo.Dictionary 解码参数(无预测器时为nil), error 压缩错误
func compressImageSamples(raw []byte, width, height, colors, bpc, level int, tryBoth bool) ([]byte, pdfgo.Dictionary, error) {
	if width <= 0 || height <= 0 || colors <= 0 || bpc <= 0 {
		return nil, nil, fmt.Errorf("invalid PDF image sample layout")
	}
	bitsPerPixel := uint64(colors) * uint64(bpc)
	if uint64(width) > (math.MaxUint64-7)/bitsPerPixel {
		return nil, nil, fmt.Errorf("PDF image row bytes overflow")
	}
	rowBytesU64 := (uint64(width)*bitsPerPixel + 7) / 8
	limit := min(maxExportImageBuffer, uint64(math.MaxInt))
	if rowBytesU64 == 0 || rowBytesU64 > limit || uint64(height) > uint64(len(raw))/rowBytesU64 {
		return nil, nil, fmt.Errorf("invalid PDF image sample buffer")
	}
	rowBytes := int(rowBytesU64)
	canPred := height > 1 && len(raw) >= 64 && rowBytesU64+1 <= limit/uint64(height)
	makeParms := func() pdfgo.Dictionary {
		return pdfgo.Dictionary{
			"Predictor":        pdfgo.Integer(12),
			"Colors":           pdfgo.Integer(colors),
			"BitsPerComponent": pdfgo.Integer(bpc),
			"Columns":          pdfgo.Integer(width),
		}
	}
	if !tryBoth {
		if canPred && preferUpPredictor(raw, height, rowBytes) {
			pred, err := compressImageSamplesUp(raw, height, rowBytes, level)
			if err != nil {
				return nil, nil, err
			}
			return pred, makeParms(), nil
		}
		plain, _, err := pdfgo.CompressFlate(nil, nil, level, raw)
		return plain, nil, err
	}
	plain, _, err := pdfgo.CompressFlate(nil, nil, level, raw)
	if err != nil {
		return nil, nil, err
	}
	if !canPred {
		return plain, nil, nil
	}
	pred, err := compressImageSamplesUp(raw, height, rowBytes, level)
	if err != nil {
		return nil, nil, err
	}
	if len(pred) < len(plain) {
		return pred, makeParms(), nil
	}
	return plain, nil, nil
}

// pack1BitSamples 将每像素0或255的灰度切片按行对齐打包为1位大端位图
// 入参: samples 灰度样本, width 宽度, height 高度
// 返回: []byte 1位打包字节
func pack1BitSamples(samples []byte, width, height int) []byte {
	rowBytes := int((uint64(width) + 7) / 8)
	out := make([]byte, rowBytes*height)
	for y := range height {
		src := samples[y*width:]
		dst := out[y*rowBytes:]
		for x := range width {
			if src[x] != 0 {
				dst[x>>3] |= 0x80 >> uint(x&7)
			}
		}
	}
	return out
}

// setImageDictInterpolate 按显式开关或默认策略写入PDF图像字典的Interpolate键
// 入参: dict 图像字典, bpc 位深, filter 过滤器名, interpolate 可选插值开关
func setImageDictInterpolate(dict pdfgo.Dictionary, bpc int, filter string, interpolate *bool) {
	if interpolate != nil {
		dict["Interpolate"] = pdfgo.Boolean(*interpolate)
		return
	}
	w, _ := dict["Width"].(pdfgo.Integer)
	h, _ := dict["Height"].(pdfgo.Integer)
	if w <= 8 && h <= 8 && w > 0 && h > 0 {
		return
	}
	if bpc != 1 && filter != "JBIG2Decode" {
		dict["Interpolate"] = pdfgo.Boolean(true)
	}
}

// makeImageDict 构造标准PDF图像XObject字典
// 入参: width 宽度, height 高度, colorSpace 色彩空间名, bpc 位深, filter 过滤器名, decodeParms 可选解码参数, interpolate 可选插值开关
// 返回: pdfgo.Dictionary 图像字典
func makeImageDict(width, height int, colorSpace string, bpc int, filter string, decodeParms pdfgo.Dictionary, interpolate *bool) pdfgo.Dictionary {
	dict := pdfgo.Dictionary{
		"Type":             pdfgo.Name("XObject"),
		"Subtype":          pdfgo.Name("Image"),
		"Width":            pdfgo.Integer(width),
		"Height":           pdfgo.Integer(height),
		"ColorSpace":       pdfgo.Name(colorSpace),
		"BitsPerComponent": pdfgo.Integer(bpc),
		"Filter":           pdfgo.Name(filter),
	}
	setImageDictInterpolate(dict, bpc, filter, interpolate)
	if len(decodeParms) > 0 {
		dict["DecodeParms"] = decodeParms
	}
	return dict
}

// decodeExportImage 单次临时解码待导出图像，有损模式规范化为8位格式，不在惰性源上留存像素缓存
// 入参: ctx 取消上下文, original 源图像, lossy 是否处于有损模式
// 返回: image.Image 解码像素, error 解码或范围错误
func decodeExportImage(ctx context.Context, original image.Image, lossy bool) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pixels, err := baseimage.DecodeTransientContext(ctx, original)
	if err != nil {
		return nil, err
	}
	if pixels == nil || pixels.Bounds() != original.Bounds() {
		return nil, fmt.Errorf("PDF output image pixel bounds differ")
	}
	if lossy {
		return normalizeLossyImage(ctx, pixels)
	}
	return pixels, nil
}

// normalizeLossyImage 将高精度图像降至8位以启用有损压缩优化
// 入参: ctx 取消上下文, pixels 源像素
// 返回: image.Image 8位像素, error 取消错误
func normalizeLossyImage(ctx context.Context, pixels image.Image) (image.Image, error) {
	switch src := pixels.(type) {
	case *image.NRGBA, *image.RGBA, *image.Gray, *image.YCbCr, *image.CMYK:
		return pixels, ctx.Err()
	case *image.Gray16:
		b := src.Bounds()
		w, h := b.Dx(), b.Dy()
		if _, err := checkedSampleBytes(w, h, 1); err != nil {
			return nil, err
		}
		dst := image.NewGray(image.Rect(0, 0, w, h))
		for y := range h {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			srcRow := src.Pix[src.PixOffset(b.Min.X, b.Min.Y+y):]
			dstRow := dst.Pix[y*dst.Stride:]
			for x := range w {
				dstRow[x] = srcRow[x*2]
			}
		}
		return dst, ctx.Err()
	case *image.NRGBA64:
		b := src.Bounds()
		w, h := b.Dx(), b.Dy()
		if _, err := checkedSampleBytes(w, h, 4); err != nil {
			return nil, err
		}
		dst := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := range h {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			srcRow := src.Pix[src.PixOffset(b.Min.X, b.Min.Y+y):]
			dstRow := dst.Pix[y*dst.Stride:]
			for x := range w {
				si, di := x*8, x*4
				dstRow[di], dstRow[di+1], dstRow[di+2], dstRow[di+3] = srcRow[si], srcRow[si+2], srcRow[si+4], srcRow[si+6]
			}
		}
		return dst, ctx.Err()
	}
	b := pixels.Bounds()
	w, h := b.Dx(), b.Dy()
	if _, err := checkedSampleBytes(w, h, 4); err != nil {
		return nil, err
	}
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dstRow := dst.Pix[y*dst.Stride:]
		for x := range w {
			c := baseimage.NRGBAAt(pixels, b.Min.X+x, b.Min.Y+y)
			di := x * 4
			dstRow[di], dstRow[di+1], dstRow[di+2], dstRow[di+3] = c.R, c.G, c.B, c.A
		}
	}
	return dst, ctx.Err()
}

// gray16Needs16Bit 检测16位灰度图是否包含无法无损表示为8位的样本
// 入参: img 16位灰度图
// 返回: bool 是否需保留16位精度
func gray16Needs16Bit(img *image.Gray16) bool {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	for y := range h {
		row := img.Pix[img.PixOffset(b.Min.X, b.Min.Y+y):]
		for x := range w {
			if row[x*2] != row[x*2+1] {
				return true
			}
		}
	}
	return false
}

// nrgba64Needs16Bit 检测16位非预乘图是否包含无法无损表示为8位的样本
// 入参: img 16位非预乘图
// 返回: bool 是否需保留16位精度
func nrgba64Needs16Bit(img *image.NRGBA64) bool {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	for y := range h {
		row := img.Pix[img.PixOffset(b.Min.X, b.Min.Y+y):]
		for x := range w {
			i := x * 8
			if row[i] != row[i+1] || row[i+2] != row[i+3] || row[i+4] != row[i+5] || row[i+6] != row[i+7] {
				return true
			}
		}
	}
	return false
}

// has16BitPrecision 检测通用16位像素访问器是否包含超出8位精度的样本
// 入参: ctx 取消上下文, b 图像范围, src 16位像素访问器
// 返回: bool 是否需保留16位精度
func has16BitPrecision(ctx context.Context, b image.Rectangle, src interface{ NRGBA64At(int, int) color.NRGBA64 }) bool {
	w, h := b.Dx(), b.Dy()
	for y := range h {
		if ctx.Err() != nil {
			return false
		}
		for x := range w {
			c := src.NRGBA64At(b.Min.X+x, b.Min.Y+y)
			if c.R%257 != 0 || c.G%257 != 0 || c.B%257 != 0 || c.A%257 != 0 {
				return true
			}
		}
	}
	return false
}
