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
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"io"
	"math"

	"github.com/xiaoqidun/j2kgo"
	"github.com/xiaoqidun/jbig2"
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

// transparentEdgeImage 共享只读像素并按需计算透明边缘和采样边距
type transparentEdgeImage struct {
	source    image.Image
	rect      image.Rectangle
	srcBounds image.Rectangle
	srcW      int
	srcH      int
	nrgba     *image.NRGBA
	rgba      *image.RGBA
	pal       *image.Paletted
	palLUT    [256]color.NRGBA
}

// transparentEdgeImage64 按需补齐十六位像素边缘，保留原始只读图像
type transparentEdgeImage64 struct {
	source image.Image
	rect   image.Rectangle
}

// Decode 解码图片数据
// 入参: data 图片数据
// 返回: image.Image 图片对象, string 图片格式, error 错误信息
func Decode(data []byte) (image.Image, string, error) {
	return DecodeContext(context.Background(), data)
}

// DecodeContext 解码图片并传递取消状态，PNG和JPEG仍保留惰性像素解码
// 入参: ctx 取消上下文, data 只读图片编码
// 返回: image.Image 图片对象, string 图片格式, error 解码或取消错误
func DecodeContext(ctx context.Context, data []byte) (img image.Image, format string, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	defer func() {
		if cancelErr := ctx.Err(); cancelErr != nil {
			img, err = nil, cancelErr
		}
	}()
	if IsJPEG(data) || IsPNG(data) {
		img, err := newEncodedImageContext(ctx, data)
		if err != nil {
			return nil, "", err
		}
		return img, img.format, nil
	}
	if IsTIFF(data) {
		layout, err := ReadTIFFLayoutContext(ctx, bytes.NewReader(data))
		if err != nil {
			return nil, "tiff", err
		}
		img, err := DecodeTIFF(ctx, data, layout)
		return img, "tiff", err
	}
	if IsJXR(data) {
		img, err := DecodeJXRContext(ctx, data)
		return img, "jxr", err
	}
	if IsJXL(data) {
		img, err := DecodeJXLContext(ctx, data)
		return img, "jxl", err
	}
	if format, ok := j2kFormat(data); ok {
		img, err := DecodeJ2KContext(ctx, data, nil)
		return img, format, err
	}
	if IsJBIG2(data) {
		packed, err := DecodeJBIG2PackedContext(ctx, data)
		if err == nil {
			return &packed, "jbig2", nil
		}
		if errors.Is(err, jbig2.ErrColorPage) {
			img, err := DecodeJBIG2Context(ctx, data)
			return img, "jbig2", err
		}
		return nil, "jbig2", err
	}
	img, format, err = image.Decode(contextInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx})
	if err == nil {
		return img, NormalizeFormat(format), nil
	}
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	if img, err := DecodeBMPContext(ctx, data); err == nil {
		return img, "bmp", nil
	}
	return nil, "", err
}

// DecodePixelsContext 完整解码图片，确保像素可读取并传递取消状态
// 入参: ctx 取消上下文, data 图片编码数据
// 返回: image.Image 解码像素, string 图片格式, error 解码或取消错误
func DecodePixelsContext(ctx context.Context, data []byte) (image.Image, string, error) {
	img, format, err := DecodeContext(ctx, data)
	if err != nil {
		return nil, format, err
	}
	pixels, err := PixelDataContext(ctx, img)
	return pixels, format, err
}

// IsJPEG 判断是否为JPEG图片数据
// 入参: data 图片数据
// 返回: bool 是否为JPEG图片数据
func IsJPEG(data []byte) bool {
	return len(data) >= 2 && data[0] == 0xFF && data[1] == 0xD8
}

// IsPNG 判断是否为PNG图片数据
// 入参: data 图片数据
// 返回: bool 是否为PNG图片数据
func IsPNG(data []byte) bool {
	return bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n"))
}

// IsJ2K 判断是否为JPEG 2000容器(JP2)或裸码流(J2K)数据
// 入参: data 图片数据
// 返回: bool 是否为JPEG 2000图片数据
func IsJ2K(data []byte) bool {
	_, ok := j2kFormat(data)
	return ok
}

// IsJBIG2 判断是否为独立JBIG2文件数据
// 入参: data 图片数据
// 返回: bool 是否为JBIG2图片数据
func IsJBIG2(data []byte) bool {
	return len(data) >= 8 && bytes.Equal(data[:8], []byte("\x97JB2\r\n\x1a\n"))
}

// DecodeLimitsFromContext 从上下文读取图像解码限额，未配置时返回零值
// 入参: ctx 上下文
// 返回: DecodeLimits 解码限额配置
func DecodeLimitsFromContext(ctx context.Context) DecodeLimits {
	if ctx == nil {
		return DecodeLimits{}
	}
	limits, _ := ctx.Value(decodeLimitsCtxKey{}).(DecodeLimits)
	return limits
}

// JBIG2DecodeOptions 根据上下文构造JBIG2解码选项，透传取消信号与资源限额且未配置字段保持不限
// 入参: ctx 取消上下文
// 返回: *jbig2.DecodeOptions 解码选项
func JBIG2DecodeOptions(ctx context.Context) *jbig2.DecodeOptions {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := DecodeLimitsFromContext(ctx)
	const unlimited = ^uint64(0)
	limits := jbig2.Limits{
		MaxInputBytes:        unlimited,
		MaxDecompressedBytes: unlimited,
		MaxSegmentBytes:      unlimited,
		MaxPixels:            unlimited,
		MaxMemoryBytes:       unlimited,
	}
	if cfg.MaxInputBytes > 0 {
		limits.MaxInputBytes = cfg.MaxInputBytes
	}
	if cfg.MaxPixels > 0 {
		limits.MaxPixels = cfg.MaxPixels
	}
	if cfg.MaxMemoryBytes > 0 {
		limits.MaxMemoryBytes = cfg.MaxMemoryBytes
		limits.MaxDecompressedBytes = cfg.MaxMemoryBytes
		limits.MaxSegmentBytes = cfg.MaxMemoryBytes
	}
	return &jbig2.DecodeOptions{Context: ctx, Limits: limits}
}

// DecodeJ2KContext 零拷贝直读字节切片解码JPEG 2000图像并响应上下文取消，复用内部池化光栅缓冲
// 入参: ctx 取消上下文, data JPEG 2000字节切片, opts 可选解码选项
// 返回: image.Image 解码图像, error 解码或取消错误
func DecodeJ2KContext(ctx context.Context, data []byte, opts *j2kgo.DecodeOptions) (image.Image, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return j2kgo.DecodeContext(ctx, bytes.NewReader(data), j2kDecodeOptions(ctx, opts))
}

// DecodeJ2KInfoContext 零拷贝直读字节切片解析JPEG 2000容器与分量元数据，不触发像素解码
// 入参: ctx 取消上下文, data JPEG 2000字节切片, opts 可选解码选项
// 返回: j2kgo.Info 图像元数据, error 解析或取消错误
func DecodeJ2KInfoContext(ctx context.Context, data []byte, opts *j2kgo.DecodeOptions) (j2kgo.Info, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return j2kgo.Info{}, err
	}
	dec, err := j2kgo.NewDecoderBytes(ctx, data, j2kDecodeOptions(ctx, opts))
	if err != nil {
		return j2kgo.Info{}, err
	}
	info := dec.Info()
	_ = dec.Close()
	return info, nil
}

// DecodeJBIG2Context 零拷贝直读字节切片解码JBIG2首页图像并响应上下文取消
// 入参: ctx 取消上下文, data JBIG2文件字节切片
// 返回: image.Image 解码图像, error 解码或取消错误
func DecodeJBIG2Context(ctx context.Context, data []byte) (image.Image, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return jbig2.DecodeBytesWithOptions(data, JBIG2DecodeOptions(ctx))
}

// DecodeJBIG2ConfigContext 零拷贝直读字节切片读取JBIG2首页尺寸与颜色模型
// 入参: ctx 取消上下文, data JBIG2文件字节切片
// 返回: image.Config 图像配置, error 读取或取消错误
func DecodeJBIG2ConfigContext(ctx context.Context, data []byte) (image.Config, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return image.Config{}, err
	}
	return jbig2.DecodeConfigBytesWithOptions(data, JBIG2DecodeOptions(ctx))
}

// DecodeJBIG2PackedContext 零拷贝直读字节切片解码JBIG2黑白首页为只读1位打包位图视图，避免8倍字节展开
// 入参: ctx 取消上下文, data JBIG2文件字节切片
// 返回: jbig2.PackedBitmap 1位打包黑白位图视图, error 解码、彩色页或取消错误
func DecodeJBIG2PackedContext(ctx context.Context, data []byte) (jbig2.PackedBitmap, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return jbig2.PackedBitmap{}, err
	}
	return jbig2.DecodePackedBytesWithOptions(data, JBIG2DecodeOptions(ctx))
}

// DecodeConfigData 解码图片尺寸
// 入参: data 图片数据
// 返回: image.Config 图片尺寸, string 图片格式, error 错误信息
func DecodeConfigData(data []byte) (image.Config, string, error) {
	return DecodeConfigDataContext(context.Background(), data)
}

// DecodeConfigDataContext 读取图片尺寸和颜色模型，传递布局解析中的取消状态
// 入参: ctx 取消上下文, data 图片数据
// 返回: image.Config 图片配置, string 图片格式, error 读取或取消错误
func DecodeConfigDataContext(ctx context.Context, data []byte) (config image.Config, format string, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return image.Config{}, "", err
	}
	defer func() {
		if cancelErr := ctx.Err(); cancelErr != nil {
			config, err = image.Config{}, cancelErr
		}
	}()
	if IsTIFF(data) {
		layout, err := ReadTIFFLayoutContext(ctx, bytes.NewReader(data))
		if err != nil {
			return image.Config{}, "tiff", err
		}
		profile, err := readTIFFColorProfile(ctx, data, layout)
		if err != nil {
			return image.Config{}, "tiff", err
		}
		var cfg image.Config
		if layout.needsSampleView() {
			img, _, err := tiffPlaneDirectories(ctx, data, layout)
			if err != nil {
				return image.Config{}, "tiff", err
			}
			cfg.ColorModel = img.ColorModel()
		} else {
			input := newTIFFDirectoryInput(data, layout.Offset)
			input.ctx = ctx
			cfg, err = tiff.DecodeConfig(input)
			if err != nil {
				return image.Config{}, "tiff", err
			}
		}
		if layout.Transparency != nil || profile != nil && !(isEightBitRGBModel(cfg.ColorModel) && isEquivalentSRGBSpace(profile, false)) {
			cfg.ColorModel = color.NRGBA64Model
		}
		if layout.Transparency != nil {
			if _, err := readTIFFColorProfile(ctx, data, *layout.Transparency); err != nil {
				return image.Config{}, "tiff", err
			}
			if _, _, err := tiffPlaneDirectories(ctx, data, *layout.Transparency); err != nil {
				return image.Config{}, "tiff", err
			}
		}
		size := layout.DisplaySize()
		cfg.Width, cfg.Height = size.X, size.Y
		return cfg, "tiff", nil
	}
	if IsJXR(data) {
		cfg, err := DecodeJXRConfigContext(ctx, data)
		return cfg, "jxr", err
	}
	if IsJXL(data) {
		cfg, err := DecodeJXLConfigContext(ctx, data)
		return cfg, "jxl", err
	}
	if format, ok := j2kFormat(data); ok {
		cfg, err := j2kgo.DecodeConfigContext(ctx, bytes.NewReader(data), j2kDecodeOptions(ctx, nil))
		return cfg, format, err
	}
	if IsJBIG2(data) {
		cfg, err := DecodeJBIG2ConfigContext(ctx, data)
		return cfg, "jbig2", err
	}
	cfg, format, err := image.DecodeConfig(contextInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx})
	if err == nil {
		return cfg, NormalizeFormat(format), nil
	}
	if cfg, err := decodeBMPConfig(data); err == nil {
		return cfg, "bmp", nil
	}
	return image.Config{}, "", err
}

// DecodeBMPContext 解码BMP真彩色像素，逐行检查取消
// 入参: ctx 取消上下文, data 图片数据
// 返回: image.Image 图片对象, error 格式或取消错误
func DecodeBMPContext(ctx context.Context, data []byte) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	offset, width, height, bpp, compression, err := ParseBMPHeader(data)
	if err != nil {
		return nil, err
	}
	if offset > len(data) {
		return nil, fmt.Errorf("invalid bmp pixel offset")
	}
	masks, err := BMPColorMasks(data, offset, bpp, compression)
	if err != nil {
		return nil, err
	}
	topDown := height < 0
	if topDown {
		height = -height
	}
	stride := ((int64(width)*int64(bpp) + 31) / 32) * 4
	if stride > int64(len(data)-offset)/int64(height) {
		return nil, fmt.Errorf("truncated bmp")
	}
	if width > int(^uint(0)>>1)/4/height {
		return nil, fmt.Errorf("bmp dimensions exceed image capacity")
	}
	rowStride := int(stride)
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		srcY := y
		if !topDown {
			srcY = height - 1 - y
		}
		row := data[offset+srcY*rowStride:]
		dstRow := img.Pix[y*img.Stride : y*img.Stride+width*4]
		switch bpp {
		case 16:
			for x := 0; x < width; x++ {
				value := uint32(binary.LittleEndian.Uint16(row[x*2:]))
				p := x * 4
				for i, mask := range masks {
					dstRow[p+i] = mask.sample(value)
				}
			}
		case 32:
			for x := 0; x < width; x++ {
				value := binary.LittleEndian.Uint32(row[x*4:])
				p := x * 4
				for i, mask := range masks {
					dstRow[p+i] = mask.sample(value)
				}
			}
		case 24:
			for x := 0; x < width; x++ {
				p := x * 3
				d := x * 4
				dstRow[d], dstRow[d+1], dstRow[d+2], dstRow[d+3] = row[p+2], row[p+1], row[p], 255
			}
		}
	}
	return img, nil
}

// ParseBMPHeader 解析BMP文件头
// 入参: data 图片数据
// 返回: int 像素偏移, int 宽度, int 高度, uint16 位数, uint32 压缩方式, error 错误信息
func ParseBMPHeader(data []byte) (int, int, int, uint16, uint32, error) {
	if len(data) < 54 || string(data[:2]) != "BM" {
		return 0, 0, 0, 0, 0, fmt.Errorf("not bmp")
	}
	offset := int(binary.LittleEndian.Uint32(data[10:14]))
	dibSize := binary.LittleEndian.Uint32(data[14:18])
	if dibSize < 40 {
		return 0, 0, 0, 0, 0, fmt.Errorf("unsupported bmp")
	}
	if uint64(dibSize)+14 > uint64(len(data)) || offset < 0 || uint64(offset) < uint64(dibSize)+14 {
		return 0, 0, 0, 0, 0, fmt.Errorf("invalid bmp pixel offset")
	}
	width := int(int32(binary.LittleEndian.Uint32(data[18:22])))
	height := int(int32(binary.LittleEndian.Uint32(data[22:26])))
	planes := binary.LittleEndian.Uint16(data[26:28])
	bpp := binary.LittleEndian.Uint16(data[28:30])
	compression := binary.LittleEndian.Uint32(data[30:34])
	if planes != 1 || width <= 0 || height == 0 || height == math.MinInt32 {
		return 0, 0, 0, 0, 0, fmt.Errorf("invalid bmp")
	}
	return offset, width, height, bpp, compression, nil
}

// PixelData 获取像素并保留惰性解码错误，供绘制和像素处理入口校验
// 入参: img 图片对象
// 返回: image.Image 解码像素, error 解码错误
func PixelData(img image.Image) (image.Image, error) {
	if src, ok := img.(interface{ Image() (image.Image, error) }); ok {
		return src.Image()
	}
	return img, nil
}

// PixelDataContext 获取像素并传递取消状态，兼容不接收上下文的图像实现
// 入参: ctx 取消上下文，nil使用后台上下文, img 图片对象
// 返回: image.Image 解码像素, error 解码或取消错误
func PixelDataContext(ctx context.Context, img image.Image) (image.Image, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if src, ok := img.(interface {
		ImageContext(context.Context) (image.Image, error)
	}); ok {
		return src.ImageContext(ctx)
	}
	pixels, err := PixelData(img)
	if cancelErr := ctx.Err(); cancelErr != nil {
		return nil, cancelErr
	}
	return pixels, err
}

// RawPixelDataContext 获取未应用显示色彩配置的原始解码像素并传递取消状态
// 入参: ctx 取消上下文，nil使用后台上下文, img 图片对象
// 返回: image.Image 原始解码像素, error 解码或取消错误
func RawPixelDataContext(ctx context.Context, img image.Image) (image.Image, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if encoded, ok := img.(*EncodedImage); ok {
		return encoded.decodeRawPixels(ctx)
	}
	pixels, err := PixelDataContext(ctx, img)
	if err != nil {
		return nil, err
	}
	return rawImageSourceContext(ctx, pixels)
}

// DecodeTransientContext 获取单次临时解码像素，惰性编码图片未缓存时不长期驻留像素缓冲
// 入参: ctx 取消上下文，nil使用后台上下文, img 图片对象
// 返回: image.Image 解码像素, error 解码或取消错误
func DecodeTransientContext(ctx context.Context, img image.Image) (image.Image, error) {
	return PixelDataTransientContext(ctx, img)
}

// GrayAt 获取图片灰度像素
// 入参: img 图片对象, x X坐标, y Y坐标
// 返回: color.Gray 灰度像素
func GrayAt(img image.Image, x, y int) color.Gray {
	switch src := img.(type) {
	case *image.Gray:
		return src.GrayAt(x, y)
	case *tiffFaxImage:
		return src.GrayAt(x, y)
	case *EncodedImage:
		pixels, err := src.Image()
		if err != nil {
			return color.Gray{}
		}
		return GrayAt(pixels, x, y)
	case *colorImage:
		r, g, b, _ := src.RGBA64At(x, y).RGBA()
		return color.Gray{Y: uint8((19595*r + 38470*g + 7471*b + 1<<15) >> 24)}
	case *maskedTIFFImage:
		if src.alphaAt(x, y) == 0 {
			return color.Gray{}
		}
		point := src.samplePoint(src.source.Bounds(), x, y)
		return GrayAt(src.source, point.X, point.Y)
	case *transparentEdgeImage:
		if x <= src.rect.Min.X || y <= src.rect.Min.Y || x >= src.rect.Max.X-1 || y >= src.rect.Max.Y-1 {
			return color.Gray{}
		}
		bounds := src.source.Bounds()
		return GrayAt(src.source, bounds.Min.X+x-1, bounds.Min.Y+y-1)
	case *transparentEdgeImage64:
		if x <= src.rect.Min.X || y <= src.rect.Min.Y || x >= src.rect.Max.X-1 || y >= src.rect.Max.Y-1 {
			return color.Gray{}
		}
		bounds := src.source.Bounds()
		return GrayAt(src.source, bounds.Min.X+x-1, bounds.Min.Y+y-1)
	case *orientedTIFFImage:
		point, ok := src.sourcePoint(x, y)
		if !ok {
			return color.Gray{}
		}
		return GrayAt(src.source, point.X, point.Y)
	case *planarTIFFImage:
		if src.cmyk {
			return src.cmykGrayAt(x, y)
		}
	case interface{ GrayAt(int, int) color.Gray }:
		return src.GrayAt(x, y)
	case *image.Paletted:
		return color.GrayModel.Convert(src.At(x, y)).(color.Gray)
	case image.RGBA64Image:
		r, g, b, _ := src.RGBA64At(x, y).RGBA()
		return color.Gray{Y: uint8((19595*r + 38470*g + 7471*b + 1<<15) >> 24)}
	}
	return color.GrayModel.Convert(img.At(x, y)).(color.Gray)
}

// NRGBAAt 读取八位非预乘像素，缩减位深时保留原始颜色分量并走常见格式零装箱快路
// 入参: img 图片对象, x X坐标, y Y坐标
// 返回: color.NRGBA NRGBA像素
func NRGBAAt(img image.Image, x, y int) color.NRGBA {
	switch src := img.(type) {
	case *image.NRGBA:
		if x < src.Rect.Min.X || x >= src.Rect.Max.X || y < src.Rect.Min.Y || y >= src.Rect.Max.Y {
			return color.NRGBA{}
		}
		i := src.PixOffset(x, y)
		s := src.Pix[i : i+4 : i+4]
		return color.NRGBA{R: s[0], G: s[1], B: s[2], A: s[3]}
	case *transparentEdgeImage:
		return src.NRGBAAt(x, y)
	case *image.Paletted:
		if len(src.Palette) == 0 {
			return color.NRGBA{}
		}
		if x < src.Rect.Min.X || x >= src.Rect.Max.X || y < src.Rect.Min.Y || y >= src.Rect.Max.Y {
			return colorToNRGBA(src.Palette[0])
		}
		return colorToNRGBA(src.Palette[src.Pix[src.PixOffset(x, y)]])
	case *image.RGBA:
		if x < src.Rect.Min.X || x >= src.Rect.Max.X || y < src.Rect.Min.Y || y >= src.Rect.Max.Y {
			return color.NRGBA{}
		}
		i := src.PixOffset(x, y)
		s := src.Pix[i : i+4 : i+4]
		a := s[3]
		if a == 255 {
			return color.NRGBA{R: s[0], G: s[1], B: s[2], A: 255}
		}
		if a == 0 {
			return color.NRGBA{}
		}
		da := uint32(a)
		return color.NRGBA{
			R: uint8((min(uint32(s[0]), da) * 0xffff / da) >> 8),
			G: uint8((min(uint32(s[1]), da) * 0xffff / da) >> 8),
			B: uint8((min(uint32(s[2]), da) * 0xffff / da) >> 8),
			A: a,
		}
	case *image.Gray:
		if x < src.Rect.Min.X || x >= src.Rect.Max.X || y < src.Rect.Min.Y || y >= src.Rect.Max.Y {
			return color.NRGBA{A: 255}
		}
		v := src.Pix[src.PixOffset(x, y)]
		return color.NRGBA{R: v, G: v, B: v, A: 255}
	case *image.YCbCr:
		if x < src.Rect.Min.X || x >= src.Rect.Max.X || y < src.Rect.Min.Y || y >= src.Rect.Max.Y {
			return color.NRGBA{R: 0, G: 135, B: 0, A: 255}
		}
		ci := src.COffset(x, y)
		r, g, b := ycbcrToRGBExact(src.Y[src.YOffset(x, y)], src.Cb[ci], src.Cr[ci])
		return color.NRGBA{R: r, G: g, B: b, A: 255}
	case *image.NRGBA64:
		if x < src.Rect.Min.X || x >= src.Rect.Max.X || y < src.Rect.Min.Y || y >= src.Rect.Max.Y {
			return color.NRGBA{}
		}
		i := src.PixOffset(x, y)
		s := src.Pix[i : i+8 : i+8]
		return color.NRGBA{R: s[0], G: s[2], B: s[4], A: s[6]}
	case *colorImage:
		if x < src.Rect.Min.X || x >= src.Rect.Max.X || y < src.Rect.Min.Y || y >= src.Rect.Max.Y {
			return color.NRGBA{}
		}
		i := src.PixOffset(x, y)
		s := src.Pix[i : i+8 : i+8]
		return color.NRGBA{R: s[0], G: s[2], B: s[4], A: s[6]}
	case *image.Gray16:
		if x < src.Rect.Min.X || x >= src.Rect.Max.X || y < src.Rect.Min.Y || y >= src.Rect.Max.Y {
			return color.NRGBA{A: 255}
		}
		v := src.Pix[src.PixOffset(x, y)]
		return color.NRGBA{R: v, G: v, B: v, A: 255}
	case *image.CMYK:
		if x < src.Rect.Min.X || x >= src.Rect.Max.X || y < src.Rect.Min.Y || y >= src.Rect.Max.Y {
			return color.NRGBA{R: 255, G: 255, B: 255, A: 255}
		}
		i := src.PixOffset(x, y)
		s := src.Pix[i : i+4 : i+4]
		r, g, b := color.CMYKToRGB(s[0], s[1], s[2], s[3])
		return color.NRGBA{R: r, G: g, B: b, A: 255}
	case *tiffFaxImage:
		v := src.GrayAt(x, y).Y
		return color.NRGBA{R: v, G: v, B: v, A: 255}
	case *image.Alpha:
		if x < src.Rect.Min.X || x >= src.Rect.Max.X || y < src.Rect.Min.Y || y >= src.Rect.Max.Y {
			return color.NRGBA{}
		}
		a := src.Pix[src.PixOffset(x, y)]
		if a == 0 {
			return color.NRGBA{}
		}
		return color.NRGBA{R: 255, G: 255, B: 255, A: a}
	case jbig2.PackedBitmap:
		if x < 0 || x >= src.Width || y < 0 || y >= src.Height {
			return color.NRGBA{A: 255}
		}
		v := src.GrayAt(x, y).Y
		return color.NRGBA{R: v, G: v, B: v, A: 255}
	case *jbig2.PackedBitmap:
		if src == nil || x < 0 || x >= src.Width || y < 0 || y >= src.Height {
			return color.NRGBA{A: 255}
		}
		v := src.GrayAt(x, y).Y
		return color.NRGBA{R: v, G: v, B: v, A: 255}
	case interface{ NRGBAAt(int, int) color.NRGBA }:
		return src.NRGBAAt(x, y)
	case interface{ NRGBA64At(int, int) color.NRGBA64 }:
		c := src.NRGBA64At(x, y)
		return color.NRGBA{R: uint8(c.R >> 8), G: uint8(c.G >> 8), B: uint8(c.B >> 8), A: uint8(c.A >> 8)}
	case *image.RGBA64, *image.Alpha16, *image.NYCbCrA:
		c := src.(image.RGBA64Image).RGBA64At(x, y)
		if c.A == 0 {
			return color.NRGBA{}
		}
		r, g, b, a := uint32(c.R), uint32(c.G), uint32(c.B), uint32(c.A)
		if a != 0xffff {
			r = min(r, a) * 0xffff / a
			g = min(g, a) * 0xffff / a
			b = min(b, a) * 0xffff / a
		}
		return color.NRGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: uint8(a >> 8)}
	}
	value := img.At(x, y)
	if c, ok := value.(color.NRGBA64); ok {
		return color.NRGBA{R: uint8(c.R >> 8), G: uint8(c.G >> 8), B: uint8(c.B >> 8), A: uint8(c.A >> 8)}
	}
	return color.NRGBAModel.Convert(value).(color.NRGBA)
}

// CopyToNRGBA 将任意源图像批量拷贝到同尺寸*image.NRGBA，对常见像素布局及透明补边图像走整行快路
// 入参: ctx 取消上下文，可为nil, dst 目标NRGBA图像, src 源图像
// 返回: error 取消错误
func CopyToNRGBA(ctx context.Context, dst *image.NRGBA, src image.Image) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if enc, ok := src.(*EncodedImage); ok {
		pixels, err := enc.ImageContext(ctx)
		if err != nil {
			return err
		}
		src = pixels
	}
	if te, ok := src.(*transparentEdgeImage); ok {
		return te.CopyToNRGBA(ctx, dst)
	}
	if copier, ok := src.(interface {
		CopyToNRGBA(context.Context, *image.NRGBA) error
	}); ok {
		return copier.CopyToNRGBA(ctx, dst)
	}
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return nil
	}
	hasCancel := ctx.Done() != nil
	if pal, ok := src.(*image.Paletted); ok {
		var lut [256]color.NRGBA
		fillPaletteNRGBALUT(&lut, pal.Palette)
		return parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
			for y := y0; y < y1; y++ {
				if hasCancel && y&31 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				sOff := pal.PixOffset(bounds.Min.X, bounds.Min.Y+y)
				sRow := pal.Pix[sOff : sOff+w]
				dRow := dst.Pix[y*dst.Stride : y*dst.Stride+w*4]
				for x := range w {
					c := lut[sRow[x]]
					di := x * 4
					dRow[di], dRow[di+1], dRow[di+2], dRow[di+3] = c.R, c.G, c.B, c.A
				}
			}
			return nil
		})
	}
	return parallelScanlineStrips(ctx, h, w, func(y0, y1 int) error {
		for y := y0; y < y1; y++ {
			if hasCancel && y&31 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			CopyRowToNRGBA(dst.Pix[y*dst.Stride:y*dst.Stride+w*4], src, y)
		}
		return nil
	})
}

// CopyPackedBitmapRowToNRGBA 将JBIG2压缩位图的单行像素展开为8位NRGBA字节行
// 入参: dst 目标NRGBA行缓冲, src 压缩位图, bounds 裁剪边界, sy 源纵坐标, w 行宽
func CopyPackedBitmapRowToNRGBA(dst []byte, src *jbig2.PackedBitmap, bounds image.Rectangle, sy, w int) {
	if src == nil {
		clear(dst[:w*4])
		return
	}
	rb := src.Row(sy)
	if bounds.Min.X < 0 || len(rb) < (bounds.Max.X+7)>>3 {
		for x := range w {
			v := src.GrayAt(bounds.Min.X+x, sy).Y
			di := x * 4
			dst[di], dst[di+1], dst[di+2], dst[di+3] = v, v, v, 255
		}
		return
	}
	for x := range w {
		sx := bounds.Min.X + x
		bit := (rb[sx>>3] >> uint(7-(sx&7))) & 1
		v := -bit
		if src.Inverted {
			v = bit - 1
		}
		di := x * 4
		dst[di], dst[di+1], dst[di+2], dst[di+3] = v, v, v, 255
	}
}

// CopyRowToNRGBA 将源图像第y行(相对Bounds.Min.Y)批量写入非预乘RGBA字节行缓冲
// 入参: dst 目标行缓冲(长度至少为w*4), src 源图像, y 相对行号
func CopyRowToNRGBA(dst []byte, src image.Image, y int) {
	if te, ok := src.(*transparentEdgeImage); ok {
		te.CopyRowToNRGBA(dst, y)
		return
	}
	bounds := src.Bounds()
	w := bounds.Dx()
	if w <= 0 {
		return
	}
	sy := bounds.Min.Y + y
	switch s := src.(type) {
	case *image.NRGBA:
		off := s.PixOffset(bounds.Min.X, sy)
		copy(dst[:w*4], s.Pix[off:off+w*4])
	case *image.RGBA:
		off := s.PixOffset(bounds.Min.X, sy)
		sRow := s.Pix[off : off+w*4]
		for i := 0; i < w*4; i += 4 {
			a := sRow[i+3]
			if a == 255 {
				dst[i], dst[i+1], dst[i+2], dst[i+3] = sRow[i], sRow[i+1], sRow[i+2], 255
			} else if a == 0 {
				dst[i], dst[i+1], dst[i+2], dst[i+3] = 0, 0, 0, 0
			} else {
				da := uint32(a)
				dst[i] = uint8((min(uint32(sRow[i]), da) * 0xffff / da) >> 8)
				dst[i+1] = uint8((min(uint32(sRow[i+1]), da) * 0xffff / da) >> 8)
				dst[i+2] = uint8((min(uint32(sRow[i+2]), da) * 0xffff / da) >> 8)
				dst[i+3] = a
			}
		}
	case *image.Gray:
		off := s.PixOffset(bounds.Min.X, sy)
		sRow := s.Pix[off : off+w]
		for x := range w {
			v := sRow[x]
			di := x * 4
			dst[di], dst[di+1], dst[di+2], dst[di+3] = v, v, v, 255
		}
	case *image.Gray16:
		off := s.PixOffset(bounds.Min.X, sy)
		sRow := s.Pix[off : off+w*2]
		for x := range w {
			v := sRow[x*2]
			di := x * 4
			dst[di], dst[di+1], dst[di+2], dst[di+3] = v, v, v, 255
		}
	case *image.NRGBA64:
		off := s.PixOffset(bounds.Min.X, sy)
		sRow := s.Pix[off : off+w*8]
		for x := range w {
			si, di := x*8, x*4
			dst[di], dst[di+1], dst[di+2], dst[di+3] = sRow[si], sRow[si+2], sRow[si+4], sRow[si+6]
		}
	case *colorImage:
		off := s.PixOffset(bounds.Min.X, sy)
		sRow := s.Pix[off : off+w*8]
		for x := range w {
			si, di := x*8, x*4
			dst[di], dst[di+1], dst[di+2], dst[di+3] = sRow[si], sRow[si+2], sRow[si+4], sRow[si+6]
		}
	case *image.CMYK:
		off := s.PixOffset(bounds.Min.X, sy)
		sRow := s.Pix[off : off+w*4]
		for i := 0; i < w*4; i += 4 {
			r, g, b := color.CMYKToRGB(sRow[i], sRow[i+1], sRow[i+2], sRow[i+3])
			dst[i], dst[i+1], dst[i+2], dst[i+3] = r, g, b, 255
		}
	case *tiffFaxImage:
		s.copyRowToNRGBA(dst[:w*4], bounds.Min.X, sy, w)
	case *image.Alpha:
		off := s.PixOffset(bounds.Min.X, sy)
		sRow := s.Pix[off : off+w]
		for x := range w {
			a := sRow[x]
			di := x * 4
			if a == 0 {
				dst[di], dst[di+1], dst[di+2], dst[di+3] = 0, 0, 0, 0
			} else {
				dst[di], dst[di+1], dst[di+2], dst[di+3] = 255, 255, 255, a
			}
		}
	case *image.RGBA64:
		off := s.PixOffset(bounds.Min.X, sy)
		sRow := s.Pix[off : off+w*8]
		for x := range w {
			si, di := x*8, x*4
			a := uint32(sRow[si+6])<<8 | uint32(sRow[si+7])
			if a == 0xffff {
				dst[di], dst[di+1], dst[di+2], dst[di+3] = sRow[si], sRow[si+2], sRow[si+4], 255
			} else if a == 0 {
				dst[di], dst[di+1], dst[di+2], dst[di+3] = 0, 0, 0, 0
			} else {
				r := uint32(sRow[si])<<8 | uint32(sRow[si+1])
				g := uint32(sRow[si+2])<<8 | uint32(sRow[si+3])
				b := uint32(sRow[si+4])<<8 | uint32(sRow[si+5])
				dst[di] = uint8((min(r, a) * 0xffff / a) >> 8)
				dst[di+1] = uint8((min(g, a) * 0xffff / a) >> 8)
				dst[di+2] = uint8((min(b, a) * 0xffff / a) >> 8)
				dst[di+3] = uint8(a >> 8)
			}
		}
	case *image.NYCbCrA:
		yOff := s.YOffset(bounds.Min.X, sy)
		aOff := s.AOffset(bounds.Min.X, sy)
		yRow := s.Y[yOff : yOff+w]
		aRow := s.A[aOff : aOff+w]
		sub := s.SubsampleRatio
		if sub == image.YCbCrSubsampleRatio444 || sub == image.YCbCrSubsampleRatio440 {
			cOff := s.COffset(bounds.Min.X, sy)
			cbRow := s.Cb[cOff : cOff+w]
			crRow := s.Cr[cOff : cOff+w]
			for x := range w {
				r, g, b := ycbcrToRGBExact(yRow[x], cbRow[x], crRow[x])
				di := x * 4
				dst[di], dst[di+1], dst[di+2], dst[di+3] = r, g, b, aRow[x]
			}
		} else if (sub == image.YCbCrSubsampleRatio422 || sub == image.YCbCrSubsampleRatio420) && (bounds.Min.X&1) == 0 {
			cOff := s.COffset(bounds.Min.X, sy)
			cw := (w + 1) >> 1
			cbRow := s.Cb[cOff : cOff+cw]
			crRow := s.Cr[cOff : cOff+cw]
			for x := range w {
				cx := x >> 1
				r, g, b := ycbcrToRGBExact(yRow[x], cbRow[cx], crRow[cx])
				di := x * 4
				dst[di], dst[di+1], dst[di+2], dst[di+3] = r, g, b, aRow[x]
			}
		} else {
			for x := range w {
				ci := s.COffset(bounds.Min.X+x, sy)
				r, g, b := ycbcrToRGBExact(yRow[x], s.Cb[ci], s.Cr[ci])
				di := x * 4
				dst[di], dst[di+1], dst[di+2], dst[di+3] = r, g, b, aRow[x]
			}
		}
	case *jbig2.PackedBitmap:
		CopyPackedBitmapRowToNRGBA(dst, s, bounds, sy, w)
	case jbig2.PackedBitmap:
		CopyPackedBitmapRowToNRGBA(dst, &s, bounds, sy, w)
	case *image.YCbCr:
		yOff := s.YOffset(bounds.Min.X, sy)
		yRow := s.Y[yOff : yOff+w]
		sub := s.SubsampleRatio
		if sub == image.YCbCrSubsampleRatio444 || sub == image.YCbCrSubsampleRatio440 {
			cOff := s.COffset(bounds.Min.X, sy)
			cbRow := s.Cb[cOff : cOff+w]
			crRow := s.Cr[cOff : cOff+w]
			for x := range w {
				r, g, b := ycbcrToRGBExact(yRow[x], cbRow[x], crRow[x])
				di := x * 4
				dst[di], dst[di+1], dst[di+2], dst[di+3] = r, g, b, 255
			}
		} else if (sub == image.YCbCrSubsampleRatio422 || sub == image.YCbCrSubsampleRatio420) && (bounds.Min.X&1) == 0 {
			cOff := s.COffset(bounds.Min.X, sy)
			cw := (w + 1) >> 1
			cbRow := s.Cb[cOff : cOff+cw]
			crRow := s.Cr[cOff : cOff+cw]
			for x := range w {
				cx := x >> 1
				r, g, b := ycbcrToRGBExact(yRow[x], cbRow[cx], crRow[cx])
				di := x * 4
				dst[di], dst[di+1], dst[di+2], dst[di+3] = r, g, b, 255
			}
		} else {
			for x := range w {
				ci := s.COffset(bounds.Min.X+x, sy)
				r, g, b := ycbcrToRGBExact(yRow[x], s.Cb[ci], s.Cr[ci])
				di := x * 4
				dst[di], dst[di+1], dst[di+2], dst[di+3] = r, g, b, 255
			}
		}
	case *image.Paletted:
		var lut [256]color.NRGBA
		fillPaletteNRGBALUT(&lut, s.Palette)
		off := s.PixOffset(bounds.Min.X, sy)
		sRow := s.Pix[off : off+w]
		for x := range w {
			c := lut[sRow[x]]
			di := x * 4
			dst[di], dst[di+1], dst[di+2], dst[di+3] = c.R, c.G, c.B, c.A
		}
	default:
		for x := range w {
			c := NRGBAAt(src, bounds.Min.X+x, sy)
			di := x * 4
			dst[di], dst[di+1], dst[di+2], dst[di+3] = c.R, c.G, c.B, c.A
		}
	}
}

// ToNRGBA 将任意源图像批量物化为以原点为起点的独立*image.NRGBA
// 入参: ctx 取消上下文，可为nil, src 源图像
// 返回: *image.NRGBA 物化后的NRGBA图像, error 取消错误
func ToNRGBA(ctx context.Context, src image.Image) (*image.NRGBA, error) {
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	if err := CopyToNRGBA(ctx, out, src); err != nil {
		return nil, err
	}
	return out, nil
}

// AlphaAt 读取十六位透明度，原生图像避免颜色装箱
// 入参: img 图像, x 横坐标, y 纵坐标
// 返回: uint32 十六位透明度
func AlphaAt(img image.Image, x, y int) uint32 {
	switch source := img.(type) {
	case *maskedTIFFImage:
		return source.alphaAt(x, y)
	case *image.YCbCr, *image.CMYK, *image.Gray, *image.Gray16, jbig2.PackedBitmap, *jbig2.PackedBitmap:
		return 65535
	case *image.NYCbCrA:
		if !image.Pt(x, y).In(source.Rect) {
			return 0
		}
		return uint32(source.A[source.AOffset(x, y)]) * 257
	case *orientedTIFFImage:
		point, ok := source.sourcePoint(x, y)
		if !ok {
			return 0
		}
		return AlphaAt(source.source, point.X, point.Y)
	case *planarTIFFImage:
		if !image.Pt(x, y).In(source.bounds) {
			return 0
		}
		if source.alpha != 0 {
			index := 3
			if source.cmyk {
				index = 4
			} else if source.gray || len(source.palette) != 0 {
				index = 1
			}
			return uint32(source.sampleAt(index, x, y))
		}
		if len(source.palette) != 0 {
			index := uint32(source.sampleAt(0, x, y)) * uint32(len(source.palette)-1) / 65535
			return uint32(source.palette[index].A)
		}
		return 65535
	case *image.RGBA:
		if !(image.Point{X: x, Y: y}).In(source.Rect) {
			return 0
		}
		return uint32(source.Pix[source.PixOffset(x, y)+3]) * 257
	case *image.RGBA64:
		if !(image.Point{X: x, Y: y}).In(source.Rect) {
			return 0
		}
		i := source.PixOffset(x, y) + 6
		return uint32(source.Pix[i])<<8 | uint32(source.Pix[i+1])
	case *image.NRGBA:
		return uint32(source.NRGBAAt(x, y).A) * 257
	case *image.NRGBA64:
		return uint32(source.NRGBA64At(x, y).A)
	case *image.Alpha:
		return uint32(source.AlphaAt(x, y).A) * 257
	case *image.Alpha16:
		return uint32(source.Alpha16At(x, y).A)
	}
	if source, ok := img.(image.RGBA64Image); ok {
		return uint32(source.RGBA64At(x, y).A)
	}
	_, _, _, alpha := img.At(x, y).RGBA()
	return alpha
}

// HighPrecision 判断颜色模型及调色板是否需要保留十六位采样
// 入参: img 图片对象
// 返回: bool 是否使用十六位颜色或透明度
func HighPrecision(img image.Image) bool {
	model := img.ColorModel()
	if palette, ok := model.(color.Palette); ok {
		for _, value := range palette {
			switch value.(type) {
			case color.RGBA, color.NRGBA, color.Gray, color.Alpha, color.CMYK, color.YCbCr, color.NYCbCrA:
			default:
				pixel := color.NRGBA64Model.Convert(value).(color.NRGBA64)
				if pixel.R%257 != 0 || pixel.G%257 != 0 || pixel.B%257 != 0 || pixel.A%257 != 0 {
					return true
				}
			}
		}
		return false
	}
	return model == color.NRGBA64Model || model == color.RGBA64Model || model == color.Gray16Model || model == color.Alpha16Model
}

// NRGBA64At 读取十六位非预乘像素，保留透明像素颜色，原生图像避免颜色装箱
// 入参: img 图片对象, x X坐标, y Y坐标
// 返回: color.NRGBA64 NRGBA64像素
func NRGBA64At(img image.Image, x, y int) color.NRGBA64 {
	switch src := img.(type) {
	case interface{ NRGBA64At(int, int) color.NRGBA64 }:
		return src.NRGBA64At(x, y)
	case *image.NRGBA:
		c := src.NRGBAAt(x, y)
		return color.NRGBA64{R: uint16(c.R) * 257, G: uint16(c.G) * 257, B: uint16(c.B) * 257, A: uint16(c.A) * 257}
	case *image.Gray:
		v := uint16(src.GrayAt(x, y).Y) * 257
		return color.NRGBA64{R: v, G: v, B: v, A: 0xffff}
	case jbig2.PackedBitmap:
		v := uint16(src.GrayAt(x, y).Y) * 257
		return color.NRGBA64{R: v, G: v, B: v, A: 0xffff}
	case *jbig2.PackedBitmap:
		if src == nil {
			return color.NRGBA64{A: 0xffff}
		}
		v := uint16(src.GrayAt(x, y).Y) * 257
		return color.NRGBA64{R: v, G: v, B: v, A: 0xffff}
	case *image.Gray16:
		c := src.Gray16At(x, y)
		return color.NRGBA64{R: c.Y, G: c.Y, B: c.Y, A: 0xffff}
	case *image.Alpha, *image.Alpha16:
		c := src.(image.RGBA64Image).RGBA64At(x, y)
		if c.A == 0 {
			return color.NRGBA64{}
		}
		return color.NRGBA64{R: 0xffff, G: 0xffff, B: 0xffff, A: c.A}
	case *image.RGBA, *image.RGBA64, *image.CMYK, *image.YCbCr, *image.NYCbCrA:
		c := src.(image.RGBA64Image).RGBA64At(x, y)
		if c.A == 0 {
			return color.NRGBA64{}
		}
		r, g, b, a := uint32(c.R), uint32(c.G), uint32(c.B), uint32(c.A)
		if a != 0xffff {
			r = min(r, a) * 0xffff / a
			g = min(g, a) * 0xffff / a
			b = min(b, a) * 0xffff / a
		}
		return color.NRGBA64{R: uint16(r), G: uint16(g), B: uint16(b), A: c.A}
	}
	value := img.At(x, y)
	if c, ok := value.(color.NRGBA); ok {
		return color.NRGBA64{R: uint16(c.R) * 257, G: uint16(c.G) * 257, B: uint16(c.B) * 257, A: uint16(c.A) * 257}
	}
	return color.NRGBA64Model.Convert(value).(color.NRGBA64)
}

// WithTransparentEdge 扫描透明边缘并共享只读像素，保留原图采样精度
// 入参: ctx 取消上下文，nil使用后台上下文, img 图片对象
// 返回: image.Image 补边图像, int 补边像素数, error 解码或取消错误
func WithTransparentEdge(ctx context.Context, img image.Image) (image.Image, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if img == nil || isOpaqueImage(img) {
		return img, 0, nil
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return img, 0, nil
	}
	if src, ok := img.(*EncodedImage); ok && src.MIME() == "image/jpeg" {
		if src.profile != nil || src.config.ColorModel == color.CMYKModel {
			pixels, err := src.ImageContext(ctx)
			return pixels, 0, err
		}
		return img, 0, nil
	}
	source, err := PixelDataContext(ctx, img)
	if err != nil {
		return nil, 0, err
	}
	if encoded, ok := img.(*EncodedImage); ok && (encoded.profile != nil || encoded.pngColor != nil) {
		img = source
	}
	if isOpaqueImage(source) {
		return img, 0, nil
	}
	mixed, err := hasMixedZeroAlpha(ctx, source)
	if err != nil {
		return nil, 0, err
	}
	if !mixed {
		return img, 0, nil
	}
	if HighPrecision(source) {
		return &transparentEdgeImage64{source: source, rect: image.Rect(0, 0, w+2, h+2)}, 1, nil
	}
	return newTransparentEdgeImage(source, image.Rect(0, 0, w+2, h+2)), 1, nil
}

// decodeBMPConfig 解码BMP尺寸
// 入参: data 图片数据
// 返回: image.Config 图片尺寸, error 错误信息
func decodeBMPConfig(data []byte) (image.Config, error) {
	offset, width, height, bpp, compression, err := ParseBMPHeader(data)
	if err != nil {
		return image.Config{}, err
	}
	if _, err := BMPColorMasks(data, offset, bpp, compression); err != nil {
		return image.Config{}, err
	}
	if height < 0 {
		height = -height
	}
	return image.Config{ColorModel: color.NRGBAModel, Width: width, Height: height}, nil
}

// transparentEdgeColor 获取透明像素相邻的可见颜色
// 入参: source 图片对象, x X坐标, y Y坐标
// 返回: color.NRGBA 颜色, bool 是否存在
func transparentEdgeColor(source image.Image, x, y int) (color.NRGBA, bool) {
	img, ok := source.(*image.NRGBA)
	if !ok {
		bounds := source.Bounds()
		var best color.NRGBA
		for ny := max(y-1, bounds.Min.Y); ny < min(y+2, bounds.Max.Y); ny++ {
			for nx := max(x-1, bounds.Min.X); nx < min(x+2, bounds.Max.X); nx++ {
				if nx == x && ny == y {
					continue
				}
				pixel := NRGBAAt(source, nx, ny)
				if pixel.A > best.A {
					best = pixel
					if best.A == 255 {
						best.A = 1
						return best, true
					}
				}
			}
		}
		if best.A == 0 {
			return color.NRGBA{}, false
		}
		best.A = 1
		return best, true
	}
	bounds := img.Bounds()
	best, alpha := 0, uint8(0)
	left, right := max(x-1, bounds.Min.X), min(x+2, bounds.Max.X)
scan:
	for ny := max(y-1, bounds.Min.Y); ny < min(y+2, bounds.Max.Y); ny++ {
		offset := img.PixOffset(left, ny)
		for nx := left; nx < right; nx++ {
			if (nx != x || ny != y) && img.Pix[offset+3] > alpha {
				best, alpha = offset, img.Pix[offset+3]
				if alpha == 255 {
					break scan
				}
			}
			offset += 4
		}
	}
	if alpha == 0 {
		return color.NRGBA{}, false
	}
	return color.NRGBA{R: img.Pix[best], G: img.Pix[best+1], B: img.Pix[best+2], A: 1}, true
}

// isOpaqueImage 判断图像类型是否天然不含透明通道
// 入参: img 图像对象
// 返回: bool 是否天然完全不透明
func isOpaqueImage(img image.Image) bool {
	for img != nil {
		switch src := img.(type) {
		case *image.Gray, *image.Gray16, *image.CMYK, *image.YCbCr, *tiffFaxImage, jbig2.PackedBitmap, *jbig2.PackedBitmap:
			return true
		case *colorImage:
			return src.opaque
		case *orientedTIFFImage:
			img = src.source
		case *planarTIFFImage:
			return src.alpha == 0 && len(src.palette) == 0
		default:
			return false
		}
	}
	return false
}

// hasMixedZeroAlpha 扫描底层像素缓冲判断图像是否同时包含全透明与可见像素
// 入参: ctx 取消上下文, source 已解码图像
// 返回: bool 是否同时存在零Alpha与非零Alpha像素, error 取消错误
func hasMixedZeroAlpha(ctx context.Context, source image.Image) (bool, error) {
	bounds := source.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return false, ctx.Err()
	}
	switch src := source.(type) {
	case *image.RGBA:
		return scanPixAlpha4(ctx, src.Pix, src.Stride, w, h)
	case *image.NRGBA:
		return scanPixAlpha4(ctx, src.Pix, src.Stride, w, h)
	case *image.RGBA64:
		return scanPixAlpha8(ctx, src.Pix, src.Stride, w, h)
	case *image.NRGBA64:
		return scanPixAlpha8(ctx, src.Pix, src.Stride, w, h)
	case *colorImage:
		return scanPixAlpha8(ctx, src.Pix, src.Stride, w, h)
	case *image.Alpha:
		return scanPixAlpha1(ctx, src.Pix, src.Stride, w, h)
	case *image.Alpha16:
		return scanPixAlpha2(ctx, src.Pix, src.Stride, w, h)
	case *image.Paletted:
		return scanPalettedZeroAlpha(ctx, src, w, h)
	}
	hasZero, hasVisible := false, false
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
			if AlphaAt(source, x, y) == 0 {
				hasZero = true
			} else {
				hasVisible = true
			}
			if hasZero && hasVisible {
				return true, ctx.Err()
			}
		}
	}
	return false, ctx.Err()
}

// scanPixAlpha4 直接扫描四字节RGBA或NRGBA切片的第四字节判断混合透明
// 入参: ctx 取消上下文, pix 像素缓冲, stride 行步长, w 宽度, h 高度
// 返回: bool 是否同时存在零Alpha与非零Alpha, error 取消错误
func scanPixAlpha4(ctx context.Context, pix []byte, stride, w, h int) (bool, error) {
	rowBytes := w * 4
	if stride < rowBytes || len(pix) < (h-1)*stride+rowBytes {
		return false, ctx.Err()
	}
	firstZero := pix[3] == 0
	for y := 0; y < h; y++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		row := pix[y*stride : y*stride+rowBytes]
		if !firstZero {
			for i := 3; i < rowBytes; i += 4 {
				if i&1023 == 3 && i > 3 {
					if err := ctx.Err(); err != nil {
						return false, err
					}
				}
				if row[i] == 0 {
					return true, ctx.Err()
				}
			}
		} else {
			for i := 3; i < rowBytes; i += 4 {
				if i&1023 == 3 && i > 3 {
					if err := ctx.Err(); err != nil {
						return false, err
					}
				}
				if row[i] != 0 {
					return true, ctx.Err()
				}
			}
		}
	}
	return false, ctx.Err()
}

// scanPixAlpha8 直接扫描八字节十六位RGBA64或NRGBA64切片判断混合透明
// 入参: ctx 取消上下文, pix 像素缓冲, stride 行步长, w 宽度, h 高度
// 返回: bool 是否同时存在零Alpha与非零Alpha, error 取消错误
func scanPixAlpha8(ctx context.Context, pix []byte, stride, w, h int) (bool, error) {
	rowBytes := w * 8
	if stride < rowBytes || len(pix) < (h-1)*stride+rowBytes {
		return false, ctx.Err()
	}
	firstZero := pix[6] == 0 && pix[7] == 0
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
			if (row[i] == 0 && row[i+1] == 0) != firstZero {
				return true, ctx.Err()
			}
		}
	}
	return false, ctx.Err()
}

// scanPixAlpha1 直接扫描单通道Alpha切片判断混合透明
// 入参: ctx 取消上下文, pix 像素缓冲, stride 行步长, w 宽度, h 高度
// 返回: bool 是否同时存在零Alpha与非零Alpha, error 取消错误
func scanPixAlpha1(ctx context.Context, pix []byte, stride, w, h int) (bool, error) {
	if stride < w || len(pix) < (h-1)*stride+w {
		return false, ctx.Err()
	}
	firstZero := pix[0] == 0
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
			if (row[x] == 0) != firstZero {
				return true, ctx.Err()
			}
		}
	}
	return false, ctx.Err()
}

// scanPixAlpha2 直接扫描十六位单通道Alpha16切片判断混合透明
// 入参: ctx 取消上下文, pix 像素缓冲, stride 行步长, w 宽度, h 高度
// 返回: bool 是否同时存在零Alpha与非零Alpha, error 取消错误
func scanPixAlpha2(ctx context.Context, pix []byte, stride, w, h int) (bool, error) {
	rowBytes := w * 2
	if stride < rowBytes || len(pix) < (h-1)*stride+rowBytes {
		return false, ctx.Err()
	}
	firstZero := pix[0] == 0 && pix[1] == 0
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
			if (row[i] == 0 && row[i+1] == 0) != firstZero {
				return true, ctx.Err()
			}
		}
	}
	return false, ctx.Err()
}

// scanPalettedZeroAlpha 先检查调色板再扫描索引字节判断混合透明
// 入参: ctx 取消上下文, src 调色板图像, w 宽度, h 高度
// 返回: bool 是否同时存在零Alpha与非零Alpha, error 取消错误
func scanPalettedZeroAlpha(ctx context.Context, src *image.Paletted, w, h int) (bool, error) {
	if len(src.Palette) == 0 || src.Stride < w || len(src.Pix) < (h-1)*src.Stride+w {
		return false, ctx.Err()
	}
	var zeroIdx [256]bool
	paletteZero, paletteVisible := false, false
	for i := 0; i < len(src.Palette) && i < 256; i++ {
		_, _, _, a := src.Palette[i].RGBA()
		if a == 0 {
			zeroIdx[i] = true
			paletteZero = true
		} else {
			paletteVisible = true
		}
	}
	if !paletteZero || !paletteVisible {
		return false, ctx.Err()
	}
	firstZero := zeroIdx[src.Pix[0]]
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
			if zeroIdx[row[x]] != firstZero {
				return true, ctx.Err()
			}
		}
	}
	return false, ctx.Err()
}

// rawImageSourceContext 按需恢复未应用显示色彩配置的原始采样图像，保留方向与透明蒙版结构
// 入参: ctx 取消上下文, img 已解码图像
// 返回: image.Image 底层原始采样图像, error 解码或取消错误
func rawImageSourceContext(ctx context.Context, img image.Image) (image.Image, error) {
	switch src := img.(type) {
	case *colorImage:
		if src.rawTIFF != nil {
			return decodeTIFFRawPixels(ctx, src.rawTIFF.data, src.rawTIFF.layout)
		}
		return src, nil
	case *orientedTIFFImage:
		raw, err := rawImageSourceContext(ctx, src.source)
		if err != nil {
			return nil, err
		}
		if raw != src.source {
			copied := *src
			copied.source = raw
			return &copied, nil
		}
	case *maskedTIFFImage:
		rawSrc, err := rawImageSourceContext(ctx, src.source)
		if err != nil {
			return nil, err
		}
		rawMask, err := rawImageSourceContext(ctx, src.mask)
		if err != nil {
			return nil, err
		}
		if rawSrc != src.source || rawMask != src.mask {
			return &maskedTIFFImage{source: rawSrc, mask: rawMask, bounds: src.bounds}, nil
		}
	}
	return img, nil
}

// j2kLimits 根据上下文解码限额构造JPEG 2000资源上限，未配置字段保持不限
// 入参: ctx 上下文
// 返回: j2kgo.Limits 解码资源上限
func j2kLimits(ctx context.Context) j2kgo.Limits {
	cfg := DecodeLimitsFromContext(ctx)
	const unlimited = ^uint64(0)
	out := j2kgo.Limits{
		MaxInputBytes:  unlimited,
		MaxSamples:     unlimited,
		MaxMemoryBytes: unlimited,
	}
	if cfg.MaxInputBytes > 0 {
		out.MaxInputBytes = cfg.MaxInputBytes
	}
	if cfg.MaxPixels > 0 {
		out.MaxSamples = cfg.MaxPixels
	}
	if cfg.MaxMemoryBytes > 0 {
		out.MaxMemoryBytes = cfg.MaxMemoryBytes
	}
	return out
}

// j2kDecodeOptions 合并调用方选项与上下文解码限额，保留调用方显式配置的非零限额
// 入参: ctx 上下文, opts 可选解码选项
// 返回: *j2kgo.DecodeOptions 合并后的解码选项
func j2kDecodeOptions(ctx context.Context, opts *j2kgo.DecodeOptions) *j2kgo.DecodeOptions {
	base := j2kLimits(ctx)
	if opts == nil {
		return &j2kgo.DecodeOptions{Limits: base}
	}
	copied := *opts
	if copied.Limits.MaxInputBytes == 0 {
		copied.Limits.MaxInputBytes = base.MaxInputBytes
	}
	if copied.Limits.MaxSamples == 0 {
		copied.Limits.MaxSamples = base.MaxSamples
	}
	if copied.Limits.MaxMemoryBytes == 0 {
		copied.Limits.MaxMemoryBytes = base.MaxMemoryBytes
	}
	return &copied
}

// j2kFormat 根据魔数识别JPEG 2000容器或裸码流格式名
// 入参: data 图片数据
// 返回: string 格式名("jp2"或"j2k"), bool 是否命中
func j2kFormat(data []byte) (string, bool) {
	if len(data) >= 12 && bytes.Equal(data[:12], []byte("\x00\x00\x00\x0cjP  \r\n\x87\n")) {
		return "jp2", true
	}
	if len(data) >= 4 && data[0] == 0xFF && data[1] == 0x4F && data[2] == 0xFF && data[3] == 0x51 {
		return "j2k", true
	}
	return "", false
}

// colorToNRGBA 无装箱将常见调色板颜色类型转换为非预乘color.NRGBA
// 入参: c 颜色值
// 返回: color.NRGBA 非预乘颜色
func colorToNRGBA(c color.Color) color.NRGBA {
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
	case color.YCbCr:
		r, g, b := ycbcrToRGBExact(v.Y, v.Cb, v.Cr)
		return color.NRGBA{R: r, G: g, B: b, A: 255}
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

// fillPaletteNRGBALUT 预展开调色板为256项非预乘color.NRGBA查找表
// 入参: lut 目标256项查找表指针, palette 源调色板
func fillPaletteNRGBALUT(lut *[256]color.NRGBA, palette color.Palette) {
	for i := 0; i < len(palette) && i < 256; i++ {
		lut[i] = colorToNRGBA(palette[i])
	}
}

// transparentEdgeColorNRGBA 直读NRGBA底层Pix查找3x3邻域最大不透明度颜色
// 入参: img NRGBA源图, bounds 源边界, x X坐标, y Y坐标
// 返回: color.NRGBA 补边色, bool 是否存在非透明邻域
func transparentEdgeColorNRGBA(img *image.NRGBA, bounds image.Rectangle, x, y int) (color.NRGBA, bool) {
	best, alpha := 0, uint8(0)
	left, right := max(x-1, bounds.Min.X), min(x+2, bounds.Max.X)
	top, bottom := max(y-1, bounds.Min.Y), min(y+2, bounds.Max.Y)
scan:
	for ny := top; ny < bottom; ny++ {
		offset := (ny-bounds.Min.Y)*img.Stride + (left-bounds.Min.X)*4
		for nx := left; nx < right; nx++ {
			if (nx != x || ny != y) && img.Pix[offset+3] > alpha {
				best, alpha = offset, img.Pix[offset+3]
				if alpha == 255 {
					break scan
				}
			}
			offset += 4
		}
	}
	if alpha == 0 {
		return color.NRGBA{}, false
	}
	return color.NRGBA{R: img.Pix[best], G: img.Pix[best+1], B: img.Pix[best+2], A: 1}, true
}

// transparentEdgeColorRGBA 直读RGBA底层Pix查找3x3邻域最大不透明度并反预乘返回补边色
// 入参: img RGBA源图, bounds 源边界, x X坐标, y Y坐标
// 返回: color.NRGBA 补边色, bool 是否存在非透明邻域
func transparentEdgeColorRGBA(img *image.RGBA, bounds image.Rectangle, x, y int) (color.NRGBA, bool) {
	best, alpha := 0, uint8(0)
	left, right := max(x-1, bounds.Min.X), min(x+2, bounds.Max.X)
	top, bottom := max(y-1, bounds.Min.Y), min(y+2, bounds.Max.Y)
scan:
	for ny := top; ny < bottom; ny++ {
		offset := (ny-bounds.Min.Y)*img.Stride + (left-bounds.Min.X)*4
		for nx := left; nx < right; nx++ {
			if (nx != x || ny != y) && img.Pix[offset+3] > alpha {
				best, alpha = offset, img.Pix[offset+3]
				if alpha == 255 {
					break scan
				}
			}
			offset += 4
		}
	}
	if alpha == 0 {
		return color.NRGBA{}, false
	}
	if alpha == 255 {
		return color.NRGBA{R: img.Pix[best], G: img.Pix[best+1], B: img.Pix[best+2], A: 1}, true
	}
	da := uint32(alpha)
	return color.NRGBA{
		R: uint8((min(uint32(img.Pix[best]), da) * 0xffff / da) >> 8),
		G: uint8((min(uint32(img.Pix[best+1]), da) * 0xffff / da) >> 8),
		B: uint8((min(uint32(img.Pix[best+2]), da) * 0xffff / da) >> 8),
		A: 1,
	}, true
}

// transparentEdgeColorPaletted 直读Paletted底层Pix和预展开LUT查找3x3邻域补边色
// 入参: img 调色板源图, lut 预展开调色板LUT, bounds 源边界, x X坐标, y Y坐标
// 返回: color.NRGBA 补边色, bool 是否存在非透明邻域
func transparentEdgeColorPaletted(img *image.Paletted, lut *[256]color.NRGBA, bounds image.Rectangle, x, y int) (color.NRGBA, bool) {
	var best color.NRGBA
	left, right := max(x-1, bounds.Min.X), min(x+2, bounds.Max.X)
	top, bottom := max(y-1, bounds.Min.Y), min(y+2, bounds.Max.Y)
scan:
	for ny := top; ny < bottom; ny++ {
		offset := (ny-bounds.Min.Y)*img.Stride + (left - bounds.Min.X)
		for nx := left; nx < right; nx++ {
			if nx != x || ny != y {
				c := lut[img.Pix[offset]]
				if c.A > best.A {
					best = c
					if best.A == 255 {
						break scan
					}
				}
			}
			offset++
		}
	}
	if best.A == 0 {
		return color.NRGBA{}, false
	}
	best.A = 1
	return best, true
}

// newTransparentEdgeImage 构造带预缓存源边界与直读快路的透明补边图像包装
// 入参: source 源图像, rect 补边后边界
// 返回: *transparentEdgeImage 补边图像
func newTransparentEdgeImage(source image.Image, rect image.Rectangle) *transparentEdgeImage {
	b := source.Bounds()
	te := &transparentEdgeImage{
		source:    source,
		rect:      rect,
		srcBounds: b,
		srcW:      b.Dx(),
		srcH:      b.Dy(),
	}
	switch s := source.(type) {
	case *image.NRGBA:
		te.nrgba = s
	case *image.RGBA:
		te.rgba = s
	case *image.Paletted:
		te.pal = s
		fillPaletteNRGBALUT(&te.palLUT, s.Palette)
	}
	return te
}

// Bounds 返回含采样边距的图像边界
// 返回: image.Rectangle 图像边界
func (s *transparentEdgeImage) Bounds() image.Rectangle { return s.rect }

// ColorModel 返回非预乘颜色模型
// 返回: color.Model 颜色模型
func (s *transparentEdgeImage) ColorModel() color.Model { return color.NRGBAModel }

// NRGBAAt 读取原始像素或按邻域补齐透明边缘，常见源布局直读底层Pix切片
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.NRGBA 非预乘颜色
func (s *transparentEdgeImage) NRGBAAt(x, y int) color.NRGBA {
	if x < s.rect.Min.X || x >= s.rect.Max.X || y < s.rect.Min.Y || y >= s.rect.Max.Y {
		return color.NRGBA{}
	}
	b := s.srcBounds
	sw, sh := s.srcW, s.srcH
	if sw == 0 {
		b = s.source.Bounds()
		sw, sh = b.Dx(), b.Dy()
	}
	rx := x - 1
	if rx < 0 {
		rx = 0
	} else if rx >= sw {
		rx = sw - 1
	}
	ry := y - 1
	if ry < 0 {
		ry = 0
	} else if ry >= sh {
		ry = sh - 1
	}
	sx, sy := b.Min.X+rx, b.Min.Y+ry
	var c color.NRGBA
	if s.nrgba != nil {
		off := (sy-b.Min.Y)*s.nrgba.Stride + (sx-b.Min.X)*4
		p := s.nrgba.Pix[off : off+4 : off+4]
		c = color.NRGBA{R: p[0], G: p[1], B: p[2], A: p[3]}
		if c.A == 0 {
			if edge, ok := transparentEdgeColorNRGBA(s.nrgba, b, sx, sy); ok {
				c = edge
			}
		}
	} else if s.pal != nil {
		c = s.palLUT[s.pal.Pix[(sy-b.Min.Y)*s.pal.Stride+(sx-b.Min.X)]]
		if c.A == 0 {
			if edge, ok := transparentEdgeColorPaletted(s.pal, &s.palLUT, b, sx, sy); ok {
				c = edge
			}
		}
	} else if s.rgba != nil {
		off := (sy-b.Min.Y)*s.rgba.Stride + (sx-b.Min.X)*4
		p := s.rgba.Pix[off : off+4 : off+4]
		a := p[3]
		if a == 255 {
			c = color.NRGBA{R: p[0], G: p[1], B: p[2], A: 255}
		} else if a != 0 {
			da := uint32(a)
			c = color.NRGBA{
				R: uint8((min(uint32(p[0]), da) * 0xffff / da) >> 8),
				G: uint8((min(uint32(p[1]), da) * 0xffff / da) >> 8),
				B: uint8((min(uint32(p[2]), da) * 0xffff / da) >> 8),
				A: a,
			}
		} else if edge, ok := transparentEdgeColorRGBA(s.rgba, b, sx, sy); ok {
			c = edge
		}
	} else {
		c = NRGBAAt(s.source, sx, sy)
		if c.A == 0 {
			if edge, ok := transparentEdgeColor(s.source, sx, sy); ok {
				c = edge
			}
		}
	}
	if x == 0 || y == 0 || x == s.rect.Max.X-1 || y == s.rect.Max.Y-1 {
		c.A = 1
	}
	return c
}

// CopyRowToNRGBA 将透明补边图像第y行批量写入非预乘RGBA行缓冲，内部像素直拷并仅对零Alpha查邻域
// 入参: dst 目标行缓冲(长度至少为w*4), y 相对行号
func (s *transparentEdgeImage) CopyRowToNRGBA(dst []byte, y int) {
	w, h := s.rect.Dx(), s.rect.Dy()
	if w <= 0 || y < 0 || y >= h {
		return
	}
	b := s.srcBounds
	sw, sh := s.srcW, s.srcH
	if sw == 0 {
		b = s.source.Bounds()
		sw, sh = b.Dx(), b.Dy()
	}
	ry := y - 1
	if ry < 0 {
		ry = 0
	} else if ry >= sh {
		ry = sh - 1
	}
	sy := b.Min.Y + ry
	isBorderRow := y == 0 || y == h-1
	inner := dst[4 : 4+sw*4]
	if s.nrgba != nil {
		sOff := ry * s.nrgba.Stride
		copy(inner, s.nrgba.Pix[sOff:sOff+sw*4])
		for rx := range sw {
			off := rx * 4
			if inner[off+3] == 0 {
				if edge, ok := transparentEdgeColorNRGBA(s.nrgba, b, b.Min.X+rx, sy); ok {
					inner[off], inner[off+1], inner[off+2], inner[off+3] = edge.R, edge.G, edge.B, edge.A
				}
			}
		}
	} else if s.pal != nil {
		sOff := ry * s.pal.Stride
		sRow := s.pal.Pix[sOff : sOff+sw]
		for rx := range sw {
			c := s.palLUT[sRow[rx]]
			if c.A == 0 {
				if edge, ok := transparentEdgeColorPaletted(s.pal, &s.palLUT, b, b.Min.X+rx, sy); ok {
					c = edge
				}
			}
			off := rx * 4
			inner[off], inner[off+1], inner[off+2], inner[off+3] = c.R, c.G, c.B, c.A
		}
	} else if s.rgba != nil {
		sOff := ry * s.rgba.Stride
		sRow := s.rgba.Pix[sOff : sOff+sw*4]
		for rx := range sw {
			off := rx * 4
			a := sRow[off+3]
			if a == 255 {
				inner[off], inner[off+1], inner[off+2], inner[off+3] = sRow[off], sRow[off+1], sRow[off+2], 255
			} else if a != 0 {
				da := uint32(a)
				inner[off] = uint8((min(uint32(sRow[off]), da) * 0xffff / da) >> 8)
				inner[off+1] = uint8((min(uint32(sRow[off+1]), da) * 0xffff / da) >> 8)
				inner[off+2] = uint8((min(uint32(sRow[off+2]), da) * 0xffff / da) >> 8)
				inner[off+3] = a
			} else if edge, ok := transparentEdgeColorRGBA(s.rgba, b, b.Min.X+rx, sy); ok {
				inner[off], inner[off+1], inner[off+2], inner[off+3] = edge.R, edge.G, edge.B, edge.A
			} else {
				inner[off], inner[off+1], inner[off+2], inner[off+3] = 0, 0, 0, 0
			}
		}
	} else {
		for rx := range sw {
			c := NRGBAAt(s.source, b.Min.X+rx, sy)
			if c.A == 0 {
				if edge, ok := transparentEdgeColor(s.source, b.Min.X+rx, sy); ok {
					c = edge
				}
			}
			off := rx * 4
			inner[off], inner[off+1], inner[off+2], inner[off+3] = c.R, c.G, c.B, c.A
		}
	}
	dst[0], dst[1], dst[2], dst[3] = inner[0], inner[1], inner[2], 1
	lastSrc := (sw - 1) * 4
	lastDst := (w - 1) * 4
	dst[lastDst], dst[lastDst+1], dst[lastDst+2], dst[lastDst+3] = inner[lastSrc], inner[lastSrc+1], inner[lastSrc+2], 1
	if isBorderRow {
		for i := 7; i < lastDst; i += 4 {
			dst[i] = 1
		}
	}
}

// CopyToNRGBA 批量物化透明补边整图到目标*image.NRGBA，首尾边行复用邻行拷贝并覆写边距Alpha
// 入参: ctx 取消上下文，可为nil, dst 目标NRGBA图像
// 返回: error 取消错误
func (s *transparentEdgeImage) CopyToNRGBA(ctx context.Context, dst *image.NRGBA) error {
	if ctx == nil {
		ctx = context.Background()
	}
	w, h := s.rect.Dx(), s.rect.Dy()
	if w <= 0 || h <= 0 {
		return ctx.Err()
	}
	hasCancel := ctx.Done() != nil
	if h < 3 {
		for y := range h {
			if hasCancel {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			s.CopyRowToNRGBA(dst.Pix[y*dst.Stride:y*dst.Stride+w*4], y)
		}
		return ctx.Err()
	}
	rowBytes := w * 4
	err := parallelScanlineStrips(ctx, h-2, w, func(y0, y1 int) error {
		for y := y0 + 1; y < y1+1; y++ {
			if hasCancel && y&31 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			s.CopyRowToNRGBA(dst.Pix[y*dst.Stride:y*dst.Stride+rowBytes], y)
		}
		return nil
	})
	if err != nil {
		return err
	}
	row0 := dst.Pix[:rowBytes]
	copy(row0, dst.Pix[dst.Stride:dst.Stride+rowBytes])
	for i := 3; i < rowBytes; i += 4 {
		row0[i] = 1
	}
	rowLast := dst.Pix[(h-1)*dst.Stride : (h-1)*dst.Stride+rowBytes]
	copy(rowLast, dst.Pix[(h-2)*dst.Stride:(h-2)*dst.Stride+rowBytes])
	for i := 3; i < rowBytes; i += 4 {
		rowLast[i] = 1
	}
	return ctx.Err()
}

// At 返回非预乘像素颜色
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Color 像素颜色
func (s *transparentEdgeImage) At(x, y int) color.Color { return s.NRGBAAt(x, y) }

// RGBA64At 返回预乘十六位像素，供采样器无装箱读取
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.RGBA64 预乘颜色
func (s *transparentEdgeImage) RGBA64At(x, y int) color.RGBA64 {
	c := s.NRGBAAt(x, y)
	if c.A == 255 {
		return color.RGBA64{R: uint16(c.R) * 0x101, G: uint16(c.G) * 0x101, B: uint16(c.B) * 0x101, A: 0xffff}
	}
	if c.A == 0 {
		return color.RGBA64{}
	}
	r, g, b, a := c.RGBA()
	return color.RGBA64{R: uint16(r), G: uint16(g), B: uint16(b), A: uint16(a)}
}

// Bounds 返回含采样边距的图像边界
// 返回: image.Rectangle 图像边界
func (s *transparentEdgeImage64) Bounds() image.Rectangle { return s.rect }

// ColorModel 返回十六位非预乘颜色模型
// 返回: color.Model 颜色模型
func (s *transparentEdgeImage64) ColorModel() color.Model { return color.NRGBA64Model }

// NRGBA64At 读取十六位原始颜色，透明邻域使用最小非零透明度保留边缘颜色
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.NRGBA64 非预乘颜色
func (s *transparentEdgeImage64) NRGBA64At(x, y int) color.NRGBA64 {
	if !image.Pt(x, y).In(s.rect) {
		return color.NRGBA64{}
	}
	b := s.source.Bounds()
	sx, sy := b.Min.X+min(max(x-1, 0), b.Dx()-1), b.Min.Y+min(max(y-1, 0), b.Dy()-1)
	c := NRGBA64At(s.source, sx, sy)
	if c.A == 0 {
		var best color.NRGBA64
		for ny := max(sy-1, b.Min.Y); ny < min(sy+2, b.Max.Y); ny++ {
			for nx := max(sx-1, b.Min.X); nx < min(sx+2, b.Max.X); nx++ {
				v := NRGBA64At(s.source, nx, ny)
				if v.A > best.A {
					best = v
				}
			}
		}
		if best.A != 0 {
			best.A = 1
			c = best
		}
	}
	if x == 0 || y == 0 || x == s.rect.Max.X-1 || y == s.rect.Max.Y-1 {
		c.A = 1
	}
	return c
}

// At 返回非预乘十六位像素颜色
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Color 像素颜色
func (s *transparentEdgeImage64) At(x, y int) color.Color { return s.NRGBA64At(x, y) }

// RGBA64At 返回保留原采样精度的预乘颜色
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.RGBA64 预乘颜色
func (s *transparentEdgeImage64) RGBA64At(x, y int) color.RGBA64 {
	r, g, b, a := s.NRGBA64At(x, y).RGBA()
	return color.RGBA64{R: uint16(r), G: uint16(g), B: uint16(b), A: uint16(a)}
}
