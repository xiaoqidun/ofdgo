// Copyright 2025-2027 肖其顿 (XIAO QI DUN)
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
	"path"
	"slices"
	"strings"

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

// pdfVideoResource 共享视频内容及各播放区域，控制动作按资源关联
type pdfVideoResource struct {
	Path    string
	Clip    *pdfgo.MediaClip
	Screens []*pdfVideoScreen
}

// pdfVideoScreen 保存播放区域的页面归属及呈现参数
type pdfVideoScreen struct {
	Page      int
	Screen    *pdfgo.ScreenAnnotation
	Rendition *pdfgo.Rendition
}

// pdfMovieAction 保存视频控制及可选播放区域，待全部来源收集后关联
type pdfMovieAction struct {
	Resource  *pdfVideoResource
	Target    *pdfVideoScreen
	Operation int
}

// detectVideoContentType 按标准容器魔数识别视频或Ogg媒体类型，避免引入net/http依赖树
// 入参: data 媒体文件头字节
// 返回: string 识别到的MIME类型，无法识别时返回空字符串
func detectVideoContentType(data []byte) string {
	n := len(data)
	if n >= 4 {
		switch {
		case data[0] == 'O' && data[1] == 'g' && data[2] == 'g' && data[3] == 'S':
			return "application/ogg"
		case data[0] == 0x1A && data[1] == 0x45 && data[2] == 0xDF && data[3] == 0xA3:
			return "video/webm"
		case data[0] == 'F' && data[1] == 'L' && data[2] == 'V' && data[3] == 0x01:
			return "video/x-flv"
		case data[0] == 0x00 && data[1] == 0x00 && data[2] == 0x01 && (data[3] == 0xBA || data[3] == 0xB3):
			return "video/mpeg"
		}
	}
	if n >= 12 {
		if data[0] == 'R' && data[1] == 'I' && data[2] == 'F' && data[3] == 'F' && data[8] == 'A' && data[9] == 'V' && data[10] == 'I' && data[11] == ' ' {
			return "video/avi"
		}
		if data[4] == 'f' && data[5] == 't' && data[6] == 'y' && data[7] == 'p' {
			if data[8] == 'q' && data[9] == 't' && data[10] == ' ' && data[11] == ' ' {
				return "video/quicktime"
			}
			if data[8] == '3' && data[9] == 'g' && (data[10] == 'p' || data[10] == '2') {
				return "video/3gpp"
			}
			return "video/mp4"
		}
	}
	if n >= 16 && data[0] == 0x30 && data[1] == 0x26 && data[2] == 0xB2 && data[3] == 0x75 && data[4] == 0x8E && data[5] == 0x66 && data[6] == 0xCF && data[7] == 0x11 && data[8] == 0xA6 && data[9] == 0xD9 && data[10] == 0x00 && data[11] == 0xAA && data[12] == 0x00 && data[13] == 0x62 && data[14] == 0xCE && data[15] == 0x6C {
		return "video/x-ms-asf"
	}
	if n >= 189 && data[0] == 0x47 && data[188] == 0x47 {
		return "video/mp2t"
	}
	return ""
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
	}
	if len(remaining) != 0 {
		result = append(result, pdfActionArea{Path: remaining, Actions: []pdfNavigationAction{action}})
	}
	return result, ctx.Err()
}

// combinePDFActionRegion 对点击路径执行布尔运算并响应取消
// 入参: ctx 取消上下文, geometry 几何后端, left 左路径, right 右路径, operation 运算类型
// 返回: GeometryPath 结果路径, error 几何或取消错误
func combinePDFActionRegion(ctx context.Context, geometry GeometryBackend, left, right GeometryPath, operation GeometryOperation) (GeometryPath, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result, err := geometry.Combine(left, right, operation)
	if err != nil {
		return nil, err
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

// pdfVideoContentType 转换明确声明的视频格式，未知格式留待检查文件头
// 入参: media 视频资源
// 返回: string 媒体类型，无法确定时为空
func pdfVideoContentType(media MultiMedia) string {
	format := strings.ToLower(strings.TrimSpace(media.Format))
	if format == "" {
		format = strings.TrimPrefix(strings.ToLower(path.Ext(media.MediaFile)), ".")
	}
	switch format {
	case "mp4", "m4v":
		return "video/mp4"
	case "mpeg", "mpg":
		return "video/mpeg"
	case "mov", "qt":
		return "video/quicktime"
	case "webm":
		return "video/webm"
	case "ogv", "ogg":
		return "video/ogg"
	case "avi":
		return "video/x-msvideo"
	case "wmv":
		return "video/x-ms-wmv"
	case "3gp":
		return "video/3gpp"
	case "3g2":
		return "video/3gpp2"
	}
	return ""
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

// resolveNavPageBox 确保PDF导航目标所在页面具有有效物理盒框，缺省时按需单页解析并回填
// 入参: ctx 取消上下文, pages 页面描述切片, index 目标零基页码
// 返回: Box 页面物理盒框, error 读取错误
func (n *pdfNavigation) resolveNavPageBox(ctx context.Context, pages []RenderDocumentPage, index int) (Box, error) {
	if index < 0 || index >= len(pages) {
		return Box{}, nil
	}
	if rasterPositive(pages[index].Box.W) && rasterPositive(pages[index].Box.H) {
		return pages[index].Box, nil
	}
	if n.source == nil {
		return pages[index].Box, nil
	}
	var box Box
	if pages[index].Content != nil {
		r := &Renderer{reader: n.source}
		var err error
		box, err = r.PageBoxContext(ctx, pages[index].Content)
		if err != nil {
			return Box{}, err
		}
	} else if pages[index].Source.BaseLoc != "" {
		hdr, err := n.source.readPageHeaderContext(ctx, pages[index].Source)
		if err != nil {
			return Box{}, err
		}
		r := &Renderer{reader: n.source}
		box, err = r.PageBoxContext(ctx, &hdr)
		if err != nil {
			return Box{}, err
		}
	}
	if rasterPositive(box.W) && rasterPositive(box.H) {
		pages[index].Box = box
	}
	return pages[index].Box, nil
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
		targetBox, boxErr := n.resolveNavPageBox(context.Background(), pages, target)
		if boxErr != nil {
			return nil, boxErr
		}
		destination, err := pdfDestination(*dest, targetBox)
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

// values 将资源控制关联到全部播放区域，重新播放前停止同一资源的其他实例
// 返回: []pdfgo.NavigationAction 有序呈现动作
func (a *pdfMovieAction) values() []pdfgo.NavigationAction {
	values := make([]pdfgo.NavigationAction, 0, len(a.Resource.Screens))
	for _, screen := range a.Resource.Screens {
		if screen == a.Target {
			continue
		}
		operation := a.Operation
		if operation == 0 {
			operation = 1
		}
		values = append(values, pdfgo.NavigationAction{Rendition: &pdfgo.RenditionAction{Target: screen.Screen, Operation: operation}})
	}
	if a.Target != nil {
		values = append(values, pdfgo.NavigationAction{Rendition: &pdfgo.RenditionAction{Target: a.Target.Screen, Rendition: a.Target.Rendition}})
	}
	return values
}

// resolveMedia 按当前页面局部资源优先解析音视频资源定义
// 入参: id 资源标识
// 返回: MultiMedia 音视频资源定义, error 资源缺失或类型错误
func (n *pdfNavigation) resolveMedia(id string) (MultiMedia, error) {
	if n.source == nil {
		return MultiMedia{}, fmt.Errorf("audio or video resource %q is unavailable", id)
	}
	if len(n.pageResources) > 0 {
		if media, ok := n.source.resolveMediaScoped(n.pageResources, id); ok && (media.Type == "Audio" || media.Type == "Video") {
			return media, nil
		}
	}
	return n.source.Media(id)
}

// mediaFile 复用同一包内文件的输出说明，不合并播放资源及窗口
// 入参: media 音视频资源
// 返回: *pdfgo.FileSpecification 待读取的共享文件
func (n *pdfNavigation) mediaFile(media MultiMedia) *pdfgo.FileSpecification {
	name := cleanPackagePath(n.source.ResPath(media.MediaFile))
	if file := n.mediaFiles[name]; file != nil {
		return file
	}
	file := &pdfgo.FileSpecification{Name: path.Base(name)}
	if n.mediaFiles == nil {
		n.mediaFiles = make(map[string]*pdfgo.FileSpecification)
	}
	n.mediaFiles[name] = file
	return file
}

// loadMediaFiles 按规范化包内路径读取原始媒体，独立播放资源共用的文件只读取一次
// 入参: ctx 取消上下文, files 包内文件路径与输出说明映射
// 返回: error 资源读取或取消错误
func (n *pdfNavigation) loadMediaFiles(ctx context.Context, files map[string]*pdfgo.FileSpecification) error {
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if files[name].Embedded != nil {
			continue
		}
		input, err := n.source.openFile(name)
		if err != nil {
			return err
		}
		data, err := io.ReadAll(imageInput{ReadCloser: input, ctx: ctx})
		closeErr := input.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		files[name].Embedded = &pdfgo.Stream{Data: data}
	}
	return ctx.Err()
}

// soundAction 保留音量、循环及等待语义，PDF同步播放同时限制交互
// 入参: action OFD音频动作
// 返回: *pdfNavigationAction PDF音频动作, error 资源或参数错误
func (n *pdfNavigation) soundAction(action Sound) (*pdfNavigationAction, error) {
	volume := 100
	if action.Volume != nil {
		volume = *action.Volume
	}
	if volume < 0 || volume > 100 {
		return nil, fmt.Errorf("invalid sound volume")
	}
	media, err := n.resolveMedia(action.ResourceID)
	if err != nil {
		return nil, err
	}
	if media.Type != "Audio" {
		return nil, fmt.Errorf("sound resource is not audio: %s", action.ResourceID)
	}
	name := cleanPackagePath(n.source.ResPath(media.MediaFile))
	file := n.audio[name]
	if file == nil {
		if n.audio == nil {
			n.audio = make(map[string]*pdfgo.FileSpecification)
		}
		file = n.mediaFile(media)
		n.audio[name] = file
	}
	return &pdfNavigationAction{Sound: &pdfgo.SoundAction{
		Sound: pdfgo.Sound{File: file}, Volume: float64(volume) / 100,
		Repeat: action.Repeat, Synchronous: action.Synchronous && !action.Repeat,
	}}, nil
}

// loadAudio 在绘制后读取自描述音频文件，原始内容不作采样转换
// 入参: ctx 取消上下文
// 返回: error 资源读取或取消错误
func (n *pdfNavigation) loadAudio(ctx context.Context) error {
	return n.loadMediaFiles(ctx, n.audio)
}

// movieAction 按OFD第12章选择内嵌区域或浮窗，控制动作不另建播放器
// 入参: action 视频动作, page 来源页索引，负值表示文档, source 动作来源, pages 输出页面
// 返回: *pdfNavigationAction 待关联视频动作, error 资源或参数错误
func (n *pdfNavigation) movieAction(action Movie, page int, source actionSource, pages []RenderDocumentPage) (*pdfNavigationAction, error) {
	operation := 0
	switch action.Operator {
	case "", "Play":
	case "Stop":
		operation = 1
	case "Pause":
		operation = 2
	case "Resume":
		operation = 3
	default:
		return nil, fmt.Errorf("invalid movie operator: %s", action.Operator)
	}
	media, err := n.resolveMedia(action.ResourceID)
	if err != nil {
		return nil, err
	}
	if media.Type != "Video" {
		return nil, fmt.Errorf("movie resource is not video: %s", action.ResourceID)
	}
	name := cleanPackagePath(n.source.ResPath(media.MediaFile))
	videoKey := imageResourceKey(media.ID) + ":" + name
	resource := n.video[videoKey]
	if resource == nil {
		resource = &pdfVideoResource{Path: name, Clip: &pdfgo.MediaClip{
			Subtype: "MCD", ContentType: pdfVideoContentType(media),
			File: n.mediaFile(media),
		}}
		if n.video == nil {
			n.video = make(map[string]*pdfVideoResource)
		}
		n.video[videoKey] = resource
	}
	value := &pdfMovieAction{Resource: resource, Operation: operation}
	if operation != 0 {
		return &pdfNavigationAction{Movie: value}, nil
	}
	if len(pages) == 0 || page >= len(pages) {
		return nil, fmt.Errorf("missing movie playback page")
	}
	var rect pdfgo.Rectangle
	if source.Graphic {
		if page < 0 || source.Box.W <= 0 || source.Box.H <= 0 {
			return nil, fmt.Errorf("invalid movie playback region")
		}
		const scale = 72.0 / 25.4
		box := source.Box
		rect = pdfgo.Rectangle{XMin: box.X * scale, YMin: (pages[page].Box.H - box.Y - box.H) * scale, XMax: (box.X + box.W) * scale, YMax: (pages[page].Box.H - box.Y) * scale}
	} else {
		page = 0
	}
	for _, screen := range resource.Screens {
		if screen.Page == page && screen.Screen.Rect == rect {
			value.Target = screen
			return &pdfNavigationAction{Movie: value}, nil
		}
	}
	screen := &pdfVideoScreen{Page: page, Screen: &pdfgo.ScreenAnnotation{Rect: rect, Hidden: true}, Rendition: &pdfgo.Rendition{Subtype: "MR", Clip: resource.Clip}}
	if !source.Graphic {
		screen.Rendition.Screen = pdfgo.Dictionary{"MH": pdfgo.Dictionary{"W": pdfgo.Integer(0)}, "BE": pdfgo.Dictionary{"F": pdfgo.Dictionary{"D": pdfgo.Array{pdfgo.Integer(640), pdfgo.Integer(360)}, "R": pdfgo.Integer(1)}}}
	}
	resource.Screens = append(resource.Screens, screen)
	value.Target = screen
	return &pdfNavigationAction{Movie: value}, nil
}

// writeVideo 在绘制后读取被播放的视频，原样嵌入并关联输出页面
// 入参: ctx 取消上下文, pages 输出页引用, options 替换配置
// 返回: error 资源读取或取消错误
func (n *pdfNavigation) writeVideo(ctx context.Context, pages []pdfgo.Reference, options *pdfgo.RewriteOptions) error {
	files := make(map[string]*pdfgo.FileSpecification)
	clips := make(map[string][]*pdfgo.MediaClip)
	for _, id := range slices.Sorted(maps.Keys(n.video)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		resource := n.video[id]
		for _, screen := range resource.Screens {
			if screen.Page < 0 || screen.Page >= len(pages) {
				return fmt.Errorf("missing movie playback page")
			}
			if options.ScreenAnnotations == nil {
				options.ScreenAnnotations = make(map[pdfgo.Reference][]*pdfgo.ScreenAnnotation)
			}
			ref := pages[screen.Page]
			options.ScreenAnnotations[ref] = append(options.ScreenAnnotations[ref], screen.Screen)
			files[resource.Path] = resource.Clip.File
			clips[resource.Path] = append(clips[resource.Path], resource.Clip)
		}
	}
	if err := n.loadMediaFiles(ctx, files); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(clips)) {
		for _, clip := range clips[name] {
			if clip.ContentType == "" {
				kind := detectVideoContentType(clip.File.Embedded.Data)
				if kind == "" {
					return fmt.Errorf("cannot identify video content type: %s", name)
				}
				clip.ContentType = kind
			}
		}
	}
	return ctx.Err()
}
