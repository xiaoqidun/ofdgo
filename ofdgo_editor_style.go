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
	"encoding/xml"
	"errors"
	"fmt"
	"image/color"
	"math"
	"slices"
	"strconv"
	"strings"
)

// 格式刷支持的样式快照类别常量
const (
	StyleKindText      StyleKind = "text"
	StyleKindPath      StyleKind = "path"
	StyleKindImage     StyleKind = "image"
	StyleKindTableCell StyleKind = "tableCell"
)

// StyleKind 标识样式快照所属的对象类别
type StyleKind string

// TextStyleSnapshot 保存字符与段落的完整文字样式快照，支持普通文字、富文本与单元格文字互通
type TextStyleSnapshot struct {
	Format    TextFormat
	Layout    TextLayout
	Paragraph RichTextParagraph
	HasLayout bool
	CharOnly  bool
	Graphic   *GraphicObject
}

// TableCellStyleSnapshot 保存表格单元格外观与格内文字的完整样式快照
type TableCellStyleSnapshot struct {
	Background string
	VAlign     TableVerticalAlign
	Padding    *TablePadding
	Borders    TableBorderSides
	Text       TextStyleSnapshot
}

// StyleSnapshot 保存可跨页复用的独立样式快照，源对象修改或删除后仍保持有效
type StyleSnapshot struct {
	Kind      StyleKind
	Graphic   *GraphicObject
	Text      *TextStyleSnapshot
	TableCell *TableCellStyleSnapshot
	scope     []*parsedRes
}

// styleApplyTarget 描述展开后的单个样式应用目标
type styleApplyTarget struct {
	kind       string
	path       ObjectPath
	parent     ObjectPath
	childIndex int
	scoped     bool
	member     CompositeMember
}

// ObjectStyle 对象外观，nil字段保持原值，颜色的Alpha为nil时保留原颜色透明度
// Visible为nil时保留原值，为false时隐藏对象且保留原Alpha不透明度
// StyleObjects使用对象坐标毫米，StyleCompositeObjects的线宽、虚线长度及偏移使用页面毫米
// Cap为端点样式，Join为转角样式，MiterLimit为尖角截断值，DashPattern为虚线间隔序列
type ObjectStyle struct {
	Alpha       *int
	Visible     *bool
	Fill        *bool
	Stroke      *bool
	FillColor   *FillColor
	StrokeColor *StrokeColor
	LineWidth   *float64
	MiterLimit  *float64
	DashPattern *string
	DashOffset  *float64
	Cap         *string
	Join        *string
}

// ImageBorderStyle 图片边框增量，nil字段及未指定的颜色透明度保留原值，尺寸单位为毫米
type ImageBorderStyle struct {
	Enabled          *bool
	LineWidth        *float64
	HorizontalRadius *float64
	VerticalRadius   *float64
	Color            *StrokeColor
}

// ObjectAppearance 对象外观组合更新，nil字段保持原值
// SetLink为true时更新链接，Link为nil时删除链接
type ObjectAppearance struct {
	Style         ObjectStyle
	SetLink       bool
	Link          *AnnotationLink
	Border        *ImageBorderStyle
	FillPattern   *PatternStyle
	StrokePattern *PatternStyle
}

// editorDrawParamScope 描述编辑器绘制参数继承解析的单个资源层级
type editorDrawParamScope struct {
	key    string
	parsed *parsedRes
}

// PathStyle 描述路径对象的页面坐标样式增量，nil字段保持原值
// LineWidth为页面坐标毫米，应用时按对象CTM自动折算为局部线宽
// 开放图形自动禁填并保留描边，闭合图形不可同时关闭填充与描边
type PathStyle struct {
	Fill        *bool
	Stroke      *bool
	FillColor   *FillColor
	StrokeColor *StrokeColor
	LineWidth   *float64
	Alpha       *int
	Cap         *string
	Join        *string
	MiterLimit  *float64
	DashPattern *string
	DashOffset  *float64
}

// editorStyleColor 替换色值时保留未指定的颜色透明度
// 入参: color 新颜色, before 原有效颜色
// 返回: *FillColor 独立颜色
func editorStyleColor(color, before *FillColor) *FillColor {
	result := cloneEditorData(color)
	if result != nil && result.Alpha == nil && before != nil {
		result.Alpha = cloneEditorData(before.Alpha)
	}
	return result
}

// copyEditorPathStyle 按页面描边倍率复制路径外观，保留目标几何及开放图形禁填规则
// 入参: to 目标路径, from 来源路径, scale 来源与目标的描边倍率比
// 返回: PathObject 独立路径副本, error 缩放编码错误
func copyEditorPathStyle(to, from PathObject, scale float64) (PathObject, error) {
	from = cloneEditorData(from)
	prevStroke := cloneEditorData(to.StrokeColor)
	to.Fill, to.Stroke, to.Alpha = from.Fill, from.Stroke, from.Alpha
	to.FillColor, to.StrokeColor = from.FillColor, from.StrokeColor
	to.LineWidth, to.Cap, to.Join, to.MiterLimit = from.LineWidth, from.Cap, from.Join, from.MiterLimit
	to.LineWidthSet = from.LineWidthSet
	to.MiterLimitSet = from.MiterLimitSet
	to.DashPattern, to.DashOffset, to.DashPatternSet = from.DashPattern, from.DashOffset, true
	if to.LineWidth == 0 && !to.LineWidthSet {
		to.LineWidth = defaultPathLineWidth
	}
	if to.Cap == "" {
		to.Cap = "Butt"
	}
	if to.Join == "" {
		to.Join = "Miter"
	}
	if to.MiterLimit == 0 && !to.MiterLimitSet {
		to.MiterLimit = defaultMiterLimit
	}
	if to.DashOffset == nil {
		zero := 0.0
		to.DashOffset = &zero
	}
	if scale != 1 {
		to.LineWidth *= scale
		var err error
		to.DashPattern, err = scaleTextNumbers(to.DashPattern, scale)
		if err != nil {
			return PathObject{}, err
		}
		value := *to.DashOffset * scale
		to.DashOffset = &value
	}
	kind, _ := to.Shape()
	if kind == "" {
		kind, _, _ = to.ShapeFrame()
	}
	if kind.IsOpen() {
		fill, stroke := false, true
		to.Fill, to.Stroke = &fill, &stroke
		if from.Stroke != nil && !*from.Stroke {
			if from.FillColor != nil && (from.Fill == nil || *from.Fill) {
				to.StrokeColor = (*StrokeColor)(cloneEditorData(from.FillColor))
			} else if to.StrokeColor == nil {
				to.StrokeColor = prevStroke
			}
		}
		to.FillColor = nil
	}
	return to, nil
}

// styleTargetPathKey 生成用于去重的对象路径规范键
// 入参: path 对象路径
// 返回: string 规范键
func styleTargetPathKey(path ObjectPath) string {
	var b strings.Builder
	switch {
	case path.ID != "":
		b.WriteString("id:")
		b.WriteString(path.ID)
	case path.Template != "":
		b.WriteString("tpl:")
		b.WriteString(path.Template)
	case path.Annotation != "":
		b.WriteString("ann:")
		b.WriteString(path.Annotation)
	case path.Signature != "":
		b.WriteString("sig:")
		b.WriteString(path.Signature)
	}
	for _, index := range path.Children {
		b.WriteByte('/')
		b.WriteString(strconv.Itoa(index))
	}
	return b.String()
}

// styleTargetCompatible 判断样式快照类别与展开目标类型是否兼容
// 入参: kind 样式快照类别, targetKind 目标对象分类
// 返回: bool 是否允许套用
func styleTargetCompatible(kind StyleKind, targetKind string) bool {
	switch kind {
	case StyleKindPath:
		return targetKind == "path"
	case StyleKindImage:
		return targetKind == "image"
	case StyleKindText, StyleKindTableCell:
		return targetKind == "text" || targetKind == "richText" || targetKind == "table"
	default:
		return false
	}
}

// tableEffectiveCellBorder 解析单元格某条边的生效边框，空边继承表格默认边框
// 入参: t 表格模型, side 单元格覆盖边框
// 返回: TableBorder 生效边框
func tableEffectiveCellBorder(t Table, side *TableBorder) TableBorder {
	if side == nil {
		return t.effectiveDefaultBorder()
	}
	if side.Style == TableBorderNone {
		return TableBorder{Style: TableBorderNone}
	}
	return resolveVisibleTableBorder(mergeTableBorder(t.effectiveDefaultBorder(), *side))
}

// pickVisibleTableBorder 从候选中优先选择可见边框，均不可见时返回无线
// 入参: borders 候选边框列表
// 返回: TableBorder 选定边框
func pickVisibleTableBorder(borders ...TableBorder) TableBorder {
	for _, b := range borders {
		if b.Style != "" && b.Style != TableBorderNone {
			return b
		}
	}
	return TableBorder{Style: TableBorderNone}
}

// applyTextSnapshotToRichText 将文字样式快照应用到富文本，保留原文本与自动宽度策略
// 入参: rt 目标富文本, snap 文字样式快照, inTable 是否位于表格单元格内
func applyTextSnapshotToRichText(rt *RichText, snap TextStyleSnapshot, inTable bool) {
	if len(rt.Runs) == 0 {
		rt.Runs = []RichTextRun{{Format: snap.Format}}
	} else {
		for i := range rt.Runs {
			dst := &rt.Runs[i].Format
			if snap.Format.Font != "" {
				dst.Font = snap.Format.Font
			}
			if snap.Format.Size > 0 {
				dst.Size = snap.Format.Size
			}
			if snap.Format.Color != "" {
				dst.Color = snap.Format.Color
			}
			dst.Bold = snap.Format.Bold
			dst.Italic = snap.Format.Italic
			dst.Underline = snap.Format.Underline
			dst.Strikeout = snap.Format.Strikeout
			dst.Shadow = snap.Format.Shadow
			dst.Background = snap.Format.Background
		}
		merged := rt.Runs[:1]
		for i := 1; i < len(rt.Runs); i++ {
			if merged[len(merged)-1].Format == rt.Runs[i].Format {
				merged[len(merged)-1].Text += rt.Runs[i].Text
			} else {
				merged = append(merged, rt.Runs[i])
			}
		}
		rt.Runs = merged
	}
	if snap.HasLayout && !snap.CharOnly {
		align := snap.Paragraph.Align
		if align == "" {
			align = snap.Layout.Align
		}
		if align != "" {
			rt.Layout.Align = align
		}
		if snap.Paragraph.LineHeight != nil {
			rt.Layout.LineHeight = *snap.Paragraph.LineHeight
		} else {
			rt.Layout.LineHeight = snap.Layout.LineHeight
		}
		if snap.Paragraph.LetterSpacing != nil {
			rt.Layout.LetterSpacing = *snap.Paragraph.LetterSpacing
		} else {
			rt.Layout.LetterSpacing = snap.Layout.LetterSpacing
		}
		if snap.Paragraph.LeftIndent != nil {
			rt.Layout.LeftIndent = *snap.Paragraph.LeftIndent
		} else {
			rt.Layout.LeftIndent = snap.Layout.LeftIndent
		}
		if snap.Paragraph.RightIndent != nil {
			rt.Layout.RightIndent = *snap.Paragraph.RightIndent
		} else {
			rt.Layout.RightIndent = snap.Layout.RightIndent
		}
		if snap.Paragraph.FirstLineIndent != nil {
			rt.Layout.FirstLineIndent = *snap.Paragraph.FirstLineIndent
		} else {
			rt.Layout.FirstLineIndent = snap.Layout.FirstLineIndent
		}
		if !inTable {
			rt.Layout.Wrap = snap.Layout.Wrap
		}
		rt.Paragraphs = nil
	}
	if inTable {
		rt.Layout.Wrap = true
	}
}

// safeStrokeScale 将奇异或非有限描边倍率归一化为1，避免样式换算除零
// 入参: scale 原始描边倍率
// 返回: float64 安全的正有限描边倍率
func safeStrokeScale(scale float64) float64 {
	if scale > 0 && finite(scale) {
		return scale
	}
	return 1
}

// editorStrokeScale 获取路径在页面坐标中的描边倍率，与渲染器保持一致
// 入参: ctm 对象变换
// 返回: float64 描边倍率
func editorStrokeScale(ctm string) float64 {
	m := NewMatrix(ctm)
	return safeStrokeScale(math.Sqrt(math.Abs(m.a*m.d - m.b*m.c)))
}

// validateEditorStroke 校验路径描边尺寸、端点和虚线
// 入参: path 路径对象
// 返回: error 错误信息
func validateEditorStroke(path PathObject) error {
	if path.Join != "" && path.Join != "Miter" && path.Join != "Round" && path.Join != "Bevel" {
		return fmt.Errorf("invalid line join %q", path.Join)
	}
	if !finite(path.LineWidth) || path.LineWidth < 0 || !finite(path.MiterLimit) || path.MiterLimit < 0 {
		return fmt.Errorf("invalid path stroke dimensions")
	}
	if path.Cap != "" && path.Cap != "Butt" && path.Cap != "Round" && path.Cap != "Square" {
		return fmt.Errorf("invalid line cap %q", path.Cap)
	}
	if path.DashOffset != nil && !finite(*path.DashOffset) {
		return fmt.Errorf("invalid dash offset")
	}
	if path.DashPattern == "" {
		return nil
	}
	values, err := creationNumbers(path.DashPattern, len(strings.Fields(path.DashPattern)))
	if err != nil {
		return err
	}
	if len(values) < 2 {
		return fmt.Errorf("dash pattern requires at least two lengths")
	}
	total := 0.0
	for _, value := range values {
		if value < 0 {
			return fmt.Errorf("dash lengths must not be negative")
		}
		total += value
	}
	if total == 0 {
		return fmt.Errorf("dash pattern must have a positive length")
	}
	if !finite(total) || len(values)%2 != 0 && !finite(total*2) {
		return fmt.Errorf("dash period overflow")
	}
	return nil
}

// validateImageBorderStyle 校验图片边框增量中的数值尺寸
// 入参: style 边框增量
// 返回: error 尺寸错误
func validateImageBorderStyle(style ImageBorderStyle) error {
	for _, value := range []*float64{style.LineWidth, style.HorizontalRadius, style.VerticalRadius} {
		if value != nil && (!finite(*value) || *value < 0) {
			return fmt.Errorf("border dimensions must be finite and nonnegative")
		}
	}
	return nil
}

// applyImageBorderStyle 将已校验的边框增量应用到图片对象，保留未修改字段及颜色透明度
// 入参: object 图片对象指针, style 边框增量
func applyImageBorderStyle(object *ImageObject, style ImageBorderStyle) {
	if style.Enabled != nil && !*style.Enabled {
		object.Border = nil
		return
	}
	border := cloneEditorData(object.Border)
	if border == nil {
		if style == (ImageBorderStyle{}) {
			return
		}
		border = &ImageBorder{}
	}
	if style.LineWidth != nil {
		border.LineWidth = cloneEditorData(style.LineWidth)
	}
	if style.HorizontalRadius != nil {
		border.HorizonalCornerRadius = *style.HorizontalRadius
	}
	if style.VerticalRadius != nil {
		border.VerticalCornerRadius = *style.VerticalRadius
	}
	if style.Color != nil {
		border.BorderColor = (*StrokeColor)(editorStyleColor((*FillColor)(style.Color), (*FillColor)(border.BorderColor)))
	}
	object.Border = border
}

// StylePath 按页面坐标增量更新单个路径样式，保留未指定属性并处理CTM线宽折算与开放图形禁填规则
// 可用于NewShape创建后配置样式，或配合Editor.UpdateObject写入文档
// 入参: object 原路径对象, style 样式增量
// 返回: PathObject 独立更新后的路径对象, error 样式校验错误
func StylePath(object PathObject, style PathStyle) (PathObject, error) {
	object = cloneEditorData(object)
	if style.Alpha != nil {
		if *style.Alpha < 0 || *style.Alpha > 255 {
			return PathObject{}, fmt.Errorf("alpha must be between 0 and 255")
		}
		alpha := *style.Alpha
		object.Alpha = &alpha
	}
	fill := object.Fill != nil && *object.Fill
	stroke := object.Stroke == nil || *object.Stroke
	if style.Fill != nil {
		fill = *style.Fill
	}
	if style.Stroke != nil {
		stroke = *style.Stroke
	}
	kind, _ := object.Shape()
	if kind == "" {
		kind, _, _ = object.ShapeFrame()
	}
	openShape := kind.IsOpen()
	if openShape {
		fill, stroke = false, true
	}
	if !fill && !stroke {
		if style.Fill == nil || style.Stroke == nil {
			stroke = true
		} else {
			return PathObject{}, fmt.Errorf("fill or stroke must be enabled")
		}
	}
	if style.Fill != nil || fill != (object.Fill != nil && *object.Fill) {
		value := fill
		object.Fill = &value
	}
	if style.Stroke != nil || stroke != (object.Stroke == nil || *object.Stroke) {
		value := stroke
		object.Stroke = &value
	}
	if style.LineWidth != nil {
		width := *style.LineWidth
		if !finite(width) || width < 0 {
			return PathObject{}, fmt.Errorf("line width must be nonnegative and finite")
		}
		if scale := editorStrokeScale(object.CTM); width != object.LineWidth*scale {
			object.LineWidth = width / scale
		}
		object.LineWidthSet = width == 0
	}
	if openShape {
		object.FillColor = nil
	} else if style.FillColor != nil {
		object.FillColor = editorStyleColor(style.FillColor, object.FillColor)
	}
	if style.StrokeColor != nil {
		object.StrokeColor = (*StrokeColor)(editorStyleColor((*FillColor)(style.StrokeColor), (*FillColor)(object.StrokeColor)))
	}
	strokeAttrs := style.Cap != nil || style.Join != nil || style.MiterLimit != nil || style.DashPattern != nil || style.DashOffset != nil
	if style.Cap != nil {
		object.Cap = *style.Cap
	}
	if style.Join != nil {
		object.Join = *style.Join
	}
	if style.MiterLimit != nil {
		object.MiterLimit = *style.MiterLimit
		object.MiterLimitSet = object.MiterLimit == 0
	}
	if style.DashPattern != nil {
		object.DashPattern = *style.DashPattern
		object.DashPatternSet = object.DashPattern == ""
	}
	if style.DashOffset != nil {
		object.DashOffset = cloneEditorData(style.DashOffset)
	}
	if strokeAttrs {
		if err := validateEditorStroke(object); err != nil {
			return PathObject{}, err
		}
	}
	fitShapeBoundary(&object)
	return object, nil
}

// ApplyAppearance 原子更新外观、链接、图片边框及图案布局，支持一次撤销
// 入参: page 页面索引, ids 对象标识, appearance 外观增量
// 返回: error 错误信息
func (e *Editor) ApplyAppearance(page int, ids []string, appearance ObjectAppearance) error {
	return e.Transaction(func(editor *Editor) error {
		if appearance.SetLink {
			if err := editor.SetObjectLink(page, ids, appearance.Link); err != nil {
				return err
			}
		}
		if appearance.Border != nil {
			if err := editor.StyleImageBorders(page, ids, *appearance.Border); err != nil {
				return err
			}
		}
		if err := editor.StyleObjects(page, ids, appearance.Style); err != nil {
			return err
		}
		for i, pattern := range []*PatternStyle{appearance.FillPattern, appearance.StrokePattern} {
			if pattern != nil {
				if err := editor.StylePatterns(page, ids, i == 1, *pattern); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// DrawParam 读取绘制参数，resolved为true时合并继承链，返回独立副本
// 入参: id 资源标识, resolved 是否解析继承
// 返回: *DrawParam 绘制参数, error 错误信息
func (e *Editor) DrawParam(id string, resolved bool) (*DrawParam, error) {
	if resolved {
		draw, err := e.editorDrawParam(id, make(map[string]bool))
		if err != nil {
			return nil, err
		}
		return cloneEditorData(draw), nil
	}
	for _, scope := range e.drawParamScopes() {
		if value := e.lookupDrawParamInScope(scope, id); value != nil {
			return cloneEditorData(value), nil
		}
	}
	return nil, &EditError{Code: EditUnsupportedStyle, Err: fmt.Errorf("draw parameter %q not found", id)}
}

// SetObjectDrawParam 修改对象的绘制参数引用，保留局部覆盖和原文扩展，空标识恢复图层继承
// 入参: page 页面索引, ids 对象标识, id 绘制参数标识
// 返回: error 错误信息
func (e *Editor) SetObjectDrawParam(page int, ids []string, id string) error {
	defer e.bindPageIndex(page)()
	if _, err := e.editorDrawParam(id, make(map[string]bool)); err != nil {
		return err
	}
	objects, indexes, err := e.selectedObjects(page, ids)
	if err != nil {
		return err
	}
	origins := make(map[string]*editorObjectOrigin)
	for i, object := range objects {
		if object.Type != "TextObject" && object.Type != "PathObject" && object.Type != "ImageObject" && object.Type != "CompositeObject" && object.Type != "CompositeGraphicUnit" {
			return fmt.Errorf("object %q does not support draw parameters", ids[i])
		}
		origin := e.objectOrigin(ids[i])
		if origin != nil && origin.node.attr("DrawParam") == id {
			continue
		}
		var data []byte
		if origin != nil {
			before, resolveErr := e.resolveEditorStyle(origin.object, e.pages[page].Content.Layer[indexes[i].layer].DrawParam)
			if resolveErr != nil {
				return resolveErr
			}
			oldXML, encodeErr := editorObjectXML(before)
			if encodeErr != nil {
				return encodeErr
			}
			comparison := object
			switch comparison.Type {
			case "TextObject":
				copied := *comparison.TextObject
				copied.DrawParam = ""
				comparison.TextObject = &copied
			case "PathObject":
				copied := *comparison.PathObject
				copied.DrawParam = ""
				comparison.PathObject = &copied
			case "ImageObject":
				copied := *comparison.ImageObject
				copied.DrawParam = ""
				comparison.ImageObject = &copied
			}
			newXML, encodeErr := editorObjectXML(comparison)
			if encodeErr != nil {
				return encodeErr
			}
			data, err = editorXMLMerge(origin.data, origin.node, oldXML, newXML)
			if err == nil {
				data, err = editorXMLStandalone(data, origin.node)
			}
		} else {
			data, err = editorObjectXML(object)
		}
		if err != nil {
			return err
		}
		root, err := parseEditorXML(data)
		if err != nil {
			return err
		}
		if id == "" {
			before, encodeErr := editorXMLContainer(root.name.Local, ofdAttrs{{Name: xml.Name{Local: "DrawParam"}, Value: root.attr("DrawParam")}}, nil)
			if encodeErr != nil {
				return encodeErr
			}
			after, encodeErr := editorXMLContainer(root.name.Local, nil, nil)
			if encodeErr != nil {
				return encodeErr
			}
			data, err = editorXMLMerge(data, root, before, after)
		} else {
			data, err = editorXMLAttribute(data, root, "DrawParam", id)
		}
		if err != nil {
			return err
		}
		next := GraphicObject{Type: object.Type}
		next.setCompositeState(object.compositeState())
		var target any
		switch object.Type {
		case "TextObject":
			next.TextObject = new(TextObject)
			target = next.TextObject
		case "PathObject":
			next.PathObject = new(PathObject)
			target = next.PathObject
		case "ImageObject":
			next.ImageObject = new(ImageObject)
			target = next.ImageObject
		default:
			next.CompositeObject = new(CompositeObject)
			target = next.CompositeObject
		}
		if err := xml.Unmarshal(data, target); err != nil {
			return err
		}
		next, err = e.resolveEditorStyle(next, e.pages[page].Content.Layer[indexes[i].layer].DrawParam)
		if err != nil {
			return err
		}
		if next.Type == "TextObject" && next.TextObject.Font == object.TextObject.Font && next.TextObject.Size == object.TextObject.Size {
			next.TextObject.layout = object.TextObject.layout
		}
		switch next.Type {
		case "TextObject":
			next.TextObject.DrawParam = id
		case "PathObject":
			next.PathObject.DrawParam = id
		case "ImageObject":
			next.ImageObject.DrawParam = id
		case "CompositeObject":
			next.CompositeObject.states = object.CompositeObject.states
		}
		root, err = parseEditorXML(data)
		if err != nil {
			return err
		}
		updated := &editorObjectOrigin{editor: e, document: e.documentIdentity(), data: data, node: root, object: next}
		if origin != nil {
			updated.page, root.parent = origin.page, origin.node.parent
		} else {
			content := &editorXML{name: xml.Name{Local: "Content"}}
			root.parent = &editorXML{name: xml.Name{Local: "Layer"}, parent: content, children: []*editorXML{root}}
			content.children = []*editorXML{root.parent}
		}
		objects[i], origins[ids[i]] = next, updated
	}
	return e.updateObjectOrigins(page, objects, true, origins)
}

// AddDrawParam 注册绘制参数，保留继承引用，未引用的资源不写入文档
// 入参: draw 绘制参数，ID由编辑器分配
// 返回: string 资源标识, error 错误信息
func (e *Editor) AddDrawParam(draw DrawParam) (string, error) {
	ctx := context.Background()
	if e.output != nil && e.output.ctx != nil {
		ctx = e.output.ctx
	}
	id, err := e.addDrawParam(ctx, draw)
	if err == nil {
		e.pinResource(id)
	}
	return id, err
}

// StyleObjects 原子更新对象透明度、无损显隐及文字、路径的填充和描边样式
// 入参: page 页面索引, ids 对象标识, style 待修改属性
// 返回: error 错误信息
func (e *Editor) StyleObjects(page int, ids []string, style ObjectStyle) error {
	defer e.bindPageIndex(page)()
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil {
		return err
	}
	for i := range objects {
		if style.Fill != nil || style.Stroke != nil || style.FillColor != nil || style.StrokeColor != nil || style.LineWidth != nil || style.MiterLimit != nil || style.DashPattern != nil || style.DashOffset != nil || style.Cap != nil || style.Join != nil {
			capability, err := e.ObjectCapabilities(page, ids[i])
			if err != nil {
				return err
			}
			if !capability.Paint {
				return fmt.Errorf("object %q cannot be painted: %w", ids[i], capability.editError())
			}
		}
		objects[i], err = e.styleObject(objects[i], style)
		if err != nil {
			return err
		}
	}
	return e.updateObjects(page, objects, true)
}

// CopyStyle 将同类型对象的外观复制到选区，不复制内容、位置、资源数据或动作
// 文字复制字体、字号、填充、描边及透明度，沿用目标段落设置；字体标识须属于当前文档
// 描边按页面中的实际线宽和虚线长度复制，保持目标变换
// 入参: page 目标页面索引, ids 目标对象标识, source 样式来源快照
// 返回: error 错误信息
func (e *Editor) CopyStyle(page int, ids []string, source GraphicObject) (err error) {
	defer e.bindPageIndex(page)()
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil || len(objects) == 0 {
		return err
	}
	for _, object := range objects {
		if object.Type != source.Type {
			return fmt.Errorf("style requires objects of the same type")
		}
	}
	rollback := e.snapshotResources()
	defer func() {
		if err != nil {
			e.restoreResources(rollback)
		}
	}()
	source, err = e.promoteStyleResources(source, e.styleSourceScope(source), e.pageScope, false)
	if err != nil {
		return err
	}
	if err := e.validateCopyStyle(source); err != nil {
		return err
	}
	source, err = e.explicitDefaultPaint(source)
	if err != nil {
		return err
	}
	if source.Type == "TextObject" {
		objects, err = e.styleTextObjects(objects, TextStyle{Font: source.TextObject.Font, Size: source.TextObject.Size})
		if err != nil {
			return err
		}
		for i := range objects {
			text := objects[i].TextObject
			style, err := copyEditorPathStyle(text.pathStyle(), source.TextObject.pathStyle(), editorStrokeScale(source.TextObject.CTM)/editorStrokeScale(text.CTM))
			if err != nil {
				return err
			}
			updated := text.withPathStyle(style)
			updated.Weight = source.TextObject.Weight
			updated.Italic = source.TextObject.Italic
			objects[i].TextObject = &updated
		}
		return e.UpdateObjects(page, objects)
	}
	for i, object := range objects {
		object = cloneEditorData(object)
		switch source.Type {
		case "PathObject":
			path, err := copyEditorPathStyle(*object.PathObject, *source.PathObject, editorStrokeScale(source.PathObject.CTM)/editorStrokeScale(object.PathObject.CTM))
			if err != nil {
				return err
			}
			fitShapeBoundary(&path)
			object.PathObject = &path
		case "ImageObject":
			object.ImageObject.Alpha = cloneEditorData(source.ImageObject.Alpha)
			object.ImageObject.Border = cloneEditorData(source.ImageObject.Border)
		}
		objects[i] = object
	}
	return e.updateObjects(page, objects, true)
}

// StyleImageBorders 原子修改图片边框，保留未修改的颜色、线型及原文扩展
// 入参: page 页面索引, ids 图片标识, style 边框增量
// 返回: error 错误信息
func (e *Editor) StyleImageBorders(page int, ids []string, style ImageBorderStyle) error {
	defer e.bindPageIndex(page)()
	if err := validateImageBorderStyle(style); err != nil {
		return err
	}
	if style.Color != nil {
		if err := e.editorColor((*FillColor)(style.Color)); err != nil {
			return err
		}
	}
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil {
		return err
	}
	for i := range objects {
		if objects[i].Type != "ImageObject" {
			return fmt.Errorf("object %q is not an image", ids[i])
		}
		applyImageBorderStyle(objects[i].ImageObject, style)
	}
	return e.updateObjects(page, objects, true)
}

// SetImageBorders 原子替换图片边框，nil移除边框
// 入参: page 页面索引, ids 图片标识, border 边框样式
// 返回: error 错误信息
func (e *Editor) SetImageBorders(page int, ids []string, border *ImageBorder) error {
	defer e.bindPageIndex(page)()
	if err := e.validateImageBorder(border); err != nil {
		return err
	}
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil {
		return err
	}
	for i := range objects {
		if objects[i].Type != "ImageObject" {
			return fmt.Errorf("object %q is not an image", ids[i])
		}
		objects[i].ImageObject.Border = cloneEditorData(border)
	}
	return e.updateObjects(page, objects, true)
}

// addDrawParam 校验并注册绘制参数，资源操作可传递取消上下文
// 入参: ctx 取消上下文, draw 绘制参数
// 返回: string 资源标识, error 校验、编码或取消错误
func (e *Editor) addDrawParam(ctx context.Context, draw DrawParam) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if _, err := e.editorDrawParam(draw.Relative, make(map[string]bool)); err != nil {
		return "", err
	}
	if err := validateEditorStroke(PathObject{LineWidth: draw.LineWidth, Cap: draw.Cap, Join: draw.Join, MiterLimit: draw.MiterLimit, DashPattern: draw.DashPattern, DashOffset: draw.DashOffset}); err != nil {
		return "", err
	}
	for _, paint := range []*FillColor{draw.FillColor, (*FillColor)(draw.StrokeColor)} {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := e.editorColor(paint); err != nil {
			return "", err
		}
	}
	return e.addEditorDrawParamContext(ctx, cloneEditorData(draw))
}

// explicitDefaultPaint 将样式快照的缺省颜色写为显式颜色，避免继承目标容器颜色
// 入参: object 已解析继承样式的文字或路径，其他类型保持不变
// 返回: GraphicObject 颜色完整的样式快照, error 颜色资源错误
func (e *Editor) explicitDefaultPaint(object GraphicObject) (GraphicObject, error) {
	var fill **FillColor
	var stroke **StrokeColor
	text := object.Type == "TextObject"
	if text {
		fill, stroke = &object.TextObject.FillColor, &object.TextObject.StrokeColor
	} else if object.Type == "PathObject" {
		fill, stroke = &object.PathObject.FillColor, &object.PathObject.StrokeColor
	} else {
		return object, nil
	}
	if *fill != nil && *stroke != nil {
		return object, nil
	}
	black, err := e.RGBColor(color.NRGBA{A: 255})
	if err != nil {
		return GraphicObject{}, err
	}
	transparent, zero := *black, 0
	transparent.Alpha = &zero
	if *fill == nil {
		*fill = &transparent
		if text {
			*fill = black
		}
	}
	if *stroke == nil {
		*stroke = (*StrokeColor)(black)
		if text {
			*stroke = (*StrokeColor)(&transparent)
		}
	}
	return object, nil
}

// drawParamScopes 按编辑器待注册资源、激活页面局部资源及文档级公共资源顺序生成查找链
// 返回: []editorDrawParamScope 有序查找层级
func (e *Editor) drawParamScopes() []editorDrawParamScope {
	scopes := []editorDrawParamScope{{key: "@editor"}}
	if e.source == nil {
		return scopes
	}
	seen := make(map[string]bool)
	for _, parsed := range slices.Backward(e.pageScope) {
		if parsed.path != "" && !seen[parsed.path] {
			seen[parsed.path] = true
			scopes = append(scopes, editorDrawParamScope{key: parsed.path, parsed: parsed})
		}
	}
	hasDocFile := false
	for _, list := range [][]string{e.source.document.CommonData.DocumentRes, e.source.document.CommonData.PublicRes} {
		for _, loc := range slices.Backward(list) {
			resPath := cleanPackagePath(e.source.reader.ResPath(loc))
			if resPath == "" || resPath == "." || seen[resPath] {
				continue
			}
			seen[resPath] = true
			if parsed, err := e.source.reader.parseResFileContext(context.Background(), resPath); err == nil && parsed != nil {
				hasDocFile = true
				scopes = append(scopes, editorDrawParamScope{key: resPath, parsed: parsed})
			}
		}
	}
	if !hasDocFile {
		scopes = append(scopes, editorDrawParamScope{key: "@doc"})
	}
	if len(e.pageScope) == 0 {
		for _, parsed := range e.ensureSourcePageResources() {
			if parsed.path != "" && !seen[parsed.path] {
				seen[parsed.path] = true
				scopes = append(scopes, editorDrawParamScope{key: parsed.path, parsed: parsed})
			}
		}
	}
	return scopes
}

// lookupDrawParamInScope 在单个资源层级内匹配指定标识的绘制参数
// 入参: scope 资源层级, id 绘制参数标识
// 返回: *DrawParam 命中定义，未命中返回nil
func (e *Editor) lookupDrawParamInScope(scope editorDrawParamScope, id string) *DrawParam {
	switch scope.key {
	case "@editor":
		for _, resource := range e.resources {
			if resource.draw != nil && sameResourceID(resource.draw.ID, id) {
				return resource.draw
			}
		}
	case "@doc":
		if e.source != nil {
			if dp, ok := e.source.reader.docDrawParams.get(id); ok {
				return dp
			}
		}
	default:
		if dp, ok := scope.parsed.drawParams.get(id); ok {
			return dp
		}
	}
	return nil
}

// editorDrawParam 解析原文档的绘制参数继承链，缺失或循环引用返回错误
// 入参: id 绘制参数标识, visited 已访问标识
// 返回: *DrawParam 合并参数, error 错误信息
func (e *Editor) editorDrawParam(id string, visited map[string]bool) (*DrawParam, error) {
	return e.editorDrawParamAt(id, 0, e.drawParamScopes(), visited, false)
}

// editorDrawParamOptional 解析绘制参数继承链，不存在的参数引用对齐渲染器静默忽略，仅拒绝循环引用
// 入参: id 绘制参数标识, visited 已访问标识
// 返回: *DrawParam 合并参数, error 循环引用错误
func (e *Editor) editorDrawParamOptional(id string, visited map[string]bool) (*DrawParam, error) {
	return e.editorDrawParamAt(id, 0, e.drawParamScopes(), visited, true)
}

// editorDrawParamAt 从指定作用域层级起解析绘制参数，支持同名Relative向上级资源继承
// 入参: id 绘制参数标识, startLevel 起始层级索引, scopes 作用域链, visited 已访问作用域标识对, allowMissing 是否静默忽略缺失参数
// 返回: *DrawParam 合并参数, error 错误信息
func (e *Editor) editorDrawParamAt(id string, startLevel int, scopes []editorDrawParamScope, visited map[string]bool, allowMissing bool) (*DrawParam, error) {
	if id == "" {
		return &DrawParam{}, nil
	}
	var dp *DrawParam
	foundLevel := -1
	for i := startLevel; i < len(scopes); i++ {
		if candidate := e.lookupDrawParamInScope(scopes[i], id); candidate != nil {
			dp, foundLevel = candidate, i
			break
		}
	}
	key := id
	if normalized := editorResourceID(id); normalized != "" {
		key = normalized
	}
	if dp == nil {
		if allowMissing {
			return &DrawParam{}, nil
		}
		return nil, &EditError{Code: EditUnsupportedStyle, Err: fmt.Errorf("invalid draw parameter reference %q", key)}
	}
	visitKey := scopes[foundLevel].key + "\x00" + key
	if visited[visitKey] {
		return nil, &EditError{Code: EditUnsupportedStyle, Err: fmt.Errorf("invalid draw parameter reference %q", key)}
	}
	visited[visitKey] = true
	if dp.Relative == "" {
		return mergeDrawParam(DrawParam{}, dp), nil
	}
	nextStart := foundLevel
	if sameResourceID(dp.Relative, id) {
		nextStart = foundLevel + 1
	}
	base, err := e.editorDrawParamAt(dp.Relative, nextStart, scopes, visited, allowMissing)
	if err != nil {
		return nil, err
	}
	return mergeDrawParam(*base, dp), nil
}

// resolveEditorStyle 为对象生成独立的有效样式，不改写共享资源或原XML
// 入参: object 原对象, layer 图层绘制参数标识
// 返回: GraphicObject 编辑快照, error 错误信息
func (e *Editor) resolveEditorStyle(object GraphicObject, layer string) (GraphicObject, error) {
	var id string
	switch object.Type {
	case "TextObject":
		id = object.TextObject.DrawParam
	case "PathObject":
		id = object.PathObject.DrawParam
	case "ImageObject":
		for _, id := range []string{layer, object.ImageObject.DrawParam} {
			if _, err := e.editorDrawParamOptional(id, make(map[string]bool)); err != nil {
				return GraphicObject{}, err
			}
		}
		return object, nil
	case "CompositeObject":
		for _, id := range []string{layer, object.CompositeObject.DrawParam} {
			if _, err := e.editorDrawParamOptional(id, make(map[string]bool)); err != nil {
				return GraphicObject{}, err
			}
		}
		return object, nil
	default:
		return object, nil
	}
	if layer == "" && id == "" {
		return object, nil
	}
	base, err := e.editorDrawParamOptional(layer, make(map[string]bool))
	if err != nil {
		return GraphicObject{}, err
	}
	return e.resolveEditorStyleDefaults(object, base)
}

// resolveEditorStyleDefaults 合并对象参数与继承外观，仅生成编辑快照
// 入参: object 原对象, base 继承参数
// 返回: GraphicObject 有效样式快照, error 错误信息
func (e *Editor) resolveEditorStyleDefaults(object GraphicObject, base *DrawParam) (GraphicObject, error) {
	var id string
	switch object.Type {
	case "TextObject":
		id = object.TextObject.DrawParam
	case "PathObject":
		id = object.PathObject.DrawParam
	default:
		return cloneEditorData(object), nil
	}
	dp, err := e.editorDrawParamOptional(id, make(map[string]bool))
	if err != nil {
		return GraphicObject{}, err
	}
	object = copyEditorGraphicObject(object)
	style := mergeDrawParam(*base, dp)
	if object.Type == "PathObject" {
		obj := object.PathObject
		style = mergeDrawParam(*style, &DrawParam{LineWidth: obj.LineWidth, LineWidthSet: obj.LineWidthSet, Join: obj.Join, Cap: obj.Cap,
			MiterLimit: obj.MiterLimit, MiterLimitSet: obj.MiterLimitSet, DashPattern: obj.DashPattern, DashPatternSet: obj.DashPatternSet, DashOffset: obj.DashOffset,
			FillColor: obj.FillColor, StrokeColor: obj.StrokeColor})
		obj.DrawParam = ""
		obj.LineWidth, obj.Join, obj.Cap = style.LineWidth, style.Join, style.Cap
		obj.LineWidthSet = style.LineWidthSet
		obj.MiterLimit, obj.DashPattern, obj.DashOffset = style.MiterLimit, style.DashPattern, style.DashOffset
		obj.MiterLimitSet = style.MiterLimitSet
		obj.DashPatternSet = style.DashPatternSet
		obj.FillColor, obj.StrokeColor = style.FillColor, style.StrokeColor
	} else {
		obj := object.TextObject
		style = mergeDrawParam(*style, &DrawParam{LineWidth: obj.LineWidth, LineWidthSet: obj.LineWidthSet, Join: obj.Join,
			MiterLimit: obj.MiterLimit, MiterLimitSet: obj.MiterLimitSet, FillColor: obj.FillColor, StrokeColor: obj.StrokeColor, Cap: obj.Cap,
			DashPattern: obj.DashPattern, DashPatternSet: obj.DashPatternSet, DashOffset: obj.DashOffset})
		obj.DrawParam = ""
		obj.LineWidth, obj.Join, obj.MiterLimit = style.LineWidth, style.Join, style.MiterLimit
		obj.MiterLimitSet = style.MiterLimitSet
		obj.LineWidthSet = style.LineWidthSet
		obj.Cap, obj.DashPattern, obj.DashOffset = style.Cap, style.DashPattern, style.DashOffset
		obj.DashPatternSet = style.DashPatternSet
		obj.FillColor, obj.StrokeColor = style.FillColor, style.StrokeColor
	}
	cloned, cloneErr := cloneEditorObject(object)
	if cloneErr != nil {
		return GraphicObject{}, cloneErr
	}
	for _, color := range []*FillColor{style.FillColor, (*FillColor)(style.StrokeColor)} {
		if _, err := e.Color(color); err != nil {
			return cloned, &EditError{Code: EditUnsupportedColor, Err: fmt.Errorf("unsupported draw parameter color: %w", err)}
		}
	}
	return cloned, nil
}

// styleSourceScope 读取样式快照携带的源页面或源模板局部资源作用域
// 入参: source 样式来源快照
// 返回: []*parsedRes 源局部资源作用域
func (e *Editor) styleSourceScope(source GraphicObject) []*parsedRes {
	if source.origin != nil && len(source.origin.pageScope) > 0 {
		return source.origin.pageScope
	}
	if origin := e.snapshotOrigin(source); origin != nil && origin.page != nil && origin.page.original != nil {
		return origin.page.original.pageResources
	}
	return nil
}

// promoteStyleResources 跨作用域或向文档级资源复制样式时，递归将源私有字体、颜色空间及图案单元内部资源提升为文档级共享资源
// 入参: source 样式快照, srcScope 源局部资源作用域, dstScope 目标局部资源作用域, forceDoc 是否强制提升为文档级资源
// 返回: GraphicObject 资源重映射后的样式快照, error 提升错误
func (e *Editor) promoteStyleResources(source GraphicObject, srcScope, dstScope []*parsedRes, forceDoc bool) (GraphicObject, error) {
	if e.source == nil || len(srcScope) == 0 {
		return source, nil
	}
	if err := e.prepareSourceIDs(); err != nil {
		return GraphicObject{}, err
	}
	source = copyEditorGraphicObject(source)
	visiting := make(map[string]bool)
	promoteRef := func(id *string, kind string) error {
		if *id == "" {
			return nil
		}
		mapped, _, err := e.promoteScopedResource(*id, kind, srcScope, dstScope, forceDoc, visiting)
		if err != nil {
			return err
		}
		*id = mapped
		return nil
	}
	var promotePaint func(*FillColor) error
	var promoteText func(*TextObject) error
	var promotePath func(*PathObject) error
	var promoteImage func(*ImageObject) error
	var promoteComposite func(*CompositeObject) error
	var promoteObject func(*GraphicObject) error
	var promotePageBlock func(*PageBlock) error
	promoteClips := func(clips *Clips) error {
		if clips == nil {
			return nil
		}
		for i := range clips.Clip {
			for j := range clips.Clip[i].Area {
				area := &clips.Clip[i].Area[j]
				if err := promoteRef(&area.DrawParam, "DrawParam"); err != nil {
					return err
				}
				for k := range area.Path {
					if err := promotePath(&area.Path[k]); err != nil {
						return err
					}
				}
				for k := range area.Text {
					if err := promoteText(&area.Text[k]); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	promoteText = func(text *TextObject) error {
		if text == nil {
			return nil
		}
		if err := promoteRef(&text.Font, "Font"); err != nil {
			return err
		}
		if err := promoteRef(&text.DrawParam, "DrawParam"); err != nil {
			return err
		}
		if err := promotePaint(text.FillColor); err != nil {
			return err
		}
		if err := promotePaint((*FillColor)(text.StrokeColor)); err != nil {
			return err
		}
		return promoteClips(text.Clips)
	}
	promotePath = func(path *PathObject) error {
		if path == nil {
			return nil
		}
		if err := promoteRef(&path.DrawParam, "DrawParam"); err != nil {
			return err
		}
		if err := promotePaint(path.FillColor); err != nil {
			return err
		}
		if err := promotePaint((*FillColor)(path.StrokeColor)); err != nil {
			return err
		}
		return promoteClips(path.Clips)
	}
	promoteImage = func(img *ImageObject) error {
		if img == nil {
			return nil
		}
		if err := promoteRef(&img.ResourceID, "Image"); err != nil {
			return err
		}
		if err := promoteRef(&img.Substitution, "Image"); err != nil {
			return err
		}
		if err := promoteRef(&img.ImageMask, "Image"); err != nil {
			return err
		}
		if err := promoteRef(&img.DrawParam, "DrawParam"); err != nil {
			return err
		}
		if img.Border != nil {
			if err := promotePaint((*FillColor)(img.Border.BorderColor)); err != nil {
				return err
			}
		}
		return promoteClips(img.Clips)
	}
	promoteComposite = func(comp *CompositeObject) error {
		if comp == nil {
			return nil
		}
		if err := promoteRef(&comp.ResourceID, "CompositeGraphicUnit"); err != nil {
			return err
		}
		if err := promoteRef(&comp.DrawParam, "DrawParam"); err != nil {
			return err
		}
		return promoteClips(comp.Clips)
	}
	promoteObject = func(obj *GraphicObject) error {
		switch obj.Type {
		case "TextObject":
			return promoteText(obj.TextObject)
		case "PathObject":
			return promotePath(obj.PathObject)
		case "ImageObject":
			return promoteImage(obj.ImageObject)
		case "CompositeObject":
			return promoteComposite(obj.CompositeObject)
		}
		return nil
	}
	promotePageBlock = func(pb *PageBlock) error {
		for i := range pb.Objects {
			if err := promoteObject(&pb.Objects[i]); err != nil {
				return err
			}
		}
		for i := range pb.TextObject {
			if err := promoteText(&pb.TextObject[i]); err != nil {
				return err
			}
		}
		for i := range pb.PathObject {
			if err := promotePath(&pb.PathObject[i]); err != nil {
				return err
			}
		}
		for i := range pb.ImageObject {
			if err := promoteImage(&pb.ImageObject[i]); err != nil {
				return err
			}
		}
		for i := range pb.CompositeObject {
			if err := promoteComposite(&pb.CompositeObject[i]); err != nil {
				return err
			}
		}
		for i := range pb.PageBlock {
			if err := promotePageBlock(&pb.PageBlock[i]); err != nil {
				return err
			}
		}
		return nil
	}
	promotePaint = func(paint *FillColor) error {
		if paint == nil {
			return nil
		}
		if err := promoteRef(&paint.ColorSpace, "ColorSpace"); err != nil {
			return err
		}
		if paint.AxialShd != nil {
			for i := range paint.AxialShd.Segment {
				if err := promoteRef(&paint.AxialShd.Segment[i].Color.ColorSpace, "ColorSpace"); err != nil {
					return err
				}
			}
		}
		if paint.RadialShd != nil {
			for i := range paint.RadialShd.Segment {
				if err := promoteRef(&paint.RadialShd.Segment[i].Color.ColorSpace, "ColorSpace"); err != nil {
					return err
				}
			}
		}
		if paint.GouraudShd != nil {
			for i := range paint.GouraudShd.Point {
				if err := promoteRef(&paint.GouraudShd.Point[i].Color.ColorSpace, "ColorSpace"); err != nil {
					return err
				}
			}
			if paint.GouraudShd.BackColor != nil {
				if err := promoteRef(&paint.GouraudShd.BackColor.ColorSpace, "ColorSpace"); err != nil {
					return err
				}
			}
		}
		if paint.LaGouraudShd != nil {
			for i := range paint.LaGouraudShd.Point {
				if err := promoteRef(&paint.LaGouraudShd.Point[i].Color.ColorSpace, "ColorSpace"); err != nil {
					return err
				}
			}
			if paint.LaGouraudShd.BackColor != nil {
				if err := promoteRef(&paint.LaGouraudShd.BackColor.ColorSpace, "ColorSpace"); err != nil {
					return err
				}
			}
		}
		if paint.Pattern != nil {
			cell := &paint.Pattern.CellContent
			if err := promoteRef(&cell.Thumbnail, "Image"); err != nil {
				return err
			}
			for i := range cell.Objects {
				if err := promoteObject(&cell.Objects[i]); err != nil {
					return err
				}
			}
			for i := range cell.TextObject {
				if err := promoteText(&cell.TextObject[i]); err != nil {
					return err
				}
			}
			for i := range cell.PathObject {
				if err := promotePath(&cell.PathObject[i]); err != nil {
					return err
				}
			}
			for i := range cell.ImageObject {
				if err := promoteImage(&cell.ImageObject[i]); err != nil {
					return err
				}
			}
			for i := range cell.CompositeObject {
				if err := promoteComposite(&cell.CompositeObject[i]); err != nil {
					return err
				}
			}
			for i := range cell.PageBlock {
				if err := promotePageBlock(&cell.PageBlock[i]); err != nil {
					return err
				}
			}
		}
		return nil
	}
	switch source.Type {
	case "TextObject":
		if err := promoteRef(&source.TextObject.Font, "Font"); err != nil {
			return GraphicObject{}, err
		}
		if err := promotePaint(source.TextObject.FillColor); err != nil {
			return GraphicObject{}, err
		}
		if err := promotePaint((*FillColor)(source.TextObject.StrokeColor)); err != nil {
			return GraphicObject{}, err
		}
	case "PathObject":
		if err := promotePaint(source.PathObject.FillColor); err != nil {
			return GraphicObject{}, err
		}
		if err := promotePaint((*FillColor)(source.PathObject.StrokeColor)); err != nil {
			return GraphicObject{}, err
		}
	case "ImageObject":
		if source.ImageObject.Border != nil {
			if err := promotePaint((*FillColor)(source.ImageObject.Border.BorderColor)); err != nil {
				return GraphicObject{}, err
			}
		}
	}
	return source, nil
}

// styleObject 仅替换请求的外观字段，保留内容、定位及未修改样式
// 入参: object 原对象, style 待修改属性
// 返回: GraphicObject 修改后的独立对象, error 错误信息
func (e *Editor) styleObject(object GraphicObject, style ObjectStyle) (GraphicObject, error) {
	if style.Alpha != nil && (*style.Alpha < 0 || *style.Alpha > 255) {
		return GraphicObject{}, fmt.Errorf("alpha must be between 0 and 255")
	}
	stroke := style.DashPattern != nil || style.DashOffset != nil || style.Cap != nil || style.Join != nil || style.MiterLimit != nil
	paint := style.Fill != nil || style.Stroke != nil || style.StrokeColor != nil || style.LineWidth != nil
	if (stroke || paint) && object.Type != "PathObject" && object.Type != "TextObject" {
		return GraphicObject{}, fmt.Errorf("stroke style requires text or path objects")
	}
	if style.FillColor != nil && object.Type != "TextObject" && object.Type != "PathObject" {
		return GraphicObject{}, fmt.Errorf("fill color requires text or path objects")
	}
	for _, value := range []*FillColor{style.FillColor, (*FillColor)(style.StrokeColor)} {
		if value != nil {
			if err := e.editorColor(value); err != nil {
				return GraphicObject{}, err
			}
		}
	}
	object = copyEditorGraphicObject(object)
	switch object.Type {
	case "ImageObject":
		if style.Alpha != nil {
			object.ImageObject.Alpha = style.Alpha
		}
		if style.Visible != nil {
			v := *style.Visible
			object.ImageObject.Visible = &v
		}
	case "CompositeObject":
		if style.Alpha != nil {
			object.CompositeObject.Alpha = style.Alpha
		}
		if style.Visible != nil {
			v := *style.Visible
			object.CompositeObject.Visible = &v
		}
	case "TextObject", "PathObject":
		var path PathObject
		if object.Type == "TextObject" {
			path = object.TextObject.pathStyle()
		} else {
			path = *object.PathObject
		}
		if style.Alpha != nil {
			path.Alpha = style.Alpha
		}
		if style.Fill != nil {
			path.Fill = style.Fill
		}
		if style.Stroke != nil {
			path.Stroke = style.Stroke
		}
		if style.FillColor != nil {
			path.FillColor = editorStyleColor(style.FillColor, path.FillColor)
		}
		if style.StrokeColor != nil {
			path.StrokeColor = (*StrokeColor)(editorStyleColor((*FillColor)(style.StrokeColor), (*FillColor)(path.StrokeColor)))
		}
		if style.LineWidth != nil {
			if !finite(*style.LineWidth) || *style.LineWidth < 0 {
				return GraphicObject{}, fmt.Errorf("line width must be nonnegative")
			}
			path.LineWidth = *style.LineWidth
			path.LineWidthSet = path.LineWidth == 0
		}
		if style.DashPattern != nil {
			path.DashPattern = *style.DashPattern
			path.DashPatternSet = path.DashPattern == ""
		}
		if style.DashOffset != nil {
			path.DashOffset = style.DashOffset
		}
		if style.Cap != nil {
			path.Cap = *style.Cap
		}
		if style.Join != nil {
			path.Join = *style.Join
		}
		if style.MiterLimit != nil {
			path.MiterLimit = *style.MiterLimit
			path.MiterLimitSet = path.MiterLimit == 0
		}
		if stroke {
			if err := validateEditorStroke(path); err != nil {
				return GraphicObject{}, err
			}
		}
		if object.Type == "TextObject" {
			updated := object.TextObject.withPathStyle(path)
			if style.Visible != nil {
				v := *style.Visible
				updated.Visible = &v
			}
			object.TextObject = &updated
		} else {
			if style.Visible != nil {
				v := *style.Visible
				path.Visible = &v
			}
			fitShapeBoundary(&path)
			object.PathObject = &path
		}
	default:
		return GraphicObject{}, fmt.Errorf("unsupported object type %q", object.Type)
	}
	return cloneEditorData(object), nil
}

// validateCopyStyle 校验样式来源，不分配资源或改写对象
// 入参: source 有效外观快照
// 返回: error 错误信息
func (e *Editor) validateCopyStyle(source GraphicObject) error {
	var alpha *int
	var colors []*FillColor
	switch source.Type {
	case "TextObject":
		path := source.TextObject.pathStyle()
		return e.validateCopyStyle(GraphicObject{Type: "PathObject", PathObject: &path})
	case "PathObject":
		from := source.PathObject
		alpha, colors = from.Alpha, []*FillColor{from.FillColor, (*FillColor)(from.StrokeColor)}
		if from.DrawParam != "" {
			return fmt.Errorf("style source must have resolved draw parameters")
		}
		if err := validateEditorStroke(*from); err != nil {
			return err
		}
	case "ImageObject":
		alpha = source.ImageObject.Alpha
		if err := e.validateImageBorder(source.ImageObject.Border); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported style source %q", source.Type)
	}
	if alpha != nil && (*alpha < 0 || *alpha > 255) {
		return fmt.Errorf("alpha must be between 0 and 255")
	}
	for _, color := range colors {
		if err := e.editorColor(color); err != nil {
			return err
		}
	}
	return nil
}

// validateImageBorder 校验图片边框的线型、圆角和绘制颜色
// 入参: border 边框
// 返回: error 错误信息
func (e *Editor) validateImageBorder(border *ImageBorder) error {
	return (&editorValidation{Editor: e}).validateImageBorder(border)
}

// validateImageBorder 沿当前颜色引用路径校验图片边框
// 入参: border 边框
// 返回: error 错误信息
func (v *editorValidation) validateImageBorder(border *ImageBorder) error {
	if border == nil {
		return nil
	}
	for _, radius := range []float64{border.HorizonalCornerRadius, border.VerticalCornerRadius} {
		if !finite(radius) || radius < 0 {
			return fmt.Errorf("image corner radius must be finite and nonnegative")
		}
	}
	stroke := PathObject{DashPattern: border.DashPattern, DashOffset: &border.DashOffset}
	if border.LineWidth != nil {
		stroke.LineWidth = *border.LineWidth
	}
	if err := validateEditorStroke(stroke); err != nil {
		return err
	}
	return v.editorColor((*FillColor)(border.BorderColor))
}

// UpdatePathStyle 原子更新选中路径对象的页面坐标样式，保留未修改属性并计入一次撤销记录
// 线宽按各对象CTM折算为局部线宽，开放图形自动禁填并保持描边
// 入参: page 页面索引, ids 不重复的路径对象标识列表, style 样式增量
// 返回: error 校验或更新错误
func (e *Editor) UpdatePathStyle(page int, ids []string, style PathStyle) error {
	defer e.bindPageIndex(page)()
	for _, value := range []*FillColor{style.FillColor, (*FillColor)(style.StrokeColor)} {
		if value != nil {
			if err := e.editorColor(value); err != nil {
				return err
			}
		}
	}
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil || len(objects) == 0 {
		return err
	}
	paint := style.Fill != nil || style.Stroke != nil || style.FillColor != nil || style.StrokeColor != nil || style.LineWidth != nil || style.Cap != nil || style.Join != nil || style.MiterLimit != nil || style.DashPattern != nil || style.DashOffset != nil
	for i := range objects {
		if objects[i].Type != "PathObject" {
			return fmt.Errorf("object %q is not a path", ids[i])
		}
		if paint {
			capability, err := e.ObjectCapabilities(page, ids[i])
			if err != nil {
				return err
			}
			if !capability.Paint {
				return fmt.Errorf("object %q cannot be painted: %w", ids[i], capability.editError())
			}
		}
		updated, err := StylePath(*objects[i].PathObject, style)
		if err != nil {
			return err
		}
		objects[i].PathObject = &updated
	}
	return e.updateObjects(page, objects, true)
}

// CaptureStyle 从指定页面对象或表格选区捕获独立样式快照，不改写文档
// 支持普通文字、富文本、路径、图片与表格单元格，自动解析继承样式与资源作用域
// 入参: page 页面索引, path 目标对象路径, cell 可选表格单元格选区
// 返回: StyleSnapshot 独立样式快照, error 路径或不支持类型错误
func (e *Editor) CaptureStyle(page int, path ObjectPath, cell *TableCellRange) (StyleSnapshot, error) {
	defer e.bindPageIndex(page)()
	if path.Signature != "" {
		return StyleSnapshot{}, fmt.Errorf("signature style cannot be copied")
	}
	if len(path.Children) == 0 && path.Annotation == "" && path.Template == "" {
		if path.ID == "" {
			return StyleSnapshot{}, fmt.Errorf("invalid object path")
		}
		if _, err := e.barcodeEntry(page, path.ID); err == nil {
			return StyleSnapshot{}, fmt.Errorf("barcode style cannot be copied")
		}
		if tbl, err := e.Table(page, path.ID); err == nil {
			return e.captureTableCellStyle(tbl, cell)
		}
		layer, index, err := e.findObject(page, path.ID)
		if err != nil {
			return StyleSnapshot{}, err
		}
		raw, err := cloneEditorObject(layer.Objects[index])
		if err != nil {
			return StyleSnapshot{}, err
		}
		raw.origin = e.objectOrigin(path.ID)
		if raw.Type == "CompositeObject" {
			if rt, err := e.richTextObject(page, raw); err == nil {
				return e.captureRichTextStyle(rt, e.styleSourceScope(raw))
			}
			return StyleSnapshot{}, fmt.Errorf("composite container style cannot be copied directly")
		}
		scope := e.styleSourceScope(raw)
		resolved, err := e.resolveEditorStyle(raw, layer.DrawParam)
		if err != nil {
			return StyleSnapshot{}, err
		}
		resolved.origin = raw.origin
		return e.captureGraphicStyle(resolved, scope)
	}
	if len(path.Children) == 0 {
		return StyleSnapshot{}, fmt.Errorf("container style requires an editable member path")
	}
	if tbl, err := e.TableAt(page, path); err == nil {
		return e.captureTableCellStyle(tbl, cell)
	}
	parent := ObjectPath{ID: path.ID, Template: path.Template, Annotation: path.Annotation, Children: slices.Clone(path.Children[:len(path.Children)-1])}
	childIndex := path.Children[len(path.Children)-1]
	member, err := e.CompositeObject(page, parent, childIndex)
	if err != nil {
		return StyleSnapshot{}, err
	}
	if member.Object.Type == "CompositeObject" {
		if _, err := e.barcodeEntryForTemplate(page, memberTemplateID(member, parent), editorObjectID(member.Object)); err == nil {
			return StyleSnapshot{}, fmt.Errorf("barcode style cannot be copied")
		}
		if rt, _, _, err := e.CompositeRichText(page, member); err == nil {
			styleObj := member.Style()
			return e.captureRichTextStyle(rt, e.styleSourceScope(styleObj))
		}
		return StyleSnapshot{}, fmt.Errorf("composite container style cannot be copied directly")
	}
	styleObj := member.Style()
	if styleObj.Type == "" {
		return StyleSnapshot{}, fmt.Errorf("unsupported style source")
	}
	return e.captureGraphicStyle(styleObj, e.styleSourceScope(styleObj))
}

// CaptureTextStyle 从文字格式与可选段落布局构造独立文字样式快照，用于内联局部或整段格式刷
// 入参: page 所在页面索引, format 完整字符格式, layout 可选段落布局, paragraph 可选当前段落覆盖, charOnly 是否仅刷字符属性
// 返回: StyleSnapshot 独立文字样式快照, error 格式校验错误
func (e *Editor) CaptureTextStyle(page int, format TextFormat, layout *TextLayout, paragraph *RichTextParagraph, charOnly bool) (StyleSnapshot, error) {
	defer e.bindPageIndex(page)()
	if format.Font == "" || !finite(format.Size) || format.Size <= 0 {
		return StyleSnapshot{}, fmt.Errorf("invalid text style format")
	}
	if format.Color == "" {
		format.Color = "0 0 0"
	}
	if err := creationColor(&FillColor{Value: format.Color}); err != nil {
		return StyleSnapshot{}, err
	}
	if format.Background != "" {
		if err := creationColor(&FillColor{Value: format.Background}); err != nil {
			return StyleSnapshot{}, err
		}
	}
	if layout != nil {
		if err := validateRichLayout(*layout); err != nil {
			return StyleSnapshot{}, err
		}
	}
	graphic, err := e.graphicFromTextFormat(format)
	if err != nil {
		return StyleSnapshot{}, err
	}
	textSnap := &TextStyleSnapshot{
		Format:   format,
		CharOnly: charOnly,
		Graphic:  &graphic,
	}
	if layout != nil && !charOnly {
		textSnap.Layout = *layout
		textSnap.HasLayout = true
		if paragraph != nil {
			textSnap.Paragraph = cloneEditorData(*paragraph)
		}
	}
	return StyleSnapshot{Kind: StyleKindText, Graphic: &graphic, Text: textSnap, scope: e.pageScope}, nil
}

// ApplyStyle 将样式快照原子应用到目标对象或表格选区，自动过滤不兼容项并在组合内递归展开
// 单次调用计入一次撤销记录，不修改目标内容、位置与受保护的签章或条码
// 入参: page 目标页面索引, paths 目标对象路径列表, snapshot 样式快照, cell 可选表格单元格选区
// 返回: int 实际套用样式的对象或单元格数量, error 路径、资源或提交错误
func (e *Editor) ApplyStyle(page int, paths []ObjectPath, snapshot StyleSnapshot, cell *TableCellRange) (int, error) {
	defer e.bindPageIndex(page)()
	if snapshot.Kind == "" {
		return 0, fmt.Errorf("style snapshot is empty")
	}
	if _, err := e.page(page); err != nil {
		return 0, err
	}
	if cell != nil {
		if len(paths) != 1 {
			return 0, fmt.Errorf("table cell style requires a single table path")
		}
		if snapshot.Kind != StyleKindTableCell && snapshot.Kind != StyleKindText {
			return 0, nil
		}
		var applied int
		err := e.Transaction(func(edit *Editor) error {
			var err error
			applied, err = edit.applyTableStyleSnapshot(page, paths[0], *cell, snapshot)
			return err
		})
		return applied, err
	}
	targets, err := e.expandStyleTargets(page, paths)
	if err != nil || len(targets) == 0 {
		return 0, err
	}
	var compatible []styleApplyTarget
	for _, target := range targets {
		if styleTargetCompatible(snapshot.Kind, target.kind) {
			compatible = append(compatible, target)
		}
	}
	if len(compatible) == 0 {
		return 0, nil
	}
	var applied int
	err = e.Transaction(func(edit *Editor) error {
		var err error
		applied, err = edit.applyExpandedStyleTargets(page, compatible, snapshot)
		return err
	})
	return applied, err
}

// captureGraphicStyle 从已解析样式的图形对象构造样式快照
// 入参: object 已解析绘制参数的图形对象, scope 来源页面或模板局部资源作用域
// 返回: StyleSnapshot 独立样式快照, error 不支持的对象类型错误
func (e *Editor) captureGraphicStyle(object GraphicObject, scope []*parsedRes) (StyleSnapshot, error) {
	object = cloneEditorData(object)
	if err := e.validateCopyStyle(object); err != nil {
		return StyleSnapshot{}, err
	}
	switch object.Type {
	case "PathObject":
		return StyleSnapshot{Kind: StyleKindPath, Graphic: &object, scope: scope}, nil
	case "ImageObject":
		return StyleSnapshot{Kind: StyleKindImage, Graphic: &object, scope: scope}, nil
	case "TextObject":
		textSnap := e.textStyleFromObject(object)
		return StyleSnapshot{Kind: StyleKindText, Graphic: &object, Text: &textSnap, scope: scope}, nil
	default:
		return StyleSnapshot{}, fmt.Errorf("unsupported style source %q", object.Type)
	}
}

// captureRichTextStyle 从富文本构造完整文字样式快照，同时合成原生文字回退快照
// 入参: rt 富文本模型, scope 来源局部资源作用域
// 返回: StyleSnapshot 文字样式快照, error 颜色或校验错误
func (e *Editor) captureRichTextStyle(rt RichText, scope []*parsedRes) (StyleSnapshot, error) {
	if len(rt.Runs) == 0 {
		return StyleSnapshot{}, fmt.Errorf("rich text has no runs")
	}
	format := rt.Runs[0].Format
	graphic, err := e.graphicFromTextFormat(format)
	if err != nil {
		return StyleSnapshot{}, err
	}
	snap := &TextStyleSnapshot{
		Format:    format,
		Layout:    rt.Layout,
		HasLayout: true,
		Graphic:   &graphic,
	}
	if len(rt.Paragraphs) > 0 {
		snap.Paragraph = cloneEditorData(rt.Paragraphs[0])
	}
	return StyleSnapshot{Kind: StyleKindText, Graphic: &graphic, Text: snap, scope: scope}, nil
}

// captureTableCellStyle 从表格指定选区或左上单元格提取单元格与文字样式快照
// 入参: tbl 表格模型, cell 可选选区，为空取左上首格
// 返回: StyleSnapshot 表格单元格样式快照, error 选区或格式错误
func (e *Editor) captureTableCellStyle(tbl Table, cell *TableCellRange) (StyleSnapshot, error) {
	if len(tbl.Rows) == 0 || len(tbl.Columns) == 0 {
		return StyleSnapshot{}, fmt.Errorf("empty table")
	}
	r := TableCellRange{StartRow: 0, StartCol: 0, EndRow: 0, EndCol: 0}
	if cell != nil {
		r = *cell
	}
	norm, err := tbl.ExpandRange(r)
	if err != nil {
		return StyleSnapshot{}, err
	}
	primary := tbl.Cells[norm.StartRow][norm.StartCol]
	topB := tableEffectiveCellBorder(tbl, primary.Borders.Top)
	leftB := tableEffectiveCellBorder(tbl, primary.Borders.Left)
	bottomCell := tbl.Cells[norm.EndRow][norm.StartCol]
	if bottomCell.Covered {
		owners := buildTableOwnerGrid(tbl)
		if or, oc, ok := owners.at(norm.EndRow, norm.StartCol); ok {
			bottomCell = tbl.Cells[or][oc]
		}
	}
	rightCell := tbl.Cells[norm.StartRow][norm.EndCol]
	if rightCell.Covered {
		owners := buildTableOwnerGrid(tbl)
		if or, oc, ok := owners.at(norm.StartRow, norm.EndCol); ok {
			rightCell = tbl.Cells[or][oc]
		}
	}
	bottomB := tableEffectiveCellBorder(tbl, bottomCell.Borders.Bottom)
	rightB := tableEffectiveCellBorder(tbl, rightCell.Borders.Right)
	innerH := pickVisibleTableBorder(bottomB, topB)
	if norm.StartRow < norm.EndRow {
		innerH = tableEffectiveCellBorder(tbl, primary.Borders.Bottom)
	}
	innerV := pickVisibleTableBorder(rightB, leftB)
	if norm.StartCol < norm.EndCol {
		innerV = tableEffectiveCellBorder(tbl, primary.Borders.Right)
	}
	sides := TableBorderSides{
		Top:    &topB,
		Right:  &rightB,
		Bottom: &bottomB,
		Left:   &leftB,
		InnerH: &innerH,
		InnerV: &innerV,
	}
	pad := tbl.effectivePadding(primary)
	var textSnap TextStyleSnapshot
	if len(primary.Content.Runs) > 0 {
		rtSnap, err := e.captureRichTextStyle(primary.Content, nil)
		if err != nil {
			return StyleSnapshot{}, err
		}
		textSnap = *rtSnap.Text
	}
	cellSnap := &TableCellStyleSnapshot{
		Background: primary.Background,
		VAlign:     tbl.effectiveVAlign(primary),
		Padding:    &pad,
		Borders:    sides,
		Text:       textSnap,
	}
	return StyleSnapshot{Kind: StyleKindTableCell, Graphic: textSnap.Graphic, Text: &cellSnap.Text, TableCell: cellSnap}, nil
}

// graphicFromTextFormat 按富文本字符格式合成等价原生文字样式对象
// 入参: format 富文本字符格式
// 返回: GraphicObject 合成文字对象, error 颜色错误
func (e *Editor) graphicFromTextFormat(format TextFormat) (GraphicObject, error) {
	colorStr := format.Color
	if colorStr == "" {
		colorStr = "0 0 0"
	}
	var r, g, b float64
	fmt.Sscan(colorStr, &r, &g, &b)
	fillColor, err := e.RGBColor(color.NRGBA{R: uint8(math.Round(r)), G: uint8(math.Round(g)), B: uint8(math.Round(b)), A: 255})
	if err != nil {
		return GraphicObject{}, err
	}
	fill, stroke := true, false
	weight := 400
	if format.Bold {
		weight = 700
	}
	return GraphicObject{
		Type: "TextObject",
		TextObject: &TextObject{
			Font:      format.Font,
			Size:      format.Size,
			Weight:    weight,
			Italic:    format.Italic,
			Fill:      &fill,
			Stroke:    &stroke,
			FillColor: fillColor,
		},
	}, nil
}

// textStyleFromObject 从已解析绘制参数的普通文字对象提取通用文字样式快照
// 入参: object 原生文字对象
// 返回: TextStyleSnapshot 文字样式快照
func (e *Editor) textStyleFromObject(object GraphicObject) TextStyleSnapshot {
	t := object.TextObject
	colorStr := "0 0 0"
	if t.FillColor != nil && t.FillColor.Pattern == nil && t.FillColor.AxialShd == nil && t.FillColor.RadialShd == nil && t.FillColor.GouraudShd == nil && t.FillColor.LaGouraudShd == nil && !t.FillColor.unsupported {
		if resolved, err := e.Color(t.FillColor); err == nil {
			r, g, b, _ := resolved.RGBA()
			colorStr = fmt.Sprintf("%d %d %d", r>>8, g>>8, b>>8)
		}
	}
	copied := cloneEditorData(object)
	snap := TextStyleSnapshot{
		Format: TextFormat{
			Font:   t.Font,
			Size:   t.Size,
			Color:  colorStr,
			Bold:   t.Weight >= 600,
			Italic: t.Italic,
		},
		Graphic: &copied,
	}
	if t.layout != nil {
		_, layout := t.TextLayout()
		snap.Layout = layout
		snap.HasLayout = true
	}
	return snap
}

// expandStyleTargets 展开目标路径列表中的组合容器并去重，自动过滤签章、条码与顶层注解
// 入参: page 页面索引, paths 原始路径列表
// 返回: []styleApplyTarget 展开后的兼容候选目标, error 路径错误
func (e *Editor) expandStyleTargets(page int, paths []ObjectPath) ([]styleApplyTarget, error) {
	seen := make(map[string]bool, len(paths))
	var out []styleApplyTarget
	var visit func(path ObjectPath) error
	visit = func(path ObjectPath) error {
		if path.Signature != "" {
			return nil
		}
		key := styleTargetPathKey(path)
		if key == "" || seen[key] {
			return nil
		}
		seen[key] = true
		if len(path.Children) == 0 && path.Annotation == "" && path.Template == "" {
			if _, err := e.barcodeEntry(page, path.ID); err == nil {
				return nil
			}
			if _, err := e.tableEntry(page, path.ID); err == nil {
				out = append(out, styleApplyTarget{kind: "table", path: path})
				return nil
			}
			object, err := e.Object(page, path.ID)
			if err != nil {
				return err
			}
			switch object.Type {
			case "PathObject":
				out = append(out, styleApplyTarget{kind: "path", path: path})
			case "ImageObject":
				out = append(out, styleApplyTarget{kind: "image", path: path})
			case "TextObject":
				out = append(out, styleApplyTarget{kind: "text", path: path})
			case "CompositeObject":
				if _, err := e.richTextEntry(page, path.ID); err == nil {
					out = append(out, styleApplyTarget{kind: "richText", path: path})
					return nil
				}
				members, err := e.CompositeObjects(page, path)
				if err != nil {
					return nil
				}
				for i := range members {
					child := ObjectPath{ID: path.ID, Children: []int{i}}
					if err := visit(child); err != nil {
						return err
					}
				}
			}
			return nil
		}
		if len(path.Children) == 0 {
			return nil
		}
		parent := ObjectPath{ID: path.ID, Template: path.Template, Annotation: path.Annotation, Children: slices.Clone(path.Children[:len(path.Children)-1])}
		childIndex := path.Children[len(path.Children)-1]
		member, err := e.CompositeObject(page, parent, childIndex)
		if err != nil {
			return err
		}
		if member.Object.Type == "CompositeObject" {
			tplID := memberTemplateID(member, parent)
			objID := editorObjectID(member.Object)
			if _, err := e.barcodeEntryForTemplate(page, tplID, objID); err == nil {
				return nil
			}
			if _, _, err := e.tableEntryAt(page, tplID, objID); err == nil {
				out = append(out, styleApplyTarget{kind: "table", path: path, parent: parent, childIndex: childIndex, scoped: true, member: member})
				return nil
			}
			if _, err := e.richTextEntryForTemplate(page, tplID, objID); err == nil {
				out = append(out, styleApplyTarget{kind: "richText", path: path, parent: parent, childIndex: childIndex, scoped: true, member: member})
				return nil
			}
			members, err := e.CompositeObjects(page, path)
			if err != nil {
				return nil
			}
			for i := range members {
				child := ObjectPath{ID: path.ID, Template: path.Template, Annotation: path.Annotation, Children: append(slices.Clone(path.Children), i)}
				if err := visit(child); err != nil {
					return err
				}
			}
			return nil
		}
		switch member.Object.Type {
		case "PathObject":
			if member.Capabilities.Transform && member.Capabilities.Paint {
				out = append(out, styleApplyTarget{kind: "path", path: path, parent: parent, childIndex: childIndex, scoped: true, member: member})
			}
		case "ImageObject":
			if member.Capabilities.Transform {
				out = append(out, styleApplyTarget{kind: "image", path: path, parent: parent, childIndex: childIndex, scoped: true, member: member})
			}
		case "TextObject":
			if member.Capabilities.Transform && member.Capabilities.Paint {
				out = append(out, styleApplyTarget{kind: "text", path: path, parent: parent, childIndex: childIndex, scoped: true, member: member})
			}
		}
		return nil
	}
	for _, path := range paths {
		if err := visit(path); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// promoteSnapshotFont 将样式快照引用的页面私有字体提升至目标作用域或文档公共资源
// 入参: fontID 原字体标识, srcScope 来源局部资源作用域, forceDoc 是否强制提升至文档级
// 返回: string 目标可用字体标识, error 提升错误
func (e *Editor) promoteSnapshotFont(fontID string, srcScope []*parsedRes, forceDoc bool) (string, error) {
	if fontID == "" || e.source == nil || len(srcScope) == 0 {
		return fontID, nil
	}
	mapped, _, err := e.promoteScopedResource(fontID, "Font", srcScope, e.pageScope, forceDoc, make(map[string]bool))
	return mapped, err
}

// prepareGraphicSnapshot 克隆样式快照图形对象并在需要时绑定跨页资源提升上下文
// 入参: snapshot 样式快照, dstScope 目标页面局部资源作用域, forceDoc 是否强制提升至文档级
// 返回: GraphicObject 可直接套用的图形快照, error 资源提升错误
func (e *Editor) prepareGraphicSnapshot(snapshot StyleSnapshot, dstScope []*parsedRes, forceDoc bool) (GraphicObject, error) {
	if snapshot.Graphic == nil {
		return GraphicObject{}, fmt.Errorf("style snapshot has no graphic source")
	}
	src := cloneEditorData(*snapshot.Graphic)
	srcScope := snapshot.scope
	if len(srcScope) == 0 {
		srcScope = e.styleSourceScope(src)
	}
	return e.promoteStyleResources(src, srcScope, dstScope, forceDoc)
}

// applyTableStyleSnapshot 将表格单元格或文字样式快照套用至指定表格的单元格选区
// 入参: page 页面索引, path 表格对象路径, r 单元格选区, snapshot 样式快照
// 返回: int 受影响的主单元格数量, error 表格或样式错误
func (e *Editor) applyTableStyleSnapshot(page int, path ObjectPath, r TableCellRange, snapshot StyleSnapshot) (int, error) {
	var textSnap TextStyleSnapshot
	hasText := false
	if snapshot.Kind == StyleKindTableCell && snapshot.TableCell != nil {
		textSnap = snapshot.TableCell.Text
		hasText = textSnap.Format.Font != "" || textSnap.Format.Size > 0 || textSnap.Format.Color != ""
	} else if snapshot.Text != nil {
		textSnap = *snapshot.Text
		hasText = true
	}
	if hasText && textSnap.Format.Font != "" {
		promoted, err := e.promoteSnapshotFont(textSnap.Format.Font, snapshot.scope, true)
		if err != nil {
			return 0, err
		}
		textSnap.Format.Font = promoted
	}
	applied := 0
	err := e.MutateTableAt(page, path, func(t *Table) error {
		norm, err := t.ExpandRange(r)
		if err != nil {
			return err
		}
		if snapshot.Kind == StyleKindTableCell && snapshot.TableCell != nil {
			bg := snapshot.TableCell.Background
			valign := snapshot.TableCell.VAlign
			sides := cloneEditorData(snapshot.TableCell.Borders)
			update := TableCellStyleUpdate{
				Background: &bg,
				VAlign:     &valign,
				Padding:    cloneEditorData(snapshot.TableCell.Padding),
				Borders:    &sides,
			}
			if err := t.ApplyCellStyle(norm, update); err != nil {
				return err
			}
		}
		for row := norm.StartRow; row <= norm.EndRow; row++ {
			for col := norm.StartCol; col <= norm.EndCol; col++ {
				cell := &t.Cells[row][col]
				if cell.Covered {
					continue
				}
				if hasText {
					applyTextSnapshotToRichText(&cell.Content, textSnap, true)
				}
				applied++
			}
		}
		return nil
	})
	return applied, err
}

// applyExpandedStyleTargets 在事务内批量套用已展开并过滤的样式目标
// 入参: page 页面索引, targets 已过滤兼容目标列表, snapshot 样式快照
// 返回: int 实际套用对象数, error 样式应用错误
func (e *Editor) applyExpandedStyleTargets(page int, targets []styleApplyTarget, snapshot StyleSnapshot) (int, error) {
	applied := 0
	switch snapshot.Kind {
	case StyleKindPath, StyleKindImage:
		var topIDs []string
		var compGroups []editorTargetGroup
		for _, target := range targets {
			if !target.scoped {
				cap, err := e.ObjectCapabilities(page, target.path.ID)
				if err != nil || !cap.Transform || snapshot.Kind == StyleKindPath && !cap.Paint {
					continue
				}
				topIDs = append(topIDs, target.path.ID)
				continue
			}
			gi := slices.IndexFunc(compGroups, func(g editorTargetGroup) bool {
				return styleTargetPathKey(g.path) == styleTargetPathKey(target.parent)
			})
			if gi < 0 {
				compGroups = append(compGroups, editorTargetGroup{path: target.parent, indexes: []int{target.childIndex}})
			} else {
				compGroups[gi].indexes = append(compGroups[gi].indexes, target.childIndex)
			}
		}
		if len(topIDs) > 0 {
			src, err := e.prepareGraphicSnapshot(snapshot, e.pageScope, false)
			if err != nil {
				return 0, err
			}
			if err := e.CopyStyle(page, topIDs, src); err != nil {
				return 0, err
			}
			applied += len(topIDs)
		}
		for _, g := range compGroups {
			src, err := e.prepareGraphicSnapshot(snapshot, nil, true)
			if err != nil {
				return 0, err
			}
			if err := e.CopyCompositeStyle(page, g.path, g.indexes, src); err != nil {
				return 0, err
			}
			applied += len(g.indexes)
		}
		return applied, nil
	case StyleKindText, StyleKindTableCell:
		var textSnap TextStyleSnapshot
		if snapshot.Text != nil {
			textSnap = *snapshot.Text
		} else if snapshot.TableCell != nil {
			textSnap = snapshot.TableCell.Text
		}
		hasText := textSnap.Format.Font != "" || textSnap.Format.Size > 0 || textSnap.Format.Color != ""
		fontPromoted := false
		ensureFont := func() error {
			if fontPromoted {
				return nil
			}
			promotedFont, err := e.promoteSnapshotFont(textSnap.Format.Font, snapshot.scope, true)
			if err != nil {
				return err
			}
			textSnap.Format.Font = promotedFont
			fontPromoted = true
			return nil
		}
		needsRich := hasText && (textSnap.Format.Underline || textSnap.Format.Strikeout || textSnap.Format.Shadow || textSnap.Format.Background != "" || (textSnap.HasLayout && !textSnap.CharOnly))
		for _, target := range targets {
			switch target.kind {
			case "table":
				tbl, err := e.TableAt(page, target.path)
				if err != nil || len(tbl.Rows) == 0 || len(tbl.Columns) == 0 {
					continue
				}
				full := TableCellRange{StartRow: 0, StartCol: 0, EndRow: len(tbl.Rows) - 1, EndCol: len(tbl.Columns) - 1}
				n, err := e.applyTableStyleSnapshot(page, target.path, full, snapshot)
				if err != nil {
					return 0, err
				}
				if n > 0 {
					applied++
				}
			case "richText":
				if !hasText {
					continue
				}
				if err := ensureFont(); err != nil {
					return 0, err
				}
				if !target.scoped {
					rt, err := e.RichText(page, target.path.ID)
					if err != nil {
						return 0, err
					}
					applyTextSnapshotToRichText(&rt, textSnap, false)
					if err := e.UpdateRichText(page, target.path.ID, rt); err != nil {
						return 0, err
					}
				} else {
					rt, _, _, err := e.CompositeRichText(page, target.member)
					if err != nil {
						return 0, err
					}
					applyTextSnapshotToRichText(&rt, textSnap, false)
					if err := e.updateCompositeRichText(page, target.parent, target.childIndex, rt, 0, 0, false); err != nil {
						return 0, err
					}
				}
				applied++
			case "text":
				var cap ObjectCapabilities
				if !target.scoped {
					var err error
					cap, err = e.ObjectCapabilities(page, target.path.ID)
					if err != nil || !cap.Paint {
						continue
					}
				} else {
					cap = target.member.Capabilities
					if !cap.Paint {
						continue
					}
				}
				if needsRich && cap.Reflow && cap.ReplaceFont {
					if err := ensureFont(); err != nil {
						return 0, err
					}
					if rt, _, _, err := e.PrepareRichText(page, target.path, false); err == nil {
						applyTextSnapshotToRichText(&rt, textSnap, false)
						if !target.scoped {
							if err := e.UpdateRichText(page, target.path.ID, rt); err != nil {
								return 0, err
							}
						} else if err := e.updateCompositeRichText(page, target.parent, target.childIndex, rt, 0, 0, false); err != nil {
							return 0, err
						}
						applied++
						continue
					}
				}
				if textSnap.Graphic == nil {
					continue
				}
				src, err := e.prepareGraphicSnapshot(StyleSnapshot{Kind: StyleKindText, Graphic: textSnap.Graphic, scope: snapshot.scope}, e.pageScope, target.scoped)
				if err != nil {
					return 0, err
				}
				if !target.scoped {
					if !cap.Reflow || !cap.LayoutKnown {
						src.TextObject.Size = 0
					}
					if !cap.ReplaceFont {
						src.TextObject.Font = ""
					}
					if err := e.CopyStyle(page, []string{target.path.ID}, src); err != nil {
						return 0, err
					}
				} else {
					if !cap.Reflow {
						src.TextObject.Size = 0
					}
					if !cap.ReplaceFont {
						src.TextObject.Font = ""
					}
					if err := e.CopyCompositeStyle(page, target.parent, []int{target.childIndex}, src); err != nil {
						return 0, err
					}
				}
				applied++
			}
		}
		return applied, nil
	}
	return applied, nil
}

// barcodeEntryForTemplate 查找正文或模板作用域中的条码标引
// 入参: page 页面索引, templateID 归属模板标识, id 条码复合对象标识
// 返回: barcodeEntry 标引条目, error 查找错误
func (e *Editor) barcodeEntryForTemplate(page int, templateID, id string) (barcodeEntry, error) {
	if templateID == "" {
		return e.barcodeEntry(page, id)
	}
	index := e.barcodeMetadataIndex()
	if index.err != nil {
		return barcodeEntry{}, index.err
	}
	if entry, ok := index.entries[templateID+"\x00"+id]; ok {
		return entry, nil
	}
	return barcodeEntry{}, errors.New("object is not barcode")
}
