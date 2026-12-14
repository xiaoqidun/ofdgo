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

package ofdgo

import (
	"fmt"
	"image"
	"math"

	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	"github.com/xiaoqidun/pdfgo"
)

// 图像直接采样视图格式常量
const (
	pdfImageSampleNone uint8 = iota
	pdfImageSampleRGBA8
	pdfImageSampleGray8
	pdfImageSampleCMYK8
	pdfImageSampleRGBA16
	pdfImageSampleGray16
)

// pdfInv65535F32 预计算16位样本到单精度单位区间倒数
const pdfInv65535F32 float32 = 1.0 / 65535.0

// pdfInv255LUT64 预计算8位样本到双精度单位区间映射表
var pdfInv255LUT64 = func() [256]float64 {
	var lut [256]float64
	for i := range lut {
		lut[i] = float64(i) / 255
	}
	return lut
}()

// pdfCompositeImageSampler 将单张图像的逆矩阵、像素视图、蒙版底色与色彩转换器提到像素循环外复用
type pdfCompositeImageSampler struct {
	mark        *pdfgo.ImageMark
	space       *pdfgo.ColorSpace
	inverse     pdfgo.Matrix
	process     *pdfgo.ImageProcess
	source      *pdfgo.ImageComponents
	fastPix     []byte
	fastPix16   []uint16
	fastStride  int
	fastKind    uint8
	bounds      image.Rectangle
	dx, dy      int
	fdx, fdy    float64
	interpolate bool
	imageMask   bool
	maskPattern bool
	maskSolid   bool
	maskColor   [4]float64
	maskVisible bool
	sameSpace   bool
	hasGrayLUT  bool
	grayLUT     [256][3]float32
	srcComps    int
	converter   pdfgo.ColorConverter
	cacheColor  *pdfCompositeImageColor
	localColor  pdfCompositeImageColor
	convertBuf  [4]float64
}

// draw 按原始顺序在当前颜色空间绘制图元及透明组
// 入参: nodes 图元, pixels 背景与输出像素, space 混合空间
// 返回: error 几何或颜色错误
func (c *pdfCompositor) draw(nodes []pdfCompositeNode, pixels []pdfCompositePixel, space *pdfgo.ColorSpace) error {
	if err := c.importer.ctx.Err(); err != nil {
		return err
	}
	for _, node := range nodes {
		if err := c.importer.ctx.Err(); err != nil {
			return err
		}
		if node.group != nil {
			if err := c.drawGroup(node, pixels, space); err != nil {
				return err
			}
			continue
		}
		if err := c.drawMark(node, pixels, space); err != nil {
			return err
		}
	}
	return nil
}

// drawMark 将填充与描边作为同一对象，保留重叠区域的挖空和叠印语义
// 入参: node 图元, pixels 背景与输出像素, space 混合空间
// 返回: error 几何或颜色错误
func (c *pdfCompositor) drawMark(node pdfCompositeNode, pixels []pdfCompositePixel, space *pdfgo.ColorSpace) error {
	box, err := c.markBounds(node)
	if err != nil {
		return err
	}
	region := c.pixelBounds(box)
	if region.Empty() {
		return nil
	}
	style, fill, stroke := node.style()
	mask, err := c.mask(style.SoftMask, space)
	if err != nil {
		return err
	}
	var initial []pdfCompositePixel
	var initialChannels []uint8
	result := pixels
	grouped := fill && stroke && (style.FillOverprint || style.StrokeOverprint) && style.Fill.Alpha == style.Stroke.Alpha
	if fill && stroke {
		initial = c.acquirePixels(len(pixels))
		defer c.releasePixels(initial)
		if c.channels != nil && !grouped {
			initialChannels = c.acquireChannels(len(c.channels))
			defer c.releaseChannels(initialChannels)
		}
		if grouped {
			result = c.acquirePixels(len(pixels))
			defer c.releasePixels(result)
		}
		for y := region.Min.Y; y < region.Max.Y; y++ {
			start, end := y*c.width+region.Min.X, y*c.width+region.Max.X
			copy(initial[start:end], pixels[start:end])
			if initialChannels != nil {
				copy(initialChannels[start:end], c.channels[start:end])
			}
			if grouped {
				copy(result[start:end], pixels[start:end])
				for i := start; i < end; i++ {
					result[i].Effect = 0
					result[i].Shape = 0
				}
			}
		}
	}
	for _, outline := range []bool{false, true} {
		if outline && !stroke || !outline && !fill {
			continue
		}
		paint, overprint := style.Fill, style.FillOverprint
		if outline {
			paint, overprint = style.Stroke, style.StrokeOverprint
		}
		mode, paintMask := style.BlendMode, mask
		var knockout []pdfCompositePixel
		if grouped {
			paint.Alpha, mode, paintMask = 1, "Normal", nil
		} else if outline {
			knockout = initial
		}
		if err := c.drawPaint(node, outline, paint, mode, overprint, paintMask, knockout, initialChannels, result, space); err != nil {
			return err
		}
	}
	if grouped {
		return codecpdf.CompositeGroupRegion(c.importer.ctx, pixels, initial, result, c.width, region, space, space, style.Fill.Alpha, mask, style.BlendMode, style.RenderingIntent, style.ColorConversion)
	}
	return nil
}

// drawPaint 结合几何覆盖与源颜色绘制一个填充或描边
// 入参: node 图元, outline 描边标志, paint 画刷, mode 混合模式, overprint 叠印标志, mask 蒙版, initial 挖空初始背景, initialChannels 初始通道, pixels 输出, space 混合空间
// 返回: error 几何或颜色错误
func (c *pdfCompositor) drawPaint(node pdfCompositeNode, outline bool, paint pdfgo.Paint, mode pdfgo.Name, overprint bool, mask []float64, initial []pdfCompositePixel, initialChannels []uint8, pixels []pdfCompositePixel, space *pdfgo.ColorSpace) error {
	coverage, covRect, err := c.coverageRect(node, outline)
	if err != nil || coverage == nil {
		return err
	}
	defer c.releaseCoverage(coverage)
	style, _, _ := node.style()
	var transfer *pdfgo.TransferFunction
	imageShape := false
	if c.transfers != nil {
		transfer, err = c.selectTransfer(node, outline)
		if err != nil {
			return err
		}
	}
	if node.image != nil && (node.image.Image.ImageMask || node.image.Image.Mask != nil) {
		soft, err := node.image.Image.HasSoftMask()
		if err != nil {
			return err
		}
		imageShape = !soft
	}
	var processMask [4]bool
	processOverprint := false
	var nativePaint *pdfgo.Paint
	if !c.softMask && space.Model == "DeviceCMYK" && !space.Calibrated() {
		if node.image != nil && !node.image.Image.ImageMask {
			if overprint {
				processMask, processOverprint, err = codecpdf.ImageProcessColorants(node.image.Image)
				if err != nil {
					return err
				}
			}
		} else {
			if overprint {
				processMask, processOverprint = paint.Process.CMYKMask()
			}
			if paint.Colorant != nil {
				nativePaint, processMask, err = codecpdf.NativePaint(paint, space, style.RenderingIntent)
				if err != nil {
					return err
				}
				processOverprint = overprint && nativePaint != nil
			}
		}
	}
	var colorants *codecpdf.ShadingColorants
	if node.image == nil || node.image.Image.ImageMask {
		colorants = codecpdf.PrepareShadingColorants(paint, space, c.softMask)
		if colorants != nil && overprint {
			processMask, processOverprint = colorants.Process.Mask(), true
		}
	}
	step := 25.4 / c.importer.rasterDPI
	solid := paint.Axial == nil && paint.Radial == nil && paint.Function == nil && paint.Tiling == nil && paint.Mesh == nil && paint.Shading == nil
	uniform := node.image == nil && solid
	compatible := overprint && !processOverprint && style.OverprintMode == 1 && solid && (node.image == nil || node.image.Image.ImageMask) && paint.SourceSpace == "DeviceCMYK" && space.Model == "DeviceCMYK" && !space.Calibrated()
	sourceSpace := paint.SourceSpace
	if node.image != nil && !node.image.Image.ImageMask && transfer != nil && c.transferModel == "DeviceCMYK" {
		sourceSpace, err = node.image.Image.ColorSpaceFamily()
		if err != nil {
			return err
		}
	}
	var marked *[4]bool
	if processOverprint {
		marked = &processMask
	}
	if transfer != nil && c.transferModel == "DeviceCMYK" && !processOverprint && sourceSpace == "DeviceGray" {
		transfer = transfer.SelectChannels([4]bool{false, false, false, true})
	}
	var transferVariants [16]*pdfgo.TransferFunction
	var transferSelected [16]bool
	var pattern []pdfCompositePixel
	var patternChannels []uint8
	if (paint.Shading != nil || paint.Tiling != nil) && (node.image == nil || node.image.Image.ImageMask) && (c.channels != nil || c.transfers != nil) {
		patternChannels = c.acquireChannels(len(pixels))
		defer c.releaseChannels(patternChannels)
		clear(patternChannels)
	}
	if paint.Shading != nil && (node.image == nil || node.image.Image.ImageMask) {
		backdrop := pixels
		if initial != nil {
			backdrop = initial
		}
		pattern, err = c.shadingPattern(paint.Shading, node, outline, backdrop, space, patternChannels)
		if err != nil {
			return err
		}
		defer c.releasePixels(pattern)
	}
	if paint.Tiling != nil && (node.image == nil || node.image.Image.ImageMask) {
		backdrop := pixels
		if initial != nil {
			backdrop = initial
		}
		pattern, err = c.tiling(paint, backdrop, space, patternChannels)
		if err != nil {
			return err
		}
		defer c.releasePixels(pattern)
	}
	var shading []pdfShadingPixel
	if paint.Mesh != nil && (node.image == nil || node.image.Image.ImageMask) {
		shading, err = c.mesh(paint.Mesh, space, style.ColorConversion)
		if err != nil {
			return err
		}
	} else if (paint.Axial != nil || paint.Radial != nil || paint.Function != nil) && (node.image == nil || node.image.Image.ImageMask) {
		shading, err = c.gradient(paint, space, &node, outline)
		if err != nil {
			return err
		}
	}
	var uniformValues [4]float64
	var uniformPoint pdfgo.Point
	uniformChannels := pdfTransferChannels
	selectChannels := (c.channels != nil || transfer != nil && c.transferModel == "DeviceCMYK") && (compatible || marked != nil || patternChannels != nil)
	uniformReady := false
	var sampler *pdfCompositeColorSampler
	if g := paint.Axial; (node.image == nil || node.image.Image.ImageMask) && shading == nil && g != nil && g.Bounds == nil && g.Background == nil {
		sampler = &pdfCompositeColorSampler{paint: paint, space: space, intent: style.RenderingIntent, conversion: style.ColorConversion, colorants: colorants}
	}
	if g := paint.Radial; (node.image == nil || node.image.Image.ImageMask) && shading == nil && g != nil && g.Bounds == nil && g.Background == nil {
		sampler = &pdfCompositeColorSampler{paint: paint, space: space, intent: style.RenderingIntent, conversion: style.ColorConversion, colorants: colorants}
	}
	region := covRect
	if sampler != nil && node.image == nil && !region.Empty() && c.inverse[1] == 0 && c.inverse[2] == 0 {
		first := c.inverse.Apply(pdfgo.Point{X: c.box.X + (float64(region.Min.X)+.5)*step, Y: c.box.Y + (float64(region.Min.Y)+.5)*step})
		last := c.inverse.Apply(pdfgo.Point{X: c.box.X + (float64(region.Max.X)-.5)*step, Y: c.box.Y + (float64(region.Max.Y)-.5)*step})
		if sampler.constant(first, last) {
			uniform, uniformPoint = true, first
		}
	}
	var imgSampler *pdfCompositeImageSampler
	if node.image != nil && !region.Empty() {
		imgSampler, err = c.prepareImageSampler(node.image, space)
		if err != nil {
			return err
		}
	}
	var previous, composed pdfCompositePixel
	var previousValues [4]float64
	var previousAlpha float64
	composedReady := false
	originRecorded := c.origins == nil
	covW := covRect.Dx()
	pageDx, pageDy := c.inverse[0]*step, c.inverse[1]*step
	for y := region.Min.Y; y < region.Max.Y; y++ {
		if err := c.importer.ctx.Err(); err != nil {
			return err
		}
		cy := y - covRect.Min.Y
		row := codecpdf.CoverageRow(coverage, cy, 0, covW)
		pagePt := c.inverse.Apply(pdfgo.Point{X: c.box.X + (float64(region.Min.X)+.5)*step, Y: c.box.Y + (float64(y)+.5)*step})
		for x := region.Min.X; x < region.Max.X; x++ {
			curPt := pagePt
			pagePt.X += pageDx
			pagePt.Y += pageDy
			cx := x - covRect.Min.X
			var a uint32
			if row != nil {
				a = uint32(row[4*cx+3]) * 257
			} else {
				a = baseimage.AlphaAt(coverage, cx, cy)
			}
			if a == 0 {
				continue
			}
			index := y*c.width + x
			shape, opacity := float64(a)/65535, paint.Alpha
			selectionShape := 1.0
			if mask != nil {
				opacity *= mask[index]
			}
			var values [4]float64
			if pattern != nil {
				sample := pattern[index]
				if patternChannels != nil && patternChannels[index]&pdfTransferShape == 0 {
					selectionShape = 0
				}
				values = sample.Values
				if paint.Shading != nil {
					shape = sample.Shape
				} else {
					shape *= sample.Shape
				}
				if sample.Shape != 0 {
					opacity *= sample.Alpha / sample.Shape
				}
				if node.image != nil && paint.Shading == nil {
					var alpha float64
					_, alpha, err = imgSampler.color(curPt)
					if imageShape {
						selectionShape *= alpha
						shape *= alpha
					} else {
						opacity *= alpha
					}
				}
			} else if shading != nil {
				values = shading[index].Values
				if paint.Mesh == nil {
					shape = shading[index].Shape
				} else {
					shape *= shading[index].Shape
				}
				if node.image != nil && paint.Mesh != nil {
					var alpha float64
					_, alpha, err = imgSampler.color(curPt)
					if imageShape {
						selectionShape *= alpha
					}
					if c.shadingSource || imageShape {
						shape *= alpha
					} else {
						opacity *= alpha
					}
				}
			} else if uniform {
				if !uniformReady {
					if sampler != nil {
						uniformValues, _, err = sampler.color(uniformPoint)
					} else if nativePaint != nil {
						uniformValues = nativePaint.Values
					} else {
						uniformValues, _, err = codecpdf.CompositeColor(paint, pdfgo.Point{}, space, style.RenderingIntent, style.ColorConversion)
					}
					if selectChannels {
						uniformChannels = 0
						for j, selected := range codecpdf.PaintChannels(uniformValues, compatible, marked) {
							if selected {
								uniformChannels |= 1 << j
							}
						}
					}
					uniformReady = true
				}
				values = uniformValues
			} else {
				if node.image != nil {
					var alpha float64
					values, alpha, err = imgSampler.color(curPt)
					if nativePaint != nil {
						values = nativePaint.Values
					}
					if err == nil && sampler != nil {
						var visible bool
						values, visible, err = sampler.color(curPt)
						if !visible {
							alpha = 0
						}
					}
					if imageShape {
						selectionShape *= alpha
					}
					if c.shadingSource || imageShape {
						shape *= alpha
					} else {
						opacity *= alpha
					}
				} else {
					var visible bool
					if sampler != nil {
						values, visible, err = sampler.color(curPt)
					} else {
						values, visible, err = codecpdf.CompositeColor(paint, curPt, space, style.RenderingIntent, style.ColorConversion)
					}
					if !visible {
						shape = 0
					}
				}
			}
			if err != nil {
				return err
			}
			if style.AlphaIsShape {
				shape, opacity = shape*opacity, 1
			}
			if !originRecorded && shape != 0 {
				switch {
				case node.path != nil:
					c.origins.add(node.path.Sequence)
				case node.text != nil:
					origin := c.importer.textOrigin(*node.text)
					c.origins.add(origin.sequence)
					for _, sequence := range origin.related {
						c.origins.add(sequence)
					}
				case node.image != nil:
					c.origins.add(node.image.Sequence)
				}
				originRecorded = true
			}
			if initial != nil {
				ip := &initial[index]
				var pixel pdfCompositePixel
				if composedReady && ip.Alpha == previous.Alpha && ip.Effect == previous.Effect && ip.Shape == previous.Shape && ip.Values == previous.Values && values == previousValues && opacity == previousAlpha {
					pixel = composed
				} else {
					previous, previousValues, previousAlpha = *ip, values, opacity
					pixel = previous
					if err := codecpdf.CompositePaintOver(&pixel, values, opacity, space, mode, compatible, marked); err != nil {
						return err
					}
					composed, composedReady = pixel, true
				}
				if shape == 1 {
					tp := &pixels[index]
					tp.Values = pixel.Values
					tp.Alpha = pixel.Alpha
					tp.Effect = pixel.Effect
					tp.Shape = 1
				} else {
					if err := codecpdf.CompositeInterpolate(&pixels[index], pixel, shape); err != nil {
						return err
					}
					pixels[index].Shape = pixels[index].Shape*(1-shape) + shape
					if pixels[index].Effect > pixels[index].Shape {
						pixels[index].Effect = pixels[index].Shape
					}
				}
			} else {
				alpha := shape * opacity
				tp := &pixels[index]
				if composedReady && tp.Alpha == previous.Alpha && tp.Effect == previous.Effect && tp.Shape == previous.Shape && tp.Values == previous.Values && values == previousValues && alpha == previousAlpha {
					*tp = composed
				} else {
					previous, previousValues, previousAlpha = *tp, values, alpha
					if err := codecpdf.CompositePaintOver(tp, values, alpha, space, mode, compatible, marked); err != nil {
						return err
					}
					composed, composedReady = *tp, true
				}
				tp.Shape = shape + tp.Shape*(1-shape)
				if tp.Effect > tp.Shape {
					tp.Effect = tp.Shape
				}
			}
			bits := pdfTransferChannels
			if selectChannels {
				if uniformReady {
					bits = uniformChannels
				} else {
					bits = 0
					for j, selected := range codecpdf.PaintChannels(values, compatible, marked) {
						if selected {
							bits |= 1 << j
						}
					}
				}
				if patternChannels != nil {
					bits &= patternChannels[index]
				}
			}
			if c.channels != nil && shape != 0 && selectionShape != 0 {
				if initialChannels != nil && initial != nil {
					c.channels[index] = initialChannels[index]
				}
				c.channels[index] |= bits | pdfTransferShape
			}
			if c.transfers != nil && shape != 0 && selectionShape != 0 {
				selected := transfer
				if transfer != nil && c.transferModel == "DeviceCMYK" && bits != pdfTransferChannels {
					if !transferSelected[bits] {
						var channels [4]bool
						for j := range channels {
							channels[j] = bits&(1<<j) != 0
						}
						transferVariants[bits] = transfer.SelectChannels(channels)
						transferSelected[bits] = true
					}
					selected = transferVariants[bits]
				}
				c.transfers[index] = selected
			}
		}
	}
	return nil
}

// drawGroup 按隔离标志保留初始背景，移除背景贡献后应用组透明度
// 非隔离同空间的非挖空组借用父组背景，子组只写入独立结果缓冲
// 入参: node 透明组, pixels 父组像素, parent 父混合空间
// 返回: error 颜色或合成错误
func (c *pdfCompositor) drawGroup(node pdfCompositeNode, pixels []pdfCompositePixel, parent *pdfgo.ColorSpace) error {
	g := node.group
	b, err := c.groupBounds(node)
	if err != nil {
		return err
	}
	if b.W <= 0 || b.H <= 0 || b.X >= c.box.X+c.box.W || b.Y >= c.box.Y+c.box.H || b.X+b.W <= c.box.X || b.Y+b.H <= c.box.Y {
		return nil
	}
	region := c.pixelBounds(b)
	if region.Empty() {
		return nil
	}
	blocked := c.transferBlocked
	c.transferBlocked = blocked || g.Alpha != 1 || g.SoftMask != nil || !codecpdf.NormalBlend(g.BlendMode)
	defer func() { c.transferBlocked = blocked }()
	if c.transfers != nil && node.textObject != nil && !c.transferBlocked {
		for _, child := range node.children {
			opaque, err := c.importer.transferOpaque(child)
			if err != nil {
				return err
			}
			if !opaque {
				c.transferBlocked = true
				break
			}
		}
	}
	space := g.ColorSpace
	if space == nil {
		space = parent
	}
	sameSpace := space.Equal(parent)
	sharedInitial := !g.Isolated && !g.Knockout && sameSpace
	if sharedInitial && g.Alpha == 1 && g.SoftMask == nil && codecpdf.NormalBlend(g.BlendMode) {
		return c.draw(node.children, pixels, space)
	}
	subW, subH := region.Dx(), region.Dy()
	if subW < c.width || subH < c.height {
		step := 25.4 / c.importer.rasterDPI
		sub := *c
		sub.box = Box{X: c.box.X + float64(region.Min.X)*step, Y: c.box.Y + float64(region.Min.Y)*step, W: float64(subW) * step, H: float64(subH) * step}
		sub.width, sub.height = subW, subH
		sub.masks = map[*pdfgo.SoftMask][]float64{}
		sub.clipMasks = nil
		sub.gradients, sub.meshes = nil, nil
		subCount := subW * subH
		subPixels := c.acquirePixels(subCount)
		defer c.releasePixels(subPixels)
		if c.channels != nil {
			sub.channels = c.acquireChannels(subCount)
			defer c.releaseChannels(sub.channels)
		}
		if c.transfers != nil {
			sub.transfers = make([]*pdfgo.TransferFunction, subCount)
		}
		for y := range subH {
			srcOff := (region.Min.Y+y)*c.width + region.Min.X
			dstOff := y * subW
			copy(subPixels[dstOff:dstOff+subW], pixels[srcOff:srcOff+subW])
			if sub.channels != nil {
				copy(sub.channels[dstOff:dstOff+subW], c.channels[srcOff:srcOff+subW])
			}
			if sub.transfers != nil {
				copy(sub.transfers[dstOff:dstOff+subW], c.transfers[srcOff:srcOff+subW])
			}
		}
		err := sub.drawGroupRegion(node, subPixels, parent, space, sameSpace, sharedInitial, image.Rect(0, 0, subW, subH))
		sub.releaseMasks()
		if err != nil {
			return err
		}
		for y := range subH {
			dstOff := (region.Min.Y+y)*c.width + region.Min.X
			srcOff := y * subW
			copy(pixels[dstOff:dstOff+subW], subPixels[srcOff:srcOff+subW])
			if sub.channels != nil {
				copy(c.channels[dstOff:dstOff+subW], sub.channels[srcOff:srcOff+subW])
			}
			if sub.transfers != nil {
				copy(c.transfers[dstOff:dstOff+subW], sub.transfers[srcOff:srcOff+subW])
			}
		}
		return nil
	}
	return c.drawGroupRegion(node, pixels, parent, space, sameSpace, sharedInitial, region)
}

// drawGroupRegion 在已紧致对齐的像素区域内执行透明组隔离、挖空与混合合成
// 入参: node 透明组, pixels 父区域像素, parent 父混合空间, space 组混合空间, sameSpace 空间是否相同, sharedInitial 是否共享背景, region 目标区域
// 返回: error 颜色或合成错误
func (c *pdfCompositor) drawGroupRegion(node pdfCompositeNode, pixels []pdfCompositePixel, parent, space *pdfgo.ColorSpace, sameSpace, sharedInitial bool, region image.Rectangle) error {
	g := node.group
	var initial []pdfCompositePixel
	if sharedInitial {
		initial = pixels
	} else if !g.Isolated || g.Knockout {
		initial = c.acquirePixels(len(pixels))
		defer c.releasePixels(initial)
	}
	result := c.acquirePixels(len(pixels))
	defer c.releasePixels(result)
	if g.Isolated {
		if initial != nil {
			clear(initial)
		}
		clear(result)
	} else {
		background := initial
		if sharedInitial {
			background = result
		}
		var converter pdfgo.ColorConverter
		if !sameSpace {
			var err error
			converter, err = space.PrepareConversion(parent, g.RenderingIntent, g.ColorConversion)
			if err != nil {
				return err
			}
		}
		components := parent.Components()
		if !sameSpace && parent.Model != "Lab" && converter.SourceComponents() > 0 && converter.DestinationComponents() > 0 {
			srcC, dstC := converter.SourceComponents(), converter.DestinationComponents()
			batchSrc := make([]float64, 0, min(len(pixels), 1024)*srcC)
			batchDst := make([]float64, 0, min(len(pixels), 1024)*dstC)
			batchIdx := make([]int, 0, min(len(pixels), 1024))
			flushBg := func() error {
				if len(batchIdx) == 0 {
					return nil
				}
				batchDst = batchDst[:len(batchIdx)*dstC]
				if err := converter.ConvertSlice(batchDst, batchSrc); err != nil {
					return err
				}
				for k, idx := range batchIdx {
					var v [4]float64
					copy(v[:dstC], batchDst[k*dstC:(k+1)*dstC])
					background[idx] = pdfCompositePixel{Values: v, Alpha: pixels[idx].Alpha}
				}
				batchSrc = batchSrc[:0]
				batchIdx = batchIdx[:0]
				return nil
			}
			for i := range pixels {
				if i%pdfCompositeTileSize == 0 {
					if err := c.importer.ctx.Err(); err != nil {
						return err
					}
				}
				pixel := &pixels[i]
				if pixel.Alpha == 0 {
					background[i] = pdfCompositePixel{}
					continue
				}
				batchSrc = append(batchSrc, pixel.Values[:srcC]...)
				batchIdx = append(batchIdx, i)
				if len(batchIdx) == 1024 {
					if err := flushBg(); err != nil {
						return err
					}
				}
			}
			if err := flushBg(); err != nil {
				return err
			}
		} else {
			var prevIn, prevOut [4]float64
			prevReady := false
			for i := range pixels {
				if i%pdfCompositeTileSize == 0 {
					if err := c.importer.ctx.Err(); err != nil {
						return err
					}
				}
				pixel := &pixels[i]
				if pixel.Alpha == 0 {
					background[i] = pdfCompositePixel{}
					continue
				}
				values := pixel.Values
				if !sameSpace {
					if prevReady && values == prevIn {
						values = prevOut
					} else {
						converted, err := converter.Convert(values[:components])
						if err != nil {
							return err
						}
						prevIn, prevOut, prevReady = values, converted, true
						values = converted
					}
				}
				background[i] = pdfCompositePixel{Values: values, Alpha: pixel.Alpha}
			}
		}
		if !sharedInitial {
			copy(result, initial)
		}
	}
	local := *c
	if c.channels != nil {
		local.channels = c.acquireChannels(len(c.channels))
		defer c.releaseChannels(local.channels)
		if g.Isolated {
			clear(local.channels)
		} else {
			copy(local.channels, c.channels)
		}
	}
	if g.Knockout {
		if err := local.drawKnockout(node.children, initial, result, space); err != nil {
			return err
		}
	} else {
		if err := local.draw(node.children, result, space); err != nil {
			return err
		}
	}
	c.gradients, c.meshes, c.clipMasks = local.gradients, local.meshes, local.clipMasks
	mask, err := c.mask(g.SoftMask, parent)
	if err != nil {
		return err
	}
	if g.AlphaIsShape {
		for i := range result {
			if i%pdfCompositeTileSize == 0 {
				if err := c.importer.ctx.Err(); err != nil {
					return err
				}
			}
			scale := g.Alpha
			if mask != nil {
				scale *= mask[i]
			}
			result[i].Shape *= scale
		}
	}
	if err := codecpdf.CompositeGroupRegion(c.importer.ctx, pixels, initial, result, c.width, region, space, parent, g.Alpha, mask, g.BlendMode, g.RenderingIntent, g.ColorConversion); err != nil {
		return err
	}
	if c.channels != nil {
		independent := g.Isolated || !space.Equal(parent)
		for y := region.Min.Y; y < region.Max.Y; y++ {
			if err := c.importer.ctx.Err(); err != nil {
				return err
			}
			for i, end := y*c.width+region.Min.X, y*c.width+region.Max.X; i < end; i++ {
				if result[i].Shape != 0 && local.channels[i]&pdfTransferShape != 0 {
					c.channels[i] = local.channels[i]
					if independent {
						c.channels[i] |= pdfTransferChannels
					}
				}
			}
		}
	}
	return nil
}

// drawKnockout 将每个对象与组初始背景合成，再按对象形状替换先前对象
// 入参: nodes 待绘制节点列表, initial 组初始背景像素, pixels 当前累积像素, space 组颜色空间
// 返回: error 绘制或取消错误
func (c *pdfCompositor) drawKnockout(nodes []pdfCompositeNode, initial, pixels []pdfCompositePixel, space *pdfgo.ColorSpace) error {
	if err := c.importer.ctx.Err(); err != nil {
		return err
	}
	var candidate []pdfCompositePixel
	var initialChannels []uint8
	var localChannels []uint8
	local := *c
	if c.channels != nil {
		initialChannels = c.acquireChannels(len(c.channels))
		defer c.releaseChannels(initialChannels)
		copy(initialChannels, c.channels)
	}
	ensureCandidate := func() {
		if candidate == nil {
			candidate = c.acquirePixels(len(initial))
			copy(candidate, initial)
			if initialChannels != nil {
				localChannels = c.acquireChannels(len(c.channels))
				copy(localChannels, initialChannels)
				local.channels = localChannels
			}
		}
	}
	defer func() {
		if candidate != nil {
			c.releasePixels(candidate)
		}
		if localChannels != nil {
			c.releaseChannels(localChannels)
		}
	}()
	for _, node := range nodes {
		if node.group == nil {
			style, fill, stroke := node.style()
			if fill != stroke {
				box, err := c.markBounds(node)
				if err != nil {
					return err
				}
				if c.pixelBounds(box).Empty() {
					continue
				}
				paint, overprint := style.Fill, style.FillOverprint
				if stroke {
					paint, overprint = style.Stroke, style.StrokeOverprint
				}
				if c.channels == nil || paint.Tiling == nil {
					mask, err := c.mask(style.SoftMask, space)
					if err != nil {
						return err
					}
					if err := c.drawPaint(node, stroke, paint, style.BlendMode, overprint, mask, initial, initialChannels, pixels, space); err != nil {
						return err
					}
					continue
				}
			}
		}
		var box Box
		var err error
		if node.group != nil {
			box, err = c.groupBounds(node)
		} else {
			box, err = c.markBounds(node)
		}
		if err != nil {
			return err
		}
		region := c.pixelBounds(box)
		if region.Empty() {
			continue
		}
		ensureCandidate()
		if err := local.draw([]pdfCompositeNode{node}, candidate, space); err != nil {
			return err
		}
		isGroup := node.group != nil
		for y := region.Min.Y; y < region.Max.Y; y++ {
			if y&15 == 0 {
				if err := c.importer.ctx.Err(); err != nil {
					return err
				}
			}
			rowStart := y*c.width + region.Min.X
			rowEnd := y*c.width + region.Max.X
			if !isGroup {
				for i := rowStart; i < rowEnd; i++ {
					cp := &candidate[i]
					if cp.Shape == 0 {
						continue
					}
					src := *cp
					init := initial[i]
					*cp = init
					if err := codecpdf.CompositeKnockoutFast(&pixels[i], init, src); err != nil {
						return err
					}
					if initialChannels != nil {
						c.channels[i] = local.channels[i]
						local.channels[i] = initialChannels[i]
					}
				}
				continue
			}
			for i := rowStart; i < rowEnd; i++ {
				cp := &candidate[i]
				ip := &initial[i]
				if cp.Shape == 0 && cp.Alpha == ip.Alpha && cp.Effect == ip.Effect && cp.Values == ip.Values {
					if initialChannels != nil && local.channels[i] != initialChannels[i] {
						local.channels[i] = initialChannels[i]
					}
					continue
				}
				src := *cp
				init := *ip
				*cp = init
				if src.Shape != 0 {
					if err := codecpdf.CompositeKnockoutFast(&pixels[i], init, src); err != nil {
						return err
					}
					if initialChannels != nil {
						c.channels[i] = local.channels[i]
					}
				}
				if initialChannels != nil {
					local.channels[i] = initialChannels[i]
				}
			}
		}
	}
	if candidate != nil {
		c.gradients, c.meshes, c.clipMasks = local.gradients, local.meshes, local.clipMasks
	}
	return nil
}

// mask 在组颜色空间计算蒙版，保留背景色、组隔离和亮度传递
// 入参: mask 蒙版或空值, inherited 未指定蒙版空间时继承的空间
// 返回: []float64 蒙版透明度或空值, error 蒙版错误
func (c *pdfCompositor) mask(mask *pdfgo.SoftMask, inherited *pdfgo.ColorSpace) ([]float64, error) {
	if err := c.importer.ctx.Err(); err != nil {
		return nil, err
	}
	if mask == nil {
		return nil, nil
	}
	if cached, ok := c.masks[mask]; ok {
		return cached, nil
	}
	if c.masks == nil {
		c.masks = map[*pdfgo.SoftMask][]float64{}
	}
	nodes, ok := c.cache.masks[mask]
	var err error
	if !ok {
		nodes, err = c.importer.collectCompositeNodes(func(v pdfgo.Visitor) error { return mask.Walk(c.importer.ctx, v) }, false)
		if err != nil {
			return nil, err
		}
		c.cache.masks[mask] = nodes
	}
	space := mask.ColorSpace
	if space == nil {
		space = inherited
	}
	count := c.width * c.height
	allOutside := false
	if mask.Subtype == "Alpha" {
		if len(nodes) == 0 {
			allOutside = true
		} else if len(nodes) == 1 && nodes[0].group != nil && nodes[0].group.Matrix != (pdfgo.Matrix{}) {
			g := nodes[0].group
			if gInv, ok := g.Matrix.Inverse(); ok {
				maskBounds := g.Bounds
				toForm := gInv.Mul(c.inverse)
				corners := [4]pdfgo.Point{
					toForm.Apply(pdfgo.Point{X: c.box.X, Y: c.box.Y}),
					toForm.Apply(pdfgo.Point{X: c.box.X + c.box.W, Y: c.box.Y}),
					toForm.Apply(pdfgo.Point{X: c.box.X + c.box.W, Y: c.box.Y + c.box.H}),
					toForm.Apply(pdfgo.Point{X: c.box.X, Y: c.box.Y + c.box.H}),
				}
				minX, minY := corners[0].X, corners[0].Y
				maxX, maxY := corners[0].X, corners[0].Y
				for _, pt := range corners[1:] {
					minX, minY = math.Min(minX, pt.X), math.Min(minY, pt.Y)
					maxX, maxY = math.Max(maxX, pt.X), math.Max(maxY, pt.Y)
				}
				if maxX < maskBounds.XMin || minX > maskBounds.XMax || maxY < maskBounds.YMin || minY > maskBounds.YMax {
					allOutside = true
				}
			}
		}
	}
	if allOutside {
		oob, err := mask.Transfer(0)
		if err != nil {
			return nil, err
		}
		result := c.scratch.masks.Acquire(count)
		if oob == 0 {
			clear(result)
		} else {
			for i := range result {
				result[i] = oob
			}
		}
		c.masks[mask] = result
		return result, nil
	}
	pixels := c.acquirePixels(count)
	defer c.releasePixels(pixels)
	if mask.Subtype == "Luminosity" {
		var backdropPixel pdfCompositePixel
		copy(backdropPixel.Values[:], mask.Backdrop)
		backdropPixel.Alpha = 1
		for start := 0; start < len(pixels); start += pdfCompositeTileSize {
			if err := c.importer.ctx.Err(); err != nil {
				return nil, err
			}
			end := min(start+pdfCompositeTileSize, len(pixels))
			for i := start; i < end; i++ {
				pixels[i] = backdropPixel
			}
		}
	} else {
		clear(pixels)
	}
	local := *c
	local.transfers = nil
	local.channels = nil
	local.softMask = true
	if err := local.draw(nodes, pixels, space); err != nil {
		c.clipMasks = local.clipMasks
		return nil, err
	}
	c.clipMasks = local.clipMasks
	result := c.scratch.masks.Acquire(len(pixels))
	complete := false
	defer func() {
		if !complete {
			c.scratch.masks.Release(result)
		}
	}()
	if !mask.HasTransfer() {
		if mask.Subtype == "Alpha" {
			for i := range pixels {
				if i%pdfCompositeTileSize == 0 {
					if err := c.importer.ctx.Err(); err != nil {
						return nil, err
					}
				}
				a := pixels[i].Alpha
				if a >= 0 && a <= 1 {
					result[i] = a
					continue
				}
				result[i], err = mask.Transfer(a)
				if err != nil {
					return nil, err
				}
			}
			complete = true
			c.masks[mask] = result
			return result, nil
		}
		if mask.Subtype == "Luminosity" && space != nil && !space.Calibrated() {
			switch space.Model {
			case "DeviceGray":
				for i := range pixels {
					if i%pdfCompositeTileSize == 0 {
						if err := c.importer.ctx.Err(); err != nil {
							return nil, err
						}
					}
					v0 := pixels[i].Values[0]
					if v0 >= 0 && v0 <= 1 {
						result[i] = v0
						continue
					}
					v, lErr := space.Luminosity(pixels[i].Values[:1], "RelativeColorimetric")
					if lErr != nil {
						return nil, lErr
					}
					result[i], err = mask.Transfer(v)
					if err != nil {
						return nil, err
					}
				}
				complete = true
				c.masks[mask] = result
				return result, nil
			case "DeviceRGB":
				for i := range pixels {
					if i%pdfCompositeTileSize == 0 {
						if err := c.importer.ctx.Err(); err != nil {
							return nil, err
						}
					}
					pv := pixels[i].Values
					if pv[0] >= 0 && pv[0] <= 1 && pv[1] >= 0 && pv[1] <= 1 && pv[2] >= 0 && pv[2] <= 1 {
						v := .3*pv[0] + .59*pv[1] + .11*pv[2]
						if v < 0 {
							v = 0
						} else if v > 1 {
							v = 1
						}
						result[i] = v
						continue
					}
					v, lErr := space.Luminosity(pixels[i].Values[:3], "RelativeColorimetric")
					if lErr != nil {
						return nil, lErr
					}
					result[i], err = mask.Transfer(v)
					if err != nil {
						return nil, err
					}
				}
				complete = true
				c.masks[mask] = result
				return result, nil
			case "DeviceCMYK":
				for i := range pixels {
					if i%pdfCompositeTileSize == 0 {
						if err := c.importer.ctx.Err(); err != nil {
							return nil, err
						}
					}
					pv := pixels[i].Values
					if pv[0] >= 0 && pv[0] <= 1 && pv[1] >= 0 && pv[1] <= 1 && pv[2] >= 0 && pv[2] <= 1 && pv[3] >= 0 && pv[3] <= 1 {
						v := (.3*(1-pv[0]) + .59*(1-pv[1]) + .11*(1-pv[2])) * (1 - pv[3])
						if v < 0 {
							v = 0
						} else if v > 1 {
							v = 1
						}
						result[i] = v
						continue
					}
					v, lErr := space.Luminosity(pixels[i].Values[:4], "RelativeColorimetric")
					if lErr != nil {
						return nil, lErr
					}
					result[i], err = mask.Transfer(v)
					if err != nil {
						return nil, err
					}
				}
				complete = true
				c.masks[mask] = result
				return result, nil
			}
		}
	}
	isLuminosity := mask.Subtype == "Luminosity"
	var alphaZeroVal float64
	hasAlphaZero := false
	if mask.Subtype == "Alpha" {
		alphaZeroVal, err = mask.Transfer(0)
		if err != nil {
			return nil, err
		}
		hasAlphaZero = true
	}
	values := make(map[[4]float64]float64)
	var previous [4]float64
	var opacity float64
	prevValid := false
	components := 0
	if isLuminosity {
		components = space.Components()
	}
	for start := 0; start < len(pixels); start += pdfCompositeTileSize {
		if err := c.importer.ctx.Err(); err != nil {
			return nil, err
		}
		end := min(start+pdfCompositeTileSize, len(pixels))
		for i := start; i < end; i++ {
			pixel := &pixels[i]
			if hasAlphaZero && pixel.Alpha == 0 {
				result[i] = alphaZeroVal
				continue
			}
			var key [4]float64
			if isLuminosity {
				key = pixel.Values
			} else {
				key[0] = pixel.Alpha
			}
			if prevValid && key == previous {
				result[i] = opacity
				continue
			}
			if cached, ok := values[key]; ok {
				previous, opacity, prevValid, result[i] = key, cached, true, cached
				continue
			}
			v := pixel.Alpha
			if isLuminosity {
				v, err = space.Luminosity(pixel.Values[:components], "RelativeColorimetric")
				if err != nil {
					return nil, err
				}
			}
			result[i], err = mask.Transfer(v)
			if err != nil {
				return nil, err
			}
			previous, opacity, prevValid = key, result[i], true
			if len(values) < 2*pdfCompositeTileSize {
				values[key] = opacity
			}
		}
	}
	complete = true
	c.masks[mask] = result
	return result, nil
}

// mask32 在单精度路径下计算软蒙版并优先复用父级同尺寸或子区域只读缓存
// 入参: mask 蒙版或空值, inherited 未指定蒙版空间时继承的空间
// 返回: []float32 单精度蒙版透明度或空值, error 蒙版错误
func (c *pdfCompositor) mask32(mask *pdfgo.SoftMask, inherited *pdfgo.ColorSpace) ([]float32, error) {
	if err := c.importer.ctx.Err(); err != nil {
		return nil, err
	}
	if mask == nil {
		return nil, nil
	}
	if cached, ok := c.masks32[mask]; ok {
		return cached, nil
	}
	count := c.width * c.height
	if parentMask, ok := c.parentMasks32[mask]; ok {
		if c.parentMaskOffset == (image.Point{}) && c.parentMaskStride == c.width && len(parentMask) == count {
			return parentMask, nil
		}
		if c.parentMaskOffset.X >= 0 && c.parentMaskOffset.Y >= 0 && c.parentMaskOffset.X+c.width <= c.parentMaskStride && (c.parentMaskOffset.Y+c.height)*c.parentMaskStride <= len(parentMask) {
			result := c.acquireMasks32(count)
			for y := range c.height {
				srcOff := (c.parentMaskOffset.Y+y)*c.parentMaskStride + c.parentMaskOffset.X
				dstOff := y * c.width
				copy(result[dstOff:dstOff+c.width], parentMask[srcOff:srcOff+c.width])
			}
			if c.masks32 == nil {
				c.masks32 = map[*pdfgo.SoftMask][]float32{}
			}
			c.masks32[mask] = result
			return result, nil
		}
	}
	nodes, ok := c.cache.masks[mask]
	var err error
	if !ok {
		nodes, err = c.importer.collectCompositeNodes(func(v pdfgo.Visitor) error { return mask.Walk(c.importer.ctx, v) }, false)
		if err != nil {
			return nil, err
		}
		c.cache.masks[mask] = nodes
	}
	space := mask.ColorSpace
	if space == nil {
		space = inherited
	}
	allOutside := false
	if mask.Subtype == "Alpha" {
		if len(nodes) == 0 {
			allOutside = true
		} else if len(nodes) == 1 && nodes[0].group != nil && nodes[0].group.Matrix != (pdfgo.Matrix{}) {
			g := nodes[0].group
			if gInv, invOK := g.Matrix.Inverse(); invOK {
				maskBounds := g.Bounds
				toForm := gInv.Mul(c.inverse)
				corners := [4]pdfgo.Point{
					toForm.Apply(pdfgo.Point{X: c.box.X, Y: c.box.Y}),
					toForm.Apply(pdfgo.Point{X: c.box.X + c.box.W, Y: c.box.Y}),
					toForm.Apply(pdfgo.Point{X: c.box.X + c.box.W, Y: c.box.Y + c.box.H}),
					toForm.Apply(pdfgo.Point{X: c.box.X, Y: c.box.Y + c.box.H}),
				}
				minX, minY := corners[0].X, corners[0].Y
				maxX, maxY := corners[0].X, corners[0].Y
				for _, pt := range corners[1:] {
					minX, minY = math.Min(minX, pt.X), math.Min(minY, pt.Y)
					maxX, maxY = math.Max(maxX, pt.X), math.Max(maxY, pt.Y)
				}
				if maxX < maskBounds.XMin || minX > maskBounds.XMax || maxY < maskBounds.YMin || minY > maskBounds.YMax {
					allOutside = true
				}
			}
		}
	}
	if allOutside {
		oob, tErr := mask.Transfer(0)
		if tErr != nil {
			return nil, tErr
		}
		result := c.acquireMasks32(count)
		if oob == 0 {
			clear(result)
		} else {
			v := float32(oob)
			for i := range result {
				result[i] = v
			}
		}
		if c.masks32 == nil {
			c.masks32 = map[*pdfgo.SoftMask][]float32{}
		}
		c.masks32[mask] = result
		return result, nil
	}
	if !compositeNodesSupportFast32(nodes, space) {
		m64, mErr := c.mask(mask, inherited)
		if mErr != nil {
			return nil, mErr
		}
		result := c.acquireMasks32(len(m64))
		for i, v := range m64 {
			result[i] = float32(v)
		}
		if c.masks32 == nil {
			c.masks32 = map[*pdfgo.SoftMask][]float32{}
		}
		c.masks32[mask] = result
		return result, nil
	}
	pixels := c.acquirePixels32(count)
	defer c.releasePixels32(pixels)
	var backdropPixel codecpdf.CompositePixel32
	if mask.Subtype == "Luminosity" {
		backdropPixel.Alpha = 1
		if len(mask.Backdrop) >= 3 {
			backdropPixel.R = float32(mask.Backdrop[0])
			backdropPixel.G = float32(mask.Backdrop[1])
			backdropPixel.B = float32(mask.Backdrop[2])
		} else if len(mask.Backdrop) >= 1 {
			v := float32(mask.Backdrop[0])
			backdropPixel.R, backdropPixel.G, backdropPixel.B = v, v, v
		}
		for start := 0; start < len(pixels); start += pdfCompositeTileSize {
			if err := c.importer.ctx.Err(); err != nil {
				return nil, err
			}
			end := min(start+pdfCompositeTileSize, len(pixels))
			for i := start; i < end; i++ {
				pixels[i] = backdropPixel
			}
		}
	} else {
		clear(pixels)
	}
	local := *c
	local.transfers = nil
	local.channels = nil
	local.softMask = true
	local.masks = nil
	local.masks32 = nil
	local.parentMasks32 = nil
	local.parentMaskStride = 0
	local.parentMaskOffset = image.Point{}
	err = local.draw32(nodes, pixels, space)
	c.clipMasks = local.clipMasks
	local.releaseSoftMasks()
	if err != nil {
		return nil, err
	}
	result := c.acquireMasks32(len(pixels))
	complete := false
	defer func() {
		if !complete {
			c.releaseMasks32(result)
		}
	}()
	if !mask.HasTransfer() {
		if mask.Subtype == "Alpha" {
			for i := range pixels {
				if i%pdfCompositeTileSize == 0 {
					if err := c.importer.ctx.Err(); err != nil {
						return nil, err
					}
				}
				a := pixels[i].Alpha
				if a >= 0 && a <= 1 {
					result[i] = a
					continue
				}
				v, tErr := mask.Transfer(float64(a))
				if tErr != nil {
					return nil, tErr
				}
				result[i] = float32(v)
			}
			complete = true
			if c.masks32 == nil {
				c.masks32 = map[*pdfgo.SoftMask][]float32{}
			}
			c.masks32[mask] = result
			return result, nil
		}
		if mask.Subtype == "Luminosity" && space != nil {
			if space.Model == "DeviceGray" && !space.Calibrated() {
				for i := range pixels {
					if i%pdfCompositeTileSize == 0 {
						if err := c.importer.ctx.Err(); err != nil {
							return nil, err
						}
					}
					v0 := pixels[i].R
					if v0 >= 0 && v0 <= 1 {
						result[i] = v0
						continue
					}
					v, lErr := space.Luminosity([]float64{float64(v0)}, "RelativeColorimetric")
					if lErr != nil {
						return nil, lErr
					}
					t, tErr := mask.Transfer(v)
					if tErr != nil {
						return nil, tErr
					}
					result[i] = float32(t)
				}
				complete = true
				if c.masks32 == nil {
					c.masks32 = map[*pdfgo.SoftMask][]float32{}
				}
				c.masks32[mask] = result
				return result, nil
			}
			if space.Model == "DeviceRGB" && !space.Calibrated() {
				for i := range pixels {
					if i%pdfCompositeTileSize == 0 {
						if err := c.importer.ctx.Err(); err != nil {
							return nil, err
						}
					}
					p := &pixels[i]
					if p.R >= 0 && p.R <= 1 && p.G >= 0 && p.G <= 1 && p.B >= 0 && p.B <= 1 {
						result[i] = min(max(float32(.3)*p.R+float32(.59)*p.G+float32(.11)*p.B, 0), 1)
						continue
					}
					v, lErr := space.Luminosity([]float64{float64(p.R), float64(p.G), float64(p.B)}, "RelativeColorimetric")
					if lErr != nil {
						return nil, lErr
					}
					t, tErr := mask.Transfer(v)
					if tErr != nil {
						return nil, tErr
					}
					result[i] = float32(t)
				}
				complete = true
				if c.masks32 == nil {
					c.masks32 = map[*pdfgo.SoftMask][]float32{}
				}
				c.masks32[mask] = result
				return result, nil
			}
		}
	}
	if mask.Subtype == "Luminosity" {
		components := space.Components()
		bgKey := [3]float32{backdropPixel.R, backdropPixel.G, backdropPixel.B}
		var lumBuf [3]float64
		lumBuf[0], lumBuf[1], lumBuf[2] = float64(bgKey[0]), float64(bgKey[1]), float64(bgKey[2])
		bgLum, bgErr := space.Luminosity(lumBuf[:components], "RelativeColorimetric")
		if bgErr != nil {
			return nil, bgErr
		}
		bgTrans, bgErr := mask.Transfer(bgLum)
		if bgErr != nil {
			return nil, bgErr
		}
		bgVal := float32(bgTrans)
		var values map[[3]float32]float32
		previous, opacity, prevValid := bgKey, bgVal, true
		for start := 0; start < len(pixels); start += pdfCompositeTileSize {
			if err := c.importer.ctx.Err(); err != nil {
				return nil, err
			}
			end := min(start+pdfCompositeTileSize, len(pixels))
			for i := start; i < end; i++ {
				pixel := &pixels[i]
				if pixel.R == bgKey[0] && pixel.G == bgKey[1] && pixel.B == bgKey[2] {
					result[i] = bgVal
					continue
				}
				key := [3]float32{pixel.R, pixel.G, pixel.B}
				if prevValid && key == previous {
					result[i] = opacity
					continue
				}
				if values != nil {
					if cached, ok := values[key]; ok {
						previous, opacity, prevValid, result[i] = key, cached, true, cached
						continue
					}
				}
				lumBuf[0], lumBuf[1], lumBuf[2] = float64(pixel.R), float64(pixel.G), float64(pixel.B)
				v, lErr := space.Luminosity(lumBuf[:components], "RelativeColorimetric")
				if lErr != nil {
					return nil, lErr
				}
				t, tErr := mask.Transfer(v)
				if tErr != nil {
					return nil, tErr
				}
				opacity = float32(t)
				result[i] = opacity
				previous, prevValid = key, true
				if len(values) < 2*pdfCompositeTileSize {
					if values == nil {
						values = make(map[[3]float32]float32, 64)
					}
					values[key] = opacity
				}
			}
		}
	} else {
		v0, tErr := mask.Transfer(0)
		if tErr != nil {
			return nil, tErr
		}
		alphaZeroVal := float32(v0)
		var values map[float32]float32
		var previous, opacity float32
		prevValid := false
		for start := 0; start < len(pixels); start += pdfCompositeTileSize {
			if err := c.importer.ctx.Err(); err != nil {
				return nil, err
			}
			end := min(start+pdfCompositeTileSize, len(pixels))
			for i := start; i < end; i++ {
				a := pixels[i].Alpha
				if a == 0 {
					result[i] = alphaZeroVal
					continue
				}
				if prevValid && a == previous {
					result[i] = opacity
					continue
				}
				if values != nil {
					if cached, ok := values[a]; ok {
						previous, opacity, prevValid, result[i] = a, cached, true, cached
						continue
					}
				}
				t, tErr := mask.Transfer(float64(a))
				if tErr != nil {
					return nil, tErr
				}
				opacity = float32(t)
				result[i] = opacity
				previous, prevValid = a, true
				if len(values) < 2*pdfCompositeTileSize {
					if values == nil {
						values = make(map[float32]float32, 64)
					}
					values[a] = opacity
				}
			}
		}
	}
	complete = true
	if c.masks32 == nil {
		c.masks32 = map[*pdfgo.SoftMask][]float32{}
	}
	c.masks32[mask] = result
	return result, nil
}

// prepareImageSampler 在进入像素循环前一次性准备图像采样器，消除热循环内映射查找与闭包分配
// 入参: mark 图像图元, space 混合空间
// 返回: *pdfCompositeImageSampler 就绪采样器, error 矩阵、解码或颜色空间错误
func (c *pdfCompositor) prepareImageSampler(mark *pdfgo.ImageMark, space *pdfgo.ColorSpace) (*pdfCompositeImageSampler, error) {
	inverse, found := c.cache.imageMatrix[mark]
	if !found {
		var ok bool
		inverse, ok = mark.Matrix.Inverse()
		if !ok {
			return nil, fmt.Errorf("invalid PDF image matrix")
		}
		if c.cache.imageMatrix == nil {
			c.cache.imageMatrix = make(map[*pdfgo.ImageMark]pdfgo.Matrix)
		}
		c.cache.imageMatrix[mark] = inverse
	}
	process, err := c.cache.imageProcess(c.importer, mark.Image, space, c.softMask)
	if err != nil {
		return nil, err
	}
	source := c.cache.images[mark.Image]
	if process == nil && source == nil {
		source, err = mark.Image.DecodeComponentsViewContext(c.importer.ctx)
		if err != nil {
			return nil, err
		}
		c.cache.images[mark.Image] = source
	}
	bounds := process.Bounds()
	if process == nil {
		bounds = source.Rect
	}
	s := &pdfCompositeImageSampler{
		mark:        mark,
		space:       space,
		inverse:     inverse,
		process:     process,
		source:      source,
		bounds:      bounds,
		dx:          bounds.Dx(),
		dy:          bounds.Dy(),
		fdx:         float64(bounds.Dx()),
		fdy:         float64(bounds.Dy()),
		interpolate: mark.Image.Interpolate,
		imageMask:   mark.Image.ImageMask,
	}
	if process == nil && source != nil {
		if pix, stride, ok := source.RGBA8Bytes(); ok {
			s.fastPix, s.fastStride, s.fastKind = pix, stride, pdfImageSampleRGBA8
		} else if pix, stride, ok := source.Gray8Bytes(); ok {
			s.fastPix, s.fastStride, s.fastKind = pix, stride, pdfImageSampleGray8
		} else if pix, stride, ok := source.CMYK8Bytes(); ok {
			s.fastPix, s.fastStride, s.fastKind = pix, stride, pdfImageSampleCMYK8
		} else if len(source.Pix) != 0 && source.Space != nil {
			ch := source.Space.Components()
			if ch == 3 && len(source.Pix) >= s.dx*s.dy*4 {
				s.fastPix16, s.fastKind = source.Pix, pdfImageSampleRGBA16
			} else if ch == 1 && len(source.Pix) >= s.dx*s.dy*2 {
				s.fastPix16, s.fastKind = source.Pix, pdfImageSampleGray16
			}
		}
	}
	if s.imageMask {
		fill := mark.Style.Fill
		if fill.Tiling != nil || fill.Shading != nil {
			s.maskPattern = true
		} else if pdfSolidPaint(fill) {
			color, visible, err := codecpdf.CompositeColor(fill, pdfgo.Point{}, space, mark.Style.RenderingIntent, mark.Style.ColorConversion)
			if err != nil {
				return nil, err
			}
			s.maskSolid, s.maskColor, s.maskVisible = true, color, visible
		}
		return s, nil
	}
	if process != nil || space.Equal(source.Space) {
		s.sameSpace = true
		return s, nil
	}
	if source.Space != nil && source.Space.Model == "DeviceGray" && !source.Space.Calibrated() && space != nil && space.Model == "DeviceRGB" && !space.Calibrated() && (s.fastKind == pdfImageSampleGray8 || s.fastKind == pdfImageSampleGray16) {
		s.sameSpace = true
		return s, nil
	}
	s.srcComps = source.Space.Components()
	if c.parallel {
		converter, convErr := space.PrepareConversion(source.Space, mark.Style.RenderingIntent, mark.Style.ColorConversion)
		if convErr != nil {
			return nil, convErr
		}
		s.localColor = pdfCompositeImageColor{mark: mark, space: space, source: source.Space, intent: mark.Style.RenderingIntent, conversion: mark.Style.ColorConversion, converter: converter}
		s.converter = converter
		s.cacheColor = &s.localColor
	} else {
		color := &c.cache.imageColor
		if color.mark != mark || color.space != space || color.source != source.Space || color.intent != mark.Style.RenderingIntent || color.conversion != mark.Style.ColorConversion {
			converter, convErr := space.PrepareConversion(source.Space, mark.Style.RenderingIntent, mark.Style.ColorConversion)
			if convErr != nil {
				return nil, convErr
			}
			*color = pdfCompositeImageColor{mark: mark, space: space, source: source.Space, intent: mark.Style.RenderingIntent, conversion: mark.Style.ColorConversion, converter: converter}
		}
		s.converter = color.converter
		s.cacheColor = color
	}
	if s.fastKind == pdfImageSampleGray8 && !s.interpolate && space != nil && space.Components() == 3 {
		var in [1]float64
		lutOK := true
		for i := range 256 {
			in[0] = pdfInv255LUT64[i]
			out, convErr := s.converter.Convert(in[:])
			if convErr != nil {
				lutOK = false
				break
			}
			s.grayLUT[i] = [3]float32{float32(out[0]), float32(out[1]), float32(out[2])}
		}
		s.hasGrayLUT = lutOK
	}
	return s, nil
}

// sampleAt 按钳位整数坐标采样单像素源分量与不透明度，无闭包逃逸
// 入参: x 横坐标, y 纵坐标
// 返回: [4]float64 分量, float64 不透明度
func (s *pdfCompositeImageSampler) sampleAt(x, y int) ([4]float64, float64) {
	if x < 0 {
		x = 0
	} else if x >= s.dx {
		x = s.dx - 1
	}
	if y < 0 {
		y = 0
	} else if y >= s.dy {
		y = s.dy - 1
	}
	switch s.fastKind {
	case pdfImageSampleRGBA8:
		off := y*s.fastStride + x*4
		pix := s.fastPix[off : off+3 : off+3]
		return [4]float64{pdfInv255LUT64[pix[0]], pdfInv255LUT64[pix[1]], pdfInv255LUT64[pix[2]], 0}, 1
	case pdfImageSampleGray8:
		return [4]float64{pdfInv255LUT64[s.fastPix[y*s.fastStride+x]], 0, 0, 0}, 1
	case pdfImageSampleCMYK8:
		off := y*s.fastStride + x*4
		pix := s.fastPix[off : off+4 : off+4]
		return [4]float64{pdfInv255LUT64[pix[0]], pdfInv255LUT64[pix[1]], pdfInv255LUT64[pix[2]], pdfInv255LUT64[pix[3]]}, 1
	case pdfImageSampleRGBA16:
		off := (y*s.dx + x) * 4
		pix := s.fastPix16[off : off+4 : off+4]
		return [4]float64{float64(pix[0]) / 65535, float64(pix[1]) / 65535, float64(pix[2]) / 65535, 0}, float64(pix[3]) / 65535
	case pdfImageSampleGray16:
		off := (y*s.dx + x) * 2
		pix := s.fastPix16[off : off+2 : off+2]
		return [4]float64{float64(pix[0]) / 65535, 0, 0, 0}, float64(pix[1]) / 65535
	}
	sx, sy := s.bounds.Min.X+x, s.bounds.Min.Y+y
	if s.process != nil {
		return s.process.ValuesAt(sx, sy)
	}
	return s.source.ValuesAt(sx, sy)
}

// color 采样映射后的原始图像分量并按需转换至混合空间
// 入参: point 页面坐标
// 返回: [4]float64 源颜色, float64 图像透明度, error 变换错误
func (s *pdfCompositeImageSampler) color(point pdfgo.Point) ([4]float64, float64, error) {
	uv := s.inverse.Apply(point)
	if uv.X < 0 || uv.X > 1 || uv.Y < 0 || uv.Y > 1 {
		return [4]float64{}, 0, nil
	}
	x, y := uv.X*s.fdx-.5, (1-uv.Y)*s.fdy-.5
	var values [4]float64
	var alpha float64
	if s.interpolate {
		ix, iy := int(math.Floor(x)), int(math.Floor(y))
		fx, fy := x-float64(ix), y-float64(iy)
		w00 := (1 - fx) * (1 - fy)
		w10 := fx * (1 - fy)
		w01 := (1 - fx) * fy
		w11 := fx * fy
		v00, a00 := s.sampleAt(ix, iy)
		v10, a10 := s.sampleAt(ix+1, iy)
		v01, a01 := s.sampleAt(ix, iy+1)
		v11, a11 := s.sampleAt(ix+1, iy+1)
		aw00, aw10, aw01, aw11 := a00*w00, a10*w10, a01*w01, a11*w11
		alpha = aw00 + aw10 + aw01 + aw11
		if alpha != 0 {
			invA := 1 / alpha
			for k := range values {
				v := (v00[k]*aw00 + v10[k]*aw10 + v01[k]*aw01 + v11[k]*aw11) * invA
				if v < 0 {
					v = 0
				} else if v > 1 {
					v = 1
				}
				values[k] = v
			}
		}
	} else {
		values, alpha = s.sampleAt(int(math.Floor(x+.5)), int(math.Floor(y+.5)))
	}
	if s.imageMask {
		if s.maskPattern {
			return [4]float64{}, alpha * (1 - values[0]), nil
		}
		if s.maskSolid {
			if !s.maskVisible {
				return s.maskColor, 0, nil
			}
			return s.maskColor, alpha * (1 - values[0]), nil
		}
		color, visible, err := codecpdf.CompositeColor(s.mark.Style.Fill, point, s.space, s.mark.Style.RenderingIntent, s.mark.Style.ColorConversion)
		if !visible {
			return color, 0, err
		}
		return color, alpha * (1 - values[0]), err
	}
	if s.sameSpace {
		if s.fastKind == pdfImageSampleGray8 || s.fastKind == pdfImageSampleGray16 {
			if s.space != nil && s.space.Model == "DeviceRGB" {
				values[1], values[2] = values[0], values[0]
			}
		}
		return values, alpha, nil
	}
	if s.cacheColor.ready && s.cacheColor.input == values {
		return s.cacheColor.output, alpha, nil
	}
	s.convertBuf = values
	converted, err := s.converter.Convert(s.convertBuf[:s.srcComps])
	if err == nil {
		s.cacheColor.input, s.cacheColor.output, s.cacheColor.ready = values, converted, true
	}
	return converted, alpha, err
}

// constant 判断轴向延伸是否覆盖整个采样区间，不近似渐变内部颜色
// 入参: first 首个采样点, last 末个采样点
// 返回: bool 是否恒定
func (s *pdfCompositeColorSampler) constant(first, last pdfgo.Point) bool {
	g := s.paint.Axial
	if g == nil || g.Start.X != g.End.X && g.Start.Y != g.End.Y || g.Bounds != nil || g.Background != nil || s.paint.Function != nil || s.paint.Tiling != nil {
		return false
	}
	if len(g.Stops) != 0 && (g.Stops[0].Position < 0 || g.Stops[len(g.Stops)-1].Position > 1) {
		return false
	}
	position, err := g.PreparePosition()
	if err != nil {
		return false
	}
	a, visibleA := position.PositionAt(first)
	b, visibleB := position.PositionAt(last)
	return visibleA && visibleB && (a < 0 && b < 0 || a > 1 && b > 1)
}

// color 复用精确参数及端点延伸颜色，区域、背景及其他画刷保持原求值路径
// 入参: point 页面坐标
// 返回: [4]float64 混合分量, bool 是否着色, error 颜色错误
func (s *pdfCompositeColorSampler) color(point pdfgo.Point) ([4]float64, bool, error) {
	g := s.paint.Axial
	r := s.paint.Radial
	if g == nil && r == nil || g != nil && (g.Bounds != nil || g.Background != nil) || r != nil && (r.Bounds != nil || r.Background != nil) || s.paint.Function != nil || s.paint.Tiling != nil {
		return codecpdf.CompositeColor(s.paint, point, s.space, s.intent, s.conversion)
	}
	if !s.prepared {
		var err error
		if g != nil {
			s.position, err = g.PreparePosition()
		} else {
			s.position, err = r.PreparePosition()
		}
		if err != nil {
			return [4]float64{}, false, err
		}
		s.prepared = true
	}
	position, visible := s.position.PositionAt(point)
	if !visible {
		return [4]float64{}, false, nil
	}
	key := position
	var colors []pdfgo.GradientStop
	if g != nil {
		colors = g.Stops
	} else {
		colors = r.Stops
	}
	if len(colors) == 0 || colors[0].Position >= 0 && colors[len(colors)-1].Position <= 1 {
		if position < 0 {
			key = math.Inf(-1)
		} else if position > 1 {
			key = math.Inf(1)
		}
	}
	if values, ok := s.values[key]; ok {
		return values, true, nil
	}
	var values [4]float64
	var source *pdfgo.ColorSpace
	var intent pdfgo.Name
	var err error
	if s.colorants != nil {
		values, err = s.colorants.At(position)
	} else if g != nil {
		values, err = g.ValuesAt(position)
		source, intent = g.Space, g.Intent
	} else {
		values, err = r.ValuesAt(position)
		source, intent = r.Space, r.Intent
	}
	if err == nil && s.colorants == nil {
		if !s.converted {
			s.converter, err = s.space.PrepareConversion(source, intent, s.conversion)
			s.converted = err == nil
		}
		if err == nil {
			s.convertBuf = values
			values, err = s.converter.Convert(s.convertBuf[:source.Components()])
		}
	}
	if err == nil && (g != nil || key != position) && len(s.values) < 2*pdfCompositeTileSize {
		if s.values == nil {
			s.values = make(map[float64][4]float64)
		}
		s.values[key] = values
	}
	return values, visible, err
}

// draw32 在常规sRGB或Gray空间使用24字节单精度缓冲顺序绘制图元及透明组
// 入参: nodes 图元列表, pixels 单精度像素缓冲, space 混合空间
// 返回: error 几何或颜色错误
func (c *pdfCompositor) draw32(nodes []pdfCompositeNode, pixels []codecpdf.CompositePixel32, space *pdfgo.ColorSpace) error {
	if err := c.importer.ctx.Err(); err != nil {
		return err
	}
	for _, node := range nodes {
		if err := c.importer.ctx.Err(); err != nil {
			return err
		}
		if node.group != nil {
			if err := c.drawGroup32(node, pixels, space); err != nil {
				return err
			}
			continue
		}
		if err := c.drawMark32(node, pixels, space); err != nil {
			return err
		}
	}
	return nil
}

// drawMark32 在单精度路径下绘制单个图元的填充与描边并保留挖空语义
// 入参: node 图元, pixels 单精度像素缓冲, space 混合空间
// 返回: error 几何或颜色错误
func (c *pdfCompositor) drawMark32(node pdfCompositeNode, pixels []codecpdf.CompositePixel32, space *pdfgo.ColorSpace) error {
	box, err := c.markBounds(node)
	if err != nil {
		return err
	}
	region := c.pixelBounds(box)
	if region.Empty() {
		return nil
	}
	style, fill, stroke := node.stylePtr()
	mask, err := c.mask32(style.SoftMask, space)
	if err != nil {
		return err
	}
	var initial []codecpdf.CompositePixel32
	if fill && stroke {
		initial = c.acquirePixels32(len(pixels))
		defer c.releasePixels32(initial)
		for y := region.Min.Y; y < region.Max.Y; y++ {
			start, end := y*c.width+region.Min.X, y*c.width+region.Max.X
			copy(initial[start:end], pixels[start:end])
		}
	}
	for _, outline := range []bool{false, true} {
		if outline && !stroke || !outline && !fill {
			continue
		}
		paint := style.Fill
		if outline {
			paint = style.Stroke
		}
		var knockout []codecpdf.CompositePixel32
		if outline {
			knockout = initial
		}
		if err := c.drawPaint32(node, outline, paint, style.BlendMode, mask, knockout, pixels, space); err != nil {
			return err
		}
	}
	return nil
}

// pdfClampLinearSpan 求解线性步进坐标v0+i*dv落入闭区间[lo,hi]的合法索引区间[start,end)
// 入参: n 扫描线长度, v0 起点值, dv 步长, lo 下界, hi 上界
// 返回: int 起始索引, int 结束索引
func pdfClampLinearSpan(n int, v0, dv, lo, hi float64) (int, int) {
	if n <= 0 || lo >= hi || !finite(v0) || !finite(dv) {
		return 0, 0
	}
	if dv == 0 {
		if v0 >= lo && v0 <= hi {
			return 0, n
		}
		return 0, 0
	}
	t0 := (lo - v0) / dv
	t1 := (hi - v0) / dv
	if t0 > t1 {
		t0, t1 = t1, t0
	}
	if t1 < 0 || t0 > float64(n-1) {
		return 0, 0
	}
	var s int
	if t0 <= 0 {
		s = 0
	} else if t0 >= float64(n) {
		return 0, 0
	} else {
		s = int(math.Ceil(t0))
	}
	var e int
	if t1 >= float64(n-1) {
		e = n
	} else {
		e = int(math.Floor(t1)) + 1
	}
	for s < e {
		if v := v0 + float64(s)*dv; v >= lo && v <= hi {
			break
		}
		s++
	}
	for s < e {
		if v := v0 + float64(e-1)*dv; v >= lo && v <= hi {
			break
		}
		e--
	}
	if s >= e {
		return 0, 0
	}
	return s, e
}

// drawImageFast32 使用预合成仿射步进与零边界分支内圈完成单精度图像采样与混合
// 入参: imgSampler 就绪图像采样器, coverage 可选RGBA覆盖图像, covRect 覆盖像素范围, fullCov 是否全区域满覆盖, step 像素毫米步长, pa 画刷不透明度, mask 可选单精度软蒙版, pixels 目标缓冲, space 混合空间, mode 混合模式名, modeCode 预映射混合枚举, graySpace 是否灰度空间, useImageShape 是否图像形状语义, recordOrigin 来源记录回调
// 返回: error 混合或取消错误
func (c *pdfCompositor) drawImageFast32(imgSampler *pdfCompositeImageSampler, coverage image.Image, covRect image.Rectangle, fullCov bool, step float64, pa float32, mask []float32, pixels []codecpdf.CompositePixel32, space *pdfgo.ColorSpace, mode pdfgo.Name, modeCode codecpdf.BlendMode32, graySpace, useImageShape bool, recordOrigin func()) error {
	region := covRect
	n := region.Dx()
	if n <= 0 || region.Dy() <= 0 {
		return nil
	}
	dx, dy := imgSampler.dx, imgSampler.dy
	fastPix, fastStride := imgSampler.fastPix, imgSampler.fastStride
	isRGBA := imgSampler.fastKind == pdfImageSampleRGBA8
	elemBytes := 1
	if isRGBA {
		elemBytes = 4
	}
	if dx <= 0 || dy <= 0 || len(fastPix) == 0 || fastStride < dx*elemBytes || len(fastPix) < (dy-1)*fastStride+dx*elemBytes {
		return nil
	}
	originRecorded := c.origins == nil
	m := imgSampler.inverse.Mul(c.inverse)
	fdx, fdy := imgSampler.fdx, imgSampler.fdy
	dpx, dpy := m[0]*step*fdx, -m[1]*step*fdy
	interp := imgSampler.interpolate
	normal := modeCode == codecpdf.BlendNormal32
	hasMask := mask != nil
	marginX := max(1e-9, fdx*1e-12)
	marginY := max(1e-9, fdy*1e-12)
	var loX, hiX, loY, hiY float64
	if interp {
		if dx >= 2 && dy >= 2 {
			loX, hiX = 0.5+marginX, fdx-0.5-marginX
			loY, hiY = 0.5+marginY, fdy-0.5-marginY
		}
	} else {
		loX, hiX = marginX, fdx-marginX
		loY, hiY = marginY, fdy-marginY
	}
	blendPixel := func(tp *codecpdf.CompositePixel32, sr, sg, sb, shape, opacity float32, opaqueFull bool) {
		if opaqueFull && normal {
			*tp = codecpdf.CompositePixel32{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
			return
		}
		sa := shape * opacity
		if normal {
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
			return
		}
		_ = codecpdf.CompositeOver32WithMode(tp, sr, sg, sb, sa, space, mode, modeCode)
		tp.Shape = shape + tp.Shape*(1-shape)
		if tp.Effect > tp.Shape {
			tp.Effect = tp.Shape
		}
	}
	sampleClamp := func(px, py float64) (float32, float32, float32, bool) {
		if px < 0 || px > fdx || py < 0 || py > fdy {
			return 0, 0, 0, false
		}
		if interp {
			tx, ty := px-0.5, py-0.5
			ix, iy := int(math.Floor(tx)), int(math.Floor(ty))
			wx, wy := float32(tx-float64(ix)), float32(ty-float64(iy))
			x0, x1 := max(0, min(dx-1, ix)), max(0, min(dx-1, ix+1))
			y0, y1 := max(0, min(dy-1, iy)), max(0, min(dy-1, iy+1))
			omx, omy := 1-wx, 1-wy
			w00, w10, w01, w11 := omx*omy, wx*omy, omx*wy, wx*wy
			if isRGBA {
				o00, o10 := y0*fastStride+x0*4, y0*fastStride+x1*4
				o01, o11 := y1*fastStride+x0*4, y1*fastStride+x1*4
				sr := codecpdf.Inv255LUT32[fastPix[o00]]*w00 + codecpdf.Inv255LUT32[fastPix[o10]]*w10 + codecpdf.Inv255LUT32[fastPix[o01]]*w01 + codecpdf.Inv255LUT32[fastPix[o11]]*w11
				sg := codecpdf.Inv255LUT32[fastPix[o00+1]]*w00 + codecpdf.Inv255LUT32[fastPix[o10+1]]*w10 + codecpdf.Inv255LUT32[fastPix[o01+1]]*w01 + codecpdf.Inv255LUT32[fastPix[o11+1]]*w11
				sb := codecpdf.Inv255LUT32[fastPix[o00+2]]*w00 + codecpdf.Inv255LUT32[fastPix[o10+2]]*w10 + codecpdf.Inv255LUT32[fastPix[o01+2]]*w01 + codecpdf.Inv255LUT32[fastPix[o11+2]]*w11
				if graySpace {
					sg, sb = sr, sr
				}
				return sr, sg, sb, true
			}
			sr := codecpdf.Inv255LUT32[fastPix[y0*fastStride+x0]]*w00 + codecpdf.Inv255LUT32[fastPix[y0*fastStride+x1]]*w10 + codecpdf.Inv255LUT32[fastPix[y1*fastStride+x0]]*w01 + codecpdf.Inv255LUT32[fastPix[y1*fastStride+x1]]*w11
			return sr, sr, sr, true
		}
		sx := max(0, min(dx-1, int(math.Floor(px))))
		sy := max(0, min(dy-1, int(math.Floor(py))))
		if isRGBA {
			off := sy*fastStride + sx*4
			sr := codecpdf.Inv255LUT32[fastPix[off]]
			sg := codecpdf.Inv255LUT32[fastPix[off+1]]
			sb := codecpdf.Inv255LUT32[fastPix[off+2]]
			if graySpace {
				sg, sb = sr, sr
			}
			return sr, sg, sb, true
		}
		if imgSampler.hasGrayLUT {
			c3 := imgSampler.grayLUT[fastPix[sy*fastStride+sx]]
			return c3[0], c3[1], c3[2], true
		}
		sr := codecpdf.Inv255LUT32[fastPix[sy*fastStride+sx]]
		return sr, sr, sr, true
	}
	covW := covRect.Dx()
	for y := region.Min.Y; y < region.Max.Y; y++ {
		if y&15 == 0 {
			if err := c.importer.ctx.Err(); err != nil {
				return err
			}
		}
		var covRow []byte
		if !fullCov {
			covRow = codecpdf.CoverageRow(coverage, y-covRect.Min.Y, 0, covW)
		}
		rowStart := y*c.width + region.Min.X
		dstRow := pixels[rowStart : rowStart+n]
		var maskRow []float32
		if hasMask {
			maskRow = mask[rowStart : rowStart+n]
		}
		uv0 := m.Apply(pdfgo.Point{X: c.box.X + (float64(region.Min.X)+.5)*step, Y: c.box.Y + (float64(y)+.5)*step})
		px0, py0 := uv0.X*fdx, (1-uv0.Y)*fdy
		innerL, innerR := pdfClampLinearSpan(n, px0, dpx, loX, hiX)
		if innerL < innerR {
			yl, yr := pdfClampLinearSpan(n, py0, dpy, loY, hiY)
			innerL, innerR = max(innerL, yl), min(innerR, yr)
			if innerL > innerR {
				innerL, innerR = 0, 0
			}
		}
		runClamp := func(start, end int) {
			for i := start; i < end; i++ {
				curX, curY := px0+float64(i)*dpx, py0+float64(i)*dpy
				var shape float32
				var fullA bool
				if fullCov {
					shape, fullA = 1, true
				} else {
					aByte := covRow[4*i+3]
					if aByte == 0 {
						continue
					}
					shape = codecpdf.Inv255LUT32[aByte]
					fullA = aByte == 255
				}
				sr, sg, sb, inBounds := sampleClamp(curX, curY)
				if !inBounds {
					if useImageShape {
						continue
					}
					if !originRecorded {
						recordOrigin()
						originRecorded = true
					}
					tp := &dstRow[i]
					tp.Shape = shape + tp.Shape*(1-shape)
					if tp.Effect > tp.Shape {
						tp.Effect = tp.Shape
					}
					continue
				}
				if !originRecorded {
					recordOrigin()
					originRecorded = true
				}
				op := pa
				if hasMask {
					op *= maskRow[i]
				}
				blendPixel(&dstRow[i], sr, sg, sb, shape, op, fullA && op >= 1)
			}
		}
		if innerL > 0 {
			runClamp(0, innerL)
		}
		if innerL < innerR {
			if !interp {
				if isRGBA {
					if fullCov && !hasMask && pa >= 1 && normal {
						if !originRecorded {
							recordOrigin()
							originRecorded = true
						}
						if graySpace {
							for i := innerL; i < innerR; i++ {
								curX, curY := px0+float64(i)*dpx, py0+float64(i)*dpy
								off := int(curY)*fastStride + int(curX)*4
								sr := codecpdf.Inv255LUT32[fastPix[off]]
								dstRow[i] = codecpdf.CompositePixel32{R: sr, G: sr, B: sr, Alpha: 1, Effect: 1, Shape: 1}
							}
						} else {
							for i := innerL; i < innerR; i++ {
								curX, curY := px0+float64(i)*dpx, py0+float64(i)*dpy
								off := int(curY)*fastStride + int(curX)*4
								dstRow[i] = codecpdf.CompositePixel32{R: codecpdf.Inv255LUT32[fastPix[off]], G: codecpdf.Inv255LUT32[fastPix[off+1]], B: codecpdf.Inv255LUT32[fastPix[off+2]], Alpha: 1, Effect: 1, Shape: 1}
							}
						}
					} else {
						for i := innerL; i < innerR; i++ {
							curX, curY := px0+float64(i)*dpx, py0+float64(i)*dpy
							var shape float32
							var fullA bool
							if fullCov {
								shape, fullA = 1, true
							} else {
								aByte := covRow[4*i+3]
								if aByte == 0 {
									continue
								}
								shape = codecpdf.Inv255LUT32[aByte]
								fullA = aByte == 255
							}
							if !originRecorded {
								recordOrigin()
								originRecorded = true
							}
							off := int(curY)*fastStride + int(curX)*4
							sr := codecpdf.Inv255LUT32[fastPix[off]]
							sg := codecpdf.Inv255LUT32[fastPix[off+1]]
							sb := codecpdf.Inv255LUT32[fastPix[off+2]]
							if graySpace {
								sg, sb = sr, sr
							}
							op := pa
							if hasMask {
								op *= maskRow[i]
							}
							blendPixel(&dstRow[i], sr, sg, sb, shape, op, fullA && op >= 1)
						}
					}
				} else if imgSampler.hasGrayLUT {
					lut := &imgSampler.grayLUT
					if fullCov && !hasMask && pa >= 1 && normal {
						if !originRecorded {
							recordOrigin()
							originRecorded = true
						}
						for i := innerL; i < innerR; i++ {
							curX, curY := px0+float64(i)*dpx, py0+float64(i)*dpy
							c3 := lut[fastPix[int(curY)*fastStride+int(curX)]]
							dstRow[i] = codecpdf.CompositePixel32{R: c3[0], G: c3[1], B: c3[2], Alpha: 1, Effect: 1, Shape: 1}
						}
					} else {
						for i := innerL; i < innerR; i++ {
							curX, curY := px0+float64(i)*dpx, py0+float64(i)*dpy
							var shape float32
							var fullA bool
							if fullCov {
								shape, fullA = 1, true
							} else {
								aByte := covRow[4*i+3]
								if aByte == 0 {
									continue
								}
								shape = codecpdf.Inv255LUT32[aByte]
								fullA = aByte == 255
							}
							if !originRecorded {
								recordOrigin()
								originRecorded = true
							}
							c3 := lut[fastPix[int(curY)*fastStride+int(curX)]]
							op := pa
							if hasMask {
								op *= maskRow[i]
							}
							blendPixel(&dstRow[i], c3[0], c3[1], c3[2], shape, op, fullA && op >= 1)
						}
					}
				} else {
					if fullCov && !hasMask && pa >= 1 && normal {
						if !originRecorded {
							recordOrigin()
							originRecorded = true
						}
						for i := innerL; i < innerR; i++ {
							curX, curY := px0+float64(i)*dpx, py0+float64(i)*dpy
							sr := codecpdf.Inv255LUT32[fastPix[int(curY)*fastStride+int(curX)]]
							dstRow[i] = codecpdf.CompositePixel32{R: sr, G: sr, B: sr, Alpha: 1, Effect: 1, Shape: 1}
						}
					} else {
						for i := innerL; i < innerR; i++ {
							curX, curY := px0+float64(i)*dpx, py0+float64(i)*dpy
							var shape float32
							var fullA bool
							if fullCov {
								shape, fullA = 1, true
							} else {
								aByte := covRow[4*i+3]
								if aByte == 0 {
									continue
								}
								shape = codecpdf.Inv255LUT32[aByte]
								fullA = aByte == 255
							}
							if !originRecorded {
								recordOrigin()
								originRecorded = true
							}
							sr := codecpdf.Inv255LUT32[fastPix[int(curY)*fastStride+int(curX)]]
							op := pa
							if hasMask {
								op *= maskRow[i]
							}
							blendPixel(&dstRow[i], sr, sr, sr, shape, op, fullA && op >= 1)
						}
					}
				}
			} else if isRGBA {
				if fullCov && !hasMask && pa >= 1 && normal {
					if !originRecorded {
						recordOrigin()
						originRecorded = true
					}
					for i := innerL; i < innerR; i++ {
						curX, curY := px0+float64(i)*dpx, py0+float64(i)*dpy
						tx, ty := curX-0.5, curY-0.5
						ix, iy := int(tx), int(ty)
						wx, wy := float32(tx-float64(ix)), float32(ty-float64(iy))
						omx, omy := 1-wx, 1-wy
						w00, w10, w01, w11 := omx*omy, wx*omy, omx*wy, wx*wy
						o0 := iy*fastStride + ix*4
						o1 := o0 + fastStride
						sr := codecpdf.Inv255LUT32[fastPix[o0]]*w00 + codecpdf.Inv255LUT32[fastPix[o0+4]]*w10 + codecpdf.Inv255LUT32[fastPix[o1]]*w01 + codecpdf.Inv255LUT32[fastPix[o1+4]]*w11
						sg := codecpdf.Inv255LUT32[fastPix[o0+1]]*w00 + codecpdf.Inv255LUT32[fastPix[o0+5]]*w10 + codecpdf.Inv255LUT32[fastPix[o1+1]]*w01 + codecpdf.Inv255LUT32[fastPix[o1+5]]*w11
						sb := codecpdf.Inv255LUT32[fastPix[o0+2]]*w00 + codecpdf.Inv255LUT32[fastPix[o0+6]]*w10 + codecpdf.Inv255LUT32[fastPix[o1+2]]*w01 + codecpdf.Inv255LUT32[fastPix[o1+6]]*w11
						if graySpace {
							sg, sb = sr, sr
						}
						dstRow[i] = codecpdf.CompositePixel32{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
					}
				} else {
					for i := innerL; i < innerR; i++ {
						curX, curY := px0+float64(i)*dpx, py0+float64(i)*dpy
						var shape float32
						var fullA bool
						if fullCov {
							shape, fullA = 1, true
						} else {
							aByte := covRow[4*i+3]
							if aByte == 0 {
								continue
							}
							shape = codecpdf.Inv255LUT32[aByte]
							fullA = aByte == 255
						}
						if !originRecorded {
							recordOrigin()
							originRecorded = true
						}
						tx, ty := curX-0.5, curY-0.5
						ix, iy := int(tx), int(ty)
						wx, wy := float32(tx-float64(ix)), float32(ty-float64(iy))
						omx, omy := 1-wx, 1-wy
						w00, w10, w01, w11 := omx*omy, wx*omy, omx*wy, wx*wy
						o0 := iy*fastStride + ix*4
						o1 := o0 + fastStride
						sr := codecpdf.Inv255LUT32[fastPix[o0]]*w00 + codecpdf.Inv255LUT32[fastPix[o0+4]]*w10 + codecpdf.Inv255LUT32[fastPix[o1]]*w01 + codecpdf.Inv255LUT32[fastPix[o1+4]]*w11
						sg := codecpdf.Inv255LUT32[fastPix[o0+1]]*w00 + codecpdf.Inv255LUT32[fastPix[o0+5]]*w10 + codecpdf.Inv255LUT32[fastPix[o1+1]]*w01 + codecpdf.Inv255LUT32[fastPix[o1+5]]*w11
						sb := codecpdf.Inv255LUT32[fastPix[o0+2]]*w00 + codecpdf.Inv255LUT32[fastPix[o0+6]]*w10 + codecpdf.Inv255LUT32[fastPix[o1+2]]*w01 + codecpdf.Inv255LUT32[fastPix[o1+6]]*w11
						if graySpace {
							sg, sb = sr, sr
						}
						op := pa
						if hasMask {
							op *= maskRow[i]
						}
						blendPixel(&dstRow[i], sr, sg, sb, shape, op, fullA && op >= 1)
					}
				}
			} else {
				if fullCov && !hasMask && pa >= 1 && normal {
					if !originRecorded {
						recordOrigin()
						originRecorded = true
					}
					for i := innerL; i < innerR; i++ {
						curX, curY := px0+float64(i)*dpx, py0+float64(i)*dpy
						tx, ty := curX-0.5, curY-0.5
						ix, iy := int(tx), int(ty)
						wx, wy := float32(tx-float64(ix)), float32(ty-float64(iy))
						omx, omy := 1-wx, 1-wy
						w00, w10, w01, w11 := omx*omy, wx*omy, omx*wy, wx*wy
						o0 := iy*fastStride + ix
						o1 := o0 + fastStride
						sr := codecpdf.Inv255LUT32[fastPix[o0]]*w00 + codecpdf.Inv255LUT32[fastPix[o0+1]]*w10 + codecpdf.Inv255LUT32[fastPix[o1]]*w01 + codecpdf.Inv255LUT32[fastPix[o1+1]]*w11
						dstRow[i] = codecpdf.CompositePixel32{R: sr, G: sr, B: sr, Alpha: 1, Effect: 1, Shape: 1}
					}
				} else {
					for i := innerL; i < innerR; i++ {
						curX, curY := px0+float64(i)*dpx, py0+float64(i)*dpy
						var shape float32
						var fullA bool
						if fullCov {
							shape, fullA = 1, true
						} else {
							aByte := covRow[4*i+3]
							if aByte == 0 {
								continue
							}
							shape = codecpdf.Inv255LUT32[aByte]
							fullA = aByte == 255
						}
						if !originRecorded {
							recordOrigin()
							originRecorded = true
						}
						tx, ty := curX-0.5, curY-0.5
						ix, iy := int(tx), int(ty)
						wx, wy := float32(tx-float64(ix)), float32(ty-float64(iy))
						omx, omy := 1-wx, 1-wy
						w00, w10, w01, w11 := omx*omy, wx*omy, omx*wy, wx*wy
						o0 := iy*fastStride + ix
						o1 := o0 + fastStride
						sr := codecpdf.Inv255LUT32[fastPix[o0]]*w00 + codecpdf.Inv255LUT32[fastPix[o0+1]]*w10 + codecpdf.Inv255LUT32[fastPix[o1]]*w01 + codecpdf.Inv255LUT32[fastPix[o1+1]]*w11
						op := pa
						if hasMask {
							op *= maskRow[i]
						}
						blendPixel(&dstRow[i], sr, sr, sr, shape, op, fullA && op >= 1)
					}
				}
			}
		}
		if innerR < n {
			runClamp(innerR, n)
		}
	}
	return nil
}

// drawImage16Fast32 使用扫描线仿射步进与零边界分支内圈直接索引16位带透明通道ImageComponents.Pix完成单精度混合
// 入参: imgSampler 就绪16位图像采样器, coverage 可选RGBA覆盖图像, covRect 覆盖像素范围, fullCov 是否全区域满覆盖, step 像素毫米步长, pa 画刷不透明度, mask 可选单精度软蒙版, pixels 目标缓冲, space 混合空间, mode 混合模式名, modeCode 预映射混合枚举, graySpace 是否灰度空间, useImageShape 是否图像形状语义, recordOrigin 来源记录回调
// 返回: error 混合或取消错误
func (c *pdfCompositor) drawImage16Fast32(imgSampler *pdfCompositeImageSampler, coverage image.Image, covRect image.Rectangle, fullCov bool, step float64, pa float32, mask []float32, pixels []codecpdf.CompositePixel32, space *pdfgo.ColorSpace, mode pdfgo.Name, modeCode codecpdf.BlendMode32, graySpace, useImageShape bool, recordOrigin func()) error {
	region := covRect
	n := region.Dx()
	if n <= 0 || region.Dy() <= 0 {
		return nil
	}
	dx, dy := imgSampler.dx, imgSampler.dy
	pix16 := imgSampler.fastPix16
	isRGBA := imgSampler.fastKind == pdfImageSampleRGBA16
	elemWords := 2
	if isRGBA {
		elemWords = 4
	}
	if dx <= 0 || dy <= 0 || len(pix16) == 0 || uint64(dx) > uint64(len(pix16)/elemWords)/uint64(dy) {
		return nil
	}
	originRecorded := c.origins == nil
	m := imgSampler.inverse.Mul(c.inverse)
	fdx, fdy := imgSampler.fdx, imgSampler.fdy
	dpx, dpy := m[0]*step*fdx, -m[1]*step*fdy
	interp := imgSampler.interpolate
	normal := modeCode == codecpdf.BlendNormal32
	hasMask := mask != nil
	marginX := max(1e-9, fdx*1e-12)
	marginY := max(1e-9, fdy*1e-12)
	var loX, hiX, loY, hiY float64
	if interp {
		if dx >= 2 && dy >= 2 {
			loX, hiX = 0.5+marginX, fdx-0.5-marginX
			loY, hiY = 0.5+marginY, fdy-0.5-marginY
		}
	} else {
		loX, hiX = marginX, fdx-marginX
		loY, hiY = marginY, fdy-marginY
	}
	blendPixel16 := func(tp *codecpdf.CompositePixel32, sr, sg, sb, imgAlpha, shape, opacity float32, fullA bool) {
		if imgAlpha <= 0 {
			if useImageShape {
				return
			}
			if !originRecorded {
				recordOrigin()
				originRecorded = true
			}
			tp.Shape = shape + tp.Shape*(1-shape)
			if tp.Effect > tp.Shape {
				tp.Effect = tp.Shape
			}
			return
		}
		if useImageShape {
			shape *= imgAlpha
			if shape == 0 {
				return
			}
		} else {
			opacity *= imgAlpha
		}
		if !originRecorded {
			recordOrigin()
			originRecorded = true
		}
		if fullA && imgAlpha >= 1 && opacity >= 1 && normal {
			*tp = codecpdf.CompositePixel32{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
			return
		}
		sa := shape * opacity
		if normal {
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
			return
		}
		_ = codecpdf.CompositeOver32WithMode(tp, sr, sg, sb, sa, space, mode, modeCode)
		tp.Shape = shape + tp.Shape*(1-shape)
		if tp.Effect > tp.Shape {
			tp.Effect = tp.Shape
		}
	}
	sampleClamp := func(px, py float64) (float32, float32, float32, float32, bool) {
		if px < 0 || px > fdx || py < 0 || py > fdy {
			return 0, 0, 0, 0, false
		}
		if interp {
			tx, ty := px-0.5, py-0.5
			ix, iy := int(math.Floor(tx)), int(math.Floor(ty))
			wx, wy := float32(tx-float64(ix)), float32(ty-float64(iy))
			x0, x1 := max(0, min(dx-1, ix)), max(0, min(dx-1, ix+1))
			y0, y1 := max(0, min(dy-1, iy)), max(0, min(dy-1, iy+1))
			omx, omy := 1-wx, 1-wy
			w00, w10, w01, w11 := omx*omy, wx*omy, omx*wy, wx*wy
			if isRGBA {
				o00, o10 := (y0*dx+x0)*4, (y0*dx+x1)*4
				o01, o11 := (y1*dx+x0)*4, (y1*dx+x1)*4
				aw00 := float32(pix16[o00+3]) * pdfInv65535F32 * w00
				aw10 := float32(pix16[o10+3]) * pdfInv65535F32 * w10
				aw01 := float32(pix16[o01+3]) * pdfInv65535F32 * w01
				aw11 := float32(pix16[o11+3]) * pdfInv65535F32 * w11
				alpha := aw00 + aw10 + aw01 + aw11
				if alpha == 0 {
					return 0, 0, 0, 0, true
				}
				scale := pdfInv65535F32 / alpha
				sr := min(max((float32(pix16[o00])*aw00+float32(pix16[o10])*aw10+float32(pix16[o01])*aw01+float32(pix16[o11])*aw11)*scale, 0), 1)
				if graySpace {
					return sr, sr, sr, alpha, true
				}
				sg := min(max((float32(pix16[o00+1])*aw00+float32(pix16[o10+1])*aw10+float32(pix16[o01+1])*aw01+float32(pix16[o11+1])*aw11)*scale, 0), 1)
				sb := min(max((float32(pix16[o00+2])*aw00+float32(pix16[o10+2])*aw10+float32(pix16[o01+2])*aw01+float32(pix16[o11+2])*aw11)*scale, 0), 1)
				return sr, sg, sb, alpha, true
			}
			o00, o10 := (y0*dx+x0)*2, (y0*dx+x1)*2
			o01, o11 := (y1*dx+x0)*2, (y1*dx+x1)*2
			aw00 := float32(pix16[o00+1]) * pdfInv65535F32 * w00
			aw10 := float32(pix16[o10+1]) * pdfInv65535F32 * w10
			aw01 := float32(pix16[o01+1]) * pdfInv65535F32 * w01
			aw11 := float32(pix16[o11+1]) * pdfInv65535F32 * w11
			alpha := aw00 + aw10 + aw01 + aw11
			if alpha == 0 {
				return 0, 0, 0, 0, true
			}
			sr := min(max((float32(pix16[o00])*aw00+float32(pix16[o10])*aw10+float32(pix16[o01])*aw01+float32(pix16[o11])*aw11)*(pdfInv65535F32/alpha), 0), 1)
			return sr, sr, sr, alpha, true
		}
		sx := max(0, min(dx-1, int(math.Floor(px))))
		sy := max(0, min(dy-1, int(math.Floor(py))))
		if isRGBA {
			off := (sy*dx + sx) * 4
			a16 := pix16[off+3]
			if a16 == 0 {
				return 0, 0, 0, 0, true
			}
			sr := float32(pix16[off]) * pdfInv65535F32
			if graySpace {
				return sr, sr, sr, float32(a16) * pdfInv65535F32, true
			}
			return sr, float32(pix16[off+1]) * pdfInv65535F32, float32(pix16[off+2]) * pdfInv65535F32, float32(a16) * pdfInv65535F32, true
		}
		off := (sy*dx + sx) * 2
		a16 := pix16[off+1]
		if a16 == 0 {
			return 0, 0, 0, 0, true
		}
		sr := float32(pix16[off]) * pdfInv65535F32
		return sr, sr, sr, float32(a16) * pdfInv65535F32, true
	}
	covW := covRect.Dx()
	for y := region.Min.Y; y < region.Max.Y; y++ {
		if y&15 == 0 {
			if err := c.importer.ctx.Err(); err != nil {
				return err
			}
		}
		var covRow []byte
		if !fullCov {
			covRow = codecpdf.CoverageRow(coverage, y-covRect.Min.Y, 0, covW)
		}
		rowStart := y*c.width + region.Min.X
		dstRow := pixels[rowStart : rowStart+n]
		var maskRow []float32
		if hasMask {
			maskRow = mask[rowStart : rowStart+n]
		}
		uv0 := m.Apply(pdfgo.Point{X: c.box.X + (float64(region.Min.X)+.5)*step, Y: c.box.Y + (float64(y)+.5)*step})
		px0, py0 := uv0.X*fdx, (1-uv0.Y)*fdy
		innerL, innerR := pdfClampLinearSpan(n, px0, dpx, loX, hiX)
		if innerL < innerR {
			yl, yr := pdfClampLinearSpan(n, py0, dpy, loY, hiY)
			innerL, innerR = max(innerL, yl), min(innerR, yr)
			if innerL > innerR {
				innerL, innerR = 0, 0
			}
		}
		runClamp := func(start, end int) {
			for i := start; i < end; i++ {
				curX, curY := px0+float64(i)*dpx, py0+float64(i)*dpy
				var shape float32
				var fullA bool
				if fullCov {
					shape, fullA = 1, true
				} else {
					aByte := covRow[4*i+3]
					if aByte == 0 {
						continue
					}
					shape = codecpdf.Inv255LUT32[aByte]
					fullA = aByte == 255
				}
				sr, sg, sb, imgAlpha, inBounds := sampleClamp(curX, curY)
				if !inBounds {
					if useImageShape {
						continue
					}
					if !originRecorded {
						recordOrigin()
						originRecorded = true
					}
					tp := &dstRow[i]
					tp.Shape = shape + tp.Shape*(1-shape)
					if tp.Effect > tp.Shape {
						tp.Effect = tp.Shape
					}
					continue
				}
				op := pa
				if hasMask {
					op *= maskRow[i]
				}
				blendPixel16(&dstRow[i], sr, sg, sb, imgAlpha, shape, op, fullA)
			}
		}
		if innerL > 0 {
			runClamp(0, innerL)
		}
		if innerL < innerR {
			if !interp {
				if isRGBA {
					for i := innerL; i < innerR; i++ {
						curX, curY := px0+float64(i)*dpx, py0+float64(i)*dpy
						var shape float32
						var fullA bool
						if fullCov {
							shape, fullA = 1, true
						} else {
							aByte := covRow[4*i+3]
							if aByte == 0 {
								continue
							}
							shape = codecpdf.Inv255LUT32[aByte]
							fullA = aByte == 255
						}
						off := (int(curY)*dx + int(curX)) * 4
						a16 := pix16[off+3]
						if a16 == 0 {
							if useImageShape {
								continue
							}
							if !originRecorded {
								recordOrigin()
								originRecorded = true
							}
							tp := &dstRow[i]
							tp.Shape = shape + tp.Shape*(1-shape)
							if tp.Effect > tp.Shape {
								tp.Effect = tp.Shape
							}
							continue
						}
						sr := float32(pix16[off]) * pdfInv65535F32
						var sg, sb float32
						if graySpace {
							sg, sb = sr, sr
						} else {
							sg = float32(pix16[off+1]) * pdfInv65535F32
							sb = float32(pix16[off+2]) * pdfInv65535F32
						}
						if a16 == 65535 && fullA && !hasMask && pa >= 1 && normal {
							if !originRecorded {
								recordOrigin()
								originRecorded = true
							}
							dstRow[i] = codecpdf.CompositePixel32{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
							continue
						}
						op := pa
						if hasMask {
							op *= maskRow[i]
						}
						blendPixel16(&dstRow[i], sr, sg, sb, float32(a16)*pdfInv65535F32, shape, op, fullA)
					}
				} else {
					for i := innerL; i < innerR; i++ {
						curX, curY := px0+float64(i)*dpx, py0+float64(i)*dpy
						var shape float32
						var fullA bool
						if fullCov {
							shape, fullA = 1, true
						} else {
							aByte := covRow[4*i+3]
							if aByte == 0 {
								continue
							}
							shape = codecpdf.Inv255LUT32[aByte]
							fullA = aByte == 255
						}
						off := (int(curY)*dx + int(curX)) * 2
						a16 := pix16[off+1]
						if a16 == 0 {
							if useImageShape {
								continue
							}
							if !originRecorded {
								recordOrigin()
								originRecorded = true
							}
							tp := &dstRow[i]
							tp.Shape = shape + tp.Shape*(1-shape)
							if tp.Effect > tp.Shape {
								tp.Effect = tp.Shape
							}
							continue
						}
						sr := float32(pix16[off]) * pdfInv65535F32
						if a16 == 65535 && fullA && !hasMask && pa >= 1 && normal {
							if !originRecorded {
								recordOrigin()
								originRecorded = true
							}
							dstRow[i] = codecpdf.CompositePixel32{R: sr, G: sr, B: sr, Alpha: 1, Effect: 1, Shape: 1}
							continue
						}
						op := pa
						if hasMask {
							op *= maskRow[i]
						}
						blendPixel16(&dstRow[i], sr, sr, sr, float32(a16)*pdfInv65535F32, shape, op, fullA)
					}
				}
			} else if isRGBA {
				for i := innerL; i < innerR; i++ {
					curX, curY := px0+float64(i)*dpx, py0+float64(i)*dpy
					var shape float32
					var fullA bool
					if fullCov {
						shape, fullA = 1, true
					} else {
						aByte := covRow[4*i+3]
						if aByte == 0 {
							continue
						}
						shape = codecpdf.Inv255LUT32[aByte]
						fullA = aByte == 255
					}
					tx, ty := curX-0.5, curY-0.5
					ix, iy := int(tx), int(ty)
					wx, wy := float32(tx-float64(ix)), float32(ty-float64(iy))
					omx, omy := 1-wx, 1-wy
					w00, w10, w01, w11 := omx*omy, wx*omy, omx*wy, wx*wy
					o0 := (iy*dx + ix) * 4
					o1 := o0 + dx*4
					aw00 := float32(pix16[o0+3]) * pdfInv65535F32 * w00
					aw10 := float32(pix16[o0+7]) * pdfInv65535F32 * w10
					aw01 := float32(pix16[o1+3]) * pdfInv65535F32 * w01
					aw11 := float32(pix16[o1+7]) * pdfInv65535F32 * w11
					alpha := aw00 + aw10 + aw01 + aw11
					op := pa
					if hasMask {
						op *= maskRow[i]
					}
					if alpha == 0 {
						blendPixel16(&dstRow[i], 0, 0, 0, 0, shape, op, fullA)
						continue
					}
					scale := pdfInv65535F32 / alpha
					sr := min(max((float32(pix16[o0])*aw00+float32(pix16[o0+4])*aw10+float32(pix16[o1])*aw01+float32(pix16[o1+4])*aw11)*scale, 0), 1)
					var sg, sb float32
					if graySpace {
						sg, sb = sr, sr
					} else {
						sg = min(max((float32(pix16[o0+1])*aw00+float32(pix16[o0+5])*aw10+float32(pix16[o1+1])*aw01+float32(pix16[o1+5])*aw11)*scale, 0), 1)
						sb = min(max((float32(pix16[o0+2])*aw00+float32(pix16[o0+6])*aw10+float32(pix16[o1+2])*aw01+float32(pix16[o1+6])*aw11)*scale, 0), 1)
					}
					blendPixel16(&dstRow[i], sr, sg, sb, alpha, shape, op, fullA)
				}
			} else {
				for i := innerL; i < innerR; i++ {
					curX, curY := px0+float64(i)*dpx, py0+float64(i)*dpy
					var shape float32
					var fullA bool
					if fullCov {
						shape, fullA = 1, true
					} else {
						aByte := covRow[4*i+3]
						if aByte == 0 {
							continue
						}
						shape = codecpdf.Inv255LUT32[aByte]
						fullA = aByte == 255
					}
					tx, ty := curX-0.5, curY-0.5
					ix, iy := int(tx), int(ty)
					wx, wy := float32(tx-float64(ix)), float32(ty-float64(iy))
					omx, omy := 1-wx, 1-wy
					w00, w10, w01, w11 := omx*omy, wx*omy, omx*wy, wx*wy
					o0 := (iy*dx + ix) * 2
					o1 := o0 + dx*2
					aw00 := float32(pix16[o0+1]) * pdfInv65535F32 * w00
					aw10 := float32(pix16[o0+3]) * pdfInv65535F32 * w10
					aw01 := float32(pix16[o1+1]) * pdfInv65535F32 * w01
					aw11 := float32(pix16[o1+3]) * pdfInv65535F32 * w11
					alpha := aw00 + aw10 + aw01 + aw11
					op := pa
					if hasMask {
						op *= maskRow[i]
					}
					if alpha == 0 {
						blendPixel16(&dstRow[i], 0, 0, 0, 0, shape, op, fullA)
						continue
					}
					sr := min(max((float32(pix16[o0])*aw00+float32(pix16[o0+2])*aw10+float32(pix16[o1])*aw01+float32(pix16[o1+2])*aw11)*(pdfInv65535F32/alpha), 0), 1)
					blendPixel16(&dstRow[i], sr, sr, sr, alpha, shape, op, fullA)
				}
			}
		}
		if innerR < n {
			runClamp(innerR, n)
		}
	}
	return nil
}

// drawPaint32 在单精度路径下结合几何覆盖、纯色扫描线、图像仿射步进与渐变采样完成混合
// 入参: node 图元, outline 描边标志, paint 画刷, mode 混合模式, mask 可选单精度软蒙版, initial 挖空初始背景, pixels 输出缓冲, space 混合空间
// 返回: error 几何或颜色错误
func (c *pdfCompositor) drawPaint32(node pdfCompositeNode, outline bool, paint pdfgo.Paint, mode pdfgo.Name, mask []float32, initial []codecpdf.CompositePixel32, pixels []codecpdf.CompositePixel32, space *pdfgo.ColorSpace) error {
	var coverage image.Image
	var covRect image.Rectangle
	var err error
	fullRect, fullCov := c.axisAlignedFullCoverage(node, outline)
	if fullCov {
		if fullRect.Empty() {
			return nil
		}
		covRect = fullRect
	} else {
		coverage, covRect, err = c.coverageRect(node, outline)
		if err != nil || coverage == nil {
			return err
		}
		defer c.releaseCoverage(coverage)
	}
	style, _, _ := node.stylePtr()
	imageShape := false
	if node.image != nil && (node.image.Image.ImageMask || node.image.Image.Mask != nil) {
		if c.parallel {
			imageShape = !c.parallelSoftMask[node.image.Image]
		} else {
			soft, sErr := node.image.Image.HasSoftMask()
			if sErr != nil {
				return sErr
			}
			imageShape = !soft
		}
	}
	step := 25.4 / c.importer.rasterDPI
	solid := paint.Axial == nil && paint.Radial == nil && paint.Function == nil && paint.Tiling == nil && paint.Mesh == nil && paint.Shading == nil
	uniform := node.image == nil && solid
	var shading []pdfShadingPixel
	if paint.Mesh != nil && (node.image == nil || node.image.Image.ImageMask) {
		shading, err = c.mesh(paint.Mesh, space, style.ColorConversion)
		if err != nil {
			return err
		}
	} else if (paint.Axial != nil || paint.Radial != nil || paint.Function != nil) && (node.image == nil || node.image.Image.ImageMask) {
		shading, err = c.gradient(paint, space, &node, outline)
		if err != nil {
			return err
		}
	}
	var sampler *pdfCompositeColorSampler
	if g := paint.Axial; (node.image == nil || node.image.Image.ImageMask) && shading == nil && g != nil && g.Bounds == nil && g.Background == nil {
		sampler = &pdfCompositeColorSampler{paint: paint, space: space, intent: style.RenderingIntent, conversion: style.ColorConversion}
	}
	if g := paint.Radial; (node.image == nil || node.image.Image.ImageMask) && shading == nil && g != nil && g.Bounds == nil && g.Background == nil {
		sampler = &pdfCompositeColorSampler{paint: paint, space: space, intent: style.RenderingIntent, conversion: style.ColorConversion}
	}
	region := covRect
	var uniformPoint pdfgo.Point
	if sampler != nil && node.image == nil && !region.Empty() && c.inverse[1] == 0 && c.inverse[2] == 0 {
		first := c.inverse.Apply(pdfgo.Point{X: c.box.X + (float64(region.Min.X)+.5)*step, Y: c.box.Y + (float64(region.Min.Y)+.5)*step})
		last := c.inverse.Apply(pdfgo.Point{X: c.box.X + (float64(region.Max.X)-.5)*step, Y: c.box.Y + (float64(region.Max.Y)-.5)*step})
		if sampler.constant(first, last) {
			uniform, uniformPoint = true, first
		}
	}
	graySpace := space.Model == "DeviceGray" && !space.Calibrated()
	modeCode := codecpdf.ParseBlendMode32(mode)
	recordOrigin := func() {
		if c.origins == nil {
			return
		}
		switch {
		case node.path != nil:
			c.origins.add(node.path.Sequence)
		case node.text != nil:
			origin := c.importer.textOrigin(*node.text)
			c.origins.add(origin.sequence)
			for _, sequence := range origin.related {
				c.origins.add(sequence)
			}
		case node.image != nil:
			c.origins.add(node.image.Sequence)
		}
	}
	covW := covRect.Dx()
	if uniform && initial == nil {
		var uVals [4]float64
		if sampler != nil {
			uVals, _, err = sampler.color(uniformPoint)
		} else {
			uVals, _, err = codecpdf.CompositeColor(paint, pdfgo.Point{}, space, style.RenderingIntent, style.ColorConversion)
		}
		if err != nil {
			return err
		}
		sr, sg, sb := float32(uVals[0]), float32(uVals[1]), float32(uVals[2])
		if graySpace {
			sg, sb = sr, sr
		}
		pa := float32(paint.Alpha)
		originRecorded := c.origins == nil
		spanLen := region.Dx()
		for y := region.Min.Y; y < region.Max.Y; y++ {
			if y&15 == 0 {
				if err := c.importer.ctx.Err(); err != nil {
					return err
				}
			}
			rowStart := y*c.width + region.Min.X
			var maskRow []float32
			if mask != nil {
				maskRow = mask[rowStart : rowStart+spanLen]
			}
			var covRow []byte
			if !fullCov {
				covRow = codecpdf.CoverageRow(coverage, y-covRect.Min.Y, 0, covW)
			}
			if fullCov || covRow != nil {
				touched, spanErr := codecpdf.CompositeOver32Span(pixels[rowStart:rowStart+spanLen], covRow, maskRow, sr, sg, sb, pa, space, mode, modeCode, style.AlphaIsShape)
				if spanErr != nil {
					return spanErr
				}
				if touched && !originRecorded {
					recordOrigin()
					originRecorded = true
				}
				continue
			}
			cy := y - covRect.Min.Y
			rowBase := y * c.width
			for x := region.Min.X; x < region.Max.X; x++ {
				a := baseimage.AlphaAt(coverage, x-covRect.Min.X, cy)
				if a == 0 {
					continue
				}
				shape := float32(a) / 65535
				opacity := pa
				if mask != nil {
					opacity *= mask[rowBase+x]
				}
				if style.AlphaIsShape {
					shape, opacity = shape*opacity, 1
					if shape == 0 {
						continue
					}
				}
				if !originRecorded {
					recordOrigin()
					originRecorded = true
				}
				tp := &pixels[rowBase+x]
				if err := codecpdf.CompositeOver32WithMode(tp, sr, sg, sb, shape*opacity, space, mode, modeCode); err != nil {
					return err
				}
				tp.Shape = shape + tp.Shape*(1-shape)
				if tp.Effect > tp.Shape {
					tp.Effect = tp.Shape
				}
			}
		}
		return nil
	}
	var imgSampler *pdfCompositeImageSampler
	if node.image != nil && !region.Empty() {
		imgSampler, err = c.prepareImageSampler(node.image, space)
		if err != nil {
			return err
		}
		_, isRGBACov := coverage.(*image.RGBA)
		if (fullCov || isRGBACov) && shading == nil && sampler == nil && !imgSampler.imageMask && (imgSampler.sameSpace || imgSampler.hasGrayLUT) && !style.AlphaIsShape && initial == nil && modeCode < codecpdf.BlendOther32 {
			switch imgSampler.fastKind {
			case pdfImageSampleRGBA8, pdfImageSampleGray8:
				return c.drawImageFast32(imgSampler, coverage, covRect, fullCov, step, float32(paint.Alpha), mask, pixels, space, mode, modeCode, graySpace, c.shadingSource || imageShape, recordOrigin)
			case pdfImageSampleRGBA16, pdfImageSampleGray16:
				return c.drawImage16Fast32(imgSampler, coverage, covRect, fullCov, step, float32(paint.Alpha), mask, pixels, space, mode, modeCode, graySpace, c.shadingSource || imageShape, recordOrigin)
			}
		}
	}
	var uniformValues [4]float64
	uniformReady := false
	originRecorded := c.origins == nil
	pageDx, pageDy := c.inverse[0]*step, c.inverse[1]*step
	for y := region.Min.Y; y < region.Max.Y; y++ {
		if y&15 == 0 {
			if err := c.importer.ctx.Err(); err != nil {
				return err
			}
		}
		var row []byte
		cy := y - covRect.Min.Y
		if !fullCov {
			row = codecpdf.CoverageRow(coverage, cy, 0, covW)
		}
		rowBase := y * c.width
		pagePt := c.inverse.Apply(pdfgo.Point{X: c.box.X + (float64(region.Min.X)+.5)*step, Y: c.box.Y + (float64(y)+.5)*step})
		for x := region.Min.X; x < region.Max.X; x++ {
			curPt := pagePt
			pagePt.X += pageDx
			pagePt.Y += pageDy
			var shape float32
			if fullCov {
				shape = 1
			} else if row != nil {
				aByte := row[4*(x-covRect.Min.X)+3]
				if aByte == 0 {
					continue
				}
				shape = codecpdf.Inv255LUT32[aByte]
			} else {
				a := baseimage.AlphaAt(coverage, x-covRect.Min.X, cy)
				if a == 0 {
					continue
				}
				shape = float32(a) / 65535
			}
			index := rowBase + x
			opacity := float32(paint.Alpha)
			if mask != nil {
				opacity *= mask[index]
			}
			var sr, sg, sb float32
			if shading != nil {
				sv := shading[index]
				sr, sg, sb = float32(sv.Values[0]), float32(sv.Values[1]), float32(sv.Values[2])
				if paint.Mesh == nil {
					shape = float32(sv.Shape)
				} else {
					shape *= float32(sv.Shape)
				}
				if node.image != nil && paint.Mesh != nil {
					_, alpha, imgErr := imgSampler.color(curPt)
					if imgErr != nil {
						return imgErr
					}
					if c.shadingSource || imageShape {
						shape *= float32(alpha)
					} else {
						opacity *= float32(alpha)
					}
				}
			} else if uniform {
				if !uniformReady {
					if sampler != nil {
						uniformValues, _, err = sampler.color(uniformPoint)
					} else {
						uniformValues, _, err = codecpdf.CompositeColor(paint, pdfgo.Point{}, space, style.RenderingIntent, style.ColorConversion)
					}
					if err != nil {
						return err
					}
					uniformReady = true
				}
				sr, sg, sb = float32(uniformValues[0]), float32(uniformValues[1]), float32(uniformValues[2])
			} else if node.image != nil {
				vals, alpha, imgErr := imgSampler.color(curPt)
				if imgErr != nil {
					return imgErr
				}
				if sampler != nil {
					var visible bool
					vals, visible, err = sampler.color(curPt)
					if err != nil {
						return err
					}
					if !visible {
						alpha = 0
					}
				}
				sr, sg, sb = float32(vals[0]), float32(vals[1]), float32(vals[2])
				if c.shadingSource || imageShape {
					shape *= float32(alpha)
				} else {
					opacity *= float32(alpha)
				}
			} else {
				var vals [4]float64
				var visible bool
				if sampler != nil {
					vals, visible, err = sampler.color(curPt)
				} else {
					vals, visible, err = codecpdf.CompositeColor(paint, curPt, space, style.RenderingIntent, style.ColorConversion)
				}
				if err != nil {
					return err
				}
				if !visible {
					shape = 0
				}
				sr, sg, sb = float32(vals[0]), float32(vals[1]), float32(vals[2])
			}
			if graySpace {
				sg, sb = sr, sr
			}
			if style.AlphaIsShape {
				shape, opacity = shape*opacity, 1
			}
			if !originRecorded && shape != 0 {
				recordOrigin()
				originRecorded = true
			}
			if initial != nil {
				pixel := initial[index]
				if err := codecpdf.CompositeOver32WithMode(&pixel, sr, sg, sb, opacity, space, mode, modeCode); err != nil {
					return err
				}
				if shape >= 1 {
					tp := &pixels[index]
					tp.R, tp.G, tp.B = pixel.R, pixel.G, pixel.B
					tp.Alpha, tp.Effect, tp.Shape = pixel.Alpha, pixel.Effect, 1
				} else {
					codecpdf.CompositeInterpolate32(&pixels[index], pixel, shape)
					pixels[index].Shape = pixels[index].Shape*(1-shape) + shape
					if pixels[index].Effect > pixels[index].Shape {
						pixels[index].Effect = pixels[index].Shape
					}
				}
			} else {
				tp := &pixels[index]
				if err := codecpdf.CompositeOver32WithMode(tp, sr, sg, sb, shape*opacity, space, mode, modeCode); err != nil {
					return err
				}
				tp.Shape = shape + tp.Shape*(1-shape)
				if tp.Effect > tp.Shape {
					tp.Effect = tp.Shape
				}
			}
		}
	}
	return nil
}

// compositeNodesDirectOver 检查节点列表是否满足ISO 32000-1第11.4.3节Normal源覆盖结合律，允许孤立透明组原地直通合成
// 入参: nodes 透明组子节点列表
// 返回: bool 是否允许在父缓冲直接按序绘制
func compositeNodesDirectOver(nodes []pdfCompositeNode) bool {
	for i := range nodes {
		n := &nodes[i]
		if g := n.group; g != nil {
			if !codecpdf.NormalBlend(g.BlendMode) || g.AlphaIsShape {
				return false
			}
			if g.Isolated {
				continue
			}
			if g.Knockout || g.Alpha != 1 || g.SoftMask != nil || !compositeNodesDirectOver(n.children) {
				return false
			}
			continue
		}
		s, fill, stroke := n.stylePtr()
		if !codecpdf.NormalBlend(s.BlendMode) || s.AlphaIsShape || fill && stroke {
			return false
		}
	}
	return true
}

// drawGroup32 在单精度路径下按紧包围盒裁剪透明组并复用池化单精度缓冲与父级只读软蒙版
// 入参: node 透明组, pixels 父组像素, parent 父混合空间
// 返回: error 颜色或合成错误
func (c *pdfCompositor) drawGroup32(node pdfCompositeNode, pixels []codecpdf.CompositePixel32, parent *pdfgo.ColorSpace) error {
	g := node.group
	b, err := c.groupBounds(node)
	if err != nil {
		return err
	}
	if b.W <= 0 || b.H <= 0 || b.X >= c.box.X+c.box.W || b.Y >= c.box.Y+c.box.H || b.X+b.W <= c.box.X || b.Y+b.H <= c.box.Y {
		return nil
	}
	region := c.pixelBounds(b)
	if region.Empty() {
		return nil
	}
	space := g.ColorSpace
	if space == nil {
		space = parent
	}
	sharedInitial := !g.Isolated && !g.Knockout
	if !g.Knockout && g.Alpha == 1 && g.SoftMask == nil && codecpdf.NormalBlend(g.BlendMode) && (!g.Isolated || compositeNodesDirectOver(node.children)) {
		return c.draw32(node.children, pixels, space)
	}
	subW, subH := region.Dx(), region.Dy()
	if subW < c.width || subH < c.height {
		step := 25.4 / c.importer.rasterDPI
		sub := *c
		sub.box = Box{X: c.box.X + float64(region.Min.X)*step, Y: c.box.Y + float64(region.Min.Y)*step, W: float64(subW) * step, H: float64(subH) * step}
		sub.width, sub.height = subW, subH
		sub.masks = nil
		sub.masks32 = nil
		if len(c.masks32) > 0 {
			sub.parentMasks32 = c.masks32
			sub.parentMaskStride = c.width
			sub.parentMaskOffset = region.Min
		} else if len(c.parentMasks32) > 0 {
			sub.parentMasks32 = c.parentMasks32
			sub.parentMaskStride = c.parentMaskStride
			sub.parentMaskOffset = c.parentMaskOffset.Add(region.Min)
		} else {
			sub.parentMasks32 = nil
			sub.parentMaskStride = 0
			sub.parentMaskOffset = image.Point{}
		}
		sub.clipMasks = nil
		sub.gradients, sub.meshes = nil, nil
		subPixels := c.acquirePixels32(subW * subH)
		defer c.releasePixels32(subPixels)
		for y := range subH {
			srcOff := (region.Min.Y+y)*c.width + region.Min.X
			dstOff := y * subW
			copy(subPixels[dstOff:dstOff+subW], pixels[srcOff:srcOff+subW])
		}
		err := sub.drawGroupRegion32(node, subPixels, space, sharedInitial, image.Rect(0, 0, subW, subH))
		sub.releaseMasks()
		if err != nil {
			return err
		}
		for y := range subH {
			dstOff := (region.Min.Y+y)*c.width + region.Min.X
			srcOff := y * subW
			copy(pixels[dstOff:dstOff+subW], subPixels[srcOff:srcOff+subW])
		}
		return nil
	}
	return c.drawGroupRegion32(node, pixels, space, sharedInitial, region)
}

// drawGroupRegion32 在单精度紧致区域内执行透明组隔离、挖空与背景移除合成
// 入参: node 透明组, pixels 父区域像素, space 混合空间, sharedInitial 是否共享背景, region 覆盖区域
// 返回: error 颜色或合成错误
func (c *pdfCompositor) drawGroupRegion32(node pdfCompositeNode, pixels []codecpdf.CompositePixel32, space *pdfgo.ColorSpace, sharedInitial bool, region image.Rectangle) error {
	g := node.group
	var initial []codecpdf.CompositePixel32
	if sharedInitial {
		initial = pixels
	} else if !g.Isolated || g.Knockout {
		initial = c.acquirePixels32(len(pixels))
		defer c.releasePixels32(initial)
	}
	result := c.acquirePixels32(len(pixels))
	defer c.releasePixels32(result)
	if g.Isolated {
		if initial != nil {
			clear(initial)
		}
		clear(result)
	} else {
		background := initial
		if sharedInitial {
			background = result
		}
		for y := region.Min.Y; y < region.Max.Y; y++ {
			rowStart, rowEnd := y*c.width+region.Min.X, y*c.width+region.Max.X
			for i := rowStart; i < rowEnd; i++ {
				p := &pixels[i]
				if p.Alpha == 0 {
					background[i] = codecpdf.CompositePixel32{}
					continue
				}
				background[i] = codecpdf.CompositePixel32{R: p.R, G: p.G, B: p.B, Alpha: p.Alpha}
			}
		}
		if !sharedInitial {
			for y := region.Min.Y; y < region.Max.Y; y++ {
				rowStart, rowEnd := y*c.width+region.Min.X, y*c.width+region.Max.X
				copy(result[rowStart:rowEnd], initial[rowStart:rowEnd])
			}
		}
	}
	local := *c
	if g.Knockout {
		if err := local.drawKnockout32(node.children, initial, result, space); err != nil {
			return err
		}
	} else {
		if err := local.draw32(node.children, result, space); err != nil {
			return err
		}
	}
	c.gradients, c.meshes, c.clipMasks, c.masks, c.masks32 = local.gradients, local.meshes, local.clipMasks, local.masks, local.masks32
	mask, err := c.mask32(g.SoftMask, space)
	if err != nil {
		return err
	}
	return codecpdf.CompositeGroupRegion32Full(c.importer.ctx, pixels, initial, result, c.width, region, space, float32(g.Alpha), mask, g.BlendMode, g.AlphaIsShape)
}

// drawKnockout32 在单精度路径下执行挖空透明组逐对象替换合成
// 入参: nodes 子节点列表, initial 组初始背景, pixels 当前累积结果, space 混合空间
// 返回: error 绘制或取消错误
func (c *pdfCompositor) drawKnockout32(nodes []pdfCompositeNode, initial, pixels []codecpdf.CompositePixel32, space *pdfgo.ColorSpace) error {
	if err := c.importer.ctx.Err(); err != nil {
		return err
	}
	var candidate []codecpdf.CompositePixel32
	local := *c
	ensureCandidate := func() {
		if candidate == nil {
			candidate = c.acquirePixels32(len(initial))
			copy(candidate, initial)
		}
	}
	defer func() {
		if candidate != nil {
			c.releasePixels32(candidate)
		}
	}()
	for _, node := range nodes {
		if node.group == nil {
			style, fill, stroke := node.stylePtr()
			if fill != stroke {
				box, err := c.markBounds(node)
				if err != nil {
					return err
				}
				if c.pixelBounds(box).Empty() {
					continue
				}
				paint := style.Fill
				if stroke {
					paint = style.Stroke
				}
				mask, err := c.mask32(style.SoftMask, space)
				if err != nil {
					return err
				}
				if err := c.drawPaint32(node, stroke, paint, style.BlendMode, mask, initial, pixels, space); err != nil {
					return err
				}
				continue
			}
		}
		var box Box
		var err error
		if node.group != nil {
			box, err = c.groupBounds(node)
		} else {
			box, err = c.markBounds(node)
		}
		if err != nil {
			return err
		}
		region := c.pixelBounds(box)
		if region.Empty() {
			continue
		}
		ensureCandidate()
		if err := local.draw32([]pdfCompositeNode{node}, candidate, space); err != nil {
			return err
		}
		isGroup := node.group != nil
		for y := region.Min.Y; y < region.Max.Y; y++ {
			if y&15 == 0 {
				if err := c.importer.ctx.Err(); err != nil {
					return err
				}
			}
			rowStart, rowEnd := y*c.width+region.Min.X, y*c.width+region.Max.X
			for i := rowStart; i < rowEnd; i++ {
				cp := &candidate[i]
				if !isGroup && cp.Shape == 0 {
					continue
				}
				ip := &initial[i]
				if isGroup && cp.Shape == 0 && cp.Alpha == ip.Alpha && cp.Effect == ip.Effect && cp.R == ip.R && cp.G == ip.G && cp.B == ip.B {
					continue
				}
				src := *cp
				init := *ip
				*cp = init
				if src.Shape != 0 {
					codecpdf.CompositeKnockout32(&pixels[i], init, src)
				}
			}
		}
	}
	if candidate != nil {
		c.gradients, c.meshes, c.clipMasks, c.masks, c.masks32 = local.gradients, local.meshes, local.clipMasks, local.masks, local.masks32
	}
	return nil
}
