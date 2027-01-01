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
	"encoding/xml"
	"fmt"
	"image"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync"

	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
)

// editorClonePlans 仅共享类型的可变字段索引，不持有文档对象或资源
var editorClonePlans sync.Map

// editorXMLRemapIDs 仅重写标准标识和指向副本内部的引用，保留扩展、文字和XML结构
// 入参: data 独立片段, root 根节点, ids 原标识与新标识
// 返回: []byte 修改后的片段, error 错误信息
func editorXMLRemapIDs(data []byte, root *editorXML, ids map[string]string) ([]byte, error) {
	return remapEditorXMLIDs(data, root, ids, true)
}

// editorObjectReference 判断对象内可按ST_RefID重映射的标准属性
// 入参: name 属性名
// 返回: bool 是否为标识引用
func editorObjectReference(name string) bool {
	switch name {
	case "Font", "ResourceID", "Substitution", "ImageMask", "Relative", "DrawParam", "ColorSpace", "Thumbnail", "TemplateID", "PageID", "PageRef", "RefId":
		return true
	}
	return false
}

// editorXMLRemapOnlyIDs 仅重写XML节点树上的ID属性而不触碰外部资源引用属性
// 入参: data 独立片段, root 根节点, ids 原标识与新标识映射
// 返回: []byte 修改后的片段, error 编码错误
func editorXMLRemapOnlyIDs(data []byte, root *editorXML, ids map[string]string) ([]byte, error) {
	return remapEditorXMLIDs(data, root, ids, false)
}

// remapEditorXMLIDs 遍历重写标准节点的标识属性及可选的内部引用
// 入参: data 独立片段, root 根节点, ids 原标识与新标识映射, includeRefs 是否同时重写引用属性和文本节点
// 返回: []byte 修改后的片段, error 编码错误
func remapEditorXMLIDs(data []byte, root *editorXML, ids map[string]string, includeRefs bool) ([]byte, error) {
	if len(ids) == 0 {
		return data, nil
	}
	var patches []editorXMLPatch
	var visit func(*editorXML) error
	visit = func(node *editorXML) error {
		if classifyOFDNamespace(node.name.Space) != ofdXMLUnknown {
			needAttr := false
			for _, attr := range node.attrs {
				if attr.Name.Space != "" {
					continue
				}
				if attr.Name.Local == "ID" || includeRefs && editorObjectReference(attr.Name.Local) {
					if ids[editorResourceID(attr.Value)] != "" {
						needAttr = true
						break
					}
				}
			}
			if needAttr {
				decoder := xml.NewDecoder(bytes.NewReader(data[node.start:node.open]))
				token, err := decoder.RawToken()
				if err != nil {
					return err
				}
				start := token.(xml.StartElement)
				changed := false
				for i := range start.Attr {
					attr := &start.Attr[i]
					if attr.Name.Space != "" {
						continue
					}
					if attr.Name.Local == "ID" || includeRefs && editorObjectReference(attr.Name.Local) {
						if value := ids[editorResourceID(attr.Value)]; value != "" {
							attr.Value, changed = value, true
						}
					}
				}
				if changed {
					value, err := encodeStartElementToken(start, node.open == node.end)
					if err != nil {
						return err
					}
					patches = append(patches, editorXMLPatch{node.start, node.open, value})
				}
			}
			if includeRefs && (node.name.Local == "Font" || node.name.Local == "Substitution" || node.name.Local == "Thumbnail") {
				if value := ids[editorResourceID(editorImportText(data, node))]; value != "" {
					patches = append(patches, editorXMLContent(data, node, []byte(value)))
				}
			}
		}
		for _, child := range node.children {
			if err := visit(child); err != nil {
				return err
			}
		}
		return nil
	}
	if err := visit(root); err != nil {
		return nil, err
	}
	if len(patches) == 0 {
		return data, nil
	}
	return editorPatchXML(data, patches), nil
}

// encodeStartElementToken 序列化保留原前缀的起始标签Token
// 入参: start 起始标签, selfClosing 是否自闭合
// 返回: []byte 标签字节切片, error 编码错误
func encodeStartElementToken(start xml.StartElement, selfClosing bool) ([]byte, error) {
	if start.Name.Space != "" {
		start.Name.Local = start.Name.Space + ":" + start.Name.Local
		start.Name.Space = ""
	}
	for i := range start.Attr {
		attr := &start.Attr[i]
		if attr.Name.Space != "" {
			attr.Name.Local = attr.Name.Space + ":" + attr.Name.Local
			attr.Name.Space = ""
		}
	}
	var header bytes.Buffer
	encoder := xml.NewEncoder(&header)
	if err := encoder.EncodeToken(start); err != nil {
		return nil, err
	}
	if err := encoder.Flush(); err != nil {
		return nil, err
	}
	value := header.Bytes()
	if selfClosing {
		value = append(value[:len(value)-1], '/', '>')
	}
	return value, nil
}

// editorScopedResourceAttrKind 判断属性是否为资源表引用并返回预期资源类别
// 入参: elem 元素局部名, attr 属性局部名
// 返回: string 期望资源类别, bool 是否为资源表引用属性
func editorScopedResourceAttrKind(elem, attr string) (string, bool) {
	switch attr {
	case "Font":
		return "Font", true
	case "DrawParam", "Relative":
		return "DrawParam", true
	case "ColorSpace":
		return "ColorSpace", true
	case "ImageMask", "Substitution", "Thumbnail":
		return "Image", true
	case "ResourceID":
		switch elem {
		case "ImageObject":
			return "Image", true
		case "Sound":
			return "Audio", true
		case "Movie":
			return "Video", true
		case "DrawParam":
			return "DrawParam", true
		case "CompositeObject", "CompositeGraphicUnit":
			return "CompositeGraphicUnit", true
		}
		return "", true
	}
	return "", false
}

// cloneEditorData 深复制编辑快照，未导出的排版及原文来源保持不可变共享
// 入参: value 原值
// 返回: T 独立副本
func cloneEditorData[T any](value T) T {
	switch source := any(value).(type) {
	case GraphicObject:
		return any(copyEditorGraphicObject(source)).(T)
	case TextObject:
		return any(copyEditorTextObject(source)).(T)
	case PathObject:
		return any(copyEditorPathObject(source)).(T)
	case ImageObject:
		return any(copyEditorImageObject(source)).(T)
	case CompositeGraphicUnit:
		return any(copyEditorCompositeGraphicUnit(source)).(T)
	case PageContent:
		return any(copyEditorPageContent(source)).(T)
	case Layer:
		return any(copyEditorLayer(source)).(T)
	case DrawParam:
		return any(copyEditorDrawParam(source)).(T)
	case *DrawParam:
		return any(copyEditorDrawParamPtr(source)).(T)
	case *FillColor:
		return any(copyEditorFillColor(source)).(T)
	case *StrokeColor:
		return any(copyEditorStrokeColor(source)).(T)
	case *Clips:
		return any(copyEditorClips(source)).(T)
	case []Action:
		return any(copyEditorActions(source)).(T)
	case *ImageBorder:
		return any(copyEditorImageBorder(source)).(T)
	case []Annotation:
		return any(copyEditorAnnotations(source)).(T)
	}
	source := reflect.ValueOf(value)
	if !source.IsValid() {
		return value
	}
	return cloneEditorValue(source).Interface().(T)
}

// cloneEditorValue 复制公开指针、切片及数组，纯值数据不创建额外结构
// 入参: value 原值
// 返回: reflect.Value 独立副本
func cloneEditorValue(value reflect.Value) reflect.Value {
	if !value.IsValid() || !editorCloneMutable(value.Type()) {
		return value
	}
	switch value.Kind() {
	case reflect.Pointer:
		if value.IsNil() {
			return value
		}
		result := reflect.New(value.Type().Elem())
		cloneEditorInto(result.Elem(), value.Elem())
		return result
	case reflect.Slice:
		if value.IsNil() {
			return value
		}
		result := reflect.MakeSlice(value.Type(), value.Len(), value.Len())
		if !editorCloneMutable(value.Type().Elem()) {
			reflect.Copy(result, value)
		} else {
			for i := range value.Len() {
				cloneEditorInto(result.Index(i), value.Index(i))
			}
		}
		return result
	case reflect.Map:
		if value.IsNil() {
			return value
		}
		result := reflect.MakeMapWithSize(value.Type(), value.Len())
		iter := value.MapRange()
		for iter.Next() {
			result.SetMapIndex(cloneEditorValue(iter.Key()), cloneEditorValue(iter.Value()))
		}
		return result
	case reflect.Interface:
		if value.IsNil() {
			return value
		}
		result := reflect.New(value.Type()).Elem()
		result.Set(cloneEditorValue(value.Elem()))
		return result
	default:
		result := reflect.New(value.Type()).Elem()
		cloneEditorInto(result, value)
		return result
	}
}

// cloneEditorInto 直接填充目标结构，避免指针及切片成员的二次结构分配
// 入参: target 可写目标, source 原值
func cloneEditorInto(target, source reflect.Value) {
	switch source.Kind() {
	case reflect.Struct:
		target.Set(source)
		for _, i := range editorCloneFields(source.Type()) {
			cloneEditorInto(target.Field(i), source.Field(i))
		}
	case reflect.Array:
		target.Set(source)
		if editorCloneMutable(source.Type().Elem()) {
			for i := range source.Len() {
				cloneEditorInto(target.Index(i), source.Index(i))
			}
		}
	default:
		target.Set(cloneEditorValue(source))
	}
}

// editorCloneMutable 判断类型是否含有需要隔离的公开可变成员
// 入参: kind 数据类型
// 返回: bool 是否需要独立复制
func editorCloneMutable(kind reflect.Type) bool {
	switch kind.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Interface:
		return true
	case reflect.Array:
		return editorCloneMutable(kind.Elem())
	case reflect.Struct:
		return len(editorCloneFields(kind)) != 0
	}
	return false
}

// editorCloneFields 按类型复用公开可变字段，索引发布后保持只读
// 入参: kind 结构类型
// 返回: []int 可变字段索引
func editorCloneFields(kind reflect.Type) []int {
	if cached, ok := editorClonePlans.Load(kind); ok {
		return cached.([]int)
	}
	var fields []int
	for i := range kind.NumField() {
		field := kind.Field(i)
		if field.IsExported() && editorCloneMutable(field.Type) {
			fields = append(fields, i)
		}
	}
	actual, _ := editorClonePlans.LoadOrStore(kind, fields)
	return actual.([]int)
}

// copyEditorGraphicObject 复制GraphicObject的可变字段，保留内部只读状态
// 入参: value 原值
// 返回: GraphicObject 独立副本
func copyEditorGraphicObject(value GraphicObject) GraphicObject {
	value.pageBlocks = slices.Clone(value.pageBlocks)
	if value.state != nil {
		copied := *value.state
		value.state = &copied
	}
	switch value.Type {
	case "TextObject", "Text":
		if value.TextObject != nil {
			copied := copyEditorTextObject(*value.TextObject)
			value.TextObject = &copied
		}
	case "PathObject", "Path":
		if value.PathObject != nil {
			copied := copyEditorPathObject(*value.PathObject)
			value.PathObject = &copied
		}
	case "ImageObject":
		if value.ImageObject != nil {
			copied := copyEditorImageObject(*value.ImageObject)
			value.ImageObject = &copied
		}
	case "CompositeObject":
		if value.CompositeObject != nil {
			copied := copyEditorCompositeObject(*value.CompositeObject)
			value.CompositeObject = &copied
		}
	default:
		if value.TextObject != nil {
			copied := copyEditorTextObject(*value.TextObject)
			value.TextObject = &copied
		}
		if value.PathObject != nil {
			copied := copyEditorPathObject(*value.PathObject)
			value.PathObject = &copied
		}
		if value.ImageObject != nil {
			copied := copyEditorImageObject(*value.ImageObject)
			value.ImageObject = &copied
		}
		if value.CompositeObject != nil {
			copied := copyEditorCompositeObject(*value.CompositeObject)
			value.CompositeObject = &copied
		}
	}
	return value
}

// copyEditorGraphicObjectsBatch 按对象种类一次性块分配克隆图形对象切片，消除逐对象小堆分配
// 入参: ctx 可选取消Context, src 原图形对象切片
// 返回: []GraphicObject 独立副本切片, error 取消错误
func copyEditorGraphicObjectsBatch(ctx context.Context, src []GraphicObject) ([]GraphicObject, error) {
	if len(src) == 0 {
		return nil, nil
	}
	var nText, nPath, nImage, nComposite int
	for i := range src {
		if src[i].TextObject != nil {
			nText++
		}
		if src[i].PathObject != nil {
			nPath++
		}
		if src[i].ImageObject != nil {
			nImage++
		}
		if src[i].CompositeObject != nil {
			nComposite++
		}
	}
	var texts []TextObject
	var paths []PathObject
	var images []ImageObject
	var composites []CompositeObject
	if nText != 0 {
		texts = make([]TextObject, nText)
	}
	if nPath != 0 {
		paths = make([]PathObject, nPath)
	}
	if nImage != 0 {
		images = make([]ImageObject, nImage)
	}
	if nComposite != 0 {
		composites = make([]CompositeObject, nComposite)
	}
	var ti, pi, ii, ci int
	out := make([]GraphicObject, len(src))
	for i, obj := range src {
		if ctx != nil && i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		obj.pageBlocks = slices.Clone(obj.pageBlocks)
		if obj.state != nil {
			copied := *obj.state
			obj.state = &copied
		}
		if obj.TextObject != nil {
			texts[ti] = copyEditorTextObject(*obj.TextObject)
			obj.TextObject = &texts[ti]
			ti++
		}
		if obj.PathObject != nil {
			paths[pi] = copyEditorPathObject(*obj.PathObject)
			obj.PathObject = &paths[pi]
			pi++
		}
		if obj.ImageObject != nil {
			images[ii] = copyEditorImageObject(*obj.ImageObject)
			obj.ImageObject = &images[ii]
			ii++
		}
		if obj.CompositeObject != nil {
			composites[ci] = copyEditorCompositeObject(*obj.CompositeObject)
			obj.CompositeObject = &composites[ci]
			ci++
		}
		out[i] = obj
	}
	return out, nil
}

// copyEditorTextObject 复制TextObject的可变字段，保留内部只读状态
// 入参: value 原值
// 返回: TextObject 独立副本
func copyEditorTextObject(value TextObject) TextObject {
	if value.DashOffset != nil {
		copied := *value.DashOffset
		value.DashOffset = &copied
	}
	if value.Alpha != nil {
		copied := *value.Alpha
		value.Alpha = &copied
	}
	if value.Visible != nil {
		copied := *value.Visible
		value.Visible = &copied
	}
	if value.Fill != nil {
		copied := *value.Fill
		value.Fill = &copied
	}
	if value.Stroke != nil {
		copied := *value.Stroke
		value.Stroke = &copied
	}
	value.StrokeColor = copyEditorStrokeColor(value.StrokeColor)
	value.FillColor = copyEditorFillColor(value.FillColor)
	value.CGTransform = slices.Clone(value.CGTransform)
	value.TextCode = slices.Clone(value.TextCode)
	value.Clips = copyEditorClips(value.Clips)
	value.Actions = copyEditorActions(value.Actions)
	return value
}

// copyEditorPathObject 复制PathObject的可变字段，保留内部只读状态
// 入参: value 原值
// 返回: PathObject 独立副本
func copyEditorPathObject(value PathObject) PathObject {
	if value.DashOffset != nil {
		copied := *value.DashOffset
		value.DashOffset = &copied
	}
	if value.Alpha != nil {
		copied := *value.Alpha
		value.Alpha = &copied
	}
	if value.Visible != nil {
		copied := *value.Visible
		value.Visible = &copied
	}
	if value.Stroke != nil {
		copied := *value.Stroke
		value.Stroke = &copied
	}
	if value.Fill != nil {
		copied := *value.Fill
		value.Fill = &copied
	}
	value.StrokeColor = copyEditorStrokeColor(value.StrokeColor)
	value.FillColor = copyEditorFillColor(value.FillColor)
	value.Clips = copyEditorClips(value.Clips)
	value.Actions = copyEditorActions(value.Actions)
	return value
}

// copyEditorImageObject 复制ImageObject的可变字段，保留内部只读状态
// 入参: value 原值
// 返回: ImageObject 独立副本
func copyEditorImageObject(value ImageObject) ImageObject {
	if value.DashOffset != nil {
		copied := *value.DashOffset
		value.DashOffset = &copied
	}
	if value.Alpha != nil {
		copied := *value.Alpha
		value.Alpha = &copied
	}
	if value.Visible != nil {
		copied := *value.Visible
		value.Visible = &copied
	}
	value.Border = copyEditorImageBorder(value.Border)
	value.Clips = copyEditorClips(value.Clips)
	value.Actions = copyEditorActions(value.Actions)
	return value
}

// copyEditorCompositeObject 复制CompositeObject的可变字段，保留内部只读状态
// 入参: value 原值
// 返回: CompositeObject 独立副本
func copyEditorCompositeObject(value CompositeObject) CompositeObject {
	if value.DashOffset != nil {
		copied := *value.DashOffset
		value.DashOffset = &copied
	}
	if value.Alpha != nil {
		copied := *value.Alpha
		value.Alpha = &copied
	}
	if value.Visible != nil {
		copied := *value.Visible
		value.Visible = &copied
	}
	value.Clips = copyEditorClips(value.Clips)
	value.Actions = copyEditorActions(value.Actions)
	return value
}

// copyEditorDrawParam 零反射深拷贝DrawParam及其嵌套颜色与虚线偏移指针
// 入参: value 原绘制参数
// 返回: DrawParam 独立副本
func copyEditorDrawParam(value DrawParam) DrawParam {
	if value.DashOffset != nil {
		copied := *value.DashOffset
		value.DashOffset = &copied
	}
	value.FillColor = copyEditorFillColor(value.FillColor)
	value.StrokeColor = copyEditorStrokeColor(value.StrokeColor)
	return value
}

// copyEditorDrawParamPtr 零反射深拷贝DrawParam指针
// 入参: dp 原绘制参数指针
// 返回: *DrawParam 独立副本，nil返回nil
func copyEditorDrawParamPtr(dp *DrawParam) *DrawParam {
	if dp == nil {
		return nil
	}
	copied := copyEditorDrawParam(*dp)
	return &copied
}

// copyEditorShdColor 零反射深拷贝ShdColor
// 入参: c 原色标颜色
// 返回: ShdColor 独立副本
func copyEditorShdColor(c ShdColor) ShdColor {
	if c.Index != nil {
		v := *c.Index
		c.Index = &v
	}
	if c.Alpha != nil {
		v := *c.Alpha
		c.Alpha = &v
	}
	return c
}

// copyEditorFillColor 零反射深拷贝FillColor，复杂网格按需回退
// 入参: fc 原填充色指针
// 返回: *FillColor 独立副本，nil返回nil
func copyEditorFillColor(fc *FillColor) *FillColor {
	if fc == nil {
		return nil
	}
	copied := *fc
	if copied.Index != nil {
		v := *copied.Index
		copied.Index = &v
	}
	if copied.Alpha != nil {
		v := *copied.Alpha
		copied.Alpha = &v
	}
	if copied.AxialShd != nil {
		ax := *copied.AxialShd
		if len(ax.Segment) > 0 {
			ax.Segment = slices.Clone(ax.Segment)
			for i := range ax.Segment {
				ax.Segment[i].Color = copyEditorShdColor(ax.Segment[i].Color)
			}
		}
		copied.AxialShd = &ax
	}
	if copied.RadialShd != nil {
		rd := *copied.RadialShd
		if len(rd.Segment) > 0 {
			rd.Segment = slices.Clone(rd.Segment)
			for i := range rd.Segment {
				rd.Segment[i].Color = copyEditorShdColor(rd.Segment[i].Color)
			}
		}
		copied.RadialShd = &rd
	}
	if copied.Pattern != nil {
		pat := *copied.Pattern
		pat.CellContent = copyEditorPatternContent(pat.CellContent)
		copied.Pattern = &pat
	}
	if copied.GouraudShd != nil {
		copied.GouraudShd = cloneEditorValue(reflect.ValueOf(copied.GouraudShd)).Interface().(*GouraudShd)
	}
	if copied.LaGouraudShd != nil {
		copied.LaGouraudShd = cloneEditorValue(reflect.ValueOf(copied.LaGouraudShd)).Interface().(*LaGouraudShd)
	}
	return &copied
}

// copyEditorStrokeColor 零反射深拷贝StrokeColor指针
// 入参: sc 原描边色指针
// 返回: *StrokeColor 独立副本，nil返回nil
func copyEditorStrokeColor(sc *StrokeColor) *StrokeColor {
	if sc == nil {
		return nil
	}
	return (*StrokeColor)(copyEditorFillColor((*FillColor)(sc)))
}

// copyEditorImageBorder 零反射深拷贝ImageBorder指针
// 入参: b 原图像边框指针
// 返回: *ImageBorder 独立副本，nil返回nil
func copyEditorImageBorder(b *ImageBorder) *ImageBorder {
	if b == nil {
		return nil
	}
	copied := *b
	if copied.LineWidth != nil {
		v := *copied.LineWidth
		copied.LineWidth = &v
	}
	copied.BorderColor = copyEditorStrokeColor(copied.BorderColor)
	return &copied
}

// copyEditorClips 零反射深拷贝Clips指针
// 入参: c 原裁剪集合指针
// 返回: *Clips 独立副本，nil返回nil
func copyEditorClips(c *Clips) *Clips {
	if c == nil {
		return nil
	}
	copied := *c
	if copied.TransFlag != nil {
		v := *copied.TransFlag
		copied.TransFlag = &v
	}
	if copied.Clip != nil {
		copied.Clip = make([]Clip, len(c.Clip))
		for i, cl := range c.Clip {
			if cl.Area != nil {
				areas := make([]ClipArea, len(cl.Area))
				for j, area := range cl.Area {
					if area.Path != nil {
						paths := make([]PathObject, len(area.Path))
						for k, p := range area.Path {
							paths[k] = copyEditorPathObject(p)
						}
						area.Path = paths
					}
					if area.Text != nil {
						texts := make([]TextObject, len(area.Text))
						for k, t := range area.Text {
							texts[k] = copyEditorTextObject(t)
						}
						area.Text = texts
					}
					areas[j] = area
				}
				cl.Area = areas
			}
			copied.Clip[i] = cl
		}
	}
	return &copied
}

// copyEditorActions 零反射深拷贝Action切片
// 入参: actions 原动作切片
// 返回: []Action 独立副本
func copyEditorActions(actions []Action) []Action {
	if actions == nil {
		return nil
	}
	out := make([]Action, len(actions))
	for i, a := range actions {
		if a.Region != nil {
			reg := Region{}
			if a.Region.Area != nil {
				reg.Area = make([]RegionArea, len(a.Region.Area))
				for j, area := range a.Region.Area {
					reg.Area[j] = RegionArea{Start: area.Start, Command: slices.Clone(area.Command)}
				}
			}
			a.Region = &reg
		}
		if a.Goto != nil {
			g := Goto{}
			if a.Goto.Dest != nil {
				d := *a.Goto.Dest
				if d.Left != nil {
					v := *d.Left
					d.Left = &v
				}
				if d.Right != nil {
					v := *d.Right
					d.Right = &v
				}
				if d.Top != nil {
					v := *d.Top
					d.Top = &v
				}
				if d.Bottom != nil {
					v := *d.Bottom
					d.Bottom = &v
				}
				if d.Zoom != nil {
					v := *d.Zoom
					d.Zoom = &v
				}
				g.Dest = &d
			}
			if a.Goto.Bookmark != nil {
				bm := *a.Goto.Bookmark
				g.Bookmark = &bm
			}
			a.Goto = &g
		}
		if a.URI != nil {
			u := *a.URI
			a.URI = &u
		}
		if a.GotoA != nil {
			ga := *a.GotoA
			if ga.NewWindow != nil {
				v := *ga.NewWindow
				ga.NewWindow = &v
			}
			a.GotoA = &ga
		}
		if a.Sound != nil {
			s := *a.Sound
			if s.Volume != nil {
				v := *s.Volume
				s.Volume = &v
			}
			a.Sound = &s
		}
		if a.Movie != nil {
			m := *a.Movie
			a.Movie = &m
		}
		out[i] = a
	}
	return out
}

// copyEditorPatternContent 零反射深拷贝PatternContent
// 入参: pc 原图案单元内容
// 返回: PatternContent 独立副本
func copyEditorPatternContent(pc PatternContent) PatternContent {
	if len(pc.Objects) != 0 {
		pc.Objects, _ = copyEditorGraphicObjectsBatch(nil, pc.Objects)
	}
	if pc.TextObject != nil {
		out := make([]TextObject, len(pc.TextObject))
		for i, v := range pc.TextObject {
			out[i] = copyEditorTextObject(v)
		}
		pc.TextObject = out
	}
	if pc.PathObject != nil {
		out := make([]PathObject, len(pc.PathObject))
		for i, v := range pc.PathObject {
			out[i] = copyEditorPathObject(v)
		}
		pc.PathObject = out
	}
	if pc.ImageObject != nil {
		out := make([]ImageObject, len(pc.ImageObject))
		for i, v := range pc.ImageObject {
			out[i] = copyEditorImageObject(v)
		}
		pc.ImageObject = out
	}
	if pc.CompositeObject != nil {
		out := make([]CompositeObject, len(pc.CompositeObject))
		for i, v := range pc.CompositeObject {
			out[i] = copyEditorCompositeObject(v)
		}
		pc.CompositeObject = out
	}
	if pc.PageBlock != nil {
		pc.PageBlock = copyEditorPageBlocks(pc.PageBlock)
	}
	return pc
}

// copyEditorAnnotations 零反射深拷贝页面批注切片
// 入参: items 原批注切片
// 返回: []Annotation 独立副本
func copyEditorAnnotations(items []Annotation) []Annotation {
	if items == nil {
		return nil
	}
	out := make([]Annotation, len(items))
	for i, a := range items {
		if a.Visible != nil {
			v := *a.Visible
			a.Visible = &v
		}
		if a.Print != nil {
			v := *a.Print
			a.Print = &v
		}
		if a.ReadOnly != nil {
			v := *a.ReadOnly
			a.ReadOnly = &v
		}
		if a.Parameters != nil {
			p := &AnnotationParameters{Parameter: slices.Clone(a.Parameters.Parameter)}
			a.Parameters = p
		}
		if a.Appearance != nil {
			ap := *a.Appearance
			pc := copyEditorPatternContent(PatternContent{
				Objects:         ap.Objects,
				TextObject:      ap.TextObject,
				PathObject:      ap.PathObject,
				ImageObject:     ap.ImageObject,
				CompositeObject: ap.CompositeObject,
				PageBlock:       ap.PageBlock,
			})
			ap.Objects = pc.Objects
			ap.TextObject = pc.TextObject
			ap.PathObject = pc.PathObject
			ap.ImageObject = pc.ImageObject
			ap.CompositeObject = pc.CompositeObject
			ap.PageBlock = pc.PageBlock
			a.Appearance = &ap
		}
		out[i] = a
	}
	return out
}

// cloneStringSliceMap 零反射深拷贝map[string][]string
// 入参: values 原映射
// 返回: map[string][]string 独立副本
func cloneStringSliceMap(values map[string][]string) map[string][]string {
	if values == nil {
		return nil
	}
	out := make(map[string][]string, len(values))
	for k, v := range values {
		out[k] = slices.Clone(v)
	}
	return out
}

// copyEditorCompositeGraphicUnit 复制CompositeGraphicUnit的可变字段，保留内部只读状态
// 入参: value 原值
// 返回: CompositeGraphicUnit 独立副本
func copyEditorCompositeGraphicUnit(value CompositeGraphicUnit) CompositeGraphicUnit {
	hasTyped := len(value.TextObject)+len(value.PathObject)+len(value.ImageObject)+len(value.CompositeObject) != 0
	if len(value.Objects) != 0 {
		value.Objects, _ = copyEditorGraphicObjectsBatch(nil, value.Objects)
		if hasTyped {
			fillTypedObjects(value.Objects, &value.TextObject, &value.PathObject, &value.ImageObject, &value.CompositeObject)
		} else {
			value.TextObject, value.PathObject, value.ImageObject, value.CompositeObject = nil, nil, nil, nil
		}
	} else {
		value.Objects = nil
		value.TextObject = slices.Clone(value.TextObject)
		for i := range value.TextObject {
			value.TextObject[i] = copyEditorTextObject(value.TextObject[i])
		}
		value.PathObject = slices.Clone(value.PathObject)
		for i := range value.PathObject {
			value.PathObject[i] = copyEditorPathObject(value.PathObject[i])
		}
		value.ImageObject = slices.Clone(value.ImageObject)
		for i := range value.ImageObject {
			value.ImageObject[i] = copyEditorImageObject(value.ImageObject[i])
		}
		value.CompositeObject = slices.Clone(value.CompositeObject)
		for i := range value.CompositeObject {
			value.CompositeObject[i] = copyEditorCompositeObject(value.CompositeObject[i])
		}
	}
	value.PageBlock = copyEditorPageBlocks(value.PageBlock)
	return value
}

// copyEditorPageContent 复制PageContent的可变字段，保留内部只读状态
// 入参: value 原值
// 返回: PageContent 独立副本
func copyEditorPageContent(value PageContent) PageContent {
	value.Template = slices.Clone(value.Template)
	value.PageRes = slices.Clone(value.PageRes)
	value.Content.Layer = slices.Clone(value.Content.Layer)
	for i := range value.Content.Layer {
		value.Content.Layer[i] = copyEditorLayer(value.Content.Layer[i])
	}
	value.Actions = cloneEditorData(value.Actions)
	return value
}

// copyEditorPageBlocks 递归复制PageBlock切片
// 入参: blocks 原页块切片
// 返回: []PageBlock 独立副本
func copyEditorPageBlocks(blocks []PageBlock) []PageBlock {
	if len(blocks) == 0 {
		return nil
	}
	out := slices.Clone(blocks)
	for i := range out {
		if len(out[i].Objects) != 0 {
			out[i].Objects, _ = copyEditorGraphicObjectsBatch(nil, out[i].Objects)
		}
		if len(out[i].TextObject) != 0 {
			out[i].TextObject = slices.Clone(out[i].TextObject)
			for j := range out[i].TextObject {
				out[i].TextObject[j] = copyEditorTextObject(out[i].TextObject[j])
			}
		}
		if len(out[i].PathObject) != 0 {
			out[i].PathObject = slices.Clone(out[i].PathObject)
			for j := range out[i].PathObject {
				out[i].PathObject[j] = copyEditorPathObject(out[i].PathObject[j])
			}
		}
		if len(out[i].ImageObject) != 0 {
			out[i].ImageObject = slices.Clone(out[i].ImageObject)
			for j := range out[i].ImageObject {
				out[i].ImageObject[j] = copyEditorImageObject(out[i].ImageObject[j])
			}
		}
		if len(out[i].CompositeObject) != 0 {
			out[i].CompositeObject = slices.Clone(out[i].CompositeObject)
			for j := range out[i].CompositeObject {
				out[i].CompositeObject[j] = copyEditorCompositeObject(out[i].CompositeObject[j])
			}
		}
		out[i].PageBlock = copyEditorPageBlocks(out[i].PageBlock)
	}
	return out
}

// copyEditorLayer 复制Layer的可变字段，保留内部只读状态
// 入参: value 原值
// 返回: Layer 独立副本
func copyEditorLayer(value Layer) Layer {
	value.PageBlock = copyEditorPageBlocks(value.PageBlock)
	hasTyped := len(value.TextObject)+len(value.PathObject)+len(value.ImageObject)+len(value.CompositeObject) != 0
	if len(value.Objects) != 0 {
		value.Objects, _ = copyEditorGraphicObjectsBatch(nil, value.Objects)
		if hasTyped {
			fillTypedObjects(value.Objects, &value.TextObject, &value.PathObject, &value.ImageObject, &value.CompositeObject)
		} else {
			value.TextObject, value.PathObject, value.ImageObject, value.CompositeObject = nil, nil, nil, nil
		}
		return value
	}
	value.Objects = nil
	value.TextObject = slices.Clone(value.TextObject)
	for i := range value.TextObject {
		value.TextObject[i] = copyEditorTextObject(value.TextObject[i])
	}
	value.PathObject = slices.Clone(value.PathObject)
	for i := range value.PathObject {
		value.PathObject[i] = copyEditorPathObject(value.PathObject[i])
	}
	value.ImageObject = slices.Clone(value.ImageObject)
	for i := range value.ImageObject {
		value.ImageObject[i] = copyEditorImageObject(value.ImageObject[i])
	}
	value.CompositeObject = slices.Clone(value.CompositeObject)
	for i := range value.CompositeObject {
		value.CompositeObject[i] = copyEditorCompositeObject(value.CompositeObject[i])
	}
	return value
}

// fillTypedObjects 从已克隆的图形对象列表轻量填充分类对象切片，避免二次深拷贝
// 入参: objects 已隔离的图形对象切片, texts 文本切片指针, paths 路径切片指针, images 图像切片指针, composites 复合对象切片指针
func fillTypedObjects(objects []GraphicObject, texts *[]TextObject, paths *[]PathObject, images *[]ImageObject, composites *[]CompositeObject) {
	var nText, nPath, nImage, nComposite int
	for i := range objects {
		switch objects[i].Type {
		case "TextObject", "Text":
			nText++
		case "PathObject", "Path":
			nPath++
		case "ImageObject":
			nImage++
		case "CompositeObject":
			nComposite++
		}
	}
	var textSlice []TextObject
	var pathSlice []PathObject
	var imageSlice []ImageObject
	var compositeSlice []CompositeObject
	if nText != 0 {
		textSlice = make([]TextObject, 0, nText)
	}
	if nPath != 0 {
		pathSlice = make([]PathObject, 0, nPath)
	}
	if nImage != 0 {
		imageSlice = make([]ImageObject, 0, nImage)
	}
	if nComposite != 0 {
		compositeSlice = make([]CompositeObject, 0, nComposite)
	}
	for i := range objects {
		switch objects[i].Type {
		case "TextObject", "Text":
			if objects[i].TextObject != nil {
				textSlice = append(textSlice, *objects[i].TextObject)
			}
		case "PathObject", "Path":
			if objects[i].PathObject != nil {
				pathSlice = append(pathSlice, *objects[i].PathObject)
			}
		case "ImageObject":
			if objects[i].ImageObject != nil {
				imageSlice = append(imageSlice, *objects[i].ImageObject)
			}
		case "CompositeObject":
			if objects[i].CompositeObject != nil {
				compositeSlice = append(compositeSlice, *objects[i].CompositeObject)
			}
		}
	}
	*texts, *paths, *images, *composites = textSlice, pathSlice, imageSlice, compositeSlice
}

// clonePageContentWithTyped 深拷贝页面内容并同步分类对象切片，仅克隆一次Objects
// 入参: ctx 取消上下文, value 原页面内容
// 返回: PageContent 独立隔离的页面内容副本, error 取消错误
func clonePageContentWithTyped(ctx context.Context, value PageContent) (PageContent, error) {
	if err := ctx.Err(); err != nil {
		return PageContent{}, err
	}
	copied := value
	copied.Template = slices.Clone(value.Template)
	copied.PageRes = slices.Clone(value.PageRes)
	copied.Actions = cloneEditorData(value.Actions)
	if len(value.Content.Layer) != 0 {
		layers := make([]Layer, len(value.Content.Layer))
		for i, srcLayer := range value.Content.Layer {
			if err := ctx.Err(); err != nil {
				return PageContent{}, err
			}
			layer := Layer{ID: srcLayer.ID, Type: srcLayer.Type, DrawParam: srcLayer.DrawParam, PageBlock: copyEditorPageBlocks(srcLayer.PageBlock)}
			if len(srcLayer.Objects) != 0 {
				objects, err := copyEditorGraphicObjectsBatch(ctx, srcLayer.Objects)
				if err != nil {
					return PageContent{}, err
				}
				layer.Objects = objects
				fillTypedObjects(layer.Objects, &layer.TextObject, &layer.PathObject, &layer.ImageObject, &layer.CompositeObject)
			} else {
				layer = copyEditorLayer(srcLayer)
			}
			layers[i] = layer
		}
		copied.Content.Layer = layers
	} else {
		copied.Content.Layer = nil
	}
	return copied, ctx.Err()
}

// copyStrokeFlags 在XML反序列化后保留图元显式零值描边与字形属性标志
// 入参: dst 目标图元指针, src 来源图元
func copyStrokeFlags(dst *GraphicObject, src GraphicObject) {
	if dst.TextObject != nil && src.TextObject != nil {
		dst.TextObject.LineWidthSet = src.TextObject.LineWidthSet
		dst.TextObject.MiterLimitSet = src.TextObject.MiterLimitSet
		dst.TextObject.WeightSet = src.TextObject.WeightSet
		dst.TextObject.ItalicSet = src.TextObject.ItalicSet
		dst.TextObject.DashPatternSet = src.TextObject.DashPatternSet
	}
	if dst.PathObject != nil && src.PathObject != nil {
		dst.PathObject.LineWidthSet = src.PathObject.LineWidthSet
		dst.PathObject.MiterLimitSet = src.PathObject.MiterLimitSet
		dst.PathObject.DashPatternSet = src.PathObject.DashPatternSet
	}
	if dst.ImageObject != nil && src.ImageObject != nil {
		dst.ImageObject.LineWidthSet = src.ImageObject.LineWidthSet
		dst.ImageObject.MiterLimitSet = src.ImageObject.MiterLimitSet
		dst.ImageObject.DashPatternSet = src.ImageObject.DashPatternSet
	}
}

// copiedObjectStyle 保留复杂路径与文字的原始颜色引用，普通对象沿用有效样式快照
// 入参: object 原对象, layer 图层绘制参数
// 返回: GraphicObject 复制快照, error 错误信息
func (e *Editor) copiedObjectStyle(object GraphicObject, layer string) (GraphicObject, error) {
	result, err := e.resolveEditorStyle(object, layer)
	if err != nil && editReason(err) == EditUnsupportedColor {
		if result.Type != "" {
			return result, nil
		}
		return cloneEditorData(object), nil
	}
	return result, err
}

// snapshotOrigin 获取当前文档内捕获时的原文来源，外部快照按普通对象校验
// 入参: object 对象快照
// 返回: *editorObjectOrigin 原文来源
func (e *Editor) snapshotOrigin(object GraphicObject) *editorObjectOrigin {
	if object.origin != nil {
		if object.origin.editor == e && e.documentIdentity().matches(object.origin.document) || object.origin.page != nil && e.source != nil && e.source.page(object.origin.page.ref.ID) == object.origin.page {
			return object.origin
		}
		return nil
	}
	return e.objectOrigin(editorObjectID(object))
}

// copyObjectOrigin 复制原XML并重映射内部标识和引用，不修改共享资源与原对象
// 入参: before 输入快照, after 副本快照, maximum 本批次最大标识
// 返回: GraphicObject 副本, *editorObjectOrigin 副本原文, error 错误信息
func (e *Editor) copyObjectOrigin(before, after GraphicObject, maximum *uint64) (GraphicObject, *editorObjectOrigin, error) {
	origin := e.snapshotOrigin(before)
	if origin == nil {
		return after, nil, nil
	}
	rootID := editorResourceID(origin.node.attr("ID"))
	ids := map[string]string{rootID: editorObjectID(after)}
	selfReference := false
	var collect func(*editorXML) error
	collect = func(node *editorXML) error {
		for _, attr := range node.attrs {
			if attr.Name.Space == "" && editorObjectReference(attr.Name.Local) && editorResourceID(attr.Value) == rootID {
				selfReference = true
			}
		}
		if (node.name.Local == "Font" || node.name.Local == "Substitution") && editorResourceID(editorImportText(origin.data, node)) == rootID {
			selfReference = true
		}
		for _, child := range node.children {
			if id := editorResourceID(child.attr("ID")); id != "" {
				if ids[id] != "" {
					return fmt.Errorf("duplicate object ID %q", id)
				}
				if *maximum >= maxUnitID {
					return fmt.Errorf("MaxUnitID exceeds uint32 range")
				}
				*maximum += 1
				ids[id] = formatUnitID(*maximum)
			}
			if err := collect(child); err != nil {
				return err
			}
		}
		return nil
	}
	if err := collect(origin.node); err != nil {
		return GraphicObject{}, nil, err
	}
	if len(ids) == 1 && !selfReference {
		return after, origin, nil
	}
	data, err := editorXMLObject(origin.data, origin.node, origin.object, after)
	if err != nil {
		return GraphicObject{}, nil, err
	}
	data, err = editorXMLStandalone(data, origin.node)
	if err != nil {
		return GraphicObject{}, nil, err
	}
	root, err := parseEditorXML(data)
	if err != nil {
		return GraphicObject{}, nil, err
	}
	data, err = editorXMLRemapIDs(data, root, ids)
	if err != nil {
		return GraphicObject{}, nil, err
	}
	root, err = parseEditorXML(data)
	if err != nil {
		return GraphicObject{}, nil, err
	}
	result := GraphicObject{Type: after.Type}
	var target any
	switch result.Type {
	case "TextObject":
		result.TextObject = new(TextObject)
		target = result.TextObject
	case "PathObject":
		result.PathObject = new(PathObject)
		target = result.PathObject
	case "ImageObject":
		result.ImageObject = new(ImageObject)
		target = result.ImageObject
	case "CompositeObject":
		result.CompositeObject = new(CompositeObject)
		target = result.CompositeObject
	}
	if err := xml.Unmarshal(data, target); err != nil {
		return GraphicObject{}, nil, err
	}
	if result.Type == "TextObject" && after.Type == "TextObject" {
		result.TextObject.layout = after.TextObject.layout
	}
	copyStrokeFlags(&result, after)
	result.setCompositeState(after.compositeState())
	if result.Type == "CompositeObject" && after.Type == "CompositeObject" {
		result.CompositeObject.states = remapCompositeStates(after.CompositeObject.states, ids)
	}
	root.parent = origin.node.parent
	return result, &editorObjectOrigin{page: origin.page, data: data, node: root, object: result}, nil
}

// copiedLayerStyle 保留复合对象和复杂路径的图层参数，普通对象使用已解析样式
// 入参: object 对象
// 返回: string 绘制参数标识
func (e *Editor) copiedLayerStyle(object GraphicObject) string {
	if object.Type == "CompositeObject" || object.Type == "CompositeGraphicUnit" || object.Type == "PathObject" {
		if origin := e.snapshotOrigin(object); origin != nil {
			for parent := origin.node.parent; parent != nil; parent = parent.parent {
				if parent.name.Local == "Layer" {
					id := parent.attr("DrawParam")
					if object.Type == "PathObject" {
						restore := func() {}
						if origin.page != nil && origin.page.original != nil {
							restore = e.bindPageResources(origin.page.original)
						}
						_, err := e.resolveEditorStyle(object, id)
						restore()
						if err == nil || editReason(err) != EditUnsupportedColor {
							return ""
						}
					}
					return id
				}
			}
		}
	}
	return ""
}

// copiedTargetLayerStyle 解析目标页面上的复制图层参数并在跨页局部冲突时克隆提升
// 入参: style 源图层绘制参数标识, srcScope 源页面局部资源作用域, dstScope 目标页面局部资源作用域
// 返回: string 目标页面可用的绘制参数标识, error 资源克隆错误
func (e *Editor) copiedTargetLayerStyle(style string, srcScope, dstScope []*parsedRes) (string, error) {
	if style == "" {
		return "", nil
	}
	mapped, _, err := e.promoteScopedResource(style, "DrawParam", srcScope, dstScope, false, make(map[string]bool))
	return mapped, err
}

// pageLocalScope 获取指定页面的局部资源列表
// 入参: page 页面索引
// 返回: []*parsedRes 页面局部资源作用域
func (e *Editor) pageLocalScope(page int) []*parsedRes {
	if len(e.pages[page].pageResources) > 0 {
		return e.pages[page].pageResources
	}
	if e.source != nil {
		if source := e.source.page(e.pages[page].ID); source != nil && source.original != nil {
			return source.original.pageResources
		}
	}
	return nil
}

// resolveScopeResourceFile 按局部作用域与文档公共资源优先级定位资源声明所在路径
// 入参: scope 页面局部资源作用域, id 资源标识
// 返回: string 命中的资源文件路径标识，未找到时为空
func (e *Editor) resolveScopeResourceFile(scope []*parsedRes, id string) string {
	for _, resource := range e.resources {
		if resID := resource.id(); resID != "" && sameResourceID(resID, id) {
			return "@editor/" + editorResourceID(id)
		}
	}
	for _, parsed := range slices.Backward(scope) {
		if parsedHasResource(parsed, id, "") {
			return parsed.path
		}
	}
	if e.source != nil {
		reader := e.source.reader
		common := e.source.document.CommonData
		for _, list := range [][]string{common.DocumentRes, common.PublicRes} {
			for _, loc := range slices.Backward(list) {
				parsed, err := reader.parseResFileContext(context.Background(), reader.ResPath(loc))
				if err == nil && parsedHasResource(parsed, id, "") {
					return parsed.path
				}
			}
		}
	}
	return ""
}

// promoteScopedResource 在源页与目标页资源作用域不一致时将源资源克隆注册为独立文档资源
// 入参: id 原资源标识, kind 期望资源类型, srcScope 源页面作用域, dstScope 目标页面作用域, forceDoc 是否作为文档级资源内部依赖, visiting 循环依赖检查集合
// 返回: string 目标资源标识, bool 是否已重映射, error 读取、解析或循环错误
func (e *Editor) promoteScopedResource(id, kind string, srcScope, dstScope []*parsedRes, forceDoc bool, visiting map[string]bool) (string, bool, error) {
	key := editorResourceID(id)
	if key == "" || e.source == nil {
		return id, false, nil
	}
	srcFile := e.resolveScopeResourceFile(srcScope, key)
	if srcFile == "" || strings.HasPrefix(srcFile, "@editor/") {
		return id, false, nil
	}
	dstFile := e.resolveScopeResourceFile(dstScope, key)
	docFile := e.resolveScopeResourceFile(nil, key)
	if srcFile == dstFile && (!forceDoc || srcFile == docFile) {
		return id, false, nil
	}
	cacheKey := srcFile + "\x00" + key
	if cached := e.promoted[cacheKey]; cached != "" && strings.HasPrefix(e.resolveScopeResourceFile(nil, cached), "@editor/") {
		return cached, true, nil
	}
	if visiting[cacheKey] {
		return "", false, fmt.Errorf("cyclic resource reference %q", id)
	}
	visiting[cacheKey] = true
	defer delete(visiting, cacheKey)
	reader := e.source.reader
	resData, err := reader.readFile(srcFile)
	if err != nil {
		return "", false, err
	}
	resRoot, err := parseEditorXML(resData)
	if err != nil {
		return "", false, err
	}
	var resNode *editorXML
	var groupName string
	for _, group := range resRoot.children {
		elemName := editorResourceElement(group.name.Local)
		if elemName == "" {
			continue
		}
		for _, child := range group.children {
			if child.matchesOFD(elemName) && sameResourceID(child.attr("ID"), key) {
				if kind == "" || elemName == kind || (kind == "Image" || kind == "Audio" || kind == "Video") && elemName == "MultiMedia" {
					resNode, groupName = child, group.name.Local
					break
				}
				if resNode == nil {
					resNode, groupName = child, group.name.Local
				}
			}
		}
		if resNode != nil && (kind == "" || editorResourceElement(groupName) == kind) {
			break
		}
	}
	if resNode == nil {
		return "", false, fmt.Errorf("resource %q not found in %s", id, srcFile)
	}
	var innerSrcScope []*parsedRes
	if srcFile != docFile {
		innerSrcScope = srcScope
		if len(innerSrcScope) == 0 {
			if parsed, parseErr := reader.parseResFileContext(context.Background(), srcFile); parseErr == nil && parsed != nil {
				innerSrcScope = []*parsedRes{parsed}
			}
		}
	}
	baseLoc := resRoot.attr("BaseLoc")
	standalone, err := editorXMLStandalone(resData[resNode.start:resNode.end], resNode)
	if err != nil {
		return "", false, err
	}
	var newID string
	switch groupName {
	case "Fonts":
		var f Font
		if err := xml.Unmarshal(standalone, &f); err != nil {
			return "", false, err
		}
		newID, err = e.nextID()
		if err != nil {
			return "", false, err
		}
		f.ID = newID
		var res editorResource
		if loc := strings.TrimSpace(f.FontFile); loc != "" {
			fontPath := resolveResourcePath(srcFile, baseLoc, loc)
			fontBytes, readErr := reader.readFile(fontPath)
			if readErr != nil {
				return "", false, readErr
			}
			resName := e.packageName("Res/Fonts/Font_" + newID + strings.ToLower(path.Ext(fontPath)))
			f.FontFile = "/" + resName
			res = editorResource{name: resName, data: fontBytes, font: &f}
		} else {
			f.FontFile = ""
			res = editorResource{font: &f}
		}
		e.resources = append(e.resources, res)
		e.markFontChange(newID, false)
	case "MultiMedias":
		mmRoot, parseErr := parseEditorXML(standalone)
		if parseErr != nil {
			return "", false, parseErr
		}
		standalone, _, err = e.remapXMLResources(standalone, mmRoot, innerSrcScope, dstScope, true, visiting)
		if err != nil {
			return "", false, err
		}
		var m MultiMedia
		if err := xml.Unmarshal(standalone, &m); err != nil {
			return "", false, err
		}
		newID, err = e.nextID()
		if err != nil {
			return "", false, err
		}
		m.ID = newID
		mediaPath := resolveResourcePath(srcFile, baseLoc, strings.TrimSpace(m.MediaFile))
		mediaBytes, readErr := reader.readFile(mediaPath)
		if readErr != nil {
			return "", false, readErr
		}
		dir, prefix := "Res/Images", "Image_"
		if m.Type != "Image" {
			dir, prefix = "Res/Media", "Media_"
		}
		resName := e.packageName(dir + "/" + prefix + newID + strings.ToLower(path.Ext(mediaPath)))
		m.MediaFile = "/" + resName
		e.resources = append(e.resources, editorResource{name: resName, data: mediaBytes, image: &m})
		if m.Type == "Image" {
			if cfg, _, cfgErr := baseimage.DecodeConfigData(mediaBytes); cfgErr == nil {
				e.images[newID] = image.Pt(cfg.Width, cfg.Height)
			}
		}
	case "ColorSpaces":
		var cs ColorSpace
		if err := xml.Unmarshal(standalone, &cs); err != nil {
			return "", false, err
		}
		newID, err = e.nextID()
		if err != nil {
			return "", false, err
		}
		cs.ID = newID
		cs.Palette = slices.Clone(cs.Palette)
		res := editorResource{space: &cs}
		if loc := strings.TrimSpace(cs.Profile); loc != "" {
			profPath := resolveResourcePath(srcFile, baseLoc, loc)
			profBytes, readErr := reader.readFile(profPath)
			if readErr != nil {
				return "", false, readErr
			}
			if parsedProf, profErr := parseColorProfile(cs.Type, profBytes); profErr == nil {
				cs.profile = parsedProf
			}
			res.name = e.packageName("Res/ColorSpaces/ColorSpace_" + newID + ".icc")
			res.data = profBytes
			cs.Profile = "/" + res.name
		}
		e.resources = append(e.resources, res)
	case "DrawParams":
		if linkLoc := strings.TrimSpace(resNode.attr("Link")); linkLoc != "" {
			extPath := resolveResourcePath(srcFile, baseLoc, linkLoc)
			extData, readErr := reader.readFile(extPath)
			if readErr != nil {
				return "", false, readErr
			}
			extRoot, parseErr := parseEditorXML(extData)
			if parseErr != nil {
				return "", false, parseErr
			}
			standalone, err = editorXMLStandalone(extData[extRoot.start:extRoot.end], extRoot)
			if err != nil {
				return "", false, err
			}
			extRoot, err = parseEditorXML(standalone)
			if err != nil {
				return "", false, err
			}
			standalone, err = editorXMLAttribute(standalone, extRoot, "ID", key)
			if err != nil {
				return "", false, err
			}
			if rel := resNode.attr("Relative"); rel != "" {
				extRoot, err = parseEditorXML(standalone)
				if err != nil {
					return "", false, err
				}
				standalone, err = editorXMLAttribute(standalone, extRoot, "Relative", rel)
				if err != nil {
					return "", false, err
				}
			}
		}
		var dp DrawParam
		wrapped, objIDs, err := e.promoteXMLResource(standalone, groupName, &dp, innerSrcScope, dstScope, visiting)
		if err != nil {
			return "", false, err
		}
		newID = objIDs[key]
		refs, err := editorResourceReferences(wrapped)
		if err != nil {
			return "", false, err
		}
		e.resources = append(e.resources, editorResource{name: e.packageName("Res/DrawParams/DrawParam_" + newID + ".xml"), data: wrapped, draw: &dp, references: refs})
	case "CompositeGraphicUnits":
		if extLoc := strings.TrimSpace(resNode.attr("BaseLoc")); extLoc != "" {
			extPath := resolveResourcePath(srcFile, baseLoc, extLoc)
			extData, readErr := reader.readFile(extPath)
			if readErr != nil {
				return "", false, readErr
			}
			extRoot, parseErr := parseEditorXML(extData)
			if parseErr != nil {
				return "", false, parseErr
			}
			extStandalone, stdErr := editorXMLStandalone(extData[extRoot.start:extRoot.end], extRoot)
			if stdErr != nil {
				return "", false, stdErr
			}
			extParsed, pErr := parseEditorXML(extStandalone)
			if pErr != nil {
				return "", false, pErr
			}
			var innerContent []byte
			if extParsed.name.Local == "CompositeGraphicUnit" {
				if extParsed.open != extParsed.end {
					innerContent = bytes.Clone(extStandalone[extParsed.open:extParsed.close])
				}
			} else {
				wrappedContent, wrapErr := editorXMLContainer("Content", nil, bytes.TrimPrefix(extStandalone, []byte(xml.Header)))
				if wrapErr != nil {
					return "", false, wrapErr
				}
				innerContent = bytes.TrimPrefix(wrappedContent, []byte(xml.Header))
			}
			cguRoot, cErr := parseEditorXML(standalone)
			if cErr != nil {
				return "", false, cErr
			}
			patch, attrErr := editorXMLAttributeChange(standalone, cguRoot, "BaseLoc", nil)
			if attrErr != nil {
				return "", false, attrErr
			}
			standalone = editorPatchXML(standalone, []editorXMLPatch{patch})
			cguRoot, err = parseEditorXML(standalone)
			if err != nil {
				return "", false, err
			}
			if cguRoot.open == cguRoot.end {
				standalone = editorPatchXML(standalone, []editorXMLPatch{editorXMLContent(standalone, cguRoot, innerContent)})
			} else {
				standalone = editorPatchXML(standalone, []editorXMLPatch{{cguRoot.close, cguRoot.close, innerContent}})
			}
		}
		wrapped, objIDs, err := e.promoteXMLResource(standalone, groupName, nil, innerSrcScope, dstScope, visiting)
		if err != nil {
			return "", false, err
		}
		newID = objIDs[key]
		res, err := e.compositeResource(newID, wrapped)
		if err != nil {
			return "", false, err
		}
		res.objectIDs = objIDs
		e.resources = append(e.resources, res)
	default:
		return id, false, nil
	}
	e.promoted[cacheKey] = newID
	return newID, true, nil
}

// promoteXMLResource 重映射定义节点的资源依赖与内部标识并封装为独立Res文档
// 入参: standalone 独立资源定义片段, group 容器元素名, target 可选解码目标, srcScope 源页面作用域, dstScope 目标页面作用域, visiting 循环检查集合
// 返回: []byte 独立Res文档, map[string]string 内部标识映射, error 解析或重映射错误
func (e *Editor) promoteXMLResource(standalone []byte, group string, target any, srcScope, dstScope []*parsedRes, visiting map[string]bool) ([]byte, map[string]string, error) {
	root, err := parseEditorXML(standalone)
	if err != nil {
		return nil, nil, err
	}
	standalone, changed, err := e.remapXMLResources(standalone, root, srcScope, dstScope, true, visiting)
	if err != nil {
		return nil, nil, err
	}
	if changed {
		root, err = parseEditorXML(standalone)
		if err != nil {
			return nil, nil, err
		}
	}
	objIDs := make(map[string]string)
	if err := e.collectCompositeIDs(root, objIDs); err != nil {
		return nil, nil, err
	}
	standalone, err = editorXMLRemapOnlyIDs(standalone, root, objIDs)
	if err != nil {
		return nil, nil, err
	}
	if target != nil {
		if err := xml.Unmarshal(standalone, target); err != nil {
			return nil, nil, err
		}
	}
	wrapped, err := editorXMLContainer(group, nil, bytes.TrimPrefix(standalone, []byte(xml.Header)))
	if err != nil {
		return nil, nil, err
	}
	wrapped, err = editorXMLContainer("Res", ofdAttrs{{Name: xml.Name{Local: "BaseLoc"}, Value: "."}}, bytes.TrimPrefix(wrapped, []byte(xml.Header)))
	if err != nil {
		return nil, nil, err
	}
	return wrapped, objIDs, nil
}

// remapXMLResources 扫描并按需克隆提升XML片段引用的页面局部资源
// 入参: data XML片段, root 解析根节点, srcScope 源页面作用域, dstScope 目标页面作用域, forceDoc 是否按文档级依赖处理, visiting 循环检查集合
// 返回: []byte 更新后的XML片段, bool 是否发生重写, error 资源克隆或编码错误
func (e *Editor) remapXMLResources(data []byte, root *editorXML, srcScope, dstScope []*parsedRes, forceDoc bool, visiting map[string]bool) ([]byte, bool, error) {
	if e.source == nil || len(srcScope) == 0 && len(dstScope) == 0 {
		return data, false, nil
	}
	var patches []editorXMLPatch
	var visit func(*editorXML) error
	visit = func(node *editorXML) error {
		if classifyOFDNamespace(node.name.Space) != ofdXMLUnknown {
			decoder := xml.NewDecoder(bytes.NewReader(data[node.start:node.open]))
			token, err := decoder.RawToken()
			if err != nil {
				return err
			}
			start := token.(xml.StartElement)
			changed := false
			for i := range start.Attr {
				attr := &start.Attr[i]
				if attr.Name.Space != "" {
					continue
				}
				kind, isResRef := editorScopedResourceAttrKind(node.name.Local, attr.Name.Local)
				if !isResRef {
					continue
				}
				mapped, ok, promErr := e.promoteScopedResource(attr.Value, kind, srcScope, dstScope, forceDoc, visiting)
				if promErr != nil {
					return promErr
				}
				if ok {
					attr.Value, changed = mapped, true
				}
			}
			if changed {
				encoded, encErr := encodeStartElementToken(start, node.open == node.end)
				if encErr != nil {
					return encErr
				}
				patches = append(patches, editorXMLPatch{node.start, node.open, encoded})
			}
			if len(node.children) == 0 {
				textKind := ""
				if node.name.Local == "Thumbnail" || node.name.Local == "Substitution" {
					textKind = "Image"
				} else if node.name.Local == "Font" && node.attr("ID") == "" {
					textKind = "Font"
				}
				if textKind != "" {
					mapped, ok, promErr := e.promoteScopedResource(strings.TrimSpace(editorImportText(data, node)), textKind, srcScope, dstScope, forceDoc, visiting)
					if promErr != nil {
						return promErr
					}
					if ok {
						patches = append(patches, editorXMLContent(data, node, []byte(mapped)))
					}
				}
			}
		}
		for _, child := range node.children {
			if err := visit(child); err != nil {
				return err
			}
		}
		return nil
	}
	if err := visit(root); err != nil {
		return nil, false, err
	}
	if len(patches) == 0 {
		return data, false, nil
	}
	return editorPatchXML(data, patches), true, nil
}

// remapCopiedObject 为跨页复制的对象副本克隆提升局部资源并重写引用
// 入参: object 已准备的对象副本, origin 副本原文来源, srcScope 源页面局部资源, dstScope 目标页面局部资源, targetPage 目标页面索引
// 返回: GraphicObject 更新后的对象副本, *editorObjectOrigin 更新后的原文来源, error 重映射或解码错误
func (e *Editor) remapCopiedObject(object GraphicObject, origin *editorObjectOrigin, srcScope, dstScope []*parsedRes, targetPage int) (GraphicObject, *editorObjectOrigin, error) {
	if e.source == nil || len(srcScope) == 0 && len(dstScope) == 0 {
		return object, origin, nil
	}
	targetSource := e.source.page(e.pages[targetPage].ID)
	var data []byte
	var err error
	if origin != nil {
		data, err = editorXMLObject(origin.data, origin.node, origin.object, object)
		if err == nil {
			data, err = editorXMLStandalone(data, origin.node)
		}
	} else {
		data, err = editorObjectXML(object)
	}
	if err != nil {
		return GraphicObject{}, nil, err
	}
	root, err := parseEditorXML(data)
	if err != nil {
		return GraphicObject{}, nil, err
	}
	remapped, changed, err := e.remapXMLResources(data, root, srcScope, dstScope, false, make(map[string]bool))
	if err != nil {
		return GraphicObject{}, nil, err
	}
	if !changed {
		if origin != nil && origin.page != targetSource {
			copiedOrigin := *origin
			copiedOrigin.page = targetSource
			origin = &copiedOrigin
		}
		return object, origin, nil
	}
	result := GraphicObject{Type: object.Type}
	var target any
	switch result.Type {
	case "TextObject":
		result.TextObject = new(TextObject)
		target = result.TextObject
	case "PathObject":
		result.PathObject = new(PathObject)
		target = result.PathObject
	case "ImageObject":
		result.ImageObject = new(ImageObject)
		target = result.ImageObject
	case "CompositeObject":
		result.CompositeObject = new(CompositeObject)
		target = result.CompositeObject
	}
	if err := xml.Unmarshal(remapped, target); err != nil {
		return GraphicObject{}, nil, err
	}
	if result.Type == "TextObject" && object.Type == "TextObject" {
		result.TextObject.layout = object.TextObject.layout
	}
	copyStrokeFlags(&result, object)
	result.setCompositeState(object.compositeState())
	if result.Type == "CompositeObject" && object.Type == "CompositeObject" {
		result.CompositeObject.states = object.CompositeObject.states
	}
	if origin == nil {
		return result, nil, nil
	}
	newRoot, err := parseEditorXML(remapped)
	if err != nil {
		return GraphicObject{}, nil, err
	}
	newRoot.parent = origin.node.parent
	return result, &editorObjectOrigin{page: targetSource, data: remapped, node: newRoot, object: result}, nil
}
