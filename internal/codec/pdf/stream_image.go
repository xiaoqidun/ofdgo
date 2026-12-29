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

// pngStreamStageBytes与上限常量控制流式PNG分块写入粒度与池化缓冲回收上限
const (
	pngStreamStageBytes    = 64 << 10
	pngStreamPoolArenaMax  = 8 << 20
	pngStreamPoolOutBufMax = 8 << 20
)

// pngStreamScratchPool 全局池化流式RGBA PNG分流工作区，消除重复行缓冲与zlib目标扩容
var pngStreamScratchPool = sync.Pool{
	New: func() any {
		return &pngStreamScratch{
			rgbStage:   make([]byte, 0, pngStreamStageBytes),
			alphaStage: make([]byte, 0, pngStreamStageBytes),
		}
	},
}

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

// pngStreamScratch 复用流式RGBA PNG解压分流阶段的行缓冲、64KB分块提交缓冲与压缩输出缓冲
type pngStreamScratch struct {
	arena      []byte
	rgbStage   []byte
	alphaStage []byte
	rgbBuf     bytes.Buffer
	alphaBuf   bytes.Buffer
}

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
	colorSpaceObj := raw.ColorSpaceObj
	decodeParms := raw.DecodeParms
	filter := raw.Filter
	if filter == "PNGRGBA" {
		level := streamFlateLevel(compression, zlib.DefaultCompression)
		if compression.Mode == pdfgo.CompressionLossy {
			if img, dErr := decodeRawRGBAPNGToNRGBA(ctx, data, width, height); dErr == nil {
				return EncodePDFImageStreamInterpolate(ctx, img, compression, target, level, raw.Interpolate)
			}
		}
		return encodeRawRGBAPNGStreaming(ctx, data, width, height, level, raw.Interpolate)
	}
	if filter == "DCTDecode" && compression.Mode != pdfgo.CompressionUnchanged {
		if compression.Mode == pdfgo.CompressionLossless {
			if optimized, err := pdfgo.OptimizeJPEG(ctx, data); err == nil && len(optimized) < len(data) {
				data = optimized
			}
		} else if compression.Mode == pdfgo.CompressionLossy && raw.ColorSpaceObj == nil && len(raw.DecodeParms) == 0 {
			needsResize := target.X > 0 && target.Y > 0 && (target.X < width || target.Y < height)
			cfg, cfgErr := jpeg.DecodeConfig(bytes.NewReader(data))
			if cfgErr == nil && checkImagePixels(cfg.Width, cfg.Height) == nil && (!needsResize || checkImagePixels(target.X, target.Y) == nil) {
				decoded, err := gfxgo.DecodeJPEGContext(ctx, data, gfxgo.JPEGDecodeOptions{})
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
							if cs, ok := jpegStreamColorSpace(cand); ok {
								data = cand
								b := candidateImg.Bounds()
								width, height = b.Dx(), b.Dy()
								colorSpace = cs
								colorSpaceObj = nil
								decodeParms = nil
								bpc = 8
							}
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
	if colorSpaceObj != nil {
		dict["ColorSpace"] = colorSpaceObj
	} else if colorSpace != "" {
		dict["ColorSpace"] = pdfgo.Name(colorSpace)
	}
	if len(decodeParms) > 0 {
		dict["DecodeParms"] = decodeParms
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
	if err := checkImagePixels(origW, origH); err != nil {
		return EncodedImageStream{}, err
	}
	pixels, err := decodeExportImage(ctx, src, lossy)
	if err != nil {
		return EncodedImageStream{}, err
	}
	b := pixels.Bounds()
	w, h := b.Dx(), b.Dy()
	resizeTarget := target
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
	}
	if err := checkImagePixels(w, h); err != nil {
		return EncodedImageStream{}, err
	}
	level = streamFlateLevel(compression, level)
	tryBoth := compression.Mode == pdfgo.CompressionLossless
	switch img := pixels.(type) {
	case *image.CMYK:
		return encodeCMYKPDFImage(ctx, img, compression, level, interpolate)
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

// checkImagePixels 校验图像宽高为正且像素总量不发生整数乘法溢出
// 入参: w 宽度, h 高度
// 返回: error 尺寸非法或整数溢出错误
func checkImagePixels(w, h int) error {
	if w <= 0 || h <= 0 {
		return fmt.Errorf("PDF output image pixel bounds differ")
	}
	uw, uh := uint64(w), uint64(h)
	if uw > uint64(math.MaxInt)/uh {
		return fmt.Errorf("PDF image pixels overflow")
	}
	return nil
}

// checkedSampleBytes 用64位除法校验并计算样本缓冲区字节数，防止整数乘法溢出
// 入参: w 宽度, h 高度, bytesPerPixel 单像素字节数
// 返回: int 总字节数, error 尺寸或整数溢出错误
func checkedSampleBytes(w, h, bytesPerPixel int) (int, error) {
	if err := checkImagePixels(w, h); err != nil {
		return 0, err
	}
	if bytesPerPixel <= 0 {
		return 0, fmt.Errorf("invalid PDF image sample bytes")
	}
	limit := uint64(math.MaxInt)
	uw, uh, ub := uint64(w), uint64(h), uint64(bytesPerPixel)
	if uw > limit/ub || uh > limit/(uw*ub) {
		return 0, fmt.Errorf("PDF image buffer size overflow")
	}
	return int(uw * uh * ub), nil
}

// streamFlateLevel 按压缩模式与CompressionLevel梯度映射PDF图像流Flate压缩等级
// 入参: compression 压缩配置, fallback 原始模式回退级别
// 返回: int zlib压缩级别
func streamFlateLevel(compression pdfgo.CompressionOptions, fallback int) int {
	switch compression.Mode {
	case pdfgo.CompressionLossless:
		return zlib.BestCompression
	case pdfgo.CompressionLossy:
		switch compression.Level {
		case pdfgo.CompressionStrong:
			return zlib.BestCompression
		case pdfgo.CompressionMedium:
			return 6
		default:
			return 4
		}
	default:
		if fallback != 0 {
			return fallback
		}
		return zlib.DefaultCompression
	}
}

// cmykImageToNRGBA 使用标准DeviceCMYK到DeviceRGB转换将CMYK图像转为8位不透明NRGBA
// 入参: ctx 取消上下文, img CMYK源图像
// 返回: *image.NRGBA sRGB像素图像, error 转换或取消错误
func cmykImageToNRGBA(ctx context.Context, img *image.CMYK) (*image.NRGBA, error) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if _, err := checkedSampleBytes(w, h, 4); err != nil {
		return nil, err
	}
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	srcSpace := &pdfgo.ColorSpace{Model: "DeviceCMYK"}
	dstSpace := &pdfgo.ColorSpace{Model: "DeviceRGB"}
	conv, convErr := dstSpace.PrepareConversion(srcSpace, "", pdfgo.ColorConversion{})
	var rgbRow []byte
	if convErr == nil {
		rgbRow = make([]byte, w*3)
	}
	for y := range h {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		srcOff := img.PixOffset(b.Min.X, b.Min.Y+y)
		srcRow := img.Pix[srcOff : srcOff+w*4]
		dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w*4]
		if convErr == nil && conv.ConvertRow(rgbRow, srcRow) == nil {
			for x := range w {
				so, do := x*3, x*4
				dstRow[do], dstRow[do+1], dstRow[do+2], dstRow[do+3] = rgbRow[so], rgbRow[so+1], rgbRow[so+2], 255
			}
			continue
		}
		for x := range w {
			si := x * 4
			r, g, bl := color.CMYKToRGB(srcRow[si], srcRow[si+1], srcRow[si+2], srcRow[si+3])
			dstRow[si], dstRow[si+1], dstRow[si+2], dstRow[si+3] = r, g, bl, 255
		}
	}
	return dst, ctx.Err()
}

// bleedTransparentRGB 将透明像素RGB双向延展为左右及上下最近不透明像素色，消除JPEG块编码边缘黑边与异色振铃
// 入参: rgb 紧凑RGB样本, alpha 紧凑8位透明度, w 宽, h 高
func bleedTransparentRGB(rgb, alpha []byte, w, h int) {
	if w <= 0 || h <= 0 {
		return
	}
	rowValid := make([]bool, h)
	for y := range h {
		rowOff := y * w
		x := 0
		for x < w {
			if alpha[rowOff+x] != 0 {
				rowValid[y] = true
				x++
				continue
			}
			start := x
			for x < w && alpha[rowOff+x] == 0 {
				x++
			}
			end := x
			if start == 0 && end == w {
				break
			}
			rowValid[y] = true
			if start == 0 {
				si := (rowOff + end) * 3
				r, g, b := rgb[si], rgb[si+1], rgb[si+2]
				for i := start; i < end; i++ {
					di := (rowOff + i) * 3
					rgb[di], rgb[di+1], rgb[di+2] = r, g, b
				}
			} else if end == w {
				si := (rowOff + start - 1) * 3
				r, g, b := rgb[si], rgb[si+1], rgb[si+2]
				for i := start; i < end; i++ {
					di := (rowOff + i) * 3
					rgb[di], rgb[di+1], rgb[di+2] = r, g, b
				}
			} else {
				mid := start + (end-start)/2
				lsi := (rowOff + start - 1) * 3
				lr, lg, lb := rgb[lsi], rgb[lsi+1], rgb[lsi+2]
				for i := start; i < mid; i++ {
					di := (rowOff + i) * 3
					rgb[di], rgb[di+1], rgb[di+2] = lr, lg, lb
				}
				rsi := (rowOff + end) * 3
				rr, rg, rb := rgb[rsi], rgb[rsi+1], rgb[rsi+2]
				for i := mid; i < end; i++ {
					di := (rowOff + i) * 3
					rgb[di], rgb[di+1], rgb[di+2] = rr, rg, rb
				}
			}
		}
	}
	rowBytes := w * 3
	y := 0
	for y < h {
		if rowValid[y] {
			y++
			continue
		}
		start := y
		for y < h && !rowValid[y] {
			y++
		}
		end := y
		if start == 0 && end == h {
			for i := range rgb {
				rgb[i] = 255
			}
			return
		}
		if start == 0 {
			src := rgb[end*rowBytes : (end+1)*rowBytes]
			for r := start; r < end; r++ {
				copy(rgb[r*rowBytes:(r+1)*rowBytes], src)
			}
		} else if end == h {
			src := rgb[(start-1)*rowBytes : start*rowBytes]
			for r := start; r < end; r++ {
				copy(rgb[r*rowBytes:(r+1)*rowBytes], src)
			}
		} else {
			mid := start + (end-start)/2
			top := rgb[(start-1)*rowBytes : start*rowBytes]
			for r := start; r < mid; r++ {
				copy(rgb[r*rowBytes:(r+1)*rowBytes], top)
			}
			bot := rgb[end*rowBytes : (end+1)*rowBytes]
			for r := mid; r < end; r++ {
				copy(rgb[r*rowBytes:(r+1)*rowBytes], bot)
			}
		}
	}
}

// bleedTransparentRGBA 在RGBA像素缓冲上原地将透明像素RGB双向延展为最近不透明像素色并置不透明，减少整幅临时拷贝
// 入参: pix RGBA像素切片, stride 行步长字节数, alpha 紧凑8位透明度, w 宽, h 高
func bleedTransparentRGBA(pix []byte, stride int, alpha []byte, w, h int) {
	if w <= 0 || h <= 0 {
		return
	}
	rowValid := make([]bool, h)
	for y := range h {
		rowOff := y * w
		pixRow := pix[y*stride : y*stride+w*4]
		x := 0
		for x < w {
			if alpha[rowOff+x] != 0 {
				rowValid[y] = true
				x++
				continue
			}
			start := x
			for x < w && alpha[rowOff+x] == 0 {
				x++
			}
			end := x
			if start == 0 && end == w {
				break
			}
			rowValid[y] = true
			if start == 0 {
				si := end * 4
				r, g, b := pixRow[si], pixRow[si+1], pixRow[si+2]
				for i := start; i < end; i++ {
					di := i * 4
					pixRow[di], pixRow[di+1], pixRow[di+2], pixRow[di+3] = r, g, b, 255
				}
			} else if end == w {
				si := (start - 1) * 4
				r, g, b := pixRow[si], pixRow[si+1], pixRow[si+2]
				for i := start; i < end; i++ {
					di := i * 4
					pixRow[di], pixRow[di+1], pixRow[di+2], pixRow[di+3] = r, g, b, 255
				}
			} else {
				mid := start + (end-start)/2
				lsi := (start - 1) * 4
				lr, lg, lb := pixRow[lsi], pixRow[lsi+1], pixRow[lsi+2]
				for i := start; i < mid; i++ {
					di := i * 4
					pixRow[di], pixRow[di+1], pixRow[di+2], pixRow[di+3] = lr, lg, lb, 255
				}
				rsi := end * 4
				rr, rg, rb := pixRow[rsi], pixRow[rsi+1], pixRow[rsi+2]
				for i := mid; i < end; i++ {
					di := i * 4
					pixRow[di], pixRow[di+1], pixRow[di+2], pixRow[di+3] = rr, rg, rb, 255
				}
			}
		}
	}
	rowBytes := w * 4
	y := 0
	for y < h {
		if rowValid[y] {
			y++
			continue
		}
		start := y
		for y < h && !rowValid[y] {
			y++
		}
		end := y
		if start == 0 && end == h {
			for r := range h {
				dst := pix[r*stride : r*stride+rowBytes]
				for i := range dst {
					dst[i] = 255
				}
			}
			return
		}
		if start == 0 {
			src := pix[end*stride : end*stride+rowBytes]
			for r := start; r < end; r++ {
				copy(pix[r*stride:r*stride+rowBytes], src)
			}
		} else if end == h {
			src := pix[(start-1)*stride : (start-1)*stride+rowBytes]
			for r := start; r < end; r++ {
				copy(pix[r*stride:r*stride+rowBytes], src)
			}
		} else {
			mid := start + (end-start)/2
			top := pix[(start-1)*stride : (start-1)*stride+rowBytes]
			for r := start; r < mid; r++ {
				copy(pix[r*stride:r*stride+rowBytes], top)
			}
			bot := pix[end*stride : end*stride+rowBytes]
			for r := mid; r < end; r++ {
				copy(pix[r*stride:r*stride+rowBytes], bot)
			}
		}
	}
}

// bleedTransparentGray 将透明像素灰度双向延展为左右及上下最近不透明像素灰度，消除JPEG块编码边缘振铃
// 入参: gray 紧凑灰度样本, alpha 紧凑8位透明度, w 宽, h 高
func bleedTransparentGray(gray, alpha []byte, w, h int) {
	if w <= 0 || h <= 0 {
		return
	}
	rowValid := make([]bool, h)
	for y := range h {
		rowOff := y * w
		x := 0
		for x < w {
			if alpha[rowOff+x] != 0 {
				rowValid[y] = true
				x++
				continue
			}
			start := x
			for x < w && alpha[rowOff+x] == 0 {
				x++
			}
			end := x
			if start == 0 && end == w {
				break
			}
			rowValid[y] = true
			if start == 0 {
				v := gray[rowOff+end]
				for i := start; i < end; i++ {
					gray[rowOff+i] = v
				}
			} else if end == w {
				v := gray[rowOff+start-1]
				for i := start; i < end; i++ {
					gray[rowOff+i] = v
				}
			} else {
				mid := start + (end-start)/2
				lv := gray[rowOff+start-1]
				for i := start; i < mid; i++ {
					gray[rowOff+i] = lv
				}
				rv := gray[rowOff+end]
				for i := mid; i < end; i++ {
					gray[rowOff+i] = rv
				}
			}
		}
	}
	y := 0
	for y < h {
		if rowValid[y] {
			y++
			continue
		}
		start := y
		for y < h && !rowValid[y] {
			y++
		}
		end := y
		if start == 0 && end == h {
			for i := range gray {
				gray[i] = 255
			}
			return
		}
		if start == 0 {
			src := gray[end*w : (end+1)*w]
			for r := start; r < end; r++ {
				copy(gray[r*w:(r+1)*w], src)
			}
		} else if end == h {
			src := gray[(start-1)*w : start*w]
			for r := start; r < end; r++ {
				copy(gray[r*w:(r+1)*w], src)
			}
		} else {
			mid := start + (end-start)/2
			top := gray[(start-1)*w : start*w]
			for r := start; r < mid; r++ {
				copy(gray[r*w:(r+1)*w], top)
			}
			bot := gray[end*w : (end+1)*w]
			for r := mid; r < end; r++ {
				copy(gray[r*w:(r+1)*w], bot)
			}
		}
	}
}

// lossyAlphaBleedAllowed 检查图像尺寸在有损透明边缘延展时是否满足整数缓冲安全范围
// 入参: w 宽, h 高, isGray 是否灰度
// 返回: bool 是否允许分配延展缓冲
func lossyAlphaBleedAllowed(w, h int, isGray bool) bool {
	if w <= 0 || h <= 0 {
		return false
	}
	perPixel := 4
	if isGray {
		perPixel = 2
	}
	_, err := checkedSampleBytes(w, h, perPixel)
	return err == nil
}

// tryLossyAlphaJPEGFromSamples 从紧凑样本与透明通道原地延展构造无黑边不透明图并尝试编码更小JPEG主流
// 入参: ctx 取消上下文, samples 紧凑RGB或Gray样本（调用后可原地修改）, alpha 8位透明通道, w 宽, h 高, isGray 是否灰度, quality 画质, maxBytes 现有无损流字节数
// 返回: []byte JPEG字节, string 匹配JPEG真实通道数的PDF色彩空间名, bool 是否更小可采纳
func tryLossyAlphaJPEGFromSamples(ctx context.Context, samples, alpha []byte, w, h int, isGray bool, quality, maxBytes int) ([]byte, string, bool) {
	if !lossyAlphaBleedAllowed(w, h, isGray) || ctx.Err() != nil {
		return nil, "", false
	}
	if isGray {
		gray := samples[:w*h]
		bleedTransparentGray(gray, alpha, w, h)
		grayImg := &image.Gray{Pix: gray, Stride: w, Rect: image.Rect(0, 0, w, h)}
		return tryLossyJPEG(ctx, grayImg, quality, maxBytes)
	}
	rgb := samples[:w*h*3]
	bleedTransparentRGB(rgb, alpha, w, h)
	rgba := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		if y&63 == 0 && ctx.Err() != nil {
			return nil, "", false
		}
		srcRow := rgb[y*w*3:]
		dstRow := rgba.Pix[y*rgba.Stride:]
		for x := range w {
			si, di := x*3, x*4
			dstRow[di], dstRow[di+1], dstRow[di+2], dstRow[di+3] = srcRow[si], srcRow[si+1], srcRow[si+2], 255
		}
	}
	return tryLossyJPEG(ctx, rgba, quality, maxBytes)
}

// tryLossyAlphaJPEGFromRGBA 从8位RGBA/NRGBA图像直接构造无黑边不透明主图并尝试编码更小JPEG主流
// 入参: ctx 取消上下文, pixels 源8位图像, isNRGBA 是否NRGBA, isGray 是否灰度, quality 画质, maxBytes 现有无损流字节数
// 返回: []byte JPEG字节, string 匹配JPEG真实通道数的PDF色彩空间名, bool 是否更小可采纳
func tryLossyAlphaJPEGFromRGBA(ctx context.Context, pixels image.Image, isNRGBA, isGray bool, quality, maxBytes int) ([]byte, string, bool) {
	b := pixels.Bounds()
	w, h := b.Dx(), b.Dy()
	if !lossyAlphaBleedAllowed(w, h, isGray) || ctx.Err() != nil {
		return nil, "", false
	}
	n := w * h
	alpha := make([]byte, n)
	rgbRow := make([]byte, w*3)
	if isGray {
		gray := make([]byte, n)
		for y := range h {
			if y&63 == 0 && ctx.Err() != nil {
				return nil, "", false
			}
			aRow := alpha[y*w : (y+1)*w]
			extractRGBA8Row(pixels, y, w, isNRGBA, rgbRow, aRow)
			dstRow := gray[y*w : (y+1)*w]
			for x := range w {
				dstRow[x] = rgbRow[x*3]
			}
		}
		bleedTransparentGray(gray, alpha, w, h)
		grayImg := &image.Gray{Pix: gray, Stride: w, Rect: image.Rect(0, 0, w, h)}
		return tryLossyJPEG(ctx, grayImg, quality, maxBytes)
	}
	rgba := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		if y&63 == 0 && ctx.Err() != nil {
			return nil, "", false
		}
		aRow := alpha[y*w : (y+1)*w]
		extractRGBA8Row(pixels, y, w, isNRGBA, rgbRow, aRow)
		dstRow := rgba.Pix[y*rgba.Stride:]
		for x := range w {
			si, di := x*3, x*4
			dstRow[di], dstRow[di+1], dstRow[di+2], dstRow[di+3] = rgbRow[si], rgbRow[si+1], rgbRow[si+2], 255
		}
	}
	bleedTransparentRGBA(rgba.Pix, rgba.Stride, alpha, w, h)
	return tryLossyJPEG(ctx, rgba, quality, maxBytes)
}

// decodeRawRGBAPNGToNRGBA 将8位RGBA PNG的合并IDAT载荷解压反滤波还原为NRGBA图像供有损重编与降采样使用
// 入参: ctx 取消上下文, idat 合并IDAT载荷, w 宽, h 高
// 返回: *image.NRGBA 解码像素, error 解码或取消错误
func decodeRawRGBAPNGToNRGBA(ctx context.Context, idat []byte, w, h int) (*image.NRGBA, error) {
	if _, err := checkedSampleBytes(w, h, 4); err != nil {
		return nil, err
	}
	zr, err := gfxgo.AcquireZlibReader(bytes.NewReader(idat))
	if err != nil {
		return nil, err
	}
	defer gfxgo.ReleaseZlibReader(zr)
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	rowBytes := w * 4
	rawRow := make([]byte, 1+rowBytes)
	for y := range h {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if _, err := io.ReadFull(zr, rawRow); err != nil {
			return nil, err
		}
		filter := rawRow[0]
		if filter > 4 {
			return nil, fmt.Errorf("unsupported PNG filter type %d", filter)
		}
		cur := dst.Pix[y*dst.Stride : y*dst.Stride+rowBytes]
		copy(cur, rawRow[1:])
		var prev []byte
		if y > 0 {
			prev = dst.Pix[(y-1)*dst.Stride : (y-1)*dst.Stride+rowBytes]
		}
		gfxgo.UnfilterPNGRow(filter, cur, prev, 4)
	}
	var extra [1]byte
	if nr, err := zr.Read(extra[:]); nr != 0 || err != io.EOF {
		return nil, fmt.Errorf("trailing PNG IDAT data")
	}
	if err := zr.Close(); err != nil {
		return nil, err
	}
	return dst, nil
}

// encodeCMYKPDFImage 编码CMYK图像为PDF图像流，有损模式转换sRGB并尝试DCTDecode与无损FlateDecode择小
// 入参: ctx 取消上下文, img CMYK图像, compression 压缩配置, level zlib级别, interpolate 可选插值开关
// 返回: EncodedImageStream 编码结果, error 压缩或取消错误
func encodeCMYKPDFImage(ctx context.Context, img *image.CMYK, compression pdfgo.CompressionOptions, level int, interpolate *bool) (EncodedImageStream, error) {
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
	tryBoth := compression.Mode == pdfgo.CompressionLossless
	data, parms, err := compressImageSamples(ctx, raw, w, h, 4, 8, level, tryBoth)
	if err != nil {
		return EncodedImageStream{}, err
	}
	if compression.Mode == pdfgo.CompressionLossy {
		rgbImg, cErr := cmykImageToNRGBA(ctx, img)
		if cErr == nil {
			if jpg, cs, ok := tryLossyJPEG(ctx, rgbImg, compression.ImageQuality(), len(data)); ok {
				return EncodedImageStream{Dict: makeImageDict(w, h, cs, 8, "DCTDecode", nil, interpolate), Data: jpg}, nil
			}
			if err := ctx.Err(); err != nil {
				return EncodedImageStream{}, err
			}
		} else if err := ctx.Err(); err != nil {
			return EncodedImageStream{}, err
		}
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
	data, parms, err := compressImageSamples(ctx, raw, w, h, 1, 16, level, tryBoth)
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
	rgbData, rgbParms, err := compressImageSamples(ctx, rgb, w, h, 3, 16, level, tryBoth)
	if err != nil {
		return EncodedImageStream{}, err
	}
	res := EncodedImageStream{
		Dict: makeImageDict(w, h, "DeviceRGB", 16, "FlateDecode", rgbParms, interpolate),
		Data: rgbData,
	}
	if hasAlpha {
		aData, aParms, err := compressImageSamples(ctx, alpha, w, h, 1, 16, level, tryBoth)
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
	rgbData, rgbParms, err := compressImageSamples(ctx, rgb, w, h, 3, 16, level, tryBoth)
	if err != nil {
		return EncodedImageStream{}, err
	}
	res := EncodedImageStream{
		Dict: makeImageDict(w, h, "DeviceRGB", 16, "FlateDecode", rgbParms, interpolate),
		Data: rgbData,
	}
	if hasAlpha {
		aData, aParms, err := compressImageSamples(ctx, alpha, w, h, 1, 16, level, tryBoth)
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
			comp, err := compressFlateContext(ctx, level, packed)
			if err != nil {
				return EncodedImageStream{}, err
			}
			return EncodedImageStream{Dict: makeImageDict(w, h, "DeviceGray", 1, "FlateDecode", nil, interpolate), Data: comp}, nil
		}
		comp, parms, err := compressImageSamples(ctx, gray, w, h, 1, 8, level, tryBoth)
		if err != nil {
			return EncodedImageStream{}, err
		}
		mainData := comp
		mainDict := makeImageDict(w, h, "DeviceGray", 8, "FlateDecode", parms, interpolate)
		if compression.Mode == pdfgo.CompressionLossy {
			grayImg := &image.Gray{Pix: gray, Stride: w, Rect: image.Rect(0, 0, w, h)}
			if jpg, cs, ok := tryLossyJPEG(ctx, grayImg, compression.ImageQuality(), len(mainData)); ok {
				mainData = jpg
				mainDict = makeImageDict(w, h, cs, 8, "DCTDecode", nil, interpolate)
			} else if err := ctx.Err(); err != nil {
				return EncodedImageStream{}, err
			}
		}
		return EncodedImageStream{Dict: mainDict, Data: mainData}, nil
	}
	switch typed := pixels.(type) {
	case *image.Paletted:
		if len(typed.Palette) > 0 {
			return encodePalettedPDFImage(ctx, typed, compression, level, interpolate)
		}
	case *image.NRGBA, *image.RGBA:
		return encodeRGBA8Streaming(ctx, pixels, compression, level, interpolate)
	case *image.YCbCr:
		return encodeYCbCrPDFImage(ctx, typed, compression, level, interpolate)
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
	nrgbaRow := make([]byte, w*4)
	for y := range h {
		if err := ctx.Err(); err != nil {
			return EncodedImageStream{}, err
		}
		baseimage.CopyRowToNRGBA(nrgbaRow, pixels, y)
		dstOff := y * w
		for x := range w {
			si := x * 4
			r, g, bl, a := nrgbaRow[si], nrgbaRow[si+1], nrgbaRow[si+2], nrgbaRow[si+3]
			idx := dstOff + x
			if a != 255 {
				if !hasAlpha {
					ensureAlpha(idx)
					hasAlpha = true
				}
				if a != 0 {
					alphaBinary = false
				}
				alpha[idx] = a
			} else if hasAlpha {
				alpha[idx] = 255
			}
			if a != 0 {
				ri := idx * 3
				rgb[ri], rgb[ri+1], rgb[ri+2] = r, g, bl
				if r != g || g != bl {
					isGray = false
					isBinary = false
				} else if r != 0 && r != 255 {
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
			comp, err := compressFlateContext(ctx, level, packed)
			if err != nil {
				return EncodedImageStream{}, err
			}
			mainData = comp
			mainDict = makeImageDict(w, h, "DeviceGray", 1, "FlateDecode", nil, interpolate)
		} else {
			comp, parms, err := compressImageSamples(ctx, gray, w, h, 1, 8, level, tryBoth)
			if err != nil {
				return EncodedImageStream{}, err
			}
			mainData = comp
			mainDict = makeImageDict(w, h, "DeviceGray", 8, "FlateDecode", parms, interpolate)
			if compression.Mode == pdfgo.CompressionLossy {
				if !hasAlpha {
					grayImg := &image.Gray{Pix: gray, Stride: w, Rect: image.Rect(0, 0, w, h)}
					if jpg, cs, ok := tryLossyJPEG(ctx, grayImg, compression.ImageQuality(), len(mainData)); ok {
						mainData = jpg
						mainDict = makeImageDict(w, h, cs, 8, "DCTDecode", nil, interpolate)
					} else if err := ctx.Err(); err != nil {
						return EncodedImageStream{}, err
					}
				} else if jpg, cs, ok := tryLossyAlphaJPEGFromSamples(ctx, gray, alpha, w, h, true, compression.ImageQuality(), len(mainData)); ok {
					mainData = jpg
					mainDict = makeImageDict(w, h, cs, 8, "DCTDecode", nil, interpolate)
				} else if err := ctx.Err(); err != nil {
					return EncodedImageStream{}, err
				}
			}
		}
	} else {
		comp, parms, err := compressImageSamples(ctx, rgb, w, h, 3, 8, level, tryBoth)
		if err != nil {
			return EncodedImageStream{}, err
		}
		mainData = comp
		mainDict = makeImageDict(w, h, "DeviceRGB", 8, "FlateDecode", parms, interpolate)
		if compression.Mode == pdfgo.CompressionLossy {
			if !hasAlpha {
				if jpg, cs, ok := tryLossyJPEG(ctx, pixels, compression.ImageQuality(), len(mainData)); ok {
					mainData = jpg
					mainDict = makeImageDict(w, h, cs, 8, "DCTDecode", nil, interpolate)
				} else if err := ctx.Err(); err != nil {
					return EncodedImageStream{}, err
				}
			} else if jpg, cs, ok := tryLossyAlphaJPEGFromSamples(ctx, rgb, alpha, w, h, false, compression.ImageQuality(), len(mainData)); ok {
				mainData = jpg
				mainDict = makeImageDict(w, h, cs, 8, "DCTDecode", nil, interpolate)
			} else if err := ctx.Err(); err != nil {
				return EncodedImageStream{}, err
			}
		}
	}
	res := EncodedImageStream{Dict: mainDict, Data: mainData}
	if hasAlpha {
		if alphaBinary {
			packed := pack1BitSamples(alpha, w, h)
			comp, err := compressFlateContext(ctx, level, packed)
			if err != nil {
				return EncodedImageStream{}, err
			}
			res.SMaskDict = makeImageDict(w, h, "DeviceGray", 1, "FlateDecode", nil, interpolate)
			res.SMaskData = comp
		} else {
			comp, parms, err := compressImageSamples(ctx, alpha, w, h, 1, 8, level, tryBoth)
			if err != nil {
				return EncodedImageStream{}, err
			}
			res.SMaskDict = makeImageDict(w, h, "DeviceGray", 8, "FlateDecode", parms, interpolate)
			res.SMaskData = comp
		}
	}
	return res, nil
}

// paletteColorToNRGBA 零装箱将调色板颜色项转换为非预乘color.NRGBA
// 入参: c 调色板颜色
// 返回: color.NRGBA 非预乘颜色
func paletteColorToNRGBA(c color.Color) color.NRGBA {
	switch v := c.(type) {
	case color.NRGBA:
		return v
	case color.RGBA:
		if v.A == 255 {
			return color.NRGBA{R: v.R, G: v.G, B: v.B, A: 255}
		}
		if v.A == 0 {
			return color.NRGBA{}
		}
		da := uint32(v.A)
		return color.NRGBA{
			R: uint8((min(uint32(v.R), da) * 0xffff / da) >> 8),
			G: uint8((min(uint32(v.G), da) * 0xffff / da) >> 8),
			B: uint8((min(uint32(v.B), da) * 0xffff / da) >> 8),
			A: v.A,
		}
	case color.NRGBA64:
		return color.NRGBA{R: uint8(v.R >> 8), G: uint8(v.G >> 8), B: uint8(v.B >> 8), A: uint8(v.A >> 8)}
	case color.Gray:
		return color.NRGBA{R: v.Y, G: v.Y, B: v.Y, A: 255}
	}
	r, g, b, a := c.RGBA()
	if a == 0 {
		return color.NRGBA{}
	}
	if a != 0xffff {
		r = min(r, a) * 0xffff / a
		g = min(g, a) * 0xffff / a
		b = min(b, a) * 0xffff / a
	}
	return color.NRGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: uint8(a >> 8)}
}

// packSubByteIndices 将调色板索引按1/2/4位大端序紧凑打包为PDF Indexed图像样本流
// 入参: src 调色板图像, b 图像范围, bpc 位深(1/2/4), remap 可选索引重映射表, useRemap 是否启用重映射
// 返回: []byte 打包后的字节流
func packSubByteIndices(src *image.Paletted, b image.Rectangle, bpc int, remap *[256]uint8, useRemap bool) []byte {
	w, h := b.Dx(), b.Dy()
	rowBytes := int((uint64(w)*uint64(bpc) + 7) / 8)
	out := make([]byte, rowBytes*h)
	for y := range h {
		sOff := src.PixOffset(b.Min.X, b.Min.Y+y)
		sRow := src.Pix[sOff : sOff+w]
		dRow := out[y*rowBytes : (y+1)*rowBytes]
		switch bpc {
		case 1:
			for x := range w {
				v := sRow[x]
				if useRemap {
					v = remap[v]
				}
				if v&1 != 0 {
					dRow[x>>3] |= 0x80 >> uint(x&7)
				}
			}
		case 2:
			for x := range w {
				v := sRow[x]
				if useRemap {
					v = remap[v]
				}
				dRow[x>>2] |= (v & 3) << uint(6-(x&3)*2)
			}
		case 4:
			for x := range w {
				v := sRow[x]
				if useRemap {
					v = remap[v]
				}
				if x&1 == 0 {
					dRow[x>>1] = (v & 15) << 4
				} else {
					dRow[x>>1] |= v & 15
				}
			}
		}
	}
	return out
}

// encodePalettedPDFImage 为*image.Paletted执行零展开原生Indexed直出及半透明LUT行级流式编码
// 入参: ctx 取消上下文, src 调色板图像, compression 压缩配置, level zlib级别, interpolate 可选插值开关
// 返回: EncodedImageStream 编码结果, error 编码或取消错误
func encodePalettedPDFImage(ctx context.Context, src *image.Paletted, compression pdfgo.CompressionOptions, level int, interpolate *bool) (EncodedImageStream, error) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	n := w * h
	palLen := min(len(src.Palette), 256)
	var lut [256]color.NRGBA
	palHasAlpha := false
	palIsGray := true
	for i := range palLen {
		c := paletteColorToNRGBA(src.Palette[i])
		lut[i] = c
		if c.A != 255 {
			palHasAlpha = true
		}
		if c.A != 0 && (c.R != c.G || c.G != c.B) {
			palIsGray = false
		}
	}
	tryBoth := compression.Mode == pdfgo.CompressionLossless
	if !palHasAlpha && palLen == 256 && !palIsGray {
		palBytes := make([]byte, 256*3)
		for i := range 256 {
			palBytes[i*3], palBytes[i*3+1], palBytes[i*3+2] = lut[i].R, lut[i].G, lut[i].B
		}
		var idxRaw []byte
		start := src.PixOffset(b.Min.X, b.Min.Y)
		if src.Stride == w && start >= 0 && start+n <= len(src.Pix) {
			idxRaw = src.Pix[start : start+n]
		} else {
			idxRaw = make([]byte, n)
			for y := range h {
				if y&63 == 0 {
					if err := ctx.Err(); err != nil {
						return EncodedImageStream{}, err
					}
				}
				off := src.PixOffset(b.Min.X, b.Min.Y+y)
				copy(idxRaw[y*w:(y+1)*w], src.Pix[off:off+w])
			}
		}
		comp, parms, err := compressIndexed8Samples(ctx, idxRaw, w, h, level, tryBoth)
		if err != nil {
			return EncodedImageStream{}, err
		}
		mainData := comp
		mainDict := makeIndexedImageDict(w, h, 255, palBytes, 8, parms, interpolate)
		if compression.Mode == pdfgo.CompressionLossy {
			if jpg, cs, ok := tryLossyJPEG(ctx, src, compression.ImageQuality(), len(mainData)); ok {
				mainData = jpg
				mainDict = makeImageDict(w, h, cs, 8, "DCTDecode", nil, interpolate)
			} else if err := ctx.Err(); err != nil {
				return EncodedImageStream{}, err
			}
		}
		return EncodedImageStream{Dict: mainDict, Data: mainData}, nil
	}
	var used [256]bool
	for y := range h {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return EncodedImageStream{}, err
			}
		}
		off := src.PixOffset(b.Min.X, b.Min.Y+y)
		row := src.Pix[off : off+w]
		for _, idx := range row {
			used[idx] = true
		}
	}
	hasAlpha := false
	hasSemiAlpha := false
	isGray := true
	isBinary := true
	zeroCount := 0
	zeroIdx := 0
	usedCount := 0
	maxIdx := 0
	hasOutOfPal := false
	for i := range 256 {
		if !used[i] {
			continue
		}
		usedCount++
		if i >= palLen {
			hasOutOfPal = true
		}
		if i > maxIdx {
			maxIdx = i
		}
		c := lut[i]
		if i >= palLen {
			c = lut[0]
		}
		if c.A != 255 {
			hasAlpha = true
			if c.A == 0 {
				zeroCount++
				zeroIdx = i
			} else {
				hasSemiAlpha = true
			}
		}
		if c.A != 0 {
			if c.R != c.G || c.G != c.B {
				isGray = false
				isBinary = false
			} else if c.R != 0 && c.R != 255 {
				isBinary = false
			}
		}
	}
	if hasSemiAlpha {
		return encodePalettedSemiAlphaStreaming(ctx, src, &lut, palLen, isGray, isBinary, compression, level, interpolate)
	}
	if !hasAlpha && isGray && isBinary {
		rowBytes := int((uint64(w) + 7) / 8)
		packed := make([]byte, rowBytes*h)
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return EncodedImageStream{}, err
				}
			}
			off := src.PixOffset(b.Min.X, b.Min.Y+y)
			sRow := src.Pix[off : off+w]
			dRow := packed[y*rowBytes : (y+1)*rowBytes]
			for x := range w {
				idx := sRow[x]
				if int(idx) >= palLen {
					idx = 0
				}
				if lut[idx].R != 0 {
					dRow[x>>3] |= 0x80 >> uint(x&7)
				}
			}
		}
		comp, err := compressFlateContext(ctx, level, packed)
		if err != nil {
			return EncodedImageStream{}, err
		}
		return EncodedImageStream{Dict: makeImageDict(w, h, "DeviceGray", 1, "FlateDecode", nil, interpolate), Data: comp}, nil
	}
	var remap [256]uint8
	useRemap := hasOutOfPal || (usedCount <= 16 && maxIdx >= usedCount)
	hival := maxIdx
	var palBytes []byte
	mappedZeroIdx := zeroIdx
	if useRemap {
		nextID := 0
		for i := range 256 {
			if !used[i] {
				continue
			}
			c := lut[i]
			if i >= palLen {
				c = lut[0]
			}
			remap[i] = uint8(nextID)
			if hasAlpha && zeroCount == 1 && i == zeroIdx {
				mappedZeroIdx = nextID
			}
			palBytes = append(palBytes, c.R, c.G, c.B)
			nextID++
		}
		hival = max(0, nextID-1)
	} else {
		palBytes = make([]byte, (hival+1)*3)
		for i := range hival + 1 {
			palBytes[i*3], palBytes[i*3+1], palBytes[i*3+2] = lut[i].R, lut[i].G, lut[i].B
		}
	}
	bpc := 8
	switch {
	case hival <= 1:
		bpc = 1
	case hival <= 3:
		bpc = 2
	case hival <= 15:
		bpc = 4
	}
	var mainData []byte
	var mainParms pdfgo.Dictionary
	var err error
	if bpc < 8 {
		packed := packSubByteIndices(src, b, bpc, &remap, useRemap)
		mainData, err = compressFlateContext(ctx, level, packed)
		if err != nil {
			return EncodedImageStream{}, err
		}
	} else {
		var idxRaw []byte
		start := src.PixOffset(b.Min.X, b.Min.Y)
		if !useRemap && src.Stride == w && start >= 0 && start+n <= len(src.Pix) {
			idxRaw = src.Pix[start : start+n]
		} else {
			idxRaw = make([]byte, n)
			for y := range h {
				if y&63 == 0 {
					if err := ctx.Err(); err != nil {
						return EncodedImageStream{}, err
					}
				}
				off := src.PixOffset(b.Min.X, b.Min.Y+y)
				sRow := src.Pix[off : off+w]
				dRow := idxRaw[y*w : (y+1)*w]
				if useRemap {
					for x := range w {
						dRow[x] = remap[sRow[x]]
					}
				} else {
					copy(dRow, sRow)
				}
			}
		}
		mainData, mainParms, err = compressIndexed8Samples(ctx, idxRaw, w, h, level, tryBoth)
		if err != nil {
			return EncodedImageStream{}, err
		}
	}
	mainDict := makeIndexedImageDict(w, h, hival, palBytes, bpc, mainParms, interpolate)
	if !hasAlpha && compression.Mode == pdfgo.CompressionLossy {
		var jpegSrc image.Image = src
		if isGray {
			grayImg := image.NewGray(image.Rect(0, 0, w, h))
			for y := range h {
				if y&63 == 0 {
					if err := ctx.Err(); err != nil {
						return EncodedImageStream{}, err
					}
				}
				sOff := src.PixOffset(b.Min.X, b.Min.Y+y)
				sRow := src.Pix[sOff : sOff+w]
				dRow := grayImg.Pix[y*grayImg.Stride : y*grayImg.Stride+w]
				for x := range w {
					idx := int(sRow[x])
					if idx >= palLen {
						idx = 0
					}
					dRow[x] = lut[idx].R
				}
			}
			jpegSrc = grayImg
		}
		if jpg, cs, ok := tryLossyJPEG(ctx, jpegSrc, compression.ImageQuality(), len(mainData)); ok {
			return EncodedImageStream{Dict: makeImageDict(w, h, cs, 8, "DCTDecode", nil, interpolate), Data: jpg}, nil
		}
		if err := ctx.Err(); err != nil {
			return EncodedImageStream{}, err
		}
	}
	res := EncodedImageStream{Dict: mainDict, Data: mainData}
	if hasAlpha {
		if zeroCount == 1 {
			res.Dict["Mask"] = pdfgo.Array{pdfgo.Integer(mappedZeroIdx), pdfgo.Integer(mappedZeroIdx)}
		} else {
			rowBytes := int((uint64(w) + 7) / 8)
			maskPacked := make([]byte, rowBytes*h)
			for y := range h {
				if y&63 == 0 {
					if err := ctx.Err(); err != nil {
						return EncodedImageStream{}, err
					}
				}
				off := src.PixOffset(b.Min.X, b.Min.Y+y)
				sRow := src.Pix[off : off+w]
				dRow := maskPacked[y*rowBytes : (y+1)*rowBytes]
				for x := range w {
					idx := sRow[x]
					if int(idx) >= palLen {
						idx = 0
					}
					if lut[idx].A != 0 {
						dRow[x>>3] |= 0x80 >> uint(x&7)
					}
				}
			}
			maskComp, err := compressFlateContext(ctx, level, maskPacked)
			if err != nil {
				return EncodedImageStream{}, err
			}
			res.SMaskDict = makeImageDict(w, h, "DeviceGray", 1, "FlateDecode", nil, interpolate)
			res.SMaskData = maskComp
		}
	}
	return res, nil
}

// encodePalettedSemiAlphaStreaming 对含多级半透明的调色板图像以预展开LUT行级流式编码RGB/Gray与8位SMask
// 入参: ctx 取消上下文, src 调色板图像, lut 预展开NRGBA表, palLen 有效调色板数, isGray 是否灰度, isBinary 是否二值, compression 压缩配置, level zlib级别, interpolate 可选插值开关
// 返回: EncodedImageStream 编码结果, error 编码或取消错误
func encodePalettedSemiAlphaStreaming(ctx context.Context, src *image.Paletted, lut *[256]color.NRGBA, palLen int, isGray, isBinary bool, compression pdfgo.CompressionOptions, level int, interpolate *bool) (EncodedImageStream, error) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	var fastLUT [256]color.NRGBA
	for i := range 256 {
		c := lut[0]
		if i < palLen {
			c = lut[i]
		}
		if c.A == 0 {
			fastLUT[i] = color.NRGBA{}
		} else {
			fastLUT[i] = c
		}
	}
	stepY := max(1, h/32)
	var rgbPlain, rgbUp, aPlain, aUp uint64
	absI8 := func(v byte) uint64 {
		d := int(int8(v))
		if d < 0 {
			d = -d
		}
		return uint64(d)
	}
	if h > 1 {
		for y := 1; y < h; y += stepY {
			curRow := src.Pix[src.PixOffset(b.Min.X, b.Min.Y+y):]
			prevRow := src.Pix[src.PixOffset(b.Min.X, b.Min.Y+y-1):]
			for x := 0; x < w; x += 8 {
				cc := fastLUT[curRow[x]]
				pc := fastLUT[prevRow[x]]
				rgbPlain += absI8(cc.R)
				rgbUp += absI8(cc.R - pc.R)
				aPlain += absI8(cc.A)
				aUp += absI8(cc.A - pc.A)
			}
		}
	}
	rgbPreferUp := h > 1 && w*h*3 >= 64 && rgbUp < rgbPlain
	alphaPreferUp := h > 1 && w*h >= 64 && aUp < aPlain
	tryBoth := compression.Mode == pdfgo.CompressionLossless
	streamPass := func(useMainUp, useAlphaUp, needMain, needAlpha bool) ([]byte, []byte, error) {
		var mainBuf, alphaBuf bytes.Buffer
		var mainZW, alphaZW *gfxgo.ZlibWriter
		if needMain {
			mainBuf.Grow(min(max(256, w*h/2), 4<<20))
			mainZW = gfxgo.AcquireZlibWriter(&mainBuf, level)
			defer func() {
				if mainZW != nil {
					_ = mainZW.Close()
					gfxgo.ReleaseZlibWriter(mainZW)
				}
			}()
		}
		if needAlpha {
			alphaBuf.Grow(min(max(256, w*h/4), 2<<20))
			alphaZW = gfxgo.AcquireZlibWriter(&alphaBuf, level)
			defer func() {
				if alphaZW != nil {
					_ = alphaZW.Close()
					gfxgo.ReleaseZlibWriter(alphaZW)
				}
			}()
		}
		var mainCur, mainPrev, mainEnc, mainPack []byte
		if needMain {
			if isGray {
				mainCur = make([]byte, w)
				if isBinary {
					mainPack = make([]byte, (w+7)/8)
				} else if useMainUp {
					mainPrev = make([]byte, w)
					mainEnc = make([]byte, w+1)
				}
			} else {
				mainCur = make([]byte, w*3)
				if useMainUp {
					mainPrev = make([]byte, w*3)
					mainEnc = make([]byte, w*3+1)
				}
			}
		}
		var aCur, aPrev, aEnc []byte
		if needAlpha {
			aCur = make([]byte, w)
			if useAlphaUp {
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
			sOff := src.PixOffset(b.Min.X, b.Min.Y+y)
			sRow := src.Pix[sOff : sOff+w]
			if needMain && needAlpha {
				if isGray {
					for x := range w {
						c := fastLUT[sRow[x]]
						mainCur[x] = c.R
						aCur[x] = c.A
					}
				} else {
					for x := range w {
						c := fastLUT[sRow[x]]
						ri := x * 3
						mainCur[ri], mainCur[ri+1], mainCur[ri+2] = c.R, c.G, c.B
						aCur[x] = c.A
					}
				}
			} else if needMain {
				if isGray {
					for x := range w {
						mainCur[x] = fastLUT[sRow[x]].R
					}
				} else {
					for x := range w {
						c := fastLUT[sRow[x]]
						ri := x * 3
						mainCur[ri], mainCur[ri+1], mainCur[ri+2] = c.R, c.G, c.B
					}
				}
			} else if needAlpha {
				for x := range w {
					aCur[x] = fastLUT[sRow[x]].A
				}
			}
			if needMain {
				if isGray && isBinary {
					pack1BitRow(mainCur, mainPack)
					if _, err := mainZW.Write(mainPack); err != nil {
						return nil, nil, err
					}
				} else {
					var prev []byte
					if y > 0 {
						prev = mainPrev
					}
					if err := writeStreamRow(mainZW, mainCur, prev, mainEnc, useMainUp); err != nil {
						return nil, nil, err
					}
					if useMainUp {
						mainPrev, mainCur = mainCur, mainPrev
					}
				}
			}
			if needAlpha {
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
		if mainZW != nil {
			if err := mainZW.Close(); err != nil {
				return nil, nil, err
			}
			gfxgo.ReleaseZlibWriter(mainZW)
			mainZW = nil
		}
		if alphaZW != nil {
			if err := alphaZW.Close(); err != nil {
				return nil, nil, err
			}
			gfxgo.ReleaseZlibWriter(alphaZW)
			alphaZW = nil
		}
		return mainBuf.Bytes(), alphaBuf.Bytes(), nil
	}
	canMainUp := h > 1 && !isBinary && ((isGray && w*h >= 64) || (!isGray && w*h*3 >= 64))
	canAlphaUp := h > 1 && w*h >= 64
	var mainData, alphaData []byte
	var mainUp, alphaUp bool
	var err error
	if !tryBoth {
		mainUp = canMainUp && rgbPreferUp
		alphaUp = canAlphaUp && alphaPreferUp
		mainData, alphaData, err = streamPass(mainUp, alphaUp, true, true)
		if err != nil {
			return EncodedImageStream{}, err
		}
	} else {
		mainData, alphaData, err = streamPass(false, false, true, true)
		if err != nil {
			return EncodedImageStream{}, err
		}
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
	if isGray {
		if isBinary {
			mainDict = makeImageDict(w, h, "DeviceGray", 1, "FlateDecode", nil, interpolate)
		} else {
			var parms pdfgo.Dictionary
			if mainUp {
				parms = makeUpDecodeParms(w, 1, 8)
			}
			mainDict = makeImageDict(w, h, "DeviceGray", 8, "FlateDecode", parms, interpolate)
			if compression.Mode == pdfgo.CompressionLossy && lossyAlphaBleedAllowed(w, h, true) {
				gray := make([]byte, w*h)
				alpha := make([]byte, w*h)
				for y := range h {
					if y&63 == 0 {
						if err := ctx.Err(); err != nil {
							return EncodedImageStream{}, err
						}
					}
					sRow := src.Pix[src.PixOffset(b.Min.X, b.Min.Y+y) : src.PixOffset(b.Min.X, b.Min.Y+y)+w]
					for x := range w {
						c := fastLUT[sRow[x]]
						gray[y*w+x] = c.R
						alpha[y*w+x] = c.A
					}
				}
				if jpg, cs, ok := tryLossyAlphaJPEGFromSamples(ctx, gray, alpha, w, h, true, compression.ImageQuality(), len(mainData)); ok {
					mainData = jpg
					mainDict = makeImageDict(w, h, cs, 8, "DCTDecode", nil, interpolate)
				} else if err := ctx.Err(); err != nil {
					return EncodedImageStream{}, err
				}
			}
		}
	} else {
		var parms pdfgo.Dictionary
		if mainUp {
			parms = makeUpDecodeParms(w, 3, 8)
		}
		mainDict = makeImageDict(w, h, "DeviceRGB", 8, "FlateDecode", parms, interpolate)
		if compression.Mode == pdfgo.CompressionLossy && lossyAlphaBleedAllowed(w, h, false) {
			rgb := make([]byte, w*h*3)
			alpha := make([]byte, w*h)
			for y := range h {
				if y&63 == 0 {
					if err := ctx.Err(); err != nil {
						return EncodedImageStream{}, err
					}
				}
				sRow := src.Pix[src.PixOffset(b.Min.X, b.Min.Y+y) : src.PixOffset(b.Min.X, b.Min.Y+y)+w]
				for x := range w {
					c := fastLUT[sRow[x]]
					ri := (y*w + x) * 3
					rgb[ri], rgb[ri+1], rgb[ri+2] = c.R, c.G, c.B
					alpha[y*w+x] = c.A
				}
			}
			if jpg, cs, ok := tryLossyAlphaJPEGFromSamples(ctx, rgb, alpha, w, h, false, compression.ImageQuality(), len(mainData)); ok {
				mainData = jpg
				mainDict = makeImageDict(w, h, cs, 8, "DCTDecode", nil, interpolate)
			} else if err := ctx.Err(); err != nil {
				return EncodedImageStream{}, err
			}
		}
	}
	var aParms pdfgo.Dictionary
	if alphaUp {
		aParms = makeUpDecodeParms(w, 1, 8)
	}
	return EncodedImageStream{
		Dict:      mainDict,
		Data:      mainData,
		SMaskDict: makeImageDict(w, h, "DeviceGray", 8, "FlateDecode", aParms, interpolate),
		SMaskData: alphaData,
	}, nil
}

// ycbcrToRGBExact 按与标准库color.YCbCrToRGB逐bit等价的整数公式转换单像素YCbCr为RGB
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

// extractYCbCrRow 将*image.YCbCr单行按子采样比例直读切片并写入3字节RGB行缓冲
// 入参: src YCbCr源图, b 图像范围, y 相对行号, rgbDst 目标RGB行缓冲
func extractYCbCrRow(src *image.YCbCr, b image.Rectangle, y int, rgbDst []byte) {
	w := b.Dx()
	sy := b.Min.Y + y
	yOff := src.YOffset(b.Min.X, sy)
	yRow := src.Y[yOff : yOff+w]
	sub := src.SubsampleRatio
	if sub == image.YCbCrSubsampleRatio444 || sub == image.YCbCrSubsampleRatio440 {
		cOff := src.COffset(b.Min.X, sy)
		cbRow := src.Cb[cOff : cOff+w]
		crRow := src.Cr[cOff : cOff+w]
		for x := range w {
			r, g, bl := ycbcrToRGBExact(yRow[x], cbRow[x], crRow[x])
			ri := x * 3
			rgbDst[ri], rgbDst[ri+1], rgbDst[ri+2] = r, g, bl
		}
		return
	}
	if (sub == image.YCbCrSubsampleRatio422 || sub == image.YCbCrSubsampleRatio420) && (b.Min.X&1) == 0 {
		cOff := src.COffset(b.Min.X, sy)
		cw := (w + 1) >> 1
		cbRow := src.Cb[cOff : cOff+cw]
		crRow := src.Cr[cOff : cOff+cw]
		for x := range w {
			cx := x >> 1
			r, g, bl := ycbcrToRGBExact(yRow[x], cbRow[cx], crRow[cx])
			ri := x * 3
			rgbDst[ri], rgbDst[ri+1], rgbDst[ri+2] = r, g, bl
		}
		return
	}
	for x := range w {
		ci := src.COffset(b.Min.X+x, sy)
		r, g, bl := ycbcrToRGBExact(yRow[x], src.Cb[ci], src.Cr[ci])
		ri := x * 3
		rgbDst[ri], rgbDst[ri+1], rgbDst[ri+2] = r, g, bl
	}
}

// encodeYCbCrPDFImage 对*image.YCbCr执行零整图RGB分配的行级流式PDF编码，纯灰场景直走DeviceGray
// 入参: ctx 取消上下文, src YCbCr图像, compression 压缩配置, level zlib级别, interpolate 可选插值开关
// 返回: EncodedImageStream 编码结果, error 编码或取消错误
func encodeYCbCrPDFImage(ctx context.Context, src *image.YCbCr, compression pdfgo.CompressionOptions, level int, interpolate *bool) (EncodedImageStream, error) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	n := w * h
	isChromaNeutral := true
	for y := range h {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return EncodedImageStream{}, err
			}
		}
		sy := b.Min.Y + y
		cStart := src.COffset(b.Min.X, sy)
		cEnd := src.COffset(b.Min.X+w-1, sy) + 1
		for i := cStart; i < cEnd; i++ {
			if src.Cb[i] != 128 || src.Cr[i] != 128 {
				isChromaNeutral = false
				break
			}
		}
		if !isChromaNeutral {
			break
		}
	}
	tryBoth := compression.Mode == pdfgo.CompressionLossless
	if isChromaNeutral {
		var gray []byte
		start := src.YOffset(b.Min.X, b.Min.Y)
		isBinary := true
		if src.YStride == w && start >= 0 && start+n <= len(src.Y) {
			gray = src.Y[start : start+n]
			for _, v := range gray {
				if v != 0 && v != 255 {
					isBinary = false
					break
				}
			}
		} else {
			gray = make([]byte, n)
			for y := range h {
				if y&63 == 0 {
					if err := ctx.Err(); err != nil {
						return EncodedImageStream{}, err
					}
				}
				off := src.YOffset(b.Min.X, b.Min.Y+y)
				sRow := src.Y[off : off+w]
				copy(gray[y*w:(y+1)*w], sRow)
				if isBinary {
					for _, v := range sRow {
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
			comp, err := compressFlateContext(ctx, level, packed)
			if err != nil {
				return EncodedImageStream{}, err
			}
			return EncodedImageStream{Dict: makeImageDict(w, h, "DeviceGray", 1, "FlateDecode", nil, interpolate), Data: comp}, nil
		}
		comp, parms, err := compressImageSamples(ctx, gray, w, h, 1, 8, level, tryBoth)
		if err != nil {
			return EncodedImageStream{}, err
		}
		mainData := comp
		mainDict := makeImageDict(w, h, "DeviceGray", 8, "FlateDecode", parms, interpolate)
		if compression.Mode == pdfgo.CompressionLossy {
			grayImg := &image.Gray{Pix: gray, Stride: w, Rect: image.Rect(0, 0, w, h)}
			if jpg, cs, ok := tryLossyJPEG(ctx, grayImg, compression.ImageQuality(), len(mainData)); ok {
				mainData = jpg
				mainDict = makeImageDict(w, h, cs, 8, "DCTDecode", nil, interpolate)
			} else if err := ctx.Err(); err != nil {
				return EncodedImageStream{}, err
			}
		}
		return EncodedImageStream{Dict: mainDict, Data: mainData}, nil
	}
	stepY := max(1, h/32)
	var plainScore, upScore uint64
	if h > 1 && n*3 >= 64 {
		for y := 1; y < h; y += stepY {
			curY := src.Y[src.YOffset(b.Min.X, b.Min.Y+y):]
			prevY := src.Y[src.YOffset(b.Min.X, b.Min.Y+y-1):]
			for x := 0; x < w; x += 8 {
				pv := int(int8(curY[x]))
				if pv < 0 {
					pv = -pv
				}
				uv := int(int8(curY[x] - prevY[x]))
				if uv < 0 {
					uv = -uv
				}
				plainScore += uint64(pv)
				upScore += uint64(uv)
			}
		}
	}
	canUp := h > 1 && n*3 >= 64
	preferUp := canUp && upScore < plainScore
	streamPass := func(useUp bool) ([]byte, error) {
		var buf bytes.Buffer
		buf.Grow(min(max(256, n), 4<<20))
		zw := gfxgo.AcquireZlibWriter(&buf, level)
		defer func() {
			if zw != nil {
				_ = zw.Close()
				gfxgo.ReleaseZlibWriter(zw)
			}
		}()
		rgbCur := make([]byte, w*3)
		var rgbPrev, rgbEnc []byte
		if useUp {
			rgbPrev = make([]byte, w*3)
			rgbEnc = make([]byte, w*3+1)
		}
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			extractYCbCrRow(src, b, y, rgbCur)
			var prev []byte
			if y > 0 {
				prev = rgbPrev
			}
			if err := writeStreamRow(zw, rgbCur, prev, rgbEnc, useUp); err != nil {
				return nil, err
			}
			if useUp {
				rgbPrev, rgbCur = rgbCur, rgbPrev
			}
		}
		if err := zw.Close(); err != nil {
			return nil, err
		}
		gfxgo.ReleaseZlibWriter(zw)
		zw = nil
		return buf.Bytes(), nil
	}
	var mainData []byte
	var mainUp bool
	var err error
	if !tryBoth {
		mainUp = preferUp
		mainData, err = streamPass(mainUp)
		if err != nil {
			return EncodedImageStream{}, err
		}
	} else {
		mainData, err = streamPass(false)
		if err != nil {
			return EncodedImageStream{}, err
		}
		if canUp {
			upData, uErr := streamPass(true)
			if uErr != nil {
				return EncodedImageStream{}, uErr
			}
			if len(upData) < len(mainData) {
				mainData = upData
				mainUp = true
			}
		}
	}
	var parms pdfgo.Dictionary
	if mainUp {
		parms = makeUpDecodeParms(w, 3, 8)
	}
	mainDict := makeImageDict(w, h, "DeviceRGB", 8, "FlateDecode", parms, interpolate)
	if compression.Mode == pdfgo.CompressionLossy {
		if jpg, cs, ok := tryLossyJPEG(ctx, src, compression.ImageQuality(), len(mainData)); ok {
			mainData = jpg
			mainDict = makeImageDict(w, h, cs, 8, "DCTDecode", nil, interpolate)
		} else if err := ctx.Err(); err != nil {
			return EncodedImageStream{}, err
		}
	}
	return EncodedImageStream{Dict: mainDict, Data: mainData}, nil
}

// compressIndexed8Samples 压缩8位Indexed调色板索引流，默认直接Flate压缩，无损择优模式比较PNG Up预测器
// 入参: ctx 取消上下文, raw 8位索引字节, width 宽度, height 高度, level zlib级别, tryBoth 是否双压择优
// 返回: []byte 压缩载荷, pdfgo.Dictionary 可选解码参数, error 压缩或取消错误
func compressIndexed8Samples(ctx context.Context, raw []byte, width, height, level int, tryBoth bool) ([]byte, pdfgo.Dictionary, error) {
	plain, err := compressFlateContext(ctx, level, raw)
	if err != nil {
		return nil, nil, err
	}
	if !tryBoth || height <= 1 || len(raw) < 64 {
		return plain, nil, nil
	}
	pred, err := compressImageSamplesUp(ctx, raw, height, width, level)
	if err != nil {
		return nil, nil, err
	}
	if len(pred) < len(plain) {
		return pred, makeUpDecodeParms(width, 1, 8), nil
	}
	return plain, nil, nil
}

// makeIndexedImageDict 构造符合ISO 32000-2的Indexed色彩空间PDF图像XObject字典
// 入参: width 宽度, height 高度, hival 最大调色板索引, palette RGB调色板字节, bpc 位深, decodeParms 可选解码参数, interpolate 可选插值开关
// 返回: pdfgo.Dictionary 图像字典
func makeIndexedImageDict(width, height, hival int, palette []byte, bpc int, decodeParms pdfgo.Dictionary, interpolate *bool) pdfgo.Dictionary {
	dict := pdfgo.Dictionary{
		"Type":             pdfgo.Name("XObject"),
		"Subtype":          pdfgo.Name("Image"),
		"Width":            pdfgo.Integer(width),
		"Height":           pdfgo.Integer(height),
		"ColorSpace":       pdfgo.Array{pdfgo.Name("Indexed"), pdfgo.Name("DeviceRGB"), pdfgo.Integer(hival), pdfgo.String(palette)},
		"BitsPerComponent": pdfgo.Integer(bpc),
		"Filter":           pdfgo.Name("FlateDecode"),
	}
	setImageDictInterpolate(dict, bpc, "FlateDecode", interpolate)
	if len(decodeParms) > 0 {
		dict["DecodeParms"] = decodeParms
	}
	return dict
}

// acquirePNGStreamScratch 从池中借用流式RGBA PNG工作区并重置分块与输出缓冲
// 返回: *pngStreamScratch 复用工作区
func acquirePNGStreamScratch() *pngStreamScratch {
	s := pngStreamScratchPool.Get().(*pngStreamScratch)
	s.rgbStage = s.rgbStage[:0]
	s.alphaStage = s.alphaStage[:0]
	s.rgbBuf.Reset()
	s.alphaBuf.Reset()
	return s
}

// releasePNGStreamScratch 将流式RGBA PNG工作区归还缓冲池，释放超限缓冲防驻留
// 入参: s 复用工作区
func releasePNGStreamScratch(s *pngStreamScratch) {
	if s == nil {
		return
	}
	if cap(s.arena) > pngStreamPoolArenaMax {
		s.arena = nil
	}
	if cap(s.rgbStage) > pngStreamStageBytes*4 {
		s.rgbStage = make([]byte, 0, pngStreamStageBytes)
	}
	if cap(s.alphaStage) > pngStreamStageBytes*4 {
		s.alphaStage = make([]byte, 0, pngStreamStageBytes)
	}
	if s.rgbBuf.Cap() > pngStreamPoolOutBufMax {
		s.rgbBuf = bytes.Buffer{}
	} else {
		s.rgbBuf.Reset()
	}
	if s.alphaBuf.Cap() > pngStreamPoolOutBufMax {
		s.alphaBuf = bytes.Buffer{}
	} else {
		s.alphaBuf.Reset()
	}
	pngStreamScratchPool.Put(s)
}

// appendStreamRowStage 将单行原始或Up预测数据追加至64KB分块暂存缓冲，满块时批量提交给ZlibWriter
// 入参: zw 目标ZlibWriter, stage 复用暂存缓冲, cur 当前行, prev 上一行(首行可为nil), useUp 是否启用Up预测器
// 返回: []byte 更新后的暂存缓冲, error 压缩写入错误
func appendStreamRowStage(zw *gfxgo.ZlibWriter, stage, cur, prev []byte, useUp bool) ([]byte, error) {
	need := len(cur)
	if useUp {
		need++
	}
	if len(stage) > 0 && len(stage)+need > cap(stage) {
		if _, err := zw.Write(stage); err != nil {
			return stage[:0], err
		}
		stage = stage[:0]
	}
	if need > cap(stage) {
		stage = make([]byte, 0, max(pngStreamStageBytes, need))
	}
	if !useUp {
		stage = append(stage, cur...)
		return stage, nil
	}
	off := len(stage)
	stage = stage[:off+need]
	stage[off] = 2
	dst := stage[off+1:]
	if prev == nil {
		copy(dst, cur)
	} else {
		for i, v := range cur {
			dst[i] = v - prev[i]
		}
	}
	return stage, nil
}

// encodeRawRGBAPNGStreaming 单遍解压8位RGBA PNG的IDAT载荷并经SIMD反滤波与64KB分块批量压缩为PDF RGB流与惰性8位SMask
// 入参: ctx 取消上下文, idat 合并IDAT载荷, w 图像宽, h 图像高, level zlib级别, interpolate 可选插值开关
// 返回: EncodedImageStream 编码结果, error 解码、压缩或取消错误
func encodeRawRGBAPNGStreaming(ctx context.Context, idat []byte, w, h, level int, interpolate *bool) (EncodedImageStream, error) {
	if _, err := checkedSampleBytes(w, h, 4); err != nil {
		return EncodedImageStream{}, err
	}
	zr, err := gfxgo.AcquireZlibReader(bytes.NewReader(idat))
	if err != nil {
		return EncodedImageStream{}, err
	}
	defer gfxgo.ReleaseZlibReader(zr)
	n := w * h
	rgbUseUp := h > 1 && n*3 >= 64
	alphaUseUp := h > 1 && n >= 64
	sc := acquirePNGStreamScratch()
	defer releasePNGStreamScratch(sc)
	rgbRowLen := w * 3
	estRGBCap := min(max(4096, len(idat)+len(idat)/4, rgbRowLen*2), 4<<20)
	if sc.rgbBuf.Cap() < estRGBCap {
		sc.rgbBuf.Grow(estRGBCap)
	}
	rgbZW := gfxgo.AcquireZlibWriter(&sc.rgbBuf, level)
	defer func() {
		if rgbZW != nil {
			_ = rgbZW.Close()
			gfxgo.ReleaseZlibWriter(rgbZW)
		}
	}()
	var alphaZW *gfxgo.ZlibWriter
	defer func() {
		if alphaZW != nil {
			_ = alphaZW.Close()
			gfxgo.ReleaseZlibWriter(alphaZW)
		}
	}()
	rowBytes := w * 4
	arenaLen := 2*(1+rowBytes) + rgbRowLen + w
	if rgbUseUp {
		arenaLen += rgbRowLen
	}
	if alphaUseUp {
		arenaLen += w
	}
	if cap(sc.arena) < arenaLen {
		sc.arena = make([]byte, arenaLen)
	} else {
		sc.arena = sc.arena[:arenaLen]
	}
	off := 0
	rawCur := sc.arena[off : off+1+rowBytes]
	off += 1 + rowBytes
	rawPrev := sc.arena[off : off+1+rowBytes]
	off += 1 + rowBytes
	rgbCur := sc.arena[off : off+rgbRowLen]
	off += rgbRowLen
	aCur := sc.arena[off : off+w]
	off += w
	var rgbPrev, aPrev []byte
	if rgbUseUp {
		rgbPrev = sc.arena[off : off+rgbRowLen]
		off += rgbRowLen
	}
	if alphaUseUp {
		aPrev = sc.arena[off : off+w]
	}
	rgbStage := sc.rgbStage[:0]
	alphaStage := sc.alphaStage[:0]
	hasAlpha := false
	for y := range h {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return EncodedImageStream{}, err
			}
		}
		if _, err := io.ReadFull(zr, rawCur); err != nil {
			return EncodedImageStream{}, err
		}
		filter := rawCur[0]
		if filter > 4 {
			return EncodedImageStream{}, fmt.Errorf("unsupported PNG filter type %d", filter)
		}
		curRGBA := rawCur[1:]
		var prevRGBA []byte
		if y > 0 {
			prevRGBA = rawPrev[1:]
		}
		gfxgo.UnfilterPNGRow(filter, curRGBA, prevRGBA, 4)
		rowHasAlpha := false
		for x := range w {
			si, ri := x*4, x*3
			a := curRGBA[si+3]
			aCur[x] = a
			if a != 255 {
				rowHasAlpha = true
			}
			if a != 0 {
				rgbCur[ri], rgbCur[ri+1], rgbCur[ri+2] = curRGBA[si], curRGBA[si+1], curRGBA[si+2]
			} else {
				rgbCur[ri], rgbCur[ri+1], rgbCur[ri+2] = 0, 0, 0
			}
		}
		var rPrev []byte
		if y > 0 {
			rPrev = rgbPrev
		}
		rgbStage, err = appendStreamRowStage(rgbZW, rgbStage, rgbCur, rPrev, rgbUseUp)
		if err != nil {
			return EncodedImageStream{}, err
		}
		if !hasAlpha && rowHasAlpha {
			hasAlpha = true
			estAlphaCap := min(max(2048, len(idat)/3, w*2), 2<<20)
			if sc.alphaBuf.Cap() < estAlphaCap {
				sc.alphaBuf.Grow(estAlphaCap)
			}
			alphaZW = gfxgo.AcquireZlibWriter(&sc.alphaBuf, level)
			if y > 0 {
				if alphaUseUp {
					for i := range w {
						aPrev[i] = 255
					}
					alphaStage, err = appendStreamRowStage(alphaZW, alphaStage, aPrev, nil, true)
					if err != nil {
						return EncodedImageStream{}, err
					}
					for i := range y - 1 {
						if i&63 == 0 {
							if err := ctx.Err(); err != nil {
								return EncodedImageStream{}, err
							}
						}
						alphaStage, err = appendStreamRowStage(alphaZW, alphaStage, aPrev, aPrev, true)
						if err != nil {
							return EncodedImageStream{}, err
						}
					}
				} else {
					opaqueRow := make([]byte, w)
					for i := range w {
						opaqueRow[i] = 255
					}
					for i := range y {
						if i&63 == 0 {
							if err := ctx.Err(); err != nil {
								return EncodedImageStream{}, err
							}
						}
						alphaStage, err = appendStreamRowStage(alphaZW, alphaStage, opaqueRow, nil, false)
						if err != nil {
							return EncodedImageStream{}, err
						}
					}
				}
			}
		}
		if hasAlpha {
			var alPrev []byte
			if y > 0 {
				alPrev = aPrev
			}
			alphaStage, err = appendStreamRowStage(alphaZW, alphaStage, aCur, alPrev, alphaUseUp)
			if err != nil {
				return EncodedImageStream{}, err
			}
			if alphaUseUp {
				aPrev, aCur = aCur, aPrev
			}
		}
		rawPrev, rawCur = rawCur, rawPrev
		if rgbUseUp {
			rgbPrev, rgbCur = rgbCur, rgbPrev
		}
	}
	sc.rgbStage = rgbStage
	sc.alphaStage = alphaStage
	if len(rgbStage) > 0 {
		if _, err := rgbZW.Write(rgbStage); err != nil {
			return EncodedImageStream{}, err
		}
	}
	if alphaZW != nil && len(alphaStage) > 0 {
		if _, err := alphaZW.Write(alphaStage); err != nil {
			return EncodedImageStream{}, err
		}
	}
	var extra [1]byte
	if nr, err := zr.Read(extra[:]); nr != 0 || err != io.EOF {
		return EncodedImageStream{}, fmt.Errorf("trailing PNG IDAT data")
	}
	if err := zr.Close(); err != nil {
		return EncodedImageStream{}, err
	}
	if err := rgbZW.Close(); err != nil {
		return EncodedImageStream{}, err
	}
	gfxgo.ReleaseZlibWriter(rgbZW)
	rgbZW = nil
	if alphaZW != nil {
		if err := alphaZW.Close(); err != nil {
			return EncodedImageStream{}, err
		}
		gfxgo.ReleaseZlibWriter(alphaZW)
		alphaZW = nil
	}
	var rgbParms pdfgo.Dictionary
	if rgbUseUp {
		rgbParms = makeUpDecodeParms(w, 3, 8)
	}
	res := EncodedImageStream{
		Dict: makeImageDict(w, h, "DeviceRGB", 8, "FlateDecode", rgbParms, interpolate),
		Data: bytes.Clone(sc.rgbBuf.Bytes()),
	}
	if hasAlpha {
		var aParms pdfgo.Dictionary
		if alphaUseUp {
			aParms = makeUpDecodeParms(w, 1, 8)
		}
		res.SMaskDict = makeImageDict(w, h, "DeviceGray", 8, "FlateDecode", aParms, interpolate)
		res.SMaskData = bytes.Clone(sc.alphaBuf.Bytes())
	}
	return res, nil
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

// writeStreamRow 将单行样本按原始或PNG Up预测器直喂gfxgo高速zlib写入器
// 入参: zw zlib写入器, cur 当前行样本, prev 上一行样本(首行为nil), enc 预测输出行(长度len(cur)+1), useUp 是否启用Up预测器
// 返回: error 写入错误
func writeStreamRow(zw *gfxgo.ZlibWriter, cur, prev, enc []byte, useUp bool) error {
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
		var mainZW, alphaZW *gfxgo.ZlibWriter
		if needMain {
			mainBuf.Grow(min(max(256, w*h/2), 4<<20))
			mainZW = gfxgo.AcquireZlibWriter(&mainBuf, level)
			defer func() {
				if mainZW != nil {
					_ = mainZW.Close()
					gfxgo.ReleaseZlibWriter(mainZW)
				}
			}()
		}
		if needAlpha {
			alphaBuf.Grow(min(max(256, w*h/4), 2<<20))
			alphaZW = gfxgo.AcquireZlibWriter(&alphaBuf, level)
			defer func() {
				if alphaZW != nil {
					_ = alphaZW.Close()
					gfxgo.ReleaseZlibWriter(alphaZW)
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
			gfxgo.ReleaseZlibWriter(mainZW)
			mainZW = nil
		}
		if alphaZW != nil {
			if err := alphaZW.Close(); err != nil {
				return nil, nil, err
			}
			gfxgo.ReleaseZlibWriter(alphaZW)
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
			if compression.Mode == pdfgo.CompressionLossy {
				if !probe.hasAlpha {
					grayImg := image.NewGray(image.Rect(0, 0, w, h))
					rgbRow := make([]byte, w*3)
					for y := range h {
						if y&63 == 0 {
							if err := ctx.Err(); err != nil {
								return EncodedImageStream{}, err
							}
						}
						extractRGBA8Row(pixels, y, w, isNRGBA, rgbRow, nil)
						dstRow := grayImg.Pix[y*grayImg.Stride:]
						for x := range w {
							dstRow[x] = rgbRow[x*3]
						}
					}
					if jpg, cs, ok := tryLossyJPEG(ctx, grayImg, compression.ImageQuality(), len(mainData)); ok {
						mainData = jpg
						mainDict = makeImageDict(w, h, cs, 8, "DCTDecode", nil, interpolate)
					} else if err := ctx.Err(); err != nil {
						return EncodedImageStream{}, err
					}
				} else if jpg, cs, ok := tryLossyAlphaJPEGFromRGBA(ctx, pixels, isNRGBA, true, compression.ImageQuality(), len(mainData)); ok {
					mainData = jpg
					mainDict = makeImageDict(w, h, cs, 8, "DCTDecode", nil, interpolate)
				} else if err := ctx.Err(); err != nil {
					return EncodedImageStream{}, err
				}
			}
		}
	} else {
		var parms pdfgo.Dictionary
		if mainUp {
			parms = makeUpDecodeParms(w, 3, 8)
		}
		mainDict = makeImageDict(w, h, "DeviceRGB", 8, "FlateDecode", parms, interpolate)
		if compression.Mode == pdfgo.CompressionLossy {
			if !probe.hasAlpha {
				if jpg, cs, ok := tryLossyJPEG(ctx, pixels, compression.ImageQuality(), len(mainData)); ok {
					mainData = jpg
					mainDict = makeImageDict(w, h, cs, 8, "DCTDecode", nil, interpolate)
				} else if err := ctx.Err(); err != nil {
					return EncodedImageStream{}, err
				}
			} else if jpg, cs, ok := tryLossyAlphaJPEGFromRGBA(ctx, pixels, isNRGBA, false, compression.ImageQuality(), len(mainData)); ok {
				mainData = jpg
				mainDict = makeImageDict(w, h, cs, 8, "DCTDecode", nil, interpolate)
			} else if err := ctx.Err(); err != nil {
				return EncodedImageStream{}, err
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

// jpegStreamColorSpace 从JPEG码流SOF段读取真实通道数并返回严格匹配的PDF设备色彩空间名
// 入参: data JPEG码流字节
// 返回: string PDF设备色彩空间名, bool 是否成功解析
func jpegStreamColorSpace(data []byte) (string, bool) {
	if len(data) < 4 || data[0] != 0xff || data[1] != 0xd8 {
		return "", false
	}
	i := 2
	for i+1 < len(data) {
		for i < len(data) && data[i] != 0xff {
			i++
		}
		for i < len(data) && data[i] == 0xff {
			i++
		}
		if i >= len(data) {
			break
		}
		marker := data[i]
		i++
		if marker == 0x00 || marker == 0x01 || (marker >= 0xd0 && marker <= 0xd9) {
			continue
		}
		if marker == 0xda {
			break
		}
		if i+2 > len(data) {
			break
		}
		segLen := int(data[i])<<8 | int(data[i+1])
		if segLen < 2 || i+segLen > len(data) {
			break
		}
		if marker >= 0xc0 && marker <= 0xcf && marker != 0xc4 && marker != 0xc8 && marker != 0xcc {
			if segLen < 8 {
				return "", false
			}
			switch data[i+7] {
			case 1:
				return "DeviceGray", true
			case 3:
				return "DeviceRGB", true
			case 4:
				return "DeviceCMYK", true
			default:
				return "", false
			}
		}
		i += segLen
	}
	return "", false
}

// tryLossyJPEG 尝试以gfxgo最优Huffman表编码有损JPEG，仅当体积小于既有无损流且通道数可辨识时采纳
// 入参: ctx 取消上下文, img 源图像, quality JPEG质量, maxBytes 现有无损流字节数
// 返回: []byte JPEG字节, string 匹配JPEG真实通道数的PDF色彩空间名, bool 是否更小可采纳
func tryLossyJPEG(ctx context.Context, img image.Image, quality, maxBytes int) ([]byte, string, bool) {
	var buf bytes.Buffer
	if err := gfxgo.EncodeJPEGContext(ctx, &buf, img, gfxgo.JPEGEncodeOptions{Quality: quality, OptimizeCoding: true}); err != nil {
		return nil, "", false
	}
	cand := buf.Bytes()
	if len(cand) < maxBytes {
		if cs, ok := jpegStreamColorSpace(cand); ok {
			return cand, cs, true
		}
	}
	return nil, "", false
}

// preferUpPredictor 通过8步长低开销行采样提前判定PNG Up预测器是否优于纯Flate，并在采样循环响应取消
// 入参: ctx 取消上下文, raw 紧凑样本字节, height 高度, rowBytes 单行字节数
// 返回: bool 是否优先选择PNG Up预测器, error 取消错误
func preferUpPredictor(ctx context.Context, raw []byte, height, rowBytes int) (bool, error) {
	stepY := max(1, height/32)
	var plainScore, upScore uint64
	for y := 1; y < height; y += stepY {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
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
	return upScore < plainScore, nil
}

// compressFlateContext 按块执行Flate压缩并周期性检查上下文取消，小载荷复用pdfgo快速路径且确保归还池化压缩器
// 入参: ctx 取消上下文, level zlib级别, raw 原始载荷字节
// 返回: []byte 压缩载荷, error 压缩或取消错误
func compressFlateContext(ctx context.Context, level int, raw []byte) ([]byte, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if len(raw) <= pngStreamStageBytes {
		return pdfgo.CompressFlateInto(nil, level, raw)
	}
	var zbuf bytes.Buffer
	zbuf.Grow(min(max(256, len(raw)/2), 4<<20))
	zw := gfxgo.AcquireZlibWriter(&zbuf, level)
	defer func() {
		if zw != nil {
			gfxgo.ReleaseZlibWriter(zw)
		}
	}()
	for off := 0; off < len(raw); off += pngStreamStageBytes {
		if off > 0 && ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		end := min(off+pngStreamStageBytes, len(raw))
		if _, err := zw.Write(raw[off:end]); err != nil {
			return nil, err
		}
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	gfxgo.ReleaseZlibWriter(zw)
	zw = nil
	return zbuf.Bytes(), nil
}

// compressImageSamplesUp 单行流式应用PNG Up预测器并写入池化gfxgo高速zlib压缩器，按行步进与分块响应取消且不泄漏池化资源
// 入参: ctx 取消上下文, raw 紧凑样本字节, height 高度, rowBytes 单行字节数, level zlib级别
// 返回: []byte 压缩载荷, error 压缩或取消错误
func compressImageSamplesUp(ctx context.Context, raw []byte, height, rowBytes, level int) ([]byte, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	var zbuf bytes.Buffer
	zbuf.Grow(min(max(256, len(raw)/2), 4<<20))
	zw := gfxgo.AcquireZlibWriter(&zbuf, level)
	defer func() {
		if zw != nil {
			gfxgo.ReleaseZlibWriter(zw)
		}
	}()
	rowBuf := make([]byte, rowBytes+1)
	rowBuf[0] = 2
	checkStep := max(1, min(64, pngStreamStageBytes/max(1, rowBytes)))
	sinceCheck := 0
	var prev []byte
	for y := range height {
		if ctx != nil && sinceCheck >= checkStep {
			sinceCheck = 0
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		sinceCheck++
		src := raw[y*rowBytes : (y+1)*rowBytes]
		if prev == nil {
			copy(rowBuf[1:], src)
		} else {
			for j := range rowBytes {
				rowBuf[1+j] = src[j] - prev[j]
			}
		}
		if len(rowBuf) <= pngStreamStageBytes {
			if _, err := zw.Write(rowBuf); err != nil {
				return nil, err
			}
		} else {
			for off := 0; off < len(rowBuf); off += pngStreamStageBytes {
				if off > 0 && ctx != nil {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				end := min(off+pngStreamStageBytes, len(rowBuf))
				if _, err := zw.Write(rowBuf[off:end]); err != nil {
					return nil, err
				}
			}
		}
		prev = src
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	gfxgo.ReleaseZlibWriter(zw)
	zw = nil
	return zbuf.Bytes(), nil
}

// compressImageSamples 压缩图像样本，默认模式按8步长采样单遍择优，显式无损模式双压择最小并支持上下文取消
// 入参: ctx 取消上下文, raw 紧凑样本字节, width 宽度, height 高度, colors 通道数, bpc 位深, level zlib级别, tryBoth 是否双压择优
// 返回: []byte 压缩载荷, pdfgo.Dictionary 解码参数(无预测器时为nil), error 压缩或取消错误
func compressImageSamples(ctx context.Context, raw []byte, width, height, colors, bpc, level int, tryBoth bool) ([]byte, pdfgo.Dictionary, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	}
	if width <= 0 || height <= 0 || colors <= 0 || bpc <= 0 {
		return nil, nil, fmt.Errorf("invalid PDF image sample layout")
	}
	bitsPerPixel := uint64(colors) * uint64(bpc)
	if uint64(width) > (math.MaxUint64-7)/bitsPerPixel {
		return nil, nil, fmt.Errorf("PDF image row bytes overflow")
	}
	rowBytesU64 := (uint64(width)*bitsPerPixel + 7) / 8
	limit := uint64(math.MaxInt)
	if rowBytesU64 == 0 || rowBytesU64 > limit || uint64(height) > uint64(len(raw))/rowBytesU64 {
		return nil, nil, fmt.Errorf("invalid PDF image sample buffer")
	}
	rowBytes := int(rowBytesU64)
	canPred := height > 1 && len(raw) >= 64 && rowBytesU64+1 <= limit/uint64(height)
	if !tryBoth {
		if canPred {
			preferUp, err := preferUpPredictor(ctx, raw, height, rowBytes)
			if err != nil {
				return nil, nil, err
			}
			if preferUp {
				pred, err := compressImageSamplesUp(ctx, raw, height, rowBytes, level)
				if err != nil {
					return nil, nil, err
				}
				return pred, makeUpDecodeParms(width, colors, bpc), nil
			}
		}
		plain, err := compressFlateContext(ctx, level, raw)
		return plain, nil, err
	}
	plain, err := compressFlateContext(ctx, level, raw)
	if err != nil {
		return nil, nil, err
	}
	if !canPred {
		return plain, nil, nil
	}
	pred, err := compressImageSamplesUp(ctx, raw, height, rowBytes, level)
	if err != nil {
		return nil, nil, err
	}
	if len(pred) < len(plain) {
		return pred, makeUpDecodeParms(width, colors, bpc), nil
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
	case *image.NRGBA, *image.RGBA, *image.Gray, *image.YCbCr, *image.CMYK, *image.Paletted:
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
