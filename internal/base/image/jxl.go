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

	"github.com/xiaoqidun/jxlgo"
)

// JPEG XL解码单图最大像素与工作内存预算上限
const (
	jxlMaxImagePixels uint64 = 128 << 20
	jxlMaxMemoryBytes uint64 = 1 << 30
)

// IsJXL 判断是否为JPEG XL裸码流或容器数据
// 入参: data 图片数据
// 返回: bool 是否为JPEG XL图片数据
func IsJXL(data []byte) bool {
	return jxlgo.Sniff(data) != jxlgo.FormatUnknown
}

// DecodeJXLContext 按取消Context解码JPEG XL图片并执行ICC与色彩空间显示转换
// 入参: ctx 取消Context, data JPEG XL图片数据
// 返回: image.Image 显示图像, error 解码或取消错误
func DecodeJXLContext(ctx context.Context, data []byte) (image.Image, error) {
	img, _, err := DecodeJXLWithInfoContext(ctx, data, 0, ignoreJXLWarning)
	return img, err
}

// DecodeJXLWithInfoContext 零拷贝打开JPEG XL并一次性返回标准sRGB显示图像与容器元数据
// 入参: ctx 取消Context, data JPEG XL图片数据, workers 并发上限，0表示自动, warning 诊断警告回调
// 返回: image.Image 显示图像, jxlgo.Info 图像元数据, error 解码或取消错误
func DecodeJXLWithInfoContext(ctx context.Context, data []byte, workers int, warning func(jxlgo.Diagnostic)) (image.Image, jxlgo.Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, jxlgo.Info{}, err
	}
	dec, err := jxlgo.NewDecoderAt(ctx, bytes.NewReader(data), int64(len(data)), jxlDecodeOptions(workers, warning))
	if err != nil {
		return nil, jxlgo.Info{}, err
	}
	defer func() { _ = dec.Close() }()
	info := dec.Info()
	raster, err := dec.Decode(ctx)
	if err != nil {
		return nil, jxlgo.Info{}, err
	}
	img, err := raster.Display(ctx, &jxlgo.DisplayOptions{ApplyICC: true, UnpremultiplyAlpha: true, Limits: jxlLimits()})
	if err != nil {
		return nil, jxlgo.Info{}, err
	}
	return img, info, nil
}

// DecodeJXLConfigContext 按取消Context读取JPEG XL图片显示尺寸与颜色模型
// 入参: ctx 取消Context, data JPEG XL图片数据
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

// DecodeJXLInfoContext 按取消Context读取JPEG XL容器与码流元数据
// 入参: ctx 取消Context, data JPEG XL图片数据
// 返回: jxlgo.Info 图像元数据, error 读取或取消错误
func DecodeJXLInfoContext(ctx context.Context, data []byte) (jxlgo.Info, error) {
	if err := ctx.Err(); err != nil {
		return jxlgo.Info{}, err
	}
	dec, err := jxlgo.NewDecoderAt(ctx, bytes.NewReader(data), int64(len(data)), jxlDecodeOptions(0, ignoreJXLWarning))
	if err != nil {
		return jxlgo.Info{}, err
	}
	defer func() { _ = dec.Close() }()
	return dec.Info(), nil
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
	if err != nil || x <= 0 || y <= 0 {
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

// jxlLimits 返回与OFD高清图像能力一致的JPEG XL解码资源上限
// 返回: jxlgo.Limits 解码资源上限
func jxlLimits() jxlgo.Limits {
	return jxlgo.Limits{MaxPixels: jxlMaxImagePixels, MaxMemoryBytes: jxlMaxMemoryBytes}
}

// jxlDecodeOptions 构造带并发上限与资源限额的JPEG XL解码配置
// 入参: workers 最大并发Goroutine数，0表示自动, warning 诊断警告回调
// 返回: *jxlgo.DecodeOptions 解码配置
func jxlDecodeOptions(workers int, warning func(jxlgo.Diagnostic)) *jxlgo.DecodeOptions {
	return &jxlgo.DecodeOptions{Workers: max(0, workers), Limits: jxlLimits(), Warning: warning}
}
