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
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// flowLayoutState 维护单次流式排版事务中的游标位置、页面尺寸、字体缓存与待提交标引
type flowLayoutState struct {
	ctx           context.Context
	editor        *Editor
	spec          FlowDocument
	pageW         float64
	pageH         float64
	marginTop     float64
	marginBottom  float64
	marginLeft    float64
	marginRight   float64
	docColor      string
	docSize       float64
	defaultFontID string
	resolvedFonts map[string]string
	curPage       int
	addedPages    int
	contentX      float64
	contentW      float64
	topY          float64
	limitY        float64
	cursorY       float64
	atPageTop     bool
	objectIDs     []string
	richMetaItems []richTextMetadataItem
}

// AppendFlowContent 按流式文档规范自动计算行高、分页与跨页续表，整批写入单步撤销事务
// 入参: ctx 取消Context（可为nil）, startPage 起始零基页码（负值表示末页）, startY 起始纵坐标毫米（<=0表示顶边距）, spec 流式文档规范
// 返回: FlowResult 排版页码范围与创建对象标识, error 校验、字体或提交错误
func (e *Editor) AppendFlowContent(ctx context.Context, startPage int, startY float64, spec FlowDocument) (FlowResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return FlowResult{}, err
	}
	if err := spec.Validate(); err != nil {
		return FlowResult{}, err
	}
	var result FlowResult
	err := e.Transaction(func(e *Editor) error {
		st, resolvedStartPage, err := newFlowLayoutState(ctx, e, startPage, startY, spec)
		if err != nil {
			return err
		}
		for _, blk := range spec.Blocks {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := st.appendBlock(blk); err != nil {
				return err
			}
		}
		if err := e.appendRichTextAggregateMetadataBatch(ctx, st.richMetaItems); err != nil {
			return err
		}
		if spec.HeaderFooter != nil {
			rule := *spec.HeaderFooter
			if strings.TrimSpace(rule.Header.Font) == "" && rule.Header.hasText(rule.DifferentFirst, rule.DifferentOddEven) {
				rule.Header.Font = st.defaultFontID
			}
			if strings.TrimSpace(rule.Footer.Font) == "" && rule.Footer.hasText(rule.DifferentFirst, rule.DifferentOddEven) {
				rule.Footer.Font = st.defaultFontID
			}
			if _, err := e.ApplyHeaderFooter(ctx, rule); err != nil {
				return err
			}
		}
		result = FlowResult{
			StartPage:  resolvedStartPage,
			EndPage:    st.curPage,
			AddedPages: st.addedPages,
			ObjectIDs:  st.objectIDs,
			CursorY:    st.cursorY,
		}
		return nil
	})
	if err != nil {
		return FlowResult{}, err
	}
	return result, nil
}

// newFlowLayoutState 初始化流式排版上下文、首页尺寸、边距、默认字体与起始游标
// 入参: ctx 取消Context, e 编辑器实例, startPage 起始页码, startY 起始纵坐标, spec 流式规范
// 返回: *flowLayoutState 排版状态, int 实际起始零基页码, error 初始化错误
func newFlowLayoutState(ctx context.Context, e *Editor, startPage int, startY float64, spec FlowDocument) (*flowLayoutState, int, error) {
	pageW, pageH := spec.PageWidth, spec.PageHeight
	addedPages := 0
	if len(e.pages) == 0 {
		if pageW <= 0 {
			pageW = defaultFlowPageWidth
		}
		if pageH <= 0 {
			pageH = defaultFlowPageHeight
		}
		if _, err := e.AddPage(pageW, pageH); err != nil {
			return nil, 0, err
		}
		addedPages++
		startPage = 0
	} else {
		if startPage < 0 {
			startPage = len(e.pages) - 1
		}
		if startPage >= len(e.pages) {
			return nil, 0, fmt.Errorf("page index %d out of range", startPage)
		}
	}
	phys, err := e.pageAreaBox(startPage)
	if err != nil {
		return nil, 0, err
	}
	if pageW <= 0 {
		pageW = phys.W
	}
	if pageH <= 0 {
		pageH = phys.H
	}
	defaultFontID, _, err := e.resolveHeaderFooterBandFont(ctx, spec.Font, true)
	if err != nil {
		return nil, 0, fmt.Errorf("流式排版缺少可用字体: %w", err)
	}
	marginVal := func(v float64) float64 {
		if v > 0 {
			return v
		}
		return defaultFlowMargin
	}
	docSize := spec.FontSize
	if docSize <= 0 {
		docSize = defaultFlowFontSize
	}
	st := &flowLayoutState{
		ctx:           ctx,
		editor:        e,
		spec:          spec,
		pageW:         pageW,
		pageH:         pageH,
		marginTop:     marginVal(spec.MarginTop),
		marginBottom:  marginVal(spec.MarginBottom),
		marginLeft:    marginVal(spec.MarginLeft),
		marginRight:   marginVal(spec.MarginRight),
		docColor:      normalizeFlowColor(spec.Color, defaultFlowTextColor),
		docSize:       docSize,
		defaultFontID: defaultFontID,
		resolvedFonts: map[string]string{
			"":                         defaultFontID,
			strings.TrimSpace(spec.Font): defaultFontID,
			defaultFontID:              defaultFontID,
		},
		curPage:   startPage,
		addedPages: addedPages,
		objectIDs: []string{},
	}
	st.applyPageMetrics(phys)
	st.cursorY = st.topY
	if finite(startY) && startY > st.cursorY {
		st.cursorY = startY
	}
	st.atPageTop = st.cursorY <= st.topY+0.01
	return st, startPage, nil
}

// applyPageMetrics 根据当前页面物理框计算正文可用水平与纵向边界
// 入参: box 页面物理边界框
func (s *flowLayoutState) applyPageMetrics(box Box) {
	ml := min(s.marginLeft, box.W*0.35)
	mr := min(s.marginRight, box.W*0.35)
	mt := min(s.marginTop, box.H*0.35)
	mb := min(s.marginBottom, box.H*0.35)
	s.contentX = box.X + ml
	s.contentW = max(10.0, box.W-ml-mr)
	s.topY = box.Y + mt
	s.limitY = box.Y + box.H - mb
}

// resolveFont 带缓存解析块级字体标识，空值回退到文档默认字体
// 入参: fontID 请求字体标识
// 返回: string 已解析字体标识, error 字体解析错误
func (s *flowLayoutState) resolveFont(fontID string) (string, error) {
	key := strings.TrimSpace(fontID)
	if cached, ok := s.resolvedFonts[key]; ok {
		return cached, nil
	}
	resolved, _, err := s.editor.resolveHeaderFooterBandFont(s.ctx, key, true)
	if err != nil {
		return "", fmt.Errorf("流式排版缺少可用字体: %w", err)
	}
	s.resolvedFonts[key] = resolved
	return resolved, nil
}

// nextPage 切换至下一页或在末页自动新增页面并重置游标到顶边距
// 返回: error 增页或页框读取错误
func (s *flowLayoutState) nextPage() error {
	if s.curPage+1 < len(s.editor.pages) {
		s.curPage++
	} else {
		if _, err := s.editor.AddPage(s.pageW, s.pageH); err != nil {
			return err
		}
		s.addedPages++
		s.curPage = len(s.editor.pages) - 1
	}
	box, err := s.editor.pageAreaBox(s.curPage)
	if err != nil {
		return err
	}
	s.applyPageMetrics(box)
	s.cursorY = s.topY
	s.atPageTop = true
	return nil
}

// placeRichText 无副作用测高并按需换页后复用排版结果落盘富文本对象与批量标引
// 入参: rt 富文本模型, insetX 左侧缩进毫米, spaceBefore 段前距毫米, spaceAfter 段后距毫米
// 返回: error 排版或写入错误
func (s *flowLayoutState) placeRichText(rt RichText, insetX, spaceBefore, spaceAfter float64) error {
	if !s.atPageTop && spaceBefore > 0 {
		s.cursorY += spaceBefore
	}
	if err := rt.Validate(); err != nil {
		return err
	}
	curW := max(10.0, s.contentW-insetX)
	layoutRes, err := func() (richLayout, error) {
		defer s.editor.bindPageIndex(s.curPage)()
		return s.editor.layoutRichText(rt, curW)
	}()
	if err != nil {
		return err
	}
	frameH := layoutRes.bounds.Y + layoutRes.bounds.H
	h := frameH - min(0, layoutRes.bounds.Y)
	if !s.atPageTop && s.cursorY+h > s.limitY+0.05 {
		if err := s.nextPage(); err != nil {
			return err
		}
		nextW := max(10.0, s.contentW-insetX)
		if nextW != curW {
			curW = nextW
			layoutRes, err = func() (richLayout, error) {
				defer s.editor.bindPageIndex(s.curPage)()
				return s.editor.layoutRichText(rt, curW)
			}()
			if err != nil {
				return err
			}
		}
	}
	unbind := s.editor.bindPageIndex(s.curPage)
	obj, meta, err := s.editor.prepareRichTextFromLayout(Box{X: s.contentX + insetX, Y: s.cursorY, W: curW, H: 1}, rt, layoutRes)
	unbind()
	if err != nil {
		return err
	}
	id, err := s.editor.AddObject(s.curPage, obj)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	s.richMetaItems = append(s.richMetaItems, richTextMetadataItem{page: s.curPage, id: id, payload: payload})
	s.objectIDs = append(s.objectIDs, id)
	s.cursorY += max(meta.Frame.H, meta.Extent.H) + spaceAfter
	s.atPageTop = false
	return nil
}

// appendBlock 按块类型分发执行单个流式排版块
// 入参: blk 流式排版块
// 返回: error 排版或写入错误
func (s *flowLayoutState) appendBlock(blk FlowBlock) error {
	switch blk.Type {
	case FlowBlockPageBreak:
		return s.nextPage()
	case FlowBlockSpacer:
		return s.appendSpacer(blk)
	case FlowBlockDivider:
		return s.appendDivider(blk)
	case FlowBlockTitle, FlowBlockHeading, FlowBlockParagraph:
		return s.appendTextBlock(blk)
	case FlowBlockList:
		return s.appendListBlock(blk)
	case FlowBlockTable:
		return s.appendTableBlock(blk)
	}
	return nil
}

// appendSpacer 插入垂直留白并在超底边距时自动换页
// 入参: blk 留白块
// 返回: error 换页错误
func (s *flowLayoutState) appendSpacer(blk FlowBlock) error {
	h := blk.Height
	if h <= 0 {
		h = defaultFlowSpacerHeight
	}
	if s.atPageTop {
		return nil
	}
	if s.cursorY+h > s.limitY {
		return s.nextPage()
	}
	s.cursorY += h
	return nil
}

// appendDivider 绘制水平分隔线矢量路径并推进游标
// 入参: blk 分隔线块
// 返回: error 写入错误
func (s *flowLayoutState) appendDivider(blk FlowBlock) error {
	sb := blk.SpaceBefore
	if sb <= 0 {
		sb = 2.0
	}
	sa := blk.SpaceAfter
	if sa <= 0 {
		sa = 4.0
	}
	lw := blk.LineWidth
	if lw <= 0 {
		lw = defaultFlowDividerWidth
	}
	boxH := max(lw, 0.2)
	if !s.atPageTop {
		s.cursorY += sb
	}
	if !s.atPageTop && s.cursorY+boxH > s.limitY {
		if err := s.nextPage(); err != nil {
			return err
		}
	}
	stroke, fill := true, false
	color := normalizeFlowColor(blk.Color, defaultFlowDividerColor)
	box := Box{X: s.contentX, Y: s.cursorY, W: s.contentW, H: boxH}
	midY := box.H / 2
	id, err := s.editor.AddObject(s.curPage, GraphicObject{
		Type: "PathObject",
		PathObject: &PathObject{
			Boundary:        editorBoxString(box),
			LineWidth:       lw,
			LineWidthSet:    true,
			Stroke:          &stroke,
			Fill:            &fill,
			StrokeColor:     &StrokeColor{Value: color},
			AbbreviatedData: fmt.Sprintf("M 0 %s L %s %s", ofdNumber(midY), ofdNumber(box.W), ofdNumber(midY)),
		},
	})
	if err != nil {
		return err
	}
	s.objectIDs = append(s.objectIDs, id)
	s.cursorY += box.H + sa
	s.atPageTop = false
	return nil
}

// appendTextBlock 排版标题、多级标题或正文段落块（自动按换行分段与换页）
// 入参: blk 文本排版块
// 返回: error 字体或排版错误
func (s *flowLayoutState) appendTextBlock(blk FlowBlock) error {
	text := strings.ReplaceAll(strings.ReplaceAll(blk.Text, "\r\n", "\n"), "\r", "\n")
	if strings.TrimSpace(text) == "" {
		return nil
	}
	fontID, err := s.resolveFont(blk.Font)
	if err != nil {
		return err
	}
	size := blk.FontSize
	align := strings.ToLower(strings.TrimSpace(blk.Align))
	sb := blk.SpaceBefore
	sa := blk.SpaceAfter
	var bold bool
	switch blk.Type {
	case FlowBlockTitle:
		if size <= 0 {
			size = defaultFlowTitleSize
		}
		bold = true
		if align == "" {
			align = "center"
		}
		if sa <= 0 {
			sa = 5.0
		}
	case FlowBlockHeading:
		if size <= 0 {
			size = flowHeadingSize(blk.Level)
		}
		bold = true
		if align == "" {
			align = "left"
		}
		if sb <= 0 {
			sb = 4.0
		}
		if sa <= 0 {
			sa = 2.5
		}
	case FlowBlockParagraph:
		if size <= 0 {
			size = s.docSize
		}
		bold = blk.Bold
		if align == "" {
			align = "left"
		}
		if sa <= 0 {
			sa = 2.8
		}
	}
	lh := blk.LineHeight
	if lh <= 0 {
		lh = s.spec.LineHeight
	}
	if lh <= 0 {
		lh = math.Round(size*1.55*100) / 100
	}
	format := TextFormat{
		Font:      fontID,
		Size:      size,
		Color:     normalizeFlowColor(blk.Color, s.docColor),
		Bold:      bold,
		Italic:    blk.Italic,
		Underline: blk.Underline,
	}
	layout := TextLayout{
		AutoBidi:        true,
		Wrap:            true,
		Align:           align,
		LineHeight:      lh,
		FirstLineIndent: blk.Indent,
	}
	placedFirst := false
	for _, p := range strings.Split(text, "\n") {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		if strings.TrimSpace(p) == "" {
			if !s.atPageTop {
				if s.cursorY+size > s.limitY {
					if err := s.nextPage(); err != nil {
						return err
					}
				} else {
					s.cursorY += size
				}
			}
			continue
		}
		pBefore := 0.0
		if !placedFirst {
			pBefore = sb
			placedFirst = true
		}
		rt := RichText{
			Runs:   []RichTextRun{{Text: p, Format: format}},
			Layout: layout,
		}
		if err := s.placeRichText(rt, 0, pBefore, sa); err != nil {
			return err
		}
	}
	return nil
}

// appendListBlock 过滤空项并依次排版有序或无序列表条目
// 入参: blk 列表排版块
// 返回: error 字体或排版错误
func (s *flowLayoutState) appendListBlock(blk FlowBlock) error {
	items := make([]string, 0, len(blk.Items))
	for _, item := range blk.Items {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			items = append(items, trimmed)
		}
	}
	if len(items) == 0 {
		return nil
	}
	fontID, err := s.resolveFont(blk.Font)
	if err != nil {
		return err
	}
	size := blk.FontSize
	if size <= 0 {
		size = s.docSize
	}
	lh := blk.LineHeight
	if lh <= 0 {
		lh = s.spec.LineHeight
	}
	if lh <= 0 {
		lh = math.Round(size*1.5*100) / 100
	}
	sa := blk.SpaceAfter
	if sa <= 0 {
		sa = 1.8
	}
	format := TextFormat{
		Font:      fontID,
		Size:      size,
		Color:     normalizeFlowColor(blk.Color, s.docColor),
		Bold:      blk.Bold,
		Italic:    blk.Italic,
		Underline: blk.Underline,
	}
	for idx, itemText := range items {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		prefix := "• "
		if blk.Ordered {
			prefix = strconv.Itoa(idx+1) + ". "
		}
		pBefore := 0.0
		if idx == 0 {
			pBefore = blk.SpaceBefore
		}
		pAfter := sa
		if idx == len(items)-1 {
			pAfter = max(sa, 3.0)
		}
		rt := RichText{
			Runs:   []RichTextRun{{Text: prefix + itemText, Format: format}},
			Layout: TextLayout{AutoBidi: true, Wrap: true, Align: "left", LineHeight: lh},
		}
		if err := s.placeRichText(rt, min(6.0, s.contentW*0.1), pBefore, pAfter); err != nil {
			return err
		}
	}
	return nil
}

// appendTableBlock 构表并按首页与续页独立高度自动分页插入跨页续表
// 入参: blk 表格排版块
// 返回: error 字体或排版错误
func (s *flowLayoutState) appendTableBlock(blk FlowBlock) error {
	fontID, err := s.resolveFont(blk.Font)
	if err != nil {
		return err
	}
	size := blk.FontSize
	if size <= 0 {
		size = max(2.8, s.docSize*0.92)
	}
	sb := blk.SpaceBefore
	if sb <= 0 {
		sb = 2.0
	}
	sa := blk.SpaceAfter
	if sa <= 0 {
		sa = 4.0
	}
	if !s.atPageTop {
		s.cursorY += sb
	}
	if !s.atPageTop && s.limitY-s.cursorY < defaultFlowMinTableRemainH {
		if err := s.nextPage(); err != nil {
			return err
		}
	}
	hasHeader := len(blk.Columns) > 0
	colCount := len(blk.Columns)
	for _, r := range blk.Rows {
		if len(r) > colCount {
			colCount = len(r)
		}
	}
	rowCount := len(blk.Rows)
	if hasHeader {
		rowCount++
	}
	bodyFmt := TextFormat{
		Font:  fontID,
		Size:  size,
		Color: normalizeFlowColor(blk.Color, s.docColor),
	}
	tbl := NewTable(rowCount, colCount, s.contentW, bodyFmt)
	if len(blk.ColWidths) == colCount {
		total := 0.0
		allPositive := true
		for _, w := range blk.ColWidths {
			if w <= 0 {
				allPositive = false
				break
			}
			total += w
		}
		if allPositive && total > 0 {
			for c, w := range blk.ColWidths {
				tbl.Columns[c].Width = max(defaultTableMinColWidth, s.contentW*(w/total))
			}
		}
	}
	headerBg := normalizeFlowColor(blk.HeaderBg, defaultFlowTableHeaderBg)
	headerFmt := bodyFmt
	headerFmt.Bold = true
	rowOffset := 0
	if hasHeader {
		tbl.Rows[0].Header = true
		tbl.Rows[0].AutoHeight = true
		for c := range colCount {
			cellText := ""
			if c < len(blk.Columns) {
				cellText = blk.Columns[c]
			}
			tbl.Cells[0][c].Background = headerBg
			tbl.Cells[0][c].Content = RichText{
				Runs:   []RichTextRun{{Text: cellText, Format: headerFmt}},
				Layout: TextLayout{AutoBidi: true, Wrap: true, Align: "center"},
			}
		}
		rowOffset = 1
	}
	for ri, row := range blk.Rows {
		rIdx := ri + rowOffset
		tbl.Rows[rIdx].AutoHeight = true
		for c := range colCount {
			cellText := ""
			if c < len(row) {
				cellText = row[c]
			}
			tbl.Cells[rIdx][c].Content = RichText{
				Runs:   []RichTextRun{{Text: cellText, Format: bodyFmt}},
				Layout: TextLayout{AutoBidi: true, Wrap: true, Align: "left"},
			}
		}
	}
	pagesBefore := len(s.editor.pages)
	firstAvailH := max(10.0, s.limitY-s.cursorY)
	nextAvailH := max(10.0, s.limitY-s.topY)
	placements, err := s.editor.addTableFlowBoxes(
		s.curPage,
		Box{X: s.contentX, Y: s.cursorY, W: s.contentW, H: firstAvailH},
		Box{X: s.contentX, Y: s.topY, W: s.contentW, H: nextAvailH},
		tbl,
	)
	if err != nil {
		return err
	}
	if delta := len(s.editor.pages) - pagesBefore; delta > 0 {
		s.addedPages += delta
	}
	for _, pl := range placements {
		if pl.ID != "" {
			s.objectIDs = append(s.objectIDs, pl.ID)
		}
	}
	if len(placements) > 0 {
		last := placements[len(placements)-1]
		s.curPage = last.Page
		box, err := s.editor.pageAreaBox(s.curPage)
		if err != nil {
			return err
		}
		s.applyPageMetrics(box)
		s.cursorY = last.Frame.Y + last.Frame.H + sa
		s.atPageTop = false
	}
	return nil
}
