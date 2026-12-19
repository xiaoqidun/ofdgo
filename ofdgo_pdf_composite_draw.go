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

// 轴对齐图像扫描线32.32定点数步进精度常量
const (
	pdfImgFracBits   = 32
	pdfImgFracScale  = float64(int64(1) << pdfImgFracBits)
	pdfImgInvFracF32 = float32(1.0 / float64(int64(1)<<pdfImgFracBits))
)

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
	grayLUT     *[256][3]float32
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
	style, fill, stroke := node.stylePtr()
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

// compositePaintOverNormal64 内联常规Normal混合公式，超范围分量安全回退标准合成器以保持逐位等价
// 入参: tp 背景及输出像素, values 源分量, alpha 源不透明度, comps 空间通道数, space 混合空间, mode 混合模式
// 返回: error 混合错误
func compositePaintOverNormal64(tp *pdfCompositePixel, values [4]float64, alpha float64, comps int, space *pdfgo.ColorSpace, mode pdfgo.Name) error {
	if alpha == 0 {
		return nil
	}
	ba := tp.Alpha
	if alpha > 0 && alpha <= 1 && ba >= 0 && ba <= 1 {
		if ba == 0 || alpha == 1 {
			switch comps {
			case 3:
				tp.Values[0], tp.Values[1], tp.Values[2] = values[0], values[1], values[2]
			case 4:
				tp.Values = values
			case 1:
				tp.Values[0] = values[0]
			default:
				for i := range comps {
					tp.Values[i] = values[i]
				}
			}
			tp.Alpha = alpha
			tp.Effect = alpha + tp.Effect*(1-alpha)
			return nil
		}
		valid := true
		for i := range comps {
			bv := tp.Values[i]
			if !(bv >= 0 && bv <= 1) {
				valid = false
				break
			}
		}
		if valid {
			invA := 1 - alpha
			combined := alpha + ba*invA
			wB := ba * invA / combined
			wS := alpha / combined
			for i := range comps {
				v := tp.Values[i]*wB + values[i]*wS
				if v < 0 {
					v = 0
				} else if v > 1 {
					v = 1
				}
				tp.Values[i] = v
			}
			if combined > 1 {
				combined = 1
			}
			tp.Alpha = combined
			effect := alpha + tp.Effect*invA
			if effect > 1 {
				effect = 1
			}
			tp.Effect = effect
			return nil
		}
	}
	return codecpdf.CompositePaintOver(tp, values, alpha, space, mode, false, nil)
}

// drawImageFast64 在64位合成缓冲上对轴对齐无插值8位同空间图像执行32.32定点步进与内联Normal合成
// 入参: imgSampler 就绪图像采样器, coverage 可选覆盖图像, covRect 覆盖范围, fullCov 是否满覆盖, step 像素毫米步长, pa 画刷不透明度, mask 可选软蒙版, pixels 目标像素缓冲, space 混合空间, mode 混合模式, node 所属图像节点
// 返回: bool 是否命中快速路径, error 混合或取消错误
func (c *pdfCompositor) drawImageFast64(imgSampler *pdfCompositeImageSampler, coverage image.Image, covRect image.Rectangle, fullCov bool, step, pa float64, mask []float64, pixels []pdfCompositePixel, space *pdfgo.ColorSpace, mode pdfgo.Name, node pdfCompositeNode) (bool, error) {
	comps := space.Components()
	if comps <= 0 || comps > 4 {
		return false, nil
	}
	dx, dy := imgSampler.dx, imgSampler.dy
	fastPix, fastStride := imgSampler.fastPix, imgSampler.fastStride
	elemBytes := 1
	switch imgSampler.fastKind {
	case pdfImageSampleRGBA8, pdfImageSampleCMYK8:
		elemBytes = 4
	case pdfImageSampleGray8:
		elemBytes = 1
	default:
		return false, nil
	}
	if dx <= 0 || dy <= 0 || len(fastPix) == 0 || fastStride < dx*elemBytes || len(fastPix) < (dy-1)*fastStride+dx*elemBytes {
		return false, nil
	}
	m := imgSampler.inverse.Mul(c.inverse)
	fdx, fdy := imgSampler.fdx, imgSampler.fdy
	dpy := -m[1] * step * fdy
	if dpy != 0 {
		return false, nil
	}
	dpx := m[0] * step * fdx
	marginX := max(1e-9, fdx*1e-12)
	marginY := max(1e-9, fdy*1e-12)
	loX, hiX := marginX, fdx-marginX
	loY, hiY := marginY, fdy-marginY
	grayToRGB := imgSampler.fastKind == pdfImageSampleGray8 && space != nil && space.Model == "DeviceRGB"
	originRecorded := c.origins == nil
	region := covRect
	covW := covRect.Dx()
	n := region.Dx()
	opaqueDirect := fullCov && mask == nil && pa == 1
	var stepFixed int64
	fixedOK := dx <= 1<<24 && n > 0 && n <= 1<<24 && math.Abs(dpx) < 1e7
	if fixedOK {
		stepFixed = int64(math.Round(dpx * pdfImgFracScale))
	}
	for y := region.Min.Y; y < region.Max.Y; y++ {
		if y&15 == 0 {
			if err := c.importer.ctx.Err(); err != nil {
				return true, err
			}
		}
		pageX := c.box.X + (float64(region.Min.X)+.5)*step
		pageY := c.box.Y + (float64(y)+.5)*step
		uv0 := m.Apply(pdfgo.Point{X: pageX, Y: pageY})
		py := (1 - uv0.Y) * fdy
		if py < 0 || py > fdy {
			continue
		}
		iy := int(math.Floor(py))
		if py < loY || py > hiY {
			if iy < 0 {
				iy = 0
			} else if iy >= dy {
				iy = dy - 1
			}
		}
		srcRowOff := iy * fastStride
		px0 := uv0.X * fdx
		pxEnd := px0 + dpx*float64(n-1)
		rowInside := fixedOK && px0 >= loX && px0 <= hiX && pxEnd >= loX && pxEnd <= hiX
		var pxFixed int64
		if rowInside {
			pxFixed = int64(math.Floor(px0 * pdfImgFracScale))
			pxEndFixed := pxFixed + stepFixed*int64(n-1)
			rowInside = pxFixed >= 0 && pxEndFixed >= 0 && int(pxFixed>>pdfImgFracBits) < dx && int(pxEndFixed>>pdfImgFracBits) < dx
		}
		var covRow []byte
		if !fullCov {
			covRow = codecpdf.CoverageRow(coverage, y-covRect.Min.Y, 0, covW)
		}
		rowBase := y * c.width
		if rowInside {
			if opaqueDirect {
				if !originRecorded && n > 0 {
					c.recordNodeOrigin(node)
					originRecorded = true
				}
				dstRow := pixels[rowBase+region.Min.X : rowBase+region.Max.X]
				switch imgSampler.fastKind {
				case pdfImageSampleRGBA8:
					for k := range n {
						ix := int(pxFixed >> pdfImgFracBits)
						pxFixed += stepFixed
						off := srcRowOff + ix*4
						p0, p1, p2 := fastPix[off], fastPix[off+1], fastPix[off+2]
						dstRow[k] = pdfCompositePixel{Values: [4]float64{pdfInv255LUT64[p0], pdfInv255LUT64[p1], pdfInv255LUT64[p2], 0}, Alpha: 1, Effect: 1, Shape: 1}
					}
				case pdfImageSampleCMYK8:
					for k := range n {
						ix := int(pxFixed >> pdfImgFracBits)
						pxFixed += stepFixed
						off := srcRowOff + ix*4
						p0, p1, p2, p3 := fastPix[off], fastPix[off+1], fastPix[off+2], fastPix[off+3]
						dstRow[k] = pdfCompositePixel{Values: [4]float64{pdfInv255LUT64[p0], pdfInv255LUT64[p1], pdfInv255LUT64[p2], pdfInv255LUT64[p3]}, Alpha: 1, Effect: 1, Shape: 1}
					}
				case pdfImageSampleGray8:
					for k := range n {
						ix := int(pxFixed >> pdfImgFracBits)
						pxFixed += stepFixed
						g := pdfInv255LUT64[fastPix[srcRowOff+ix]]
						if grayToRGB {
							dstRow[k] = pdfCompositePixel{Values: [4]float64{g, g, g, 0}, Alpha: 1, Effect: 1, Shape: 1}
						} else {
							dstRow[k] = pdfCompositePixel{Values: [4]float64{g, 0, 0, 0}, Alpha: 1, Effect: 1, Shape: 1}
						}
					}
				}
				continue
			}
			for k := range n {
				ix := int(pxFixed >> pdfImgFracBits)
				pxFixed += stepFixed
				var shape float64
				if fullCov {
					shape = 1
				} else {
					aByte := covRow[4*k+3]
					if aByte == 0 {
						continue
					}
					shape = pdfInv255LUT64[aByte]
				}
				index := rowBase + region.Min.X + k
				opacity := pa
				if mask != nil {
					opacity *= mask[index]
				}
				var values [4]float64
				switch imgSampler.fastKind {
				case pdfImageSampleRGBA8:
					off := srcRowOff + ix*4
					values = [4]float64{pdfInv255LUT64[fastPix[off]], pdfInv255LUT64[fastPix[off+1]], pdfInv255LUT64[fastPix[off+2]], 0}
				case pdfImageSampleCMYK8:
					off := srcRowOff + ix*4
					values = [4]float64{pdfInv255LUT64[fastPix[off]], pdfInv255LUT64[fastPix[off+1]], pdfInv255LUT64[fastPix[off+2]], pdfInv255LUT64[fastPix[off+3]]}
				case pdfImageSampleGray8:
					g := pdfInv255LUT64[fastPix[srcRowOff+ix]]
					if grayToRGB {
						values = [4]float64{g, g, g, 0}
					} else {
						values = [4]float64{g, 0, 0, 0}
					}
				}
				if !originRecorded {
					c.recordNodeOrigin(node)
					originRecorded = true
				}
				tp := &pixels[index]
				alpha := shape * opacity
				if err := compositePaintOverNormal64(tp, values, alpha, comps, space, mode); err != nil {
					return true, err
				}
				tp.Shape = shape + tp.Shape*(1-shape)
				if tp.Effect > tp.Shape {
					tp.Effect = tp.Shape
				}
			}
			continue
		}
		px := px0
		for k := range n {
			curPx := px
			px += dpx
			if curPx < 0 || curPx > fdx {
				continue
			}
			var shape float64
			if fullCov {
				shape = 1
			} else {
				aByte := covRow[4*k+3]
				if aByte == 0 {
					continue
				}
				shape = pdfInv255LUT64[aByte]
			}
			ix := int(math.Floor(curPx))
			if ix < 0 {
				ix = 0
			} else if ix >= dx {
				ix = dx - 1
			}
			index := rowBase + region.Min.X + k
			opacity := pa
			if mask != nil {
				opacity *= mask[index]
			}
			var values [4]float64
			switch imgSampler.fastKind {
			case pdfImageSampleRGBA8:
				off := srcRowOff + ix*4
				values = [4]float64{pdfInv255LUT64[fastPix[off]], pdfInv255LUT64[fastPix[off+1]], pdfInv255LUT64[fastPix[off+2]], 0}
			case pdfImageSampleCMYK8:
				off := srcRowOff + ix*4
				values = [4]float64{pdfInv255LUT64[fastPix[off]], pdfInv255LUT64[fastPix[off+1]], pdfInv255LUT64[fastPix[off+2]], pdfInv255LUT64[fastPix[off+3]]}
			case pdfImageSampleGray8:
				g := pdfInv255LUT64[fastPix[srcRowOff+ix]]
				if grayToRGB {
					values = [4]float64{g, g, g, 0}
				} else {
					values = [4]float64{g, 0, 0, 0}
				}
			}
			if !originRecorded {
				c.recordNodeOrigin(node)
				originRecorded = true
			}
			tp := &pixels[index]
			alpha := shape * opacity
			if err := compositePaintOverNormal64(tp, values, alpha, comps, space, mode); err != nil {
				return true, err
			}
			tp.Shape = shape + tp.Shape*(1-shape)
			if tp.Effect > tp.Shape {
				tp.Effect = tp.Shape
			}
		}
	}
	return true, nil
}

// drawPaint 结合几何覆盖与源颜色绘制一个填充或描边
// 入参: node 图元, outline 描边标志, paint 画刷, mode 混合模式, overprint 叠印标志, mask 蒙版, initial 挖空初始背景, initialChannels 初始通道, pixels 输出, space 混合空间
// 返回: error 几何或颜色错误
func (c *pdfCompositor) drawPaint(node pdfCompositeNode, outline bool, paint pdfgo.Paint, mode pdfgo.Name, overprint bool, mask []float64, initial []pdfCompositePixel, initialChannels []uint8, pixels []pdfCompositePixel, space *pdfgo.ColorSpace) error {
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
	var samplerVal pdfCompositeColorSampler
	if g := paint.Axial; (node.image == nil || node.image.Image.ImageMask) && shading == nil && g != nil && g.Bounds == nil && g.Background == nil {
		samplerVal = pdfCompositeColorSampler{paint: paint, space: space, intent: style.RenderingIntent, conversion: style.ColorConversion, colorants: colorants, scratch: c.scratch}
		sampler = &samplerVal
	}
	if g := paint.Radial; (node.image == nil || node.image.Image.ImageMask) && shading == nil && g != nil && g.Bounds == nil && g.Background == nil {
		samplerVal = pdfCompositeColorSampler{paint: paint, space: space, intent: style.RenderingIntent, conversion: style.ColorConversion, colorants: colorants, scratch: c.scratch}
		sampler = &samplerVal
	}
	region := covRect
	if sampler != nil && node.image == nil && !region.Empty() && c.inverse[1] == 0 && c.inverse[2] == 0 {
		first := c.inverse.Apply(pdfgo.Point{X: c.box.X + (float64(region.Min.X)+.5)*step, Y: c.box.Y + (float64(region.Min.Y)+.5)*step})
		last := c.inverse.Apply(pdfgo.Point{X: c.box.X + (float64(region.Max.X)-.5)*step, Y: c.box.Y + (float64(region.Max.Y)-.5)*step})
		if sampler.constant(first, last) {
			uniform, uniformPoint = true, first
		}
	}
	if uniform && initial == nil && c.channels == nil && c.transfers == nil && !compatible && marked == nil && !style.AlphaIsShape && codecpdf.NormalBlend(mode) && paint.Alpha > 0 && paint.Alpha <= 1 {
		if sampler != nil {
			uniformValues, _, err = sampler.color(uniformPoint)
		} else if nativePaint != nil {
			uniformValues = nativePaint.Values
		} else {
			uniformValues, _, err = codecpdf.CompositeColor(paint, pdfgo.Point{}, space, style.RenderingIntent, style.ColorConversion)
		}
		if err != nil {
			return err
		}
		comps := space.Components()
		srcInUnit := comps > 0 && comps <= 4
		for i := 0; srcInUnit && i < comps; i++ {
			if !(uniformValues[i] >= 0 && uniformValues[i] <= 1) {
				srcInUnit = false
			}
		}
		if srcInUnit {
			pa := paint.Alpha
			originRecorded := c.origins == nil
			covW := covRect.Dx()
			if fullCov && mask == nil && pa == 1 {
				if !originRecorded && !region.Empty() {
					c.recordNodeOrigin(node)
				}
				solidPix := pdfCompositePixel{Values: uniformValues, Alpha: 1, Effect: 1, Shape: 1}
				for y := region.Min.Y; y < region.Max.Y; y++ {
					if y&15 == 0 {
						if err := c.importer.ctx.Err(); err != nil {
							return err
						}
					}
					row := pixels[y*c.width+region.Min.X : y*c.width+region.Max.X]
					for i := range row {
						row[i] = solidPix
					}
				}
				return nil
			}
			solidPix := pdfCompositePixel{Values: uniformValues, Alpha: 1, Effect: 1, Shape: 1}
			for y := region.Min.Y; y < region.Max.Y; y++ {
				if y&15 == 0 {
					if err := c.importer.ctx.Err(); err != nil {
						return err
					}
				}
				cy := y - covRect.Min.Y
				var row []byte
				if !fullCov {
					row = codecpdf.CoverageRow(coverage, cy, 0, covW)
				}
				rowBase := y * c.width
				for x := region.Min.X; x < region.Max.X; x++ {
					var shape float64
					if fullCov {
						shape = 1
					} else if row != nil {
						aByte := row[4*(x-covRect.Min.X)+3]
						if aByte == 0 {
							continue
						}
						if aByte == 255 && mask == nil && pa == 1 {
							if !originRecorded {
								c.recordNodeOrigin(node)
								originRecorded = true
							}
							pixels[rowBase+x] = solidPix
							continue
						}
						shape = pdfInv255LUT64[aByte]
					} else {
						a := baseimage.AlphaAt(coverage, x-covRect.Min.X, cy)
						if a == 0 {
							continue
						}
						shape = float64(a) / 65535
					}
					if !originRecorded {
						c.recordNodeOrigin(node)
						originRecorded = true
					}
					index := rowBase + x
					opacity := pa
					if mask != nil {
						opacity *= mask[index]
					}
					tp := &pixels[index]
					if err := compositePaintOverNormal64(tp, uniformValues, shape*opacity, comps, space, mode); err != nil {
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
		uniformReady = true
	}
	var imgSampler *pdfCompositeImageSampler
	if node.image != nil && !region.Empty() {
		imgSampler, err = c.prepareImageSampler(node.image, space)
		if err != nil {
			return err
		}
		_, isRGBACov := coverage.(*image.RGBA)
		if (fullCov || isRGBACov) && !imgSampler.imageMask && imgSampler.sameSpace && !imgSampler.interpolate && initial == nil && c.channels == nil && c.transfers == nil && !compatible && marked == nil && !style.AlphaIsShape && shading == nil && sampler == nil && pattern == nil && nativePaint == nil && !imageShape && !c.shadingSource && codecpdf.NormalBlend(mode) && paint.Alpha > 0 && paint.Alpha <= 1 {
			if handled, fastErr := c.drawImageFast64(imgSampler, coverage, covRect, fullCov, step, paint.Alpha, mask, pixels, space, mode, node); handled || fastErr != nil {
				return fastErr
			}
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
		if y&15 == 0 {
			if err := c.importer.ctx.Err(); err != nil {
				return err
			}
		}
		cy := y - covRect.Min.Y
		var row []byte
		if !fullCov {
			row = codecpdf.CoverageRow(coverage, cy, 0, covW)
		}
		pagePt := c.inverse.Apply(pdfgo.Point{X: c.box.X + (float64(region.Min.X)+.5)*step, Y: c.box.Y + (float64(y)+.5)*step})
		for x := region.Min.X; x < region.Max.X; x++ {
			curPt := pagePt
			pagePt.X += pageDx
			pagePt.Y += pageDy
			cx := x - covRect.Min.X
			var shape float64
			if fullCov {
				shape = 1
			} else if row != nil {
				aByte := row[4*cx+3]
				if aByte == 0 {
					continue
				}
				shape = pdfInv255LUT64[aByte]
			} else {
				a := baseimage.AlphaAt(coverage, cx, cy)
				if a == 0 {
					continue
				}
				shape = float64(a) / 65535
			}
			index := y*c.width + x
			opacity := paint.Alpha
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
			batchCap := min(len(pixels), 1024)
			var batchSrc, batchDst []float64
			var batchIdx []int
			if c.scratch != nil {
				if cap(c.scratch.batchSrc) < batchCap*srcC {
					c.scratch.batchSrc = make([]float64, 0, batchCap*srcC)
				}
				if cap(c.scratch.batchDst) < batchCap*dstC {
					c.scratch.batchDst = make([]float64, 0, batchCap*dstC)
				}
				if cap(c.scratch.batchIdx) < batchCap {
					c.scratch.batchIdx = make([]int, 0, batchCap)
				}
				batchSrc = c.scratch.batchSrc[:0]
				batchDst = c.scratch.batchDst[:0]
				batchIdx = c.scratch.batchIdx[:0]
			} else {
				batchSrc = make([]float64, 0, batchCap*srcC)
				batchDst = make([]float64, 0, batchCap*dstC)
				batchIdx = make([]int, 0, batchCap)
			}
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
			var prevIn, prevOut, convIn [4]float64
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
						convIn = values
						converted, err := converter.Convert(convIn[:components])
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
			style, fill, stroke := node.stylePtr()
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

// mask32OutsideVal 计算软蒙版在当前块全外部覆盖时的精确常量透明度
// 入参: mask 软蒙版, space 蒙版混合空间
// 返回: float32 常量蒙版值, error 亮度或传递函数错误
func mask32OutsideVal(mask *pdfgo.SoftMask, space *pdfgo.ColorSpace) (float32, error) {
	if mask.Subtype == "Luminosity" {
		comp := 3
		if space != nil {
			comp = space.Components()
		}
		var bg [4]float64
		copy(bg[:comp], mask.Backdrop)
		lum, err := space.Luminosity(bg[:comp], "RelativeColorimetric")
		if err != nil {
			return 0, err
		}
		v, err := mask.Transfer(lum)
		if err != nil {
			return 0, err
		}
		return float32(v), nil
	}
	v, err := mask.Transfer(0)
	if err != nil {
		return 0, err
	}
	return float32(v), nil
}

// mask32AllOutside 判断软蒙版节点列表是否与当前合成块完全不相交，同时支持Alpha与Luminosity软蒙版
// 入参: nodes 软蒙版节点列表
// 返回: bool 是否完全位于当前块外部
func (c *pdfCompositor) mask32AllOutside(nodes []pdfCompositeNode) bool {
	if len(nodes) == 0 {
		return true
	}
	if c.box.W <= 0 || c.box.H <= 0 {
		return false
	}
	step := 0.0
	if c.importer != nil && c.importer.rasterDPI > 0 {
		step = 25.4 / c.importer.rasterDPI
	}
	if len(nodes) == 1 && nodes[0].group != nil {
		g := nodes[0].group
		if g.Matrix != (pdfgo.Matrix{}) {
			if gInv, invOK := g.Matrix.Inverse(); invOK {
				maskBounds := g.Bounds
				toForm := gInv.Mul(c.inverse)
				corners := [4]pdfgo.Point{
					toForm.Apply(pdfgo.Point{X: c.box.X - step, Y: c.box.Y - step}),
					toForm.Apply(pdfgo.Point{X: c.box.X + c.box.W + step, Y: c.box.Y - step}),
					toForm.Apply(pdfgo.Point{X: c.box.X + c.box.W + step, Y: c.box.Y + c.box.H + step}),
					toForm.Apply(pdfgo.Point{X: c.box.X - step, Y: c.box.Y + c.box.H + step}),
				}
				minX, minY := corners[0].X, corners[0].Y
				maxX, maxY := corners[0].X, corners[0].Y
				for _, pt := range corners[1:] {
					minX, minY = math.Min(minX, pt.X), math.Min(minY, pt.Y)
					maxX, maxY = math.Max(maxX, pt.X), math.Max(maxY, pt.Y)
				}
				if maxX < maskBounds.XMin || minX > maskBounds.XMax || maxY < maskBounds.YMin || minY > maskBounds.YMax {
					return true
				}
			}
		}
		if c.cache != nil {
			if b, found := c.cache.groups[nodes[0].groupCacheKey()]; found {
				return b.W <= 0 || b.H <= 0 || b.X >= c.box.X+c.box.W+step || b.Y >= c.box.Y+c.box.H+step || b.X+b.W <= c.box.X-step || b.Y+b.H <= c.box.Y-step
			}
			if !c.parallel {
				if b, err := c.groupBounds(nodes[0]); err == nil {
					return b.W <= 0 || b.H <= 0 || b.X >= c.box.X+c.box.W+step || b.Y >= c.box.Y+c.box.H+step || b.X+b.W <= c.box.X-step || b.Y+b.H <= c.box.Y-step
				}
			}
		}
		return false
	}
	if !c.parallel && c.cache != nil && len(nodes) <= 8 {
		for i := range nodes {
			var b Box
			var err error
			if nodes[i].group != nil {
				b, err = c.groupBounds(nodes[i])
			} else {
				b, err = c.markBounds(nodes[i])
			}
			if err != nil {
				return false
			}
			if b.W > 0 && b.H > 0 && b.X < c.box.X+c.box.W+step && b.Y < c.box.Y+c.box.H+step && b.X+b.W > c.box.X-step && b.Y+b.H > c.box.Y-step {
				return false
			}
		}
		return true
	}
	return false
}

// storeMask32Const 缓存并返回当前合成器的常量单精度软蒙版结果
// 入参: mask 软蒙版指针, val 常量值
// 返回: []float32 nil, float32 常量值, bool true, error nil
func (c *pdfCompositor) storeMask32Const(mask *pdfgo.SoftMask, val float32) ([]float32, float32, bool, error) {
	if c.masks32State == nil {
		c.masks32State = map[*pdfgo.SoftMask]pdfMask32Entry{}
	}
	c.masks32State[mask] = pdfMask32Entry{constVal: val, isConst: true}
	return nil, val, true, nil
}

// storeMask32Data 校验蒙版切片是否退化为常量并缓存至当前合成器，常量时立即释放切片
// 入参: mask 软蒙版指针, result 单精度蒙版切片
// 返回: []float32 蒙版切片或nil, float32 常量值, bool 是否常量, error nil
func (c *pdfCompositor) storeMask32Data(mask *pdfgo.SoftMask, result []float32) ([]float32, float32, bool, error) {
	if len(result) == 0 {
		return c.storeMask32Const(mask, 0)
	}
	first := result[0]
	allSame := true
	for i := 1; i < len(result); i++ {
		if result[i] != first {
			allSame = false
			break
		}
	}
	if allSame {
		c.releaseMasks32(result)
		return c.storeMask32Const(mask, first)
	}
	if c.masks32State == nil {
		c.masks32State = map[*pdfgo.SoftMask]pdfMask32Entry{}
	}
	c.masks32State[mask] = pdfMask32Entry{data: result}
	return result, 0, false, nil
}

// fillMask32Outside 将蒙版结果中位于dirty矩形之外的像素批量填充为常量oobVal
// 入参: result 蒙版切片, width 行宽, height 行高, dirty 脏矩形, oobVal 外部常量值
func fillMask32Outside(result []float32, width, height int, dirty image.Rectangle, oobVal float32) {
	fillSpan := func(dst []float32) {
		if oobVal == 0 {
			clear(dst)
			return
		}
		for i := range dst {
			dst[i] = oobVal
		}
	}
	if dirty.Min.Y > 0 {
		fillSpan(result[:dirty.Min.Y*width])
	}
	if dirty.Max.Y < height {
		fillSpan(result[dirty.Max.Y*width:])
	}
	if dirty.Min.X > 0 || dirty.Max.X < width {
		for y := dirty.Min.Y; y < dirty.Max.Y; y++ {
			row := result[y*width : (y+1)*width]
			if dirty.Min.X > 0 {
				fillSpan(row[:dirty.Min.X])
			}
			if dirty.Max.X < width {
				fillSpan(row[dirty.Max.X:])
			}
		}
	}
}

// mask32Tri 计算三态单精度软蒙版，支持Alpha与Luminosity全外部跳过、16B预乘绘制、Dirty矩形裁剪与常量折叠
// 入参: mask 蒙版或空值, inherited 未指定蒙版空间时继承的空间
// 返回: []float32 单精度蒙版切片或nil, float32 常量蒙版值, bool 是否常量, error 蒙版错误
func (c *pdfCompositor) mask32Tri(mask *pdfgo.SoftMask, inherited *pdfgo.ColorSpace) ([]float32, float32, bool, error) {
	if err := c.importer.ctx.Err(); err != nil {
		return nil, 0, false, err
	}
	if mask == nil {
		return nil, 1, true, nil
	}
	if cached, ok := c.masks32State[mask]; ok {
		return cached.data, cached.constVal, cached.isConst, nil
	}
	count := c.width * c.height
	if parentEntry, ok := c.parentMasks32State[mask]; ok {
		if parentEntry.isConst {
			return nil, parentEntry.constVal, true, nil
		}
		parentMask := parentEntry.data
		if c.parentMaskOffset == (image.Point{}) && c.parentMaskStride == c.width && len(parentMask) == count {
			return parentMask, 0, false, nil
		}
		if c.parentMaskOffset.X >= 0 && c.parentMaskOffset.Y >= 0 && c.parentMaskOffset.X+c.width <= c.parentMaskStride && (c.parentMaskOffset.Y+c.height)*c.parentMaskStride <= len(parentMask) {
			result := c.acquireMasks32(count)
			first := parentMask[c.parentMaskOffset.Y*c.parentMaskStride+c.parentMaskOffset.X]
			allSame := true
			for y := range c.height {
				srcRow := parentMask[(c.parentMaskOffset.Y+y)*c.parentMaskStride+c.parentMaskOffset.X : (c.parentMaskOffset.Y+y)*c.parentMaskStride+c.parentMaskOffset.X+c.width]
				dstRow := result[y*c.width : (y+1)*c.width]
				copy(dstRow, srcRow)
				if allSame {
					for _, v := range srcRow {
						if v != first {
							allSame = false
							break
						}
					}
				}
			}
			if allSame {
				c.releaseMasks32(result)
				return c.storeMask32Const(mask, first)
			}
			if c.masks32State == nil {
				c.masks32State = map[*pdfgo.SoftMask]pdfMask32Entry{}
			}
			c.masks32State[mask] = pdfMask32Entry{data: result}
			return result, 0, false, nil
		}
	}
	nodes, ok := c.cache.masks[mask]
	var err error
	if !ok {
		nodes, err = c.importer.collectCompositeNodes(func(v pdfgo.Visitor) error { return mask.Walk(c.importer.ctx, v) }, false)
		if err != nil {
			return nil, 0, false, err
		}
		c.cache.masks[mask] = nodes
	}
	space := mask.ColorSpace
	if space == nil {
		space = inherited
	}
	if c.mask32AllOutside(nodes) {
		oob, oErr := mask32OutsideVal(mask, space)
		if oErr != nil {
			return nil, 0, false, oErr
		}
		return c.storeMask32Const(mask, oob)
	}
	if !compositeNodesSupportFast32(nodes, space) {
		m64, mErr := c.mask(mask, inherited)
		if mErr != nil {
			return nil, 0, false, mErr
		}
		if len(m64) == 0 {
			return c.storeMask32Const(mask, 0)
		}
		first := float32(m64[0])
		allSame := true
		for i := 1; i < len(m64); i++ {
			if float32(m64[i]) != first {
				allSame = false
				break
			}
		}
		if allSame {
			return c.storeMask32Const(mask, first)
		}
		result := c.acquireMasks32(len(m64))
		for i, v := range m64 {
			result[i] = float32(v)
		}
		if c.masks32State == nil {
			c.masks32State = map[*pdfgo.SoftMask]pdfMask32Entry{}
		}
		c.masks32State[mask] = pdfMask32Entry{data: result}
		return result, 0, false, nil
	}
	oobVal, oErr := mask32OutsideVal(mask, space)
	if oErr != nil {
		return nil, 0, false, oErr
	}
	var bgR, bgG, bgB float32
	if mask.Subtype == "Luminosity" {
		if len(mask.Backdrop) >= 3 {
			bgR, bgG, bgB = float32(mask.Backdrop[0]), float32(mask.Backdrop[1]), float32(mask.Backdrop[2])
		} else if len(mask.Backdrop) >= 1 {
			v := float32(mask.Backdrop[0])
			bgR, bgG, bgB = v, v, v
		}
	}
	local := *c
	local.transfers = nil
	local.channels = nil
	local.softMask = true
	local.masks = nil
	local.masks32 = nil
	local.parentMasks32 = nil
	local.masks32State = nil
	local.parentMasks32State = nil
	local.parentMaskStride = 0
	local.parentMaskOffset = image.Point{}
	local.dirty = image.Rectangle{}
	local.inKnockout = false
	use16 := compositeNodesSupportRGBA32F(nodes, space)
	var pix16 []codecpdf.RGBA32F
	var pix24 []codecpdf.CompositePixel32P
	if use16 {
		pix16 = c.acquireRGBA32F(count)
		defer c.releaseRGBA32F(pix16)
		if mask.Subtype == "Luminosity" {
			bg := codecpdf.RGBA32F{R: bgR, G: bgG, B: bgB, A: 1}
			if count > 0 {
				pix16[0] = bg
				for filled := 1; filled < count; filled *= 2 {
					copy(pix16[filled:], pix16[:filled])
				}
			}
		} else {
			clear(pix16)
		}
		err = local.drawRGBA32F(nodes, pix16, space)
	} else {
		pix24 = c.acquirePixels32P(count)
		defer c.releasePixels32P(pix24)
		if mask.Subtype == "Luminosity" {
			bg := codecpdf.CompositePixel32P{R: bgR, G: bgG, B: bgB, Alpha: 1}
			if count > 0 {
				pix24[0] = bg
				for filled := 1; filled < count; filled *= 2 {
					copy(pix24[filled:], pix24[:filled])
				}
			}
		} else {
			clear(pix24)
		}
		err = local.draw32P(nodes, pix24, space)
	}
	c.clipMasks = local.clipMasks
	local.releaseSoftMasks()
	if err != nil {
		return nil, 0, false, err
	}
	dirty := local.dirty.Intersect(image.Rect(0, 0, c.width, c.height))
	if dirty.Empty() {
		return c.storeMask32Const(mask, oobVal)
	}
	result := c.acquireMasks32(count)
	complete := false
	defer func() {
		if !complete {
			c.releaseMasks32(result)
		}
	}()
	fullDirty := dirty.Min.X == 0 && dirty.Min.Y == 0 && dirty.Max.X == c.width && dirty.Max.Y == c.height
	constVal := oobVal
	constSet := !fullDirty
	allSame := true
	finishMask := func() ([]float32, float32, bool, error) {
		if allSame {
			return c.storeMask32Const(mask, constVal)
		}
		if !fullDirty {
			fillMask32Outside(result, c.width, c.height, dirty, oobVal)
		}
		complete = true
		if c.masks32State == nil {
			c.masks32State = map[*pdfgo.SoftMask]pdfMask32Entry{}
		}
		c.masks32State[mask] = pdfMask32Entry{data: result}
		return result, 0, false, nil
	}
	if !mask.HasTransfer() {
		if mask.Subtype == "Alpha" {
			if use16 {
				for y := dirty.Min.Y; y < dirty.Max.Y; y++ {
					if y&15 == 0 {
						if err := c.importer.ctx.Err(); err != nil {
							return nil, 0, false, err
						}
					}
					rowOff := y * c.width
					for x := dirty.Min.X; x < dirty.Max.X; x++ {
						a := pix16[rowOff+x].A
						if a < 0 || a > 1 {
							v, tErr := mask.Transfer(float64(a))
							if tErr != nil {
								return nil, 0, false, tErr
							}
							a = float32(v)
						}
						result[rowOff+x] = a
						if !constSet {
							constVal, constSet = a, true
						} else if allSame && a != constVal {
							allSame = false
						}
					}
				}
			} else {
				for y := dirty.Min.Y; y < dirty.Max.Y; y++ {
					if y&15 == 0 {
						if err := c.importer.ctx.Err(); err != nil {
							return nil, 0, false, err
						}
					}
					rowOff := y * c.width
					for x := dirty.Min.X; x < dirty.Max.X; x++ {
						a := pix24[rowOff+x].Alpha
						if a < 0 || a > 1 {
							v, tErr := mask.Transfer(float64(a))
							if tErr != nil {
								return nil, 0, false, tErr
							}
							a = float32(v)
						}
						result[rowOff+x] = a
						if !constSet {
							constVal, constSet = a, true
						} else if allSame && a != constVal {
							allSame = false
						}
					}
				}
			}
			return finishMask()
		}
		if mask.Subtype == "Luminosity" && space != nil && !space.Calibrated() {
			if space.Model == "DeviceGray" {
				for y := dirty.Min.Y; y < dirty.Max.Y; y++ {
					if y&15 == 0 {
						if err := c.importer.ctx.Err(); err != nil {
							return nil, 0, false, err
						}
					}
					rowOff := y * c.width
					for x := dirty.Min.X; x < dirty.Max.X; x++ {
						var v0 float32
						if use16 {
							v0 = pix16[rowOff+x].R
						} else {
							p := &pix24[rowOff+x]
							v0 = p.R
							if p.Alpha > 0 && p.Alpha < 1 {
								v0 /= p.Alpha
							}
						}
						if v0 < 0 || v0 > 1 {
							v, lErr := space.Luminosity([]float64{float64(v0)}, "RelativeColorimetric")
							if lErr != nil {
								return nil, 0, false, lErr
							}
							t, tErr := mask.Transfer(v)
							if tErr != nil {
								return nil, 0, false, tErr
							}
							v0 = float32(t)
						}
						result[rowOff+x] = v0
						if !constSet {
							constVal, constSet = v0, true
						} else if allSame && v0 != constVal {
							allSame = false
						}
					}
				}
				return finishMask()
			}
			if space.Model == "DeviceRGB" {
				for y := dirty.Min.Y; y < dirty.Max.Y; y++ {
					if y&15 == 0 {
						if err := c.importer.ctx.Err(); err != nil {
							return nil, 0, false, err
						}
					}
					rowOff := y * c.width
					for x := dirty.Min.X; x < dirty.Max.X; x++ {
						var r, g, b float32
						if use16 {
							p := pix16[rowOff+x]
							r, g, b = p.R, p.G, p.B
						} else {
							p := &pix24[rowOff+x]
							r, g, b = p.R, p.G, p.B
							if p.Alpha > 0 && p.Alpha < 1 {
								invA := 1 / p.Alpha
								r, g, b = r*invA, g*invA, b*invA
							}
						}
						var v float32
						if r >= 0 && r <= 1 && g >= 0 && g <= 1 && b >= 0 && b <= 1 {
							v = float32(.3)*r + float32(.59)*g + float32(.11)*b
							if v < 0 {
								v = 0
							} else if v > 1 {
								v = 1
							}
						} else {
							lv, lErr := space.Luminosity([]float64{float64(r), float64(g), float64(b)}, "RelativeColorimetric")
							if lErr != nil {
								return nil, 0, false, lErr
							}
							t, tErr := mask.Transfer(lv)
							if tErr != nil {
								return nil, 0, false, tErr
							}
							v = float32(t)
						}
						result[rowOff+x] = v
						if !constSet {
							constVal, constSet = v, true
						} else if allSame && v != constVal {
							allSame = false
						}
					}
				}
				return finishMask()
			}
		}
	}
	if mask.Subtype == "Luminosity" {
		components := space.Components()
		var lumBuf [3]float64
		var table *[1024]pdfMaskLumEntry
		var gen uint32
		if c.scratch != nil {
			c.scratch.maskLumGen++
			if c.scratch.maskLumGen == 0 {
				clear(c.scratch.maskLumTable[:])
				c.scratch.maskLumGen = 1
			}
			table = &c.scratch.maskLumTable
			gen = c.scratch.maskLumGen
		}
		prevR, prevG, prevB, opacity := bgR, bgG, bgB, oobVal
		if use16 {
			for y := dirty.Min.Y; y < dirty.Max.Y; y++ {
				if y&15 == 0 {
					if err := c.importer.ctx.Err(); err != nil {
						return nil, 0, false, err
					}
				}
				rowOff := y * c.width
				srcRow := pix16[rowOff+dirty.Min.X : rowOff+dirty.Max.X]
				dstRow := result[rowOff+dirty.Min.X : rowOff+dirty.Max.X]
				for x, p := range srcRow {
					r, g, b := p.R, p.G, p.B
					var out float32
					if r == prevR && g == prevG && b == prevB {
						out = opacity
					} else if r == bgR && g == bgG && b == bgB {
						out = oobVal
						prevR, prevG, prevB, opacity = bgR, bgG, bgB, oobVal
					} else {
						var k0, k1, k2 uint32
						if r != 0 {
							k0 = math.Float32bits(r)
						}
						if g != 0 {
							k1 = math.Float32bits(g)
						}
						if b != 0 {
							k2 = math.Float32bits(b)
						}
						hit := false
						var slot uint32
						if table != nil {
							slot = (k0*2654435761 ^ k1*2246822519 ^ k2*3266489917) >> 22
							e := &table[slot]
							if e.gen == gen && e.k0 == k0 && e.k1 == k1 && e.k2 == k2 {
								out = e.val
								prevR, prevG, prevB, opacity = r, g, b, out
								hit = true
							}
						}
						if !hit {
							lumBuf[0], lumBuf[1], lumBuf[2] = float64(r), float64(g), float64(b)
							v, lErr := space.Luminosity(lumBuf[:components], "RelativeColorimetric")
							if lErr != nil {
								return nil, 0, false, lErr
							}
							t, tErr := mask.Transfer(v)
							if tErr != nil {
								return nil, 0, false, tErr
							}
							out = float32(t)
							prevR, prevG, prevB, opacity = r, g, b, out
							if table != nil && r == r && g == g && b == b {
								table[slot] = pdfMaskLumEntry{k0: k0, k1: k1, k2: k2, val: out, gen: gen}
							}
						}
					}
					dstRow[x] = out
					if allSame {
						if !constSet {
							constVal, constSet = out, true
						} else if out != constVal {
							allSame = false
						}
					}
				}
			}
		} else {
			for y := dirty.Min.Y; y < dirty.Max.Y; y++ {
				if y&15 == 0 {
					if err := c.importer.ctx.Err(); err != nil {
						return nil, 0, false, err
					}
				}
				rowOff := y * c.width
				srcRow := pix24[rowOff+dirty.Min.X : rowOff+dirty.Max.X]
				dstRow := result[rowOff+dirty.Min.X : rowOff+dirty.Max.X]
				for x := range srcRow {
					p := &srcRow[x]
					r, g, b := p.R, p.G, p.B
					if p.Alpha > 0 && p.Alpha < 1 {
						invA := 1 / p.Alpha
						r, g, b = r*invA, g*invA, b*invA
					}
					var out float32
					if r == prevR && g == prevG && b == prevB {
						out = opacity
					} else if r == bgR && g == bgG && b == bgB {
						out = oobVal
						prevR, prevG, prevB, opacity = bgR, bgG, bgB, oobVal
					} else {
						var k0, k1, k2 uint32
						if r != 0 {
							k0 = math.Float32bits(r)
						}
						if g != 0 {
							k1 = math.Float32bits(g)
						}
						if b != 0 {
							k2 = math.Float32bits(b)
						}
						hit := false
						var slot uint32
						if table != nil {
							slot = (k0*2654435761 ^ k1*2246822519 ^ k2*3266489917) >> 22
							e := &table[slot]
							if e.gen == gen && e.k0 == k0 && e.k1 == k1 && e.k2 == k2 {
								out = e.val
								prevR, prevG, prevB, opacity = r, g, b, out
								hit = true
							}
						}
						if !hit {
							lumBuf[0], lumBuf[1], lumBuf[2] = float64(r), float64(g), float64(b)
							v, lErr := space.Luminosity(lumBuf[:components], "RelativeColorimetric")
							if lErr != nil {
								return nil, 0, false, lErr
							}
							t, tErr := mask.Transfer(v)
							if tErr != nil {
								return nil, 0, false, tErr
							}
							out = float32(t)
							prevR, prevG, prevB, opacity = r, g, b, out
							if table != nil && r == r && g == g && b == b {
								table[slot] = pdfMaskLumEntry{k0: k0, k1: k1, k2: k2, val: out, gen: gen}
							}
						}
					}
					dstRow[x] = out
					if allSame {
						if !constSet {
							constVal, constSet = out, true
						} else if out != constVal {
							allSame = false
						}
					}
				}
			}
		}
	} else {
		var table *[256]pdfMaskAlphaEntry
		var gen uint32
		if c.scratch != nil {
			c.scratch.maskAlphaGen++
			if c.scratch.maskAlphaGen == 0 {
				clear(c.scratch.maskAlphaTable[:])
				c.scratch.maskAlphaGen = 1
			}
			table = &c.scratch.maskAlphaTable
			gen = c.scratch.maskAlphaGen
		}
		var previous, opacity float32
		prevValid := false
		for y := dirty.Min.Y; y < dirty.Max.Y; y++ {
			if y&15 == 0 {
				if err := c.importer.ctx.Err(); err != nil {
					return nil, 0, false, err
				}
			}
			rowOff := y * c.width
			dstRow := result[rowOff:]
			for x := dirty.Min.X; x < dirty.Max.X; x++ {
				var a float32
				if use16 {
					a = pix16[rowOff+x].A
				} else {
					a = pix24[rowOff+x].Alpha
				}
				var out float32
				if a == 0 {
					out = oobVal
				} else if prevValid && a == previous {
					out = opacity
				} else {
					var key uint32
					if a != 0 {
						key = math.Float32bits(a)
					}
					hit := false
					var slot uint32
					if table != nil {
						slot = (key * 2654435761) >> 24
						e := &table[slot]
						if e.gen == gen && e.key == key {
							out = e.val
							previous, opacity, prevValid = a, out, true
							hit = true
						}
					}
					if !hit {
						t, tErr := mask.Transfer(float64(a))
						if tErr != nil {
							return nil, 0, false, tErr
						}
						out = float32(t)
						previous, opacity, prevValid = a, out, true
						if table != nil && a == a {
							table[slot] = pdfMaskAlphaEntry{key: key, val: out, gen: gen}
						}
					}
				}
				dstRow[x] = out
				if !constSet {
					constVal, constSet = out, true
				} else if allSame && out != constVal {
					allSame = false
				}
			}
		}
	}
	return finishMask()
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
		if c.parallel {
			source, err = mark.Image.DecodeComponentsViewContext(c.importer.ctx)
		} else {
			source, err = c.cache.decodeImageComponents(c.importer, mark.Image)
		}
		if err != nil {
			return nil, err
		}
	}
	bounds := process.Bounds()
	if process == nil {
		bounds = source.Rect
	}
	var s *pdfCompositeImageSampler
	if c.scratch != nil {
		s = &c.scratch.imgSampler
		*s = pdfCompositeImageSampler{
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
	} else {
		s = &pdfCompositeImageSampler{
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
		lutKey := pdfImageGrayLUTKey{source: source.Space, target: space, intent: mark.Style.RenderingIntent, conversion: mark.Style.ColorConversion}
		if entry, ok := c.cache.imageGrayLUTs[lutKey]; ok {
			if entry.ok {
				s.grayLUT = &entry.lut
				s.hasGrayLUT = true
			}
			return s, nil
		}
		entry := &pdfImageGrayLUTEntry{}
		var in [1]float64
		entry.ok = true
		for i := range 256 {
			in[0] = pdfInv255LUT64[i]
			out, convErr := s.converter.Convert(in[:])
			if convErr != nil {
				entry.ok = false
				break
			}
			entry.lut[i] = [3]float32{float32(out[0]), float32(out[1]), float32(out[2])}
		}
		if !c.parallel {
			if c.cache.imageGrayLUTs == nil {
				c.cache.imageGrayLUTs = make(map[pdfImageGrayLUTKey]*pdfImageGrayLUTEntry)
			}
			c.cache.imageGrayLUTs[lutKey] = entry
		}
		if entry.ok {
			s.grayLUT = &entry.lut
			s.hasGrayLUT = true
		}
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
		if s.scratch != nil && g != nil {
			s.scratch.colorGen++
			if s.scratch.colorGen == 0 {
				clear(s.scratch.colorTable[:])
				s.scratch.colorGen = 1
			}
			s.cacheGen = s.scratch.colorGen
		}
		s.prepared = true
	}
	position, visible := s.position.PositionAt(point)
	if !visible {
		return [4]float64{}, false, nil
	}
	var colors []pdfgo.GradientStop
	if g != nil {
		colors = g.Stops
	} else {
		colors = r.Stops
	}
	clampEnd := len(colors) == 0 || colors[0].Position >= 0 && colors[len(colors)-1].Position <= 1
	endKind := 0
	if clampEnd {
		if position < 0 {
			if s.hasNeg {
				return s.negVal, true, nil
			}
			endKind = -1
		} else if position > 1 {
			if s.hasPos {
				return s.posVal, true, nil
			}
			endKind = 1
		}
	}
	if endKind == 0 && s.hasLast && position == s.lastKey {
		return s.lastVal, true, nil
	}
	var bits uint64
	var slot uint64
	useTable := endKind == 0 && g != nil && s.scratch != nil && s.cacheGen != 0 && position == position
	if useTable {
		if position != 0 {
			bits = math.Float64bits(position)
		}
		slot = ((bits ^ (bits >> 32)) * 11400714819323198485) >> 55
		e := &s.scratch.colorTable[slot]
		if e.gen == s.cacheGen && e.key == bits {
			s.lastKey, s.lastVal, s.hasLast = position, e.val, true
			return e.val, true, nil
		}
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
	if err == nil {
		if endKind < 0 {
			s.negVal, s.hasNeg = values, true
		} else if endKind > 0 {
			s.posVal, s.hasPos = values, true
		} else {
			s.lastKey, s.lastVal, s.hasLast = position, values, true
			if useTable {
				s.scratch.colorTable[slot] = pdfColorSamplerEntry{key: bits, val: values, gen: s.cacheGen}
			}
		}
	}
	return values, visible, err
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

// pdfFixedSpanSafe 检验指定扫描线区间是否可安全使用32.32定点数无越界步进
// 入参: start 起点浮点坐标, step 横向浮点步长, span 像素个数, maxIdx 允许的最大整数索引
// 返回: int64 起点定点数, int64 步长定点数, bool 是否可安全启用定点步进
func pdfFixedSpanSafe(start, step float64, span, maxIdx int) (int64, int64, bool) {
	if span <= 0 || maxIdx < 0 || maxIdx > 1<<24 || !finite(start) || !finite(step) || math.Abs(step) >= 1<<24 {
		return 0, 0, false
	}
	if start < 0 || start > float64(maxIdx+1) {
		return 0, 0, false
	}
	fx := int64(start * pdfImgFracScale)
	dfx := int64(math.Round(step * pdfImgFracScale))
	lastFX := fx + int64(span-1)*dfx
	if fx < 0 || lastFX < 0 || int(fx>>pdfImgFracBits) > maxIdx || int(lastFX>>pdfImgFracBits) > maxIdx {
		return 0, 0, false
	}
	return fx, dfx, true
}

// recordNodeOrigin 向合成器来源集合登记当前图元的逻辑结构序列
// 入参: node 图元节点
func (c *pdfCompositor) recordNodeOrigin(node pdfCompositeNode) {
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

// initSubCompositor 为透明组紧致子区域派生子合成器，透传只读父级三态软蒙版缓存
// 入参: region 子组在父合成器中的像素矩形, fullTile 是否与父合成器尺寸完全一致
// 返回: pdfCompositor 子合成器
func (c *pdfCompositor) initSubCompositor(region image.Rectangle, fullTile bool) pdfCompositor {
	sub := *c
	sub.dirty = image.Rectangle{}
	sub.masks = nil
	sub.masks32 = nil
	sub.masks32State = nil
	if fullTile {
		if len(c.masks32State) > 0 {
			sub.parentMasks32State = c.masks32State
			sub.parentMaskStride = c.width
			sub.parentMaskOffset = image.Point{}
		}
		return sub
	}
	subW, subH := region.Dx(), region.Dy()
	step := 25.4 / c.importer.rasterDPI
	sub.box = Box{X: c.box.X + float64(region.Min.X)*step, Y: c.box.Y + float64(region.Min.Y)*step, W: float64(subW) * step, H: float64(subH) * step}
	sub.width, sub.height = subW, subH
	if len(c.masks32State) > 0 {
		sub.parentMasks32State = c.masks32State
		sub.parentMaskStride = c.width
		sub.parentMaskOffset = region.Min
	} else if len(c.parentMasks32State) > 0 {
		sub.parentMasks32State = c.parentMasks32State
		sub.parentMaskStride = c.parentMaskStride
		sub.parentMaskOffset = c.parentMaskOffset.Add(region.Min)
	} else {
		sub.parentMasks32State = nil
		sub.parentMaskStride = 0
		sub.parentMaskOffset = image.Point{}
	}
	sub.parentMasks32 = nil
	sub.clipMasks = nil
	sub.gradients, sub.meshes = nil, nil
	return sub
}

// resolveGroupMask32 为透明组解析三态单精度软蒙版，命中父级缓存时零拷贝传偏移，未命中时仅按子组紧致尺寸求值
// 入参: sm 组软蒙版, parent 父混合空间, sub 子合成器指针, region 子组在父画布的像素范围, fullTile 是否满块
// 返回: []float32 蒙版数据, int 蒙版行跨度, image.Point 蒙版偏移, float32 常量值, bool 是否常量, error 错误
func (c *pdfCompositor) resolveGroupMask32(sm *pdfgo.SoftMask, parent *pdfgo.ColorSpace, sub *pdfCompositor, region image.Rectangle, fullTile bool) ([]float32, int, image.Point, float32, bool, error) {
	if sm == nil {
		return nil, 0, image.Point{}, 1, true, nil
	}
	if entry, ok := c.masks32State[sm]; ok {
		if entry.isConst {
			return nil, 0, image.Point{}, entry.constVal, true, nil
		}
		return entry.data, c.width, region.Min, 0, false, nil
	}
	if entry, ok := c.parentMasks32State[sm]; ok {
		if entry.isConst {
			return nil, 0, image.Point{}, entry.constVal, true, nil
		}
		off := c.parentMaskOffset.Add(region.Min)
		if off.X >= 0 && off.Y >= 0 && off.X+region.Dx() <= c.parentMaskStride && (off.Y+region.Dy())*c.parentMaskStride <= len(entry.data) {
			return entry.data, c.parentMaskStride, off, 0, false, nil
		}
	}
	if fullTile {
		data, constVal, isConst, err := c.mask32Tri(sm, parent)
		if err != nil || isConst {
			return nil, 0, image.Point{}, constVal, isConst, err
		}
		return data, c.width, image.Point{}, 0, false, nil
	}
	data, constVal, isConst, err := sub.mask32Tri(sm, parent)
	if err != nil || isConst {
		return nil, 0, image.Point{}, constVal, isConst, err
	}
	return data, sub.width, image.Point{}, 0, false, nil
}

// drawRGBA32F 在16字节紧致预乘单精度缓冲上顺序绘制图元及隔离透明组
// 入参: nodes 图元列表, pixels 预乘像素缓冲, space 混合空间
// 返回: error 几何或颜色错误
func (c *pdfCompositor) drawRGBA32F(nodes []pdfCompositeNode, pixels []codecpdf.RGBA32F, space *pdfgo.ColorSpace) error {
	if err := c.importer.ctx.Err(); err != nil {
		return err
	}
	for _, node := range nodes {
		if err := c.importer.ctx.Err(); err != nil {
			return err
		}
		if node.group != nil {
			if err := c.drawGroupRGBA32F(node, pixels, space); err != nil {
				return err
			}
			continue
		}
		if err := c.drawMarkRGBA32F(node, pixels, space); err != nil {
			return err
		}
	}
	return nil
}

// drawMarkRGBA32F 在16字节预乘路径下结合三态常量软蒙版跳过机制绘制单图元
// 入参: node 图元, pixels 预乘像素缓冲, space 混合空间
// 返回: error 几何或颜色错误
func (c *pdfCompositor) drawMarkRGBA32F(node pdfCompositeNode, pixels []codecpdf.RGBA32F, space *pdfgo.ColorSpace) error {
	box, err := c.markBounds(node)
	if err != nil {
		return err
	}
	region := c.pixelBounds(box)
	if region.Empty() {
		return nil
	}
	style, fill, stroke := node.stylePtr()
	var paint pdfgo.Paint
	outline := false
	if fill {
		paint = style.Fill
	} else if stroke {
		paint, outline = style.Stroke, true
	} else {
		return nil
	}
	if paint.Alpha <= 0 {
		return nil
	}
	var mask []float32
	if style.SoftMask != nil {
		mData, constVal, isConst, mErr := c.mask32Tri(style.SoftMask, space)
		if mErr != nil {
			return mErr
		}
		if isConst {
			if constVal <= 0 {
				return nil
			}
			if constVal < 1 {
				paint.Alpha *= float64(constVal)
			}
		} else {
			mask = mData
		}
	}
	return c.drawPaintRGBA32F(node, outline, paint, style.BlendMode, mask, pixels, space)
}

// drawPaintRGBA32F 在16字节预乘缓冲上结合纯色展开、轴对齐图像定点采样与渐变采样完成无分支合成
// 入参: node 图元, outline 描边标志, paint 画刷, mode 混合模式, mask 可选单精度软蒙版, pixels 输出预乘缓冲, space 混合空间
// 返回: error 几何或颜色错误
func (c *pdfCompositor) drawPaintRGBA32F(node pdfCompositeNode, outline bool, paint pdfgo.Paint, mode pdfgo.Name, mask []float32, pixels []codecpdf.RGBA32F, space *pdfgo.ColorSpace) error {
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
	var samplerVal pdfCompositeColorSampler
	if g := paint.Axial; (node.image == nil || node.image.Image.ImageMask) && shading == nil && g != nil && g.Bounds == nil && g.Background == nil {
		samplerVal = pdfCompositeColorSampler{paint: paint, space: space, intent: style.RenderingIntent, conversion: style.ColorConversion, scratch: c.scratch}
		sampler = &samplerVal
	}
	if g := paint.Radial; (node.image == nil || node.image.Image.ImageMask) && shading == nil && g != nil && g.Bounds == nil && g.Background == nil {
		samplerVal = pdfCompositeColorSampler{paint: paint, space: space, intent: style.RenderingIntent, conversion: style.ColorConversion, scratch: c.scratch}
		sampler = &samplerVal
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
	c.expandDirty(region)
	graySpace := space.Model == "DeviceGray" && !space.Calibrated()
	modeCode := codecpdf.ParseBlendMode32(mode)
	covW := covRect.Dx()
	if uniform {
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
				touched, spanErr := codecpdf.CompositeOverRGBA32FSpan(pixels[rowStart:rowStart+spanLen], covRow, maskRow, sr, sg, sb, pa, space, mode, modeCode)
				if spanErr != nil {
					return spanErr
				}
				if touched && !originRecorded {
					c.recordNodeOrigin(node)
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
				sa := float32(a) / 65535 * pa
				if mask != nil {
					sa *= mask[rowBase+x]
				}
				if !originRecorded {
					c.recordNodeOrigin(node)
					originRecorded = true
				}
				if err := codecpdf.CompositeOverRGBA32F(&pixels[rowBase+x], sr, sg, sb, sa, space, mode, modeCode); err != nil {
					return err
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
		if (fullCov || isRGBACov) && shading == nil && sampler == nil && !imgSampler.imageMask && (imgSampler.sameSpace || imgSampler.hasGrayLUT) && modeCode < codecpdf.BlendOther32 {
			switch imgSampler.fastKind {
			case pdfImageSampleRGBA8, pdfImageSampleGray8:
				return c.drawImageFastRGBA32F(imgSampler, coverage, covRect, fullCov, step, float32(paint.Alpha), mask, pixels, space, mode, modeCode, graySpace, node)
			case pdfImageSampleRGBA16, pdfImageSampleGray16:
				return c.drawImage16FastRGBA32F(imgSampler, coverage, covRect, fullCov, step, float32(paint.Alpha), mask, pixels, space, mode, modeCode, graySpace, node)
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
					opacity *= float32(alpha)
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
				opacity *= float32(alpha)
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
			if !originRecorded && shape != 0 {
				c.recordNodeOrigin(node)
				originRecorded = true
			}
			if sa := shape * opacity; sa > 0 {
				if err := codecpdf.CompositeOverRGBA32F(&pixels[index], sr, sg, sb, sa, space, mode, modeCode); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// drawGroupRGBA32F 在16字节预乘缓冲上零拷贝直接合成紧致隔离透明组，彻底消除subPixels与双拷贝
// 入参: node 透明组节点, pixels 父预乘像素, parent 父混合空间
// 返回: error 颜色或合成错误
func (c *pdfCompositor) drawGroupRGBA32F(node pdfCompositeNode, pixels []codecpdf.RGBA32F, parent *pdfgo.ColorSpace) error {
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
	if g.Alpha == 1 && g.SoftMask == nil && codecpdf.NormalBlend(g.BlendMode) && (!g.Isolated || compositeNodesDirectOver(node.children)) {
		return c.drawRGBA32F(node.children, pixels, space)
	}
	groupOpacity := float32(g.Alpha)
	if groupOpacity <= 0 {
		return nil
	}
	subW, subH := region.Dx(), region.Dy()
	fullTile := subW == c.width && subH == c.height
	sub := c.initSubCompositor(region, fullTile)
	maskData, maskStride, maskOff, constVal, isConst, mErr := c.resolveGroupMask32(g.SoftMask, parent, &sub, region, fullTile)
	if mErr != nil {
		if fullTile {
			c.clipMasks = sub.clipMasks
			sub.releaseSoftMasks()
		} else {
			sub.releaseMasks()
		}
		return mErr
	}
	if isConst {
		if constVal <= 0 {
			if fullTile {
				c.clipMasks = sub.clipMasks
				sub.releaseSoftMasks()
			} else {
				sub.releaseMasks()
			}
			return nil
		}
		if constVal < 1 {
			groupOpacity *= constVal
		}
		maskData = nil
	}
	result := c.acquireRGBA32F(subW * subH)
	defer c.releaseRGBA32F(result)
	clear(result)
	err = sub.drawRGBA32F(node.children, result, space)
	if fullTile {
		c.clipMasks = sub.clipMasks
	}
	if err != nil {
		if fullTile {
			sub.releaseSoftMasks()
		} else {
			sub.releaseMasks()
		}
		return err
	}
	if !sub.dirty.Empty() {
		err = codecpdf.CompositeGroupRegionRGBA32F(c.importer.ctx, pixels, c.width, region.Min, result, subW, sub.dirty, space, groupOpacity, maskData, maskStride, maskOff, g.BlendMode)
		if err == nil {
			c.expandDirty(sub.dirty.Add(region.Min))
		}
	}
	if fullTile {
		sub.releaseSoftMasks()
	} else {
		sub.releaseMasks()
	}
	return err
}

// drawImageFastRGBA32F 在16字节预乘缓冲上以轴对齐行外提与32.32定点步进完成8位图像零除法合成
// 入参: imgSampler 就绪图像采样器, coverage 可选覆盖图像, covRect 覆盖范围, fullCov 是否满覆盖, step 像素毫米步长, pa 画刷不透明度, mask 可选单精度软蒙版, pixels 目标预乘缓冲, space 混合空间, mode 混合模式名, modeCode 预映射枚举, graySpace 是否灰度空间, node 所属图像节点
// 返回: error 混合或取消错误
func (c *pdfCompositor) drawImageFastRGBA32F(imgSampler *pdfCompositeImageSampler, coverage image.Image, covRect image.Rectangle, fullCov bool, step float64, pa float32, mask []float32, pixels []codecpdf.RGBA32F, space *pdfgo.ColorSpace, mode pdfgo.Name, modeCode codecpdf.BlendMode32, graySpace bool, node pdfCompositeNode) error {
	region := covRect
	n := region.Dx()
	if n <= 0 || region.Dy() <= 0 || pa <= 0 {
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
	axisAligned := dpy == 0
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
	blend16 := func(tp *codecpdf.RGBA32F, sr, sg, sb, sa float32) {
		if sa <= 0 {
			return
		}
		if normal {
			if sa >= 1 {
				*tp = codecpdf.RGBA32F{R: sr, G: sg, B: sb, A: 1}
				return
			}
			invA := 1 - sa
			tp.R = sr*sa + tp.R*invA
			tp.G = sg*sa + tp.G*invA
			tp.B = sb*sa + tp.B*invA
			tp.A = sa + tp.A*invA
			return
		}
		_ = codecpdf.CompositeOverRGBA32F(tp, sr, sg, sb, sa, space, mode, modeCode)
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
				var shape float32
				if fullCov {
					shape = 1
				} else {
					aByte := covRow[4*i+3]
					if aByte == 0 {
						continue
					}
					shape = codecpdf.Inv255LUT32[aByte]
				}
				sr, sg, sb, inBounds := sampleClamp(px0+float64(i)*dpx, py0+float64(i)*dpy)
				if !inBounds {
					continue
				}
				if !originRecorded {
					c.recordNodeOrigin(node)
					originRecorded = true
				}
				sa := shape * pa
				if hasMask {
					sa *= maskRow[i]
				}
				blend16(&dstRow[i], sr, sg, sb, sa)
			}
		}
		if innerL > 0 {
			runClamp(0, innerL)
		}
		if innerL < innerR {
			span := innerR - innerL
			if axisAligned {
				if !interp {
					sy := int(py0)
					rowPix := fastPix[sy*fastStride:]
					fx, dfx, useFixed := pdfFixedSpanSafe(px0+float64(innerL)*dpx, dpx, span, dx-1)
					if isRGBA {
						if fullCov && !hasMask && normal {
							if !originRecorded {
								c.recordNodeOrigin(node)
								originRecorded = true
							}
							if pa >= 1 {
								if useFixed && !graySpace {
									for i := innerL; i < innerR; i++ {
										off := int(fx>>pdfImgFracBits) * 4
										fx += dfx
										dstRow[i] = codecpdf.RGBA32F{R: codecpdf.Inv255LUT32[rowPix[off]], G: codecpdf.Inv255LUT32[rowPix[off+1]], B: codecpdf.Inv255LUT32[rowPix[off+2]], A: 1}
									}
								} else if useFixed {
									for i := innerL; i < innerR; i++ {
										sr := codecpdf.Inv255LUT32[rowPix[int(fx>>pdfImgFracBits)*4]]
										fx += dfx
										dstRow[i] = codecpdf.RGBA32F{R: sr, G: sr, B: sr, A: 1}
									}
								} else {
									curX := px0 + float64(innerL)*dpx
									for i := innerL; i < innerR; i++ {
										off := int(curX) * 4
										curX += dpx
										sr := codecpdf.Inv255LUT32[rowPix[off]]
										sg, sb := sr, sr
										if !graySpace {
											sg, sb = codecpdf.Inv255LUT32[rowPix[off+1]], codecpdf.Inv255LUT32[rowPix[off+2]]
										}
										dstRow[i] = codecpdf.RGBA32F{R: sr, G: sg, B: sb, A: 1}
									}
								}
							} else {
								invPa := 1 - pa
								if useFixed && !graySpace {
									for i := innerL; i < innerR; i++ {
										off := int(fx>>pdfImgFracBits) * 4
										fx += dfx
										d := &dstRow[i]
										d.R = codecpdf.Inv255LUT32[rowPix[off]]*pa + d.R*invPa
										d.G = codecpdf.Inv255LUT32[rowPix[off+1]]*pa + d.G*invPa
										d.B = codecpdf.Inv255LUT32[rowPix[off+2]]*pa + d.B*invPa
										d.A = pa + d.A*invPa
									}
								} else {
									curX := px0 + float64(innerL)*dpx
									for i := innerL; i < innerR; i++ {
										off := int(curX) * 4
										curX += dpx
										sr := codecpdf.Inv255LUT32[rowPix[off]]
										sg, sb := sr, sr
										if !graySpace {
											sg, sb = codecpdf.Inv255LUT32[rowPix[off+1]], codecpdf.Inv255LUT32[rowPix[off+2]]
										}
										d := &dstRow[i]
										d.R, d.G, d.B, d.A = sr*pa+d.R*invPa, sg*pa+d.G*invPa, sb*pa+d.B*invPa, pa+d.A*invPa
									}
								}
							}
						} else {
							curX := px0 + float64(innerL)*dpx
							for i := innerL; i < innerR; i++ {
								var off int
								if useFixed {
									off = int(fx>>pdfImgFracBits) * 4
									fx += dfx
								} else {
									off = int(curX) * 4
									curX += dpx
								}
								var shape float32
								if fullCov {
									shape = 1
								} else {
									aByte := covRow[4*i+3]
									if aByte == 0 {
										continue
									}
									shape = codecpdf.Inv255LUT32[aByte]
								}
								if !originRecorded {
									c.recordNodeOrigin(node)
									originRecorded = true
								}
								sr := codecpdf.Inv255LUT32[rowPix[off]]
								sg, sb := sr, sr
								if !graySpace {
									sg, sb = codecpdf.Inv255LUT32[rowPix[off+1]], codecpdf.Inv255LUT32[rowPix[off+2]]
								}
								sa := shape * pa
								if hasMask {
									sa *= maskRow[i]
								}
								blend16(&dstRow[i], sr, sg, sb, sa)
							}
						}
					} else if imgSampler.hasGrayLUT {
						lut := imgSampler.grayLUT
						if fullCov && !hasMask && pa >= 1 && normal {
							if !originRecorded {
								c.recordNodeOrigin(node)
								originRecorded = true
							}
							if useFixed {
								for i := innerL; i < innerR; i++ {
									c3 := lut[rowPix[int(fx>>pdfImgFracBits)]]
									fx += dfx
									dstRow[i] = codecpdf.RGBA32F{R: c3[0], G: c3[1], B: c3[2], A: 1}
								}
							} else {
								curX := px0 + float64(innerL)*dpx
								for i := innerL; i < innerR; i++ {
									c3 := lut[rowPix[int(curX)]]
									curX += dpx
									dstRow[i] = codecpdf.RGBA32F{R: c3[0], G: c3[1], B: c3[2], A: 1}
								}
							}
						} else {
							curX := px0 + float64(innerL)*dpx
							for i := innerL; i < innerR; i++ {
								var sx int
								if useFixed {
									sx = int(fx >> pdfImgFracBits)
									fx += dfx
								} else {
									sx = int(curX)
									curX += dpx
								}
								var shape float32
								if fullCov {
									shape = 1
								} else {
									aByte := covRow[4*i+3]
									if aByte == 0 {
										continue
									}
									shape = codecpdf.Inv255LUT32[aByte]
								}
								if !originRecorded {
									c.recordNodeOrigin(node)
									originRecorded = true
								}
								c3 := lut[rowPix[sx]]
								sa := shape * pa
								if hasMask {
									sa *= maskRow[i]
								}
								blend16(&dstRow[i], c3[0], c3[1], c3[2], sa)
							}
						}
					} else {
						if fullCov && !hasMask && pa >= 1 && normal {
							if !originRecorded {
								c.recordNodeOrigin(node)
								originRecorded = true
							}
							if useFixed {
								for i := innerL; i < innerR; i++ {
									sr := codecpdf.Inv255LUT32[rowPix[int(fx>>pdfImgFracBits)]]
									fx += dfx
									dstRow[i] = codecpdf.RGBA32F{R: sr, G: sr, B: sr, A: 1}
								}
							} else {
								curX := px0 + float64(innerL)*dpx
								for i := innerL; i < innerR; i++ {
									sr := codecpdf.Inv255LUT32[rowPix[int(curX)]]
									curX += dpx
									dstRow[i] = codecpdf.RGBA32F{R: sr, G: sr, B: sr, A: 1}
								}
							}
						} else {
							curX := px0 + float64(innerL)*dpx
							for i := innerL; i < innerR; i++ {
								var sx int
								if useFixed {
									sx = int(fx >> pdfImgFracBits)
									fx += dfx
								} else {
									sx = int(curX)
									curX += dpx
								}
								var shape float32
								if fullCov {
									shape = 1
								} else {
									aByte := covRow[4*i+3]
									if aByte == 0 {
										continue
									}
									shape = codecpdf.Inv255LUT32[aByte]
								}
								if !originRecorded {
									c.recordNodeOrigin(node)
									originRecorded = true
								}
								sr := codecpdf.Inv255LUT32[rowPix[sx]]
								sa := shape * pa
								if hasMask {
									sa *= maskRow[i]
								}
								blend16(&dstRow[i], sr, sr, sr, sa)
							}
						}
					}
				} else {
					ty := py0 - 0.5
					iy := int(ty)
					wy := float32(ty - float64(iy))
					omy := 1 - wy
					row0 := fastPix[iy*fastStride:]
					row1 := fastPix[(iy+1)*fastStride:]
					fx, dfx, useFixed := pdfFixedSpanSafe(px0+float64(innerL)*dpx-0.5, dpx, span, dx-2)
					if isRGBA {
						if fullCov && !hasMask && pa >= 1 && normal {
							if !originRecorded {
								c.recordNodeOrigin(node)
								originRecorded = true
							}
							if useFixed && !graySpace {
								for i := innerL; i < innerR; i++ {
									o := int(fx>>pdfImgFracBits) * 4
									wx := float32(uint32(fx)) * pdfImgInvFracF32
									fx += dfx
									omx := 1 - wx
									w00, w10, w01, w11 := omx*omy, wx*omy, omx*wy, wx*wy
									sr := codecpdf.Inv255LUT32[row0[o]]*w00 + codecpdf.Inv255LUT32[row0[o+4]]*w10 + codecpdf.Inv255LUT32[row1[o]]*w01 + codecpdf.Inv255LUT32[row1[o+4]]*w11
									sg := codecpdf.Inv255LUT32[row0[o+1]]*w00 + codecpdf.Inv255LUT32[row0[o+5]]*w10 + codecpdf.Inv255LUT32[row1[o+1]]*w01 + codecpdf.Inv255LUT32[row1[o+5]]*w11
									sb := codecpdf.Inv255LUT32[row0[o+2]]*w00 + codecpdf.Inv255LUT32[row0[o+6]]*w10 + codecpdf.Inv255LUT32[row1[o+2]]*w01 + codecpdf.Inv255LUT32[row1[o+6]]*w11
									dstRow[i] = codecpdf.RGBA32F{R: sr, G: sg, B: sb, A: 1}
								}
							} else {
								curTX := px0 + float64(innerL)*dpx - 0.5
								for i := innerL; i < innerR; i++ {
									ix := int(curTX)
									wx := float32(curTX - float64(ix))
									curTX += dpx
									omx := 1 - wx
									w00, w10, w01, w11 := omx*omy, wx*omy, omx*wy, wx*wy
									o := ix * 4
									sr := codecpdf.Inv255LUT32[row0[o]]*w00 + codecpdf.Inv255LUT32[row0[o+4]]*w10 + codecpdf.Inv255LUT32[row1[o]]*w01 + codecpdf.Inv255LUT32[row1[o+4]]*w11
									sg, sb := sr, sr
									if !graySpace {
										sg = codecpdf.Inv255LUT32[row0[o+1]]*w00 + codecpdf.Inv255LUT32[row0[o+5]]*w10 + codecpdf.Inv255LUT32[row1[o+1]]*w01 + codecpdf.Inv255LUT32[row1[o+5]]*w11
										sb = codecpdf.Inv255LUT32[row0[o+2]]*w00 + codecpdf.Inv255LUT32[row0[o+6]]*w10 + codecpdf.Inv255LUT32[row1[o+2]]*w01 + codecpdf.Inv255LUT32[row1[o+6]]*w11
									}
									dstRow[i] = codecpdf.RGBA32F{R: sr, G: sg, B: sb, A: 1}
								}
							}
						} else {
							curTX := px0 + float64(innerL)*dpx - 0.5
							for i := innerL; i < innerR; i++ {
								var o int
								var wx float32
								if useFixed {
									o = int(fx>>pdfImgFracBits) * 4
									wx = float32(uint32(fx)) * pdfImgInvFracF32
									fx += dfx
								} else {
									ix := int(curTX)
									wx = float32(curTX - float64(ix))
									curTX += dpx
									o = ix * 4
								}
								var shape float32
								if fullCov {
									shape = 1
								} else {
									aByte := covRow[4*i+3]
									if aByte == 0 {
										continue
									}
									shape = codecpdf.Inv255LUT32[aByte]
								}
								if !originRecorded {
									c.recordNodeOrigin(node)
									originRecorded = true
								}
								omx := 1 - wx
								w00, w10, w01, w11 := omx*omy, wx*omy, omx*wy, wx*wy
								sr := codecpdf.Inv255LUT32[row0[o]]*w00 + codecpdf.Inv255LUT32[row0[o+4]]*w10 + codecpdf.Inv255LUT32[row1[o]]*w01 + codecpdf.Inv255LUT32[row1[o+4]]*w11
								sg, sb := sr, sr
								if !graySpace {
									sg = codecpdf.Inv255LUT32[row0[o+1]]*w00 + codecpdf.Inv255LUT32[row0[o+5]]*w10 + codecpdf.Inv255LUT32[row1[o+1]]*w01 + codecpdf.Inv255LUT32[row1[o+5]]*w11
									sb = codecpdf.Inv255LUT32[row0[o+2]]*w00 + codecpdf.Inv255LUT32[row0[o+6]]*w10 + codecpdf.Inv255LUT32[row1[o+2]]*w01 + codecpdf.Inv255LUT32[row1[o+6]]*w11
								}
								sa := shape * pa
								if hasMask {
									sa *= maskRow[i]
								}
								blend16(&dstRow[i], sr, sg, sb, sa)
							}
						}
					} else {
						curTX := px0 + float64(innerL)*dpx - 0.5
						for i := innerL; i < innerR; i++ {
							var ix int
							var wx float32
							if useFixed {
								ix = int(fx >> pdfImgFracBits)
								wx = float32(uint32(fx)) * pdfImgInvFracF32
								fx += dfx
							} else {
								ix = int(curTX)
								wx = float32(curTX - float64(ix))
								curTX += dpx
							}
							var shape float32
							if fullCov {
								shape = 1
							} else {
								aByte := covRow[4*i+3]
								if aByte == 0 {
									continue
								}
								shape = codecpdf.Inv255LUT32[aByte]
							}
							if !originRecorded {
								c.recordNodeOrigin(node)
								originRecorded = true
							}
							omx := 1 - wx
							w00, w10, w01, w11 := omx*omy, wx*omy, omx*wy, wx*wy
							sr := codecpdf.Inv255LUT32[row0[ix]]*w00 + codecpdf.Inv255LUT32[row0[ix+1]]*w10 + codecpdf.Inv255LUT32[row1[ix]]*w01 + codecpdf.Inv255LUT32[row1[ix+1]]*w11
							sa := shape * pa
							if hasMask {
								sa *= maskRow[i]
							}
							blend16(&dstRow[i], sr, sr, sr, sa)
						}
					}
				}
			} else if !interp {
				curX, curY := px0+float64(innerL)*dpx, py0+float64(innerL)*dpy
				for i := innerL; i < innerR; i++ {
					sx, sy := int(curX), int(curY)
					curX += dpx
					curY += dpy
					var shape float32
					if fullCov {
						shape = 1
					} else {
						aByte := covRow[4*i+3]
						if aByte == 0 {
							continue
						}
						shape = codecpdf.Inv255LUT32[aByte]
					}
					if !originRecorded {
						c.recordNodeOrigin(node)
						originRecorded = true
					}
					var sr, sg, sb float32
					if isRGBA {
						off := sy*fastStride + sx*4
						sr = codecpdf.Inv255LUT32[fastPix[off]]
						if graySpace {
							sg, sb = sr, sr
						} else {
							sg, sb = codecpdf.Inv255LUT32[fastPix[off+1]], codecpdf.Inv255LUT32[fastPix[off+2]]
						}
					} else if imgSampler.hasGrayLUT {
						c3 := imgSampler.grayLUT[fastPix[sy*fastStride+sx]]
						sr, sg, sb = c3[0], c3[1], c3[2]
					} else {
						sr = codecpdf.Inv255LUT32[fastPix[sy*fastStride+sx]]
						sg, sb = sr, sr
					}
					sa := shape * pa
					if hasMask {
						sa *= maskRow[i]
					}
					blend16(&dstRow[i], sr, sg, sb, sa)
				}
			} else {
				curX, curY := px0+float64(innerL)*dpx, py0+float64(innerL)*dpy
				for i := innerL; i < innerR; i++ {
					tx, ty := curX-0.5, curY-0.5
					curX += dpx
					curY += dpy
					var shape float32
					if fullCov {
						shape = 1
					} else {
						aByte := covRow[4*i+3]
						if aByte == 0 {
							continue
						}
						shape = codecpdf.Inv255LUT32[aByte]
					}
					if !originRecorded {
						c.recordNodeOrigin(node)
						originRecorded = true
					}
					ix, iy := int(tx), int(ty)
					wx, wy := float32(tx-float64(ix)), float32(ty-float64(iy))
					omx, omy := 1-wx, 1-wy
					w00, w10, w01, w11 := omx*omy, wx*omy, omx*wy, wx*wy
					var sr, sg, sb float32
					if isRGBA {
						o0 := iy*fastStride + ix*4
						o1 := o0 + fastStride
						sr = codecpdf.Inv255LUT32[fastPix[o0]]*w00 + codecpdf.Inv255LUT32[fastPix[o0+4]]*w10 + codecpdf.Inv255LUT32[fastPix[o1]]*w01 + codecpdf.Inv255LUT32[fastPix[o1+4]]*w11
						if graySpace {
							sg, sb = sr, sr
						} else {
							sg = codecpdf.Inv255LUT32[fastPix[o0+1]]*w00 + codecpdf.Inv255LUT32[fastPix[o0+5]]*w10 + codecpdf.Inv255LUT32[fastPix[o1+1]]*w01 + codecpdf.Inv255LUT32[fastPix[o1+5]]*w11
							sb = codecpdf.Inv255LUT32[fastPix[o0+2]]*w00 + codecpdf.Inv255LUT32[fastPix[o0+6]]*w10 + codecpdf.Inv255LUT32[fastPix[o1+2]]*w01 + codecpdf.Inv255LUT32[fastPix[o1+6]]*w11
						}
					} else {
						o0 := iy*fastStride + ix
						o1 := o0 + fastStride
						sr = codecpdf.Inv255LUT32[fastPix[o0]]*w00 + codecpdf.Inv255LUT32[fastPix[o0+1]]*w10 + codecpdf.Inv255LUT32[fastPix[o1]]*w01 + codecpdf.Inv255LUT32[fastPix[o1+1]]*w11
						sg, sb = sr, sr
					}
					sa := shape * pa
					if hasMask {
						sa *= maskRow[i]
					}
					blend16(&dstRow[i], sr, sg, sb, sa)
				}
			}
		}
		if innerR < n {
			runClamp(innerR, n)
		}
	}
	return nil
}

// drawImage16FastRGBA32F 在16字节预乘缓冲上以轴对齐外提与零除法预乘插值完成16位带透明通道图像合成
// 入参: imgSampler 就绪16位图像采样器, coverage 可选覆盖图像, covRect 覆盖范围, fullCov 是否满覆盖, step 像素毫米步长, pa 画刷不透明度, mask 可选单精度软蒙版, pixels 目标预乘缓冲, space 混合空间, mode 混合模式名, modeCode 预映射枚举, graySpace 是否灰度空间, node 所属图像节点
// 返回: error 混合或取消错误
func (c *pdfCompositor) drawImage16FastRGBA32F(imgSampler *pdfCompositeImageSampler, coverage image.Image, covRect image.Rectangle, fullCov bool, step float64, pa float32, mask []float32, pixels []codecpdf.RGBA32F, space *pdfgo.ColorSpace, mode pdfgo.Name, modeCode codecpdf.BlendMode32, graySpace bool, node pdfCompositeNode) error {
	region := covRect
	n := region.Dx()
	if n <= 0 || region.Dy() <= 0 || pa <= 0 {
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
	axisAligned := dpy == 0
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
	blendPremul16 := func(tp *codecpdf.RGBA32F, pr, pg, pb, imgAlpha, k float32) {
		if imgAlpha <= 0 || k <= 0 {
			return
		}
		if !originRecorded {
			c.recordNodeOrigin(node)
			originRecorded = true
		}
		sa := imgAlpha * k
		if normal {
			if sa >= 1 {
				invA := 1 / imgAlpha
				sr, sg, sb := pr*invA, pg*invA, pb*invA
				if sr > 1 {
					sr = 1
				}
				if sg > 1 {
					sg = 1
				}
				if sb > 1 {
					sb = 1
				}
				*tp = codecpdf.RGBA32F{R: sr, G: sg, B: sb, A: 1}
				return
			}
			invA := 1 - sa
			tp.R = pr*k + tp.R*invA
			tp.G = pg*k + tp.G*invA
			tp.B = pb*k + tp.B*invA
			tp.A = sa + tp.A*invA
			return
		}
		invA := 1 / imgAlpha
		sr, sg, sb := pr*invA, pg*invA, pb*invA
		if sr > 1 {
			sr = 1
		}
		if sg > 1 {
			sg = 1
		}
		if sb > 1 {
			sb = 1
		}
		_ = codecpdf.CompositeOverRGBA32F(tp, sr, sg, sb, sa, space, mode, modeCode)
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
				if alpha <= 0 {
					return 0, 0, 0, 0, true
				}
				pr := (float32(pix16[o00])*aw00 + float32(pix16[o10])*aw10 + float32(pix16[o01])*aw01 + float32(pix16[o11])*aw11) * pdfInv65535F32
				if pr > alpha {
					pr = alpha
				}
				if graySpace {
					return pr, pr, pr, alpha, true
				}
				pg := (float32(pix16[o00+1])*aw00 + float32(pix16[o10+1])*aw10 + float32(pix16[o01+1])*aw01 + float32(pix16[o11+1])*aw11) * pdfInv65535F32
				pb := (float32(pix16[o00+2])*aw00 + float32(pix16[o10+2])*aw10 + float32(pix16[o01+2])*aw01 + float32(pix16[o11+2])*aw11) * pdfInv65535F32
				if pg > alpha {
					pg = alpha
				}
				if pb > alpha {
					pb = alpha
				}
				return pr, pg, pb, alpha, true
			}
			o00, o10 := (y0*dx+x0)*2, (y0*dx+x1)*2
			o01, o11 := (y1*dx+x0)*2, (y1*dx+x1)*2
			aw00 := float32(pix16[o00+1]) * pdfInv65535F32 * w00
			aw10 := float32(pix16[o10+1]) * pdfInv65535F32 * w10
			aw01 := float32(pix16[o01+1]) * pdfInv65535F32 * w01
			aw11 := float32(pix16[o11+1]) * pdfInv65535F32 * w11
			alpha := aw00 + aw10 + aw01 + aw11
			if alpha <= 0 {
				return 0, 0, 0, 0, true
			}
			pr := (float32(pix16[o00])*aw00 + float32(pix16[o10])*aw10 + float32(pix16[o01])*aw01 + float32(pix16[o11])*aw11) * pdfInv65535F32
			if pr > alpha {
				pr = alpha
			}
			return pr, pr, pr, alpha, true
		}
		sx := max(0, min(dx-1, int(math.Floor(px))))
		sy := max(0, min(dy-1, int(math.Floor(py))))
		if isRGBA {
			off := (sy*dx + sx) * 4
			a16 := pix16[off+3]
			if a16 == 0 {
				return 0, 0, 0, 0, true
			}
			alpha := float32(a16) * pdfInv65535F32
			scale := alpha * pdfInv65535F32
			pr := float32(pix16[off]) * scale
			if graySpace {
				return pr, pr, pr, alpha, true
			}
			return pr, float32(pix16[off+1]) * scale, float32(pix16[off+2]) * scale, alpha, true
		}
		off := (sy*dx + sx) * 2
		a16 := pix16[off+1]
		if a16 == 0 {
			return 0, 0, 0, 0, true
		}
		alpha := float32(a16) * pdfInv65535F32
		pr := float32(pix16[off]) * (alpha * pdfInv65535F32)
		return pr, pr, pr, alpha, true
	}
	covW := covRect.Dx()
	rowWords := dx * elemWords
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
				var shape float32
				if fullCov {
					shape = 1
				} else {
					aByte := covRow[4*i+3]
					if aByte == 0 {
						continue
					}
					shape = codecpdf.Inv255LUT32[aByte]
				}
				pr, pg, pb, imgAlpha, inBounds := sampleClamp(px0+float64(i)*dpx, py0+float64(i)*dpy)
				if !inBounds || imgAlpha <= 0 {
					continue
				}
				k := shape * pa
				if hasMask {
					k *= maskRow[i]
				}
				blendPremul16(&dstRow[i], pr, pg, pb, imgAlpha, k)
			}
		}
		if innerL > 0 {
			runClamp(0, innerL)
		}
		if innerL < innerR {
			span := innerR - innerL
			if axisAligned {
				if !interp {
					sy := int(py0)
					row16 := pix16[sy*rowWords:]
					fx, dfx, useFixed := pdfFixedSpanSafe(px0+float64(innerL)*dpx, dpx, span, dx-1)
					curX := px0 + float64(innerL)*dpx
					for i := innerL; i < innerR; i++ {
						var sx int
						if useFixed {
							sx = int(fx >> pdfImgFracBits)
							fx += dfx
						} else {
							sx = int(curX)
							curX += dpx
						}
						var shape float32
						if fullCov {
							shape = 1
						} else {
							aByte := covRow[4*i+3]
							if aByte == 0 {
								continue
							}
							shape = codecpdf.Inv255LUT32[aByte]
						}
						k := shape * pa
						if hasMask {
							k *= maskRow[i]
						}
						if isRGBA {
							off := sx * 4
							a16 := row16[off+3]
							if a16 == 0 {
								continue
							}
							alpha := float32(a16) * pdfInv65535F32
							if a16 == 65535 && k >= 1 && normal {
								if !originRecorded {
									c.recordNodeOrigin(node)
									originRecorded = true
								}
								sr := float32(row16[off]) * pdfInv65535F32
								sg, sb := sr, sr
								if !graySpace {
									sg, sb = float32(row16[off+1])*pdfInv65535F32, float32(row16[off+2])*pdfInv65535F32
								}
								dstRow[i] = codecpdf.RGBA32F{R: sr, G: sg, B: sb, A: 1}
								continue
							}
							scale := alpha * pdfInv65535F32
							pr := float32(row16[off]) * scale
							pg, pb := pr, pr
							if !graySpace {
								pg, pb = float32(row16[off+1])*scale, float32(row16[off+2])*scale
							}
							blendPremul16(&dstRow[i], pr, pg, pb, alpha, k)
						} else {
							off := sx * 2
							a16 := row16[off+1]
							if a16 == 0 {
								continue
							}
							alpha := float32(a16) * pdfInv65535F32
							pr := float32(row16[off]) * (alpha * pdfInv65535F32)
							blendPremul16(&dstRow[i], pr, pr, pr, alpha, k)
						}
					}
				} else {
					ty := py0 - 0.5
					iy := int(ty)
					wy := float32(ty - float64(iy))
					omy := 1 - wy
					row0 := pix16[iy*rowWords:]
					row1 := pix16[(iy+1)*rowWords:]
					fx, dfx, useFixed := pdfFixedSpanSafe(px0+float64(innerL)*dpx-0.5, dpx, span, dx-2)
					curTX := px0 + float64(innerL)*dpx - 0.5
					for i := innerL; i < innerR; i++ {
						var ix int
						var wx float32
						if useFixed {
							ix = int(fx >> pdfImgFracBits)
							wx = float32(uint32(fx)) * pdfImgInvFracF32
							fx += dfx
						} else {
							ix = int(curTX)
							wx = float32(curTX - float64(ix))
							curTX += dpx
						}
						var shape float32
						if fullCov {
							shape = 1
						} else {
							aByte := covRow[4*i+3]
							if aByte == 0 {
								continue
							}
							shape = codecpdf.Inv255LUT32[aByte]
						}
						omx := 1 - wx
						w00, w10, w01, w11 := omx*omy, wx*omy, omx*wy, wx*wy
						k := shape * pa
						if hasMask {
							k *= maskRow[i]
						}
						if isRGBA {
							o := ix * 4
							aw00 := float32(row0[o+3]) * pdfInv65535F32 * w00
							aw10 := float32(row0[o+7]) * pdfInv65535F32 * w10
							aw01 := float32(row1[o+3]) * pdfInv65535F32 * w01
							aw11 := float32(row1[o+7]) * pdfInv65535F32 * w11
							alpha := aw00 + aw10 + aw01 + aw11
							if alpha <= 0 {
								continue
							}
							pr := (float32(row0[o])*aw00 + float32(row0[o+4])*aw10 + float32(row1[o])*aw01 + float32(row1[o+4])*aw11) * pdfInv65535F32
							if pr > alpha {
								pr = alpha
							}
							pg, pb := pr, pr
							if !graySpace {
								pg = (float32(row0[o+1])*aw00 + float32(row0[o+5])*aw10 + float32(row1[o+1])*aw01 + float32(row1[o+5])*aw11) * pdfInv65535F32
								pb = (float32(row0[o+2])*aw00 + float32(row0[o+6])*aw10 + float32(row1[o+2])*aw01 + float32(row1[o+6])*aw11) * pdfInv65535F32
								if pg > alpha {
									pg = alpha
								}
								if pb > alpha {
									pb = alpha
								}
							}
							blendPremul16(&dstRow[i], pr, pg, pb, alpha, k)
						} else {
							o := ix * 2
							aw00 := float32(row0[o+1]) * pdfInv65535F32 * w00
							aw10 := float32(row0[o+3]) * pdfInv65535F32 * w10
							aw01 := float32(row1[o+1]) * pdfInv65535F32 * w01
							aw11 := float32(row1[o+3]) * pdfInv65535F32 * w11
							alpha := aw00 + aw10 + aw01 + aw11
							if alpha <= 0 {
								continue
							}
							pr := (float32(row0[o])*aw00 + float32(row0[o+2])*aw10 + float32(row1[o])*aw01 + float32(row1[o+2])*aw11) * pdfInv65535F32
							if pr > alpha {
								pr = alpha
							}
							blendPremul16(&dstRow[i], pr, pr, pr, alpha, k)
						}
					}
				}
			} else {
				runClamp(innerL, innerR)
			}
		}
		if innerR < n {
			runClamp(innerR, n)
		}
	}
	return nil
}

// draw32P 在24字节预乘单精度缓冲上顺序绘制图元及透明组，完整保留Alpha/Effect/Shape语义
// 入参: nodes 图元列表, pixels 预乘像素缓冲, space 混合空间
// 返回: error 几何或颜色错误
func (c *pdfCompositor) draw32P(nodes []pdfCompositeNode, pixels []codecpdf.CompositePixel32P, space *pdfgo.ColorSpace) error {
	if err := c.importer.ctx.Err(); err != nil {
		return err
	}
	for _, node := range nodes {
		if err := c.importer.ctx.Err(); err != nil {
			return err
		}
		if node.group != nil {
			if err := c.drawGroup32P(node, pixels, space); err != nil {
				return err
			}
			continue
		}
		if err := c.drawMark32P(node, pixels, space); err != nil {
			return err
		}
	}
	return nil
}

// drawMark32P 在24字节预乘路径下结合三态软蒙版跳过机制绘制单图元的填充与描边并保留挖空语义
// 入参: node 图元, pixels 预乘像素缓冲, space 混合空间
// 返回: error 几何或颜色错误
func (c *pdfCompositor) drawMark32P(node pdfCompositeNode, pixels []codecpdf.CompositePixel32P, space *pdfgo.ColorSpace) error {
	box, err := c.markBounds(node)
	if err != nil {
		return err
	}
	region := c.pixelBounds(box)
	if region.Empty() {
		return nil
	}
	style, fill, stroke := node.stylePtr()
	var mask []float32
	maskScale := float64(1)
	if style.SoftMask != nil {
		mData, constVal, isConst, mErr := c.mask32Tri(style.SoftMask, space)
		if mErr != nil {
			return mErr
		}
		if isConst {
			if constVal <= 0 && (!c.inKnockout || style.AlphaIsShape) {
				return nil
			}
			maskScale = float64(constVal)
		} else {
			mask = mData
		}
	}
	var initial []codecpdf.CompositePixel32P
	if fill && stroke {
		initial = c.acquirePixels32P(len(pixels))
		defer c.releasePixels32P(initial)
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
		if maskScale != 1 {
			paint.Alpha *= maskScale
		}
		var knockout []codecpdf.CompositePixel32P
		if outline {
			knockout = initial
		}
		if err := c.drawPaint32P(node, outline, paint, style.BlendMode, mask, knockout, pixels, space); err != nil {
			return err
		}
	}
	return nil
}

// drawPaint32P 在24字节预乘缓冲上结合纯色无分支扫描线、轴对齐图像定点采样与渐变采样完成合成
// 入参: node 图元, outline 描边标志, paint 画刷, mode 混合模式, mask 可选单精度软蒙版, initial 挖空初始背景, pixels 输出预乘缓冲, space 混合空间
// 返回: error 几何或颜色错误
func (c *pdfCompositor) drawPaint32P(node pdfCompositeNode, outline bool, paint pdfgo.Paint, mode pdfgo.Name, mask []float32, initial []codecpdf.CompositePixel32P, pixels []codecpdf.CompositePixel32P, space *pdfgo.ColorSpace) error {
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
	var samplerVal pdfCompositeColorSampler
	if g := paint.Axial; (node.image == nil || node.image.Image.ImageMask) && shading == nil && g != nil && g.Bounds == nil && g.Background == nil {
		samplerVal = pdfCompositeColorSampler{paint: paint, space: space, intent: style.RenderingIntent, conversion: style.ColorConversion, scratch: c.scratch}
		sampler = &samplerVal
	}
	if g := paint.Radial; (node.image == nil || node.image.Image.ImageMask) && shading == nil && g != nil && g.Bounds == nil && g.Background == nil {
		samplerVal = pdfCompositeColorSampler{paint: paint, space: space, intent: style.RenderingIntent, conversion: style.ColorConversion, scratch: c.scratch}
		sampler = &samplerVal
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
	c.expandDirty(region)
	graySpace := space.Model == "DeviceGray" && !space.Calibrated()
	modeCode := codecpdf.ParseBlendMode32(mode)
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
				touched, spanErr := codecpdf.CompositeOver32PSpan(pixels[rowStart:rowStart+spanLen], covRow, maskRow, sr, sg, sb, pa, space, mode, modeCode, style.AlphaIsShape)
				if spanErr != nil {
					return spanErr
				}
				if touched && !originRecorded {
					c.recordNodeOrigin(node)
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
					if shape <= 0 {
						continue
					}
				}
				if !originRecorded {
					c.recordNodeOrigin(node)
					originRecorded = true
				}
				tp := &pixels[rowBase+x]
				if err := codecpdf.CompositeOver32PWithMode(tp, sr, sg, sb, shape*opacity, space, mode, modeCode); err != nil {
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
				return c.drawImageFast32P(imgSampler, coverage, covRect, fullCov, step, float32(paint.Alpha), mask, pixels, space, mode, modeCode, graySpace, c.shadingSource || imageShape, node)
			case pdfImageSampleRGBA16, pdfImageSampleGray16:
				return c.drawImage16Fast32P(imgSampler, coverage, covRect, fullCov, step, float32(paint.Alpha), mask, pixels, space, mode, modeCode, graySpace, c.shadingSource || imageShape, node)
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
				c.recordNodeOrigin(node)
				originRecorded = true
			}
			if initial != nil {
				pixel := initial[index]
				if err := codecpdf.CompositeOver32PWithMode(&pixel, sr, sg, sb, opacity, space, mode, modeCode); err != nil {
					return err
				}
				if shape >= 1 {
					tp := &pixels[index]
					tp.R, tp.G, tp.B = pixel.R, pixel.G, pixel.B
					tp.Alpha, tp.Effect, tp.Shape = pixel.Alpha, pixel.Effect, 1
				} else {
					codecpdf.CompositeInterpolate32P(&pixels[index], pixel, shape)
					pixels[index].Shape = pixels[index].Shape*(1-shape) + shape
					if pixels[index].Effect > pixels[index].Shape {
						pixels[index].Effect = pixels[index].Shape
					}
				}
			} else {
				tp := &pixels[index]
				if err := codecpdf.CompositeOver32PWithMode(tp, sr, sg, sb, shape*opacity, space, mode, modeCode); err != nil {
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

// drawGroup32P 在24字节预乘路径下直接原地合成紧致子组，消除subPixels与双拷贝，并对纯隔离子组启用16字节跨轨快路
// 入参: node 透明组, pixels 父组预乘像素, parent 父混合空间
// 返回: error 颜色或合成错误
func (c *pdfCompositor) drawGroup32P(node pdfCompositeNode, pixels []codecpdf.CompositePixel32P, parent *pdfgo.ColorSpace) error {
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
	if !g.Knockout && g.Alpha == 1 && g.SoftMask == nil && codecpdf.NormalBlend(g.BlendMode) && (!g.Isolated || compositeNodesDirectOver(node.children)) {
		return c.draw32P(node.children, pixels, space)
	}
	subW, subH := region.Dx(), region.Dy()
	fullTile := subW == c.width && subH == c.height
	sub := c.initSubCompositor(region, fullTile)
	releaseSub := func() {
		if fullTile {
			c.clipMasks = sub.clipMasks
			sub.releaseSoftMasks()
		} else {
			sub.releaseMasks()
		}
	}
	groupOpacity := float32(g.Alpha)
	maskData, maskStride, maskOff, constVal, isConst, mErr := c.resolveGroupMask32(g.SoftMask, parent, &sub, region, fullTile)
	if mErr != nil {
		releaseSub()
		return mErr
	}
	if isConst {
		if constVal <= 0 && (!c.inKnockout || g.AlphaIsShape) {
			releaseSub()
			return nil
		}
		groupOpacity *= constVal
		maskData = nil
	}
	if groupOpacity <= 0 && (!c.inKnockout || g.AlphaIsShape) {
		releaseSub()
		return nil
	}
	if g.Isolated && !g.Knockout && !g.AlphaIsShape && !c.inKnockout && compositeNodesSupportRGBA32F(node.children, space) {
		res16 := c.acquireRGBA32F(subW * subH)
		defer c.releaseRGBA32F(res16)
		clear(res16)
		err = sub.drawRGBA32F(node.children, res16, space)
		if err == nil && !sub.dirty.Empty() {
			err = codecpdf.CompositeGroupRegionRGBA32FTo32P(c.importer.ctx, pixels, c.width, region.Min, res16, subW, sub.dirty, space, groupOpacity, maskData, maskStride, maskOff, g.BlendMode)
			if err == nil {
				c.expandDirty(sub.dirty.Add(region.Min))
			}
		}
		releaseSub()
		return err
	}
	subCount := subW * subH
	result := c.acquirePixels32P(subCount)
	defer c.releasePixels32P(result)
	var knockInit []codecpdf.CompositePixel32P
	var initSlice []codecpdf.CompositePixel32P
	var initStride int
	var initOff image.Point
	if g.Isolated {
		clear(result)
		if g.Knockout {
			knockInit = c.acquirePixels32P(subCount)
			defer c.releasePixels32P(knockInit)
			clear(knockInit)
		}
	} else if !g.Knockout {
		for y := range subH {
			srcRow := pixels[(region.Min.Y+y)*c.width+region.Min.X : (region.Min.Y+y)*c.width+region.Min.X+subW]
			dstRow := result[y*subW : (y+1)*subW]
			for x := range subW {
				p := srcRow[x]
				if p.Alpha == 0 {
					dstRow[x] = codecpdf.CompositePixel32P{}
				} else {
					dstRow[x] = codecpdf.CompositePixel32P{R: p.R, G: p.G, B: p.B, Alpha: p.Alpha}
				}
			}
		}
		initSlice = pixels
		initStride = c.width
		initOff = region.Min
	} else {
		knockInit = c.acquirePixels32P(subCount)
		defer c.releasePixels32P(knockInit)
		for y := range subH {
			srcRow := pixels[(region.Min.Y+y)*c.width+region.Min.X : (region.Min.Y+y)*c.width+region.Min.X+subW]
			dstRow := knockInit[y*subW : (y+1)*subW]
			for x := range subW {
				p := srcRow[x]
				if p.Alpha == 0 {
					dstRow[x] = codecpdf.CompositePixel32P{}
				} else {
					dstRow[x] = codecpdf.CompositePixel32P{R: p.R, G: p.G, B: p.B, Alpha: p.Alpha}
				}
			}
		}
		copy(result, knockInit)
		initSlice = knockInit
		initStride = subW
		initOff = image.Point{}
	}
	if g.Knockout {
		sub.inKnockout = true
		err = sub.drawKnockout32P(node.children, knockInit, result, space)
	} else {
		err = sub.draw32P(node.children, result, space)
	}
	if err == nil && !sub.dirty.Empty() {
		err = codecpdf.CompositeGroupRegion32PFull(c.importer.ctx, pixels, c.width, region.Min, initSlice, initStride, initOff, result, subW, sub.dirty, space, groupOpacity, maskData, maskStride, maskOff, g.BlendMode, g.AlphaIsShape)
		if err == nil {
			c.expandDirty(sub.dirty.Add(region.Min))
		}
	}
	releaseSub()
	return err
}

// drawKnockout32P 在24字节预乘路径下按Dirty矩形执行零除法挖空透明组逐对象替换合成
// 入参: nodes 子节点列表, initial 组初始预乘背景, pixels 当前累积预乘结果, space 混合空间
// 返回: error 绘制或取消错误
func (c *pdfCompositor) drawKnockout32P(nodes []pdfCompositeNode, initial, pixels []codecpdf.CompositePixel32P, space *pdfgo.ColorSpace) error {
	if err := c.importer.ctx.Err(); err != nil {
		return err
	}
	var candidate []codecpdf.CompositePixel32P
	local := *c
	local.inKnockout = true
	ensureCandidate := func() {
		if candidate == nil {
			candidate = c.acquirePixels32P(len(initial))
			copy(candidate, initial)
		}
	}
	defer func() {
		if candidate != nil {
			c.releasePixels32P(candidate)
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
				var mask []float32
				if style.SoftMask != nil {
					mData, constVal, isConst, mErr := c.mask32Tri(style.SoftMask, space)
					if mErr != nil {
						return mErr
					}
					if isConst {
						if constVal <= 0 && style.AlphaIsShape {
							continue
						}
						paint.Alpha *= float64(constVal)
					} else {
						mask = mData
					}
				}
				if err := c.drawPaint32P(node, stroke, paint, style.BlendMode, mask, initial, pixels, space); err != nil {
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
		local.dirty = image.Rectangle{}
		if err := local.draw32P([]pdfCompositeNode{node}, candidate, space); err != nil {
			return err
		}
		mergeRect := local.dirty.Intersect(region)
		if mergeRect.Empty() {
			continue
		}
		isGroup := node.group != nil
		for y := mergeRect.Min.Y; y < mergeRect.Max.Y; y++ {
			if y&15 == 0 {
				if err := c.importer.ctx.Err(); err != nil {
					return err
				}
			}
			rowStart, rowEnd := y*c.width+mergeRect.Min.X, y*c.width+mergeRect.Max.X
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
					codecpdf.CompositeKnockout32P(&pixels[i], init, src)
				}
			}
		}
		c.expandDirty(mergeRect)
	}
	if candidate != nil {
		c.gradients, c.meshes, c.clipMasks, c.masks, c.masks32, c.masks32State = local.gradients, local.meshes, local.clipMasks, local.masks, local.masks32, local.masks32State
	}
	return nil
}

// drawImageFast32P 在24字节预乘缓冲上以轴对齐行外提与32.32定点步进完成8位图像零除法合成
// 入参: imgSampler 就绪图像采样器, coverage 可选覆盖图像, covRect 覆盖范围, fullCov 是否满覆盖, step 像素毫米步长, pa 画刷不透明度, mask 可选单精度软蒙版, pixels 目标预乘缓冲, space 混合空间, mode 混合模式名, modeCode 预映射枚举, graySpace 是否灰度空间, useImageShape 是否图像形状语义, node 所属图像节点
// 返回: error 混合或取消错误
func (c *pdfCompositor) drawImageFast32P(imgSampler *pdfCompositeImageSampler, coverage image.Image, covRect image.Rectangle, fullCov bool, step float64, pa float32, mask []float32, pixels []codecpdf.CompositePixel32P, space *pdfgo.ColorSpace, mode pdfgo.Name, modeCode codecpdf.BlendMode32, graySpace, useImageShape bool, node pdfCompositeNode) error {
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
	axisAligned := dpy == 0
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
	blend24 := func(tp *codecpdf.CompositePixel32P, sr, sg, sb, shape, opacity float32, opaqueFull bool) {
		if opaqueFull && normal {
			*tp = codecpdf.CompositePixel32P{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
			return
		}
		sa := shape * opacity
		if normal {
			if sa > 0 {
				if sa > 1 {
					sa = 1
				}
				invA := 1 - sa
				tp.R = sr*sa + tp.R*invA
				tp.G = sg*sa + tp.G*invA
				tp.B = sb*sa + tp.B*invA
				tp.Alpha = sa + tp.Alpha*invA
				tp.Effect = sa + tp.Effect*invA
			}
			tp.Shape = shape + tp.Shape*(1-shape)
			if tp.Effect > tp.Shape {
				tp.Effect = tp.Shape
			}
			return
		}
		_ = codecpdf.CompositeOver32PWithMode(tp, sr, sg, sb, sa, space, mode, modeCode)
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
				sr, sg, sb, inBounds := sampleClamp(px0+float64(i)*dpx, py0+float64(i)*dpy)
				if !inBounds {
					if useImageShape {
						continue
					}
					if !originRecorded {
						c.recordNodeOrigin(node)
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
					c.recordNodeOrigin(node)
					originRecorded = true
				}
				op := pa
				if hasMask {
					op *= maskRow[i]
				}
				blend24(&dstRow[i], sr, sg, sb, shape, op, fullA && op >= 1)
			}
		}
		if innerL > 0 {
			runClamp(0, innerL)
		}
		if innerL < innerR {
			span := innerR - innerL
			if axisAligned {
				if !interp {
					sy := int(py0)
					rowPix := fastPix[sy*fastStride:]
					fx, dfx, useFixed := pdfFixedSpanSafe(px0+float64(innerL)*dpx, dpx, span, dx-1)
					if isRGBA && fullCov && !hasMask && pa >= 1 && normal {
						if !originRecorded {
							c.recordNodeOrigin(node)
							originRecorded = true
						}
						if useFixed && !graySpace {
							for i := innerL; i < innerR; i++ {
								off := int(fx>>pdfImgFracBits) * 4
								fx += dfx
								dstRow[i] = codecpdf.CompositePixel32P{R: codecpdf.Inv255LUT32[rowPix[off]], G: codecpdf.Inv255LUT32[rowPix[off+1]], B: codecpdf.Inv255LUT32[rowPix[off+2]], Alpha: 1, Effect: 1, Shape: 1}
							}
						} else {
							curX := px0 + float64(innerL)*dpx
							for i := innerL; i < innerR; i++ {
								off := int(curX) * 4
								curX += dpx
								sr := codecpdf.Inv255LUT32[rowPix[off]]
								sg, sb := sr, sr
								if !graySpace {
									sg, sb = codecpdf.Inv255LUT32[rowPix[off+1]], codecpdf.Inv255LUT32[rowPix[off+2]]
								}
								dstRow[i] = codecpdf.CompositePixel32P{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
							}
						}
					} else {
						curX := px0 + float64(innerL)*dpx
						for i := innerL; i < innerR; i++ {
							var sx int
							if useFixed {
								sx = int(fx >> pdfImgFracBits)
								fx += dfx
							} else {
								sx = int(curX)
								curX += dpx
							}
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
								c.recordNodeOrigin(node)
								originRecorded = true
							}
							var sr, sg, sb float32
							if isRGBA {
								off := sx * 4
								sr = codecpdf.Inv255LUT32[rowPix[off]]
								if graySpace {
									sg, sb = sr, sr
								} else {
									sg, sb = codecpdf.Inv255LUT32[rowPix[off+1]], codecpdf.Inv255LUT32[rowPix[off+2]]
								}
							} else if imgSampler.hasGrayLUT {
								c3 := imgSampler.grayLUT[rowPix[sx]]
								sr, sg, sb = c3[0], c3[1], c3[2]
							} else {
								sr = codecpdf.Inv255LUT32[rowPix[sx]]
								sg, sb = sr, sr
							}
							op := pa
							if hasMask {
								op *= maskRow[i]
							}
							blend24(&dstRow[i], sr, sg, sb, shape, op, fullA && op >= 1)
						}
					}
				} else {
					ty := py0 - 0.5
					iy := int(ty)
					wy := float32(ty - float64(iy))
					omy := 1 - wy
					row0 := fastPix[iy*fastStride:]
					row1 := fastPix[(iy+1)*fastStride:]
					fx, dfx, useFixed := pdfFixedSpanSafe(px0+float64(innerL)*dpx-0.5, dpx, span, dx-2)
					curTX := px0 + float64(innerL)*dpx - 0.5
					for i := innerL; i < innerR; i++ {
						var ix int
						var wx float32
						if useFixed {
							ix = int(fx >> pdfImgFracBits)
							wx = float32(uint32(fx)) * pdfImgInvFracF32
							fx += dfx
						} else {
							ix = int(curTX)
							wx = float32(curTX - float64(ix))
							curTX += dpx
						}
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
							c.recordNodeOrigin(node)
							originRecorded = true
						}
						omx := 1 - wx
						w00, w10, w01, w11 := omx*omy, wx*omy, omx*wy, wx*wy
						var sr, sg, sb float32
						if isRGBA {
							o := ix * 4
							sr = codecpdf.Inv255LUT32[row0[o]]*w00 + codecpdf.Inv255LUT32[row0[o+4]]*w10 + codecpdf.Inv255LUT32[row1[o]]*w01 + codecpdf.Inv255LUT32[row1[o+4]]*w11
							if graySpace {
								sg, sb = sr, sr
							} else {
								sg = codecpdf.Inv255LUT32[row0[o+1]]*w00 + codecpdf.Inv255LUT32[row0[o+5]]*w10 + codecpdf.Inv255LUT32[row1[o+1]]*w01 + codecpdf.Inv255LUT32[row1[o+5]]*w11
								sb = codecpdf.Inv255LUT32[row0[o+2]]*w00 + codecpdf.Inv255LUT32[row0[o+6]]*w10 + codecpdf.Inv255LUT32[row1[o+2]]*w01 + codecpdf.Inv255LUT32[row1[o+6]]*w11
							}
						} else {
							sr = codecpdf.Inv255LUT32[row0[ix]]*w00 + codecpdf.Inv255LUT32[row0[ix+1]]*w10 + codecpdf.Inv255LUT32[row1[ix]]*w01 + codecpdf.Inv255LUT32[row1[ix+1]]*w11
							sg, sb = sr, sr
						}
						op := pa
						if hasMask {
							op *= maskRow[i]
						}
						blend24(&dstRow[i], sr, sg, sb, shape, op, fullA && op >= 1)
					}
				}
			} else {
				runClamp(innerL, innerR)
			}
		}
		if innerR < n {
			runClamp(innerR, n)
		}
	}
	return nil
}

// drawImage16Fast32P 在24字节预乘缓冲上以轴对齐行外提与零除法预乘插值完成16位带透明通道图像合成
// 入参: imgSampler 就绪16位图像采样器, coverage 可选覆盖图像, covRect 覆盖范围, fullCov 是否满覆盖, step 像素毫米步长, pa 画刷不透明度, mask 可选单精度软蒙版, pixels 目标预乘缓冲, space 混合空间, mode 混合模式名, modeCode 预映射枚举, graySpace 是否灰度空间, useImageShape 是否图像形状语义, node 所属图像节点
// 返回: error 混合或取消错误
func (c *pdfCompositor) drawImage16Fast32P(imgSampler *pdfCompositeImageSampler, coverage image.Image, covRect image.Rectangle, fullCov bool, step float64, pa float32, mask []float32, pixels []codecpdf.CompositePixel32P, space *pdfgo.ColorSpace, mode pdfgo.Name, modeCode codecpdf.BlendMode32, graySpace, useImageShape bool, node pdfCompositeNode) error {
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
	axisAligned := dpy == 0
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
	blendPremul24 := func(tp *codecpdf.CompositePixel32P, pr, pg, pb, imgAlpha, shape, opacity float32, fullA bool) {
		if imgAlpha <= 0 {
			if useImageShape {
				return
			}
			if !originRecorded {
				c.recordNodeOrigin(node)
				originRecorded = true
			}
			tp.Shape = shape + tp.Shape*(1-shape)
			if tp.Effect > tp.Shape {
				tp.Effect = tp.Shape
			}
			return
		}
		k := shape * opacity
		if useImageShape {
			shape *= imgAlpha
			if shape <= 0 {
				return
			}
		}
		if !originRecorded {
			c.recordNodeOrigin(node)
			originRecorded = true
		}
		sa := imgAlpha * k
		if normal {
			if fullA && imgAlpha >= 1 && opacity >= 1 {
				sr, sg, sb := pr, pg, pb
				if sr > 1 {
					sr = 1
				}
				if sg > 1 {
					sg = 1
				}
				if sb > 1 {
					sb = 1
				}
				*tp = codecpdf.CompositePixel32P{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
				return
			}
			if sa > 0 {
				if sa > 1 {
					sa = 1
					k = 1 / imgAlpha
				}
				invA := 1 - sa
				tp.R = pr*k + tp.R*invA
				tp.G = pg*k + tp.G*invA
				tp.B = pb*k + tp.B*invA
				tp.Alpha = sa + tp.Alpha*invA
				tp.Effect = sa + tp.Effect*invA
			}
			tp.Shape = shape + tp.Shape*(1-shape)
			if tp.Effect > tp.Shape {
				tp.Effect = tp.Shape
			}
			return
		}
		invA := 1 / imgAlpha
		sr, sg, sb := pr*invA, pg*invA, pb*invA
		if sr > 1 {
			sr = 1
		}
		if sg > 1 {
			sg = 1
		}
		if sb > 1 {
			sb = 1
		}
		_ = codecpdf.CompositeOver32PWithMode(tp, sr, sg, sb, sa, space, mode, modeCode)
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
				if alpha <= 0 {
					return 0, 0, 0, 0, true
				}
				pr := (float32(pix16[o00])*aw00 + float32(pix16[o10])*aw10 + float32(pix16[o01])*aw01 + float32(pix16[o11])*aw11) * pdfInv65535F32
				if pr > alpha {
					pr = alpha
				}
				if graySpace {
					return pr, pr, pr, alpha, true
				}
				pg := (float32(pix16[o00+1])*aw00 + float32(pix16[o10+1])*aw10 + float32(pix16[o01+1])*aw01 + float32(pix16[o11+1])*aw11) * pdfInv65535F32
				pb := (float32(pix16[o00+2])*aw00 + float32(pix16[o10+2])*aw10 + float32(pix16[o01+2])*aw01 + float32(pix16[o11+2])*aw11) * pdfInv65535F32
				if pg > alpha {
					pg = alpha
				}
				if pb > alpha {
					pb = alpha
				}
				return pr, pg, pb, alpha, true
			}
			o00, o10 := (y0*dx+x0)*2, (y0*dx+x1)*2
			o01, o11 := (y1*dx+x0)*2, (y1*dx+x1)*2
			aw00 := float32(pix16[o00+1]) * pdfInv65535F32 * w00
			aw10 := float32(pix16[o10+1]) * pdfInv65535F32 * w10
			aw01 := float32(pix16[o01+1]) * pdfInv65535F32 * w01
			aw11 := float32(pix16[o11+1]) * pdfInv65535F32 * w11
			alpha := aw00 + aw10 + aw01 + aw11
			if alpha <= 0 {
				return 0, 0, 0, 0, true
			}
			pr := (float32(pix16[o00])*aw00 + float32(pix16[o10])*aw10 + float32(pix16[o01])*aw01 + float32(pix16[o11])*aw11) * pdfInv65535F32
			if pr > alpha {
				pr = alpha
			}
			return pr, pr, pr, alpha, true
		}
		sx := max(0, min(dx-1, int(math.Floor(px))))
		sy := max(0, min(dy-1, int(math.Floor(py))))
		if isRGBA {
			off := (sy*dx + sx) * 4
			a16 := pix16[off+3]
			if a16 == 0 {
				return 0, 0, 0, 0, true
			}
			alpha := float32(a16) * pdfInv65535F32
			scale := alpha * pdfInv65535F32
			pr := float32(pix16[off]) * scale
			if graySpace {
				return pr, pr, pr, alpha, true
			}
			return pr, float32(pix16[off+1]) * scale, float32(pix16[off+2]) * scale, alpha, true
		}
		off := (sy*dx + sx) * 2
		a16 := pix16[off+1]
		if a16 == 0 {
			return 0, 0, 0, 0, true
		}
		alpha := float32(a16) * pdfInv65535F32
		pr := float32(pix16[off]) * (alpha * pdfInv65535F32)
		return pr, pr, pr, alpha, true
	}
	covW := covRect.Dx()
	rowWords := dx * elemWords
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
				pr, pg, pb, imgAlpha, inBounds := sampleClamp(px0+float64(i)*dpx, py0+float64(i)*dpy)
				if !inBounds {
					if useImageShape {
						continue
					}
					if !originRecorded {
						c.recordNodeOrigin(node)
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
				blendPremul24(&dstRow[i], pr, pg, pb, imgAlpha, shape, op, fullA)
			}
		}
		if innerL > 0 {
			runClamp(0, innerL)
		}
		if innerL < innerR {
			span := innerR - innerL
			if axisAligned {
				if !interp {
					sy := int(py0)
					row16 := pix16[sy*rowWords:]
					fx, dfx, useFixed := pdfFixedSpanSafe(px0+float64(innerL)*dpx, dpx, span, dx-1)
					curX := px0 + float64(innerL)*dpx
					for i := innerL; i < innerR; i++ {
						var sx int
						if useFixed {
							sx = int(fx >> pdfImgFracBits)
							fx += dfx
						} else {
							sx = int(curX)
							curX += dpx
						}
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
						op := pa
						if hasMask {
							op *= maskRow[i]
						}
						if isRGBA {
							off := sx * 4
							a16 := row16[off+3]
							if a16 == 65535 && fullA && op >= 1 && normal {
								if !originRecorded {
									c.recordNodeOrigin(node)
									originRecorded = true
								}
								sr := float32(row16[off]) * pdfInv65535F32
								sg, sb := sr, sr
								if !graySpace {
									sg, sb = float32(row16[off+1])*pdfInv65535F32, float32(row16[off+2])*pdfInv65535F32
								}
								dstRow[i] = codecpdf.CompositePixel32P{R: sr, G: sg, B: sb, Alpha: 1, Effect: 1, Shape: 1}
								continue
							}
							if a16 == 0 {
								if !useImageShape {
									if !originRecorded {
										c.recordNodeOrigin(node)
										originRecorded = true
									}
									tp := &dstRow[i]
									tp.Shape = shape + tp.Shape*(1-shape)
									if tp.Effect > tp.Shape {
										tp.Effect = tp.Shape
									}
								}
								continue
							}
							alpha := float32(a16) * pdfInv65535F32
							scale := alpha * pdfInv65535F32
							pr := float32(row16[off]) * scale
							pg, pb := pr, pr
							if !graySpace {
								pg, pb = float32(row16[off+1])*scale, float32(row16[off+2])*scale
							}
							if normal {
								k := shape * op
								effShape := shape
								if useImageShape {
									effShape *= alpha
									if effShape <= 0 {
										continue
									}
								}
								if !originRecorded {
									c.recordNodeOrigin(node)
									originRecorded = true
								}
								sa := alpha * k
								tp := &dstRow[i]
								if sa > 0 {
									if sa > 1 {
										sa = 1
										k = 1 / alpha
									}
									invA := 1 - sa
									tp.R = pr*k + tp.R*invA
									tp.G = pg*k + tp.G*invA
									tp.B = pb*k + tp.B*invA
									tp.Alpha = sa + tp.Alpha*invA
									tp.Effect = sa + tp.Effect*invA
								}
								tp.Shape = effShape + tp.Shape*(1-effShape)
								if tp.Effect > tp.Shape {
									tp.Effect = tp.Shape
								}
								continue
							}
							blendPremul24(&dstRow[i], pr, pg, pb, alpha, shape, op, fullA)
						} else {
							off := sx * 2
							a16 := row16[off+1]
							if a16 == 65535 && fullA && op >= 1 && normal {
								if !originRecorded {
									c.recordNodeOrigin(node)
									originRecorded = true
								}
								sr := float32(row16[off]) * pdfInv65535F32
								dstRow[i] = codecpdf.CompositePixel32P{R: sr, G: sr, B: sr, Alpha: 1, Effect: 1, Shape: 1}
								continue
							}
							if a16 == 0 {
								blendPremul24(&dstRow[i], 0, 0, 0, 0, shape, op, fullA)
								continue
							}
							alpha := float32(a16) * pdfInv65535F32
							pr := float32(row16[off]) * (alpha * pdfInv65535F32)
							blendPremul24(&dstRow[i], pr, pr, pr, alpha, shape, op, fullA)
						}
					}
				} else {
					ty := py0 - 0.5
					iy := int(ty)
					wy := float32(ty - float64(iy))
					omy := 1 - wy
					row0 := pix16[iy*rowWords:]
					row1 := pix16[(iy+1)*rowWords:]
					fx, dfx, useFixed := pdfFixedSpanSafe(px0+float64(innerL)*dpx-0.5, dpx, span, dx-2)
					curTX := px0 + float64(innerL)*dpx - 0.5
					for i := innerL; i < innerR; i++ {
						var ix int
						var wx float32
						if useFixed {
							ix = int(fx >> pdfImgFracBits)
							wx = float32(uint32(fx)) * pdfImgInvFracF32
							fx += dfx
						} else {
							ix = int(curTX)
							wx = float32(curTX - float64(ix))
							curTX += dpx
						}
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
						omx := 1 - wx
						w00, w10, w01, w11 := omx*omy, wx*omy, omx*wy, wx*wy
						op := pa
						if hasMask {
							op *= maskRow[i]
						}
						if isRGBA {
							o := ix * 4
							aw00 := float32(row0[o+3]) * pdfInv65535F32 * w00
							aw10 := float32(row0[o+7]) * pdfInv65535F32 * w10
							aw01 := float32(row1[o+3]) * pdfInv65535F32 * w01
							aw11 := float32(row1[o+7]) * pdfInv65535F32 * w11
							alpha := aw00 + aw10 + aw01 + aw11
							if alpha <= 0 {
								blendPremul24(&dstRow[i], 0, 0, 0, 0, shape, op, fullA)
								continue
							}
							pr := (float32(row0[o])*aw00 + float32(row0[o+4])*aw10 + float32(row1[o])*aw01 + float32(row1[o+4])*aw11) * pdfInv65535F32
							if pr > alpha {
								pr = alpha
							}
							pg, pb := pr, pr
							if !graySpace {
								pg = (float32(row0[o+1])*aw00 + float32(row0[o+5])*aw10 + float32(row1[o+1])*aw01 + float32(row1[o+5])*aw11) * pdfInv65535F32
								pb = (float32(row0[o+2])*aw00 + float32(row0[o+6])*aw10 + float32(row1[o+2])*aw01 + float32(row1[o+6])*aw11) * pdfInv65535F32
								if pg > alpha {
									pg = alpha
								}
								if pb > alpha {
									pb = alpha
								}
							}
							blendPremul24(&dstRow[i], pr, pg, pb, alpha, shape, op, fullA)
						} else {
							o := ix * 2
							aw00 := float32(row0[o+1]) * pdfInv65535F32 * w00
							aw10 := float32(row0[o+3]) * pdfInv65535F32 * w10
							aw01 := float32(row1[o+1]) * pdfInv65535F32 * w01
							aw11 := float32(row1[o+3]) * pdfInv65535F32 * w11
							alpha := aw00 + aw10 + aw01 + aw11
							if alpha <= 0 {
								blendPremul24(&dstRow[i], 0, 0, 0, 0, shape, op, fullA)
								continue
							}
							pr := (float32(row0[o])*aw00 + float32(row0[o+2])*aw10 + float32(row1[o])*aw01 + float32(row1[o+2])*aw11) * pdfInv65535F32
							if pr > alpha {
								pr = alpha
							}
							blendPremul24(&dstRow[i], pr, pr, pr, alpha, shape, op, fullA)
						}
					}
				}
			} else {
				runClamp(innerL, innerR)
			}
		}
		if innerR < n {
			runClamp(innerR, n)
		}
	}
	return nil
}
