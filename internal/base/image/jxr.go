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

	"github.com/xiaoqidun/jxrgo"
)

// JPEG XR 解码单图最大像素与工作内存预算上限
const (
	jxrMaxImagePixels uint64 = 128 << 20
	jxrMaxMemoryBytes uint64 = 1 << 30
)

// IsJXR 判断是否为JPEG XR容器或独立码流数据
// 入参: data 图片数据
// 返回: bool 是否为JPEG XR图片数据
func IsJXR(data []byte) bool {
	if len(data) >= 4 && data[0] == 0x49 && data[1] == 0x49 && data[2] == 0xBC && data[3] == 0x01 {
		return true
	}
	return len(data) >= 8 && bytes.Equal(data[:8], []byte("WMPHOTO\x00"))
}

// ignoreJXRWarning 静默接收非标准JPEG XR恢复警告，确保常规读取兼容可确定恢复的野生文件
// 入参: _ 诊断记录
func ignoreJXRWarning(_ jxrgo.Diagnostic) {}

// jxrLimits 返回与OFD及XPS高清图像能力一致的JPEG XR解码资源上限
// 返回: jxrgo.Limits 解码资源上限
func jxrLimits() jxrgo.Limits {
	return jxrgo.Limits{MaxPixels: jxrMaxImagePixels, MaxMemoryBytes: jxrMaxMemoryBytes}
}

// jxrDecodeOptions 构造带可选警告回调与并发上限的JPEG XR解码配置
// 入参: workers 最大并发Goroutine数，0表示自动, warning 非标准恢复警告回调
// 返回: *jxrgo.DecodeOptions 解码配置
func jxrDecodeOptions(workers int, warning func(jxrgo.Diagnostic)) *jxrgo.DecodeOptions {
	return &jxrgo.DecodeOptions{Workers: max(0, workers), Limits: jxrLimits(), Warning: warning}
}

// selectPrimaryJXR 定位JPEG XR容器中的唯一非预览主图，与单页TIFF约束一致
// 入参: ctx 取消Context, dec 根解码器
// 返回: *jxrgo.Decoder 主图解码器, bool 是否需调用方关闭, jxrgo.Info 主图元数据, error 多页或读取错误
func selectPrimaryJXR(ctx context.Context, dec *jxrgo.Decoder) (*jxrgo.Decoder, bool, jxrgo.Info, error) {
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

// DecodeJXRContext 按取消Context解码JPEG XR图片，自动恢复可确定的非标准容器与频率逃逸头
// 入参: ctx 取消Context, data JPEG XR图片数据
// 返回: image.Image 图片对象, error 解码或取消错误
func DecodeJXRContext(ctx context.Context, data []byte) (image.Image, error) {
	img, _, err := DecodeJXRWithInfoContext(ctx, data, 0, ignoreJXRWarning)
	return img, err
}

// DecodeJXRWithInfoContext 零拷贝打开JPEG XR并一次性返回显示图像与容器元数据
// 入参: ctx 取消Context, data JPEG XR图片数据, workers 并发上限，0表示自动, warning 非标准恢复警告回调，nil表示严格模式
// 返回: image.Image 显示图像, jxrgo.Info 图像元数据, error 解码或取消错误
func DecodeJXRWithInfoContext(ctx context.Context, data []byte, workers int, warning func(jxrgo.Diagnostic)) (image.Image, jxrgo.Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, jxrgo.Info{}, err
	}
	dec, err := jxrgo.NewDecoderAt(ctx, bytes.NewReader(data), int64(len(data)), jxrDecodeOptions(workers, warning))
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
	raster, err := target.Decode(ctx)
	if err != nil {
		return nil, jxrgo.Info{}, err
	}
	img, err := raster.Display(ctx, &jxrgo.DisplayOptions{ApplyICC: true, Limits: jxrLimits()})
	if err != nil {
		return nil, jxrgo.Info{}, err
	}
	return img, info, nil
}

// DecodeJXRConfigContext 按取消Context读取JPEG XR图片尺寸与颜色模型，自动恢复可确定的非标准结构
// 入参: ctx 取消Context, data JPEG XR图片数据
// 返回: image.Config 图片配置, error 读取或取消错误
func DecodeJXRConfigContext(ctx context.Context, data []byte) (image.Config, error) {
	info, err := DecodeJXRInfoContext(ctx, data)
	if err != nil {
		return image.Config{}, err
	}
	return image.Config{
		ColorModel: color.NRGBA64Model,
		Width:      info.Bounds.Dx(),
		Height:     info.Bounds.Dy(),
	}, nil
}

// DecodeJXRInfoContext 按取消Context读取JPEG XR容器与码流元数据，自动恢复可确定的非标准结构
// 入参: ctx 取消Context, data JPEG XR图片数据
// 返回: jxrgo.Info 图像元数据, error 读取或取消错误
func DecodeJXRInfoContext(ctx context.Context, data []byte) (jxrgo.Info, error) {
	if err := ctx.Err(); err != nil {
		return jxrgo.Info{}, err
	}
	dec, err := jxrgo.NewDecoderAt(ctx, bytes.NewReader(data), int64(len(data)), jxrDecodeOptions(0, ignoreJXRWarning))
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
