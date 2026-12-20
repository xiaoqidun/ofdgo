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
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
)

// 条码编辑标引常量，正文落地为标准CompositeGraphicUnit与PathObject
const (
	barcodeTagType      = "OFDGo.Barcode"
	barcodeNamespace    = "https://ofdgo.aite.me/ns/barcode/1"
	barcodeTagFile      = "Tags/Barcode.xml"
	barcodeClipboardCap = 256
)

// 条码编辑内部错误与跨删贴剪贴板缓存
var (
	errNotBarcode         = errors.New("object is not an editable barcode")
	barcodeClipboardMu    sync.Mutex
	barcodeClipboard      = make(map[barcodeClipboardKey]barcodeMetadata)
	barcodeClipboardOrder []barcodeClipboardKey
)

// barcodeMetadata 持久化条码编码参数与复合资源内容摘要，不含字体资源引用
type barcodeMetadata struct {
	Version int            `json:"version"`
	Options BarcodeOptions `json:"options"`
	Digest  string         `json:"digest"`
}

// barcodeEntry 保存单条条码标引入口、作用域、对象标识及解析状态
type barcodeEntry struct {
	index    int
	scopeID  string
	objectID string
	metadata barcodeMetadata
	err      error
}

// barcodeIndex 保存当前文档全部条码标引的修订缓存索引
type barcodeIndex struct {
	source   *editorSource
	revision uint64
	remaps   map[string]int
	entries  map[string]barcodeEntry
	hasObj   map[string]bool
	pageHas  map[string]bool
	err      error
}

// barcodeMetadataItem 表示单条待批量写入聚合条码标引的记录
type barcodeMetadataItem struct {
	page    int
	scopeID string
	id      string
	payload []byte
}

// barcodeClipboardKey 按编辑器内存标识、文档身份、源对象标识与复合资源标识唯一索引条码剪贴快照
type barcodeClipboardKey struct {
	editorID   uint64
	doc        editorDocumentIdentity
	objectID   string
	resourceID string
}

// cloneBarcodeOptions 返回条码选项的独立副本
// 入参: options 原始条码选项
// 返回: BarcodeOptions 独立副本
func cloneBarcodeOptions(options BarcodeOptions) BarcodeOptions {
	out := options
	if options.QuietZone != nil {
		qz := *options.QuietZone
		out.QuietZone = &qz
	}
	return out
}

// barcodeValidBox 校验条码边界框坐标有限、尺寸为正且未超过安全上限
// 入参: box 目标边界框
// 返回: error 校验错误
func barcodeValidBox(box Box) error {
	if !finite(box.X) || !finite(box.Y) || !finite(box.W) || !finite(box.H) || !finite(box.X+box.W) || !finite(box.Y+box.H) || box.W <= 0 || box.H <= 0 {
		return fmt.Errorf("barcode bounds must be finite with positive dimensions")
	}
	if box.W > barcodeMaxDimension || box.H > barcodeMaxDimension {
		return fmt.Errorf("barcode bounds exceed maximum dimensions")
	}
	return nil
}

// parseBarcodeMetadata 解码并校验单条条码标引JSON
// 入参: text 原始JSON文本, meta 输出结构指针
// 返回: error 解码或字段校验错误
func parseBarcodeMetadata(text string, meta *barcodeMetadata) error {
	if err := json.Unmarshal([]byte(text), meta); err != nil {
		return err
	}
	if meta.Version != 1 || len(meta.Digest) != 64 {
		return fmt.Errorf("invalid barcode metadata version or digest")
	}
	norm, _, _, _, err := normalizeBarcodeOptions(meta.Options)
	if err != nil {
		return fmt.Errorf("invalid barcode metadata options: %w", err)
	}
	meta.Options = norm
	return nil
}

// barcodeMetadataFontSafe 核对条码标引JSON仅包含合法白名单字段且不含字体引用
// 入参: value 条码标引JSON文本
// 返回: bool 是否安全
func barcodeMetadataFontSafe(value string) bool {
	var meta barcodeMetadata
	decoder := json.NewDecoder(bytes.NewBufferString(value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&meta); err != nil {
		return false
	}
	if decoder.Decode(new(any)) != io.EOF || meta.Version != 1 || len(meta.Digest) != 64 {
		return false
	}
	_, _, _, _, err := normalizeBarcodeOptions(meta.Options)
	return err == nil
}

// barcodeEntryDirectText 提取XML Entry节点直接文本并完成实体反转义
// 入参: raw 完整标引XML字节, entryNode Entry节点
// 返回: string 反转义后的JSON文本, error 解码错误
func barcodeEntryDirectText(raw []byte, entryNode *editorXML) (string, error) {
	if entryNode.open == entryNode.end {
		return "", nil
	}
	decoder := xml.NewDecoder(bytes.NewReader(raw[entryNode.open:entryNode.close]))
	var b strings.Builder
	depth := 0
	for {
		tok, err := decoder.Token()
		if err == io.EOF {
			return b.String(), nil
		}
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 {
				b.Write(t)
			}
		}
	}
}

// barcodeInfoFromMeta 将条码标引元数据与边界框组装为导出BarcodeInfo
// 入参: id 对象标识, meta 条码元数据, bounds 对象边界框
// 返回: BarcodeInfo 条码信息
func barcodeInfoFromMeta(id string, meta barcodeMetadata, bounds Box) BarcodeInfo {
	return BarcodeInfo{
		ID:         id,
		Kind:       meta.Options.Kind,
		Content:    meta.Options.Content,
		ErrorLevel: meta.Options.ErrorLevel,
		ShowText:   meta.Options.ShowText,
		Foreground: meta.Options.Foreground,
		Background: meta.Options.Background,
		Bounds:     bounds,
	}
}

// InsertBarcode 在指定页面原子插入纯矢量条码复合对象并持久化OFDGo.Barcode标引
// 入参: page 零基页面索引, box 条码目标区域（毫米）, options 条码编码与外观参数
// 返回: string 条码复合对象标识, error 校验、编码或提交错误
func (e *Editor) InsertBarcode(page int, box Box, options BarcodeOptions) (string, error) {
	var id string
	err := e.Transaction(func(e *Editor) error {
		if _, err := e.page(page); err != nil {
			return err
		}
		if err := barcodeValidBox(box); err != nil {
			return err
		}
		defer e.bindPageIndex(page)()
		object, meta, err := e.prepareBarcode(box, options)
		if err != nil {
			return err
		}
		id, err = e.AddObject(page, object)
		if err != nil {
			return err
		}
		return e.putBarcodeMetadata(page, id, meta, -1)
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// UpdateBarcode 单事务原位更新条码内容、码制、样式或位置尺寸，保留对象标识与层级且不留孤立旧复合资源
// 入参: page 零基页面索引, id 条码对象标识, box 可选新边界框，为nil时保留原位置与旋转变换外框, options 新条码选项
// 返回: error 识别、编码或提交错误
func (e *Editor) UpdateBarcode(page int, id string, box *Box, options BarcodeOptions) error {
	return e.Transaction(func(e *Editor) error {
		if _, err := e.page(page); err != nil {
			return err
		}
		defer e.bindPageIndex(page)()
		old, entry, oldUnit, err := e.loadBarcodeObject(page, id)
		if err != nil {
			return err
		}
		updated := cloneEditorData(old)
		updated.origin = nil
		var next GraphicObject
		var meta barcodeMetadata
		if box != nil {
			if err := barcodeValidBox(*box); err != nil {
				return err
			}
			next, meta, err = e.prepareBarcode(*box, options)
			if err != nil {
				return err
			}
			updated.CompositeObject.ResourceID = next.CompositeObject.ResourceID
			updated.CompositeObject.Boundary = editorBoxString(*box)
			updated.CompositeObject.CTM = ""
		} else {
			w, h := oldUnit.Width, oldUnit.Height
			if !finite(w) || !finite(h) || w <= 0 || h <= 0 {
				origBox, bErr := creationBox(old.CompositeObject.Boundary)
				if bErr != nil {
					return bErr
				}
				w, h = origBox.W, origBox.H
			}
			next, meta, err = e.prepareBarcode(Box{W: w, H: h}, options)
			if err != nil {
				return err
			}
			updated.CompositeObject.ResourceID = next.CompositeObject.ResourceID
		}
		var nextOrigins map[string]*editorObjectOrigin
		if origin := e.objectOrigin(id); origin != nil {
			xmlData, xErr := editorObjectXML(updated)
			if xErr != nil {
				return xErr
			}
			xmlRoot, pErr := parseEditorXML(xmlData)
			if pErr != nil {
				return pErr
			}
			xmlRoot.parent = origin.node.parent
			nextOrigins = map[string]*editorObjectOrigin{
				id: {page: origin.page, data: xmlData, node: xmlRoot, object: updated},
			}
		}
		if err := e.updateObjectOrigins(page, []GraphicObject{updated}, true, nextOrigins); err != nil {
			return err
		}
		e.enableBarcodeCompositePrune()
		return e.putBarcodeMetadata(page, id, meta, entry.index)
	})
}

// Barcode 读取指定页面单个条码对象的完整配置与当前边界框
// 入参: page 零基页面索引, id 条码对象标识
// 返回: BarcodeInfo 条码信息, error 识别或校验错误
func (e *Editor) Barcode(page int, id string) (BarcodeInfo, error) {
	if _, err := e.page(page); err != nil {
		return BarcodeInfo{}, err
	}
	defer e.bindPageIndex(page)()
	object, entry, _, err := e.loadBarcodeObject(page, id)
	if err != nil {
		return BarcodeInfo{}, err
	}
	bounds, err := ParseBox(object.CompositeObject.Boundary)
	if err != nil {
		return BarcodeInfo{}, err
	}
	return barcodeInfoFromMeta(id, entry.metadata, bounds), nil
}

// PageBarcodes 单次解析条码标引索引并按绘制顺序返回整页全部有效条码详情，无条码页零加载短路
// 入参: page 零基页面索引
// 返回: []BarcodeInfo 页面条码列表, error 页面或标引读取错误
func (e *Editor) PageBarcodes(page int) ([]BarcodeInfo, error) {
	if e == nil {
		return nil, fmt.Errorf("editor is nil")
	}
	if page < 0 || page >= len(e.pages) {
		return nil, fmt.Errorf("page index %d out of range", page)
	}
	var content *PageContent
	if e.pendingImport != nil && !e.materializingPending {
		var err error
		content, err = e.page(page)
		if err != nil {
			return nil, err
		}
	}
	index := e.barcodeMetadataIndex()
	if index.err != nil {
		return nil, index.err
	}
	pageKey := editorResourceID(e.pages[page].ID)
	if len(index.entries) == 0 || pageKey == "" || !index.pageHas[pageKey] {
		return nil, nil
	}
	if content == nil {
		var err error
		content, err = e.page(page)
		if err != nil {
			return nil, err
		}
	}
	defer e.bindPageIndex(page)()
	var result []BarcodeInfo
	for drawOrder := range 3 {
		for layerIdx := range content.Content.Layer {
			layer := &content.Content.Layer[layerIdx]
			if layerOrder(layer.Type) != drawOrder {
				continue
			}
			for objIdx := range layer.Objects {
				object := layer.Objects[objIdx]
				if object.Type != "CompositeObject" || object.CompositeObject == nil {
					continue
				}
				id := object.CompositeObject.ID
				entry, ok := index.entries[pageKey+"/"+editorResourceID(id)]
				if !ok || entry.err != nil {
					continue
				}
				if _, vErr := e.verifyBarcodeObject(object, entry); vErr != nil {
					continue
				}
				bounds, bErr := ParseBox(object.CompositeObject.Boundary)
				if bErr != nil {
					continue
				}
				result = append(result, barcodeInfoFromMeta(id, entry.metadata, bounds))
			}
		}
	}
	return result, nil
}

// enableBarcodeCompositePrune 启用保存期未引用复合矢量资源裁剪并同步支持撤销与重做
func (e *Editor) enableBarcodeCompositePrune() {
	if !e.pruneComposites {
		if change := e.recordChange(); change != nil {
			change.undo = func(ed *Editor) { ed.pruneComposites = false }
			change.redo = func(ed *Editor) { ed.pruneComposites = true }
		}
		e.pruneComposites = true
	}
}

// prepareBarcode 生成条码纯矢量CompositeGraphicUnit资源与对应元数据
// 入参: box 目标边界框, options 条码选项
// 返回: GraphicObject 复合对象, barcodeMetadata 持久化元数据, error 编码或资源错误
func (e *Editor) prepareBarcode(box Box, options BarcodeOptions) (GraphicObject, barcodeMetadata, error) {
	vec, norm, err := buildBarcodeVector(options, box.W, box.H)
	if err != nil {
		return GraphicObject{}, barcodeMetadata{}, err
	}
	if err := e.prepareSourceIDs(); err != nil {
		return GraphicObject{}, barcodeMetadata{}, err
	}
	localBox := editorBoxString(Box{W: box.W, H: box.H})
	objects := make([]GraphicObject, 0, 3)
	if vec.hasBG {
		bgColor, err := e.RGBColor(vec.bg)
		if err != nil {
			return GraphicObject{}, barcodeMetadata{}, err
		}
		fillTrue, strokeFalse := true, false
		wStr, hStr := ofdNumber(box.W), ofdNumber(box.H)
		objects = append(objects, GraphicObject{
			Type: "PathObject",
			PathObject: &PathObject{
				Boundary:        localBox,
				Fill:            &fillTrue,
				Stroke:          &strokeFalse,
				FillColor:       bgColor,
				AbbreviatedData: "M 0 0 L " + wStr + " 0 L " + wStr + " " + hStr + " L 0 " + hStr + " C",
			},
		})
	}
	if len(vec.rects) > 0 {
		fgColor, err := e.RGBColor(vec.fg)
		if err != nil {
			return GraphicObject{}, barcodeMetadata{}, err
		}
		fillTrue, strokeFalse := true, false
		var b strings.Builder
		b.Grow(len(vec.rects) * 28)
		barcodeWriteRectsPath(&b, vec.rects, 'C')
		objects = append(objects, GraphicObject{
			Type: "PathObject",
			PathObject: &PathObject{
				Boundary:        localBox,
				Fill:            &fillTrue,
				Stroke:          &strokeFalse,
				FillColor:       fgColor,
				AbbreviatedData: b.String(),
			},
		})
	}
	if len(vec.strokes) > 0 {
		fgColor, err := e.RGBColor(vec.fg)
		if err != nil {
			return GraphicObject{}, barcodeMetadata{}, err
		}
		fillFalse, strokeTrue := false, true
		var b strings.Builder
		b.Grow(len(vec.strokes) * 24)
		barcodeWriteStrokesPath(&b, vec.strokes)
		objects = append(objects, GraphicObject{
			Type: "PathObject",
			PathObject: &PathObject{
				Boundary:        localBox,
				Fill:            &fillFalse,
				Stroke:          &strokeTrue,
				StrokeColor:     (*StrokeColor)(fgColor),
				LineWidth:       vec.strokeWidth,
				LineWidthSet:    true,
				Cap:             "Round",
				Join:            "Round",
				AbbreviatedData: b.String(),
			},
		})
	}
	resID, err := e.addOwnedVector(context.Background(), objects, box.W, box.H)
	if err != nil {
		return GraphicObject{}, barcodeMetadata{}, err
	}
	unit, err := e.compositeDefinition(resID)
	if err != nil {
		return GraphicObject{}, barcodeMetadata{}, err
	}
	if unit == nil || unit.unit == nil {
		return GraphicObject{}, barcodeMetadata{}, fmt.Errorf("barcode composite resource %q is empty", resID)
	}
	meta := barcodeMetadata{
		Version: 1,
		Options: norm,
		Digest:  richTextDigest(unit.unit.Objects),
	}
	object := GraphicObject{
		Type: "CompositeObject",
		CompositeObject: &CompositeObject{
			Boundary:   editorBoxString(box),
			ResourceID: resID,
		},
	}
	return object, meta, nil
}

// barcodeMetadataIndex 按来源和修订缓存当前文档全部OFDGo.Barcode标引并回放未物化编号迁移
// 返回: *barcodeIndex 条码标引索引
func (e *Editor) barcodeMetadataIndex() *barcodeIndex {
	if index := e.barcodeIndex; index != nil && index.source == e.source && index.revision == e.revision {
		valid := len(index.remaps) == len(e.structureRemaps)
		for page, remaps := range e.structureRemaps {
			valid = valid && index.remaps[page] == len(remaps)
		}
		if valid {
			return index
		}
	}
	index := &barcodeIndex{
		source:   e.source,
		revision: e.revision,
		remaps:   e.structureRemapStarts(),
		entries:  make(map[string]barcodeEntry),
		hasObj:   make(map[string]bool),
		pageHas:  make(map[string]bool),
	}
	e.barcodeIndex = index
	if e.source == nil {
		return index
	}
	ctx := context.Background()
	tags, err := e.source.reader.CustomTagsContext(ctx)
	if err != nil {
		index.err = err
		return index
	}
	for i, tag := range tags {
		if tag.TypeID != barcodeTagType || tag.NameSpace != barcodeNamespace {
			continue
		}
		raw, err := e.source.reader.readFileViewContext(ctx, e.source.reader.ResPath(tag.FileLoc))
		if err != nil {
			index.err = fmt.Errorf("barcode metadata: %w", err)
			return index
		}
		root, err := parseEditorXMLContext(ctx, raw)
		if err != nil {
			index.err = fmt.Errorf("barcode metadata: %w", err)
			return index
		}
		if root.name.Local != "Barcode" || root.name.Space != barcodeNamespace {
			continue
		}
		for _, item := range root.children {
			entry := barcodeEntry{index: i}
			if item.name.Local != "Entry" || item.name.Space != barcodeNamespace {
				entry.err = fmt.Errorf("invalid barcode metadata entry")
			} else if text, tErr := barcodeEntryDirectText(raw, item); tErr != nil {
				entry.err = tErr
			} else {
				entry.err = parseBarcodeMetadata(text, &entry.metadata)
			}
			for _, child := range item.children {
				if child.name.Local != "ObjectRef" || child.name.Space != barcodeNamespace {
					continue
				}
				pageID := child.attr("PageRef")
				pageKey := editorResourceID(pageID)
				for _, id := range structureObjectIDs(editorImportText(raw, child)) {
					objKey := editorResourceID(id)
					if pageKey == "" || objKey == "" {
						continue
					}
					key := pageKey + "/" + objKey
					cur := entry
					cur.scopeID = pageID
					cur.objectID = id
					if _, exists := index.entries[key]; exists {
						cur.err = fmt.Errorf("ambiguous barcode metadata")
					}
					index.entries[key] = cur
					index.hasObj[objKey] = true
					index.pageHas[pageKey] = true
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
							cur := entry
							cur.objectID = to
							index.entries[page+"/"+to] = cur
							if to != "" {
								index.hasObj[to] = true
							}
							if page != "" {
								index.pageHas[page] = true
							}
						}
					}
				}
			}
		}
	}
	return index
}

// barcodeEntry 从当前文档条码标引缓存定位指定页或绑定模板内的对象条目
// 入参: page 零基页面索引, id 对象标识
// 返回: barcodeEntry 标引入口, error 缺失或损坏错误
func (e *Editor) barcodeEntry(page int, id string) (barcodeEntry, error) {
	if page < 0 || page >= len(e.pages) {
		return barcodeEntry{}, errNotBarcode
	}
	index := e.barcodeMetadataIndex()
	if index.err != nil {
		return barcodeEntry{}, index.err
	}
	if len(index.entries) == 0 {
		return barcodeEntry{}, errNotBarcode
	}
	objKey := editorResourceID(id)
	if objKey == "" || !index.hasObj[objKey] {
		return barcodeEntry{}, errNotBarcode
	}
	if entry, ok := index.entries[editorResourceID(e.pages[page].ID)+"/"+objKey]; ok {
		return entry, entry.err
	}
	if len(e.pages[page].Template) > 0 {
		roots := make([]string, 0, len(e.pages[page].Template))
		for _, ref := range e.pages[page].Template {
			if ref.TemplateID != "" {
				roots = append(roots, ref.TemplateID)
			}
		}
		for _, scopeKey := range e.tableTemplateTreeKeys(roots) {
			if entry, ok := index.entries[scopeKey+"/"+objKey]; ok {
				return entry, entry.err
			}
		}
	}
	return barcodeEntry{}, errNotBarcode
}

// loadBarcodeObject 定位条码复合对象并核验标引元数据与复合单元摘要
// 入参: page 零基页面索引, id 对象标识
// 返回: GraphicObject 复合对象, barcodeEntry 标引入口, *CompositeGraphicUnit 复合资源, error 识别或校验错误
func (e *Editor) loadBarcodeObject(page int, id string) (GraphicObject, barcodeEntry, *CompositeGraphicUnit, error) {
	layer, idx, err := e.findObject(page, id)
	if err != nil {
		return GraphicObject{}, barcodeEntry{}, nil, err
	}
	raw := layer.Objects[idx]
	if raw.Type != "CompositeObject" || raw.CompositeObject == nil {
		return GraphicObject{}, barcodeEntry{}, nil, errNotBarcode
	}
	index := e.barcodeMetadataIndex()
	if index.err != nil {
		return GraphicObject{}, barcodeEntry{}, nil, index.err
	}
	entry, ok := index.entries[editorResourceID(e.pages[page].ID)+"/"+editorResourceID(id)]
	if !ok {
		return GraphicObject{}, barcodeEntry{}, nil, errNotBarcode
	}
	if entry.err != nil {
		return GraphicObject{}, barcodeEntry{}, nil, entry.err
	}
	object, err := cloneEditorObject(raw)
	if err != nil {
		return GraphicObject{}, barcodeEntry{}, nil, err
	}
	object.origin = e.objectOrigin(id)
	unit, err := e.verifyBarcodeObject(object, entry)
	if err != nil {
		return GraphicObject{}, barcodeEntry{}, nil, err
	}
	return object, entry, unit, nil
}

// verifyBarcodeObject 核验复合对象底层复合资源存在且内容摘要与标引一致
// 入参: object 复合对象, entry 条码标引入口
// 返回: *CompositeGraphicUnit 底层复合单元, error 校验错误
func (e *Editor) verifyBarcodeObject(object GraphicObject, entry barcodeEntry) (*CompositeGraphicUnit, error) {
	if object.Type != "CompositeObject" || object.CompositeObject == nil {
		return nil, errNotBarcode
	}
	def, err := e.compositeDefinition(object.CompositeObject.ResourceID)
	if err != nil {
		return nil, fmt.Errorf("barcode resource: %w", err)
	}
	if def == nil || def.unit == nil {
		return nil, fmt.Errorf("barcode resource %q is empty", object.CompositeObject.ResourceID)
	}
	if richTextDigest(def.unit.Objects) != entry.metadata.Digest {
		return nil, fmt.Errorf("barcode content no longer matches its editing metadata")
	}
	return def.unit, nil
}

// putBarcodeMetadata 添加或原位替换单条条码聚合标引记录
// 入参: page 零基页面索引, id 对象标识, meta 条码元数据, index 原标引入口序号或-1
// 返回: error 编码或提交错误
func (e *Editor) putBarcodeMetadata(page int, id string, meta barcodeMetadata, index int) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	pageID := e.pages[page].ID
	if index >= 0 && e.source != nil {
		fragment, err := encodeRichTextEntryFragment(pageID, id, data)
		if err != nil {
			return err
		}
		targets := map[string]bool{editorResourceID(id): true}
		if handled, err := e.mutateBarcodeAggregateMetadata(context.Background(), page, targets, pageID, editorResourceID(id), index, fragment); err != nil || handled {
			return err
		}
	}
	return e.appendBarcodeAggregateMetadataBatch(context.Background(), page, []barcodeMetadataItem{{page: page, id: id, payload: data}})
}

// putBarcodeMetadataBatch 批量写入多条条码标引条目，支持模板作用域并按作用域对象键去重
// 入参: ctx 取消Context, page 目标零基页面索引, items 待写入条目列表
// 返回: error 取消、编码或提交错误
func (e *Editor) putBarcodeMetadataBatch(ctx context.Context, page int, items []barcodeMetadataItem) error {
	if len(items) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	index := e.barcodeMetadataIndex()
	if index.err != nil {
		return index.err
	}
	dedupPos := make(map[string]int, len(items))
	deduped := make([]barcodeMetadataItem, 0, len(items))
	var removeByIndex map[int]map[string]map[string]bool
	for _, item := range items {
		scopeID := item.scopeID
		if scopeID == "" {
			itemPage := page
			if itemPage < 0 {
				itemPage = item.page
			}
			if itemPage < 0 || itemPage >= len(e.pages) {
				return fmt.Errorf("page index %d out of range", itemPage)
			}
			scopeID = e.pages[itemPage].ID
		}
		scopeKey := editorResourceID(scopeID)
		objKey := editorResourceID(item.id)
		refKey := scopeKey + "/" + objKey
		if pos, exists := dedupPos[refKey]; exists {
			deduped[pos] = item
		} else {
			dedupPos[refKey] = len(deduped)
			deduped = append(deduped, item)
		}
		if entry, ok := index.entries[refKey]; ok {
			if removeByIndex == nil {
				removeByIndex = make(map[int]map[string]map[string]bool)
			}
			if removeByIndex[entry.index] == nil {
				removeByIndex[entry.index] = make(map[string]map[string]bool)
			}
			if removeByIndex[entry.index][scopeKey] == nil {
				removeByIndex[entry.index][scopeKey] = make(map[string]bool)
			}
			removeByIndex[entry.index][scopeKey][objKey] = true
			if key := editorResourceID(entry.objectID); key != "" {
				removeByIndex[entry.index][scopeKey][key] = true
			}
		}
	}
	for _, tagIdx := range slices.Backward(slices.Sorted(maps.Keys(removeByIndex))) {
		for _, scopeKey := range slices.Sorted(maps.Keys(removeByIndex[tagIdx])) {
			if _, err := e.mutateBarcodeAggregateMetadataScope(ctx, page, scopeKey, removeByIndex[tagIdx][scopeKey], "", "", tagIdx, nil); err != nil {
				return err
			}
		}
	}
	return e.appendBarcodeAggregateMetadataBatch(ctx, page, deduped)
}

// findBarcodeAggregateTag 查找当前文档独占的OFDGo.Barcode聚合标引文件
// 入参: ctx 取消Context, base 当前包快照
// 返回: string 标引包内路径, int 标引入口序号, bool 是否找到, error 读取或取消错误
func (e *Editor) findBarcodeAggregateTag(ctx context.Context, base *editorSource) (string, int, bool, error) {
	tags, err := base.reader.CustomTagsContext(ctx)
	if err != nil {
		return "", -1, false, err
	}
	for i, tag := range tags {
		if tag.TypeID != barcodeTagType || tag.NameSpace != barcodeNamespace || tag.SchemaLoc != "" {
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
		if parseErr != nil || root.name.Local != "Barcode" || root.name.Space != barcodeNamespace {
			continue
		}
		return name, i, true, nil
	}
	return "", -1, false, nil
}

// appendBarcodeAggregateMetadataBatch 将多条条码语义合并追加到OFDGo.Barcode标引文件
// 入参: ctx 取消Context, page 零基页面索引, items 待追加条目列表
// 返回: error 编码、读取或提交错误
func (e *Editor) appendBarcodeAggregateMetadataBatch(ctx context.Context, page int, items []barcodeMetadataItem) error {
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
	objects := make(map[string]map[string]bool)
	var fragBuf bytes.Buffer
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
		fragment, err := encodeRichTextEntryFragment(pageID, item.id, item.payload)
		if err != nil {
			return err
		}
		fragBuf.Write(fragment)
	}
	fragments := fragBuf.Bytes()
	tagPath, tagIndex, found, err := e.findBarcodeAggregateTag(ctx, base)
	if err != nil {
		return err
	}
	if found {
		existing, err := e.readStructureTagMaterialized(ctx, base, tagIndex, tagPath)
		if err != nil {
			return err
		}
		updated, ok := appendNamespacedXMLBeforeClosing(existing, "Barcode", barcodeNamespace, fragments)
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
		e.invalidateCustomTagsCache()
		return nil
	}
	var docBuf bytes.Buffer
	docBuf.Grow(len(xml.Header) + len(barcodeNamespace) + len(fragments) + 48)
	docBuf.WriteString(xml.Header)
	docBuf.WriteString(`<Barcode xmlns="`)
	docBuf.WriteString(barcodeNamespace)
	docBuf.WriteString(`">`)
	docBuf.Write(fragments)
	docBuf.WriteString("</Barcode>")
	tagData := docBuf.Bytes()
	filePath := packageAvailableName(base.reader, nil, e.packageName(barcodeTagFile))
	tag := CustomTag{TypeID: barcodeTagType, NameSpace: barcodeNamespace, FileLoc: "/" + filePath}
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
	if err := e.commitStructurePartsPageContext(ctx, base, parts, objects, len(entries), scopePage, false); err != nil {
		return err
	}
	e.invalidateCustomTagsCache()
	return nil
}

// mutateBarcodeAggregateMetadata 原位替换或移除当前页聚合条码标引文件中的目标条目，无剩余条目时清理入口
// 入参: ctx 取消Context, page 零基页面索引, targets 规范化对象标识集合, writeScopeID 写入页标识, writeObjKey 写入对象标识, index 标引入口序号, fragment 新Entry片段，nil表示删除
// 返回: bool 是否命中并处理, error 读取、隔离或提交错误
func (e *Editor) mutateBarcodeAggregateMetadata(ctx context.Context, page int, targets map[string]bool, writeScopeID, writeObjKey string, index int, fragment []byte) (bool, error) {
	if page < 0 || page >= len(e.pages) {
		return false, nil
	}
	return e.mutateBarcodeAggregateMetadataScope(ctx, page, editorResourceID(e.pages[page].ID), targets, writeScopeID, writeObjKey, index, fragment)
}

// mutateBarcodeAggregateMetadataScope 按指定作用域键原位替换或移除聚合条码标引文件中的目标条目
// 入参: ctx 取消Context, page 零基页面索引, pageKey 规范化作用域标识, targets 规范化对象标识集合, writeScopeID 写入页标识, writeObjKey 写入对象标识, index 标引入口序号, fragment 新Entry片段，nil表示删除
// 返回: bool 是否命中并处理, error 读取、隔离或提交错误
func (e *Editor) mutateBarcodeAggregateMetadataScope(ctx context.Context, page int, pageKey string, targets map[string]bool, writeScopeID, writeObjKey string, index int, fragment []byte) (bool, error) {
	if e.source == nil || pageKey == "" || len(targets) == 0 {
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
		if entryNode.name.Local != "Entry" || entryNode.name.Space != barcodeNamespace {
			continue
		}
		var refPatches []editorXMLPatch
		hasTarget, hasOther := false, false
		for _, child := range entryNode.children {
			if child.name.Local != "ObjectRef" || child.name.Space != barcodeNamespace {
				continue
			}
			refPage := editorResourceID(child.attr("PageRef"))
			ids := structureObjectIDs(editorImportText(raw, child))
			var kept []string
			changed := false
			for _, objID := range ids {
				if refPage == pageKey && targets[editorResourceID(objID)] {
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
	name, err = e.isolateSharedTagFile(ctx, tags, index, name, barcodeTagFile, parts)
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
	if err := e.commitStructurePartsPageContext(ctx, e.source, parts, objects, index, page, true); err != nil {
		return true, err
	}
	e.invalidateCustomTagsCache()
	return true, nil
}

// captureBarcodeClipboard 在提取对象快照时缓存条码语义，确保删除源对象后仍可粘贴保留标引
// 入参: page 零基页面索引, object 图形对象快照
func (e *Editor) captureBarcodeClipboard(page int, object GraphicObject) {
	if object.Type != "CompositeObject" || object.CompositeObject == nil || e.source == nil {
		return
	}
	index := e.barcodeMetadataIndex()
	if index.err != nil || len(index.entries) == 0 {
		return
	}
	id := editorObjectID(object)
	entry, ok := index.entries[editorResourceID(e.pages[page].ID)+"/"+editorResourceID(id)]
	if !ok || entry.err != nil {
		return
	}
	if _, err := e.verifyBarcodeObject(object, entry); err != nil {
		return
	}
	key := barcodeClipboardKey{
		editorID:   e.ensureMemoryID(),
		doc:        e.documentIdentity(),
		objectID:   editorResourceID(id),
		resourceID: editorResourceID(object.CompositeObject.ResourceID),
	}
	meta := barcodeMetadata{
		Version: entry.metadata.Version,
		Options: cloneBarcodeOptions(entry.metadata.Options),
		Digest:  entry.metadata.Digest,
	}
	barcodeClipboardMu.Lock()
	defer barcodeClipboardMu.Unlock()
	if _, exists := barcodeClipboard[key]; !exists {
		if len(barcodeClipboardOrder) >= barcodeClipboardCap {
			delete(barcodeClipboard, barcodeClipboardOrder[0])
			barcodeClipboardOrder = barcodeClipboardOrder[1:]
		}
		barcodeClipboardOrder = append(barcodeClipboardOrder, key)
	}
	barcodeClipboard[key] = meta
}

// copiedBarcodeMetadata 收集待复制对象快照关联的OFDGo.Barcode元数据，忽略外部文档同号对象
// 入参: objects 待复制图形对象切片
// 返回: map[int]barcodeMetadata 按输入下标索引的条码元数据, error 损坏诊断
func (e *Editor) copiedBarcodeMetadata(objects []GraphicObject) (map[int]barcodeMetadata, error) {
	result := make(map[int]barcodeMetadata)
	var index *barcodeIndex
	editorID := e.ensureMemoryID()
	docID := e.documentIdentity()
	for i, object := range objects {
		if object.Type != "CompositeObject" || object.CompositeObject == nil {
			continue
		}
		if object.origin != nil && e.snapshotOrigin(object) == nil {
			continue
		}
		if index == nil {
			index = e.barcodeMetadataIndex()
			if index.err != nil {
				return nil, index.err
			}
		}
		objKey := editorResourceID(editorObjectID(object))
		matched := false
		if objKey != "" && index.hasObj[objKey] {
			for page := range e.pages {
				refKey := editorResourceID(e.pages[page].ID) + "/" + objKey
				entry, ok := index.entries[refKey]
				if !ok {
					continue
				}
				if entry.err != nil {
					return nil, entry.err
				}
				if _, err := e.verifyBarcodeObject(object, entry); err != nil {
					continue
				}
				result[i] = barcodeMetadata{
					Version: entry.metadata.Version,
					Options: cloneBarcodeOptions(entry.metadata.Options),
					Digest:  entry.metadata.Digest,
				}
				matched = true
				break
			}
		}
		if !matched && objKey != "" {
			key := barcodeClipboardKey{
				editorID:   editorID,
				doc:        docID,
				objectID:   objKey,
				resourceID: editorResourceID(object.CompositeObject.ResourceID),
			}
			barcodeClipboardMu.Lock()
			meta, ok := barcodeClipboard[key]
			barcodeClipboardMu.Unlock()
			if ok {
				if def, err := e.compositeDefinition(object.CompositeObject.ResourceID); err == nil && def != nil && def.unit != nil && richTextDigest(def.unit.Objects) == meta.Digest {
					result[i] = barcodeMetadata{
						Version: meta.Version,
						Options: cloneBarcodeOptions(meta.Options),
						Digest:  meta.Digest,
					}
				}
			}
		}
	}
	return result, nil
}

// prepareBarcodeMetadataItem 结合新复制的复合资源重算内容摘要并编码为待写条码标引记录
// 入参: page 目标零基页面索引, object 新复制复合对象, meta 源条码元数据
// 返回: barcodeMetadataItem 待写条目, error 资源读取或编码错误
func (e *Editor) prepareBarcodeMetadataItem(page int, object GraphicObject, meta barcodeMetadata) (barcodeMetadataItem, error) {
	if object.Type != "CompositeObject" || object.CompositeObject == nil {
		return barcodeMetadataItem{}, errNotBarcode
	}
	def, err := e.compositeDefinition(object.CompositeObject.ResourceID)
	if err != nil {
		return barcodeMetadataItem{}, fmt.Errorf("barcode resource: %w", err)
	}
	if def == nil || def.unit == nil {
		return barcodeMetadataItem{}, fmt.Errorf("barcode resource %q is empty", object.CompositeObject.ResourceID)
	}
	copied := barcodeMetadata{
		Version: 1,
		Options: cloneBarcodeOptions(meta.Options),
		Digest:  richTextDigest(def.unit.Objects),
	}
	payload, err := json.Marshal(copied)
	if err != nil {
		return barcodeMetadataItem{}, err
	}
	return barcodeMetadataItem{page: page, id: editorObjectID(object), payload: payload}, nil
}

// cleanupCompositeBarcodeMetadata 清理模板作用域内被删除或解组对象关联的条码标引并启用复合资源裁剪
// 入参: page 零基页面索引, path 父路径, ids 受影响的图元标识列表
// 返回: error 标引编辑或删除错误
func (e *Editor) cleanupCompositeBarcodeMetadata(page int, path ObjectPath, ids []string) error {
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
	index := e.barcodeMetadataIndex()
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
			links, lErr := structureRemapLinks(ctx, remaps)
			if lErr != nil {
				return lErr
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
			e.enableBarcodeCompositePrune()
			continue
		}
		if bytes.Equal(data, updated) {
			continue
		}
		parts := make(map[string][]byte)
		name, err = e.isolateSharedTagFile(ctx, tags, tagIdx, name, barcodeTagFile, parts)
		if err != nil {
			return err
		}
		parts[name] = updated
		if err := e.commitAnnotationPartsContext(ctx, e.source, parts); err != nil {
			return err
		}
		e.invalidateCustomTagsCache()
		e.enableBarcodeCompositePrune()
	}
	return nil
}

// captureBarcodeSnapshot 仅递归捕获对象树内的条码标引快照，用于跨文档迁移
// 入参: page 零基页面索引, object 根图形对象
// 返回: *richTextSnapshot 仅含条码语义的快照, error 校验或资源错误
func (e *Editor) captureBarcodeSnapshot(page int, object GraphicObject) (*richTextSnapshot, error) {
	if object.Type != "CompositeObject" || object.CompositeObject == nil {
		return nil, nil
	}
	index := e.barcodeMetadataIndex()
	if index.err != nil {
		return nil, index.err
	}
	if len(index.entries) == 0 {
		return nil, nil
	}
	active := make(map[string]bool)
	var capture func(GraphicObject) (*richTextSnapshot, error)
	capture = func(object GraphicObject) (*richTextSnapshot, error) {
		if object.Type != "CompositeObject" || object.CompositeObject == nil {
			return nil, nil
		}
		entry, err := e.barcodeEntry(page, editorObjectID(object))
		if err == nil {
			if _, vErr := e.verifyBarcodeObject(object, entry); vErr != nil {
				return nil, vErr
			}
			meta := barcodeMetadata{
				Version: entry.metadata.Version,
				Options: cloneBarcodeOptions(entry.metadata.Options),
				Digest:  entry.metadata.Digest,
			}
			return &richTextSnapshot{barcode: &meta}, nil
		}
		if !errors.Is(err, errNotBarcode) {
			return nil, err
		}
		resID := object.CompositeObject.ResourceID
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

// captureBarcodeSnapshotObjects 捕获对象列表内的条码标引快照
// 入参: page 零基页面索引, objects 图形对象列表
// 返回: *richTextSnapshot 仅含条码语义的快照, error 校验或资源错误
func (e *Editor) captureBarcodeSnapshotObjects(page int, objects []GraphicObject) (*richTextSnapshot, error) {
	index := e.barcodeMetadataIndex()
	if index.err != nil {
		return nil, index.err
	}
	if len(index.entries) == 0 {
		return nil, nil
	}
	var snapshot *richTextSnapshot
	for i, child := range objects {
		value, err := e.captureBarcodeSnapshot(page, child)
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

// collectBarcodeSnapshotItems 递归遍历复制后的组合对象树并收集全部条码待写标引条目
// 入参: page 目标零基页面索引, object 复制后的目标对象, snapshot 来源编辑快照, items 待写条目切片指针
// 返回: error 结构不一致或资源错误
func (e *Editor) collectBarcodeSnapshotItems(page int, object GraphicObject, snapshot *richTextSnapshot, items *[]barcodeMetadataItem) error {
	if snapshot == nil {
		return nil
	}
	if snapshot.barcode != nil {
		item, err := e.prepareBarcodeMetadataItem(page, object, *snapshot.barcode)
		if err != nil {
			return err
		}
		*items = append(*items, item)
		return nil
	}
	if object.Type != "CompositeObject" || object.CompositeObject == nil {
		if len(snapshot.children) != 0 {
			return fmt.Errorf("copied composite structure differs")
		}
		return nil
	}
	resID := object.CompositeObject.ResourceID
	if resID == "" {
		if len(snapshot.children) != 0 {
			return fmt.Errorf("copied composite structure differs")
		}
		return nil
	}
	definition, err := e.compositeDefinition(resID)
	if err != nil {
		return err
	}
	if definition == nil || definition.unit == nil {
		if len(snapshot.children) != 0 {
			return fmt.Errorf("copied composite structure differs")
		}
		return nil
	}
	i, count := 0, 0
	for child := range definition.unit.objects() {
		if value := snapshot.children[i]; value != nil {
			if err := e.collectBarcodeSnapshotItems(page, child, value, items); err != nil {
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

// collectBarcodeSnapshotItemsObjects 递归遍历对象列表并收集全部条码待写标引条目
// 入参: page 目标零基页面索引, objects 目标图形对象列表, snapshot 来源编辑快照, items 待写条目切片指针
// 返回: error 结构不一致或资源错误
func (e *Editor) collectBarcodeSnapshotItemsObjects(page int, objects []GraphicObject, snapshot *richTextSnapshot, items *[]barcodeMetadataItem) error {
	if snapshot == nil {
		return nil
	}
	count := 0
	for i, child := range objects {
		if value := snapshot.children[i]; value != nil {
			if err := e.collectBarcodeSnapshotItems(page, child, value, items); err != nil {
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

// copyBarcodeMetadata 在同文档或跨文档复制粘贴时递归迁移顶层、组合及注解中的条码标引并批量写入
// 入参: ctx 取消Context, source 来源编辑器, sourcePage 来源页索引, ids 来源正文标识, annotations 来源注解标识, page 目标页索引, copied 目标正文标识, copiedNotes 目标注解标识
// 返回: error 读取、结构校验或批量写入错误
func (e *Editor) copyBarcodeMetadata(ctx context.Context, source *Editor, sourcePage int, ids, annotations []string, page int, copied, copiedNotes []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	metadata := source.barcodeMetadataIndex()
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
			snapshot, err := source.captureBarcodeSnapshot(sourcePage, srcLayer.Objects[srcIdx])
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
			snapshot, err := source.captureBarcodeSnapshotObjects(sourcePage, before.Appearance.Objects)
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
	var items []barcodeMetadataItem
	for _, entry := range capturedObjects {
		if err := ctx.Err(); err != nil {
			return err
		}
		dstLayer, dstIdx, err := e.findObject(page, entry.dstID)
		if err != nil {
			return err
		}
		if err := e.collectBarcodeSnapshotItems(page, dstLayer.Objects[dstIdx], entry.snapshot, &items); err != nil {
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
		if err := e.collectBarcodeSnapshotItemsObjects(page, after.Appearance.Objects, entry.snapshot, &items); err != nil {
			return err
		}
	}
	return e.putBarcodeMetadataBatch(ctx, page, items)
}
