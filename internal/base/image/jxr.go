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
	"fmt"
	"image"
	"io"

	"github.com/xiaoqidun/jbig2"
	"github.com/xiaoqidun/jxrgo"
)

// JXRPageInfo 保存JPEG XR容器中单页图像的尺寸与物理分辨率元数据
type JXRPageInfo struct {
	Width  int
	Height int
	XDPI   float64
	YDPI   float64
}

// JXRPage 保存从JPEG XR容器解码出的单页显示图像与物理分辨率
type JXRPage struct {
	Image image.Image
	XDPI  float64
	YDPI  float64
}

// IsJXR 判断是否为JPEG XR容器或独立码流数据
// 入参: data 图片数据
// 返回: bool 是否为JPEG XR图片数据
func IsJXR(data []byte) bool {
	if len(data) >= 4 && data[0] == 0x49 && data[1] == 0x49 && data[2] == 0xBC && data[3] == 0x01 {
		return true
	}
	return len(data) >= 8 && bytes.Equal(data[:8], []byte("WMPHOTO\x00"))
}

// ignoreJXRWarning 静默接收非标准JPEG XR恢复警告，确保常规读取兼容可确定恢复的非标准文件
// 入参: _ 诊断记录
func ignoreJXRWarning(_ jxrgo.Diagnostic) {}

// jxrLimits 根据上下文解码限额构造JPEG XR资源上限，未配置字段保持不限
// 入参: ctx 上下文
// 返回: jxrgo.Limits 解码资源上限
func jxrLimits(ctx context.Context) jxrgo.Limits {
	cfg := DecodeLimitsFromContext(ctx)
	const unlimited = ^uint64(0)
	out := jxrgo.Limits{
		MaxInputBytes:  unlimited,
		MaxPixels:      unlimited,
		MaxMemoryBytes: unlimited,
	}
	if cfg.MaxInputBytes > 0 {
		out.MaxInputBytes = cfg.MaxInputBytes
	}
	if cfg.MaxPixels > 0 {
		out.MaxPixels = cfg.MaxPixels
	}
	if cfg.MaxMemoryBytes > 0 {
		out.MaxMemoryBytes = cfg.MaxMemoryBytes
	}
	return out
}

// mergeJXRLimits 合并调用方显式限额与上下文解码限额，非零字段优先保留调用方配置
// 入参: ctx 上下文, explicit 调用方显式限额
// 返回: jxrgo.Limits 合并后的限额
func mergeJXRLimits(ctx context.Context, explicit jxrgo.Limits) jxrgo.Limits {
	out := jxrLimits(ctx)
	if explicit.MaxInputBytes > 0 {
		out.MaxInputBytes = explicit.MaxInputBytes
	}
	if explicit.MaxPixels > 0 {
		out.MaxPixels = explicit.MaxPixels
	}
	if explicit.MaxMemoryBytes > 0 {
		out.MaxMemoryBytes = explicit.MaxMemoryBytes
	}
	return out
}

// jxrDecodeOptionsContext 构造带上下文资源限额、可选警告回调与并发上限的JPEG XR解码配置
// 入参: ctx 上下文, workers 最大并发协程数，0表示自动, warning 非标准恢复警告回调
// 返回: *jxrgo.DecodeOptions 解码配置
func jxrDecodeOptionsContext(ctx context.Context, workers int, warning func(jxrgo.Diagnostic)) *jxrgo.DecodeOptions {
	return &jxrgo.DecodeOptions{Workers: max(0, workers), Limits: jxrLimits(ctx), Warning: warning}
}

// selectPrimaryJXR 定位JPEG XR容器中的唯一非预览主图，与单页TIFF约束一致
// 入参: ctx 取消上下文, dec 根解码器
// 返回: *jxrgo.Decoder 主图解码器, bool 是否需调用方关闭, jxrgo.Info 主图元数据, error 多页或读取错误
func selectPrimaryJXR(ctx context.Context, dec *jxrgo.Decoder) (*jxrgo.Decoder, bool, jxrgo.Info, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, jxrgo.Info{}, err
	}
	count, err := dec.ImageCount(ctx)
	if err != nil {
		return nil, false, jxrgo.Info{}, err
	}
	if count <= 1 {
		return dec, false, dec.Info(), nil
	}
	primaryIdx := -1
	var primaryInfo jxrgo.Info
	for i := range count {
		if err := ctx.Err(); err != nil {
			return nil, false, jxrgo.Info{}, err
		}
		info, infoErr := dec.ImageInfo(ctx, i)
		if infoErr != nil {
			return nil, false, jxrgo.Info{}, infoErr
		}
		if info.ImageType&jxrgo.ImageTypePreview == 0 {
			if primaryIdx >= 0 {
				return nil, false, jxrgo.Info{}, fmt.Errorf("multiple JPEG XR pages are not supported in OFD resources")
			}
			primaryIdx = i
			primaryInfo = info
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, jxrgo.Info{}, err
	}
	if primaryIdx < 0 {
		return nil, false, jxrgo.Info{}, fmt.Errorf("multiple JPEG XR pages are not supported in OFD resources")
	}
	if primaryIdx == 0 {
		return dec, false, primaryInfo, nil
	}
	subDec, err := dec.ImageDecoder(ctx, primaryIdx)
	if err != nil {
		return nil, false, jxrgo.Info{}, err
	}
	return subDec, true, primaryInfo, nil
}

// DecodeJXRContext 按取消上下文解码JPEG XR图片，自动恢复可确定的非标准容器与频带转义头
// 入参: ctx 取消上下文, data JPEG XR图片数据
// 返回: image.Image 图片对象, error 解码或取消错误
func DecodeJXRContext(ctx context.Context, data []byte) (image.Image, error) {
	img, _, err := DecodeJXRWithInfoContext(ctx, data, 0, ignoreJXRWarning)
	return img, err
}

// DecodeJXRWithInfoContext 零拷贝打开JPEG XR并一次性返回显示图像与容器元数据
// 入参: ctx 取消上下文, data JPEG XR图片数据, workers 并发上限，0表示自动, warning 非标准恢复警告回调，nil表示严格模式
// 返回: image.Image 显示图像, jxrgo.Info 图像元数据, error 解码或取消错误
func DecodeJXRWithInfoContext(ctx context.Context, data []byte, workers int, warning func(jxrgo.Diagnostic)) (image.Image, jxrgo.Info, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, jxrgo.Info{}, err
	}
	dec, err := jxrgo.NewDecoderBytes(ctx, data, jxrDecodeOptionsContext(ctx, workers, warning))
	if err != nil {
		return nil, jxrgo.Info{}, err
	}
	defer func() { _ = dec.Close() }()
	target, owned, info, err := selectPrimaryJXR(ctx, dec)
	if err != nil {
		return nil, jxrgo.Info{}, err
	}
	if owned {
		defer func() { _ = target.Close() }()
	}
	img, err := target.DecodeDisplay(ctx)
	if err != nil {
		return nil, jxrgo.Info{}, err
	}
	return img, info, nil
}

// DecodeJXRConfigContext 按取消上下文读取JPEG XR图片尺寸与颜色模型，自动恢复可确定的非标准结构
// 入参: ctx 取消上下文, data JPEG XR图片数据
// 返回: image.Config 图片配置, error 读取或取消错误
func DecodeJXRConfigContext(ctx context.Context, data []byte) (image.Config, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return image.Config{}, err
	}
	dec, err := jxrgo.NewDecoderBytes(ctx, data, jxrDecodeOptionsContext(ctx, 0, ignoreJXRWarning))
	if err != nil {
		return image.Config{}, err
	}
	defer func() { _ = dec.Close() }()
	target, owned, _, err := selectPrimaryJXR(ctx, dec)
	if err != nil {
		return image.Config{}, err
	}
	if owned {
		defer func() { _ = target.Close() }()
	}
	return target.Config(), nil
}

// DecodeJXRInfoContext 按取消上下文读取JPEG XR容器与码流元数据，自动恢复可确定的非标准结构
// 入参: ctx 取消上下文, data JPEG XR图片数据
// 返回: jxrgo.Info 图像元数据, error 读取或取消错误
func DecodeJXRInfoContext(ctx context.Context, data []byte) (jxrgo.Info, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return jxrgo.Info{}, err
	}
	dec, err := jxrgo.NewDecoderBytes(ctx, data, jxrDecodeOptionsContext(ctx, 0, ignoreJXRWarning))
	if err != nil {
		return jxrgo.Info{}, err
	}
	defer func() { _ = dec.Close() }()
	target, owned, info, err := selectPrimaryJXR(ctx, dec)
	if err != nil {
		return jxrgo.Info{}, err
	}
	if owned {
		_ = target.Close()
	}
	return info, nil
}

// jxrPrimaryPageIndices 收集JPEG XR容器中的全部非预览图像序号，无非预览图时回退首图
// 入参: ctx 取消上下文, dec 根解码器
// 返回: []int 目标页序号切片, []jxrgo.Info 对应元数据切片, error 读取或取消错误
func jxrPrimaryPageIndices(ctx context.Context, dec *jxrgo.Decoder) ([]int, []jxrgo.Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	count, err := dec.ImageCount(ctx)
	if err != nil {
		return nil, nil, err
	}
	if count <= 1 {
		return []int{0}, []jxrgo.Info{dec.Info()}, nil
	}
	indices := make([]int, 0, count)
	infos := make([]jxrgo.Info, 0, count)
	for i := range count {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		info, infoErr := dec.ImageInfo(ctx, i)
		if infoErr != nil {
			return nil, nil, infoErr
		}
		if info.ImageType&jxrgo.ImageTypePreview == 0 {
			indices = append(indices, i)
			infos = append(infos, info)
		}
	}
	if len(indices) == 0 {
		info, infoErr := dec.ImageInfo(ctx, 0)
		if infoErr != nil {
			return nil, nil, infoErr
		}
		return []int{0}, []jxrgo.Info{info}, nil
	}
	return indices, infos, nil
}

// ReadJXRPagesInfoContext 零像素解码扫描单页或多页JPEG XR容器的全部主图页尺寸与物理分辨率
// 入参: ctx 取消上下文, data JPEG XR图像数据
// 返回: []JXRPageInfo 页元信息切片, error 解析或取消错误
func ReadJXRPagesInfoContext(ctx context.Context, data []byte) ([]JXRPageInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dec, err := jxrgo.NewDecoderBytes(ctx, data, jxrDecodeOptionsContext(ctx, 0, ignoreJXRWarning))
	if err != nil {
		return nil, err
	}
	defer func() { _ = dec.Close() }()
	_, infos, err := jxrPrimaryPageIndices(ctx, dec)
	if err != nil {
		return nil, err
	}
	out := make([]JXRPageInfo, len(infos))
	for i, info := range infos {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sz := info.Bounds.Size()
		out[i] = JXRPageInfo{Width: sz.X, Height: sz.Y, XDPI: info.Resolution.X, YDPI: info.Resolution.Y}
	}
	return out, nil
}

// DecodeJXRPagesContext 解码单页或多页JPEG XR容器中的全部非预览主图页
// 入参: ctx 取消上下文, data JPEG XR图像数据
// 返回: []JXRPage 解码后的页切片, error 解码或取消错误
func DecodeJXRPagesContext(ctx context.Context, data []byte) ([]JXRPage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dec, err := jxrgo.NewDecoderBytes(ctx, data, jxrDecodeOptionsContext(ctx, 0, ignoreJXRWarning))
	if err != nil {
		return nil, err
	}
	defer func() { _ = dec.Close() }()
	indices, infos, err := jxrPrimaryPageIndices(ctx, dec)
	if err != nil {
		return nil, err
	}
	pages := make([]JXRPage, 0, len(indices))
	for i, idx := range indices {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		target := dec
		owned := false
		if idx != 0 {
			subDec, subErr := dec.ImageDecoder(ctx, idx)
			if subErr != nil {
				return nil, subErr
			}
			target = subDec
			owned = true
		}
		img, dErr := target.DecodeDisplay(ctx)
		if owned {
			_ = target.Close()
		}
		if dErr != nil {
			return nil, dErr
		}
		info := infos[i]
		pages = append(pages, JXRPage{Image: img, XDPI: info.Resolution.X, YDPI: info.Resolution.Y})
	}
	return pages, nil
}

// jxrImageIsOpaque 检查标准图像全部像素是否完全不透明，常见布局走SWAR与多核条带快路
// 入参: ctx 取消上下文, src 源图像
// 返回: bool 是否完全不透明, error 取消错误
func jxrImageIsOpaque(ctx context.Context, src image.Image) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	switch img := src.(type) {
	case *image.Gray, *image.Gray16, *image.CMYK, *image.YCbCr, *tiffFaxImage, jbig2.PackedBitmap, *jbig2.PackedBitmap:
		return true, nil
	case *colorImage:
		if img.opaque {
			return true, nil
		}
		b := img.Bounds()
		if b.Empty() {
			return true, nil
		}
		return scanOpaque8(ctx, img.Pix[img.PixOffset(b.Min.X, b.Min.Y):], img.Stride, b.Dx(), b.Dy())
	case *image.NRGBA:
		b := img.Bounds()
		if b.Empty() {
			return true, nil
		}
		return scanOpaque4(ctx, img.Pix[img.PixOffset(b.Min.X, b.Min.Y):], img.Stride, b.Dx(), b.Dy())
	case *image.RGBA:
		b := img.Bounds()
		if b.Empty() {
			return true, nil
		}
		return scanOpaque4(ctx, img.Pix[img.PixOffset(b.Min.X, b.Min.Y):], img.Stride, b.Dx(), b.Dy())
	case *image.NRGBA64:
		b := img.Bounds()
		if b.Empty() {
			return true, nil
		}
		return scanOpaque8(ctx, img.Pix[img.PixOffset(b.Min.X, b.Min.Y):], img.Stride, b.Dx(), b.Dy())
	case *image.RGBA64:
		b := img.Bounds()
		if b.Empty() {
			return true, nil
		}
		return scanOpaque8(ctx, img.Pix[img.PixOffset(b.Min.X, b.Min.Y):], img.Stride, b.Dx(), b.Dy())
	case *image.Alpha:
		b := img.Bounds()
		if b.Empty() {
			return true, nil
		}
		return scanOpaque1(ctx, img.Pix[img.PixOffset(b.Min.X, b.Min.Y):], img.Stride, b.Dx(), b.Dy())
	case *image.Alpha16:
		b := img.Bounds()
		if b.Empty() {
			return true, nil
		}
		return scanOpaque2(ctx, img.Pix[img.PixOffset(b.Min.X, b.Min.Y):], img.Stride, b.Dx(), b.Dy())
	case *image.Paletted:
		b := img.Bounds()
		if b.Empty() {
			return true, nil
		}
		return scanPalettedOpaque(ctx, img, b.Dx(), b.Dy())
	}
	if op, ok := src.(interface{ Opaque() bool }); ok {
		return op.Opaque(), nil
	}
	b := src.Bounds()
	if b.Empty() {
		return true, nil
	}
	hasCancel := ctx.Done() != nil
	if fast, ok := src.(image.RGBA64Image); ok {
		for y := b.Min.Y; y < b.Max.Y; y++ {
			if hasCancel {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			for x := b.Min.X; x < b.Max.X; x++ {
				if fast.RGBA64At(x, y).A != 0xffff {
					return false, nil
				}
			}
		}
		return true, ctx.Err()
	}
	for y := b.Min.Y; y < b.Max.Y; y++ {
		if hasCancel {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		for x := b.Min.X; x < b.Max.X; x++ {
			_, _, _, a := src.At(x, y).RGBA()
			if a != 0xffff {
				return false, nil
			}
		}
	}
	return true, ctx.Err()
}

// jxrImageInfo 计算标准Go图像映射为原生JPEG XR Raster的元信息与不透明标记
// 入参: ctx 取消上下文, src 源图像, imageType 容器图像类型标记, res 可选物理分辨率
// 返回: jxrgo.Info 目标元信息, bool 是否完全不透明, bool 是否高精度16位源, error 校验或取消错误
func jxrImageInfo(ctx context.Context, src image.Image, imageType jxrgo.ImageType, res *jxrgo.Resolution) (jxrgo.Info, bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return jxrgo.Info{}, false, false, err
	}
	if src == nil {
		return jxrgo.Info{}, false, false, fmt.Errorf("nil image")
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return jxrgo.Info{}, false, false, fmt.Errorf("invalid image dimensions")
	}
	rect := image.Rect(0, 0, w, h)
	comp := jxrgo.ComponentInfo{Bounds: rect, Format: jxrgo.SampleUnsigned, Precision: 8}
	comp16 := jxrgo.ComponentInfo{Bounds: rect, Format: jxrgo.SampleUnsigned, Precision: 16}
	applyRes := func(info *jxrgo.Info) {
		if res != nil {
			info.Resolution = *res
		}
	}
	switch img := src.(type) {
	case *image.Gray:
		info := jxrgo.Info{ImageType: imageType, Bounds: rect, Channels: 1, ColorSpace: jxrgo.ColorGray, Components: []jxrgo.ComponentInfo{comp}}
		applyRes(&info)
		return info, true, false, nil
	case *image.Gray16:
		info := jxrgo.Info{ImageType: imageType, Bounds: rect, Channels: 1, ColorSpace: jxrgo.ColorGray, Components: []jxrgo.ComponentInfo{comp16}}
		applyRes(&info)
		return info, true, true, nil
	case *image.CMYK:
		info := jxrgo.Info{ImageType: imageType, Bounds: rect, Channels: 4, ColorSpace: jxrgo.ColorCMYK, Components: []jxrgo.ComponentInfo{comp, comp, comp, comp}}
		applyRes(&info)
		return info, true, false, nil
	case *image.NRGBA64, *colorImage:
		opaque, err := jxrImageIsOpaque(ctx, img)
		if err != nil {
			return jxrgo.Info{}, false, false, err
		}
		info := jxrgo.Info{ImageType: imageType, Bounds: rect, Channels: 3, ColorSpace: jxrgo.ColorRGB, ColorHint: jxrgo.ColorHintSRGB, Alpha: !opaque, Components: []jxrgo.ComponentInfo{comp16, comp16, comp16}}
		if !opaque {
			info.Components = append(info.Components, comp16)
		}
		applyRes(&info)
		return info, opaque, true, nil
	case *image.RGBA64, *image.Alpha16:
		opaque, err := jxrImageIsOpaque(ctx, img)
		if err != nil {
			return jxrgo.Info{}, false, false, err
		}
		info := jxrgo.Info{ImageType: imageType, Bounds: rect, Channels: 3, ColorSpace: jxrgo.ColorRGB, ColorHint: jxrgo.ColorHintSRGB, Alpha: !opaque, Premultiplied: !opaque, Components: []jxrgo.ComponentInfo{comp16, comp16, comp16}}
		if !opaque {
			info.Components = append(info.Components, comp16)
		}
		applyRes(&info)
		return info, opaque, true, nil
	}
	opaque, err := jxrImageIsOpaque(ctx, src)
	if err != nil {
		return jxrgo.Info{}, false, false, err
	}
	highPrec := HighPrecision(src)
	if highPrec {
		info := jxrgo.Info{ImageType: imageType, Bounds: rect, Channels: 3, ColorSpace: jxrgo.ColorRGB, ColorHint: jxrgo.ColorHintSRGB, Alpha: !opaque, Components: []jxrgo.ComponentInfo{comp16, comp16, comp16}}
		if !opaque {
			info.Components = append(info.Components, comp16)
		}
		applyRes(&info)
		return info, opaque, true, nil
	}
	if opaque {
		info := jxrgo.Info{ImageType: imageType, Bounds: rect, Channels: 3, ColorSpace: jxrgo.ColorRGB, ColorHint: jxrgo.ColorHintSRGB, Components: []jxrgo.ComponentInfo{comp, comp, comp}}
		applyRes(&info)
		return info, true, false, nil
	}
	info := jxrgo.Info{ImageType: imageType, Bounds: rect, Channels: 3, ColorSpace: jxrgo.ColorRGB, ColorHint: jxrgo.ColorHintSRGB, Alpha: true, Components: []jxrgo.ComponentInfo{comp, comp, comp, comp}}
	applyRes(&info)
	return info, false, false, nil
}

// jxrWriteSourceRow 将源图像第srcY行写入目标Raster的dstY行，常见布局走零拷贝与零装箱快路
// 入参: target 目标Raster, dstY 目标行号, src 源图像, b 源边界, srcY 源相对行号, opaque 是否不透明, highPrec 是否高精度, scratch 可复用行暂存
// 返回: error 写入错误
func jxrWriteSourceRow(target *jxrgo.Raster, dstY int, src image.Image, b image.Rectangle, srcY int, opaque, highPrec bool, scratch []byte) error {
	w := b.Dx()
	absY := b.Min.Y + srcY
	switch img := src.(type) {
	case *image.Gray:
		off := img.PixOffset(b.Min.X, absY)
		return target.WriteRowGray(dstY, img.Pix[off:off+w])
	case *image.Gray16:
		off := img.PixOffset(b.Min.X, absY)
		return target.WriteRowGray16(dstY, img.Pix[off:off+w*2])
	case *image.CMYK:
		off := img.PixOffset(b.Min.X, absY)
		return target.WriteRowCMYK(dstY, img.Pix[off:off+w*4])
	case *image.NRGBA64:
		off := img.PixOffset(b.Min.X, absY)
		return target.WriteRowNRGBA64(dstY, img.Pix[off:off+w*8])
	case *colorImage:
		off := img.PixOffset(b.Min.X, absY)
		return target.WriteRowNRGBA64(dstY, img.Pix[off:off+w*8])
	case *image.RGBA64:
		off := img.PixOffset(b.Min.X, absY)
		if opaque {
			return target.WriteRowNRGBA64(dstY, img.Pix[off:off+w*8])
		}
		return target.WriteRowRGBA64(dstY, img.Pix[off:off+w*8])
	case *image.Alpha16:
		row := scratch[:w*8]
		if opaque {
			return target.WriteRowNRGBA64(dstY, row)
		}
		off := img.PixOffset(b.Min.X, absY)
		srcRow := img.Pix[off : off+w*2]
		for x := range w {
			hi, lo := srcRow[x*2], srcRow[x*2+1]
			p := x * 8
			row[p], row[p+1] = hi, lo
			row[p+2], row[p+3] = hi, lo
			row[p+4], row[p+5] = hi, lo
			row[p+6], row[p+7] = hi, lo
		}
		return target.WriteRowRGBA64(dstY, row)
	case *image.NRGBA:
		off := img.PixOffset(b.Min.X, absY)
		return target.WriteRowNRGBA(dstY, img.Pix[off:off+w*4])
	case *image.RGBA:
		if opaque {
			off := img.PixOffset(b.Min.X, absY)
			return target.WriteRowNRGBA(dstY, img.Pix[off:off+w*4])
		}
	}
	if highPrec {
		row := scratch[:w*8]
		for x := range w {
			c := NRGBA64At(src, b.Min.X+x, absY)
			p := x * 8
			row[p], row[p+1] = byte(c.R>>8), byte(c.R)
			row[p+2], row[p+3] = byte(c.G>>8), byte(c.G)
			row[p+4], row[p+5] = byte(c.B>>8), byte(c.B)
			row[p+6], row[p+7] = byte(c.A>>8), byte(c.A)
		}
		return target.WriteRowNRGBA64(dstY, row)
	}
	row := scratch[:w*4]
	CopyRowToNRGBA(row, src, srcY)
	return target.WriteRowNRGBA(dstY, row)
}

// jxrScratchSize 计算单行写入JPEG XR所需的暂存字节数，零拷贝源返回0
// 入参: src 源图像, w 宽度, opaque 是否不透明, highPrec 是否高精度
// 返回: int 暂存字节数
func jxrScratchSize(src image.Image, w int, opaque, highPrec bool) int {
	switch src.(type) {
	case *image.Gray, *image.Gray16, *image.CMYK, *image.NRGBA64, *colorImage, *image.RGBA64, *image.NRGBA:
		return 0
	case *image.RGBA:
		if opaque {
			return 0
		}
		return w * 4
	case *image.Alpha16:
		return w * 8
	}
	if highPrec {
		return w * 8
	}
	return w * 4
}

// jxrRowSourceFromImage 构造按行流式喂给jxrgo编码器的元信息与行读取器，不分配整图Raster
// 入参: ctx 取消上下文, src 源图像, imageType 容器图像类型标记, res 可选物理分辨率
// 返回: jxrgo.Info 目标元信息, jxrgo.RasterRowReader 行读取回调, error 校验或取消错误
func jxrRowSourceFromImage(ctx context.Context, src image.Image, imageType jxrgo.ImageType, res *jxrgo.Resolution) (jxrgo.Info, jxrgo.RasterRowReader, error) {
	info, opaque, highPrec, err := jxrImageInfo(ctx, src, imageType, res)
	if err != nil {
		return jxrgo.Info{}, nil, err
	}
	b := src.Bounds()
	w := b.Dx()
	scratchSize := jxrScratchSize(src, w, opaque, highPrec)
	var scratch []byte
	_, isAlpha16 := src.(*image.Alpha16)
	reader := func(rowCtx context.Context, y int, target *jxrgo.Raster) error {
		if err := rowCtx.Err(); err != nil {
			return err
		}
		if scratchSize > 0 && len(scratch) < scratchSize {
			scratch = make([]byte, scratchSize)
			if isAlpha16 && opaque {
				for i := range scratch {
					scratch[i] = 0xff
				}
			}
		}
		rows := target.Bounds().Dy()
		for dy := range rows {
			if err := jxrWriteSourceRow(target, dy, src, b, y+dy, opaque, highPrec, scratch); err != nil {
				return err
			}
		}
		return nil
	}
	return info, reader, nil
}

// EncodeMultiPageJXRContext 通过RasterRowReader逐页流式将多页标准图像编码为标准多图JPEG XR容器文件
// 入参: ctx 取消上下文, w 输出目标流, pages 图像页列表, opts 单页编码配置，可为nil
// 返回: error 编码、写入或取消错误
func EncodeMultiPageJXRContext(ctx context.Context, w io.Writer, pages []image.Image, opts *jxrgo.EncodeOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w == nil || len(pages) == 0 {
		return fmt.Errorf("missing multi-page JPEG XR output or pages")
	}
	for _, page := range pages {
		if page == nil {
			return fmt.Errorf("nil JPEG XR page image")
		}
	}
	var res *jxrgo.Resolution
	var explicitLimits jxrgo.Limits
	if opts != nil {
		res = opts.Resolution
		explicitLimits = opts.Limits
	}
	limits := mergeJXRLimits(ctx, explicitLimits)
	imageType := jxrgo.ImageTypePage
	firstSize := pages[0].Bounds().Size()
	for _, page := range pages[1:] {
		if page.Bounds().Size() != firstSize {
			imageType = jxrgo.ImageTypeDefault
			break
		}
	}
	inputs := make([]jxrgo.ImageInput, len(pages))
	for i, page := range pages {
		info, rows, err := jxrRowSourceFromImage(ctx, page, imageType, res)
		if err != nil {
			return err
		}
		var pageOpts *jxrgo.EncodeOptions
		if opts != nil {
			copied := *opts
			copied.Limits = limits
			pageOpts = &copied
		} else {
			pageOpts = &jxrgo.EncodeOptions{Limits: limits}
		}
		inputs[i] = jxrgo.ImageInput{Info: info, Rows: rows, Options: pageOpts}
	}
	return jxrgo.EncodeImages(ctx, w, inputs, &jxrgo.FileEncodeOptions{Limits: limits})
}
