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
	"image/color"
	"io"
	"math"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xiaoqidun/gfxgo"
	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// xpsMaxImagePixels 定义XPS与OpenXPS读写、转换及打印统一使用的单图最大解码像素上限
const xpsMaxImagePixels uint64 = 128 << 20

// xpsStreamSession 管理单次XPS或OpenXPS流式写出期间共享的字体与图像去重缓存
type xpsStreamSession struct {
	ctx         context.Context
	writer      *xpsgo.StreamWriter
	renderer    *Renderer
	compression CompressionOptions
	fonts       map[[32]byte]*xpsExportFont
	images      map[[32]byte]xpsExportImage
	pageAnchors map[int][]xpsPageAnchor
	anchorSeen  map[string]bool
	glyphBounds map[xpsGlyphBoundsKey]Box
	err         error
}

// xpsGlyphBoundsKey 按字体、字形与毫米字号缓存XPS字形包围盒
type xpsGlyphBoundsKey struct {
	digest [32]byte
	font   *PreparedFont
	gid    uint16
	size   float64
}

// xpsPageAnchor 记录目标页面需注入的命名坐标锚点
type xpsPageAnchor struct {
	name string
	x    float64
	y    float64
}

// xpsExportFont 缓存延迟子集化注册后的字体URI及解析模型
type xpsExportFont struct {
	uri      string
	resource *xpsgo.FontResource
}

// xpsExportImage 缓存已写入流式写出器的图像URI与96DPI逻辑视图框尺寸
type xpsExportImage struct {
	uri      string
	viewboxW float64
	viewboxH float64
}

// RenderXPS 按指定方言流式输出多页XPS 1.0或OpenXPS文档，保留文字、矢量、图像、书签、链接与元数据
// 入参: ctx 取消Context, r 渲染器, format 格式标识xps或oxps, pages 待输出页面列表, writer 输出流, progress 进度回调
// 返回: error 导出或取消错误
func (DefaultBackend) RenderXPS(ctx context.Context, r *Renderer, format string, pages []RenderDocumentPage, writer io.Writer, progress func(int, int) error) error {
	if r == nil {
		return fmt.Errorf("renderer is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(pages) == 0 {
		return fmt.Errorf("no pages found")
	}
	xpsFormat, err := codecxps.OutputFormat(format)
	if err != nil {
		return err
	}
	for i, page := range pages {
		if !rasterPositive(page.Box.W) || !rasterPositive(page.Box.H) {
			return fmt.Errorf("invalid XPS page %d size: %g x %g", i+1, page.Box.W, page.Box.H)
		}
	}
	swOpts := xpsStreamWriteOptions(r.compression, false)
	sw, err := xpsgo.NewStreamWriter(ctx, writer, xpsFormat, &swOpts)
	if err != nil {
		return err
	}
	session := &xpsStreamSession{
		ctx:         ctx,
		writer:      sw,
		renderer:    r,
		compression: r.compression,
		fonts:       make(map[[32]byte]*xpsExportFont),
		images:      make(map[[32]byte]xpsExportImage),
	}
	if err := session.writeDocumentPages(ctx, r, pages, progress); err != nil {
		return err
	}
	if !r.printing {
		if err := session.writeMetadata(ctx, r); err != nil {
			return err
		}
	}
	return sw.Close(ctx)
}

// xpsStreamWriteOptions 根据OFD压缩策略与流式交错参数构造xpsgo.StreamWriteOptions
// 入参: compression OFD压缩选项, earlyContentTypes 是否前置写入内容类型表
// 返回: xpsgo.StreamWriteOptions 流式写出选项
func xpsStreamWriteOptions(compression CompressionOptions, earlyContentTypes bool) xpsgo.StreamWriteOptions {
	swOpts := xpsgo.DefaultStreamWriteOptions()
	swOpts.AutoDiscard = true
	swOpts.Compact = true
	swOpts.EarlyContentTypes = earlyContentTypes
	swOpts.MaxImagePixels = xpsMaxImagePixels
	switch compression.Mode {
	case CompressionLossless, CompressionLossy:
		swOpts.Compression = xpsgo.CompressionOptimize
	default:
		swOpts.Compression = xpsgo.CompressionDeflate
	}
	return swOpts
}

// writeDocumentPages 在当前StreamWriter中开启一个固定文档并逐页写出全部内容与大纲
// 入参: ctx 取消Context, r 渲染器, pages 页面列表, progress 进度回调
// 返回: error 写出错误
func (s *xpsStreamSession) writeDocumentPages(ctx context.Context, r *Renderer, pages []RenderDocumentPage, progress func(int, int) error) error {
	docIdx, err := s.writer.BeginDocument(ctx)
	if err != nil {
		return err
	}
	docPart, _ := s.writer.DocumentPart(docIdx)
	geometry, err := r.Geometry()
	if err != nil {
		return err
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	pageIDToIndex := make(map[string]int, len(pages))
	for i, p := range pages {
		if p.Source.ID != "" {
			pageIDToIndex[p.Source.ID] = i
		} else if p.Content != nil && p.Content.ID != "" {
			pageIDToIndex[p.Content.ID] = i
		}
	}
	s.pageAnchors = make(map[int][]xpsPageAnchor)
	s.anchorSeen = make(map[string]bool)
	var cachedLinks map[int][]PageLink
	if !r.printing {
		cachedLinks, err = s.collectNavigationAnchors(ctx, r, docIdx, pages, pageIDToIndex)
		if err != nil {
			return err
		}
	}
	pageParts := make([]string, len(pages))
	for i := range pages {
		if err := ctx.Err(); err != nil {
			return err
		}
		content, err := pages[i].ReadContent(ctx, r.reader)
		if err != nil {
			return fmt.Errorf("failed to read page %d: %w", i+1, err)
		}
		wXPS := pages[i].Box.W * codecxps.UnitPerMM
		hXPS := pages[i].Box.H * codecxps.UnitPerMM
		xpsPage := xpsgo.NewPage(wXPS, hXPS, "zh-CN")
		anchorName := fmt.Sprintf("page_%d_%d", docIdx+1, i+1)
		xpsPage.Name = anchorName
		xpsPage.LinkTargets = append(xpsPage.LinkTargets, anchorName)
		pr := &xpsPageRenderer{
			ctx:      ctx,
			session:  s,
			renderer: r,
			geometry: geometry,
			page:     xpsPage,
			widthMM:  pages[i].Box.W,
			heightMM: pages[i].Box.H,
		}
		if err := pr.renderPage(content, !r.transparentBackground); err != nil {
			return fmt.Errorf("failed to render XPS page %d: %w", i+1, err)
		}
		if s.err != nil {
			return fmt.Errorf("failed to render XPS page %d: %w", i+1, s.err)
		}
		if !r.printing {
			s.appendPageAnchors(xpsPage, i)
			s.appendPageLinks(cachedLinks[i], xpsPage, docIdx, docPart, pages, pageIDToIndex)
		}
		pagePart, err := s.writer.AddPage(ctx, xpsPage)
		if err != nil {
			return fmt.Errorf("failed to write XPS page %d: %w", i+1, err)
		}
		pageParts[i] = pagePart
		pages[i].Content = nil
		if progress != nil {
			if err := progress(i+1, len(pages)); err != nil {
				return err
			}
		}
	}
	if !r.printing {
		if err := s.writeOutlines(ctx, r, docIdx, docPart, pages, pageParts, pageIDToIndex); err != nil {
			return err
		}
	}
	return s.writer.EndDocument(ctx)
}

// unpremultiplyRGBA 将预乘color.RGBA还原为非预乘color.NRGBA
// 入参: c 预乘RGBA颜色
// 返回: color.NRGBA 非预乘颜色
func unpremultiplyRGBA(c color.RGBA) color.NRGBA {
	if c.A == 0 {
		return color.NRGBA{}
	}
	if c.A == 255 {
		return color.NRGBA{R: c.R, G: c.G, B: c.B, A: 255}
	}
	a := uint32(c.A)
	return color.NRGBA{
		R: uint8(min(255, (uint32(c.R)*255+a/2)/a)),
		G: uint8(min(255, (uint32(c.G)*255+a/2)/a)),
		B: uint8(min(255, (uint32(c.B)*255+a/2)/a)),
		A: c.A,
	}
}

// registerDestAnchor 为OFD跳转目标分配或复用XPS整页或页内精确坐标锚点名称
// 入参: docIdx 当前文档序号, targetIdx 目标零基页序, pages 待导出页面列表, dest 跳转目标
// 返回: string XPS命名锚点名称
func (s *xpsStreamSession) registerDestAnchor(docIdx, targetIdx int, pages []RenderDocumentPage, dest *Dest) string {
	pageAnchor := fmt.Sprintf("page_%d_%d", docIdx+1, targetIdx+1)
	if dest == nil || targetIdx < 0 || targetIdx >= len(pages) {
		return pageAnchor
	}
	if dest.Left == nil && dest.Top == nil && (dest.Type == "" || dest.Type == "Fit" || dest.Type == "FitB") {
		return pageAnchor
	}
	pageBox := pages[targetIdx].Box
	leftMM, topMM := 0.0, 0.0
	if dest.Left != nil && finite(*dest.Left) {
		leftMM = *dest.Left - pageBox.X
	}
	if dest.Top != nil && finite(*dest.Top) {
		topMM = *dest.Top - pageBox.Y
	}
	maxW := max(0.0, pageBox.W-0.01)
	maxH := max(0.0, pageBox.H-0.01)
	leftMM = min(max(0.0, leftMM), maxW)
	topMM = min(max(0.0, topMM), maxH)
	xXPS := leftMM * codecxps.UnitPerMM
	yXPS := topMM * codecxps.UnitPerMM
	qx := int64(math.Round(xXPS * 100))
	qy := int64(math.Round(yXPS * 100))
	name := fmt.Sprintf("dest_%d_%d_%d_%d", docIdx+1, targetIdx+1, qx, qy)
	if !s.anchorSeen[name] {
		s.anchorSeen[name] = true
		s.pageAnchors[targetIdx] = append(s.pageAnchors[targetIdx], xpsPageAnchor{name: name, x: xXPS, y: yXPS})
	}
	return name
}

// collectNavigationAnchors 在逐页写出前预扫大纲与页内跳转，收集需注入目标页的精确坐标锚点并缓存每页链接
// 入参: ctx 取消Context, r 渲染器, docIdx 文档序号, pages 待导出页面列表, pageIDToIndex 页ID到导出页序映射
// 返回: map[int][]PageLink 每页链接缓存, error 读取或取消错误
func (s *xpsStreamSession) collectNavigationAnchors(ctx context.Context, r *Renderer, docIdx int, pages []RenderDocumentPage, pageIDToIndex map[string]int) (map[int][]PageLink, error) {
	if r.reader != nil {
		doc, err := r.reader.docContext(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		} else if doc != nil && len(doc.Outlines.OutlineElem) > 0 {
			bookmarks := xpsDocumentBookmarks(doc)
			var walkOutlines func(nodes []OutlineElem)
			walkOutlines = func(nodes []OutlineElem) {
				for _, node := range nodes {
					for _, act := range node.Actions {
						if dest := gotoDest(act.Goto, bookmarks); dest != nil && dest.PageID != "" {
							if targetIdx, ok := resourceValue(pageIDToIndex, dest.PageID); ok {
								s.registerDestAnchor(docIdx, targetIdx, pages, dest)
								break
							}
						}
					}
					if len(node.OutlineElem) > 0 {
						walkOutlines(node.OutlineElem)
					}
				}
			}
			walkOutlines(doc.Outlines.OutlineElem)
		}
	}
	var pageLinks map[int][]PageLink
	for i := range pages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pageCopy := pages[i]
		content, err := pageCopy.ReadContent(ctx, r.reader)
		if err != nil {
			return nil, fmt.Errorf("failed to read page %d: %w", i+1, err)
		}
		if content == nil {
			continue
		}
		links, err := r.PageLinksContext(ctx, content)
		if err != nil {
			return nil, fmt.Errorf("failed to read page %d links: %w", i+1, err)
		}
		if len(links) == 0 {
			continue
		}
		if pageLinks == nil {
			pageLinks = make(map[int][]PageLink)
		}
		pageLinks[i] = links
		for _, link := range links {
			if link.URI == "" && link.Dest != nil && link.Dest.PageID != "" {
				if targetIdx, ok := resourceValue(pageIDToIndex, link.Dest.PageID); ok {
					s.registerDestAnchor(docIdx, targetIdx, pages, link.Dest)
				}
			}
		}
	}
	return pageLinks, nil
}

// appendPageAnchors 向目标XPS页追加透明无画刷命名路径元素并登记至LinkTargets以支持页内精确跳转
// 入参: xpsPage 目标XPS页, pageIdx 当前导出零基页序
func (s *xpsStreamSession) appendPageAnchors(xpsPage *xpsgo.Page, pageIdx int) {
	anchors := s.pageAnchors[pageIdx]
	for _, anchor := range anchors {
		geo, err := xpsgo.NewGeometryBuilder(xpsgo.GeometryNonZero).
			MoveTo(xpsgo.Point{X: anchor.x, Y: anchor.y}).
			LineTo(xpsgo.Point{X: anchor.x + 0.01, Y: anchor.y}).
			LineTo(xpsgo.Point{X: anchor.x + 0.01, Y: anchor.y + 0.01}).
			Close().
			Build()
		if err != nil {
			continue
		}
		marker := xpsgo.NewPath(geo)
		marker.Name = anchor.name
		xpsPage.Elements = append(xpsPage.Elements, marker)
		xpsPage.LinkTargets = append(xpsPage.LinkTargets, anchor.name)
	}
}

// gfxPathToXPSGeometry 将OFD页面左上角原点毫米坐标系的gfxgo路径转换为XPS Geometry
// 入参: path 源路径, rule 填充规则
// 返回: *xpsgo.Geometry XPS路径几何, error 构建错误
func gfxPathToXPSGeometry(path gfxgo.Path, rule xpsgo.GeometryFillRule) (*xpsgo.Geometry, error) {
	if path.Empty() {
		return nil, nil
	}
	curves := path.ToCurves(0.01)
	gb := xpsgo.NewGeometryBuilder(rule)
	mapPt := func(pt gfxgo.Point) xpsgo.Point {
		return xpsgo.Point{X: pt.X * codecxps.UnitPerMM, Y: pt.Y * codecxps.UnitPerMM}
	}
	var movePt xpsgo.Point
	pendingMove := false
	hasFigure := false
	hasSeg := false
	commitMove := func() bool {
		if pendingMove {
			gb.MoveTo(movePt)
			pendingMove = false
			hasFigure = true
			hasSeg = false
			return true
		}
		return hasFigure
	}
	for seg := range curves.Segments() {
		switch seg.Verb {
		case gfxgo.VerbMove:
			movePt = mapPt(seg.P0)
			pendingMove = true
			hasSeg = false
		case gfxgo.VerbLine:
			if commitMove() {
				gb.LineTo(mapPt(seg.P0))
				hasSeg = true
			}
		case gfxgo.VerbQuad:
			if commitMove() {
				gb.QuadTo(mapPt(seg.P0), mapPt(seg.P1))
				hasSeg = true
			}
		case gfxgo.VerbCubic:
			if commitMove() {
				gb.CubicTo(mapPt(seg.P0), mapPt(seg.P1), mapPt(seg.P2))
				hasSeg = true
			}
		case gfxgo.VerbClose:
			if hasSeg {
				gb.Close()
				hasSeg = false
				pendingMove = true
			}
		}
	}
	if !hasFigure {
		return nil, nil
	}
	return gb.Build()
}

// svgLinkPathToXPSGeometry 将OFD页面左上角原点毫米坐标系的SVG热区路径转换为XPS Geometry
// 入参: svgPath SVG路径字符串
// 返回: *xpsgo.Geometry XPS路径几何
func svgLinkPathToXPSGeometry(svgPath string) *xpsgo.Geometry {
	parsed, err := gfxgo.ParseSVGPath(svgPath)
	if err != nil || parsed.Empty() {
		return nil
	}
	geo, err := gfxPathToXPSGeometry(parsed, xpsgo.GeometryNonZero)
	if err != nil || geo == nil || len(geo.Figures) == 0 {
		return nil
	}
	return geo
}

// appendPageLinks 将OFD页面中的跳转与外链动作映射为XPS透明热区NavigateURI元素
// 入参: links 预扫描缓存的页面链接, xpsPage 目标XPS页, docIdx 当前文档索引, docPart 文档部件URI, pages 待导出页面列表, pageIDToIndex 页ID到索引映射
func (s *xpsStreamSession) appendPageLinks(links []PageLink, xpsPage *xpsgo.Page, docIdx int, docPart string, pages []RenderDocumentPage, pageIDToIndex map[string]int) {
	if docPart == "" || len(links) == 0 {
		return
	}
	for _, link := range links {
		uri := ""
		if link.URI != "" {
			if candidate := strings.TrimSpace(link.URI); candidate != "" && !strings.ContainsAny(candidate, "\r\n\t\x00") && sanitizeXMLString(candidate) == candidate {
				if u, uErr := url.Parse(candidate); uErr == nil && (u.Scheme != "" || strings.HasPrefix(candidate, "//")) {
					uri = candidate
				}
			}
		} else if link.Dest != nil && link.Dest.PageID != "" {
			if targetIdx, ok := resourceValue(pageIDToIndex, link.Dest.PageID); ok {
				anchor := s.registerDestAnchor(docIdx, targetIdx, pages, link.Dest)
				uri = fmt.Sprintf("%s#%s", docPart, anchor)
			}
		}
		if uri == "" {
			continue
		}
		var geo *xpsgo.Geometry
		if link.Path != "" {
			geo = svgLinkPathToXPSGeometry(link.Path)
		}
		if geo == nil {
			lb := link.Box
			if lb.W <= 0 || lb.H <= 0 {
				continue
			}
			x0 := lb.X * codecxps.UnitPerMM
			y0 := lb.Y * codecxps.UnitPerMM
			x1 := (lb.X + lb.W) * codecxps.UnitPerMM
			y1 := (lb.Y + lb.H) * codecxps.UnitPerMM
			var err error
			geo, err = xpsgo.NewGeometryBuilder(xpsgo.GeometryNonZero).
				MoveTo(xpsgo.Point{X: x0, Y: y0}).
				LineTo(xpsgo.Point{X: x1, Y: y0}).
				LineTo(xpsgo.Point{X: x1, Y: y1}).
				LineTo(xpsgo.Point{X: x0, Y: y1}).
				Close().
				Build()
			if err != nil {
				continue
			}
		}
		hotspot := xpsgo.NewPath(geo)
		hotspot.Fill = xpsgo.SolidBrush(nil)
		u := uri
		hotspot.NavigateURI = &u
		xpsPage.Elements = append(xpsPage.Elements, hotspot)
	}
}

// xpsDocumentBookmarks 提取文档命名书签映射，供大纲与跳转目标解析
// 入参: doc OFD文档模型
// 返回: map[string]Dest 书签名到跳转目标映射
func xpsDocumentBookmarks(doc *Document) map[string]Dest {
	if doc == nil || len(doc.Bookmarks.Bookmark) == 0 {
		return nil
	}
	bookmarks := make(map[string]Dest, len(doc.Bookmarks.Bookmark))
	for _, item := range doc.Bookmarks.Bookmark {
		if item.Name != "" {
			bookmarks[item.Name] = item.Dest
		}
	}
	return bookmarks
}

// resolveOutlineNodeTarget 查找大纲节点自身或子孙中首个位于导出页集内的有效跳转目标
// 入参: node 大纲节点, pageIDToIndex 页ID到索引映射, bookmarks 文档命名书签映射
// 返回: int 导出页索引，未命中返回-1, *Dest 对应跳转目标
func resolveOutlineNodeTarget(node OutlineElem, pageIDToIndex map[string]int, bookmarks map[string]Dest) (int, *Dest) {
	for _, act := range node.Actions {
		if dest := gotoDest(act.Goto, bookmarks); dest != nil && dest.PageID != "" {
			if idx, ok := resourceValue(pageIDToIndex, dest.PageID); ok {
				return idx, dest
			}
		}
	}
	for _, child := range node.OutlineElem {
		if idx, dest := resolveOutlineNodeTarget(child, pageIDToIndex, bookmarks); idx >= 0 {
			return idx, dest
		}
	}
	return -1, nil
}

// writeOutlines 将OFD文档目录大纲树映射为XPS DocumentStructure并写入流式写出器
// 入参: ctx 取消Context, r 渲染器, docIdx 文档序号, docPart 文档部件URI, pages 待导出页面列表, pageParts 已写出页部件列表, pageIDToIndex 页ID映射
// 返回: error 写入错误
func (s *xpsStreamSession) writeOutlines(ctx context.Context, r *Renderer, docIdx int, docPart string, pages []RenderDocumentPage, pageParts []string, pageIDToIndex map[string]int) error {
	if r.reader == nil || len(pageParts) == 0 || docPart == "" {
		return nil
	}
	doc, err := r.reader.docContext(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return nil
	}
	if doc == nil || len(doc.Outlines.OutlineElem) == 0 {
		return nil
	}
	bookmarks := xpsDocumentBookmarks(doc)
	var entries []xpsgo.OutlineEntry
	var walk func(nodes []OutlineElem, level int32)
	walk = func(nodes []OutlineElem, level int32) {
		for _, node := range nodes {
			targetIdx, targetDest := resolveOutlineNodeTarget(node, pageIDToIndex, bookmarks)
			if targetIdx < 0 || targetIdx >= len(pageParts) {
				continue
			}
			anchor := s.registerDestAnchor(docIdx, targetIdx, pages, targetDest)
			target := fmt.Sprintf("%s#%s", docPart, anchor)
			desc := strings.TrimSpace(sanitizeXMLString(node.Title))
			if desc == "" {
				desc = fmt.Sprintf("Page %d", targetIdx+1)
			}
			entries = append(entries, xpsgo.OutlineEntry{
				Level:       level,
				Target:      target,
				Description: desc,
			})
			if len(node.OutlineElem) > 0 {
				walk(node.OutlineElem, level+1)
			}
		}
	}
	walk(doc.Outlines.OutlineElem, 1)
	if len(entries) == 0 {
		return nil
	}
	structure := &xpsgo.DocumentStructure{
		Outline: &xpsgo.DocumentOutline{
			Language: "zh-CN",
			Entries:  entries,
		},
	}
	return s.writer.SetDocumentStructure(ctx, docIdx, structure)
}

// formatXPSCoreDate 将OFD日期文本格式化为OPC核心属性可接受的完整UTC W3CDTF时间戳
// 入参: value 源日期文本
// 返回: string 格式化后的UTC时间戳，非法或缺少日精度时返回空
func formatXPSCoreDate(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	if parsed, err := time.Parse("2006-01-02", trimmed); err == nil {
		return parsed.UTC().Format("2006-01-02T15:04:05Z")
	}
	if date, day, _, err := codecpdf.MetadataDate(trimmed, true); err == nil && day {
		return date.UTC().Format("2006-01-02T15:04:05Z")
	}
	for _, layout := range []string{"2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05", "20060102150405", "20060102"} {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			return parsed.UTC().Format("2006-01-02T15:04:05Z")
		}
	}
	if strings.HasPrefix(trimmed, "D:") {
		if date, day, _, err := codecpdf.MetadataDate(trimmed, false); err == nil && day {
			return date.UTC().Format("2006-01-02T15:04:05Z")
		}
	}
	return ""
}

// sanitizeXMLString 清除非法UTF-8序列与XML 1.0禁止的控制字符
// 入参: s 源文本
// 返回: string 净化后的XML安全文本
func sanitizeXMLString(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if r == 0x09 || r == 0x0A || r == 0x0D || (r >= 0x20 && r <= 0xD7FF) || (r >= 0xE000 && r <= 0xFFFD) || (r >= 0x10000 && r <= 0x10FFFF) {
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}

// writeMetadata 将OFD DocInfo映射为OPC CoreProperties写入流式写出器
// 入参: ctx 取消Context, r 渲染器
// 返回: error 写入错误
func (s *xpsStreamSession) writeMetadata(ctx context.Context, r *Renderer) error {
	if r.reader == nil || r.reader.ofd == nil {
		return nil
	}
	docIdx := r.reader.DocumentIndex()
	if docIdx < 0 || docIdx >= len(r.reader.ofd.DocBody) {
		return nil
	}
	info := r.reader.ofd.DocBody[docIdx].DocInfo
	props := xpsgo.CoreProperties{}
	hasAny := false
	setStr := func(dst **string, val string) {
		if v := strings.TrimSpace(sanitizeXMLString(val)); v != "" {
			*dst = &v
			hasAny = true
		}
	}
	setStr(&props.Title, info.Title)
	setStr(&props.Creator, info.Author)
	setStr(&props.Subject, info.Subject)
	setStr(&props.Description, info.Abstract)
	setStr(&props.Category, info.DocUsage)
	setStr(&props.Identifier, info.DocID)
	setStr(&props.Created, formatXPSCoreDate(info.CreationDate))
	setStr(&props.Modified, formatXPSCoreDate(info.ModDate))
	if len(info.Keywords) > 0 {
		joined := strings.Join(info.Keywords, ", ")
		setStr(&props.Keywords, joined)
	}
	if !hasAny {
		return nil
	}
	return s.writer.SetCoreProperties(ctx, props)
}
