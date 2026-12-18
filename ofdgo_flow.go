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
	// FlowBlockDivider 水平分隔线排版块
	FlowBlockDivider FlowBlockKind = "divider"
	// FlowBlockTable 自动分页表格排版块
	FlowBlockTable FlowBlockKind = "table"
	// FlowBlockImage 流式配图与图注排版块
	FlowBlockImage FlowBlockKind = "image"
	// FlowBlockColumns 并排多栏排版块
	FlowBlockColumns FlowBlockKind = "columns"
	// FlowBlockSpacer 垂直留白排版块
	FlowBlockSpacer FlowBlockKind = "spacer"
	// FlowBlockPageBreak 强制换页排版块
	FlowBlockPageBreak FlowBlockKind = "pageBreak"
)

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
	defaultFlowColumnGap          = 6.0
	defaultFlowImageCaptionGap    = 2.0
	defaultFlowSpacerHeight       = 6.0
	defaultFlowMinTableRemainH    = 22.0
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
	HeaderFooter *HeaderFooterRule `json:"headerFooter,omitempty"`
	Blocks       []FlowBlock       `json:"blocks"`
}

// FlowRun 定义段内局部富文本片段，未显式设置的样式自动继承所属排版块
type FlowRun struct {
	Text       string  `json:"text"`
	Font       string  `json:"font,omitempty"`
	FontSize   float64 `json:"fontSize,omitempty"`
	Color      string  `json:"color,omitempty"`
	Background string  `json:"background,omitempty"`
	Bold       *bool   `json:"bold,omitempty"`
	Italic     *bool   `json:"italic,omitempty"`
	Underline  *bool   `json:"underline,omitempty"`
	Strikeout  *bool   `json:"strikeout,omitempty"`
}

// FlowTableMerge 定义流式表格单元格合并区间（零基行列，含表头第0行）
type FlowTableMerge struct {
	Row     int `json:"row"`
	Col     int `json:"col"`
	RowSpan int `json:"rowSpan"`
	ColSpan int `json:"colSpan"`
}

// FlowTable 定义自动分页流式表格的数据、列宽、对齐、预设风格与合并规则
type FlowTable struct {
	Headers          []string         `json:"headers,omitempty"`
	RichHeaders      [][]FlowRun      `json:"richHeaders,omitempty"`
	Rows             [][]string       `json:"rows,omitempty"`
	RichRows         [][][]FlowRun    `json:"richRows,omitempty"`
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

// FlowCallout 定义带左侧强调色条与浅底纹的提示或引用框排版模型
type FlowCallout struct {
	Title       string    `json:"title,omitempty"`
	Text        string    `json:"text,omitempty"`
	Runs        []FlowRun `json:"runs,omitempty"`
	BorderColor string    `json:"borderColor,omitempty"`
	Background  string    `json:"background,omitempty"`
	AccentWidth float64   `json:"accentWidth,omitempty"`
	Padding     float64   `json:"padding,omitempty"`
}

// FlowColumn 定义并排多栏容器中的单栏宽度权重与子排版块序列
type FlowColumn struct {
	Width  float64     `json:"width,omitempty"`
	Blocks []FlowBlock `json:"blocks"`
}

// FlowBlock 定义单个流式排版块，支持文本混排、提示框、分隔线、续表、配图、多栏、留白与分页符
type FlowBlock struct {
	Type         FlowBlockKind `json:"type"`
	Text         string        `json:"text,omitempty"`
	Runs         []FlowRun     `json:"runs,omitempty"`
	Items        []string      `json:"items,omitempty"`
	RichItems    [][]FlowRun   `json:"richItems,omitempty"`
	Ordered      bool          `json:"ordered,omitempty"`
	ListStyle    FlowListStyle `json:"listStyle,omitempty"`
	ListStart    int           `json:"listStart,omitempty"`
	Level        int           `json:"level,omitempty"`
	Font         string        `json:"font,omitempty"`
	FontSize     float64       `json:"fontSize,omitempty"`
	Bold         bool          `json:"bold,omitempty"`
	Italic       bool          `json:"italic,omitempty"`
	Underline    bool          `json:"underline,omitempty"`
	Strikeout    bool          `json:"strikeout,omitempty"`
	Color        string        `json:"color,omitempty"`
	Align        string        `json:"align,omitempty"`
	Indent       float64       `json:"indent,omitempty"`
	LineHeight   float64       `json:"lineHeight,omitempty"`
	SpaceBefore  float64       `json:"spaceBefore,omitempty"`
	SpaceAfter   float64       `json:"spaceAfter,omitempty"`
	KeepWithNext *bool         `json:"keepWithNext,omitempty"`
	LineWidth    float64       `json:"lineWidth,omitempty"`
	Height       float64       `json:"height,omitempty"`
	Table        *FlowTable    `json:"table,omitempty"`
	Image        *FlowImage    `json:"image,omitempty"`
	Callout      *FlowCallout  `json:"callout,omitempty"`
	Columns      []FlowColumn  `json:"columns,omitempty"`
	ColumnGap    float64       `json:"columnGap,omitempty"`
}

// FlowResult 返回流式排版的起止页码、新增页数、创建对象标识及最终纵坐标
type FlowResult struct {
	StartPage  int      `json:"startPage"`
	EndPage    int      `json:"endPage"`
	AddedPages int      `json:"addedPages"`
	ObjectIDs  []string `json:"objectIDs"`
	CursorY    float64  `json:"cursorY"`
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

// Validate 校验单个段内富文本片段字段合法性
// 返回: error 校验错误
func (r FlowRun) Validate() error {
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
	return nil
}

// Validate 校验流式表格配置、列宽、对齐、预设风格与合并区间合法性
// 返回: error 校验错误
func (t FlowTable) Validate() error {
	cols := max(len(t.Headers), len(t.RichHeaders))
	for _, row := range t.Rows {
		if len(row) > cols {
			cols = len(row)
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
	for _, m := range t.Merges {
		if m.Row < 0 || m.Col < 0 || m.RowSpan < 1 || m.ColSpan < 1 || m.Row+m.RowSpan > totalRows || m.Col+m.ColSpan > cols {
			return fmt.Errorf("invalid table merge (%d,%d,%d,%d)", m.Row, m.Col, m.RowSpan, m.ColSpan)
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

// Validate 校验提示或引用框的颜色、内边距与混排片段合法性
// 返回: error 校验错误
func (c FlowCallout) Validate() error {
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
	for _, run := range c.Runs {
		if err := run.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// validateDepth 按嵌套层级校验流式排版块合法性，禁止在多栏内嵌套分页、表格或多栏
// 入参: depth 嵌套深度（0为顶层）
// 返回: error 校验错误
func (b FlowBlock) validateDepth(depth int) error {
	switch b.Type {
	case FlowBlockTitle, FlowBlockHeading, FlowBlockParagraph, FlowBlockList, FlowBlockCallout, FlowBlockDivider, FlowBlockTable, FlowBlockImage, FlowBlockColumns, FlowBlockSpacer, FlowBlockPageBreak:
	default:
		return fmt.Errorf("unsupported block type %q", b.Type)
	}
	if depth > 0 && (b.Type == FlowBlockColumns || b.Type == FlowBlockTable || b.Type == FlowBlockPageBreak) {
		return fmt.Errorf("block type %q is not allowed inside columns", b.Type)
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
	case FlowBlockCallout:
		if b.Callout != nil {
			return b.Callout.Validate()
		}
	case FlowBlockColumns:
		if len(b.Columns) < 2 || len(b.Columns) > 4 {
			return fmt.Errorf("columns block requires 2 to 4 columns")
		}
		for i, col := range b.Columns {
			if !finite(col.Width) || col.Width < 0 {
				return fmt.Errorf("invalid column %d width", i)
			}
			for j, child := range col.Blocks {
				if err := child.validateDepth(depth + 1); err != nil {
					return fmt.Errorf("column %d block %d: %w", i, j, err)
				}
			}
		}
	}
	return nil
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
