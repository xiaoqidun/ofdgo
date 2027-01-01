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
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
)

// tableTagType 标识表格编辑标引，正文使用标准复合资源和图元
const tableTagType = "OFDGo.Table"

// tableNamespace 标识表格编辑语义的命名空间，版本仅随不兼容的语义变更升级
const tableNamespace = "https://ofdgo.aite.me/ns/table/1"

// tableMetadata 不保存字体编号，以标准主文字对象序号恢复当前文档字体
type tableMetadata struct {
	Version int        `json:"version"`
	Value   Table      `json:"value"`
	Frame   Box        `json:"frame"`
	Extent  Box        `json:"extent"`
	Offset  [2]float64 `json:"offset"`
	Anchors [][]int    `json:"anchors"`
	Digest  string     `json:"digest"`
}

// tableEntry 保存表格标引入口、原始作用域、标引对象标识及延迟报告的损坏诊断
type tableEntry struct {
	index    int
	scopeID  string
	objectID string
	metadata tableMetadata
	err      error
}

// tableIndex 缓存当前文档修订的表格标引，不创建页面预览快照
type tableIndex struct {
	source   *editorSource
	revision uint64
	remaps   map[string]int
	entries  map[string]tableEntry
	hasObj   map[string]bool
	err      error
}

// tableMetadataItem 表示待批量写入表格标引的单条对象记录
type tableMetadataItem struct {
	page    int
	scopeID string
	id      string
	payload []byte
}

// tableEditResult 描述单次表格编辑后的目标模型与锚定边界信息
type tableEditResult struct {
	table        Table
	anchorRight  bool
	anchorBottom bool
	oldWidth     float64
	oldHeight    float64
}

// tableFlowOptions 描述多页续表排版的首页区域、续页区域、表头重复与动态页框计算回调
type tableFlowOptions struct {
	firstBox     Box
	nextBox      Box
	nextPageW    float64
	nextPageH    float64
	repeatHeader bool
	pageBoxFn    func(pageIdx int) (Box, error)
	dryRun       bool
	measuredIn   *tableMeasureCache
	onMeasured   func(*tableMeasureCache)
}

// validTableFlowBox 校验流式续表可用区域的有限性与正尺寸
// 入参: box 表格可用区域
// 返回: bool 是否有效
func validTableFlowBox(box Box) bool {
	return finite(box.X) && finite(box.Y) && finite(box.W) && finite(box.H) && box.W > 0 && box.H > 0
}

// tableCellSpanWidth 计算指定主格覆盖的列总宽度（毫米）
// 入参: t 表格模型, col 起始列, colSpan 列跨度
// 返回: float64 合并格总宽毫米
func tableCellSpanWidth(t Table, col, colSpan int) float64 {
	total := 0.0
	for dc := 0; dc < colSpan && col+dc < len(t.Columns); dc++ {
		total += t.Columns[col+dc].Width
	}
	return total
}

// splitTableCellByHeight 按可用高度将超长表格单元格富文本沿视觉行切分为本页段与续页段
// 入参: e 编辑器, pageIdx 当前零基页码, cell 源单元格, spanW 单元格总宽毫米, availH 单元格可用总高毫米, pad 单元格内边距
// 返回: TableCell 本页单元格, TableCell 续页单元格, bool 是否发生切分, error 排版错误
func splitTableCellByHeight(e *Editor, pageIdx int, cell TableCell, spanW, availH float64, pad TablePadding) (TableCell, TableCell, bool, error) {
	innerW := max(4.0, spanW-pad.Left-pad.Right)
	innerH := availH - pad.Top - pad.Bottom
	if innerH <= 0 || cell.Content.Len() == 0 {
		return cell, TableCell{}, false, nil
	}
	unbind := e.bindPageIndex(pageIdx)
	lRes, err := e.layoutRichText(cell.Content, innerW)
	unbind()
	if err != nil {
		return cell, TableCell{}, false, err
	}
	frameH := lRes.bounds.Y + lRes.bounds.H - min(0, lRes.bounds.Y)
	if frameH <= innerH+0.05 || len(lRes.lines) < 2 {
		return cell, TableCell{}, false, nil
	}
	fitLines := 0
	for _, ln := range lRes.lines {
		if ln.bottom <= innerH+0.05 {
			fitLines++
		} else {
			break
		}
	}
	if fitLines == 0 {
		fitLines = 1
	}
	if fitLines >= len(lRes.lines) {
		return cell, TableCell{}, false, nil
	}
	splitPos := lRes.lines[fitLines-1].end
	totalRunes := cell.Content.Len()
	tailStart, dropIndent := richTextSplitPoint(cell.Content, splitPos)
	if splitPos <= 0 || tailStart >= totalRunes {
		return cell, TableCell{}, false, nil
	}
	head := cloneTableCell(cell)
	head.Content = sliceRichText(cell.Content, 0, splitPos, false)
	tail := cloneTableCell(cell)
	tail.Content = sliceRichText(cell.Content, tailStart, totalRunes, dropIndent)
	return head, tail, true, nil
}

// splitOversizedTableRow 将超高单行（不含跨行合并）拆分为本页行与插在后方的续页行，避免单行文本冲出页底
// 入参: e 编辑器, pageIdx 当前页码, t 表格指针, owners 单元格归属网格, rowIdx 目标行号, availH 本页可用高毫米
// 返回: bool 是否拆分成功, error 排版错误
func splitOversizedTableRow(e *Editor, pageIdx int, t *Table, owners tableOwnerGrid, rowIdx int, availH float64) (bool, error) {
	cols := len(t.Columns)
	for c := range cols {
		cell := t.Cells[rowIdx][c]
		if cell.RowSpan > 1 {
			return false, nil
		}
		if cell.Covered {
			if or, _, ok := owners.at(rowIdx, c); !ok || or < rowIdx {
				return false, nil
			}
		}
	}
	headRow := make([]TableCell, cols)
	tailRow := make([]TableCell, cols)
	didSplit := false
	for c := range cols {
		if headRow[c].Covered {
			continue
		}
		src := t.Cells[rowIdx][c]
		if src.Covered {
			headRow[c] = TableCell{Covered: true}
			tailRow[c] = TableCell{Covered: true}
			continue
		}
		_, cs := cellSpan(src)
		spanW := tableCellSpanWidth(*t, c, cs)
		pad := t.effectivePadding(src)
		head, tail, ok, err := splitTableCellByHeight(e, pageIdx, src, spanW, availH, pad)
		if err != nil {
			return false, err
		}
		if ok {
			didSplit = true
			headRow[c] = head
			tailRow[c] = tail
		} else {
			headRow[c] = cloneTableCell(src)
			emptyTail := newEmptyTableCell(cellDefaultFormat(src))
			emptyTail.ColSpan = cs
			emptyTail.RowSpan = 1
			emptyTail.Background = src.Background
			emptyTail.VAlign = src.VAlign
			emptyTail.Padding = cloneTablePadding(src.Padding)
			emptyTail.Borders = cloneTableBorders(src.Borders)
			tailRow[c] = emptyTail
		}
		for dc := 1; dc < cs && c+dc < cols; dc++ {
			headRow[c+dc] = TableCell{Covered: true}
			tailRow[c+dc] = TableCell{Covered: true}
		}
	}
	if !didSplit {
		return false, nil
	}
	contMeta := t.Rows[rowIdx]
	contMeta.AutoHeight = true
	contMeta.Height = 0
	newRows := make([]TableRow, 0, len(t.Rows)+1)
	newRows = append(newRows, t.Rows[:rowIdx+1]...)
	newRows = append(newRows, contMeta)
	newRows = append(newRows, t.Rows[rowIdx+1:]...)
	t.Rows = newRows
	t.Cells[rowIdx] = headRow
	newCells := make([][]TableCell, 0, len(t.Cells)+1)
	newCells = append(newCells, t.Cells[:rowIdx+1]...)
	newCells = append(newCells, tailRow)
	newCells = append(newCells, t.Cells[rowIdx+1:]...)
	t.Cells = newCells
	return true, nil
}

// tablePlacement 根据逻辑坐标与负向偏移计算标准复合对象边界和变换矩阵
// 入参: meta 表格标引元数据, matrix 逻辑坐标到页面变换
// 返回: CompositeObject 组合对象几何定位
func tablePlacement(meta tableMetadata, matrix Matrix) CompositeObject {
	matrix = matrix.Multiply(TranslationMatrix(-meta.Offset[0], -meta.Offset[1]))
	box := matrix.TransformBox(meta.Extent)
	return CompositeObject{Boundary: editorBoxString(box), CTM: TranslationMatrix(-box.X, -box.Y).Multiply(matrix).String()}
}

// cloneTableMetadata 零反射深拷贝表格标引元数据
// 入参: meta 源表格标引元数据
// 返回: tableMetadata 独立副本
func cloneTableMetadata(meta tableMetadata) tableMetadata {
	out := tableMetadata{
		Version: meta.Version,
		Value:   meta.Value.Clone(),
		Frame:   meta.Frame,
		Extent:  meta.Extent,
		Offset:  meta.Offset,
		Digest:  meta.Digest,
	}
	if meta.Anchors != nil {
		out.Anchors = make([][]int, len(meta.Anchors))
		for i := range meta.Anchors {
			out.Anchors[i] = slices.Clone(meta.Anchors[i])
		}
	}
	return out
}

// tableMetadataFontSafe 核对表格标引JSON不包含字体资源编号、覆盖格内容或未知字段
// 入参: value 表格标引JSON文本
// 返回: bool 是否可安全由标准图元统计字体引用
func tableMetadataFontSafe(value string) bool {
	var meta tableMetadata
	decoder := json.NewDecoder(bytes.NewBufferString(value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&meta); err != nil {
		return false
	}
	if decoder.Decode(new(any)) != io.EOF || meta.Version != 1 || len(meta.Digest) != 64 {
		return false
	}
	if !tableGridValid(meta.Value) {
		return false
	}
	for r := range meta.Value.Cells {
		for c := range meta.Value.Cells[r] {
			if meta.Value.Cells[r][c].Covered {
				if len(meta.Value.Cells[r][c].Content.Runs) != 0 {
					return false
				}
				continue
			}
			for i := range meta.Value.Cells[r][c].Content.Runs {
				if meta.Value.Cells[r][c].Content.Runs[i].Format.Font != "" {
					return false
				}
				meta.Value.Cells[r][c].Content.Runs[i].Format.Font = "1"
			}
		}
	}
	return meta.Value.Validate() == nil
}

// parseTableMetadata 解码并校验单条表格语义JSON，提前拦截畸形网格维度
// 入参: text 原始JSON文本, meta 输出结构指针
// 返回: error 解码或字段校验错误
func parseTableMetadata(text string, meta *tableMetadata) error {
	if err := json.Unmarshal([]byte(text), meta); err != nil {
		return err
	}
	if meta.Version != 1 || meta.Frame.X != 0 || meta.Frame.Y != 0 || !finite(meta.Frame.W) || !finite(meta.Frame.H) || meta.Frame.W <= 0 || meta.Frame.H <= 0 || len(meta.Digest) != 64 {
		return fmt.Errorf("invalid table metadata version or frame")
	}
	if meta.Extent.X != 0 || meta.Extent.Y != 0 || !finite(meta.Extent.W) || !finite(meta.Extent.H) || meta.Extent.W <= 0 || meta.Extent.H <= 0 || !finite(meta.Offset[0]) || !finite(meta.Offset[1]) || meta.Offset[0] < 0 || meta.Offset[1] < 0 || meta.Offset[0] > meta.Extent.W || meta.Offset[1] > meta.Extent.H {
		return fmt.Errorf("invalid table metadata extent")
	}
	if !tableGridValid(meta.Value) {
		return fmt.Errorf("invalid table metadata grid")
	}
	masters := tableMasterCoords(meta.Value)
	if len(masters) == 0 || len(meta.Anchors) != len(masters) {
		return fmt.Errorf("invalid table metadata anchors")
	}
	return nil
}

// splitTableObjectPath 拆分表格对象路径为顶层对象或父复合路径与成员序号
// 入参: path 目标对象路径
// 返回: ObjectPath 父复合路径, int 成员序号, bool 是否为复合路径, error 无效路径返回ErrNotTable
func splitTableObjectPath(path ObjectPath) (ObjectPath, int, bool, error) {
	if path.Signature != "" {
		return ObjectPath{}, 0, false, ErrNotTable
	}
	if len(path.Children) == 0 {
		if path.Template != "" || path.Annotation != "" {
			return ObjectPath{}, 0, false, ErrNotTable
		}
		return ObjectPath{}, 0, false, nil
	}
	last := len(path.Children) - 1
	parent := ObjectPath{ID: path.ID, Template: path.Template, Annotation: path.Annotation, Children: path.Children[:last]}
	return parent, path.Children[last], true, nil
}

// LayoutTable 测量表格排版后的行列尺寸与单元格几何，不修改文档或编辑历史
// 入参: table 表格模型
// 返回: TableLayout 排版几何, error 校验或排版错误
func (e *Editor) LayoutTable(table Table) (TableLayout, error) {
	result, err := e.layoutTable(table)
	if err != nil {
		return TableLayout{}, err
	}
	return result.layout, nil
}

// AddTable 原子添加标准表格及持久化编辑标引，成功时只产生一条撤销历史
// 入参: page 零基页面索引, pos 表格左上角页面坐标（毫米）, table 表格模型
// 返回: string 表格复合对象标识, error 排版、资源或持久化错误
func (e *Editor) AddTable(page int, pos Point, table Table) (string, error) {
	var id string
	err := e.Transaction(func(e *Editor) error {
		if _, err := e.page(page); err != nil {
			return err
		}
		if !finite(pos.X) || !finite(pos.Y) {
			return fmt.Errorf("invalid table position")
		}
		defer e.bindPageIndex(page)()
		object, meta, err := e.prepareTable(pos, table)
		if err != nil {
			return err
		}
		id, err = e.AddObject(page, object)
		if err != nil {
			return err
		}
		return e.putTableMetadata(page, id, meta, -1)
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// AddTableFlow 按给定区域高度自动按行分页插入多页续表，自动重复表头行并按需新增后续页
// 入参: startPage 起始零基页面索引, box 每页表格可用区域（毫米）, table 完整表格模型
// 返回: []TablePlacement 各页落地表格位置及行范围, error 校验、分页或提交错误
func (e *Editor) AddTableFlow(startPage int, box Box, table Table) ([]TablePlacement, error) {
	return e.addTableFlowBoxes(context.Background(), startPage, table, tableFlowOptions{
		firstBox:     box,
		nextBox:      box,
		repeatHeader: true,
	})
}

// CompositeTableSnapshot 利用已展开的复合成员快速识别表格并构建模型、局部逻辑框、页面变换及网格几何
// 入参: page 零基页面索引, member 复合成员快照
// 返回: Table 独立表格模型, Box 局部逻辑框, Matrix 逻辑坐标到页面变换, TableLayout 网格几何, error 识别或排版错误
func (e *Editor) CompositeTableSnapshot(page int, member CompositeMember) (Table, Box, Matrix, TableLayout, error) {
	return e.tableSnapshotFromMember(page, member.templateID, member)
}

// Table 读取指定对象的独立结构化表格副本，非表格返回ErrNotTable，摘要不匹配时拒绝覆盖
// 入参: page 零基页面索引, id 对象标识
// 返回: Table 独立表格模型, error 识别或校验错误
func (e *Editor) Table(page int, id string) (Table, error) {
	return e.TableAt(page, ObjectPath{ID: id})
}

// TableAt 按完整对象路径读取独立结构化表格副本，支持顶层、模板页及复合对象内表格
// 入参: page 零基页面索引, path 目标对象路径
// 返回: Table 独立表格模型, error 识别或校验错误
func (e *Editor) TableAt(page int, path ObjectPath) (Table, error) {
	parent, index, composite, err := splitTableObjectPath(path)
	if err != nil {
		return Table{}, err
	}
	if !composite {
		defer e.bindPageIndex(page)()
		_, _, table, err := e.loadTableObject(page, path.ID)
		return table, err
	}
	member, err := e.CompositeObject(page, parent, index)
	if err != nil {
		return Table{}, err
	}
	if member.Object.Type != "CompositeObject" || member.Object.CompositeObject == nil {
		return Table{}, ErrNotTable
	}
	tplID := memberTemplateID(member, path)
	entry, matchedTpl, err := e.tableEntryAt(page, tplID, editorObjectID(member.Object))
	if err != nil {
		return Table{}, err
	}
	if len(member.pageScope) > 0 {
		prev := e.pageScope
		e.pageScope = member.pageScope
		defer func() { e.pageScope = prev }()
	} else {
		scopeTpl := tplID
		if scopeTpl == "" {
			scopeTpl = matchedTpl
		}
		restore, err := e.bindObjectPathScope(context.Background(), page, ObjectPath{Template: scopeTpl})
		if err != nil {
			return Table{}, err
		}
		defer restore()
	}
	return e.decodeTableEntry(member.Object, entry)
}

// TableSnapshot 一次性读取表格模型、局部逻辑框、页面变换矩阵及完整网格排版几何
// 入参: page 零基页面索引, id 对象标识
// 返回: Table 独立表格模型, Box 局部逻辑框, Matrix 逻辑坐标到页面变换, TableLayout 网格几何, error 识别或排版错误
func (e *Editor) TableSnapshot(page int, id string) (Table, Box, Matrix, TableLayout, error) {
	return e.TableSnapshotAt(page, ObjectPath{ID: id})
}

// TableSnapshotAt 按完整对象路径读取表格模型、局部逻辑框、页面变换矩阵及完整网格排版几何
// 入参: page 零基页面索引, path 目标对象路径
// 返回: Table 独立表格模型, Box 局部逻辑框, Matrix 逻辑坐标到页面变换, TableLayout 网格几何, error 识别或排版错误
func (e *Editor) TableSnapshotAt(page int, path ObjectPath) (Table, Box, Matrix, TableLayout, error) {
	parent, index, composite, err := splitTableObjectPath(path)
	if err != nil {
		return Table{}, Box{}, Matrix{}, TableLayout{}, err
	}
	if !composite {
		defer e.bindPageIndex(page)()
		object, entry, table, err := e.loadTableObject(page, path.ID)
		if err != nil {
			return Table{}, Box{}, Matrix{}, TableLayout{}, err
		}
		unit := object.CompositeObject
		box, err := creationBox(unit.Boundary)
		if err != nil {
			return Table{}, Box{}, Matrix{}, TableLayout{}, err
		}
		matrix := TranslationMatrix(box.X, box.Y).Multiply(NewMatrix(unit.CTM)).Multiply(TranslationMatrix(entry.metadata.Offset[0], entry.metadata.Offset[1]))
		layout, err := e.LayoutTable(table)
		if err != nil {
			return Table{}, Box{}, Matrix{}, TableLayout{}, err
		}
		return table, Box{W: layout.Width, H: layout.Height}, matrix, layout, nil
	}
	member, err := e.CompositeObject(page, parent, index)
	if err != nil {
		return Table{}, Box{}, Matrix{}, TableLayout{}, err
	}
	return e.tableSnapshotFromMember(page, memberTemplateID(member, path), member)
}

// TableFrame 返回表格局部逻辑框、页面变换矩阵及完整网格排版几何
// 入参: page 零基页面索引, id 对象标识
// 返回: Box 局部逻辑框, Matrix 逻辑坐标到页面变换, TableLayout 网格几何, error 识别或排版错误
func (e *Editor) TableFrame(page int, id string) (Box, Matrix, TableLayout, error) {
	return e.TableFrameAt(page, ObjectPath{ID: id})
}

// TableFrameAt 按完整对象路径返回表格局部逻辑框、页面变换矩阵及完整网格排版几何
// 入参: page 零基页面索引, path 目标对象路径
// 返回: Box 局部逻辑框, Matrix 逻辑坐标到页面变换, TableLayout 网格几何, error 识别或排版错误
func (e *Editor) TableFrameAt(page int, path ObjectPath) (Box, Matrix, TableLayout, error) {
	_, frame, matrix, layout, err := e.TableSnapshotAt(page, path)
	return frame, matrix, layout, err
}

// UpdateTable 原子替换表格内容与结构，保留对象标识和页面位置变换
// 入参: page 零基页面索引, id 对象标识, table 更新后的完整表格
// 返回: error 识别、排版或提交错误
func (e *Editor) UpdateTable(page int, id string, table Table) error {
	return e.UpdateTableAt(page, ObjectPath{ID: id}, table)
}

// UpdateTableAt 按完整对象路径原子替换表格内容与结构，保留容器位置变换并支持撤销重做
// 入参: page 零基页面索引, path 目标对象路径, table 更新后的完整表格
// 返回: error 识别、排版或提交错误
func (e *Editor) UpdateTableAt(page int, path ObjectPath, table Table) error {
	return e.editTableAt(page, path, func(Table, tableEntry) (tableEditResult, error) {
		return tableEditResult{table: table}, nil
	})
}

// DeleteTable 原子删除表格及其内部标引，不删除其他实例共享的资源
// 入参: page 零基页面索引, id 对象标识
// 返回: error 识别或删除错误
func (e *Editor) DeleteTable(page int, id string) error {
	return e.DeleteTableAt(page, ObjectPath{ID: id})
}

// DeleteTableAt 按完整对象路径原子删除表格及其内部标引，不删除其他实例共享的资源
// 入参: page 零基页面索引, path 目标对象路径
// 返回: error 识别或删除错误
func (e *Editor) DeleteTableAt(page int, path ObjectPath) error {
	return e.Transaction(func(e *Editor) error {
		parent, index, composite, err := splitTableObjectPath(path)
		if err != nil {
			return err
		}
		if !composite {
			defer e.bindPageIndex(page)()
			_, entry, _, err := e.loadTableObject(page, path.ID)
			if err != nil {
				return err
			}
			if err := e.deleteTableMetadataScope(page, "", path.ID, entry); err != nil {
				return err
			}
			return e.DeleteObject(page, path.ID)
		}
		objID, tplID, entry, err := func() (string, string, tableEntry, error) {
			member, err := e.CompositeObject(page, parent, index)
			if err != nil {
				return "", "", tableEntry{}, err
			}
			if member.Object.Type != "CompositeObject" || member.Object.CompositeObject == nil {
				return "", "", tableEntry{}, ErrNotTable
			}
			id := editorObjectID(member.Object)
			tpl := memberTemplateID(member, path)
			entry, matchedTpl, err := e.tableEntryAt(page, tpl, id)
			if err != nil {
				return "", "", tableEntry{}, err
			}
			if len(member.pageScope) > 0 {
				prev := e.pageScope
				e.pageScope = member.pageScope
				defer func() { e.pageScope = prev }()
			} else {
				scopeTpl := tpl
				if scopeTpl == "" {
					scopeTpl = matchedTpl
				}
				restore, err := e.bindObjectPathScope(context.Background(), page, ObjectPath{Template: scopeTpl})
				if err != nil {
					return "", "", tableEntry{}, err
				}
				defer restore()
			}
			if _, err := e.decodeTableEntry(member.Object, entry); err != nil {
				return "", "", tableEntry{}, err
			}
			return id, tpl, entry, nil
		}()
		if err != nil {
			return err
		}
		if err := e.deleteTableMetadataScope(page, tplID, objID, entry); err != nil {
			return err
		}
		return e.DeleteCompositeObjects(page, parent, []int{index})
	})
}

// MutateTable 原子读取并修改指定表格，闭包的全部修改合并为单条撤销历史
// 入参: page 零基页面索引, id 对象标识, fn 表格变更回调
// 返回: error 识别、回调、排版或提交错误
func (e *Editor) MutateTable(page int, id string, fn func(*Table) error) error {
	return e.MutateTableAt(page, ObjectPath{ID: id}, fn)
}

// MutateTableAt 按完整对象路径原子读取并修改表格，闭包的全部修改合并为单条撤销历史
// 入参: page 零基页面索引, path 目标对象路径, fn 表格变更回调
// 返回: error 识别、回调、排版或提交错误
func (e *Editor) MutateTableAt(page int, path ObjectPath, fn func(*Table) error) error {
	return e.editTableAt(page, path, func(table Table, _ tableEntry) (tableEditResult, error) {
		if err := fn(&table); err != nil {
			return tableEditResult{}, err
		}
		return tableEditResult{table: table}, nil
	})
}

// InsertTableRow 在指定索引插入新行
// 入参: page 零基页面索引, id 表格标识, index 插入位置
// 返回: error 操作错误
func (e *Editor) InsertTableRow(page int, id string, index int) error {
	return e.InsertTableRowAt(page, ObjectPath{ID: id}, index)
}

// InsertTableRowAt 在指定路径表格的给定索引插入新行
// 入参: page 零基页面索引, path 表格对象路径, index 插入位置
// 返回: error 操作错误
func (e *Editor) InsertTableRowAt(page int, path ObjectPath, index int) error {
	return e.MutateTableAt(page, path, func(t *Table) error {
		return t.InsertRow(index, -1)
	})
}

// DeleteTableRows 删除指定闭区间行
// 入参: page 零基页面索引, id 表格标识, start 起始行, end 结束行
// 返回: error 操作错误
func (e *Editor) DeleteTableRows(page int, id string, start, end int) error {
	return e.DeleteTableRowsAt(page, ObjectPath{ID: id}, start, end)
}

// DeleteTableRowsAt 删除指定路径表格的闭区间行
// 入参: page 零基页面索引, path 表格对象路径, start 起始行, end 结束行
// 返回: error 操作错误
func (e *Editor) DeleteTableRowsAt(page int, path ObjectPath, start, end int) error {
	return e.MutateTableAt(page, path, func(t *Table) error {
		return t.DeleteRows(start, end)
	})
}

// InsertTableColumn 在指定索引插入新列，width<=0时自动均分
// 入参: page 零基页面索引, id 表格标识, index 插入位置, width 列宽（毫米）
// 返回: error 操作错误
func (e *Editor) InsertTableColumn(page int, id string, index int, width float64) error {
	return e.InsertTableColumnAt(page, ObjectPath{ID: id}, index, width)
}

// InsertTableColumnAt 在指定路径表格的给定索引插入新列，width<=0时自动均分
// 入参: page 零基页面索引, path 表格对象路径, index 插入位置, width 列宽（毫米）
// 返回: error 操作错误
func (e *Editor) InsertTableColumnAt(page int, path ObjectPath, index int, width float64) error {
	return e.MutateTableAt(page, path, func(t *Table) error {
		return t.InsertColumn(index, width)
	})
}

// DeleteTableColumns 删除指定闭区间列
// 入参: page 零基页面索引, id 表格标识, start 起始列, end 结束列
// 返回: error 操作错误
func (e *Editor) DeleteTableColumns(page int, id string, start, end int) error {
	return e.DeleteTableColumnsAt(page, ObjectPath{ID: id}, start, end)
}

// DeleteTableColumnsAt 删除指定路径表格的闭区间列
// 入参: page 零基页面索引, path 表格对象路径, start 起始列, end 结束列
// 返回: error 操作错误
func (e *Editor) DeleteTableColumnsAt(page int, path ObjectPath, start, end int) error {
	return e.MutateTableAt(page, path, func(t *Table) error {
		return t.DeleteColumns(start, end)
	})
}

// MergeTableCells 合并选区单元格
// 入参: page 零基页面索引, id 表格标识, r 单元格选区
// 返回: error 操作错误
func (e *Editor) MergeTableCells(page int, id string, r TableCellRange) error {
	return e.MergeTableCellsAt(page, ObjectPath{ID: id}, r)
}

// MergeTableCellsAt 合并指定路径表格的选区单元格
// 入参: page 零基页面索引, path 表格对象路径, r 单元格选区
// 返回: error 操作错误
func (e *Editor) MergeTableCellsAt(page int, path ObjectPath, r TableCellRange) error {
	return e.MutateTableAt(page, path, func(t *Table) error {
		return t.MergeCells(r)
	})
}

// SplitTableCell 拆分合并单元格
// 入参: page 零基页面索引, id 表格标识, row 行索引, col 列索引
// 返回: error 操作错误
func (e *Editor) SplitTableCell(page int, id string, row, col int) error {
	return e.SplitTableCellAt(page, ObjectPath{ID: id}, row, col)
}

// SplitTableCellAt 拆分指定路径表格的合并单元格
// 入参: page 零基页面索引, path 表格对象路径, row 行索引, col 列索引
// 返回: error 操作错误
func (e *Editor) SplitTableCellAt(page int, path ObjectPath, row, col int) error {
	return e.MutateTableAt(page, path, func(t *Table) error {
		return t.SplitCell(row, col)
	})
}

// ResizeTableColumn 调整表格指定列宽
// 入参: page 零基页面索引, id 表格标识, col 列索引, width 目标宽度（毫米）, keepTotalWidth 是否锁定总宽
// 返回: error 操作错误
func (e *Editor) ResizeTableColumn(page int, id string, col int, width float64, keepTotalWidth bool) error {
	return e.ResizeTableColumnAt(page, ObjectPath{ID: id}, col, width, keepTotalWidth)
}

// ResizeTableColumnAt 调整指定路径表格的列宽
// 入参: page 零基页面索引, path 表格对象路径, col 列索引, width 目标宽度（毫米）, keepTotalWidth 是否锁定总宽
// 返回: error 操作错误
func (e *Editor) ResizeTableColumnAt(page int, path ObjectPath, col int, width float64, keepTotalWidth bool) error {
	return e.MutateTableAt(page, path, func(t *Table) error {
		return t.ResizeColumn(col, width, keepTotalWidth)
	})
}

// ResizeTableRow 调整表格指定行高，目标低于当前排版高度时自动关闭该行自动行高
// 入参: page 零基页面索引, id 表格标识, row 行索引, height 目标高度（毫米）
// 返回: error 操作错误
func (e *Editor) ResizeTableRow(page int, id string, row int, height float64) error {
	return e.ResizeTableRowAt(page, ObjectPath{ID: id}, row, height)
}

// ResizeTableRowAt 调整指定路径表格的行高，目标低于当前排版高度时自动关闭该行自动行高
// 入参: page 零基页面索引, path 表格对象路径, row 行索引, height 目标高度（毫米）
// 返回: error 操作错误
func (e *Editor) ResizeTableRowAt(page int, path ObjectPath, row int, height float64) error {
	if !finite(height) || height < defaultTableMinRowHeight {
		return fmt.Errorf("invalid table row resize")
	}
	return e.editTableAt(page, path, func(table Table, _ tableEntry) (tableEditResult, error) {
		if row < 0 || row >= len(table.Rows) {
			return tableEditResult{}, fmt.Errorf("invalid table row resize")
		}
		if table.Rows[row].AutoHeight {
			oldLayout, err := e.LayoutTable(table)
			if err != nil {
				return tableEditResult{}, err
			}
			if height < oldLayout.RowHeights[row] {
				table.Rows[row].AutoHeight = false
			}
		}
		table.Rows[row].Height = height
		return tableEditResult{table: table}, nil
	})
}

// ResizeTable 按目标总宽总高等比缩放表格列宽和行高，保持文字与边框清晰不变形
// 入参: page 零基页面索引, id 表格标识, width 目标总宽（<=0保持）, height 目标总高（<=0保持）
// 返回: error 操作错误
func (e *Editor) ResizeTable(page int, id string, width, height float64) error {
	return e.ResizeTableAt(page, ObjectPath{ID: id}, width, height)
}

// ResizeTableAt 按目标总宽总高等比缩放指定路径表格的列宽和行高，保持文字与边框清晰不变形
// 入参: page 零基页面索引, path 表格对象路径, width 目标总宽（<=0保持）, height 目标总高（<=0保持）
// 返回: error 操作错误
func (e *Editor) ResizeTableAt(page int, path ObjectPath, width, height float64) error {
	return e.ResizeTableFrameAt(page, path, Box{W: width, H: height})
}

// ResizeTableFrame 按表格局部目标框缩放列宽和行高，局部X/Y非零时自动锚定对侧右边界或底边界
// 入参: page 零基页面索引, id 表格标识, local 局部坐标系目标框（W/H<=0保持）
// 返回: error 参数校验、识别或提交错误
func (e *Editor) ResizeTableFrame(page int, id string, local Box) error {
	return e.ResizeTableFrameAt(page, ObjectPath{ID: id}, local)
}

// ResizeTableFrameAt 按表格局部目标框缩放指定路径表格的列宽和行高，局部X/Y非零时自动锚定对侧右边界或底边界
// 入参: page 零基页面索引, path 表格对象路径, local 局部坐标系目标框（W/H<=0保持）
// 返回: error 参数校验、识别或提交错误
func (e *Editor) ResizeTableFrameAt(page int, path ObjectPath, local Box) error {
	if !finite(local.X) || !finite(local.Y) || !finite(local.W) || !finite(local.H) {
		return fmt.Errorf("invalid table resize frame")
	}
	return e.editTableAt(page, path, func(table Table, entry tableEntry) (tableEditResult, error) {
		oldWidth, oldHeight := table.TotalWidth(), entry.metadata.Frame.H
		var oldRowHeights []float64
		if local.H > 0 {
			oldLayout, err := e.LayoutTable(table)
			if err != nil {
				return tableEditResult{}, err
			}
			oldWidth, oldHeight, oldRowHeights = oldLayout.Width, oldLayout.Height, oldLayout.RowHeights
		}
		if local.W > 0 && oldWidth > 0 {
			ratio := local.W / oldWidth
			for i := range table.Columns {
				table.Columns[i].Width = max(defaultTableMinColWidth, table.Columns[i].Width*ratio)
			}
		}
		if local.H > 0 && oldHeight > 0 {
			ratio := local.H / oldHeight
			compress := local.H < oldHeight
			for i := range table.Rows {
				nextH := max(defaultTableMinRowHeight, oldRowHeights[i]*ratio)
				if compress && nextH < oldRowHeights[i] {
					table.Rows[i].AutoHeight = false
				}
				table.Rows[i].Height = nextH
			}
		}
		return tableEditResult{
			table:        table,
			anchorRight:  local.X != 0,
			anchorBottom: local.Y != 0,
			oldWidth:     oldWidth,
			oldHeight:    oldHeight,
		}, nil
	})
}

// DistributeTableColumns 均分表格所有列宽
// 入参: page 零基页面索引, id 表格标识
// 返回: error 操作错误
func (e *Editor) DistributeTableColumns(page int, id string) error {
	return e.DistributeTableColumnsAt(page, ObjectPath{ID: id})
}

// DistributeTableColumnsAt 均分指定路径表格的所有列宽
// 入参: page 零基页面索引, path 表格对象路径
// 返回: error 操作错误
func (e *Editor) DistributeTableColumnsAt(page int, path ObjectPath) error {
	return e.MutateTableAt(page, path, func(t *Table) error {
		return t.DistributeColumns()
	})
}

// DistributeTableRows 均分表格所有行高
// 入参: page 零基页面索引, id 表格标识
// 返回: error 操作错误
func (e *Editor) DistributeTableRows(page int, id string) error {
	return e.DistributeTableRowsAt(page, ObjectPath{ID: id})
}

// DistributeTableRowsAt 均分指定路径表格的所有行高
// 入参: page 零基页面索引, path 表格对象路径
// 返回: error 操作错误
func (e *Editor) DistributeTableRowsAt(page int, path ObjectPath) error {
	return e.MutateTableAt(page, path, func(t *Table) error {
		return t.DistributeRows()
	})
}

// SetTableCellRichText 更新单个单元格的富文本内容
// 入参: page 零基页面索引, id 表格标识, row 行索引, col 列索引, value 富文本
// 返回: error 操作错误
func (e *Editor) SetTableCellRichText(page int, id string, row, col int, value RichText) error {
	return e.SetTableCellRichTextAt(page, ObjectPath{ID: id}, row, col, value)
}

// SetTableCellRichTextAt 更新指定路径表格的单个单元格富文本内容
// 入参: page 零基页面索引, path 表格对象路径, row 行索引, col 列索引, value 富文本
// 返回: error 操作错误
func (e *Editor) SetTableCellRichTextAt(page int, path ObjectPath, row, col int, value RichText) error {
	return e.MutateTableAt(page, path, func(t *Table) error {
		return t.SetCellRichText(row, col, value)
	})
}

// StyleTableCells 批量设置表格选区单元格样式
// 入参: page 零基页面索引, id 表格标识, r 单元格选区, update 样式更新项
// 返回: error 操作错误
func (e *Editor) StyleTableCells(page int, id string, r TableCellRange, update TableCellStyleUpdate) error {
	return e.StyleTableCellsAt(page, ObjectPath{ID: id}, r, update)
}

// StyleTableCellsAt 批量设置指定路径表格的选区单元格样式
// 入参: page 零基页面索引, path 表格对象路径, r 单元格选区, update 样式更新项
// 返回: error 操作错误
func (e *Editor) StyleTableCellsAt(page int, path ObjectPath, r TableCellRange, update TableCellStyleUpdate) error {
	return e.MutateTableAt(page, path, func(t *Table) error {
		return t.ApplyCellStyle(r, update)
	})
}

// ApplyTablePreset 应用表格预设样式
// 入参: page 零基页面索引, id 表格标识, preset 预设名称, header 是否启用表头行
// 返回: error 操作错误
func (e *Editor) ApplyTablePreset(page int, id string, preset TablePreset, header bool) error {
	return e.ApplyTablePresetAt(page, ObjectPath{ID: id}, preset, header)
}

// ApplyTablePresetAt 为指定路径表格应用预设样式
// 入参: page 零基页面索引, path 表格对象路径, preset 预设名称, header 是否启用表头行
// 返回: error 操作错误
func (e *Editor) ApplyTablePresetAt(page int, path ObjectPath, preset TablePreset, header bool) error {
	return e.MutateTableAt(page, path, func(t *Table) error {
		return t.ApplyPreset(preset, header)
	})
}

// addTableFlowBoxes 按首页与续页动态可用区域自动分页插入多页续表，支持多级表头重复、超高单行拆页及跨页合并格续文
// 入参: ctx 取消Context, startPage 起始零基页面索引, table 完整表格模型, opts 分页与页框选项
// 返回: []TablePlacement 各页落地表格位置及行范围, error 校验、分页或提交错误
func (e *Editor) addTableFlowBoxes(ctx context.Context, startPage int, table Table, opts tableFlowOptions) ([]TablePlacement, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	firstBox, nextBox := opts.firstBox, opts.nextBox
	if !validTableFlowBox(firstBox) || !validTableFlowBox(nextBox) {
		return nil, fmt.Errorf("invalid table flow box")
	}
	run := func(e *Editor) ([]TablePlacement, error) {
		if !opts.dryRun {
			if _, err := e.page(startPage); err != nil {
				return nil, err
			}
		} else if startPage < 0 {
			return nil, fmt.Errorf("page index %d out of range", startPage)
		}
		if err := table.Validate(); err != nil {
			return nil, err
		}
		work := table.Clone()
		scaleTableToWidth := func(targetW float64) {
			if total := work.TotalWidth(); total > 0 && math.Abs(total-targetW) > 0.05 {
				ratio := targetW / total
				for i := range work.Columns {
					work.Columns[i].Width = max(defaultTableMinColWidth, work.Columns[i].Width*ratio)
				}
			}
		}
		scaleTableToWidth(firstBox.W)
		lastScaledW := firstBox.W
		measureWork := func(page int) (*tableMeasureCache, error) {
			defer e.bindPageIndex(page)()
			return e.measureTable(work)
		}
		var measured *tableMeasureCache
		if err := func() error {
			defer e.bindPageIndex(startPage)()
			if !opts.dryRun && e.source != nil && len(e.pageScope) > 0 {
				if err := e.prepareSourceIDs(); err != nil {
					return err
				}
				promoted := make(map[string]string)
				for r := range work.Cells {
					for c := range work.Cells[r] {
						if work.Cells[r][c].Covered {
							continue
						}
						for i := range work.Cells[r][c].Content.Runs {
							fontID := work.Cells[r][c].Content.Runs[i].Format.Font
							if fontID == "" {
								continue
							}
							mapped, cached := promoted[fontID]
							if !cached {
								var err error
								mapped, _, err = e.promoteScopedResource(fontID, "Font", e.pageScope, nil, true, make(map[string]bool))
								if err != nil {
									return err
								}
								promoted[fontID] = mapped
							}
							work.Cells[r][c].Content.Runs[i].Format.Font = mapped
						}
					}
				}
			}
			if opts.measuredIn != nil && len(e.pageScope) == 0 && len(opts.measuredIn.rowHeights) == len(work.Rows) && len(opts.measuredIn.colWidths) == len(work.Columns) {
				measured = opts.measuredIn.clone()
				return nil
			}
			var err error
			measured, err = e.measureTable(work)
			if err == nil && opts.onMeasured != nil && len(e.pageScope) == 0 {
				opts.onMeasured(measured.clone())
			}
			return err
		}(); err != nil {
			return nil, err
		}
		var headerRows []int
		if opts.repeatHeader {
			for r, row := range work.Rows {
				if row.Header {
					headerRows = append(headerRows, r)
				}
			}
		}
		var pageBox Box
		var err error
		if startPage < len(e.pages) {
			pageBox, err = e.pageAreaBox(startPage)
			if err != nil {
				return nil, err
			}
		} else {
			pageBox = Box{W: opts.nextPageW, H: opts.nextPageH}
		}
		newPageW, newPageH := opts.nextPageW, opts.nextPageH
		if newPageW <= 0 || !finite(newPageW) {
			newPageW = pageBox.W
		}
		if newPageH <= 0 || !finite(newPageH) {
			newPageH = pageBox.H
		}
		cols := len(work.Columns)
		owners := buildTableOwnerGrid(work)
		cursor := 0
		pageIdx := startPage
		if len(work.Rows) > 0 && firstBox.Y > nextBox.Y+0.05 {
			minStartH := 0.0
			seenData := false
			for r := 0; r < len(work.Rows); r++ {
				minStartH += measured.rowHeights[r]
				if !work.Rows[r].Header {
					seenData = true
					break
				}
			}
			if (seenData || minStartH > 0) && minStartH > firstBox.H+0.01 && minStartH <= nextBox.H+0.01 {
				pageIdx = startPage + 1
			}
		}
		carried := make(map[int]TableCell)
		var metaItems []tableMetadataItem
		var placements []TablePlacement
		for cursor < len(work.Rows) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			curBox := firstBox
			if pageIdx > startPage {
				if !opts.dryRun && pageIdx >= len(e.pages) {
					added, err := e.AddPage(newPageW, newPageH)
					if err != nil {
						return nil, err
					}
					pageIdx = added
				}
				curBox = nextBox
				if opts.pageBoxFn != nil {
					dynBox, err := opts.pageBoxFn(pageIdx)
					if err != nil {
						return nil, err
					}
					if validTableFlowBox(dynBox) {
						curBox = dynBox
					}
				}
				if math.Abs(curBox.W-lastScaledW) > 0.1 {
					scaleTableToWidth(curBox.W)
					lastScaledW = curBox.W
					measured, err = measureWork(pageIdx)
					if err != nil {
						return nil, err
					}
				}
			}
			rows := len(work.Rows)
			var repeatedHeaderH float64
			for _, hr := range headerRows {
				if hr < cursor {
					repeatedHeaderH += measured.rowHeights[hr]
				}
			}
			var pageHeaders []int
			avail := curBox.H
			if repeatedHeaderH > 0 && repeatedHeaderH < curBox.H {
				avail -= repeatedHeaderH
				pageHeaders = headerRows
			}
			if !work.Rows[cursor].Header && measured.rowHeights[cursor] > avail+0.05 {
				atTop := pageIdx > startPage || curBox.Y <= nextBox.Y+0.05 || measured.rowHeights[cursor] > nextBox.H-repeatedHeaderH+0.05
				if atTop {
					didSplit, err := splitOversizedTableRow(e, pageIdx, &work, owners, cursor, avail)
					if err != nil {
						return nil, err
					}
					if didSplit {
						if err := e.remeasureSplitTableRows(pageIdx, work, measured, cursor); err != nil {
							return nil, err
						}
						owners = buildTableOwnerGrid(work)
						rows = len(work.Rows)
					}
				}
			}
			end := cursor + 1
			used := measured.rowHeights[cursor]
			for end < rows {
				h := measured.rowHeights[end]
				if used+h > avail+0.01 {
					break
				}
				used += h
				end++
			}
			allHeader := true
			for r := cursor; r < end; r++ {
				if !work.Rows[r].Header {
					allHeader = false
					break
				}
			}
			if allHeader && end < rows {
				for end < rows && work.Rows[end].Header {
					end++
				}
				if end < rows {
					end++
				}
			}
			if end < rows {
				candidate := end
				for candidate > cursor {
					minOwner := candidate
					for c := range cols {
						if or, _, ok := owners.at(candidate, c); ok && or < minOwner {
							minOwner = or
						}
					}
					if minOwner == candidate {
						break
					}
					candidate = minOwner
				}
				if candidate > cursor {
					hasData := false
					for r := cursor; r < candidate; r++ {
						if !work.Rows[r].Header {
							hasData = true
							break
						}
					}
					if hasData {
						end = candidate
					}
				}
			}
			if !opts.dryRun && pageIdx >= len(e.pages) {
				added, err := e.AddPage(newPageW, newPageH)
				if err != nil {
					return nil, err
				}
				pageIdx = added
			}
			slice, selectedRows := tableSliceRowsWithOwners(work, owners, pageHeaders, cursor, end-1, measured.rowHeights)
			sliceHeaderCount := 0
			for _, hr := range pageHeaders {
				if hr < cursor {
					sliceHeaderCount++
				}
			}
			var dirtyCells map[[2]int]bool
			markDirty := func(r, c int) {
				if dirtyCells == nil {
					dirtyCells = make(map[[2]int]bool, 4)
				}
				dirtyCells[[2]int{r, c}] = true
			}
			if len(carried) > 0 {
				for col, carriedCell := range carried {
					if col < cols && sliceHeaderCount < len(slice.Cells) && !slice.Cells[sliceHeaderCount][col].Covered {
						slice.Cells[sliceHeaderCount][col].Content = cloneTableRichText(carriedCell.Content)
						markDirty(sliceHeaderCount, col)
						rs, _ := cellSpan(slice.Cells[sliceHeaderCount][col])
						for dr := range rs {
							if sliceHeaderCount+dr < len(slice.Rows) {
								slice.Rows[sliceHeaderCount+dr].AutoHeight = true
							}
						}
					}
				}
				clear(carried)
			}
			if end < rows {
				for c := range cols {
					or, oc, ok := owners.at(end, c)
					if !ok || oc != c || or >= end {
						continue
					}
					sliceRow := sliceHeaderCount + max(0, or-cursor)
					if sliceRow >= len(slice.Cells) || slice.Cells[sliceRow][c].Covered {
						continue
					}
					srcCell := slice.Cells[sliceRow][c]
					if srcCell.Content.Len() == 0 {
						continue
					}
					upperStart := max(or, cursor)
					upperH := 0.0
					for r := upperStart; r < end; r++ {
						upperH += measured.rowHeights[r]
					}
					_, cs := cellSpan(srcCell)
					spanW := tableCellSpanWidth(work, c, cs)
					head, tail, okSplit, err := splitTableCellByHeight(e, pageIdx, srcCell, spanW, upperH, work.effectivePadding(srcCell))
					if err != nil {
						return nil, err
					}
					if okSplit {
						slice.Cells[sliceRow][c].Content = head.Content
						markDirty(sliceRow, c)
						carried[c] = tail
					}
				}
			}
			if opts.dryRun {
				frameW := measured.colOffsets[len(measured.colWidths)]
				frameH := repeatedHeaderH + used
				if len(dirtyCells) > 0 {
					unbind := e.bindPageIndex(pageIdx)
					sliceLayout, err := e.layoutTableSliceFromCache(slice, selectedRows, measured, dirtyCells)
					unbind()
					if err != nil {
						return nil, err
					}
					frameW, frameH = sliceLayout.layout.Width, sliceLayout.layout.Height
				}
				placements = append(placements, TablePlacement{
					Page:     pageIdx,
					StartRow: cursor,
					EndRow:   end - 1,
					Frame:    Box{X: curBox.X, Y: curBox.Y, W: frameW, H: frameH},
				})
				cursor = end
				pageIdx++
				continue
			}
			unbind := e.bindPageIndex(pageIdx)
			sliceLayout, err := e.layoutTableSliceFromCache(slice, selectedRows, measured, dirtyCells)
			if err != nil {
				unbind()
				return nil, err
			}
			object, meta, err := e.prepareTableFromLayout(Point{X: curBox.X, Y: curBox.Y}, slice, sliceLayout)
			if err != nil {
				unbind()
				return nil, err
			}
			id, err := e.AddObject(pageIdx, object)
			unbind()
			if err != nil {
				return nil, err
			}
			payload, err := json.Marshal(meta)
			if err != nil {
				return nil, err
			}
			metaItems = append(metaItems, tableMetadataItem{page: pageIdx, id: id, payload: payload})
			placements = append(placements, TablePlacement{
				Page:     pageIdx,
				ID:       id,
				StartRow: cursor,
				EndRow:   end - 1,
				Frame:    Box{X: curBox.X, Y: curBox.Y, W: meta.Frame.W, H: meta.Frame.H},
			})
			cursor = end
			pageIdx++
		}
		if opts.dryRun {
			return placements, nil
		}
		if err := e.appendTableAggregateMetadataBatch(ctx, -1, metaItems); err != nil {
			return nil, err
		}
		return placements, nil
	}
	if opts.dryRun {
		return run(e)
	}
	var placements []TablePlacement
	err := e.Transaction(func(e *Editor) error {
		var err error
		placements, err = run(e)
		return err
	})
	if err != nil {
		return nil, err
	}
	return placements, nil
}

// tableSnapshotFromMember 利用复合成员快照解析表格模型、局部逻辑框、页面变换及网格几何
// 入参: page 零基页面索引, templateID 已知模板标识（空值自动按页与绑定模板解析）, member 复合成员快照
// 返回: Table 独立表格模型, Box 局部逻辑框, Matrix 逻辑坐标到页面变换, TableLayout 网格几何, error 识别或排版错误
func (e *Editor) tableSnapshotFromMember(page int, templateID string, member CompositeMember) (Table, Box, Matrix, TableLayout, error) {
	if _, err := e.page(page); err != nil {
		return Table{}, Box{}, Matrix{}, TableLayout{}, err
	}
	if member.Object.Type != "CompositeObject" || member.Object.CompositeObject == nil {
		return Table{}, Box{}, Matrix{}, TableLayout{}, ErrNotTable
	}
	tplID := memberTemplateID(member, ObjectPath{Template: templateID})
	entry, matchedTpl, err := e.tableEntryAt(page, tplID, editorObjectID(member.Object))
	if err != nil {
		return Table{}, Box{}, Matrix{}, TableLayout{}, err
	}
	if len(member.pageScope) > 0 {
		prev := e.pageScope
		e.pageScope = member.pageScope
		defer func() { e.pageScope = prev }()
	} else {
		scopeTpl := tplID
		if scopeTpl == "" {
			scopeTpl = matchedTpl
		}
		restore, err := e.bindObjectPathScope(context.Background(), page, ObjectPath{Template: scopeTpl})
		if err != nil {
			return Table{}, Box{}, Matrix{}, TableLayout{}, err
		}
		defer restore()
	}
	table, err := e.decodeTableEntry(member.Object, entry)
	if err != nil {
		return Table{}, Box{}, Matrix{}, TableLayout{}, err
	}
	layout, err := e.LayoutTable(table)
	if err != nil {
		return Table{}, Box{}, Matrix{}, TableLayout{}, err
	}
	matrix := member.Matrix.Multiply(TranslationMatrix(entry.metadata.Offset[0], entry.metadata.Offset[1]))
	return table, Box{W: layout.Width, H: layout.Height}, matrix, layout, nil
}

// editTableAt 统一在单次事务内读取、变更并写回顶层、模板页或复合对象内的表格与标引
// 入参: page 零基页面索引, path 目标对象路径, fn 表格变更回调
// 返回: error 路径、识别、回调、排版或提交错误
func (e *Editor) editTableAt(page int, path ObjectPath, fn func(Table, tableEntry) (tableEditResult, error)) error {
	return e.Transaction(func(e *Editor) error {
		parent, index, composite, err := splitTableObjectPath(path)
		if err != nil {
			return err
		}
		if !composite {
			defer e.bindPageIndex(page)()
			old, entry, table, err := e.loadTableObject(page, path.ID)
			if err != nil {
				return err
			}
			res, err := fn(table, entry)
			if err != nil {
				return err
			}
			return e.commitLoadedTable(page, path, path.ID, old, entry, res)
		}
		var oldID string
		var oldEntry tableEntry
		var newMeta tableMetadata
		err = e.editCompositeObjects(page, parent, []int{index}, func(_ *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
			node := nodes[0]
			if node.object.Type != "CompositeObject" || node.object.CompositeObject == nil {
				return ErrNotTable
			}
			tplID := memberTemplateID(members[0], path)
			if len(members[0].pageScope) > 0 {
				prevScope := e.pageScope
				e.pageScope = members[0].pageScope
				defer func() { e.pageScope = prevScope }()
			} else if tplID != "" && !sameResourceID(tplID, path.Template) {
				restoreSub, err := e.bindObjectPathScope(context.Background(), page, ObjectPath{Template: tplID})
				if err != nil {
					return err
				}
				defer restoreSub()
			}
			oldID = editorObjectID(node.object)
			entry, _, err := e.tableEntryAt(page, tplID, oldID)
			if err != nil {
				return err
			}
			table, err := e.decodeTableEntry(node.object, entry)
			if err != nil {
				return err
			}
			unit := node.object.CompositeObject
			if unit.Clips != nil {
				return fmt.Errorf("clipped table requires explicit clip removal before update")
			}
			res, err := fn(table, entry)
			if err != nil {
				return err
			}
			updated, meta, err := e.buildUpdatedTableObject(node.object, entry, res)
			if err != nil {
				return err
			}
			oldEntry, newMeta = entry, meta
			return node.update(updated)
		})
		if err != nil {
			return err
		}
		member, err := e.CompositeObject(page, parent, index)
		if err != nil {
			return err
		}
		return e.putTableMetadataScope(page, memberTemplateID(member, path), oldID, editorObjectID(member.Object), newMeta, oldEntry)
	})
}

// buildUpdatedTableObject 根据原表格复合对象与编辑结果生成新复合对象及内部标引，精确保持父坐标系变换与锚点
// 入参: old 原表格复合对象, entry 原标引入口, res 表格编辑结果
// 返回: GraphicObject 新复合对象, tableMetadata 新标引元数据, error 排版或几何错误
func (e *Editor) buildUpdatedTableObject(old GraphicObject, entry tableEntry, res tableEditResult) (GraphicObject, tableMetadata, error) {
	unit := old.CompositeObject
	if unit.Clips != nil {
		return GraphicObject{}, tableMetadata{}, fmt.Errorf("clipped table requires explicit clip removal before update")
	}
	box, err := creationBox(unit.Boundary)
	if err != nil {
		return GraphicObject{}, tableMetadata{}, err
	}
	matrix := TranslationMatrix(box.X, box.Y).Multiply(NewMatrix(unit.CTM)).Multiply(TranslationMatrix(entry.metadata.Offset[0], entry.metadata.Offset[1]))
	next, meta, err := e.prepareTable(Point{}, res.table)
	if err != nil {
		return GraphicObject{}, tableMetadata{}, err
	}
	var shiftX, shiftY float64
	if res.anchorRight {
		shiftX = res.oldWidth - meta.Frame.W
	}
	if res.anchorBottom {
		shiftY = res.oldHeight - meta.Frame.H
	}
	if shiftX != 0 || shiftY != 0 {
		matrix = matrix.Multiply(TranslationMatrix(shiftX, shiftY))
	}
	placement := tablePlacement(meta, matrix)
	updated := cloneEditorData(old)
	updated.CompositeObject.ResourceID = next.CompositeObject.ResourceID
	updated.CompositeObject.Boundary = placement.Boundary
	updated.CompositeObject.CTM = placement.CTM
	return updated, meta, nil
}

// commitLoadedTable 在事务和页面资源作用域内提交已校验顶层表格的图形替换与标引更新
// 入参: page 零基页面索引, path 目标对象路径, id 对象标识, old 原表格复合对象, entry 原标引入口, res 表格编辑结果
// 返回: error 校验、排版或提交错误
func (e *Editor) commitLoadedTable(page int, path ObjectPath, id string, old GraphicObject, entry tableEntry, res tableEditResult) error {
	updated, meta, err := e.buildUpdatedTableObject(old, entry, res)
	if err != nil {
		return err
	}
	if err := e.updateObjects(page, []GraphicObject{updated}, true); err != nil {
		return err
	}
	return e.putTableMetadataScope(page, path.Template, id, id, meta, entry)
}

// loadTableObject 一次性读取表格对象、标引入口及校验后的独立表格模型，避免重复计算内容摘要
// 入参: page 零基页面索引, id 对象标识
// 返回: GraphicObject 表格复合对象, tableEntry 标引入口, Table 独立表格模型, error 识别或校验错误
func (e *Editor) loadTableObject(page int, id string) (GraphicObject, tableEntry, Table, error) {
	layer, index, err := e.findObject(page, id)
	if err != nil {
		return GraphicObject{}, tableEntry{}, Table{}, err
	}
	object, err := cloneEditorObject(layer.Objects[index])
	if err != nil {
		return GraphicObject{}, tableEntry{}, Table{}, err
	}
	object.origin = e.objectOrigin(id)
	entry, table, err := e.decodeTableObject(page, object)
	if err != nil {
		return GraphicObject{}, tableEntry{}, Table{}, err
	}
	return object, entry, table, nil
}

// verifyTableObject 校验表格复合资源摘要与主单元格字体锚点，不克隆表格模型
// 入参: object 目标复合对象, entry 表格标引入口
// 返回: []GraphicObject 复合单元子对象列表, []tableMasterCoord 主单元格坐标列表, error 校验错误
func (e *Editor) verifyTableObject(object GraphicObject, entry tableEntry) ([]GraphicObject, []tableMasterCoord, error) {
	if object.Type != "CompositeObject" || object.CompositeObject == nil {
		return nil, nil, ErrNotTable
	}
	unit, err := e.compositeDefinition(object.CompositeObject.ResourceID)
	if err != nil {
		return nil, nil, fmt.Errorf("table resource: %w", err)
	}
	if unit == nil || unit.unit == nil {
		return nil, nil, fmt.Errorf("table resource %q is empty", object.CompositeObject.ResourceID)
	}
	objects := unit.unit.Objects
	if richTextDigest(objects) != entry.metadata.Digest {
		return nil, nil, fmt.Errorf("table content no longer matches its editing metadata")
	}
	masters := tableMasterCoords(entry.metadata.Value)
	if len(masters) == 0 || len(entry.metadata.Anchors) != len(masters) {
		return nil, nil, fmt.Errorf("invalid table font anchors")
	}
	for i, coord := range masters {
		runs := entry.metadata.Value.Cells[coord.row][coord.col].Content.Runs
		cellAnchors := entry.metadata.Anchors[i]
		if len(cellAnchors) != len(runs) {
			return nil, nil, fmt.Errorf("invalid table cell (%d,%d) font anchors", coord.row, coord.col)
		}
		for k, anchor := range cellAnchors {
			if anchor < 0 || anchor >= len(objects) || objects[anchor].Type != "TextObject" || objects[anchor].TextObject == nil {
				return nil, nil, fmt.Errorf("invalid table font anchor %d:%d", i, k)
			}
		}
	}
	return objects, masters, nil
}

// decodeTableEntry 校验表格标引入口并恢复单元格字体锚点与独立模型
// 入参: object 目标复合对象, entry 表格标引入口
// 返回: Table 独立表格模型, error 校验错误
func (e *Editor) decodeTableEntry(object GraphicObject, entry tableEntry) (Table, error) {
	objects, masters, err := e.verifyTableObject(object, entry)
	if err != nil {
		return Table{}, err
	}
	value := entry.metadata.Value.Clone()
	for i, coord := range masters {
		runs := value.Cells[coord.row][coord.col].Content.Runs
		cellAnchors := entry.metadata.Anchors[i]
		for k, anchor := range cellAnchors {
			runs[k].Format.Font = objects[anchor].TextObject.Font
		}
	}
	if err := value.Validate(); err != nil {
		return Table{}, fmt.Errorf("invalid table metadata: %w", err)
	}
	return value, nil
}

// decodeTableObject 从复合对象恢复表格标引入口与独立模型，并校验摘要与字体锚点
// 入参: page 零基页面索引, object 目标复合对象
// 返回: tableEntry 标引入口, Table 独立表格模型, error 识别或校验错误
func (e *Editor) decodeTableObject(page int, object GraphicObject) (tableEntry, Table, error) {
	if object.Type != "CompositeObject" || object.CompositeObject == nil {
		return tableEntry{}, Table{}, ErrNotTable
	}
	entry, err := e.tableEntry(page, editorObjectID(object))
	if err != nil {
		return tableEntry{}, Table{}, err
	}
	value, err := e.decodeTableEntry(object, entry)
	if err != nil {
		return tableEntry{}, Table{}, err
	}
	return entry, value, nil
}

// remeasureSplitTableRows 在超高单行拆分为两行后仅局部重算被拆的两行并更新行高表
// 入参: pageIdx 当前零基页码, work 拆分后的表格模型, cache 整表测高缓存, rowIdx 拆分起始行号
// 返回: error 排版错误
func (e *Editor) remeasureSplitTableRows(pageIdx int, work Table, cache *tableMeasureCache, rowIdx int) error {
	defer e.bindPageIndex(pageIdx)()
	cols := len(work.Columns)
	headCells := make([]tableCellPass, cols)
	headValid := make([]bool, cols)
	tailCells := make([]tableCellPass, cols)
	tailValid := make([]bool, cols)
	for c := range cols {
		if !work.Cells[rowIdx][c].Covered {
			pass, err := e.measureTableCell(work, cache.colOffsets, rowIdx, c)
			if err != nil {
				return err
			}
			headCells[c] = pass
			headValid[c] = true
		}
		if !work.Cells[rowIdx+1][c].Covered {
			pass, err := e.measureTableCell(work, cache.colOffsets, rowIdx+1, c)
			if err != nil {
				return err
			}
			tailCells[c] = pass
			tailValid[c] = true
		}
	}
	newCells := make([][]tableCellPass, 0, len(cache.cells)+1)
	newCells = append(newCells, cache.cells[:rowIdx]...)
	newCells = append(newCells, headCells, tailCells)
	newCells = append(newCells, cache.cells[rowIdx+1:]...)
	cache.cells = newCells
	newValid := make([][]bool, 0, len(cache.valid)+1)
	newValid = append(newValid, cache.valid[:rowIdx]...)
	newValid = append(newValid, headValid, tailValid)
	newValid = append(newValid, cache.valid[rowIdx+1:]...)
	cache.valid = newValid
	for r := rowIdx + 2; r < len(cache.cells); r++ {
		for c := range cols {
			if cache.valid[r][c] {
				cache.cells[r][c].row = r
			}
		}
	}
	cache.rowHeights = solveTableRowHeightsFromGrid(work, cache.cells, cache.valid)
	return nil
}

// prepareTable 构造表格的标准复合矢量资源及不含字体编号的内部标引
// 入参: pos 表格左上角坐标（毫米）, table 表格模型
// 返回: GraphicObject 标准复合对象, tableMetadata 内部标引, error 排版或资源错误
func (e *Editor) prepareTable(pos Point, table Table) (GraphicObject, tableMetadata, error) {
	result, err := e.layoutTable(table)
	if err != nil {
		return GraphicObject{}, tableMetadata{}, err
	}
	return e.prepareTableFromLayout(pos, table, result)
}

// prepareTableFromLayout 基于已完成排版的表格结果构造标准复合矢量资源及内部标引
// 入参: pos 表格左上角坐标（毫米）, table 表格模型, result 已排版的表格结果
// 返回: GraphicObject 标准复合对象, tableMetadata 内部标引, error 资源或编码错误
func (e *Editor) prepareTableFromLayout(pos Point, table Table, result tableLayoutResult) (GraphicObject, tableMetadata, error) {
	frame := Box{W: result.layout.Width, H: result.layout.Height}
	padX, padY := -min(0, result.bounds.X), -min(0, result.bounds.Y)
	extent := Box{W: max(frame.W, result.bounds.X+result.bounds.W) + padX, H: max(frame.H, result.bounds.Y+result.bounds.H) + padY}
	if !finite(extent.W) || !finite(extent.H) || extent.W <= 0 || extent.H <= 0 {
		return GraphicObject{}, tableMetadata{}, fmt.Errorf("table extent exceeds finite range")
	}
	if err := e.prepareSourceIDs(); err != nil {
		return GraphicObject{}, tableMetadata{}, err
	}
	var promotedFonts map[string]string
	if e.source != nil && len(e.pageScope) > 0 {
		promotedFonts = make(map[string]string)
	}
	for i := range result.objects {
		if padX != 0 || padY != 0 {
			result.objects[i] = transformEditorMatrix(result.objects[i], TranslationMatrix(padX, padY))
		}
		if err := e.richTextColors(&result.objects[i]); err != nil {
			return GraphicObject{}, tableMetadata{}, err
		}
		if promotedFonts != nil && result.objects[i].Type == "TextObject" && result.objects[i].TextObject != nil {
			fontID := result.objects[i].TextObject.Font
			if mapped, ok := promotedFonts[fontID]; ok {
				result.objects[i].TextObject.Font = mapped
			} else {
				mapped, _, err := e.promoteScopedResource(fontID, "Font", e.pageScope, nil, true, make(map[string]bool))
				if err != nil {
					return GraphicObject{}, tableMetadata{}, err
				}
				promotedFonts[fontID] = mapped
				result.objects[i].TextObject.Font = mapped
			}
		}
	}
	resource, digest, err := e.addOwnedVectorWithDigest(context.Background(), result.objects, extent.W, extent.H)
	if err != nil {
		return GraphicObject{}, tableMetadata{}, err
	}
	cleaned := table.Clone()
	for r := range cleaned.Cells {
		for c := range cleaned.Cells[r] {
			if cleaned.Cells[r][c].Covered {
				cleaned.Cells[r][c] = TableCell{Covered: true}
				continue
			}
			for i := range cleaned.Cells[r][c].Content.Runs {
				cleaned.Cells[r][c].Content.Runs[i].Format.Font = ""
			}
		}
	}
	meta := tableMetadata{
		Version: 1,
		Value:   cleaned,
		Frame:   frame,
		Extent:  extent,
		Offset:  [2]float64{padX, padY},
		Anchors: result.anchors,
		Digest:  digest,
	}
	placement := tablePlacement(meta, TranslationMatrix(pos.X, pos.Y))
	object := GraphicObject{Type: "CompositeObject", CompositeObject: &placement}
	object.CompositeObject.ResourceID = resource
	return object, meta, nil
}

// prepareTableMetadataItem 结合目标复合资源重算表格内容摘要并编码为待写条目
// 入参: object 目标复合对象, meta 源表格标引元数据
// 返回: tableMetadataItem 待写条目, error 资源读取或编码错误
func (e *Editor) prepareTableMetadataItem(object GraphicObject, meta tableMetadata) (tableMetadataItem, error) {
	if object.Type != "CompositeObject" || object.CompositeObject == nil {
		return tableMetadataItem{}, ErrNotTable
	}
	unit, err := e.compositeDefinition(object.CompositeObject.ResourceID)
	if err != nil {
		return tableMetadataItem{}, fmt.Errorf("table resource: %w", err)
	}
	if unit == nil || unit.unit == nil {
		return tableMetadataItem{}, fmt.Errorf("table resource %q is empty", object.CompositeObject.ResourceID)
	}
	copied := cloneTableMetadata(meta)
	copied.Digest = richTextDigest(unit.unit.Objects)
	payload, err := json.Marshal(copied)
	if err != nil {
		return tableMetadataItem{}, err
	}
	return tableMetadataItem{id: editorObjectID(object), payload: payload}, nil
}

// tableEntry 从当前文档表格标引缓存定位对象
// 入参: page 零基页面索引, id 对象标识
// 返回: tableEntry 标引入口, error 缺失或损坏错误
func (e *Editor) tableEntry(page int, id string) (tableEntry, error) {
	entry, _, err := e.tableEntryAt(page, "", id)
	return entry, err
}

// tableTemplateID 判断给定标识是否匹配当前文档已定义模板并返回原始模板标识
// 入参: id 待匹配标识
// 返回: string 原始模板标识, bool 是否匹配模板
func (e *Editor) tableTemplateID(id string) (string, bool) {
	if id == "" || e.source == nil || e.source.document == nil {
		return "", false
	}
	for _, tpl := range e.source.document.CommonData.TemplatePage {
		if sameResourceID(tpl.ID, id) {
			return tpl.ID, true
		}
	}
	return "", false
}

// tableTemplateTreeKeys 从指定模板根出发广度优先收集自身及全部嵌套子模板的规范化标识
// 入参: roots 根模板标识列表
// 返回: []string 去重后的规范化模板标识列表
func (e *Editor) tableTemplateTreeKeys(roots []string) []string {
	if len(roots) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(roots))
	queue := make([]string, 0, len(roots))
	var keys []string
	for _, tid := range roots {
		if key := editorResourceID(tid); key != "" && !seen[key] {
			seen[key] = true
			queue = append(queue, key)
			keys = append(keys, key)
		}
	}
	if e.source == nil || e.source.document == nil || len(queue) == 0 {
		return keys
	}
	tplByID := make(map[string]TemplatePage, len(e.source.document.CommonData.TemplatePage))
	for _, def := range e.source.document.CommonData.TemplatePage {
		if key := editorResourceID(def.ID); key != "" {
			tplByID[key] = def
		}
	}
	for len(queue) != 0 {
		cur := queue[0]
		queue = queue[1:]
		def, exists := tplByID[cur]
		if !exists {
			continue
		}
		if header, err := e.source.reader.readPageHeaderContext(context.Background(), Page{ID: def.ID, BaseLoc: def.BaseLoc}); err == nil {
			for _, ref := range header.Template {
				if subKey := editorResourceID(ref.TemplateID); subKey != "" && !seen[subKey] {
					seen[subKey] = true
					queue = append(queue, subKey)
					keys = append(keys, subKey)
				}
			}
		}
	}
	return keys
}

// tableEntryAt 按页面与可选模板作用域定位表格标引入口，兼容嵌套子模板标识与共享模板绑定页
// 入参: page 零基页面索引, templateID 目标模板标识（空值按页面与绑定模板自动匹配）, id 对象标识
// 返回: tableEntry 标引入口, string 命中的模板标识（普通页为空）, error 缺失或损坏错误
func (e *Editor) tableEntryAt(page int, templateID, id string) (tableEntry, string, error) {
	if page < 0 || page >= len(e.pages) {
		return tableEntry{}, "", ErrNotTable
	}
	index := e.tableMetadataIndex()
	if index.err != nil {
		return tableEntry{}, "", index.err
	}
	if len(index.entries) == 0 {
		return tableEntry{}, "", ErrNotTable
	}
	objKey := editorResourceID(id)
	if objKey == "" || !index.hasObj[objKey] {
		return tableEntry{}, "", ErrNotTable
	}
	matchedTemplate := func(entry tableEntry, fallback string) string {
		if tplID, ok := e.tableTemplateID(entry.scopeID); ok {
			return tplID
		}
		return fallback
	}
	if templateID != "" {
		tplKey := editorResourceID(templateID)
		if entry, ok := index.entries[tplKey+"/"+objKey]; ok {
			return entry, templateID, entry.err
		}
		if entry, ok := index.entries[editorResourceID(e.pages[page].ID)+"/"+objKey]; ok {
			return entry, templateID, entry.err
		}
		if keys, err := e.templateScopeKeys(page, templateID); err == nil {
			for _, scopeKey := range keys {
				if entry, ok := index.entries[scopeKey+"/"+objKey]; ok {
					return entry, matchedTemplate(entry, templateID), entry.err
				}
			}
		}
		for _, scopeKey := range e.tableTemplateTreeKeys([]string{templateID}) {
			if entry, ok := index.entries[scopeKey+"/"+objKey]; ok {
				return entry, matchedTemplate(entry, templateID), entry.err
			}
		}
		return tableEntry{}, "", ErrNotTable
	}
	if entry, ok := index.entries[editorResourceID(e.pages[page].ID)+"/"+objKey]; ok {
		return entry, "", entry.err
	}
	if templates, err := e.PageTemplates(page); err == nil && len(templates) > 0 {
		roots := make([]string, 0, len(templates))
		for _, tpl := range templates {
			roots = append(roots, tpl.TemplateID)
			if entry, ok := index.entries[editorResourceID(tpl.TemplateID)+"/"+objKey]; ok {
				return entry, tpl.TemplateID, entry.err
			}
		}
		for _, tpl := range templates {
			if keys, err := e.templateScopeKeys(page, tpl.TemplateID); err == nil {
				for _, scopeKey := range keys {
					if entry, ok := index.entries[scopeKey+"/"+objKey]; ok {
						return entry, matchedTemplate(entry, tpl.TemplateID), entry.err
					}
				}
			}
		}
		for _, scopeKey := range e.tableTemplateTreeKeys(roots) {
			if entry, ok := index.entries[scopeKey+"/"+objKey]; ok {
				return entry, matchedTemplate(entry, ""), entry.err
			}
		}
	}
	return tableEntry{}, "", ErrNotTable
}

// tableWriteScopeID 解析表格标引写入的目标作用域标识及是否归属模板
// 入参: page 零基页面索引, templateID 实际归属模板标识（空值表示普通页）
// 返回: string 目标作用域标识, bool 是否归属模板
func (e *Editor) tableWriteScopeID(page int, templateID string) (string, bool) {
	if templateID != "" {
		if tplID, ok := e.tableTemplateID(templateID); ok {
			return tplID, true
		}
		if templates, err := e.Templates(); err == nil {
			for _, tpl := range templates {
				if sameResourceID(tpl.ID, templateID) {
					return tpl.ID, true
				}
			}
		}
		return templateID, true
	}
	return e.pages[page].ID, false
}

// tableMetadataIndex 按来源和修订缓存表格标引，不生成Reader快照
// 返回: *tableIndex 只读表格标引缓存
func (e *Editor) tableMetadataIndex() *tableIndex {
	if index := e.tableIndex; index != nil && index.source == e.source && index.revision == e.revision {
		valid := len(index.remaps) == len(e.structureRemaps)
		for page, remaps := range e.structureRemaps {
			valid = valid && index.remaps[page] == len(remaps)
		}
		if valid {
			return index
		}
	}
	index := &tableIndex{source: e.source, revision: e.revision, remaps: e.structureRemapStarts(), entries: make(map[string]tableEntry), hasObj: make(map[string]bool)}
	e.tableIndex = index
	if e.source == nil {
		return index
	}
	tags, err := e.source.reader.CustomTags()
	if err != nil {
		index.err = err
		return index
	}
	for i, tag := range tags {
		if tag.TypeID != tableTagType || tag.NameSpace != tableNamespace {
			continue
		}
		structure, err := e.source.reader.readStructureContext(context.Background(), tag)
		if err != nil {
			index.err = fmt.Errorf("table metadata: %w", err)
			return index
		}
		root := structure.Root
		if root.Name != "Table" || root.Namespace != tableNamespace {
			invalid := tableEntry{index: i, err: fmt.Errorf("invalid table metadata root")}
			var collectRefs func(*StructureNode)
			collectRefs = func(node *StructureNode) {
				if node == nil {
					return
				}
				for _, ref := range node.References {
					for _, id := range ref.ObjectIDs {
						objKey := editorResourceID(id)
						key := editorResourceID(ref.PageID) + "/" + objKey
						cur := invalid
						cur.scopeID = ref.PageID
						cur.objectID = id
						index.entries[key] = cur
						if objKey != "" {
							index.hasObj[objKey] = true
						}
					}
				}
				for idx := range node.Children {
					collectRefs(&node.Children[idx])
				}
			}
			collectRefs(root)
			continue
		}
		for _, item := range root.Children {
			entry := tableEntry{index: i}
			if item.Name != "Entry" || item.Namespace != tableNamespace {
				entry.err = fmt.Errorf("invalid table metadata entry")
			} else {
				entry.err = parseTableMetadata(item.Text, &entry.metadata)
			}
			for _, child := range item.Children {
				for _, ref := range child.References {
					for _, id := range ref.ObjectIDs {
						objKey := editorResourceID(id)
						key := editorResourceID(ref.PageID) + "/" + objKey
						cur := entry
						cur.scopeID = ref.PageID
						cur.objectID = id
						if _, exists := index.entries[key]; exists {
							cur.err = fmt.Errorf("ambiguous table metadata")
						}
						index.entries[key] = cur
						if objKey != "" {
							index.hasObj[objKey] = true
						}
					}
				}
			}
		}
	}
	for page, remaps := range e.structureRemaps {
		for step, ids := range remaps {
			for from, to := range ids {
				if _, exists := index.entries[page+"/"+to]; !exists {
					if entry, ok := index.entries[page+"/"+from]; ok {
						if step >= e.source.structureStarts[entry.index][page] {
							index.entries[page+"/"+to] = entry
							if to != "" {
								index.hasObj[to] = true
							}
						}
					}
				}
			}
		}
	}
	return index
}

// putTableMetadata 添加或替换单条表格内部聚合标引条目
// 入参: page 零基页面索引, id 对象标识, meta 表格元数据, index 原标引入口或-1
// 返回: error 编码或提交错误
func (e *Editor) putTableMetadata(page int, id string, meta tableMetadata, index int) error {
	return e.putTableMetadataScope(page, "", id, id, meta, tableEntry{index: index})
}

// putTableMetadataScope 按页面或模板作用域添加或替换单条表格聚合标引条目，模板作用域统一绑定模板标识
// 入参: page 零基页面索引, templateID 实际归属模板标识（空值表示普通页）, oldID 原对象标识, newID 新对象标识, meta 表格元数据, entry 原标引入口
// 返回: error 编码或提交错误
func (e *Editor) putTableMetadataScope(page int, templateID, oldID, newID string, meta tableMetadata, entry tableEntry) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	writeScopeID, isTemplate := e.tableWriteScopeID(page, templateID)
	if entry.index >= 0 && e.source != nil {
		fragment := encodeRichTextEntryFragment(writeScopeID, newID, data)
		matchPages := map[string]bool{editorResourceID(writeScopeID): true}
		if key := editorResourceID(entry.scopeID); key != "" {
			matchPages[key] = true
		}
		targets := make(map[string]bool, 3)
		for _, id := range []string{oldID, newID, entry.objectID} {
			if key := editorResourceID(id); key != "" {
				targets[key] = true
			}
		}
		if handled, err := e.mutateTableAggregateMetadataScope(context.Background(), page, matchPages, targets, writeScopeID, editorResourceID(newID), isTemplate, entry.index, fragment); err != nil || handled {
			return err
		}
	}
	item := tableMetadataItem{page: page, id: newID, payload: data}
	if isTemplate {
		item.scopeID = writeScopeID
	}
	return e.appendTableAggregateMetadataBatch(context.Background(), page, []tableMetadataItem{item})
}

// putTableMetadataBatch 批量提交多条表格标引，按原标引文件分组一次性移除旧记录后单次合并追加写入
// 入参: ctx 取消Context, page 目标零基页面索引, items 待写入条目列表
// 返回: error 取消、读取或提交错误
func (e *Editor) putTableMetadataBatch(ctx context.Context, page int, items []tableMetadataItem) error {
	if len(items) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var removeByIndex map[int]map[string]bool
	var pagesByIndex map[int]map[string]bool
	var templateByIndex map[int]bool
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry, matchedTpl, err := e.tableEntryAt(page, item.scopeID, item.id); err == nil {
			if removeByIndex == nil {
				removeByIndex = make(map[int]map[string]bool)
				pagesByIndex = make(map[int]map[string]bool)
				templateByIndex = make(map[int]bool)
			}
			if removeByIndex[entry.index] == nil {
				removeByIndex[entry.index] = make(map[string]bool)
				pagesByIndex[entry.index] = make(map[string]bool)
			}
			removeByIndex[entry.index][editorResourceID(item.id)] = true
			if key := editorResourceID(entry.objectID); key != "" {
				removeByIndex[entry.index][key] = true
			}
			if key := editorResourceID(entry.scopeID); key != "" {
				pagesByIndex[entry.index][key] = true
			}
			if item.scopeID != "" {
				if key := editorResourceID(item.scopeID); key != "" {
					pagesByIndex[entry.index][key] = true
				}
				templateByIndex[entry.index] = true
			} else {
				if page >= 0 && page < len(e.pages) {
					pagesByIndex[entry.index][editorResourceID(e.pages[page].ID)] = true
				}
				if matchedTpl != "" {
					templateByIndex[entry.index] = true
				}
			}
		} else if !errors.Is(err, ErrNotTable) {
			return err
		}
	}
	if len(removeByIndex) > 0 {
		for _, tagIdx := range slices.Backward(slices.Sorted(maps.Keys(removeByIndex))) {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, updErr := e.mutateTableAggregateMetadataScope(ctx, page, pagesByIndex[tagIdx], removeByIndex[tagIdx], "", "", templateByIndex[tagIdx], tagIdx, nil); updErr != nil {
				return updErr
			}
		}
	}
	return e.appendTableAggregateMetadataBatch(ctx, page, items)
}

// findTableAggregateTag 查找并缓存当前文档统一表格聚合标引文件
// 入参: ctx 取消Context, base 编辑包快照
// 返回: string 标引文件路径, int 标引入口序号, bool 是否找到, error 读取或取消错误
func (e *Editor) findTableAggregateTag(ctx context.Context, base *editorSource) (string, int, bool, error) {
	if base.tableTagKnown {
		return base.tableTagPath, base.tableTagIndex, base.tableTagPath != "", nil
	}
	tags, err := base.reader.CustomTagsContext(ctx)
	if err != nil {
		return "", -1, false, err
	}
	for i, tag := range tags {
		if tag.TypeID != tableTagType || tag.NameSpace != tableNamespace || tag.SchemaLoc != "" {
			continue
		}
		name := base.reader.ResPath(tag.FileLoc)
		if name == "" {
			continue
		}
		shared := false
		for j, other := range tags {
			if j != i && base.reader.ResPath(other.FileLoc) == name {
				shared = true
				break
			}
		}
		if shared {
			continue
		}
		raw, err := base.reader.readFileViewContext(ctx, name)
		if err != nil {
			return "", -1, false, err
		}
		root, parseErr := parseEditorXMLContext(ctx, raw)
		if parseErr != nil || root.name.Local != "Table" || root.name.Space != tableNamespace {
			continue
		}
		base.tableTagPath = name
		base.tableTagIndex = i
		base.tableTagKnown = true
		return name, i, true, nil
	}
	base.tableTagPath = ""
	base.tableTagIndex = -1
	base.tableTagKnown = true
	return "", -1, false, nil
}

// updateTableTagCache 提交表格聚合标引后同步路径缓存
// 入参: ctx 取消Context, tagPath 预期标引路径, tagIndex 标引入口序号
func (e *Editor) updateTableTagCache(ctx context.Context, tagPath string, tagIndex int) {
	if e.source == nil || e.source.reader == nil {
		return
	}
	if !e.source.reader.currentVersioned() && e.source.reader.DocumentCount() <= 1 {
		e.source.tableTagPath = tagPath
		e.source.tableTagIndex = tagIndex
		e.source.tableTagKnown = true
		return
	}
	e.invalidateCustomTagsCache()
	e.source.tableTagPath = ""
	e.source.tableTagIndex = -1
	e.source.tableTagKnown = false
	tags, err := e.source.reader.CustomTagsContext(ctx)
	if err != nil || tagIndex < 0 || tagIndex >= len(tags) {
		return
	}
	tag := tags[tagIndex]
	if tag.TypeID != tableTagType || tag.NameSpace != tableNamespace || tag.SchemaLoc != "" {
		return
	}
	actual := e.source.reader.ResPath(tag.FileLoc)
	if actual == "" {
		return
	}
	for i, other := range tags {
		if i != tagIndex && e.source.reader.ResPath(other.FileLoc) == actual {
			return
		}
	}
	e.source.tableTagPath = actual
	e.source.tableTagIndex = tagIndex
	e.source.tableTagKnown = true
}

// finalizeNewTableTagCache 新建表格聚合标引入口后统一刷新自定义标引计数与路径缓存
// 入参: ctx 取消Context, filePath 新建标引文件路径, idx 新标引入口序号
func (e *Editor) finalizeNewTableTagCache(ctx context.Context, filePath string, idx int) {
	e.invalidateCustomTagsCache()
	if e.source != nil && e.source.reader != nil && !e.source.reader.currentVersioned() && e.source.reader.DocumentCount() <= 1 {
		e.source.customTagCount = idx + 1
		e.source.customTagCountReady = true
	}
	e.updateTableTagCache(ctx, filePath, idx)
}

// appendTableAggregateMetadataBatch 将多条表格语义单次合并追加到统一内部表格标引文件
// 入参: ctx 取消Context, page 零基页面索引，小于0时按各条目自身page字段归属, items 待追加条目列表
// 返回: error 编码、读取或提交错误
func (e *Editor) appendTableAggregateMetadataBatch(ctx context.Context, page int, items []tableMetadataItem) error {
	if len(items) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	base := e.source
	var err error
	if base == nil {
		base, err = e.importBaseContext(ctx)
		if err != nil {
			return err
		}
	}
	tagPath, tagIndex, found, err := e.findTableAggregateTag(ctx, base)
	if err != nil {
		return err
	}
	objects := make(map[string]map[string]bool)
	estBytes := 0
	if !found {
		estBytes = len(xml.Header) + len(tableNamespace) + 48
	}
	for _, item := range items {
		estBytes += len(item.payload)*2 + len(item.id) + 64
	}
	var outBuf bytes.Buffer
	outBuf.Grow(estBytes)
	if !found {
		outBuf.WriteString(xml.Header)
		outBuf.WriteString(`<Table xmlns="`)
		outBuf.WriteString(tableNamespace)
		outBuf.WriteString(`">`)
	}
	scopePage := page
	multiPage := false
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		var pageID string
		if item.scopeID != "" {
			pageID = item.scopeID
			scopePage = -1
			multiPage = true
		} else {
			itemPage := page
			if itemPage < 0 {
				itemPage = item.page
			}
			if itemPage < 0 || itemPage >= len(e.pages) {
				return fmt.Errorf("page index %d out of range", itemPage)
			}
			if !multiPage {
				if scopePage < 0 {
					scopePage = itemPage
				} else if scopePage != itemPage {
					scopePage = -1
					multiPage = true
				}
			}
			pageID = e.pages[itemPage].ID
		}
		if pageKey, objKey := editorResourceID(pageID), editorResourceID(item.id); pageKey != "" && objKey != "" {
			if objects[pageKey] == nil {
				objects[pageKey] = make(map[string]bool)
			}
			objects[pageKey][objKey] = true
		}
		appendRichTextEntryFragment(&outBuf, pageID, item.id, item.payload)
	}
	if found {
		fragments := outBuf.Bytes()
		existing, err := e.readStructureTagMaterialized(ctx, base, tagIndex, tagPath)
		if err != nil {
			return err
		}
		updated, ok := appendNamespacedXMLBeforeClosing(existing, "Table", tableNamespace, fragments)
		if !ok {
			root, parseErr := parseEditorXMLContext(ctx, existing)
			if parseErr != nil {
				return parseErr
			}
			if root.open == root.end {
				updated = editorPatchXML(existing, []editorXMLPatch{editorXMLContent(existing, root, fragments)})
			} else {
				updated = editorPatchXML(existing, []editorXMLPatch{{root.close, root.close, fragments}})
			}
		}
		if err := e.commitStructurePartsPageContext(ctx, base, map[string][]byte{tagPath: updated}, objects, tagIndex, scopePage, true); err != nil {
			return err
		}
		e.updateTableTagCache(ctx, tagPath, tagIndex)
		return nil
	}
	outBuf.WriteString("</Table>")
	tagData := outBuf.Bytes()
	filePath := packageAvailableName(base.reader, nil, e.packageName("Tags/Table.xml"))
	tag := CustomTag{TypeID: tableTagType, NameSpace: tableNamespace, FileLoc: "/" + filePath}
	if base.document.CustomTags.Path != "" && base.customTagCountReady {
		indexName := base.reader.ResPath(base.document.CustomTags.Path)
		if existing, readErr := base.reader.readFileViewContext(ctx, indexName); readErr == nil {
			entry, encErr := editorCustomTagEntryXML(nil, tag)
			if encErr == nil {
				entry = bytes.TrimPrefix(entry, []byte(xml.Header))
				if patched, ok := appendOFDXMLBeforeClosing(existing, "CustomTags", entry); ok {
					idx := base.customTagCount
					parts := map[string][]byte{filePath: tagData, indexName: patched}
					if err := e.commitStructurePartsPageContext(ctx, base, parts, objects, idx, scopePage, false); err != nil {
						return err
					}
					e.finalizeNewTableTagCache(ctx, filePath, idx)
					return nil
				}
			}
		}
	}
	name, indexData, container, entries, err := editorStructureIndexContext(ctx, base, nil)
	if err != nil {
		return err
	}
	entry, err := editorCustomTagEntryXML(container, tag)
	if err != nil {
		return err
	}
	parts := map[string][]byte{filePath: tagData}
	if container.open != container.end {
		entry = append(bytes.Clone(indexData[container.open:container.close]), entry...)
	}
	parts[name] = editorPatchXML(indexData, []editorXMLPatch{editorXMLContent(indexData, container, entry)})
	if base.document.CustomTags.Path == "" && name != base.reader.documentRoot {
		docName := base.reader.documentRoot
		docData, err := base.reader.readFileViewContext(ctx, docName)
		if err != nil {
			return err
		}
		doc, err := parseEditorXMLContext(ctx, docData)
		if err != nil {
			return err
		}
		parts[docName], err = editorXMLSetText(docData, doc, [][2]string{{"CustomTags", "/" + name}})
		if err != nil {
			return err
		}
	}
	idx := len(entries)
	if err := e.commitStructurePartsPageContext(ctx, base, parts, objects, idx, scopePage, false); err != nil {
		return err
	}
	e.finalizeNewTableTagCache(ctx, filePath, idx)
	return nil
}

// mutateTableAggregateMetadataScope 在聚合表格标引文件中按作用域更新或批量删除目标条目，支持模板与普通页隔离提交
// 入参: ctx 取消Context, page 零基页面索引, matchPages 匹配的作用域集合, targets 规范化对象标识集合, writeScopeID 写入作用域标识, writeObjKey 写入对象标识, isTemplate 是否模板作用域, index 标引入口序号, fragment 新Entry片段，nil表示删除
// 返回: bool 是否命中并完成处理, error 读取、隔离或提交错误
func (e *Editor) mutateTableAggregateMetadataScope(ctx context.Context, page int, matchPages, targets map[string]bool, writeScopeID, writeObjKey string, isTemplate bool, index int, fragment []byte) (bool, error) {
	if e.source == nil || page < 0 || page >= len(e.pages) || len(matchPages) == 0 || len(targets) == 0 {
		return false, nil
	}
	tags, err := e.source.reader.CustomTagsContext(ctx)
	if err != nil || index < 0 || index >= len(tags) {
		return false, err
	}
	tag := tags[index]
	name := e.source.reader.ResPath(tag.FileLoc)
	raw, err := e.readStructureTagMaterialized(ctx, e.source, index, name)
	if err != nil {
		return false, err
	}
	root, err := parseEditorXMLContext(ctx, raw)
	if err != nil {
		return false, err
	}
	var patches []editorXMLPatch
	matched := false
	replaced := false
	separated := false
	remainingEntries := 0
	for _, entryNode := range root.children {
		if entryNode.name.Local != "Entry" || entryNode.name.Space != tableNamespace {
			continue
		}
		var refPatches []editorXMLPatch
		hasTarget, hasOther := false, false
		for _, child := range entryNode.children {
			if child.name.Local != "ObjectRef" || child.name.Space != tableNamespace {
				continue
			}
			refPage := editorResourceID(child.attr("PageRef"))
			ids := structureObjectIDs(editorImportText(raw, child))
			var kept []string
			changed := false
			for _, objID := range ids {
				if matchPages[refPage] && targets[editorResourceID(objID)] {
					hasTarget = true
					changed = true
				} else {
					hasOther = true
					kept = append(kept, objID)
				}
			}
			if changed {
				if len(kept) == 0 {
					refPatches = append(refPatches, editorXMLPatch{start: child.start, end: child.end})
				} else {
					refPatches = append(refPatches, editorXMLContent(raw, child, []byte(strings.Join(kept, ","))))
				}
			}
		}
		if !hasTarget {
			remainingEntries++
			continue
		}
		matched = true
		if fragment != nil {
			if !hasOther {
				if !replaced {
					patches = append(patches, editorXMLPatch{start: entryNode.start, end: entryNode.end, data: fragment})
					replaced = true
					remainingEntries++
				} else {
					patches = append(patches, editorXMLPatch{start: entryNode.start, end: entryNode.end})
				}
			} else {
				patches = append(patches, refPatches...)
				if !replaced {
					separated = true
				}
				remainingEntries++
			}
		} else if !hasOther {
			patches = append(patches, editorXMLPatch{start: entryNode.start, end: entryNode.end})
		} else {
			patches = append(patches, refPatches...)
			remainingEntries++
		}
	}
	if fragment != nil {
		if !matched {
			return false, nil
		}
		if separated && !replaced {
			patches = append(patches, editorXMLPatch{start: root.close, end: root.close, data: fragment})
		}
	} else {
		if remainingEntries == 0 {
			if err := e.DeleteStructure(index); err != nil {
				return true, err
			}
			e.invalidateCustomTagsCache()
			return true, nil
		}
		if len(patches) == 0 {
			return true, nil
		}
	}
	updated := editorPatchXML(raw, patches)
	parts := make(map[string][]byte)
	name, err = e.isolateSharedTagFile(ctx, tags, index, name, "Tags/Table.xml", parts)
	if err != nil {
		return true, err
	}
	parts[name] = updated
	var objects map[string]map[string]bool
	if fragment != nil {
		if writeKey := editorResourceID(writeScopeID); writeKey != "" && writeObjKey != "" {
			objects = map[string]map[string]bool{writeKey: {writeObjKey: true}}
		}
	}
	scopePage := page
	if isTemplate {
		scopePage = -1
	}
	if err := e.commitStructurePartsPageContext(ctx, e.source, parts, objects, index, scopePage, true); err != nil {
		return true, err
	}
	e.updateTableTagCache(ctx, name, index)
	return true, nil
}

// deleteTableMetadataScope 按页面或模板作用域从聚合表格标引中移除指定表格条目，无剩余条目时清理标引文件
// 入参: page 零基页面索引, templateID 实际归属模板标识（空值表示普通页）, id 对象标识, entry 目标标引入口
// 返回: error 删除或提交错误
func (e *Editor) deleteTableMetadataScope(page int, templateID, id string, entry tableEntry) error {
	writeScopeID, isTemplate := e.tableWriteScopeID(page, templateID)
	matchPages := map[string]bool{editorResourceID(writeScopeID): true}
	if key := editorResourceID(entry.scopeID); key != "" {
		matchPages[key] = true
	}
	targets := make(map[string]bool, 2)
	for _, candidate := range []string{id, entry.objectID} {
		if key := editorResourceID(candidate); key != "" {
			targets[key] = true
		}
	}
	_, err := e.mutateTableAggregateMetadataScope(context.Background(), page, matchPages, targets, writeScopeID, "", isTemplate, entry.index, nil)
	return err
}

// collectTablePathAncestorIDs 收集被修改复合路径链上命中表格标引的祖先复合对象规范化标识
// 入参: page 零基页面索引, path 父复合路径, dst 结果标识集合
func (e *Editor) collectTablePathAncestorIDs(page int, path ObjectPath, dst map[string]bool) {
	if e.source == nil || dst == nil || page < 0 || page >= len(e.pages) {
		return
	}
	index := e.tableMetadataIndex()
	if len(index.entries) == 0 {
		return
	}
	scopeKeys := []string{editorResourceID(e.pages[page].ID)}
	if path.Template != "" {
		if keys, err := e.templateScopeKeys(page, path.Template); err == nil && len(keys) > 0 {
			scopeKeys = keys
		}
		for _, subKey := range e.tableTemplateTreeKeys([]string{path.Template}) {
			if !slices.Contains(scopeKeys, subKey) {
				scopeKeys = append(scopeKeys, subKey)
			}
		}
	}
	recordIfTable := func(id string) {
		key := editorResourceID(id)
		if key == "" {
			return
		}
		for _, scopeKey := range scopeKeys {
			if _, ok := index.entries[scopeKey+"/"+key]; ok {
				dst[key] = true
				return
			}
		}
	}
	if path.Template == "" && path.Annotation == "" && path.ID != "" {
		recordIfTable(path.ID)
	}
	for k := range path.Children {
		parent := ObjectPath{ID: path.ID, Template: path.Template, Annotation: path.Annotation, Children: path.Children[:k]}
		if member, err := e.CompositeObject(page, parent, path.Children[k]); err == nil && member.Object.Type == "CompositeObject" {
			recordIfTable(editorObjectID(member.Object))
		}
	}
}

// cleanupCompositeTableMetadata 清理模板作用域内被删除或解组对象关联的表格标引
// 入参: page 零基页面索引, path 父路径, ids 受影响的图元标识列表
// 返回: error 标引编辑或删除错误
func (e *Editor) cleanupCompositeTableMetadata(page int, path ObjectPath, ids []string) error {
	if path.Template == "" {
		return nil
	}
	if e.source == nil || len(ids) == 0 {
		return nil
	}
	scopeKeys, err := e.templateScopeKeys(page, path.Template)
	if err != nil {
		return err
	}
	for _, subKey := range e.tableTemplateTreeKeys([]string{path.Template}) {
		if !slices.Contains(scopeKeys, subKey) {
			scopeKeys = append(scopeKeys, subKey)
		}
	}
	if len(scopeKeys) == 0 {
		return nil
	}
	scopeSet := make(map[string]bool, len(scopeKeys))
	for _, key := range scopeKeys {
		scopeSet[key] = true
	}
	baseRemoved := make(map[string]bool, len(ids))
	for _, id := range ids {
		if key := editorResourceID(id); key != "" {
			baseRemoved[key] = true
		}
	}
	if len(baseRemoved) == 0 {
		return nil
	}
	index := e.tableMetadataIndex()
	if index.err != nil {
		return index.err
	}
	entries := make(map[int]bool)
	for _, scopeKey := range scopeKeys {
		for objKey := range baseRemoved {
			if entry, ok := index.entries[scopeKey+"/"+objKey]; ok {
				entries[entry.index] = true
			}
		}
	}
	if len(entries) == 0 {
		return nil
	}
	ctx := context.Background()
	order := slices.Sorted(maps.Keys(entries))
	for _, tagIdx := range slices.Backward(order) {
		tags, tagErr := e.source.reader.CustomTagsContext(ctx)
		if tagErr != nil {
			return tagErr
		}
		if tagIdx < 0 || tagIdx >= len(tags) {
			continue
		}
		linksByScope := make(map[string]map[string][]string, len(scopeKeys))
		removedByScope := make(map[string]map[string]bool, len(scopeKeys))
		for _, scopeKey := range scopeKeys {
			var remaps []map[string]string
			if pageRemaps := e.structureRemaps[scopeKey]; len(pageRemaps) > 0 {
				start := e.source.structureStarts[tagIdx][scopeKey]
				if start < len(pageRemaps) {
					remaps = pageRemaps[start:]
				}
			}
			links, err := structureRemapLinks(ctx, remaps)
			if err != nil {
				return err
			}
			removed := maps.Clone(baseRemoved)
			queue := slices.Collect(maps.Keys(removed))
			for len(queue) != 0 {
				cur := queue[len(queue)-1]
				queue = queue[:len(queue)-1]
				for _, target := range links[cur] {
					if !removed[target] {
						removed[target] = true
						queue = append(queue, target)
					}
				}
			}
			linksByScope[scopeKey] = links
			removedByScope[scopeKey] = removed
		}
		tag := tags[tagIdx]
		name := e.source.reader.ResPath(tag.FileLoc)
		data, readErr := e.source.reader.readFileViewContext(ctx, name)
		if readErr != nil {
			return readErr
		}
		kept := 0
		updated, rwErr := rewriteStructureReferences(ctx, data, tag, func(pageID string, objIDs []string) (string, []string, error) {
			scopeKey := editorResourceID(pageID)
			if !scopeSet[scopeKey] {
				kept += len(objIDs)
				return pageID, objIDs, nil
			}
			var remaining []string
			for _, objectID := range objIDs {
				if !richTextObjectRemoved(editorResourceID(objectID), linksByScope[scopeKey], removedByScope[scopeKey]) {
					remaining = append(remaining, objectID)
				}
			}
			kept += len(remaining)
			return pageID, remaining, nil
		})
		if rwErr != nil {
			return rwErr
		}
		if kept == 0 {
			if err := e.DeleteStructure(tagIdx); err != nil {
				return err
			}
			e.invalidateCustomTagsCache()
			continue
		}
		if bytes.Equal(data, updated) {
			continue
		}
		parts := make(map[string][]byte)
		name, err = e.isolateSharedTagFile(ctx, tags, tagIdx, name, "Tags/Table.xml", parts)
		if err != nil {
			return err
		}
		parts[name] = updated
		if err := e.commitAnnotationPartsContext(ctx, e.source, parts); err != nil {
			return err
		}
		e.updateTableTagCache(ctx, name, tagIdx)
	}
	return nil
}

// collectTableSnapshotItems 递归遍历复制后的组合对象树，提取全部表格待写标引条目
// 入参: object 复制后的目标对象, snapshot 来源编辑快照, items 待写入条目切片指针
// 返回: error 结构不一致或资源错误
func (e *Editor) collectTableSnapshotItems(object GraphicObject, snapshot *richTextSnapshot, items *[]tableMetadataItem) error {
	if snapshot == nil {
		return nil
	}
	if snapshot.table != nil {
		item, err := e.prepareTableMetadataItem(object, *snapshot.table)
		if err != nil {
			return err
		}
		*items = append(*items, item)
		return nil
	}
	if len(snapshot.children) == 0 {
		return nil
	}
	if object.Type != "CompositeObject" || object.CompositeObject == nil {
		return fmt.Errorf("copied composite structure differs")
	}
	resID := object.CompositeObject.ResourceID
	if resID == "" {
		return fmt.Errorf("copied composite structure differs")
	}
	definition, err := e.compositeDefinition(resID)
	if err != nil {
		return err
	}
	if definition == nil || definition.unit == nil {
		return fmt.Errorf("copied composite structure differs")
	}
	i, count := 0, 0
	for child := range definition.unit.objects() {
		if value := snapshot.children[i]; value != nil {
			if err := e.collectTableSnapshotItems(child, value, items); err != nil {
				return err
			}
			count++
		}
		i++
	}
	if count != len(snapshot.children) {
		return fmt.Errorf("copied composite structure differs")
	}
	return nil
}

// collectTableSnapshotItemsObjects 递归遍历对象列表及其快照，提取全部表格待写标引条目
// 入参: objects 复制后的目标对象列表, snapshot 来源编辑快照, items 待写入条目切片指针
// 返回: error 结构不一致或资源错误
func (e *Editor) collectTableSnapshotItemsObjects(objects []GraphicObject, snapshot *richTextSnapshot, items *[]tableMetadataItem) error {
	if snapshot == nil || len(snapshot.children) == 0 {
		return nil
	}
	count := 0
	for i, child := range objects {
		if value := snapshot.children[i]; value != nil {
			if err := e.collectTableSnapshotItems(child, value, items); err != nil {
				return err
			}
			count++
		}
	}
	if count != len(snapshot.children) {
		return fmt.Errorf("copied composite structure differs")
	}
	return nil
}

// captureTableSnapshot 仅递归捕获组合树中的表格标引快照，不重复处理富文本
// 入参: page 零基页面索引, object 根图形对象
// 返回: *richTextSnapshot 表格标引快照，无标引时为nil, error 标引或资源错误
func (e *Editor) captureTableSnapshot(page int, object GraphicObject) (*richTextSnapshot, error) {
	if object.Type != "CompositeObject" || object.CompositeObject == nil {
		return nil, nil
	}
	index := e.tableMetadataIndex()
	if index.err != nil || len(index.entries) == 0 {
		return nil, index.err
	}
	active := make(map[string]bool)
	var capture func(GraphicObject) (*richTextSnapshot, error)
	capture = func(cur GraphicObject) (*richTextSnapshot, error) {
		if cur.Type != "CompositeObject" || cur.CompositeObject == nil {
			return nil, nil
		}
		entry, err := e.tableEntry(page, editorObjectID(cur))
		if err == nil {
			if _, _, err := e.verifyTableObject(cur, entry); err != nil {
				return nil, err
			}
			meta := cloneTableMetadata(entry.metadata)
			return &richTextSnapshot{table: &meta}, nil
		}
		if !errors.Is(err, ErrNotTable) {
			return nil, err
		}
		resID := cur.CompositeObject.ResourceID
		if resID == "" {
			return nil, nil
		}
		if active[resID] {
			return nil, fmt.Errorf("cyclic composite resource")
		}
		active[resID] = true
		defer delete(active, resID)
		definition, err := e.compositeDefinition(resID)
		if err != nil {
			return nil, err
		}
		if definition == nil || definition.unit == nil {
			return nil, nil
		}
		var snapshot *richTextSnapshot
		i := 0
		for child := range definition.unit.objects() {
			value, err := capture(child)
			if err != nil {
				return nil, err
			}
			if value != nil {
				if snapshot == nil {
					snapshot = &richTextSnapshot{children: make(map[int]*richTextSnapshot)}
				}
				snapshot.children[i] = value
			}
			i++
		}
		return snapshot, nil
	}
	return capture(object)
}

// captureTableSnapshotObjects 仅捕获对象列表中的表格标引快照
// 入参: page 零基页面索引, objects 图形对象列表
// 返回: *richTextSnapshot 表格标引快照，无标引时为nil, error 标引或资源错误
func (e *Editor) captureTableSnapshotObjects(page int, objects []GraphicObject) (*richTextSnapshot, error) {
	index := e.tableMetadataIndex()
	if index.err != nil || len(index.entries) == 0 {
		return nil, index.err
	}
	var snapshot *richTextSnapshot
	for i, child := range objects {
		value, err := e.captureTableSnapshot(page, child)
		if err != nil {
			return nil, err
		}
		if value != nil {
			if snapshot == nil {
				snapshot = &richTextSnapshot{children: make(map[int]*richTextSnapshot)}
			}
			snapshot.children[i] = value
		}
	}
	return snapshot, nil
}

// copyTableMetadata 在同文档或跨文档复制粘贴时递归迁移嵌套组合与注解中的表格标引，并单次批量写入
// 入参: ctx 取消Context, source 来源编辑器, sourcePage 来源页索引, ids 来源正文标识, annotations 来源注解标识, page 目标页索引, copied 目标正文标识, copiedNotes 目标注解标识
// 返回: error 读取、结构校验或批量写入错误
func (e *Editor) copyTableMetadata(ctx context.Context, source *Editor, sourcePage int, ids, annotations []string, page int, copied, copiedNotes []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	metadata := source.tableMetadataIndex()
	if metadata.err != nil || len(metadata.entries) == 0 {
		return metadata.err
	}
	type capturedTarget struct {
		dstID    string
		snapshot *richTextSnapshot
	}
	var capturedObjects []capturedTarget
	var capturedAnnotations []capturedTarget
	captureErr := func() error {
		unbindSrc, err := source.bindPageIndexContext(ctx, sourcePage)
		if err != nil {
			return err
		}
		defer unbindSrc()
		for i, id := range ids {
			if err := ctx.Err(); err != nil {
				return err
			}
			if i >= len(copied) {
				continue
			}
			srcLayer, srcIdx, err := source.findObject(sourcePage, id)
			if err != nil {
				return err
			}
			snapshot, err := source.captureTableSnapshot(sourcePage, srcLayer.Objects[srcIdx])
			if err != nil {
				return err
			}
			if snapshot != nil {
				capturedObjects = append(capturedObjects, capturedTarget{dstID: copied[i], snapshot: snapshot})
			}
		}
		for i, id := range annotations {
			if err := ctx.Err(); err != nil {
				return err
			}
			if i >= len(copiedNotes) {
				continue
			}
			before, err := source.Annotation(sourcePage, id)
			if err != nil {
				return err
			}
			if before.Appearance == nil {
				continue
			}
			snapshot, err := source.captureTableSnapshotObjects(sourcePage, before.Appearance.Objects)
			if err != nil {
				return err
			}
			if snapshot != nil {
				capturedAnnotations = append(capturedAnnotations, capturedTarget{dstID: copiedNotes[i], snapshot: snapshot})
			}
		}
		return nil
	}()
	if captureErr != nil {
		return captureErr
	}
	if len(capturedObjects) == 0 && len(capturedAnnotations) == 0 {
		return nil
	}
	unbindDst, err := e.bindPageIndexContext(ctx, page)
	if err != nil {
		return err
	}
	defer unbindDst()
	var items []tableMetadataItem
	for _, entry := range capturedObjects {
		if err := ctx.Err(); err != nil {
			return err
		}
		dstLayer, dstIdx, err := e.findObject(page, entry.dstID)
		if err != nil {
			return err
		}
		if err := e.collectTableSnapshotItems(dstLayer.Objects[dstIdx], entry.snapshot, &items); err != nil {
			return err
		}
	}
	for _, entry := range capturedAnnotations {
		if err := ctx.Err(); err != nil {
			return err
		}
		after, err := e.Annotation(page, entry.dstID)
		if err != nil {
			return err
		}
		if after.Appearance == nil {
			return fmt.Errorf("copied annotation structure differs")
		}
		if err := e.collectTableSnapshotItemsObjects(after.Appearance.Objects, entry.snapshot, &items); err != nil {
			return err
		}
	}
	return e.putTableMetadataBatch(ctx, page, items)
}
