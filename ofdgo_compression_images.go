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

package ofdgo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/png"
	"io"
	"maps"
	"math"
	"strings"
	"sync"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/j2kgo"
	"github.com/xiaoqidun/jxlgo"
	"github.com/xiaoqidun/jxrgo"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	"github.com/xiaoqidun/pdfgo"
)

// outputImageWorkingSetLimit 指定未提供任务预算时的图像成本估算上限
const outputImageWorkingSetLimit = 256 << 20

// compressionPNGEncoderOnce与compressionPNGEncoderVal按需复用并发安全的gfxgo无损PNG编码器
var (
	compressionPNGEncoderOnce sync.Once
	compressionPNGEncoderVal  *gfxgo.PNGEncoder
)

// outputImageNestedKey 标记当前图像优化处于外层并行池中，避免解码器嵌套并发
type outputImageNestedKey struct{}

// compressionImages 记录图片各处使用的最大像素需求
type compressionImages struct {
	ctx           context.Context
	dpi           int
	sizes         map[string]image.Point
	preserve      map[string]bool
	renderer      *Renderer
	patternPage   *Matrix
	patterns      map[*Pattern]bool
	patternVisits map[compressionPatternKey]bool
}

// compressionPatternKey 复用相同底纹的尺寸分析，平移不影响像素需求
type compressionPatternKey struct {
	pattern *Pattern
	linear  [4]float64
}

// outputImageJob 保存独立图片任务，不访问编辑文档或调用进度回调
type outputImageJob struct {
	key        outputImageKey
	data       []byte
	workingSet int
	candidate  []byte
	err        error
}

// outputImageSource 保存已读取资源的摘要和格式，不保留原始编码
type outputImageSource struct {
	key    outputImageKey
	format string
}

// outputImageContext 保留调用方取消检查并支持提前结束并行任务
type outputImageContext struct {
	context.Context
	parent context.Context
}

// compressionImageSize 将毫米显示尺寸换算为像素，非法尺寸不降采样
// 整像素边界消除单位换算产生的单ULP上溢，不降低实际像素需求
// 入参: width 显示宽度, height 显示高度, dpi 分辨率上限
// 返回: image.Point 像素需求
func compressionImageSize(width, height float64, dpi int) image.Point {
	w := math.Ceil(math.Nextafter(width*float64(dpi)/25.4, math.Inf(-1)))
	h := math.Ceil(math.Nextafter(height*float64(dpi)/25.4, math.Inf(-1)))
	if w <= 0 || h <= 0 || math.IsNaN(w) || math.IsNaN(h) || math.IsInf(w, 0) || math.IsInf(h, 0) || w > 1<<30 || h > 1<<30 {
		return image.Point{}
	}
	return image.Pt(int(w), int(h))
}

// outputImageFormat 识别可由资源压缩生成的图片格式
// 入参: data 图片编码
// 返回: string 标准资源格式，未识别时为空
func outputImageFormat(data []byte) string {
	if baseimage.IsJPEG(data) {
		return "JPEG"
	}
	if baseimage.IsPNG(data) {
		return "PNG"
	}
	return ""
}

// isPNGSignature 判断字节是否以标准PNG签名开头
// 入参: data 图像字节
// 返回: bool 是否为PNG格式
func isPNGSignature(data []byte) bool {
	return len(data) >= 8 && data[0] == 0x89 && data[1] == 'P' && data[2] == 'N' && data[3] == 'G' && data[4] == 0x0D && data[5] == 0x0A && data[6] == 0x1A && data[7] == 0x0A
}

// pngChunkInfo 解析PNG块结构以识别宽高、特殊色彩块与像素密度，仅扫描块头不解压像素
// 入参: data PNG原始字节
// 返回: baseimage.Density 像素密度, int 图像宽度, int 图像高度, bool 是否含需保留的特殊色彩块, bool 结构是否合法
func pngChunkInfo(data []byte) (baseimage.Density, int, int, bool, bool) {
	if !isPNGSignature(data) {
		return baseimage.Density{}, 0, 0, false, false
	}
	var density baseimage.Density
	width, height := 0, 0
	special := false
	pos := 8
	for pos <= len(data)-12 {
		chunkLen := binary.BigEndian.Uint32(data[pos : pos+4])
		if uint64(chunkLen) > uint64(len(data)-pos-12) {
			return baseimage.Density{}, 0, 0, false, false
		}
		length := int(chunkLen)
		chunkType := string(data[pos+4 : pos+8])
		payload := data[pos+8 : pos+8+length]
		switch chunkType {
		case "IHDR":
			if length == 13 && width == 0 && height == 0 {
				width = int(binary.BigEndian.Uint32(payload[0:4]))
				height = int(binary.BigEndian.Uint32(payload[4:8]))
			}
		case "PLTE", "IDAT", "IEND", "tRNS":
		case "pHYs":
			if length == 9 {
				x := binary.BigEndian.Uint32(payload[0:4])
				y := binary.BigEndian.Uint32(payload[4:8])
				if x > 0 && y > 0 {
					density = baseimage.Density{X: float64(x), Y: float64(y), Unit: payload[8]}
				}
			}
		case "iCCP", "cHRM", "gAMA", "sRGB", "sBIT", "cICP", "mDCv", "cLLi", "acTL", "fcTL", "fdAT":
			special = true
		default:
			if len(chunkType) == 4 && chunkType[0]&0x20 == 0 {
				special = true
			}
		}
		pos += 12 + length
		if chunkType == "IEND" {
			return density, width, height, special, true
		}
	}
	return baseimage.Density{}, 0, 0, false, false
}

// is16BitImage 判断图像是否包含16位通道精度
// 入参: img 图像实例
// 返回: bool 是否为16位图像
func is16BitImage(img image.Image) bool {
	switch img.(type) {
	case *image.Gray16, *image.RGBA64, *image.NRGBA64:
		return true
	}
	return false
}

// imageIsOpaque 快速判定图像是否完全不透明
// 入参: img 图像实例
// 返回: bool 是否不透明
func imageIsOpaque(img image.Image) bool {
	if opaque, ok := img.(interface{ Opaque() bool }); ok {
		return opaque.Opaque()
	}
	return false
}

// gfxCompressionLevel 将OFD压缩选项映射为gfxgo PNG压缩等级
// 入参: options 压缩选项
// 返回: int PNG压缩等级(1..9)
func gfxCompressionLevel(options CompressionOptions) int {
	if options.Mode == CompressionLossless {
		return 7
	}
	switch options.Level {
	case CompressionStrong:
		return 9
	case CompressionMedium:
		return 7
	default:
		return 6
	}
}

// losslessTIFFFlateLevel 返回无损CMYK TIFF重压使用的Deflate压缩等级
// 入参: options 压缩选项
// 返回: int Deflate压缩等级(1..9)
func losslessTIFFFlateLevel(options CompressionOptions) int {
	if options.Mode == CompressionLossless {
		return 9
	}
	switch options.Level {
	case CompressionStrong:
		return 9
	case CompressionMedium:
		return 7
	default:
		return 6
	}
}

// gfxImageWorkers 返回适合当前并发上下文的图像编码线程数，避免嵌套池过载
// 入参: ctx 取消上下文
// 返回: int 工作线程数
func gfxImageWorkers(ctx context.Context) int {
	if nested, _ := ctx.Value(outputImageNestedKey{}).(bool); nested {
		return 1
	}
	return max(1, conversionWorkers(ctx))
}

// getCompressionPNGEncoder 按需返回跨调用复用的gfxgo无损PNG编码器
// 返回: *gfxgo.PNGEncoder PNG编码器
func getCompressionPNGEncoder() *gfxgo.PNGEncoder {
	compressionPNGEncoderOnce.Do(func() {
		compressionPNGEncoderVal = gfxgo.NewPNGEncoder()
	})
	return compressionPNGEncoderVal
}

// encodePNGWithGFX 使用复用条带状态的gfxgo PNG编码器编码8位图像，16位图像沿用无损16位编码
// 入参: ctx 取消Context, dst 目标输出流, pixels 像素图像, options 压缩选项
// 返回: error 编码或取消错误
func encodePNGWithGFX(ctx context.Context, dst io.Writer, pixels image.Image, options CompressionOptions) error {
	return encodePNGWithGFXKnownOpaque(ctx, dst, pixels, options, imageIsOpaque(pixels))
}

// encodePNGWithGFXKnownOpaque 使用已判定的不透明标记编码PNG，避免重复全图像素扫描
// 入参: ctx 取消Context, dst 目标输出流, pixels 像素图像, options 压缩选项, knownOpaque 是否已知不透明
// 返回: error 编码或取消错误
func encodePNGWithGFXKnownOpaque(ctx context.Context, dst io.Writer, pixels image.Image, options CompressionOptions, knownOpaque bool) error {
	if is16BitImage(pixels) {
		return pdfgo.EncodePNGWithOptions(ctx, dst, pixels, options.pdfOptions())
	}
	return gfxgo.EncodePNGContext(ctx, dst, pixels, gfxgo.PNGEncodeOptions{
		CompressionLevel: gfxCompressionLevel(options),
		Workers:          gfxImageWorkers(ctx),
		Encoder:          getCompressionPNGEncoder(),
		KnownOpaque:      knownOpaque,
	})
}

// encodePNGToBytesBounded 在有界体积上限内借用池化缓冲编码PNG，超出上限立即早停零废弃分配
// 入参: ctx 取消Context, pixels 像素图像, options 压缩选项, limit 最大候选字节数
// 返回: []byte PNG编码字节, error 编码、超限或取消错误
func encodePNGToBytesBounded(ctx context.Context, pixels image.Image, options CompressionOptions, limit int) ([]byte, error) {
	return encodePNGToBytesBoundedKnownOpaque(ctx, pixels, options, limit, imageIsOpaque(pixels))
}

// encodePNGToBytesBoundedKnownOpaque 透传已判定不透明标记执行有界PNG编码
// 入参: ctx 取消Context, pixels 像素图像, options 压缩选项, limit 最大候选字节数, knownOpaque 是否已知不透明
// 返回: []byte PNG编码字节, error 编码、超限或取消错误
func encodePNGToBytesBoundedKnownOpaque(ctx context.Context, pixels image.Image, options CompressionOptions, limit int, knownOpaque bool) ([]byte, error) {
	if limit <= 0 {
		return nil, io.ErrShortBuffer
	}
	buf := acquireOutputBytesBuf(min(limit, 512<<10))
	defer releaseOutputBytesBuf(buf)
	bounded := &outputCompressionBuffer{buffer: buf, limit: limit}
	if err := encodePNGWithGFXKnownOpaque(ctx, bounded, pixels, options, knownOpaque); err != nil {
		return nil, err
	}
	return bytes.Clone(buf.Bytes()), nil
}

// encodeImageWithGFX 按无损或有损策略通过gfxgo有界编码图像，有损不透明图像在JPEG与PNG间择小并早停超限候选
// 入参: ctx 取消Context, pixels 像素图像, options 压缩选项, limit 最大候选字节数
// 返回: []byte 图像编码, error 编码、超限或取消错误
func encodeImageWithGFX(ctx context.Context, pixels image.Image, options CompressionOptions, limit int) ([]byte, error) {
	return encodeImageWithGFXKnownOpaque(ctx, pixels, options, limit, imageIsOpaque(pixels))
}

// encodeImageWithGFXKnownOpaque 透传不透明标记执行有界JPEG/PNG编码，消除多次整图Alpha扫描
// 入参: ctx 取消Context, pixels 像素图像, options 压缩选项, limit 最大候选字节数, opaque 是否已知不透明
// 返回: []byte 图像编码, error 编码、超限或取消错误
func encodeImageWithGFXKnownOpaque(ctx context.Context, pixels image.Image, options CompressionOptions, limit int, opaque bool) ([]byte, error) {
	if limit <= 0 {
		return nil, io.ErrShortBuffer
	}
	if options.Mode == CompressionLossy && opaque {
		jpgBuf := acquireOutputBytesBuf(min(limit, 256<<10))
		defer releaseOutputBytesBuf(jpgBuf)
		jpgOut := &outputCompressionBuffer{buffer: jpgBuf, limit: limit}
		err := gfxgo.EncodeJPEGContext(ctx, jpgOut, pixels, gfxgo.JPEGEncodeOptions{
			Quality:        options.ImageQuality(),
			Workers:        gfxImageWorkers(ctx),
			OptimizeCoding: true,
		})
		if err != nil {
			if errors.Is(err, io.ErrShortBuffer) {
				return encodePNGToBytesBoundedKnownOpaque(ctx, pixels, options, limit, opaque)
			}
			return nil, err
		}
		bounds := pixels.Bounds().Size()
		rawBytes := int64(bounds.X) * int64(bounds.Y) * 3
		if bounds.X*bounds.Y > 65536 && int64(jpgBuf.Len())*5 <= rawBytes*2 {
			return bytes.Clone(jpgBuf.Bytes()), nil
		}
		pngLimit := min(limit, jpgBuf.Len()-1)
		if pngData, pngErr := encodePNGToBytesBoundedKnownOpaque(ctx, pixels, options, pngLimit, opaque); pngErr == nil && len(pngData) < jpgBuf.Len() {
			return pngData, nil
		}
		return bytes.Clone(jpgBuf.Bytes()), nil
	}
	return encodePNGToBytesBoundedKnownOpaque(ctx, pixels, options, limit, opaque)
}

// gifHasMultipleFrames 仅扫描GIF块头以检测是否包含多帧图像描述符，多帧立即跳过免全帧解码
// 入参: data GIF原始字节
// 返回: bool 是否为多帧GIF
func gifHasMultipleFrames(data []byte) bool {
	if len(data) < 13 || (!bytes.HasPrefix(data, []byte("GIF87a")) && !bytes.HasPrefix(data, []byte("GIF89a"))) {
		return false
	}
	pos := 13
	if data[10]&0x80 != 0 {
		pos += 3 * (1 << (int(data[10]&0x07) + 1))
	}
	frames := 0
	for pos < len(data) {
		switch data[pos] {
		case 0x3B:
			return false
		case 0x2C:
			frames++
			if frames >= 2 {
				return true
			}
			if pos+10 > len(data) {
				return false
			}
			packed := data[pos+9]
			pos += 10
			if packed&0x80 != 0 {
				pos += 3 * (1 << (int(packed&0x07) + 1))
			}
			if pos >= len(data) {
				return false
			}
			pos++
			for pos < len(data) {
				n := int(data[pos])
				pos++
				if n == 0 {
					break
				}
				pos += n
			}
		case 0x21:
			if pos+2 > len(data) {
				return false
			}
			pos += 2
			for pos < len(data) {
				n := int(data[pos])
				pos++
				if n == 0 {
					break
				}
				pos += n
			}
		default:
			return false
		}
	}
	return false
}

// optimizePNGResource 使用优化后的gfxgo编码器无损或有损重压标准PNG，保留密度并保护特殊色彩块
// 入参: ctx 取消Context, data PNG编码, options 压缩选项, size 显示像素需求
// 返回: []byte 压缩结果，未变小时保留原数据, error 编码或取消错误
func optimizePNGResource(ctx context.Context, data []byte, options CompressionOptions, size image.Point) ([]byte, error) {
	density, width, height, special, valid := pngChunkInfo(data)
	if !valid || special {
		return pdfgo.OptimizeImageResource(ctx, data, options.pdfOptions(), size)
	}
	if width <= 0 || height <= 0 || int64(width) > outputOptimizationBufferLimit/8/int64(height) {
		return data, ctx.Err()
	}
	pixels, err := png.Decode(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx})
	if err != nil {
		return data, ctx.Err()
	}
	return optimizeRasterResource(ctx, data, pixels, options, size, density)
}

// optimizeImageResource 优化可完整保留的PNG、静态GIF、BMP、TIFF、JPEG XR、JPEG XL及有损JP2，复用图像压缩和降采样策略
// 原始模式及无法保留的色彩配置不转换，仅采用小于原始编码的结果
// 入参: ctx 取消Context, data 图片编码, options 压缩选项, size 像素需求
// 返回: []byte 图片编码，可能引用输入, error 解码、编码或取消错误
func optimizeImageResource(ctx context.Context, data []byte, options CompressionOptions, size image.Point) ([]byte, error) {
	if err := options.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if options.Mode != CompressionUnchanged {
		if baseimage.IsTIFF(data) {
			return optimizeTIFFResource(ctx, data, options, size)
		}
		if baseimage.IsJXR(data) {
			return optimizeJXRResource(ctx, data, options, size)
		}
		if baseimage.IsJXL(data) {
			return optimizeJXLResource(ctx, data, options, size)
		}
		if bytes.HasPrefix(data, []byte("BM")) {
			return optimizeBMPResource(ctx, data, options, size)
		}
		if bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")) {
			return optimizeGIFResource(ctx, data, options, size)
		}
		if options.Mode == CompressionLossy && (isJP2Container(data) || isJ2KCodestream(data)) {
			return optimizeJP2Resource(ctx, data, options, size)
		}
		if isPNGSignature(data) {
			return optimizePNGResource(ctx, data, options, size)
		}
	}
	return pdfgo.OptimizeImageResource(ctx, data, options.pdfOptions(), size)
}

// jxrLosslessPreservable 判断JPEG XR图像是否可无损转换为标准sRGB PNG而不损失CMYK、广色域、HDR、预乘、扩展元数据或高精度采样
// 入参: info JPEG XR图像元数据
// 返回: bool 是否允许在无损压缩模式下转换
func jxrLosslessPreservable(info jxrgo.Info) bool {
	if info.Linear || info.Premultiplied || len(info.ICCProfile) > 0 || len(info.EXIF) > 0 || len(info.GPS) > 0 || len(info.XMP) > 0 || len(info.IPTC) > 0 || info.Description != nil {
		return false
	}
	switch info.ColorSpace {
	case jxrgo.ColorRGB, jxrgo.ColorGray:
	default:
		return false
	}
	if ce := info.ColorEncoding; ce != nil {
		if ce.Primaries != 1 || ce.Transfer != 13 || ce.Matrix != 0 || !ce.FullRange {
			return false
		}
	}
	for _, comp := range info.Components {
		if comp.Format != jxrgo.SampleUnsigned || comp.Precision > 16 {
			return false
		}
	}
	return true
}

// optimizeJXRResource 压缩单帧主图JPEG XR为更小的PNG或有损JPEG，保留容器物理分辨率
// 多帧、预览图及无损模式下无法完整保留色彩与扩展元数据时保持原编码
// 入参: ctx 取消Context, data JPEG XR编码, options 压缩选项, size 显示像素需求
// 返回: []byte 图片编码，解码或重编跳过时保留原文, error 编码或取消错误
func optimizeJXRResource(ctx context.Context, data []byte, options CompressionOptions, size image.Point) ([]byte, error) {
	workers := conversionWorkers(ctx)
	if nested, _ := ctx.Value(outputImageNestedKey{}).(bool); nested {
		workers = 1
	}
	dec, err := jxrgo.NewDecoderBytes(ctx, data, &jxrgo.DecodeOptions{
		Workers: max(1, workers),
		Warning: func(jxrgo.Diagnostic) {},
	})
	if err != nil {
		return data, ctx.Err()
	}
	defer func() { _ = dec.Close() }()
	count, err := dec.ImageCount(ctx)
	if err != nil || count != 1 {
		return data, ctx.Err()
	}
	info := dec.Info()
	if info.ImageType&jxrgo.ImageTypePreview != 0 {
		return data, ctx.Err()
	}
	bounds := info.Bounds.Size()
	if bounds.X <= 0 || bounds.Y <= 0 || int64(bounds.X) > outputOptimizationBufferLimit/8/int64(bounds.Y) {
		return data, ctx.Err()
	}
	if options.Mode == CompressionLossless && !jxrLosslessPreservable(info) {
		return data, ctx.Err()
	}
	var density baseimage.Density
	rx, ry := info.Resolution.X, info.Resolution.Y
	if rx > 0 && ry > 0 && !math.IsNaN(rx) && !math.IsNaN(ry) && !math.IsInf(rx, 0) && !math.IsInf(ry, 0) {
		density = baseimage.Density{X: rx / 0.0254, Y: ry / 0.0254, Unit: 1}
	}
	pixels, err := dec.DecodeDisplay(ctx)
	if err != nil || pixels == nil {
		return data, ctx.Err()
	}
	return optimizeRasterResource(ctx, data, pixels, options, size, density)
}

// jxlLosslessPreservable 判断静态JPEG XL图像是否可无损转换为标准sRGB PNG而不损失广色域、HDR、预乘、扩展元数据或浮点采样
// 入参: info JPEG XL图像元数据
// 返回: bool 是否允许在无损压缩模式下转换
func jxlLosslessPreservable(info jxlgo.Info) bool {
	if info.HaveAnimation || info.BitDepth.FloatSample || info.BitDepth.BitsPerSample > 16 || len(info.ICCProfile) > 0 || len(info.Exif) > 0 || len(info.XML) > 0 || len(info.JUMBF) > 0 {
		return false
	}
	for _, extra := range info.ExtraChannels {
		if extra.Type != jxlgo.ExtraChannelAlpha || extra.AlphaAssociated {
			return false
		}
	}
	ce := info.ColorEncoding
	if ce.ColorSpace != jxlgo.ColorSpaceRGB && ce.ColorSpace != jxlgo.ColorSpaceGray {
		return false
	}
	if ce.ColorSpace == jxlgo.ColorSpaceRGB && ce.Primaries != jxlgo.PrimariesSRGB {
		return false
	}
	return ce.WhitePoint == jxlgo.WhitePointD65 && ce.TransferFunction == jxlgo.TransferSRGB
}

// optimizeJXLResource 压缩静态单帧JPEG XL为更小的标准PNG或有损JPEG，保留EXIF物理分辨率
// 动画及无损模式下无法完整保留色彩与扩展元数据时保持原编码
// 入参: ctx 取消Context, data JPEG XL编码, options 压缩选项, size 显示像素需求
// 返回: []byte 图片编码，解码或重编跳过时保留原文, error 编码或取消错误
func optimizeJXLResource(ctx context.Context, data []byte, options CompressionOptions, size image.Point) ([]byte, error) {
	workers := conversionWorkers(ctx)
	if nested, _ := ctx.Value(outputImageNestedKey{}).(bool); nested {
		workers = 1
	}
	dec, err := jxlgo.NewDecoderBytes(ctx, data, &jxlgo.DecodeOptions{
		Workers: max(1, workers),
		Warning: func(jxlgo.Diagnostic) {},
	})
	if err != nil {
		return data, ctx.Err()
	}
	defer func() { _ = dec.Close() }()
	info := dec.Info()
	if info.HaveAnimation || info.Width <= 0 || info.Height <= 0 || int64(info.Width) > outputOptimizationBufferLimit/8/int64(info.Height) {
		return data, ctx.Err()
	}
	if options.Mode == CompressionLossless && !jxlLosslessPreservable(info) {
		return data, ctx.Err()
	}
	var density baseimage.Density
	if xdpi, ydpi, ok := baseimage.JXLPageDensity(info, 96); ok && xdpi > 0 && ydpi > 0 && finite(xdpi) && finite(ydpi) {
		density = baseimage.Density{X: xdpi / 0.0254, Y: ydpi / 0.0254, Unit: 1}
	}
	raster, err := dec.Decode(ctx)
	if err != nil {
		return data, ctx.Err()
	}
	pixels, err := raster.Display(ctx, &jxlgo.DisplayOptions{ApplyICC: true, UnpremultiplyAlpha: true})
	if err != nil || pixels == nil {
		return data, ctx.Err()
	}
	return optimizeRasterResource(ctx, data, pixels, options, size, density)
}

// optimizeBMPResource 压缩可保留色彩与密度的位图，未知元数据及高精度位域保持原样
// 入参: ctx 取消Context, data BMP编码, options 压缩选项, size 像素需求
// 返回: []byte 图片编码, error 解码、编码或取消错误
func optimizeBMPResource(ctx context.Context, data []byte, options CompressionOptions, size image.Point) ([]byte, error) {
	offset, width, height, depth, compression, err := baseimage.ParseBMPHeader(data)
	if err != nil {
		return data, nil
	}
	if height < 0 {
		height = -height
	}
	if int64(width)*int64(height) > outputOptimizationBufferLimit/4 || compression != 0 && compression != 3 {
		return data, nil
	}
	header := binary.LittleEndian.Uint32(data[14:18])
	if header != 40 && header != 108 && header != 124 {
		return data, nil
	}
	if header >= 108 && binary.LittleEndian.Uint32(data[70:74]) != 0x73524742 {
		return data, nil
	}
	if header == 124 && (binary.LittleEndian.Uint32(data[122:126]) != 0 || binary.LittleEndian.Uint32(data[126:130]) != 0 || binary.LittleEndian.Uint32(data[130:134]) != 0) {
		return data, nil
	}
	stride := (int64(width)*int64(depth) + 31) / 32 * 4
	if int64(offset)+stride*int64(height) > int64(len(data)) {
		return data, nil
	}
	density, ok := baseimage.BMPDensity(data)
	if !ok {
		return data, nil
	}
	if depth == 16 || depth == 32 {
		masks, err := baseimage.BMPColorMasks(data, offset, depth, compression)
		if err != nil {
			return data, nil
		}
		if options.Mode == CompressionLossless {
			for _, mask := range masks {
				if mask.Max > 255 {
					return data, nil
				}
			}
		}
	}
	var pixels image.Image
	if depth == 16 || compression == 3 {
		pixels, err = baseimage.DecodeBMPContext(ctx, data)
	} else {
		pixels, _, err = image.Decode(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx})
	}
	if err != nil {
		return nil, err
	}
	return optimizeRasterResource(ctx, data, pixels, options, size, density)
}

// optimizeRasterResource 编码已解码的资源图片，同步降采样后的像素密度，仅采用更小结果
// 先降采样再编码，绝对密度按最终尺寸量化，相对密度保留精确比例
// 无损有密度时保留PNG，有损模式允许不透明照片转JPEG并同步JFIF密度
// 入参: ctx 取消Context, data 原编码, pixels 像素, options 压缩选项, size 像素需求, density 像素密度
// 返回: []byte 图片编码, error 编码或取消错误
func optimizeRasterResource(ctx context.Context, data []byte, pixels image.Image, options CompressionOptions, size image.Point, density baseimage.Density) ([]byte, error) {
	hasDensity := density.X != 0 || density.Y != 0
	before := pixels.Bounds().Size()
	if options.Mode == CompressionLossy {
		var err error
		pixels, err = pdfgo.ResizeImage(ctx, pixels, size)
		if err != nil {
			return nil, err
		}
	}
	var ok bool
	density, ok = density.Scale(before, pixels.Bounds().Size())
	if !ok {
		return data, ctx.Err()
	}
	maxLimit := min(len(data)-1, outputOptimizationBufferLimit)
	if maxLimit <= 0 {
		return data, ctx.Err()
	}
	var candidate []byte
	var err error
	opaque := imageIsOpaque(pixels)
	if hasDensity && options.Mode != CompressionLossy {
		candidate, err = encodePNGToBytesBoundedKnownOpaque(ctx, pixels, options, maxLimit-baseimage.PNGDensityChunkSize, opaque)
	} else {
		candidate, err = encodeImageWithGFXKnownOpaque(ctx, pixels, options, maxLimit, opaque)
	}
	if err != nil {
		if errors.Is(err, io.ErrShortBuffer) {
			return data, ctx.Err()
		}
		return nil, err
	}
	if hasDensity {
		densityWritten := false
		if baseimage.IsJPEG(candidate) {
			if withDensity, denseOK := baseimage.WithJPEGDensity(candidate, density); denseOK && len(withDensity) <= outputOptimizationBufferLimit {
				candidate = withDensity
				densityWritten = true
			} else {
				var pngErr error
				candidate, pngErr = encodePNGToBytesBoundedKnownOpaque(ctx, pixels, options, maxLimit-baseimage.PNGDensityChunkSize, opaque)
				if pngErr != nil {
					if errors.Is(pngErr, io.ErrShortBuffer) {
						return data, ctx.Err()
					}
					return nil, pngErr
				}
			}
		}
		if !densityWritten {
			if len(candidate) > outputOptimizationBufferLimit-baseimage.PNGDensityChunkSize {
				return data, ctx.Err()
			}
			candidate, ok = baseimage.WithPNGDensity(candidate, density)
			if !ok {
				return data, ctx.Err()
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(candidate) < len(data) {
		return candidate, nil
	}
	return data, nil
}

// optimizeGIFResource 压缩静态单帧GIF为更小的PNG或JPEG，多帧动画保持原样
// 入参: ctx 取消Context, data GIF编码, options 压缩选项, size 显示像素需求
// 返回: []byte 图片编码，不可转换时保留原文, error 编码或取消错误
func optimizeGIFResource(ctx context.Context, data []byte, options CompressionOptions, size image.Point) ([]byte, error) {
	if gifHasMultipleFrames(data) {
		return data, ctx.Err()
	}
	cfg, err := gif.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width) > outputOptimizationBufferLimit/4/int64(cfg.Height) {
		return data, ctx.Err()
	}
	anim, err := gif.DecodeAll(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx})
	if err != nil || len(anim.Image) != 1 {
		return data, ctx.Err()
	}
	frame := anim.Image[0]
	if frame.Bounds() != image.Rect(0, 0, anim.Config.Width, anim.Config.Height) {
		return data, ctx.Err()
	}
	return optimizeRasterResource(ctx, data, frame, options, size, baseimage.Density{})
}

// optimizeJP2Resource 在有损模式下解码JP2或J2K码流并降采样重编为更小的JPEG或PNG
// 入参: ctx 取消Context, data JP2或J2K编码, options 压缩选项, size 显示像素需求
// 返回: []byte 图片编码，解码或重编跳过时保留原文, error 编码或取消错误
func optimizeJP2Resource(ctx context.Context, data []byte, options CompressionOptions, size image.Point) ([]byte, error) {
	info, err := baseimage.DecodeJ2KInfoContext(ctx, data, nil)
	if err != nil {
		return data, ctx.Err()
	}
	bounds := info.Bounds.Size()
	if bounds.X <= 0 || bounds.Y <= 0 || int64(bounds.X) > outputOptimizationBufferLimit/8/int64(bounds.Y) {
		return data, ctx.Err()
	}
	workers := conversionWorkers(ctx)
	if nested, _ := ctx.Value(outputImageNestedKey{}).(bool); nested {
		workers = 1
	}
	pixels, err := baseimage.DecodeJ2KContext(ctx, data, &j2kgo.DecodeOptions{
		Workers: max(1, workers),
	})
	if err != nil || pixels == nil {
		return data, ctx.Err()
	}
	return optimizeRasterResource(ctx, data, pixels, options, size, baseimage.Density{})
}

// tiffLayoutWithinBudget 校验TIFF主目录、透明蒙版子目录及合并显示尺寸是否均处于内存上限内
// 入参: layout TIFF目录布局, limit 字节预算上限
// 返回: bool 是否允许安全解码
func tiffLayoutWithinBudget(layout baseimage.TIFFLayout, limit int64) bool {
	if layout.Width <= 0 || layout.Height <= 0 {
		return false
	}
	pixelSize := int64(layout.DecodedPixelBytes())
	if pixelSize <= 0 || int64(layout.Width) > limit/pixelSize/int64(layout.Height) {
		return false
	}
	if layout.TileWidth != 0 && (layout.TileHeight <= 0 || int64(layout.TileWidth) > limit/pixelSize/int64(layout.TileHeight)) {
		return false
	}
	display := layout.DisplaySize()
	if display.X <= 0 || display.Y <= 0 || int64(display.X) > limit/8/int64(display.Y) {
		return false
	}
	if mask := layout.Transparency; mask != nil {
		if mask.Width <= 0 || mask.Height <= 0 {
			return false
		}
		maskPixel := int64(mask.DecodedPixelBytes())
		if maskPixel <= 0 || int64(mask.Width) > limit/maskPixel/int64(mask.Height) {
			return false
		}
		if mask.TileWidth != 0 && (mask.TileHeight <= 0 || int64(mask.TileWidth) > limit/maskPixel/int64(mask.TileHeight)) {
			return false
		}
	}
	return true
}

// optimizeTIFFResource 压缩单目录TIFF，保留方向、透明度、采样精度及像素密度
// 主图或单个瓦片的预计缓冲超限时保留原编码
// 入参: ctx 取消Context, data TIFF编码, options 压缩选项, size 显示像素需求
// 返回: []byte 图片编码，不可完整转换时保留原文, error 编码或取消错误
func optimizeTIFFResource(ctx context.Context, data []byte, options CompressionOptions, size image.Point) ([]byte, error) {
	layout, err := baseimage.ReadTIFFLayoutContext(ctx, bytes.NewReader(data))
	if err != nil {
		return data, ctx.Err()
	}
	if !tiffLayoutWithinBudget(layout, outputOptimizationBufferLimit) {
		return data, ctx.Err()
	}
	density, ok := baseimage.TIFFConversionDensity(data, layout, options.Mode == CompressionLossy)
	if !ok {
		if options.Mode != CompressionUnchanged {
			recompressed, changed, rErr := codecpdf.RecompressCMYKTIFF(ctx, data, losslessTIFFFlateLevel(options))
			if rErr != nil {
				return data, ctx.Err()
			}
			if changed && len(recompressed) < len(data) {
				return recompressed, nil
			}
		}
		return data, ctx.Err()
	}
	pixels, err := baseimage.DecodeTIFF(ctx, data, layout)
	if err != nil {
		return data, ctx.Err()
	}
	return optimizeRasterResource(ctx, data, pixels, options, size, density)
}

// isJP2Container 判断字节流是否为JP2或JPX容器格式
// 入参: data 原始图像字节
// 返回: bool 是否以JPEG2000容器签名开头
func isJP2Container(data []byte) bool {
	return len(data) >= 12 && bytes.Equal(data[:12], []byte{0x00, 0x00, 0x00, 0x0C, 0x6A, 0x50, 0x20, 0x20, 0x0D, 0x0A, 0x87, 0x0A})
}

// isJ2KCodestream 判断字节流是否为原始JPEG2000码流
// 入参: data 原始图像字节
// 返回: bool 是否以SOC与SIZ标记开头
func isJ2KCodestream(data []byte) bool {
	return len(data) >= 4 && data[0] == 0xFF && data[1] == 0x4F && data[2] == 0xFF && data[3] == 0x51
}

// isJBIG2File 判断字节流是否为独立JBIG2文件
// 入参: data 原始图像字节
// 返回: bool 是否以JBIG2文件魔数开头
func isJBIG2File(data []byte) bool {
	return len(data) >= 8 && bytes.Equal(data[:8], []byte{0x97, 0x4A, 0x42, 0x32, 0x0D, 0x0A, 0x1A, 0x0A})
}

// imageWorkingSet 按当前预算估算图像解码工作量
// 入参: ctx 取消上下文, data 图像编码, limit 估算上限
// 返回: int 工作量字节数
func imageWorkingSet(ctx context.Context, data []byte, limit int) int {
	if len(data) >= limit {
		return limit
	}
	input := bytes.NewReader(data)
	available := limit - len(data)
	if baseimage.IsTIFF(data) {
		layout, err := baseimage.ReadTIFFLayoutContext(ctx, input)
		if err != nil {
			return limit
		}
		return len(data) + tiffImageWorkingSet(layout, available)
	}
	config, _, err := baseimage.DecodeConfigDataContext(ctx, data)
	if err != nil || config.Width <= 0 || config.Height <= 0 {
		return limit
	}
	if config.Width > available/16/config.Height {
		return limit
	}
	return len(data) + config.Width*config.Height*16
}

// tiffImageWorkingSet 分别估算显示缓冲及主图、蒙版的完整瓦片存储，超预算时返回上限
// 入参: layout 已校验的主图布局, limit 可用字节数
// 返回: int 不超过limit的估算值
func tiffImageWorkingSet(layout baseimage.TIFFLayout, limit int) int {
	size := layout.DisplaySize()
	if size.X <= 0 || size.Y <= 0 || size.X > limit/16/size.Y {
		return limit
	}
	cost := size.X * size.Y * 16
	for source := &layout; source != nil; source = source.Transparency {
		width, height := uint64(source.Width), uint64(source.Height)
		if source.TileWidth != 0 {
			x, y := uint64(source.TileWidth), uint64(source.TileHeight)
			width, height = ((width-1)/x+1)*x, ((height-1)/y+1)*y
		}
		pixelSize := max(uint64(16), source.DecodedPixelBytes())
		if !source.Planar {
			pixelSize = max(pixelSize, uint64(source.Samples)*4)
		}
		if width > uint64(limit-cost)/pixelSize/height {
			return limit
		}
		cost += int(width * height * pixelSize)
	}
	return cost
}

// optimizeOutputImage 在共享预算内优化独立图像
// 入参: ctx 转换上下文, job 图像任务
// 返回: []byte 候选编码, error 转换错误
func optimizeOutputImage(ctx context.Context, job outputImageJob) ([]byte, error) {
	if pool, _ := ctx.Value(conversionPoolKey{}).(*ConversionPool); pool != nil {
		if job.workingSet == 0 {
			limit := outputImageWorkingSetLimit
			if available := pool.memoryLimit(); available > 0 {
				limit = int(min(available, int64(int(^uint(0)>>1))))
			}
			job.workingSet = imageWorkingSet(ctx, job.data, limit)
		}
		if err := pool.acquire(ctx, true, int64(job.workingSet)); err != nil {
			return nil, err
		}
		defer pool.release(true, int64(job.workingSet))
	}
	return optimizeImageResource(ctx, job.data, job.key.options, job.key.size)
}

// DrawObject 汇总图片、替换图及文字、路径和图像边框底纹的尺寸，不使用裁剪后的局部面积
// 入参: object 图形对象, state 继承状态
// 返回: error 取消或几何错误
func (v *compressionImages) DrawObject(object *GraphicObject, state RenderState) error {
	if err := v.ctx.Err(); err != nil {
		return err
	}
	switch object.Type {
	case "PathObject":
		return v.objectPatterns(*object.PathObject, state)
	case "TextObject":
		text := object.TextObject
		return v.objectPatterns(PathObject{Boundary: text.Boundary, CTM: text.CTM, DrawParam: text.DrawParam, FillColor: text.FillColor, StrokeColor: text.StrokeColor}, state)
	case "ImageObject":
	default:
		return nil
	}
	img := object.ImageObject
	ids := [2]string{editorResourceID(img.ResourceID), editorResourceID(img.Substitution)}
	if ids[0] == "" || img.Substitution != "" && ids[1] == "" {
		return fmt.Errorf("invalid image resource")
	}
	box, err := ParseBox(img.Boundary)
	if err != nil {
		return err
	}
	if border := img.Border; border != nil && border.BorderColor != nil && border.BorderColor.Pattern != nil {
		matrix, _ := renderObjectMatrix(img.Boundary, IdentityMatrix(), state)
		if err := v.patternImages((*FillColor)(border.BorderColor), matrix); err != nil {
			return err
		}
	}
	local := NewMatrix(img.CTM)
	if img.CTM == "" {
		local = Matrix{a: box.W, d: box.H}
	}
	matrix, _ := renderObjectMatrix(img.Boundary, local, state)
	size := compressionImageSize(math.Hypot(matrix.a, matrix.b), math.Hypot(matrix.c, matrix.d), v.dpi)
	return v.recordSize(ids, size)
}

// VisitComposite 按矢量资源的完整变换统计缩略图和替换图，不以裁剪区域缩减尺寸
// 入参: object 复合图元对象, state 已包含当前图元变换的状态
// 返回: error 取消、资源标识或几何错误
func (v *compressionImages) VisitComposite(object *CompositeObject, state RenderState) error {
	if err := v.ctx.Err(); err != nil {
		return err
	}
	if object == nil || object.ResourceID == "" {
		return nil
	}
	unit := v.renderer.compositeDefinition(object.ResourceID)
	if unit == nil || unit.Thumbnail == "" && unit.Substitution == "" {
		return nil
	}
	ids := [2]string{editorResourceID(unit.Thumbnail), editorResourceID(unit.Substitution)}
	if unit.Thumbnail != "" && ids[0] == "" || unit.Substitution != "" && ids[1] == "" {
		return fmt.Errorf("invalid composite image resource")
	}
	matrix := IdentityMatrix()
	if state.Parent != nil {
		matrix = *state.Parent
	}
	size := compressionImageSize(unit.Width*math.Hypot(matrix.a, matrix.b), unit.Height*math.Hypot(matrix.c, matrix.d), v.dpi)
	return v.recordSize(ids, size)
}

// DrawStamp 保留签章内容，不参与图片降采样
// 入参: stamp 印章
// 返回: error 始终为空
func (v *compressionImages) DrawStamp(stamp Stamp) error { return nil }

// IncludeHidden 将隐藏内容纳入尺寸分析，保留图片在所有使用位置的精度
// 返回: bool 始终为真
func (v *compressionImages) IncludeHidden() bool { return true }

// SkipClips 按完整图片尺寸分析，不加载裁剪几何或文字轮廓
// 返回: bool 始终为真
func (v *compressionImages) SkipClips() bool { return true }

// recordSize 按当前资源作用域解析包内媒体路径并合并同一文件的最大像素需求
// 入参: ids 图像标识，空值不统计, size 当前像素需求
// 返回: error 尺寸无效时返回错误
func (v *compressionImages) recordSize(ids [2]string, size image.Point) error {
	if size.X == 0 || size.Y == 0 {
		return fmt.Errorf("invalid image placement")
	}
	r := v.renderer.reader
	for _, id := range ids {
		if id == "" {
			continue
		}
		rel, ok := r.resolveResPathScoped(v.renderer.pageResources, id)
		if !ok {
			continue
		}
		name := r.ResPath(rel)
		if name == "" || name == "." {
			continue
		}
		old := v.sizes[name]
		v.sizes[name] = image.Pt(max(old.X, size.X), max(old.Y, size.Y))
	}
	return nil
}

// objectPatterns 统计文字和路径的填充及描边底纹，保留绘制参数继承关系
// 入参: object 对象样式及坐标, state 继承状态
// 返回: error 底纹分析错误
func (v *compressionImages) objectPatterns(object PathObject, state RenderState) error {
	fill, stroke := object.FillColor, (*FillColor)(object.StrokeColor)
	if defaults := v.renderer.drawParamDefaults(object.DrawParam, state.Defaults); defaults != nil {
		if fill == nil {
			fill = defaults.FillColor
		}
		if stroke == nil {
			stroke = (*FillColor)(defaults.StrokeColor)
		}
	}
	if (fill == nil || fill.Pattern == nil) && (stroke == nil || stroke.Pattern == nil) {
		return nil
	}
	matrix, _ := renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
	for _, color := range [2]*FillColor{fill, stroke} {
		if color != nil && color.Pattern != nil {
			if err := v.patternImages(color, matrix); err != nil {
				return err
			}
		}
	}
	return nil
}

// patternImages 按独立单元坐标汇总底纹图片及缩略图，不展开重复铺排的单元
// 入参: color 底纹颜色, object 对象到页面矩阵
// 返回: error 取消、循环引用或变换错误
func (v *compressionImages) patternImages(color *FillColor, object Matrix) error {
	if err := v.ctx.Err(); err != nil {
		return err
	}
	pattern := color.Pattern
	if v.patterns[pattern] {
		return fmt.Errorf("cyclic pattern image reference")
	}
	if !finite(pattern.Width) || !finite(pattern.Height) || pattern.Width <= 0 || pattern.Height <= 0 {
		return fmt.Errorf("invalid pattern cell size")
	}
	matrix := NewMatrix(pattern.CTM)
	switch pattern.RelativeTo {
	case "", "Object":
		matrix = object.Multiply(matrix)
	case "Page":
		if v.patternPage != nil {
			matrix = v.patternPage.Multiply(matrix)
		}
	default:
		return fmt.Errorf("invalid pattern coordinate system")
	}
	if !finite(matrix.a) || !finite(matrix.b) || !finite(matrix.c) || !finite(matrix.d) {
		return fmt.Errorf("invalid pattern transform")
	}
	matrix.e, matrix.f = 0, 0
	key := compressionPatternKey{pattern: pattern, linear: [4]float64{matrix.a, matrix.b, matrix.c, matrix.d}}
	if v.patternVisits[key] {
		return nil
	}
	if len(v.patternVisits) >= 1<<20 {
		v.markPatternOriginal(pattern, make(map[*Pattern]bool), make(map[*CompositeGraphicUnit]bool))
		return nil
	}
	if v.patterns == nil {
		v.patterns = make(map[*Pattern]bool)
		v.patternVisits = make(map[compressionPatternKey]bool)
	}
	v.patternVisits[key] = true
	v.patterns[pattern] = true
	defer delete(v.patterns, pattern)
	if pattern.CellContent.Thumbnail != "" {
		id := editorResourceID(pattern.CellContent.Thumbnail)
		if id == "" {
			return fmt.Errorf("invalid pattern thumbnail resource")
		}
		size := compressionImageSize(pattern.Width*math.Hypot(matrix.a, matrix.b), pattern.Height*math.Hypot(matrix.c, matrix.d), v.dpi)
		if err := v.recordSize([2]string{id}, size); err != nil {
			return err
		}
	}
	columns, rows := 1, 1
	switch pattern.ReflectMethod {
	case "", "Normal":
	case "Column":
		columns = 2
	case "Row":
		rows = 2
	case "RowAndColumn":
		columns, rows = 2, 2
	default:
		return fmt.Errorf("invalid pattern reflection")
	}
	parent := v.patternPage
	defer func() { v.patternPage = parent }()
	solid := FillColor{Value: color.Value, Index: color.Index, ColorSpace: color.ColorSpace}
	defaults := &DrawParam{FillColor: &solid, StrokeColor: (*StrokeColor)(&solid)}
	for column := range columns {
		for row := range rows {
			cell := matrix.Multiply(Matrix{a: float64(1 - 2*column), d: float64(1 - 2*row)})
			v.patternPage = &cell
			for member := range pattern.CellContent.objects() {
				if err := v.ctx.Err(); err != nil {
					return err
				}
				if err := v.renderer.WalkObjectContext(v.ctx, &member, RenderState{Defaults: defaults, Parent: &cell, BoundaryInCTM: true}, v); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// markResourceOriginal 标记指定图像资源标识保留原始像素尺寸，避免超深底纹截断展开时误降采样
// 入参: ids 图像资源标识列表
func (v *compressionImages) markResourceOriginal(ids ...string) {
	r := v.renderer.reader
	for _, raw := range ids {
		id := editorResourceID(raw)
		if id == "" {
			continue
		}
		rel, ok := r.resolveResPathScoped(v.renderer.pageResources, id)
		if !ok {
			continue
		}
		name := r.ResPath(rel)
		if name == "" || name == "." {
			continue
		}
		if v.preserve == nil {
			v.preserve = make(map[string]bool)
		}
		v.preserve[name] = true
	}
}

// markPatternOriginal 递归收集超大底纹内直接或间接引用的图像并标记保留原图尺寸，不中断压缩流程
// 入参: pattern 底纹定义, seenPatterns 已访问底纹集合, seenComposites 已访问复合图元集合
func (v *compressionImages) markPatternOriginal(pattern *Pattern, seenPatterns map[*Pattern]bool, seenComposites map[*CompositeGraphicUnit]bool) {
	if pattern == nil || seenPatterns[pattern] {
		return
	}
	seenPatterns[pattern] = true
	if pattern.CellContent.Thumbnail != "" {
		v.markResourceOriginal(pattern.CellContent.Thumbnail)
	}
	for member := range pattern.CellContent.objects() {
		v.markObjectOriginal(member, nil, seenPatterns, seenComposites)
	}
}

// markObjectOriginal 递归标记图形对象及其关联底纹与复合图元中的图像保留原图尺寸
// 入参: object 图形对象, defaults 继承的默认绘制参数, seenPatterns 已访问底纹集合, seenComposites 已访问复合图元集合
func (v *compressionImages) markObjectOriginal(object GraphicObject, defaults *DrawParam, seenPatterns map[*Pattern]bool, seenComposites map[*CompositeGraphicUnit]bool) {
	switch object.Type {
	case "ImageObject":
		if img := object.ImageObject; img != nil {
			v.markResourceOriginal(img.ResourceID, img.Substitution)
			if img.Border != nil && img.Border.BorderColor != nil && img.Border.BorderColor.Pattern != nil {
				v.markPatternOriginal(img.Border.BorderColor.Pattern, seenPatterns, seenComposites)
			}
		}
	case "PathObject":
		if pathObj := object.PathObject; pathObj != nil {
			if pathObj.FillColor != nil && pathObj.FillColor.Pattern != nil {
				v.markPatternOriginal(pathObj.FillColor.Pattern, seenPatterns, seenComposites)
			}
			if pathObj.StrokeColor != nil && pathObj.StrokeColor.Pattern != nil {
				v.markPatternOriginal(pathObj.StrokeColor.Pattern, seenPatterns, seenComposites)
			}
			if resolved := v.renderer.drawParamDefaults(pathObj.DrawParam, defaults); resolved != nil {
				if resolved.FillColor != nil && resolved.FillColor.Pattern != nil {
					v.markPatternOriginal(resolved.FillColor.Pattern, seenPatterns, seenComposites)
				}
				if resolved.StrokeColor != nil && resolved.StrokeColor.Pattern != nil {
					v.markPatternOriginal(resolved.StrokeColor.Pattern, seenPatterns, seenComposites)
				}
			}
		}
	case "TextObject":
		if textObj := object.TextObject; textObj != nil {
			if textObj.FillColor != nil && textObj.FillColor.Pattern != nil {
				v.markPatternOriginal(textObj.FillColor.Pattern, seenPatterns, seenComposites)
			}
			if textObj.StrokeColor != nil && textObj.StrokeColor.Pattern != nil {
				v.markPatternOriginal(textObj.StrokeColor.Pattern, seenPatterns, seenComposites)
			}
			if resolved := v.renderer.drawParamDefaults(textObj.DrawParam, defaults); resolved != nil {
				if resolved.FillColor != nil && resolved.FillColor.Pattern != nil {
					v.markPatternOriginal(resolved.FillColor.Pattern, seenPatterns, seenComposites)
				}
				if resolved.StrokeColor != nil && resolved.StrokeColor.Pattern != nil {
					v.markPatternOriginal(resolved.StrokeColor.Pattern, seenPatterns, seenComposites)
				}
			}
		}
	case "CompositeObject":
		if comp := object.CompositeObject; comp != nil {
			resolved := v.renderer.drawParamDefaults(comp.DrawParam, defaults)
			if resolved != nil {
				if resolved.FillColor != nil && resolved.FillColor.Pattern != nil {
					v.markPatternOriginal(resolved.FillColor.Pattern, seenPatterns, seenComposites)
				}
				if resolved.StrokeColor != nil && resolved.StrokeColor.Pattern != nil {
					v.markPatternOriginal(resolved.StrokeColor.Pattern, seenPatterns, seenComposites)
				}
			}
			if comp.ResourceID != "" {
				unit := v.renderer.compositeDefinition(comp.ResourceID)
				if unit == nil || seenComposites[unit] {
					return
				}
				seenComposites[unit] = true
				v.markResourceOriginal(unit.Thumbnail, unit.Substitution)
				for child := range unit.objects() {
					v.markObjectOriginal(child, resolved, seenPatterns, seenComposites)
				}
			}
		}
	}
}

// compressionImagePlanProtected 按签名与全包历史版本保护边界分文档合并图片需求，按实际受保护文件集合保护对应资源
// 入参: ctx 取消Context, options 压缩配置, protectedFiles 受签名保护的文件路径
// 返回: map[string]bool 可有损处理的路径, map[string]image.Point 像素需求, error 读取或取消错误
func (r *Reader) compressionImagePlanProtected(ctx context.Context, options CompressionOptions, protectedFiles map[string]bool) (map[string]bool, map[string]image.Point, error) {
	if options.Mode != CompressionLossy {
		return nil, nil, ctx.Err()
	}
	images := make(map[string]bool)
	sizes := make(map[string]image.Point)
	blocked := make(map[string]bool)
	currentVersioned := r.currentVersioned()
	var versionBlocked map[string]bool
	if r.packageVersioned() {
		versionBlocked = make(map[string]bool)
		for index := range r.DocumentCount() {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			if !r.ofd.DocBody[index].versioned {
				continue
			}
			files, err := r.documentNonCurrentVersionFiles(ctx, index)
			if err != nil {
				return nil, nil, err
			}
			maps.Copy(versionBlocked, files)
		}
	}
	current := make(map[string]bool)
	for offset := 0; offset < r.DocumentCount(); offset++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		index := offset
		if currentVersioned {
			index = (r.documentIndex + offset) % r.DocumentCount()
		}
		document := r
		if index != r.DocumentIndex() {
			var err error
			document, err = r.DocumentContext(ctx, index)
			if err != nil {
				return nil, nil, err
			}
		}
		catalog, err := document.Images(ctx)
		if err != nil {
			if document != r {
				document.Close()
			}
			return nil, nil, err
		}
		if len(catalog) == 0 {
			if document != r {
				document.Close()
			}
			continue
		}
		var demands map[string]image.Point
		masks, geometry, activePages, err := document.compressionImageSafetyWithPages(ctx, catalog)
		if err == nil && geometry {
			demands, err = document.compressionImageSizesWithActive(ctx, catalog, options.ImageDPI(), activePages)
		}
		if document != r {
			document.Close()
		}
		if err != nil {
			return nil, nil, err
		}
		for _, img := range catalog {
			logical := cleanPackagePath(img.Location)
			name := document.resolvePackagePath(logical)
			if protectedFiles[name] || protectedFiles[logical] || (versionBlocked[name] || versionBlocked[logical]) && (!currentVersioned || index != r.documentIndex) {
				images[name] = false
				blocked[name] = true
				delete(sizes, name)
				if logical != name {
					images[logical] = false
					blocked[logical] = true
					delete(sizes, logical)
				}
				continue
			}
			if currentVersioned {
				if index == r.documentIndex {
					current[name] = true
				} else if current[name] {
					continue
				}
			}
			if old, ok := images[name]; !ok || old {
				images[name] = !masks[logical]
			}
			if logical != name {
				images[logical] = images[name]
			}
			size := demands[logical]
			if size.X <= 0 || size.Y <= 0 || masks[logical] {
				blocked[name] = true
				delete(sizes, name)
				if logical != name {
					blocked[logical] = true
					delete(sizes, logical)
				}
				continue
			}
			if !blocked[name] {
				old := sizes[name]
				sizes[name] = image.Pt(max(old.X, size.X), max(old.Y, size.Y))
				if logical != name {
					sizes[logical] = sizes[name]
				}
			}
		}
	}
	return images, sizes, ctx.Err()
}

// compressionImageSizes 按正文、模板、注解及底纹的实际变换汇总图片尺寸，包括隐藏内容
// 模板使用独立页面坐标，统一分析一次，避免随引用页数重复展开
// 入参: ctx 取消Context, images 图片资源, dpi 分辨率上限
// 返回: map[string]image.Point 资源像素需求, error 取消错误
func (r *Reader) compressionImageSizes(ctx context.Context, images []ImageInfo, dpi int) (map[string]image.Point, error) {
	return r.compressionImageSizesWithActive(ctx, images, dpi, nil)
}

// compressionImageSizesWithActive 按含图/底纹/复合对象活跃文件集合跳过纯文本页汇总图片像素需求
// 入参: ctx 取消Context, images 图片资源, dpi 分辨率上限, activeFiles 含图/底纹/复合对象结构文件集合，为nil时遍历全部页面
// 返回: map[string]image.Point 资源像素需求, error 取消错误
func (r *Reader) compressionImageSizesWithActive(ctx context.Context, images []ImageInfo, dpi int, activeFiles map[string]bool) (map[string]image.Point, error) {
	if dpi == 0 {
		return nil, nil
	}
	doc, err := r.docContext(ctx)
	if err != nil {
		return nil, ctx.Err()
	}
	var activeAnnotPages map[string]bool
	if activeFiles != nil && strings.TrimSpace(doc.Annotations) != "" {
		annotListPath := cleanPackagePath(r.ResPath(doc.Annotations))
		if data, readErr := r.readFileViewContext(ctx, annotListPath); readErr == nil {
			var annots Annotations
			if xml.Unmarshal(data, &annots) == nil {
				for _, ap := range annots.Page {
					apPath := cleanPackagePath(resolveResourcePath(annotListPath, "", ap.FileLoc))
					if activeFiles[apPath] || activeFiles[r.resolvePackagePath(apPath)] {
						if activeAnnotPages == nil {
							activeAnnotPages = make(map[string]bool)
						}
						activeAnnotPages[ap.PageID] = true
						if normID := editorResourceID(ap.PageID); normID != "" {
							activeAnnotPages[normID] = true
						}
					}
				}
			} else {
				activeFiles = nil
			}
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		} else {
			activeFiles = nil
		}
	}
	renderer := NewRenderer(r, WithRenderBackends(RenderBackends{}))
	renderer.pageContext = ctx
	defer renderer.ClearCache()
	visitor := &compressionImages{ctx: ctx, dpi: dpi, sizes: make(map[string]image.Point), renderer: renderer}
	for _, ref := range doc.Pages.Page {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if activeFiles != nil {
			pageLoc := cleanPackagePath(r.ResPath(ref.BaseLoc))
			if !activeFiles[pageLoc] && !activeFiles[r.resolvePackagePath(pageLoc)] && !activeAnnotPages[ref.ID] && !activeAnnotPages[editorResourceID(ref.ID)] {
				continue
			}
		}
		page, err := r.readPageContentReadOnly(ctx, ref, false, false)
		if err != nil {
			return nil, ctx.Err()
		}
		content := *page
		content.Template = nil
		if err := renderer.WalkPageContext(ctx, &content, visitor); err != nil {
			return nil, ctx.Err()
		}
	}
	for _, ref := range r.doc.CommonData.TemplatePage {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		template := renderer.loadTemplate(ref.ID)
		if template == nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			continue
		}
		unbind := renderer.bindPageResources(template)
		for order := range 3 {
			if err := renderer.walkLayers(template.Content.Layer, order, nil, visitor); err != nil {
				unbind()
				return nil, ctx.Err()
			}
		}
		unbind()
	}
	result := make(map[string]image.Point)
	for _, img := range images {
		name := cleanPackagePath(img.Location)
		if visitor.preserve[name] {
			result[name] = image.Point{}
			continue
		}
		size := visitor.sizes[name]
		old := result[name]
		result[name] = image.Pt(max(old.X, size.X), max(old.Y, size.Y))
	}
	return result, ctx.Err()
}

// Err 检查调用方及本次任务的取消状态
// 返回: error 取消错误
func (c outputImageContext) Err() error {
	if err := c.Context.Err(); err != nil {
		return err
	}
	return c.parent.Err()
}

// outputImageOptions 统一资源压缩及像素需求，受保护图片只进行无损编码
// 入参: key 资源路径
// 返回: CompressionOptions 实际策略, image.Point 像素需求
func (e *Editor) outputImageOptions(key string) (CompressionOptions, image.Point) {
	options := e.output.options
	if !e.output.images[key] {
		options.Mode = CompressionLossless
	}
	demand := e.output.sizes[key]
	if options.Mode != CompressionLossy {
		options = CompressionOptions{Mode: options.Mode}
		demand = image.Point{}
	}
	return options, demand
}

// prepareOutputImages 有界并行优化独立图片，完成后补入任务，读取、缓存及进度保持串行
// 入参: keys 资源路径, load 串行读取方法，空值表示跳过, results 候选缓存, sources 原始资源摘要，可为空
// 返回: error 读取、进度或取消错误
func (e *Editor) prepareOutputImages(keys []string, load func(string) ([]byte, error), results map[outputImageKey][]byte, sources map[string]outputImageSource) error {
	workers := conversionWorkers(e.output.ctx)
	if workers < 2 || len(keys) < 2 {
		return nil
	}
	limit := int(min(int64(workers)*(64<<20), int64(int(^uint(0)>>1)-1)))
	encodedLimit := limit
	if pool, _ := e.output.ctx.Value(conversionPoolKey{}).(*ConversionPool); pool != nil {
		available := pool.memoryLimit()
		if available == 0 {
			return nil
		}
		if available > 0 {
			limit = int(min(available, int64(int(^uint(0)>>1))))
			encodedLimit = limit
		}
	}
	base, cancel := context.WithCancel(e.output.ctx)
	ctx := outputImageContext{Context: context.WithValue(base, outputImageNestedKey{}, true), parent: e.output.ctx}
	var group sync.WaitGroup
	defer func() {
		cancel()
		group.Wait()
	}()
	completed := make(chan outputImageJob, workers)
	pending := make(map[outputImageKey]bool)
	running, size, workingSet := 0, 0, 0
	finish := func() error {
		job := <-completed
		running--
		size -= len(job.data)
		workingSet -= job.workingSet
		delete(pending, job.key)
		if err := e.output.ctx.Err(); err != nil {
			return err
		}
		results[job.key] = nil
		if job.err == nil && len(job.candidate) < len(job.data) {
			results[job.key] = job.candidate
		}
		return nil
	}
	for _, key := range keys {
		if err := e.output.ctx.Err(); err != nil {
			return err
		}
		for len(completed) != 0 || running == workers {
			if err := finish(); err != nil {
				return err
			}
		}
		if err := editorProgress(e.OnWriteProgress).withContext(e.output.ctx).report("compress", e.output.completed, 0); err != nil {
			return err
		}
		data, err := load(key)
		if err != nil {
			return err
		}
		if err := e.output.ctx.Err(); err != nil {
			return err
		}
		if len(data) == 0 {
			continue
		}
		options, demand := e.outputImageOptions(key)
		hash := sha256.Sum256(data)
		cacheKey := outputImageKey{hash: hash, options: options, size: demand}
		if sources != nil {
			sources[key] = outputImageSource{key: cacheKey, format: outputImageFormat(data)}
		}
		if e.imageAlreadyOptimized(hash, e.output.options) {
			continue
		}
		if _, cached := results[cacheKey]; cached {
			continue
		}
		if pending[cacheKey] {
			continue
		}
		cost := imageWorkingSet(e.output.ctx, data, limit)
		for running != 0 && (len(data) > encodedLimit-size || cost > limit-workingSet) {
			if err := finish(); err != nil {
				return err
			}
		}
		job := outputImageJob{key: cacheKey, data: data, workingSet: cost}
		if len(data) >= encodedLimit || cost >= limit {
			if err := e.runOutputImage(job, results); err != nil {
				return err
			}
			continue
		}
		pending[cacheKey] = true
		running++
		size += len(data)
		workingSet += cost
		group.Go(func() {
			job.candidate, job.err = optimizeOutputImage(ctx, job)
			completed <- job
		})
	}
	for running != 0 {
		if err := finish(); err != nil {
			return err
		}
	}
	return e.output.ctx.Err()
}

// runOutputImage 独占执行单张图片优化并记录更小候选，失败图片保留原始编码
// 入参: job 独占图片任务, results 本次写出的候选缓存
// 返回: error 取消错误
func (e *Editor) runOutputImage(job outputImageJob, results map[outputImageKey][]byte) error {
	ctx := e.output.ctx
	candidate, err := optimizeOutputImage(ctx, job)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	results[job.key] = nil
	if err == nil && len(candidate) < len(job.data) {
		results[job.key] = candidate
	}
	return nil
}
