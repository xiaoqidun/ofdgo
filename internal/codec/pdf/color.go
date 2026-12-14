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

// BlendMode32 预映射PDF混合模式枚举，避免逐像素内循环重复字符串比较
type BlendMode32 uint8

// CompositePixel 保存非预乘源空间分量及累计透明度
type CompositePixel struct {
	Values [4]float64
	Alpha  float64
	Effect float64
	Shape  float64
}

// CompositePixel32 为常规DeviceRGB、sRGB及DeviceGray透明组提供24字节紧致单精度像素布局
type CompositePixel32 struct {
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

// CompositeGroupRegion 在组覆盖区域合成像素，保留原栅格及形状贡献
// 入参: ctx 取消Context, pixels 父组输出, initial 初始背景，nil表示全零隔离初始背景, result 组结果, stride 行跨度, region 覆盖区域, space 组空间, parent 父空间, opacity 组不透明度, mask 蒙版, mode 混合模式, intent 渲染意图, conversion 设备转换函数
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
	sameNormal := sameSpace && NormalBlend(mode) && components > 0 && components <= 4
	var target pdfgo.ColorantPixel
	var zero, cg, src [4]float64
	var zeroPixel CompositePixel
	var previous, previousInitial, previousResult, composed CompositePixel
	var previousAlpha float64
	ready := false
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
				if sameNormal && alpha >= 0 && alpha <= 1 && compositePixelValidFast(cur, components) && compositePixelValidFast(pixel, components) && (initial == nil || compositePixelColorValidFast(init, components)) {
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
					var combined float64
					if cur.Alpha == 0 {
						combined = effAlpha
						for k := range components {
							cur.Values[k] = src[k]
						}
					} else if effAlpha == 1 {
						combined = 1
						for k := range components {
							cur.Values[k] = src[k]
						}
					} else {
						invA := 1 - effAlpha
						combined = effAlpha + cur.Alpha*invA
						wB := invA * cur.Alpha
						for k := range components {
							v := (wB*cur.Values[k] + effAlpha*src[k]) / combined
							if v < 0 {
								v = 0
							} else if v > 1 {
								v = 1
							}
							cur.Values[k] = v
						}
					}
					bounded := cur.Effect <= cur.Shape && pixel.Effect <= pixel.Shape
					cur.Alpha = combined
					eff := effAlpha + cur.Effect*(1-effAlpha)
					shp := pixel.Shape + cur.Shape*(1-pixel.Shape)
					if bounded && eff > shp {
						eff = shp
					}
					cur.Effect = eff
					cur.Shape = shp
					continue
				}
				if ready && alpha == previousAlpha && compositePixelSame(pixel, &previousResult, components) && compositePixelSame(cur, &previous, parentComponents) && compositePixelSame(init, &previousInitial, components) {
					*cur = composed
					continue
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
	return min(max(v, 0), 1)
}

// CompositeOver32 在DeviceRGB、sRGB或DeviceGray空间内按单精度合成单像素
// 入参: backdrop 背景及输出像素, sr 源红或灰分量, sg 源绿分量, sb 源蓝分量, alpha 源不透明度, space 混合空间, mode 混合模式
// 返回: error 未支持的混合模式错误
func CompositeOver32(backdrop *CompositePixel32, sr, sg, sb, alpha float32, space *pdfgo.ColorSpace, mode pdfgo.Name) error {
	return CompositeOver32WithMode(backdrop, sr, sg, sb, alpha, space, mode, ParseBlendMode32(mode))
}

// CompositeOver32WithMode 使用预映射混合枚举合成单像素，省略Normal凸组合冗余钳位与字符串比较
// 入参: backdrop 背景及输出像素, sr 源红或灰分量, sg 源绿分量, sb 源蓝分量, alpha 源不透明度, space 混合空间, mode 混合模式名, code 预映射混合枚举
// 返回: error 未支持的混合模式错误
func CompositeOver32WithMode(backdrop *CompositePixel32, sr, sg, sb, alpha float32, space *pdfgo.ColorSpace, mode pdfgo.Name, code BlendMode32) error {
	if alpha <= 0 {
		return nil
	}
	if alpha > 1 {
		alpha = 1
	}
	ba := backdrop.Alpha
	if code == BlendNormal32 {
		if ba <= 0 || alpha >= 1 {
			backdrop.R, backdrop.G, backdrop.B = sr, sg, sb
			backdrop.Alpha = alpha
			backdrop.Effect = alpha + backdrop.Effect*(1-alpha)
			return nil
		}
		invA := 1 - alpha
		combined := alpha + ba*invA
		invC := 1 / combined
		wB := ba * invA * invC
		wS := alpha * invC
		backdrop.R = backdrop.R*wB + sr*wS
		backdrop.G = backdrop.G*wB + sg*wS
		backdrop.B = backdrop.B*wB + sb*wS
		backdrop.Alpha = combined
		backdrop.Effect = alpha + backdrop.Effect*invA
		return nil
	}
	if ba <= 0 {
		backdrop.R, backdrop.G, backdrop.B = sr, sg, sb
		backdrop.Alpha = alpha
		backdrop.Effect = alpha + backdrop.Effect*(1-alpha)
		return nil
	}
	if code < BlendOther32 {
		br := blendSeparableCode32(code, backdrop.R, sr)
		bg := blendSeparableCode32(code, backdrop.G, sg)
		bb := blendSeparableCode32(code, backdrop.B, sb)
		invA := 1 - alpha
		invBa := 1 - ba
		combined := alpha + ba*invA
		invC := 1 / combined
		wB := invA * ba * invC
		wS := alpha * invBa * invC
		wM := alpha * ba * invC
		backdrop.R = clamp01f32(wB*backdrop.R + wS*sr + wM*br)
		backdrop.G = clamp01f32(wB*backdrop.G + wS*sg + wM*bg)
		backdrop.B = clamp01f32(wB*backdrop.B + wS*sb + wM*bb)
		backdrop.Alpha = combined
		backdrop.Effect = alpha + backdrop.Effect*invA
		return nil
	}
	comp := space.Components()
	var bArr, sArr [4]float64
	bArr[0], bArr[1], bArr[2] = float64(backdrop.R), float64(backdrop.G), float64(backdrop.B)
	sArr[0], sArr[1], sArr[2] = float64(sr), float64(sg), float64(sb)
	values, combined, err := space.Composite(bArr[:comp], sArr[:comp], float64(ba), float64(alpha), mode)
	if err != nil {
		return err
	}
	backdrop.R = float32(values[0])
	if comp >= 3 {
		backdrop.G, backdrop.B = float32(values[1]), float32(values[2])
	} else {
		backdrop.G, backdrop.B = backdrop.R, backdrop.R
	}
	backdrop.Alpha = float32(combined)
	backdrop.Effect = clamp01f32(alpha + backdrop.Effect*(1-alpha))
	return nil
}

// CompositeOver32Span 在扫描线级别批量合成恒定颜色，外提覆盖、软蒙版、混合模式及AlphaIsShape分支
// 入参: dst 目标扫描线切片, covRow 可选RGBA覆盖行（nil表示全行满覆盖1.0）, maskRow 可选单精度软蒙版行, sr 源红或灰分量, sg 源绿分量, sb 源蓝分量, paintAlpha 画刷不透明度, space 混合空间, mode 混合模式名, code 预映射混合枚举, alphaIsShape Alpha是否作为形状通道
// 返回: bool 本行是否存在非零覆盖, error 未支持的混合模式错误
func CompositeOver32Span(dst []CompositePixel32, covRow []byte, maskRow []float32, sr, sg, sb, paintAlpha float32, space *pdfgo.ColorSpace, mode pdfgo.Name, code BlendMode32, alphaIsShape bool) (bool, error) {
	n := len(dst)
	if n == 0 {
		return false, nil
	}
	touched := false
	if !alphaIsShape && code == BlendNormal32 {
		if covRow == nil {
			touched = true
			if maskRow == nil {
				if paintAlpha >= 1 {
					solid := CompositePixel32{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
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
				invA := 1 - paintAlpha
				for i := range n {
					tp := &dst[i]
					da := tp.Alpha
					if da <= 0 {
						tp.R, tp.G, tp.B = sr, sg, sb
						tp.Alpha = paintAlpha
					} else {
						outA := paintAlpha + da*invA
						invOut := 1 / outA
						wB := da * invA * invOut
						wS := paintAlpha * invOut
						tp.R = tp.R*wB + sr*wS
						tp.G = tp.G*wB + sg*wS
						tp.B = tp.B*wB + sb*wS
						tp.Alpha = outA
					}
					tp.Effect = paintAlpha + tp.Effect*invA
					tp.Shape = 1
				}
				return true, nil
			}
			for i := range n {
				sa := paintAlpha * maskRow[i]
				tp := &dst[i]
				if sa >= 1 {
					*tp = CompositePixel32{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
					continue
				}
				if sa > 0 {
					da := tp.Alpha
					if da <= 0 {
						tp.R, tp.G, tp.B = sr, sg, sb
						tp.Alpha = sa
					} else {
						invA := 1 - sa
						outA := sa + da*invA
						invOut := 1 / outA
						wB := da * invA * invOut
						wS := sa * invOut
						tp.R = tp.R*wB + sr*wS
						tp.G = tp.G*wB + sg*wS
						tp.B = tp.B*wB + sb*wS
						tp.Alpha = outA
					}
					tp.Effect = sa + tp.Effect*(1-sa)
				}
				tp.Shape = 1
			}
			return true, nil
		}
		if maskRow == nil {
			for i := range n {
				aByte := covRow[4*i+3]
				if aByte == 0 {
					continue
				}
				touched = true
				tp := &dst[i]
				if aByte == 255 && paintAlpha >= 1 {
					*tp = CompositePixel32{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
					continue
				}
				shape := Inv255LUT32[aByte]
				sa := shape * paintAlpha
				if sa > 0 {
					da := tp.Alpha
					if da <= 0 || sa >= 1 {
						tp.R, tp.G, tp.B = sr, sg, sb
						tp.Alpha = min(sa, 1)
					} else {
						invA := 1 - sa
						outA := sa + da*invA
						invOut := 1 / outA
						wB := da * invA * invOut
						wS := sa * invOut
						tp.R = tp.R*wB + sr*wS
						tp.G = tp.G*wB + sg*wS
						tp.B = tp.B*wB + sb*wS
						tp.Alpha = outA
					}
					tp.Effect = sa + tp.Effect*(1-sa)
				}
				tp.Shape = shape + tp.Shape*(1-shape)
				if tp.Effect > tp.Shape {
					tp.Effect = tp.Shape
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
			tp := &dst[i]
			shape := Inv255LUT32[aByte]
			sa := shape * paintAlpha * maskRow[i]
			if aByte == 255 && sa >= 1 {
				*tp = CompositePixel32{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
				continue
			}
			if sa > 0 {
				da := tp.Alpha
				if da <= 0 || sa >= 1 {
					tp.R, tp.G, tp.B = sr, sg, sb
					tp.Alpha = min(sa, 1)
				} else {
					invA := 1 - sa
					outA := sa + da*invA
					invOut := 1 / outA
					wB := da * invA * invOut
					wS := sa * invOut
					tp.R = tp.R*wB + sr*wS
					tp.G = tp.G*wB + sg*wS
					tp.B = tp.B*wB + sb*wS
					tp.Alpha = outA
				}
				tp.Effect = sa + tp.Effect*(1-sa)
			}
			tp.Shape = shape + tp.Shape*(1-shape)
			if tp.Effect > tp.Shape {
				tp.Effect = tp.Shape
			}
		}
		return touched, nil
	}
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
			if shape == 0 {
				continue
			}
		}
		touched = true
		tp := &dst[i]
		if err := CompositeOver32WithMode(tp, sr, sg, sb, shape*opacity, space, mode, code); err != nil {
			return touched, err
		}
		tp.Shape = shape + tp.Shape*(1-shape)
		if tp.Effect > tp.Shape {
			tp.Effect = tp.Shape
		}
	}
	return touched, nil
}

// CompositeInterpolate32 按形状覆盖率单精度插值预乘颜色及累计透明度
// 入参: target 原像素与输出, source 替换像素, shape 覆盖率
func CompositeInterpolate32(target *CompositePixel32, source CompositePixel32, shape float32) {
	invShape := 1 - shape
	tAlpha, sAlpha := target.Alpha, source.Alpha
	alpha := clamp01f32(tAlpha*invShape + sAlpha*shape)
	if alpha > 0 {
		invA := 1 / alpha
		wT := tAlpha * invShape * invA
		wS := sAlpha * shape * invA
		target.R = clamp01f32(target.R*wT + source.R*wS)
		target.G = clamp01f32(target.G*wT + source.G*wS)
		target.B = clamp01f32(target.B*wT + source.B*wS)
	}
	target.Alpha = alpha
	target.Effect = clamp01f32(target.Effect*invShape + source.Effect*shape)
}

// CompositeKnockout32 按ISO 32000-1单精度挖空公式合并对象结果
// 入参: target 累计组结果, initial 初始背景, source 对象合成结果
func CompositeKnockout32(target *CompositePixel32, initial, source CompositePixel32) {
	f := source.Shape
	if f == 0 && source.Effect == 0 {
		return
	}
	invF := 1 - f
	tAlpha, iAlpha, sAlpha := target.Alpha, initial.Alpha, source.Alpha
	alpha := tAlpha*invF + sAlpha - iAlpha*invF
	if alpha > 0 {
		invA := 1 / alpha
		target.R = clamp01f32((target.R*tAlpha*invF + source.R*sAlpha - initial.R*iAlpha*invF) * invA)
		target.G = clamp01f32((target.G*tAlpha*invF + source.G*sAlpha - initial.G*iAlpha*invF) * invA)
		target.B = clamp01f32((target.B*tAlpha*invF + source.B*sAlpha - initial.B*iAlpha*invF) * invA)
	}
	target.Alpha = clamp01f32(alpha)
	target.Effect = clamp01f32(target.Effect*invF + source.Effect)
	target.Shape = clamp01f32(target.Shape*invF + f)
}

// CompositeGroupRegion32Full 在单精度透明组覆盖区域合并AlphaIsShape缩放、背景移除、混合与形状累计
// 入参: ctx 取消Context, pixels 父组输出, initial 初始背景，nil表示隔离透明底, result 组结果, stride 行跨度, region 覆盖区域, space 组混合空间, opacity 组不透明度, mask 可选单精度软蒙版, mode 混合模式, alphaIsShape Alpha是否作为形状通道
// 返回: error 混合或取消错误
func CompositeGroupRegion32Full(ctx context.Context, pixels, initial, result []CompositePixel32, stride int, region image.Rectangle, space *pdfgo.ColorSpace, opacity float32, mask []float32, mode pdfgo.Name, alphaIsShape bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if region.Empty() {
		return nil
	}
	code := ParseBlendMode32(mode)
	normal := code == BlendNormal32
	if normal && initial == nil {
		for y := region.Min.Y; y < region.Max.Y; y++ {
			if y&15 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			rowStart, rowEnd := y*stride+region.Min.X, y*stride+region.Max.X
			if mask == nil {
				for i := rowStart; i < rowEnd; i++ {
					pixel := &result[i]
					if pixel.Effect == 0 && pixel.Shape == 0 {
						continue
					}
					pShape := pixel.Shape
					if alphaIsShape {
						pShape *= opacity
					}
					cur := &pixels[i]
					effAlpha := pixel.Effect * opacity
					if effAlpha <= 0 {
						if pShape > 0 {
							cur.Shape = cur.Shape + pShape*(1-cur.Shape)
						}
						continue
					}
					sr, sg, sb := pixel.R, pixel.G, pixel.B
					if pixel.Alpha != pixel.Effect {
						scale := pixel.Alpha / pixel.Effect
						sr = clamp01f32(sr * scale)
						sg = clamp01f32(sg * scale)
						sb = clamp01f32(sb * scale)
					}
					if effAlpha >= 1 && pShape >= 1 {
						*cur = CompositePixel32{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
						continue
					}
					bounded := cur.Effect <= cur.Shape && pixel.Effect <= pShape
					if cur.Alpha <= 0 || effAlpha >= 1 {
						cur.R, cur.G, cur.B = sr, sg, sb
						cur.Alpha = min(effAlpha, 1)
					} else {
						invA := 1 - effAlpha
						combined := effAlpha + cur.Alpha*invA
						invC := 1 / combined
						wB := invA * cur.Alpha * invC
						wS := effAlpha * invC
						cur.R = wB*cur.R + wS*sr
						cur.G = wB*cur.G + wS*sg
						cur.B = wB*cur.B + wS*sb
						cur.Alpha = combined
					}
					cur.Effect = effAlpha + cur.Effect*(1-effAlpha)
					shp := pShape + cur.Shape*(1-pShape)
					if bounded && cur.Effect > shp {
						cur.Effect = shp
					}
					cur.Shape = shp
				}
				continue
			}
			for i := rowStart; i < rowEnd; i++ {
				pixel := &result[i]
				if pixel.Effect == 0 && pixel.Shape == 0 {
					continue
				}
				alpha := opacity * mask[i]
				pShape := pixel.Shape
				if alphaIsShape {
					pShape *= alpha
				}
				cur := &pixels[i]
				effAlpha := pixel.Effect * alpha
				if effAlpha <= 0 {
					if pShape > 0 {
						cur.Shape = cur.Shape + pShape*(1-cur.Shape)
					}
					continue
				}
				sr, sg, sb := pixel.R, pixel.G, pixel.B
				if pixel.Alpha != pixel.Effect {
					scale := pixel.Alpha / pixel.Effect
					sr = clamp01f32(sr * scale)
					sg = clamp01f32(sg * scale)
					sb = clamp01f32(sb * scale)
				}
				bounded := cur.Effect <= cur.Shape && pixel.Effect <= pShape
				if cur.Alpha <= 0 || effAlpha >= 1 {
					cur.R, cur.G, cur.B = sr, sg, sb
					cur.Alpha = min(effAlpha, 1)
				} else {
					invA := 1 - effAlpha
					combined := effAlpha + cur.Alpha*invA
					invC := 1 / combined
					wB := invA * cur.Alpha * invC
					wS := effAlpha * invC
					cur.R = wB*cur.R + wS*sr
					cur.G = wB*cur.G + wS*sg
					cur.B = wB*cur.B + wS*sb
					cur.Alpha = combined
				}
				cur.Effect = effAlpha + cur.Effect*(1-effAlpha)
				shp := pShape + cur.Shape*(1-pShape)
				if bounded && cur.Effect > shp {
					cur.Effect = shp
				}
				cur.Shape = shp
			}
		}
		return nil
	}
	if normal && initial != nil {
		for y := region.Min.Y; y < region.Max.Y; y++ {
			if y&15 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			rowStart, rowEnd := y*stride+region.Min.X, y*stride+region.Max.X
			if mask == nil {
				for i := rowStart; i < rowEnd; i++ {
					pixel := &result[i]
					if pixel.Effect == 0 && pixel.Shape == 0 {
						continue
					}
					pShape := pixel.Shape
					if alphaIsShape {
						pShape *= opacity
					}
					cur := &pixels[i]
					effAlpha := pixel.Effect * opacity
					if effAlpha <= 0 {
						if pShape > 0 {
							cur.Shape = cur.Shape + pShape*(1-cur.Shape)
						}
						continue
					}
					init := &initial[i]
					var sr, sg, sb float32
					if (init.Alpha == 0 || pixel.Effect >= 1) && pixel.Alpha == pixel.Effect {
						sr, sg, sb = pixel.R, pixel.G, pixel.B
					} else {
						invEff := 1 - pixel.Effect
						invE := 1 / pixel.Effect
						sr = clamp01f32((pixel.R*pixel.Alpha - init.R*init.Alpha*invEff) * invE)
						sg = clamp01f32((pixel.G*pixel.Alpha - init.G*init.Alpha*invEff) * invE)
						sb = clamp01f32((pixel.B*pixel.Alpha - init.B*init.Alpha*invEff) * invE)
					}
					if effAlpha >= 1 && pShape >= 1 {
						*cur = CompositePixel32{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
						continue
					}
					bounded := cur.Effect <= cur.Shape && pixel.Effect <= pShape
					if cur.Alpha <= 0 || effAlpha >= 1 {
						cur.R, cur.G, cur.B = sr, sg, sb
						cur.Alpha = min(effAlpha, 1)
					} else {
						invA := 1 - effAlpha
						combined := effAlpha + cur.Alpha*invA
						invC := 1 / combined
						wB := invA * cur.Alpha * invC
						wS := effAlpha * invC
						cur.R = wB*cur.R + wS*sr
						cur.G = wB*cur.G + wS*sg
						cur.B = wB*cur.B + wS*sb
						cur.Alpha = combined
					}
					cur.Effect = effAlpha + cur.Effect*(1-effAlpha)
					shp := pShape + cur.Shape*(1-pShape)
					if bounded && cur.Effect > shp {
						cur.Effect = shp
					}
					cur.Shape = shp
				}
				continue
			}
			for i := rowStart; i < rowEnd; i++ {
				pixel := &result[i]
				if pixel.Effect == 0 && pixel.Shape == 0 {
					continue
				}
				alpha := opacity * mask[i]
				pShape := pixel.Shape
				if alphaIsShape {
					pShape *= alpha
				}
				cur := &pixels[i]
				effAlpha := pixel.Effect * alpha
				if effAlpha <= 0 {
					if pShape > 0 {
						cur.Shape = cur.Shape + pShape*(1-cur.Shape)
					}
					continue
				}
				init := &initial[i]
				var sr, sg, sb float32
				if (init.Alpha == 0 || pixel.Effect >= 1) && pixel.Alpha == pixel.Effect {
					sr, sg, sb = pixel.R, pixel.G, pixel.B
				} else {
					invEff := 1 - pixel.Effect
					invE := 1 / pixel.Effect
					sr = clamp01f32((pixel.R*pixel.Alpha - init.R*init.Alpha*invEff) * invE)
					sg = clamp01f32((pixel.G*pixel.Alpha - init.G*init.Alpha*invEff) * invE)
					sb = clamp01f32((pixel.B*pixel.Alpha - init.B*init.Alpha*invEff) * invE)
				}
				bounded := cur.Effect <= cur.Shape && pixel.Effect <= pShape
				if cur.Alpha <= 0 || effAlpha >= 1 {
					cur.R, cur.G, cur.B = sr, sg, sb
					cur.Alpha = min(effAlpha, 1)
				} else {
					invA := 1 - effAlpha
					combined := effAlpha + cur.Alpha*invA
					invC := 1 / combined
					wB := invA * cur.Alpha * invC
					wS := effAlpha * invC
					cur.R = wB*cur.R + wS*sr
					cur.G = wB*cur.G + wS*sg
					cur.B = wB*cur.B + wS*sb
					cur.Alpha = combined
				}
				cur.Effect = effAlpha + cur.Effect*(1-effAlpha)
				shp := pShape + cur.Shape*(1-pShape)
				if bounded && cur.Effect > shp {
					cur.Effect = shp
				}
				cur.Shape = shp
			}
		}
		return nil
	}
	var zero CompositePixel32
	for y := region.Min.Y; y < region.Max.Y; y++ {
		if y&15 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		rowStart, rowEnd := y*stride+region.Min.X, y*stride+region.Max.X
		for i := rowStart; i < rowEnd; i++ {
			pixel := &result[i]
			if pixel.Effect == 0 && pixel.Shape == 0 {
				continue
			}
			alpha := opacity
			if mask != nil {
				alpha *= mask[i]
			}
			pShape := pixel.Shape
			if alphaIsShape {
				pShape *= alpha
			}
			cur := &pixels[i]
			effAlpha := pixel.Effect * alpha
			if effAlpha <= 0 {
				if pShape > 0 {
					cur.Shape = cur.Shape + pShape*(1-cur.Shape)
				}
				continue
			}
			init := &zero
			if initial != nil {
				init = &initial[i]
			}
			var sr, sg, sb float32
			if (init.Alpha == 0 || pixel.Effect >= 1) && pixel.Alpha == pixel.Effect {
				sr, sg, sb = pixel.R, pixel.G, pixel.B
			} else {
				invEff := 1 - pixel.Effect
				invE := 1 / pixel.Effect
				sr = clamp01f32((pixel.R*pixel.Alpha - init.R*init.Alpha*invEff) * invE)
				sg = clamp01f32((pixel.G*pixel.Alpha - init.G*init.Alpha*invEff) * invE)
				sb = clamp01f32((pixel.B*pixel.Alpha - init.B*init.Alpha*invEff) * invE)
			}
			bounded := cur.Effect <= cur.Shape && pixel.Effect <= pShape
			if err := CompositeOver32WithMode(cur, sr, sg, sb, effAlpha, space, mode, code); err != nil {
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

// CompositeWriteTileOutput32 将单精度sRGB或DeviceGray合成块直接量化写入NRGBA输出图像
// 入参: pixels 单精度块像素, output 目标NRGBA图像, x 块左偏移, y 块上偏移, width 块宽, height 块高, gray 是否单通道灰度, flatten 是否平铺白底
func CompositeWriteTileOutput32(pixels []CompositePixel32, output *image.NRGBA, x, y, width, height int, gray, flatten bool) {
	if width <= 0 || height <= 0 {
		return
	}
	if !gray && !flatten {
		for ry := range height {
			srcRow := pixels[ry*width : (ry+1)*width]
			pixRow := output.Pix[(y+ry)*output.Stride+x*4 : (y+ry)*output.Stride+(x+width)*4]
			for rx := range width {
				p := &srcRow[rx]
				if p.Effect == 0 {
					continue
				}
				r := uint32(min(max(p.R, 0), 1)*255 + 0.5)
				g := uint32(min(max(p.G, 0), 1)*255 + 0.5)
				b := uint32(min(max(p.B, 0), 1)*255 + 0.5)
				a := uint32(min(max(p.Alpha, 0), 1)*255 + 0.5)
				binary.LittleEndian.PutUint32(pixRow[rx*4:], r|g<<8|b<<16|a<<24)
			}
		}
		return
	}
	if !gray && flatten {
		for ry := range height {
			srcRow := pixels[ry*width : (ry+1)*width]
			pixRow := output.Pix[(y+ry)*output.Stride+x*4 : (y+ry)*output.Stride+(x+width)*4]
			for rx := range width {
				p := &srcRow[rx]
				if p.Effect == 0 {
					continue
				}
				a := p.Alpha
				var r, g, b uint32
				if a >= 1 {
					r = uint32(min(max(p.R, 0), 1)*255 + 0.5)
					g = uint32(min(max(p.G, 0), 1)*255 + 0.5)
					b = uint32(min(max(p.B, 0), 1)*255 + 0.5)
				} else {
					invA := 1 - a
					r = uint32(min(max(a*p.R+invA, 0), 1)*255 + 0.5)
					g = uint32(min(max(a*p.G+invA, 0), 1)*255 + 0.5)
					b = uint32(min(max(a*p.B+invA, 0), 1)*255 + 0.5)
				}
				binary.LittleEndian.PutUint32(pixRow[rx*4:], r|g<<8|b<<16|0xff000000)
			}
		}
		return
	}
	for ry := range height {
		srcRow := pixels[ry*width : (ry+1)*width]
		pixRow := output.Pix[(y+ry)*output.Stride+x*4 : (y+ry)*output.Stride+(x+width)*4]
		for rx := range width {
			p := &srcRow[rx]
			if p.Effect == 0 {
				continue
			}
			v := p.R
			a := p.Alpha
			if flatten {
				if a < 1 {
					v = a*v + (1 - a)
				}
				a = 1
			}
			g := uint32(min(max(v, 0), 1)*255 + 0.5)
			aa := uint32(min(max(a, 0), 1)*255 + 0.5)
			binary.LittleEndian.PutUint32(pixRow[rx*4:], g|g<<8|g<<16|aa<<24)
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
