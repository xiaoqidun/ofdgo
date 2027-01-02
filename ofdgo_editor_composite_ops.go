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
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"image"
	"image/color"
	"maps"
	"math"
	"slices"
	"strconv"

	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
)

// transformLineBox 变换起点及有符号端点位移
// 入参: box 直线端点, matrix 坐标变换
// 返回: Box 变换后的端点
func transformLineBox(box Box, matrix Matrix) Box {
	x, y := matrix.Transform(box.X, box.Y)
	w, h := matrixVector(matrix, box.W, box.H)
	return Box{X: x, Y: y, W: w, H: h}
}

// appendCompositeClip 追加独立交集裁剪并记录可还原序号，保留原始裁剪XML
// 入参: node 对象节点, shape 裁剪路径, matrix 路径到裁剪坐标的变换, track 是否记录还原序号
// 返回: error 错误信息
func appendCompositeClip(node *editorCompositeNode, shape PathObject, matrix Matrix, track bool) error {
	for _, value := range matrix.Values() {
		if !finite(value) {
			return fmt.Errorf("clip transform exceeds finite range")
		}
	}
	clip := Clip{Area: []ClipArea{{CTM: matrix.String(), Path: []PathObject{shape}}}}
	if clips := *editorObjectClips(&node.object); clips != nil && slices.ContainsFunc(clips.Clip, func(previous Clip) bool { return clipEqual(previous, clip) }) {
		return nil
	}
	state := node.states[editorObjectID(node.object)]
	if track {
		crop := editorCompositeCrop{exists: node.node.child("Clips") != nil}
		if state.crop != nil {
			crop = *state.crop
		}
		count := 0
		if clips := node.object.ImageObject.Clips; clips != nil {
			count = len(clips.Clip)
		}
		crop.indexes = append(slices.Clone(crop.indexes), count)
		state.crop = &crop
	}
	data, err := encodeOFDXML(func(x *ofdXML) {
		x.clips(&Clips{Clip: []Clip{clip}}, "")
	})
	if err != nil {
		return err
	}
	data = bytes.TrimPrefix(data, []byte(xml.Header))
	root, err := parseEditorXML(data)
	if err != nil {
		return err
	}
	var patch editorXMLPatch
	if original := node.node.child("Clips"); original != nil {
		clip, err := editorXMLEncodedFragment(data, root.children[0], original.name.Space)
		if err != nil {
			return err
		}
		content := append(bytes.Clone(node.data[original.open:original.close]), clip...)
		patch = editorXMLContent(node.data, original, content)
	} else {
		data, err = editorXMLEncodedFragment(data, root, node.node.name.Space)
		if err != nil {
			return err
		}
		if actions := node.node.child("Actions"); actions != nil {
			patch = editorXMLPatch{actions.end, actions.end, data}
		} else {
			content := append(data, node.data[node.node.open:node.node.close]...)
			patch = editorXMLContent(node.data, node.node, content)
		}
	}
	updated, err := newEditorCompositeNode(editorPatchXML(node.data, []editorXMLPatch{patch}))
	if err != nil {
		return err
	}
	node.data, node.node, node.object, node.changed = updated.data, updated.node, updated.object, true
	node.setState(state)
	return nil
}

// clearCompositeSessionCrop 仅移除本次会话追加的图片裁剪，保留文档原有裁剪与目标边框范围
// 入参: node 图片节点
// 返回: error 错误信息
func clearCompositeSessionCrop(node *editorCompositeNode) error {
	if node.object.Type != "ImageObject" {
		return fmt.Errorf("composite member is not an image")
	}
	state := node.states[editorObjectID(node.object)]
	if state.crop == nil {
		return nil
	}
	clips := node.node.child("Clips")
	if clips == nil || node.object.ImageObject.Clips == nil {
		state.crop = nil
		node.setState(state)
		return nil
	}
	var patches []editorXMLPatch
	if !state.crop.exists && len(node.object.ImageObject.Clips.Clip) == len(state.crop.indexes) {
		patches = append(patches, editorXMLPatch{clips.start, clips.end, nil})
	} else {
		count := 0
		for _, child := range clips.children {
			if child.name.Local == "Clip" {
				if slices.Contains(state.crop.indexes, count) {
					patches = append(patches, editorXMLPatch{child.start, child.end, nil})
				}
				count++
			}
		}
	}
	updated, err := newEditorCompositeNode(editorPatchXML(node.data, patches))
	if err != nil {
		return err
	}
	node.data, node.node, node.object, node.changed = updated.data, updated.node, updated.object, true
	state.crop = nil
	node.setState(state)
	return nil
}

// resetCompositeImageCrop 清除图片会话与既有裁剪并还原完整原图边界，不还原后续资源替换
// 入参: node 图片节点
// 返回: error 错误信息
func resetCompositeImageCrop(node *editorCompositeNode) error {
	if node.object.Type != "ImageObject" {
		return fmt.Errorf("composite member is not an image")
	}
	state := node.states[editorObjectID(node.object)]
	if clips := node.node.child("Clips"); clips != nil {
		updated, err := newEditorCompositeNode(editorPatchXML(node.data, []editorXMLPatch{{clips.start, clips.end, nil}}))
		if err != nil {
			return err
		}
		node.data, node.node, node.object, node.changed = updated.data, updated.node, updated.object, true
	}
	if state.crop != nil {
		state.crop = nil
		node.setState(state)
	}
	object := cloneEditorData(node.object)
	if !node.boundaryInCTM {
		object = compositeBoundary(object, node.parent, true)
	}
	if full, err := object.ImageObject.ImageBounds(); err == nil {
		if b, bErr := ParseBox(object.ImageObject.Boundary); bErr == nil {
			eps := math.Max(1e-6, math.Max(full.W, full.H)*1e-6)
			if full.X < b.X-eps || full.Y < b.Y-eps || full.X+full.W > b.X+b.W+eps || full.Y+full.H > b.Y+b.H+eps {
				if err := cropImageObject(object.ImageObject, full); err != nil {
					return err
				}
				if !node.boundaryInCTM {
					object = compositeBoundary(object, node.parent, false)
				}
				if err := node.update(object); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// DeleteCompositeObjects 删除内部成员，保留容器、未选对象及其他实例，同步清理嵌套富文本、表格与条码标引，一次撤销恢复全部
// 入参: page 页面索引, path 父复合路径, indexes 成员序号
// 返回: error 错误信息
func (e *Editor) DeleteCompositeObjects(page int, path ObjectPath, indexes []int) error {
	hasRich := e.source != nil && len(e.richTextMetadataIndex().entries) > 0
	hasTable := e.source != nil && len(e.tableMetadataIndex().entries) > 0
	hasBarcode := e.source != nil && len(e.barcodeMetadataIndex().entries) > 0
	hasMeta := hasRich || hasTable || hasBarcode
	var removed map[string]bool
	var ancestorTables map[string]bool
	if hasTable {
		ancestorTables = make(map[string]bool)
		e.collectTablePathAncestorIDs(page, path, ancestorTables)
	}
	apply := func(ed *Editor) error {
		return ed.editCompositeObjects(page, path, indexes, func(_ *Renderer, nodes []*editorCompositeNode, _ []CompositeMember) error {
			var skipRes map[string]bool
			var visiting map[string]bool
			if hasMeta {
				removed = make(map[string]bool)
				visiting = make(map[string]bool)
				skipRes = ed.pageActiveCompositeResources(page, map[string]bool{editorResourceID(path.ID): true})
				if skipRes == nil {
					skipRes = make(map[string]bool)
				}
				selected := make(map[*editorCompositeNode]bool, len(nodes))
				for _, node := range nodes {
					selected[node] = true
				}
				if len(nodes) > 0 && nodes[0].owner != nil {
					for _, sibling := range nodes[0].owner.children {
						if !selected[sibling] {
							ed.collectActiveCompositeResourcesFromXML(sibling.node, skipRes, make(map[string]bool))
						}
					}
				}
			}
			for _, node := range nodes {
				if hasMeta {
					ed.collectCompositeXMLIDs(node.node, removed, visiting, skipRes)
				}
				removeCompositeStates(node.owner.states, node.node)
				node.owner.patches = append(node.owner.patches, editorXMLPatch{node.span.start, node.span.end, nil})
			}
			if len(nodes) > 0 && len(ancestorTables) > 0 {
				if removed == nil {
					removed = make(map[string]bool, len(ancestorTables))
				}
				maps.Copy(removed, ancestorTables)
			}
			return nil
		})
	}
	if !hasMeta {
		return apply(e)
	}
	return e.Transaction(func(e *Editor) error {
		if err := apply(e); err != nil {
			return err
		}
		if len(removed) == 0 {
			return nil
		}
		ids := slices.Collect(maps.Keys(removed))
		if err := e.cleanupCompositeRichTextMetadata(page, path, ids); err != nil {
			return err
		}
		if err := e.cleanupCompositeTableMetadata(page, path, ids); err != nil {
			return err
		}
		return e.cleanupCompositeBarcodeMetadata(page, path, ids)
	})
}

// CopyCompositeObjects 在原容器末尾复制选区并按页面毫米平移，保留原文并重映射副本内部标识
// 入参: page 页面索引, path 父复合路径, indexes 同一容器的成员序号, dx 页面横向位移, dy 页面纵向位移
// 返回: []int 按绘制顺序排列的副本序号, error 错误信息
func (e *Editor) CopyCompositeObjects(page int, path ObjectPath, indexes []int, dx, dy float64) ([]int, error) {
	if !finite(dx) || !finite(dy) {
		return nil, fmt.Errorf("copy requires finite offsets")
	}
	var result []int
	metadata := make(map[int]*richTextSnapshot)
	err := e.Transaction(func(e *Editor) error {
		err := e.editCompositeObjects(page, path, indexes, func(renderer *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
			container := nodes[0].span.parent
			for i, node := range nodes {
				if !members[i].Capabilities.Copy || node.span.parent != container {
					return fmt.Errorf("copy requires editable members in the same container")
				}
			}
			slices.SortFunc(nodes, func(a, b *editorCompositeNode) int { return a.index - b.index })
			for i, node := range nodes {
				snapshot, err := e.captureRichTextSnapshot(page, node.object)
				if err != nil {
					return err
				}
				if snapshot != nil {
					metadata[i] = snapshot
				}
			}
			data, states, err := e.copyCompositeNodes(renderer, nodes, dx, dy)
			if err != nil {
				return err
			}
			owner := nodes[0].owner
			maps.Copy(owner.states, states)
			owner.patches = append(owner.patches, editorXMLPatch{container.close, container.close, data})
			next := 0
			for _, member := range owner.children {
				if container.start < member.span.start && member.span.end <= container.close {
					next = member.index + 1
				}
			}
			for i := range nodes {
				result = append(result, next+i)
			}
			return nil
		})
		if err != nil {
			return err
		}
		return e.putCompositeRichTextCopies(page, path, result, metadata)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// OrderCompositeObjects 调整同一直接容器内的绘制顺序，不改变页块和其他实例
// 入参: page 页面索引, path 父复合路径, indexes 成员序号, order 为up、down、top或bottom
// 返回: []int 与输入indexes一一对应的调整后选区序号, error 错误信息
func (e *Editor) OrderCompositeObjects(page int, path ObjectPath, indexes []int, order string) ([]int, error) {
	selected, _, err := e.OrderCompositeObjectsMap(page, path, indexes, order)
	return selected, err
}

// OrderCompositeObjectsMap 调整同一直接容器内的绘制顺序，返回与输入对应的选区新序号及同容器受影响成员的双射置换表
// 入参: page 页面索引, path 父复合路径, indexes 成员序号, order 为up、down、top或bottom
// 返回: []int 与输入indexes一一对应的调整后选区序号, map[int]int 同容器发生偏移成员的旧到新序号映射, error 错误信息
func (e *Editor) OrderCompositeObjectsMap(page int, path ObjectPath, indexes []int, order string) ([]int, map[int]int, error) {
	if !slices.Contains([]string{"up", "down", "top", "bottom"}, order) {
		return nil, nil, fmt.Errorf("invalid object order %q", order)
	}
	var result []int
	var remapped map[int]int
	err := e.editCompositeObjects(page, path, indexes, func(_ *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		siblings := nodes[0].siblings()
		selected := make([]bool, len(siblings))
		for j, node := range nodes {
			i := slices.Index(siblings, node)
			if i < 0 || !members[j].Capabilities.Order {
				return fmt.Errorf("ordering requires members in the same container")
			}
			selected[i] = true
		}
		ordered := slices.Clone(siblings)
		orderEditorObjects(ordered, selected, order)
		moved := make(map[*editorCompositeNode]int, len(siblings))
		for i, node := range siblings {
			if node != ordered[i] {
				node.owner.patches = append(node.owner.patches, editorXMLPatch{node.span.start, node.span.end, ordered[i].data})
				if remapped == nil {
					remapped = make(map[int]int, len(siblings))
				}
				remapped[ordered[i].index] = node.index
			}
			moved[ordered[i]] = node.index
		}
		result = make([]int, len(nodes))
		for j, node := range nodes {
			result[j] = moved[node]
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return result, remapped, nil
}

// CompositeObjectCount 获取复合对象直接可绘制成员数量，不执行几何度量
// 入参: page 页面索引, path 父复合路径
// 返回: int 直接成员数量, error 路径或解析错误
func (e *Editor) CompositeObjectCount(page int, path ObjectPath) (int, error) {
	_, _, _, members, cleanup, err := e.compositeScopeContext(context.Background(), page, path)
	if err != nil {
		return 0, err
	}
	defer cleanup()
	return len(members), nil
}

// ReplaceCompositeImage 替换内部图片数据，保留变换、裁剪、蒙版、边框和透明度
// 更换主图资源时清除旧替换图引用，不修改其他共享实例，fit为contain、cover或空
// 入参: page 页面索引, path 父复合路径, index 图片序号, data AddImage支持的图片数据, fit 为contain、cover或空，空值保留原变换和裁剪
// 返回: error 错误信息
func (e *Editor) ReplaceCompositeImage(page int, path ObjectPath, index int, data []byte, fit string) error {
	if fit != "" && fit != "contain" && fit != "cover" {
		return fmt.Errorf("invalid image fit %q", fit)
	}
	var decoded image.Image
	var convertedEncoded []byte
	var convertedFormat string
	var convertedBounds image.Point
	var convertedChecksum [32]byte
	var err error
	if baseimage.IsJXR(data) {
		convertedChecksum = sha256.Sum256(data)
		convertedEncoded, convertedFormat, decoded, convertedBounds, err = encodeJXRForOFD(context.Background(), data, nil)
	} else if baseimage.IsJXL(data) {
		convertedChecksum = sha256.Sum256(data)
		convertedEncoded, convertedFormat, decoded, convertedBounds, err = encodeJXLForOFD(context.Background(), data, nil)
	} else {
		decoded, _, err = baseimage.DecodePixelsContext(context.Background(), data)
	}
	if err != nil {
		return err
	}
	return e.editCompositeObjects(page, path, []int{index}, func(renderer *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		node := nodes[0]
		if node.object.Type != "ImageObject" {
			return fmt.Errorf("composite member is not an image")
		}
		if fit != "" && !members[0].Capabilities.FitImage {
			return fmt.Errorf("composite image fitting is not supported")
		}
		object := copyEditorGraphicObject(node.object)
		if object.ImageObject.ImageMask != "" {
			mask, err := renderer.ImageResource(object.ImageObject.ImageMask)
			if err != nil {
				return err
			}
			if err := validateImageMaskCompat(context.Background(), mask, decoded.Bounds().Size(), e.compatibility.RelaxImageMask); err != nil {
				return err
			}
		}
		var id string
		if len(convertedEncoded) > 0 {
			id, err = e.addImage(context.Background(), convertedEncoded, convertedBounds, convertedFormat, decoded, convertedChecksum, false)
		} else {
			id, err = e.addDecodedImage(data, decoded)
		}
		if err != nil {
			return err
		}
		if !sameResourceID(object.ImageObject.ResourceID, id) {
			object.ImageObject.Substitution = ""
		}
		object.ImageObject.ResourceID = id
		if err := node.update(object); err != nil {
			return err
		}
		if fit != "" {
			return e.applyCompositeImageFit(node, fit)
		}
		return nil
	})
}

// StyleCompositeImageBorders 原子修改复合或模板内图片边框，保留未修改的颜色、线型及原文扩展
// 入参: page 页面索引, path 父路径, indexes 图片成员序号, style 边框增量
// 返回: error 错误信息
func (e *Editor) StyleCompositeImageBorders(page int, path ObjectPath, indexes []int, style ImageBorderStyle) error {
	if err := validateImageBorderStyle(style); err != nil {
		return err
	}
	return e.editCompositeObjects(page, path, indexes, func(_ *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		if style.Color != nil {
			if err := e.editorColor((*FillColor)(style.Color)); err != nil {
				return err
			}
		}
		for i, node := range nodes {
			if node.object.Type != "ImageObject" {
				return fmt.Errorf("composite member %d is not an image", indexes[i])
			}
			if !members[i].Capabilities.Transform {
				return fmt.Errorf("composite member %d cannot accept border style: %w", indexes[i], members[i].Capabilities.editError())
			}
			object := copyEditorGraphicObject(node.object)
			applyImageBorderStyle(object.ImageObject, style)
			if err := node.update(object); err != nil {
				return err
			}
		}
		return nil
	})
}

// SetCompositeImageBorders 原子替换复合或模板内图片边框，nil移除边框
// 入参: page 页面索引, path 父路径, indexes 图片成员序号, border 边框样式
// 返回: error 错误信息
func (e *Editor) SetCompositeImageBorders(page int, path ObjectPath, indexes []int, border *ImageBorder) error {
	return e.editCompositeObjects(page, path, indexes, func(_ *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		if err := e.validateImageBorder(border); err != nil {
			return err
		}
		for i, node := range nodes {
			if node.object.Type != "ImageObject" {
				return fmt.Errorf("composite member %d is not an image", indexes[i])
			}
			if !members[i].Capabilities.Transform {
				return fmt.Errorf("composite member %d cannot accept border: %w", indexes[i], members[i].Capabilities.editError())
			}
			object := copyEditorGraphicObject(node.object)
			object.ImageObject.Border = cloneEditorData(border)
			if err := node.update(object); err != nil {
				return err
			}
		}
		return nil
	})
}

// StyleCompositePatterns 修改复合或模板成员已有图案布局，保留单元内容、资源引用和未知扩展
// 入参: page 页面索引, path 父路径, indexes 成员序号, stroke 是否修改描边, style 图案布局增量
// 返回: error 错误信息
func (e *Editor) StyleCompositePatterns(page int, path ObjectPath, indexes []int, stroke bool, style PatternStyle) error {
	if err := validatePatternStyle(style); err != nil {
		return err
	}
	return e.editCompositeObjects(page, path, indexes, func(_ *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		for i, node := range nodes {
			if !members[i].Capabilities.Transform {
				return fmt.Errorf("composite member %d cannot accept pattern style: %w", indexes[i], members[i].Capabilities.editError())
			}
			object := cloneEditorData(node.object)
			var fill *FillColor
			var inherited *FillColor
			switch object.Type {
			case "TextObject":
				if stroke {
					fill = (*FillColor)(object.TextObject.StrokeColor)
					inherited = (*FillColor)(members[i].Object.TextObject.StrokeColor)
				} else {
					fill = object.TextObject.FillColor
					inherited = members[i].Object.TextObject.FillColor
				}
			case "PathObject":
				if stroke {
					fill = (*FillColor)(object.PathObject.StrokeColor)
					inherited = (*FillColor)(members[i].Object.PathObject.StrokeColor)
				} else {
					fill = object.PathObject.FillColor
					inherited = members[i].Object.PathObject.FillColor
				}
			default:
				return fmt.Errorf("composite member %d does not use a pattern", indexes[i])
			}
			if fill == nil && inherited != nil {
				fill = cloneEditorData(inherited)
				if object.Type == "TextObject" {
					if stroke {
						object.TextObject.StrokeColor = (*StrokeColor)(fill)
					} else {
						object.TextObject.FillColor = fill
					}
				} else {
					if stroke {
						object.PathObject.StrokeColor = (*StrokeColor)(fill)
					} else {
						object.PathObject.FillColor = fill
					}
				}
			}
			if fill == nil || fill.Pattern == nil {
				return fmt.Errorf("composite member %d does not use a pattern", indexes[i])
			}
			applyPatternStyle(fill.Pattern, style)
			if err := node.update(object); err != nil {
				return err
			}
		}
		return nil
	})
}

// CompositeObjectActions 获取复合或模板成员自身的完整动作独立副本，不展开共享复合资源或执行动作
// 入参: page 从0开始的页面索引, path 完整对象路径
// 返回: []Action 原顺序动作，未设置时为nil, error 路径、对象或类型错误
func (e *Editor) CompositeObjectActions(page int, path ObjectPath) ([]Action, error) {
	if len(path.Children) == 0 {
		if path.Template != "" || path.Annotation != "" || path.Signature != "" {
			return nil, fmt.Errorf("composite action lookup requires a member index")
		}
		return e.ObjectActions(page, path.ID)
	}
	parent := ObjectPath{ID: path.ID, Template: path.Template, Annotation: path.Annotation, Children: slices.Clone(path.Children[:len(path.Children)-1])}
	member, err := e.CompositeObject(page, parent, path.Children[len(path.Children)-1])
	if err != nil {
		return nil, err
	}
	actions, err := resourceObjectActions(member.Object)
	if err != nil {
		return nil, err
	}
	return cloneEditorData(actions), nil
}

// SetCompositeObjectLink 修改复合或模板成员的单个点击链接，保留其他事件和点击区域，nil移除链接
// 入参: page 页面索引, path 父路径, indexes 成员序号, link 链接目标，不检查可达性
// 返回: error 错误信息
func (e *Editor) SetCompositeObjectLink(page int, path ObjectPath, indexes []int, link *AnnotationLink) error {
	if link != nil {
		if _, err := annotationLinkXML(*link); err != nil {
			return err
		}
	}
	return e.editCompositeObjects(page, path, indexes, func(_ *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		for i, node := range nodes {
			if !members[i].Capabilities.Transform {
				return fmt.Errorf("composite member %d cannot accept links: %w", indexes[i], members[i].Capabilities.editError())
			}
			object := cloneEditorData(node.object)
			if err := setObjectLinkOnGraphic(&object, fmt.Sprintf("composite member %d", indexes[i]), link); err != nil {
				return err
			}
			if err := node.update(object); err != nil {
				return err
			}
		}
		return nil
	})
}

// SetCompositeObjectActions 原子替换复合或模板成员的动作，空列表移除动作
// 入参: page 页面索引, path 父路径, indexes 成员序号, actions 动作及已注册的资源引用
// 返回: error 错误信息
func (e *Editor) SetCompositeObjectActions(page int, path ObjectPath, indexes []int, actions []Action) error {
	if err := validateActionEvents(actions, "CLICK"); err != nil {
		return err
	}
	return e.editCompositeObjects(page, path, indexes, func(_ *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		for i, node := range nodes {
			if !members[i].Capabilities.Transform {
				return fmt.Errorf("composite member %d cannot accept actions: %w", indexes[i], members[i].Capabilities.editError())
			}
			object := cloneEditorData(node.object)
			if err := setObjectActionsOnGraphic(&object, fmt.Sprintf("composite member %d", indexes[i]), actions); err != nil {
				return err
			}
			if err := node.update(object); err != nil {
				return err
			}
		}
		return nil
	})
}

// ApplyCompositeAppearance 原子更新复合或模板成员的外观、链接、图片边框及图案布局，支持一次撤销
// 入参: page 页面索引, path 父路径, indexes 成员序号, appearance 外观增量
// 返回: error 错误信息
func (e *Editor) ApplyCompositeAppearance(page int, path ObjectPath, indexes []int, appearance ObjectAppearance) error {
	return e.Transaction(func(editor *Editor) error {
		if appearance.SetLink {
			if err := editor.SetCompositeObjectLink(page, path, indexes, appearance.Link); err != nil {
				return err
			}
		}
		if appearance.Border != nil {
			if err := editor.StyleCompositeImageBorders(page, path, indexes, *appearance.Border); err != nil {
				return err
			}
		}
		if appearance.Style != (ObjectStyle{}) {
			if err := editor.StyleCompositeObjects(page, path, indexes, appearance.Style); err != nil {
				return err
			}
		}
		for i, pattern := range []*PatternStyle{appearance.FillPattern, appearance.StrokePattern} {
			if pattern != nil {
				if err := editor.StyleCompositePatterns(page, path, indexes, i == 1, *pattern); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// ReshapeCompositeFrame 沿内部框体图形自身方向拉伸，不修改共享实例
// 入参: page 页面索引, path 父路径, index 成员序号, box ShapeFrame局部目标范围
// 返回: error 错误信息
func (e *Editor) ReshapeCompositeFrame(page int, path ObjectPath, index int, box Box) error {
	return e.editCompositeObjects(page, path, []int{index}, func(_ *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		kind, previous, _ := members[0].ShapeFrame()
		if kind == "" {
			return fmt.Errorf("composite member is not a framed shape")
		}
		if box == previous {
			return nil
		}
		node := nodes[0]
		object := cloneEditorData(node.object)
		if !node.boundaryInCTM {
			object = compositeBoundary(object, node.parent, true)
		}
		path, err := object.PathObject.ReshapeFrame(box)
		if err != nil {
			return err
		}
		object.PathObject = &path
		if !node.boundaryInCTM {
			object = compositeBoundary(object, node.parent, false)
		}
		object.PathObject.Clips = node.object.PathObject.Clips
		return node.update(object)
	})
}

// ReshapeCompositeLine 修改内部直线的页面端点及箭头，保留原始属性和父变换
// 入参: page 页面索引, path 父路径, index 成员序号, kind 直线类型, box 页面端点
// 返回: error 错误信息
func (e *Editor) ReshapeCompositeLine(page int, path ObjectPath, index int, kind ShapeKind, box Box) error {
	if kind != "" && !kind.IsLine() {
		return fmt.Errorf("unsupported line kind %q", kind)
	}
	return e.reshapeCompositeObject(page, path, index, kind, box, true)
}

// ReshapeCompositeObject 调整内部基本路径的页面几何，保留绘制样式、变换与裁剪
// 入参: page 页面索引, path 父路径, index 成员序号, box 页面范围，直线使用有符号端点位移
// 返回: error 错误信息
func (e *Editor) ReshapeCompositeObject(page int, path ObjectPath, index int, box Box) error {
	return e.reshapeCompositeObject(page, path, index, "", box, false)
}

// CopyCompositeStyle 将同类型样式复制到内部选区，保留内容、位置、裁剪及其他实例
// 描边复制页面实际线宽和虚线，文字沿用目标段落和基线，全部成功后提交一次撤销
// 入参: page 页面索引, path 父路径, indexes 成员序号, source Object或CompositeMember.Style取得的样式快照
// 返回: error 错误信息
func (e *Editor) CopyCompositeStyle(page int, path ObjectPath, indexes []int, source GraphicObject) error {
	return e.editCompositeObjects(page, path, indexes, func(renderer *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		if len(nodes) == 0 {
			return nil
		}
		srcScope := e.styleSourceScope(source)
		for i, node := range nodes {
			member := members[i]
			if node.object.Type != source.Type || !member.Capabilities.Transform || source.Type != "ImageObject" && !member.Capabilities.Paint {
				return fmt.Errorf("style requires editable members of the same type")
			}
			dstScope := e.pageScope
			if node.templateID != "" {
				dstScope = compositeNodePageScope(node)
			}
			forceDoc := compositeNodeInUnit(node)
			if path.Annotation != "" {
				dstScope, forceDoc = nil, true
			}
			if err := func() error {
				defer e.bindCompositeNodeScope(renderer, node)()
				prepared, err := e.promoteStyleResources(source, srcScope, dstScope, forceDoc)
				if err != nil {
					return err
				}
				if err := e.validateCopyStyle(prepared); err != nil {
					return err
				}
				prepared, err = e.explicitDefaultPaint(prepared)
				if err != nil {
					return err
				}
				object := cloneEditorData(member.Object)
				switch prepared.Type {
				case "TextObject":
					if err := e.updateCompositeText(node, member, nil, TextStyle{Font: prepared.TextObject.Font, Size: prepared.TextObject.Size}, nil, nil); err != nil {
						return err
					}
					object, err = e.compositeMemberStyle(node)
					if err != nil && editReason(err) != EditUnsupportedColor {
						return err
					}
					if object.Type == "" {
						object = cloneEditorData(node.object)
					}
					style, err := copyEditorPathStyle(object.TextObject.pathStyle(), prepared.TextObject.pathStyle(), editorStrokeScale(prepared.TextObject.CTM)/safeStrokeScale(member.StrokeScale))
					if err != nil {
						return err
					}
					if err := validateEditorStroke(style); err != nil {
						return err
					}
					updated := object.TextObject.withPathStyle(style)
					updated.Weight = prepared.TextObject.Weight
					updated.Italic = prepared.TextObject.Italic
					object.TextObject = &updated
					object.TextObject.DrawParam, err = e.neutralDrawParam()
					if err != nil {
						return err
					}
				case "PathObject":
					pathStyle, err := copyEditorPathStyle(*object.PathObject, *prepared.PathObject, editorStrokeScale(prepared.PathObject.CTM)/safeStrokeScale(member.StrokeScale))
					if err != nil {
						return err
					}
					if err := validateEditorStroke(pathStyle); err != nil {
						return err
					}
					object.PathObject = &pathStyle
					object.PathObject.DrawParam, err = e.neutralDrawParam()
					if err != nil {
						return err
					}
				case "ImageObject":
					object.ImageObject.Alpha = cloneEditorData(prepared.ImageObject.Alpha)
					object.ImageObject.Border = cloneEditorData(prepared.ImageObject.Border)
				}
				return node.update(object)
			}(); err != nil {
				return err
			}
		}
		return nil
	})
}

// copyCompositeNodes 复制成员原文并统一重映射标识，保持副本之间的引用
// 入参: renderer 渲染器, nodes 快照, dx 页面横向位移, dy 页面纵向位移
// 返回: []byte 副本XML, map[string]editorCompositeState 会话信息, error 错误信息
func (e *Editor) copyCompositeNodes(renderer *Renderer, nodes []*editorCompositeNode, dx, dy float64) ([]byte, map[string]editorCompositeState, error) {
	ids := make(map[string]string)
	for _, node := range nodes {
		if err := e.collectCompositeIDs(node.node, ids); err != nil {
			return nil, nil, err
		}
	}
	var data []byte
	states := make(map[string]editorCompositeState)
	for _, node := range nodes {
		copy := *node
		if err := e.transformCompositeMember(renderer, &copy, TranslationMatrix(dx, dy)); err != nil {
			return nil, nil, err
		}
		fragment, err := editorXMLRemapIDs(copy.data, copy.node, ids)
		if err != nil {
			return nil, nil, err
		}
		maps.Copy(states, remapCompositeStates(node.states, ids))
		data = append(data, fragment...)
	}
	return data, states, nil
}

// reshapeCompositeObject 按页面几何修改单个内部路径，可选修改箭头类型
// 入参: page 页面索引, path 父路径, index 成员序号, kind 目标类型，空值保持原类型, box 页面几何, lineOnly 是否仅接受直线
// 返回: error 错误信息
func (e *Editor) reshapeCompositeObject(page int, path ObjectPath, index int, kind ShapeKind, box Box, lineOnly bool) error {
	return e.editCompositeObjects(page, path, []int{index}, func(_ *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		before, geometry := members[0].Shape()
		if before == "" || lineOnly && !before.IsLine() {
			return fmt.Errorf("composite member is not a supported shape")
		}
		if kind == "" {
			kind = before
		}
		if kind == before && geometry == box {
			return nil
		}
		node := nodes[0]
		inverse, _ := node.parent.Invert()
		object := cloneEditorData(node.object)
		if !node.boundaryInCTM {
			object = compositeBoundary(object, node.parent, true)
		}
		var path PathObject
		var err error
		if kind.IsLine() {
			path, err = object.PathObject.ReshapeLine(kind, transformLineBox(box, inverse))
		} else {
			if err := validateCreationBox(box); err != nil {
				return err
			}
			path, err = object.PathObject.Reshape(inverse.TransformBox(box))
		}
		if err != nil {
			return err
		}
		object.PathObject = &path
		if !node.boundaryInCTM {
			object = compositeBoundary(object, node.parent, false)
		}
		object.PathObject.Clips = node.object.PathObject.Clips
		return node.update(object)
	})
}

// collectCompositeIDs 为已校验副本中的标准标识分配新值，拒绝重复标识
// 入参: node 原节点, ids 原标识与新标识
// 返回: error 错误信息
func (e *Editor) collectCompositeIDs(node *editorXML, ids map[string]string) error {
	if id := editorResourceID(node.attr("ID")); id != "" {
		if ids[id] != "" {
			return fmt.Errorf("duplicate object ID %q", id)
		}
		nextID, err := e.nextID()
		if err != nil {
			return err
		}
		ids[id] = nextID
	}
	for _, child := range node.children {
		if err := e.collectCompositeIDs(child, ids); err != nil {
			return err
		}
	}
	return nil
}

// AddCompositeObject 按页面坐标向内部范围末尾添加对象，复用已注册资源
// 入参: page 页面索引, path 父路径, object 基本对象或复合快照
// 返回: int 新成员序号, error 错误信息
func (e *Editor) AddCompositeObject(page int, path ObjectPath, object GraphicObject) (int, error) {
	indexes, err := e.CopyObjectsToComposite(page, path, []GraphicObject{object}, 0, 0)
	if err != nil {
		return 0, err
	}
	return indexes[0], nil
}

// CopyObjectsToComposite 将页面坐标快照复制到内部范围，隔离目标继承样式并分配新标识
// 保真快照保留原文，全部对象成功后提交一次撤销记录
// 入参: page 页面索引, path 父路径, objects 当前文档快照或基本对象, dx 页面横向位移, dy 页面纵向位移
// 返回: []int 新成员序号, error 错误信息
func (e *Editor) CopyObjectsToComposite(page int, path ObjectPath, objects []GraphicObject, dx, dy float64) ([]int, error) {
	metadata, err := e.copiedRichTextMetadata(objects)
	if err != nil {
		return nil, err
	}
	if len(metadata) == 0 {
		return e.copyObjectsToComposite(page, path, objects, dx, dy)
	}
	var indexes []int
	err = e.Transaction(func(e *Editor) error {
		var err error
		indexes, err = e.copyObjectsToComposite(page, path, objects, dx, dy)
		if err != nil {
			return err
		}
		return e.putCompositeRichTextCopies(page, path, indexes, metadata)
	})
	return indexes, err
}

// copyObjectsToComposite 插入对象原文，由调用方同步富文本语义
// 入参: page 页面索引, path 父路径, objects 对象快照, dx 横向位移, dy 纵向位移
// 返回: []int 成员序号, error 校验或提交错误
func (e *Editor) copyObjectsToComposite(page int, path ObjectPath, objects []GraphicObject, dx, dy float64) ([]int, error) {
	if !finite(dx) || !finite(dy) {
		return nil, fmt.Errorf("copy requires finite offsets")
	}
	var result []int
	err := e.editCompositeScope(page, path, func(renderer *Renderer, root *editorCompositeNode, members []*editorCompositeNode) error {
		if len(objects) == 0 {
			return nil
		}
		owner := root.loadedScope(path.Children)
		if owner.ref != nil {
			owner = owner.ref
		}
		var boundary, ctm string
		if owner.object.CompositeObject != nil {
			boundary, ctm = owner.object.CompositeObject.Boundary, owner.object.CompositeObject.CTM
		}
		box, _ := ParseBox(boundary)
		parent := owner.parent.Multiply(TranslationMatrix(box.X, box.Y)).Multiply(NewMatrix(ctm))
		inverse, ok := parent.Invert()
		if !ok {
			return fmt.Errorf("composite insertion requires an invertible transform")
		}
		next := len(members)
		var targetLayer *editorXML
		if owner.object.Type == "Page" {
			if container := owner.node.child("Content"); container != nil {
				bestOrder := -1
				for _, child := range container.children {
					if child.matchesOFD("Layer") {
						order := layerOrder(child.attr("Type"))
						if order >= bestOrder {
							bestOrder = order
							targetLayer = child
						}
					}
				}
			}
		} else if container := owner.node.child("Content"); container != nil {
			next = 0
			for _, member := range members {
				if member.owner != owner || member.span.start < container.close {
					next++
				}
			}
		}
		dstScope := e.pageLocalScope(page)
		if path.Template != "" && renderer != nil {
			dstScope = renderer.pageResources
		}
		var content []byte
		validation := &editorValidation{Editor: e}
		for _, source := range objects {
			var srcScope []*parsedRes
			restoreOrigin := func() {}
			if srcOrigin := e.snapshotOrigin(source); srcOrigin != nil && srcOrigin.page != nil && srcOrigin.page.original != nil {
				srcScope = srcOrigin.page.original.pageResources
				restoreOrigin = e.bindPageResources(srcOrigin.page.original)
			} else if e.source != nil && source.Type == "ImageObject" && source.ImageObject != nil && source.ImageObject.ResourceID != "" {
				if !e.hasScopedImage(dstScope, source.ImageObject.ResourceID) {
					mapped, promErr := e.ensureSharedImageResource(context.Background(), source.ImageObject.ResourceID)
					if promErr != nil {
						return promErr
					}
					imgCopy := *source.ImageObject
					imgCopy.ResourceID = mapped
					source.ImageObject = &imgCopy
				}
			}
			id, err := e.nextID()
			if err != nil {
				restoreOrigin()
				return err
			}
			object, err := validation.prepareCopiedObject(id, source)
			restoreOrigin()
			if err != nil {
				return err
			}
			maximum := e.maxID
			object, origin, err := e.copyObjectOrigin(source, object, &maximum)
			if err != nil {
				return err
			}
			e.maxID = maximum
			srcLayerStyle := e.copiedLayerStyle(source)
			object, origin, err = e.remapCopiedObject(object, origin, srcScope, dstScope, page)
			if err != nil {
				return err
			}
			targetLayerStyle, err := e.copiedTargetLayerStyle(srcLayerStyle, srcScope, dstScope)
			if err != nil {
				return err
			}
			var data []byte
			if origin != nil {
				data, err = editorXMLObject(origin.data, origin.node, origin.object, object)
				if err == nil {
					data, err = editorXMLStandalone(data, origin.node)
				}
			} else {
				data, err = editorObjectXML(object)
			}
			if err != nil {
				return err
			}
			node, err := newEditorCompositeNode(data)
			if err != nil {
				return err
			}
			if node.object.Type == "PathObject" {
				restoreSrc := e.bindParsedScope(srcScope)
				node.defaults = renderer.drawParamDefaults(srcLayerStyle, nil)
				style, styleErr := e.resolveEditorStyle(node.object, targetLayerStyle)
				var fillErr, strokeErr error
				if style.Type == "PathObject" && style.PathObject != nil {
					_, fillErr = e.Color(style.PathObject.FillColor)
					_, strokeErr = e.Color((*FillColor)(style.PathObject.StrokeColor))
				}
				restoreSrc()
				if styleErr != nil && editReason(styleErr) == EditUnsupportedColor || fillErr != nil || strokeErr != nil {
					node, err = e.wrapCompositePath(renderer, node)
					if err != nil {
						return err
					}
				}
			}
			node.parent, node.boundaryInCTM = IdentityMatrix(), true
			if object.Type == "CompositeObject" {
				node.setStates(object.CompositeObject.states)
			}
			node.drawParams = []string{targetLayerStyle}
			if object.Type == "CompositeObject" {
				if err := node.convertCoordinates(IdentityMatrix(), true); err != nil {
					return err
				}
			}
			if err := e.isolateCompositeStyle(node); err != nil {
				return err
			}
			if err := e.transformCompositeMember(renderer, node, inverse.Multiply(TranslationMatrix(dx, dy))); err != nil {
				return err
			}
			if !owner.boundaryInCTM {
				if err := node.convertCoordinates(parent, false); err != nil {
					return err
				}
			}
			state := object.compositeState()
			if object.Type == "TextObject" && object.TextObject.layout != nil && !textLayoutPtrEqual(state.layout, object.TextObject.layout) {
				y, _ := strconv.ParseFloat(object.TextObject.TextCode[0].Y, 64)
				state.layout, state.origin = object.TextObject.layout, [2]float64{0, y}
			}
			node.setState(state)
			for id, state := range node.states {
				owner.states[id] = state
			}
			content = append(content, node.data...)
			result = append(result, next+len(result))
		}
		if owner.object.Type == "Page" {
			if targetLayer != nil {
				if targetLayer.open == targetLayer.end {
					owner.patches = append(owner.patches, editorXMLContent(owner.data, targetLayer, content))
				} else {
					owner.patches = append(owner.patches, editorXMLPatch{targetLayer.close, targetLayer.close, content})
				}
			} else {
				layerID, err := e.nextID()
				if err != nil {
					return err
				}
				layerFrag, err := owner.node.containerXML("Layer", ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: layerID}}, content)
				if err != nil {
					return err
				}
				if container := owner.node.child("Content"); container != nil {
					if container.open == container.end {
						owner.patches = append(owner.patches, editorXMLContent(owner.data, container, layerFrag))
					} else {
						owner.patches = append(owner.patches, editorXMLPatch{container.close, container.close, layerFrag})
					}
				} else {
					contentFrag, err := owner.node.containerXML("Content", nil, layerFrag)
					if err != nil {
						return err
					}
					if owner.node.open == owner.node.end {
						owner.patches = append(owner.patches, editorXMLContent(owner.data, owner.node, contentFrag))
					} else {
						pos := owner.node.close
						if actions := owner.node.child("Actions"); actions != nil {
							pos = actions.start
						}
						owner.patches = append(owner.patches, editorXMLPatch{pos, pos, contentFrag})
					}
				}
			}
		} else if container := owner.node.child("Content"); container != nil {
			if container.open == container.end {
				owner.patches = append(owner.patches, editorXMLContent(owner.data, container, content))
			} else {
				owner.patches = append(owner.patches, editorXMLPatch{container.close, container.close, content})
			}
		} else if owner.node.name.Local == "Appearance" {
			if owner.node.open == owner.node.end {
				owner.patches = append(owner.patches, editorXMLContent(owner.data, owner.node, content))
			} else {
				owner.patches = append(owner.patches, editorXMLPatch{owner.node.close, owner.node.close, content})
			}
		} else {
			content, err := editorXMLContainer("Content", nil, content)
			if err != nil {
				return err
			}
			content = bytes.TrimPrefix(content, []byte(xml.Header))
			if owner.node.open == owner.node.end {
				owner.patches = append(owner.patches, editorXMLContent(owner.data, owner.node, content))
			} else {
				owner.patches = append(owner.patches, editorXMLPatch{owner.node.close, owner.node.close, content})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// wrapCompositePath 通过标准矢量实例变换复杂路径，保持渐变坐标与原始颜色节点
// 入参: renderer 资源度量器, node 复杂路径
// 返回: *editorCompositeNode 包装节点, error 错误信息
func (e *Editor) wrapCompositePath(renderer *Renderer, node *editorCompositeNode) (*editorCompositeNode, error) {
	return e.vectorInstance(renderer, []*editorCompositeNode{node})
}

// isolateCompositeStyle 固定对象的绘制参数，避免目标容器改变颜色、虚线和端点样式
// 入参: node 页面坐标中的对象节点
// 返回: error 错误信息
func (e *Editor) isolateCompositeStyle(node *editorCompositeNode) error {
	if err := e.isolateCompositeDefaultPaint(node); err != nil {
		return err
	}
	switch node.object.Type {
	case "PathObject", "CompositeObject", "CompositeGraphicUnit":
		id, err := e.neutralDrawParam()
		if err != nil {
			return err
		}
		for _, source := range node.drawParams {
			id, err = e.copyDrawParam(source, id, make(map[string]bool))
			if err != nil {
				return err
			}
		}
		var parameter string
		switch node.object.Type {
		case "PathObject":
			parameter = node.object.PathObject.DrawParam
		case "CompositeObject":
			parameter = node.object.CompositeObject.DrawParam
		case "CompositeGraphicUnit":
			parameter = node.node.attr("DrawParam")
		}
		id, err = e.copyDrawParam(parameter, id, make(map[string]bool))
		if err != nil {
			return err
		}
		switch node.object.Type {
		case "PathObject":
			object := copyEditorGraphicObject(node.object)
			object.PathObject.DrawParam = id
			return node.update(object)
		case "CompositeObject":
			object := copyEditorGraphicObject(node.object)
			object.CompositeObject.DrawParam = id
			return node.update(object)
		case "CompositeGraphicUnit":
			patch, err := editorXMLAttributePatch(node.data, node.node, "DrawParam", id)
			if err != nil {
				return err
			}
			data := editorPatchXML(node.data, []editorXMLPatch{patch})
			if bytes.Equal(data, node.data) {
				return nil
			}
			next, err := newEditorCompositeNode(data)
			if err != nil {
				return err
			}
			node.data, node.node, node.object, node.unit, node.changed = data, next.node, next.object, next.unit, true
			return nil
		}
	}
	object, err := e.resolveEditorStyleDefaults(node.object, &DrawParam{})
	if err != nil && editReason(err) != EditUnsupportedColor {
		return err
	}
	if object.Type == "" {
		object = cloneEditorData(node.object)
	}
	if object.Type == "TextObject" {
		id, err := e.neutralDrawParam()
		if err != nil {
			return err
		}
		object.TextObject.DrawParam = id
	}
	return node.update(object)
}

// isolateCompositeDefaultPaint 固定基准参数会覆盖的默认透明色，按继承环境复用资源副本
// 入参: node 待复制的独立节点
// 返回: error 参数、资源或XML错误
func (e *Editor) isolateCompositeDefaultPaint(node *editorCompositeNode) error {
	type resourceKey struct {
		id           string
		fill, stroke bool
	}
	cache := make(map[resourceKey]string)
	visiting := make(map[string]bool)
	var transparent *FillColor
	var isolate func(*editorCompositeNode, DrawParam) error
	isolate = func(current *editorCompositeNode, base DrawParam) error {
		parameter, err := e.editorDrawParamOptional(current.node.attr("DrawParam"), make(map[string]bool))
		if err != nil {
			return err
		}
		base = *mergeDrawParam(base, parameter)
		if base.FillColor != nil && base.StrokeColor != nil {
			return nil
		}
		object := current.object
		path := object.Type == "PathObject" && object.PathObject.FillColor == nil && base.FillColor == nil
		text := object.Type == "TextObject" && object.TextObject.StrokeColor == nil && base.StrokeColor == nil
		if path || text {
			if transparent == nil {
				transparent, err = e.RGBColor(color.NRGBA{})
				if err != nil {
					return err
				}
			}
			updated := copyEditorGraphicObject(object)
			if path {
				updated.PathObject.FillColor = transparent
			} else {
				updated.TextObject.StrokeColor = (*StrokeColor)(transparent)
			}
			return current.update(updated)
		}
		if object.Type != "CompositeObject" && object.Type != "CompositeGraphicUnit" {
			return nil
		}
		id := ""
		if object.Type == "CompositeObject" {
			id = object.CompositeObject.ResourceID
		}
		replacement := id
		if id != "" {
			key := resourceKey{editorResourceID(id), base.FillColor != nil, base.StrokeColor != nil}
			if key.id == "" {
				key.id = id
			}
			if visiting[key.id] {
				return fmt.Errorf("cyclic composite resource %q", id)
			}
			var ok bool
			replacement, ok = cache[key]
			if !ok {
				resource, err := e.compositeDefinition(id)
				if err != nil {
					return err
				}
				visiting[key.id] = true
				err = isolate(resource, base)
				delete(visiting, key.id)
				if err != nil {
					return err
				}
				replacement = id
				if resource.changed {
					for _, entry := range e.resources {
						if sameResourceID(entry.composite, id) {
							resource.setStates(entry.states)
							break
						}
					}
					replacement, err = e.addCompositeResource(resource.data, resource.states)
					if err != nil {
						return err
					}
					node.remaps = append(node.remaps, e.resources[len(e.resources)-1].objectIDs)
				}
				cache[key] = replacement
			}
		}
		var patches []editorXMLPatch
		var visit func(*editorXML) error
		visit = func(parent *editorXML) error {
			for _, child := range parent.children {
				if classifyOFDNamespace(child.name.Space) == ofdXMLUnknown {
					continue
				}
				switch child.name.Local {
				case "Content", "PageBlock":
					if err := visit(child); err != nil {
						return err
					}
				case "TextObject", "PathObject", "CompositeObject", "CompositeGraphicUnit":
					if child.name.Local == "TextObject" && (base.StrokeColor != nil || child.child("StrokeColor") != nil) || child.name.Local == "PathObject" && (base.FillColor != nil || child.child("FillColor") != nil) {
						continue
					}
					data, err := editorXMLStandalone(current.data[child.start:child.end], child)
					if err != nil {
						return err
					}
					member, err := newEditorCompositeNode(data)
					if err != nil {
						return err
					}
					if err := isolate(member, base); err != nil {
						return err
					}
					if member.changed {
						patches = append(patches, editorXMLPatch{child.start, child.end, member.data})
					}
				}
			}
			return nil
		}
		if err := visit(current.node); err != nil {
			return err
		}
		if len(patches) != 0 {
			next, err := newEditorCompositeNode(editorPatchXML(current.data, patches))
			if err != nil {
				return err
			}
			current.data, current.node, current.object, current.unit, current.changed = next.data, next.node, next.object, next.unit, true
		}
		if replacement != id {
			updated := copyEditorGraphicObject(current.object)
			updated.CompositeObject.ResourceID = replacement
			return current.update(updated)
		}
		return nil
	}
	var base DrawParam
	for _, id := range node.drawParams {
		parameter, err := e.editorDrawParamOptional(id, make(map[string]bool))
		if err != nil {
			return err
		}
		base = *mergeDrawParam(base, parameter)
	}
	return isolate(node, base)
}

// neutralDrawParam 注册隔离继承用的基准参数，默认透明色由对象显式保留
// 返回: string 绘制参数标识, error 错误信息
func (e *Editor) neutralDrawParam() (string, error) {
	fill, err := e.RGBColor(color.NRGBA{A: 255})
	if err != nil {
		return "", err
	}
	zero := 0.0
	return e.addEditorDrawParam(DrawParam{LineWidth: defaultPathLineWidth, Cap: "Butt", Join: "Miter", MiterLimit: defaultMiterLimit, DashOffset: &zero, DashPatternSet: true, FillColor: fill, StrokeColor: (*StrokeColor)(fill)})
}

// addEditorDrawParam 注册已校验的绘制参数，相同定义复用资源
// 入参: draw 绘制参数
// 返回: string 资源标识, error 错误信息
func (e *Editor) addEditorDrawParam(draw DrawParam) (string, error) {
	ctx := context.Background()
	if e.output != nil && e.output.ctx != nil {
		ctx = e.output.ctx
	}
	return e.addEditorDrawParamContext(ctx, draw)
}

// addEditorDrawParamContext 注册已校验的参数，编码及引用收集期间响应取消
// 入参: ctx 取消上下文, draw 绘制参数
// 返回: string 资源标识, error 编码、扫描或取消错误
func (e *Editor) addEditorDrawParamContext(ctx context.Context, draw DrawParam) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	draw.ID = ""
	for _, resource := range e.resources {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if resource.draw != nil {
			previous := *resource.draw
			previous.ID = ""
			if drawParamEqual(previous, draw) {
				return resource.draw.ID, nil
			}
		}
	}
	if err := e.prepareSourceIDsContext(ctx); err != nil {
		return "", err
	}
	drawID, err := e.nextID()
	if err != nil {
		return "", err
	}
	draw.ID = drawID
	data, err := encodeOFDXMLContext(ctx, func(x *ofdXML) {
		x.root("Res", ofdAttrs{{Name: xml.Name{Local: "BaseLoc"}, Value: "."}})
		x.start("DrawParams", nil)
		attrs := ofdAttrs{}
		for _, pair := range [][2]string{{"ID", draw.ID}, {"Relative", draw.Relative}, {"Cap", draw.Cap}, {"Join", draw.Join}} {
			attrs.add(pair[0], pair[1])
		}
		attrs.number("LineWidth", draw.LineWidth)
		if draw.LineWidthSet && draw.LineWidth == 0 {
			attrs.add("LineWidth", "0")
		}
		attrs.number("MiterLimit", draw.MiterLimit)
		if draw.MiterLimitSet && draw.MiterLimit == 0 {
			attrs.add("MiterLimit", "0")
		}
		if draw.DashPattern != "" || draw.DashPatternSet && draw.Relative != "" {
			attrs = append(attrs, xml.Attr{Name: xml.Name{Local: "DashPattern"}, Value: draw.DashPattern})
		}
		if draw.DashOffset != nil {
			attrs.add("DashOffset", ofdNumber(*draw.DashOffset))
		}
		x.start("DrawParam", attrs)
		x.color("FillColor", draw.FillColor)
		x.color("StrokeColor", (*FillColor)(draw.StrokeColor))
		x.end("DrawParam")
		x.end("DrawParams")
		x.end("Res")
	})
	if err != nil {
		return "", err
	}
	refs, err := editorResourceReferencesContext(ctx, data)
	if err != nil {
		return "", err
	}
	resource := editorResource{name: e.packageName("Res/DrawParams/DrawParam_" + draw.ID + ".xml"), data: data, draw: &draw, references: refs}
	e.resources = append(e.resources, resource)
	return draw.ID, nil
}

// CropCompositeImage 将内部图片与页面矩形取交集，保留原裁剪、蒙版、变换和边框
// 只收窄可见区域，撤销恢复上次裁剪，不重采样图片
// 入参: page 页面索引, path 父复合路径, index 图片序号, box 页面毫米范围
// 返回: error 错误信息
func (e *Editor) CropCompositeImage(page int, path ObjectPath, index int, box Box) error {
	if err := validateCreationBox(box); err != nil {
		return err
	}
	return e.editCompositeObjects(page, path, []int{index}, func(_ *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		node, member := nodes[0], members[0]
		if !member.Capabilities.CropImage {
			return fmt.Errorf("composite image cannot be cropped")
		}
		before := member.Bounds
		if box.X <= before.X && box.Y <= before.Y && box.X+box.W >= before.X+before.W && box.Y+box.H >= before.Y+before.H {
			return nil
		}
		if box.X+box.W <= before.X || box.Y+box.H <= before.Y || box.X >= before.X+before.W || box.Y >= before.Y+before.H {
			return fmt.Errorf("crop does not intersect the image")
		}
		clips := node.object.ImageObject.Clips
		inverse, _ := node.matrix(clips.usesObjectMatrix()).Invert()
		shape, err := NewShape(ShapeRectangle, box)
		if err != nil {
			return err
		}
		fill, stroke := true, false
		shape.Fill, shape.Stroke = &fill, &stroke
		return appendCompositeClip(node, shape, inverse, true)
	})
}

// ResetCompositeImageCrop 移除内部图片的会话裁剪与既有裁剪并还原完整原图边界，保留蒙版和其他属性
// 入参: page 页面索引, path 父路径, index 图片序号
// 返回: error 错误信息
func (e *Editor) ResetCompositeImageCrop(page int, path ObjectPath, index int) error {
	return e.editCompositeObjects(page, path, []int{index}, func(_ *Renderer, nodes []*editorCompositeNode, _ []CompositeMember) error {
		return resetCompositeImageCrop(nodes[0])
	})
}

// ResetImageCrop 还原页面图片的会话裁剪与既有裁剪并恢复完整原图边界，保留蒙版和其他属性
// 入参: page 页面索引, id 图片标识
// 返回: error 错误信息
func (e *Editor) ResetImageCrop(page int, id string) error {
	object, err := e.Object(page, id)
	if err != nil {
		return err
	}
	if object.Type != "ImageObject" {
		return fmt.Errorf("object %q is not an image", id)
	}
	hasCrop := object.state != nil && object.state.crop != nil || object.ImageObject.Clips != nil && len(object.ImageObject.Clips.Clip) > 0
	if !hasCrop {
		if full, imgErr := object.ImageObject.ImageBounds(); imgErr == nil {
			if b, bErr := ParseBox(object.ImageObject.Boundary); bErr == nil {
				eps := math.Max(1e-6, math.Max(full.W, full.H)*1e-6)
				hasCrop = full.X < b.X-eps || full.Y < b.Y-eps || full.X+full.W > b.X+b.W+eps || full.Y+full.H > b.Y+b.H+eps
			}
		}
	}
	if !hasCrop {
		return nil
	}
	origin := e.snapshotOrigin(object)
	var data []byte
	if origin == nil {
		data, err = editorObjectXML(object)
	} else {
		data, err = editorXMLObject(origin.data, origin.node, origin.object, object)
		if err == nil {
			data, err = editorXMLStandalone(data, origin.node)
		}
	}
	if err != nil {
		return err
	}
	node, err := newEditorCompositeNode(data)
	if err != nil {
		return err
	}
	node.parent, node.boundaryInCTM = IdentityMatrix(), true
	node.setState(object.compositeState())
	if err := resetCompositeImageCrop(node); err != nil {
		return err
	}
	node.object.setCompositeState(node.states[id])
	if origin == nil {
		return e.UpdateObject(page, id, node.object)
	}
	node.node.parent = origin.node.parent
	next := &editorObjectOrigin{page: origin.page, data: node.data, node: node.node, object: node.object}
	return e.updateObjectOrigins(page, []GraphicObject{node.object}, true, map[string]*editorObjectOrigin{id: next})
}

// FitCompositeImage 按原像素比例适应或填充内部图片框，保留轴方向、原始裁剪和蒙版
// 入参: page 页面索引, path 父路径, index 图片序号, mode 为contain或cover
// 返回: error 错误信息
func (e *Editor) FitCompositeImage(page int, path ObjectPath, index int, mode string) error {
	return e.editCompositeObjects(page, path, []int{index}, func(_ *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		node := nodes[0]
		if !members[0].Capabilities.FitImage {
			return fmt.Errorf("composite image fitting is not supported")
		}
		return e.applyCompositeImageFit(node, mode)
	})
}

// applyCompositeImageFit 对内部图片节点执行contain或cover像素比例适配并同步会话裁剪状态
// 入参: node 图片节点, mode 为contain或cover
// 返回: error 适配或裁剪错误
func (e *Editor) applyCompositeImageFit(node *editorCompositeNode, mode string) error {
	before, changed := node.data, node.changed
	id := editorObjectID(node.object)
	state := node.states[id]
	defer func() {
		if bytes.Equal(before, node.data) && compositeStateEqual(state, node.states[id]) {
			node.changed = changed
		}
	}()
	if err := clearCompositeSessionCrop(node); err != nil {
		return err
	}
	object := cloneEditorData(node.object)
	if err := e.fitImage(object.ImageObject, mode); err != nil {
		return err
	}
	object.ImageObject.Clips = node.object.ImageObject.Clips
	if err := node.update(object); err != nil {
		return err
	}
	if mode == "contain" {
		return nil
	}
	box, _ := ParseBox(object.ImageObject.Boundary)
	shape, err := NewShape(ShapeRectangle, Box{W: box.W, H: box.H})
	if err != nil {
		return err
	}
	fill, stroke := true, false
	shape.Fill, shape.Stroke = &fill, &stroke
	frame := node.parent.Multiply(TranslationMatrix(box.X, box.Y))
	if !node.boundaryInCTM {
		frame = TranslationMatrix(box.X, box.Y).Multiply(node.parent)
	}
	clips := object.ImageObject.Clips
	inverse, ok := node.matrix(clips.usesObjectMatrix()).Invert()
	if !ok {
		return fmt.Errorf("fitted image transform is not invertible")
	}
	return appendCompositeClip(node, shape, inverse.Multiply(frame), true)
}

// UpdateCompositeText 修改内部文字，原文保留定位，已知段落按排版选项重排
// 空样式保留原字体、字号和颜色，显式改变字号时重新排版并保留首行基线
// 方向和字形映射沿用RewriteText的定位校验，不改变原文中未修改的属性
// 入参: page 页面索引, path 父复合路径, index 成员序号, value 文字, style 文字样式增量
// 返回: error 错误信息
func (e *Editor) UpdateCompositeText(page int, path ObjectPath, index int, value string, style TextStyle) error {
	return e.changeCompositeText(page, path, []int{index}, &value, style, nil, nil)
}

// StyleCompositeText 批量修改内部文字字体、字号或颜色，已知段落重排，原文保留定位
// 更换字体时同步字形索引，无法逐字映射时需显式重排，缺字使整批操作失败
// 入参: page 页面索引, path 父复合路径, indexes 成员序号, style 文字样式增量
// 返回: error 错误信息
func (e *Editor) StyleCompositeText(page int, path ObjectPath, indexes []int, style TextStyle) error {
	return e.changeCompositeText(page, path, indexes, nil, style, nil, nil)
}

// LayoutCompositeText 显式重排内部普通文字，保留原始基线、变换、裁剪和绘制属性
// 段落选项随标准TextCode定位保存，撤销重做及重新打开时恢复
// 入参: page 页面索引, path 父路径, index 成员序号, value 原文, options 段落选项
// 返回: error 错误信息
func (e *Editor) LayoutCompositeText(page int, path ObjectPath, index int, value string, options TextLayout) error {
	return e.changeCompositeText(page, path, []int{index}, &value, TextStyle{}, &options, nil)
}

// ResizeCompositeTextFrame 调整内部文字框本地宽度并按指定段落选项重排
// 入参: page 页面索引, path 父路径, index 成员序号, offset 左侧偏移, width 宽度, options 段落选项
// 返回: error 错误信息
func (e *Editor) ResizeCompositeTextFrame(page int, path ObjectPath, index int, offset, width float64, options TextLayout) error {
	return e.changeCompositeText(page, path, []int{index}, nil, TextStyle{}, &options, &Box{X: offset, W: width})
}

// changeCompositeText 生成独立文字副本，全部校验通过后合并原文
// 入参: page 页面索引, path 父复合路径, indexes 成员序号, value 新内容，nil保留定位, style 样式增量, options 显式段落选项, frame 可选文字框调整
// 返回: error 错误信息
func (e *Editor) changeCompositeText(page int, path ObjectPath, indexes []int, value *string, style TextStyle, options *TextLayout, frame *Box) error {
	return e.editCompositeObjects(page, path, indexes, func(renderer *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		for i, node := range nodes {
			restoreNode := e.bindCompositeNodeScope(renderer, node)
			err := e.updateCompositeText(node, members[i], value, style, options, frame)
			restoreNode()
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// updateCompositeText 按有效样式更新单个内部文字节点并保留段落基线
// 入参: node 原文节点, member 有效快照, value 新内容, style 样式增量, options 段落选项, frame 文字框调整
// 返回: error 错误信息
func (e *Editor) updateCompositeText(node *editorCompositeNode, member CompositeMember, value *string, style TextStyle, options *TextLayout, frame *Box) error {
	if node.object.Type != "TextObject" {
		return fmt.Errorf("composite text style is not supported")
	}
	rewriteOnly := !style.Reflow && value != nil && options == nil && frame == nil && style.Color == "" && (style.Font == "" || style.Font == member.Object.TextObject.Font) && (style.Size == 0 || style.Size == member.Object.TextObject.Size)
	if !member.Capabilities.ReplaceFont && !(rewriteOnly && member.Capabilities.RewriteText) {
		return fmt.Errorf("composite text style is not supported")
	}
	object := cloneEditorData(node.object)
	text := cloneEditorData(member.Object.TextObject)
	state := node.states[editorObjectID(node.object)]
	if state.layout == nil && text.layout != nil {
		x, _, err := e.richPlainOffset(*text)
		if err != nil {
			return err
		}
		y, _ := strconv.ParseFloat(text.TextCode[0].Y, 64)
		state.layout, state.origin = text.layout, [2]float64{x, y}
	}
	content, layout := text.TextLayout()
	if style.Reflow && options == nil {
		if state.layout != nil {
			reflowLayout := layout
			options = &reflowLayout
		} else {
			options = &TextLayout{AutoBidi: true}
		}
	}
	original := content
	if style.Font != "" {
		if state.layout == nil && options == nil && (style.Size == 0 || style.Size == text.Size) {
			replacement := content
			if value != nil {
				replacement = *value
			}
			if err := e.RewriteTextWithFont(text, replacement, style.Font); err != nil {
				return err
			}
		} else {
			text.Font = style.Font
		}
	}
	if value != nil {
		content = *value
	}
	if options != nil {
		layout = *options
	}
	if frame != nil {
		if !node.boundaryInCTM {
			text = compositeBoundary(GraphicObject{Type: "TextObject", TextObject: text}, node.parent, true).TextObject
		}
		resized, err := text.ResizeTextFrame(frame.X, frame.W)
		if err != nil {
			return err
		}
		text = &resized
		if !node.boundaryInCTM {
			text = compositeBoundary(GraphicObject{Type: "TextObject", TextObject: text}, node.parent, false).TextObject
		}
		object.TextObject.Boundary, object.TextObject.CTM = text.Boundary, text.CTM
	}
	if options == nil && frame == nil && state.layout == nil && (style.Size == 0 || style.Size == text.Size) && content != original {
		if err := e.RewriteText(text, content); err != nil {
			return err
		}
		object.TextObject.TextCode = text.TextCode
		object.TextObject.CGTransform = text.CGTransform
	} else if options != nil || content != original || style.Size != 0 && style.Size != text.Size || state.layout != nil && style.Font != "" && style.Font != object.TextObject.Font {
		if style.Size != 0 {
			text.Size = style.Size
		}
		if state.layout == nil {
			before := *member.Object.TextObject
			if len(before.TextCode) == 0 {
				return fmt.Errorf("text codes are empty")
			}
			resolved := textCodeOrigins(before.TextCode, 0)
			origin, err := creationNumbers(resolved[0].X+" "+resolved[0].Y, 2)
			if err != nil {
				return err
			}
			netX := origin[0]
			if layout.Align == "center" || layout.Align == "right" || layout.Align == "justify" || layout.Align == "distributed" {
				netX = 0
			} else {
				probe := cloneEditorData(before)
				if style.Font != "" && probe.Font != style.Font {
					if _, fontErr := e.editorFont(probe.Font); fontErr != nil {
						probe.Font = style.Font
					}
				}
				if err := e.LayoutText(&probe, original, layout); err == nil && len(probe.TextCode) > 0 {
					if baseX, parseErr := strconv.ParseFloat(probe.TextCode[0].X, 64); parseErr == nil && finite(baseX) && baseX != 0 {
						if baseX > 0 {
							netX = math.Max(0, origin[0]-baseX)
						} else if origin[0] == 0 {
							netX = 0
						} else {
							netX = origin[0] - baseX
						}
					}
				}
			}
			state.origin = [2]float64{netX, origin[1]}
		} else if options != nil && (layout.Align == "center" || layout.Align == "right" || layout.Align == "justify" || layout.Align == "distributed") {
			state.origin[0] = 0
		}
		if err := e.layoutCompositeText(text, content, layout, state.origin); err != nil {
			return err
		}
		object.TextObject.Size, object.TextObject.TextCode = text.Size, text.TextCode
		object.TextObject.CGTransform = text.CGTransform
		if frame != nil {
			text.layout.autoWidth = false
		}
		state.layout = text.layout
	}
	if style.Font != "" && style.Font != object.TextObject.Font {
		if err := e.prepareText(text); err != nil {
			return err
		}
		object.TextObject.Font = style.Font
		object.TextObject.CGTransform = text.CGTransform
	}
	if style.Color != "" {
		if err := creationColor(&FillColor{Value: style.Color}); err != nil {
			return err
		}
		var r, g, b float64
		fmt.Sscan(style.Color, &r, &g, &b)
		fill, err := e.RGBColor(color.NRGBA{R: uint8(r), G: uint8(g), B: uint8(b), A: 255})
		if err != nil {
			return err
		}
		object.TextObject.FillColor = editorStyleColor(fill, member.Object.TextObject.FillColor)
	}
	object.TextObject.layout = state.layout
	if err := node.update(object); err != nil {
		return err
	}
	node.setState(state)
	return nil
}

// layoutCompositeText 重排普通文字并保持原首行基线起点
// 入参: text 有效文字样式, value 新内容, options 段落选项, origin 原始基线起点
// 返回: error 错误信息
func (e *Editor) layoutCompositeText(text *TextObject, value string, options TextLayout, origin [2]float64) error {
	if err := e.LayoutText(text, value, options); err != nil {
		return err
	}
	baseline, _ := strconv.ParseFloat(text.TextCode[0].Y, 64)
	for i := range text.TextCode {
		code := &text.TextCode[i]
		cx, _ := strconv.ParseFloat(code.X, 64)
		cy, _ := strconv.ParseFloat(code.Y, 64)
		code.X, code.Y = ofdNumber(cx+origin[0]), ofdNumber(cy+origin[1]-baseline)
	}
	return e.prepareText(text)
}

// Shape 获取内部基本路径的页面几何，框体图形要求轴对齐，其他成员返回空类型
// 返回: ShapeKind 图形类型, Box 几何范围，直线使用起点及有符号端点位移
func (m CompositeMember) Shape() (ShapeKind, Box) {
	if m.Object.Type != "PathObject" || !m.Capabilities.Transform {
		return "", Box{}
	}
	kind, box := m.Object.PathObject.Shape()
	if kind == "" {
		return "", Box{}
	}
	parent, ok := m.shapeParent()
	if !ok {
		return "", Box{}
	}
	if kind.IsLine() {
		return kind, transformLineBox(box, parent)
	}
	if !matrixAxisAligned(parent) {
		return "", Box{}
	}
	return kind, parent.TransformBox(box)
}

// ShapeFrame 获取内部框体图形的局部范围及页面变换
// 返回: ShapeKind 图形类型, Box 局部范围, Matrix 页面变换
func (m CompositeMember) ShapeFrame() (ShapeKind, Box, Matrix) {
	if m.Object.Type != "PathObject" || !m.Capabilities.Transform {
		return "", Box{}, Matrix{}
	}
	kind, box, _ := m.Object.PathObject.ShapeFrame()
	if !kind.IsFramed() {
		return "", Box{}, Matrix{}
	}
	if _, ok := m.Matrix.Invert(); !ok {
		return "", Box{}, Matrix{}
	}
	return kind, box, m.Matrix
}

// Style 获取内部成员的独立样式快照，文字和路径CTM只表达页面描边倍率
// 可传入CopyStyle或CopyCompositeStyle，不作为几何复制快照
// 返回: GraphicObject 有效样式来源
func (m CompositeMember) Style() GraphicObject {
	object := cloneEditorData(m.Object)
	if len(m.pageScope) > 0 {
		object.origin = &editorObjectOrigin{pageScope: m.pageScope}
	}
	if object.Type == "PathObject" {
		object.PathObject.CTM = Matrix{a: m.StrokeScale, d: m.StrokeScale}.String()
	} else if object.Type == "TextObject" {
		object.TextObject.CTM = Matrix{a: m.StrokeScale, d: m.StrokeScale}.String()
	}
	return object
}

// shapeParent 获取路径所在坐标到页面的变换，兼容旧式内联边界
// 返回: Matrix 路径父坐标变换, bool 是否可逆
func (m CompositeMember) shapeParent() (Matrix, bool) {
	p := m.Object.PathObject
	box, _ := ParseBox(p.Boundary)
	inverse, ok := TranslationMatrix(box.X, box.Y).Multiply(NewMatrix(p.CTM)).Invert()
	return m.Matrix.Multiply(inverse), ok
}

// siblings 获取同一原始容器内的直接绘制成员，不跨越资源和页块
// 返回: []*editorCompositeNode 按绘制顺序排列的成员
func (n *editorCompositeNode) siblings() []*editorCompositeNode {
	var result []*editorCompositeNode
	for _, member := range n.owner.children {
		if member.span.parent == n.span.parent {
			result = append(result, member)
		}
	}
	return result
}

// update 合并成员属性变化，不重写原文中未修改的字段
// 入参: object 修改后的对象
// 返回: error 错误信息
func (n *editorCompositeNode) update(object GraphicObject) error {
	if err := validateEditorGeometry(object); err != nil {
		return err
	}
	data, err := editorXMLObject(n.data, n.node, n.object, object)
	if err != nil || bytes.Equal(data, n.data) {
		return err
	}
	next, err := newEditorCompositeNode(data)
	if err != nil {
		return err
	}
	n.data, n.node, n.object, n.changed = data, next.node, next.object, true
	return nil
}

// matrix 获取对象局部坐标到页面的变换，兼容旧式内联边界
// 入参: transform 是否包含对象CTM
// 返回: Matrix 坐标变换
func (n *editorCompositeNode) matrix(transform bool) Matrix {
	boundary, ctm := editorGeometry(n.object)
	box, _ := ParseBox(boundary)
	m := IdentityMatrix()
	if transform {
		m = NewMatrix(ctm)
		if n.object.Type == "ImageObject" && ctm == "" {
			m = Matrix{a: box.W, d: box.H}
		}
	}
	if n.boundaryInCTM || n.object.Type == "CompositeObject" || n.object.Type == "CompositeGraphicUnit" {
		return n.parent.Multiply(TranslationMatrix(box.X, box.Y)).Multiply(m)
	}
	if !transform {
		return TranslationMatrix(box.X, box.Y)
	}
	return TranslationMatrix(box.X, box.Y).Multiply(n.parent).Multiply(m)
}
