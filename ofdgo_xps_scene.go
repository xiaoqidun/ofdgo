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
	"math"
	"strings"

	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// xpsTextScratch 保存XPS文字转换期间跨对象复用的临时切片与字符串构建缓冲
type xpsTextScratch struct {
	locs        []xpsgo.Point
	dxVals      []float64
	dyVals      []float64
	units       []uint16
	runes       []rune
	textBuilder strings.Builder
	gidBuilder  strings.Builder
	numBuf      []byte
}

// xpsSceneConverter 驱动单页或拼版纸面的统一场景遍历，生成OFD图形对象序列
type xpsSceneConverter struct {
	importer         *xpsImporter
	ctx              context.Context
	pageIndex        int
	objects          []GraphicObject
	arena            graphicObjectArena
	scratch          *xpsTextScratch
	hasPageState     bool
	pageState        xpsgo.WalkState
	lastImageLinkGeo *xpsgo.Geometry
	lastImageLinkURI string
	lastImageLinkMat xpsgo.Matrix
}

// capturePageState 在首次场景事件到达时记录页面宽高、内容框与出血框，避免冗余PageHeader解压
// 入参: state 场景遍历图形状态
func (c *xpsSceneConverter) capturePageState(state xpsgo.WalkState) {
	if !c.hasPageState && state.PageWidth > 0 && state.PageHeight > 0 {
		c.hasPageState = true
		c.pageState = state
	}
}

// capturedPageHeader 由已捕获的遍历状态构造轻量PageHeader，空白页无事件时返回nil
// 返回: *xpsgo.PageHeader 页面头信息
func (c *xpsSceneConverter) capturedPageHeader() *xpsgo.PageHeader {
	if !c.hasPageState {
		return nil
	}
	s := c.pageState
	header := &xpsgo.PageHeader{
		Width:  s.PageWidth,
		Height: s.PageHeight,
	}
	if s.PageContentBox.Width > 0 && s.PageContentBox.Height > 0 && (s.PageContentBox.X != 0 || s.PageContentBox.Y != 0 || s.PageContentBox.Width != s.PageWidth || s.PageContentBox.Height != s.PageHeight) {
		header.HasContentBox = true
		header.ContentBox = s.PageContentBox
	}
	if s.PageBleedBox.Width > 0 && s.PageBleedBox.Height > 0 && (s.PageBleedBox.X != 0 || s.PageBleedBox.Y != 0 || s.PageBleedBox.Width != s.PageWidth || s.PageBleedBox.Height != s.PageHeight) {
		header.HasBleedBox = true
		header.BleedBox = s.PageBleedBox
	}
	return header
}

// setPendingImageLink 记录刚由ImageBrush填充绑定的路径链接，避免紧随其后的描边事件重复记链
// 入参: geo 宿主几何指针, uri 链接目标, mat 宿主变换矩阵
func (c *xpsSceneConverter) setPendingImageLink(geo *xpsgo.Geometry, uri string, mat xpsgo.Matrix) {
	c.lastImageLinkGeo = geo
	c.lastImageLinkURI = uri
	c.lastImageLinkMat = mat
}

// clearPendingImageLink 清空待消重的图像路径链接标记
func (c *xpsSceneConverter) clearPendingImageLink() {
	c.lastImageLinkGeo = nil
	c.lastImageLinkURI = ""
	c.lastImageLinkMat = xpsgo.Matrix{}
}

// consumePendingImageLink 判断当前描边路径是否已由前序ImageBrush填充绑定过同一链接，命中时消费标记
// 入参: geo 路径几何指针, uri 链接目标, mat 路径变换矩阵
// 返回: bool 是否应跳过重复链接绑定
func (c *xpsSceneConverter) consumePendingImageLink(geo *xpsgo.Geometry, uri string, mat xpsgo.Matrix) bool {
	matched := c.lastImageLinkGeo != nil && c.lastImageLinkGeo == geo && c.lastImageLinkURI == uri && c.lastImageLinkMat == mat
	c.clearPendingImageLink()
	return matched
}

// xpsCountDrawOps 递归统计元素子树内实际绘制操作次数，达到limit即早停
// 入参: elem XPS视觉元素, limit 计数上限
// 返回: int 绘制操作次数
func xpsCountDrawOps(elem xpsgo.Element, limit int) int {
	if elem == nil || limit <= 0 {
		return 0
	}
	switch v := elem.(type) {
	case *xpsgo.Canvas:
		total := 0
		for _, child := range v.Elements {
			total += xpsCountDrawOps(child, limit-total)
			if total >= limit {
				return limit
			}
		}
		return total
	case *xpsgo.Path:
		if v.Data == nil {
			return 0
		}
		ops := 0
		if v.Fill != nil {
			ops++
		}
		if v.Stroke != nil && v.StrokeThickness > 0 {
			ops++
		}
		return min(ops, limit)
	case *xpsgo.Glyphs:
		if v.Fill == nil {
			return 0
		}
		return 1
	default:
		return 1
	}
}

// visitor 返回绑定当前转换器的xpsgo.SceneVisitor回调集
// 返回: *xpsgo.SceneVisitor 场景访问器
func (c *xpsSceneConverter) visitor() *xpsgo.SceneVisitor {
	return &xpsgo.SceneVisitor{
		EnterPlacement: c.onEnterPlacement,
		EnterGroup:     c.onEnterGroup,
		LeaveGroup:     c.onLeaveGroup,
		Path:           c.onPath,
		Glyphs:         c.onGlyphs,
		Image:          c.onImage,
		Diagnostic:     c.onDiagnostic,
	}
}

// onEnterPlacement 处理拼版纸面源页放置事件，检测缺失水印字体等放置级回退标记
// 入参: ev 放置事件
// 返回: error 严格模式错误
func (c *xpsSceneConverter) onEnterPlacement(ev xpsgo.WalkPlacementEvent) error {
	c.clearPendingImageLink()
	if ev.FallbackReasons&xpsgo.FallbackMissingWatermarkFont != 0 {
		if c.importer.strict {
			return fmt.Errorf("XPS print watermark requires watermark font in strict mode")
		}
		c.importer.addWarning(Diagnostic{
			Document: c.importer.docIndex + 1,
			Page:     c.pageIndex + 1,
			Part:     ev.State.PagePart,
			Element:  "Watermark",
			Message:  "XPS print watermark skipped: watermark font unavailable",
		})
	}
	return nil
}

// commit 将本页收集的全部图形对象原子追加至目标OFD页面
// 返回: error 提交错误
func (c *xpsSceneConverter) commit() error {
	if len(c.objects) == 0 {
		return nil
	}
	val := &editorValidation{Editor: c.importer.editor}
	if err := val.appendOwnedObjects(c.ctx, c.pageIndex, c.objects); err != nil {
		return err
	}
	c.objects = nil
	return nil
}

// onDiagnostic 记录场景遍历过程中产生的非致命诊断信息
// 入参: diag 源诊断信息
func (c *xpsSceneConverter) onDiagnostic(diag xpsgo.Diagnostic) {
	c.importer.addWarning(Diagnostic{
		Document: c.importer.docIndex + 1,
		Page:     c.pageIndex + 1,
		Part:     diag.Part,
		Element:  diag.Element,
		Message:  diag.Message,
	})
}

// onEnterGroup 处理Canvas与VisualBrush隔离组，对需要组混合或带OpacityMask的子树执行局部光栅回退
// 入参: ctx 取消Context, ev 隔离组进入事件
// 返回: error 遍历错误或xpsgo.ErrSkipGroup
func (c *xpsSceneConverter) onEnterGroup(ctx context.Context, ev xpsgo.WalkGroupEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.capturePageState(ev.State)
	c.clearPendingImageLink()
	otherReasons := ev.FallbackReasons &^ xpsgo.FallbackMissingWatermarkFont
	needFallback := ev.State.OpacityMask != nil || (ev.NeedsRasterFallback && (otherReasons != 0 || ev.FallbackReasons == xpsgo.FallbackNone))
	if !needFallback && ev.LocalOpacity < 0.9999 {
		if ev.Kind == xpsgo.WalkGroupCanvas {
			if canvas, ok := ev.Element().(*xpsgo.Canvas); ok && xpsCountDrawOps(canvas, 2) > 1 {
				needFallback = true
			}
		} else if ev.Kind == xpsgo.WalkGroupVisualBrush && ev.Brush != nil && ev.Brush.Visual != nil && xpsCountDrawOps(ev.Brush.Visual, 2) > 1 {
			needFallback = true
		}
	}
	if needFallback {
		if c.importer.strict {
			return fmt.Errorf("XPS isolated group requires raster fallback in strict mode")
		}
		if elem := ev.Element(); elem != nil {
			if err := c.rasterizeElement(ctx, elem, ev.State); err != nil {
				return err
			}
			return xpsgo.ErrSkipGroup
		}
		if ev.Kind == xpsgo.WalkGroupVisualBrush && ev.HostData != nil && ev.Brush != nil {
			brushCopy := *ev.Brush
			brushCopy.Opacity = 1
			hostState := ev.State
			hostState.Matrix = ev.HostMatrix
			tmp := xpsgo.NewPath(ev.HostData)
			tmp.Fill = &brushCopy
			if err := c.rasterizeElement(ctx, tmp, hostState); err != nil {
				return err
			}
			return xpsgo.ErrSkipGroup
		}
	}
	return nil
}

// onLeaveGroup 退出隔离组并检查取消状态
// 入参: ctx 取消Context, ev 隔离组离开事件
// 返回: error 取消错误
func (c *xpsSceneConverter) onLeaveGroup(ctx context.Context, _ xpsgo.WalkGroupEvent) error {
	c.clearPendingImageLink()
	return ctx.Err()
}

// onPath 将XPS路径绘制事件转换为OFD PathObject，支持局部光栅回退与复杂描边展开
// 入参: ctx 取消Context, ev 路径绘制事件
// 返回: error 转换错误
func (c *xpsSceneConverter) onPath(ctx context.Context, ev xpsgo.WalkPathEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.capturePageState(ev.State)
	if ev.Fill == nil && ev.State.NavigateURI != "" && c.consumePendingImageLink(ev.Data, ev.State.NavigateURI, ev.State.Matrix) {
		ev.State.NavigateURI = ""
	} else {
		c.clearPendingImageLink()
	}
	if ev.Data == nil || (ev.Fill == nil && ev.Stroke == nil) {
		return nil
	}
	forceFallback := ev.State.OpacityMask != nil || ev.State.Negative || ev.State.PrintColor.Mode == xpsgo.PrintColorGrayscale || ev.State.PrintColor.Mode == xpsgo.PrintColorMonochrome
	if !forceFallback && ev.NeedsRasterFallback {
		otherReasons := ev.FallbackReasons &^ (xpsgo.FallbackVisualBrushTile | xpsgo.FallbackImageTile | xpsgo.FallbackImageViewbox | xpsgo.FallbackMissingWatermarkFont)
		if otherReasons != 0 || ev.FallbackReasons == xpsgo.FallbackNone {
			forceFallback = true
		}
	}
	if !forceFallback && ev.Fill != nil && ev.Stroke != nil && ev.StrokeThickness > 0 && (ev.LocalOpacity < 0.9999 || ev.State.Opacity < 0.9999) {
		forceFallback = true
	}
	if forceFallback {
		if c.importer.strict {
			return fmt.Errorf("XPS path requires raster fallback in strict mode")
		}
		if elem := ev.Element(); elem != nil {
			return c.rasterizeElement(ctx, elem, ev.State)
		}
	}
	toMM := codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit)
	pageMatrix := codecxps.Multiply(toMM, ev.State.Matrix)
	effMatrix := codecxps.EffectiveMatrix(ev.Data, pageMatrix)
	actions := c.resolveActions(ctx, ev.State)
	strokeEv := ev
	if ev.Fill != nil {
		if _, err := c.emitFilledGeometry(ctx, ev.Data, pageMatrix, ev.Fill, ev.State, ev.State.Opacity, actions, nil); err != nil {
			return err
		}
		actions = nil
		strokeEv.State.NavigateURI = ""
	}
	if strokeEv.Stroke != nil && strokeEv.StrokeThickness > 0 {
		if codecxps.NeedsStrokeOutline(strokeEv, effMatrix) {
			if pathElem, ok := strokeEv.Element().(*xpsgo.Path); ok && pathElem != nil {
				outlined, err := xpsgo.StrokeOutline(ctx, pathElem, strokeEv.State.Matrix, nil)
				if err != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
				} else {
					if outlined == nil || len(outlined.Figures) == 0 {
						if len(actions) > 0 || strokeEv.State.NavigateURI != "" {
							if bounds, ok := codecxps.GeometryBounds(strokeEv.Data, pageMatrix); ok {
								box := xpsRectToBox(bounds)
								clips, emptyClip := c.buildClips(strokeEv.State.Clip, box)
								if !emptyClip {
									if len(actions) == 0 {
										c.deferStreamLinkIfNeeded(strokeEv.State, nil, box, clips)
									} else if abbr, valid := codecxps.GeometryToAbbreviatedData(strokeEv.Data, pageMatrix, box.X, box.Y, false); valid {
										hotspot := c.arena.allocPath()
										hotspot.Boundary = codecxps.FormatNumbers(box.X, box.Y, box.W, box.H)
										hotspot.Fill = c.arena.allocBool(false)
										hotspot.Stroke = c.arena.allocBool(false)
										hotspot.AbbreviatedData = abbr
										hotspot.Actions = actions
										if clips != nil {
											hotspot.Clips = clips
										}
										c.objects = append(c.objects, GraphicObject{Type: "PathObject", PathObject: hotspot})
										c.importer.report.PathObjects++
									}
								}
							}
						}
						return nil
					}
					strokeOnly := *pathElem
					strokeOnly.Fill = nil
					_, err = c.emitFilledGeometry(ctx, outlined, toMM, strokeEv.Stroke, strokeEv.State, strokeEv.State.Opacity, actions, &strokeOnly)
					return err
				}
			}
		}
		return c.emitStrokedPath(ctx, strokeEv, pageMatrix, effMatrix, actions)
	}
	return nil
}

// emitFilledGeometry 将填充几何与画刷输出为OFD PathObject
// 入参: ctx 取消Context, geo XPS几何, pageMatrix 变换到毫米页面坐标的矩阵, brush 填充画刷, state 图形状态, opacity 累计不透明度, actions 附加动作, fallbackElem 画刷光栅回退时的原始元素
// 返回: bool 是否触发整体元素光栅回退, error 转换错误
func (c *xpsSceneConverter) emitFilledGeometry(ctx context.Context, geo *xpsgo.Geometry, pageMatrix xpsgo.Matrix, brush *xpsgo.Brush, state xpsgo.WalkState, opacity float64, actions []Action, fallbackElem xpsgo.Element) (bool, error) {
	bounds, ok := codecxps.GeometryBounds(geo, pageMatrix)
	if !ok {
		return false, nil
	}
	box := xpsRectToBox(bounds)
	abbr, valid := codecxps.GeometryToAbbreviatedData(geo, pageMatrix, box.X, box.Y, true)
	if !valid {
		return false, nil
	}
	fillColor, fallback, err := c.importer.buildBrush(ctx, brush, state, opacity, box)
	if err != nil {
		return false, err
	}
	if fallback {
		if c.importer.strict {
			return false, fmt.Errorf("XPS brush requires raster fallback in strict mode")
		}
		if fallbackElem != nil {
			return true, c.rasterizeElement(ctx, fallbackElem, state)
		}
		return true, c.rasterizePathGeometry(ctx, geo, brush, state)
	}
	if fillColor == nil {
		clips, emptyClip := c.buildClips(state.Clip, box)
		if emptyClip {
			return false, nil
		}
		if len(actions) == 0 {
			c.deferStreamLinkIfNeeded(state, nil, box, clips)
			return false, nil
		}
		hotspot := c.arena.allocPath()
		hotspot.Boundary = codecxps.FormatNumbers(box.X, box.Y, box.W, box.H)
		hotspot.Fill = c.arena.allocBool(false)
		hotspot.Stroke = c.arena.allocBool(false)
		hotspot.AbbreviatedData = abbr
		hotspot.Actions = actions
		if clips != nil {
			hotspot.Clips = clips
		}
		c.objects = append(c.objects, GraphicObject{Type: "PathObject", PathObject: hotspot})
		c.importer.report.PathObjects++
		return false, nil
	}
	clips, emptyClip := c.buildClips(state.Clip, box)
	if emptyClip {
		return false, nil
	}
	pathObj := c.arena.allocPath()
	pathObj.Boundary = codecxps.FormatNumbers(box.X, box.Y, box.W, box.H)
	pathObj.Fill = c.arena.allocBool(true)
	pathObj.Stroke = c.arena.allocBool(false)
	pathObj.FillColor = fillColor
	pathObj.AbbreviatedData = abbr
	pathObj.Actions = actions
	if geo.FillRule == xpsgo.GeometryEvenOdd {
		pathObj.Rule = "Even-Odd"
	}
	if clips != nil {
		pathObj.Clips = clips
	}
	c.deferStreamLinkIfNeeded(state, actions, box, clips)
	c.objects = append(c.objects, GraphicObject{Type: "PathObject", PathObject: pathObj})
	c.importer.report.PathObjects++
	return false, nil
}

// emitStrokedPath 将常规均匀描边路径输出为OFD PathObject
// 入参: ctx 取消Context, ev 路径事件, pageMatrix 页面毫米矩阵, effMatrix 有效几何矩阵, actions 附加动作
// 返回: error 转换错误
func (c *xpsSceneConverter) emitStrokedPath(ctx context.Context, ev xpsgo.WalkPathEvent, pageMatrix, effMatrix xpsgo.Matrix, actions []Action) error {
	bounds, ok := codecxps.GeometryBounds(ev.Data, pageMatrix)
	if !ok {
		return nil
	}
	scale, _ := codecxps.IsUniformScale(effMatrix)
	if scale <= 0 {
		scale = codecxps.MMPerUnit
	}
	lineWidth := ev.StrokeThickness * scale
	pad := lineWidth * max(1.0, ev.StrokeMiterLimit)
	bounds.X -= pad
	bounds.Y -= pad
	bounds.Width += pad * 2
	bounds.Height += pad * 2
	box := xpsRectToBox(bounds)
	abbr, valid := codecxps.GeometryToAbbreviatedData(ev.Data, pageMatrix, box.X, box.Y, false)
	if !valid {
		return nil
	}
	fillColor, fallback, err := c.importer.buildBrush(ctx, ev.Stroke, ev.State, ev.State.Opacity, box)
	if err != nil {
		return err
	}
	if fallback {
		if c.importer.strict {
			return fmt.Errorf("XPS stroke brush requires raster fallback in strict mode")
		}
		if pathElem, ok := ev.Element().(*xpsgo.Path); ok && pathElem != nil {
			strokeOnly := *pathElem
			strokeOnly.Fill = nil
			return c.rasterizeElement(ctx, &strokeOnly, ev.State)
		}
		if elem := ev.Element(); elem != nil {
			return c.rasterizeElement(ctx, elem, ev.State)
		}
		return nil
	}
	if fillColor == nil {
		clips, emptyClip := c.buildClips(ev.State.Clip, box)
		if emptyClip {
			return nil
		}
		if len(actions) == 0 {
			c.deferStreamLinkIfNeeded(ev.State, nil, box, clips)
			return nil
		}
		hotspot := c.arena.allocPath()
		hotspot.Boundary = codecxps.FormatNumbers(box.X, box.Y, box.W, box.H)
		hotspot.Fill = c.arena.allocBool(false)
		hotspot.Stroke = c.arena.allocBool(false)
		hotspot.AbbreviatedData = abbr
		hotspot.Actions = actions
		if clips != nil {
			hotspot.Clips = clips
		}
		c.objects = append(c.objects, GraphicObject{Type: "PathObject", PathObject: hotspot})
		c.importer.report.PathObjects++
		return nil
	}
	clips, emptyClip := c.buildClips(ev.State.Clip, box)
	if emptyClip {
		return nil
	}
	strokeColor := (*StrokeColor)(fillColor)
	pathObj := c.arena.allocPath()
	pathObj.Boundary = codecxps.FormatNumbers(box.X, box.Y, box.W, box.H)
	pathObj.Fill = c.arena.allocBool(false)
	pathObj.Stroke = c.arena.allocBool(true)
	pathObj.StrokeColor = strokeColor
	pathObj.LineWidth = lineWidth
	pathObj.LineWidthSet = true
	pathObj.Cap = codecxps.MapLineCap(ev.StrokeStartLineCap)
	pathObj.Join = codecxps.MapLineJoin(ev.StrokeLineJoin)
	pathObj.AbbreviatedData = abbr
	pathObj.Actions = actions
	if ev.StrokeMiterLimit > 0 {
		pathObj.MiterLimit = ev.StrokeMiterLimit
		pathObj.MiterLimitSet = true
	}
	if len(ev.StrokeDashArray) > 0 {
		scaled := make([]float64, len(ev.StrokeDashArray))
		for i, d := range ev.StrokeDashArray {
			scaled[i] = d * lineWidth
		}
		if len(scaled) == 1 {
			scaled = append(scaled, scaled[0])
		}
		pathObj.DashPattern = codecxps.FormatNumbers(scaled...)
		pathObj.DashPatternSet = true
		if ev.StrokeDashOffset != 0 {
			pathObj.DashOffset = c.arena.allocFloat64(ev.StrokeDashOffset * lineWidth)
		}
	}
	if clips != nil {
		pathObj.Clips = clips
	}
	c.deferStreamLinkIfNeeded(ev.State, actions, box, clips)
	c.objects = append(c.objects, GraphicObject{Type: "PathObject", PathObject: pathObj})
	c.importer.report.PathObjects++
	return nil
}

// buildClips 将XPS多层裁剪路径栈转换为OFD图元Clips节点，空裁剪返回empty为true
// 入参: stack 裁剪路径栈, objBox 宿主对象毫米外接框
// 返回: *Clips OFD裁剪集合, bool 是否裁剪为空
func (c *xpsSceneConverter) buildClips(stack []xpsgo.WalkClip, objBox Box) (*Clips, bool) {
	if len(stack) == 0 {
		return nil, false
	}
	const tol = 1e-4
	toMM := codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit)
	var clips []Clip
	for _, entry := range stack {
		if entry.Geometry == nil {
			continue
		}
		if len(entry.Geometry.Figures) == 0 {
			return nil, true
		}
		mat := codecxps.Multiply(toMM, entry.Matrix)
		if rect, isRect := codecxps.AxisAlignedRect(entry.Geometry, mat); isRect {
			if rect.Width <= 0 || rect.Height <= 0 || rect.X+rect.Width <= objBox.X-tol || rect.Y+rect.Height <= objBox.Y-tol || rect.X >= objBox.X+objBox.W+tol || rect.Y >= objBox.Y+objBox.H+tol {
				return nil, true
			}
			if rect.X <= objBox.X+tol && rect.Y <= objBox.Y+tol && rect.X+rect.Width >= objBox.X+objBox.W-tol && rect.Y+rect.Height >= objBox.Y+objBox.H-tol {
				continue
			}
		}
		clipBounds, hasBounds := codecxps.GeometryBounds(entry.Geometry, mat)
		if !hasBounds || clipBounds.Width <= 0 || clipBounds.Height <= 0 {
			return nil, true
		}
		clipBox := xpsRectToBox(clipBounds)
		abbr, ok := codecxps.GeometryToAbbreviatedData(entry.Geometry, mat, clipBox.X, clipBox.Y, true)
		if !ok {
			return nil, true
		}
		clipPath := PathObject{
			Boundary:        codecxps.FormatNumbers(clipBox.X-objBox.X, clipBox.Y-objBox.Y, clipBox.W, clipBox.H),
			AbbreviatedData: abbr,
		}
		if entry.Geometry.FillRule == xpsgo.GeometryEvenOdd {
			clipPath.Rule = "Even-Odd"
		}
		clips = append(clips, Clip{Area: []ClipArea{{Path: []PathObject{clipPath}}}})
	}
	if len(clips) == 0 {
		return nil, false
	}
	return &Clips{Clip: clips}, false
}

// rasterizeElement 通过SceneSource.RenderElementMapped将复杂元素隔离光栅化为定位精确的OFD图像对象
// 入参: ctx 取消Context, elem XPS视觉元素, state 图形状态
// 返回: error 渲染或编码错误
func (c *xpsSceneConverter) rasterizeElement(ctx context.Context, elem xpsgo.Element, state xpsgo.WalkState) error {
	rendered, err := c.importer.source.RenderElementMapped(ctx, elem, state, &xpsgo.RenderOptions{DPI: c.importer.rasterDPI, Limits: xpsgo.RenderLimits{MaxImagePixels: xpsMaxImagePixels}})
	if err != nil {
		return err
	}
	if rendered == nil || rendered.Image == nil || rendered.Image.Bounds().Empty() || rendered.PageRect.Width <= 0 || rendered.PageRect.Height <= 0 {
		return nil
	}
	var pngBuf bytes.Buffer
	if err := encodePDFPNGContext(ctx, &pngBuf, rendered.Image, pdfImageOpaque(rendered.Image), 1); err != nil {
		return err
	}
	resID, err := c.importer.registerEncodedImage(ctx, pngBuf.Bytes(), rendered.Image)
	if err != nil {
		return err
	}
	box := xpsRectToBox(xpsgo.Rect{
		X:      rendered.PageRect.X * codecxps.MMPerUnit,
		Y:      rendered.PageRect.Y * codecxps.MMPerUnit,
		Width:  rendered.PageRect.Width * codecxps.MMPerUnit,
		Height: rendered.PageRect.Height * codecxps.MMPerUnit,
	})
	actions := c.resolveActions(ctx, state)
	imgObj := c.arena.allocImage()
	imgObj.Boundary = codecxps.FormatNumbers(box.X, box.Y, box.W, box.H)
	imgObj.CTM = codecxps.FormatNumbers(box.W, 0, 0, box.H, 0, 0)
	imgObj.ResourceID = resID
	imgObj.Actions = actions
	c.deferStreamLinkIfNeeded(state, actions, box, nil)
	c.objects = append(c.objects, GraphicObject{Type: "ImageObject", ImageObject: imgObj})
	c.importer.report.ImageObjects++
	return nil
}

// rasterizePathGeometry 构造临时Path节点并执行局部隔离光栅回退
// 入参: ctx 取消Context, geo 路径几何, fill 填充画刷, state 图形状态
// 返回: error 渲染错误
func (c *xpsSceneConverter) rasterizePathGeometry(ctx context.Context, geo *xpsgo.Geometry, fill *xpsgo.Brush, state xpsgo.WalkState) error {
	tmp := xpsgo.NewPath(geo)
	tmp.Fill = fill
	return c.rasterizeElement(ctx, tmp, state)
}

// resolveActions 将元素声明的NavigateURI解析为OFD跳转或外部URI动作列表
// 入参: ctx 取消Context, state 图形状态
// 返回: []Action 动作列表
func (c *xpsSceneConverter) resolveActions(ctx context.Context, state xpsgo.WalkState) []Action {
	if state.NavigateURI == "" {
		return nil
	}
	actions := c.importer.resolveLinkAction(ctx, state.PagePart, state.NavigateURI)
	if len(actions) > 0 {
		c.importer.report.Links += len(actions)
	}
	return actions
}

// deferStreamLinkIfNeeded 在流式导入模式下暂存尚未解析到的前向内部跳转热区，待全流消费后统一回填
// 入参: state 图形状态, actions 当前已解析动作, box 热区毫米外接框, clips 可选裁剪区域
func (c *xpsSceneConverter) deferStreamLinkIfNeeded(state xpsgo.WalkState, actions []Action, box Box, clips *Clips) {
	if !c.importer.collectStreamLinks || state.NavigateURI == "" || len(actions) > 0 || box.W <= 0 || box.H <= 0 {
		return
	}
	c.importer.deferredLinks = append(c.importer.deferredLinks, xpsDeferredStreamLink{
		pageIdx:  c.pageIndex,
		basePart: state.PagePart,
		uri:      state.NavigateURI,
		box:      box,
		clips:    clips,
	})
}

// xpsClampByte 将[0,1]浮点值夹紧量化为0-255字节
// 入参: v 浮点值
// 返回: int 整数通道值
func xpsClampByte(v float64) int {
	if math.IsNaN(v) || v <= 0 {
		return 0
	}
	if v >= 1 {
		return 255
	}
	return int(math.Round(v * 255))
}
