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

package webui

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/xiaoqidun/ofdgo"
)

const (
	// defaultTableBorderWidthMM 表格默认边框线宽（毫米）
	defaultTableBorderWidthMM = 0.352778
	// defaultTableBorderRGB 表格默认边框OFD RGB分量
	defaultTableBorderRGB = "139 154 162"
	// defaultTableBorderHex 表格默认边框十六进制色值
	defaultTableBorderHex = "#8b9aa2"
)

// rawTableBorderSide 表示浏览器传入的单边边框配置
type rawTableBorderSide struct {
	Style ofdgo.TableBorderStyle `json:"style"`
	Width float64                `json:"width"`
	Color string                 `json:"color"`
}

// newTableBorderNoneMap 创建不可见单元格边框的独立摘要映射
// 返回: map[string]any 不可见边框摘要
func newTableBorderNoneMap() map[string]any {
	return map[string]any{"visible": false, "style": string(ofdgo.TableBorderNone), "width": 0.0, "color": ""}
}

// parseBrowserRGB 将浏览器十六进制色值转换为OFD RGB分量字符串
// 入参: value 浏览器十六进制颜色
// 返回: string OFD RGB分量字符串, error 颜色格式错误
func parseBrowserRGB(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	if len(value) != 7 || value[0] != '#' {
		return "", fmt.Errorf("invalid RGB color %q", value)
	}
	rgb, err := hex.DecodeString(value[1:])
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d %d %d", rgb[0], rgb[1], rgb[2]), nil
}

// parseRawTableBorderSide 将浏览器单边边框参数转换为核心引擎结构
// 入参: raw 浏览器单边边框配置
// 返回: *ofdgo.TableBorder 核心边框配置, error 颜色或参数错误
func parseRawTableBorderSide(raw *rawTableBorderSide) (*ofdgo.TableBorder, error) {
	if raw == nil {
		return nil, nil
	}
	if raw.Style == ofdgo.TableBorderNone {
		none := ofdgo.TableBorder{Style: ofdgo.TableBorderNone}
		return &none, nil
	}
	bc, err := parseBrowserRGB(raw.Color)
	if err != nil {
		return nil, err
	}
	return &ofdgo.TableBorder{Style: raw.Style, Width: raw.Width, Color: bc}, nil
}

// tableSelectionResult 将表格编辑结果包装为选中当前表格的响应对象
// 入参: result 编辑结果, err 编辑错误, id 表格对象标识
// 返回: any 带表格选区的文档信息, error 错误信息
func tableSelectionResult(result any, err error, id string) (any, error) {
	if err != nil {
		return nil, err
	}
	info, ok := result.(editorInfo)
	if !ok {
		return result, nil
	}
	return editorSelectionInfo{editorInfo: info, SelectedIDs: []string{id}}, nil
}

// resolveCellBorderSide 解析单元格单边生效边框样式、线宽与十六进制色值
// 入参: side 单边覆盖定义, def 表格默认边框, defHex 表格默认边框十六进制色值, defSide 预计算的默认单边映射, colorHex RGB分量转十六进制颜色回调
// 返回: map[string]any 单边生效边框摘要
func resolveCellBorderSide(side *ofdgo.TableBorder, def ofdgo.TableBorder, defHex string, defSide map[string]any, colorHex func(string) string) map[string]any {
	if side == nil {
		return defSide
	}
	b := *side
	if b.Style == ofdgo.TableBorderNone {
		return newTableBorderNoneMap()
	}
	if b.Style == "" {
		b.Style = ofdgo.TableBorderSolid
	}
	w := b.Width
	if w <= 0 {
		w = def.Width
	}
	if w <= 0 {
		w = defaultTableBorderWidthMM
	}
	hexColor := defHex
	if b.Color != "" && b.Color != def.Color {
		hexColor = colorHex(b.Color)
	}
	return map[string]any{"visible": true, "style": string(b.Style), "width": w, "color": hexColor}
}

// effectiveCellBorders 返回单元格四边各自生效的边框定义与首条可见边框摘要
// 入参: cell 表格单元格, def 表格默认边框, defHex 表格默认边框十六进制色值, defSide 预计算的默认单边映射, colorHex RGB分量转十六进制颜色回调
// 返回: map[string]any 首条可见边框摘要, map[string]any 四边完整边框映射
func effectiveCellBorders(cell ofdgo.TableCell, def ofdgo.TableBorder, defHex string, defSide map[string]any, colorHex func(string) string) (map[string]any, map[string]any) {
	top := resolveCellBorderSide(cell.Borders.Top, def, defHex, defSide, colorHex)
	right := resolveCellBorderSide(cell.Borders.Right, def, defHex, defSide, colorHex)
	bottom := resolveCellBorderSide(cell.Borders.Bottom, def, defHex, defSide, colorHex)
	left := resolveCellBorderSide(cell.Borders.Left, def, defHex, defSide, colorHex)
	borders := map[string]any{"top": top, "right": right, "bottom": bottom, "left": left}
	for _, side := range [4]map[string]any{top, right, bottom, left} {
		if side["visible"] == true {
			return side, borders
		}
	}
	return newTableBorderNoneMap(), borders
}

// editorTable 将表格复合图元升格为浏览器可交互的表格对象描述
// 入参: item 浏览器对象, object 标准复合图元, table 表格模型, index 页面索引, frame 局部逻辑框, matrix 视口变换矩阵, layout 排版几何
func (e *businessEngine) editorTable(item map[string]any, object ofdgo.GraphicObject, table ofdgo.Table, index int, frame ofdgo.Box, matrix ofdgo.Matrix, layout ofdgo.TableLayout) {
	defBorder := table.Style.Border
	if defBorder.Style == "" {
		defBorder.Style = ofdgo.TableBorderSolid
	}
	if defBorder.Style != ofdgo.TableBorderNone {
		if defBorder.Width <= 0 {
			defBorder.Width = defaultTableBorderWidthMM
		}
		if defBorder.Color == "" {
			defBorder.Color = defaultTableBorderRGB
		}
	}
	defHex := defaultTableBorderHex
	if defBorder.Color != "" && defBorder.Color != defaultTableBorderRGB {
		defHex = e.richTextColorHex(defBorder.Color)
	}
	defSide := newTableBorderNoneMap()
	if defBorder.Style != ofdgo.TableBorderNone {
		defSide = map[string]any{"visible": true, "style": string(defBorder.Style), "width": defBorder.Width, "color": defHex}
	}
	bounds := matrix.TransformBox(frame)
	cells := make([]any, 0, len(layout.Cells))
	fontNames := make(map[string]string)
	for _, cl := range layout.Cells {
		cell := table.Cells[cl.Row][cl.Col]
		var format ofdgo.TextFormat
		if len(cell.Content.Runs) > 0 {
			format = cell.Content.Runs[0].Format
		}
		fontName, ok := fontNames[format.Font]
		if !ok {
			fontName = e.pageFontName(index, format.Font)
			fontNames[format.Font] = fontName
		}
		bg := ""
		if cell.Background != "" {
			bg = e.richTextColorHex(cell.Background)
		}
		textBG := ""
		if format.Background != "" {
			textBG = e.richTextColorHex(format.Background)
		}
		borderSummary, borderSides := effectiveCellBorders(cell, defBorder, defHex, defSide, e.richTextColorHex)
		cells = append(cells, map[string]any{
			"row":           cl.Row,
			"col":           cl.Col,
			"rowSpan":       cl.RowSpan,
			"colSpan":       cl.ColSpan,
			"x":             cl.Box.X,
			"y":             cl.Box.Y,
			"width":         cl.Box.W,
			"height":        cl.Box.H,
			"contentX":      cl.ContentBox.X,
			"contentY":      cl.ContentBox.Y,
			"contentWidth":  cl.ContentBox.W,
			"contentHeight": cl.ContentBox.H,
			"textHeight":    cl.ContentHeight,
			"background":    bg,
			"valign":        string(cell.VAlign),
			"border":        borderSummary,
			"borders":       borderSides,
			"text":          cell.Content.Text(),
			"richText":      e.browserRichText(cell.Content),
			"font":          format.Font,
			"fontName":      fontName,
			"size":          format.Size,
			"color":         e.richTextColorHex(format.Color),
			"bold":          format.Bold,
			"italic":        format.Italic,
			"underline":     format.Underline,
			"strikeout":     format.Strikeout,
			"shadow":        format.Shadow,
			"textBg":        textBG,
			"align":         cell.Content.Layout.Align,
			"lineHeight":    cell.Content.Layout.LineHeight,
			"letterSpacing": cell.Content.Layout.LetterSpacing,
		})
	}
	autoHeights := make([]bool, len(table.Rows))
	headers := make([]bool, len(table.Rows))
	for i, row := range table.Rows {
		autoHeights[i] = row.AutoHeight
		headers[i] = row.Header
	}
	pad := table.Style.Padding
	valign := string(table.Style.VAlign)
	if valign == "" {
		valign = string(ofdgo.TableVAlignMiddle)
	}
	preset := string(table.Style.Preset)
	if preset == "" {
		preset = string(ofdgo.TablePresetGrid)
	}
	delete(item, "contours")
	item["actualType"], item["type"] = object.Type, "TableObject"
	item["x"], item["y"], item["width"], item["height"] = bounds.X, bounds.Y, bounds.W, bounds.H
	item["bounds"] = e.editorBox(bounds)
	item["table"] = map[string]any{
		"rows":        len(table.Rows),
		"cols":        len(table.Columns),
		"width":       layout.Width,
		"height":      layout.Height,
		"colOffsets":  layout.ColOffsets,
		"colWidths":   layout.ColWidths,
		"rowOffsets":  layout.RowOffsets,
		"rowHeights":  layout.RowHeights,
		"autoHeights": autoHeights,
		"headers":     headers,
		"matrix":      e.editorMatrix(matrix),
		"style": map[string]any{
			"border": map[string]any{
				"style": string(defBorder.Style),
				"width": defBorder.Width,
				"color": defHex,
			},
			"padding": map[string]any{
				"top":    pad.Top,
				"right":  pad.Right,
				"bottom": pad.Bottom,
				"left":   pad.Left,
			},
			"valign": valign,
			"preset": preset,
		},
		"cells": cells,
	}
	capabilities := item["capabilities"].(map[string]any)
	capabilities["children"], capabilities["ungroup"] = false, false
	capabilities["table"], capabilities["stretch"], capabilities["paint"] = true, true, true
	if capabilities["reasonCode"] == string(ofdgo.EditUnsupportedObject) && capabilities["transform"] == true && capabilities["copy"] == true {
		delete(capabilities, "reason")
		delete(capabilities, "reasonCode")
	}
}

// tableNoopResult 在空操作短路前校验编辑态与目标表格存在性并返回当前选区摘要
// 入参: page 页面索引, id 表格对象标识
// 返回: any 文档信息及表格选区, error 未处于编辑态或目标表格无效
func (e *businessEngine) tableNoopResult(page int, id string) (any, error) {
	if err := e.requireActiveEditor(); err != nil {
		return nil, err
	}
	if _, err := e.currentEditor.Table(page, id); err != nil {
		return nil, err
	}
	return tableSelectionResult(e.editorSummary(), nil, id)
}

// insertTable 创建结构化表格并返回选中对象信息
// 入参: args 页码、横坐标、纵坐标、宽度、行数、列数、预设样式、表头开关、行高模式、纵距、横距、字体标识、字体数据、字号、字色
// 返回: any 文档信息及新表格选中标识, error 错误信息
func (e *businessEngine) insertTable(args []platformValue) (any, error) {
	if len(args) < 12 {
		return nil, fmt.Errorf("missing table insert arguments")
	}
	page := args[0].Int()
	x, y, width := args[1].Float(), args[2].Float(), args[3].Float()
	rows, cols := args[4].Int(), args[5].Int()
	if rows < 1 || cols < 1 {
		return nil, fmt.Errorf("table dimensions must be positive: %dx%d", rows, cols)
	}
	preset := ofdgo.TablePreset(optionalString(args[6]))
	if preset == "" {
		preset = ofdgo.TablePresetGrid
	}
	header := optionalBool(args[7])
	autoHeight := optionalString(args[8]) != "fixed"
	var padV, padH float64
	var hasPadV, hasPadH bool
	if args[9].Type() == platformTypeNumber {
		if v := args[9].Float(); !math.IsInf(v, 0) && v >= 0 {
			padV, hasPadV = v, true
		}
	}
	if args[10].Type() == platformTypeNumber {
		if v := args[10].Float(); !math.IsInf(v, 0) && v >= 0 {
			padH, hasPadH = v, true
		}
	}
	fontID := optionalString(args[11])
	var fontData []byte
	if len(args) > 12 && !isNilValue(args[12]) {
		var err error
		fontData, err = e.bytesFromJS(args[12])
		if err != nil {
			return nil, err
		}
	}
	if fontID == "" && len(fontData) == 0 {
		return nil, fmt.Errorf("table requires a font")
	}
	var size float64
	if len(args) > 13 && args[13].Type() == platformTypeNumber {
		if sizeVal := args[13].Float(); sizeVal > 0 && !math.IsInf(sizeVal, 0) {
			size = sizeVal
		}
	}
	var color string
	if len(args) > 14 {
		if hexColor := optionalString(args[14]); hexColor != "" {
			parsed, err := parseBrowserRGB(hexColor)
			if err != nil {
				return nil, err
			}
			color = parsed
		}
	}
	var id string
	result, err := e.changeObjects(func() error {
		box, err := e.pageBoxFromViewport(page, ofdgo.Box{X: x, Y: y, W: width, H: 10})
		if err != nil {
			return err
		}
		if len(fontData) > 0 {
			fontID, err = e.currentEditor.AddFont(ofdgo.FontFile{Data: fontData}, 0)
			if err != nil {
				return err
			}
		}
		table := ofdgo.NewTable(rows, cols, box.W, ofdgo.TextFormat{Font: fontID, Size: size, Color: color})
		for i := range table.Rows {
			table.Rows[i].AutoHeight = autoHeight
		}
		if hasPadV {
			table.Style.Padding.Top, table.Style.Padding.Bottom = padV, padV
		}
		if hasPadH {
			table.Style.Padding.Left, table.Style.Padding.Right = padH, padH
		}
		if err := table.ApplyPreset(preset, header); err != nil {
			return err
		}
		id, err = e.currentEditor.AddTable(page, ofdgo.Point{X: box.X, Y: box.Y}, table)
		return err
	})
	return tableSelectionResult(result, err, id)
}

// tableAction 执行表格结构、尺寸、清空、粘贴与设置操作
// 入参: args 页码、表格标识、动作名、负载JSON
// 返回: any 文档信息及选中对象, error 错误信息
func (e *businessEngine) tableAction(args []platformValue) (any, error) {
	if len(args) < 3 {
		return nil, fmt.Errorf("missing table action arguments")
	}
	page, id, action := args[0].Int(), args[1].String(), args[2].String()
	if action == "deleteTable" {
		return e.changeObjects(func() error {
			return e.currentEditor.DeleteTable(page, id)
		})
	}
	raw := "{}"
	if len(args) > 3 {
		if value := optionalString(args[3]); value != "" {
			raw = value
		}
	}
	var payload struct {
		Row            int                  `json:"row"`
		Col            int                  `json:"col"`
		StartRow       int                  `json:"startRow"`
		StartCol       int                  `json:"startCol"`
		EndRow         int                  `json:"endRow"`
		EndCol         int                  `json:"endCol"`
		X              float64              `json:"x"`
		Y              float64              `json:"y"`
		Width          float64              `json:"width"`
		Height         float64              `json:"height"`
		KeepTotalWidth bool                 `json:"keepTotalWidth"`
		Rows           int                  `json:"rows"`
		Cols           int                  `json:"cols"`
		AutoHeight     *bool                `json:"autoHeight"`
		PadV           *float64             `json:"padV"`
		PadH           *float64             `json:"padH"`
		Header         *bool                `json:"header"`
		Preset         ofdgo.TablePreset    `json:"preset"`
		Grid           [][]string           `json:"grid"`
		Range          ofdgo.TableCellRange `json:"range"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, err
	}
	if action == "pasteCells" {
		if payload.StartRow < 0 || payload.StartCol < 0 {
			return nil, fmt.Errorf("table paste start (%d,%d) out of range", payload.StartRow, payload.StartCol)
		}
		hasPasteCell := false
		maxRowOffset, maxColOffset := -1, -1
		for dr, line := range payload.Grid {
			if len(line) == 0 {
				continue
			}
			hasPasteCell = true
			maxRowOffset = dr
			if len(line)-1 > maxColOffset {
				maxColOffset = len(line) - 1
			}
		}
		if !hasPasteCell {
			return e.tableNoopResult(page, id)
		}
		if err := e.requireActiveEditor(); err != nil {
			return nil, err
		}
		cur, err := e.currentEditor.Table(page, id)
		if err != nil {
			return nil, err
		}
		if payload.StartRow >= cur.RowCount() || payload.StartCol >= cur.ColCount() {
			return nil, fmt.Errorf("table paste start (%d,%d) out of range", payload.StartRow, payload.StartCol)
		}
		targetRows := max(cur.RowCount(), payload.StartRow+maxRowOffset+1)
		targetCols := max(cur.ColCount(), payload.StartCol+maxColOffset+1)
		if targetRows == cur.RowCount() && targetCols == cur.ColCount() {
			hasWritable := false
			for dr, line := range payload.Grid {
				if len(line) == 0 {
					continue
				}
				tr := payload.StartRow + dr
				for dc := range line {
					if !cur.Cells[tr][payload.StartCol+dc].Covered {
						hasWritable = true
						break
					}
				}
				if hasWritable {
					break
				}
			}
			if !hasWritable {
				return e.tableNoopResult(page, id)
			}
		}
	}
	if action == "settings" {
		if payload.Rows < 0 || payload.Cols < 0 {
			return nil, fmt.Errorf("invalid table dimensions: rows=%d cols=%d", payload.Rows, payload.Cols)
		}
		if payload.Rows == 0 && payload.Cols == 0 && payload.AutoHeight == nil && payload.PadV == nil && payload.PadH == nil && payload.Preset == "" && payload.Header == nil {
			return e.tableNoopResult(page, id)
		}
	}
	result, err := e.changeObjects(func() error {
		switch action {
		case "insertRow":
			return e.currentEditor.InsertTableRow(page, id, payload.Row)
		case "deleteRows":
			return e.currentEditor.DeleteTableRows(page, id, payload.StartRow, payload.EndRow)
		case "insertCol":
			return e.currentEditor.InsertTableColumn(page, id, payload.Col, payload.Width)
		case "deleteCols":
			return e.currentEditor.DeleteTableColumns(page, id, payload.StartCol, payload.EndCol)
		case "merge":
			return e.currentEditor.MergeTableCells(page, id, payload.Range)
		case "split":
			return e.currentEditor.SplitTableCell(page, id, payload.Row, payload.Col)
		case "resizeCol":
			return e.currentEditor.ResizeTableColumn(page, id, payload.Col, payload.Width, payload.KeepTotalWidth)
		case "resizeRow":
			return e.currentEditor.ResizeTableRow(page, id, payload.Row, payload.Height)
		case "resizeTable":
			return e.currentEditor.ResizeTableFrame(page, id, ofdgo.Box{X: payload.X, Y: payload.Y, W: payload.Width, H: payload.Height})
		case "distributeCols":
			return e.currentEditor.DistributeTableColumns(page, id)
		case "distributeRows":
			return e.currentEditor.DistributeTableRows(page, id)
		case "preset":
			header := payload.Header != nil && *payload.Header
			return e.currentEditor.ApplyTablePreset(page, id, payload.Preset, header)
		case "clearCells":
			return e.currentEditor.MutateTable(page, id, func(t *ofdgo.Table) error {
				norm, err := t.ExpandRange(payload.Range)
				if err != nil {
					return err
				}
				for r := norm.StartRow; r <= norm.EndRow; r++ {
					for c := norm.StartCol; c <= norm.EndCol; c++ {
						if !t.Cells[r][c].Covered {
							if err := t.SetCellText(r, c, "", ofdgo.TextFormat{}); err != nil {
								return err
							}
						}
					}
				}
				return nil
			})
		case "pasteCells":
			return e.currentEditor.MutateTable(page, id, func(t *ofdgo.Table) error {
				if payload.StartRow < 0 || payload.StartRow >= t.RowCount() || payload.StartCol < 0 || payload.StartCol >= t.ColCount() {
					return fmt.Errorf("table paste start (%d,%d) out of range", payload.StartRow, payload.StartCol)
				}
				for dr, line := range payload.Grid {
					if len(line) == 0 {
						continue
					}
					tr := payload.StartRow + dr
					for tr >= t.RowCount() {
						if err := t.InsertRow(t.RowCount(), -1); err != nil {
							return err
						}
					}
					for dc, text := range line {
						tc := payload.StartCol + dc
						for tc >= t.ColCount() {
							if err := t.InsertColumn(t.ColCount(), 0); err != nil {
								return err
							}
						}
						if t.Cells[tr][tc].Covered {
							continue
						}
						if err := t.SetCellText(tr, tc, text, ofdgo.TextFormat{}); err != nil {
							return err
						}
					}
				}
				return nil
			})
		case "settings":
			return e.currentEditor.MutateTable(page, id, func(t *ofdgo.Table) error {
				if payload.Rows > 0 {
					for t.RowCount() < payload.Rows {
						if err := t.InsertRow(t.RowCount(), -1); err != nil {
							return err
						}
					}
					if t.RowCount() > payload.Rows {
						if err := t.DeleteRows(payload.Rows, t.RowCount()-1); err != nil {
							return err
						}
					}
				}
				if payload.Cols > 0 {
					for t.ColCount() < payload.Cols {
						if err := t.InsertColumn(t.ColCount(), 0); err != nil {
							return err
						}
					}
					if t.ColCount() > payload.Cols {
						if err := t.DeleteColumns(payload.Cols, t.ColCount()-1); err != nil {
							return err
						}
					}
				}
				if payload.AutoHeight != nil {
					for i := range t.Rows {
						t.Rows[i].AutoHeight = *payload.AutoHeight
					}
				}
				if payload.PadV != nil || payload.PadH != nil {
					if payload.PadV != nil {
						t.Style.Padding.Top, t.Style.Padding.Bottom = *payload.PadV, *payload.PadV
					}
					if payload.PadH != nil {
						t.Style.Padding.Left, t.Style.Padding.Right = *payload.PadH, *payload.PadH
					}
					for r := range t.Cells {
						for c := range t.Cells[r] {
							t.Cells[r][c].Padding = nil
						}
					}
				}
				if payload.Preset != "" {
					header := len(t.Rows) > 0 && t.Rows[0].Header
					if payload.Header != nil {
						header = *payload.Header
					}
					if err := t.ApplyPreset(payload.Preset, header); err != nil {
						return err
					}
				} else if payload.Header != nil && len(t.Rows) > 0 {
					header := *payload.Header
					t.Rows[0].Header = header
					for c := range t.Cells[0] {
						cell := &t.Cells[0][c]
						if cell.Covered {
							continue
						}
						for i := range cell.Content.Runs {
							cell.Content.Runs[i].Format.Bold = header
						}
						if err := t.SetCellRichText(0, c, cell.Content); err != nil {
							return err
						}
					}
				}
				return nil
			})
		default:
			return fmt.Errorf("unsupported table action %q", action)
		}
	})
	return tableSelectionResult(result, err, id)
}

// tableCellRichText 更新单个表格单元格的富文本内容，支持导入新增字体
// 入参: args 页码、表格标识、行索引、列索引、富文本JSON、可选字体集合
// 返回: any 文档信息及表格选区, error 错误信息
func (e *businessEngine) tableCellRichText(args []platformValue) (any, error) {
	if len(args) < 5 {
		return nil, fmt.Errorf("missing table cell rich text arguments")
	}
	value, err := e.readRichText(args[4])
	if err != nil {
		return nil, err
	}
	page, id, row, col := args[0].Int(), args[1].String(), args[2].Int(), args[3].Int()
	result, err := e.changeObjects(func() error {
		if len(args) > 5 {
			if err := e.importRichTextFonts(&value, args[5]); err != nil {
				return err
			}
		}
		return e.currentEditor.SetTableCellRichText(page, id, row, col, value)
	})
	return tableSelectionResult(result, err, id)
}

// styleTableCells 批量修改表格选区单元格的底纹、边框、内边距与垂直对齐
// 入参: args 页码、表格标识、选区JSON、样式JSON
// 返回: any 文档信息及表格选区, error 错误信息
func (e *businessEngine) styleTableCells(args []platformValue) (any, error) {
	if len(args) < 4 {
		return nil, fmt.Errorf("missing table cell style arguments")
	}
	page, id := args[0].Int(), args[1].String()
	var cellRange ofdgo.TableCellRange
	if err := json.Unmarshal([]byte(args[2].String()), &cellRange); err != nil {
		return nil, err
	}
	var raw struct {
		Background  *string                   `json:"background"`
		VAlign      *ofdgo.TableVerticalAlign `json:"valign"`
		BorderScope ofdgo.TableBorderScope    `json:"borderScope"`
		BorderStyle ofdgo.TableBorderStyle    `json:"borderStyle"`
		BorderWidth float64                   `json:"borderWidth"`
		BorderColor string                    `json:"borderColor"`
		Borders     *struct {
			Top    *rawTableBorderSide `json:"top"`
			Right  *rawTableBorderSide `json:"right"`
			Bottom *rawTableBorderSide `json:"bottom"`
			Left   *rawTableBorderSide `json:"left"`
			InnerH *rawTableBorderSide `json:"innerH"`
			InnerV *rawTableBorderSide `json:"innerV"`
		} `json:"borders"`
		Padding *ofdgo.TablePadding `json:"padding"`
	}
	if err := json.Unmarshal([]byte(args[3].String()), &raw); err != nil {
		return nil, err
	}
	update := ofdgo.TableCellStyleUpdate{
		VAlign:      raw.VAlign,
		Padding:     raw.Padding,
		BorderScope: raw.BorderScope,
	}
	if raw.Background != nil {
		bg, err := parseBrowserRGB(*raw.Background)
		if err != nil {
			return nil, err
		}
		update.Background = &bg
	}
	if raw.BorderStyle == ofdgo.TableBorderNone || raw.BorderScope == ofdgo.TableBorderScopeNone {
		if raw.BorderStyle == ofdgo.TableBorderNone {
			update.Border = &ofdgo.TableBorder{Style: ofdgo.TableBorderNone}
		}
	} else if raw.BorderStyle != "" || raw.BorderWidth != 0 || raw.BorderColor != "" {
		bc, err := parseBrowserRGB(raw.BorderColor)
		if err != nil {
			return nil, err
		}
		update.Border = &ofdgo.TableBorder{
			Style: raw.BorderStyle,
			Width: raw.BorderWidth,
			Color: bc,
		}
	}
	if raw.Borders != nil {
		var sides ofdgo.TableBorderSides
		var err error
		if sides.Top, err = parseRawTableBorderSide(raw.Borders.Top); err != nil {
			return nil, err
		}
		if sides.Right, err = parseRawTableBorderSide(raw.Borders.Right); err != nil {
			return nil, err
		}
		if sides.Bottom, err = parseRawTableBorderSide(raw.Borders.Bottom); err != nil {
			return nil, err
		}
		if sides.Left, err = parseRawTableBorderSide(raw.Borders.Left); err != nil {
			return nil, err
		}
		if sides.InnerH, err = parseRawTableBorderSide(raw.Borders.InnerH); err != nil {
			return nil, err
		}
		if sides.InnerV, err = parseRawTableBorderSide(raw.Borders.InnerV); err != nil {
			return nil, err
		}
		if sides.Top != nil || sides.Right != nil || sides.Bottom != nil || sides.Left != nil || sides.InnerH != nil || sides.InnerV != nil {
			update.Borders = &sides
		}
	}
	if update.Background == nil && update.VAlign == nil && update.Padding == nil && update.BorderScope == "" && update.Border == nil && update.Borders == nil {
		return e.tableNoopResult(page, id)
	}
	result, err := e.changeObjects(func() error {
		return e.currentEditor.StyleTableCells(page, id, cellRange, update)
	})
	return tableSelectionResult(result, err, id)
}

// formatTableCells 批量修改表格选区单元格的文字和段落格式
// 入参: args 页码、表格标识、选区JSON、格式JSON、可选字体字节
// 返回: any 文档信息及表格选区, error 错误信息
func (e *businessEngine) formatTableCells(args []platformValue) (any, error) {
	if len(args) < 4 {
		return nil, fmt.Errorf("missing table cell format arguments")
	}
	page, id := args[0].Int(), args[1].String()
	var cellRange ofdgo.TableCellRange
	if err := json.Unmarshal([]byte(args[2].String()), &cellRange); err != nil {
		return nil, err
	}
	var raw struct {
		Font          *string  `json:"font"`
		Size          *float64 `json:"size"`
		Color         *string  `json:"color"`
		Bold          *bool    `json:"bold"`
		Italic        *bool    `json:"italic"`
		Underline     *bool    `json:"underline"`
		Strikeout     *bool    `json:"strikeout"`
		Shadow        *bool    `json:"shadow"`
		Background    *string  `json:"background"`
		Align         *string  `json:"align"`
		LineHeight    *float64 `json:"lineHeight"`
		LetterSpacing *float64 `json:"letterSpacing"`
	}
	if err := json.Unmarshal([]byte(args[3].String()), &raw); err != nil {
		return nil, err
	}
	var fontData []byte
	if len(args) > 4 && !isNilValue(args[4]) {
		var err error
		fontData, err = e.bytesFromJS(args[4])
		if err != nil {
			return nil, err
		}
	}
	if raw.Size != nil && *raw.Size <= 0 {
		return nil, fmt.Errorf("invalid table font size")
	}
	if len(fontData) == 0 && raw.Font != nil && strings.TrimSpace(*raw.Font) == "" {
		return nil, fmt.Errorf("invalid table font")
	}
	if raw.Color != nil && *raw.Color == "" {
		return nil, fmt.Errorf("invalid table text color")
	}
	hasChange := len(fontData) > 0 || raw.Font != nil || raw.Size != nil || raw.Color != nil || raw.Bold != nil || raw.Italic != nil || raw.Underline != nil || raw.Strikeout != nil || raw.Shadow != nil || raw.Background != nil || raw.Align != nil || raw.LineHeight != nil || raw.LetterSpacing != nil
	if !hasChange {
		return e.tableNoopResult(page, id)
	}
	var fontID string
	hasFont := false
	if raw.Font != nil {
		fontID, hasFont = strings.TrimSpace(*raw.Font), true
	}
	var colorValue string
	if raw.Color != nil {
		parsed, err := parseBrowserRGB(*raw.Color)
		if err != nil {
			return nil, err
		}
		colorValue = parsed
	}
	var bgValue string
	if raw.Background != nil {
		parsed, err := parseBrowserRGB(*raw.Background)
		if err != nil {
			return nil, err
		}
		bgValue = parsed
	}
	result, err := e.changeObjects(func() error {
		if len(fontData) > 0 {
			added, err := e.currentEditor.AddFont(ofdgo.FontFile{Data: fontData}, 0)
			if err != nil {
				return err
			}
			fontID, hasFont = added, true
		}
		return e.currentEditor.MutateTable(page, id, func(t *ofdgo.Table) error {
			norm, err := t.ExpandRange(cellRange)
			if err != nil {
				return err
			}
			for r := norm.StartRow; r <= norm.EndRow; r++ {
				for c := norm.StartCol; c <= norm.EndCol; c++ {
					cell := &t.Cells[r][c]
					if cell.Covered {
						continue
					}
					for i := range cell.Content.Runs {
						f := &cell.Content.Runs[i].Format
						if hasFont {
							f.Font = fontID
						}
						if raw.Size != nil {
							f.Size = *raw.Size
						}
						if raw.Color != nil {
							f.Color = colorValue
						}
						if raw.Bold != nil {
							f.Bold = *raw.Bold
						}
						if raw.Italic != nil {
							f.Italic = *raw.Italic
						}
						if raw.Underline != nil {
							f.Underline = *raw.Underline
						}
						if raw.Strikeout != nil {
							f.Strikeout = *raw.Strikeout
						}
						if raw.Shadow != nil {
							f.Shadow = *raw.Shadow
						}
						if raw.Background != nil {
							f.Background = bgValue
						}
					}
					if raw.Align != nil {
						cell.Content.Layout.Align = strings.TrimSpace(*raw.Align)
						for i := range cell.Content.Paragraphs {
							cell.Content.Paragraphs[i].Align = ""
						}
					}
					if raw.LineHeight != nil {
						cell.Content.Layout.LineHeight = *raw.LineHeight
						for i := range cell.Content.Paragraphs {
							cell.Content.Paragraphs[i].LineHeight = nil
						}
					}
					if raw.LetterSpacing != nil {
						cell.Content.Layout.LetterSpacing = *raw.LetterSpacing
						for i := range cell.Content.Paragraphs {
							cell.Content.Paragraphs[i].LetterSpacing = nil
						}
					}
					if err := t.SetCellRichText(r, c, cell.Content); err != nil {
						return err
					}
				}
			}
			return nil
		})
	})
	return tableSelectionResult(result, err, id)
}
