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
	"cmp"
	"context"
	"encoding/xml"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// ObjectPosition 对象在图层或页块直接成员中的位置，Index从0开始，Count不含嵌套页块的对象
type ObjectPosition struct {
	Layer     string
	Container string
	Index     int
	Count     int
}

// ObjectInfo 对象的编辑能力及直接容器位置
type ObjectInfo struct {
	ID           string
	Capabilities ObjectCapabilities
	Position     ObjectPosition
}

// PageHitObject 描述页面图元的轻量拾取摘要，零深拷贝提取边界、变换与基础属性
type PageHitObject struct {
	ID         string  `json:"id"`
	Type       string  `json:"type"`
	Layer      int     `json:"layer"`
	LayerID    string  `json:"layerId,omitempty"`
	LayerType  string  `json:"layerType,omitempty"`
	Order      int     `json:"order"`
	Boundary   Box     `json:"boundary"`
	CTM        Matrix  `json:"ctm"`
	HasCTM     bool    `json:"hasCtm,omitempty"`
	Visible    bool    `json:"visible"`
	Alpha      int     `json:"alpha"`
	Font       string  `json:"font,omitempty"`
	Size       float64 `json:"size,omitempty"`
	Text       string  `json:"text,omitempty"`
	ResourceID string  `json:"resourceId,omitempty"`
}

// editorObjectPosition 对象所属图层及层内索引
type editorObjectPosition struct {
	layer int
	index int
}

// editorObjectIndex 复用最近页面的只读对象位置，图层容器替换后重新建立
type editorObjectIndex struct {
	layers    []Layer
	positions map[string]editorObjectPosition
}

// compareEditorPosition 比较对象在页面结构中的先后顺序
// 入参: a 第一个对象的位置, b 第二个对象的位置
// 返回: int 比较结果
func compareEditorPosition(a, b editorObjectPosition) int {
	if value := cmp.Compare(a.layer, b.layer); value != 0 {
		return value
	}
	return cmp.Compare(a.index, b.index)
}

// orderEditorObjects 调整选区层级，保持选中及未选中对象各自的相对顺序
// 入参: objects 同容器对象, selected 选中状态, order 排序方向
func orderEditorObjects[T any](objects []T, selected []bool, order string) {
	switch order {
	case "up":
		for i := len(objects) - 2; i >= 0; i-- {
			if selected[i] && !selected[i+1] {
				objects[i], objects[i+1] = objects[i+1], objects[i]
				selected[i], selected[i+1] = false, true
			}
		}
	case "down":
		for i := 1; i < len(objects); i++ {
			if selected[i] && !selected[i-1] {
				objects[i], objects[i-1] = objects[i-1], objects[i]
				selected[i], selected[i-1] = false, true
			}
		}
	default:
		ordered := make([]T, 0, len(objects))
		for _, takeSelected := range []bool{order == "bottom", order != "bottom"} {
			for i, object := range objects {
				if selected[i] == takeSelected {
					ordered = append(ordered, object)
				}
			}
		}
		copy(objects, ordered)
	}
}

// editorDistribution 计算等间距平移，位置相同时按原绘制顺序排序
// 入参: boxes 可见范围, indexes 绘制位置, axis 分布方向
// 返回: []Matrix 页面平移, error 错误信息
func editorDistribution(boxes []Box, indexes []editorObjectPosition, axis string) ([]Matrix, error) {
	matrices := make([]Matrix, len(boxes))
	for i := range matrices {
		matrices[i] = IdentityMatrix()
	}
	if len(boxes) < 3 {
		return matrices, nil
	}
	positions, sizes := make([]float64, len(boxes)), make([]float64, len(boxes))
	order := make([]int, len(boxes))
	total := 0.0
	for i, box := range boxes {
		positions[i], sizes[i] = box.X, box.W
		if axis == "vertical" {
			positions[i], sizes[i] = box.Y, box.H
		}
		order[i] = i
		total += sizes[i]
	}
	slices.SortFunc(order, func(i, j int) int {
		if c := cmp.Compare(positions[i], positions[j]); c != 0 {
			return c
		}
		return compareEditorPosition(indexes[i], indexes[j])
	})
	first, last := order[0], order[len(order)-1]
	gap := (positions[last] + sizes[last] - positions[first] - total) / float64(len(order)-1)
	for i, index := range order[:len(order)-1] {
		step := sizes[index] + gap
		if geometryEqual(step, 0) {
			step = 0
		}
		if step < 0 || step == 0 && compareEditorPosition(indexes[index], indexes[order[i+1]]) > 0 {
			return nil, fmt.Errorf("overlap prevents ordered equal-gap distribution")
		}
	}
	next := positions[first] + sizes[first] + gap
	for _, index := range order[1 : len(order)-1] {
		position := next
		next += sizes[index] + gap
		if geometryEqual(position, positions[index]) {
			continue
		}
		dx, dy := position-positions[index], 0.0
		if axis == "vertical" {
			dx, dy = 0, dx
		}
		matrices[index] = TranslationMatrix(dx, dy)
	}
	return matrices, nil
}

// editorAlignment 计算对象范围到目标边缘或中心的平移
// 入参: box 对象范围, target 目标范围, alignment 对齐方式
// 返回: Matrix 页面平移
func editorAlignment(box, target Box, alignment string) Matrix {
	matrix := IdentityMatrix()
	switch alignment {
	case "left":
		matrix.e = target.X - box.X
	case "center":
		matrix.e = target.X + (target.W-box.W)/2 - box.X
	case "right":
		matrix.e = target.X + target.W - box.W - box.X
	case "top":
		matrix.f = target.Y - box.Y
	case "middle":
		matrix.f = target.Y + (target.H-box.H)/2 - box.Y
	case "bottom":
		matrix.f = target.Y + target.H - box.H - box.Y
	}
	if geometryEqual(matrix.e, 0) {
		matrix.e = 0
	}
	if geometryEqual(matrix.f, 0) {
		matrix.f = 0
	}
	return matrix
}

// editorObjectID 获取可创作对象的标准标识
// 入参: object 图形对象
// 返回: string 对象标识，不支持的类型返回空字符串
func editorObjectID(object GraphicObject) string {
	switch object.Type {
	case "TextObject":
		return object.TextObject.ID
	case "PathObject":
		return object.PathObject.ID
	case "ImageObject":
		return object.ImageObject.ID
	case "CompositeObject":
		return object.CompositeObject.ID
	}
	return ""
}

// richTextObjectRemoved 判断标引中的原图元标识或其重映射目标是否已全部被移除
// 入参: rawKey 原始图元标识, links 图元编号重映射图, removed 本次移除的图元集合
// 返回: bool 是否应当从标引中移除该引用
func richTextObjectRemoved(rawKey string, links map[string][]string, removed map[string]bool) bool {
	if rawKey == "" {
		return false
	}
	if removed[rawKey] || len(links[rawKey]) == 0 {
		return removed[rawKey]
	}
	seen := make(map[string]bool)
	var allRemoved func(string) bool
	allRemoved = func(cur string) bool {
		if removed[cur] {
			return true
		}
		if seen[cur] {
			return true
		}
		seen[cur] = true
		next := links[cur]
		if len(next) == 0 {
			return false
		}
		for _, target := range next {
			if !allRemoved(target) {
				return false
			}
		}
		return true
	}
	return allRemoved(rawKey)
}

// Objects 按绘制顺序获取选区的独立快照，保留编辑中的段落信息
// 入参: page 页面索引, ids 对象标识，不得重复
// 返回: []GraphicObject 独立对象副本, error 错误信息
func (e *Editor) Objects(page int, ids []string) ([]GraphicObject, error) {
	_, indexes, err := e.selectedObjects(page, ids)
	if err != nil {
		return nil, err
	}
	defer e.bindPageIndex(page)()
	slices.SortFunc(indexes, compareEditorPosition)
	objects := make([]GraphicObject, len(indexes))
	orderable := make(map[*editorXML]bool)
	for i, index := range indexes {
		object := e.pages[page].Content.Layer[index.layer].Objects[index.index]
		capability := e.objectCapabilities(object, orderable)
		if !capability.Copy {
			return nil, fmt.Errorf("object %q cannot be copied: %w", editorObjectID(object), capability.editError())
		}
		objects[i], err = cloneEditorObject(object)
		if err != nil {
			return nil, err
		}
		objects[i].origin = e.objectOrigin(editorObjectID(object))
		if err := e.attachRichTextSnapshot(page, &objects[i]); err != nil {
			return nil, err
		}
		e.captureBarcodeClipboard(page, objects[i])
	}
	return objects, nil
}

// CopyObjects 将对象快照按输入顺序复制到目标页并平移，分配新ID，提交一次撤销记录
// 对象引用当前Editor已注册的资源，保留段落信息，不修改输入快照
// 入参: page 目标页面索引, objects 对象快照, dx 横向位移，单位为毫米, dy 纵向位移，单位为毫米
// 返回: []string 按绘制顺序排列的新对象标识, error 错误信息
func (e *Editor) CopyObjects(page int, objects []GraphicObject, dx, dy float64) ([]string, error) {
	return e.CopyObjectsContext(context.Background(), page, objects, dx, dy)
}

// CopyObjectsContext 复制对象快照，准备期间取消不提交对象或撤销记录
// 入参: ctx 取消上下文, page 目标页, objects 对象快照, dx 横向位移，单位为毫米, dy 纵向位移，单位为毫米
// 返回: []string 新对象标识, error 校验或取消错误
func (e *Editor) CopyObjectsContext(ctx context.Context, page int, objects []GraphicObject, dx, dy float64) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	metadata, err := e.copiedRichTextMetadata(objects)
	if err != nil {
		return nil, err
	}
	barcodes, err := e.copiedBarcodeMetadata(objects)
	if err != nil {
		return nil, err
	}
	if len(metadata) == 0 && len(barcodes) == 0 {
		return e.copyObjectsContext(ctx, page, objects, dx, dy)
	}
	var ids []string
	err = e.Transaction(func(e *Editor) error {
		var err error
		ids, err = e.copyObjectsContext(ctx, page, objects, dx, dy)
		if err != nil {
			return err
		}
		defer e.bindPageIndex(page)()
		var tableItems []tableMetadataItem
		var barcodeItems []barcodeMetadataItem
		for i := range objects {
			if meta, ok := metadata[i]; ok {
				if err := ctx.Err(); err != nil {
					return err
				}
				layer, idx, err := e.findObject(page, ids[i])
				if err != nil {
					return err
				}
				if err := e.putRichTextSnapshotInto(page, "", layer.Objects[idx], meta, &tableItems, &barcodeItems); err != nil {
					return err
				}
			}
			if bmeta, ok := barcodes[i]; ok && (metadata[i] == nil || metadata[i].barcode == nil) {
				if err := ctx.Err(); err != nil {
					return err
				}
				layer, idx, err := e.findObject(page, ids[i])
				if err != nil {
					return err
				}
				item, err := e.prepareBarcodeMetadataItem(page, layer.Objects[idx], bmeta)
				if err != nil {
					return err
				}
				barcodeItems = append(barcodeItems, item)
			}
		}
		if err := e.putTableMetadataBatch(ctx, page, tableItems); err != nil {
			return err
		}
		if err := e.putBarcodeMetadataBatch(ctx, page, barcodeItems); err != nil {
			return err
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// PageHitObjectsContext 按绘制顺序零深拷贝提取页面图元的轻量拾取摘要，不执行对象复制、样式校验与路径轮廓计算
// 入参: ctx 取消Context, index 零基页面索引
// 返回: []PageHitObject 轻量拾取对象列表, error 索引、读取或取消错误
func (e *Editor) PageHitObjectsContext(ctx context.Context, index int) ([]PageHitObject, error) {
	if e == nil {
		return nil, fmt.Errorf("editor is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	content, err := e.pageContext(ctx, index)
	if err != nil {
		return nil, err
	}
	total := 0
	for i := range content.Content.Layer {
		total += len(content.Content.Layer[i].Objects)
	}
	hits := make([]PageHitObject, 0, total)
	order := 0
	for drawOrder := range 3 {
		for layerIdx := range content.Content.Layer {
			layer := &content.Content.Layer[layerIdx]
			if layerOrder(layer.Type) != drawOrder {
				continue
			}
			for objIdx := range layer.Objects {
				if order&255 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				object := layer.Objects[objIdx]
				hit := PageHitObject{
					Type:      object.Type,
					Layer:     layerIdx,
					LayerID:   layer.ID,
					LayerType: layer.Type,
					Order:     order,
					CTM:       IdentityMatrix(),
					Visible:   true,
					Alpha:     255,
				}
				var boundary, ctm string
				var visible *bool
				var alpha *int
				switch object.Type {
				case "TextObject":
					if obj := object.TextObject; obj != nil {
						hit.ID = obj.ID
						boundary, ctm = obj.Boundary, obj.CTM
						visible, alpha = obj.Visible, obj.Alpha
						hit.Font = obj.Font
						hit.Size = obj.Size
						if len(obj.TextCode) == 1 {
							hit.Text = obj.TextCode[0].Value
						} else if len(obj.TextCode) > 1 {
							var b strings.Builder
							for _, code := range obj.TextCode {
								b.WriteString(code.Value)
							}
							hit.Text = b.String()
						}
					}
				case "PathObject":
					if obj := object.PathObject; obj != nil {
						hit.ID = obj.ID
						boundary, ctm = obj.Boundary, obj.CTM
						visible, alpha = obj.Visible, obj.Alpha
					}
				case "ImageObject":
					if obj := object.ImageObject; obj != nil {
						hit.ID = obj.ID
						boundary, ctm = obj.Boundary, obj.CTM
						visible, alpha = obj.Visible, obj.Alpha
						hit.ResourceID = obj.ResourceID
					}
				case "CompositeObject":
					if obj := object.CompositeObject; obj != nil {
						hit.ID = obj.ID
						boundary, ctm = obj.Boundary, obj.CTM
						visible, alpha = obj.Visible, obj.Alpha
						hit.ResourceID = obj.ResourceID
					}
				}
				if boundary != "" {
					if box, boxErr := ParseBox(boundary); boxErr == nil {
						hit.Boundary = box
					}
				}
				if ctm != "" {
					hit.CTM = NewMatrix(ctm)
					hit.HasCTM = true
				}
				if visible != nil {
					hit.Visible = *visible
				}
				if alpha != nil {
					hit.Alpha = clampColor(*alpha)
				}
				hits = append(hits, hit)
				order++
			}
		}
	}
	return hits, ctx.Err()
}

// PageObjectInfoContext 按取消上下文批量获取页面全部对象的编辑能力及直接容器位置
// 入参: ctx 取消Context, index 零基页面索引
// 返回: []ObjectInfo 按图层顺序排列的对象信息列表, error 读取或取消错误
func (e *Editor) PageObjectInfoContext(ctx context.Context, index int) ([]ObjectInfo, error) {
	if e == nil {
		return nil, fmt.Errorf("editor is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	content, err := e.pageContext(ctx, index)
	if err != nil {
		return nil, err
	}
	if e.originalPage(index) {
		if err := e.ensureSourcePageXMLContext(ctx, index); err != nil {
			return nil, err
		}
		content = &e.pages[index]
	}
	defer e.bindPageIndex(index)()
	total := 0
	for i := range content.Content.Layer {
		total += len(content.Content.Layer[i].Objects)
	}
	result := make([]ObjectInfo, 0, total)
	indexByID := make(map[string]int, total)
	orderable := make(map[*editorXML]bool)
	for i := range content.Content.Layer {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		layer := &content.Content.Layer[i]
		nodes := e.objectOrderNodes(index, layer)
		groups := make(map[*editorXML][]string)
		for _, object := range layer.Objects {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			id := editorObjectID(object)
			parent := e.objectOrderParent(nodes, id)
			groups[parent] = append(groups[parent], id)
			if id != "" {
				if pos, exists := indexByID[id]; exists {
					result[pos] = ObjectInfo{ID: id, Capabilities: e.objectCapabilities(object, orderable)}
				} else {
					indexByID[id] = len(result)
					result = append(result, ObjectInfo{ID: id, Capabilities: e.objectCapabilities(object, orderable)})
				}
			}
		}
		for parent, ids := range groups {
			container := layer.ID
			if parent != nil {
				container = parent.attr("ID")
			}
			for orderIdx, id := range ids {
				if id == "" {
					continue
				}
				if pos, exists := indexByID[id]; exists {
					result[pos].Position = ObjectPosition{Layer: layer.ID, Container: container, Index: orderIdx, Count: len(ids)}
				}
			}
		}
	}
	return result, ctx.Err()
}

// ObjectInfoContext 仅对单个目标对象按需计算完整编辑能力与容器位置，避免全页空算未选中对象
// 入参: ctx 取消Context, index 零基页面索引, id 目标对象标识
// 返回: ObjectInfo 单个对象的完整信息, error 查找或取消错误
func (e *Editor) ObjectInfoContext(ctx context.Context, index int, id string) (ObjectInfo, error) {
	if e == nil {
		return ObjectInfo{}, fmt.Errorf("editor is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	layer, objIdx, err := e.findObjectContext(ctx, index, id)
	if err != nil {
		return ObjectInfo{}, err
	}
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	defer e.bindPageIndex(index)()
	capInfo := e.objectCapabilities(layer.Objects[objIdx], make(map[*editorXML]bool))
	parent, siblings := e.objectOrderIndexes(index, layer, id)
	pos := ObjectPosition{Layer: layer.ID, Container: layer.ID, Count: len(siblings)}
	if parent != nil {
		pos.Container = parent.attr("ID")
	}
	for i, siblingIdx := range siblings {
		if editorObjectID(layer.Objects[siblingIdx]) == id {
			pos.Index = i
			break
		}
	}
	return ObjectInfo{ID: id, Capabilities: capInfo, Position: pos}, ctx.Err()
}

// PageObjectInfo 批量获取页面对象能力与位置，不重复扫描同一容器
// 每次按当前页面计算，变更和撤销后无需失效旧缓存
// 入参: page 页面索引
// 返回: map[string]ObjectInfo 对象标识与信息, error 错误信息
func (e *Editor) PageObjectInfo(page int) (map[string]ObjectInfo, error) {
	items, err := e.PageObjectInfoContext(context.Background(), page)
	if err != nil {
		return nil, err
	}
	result := make(map[string]ObjectInfo, len(items))
	for _, item := range items {
		result[item.ID] = item
	}
	return result, nil
}

// ObjectPosition 获取对象的直接容器及排序位置
// 入参: page 页面索引, id 对象标识
// 返回: ObjectPosition 对象位置, error 错误信息
func (e *Editor) ObjectPosition(page int, id string) (ObjectPosition, error) {
	layer, _, err := e.findObject(page, id)
	if err != nil {
		return ObjectPosition{}, err
	}
	parent, indexes := e.objectOrderIndexes(page, layer, id)
	position := ObjectPosition{Layer: layer.ID, Container: layer.ID, Count: len(indexes)}
	if parent != nil {
		position.Container = parent.attr("ID")
	}
	for i, index := range indexes {
		if editorObjectID(layer.Objects[index]) == id {
			position.Index = i
			break
		}
	}
	return position, nil
}

// OrderObjects 调整同一图层或页块内选区的绘制顺序，保留各组选中及未选中对象的相对顺序
// 入参: page 页面索引, ids 对象标识, order 为up、down、top或bottom
// 返回: error 错误信息
func (e *Editor) OrderObjects(page int, ids []string, order string) error {
	if !slices.Contains([]string{"up", "down", "top", "bottom"}, order) {
		return fmt.Errorf("invalid object order %q", order)
	}
	selectedObjects, indexes, err := e.selectedObjects(page, ids)
	if err != nil || len(indexes) == 0 {
		return err
	}
	defer e.bindPageIndex(page)()
	layer := &e.pages[page].Content.Layer[indexes[0].layer]
	_, siblings := e.objectOrderIndexes(page, layer, ids[0])
	positions := make(map[int]int, len(siblings))
	for i, index := range siblings {
		positions[index] = i
	}
	orderable := make(map[*editorXML]bool)
	for i, object := range selectedObjects {
		capability := e.objectCapabilities(object, orderable)
		_, exists := positions[indexes[i].index]
		if !capability.Order || indexes[i].layer != indexes[0].layer || !exists {
			return fmt.Errorf("ordering requires editable objects in the same container")
		}
	}
	layers := copyEditorPage(e.pages[page]).Content.Layer
	objects := make([]GraphicObject, len(siblings))
	for i, index := range siblings {
		objects[i] = layer.Objects[index]
	}
	selected := make([]bool, len(objects))
	for _, index := range indexes {
		selected[positions[index.index]] = true
	}
	orderEditorObjects(objects, selected, order)
	for i, index := range siblings {
		layers[indexes[0].layer].Objects[index] = objects[i]
	}
	e.replaceLayers(page, layers)
	return nil
}

// DistributeObjects 按可见范围等距分布同页对象，固定两端对象，保留绘制顺序
// 不足三个对象时不修改；允许负间距，无法保持位置顺序的重叠布局返回错误
// 入参: page 页面索引, ids 对象标识, axis 为horizontal或vertical
// 返回: error 错误信息
func (e *Editor) DistributeObjects(page int, ids []string, axis string) error {
	if axis != "horizontal" && axis != "vertical" {
		return fmt.Errorf("invalid distribution axis %q", axis)
	}
	objects, indexes, err := e.selectedObjects(page, ids)
	if err != nil || len(objects) < 3 {
		return err
	}
	boxes, err := e.objectBounds(page, objects)
	if err != nil {
		return err
	}
	matrices, err := editorDistribution(boxes, indexes, axis)
	if err != nil {
		return err
	}
	var updates []GraphicObject
	for i, matrix := range matrices {
		if matrix == IdentityMatrix() {
			continue
		}
		object, err := cloneEditorObject(objects[i])
		if err != nil {
			return err
		}
		object, err = e.transformObject(object, matrix.e, matrix.f, 1)
		if err != nil {
			return err
		}
		updates = append(updates, object)
	}
	return e.updateObjects(page, updates, true)
}

// UpdateObjects 原子替换同页对象，按各对象ID定位，全部校验通过后提交一次历史记录
// 入参: page 页面索引, objects 新对象内容，ID不得重复
// 返回: error 错误信息
func (e *Editor) UpdateObjects(page int, objects []GraphicObject) error {
	return e.updateObjects(page, objects, false)
}

// TransformObjects 同页对象以页面原点等比缩放后统一平移，保持相对位置，一次撤销恢复全部
// 入参: page 页面索引, ids 对象标识, dx 横向位移, dy 纵向位移, scale 正缩放比例
// 返回: error 错误信息
func (e *Editor) TransformObjects(page int, ids []string, dx, dy, scale float64) error {
	if !finite(dx) || !finite(dy) || !finite(scale) || scale <= 0 {
		return fmt.Errorf("transform requires finite offsets and a positive finite scale")
	}
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil {
		return err
	}
	if dx == 0 && dy == 0 && scale == 1 {
		return nil
	}
	return e.transformObjects(page, objects, func(object GraphicObject) (GraphicObject, error) {
		if e.originalPage(page) {
			if err := validateEditorGeometry(object); err != nil {
				return GraphicObject{}, err
			}
		}
		return e.transformObject(object, dx, dy, scale)
	})
}

// AlignObjects 单对象对齐页面，多对象相互对齐至选区边界，文字采用实际字形范围
// 入参: page 页面索引, ids 对象标识, alignment 为left、center、right、top、middle或bottom
// 返回: error 错误信息
func (e *Editor) AlignObjects(page int, ids []string, alignment string) error {
	if !slices.Contains([]string{"left", "center", "right", "top", "middle", "bottom"}, alignment) {
		return fmt.Errorf("invalid alignment %q", alignment)
	}
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil || len(objects) == 0 {
		return err
	}
	boxes, err := e.objectBounds(page, objects)
	if err != nil {
		return err
	}
	var target Box
	if len(objects) == 1 {
		target, err = e.pageAreaBox(page)
		if err != nil {
			return err
		}
	} else {
		for _, box := range boxes {
			target = unionTextBox(target, box)
		}
	}
	for i, box := range boxes {
		matrix := editorAlignment(box, target, alignment)
		objects[i], err = cloneEditorObject(objects[i])
		if err != nil {
			return err
		}
		objects[i], err = e.transformObject(objects[i], matrix.e, matrix.f, 1)
		if err != nil {
			return err
		}
	}
	return e.updateObjects(page, objects, true)
}

// DeleteObjects 原子删除同页对象，保留其余对象顺序，一次撤销恢复全部
// 入参: page 页面索引, ids 对象标识
// 返回: error 错误信息
func (e *Editor) DeleteObjects(page int, ids []string) error {
	if _, _, err := e.selectedObjects(page, ids); err != nil {
		return err
	}
	hasRich := e.hasRichTextMetadata(page, ids)
	hasHF, err := e.HasHeaderFooterRules(context.Background())
	if err != nil {
		return err
	}
	if !hasRich && !hasHF {
		return e.deleteObjects(page, ids)
	}
	return e.Transaction(func(e *Editor) error {
		if hasRich {
			if err := e.cleanupRichTextMetadata(page, ids); err != nil {
				return err
			}
		}
		if hasHF {
			if err := e.detachHeaderFooterObjects(context.Background(), page, ids); err != nil {
				return err
			}
		}
		return e.deleteObjects(page, ids)
	})
}

// objectPositions 获取页面的对象位置索引，重复编号保留第一个匹配
// 入参: page 内部只读页面
// 返回: map[string]editorObjectPosition 只读索引
func (e *Editor) objectPositions(page *PageContent) map[string]editorObjectPosition {
	layers := page.Content.Layer
	if len(layers) == 0 {
		return nil
	}
	if e.objectIndices != nil {
		if cached := e.objectIndices[page.ID]; cached != nil && len(cached.layers) == len(layers) && &cached.layers[0] == &layers[0] {
			return cached.positions
		}
	}
	positions := make(map[string]editorObjectPosition)
	for i, layer := range layers {
		for j, object := range layer.Objects {
			id := editorObjectID(object)
			if _, exists := positions[id]; id != "" && !exists {
				positions[id] = editorObjectPosition{i, j}
			}
		}
	}
	if e.objectIndices == nil {
		e.objectIndices = make(map[string]*editorObjectIndex)
	}
	e.objectIndices[page.ID] = &editorObjectIndex{layers: layers, positions: positions}
	return positions
}

// copyObjectsContext 复制标准对象及资源来源，由上层按需同步富文本标引
// 入参: ctx 取消上下文, page 目标页, objects 对象快照, dx 横向位移, dy 纵向位移
// 返回: []string 新对象标识, error 校验或取消错误
func (e *Editor) copyObjectsContext(ctx context.Context, page int, objects []GraphicObject, dx, dy float64) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !finite(dx) || !finite(dy) {
		return nil, fmt.Errorf("copy requires finite offsets")
	}
	_, err := e.page(page)
	if err != nil {
		return nil, err
	}
	if len(objects) == 0 {
		return nil, nil
	}
	rollback := e.snapshotResources()
	committed := false
	defer func() {
		if !committed {
			e.restoreResources(rollback)
		}
	}()
	if err := e.prepareSourceIDs(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	defer e.bindPageIndex(page)()
	baseMaxID := e.maxID
	dstScope := e.pageLocalScope(page)
	prepared := make([]GraphicObject, len(objects))
	origins := make([]*editorObjectOrigin, len(objects))
	layerStyles := make([]string, len(objects))
	result := make([]string, len(objects))
	e.maxID += uint64(len(objects))
	validation := &editorValidation{Editor: e}
	for i, object := range objects {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var srcScope []*parsedRes
		restoreOrigin := func() {}
		if origin := e.snapshotOrigin(object); origin != nil && origin.page != nil && origin.page.original != nil {
			srcScope = origin.page.original.pageResources
			restoreOrigin = e.bindPageResources(origin.page.original)
		} else if e.source != nil && object.Type == "ImageObject" && object.ImageObject != nil && strings.TrimSpace(object.ImageObject.ResourceID) != "" {
			if !e.hasScopedImage(dstScope, object.ImageObject.ResourceID) {
				mapped, promErr := e.ensureSharedImageResource(ctx, object.ImageObject.ResourceID)
				if promErr != nil {
					return nil, promErr
				}
				imgCopy := *object.ImageObject
				imgCopy.ResourceID = mapped
				object.ImageObject = &imgCopy
			}
		}
		result[i] = formatUnitID(baseMaxID + uint64(i) + 1)
		copied, err := validation.prepareCopiedObject(result[i], object)
		restoreOrigin()
		if err != nil {
			return nil, err
		}
		object = copied
		if dx != 0 || dy != 0 {
			object, err = transformEditorObject(object, dx, dy, 1)
			if err != nil {
				return nil, err
			}
			if err = validateEditorGeometry(object); err != nil {
				return nil, err
			}
		}
		prepared[i], origins[i], err = e.copyObjectOrigin(objects[i], object, &e.maxID)
		if err != nil {
			return nil, err
		}
		prepared[i], origins[i], err = e.remapCopiedObject(prepared[i], origins[i], srcScope, dstScope, page)
		if err != nil {
			return nil, err
		}
		layerStyles[i], err = e.copiedTargetLayerStyle(e.copiedLayerStyle(objects[i]), srcScope, dstScope)
		if err != nil {
			return nil, err
		}
		if origins[i] != nil && origins[i].node.parent != nil && origins[i].node.parent.name.Local == "Layer" && origins[i].node.parent.attr("DrawParam") != layerStyles[i] {
			parentCopy := *origins[i].node.parent
			parentCopy.attrs = slices.Clone(parentCopy.attrs)
			parentCopy.attrs = slices.DeleteFunc(parentCopy.attrs, func(attr xml.Attr) bool { return attr.Name.Space == "" && attr.Name.Local == "DrawParam" })
			if layerStyles[i] != "" {
				parentCopy.attrs = append(parentCopy.attrs, xml.Attr{Name: xml.Name{Local: "DrawParam"}, Value: layerStyles[i]})
			}
			origins[i].node.parent = &parentCopy
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	layers := copyEditorPage(e.pages[page]).Content.Layer
	target := 0
	if e.originalPage(page) {
		target = len(e.source.page(e.pages[page].ID).original.Content.Layer)
	}
	if target < len(layers) {
		target = len(layers) - 1
	}
	for i := 0; i < len(prepared); {
		style := layerStyles[i]
		if target == len(layers) || layers[target].DrawParam != style {
			layerID, err := e.nextID()
			if err != nil {
				return nil, err
			}
			layers = append(layers, Layer{ID: layerID, Type: "Body", DrawParam: style})
			target = len(layers) - 1
		}
		end := i + 1
		for end < len(prepared) && layerStyles[end] == style {
			end++
		}
		if len(layers[target].Objects) == 0 {
			layers[target].Objects = prepared[i:end:end]
		} else {
			layers[target].Objects = append(layers[target].Objects, prepared[i:end]...)
		}
		i = end
	}
	if e.maxID > maxUnitID {
		return nil, fmt.Errorf("MaxUnitID %d exceeds uint32 range", e.maxID)
	}
	for i, origin := range origins {
		if origin != nil {
			e.setObjectOrigin(result[i], origin)
		}
	}
	committed = true
	e.replacePreparedLayers(page, layers)
	return result, nil
}

// deleteObjects 删除已选择图元，由上层同步必要的富文本标引
// 入参: page 页面索引, ids 对象标识
// 返回: error 校验或删除错误
func (e *Editor) deleteObjects(page int, ids []string) error {
	objects, indexes, err := e.selectedObjects(page, ids)
	if err != nil || len(indexes) == 0 {
		return err
	}
	defer e.bindPageIndex(page)()
	orderable := make(map[*editorXML]bool)
	for _, object := range objects {
		capability := e.objectCapabilities(object, orderable)
		if !capability.Delete {
			return fmt.Errorf("object %q cannot be deleted: %w", editorObjectID(object), capability.editError())
		}
	}
	layers := copyEditorPage(e.pages[page]).Content.Layer
	slices.SortFunc(indexes, compareEditorPosition)
	for _, index := range slices.Backward(indexes) {
		layer := &layers[index.layer]
		layer.Objects = slices.Delete(layer.Objects, index.index, index.index+1)
	}
	e.replaceLayers(page, layers)
	return nil
}

// objectOrderIndexes 获取同一直接容器的对象索引，不跨越图层或页块
// 入参: page 页面索引, layer 图层, id 对象标识
// 返回: *editorXML 原始容器, []int 对象索引
func (e *Editor) objectOrderIndexes(page int, layer *Layer, id string) (*editorXML, []int) {
	nodes := e.objectOrderNodes(page, layer)
	parent := e.objectOrderParent(nodes, id)
	var indexes []int
	for i, object := range layer.Objects {
		if e.objectOrderParent(nodes, editorObjectID(object)) == parent {
			indexes = append(indexes, i)
		}
	}
	return parent, indexes
}

// objectOrderNodes 获取原图层中的对象节点
// 入参: page 页面索引, layer 当前图层
// 返回: map[string]*editorXML 原节点映射
func (e *Editor) objectOrderNodes(page int, layer *Layer) map[string]*editorXML {
	if e.originalPage(page) {
		source := e.source.page(e.pages[page].ID)
		if source != nil && source.original != nil && source.root == nil {
			_ = e.ensureSourcePageXMLContext(context.Background(), page)
			source = e.source.page(e.pages[page].ID)
		}
		if source != nil && source.original != nil && slices.ContainsFunc(source.original.Content.Layer, func(original Layer) bool { return original.ID == layer.ID }) {
			return source.nodes
		}
	}
	return nil
}

// objectOrderParent 获取对象的原始直接容器，新对象沿用所在图层
// 入参: nodes 原节点映射, id 对象标识
// 返回: *editorXML 原始容器
func (e *Editor) objectOrderParent(nodes map[string]*editorXML, id string) *editorXML {
	if nodes != nil {
		if node := nodes[id]; node != nil {
			return node.parent
		} else if origin := e.objectOrigin(id); origin != nil {
			return origin.node.parent
		}
	}
	return nil
}

// replaceLayers 替换图层容器，隔离历史快照与后续的增删、排序操作
// 入参: page 页面索引, layers 新图层列表
func (e *Editor) replaceLayers(page int, layers []Layer) {
	before := e.pages[page].Content.Layer
	if layersEqual(before, layers) {
		return
	}
	after := copyEditorPage(PageContent{Content: Content{Layer: layers}}).Content.Layer
	e.replacePreparedLayers(page, after)
}

// replacePreparedLayers 提交已隔离的图层容器，历史启用时仍保留独立快照
// 图层回放同步补回文档或版本快照中尚未加载的页面原文、属性和对象来源
// 入参: page 页面索引, after 已准备且不再由调用方修改的图层列表
func (e *Editor) replacePreparedLayers(page int, after []Layer) {
	if e.historyLimit == 0 {
		e.cowPreparePage(page)
		e.pages[page].Content.Layer = after
		e.recordChange(page)
		return
	}
	before := copyEditorPage(e.pages[page])
	var reader *Reader
	var source *editorSourcePage
	var origins map[string]*editorObjectOrigin
	if e.source != nil {
		reader, source = e.source.reader, e.source.page(before.ID)
		if source != nil && source.original != nil {
			if source.root == nil {
				_ = e.ensureSourcePageXMLContext(context.Background(), page)
				source = e.source.page(before.ID)
			}
			origins = make(map[string]*editorObjectOrigin, len(source.nodes))
			for id := range source.nodes {
				origins[id] = e.source.origins[id]
			}
		}
	}
	apply := func(e *Editor, layers []Layer) {
		if source != nil && source.original != nil && e.source != nil && e.source.reader == reader && e.pages[page].ID == before.ID {
			if current := e.source.page(before.ID); current != nil && current.original == nil {
				e.source.setPage(before.ID, source)
				for id, origin := range origins {
					e.source.origins[id] = origin
				}
				e.cowPreparePage(page)
				e.pages[page] = copyEditorPage(before)
			}
		}
		e.cowPreparePage(page)
		e.pages[page].Content.Layer = copyEditorPage(PageContent{Content: Content{Layer: layers}}).Content.Layer
	}
	apply(e, after)
	if change := e.recordChange(page); change != nil {
		change.undo = func(e *Editor) { apply(e, before.Content.Layer) }
		change.redo = func(e *Editor) { apply(e, after) }
	}
}

// updateObjects 校验内容更新或几何与外观变换，原子提交跨图层选区
// 入参: page 页面索引, objects 新对象, preserveContent 是否保留原内容
// 返回: error 错误信息
func (e *Editor) updateObjects(page int, objects []GraphicObject, preserveContent bool) error {
	return e.updateObjectOrigins(page, objects, preserveContent, nil)
}

// updateObjectOrigins 原子提交对象及原文来源，撤销时一并恢复
// 入参: page 页面索引, objects 新对象, preserveContent 是否保留原内容, origins 新原文来源
// 返回: error 错误信息
func (e *Editor) updateObjectOrigins(page int, objects []GraphicObject, preserveContent bool, origins map[string]*editorObjectOrigin) error {
	ids := make([]string, len(objects))
	for i, object := range objects {
		ids[i] = editorObjectID(object)
	}
	before, indexes, err := e.selectedObjects(page, ids)
	if err != nil {
		return err
	}
	defer e.bindPageIndex(page)()
	after := make([]GraphicObject, len(objects))
	var beforeOrigins, afterOrigins map[string]*editorObjectOrigin
	orderable := make(map[*editorXML]bool)
	for i, object := range objects {
		object.origin = nil
		preserved := preserveContent
		origin := e.objectOrigin(ids[i])
		if origin != nil {
			capability := e.objectCapabilities(before[i], orderable)
			if !capability.Transform {
				beforeBox, beforeCTM := editorGeometry(before[i])
				afterBox, afterCTM := editorGeometry(object)
				if !capability.Update && !(preserved && capability.Delete) || before[i].Type != object.Type || beforeBox != afterBox || beforeCTM != afterCTM {
					return fmt.Errorf("object %q is read-only for this operation: %w", ids[i], capability.editError())
				}
			}
			if !preserved && !capability.Update && editorPreservedObject(before[i], object) && capability.Paint {
				if err := e.validatePreservedAppearance(before[i], object); err != nil {
					return err
				}
				preserved = true
			}
			if !preserved && !editorXMLSupported(origin.node) {
				return capability.editError()
			}
		}
		if preserved && origin != nil {
			if err := validateEditorGeometry(object); err != nil {
				return err
			}
			after[i] = cloneEditorData(object)
			if before[i].Type != object.Type {
				data, err := editorObjectXML(object)
				if err != nil {
					return err
				}
				root, err := parseEditorXML(data)
				if err != nil {
					return err
				}
				root.parent = origin.node.parent
				if beforeOrigins == nil {
					beforeOrigins = make(map[string]*editorObjectOrigin)
					afterOrigins = make(map[string]*editorObjectOrigin)
				}
				beforeOrigins[ids[i]] = origin
				afterOrigins[ids[i]] = &editorObjectOrigin{page: origin.page, data: data, node: root, object: object}
			}
		} else {
			after[i], err = e.prepareObject(ids[i], object)
			if err != nil {
				return err
			}
			if e.originalPage(page) {
				after[i], err = e.resolveEditorStyle(after[i], e.pages[page].Content.Layer[indexes[i].layer].DrawParam)
				if err != nil {
					return err
				}
			}
		}
		if !preserveContent && after[i].Type == "ImageObject" && after[i].state != nil && after[i].state.crop != nil && (before[i].Type != "ImageObject" || after[i].ImageObject.Clips == nil || !clipsPtrEqual(before[i].ImageObject.Clips, after[i].ImageObject.Clips)) {
			after[i].state.crop = nil
			if *after[i].state == (editorCompositeState{}) {
				after[i].state = nil
			}
		}
		if next := origins[ids[i]]; next != nil {
			if beforeOrigins == nil {
				beforeOrigins = make(map[string]*editorObjectOrigin)
				afterOrigins = make(map[string]*editorObjectOrigin)
			}
			beforeOrigins[ids[i]], afterOrigins[ids[i]] = origin, next
		}
	}
	if graphicObjectsEqual(before, after) && len(afterOrigins) == 0 {
		return nil
	}
	apply := func(e *Editor, objects []GraphicObject, origins map[string]*editorObjectOrigin) {
		if _, loadErr := e.page(page); loadErr != nil {
			return
		}
		layers := slices.Clone(e.pages[page].Content.Layer)
		cloned := make(map[int]bool)
		for _, index := range indexes {
			if !cloned[index.layer] {
				layers[index.layer].Objects = slices.Clone(layers[index.layer].Objects)
				cloned[index.layer] = true
			}
		}
		e.cowPreparePage(page)
		e.pages[page].Content.Layer = layers
		for i, index := range indexes {
			e.pages[page].Content.Layer[index.layer].Objects[index.index] = objects[i]
		}
		for id, origin := range origins {
			e.setObjectOrigin(id, origin)
		}
	}
	apply(e, after, afterOrigins)
	if change := e.recordChange(page); change != nil {
		change.undo = func(e *Editor) { apply(e, before, beforeOrigins) }
		change.redo = func(e *Editor) { apply(e, after, afterOrigins) }
	}
	return nil
}

// selectedObjects 校验同页选择，返回内部只读对象与对应索引
// 入参: page 页面索引, ids 对象标识，不得重复
// 返回: []GraphicObject 所选对象, []editorObjectPosition 图层和对象索引, error 错误信息
func (e *Editor) selectedObjects(page int, ids []string) ([]GraphicObject, []editorObjectPosition, error) {
	content, err := e.page(page)
	if err != nil {
		return nil, nil, err
	}
	objects := make([]GraphicObject, len(ids))
	indexes := make([]editorObjectPosition, len(ids))
	if len(ids) == 0 {
		return objects, indexes, nil
	}
	positions := e.objectPositions(content)
	selected := make(map[string]bool, len(ids))
	for i, id := range ids {
		if selected[id] {
			return nil, nil, fmt.Errorf("duplicate object %q", id)
		}
		selected[id] = true
		position, ok := positions[id]
		if !ok {
			return nil, nil, fmt.Errorf("object %q not found on page %d", id, page)
		}
		indexes[i] = position
		objects[i] = content.Content.Layer[position.layer].Objects[position.index]
	}
	return objects, indexes, nil
}

// objectBounds 批量获取对齐范围，复用同一渲染器的资源和字形缓存
// 入参: page 页面索引, objects 待度量的对象
// 返回: []Box 对象范围, error 错误信息
func (e *Editor) objectBounds(page int, objects []GraphicObject) ([]Box, error) {
	defer e.bindPageIndex(page)()
	orderable := make(map[*editorXML]bool)
	for _, object := range objects {
		capability := e.objectCapabilities(object, orderable)
		if !capability.Arrange {
			return nil, fmt.Errorf("object %q cannot be arranged: %w", editorObjectID(object), capability.editError())
		}
	}
	reader, err := e.reader(nil)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	content, err := reader.PageContentByIndex(page)
	if err != nil {
		return nil, err
	}
	renderer := e.newRenderer(reader)
	defer renderer.bindPageResources(content)()
	objectLayers := make(map[string]int, len(objects))
	for _, object := range objects {
		objectLayers[editorObjectID(object)] = -1
	}
	for i, layer := range e.pages[page].Content.Layer {
		for _, object := range layer.Objects {
			id := editorObjectID(object)
			if index, wanted := objectLayers[id]; wanted && index < 0 {
				objectLayers[id] = i
			}
		}
	}
	boxes := make([]Box, len(objects))
	for i, object := range objects {
		layer := objectLayers[editorObjectID(object)]
		if layer < 0 {
			return nil, fmt.Errorf("object %q not found on page %d", editorObjectID(object), page)
		}
		boxes[i], err = renderer.ObjectBounds(object, e.pages[page].Content.Layer[layer].DrawParam)
		if err != nil {
			return nil, err
		}
		if boxes[i].W <= 0 || boxes[i].H <= 0 {
			return nil, fmt.Errorf("object %q has no visible bounds", editorObjectID(object))
		}
	}
	return boxes, nil
}

// collectActiveCompositeResourcesFromXML 递归收集存活XML节点及其引用的复合资源规范化标识
// 入参: node 存活XML节点, active 收集结果集合, visiting 防循环集合
func (e *Editor) collectActiveCompositeResourcesFromXML(node *editorXML, active, visiting map[string]bool) {
	if node == nil {
		return
	}
	if node.name.Local == "CompositeObject" {
		if resID := node.attr("ResourceID"); resID != "" {
			resKey := editorResourceID(resID)
			if resKey == "" {
				resKey = resID
			}
			active[resKey] = true
			if !visiting[resKey] {
				visiting[resKey] = true
				if def, err := e.compositeDefinition(resID); err == nil && def != nil {
					e.collectActiveCompositeResourcesFromXML(def.node, active, visiting)
				}
				delete(visiting, resKey)
			}
		}
	}
	for _, child := range node.children {
		e.collectActiveCompositeResourcesFromXML(child, active, visiting)
	}
}

// pageActiveCompositeResources 收集同页除指定排除对象外仍存活对象引用的复合资源规范化标识，防止误删共享资源标引
// 入参: page 页面索引, excludeIDs 排除的规范化顶层对象标识集合
// 返回: map[string]bool 存活对象引用的复合资源规范化标识集合
func (e *Editor) pageActiveCompositeResources(page int, excludeIDs map[string]bool) map[string]bool {
	if page < 0 || page >= len(e.pages) {
		return nil
	}
	active := make(map[string]bool)
	visiting := make(map[string]bool)
	if !isUnloadedSourcePagePtr(&e.pages[page]) {
		for _, layer := range e.pages[page].Content.Layer {
			for _, obj := range layer.Objects {
				if obj.Type != "CompositeObject" || obj.CompositeObject == nil {
					continue
				}
				if excludeIDs[editorResourceID(obj.CompositeObject.ID)] {
					continue
				}
				if resID := obj.CompositeObject.ResourceID; resID != "" {
					resKey := editorResourceID(resID)
					if resKey == "" {
						resKey = resID
					}
					active[resKey] = true
					if !visiting[resKey] {
						visiting[resKey] = true
						if def, err := e.compositeDefinition(resID); err == nil && def != nil {
							e.collectActiveCompositeResourcesFromXML(def.node, active, visiting)
						}
						delete(visiting, resKey)
					}
				}
				if origin := e.objectOrigin(obj.CompositeObject.ID); origin != nil && origin.node != nil {
					e.collectActiveCompositeResourcesFromXML(origin.node, active, visiting)
				}
			}
		}
		return active
	}
	if e.source != nil && e.source.reader != nil {
		if srcPage := e.source.page(e.pages[page].ID); srcPage != nil {
			if raw, err := e.source.reader.readFileView(e.source.reader.ResPath(srcPage.ref.BaseLoc)); err == nil && bytes.Contains(raw, []byte("CompositeObject")) {
				if root, parseErr := parseEditorXML(raw); parseErr == nil {
					var walk func(*editorXML)
					walk = func(n *editorXML) {
						if n.name.Local == "CompositeObject" && excludeIDs[editorResourceID(n.attr("ID"))] {
							return
						}
						if n.name.Local == "CompositeObject" {
							e.collectActiveCompositeResourcesFromXML(n, active, visiting)
							return
						}
						for _, child := range n.children {
							walk(child)
						}
					}
					walk(root)
				}
			}
		}
	}
	return active
}

// collectCompositeXMLIDs 递归收集复合XML节点及其引用复合资源中的全部图元标识
// 入参: node XML节点, collected 已收集的规范化标识, visiting 防循环访问的资源集合, skipRes 仍被存活对象共享的复合资源集合
func (e *Editor) collectCompositeXMLIDs(node *editorXML, collected, visiting, skipRes map[string]bool) {
	if node == nil {
		return
	}
	if id := editorResourceID(node.attr("ID")); id != "" {
		collected[id] = true
	}
	if node.name.Local == "CompositeObject" {
		if resID := node.attr("ResourceID"); resID != "" {
			resKey := editorResourceID(resID)
			if resKey == "" {
				resKey = resID
			}
			if !skipRes[resKey] && !visiting[resKey] {
				visiting[resKey] = true
				if def, err := e.compositeDefinition(resID); err == nil && def != nil {
					e.collectCompositeXMLIDs(def.node, collected, visiting, skipRes)
				}
				delete(visiting, resKey)
			}
		}
	}
	for _, child := range node.children {
		e.collectCompositeXMLIDs(child, collected, visiting, skipRes)
	}
}

// expandRichTextObjectIDs 递归展开对象列表及其嵌套复合图元中包含的全部规范化标识
// 入参: page 页面索引, ids 外层或内部图元标识列表
// 返回: []string 含嵌套子图元在内的去重规范化标识列表
func (e *Editor) expandRichTextObjectIDs(page int, ids []string) []string {
	if e.source == nil || len(ids) == 0 {
		return nil
	}
	richIndex := e.richTextMetadataIndex()
	tableIndex := e.tableMetadataIndex()
	barcodeIndex := e.barcodeMetadataIndex()
	if len(richIndex.entries) == 0 && len(tableIndex.entries) == 0 && len(barcodeIndex.entries) == 0 {
		return nil
	}
	defer e.bindPageIndex(page)()
	direct := make(map[string]bool, len(ids))
	for _, id := range ids {
		if key := editorResourceID(id); key != "" {
			direct[key] = true
		}
	}
	if len(direct) == 0 {
		return nil
	}
	skipRes := e.pageActiveCompositeResources(page, direct)
	var pageContent *PageContent
	var positions map[string]editorObjectPosition
	var normPositions map[string]editorObjectPosition
	if page >= 0 && page < len(e.pages) && !isUnloadedSourcePagePtr(&e.pages[page]) {
		pageContent = &e.pages[page]
		positions = e.objectPositions(pageContent)
	}
	lookupPosition := func(id, key string) (editorObjectPosition, bool) {
		if pos, ok := positions[id]; ok {
			return pos, true
		}
		if key != id {
			if pos, ok := positions[key]; ok {
				return pos, true
			}
		}
		if normPositions == nil && len(positions) != 0 {
			normPositions = make(map[string]editorObjectPosition, len(positions))
			for pid, pos := range positions {
				if norm := editorResourceID(pid); norm != "" {
					if _, exists := normPositions[norm]; !exists {
						normPositions[norm] = pos
					}
				}
			}
		}
		pos, ok := normPositions[key]
		return pos, ok
	}
	collected := make(map[string]bool, len(direct))
	visiting := make(map[string]bool)
	for _, id := range ids {
		key := editorResourceID(id)
		if key == "" {
			continue
		}
		collected[key] = true
		if origin := e.objectOrigin(id); origin != nil && origin.node != nil && origin.node.name.Local == "CompositeObject" {
			e.collectCompositeXMLIDs(origin.node, collected, visiting, skipRes)
		}
		if pageContent != nil {
			if pos, ok := lookupPosition(id, key); ok {
				obj := pageContent.Content.Layer[pos.layer].Objects[pos.index]
				if obj.Type == "CompositeObject" && obj.CompositeObject != nil && obj.CompositeObject.ResourceID != "" {
					resID := obj.CompositeObject.ResourceID
					resKey := editorResourceID(resID)
					if resKey == "" {
						resKey = resID
					}
					if !skipRes[resKey] && !visiting[resKey] {
						visiting[resKey] = true
						if def, err := e.compositeDefinition(resID); err == nil && def != nil {
							e.collectCompositeXMLIDs(def.node, collected, visiting, skipRes)
						}
						delete(visiting, resKey)
					}
				}
			}
		}
	}
	return slices.Collect(maps.Keys(collected))
}

// hasRichTextMetadata 判断指定页面的图元列表及其嵌套复合对象是否关联富文本或表格标引
// 入参: page 页面索引, ids 图元标识列表
// 返回: bool 是否存在富文本或表格标引
func (e *Editor) hasRichTextMetadata(page int, ids []string) bool {
	if e.source == nil {
		return false
	}
	expanded := e.expandRichTextObjectIDs(page, ids)
	if len(expanded) == 0 {
		return false
	}
	pageKey := editorResourceID(e.pages[page].ID)
	richIndex := e.richTextMetadataIndex()
	tableIndex := e.tableMetadataIndex()
	barcodeIndex := e.barcodeMetadataIndex()
	for _, key := range expanded {
		refKey := pageKey + "/" + key
		if _, ok := richIndex.entries[refKey]; ok {
			return true
		}
		if _, ok := tableIndex.entries[refKey]; ok {
			return true
		}
		if _, ok := barcodeIndex.entries[refKey]; ok {
			return true
		}
	}
	return false
}

// cleanupRichTextMetadata 级联清理被销毁或脱敏图元及其嵌套子对象关联的富文本、表格与条码标引
// 入参: page 页面索引, ids 受影响的图元标识列表
// 返回: error 标引编辑或删除错误
func (e *Editor) cleanupRichTextMetadata(page int, ids []string) error {
	return e.cleanupRichTextMetadataMode(page, ids, false)
}

// cleanupUngroupRichTextMetadata 清理被解组容器关联的富文本与表格标引，条码仅清理外层自身以保留释放的子条码
// 入参: page 页面索引, ids 外层图元标识列表
// 返回: error 标引编辑或删除错误
func (e *Editor) cleanupUngroupRichTextMetadata(page int, ids []string) error {
	return e.cleanupRichTextMetadataMode(page, ids, true)
}

// cleanupRichTextMetadataMode 按模式清理受影响图元关联的富文本、表格与条码标引
// 入参: page 页面索引, ids 受影响的图元标识列表, preserveNestedBarcode 是否保留嵌套子条码标引
// 返回: error 标引编辑或删除错误
func (e *Editor) cleanupRichTextMetadataMode(page int, ids []string, preserveNestedBarcode bool) error {
	if e.source == nil || len(ids) == 0 {
		return nil
	}
	expanded := e.expandRichTextObjectIDs(page, ids)
	if len(expanded) == 0 {
		return nil
	}
	directRemoved := make(map[string]bool, len(ids))
	for _, id := range ids {
		if key := editorResourceID(id); key != "" {
			directRemoved[key] = true
		}
	}
	pageKey := editorResourceID(e.pages[page].ID)
	richIndex := e.richTextMetadataIndex()
	tableIndex := e.tableMetadataIndex()
	barcodeIndex := e.barcodeMetadataIndex()
	baseRemoved := make(map[string]bool, len(expanded))
	entries := make(map[int]bool)
	for _, objKey := range expanded {
		baseRemoved[objKey] = true
		refKey := pageKey + "/" + objKey
		if entry, ok := richIndex.entries[refKey]; ok {
			entries[entry.index] = true
		}
		if entry, ok := tableIndex.entries[refKey]; ok {
			entries[entry.index] = true
		}
		if !preserveNestedBarcode || directRemoved[objKey] {
			if entry, ok := barcodeIndex.entries[refKey]; ok {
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
		var remaps []map[string]string
		if pageRemaps := e.structureRemaps[pageKey]; len(pageRemaps) > 0 {
			start := e.source.structureStarts[tagIdx][pageKey]
			if start < len(pageRemaps) {
				remaps = pageRemaps[start:]
			}
		}
		links, err := structureRemapLinks(ctx, remaps)
		if err != nil {
			return err
		}
		tag := tags[tagIdx]
		isTable := tag.TypeID == tableTagType && tag.NameSpace == tableNamespace
		isBarcode := tag.TypeID == barcodeTagType && tag.NameSpace == barcodeNamespace
		removed := maps.Clone(baseRemoved)
		if isBarcode && preserveNestedBarcode {
			removed = maps.Clone(directRemoved)
		}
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
		name := e.source.reader.ResPath(tag.FileLoc)
		data, readErr := e.source.reader.readFileViewContext(ctx, name)
		if readErr != nil {
			return readErr
		}
		kept := 0
		updated, rwErr := rewriteStructureReferences(ctx, data, tag, func(pageID string, objIDs []string) (string, []string, error) {
			if editorResourceID(pageID) != pageKey {
				kept += len(objIDs)
				return pageID, objIDs, nil
			}
			var remaining []string
			for _, objectID := range objIDs {
				if !richTextObjectRemoved(editorResourceID(objectID), links, removed) {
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
			if isBarcode {
				e.enableBarcodeCompositePrune()
			}
			continue
		}
		if bytes.Equal(data, updated) {
			continue
		}
		defaultFile := "Tags/RichText.xml"
		if isTable {
			defaultFile = "Tags/Table.xml"
		} else if isBarcode {
			defaultFile = barcodeTagFile
		}
		parts := make(map[string][]byte)
		name, err = e.isolateSharedTagFile(ctx, tags, tagIdx, name, defaultFile, parts)
		if err != nil {
			return err
		}
		parts[name] = updated
		if err := e.commitAnnotationPartsContext(ctx, e.source, parts); err != nil {
			return err
		}
		if isTable {
			e.updateTableTagCache(ctx, name, tagIdx)
		} else if tag.TypeID == richTextTagType && tag.NameSpace == richTextNamespace {
			e.updateRichTextTagCache(ctx, name, tagIdx)
		} else {
			e.invalidateCustomTagsCache()
		}
		if isBarcode {
			e.enableBarcodeCompositePrune()
		}
	}
	return nil
}

// appendOwnedObjects 在资源不变的构建会话内复用校验结果，接收对象所有权
// 入参: ctx 取消Context, page 目标页, objects 无原文和标识的独立对象
// 返回: error 校验或取消错误
func (v *editorValidation) appendOwnedObjects(ctx context.Context, page int, objects []GraphicObject) error {
	e := v.Editor
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := e.page(page); err != nil {
		return err
	}
	if len(objects) == 0 {
		return nil
	}
	if err := e.prepareSourceIDs(); err != nil {
		return err
	}
	defer e.bindPageIndex(page)()
	for i, object := range objects {
		if err := ctx.Err(); err != nil {
			return err
		}
		if object.origin != nil || editorObjectID(object) != "" {
			return fmt.Errorf("owned objects must not have identifiers or original content")
		}
		prepared, err := v.prepareObject("", object)
		if err != nil {
			return err
		}
		objects[i] = prepared
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	prevRev := e.revision
	canKeepPrecollect := e.precollectedFontValid && e.precollectedFontRevision == prevRev && !e.materializingPending && e.source == nil && len(e.origins) == 0
	precollectOK := false
	if canKeepPrecollect {
		ok, err := e.collectPrecollectedObjects(ctx, objects)
		if err != nil {
			e.precollectedFontValid = false
			return err
		}
		precollectOK = ok
	}
	layers := copyEditorPage(e.pages[page]).Content.Layer
	target := 0
	if e.originalPage(page) {
		target = len(e.source.page(e.pages[page].ID).original.Content.Layer)
	}
	if target < len(layers) {
		target = len(layers) - 1
	}
	needLayer := target == len(layers) || layers[target].DrawParam != ""
	need := uint64(len(objects))
	if needLayer {
		need++
	}
	baseID, err := e.allocIDRange(need)
	if err != nil {
		e.precollectedFontValid = false
		return err
	}
	for i := range objects {
		id := formatUnitID(baseID + uint64(i) + 1)
		switch objects[i].Type {
		case "TextObject":
			objects[i].TextObject.ID = id
		case "PathObject":
			objects[i].PathObject.ID = id
		case "ImageObject":
			objects[i].ImageObject.ID = id
		case "CompositeObject":
			objects[i].CompositeObject.ID = id
		}
	}
	if needLayer {
		layerID := formatUnitID(baseID + uint64(len(objects)) + 1)
		if e.tempIDPrefix != "" {
			layerID = e.tempIDPrefix + layerID
		}
		layers = append(layers, Layer{ID: layerID, Type: "Body"})
		target = len(layers) - 1
	}
	if len(layers[target].Objects) == 0 {
		layers[target].Objects = objects[:len(objects):len(objects)]
	} else {
		layers[target].Objects = append(layers[target].Objects, objects...)
	}
	e.replacePreparedLayers(page, layers)
	if precollectOK {
		e.precollectedFontRevision = e.revision
	} else {
		e.precollectedFontValid = false
	}
	return nil
}
