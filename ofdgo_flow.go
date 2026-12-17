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
	// FlowBlockDivider 水平分隔线排版块
	FlowBlockDivider FlowBlockKind = "divider"
	// FlowBlockTable 自动分页表格排版块
	FlowBlockTable FlowBlockKind = "table"
	// FlowBlockSpacer 垂直留白排版块
	FlowBlockSpacer FlowBlockKind = "spacer"
	// FlowBlockPageBreak 强制换页排版块
	FlowBlockPageBreak FlowBlockKind = "pageBreak"
)

// 流式排版默认尺寸、字号与颜色常量
const (
	defaultFlowPageWidth       = 210.0
	defaultFlowPageHeight      = 297.0
	defaultFlowMargin          = 25.4
	defaultFlowFontSize        = 3.704
	defaultFlowTitleSize       = 7.761
	defaultFlowHeading1Size    = 5.644
	defaultFlowHeading2Size    = 4.939
	defaultFlowHeading3Size    = 4.233
	defaultFlowTextColor       = "0 0 0"
	defaultFlowDividerColor    = "180 186 194"
	defaultFlowDividerWidth    = 0.4
	defaultFlowTableHeaderBg   = "240 244 247"
	defaultFlowSpacerHeight    = 6.0
	defaultFlowMinTableRemainH = 22.0
)

// FlowBlockKind 定义流式文档排版块类型
type FlowBlockKind string

// FlowDocument 定义流式自动分页排版文档规范，全部长度单位均为毫米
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

// FlowBlock 定义单个流式排版块（标题、多级标题、段落、列表、分隔线、表格、留白或分页符）
type FlowBlock struct {
	Type        FlowBlockKind `json:"type"`
	Text        string        `json:"text,omitempty"`
	Items       []string      `json:"items,omitempty"`
	Ordered     bool          `json:"ordered,omitempty"`
	Level       int           `json:"level,omitempty"`
	Font        string        `json:"font,omitempty"`
	FontSize    float64       `json:"fontSize,omitempty"`
	Bold        bool          `json:"bold,omitempty"`
	Italic      bool          `json:"italic,omitempty"`
	Underline   bool          `json:"underline,omitempty"`
	Color       string        `json:"color,omitempty"`
	Align       string        `json:"align,omitempty"`
	Indent      float64       `json:"indent,omitempty"`
	LineHeight  float64       `json:"lineHeight,omitempty"`
	SpaceBefore float64       `json:"spaceBefore,omitempty"`
	SpaceAfter  float64       `json:"spaceAfter,omitempty"`
	LineWidth   float64       `json:"lineWidth,omitempty"`
	Height      float64       `json:"height,omitempty"`
	Columns     []string      `json:"columns,omitempty"`
	Rows        [][]string    `json:"rows,omitempty"`
	ColWidths   []float64     `json:"colWidths,omitempty"`
	HeaderBg    string        `json:"headerBg,omitempty"`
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

// Validate 校验单个流式排版块字段合法性
// 返回: error 校验错误
func (b FlowBlock) Validate() error {
	switch b.Type {
	case FlowBlockTitle, FlowBlockHeading, FlowBlockParagraph, FlowBlockList, FlowBlockDivider, FlowBlockTable, FlowBlockSpacer, FlowBlockPageBreak:
	default:
		return fmt.Errorf("unsupported block type %q", b.Type)
	}
	if b.Level < 0 {
		return fmt.Errorf("invalid block level")
	}
	for _, val := range []float64{b.FontSize, b.Indent, b.LineHeight, b.SpaceBefore, b.SpaceAfter, b.LineWidth, b.Height} {
		if !finite(val) || val < 0 {
			return fmt.Errorf("invalid block metric")
		}
	}
	for _, w := range b.ColWidths {
		if !finite(w) || w < 0 {
			return fmt.Errorf("invalid table column width")
		}
	}
	if b.Color != "" {
		if _, err := normalizeHeaderFooterColor(b.Color); err != nil {
			return err
		}
	}
	if b.HeaderBg != "" {
		if _, err := normalizeHeaderFooterColor(b.HeaderBg); err != nil {
			return err
		}
	}
	if b.Align != "" {
		switch strings.ToLower(strings.TrimSpace(b.Align)) {
		case "left", "center", "right", "justify", "distributed":
		default:
			return fmt.Errorf("invalid block align %q", b.Align)
		}
	}
	if b.Type == FlowBlockTable {
		cols := len(b.Columns)
		for _, row := range b.Rows {
			if len(row) > cols {
				cols = len(row)
			}
		}
		if cols == 0 {
			return fmt.Errorf("table block requires columns or rows")
		}
	}
	return nil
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
