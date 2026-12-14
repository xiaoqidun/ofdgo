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
	"context"
	"fmt"
	"slices"
)

// 场景遍历的绘制、分组及跳过指令
const (
	sceneObject sceneCommandKind = iota
	sceneStamp
	sceneBeginObject
	sceneBeginAnnotation
	sceneEnd
	sceneSkip
	sceneBeginTransparencyGroup
	sceneEndTransparencyGroup
)

// ObjectContour 页面坐标中的填充轮廓，Path为SVG路径，EvenOdd表示奇偶填充
type ObjectContour struct {
	Path    string `json:"path"`
	EvenOdd bool   `json:"evenOdd,omitempty"`
}

// annotationMeasurement 按注解绘制顺序收集对象范围和轮廓
type annotationMeasurement struct {
	renderer *Renderer
	result   ObjectMeasurement
}

// PageScene 保存后端无关的页面语义与绘制顺序，不提前展开文字或重新编码图片
// 场景借用源页面及资源的只读引用，编辑文档后应重新构建
type PageScene struct {
	Source      *PageContent
	Box         Box
	renderer    *Renderer
	patternPage *Matrix
	commands    []sceneCommand
}

// sceneCommand 保存叶子对象、签章或嵌套分组事件
type sceneCommand struct {
	kind          sceneCommandKind
	object        *GraphicObject
	state         RenderState
	stamp         Stamp
	annotation    string
	count         int
	alpha         uint8
	pageResources []*parsedRes
}

// sceneTransparencyState 记录场景重放期间透明组开启状态与待回退透明度
type sceneTransparencyState struct {
	active bool
	alpha  uint8
}

// sceneCommandKind 区分场景中的绘制和分组事件
type sceneCommandKind uint8

// sceneRecorder 收集公共遍历事件，不解释绘制外观
type sceneRecorder PageScene

// closeSceneGroups 在访问器失败时配对结束已建立的分组
// 入参: groups 分组访问器, stack 分组状态
func closeSceneGroups(groups PageGroups, stack []bool) {
	for i := len(stack) - 1; i >= 0; i-- {
		if stack[i] {
			groups.EndObject()
		}
	}
}

// closeSceneTransparencyGroups 在访问器失败时配对结束已建立的透明组
// 入参: groups 透明组访问器, stack 透明组状态
func closeSceneTransparencyGroups(groups PageTransparencyGroups, stack []sceneTransparencyState) {
	for i := len(stack) - 1; i >= 0; i-- {
		if stack[i].active {
			groups.EndTransparencyGroup()
		}
	}
}

// RenderPage 编译页面为与绘图库无关的只读绘制数据
// 入参: page 页面内容
// 返回: *RasterPage 绘制页面, error 错误信息
func (r *Renderer) RenderPage(page *PageContent) (*RasterPage, error) {
	return r.RenderPageContext(context.Background(), page)
}

// RenderPageContext 按取消上下文编译页面为与绘图库无关的只读绘制数据
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容
// 返回: *RasterPage 绘制页面, error 编译或取消错误
func (r *Renderer) RenderPageContext(ctx context.Context, page *PageContent) (*RasterPage, error) {
	return r.CompilePageContext(ctx, page)
}

// PageBox 获取页面物理区域
// 入参: page 页面内容
// 返回: Box 区域, error 错误信息
func (r *Renderer) PageBox(page *PageContent) (Box, error) {
	return r.PageBoxContext(context.Background(), page)
}

// PageBoxContext 按取消上下文获取页面物理区域
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容
// 返回: Box 区域, error 读取或取消错误
func (r *Renderer) PageBoxContext(ctx context.Context, page *PageContent) (Box, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Box{}, err
	}
	area := page.Area
	if r != nil && r.reader != nil {
		if r.reader.doc == nil && r.reader.ofd != nil {
			_, _ = r.reader.docStructureContext(ctx)
		}
		var err error
		area, err = r.reader.resolvePageAreaContext(ctx, page.Area, page.Template)
		if err != nil {
			return Box{}, err
		}
	}
	return parsePageAreaBox(area)
}

// PageLinks 获取页面、模板和可见注释中图元的点击动作，保留复杂区域和组合图元
// 入参: page 页面内容
// 返回: []PageLink 页面链接, error 错误信息
func (r *Renderer) PageLinks(page *PageContent) ([]PageLink, error) {
	return r.PageLinksContext(context.Background(), page)
}

// PageLinksByIndexContext 按零起始页索引以零拷贝只读路径获取页面、模板和可见注释中图元的点击动作
// 入参: ctx 取消上下文，nil使用后台上下文, pageIndex 零起始页面索引
// 返回: []PageLink 页面链接, error 索引、读取或取消错误
func (r *Renderer) PageLinksByIndexContext(ctx context.Context, pageIndex int) ([]PageLink, error) {
	if r == nil || r.reader == nil {
		return nil, fmt.Errorf("renderer is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	page, err := r.reader.readPageContentByIndexReadOnly(ctx, pageIndex, false)
	if err != nil {
		return nil, err
	}
	return r.PageLinksContext(ctx, page)
}

// PageLinksContext 按取消上下文获取页面、模板和可见注释中图元的点击动作
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容
// 返回: []PageLink 页面链接, error 读取或取消错误
func (r *Renderer) PageLinksContext(ctx context.Context, page *PageContent) ([]PageLink, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	if r.reader != nil && r.reader.doc == nil && r.reader.ofd != nil {
		if _, err := r.reader.docStructureContext(ctx); err != nil {
			return nil, err
		}
	}
	defer r.bindPageResources(page)()
	var annotations []Annotation
	if r.renderAnnotations && r.reader != nil {
		var err error
		annotations, err = r.reader.pageAnnotationsContext(ctx, page.ID)
		if err != nil {
			return nil, err
		}
	}
	sources := r.pageActionSources(page)
	if r.renderAnnotations && len(annotations) > 0 {
		if r.printing {
			filtered := make([]Annotation, 0, len(annotations))
			for _, annot := range annotations {
				if annot.Print != nil && !*annot.Print {
					continue
				}
				filtered = append(filtered, annot)
			}
			annotations = filtered
		}
		sources = append(sources, r.annotationActionSources(page, annotations)...)
	}
	sources = r.translateActionSources(page, sources)
	return r.sourceLinks(sources, "CLICK")
}

// DocumentOpenLinks 获取文档打开动作的有序目标，不执行动作
// 返回: []PageLink 动作目标, error 文档解析错误
func (r *Renderer) DocumentOpenLinks() ([]PageLink, error) {
	return r.DocumentOpenLinksContext(context.Background())
}

// DocumentOpenLinksContext 按取消上下文获取文档打开动作的有序目标，不执行动作
// 入参: ctx 取消上下文，nil使用后台上下文
// 返回: []PageLink 动作目标, error 文档解析或取消错误
func (r *Renderer) DocumentOpenLinksContext(ctx context.Context) ([]PageLink, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	doc, err := r.reader.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	return r.sourceLinks([]actionSource{{Actions: doc.Actions}}, "DO")
}

// PageOpenLinks 获取页面及模板打开动作的有序目标，不遍历图元或执行动作
// 入参: page 页面内容
// 返回: []PageLink 动作目标, error 目标解析错误
func (r *Renderer) PageOpenLinks(page *PageContent) ([]PageLink, error) {
	return r.PageOpenLinksContext(context.Background(), page)
}

// PageOpenLinksByIndexContext 按零起始页索引以零拷贝只读路径获取页面及模板打开动作的有序目标
// 入参: ctx 取消上下文，nil使用后台上下文, pageIndex 零起始页面索引
// 返回: []PageLink 动作目标, error 索引、目标解析或取消错误
func (r *Renderer) PageOpenLinksByIndexContext(ctx context.Context, pageIndex int) ([]PageLink, error) {
	if r == nil || r.reader == nil {
		return nil, fmt.Errorf("renderer is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	page, err := r.reader.readPageContentByIndexReadOnly(ctx, pageIndex, false)
	if err != nil {
		return nil, err
	}
	return r.PageOpenLinksContext(ctx, page)
}

// PageOpenLinksContext 按取消上下文获取页面及模板打开动作的有序目标
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容
// 返回: []PageLink 动作目标, error 目标解析或取消错误
func (r *Renderer) PageOpenLinksContext(ctx context.Context, page *PageContent) ([]PageLink, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	if r.reader != nil && r.reader.doc == nil && r.reader.ofd != nil {
		if _, err := r.reader.docStructureContext(ctx); err != nil {
			return nil, err
		}
	}
	defer r.bindPageResources(page)()
	return r.sourceLinks(r.pageOpenActionSources(page), "PO")
}

// OutlineLinks 获取目录节点的有序动作目标，不执行动作
// 入参: path 从根节点开始的各级索引
// 返回: []PageLink 动作目标，不包含页面点击区域, error 目录路径或解析错误
func (r *Renderer) OutlineLinks(path []int) ([]PageLink, error) {
	return r.OutlineLinksContext(context.Background(), path)
}

// OutlineLinksContext 按取消上下文获取目录节点的有序动作目标，不执行动作
// 入参: ctx 取消上下文，nil使用后台上下文, path 从根节点开始的各级索引
// 返回: []PageLink 动作目标，不包含页面点击区域, error 目录路径、解析或取消错误
func (r *Renderer) OutlineLinksContext(ctx context.Context, path []int) ([]PageLink, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	doc, err := r.reader.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	if len(path) == 0 {
		return nil, fmt.Errorf("empty outline path")
	}
	nodes := doc.Outlines.OutlineElem
	var node OutlineElem
	for _, index := range path {
		if index < 0 || index >= len(nodes) {
			return nil, fmt.Errorf("invalid outline index: %d", index)
		}
		node = nodes[index]
		nodes = node.OutlineElem
	}
	return r.sourceLinks([]actionSource{{Actions: node.Actions}}, "")
}

// RenderPageByIndex 按索引渲染页面
// 入参: index 页面索引，从0开始
// 返回: *RasterPage 绘制页面, error 错误信息
func (r *Renderer) RenderPageByIndex(index int) (*RasterPage, error) {
	return r.RenderPageByIndexContext(context.Background(), index)
}

// RenderPageByIndexContext 按取消上下文与索引渲染页面
// 入参: ctx 取消上下文，nil使用后台上下文, index 页面索引，从0开始
// 返回: *RasterPage 绘制页面, error 读取、编译或取消错误
func (r *Renderer) RenderPageByIndexContext(ctx context.Context, index int) (*RasterPage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var page *PageContent
	var err error
	if r.OnPageText != nil {
		page, err = r.reader.PageContentByIndexContext(ctx, index)
	} else {
		page, err = r.reader.readPageContentByIndexReadOnly(ctx, index, false)
	}
	if err != nil {
		return nil, err
	}
	return r.RenderPageContext(ctx, page)
}

// ObjectBounds 获取文字、路径、图片或复合对象在页面坐标中的轴对齐范围，不修改对象
// 文字采用字形范围，路径包含描边与裁剪，图片采用裁剪后的几何范围，不解码像素或排除透明像素
// 底纹按填充或描边轮廓度量，不展开图案单元
// 不应用页面边界或父级变换；无可见范围时返回零值，不支持的对象类型返回错误
// 入参: object 图形对象, drawParam 图层绘制参数标识，无继承时为空
// 返回: Box 毫米坐标范围, error 错误信息
func (r *Renderer) ObjectBounds(object GraphicObject, drawParam string) (Box, error) {
	return r.ObjectBoundsContext(context.Background(), object, drawParam)
}

// ObjectBoundsContext 按取消上下文获取对象在页面坐标中的轴对齐范围，不修改对象
// 入参: ctx 取消上下文，nil使用后台上下文, object 图形对象, drawParam 图层绘制参数标识，无继承时为空
// 返回: Box 毫米坐标范围, error 度量或取消错误
func (r *Renderer) ObjectBoundsContext(ctx context.Context, object GraphicObject, drawParam string) (Box, error) {
	result, err := r.MeasureObjectContext(ctx, object, MeasureOptions{Defaults: r.drawParamDefaults(drawParam, nil)})
	return result.Bounds, err
}

// AnnotationGeometry 获取注解外观的实际内容轮廓，不将Appearance容器边界视为绘制内容
// 链接保留透明对象定义的交互区域，图片按几何范围度量而不解码透明像素
// 入参: annotation 注解
// 返回: Box 页面范围, []ObjectContour 命中轮廓, error 错误信息
func (r *Renderer) AnnotationGeometry(annotation Annotation) (Box, []ObjectContour, error) {
	return r.AnnotationGeometryContext(context.Background(), annotation)
}

// AnnotationGeometryContext 按取消上下文获取注解外观的实际内容轮廓
// 入参: ctx 取消上下文，nil使用后台上下文, annotation 注解
// 返回: Box 页面范围, []ObjectContour 命中轮廓, error 度量或取消错误
func (r *Renderer) AnnotationGeometryContext(ctx context.Context, annotation Annotation) (Box, []ObjectContour, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Box{}, nil, err
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	measurement := &annotationMeasurement{renderer: r}
	if err := r.walkAnnotation(annotation, measurement); err != nil {
		return Box{}, nil, err
	}
	box, contours := measurement.result.Bounds, measurement.result.Contours
	for _, source := range r.annotationActionSources(nil, []Annotation{annotation}) {
		for _, action := range source.Actions {
			if action.Event != "CLICK" {
				continue
			}
			region, path, err := r.actionLinkRegion(source, action)
			if err != nil {
				return Box{}, nil, err
			}
			if region.W <= 0 || region.H <= 0 {
				continue
			}
			if path == "" {
				path = fmt.Sprintf("M%g %gH%gV%gH%gZ", region.X, region.Y, region.X+region.W, region.Y+region.H, region.X)
			}
			box = unionTextBox(box, region)
			contours = append(contours, ObjectContour{Path: path})
		}
	}
	return box, contours, nil
}

// ObjectContours 获取路径、图片或复合对象的实际绘制区域，包含描边、虚线、变换及对象裁剪
// 图片不解码像素，底纹不展开图案单元；不包含页面边界或父级变换
// 入参: object 路径、图片或复合对象, drawParam 图层绘制参数标识
// 返回: []ObjectContour 可用于点选的轮廓, error 错误信息
func (r *Renderer) ObjectContours(object GraphicObject, drawParam string) ([]ObjectContour, error) {
	return r.ObjectContoursContext(context.Background(), object, drawParam)
}

// ObjectContoursContext 按取消上下文获取路径、图片或复合对象的实际绘制区域
// 入参: ctx 取消上下文，nil使用后台上下文, object 路径、图片或复合对象, drawParam 图层绘制参数标识
// 返回: []ObjectContour 可用于点选的轮廓, error 度量或取消错误
func (r *Renderer) ObjectContoursContext(ctx context.Context, object GraphicObject, drawParam string) ([]ObjectContour, error) {
	_, contours, err := r.ObjectGeometryContext(ctx, object, drawParam)
	return contours, err
}

// ObjectGeometry 一次度量路径、图片或复合对象的范围与轮廓，语义与ObjectBounds和ObjectContours一致
// 入参: object 图形对象, drawParam 图层绘制参数标识
// 返回: Box 毫米范围, []ObjectContour 绘制轮廓, error 错误信息
func (r *Renderer) ObjectGeometry(object GraphicObject, drawParam string) (Box, []ObjectContour, error) {
	return r.ObjectGeometryContext(context.Background(), object, drawParam)
}

// ObjectGeometryContext 按取消上下文一次度量路径、图片或复合对象的范围与轮廓
// 入参: ctx 取消上下文，nil使用后台上下文, object 图形对象, drawParam 图层绘制参数标识
// 返回: Box 毫米范围, []ObjectContour 绘制轮廓, error 度量或取消错误
func (r *Renderer) ObjectGeometryContext(ctx context.Context, object GraphicObject, drawParam string) (Box, []ObjectContour, error) {
	if object.Type != "PathObject" && object.Type != "ImageObject" && object.Type != "CompositeObject" {
		return Box{}, nil, fmt.Errorf("contours require a path, image or composite object")
	}
	result, err := r.MeasureObjectContext(ctx, object, MeasureOptions{Defaults: r.drawParamDefaults(drawParam, nil), Contours: true})
	return result.Bounds, result.Contours, err
}

// MeasureObject 使用当前页面编译器度量对象，保持绘制与选区的字体和几何语义一致
// 入参: object 图形对象, options 度量上下文
// 返回: ObjectMeasurement 度量结果, error 错误信息
func (r *Renderer) MeasureObject(object GraphicObject, options MeasureOptions) (ObjectMeasurement, error) {
	return r.MeasureObjectContext(context.Background(), object, options)
}

// MeasureObjectContext 按取消上下文使用当前页面编译器度量对象
// 入参: ctx 取消上下文，nil使用后台上下文, object 图形对象, options 度量上下文
// 返回: ObjectMeasurement 度量结果, error 度量或取消错误
func (r *Renderer) MeasureObjectContext(ctx context.Context, object GraphicObject, options MeasureOptions) (ObjectMeasurement, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ObjectMeasurement{}, err
	}
	if r.backends.Compiler == nil {
		return ObjectMeasurement{}, fmt.Errorf("%w: object measurement", ErrBackendUnavailable)
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	result, err := r.backends.Compiler.MeasureObject(ctx, r, object, options)
	if canceled := ctx.Err(); canceled != nil {
		return ObjectMeasurement{}, canceled
	}
	return result, err
}

// translateActionSources 在页面物理区域原点非零时将动作区域平移至输出视口坐标
// 入参: page 页面内容, sources 原始动作来源
// 返回: []actionSource 平移后的动作来源
func (r *Renderer) translateActionSources(page *PageContent, sources []actionSource) []actionSource {
	if page == nil || len(sources) == 0 {
		return sources
	}
	box, err := r.PageBoxContext(r.pageContext, page)
	if err != nil || (box.X == 0 && box.Y == 0) {
		return sources
	}
	shift := TranslationMatrix(-box.X, -box.Y)
	result := make([]actionSource, len(sources))
	copy(result, sources)
	for i := range result {
		result[i].Box.X -= box.X
		result[i].Box.Y -= box.Y
		result[i].Matrix = shift.Multiply(result[i].Matrix)
		if len(result[i].Geo) > 0 {
			if shifted, shiftErr := result[i].Geo.Transform(shift); shiftErr == nil {
				result[i].Geo = shifted
				if svg, svgErr := shifted.SVG(); svgErr == nil {
					result[i].Path = svg
				}
			}
		}
	}
	return result
}

// sourceLinks 解析动作目标，保留动作顺序及独立目标数据
// 入参: sources 动作来源, event 事件类型，空值表示目录激活动作
// 返回: []PageLink 动作目标, error 区域或文档解析错误
func (r *Renderer) sourceLinks(sources []actionSource, event string) ([]PageLink, error) {
	var links []PageLink
	var bookmarks map[string]Dest
	for sourceIndex, source := range sources {
		start := len(links)
		for _, action := range source.Actions {
			if event != "" && action.Event != event {
				continue
			}
			var link PageLink
			if event == "CLICK" {
				box, path, err := r.actionLinkRegion(source, action)
				if err != nil {
					return nil, err
				}
				if box.W <= 0 || box.H <= 0 {
					continue
				}
				link.Box, link.Path = box, path
			}
			if action.Goto != nil {
				if bookmarks == nil {
					doc, err := r.reader.docStructureContext(r.outputContext())
					if err != nil {
						return nil, err
					}
					bookmarks = make(map[string]Dest, len(doc.Bookmarks.Bookmark))
					for _, bookmark := range doc.Bookmarks.Bookmark {
						bookmarks[bookmark.Name] = bookmark.Dest
					}
				}
				if dest := gotoDest(action.Goto, bookmarks); dest != nil {
					value := *dest
					link.Dest = &value
					links = append(links, link)
				}
			} else if action.URI != nil && action.URI.URI != "" {
				link.URI = resolveActionURI(*action.URI)
				link.Target = action.URI.Target
				links = append(links, link)
			} else if action.GotoA != nil {
				link.Attachment = action.GotoA.AttachID
				if action.GotoA.NewWindow != nil {
					window := *action.GotoA.NewWindow
					link.NewWindow = &window
				}
				links = append(links, link)
			} else if action.Sound != nil {
				value := *action.Sound
				if value.Volume != nil {
					volume := *value.Volume
					value.Volume = &volume
				}
				link.Sound = &value
				links = append(links, link)
			} else if action.Movie != nil {
				value := *action.Movie
				if value.Operator == "" {
					value.Operator = "Play"
				}
				link.Movie = &value
				if source.Graphic {
					playback := source.Box
					link.PlaybackBox = &playback
				}
				links = append(links, link)
			}
		}
		if len(links)-start > 1 {
			for i := start; i < len(links); i++ {
				links[i].Group = sourceIndex + 1
			}
		}
	}
	return links, nil
}

// CompileScene 展开页面结构，保留原文、字形索引、动作和对象标识
// 不提前绘制文字或图片，裁剪轮廓按几何后端需求解析
// 入参: page 源页面
// 返回: *PageScene 只读语义场景, error 遍历或几何错误
func (r *Renderer) CompileScene(page *PageContent) (*PageScene, error) {
	return r.CompileSceneContext(context.Background(), page)
}

// CompileSceneContext 按取消上下文展开页面结构，保留原文、字形索引、动作和对象标识
// 入参: ctx 取消上下文，nil使用后台上下文, page 源页面
// 返回: *PageScene 只读语义场景, error 遍历、几何或取消错误
func (r *Renderer) CompileSceneContext(ctx context.Context, page *PageContent) (*PageScene, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	box, err := r.PageBoxContext(ctx, page)
	if err != nil {
		return nil, err
	}
	patternPage := r.patternPage
	if patternPage == nil && (box.X != 0 || box.Y != 0) {
		shift := TranslationMatrix(-box.X, -box.Y)
		patternPage = &shift
	}
	scene := &PageScene{Source: page, Box: box, renderer: r, patternPage: patternPage}
	if err := r.WalkPageContext(ctx, page, (*sceneRecorder)(scene)); err != nil {
		return nil, err
	}
	return scene, nil
}

// DrawObject 使用对象实际继承状态度量注解内容，保留外观边界裁剪
// 入参: object 图形对象, state 绘制状态
// 返回: error 度量错误
func (m *annotationMeasurement) DrawObject(object *GraphicObject, state RenderState) error {
	if state.Hidden {
		return nil
	}
	result, err := m.renderer.MeasureObjectContext(m.renderer.pageContext, *object, MeasureOptions{Defaults: state.Defaults, Parent: state.Parent, BoundaryInCTM: state.BoundaryInCTM, Clip: state.Clip, Contours: true})
	if err != nil {
		return err
	}
	m.result.Bounds = unionTextBox(m.result.Bounds, result.Bounds)
	m.result.Contours = append(m.result.Contours, result.Contours...)
	return nil
}

// DrawStamp 满足页面访问接口，注解外观遍历不包含数字签章
// 入参: stamp 数字签章
// 返回: error 始终为空
func (m *annotationMeasurement) DrawStamp(stamp Stamp) error {
	return nil
}

// Walk 重放语义场景，访问器仍可自行处理文字和原始图片
// 入参: visitor 页面访问器
// 返回: error 访问器错误
func (s *PageScene) Walk(visitor PageVisitor) error {
	var activeResources []*parsedRes
	if s.renderer != nil {
		prevPatternPage := s.renderer.patternPage
		s.renderer.patternPage = s.patternPage
		initialResources := s.renderer.pageResources
		if len(s.commands) > 0 {
			initialResources = s.commands[0].pageResources
		}
		restoreResources := s.renderer.bindParsedResources(initialResources)
		activeResources = initialResources
		defer func() {
			restoreResources()
			s.renderer.patternPage = prevPatternPage
		}()
	}
	groups, grouped := visitor.(PageGroups)
	tgroups, hasTGroup := visitor.(PageTransparencyGroups)
	var stack []bool
	var tgStack []sceneTransparencyState
	for i, command := range s.commands {
		if i&63 == 0 && s.renderer != nil && s.renderer.pageContext != nil {
			if err := s.renderer.pageContext.Err(); err != nil {
				closeSceneTransparencyGroups(tgroups, tgStack)
				closeSceneGroups(groups, stack)
				return err
			}
		}
		if s.renderer != nil && !slices.Equal(activeResources, command.pageResources) {
			s.renderer.bindParsedResources(command.pageResources)
			activeResources = command.pageResources
		}
		switch command.kind {
		case sceneObject:
			object := command.object
			var merged GraphicObject
			mergedSet := false
			for _, st := range tgStack {
				if st.active {
					continue
				}
				if !mergedSet {
					merged = *object
					mergedSet = true
				}
				a := int(st.alpha)
				merged = mergeGraphicObjectAlpha(merged, &a)
			}
			if mergedSet {
				object = &merged
			}
			if err := visitor.DrawObject(object, command.state); err != nil {
				closeSceneTransparencyGroups(tgroups, tgStack)
				closeSceneGroups(groups, stack)
				return err
			}
		case sceneStamp:
			if err := visitor.DrawStamp(command.stamp); err != nil {
				closeSceneTransparencyGroups(tgroups, tgStack)
				closeSceneGroups(groups, stack)
				return err
			}
		case sceneBeginObject:
			if grouped {
				stack = append(stack, groups.BeginObject(command.object))
			}
		case sceneBeginAnnotation:
			if grouped {
				stack = append(stack, groups.BeginAnnotation(command.annotation))
			}
		case sceneEnd:
			if grouped {
				if stack[len(stack)-1] {
					groups.EndObject()
				}
				stack = stack[:len(stack)-1]
			}
		case sceneSkip:
			if grouped {
				groups.SkipObjects(command.count)
			}
		case sceneBeginTransparencyGroup:
			active := hasTGroup && tgroups.BeginTransparencyGroup(command.alpha)
			tgStack = append(tgStack, sceneTransparencyState{active: active, alpha: command.alpha})
		case sceneEndTransparencyGroup:
			if len(tgStack) > 0 {
				if tgStack[len(tgStack)-1].active {
					tgroups.EndTransparencyGroup()
				}
				tgStack = tgStack[:len(tgStack)-1]
			}
		}
	}
	return nil
}

// DrawObject 保留源对象及继承状态
// 入参: object 源对象, state 继承状态
// 返回: error 固定为空
func (s *sceneRecorder) DrawObject(object *GraphicObject, state RenderState) error {
	s.commands = append(s.commands, sceneCommand{kind: sceneObject, object: object, state: state, pageResources: s.renderer.pageResources})
	return nil
}

// DrawStamp 保留签章外观
// 入参: stamp 签章
// 返回: error 固定为空
func (s *sceneRecorder) DrawStamp(stamp Stamp) error {
	s.commands = append(s.commands, sceneCommand{kind: sceneStamp, stamp: stamp, pageResources: s.renderer.pageResources})
	return nil
}

// BeginObject 记录对象分组
// 入参: object 源对象
// 返回: bool 固定为true
func (s *sceneRecorder) BeginObject(object *GraphicObject) bool {
	s.commands = append(s.commands, sceneCommand{kind: sceneBeginObject, object: object, pageResources: s.renderer.pageResources})
	return true
}

// BeginAnnotation 记录注解分组
// 入参: id 注解标识
// 返回: bool 固定为true
func (s *sceneRecorder) BeginAnnotation(id string) bool {
	s.commands = append(s.commands, sceneCommand{kind: sceneBeginAnnotation, annotation: id, pageResources: s.renderer.pageResources})
	return true
}

// EndObject 记录分组结束
func (s *sceneRecorder) EndObject() {
	s.commands = append(s.commands, sceneCommand{kind: sceneEnd, pageResources: s.renderer.pageResources})
}

// SkipObjects 记录不可见成员数量，保持可编辑输出的对象编号
// 入参: count 对象数量
func (s *sceneRecorder) SkipObjects(count int) {
	s.commands = append(s.commands, sceneCommand{kind: sceneSkip, count: count, pageResources: s.renderer.pageResources})
}

// BeginTransparencyGroup 记录透明组开始事件
// 入参: alpha 透明组不透明度
// 返回: bool 是否开启成功
func (s *sceneRecorder) BeginTransparencyGroup(alpha uint8) bool {
	s.commands = append(s.commands, sceneCommand{kind: sceneBeginTransparencyGroup, alpha: alpha, pageResources: s.renderer.pageResources})
	return true
}

// EndTransparencyGroup 记录透明组结束事件
func (s *sceneRecorder) EndTransparencyGroup() {
	s.commands = append(s.commands, sceneCommand{kind: sceneEndTransparencyGroup, pageResources: s.renderer.pageResources})
}
