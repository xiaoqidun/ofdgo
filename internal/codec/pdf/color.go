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
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"math"
	"sync"

	"github.com/xiaoqidun/pdfgo"
)

// compositeCancelInterval 保持像素合成的取消检查间隔
const compositeCancelInterval = 256

// BlendNormal32至BlendOther32定义单精度PDF混合模式枚举常量
const (
	BlendNormal32 BlendMode32 = iota
	BlendMultiply32
	BlendScreen32
	BlendDarken32
	BlendLighten32
	BlendDifference32
	BlendExclusion32
	BlendColorDodge32
	BlendColorBurn32
	BlendHardLight32
	BlendOverlay32
	BlendSoftLight32
	BlendOther32
)

// Inv255LUT32 预计算8位覆盖率到单精度[0,1]映射表
var Inv255LUT32 = func() [256]float32 {
	var lut [256]float32
	for i := range lut {
		lut[i] = float32(i) / 255
	}
	return lut
}()

// groupConvertBatchPool 跨透明组空间转换复用256像素批量转换暂存区以消除每像素堆分配
var groupConvertBatchPool = sync.Pool{
	New: func() any { return &groupConvertBatch{} },
}

// groupConvertBatch 保存单批次跨空间透明组颜色转换所需的输入输出与像素元数据缓冲
type groupConvertBatch struct {
	src     [compositeCancelInterval * 4]float64
	dst     [compositeCancelInterval * 4]float64
	uniqIdx [compositeCancelInterval]int
	idx     [compositeCancelInterval]int
	eff     [compositeCancelInterval]float64
	shape   [compositeCancelInterval]float64
	bounded [compositeCancelInterval]bool
}

// BlendMode32 预映射PDF混合模式枚举，避免逐像素内循环重复字符串比较
type BlendMode32 uint8

// CompositePixel 保存非预乘源空间分量及累计透明度
type CompositePixel struct {
	Values [4]float64
	Alpha  float64
	Effect float64
	Shape  float64
}

// RGBA32F 为无挖空且无AlphaIsShape的主流sRGB与Gray场景提供16字节预乘单精度像素布局
type RGBA32F struct {
	R, G, B, A float32
}

// CompositePixel32P 为含背景、挖空、非隔离组或AlphaIsShape的单精度合成提供24字节预乘像素布局
type CompositePixel32P struct {
	R, G, B float32
	Alpha   float32
	Effect  float32
	Shape   float32
}

// TransferCache 在页面内复用设备传递函数，零值可用
// 缓存与所属阅读器同生命周期，不用于并发解析
type TransferCache struct {
	functions map[transferKey]*pdfgo.TransferFunction
}

// transferKey 区分图形状态、网屏覆盖函数及输出设备
type transferKey struct {
	transfer *pdfgo.TransferFunction
	halftone *pdfgo.Halftone
	model    pdfgo.Name
}

// OutputColor 将合成结果映射到OFD输出，与保留的设备四色对象使用相同显示换算
// 入参: space 合成空间, values 非预乘分量
// 返回: [3]float64 显示颜色, error 校准颜色转换错误
func OutputColor(space *pdfgo.ColorSpace, values [4]float64) ([3]float64, error) {
	return space.SRGB(values[:space.Components()], "RelativeColorimetric")
}

// NormalBlend 判断混合模式是否为普通覆盖
// 入参: mode 混合模式
// 返回: bool 是否普通覆盖
func NormalBlend(mode pdfgo.Name) bool {
	return mode == "" || mode == "Normal" || mode == "Compatible"
}

// NativePaint 使用库层色料定义求值设备四色，不以备用色代替原生浓度
// 入参: paint 源画刷, space 设备四色空间, intent 渲染意图
// 返回: *pdfgo.Paint 原生画刷或nil, [4]bool 显式通道, error 色料定义错误
func NativePaint(paint pdfgo.Paint, space *pdfgo.ColorSpace, intent pdfgo.Name) (*pdfgo.Paint, [4]bool, error) {
	if paint.Colorant == nil {
		return nil, [4]bool{}, nil
	}
	if space == nil {
		return nil, [4]bool{}, fmt.Errorf("invalid native colorant device")
	}
	device, err := pdfgo.NewColorantDevice(space, nil)
	if err != nil {
		return nil, [4]bool{}, err
	}
	result, err := paint.Colorant.Space.ResolveInGroup(paint.Colorant.Tints, device, space, intent, false)
	if err != nil || len(result.Alternates) != 0 {
		return nil, [4]bool{}, err
	}
	return result.Process, result.ProcessMask, nil
}

// CompositeColor 将原始画刷变换到混合空间，渐变在源空间求值
// 入参: paint 画刷, point 页面坐标, space 混合空间, intent 渲染意图, conversion 设备转换函数
// 返回: [4]float64 混合分量, bool 是否着色, error 颜色错误
func CompositeColor(paint pdfgo.Paint, point pdfgo.Point, space *pdfgo.ColorSpace, intent pdfgo.Name, conversion pdfgo.ColorConversion) ([4]float64, bool, error) {
	if paint.Shading != nil {
		return [4]float64{}, false, &pdfgo.UnsupportedError{Feature: "local shading pattern compositing"}
	}
	if paint.Tiling != nil {
		return [4]float64{}, false, &pdfgo.UnsupportedError{Feature: "local tiling pattern compositing"}
	}
	var values [4]float64
	var source *pdfgo.ColorSpace
	if paint.Function != nil {
		g := paint.Function
		if g.Bounds != nil {
			inverse, ok := g.PatternMatrix.Inverse()
			if !ok {
				return values, false, fmt.Errorf("singular function shading bounds transform")
			}
			local := inverse.Apply(point)
			if local.X < g.Bounds.XMin || local.X > g.Bounds.XMax || local.Y < g.Bounds.YMin || local.Y > g.Bounds.YMax {
				return values, false, nil
			}
		}
		inverse, ok := g.Matrix.Inverse()
		if !ok {
			return values, false, fmt.Errorf("singular function shading transform")
		}
		local := inverse.Apply(point)
		source, intent = g.Space, g.Intent
		if local.X < g.Domain.XMin || local.X > g.Domain.XMax || local.Y < g.Domain.YMin || local.Y > g.Domain.YMax {
			if g.Background == nil {
				return values, false, nil
			}
			values = *g.Background
		} else {
			var err error
			values, err = g.ValuesAt(local)
			if err != nil {
				return values, false, err
			}
		}
	} else if paint.Axial != nil || paint.Radial != nil {
		var background *[4]float64
		var bounds *pdfgo.Rectangle
		var matrix pdfgo.Matrix
		if g := paint.Axial; g != nil {
			source, intent = g.Space, g.Intent
			background, bounds, matrix = g.Background, g.Bounds, g.Matrix
		} else {
			g := paint.Radial
			source, intent = g.Space, g.Intent
			background, bounds, matrix = g.Background, g.Bounds, g.Matrix
		}
		if bounds != nil {
			local := point
			if matrix != (pdfgo.Matrix{}) {
				inverse, ok := matrix.Inverse()
				if !ok {
					return values, false, fmt.Errorf("singular shading transform")
				}
				local = inverse.Apply(point)
			}
			if local.X < bounds.XMin || local.X > bounds.XMax || local.Y < bounds.YMin || local.Y > bounds.YMax {
				return values, false, nil
			}
		}
		t, visible := shadingPosition(paint, point)
		var err error
		if !visible {
			if background == nil {
				return values, false, nil
			}
			values = *background
		} else if paint.Axial != nil {
			values, err = paint.Axial.ValuesAt(t)
		} else {
			values, err = paint.Radial.ValuesAt(t)
		}
		if err != nil {
			return values, false, err
		}
	} else if paint.Space != nil {
		values, source = paint.Values, paint.Space
	} else if paint.HasCMYK {
		values, source = paint.CMYK, &pdfgo.ColorSpace{Model: "DeviceCMYK"}
	} else if paint.SourceSpace == "DeviceGray" {
		values[0], source = paint.RGB[0], &pdfgo.ColorSpace{Model: "DeviceGray"}
	} else {
		copy(values[:], paint.RGB[:])
		source = &pdfgo.ColorSpace{Model: "DeviceRGB"}
	}
	values, err := space.ConvertWith(values[:source.Components()], source, intent, conversion)
	return values, true, err
}

// CompositeInterpolate 按形状覆盖混合预乘颜色及累计透明度
// 入参: target 原像素与输出, source 替换像素, shape 覆盖率
// 返回: error 像素或覆盖率错误
func CompositeInterpolate(target *CompositePixel, source CompositePixel, shape float64) error {
	if shape >= 0 && shape <= 1 && target.Alpha >= 0 && target.Alpha <= 1 && target.Shape >= 0 && target.Shape <= 1 && target.Effect >= 0 && target.Effect <= 1 && source.Alpha >= 0 && source.Alpha <= 1 && source.Shape >= 0 && source.Shape <= 1 && source.Effect >= 0 && source.Effect <= 1 {
		invShape := 1 - shape
		tAlpha, sAlpha := target.Alpha, source.Alpha
		alpha := tAlpha*invShape + sAlpha*shape
		if alpha < 0 {
			alpha = 0
		} else if alpha > 1 {
			alpha = 1
		}
		if alpha != 0 {
			var values [4]float64
			for c := range 4 {
				var tp, sp float64
				if tAlpha != 0 {
					v := target.Values[c]
					if !(v >= 0 && v <= 1) {
						goto slow
					}
					tp = v * tAlpha
				}
				if sAlpha != 0 {
					v := source.Values[c]
					if !(v >= 0 && v <= 1) {
						goto slow
					}
					sp = v * sAlpha
				}
				out := (tp*invShape + sp*shape) / alpha
				if out < 0 {
					out = 0
				} else if out > 1 {
					out = 1
				}
				values[c] = out
			}
			target.Values = values
		}
		target.Alpha = alpha
		effect := target.Effect*invShape + source.Effect*shape
		if effect < 0 {
			effect = 0
		} else if effect > 1 {
			effect = 1
		}
		target.Effect = effect
		return nil
	}
slow:
	pixel := pdfgo.ColorantPixel{Values: target.Values[:], Alpha: target.Alpha, Shape: target.Shape, Effect: target.Effect}
	if err := pixel.Interpolate(pdfgo.ColorantPixel{Values: source.Values[:], Alpha: source.Alpha, Shape: source.Shape, Effect: source.Effect}, shape); err != nil {
		return err
	}
	target.Alpha, target.Effect = pixel.Alpha, pixel.Effect
	return nil
}

// CompositeKnockout 移除未覆盖区域的初始背景贡献，保留形状与不透明度差异
// 入参: target 累计组结果, initial 初始背景, source 单个对象合成结果
// 返回: error 像素错误
func CompositeKnockout(target *CompositePixel, initial, source CompositePixel) error {
	pixel := pdfgo.ColorantPixel{Values: target.Values[:], Alpha: target.Alpha, Shape: target.Shape, Effect: target.Effect}
	if err := pixel.Knockout(
		pdfgo.ColorantPixel{Values: initial.Values[:], Alpha: initial.Alpha, Shape: initial.Shape, Effect: initial.Effect},
		pdfgo.ColorantPixel{Values: source.Values[:], Alpha: source.Alpha, Shape: source.Shape, Effect: source.Effect},
	); err != nil {
		return err
	}
	target.Alpha, target.Effect, target.Shape = pixel.Alpha, pixel.Effect, pixel.Shape
	return nil
}

// CompositeKnockoutFast 按ISO 32000-1挖空公式合并单像素，仅对非法数值回退完整校验
// 入参: target 累计组结果, initial 初始背景, source 单个对象合成结果
// 返回: error 像素错误
func CompositeKnockoutFast(target *CompositePixel, initial, source CompositePixel) error {
	f := source.Shape
	if f == 0 && source.Effect == 0 {
		return nil
	}
	if !(f >= 0 && f <= 1 && target.Alpha >= 0 && target.Alpha <= 1 && target.Shape >= 0 && target.Shape <= 1 && target.Effect >= 0 && target.Effect <= 1 && initial.Alpha >= 0 && initial.Alpha <= 1 && initial.Shape >= 0 && initial.Shape <= 1 && initial.Effect >= 0 && initial.Effect <= 1 && source.Alpha >= 0 && source.Alpha <= 1 && source.Effect >= 0 && source.Effect <= f) {
		return CompositeKnockout(target, initial, source)
	}
	invF := 1 - f
	tAlpha, iAlpha, sAlpha := target.Alpha, initial.Alpha, source.Alpha
	alpha := tAlpha*invF + sAlpha - iAlpha*invF
	if alpha > 0 {
		var values [4]float64
		for c := range 4 {
			var tp, ip, sp float64
			if tAlpha != 0 {
				v := target.Values[c]
				if !(v >= 0 && v <= 1) {
					return CompositeKnockout(target, initial, source)
				}
				tp = v * tAlpha
			}
			if iAlpha != 0 {
				v := initial.Values[c]
				if !(v >= 0 && v <= 1) {
					return CompositeKnockout(target, initial, source)
				}
				ip = v * iAlpha
			}
			if sAlpha != 0 {
				v := source.Values[c]
				if !(v >= 0 && v <= 1) {
					return CompositeKnockout(target, initial, source)
				}
				sp = v * sAlpha
			}
			out := (tp*invF + sp - ip*invF) / alpha
			if out < 0 {
				out = 0
			} else if out > 1 {
				out = 1
			}
			values[c] = out
		}
		target.Values = values
	}
	if alpha < 0 {
		alpha = 0
	} else if alpha > 1 {
		alpha = 1
	}
	target.Alpha = alpha
	effect := target.Effect*invF + source.Effect
	if effect < 0 {
		effect = 0
	} else if effect > 1 {
		effect = 1
	}
	shape := target.Shape*invF + f
	if shape < 0 {
		shape = 0
	} else if shape > 1 {
		shape = 1
	}
	target.Effect = effect
	target.Shape = shape
	return nil
}

// validateCompositePixel 校验透明组像素分量与参数范围，零透明度不读取未定义颜色
// 入参: pixel 待校验像素, components 通道数量, checkShapeEffect 是否校验形状与有效透明度
// 返回: error 数值越界或非法错误
func validateCompositePixel(pixel CompositePixel, components int, checkShapeEffect bool) error {
	if checkShapeEffect && (!(pixel.Shape >= 0 && pixel.Shape <= 1) || !(pixel.Effect >= 0 && pixel.Effect <= 1)) {
		return fmt.Errorf("invalid colorant pixel")
	}
	if components == 0 || !(pixel.Alpha >= 0 && pixel.Alpha <= 1) {
		return fmt.Errorf("invalid colorant pixel")
	}
	if pixel.Alpha != 0 {
		for c := range components {
			v := pixel.Values[c]
			if !(v >= 0 && v <= 1) {
				return fmt.Errorf("invalid colorant pixel component")
			}
		}
	}
	return nil
}

// compositeValuesSame 比较前n个颜色分量是否完全一致，用于跨空间转换批内与跨批去重
// 入参: a 左颜色分量, b 右颜色分量, n 有效通道数
// 返回: bool 是否完全一致
func compositeValuesSame(a, b [4]float64, n int) bool {
	for k := range n {
		if a[k] != b[k] {
			return false
		}
	}
	return true
}

// compositePixelSame 按有效通道内联比较两个合成像素，避免通用大结构体逐字节比较
// 入参: a 左像素指针, b 右像素指针, n 有效通道数
// 返回: bool 是否一致
func compositePixelSame(a, b *CompositePixel, n int) bool {
	if a.Alpha != b.Alpha || a.Effect != b.Effect || a.Shape != b.Shape {
		return false
	}
	for k := range n {
		if a.Values[k] != b.Values[k] {
			return false
		}
	}
	return true
}

// compositePixelValidFast 快速检查像素标量及有效分量是否处于合法范围
// 入参: p 目标像素指针, n 有效通道数
// 返回: bool 是否合法
func compositePixelValidFast(p *CompositePixel, n int) bool {
	if !(p.Alpha >= 0 && p.Alpha <= 1 && p.Effect >= 0 && p.Effect <= 1 && p.Shape >= 0 && p.Shape <= 1) {
		return false
	}
	if p.Alpha == 0 {
		return true
	}
	for k := range n {
		v := p.Values[k]
		if !(v >= 0 && v <= 1) {
			return false
		}
	}
	return true
}

// compositePixelColorValidFast 快速检查像素透明度及有效色分量是否处于合法范围
// 入参: p 目标像素指针, n 有效通道数
// 返回: bool 是否合法
func compositePixelColorValidFast(p *CompositePixel, n int) bool {
	if !(p.Alpha >= 0 && p.Alpha <= 1) {
		return false
	}
	if p.Alpha == 0 {
		return true
	}
	for k := range n {
		v := p.Values[k]
		if !(v >= 0 && v <= 1) {
			return false
		}
	}
	return true
}

// blendLuminosity64 计算双精度非分离混合加色亮度
// 入参: c 加色分量
// 返回: float64 亮度值
func blendLuminosity64(c [4]float64) float64 {
	return .3*c[0] + .59*c[1] + .11*c[2]
}

// blendSaturation64 计算双精度非分离混合加色饱和度
// 入参: c 加色分量
// 返回: float64 饱和度
func blendSaturation64(c [4]float64) float64 {
	return math.Max(c[0], math.Max(c[1], c[2])) - math.Min(c[0], math.Min(c[1], c[2]))
}

// blendSetSaturation64 保持分量顺序调整双精度加色饱和度
// 入参: c 加色分量, saturation 目标饱和度
// 返回: [4]float64 调整后分量
func blendSetSaturation64(c [4]float64, saturation float64) [4]float64 {
	minimum := math.Min(c[0], math.Min(c[1], c[2]))
	span := blendSaturation64(c)
	for i := 0; i < 3; i++ {
		if span == 0 {
			c[i] = 0
		} else {
			c[i] = (c[i] - minimum) * saturation / span
		}
	}
	return c
}

// blendSetLuminosity64 按PDF规范调整双精度加色亮度并压缩超界分量
// 入参: c 加色分量, luminosity 目标亮度
// 返回: [4]float64 调整后分量
func blendSetLuminosity64(c [4]float64, luminosity float64) [4]float64 {
	delta := luminosity - blendLuminosity64(c)
	for i := 0; i < 3; i++ {
		c[i] += delta
	}
	minimum, maximum := math.Min(c[0], math.Min(c[1], c[2])), math.Max(c[0], math.Max(c[1], c[2]))
	if minimum < 0 {
		for i := 0; i < 3; i++ {
			c[i] = luminosity + (c[i]-luminosity)*luminosity/(luminosity-minimum)
		}
	}
	if maximum > 1 {
		for i := 0; i < 3; i++ {
			c[i] = luminosity + (c[i]-luminosity)*(1-luminosity)/(maximum-luminosity)
		}
	}
	return c
}

// separableBlend64 计算双精度可分离混合单通道结果
// 入参: backdrop 背景分量, source 源分量, mode 混合模式
// 返回: float64 混合分量
func separableBlend64(backdrop, source float64, mode pdfgo.Name) float64 {
	switch mode {
	case "Multiply":
		return backdrop * source
	case "Screen":
		return backdrop + source - backdrop*source
	case "Overlay":
		if backdrop <= .5 {
			return 2 * backdrop * source
		}
		return 1 - 2*(1-backdrop)*(1-source)
	case "Darken":
		return math.Min(backdrop, source)
	case "Lighten":
		return math.Max(backdrop, source)
	case "ColorDodge":
		if backdrop == 0 {
			return 0
		}
		if source == 1 {
			return 1
		}
		return math.Min(1, backdrop/(1-source))
	case "ColorBurn":
		if backdrop == 1 {
			return 1
		}
		if source == 0 {
			return 0
		}
		return 1 - math.Min(1, (1-backdrop)/source)
	case "HardLight":
		if source <= .5 {
			return 2 * backdrop * source
		}
		return 1 - 2*(1-backdrop)*(1-source)
	case "SoftLight":
		if source <= .5 {
			return backdrop - (1-2*source)*backdrop*(1-backdrop)
		}
		d := math.Sqrt(backdrop)
		if backdrop <= .25 {
			d = ((16*backdrop-12)*backdrop + 4) * backdrop
		}
		return backdrop + (2*source-1)*(d-backdrop)
	case "Difference":
		return math.Abs(backdrop - source)
	case "Exclusion":
		return backdrop + source - 2*backdrop*source
	}
	return source
}

// blendColorSpace64 按PDF透明规范计算已校验双精度分量的同空间混合结果
// 入参: model 颜色空间模型名, comps 通道数, backdrop 背景分量, source 源分量, mode 混合模式
// 返回: [4]float64 混合分量
func blendColorSpace64(model pdfgo.Name, comps int, backdrop, source [4]float64, mode pdfgo.Name) [4]float64 {
	if NormalBlend(mode) {
		return source
	}
	if mode == "Hue" || mode == "Saturation" || mode == "Color" || mode == "Luminosity" {
		if model == "DeviceGray" {
			if mode == "Luminosity" {
				return source
			}
			return backdrop
		}
		b, c := backdrop, source
		if model == "DeviceCMYK" {
			for i := 0; i < 3; i++ {
				b[i], c[i] = 1-b[i], 1-c[i]
			}
		}
		result := b
		switch mode {
		case "Hue":
			result = blendSetLuminosity64(blendSetSaturation64(c, blendSaturation64(b)), blendLuminosity64(b))
		case "Saturation":
			result = blendSetLuminosity64(blendSetSaturation64(b, blendSaturation64(c)), blendLuminosity64(b))
		case "Color":
			result = blendSetLuminosity64(c, blendLuminosity64(b))
		case "Luminosity":
			result = blendSetLuminosity64(b, blendLuminosity64(c))
		}
		if model == "DeviceCMYK" {
			for i := 0; i < 3; i++ {
				result[i] = 1 - result[i]
			}
			result[3] = backdrop[3]
			if mode == "Luminosity" {
				result[3] = source[3]
			}
		}
		return result
	}
	var result [4]float64
	if model == "DeviceCMYK" {
		for i := range comps {
			result[i] = 1 - separableBlend64(1-backdrop[i], 1-source[i], mode)
		}
		return result
	}
	for i := range comps {
		result[i] = separableBlend64(backdrop[i], source[i], mode)
	}
	return result
}

// applyGroupBlend64 将已转换到父空间的非预乘组色按标准混合模式原地合成至目标像素
// 入参: cur 父组当前像素指针, src 源组非预乘分量, model 父空间模型名, comps 父空间通道数, effAlpha 有效不透明度, shape 组形状, bounded 是否受形状上界约束, mode 混合模式
func applyGroupBlend64(cur *CompositePixel, src [4]float64, model pdfgo.Name, comps int, effAlpha, shape float64, bounded bool, mode pdfgo.Name) {
	var combined float64
	if cur.Alpha == 0 {
		combined = effAlpha
		for k := range comps {
			cur.Values[k] = src[k]
		}
	} else if NormalBlend(mode) {
		if effAlpha == 1 {
			combined = 1
			for k := range comps {
				cur.Values[k] = src[k]
			}
		} else {
			invA := 1 - effAlpha
			combined = effAlpha + cur.Alpha*invA
			wB := invA * cur.Alpha
			for k := range comps {
				v := (wB*cur.Values[k] + effAlpha*src[k]) / combined
				if v < 0 {
					v = 0
				} else if v > 1 {
					v = 1
				}
				cur.Values[k] = v
			}
		}
	} else {
		blended := blendColorSpace64(model, comps, cur.Values, src, mode)
		ba := cur.Alpha
		combined = effAlpha + ba*(1-effAlpha)
		invSrc := 1 - effAlpha
		invBg := 1 - ba
		for k := range comps {
			if effAlpha == 1 && blended[k] == src[k] {
				cur.Values[k] = src[k]
				continue
			}
			v := (invSrc*ba*cur.Values[k] + effAlpha*(invBg*src[k]+ba*blended[k])) / combined
			if v < 0 {
				v = 0
			} else if v > 1 {
				v = 1
			}
			cur.Values[k] = v
		}
	}
	cur.Alpha = combined
	eff := effAlpha + cur.Effect*(1-effAlpha)
	shp := shape + cur.Shape*(1-shape)
	if bounded && eff > shp {
		eff = shp
	}
	cur.Effect = eff
	cur.Shape = shp
}

// CompositeGroupRegion 在组覆盖区域合成像素，保留原栅格及形状贡献
// 入参: ctx 取消上下文, pixels 父组输出, initial 初始背景，nil表示全零隔离初始背景, result 组结果, stride 行跨度, region 覆盖区域, space 组空间, parent 父空间, opacity 组不透明度, mask 蒙版, mode 混合模式, intent 渲染意图, conversion 设备转换函数
// 返回: error 缓冲、区域、颜色或混合错误
func CompositeGroupRegion(ctx context.Context, pixels, initial, result []CompositePixel, stride int, region image.Rectangle, space, parent *pdfgo.ColorSpace, opacity float64, mask []float64, mode, intent pdfgo.Name, conversion pdfgo.ColorConversion) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if initial != nil && len(pixels) != len(initial) || len(pixels) != len(result) || mask != nil && len(mask) != len(pixels) {
		return fmt.Errorf("invalid PDF transparency group buffers")
	}
	if stride <= 0 || region.Min.X < 0 || region.Min.Y < 0 || region.Max.X > stride || !region.Empty() && region.Max.Y > len(pixels)/stride {
		return fmt.Errorf("invalid PDF transparency group region")
	}
	group, destination := pdfgo.ColorantGroup{Space: space}, pdfgo.ColorantGroup{Space: parent}
	compositor, err := destination.PrepareGroup(&group, mode, intent, conversion)
	if err != nil {
		return err
	}
	if region.Empty() {
		return nil
	}
	components, parentComponents := space.Components(), parent.Components()
	sameSpace := space.Equal(parent)
	sameFast := sameSpace && components > 0 && components <= 4
	var converter pdfgo.ColorConverter
	var batch *groupConvertBatch
	crossFast := false
	if !sameSpace && components > 0 && components <= 4 && parentComponents > 0 && parentComponents <= 4 {
		if conv, convErr := parent.PrepareConversion(space, intent, conversion); convErr == nil {
			converter = conv
			batch = groupConvertBatchPool.Get().(*groupConvertBatch)
			defer groupConvertBatchPool.Put(batch)
			crossFast = true
		}
	}
	parentModel := parent.Model
	var target pdfgo.ColorantPixel
	var zero, cg, src, convCacheSrc, convCacheDst, lastBatchSrc [4]float64
	var zeroPixel CompositePixel
	var previous, previousInitial, previousResult, composed CompositePixel
	var previousAlpha float64
	ready := false
	hasConvCache := false
	fallbackOne := func(i int, alpha float64) error {
		pixel := &result[i]
		cur := &pixels[i]
		init := &zeroPixel
		if initial != nil {
			init = &initial[i]
		}
		if ready && alpha == previousAlpha && compositePixelSame(pixel, &previousResult, components) && compositePixelSame(cur, &previous, parentComponents) && compositePixelSame(init, &previousInitial, components) {
			*cur = composed
			return nil
		}
		previous, previousInitial, previousResult, previousAlpha = *cur, *init, *pixel, alpha
		target.Values = cur.Values[:parentComponents]
		target.Alpha = cur.Alpha
		target.Shape = cur.Shape
		target.Effect = cur.Effect
		var initPixel pdfgo.ColorantPixel
		if initial != nil {
			initPixel = pdfgo.ColorantPixel{Values: init.Values[:components], Alpha: init.Alpha, Shape: init.Shape, Effect: init.Effect}
		} else {
			initPixel = pdfgo.ColorantPixel{Values: zero[:components]}
		}
		resPixel := pdfgo.ColorantPixel{Values: pixel.Values[:components], Alpha: pixel.Alpha, Shape: pixel.Shape, Effect: pixel.Effect}
		if !sameSpace && init.Alpha != 0 {
			if err := validateCompositePixel(*init, components, false); err != nil {
				return err
			}
			if err := validateCompositePixel(*pixel, components, true); err != nil {
				return err
			}
			initPixel = pdfgo.ColorantPixel{Values: zero[:components]}
			if pixel.Effect == 0 {
				resPixel = pdfgo.ColorantPixel{Values: zero[:components], Shape: pixel.Shape}
			} else {
				for k := range components {
					var rp float64
					if pixel.Alpha != 0 {
						rp = pixel.Values[k] * pixel.Alpha
					}
					v := (rp - init.Values[k]*init.Alpha*(1-pixel.Effect)) / pixel.Effect
					if v < 0 {
						v = 0
					} else if v > 1 {
						v = 1
					}
					cg[k] = v
				}
				resPixel = pdfgo.ColorantPixel{Values: cg[:components], Alpha: pixel.Effect, Shape: pixel.Shape, Effect: pixel.Effect}
			}
		}
		if err := compositor.Composite(&target, initPixel, resPixel, alpha); err != nil {
			return err
		}
		cur.Alpha, cur.Effect, cur.Shape = target.Alpha, target.Effect, target.Shape
		composed, ready = *cur, true
		return nil
	}
	flushCrossBatch := func(bn, un int) error {
		if bn == 0 {
			return nil
		}
		if err := converter.ConvertSlice(batch.dst[:un*parentComponents], batch.src[:un*components]); err != nil {
			for k := range bn {
				idx := batch.idx[k]
				a := opacity
				if mask != nil {
					a *= mask[idx]
				}
				if ferr := fallbackOne(idx, a); ferr != nil {
					return ferr
				}
			}
			return nil
		}
		lastValid := false
		var lastDst [4]float64
		for k := range bn {
			var dstVals [4]float64
			u := batch.uniqIdx[k]
			off := u * parentComponents
			valid := true
			for c := range parentComponents {
				v := batch.dst[off+c]
				if !(v >= 0 && v <= 1) {
					valid = false
					break
				}
				dstVals[c] = v
			}
			idx := batch.idx[k]
			if !valid {
				a := opacity
				if mask != nil {
					a *= mask[idx]
				}
				if ferr := fallbackOne(idx, a); ferr != nil {
					return ferr
				}
				continue
			}
			applyGroupBlend64(&pixels[idx], dstVals, parentModel, parentComponents, batch.eff[k], batch.shape[k], batch.bounded[k], mode)
			if u == un-1 {
				lastDst = dstVals
				lastValid = true
			}
		}
		if lastValid {
			convCacheSrc = lastBatchSrc
			convCacheDst = lastDst
			hasConvCache = true
		}
		return nil
	}
	for y := region.Min.Y; y < region.Max.Y; y++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		rowStart, rowEnd := y*stride+region.Min.X, y*stride+region.Max.X
		for chunk := rowStart; chunk < rowEnd; chunk += compositeCancelInterval {
			if chunk > rowStart {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			end := min(chunk+compositeCancelInterval, rowEnd)
			bn, un := 0, 0
			for i := chunk; i < end; i++ {
				alpha := opacity
				if mask != nil {
					alpha *= mask[i]
				}
				pixel := &result[i]
				cur := &pixels[i]
				init := &zeroPixel
				if initial != nil {
					init = &initial[i]
				}
				if pixel.Effect == 0 && pixel.Shape == 0 && pixel.Alpha == 0 && init.Alpha == 0 && alpha >= 0 && alpha <= 1 && ((cur.Alpha == 0 && cur.Effect == 0 && cur.Shape == 0) || compositePixelValidFast(cur, parentComponents)) {
					continue
				}
				if (sameFast || crossFast) && alpha >= 0 && alpha <= 1 && compositePixelValidFast(cur, parentComponents) && compositePixelValidFast(pixel, components) && (initial == nil || compositePixelColorValidFast(init, components)) {
					effAlpha := pixel.Effect * alpha
					if effAlpha == 0 {
						cur.Shape += pixel.Shape * (1 - cur.Shape)
						continue
					}
					if init.Alpha == 0 && pixel.Alpha == pixel.Effect {
						src = pixel.Values
					} else {
						invEff := 1 - pixel.Effect
						for k := range components {
							var rp, ip float64
							if pixel.Alpha != 0 {
								rp = pixel.Values[k] * pixel.Alpha
							}
							if init.Alpha != 0 {
								ip = init.Values[k] * init.Alpha
							}
							v := (rp - ip*invEff) / pixel.Effect
							if v < 0 {
								v = 0
							} else if v > 1 {
								v = 1
							}
							src[k] = v
						}
					}
					bounded := cur.Effect <= cur.Shape && pixel.Effect <= pixel.Shape
					if sameFast {
						applyGroupBlend64(cur, src, parentModel, components, effAlpha, pixel.Shape, bounded, mode)
						continue
					}
					if bn == 0 && hasConvCache && compositeValuesSame(src, convCacheSrc, components) {
						applyGroupBlend64(cur, convCacheDst, parentModel, parentComponents, effAlpha, pixel.Shape, bounded, mode)
						continue
					}
					var u int
					if un > 0 && compositeValuesSame(src, lastBatchSrc, components) {
						u = un - 1
					} else {
						u = un
						off := un * components
						for k := range components {
							batch.src[off+k] = src[k]
						}
						lastBatchSrc = src
						un++
					}
					batch.uniqIdx[bn] = u
					batch.idx[bn] = i
					batch.eff[bn] = effAlpha
					batch.shape[bn] = pixel.Shape
					batch.bounded[bn] = bounded
					bn++
					continue
				}
				if bn > 0 {
					if err := flushCrossBatch(bn, un); err != nil {
						return err
					}
					bn, un = 0, 0
				}
				if err := fallbackOne(i, alpha); err != nil {
					return err
				}
			}
			if bn > 0 {
				if err := flushCrossBatch(bn, un); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// CompositePaintOver 以兼容叠印计算零色料分量，再应用对象混合模式
// 入参: backdrop 背景及输出, source 源分量, alpha 源透明度, space 混合空间, mode 混合模式, compatible 是否保留零色料背景, marked 原生过程通道，nil使用普通空间
// 返回: error 未支持的混合模式
func CompositePaintOver(backdrop *CompositePixel, source [4]float64, alpha float64, space *pdfgo.ColorSpace, mode pdfgo.Name, compatible bool, marked *[4]bool) error {
	if !compatible && marked == nil {
		return compositeOver(backdrop, source, alpha, space, mode)
	}
	if alpha == 0 {
		return nil
	}
	mask := PaintChannels(source, compatible, marked)
	values, combined, err := space.CompositeOverprint(backdrop.Values[:space.Components()], source[:space.Components()], backdrop.Alpha, alpha, mode, mask[:space.Components()])
	if err != nil {
		return err
	}
	copy(backdrop.Values[:space.Components()], values[:space.Components()])
	backdrop.Alpha = combined
	backdrop.Effect = alpha + backdrop.Effect*(1-alpha)
	return nil
}

// compositeOver 按PDF透明模型合成源颜色，四色混合使用分量补色
// 入参: backdrop 背景及输出, source 源分量, alpha 源透明度, space 混合空间, mode 混合模式
// 返回: error 未支持的混合模式
func compositeOver(backdrop *CompositePixel, source [4]float64, alpha float64, space *pdfgo.ColorSpace, mode pdfgo.Name) error {
	if alpha == 0 {
		return nil
	}
	if NormalBlend(mode) && alpha > 0 && alpha <= 1 && backdrop.Alpha >= 0 && backdrop.Alpha <= 1 {
		components := space.Components()
		if components > 0 && components <= 4 {
			ba := backdrop.Alpha
			if ba == 0 || alpha == 1 {
				for i := range components {
					v := source[i]
					if !(v >= 0 && v <= 1) {
						goto slow
					}
				}
				for i := range components {
					backdrop.Values[i] = source[i]
				}
				backdrop.Alpha = alpha
				backdrop.Effect = alpha + backdrop.Effect*(1-alpha)
				return nil
			}
			invA := 1 - alpha
			combined := alpha + ba*invA
			wB := ba * invA / combined
			wS := alpha / combined
			for i := range components {
				bv, sv := backdrop.Values[i], source[i]
				if !(bv >= 0 && bv <= 1 && sv >= 0 && sv <= 1) {
					goto slow
				}
			}
			for i := range components {
				v := backdrop.Values[i]*wB + source[i]*wS
				if v < 0 {
					v = 0
				} else if v > 1 {
					v = 1
				}
				backdrop.Values[i] = v
			}
			if combined > 1 {
				combined = 1
			}
			backdrop.Alpha = combined
			effect := alpha + backdrop.Effect*invA
			if effect > 1 {
				effect = 1
			}
			backdrop.Effect = effect
			return nil
		}
	}
slow:
	values, combined, err := space.Composite(backdrop.Values[:space.Components()], source[:space.Components()], backdrop.Alpha, alpha, mode)
	if err != nil {
		return err
	}
	copy(backdrop.Values[:space.Components()], values[:space.Components()])
	backdrop.Alpha = combined
	backdrop.Effect = alpha + backdrop.Effect*(1-alpha)
	return nil
}

// ParseBlendMode32 将PDF混合模式名称预映射为紧凑整型枚举
// 入参: mode PDF混合模式名
// 返回: BlendMode32 混合模式枚举
func ParseBlendMode32(mode pdfgo.Name) BlendMode32 {
	switch mode {
	case "", "Normal", "Compatible":
		return BlendNormal32
	case "Multiply":
		return BlendMultiply32
	case "Screen":
		return BlendScreen32
	case "Darken":
		return BlendDarken32
	case "Lighten":
		return BlendLighten32
	case "Difference":
		return BlendDifference32
	case "Exclusion":
		return BlendExclusion32
	case "ColorDodge":
		return BlendColorDodge32
	case "ColorBurn":
		return BlendColorBurn32
	case "HardLight":
		return BlendHardLight32
	case "Overlay":
		return BlendOverlay32
	case "SoftLight":
		return BlendSoftLight32
	default:
		return BlendOther32
	}
}

// blendSeparableCode32 按整型枚举执行ISO 32000-1表136单精度可分离混合函数
// 入参: code 可分离混合枚举, b 背景分量, s 源分量
// 返回: float32 混合分量
func blendSeparableCode32(code BlendMode32, b, s float32) float32 {
	switch code {
	case BlendMultiply32:
		return b * s
	case BlendScreen32:
		return b + s - b*s
	case BlendDarken32:
		return min(b, s)
	case BlendLighten32:
		return max(b, s)
	case BlendDifference32:
		if b > s {
			return b - s
		}
		return s - b
	case BlendExclusion32:
		return b + s - 2*b*s
	case BlendColorDodge32:
		if b == 0 {
			return 0
		}
		if s >= 1 {
			return 1
		}
		return min(b/(1-s), 1)
	case BlendColorBurn32:
		if b >= 1 {
			return 1
		}
		if s == 0 {
			return 0
		}
		return max(1-(1-b)/s, 0)
	case BlendHardLight32:
		if s <= 0.5 {
			return b * (2 * s)
		}
		s2 := 2*s - 1
		return b + s2 - b*s2
	case BlendOverlay32:
		if b <= 0.5 {
			return s * (2 * b)
		}
		b2 := 2*b - 1
		return s + b2 - s*b2
	case BlendSoftLight32:
		if s <= 0.5 {
			return b - (1-2*s)*b*(1-b)
		}
		var d float32
		if b <= 0.25 {
			d = ((16*b-12)*b + 4) * b
		} else {
			d = float32(math.Sqrt(float64(b)))
		}
		return b + (2*s-1)*(d-b)
	default:
		return s
	}
}

// clamp01f32 无分支将单精度分量截断至合法单位区间
// 入参: v 输入分量
// 返回: float32 截断结果
func clamp01f32(v float32) float32 {
	if !(v > 0) {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// clampRangef32 使用简单边界比较将单精度分量截断至闭区间[lo,hi]
// 入参: v 输入分量, lo 下界, hi 上界
// 返回: float32 截断结果
func clampRangef32(v, lo, hi float32) float32 {
	if !(v > lo) {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// quantize255f32 将单位区间单精度分量快速四舍五入量化为8位整数
// 入参: v 输入分量
// 返回: uint32 0至255整数值
func quantize255f32(v float32) uint32 {
	if !(v > 0) {
		return 0
	}
	if v >= 1 {
		return 255
	}
	return uint32(v*255 + 0.5)
}

// quantizeScaled255f32 将已乘255缩放因子的单精度分量快速量化为8位整数
// 入参: v 已缩放分量
// 返回: uint32 0至255整数值
func quantizeScaled255f32(v float32) uint32 {
	if !(v > 0) {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint32(v + 0.5)
}

// blendPremulRGB32 对预乘背景像素执行指定PDF混合模式合成，返回更新后的预乘颜色与不透明度
// 入参: pr 背景预乘红, pg 背景预乘绿, pb 背景预乘蓝, ba 背景不透明度, sr 源红, sg 源绿, sb 源蓝, alpha 源不透明度, space 混合空间, mode 混合模式名, code 预映射混合枚举
// 返回: float32 输出预乘红, float32 输出预乘绿, float32 输出预乘蓝, float32 输出不透明度, error 未支持混合模式错误
func blendPremulRGB32(pr, pg, pb, ba, sr, sg, sb, alpha float32, space *pdfgo.ColorSpace, mode pdfgo.Name, code BlendMode32) (float32, float32, float32, float32, error) {
	if ba <= 0 {
		return sr * alpha, sg * alpha, sb * alpha, alpha, nil
	}
	invA := 1 - alpha
	outA := alpha + ba*invA
	aInvBa := alpha * (1 - ba)
	switch code {
	case BlendMultiply32:
		return pr*(invA+alpha*sr) + aInvBa*sr, pg*(invA+alpha*sg) + aInvBa*sg, pb*(invA+alpha*sb) + aInvBa*sb, outA, nil
	case BlendScreen32:
		return pr + alpha*sr*(1-pr), pg + alpha*sg*(1-pg), pb + alpha*sb*(1-pb), outA, nil
	case BlendDarken32:
		mr, mg, mb := pr, pg, pb
		if v := ba * sr; v < mr {
			mr = v
		}
		if v := ba * sg; v < mg {
			mg = v
		}
		if v := ba * sb; v < mb {
			mb = v
		}
		return invA*pr + aInvBa*sr + alpha*mr, invA*pg + aInvBa*sg + alpha*mg, invA*pb + aInvBa*sb + alpha*mb, outA, nil
	case BlendLighten32:
		mr, mg, mb := pr, pg, pb
		if v := ba * sr; v > mr {
			mr = v
		}
		if v := ba * sg; v > mg {
			mg = v
		}
		if v := ba * sb; v > mb {
			mb = v
		}
		return invA*pr + aInvBa*sr + alpha*mr, invA*pg + aInvBa*sg + alpha*mg, invA*pb + aInvBa*sb + alpha*mb, outA, nil
	case BlendDifference32:
		dr := pr - ba*sr
		if dr < 0 {
			dr = -dr
		}
		dg := pg - ba*sg
		if dg < 0 {
			dg = -dg
		}
		db := pb - ba*sb
		if db < 0 {
			db = -db
		}
		return invA*pr + aInvBa*sr + alpha*dr, invA*pg + aInvBa*sg + alpha*dg, invA*pb + aInvBa*sb + alpha*db, outA, nil
	case BlendExclusion32:
		return pr + alpha*sr*(1-2*pr), pg + alpha*sg*(1-2*pg), pb + alpha*sb*(1-2*pb), outA, nil
	}
	invBa := 1 / ba
	cbR := clamp01f32(pr * invBa)
	cbG := clamp01f32(pg * invBa)
	cbB := clamp01f32(pb * invBa)
	if code < BlendOther32 {
		mr := blendSeparableCode32(code, cbR, sr)
		mg := blendSeparableCode32(code, cbG, sg)
		mb := blendSeparableCode32(code, cbB, sb)
		aBa := alpha * ba
		return clampRangef32(invA*pr+aInvBa*sr+aBa*mr, 0, outA), clampRangef32(invA*pg+aInvBa*sg+aBa*mg, 0, outA), clampRangef32(invA*pb+aInvBa*sb+aBa*mb, 0, outA), outA, nil
	}
	comp := space.Components()
	var bArr, sArr [4]float64
	bArr[0], bArr[1], bArr[2] = float64(cbR), float64(cbG), float64(cbB)
	sArr[0], sArr[1], sArr[2] = float64(sr), float64(sg), float64(sb)
	values, combined, err := space.Composite(bArr[:comp], sArr[:comp], float64(ba), float64(alpha), mode)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	c32 := float32(combined)
	r32 := float32(values[0]) * c32
	if comp >= 3 {
		return r32, float32(values[1]) * c32, float32(values[2]) * c32, c32, nil
	}
	return r32, r32, r32, c32, nil
}

// CompositeOverRGBA32F 在16字节预乘单精度像素上执行单像素混合
// 入参: backdrop 预乘背景及输出像素, sr 源红或灰分量, sg 源绿分量, sb 源蓝分量, alpha 源不透明度, space 混合空间, mode 混合模式名, code 预映射混合枚举
// 返回: error 未支持的混合模式错误
func CompositeOverRGBA32F(backdrop *RGBA32F, sr, sg, sb, alpha float32, space *pdfgo.ColorSpace, mode pdfgo.Name, code BlendMode32) error {
	if alpha <= 0 {
		return nil
	}
	if alpha > 1 {
		alpha = 1
	}
	if code == BlendNormal32 {
		invA := 1 - alpha
		backdrop.R = sr*alpha + backdrop.R*invA
		backdrop.G = sg*alpha + backdrop.G*invA
		backdrop.B = sb*alpha + backdrop.B*invA
		backdrop.A = alpha + backdrop.A*invA
		return nil
	}
	r, g, b, a, err := blendPremulRGB32(backdrop.R, backdrop.G, backdrop.B, backdrop.A, sr, sg, sb, alpha, space, mode, code)
	if err != nil {
		return err
	}
	backdrop.R, backdrop.G, backdrop.B, backdrop.A = r, g, b, a
	return nil
}

// CompositeOverRGBA32FSpan 在16字节预乘扫描线上执行外提无分支恒定颜色批量合成
// 入参: dst 预乘目标扫描线, covRow 可选RGBA覆盖行，nil表示满覆盖, maskRow 可选单精度软蒙版行, sr 源红或灰分量, sg 源绿分量, sb 源蓝分量, paintAlpha 画刷不透明度, space 混合空间, mode 混合模式名, code 预映射混合枚举
// 返回: bool 本行是否存在非零覆盖, error 未支持混合模式错误
func CompositeOverRGBA32FSpan(dst []RGBA32F, covRow []byte, maskRow []float32, sr, sg, sb, paintAlpha float32, space *pdfgo.ColorSpace, mode pdfgo.Name, code BlendMode32) (bool, error) {
	n := len(dst)
	if n == 0 {
		return false, nil
	}
	if paintAlpha <= 0 {
		return covRow == nil, nil
	}
	if paintAlpha > 1 {
		paintAlpha = 1
	}
	if code == BlendNormal32 {
		if covRow == nil {
			if maskRow == nil {
				if paintAlpha >= 1 {
					solid := RGBA32F{R: sr, G: sg, B: sb, A: 1}
					i := 0
					for ; i+4 <= n; i += 4 {
						dst[i], dst[i+1], dst[i+2], dst[i+3] = solid, solid, solid, solid
					}
					for ; i < n; i++ {
						dst[i] = solid
					}
					return true, nil
				}
				psr, psg, psb := sr*paintAlpha, sg*paintAlpha, sb*paintAlpha
				invA := 1 - paintAlpha
				i := 0
				for ; i+4 <= n; i += 4 {
					p0, p1, p2, p3 := &dst[i], &dst[i+1], &dst[i+2], &dst[i+3]
					p0.R, p0.G, p0.B, p0.A = psr+p0.R*invA, psg+p0.G*invA, psb+p0.B*invA, paintAlpha+p0.A*invA
					p1.R, p1.G, p1.B, p1.A = psr+p1.R*invA, psg+p1.G*invA, psb+p1.B*invA, paintAlpha+p1.A*invA
					p2.R, p2.G, p2.B, p2.A = psr+p2.R*invA, psg+p2.G*invA, psb+p2.B*invA, paintAlpha+p2.A*invA
					p3.R, p3.G, p3.B, p3.A = psr+p3.R*invA, psg+p3.G*invA, psb+p3.B*invA, paintAlpha+p3.A*invA
				}
				for ; i < n; i++ {
					p := &dst[i]
					p.R, p.G, p.B, p.A = psr+p.R*invA, psg+p.G*invA, psb+p.B*invA, paintAlpha+p.A*invA
				}
				return true, nil
			}
			i := 0
			for ; i+4 <= n; i += 4 {
				a0, a1, a2, a3 := paintAlpha*maskRow[i], paintAlpha*maskRow[i+1], paintAlpha*maskRow[i+2], paintAlpha*maskRow[i+3]
				i0, i1, i2, i3 := 1-a0, 1-a1, 1-a2, 1-a3
				p0, p1, p2, p3 := &dst[i], &dst[i+1], &dst[i+2], &dst[i+3]
				p0.R, p0.G, p0.B, p0.A = sr*a0+p0.R*i0, sg*a0+p0.G*i0, sb*a0+p0.B*i0, a0+p0.A*i0
				p1.R, p1.G, p1.B, p1.A = sr*a1+p1.R*i1, sg*a1+p1.G*i1, sb*a1+p1.B*i1, a1+p1.A*i1
				p2.R, p2.G, p2.B, p2.A = sr*a2+p2.R*i2, sg*a2+p2.G*i2, sb*a2+p2.B*i2, a2+p2.A*i2
				p3.R, p3.G, p3.B, p3.A = sr*a3+p3.R*i3, sg*a3+p3.G*i3, sb*a3+p3.B*i3, a3+p3.A*i3
			}
			for ; i < n; i++ {
				sa := paintAlpha * maskRow[i]
				invA := 1 - sa
				p := &dst[i]
				p.R, p.G, p.B, p.A = sr*sa+p.R*invA, sg*sa+p.G*invA, sb*sa+p.B*invA, sa+p.A*invA
			}
			return true, nil
		}
		touched := false
		if maskRow == nil {
			if paintAlpha >= 1 {
				solid := RGBA32F{R: sr, G: sg, B: sb, A: 1}
				for i := range n {
					aByte := covRow[4*i+3]
					if aByte == 0 {
						continue
					}
					touched = true
					if aByte == 255 {
						dst[i] = solid
						continue
					}
					sa := Inv255LUT32[aByte]
					invA := 1 - sa
					p := &dst[i]
					p.R, p.G, p.B, p.A = sr*sa+p.R*invA, sg*sa+p.G*invA, sb*sa+p.B*invA, sa+p.A*invA
				}
				return touched, nil
			}
			for i := range n {
				aByte := covRow[4*i+3]
				if aByte == 0 {
					continue
				}
				touched = true
				sa := Inv255LUT32[aByte] * paintAlpha
				invA := 1 - sa
				p := &dst[i]
				p.R, p.G, p.B, p.A = sr*sa+p.R*invA, sg*sa+p.G*invA, sb*sa+p.B*invA, sa+p.A*invA
			}
			return touched, nil
		}
		for i := range n {
			aByte := covRow[4*i+3]
			if aByte == 0 {
				continue
			}
			touched = true
			sa := Inv255LUT32[aByte] * paintAlpha * maskRow[i]
			if sa <= 0 {
				continue
			}
			invA := 1 - sa
			p := &dst[i]
			p.R, p.G, p.B, p.A = sr*sa+p.R*invA, sg*sa+p.G*invA, sb*sa+p.B*invA, sa+p.A*invA
		}
		return touched, nil
	}
	if code == BlendMultiply32 {
		touched := false
		if covRow == nil {
			touched = true
			if maskRow == nil {
				invA := 1 - paintAlpha
				kr, kg, kb := invA+paintAlpha*sr, invA+paintAlpha*sg, invA+paintAlpha*sb
				srA, sgA, sbA := paintAlpha*sr, paintAlpha*sg, paintAlpha*sb
				for i := range n {
					p := &dst[i]
					invDa := 1 - p.A
					p.R = p.R*kr + srA*invDa
					p.G = p.G*kg + sgA*invDa
					p.B = p.B*kb + sbA*invDa
					p.A = paintAlpha + p.A*invA
				}
				return true, nil
			}
			for i := range n {
				sa := paintAlpha * maskRow[i]
				if sa <= 0 {
					continue
				}
				if sa > 1 {
					sa = 1
				}
				invA := 1 - sa
				p := &dst[i]
				aInvDa := sa * (1 - p.A)
				p.R = p.R*(invA+sa*sr) + aInvDa*sr
				p.G = p.G*(invA+sa*sg) + aInvDa*sg
				p.B = p.B*(invA+sa*sb) + aInvDa*sb
				p.A = sa + p.A*invA
			}
			return true, nil
		}
		for i := range n {
			aByte := covRow[4*i+3]
			if aByte == 0 {
				continue
			}
			touched = true
			sa := Inv255LUT32[aByte] * paintAlpha
			if maskRow != nil {
				sa *= maskRow[i]
			}
			if sa <= 0 {
				continue
			}
			if sa > 1 {
				sa = 1
			}
			invA := 1 - sa
			p := &dst[i]
			aInvDa := sa * (1 - p.A)
			p.R = p.R*(invA+sa*sr) + aInvDa*sr
			p.G = p.G*(invA+sa*sg) + aInvDa*sg
			p.B = p.B*(invA+sa*sb) + aInvDa*sb
			p.A = sa + p.A*invA
		}
		return touched, nil
	}
	if code == BlendScreen32 {
		touched := false
		if covRow == nil {
			touched = true
			if maskRow == nil {
				invA := 1 - paintAlpha
				srA, sgA, sbA := paintAlpha*sr, paintAlpha*sg, paintAlpha*sb
				for i := range n {
					p := &dst[i]
					p.R += srA * (1 - p.R)
					p.G += sgA * (1 - p.G)
					p.B += sbA * (1 - p.B)
					p.A = paintAlpha + p.A*invA
				}
				return true, nil
			}
			for i := range n {
				sa := paintAlpha * maskRow[i]
				if sa <= 0 {
					continue
				}
				if sa > 1 {
					sa = 1
				}
				p := &dst[i]
				p.R += sa * sr * (1 - p.R)
				p.G += sa * sg * (1 - p.G)
				p.B += sa * sb * (1 - p.B)
				p.A = sa + p.A*(1-sa)
			}
			return true, nil
		}
		for i := range n {
			aByte := covRow[4*i+3]
			if aByte == 0 {
				continue
			}
			touched = true
			sa := Inv255LUT32[aByte] * paintAlpha
			if maskRow != nil {
				sa *= maskRow[i]
			}
			if sa <= 0 {
				continue
			}
			if sa > 1 {
				sa = 1
			}
			p := &dst[i]
			p.R += sa * sr * (1 - p.R)
			p.G += sa * sg * (1 - p.G)
			p.B += sa * sb * (1 - p.B)
			p.A = sa + p.A*(1-sa)
		}
		return touched, nil
	}
	touched := false
	for i := range n {
		var sa float32
		if covRow == nil {
			sa = paintAlpha
			touched = true
		} else {
			aByte := covRow[4*i+3]
			if aByte == 0 {
				continue
			}
			touched = true
			sa = Inv255LUT32[aByte] * paintAlpha
		}
		if maskRow != nil {
			sa *= maskRow[i]
		}
		if sa <= 0 {
			continue
		}
		if err := CompositeOverRGBA32F(&dst[i], sr, sg, sb, sa, space, mode, code); err != nil {
			return touched, err
		}
	}
	return touched, nil
}

// CompositeGroupRegionRGBA32F 在16字节预乘父缓冲与紧致隔离组缓冲间一步应用代数恒等消元合成
// 入参: ctx 取消上下文, dst 父预乘像素, dstStride 父行跨度, dstOff 子组在父缓冲的左上偏移, src 紧致隔离组结果, srcStride 子组行跨度, region 子组内脏矩形, space 混合空间, opacity 组不透明度, mask 可选单精度软蒙版, maskStride 蒙版行跨度, maskOff 蒙版左上偏移, mode 混合模式
// 返回: error 混合或取消错误
func CompositeGroupRegionRGBA32F(ctx context.Context, dst []RGBA32F, dstStride int, dstOff image.Point, src []RGBA32F, srcStride int, region image.Rectangle, space *pdfgo.ColorSpace, opacity float32, mask []float32, maskStride int, maskOff image.Point, mode pdfgo.Name) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if region.Empty() || opacity <= 0 {
		return nil
	}
	if opacity > 1 {
		opacity = 1
	}
	code := ParseBlendMode32(mode)
	if code == BlendNormal32 {
		if mask == nil {
			if opacity >= 1 {
				for y := region.Min.Y; y < region.Max.Y; y++ {
					if y&15 == 0 {
						if err := ctx.Err(); err != nil {
							return err
						}
					}
					dRow := dst[(dstOff.Y+y)*dstStride+dstOff.X:]
					sRow := src[y*srcStride:]
					x := region.Min.X
					for ; x+4 <= region.Max.X; x += 4 {
						d0, d1, d2, d3 := &dRow[x], &dRow[x+1], &dRow[x+2], &dRow[x+3]
						s0, s1, s2, s3 := sRow[x], sRow[x+1], sRow[x+2], sRow[x+3]
						i0, i1, i2, i3 := 1-s0.A, 1-s1.A, 1-s2.A, 1-s3.A
						d0.R, d0.G, d0.B, d0.A = s0.R+d0.R*i0, s0.G+d0.G*i0, s0.B+d0.B*i0, s0.A+d0.A*i0
						d1.R, d1.G, d1.B, d1.A = s1.R+d1.R*i1, s1.G+d1.G*i1, s1.B+d1.B*i1, s1.A+d1.A*i1
						d2.R, d2.G, d2.B, d2.A = s2.R+d2.R*i2, s2.G+d2.G*i2, s2.B+d2.B*i2, s2.A+d2.A*i2
						d3.R, d3.G, d3.B, d3.A = s3.R+d3.R*i3, s3.G+d3.G*i3, s3.B+d3.B*i3, s3.A+d3.A*i3
					}
					for ; x < region.Max.X; x++ {
						d := &dRow[x]
						s := sRow[x]
						invA := 1 - s.A
						d.R, d.G, d.B, d.A = s.R+d.R*invA, s.G+d.G*invA, s.B+d.B*invA, s.A+d.A*invA
					}
				}
				return nil
			}
			for y := region.Min.Y; y < region.Max.Y; y++ {
				if y&15 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				dRow := dst[(dstOff.Y+y)*dstStride+dstOff.X:]
				sRow := src[y*srcStride:]
				x := region.Min.X
				for ; x+4 <= region.Max.X; x += 4 {
					d0, d1, d2, d3 := &dRow[x], &dRow[x+1], &dRow[x+2], &dRow[x+3]
					s0, s1, s2, s3 := sRow[x], sRow[x+1], sRow[x+2], sRow[x+3]
					e0, e1, e2, e3 := s0.A*opacity, s1.A*opacity, s2.A*opacity, s3.A*opacity
					i0, i1, i2, i3 := 1-e0, 1-e1, 1-e2, 1-e3
					d0.R, d0.G, d0.B, d0.A = s0.R*opacity+d0.R*i0, s0.G*opacity+d0.G*i0, s0.B*opacity+d0.B*i0, e0+d0.A*i0
					d1.R, d1.G, d1.B, d1.A = s1.R*opacity+d1.R*i1, s1.G*opacity+d1.G*i1, s1.B*opacity+d1.B*i1, e1+d1.A*i1
					d2.R, d2.G, d2.B, d2.A = s2.R*opacity+d2.R*i2, s2.G*opacity+d2.G*i2, s2.B*opacity+d2.B*i2, e2+d2.A*i2
					d3.R, d3.G, d3.B, d3.A = s3.R*opacity+d3.R*i3, s3.G*opacity+d3.G*i3, s3.B*opacity+d3.B*i3, e3+d3.A*i3
				}
				for ; x < region.Max.X; x++ {
					d := &dRow[x]
					s := sRow[x]
					e := s.A * opacity
					invA := 1 - e
					d.R, d.G, d.B, d.A = s.R*opacity+d.R*invA, s.G*opacity+d.G*invA, s.B*opacity+d.B*invA, e+d.A*invA
				}
			}
			return nil
		}
		for y := region.Min.Y; y < region.Max.Y; y++ {
			if y&15 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			dRow := dst[(dstOff.Y+y)*dstStride+dstOff.X:]
			sRow := src[y*srcStride:]
			mRow := mask[(maskOff.Y+y)*maskStride+maskOff.X:]
			x := region.Min.X
			for ; x+4 <= region.Max.X; x += 4 {
				d0, d1, d2, d3 := &dRow[x], &dRow[x+1], &dRow[x+2], &dRow[x+3]
				s0, s1, s2, s3 := sRow[x], sRow[x+1], sRow[x+2], sRow[x+3]
				q0, q1, q2, q3 := opacity*mRow[x], opacity*mRow[x+1], opacity*mRow[x+2], opacity*mRow[x+3]
				e0, e1, e2, e3 := s0.A*q0, s1.A*q1, s2.A*q2, s3.A*q3
				i0, i1, i2, i3 := 1-e0, 1-e1, 1-e2, 1-e3
				d0.R, d0.G, d0.B, d0.A = s0.R*q0+d0.R*i0, s0.G*q0+d0.G*i0, s0.B*q0+d0.B*i0, e0+d0.A*i0
				d1.R, d1.G, d1.B, d1.A = s1.R*q1+d1.R*i1, s1.G*q1+d1.G*i1, s1.B*q1+d1.B*i1, e1+d1.A*i1
				d2.R, d2.G, d2.B, d2.A = s2.R*q2+d2.R*i2, s2.G*q2+d2.G*i2, s2.B*q2+d2.B*i2, e2+d2.A*i2
				d3.R, d3.G, d3.B, d3.A = s3.R*q3+d3.R*i3, s3.G*q3+d3.G*i3, s3.B*q3+d3.B*i3, e3+d3.A*i3
			}
			for ; x < region.Max.X; x++ {
				d := &dRow[x]
				s := sRow[x]
				q := opacity * mRow[x]
				e := s.A * q
				invA := 1 - e
				d.R, d.G, d.B, d.A = s.R*q+d.R*invA, s.G*q+d.G*invA, s.B*q+d.B*invA, e+d.A*invA
			}
		}
		return nil
	}
	for y := region.Min.Y; y < region.Max.Y; y++ {
		if y&15 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		dRow := dst[(dstOff.Y+y)*dstStride+dstOff.X:]
		sRow := src[y*srcStride:]
		var mRow []float32
		if mask != nil {
			mRow = mask[(maskOff.Y+y)*maskStride+maskOff.X:]
		}
		for x := region.Min.X; x < region.Max.X; x++ {
			s := sRow[x]
			if s.A <= 0 {
				continue
			}
			q := opacity
			if mRow != nil {
				q *= mRow[x]
			}
			effA := s.A * q
			if effA <= 0 {
				continue
			}
			invS := 1 / s.A
			if err := CompositeOverRGBA32F(&dRow[x], clamp01f32(s.R*invS), clamp01f32(s.G*invS), clamp01f32(s.B*invS), effA, space, mode, code); err != nil {
				return err
			}
		}
	}
	return nil
}

// clearTileOutsideNRGBA 清零瓦片在脏矩形之外的目标NRGBA像素区域
// 入参: output 目标NRGBA图像, tileX 块左偏移, tileY 块上偏移, tileW 块宽, tileH 块高, dirty 有效脏矩形
func clearTileOutsideNRGBA(output *image.NRGBA, tileX, tileY, tileW, tileH int, dirty image.Rectangle) {
	if dirty.Empty() {
		for ry := range tileH {
			row := output.Pix[(tileY+ry)*output.Stride+tileX*4 : (tileY+ry)*output.Stride+(tileX+tileW)*4]
			clear(row)
		}
		return
	}
	for ry := 0; ry < dirty.Min.Y; ry++ {
		row := output.Pix[(tileY+ry)*output.Stride+tileX*4 : (tileY+ry)*output.Stride+(tileX+tileW)*4]
		clear(row)
	}
	for ry := dirty.Max.Y; ry < tileH; ry++ {
		row := output.Pix[(tileY+ry)*output.Stride+tileX*4 : (tileY+ry)*output.Stride+(tileX+tileW)*4]
		clear(row)
	}
	if dirty.Min.X > 0 || dirty.Max.X < tileW {
		for ry := dirty.Min.Y; ry < dirty.Max.Y; ry++ {
			base := (tileY+ry)*output.Stride + tileX*4
			if dirty.Min.X > 0 {
				clear(output.Pix[base : base+dirty.Min.X*4])
			}
			if dirty.Max.X < tileW {
				clear(output.Pix[base+dirty.Max.X*4 : base+tileW*4])
			}
		}
	}
}

// CompositeWriteTileOutputRGBA32F 将16字节预乘单精度合成块按脏矩形量化写入NRGBA输出图像
// 入参: pixels 预乘块像素, stride 块行跨度, dirty 块内有效脏矩形, output 目标NRGBA图像, tileX 块左偏移, tileY 块上偏移, tileW 块宽, tileH 块高, gray 是否单通道灰度, flatten 是否平铺白底, zeroOutside 是否需清零未覆写脏缓冲像素
func CompositeWriteTileOutputRGBA32F(pixels []RGBA32F, stride int, dirty image.Rectangle, output *image.NRGBA, tileX, tileY, tileW, tileH int, gray, flatten, zeroOutside bool) {
	if tileW <= 0 || tileH <= 0 {
		return
	}
	if zeroOutside {
		clearTileOutsideNRGBA(output, tileX, tileY, tileW, tileH, dirty)
	}
	if dirty.Empty() {
		return
	}
	if !gray && flatten {
		span := dirty.Max.X - dirty.Min.X
		if zeroOutside {
			for ry := dirty.Min.Y; ry < dirty.Max.Y; ry++ {
				srcRow := pixels[ry*stride+dirty.Min.X : ry*stride+dirty.Max.X]
				pixOff := (tileY+ry)*output.Stride + (tileX+dirty.Min.X)*4
				pixRow := output.Pix[pixOff : pixOff+span*4]
				zStart := -1
				for i := range srcRow {
					p := srcRow[i]
					if p.A <= 0 {
						if zStart < 0 {
							zStart = i
						}
						continue
					}
					if zStart >= 0 {
						clear(pixRow[zStart*4 : i*4])
						zStart = -1
					}
					invA := 1 - p.A
					r := quantize255f32(p.R + invA)
					g := quantize255f32(p.G + invA)
					b := quantize255f32(p.B + invA)
					off := i * 4
					pixRow[off+3] = 0xff
					pixRow[off] = byte(r)
					pixRow[off+1] = byte(g)
					pixRow[off+2] = byte(b)
				}
				if zStart >= 0 {
					clear(pixRow[zStart*4 : span*4])
				}
			}
			return
		}
		for ry := dirty.Min.Y; ry < dirty.Max.Y; ry++ {
			srcRow := pixels[ry*stride+dirty.Min.X : ry*stride+dirty.Max.X]
			pixOff := (tileY+ry)*output.Stride + (tileX+dirty.Min.X)*4
			pixRow := output.Pix[pixOff : pixOff+span*4]
			for i := range srcRow {
				p := srcRow[i]
				if p.A <= 0 {
					continue
				}
				invA := 1 - p.A
				r := quantize255f32(p.R + invA)
				g := quantize255f32(p.G + invA)
				b := quantize255f32(p.B + invA)
				off := i * 4
				pixRow[off+3] = 0xff
				pixRow[off] = byte(r)
				pixRow[off+1] = byte(g)
				pixRow[off+2] = byte(b)
			}
		}
		return
	}
	if !gray && !flatten {
		for ry := dirty.Min.Y; ry < dirty.Max.Y; ry++ {
			srcRow := pixels[ry*stride:]
			pixRow := output.Pix[(tileY+ry)*output.Stride+tileX*4:]
			for rx := dirty.Min.X; rx < dirty.Max.X; rx++ {
				p := srcRow[rx]
				if p.A <= 0 {
					if zeroOutside {
						binary.LittleEndian.PutUint32(pixRow[rx*4:], 0)
					}
					continue
				}
				if p.A >= 1 {
					r := quantize255f32(p.R)
					g := quantize255f32(p.G)
					b := quantize255f32(p.B)
					binary.LittleEndian.PutUint32(pixRow[rx*4:], r|g<<8|b<<16|0xff000000)
					continue
				}
				scale := 255 / p.A
				r := quantizeScaled255f32(p.R * scale)
				g := quantizeScaled255f32(p.G * scale)
				b := quantizeScaled255f32(p.B * scale)
				a := quantize255f32(p.A)
				binary.LittleEndian.PutUint32(pixRow[rx*4:], r|g<<8|b<<16|a<<24)
			}
		}
		return
	}
	for ry := dirty.Min.Y; ry < dirty.Max.Y; ry++ {
		srcRow := pixels[ry*stride:]
		pixRow := output.Pix[(tileY+ry)*output.Stride+tileX*4:]
		for rx := dirty.Min.X; rx < dirty.Max.X; rx++ {
			p := srcRow[rx]
			if p.A <= 0 {
				if zeroOutside {
					binary.LittleEndian.PutUint32(pixRow[rx*4:], 0)
				}
				continue
			}
			if flatten {
				g := quantize255f32(p.R + (1 - p.A))
				binary.LittleEndian.PutUint32(pixRow[rx*4:], g|g<<8|g<<16|0xff000000)
				continue
			}
			var g uint32
			if p.A >= 1 {
				g = quantize255f32(p.R)
			} else {
				g = quantizeScaled255f32(p.R * (255 / p.A))
			}
			a := quantize255f32(p.A)
			binary.LittleEndian.PutUint32(pixRow[rx*4:], g|g<<8|g<<16|a<<24)
		}
	}
}

// CompositeOver32PWithMode 在24字节预乘单精度像素上执行单像素混合
// 入参: backdrop 预乘背景及输出像素, sr 源红或灰分量, sg 源绿分量, sb 源蓝分量, alpha 源不透明度, space 混合空间, mode 混合模式名, code 预映射混合枚举
// 返回: error 未支持混合模式错误
func CompositeOver32PWithMode(backdrop *CompositePixel32P, sr, sg, sb, alpha float32, space *pdfgo.ColorSpace, mode pdfgo.Name, code BlendMode32) error {
	if alpha <= 0 {
		return nil
	}
	if alpha > 1 {
		alpha = 1
	}
	invA := 1 - alpha
	if code == BlendNormal32 {
		backdrop.R = sr*alpha + backdrop.R*invA
		backdrop.G = sg*alpha + backdrop.G*invA
		backdrop.B = sb*alpha + backdrop.B*invA
		backdrop.Alpha = alpha + backdrop.Alpha*invA
		backdrop.Effect = alpha + backdrop.Effect*invA
		return nil
	}
	r, g, b, a, err := blendPremulRGB32(backdrop.R, backdrop.G, backdrop.B, backdrop.Alpha, sr, sg, sb, alpha, space, mode, code)
	if err != nil {
		return err
	}
	backdrop.R, backdrop.G, backdrop.B, backdrop.Alpha = r, g, b, a
	eff := alpha + backdrop.Effect*invA
	if eff > 1 {
		eff = 1
	}
	backdrop.Effect = eff
	return nil
}

// CompositeOver32PSpan 在24字节预乘扫描线上执行外提无分支恒定颜色批量合成
// 入参: dst 预乘目标扫描线, covRow 可选RGBA覆盖行，nil表示满覆盖, maskRow 可选单精度软蒙版行, sr 源红或灰分量, sg 源绿分量, sb 源蓝分量, paintAlpha 画刷不透明度, space 混合空间, mode 混合模式名, code 预映射混合枚举, alphaIsShape Alpha是否作为形状通道
// 返回: bool 本行是否存在非零覆盖, error 未支持混合模式错误
func CompositeOver32PSpan(dst []CompositePixel32P, covRow []byte, maskRow []float32, sr, sg, sb, paintAlpha float32, space *pdfgo.ColorSpace, mode pdfgo.Name, code BlendMode32, alphaIsShape bool) (bool, error) {
	n := len(dst)
	if n == 0 {
		return false, nil
	}
	paintAlpha = clamp01f32(paintAlpha)
	if !alphaIsShape && code == BlendNormal32 {
		if covRow == nil {
			if maskRow == nil {
				if paintAlpha >= 1 {
					solid := CompositePixel32P{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
					for i := range n {
						dst[i] = solid
					}
					return true, nil
				}
				if paintAlpha <= 0 {
					for i := range n {
						dst[i].Shape = 1
					}
					return true, nil
				}
				psr, psg, psb := sr*paintAlpha, sg*paintAlpha, sb*paintAlpha
				invA := 1 - paintAlpha
				for i := range n {
					p := &dst[i]
					p.R = psr + p.R*invA
					p.G = psg + p.G*invA
					p.B = psb + p.B*invA
					p.Alpha = paintAlpha + p.Alpha*invA
					p.Effect = paintAlpha + p.Effect*invA
					p.Shape = 1
				}
				return true, nil
			}
			for i := range n {
				sa := paintAlpha * maskRow[i]
				p := &dst[i]
				if sa > 0 {
					if sa >= 1 {
						*p = CompositePixel32P{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
						continue
					}
					invA := 1 - sa
					p.R = sr*sa + p.R*invA
					p.G = sg*sa + p.G*invA
					p.B = sb*sa + p.B*invA
					p.Alpha = sa + p.Alpha*invA
					p.Effect = sa + p.Effect*invA
				}
				p.Shape = 1
			}
			return true, nil
		}
		touched := false
		if maskRow == nil {
			for i := range n {
				aByte := covRow[4*i+3]
				if aByte == 0 {
					continue
				}
				touched = true
				p := &dst[i]
				if aByte == 255 && paintAlpha >= 1 {
					*p = CompositePixel32P{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
					continue
				}
				shape := Inv255LUT32[aByte]
				sa := shape * paintAlpha
				if sa > 0 {
					invA := 1 - sa
					p.R = sr*sa + p.R*invA
					p.G = sg*sa + p.G*invA
					p.B = sb*sa + p.B*invA
					p.Alpha = sa + p.Alpha*invA
					p.Effect = sa + p.Effect*invA
				}
				p.Shape = shape + p.Shape*(1-shape)
				if p.Effect > p.Shape {
					p.Effect = p.Shape
				}
			}
			return touched, nil
		}
		for i := range n {
			aByte := covRow[4*i+3]
			if aByte == 0 {
				continue
			}
			touched = true
			p := &dst[i]
			shape := Inv255LUT32[aByte]
			sa := shape * paintAlpha * maskRow[i]
			if aByte == 255 && sa >= 1 {
				*p = CompositePixel32P{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
				continue
			}
			if sa > 0 {
				if sa > 1 {
					sa = 1
				}
				invA := 1 - sa
				p.R = sr*sa + p.R*invA
				p.G = sg*sa + p.G*invA
				p.B = sb*sa + p.B*invA
				p.Alpha = sa + p.Alpha*invA
				p.Effect = sa + p.Effect*invA
			}
			p.Shape = shape + p.Shape*(1-shape)
			if p.Effect > p.Shape {
				p.Effect = p.Shape
			}
		}
		return touched, nil
	}
	if !alphaIsShape && code == BlendMultiply32 {
		touched := false
		if covRow == nil {
			touched = true
			if maskRow == nil {
				if paintAlpha > 0 {
					pa := paintAlpha
					if pa > 1 {
						pa = 1
					}
					invA := 1 - pa
					kr, kg, kb := invA+pa*sr, invA+pa*sg, invA+pa*sb
					srA, sgA, sbA := pa*sr, pa*sg, pa*sb
					for i := range n {
						p := &dst[i]
						invDa := 1 - p.Alpha
						p.R = p.R*kr + srA*invDa
						p.G = p.G*kg + sgA*invDa
						p.B = p.B*kb + sbA*invDa
						p.Alpha = pa + p.Alpha*invA
						p.Effect = pa + p.Effect*invA
						p.Shape = 1
					}
					return true, nil
				}
				for i := range n {
					dst[i].Shape = 1
				}
				return true, nil
			}
			for i := range n {
				sa := paintAlpha * maskRow[i]
				p := &dst[i]
				if sa > 0 {
					if sa > 1 {
						sa = 1
					}
					invA := 1 - sa
					aInvDa := sa * (1 - p.Alpha)
					p.R = p.R*(invA+sa*sr) + aInvDa*sr
					p.G = p.G*(invA+sa*sg) + aInvDa*sg
					p.B = p.B*(invA+sa*sb) + aInvDa*sb
					p.Alpha = sa + p.Alpha*invA
					p.Effect = sa + p.Effect*invA
				}
				p.Shape = 1
			}
			return true, nil
		}
		for i := range n {
			aByte := covRow[4*i+3]
			if aByte == 0 {
				continue
			}
			touched = true
			shape := Inv255LUT32[aByte]
			sa := shape * paintAlpha
			if maskRow != nil {
				sa *= maskRow[i]
			}
			p := &dst[i]
			if sa > 0 {
				if sa > 1 {
					sa = 1
				}
				invA := 1 - sa
				aInvDa := sa * (1 - p.Alpha)
				p.R = p.R*(invA+sa*sr) + aInvDa*sr
				p.G = p.G*(invA+sa*sg) + aInvDa*sg
				p.B = p.B*(invA+sa*sb) + aInvDa*sb
				p.Alpha = sa + p.Alpha*invA
				p.Effect = sa + p.Effect*invA
			}
			p.Shape = shape + p.Shape*(1-shape)
			if p.Effect > p.Shape {
				p.Effect = p.Shape
			}
		}
		return touched, nil
	}
	if !alphaIsShape && code == BlendScreen32 {
		touched := false
		if covRow == nil {
			touched = true
			if maskRow == nil {
				if paintAlpha > 0 {
					pa := paintAlpha
					if pa > 1 {
						pa = 1
					}
					invA := 1 - pa
					srA, sgA, sbA := pa*sr, pa*sg, pa*sb
					for i := range n {
						p := &dst[i]
						p.R += srA * (1 - p.R)
						p.G += sgA * (1 - p.G)
						p.B += sbA * (1 - p.B)
						p.Alpha = pa + p.Alpha*invA
						p.Effect = pa + p.Effect*invA
						p.Shape = 1
					}
					return true, nil
				}
				for i := range n {
					dst[i].Shape = 1
				}
				return true, nil
			}
			for i := range n {
				sa := paintAlpha * maskRow[i]
				p := &dst[i]
				if sa > 0 {
					if sa > 1 {
						sa = 1
					}
					invA := 1 - sa
					p.R += sa * sr * (1 - p.R)
					p.G += sa * sg * (1 - p.G)
					p.B += sa * sb * (1 - p.B)
					p.Alpha = sa + p.Alpha*invA
					p.Effect = sa + p.Effect*invA
				}
				p.Shape = 1
			}
			return true, nil
		}
		for i := range n {
			aByte := covRow[4*i+3]
			if aByte == 0 {
				continue
			}
			touched = true
			shape := Inv255LUT32[aByte]
			sa := shape * paintAlpha
			if maskRow != nil {
				sa *= maskRow[i]
			}
			p := &dst[i]
			if sa > 0 {
				if sa > 1 {
					sa = 1
				}
				invA := 1 - sa
				p.R += sa * sr * (1 - p.R)
				p.G += sa * sg * (1 - p.G)
				p.B += sa * sb * (1 - p.B)
				p.Alpha = sa + p.Alpha*invA
				p.Effect = sa + p.Effect*invA
			}
			p.Shape = shape + p.Shape*(1-shape)
			if p.Effect > p.Shape {
				p.Effect = p.Shape
			}
		}
		return touched, nil
	}
	if alphaIsShape && code == BlendNormal32 {
		touched := false
		if covRow == nil {
			if maskRow == nil {
				if paintAlpha <= 0 {
					return false, nil
				}
				pa := paintAlpha
				if pa > 1 {
					pa = 1
				}
				invA := 1 - pa
				psr, psg, psb := sr*pa, sg*pa, sb*pa
				for i := range n {
					p := &dst[i]
					p.R = psr + p.R*invA
					p.G = psg + p.G*invA
					p.B = psb + p.B*invA
					p.Alpha = pa + p.Alpha*invA
					p.Effect = pa + p.Effect*invA
					p.Shape = pa + p.Shape*invA
					if p.Effect > p.Shape {
						p.Effect = p.Shape
					}
				}
				return true, nil
			}
			for i := range n {
				sa := paintAlpha * maskRow[i]
				if sa <= 0 {
					continue
				}
				if sa > 1 {
					sa = 1
				}
				touched = true
				invA := 1 - sa
				p := &dst[i]
				p.R = sr*sa + p.R*invA
				p.G = sg*sa + p.G*invA
				p.B = sb*sa + p.B*invA
				p.Alpha = sa + p.Alpha*invA
				p.Effect = sa + p.Effect*invA
				p.Shape = sa + p.Shape*invA
				if p.Effect > p.Shape {
					p.Effect = p.Shape
				}
			}
			return touched, nil
		}
		for i := range n {
			aByte := covRow[4*i+3]
			if aByte == 0 {
				continue
			}
			sa := Inv255LUT32[aByte] * paintAlpha
			if maskRow != nil {
				sa *= maskRow[i]
			}
			if sa <= 0 {
				continue
			}
			if sa > 1 {
				sa = 1
			}
			touched = true
			invA := 1 - sa
			p := &dst[i]
			p.R = sr*sa + p.R*invA
			p.G = sg*sa + p.G*invA
			p.B = sb*sa + p.B*invA
			p.Alpha = sa + p.Alpha*invA
			p.Effect = sa + p.Effect*invA
			p.Shape = sa + p.Shape*invA
			if p.Effect > p.Shape {
				p.Effect = p.Shape
			}
		}
		return touched, nil
	}
	if !alphaIsShape && (code == BlendDarken32 || code == BlendLighten32) {
		isDarken := code == BlendDarken32
		touched := false
		for i := range n {
			var shape float32
			if covRow == nil {
				shape = 1
			} else {
				aByte := covRow[4*i+3]
				if aByte == 0 {
					continue
				}
				shape = Inv255LUT32[aByte]
			}
			touched = true
			sa := shape * paintAlpha
			if maskRow != nil {
				sa *= maskRow[i]
			}
			p := &dst[i]
			if sa > 0 {
				if sa > 1 {
					sa = 1
				}
				ba := p.Alpha
				if ba <= 0 {
					p.R, p.G, p.B, p.Alpha = sr*sa, sg*sa, sb*sa, sa
				} else {
					invA := 1 - sa
					aInvBa := sa * (1 - ba)
					mr, mg, mb := p.R, p.G, p.B
					vr, vg, vb := ba*sr, ba*sg, ba*sb
					if isDarken {
						if vr < mr {
							mr = vr
						}
						if vg < mg {
							mg = vg
						}
						if vb < mb {
							mb = vb
						}
					} else {
						if vr > mr {
							mr = vr
						}
						if vg > mg {
							mg = vg
						}
						if vb > mb {
							mb = vb
						}
					}
					p.R = invA*p.R + aInvBa*sr + sa*mr
					p.G = invA*p.G + aInvBa*sg + sa*mg
					p.B = invA*p.B + aInvBa*sb + sa*mb
					p.Alpha = sa + ba*invA
				}
				p.Effect = sa + p.Effect*(1-sa)
			}
			p.Shape = shape + p.Shape*(1-shape)
			if p.Effect > p.Shape {
				p.Effect = p.Shape
			}
		}
		return touched, nil
	}
	touched := false
	for i := range n {
		var shape float32
		if covRow == nil {
			shape = 1
		} else {
			aByte := covRow[4*i+3]
			if aByte == 0 {
				continue
			}
			shape = Inv255LUT32[aByte]
		}
		opacity := paintAlpha
		if maskRow != nil {
			opacity *= maskRow[i]
		}
		if alphaIsShape {
			shape, opacity = shape*opacity, 1
			if shape <= 0 {
				continue
			}
		}
		touched = true
		p := &dst[i]
		if err := CompositeOver32PWithMode(p, sr, sg, sb, shape*opacity, space, mode, code); err != nil {
			return touched, err
		}
		p.Shape = shape + p.Shape*(1-shape)
		if p.Effect > p.Shape {
			p.Effect = p.Shape
		}
	}
	return touched, nil
}

// CompositeInterpolate32P 按形状覆盖率零除法插值24字节预乘像素
// 入参: target 原预乘像素与输出, source 替换预乘像素, shape 覆盖率
func CompositeInterpolate32P(target *CompositePixel32P, source CompositePixel32P, shape float32) {
	invShape := 1 - shape
	alpha := clamp01f32(target.Alpha*invShape + source.Alpha*shape)
	target.R = clampRangef32(target.R*invShape+source.R*shape, 0, alpha)
	target.G = clampRangef32(target.G*invShape+source.G*shape, 0, alpha)
	target.B = clampRangef32(target.B*invShape+source.B*shape, 0, alpha)
	target.Alpha = alpha
	target.Effect = clamp01f32(target.Effect*invShape + source.Effect*shape)
}

// CompositeKnockout32P 按ISO 32000-1零除法预乘挖空公式合并对象结果
// 入参: target 累计组预乘结果, initial 初始预乘背景, source 对象合成预乘结果
func CompositeKnockout32P(target *CompositePixel32P, initial, source CompositePixel32P) {
	f := source.Shape
	if f == 0 && source.Effect == 0 {
		return
	}
	invF := 1 - f
	alpha := clamp01f32(target.Alpha*invF + source.Alpha - initial.Alpha*invF)
	target.R = clampRangef32(target.R*invF+source.R-initial.R*invF, 0, alpha)
	target.G = clampRangef32(target.G*invF+source.G-initial.G*invF, 0, alpha)
	target.B = clampRangef32(target.B*invF+source.B-initial.B*invF, 0, alpha)
	target.Alpha = alpha
	target.Effect = clamp01f32(target.Effect*invF + source.Effect)
	target.Shape = clamp01f32(target.Shape*invF + f)
}

// CompositeGroupRegionRGBA32FTo32P 将16字节预乘隔离组结果一步合成回24字节预乘父缓冲
// 入参: ctx 取消上下文, dst 父预乘像素, dstStride 父行跨度, dstOff 子组左上偏移, src 紧致隔离组结果, srcStride 子组行跨度, region 子组内脏矩形, space 混合空间, opacity 组不透明度, mask 可选单精度软蒙版, maskStride 蒙版行跨度, maskOff 蒙版左上偏移, mode 混合模式
// 返回: error 混合或取消错误
func CompositeGroupRegionRGBA32FTo32P(ctx context.Context, dst []CompositePixel32P, dstStride int, dstOff image.Point, src []RGBA32F, srcStride int, region image.Rectangle, space *pdfgo.ColorSpace, opacity float32, mask []float32, maskStride int, maskOff image.Point, mode pdfgo.Name) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if region.Empty() || opacity <= 0 {
		return nil
	}
	if opacity > 1 {
		opacity = 1
	}
	code := ParseBlendMode32(mode)
	if code == BlendNormal32 {
		if mask == nil {
			for y := region.Min.Y; y < region.Max.Y; y++ {
				if y&15 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				dRow := dst[(dstOff.Y+y)*dstStride+dstOff.X:]
				sRow := src[y*srcStride:]
				for x := region.Min.X; x < region.Max.X; x++ {
					s := sRow[x]
					if s.A <= 0 {
						continue
					}
					d := &dRow[x]
					effA := s.A * opacity
					invA := 1 - effA
					d.R = s.R*opacity + d.R*invA
					d.G = s.G*opacity + d.G*invA
					d.B = s.B*opacity + d.B*invA
					d.Alpha = effA + d.Alpha*invA
					d.Effect = effA + d.Effect*invA
					d.Shape = s.A + d.Shape*(1-s.A)
					if d.Effect > d.Shape {
						d.Effect = d.Shape
					}
				}
			}
			return nil
		}
		for y := region.Min.Y; y < region.Max.Y; y++ {
			if y&15 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			dRow := dst[(dstOff.Y+y)*dstStride+dstOff.X:]
			sRow := src[y*srcStride:]
			mRow := mask[(maskOff.Y+y)*maskStride+maskOff.X:]
			for x := region.Min.X; x < region.Max.X; x++ {
				s := sRow[x]
				if s.A <= 0 {
					continue
				}
				q := opacity * mRow[x]
				d := &dRow[x]
				effA := s.A * q
				if effA > 0 {
					invA := 1 - effA
					d.R = s.R*q + d.R*invA
					d.G = s.G*q + d.G*invA
					d.B = s.B*q + d.B*invA
					d.Alpha = effA + d.Alpha*invA
					d.Effect = effA + d.Effect*invA
				}
				d.Shape = s.A + d.Shape*(1-s.A)
				if d.Effect > d.Shape {
					d.Effect = d.Shape
				}
			}
		}
		return nil
	}
	for y := region.Min.Y; y < region.Max.Y; y++ {
		if y&15 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		dRow := dst[(dstOff.Y+y)*dstStride+dstOff.X:]
		sRow := src[y*srcStride:]
		var mRow []float32
		if mask != nil {
			mRow = mask[(maskOff.Y+y)*maskStride+maskOff.X:]
		}
		for x := region.Min.X; x < region.Max.X; x++ {
			s := sRow[x]
			if s.A <= 0 {
				continue
			}
			q := opacity
			if mRow != nil {
				q *= mRow[x]
			}
			d := &dRow[x]
			effA := s.A * q
			if effA > 0 {
				invS := 1 / s.A
				if err := CompositeOver32PWithMode(d, clamp01f32(s.R*invS), clamp01f32(s.G*invS), clamp01f32(s.B*invS), effA, space, mode, code); err != nil {
					return err
				}
			}
			d.Shape = s.A + d.Shape*(1-s.A)
			if d.Effect > d.Shape {
				d.Effect = d.Shape
			}
		}
	}
	return nil
}

// CompositeGroupRegion32PFull 在24字节预乘父缓冲与紧致子组缓冲间一步应用ISO 32000-1代数恒等消元合成
// 入参: ctx 取消上下文, dst 父预乘像素, dstStride 父行跨度, dstOff 子组左上偏移, initial 可选初始预乘背景，nil表示隔离透明底, initStride 初始背景行跨度, initOff 初始背景左上偏移, result 紧致组预乘结果, resStride 结果行跨度, region 子组内脏矩形, space 混合空间, opacity 组不透明度, mask 可选单精度软蒙版, maskStride 蒙版行跨度, maskOff 蒙版左上偏移, mode 混合模式, alphaIsShape Alpha是否作为形状通道
// 返回: error 混合或取消错误
func CompositeGroupRegion32PFull(ctx context.Context, dst []CompositePixel32P, dstStride int, dstOff image.Point, initial []CompositePixel32P, initStride int, initOff image.Point, result []CompositePixel32P, resStride int, region image.Rectangle, space *pdfgo.ColorSpace, opacity float32, mask []float32, maskStride int, maskOff image.Point, mode pdfgo.Name, alphaIsShape bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if region.Empty() {
		return nil
	}
	if opacity > 1 {
		opacity = 1
	} else if opacity < 0 {
		opacity = 0
	}
	code := ParseBlendMode32(mode)
	if code == BlendNormal32 {
		if initial == nil {
			if mask == nil {
				if !alphaIsShape {
					for y := region.Min.Y; y < region.Max.Y; y++ {
						if y&15 == 0 {
							if err := ctx.Err(); err != nil {
								return err
							}
						}
						dRow := dst[(dstOff.Y+y)*dstStride+dstOff.X:]
						rRow := result[y*resStride:]
						for x := region.Min.X; x < region.Max.X; x++ {
							p := &rRow[x]
							if p.Effect == 0 && p.Shape == 0 {
								continue
							}
							cur := &dRow[x]
							effA := p.Effect * opacity
							if effA <= 0 {
								if p.Shape > 0 {
									cur.Shape += p.Shape * (1 - cur.Shape)
								}
								continue
							}
							bounded := cur.Effect <= cur.Shape && p.Effect <= p.Shape
							invA := 1 - effA
							cur.R = p.R*opacity + cur.R*invA
							cur.G = p.G*opacity + cur.G*invA
							cur.B = p.B*opacity + cur.B*invA
							cur.Alpha = effA + cur.Alpha*invA
							cur.Effect = effA + cur.Effect*invA
							shp := p.Shape + cur.Shape*(1-p.Shape)
							if bounded && cur.Effect > shp {
								cur.Effect = shp
							}
							cur.Shape = shp
						}
					}
					return nil
				}
				for y := region.Min.Y; y < region.Max.Y; y++ {
					if y&15 == 0 {
						if err := ctx.Err(); err != nil {
							return err
						}
					}
					dRow := dst[(dstOff.Y+y)*dstStride+dstOff.X:]
					rRow := result[y*resStride:]
					for x := region.Min.X; x < region.Max.X; x++ {
						p := &rRow[x]
						if p.Effect == 0 && p.Shape == 0 {
							continue
						}
						pShape := p.Shape * opacity
						cur := &dRow[x]
						effA := p.Effect * opacity
						if effA <= 0 {
							if pShape > 0 {
								cur.Shape += pShape * (1 - cur.Shape)
							}
							continue
						}
						bounded := cur.Effect <= cur.Shape && p.Effect <= p.Shape
						invA := 1 - effA
						cur.R = p.R*opacity + cur.R*invA
						cur.G = p.G*opacity + cur.G*invA
						cur.B = p.B*opacity + cur.B*invA
						cur.Alpha = effA + cur.Alpha*invA
						cur.Effect = effA + cur.Effect*invA
						shp := pShape + cur.Shape*(1-pShape)
						if bounded && cur.Effect > shp {
							cur.Effect = shp
						}
						cur.Shape = shp
					}
				}
				return nil
			}
			if !alphaIsShape {
				for y := region.Min.Y; y < region.Max.Y; y++ {
					if y&15 == 0 {
						if err := ctx.Err(); err != nil {
							return err
						}
					}
					dRow := dst[(dstOff.Y+y)*dstStride+dstOff.X:]
					rRow := result[y*resStride:]
					mRow := mask[(maskOff.Y+y)*maskStride+maskOff.X:]
					for x := region.Min.X; x < region.Max.X; x++ {
						p := &rRow[x]
						if p.Effect == 0 && p.Shape == 0 {
							continue
						}
						q := opacity * mRow[x]
						cur := &dRow[x]
						effA := p.Effect * q
						if effA <= 0 {
							if p.Shape > 0 {
								cur.Shape += p.Shape * (1 - cur.Shape)
							}
							continue
						}
						bounded := cur.Effect <= cur.Shape && p.Effect <= p.Shape
						invA := 1 - effA
						cur.R = p.R*q + cur.R*invA
						cur.G = p.G*q + cur.G*invA
						cur.B = p.B*q + cur.B*invA
						cur.Alpha = effA + cur.Alpha*invA
						cur.Effect = effA + cur.Effect*invA
						shp := p.Shape + cur.Shape*(1-p.Shape)
						if bounded && cur.Effect > shp {
							cur.Effect = shp
						}
						cur.Shape = shp
					}
				}
				return nil
			}
			for y := region.Min.Y; y < region.Max.Y; y++ {
				if y&15 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				dRow := dst[(dstOff.Y+y)*dstStride+dstOff.X:]
				rRow := result[y*resStride:]
				mRow := mask[(maskOff.Y+y)*maskStride+maskOff.X:]
				for x := region.Min.X; x < region.Max.X; x++ {
					p := &rRow[x]
					if p.Effect == 0 && p.Shape == 0 {
						continue
					}
					q := opacity * mRow[x]
					pShape := p.Shape * q
					cur := &dRow[x]
					effA := p.Effect * q
					if effA <= 0 {
						if pShape > 0 {
							cur.Shape += pShape * (1 - cur.Shape)
						}
						continue
					}
					bounded := cur.Effect <= cur.Shape && p.Effect <= p.Shape
					invA := 1 - effA
					cur.R = p.R*q + cur.R*invA
					cur.G = p.G*q + cur.G*invA
					cur.B = p.B*q + cur.B*invA
					cur.Alpha = effA + cur.Alpha*invA
					cur.Effect = effA + cur.Effect*invA
					shp := pShape + cur.Shape*(1-pShape)
					if bounded && cur.Effect > shp {
						cur.Effect = shp
					}
					cur.Shape = shp
				}
			}
			return nil
		}
		if mask == nil {
			if !alphaIsShape {
				for y := region.Min.Y; y < region.Max.Y; y++ {
					if y&15 == 0 {
						if err := ctx.Err(); err != nil {
							return err
						}
					}
					dRow := dst[(dstOff.Y+y)*dstStride+dstOff.X:]
					iRow := initial[(initOff.Y+y)*initStride+initOff.X:]
					rRow := result[y*resStride:]
					for x := region.Min.X; x < region.Max.X; x++ {
						p := &rRow[x]
						if p.Effect == 0 && p.Shape == 0 {
							continue
						}
						cur := &dRow[x]
						effA := p.Effect * opacity
						if effA <= 0 {
							if p.Shape > 0 {
								cur.Shape += p.Shape * (1 - cur.Shape)
							}
							continue
						}
						init := iRow[x]
						invEff := 1 - p.Effect
						pr := clampRangef32(p.R-init.R*invEff, 0, p.Effect)
						pg := clampRangef32(p.G-init.G*invEff, 0, p.Effect)
						pb := clampRangef32(p.B-init.B*invEff, 0, p.Effect)
						bounded := cur.Effect <= cur.Shape && p.Effect <= p.Shape
						invA := 1 - effA
						cur.R = pr*opacity + cur.R*invA
						cur.G = pg*opacity + cur.G*invA
						cur.B = pb*opacity + cur.B*invA
						cur.Alpha = effA + cur.Alpha*invA
						cur.Effect = effA + cur.Effect*invA
						shp := p.Shape + cur.Shape*(1-p.Shape)
						if bounded && cur.Effect > shp {
							cur.Effect = shp
						}
						cur.Shape = shp
					}
				}
				return nil
			}
			for y := region.Min.Y; y < region.Max.Y; y++ {
				if y&15 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				dRow := dst[(dstOff.Y+y)*dstStride+dstOff.X:]
				iRow := initial[(initOff.Y+y)*initStride+initOff.X:]
				rRow := result[y*resStride:]
				for x := region.Min.X; x < region.Max.X; x++ {
					p := &rRow[x]
					if p.Effect == 0 && p.Shape == 0 {
						continue
					}
					pShape := p.Shape * opacity
					cur := &dRow[x]
					effA := p.Effect * opacity
					if effA <= 0 {
						if pShape > 0 {
							cur.Shape += pShape * (1 - cur.Shape)
						}
						continue
					}
					init := iRow[x]
					invEff := 1 - p.Effect
					pr := clampRangef32(p.R-init.R*invEff, 0, p.Effect)
					pg := clampRangef32(p.G-init.G*invEff, 0, p.Effect)
					pb := clampRangef32(p.B-init.B*invEff, 0, p.Effect)
					bounded := cur.Effect <= cur.Shape && p.Effect <= p.Shape
					invA := 1 - effA
					cur.R = pr*opacity + cur.R*invA
					cur.G = pg*opacity + cur.G*invA
					cur.B = pb*opacity + cur.B*invA
					cur.Alpha = effA + cur.Alpha*invA
					cur.Effect = effA + cur.Effect*invA
					shp := pShape + cur.Shape*(1-pShape)
					if bounded && cur.Effect > shp {
						cur.Effect = shp
					}
					cur.Shape = shp
				}
			}
			return nil
		}
		if !alphaIsShape {
			for y := region.Min.Y; y < region.Max.Y; y++ {
				if y&15 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				dRow := dst[(dstOff.Y+y)*dstStride+dstOff.X:]
				iRow := initial[(initOff.Y+y)*initStride+initOff.X:]
				rRow := result[y*resStride:]
				mRow := mask[(maskOff.Y+y)*maskStride+maskOff.X:]
				for x := region.Min.X; x < region.Max.X; x++ {
					p := &rRow[x]
					if p.Effect == 0 && p.Shape == 0 {
						continue
					}
					q := opacity * mRow[x]
					cur := &dRow[x]
					effA := p.Effect * q
					if effA <= 0 {
						if p.Shape > 0 {
							cur.Shape += p.Shape * (1 - cur.Shape)
						}
						continue
					}
					init := iRow[x]
					invEff := 1 - p.Effect
					pr := clampRangef32(p.R-init.R*invEff, 0, p.Effect)
					pg := clampRangef32(p.G-init.G*invEff, 0, p.Effect)
					pb := clampRangef32(p.B-init.B*invEff, 0, p.Effect)
					bounded := cur.Effect <= cur.Shape && p.Effect <= p.Shape
					invA := 1 - effA
					cur.R = pr*q + cur.R*invA
					cur.G = pg*q + cur.G*invA
					cur.B = pb*q + cur.B*invA
					cur.Alpha = effA + cur.Alpha*invA
					cur.Effect = effA + cur.Effect*invA
					shp := p.Shape + cur.Shape*(1-p.Shape)
					if bounded && cur.Effect > shp {
						cur.Effect = shp
					}
					cur.Shape = shp
				}
			}
			return nil
		}
		for y := region.Min.Y; y < region.Max.Y; y++ {
			if y&15 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			dRow := dst[(dstOff.Y+y)*dstStride+dstOff.X:]
			iRow := initial[(initOff.Y+y)*initStride+initOff.X:]
			rRow := result[y*resStride:]
			mRow := mask[(maskOff.Y+y)*maskStride+maskOff.X:]
			for x := region.Min.X; x < region.Max.X; x++ {
				p := &rRow[x]
				if p.Effect == 0 && p.Shape == 0 {
					continue
				}
				q := opacity * mRow[x]
				pShape := p.Shape * q
				cur := &dRow[x]
				effA := p.Effect * q
				if effA <= 0 {
					if pShape > 0 {
						cur.Shape += pShape * (1 - cur.Shape)
					}
					continue
				}
				init := iRow[x]
				invEff := 1 - p.Effect
				pr := clampRangef32(p.R-init.R*invEff, 0, p.Effect)
				pg := clampRangef32(p.G-init.G*invEff, 0, p.Effect)
				pb := clampRangef32(p.B-init.B*invEff, 0, p.Effect)
				bounded := cur.Effect <= cur.Shape && p.Effect <= p.Shape
				invA := 1 - effA
				cur.R = pr*q + cur.R*invA
				cur.G = pg*q + cur.G*invA
				cur.B = pb*q + cur.B*invA
				cur.Alpha = effA + cur.Alpha*invA
				cur.Effect = effA + cur.Effect*invA
				shp := pShape + cur.Shape*(1-pShape)
				if bounded && cur.Effect > shp {
					cur.Effect = shp
				}
				cur.Shape = shp
			}
		}
		return nil
	}
	for y := region.Min.Y; y < region.Max.Y; y++ {
		if y&15 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		dRow := dst[(dstOff.Y+y)*dstStride+dstOff.X:]
		rRow := result[y*resStride:]
		var iRow []CompositePixel32P
		if initial != nil {
			iRow = initial[(initOff.Y+y)*initStride+initOff.X:]
		}
		var mRow []float32
		if mask != nil {
			mRow = mask[(maskOff.Y+y)*maskStride+maskOff.X:]
		}
		for x := region.Min.X; x < region.Max.X; x++ {
			p := &rRow[x]
			if p.Effect == 0 && p.Shape == 0 {
				continue
			}
			q := opacity
			if mRow != nil {
				q *= mRow[x]
			}
			pShape := p.Shape
			if alphaIsShape {
				pShape *= q
			}
			cur := &dRow[x]
			effA := p.Effect * q
			if effA <= 0 {
				if pShape > 0 {
					cur.Shape += pShape * (1 - cur.Shape)
				}
				continue
			}
			pr, pg, pb := p.R, p.G, p.B
			if iRow != nil {
				init := iRow[x]
				invEff := 1 - p.Effect
				pr = clampRangef32(pr-init.R*invEff, 0, p.Effect)
				pg = clampRangef32(pg-init.G*invEff, 0, p.Effect)
				pb = clampRangef32(pb-init.B*invEff, 0, p.Effect)
			}
			invE := 1 / p.Effect
			bounded := cur.Effect <= cur.Shape && p.Effect <= p.Shape
			if err := CompositeOver32PWithMode(cur, clamp01f32(pr*invE), clamp01f32(pg*invE), clamp01f32(pb*invE), effA, space, mode, code); err != nil {
				return err
			}
			shp := pShape + cur.Shape*(1-pShape)
			if bounded && cur.Effect > shp {
				cur.Effect = shp
			}
			cur.Shape = shp
		}
	}
	return nil
}

// CompositeWriteTileOutput32P 将24字节预乘单精度合成块按脏矩形量化写入NRGBA输出图像
// 入参: pixels 预乘块像素, stride 块行跨度, dirty 块内有效脏矩形, output 目标NRGBA图像, tileX 块左偏移, tileY 块上偏移, tileW 块宽, tileH 块高, gray 是否单通道灰度, flatten 是否平铺白底, zeroOutside 是否需清零未覆写脏缓冲像素
func CompositeWriteTileOutput32P(pixels []CompositePixel32P, stride int, dirty image.Rectangle, output *image.NRGBA, tileX, tileY, tileW, tileH int, gray, flatten, zeroOutside bool) {
	if tileW <= 0 || tileH <= 0 {
		return
	}
	if zeroOutside {
		clearTileOutsideNRGBA(output, tileX, tileY, tileW, tileH, dirty)
	}
	if dirty.Empty() {
		return
	}
	if !gray && flatten {
		span := dirty.Max.X - dirty.Min.X
		if zeroOutside {
			for ry := dirty.Min.Y; ry < dirty.Max.Y; ry++ {
				srcRow := pixels[ry*stride+dirty.Min.X : ry*stride+dirty.Max.X]
				pixOff := (tileY+ry)*output.Stride + (tileX+dirty.Min.X)*4
				pixRow := output.Pix[pixOff : pixOff+span*4]
				zStart := -1
				for i := range srcRow {
					p := &srcRow[i]
					if p.Effect == 0 {
						if zStart < 0 {
							zStart = i
						}
						continue
					}
					if zStart >= 0 {
						clear(pixRow[zStart*4 : i*4])
						zStart = -1
					}
					invA := 1 - p.Alpha
					r := quantize255f32(p.R + invA)
					g := quantize255f32(p.G + invA)
					b := quantize255f32(p.B + invA)
					off := i * 4
					pixRow[off+3] = 0xff
					pixRow[off] = byte(r)
					pixRow[off+1] = byte(g)
					pixRow[off+2] = byte(b)
				}
				if zStart >= 0 {
					clear(pixRow[zStart*4 : span*4])
				}
			}
			return
		}
		for ry := dirty.Min.Y; ry < dirty.Max.Y; ry++ {
			srcRow := pixels[ry*stride+dirty.Min.X : ry*stride+dirty.Max.X]
			pixOff := (tileY+ry)*output.Stride + (tileX+dirty.Min.X)*4
			pixRow := output.Pix[pixOff : pixOff+span*4]
			for i := range srcRow {
				p := &srcRow[i]
				if p.Effect == 0 {
					continue
				}
				invA := 1 - p.Alpha
				r := quantize255f32(p.R + invA)
				g := quantize255f32(p.G + invA)
				b := quantize255f32(p.B + invA)
				off := i * 4
				pixRow[off+3] = 0xff
				pixRow[off] = byte(r)
				pixRow[off+1] = byte(g)
				pixRow[off+2] = byte(b)
			}
		}
		return
	}
	if !gray && !flatten {
		span := dirty.Max.X - dirty.Min.X
		if zeroOutside {
			for ry := dirty.Min.Y; ry < dirty.Max.Y; ry++ {
				srcRow := pixels[ry*stride+dirty.Min.X : ry*stride+dirty.Max.X]
				pixOff := (tileY+ry)*output.Stride + (tileX+dirty.Min.X)*4
				pixRow := output.Pix[pixOff : pixOff+span*4]
				zStart := -1
				for i := range srcRow {
					p := &srcRow[i]
					if p.Effect == 0 || p.Alpha <= 0 {
						if zStart < 0 {
							zStart = i
						}
						continue
					}
					if zStart >= 0 {
						clear(pixRow[zStart*4 : i*4])
						zStart = -1
					}
					off := i * 4
					if p.Alpha >= 1 {
						pixRow[off+3] = 0xff
						pixRow[off] = byte(quantize255f32(p.R))
						pixRow[off+1] = byte(quantize255f32(p.G))
						pixRow[off+2] = byte(quantize255f32(p.B))
						continue
					}
					scale := 255 / p.Alpha
					pixRow[off+3] = byte(quantize255f32(p.Alpha))
					pixRow[off] = byte(quantizeScaled255f32(p.R * scale))
					pixRow[off+1] = byte(quantizeScaled255f32(p.G * scale))
					pixRow[off+2] = byte(quantizeScaled255f32(p.B * scale))
				}
				if zStart >= 0 {
					clear(pixRow[zStart*4 : span*4])
				}
			}
			return
		}
		for ry := dirty.Min.Y; ry < dirty.Max.Y; ry++ {
			srcRow := pixels[ry*stride+dirty.Min.X : ry*stride+dirty.Max.X]
			pixOff := (tileY+ry)*output.Stride + (tileX+dirty.Min.X)*4
			pixRow := output.Pix[pixOff : pixOff+span*4]
			for i := range srcRow {
				p := &srcRow[i]
				if p.Effect == 0 {
					continue
				}
				off := i * 4
				if p.Alpha <= 0 {
					pixRow[off+3] = 0
					pixRow[off] = 0
					pixRow[off+1] = 0
					pixRow[off+2] = 0
					continue
				}
				if p.Alpha >= 1 {
					pixRow[off+3] = 0xff
					pixRow[off] = byte(quantize255f32(p.R))
					pixRow[off+1] = byte(quantize255f32(p.G))
					pixRow[off+2] = byte(quantize255f32(p.B))
					continue
				}
				scale := 255 / p.Alpha
				pixRow[off+3] = byte(quantize255f32(p.Alpha))
				pixRow[off] = byte(quantizeScaled255f32(p.R * scale))
				pixRow[off+1] = byte(quantizeScaled255f32(p.G * scale))
				pixRow[off+2] = byte(quantizeScaled255f32(p.B * scale))
			}
		}
		return
	}
	for ry := dirty.Min.Y; ry < dirty.Max.Y; ry++ {
		srcRow := pixels[ry*stride:]
		pixRow := output.Pix[(tileY+ry)*output.Stride+tileX*4:]
		for rx := dirty.Min.X; rx < dirty.Max.X; rx++ {
			p := &srcRow[rx]
			if p.Effect == 0 {
				if zeroOutside {
					binary.LittleEndian.PutUint32(pixRow[rx*4:], 0)
				}
				continue
			}
			if flatten {
				g := quantize255f32(p.R + (1 - p.Alpha))
				binary.LittleEndian.PutUint32(pixRow[rx*4:], g|g<<8|g<<16|0xff000000)
				continue
			}
			if p.Alpha <= 0 {
				binary.LittleEndian.PutUint32(pixRow[rx*4:], 0)
				continue
			}
			var g uint32
			if p.Alpha >= 1 {
				g = quantize255f32(p.R)
			} else {
				g = quantizeScaled255f32(p.R * (255 / p.Alpha))
			}
			a := quantize255f32(p.Alpha)
			binary.LittleEndian.PutUint32(pixRow[rx*4:], g|g<<8|g<<16|a<<24)
		}
	}
}

// PaintChannels 选择兼容叠印实际使用源颜色的通道
// 入参: values 源四色分量, compatible 是否保留零分量背景, marked 指定通道，nil表示全部
// 返回: [4]bool 各通道是否取源颜色
func PaintChannels(values [4]float64, compatible bool, marked *[4]bool) [4]bool {
	channels := [4]bool{true, true, true, true}
	if marked != nil {
		channels = *marked
	}
	if compatible {
		for i := range channels {
			channels[i] = channels[i] && values[i] != 0
		}
	}
	return channels
}

// OpaqueBlack 判断不受底层分色影响的全黑设备色
// 入参: paint PDF颜色与不透明度
// 返回: bool 是否为不透明全黑CMYK颜色
func OpaqueBlack(paint pdfgo.Paint) bool {
	return paint.Alpha == 1 && paint.HasCMYK && paint.CMYK[3] == 1
}

// OverprintNeedsSeparation 判断彩色CMYK套印是否依赖分色输出
// 入参: paint PDF颜色与不透明度
// 返回: bool 是否需要保留分色语义
func OverprintNeedsSeparation(paint pdfgo.Paint) bool {
	_, process := paint.Process.CMYKMask()
	return (paint.HasCMYK || process) && !OpaqueBlack(paint)
}

// Resolve 在页面内复用输出设备的有效函数，不修改原始图形状态
// 入参: reader 原始阅读器, style 原始图形状态, model 原生设备颜色空间
// 返回: *pdfgo.TransferFunction 有效函数, error 网屏传递函数错误
func (c *TransferCache) Resolve(reader *pdfgo.Reader, style pdfgo.Style, model pdfgo.Name) (*pdfgo.TransferFunction, error) {
	if style.Halftone == nil && style.Transfer == nil {
		return nil, nil
	}
	if model == "" {
		model = "DeviceRGB"
	}
	if c.functions == nil {
		c.functions = make(map[transferKey]*pdfgo.TransferFunction)
	}
	key := transferKey{style.Transfer, style.Halftone, model}
	transfer, found := c.functions[key]
	if !found {
		var err error
		transfer, err = reader.DeviceTransfer(style.Transfer, style.Halftone, model)
		if err != nil {
			return nil, err
		}
		c.functions[key] = transfer
	}
	return transfer, nil
}
