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
	"bytes"
	"context"
	"fmt"
	"image"
	"math"
	"slices"

	"github.com/xiaoqidun/gfxgo"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
)

// sharedSmallImageThreshold 定义无需二次出现即纳入共享Surface缓存的小图像像素字节阈值
const sharedSmallImageThreshold = 512 << 10

// imageBorderObject 共用图像圆角边框的标准路径与样式
// 入参: object 图像对象, box 物理范围
// 返回: PathObject 边框
func imageBorderObject(object ImageObject, box Box) PathObject {
	border := object.Border
	width := defaultPathLineWidth
	if border.LineWidth != nil {
		width = *border.LineWidth
	}
	w, h := box.W, box.H
	data := fmt.Sprintf("M 0 0 L %g 0 L %g %g L 0 %g C", w, w, h, h)
	rx, ry := min(border.HorizonalCornerRadius, w/2), min(border.VerticalCornerRadius, h/2)
	if rx > 0 && ry > 0 {
		data = fmt.Sprintf("M 0 %g A %g %g 0 0 1 %g 0 L %g 0 A %g %g 0 0 1 %g %g L %g %g A %g %g 0 0 1 %g %g L %g %g A %g %g 0 0 1 0 %g C",
			ry, rx, ry, rx, w-rx, rx, ry, w, ry, w, h-ry, rx, ry, w-rx, h, rx, h, rx, ry, h-ry)
	}
	return PathObject{Boundary: object.Boundary, LineWidth: width, DashOffset: &border.DashOffset, DashPattern: border.DashPattern, Alpha: object.Alpha, StrokeColor: border.BorderColor, AbbreviatedData: data}
}

// DrawStamp 保留签章图片和嵌套OFD的绘制顺序，不混入正文搜索
// 入参: stamp 印章
// 返回: error 印章解析或编译错误
func (c *semanticCompiler) DrawStamp(stamp Stamp) error {
	return c.sharedStamp(stamp, (*semanticCompiler).drawStampContent)
}

// imageObject 共用图片定位、裁剪和边框，边框仅受父裁剪与显式Clips限制而不受图像Boundary裁剪
// 入参: object 图片对象, state 继承状态
// 返回: error 资源或几何错误
func (c *semanticCompiler) imageObject(object ImageObject, state RenderState) error {
	if object.Visible != nil && !*object.Visible || object.Alpha != nil && *object.Alpha == 0 {
		return nil
	}
	box, _ := ParseBox(object.Boundary)
	local := NewMatrix(object.CTM)
	if object.CTM == "" {
		local = Matrix{a: box.W, d: box.H}
	}
	matrix, _ := renderObjectMatrix(object.Boundary, local, state)
	var clip *GeometryPath
	var gfxClips []gfxClipLayer
	var gfxClipEmpty bool
	var err error
	if c.gfxRec != nil && !c.measure {
		gfxClips, _, _, gfxClipEmpty, err = c.resolveGfxClipStack(object.Clips, object.Boundary, local, state)
	} else {
		clip, err = c.renderer.objectGeometryClip(object.Clips, object.Boundary, local, state)
	}
	if err != nil {
		return err
	}
	var border PathObject
	hasBorder := object.Border != nil
	if hasBorder {
		border = imageBorderObject(object, box)
		if border.LineWidth == 0 {
			hasBorder = false
		}
	}
	useGroup := !c.measure && hasBorder && object.Alpha != nil && clampColor(*object.Alpha) < 255
	imgAlpha := object.Alpha
	if useGroup {
		c.BeginTransparencyGroup(uint8(clampColor(*object.Alpha)))
		defer c.EndTransparencyGroup()
		imgAlpha = nil
		border.Alpha = nil
	}
	if c.measure {
		path, err := c.geometry.Transform(geometryRectangle(Box{W: 1, H: 1}), matrix)
		if err != nil {
			return err
		}
		path, err = clipGeometry(c.geometry, path, clip)
		if err != nil {
			return err
		}
		if err = c.addBounds(path, false); err != nil {
			return err
		}
	} else if !gfxClipEmpty {
		img, _, _, err := c.renderer.imageObjectWithEffects(object, imgAlpha)
		if err != nil {
			return err
		}
		bounds := img.Bounds()
		placed := matrix.Multiply(Matrix{a: 1 / float64(bounds.Dx()), d: 1 / float64(bounds.Dy())}).Multiply(TranslationMatrix(-float64(bounds.Min.X), -float64(bounds.Min.Y)))
		pagePrivate := c.renderer.isPageLocalImageObject(object)
		shared := c.renderer.renderingTemplate || (!pagePrivate && int64(bounds.Dx())*int64(bounds.Dy())*4 < sharedSmallImageThreshold)
		if c.gfxRec != nil {
			if err := c.addGfxImageWithClips(img, placed, gfxClips, object.interpolate, shared, pagePrivate); err != nil {
				return err
			}
		} else if err := c.addImageWithLocality(img, placed, clip, object.interpolate, shared, pagePrivate); err != nil {
			return err
		}
	}
	if hasBorder {
		borderClip, err := c.renderer.imageBorderClip(object.Clips, object.Boundary, local, state)
		if err != nil {
			return err
		}
		origin, _ := renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
		border.Boundary = ""
		return c.pathObject(border, RenderState{Parent: &origin, BoundaryInCTM: true, Clip: borderClip})
	}
	return nil
}

// isPageLocalImageObject 判断图像对象是否由当前页面局部资源声明且非模板页资源
// 入参: object 图像对象
// 返回: bool 是否为页面私有图像资源
func (r *Renderer) isPageLocalImageObject(object ImageObject) bool {
	if r == nil || r.renderingTemplate || len(r.pageResources) == 0 {
		return false
	}
	id := object.ResourceID
	if object.Substitution != "" && !sameResourceID(object.Substitution, object.ResourceID) && (r.printing || r.dpi >= 300) {
		id = object.Substitution
	}
	for i := len(r.pageResources) - 1; i >= 0; i-- {
		if p, ok := r.pageResources[i].resPaths.get(id); ok && p != "" {
			return true
		}
	}
	return false
}

// addImage 保留图像资源、插值开关与页面坐标裁剪，延迟像素采样
// 入参: img 图像, matrix 像素到页面矩阵, clip 页面裁剪, interpolate 可选插值开关
// 返回: error 裁剪转换错误
func (c *semanticCompiler) addImage(img image.Image, matrix Matrix, clip *GeometryPath, interpolate *bool) error {
	return c.addImageWithLocality(img, matrix, clip, interpolate, false, false)
}

// addImageWithLocality 保留图像资源与跨页复用标记，指导光栅层在池化临时解码与共享Surface缓存间分流
// 入参: img 图像, matrix 像素到页面矩阵, clip 页面裁剪, interpolate 可选插值开关, shared 是否明确跨页共享, pagePrivate 是否页面私有资源
// 返回: error 裁剪转换错误
func (c *semanticCompiler) addImageWithLocality(img image.Image, matrix Matrix, clip *GeometryPath, interpolate *bool, shared, pagePrivate bool) error {
	if clip != nil {
		if len(*clip) == 0 {
			return nil
		}
		if box, ok := geometryRectangleBounds(*clip); ok {
			bounds := img.Bounds()
			visible := matrix.TransformBox(Box{X: float64(bounds.Min.X), Y: float64(bounds.Min.Y), W: float64(bounds.Dx()), H: float64(bounds.Dy())})
			const clipEps = 1e-5
			if box.X <= visible.X+clipEps && box.Y <= visible.Y+clipEps && visible.X+visible.W <= box.X+box.W+clipEps && visible.Y+visible.H <= box.Y+box.H+clipEps {
				clip = nil
			}
		} else {
			bounds := img.Bounds()
			outline, err := geometryRectangle(Box{X: float64(bounds.Min.X), Y: float64(bounds.Min.Y), W: float64(bounds.Dx()), H: float64(bounds.Dy())}).Transform(matrix)
			if err != nil {
				return err
			}
			if geometryConvexContains(*clip, outline) {
				clip = nil
			}
		}
	}
	if c.gfxRec != nil {
		ctx := c.renderer.pageContext
		if ctx == nil {
			ctx = context.Background()
		}
		surf, bounds, err := acquireCompiledImageSurface(ctx, img, shared, pagePrivate, c.gfxState)
		if err != nil {
			return err
		}
		var clipPath gfxgo.Path
		if clip != nil && len(*clip) > 0 {
			clipPath, err = geometryPathToGfxPath(c.geometry, *clip)
			if err != nil {
				return err
			}
			if clipPath.Empty() {
				return nil
			}
		}
		pm := RasterMatrix(matrix.Values())
		for i := range pm {
			pm[i] *= c.gfxScale
		}
		pm[5] += float64(c.gfxPixelH) - c.gfxPageH*c.gfxScale
		filter := gfxgo.FilterAuto
		if baseimage.UseNearestNeighbor(bounds, [6]float64(pm), interpolate) {
			filter = gfxgo.FilterNearest
		}
		m := c.gfxPxScale.Mul(gfxgo.Affine(matrix.a, matrix.b, matrix.c, matrix.d, matrix.e, matrix.f))
		if bounds.Min.X != 0 || bounds.Min.Y != 0 {
			m = m.Mul(gfxgo.Translate(float64(bounds.Min.X), float64(bounds.Min.Y)))
		}
		if !clipPath.Empty() {
			c.gfxRec.SetMatrix(c.gfxPxScale)
			c.gfxRec.PushClip(clipPath, gfxgo.FillNonZero)
		}
		c.gfxRec.SetMatrix(m)
		c.gfxRec.DrawImage(surf, gfxgo.RectXYWH(0, 0, float64(bounds.Dx()), float64(bounds.Dy())), filter, 1)
		if !clipPath.Empty() {
			c.gfxRec.PopClip()
		}
		return nil
	}
	command := RasterCommand{Image: img, Interpolate: interpolate, Transform: RasterMatrix(matrix.Values()), imageShared: shared, imagePagePrivate: pagePrivate}
	if clip != nil {
		var err error
		command.Clip, err = c.segments(*clip)
		if err != nil {
			return err
		}
	}
	c.page.Commands = append(c.page.Commands, command)
	return nil
}

// drawStampContent 解释未缓存的签章内容，保持嵌套文档及裁剪语义
// 入参: stamp 印章
// 返回: error 印章解析或编译错误
func (c *semanticCompiler) drawStampContent(stamp Stamp) error {
	if c.textOnly || c.measure || len(stamp.Data) == 0 {
		return nil
	}
	ctx := c.renderer.pageContext
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if stamp.Type == "ofd" {
		var opts []ReaderOption
		if runtime := c.renderer.runtime(); runtime != nil {
			opts = append(opts, WithRuntime(runtime))
		}
		if c.renderer.compatibility.IgnorePathCase {
			opts = append(opts, WithCompatibility(CompatibilityOptions{IgnorePathCase: true}))
		}
		reader, err := NewReader(&Input{reader: bytes.NewReader(stamp.Data), size: int64(len(stamp.Data))}, opts...)
		if err != nil {
			return err
		}
		defer reader.Close()
		document, err := reader.docContext(ctx)
		if err != nil {
			return err
		}
		if !rasterPositive(stamp.Box.W) || !rasterPositive(stamp.Box.H) || stamp.Clip != nil && (!rasterPositive(stamp.Clip.W) || !rasterPositive(stamp.Clip.H)) {
			return nil
		}
		clipBox := stamp.Box
		if stamp.Clip != nil {
			x0 := max(clipBox.X, stamp.Box.X+stamp.Clip.X)
			y0 := max(clipBox.Y, stamp.Box.Y+stamp.Clip.Y)
			x1 := min(clipBox.X+clipBox.W, stamp.Box.X+stamp.Clip.X+stamp.Clip.W)
			y1 := min(clipBox.Y+clipBox.H, stamp.Box.Y+stamp.Clip.Y+stamp.Clip.H)
			clipBox = Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
		}
		var clip GeometryPath
		var segments []RasterSegment
		if rasterPositive(clipBox.W) && rasterPositive(clipBox.H) {
			clip = geometryRectangle(clipBox)
			if c.gfxRec == nil {
				segments, err = c.segments(clip)
				if err != nil {
					return err
				}
			}
		}
		renderer := c.renderer.syncChildRenderer(reader)
		renderer.transparentBackground = true
		renderer.compatibility = CompatibilityOptions{
			IgnorePathCase:             c.renderer.compatibility.IgnorePathCase,
			RelaxImageMask:             c.renderer.compatibility.RelaxImageMask,
			TransparentStampBackground: c.renderer.compatibility.TransparentStampBackground,
		}
		renderer.renderingStamp = true
		if len(clip) > 0 {
			if alpha := c.renderer.compatibility.stampAlphaByte(); alpha < 255 {
				if c.BeginTransparencyGroup(alpha) {
					defer c.EndTransparencyGroup()
				}
			}
		}
		var gfxClipPath gfxgo.Path
		if c.gfxRec != nil && len(clip) > 0 {
			gfxClipPath, err = geometryPathToGfxPath(c.geometry, clip)
			if err != nil {
				return err
			}
			if !gfxClipPath.Empty() {
				c.gfxRec.SetMatrix(c.gfxPxScale)
				c.gfxRec.PushClip(gfxClipPath, gfxgo.FillNonZero)
				defer c.gfxRec.PopClip()
			}
		}
		for _, reference := range document.Pages.Page {
			content, err := reader.readPageContentReadOnly(ctx, reference, false, false)
			if err != nil {
				return err
			}
			page, err := renderer.CompilePageContext(ctx, content)
			if err != nil {
				return err
			}
			if len(clip) == 0 {
				continue
			}
			matrix := TranslationMatrix(stamp.Box.X, stamp.Box.Y).Multiply(Matrix{a: stamp.Box.W / page.Width, d: stamp.Box.H / page.Height})
			if c.gfxRec != nil {
				transformed := make([]RasterCommand, len(page.Commands))
				rasterMat := RasterMatrix(matrix.Values())
				strokeScale := math.Sqrt(math.Abs(matrix.a*matrix.d - matrix.b*matrix.c))
				for idx, command := range page.Commands {
					if idx&31 == 0 {
						if err := ctx.Err(); err != nil {
							return err
						}
					}
					if command.Group == RasterGroupNone {
						command.Transform = RasterMatrix(matrix.Multiply(MatrixFromValues([6]float64(command.Transform))).Values())
						if command.Stroke != nil {
							stroke := *command.Stroke
							stroke.Width *= strokeScale
							stroke.DashOffset, stroke.Dashes = scaleDashPattern(stroke.DashOffset, stroke.Dashes, strokeScale)
							command.Stroke = &stroke
						}
					}
					if command.Clip != nil {
						command.Clip = slices.Clone(command.Clip)
						for i := range command.Clip {
							segment := command.Clip[i]
							segment.End = rasterMat.Apply(segment.End)
							segment.Control1 = rasterMat.Apply(segment.Control1)
							segment.Control2 = rasterMat.Apply(segment.Control2)
							command.Clip[i] = segment
						}
					}
					transformed[idx] = command
				}
				targetPage := &RasterPage{Width: c.gfxPageW, Height: c.gfxPageH, DPI: c.renderer.dpi}
				if err := (DefaultBackend{}).recordRasterCommands(ctx, c.gfxRec, targetPage, transformed, c.gfxScale, c.gfxPxScale, c.gfxPixelH, c.gfxState); err != nil {
					return err
				}
				continue
			}
			for _, command := range page.Commands {
				if err := ctx.Err(); err != nil {
					return err
				}
				if command.Group == RasterGroupNone {
					command.Transform = RasterMatrix(matrix.Multiply(MatrixFromValues([6]float64(command.Transform))).Values())
					if command.Stroke != nil {
						stroke := *command.Stroke
						scale := math.Sqrt(math.Abs(matrix.a*matrix.d - matrix.b*matrix.c))
						stroke.Width *= scale
						stroke.DashOffset, stroke.Dashes = scaleDashPattern(stroke.DashOffset, stroke.Dashes, scale)
						command.Stroke = &stroke
					}
				}
				if command.Clip != nil {
					rasterMat := RasterMatrix(matrix.Values())
					command.Clip = slices.Clone(command.Clip)
					for i := range command.Clip {
						segment := command.Clip[i]
						segment.End = rasterMat.Apply(segment.End)
						segment.Control1 = rasterMat.Apply(segment.Control1)
						segment.Control2 = rasterMat.Apply(segment.Control2)
						command.Clip[i] = segment
					}
				}
				if err := c.appendClippedCommands([]RasterCommand{command}, clip, segments); err != nil {
					return err
				}
			}
		}
		return nil
	}
	img, _, err := baseimage.DecodeContext(ctx, stamp.Data)
	if err != nil {
		return err
	}
	transparentWhite := c.renderer.compatibility.TransparentStampBackground
	alpha := c.renderer.compatibility.stampAlphaByte()
	if transparentWhite || alpha < 255 {
		img, err = baseimage.ApplyStampCompatibility(ctx, img, transparentWhite, alpha)
		if err != nil {
			return err
		}
	}
	return c.stampImage(wrapEncodedImage(img), stamp)
}

// stampImage 按印章裁剪区域放置图像
// 入参: img 印章图像, stamp 印章
// 返回: error 编译错误
func (c *semanticCompiler) stampImage(img image.Image, stamp Stamp) error {
	pixels, err := baseimage.PixelDataContext(c.renderer.pageContext, unwrapEncodedImage(img))
	if err != nil {
		return err
	}
	if c.renderer.decodeImages {
		img = pixels
	}
	box := stamp.Box
	var clip *GeometryPath
	if stamp.Clip != nil {
		path := geometryRectangle(Box{X: box.X + stamp.Clip.X, Y: box.Y + stamp.Clip.Y, W: stamp.Clip.W, H: stamp.Clip.H})
		clip = &path
	}
	bounds := img.Bounds()
	matrix := TranslationMatrix(box.X, box.Y).Multiply(Matrix{a: box.W / float64(bounds.Dx()), d: box.H / float64(bounds.Dy())}).Multiply(TranslationMatrix(-float64(bounds.Min.X), -float64(bounds.Min.Y)))
	return c.addImageWithLocality(img, matrix, clip, nil, true, false)
}

// addGfxImageWithClips 直接借助gfxgo原生嵌套裁剪栈绘制图像，避免几何裁剪预求交并在完全被裁时跳过像素解码
// 入参: img 图像, matrix 像素到页面矩阵, layers 原生裁剪层列表, interpolate 可选插值开关, shared 是否明确跨页共享, pagePrivate 是否页面私有资源
// 返回: error 解码或绘制错误
func (c *semanticCompiler) addGfxImageWithClips(img image.Image, matrix Matrix, layers []gfxClipLayer, interpolate *bool, shared, pagePrivate bool) error {
	rawBounds := img.Bounds()
	visible := matrix.TransformBox(Box{X: float64(rawBounds.Min.X), Y: float64(rawBounds.Min.Y), W: float64(rawBounds.Dx()), H: float64(rawBounds.Dy())})
	for _, layer := range layers {
		if layer.isRect && (visible.X+visible.W <= layer.rect.X || layer.rect.X+layer.rect.W <= visible.X || visible.Y+visible.H <= layer.rect.Y || layer.rect.Y+layer.rect.H <= visible.Y) {
			return nil
		}
	}
	ctx := c.renderer.pageContext
	if ctx == nil {
		ctx = context.Background()
	}
	surf, bounds, err := acquireCompiledImageSurface(ctx, img, shared, pagePrivate, c.gfxState)
	if err != nil {
		return err
	}
	pm := RasterMatrix(matrix.Values())
	for i := range pm {
		pm[i] *= c.gfxScale
	}
	pm[5] += float64(c.gfxPixelH) - c.gfxPageH*c.gfxScale
	filter := gfxgo.FilterAuto
	if baseimage.UseNearestNeighbor(bounds, [6]float64(pm), interpolate) {
		filter = gfxgo.FilterNearest
	}
	m := c.gfxPxScale.Mul(gfxgo.Affine(matrix.a, matrix.b, matrix.c, matrix.d, matrix.e, matrix.f))
	if bounds.Min.X != 0 || bounds.Min.Y != 0 {
		m = m.Mul(gfxgo.Translate(float64(bounds.Min.X), float64(bounds.Min.Y)))
	}
	pushed := c.pushGfxClipStack(layers, &visible)
	c.gfxRec.SetMatrix(m)
	c.gfxRec.DrawImage(surf, gfxgo.RectXYWH(0, 0, float64(bounds.Dx()), float64(bounds.Dy())), filter, 1)
	c.popGfxClipStack(pushed)
	return nil
}

// acquireCompiledImageSurface 为直录gfxgo场景获取图像表面，对无色彩空间转换的原始JPEG直接解码为Surface省去中间拷贝
// 入参: ctx 取消Context, img 图像, shared 是否明确跨页共享, pagePrivate 是否页面私有资源, state 录制状态
// 返回: *gfxgo.Surface 预乘表面, image.Rectangle 像素边界, error 解码或取消错误
func acquireCompiledImageSurface(ctx context.Context, img image.Image, shared, pagePrivate bool, state *gfxRecordState) (*gfxgo.Surface, image.Rectangle, error) {
	rawKey := unwrapEncodedImage(img)
	encoded, ok := rawKey.(*baseimage.EncodedImage)
	if !ok || encoded.MIME() != "image/jpeg" || encoded.NeedsColorTransform() {
		return acquireImageSurface(ctx, img, shared, pagePrivate, state)
	}
	if state.pageSurfaces != nil {
		if cached, hit := state.pageSurfaces[rawKey]; hit {
			bounds := img.Bounds()
			if bounds.Dx() != cached.Width || bounds.Dy() != cached.Height {
				bounds = image.Rect(bounds.Min.X, bounds.Min.Y, bounds.Min.X+cached.Width, bounds.Min.Y+cached.Height)
			}
			return cached, bounds, nil
		}
	}
	bounds := img.Bounds()
	pxBytes := int64(bounds.Dx()) * int64(bounds.Dy()) * 4
	canCache := state.surfaceCache != nil && !pagePrivate && pxBytes > 0 && pxBytes <= int64(state.surfaceCache.maxItemBytes())
	useSharedCache := canCache && (shared || pxBytes < sharedSmallImageThreshold || state.surfaceCache.markAndCheckShared(rawKey))
	opts := gfxgo.JPEGDecodeOptions{Workers: renderJPEGWorkers(ctx)}
	var surf *gfxgo.Surface
	var err error
	if useSharedCache {
		surf, err = state.surfaceCache.cache.load(ctx, rawKey, func() (*gfxgo.Surface, int, error) {
			s, decErr := gfxgo.DecodeJPEGToSurfaceContext(ctx, encoded.Bytes(), opts)
			if decErr != nil {
				return nil, 0, decErr
			}
			return s, s.Stride * s.Height, nil
		})
	} else {
		surf, err = gfxgo.DecodeJPEGToSurfaceContext(ctx, encoded.Bytes(), opts)
	}
	if err != nil {
		return nil, image.Rectangle{}, err
	}
	if bounds.Dx() != surf.Width || bounds.Dy() != surf.Height {
		bounds = image.Rect(bounds.Min.X, bounds.Min.Y, bounds.Min.X+surf.Width, bounds.Min.Y+surf.Height)
	}
	if state.pageSurfaces == nil {
		state.pageSurfaces = make(map[image.Image]*gfxgo.Surface)
	}
	state.pageSurfaces[rawKey] = surf
	return surf, bounds, nil
}
