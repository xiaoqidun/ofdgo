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
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"math"
	"slices"
	"strconv"
	"strings"

	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
)

// flowTextReplacer 规整流式文本中的回车换行与制表符
var flowTextReplacer = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\t", "  ")

// flowCodeReplacer 规整代码块文本中的回车换行与四空格制表符
var flowCodeReplacer = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\t", "    ")

// flowRunLinkRange 记录单段富文本内某段行内链接对应的逻辑rune区间与跳转目标
type flowRunLinkRange struct {
	start int
	end   int
	link  FlowLink
}

// flowPendingLink 暂存流式排版阶段收集的待提交链接注解坐标与目标
type flowPendingLink struct {
	page int
	box  Box
	link FlowLink
}

// flowSectionRecord 记录流式分节对应的零基物理页闭区间及生效页眉页脚规则
type flowSectionRecord struct {
	startPage int
	endPage   int
	rule      *HeaderFooterRule
}

// flowListItem 描述平铺展开后的单条列表项富文本、行内链接及左侧缩进
type flowListItem struct {
	rt     RichText
	links  []flowRunLinkRange
	insetX float64
}

// flowRichCacheKey 标识单次流式排版调用内段落富文本测算的只读缓存键
type flowRichCacheKey struct {
	digest    [32]byte
	widthBits uint64
}

// flowRichCacheVal 缓存单次流式排版调用内可复用的富文本排版结果与高度
type flowRichCacheVal struct {
	layout richLayout
	h      float64
}

// flowImageSizeKey 标识单次流式排版调用内图片像素尺寸解码的只读缓存键
type flowImageSizeKey struct {
	resID   string
	dataLen int
	digest  [32]byte
}

// flowSVGCacheVal 缓存单次流式排版调用内已解析的SVG只读语法树与自然尺寸
type flowSVGCacheVal struct {
	root    *svgNode
	viewBox Box
	natW    float64
	natH    float64
}

// flowTableCacheKey 标识单次流式排版调用内表格测高缓存的索引键
type flowTableCacheKey struct {
	table     *FlowTable
	widthBits uint64
	fontKey   string
}

// flowMeasureCache 仅在单次AppendFlowContent多遍试排与最终写入之间共享只读测量结果
type flowMeasureCache struct {
	rich   map[flowRichCacheKey]flowRichCacheVal
	images map[flowImageSizeKey]image.Point
	svgs   map[string]flowSVGCacheVal
	tables map[flowTableCacheKey]*tableMeasureCache
}

// flowLayoutState 维护单次流式排版事务中的游标位置、页面尺寸、字体缓存与待提交标引
type flowLayoutState struct {
	ctx                context.Context
	editor             *Editor
	spec               FlowDocument
	pageW              float64
	pageH              float64
	marginTop          float64
	marginBottom       float64
	marginLeft         float64
	marginRight        float64
	docColor           string
	docSize            float64
	defaultFontID      string
	resolvedFonts      map[string]string
	curPage            int
	addedPages         int
	virtualPages       []Box
	contentX           float64
	contentW           float64
	topY               float64
	limitY             float64
	cursorY            float64
	atPageTop          bool
	noBreak            bool
	suppressSpaceAfter bool
	objectIDs          []string
	headings           []FlowHeading
	richMetaItems      []richTextMetadataItem
	pendingLinks       []flowPendingLink
	autoTOCEntries     []FlowTOCEntry
	dryRun             bool
	measureCache       *flowMeasureCache
	sections           []flowSectionRecord
	curSectionStart    int
	curSectionRule     *HeaderFooterRule
	hasSectionHF       bool
}

// flowMeasuredRich 缓存已完成测高且可直接复用于落盘的富文本排版条目
type flowMeasuredRich struct {
	rt     RichText
	layout richLayout
	h      float64
	links  []flowRunLinkRange
}

// flowMeasuredImage 缓存无副作用测算得到的配图毫米尺寸、间距与可选图注排版结果
type flowMeasuredImage struct {
	w          float64
	h          float64
	sb         float64
	sa         float64
	capReserve float64
	caption    *flowMeasuredRich
	svgRoot    *svgNode
	svgViewBox Box
}

// flowMeasuredCodeLine 缓存单行代码测高结果，空行textLayout为空
type flowMeasuredCodeLine struct {
	empty  bool
	h      float64
	rt     RichText
	layout richLayout
}

// flowMeasuredCode 缓存代码块整体测算结果，供防孤立估算与分页绘制复用
type flowMeasuredCode struct {
	header  *flowMeasuredRich
	headerH float64
	lines   []flowMeasuredCodeLine
	totalH  float64
	sb      float64
	sa      float64
	pad     float64
	accentW float64
}

// newFlowMeasureCache 创建单次流式排版周期内的局部测量缓存
// 返回: *flowMeasureCache 局部测量缓存
func newFlowMeasureCache() *flowMeasureCache {
	return &flowMeasureCache{
		rich:   make(map[flowRichCacheKey]flowRichCacheVal, 32),
		images: make(map[flowImageSizeKey]image.Point, 8),
		svgs:   make(map[string]flowSVGCacheVal, 4),
		tables: make(map[flowTableCacheKey]*tableMeasureCache, 4),
	}
}

// flowRichDigest 计算富文本内容与排版选项的确定性哈希，用于单次流式排版跨轮只读复用
// 入参: rt 富文本模型
// 返回: [32]byte 摘要值
func flowRichDigest(rt RichText) [32]byte {
	h := sha256.New()
	var buf [8]byte
	writeBool := func(v bool) {
		if v {
			buf[0] = 1
		} else {
			buf[0] = 0
		}
		h.Write(buf[:1])
	}
	writeFloat := func(v float64) {
		binary.LittleEndian.PutUint64(buf[:], math.Float64bits(v))
		h.Write(buf[:])
	}
	writeStr := func(s string) {
		binary.LittleEndian.PutUint64(buf[:], uint64(len(s)))
		h.Write(buf[:])
		h.Write([]byte(s))
	}
	writeOptFloat := func(p *float64) {
		writeBool(p != nil)
		if p != nil {
			writeFloat(*p)
		}
	}
	writeBool(rt.AutoWidth)
	writeStr(rt.Layout.Align)
	writeBool(rt.Layout.Wrap)
	writeBool(rt.Layout.Shape)
	writeBool(rt.Layout.AutoBidi)
	writeBool(rt.Layout.AutoSpace)
	writeBool(rt.Layout.CompressPunct)
	writeBool(rt.Layout.SyntheticBoldAdvance)
	writeFloat(rt.Layout.LineHeight)
	writeFloat(rt.Layout.LetterSpacing)
	writeFloat(rt.Layout.WordSpacing)
	writeFloat(rt.Layout.LeftIndent)
	writeFloat(rt.Layout.RightIndent)
	writeFloat(rt.Layout.FirstLineIndent)
	writeBool(rt.Layout.Shaping.Bidi)
	writeStr(rt.Layout.Shaping.Direction)
	writeStr(rt.Layout.Shaping.Script)
	writeStr(rt.Layout.Shaping.Language)
	binary.LittleEndian.PutUint64(buf[:], uint64(len(rt.Paragraphs)))
	h.Write(buf[:])
	for _, p := range rt.Paragraphs {
		writeStr(p.Align)
		writeOptFloat(p.LineHeight)
		writeOptFloat(p.LetterSpacing)
		writeOptFloat(p.LeftIndent)
		writeOptFloat(p.RightIndent)
		writeOptFloat(p.FirstLineIndent)
	}
	binary.LittleEndian.PutUint64(buf[:], uint64(len(rt.Runs)))
	h.Write(buf[:])
	for _, r := range rt.Runs {
		writeStr(r.Text)
		writeStr(r.Format.Font)
		writeFloat(r.Format.Size)
		writeStr(r.Format.Color)
		writeBool(r.Format.Bold)
		writeBool(r.Format.Italic)
		writeBool(r.Format.Underline)
		writeBool(r.Format.Strikeout)
		writeBool(r.Format.Shadow)
		writeStr(r.Format.Background)
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// cloneRichLayout 复制富文本排版结果的图元对象与锚点切片，防止落盘偏移修改共享缓存
// 入参: src 原排版结果
// 返回: richLayout 独立可写副本
func cloneRichLayout(src richLayout) richLayout {
	out := src
	if len(src.objects) != 0 {
		out.objects = make([]GraphicObject, len(src.objects))
		for i := range src.objects {
			out.objects[i] = copyEditorGraphicObject(src.objects[i])
		}
	}
	out.anchors = slices.Clone(src.anchors)
	return out
}

// hasLeadingAutoTOC 判断块序列中是否存在位于后续标题之前的自动目录块
// 入参: blocks 流式排版块序列
// 返回: bool 是否需要前置自动目录多遍页码收敛
func hasLeadingAutoTOC(blocks []FlowBlock) bool {
	firstAutoTOC := -1
	lastHeading := -1
	for i, blk := range blocks {
		if blk.Type == FlowBlockTOC && (blk.TOC == nil || len(blk.TOC.Entries) == 0) {
			if firstAutoTOC < 0 {
				firstAutoTOC = i
			}
		}
		if blk.Type == FlowBlockHeading {
			lastHeading = i
		}
	}
	return firstAutoTOC >= 0 && lastHeading > firstAutoTOC
}

// mergeAutoTOCEntries 将文档已有大纲与本次流式标题合并去重为目录条目序列
// 入参: existing 文档已有大纲展开条目, headings 本次排版标题落位记录
// 返回: []FlowTOCEntry 合并去重后的目录条目
func mergeAutoTOCEntries(existing []FlowTOCEntry, headings []FlowHeading) []FlowTOCEntry {
	out := make([]FlowTOCEntry, 0, len(existing)+len(headings))
	type tocKey struct {
		level int
		title string
		page  int
	}
	seen := make(map[tocKey]struct{}, len(existing)+len(headings))
	for _, it := range existing {
		lvl := it.Level
		if lvl <= 0 {
			lvl = 1
		}
		key := tocKey{level: lvl, title: strings.TrimSpace(it.Title), page: it.Page}
		if key.title == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		it.Level = lvl
		out = append(out, it)
	}
	for _, h := range headings {
		lvl := h.Level
		if lvl <= 0 {
			lvl = 1
		}
		title := strings.TrimSpace(h.Title)
		if title == "" {
			continue
		}
		key := tocKey{level: lvl, title: title, page: h.Page + 1}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, FlowTOCEntry{Level: lvl, Title: title, Page: h.Page + 1, Top: h.Y})
	}
	return out
}

// tocEntriesConverged 判断前后两轮试排得到的目录条目页码与标题是否已完全收敛
// 入参: prev 上轮条目, next 本轮条目
// 返回: bool 是否完全一致
func tocEntriesConverged(prev, next []FlowTOCEntry) bool {
	if len(prev) != len(next) {
		return false
	}
	for i := range prev {
		if prev[i].Level != next[i].Level || prev[i].Page != next[i].Page || prev[i].Title != next[i].Title {
			return false
		}
	}
	return true
}

// nestedFlowListStyle 返回未显式指定风格的子列表默认递进编号或符号风格
// 入参: parent 父级列表风格
// 返回: FlowListStyle 子级默认列表风格
func nestedFlowListStyle(parent FlowListStyle) FlowListStyle {
	switch parent {
	case FlowListChinese:
		return FlowListChineseParen
	case FlowListChineseParen:
		return FlowListDecimal
	case FlowListDecimal:
		return FlowListBullet
	case FlowListBullet:
		return FlowListDash
	default:
		return FlowListBullet
	}
}

// mergeParagraphRunsAndLinks 将按行切分的富文本与行内链接以空格合为单条列表项片段序列
// 入参: groups 分段富文本组, linkGroups 分段链接区间组, prefixOffset 前缀字符偏移
// 返回: []RichTextRun 合并后的片段列表, []flowRunLinkRange 合并后的链接区间
func mergeParagraphRunsAndLinks(groups [][]RichTextRun, linkGroups [][]flowRunLinkRange, prefixOffset int) ([]RichTextRun, []flowRunLinkRange) {
	var out []RichTextRun
	var outLinks []flowRunLinkRange
	pos := prefixOffset
	for i, g := range groups {
		if len(g) == 0 {
			continue
		}
		if len(out) > 0 {
			out = append(out, RichTextRun{Text: " ", Format: g[0].Format})
			pos++
		}
		if i < len(linkGroups) {
			for _, lr := range linkGroups[i] {
				outLinks = append(outLinks, flowRunLinkRange{
					start: pos + lr.start,
					end:   pos + lr.end,
					link:  lr.link,
				})
			}
		}
		for _, r := range g {
			pos += len([]rune(r.Text))
		}
		out = append(out, g...)
	}
	return out, outLinks
}

// columnCardPadding 计算单栏卡片样式生效内边距并钳制防越界，未启用卡片样式时返回0
// 入参: col 单栏配置, colW 单栏总宽毫米
// 返回: float64 生效内边距毫米, bool 是否启用卡片样式
func columnCardPadding(col FlowColumn, colW float64) (float64, bool) {
	if col.Background == "" && col.Gradient == nil && col.BorderColor == "" && col.BorderWidth <= 0 && col.Padding <= 0 {
		return 0, false
	}
	pad := defaultFlowColumnPadding
	if col.Padding > 0 {
		pad = col.Padding
	}
	return min(pad, max(0.0, (colW-10.0)/2)), true
}

// flowBorderRectangle 构造描边向内收敛的矩形边框路径对象
// 入参: box 矩形毫米范围, strokeColor 描边颜色, lineWidth 线宽毫米
// 返回: GraphicObject 标准路径对象
func flowBorderRectangle(box Box, strokeColor string, lineWidth float64) GraphicObject {
	stroke, fill := true, false
	half := min(lineWidth/2, min(box.W, box.H)/4)
	x1, y1 := half, half
	x2, y2 := max(half, box.W-half), max(half, box.H-half)
	return GraphicObject{
		Type: "PathObject",
		PathObject: &PathObject{
			Boundary:        editorBoxString(box),
			LineWidth:       lineWidth,
			LineWidthSet:    true,
			Stroke:          &stroke,
			Fill:            &fill,
			StrokeColor:     strokeColorFromString(strokeColor),
			AbbreviatedData: fmt.Sprintf("M %s %s L %s %s L %s %s L %s %s C", ofdNumber(x1), ofdNumber(y1), ofdNumber(x2), ofdNumber(y1), ofdNumber(x2), ofdNumber(y2), ofdNumber(x1), ofdNumber(y2)),
		},
	}
}

// buildOutlineTreeFromHeadings 按标题层级将扁平标题落位序列构造为嵌套OFD目录树（页码转为1基）
// 入参: headings 流式标题落位记录
// 返回: []OutlineInfo 层级目录树
func buildOutlineTreeFromHeadings(headings []FlowHeading) []OutlineInfo {
	type outlineNode struct {
		level    int
		info     OutlineInfo
		children []*outlineNode
	}
	var roots []*outlineNode
	var stack []*outlineNode
	for _, h := range headings {
		title := strings.TrimSpace(h.Title)
		if title == "" {
			continue
		}
		lvl := h.Level
		if lvl <= 0 {
			lvl = 1
		}
		node := &outlineNode{level: lvl, info: OutlineInfo{Title: title, Expanded: true, Page: h.Page + 1}}
		for len(stack) > 0 && stack[len(stack)-1].level >= lvl {
			stack = stack[:len(stack)-1]
		}
		if len(stack) == 0 {
			roots = append(roots, node)
		} else {
			parent := stack[len(stack)-1]
			parent.children = append(parent.children, node)
		}
		stack = append(stack, node)
	}
	var materialize func([]*outlineNode) []OutlineInfo
	materialize = func(nodes []*outlineNode) []OutlineInfo {
		out := make([]OutlineInfo, len(nodes))
		for i, n := range nodes {
			item := n.info
			if len(n.children) > 0 {
				item.Children = materialize(n.children)
			}
			out[i] = item
		}
		return out
	}
	return materialize(roots)
}

// flattenOutlinesToTOC 将嵌套目录大纲树按先序遍历展开为流式目录块条目列表
// 入参: items 目录树节点, level 当前1基层级
// 返回: []FlowTOCEntry 展开后的目录条目
func flattenOutlinesToTOC(items []OutlineInfo, level int) []FlowTOCEntry {
	var out []FlowTOCEntry
	for _, it := range items {
		if title := strings.TrimSpace(it.Title); title != "" {
			out = append(out, FlowTOCEntry{Level: level, Title: title, Page: it.Page})
		}
		if len(it.Children) > 0 {
			out = append(out, flattenOutlinesToTOC(it.Children, level+1)...)
		}
	}
	return out
}

// shouldKeepWithNext 判断排版块是否应与后续块保持同页，多级标题默认启用防孤立
// 入参: blk 排版块
// 返回: bool 是否启用防孤立
func shouldKeepWithNext(blk FlowBlock) bool {
	if blk.KeepWithNext != nil {
		return *blk.KeepWithNext
	}
	return blk.Type == FlowBlockHeading
}

// computeColumnWidths 按比例权重分配多栏宽度并钳制栏间距，保证各栏保底宽度且总宽不超界
// 入参: cols 栏列表, totalW 可用总宽毫米, gap 期望栏间距毫米
// 返回: []float64 各栏宽度毫米, float64 钳制后的有效栏间距毫米
func computeColumnWidths(cols []FlowColumn, totalW, gap float64) ([]float64, float64) {
	n := len(cols)
	maxGap := max(0.0, (totalW-float64(n)*10.0)/float64(max(1, n-1)))
	effGap := min(gap, maxGap)
	avail := max(0.0, totalW-effGap*float64(n-1))
	minW := min(10.0, avail/float64(n))
	extra := max(0.0, avail-minW*float64(n))
	sum := 0.0
	allPositive := true
	for _, col := range cols {
		if col.Width <= 0 {
			allPositive = false
			break
		}
		sum += col.Width
	}
	widths := make([]float64, n)
	if allPositive && sum > 0 {
		for i, col := range cols {
			widths[i] = minW + extra*(col.Width/sum)
		}
		return widths, effGap
	}
	each := avail / float64(n)
	for i := range widths {
		widths[i] = each
	}
	return widths, effGap
}

// formatFlowListPrefix 根据列表风格与序号生成项目符号或层级编号前缀
// 入参: style 生效列表风格, num 1基条目序号
// 返回: string 格式化前缀文本
func formatFlowListPrefix(style FlowListStyle, num int) string {
	switch style {
	case FlowListDash:
		return "- "
	case FlowListDecimal:
		return strconv.Itoa(num) + ". "
	case FlowListChinese:
		return formatChineseNumber(num, false) + "、"
	case FlowListChineseParen:
		return "（" + formatChineseNumber(num, false) + "）"
	default:
		return "• "
	}
}

// resolveFlowLineHeight 按块级、文档级与默认倍率计算生效行高（毫米）
// 入参: blockLH 块级行高, docLH 文档默认行高, size 字号毫米, factor 默认倍率
// 返回: float64 生效行高毫米
func resolveFlowLineHeight(blockLH, docLH, size, factor float64) float64 {
	if blockLH > 0 {
		return blockLH
	}
	if docLH > 0 {
		return max(docLH, math.Round(size*1.2*100)/100)
	}
	return math.Round(size*factor*100) / 100
}

// normalizeFlowText 规整文本中的回车换行与制表符，按需将换行折叠为空格
// 入参: raw 原始文本, singleLine 是否折叠换行为空格
// 返回: string 规整后文本
func normalizeFlowText(raw string, singleLine bool) string {
	s := flowTextReplacer.Replace(raw)
	if singleLine {
		return strings.ReplaceAll(s, "\n", " ")
	}
	return s
}

// richTextSplitPoint 根据切分位置判断是否位于段尾换行符处或紧跟换行符后，返回续段起始偏移与是否清除首行缩进
// 入参: rt 原富文本, splitPos 逻辑rune切分位置
// 返回: int 续段起始rune索引, bool 续段是否需清除首行缩进
func richTextSplitPoint(rt RichText, splitPos int) (int, bool) {
	pos := 0
	var prevR, curR rune
	hasPrev, hasCur := false, false
	for _, run := range rt.Runs {
		for _, r := range run.Text {
			if pos == splitPos-1 {
				prevR = r
				hasPrev = true
			} else if pos == splitPos {
				curR = r
				hasCur = true
				break
			}
			pos++
		}
		if hasCur {
			break
		}
	}
	if hasCur && curR == '\n' {
		return splitPos + 1, false
	}
	if hasPrev && prevR == '\n' {
		return splitPos, false
	}
	return splitPos, true
}

// sliceRichText 按逻辑rune偏移截取富文本片段区间并同步切分段落选项，可选清除续段首行缩进
// 入参: rt 原富文本, from 起始rune索引, to 结束rune索引, dropIndent 是否清除首行缩进
// 返回: RichText 截取后的富文本片段
func sliceRichText(rt RichText, from, to int, dropIndent bool) RichText {
	out := RichText{Layout: rt.Layout, AutoWidth: rt.AutoWidth}
	pos := 0
	beforeNL := 0
	insideNL := 0
	for _, run := range rt.Runs {
		runes := []rune(run.Text)
		end := pos + len(runes)
		if len(rt.Paragraphs) > 0 && pos < from {
			limit := min(from, end) - pos
			for i := range limit {
				if runes[i] == '\n' {
					beforeNL++
				}
			}
		}
		if end > from && pos < to {
			lo := max(from, pos) - pos
			hi := min(to, end) - pos
			if hi > lo {
				for i := lo; i < hi; i++ {
					if runes[i] == '\n' {
						insideNL++
					}
				}
				out.Runs = append(out.Runs, RichTextRun{Text: string(runes[lo:hi]), Format: run.Format})
			}
		}
		pos = end
	}
	if len(rt.Paragraphs) > 0 {
		first := min(beforeNL, len(rt.Paragraphs))
		last := min(first+insideNL+1, len(rt.Paragraphs))
		if first < last {
			out.Paragraphs = cloneEditorData(rt.Paragraphs[first:last])
		}
	}
	if dropIndent {
		if insideNL > 0 {
			if len(out.Paragraphs) < insideNL+1 {
				grown := make([]RichTextParagraph, insideNL+1)
				copy(grown, out.Paragraphs)
				out.Paragraphs = grown
			}
			zero := 0.0
			out.Paragraphs[0].FirstLineIndent = &zero
		} else {
			out.Layout.FirstLineIndent = 0
			if len(out.Paragraphs) > 0 {
				out.Paragraphs[0].FirstLineIndent = nil
			}
		}
	}
	return out
}

// richRunsPlainText 拼接富文本片段的纯文本内容用于空白判断
// 入参: runs 富文本片段列表
// 返回: string 拼接后纯文本
func richRunsPlainText(runs []RichTextRun) string {
	var b strings.Builder
	for _, r := range runs {
		b.WriteString(r.Text)
	}
	return b.String()
}

// AppendFlowContent 按流式文档规范自动计算行高、分页、续段、前置可点击目录与跨页续表，整批写入单步撤销事务
// 入参: ctx 取消Context（可为nil）, startPage 起始零基页码（负值表示末页）, startY 起始纵坐标毫米（小于顶边距时按顶边距起始）, spec 流式文档规范
// 返回: FlowResult 排版页码范围与创建对象标识, error 校验、字体或提交错误
func (e *Editor) AppendFlowContent(ctx context.Context, startPage int, startY float64, spec FlowDocument) (FlowResult, error) {
	if e == nil {
		return FlowResult{}, fmt.Errorf("editor is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return FlowResult{}, err
	}
	if !finite(startY) {
		return FlowResult{}, fmt.Errorf("invalid flow startY")
	}
	if err := spec.Validate(); err != nil {
		return FlowResult{}, err
	}
	var result FlowResult
	err := e.Transaction(func(e *Editor) error {
		cache := newFlowMeasureCache()
		var prefillTOC []FlowTOCEntry
		var sharedFonts map[string]string
		if hasLeadingAutoTOC(spec.Blocks) {
			existingOutlines, err := e.Outlines()
			if err != nil {
				return err
			}
			baseEntries := flattenOutlinesToTOC(existingOutlines, 1)
			for range 3 {
				st, _, err := e.newFlowLayoutState(ctx, startPage, startY, spec, true, cache, sharedFonts)
				if err != nil {
					return err
				}
				sharedFonts = st.resolvedFonts
				st.autoTOCEntries = prefillTOC
				if err := st.appendBlocks(spec.Blocks); err != nil {
					return err
				}
				nextEntries := mergeAutoTOCEntries(baseEntries, st.headings)
				if len(prefillTOC) > 0 && tocEntriesConverged(prefillTOC, nextEntries) {
					prefillTOC = nextEntries
					break
				}
				prefillTOC = nextEntries
				if len(nextEntries) == 0 {
					break
				}
			}
		}
		st, resolvedStartPage, err := e.newFlowLayoutState(ctx, startPage, startY, spec, false, cache, sharedFonts)
		if err != nil {
			return err
		}
		st.autoTOCEntries = prefillTOC
		if err := st.appendBlocks(spec.Blocks); err != nil {
			return err
		}
		if err := e.appendRichTextAggregateMetadataBatch(ctx, st.richMetaItems); err != nil {
			return err
		}
		if spec.AutoOutline && len(st.headings) > 0 {
			if err := e.AppendOutlines(buildOutlineTreeFromHeadings(st.headings)); err != nil {
				return err
			}
		}
		if err := st.applySectionHeadersFooters(); err != nil {
			return err
		}
		if err := st.commitPendingLinks(); err != nil {
			return err
		}
		result = FlowResult{
			StartPage:  resolvedStartPage,
			EndPage:    st.curPage,
			AddedPages: st.addedPages,
			ObjectIDs:  st.objectIDs,
			Headings:   st.headings,
			CursorY:    st.cursorY,
		}
		return nil
	})
	if err != nil {
		return FlowResult{}, err
	}
	return result, nil
}

// applySectionHeadersFooters 在流式排版收尾统一应用分节或整篇页眉页脚规则
// 返回: error 页眉页脚应用错误
func (s *flowLayoutState) applySectionHeadersFooters() error {
	e := s.editor
	if s.hasSectionHF {
		hadHF := false
		if s.addedPages > 0 {
			var hfErr error
			hadHF, hfErr = e.HasHeaderFooterRules(s.ctx)
			if hfErr != nil {
				return hfErr
			}
		}
		sections := append(append([]flowSectionRecord(nil), s.sections...), flowSectionRecord{
			startPage: s.curSectionStart,
			endPage:   s.curPage,
			rule:      s.curSectionRule,
		})
		for _, sec := range sections {
			if sec.rule == nil || sec.endPage < sec.startPage {
				continue
			}
			rule := *sec.rule
			if strings.TrimSpace(rule.Pages) == "" {
				rule.Pages = fmt.Sprintf("%d-%d", sec.startPage+1, sec.endPage+1)
			}
			if strings.TrimSpace(rule.Header.Font) == "" && rule.Header.hasText(rule.DifferentFirst, rule.DifferentOddEven) {
				rule.Header.Font = s.defaultFontID
			}
			if strings.TrimSpace(rule.Footer.Font) == "" && rule.Footer.hasText(rule.DifferentFirst, rule.DifferentOddEven) {
				rule.Footer.Font = s.defaultFontID
			}
			if _, err := e.ApplyHeaderFooter(s.ctx, rule); err != nil {
				return err
			}
		}
		if hadHF && s.addedPages > 0 {
			return e.RefreshHeaderFooter(s.ctx)
		}
		return nil
	}
	if s.spec.HeaderFooter != nil {
		hadHF := false
		if s.addedPages > 0 {
			var hfErr error
			hadHF, hfErr = e.HasHeaderFooterRules(s.ctx)
			if hfErr != nil {
				return hfErr
			}
		}
		rule := *s.spec.HeaderFooter
		if strings.TrimSpace(rule.Header.Font) == "" && rule.Header.hasText(rule.DifferentFirst, rule.DifferentOddEven) {
			rule.Header.Font = s.defaultFontID
		}
		if strings.TrimSpace(rule.Footer.Font) == "" && rule.Footer.hasText(rule.DifferentFirst, rule.DifferentOddEven) {
			rule.Footer.Font = s.defaultFontID
		}
		if _, err := e.ApplyHeaderFooter(s.ctx, rule); err != nil {
			return err
		}
		if hadHF && s.addedPages > 0 {
			return e.RefreshHeaderFooter(s.ctx)
		}
		return nil
	}
	if s.addedPages > 0 {
		hasHF, err := e.HasHeaderFooterRules(s.ctx)
		if err != nil {
			return err
		}
		if hasHF {
			return e.RefreshHeaderFooter(s.ctx)
		}
	}
	return nil
}

// commitPendingLinks 批量写入流式目录与行内超链接对应的标准OFD链接注解
// 返回: error 注解写入错误
func (s *flowLayoutState) commitPendingLinks() error {
	if s.dryRun || len(s.pendingLinks) == 0 {
		return nil
	}
	pages := make([]int, 0, len(s.pendingLinks))
	links := make([]LinkAnnotation, 0, len(s.pendingLinks))
	for _, item := range s.pendingLinks {
		if item.page < 0 || item.page >= len(s.editor.pages) || item.box.W <= 0 || item.box.H <= 0 {
			continue
		}
		var target AnnotationLink
		if uri := strings.TrimSpace(item.link.URI); uri != "" {
			target.URI = &URI{URI: uri}
		} else if item.link.Page > 0 && item.link.Page <= len(s.editor.pages) {
			destPageID := s.editor.pages[item.link.Page-1].ID
			dest := &Dest{Type: "Fit", PageID: destPageID}
			if item.link.Top > 0 {
				top := item.link.Top
				dest.Type = "XYZ"
				dest.Top = &top
			}
			target.Dest = dest
		} else {
			continue
		}
		pages = append(pages, item.page)
		links = append(links, LinkAnnotation{Box: item.box, Target: target})
	}
	if len(links) == 0 {
		return nil
	}
	_, err := s.editor.AddLinkAnnotationsContext(s.ctx, pages, links)
	return err
}

// collectLayoutLinks 根据段内链接区间与视觉片段盒收集当前页面精确逐行链接热区
// 入参: page 零基页码, baseX/baseY 段落落位坐标, layoutRes 富文本排版结果, links 段内链接区间, runeOffset 当前片段在原段起始rune偏移
func (s *flowLayoutState) collectLayoutLinks(page int, baseX, baseY float64, layoutRes richLayout, links []flowRunLinkRange, runeOffset int) {
	if s.dryRun || len(links) == 0 || len(layoutRes.spanBoxes) == 0 {
		return
	}
	for _, lr := range links {
		localStart := lr.start - runeOffset
		localEnd := lr.end - runeOffset
		if localEnd <= 0 {
			continue
		}
		var merged []Box
		for _, sb := range layoutRes.spanBoxes {
			if sb.end <= localStart || sb.start >= localEnd {
				continue
			}
			bx := baseX + sb.box.X
			bw := sb.box.W
			if total := sb.end - sb.start; total > 0 && (sb.start < localStart || sb.end > localEnd) {
				lo := max(sb.start, localStart)
				hi := min(sb.end, localEnd)
				bx = baseX + sb.box.X + sb.box.W*float64(lo-sb.start)/float64(total)
				bw = max(0.2, sb.box.W*float64(hi-lo)/float64(total))
			}
			box := Box{X: bx, Y: baseY + sb.box.Y, W: bw, H: sb.box.H}
			if len(merged) > 0 {
				prev := merged[len(merged)-1]
				if math.Abs(prev.Y-box.Y) < 0.25 && math.Abs(prev.H-box.H) < 0.25 && box.X <= prev.X+prev.W+1.0 {
					right := max(prev.X+prev.W, box.X+box.W)
					left := min(prev.X, box.X)
					merged[len(merged)-1] = Box{X: left, Y: min(prev.Y, box.Y), W: right - left, H: max(prev.H, box.H)}
					continue
				}
			}
			merged = append(merged, box)
		}
		for _, box := range merged {
			s.pendingLinks = append(s.pendingLinks, flowPendingLink{page: page, box: box, link: lr.link})
		}
	}
}

// newFlowLayoutState 初始化流式排版上下文、首页尺寸、边距、默认字体与起始游标
// 入参: ctx 取消Context, startPage 起始页码, startY 起始纵坐标, spec 流式规范, dryRun 是否纯几何测量模式, cache 局部测量缓存, sharedFonts 可复用的已解析字体映射
// 返回: *flowLayoutState 排版状态, int 实际起始零基页码, error 初始化错误
func (e *Editor) newFlowLayoutState(ctx context.Context, startPage int, startY float64, spec FlowDocument, dryRun bool, cache *flowMeasureCache, sharedFonts map[string]string) (*flowLayoutState, int, error) {
	pageW, pageH := spec.PageWidth, spec.PageHeight
	addedPages := 0
	var virtualPages []Box
	var phys Box
	if len(e.pages) == 0 {
		if pageW <= 0 {
			pageW = defaultFlowPageWidth
		}
		if pageH <= 0 {
			pageH = defaultFlowPageHeight
		}
		if dryRun {
			virtualPages = append(virtualPages, Box{W: pageW, H: pageH})
			phys = Box{W: pageW, H: pageH}
		} else {
			if _, err := e.AddPage(pageW, pageH); err != nil {
				return nil, 0, err
			}
			var err error
			phys, err = e.pageAreaBox(0)
			if err != nil {
				return nil, 0, err
			}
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
		var err error
		phys, err = e.pageAreaBox(startPage)
		if err != nil {
			return nil, 0, err
		}
	}
	if pageW <= 0 {
		pageW = phys.W
	}
	if pageH <= 0 {
		pageH = phys.H
	}
	fontKey := strings.TrimSpace(spec.Font)
	var defaultFontID string
	if sharedFonts != nil {
		defaultFontID = sharedFonts[fontKey]
	}
	if defaultFontID == "" {
		var err error
		defaultFontID, _, err = e.resolveHeaderFooterBandFont(ctx, spec.Font, true)
		if err != nil {
			return nil, 0, fmt.Errorf("flow layout requires an available font: %w", err)
		}
	}
	if sharedFonts == nil {
		sharedFonts = map[string]string{
			"":            defaultFontID,
			fontKey:       defaultFontID,
			defaultFontID: defaultFontID,
		}
	} else {
		sharedFonts[""] = defaultFontID
		sharedFonts[fontKey] = defaultFontID
		sharedFonts[defaultFontID] = defaultFontID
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
		ctx:             ctx,
		editor:          e,
		spec:            spec,
		pageW:           pageW,
		pageH:           pageH,
		marginTop:       marginVal(spec.MarginTop),
		marginBottom:    marginVal(spec.MarginBottom),
		marginLeft:      marginVal(spec.MarginLeft),
		marginRight:     marginVal(spec.MarginRight),
		docColor:        normalizeFlowColor(spec.Color, defaultFlowTextColor),
		docSize:         docSize,
		defaultFontID:   defaultFontID,
		resolvedFonts:   sharedFonts,
		curPage:         startPage,
		addedPages:      addedPages,
		virtualPages:    virtualPages,
		objectIDs:       []string{},
		dryRun:          dryRun,
		measureCache:    cache,
		curSectionStart: startPage,
		curSectionRule:  spec.HeaderFooter,
	}
	st.applyPageMetrics(phys)
	st.cursorY = st.topY
	if finite(startY) && startY > st.cursorY {
		st.cursorY = startY
	}
	st.atPageTop = st.cursorY <= st.topY+0.01
	return st, startPage, nil
}

// pageBox 读取指定物理页或dryRun虚拟页的区域尺寸
// 入参: pageIdx 零基页码
// 返回: Box 页面物理尺寸, error 读取错误
func (s *flowLayoutState) pageBox(pageIdx int) (Box, error) {
	if pageIdx < len(s.editor.pages) {
		return s.editor.pageAreaBox(pageIdx)
	}
	vIdx := pageIdx - len(s.editor.pages)
	if vIdx >= 0 && vIdx < len(s.virtualPages) {
		return s.virtualPages[vIdx], nil
	}
	return Box{W: s.pageW, H: s.pageH}, nil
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

// resolveFont 带缓存解析块级或片段字体标识，空值回退到文档默认字体
// 入参: fontID 请求字体标识
// 返回: string 已解析字体标识, error 字体解析错误
func (s *flowLayoutState) resolveFont(fontID string) (string, error) {
	key := strings.TrimSpace(fontID)
	if cached, ok := s.resolvedFonts[key]; ok {
		return cached, nil
	}
	resolved, _, err := s.editor.resolveHeaderFooterBandFont(s.ctx, key, true)
	if err != nil {
		return "", fmt.Errorf("flow layout requires an available font: %w", err)
	}
	s.resolvedFonts[key] = resolved
	return resolved, nil
}

// nextPage 切换至下一页或在末页自动新增页面并重置游标到顶边距
// 返回: error 增页或页框读取错误
func (s *flowLayoutState) nextPage() error {
	if s.dryRun {
		total := len(s.editor.pages) + len(s.virtualPages)
		if s.curPage+1 < total {
			s.curPage++
		} else {
			s.virtualPages = append(s.virtualPages, Box{W: s.pageW, H: s.pageH})
			s.addedPages++
			s.curPage = len(s.editor.pages) + len(s.virtualPages) - 1
		}
		box, err := s.pageBox(s.curPage)
		if err != nil {
			return err
		}
		s.applyPageMetrics(box)
		s.cursorY = s.topY
		s.atPageTop = true
		return nil
	}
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

// layoutRich 无副作用排版单段富文本并返回排版结果及总高度
// 入参: rt 富文本模型, width 排版可用宽度毫米
// 返回: richLayout 排版结果, float64 总高度毫米, error 排版错误
func (s *flowLayoutState) layoutRich(rt RichText, width float64) (richLayout, float64, error) {
	w := max(10.0, width)
	unbind := s.editor.bindPageIndex(s.curPage)
	canCache := s.measureCache != nil && len(s.editor.pageScope) == 0
	var key flowRichCacheKey
	if canCache {
		key = flowRichCacheKey{digest: flowRichDigest(rt), widthBits: math.Float64bits(w)}
		if cached, ok := s.measureCache.rich[key]; ok {
			unbind()
			if s.dryRun {
				return cached.layout, cached.h, nil
			}
			return cloneRichLayout(cached.layout), cached.h, nil
		}
	}
	layoutRes, err := s.editor.layoutRichText(rt, w)
	unbind()
	if err != nil {
		return richLayout{}, 0, err
	}
	frameH := layoutRes.bounds.Y + layoutRes.bounds.H
	h := frameH - min(0, layoutRes.bounds.Y)
	if canCache {
		s.measureCache.rich[key] = flowRichCacheVal{layout: layoutRes, h: h}
		if !s.dryRun {
			return cloneRichLayout(layoutRes), h, nil
		}
	}
	return layoutRes, h, nil
}

// commitRichLayout 将已测算的富文本排版结果写入指定坐标并记录聚合标引
// 入参: x 横坐标毫米, y 纵坐标毫米, rt 富文本模型, layoutRes 已计算排版结果
// 返回: float64 实际占用高度毫米, error 提交错误
func (s *flowLayoutState) commitRichLayout(x, y float64, rt RichText, layoutRes richLayout) (float64, error) {
	if s.dryRun {
		boxW, boxH := layoutRes.width, layoutRes.bounds.Y+layoutRes.bounds.H
		padX, padY := -min(0, layoutRes.bounds.X), -min(0, layoutRes.bounds.Y)
		extentW := max(boxW, layoutRes.bounds.X+layoutRes.bounds.W) + padX
		extentH := boxH + padY
		if !finite(extentW) || !finite(extentH) || extentW <= 0 || extentH <= 0 {
			return 0, fmt.Errorf("rich text extent exceeds finite range")
		}
		return max(boxH, extentH), nil
	}
	unbind := s.editor.bindPageIndex(s.curPage)
	obj, meta, err := s.editor.prepareRichTextFromLayout(Box{X: x, Y: y}, rt, layoutRes)
	unbind()
	if err != nil {
		return 0, err
	}
	id, err := s.editor.AddObject(s.curPage, obj)
	if err != nil {
		return 0, err
	}
	payload, err := json.Marshal(meta)
	if err != nil {
		return 0, err
	}
	s.richMetaItems = append(s.richMetaItems, richTextMetadataItem{page: s.curPage, id: id, payload: payload})
	s.objectIDs = append(s.objectIDs, id)
	return max(meta.Frame.H, meta.Extent.H), nil
}

// placeRichText 按需自动换页或长段按行跨页续排并复用排版结果落盘富文本对象
// 入参: rt 富文本模型, insetX 左侧缩进毫米, spaceBefore 段前距毫米, spaceAfter 段后距毫米, allowSplit 是否允许长段按行跨页续排
// 返回: int 首个片段实际落位的零基页码, error 排版或写入错误
func (s *flowLayoutState) placeRichText(rt RichText, insetX, spaceBefore, spaceAfter float64, allowSplit bool) (int, error) {
	page, _, err := s.placeRichTextWithLinks(rt, nil, insetX, spaceBefore, spaceAfter, allowSplit)
	return page, err
}

// placeRichTextWithLinks 按需自动换页或长段按行跨页续排落盘富文本并收集行内超链接热区
// 入参: rt 富文本模型, links 段内行内链接区间, insetX 左侧缩进毫米, spaceBefore 段前距毫米, spaceAfter 段后距毫米, allowSplit 是否允许长段按行跨页续排
// 返回: int 首个片段实际落位的零基页码, float64 首片落位纵坐标毫米, error 排版或写入错误
func (s *flowLayoutState) placeRichTextWithLinks(rt RichText, links []flowRunLinkRange, insetX, spaceBefore, spaceAfter float64, allowSplit bool) (int, float64, error) {
	if !s.atPageTop && spaceBefore > 0 {
		s.cursorY += spaceBefore
	}
	firstPage := -1
	firstY := 0.0
	runeOffset := 0
	commit := func(r RichText, l richLayout) (int, float64, error) {
		if firstPage < 0 {
			firstPage = s.curPage
			firstY = s.cursorY
		}
		drawX, drawY := s.contentX+insetX, s.cursorY
		usedH, err := s.commitRichLayout(drawX, drawY, r, l)
		if err != nil {
			return firstPage, firstY, err
		}
		s.collectLayoutLinks(s.curPage, drawX, drawY, l, links, runeOffset)
		s.cursorY += usedH + spaceAfter
		s.atPageTop = false
		return firstPage, firstY, nil
	}
	current := rt
	var cachedLayout richLayout
	cachedW, cachedH := -1.0, 0.0
	for {
		if err := s.ctx.Err(); err != nil {
			return firstPage, firstY, err
		}
		curW := max(10.0, s.contentW-insetX)
		if maxL := max(0.0, curW*0.35); current.Layout.LeftIndent > maxL {
			if current.Layout.FirstLineIndent < 0 {
				current.Layout.FirstLineIndent = -maxL
			}
			current.Layout.LeftIndent = maxL
		}
		var layoutRes richLayout
		var h float64
		if math.Abs(curW-cachedW) < 0.01 {
			layoutRes, h = cachedLayout, cachedH
		} else {
			var err error
			layoutRes, h, err = s.layoutRich(current, curW)
			if err != nil {
				return firstPage, firstY, err
			}
			cachedLayout, cachedW, cachedH = layoutRes, curW, h
		}
		availH := s.limitY - s.cursorY
		if s.noBreak || h <= availH+0.05 {
			return commit(current, layoutRes)
		}
		totalLines := len(layoutRes.lines)
		fitLines := 0
		for _, ln := range layoutRes.lines {
			if ln.bottom <= availH+0.05 {
				fitLines++
			} else {
				break
			}
		}
		canSplit := allowSplit && totalLines >= 2 && (s.atPageTop || (totalLines >= 4 && fitLines >= 2))
		if !canSplit {
			if !s.atPageTop {
				if err := s.nextPage(); err != nil {
					return firstPage, firstY, err
				}
				continue
			}
			return commit(current, layoutRes)
		}
		if fitLines >= totalLines {
			return commit(current, layoutRes)
		}
		if totalLines-fitLines == 1 && fitLines >= 3 {
			fitLines--
		}
		if fitLines == 0 {
			fitLines = 1
		}
		splitPos := layoutRes.lines[fitLines-1].end
		totalRunes := current.Len()
		tailStart, dropIndent := richTextSplitPoint(current, splitPos)
		if splitPos <= 0 || tailStart >= totalRunes {
			return commit(current, layoutRes)
		}
		head := sliceRichText(current, 0, splitPos, false)
		tail := sliceRichText(current, tailStart, totalRunes, dropIndent)
		headLayout, _, err := s.layoutRich(head, curW)
		if err != nil {
			return firstPage, firstY, err
		}
		if firstPage < 0 {
			firstPage = s.curPage
			firstY = s.cursorY
		}
		drawX, drawY := s.contentX+insetX, s.cursorY
		if _, err := s.commitRichLayout(drawX, drawY, head, headLayout); err != nil {
			return firstPage, firstY, err
		}
		s.collectLayoutLinks(s.curPage, drawX, drawY, headLayout, links, runeOffset)
		runeOffset += tailStart
		if err := s.nextPage(); err != nil {
			return firstPage, firstY, err
		}
		current = tail
		cachedW = -1.0
	}
}

// appendBlocks 按顺序执行流式块序列并处理标题及显式keepWithNext防孤立换页
// 入参: blocks 流式排版块序列
// 返回: error 排版或写入错误
func (s *flowLayoutState) appendBlocks(blocks []FlowBlock) error {
	for i, blk := range blocks {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		if !s.noBreak && !s.atPageTop && i+1 < len(blocks) && shouldKeepWithNext(blk) {
			curH, err := s.estimateBlockMinHeight(blk, s.contentW, false, false, false)
			if err != nil {
				return err
			}
			nextH, err := s.estimateBlockMinHeight(blocks[i+1], s.contentW, true, false, false)
			if err != nil {
				return err
			}
			maxPageH := max(10.0, s.limitY-s.topY)
			if curH > 0 && nextH > 0 && curH+nextH <= maxPageH*0.85 && s.cursorY+curH+nextH > s.limitY+0.05 {
				if err := s.nextPage(); err != nil {
					return err
				}
			}
		}
		if err := s.appendBlock(blk); err != nil {
			return s.editor.enrichMissingGlyphError(err, fmt.Sprintf("block %d (%s)", i, blk.Type))
		}
	}
	return nil
}

// estimateBlockMinHeight 无副作用估算排版块在指定宽度下的最小保持高度（毫米）
// 入参: blk 排版块, width 可用宽度毫米, forNext 是否作为后继保持块估算, atTop 是否处于页首或栏首, dropAfter 是否省略末段段后距
// 返回: float64 估算高度毫米, error 字体或测高错误
func (s *flowLayoutState) estimateBlockMinHeight(blk FlowBlock, width float64, forNext, atTop, dropAfter bool) (float64, error) {
	switch blk.Type {
	case FlowBlockPageBreak, FlowBlockSectionBreak:
		return 0, nil
	case FlowBlockSpacer:
		if atTop {
			return 0, nil
		}
		if blk.Height > 0 {
			return blk.Height, nil
		}
		return defaultFlowSpacerHeight, nil
	case FlowBlockDivider:
		sb, sa, lw := blk.SpaceBefore, blk.SpaceAfter, blk.LineWidth
		if sb <= 0 {
			sb = 2.0
		}
		if atTop {
			sb = 0
		}
		if sa <= 0 {
			sa = 4.0
		}
		if lw <= 0 {
			lw = defaultFlowDividerWidth
		}
		if forNext || dropAfter {
			return sb + max(lw, 0.2), nil
		}
		return sb + max(lw, 0.2) + sa, nil
	case FlowBlockTitle, FlowBlockHeading, FlowBlockParagraph:
		paras, _, sb, sa, size, err := s.prepareTextParagraphs(blk, width)
		if err != nil || len(paras) == 0 {
			return 0, err
		}
		if atTop {
			sb = 0
		}
		h := 0.0
		firstFound := false
		for _, p := range paras {
			if len(p.Runs) == 0 {
				if !atTop || firstFound {
					h += size
				}
				continue
			}
			layoutRes, ph, pErr := s.layoutRich(p, width)
			if pErr != nil {
				return 0, pErr
			}
			if !firstFound {
				firstFound = true
				if forNext && len(layoutRes.lines) > 2 {
					return sb + h + layoutRes.lines[1].bottom, nil
				}
				h += ph
				if forNext {
					return sb + h, nil
				}
			} else {
				h += sa + ph
			}
		}
		if !firstFound {
			return 0, nil
		}
		if dropAfter {
			return sb + h, nil
		}
		return sb + h + sa, nil
	case FlowBlockList:
		items, sb, sa, err := s.prepareListItems(blk, width)
		if err != nil || len(items) == 0 {
			return 0, err
		}
		if atTop {
			sb = 0
		}
		if forNext {
			itemW := max(10.0, width-items[0].insetX)
			layoutRes, h, err := s.layoutRich(items[0].rt, itemW)
			if err != nil {
				return 0, err
			}
			if len(layoutRes.lines) > 2 {
				h = layoutRes.lines[1].bottom
			}
			return sb + h, nil
		}
		totalH := sb
		for idx, item := range items {
			itemW := max(10.0, width-item.insetX)
			_, ih, err := s.layoutRich(item.rt, itemW)
			if err != nil {
				return 0, err
			}
			pAfter := sa
			if idx == len(items)-1 {
				if dropAfter {
					pAfter = 0
				} else {
					pAfter = max(sa, 3.0)
				}
			}
			totalH += ih + pAfter
		}
		return totalH, nil
	case FlowBlockTable:
		sb := blk.SpaceBefore
		if sb <= 0 {
			sb = 2.0
		}
		if atTop {
			sb = 0
		}
		return sb + defaultFlowMinTableRemainH, nil
	case FlowBlockImage:
		measured, err := s.measureImage(blk, width)
		if err != nil || measured.h <= 0 {
			return 0, err
		}
		sb := measured.sb
		if atTop {
			sb = 0
		}
		totalH := measured.h + measured.capReserve
		if forNext {
			return sb + min(totalH, max(defaultFlowMinTableRemainH*1.5, (s.limitY-s.topY)*0.5)), nil
		}
		if dropAfter {
			return sb + totalH, nil
		}
		return sb + totalH + measured.sa, nil
	case FlowBlockSVG:
		measured, err := s.measureSVG(blk, width)
		if err != nil || measured.h <= 0 {
			return 0, err
		}
		sb := measured.sb
		if atTop {
			sb = 0
		}
		totalH := measured.h + measured.capReserve
		if forNext {
			return sb + min(totalH, max(defaultFlowMinTableRemainH*1.5, (s.limitY-s.topY)*0.5)), nil
		}
		if dropAfter {
			return sb + totalH, nil
		}
		return sb + totalH + measured.sa, nil
	case FlowBlockCallout:
		_, boxH, sb, sa, _, _, err := s.measureCallout(blk, width)
		if err != nil || boxH <= 0 {
			return 0, err
		}
		if atTop {
			sb = 0
		}
		if forNext {
			return sb + min(boxH, max(16.0, (s.limitY-s.topY)*0.45)), nil
		}
		if dropAfter {
			return sb + boxH, nil
		}
		return sb + boxH + sa, nil
	case FlowBlockCode:
		measured, err := s.measureCodeBlock(blk, width)
		if err != nil || measured.totalH <= 0 {
			return 0, err
		}
		sb := measured.sb
		if atTop {
			sb = 0
		}
		if forNext {
			minFirstH := measured.pad*2 + measured.headerH
			for i := 0; i < len(measured.lines) && i < 2; i++ {
				minFirstH += measured.lines[i].h
			}
			return sb + min(minFirstH, measured.totalH), nil
		}
		if dropAfter {
			return sb + measured.totalH, nil
		}
		return sb + measured.totalH + measured.sa, nil
	case FlowBlockTOC:
		sb := blk.SpaceBefore
		if atTop {
			sb = 0
		}
		return sb + defaultFlowMinTableRemainH, nil
	case FlowBlockColumns:
		_, _, maxH, sb, sa, err := s.measureColumns(blk, width)
		if err != nil || maxH <= 0 {
			return 0, err
		}
		if atTop {
			sb = 0
		}
		if forNext {
			return sb + min(maxH, max(16.0, (s.limitY-s.topY)*0.45)), nil
		}
		if dropAfter {
			return sb + maxH, nil
		}
		return sb + maxH + sa, nil
	}
	return 0, nil
}

// appendBlock 按块类型分发执行单个流式排版块
// 入参: blk 流式排版块
// 返回: error 排版或写入错误
func (s *flowLayoutState) appendBlock(blk FlowBlock) error {
	switch blk.Type {
	case FlowBlockPageBreak:
		if s.noBreak {
			return nil
		}
		return s.nextPage()
	case FlowBlockSectionBreak:
		if s.noBreak {
			return nil
		}
		return s.appendSectionBreak(blk)
	case FlowBlockSpacer:
		return s.appendSpacer(blk)
	case FlowBlockDivider:
		return s.appendDivider(blk)
	case FlowBlockTitle, FlowBlockHeading, FlowBlockParagraph:
		return s.appendTextBlock(blk)
	case FlowBlockList:
		return s.appendListBlock(blk)
	case FlowBlockCallout:
		return s.appendCalloutBlock(blk)
	case FlowBlockCode:
		return s.appendCodeBlock(blk)
	case FlowBlockTOC:
		return s.appendTOCBlock(blk)
	case FlowBlockTable:
		return s.appendTableBlock(blk)
	case FlowBlockImage:
		return s.appendImageBlock(blk)
	case FlowBlockSVG:
		return s.appendSVGBlock(blk)
	case FlowBlockColumns:
		return s.appendColumnsBlock(blk)
	}
	return nil
}

// appendSectionBreak 结束当前分节并按新节纸张尺寸、边距与页眉页脚规则开启新页
// 入参: blk 分节排版块
// 返回: error 换页或增页错误
func (s *flowLayoutState) appendSectionBreak(blk FlowBlock) error {
	s.sections = append(s.sections, flowSectionRecord{
		startPage: s.curSectionStart,
		endPage:   s.curPage,
		rule:      s.curSectionRule,
	})
	if sec := blk.Section; sec != nil {
		if sec.PageWidth > 0 {
			s.pageW = sec.PageWidth
		}
		if sec.PageHeight > 0 {
			s.pageH = sec.PageHeight
		}
		if sec.MarginTop > 0 {
			s.marginTop = sec.MarginTop
		}
		if sec.MarginBottom > 0 {
			s.marginBottom = sec.MarginBottom
		}
		if sec.MarginLeft > 0 {
			s.marginLeft = sec.MarginLeft
		}
		if sec.MarginRight > 0 {
			s.marginRight = sec.MarginRight
		}
		if sec.ClearHeader {
			s.curSectionRule = nil
			s.hasSectionHF = true
		} else if sec.HeaderFooter != nil {
			s.curSectionRule = sec.HeaderFooter
			s.hasSectionHF = true
		}
	}
	if err := s.nextPage(); err != nil {
		return err
	}
	s.curSectionStart = s.curPage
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
	if !s.noBreak && s.cursorY+h > s.limitY {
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
	if !s.noBreak && !s.atPageTop && s.cursorY+boxH > s.limitY {
		if err := s.nextPage(); err != nil {
			return err
		}
	}
	if !s.dryRun {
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
				StrokeColor:     strokeColorFromString(color),
				AbbreviatedData: fmt.Sprintf("M 0 %s L %s %s", ofdNumber(midY), ofdNumber(box.W), ofdNumber(midY)),
			},
		})
		if err != nil {
			return err
		}
		s.objectIDs = append(s.objectIDs, id)
	}
	if s.suppressSpaceAfter {
		sa = 0
	}
	s.cursorY += boxH + sa
	s.atPageTop = false
	return nil
}

// resolveRunsByParagraph 将混排片段列表按换行拆分为独立自然段，未指定的样式自动继承基础格式
// 入参: rawRuns 原始混排片段, baseFmt 基础文字格式
// 返回: [][]RichTextRun 按段切分后的富文本片段组, error 字体解析错误
func (s *flowLayoutState) resolveRunsByParagraph(rawRuns []FlowRun, baseFmt TextFormat) ([][]RichTextRun, error) {
	groups, _, err := s.resolveRunsByParagraphWithLinks(rawRuns, baseFmt)
	return groups, err
}

// resolveRunsByParagraphWithLinks 将混排片段按换行拆分为自然段并记录各段行内超链接字符区间
// 入参: rawRuns 原始混排片段, baseFmt 基础文字格式
// 返回: [][]RichTextRun 富文本片段组, [][]flowRunLinkRange 每段链接区间列表, error 字体解析错误
func (s *flowLayoutState) resolveRunsByParagraphWithLinks(rawRuns []FlowRun, baseFmt TextFormat) ([][]RichTextRun, [][]flowRunLinkRange, error) {
	groups := [][]RichTextRun{{}}
	linkGroups := [][]flowRunLinkRange{{}}
	runeCounts := []int{0}
	for _, r := range rawRuns {
		text := flowTextReplacer.Replace(r.Text)
		if text == "" {
			continue
		}
		fmtCopy := baseFmt
		if strings.TrimSpace(r.Font) != "" {
			fid, err := s.resolveFont(r.Font)
			if err != nil {
				return nil, nil, err
			}
			fmtCopy.Font = fid
		}
		if r.FontSize > 0 {
			fmtCopy.Size = r.FontSize
		}
		if r.Color != "" {
			fmtCopy.Color = normalizeFlowColor(r.Color, baseFmt.Color)
		}
		if r.Background != "" {
			fmtCopy.Background = normalizeFlowColor(r.Background, "")
		}
		if r.Bold != nil {
			fmtCopy.Bold = *r.Bold
		}
		if r.Italic != nil {
			fmtCopy.Italic = *r.Italic
		}
		if r.Underline != nil {
			fmtCopy.Underline = *r.Underline
		}
		if r.Strikeout != nil {
			fmtCopy.Strikeout = *r.Strikeout
		}
		parts := strings.Split(text, "\n")
		for idx, part := range parts {
			if idx > 0 {
				groups = append(groups, []RichTextRun{})
				linkGroups = append(linkGroups, []flowRunLinkRange{})
				runeCounts = append(runeCounts, 0)
			}
			if part != "" {
				last := len(groups) - 1
				startRune := runeCounts[last]
				nRunes := len([]rune(part))
				groups[last] = append(groups[last], RichTextRun{Text: part, Format: fmtCopy})
				runeCounts[last] = startRune + nRunes
				if r.Link != nil {
					linkGroups[last] = append(linkGroups[last], flowRunLinkRange{
						start: startRune,
						end:   startRune + nRunes,
						link:  *r.Link,
					})
				}
			}
		}
	}
	return groups, linkGroups, nil
}

// prepareTextParagraphs 根据标题或正文块构造标准富文本段落序列、行内链接区间及默认间距参数
// 入参: blk 文本排版块, width 可用宽度毫米
// 返回: []RichText 段落序列, [][]flowRunLinkRange 各段链接区间, float64 段前距, float64 段后距, float64 字号, error 字体解析错误
func (s *flowLayoutState) prepareTextParagraphs(blk FlowBlock, width float64) ([]RichText, [][]flowRunLinkRange, float64, float64, float64, error) {
	fontID, err := s.resolveFont(blk.Font)
	if err != nil {
		return nil, nil, 0, 0, 0, err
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
	if lh <= 0 && blk.Type == FlowBlockParagraph {
		lh = resolveFlowLineHeight(0, s.spec.LineHeight, size, 1.45)
	}
	baseFmt := TextFormat{
		Font:      fontID,
		Size:      size,
		Color:     normalizeFlowColor(blk.Color, s.docColor),
		Bold:      bold,
		Italic:    blk.Italic,
		Underline: blk.Underline,
		Strikeout: blk.Strikeout,
	}
	layout := TextLayout{
		AutoBidi:        true,
		Wrap:            true,
		Align:           align,
		LineHeight:      lh,
		FirstLineIndent: min(blk.Indent, max(0.0, width*0.4)),
	}
	rawRuns := blk.Runs
	if len(rawRuns) == 0 {
		rawRuns = []FlowRun{{Text: blk.Text}}
	}
	groups, linkGroups, err := s.resolveRunsByParagraphWithLinks(rawRuns, baseFmt)
	if err != nil {
		return nil, nil, 0, 0, 0, err
	}
	out := make([]RichText, 0, len(groups))
	outLinks := make([][]flowRunLinkRange, 0, len(groups))
	for i, runs := range groups {
		if len(runs) == 0 || strings.TrimSpace(richRunsPlainText(runs)) == "" {
			out = append(out, RichText{})
			outLinks = append(outLinks, nil)
			continue
		}
		out = append(out, RichText{Runs: runs, Layout: layout})
		outLinks = append(outLinks, linkGroups[i])
	}
	return out, outLinks, sb, sa, size, nil
}

// appendTextBlock 排版标题、多级标题或正文段落块，支持段内混排、行内超链接与长段落自然跨页续排
// 入参: blk 文本排版块
// 返回: error 字体或排版错误
func (s *flowLayoutState) appendTextBlock(blk FlowBlock) error {
	paras, paraLinks, sb, sa, size, err := s.prepareTextParagraphs(blk, s.contentW)
	if err != nil {
		return err
	}
	allowSplit := blk.Type == FlowBlockParagraph
	lastNonEmpty := -1
	for i := len(paras) - 1; i >= 0; i-- {
		if len(paras[i].Runs) > 0 {
			lastNonEmpty = i
			break
		}
	}
	placedFirst := false
	headingPage := -1
	headingY := 0.0
	var headingParts []string
	for idx, rt := range paras {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		if len(rt.Runs) == 0 {
			if !s.atPageTop {
				if !s.noBreak && s.cursorY+size > s.limitY {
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
		pAfter := sa
		if s.suppressSpaceAfter && idx == lastNonEmpty {
			pAfter = 0
		}
		pageIdx, placedY, err := s.placeRichTextWithLinks(rt, paraLinks[idx], 0, pBefore, pAfter, allowSplit)
		if err != nil {
			return err
		}
		if blk.Type == FlowBlockHeading && !s.noBreak {
			if headingPage < 0 {
				headingPage = pageIdx
				headingY = placedY
			}
			if part := strings.TrimSpace(richRunsPlainText(rt.Runs)); part != "" {
				headingParts = append(headingParts, part)
			}
		}
	}
	if blk.Type == FlowBlockHeading && !s.noBreak && headingPage >= 0 && len(headingParts) > 0 {
		level := blk.Level
		if level <= 0 {
			level = 1
		}
		s.headings = append(s.headings, FlowHeading{
			Level: level,
			Title: strings.Join(headingParts, " "),
			Page:  headingPage,
			Y:     headingY,
		})
	}
	return nil
}

// measureFlowPrefixWidth 计算列表项目符号或编号前缀的精确水平步进宽度（毫米）
// 入参: fontID 文档字体标识, size 字号毫米, prefix 前缀文本
// 返回: float64 前缀步进宽度毫米
func (s *flowLayoutState) measureFlowPrefixWidth(fontID string, size float64, prefix string) float64 {
	font, err := s.editor.editorFont(fontID)
	if err != nil || font == nil || font.UnitsPerEm() == 0 {
		return 0
	}
	scale := size / float64(font.UnitsPerEm())
	w := 0.0
	for _, r := range prefix {
		w += float64(font.GlyphAdvance(font.GlyphIndex(r))) * scale
	}
	if !finite(w) || w < 0 {
		return 0
	}
	return w
}

// resolveListStyle 结合显式风格、有序标记与字体字形可用性返回生效列表风格
// 入参: blk 列表排版块, fontID 已解析文档字体标识
// 返回: FlowListStyle 生效列表风格
func (s *flowLayoutState) resolveListStyle(blk FlowBlock, fontID string) FlowListStyle {
	style := blk.ListStyle
	if style == "" {
		if blk.Ordered {
			style = FlowListDecimal
		} else {
			style = FlowListBullet
		}
	}
	if style == FlowListBullet {
		if font, err := s.editor.editorFont(fontID); err == nil && font != nil && font.GlyphIndex('•') == 0 {
			return FlowListDash
		}
	}
	return style
}

// resolveExplicitListStyle 结合显式风格与字体字形可用性返回生效列表风格
// 入参: style 期望风格, fontID 已解析字体标识
// 返回: FlowListStyle 生效列表风格
func (s *flowLayoutState) resolveExplicitListStyle(style FlowListStyle, fontID string) FlowListStyle {
	if style == FlowListBullet {
		if font, err := s.editor.editorFont(fontID); err == nil && font != nil && font.GlyphIndex('•') == 0 {
			return FlowListDash
		}
	}
	return style
}

// prepareListItems 解析多风格、多级嵌套有序或无序列表为带缩进与行内链接的富文本序列
// 入参: blk 列表排版块, width 可用宽度毫米
// 返回: []flowListItem 列表项列表, float64 段前距, float64 段后距, error 字体错误
func (s *flowLayoutState) prepareListItems(blk FlowBlock, width float64) ([]flowListItem, float64, float64, error) {
	fontID, err := s.resolveFont(blk.Font)
	if err != nil {
		return nil, 0, 0, err
	}
	size := blk.FontSize
	if size <= 0 {
		size = s.docSize
	}
	lh := resolveFlowLineHeight(blk.LineHeight, s.spec.LineHeight, size, 1.5)
	sa := blk.SpaceAfter
	if sa <= 0 {
		sa = 1.8
	}
	align := strings.ToLower(strings.TrimSpace(blk.Align))
	if align == "" {
		align = "left"
	}
	baseInset := min(6.0, width*0.1)
	if blk.Indent > 0 {
		baseInset = min(blk.Indent, width*0.4)
	}
	nestedStep := min(5.5, width*0.08)
	useHang := align == "left" || align == "justify"
	rootStyle := s.resolveListStyle(blk, fontID)
	startNum := blk.ListStart
	if startNum <= 0 {
		startNum = 1
	}
	baseFmt := TextFormat{
		Font:      fontID,
		Size:      size,
		Color:     normalizeFlowColor(blk.Color, s.docColor),
		Bold:      blk.Bold,
		Italic:    blk.Italic,
		Underline: blk.Underline,
		Strikeout: blk.Strikeout,
	}
	layout := TextLayout{AutoBidi: true, Wrap: true, Align: align, LineHeight: lh}
	hangCache := make(map[string]float64)
	buildLayout := func(prefix string, insetX float64) TextLayout {
		itemLayout := layout
		if !useHang {
			return itemLayout
		}
		itemW := max(10.0, width-insetX)
		maxHang := max(0.0, itemW*0.35)
		w, ok := hangCache[prefix]
		if !ok {
			w = s.measureFlowPrefixWidth(fontID, size, prefix)
			hangCache[prefix] = w
		}
		hangW := min(maxHang, w)
		if hangW > 0 {
			itemLayout.LeftIndent = hangW
			itemLayout.FirstLineIndent = -hangW
		}
		return itemLayout
	}
	var out []flowListItem
	if len(blk.Nodes) > 0 {
		var walkNodes func(nodes []FlowListNode, style FlowListStyle, start, depth int) error
		walkNodes = func(nodes []FlowListNode, style FlowListStyle, start, depth int) error {
			effStyle := s.resolveExplicitListStyle(style, fontID)
			insetX := min(baseInset+float64(depth)*nestedStep, width*0.45)
			idx := 0
			for _, node := range nodes {
				rawRuns := node.Runs
				if len(rawRuns) == 0 && strings.TrimSpace(node.Text) != "" {
					rawRuns = []FlowRun{{Text: node.Text}}
				}
				if len(rawRuns) > 0 {
					groups, linkGroups, err := s.resolveRunsByParagraphWithLinks(rawRuns, baseFmt)
					if err != nil {
						return err
					}
					prefix := formatFlowListPrefix(effStyle, start+idx)
					merged, mergedLinks := mergeParagraphRunsAndLinks(groups, linkGroups, len([]rune(prefix)))
					if len(merged) > 0 && strings.TrimSpace(richRunsPlainText(merged)) != "" {
						idx++
						runs := append([]RichTextRun{{Text: prefix, Format: baseFmt}}, merged...)
						out = append(out, flowListItem{
							rt:     RichText{Runs: runs, Layout: buildLayout(prefix, insetX)},
							links:  mergedLinks,
							insetX: insetX,
						})
					}
				}
				if len(node.Children) > 0 {
					childStyle := node.ListStyle
					if childStyle == "" {
						childStyle = nestedFlowListStyle(effStyle)
					}
					childStart := node.ListStart
					if childStart <= 0 {
						childStart = 1
					}
					if err := walkNodes(node.Children, childStyle, childStart, depth+1); err != nil {
						return err
					}
				}
			}
			return nil
		}
		if err := walkNodes(blk.Nodes, rootStyle, startNum, 0); err != nil {
			return nil, 0, 0, err
		}
		return out, blk.SpaceBefore, sa, nil
	}
	if len(blk.RichItems) > 0 {
		idx := 0
		for _, itemRuns := range blk.RichItems {
			groups, linkGroups, err := s.resolveRunsByParagraphWithLinks(itemRuns, baseFmt)
			if err != nil {
				return nil, 0, 0, err
			}
			prefix := formatFlowListPrefix(rootStyle, startNum+idx)
			merged, mergedLinks := mergeParagraphRunsAndLinks(groups, linkGroups, len([]rune(prefix)))
			if len(merged) == 0 || strings.TrimSpace(richRunsPlainText(merged)) == "" {
				continue
			}
			idx++
			runs := append([]RichTextRun{{Text: prefix, Format: baseFmt}}, merged...)
			out = append(out, flowListItem{
				rt:     RichText{Runs: runs, Layout: buildLayout(prefix, baseInset)},
				links:  mergedLinks,
				insetX: baseInset,
			})
		}
	} else {
		idx := 0
		for _, item := range blk.Items {
			trimmed := strings.TrimSpace(normalizeFlowText(item, true))
			if trimmed == "" {
				continue
			}
			prefix := formatFlowListPrefix(rootStyle, startNum+idx)
			idx++
			out = append(out, flowListItem{
				rt: RichText{
					Runs:   []RichTextRun{{Text: prefix + trimmed, Format: baseFmt}},
					Layout: buildLayout(prefix, baseInset),
				},
				insetX: baseInset,
			})
		}
	}
	return out, blk.SpaceBefore, sa, nil
}

// appendListBlock 排版有序、无序或多级嵌套列表条目，支持段内混排、行内链接与长条目自然跨页续排
// 入参: blk 列表排版块
// 返回: error 字体或排版错误
func (s *flowLayoutState) appendListBlock(blk FlowBlock) error {
	items, sb, sa, err := s.prepareListItems(blk, s.contentW)
	if err != nil || len(items) == 0 {
		return err
	}
	for idx, item := range items {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		pBefore := 0.0
		if idx == 0 {
			pBefore = sb
		}
		pAfter := sa
		if idx == len(items)-1 {
			if s.suppressSpaceAfter {
				pAfter = 0
			} else {
				pAfter = max(sa, 3.0)
			}
		}
		if _, _, err := s.placeRichTextWithLinks(item.rt, item.links, item.insetX, pBefore, pAfter, true); err != nil {
			return err
		}
	}
	return nil
}

// measureCallout 无副作用测算提示或引用框内部标题、正文混排结果与外框总高度
// 入参: blk 提示框块, width 可用宽度毫米
// 返回: []flowMeasuredRich 已测算富文本列表, float64 外框总高, float64 段前距, float64 段后距, float64 内边距, float64 色条宽, error 测高错误
func (s *flowLayoutState) measureCallout(blk FlowBlock, width float64) ([]flowMeasuredRich, float64, float64, float64, float64, float64, error) {
	c := FlowCallout{}
	if blk.Callout != nil {
		c = *blk.Callout
	}
	fontID, err := s.resolveFont(blk.Font)
	if err != nil {
		return nil, 0, 0, 0, 0, 0, err
	}
	size := blk.FontSize
	if size <= 0 {
		size = s.docSize
	}
	lh := resolveFlowLineHeight(blk.LineHeight, s.spec.LineHeight, size, 1.5)
	align := strings.ToLower(strings.TrimSpace(blk.Align))
	if align == "" {
		align = "left"
	}
	pad := c.Padding
	if pad <= 0 {
		pad = defaultFlowCalloutPadding
	}
	accentW := c.AccentWidth
	if accentW <= 0 {
		accentW = defaultFlowCalloutAccentWidth
	}
	sb := blk.SpaceBefore
	if sb <= 0 {
		sb = 2.5
	}
	sa := blk.SpaceAfter
	if sa <= 0 {
		sa = 3.5
	}
	innerW := max(10.0, width-accentW-pad*2)
	borderColor := normalizeFlowColor(c.BorderColor, defaultFlowCalloutBorderColor)
	var items []flowMeasuredRich
	innerH := 0.0
	if title := strings.TrimSpace(normalizeFlowText(c.Title, false)); title != "" {
		titleFmt := TextFormat{Font: fontID, Size: size, Color: borderColor, Bold: true}
		rt := RichText{
			Runs:   []RichTextRun{{Text: title, Format: titleFmt}},
			Layout: TextLayout{AutoBidi: true, Wrap: true, Align: align, LineHeight: lh},
		}
		lRes, h, err := s.layoutRich(rt, innerW)
		if err != nil {
			return nil, 0, 0, 0, 0, 0, err
		}
		items = append(items, flowMeasuredRich{rt: rt, layout: lRes, h: h})
		innerH += h
	}
	bodyFmt := TextFormat{
		Font:      fontID,
		Size:      size,
		Color:     normalizeFlowColor(blk.Color, s.docColor),
		Bold:      blk.Bold,
		Italic:    blk.Italic,
		Underline: blk.Underline,
		Strikeout: blk.Strikeout,
	}
	rawRuns := c.Runs
	if len(rawRuns) == 0 && strings.TrimSpace(c.Text) != "" {
		rawRuns = []FlowRun{{Text: c.Text}}
	}
	if len(rawRuns) == 0 && len(blk.Runs) > 0 {
		rawRuns = blk.Runs
	}
	if len(rawRuns) == 0 && strings.TrimSpace(blk.Text) != "" {
		rawRuns = []FlowRun{{Text: blk.Text}}
	}
	if len(rawRuns) > 0 {
		groups, linkGroups, err := s.resolveRunsByParagraphWithLinks(rawRuns, bodyFmt)
		if err != nil {
			return nil, 0, 0, 0, 0, 0, err
		}
		layout := TextLayout{AutoBidi: true, Wrap: true, Align: align, LineHeight: lh}
		for i, runs := range groups {
			if len(runs) == 0 || strings.TrimSpace(richRunsPlainText(runs)) == "" {
				continue
			}
			rt := RichText{Runs: runs, Layout: layout}
			lRes, h, err := s.layoutRich(rt, innerW)
			if err != nil {
				return nil, 0, 0, 0, 0, 0, err
			}
			if len(items) > 0 {
				innerH += 1.6
			}
			items = append(items, flowMeasuredRich{rt: rt, layout: lRes, h: h, links: linkGroups[i]})
			innerH += h
		}
	}
	if len(items) == 0 {
		return nil, 0, sb, sa, pad, accentW, nil
	}
	return items, innerH + pad*2, sb, sa, pad, accentW, nil
}

// appendCalloutBlock 绘制带左侧强调色条与浅底纹的提示或引用框，短框防拆页，超长框按段与视觉行自然跨页续排
// 入参: blk 提示框块
// 返回: error 排版或写入错误
func (s *flowLayoutState) appendCalloutBlock(blk FlowBlock) error {
	measuredW := s.contentW
	items, boxH, sb, sa, pad, accentW, err := s.measureCallout(blk, measuredW)
	if err != nil || len(items) == 0 {
		return err
	}
	c := FlowCallout{}
	if blk.Callout != nil {
		c = *blk.Callout
	}
	bgColor := normalizeFlowColor(c.Background, defaultFlowCalloutBackground)
	borderColor := normalizeFlowColor(c.BorderColor, defaultFlowCalloutBorderColor)
	if !s.atPageTop {
		s.cursorY += sb
	}
	fullPageH := max(10.0, s.limitY-s.topY)
	if !s.noBreak && !s.atPageTop && s.cursorY+boxH > s.limitY+0.05 && boxH <= fullPageH+0.05 {
		if err := s.nextPage(); err != nil {
			return err
		}
	}
	idx := 0
	for {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		if math.Abs(s.contentW-measuredW) > 0.01 {
			measuredW = s.contentW
			innerW := max(10.0, measuredW-accentW-pad*2)
			for i := idx; i < len(items); i++ {
				lRes, h, err := s.layoutRich(items[i].rt, innerW)
				if err != nil {
					return err
				}
				items[i].layout = lRes
				items[i].h = h
			}
		}
		availH := s.limitY - s.cursorY
		end := idx
		usedBodyH := 0.0
		if s.noBreak {
			end = len(items)
			for i := idx; i < end; i++ {
				if i > idx {
					usedBodyH += 1.6
				}
				usedBodyH += items[i].h
			}
		} else {
			for end < len(items) {
				gap := 0.0
				if end > idx {
					gap = 1.6
				}
				nextH := pad*2 + usedBodyH + gap + items[end].h
				if end > idx && nextH > availH+0.05 {
					break
				}
				if end == idx && nextH > availH+0.05 {
					it := items[end]
					if len(it.layout.lines) > 1 {
						remLineH := availH - pad*2
						fitVis := 0
						for _, vln := range it.layout.lines {
							if vln.bottom <= remLineH+0.05 {
								fitVis++
							} else {
								break
							}
						}
						if fitVis == 0 && !s.atPageTop {
							break
						}
						if fitVis == 0 {
							fitVis = 1
						}
						if fitVis < len(it.layout.lines) {
							splitPos := it.layout.lines[fitVis-1].end
							totalRunes := it.rt.Len()
							tailStart, dropIndent := richTextSplitPoint(it.rt, splitPos)
							if splitPos > 0 && tailStart < totalRunes {
								innerW := max(10.0, s.contentW-accentW-pad*2)
								headRT := sliceRichText(it.rt, 0, splitPos, false)
								tailRT := sliceRichText(it.rt, tailStart, totalRunes, dropIndent)
								headL, headH, err := s.layoutRich(headRT, innerW)
								if err != nil {
									return err
								}
								tailL, tailH, err := s.layoutRich(tailRT, innerW)
								if err != nil {
									return err
								}
								var headLinks, tailLinks []flowRunLinkRange
								for _, lr := range it.links {
									if lr.start < splitPos {
										headLinks = append(headLinks, flowRunLinkRange{start: lr.start, end: min(lr.end, splitPos), link: lr.link})
									}
									if lr.end > tailStart {
										tailLinks = append(tailLinks, flowRunLinkRange{start: max(0, lr.start-tailStart), end: lr.end - tailStart, link: lr.link})
									}
								}
								headItem := flowMeasuredRich{rt: headRT, layout: headL, h: headH, links: headLinks}
								tailItem := flowMeasuredRich{rt: tailRT, layout: tailL, h: tailH, links: tailLinks}
								updated := make([]flowMeasuredRich, 0, len(items)+1)
								updated = append(updated, items[:end]...)
								updated = append(updated, headItem, tailItem)
								updated = append(updated, items[end+1:]...)
								items = updated
								usedBodyH += headH
								end++
								break
							}
						}
					} else if !s.atPageTop {
						break
					}
				}
				usedBodyH += gap + items[end].h
				end++
			}
			if end == idx && idx < len(items) && !s.atPageTop {
				if err := s.nextPage(); err != nil {
					return err
				}
				continue
			}
		}
		sliceH := pad*2 + usedBodyH
		startY := s.cursorY
		if !s.dryRun {
			bgObj, err := s.flowFillRectangle(Box{X: s.contentX, Y: startY, W: s.contentW, H: sliceH}, bgColor, c.Gradient)
			if err != nil {
				return err
			}
			bgID, err := s.editor.AddObject(s.curPage, bgObj)
			if err != nil {
				return err
			}
			s.objectIDs = append(s.objectIDs, bgID)
			barID, err := s.editor.AddObject(s.curPage, richRectangle(Box{X: s.contentX, Y: startY, W: accentW, H: sliceH}, borderColor))
			if err != nil {
				return err
			}
			s.objectIDs = append(s.objectIDs, barID)
		}
		textX := s.contentX + accentW + pad
		curY := startY + pad
		for i := idx; i < end; i++ {
			if i > idx {
				curY += 1.6
			}
			usedH, err := s.commitRichLayout(textX, curY, items[i].rt, items[i].layout)
			if err != nil {
				return err
			}
			s.collectLayoutLinks(s.curPage, textX, curY, items[i].layout, items[i].links, 0)
			curY += usedH
		}
		idx = end
		if idx >= len(items) || s.noBreak {
			if s.suppressSpaceAfter {
				sa = 0
			}
			s.cursorY = startY + sliceH + sa
			s.atPageTop = false
			break
		}
		if err := s.nextPage(); err != nil {
			return err
		}
	}
	return nil
}

// measureCodeBlock 无副作用测算代码块标签与逐行排版结果，支持跨页切片复用
// 入参: blk 代码排版块, width 可用宽度毫米
// 返回: flowMeasuredCode 代码块测算结果, error 字体或测高错误
func (s *flowLayoutState) measureCodeBlock(blk FlowBlock, width float64) (flowMeasuredCode, error) {
	c := FlowCode{}
	if blk.Code != nil {
		c = *blk.Code
	}
	rawCode := c.Code
	if rawCode == "" {
		rawCode = blk.Text
	}
	rawCode = flowCodeReplacer.Replace(rawCode)
	rawCode = strings.TrimRight(rawCode, "\n")
	if strings.TrimSpace(rawCode) == "" && strings.TrimSpace(c.Language) == "" {
		return flowMeasuredCode{}, nil
	}
	fontID, err := s.resolveFont(blk.Font)
	if err != nil {
		return flowMeasuredCode{}, err
	}
	size := blk.FontSize
	if size <= 0 {
		size = max(2.8, s.docSize*0.86)
	}
	lh := resolveFlowLineHeight(blk.LineHeight, 0, size, 1.45)
	pad := c.Padding
	if pad <= 0 {
		pad = defaultFlowCodePadding
	}
	accentW := c.AccentWidth
	if accentW <= 0 {
		accentW = defaultFlowCodeAccentWidth
	}
	sb := blk.SpaceBefore
	if sb <= 0 {
		sb = 2.5
	}
	sa := blk.SpaceAfter
	if sa <= 0 {
		sa = 3.5
	}
	innerW := max(10.0, width-accentW-pad*2)
	res := flowMeasuredCode{sb: sb, sa: sa, pad: pad, accentW: accentW}
	borderColor := normalizeFlowColor(c.BorderColor, defaultFlowCodeBorderColor)
	if lang := strings.TrimSpace(c.Language); lang != "" {
		hdrSize := max(2.5, size*0.88)
		rt := RichText{
			Runs:   []RichTextRun{{Text: lang, Format: TextFormat{Font: fontID, Size: hdrSize, Color: borderColor, Bold: true}}},
			Layout: TextLayout{AutoBidi: true, Wrap: true, Align: "left", LineHeight: math.Round(hdrSize*1.35*100) / 100},
		}
		lRes, h, err := s.layoutRich(rt, innerW)
		if err != nil {
			return flowMeasuredCode{}, err
		}
		res.header = &flowMeasuredRich{rt: rt, layout: lRes}
		res.headerH = h + 1.6
	}
	bodyH := 0.0
	if strings.TrimSpace(rawCode) != "" {
		codeFmt := TextFormat{
			Font:  fontID,
			Size:  size,
			Color: normalizeFlowColor(blk.Color, s.docColor),
		}
		codeLayout := TextLayout{AutoBidi: true, Wrap: true, Align: "left", LineHeight: lh}
		rawLines := strings.Split(rawCode, "\n")
		res.lines = make([]flowMeasuredCodeLine, 0, len(rawLines))
		for _, line := range rawLines {
			if strings.TrimSpace(line) == "" {
				res.lines = append(res.lines, flowMeasuredCodeLine{empty: true, h: lh})
				bodyH += lh
				continue
			}
			rt := RichText{Runs: []RichTextRun{{Text: line, Format: codeFmt}}, Layout: codeLayout}
			lRes, h, err := s.layoutRich(rt, innerW)
			if err != nil {
				return flowMeasuredCode{}, err
			}
			res.lines = append(res.lines, flowMeasuredCodeLine{h: h, rt: rt, layout: lRes})
			bodyH += h
		}
	}
	res.totalH = res.pad*2 + res.headerH + bodyH
	return res, nil
}

// appendCodeBlock 绘制等宽底纹代码块，支持可选语言标签、长代码按行跨页续排与超长单行视觉折行切分
// 入参: blk 代码排版块
// 返回: error 排版或写入错误
func (s *flowLayoutState) appendCodeBlock(blk FlowBlock) error {
	measuredW := s.contentW
	measured, err := s.measureCodeBlock(blk, measuredW)
	if err != nil || measured.totalH <= 0 {
		return err
	}
	c := FlowCode{}
	if blk.Code != nil {
		c = *blk.Code
	}
	bgColor := normalizeFlowColor(c.Background, defaultFlowCodeBackground)
	borderColor := normalizeFlowColor(c.BorderColor, defaultFlowCodeBorderColor)
	if !s.atPageTop {
		s.cursorY += measured.sb
	}
	minFirstH := measured.pad*2 + measured.headerH
	for i := 0; i < len(measured.lines) && i < 2; i++ {
		minFirstH += measured.lines[i].h
	}
	if !s.noBreak && !s.atPageTop && s.cursorY+minFirstH > s.limitY+0.05 {
		if err := s.nextPage(); err != nil {
			return err
		}
	}
	idx := 0
	firstSlice := true
	for {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		if math.Abs(s.contentW-measuredW) > 0.01 {
			measuredW = s.contentW
			innerW := max(10.0, measuredW-measured.accentW-measured.pad*2)
			if measured.header != nil {
				lRes, h, err := s.layoutRich(measured.header.rt, innerW)
				if err != nil {
					return err
				}
				measured.header.layout = lRes
				measured.headerH = h + 1.6
			}
			for i := idx; i < len(measured.lines); i++ {
				if measured.lines[i].empty {
					continue
				}
				lRes, h, err := s.layoutRich(measured.lines[i].rt, innerW)
				if err != nil {
					return err
				}
				measured.lines[i].layout = lRes
				measured.lines[i].h = h
			}
		}
		headerH := 0.0
		if firstSlice && measured.header != nil {
			headerH = measured.headerH
		}
		availH := s.limitY - s.cursorY
		end := idx
		usedBodyH := 0.0
		if s.noBreak {
			end = len(measured.lines)
			for i := idx; i < end; i++ {
				usedBodyH += measured.lines[i].h
			}
		} else {
			for end < len(measured.lines) {
				nextH := measured.pad*2 + headerH + usedBodyH + measured.lines[end].h
				if end > idx && nextH > availH+0.05 {
					break
				}
				if end == idx && nextH > availH+0.05 {
					ln := measured.lines[end]
					if !ln.empty && len(ln.layout.lines) > 1 {
						remLineH := availH - measured.pad*2 - headerH
						fitVis := 0
						for _, vln := range ln.layout.lines {
							if vln.bottom <= remLineH+0.05 {
								fitVis++
							} else {
								break
							}
						}
						if fitVis == 0 && !s.atPageTop {
							break
						}
						if fitVis == 0 {
							fitVis = 1
						}
						if fitVis < len(ln.layout.lines) {
							splitPos := ln.layout.lines[fitVis-1].end
							totalRunes := ln.rt.Len()
							tailStart, _ := richTextSplitPoint(ln.rt, splitPos)
							if splitPos > 0 && tailStart < totalRunes {
								innerW := max(10.0, s.contentW-measured.accentW-measured.pad*2)
								headRT := sliceRichText(ln.rt, 0, splitPos, false)
								tailRT := sliceRichText(ln.rt, tailStart, totalRunes, false)
								headL, headH, err := s.layoutRich(headRT, innerW)
								if err != nil {
									return err
								}
								tailL, tailH, err := s.layoutRich(tailRT, innerW)
								if err != nil {
									return err
								}
								headLine := flowMeasuredCodeLine{h: headH, rt: headRT, layout: headL}
								tailLine := flowMeasuredCodeLine{h: tailH, rt: tailRT, layout: tailL}
								updated := make([]flowMeasuredCodeLine, 0, len(measured.lines)+1)
								updated = append(updated, measured.lines[:end]...)
								updated = append(updated, headLine, tailLine)
								updated = append(updated, measured.lines[end+1:]...)
								measured.lines = updated
								usedBodyH += headH
								end++
								break
							}
						}
					}
				}
				usedBodyH += measured.lines[end].h
				end++
			}
			if end == idx && idx < len(measured.lines) && !s.atPageTop {
				if err := s.nextPage(); err != nil {
					return err
				}
				continue
			}
		}
		boxH := measured.pad*2 + headerH + usedBodyH
		startY := s.cursorY
		if !s.dryRun {
			bgObj, err := s.flowFillRectangle(Box{X: s.contentX, Y: startY, W: s.contentW, H: boxH}, bgColor, c.Gradient)
			if err != nil {
				return err
			}
			bgID, err := s.editor.AddObject(s.curPage, bgObj)
			if err != nil {
				return err
			}
			s.objectIDs = append(s.objectIDs, bgID)
			barID, err := s.editor.AddObject(s.curPage, richRectangle(Box{X: s.contentX, Y: startY, W: measured.accentW, H: boxH}, borderColor))
			if err != nil {
				return err
			}
			s.objectIDs = append(s.objectIDs, barID)
		}
		textX := s.contentX + measured.accentW + measured.pad
		curY := startY + measured.pad
		if firstSlice && measured.header != nil {
			usedH, err := s.commitRichLayout(textX, curY, measured.header.rt, measured.header.layout)
			if err != nil {
				return err
			}
			curY += usedH + 1.6
		}
		for i := idx; i < end; i++ {
			ln := measured.lines[i]
			if ln.empty {
				curY += ln.h
				continue
			}
			usedH, err := s.commitRichLayout(textX, curY, ln.rt, ln.layout)
			if err != nil {
				return err
			}
			curY += usedH
		}
		firstSlice = false
		idx = end
		if idx >= len(measured.lines) || s.noBreak {
			sa := measured.sa
			if s.suppressSpaceAfter {
				sa = 0
			}
			s.cursorY = startY + boxH + sa
			s.atPageTop = false
			break
		}
		if err := s.nextPage(); err != nil {
			return err
		}
	}
	return nil
}

// appendTOCBlock 按显式条目或文档已有大纲排布正文目录页，带层级缩进、矢量点线引导符与右对齐页码
// 入参: blk 目录排版块
// 返回: error 字体或排版错误
func (s *flowLayoutState) appendTOCBlock(blk FlowBlock) error {
	toc := FlowTOC{}
	if blk.TOC != nil {
		toc = *blk.TOC
	}
	rawEntries := toc.Entries
	if len(rawEntries) == 0 {
		if len(s.autoTOCEntries) > 0 {
			rawEntries = s.autoTOCEntries
		} else {
			outlines, err := s.editor.Outlines()
			if err != nil {
				return err
			}
			rawEntries = mergeAutoTOCEntries(flattenOutlinesToTOC(outlines, 1), s.headings)
		}
	}
	clickable := toc.Clickable == nil || *toc.Clickable
	entries := make([]FlowTOCEntry, 0, len(rawEntries))
	for _, entry := range rawEntries {
		if label := strings.TrimSpace(normalizeFlowText(entry.Title, true)); label != "" {
			entry.Title = label
			entries = append(entries, entry)
		}
	}
	title := strings.TrimSpace(toc.Title)
	if title == "" {
		title = strings.TrimSpace(blk.Text)
	}
	if len(entries) == 0 && title == "" {
		return nil
	}
	fontID, err := s.resolveFont(blk.Font)
	if err != nil {
		return err
	}
	baseSize := blk.FontSize
	if baseSize <= 0 {
		baseSize = s.docSize
	}
	indentStep := toc.Indent
	if indentStep <= 0 {
		indentStep = defaultFlowTOCIndent
	}
	leader := strings.ToLower(strings.TrimSpace(toc.Leader))
	if leader == "" {
		leader = "dots"
	}
	sa := blk.SpaceAfter
	if sa <= 0 {
		sa = 2.0
	}
	baseColor := normalizeFlowColor(blk.Color, s.docColor)
	if title != "" {
		titleSize := flowHeadingSize(1)
		titleAlign := strings.ToLower(strings.TrimSpace(blk.Align))
		if titleAlign == "" {
			titleAlign = "center"
		}
		titleRT := RichText{
			Runs:   []RichTextRun{{Text: title, Format: TextFormat{Font: fontID, Size: titleSize, Color: baseColor, Bold: true}}},
			Layout: TextLayout{AutoBidi: true, Wrap: true, Align: titleAlign, LineHeight: math.Round(titleSize*1.4*100) / 100},
		}
		if !s.noBreak && !s.atPageTop && len(entries) > 0 {
			_, titleEstH, err := s.layoutRich(titleRT, s.contentW)
			if err != nil {
				return err
			}
			firstRowEstH := resolveFlowLineHeight(blk.LineHeight, s.spec.LineHeight, baseSize, 1.48)
			sb := blk.SpaceBefore
			needH := sb + titleEstH + 4.5 + firstRowEstH
			if needH <= max(10.0, s.limitY-s.topY)*0.85 && s.cursorY+needH > s.limitY+0.05 {
				if err := s.nextPage(); err != nil {
					return err
				}
			}
		}
		if _, err := s.placeRichText(titleRT, 0, blk.SpaceBefore, 4.5, false); err != nil {
			return err
		}
	} else if !s.atPageTop && blk.SpaceBefore > 0 {
		s.cursorY += blk.SpaceBefore
	}
	for idx, entry := range entries {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		label := entry.Title
		level := entry.Level
		if level <= 0 {
			level = 1
		}
		if level > 4 {
			level = 4
		}
		size := baseSize
		bold := level == 1
		if level > 1 {
			size = max(2.6, baseSize*0.95)
		}
		lh := resolveFlowLineHeight(blk.LineHeight, s.spec.LineHeight, size, 1.48)
		hasPage := entry.Page > 0
		pageStr := ""
		pageTextW := 0.0
		if hasPage {
			pageStr = strconv.Itoa(entry.Page)
			pageTextW = s.measureFlowPrefixWidth(fontID, size, pageStr)
		}
		layoutRow := func(w float64) (float64, float64, float64, RichText, richLayout, float64, RichText, richLayout, float64, error) {
			indentX := min(float64(level-1)*indentStep, w*0.35)
			var pageBoxW, pageH float64
			var pageRT RichText
			var pageLayout richLayout
			if hasPage {
				pageBoxW = min(max(10.0, pageTextW+1.5), max(8.0, w*0.35))
				pageRT = RichText{
					Runs:   []RichTextRun{{Text: pageStr, Format: TextFormat{Font: fontID, Size: size, Color: baseColor, Bold: bold}}},
					Layout: TextLayout{AutoBidi: true, Wrap: false, Align: "right", LineHeight: lh},
				}
				var pErr error
				pageLayout, pageH, pErr = s.layoutRich(pageRT, pageBoxW)
				if pErr != nil {
					return 0, 0, 0, RichText{}, richLayout{}, 0, RichText{}, richLayout{}, 0, pErr
				}
			}
			titleW := max(10.0, w-indentX)
			if hasPage {
				titleW = max(10.0, w-indentX-pageBoxW-4.0)
			}
			titleRT := RichText{
				Runs:   []RichTextRun{{Text: label, Format: TextFormat{Font: fontID, Size: size, Color: baseColor, Bold: bold}}},
				Layout: TextLayout{AutoBidi: true, Wrap: true, Align: "left", LineHeight: lh},
			}
			titleLayout, titleH, tErr := s.layoutRich(titleRT, titleW)
			if tErr != nil {
				return 0, 0, 0, RichText{}, richLayout{}, 0, RichText{}, richLayout{}, 0, tErr
			}
			return indentX, pageBoxW, titleW, pageRT, pageLayout, pageH, titleRT, titleLayout, titleH, nil
		}
		measuredW := s.contentW
		indentX, pageBoxW, titleW, pageRT, pageLayout, pageH, titleRT, titleLayout, titleH, err := layoutRow(measuredW)
		if err != nil {
			return err
		}
		rowH := max(titleH, pageH)
		if !s.noBreak && !s.atPageTop && s.cursorY+rowH > s.limitY+0.05 {
			if err := s.nextPage(); err != nil {
				return err
			}
			if math.Abs(s.contentW-measuredW) > 0.01 {
				indentX, pageBoxW, titleW, pageRT, pageLayout, pageH, titleRT, titleLayout, titleH, err = layoutRow(s.contentW)
				if err != nil {
					return err
				}
				rowH = max(titleH, pageH)
			}
		}
		rowY := s.cursorY
		if _, err := s.commitRichLayout(s.contentX+indentX, rowY, titleRT, titleLayout); err != nil {
			return err
		}
		if hasPage {
			lastBottom := titleH
			if len(titleLayout.lines) > 0 {
				lastBottom = titleLayout.lines[len(titleLayout.lines)-1].bottom
			}
			pageY := rowY + max(0.0, lastBottom-pageH)
			if _, err := s.commitRichLayout(s.contentX+s.contentW-pageBoxW, pageY, pageRT, pageLayout); err != nil {
				return err
			}
			if !s.dryRun && leader != "none" {
				runes := []rune(label)
				lastStart := 0
				if len(titleLayout.lines) > 1 {
					lastStart = titleLayout.lines[len(titleLayout.lines)-2].end
				}
				lastText := label
				if lastStart > 0 && lastStart < len(runes) {
					lastText = string(runes[lastStart:])
				}
				lastW := min(titleW, s.measureFlowPrefixWidth(fontID, size, lastText))
				x1 := s.contentX + indentX + lastW + 2.0
				x2 := s.contentX + s.contentW - max(pageTextW, 2.0) - 2.0
				if x2-x1 >= 3.0 {
					lineW := 0.3
					dash := "0.45 1.15"
					if leader == "line" {
						lineW = 0.25
						dash = ""
					}
					lineY := rowY + max(size*0.5, lastBottom-size*0.28)
					stroke, fill := true, false
					box := Box{X: x1, Y: lineY - lineW/2, W: x2 - x1, H: max(lineW, 0.2)}
					midY := box.H / 2
					pathObj := &PathObject{
						Boundary:        editorBoxString(box),
						LineWidth:       lineW,
						LineWidthSet:    true,
						DashPattern:     dash,
						Stroke:          &stroke,
						Fill:            &fill,
						StrokeColor:     &StrokeColor{Value: defaultFlowTOCLeaderColor},
						AbbreviatedData: fmt.Sprintf("M 0 %s L %s %s", ofdNumber(midY), ofdNumber(box.W), ofdNumber(midY)),
					}
					id, err := s.editor.AddObject(s.curPage, GraphicObject{Type: "PathObject", PathObject: pathObj})
					if err != nil {
						return err
					}
					s.objectIDs = append(s.objectIDs, id)
				}
			}
		}
		if clickable && hasPage && !s.dryRun {
			s.pendingLinks = append(s.pendingLinks, flowPendingLink{
				page: s.curPage,
				box:  Box{X: s.contentX + indentX, Y: rowY, W: max(4.0, s.contentW-indentX), H: rowH},
				link: FlowLink{Page: entry.Page, Top: entry.Top},
			})
		}
		rowAfter := sa
		if idx == len(entries)-1 {
			rowAfter = max(sa, 3.5)
		}
		s.cursorY = rowY + rowH + rowAfter
		s.atPageTop = false
	}
	return nil
}

// resolveTableCellRichText 构建表格单元格富文本，优先使用局部混排片段并保留单元格内换行
// 入参: rawRuns 单元格富文本片段, fallback 纯文本回退内容, baseFmt 单元格基础格式, align 水平对齐方式
// 返回: RichText 单元格富文本, error 字体解析错误
func (s *flowLayoutState) resolveTableCellRichText(rawRuns []FlowRun, fallback string, baseFmt TextFormat, align string) (RichText, error) {
	layout := TextLayout{AutoBidi: true, Wrap: true, Align: align}
	if len(rawRuns) == 0 {
		return RichText{
			Runs:   []RichTextRun{{Text: normalizeFlowText(fallback, false), Format: baseFmt}},
			Layout: layout,
		}, nil
	}
	groups, err := s.resolveRunsByParagraph(rawRuns, baseFmt)
	if err != nil {
		return RichText{}, err
	}
	var runs []RichTextRun
	for i, g := range groups {
		if i > 0 {
			runs = append(runs, RichTextRun{Text: "\n", Format: baseFmt})
		}
		runs = append(runs, g...)
	}
	if len(runs) == 0 {
		runs = []RichTextRun{{Text: "", Format: baseFmt}}
	}
	return RichText{Runs: runs, Layout: layout}, nil
}

// computeAutoTableColWidths 基于各列单格内容自然宽度进行阻尼加权计算自适应列宽，保证总宽精确匹配totalW
// 入参: tbl 已填充内容的表格模型, totalW 目标表格总宽毫米
// 返回: []float64 各列宽度毫米
func (s *flowLayoutState) computeAutoTableColWidths(tbl Table, totalW float64) []float64 {
	cols := len(tbl.Columns)
	if cols == 0 {
		return nil
	}
	if cols == 1 {
		return []float64{totalW}
	}
	scores := make([]float64, cols)
	hasContent := false
	for r := range tbl.Cells {
		for c := range cols {
			cell := tbl.Cells[r][c]
			if cell.Covered || cell.ColSpan > 1 {
				continue
			}
			pad := tbl.effectivePadding(cell)
			text := strings.TrimSpace(richRunsPlainText(cell.Content.Runs))
			if text == "" {
				continue
			}
			hasContent = true
			fmt0 := cellDefaultFormat(cell)
			maxLineW := 0.0
			for _, ln := range strings.Split(text, "\n") {
				w := s.measureFlowPrefixWidth(fmt0.Font, fmt0.Size, strings.TrimSpace(ln))
				if w > maxLineW {
					maxLineW = w
				}
			}
			natW := maxLineW + pad.Left + pad.Right + 1.5
			damped := min(natW, 20.0) + math.Sqrt(max(0.0, natW-20.0))*3.2
			if damped > scores[c] {
				scores[c] = damped
			}
		}
	}
	if !hasContent {
		return nil
	}
	minW := min(defaultTableMinColWidth, totalW/float64(cols))
	sum := 0.0
	for c := range cols {
		if scores[c] < minW {
			scores[c] = minW
		}
		sum += scores[c]
	}
	if sum <= 0 {
		return nil
	}
	widths := make([]float64, cols)
	extra := max(0.0, totalW-minW*float64(cols))
	for c := range cols {
		widths[c] = minW + extra*(scores[c]/sum)
	}
	return widths
}

// appendTableBlock 构表、应用预设与合并单元格，并按首页与续页动态可用区域自动分页插入跨页续表
// 入参: blk 表格排版块
// 返回: error 字体或排版错误
func (s *flowLayoutState) appendTableBlock(blk FlowBlock) error {
	tSpec := blk.Table
	if tSpec == nil {
		return nil
	}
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
	if !s.noBreak && !s.atPageTop && s.limitY-s.cursorY < defaultFlowMinTableRemainH {
		if err := s.nextPage(); err != nil {
			return err
		}
	}
	hasHeader := len(tSpec.Headers) > 0 || len(tSpec.RichHeaders) > 0
	colCount := max(len(tSpec.Headers), len(tSpec.RichHeaders))
	for _, r := range tSpec.Rows {
		if len(r) > colCount {
			colCount = len(r)
		}
	}
	for _, r := range tSpec.RichRows {
		if len(r) > colCount {
			colCount = len(r)
		}
	}
	bodyRowCount := max(len(tSpec.Rows), len(tSpec.RichRows))
	rowCount := bodyRowCount
	if hasHeader {
		rowCount++
	}
	headerRowCount := tSpec.HeaderRows
	if headerRowCount == 0 && hasHeader {
		headerRowCount = 1
	}
	if headerRowCount > rowCount {
		headerRowCount = rowCount
	}
	bodyFmt := TextFormat{
		Font:  fontID,
		Size:  size,
		Color: normalizeFlowColor(blk.Color, s.docColor),
	}
	tbl := NewTable(rowCount, colCount, s.contentW, bodyFmt)
	explicitWidths := false
	if len(tSpec.ColWidths) == colCount {
		total := 0.0
		allPositive := true
		for _, w := range tSpec.ColWidths {
			if w <= 0 {
				allPositive = false
				break
			}
			total += w
		}
		if allPositive && total > 0 {
			minSum := defaultTableMinColWidth * float64(colCount)
			if s.contentW > minSum {
				extra := s.contentW - minSum
				for c, w := range tSpec.ColWidths {
					tbl.Columns[c].Width = defaultTableMinColWidth + extra*(w/total)
				}
			} else {
				each := s.contentW / float64(colCount)
				for c := range tSpec.ColWidths {
					tbl.Columns[c].Width = each
				}
			}
			explicitWidths = true
		}
	}
	colAlign := func(col int, fallback string) string {
		if col < len(tSpec.ColAligns) {
			if a := strings.ToLower(strings.TrimSpace(tSpec.ColAligns[col])); a != "" {
				return a
			}
		}
		return fallback
	}
	if tSpec.Preset != "" {
		if err := tbl.ApplyPreset(tSpec.Preset, headerRowCount > 0); err != nil {
			return err
		}
		if headerRowCount > 0 && tSpec.HeaderBackground != "" {
			bg := normalizeFlowColor(tSpec.HeaderBackground, defaultFlowTableHeaderBg)
			for r := range headerRowCount {
				for c := range colCount {
					tbl.Cells[r][c].Background = bg
				}
			}
		} else if headerRowCount > 1 {
			bg := tbl.Cells[0][0].Background
			for r := 1; r < headerRowCount; r++ {
				for c := range colCount {
					tbl.Cells[r][c].Background = bg
				}
			}
		}
	} else if headerRowCount > 0 {
		bg := normalizeFlowColor(tSpec.HeaderBackground, defaultFlowTableHeaderBg)
		for r := range headerRowCount {
			for c := range colCount {
				tbl.Cells[r][c].Background = bg
			}
		}
	}
	headerFmt := bodyFmt
	headerFmt.Bold = true
	rowOffset := 0
	if hasHeader {
		tbl.Rows[0].Header = headerRowCount > 0
		tbl.Rows[0].AutoHeight = true
		for c := range colCount {
			var rawRuns []FlowRun
			if c < len(tSpec.RichHeaders) {
				rawRuns = tSpec.RichHeaders[c]
			}
			cellText := ""
			if c < len(tSpec.Headers) {
				cellText = tSpec.Headers[c]
			}
			rt, err := s.resolveTableCellRichText(rawRuns, cellText, headerFmt, colAlign(c, "center"))
			if err != nil {
				return err
			}
			tbl.Cells[0][c].Content = rt
		}
		rowOffset = 1
	}
	for ri := range bodyRowCount {
		rIdx := ri + rowOffset
		isHdr := rIdx < headerRowCount
		tbl.Rows[rIdx].Header = isHdr
		tbl.Rows[rIdx].AutoHeight = true
		cellFmt := bodyFmt
		defaultAlign := "left"
		if isHdr {
			cellFmt = headerFmt
			defaultAlign = "center"
		}
		for c := range colCount {
			var rawRuns []FlowRun
			if ri < len(tSpec.RichRows) && c < len(tSpec.RichRows[ri]) {
				rawRuns = tSpec.RichRows[ri][c]
			}
			cellText := ""
			if ri < len(tSpec.Rows) && c < len(tSpec.Rows[ri]) {
				cellText = tSpec.Rows[ri][c]
			}
			rt, err := s.resolveTableCellRichText(rawRuns, cellText, cellFmt, colAlign(c, defaultAlign))
			if err != nil {
				return err
			}
			tbl.Cells[rIdx][c].Content = rt
		}
	}
	for _, m := range tSpec.Merges {
		if m.RowSpan > 1 || m.ColSpan > 1 {
			if err := tbl.MergeCells(TableCellRange{
				StartRow: m.Row,
				StartCol: m.Col,
				EndRow:   m.Row + m.RowSpan - 1,
				EndCol:   m.Col + m.ColSpan - 1,
			}); err != nil {
				return err
			}
		}
	}
	if !explicitWidths && (tSpec.AutoColWidths == nil || *tSpec.AutoColWidths) {
		if autoWidths := s.computeAutoTableColWidths(tbl, s.contentW); len(autoWidths) == colCount {
			for c, w := range autoWidths {
				tbl.Columns[c].Width = w
			}
		}
	}
	pagesBefore := len(s.editor.pages)
	firstAvailH := max(10.0, s.limitY-s.cursorY)
	nextAvailH := max(10.0, s.limitY-s.topY)
	repeatHeader := tSpec.RepeatHeader == nil || *tSpec.RepeatHeader
	var cachedTbl *tableMeasureCache
	var tblKey flowTableCacheKey
	if s.measureCache != nil {
		tblKey = flowTableCacheKey{table: tSpec, widthBits: math.Float64bits(s.contentW), fontKey: fontID}
		cachedTbl = s.measureCache.tables[tblKey]
	}
	placements, err := s.editor.addTableFlowBoxes(s.ctx, s.curPage, tbl, tableFlowOptions{
		firstBox:     Box{X: s.contentX, Y: s.cursorY, W: s.contentW, H: firstAvailH},
		nextBox:      Box{X: s.contentX, Y: s.topY, W: s.contentW, H: nextAvailH},
		nextPageW:    s.pageW,
		nextPageH:    s.pageH,
		repeatHeader: repeatHeader,
		dryRun:       s.dryRun,
		measuredIn:   cachedTbl,
		onMeasured: func(m *tableMeasureCache) {
			if s.measureCache != nil {
				s.measureCache.tables[tblKey] = m
			}
		},
		pageBoxFn: func(pIdx int) (Box, error) {
			pBox, err := s.pageBox(pIdx)
			if err != nil {
				return Box{}, err
			}
			ml := min(s.marginLeft, pBox.W*0.35)
			mr := min(s.marginRight, pBox.W*0.35)
			mt := min(s.marginTop, pBox.H*0.35)
			mb := min(s.marginBottom, pBox.H*0.35)
			return Box{
				X: pBox.X + ml,
				Y: pBox.Y + mt,
				W: max(10.0, pBox.W-ml-mr),
				H: max(10.0, pBox.H-mt-mb),
			}, nil
		},
	})
	if err != nil {
		return err
	}
	if !s.dryRun {
		if delta := len(s.editor.pages) - pagesBefore; delta > 0 {
			s.addedPages += delta
		}
		for _, pl := range placements {
			if pl.ID != "" {
				s.objectIDs = append(s.objectIDs, pl.ID)
			}
		}
	}
	if len(placements) > 0 {
		last := placements[len(placements)-1]
		s.curPage = last.Page
		if s.dryRun {
			for len(s.editor.pages)+len(s.virtualPages) <= s.curPage {
				s.virtualPages = append(s.virtualPages, Box{W: s.pageW, H: s.pageH})
				s.addedPages++
			}
		}
		box, err := s.pageBox(s.curPage)
		if err != nil {
			return err
		}
		s.applyPageMetrics(box)
		s.cursorY = last.Frame.Y + last.Frame.H + sa
		s.atPageTop = false
	}
	return nil
}

// measureImage 无副作用测算配图与图注在指定宽度下的缩放尺寸与间距，不注册图片资源
// 入参: blk 配图排版块, width 可用宽度毫米
// 返回: flowMeasuredImage 配图测算结果, error 图片或图注测算错误
func (s *flowLayoutState) measureImage(blk FlowBlock, width float64) (flowMeasuredImage, error) {
	im := blk.Image
	if im == nil {
		return flowMeasuredImage{}, nil
	}
	var pixSize image.Point
	resID := strings.TrimSpace(im.ResourceID)
	var imgKey flowImageSizeKey
	cacheHit := false
	if s.measureCache != nil {
		if resID != "" {
			imgKey = flowImageSizeKey{resID: resID}
		} else {
			imgKey = flowImageSizeKey{dataLen: len(im.Data), digest: sha256.Sum256(im.Data)}
		}
		pixSize, cacheHit = s.measureCache.images[imgKey]
	}
	if !cacheHit {
		if resID != "" {
			sz, err := s.editor.ImageSize(resID)
			if err != nil {
				return flowMeasuredImage{}, err
			}
			pixSize = sz
		} else {
			cfg, _, err := baseimage.DecodeConfigDataContext(s.ctx, im.Data)
			if err != nil {
				return flowMeasuredImage{}, err
			}
			pixSize = image.Pt(cfg.Width, cfg.Height)
		}
		if s.measureCache != nil {
			s.measureCache.images[imgKey] = pixSize
		}
	}
	if pixSize.X <= 0 || pixSize.Y <= 0 {
		return flowMeasuredImage{}, fmt.Errorf("invalid image dimensions")
	}
	sb := blk.SpaceBefore
	if sb <= 0 {
		sb = 2.5
	}
	sa := blk.SpaceAfter
	if sa <= 0 {
		sa = 4.0
	}
	var capMeasured *flowMeasuredRich
	capReserve := 0.0
	if caption := strings.TrimSpace(normalizeFlowText(im.Caption, false)); caption != "" {
		fontID, err := s.resolveFont(blk.Font)
		if err != nil {
			return flowMeasuredImage{}, err
		}
		capSize := im.CaptionSize
		if capSize <= 0 {
			capSize = defaultFlowCaptionSize
		}
		capColor := normalizeFlowColor(im.CaptionColor, defaultFlowCaptionColor)
		capAlign := strings.ToLower(strings.TrimSpace(im.Align))
		if capAlign == "" {
			capAlign = "center"
		}
		rt := RichText{
			Runs:   []RichTextRun{{Text: caption, Format: TextFormat{Font: fontID, Size: capSize, Color: capColor}}},
			Layout: TextLayout{AutoBidi: true, Wrap: true, Align: capAlign, LineHeight: math.Round(capSize*1.45*100) / 100},
		}
		lRes, h, err := s.layoutRich(rt, width)
		if err != nil {
			return flowMeasuredImage{}, err
		}
		capMeasured = &flowMeasuredRich{rt: rt, layout: lRes, h: h}
		capReserve = defaultFlowImageCaptionGap + h
	}
	aspect := float64(pixSize.Y) / float64(pixSize.X)
	w, h := im.Width, im.Height
	switch {
	case w > 0 && h > 0:
	case w > 0:
		h = w * aspect
	case h > 0:
		w = h / aspect
	default:
		w = min(width, float64(pixSize.X)*25.4/96.0)
		h = w * aspect
	}
	maxPageH := max(16.0, s.limitY-s.topY-capReserve)
	if w > width {
		scale := width / w
		w *= scale
		h *= scale
	}
	if h > maxPageH {
		scale := maxPageH / h
		w *= scale
		h *= scale
	}
	return flowMeasuredImage{w: w, h: h, sb: sb, sa: sa, capReserve: capReserve, caption: capMeasured}, nil
}

// appendImageBlock 解析图片尺寸、绑定图注并整体防拆页写入标准图片与富文本图注对象
// 入参: blk 配图排版块
// 返回: error 图片或排版错误
func (s *flowLayoutState) appendImageBlock(blk FlowBlock) error {
	im := blk.Image
	if im == nil {
		return nil
	}
	measuredW, measuredPageH := s.contentW, s.limitY-s.topY
	measured, err := s.measureImage(blk, measuredW)
	if err != nil {
		return err
	}
	var resID string
	if !s.dryRun {
		resID = strings.TrimSpace(im.ResourceID)
		if resID == "" {
			addedID, err := s.editor.AddImageContext(s.ctx, im.Data)
			if err != nil {
				return err
			}
			resID = addedID
		} else {
			sharedID, err := s.editor.ensureSharedImageResource(s.ctx, resID)
			if err != nil {
				return err
			}
			resID = sharedID
		}
	}
	totalH := measured.h + measured.capReserve
	if !s.atPageTop {
		s.cursorY += measured.sb
	}
	if !s.noBreak && !s.atPageTop && s.cursorY+totalH > s.limitY+0.05 {
		if err := s.nextPage(); err != nil {
			return err
		}
		if math.Abs(s.contentW-measuredW) > 0.01 || math.Abs((s.limitY-s.topY)-measuredPageH) > 0.01 {
			measured, err = s.measureImage(blk, s.contentW)
			if err != nil {
				return err
			}
		}
	}
	if !s.dryRun {
		align := strings.ToLower(strings.TrimSpace(im.Align))
		imgX := s.contentX
		switch align {
		case "right":
			imgX = s.contentX + max(0, s.contentW-measured.w)
		case "", "center":
			imgX = s.contentX + max(0, (s.contentW-measured.w)/2)
		}
		box := Box{X: imgX, Y: s.cursorY, W: measured.w, H: measured.h}
		id, err := s.editor.AddObject(s.curPage, GraphicObject{
			Type: "ImageObject",
			ImageObject: &ImageObject{
				ResourceID: resID,
				Boundary:   editorBoxString(box),
			},
		})
		if err != nil {
			return err
		}
		s.objectIDs = append(s.objectIDs, id)
	}
	s.cursorY += measured.h
	if measured.caption != nil {
		s.cursorY += defaultFlowImageCaptionGap
		if s.dryRun {
			s.cursorY += measured.caption.h
		} else {
			usedH, err := s.commitRichLayout(s.contentX, s.cursorY, measured.caption.rt, measured.caption.layout)
			if err != nil {
				return err
			}
			s.cursorY += usedH
		}
	}
	sa := measured.sa
	if s.suppressSpaceAfter {
		sa = 0
	}
	s.cursorY += sa
	s.atPageTop = false
	return nil
}

// measureSVG 无副作用测算流式SVG矢量图与图注在指定宽度下的缩放尺寸与间距
// 入参: blk SVG排版块, width 可用宽度毫米
// 返回: flowMeasuredImage 尺寸与图注测算结果, error 解析或测高错误
func (s *flowLayoutState) measureSVG(blk FlowBlock, width float64) (flowMeasuredImage, error) {
	sv := blk.SVG
	if sv == nil {
		return flowMeasuredImage{}, nil
	}
	var root *svgNode
	var viewBox Box
	var natW, natH float64
	if s.measureCache != nil {
		if cached, ok := s.measureCache.svgs[sv.SVG]; ok {
			root, viewBox, natW, natH = cached.root, cached.viewBox, cached.natW, cached.natH
		}
	}
	if root == nil {
		var err error
		root, viewBox, natW, natH, err = parseSVGDocument([]byte(sv.SVG))
		if err != nil {
			return flowMeasuredImage{}, err
		}
		if s.measureCache != nil {
			s.measureCache.svgs[sv.SVG] = flowSVGCacheVal{root: root, viewBox: viewBox, natW: natW, natH: natH}
		}
	}
	sb := blk.SpaceBefore
	if sb <= 0 {
		sb = 2.5
	}
	sa := blk.SpaceAfter
	if sa <= 0 {
		sa = 4.0
	}
	var capMeasured *flowMeasuredRich
	capReserve := 0.0
	if caption := strings.TrimSpace(normalizeFlowText(sv.Caption, false)); caption != "" {
		fontID, err := s.resolveFont(blk.Font)
		if err != nil {
			return flowMeasuredImage{}, err
		}
		capSize := sv.CaptionSize
		if capSize <= 0 {
			capSize = defaultFlowCaptionSize
		}
		capColor := normalizeFlowColor(sv.CaptionColor, defaultFlowCaptionColor)
		capAlign := strings.ToLower(strings.TrimSpace(sv.Align))
		if capAlign == "" {
			capAlign = "center"
		}
		rt := RichText{
			Runs:   []RichTextRun{{Text: caption, Format: TextFormat{Font: fontID, Size: capSize, Color: capColor}}},
			Layout: TextLayout{AutoBidi: true, Wrap: true, Align: capAlign, LineHeight: math.Round(capSize*1.45*100) / 100},
		}
		lRes, h, err := s.layoutRich(rt, width)
		if err != nil {
			return flowMeasuredImage{}, err
		}
		capMeasured = &flowMeasuredRich{rt: rt, layout: lRes, h: h}
		capReserve = defaultFlowImageCaptionGap + h
	}
	w, h := resolveSVGTargetSize(sv.Width, sv.Height, natW, natH)
	maxPageH := max(16.0, s.limitY-s.topY-capReserve)
	if w > width {
		scale := width / w
		w *= scale
		h *= scale
	}
	if h > maxPageH {
		scale := maxPageH / h
		w *= scale
		h *= scale
	}
	return flowMeasuredImage{w: w, h: h, sb: sb, sa: sa, capReserve: capReserve, caption: capMeasured, svgRoot: root, svgViewBox: viewBox}, nil
}

// appendSVGBlock 将流式SVG源码转换为原生OFD矢量复合对象，绑定图注并防拆页落盘
// 入参: blk SVG排版块
// 返回: error SVG转换或排版错误
func (s *flowLayoutState) appendSVGBlock(blk FlowBlock) error {
	sv := blk.SVG
	if sv == nil {
		return nil
	}
	measuredW, measuredPageH := s.contentW, s.limitY-s.topY
	measured, err := s.measureSVG(blk, measuredW)
	if err != nil {
		return err
	}
	totalH := measured.h + measured.capReserve
	if !s.atPageTop {
		s.cursorY += measured.sb
	}
	if !s.noBreak && !s.atPageTop && s.cursorY+totalH > s.limitY+0.05 {
		if err := s.nextPage(); err != nil {
			return err
		}
		if math.Abs(s.contentW-measuredW) > 0.01 || math.Abs((s.limitY-s.topY)-measuredPageH) > 0.01 {
			measured, err = s.measureSVG(blk, s.contentW)
			if err != nil {
				return err
			}
		}
	}
	if !s.dryRun {
		align := strings.ToLower(strings.TrimSpace(sv.Align))
		svgX := s.contentX
		switch align {
		case "right":
			svgX = s.contentX + max(0, s.contentW-measured.w)
		case "", "center":
			svgX = s.contentX + max(0, (s.contentW-measured.w)/2)
		}
		fontID, err := s.resolveFont(blk.Font)
		if err != nil {
			return err
		}
		root, viewBox := measured.svgRoot, measured.svgViewBox
		if root == nil {
			root, viewBox, _, _, err = parseSVGDocument([]byte(sv.SVG))
			if err != nil {
				return err
			}
		}
		box := Box{X: svgX, Y: s.cursorY, W: measured.w, H: measured.h}
		unbind := s.editor.bindPageIndex(s.curPage)
		obj, err := s.editor.buildSVGComposite(s.ctx, root, viewBox, box, SVGOptions{Font: fontID})
		unbind()
		if err != nil {
			return err
		}
		id, err := s.editor.AddObject(s.curPage, obj)
		if err != nil {
			return err
		}
		s.objectIDs = append(s.objectIDs, id)
	}
	s.cursorY += measured.h
	if measured.caption != nil {
		s.cursorY += defaultFlowImageCaptionGap
		if s.dryRun {
			s.cursorY += measured.caption.h
		} else {
			usedH, err := s.commitRichLayout(s.contentX, s.cursorY, measured.caption.rt, measured.caption.layout)
			if err != nil {
				return err
			}
			s.cursorY += usedH
		}
	}
	sa := measured.sa
	if s.suppressSpaceAfter {
		sa = 0
	}
	s.cursorY += sa
	s.atPageTop = false
	return nil
}

// measureColumns 无副作用估算并排多栏各栏宽度、钳制栏间距与整体最大高度，供整块防拆页及等高卡片使用
// 入参: blk 多栏块, totalW 可用总宽毫米
// 返回: []float64 各栏宽, float64 有效栏间距, float64 最大栏高, float64 段前距, float64 段后距, error 测高错误
func (s *flowLayoutState) measureColumns(blk FlowBlock, totalW float64) ([]float64, float64, float64, float64, float64, error) {
	gap := blk.ColumnGap
	if gap <= 0 {
		gap = defaultFlowColumnGap
	}
	sb := blk.SpaceBefore
	if sb <= 0 {
		sb = 2.0
	}
	sa := blk.SpaceAfter
	if sa <= 0 {
		sa = 3.5
	}
	widths, effGap := computeColumnWidths(blk.Columns, totalW, gap)
	maxH := 0.0
	for i, col := range blk.Columns {
		pad, hasCard := columnCardPadding(col, widths[i])
		innerW := max(10.0, widths[i]-pad*2)
		colH := 0.0
		atTop := true
		for j, child := range col.Blocks {
			h, err := s.estimateBlockMinHeight(child, innerW, false, atTop, hasCard && j == len(col.Blocks)-1)
			if err != nil {
				return nil, 0, 0, 0, 0, err
			}
			if h > 0 {
				colH += h
				atTop = false
			}
		}
		if hasCard {
			colH += pad * 2
		}
		if colH > maxH {
			maxH = colH
		}
	}
	return widths, effGap, maxH, sb, sa, nil
}

// appendColumnsBlock 并排排版2至4栏子块并整体防拆页，支持单栏等高卡片底纹与细边框
// 入参: blk 多栏排版块
// 返回: error 排版或写入错误
func (s *flowLayoutState) appendColumnsBlock(blk FlowBlock) error {
	measuredW, measuredPageH := s.contentW, s.limitY-s.topY
	widths, effGap, maxH, sb, sa, err := s.measureColumns(blk, measuredW)
	if err != nil || maxH <= 0 {
		return err
	}
	if !s.atPageTop {
		s.cursorY += sb
	}
	if !s.noBreak && !s.atPageTop && s.cursorY+maxH > s.limitY+0.05 {
		if err := s.nextPage(); err != nil {
			return err
		}
		if math.Abs(s.contentW-measuredW) > 0.01 || math.Abs((s.limitY-s.topY)-measuredPageH) > 0.01 {
			widths, effGap, maxH, sb, sa, err = s.measureColumns(blk, s.contentW)
			if err != nil || maxH <= 0 {
				return err
			}
		}
	}
	savedX, savedW, savedNoBreak, savedSuppress := s.contentX, s.contentW, s.noBreak, s.suppressSpaceAfter
	defer func() {
		s.contentX, s.contentW, s.noBreak, s.suppressSpaceAfter = savedX, savedW, savedNoBreak, savedSuppress
	}()
	startY := s.cursorY
	maxEndY := startY
	colX := savedX
	s.noBreak = true
	for i, col := range blk.Columns {
		pad, hasCard := columnCardPadding(col, widths[i])
		if hasCard && !s.dryRun {
			cardBox := Box{X: colX, Y: startY, W: widths[i], H: maxH}
			if col.Background != "" || col.Gradient != nil {
				bgObj, err := s.flowFillRectangle(cardBox, normalizeFlowColor(col.Background, defaultFlowCalloutBackground), col.Gradient)
				if err != nil {
					return err
				}
				bgID, err := s.editor.AddObject(s.curPage, bgObj)
				if err != nil {
					return err
				}
				s.objectIDs = append(s.objectIDs, bgID)
			}
			if col.BorderColor != "" || col.BorderWidth > 0 {
				bw := col.BorderWidth
				if bw <= 0 {
					bw = defaultFlowColumnBorderWidth
				}
				borderID, err := s.editor.AddObject(s.curPage, flowBorderRectangle(cardBox, normalizeFlowColor(col.BorderColor, defaultFlowColumnBorderColor), bw))
				if err != nil {
					return err
				}
				s.objectIDs = append(s.objectIDs, borderID)
			}
		}
		s.contentX = colX + pad
		s.contentW = max(10.0, widths[i]-pad*2)
		s.cursorY = startY + pad
		s.atPageTop = true
		for j, child := range col.Blocks {
			if err := s.ctx.Err(); err != nil {
				return err
			}
			s.suppressSpaceAfter = hasCard && j == len(col.Blocks)-1
			if err := s.appendBlock(child); err != nil {
				return err
			}
		}
		s.suppressSpaceAfter = false
		endY := s.cursorY + pad
		if hasCard && startY+maxH > endY {
			endY = startY + maxH
		}
		if endY > maxEndY {
			maxEndY = endY
		}
		colX += widths[i] + effGap
	}
	if savedSuppress {
		sa = 0
	}
	s.cursorY = maxEndY + sa
	s.atPageTop = false
	return nil
}

// flowFillRectangle 构造支持纯色半透明或标准OFD线性/径向渐变的矩形背景路径对象
// 入参: box 页面坐标矩形范围, bgColor 纯色回退值, grad 可选渐变定义
// 返回: GraphicObject 路径图元, error 渐变构造错误
func (s *flowLayoutState) flowFillRectangle(box Box, bgColor string, grad *Gradient) (GraphicObject, error) {
	if grad == nil {
		return richRectangle(box, bgColor), nil
	}
	fc, err := s.editor.GradientFillColor(Box{W: box.W, H: box.H}, *grad)
	if err != nil {
		return GraphicObject{}, err
	}
	fill, stroke := true, false
	return GraphicObject{
		Type: "PathObject",
		PathObject: &PathObject{
			Boundary:        editorBoxString(box),
			Fill:            &fill,
			Stroke:          &stroke,
			FillColor:       fc,
			AbbreviatedData: fmt.Sprintf("M 0 0 L %s 0 L %s %s L 0 %s C", ofdNumber(box.W), ofdNumber(box.W), ofdNumber(box.H), ofdNumber(box.H)),
		},
	}, nil
}
