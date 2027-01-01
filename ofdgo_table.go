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
	"errors"
	"fmt"
	"slices"
	"strings"
)

// 表格边框线型常量
const (
	// TableBorderNone 无边框
	TableBorderNone TableBorderStyle = "none"
	// TableBorderSolid 实线边框
	TableBorderSolid TableBorderStyle = "solid"
	// TableBorderDashed 虚线边框
	TableBorderDashed TableBorderStyle = "dashed"
	// TableBorderDotted 点线边框
	TableBorderDotted TableBorderStyle = "dotted"
)

// 单元格垂直对齐方式常量
const (
	// TableVAlignTop 单元格顶部对齐
	TableVAlignTop TableVerticalAlign = "top"
	// TableVAlignMiddle 单元格垂直居中
	TableVAlignMiddle TableVerticalAlign = "middle"
	// TableVAlignBottom 单元格底部对齐
	TableVAlignBottom TableVerticalAlign = "bottom"
)

// 表格边框作用范围常量
const (
	// TableBorderScopeAll 全部框线
	TableBorderScopeAll TableBorderScope = "all"
	// TableBorderScopeOuter 外侧框线
	TableBorderScopeOuter TableBorderScope = "outer"
	// TableBorderScopeInner 内部框线
	TableBorderScopeInner TableBorderScope = "inner"
	// TableBorderScopeTop 上框线
	TableBorderScopeTop TableBorderScope = "top"
	// TableBorderScopeBottom 下框线
	TableBorderScopeBottom TableBorderScope = "bottom"
	// TableBorderScopeLeft 左框线
	TableBorderScopeLeft TableBorderScope = "left"
	// TableBorderScopeRight 右框线
	TableBorderScopeRight TableBorderScope = "right"
	// TableBorderScopeNone 清除框线
	TableBorderScopeNone TableBorderScope = "none"
	// TableBorderScopeThreeLine 公文三线表
	TableBorderScopeThreeLine TableBorderScope = "three-line"
)

// 表格快速样式预设常量
const (
	// TablePresetGrid 标准网格样式
	TablePresetGrid TablePreset = "grid"
	// TablePresetThreeLine 公文三线表样式
	TablePresetThreeLine TablePreset = "three-line"
	// TablePresetZebra 隔行斑马纹样式
	TablePresetZebra TablePreset = "zebra"
	// TablePresetPlain 无框极简样式
	TablePresetPlain TablePreset = "plain"
)

// 表格默认排版与配色参数常量
const (
	// defaultTableRowHeight 新建表格默认行高（毫米）
	defaultTableRowHeight = 8.0
	// defaultTableMinColWidth 表格最小允许列宽（毫米）
	defaultTableMinColWidth = 6.0
	// defaultTableMinRowHeight 表格最小允许行高（毫米）
	defaultTableMinRowHeight = 4.0
	// defaultTablePadV 单元格默认上下内边距（毫米）
	defaultTablePadV = 1.8
	// defaultTablePadH 单元格默认左右内边距（毫米）
	defaultTablePadH = 2.4
	// defaultTableBorderWidth 表格默认边框线宽（毫米）
	defaultTableBorderWidth = 0.352778
	// defaultTableBorderColor 表格默认边框RGB颜色
	defaultTableBorderColor = "139 154 162"
	// defaultTableHeaderFill 表格默认表头底纹RGB颜色
	defaultTableHeaderFill = "232 243 240"
	// defaultTableZebraFill 表格斑马纹奇数行底纹RGB颜色
	defaultTableZebraFill = "245 248 247"
	// defaultTableThreeColor 公文三线表默认线条RGB颜色
	defaultTableThreeColor = "38 50 56"
)

// ErrNotTable 表示对象不是可编辑的结构化表格
var ErrNotTable = errors.New("object is not an editable table")

// TableBorderStyle 表格边框线型
type TableBorderStyle string

// TableVerticalAlign 单元格垂直对齐方式
type TableVerticalAlign string

// TableBorderScope 表格边框作用范围
type TableBorderScope string

// TablePreset 表格快速样式预设
type TablePreset string

// TableBorder 单条边框样式，线宽单位为毫米
type TableBorder struct {
	Style TableBorderStyle `json:"style,omitempty"`
	Width float64          `json:"width,omitempty"`
	Color string           `json:"color,omitempty"`
}

// TableBorders 单元格四边边框覆写，nil表示沿用表格默认边框
type TableBorders struct {
	Top    *TableBorder `json:"top,omitempty"`
	Right  *TableBorder `json:"right,omitempty"`
	Bottom *TableBorder `json:"bottom,omitempty"`
	Left   *TableBorder `json:"left,omitempty"`
}

// TablePadding 单元格内边距，单位为毫米
type TablePadding struct {
	Top    float64 `json:"top,omitempty"`
	Right  float64 `json:"right,omitempty"`
	Bottom float64 `json:"bottom,omitempty"`
	Left   float64 `json:"left,omitempty"`
}

// TableStyle 表格默认样式
type TableStyle struct {
	Border  TableBorder        `json:"border,omitempty"`
	Padding TablePadding       `json:"padding,omitempty"`
	VAlign  TableVerticalAlign `json:"valign,omitempty"`
	Preset  TablePreset        `json:"preset,omitempty"`
}

// TableColumn 表格列定义，Width单位为毫米
type TableColumn struct {
	Width float64 `json:"width"`
}

// TableRow 表格行定义，Height为最小或固定行高（毫米）
type TableRow struct {
	Height     float64 `json:"height"`
	AutoHeight bool    `json:"autoHeight,omitempty"`
	Header     bool    `json:"header,omitempty"`
}

// TableCell 表格单元格模型，被合并覆盖的格子以Covered标记
type TableCell struct {
	RowSpan    int                `json:"rowSpan,omitempty"`
	ColSpan    int                `json:"colSpan,omitempty"`
	Covered    bool               `json:"covered,omitempty"`
	Background string             `json:"background,omitempty"`
	Borders    TableBorders       `json:"borders,omitempty"`
	Padding    *TablePadding      `json:"padding,omitempty"`
	VAlign     TableVerticalAlign `json:"valign,omitempty"`
	Content    RichText           `json:"content,omitempty"`
}

// TableCellRange 单元格矩形选区（零基闭区间）
type TableCellRange struct {
	StartRow int `json:"startRow"`
	StartCol int `json:"startCol"`
	EndRow   int `json:"endRow"`
	EndCol   int `json:"endCol"`
}

// TableBorderSides 选区各方位独立边框配置，nil表示保持该边不变
type TableBorderSides struct {
	Top    *TableBorder `json:"top,omitempty"`
	Right  *TableBorder `json:"right,omitempty"`
	Bottom *TableBorder `json:"bottom,omitempty"`
	Left   *TableBorder `json:"left,omitempty"`
	InnerH *TableBorder `json:"innerH,omitempty"`
	InnerV *TableBorder `json:"innerV,omitempty"`
}

// TableCellStyleUpdate 单元格批量样式更新项，非nil字段生效
type TableCellStyleUpdate struct {
	Background  *string             `json:"background,omitempty"`
	VAlign      *TableVerticalAlign `json:"valign,omitempty"`
	Padding     *TablePadding       `json:"padding,omitempty"`
	Border      *TableBorder        `json:"border,omitempty"`
	BorderScope TableBorderScope    `json:"borderScope,omitempty"`
	Borders     *TableBorderSides   `json:"borders,omitempty"`
}

// TablePlacement 跨页续表在单页中的落地位置及覆盖行范围
type TablePlacement struct {
	Page     int    `json:"page"`
	ID       string `json:"id"`
	StartRow int    `json:"startRow"`
	EndRow   int    `json:"endRow"`
	Frame    Box    `json:"frame"`
}

// TableCellLayout 主单元格排版后的精确几何（相对表格逻辑原点，单位毫米）
type TableCellLayout struct {
	Row           int     `json:"row"`
	Col           int     `json:"col"`
	RowSpan       int     `json:"rowSpan"`
	ColSpan       int     `json:"colSpan"`
	Box           Box     `json:"box"`
	ContentBox    Box     `json:"contentBox"`
	ContentHeight float64 `json:"contentHeight"`
}

// TableLayout 表格排版后的完整网格几何测量结果
type TableLayout struct {
	Width      float64           `json:"width"`
	Height     float64           `json:"height"`
	ColOffsets []float64         `json:"colOffsets"`
	ColWidths  []float64         `json:"colWidths"`
	RowOffsets []float64         `json:"rowOffsets"`
	RowHeights []float64         `json:"rowHeights"`
	Cells      []TableCellLayout `json:"cells"`
}

// Table 结构化表格模型，长度单位为毫米
type Table struct {
	Columns []TableColumn `json:"columns"`
	Rows    []TableRow    `json:"rows"`
	Cells   [][]TableCell `json:"cells"`
	Style   TableStyle    `json:"style,omitempty"`
}

// tableLayoutResult 保存表格排版后的标准图元、几何、边界与各主单元格字体锚点
type tableLayoutResult struct {
	layout  TableLayout
	objects []GraphicObject
	bounds  Box
	anchors [][]int
}

// tableMasterCoord 标识表格主单元格行列坐标
type tableMasterCoord struct {
	row int
	col int
}

// tableOwnerGrid 保存表格扁平网格到主单元格坐标的O(1)查询映射
type tableOwnerGrid struct {
	rows int
	cols int
	row  []int
	col  []int
}

// tableCellPass 保存单个主单元格的富文本排版结果与尺寸度量，供多页切片直接复用
type tableCellPass struct {
	row, col   int
	rs, cs     int
	pad        TablePadding
	spanW      float64
	innerW     float64
	rich       richLayout
	contentH   float64
	needH      float64
	valign     TableVerticalAlign
	background string
}

// tableMeasureCache 缓存整张表格的列宽、逐格富文本排版结果与两阶段求解行高
type tableMeasureCache struct {
	colOffsets []float64
	colWidths  []float64
	rowHeights []float64
	cells      [][]tableCellPass
	valid      [][]bool
}

// NewTable 创建带默认网格样式的空白表格
// 入参: rows 行数, cols 列数, width 总宽度（毫米）, format 单元格默认文字格式
// 返回: Table 初始化完成的表格模型
func NewTable(rows, cols int, width float64, format TextFormat) Table {
	if rows < 1 {
		rows = 1
	}
	if cols < 1 {
		cols = 1
	}
	if !finite(width) || width <= 0 {
		width = float64(cols) * 32
	}
	if format.Size <= 0 || !finite(format.Size) {
		format.Size = 3.704
	}
	if format.Color == "" {
		format.Color = "0 0 0"
	}
	colWidth := max(defaultTableMinColWidth, width/float64(cols))
	columns := make([]TableColumn, cols)
	for i := range columns {
		columns[i] = TableColumn{Width: colWidth}
	}
	tableRows := make([]TableRow, rows)
	cells := make([][]TableCell, rows)
	for r := range rows {
		tableRows[r] = TableRow{Height: defaultTableRowHeight, AutoHeight: true}
		cells[r] = make([]TableCell, cols)
		for c := range cols {
			cells[r][c] = newEmptyTableCell(format)
		}
	}
	return Table{
		Columns: columns,
		Rows:    tableRows,
		Cells:   cells,
		Style:   defaultTableStyle(),
	}
}

// defaultTableStyle 返回新建表格默认样式
// 返回: TableStyle 默认表格样式
func defaultTableStyle() TableStyle {
	return TableStyle{
		Border:  TableBorder{Style: TableBorderSolid, Width: defaultTableBorderWidth, Color: defaultTableBorderColor},
		Padding: TablePadding{Top: defaultTablePadV, Right: defaultTablePadH, Bottom: defaultTablePadV, Left: defaultTablePadH},
		VAlign:  TableVAlignMiddle,
		Preset:  TablePresetGrid,
	}
}

// newEmptyTableCell 创建含空文本锚点的标准单元格
// 入参: format 默认文字格式
// 返回: TableCell 初始化单元格
func newEmptyTableCell(format TextFormat) TableCell {
	return TableCell{
		RowSpan: 1,
		ColSpan: 1,
		Content: RichText{
			Runs:   []RichTextRun{{Text: "", Format: format}},
			Layout: TextLayout{Wrap: true, Align: "left"},
		},
	}
}

// cellSpan 返回单元格规范化的跨行和跨列数
// 入参: cell 目标单元格
// 返回: int 跨行数, int 跨列数
func cellSpan(cell TableCell) (int, int) {
	return max(1, cell.RowSpan), max(1, cell.ColSpan)
}

// cellDefaultFormat 返回单元格首片段格式作为新内容继承基线
// 入参: cell 目标单元格
// 返回: TextFormat 默认文字格式
func cellDefaultFormat(cell TableCell) TextFormat {
	if len(cell.Content.Runs) > 0 {
		return cell.Content.Runs[0].Format
	}
	return TextFormat{Size: 3.704, Color: "0 0 0"}
}

// cellDefaultLayout 返回单元格生效段落排版作为新单元格继承基线
// 入参: cell 目标单元格
// 返回: TextLayout 段落排版配置
func cellDefaultLayout(cell TableCell) TextLayout {
	layout := cell.Content.Layout
	if len(cell.Content.Paragraphs) > 0 {
		p := cell.Content.Paragraphs[0]
		if p.Align != "" {
			layout.Align = p.Align
		}
		if p.LineHeight != nil {
			layout.LineHeight = *p.LineHeight
		}
		if p.LetterSpacing != nil {
			layout.LetterSpacing = *p.LetterSpacing
		}
		if p.LeftIndent != nil {
			layout.LeftIndent = *p.LeftIndent
		}
		if p.RightIndent != nil {
			layout.RightIndent = *p.RightIndent
		}
		if p.FirstLineIndent != nil {
			layout.FirstLineIndent = *p.FirstLineIndent
		}
	}
	layout.Wrap = true
	if layout.Align == "" {
		layout.Align = "left"
	}
	return layout
}

// sanitizeTableText 清洗不兼容表格排版控制字符
// 入参: text 原始文本
// 返回: string 清洗后文本
func sanitizeTableText(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	return strings.ReplaceAll(text, "\t", " ")
}

// mergeTableBorder 合并非零边框覆盖字段
// 入参: base 基准边框, patch 覆盖增量
// 返回: TableBorder 合并后的边框
func mergeTableBorder(base, patch TableBorder) TableBorder {
	if patch.Style != "" {
		base.Style = patch.Style
	}
	if patch.Width > 0 {
		base.Width = patch.Width
	}
	if patch.Color != "" {
		base.Color = patch.Color
	}
	return base
}

// resolveVisibleTableBorder 为非清除边框补齐缺省线型、线宽和颜色
// 入参: b 合并后的边框样式
// 返回: TableBorder 完整可见边框样式
func resolveVisibleTableBorder(b TableBorder) TableBorder {
	if b.Style == "" || b.Style == TableBorderNone {
		b.Style = TableBorderSolid
	}
	if b.Width <= 0 {
		b.Width = defaultTableBorderWidth
	}
	if b.Color == "" {
		b.Color = defaultTableBorderColor
	}
	return b
}

// validTableVAlign 校验垂直对齐枚举值
// 入参: v 垂直对齐值
// 返回: bool 是否合法
func validTableVAlign(v TableVerticalAlign) bool {
	return v == "" || v == TableVAlignTop || v == TableVAlignMiddle || v == TableVAlignBottom
}

// validTableBorderScope 校验边框作用范围枚举值
// 入参: s 边框作用范围
// 返回: bool 是否合法
func validTableBorderScope(s TableBorderScope) bool {
	switch s {
	case "", TableBorderScopeAll, TableBorderScopeOuter, TableBorderScopeInner, TableBorderScopeTop, TableBorderScopeBottom, TableBorderScopeLeft, TableBorderScopeRight, TableBorderScopeNone, TableBorderScopeThreeLine:
		return true
	default:
		return false
	}
}

// validateTableColor 校验表格RGB颜色三元组
// 入参: value RGB颜色字符串
// 返回: error 校验失败原因
func validateTableColor(value string) error {
	if err := validateRGBAColor(value); err != nil {
		return fmt.Errorf("table %w", err)
	}
	return nil
}

// validateTableBorder 校验单条边框样式及数值范围
// 入参: b 边框配置
// 返回: error 校验失败原因
func validateTableBorder(b TableBorder) error {
	switch b.Style {
	case "", TableBorderNone, TableBorderSolid, TableBorderDashed, TableBorderDotted:
	default:
		return fmt.Errorf("invalid table border style %q", b.Style)
	}
	if !finite(b.Width) || b.Width < 0 {
		return fmt.Errorf("invalid table border width")
	}
	if b.Color != "" {
		if err := validateTableColor(b.Color); err != nil {
			return err
		}
	}
	return nil
}

// validateTablePadding 校验单元格四边内边距
// 入参: p 内边距配置
// 返回: error 校验失败原因
func validateTablePadding(p TablePadding) error {
	if !finite(p.Top) || !finite(p.Right) || !finite(p.Bottom) || !finite(p.Left) || p.Top < 0 || p.Right < 0 || p.Bottom < 0 || p.Left < 0 {
		return fmt.Errorf("invalid table padding")
	}
	return nil
}

// validateTableStyle 校验表格默认样式
// 入参: s 表格样式配置
// 返回: error 校验失败原因
func validateTableStyle(s TableStyle) error {
	if err := validateTableBorder(s.Border); err != nil {
		return err
	}
	if err := validateTablePadding(s.Padding); err != nil {
		return err
	}
	if !validTableVAlign(s.VAlign) {
		return fmt.Errorf("invalid table vertical alignment %q", s.VAlign)
	}
	switch s.Preset {
	case "", TablePresetGrid, TablePresetThreeLine, TablePresetZebra, TablePresetPlain:
		return nil
	default:
		return fmt.Errorf("invalid table preset %q", s.Preset)
	}
}

// validateTableCell 校验单个主单元格样式与富文本内容
// 入参: c 主单元格模型
// 返回: error 校验失败原因
func validateTableCell(c TableCell) error {
	if c.RowSpan < 0 || c.ColSpan < 0 {
		return fmt.Errorf("negative cell span")
	}
	if c.Background != "" {
		if err := validateTableColor(c.Background); err != nil {
			return err
		}
	}
	for _, b := range []*TableBorder{c.Borders.Top, c.Borders.Right, c.Borders.Bottom, c.Borders.Left} {
		if b != nil {
			if err := validateTableBorder(*b); err != nil {
				return err
			}
		}
	}
	if c.Padding != nil {
		if err := validateTablePadding(*c.Padding); err != nil {
			return err
		}
	}
	if !validTableVAlign(c.VAlign) {
		return fmt.Errorf("invalid cell vertical alignment %q", c.VAlign)
	}
	return c.Content.Validate()
}

// tableGridValid 校验表格行列维度与单元格二维网格尺寸一致
// 入参: t 表格模型
// 返回: bool 网格维度是否有效
func tableGridValid(t Table) bool {
	rows, cols := len(t.Rows), len(t.Columns)
	if rows == 0 || cols == 0 || len(t.Cells) != rows {
		return false
	}
	for r := range rows {
		if len(t.Cells[r]) != cols {
			return false
		}
	}
	return true
}

// tableMasterCoords 按行优先顺序返回所有主单元格坐标
// 入参: t 表格模型
// 返回: []tableMasterCoord 主单元格坐标列表
func tableMasterCoords(t Table) []tableMasterCoord {
	if !tableGridValid(t) {
		return nil
	}
	coords := make([]tableMasterCoord, 0, len(t.Rows)*len(t.Columns))
	for r := range t.Rows {
		for c := range t.Columns {
			if !t.Cells[r][c].Covered {
				coords = append(coords, tableMasterCoord{row: r, col: c})
			}
		}
	}
	return coords
}

// buildTableOwnerGrid 构建O(R*C)扁平主单元格坐标映射，用于消除重复回溯扫描
// 入参: t 表格模型
// 返回: tableOwnerGrid 扁平主格映射
func buildTableOwnerGrid(t Table) tableOwnerGrid {
	if !tableGridValid(t) {
		return tableOwnerGrid{}
	}
	rows, cols := len(t.Rows), len(t.Columns)
	ownerRow := make([]int, rows*cols)
	ownerCol := make([]int, rows*cols)
	for i := range ownerRow {
		ownerRow[i] = -1
	}
	for r := range rows {
		for c := range cols {
			cell := t.Cells[r][c]
			if cell.Covered {
				continue
			}
			rs, cs := cellSpan(cell)
			for dr := range rs {
				if r+dr >= rows {
					break
				}
				base := (r + dr) * cols
				for dc := range cs {
					if c+dc >= cols {
						break
					}
					ownerRow[base+c+dc], ownerCol[base+c+dc] = r, c
				}
			}
		}
	}
	return tableOwnerGrid{rows: rows, cols: cols, row: ownerRow, col: ownerCol}
}

// tableSliceRows 提取闭区间行构成独立子表，按需前置表头行并保持跨页合并格列跨度、覆盖拓扑与截断高度
// 入参: t 完整表格, headerRows 表头行索引列表, startRow 起始行, endRow 结束行, rowHeights 整表测量行高，可选
// 返回: Table 独立分页子表
func tableSliceRows(t Table, headerRows []int, startRow, endRow int, rowHeights []float64) Table {
	out, _ := tableSliceRowsWithOwners(t, buildTableOwnerGrid(t), headerRows, startRow, endRow, rowHeights)
	return out
}

// tableSliceRowsWithOwners 复用已有单元格归属网格提取分页子表并返回每行对应的源表行号
// 入参: t 完整表格, owners 单元格归属网格, headerRows 表头行索引列表, startRow 起始行, endRow 结束行, rowHeights 整表测量行高，可选
// 返回: Table 独立分页子表, []int 各子表行对应的源表行号
func tableSliceRowsWithOwners(t Table, owners tableOwnerGrid, headerRows []int, startRow, endRow int, rowHeights []float64) (Table, []int) {
	selected := make([]int, 0, len(headerRows)+endRow-startRow+1)
	for _, hr := range headerRows {
		if hr < startRow {
			selected = append(selected, hr)
		}
	}
	for r := startRow; r <= endRow; r++ {
		selected = append(selected, r)
	}
	cols := len(t.Columns)
	out := Table{
		Columns: slices.Clone(t.Columns),
		Rows:    make([]TableRow, len(selected)),
		Cells:   make([][]TableCell, len(selected)),
		Style:   t.Style,
	}
	indexOf := make(map[int]int, len(selected))
	for i, srcRow := range selected {
		indexOf[srcRow] = i
		out.Rows[i] = t.Rows[srcRow]
		out.Cells[i] = make([]TableCell, cols)
	}
	hasHeights := len(rowHeights) == len(t.Rows)
	for i, srcRow := range selected {
		for c := range cols {
			if out.Cells[i][c].Covered {
				continue
			}
			src := t.Cells[srcRow][c]
			if !src.Covered {
				cell := cloneTableCell(src)
				rs, cs := cellSpan(cell)
				span := 1
				for dr := 1; dr < rs; dr++ {
					if idx, ok := indexOf[srcRow+dr]; ok && idx == i+span {
						span++
					} else {
						break
					}
				}
				if span < rs && hasHeights {
					for dr := range span {
						if out.Rows[i+dr].AutoHeight {
							out.Rows[i+dr].Height = rowHeights[srcRow+dr]
							out.Rows[i+dr].AutoHeight = false
						}
					}
				}
				cell.RowSpan, cell.ColSpan = span, cs
				out.Cells[i][c] = cell
				for dr := range span {
					for dc := range cs {
						if dr == 0 && dc == 0 {
							continue
						}
						if i+dr < len(selected) && c+dc < cols {
							out.Cells[i+dr][c+dc] = TableCell{Covered: true}
						}
					}
				}
				continue
			}
			or, oc, ok := owners.at(srcRow, c)
			if !ok {
				continue
			}
			ref := t.Cells[or][oc]
			origRS, origCS := cellSpan(ref)
			remRS := 1
			for dr := 1; srcRow+dr <= or+origRS-1; dr++ {
				if idx, exists := indexOf[srcRow+dr]; exists && idx == i+remRS {
					remRS++
				} else {
					break
				}
			}
			if remRS < origRS && hasHeights {
				for dr := range remRS {
					if out.Rows[i+dr].AutoHeight {
						out.Rows[i+dr].Height = rowHeights[srcRow+dr]
						out.Rows[i+dr].AutoHeight = false
					}
				}
			}
			spanCols := origCS
			if c != oc || c+spanCols > cols {
				spanCols = 1
			}
			cell := newEmptyTableCell(cellDefaultFormat(ref))
			cell.RowSpan = remRS
			cell.ColSpan = spanCols
			cell.Background = ref.Background
			cell.VAlign = ref.VAlign
			cell.Padding = cloneTablePadding(ref.Padding)
			cell.Borders = cloneTableBorders(ref.Borders)
			out.Cells[i][c] = cell
			for dr := range remRS {
				for dc := range spanCols {
					if dr == 0 && dc == 0 {
						continue
					}
					if i+dr < len(selected) && c+dc < cols {
						out.Cells[i+dr][c+dc] = TableCell{Covered: true}
					}
				}
			}
		}
	}
	return out, selected
}

// cloneTableRichText 零反射深拷贝单元格富文本模型
// 入参: rt 源富文本
// 返回: RichText 独立副本
func cloneTableRichText(rt RichText) RichText {
	out := RichText{
		AutoWidth: rt.AutoWidth,
		Runs:      slices.Clone(rt.Runs),
		Layout:    rt.Layout,
	}
	if rt.Paragraphs != nil {
		out.Paragraphs = make([]RichTextParagraph, len(rt.Paragraphs))
		for i, p := range rt.Paragraphs {
			out.Paragraphs[i] = RichTextParagraph{
				Align:           p.Align,
				LineHeight:      cloneFloat64Ptr(p.LineHeight),
				LetterSpacing:   cloneFloat64Ptr(p.LetterSpacing),
				LeftIndent:      cloneFloat64Ptr(p.LeftIndent),
				RightIndent:     cloneFloat64Ptr(p.RightIndent),
				FirstLineIndent: cloneFloat64Ptr(p.FirstLineIndent),
			}
		}
	}
	return out
}

// cloneTableBorder 零反射拷贝单条边框指针
// 入参: b 源边框指针
// 返回: *TableBorder 独立副本
func cloneTableBorder(b *TableBorder) *TableBorder {
	if b == nil {
		return nil
	}
	copied := *b
	return &copied
}

// cloneTableBorders 零反射拷贝单元格四边边框覆写
// 入参: b 源边框集合
// 返回: TableBorders 独立副本
func cloneTableBorders(b TableBorders) TableBorders {
	return TableBorders{
		Top:    cloneTableBorder(b.Top),
		Right:  cloneTableBorder(b.Right),
		Bottom: cloneTableBorder(b.Bottom),
		Left:   cloneTableBorder(b.Left),
	}
}

// cloneTablePadding 零反射拷贝单元格内边距指针
// 入参: p 源内边距指针
// 返回: *TablePadding 独立副本
func cloneTablePadding(p *TablePadding) *TablePadding {
	if p == nil {
		return nil
	}
	copied := *p
	return &copied
}

// cloneTableCell 零反射深拷贝单个表格单元格
// 入参: c 源单元格
// 返回: TableCell 独立副本
func cloneTableCell(c TableCell) TableCell {
	return TableCell{
		RowSpan:    c.RowSpan,
		ColSpan:    c.ColSpan,
		Covered:    c.Covered,
		Background: c.Background,
		Borders:    cloneTableBorders(c.Borders),
		Padding:    cloneTablePadding(c.Padding),
		VAlign:     c.VAlign,
		Content:    cloneTableRichText(c.Content),
	}
}

// explicitSharedBorder 裁决相邻两侧显式覆写边框，双方均未覆写时返回nil沿用表格默认边框
// 入参: a 首侧显式边框, hasA 首侧存在标记, b 次侧显式边框, hasB 次侧存在标记
// 返回: *TableBorder 裁决后的显式边框副本
func explicitSharedBorder(a *TableBorder, hasA bool, b *TableBorder, hasB bool) *TableBorder {
	if a == nil && b == nil {
		return nil
	}
	if a != nil && b == nil {
		return cloneTableBorder(a)
	}
	if b != nil && a == nil {
		return cloneTableBorder(b)
	}
	picked := pickSharedBorder(*a, true, hasA, *b, true, hasB)
	return &picked
}

// applyTableCellClip 为固定行高溢出图元附加单元格内框裁剪区
// 入参: obj 待裁剪图元指针, clipBox 裁剪矩形（W或H<=0时使用零面积路径裁剪）
func applyTableCellClip(obj *GraphicObject, clipBox Box) {
	var rawBoundary string
	switch obj.Type {
	case "TextObject":
		if obj.TextObject == nil {
			return
		}
		rawBoundary = obj.TextObject.Boundary
	case "PathObject":
		if obj.PathObject == nil {
			return
		}
		rawBoundary = obj.PathObject.Boundary
	default:
		return
	}
	objBox, err := ParseBox(rawBoundary)
	if err != nil {
		return
	}
	local := Box{X: clipBox.X - objBox.X, Y: clipBox.Y - objBox.Y, W: clipBox.W, H: clipBox.H}
	bound := local
	abbr := fmt.Sprintf("M 0 0 L %s 0 L %s %s L 0 %s C", ofdNumber(local.W), ofdNumber(local.W), ofdNumber(local.H), ofdNumber(local.H))
	if local.W <= 0 || local.H <= 0 {
		bound = Box{X: local.X, Y: local.Y, W: max(local.W, 1e-3), H: max(local.H, 1e-3)}
		abbr = "M 0 0 L 0 0 C"
	}
	clip := &Clips{
		Clip: []Clip{{
			Area: []ClipArea{{
				Path: []PathObject{{
					Boundary:        editorBoxString(bound),
					AbbreviatedData: abbr,
				}},
			}},
		}},
	}
	if obj.TextObject != nil {
		obj.TextObject.Clips = clip
	} else if obj.PathObject != nil {
		obj.PathObject.Clips = clip
	}
}

// buildTableBorderObjects 按共享边去重裁决并合并共线线段生成标准OFD边框路径
// 入参: table 表格模型, colOffsets 列累积偏移坐标, rowOffsets 行累积偏移坐标
// 返回: []GraphicObject 边框路径图元列表, Box 边框整体外接矩形
func buildTableBorderObjects(table Table, colOffsets, rowOffsets []float64) ([]GraphicObject, Box) {
	rows, cols := len(table.Rows), len(table.Columns)
	owners := buildTableOwnerGrid(table)
	hEdges := make([]TableBorder, (rows+1)*cols)
	vStride := cols + 1
	vEdges := make([]TableBorder, rows*vStride)
	def := table.effectiveDefaultBorder()
	resolve := func(explicit *TableBorder) (TableBorder, bool) {
		if explicit != nil {
			b := *explicit
			if b.Style == "" {
				b.Style = TableBorderSolid
			}
			if b.Style != TableBorderNone {
				if b.Width <= 0 {
					b.Width = def.Width
				}
				if b.Width <= 0 {
					b.Width = defaultTableBorderWidth
				}
				if b.Color == "" {
					b.Color = def.Color
				}
				if b.Color == "" {
					b.Color = defaultTableBorderColor
				}
			}
			return b, true
		}
		return def, false
	}
	for r := range rows + 1 {
		rowBase := r * cols
		for c := range cols {
			if r > 0 && r < rows {
				or1, oc1, ok1 := owners.at(r-1, c)
				or2, oc2, ok2 := owners.at(r, c)
				if ok1 && ok2 && or1 == or2 && oc1 == oc2 {
					continue
				}
			}
			var topB, botB TableBorder
			var topExp, botExp, hasTop, hasBot bool
			if r > 0 {
				if or, oc, ok := owners.at(r-1, c); ok {
					topB, topExp = resolve(table.Cells[or][oc].Borders.Bottom)
					hasTop = true
				}
			}
			if r < rows {
				if or, oc, ok := owners.at(r, c); ok {
					botB, botExp = resolve(table.Cells[or][oc].Borders.Top)
					hasBot = true
				}
			}
			hEdges[rowBase+c] = pickSharedBorder(topB, topExp, hasTop, botB, botExp, hasBot)
		}
	}
	for r := range rows {
		rowBase := r * vStride
		for c := range cols + 1 {
			if c > 0 && c < cols {
				or1, oc1, ok1 := owners.at(r, c-1)
				or2, oc2, ok2 := owners.at(r, c)
				if ok1 && ok2 && or1 == or2 && oc1 == oc2 {
					continue
				}
			}
			var leftB, rightB TableBorder
			var leftExp, rightExp, hasLeft, hasRight bool
			if c > 0 {
				if or, oc, ok := owners.at(r, c-1); ok {
					leftB, leftExp = resolve(table.Cells[or][oc].Borders.Right)
					hasLeft = true
				}
			}
			if c < cols {
				if or, oc, ok := owners.at(r, c); ok {
					rightB, rightExp = resolve(table.Cells[or][oc].Borders.Left)
					hasRight = true
				}
			}
			vEdges[rowBase+c] = pickSharedBorder(leftB, leftExp, hasLeft, rightB, rightExp, hasRight)
		}
	}
	visibleBorder := func(b TableBorder) bool {
		return b.Style != "" && b.Style != TableBorderNone && b.Width > 0
	}
	var objects []GraphicObject
	var bounds Box
	hasBounds := false
	addLine := func(x1, y1, x2, y2 float64, b TableBorder) {
		if !visibleBorder(b) {
			return
		}
		half := b.Width / 2
		minX, maxX := min(x1, x2), max(x1, x2)
		minY, maxY := min(y1, y2), max(y1, y2)
		box := Box{X: minX - half, Y: minY - half, W: maxX - minX + b.Width, H: maxY - minY + b.Width}
		fill, stroke := false, true
		path := &PathObject{
			Boundary:        editorBoxString(box),
			Fill:            &fill,
			Stroke:          &stroke,
			LineWidth:       b.Width,
			LineWidthSet:    true,
			Cap:             "Butt",
			StrokeColor:     strokeColorFromString(b.Color),
			AbbreviatedData: fmt.Sprintf("M %s %s L %s %s", ofdNumber(x1-box.X), ofdNumber(y1-box.Y), ofdNumber(x2-box.X), ofdNumber(y2-box.Y)),
		}
		switch b.Style {
		case TableBorderDashed:
			path.DashPattern = fmt.Sprintf("%s %s", ofdNumber(max(0.8, b.Width*3.2)), ofdNumber(max(0.6, b.Width*2.2)))
			path.DashPatternSet = true
		case TableBorderDotted:
			path.DashPattern = fmt.Sprintf("%s %s", ofdNumber(max(0.35, b.Width)), ofdNumber(max(0.5, b.Width*1.8)))
			path.DashPatternSet = true
		}
		objects = append(objects, GraphicObject{Type: "PathObject", PathObject: path})
		if !hasBounds {
			bounds, hasBounds = box, true
		} else {
			bounds = richUnion(bounds, box)
		}
	}
	crossWidthV := func(r, c int) float64 {
		var w float64
		if r > 0 && visibleBorder(vEdges[(r-1)*vStride+c]) {
			w = max(w, vEdges[(r-1)*vStride+c].Width)
		}
		if r < rows && visibleBorder(vEdges[r*vStride+c]) {
			w = max(w, vEdges[r*vStride+c].Width)
		}
		return w / 2
	}
	for r := range rows + 1 {
		y := rowOffsets[r]
		rowBase := r * cols
		for c := 0; c < cols; {
			b := hEdges[rowBase+c]
			if !visibleBorder(b) {
				c++
				continue
			}
			end := c + 1
			for end < cols && hEdges[rowBase+end] == b {
				end++
			}
			x1 := colOffsets[c]
			if c == 0 || !visibleBorder(hEdges[rowBase+c-1]) {
				x1 -= crossWidthV(r, c)
			}
			x2 := colOffsets[end]
			if end == cols || !visibleBorder(hEdges[rowBase+end]) {
				x2 += crossWidthV(r, end)
			}
			addLine(x1, y, x2, y, b)
			c = end
		}
	}
	for c := range cols + 1 {
		x := colOffsets[c]
		for r := 0; r < rows; {
			b := vEdges[r*vStride+c]
			if !visibleBorder(b) {
				r++
				continue
			}
			end := r + 1
			for end < rows && vEdges[end*vStride+c] == b {
				end++
			}
			addLine(x, rowOffsets[r], x, rowOffsets[end], b)
			r = end
		}
	}
	return objects, bounds
}

// pickSharedBorder 裁决相邻单元格共享边的最终样式
// 入参: a 首侧边框, aExp 首侧是否显式设置, hasA 首侧是否存在, b 次侧边框, bExp 次侧是否显式设置, hasB 次侧是否存在
// 返回: TableBorder 胜出边框样式
func pickSharedBorder(a TableBorder, aExp, hasA bool, b TableBorder, bExp, hasB bool) TableBorder {
	if !hasA {
		return b
	}
	if !hasB {
		return a
	}
	if aExp && !bExp {
		return a
	}
	if bExp && !aExp {
		return b
	}
	if a.Style == TableBorderNone && b.Style != TableBorderNone {
		return b
	}
	if b.Style == TableBorderNone && a.Style != TableBorderNone {
		return a
	}
	if b.Width > a.Width+1e-6 {
		return b
	}
	if a.Width > b.Width+1e-6 {
		return a
	}
	if borderStyleRank(b.Style) > borderStyleRank(a.Style) {
		return b
	}
	return a
}

// borderStyleRank 返回边框线型冲突裁决权重
// 入参: style 边框线型
// 返回: int 裁决权重
func borderStyleRank(style TableBorderStyle) int {
	switch style {
	case TableBorderSolid:
		return 3
	case TableBorderDashed:
		return 2
	case TableBorderDotted:
		return 1
	default:
		return 0
	}
}

// solveTableRowHeights 按两阶段规则求解单行及跨行合并单元格的行高分布
// 入参: table 表格模型, masters 主单元格测算列表
// 返回: []float64 各行高度毫米
func solveTableRowHeights(table Table, masters []tableCellPass) []float64 {
	rows := len(table.Rows)
	rowHeights := make([]float64, rows)
	for r := range rows {
		rowHeights[r] = table.Rows[r].Height
	}
	for _, m := range masters {
		if m.rs == 1 && table.Rows[m.row].AutoHeight && m.needH > rowHeights[m.row] {
			rowHeights[m.row] = m.needH
		}
	}
	for _, m := range masters {
		if m.rs <= 1 {
			continue
		}
		var spanH float64
		target := -1
		for dr := range m.rs {
			spanH += rowHeights[m.row+dr]
			if table.Rows[m.row+dr].AutoHeight {
				target = m.row + dr
			}
		}
		if target >= 0 && m.needH > spanH {
			rowHeights[target] += m.needH - spanH
		}
	}
	return rowHeights
}

// solveTableRowHeightsFromGrid 基于二维缓存网格求解整表两阶段行高
// 入参: table 表格模型, cells 二维主格测算表, valid 主格有效标记表
// 返回: []float64 各行高度毫米
func solveTableRowHeightsFromGrid(table Table, cells [][]tableCellPass, valid [][]bool) []float64 {
	rows, cols := len(table.Rows), len(table.Columns)
	rowHeights := make([]float64, rows)
	for r := range rows {
		rowHeights[r] = table.Rows[r].Height
		if !table.Rows[r].AutoHeight {
			continue
		}
		for c := range cols {
			if valid[r][c] {
				m := cells[r][c]
				if m.rs == 1 && m.needH > rowHeights[r] {
					rowHeights[r] = m.needH
				}
			}
		}
	}
	for r := range rows {
		for c := range cols {
			if !valid[r][c] {
				continue
			}
			m := cells[r][c]
			if m.rs <= 1 {
				continue
			}
			var spanH float64
			target := -1
			for dr := range m.rs {
				spanH += rowHeights[r+dr]
				if table.Rows[r+dr].AutoHeight {
					target = r + dr
				}
			}
			if target >= 0 && m.needH > spanH {
				rowHeights[target] += m.needH - spanH
			}
		}
	}
	return rowHeights
}

// assembleTableFromMasters 基于已测算的主单元格列表执行行高求解、背景与去重边框拼装
// 入参: table 表格模型, colOffsets 列累积偏移, colWidths 列宽数组, masters 主单元格测算列表, cloneObjects 是否克隆缓存的富文本图元
// 返回: tableLayoutResult 排版几何与标准图元
func assembleTableFromMasters(table Table, colOffsets, colWidths []float64, masters []tableCellPass, cloneObjects bool) tableLayoutResult {
	rows, cols := len(table.Rows), len(table.Columns)
	rowHeights := solveTableRowHeights(table, masters)
	rowOffsets := make([]float64, rows+1)
	for r := range rows {
		rowOffsets[r+1] = rowOffsets[r] + rowHeights[r]
	}
	totalW, totalH := colOffsets[cols], rowOffsets[rows]
	var objects []GraphicObject
	for _, m := range masters {
		if m.background == "" {
			continue
		}
		box := Box{
			X: colOffsets[m.col],
			Y: rowOffsets[m.row],
			W: colOffsets[m.col+m.cs] - colOffsets[m.col],
			H: rowOffsets[m.row+m.rs] - rowOffsets[m.row],
		}
		objects = append(objects, richRectangle(box, m.background))
	}
	anchors := make([][]int, len(masters))
	cellLayouts := make([]TableCellLayout, len(masters))
	bounds := Box{X: 0, Y: 0, W: totalW, H: totalH}
	for i, m := range masters {
		cellBox := Box{
			X: colOffsets[m.col],
			Y: rowOffsets[m.row],
			W: colOffsets[m.col+m.cs] - colOffsets[m.col],
			H: rowOffsets[m.row+m.rs] - rowOffsets[m.row],
		}
		innerH := max(0, cellBox.H-m.pad.Top-m.pad.Bottom)
		contentBox := Box{X: cellBox.X + m.pad.Left, Y: cellBox.Y + m.pad.Top, W: m.innerW, H: innerH}
		cellLayouts[i] = TableCellLayout{
			Row:           m.row,
			Col:           m.col,
			RowSpan:       m.rs,
			ColSpan:       m.cs,
			Box:           cellBox,
			ContentBox:    contentBox,
			ContentHeight: m.contentH,
		}
		offsetY := m.pad.Top
		switch m.valign {
		case TableVAlignMiddle:
			if innerH > m.contentH {
				offsetY = m.pad.Top + (innerH-m.contentH)/2
			}
		case TableVAlignBottom:
			if innerH > m.contentH {
				offsetY = cellBox.H - m.pad.Bottom - m.contentH
			}
		}
		dx, dy := cellBox.X+m.pad.Left, cellBox.Y+offsetY
		fixedClip := true
		for dr := range m.rs {
			if table.Rows[m.row+dr].AutoHeight {
				fixedClip = false
				break
			}
		}
		needClip := fixedClip && (m.contentH > innerH+0.01 || m.rich.bounds.Y < -0.01 || m.rich.bounds.X < -0.01 || m.rich.bounds.X+m.rich.bounds.W > m.innerW+0.01)
		if needClip && (contentBox.W <= 0 || contentBox.H <= 0) {
			keep := make([]bool, len(m.rich.objects))
			for _, a := range m.rich.anchors {
				keep[a] = true
			}
			remap := make([]int, len(m.rich.objects))
			for idx, obj := range m.rich.objects {
				if !keep[idx] {
					continue
				}
				if cloneObjects {
					obj = copyEditorGraphicObject(obj)
				}
				placed := transformEditorMatrix(obj, TranslationMatrix(dx, dy))
				applyTableCellClip(&placed, Box{X: contentBox.X, Y: contentBox.Y})
				remap[idx] = len(objects)
				objects = append(objects, placed)
			}
			anchors[i] = make([]int, len(m.rich.anchors))
			for k, a := range m.rich.anchors {
				anchors[i][k] = remap[a]
			}
		} else {
			baseIdx := len(objects)
			anchors[i] = make([]int, len(m.rich.anchors))
			for k, a := range m.rich.anchors {
				anchors[i][k] = baseIdx + a
			}
			for _, obj := range m.rich.objects {
				if cloneObjects {
					obj = copyEditorGraphicObject(obj)
				}
				placed := transformEditorMatrix(obj, TranslationMatrix(dx, dy))
				if needClip {
					applyTableCellClip(&placed, contentBox)
				}
				objects = append(objects, placed)
			}
		}
		if !needClip {
			shifted := Box{X: m.rich.bounds.X + dx, Y: m.rich.bounds.Y + dy, W: m.rich.bounds.W, H: m.rich.bounds.H}
			bounds = richUnion(bounds, shifted)
		}
	}
	borderObjs, borderBounds := buildTableBorderObjects(table, colOffsets, rowOffsets)
	objects = append(objects, borderObjs...)
	if borderBounds.W > 0 && borderBounds.H > 0 {
		bounds = richUnion(bounds, borderBounds)
	}
	return tableLayoutResult{
		layout: TableLayout{
			Width:      totalW,
			Height:     totalH,
			ColOffsets: colOffsets[:cols],
			ColWidths:  colWidths,
			RowOffsets: rowOffsets[:rows],
			RowHeights: rowHeights,
			Cells:      cellLayouts,
		},
		objects: objects,
		bounds:  bounds,
		anchors: anchors,
	}
}

// Clone 返回表格模型的零反射独立深拷贝
// 返回: Table 独立副本
func (t Table) Clone() Table {
	out := Table{
		Columns: slices.Clone(t.Columns),
		Rows:    slices.Clone(t.Rows),
		Style:   t.Style,
	}
	if t.Cells != nil {
		out.Cells = make([][]TableCell, len(t.Cells))
		for r := range t.Cells {
			if t.Cells[r] == nil {
				continue
			}
			row := make([]TableCell, len(t.Cells[r]))
			for c := range t.Cells[r] {
				row[c] = cloneTableCell(t.Cells[r][c])
			}
			out.Cells[r] = row
		}
	}
	return out
}

// RowCount 返回表格行数
// 返回: int 行数
func (t Table) RowCount() int {
	return len(t.Rows)
}

// ColCount 返回表格列数
// 返回: int 列数
func (t Table) ColCount() int {
	return len(t.Columns)
}

// TotalWidth 返回表格所有列宽之和（毫米）
// 返回: float64 表格总宽
func (t Table) TotalWidth() float64 {
	var total float64
	for _, col := range t.Columns {
		total += col.Width
	}
	return total
}

// Validate 校验表格维度、尺寸、跨格拓扑、边框样式及单元格内容合法性
// 返回: error 校验失败原因
func (t Table) Validate() error {
	rows, cols := len(t.Rows), len(t.Columns)
	if rows == 0 || cols == 0 {
		return fmt.Errorf("table must have at least one row and one column")
	}
	if len(t.Cells) != rows {
		return fmt.Errorf("table cell row count %d does not match rows %d", len(t.Cells), rows)
	}
	for i, col := range t.Columns {
		if !finite(col.Width) || col.Width <= 0 {
			return fmt.Errorf("invalid table column %d width", i)
		}
	}
	for i, row := range t.Rows {
		if !finite(row.Height) || row.Height <= 0 {
			return fmt.Errorf("invalid table row %d height", i)
		}
	}
	if err := validateTableStyle(t.Style); err != nil {
		return err
	}
	covered := make([][]bool, rows)
	for r := range rows {
		if len(t.Cells[r]) != cols {
			return fmt.Errorf("table row %d cell count %d does not match columns %d", r, len(t.Cells[r]), cols)
		}
		covered[r] = make([]bool, cols)
	}
	for r := range rows {
		for c := range cols {
			cell := t.Cells[r][c]
			if cell.Covered {
				if !covered[r][c] {
					return fmt.Errorf("orphan covered table cell at (%d,%d)", r, c)
				}
				continue
			}
			if covered[r][c] {
				return fmt.Errorf("overlapping table cell at (%d,%d)", r, c)
			}
			rs, cs := cellSpan(cell)
			if r+rs > rows || c+cs > cols {
				return fmt.Errorf("table cell span at (%d,%d) exceeds grid", r, c)
			}
			for dr := range rs {
				for dc := range cs {
					if dr == 0 && dc == 0 {
						continue
					}
					if covered[r+dr][c+dc] || !t.Cells[r+dr][c+dc].Covered {
						return fmt.Errorf("invalid covered table cell at (%d,%d)", r+dr, c+dc)
					}
					covered[r+dr][c+dc] = true
				}
			}
			if err := validateTableCell(cell); err != nil {
				return fmt.Errorf("table cell (%d,%d): %w", r, c, err)
			}
		}
	}
	return nil
}

// Owner 查找任意网格位置所属的主单元格坐标
// 入参: row 行索引, col 列索引
// 返回: int 主格行索引, int 主格列索引, bool 是否有效
func (t Table) Owner(row, col int) (int, int, bool) {
	if row < 0 || row >= len(t.Rows) || col < 0 || col >= len(t.Columns) || len(t.Cells) != len(t.Rows) || len(t.Cells[row]) != len(t.Columns) {
		return 0, 0, false
	}
	if !t.Cells[row][col].Covered {
		return row, col, true
	}
	for r := row; r >= 0; r-- {
		for c := col; c >= 0; c-- {
			cell := t.Cells[r][c]
			if cell.Covered {
				continue
			}
			rs, cs := cellSpan(cell)
			if r+rs > row && c+cs > col {
				return r, c, true
			}
		}
	}
	return 0, 0, false
}

// ExpandRange 将矩形选区按跨格关系扩展为闭合合法选区
// 入参: r 原始选区
// 返回: TableCellRange 规范化闭合选区, error 越界或非法表格错误
func (t Table) ExpandRange(r TableCellRange) (TableCellRange, error) {
	rows, cols := len(t.Rows), len(t.Columns)
	if rows == 0 || cols == 0 {
		return TableCellRange{}, fmt.Errorf("empty table")
	}
	r1, r2 := min(r.StartRow, r.EndRow), max(r.StartRow, r.EndRow)
	c1, c2 := min(r.StartCol, r.EndCol), max(r.StartCol, r.EndCol)
	if r1 < 0 || r2 >= rows || c1 < 0 || c2 >= cols {
		return TableCellRange{}, fmt.Errorf("table cell range out of bounds")
	}
	owners := buildTableOwnerGrid(t)
	for {
		changed := false
		for rr := r1; rr <= r2; rr++ {
			for cc := c1; cc <= c2; cc++ {
				or, oc, ok := owners.at(rr, cc)
				if !ok {
					return TableCellRange{}, fmt.Errorf("invalid table cell at (%d,%d)", rr, cc)
				}
				rs, cs := cellSpan(t.Cells[or][oc])
				if or < r1 {
					r1, changed = or, true
				}
				if oc < c1 {
					c1, changed = oc, true
				}
				if or+rs-1 > r2 {
					r2, changed = or+rs-1, true
				}
				if oc+cs-1 > c2 {
					c2, changed = oc+cs-1, true
				}
			}
		}
		if !changed {
			break
		}
	}
	return TableCellRange{StartRow: r1, StartCol: c1, EndRow: r2, EndCol: c2}, nil
}

// SetCellText 设置指定单元格纯文本，format零值字段沿用原单元格首片段格式
// 入参: row 行索引, col 列索引, text 文本内容, format 可选文字格式
// 返回: error 越界或内容校验错误
func (t *Table) SetCellText(row, col int, text string, format TextFormat) error {
	or, oc, ok := t.Owner(row, col)
	if !ok {
		return fmt.Errorf("table cell (%d,%d) out of range", row, col)
	}
	cell := &t.Cells[or][oc]
	base := cellDefaultFormat(*cell)
	if format.Font != "" {
		base.Font = format.Font
	}
	if format.Size > 0 {
		base.Size = format.Size
	}
	if format.Color != "" {
		base.Color = format.Color
	}
	if format.Bold {
		base.Bold = true
	}
	if format.Italic {
		base.Italic = true
	}
	if format.Underline {
		base.Underline = true
	}
	if format.Strikeout {
		base.Strikeout = true
	}
	if format.Shadow {
		base.Shadow = true
	}
	if format.Background != "" {
		base.Background = format.Background
	}
	layout := cellDefaultLayout(*cell)
	value := RichText{Runs: []RichTextRun{{Text: sanitizeTableText(text), Format: base}}, Layout: layout}
	return t.SetCellRichText(or, oc, value)
}

// SetCellRichText 设置指定单元格富文本内容
// 入参: row 行索引, col 列索引, value 富文本
// 返回: error 越界或富文本校验错误
func (t *Table) SetCellRichText(row, col int, value RichText) error {
	or, oc, ok := t.Owner(row, col)
	if !ok {
		return fmt.Errorf("table cell (%d,%d) out of range", row, col)
	}
	value.AutoWidth = false
	value.Layout.Wrap = true
	value = normalizeRichText(value)
	if err := value.Validate(); err != nil {
		return err
	}
	t.Cells[or][oc].Content = value
	return nil
}

// MergeCells 合并闭合选区内的单元格，按行优先拼接非空文本并保留原选区右底外侧边框
// 入参: r 单元格选区
// 返回: error 选区非法错误
func (t *Table) MergeCells(r TableCellRange) error {
	norm, err := t.ExpandRange(r)
	if err != nil {
		return err
	}
	if norm.StartRow == norm.EndRow && norm.StartCol == norm.EndCol {
		return nil
	}
	var rightBorder, bottomBorder *TableBorder
	if norm.EndCol > norm.StartCol {
		if or, oc, ok := t.Owner(norm.StartRow, norm.EndCol); ok {
			rightBorder = cloneTableBorder(t.Cells[or][oc].Borders.Right)
		}
	}
	if norm.EndRow > norm.StartRow {
		if or, oc, ok := t.Owner(norm.EndRow, norm.StartCol); ok {
			bottomBorder = cloneTableBorder(t.Cells[or][oc].Borders.Bottom)
		}
	}
	master := &t.Cells[norm.StartRow][norm.StartCol]
	var extraRuns []RichTextRun
	hasText := strings.TrimSpace(master.Content.Text()) != ""
	for rr := norm.StartRow; rr <= norm.EndRow; rr++ {
		for cc := norm.StartCol; cc <= norm.EndCol; cc++ {
			if rr == norm.StartRow && cc == norm.StartCol {
				continue
			}
			c := t.Cells[rr][cc]
			if !c.Covered && strings.TrimSpace(c.Content.Text()) != "" {
				if hasText || len(extraRuns) > 0 {
					fmtRef := cellDefaultFormat(*master)
					if len(c.Content.Runs) > 0 {
						fmtRef = c.Content.Runs[0].Format
					}
					extraRuns = append(extraRuns, RichTextRun{Text: "\n", Format: fmtRef})
				}
				extraRuns = append(extraRuns, slices.Clone(c.Content.Runs)...)
			}
			t.Cells[rr][cc] = TableCell{Covered: true}
		}
	}
	if len(extraRuns) > 0 {
		if !hasText {
			master.Content.Runs = extraRuns
		} else {
			master.Content.Runs = append(master.Content.Runs, extraRuns...)
		}
		master.Content.Paragraphs = nil
		master.Content = normalizeRichText(master.Content)
	}
	if norm.EndCol > norm.StartCol {
		master.Borders.Right = rightBorder
	}
	if norm.EndRow > norm.StartRow {
		master.Borders.Bottom = bottomBorder
	}
	master.RowSpan = norm.EndRow - norm.StartRow + 1
	master.ColSpan = norm.EndCol - norm.StartCol + 1
	return nil
}

// SplitCell 拆分指定合并单元格，恢复子单元格并仅把外侧边赋给外边缘子格
// 入参: row 行索引, col 列索引
// 返回: error 坐标越界错误
func (t *Table) SplitCell(row, col int) error {
	or, oc, ok := t.Owner(row, col)
	if !ok {
		return fmt.Errorf("table cell (%d,%d) out of range", row, col)
	}
	master := &t.Cells[or][oc]
	rs, cs := cellSpan(*master)
	if rs == 1 && cs == 1 {
		return nil
	}
	baseFmt := cellDefaultFormat(*master)
	bg := master.Background
	valign := master.VAlign
	pad := master.Padding
	origBorders := master.Borders
	layout := cellDefaultLayout(*master)
	master.RowSpan, master.ColSpan = 1, 1
	if cs > 1 {
		master.Borders.Right = nil
	}
	if rs > 1 {
		master.Borders.Bottom = nil
	}
	for dr := range rs {
		for dc := range cs {
			if dr == 0 && dc == 0 {
				continue
			}
			cell := newEmptyTableCell(baseFmt)
			cell.Content.Layout = layout
			if !(t.Rows[or].Header && !t.Rows[or+dr].Header && bg == defaultTableHeaderFill) {
				cell.Background = bg
			}
			cell.VAlign = valign
			cell.Padding = cloneTablePadding(pad)
			if dr == 0 {
				cell.Borders.Top = cloneTableBorder(origBorders.Top)
			}
			if dr == rs-1 {
				cell.Borders.Bottom = cloneTableBorder(origBorders.Bottom)
			}
			if dc == 0 {
				cell.Borders.Left = cloneTableBorder(origBorders.Left)
			}
			if dc == cs-1 {
				cell.Borders.Right = cloneTableBorder(origBorders.Right)
			}
			t.Cells[or+dr][oc+dc] = cell
		}
	}
	if rs > 1 {
		switch t.Style.Preset {
		case TablePresetZebra:
			t.syncZebraRowFills()
		case TablePresetThreeLine:
			headerEnd := t.threeLineHeaderEnd()
			if headerEnd >= or && headerEnd < or+rs-1 {
				_, thin := t.threeLineBorders()
				for dc := range cs {
					t.Cells[headerEnd][oc+dc].Borders.Bottom = cloneTableBorder(&thin)
				}
			}
		}
	}
	return nil
}

// InsertRow 在指定位置插入新行，跨该插入边界的合并格自动增高并继承邻行样式与边框拓扑
// 入参: index 插入行位置（0至行数）, templateRow 参考样式行索引，小于0自动就近取样
// 返回: error 空表或位置越界错误
func (t *Table) InsertRow(index int, templateRow int) error {
	rows, cols := len(t.Rows), len(t.Columns)
	if rows == 0 || cols == 0 {
		return fmt.Errorf("empty table")
	}
	if index < 0 || index > rows {
		return fmt.Errorf("table row index %d out of range", index)
	}
	if templateRow < 0 || templateRow >= rows {
		templateRow = t.pickInsertTemplateRow(index)
	}
	var heavy, thin TableBorder
	isThreeLine := t.Style.Preset == TablePresetThreeLine
	if isThreeLine {
		heavy, thin = t.threeLineBorders()
	}
	owners := buildTableOwnerGrid(*t)
	rowDef := TableRow{Height: t.Rows[templateRow].Height, AutoHeight: t.Rows[templateRow].AutoHeight}
	newRow := make([]TableCell, cols)
	var expandOwners []tableMasterCoord
	type borderPatch struct {
		row, col int
		top      bool
		border   *TableBorder
	}
	var patches []borderPatch
	borderRow := index - 1
	if index == 0 {
		borderRow = 0
	} else if index < rows && t.Rows[index-1].Header && !t.Rows[index].Header {
		borderRow = index
	}
	for c := range cols {
		if index > 0 && index < rows && t.Cells[index][c].Covered {
			or, oc, ok := owners.at(index, c)
			if ok && or < index {
				if c == oc {
					expandOwners = append(expandOwners, tableMasterCoord{row: or, col: oc})
				}
				newRow[c] = TableCell{Covered: true}
				continue
			}
		}
		var ref TableCell
		refHeader := t.Rows[templateRow].Header
		if or, oc, ok := owners.at(templateRow, c); ok {
			ref = t.Cells[or][oc]
			if t.Rows[or].Header {
				refHeader = true
			}
		} else {
			ref = t.sampleCell(templateRow, c)
		}
		fmtRef := cellDefaultFormat(ref)
		if refHeader {
			fmtRef.Bold = false
		}
		cell := newEmptyTableCell(fmtRef)
		cell.Content.Layout = cellDefaultLayout(ref)
		cell.VAlign = ref.VAlign
		cell.Padding = cloneTablePadding(ref.Padding)
		if !refHeader {
			cell.Background = ref.Background
		}
		if !isThreeLine {
			cell.Borders.Left = t.sampleColumnSideBorder(owners, borderRow, c, false)
			cell.Borders.Right = t.sampleColumnSideBorder(owners, borderRow, c, true)
			innerH := t.sampleInsertRowInnerH(owners, index, c)
			switch index {
			case 0:
				if or, oc, ok := owners.at(0, c); ok {
					cell.Borders.Top = cloneTableBorder(t.Cells[or][oc].Borders.Top)
					if or == 0 && c == oc {
						patches = append(patches, borderPatch{row: or, col: oc, top: true, border: innerH})
					}
				}
				cell.Borders.Bottom = cloneTableBorder(innerH)
			case rows:
				if or, oc, ok := owners.at(rows-1, c); ok {
					cell.Borders.Bottom = cloneTableBorder(t.Cells[or][oc].Borders.Bottom)
					rs, _ := cellSpan(t.Cells[or][oc])
					if or+rs-1 == rows-1 && c == oc && (!t.Rows[rows-1].Header || rows == 1) {
						patches = append(patches, borderPatch{row: or, col: oc, top: false, border: innerH})
					}
				}
				cell.Borders.Top = cloneTableBorder(innerH)
			default:
				seamH, ok := t.sampleRowHorizontalBorder(owners, index-1, index, c)
				if !ok {
					seamH = innerH
				}
				cell.Borders.Top = cloneTableBorder(seamH)
				if t.Rows[index-1].Header && !t.Rows[index].Header {
					cell.Borders.Bottom = cloneTableBorder(innerH)
					if or, oc, ok := owners.at(index, c); ok && or == index && c == oc {
						patches = append(patches, borderPatch{row: or, col: oc, top: true, border: innerH})
					}
				} else {
					cell.Borders.Bottom = cloneTableBorder(seamH)
				}
			}
		}
		newRow[c] = cell
	}
	for _, p := range patches {
		if p.top {
			t.Cells[p.row][p.col].Borders.Top = cloneTableBorder(p.border)
		} else {
			t.Cells[p.row][p.col].Borders.Bottom = cloneTableBorder(p.border)
		}
	}
	for _, coord := range expandOwners {
		t.Cells[coord.row][coord.col].RowSpan = max(1, t.Cells[coord.row][coord.col].RowSpan) + 1
	}
	t.Rows = slices.Insert(t.Rows, index, rowDef)
	t.Cells = slices.Insert(t.Cells, index, newRow)
	if isThreeLine {
		t.syncThreeLineRowBorders(index, rows, heavy, thin)
	}
	if t.Style.Preset == TablePresetZebra {
		t.syncZebraRowFills()
	}
	return nil
}

// DeleteRows 删除指定闭区间行，禁止删空整表并妥善收口跨界合并格及预设边框底纹
// 入参: start 起始行, end 结束行
// 返回: error 越界或删空错误
func (t *Table) DeleteRows(start, end int) error {
	rows, cols := len(t.Rows), len(t.Columns)
	r1, r2 := min(start, end), max(start, end)
	if r1 < 0 || r2 >= rows {
		return fmt.Errorf("table row range out of bounds")
	}
	if r2-r1+1 >= rows {
		return fmt.Errorf("cannot delete all table rows")
	}
	var heavy, thin TableBorder
	isThreeLine := t.Style.Preset == TablePresetThreeLine
	if isThreeLine {
		heavy, thin = t.threeLineBorders()
	}
	for r := range rows {
		for c := range cols {
			cell := t.Cells[r][c]
			if cell.Covered {
				continue
			}
			rs, cs := cellSpan(cell)
			if rs == 1 {
				continue
			}
			endR := r + rs - 1
			if r < r1 && endR >= r1 {
				removed := min(endR, r2) - r1 + 1
				t.Cells[r][c].RowSpan = rs - removed
			} else if r >= r1 && r <= r2 && endR > r2 {
				moved := cell
				moved.RowSpan = endR - r2
				moved.ColSpan = cs
				t.Cells[r2+1][c] = moved
			}
		}
	}
	t.Rows = slices.Delete(t.Rows, r1, r2+1)
	t.Cells = slices.Delete(t.Cells, r1, r2+1)
	if isThreeLine {
		t.syncThreeLineAfterDelete(heavy, thin)
	}
	if t.Style.Preset == TablePresetZebra {
		t.syncZebraRowFills()
	}
	return nil
}

// InsertColumn 在指定位置插入新列，width<=0时按可压缩余量缩减既有列并继承邻列样式与边框拓扑
// 入参: index 插入列位置（0至列数）, width 新列宽度（毫米）
// 返回: error 空表或位置越界错误
func (t *Table) InsertColumn(index int, width float64) error {
	rows, cols := len(t.Rows), len(t.Columns)
	if rows == 0 || cols == 0 {
		return fmt.Errorf("empty table")
	}
	if index < 0 || index > cols {
		return fmt.Errorf("table column index %d out of range", index)
	}
	refCol := index - 1
	if refCol < 0 {
		refCol = 0
	}
	var heavy, thin TableBorder
	headerEnd := -1
	isThreeLine := t.Style.Preset == TablePresetThreeLine
	if isThreeLine {
		heavy, thin = t.threeLineBorders()
		headerEnd = t.threeLineHeaderEnd()
	}
	owners := buildTableOwnerGrid(*t)
	newCol := make([]TableCell, rows)
	var expandOwners []tableMasterCoord
	type colBorderPatch struct {
		row, col int
		left     bool
		border   *TableBorder
	}
	var patches []colBorderPatch
	none := TableBorder{Style: TableBorderNone}
	for r := range rows {
		if index > 0 && index < cols && t.Cells[r][index].Covered {
			or, oc, ok := owners.at(r, index)
			if ok && oc < index {
				if r == or {
					expandOwners = append(expandOwners, tableMasterCoord{row: or, col: oc})
				}
				newCol[r] = TableCell{Covered: true}
				continue
			}
		}
		ref, refRow := t.sampleColCell(owners, r, index, refCol)
		fmtRef := cellDefaultFormat(ref)
		fromHeader := refRow >= 0 && refRow < rows && t.Rows[refRow].Header && !t.Rows[r].Header
		if fromHeader {
			fmtRef.Bold = false
		}
		cell := newEmptyTableCell(fmtRef)
		cell.Content.Layout = cellDefaultLayout(ref)
		cell.VAlign = ref.VAlign
		if !fromHeader {
			cell.Background = ref.Background
		}
		cell.Padding = cloneTablePadding(ref.Padding)
		if isThreeLine {
			cell.Borders.Left = cloneTableBorder(&none)
			cell.Borders.Right = cloneTableBorder(&none)
			if r == 0 {
				cell.Borders.Top = cloneTableBorder(&heavy)
			} else {
				cell.Borders.Top = cloneTableBorder(&none)
			}
			if r == rows-1 {
				cell.Borders.Bottom = cloneTableBorder(&heavy)
			} else if r == headerEnd {
				cell.Borders.Bottom = cloneTableBorder(&thin)
			} else {
				cell.Borders.Bottom = cloneTableBorder(&none)
			}
		} else {
			cell.Borders.Top = t.sampleRowEdgeBorder(owners, r, refCol, false)
			cell.Borders.Bottom = t.sampleRowEdgeBorder(owners, r, refCol, true)
			innerV := t.sampleInsertColInnerV(owners, r, index)
			switch index {
			case 0:
				if or, oc, ok := owners.at(r, 0); ok {
					cell.Borders.Left = cloneTableBorder(t.Cells[or][oc].Borders.Left)
					if oc == 0 && r == or {
						patches = append(patches, colBorderPatch{row: or, col: oc, left: true, border: innerV})
					}
				}
				cell.Borders.Right = cloneTableBorder(innerV)
			case cols:
				if or, oc, ok := owners.at(r, cols-1); ok {
					cell.Borders.Right = cloneTableBorder(t.Cells[or][oc].Borders.Right)
					_, cs := cellSpan(t.Cells[or][oc])
					if oc+cs-1 == cols-1 && r == or {
						patches = append(patches, colBorderPatch{row: or, col: oc, left: false, border: innerV})
					}
				}
				cell.Borders.Left = cloneTableBorder(innerV)
			default:
				cell.Borders.Left = cloneTableBorder(innerV)
				cell.Borders.Right = cloneTableBorder(innerV)
			}
		}
		newCol[r] = cell
	}
	for _, p := range patches {
		if p.left {
			t.Cells[p.row][p.col].Borders.Left = cloneTableBorder(p.border)
		} else {
			t.Cells[p.row][p.col].Borders.Right = cloneTableBorder(p.border)
		}
	}
	if !finite(width) || width <= 0 {
		total := t.TotalWidth()
		width = max(defaultTableMinColWidth, total/float64(cols+1))
		var slack float64
		for i := range t.Columns {
			if excess := t.Columns[i].Width - defaultTableMinColWidth; excess > 0 {
				slack += excess
			}
		}
		if slack >= width {
			for i := range t.Columns {
				if excess := t.Columns[i].Width - defaultTableMinColWidth; excess > 0 {
					t.Columns[i].Width -= width * (excess / slack)
				}
			}
		}
	} else {
		width = max(defaultTableMinColWidth, width)
	}
	for _, coord := range expandOwners {
		t.Cells[coord.row][coord.col].ColSpan = max(1, t.Cells[coord.row][coord.col].ColSpan) + 1
	}
	for r := range rows {
		t.Cells[r] = slices.Insert(t.Cells[r], index, newCol[r])
	}
	t.Columns = slices.Insert(t.Columns, index, TableColumn{Width: width})
	if t.Style.Preset == TablePresetZebra {
		t.syncZebraRowFills()
	}
	return nil
}

// DeleteColumns 删除指定闭区间列，禁止删空整表并妥善收口跨界合并格
// 入参: start 起始列, end 结束列
// 返回: error 越界或删空错误
func (t *Table) DeleteColumns(start, end int) error {
	rows, cols := len(t.Rows), len(t.Columns)
	c1, c2 := min(start, end), max(start, end)
	if c1 < 0 || c2 >= cols {
		return fmt.Errorf("table column range out of bounds")
	}
	if c2-c1+1 >= cols {
		return fmt.Errorf("cannot delete all table columns")
	}
	for r := range rows {
		for c := range cols {
			cell := t.Cells[r][c]
			if cell.Covered {
				continue
			}
			rs, cs := cellSpan(cell)
			if cs == 1 {
				continue
			}
			endC := c + cs - 1
			if c < c1 && endC >= c1 {
				removed := min(endC, c2) - c1 + 1
				t.Cells[r][c].ColSpan = cs - removed
			} else if c >= c1 && c <= c2 && endC > c2 {
				moved := cell
				moved.RowSpan = rs
				moved.ColSpan = endC - c2
				t.Cells[r][c2+1] = moved
			}
		}
	}
	t.Columns = slices.Delete(t.Columns, c1, c2+1)
	for r := range rows {
		t.Cells[r] = slices.Delete(t.Cells[r], c1, c2+1)
	}
	return nil
}

// ResizeColumn 调整单列宽度，keepTotalWidth为true且存在右侧邻列时同步补偿邻列宽度
// 入参: col 列索引, width 目标宽度（毫米）, keepTotalWidth 是否锁定表格总宽
// 返回: error 索引或尺寸错误
func (t *Table) ResizeColumn(col int, width float64, keepTotalWidth bool) error {
	if col < 0 || col >= len(t.Columns) || !finite(width) || width < defaultTableMinColWidth {
		return fmt.Errorf("invalid table column resize")
	}
	if keepTotalWidth && col+1 < len(t.Columns) {
		pair := t.Columns[col].Width + t.Columns[col+1].Width
		next := pair - width
		if next < defaultTableMinColWidth {
			width = pair - defaultTableMinColWidth
			next = defaultTableMinColWidth
		}
		if width < defaultTableMinColWidth {
			return fmt.Errorf("column width exceeds neighbor capacity")
		}
		t.Columns[col].Width = width
		t.Columns[col+1].Width = next
		return nil
	}
	t.Columns[col].Width = width
	return nil
}

// ResizeRow 调整单行高度
// 入参: row 行索引, height 目标高度（毫米）
// 返回: error 索引或尺寸错误
func (t *Table) ResizeRow(row int, height float64) error {
	if row < 0 || row >= len(t.Rows) || !finite(height) || height < defaultTableMinRowHeight {
		return fmt.Errorf("invalid table row resize")
	}
	t.Rows[row].Height = height
	return nil
}

// DistributeColumns 保持表格总宽不变，均分所有列宽
// 返回: error 空表错误
func (t *Table) DistributeColumns() error {
	if len(t.Columns) == 0 {
		return fmt.Errorf("empty table")
	}
	avg := max(defaultTableMinColWidth, t.TotalWidth()/float64(len(t.Columns)))
	for i := range t.Columns {
		t.Columns[i].Width = avg
	}
	return nil
}

// DistributeRows 按平均行高统一所有行高
// 返回: error 空表错误
func (t *Table) DistributeRows() error {
	if len(t.Rows) == 0 {
		return fmt.Errorf("empty table")
	}
	var total float64
	for _, row := range t.Rows {
		total += row.Height
	}
	avg := max(defaultTableMinRowHeight, total/float64(len(t.Rows)))
	for i := range t.Rows {
		t.Rows[i].Height = avg
	}
	return nil
}

// ApplyCellStyle 批量更新选区单元格的底纹、对齐、内边距及边框范围
// 入参: r 目标选区, update 样式更新项
// 返回: error 选区或样式校验错误
func (t *Table) ApplyCellStyle(r TableCellRange, update TableCellStyleUpdate) error {
	norm, err := t.ExpandRange(r)
	if err != nil {
		return err
	}
	if !validTableBorderScope(update.BorderScope) {
		return fmt.Errorf("invalid table border scope %q", update.BorderScope)
	}
	if update.Background != nil && *update.Background != "" {
		if err := validateTableColor(*update.Background); err != nil {
			return err
		}
	}
	if update.VAlign != nil && !validTableVAlign(*update.VAlign) {
		return fmt.Errorf("invalid table vertical alignment %q", *update.VAlign)
	}
	if update.Padding != nil {
		if err := validateTablePadding(*update.Padding); err != nil {
			return err
		}
	}
	if update.Border != nil {
		if err := validateTableBorder(*update.Border); err != nil {
			return err
		}
	}
	if update.Borders != nil {
		for _, side := range []*TableBorder{update.Borders.Top, update.Borders.Right, update.Borders.Bottom, update.Borders.Left, update.Borders.InnerH, update.Borders.InnerV} {
			if side != nil {
				if err := validateTableBorder(*side); err != nil {
					return err
				}
			}
		}
	}
	for rr := norm.StartRow; rr <= norm.EndRow; rr++ {
		for cc := norm.StartCol; cc <= norm.EndCol; cc++ {
			cell := &t.Cells[rr][cc]
			if cell.Covered {
				continue
			}
			if update.Background != nil {
				cell.Background = *update.Background
			}
			if update.VAlign != nil {
				cell.VAlign = *update.VAlign
			}
			if update.Padding != nil {
				p := *update.Padding
				cell.Padding = &p
			}
		}
	}
	fullTable := norm.StartRow == 0 && norm.StartCol == 0 && norm.EndRow == len(t.Rows)-1 && norm.EndCol == len(t.Columns)-1
	if update.BorderScope != "" || update.Border != nil {
		scope := update.BorderScope
		if scope == "" {
			scope = TableBorderScopeAll
		}
		var border TableBorder
		if scope == TableBorderScopeNone || update.Border != nil && update.Border.Style == TableBorderNone {
			border = TableBorder{Style: TableBorderNone}
		} else {
			border = t.effectiveDefaultBorder()
			if update.Border != nil {
				border = mergeTableBorder(border, *update.Border)
			}
			if scope == TableBorderScopeThreeLine && border.Color == "" {
				border.Color = defaultTableThreeColor
			}
			border = resolveVisibleTableBorder(border)
		}
		t.applyBorderScope(norm, scope, border)
		if fullTable {
			switch scope {
			case TableBorderScopeThreeLine:
				t.Style.Preset = TablePresetThreeLine
				t.Style.Border = TableBorder{Style: TableBorderNone}
			case TableBorderScopeNone:
				t.Style.Border = TableBorder{Style: TableBorderNone}
				if t.Style.Preset == TablePresetThreeLine {
					t.Style.Preset = TablePresetPlain
				}
			case TableBorderScopeAll:
				t.Style.Border = border
				if border.Style == TableBorderNone {
					if t.Style.Preset == TablePresetThreeLine {
						t.Style.Preset = TablePresetPlain
					}
				} else if t.Style.Preset == TablePresetThreeLine || t.Style.Preset == TablePresetPlain {
					t.Style.Preset = TablePresetGrid
				}
			}
		}
		if t.Style.Preset == TablePresetThreeLine && !(fullTable && scope == TableBorderScopeThreeLine) {
			lastRow := len(t.Rows) - 1
			headerEnd := t.threeLineHeaderEnd()
			visible := border.Style != TableBorderNone
			cleared := border.Style == TableBorderNone
			degrade := false
			switch scope {
			case TableBorderScopeThreeLine:
				degrade = !fullTable
			case TableBorderScopeNone:
				degrade = norm.StartRow == 0 || norm.EndRow == lastRow
			case TableBorderScopeAll, TableBorderScopeOuter:
				degrade = visible || norm.StartRow == 0 || norm.EndRow == lastRow
			case TableBorderScopeInner:
				if visible {
					degrade = norm.StartCol < norm.EndCol || (norm.StartRow < norm.EndRow && (headerEnd < 0 || norm.StartRow != headerEnd || norm.EndRow != headerEnd+1))
				}
			case TableBorderScopeLeft, TableBorderScopeRight:
				degrade = visible
			case TableBorderScopeTop:
				if visible {
					degrade = norm.StartRow != 0 && (headerEnd < 0 || norm.StartRow != headerEnd+1)
				} else if cleared {
					degrade = norm.StartRow == 0
				}
			case TableBorderScopeBottom:
				if visible {
					degrade = norm.EndRow != lastRow && (headerEnd < 0 || norm.EndRow != headerEnd)
				} else if cleared {
					degrade = norm.EndRow == lastRow
				}
			}
			if degrade {
				t.Style.Preset = TablePresetGrid
			}
		}
	}
	if update.Borders != nil {
		t.applyBorderSides(norm, *update.Borders)
		if t.Style.Preset == TablePresetThreeLine {
			lastRow := len(t.Rows) - 1
			headerEnd := t.threeLineHeaderEnd()
			sideVisible := func(b *TableBorder) bool {
				return b != nil && b.Style != TableBorderNone
			}
			sideCleared := func(b *TableBorder) bool {
				return b != nil && b.Style == TableBorderNone
			}
			hasVisibleV := sideVisible(update.Borders.Left) || sideVisible(update.Borders.Right) || sideVisible(update.Borders.InnerV)
			hasInvalidH := (sideVisible(update.Borders.Top) && norm.StartRow != 0 && (headerEnd < 0 || norm.StartRow != headerEnd+1)) ||
				(sideVisible(update.Borders.Bottom) && norm.EndRow != lastRow && (headerEnd < 0 || norm.EndRow != headerEnd)) ||
				(sideVisible(update.Borders.InnerH) && (headerEnd < 0 || norm.StartRow != headerEnd || norm.EndRow != headerEnd+1))
			clearedOuterH := (norm.StartRow == 0 && sideCleared(update.Borders.Top)) || (norm.EndRow == lastRow && sideCleared(update.Borders.Bottom))
			if hasVisibleV || hasInvalidH || clearedOuterH {
				t.Style.Preset = TablePresetGrid
			}
		}
	}
	return nil
}

// ApplyPreset 一键应用表格预设样式并同步表头标记
// 入参: preset 预设样式名, header 是否启用首行表头强调
// 返回: error 空表或未知预设错误
func (t *Table) ApplyPreset(preset TablePreset, header bool) error {
	if len(t.Rows) == 0 || len(t.Columns) == 0 {
		return fmt.Errorf("empty table")
	}
	switch preset {
	case TablePresetGrid, TablePresetThreeLine, TablePresetZebra, TablePresetPlain:
	default:
		return fmt.Errorf("unsupported table preset %q", preset)
	}
	t.Style.Preset = preset
	for r := range t.Rows {
		t.Rows[r].Header = header && r == 0
	}
	full := TableCellRange{StartRow: 0, StartCol: 0, EndRow: len(t.Rows) - 1, EndCol: len(t.Columns) - 1}
	switch preset {
	case TablePresetThreeLine:
		t.Style.Border = TableBorder{Style: TableBorderNone}
		t.applyBorderScope(full, TableBorderScopeThreeLine, TableBorder{Style: TableBorderSolid, Width: defaultTableBorderWidth, Color: defaultTableThreeColor})
	case TablePresetPlain:
		t.Style.Border = TableBorder{Style: TableBorderNone}
	default:
		t.Style.Border = TableBorder{Style: TableBorderSolid, Width: defaultTableBorderWidth, Color: defaultTableBorderColor}
	}
	for r := range t.Rows {
		for c := range t.Columns {
			cell := &t.Cells[r][c]
			if cell.Covered {
				continue
			}
			if preset != TablePresetThreeLine {
				cell.Borders = TableBorders{}
			}
			switch preset {
			case TablePresetGrid:
				if header && r == 0 {
					cell.Background = defaultTableHeaderFill
				} else {
					cell.Background = ""
				}
			case TablePresetZebra:
				if header && r == 0 {
					cell.Background = defaultTableHeaderFill
				} else if r%2 == 1 {
					cell.Background = defaultTableZebraFill
				} else {
					cell.Background = ""
				}
			default:
				cell.Background = ""
			}
			if r == 0 {
				for i := range cell.Content.Runs {
					cell.Content.Runs[i].Format.Bold = header
				}
				cell.Content = normalizeRichText(cell.Content)
			}
		}
	}
	return nil
}

// at 查询指定网格坐标所属的主单元格坐标
// 入参: r 行索引, c 列索引
// 返回: int 主格行索引, int 主格列索引, bool 是否有效
func (g tableOwnerGrid) at(r, c int) (int, int, bool) {
	if r < 0 || r >= g.rows || c < 0 || c >= g.cols {
		return 0, 0, false
	}
	idx := r*g.cols + c
	or := g.row[idx]
	if or < 0 {
		return 0, 0, false
	}
	return or, g.col[idx], true
}

// applyBorderScope 按范围设置选区边框，清除边时同步清理相邻单元格的对侧共享边
// 入参: norm 规范化闭合选区, scope 边框作用范围, border 目标边框样式
func (t *Table) applyBorderScope(norm TableCellRange, scope TableBorderScope, border TableBorder) {
	none := TableBorder{Style: TableBorderNone}
	setBorder := func(dst **TableBorder, b TableBorder) {
		copied := b
		*dst = &copied
	}
	if scope == TableBorderScopeThreeLine {
		heavy := TableBorder{Style: TableBorderSolid, Width: max(0.55, border.Width*1.6), Color: border.Color}
		if heavy.Color == "" {
			heavy.Color = defaultTableThreeColor
		}
		thin := TableBorder{Style: TableBorderSolid, Width: max(defaultTableBorderWidth, border.Width), Color: heavy.Color}
		for r := norm.StartRow; r <= norm.EndRow; r++ {
			for c := norm.StartCol; c <= norm.EndCol; c++ {
				cell := &t.Cells[r][c]
				if cell.Covered {
					continue
				}
				rs, _ := cellSpan(*cell)
				setBorder(&cell.Borders.Left, none)
				setBorder(&cell.Borders.Right, none)
				if r == norm.StartRow {
					setBorder(&cell.Borders.Top, heavy)
				} else {
					setBorder(&cell.Borders.Top, none)
				}
				if r+rs-1 == norm.EndRow {
					setBorder(&cell.Borders.Bottom, heavy)
				} else if r == norm.StartRow {
					setBorder(&cell.Borders.Bottom, thin)
				} else {
					setBorder(&cell.Borders.Bottom, none)
				}
			}
		}
		t.syncOuterAdjacentBorders(norm, &heavy, &heavy, &none, &none)
		return
	}
	if scope == TableBorderScopeNone {
		border = none
	}
	for r := norm.StartRow; r <= norm.EndRow; r++ {
		for c := norm.StartCol; c <= norm.EndCol; c++ {
			cell := &t.Cells[r][c]
			if cell.Covered {
				continue
			}
			rs, cs := cellSpan(*cell)
			topEdge := r == norm.StartRow
			bottomEdge := r+rs-1 == norm.EndRow
			leftEdge := c == norm.StartCol
			rightEdge := c+cs-1 == norm.EndCol
			switch scope {
			case TableBorderScopeAll, TableBorderScopeNone:
				setBorder(&cell.Borders.Top, border)
				setBorder(&cell.Borders.Right, border)
				setBorder(&cell.Borders.Bottom, border)
				setBorder(&cell.Borders.Left, border)
			case TableBorderScopeOuter:
				if topEdge {
					setBorder(&cell.Borders.Top, border)
				}
				if bottomEdge {
					setBorder(&cell.Borders.Bottom, border)
				}
				if leftEdge {
					setBorder(&cell.Borders.Left, border)
				}
				if rightEdge {
					setBorder(&cell.Borders.Right, border)
				}
			case TableBorderScopeInner:
				if !topEdge {
					setBorder(&cell.Borders.Top, border)
				}
				if !bottomEdge {
					setBorder(&cell.Borders.Bottom, border)
				}
				if !leftEdge {
					setBorder(&cell.Borders.Left, border)
				}
				if !rightEdge {
					setBorder(&cell.Borders.Right, border)
				}
			case TableBorderScopeTop:
				if topEdge {
					setBorder(&cell.Borders.Top, border)
				}
			case TableBorderScopeBottom:
				if bottomEdge {
					setBorder(&cell.Borders.Bottom, border)
				}
			case TableBorderScopeLeft:
				if leftEdge {
					setBorder(&cell.Borders.Left, border)
				}
			case TableBorderScopeRight:
				if rightEdge {
					setBorder(&cell.Borders.Right, border)
				}
			}
		}
	}
	var adjTop, adjBottom, adjLeft, adjRight *TableBorder
	if scope == TableBorderScopeNone || scope == TableBorderScopeAll || scope == TableBorderScopeOuter || scope == TableBorderScopeTop {
		adjTop = &border
	}
	if scope == TableBorderScopeNone || scope == TableBorderScopeAll || scope == TableBorderScopeOuter || scope == TableBorderScopeBottom {
		adjBottom = &border
	}
	if scope == TableBorderScopeNone || scope == TableBorderScopeAll || scope == TableBorderScopeOuter || scope == TableBorderScopeLeft {
		adjLeft = &border
	}
	if scope == TableBorderScopeNone || scope == TableBorderScopeAll || scope == TableBorderScopeOuter || scope == TableBorderScopeRight {
		adjRight = &border
	}
	t.syncOuterAdjacentBorders(norm, adjTop, adjBottom, adjLeft, adjRight)
}

// applyBorderSides 按方位独立应用选区四边与内部分隔线边框，并同步相邻格对侧共享边
// 入参: norm 规范化闭合选区, sides 各方位独立边框配置
func (t *Table) applyBorderSides(norm TableCellRange, sides TableBorderSides) {
	base := t.effectiveDefaultBorder()
	resolve := func(side *TableBorder) *TableBorder {
		if side == nil {
			return nil
		}
		if side.Style == TableBorderNone {
			none := TableBorder{Style: TableBorderNone}
			return &none
		}
		merged := resolveVisibleTableBorder(mergeTableBorder(base, *side))
		return &merged
	}
	top := resolve(sides.Top)
	right := resolve(sides.Right)
	bottom := resolve(sides.Bottom)
	left := resolve(sides.Left)
	innerH := resolve(sides.InnerH)
	innerV := resolve(sides.InnerV)
	setBorder := func(dst **TableBorder, b *TableBorder) {
		if b == nil {
			return
		}
		copied := *b
		*dst = &copied
	}
	for r := norm.StartRow; r <= norm.EndRow; r++ {
		for c := norm.StartCol; c <= norm.EndCol; c++ {
			cell := &t.Cells[r][c]
			if cell.Covered {
				continue
			}
			rs, cs := cellSpan(*cell)
			if r == norm.StartRow {
				setBorder(&cell.Borders.Top, top)
			} else {
				setBorder(&cell.Borders.Top, innerH)
			}
			if r+rs-1 == norm.EndRow {
				setBorder(&cell.Borders.Bottom, bottom)
			} else {
				setBorder(&cell.Borders.Bottom, innerH)
			}
			if c == norm.StartCol {
				setBorder(&cell.Borders.Left, left)
			} else {
				setBorder(&cell.Borders.Left, innerV)
			}
			if c+cs-1 == norm.EndCol {
				setBorder(&cell.Borders.Right, right)
			} else {
				setBorder(&cell.Borders.Right, innerV)
			}
		}
	}
	t.syncOuterAdjacentBorders(norm, top, bottom, left, right)
}

// syncOuterAdjacentBorders 将选区外缘显式边框同步覆盖至完全落入范围内的邻格对侧共享边
// 入参: norm 规范化闭合选区, top/bottom/left/right 对应外侧需同步的边框值
func (t *Table) syncOuterAdjacentBorders(norm TableCellRange, top, bottom, left, right *TableBorder) {
	needTop := top != nil && norm.StartRow > 0
	needBottom := bottom != nil && norm.EndRow+1 < len(t.Rows)
	needLeft := left != nil && norm.StartCol > 0
	needRight := right != nil && norm.EndCol+1 < len(t.Columns)
	if !needTop && !needBottom && !needLeft && !needRight {
		return
	}
	owners := buildTableOwnerGrid(*t)
	if needTop {
		for c := norm.StartCol; c <= norm.EndCol; c++ {
			if or, oc, ok := owners.at(norm.StartRow-1, c); ok {
				_, cs := cellSpan(t.Cells[or][oc])
				if oc >= norm.StartCol && oc+cs-1 <= norm.EndCol {
					b := *top
					t.Cells[or][oc].Borders.Bottom = &b
				}
			}
		}
	}
	if needBottom {
		for c := norm.StartCol; c <= norm.EndCol; c++ {
			if or, oc, ok := owners.at(norm.EndRow+1, c); ok {
				_, cs := cellSpan(t.Cells[or][oc])
				if oc >= norm.StartCol && oc+cs-1 <= norm.EndCol {
					b := *bottom
					t.Cells[or][oc].Borders.Top = &b
				}
			}
		}
	}
	if needLeft {
		for r := norm.StartRow; r <= norm.EndRow; r++ {
			if or, oc, ok := owners.at(r, norm.StartCol-1); ok {
				rs, _ := cellSpan(t.Cells[or][oc])
				if or >= norm.StartRow && or+rs-1 <= norm.EndRow {
					b := *left
					t.Cells[or][oc].Borders.Right = &b
				}
			}
		}
	}
	if needRight {
		for r := norm.StartRow; r <= norm.EndRow; r++ {
			if or, oc, ok := owners.at(r, norm.EndCol+1); ok {
				rs, _ := cellSpan(t.Cells[or][oc])
				if or >= norm.StartRow && or+rs-1 <= norm.EndRow {
					b := *right
					t.Cells[or][oc].Borders.Left = &b
				}
			}
		}
	}
}

// threeLineHeaderEnd 根据行表头标记定位三线表表头细线所在末行，无显式表头标记时回退首行
// 返回: int 表头末行索引，单行表或无表头细线时返回-1
func (t Table) threeLineHeaderEnd() int {
	rows := len(t.Rows)
	if rows <= 1 {
		return -1
	}
	headerEnd := -1
	for r, row := range t.Rows {
		if row.Header {
			headerEnd = r
		}
	}
	if headerEnd >= 0 {
		if headerEnd == rows-1 {
			return -1
		}
		return headerEnd
	}
	return 0
}

// threeLineBorders 提取当前三线表的粗顶底线与细表头线样式
// 返回: TableBorder 粗线样式, TableBorder 细表头线样式
func (t Table) threeLineBorders() (TableBorder, TableBorder) {
	heavy := TableBorder{Style: TableBorderSolid, Width: max(0.55, defaultTableBorderWidth*1.6), Color: defaultTableThreeColor}
	thin := TableBorder{Style: TableBorderSolid, Width: defaultTableBorderWidth, Color: defaultTableThreeColor}
	rows, cols := len(t.Rows), len(t.Columns)
	if rows == 0 || cols == 0 {
		return heavy, thin
	}
	for c := range cols {
		if !t.Cells[0][c].Covered {
			if b := t.Cells[0][c].Borders.Top; b != nil && b.Style != "" && b.Style != TableBorderNone && b.Width > 0 {
				heavy = *b
				if heavy.Color != "" {
					thin.Color = heavy.Color
				}
				break
			}
		}
	}
	if headerEnd := t.threeLineHeaderEnd(); headerEnd >= 0 {
		owners := buildTableOwnerGrid(t)
		for c := range cols {
			if or, oc, ok := owners.at(headerEnd, c); ok {
				rs, _ := cellSpan(t.Cells[or][oc])
				if or+rs-1 == headerEnd {
					if b := t.Cells[or][oc].Borders.Bottom; b != nil && b.Style != "" && b.Style != TableBorderNone && b.Width > 0 {
						thin = *b
						break
					}
				}
			}
		}
	}
	return heavy, thin
}

// syncThreeLineRowBorders 在三线表插入新行后同步维护顶线、表头线与底线
// 入参: index 新插入行位置, oldRows 插入前总行数, heavy 粗顶底线样式, thin 细表头线样式
func (t *Table) syncThreeLineRowBorders(index, oldRows int, heavy, thin TableBorder) {
	none := TableBorder{Style: TableBorderNone}
	lastRow := len(t.Rows) - 1
	cols := len(t.Columns)
	headerEnd := t.threeLineHeaderEnd()
	for c := range cols {
		cell := &t.Cells[index][c]
		if cell.Covered {
			continue
		}
		cell.Borders.Left = cloneTableBorder(&none)
		cell.Borders.Right = cloneTableBorder(&none)
		if index == 0 {
			cell.Borders.Top = cloneTableBorder(&heavy)
		} else {
			cell.Borders.Top = cloneTableBorder(&none)
		}
		if index == lastRow {
			cell.Borders.Bottom = cloneTableBorder(&heavy)
		} else if headerEnd >= 0 && index == headerEnd {
			cell.Borders.Bottom = cloneTableBorder(&thin)
		} else {
			cell.Borders.Bottom = cloneTableBorder(&none)
		}
	}
	if index == 0 && lastRow > 0 {
		for c := range cols {
			prev := &t.Cells[1][c]
			if prev.Covered {
				continue
			}
			prev.Borders.Top = cloneTableBorder(&none)
			rs, _ := cellSpan(*prev)
			endR := 1 + rs - 1
			if endR == lastRow {
				prev.Borders.Bottom = cloneTableBorder(&heavy)
			} else if headerEnd >= 0 && endR == headerEnd {
				prev.Borders.Bottom = cloneTableBorder(&thin)
			} else {
				prev.Borders.Bottom = cloneTableBorder(&none)
			}
		}
	}
	if index == oldRows && oldRows > 0 {
		owners := buildTableOwnerGrid(*t)
		for c := range cols {
			if or, oc, ok := owners.at(oldRows-1, c); ok {
				prev := &t.Cells[or][oc]
				rs, _ := cellSpan(*prev)
				if headerEnd >= 0 && or+rs-1 == headerEnd {
					prev.Borders.Bottom = cloneTableBorder(&thin)
				} else {
					prev.Borders.Bottom = cloneTableBorder(&none)
				}
			}
		}
	}
}

// syncThreeLineAfterDelete 在三线表删行后重建顶粗线、表头细线与底粗线
// 入参: heavy 粗顶底线样式, thin 细表头线样式
func (t *Table) syncThreeLineAfterDelete(heavy, thin TableBorder) {
	rows, cols := len(t.Rows), len(t.Columns)
	if rows == 0 || cols == 0 {
		return
	}
	none := TableBorder{Style: TableBorderNone}
	lastRow := rows - 1
	headerEnd := t.threeLineHeaderEnd()
	for r := range rows {
		for c := range cols {
			cell := &t.Cells[r][c]
			if cell.Covered {
				continue
			}
			rs, _ := cellSpan(*cell)
			endR := r + rs - 1
			if r == 0 {
				cell.Borders.Top = cloneTableBorder(&heavy)
			} else if cell.Borders.Top != nil && *cell.Borders.Top == heavy {
				cell.Borders.Top = cloneTableBorder(&none)
			}
			if endR == lastRow {
				cell.Borders.Bottom = cloneTableBorder(&heavy)
			} else if headerEnd >= 0 && endR == headerEnd {
				cell.Borders.Bottom = cloneTableBorder(&thin)
			} else if cell.Borders.Bottom != nil && (*cell.Borders.Bottom == heavy || *cell.Borders.Bottom == thin) {
				cell.Borders.Bottom = cloneTableBorder(&none)
			}
		}
	}
}

// sampleCell 查找参考单元格用于新行列样式继承
// 入参: row 参考行索引, col 参考列索引
// 返回: TableCell 参考主单元格
func (t Table) sampleCell(row, col int) TableCell {
	if or, oc, ok := t.Owner(row, col); ok {
		return t.Cells[or][oc]
	}
	for r := range t.Cells {
		for c := range t.Cells[r] {
			if !t.Cells[r][c].Covered {
				return t.Cells[r][c]
			}
		}
	}
	return newEmptyTableCell(TextFormat{Size: 3.704, Color: "0 0 0"})
}

// pickInsertTemplateRow 为未指定模板的新增行选择样式参考行，优先避开表头行改取就近数据行
// 入参: index 插入行位置
// 返回: int 参考行索引
func (t Table) pickInsertTemplateRow(index int) int {
	rows := len(t.Rows)
	templateRow := 0
	if index > 0 {
		templateRow = index - 1
	}
	if !t.Rows[templateRow].Header {
		return templateRow
	}
	for r := index; r < rows; r++ {
		if !t.Rows[r].Header {
			return r
		}
	}
	for r := index - 1; r >= 0; r-- {
		if !t.Rows[r].Header {
			return r
		}
	}
	return templateRow
}

// sampleColCell 为新列当前行选择参考单元格并返回其主行索引，邻格纵向跨行时优先回退至对侧单行邻格
// 入参: owners 归属网格, row 当前行索引, index 插入列位置, refCol 主参考列索引
// 返回: TableCell 参考单元格, int 参考单元格所属主行索引
func (t Table) sampleColCell(owners tableOwnerGrid, row, index, refCol int) (TableCell, int) {
	cols := len(t.Columns)
	if or, oc, ok := owners.at(row, refCol); ok {
		cell := t.Cells[or][oc]
		rs, _ := cellSpan(cell)
		if rs == 1 {
			return cell, or
		}
		if index > 0 && index < cols {
			if or2, oc2, ok2 := owners.at(row, index); ok2 {
				alt := t.Cells[or2][oc2]
				rs2, _ := cellSpan(alt)
				if rs2 == 1 {
					return alt, or2
				}
			}
		}
		for c := range cols {
			if or2, oc2, ok2 := owners.at(row, c); ok2 {
				alt := t.Cells[or2][oc2]
				rs2, _ := cellSpan(alt)
				if rs2 == 1 {
					return alt, or2
				}
			}
		}
		return cell, or
	}
	return t.sampleCell(row, refCol), -1
}

// sampleRowHorizontalBorder 提取相邻两行在指定列处的显式共享水平边框
// 入参: owners 归属网格, upperRow 上行索引, lowerRow 下行索引, col 列索引
// 返回: *TableBorder 共享水平边框副本, bool 两格是否存在有效边界
func (t Table) sampleRowHorizontalBorder(owners tableOwnerGrid, upperRow, lowerRow, col int) (*TableBorder, bool) {
	uRow, uCol, okU := owners.at(upperRow, col)
	lRow, lCol, okL := owners.at(lowerRow, col)
	if !okU && !okL {
		return nil, false
	}
	if okU && okL && uRow == lRow && uCol == lCol {
		return nil, false
	}
	var a, b *TableBorder
	if okU {
		rs, _ := cellSpan(t.Cells[uRow][uCol])
		if uRow+rs-1 == upperRow {
			a = t.Cells[uRow][uCol].Borders.Bottom
		}
	}
	if okL && lRow == lowerRow {
		b = t.Cells[lRow][lCol].Borders.Top
	}
	return explicitSharedBorder(a, okU, b, okL), true
}

// sampleColVerticalBorder 提取相邻两列在指定行处的显式共享垂直边框
// 入参: owners 归属网格, row 行索引, leftCol 左列索引, rightCol 右列索引
// 返回: *TableBorder 共享垂直边框副本, bool 两格是否存在有效边界
func (t Table) sampleColVerticalBorder(owners tableOwnerGrid, row, leftCol, rightCol int) (*TableBorder, bool) {
	lRow, lCol, okL := owners.at(row, leftCol)
	rRow, rCol, okR := owners.at(row, rightCol)
	if !okL && !okR {
		return nil, false
	}
	if okL && okR && lRow == rRow && lCol == rCol {
		return nil, false
	}
	var a, b *TableBorder
	if okL {
		_, cs := cellSpan(t.Cells[lRow][lCol])
		if lCol+cs-1 == leftCol {
			a = t.Cells[lRow][lCol].Borders.Right
		}
	}
	if okR && rCol == rightCol {
		b = t.Cells[rRow][rCol].Borders.Left
	}
	return explicitSharedBorder(a, okL, b, okR), true
}

// sampleColumnSideBorder 采样指定列左或右边缘的显式竖边框，避开横向跨该边界的合并格
// 入参: owners 归属网格, borderRow 首选参考行索引, col 目标列索引, rightSide true取右边false取左边
// 返回: *TableBorder 竖边框副本
func (t Table) sampleColumnSideBorder(owners tableOwnerGrid, borderRow, col int, rightSide bool) *TableBorder {
	rows := len(t.Rows)
	check := func(r int) (*TableBorder, bool) {
		or, oc, ok := owners.at(r, col)
		if !ok {
			return nil, false
		}
		_, cs := cellSpan(t.Cells[or][oc])
		if rightSide {
			if oc+cs-1 == col {
				return cloneTableBorder(t.Cells[or][oc].Borders.Right), true
			}
			return nil, false
		}
		if oc == col {
			return cloneTableBorder(t.Cells[or][oc].Borders.Left), true
		}
		return nil, false
	}
	if b, ok := check(borderRow); ok {
		return b
	}
	for r := range rows {
		if b, ok := check(r); ok {
			return b
		}
	}
	return nil
}

// sampleRowEdgeBorder 采样指定行上或下边缘的显式横边框，避开纵向跨该边界的合并格
// 入参: owners 归属网格, row 目标行索引, refCol 首选参考列索引, bottomSide true取底边false取顶边
// 返回: *TableBorder 横边框副本
func (t Table) sampleRowEdgeBorder(owners tableOwnerGrid, row, refCol int, bottomSide bool) *TableBorder {
	cols := len(t.Columns)
	check := func(c int) (*TableBorder, bool) {
		or, oc, ok := owners.at(row, c)
		if !ok {
			return nil, false
		}
		rs, _ := cellSpan(t.Cells[or][oc])
		if bottomSide {
			if or+rs-1 == row {
				return cloneTableBorder(t.Cells[or][oc].Borders.Bottom), true
			}
			return nil, false
		}
		if or == row {
			return cloneTableBorder(t.Cells[or][oc].Borders.Top), true
		}
		return nil, false
	}
	if b, ok := check(refCol); ok {
		return b
	}
	for c := range cols {
		if b, ok := check(c); ok {
			return b
		}
	}
	return nil
}

// sampleInsertRowInnerH 采样新插入行在指定列处应使用的内部水平分隔线样式
// 入参: owners 归属网格, index 插入行位置, col 列索引
// 返回: *TableBorder 内部水平边框副本
func (t Table) sampleInsertRowInnerH(owners tableOwnerGrid, index, col int) *TableBorder {
	rows, cols := len(t.Rows), len(t.Columns)
	sampleRowInnerV := func(r int) (*TableBorder, bool) {
		if cols <= 1 {
			return nil, false
		}
		for d := range cols {
			if right := col + d; right+1 < cols {
				if v, ok := t.sampleColVerticalBorder(owners, r, right, right+1); ok {
					return v, true
				}
			}
			if left := col - 1 - d; left >= 0 {
				if v, ok := t.sampleColVerticalBorder(owners, r, left, left+1); ok {
					return v, true
				}
			}
		}
		return nil, false
	}
	if rows == 1 {
		if cols > 1 {
			if v, ok := sampleRowInnerV(0); ok {
				return v
			}
		}
		if or, oc, ok := owners.at(0, col); ok {
			cell := t.Cells[or][oc]
			if cell.Borders.Top != nil && cell.Borders.Bottom != nil && *cell.Borders.Top == *cell.Borders.Bottom {
				return cloneTableBorder(cell.Borders.Top)
			}
		}
		return nil
	}
	if rows == 2 && t.Rows[0].Header {
		if !t.Rows[1].Header {
			if v, ok := sampleRowInnerV(1); ok {
				return v
			}
		}
		return nil
	}
	var targetUpper int
	switch {
	case index == 0:
		if t.Rows[0].Header && rows >= 3 {
			targetUpper = 1
		}
	case index == rows:
		targetUpper = rows - 2
	default:
		if t.Rows[index-1].Header && index+1 < rows {
			targetUpper = index
		} else {
			targetUpper = index - 1
		}
	}
	if t.Rows[targetUpper].Header && !t.Rows[targetUpper+1].Header {
		if v, ok := sampleRowInnerV(targetUpper + 1); ok {
			return v
		}
		return nil
	}
	if b, ok := t.sampleRowHorizontalBorder(owners, targetUpper, targetUpper+1, col); ok {
		return b
	}
	for d := 1; d < rows-1; d++ {
		if u := targetUpper + d; u < rows-1 && !(t.Rows[u].Header && !t.Rows[u+1].Header) {
			if b, ok := t.sampleRowHorizontalBorder(owners, u, u+1, col); ok {
				return b
			}
		}
		if u := targetUpper - d; u >= 0 && !(t.Rows[u].Header && !t.Rows[u+1].Header) {
			if b, ok := t.sampleRowHorizontalBorder(owners, u, u+1, col); ok {
				return b
			}
		}
	}
	for d := 1; d < cols; d++ {
		if c := col + d; c < cols {
			if b, ok := t.sampleRowHorizontalBorder(owners, targetUpper, targetUpper+1, c); ok {
				return b
			}
		}
		if c := col - d; c >= 0 {
			if b, ok := t.sampleRowHorizontalBorder(owners, targetUpper, targetUpper+1, c); ok {
				return b
			}
		}
	}
	return nil
}

// sampleInsertColInnerV 采样新插入列在指定行处应使用的内部垂直分隔线样式
// 入参: owners 归属网格, row 行索引, index 插入列位置
// 返回: *TableBorder 内部垂直边框副本
func (t Table) sampleInsertColInnerV(owners tableOwnerGrid, row, index int) *TableBorder {
	rows, cols := len(t.Rows), len(t.Columns)
	if cols == 1 {
		if rows > 1 {
			for d := range rows {
				if lower := row + d; lower+1 < rows {
					if h, ok := t.sampleRowHorizontalBorder(owners, lower, lower+1, 0); ok {
						return h
					}
				}
				if upper := row - 1 - d; upper >= 0 {
					if h, ok := t.sampleRowHorizontalBorder(owners, upper, upper+1, 0); ok {
						return h
					}
				}
			}
		}
		if or, oc, ok := owners.at(row, 0); ok {
			cell := t.Cells[or][oc]
			if cell.Borders.Left != nil && cell.Borders.Right != nil && *cell.Borders.Left == *cell.Borders.Right {
				return cloneTableBorder(cell.Borders.Left)
			}
		}
		return nil
	}
	var targetLeft int
	switch {
	case index == 0:
		targetLeft = 0
	case index == cols:
		targetLeft = cols - 2
	default:
		targetLeft = index - 1
	}
	if b, ok := t.sampleColVerticalBorder(owners, row, targetLeft, targetLeft+1); ok {
		return b
	}
	for d := 1; d < cols-1; d++ {
		if c := targetLeft + d; c < cols-1 {
			if b, ok := t.sampleColVerticalBorder(owners, row, c, c+1); ok {
				return b
			}
		}
		if c := targetLeft - d; c >= 0 {
			if b, ok := t.sampleColVerticalBorder(owners, row, c, c+1); ok {
				return b
			}
		}
	}
	for d := 1; d < rows; d++ {
		if r := row + d; r < rows {
			if b, ok := t.sampleColVerticalBorder(owners, r, targetLeft, targetLeft+1); ok {
				return b
			}
		}
		if r := row - d; r >= 0 {
			if b, ok := t.sampleColVerticalBorder(owners, r, targetLeft, targetLeft+1); ok {
				return b
			}
		}
	}
	return nil
}

// syncZebraRowFills 维护斑马纹表格数据行的奇偶隔行底纹，保留用户手工设置的自定义底纹
func (t *Table) syncZebraRowFills() {
	for r, row := range t.Rows {
		if row.Header {
			continue
		}
		want := ""
		if r%2 == 1 {
			want = defaultTableZebraFill
		}
		for c := range t.Cells[r] {
			cell := &t.Cells[r][c]
			if cell.Covered {
				continue
			}
			if cell.Background == "" || cell.Background == defaultTableZebraFill {
				cell.Background = want
			}
		}
	}
}

// effectiveDefaultBorder 返回生效的表格默认边框
// 返回: TableBorder 默认边框配置
func (t Table) effectiveDefaultBorder() TableBorder {
	b := t.Style.Border
	if b.Style == "" {
		b.Style = TableBorderSolid
	}
	if b.Style != TableBorderNone {
		if b.Width <= 0 {
			b.Width = defaultTableBorderWidth
		}
		if b.Color == "" {
			b.Color = defaultTableBorderColor
		}
	}
	return b
}

// effectivePadding 返回指定单元格生效的内边距
// 入参: cell 目标单元格
// 返回: TablePadding 生效内边距
func (t Table) effectivePadding(cell TableCell) TablePadding {
	if cell.Padding != nil {
		return *cell.Padding
	}
	return t.Style.Padding
}

// effectiveVAlign 返回指定单元格生效的垂直对齐方式
// 入参: cell 目标单元格
// 返回: TableVerticalAlign 垂直对齐方式
func (t Table) effectiveVAlign(cell TableCell) TableVerticalAlign {
	if cell.VAlign != "" {
		return cell.VAlign
	}
	if t.Style.VAlign != "" {
		return t.Style.VAlign
	}
	return TableVAlignMiddle
}

// clone 浅拷贝缓存的行切片索引，只读共享未修改单元格的富文本排版结果
// 返回: *tableMeasureCache 可独立局部拆行的缓存副本
func (c *tableMeasureCache) clone() *tableMeasureCache {
	if c == nil {
		return nil
	}
	cells := make([][]tableCellPass, len(c.cells))
	valid := make([][]bool, len(c.valid))
	for r := range c.cells {
		cells[r] = slices.Clone(c.cells[r])
		valid[r] = slices.Clone(c.valid[r])
	}
	return &tableMeasureCache{
		colOffsets: slices.Clone(c.colOffsets),
		colWidths:  slices.Clone(c.colWidths),
		rowHeights: slices.Clone(c.rowHeights),
		cells:      cells,
		valid:      valid,
	}
}

// measureTableCell 仅计算单个主单元格的富文本排版与高度需求，不生成表格背景与边框图元
// 入参: table 表格模型, colOffsets 列累积偏移, r 行索引, c 列索引
// 返回: tableCellPass 单元格测算结果, error 排版错误
func (e *Editor) measureTableCell(table Table, colOffsets []float64, r, c int) (tableCellPass, error) {
	cell := table.Cells[r][c]
	rs, cs := cellSpan(cell)
	spanW := colOffsets[c+cs] - colOffsets[c]
	pad := table.effectivePadding(cell)
	innerW := spanW - pad.Left - pad.Right
	if innerW < 1 {
		pad.Left, pad.Right = min(pad.Left, max(0, (spanW-1)/2)), min(pad.Right, max(0, (spanW-1)/2))
		innerW = max(1, spanW-pad.Left-pad.Right)
	}
	content := cell.Content
	content.AutoWidth = false
	content.Layout.Wrap = true
	rl, err := e.layoutRichText(content, innerW)
	if err != nil {
		return tableCellPass{}, fmt.Errorf("table cell (%d,%d): %w", r, c, err)
	}
	contentH := max(0, rl.bounds.Y+rl.bounds.H)
	return tableCellPass{
		row:        r,
		col:        c,
		rs:         rs,
		cs:         cs,
		pad:        pad,
		spanW:      spanW,
		innerW:     innerW,
		rich:       rl,
		contentH:   contentH,
		needH:      contentH + pad.Top + pad.Bottom,
		valign:     table.effectiveVAlign(cell),
		background: cell.Background,
	}, nil
}

// measureTable 按行测高并缓存全部主单元格的富文本排版结果，不构造全表图元与边框
// 入参: table 表格模型
// 返回: *tableMeasureCache 整表测高缓存, error 校验或排版错误
func (e *Editor) measureTable(table Table) (*tableMeasureCache, error) {
	if err := table.Validate(); err != nil {
		return nil, err
	}
	rows, cols := len(table.Rows), len(table.Columns)
	colOffsets := make([]float64, cols+1)
	colWidths := make([]float64, cols)
	for c := range cols {
		colWidths[c] = table.Columns[c].Width
		colOffsets[c+1] = colOffsets[c] + colWidths[c]
	}
	cells := make([][]tableCellPass, rows)
	valid := make([][]bool, rows)
	for r := range rows {
		cells[r] = make([]tableCellPass, cols)
		valid[r] = make([]bool, cols)
		for c := range cols {
			if table.Cells[r][c].Covered {
				continue
			}
			pass, err := e.measureTableCell(table, colOffsets, r, c)
			if err != nil {
				return nil, err
			}
			cells[r][c] = pass
			valid[r][c] = true
		}
	}
	return &tableMeasureCache{
		colOffsets: colOffsets,
		colWidths:  colWidths,
		rowHeights: solveTableRowHeightsFromGrid(table, cells, valid),
		cells:      cells,
		valid:      valid,
	}, nil
}

// tableCellUsesScopedFont 判断单元格引用的字体是否被当前页局部资源作用域覆盖
// 入参: cell 单元格模型
// 返回: bool 是否受当前页局部字体作用域影响
func (e *Editor) tableCellUsesScopedFont(cell TableCell) bool {
	if len(e.pageScope) == 0 {
		return false
	}
	for _, run := range cell.Content.Runs {
		if f, ok := e.pageScopeFont(run.Format.Font); ok && f != nil {
			return true
		}
	}
	return false
}

// layoutTableSliceFromCache 复用整表测高缓存组装单页表格切片，仅对局部变更格重新排版
// 入参: slice 单页切片表格, srcRows 切片各行对应的源表行号, cache 整表测高缓存, dirtyCells 切片内被改写的单元格集合
// 返回: tableLayoutResult 单页表格排版结果, error 校验或排版错误
func (e *Editor) layoutTableSliceFromCache(slice Table, srcRows []int, cache *tableMeasureCache, dirtyCells map[[2]int]bool) (tableLayoutResult, error) {
	if err := slice.Validate(); err != nil {
		return tableLayoutResult{}, err
	}
	rows, cols := len(slice.Rows), len(slice.Columns)
	colOffsets := cache.colOffsets
	colWidths := cache.colWidths
	if len(colWidths) != cols {
		colOffsets = make([]float64, cols+1)
		colWidths = make([]float64, cols)
		for c := range cols {
			colWidths[c] = slice.Columns[c].Width
			colOffsets[c+1] = colOffsets[c] + colWidths[c]
		}
	}
	masters := make([]tableCellPass, 0, rows*cols)
	for r := range rows {
		srcRow := -1
		if r < len(srcRows) {
			srcRow = srcRows[r]
		}
		for c := range cols {
			cell := slice.Cells[r][c]
			if cell.Covered {
				continue
			}
			rs, cs := cellSpan(cell)
			spanW := colOffsets[c+cs] - colOffsets[c]
			pad := slice.effectivePadding(cell)
			innerW := spanW - pad.Left - pad.Right
			if innerW < 1 {
				pad.Left, pad.Right = min(pad.Left, max(0, (spanW-1)/2)), min(pad.Right, max(0, (spanW-1)/2))
				innerW = max(1, spanW-pad.Left-pad.Right)
			}
			canReuse := srcRow >= 0 && srcRow < len(cache.valid) && c < len(cache.valid[srcRow]) && cache.valid[srcRow][c] && !dirtyCells[[2]int{r, c}] && !e.tableCellUsesScopedFont(cell)
			if canReuse {
				cached := cache.cells[srcRow][c]
				if cached.cs == cs && cached.spanW == spanW && cached.innerW == innerW && cached.pad == pad {
					cached.row = r
					cached.col = c
					cached.rs = rs
					cached.valign = slice.effectiveVAlign(cell)
					cached.background = cell.Background
					masters = append(masters, cached)
					continue
				}
			}
			pass, err := e.measureTableCell(slice, colOffsets, r, c)
			if err != nil {
				return tableLayoutResult{}, err
			}
			masters = append(masters, pass)
		}
	}
	return assembleTableFromMasters(slice, colOffsets, colWidths, masters, true), nil
}

// layoutTable 统一执行单元格富文本排版、两阶段行高求解、背景与去重边框合成
// 入参: table 表格模型
// 返回: tableLayoutResult 排版几何与标准图元, error 校验或排版错误
func (e *Editor) layoutTable(table Table) (tableLayoutResult, error) {
	if err := table.Validate(); err != nil {
		return tableLayoutResult{}, err
	}
	rows, cols := len(table.Rows), len(table.Columns)
	colOffsets := make([]float64, cols+1)
	colWidths := make([]float64, cols)
	for c := range cols {
		colWidths[c] = table.Columns[c].Width
		colOffsets[c+1] = colOffsets[c] + colWidths[c]
	}
	masters := make([]tableCellPass, 0, rows*cols)
	for r := range rows {
		for c := range cols {
			if table.Cells[r][c].Covered {
				continue
			}
			pass, err := e.measureTableCell(table, colOffsets, r, c)
			if err != nil {
				return tableLayoutResult{}, err
			}
			masters = append(masters, pass)
		}
	}
	return assembleTableFromMasters(table, colOffsets, colWidths, masters, false), nil
}
