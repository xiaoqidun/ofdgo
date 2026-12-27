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
	"strings"
)

// 流式排版块类型常量
const (
	// FlowBlockTitle 标题排版块
	FlowBlockTitle FlowBlockKind = "title"
	// FlowBlockHeading 多级标题排版块
	FlowBlockHeading FlowBlockKind = "heading"
	// FlowBlockParagraph 正文段落排版块
	FlowBlockParagraph FlowBlockKind = "paragraph"
	// FlowBlockList 有序或无序列表排版块
	FlowBlockList FlowBlockKind = "list"
	// FlowBlockCallout 提示或引用框排版块
	FlowBlockCallout FlowBlockKind = "callout"
	// FlowBlockCode 等宽底纹代码块
	FlowBlockCode FlowBlockKind = "code"
	// FlowBlockTOC 正文目录排版块
	FlowBlockTOC FlowBlockKind = "toc"
	// FlowBlockDivider 水平分隔线排版块
	FlowBlockDivider FlowBlockKind = "divider"
	// FlowBlockTable 自动分页表格排版块
	FlowBlockTable FlowBlockKind = "table"
	// FlowBlockImage 流式配图与图注排版块
	FlowBlockImage FlowBlockKind = "image"
	// FlowBlockSVG 流式原生SVG矢量图与图注排版块
	FlowBlockSVG FlowBlockKind = "svg"
	// FlowBlockColumns 并排多栏排版块
	FlowBlockColumns FlowBlockKind = "columns"
	// FlowBlockSpacer 垂直留白排版块
	FlowBlockSpacer FlowBlockKind = "spacer"
	// FlowBlockPageBreak 强制换页排版块
	FlowBlockPageBreak FlowBlockKind = "pageBreak"
	// FlowBlockSectionBreak 流式分节换页排版块
	FlowBlockSectionBreak FlowBlockKind = "sectionBreak"
)

// 流式列表编号与符号风格常量
const (
	// FlowListBullet 实心圆点无序列表
	FlowListBullet FlowListStyle = "bullet"
	// FlowListDash 短横线无序列表
	FlowListDash FlowListStyle = "dash"
	// FlowListDecimal 阿拉伯数字有序列表
	FlowListDecimal FlowListStyle = "decimal"
	// FlowListChinese 中文顿号层级编号
	FlowListChinese FlowListStyle = "chinese"
	// FlowListChineseParen 中文括号层级编号
	FlowListChineseParen FlowListStyle = "chineseParen"
)

// 流式排版默认尺寸、字号与颜色常量
const (
	defaultFlowPageWidth          = 210.0
	defaultFlowPageHeight         = 297.0
	defaultFlowMargin             = 25.4
	defaultFlowFontSize           = 3.704
	defaultFlowTitleSize          = 7.761
	defaultFlowHeading1Size       = 5.644
	defaultFlowHeading2Size       = 4.939
	defaultFlowHeading3Size       = 4.233
	defaultFlowCaptionSize        = 3.175
	defaultFlowTextColor          = "0 0 0"
	defaultFlowCaptionColor       = "96 106 114"
	defaultFlowDividerColor       = "180 186 194"
	defaultFlowDividerWidth       = 0.4
	defaultFlowTableHeaderBg      = "240 244 247"
	defaultFlowCalloutBorderColor = "8 127 109"
	defaultFlowCalloutBackground  = "244 248 247"
	defaultFlowCalloutAccentWidth = 1.2
	defaultFlowCalloutPadding     = 3.6
	defaultFlowCodeBorderColor    = "100 116 139"
	defaultFlowCodeBackground     = "245 247 249"
	defaultFlowCodeAccentWidth    = 0.9
	defaultFlowCodePadding        = 3.2
	defaultFlowTOCIndent          = 5.5
	defaultFlowTOCLeaderColor     = "160 168 176"
	defaultFlowColumnBorderColor  = "214 220 226"
	defaultFlowColumnBorderWidth  = 0.35
	defaultFlowColumnPadding      = 3.2
	defaultFlowColumnGap          = 6.0
	defaultFlowImageCaptionGap    = 2.0
	defaultFlowSpacerHeight       = 6.0
	defaultFlowMinTableRemainH    = 22.0
	flowListMaxDepth              = 128
)

// FlowBlockKind 定义流式文档排版块类型
type FlowBlockKind string

// FlowListStyle 定义流式列表编号与符号风格
type FlowListStyle string

// FlowDocument 定义流式自动分页排版文档规范，全部长度与行高单位均为毫米
type FlowDocument struct {
	PageWidth    float64           `json:"pageWidth,omitempty"`
	PageHeight   float64           `json:"pageHeight,omitempty"`
	MarginTop    float64           `json:"marginTop,omitempty"`
	MarginBottom float64           `json:"marginBottom,omitempty"`
	MarginLeft   float64           `json:"marginLeft,omitempty"`
	MarginRight  float64           `json:"marginRight,omitempty"`
	Font         string            `json:"font,omitempty"`
	FontSize     float64           `json:"fontSize,omitempty"`
	Color        string            `json:"color,omitempty"`
	LineHeight   float64           `json:"lineHeight,omitempty"`
	AutoOutline  bool              `json:"autoOutline,omitempty"`
	HeaderFooter *HeaderFooterRule `json:"headerFooter,omitempty"`
	Blocks       []FlowBlock       `json:"blocks"`
}

// FlowLink 定义流式行内或目录跳转目标，URI与1基页码二选一
type FlowLink struct {
	URI  string  `json:"uri,omitempty"`
	Page int     `json:"page,omitempty"`
	Top  float64 `json:"top,omitempty"`
}

// FlowRun 定义段内局部富文本片段，未显式设置的样式自动继承所属排版块
type FlowRun struct {
	Text       string    `json:"text"`
	Font       string    `json:"font,omitempty"`
	FontSize   float64   `json:"fontSize,omitempty"`
	Color      string    `json:"color,omitempty"`
	Background string    `json:"background,omitempty"`
	Bold       *bool     `json:"bold,omitempty"`
	Italic     *bool     `json:"italic,omitempty"`
	Underline  *bool     `json:"underline,omitempty"`
	Strikeout  *bool     `json:"strikeout,omitempty"`
	Link       *FlowLink `json:"link,omitempty"`
}

// FlowListNode 定义支持多级嵌套的流式列表树节点
type FlowListNode struct {
	Text      string         `json:"text,omitempty"`
	Runs      []FlowRun      `json:"runs,omitempty"`
	ListStyle FlowListStyle  `json:"listStyle,omitempty"`
	ListStart int            `json:"listStart,omitempty"`
	Children  []FlowListNode `json:"children,omitempty"`
}

// FlowSection 定义流式分节后的页面尺寸、四周边距与独立页眉页脚规则
type FlowSection struct {
	PageWidth    float64           `json:"pageWidth,omitempty"`
	PageHeight   float64           `json:"pageHeight,omitempty"`
	MarginTop    float64           `json:"marginTop,omitempty"`
	MarginBottom float64           `json:"marginBottom,omitempty"`
	MarginLeft   float64           `json:"marginLeft,omitempty"`
	MarginRight  float64           `json:"marginRight,omitempty"`
	HeaderFooter *HeaderFooterRule `json:"headerFooter,omitempty"`
	ClearHeader  bool              `json:"clearHeader,omitempty"`
}

// FlowTableMerge 定义流式表格单元格合并区间（零基行列，含表头第0行）
type FlowTableMerge struct {
	Row     int `json:"row"`
	Col     int `json:"col"`
	RowSpan int `json:"rowSpan"`
	ColSpan int `json:"colSpan"`
}

// FlowTable 定义自动分页流式表格的数据、列宽、对齐、多级表头、预设风格与合并规则
type FlowTable struct {
	Headers          []string         `json:"headers,omitempty"`
	RichHeaders      [][]FlowRun      `json:"richHeaders,omitempty"`
	Rows             [][]string       `json:"rows,omitempty"`
	RichRows         [][][]FlowRun    `json:"richRows,omitempty"`
	HeaderRows       int              `json:"headerRows,omitempty"`
	RepeatHeader     *bool            `json:"repeatHeader,omitempty"`
	AutoColWidths    *bool            `json:"autoColWidths,omitempty"`
	ColWidths        []float64        `json:"colWidths,omitempty"`
	ColAligns        []string         `json:"colAligns,omitempty"`
	Preset           TablePreset      `json:"preset,omitempty"`
	HeaderBackground string           `json:"headerBackground,omitempty"`
	Merges           []FlowTableMerge `json:"merges,omitempty"`
}

// FlowImage 定义流式配图的数据源、目标毫米尺寸、对齐方式与可选图注
type FlowImage struct {
	Data         []byte  `json:"data,omitempty"`
	ResourceID   string  `json:"resourceID,omitempty"`
	Width        float64 `json:"width,omitempty"`
	Height       float64 `json:"height,omitempty"`
	Align        string  `json:"align,omitempty"`
	Caption      string  `json:"caption,omitempty"`
	CaptionSize  float64 `json:"captionSize,omitempty"`
	CaptionColor string  `json:"captionColor,omitempty"`
}

// FlowSVG 定义流式原生SVG矢量图源码、目标毫米尺寸、对齐方式与可选图注
type FlowSVG struct {
	SVG          string  `json:"svg"`
	Width        float64 `json:"width,omitempty"`
	Height       float64 `json:"height,omitempty"`
	Align        string  `json:"align,omitempty"`
	Caption      string  `json:"caption,omitempty"`
	CaptionSize  float64 `json:"captionSize,omitempty"`
	CaptionColor string  `json:"captionColor,omitempty"`
}

// FlowCallout 定义带左侧强调色条与浅底纹或渐变的提示或引用框排版模型
type FlowCallout struct {
	Title       string    `json:"title,omitempty"`
	Text        string    `json:"text,omitempty"`
	Runs        []FlowRun `json:"runs,omitempty"`
	BorderColor string    `json:"borderColor,omitempty"`
	Background  string    `json:"background,omitempty"`
	Gradient    *Gradient `json:"gradient,omitempty"`
	AccentWidth float64   `json:"accentWidth,omitempty"`
	Padding     float64   `json:"padding,omitempty"`
}

// FlowCode 定义带可选语言标签、左强调色条与浅底纹或渐变的流式代码块
type FlowCode struct {
	Language    string    `json:"language,omitempty"`
	Code        string    `json:"code"`
	BorderColor string    `json:"borderColor,omitempty"`
	Background  string    `json:"background,omitempty"`
	Gradient    *Gradient `json:"gradient,omitempty"`
	AccentWidth float64   `json:"accentWidth,omitempty"`
	Padding     float64   `json:"padding,omitempty"`
}

// FlowTOCEntry 定义正文目录块中的单条目录项，Level从1开始，Page为从1开始的页码（0表示不显示页码）
type FlowTOCEntry struct {
	Level int     `json:"level,omitempty"`
	Title string  `json:"title"`
	Page  int     `json:"page"`
	Top   float64 `json:"top,omitempty"`
}

// FlowTOC 定义流式正文目录块的标题、引导点线风格、层级缩进、可点击开关与条目序列，Entries为空时自动从正文或文档大纲生成
type FlowTOC struct {
	Title     string         `json:"title,omitempty"`
	Leader    string         `json:"leader,omitempty"`
	Indent    float64        `json:"indent,omitempty"`
	Clickable *bool          `json:"clickable,omitempty"`
	Entries   []FlowTOCEntry `json:"entries,omitempty"`
}

// FlowHeading 记录流式排版中单个标题块的层级（从1开始）、纯文本标题、零基落位页码及纵坐标毫米
type FlowHeading struct {
	Level int     `json:"level"`
	Title string  `json:"title"`
	Page  int     `json:"page"`
	Y     float64 `json:"y,omitempty"`
}

// FlowColumn 定义并排多栏容器中的单栏宽度权重、可选卡片样式或渐变与子排版块序列
type FlowColumn struct {
	Width       float64     `json:"width,omitempty"`
	Background  string      `json:"background,omitempty"`
	Gradient    *Gradient   `json:"gradient,omitempty"`
	BorderColor string      `json:"borderColor,omitempty"`
	BorderWidth float64     `json:"borderWidth,omitempty"`
	Padding     float64     `json:"padding,omitempty"`
	Blocks      []FlowBlock `json:"blocks"`
}

// FlowBlock 定义单个流式排版块，支持文本混排、嵌套列表、提示框、代码块、目录、分隔线、续表、配图、多栏、留白、分页与分节符
type FlowBlock struct {
	Type         FlowBlockKind  `json:"type"`
	Text         string         `json:"text,omitempty"`
	Runs         []FlowRun      `json:"runs,omitempty"`
	Items        []string       `json:"items,omitempty"`
	RichItems    [][]FlowRun    `json:"richItems,omitempty"`
	Nodes        []FlowListNode `json:"nodes,omitempty"`
	Ordered      bool           `json:"ordered,omitempty"`
	ListStyle    FlowListStyle  `json:"listStyle,omitempty"`
	ListStart    int            `json:"listStart,omitempty"`
	Level        int            `json:"level,omitempty"`
	Font         string         `json:"font,omitempty"`
	FontSize     float64        `json:"fontSize,omitempty"`
	Bold         bool           `json:"bold,omitempty"`
	Italic       bool           `json:"italic,omitempty"`
	Underline    bool           `json:"underline,omitempty"`
	Strikeout    bool           `json:"strikeout,omitempty"`
	Color        string         `json:"color,omitempty"`
	Align        string         `json:"align,omitempty"`
	Indent       float64        `json:"indent,omitempty"`
	LineHeight   float64        `json:"lineHeight,omitempty"`
	SpaceBefore  float64        `json:"spaceBefore,omitempty"`
	SpaceAfter   float64        `json:"spaceAfter,omitempty"`
	KeepWithNext *bool          `json:"keepWithNext,omitempty"`
	LineWidth    float64        `json:"lineWidth,omitempty"`
	Height       float64        `json:"height,omitempty"`
	Table        *FlowTable     `json:"table,omitempty"`
	Image        *FlowImage     `json:"image,omitempty"`
	SVG          *FlowSVG       `json:"svg,omitempty"`
	Callout      *FlowCallout   `json:"callout,omitempty"`
	Code         *FlowCode      `json:"code,omitempty"`
	TOC          *FlowTOC       `json:"toc,omitempty"`
	Section      *FlowSection   `json:"section,omitempty"`
	Columns      []FlowColumn   `json:"columns,omitempty"`
	ColumnGap    float64        `json:"columnGap,omitempty"`
}

// FlowResult 返回流式排版的起止零基页码、新增页数、创建对象标识、标题落位记录及最终纵坐标
type FlowResult struct {
	StartPage  int           `json:"startPage"`
	EndPage    int           `json:"endPage"`
	AddedPages int           `json:"addedPages"`
	ObjectIDs  []string      `json:"objectIDs"`
	Headings   []FlowHeading `json:"headings,omitempty"`
	CursorY    float64       `json:"cursorY"`
}

// validFlowAlign 判断对齐关键字是否受流式排版支持
// 入参: raw 原始对齐文本
// 返回: bool 是否合法
func validFlowAlign(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "left", "center", "right", "justify", "distributed":
		return true
	default:
		return false
	}
}

// flowHeadingSize 根据标题级别返回默认字号（毫米）
// 入参: level 标题级别（1至3）
// 返回: float64 标题默认字号
func flowHeadingSize(level int) float64 {
	switch level {
	case 1:
		return defaultFlowHeading1Size
	case 2:
		return defaultFlowHeading2Size
	default:
		return defaultFlowHeading3Size
	}
}

// normalizeFlowColor 将十六进制或OFD空格RGB颜色规整为OFD三元组，空值返回fallback
// 入参: raw 原始颜色文本, fallback 默认颜色
// 返回: string OFD颜色值
func normalizeFlowColor(raw, fallback string) string {
	if normalized, err := normalizeHeaderFooterColor(raw); err == nil && normalized != "" {
		return normalized
	}
	return fallback
}

// Validate 校验流式排版文档及全部块字段的合法性
// 返回: error 校验错误
func (d FlowDocument) Validate() error {
	if len(d.Blocks) == 0 {
		return fmt.Errorf("flow document requires at least one block")
	}
	for _, pair := range []struct {
		name string
		val  float64
	}{
		{"pageWidth", d.PageWidth},
		{"pageHeight", d.PageHeight},
		{"marginTop", d.MarginTop},
		{"marginBottom", d.MarginBottom},
		{"marginLeft", d.MarginLeft},
		{"marginRight", d.MarginRight},
		{"fontSize", d.FontSize},
		{"lineHeight", d.LineHeight},
	} {
		if !finite(pair.val) || pair.val < 0 {
			return fmt.Errorf("invalid flow %s", pair.name)
		}
	}
	if d.Color != "" {
		if _, err := normalizeHeaderFooterColor(d.Color); err != nil {
			return fmt.Errorf("invalid flow color: %w", err)
		}
	}
	if d.HeaderFooter != nil {
		if err := d.HeaderFooter.Validate(); err != nil {
			return err
		}
	}
	for i, blk := range d.Blocks {
		if err := blk.Validate(); err != nil {
			return fmt.Errorf("flow block %d: %w", i, err)
		}
	}
	return nil
}

// Validate 校验单个流式排版块及子结构字段合法性
// 返回: error 校验错误
func (b FlowBlock) Validate() error {
	return b.validateDepth(0)
}

// Validate 校验流式跳转目标合法性
// 返回: error 校验错误
func (l FlowLink) Validate() error {
	uri := strings.TrimSpace(l.URI)
	if (uri == "") == (l.Page <= 0) {
		return fmt.Errorf("flow link requires exactly one of uri or positive page")
	}
	if uri != "" && !structureXMLText(uri) {
		return fmt.Errorf("invalid flow link uri")
	}
	if l.Page < 0 {
		return fmt.Errorf("invalid flow link page")
	}
	if !finite(l.Top) || l.Top < 0 {
		return fmt.Errorf("invalid flow link top")
	}
	return nil
}

// Validate 校验嵌套列表树节点及子节点合法性
// 返回: error 校验错误
func (n FlowListNode) Validate() error {
	return n.validateDepth(0)
}

// validateDepth 按嵌套层级校验列表树节点，仅保留防栈溢出深度保护
// 入参: depth 当前嵌套深度
// 返回: error 校验错误
func (n FlowListNode) validateDepth(depth int) error {
	if depth >= flowListMaxDepth {
		return fmt.Errorf("nested list exceeds maximum depth")
	}
	if !structureXMLText(n.Text) {
		return fmt.Errorf("invalid list node text")
	}
	if n.ListStart < 0 {
		return fmt.Errorf("invalid list node start")
	}
	switch n.ListStyle {
	case "", FlowListBullet, FlowListDash, FlowListDecimal, FlowListChinese, FlowListChineseParen:
	default:
		return fmt.Errorf("invalid list node style %q", n.ListStyle)
	}
	for _, run := range n.Runs {
		if err := run.Validate(); err != nil {
			return err
		}
	}
	for i, child := range n.Children {
		if err := child.validateDepth(depth + 1); err != nil {
			return fmt.Errorf("child %d: %w", i, err)
		}
	}
	return nil
}

// Validate 校验流式分节的页面尺寸、四周边距与页眉页脚规则合法性
// 返回: error 校验错误
func (s FlowSection) Validate() error {
	for _, v := range []float64{s.PageWidth, s.PageHeight, s.MarginTop, s.MarginBottom, s.MarginLeft, s.MarginRight} {
		if !finite(v) || v < 0 {
			return fmt.Errorf("invalid section metric")
		}
	}
	if s.HeaderFooter != nil {
		if err := s.HeaderFooter.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// Validate 校验单个段内富文本片段字段合法性
// 返回: error 校验错误
func (r FlowRun) Validate() error {
	if !structureXMLText(r.Text) {
		return fmt.Errorf("invalid run text")
	}
	if !finite(r.FontSize) || r.FontSize < 0 {
		return fmt.Errorf("invalid run fontSize")
	}
	if r.Color != "" {
		if _, err := normalizeHeaderFooterColor(r.Color); err != nil {
			return err
		}
	}
	if r.Background != "" {
		if _, err := normalizeHeaderFooterColor(r.Background); err != nil {
			return err
		}
	}
	if r.Link != nil {
		if err := r.Link.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// Validate 校验流式表格配置、列宽、对齐、预设风格与合并区间合法性
// 返回: error 校验错误
func (t FlowTable) Validate() error {
	cols := max(len(t.Headers), len(t.RichHeaders))
	for _, h := range t.Headers {
		if !structureXMLText(h) {
			return fmt.Errorf("invalid table header text")
		}
	}
	for _, row := range t.Rows {
		if len(row) > cols {
			cols = len(row)
		}
		for _, cell := range row {
			if !structureXMLText(cell) {
				return fmt.Errorf("invalid table cell text")
			}
		}
	}
	for _, row := range t.RichRows {
		if len(row) > cols {
			cols = len(row)
		}
	}
	if cols == 0 {
		return fmt.Errorf("table block requires headers or rows")
	}
	for _, cell := range t.RichHeaders {
		for _, run := range cell {
			if err := run.Validate(); err != nil {
				return err
			}
		}
	}
	for _, row := range t.RichRows {
		for _, cell := range row {
			for _, run := range cell {
				if err := run.Validate(); err != nil {
					return err
				}
			}
		}
	}
	for _, w := range t.ColWidths {
		if !finite(w) || w < 0 {
			return fmt.Errorf("invalid table column width")
		}
	}
	for _, align := range t.ColAligns {
		if align != "" && !validFlowAlign(align) {
			return fmt.Errorf("invalid table column align %q", align)
		}
	}
	switch t.Preset {
	case "", TablePresetGrid, TablePresetThreeLine, TablePresetZebra, TablePresetPlain:
	default:
		return fmt.Errorf("invalid table preset %q", t.Preset)
	}
	if t.HeaderBackground != "" {
		if _, err := normalizeHeaderFooterColor(t.HeaderBackground); err != nil {
			return err
		}
	}
	totalRows := max(len(t.Rows), len(t.RichRows))
	if len(t.Headers) > 0 || len(t.RichHeaders) > 0 {
		totalRows++
	}
	if t.HeaderRows < 0 || t.HeaderRows > totalRows {
		return fmt.Errorf("invalid table headerRows %d", t.HeaderRows)
	}
	for i, m := range t.Merges {
		if m.Row < 0 || m.Col < 0 || m.RowSpan < 1 || m.ColSpan < 1 || m.Row+m.RowSpan > totalRows || m.Col+m.ColSpan > cols {
			return fmt.Errorf("invalid table merge (%d,%d,%d,%d)", m.Row, m.Col, m.RowSpan, m.ColSpan)
		}
		for j := i + 1; j < len(t.Merges); j++ {
			o := t.Merges[j]
			if m.Row < o.Row+o.RowSpan && o.Row < m.Row+m.RowSpan && m.Col < o.Col+o.ColSpan && o.Col < m.Col+m.ColSpan {
				return fmt.Errorf("overlapping table merges (%d,%d,%d,%d) and (%d,%d,%d,%d)", m.Row, m.Col, m.RowSpan, m.ColSpan, o.Row, o.Col, o.RowSpan, o.ColSpan)
			}
		}
	}
	return nil
}

// Validate 校验流式配图的数据源、尺寸、对齐及图注样式合法性
// 返回: error 校验错误
func (im FlowImage) Validate() error {
	if len(im.Data) == 0 && strings.TrimSpace(im.ResourceID) == "" {
		return fmt.Errorf("image block requires data or resourceID")
	}
	if !structureXMLText(im.Caption) {
		return fmt.Errorf("invalid image caption")
	}
	for _, v := range []float64{im.Width, im.Height, im.CaptionSize} {
		if !finite(v) || v < 0 {
			return fmt.Errorf("invalid image metric")
		}
	}
	if im.Align != "" {
		switch strings.ToLower(strings.TrimSpace(im.Align)) {
		case "left", "center", "right":
		default:
			return fmt.Errorf("invalid image align %q", im.Align)
		}
	}
	if im.CaptionColor != "" {
		if _, err := normalizeHeaderFooterColor(im.CaptionColor); err != nil {
			return err
		}
	}
	return nil
}

// Validate 校验流式SVG矢量图的源码、尺寸、对齐及图注样式合法性
// 返回: error 校验错误
func (sv FlowSVG) Validate() error {
	if strings.TrimSpace(sv.SVG) == "" {
		return fmt.Errorf("svg block requires svg content")
	}
	if !structureXMLText(sv.Caption) {
		return fmt.Errorf("invalid svg caption")
	}
	for _, v := range []float64{sv.Width, sv.Height, sv.CaptionSize} {
		if !finite(v) || v < 0 {
			return fmt.Errorf("invalid svg metric")
		}
	}
	if sv.Align != "" {
		switch strings.ToLower(strings.TrimSpace(sv.Align)) {
		case "left", "center", "right":
		default:
			return fmt.Errorf("invalid svg align %q", sv.Align)
		}
	}
	if sv.CaptionColor != "" {
		if _, err := normalizeHeaderFooterColor(sv.CaptionColor); err != nil {
			return err
		}
	}
	return nil
}

// Validate 校验提示或引用框的颜色、内边距与混排片段合法性
// 返回: error 校验错误
func (c FlowCallout) Validate() error {
	if !structureXMLText(c.Title) || !structureXMLText(c.Text) {
		return fmt.Errorf("invalid callout text")
	}
	for _, v := range []float64{c.AccentWidth, c.Padding} {
		if !finite(v) || v < 0 {
			return fmt.Errorf("invalid callout metric")
		}
	}
	if c.BorderColor != "" {
		if _, err := normalizeHeaderFooterColor(c.BorderColor); err != nil {
			return err
		}
	}
	if c.Background != "" {
		if _, err := normalizeHeaderFooterColor(c.Background); err != nil {
			return err
		}
	}
	if c.Gradient != nil {
		if err := c.Gradient.Validate(); err != nil {
			return fmt.Errorf("callout gradient: %w", err)
		}
	}
	for _, run := range c.Runs {
		if err := run.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// Validate 校验代码块文本、尺寸与颜色配置合法性
// 返回: error 校验错误
func (c FlowCode) Validate() error {
	if !structureXMLText(c.Language) || !structureXMLText(c.Code) {
		return fmt.Errorf("invalid code text")
	}
	for _, v := range []float64{c.AccentWidth, c.Padding} {
		if !finite(v) || v < 0 {
			return fmt.Errorf("invalid code metric")
		}
	}
	if c.BorderColor != "" {
		if _, err := normalizeHeaderFooterColor(c.BorderColor); err != nil {
			return err
		}
	}
	if c.Background != "" {
		if _, err := normalizeHeaderFooterColor(c.Background); err != nil {
			return err
		}
	}
	if c.Gradient != nil {
		if err := c.Gradient.Validate(); err != nil {
			return fmt.Errorf("code gradient: %w", err)
		}
	}
	return nil
}

// Validate 校验目录块缩进、引导符风格及条目合法性
// 返回: error 校验错误
func (t FlowTOC) Validate() error {
	if !structureXMLText(t.Title) {
		return fmt.Errorf("invalid toc title")
	}
	if !finite(t.Indent) || t.Indent < 0 {
		return fmt.Errorf("invalid toc indent")
	}
	switch strings.ToLower(strings.TrimSpace(t.Leader)) {
	case "", "dots", "line", "none":
	default:
		return fmt.Errorf("invalid toc leader %q", t.Leader)
	}
	for _, entry := range t.Entries {
		if entry.Level < 0 || entry.Page < 0 || !finite(entry.Top) || entry.Top < 0 || !structureXMLText(entry.Title) {
			return fmt.Errorf("invalid toc entry")
		}
	}
	return nil
}

// Validate 校验多栏单栏样式配置及内部子排版块合法性
// 返回: error 校验错误
func (col FlowColumn) Validate() error {
	return col.validateDepth(1)
}

// validateDepth 按嵌套层级校验单栏样式及内部子排版块合法性
// 入参: depth 子块所在嵌套深度
// 返回: error 校验错误
func (col FlowColumn) validateDepth(depth int) error {
	for _, v := range []float64{col.Width, col.BorderWidth, col.Padding} {
		if !finite(v) || v < 0 {
			return fmt.Errorf("invalid column metric")
		}
	}
	if col.Background != "" {
		if _, err := normalizeHeaderFooterColor(col.Background); err != nil {
			return fmt.Errorf("background: %w", err)
		}
	}
	if col.Gradient != nil {
		if err := col.Gradient.Validate(); err != nil {
			return fmt.Errorf("gradient: %w", err)
		}
	}
	if col.BorderColor != "" {
		if _, err := normalizeHeaderFooterColor(col.BorderColor); err != nil {
			return fmt.Errorf("borderColor: %w", err)
		}
	}
	for j, child := range col.Blocks {
		if err := child.validateDepth(depth); err != nil {
			return fmt.Errorf("block %d: %w", j, err)
		}
	}
	return nil
}

// validateDepth 按嵌套层级校验流式排版块合法性，禁止在多栏内嵌套分页、表格、目录或多栏
// 入参: depth 嵌套深度（0为顶层）
// 返回: error 校验错误
func (b FlowBlock) validateDepth(depth int) error {
	switch b.Type {
	case FlowBlockTitle, FlowBlockHeading, FlowBlockParagraph, FlowBlockList, FlowBlockCallout, FlowBlockCode, FlowBlockTOC, FlowBlockDivider, FlowBlockTable, FlowBlockImage, FlowBlockSVG, FlowBlockColumns, FlowBlockSpacer, FlowBlockPageBreak, FlowBlockSectionBreak:
	default:
		return fmt.Errorf("unsupported block type %q", b.Type)
	}
	if depth > 0 && (b.Type == FlowBlockColumns || b.Type == FlowBlockTable || b.Type == FlowBlockPageBreak || b.Type == FlowBlockSectionBreak || b.Type == FlowBlockTOC) {
		return fmt.Errorf("block type %q is not allowed inside columns", b.Type)
	}
	if !structureXMLText(b.Text) {
		return fmt.Errorf("invalid block text")
	}
	for _, item := range b.Items {
		if !structureXMLText(item) {
			return fmt.Errorf("invalid list item text")
		}
	}
	if b.Level < 0 {
		return fmt.Errorf("invalid block level")
	}
	if b.ListStart < 0 {
		return fmt.Errorf("invalid list start")
	}
	switch b.ListStyle {
	case "", FlowListBullet, FlowListDash, FlowListDecimal, FlowListChinese, FlowListChineseParen:
	default:
		return fmt.Errorf("invalid list style %q", b.ListStyle)
	}
	for _, val := range []float64{b.FontSize, b.Indent, b.LineHeight, b.SpaceBefore, b.SpaceAfter, b.LineWidth, b.Height, b.ColumnGap} {
		if !finite(val) || val < 0 {
			return fmt.Errorf("invalid block metric")
		}
	}
	if b.Color != "" {
		if _, err := normalizeHeaderFooterColor(b.Color); err != nil {
			return err
		}
	}
	if b.Align != "" && !validFlowAlign(b.Align) {
		return fmt.Errorf("invalid block align %q", b.Align)
	}
	for _, run := range b.Runs {
		if err := run.Validate(); err != nil {
			return err
		}
	}
	for _, item := range b.RichItems {
		for _, run := range item {
			if err := run.Validate(); err != nil {
				return err
			}
		}
	}
	for i, node := range b.Nodes {
		if err := node.Validate(); err != nil {
			return fmt.Errorf("list node %d: %w", i, err)
		}
	}
	switch b.Type {
	case FlowBlockTable:
		if b.Table == nil {
			return fmt.Errorf("table block requires table specification")
		}
		return b.Table.Validate()
	case FlowBlockImage:
		if b.Image == nil {
			return fmt.Errorf("image block requires image specification")
		}
		return b.Image.Validate()
	case FlowBlockSVG:
		if b.SVG == nil {
			return fmt.Errorf("svg block requires svg specification")
		}
		return b.SVG.Validate()
	case FlowBlockCallout:
		if b.Callout != nil {
			return b.Callout.Validate()
		}
	case FlowBlockCode:
		if b.Code != nil {
			return b.Code.Validate()
		}
	case FlowBlockTOC:
		if b.TOC != nil {
			return b.TOC.Validate()
		}
	case FlowBlockSectionBreak:
		if b.Section != nil {
			return b.Section.Validate()
		}
	case FlowBlockColumns:
		if len(b.Columns) < 2 || len(b.Columns) > 4 {
			return fmt.Errorf("columns block requires 2 to 4 columns")
		}
		for i, col := range b.Columns {
			if err := col.validateDepth(depth + 1); err != nil {
				return fmt.Errorf("column %d: %w", i, err)
			}
		}
	}
	return nil
}
