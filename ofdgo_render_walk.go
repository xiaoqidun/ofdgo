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
	"reflect"
	"runtime"
	"strings"
	"sync"

	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
)

// transparentEdgeResult 记录单页内复用的透明补边图像及边距宽度
type transparentEdgeResult struct {
	img image.Image
	pad int
}

// pageImagePrefetchKey 标识页面编译期间并发预解码图像的Context键
type pageImagePrefetchKey struct{}

// pagePrefetchedImage 保存单张并发预解码完成的原始像素
type pagePrefetchedImage struct {
	raw image.Image
}

// pagePrefetchedAlphaKey 标识单页内复用的预解码图像透明变体键
type pagePrefetchedAlphaKey struct {
	path  string
	alpha uint8
}

// pageImagePrefetch 保存当前页面并发预解码与复用的图像资源映射
type pageImagePrefetch struct {
	ready   bool
	byPath  map[string]pagePrefetchedImage
	byAlpha map[pagePrefetchedAlphaKey]image.Image
}

// pageWalkTemplateRenderer 允许后端访问器按需复用模板页编译或序列化缓存
type pageWalkTemplateRenderer interface {
	renderTemplatePage(template *PageContent, offsetX, offsetY float64, pageOrigin *Matrix) (bool, error)
}

// pageWalkObjectSuppressor 允许后端访问器在模板页等非主图层遍历期间抑制对象标记
type pageWalkObjectSuppressor interface {
	beginSuppressObjects()
	endSuppressObjects()
}

// pageWalkTemplateGroup 允许后端访问器为页面直接引用的模板页输出可编辑对象分组
type pageWalkTemplateGroup interface {
	beginTemplateObjects(id string) bool
	endTemplateObjects()
}

// pageWalkCompositeFormRenderer 允许后端访问器按需将复合图元引用直接输出为表单对象
type pageWalkCompositeFormRenderer interface {
	renderCompositeForm(ref *CompositeGraphicUnit, object CompositeObject, matrix Matrix, clip *GeometryPath, references map[*CompositeGraphicUnit]bool) (bool, error)
}

// RenderState 保存对象继承的样式、父变换和页面坐标裁剪，所有引用只读
// Clip为nil表示未提供裁剪，空路径表示完全裁去，单位为毫米
// Hidden表示当前对象或其上层容器不可见，不改变源对象的Visible属性
type RenderState struct {
	Defaults      *DrawParam
	Parent        *Matrix
	BoundaryInCTM bool
	Hidden        bool
	Clip          *GeometryPath
}

// PageVisitor 消费按标准图层顺序展开的对象与印章，源对象和状态只读
// 保留引用时文档也须保持不变，坐标与属性继续遵循OFD语义
// 复合图元的变换、透明度和引用由公共遍历处理，具体对象外观由访问器解释
type PageVisitor interface {
	DrawObject(object *GraphicObject, state RenderState) error
	DrawStamp(stamp Stamp) error
}

// PageGroups 提供可选的对象及注解分组，返回true时配对调用EndObject
// SkipObjects保持不可见复合图元的成员编号，供可编辑矢量输出使用
type PageGroups interface {
	BeginObject(object *GraphicObject) bool
	BeginAnnotation(id string) bool
	EndObject()
	SkipObjects(count int)
}

// PageComposites 可选地接收展开前的复合图元对象，不替代成员遍历
// 状态包含当前图元到页面的完整变换，源对象及状态只读
type PageComposites interface {
	VisitComposite(object *CompositeObject, state RenderState) error
}

// PageAnalysis 控制WalkPage和WalkObject对隐藏内容及裁剪的处理，不影响已构建场景的重放
// 跳过裁剪时RenderState.Clip为空，源对象的裁剪定义不变，叶对象仍由访问器解释
type PageAnalysis interface {
	IncludeHidden() bool
	SkipClips() bool
}

// PageTransparencyGroups 提供可选的离屏透明组隔离，返回true时配对调用EndTransparencyGroup
type PageTransparencyGroups interface {
	BeginTransparencyGroup(alpha uint8) bool
	EndTransparencyGroup()
}

// pageIncludesHidden 查询访问器是否需要分析隐藏内容，不改变渲染器配置
// 入参: visitor 页面访问器
// 返回: bool 是否访问隐藏内容
func pageIncludesHidden(visitor PageVisitor) bool {
	analysis, ok := visitor.(PageAnalysis)
	return ok && analysis.IncludeHidden()
}

// pageSkipsClips 查询访问器是否只需资源和变换，不计算几何裁剪
// 入参: visitor 页面访问器
// 返回: bool 是否跳过裁剪
func pageSkipsClips(visitor PageVisitor) bool {
	analysis, ok := visitor.(PageAnalysis)
	return ok && analysis.SkipClips()
}

// readerMayHavePageAnnotations 快速判定指定页是否可能关联注释，避免无注释页触发整表扫描
// 入参: reader OFD阅读器, pageID 页面标识
// 返回: bool 是否可能存在注释
func readerMayHavePageAnnotations(reader *Reader, pageID string) bool {
	if len(reader.pageAnnotFiles) == 0 && len(reader.annots) == 0 {
		return false
	}
	if _, ok := reader.pageAnnotFiles[pageID]; ok {
		return true
	}
	if _, ok := reader.annots[pageID]; ok {
		return true
	}
	key := editorResourceID(pageID)
	if key == "" {
		return false
	}
	for candidate := range reader.pageAnnotFiles {
		if editorResourceID(candidate) == key {
			return true
		}
	}
	for candidate := range reader.annots {
		if editorResourceID(candidate) == key {
			return true
		}
	}
	return false
}

// readerMayHavePageStamps 快速判定指定页是否可能关联签章，避免无签章页触发整表扫描
// 入参: reader OFD阅读器, pageID 页面标识
// 返回: bool 是否可能存在签章
func readerMayHavePageStamps(reader *Reader, pageID string) bool {
	if len(reader.pendingStamps) == 0 && len(reader.stamps) == 0 {
		return false
	}
	if _, ok := reader.pendingStamps[pageID]; ok {
		return true
	}
	if _, ok := reader.stamps[pageID]; ok {
		return true
	}
	key := editorResourceID(pageID)
	if key == "" {
		return false
	}
	for candidate := range reader.pendingStamps {
		if editorResourceID(candidate) == key {
			return true
		}
	}
	for candidate := range reader.stamps {
		if editorResourceID(candidate) == key {
			return true
		}
	}
	return false
}

// WalkPage 按模板、图层、注解和印章顺序访问页面，不依赖任何绘图库
// 页面背景由调用方处理，文字裁剪可通过几何后端加载字体，图片由访问器按需加载
// 注释与印章按当前页惰性加载，不触发整份文档全量解析
// 入参: page 页面内容, visitor 页面访问器
// 返回: error 遍历或访问器错误
func (r *Renderer) WalkPage(page *PageContent, visitor PageVisitor) error {
	return r.WalkPageContext(context.Background(), page, visitor)
}

// WalkPageContext 按取消上下文以模板、图层、注解和印章顺序访问页面，不依赖任何绘图库
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容, visitor 页面访问器
// 返回: error 遍历、访问器或取消错误
func (r *Renderer) WalkPageContext(ctx context.Context, page *PageContent, visitor PageVisitor) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.compatibility.Validate(); err != nil {
		return err
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	if r.reader != nil && r.reader.doc == nil && r.reader.ofd != nil {
		if _, err := r.reader.docStructureContext(ctx); err != nil {
			return err
		}
	}
	if r.transparentEdges == nil {
		r.transparentEdges = make(map[image.Image]transparentEdgeResult)
		defer func() { r.transparentEdges = nil }()
	}
	defer r.bindPageResources(page)()
	if r.decodeImages && !r.textOnly {
		prefetchPageEncodedImages(ctx, r, page)
	}
	var pageOrigin *Matrix
	var offsetX, offsetY float64
	if box, err := r.PageBoxContext(ctx, page); err == nil {
		if box.X != 0 || box.Y != 0 {
			offsetX, offsetY = -box.X, -box.Y
			shift := TranslationMatrix(offsetX, offsetY)
			pageOrigin = &shift
			if r.patternPage == nil {
				r.patternPage = &shift
				defer func() { r.patternPage = nil }()
			}
		}
		if r.renderingStamp && r.compatibility.TransparentStampBackground && rasterPositive(box.W) && rasterPositive(box.H) {
			prevStampBox := r.stampBox
			prevStampBgPending := r.stampBgPending
			r.stampBox = Box{W: box.W, H: box.H}
			r.stampBgPending = true
			defer func() {
				r.stampBox = prevStampBox
				r.stampBgPending = prevStampBgPending
			}()
		}
	}
	for order := range 3 {
		if r.printing && (r.printContents == "annotations" || r.printContents == "forms") {
			break
		}
		if r.reader != nil && r.reader.doc != nil {
			for _, ref := range page.Template {
				if r.templateOrder(ref) != order {
					continue
				}
				template := r.loadTemplate(ref.TemplateID)
				if template == nil {
					continue
				}
				if err := r.walkTemplatePage(ref.TemplateID, template, offsetX, offsetY, pageOrigin, visitor); err != nil {
					return err
				}
			}
		}
		if err := r.walkLayers(page.Content.Layer, order, pageOrigin, visitor); err != nil {
			return err
		}
	}
	if r.renderAnnotations && r.reader != nil {
		if r.reader.doc != nil || r.reader.ofd != nil {
			if err := r.reader.ensureAnnotationIndexContext(ctx); err != nil {
				return err
			}
		}
		if readerMayHavePageAnnotations(r.reader, page.ID) && (!r.textOnly || readerPageAnnotationsMayHaveText(ctx, r.reader, page.ID)) {
			annotations, err := r.reader.pageAnnotationsContext(ctx, page.ID)
			if err != nil {
				return err
			}
			for _, annotation := range annotations {
				if r.printing && annotation.Print != nil && !*annotation.Print {
					continue
				}
				if r.printing && (r.printContents == "document" && annotation.Subtype != "Widget" || r.printContents == "forms" && annotation.Subtype != "Widget" || r.printContents == "annotations" && annotation.Subtype == "Widget") {
					continue
				}
				if r.printing && annotation.Print == nil && annotation.Parameters != nil {
					for _, parameter := range annotation.Parameters.Parameter {
						if parameter.Name == "PDF.Printable" && (parameter.Value == "true" || parameter.Value == "false") {
							visible := parameter.Value == "true"
							annotation.Visible = &visible
							break
						}
					}
				}
				if annotation.Visible != nil && !*annotation.Visible && !pageIncludesHidden(visitor) {
					continue
				}
				if err := r.walkPageAnnotation(annotation, offsetX, offsetY, visitor); err != nil {
					return err
				}
			}
		}
	}
	if r.printing && (r.printContents == "annotations" || r.printContents == "forms") {
		return nil
	}
	if !r.textOnly && r.reader != nil {
		if err := r.reader.ensureSignatureIndexContext(ctx); err != nil {
			return err
		}
		if readerMayHavePageStamps(r.reader, page.ID) {
			if err := r.reader.ensurePageStampsContext(ctx, page.ID); err != nil {
				return err
			}
			for _, stamp := range r.reader.stamps[r.reader.resolveStampPageID(page.ID)] {
				if err := ctx.Err(); err != nil {
					return err
				}
				stamp.Box.X += offsetX
				stamp.Box.Y += offsetY
				if err := visitor.DrawStamp(stamp); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// WalkObject 访问单个对象或展开复合图元，保留父级裁剪和源对象标识
// 入参: object 源对象, state 继承状态, visitor 页面访问器
// 返回: error 遍历或访问器错误
func (r *Renderer) WalkObject(object *GraphicObject, state RenderState, visitor PageVisitor) error {
	return r.WalkObjectContext(context.Background(), object, state, visitor)
}

// WalkObjectContext 按取消上下文访问单个对象或展开复合图元
// 入参: ctx 取消上下文，nil使用后台上下文, object 源对象, state 继承状态, visitor 页面访问器
// 返回: error 遍历、访问器或取消错误
func (r *Renderer) WalkObjectContext(ctx context.Context, object *GraphicObject, state RenderState, visitor PageVisitor) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	return r.walkObject(object, state, visitor, nil)
}

// walkTemplatePage 访问模板页并在访问器支持时复用其缓存或表单输出
// 入参: templateID 模板标识, template 模板页内容, offsetX 页面视口横偏移, offsetY 页面视口纵偏移, pageOrigin 页面原点变换, visitor 页面访问器
// 返回: error 遍历或访问器错误
func (r *Renderer) walkTemplatePage(templateID string, template *PageContent, offsetX, offsetY float64, pageOrigin *Matrix, visitor PageVisitor) error {
	grouped := false
	if group, ok := visitor.(pageWalkTemplateGroup); ok && !r.renderingTemplate {
		grouped = group.beginTemplateObjects(templateID)
	}
	if grouped {
		defer visitor.(pageWalkTemplateGroup).endTemplateObjects()
	} else if suppressor, ok := visitor.(pageWalkObjectSuppressor); ok {
		suppressor.beginSuppressObjects()
		defer suppressor.endSuppressObjects()
	}
	if hook, ok := visitor.(pageWalkTemplateRenderer); ok {
		handled, err := hook.renderTemplatePage(template, offsetX, offsetY, pageOrigin)
		if handled || err != nil {
			return err
		}
	}
	restoreTpl := r.bindParsedResources(template.pageResources)
	defer restoreTpl()
	prevTpl := r.renderingTemplate
	r.renderingTemplate = true
	defer func() { r.renderingTemplate = prevTpl }()
	for templateOrder := range 3 {
		if err := r.walkLayers(template.Content.Layer, templateOrder, pageOrigin, visitor); err != nil {
			return err
		}
	}
	return nil
}

// readerPageAnnotationsMayHaveText 快速字节探针判定页面注释是否可能包含文本或复合图元，免去纯链接注释XML解码
// 入参: ctx 取消Context, r 文档阅读器, pageID 页面标识
// 返回: bool 是否需要解码注释XML以提取文本
func readerPageAnnotationsMayHaveText(ctx context.Context, r *Reader, pageID string) bool {
	if r == nil {
		return false
	}
	resolvedID := r.resolveAnnotPageID(pageID)
	if r.doc == nil && r.ofd == nil && r.pageAnnotFiles == nil {
		return len(r.annots[resolvedID]) > 0
	}
	if r.pageAnnotsLoaded != nil && (r.pageAnnotsLoaded[resolvedID] || r.pageAnnotsLoaded[pageID]) {
		return len(r.annots[resolvedID]) > 0
	}
	paths := r.pageAnnotFiles[resolvedID]
	if len(paths) == 0 {
		return len(r.annots[resolvedID]) > 0
	}
	for _, annotPath := range paths {
		raw, err := r.readFileViewContext(ctx, annotPath)
		if err != nil {
			return true
		}
		if len(raw) >= 2 && (raw[0] == 0xFE && raw[1] == 0xFF || raw[0] == 0xFF && raw[1] == 0xFE || raw[0] == 0 || raw[1] == 0) {
			return true
		}
		if bytes.Contains(raw, []byte("<!ENTITY")) || bytes.Contains(raw, []byte("TextObject")) || bytes.Contains(raw, []byte("CompositeObject")) {
			return true
		}
	}
	return len(r.annots[resolvedID]) > 0
}

// walkAnnotation 访问独立注解外观并保持分组、定位与外观边界裁剪
// 入参: annotation 注解, visitor 页面访问器
// 返回: error 遍历或访问器错误
func (r *Renderer) walkAnnotation(annotation Annotation, visitor PageVisitor) error {
	return r.walkPageAnnotation(annotation, 0, 0, visitor)
}

// walkPageAnnotation 按页面视口偏移访问注解外观并施加外观边界裁剪
// 入参: annotation 注解, offsetX 横向偏移, offsetY 纵向偏移, visitor 页面访问器
// 返回: error 遍历或访问器错误
func (r *Renderer) walkPageAnnotation(annotation Annotation, offsetX, offsetY float64, visitor PageVisitor) error {
	if annotation.Appearance == nil {
		return nil
	}
	if groups, ok := visitor.(PageGroups); ok && groups.BeginAnnotation(annotation.ID) {
		defer groups.EndObject()
	}
	box, boxErr := ParseBox(annotation.Appearance.Boundary)
	matrix := TranslationMatrix(box.X+offsetX, box.Y+offsetY)
	var clip *GeometryPath
	if !pageSkipsClips(visitor) && strings.TrimSpace(annotation.Appearance.Boundary) != "" && boxErr == nil && box.W > 0 && box.H > 0 {
		var err error
		clip, err = r.geometryExtentClip(box.W, box.H, matrix, nil)
		if err != nil {
			return err
		}
	}
	state := RenderState{Parent: &matrix, BoundaryInCTM: true, Hidden: annotation.Visible != nil && !*annotation.Visible, Clip: clip}
	for object := range annotation.Appearance.objects() {
		if err := r.walkObject(object, state, visitor, nil); err != nil {
			return err
		}
	}
	return nil
}

// walkLayers 按原顺序访问指定层级，不重新排列同类图层
// 入参: layers 图层列表, order 层级顺序, pageOrigin 页面原点变换, visitor 页面访问器
// 返回: error 遍历或访问器错误
func (r *Renderer) walkLayers(layers []Layer, order int, pageOrigin *Matrix, visitor PageVisitor) error {
	for _, layer := range layers {
		if layerOrder(layer.Type) != order {
			continue
		}
		state := RenderState{Defaults: r.drawParamDefaults(layer.DrawParam, nil), Parent: pageOrigin}
		if len(layer.Objects) != 0 {
			for i := range layer.Objects {
				if err := r.walkObject(&layer.Objects[i], state, visitor, nil); err != nil {
					return err
				}
			}
			continue
		}
		for i := range layer.TextObject {
			if err := r.walkObject(&GraphicObject{Type: "TextObject", TextObject: &layer.TextObject[i]}, state, visitor, nil); err != nil {
				return err
			}
		}
		for i := range layer.PathObject {
			if err := r.walkObject(&GraphicObject{Type: "PathObject", PathObject: &layer.PathObject[i]}, state, visitor, nil); err != nil {
				return err
			}
		}
		for i := range layer.ImageObject {
			if err := r.walkObject(&GraphicObject{Type: "ImageObject", ImageObject: &layer.ImageObject[i]}, state, visitor, nil); err != nil {
				return err
			}
		}
		for i := range layer.CompositeObject {
			if err := r.walkObject(&GraphicObject{Type: "CompositeObject", CompositeObject: &layer.CompositeObject[i]}, state, visitor, nil); err != nil {
				return err
			}
		}
		for i := range layer.PageBlock {
			var walkErr error
			yieldPageBlockPtrs(&layer.PageBlock[i], nil, func(object *GraphicObject) bool {
				walkErr = r.walkObject(object, state, visitor, nil)
				return walkErr == nil
			})
			if walkErr != nil {
				return walkErr
			}
		}
	}
	return nil
}

// pageBlockObjectCount 递归统计页块列表中的图形对象总数
// 入参: blocks 页块列表
// 返回: int 图形对象总数
func pageBlockObjectCount(blocks []PageBlock) int {
	count := 0
	for _, block := range blocks {
		if len(block.Objects) != 0 {
			count += len(block.Objects)
			continue
		}
		count += len(block.TextObject) + len(block.PathObject) + len(block.ImageObject) + len(block.CompositeObject) + pageBlockObjectCount(block.PageBlock)
	}
	return count
}

// walkObject 访问对象并传递当前资源引用链
// 入参: object 源对象, state 继承状态, visitor 页面访问器, references 当前资源引用链
// 返回: error 遍历或访问器错误
func (r *Renderer) walkObject(object *GraphicObject, state RenderState, visitor PageVisitor, references map[*CompositeGraphicUnit]bool) error {
	if r.pageContext != nil {
		if err := r.pageContext.Err(); err != nil {
			return err
		}
	}
	if pageSkipsClips(visitor) {
		state.Clip = nil
	}
	switch object.Type {
	case "TextObject":
		state.Hidden = state.Hidden || object.TextObject.Visible != nil && !*object.TextObject.Visible
		if !state.Hidden && r.stampBgPending {
			r.stampBgPending = false
		}
	case "PathObject":
		state.Hidden = state.Hidden || object.PathObject.Visible != nil && !*object.PathObject.Visible
		if !state.Hidden && r.stampBgPending {
			r.stampBgPending = false
			if r.isStampWhiteBackgroundRect(*object.PathObject, state) {
				return nil
			}
		}
	case "ImageObject":
		state.Hidden = state.Hidden || object.ImageObject.Visible != nil && !*object.ImageObject.Visible
		if !state.Hidden && r.stampBgPending {
			r.stampBgPending = false
		}
	case "CompositeObject":
		if groups, ok := visitor.(PageGroups); ok && groups.BeginObject(object) {
			defer groups.EndObject()
		}
		return r.walkComposite(*object.CompositeObject, state, visitor, references)
	default:
		return fmt.Errorf("unsupported graphic object %q", object.Type)
	}
	if groups, ok := visitor.(PageGroups); ok && groups.BeginObject(object) {
		defer groups.EndObject()
	}
	return visitor.DrawObject(object, state)
}

// isStampWhiteBackgroundRect 判断首个可见路径是否为覆盖整页印章区域的纯白不透明无描边矩形背景
// 入参: obj 路径对象, state 继承状态
// 返回: bool 是否应跳过该白色背景矩形
func (r *Renderer) isStampWhiteBackgroundRect(obj PathObject, state RenderState) bool {
	if !rasterPositive(r.stampBox.W) || !rasterPositive(r.stampBox.H) || obj.Clips != nil || state.Clip != nil {
		return false
	}
	shouldFill := obj.Fill != nil && *obj.Fill
	shouldStroke := obj.Stroke == nil || *obj.Stroke
	if !shouldFill || shouldStroke {
		return false
	}
	var fill *FillColor
	if state.Defaults != nil && state.Defaults.FillColor != nil {
		fill = state.Defaults.FillColor
	}
	if obj.DrawParam != "" {
		if dp := r.getDrawParam(obj.DrawParam, nil); dp != nil && dp.FillColor != nil {
			fill = dp.FillColor
		}
	}
	if obj.FillColor != nil {
		fill = obj.FillColor
	}
	if fill == nil || fill.Pattern != nil || fill.AxialShd != nil || fill.RadialShd != nil || fill.GouraudShd != nil || fill.LaGouraudShd != nil {
		return false
	}
	resolved := r.parseFillColor(withFillAlpha(fill, obj.Alpha))
	if resolved == nil {
		return false
	}
	cr, cg, cb, ca := resolved.RGBA()
	if cr != 0xffff || cg != 0xffff || cb != 0xffff || ca != 0xffff {
		return false
	}
	path, err := ParseGeometryPath(obj.AbbreviatedData)
	if err != nil {
		return false
	}
	matrix, _ := renderObjectMatrix(obj.Boundary, NewMatrix(obj.CTM), state)
	transformed, err := path.Transform(matrix)
	if err != nil {
		return false
	}
	rect, ok := geometryRectangleBounds(transformed)
	if !ok {
		return false
	}
	x0 := max(0.0, rect.X)
	y0 := max(0.0, rect.Y)
	x1 := min(r.stampBox.W, rect.X+rect.W)
	y1 := min(r.stampBox.H, rect.Y+rect.H)
	if x1 <= x0 || y1 <= y0 {
		return false
	}
	return (x1-x0)*(y1-y0) >= 0.99*r.stampBox.W*r.stampBox.H
}

// walkComposite 展开复合图元的资源、成员与透明度，不修改共享资源
// 入参: object 复合图元对象, state 继承状态, visitor 页面访问器, references 当前资源引用链
// 返回: error 几何或访问器错误
func (r *Renderer) walkComposite(object CompositeObject, state RenderState, visitor PageVisitor, references map[*CompositeGraphicUnit]bool) error {
	state.Hidden = state.Hidden || object.Visible != nil && !*object.Visible
	if state.Hidden && !pageIncludesHidden(visitor) {
		if groups, ok := visitor.(PageGroups); ok {
			count := 0
			if object.ResourceID != "" {
				if unit := r.compositeDefinition(object.ResourceID); unit != nil {
					if len(unit.Objects) != 0 {
						count = len(unit.Objects)
					} else {
						count = len(unit.TextObject) + len(unit.PathObject) + len(unit.ImageObject) + len(unit.CompositeObject) + pageBlockObjectCount(unit.PageBlock)
					}
				}
			}
			groups.SkipObjects(count)
		}
		return nil
	}
	box, _ := ParseBox(object.Boundary)
	boundary := TranslationMatrix(box.X, box.Y)
	if state.Parent != nil {
		boundary = state.Parent.Multiply(boundary)
	}
	matrix := boundary.Multiply(NewMatrix(object.CTM))
	if pageSkipsClips(visitor) {
		state.Clip = nil
	} else {
		var err error
		if object.Boundary != "" {
			state.Clip, err = r.geometryExtentClip(box.W, box.H, boundary, state.Clip)
			if err != nil {
				return err
			}
		}
		clips, clipMatrix := object.Clips, matrix
		if !clips.usesObjectMatrix() {
			clipMatrix = boundary
		}
		if clips != nil {
			geometry, err := r.Geometry()
			if err != nil {
				return err
			}
			state.Clip, err = geometry.Clip(r, clips, clipMatrix, state.Clip)
			if err != nil {
				return err
			}
		}
	}
	state.Defaults = r.compositeObjectDefaults(object, state.Defaults)
	state.Parent = &matrix
	if composites, ok := visitor.(PageComposites); ok {
		if err := composites.VisitComposite(&object, state); err != nil {
			return err
		}
	}
	state.BoundaryInCTM = true
	if object.ResourceID == "" {
		return nil
	}
	ref := r.compositeDefinition(object.ResourceID)
	if ref == nil {
		return nil
	}
	if references[ref] {
		return fmt.Errorf("cyclic composite resource %q", object.ResourceID)
	}
	if r.pageText == nil && !r.textOnly && !state.Hidden && state.Defaults == nil {
		if hook, ok := visitor.(pageWalkCompositeFormRenderer); ok && ref.Width > 0 && ref.Height > 0 {
			handled, err := hook.renderCompositeForm(ref, object, matrix, state.Clip, references)
			if handled || err != nil {
				return err
			}
		}
	}
	if !pageSkipsClips(visitor) {
		var err error
		state.Clip, err = r.compositeExtentClip(*ref, matrix, state.Clip)
		if err != nil {
			return err
		}
	}
	useGroup := false
	if object.Alpha != nil {
		alpha := clampColor(*object.Alpha)
		if alpha < 255 && r.compositeUnitObjectCount(*ref, references) > 1 {
			if tg, ok := visitor.(PageTransparencyGroups); ok && tg.BeginTransparencyGroup(uint8(alpha)) {
				useGroup = true
				defer tg.EndTransparencyGroup()
			}
		}
	}
	if references == nil {
		references = make(map[*CompositeGraphicUnit]bool)
	}
	references[ref] = true
	defer delete(references, ref)
	for member := range ref.objects() {
		if !useGroup {
			member = mergeGraphicObjectAlpha(member, object.Alpha)
		}
		if err := r.walkObject(&member, state, visitor, references); err != nil {
			return err
		}
	}
	return nil
}

// compositeUnitObjectCount 估算复合图元资源展开后的可见子图元数量，超过1即提前返回
// 入参: unit 复合图元资源, references 当前资源引用链
// 返回: int 截断至2的子图元计数
func (r *Renderer) compositeUnitObjectCount(unit CompositeGraphicUnit, references map[*CompositeGraphicUnit]bool) int {
	count := 0
	var visit func(current CompositeGraphicUnit, seen map[*CompositeGraphicUnit]bool)
	visit = func(current CompositeGraphicUnit, seen map[*CompositeGraphicUnit]bool) {
		if count > 1 {
			return
		}
		for member := range current.objects() {
			switch member.Type {
			case "CompositeObject":
				if member.CompositeObject.ResourceID != "" {
					if ref := r.compositeDefinition(member.CompositeObject.ResourceID); ref != nil && !references[ref] && !seen[ref] {
						if seen == nil {
							seen = make(map[*CompositeGraphicUnit]bool)
						}
						seen[ref] = true
						visit(*ref, seen)
						delete(seen, ref)
					}
				}
			default:
				count++
			}
			if count > 1 {
				return
			}
		}
	}
	visit(unit, nil)
	return count
}

// compositeExtentClip 按矢量资源尺寸裁剪内容，资源裁剪随实例变换
// 入参: object 矢量资源, matrix 资源到页面矩阵, parent 父裁剪
// 返回: *GeometryPath 页面裁剪, error 尺寸或几何错误
func (r *Renderer) compositeExtentClip(object CompositeGraphicUnit, matrix Matrix, parent *GeometryPath) (*GeometryPath, error) {
	if !object.extentSet && object.Width == 0 && object.Height == 0 {
		return parent, nil
	}
	return r.geometryExtentClip(object.Width, object.Height, matrix, parent)
}

// geometryExtentClip 按给定坐标系限制宽高并与父裁剪求交
// 入参: width 宽度, height 高度, matrix 到页面矩阵, parent 父裁剪
// 返回: *GeometryPath 页面裁剪, error 尺寸或几何错误
func (r *Renderer) geometryExtentClip(width, height float64, matrix Matrix, parent *GeometryPath) (*GeometryPath, error) {
	if !finite(width) || !finite(height) || width < 0 || height < 0 {
		return nil, fmt.Errorf("invalid clipping dimensions")
	}
	if width == 0 || height == 0 {
		return new(GeometryPath), nil
	}
	geometry, err := r.Geometry()
	if err != nil {
		return nil, err
	}
	clip, err := geometry.Transform(geometryRectangle(Box{W: width, H: height}), matrix)
	if err != nil {
		return nil, err
	}
	if parent != nil {
		clip, err = clipGeometry(geometry, clip, parent)
		if err != nil {
			return nil, err
		}
	}
	return &clip, nil
}

// isPointerImage 判断图像实现是否为可安全按身份比较的指针类型
// 入参: img 图像对象
// 返回: bool 是否为指针图像
func isPointerImage(img image.Image) bool {
	switch img.(type) {
	case nil:
		return false
	case *image.RGBA, *image.NRGBA, *image.YCbCr, *image.Gray, *image.Paletted, *image.NRGBA64, *image.RGBA64, *image.CMYK, *image.Alpha, *EncodedImage:
		return true
	default:
		return reflect.ValueOf(img).Kind() == reflect.Pointer
	}
}

// cachedTransparentEdge 按源图像指针在单页内缓存透明补边结果，避免重复全图扫描
// 入参: ctx 取消Context, cache 页内补边缓存指针, img 源图像
// 返回: image.Image 补边后图像, int 补边像素数, error 解码或取消错误
func cachedTransparentEdge(ctx context.Context, cache *map[image.Image]transparentEdgeResult, img image.Image) (image.Image, int, error) {
	cacheable := cache != nil && isPointerImage(img)
	if cacheable && *cache != nil {
		if entry, ok := (*cache)[img]; ok {
			return entry.img, entry.pad, nil
		}
	}
	unwrapped := unwrapEncodedImage(img)
	padded, pad, err := baseimage.WithTransparentEdge(ctx, unwrapped)
	if err != nil {
		return nil, 0, err
	}
	if padded == unwrapped {
		padded = img
	} else {
		padded = wrapEncodedImage(padded)
	}
	if cacheable {
		if *cache == nil {
			*cache = make(map[image.Image]transparentEdgeResult)
		}
		(*cache)[img] = transparentEdgeResult{img: padded, pad: pad}
	}
	return padded, pad, nil
}

// prefetchPageEncodedImages 在页面光栅编译前去重并并发预解码惰性编码图像及透明补边结果
// 入参: ctx 取消Context, r 渲染器, page 页面内容
func prefetchPageEncodedImages(ctx context.Context, r *Renderer, page *PageContent) {
	if r == nil || r.reader == nil || page == nil || !r.decodeImages || r.textOnly {
		return
	}
	pf, ok := ctx.Value(pageImagePrefetchKey{}).(*pageImagePrefetch)
	if !ok || pf == nil || pf.ready {
		return
	}
	pf.ready = true
	type prefetchItem struct {
		path   string
		enc    *baseimage.EncodedImage
		source image.Image
		padded image.Image
		pad    int
		hasEdg bool
	}
	var pending []prefetchItem
	pathCount := make(map[string]int)
	hasReused := false
	inStack := make(map[string]bool)
	addResource := func(id string) {
		if id == "" {
			return
		}
		resolved, ok := r.reader.resolveResPathScoped(r.pageResources, id)
		if !ok {
			return
		}
		cleanPath := cleanPackagePath(r.reader.ResPath(resolved))
		pathCount[cleanPath]++
		if pathCount[cleanPath] > 1 {
			hasReused = true
			return
		}
		if len(pending) >= 64 {
			return
		}
		img, err := r.ImageResource(id)
		if err != nil {
			return
		}
		if enc, ok := unwrapEncodedImage(img).(*baseimage.EncodedImage); ok {
			pending = append(pending, prefetchItem{path: cleanPath, enc: enc})
		}
	}
	var walkSeq func(seq func(func(GraphicObject) bool))
	walkSeq = func(seq func(func(GraphicObject) bool)) {
		for obj := range seq {
			switch obj.Type {
			case "ImageObject":
				imgObj := obj.ImageObject
				if imgObj.Visible != nil && !*imgObj.Visible || imgObj.ImageMask != "" {
					continue
				}
				primary := imgObj.ResourceID
				if imgObj.Substitution != "" && !sameResourceID(imgObj.Substitution, imgObj.ResourceID) && (r.printing || r.dpi >= 300) {
					primary = imgObj.Substitution
				}
				addResource(primary)
			case "CompositeObject":
				id := obj.CompositeObject.ResourceID
				if id == "" || inStack[id] {
					continue
				}
				inStack[id] = true
				if unit := r.compositeDefinition(id); unit != nil {
					walkSeq(unit.objects())
				}
				delete(inStack, id)
			}
		}
	}
	for i := range page.Content.Layer {
		walkSeq(func(yield func(GraphicObject) bool) {
			for _, obj := range page.Content.Layer[i].Objects {
				if !yield(obj) {
					return
				}
			}
		})
	}
	if r.reader.doc != nil {
		for _, ref := range page.Template {
			if tpl := r.loadTemplate(ref.TemplateID); tpl != nil {
				restoreTpl := r.bindParsedResources(tpl.pageResources)
				for i := range tpl.Content.Layer {
					walkSeq(func(yield func(GraphicObject) bool) {
						for _, obj := range tpl.Content.Layer[i].Objects {
							if !yield(obj) {
								return
							}
						}
					})
				}
				restoreTpl()
			}
		}
	}
	if len(pending) == 0 || (len(pending) == 1 && !hasReused) {
		return
	}
	decodeOne := func(idx int) {
		if ctx.Err() != nil {
			return
		}
		decoded, err := pending[idx].enc.ImageContext(ctx)
		if err != nil || decoded == nil {
			return
		}
		pending[idx].source = decoded
		padded, pad, err := baseimage.WithTransparentEdge(ctx, decoded)
		if err != nil {
			return
		}
		pending[idx].hasEdg = true
		if padded == decoded {
			pending[idx].padded, pending[idx].pad = decoded, 0
		} else {
			pending[idx].padded, pending[idx].pad = wrapEncodedImage(padded), pad
		}
	}
	workers := min(runtime.GOMAXPROCS(0), 8, len(pending))
	if workers <= 1 {
		for i := range pending {
			decodeOne(i)
		}
	} else {
		jobs := make(chan int, len(pending))
		for i := range pending {
			jobs <- i
		}
		close(jobs)
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for idx := range jobs {
					decodeOne(idx)
				}
			})
		}
		wg.Wait()
	}
	pf.byPath = make(map[string]pagePrefetchedImage, len(pending))
	for i := range pending {
		item := pending[i]
		if item.source != nil {
			pf.byPath[item.path] = pagePrefetchedImage{raw: item.source}
			if r.transparentEdges != nil && item.hasEdg && isPointerImage(item.source) {
				r.transparentEdges[item.source] = transparentEdgeResult{img: item.padded, pad: item.pad}
			}
		}
	}
}
