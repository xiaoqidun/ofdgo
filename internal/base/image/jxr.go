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
	"context"
	"fmt"
	"image"
	"image/color"
	"io"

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
	cfg := decodeLimitsFromContext(ctx)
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

// jxrImageIsOpaque 检查标准图像全部像素是否完全不透明，扫描过程响应上下文取消
// 入参: ctx 取消上下文, src 源图像
// 返回: bool 是否完全不透明, error 取消错误
func jxrImageIsOpaque(ctx context.Context, src image.Image) (bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	hasCancel := ctx != nil && ctx.Done() != nil
	switch img := src.(type) {
	case *image.NRGBA:
		b := img.Bounds()
		if b.Empty() {
			return true, nil
		}
		w := b.Dx()
		for y := b.Min.Y; y < b.Max.Y; y++ {
			if hasCancel {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			off := img.PixOffset(b.Min.X, y)
			row := img.Pix[off : off+w*4]
			for i := 3; i < len(row); i += 4 {
				if row[i] != 0xff {
					return false, nil
				}
			}
		}
		return true, nil
	case *image.RGBA:
		b := img.Bounds()
		if b.Empty() {
			return true, nil
		}
		w := b.Dx()
		for y := b.Min.Y; y < b.Max.Y; y++ {
			if hasCancel {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			off := img.PixOffset(b.Min.X, y)
			row := img.Pix[off : off+w*4]
			for i := 3; i < len(row); i += 4 {
				if row[i] != 0xff {
					return false, nil
				}
			}
		}
		return true, nil
	case *image.NRGBA64:
		b := img.Bounds()
		if b.Empty() {
			return true, nil
		}
		w := b.Dx()
		for y := b.Min.Y; y < b.Max.Y; y++ {
			if hasCancel {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			off := img.PixOffset(b.Min.X, y)
			row := img.Pix[off : off+w*8]
			for i := 6; i < len(row); i += 8 {
				if row[i] != 0xff || row[i+1] != 0xff {
					return false, nil
				}
			}
		}
		return true, nil
	case *image.RGBA64:
		b := img.Bounds()
		if b.Empty() {
			return true, nil
		}
		w := b.Dx()
		for y := b.Min.Y; y < b.Max.Y; y++ {
			if hasCancel {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			off := img.PixOffset(b.Min.X, y)
			row := img.Pix[off : off+w*8]
			for i := 6; i < len(row); i += 8 {
				if row[i] != 0xff || row[i+1] != 0xff {
					return false, nil
				}
			}
		}
		return true, nil
	case *image.Alpha16:
		b := img.Bounds()
		if b.Empty() {
			return true, nil
		}
		w := b.Dx()
		for y := b.Min.Y; y < b.Max.Y; y++ {
			if hasCancel {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			off := img.PixOffset(b.Min.X, y)
			row := img.Pix[off : off+w*2]
			for i := 0; i < len(row); i += 2 {
				if row[i] != 0xff || row[i+1] != 0xff {
					return false, nil
				}
			}
		}
		return true, nil
	}
	if op, ok := src.(interface{ Opaque() bool }); ok {
		return op.Opaque(), nil
	}
	b := src.Bounds()
	if b.Empty() {
		return true, nil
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
	return true, nil
}

// jxrRasterFromImage 将标准Go图像转换为带指定图像类型标记的JPEG XR原生Raster
// 入参: ctx 取消上下文, src 源图像, imageType 容器图像类型标记, res 可选物理分辨率
// 返回: *jxrgo.Raster 原生图像, error 转换或取消错误
func jxrRasterFromImage(ctx context.Context, src image.Image, imageType jxrgo.ImageType, res *jxrgo.Resolution) (*jxrgo.Raster, error) {
	return jxrRasterFromImageWithLimits(ctx, src, imageType, res, jxrLimits(ctx))
}

// jxrRasterFromImageWithLimits 将标准Go图像按指定资源限额转换为保留原生精度的JPEG XR Raster
// 入参: ctx 取消上下文, src 源图像, imageType 容器图像类型标记, res 可选物理分辨率, limits 资源上限
// 返回: *jxrgo.Raster 原生图像, error 转换或取消错误
func jxrRasterFromImageWithLimits(ctx context.Context, src image.Image, imageType jxrgo.ImageType, res *jxrgo.Resolution, limits jxrgo.Limits) (*jxrgo.Raster, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if src == nil {
		return nil, fmt.Errorf("nil image")
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("invalid image dimensions")
	}
	rect := image.Rect(0, 0, w, h)
	comp := jxrgo.ComponentInfo{Bounds: rect, Format: jxrgo.SampleUnsigned, Precision: 8}
	comp16 := jxrgo.ComponentInfo{Bounds: rect, Format: jxrgo.SampleUnsigned, Precision: 16}
	switch img := src.(type) {
	case *image.Gray:
		info := jxrgo.Info{
			ImageType:  imageType,
			Bounds:     rect,
			Channels:   1,
			ColorSpace: jxrgo.ColorGray,
			Components: []jxrgo.ComponentInfo{comp},
		}
		if res != nil {
			info.Resolution = *res
		}
		r, err := jxrgo.NewRaster(info, limits)
		if err != nil {
			return nil, err
		}
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			off := img.PixOffset(b.Min.X, b.Min.Y+y)
			if err := r.WriteRowGray(y, img.Pix[off:off+w]); err != nil {
				return nil, err
			}
		}
		return r, nil
	case *image.Gray16:
		info := jxrgo.Info{
			ImageType:  imageType,
			Bounds:     rect,
			Channels:   1,
			ColorSpace: jxrgo.ColorGray,
			Components: []jxrgo.ComponentInfo{comp16},
		}
		if res != nil {
			info.Resolution = *res
		}
		r, err := jxrgo.NewRaster(info, limits)
		if err != nil {
			return nil, err
		}
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			off := img.PixOffset(b.Min.X, b.Min.Y+y)
			if err := r.WriteRowGray16(y, img.Pix[off:off+w*2]); err != nil {
				return nil, err
			}
		}
		return r, nil
	case *image.CMYK:
		info := jxrgo.Info{
			ImageType:  imageType,
			Bounds:     rect,
			Channels:   4,
			ColorSpace: jxrgo.ColorCMYK,
			Components: []jxrgo.ComponentInfo{comp, comp, comp, comp},
		}
		if res != nil {
			info.Resolution = *res
		}
		r, err := jxrgo.NewRaster(info, limits)
		if err != nil {
			return nil, err
		}
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			off := img.PixOffset(b.Min.X, b.Min.Y+y)
			if err := r.WriteRowCMYK(y, img.Pix[off:off+w*4]); err != nil {
				return nil, err
			}
		}
		return r, nil
	case *image.NRGBA64:
		opaque, err := jxrImageIsOpaque(ctx, img)
		if err != nil {
			return nil, err
		}
		info := jxrgo.Info{
			ImageType:  imageType,
			Bounds:     rect,
			Channels:   3,
			ColorSpace: jxrgo.ColorRGB,
			ColorHint:  jxrgo.ColorHintSRGB,
			Alpha:      !opaque,
			Components: []jxrgo.ComponentInfo{comp16, comp16, comp16},
		}
		if !opaque {
			info.Components = append(info.Components, comp16)
		}
		if res != nil {
			info.Resolution = *res
		}
		r, err := jxrgo.NewRaster(info, limits)
		if err != nil {
			return nil, err
		}
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			off := img.PixOffset(b.Min.X, b.Min.Y+y)
			if err := r.WriteRowNRGBA64(y, img.Pix[off:off+w*8]); err != nil {
				return nil, err
			}
		}
		return r, nil
	case *image.RGBA64:
		opaque, err := jxrImageIsOpaque(ctx, img)
		if err != nil {
			return nil, err
		}
		info := jxrgo.Info{
			ImageType:     imageType,
			Bounds:        rect,
			Channels:      3,
			ColorSpace:    jxrgo.ColorRGB,
			ColorHint:     jxrgo.ColorHintSRGB,
			Alpha:         !opaque,
			Premultiplied: !opaque,
			Components:    []jxrgo.ComponentInfo{comp16, comp16, comp16},
		}
		if !opaque {
			info.Components = append(info.Components, comp16)
		}
		if res != nil {
			info.Resolution = *res
		}
		r, err := jxrgo.NewRaster(info, limits)
		if err != nil {
			return nil, err
		}
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			off := img.PixOffset(b.Min.X, b.Min.Y+y)
			if opaque {
				if err := r.WriteRowNRGBA64(y, img.Pix[off:off+w*8]); err != nil {
					return nil, err
				}
			} else if err := r.WriteRowRGBA64(y, img.Pix[off:off+w*8]); err != nil {
				return nil, err
			}
		}
		return r, nil
	case *image.Alpha16:
		opaque, err := jxrImageIsOpaque(ctx, img)
		if err != nil {
			return nil, err
		}
		info := jxrgo.Info{
			ImageType:     imageType,
			Bounds:        rect,
			Channels:      3,
			ColorSpace:    jxrgo.ColorRGB,
			ColorHint:     jxrgo.ColorHintSRGB,
			Alpha:         !opaque,
			Premultiplied: !opaque,
			Components:    []jxrgo.ComponentInfo{comp16, comp16, comp16},
		}
		if !opaque {
			info.Components = append(info.Components, comp16)
		}
		if res != nil {
			info.Resolution = *res
		}
		r, err := jxrgo.NewRaster(info, limits)
		if err != nil {
			return nil, err
		}
		row := make([]byte, w*8)
		if opaque {
			for i := range row {
				row[i] = 0xff
			}
		}
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			if opaque {
				if err := r.WriteRowNRGBA64(y, row); err != nil {
					return nil, err
				}
				continue
			}
			off := img.PixOffset(b.Min.X, b.Min.Y+y)
			srcRow := img.Pix[off : off+w*2]
			for x := range w {
				hi, lo := srcRow[x*2], srcRow[x*2+1]
				p := x * 8
				row[p], row[p+1] = hi, lo
				row[p+2], row[p+3] = hi, lo
				row[p+4], row[p+5] = hi, lo
				row[p+6], row[p+7] = hi, lo
			}
			if err := r.WriteRowRGBA64(y, row); err != nil {
				return nil, err
			}
		}
		return r, nil
	}
	opaque, err := jxrImageIsOpaque(ctx, src)
	if err != nil {
		return nil, err
	}
	if HighPrecision(src) {
		info := jxrgo.Info{
			ImageType:  imageType,
			Bounds:     rect,
			Channels:   3,
			ColorSpace: jxrgo.ColorRGB,
			ColorHint:  jxrgo.ColorHintSRGB,
			Alpha:      !opaque,
			Components: []jxrgo.ComponentInfo{comp16, comp16, comp16},
		}
		if !opaque {
			info.Components = append(info.Components, comp16)
		}
		if res != nil {
			info.Resolution = *res
		}
		r, err := jxrgo.NewRaster(info, limits)
		if err != nil {
			return nil, err
		}
		row := make([]byte, w*8)
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			for x := range w {
				c := NRGBA64At(src, b.Min.X+x, b.Min.Y+y)
				p := x * 8
				row[p], row[p+1] = byte(c.R>>8), byte(c.R)
				row[p+2], row[p+3] = byte(c.G>>8), byte(c.G)
				row[p+4], row[p+5] = byte(c.B>>8), byte(c.B)
				row[p+6], row[p+7] = byte(c.A>>8), byte(c.A)
			}
			if err := r.WriteRowNRGBA64(y, row); err != nil {
				return nil, err
			}
		}
		return r, nil
	}
	if opaque {
		info := jxrgo.Info{
			ImageType:  imageType,
			Bounds:     rect,
			Channels:   3,
			ColorSpace: jxrgo.ColorRGB,
			ColorHint:  jxrgo.ColorHintSRGB,
			Components: []jxrgo.ComponentInfo{comp, comp, comp},
		}
		if res != nil {
			info.Resolution = *res
		}
		r, err := jxrgo.NewRaster(info, limits)
		if err != nil {
			return nil, err
		}
		row := make([]byte, w*3)
		rgbaImg, isRGBA := src.(*image.RGBA)
		nrgbaImg, isNRGBA := src.(*image.NRGBA)
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			switch {
			case isRGBA:
				off := (b.Min.Y+y-rgbaImg.Rect.Min.Y)*rgbaImg.Stride + (b.Min.X-rgbaImg.Rect.Min.X)*4
				pix := rgbaImg.Pix[off : off+w*4]
				for x := range w {
					s, d := x*4, x*3
					row[d], row[d+1], row[d+2] = pix[s], pix[s+1], pix[s+2]
				}
			case isNRGBA:
				off := (b.Min.Y+y-nrgbaImg.Rect.Min.Y)*nrgbaImg.Stride + (b.Min.X-nrgbaImg.Rect.Min.X)*4
				pix := nrgbaImg.Pix[off : off+w*4]
				for x := range w {
					s, d := x*4, x*3
					row[d], row[d+1], row[d+2] = pix[s], pix[s+1], pix[s+2]
				}
			default:
				for x := range w {
					c := color.NRGBAModel.Convert(src.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
					p := x * 3
					row[p], row[p+1], row[p+2] = c.R, c.G, c.B
				}
			}
			if err := r.WriteRowRGB(y, row); err != nil {
				return nil, err
			}
		}
		return r, nil
	}
	info := jxrgo.Info{
		ImageType:  imageType,
		Bounds:     rect,
		Channels:   3,
		ColorSpace: jxrgo.ColorRGB,
		ColorHint:  jxrgo.ColorHintSRGB,
		Alpha:      true,
		Components: []jxrgo.ComponentInfo{comp, comp, comp, comp},
	}
	if res != nil {
		info.Resolution = *res
	}
	r, err := jxrgo.NewRaster(info, limits)
	if err != nil {
		return nil, err
	}
	row := make([]byte, w*4)
	nrgbaImg, isNRGBA := src.(*image.NRGBA)
	for y := range h {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if isNRGBA {
			off := (b.Min.Y+y-nrgbaImg.Rect.Min.Y)*nrgbaImg.Stride + (b.Min.X-nrgbaImg.Rect.Min.X)*4
			copy(row, nrgbaImg.Pix[off:off+w*4])
		} else {
			for x := range w {
				c := color.NRGBAModel.Convert(src.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
				p := x * 4
				row[p], row[p+1], row[p+2], row[p+3] = c.R, c.G, c.B, c.A
			}
		}
		if err := r.WriteRowNRGBA(y, row); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// EncodeMultiPageJXRContext 将多页标准图像编码为标准多图JPEG XR容器文件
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
		raster, err := jxrRasterFromImageWithLimits(ctx, page, imageType, res, limits)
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
		inputs[i] = jxrgo.ImageInput{Raster: raster, Options: pageOpts}
	}
	return jxrgo.EncodeImages(ctx, w, inputs, &jxrgo.FileEncodeOptions{Limits: limits})
}
