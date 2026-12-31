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

	"github.com/xiaoqidun/jxlgo"
)

// DecodeLimits 配置图像解码的输入字节、像素数与工作内存上限，零值表示不限
type DecodeLimits struct {
	MaxInputBytes  uint64
	MaxPixels      uint64
	MaxMemoryBytes uint64
}

// decodeLimitsCtxKey 标识上下文中的图像解码限额键
type decodeLimitsCtxKey struct{}

// WithDecodeLimits 将图像解码限额绑定到上下文，零值字段表示不限
// 入参: ctx 父级上下文，nil时使用Background, limits 解码限额配置
// 返回: context.Context 携带解码限额的新上下文
func WithDecodeLimits(ctx context.Context, limits DecodeLimits) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, decodeLimitsCtxKey{}, limits)
}

// decodeLimitsFromContext 从上下文读取图像解码限额，未配置时返回零值
// 入参: ctx 上下文
// 返回: DecodeLimits 解码限额配置
func decodeLimitsFromContext(ctx context.Context) DecodeLimits {
	if ctx == nil {
		return DecodeLimits{}
	}
	limits, _ := ctx.Value(decodeLimitsCtxKey{}).(DecodeLimits)
	return limits
}

// IsJXL 判断是否为JPEG XL裸码流或容器数据
// 入参: data 图片数据
// 返回: bool 是否为JPEG XL图片数据
func IsJXL(data []byte) bool {
	return jxlgo.Sniff(data) != jxlgo.FormatUnknown
}

// DecodeJXLContext 按取消上下文解码JPEG XL图片并执行ICC与色彩空间显示转换
// 入参: ctx 取消上下文, data JPEG XL图片数据
// 返回: image.Image 显示图像, error 解码或取消错误
func DecodeJXLContext(ctx context.Context, data []byte) (image.Image, error) {
	img, _, err := DecodeJXLWithInfoContext(ctx, data, 0, ignoreJXLWarning)
	return img, err
}

// DecodeJXLWithInfoContext 零拷贝打开JPEG XL并一次性返回标准sRGB显示图像与容器元数据
// 入参: ctx 取消上下文, data JPEG XL图片数据, workers 并发上限，0表示自动, warning 诊断警告回调
// 返回: image.Image 显示图像, jxlgo.Info 图像元数据, error 解码或取消错误
func DecodeJXLWithInfoContext(ctx context.Context, data []byte, workers int, warning func(jxlgo.Diagnostic)) (image.Image, jxlgo.Info, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, jxlgo.Info{}, err
	}
	dec, err := jxlgo.NewDecoderBytes(ctx, data, jxlDecodeOptionsContext(ctx, workers, warning))
	if err != nil {
		return nil, jxlgo.Info{}, err
	}
	defer func() { _ = dec.Close() }()
	info := dec.Info()
	raster, err := dec.Decode(ctx)
	if err != nil {
		return nil, jxlgo.Info{}, err
	}
	img, err := raster.Display(ctx, &jxlgo.DisplayOptions{ApplyICC: true, UnpremultiplyAlpha: true, Limits: jxlLimits(ctx)})
	if err != nil {
		return nil, jxlgo.Info{}, err
	}
	return img, info, nil
}

// DecodeJXLFramesContext 解码静态或动画JPEG XL中的全部可见帧并执行ICC与色彩空间显示转换
// 入参: ctx 取消上下文, data JPEG XL图片数据
// 返回: []image.Image 显示帧切片, jxlgo.Info 容器元数据, error 解码或取消错误
func DecodeJXLFramesContext(ctx context.Context, data []byte) ([]image.Image, jxlgo.Info, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, jxlgo.Info{}, err
	}
	dec, err := jxlgo.NewDecoderBytes(ctx, data, jxlDecodeOptionsContext(ctx, 0, ignoreJXLWarning))
	if err != nil {
		return nil, jxlgo.Info{}, err
	}
	defer func() { _ = dec.Close() }()
	info := dec.Info()
	if !info.HaveAnimation {
		raster, err := dec.Decode(ctx)
		if err != nil {
			return nil, jxlgo.Info{}, err
		}
		img, err := raster.Display(ctx, &jxlgo.DisplayOptions{ApplyICC: true, UnpremultiplyAlpha: true, Limits: jxlLimits(ctx)})
		if err != nil {
			return nil, jxlgo.Info{}, err
		}
		return []image.Image{img}, info, nil
	}
	anim, err := dec.DecodeAll(ctx)
	if err != nil {
		return nil, jxlgo.Info{}, err
	}
	if anim == nil || len(anim.Frames) == 0 {
		return nil, jxlgo.Info{}, fmt.Errorf("empty JPEG XL animation")
	}
	frames := make([]image.Image, 0, len(anim.Frames))
	displayOpts := &jxlgo.DisplayOptions{ApplyICC: true, UnpremultiplyAlpha: true, Limits: jxlLimits(ctx)}
	for _, f := range anim.Frames {
		if err := ctx.Err(); err != nil {
			return nil, jxlgo.Info{}, err
		}
		if f.Raster != nil {
			img, dErr := f.Raster.Display(ctx, displayOpts)
			if dErr != nil {
				return nil, jxlgo.Info{}, dErr
			}
			frames = append(frames, img)
		} else if f.Image != nil {
			frames = append(frames, f.Image)
		}
	}
	if len(frames) == 0 {
		return nil, jxlgo.Info{}, fmt.Errorf("empty JPEG XL frames")
	}
	return frames, info, nil
}

// TranscodeJPEGToJXLContext 将JPEG字节流执行比特级无损转码为含jbrd重建盒的JXL容器
// 入参: ctx 取消上下文, w 输出目标流, jpegData 原始JPEG字节
// 返回: error 转码或取消错误
func TranscodeJPEGToJXLContext(ctx context.Context, w io.Writer, jpegData []byte) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w == nil {
		return fmt.Errorf("nil JXL output writer")
	}
	return jxlgo.TranscodeJPEG(ctx, w, bytes.NewReader(jpegData), &jxlgo.JPEGTranscodeOptions{
		UseCfL:       true,
		CompressMeta: true,
		Limits:       jxlLimits(ctx),
	})
}

// ReconstructJPEGFromJXLContext 从含jbrd重建盒的JXL容器比特级原样还原原始JPEG字节流
// 入参: ctx 取消上下文, w 输出目标流, jxlData 源JXL字节
// 返回: error 还原或取消错误
func ReconstructJPEGFromJXLContext(ctx context.Context, w io.Writer, jxlData []byte) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w == nil {
		return fmt.Errorf("nil JPEG output writer")
	}
	return jxlgo.ReconstructJPEG(ctx, w, bytes.NewReader(jxlData), jxlDecodeOptionsContext(ctx, 0, ignoreJXLWarning))
}

// DecodeJXLConfigContext 按取消上下文读取JPEG XL图片显示尺寸与颜色模型
// 入参: ctx 取消上下文, data JPEG XL图片数据
// 返回: image.Config 图片配置, error 读取或取消错误
func DecodeJXLConfigContext(ctx context.Context, data []byte) (image.Config, error) {
	info, err := DecodeJXLInfoContext(ctx, data)
	if err != nil {
		return image.Config{}, err
	}
	return image.Config{
		ColorModel: color.NRGBA64Model,
		Width:      info.Width,
		Height:     info.Height,
	}, nil
}

// DecodeJXLInfoContext 按取消上下文读取JPEG XL容器与码流元数据
// 入参: ctx 取消上下文, data JPEG XL图片数据
// 返回: jxlgo.Info 图像元数据, error 读取或取消错误
func DecodeJXLInfoContext(ctx context.Context, data []byte) (jxlgo.Info, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return jxlgo.Info{}, err
	}
	return jxlgo.DecodeInfoBytes(ctx, data, jxlDecodeOptionsContext(ctx, 0, ignoreJXLWarning))
}

// ValidateStaticJXL 校验JPEG XL不包含多帧动画，供OFD静态资源导入入口复用
// 入参: info JPEG XL元数据
// 返回: error 多帧动画错误
func ValidateStaticJXL(info jxlgo.Info) error {
	if info.HaveAnimation {
		return fmt.Errorf("animated JPEG XL images are not supported in OFD resources")
	}
	return nil
}

// JXLPageDensity 从JPEG XL的EXIF元数据提取有效显示DPI并在方向转置时对调横纵分辨率
// 入参: info JPEG XL元数据, fallback 缺少密度时的默认DPI
// 返回: float64 横向DPI, float64 纵向DPI, bool 是否读取到有效物理密度
func JXLPageDensity(info jxlgo.Info, fallback float64) (float64, float64, bool) {
	if len(info.Exif) == 0 || uint64(info.ExifTIFFOffset) >= uint64(len(info.Exif)) {
		return fallback, fallback, false
	}
	_, x, y, err := imageExifMetadata(info.Exif[info.ExifTIFFOffset:], fallback, 0)
	if err != nil || !(x > 0 && y > 0) {
		return fallback, fallback, false
	}
	if info.Orientation >= jxlgo.OrientationTranspose {
		x, y = y, x
	}
	return x, y, true
}

// ignoreJXLWarning 静默接收JPEG XL非致命诊断回调
// 入参: _ 诊断记录
func ignoreJXLWarning(_ jxlgo.Diagnostic) {}

// jxlLimits 根据上下文解码限额构造JPEG XL资源上限，未配置字段保持不限
// 入参: ctx 上下文
// 返回: jxlgo.Limits 解码资源上限
func jxlLimits(ctx context.Context) jxlgo.Limits {
	cfg := decodeLimitsFromContext(ctx)
	out := jxlgo.Limits{
		MaxInputBytes:  jxlgo.LimitsUnlimited,
		MaxPixels:      jxlgo.LimitsUnlimited,
		MaxMemoryBytes: jxlgo.LimitsUnlimited,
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

// jxlDecodeOptionsContext 构造带上下文资源限额、并发上限与诊断回调的JPEG XL解码配置
// 入参: ctx 上下文, workers 最大并发协程数，0表示自动, warning 诊断警告回调
// 返回: *jxlgo.DecodeOptions 解码配置
func jxlDecodeOptionsContext(ctx context.Context, workers int, warning func(jxlgo.Diagnostic)) *jxlgo.DecodeOptions {
	return &jxlgo.DecodeOptions{Workers: max(0, workers), Limits: jxlLimits(ctx), Warning: warning}
}

// jxlDecodeOptions 构造带并发上限与无硬截断策略的JPEG XL解码配置
// 入参: workers 最大并发协程数，0表示自动, warning 诊断警告回调
// 返回: *jxlgo.DecodeOptions 解码配置
func jxlDecodeOptions(workers int, warning func(jxlgo.Diagnostic)) *jxlgo.DecodeOptions {
	return jxlDecodeOptionsContext(context.Background(), workers, warning)
}
