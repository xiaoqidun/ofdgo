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
	"image"

	"github.com/xiaoqidun/jxrgo"
)

// IsJXR 判断是否为JPEG XR图片数据
// 入参: data 图片数据
// 返回: bool 是否为JPEG XR图片数据
func IsJXR(data []byte) bool {
	return len(data) >= 4 && data[0] == 0x49 && data[1] == 0x49 && data[2] == 0xBC && data[3] == 0x01
}

// DecodeJXRContext 按取消上下文解码JPEG XR图片
// 入参: ctx 取消上下文, data JPEG XR图片数据
// 返回: image.Image 图片对象, error 解码或取消错误
func DecodeJXRContext(ctx context.Context, data []byte) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return jxrgo.DecodeContext(ctx, bytes.NewReader(data), nil)
}

// DecodeJXRConfigContext 按取消上下文读取JPEG XR图片尺寸与颜色模型
// 入参: ctx 取消上下文, data JPEG XR图片数据
// 返回: image.Config 图片配置, error 读取或取消错误
func DecodeJXRConfigContext(ctx context.Context, data []byte) (image.Config, error) {
	if err := ctx.Err(); err != nil {
		return image.Config{}, err
	}
	return jxrgo.DecodeConfigContext(ctx, bytes.NewReader(data), nil)
}
