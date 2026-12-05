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
	"io"
	"maps"
	"slices"

	"github.com/xiaoqidun/gfxgo"
	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	"github.com/xiaoqidun/pdfgo"
)

// pdfNavigation PDF导航信息
type pdfNavigation struct {
	Link          map[int][]pdfLink
	Outline       []pdfOutline
	Open          []pdfNavigationAction
	PageOpen      map[int][]pdfNavigationAction
	pageIndex     map[string]int
	bookmarks     map[string]Dest
	attachments   map[string]Attachment
	audio         map[string]*pdfgo.FileSpecification
	video         map[string]*pdfVideoResource
	mediaFiles    map[string]*pdfgo.FileSpecification
	pageResources []*parsedRes
	source        *Reader
}

// pdfLink PDF链接
type pdfLink struct {
	Rect    gfxgo.Rect
	Region  *pdfgo.LinkRegion
	Actions []pdfNavigationAction
}

// pdfTarget 保存输出页索引及默认用户空间中的跳转参数
type pdfTarget struct {
	Page        int
	Destination pdfgo.Destination
}

// pdfOutline PDF大纲
type pdfOutline struct {
	Name     string
	Level    int
	Expanded bool
	Actions  []pdfNavigationAction
}

// pdfNavigationAction 保存待写出的导航动作，输出时关联实际页面引用
type pdfNavigationAction struct {
	URI        string
	Target     *pdfTarget
	Attachment *pdfgo.AttachmentAction
	Sound      *pdfgo.SoundAction
	Movie      *pdfMovieAction
}

// pdfActionArea 保存互不重叠的点击区域及其有序动作
type pdfActionArea struct {
	Path    GeometryPath
	Actions []pdfNavigationAction
}

// partitionPDFActions 将新增动作区域与已有区域分离，使每个区域具有唯一动作序列
// 入参: ctx 取消上下文, renderer 渲染器, areas 已有分区, path 新动作区域, action 新动作
// 返回: []pdfActionArea 新分区, error 几何、复杂度或取消错误
func partitionPDFActions(ctx context.Context, renderer *Renderer, areas []pdfActionArea, path GeometryPath, action pdfNavigationAction) ([]pdfActionArea, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(areas) == 1 && slices.Equal(areas[0].Path, path) {
		areas[0].Actions = append(areas[0].Actions, action)
		return areas, nil
	}
	remaining := path
	result := make([]pdfActionArea, 0, len(areas)+1)
	box, err := path.Bounds()
	if err != nil {
		return nil, err
	}
	for _, area := range areas {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		other, err := area.Path.Bounds()
		if err != nil {
			return nil, err
		}
		if box.X >= other.X+other.W || other.X >= box.X+box.W || box.Y >= other.Y+other.H || other.Y >= box.Y+box.H {
			result = append(result, area)
			continue
		}
		geometry, err := renderer.Geometry()
		if err != nil {
			return nil, err
		}
		common, err := combinePDFActionRegion(ctx, geometry, area.Path, path, GeometryIntersect)
		if err != nil {
			return nil, err
		}
		if len(common) == 0 {
			result = append(result, area)
			continue
		}
		only, err := combinePDFActionRegion(ctx, geometry, area.Path, path, GeometrySubtract)
		if err != nil {
			return nil, err
		}
		if len(only) != 0 {
			result = append(result, pdfActionArea{Path: only, Actions: area.Actions})
		}
		result = append(result, pdfActionArea{Path: common, Actions: append(slices.Clone(area.Actions), action)})
		remaining, err = combinePDFActionRegion(ctx, geometry, remaining, area.Path, GeometrySubtract)
		if err != nil {
			return nil, err
		}
		if len(result) > codecpdf.LinkEdgeLimit {
			return nil, fmt.Errorf("PDF action partition exceeds region limit")
		}
	}
	if len(remaining) != 0 {
		result = append(result, pdfActionArea{Path: remaining, Actions: []pdfNavigationAction{action}})
	}
	if len(result) > codecpdf.LinkEdgeLimit {
		return nil, fmt.Errorf("PDF action partition exceeds region limit")
	}
	edges := 0
	for _, area := range result {
		edges += len(area.Path)
		if edges > codecpdf.LinkQuadLimit {
			return nil, fmt.Errorf("PDF action partition exceeds total edge limit")
		}
	}
	return result, ctx.Err()
}

// combinePDFActionRegion 对有界点击路径执行布尔运算，检查取消及中间结果规模
// 入参: ctx 取消上下文, geometry 几何后端, left 左路径, right 右路径, operation 运算类型
// 返回: GeometryPath 结果路径, error 几何、复杂度或取消错误
func combinePDFActionRegion(ctx context.Context, geometry GeometryBackend, left, right GeometryPath, operation GeometryOperation) (GeometryPath, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(left) > codecpdf.LinkEdgeLimit || len(right) > codecpdf.LinkEdgeLimit {
		return nil, fmt.Errorf("PDF action partition exceeds edge limit")
	}
	result, err := geometry.Combine(left, right, operation)
	if err != nil {
		return nil, err
	}
	if len(result) > codecpdf.LinkEdgeLimit {
		return nil, fmt.Errorf("PDF action partition exceeds edge limit")
	}
	return result, ctx.Err()
}

// pdfNavigationValues 将输出页索引替换为实际PDF页面引用
// 入参: actions 有序导航动作, pages 输出页面引用
// 返回: []pdfgo.NavigationAction 原生导航动作
func pdfNavigationValues(actions []pdfNavigationAction, pages []pdfgo.Reference) []pdfgo.NavigationAction {
	values := make([]pdfgo.NavigationAction, 0, len(actions))
	for _, action := range actions {
		if action.Movie != nil {
			values = append(values, action.Movie.values()...)
			continue
		}
		value := pdfgo.NavigationAction{URI: action.URI, Attachment: action.Attachment, Sound: action.Sound}
		if action.Target != nil {
			dest := action.Target.Destination
			dest.Page = pages[action.Target.Page]
			value.Destination = &dest
		}
		values = append(values, value)
	}
	return values
}

// addActions 按命中区域组合同一对象的点击动作，不合并其他对象的事件
// 入参: renderer 渲染器, page 页面索引, source 动作来源, bookmarks 书签, pageIndex 页面索引表, pages 页面数据
// 返回: error 区域、目标或取消错误
func (n *pdfNavigation) addActions(renderer *Renderer, page int, source actionSource, bookmarks map[string]Dest, pageIndex map[string]int, pages []RenderDocumentPage) error {
	ctx := renderer.outputContext()
	var areas []pdfActionArea
	for _, action := range source.Actions {
		if err := ctx.Err(); err != nil {
			return err
		}
		if action.Event != "CLICK" {
			continue
		}
		box, outline, err := renderer.actionLinkRegion(source, action)
		if err != nil {
			return err
		}
		if box.W <= 0 || box.H <= 0 {
			continue
		}
		value, err := n.actionTarget(action, page, source, bookmarks, pageIndex, pages)
		if err != nil {
			return err
		}
		if value == nil {
			continue
		}
		path := geometryRectangle(box)
		if outline != "" {
			parsed, err := gfxgo.ParseSVGPath(outline)
			if err != nil {
				return err
			}
			if parsed.Len() > codecpdf.LinkEdgeLimit {
				return fmt.Errorf("PDF link region exceeds edge limit")
			}
			parsed, err = codecpdf.FlattenLink(ctx, parsed)
			if err != nil {
				return err
			}
			path = gfxPathToGeometry(parsed)
		}
		areas, err = partitionPDFActions(ctx, renderer, areas, path, *value)
		if err != nil {
			return err
		}
	}
	for _, area := range areas {
		if err := ctx.Err(); err != nil {
			return err
		}
		box, err := area.Path.Bounds()
		if err != nil {
			return err
		}
		if box.W <= 0 || box.H <= 0 {
			continue
		}
		outline, err := area.Path.SVG()
		if err != nil {
			return err
		}
		region, err := codecpdf.ActionRegion(ctx, outline, pages[page].Box.H)
		if err != nil {
			return err
		}
		if region != nil && len(region.Quads) == 0 {
			continue
		}
		n.Link[page] = append(n.Link[page], pdfLink{Rect: pdfSourceRect(box, pages[page].Box.H), Region: region, Actions: area.Actions})
	}
	return nil
}

// addLifecycleActions 按事件归属收集打开动作，不受点击区域限制
// 入参: ctx 取消上下文, source 动作来源, page 页面索引，负值表示文档, bookmarks 书签, pageIndex 页面索引表, pages 页面数据
// 返回: error 目标或取消错误
func (n *pdfNavigation) addLifecycleActions(ctx context.Context, source actionSource, page int, bookmarks map[string]Dest, pageIndex map[string]int, pages []RenderDocumentPage) error {
	event := "PO"
	if page < 0 {
		event = "DO"
	}
	for _, action := range source.Actions {
		if err := ctx.Err(); err != nil {
			return err
		}
		if action.Event != event || source.Graphic {
			continue
		}
		value, err := n.actionTarget(action, page, source, bookmarks, pageIndex, pages)
		if err != nil {
			return err
		}
		if value == nil {
			continue
		}
		if action.Event == "DO" {
			n.Open = append(n.Open, *value)
		} else {
			n.PageOpen[page] = append(n.PageOpen[page], *value)
		}
	}
	return nil
}

// writeAttachments 在页面绘制后读取附件，保留文件字节，不自动添加个人信息和时间
// 入参: ctx 取消上下文, options PDF写出配置
// 返回: error 附件读取或取消错误
func (n *pdfNavigation) writeAttachments(ctx context.Context, options *pdfgo.RewriteOptions) error {
	if len(n.attachments) == 0 {
		return nil
	}
	options.Attachments = make(map[string]*pdfgo.EmbeddedFile, len(n.attachments))
	for _, id := range slices.Sorted(maps.Keys(n.attachments)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		attachment := n.attachments[id]
		input, err := n.source.openFile(n.source.ResPath(attachment.FileLoc))
		if err != nil {
			return fmt.Errorf("read attachment %s: %w", id, err)
		}
		data, err := io.ReadAll(imageInput{ReadCloser: input, ctx: ctx})
		closeErr := input.Close()
		if err != nil {
			return fmt.Errorf("read attachment %s: %w", id, err)
		}
		if closeErr != nil {
			return closeErr
		}
		options.Attachments[id] = &pdfgo.EmbeddedFile{Name: attachment.FileName(), Data: data}
	}
	return ctx.Err()
}

// newPDFNavigation 建立文档导航与输出页索引，不读取页面图元
// 入参: renderer 渲染器, doc 文档结构, pages 输出页面描述
// 返回: *pdfNavigation 导航信息, error 资源或目标错误
func newPDFNavigation(renderer *Renderer, doc *Document, pages []RenderDocumentPage) (*pdfNavigation, error) {
	ctx := renderer.outputContext()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	navigation := &pdfNavigation{
		Link:      make(map[int][]pdfLink),
		PageOpen:  make(map[int][]pdfNavigationAction),
		pageIndex: make(map[string]int, len(pages)),
		bookmarks: make(map[string]Dest),
		source:    renderer.reader,
	}
	if doc != nil && (doc.Attachments.Path != "" || len(doc.Attachments.Attachment) != 0) {
		attachments, err := renderer.reader.AttachmentsContext(ctx)
		if err != nil {
			return nil, err
		}
		navigation.attachments = make(map[string]Attachment, len(attachments))
		for _, attachment := range attachments {
			if attachment.ID == "" {
				continue
			}
			if _, exists := navigation.attachments[attachment.ID]; exists {
				return nil, fmt.Errorf("duplicate attachment identifier: %s", attachment.ID)
			}
			navigation.attachments[attachment.ID] = attachment
		}
		for i, attachment := range attachments {
			if attachment.ID != "" {
				continue
			}
			key := fmt.Sprintf("attachment-%d", i+1)
			for {
				if _, exists := navigation.attachments[key]; !exists {
					break
				}
				key += "-"
			}
			navigation.attachments[key] = attachment
		}
	}
	pageIndex := navigation.pageIndex
	for i, page := range pages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id := page.Source.ID
		if page.Content != nil {
			id = page.Content.ID
		}
		pageIndex[id] = i
	}
	bookmarks := navigation.bookmarks
	if doc != nil {
		for _, bookmark := range doc.Bookmarks.Bookmark {
			bookmarks[bookmark.Name] = bookmark.Dest
		}
		if err := navigation.addLifecycleActions(renderer.outputContext(), actionSource{Actions: doc.Actions}, -1, bookmarks, pageIndex, pages); err != nil {
			return nil, err
		}
	}
	return navigation, nil
}

// pdfSourceRect 转换PDF动作区域为左下原点毫米矩形
// 入参: box OFD区域, pageH 页面高度
// 返回: gfxgo.Rect PDF区域
func pdfSourceRect(box Box, pageH float64) gfxgo.Rect {
	return gfxgo.RectXYWH(box.X, pageH-box.Y-box.H, box.W, box.H)
}

// pdfDestination 按OFD目标语义及目标页物理区域转换PDF坐标、显示模式与缩放比例
// 入参: dest OFD跳转目标, box 目标页面物理区域
// 返回: pdfgo.Destination 待关联输出页的目标, error 目标参数错误
func pdfDestination(dest Dest, box Box) (pdfgo.Destination, error) {
	if _, err := dest.attributes(); err != nil {
		return pdfgo.Destination{}, err
	}
	val := func(p *float64) float64 {
		if p == nil {
			return 0
		}
		return *p
	}
	left := val(dest.Left) - box.X
	top := val(dest.Top) - box.Y
	right := val(dest.Right) - box.X
	bottom := val(dest.Bottom) - box.Y
	const scale = 72.0 / 25.4
	result := pdfgo.Destination{Mode: pdfgo.Name(dest.Type)}
	switch dest.Type {
	case "XYZ":
		result.Parameters = pdfgo.Array{pdfgo.Real(left * scale), pdfgo.Real((box.H - top) * scale), pdfgo.Real(val(dest.Zoom))}
	case "FitH":
		result.Parameters = pdfgo.Array{pdfgo.Real((box.H - top) * scale)}
	case "FitV":
		result.Parameters = pdfgo.Array{pdfgo.Real(left * scale)}
	case "FitR":
		result.Parameters = pdfgo.Array{pdfgo.Real(left * scale), pdfgo.Real((box.H - bottom) * scale), pdfgo.Real(right * scale), pdfgo.Real((box.H - top) * scale)}
	}
	return result, nil
}

// addPage 收集当前页面及模板、注释中的导航，不保留页面图元
// 入参: renderer 渲染器, index 输出页索引, page 页面内容, pages 输出页面描述
// 返回: error 区域、目标或取消错误
func (n *pdfNavigation) addPage(renderer *Renderer, index int, page *PageContent, pages []RenderDocumentPage) error {
	ctx := renderer.outputContext()
	if err := ctx.Err(); err != nil {
		return err
	}
	if renderer.reader != nil && renderer.reader.doc == nil && renderer.reader.ofd != nil {
		if _, err := renderer.reader.docStructureContext(ctx); err != nil {
			return err
		}
	}
	defer renderer.bindPageResources(page)()
	prevResources := n.pageResources
	n.pageResources = renderer.pageResources
	defer func() { n.pageResources = prevResources }()
	for _, source := range renderer.pageOpenActionSources(page) {
		if err := n.addLifecycleActions(ctx, source, index, n.bookmarks, n.pageIndex, pages); err != nil {
			return err
		}
	}
	sources := renderer.pageActionSources(page)
	if renderer.renderAnnotations && renderer.reader != nil {
		annotations, err := renderer.reader.pageAnnotationsContext(ctx, page.ID)
		if err != nil {
			return err
		}
		if renderer.printing {
			filtered := make([]Annotation, 0, len(annotations))
			for _, annot := range annotations {
				if annot.Print != nil && !*annot.Print {
					continue
				}
				filtered = append(filtered, annot)
			}
			annotations = filtered
		}
		sources = append(sources, renderer.annotationActionSources(page, annotations)...)
	}
	sources = renderer.translateActionSources(page, sources)
	for _, source := range sources {
		if err := n.addActions(renderer, index, source, n.bookmarks, n.pageIndex, pages); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// actionTarget 转换动作及资源引用，选页未包含的目标不写入
// 入参: action 动作, page 来源页索引，负值表示文档, source 动作来源, bookmarks 书签, pageIndex 页面索引表, pages 页面数据
// 返回: *pdfNavigationAction 导航动作，nil表示无输出动作, error 目标参数错误
func (n *pdfNavigation) actionTarget(action Action, page int, source actionSource, bookmarks map[string]Dest, pageIndex map[string]int, pages []RenderDocumentPage) (*pdfNavigationAction, error) {
	if action.Goto != nil {
		dest := gotoDest(action.Goto, bookmarks)
		if dest == nil {
			return nil, nil
		}
		target, ok := resourceValue(pageIndex, dest.PageID)
		if !ok {
			return nil, nil
		}
		destination, err := pdfDestination(*dest, pages[target].Box)
		if err != nil {
			return nil, err
		}
		view, _ := n.source.PDFDestination(*dest)
		switch destination.Mode {
		case "XYZ":
			if view.KeepLeft {
				destination.Parameters[0] = nil
			}
			if view.KeepTop {
				destination.Parameters[1] = nil
			}
		case "FitH":
			if view.KeepTop {
				destination.Parameters[0] = nil
			}
		case "FitV":
			if view.KeepLeft {
				destination.Parameters[0] = nil
			}
		}
		return &pdfNavigationAction{Target: &pdfTarget{Page: target, Destination: destination}}, nil
	}
	if action.URI != nil && action.URI.URI != "" {
		return &pdfNavigationAction{URI: resolveActionURI(*action.URI)}, nil
	}
	if action.GotoA != nil {
		if attachment, exists := n.attachments[action.GotoA.AttachID]; !exists || attachment.ID != action.GotoA.AttachID {
			return nil, fmt.Errorf("attachment not found: %s", action.GotoA.AttachID)
		}
		window := true
		if action.GotoA.NewWindow != nil {
			window = *action.GotoA.NewWindow
		}
		return &pdfNavigationAction{Attachment: &pdfgo.AttachmentAction{Key: action.GotoA.AttachID, NewWindow: &window}}, nil
	}
	if action.Sound != nil {
		return n.soundAction(*action.Sound)
	}
	if action.Movie != nil {
		return n.movieAction(*action.Movie, page, source, pages)
	}
	return nil, nil
}

// addOutlines 保留目录层级及节点自身的导航动作，选页时移除无保留子项的失效跳转节点
// 入参: outlines 大纲节点, level 节点层级, bookmarks 书签, pageIndex 页面索引表, pages 页面数据
// 返回: error 目标参数错误
func (n *pdfNavigation) addOutlines(outlines []OutlineElem, level int, bookmarks map[string]Dest, pageIndex map[string]int, pages []RenderDocumentPage) error {
	for _, outline := range outlines {
		entry := pdfOutline{Name: outline.Title, Level: level, Expanded: outline.Expanded}
		onlyMissingTargets := len(outline.Actions) != 0
		for _, action := range outline.Actions {
			if action.Goto == nil {
				onlyMissingTargets = false
			}
			value, err := n.actionTarget(action, -1, actionSource{}, bookmarks, pageIndex, pages)
			if err != nil {
				return err
			}
			if value != nil {
				entry.Actions = append(entry.Actions, *value)
			}
		}
		index := len(n.Outline)
		n.Outline = append(n.Outline, entry)
		if err := n.addOutlines(outline.OutlineElem, level+1, bookmarks, pageIndex, pages); err != nil {
			return err
		}
		if onlyMissingTargets && len(entry.Actions) == 0 && len(n.Outline) == index+1 {
			n.Outline = n.Outline[:index]
		}
	}
	return nil
}

// pageNavLinks 将指定页面的链接定义转换为点空间NavLink列表
// 入参: page 页面索引, pageRefs 全部预分配页面对象引用
// 返回: []codecpdf.NavLink 点空间链接列表
func (n *pdfNavigation) pageNavLinks(page int, pageRefs []pdfgo.Reference) []codecpdf.NavLink {
	links := n.Link[page]
	if len(links) == 0 {
		return nil
	}
	result := make([]codecpdf.NavLink, len(links))
	for i, link := range links {
		result[i] = codecpdf.NavLink{
			Rect: pdfgo.Rectangle{
				XMin: link.Rect.Min.X * codecpdf.PtPerMM,
				YMin: link.Rect.Min.Y * codecpdf.PtPerMM,
				XMax: link.Rect.Max.X * codecpdf.PtPerMM,
				YMax: link.Rect.Max.Y * codecpdf.PtPerMM,
			},
			Region:  link.Region,
			Actions: pdfNavigationValues(link.Actions, pageRefs),
		}
	}
	return result
}

// hasDeferredMedia 判断当前导航状态是否包含可能跨页添加屏幕注解或延迟加载媒体的动作
// 返回: bool 是否含视频或音频动作
func (n *pdfNavigation) hasDeferredMedia() bool {
	return len(n.video) > 0 || len(n.audio) > 0
}
