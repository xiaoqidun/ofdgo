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
	"crypto/sha256"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"image"
	"maps"
	"path"
	"slices"
	"strings"
)

// TemplateReference 普通页面的模板引用，保留原始模板标识及绑定层次
// PageIndex为当前文档的零基页面索引，PageID为页面标识；ZOrder为空表示沿用模板默认层次
type TemplateReference struct {
	PageIndex int
	PageID    string
	Template
}

// editorTemplateObjectKey 区分跨页相同静态对象的归一化签名与页面尺寸层次
type editorTemplateObjectKey struct {
	pageArea PageArea
	zOrder   string
	digest   [32]byte
}

// editorTemplateBatch 聚合同一页面集合上连续剥离的多个静态前缀或后缀对象
type editorTemplateBatch struct {
	area    PageArea
	zOrder  string
	head    bool
	pages   []int
	objects []GraphicObject
}

// editorTemplateOrder 将省略的模板默认层次规范化为Background
// 入参: value 原始层次
// 返回: string 有效默认层次
func editorTemplateOrder(value string) string {
	if value == "" {
		return "Background"
	}
	return value
}

// validEditorTemplateOrder 校验模板前景背景枚举及未指定状态
// 入参: value 层次值
// 返回: bool 是否有效
func validEditorTemplateOrder(value string) bool {
	return value == "" || value == "Background" || value == "Foreground"
}

// editorTemplateDefinition 查找当前阅读器中的唯一模板定义，拒绝缺失及歧义标识
// 入参: reader 当前阅读器, id 模板标识
// 返回: TemplatePage 定义副本, error 文档或标识错误
func editorTemplateDefinition(reader *Reader, id string) (TemplatePage, error) {
	return editorTemplateDefinitionContext(context.Background(), reader, id)
}

// editorTemplateDefinitionContext 按Context取消查找当前阅读器中的唯一模板定义，拒绝缺失及歧义标识
// 入参: ctx 取消Context, reader 当前阅读器, id 模板标识
// 返回: TemplatePage 定义副本, error 文档、标识或取消错误
func editorTemplateDefinitionContext(ctx context.Context, reader *Reader, id string) (TemplatePage, error) {
	doc, err := reader.docContext(ctx)
	if err != nil {
		return TemplatePage{}, err
	}
	var result TemplatePage
	for _, item := range doc.CommonData.TemplatePage {
		if sameResourceID(item.ID, id) {
			if result.ID != "" {
				return TemplatePage{}, fmt.Errorf("ambiguous template ID %q", id)
			}
			result = item
		}
	}
	if result.ID == "" {
		return result, fmt.Errorf("template %q not found", id)
	}
	return result, nil
}

// editorStaticTemplateObject 检查对象是否允许提升为静态模板对象，并返回清空ID后的签名摘要
// 入参: ctx 取消Context, obj 图形对象, boundIDs 绑定逻辑结构树的对象标识集合
// 返回: [32]byte 归一化内容摘要, bool 是否允许提升, error 编码或取消错误
func editorStaticTemplateObject(ctx context.Context, obj GraphicObject, boundIDs map[string]bool) ([32]byte, bool, error) {
	switch obj.Type {
	case "PathObject":
		if len(obj.PathObject.Actions) != 0 || boundIDs[obj.PathObject.ID] {
			return [32]byte{}, false, nil
		}
		copied := *obj.PathObject
		copied.ID = ""
		obj.PathObject = &copied
	case "TextObject":
		if len(obj.TextObject.Actions) != 0 || boundIDs[obj.TextObject.ID] {
			return [32]byte{}, false, nil
		}
		copied := *obj.TextObject
		copied.ID = ""
		obj.TextObject = &copied
	case "ImageObject":
		if obj.ImageObject.ResourceID == "" || len(obj.ImageObject.Actions) != 0 || boundIDs[obj.ImageObject.ID] {
			return [32]byte{}, false, nil
		}
		copied := *obj.ImageObject
		copied.ID = ""
		obj.ImageObject = &copied
	case "CompositeObject":
		if obj.CompositeObject.ResourceID == "" || len(obj.CompositeObject.Actions) != 0 || boundIDs[obj.CompositeObject.ID] {
			return [32]byte{}, false, nil
		}
		copied := *obj.CompositeObject
		copied.ID = ""
		obj.CompositeObject = &copied
	default:
		return [32]byte{}, false, nil
	}
	data, err := encodeOFDXMLContext(ctx, func(x *ofdXML) {
		x.root("ObjWrap", nil)
		x.object(obj, false)
		x.end("ObjWrap")
	})
	if err != nil {
		return [32]byte{}, false, err
	}
	return sha256.Sum256(data), true, nil
}

// editorClearGraphicObjectID 清空图形对象标识以便在模板页中重新分配唯一编号
// 入参: obj 图形对象副本
// 返回: GraphicObject 清空标识后的对象
func editorClearGraphicObjectID(obj GraphicObject) GraphicObject {
	switch obj.Type {
	case "PathObject":
		copied := *obj.PathObject
		copied.ID = ""
		obj.PathObject = &copied
	case "TextObject":
		copied := *obj.TextObject
		copied.ID = ""
		obj.TextObject = &copied
	case "ImageObject":
		copied := *obj.ImageObject
		copied.ID = ""
		obj.ImageObject = &copied
	case "CompositeObject":
		copied := *obj.CompositeObject
		copied.ID = ""
		obj.CompositeObject = &copied
	}
	return obj
}

// editorPageSetDigest 生成有序页面索引切片的固定摘要，用于合并同页集连续模板对象
// 入参: pages 有序页面索引切片
// 返回: [32]byte 页面集合摘要
func editorPageSetDigest(pages []int) [32]byte {
	h := sha256.New()
	var buf [8]byte
	for _, p := range pages {
		binary.LittleEndian.PutUint64(buf[:], uint64(p))
		_, _ = h.Write(buf[:])
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// templateStateKey 归一化模板标识，用于索引会话排版及裁剪状态
// 入参: id 模板标识
// 返回: string 归一化模板键值
func templateStateKey(id string) string {
	if key := editorResourceID(id); key != "" {
		return key
	}
	return id
}

// compositeNodeDirty 判断复合节点子树是否存在未写回的修改
// 入参: node 复合节点
// 返回: bool 是否发生修改
func compositeNodeDirty(node *editorCompositeNode) bool {
	if node == nil {
		return false
	}
	if node.changed || len(node.patches) != 0 {
		return true
	}
	if compositeNodeDirty(node.ref) {
		return true
	}
	if slices.ContainsFunc(node.subTemplates, compositeNodeDirty) {
		return true
	}
	return slices.ContainsFunc(node.children, compositeNodeDirty)
}

// templateNodeSelfDirty 判断模板页自身图元或补丁是否发生修改，不包含嵌套子模板变更
// 入参: node 模板根节点
// 返回: bool 模板自身是否发生修改
func templateNodeSelfDirty(node *editorCompositeNode) bool {
	if node == nil {
		return false
	}
	return node.changed || len(node.patches) != 0 || slices.ContainsFunc(node.children, compositeNodeDirty)
}

// compositeNodesEquivalent 判断两个复合节点副本的编辑结果是否完全等价
// 入参: a 节点副本A, b 节点副本B
// 返回: bool 是否等价
func compositeNodesEquivalent(a, b *editorCompositeNode) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.changed != b.changed || a.assignID != b.assignID || !bytes.Equal(a.data, b.data) || !xmlPatchesEqual(a.patches, b.patches) || !compositeStatesMapEqual(a.states, b.states) || len(a.children) != len(b.children) {
		return false
	}
	if !compositeNodesEquivalent(a.ref, b.ref) {
		return false
	}
	for i := range a.children {
		if !compositeNodesEquivalent(a.children[i], b.children[i]) {
			return false
		}
	}
	return true
}

// mergeTemplatePatches 合并同一物理模板多个副本的XML补丁，去重幂等补丁并拒绝区间冲突
// 入参: patches 原始补丁列表, dataLen 模板原文长度, templateID 模板标识
// 返回: []editorXMLPatch 无冲突合并补丁, error 冲突错误
func mergeTemplatePatches(patches []editorXMLPatch, dataLen int, templateID string) ([]editorXMLPatch, error) {
	if len(patches) == 0 {
		return nil, nil
	}
	ordered := slices.Clone(patches)
	slices.SortStableFunc(ordered, func(a, b editorXMLPatch) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return a.end - b.end
	})
	merged := make([]editorXMLPatch, 0, len(ordered))
	for _, patch := range ordered {
		if patch.start < 0 || patch.end < patch.start || patch.end > dataLen {
			return nil, fmt.Errorf("conflicting edits to duplicated template %q", templateID)
		}
		if len(merged) == 0 {
			merged = append(merged, patch)
			continue
		}
		prev := merged[len(merged)-1]
		if prev.start == patch.start && prev.end == patch.end {
			if prev.start == prev.end {
				merged = append(merged, patch)
				continue
			}
			if bytes.Equal(prev.data, patch.data) {
				continue
			}
			return nil, fmt.Errorf("conflicting edits to duplicated template %q", templateID)
		}
		if patch.start < prev.end {
			return nil, fmt.Errorf("conflicting edits to duplicated template %q", templateID)
		}
		merged = append(merged, patch)
	}
	return merged, nil
}

// Templates 返回当前文档及所选版本的模板定义副本，省略的ZOrder返回Background
// 返回: []TemplatePage 独立模板清单, error 文档读取错误
func (e *Editor) Templates() ([]TemplatePage, error) {
	if e.pendingImport != nil {
		if err := e.EnsureComplete(context.Background()); err != nil {
			return nil, err
		}
	}
	if e.source == nil {
		return []TemplatePage{}, nil
	}
	result := append([]TemplatePage{}, e.source.document.CommonData.TemplatePage...)
	for i := range result {
		result[i].ZOrder = editorTemplateOrder(result[i].ZOrder)
	}
	return result, nil
}

// PageTemplates 按文件顺序返回普通页面模板引用，ZOrder为空表示沿用模板默认层次
// 入参: page 零基页面索引
// 返回: []Template 独立引用清单, error 页面读取错误
func (e *Editor) PageTemplates(page int) ([]Template, error) {
	if page < 0 || page >= len(e.pages) {
		return nil, fmt.Errorf("page index %d out of range", page)
	}
	if e.pendingImport != nil && !e.materializingPending {
		if err := e.ensurePendingPageContext(context.Background(), page); err != nil {
			return nil, err
		}
	}
	if e.source != nil {
		if src := e.source.pages[e.pages[page].ID]; src != nil && src.original == nil {
			header, err := e.source.reader.readPageHeaderContext(context.Background(), src.ref)
			if err != nil {
				return nil, err
			}
			return append([]Template{}, header.Template...), nil
		}
	}
	return append([]Template{}, e.pages[page].Template...), nil
}

// TemplateReferences 返回当前文档及所选版本全部普通页面的模板引用副本，不包含模板页自身引用
// 清单按页面索引及页内引用文件顺序排列，无引用时返回空切片，读取失败时不返回部分结果
// 返回: []TemplateReference 引用定位及绑定层次清单, error 页面读取错误
func (e *Editor) TemplateReferences() ([]TemplateReference, error) {
	ctx := context.Background()
	if e.pendingImport != nil && !e.materializingPending {
		if err := e.EnsureComplete(ctx); err != nil {
			return nil, err
		}
	}
	if e.source != nil {
		pending := make([]Page, 0)
		for i := range e.pages {
			if src := e.source.pages[e.pages[i].ID]; src != nil && src.original == nil {
				pending = append(pending, src.ref)
			}
		}
		if len(pending) != 0 {
			if err := e.source.reader.preloadPageHeadersContext(ctx, pending); err != nil {
				return nil, err
			}
		}
	}
	result := []TemplateReference{}
	for i := range e.pages {
		var refs []Template
		if e.source != nil {
			if src := e.source.pages[e.pages[i].ID]; src != nil && src.original == nil {
				header, err := e.source.reader.readPageHeaderContext(ctx, src.ref)
				if err != nil {
					return nil, err
				}
				refs = header.Template
			} else {
				refs = e.pages[i].Template
			}
		} else {
			refs = e.pages[i].Template
		}
		for _, ref := range refs {
			result = append(result, TemplateReference{PageIndex: i, PageID: e.pages[i].ID, Template: ref})
		}
	}
	return result, nil
}

// BindTemplate 在页面末尾绑定模板，空ZOrder沿用模板默认层次，重复绑定拒绝
// 入参: page 页面索引, id 模板标识, zOrder 页面覆盖层次
// 返回: error 标识、层次或重复绑定错误
func (e *Editor) BindTemplate(page int, id, zOrder string) error {
	if !validEditorTemplateOrder(zOrder) {
		return fmt.Errorf("invalid template ZOrder %q", zOrder)
	}
	return e.editLayerPage(page, func(r *Reader, data []byte, root *editorXML) ([]byte, error) {
		template, err := editorTemplateDefinition(r, id)
		if err != nil {
			return nil, err
		}
		for _, node := range editorStructureChildren(root, "Template") {
			if sameResourceID(node.attr("TemplateID"), id) {
				return nil, fmt.Errorf("template %q is already bound", id)
			}
		}
		attrs := ofdAttrs{{Name: xml.Name{Local: "TemplateID"}, Value: template.ID}}
		attrs.add("ZOrder", zOrder)
		fragment, err := root.containerXML("Template", attrs, nil)
		if err != nil {
			return nil, err
		}
		at := root.open
		for _, node := range editorStructureChildren(root, "Template") {
			at = node.end
		}
		if root.open == root.end {
			return editorAppendStructure(data, root, fragment), nil
		}
		return editorPatchXML(data, []editorXMLPatch{{at, at, fragment}}), nil
	})
}

// UnbindTemplate 解除当前页面的唯一指定模板引用，保留模板定义与其他页面绑定
// 入参: page 页面索引, id 模板标识
// 返回: error 引用或结构错误
func (e *Editor) UnbindTemplate(page int, id string) error {
	return e.editLayerPage(page, func(_ *Reader, data []byte, root *editorXML) ([]byte, error) {
		node, err := editorFindStructureID(root, "Template", "TemplateID", id)
		if err != nil {
			return nil, err
		}
		return editorPatchXML(data, []editorXMLPatch{{node.start, node.end, nil}}), nil
	})
}

// SetPageTemplateZOrder 设置页面模板的前景或背景层次，空值删除覆盖以沿用模板默认值
// 入参: page 页面索引, id 模板标识, zOrder 页面覆盖层次
// 返回: error 引用、层次或结构错误
func (e *Editor) SetPageTemplateZOrder(page int, id, zOrder string) error {
	if !validEditorTemplateOrder(zOrder) {
		return fmt.Errorf("invalid template ZOrder %q", zOrder)
	}
	return e.editLayerPage(page, func(_ *Reader, data []byte, root *editorXML) ([]byte, error) {
		node, err := editorFindStructureID(root, "Template", "TemplateID", id)
		if err != nil {
			return nil, err
		}
		if node.attr("ZOrder") == zOrder {
			return data, nil
		}
		return editorStructureAttribute(data, node, "ZOrder", zOrder)
	})
}

// MovePageTemplate 调整引用在页面全部模板引用中的零基文件顺序，同层次引用按此顺序绘制
// 入参: page 页面索引, id 模板标识, order 全部引用中的目标顺序
// 返回: error 引用、顺序或结构错误
func (e *Editor) MovePageTemplate(page int, id string, order int) error {
	return e.editLayerPage(page, func(_ *Reader, data []byte, root *editorXML) ([]byte, error) {
		node, err := editorFindStructureID(root, "Template", "TemplateID", id)
		if err != nil {
			return nil, err
		}
		return editorMoveStructure(data, editorStructureChildren(root, "Template"), node, order)
	})
}

// CreateTemplateFromPage 复制指定普通页面自身内容为模板，不改变源页或自动绑定，空层次采用Background
// 复用页面复制的标识重映射并保留原XML及资源；模板引用不递归复制，注解和签章不属于模板内容
// 模板编辑可使用普通页面副本及现有编辑接口，再通过ReplaceTemplateFromPage保持模板身份提交
// 入参: page 源页面索引, name 模板名称, zOrder 默认前景背景层次
// 返回: string 新模板标识, error 页面、标识重映射或提交错误
func (e *Editor) CreateTemplateFromPage(page int, name, zOrder string) (string, error) {
	if !validEditorTemplateOrder(zOrder) {
		return "", fmt.Errorf("invalid template ZOrder %q", zOrder)
	}
	if e.pendingImport != nil {
		if err := e.EnsureComplete(context.Background()); err != nil {
			return "", err
		}
	}
	var id string
	err := e.Transaction(func(_ *Editor) error {
		if _, err := e.page(page); err != nil {
			return err
		}
		if err := e.prepareSourceIDs(); err != nil {
			return err
		}
		r, err := e.reader(nil)
		if err != nil {
			return err
		}
		defer r.Close()
		doc, err := r.docInternal()
		if err != nil {
			return err
		}
		source := r.resolvePackagePath(r.ResPath(doc.Pages.Page[page].BaseLoc))
		data, err := r.readFile(source)
		if err != nil {
			return err
		}
		root, err := parseEditorXML(data)
		if err != nil {
			return err
		}
		var patches []editorXMLPatch
		for _, node := range editorStructureChildren(root, "Template") {
			patches = append(patches, editorXMLPatch{node.start, node.end, nil})
		}
		if root.child("Area") == nil {
			content, err := r.PageContentByIndex(page)
			if err != nil {
				return err
			}
			var fields []byte
			for _, field := range [][2]string{{"PhysicalBox", content.Area.PhysicalBox}, {"ApplicationBox", content.Area.ApplicationBox}, {"ContentBox", content.Area.ContentBox}, {"BleedBox", content.Area.BleedBox}} {
				if field[1] != "" {
					fields = append(fields, root.textXML(field[0], field[1])...)
				}
			}
			area, err := root.containerXML("Area", nil, fields)
			if err != nil {
				return err
			}
			at := root.close
			for _, node := range root.children {
				if node.matchesOFD("Content") || node.matchesOFD("Actions") {
					at = node.start
					break
				}
			}
			if root.open == root.end {
				data = editorAppendStructure(data, root, area)
			} else {
				patches = append(patches, editorXMLPatch{at, at, area})
			}
		}
		data = editorPatchXML(data, patches)
		root, err = parseEditorXML(data)
		if err != nil {
			return err
		}
		if !editorXMLCopyable(root) {
			return fmt.Errorf("template source contains unsupported identifiers")
		}
		ids := make(map[string]string)
		if err := e.collectCompositeIDs(root, ids); err != nil {
			return err
		}
		data, err = editorXMLRemapOnlyIDs(data, root, ids)
		if err != nil {
			return err
		}
		id, err = e.nextID()
		if err != nil {
			return err
		}
		location := packageAvailableName(r, nil, path.Join(path.Dir(source), "Template_"+id+".xml"))
		document, err := r.readFile(r.documentRoot)
		if err != nil {
			return err
		}
		entry, err := parseEditorXML(document)
		if err != nil {
			return err
		}
		common := entry.child("CommonData")
		if common == nil {
			return fmt.Errorf("document has no CommonData")
		}
		attrs := ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: id}, {Name: xml.Name{Local: "BaseLoc"}, Value: "/" + location}, {Name: xml.Name{Local: "ZOrder"}, Value: editorTemplateOrder(zOrder)}}
		attrs.add("Name", name)
		fragment, err := common.containerXML("TemplatePage", attrs, nil)
		if err != nil {
			return err
		}
		at := common.close
		if node := common.child("DefaultCS"); node != nil {
			at = node.start
		}
		document = editorPatchXML(document, []editorXMLPatch{{at, at, fragment}})
		return e.commitLayerTemplateParts(r, map[string][]byte{location: data, r.documentRoot: document})
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// RenameTemplate 修改当前文档模板名称，空字符串清空名称，不修改共享模板内容
// 入参: id 模板标识, name 模板名称
// 返回: error 标识或结构错误
func (e *Editor) RenameTemplate(id, name string) error {
	return e.editTemplateDefinition(id, func(_ *Reader, data []byte, node *editorXML) ([]byte, error) {
		if node.attr("Name") == name {
			return data, nil
		}
		return editorStructureAttribute(data, node, "Name", name)
	})
}

// SetTemplateZOrder 设置模板默认前景背景层次，不修改页面显式覆盖，空值采用Background
// 入参: id 模板标识, zOrder 默认前景背景层次
// 返回: error 标识、层次或结构错误
func (e *Editor) SetTemplateZOrder(id, zOrder string) error {
	if !validEditorTemplateOrder(zOrder) {
		return fmt.Errorf("invalid template ZOrder %q", zOrder)
	}
	zOrder = editorTemplateOrder(zOrder)
	return e.editTemplateDefinition(id, func(_ *Reader, data []byte, node *editorXML) ([]byte, error) {
		if editorTemplateOrder(node.attr("ZOrder")) == zOrder {
			return data, nil
		}
		return editorStructureAttribute(data, node, "ZOrder", zOrder)
	})
}

// ReplaceTemplateFromPage 复制普通页自身内容替换模板内容，保持模板标识、名称、层次及全部绑定
// 源页及其他文档和历史版本保持不变，整个替换仅产生一条撤销记录
// 入参: id 目标模板标识, page 普通源页面索引
// 返回: error 标识、复制或提交错误
func (e *Editor) ReplaceTemplateFromPage(id string, page int) error {
	return e.Transaction(func(_ *Editor) error {
		list, err := e.Templates()
		if err != nil {
			return err
		}
		found := false
		for _, item := range list {
			if sameResourceID(item.ID, id) {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("template %q not found", id)
		}
		created, err := e.CreateTemplateFromPage(page, "", "")
		if err != nil {
			return err
		}
		r, err := e.reader(nil)
		if err != nil {
			return err
		}
		defer r.Close()
		data, err := r.readFile(r.documentRoot)
		if err != nil {
			return err
		}
		root, err := parseEditorXML(data)
		if err != nil {
			return err
		}
		common := root.child("CommonData")
		old, err := editorFindStructureID(common, "TemplatePage", "ID", id)
		if err != nil {
			return err
		}
		next, err := editorFindStructureID(common, "TemplatePage", "ID", created)
		if err != nil {
			return err
		}
		patch, err := editorXMLAttributePatch(data, old, "BaseLoc", next.attr("BaseLoc"))
		if err != nil {
			return err
		}
		data = editorPatchXML(data, []editorXMLPatch{patch, {next.start, next.end, nil}})
		if err := e.commitLayerTemplateParts(r, map[string][]byte{r.documentRoot: data}); err != nil {
			return err
		}
		e.clearTemplateState(id)
		return nil
	})
}

// DeleteTemplate 删除当前文档未被普通页面及其他模板引用的模板定义，保留可能被其他文档、版本或扩展引用的文件
// 入参: id 模板标识
// 返回: error 标识、被引用或结构错误
func (e *Editor) DeleteTemplate(id string) error {
	return e.Transaction(func(_ *Editor) error {
		if err := e.editTemplateDefinition(id, func(r *Reader, data []byte, node *editorXML) ([]byte, error) {
			ctx := context.Background()
			doc, err := r.docInternal()
			if err != nil {
				return nil, err
			}
			if err := r.preloadPageHeadersContext(ctx, doc.Pages.Page); err != nil {
				return nil, err
			}
			for i, item := range doc.Pages.Page {
				page, err := r.readPageHeaderContext(ctx, item)
				if err != nil {
					return nil, err
				}
				for _, ref := range page.Template {
					if sameResourceID(ref.TemplateID, id) {
						return nil, fmt.Errorf("template %q is referenced by page %d", id, i)
					}
				}
			}
			for _, tpl := range doc.CommonData.TemplatePage {
				if sameResourceID(tpl.ID, id) {
					continue
				}
				page, err := r.readPageHeaderContext(ctx, Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc})
				if err != nil {
					return nil, err
				}
				for _, ref := range page.Template {
					if sameResourceID(ref.TemplateID, id) {
						return nil, fmt.Errorf("template %q is referenced by template %q", id, tpl.ID)
					}
				}
			}
			return editorPatchXML(data, []editorXMLPatch{{node.start, node.end, nil}}), nil
		}); err != nil {
			return err
		}
		if e.source != nil {
			if key := editorResourceID(id); key != "" {
				nextSource := *e.source
				nextSource.retiredTemplates = maps.Clone(e.source.retiredTemplates)
				if nextSource.retiredTemplates == nil {
					nextSource.retiredTemplates = make(map[string]bool, 1)
				}
				nextSource.retiredTemplates[key] = true
				nextSource.mayShrinkResources = true
				e.source = &nextSource
			}
		}
		e.clearTemplateState(id)
		e.invalidateCustomTagsCache()
		return nil
	})
}

// editTemplateDefinition 在事务快照中局部修改模板声明，保留命名空间、扩展及其他版本
// 入参: id 模板标识, edit 文档原文修改回调
// 返回: error 读取、修改或提交错误
func (e *Editor) editTemplateDefinition(id string, edit func(*Reader, []byte, *editorXML) ([]byte, error)) error {
	return e.Transaction(func(_ *Editor) error {
		r, err := e.reader(nil)
		if err != nil {
			return err
		}
		defer r.Close()
		data, err := r.readFile(r.documentRoot)
		if err != nil {
			return err
		}
		root, err := parseEditorXML(data)
		if err != nil {
			return err
		}
		node, err := editorFindStructureID(root.child("CommonData"), "TemplatePage", "ID", id)
		if err != nil {
			return err
		}
		next, err := edit(r, data, node)
		if err != nil || bytes.Equal(data, next) {
			return err
		}
		return e.commitLayerTemplateParts(r, map[string][]byte{r.documentRoot: next})
	})
}

// replacePageTemplates 原位替换页面内指定模板标识引用，保持多模板的原始ZOrder与叠放顺序
// 入参: page 零基页码, replacements 旧模板ID到新模板ID映射
// 返回: error 读写或结构错误
func (e *Editor) replacePageTemplates(page int, replacements map[string]string) error {
	if len(replacements) == 0 {
		return nil
	}
	normalized := make(map[string]string, len(replacements))
	for oldID, newID := range replacements {
		if key := editorResourceID(oldID); key != "" && newID != "" {
			normalized[key] = newID
		}
	}
	if len(normalized) == 0 {
		return nil
	}
	return e.editLayerPage(page, func(_ *Reader, data []byte, root *editorXML) ([]byte, error) {
		var patches []editorXMLPatch
		for _, node := range editorStructureChildren(root, "Template") {
			if nextID, ok := normalized[editorResourceID(node.attr("TemplateID"))]; ok && node.attr("TemplateID") != nextID {
				patch, err := editorXMLAttributePatch(data, node, "TemplateID", nextID)
				if err != nil {
					return nil, err
				}
				patches = append(patches, patch)
			}
		}
		if len(patches) == 0 {
			return data, nil
		}
		return editorPatchXML(data, patches), nil
	})
}

// retireUnreferencedTemplates 清理当前文档已不再被任何页面或剩余模板引用的旧模板声明并登记文件淘汰
// 入参: oldIDs 候选旧模板标识列表
// 返回: error 读取或提交错误
func (e *Editor) retireUnreferencedTemplates(oldIDs []string) error {
	if len(oldIDs) == 0 {
		return nil
	}
	candidates := make(map[string]bool, len(oldIDs))
	for _, id := range oldIDs {
		if key := editorResourceID(id); key != "" {
			candidates[key] = true
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	return e.Transaction(func(_ *Editor) error {
		ctx := context.Background()
		r, err := e.reader(nil)
		if err != nil {
			return err
		}
		defer r.Close()
		doc, err := r.docInternal()
		if err != nil {
			return err
		}
		if err := r.preloadPageHeadersContext(ctx, doc.Pages.Page); err != nil {
			return err
		}
		referenced := make(map[string]bool)
		for _, item := range doc.Pages.Page {
			page, err := r.readPageHeaderContext(ctx, item)
			if err != nil {
				return err
			}
			for _, ref := range page.Template {
				if key := editorResourceID(ref.TemplateID); key != "" {
					referenced[key] = true
				}
			}
		}
		tplByID := make(map[string]TemplatePage, len(doc.CommonData.TemplatePage))
		for _, tpl := range doc.CommonData.TemplatePage {
			if key := editorResourceID(tpl.ID); key != "" {
				tplByID[key] = tpl
			}
		}
		queue := make([]string, 0, len(referenced))
		for id := range referenced {
			queue = append(queue, id)
		}
		for len(queue) > 0 {
			id := queue[0]
			queue = queue[1:]
			tpl, ok := tplByID[id]
			if !ok {
				continue
			}
			header, err := r.readPageHeaderContext(ctx, Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc})
			if err != nil {
				continue
			}
			for _, ref := range header.Template {
				if key := editorResourceID(ref.TemplateID); key != "" && !referenced[key] {
					referenced[key] = true
					queue = append(queue, key)
				}
			}
		}
		retireQueue := make([]string, 0, len(candidates))
		for id := range candidates {
			if !referenced[id] {
				retireQueue = append(retireQueue, id)
			}
		}
		for len(retireQueue) > 0 {
			id := retireQueue[0]
			retireQueue = retireQueue[1:]
			tpl, ok := tplByID[id]
			if !ok {
				continue
			}
			header, err := r.readPageHeaderContext(ctx, Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc})
			if err != nil {
				continue
			}
			for _, ref := range header.Template {
				if key := editorResourceID(ref.TemplateID); key != "" && !referenced[key] && !candidates[key] {
					candidates[key] = true
					retireQueue = append(retireQueue, key)
				}
			}
		}
		docData, err := r.readFile(r.documentRoot)
		if err != nil {
			return err
		}
		root, err := parseEditorXML(docData)
		if err != nil {
			return err
		}
		common := root.child("CommonData")
		if common == nil {
			return nil
		}
		var patches []editorXMLPatch
		retiredPaths := make(map[string]bool)
		var retiredIDs []string
		for _, node := range editorStructureChildren(common, "TemplatePage") {
			key := editorResourceID(node.attr("ID"))
			if !candidates[key] || referenced[key] {
				continue
			}
			retiredIDs = append(retiredIDs, key)
			patches = append(patches, editorXMLPatch{start: node.start, end: node.end})
			if tpl, ok := tplByID[key]; ok {
				tplPath := r.resolvePackagePath(r.ResPath(tpl.BaseLoc))
				if tplPath != "" && tplPath != "." {
					retiredPaths[tplPath] = true
					if raw, readErr := r.readFile(tplPath); readErr == nil {
						if tplRoot, parseErr := parseEditorXML(raw); parseErr == nil {
							for _, child := range tplRoot.children {
								if child.matchesOFD("PageRes") && len(child.children) == 0 {
									if loc := strings.TrimSpace(editorImportText(raw, child)); loc != "" {
										if resPath := r.resolvePackagePath(resolveResourcePath(tplPath, "", loc)); resPath != "" && resPath != "." {
											retiredPaths[resPath] = true
										}
									}
								}
							}
						}
					}
				}
			}
		}
		if len(patches) == 0 {
			return nil
		}
		nextDoc := editorPatchXML(docData, patches)
		if e.source != nil && (len(retiredPaths) > 0 || len(retiredIDs) > 0) {
			nextSource := *e.source
			if len(retiredPaths) > 0 {
				nextSource.retiredAttachments = maps.Clone(e.source.retiredAttachments)
				if nextSource.retiredAttachments == nil {
					nextSource.retiredAttachments = make(map[string]bool, len(retiredPaths))
				}
				maps.Copy(nextSource.retiredAttachments, retiredPaths)
			}
			if len(retiredIDs) > 0 {
				nextSource.retiredTemplates = maps.Clone(e.source.retiredTemplates)
				if nextSource.retiredTemplates == nil {
					nextSource.retiredTemplates = make(map[string]bool, len(retiredIDs))
				}
				for _, id := range retiredIDs {
					nextSource.retiredTemplates[id] = true
				}
			}
			nextSource.mayShrinkResources = true
			if err := e.commitAnnotationPartsContext(ctx, &nextSource, map[string][]byte{r.documentRoot: nextDoc}); err != nil {
				return err
			}
		} else if err := e.commitLayerTemplateParts(r, map[string][]byte{r.documentRoot: nextDoc}); err != nil {
			return err
		}
		for _, id := range retiredIDs {
			e.clearTemplateState(id)
		}
		e.invalidateCustomTagsCache()
		return nil
	})
}

// promoteStaticTemplateEdgesWithBackup 提升多页首尾重复静态对象为OFD模板页，并在修改页面前按页触发写时复制回调
// 入参: ctx 取消Context, boundIDs 绑定逻辑结构树的对象标识集合, onModify 首次修改页面前的回调，可为nil
// 返回: error 模板编码或注册错误
func (e *Editor) promoteStaticTemplateEdgesWithBackup(ctx context.Context, boundIDs map[string]bool, onModify func(int)) error {
	if len(e.pages) < 2 {
		return nil
	}
	promoteEdge := func(zOrder string, head bool) error {
		var batches []*editorTemplateBatch
		pageLastBatch := make([]*editorTemplateBatch, len(e.pages))
		lastBySet := make(map[[32]byte]*editorTemplateBatch)
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			groups := make(map[editorTemplateObjectKey][]int)
			var order []editorTemplateObjectKey
			for i := range e.pages {
				page := &e.pages[i]
				if page.Area.PhysicalBox == "" || len(page.PageRes) != 0 || len(page.Content.Layer) != 1 {
					continue
				}
				layer := page.Content.Layer[0]
				if layer.DrawParam != "" || (layer.Type != "" && layer.Type != "Body") {
					continue
				}
				objs := layer.Objects
				if len(objs) == 0 {
					continue
				}
				pos := len(objs) - 1
				if head {
					pos = 0
				}
				digest, ok, err := editorStaticTemplateObject(ctx, objs[pos], boundIDs)
				if err != nil {
					return err
				}
				if !ok {
					continue
				}
				key := editorTemplateObjectKey{pageArea: page.Area, zOrder: zOrder, digest: digest}
				if len(groups[key]) == 0 {
					order = append(order, key)
				}
				groups[key] = append(groups[key], i)
			}
			promoted := false
			for _, key := range order {
				pages := groups[key]
				if len(pages) < 2 {
					continue
				}
				samplePage := &e.pages[pages[0]]
				sampleObjs := samplePage.Content.Layer[0].Objects
				pos := len(sampleObjs) - 1
				if head {
					pos = 0
				}
				sampleObj := editorClearGraphicObjectID(cloneEditorData(sampleObjs[pos]))
				setKey := editorPageSetDigest(pages)
				batch := lastBySet[setKey]
				canAppend := batch != nil && batch.area == samplePage.Area && slices.Equal(batch.pages, pages)
				if canAppend {
					for _, pageIndex := range pages {
						if pageLastBatch[pageIndex] != batch {
							canAppend = false
							break
						}
					}
				}
				if canAppend {
					batch.objects = append(batch.objects, sampleObj)
				} else {
					batch = &editorTemplateBatch{
						area:    samplePage.Area,
						zOrder:  zOrder,
						head:    head,
						pages:   slices.Clone(pages),
						objects: []GraphicObject{sampleObj},
					}
					batches = append(batches, batch)
					lastBySet[setKey] = batch
				}
				for _, pageIndex := range pages {
					if onModify != nil {
						onModify(pageIndex)
					}
					e.cowPreparePage(pageIndex)
					page := &e.pages[pageIndex]
					objs := page.Content.Layer[0].Objects
					if head {
						page.Content.Layer[0].Objects = objs[1:]
					} else {
						page.Content.Layer[0].Objects = objs[:len(objs)-1]
					}
					pageLastBatch[pageIndex] = batch
				}
				promoted = true
			}
			if !promoted {
				break
			}
		}
		for _, batch := range batches {
			if !batch.head && len(batch.objects) > 1 {
				slices.Reverse(batch.objects)
			}
			tplID, err := e.addOwnedTemplatePage(ctx, batch.area, batch.objects, batch.zOrder, "")
			if err != nil {
				return err
			}
			for _, pageIndex := range batch.pages {
				if onModify != nil {
					onModify(pageIndex)
				}
				e.cowPreparePage(pageIndex)
				page := &e.pages[pageIndex]
				if batch.head {
					page.Template = append(page.Template, Template{TemplateID: tplID, ZOrder: batch.zOrder})
				} else {
					insertAt := len(page.Template)
					for idx, tpl := range page.Template {
						if tpl.ZOrder == batch.zOrder {
							insertAt = idx
							break
						}
					}
					page.Template = slices.Insert(page.Template, insertAt, Template{TemplateID: tplID, ZOrder: batch.zOrder})
				}
			}
		}
		return nil
	}
	if err := promoteEdge("Background", true); err != nil {
		return err
	}
	return promoteEdge("Foreground", false)
}

// canReuseSourceReader 判断当前编辑器状态是否可只读复用源Reader而不重建包快照
// 返回: bool 是否可直接复用源Reader
func (e *Editor) canReuseSourceReader() bool {
	if e.source == nil || e.source.reader == nil || e.source.document == nil || len(e.resources) != 0 || e.outlines != nil || !docInfoEqual(e.Info, e.source.info) || len(e.pages) != len(e.source.document.Pages.Page) {
		return false
	}
	for i, p := range e.pages {
		if p.ID != e.source.document.Pages.Page[i].ID {
			return false
		}
		if srcPage := e.source.pages[p.ID]; srcPage != nil && srcPage.original != nil && (srcPage.repaired || !sourcePageUntouched(p, srcPage)) {
			return false
		}
	}
	return true
}

// templateLocalScope 按需加载模板页或嵌套子模板成员实际所属模板的PageRes局部资源列表，满足只读条件时复用源Reader
// 入参: ctx 取消Context, templateID 模板标识, children 可选成员路径序号
// 返回: []*parsedRes 模板局部资源列表, error 读取、解析或取消错误
func (e *Editor) templateLocalScope(ctx context.Context, templateID string, children []int) ([]*parsedRes, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var reader *Reader
	cleanup := func() {}
	if e.canReuseSourceReader() {
		reader = e.source.reader
	} else {
		var err error
		reader, err = e.readerContext(ctx, nil)
		if err != nil {
			return nil, err
		}
		cleanup = func() { _ = reader.Close() }
	}
	defer cleanup()
	tpl, err := editorTemplateDefinitionContext(ctx, reader, templateID)
	if err != nil {
		return nil, err
	}
	header, err := reader.readPageHeaderContext(ctx, Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc})
	if err != nil {
		return nil, err
	}
	if len(children) > 0 && len(header.Template) != 0 {
		chain, err := reader.resolveTemplateMemberChainContext(ctx, tpl.ID, children[0])
		if err != nil {
			return nil, err
		}
		tpl = chain[len(chain)-1]
		header, err = reader.readPageHeaderContext(ctx, Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc})
		if err != nil {
			return nil, err
		}
	}
	if len(header.PageRes) == 0 {
		return nil, nil
	}
	tplPath := reader.resolvePackagePath(reader.ResPath(tpl.BaseLoc))
	return reader.collectPageResourcesContext(ctx, tplPath, &header)
}

// bindObjectPathScope 按目标路径绑定模板、嵌套子模板或页面局部PageRes作用域并返回恢复函数
// 入参: ctx 取消Context, page 页面索引, path 目标对象路径
// 返回: func() 恢复原作用域的函数, error 读取或取消错误
func (e *Editor) bindObjectPathScope(ctx context.Context, page int, path ObjectPath) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return func() {}, err
	}
	if path.Template != "" {
		local, err := e.templateLocalScope(ctx, path.Template, path.Children)
		if err != nil {
			return func() {}, err
		}
		prev := e.pageScope
		e.pageScope = local
		return func() { e.pageScope = prev }, nil
	}
	if page >= 0 && page < len(e.pages) {
		return e.bindPageIndexContext(ctx, page)
	}
	return func() {}, nil
}

// FontDataAt 按指定页面与对象路径的局部资源作用域获取字体数据
// 入参: page 页面索引, path 目标对象路径, id 字体资源标识
// 返回: []byte 独立字体数据, error 路径或字体读取错误
func (e *Editor) FontDataAt(page int, path ObjectPath, id string) ([]byte, error) {
	restore, err := e.bindObjectPathScope(context.Background(), page, path)
	if err != nil {
		return nil, err
	}
	defer restore()
	return e.FontData(id)
}

// ImageSizeAt 按指定页面与对象路径的局部资源作用域获取图片像素尺寸
// 入参: page 页面索引, path 目标对象路径, id 图片资源标识
// 返回: image.Point 图片像素宽高, error 路径或图片读取错误
func (e *Editor) ImageSizeAt(page int, path ObjectPath, id string) (image.Point, error) {
	restore, err := e.bindObjectPathScope(context.Background(), page, path)
	if err != nil {
		return image.Point{}, err
	}
	defer restore()
	return e.editorImage(id)
}

// ImageDataAt 按指定页面与对象路径的局部资源作用域读取图片原始编码字节及格式名称
// 入参: ctx 取消Context（可为nil）, page 页面索引, path 目标对象路径, id 图片资源标识
// 返回: []byte 原始图片字节副本, string 小写格式名称, error 路径、资源、读取或取消错误
func (e *Editor) ImageDataAt(ctx context.Context, page int, path ObjectPath, id string) ([]byte, string, error) {
	restore, err := e.bindObjectPathScope(ctx, page, path)
	if err != nil {
		return nil, "", err
	}
	defer restore()
	return e.editorImageData(ctx, id)
}

// LayoutTextAt 按指定页面与对象路径的局部资源作用域重排文字，不修改文档和历史
// 入参: page 页面索引, path 目标对象路径, obj 文字对象, value 原文, options 段落排版选项
// 返回: error 路径、字体或排版错误
func (e *Editor) LayoutTextAt(page int, path ObjectPath, obj *TextObject, value string, options TextLayout) error {
	restore, err := e.bindObjectPathScope(context.Background(), page, path)
	if err != nil {
		return err
	}
	defer restore()
	return e.LayoutText(obj, value, options)
}

// LayoutRichTextAt 按指定页面与对象路径的局部资源作用域排版富文本，不修改文档和历史
// 入参: page 页面索引, path 目标对象路径, value 富文本模型, width 排版目标宽度，单位为毫米
// 返回: []GraphicObject 排版生成的图元对象, Box 排版外框, error 路径、字体或排版错误
func (e *Editor) LayoutRichTextAt(page int, path ObjectPath, value RichText, width float64) ([]GraphicObject, Box, error) {
	restore, err := e.bindObjectPathScope(context.Background(), page, path)
	if err != nil {
		return nil, Box{}, err
	}
	defer restore()
	return e.LayoutRichText(value, width)
}

// RewriteTextWithFontAt 按指定页面与对象路径的局部资源作用域更换字体并修改定位文字
// 入参: page 页面索引, path 目标对象路径, obj 文字对象, value 新内容, fontID 目标字体，空值沿用原字体
// 返回: error 路径、字体、定位或字形错误
func (e *Editor) RewriteTextWithFontAt(page int, path ObjectPath, obj *TextObject, value, fontID string) error {
	restore, err := e.bindObjectPathScope(context.Background(), page, path)
	if err != nil {
		return err
	}
	defer restore()
	return e.RewriteTextWithFont(obj, value, fontID)
}

// templateScopeContext 将模板页作为复合编辑根容器，按标准图层顺序展开全部顶层图元并绑定模板局部资源
// 入参: ctx 取消Context, page 页面索引, path 模板内部路径
// 返回: *Reader 预览读取器, *Renderer 度量器, *editorCompositeNode 模板根, []*editorCompositeNode 成员, func() 资源清理函数, error 错误信息
func (e *Editor) templateScopeContext(ctx context.Context, page int, path ObjectPath) (*Reader, *Renderer, *editorCompositeNode, []*editorCompositeNode, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, nil, nil, err
	}
	if page < 0 || page >= len(e.pages) {
		return nil, nil, nil, nil, nil, fmt.Errorf("page index %d out of range", page)
	}
	var reader *Reader
	cleanup := func() {}
	if e.canReuseSourceReader() {
		reader = e.source.reader
	} else {
		var err error
		reader, err = e.readerContext(ctx, nil)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		cleanup = func() { _ = reader.Close() }
	}
	renderer := e.newRenderer(reader)
	renderer.pageContext = ctx
	seen := make(map[string]bool)
	root, rootMembers, err := e.loadTemplateCompositeNode(ctx, reader, renderer, path.Template, seen)
	if err != nil {
		cleanup()
		return nil, nil, nil, nil, nil, err
	}
	renderer.bindParsedResources(root.pageScope)
	scope := root
	for depth := 0; ; depth++ {
		if err = ctx.Err(); err != nil {
			break
		}
		var members []*editorCompositeNode
		if depth == 0 {
			members = rootMembers
		} else {
			members, err = e.compositeMembers(scope, reader, renderer, make(map[string]bool))
			if err != nil {
				break
			}
		}
		if depth == len(path.Children) {
			for i, member := range members {
				member.index = i
			}
			return reader, renderer, root, members, cleanup, nil
		}
		i := path.Children[depth]
		if i < 0 || i >= len(members) {
			err = fmt.Errorf("template member index %d out of range", i)
			break
		}
		scope = members[i]
		renderer.bindParsedResources(compositeNodePageScope(scope))
	}
	cleanup()
	return nil, nil, nil, nil, nil, err
}

// loadTemplateCompositeNode 递归加载模板页及其嵌套子模板的成员节点，通过调用栈seen集合防止循环引用并保留菱形展开
// 入参: ctx 取消Context, reader 包阅读器, renderer 模板度量器, templateID 目标模板标识, seen 当前调用栈已访问模板键值集合
// 返回: *editorCompositeNode 模板根节点, []*editorCompositeNode 按绘制顺序展开的成员列表, error 读取或解析错误
func (e *Editor) loadTemplateCompositeNode(ctx context.Context, reader *Reader, renderer *Renderer, templateID string, seen map[string]bool) (*editorCompositeNode, []*editorCompositeNode, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	tpl, err := editorTemplateDefinitionContext(ctx, reader, templateID)
	if err != nil {
		return nil, nil, err
	}
	key := templateStateKey(tpl.ID)
	seen[key] = true
	defer delete(seen, key)
	tplPath := reader.resolvePackagePath(reader.ResPath(tpl.BaseLoc))
	raw, err := reader.readFileViewContext(ctx, tplPath)
	if err != nil {
		return nil, nil, err
	}
	data := bytes.Clone(raw)
	root, err := newEditorCompositeNode(data)
	if err != nil {
		return nil, nil, err
	}
	root.pageID = tpl.ID
	root.templateID = tpl.ID
	if e.source != nil {
		root.setStates(e.source.templateStates[key])
	}
	var pageRes []string
	for _, child := range root.node.children {
		if child.matchesOFD("PageRes") && len(child.children) == 0 {
			if loc := strings.TrimSpace(editorImportText(data, child)); loc != "" {
				pageRes = append(pageRes, loc)
			}
		}
	}
	var tplResources []*parsedRes
	if len(pageRes) != 0 {
		tplResources, err = reader.collectPageResourcesContext(ctx, tplPath, &PageContent{PageRes: pageRes})
		if err != nil {
			return nil, nil, err
		}
	}
	root.pageScope = tplResources
	root.parent, root.visible, root.boundaryInCTM = IdentityMatrix(), true, true
	restore := renderer.bindParsedResources(tplResources)
	defer restore()
	ordered, err := e.collectTemplateMembers(ctx, reader, root, renderer, seen)
	if err != nil {
		return nil, nil, err
	}
	if len(root.subTemplates) != 0 {
		root.orderedChildren = ordered
	}
	return root, ordered, nil
}

// collectTemplateMembers 按背景、正文、前景顺序展开模板页嵌套子模板与全部图层页块内的直接图元
// 入参: ctx 取消Context, reader 包阅读器, root 模板根节点, renderer 模板度量器, seen 已访问模板键值集合
// 返回: []*editorCompositeNode 按绘制顺序排列的全部成员, error 解析或结构错误
func (e *Editor) collectTemplateMembers(ctx context.Context, reader *Reader, root *editorCompositeNode, renderer *Renderer, seen map[string]bool) ([]*editorCompositeNode, error) {
	content := root.node.child("Content")
	var ordered []*editorCompositeNode
	var collect func(*editorXML, *DrawParam, []string) error
	collect = func(container *editorXML, defaults *DrawParam, drawParams []string) error {
		for _, child := range container.children {
			if classifyOFDNamespace(child.name.Space) == ofdXMLUnknown {
				continue
			}
			switch child.name.Local {
			case "PageBlock":
				if err := collect(child, defaults, drawParams); err != nil {
					return err
				}
			case "TextObject", "PathObject", "ImageObject", "CompositeObject":
				fragment, err := editorXMLFragment(root.data, child)
				if err != nil {
					return err
				}
				item, err := newEditorCompositeNode(fragment)
				if err != nil {
					return err
				}
				item.pageID = root.pageID
				item.templateID = root.templateID
				item.pageScope = root.pageScope
				item.parent, item.boundaryInCTM, item.defaults, item.visible, item.span = IdentityMatrix(), true, defaults, true, child
				item.drawParams = drawParams
				item.owner = root
				root.children = append(root.children, item)
				ordered = append(ordered, item)
			}
		}
		return nil
	}
	for order := range 3 {
		for _, child := range root.node.children {
			if !child.matchesOFD("Template") {
				continue
			}
			refID := child.attr("TemplateID")
			if refID == "" {
				continue
			}
			if renderer.templateOrder(Template{TemplateID: refID, ZOrder: child.attr("ZOrder")}) != order {
				continue
			}
			if seen[templateStateKey(refID)] {
				continue
			}
			subRoot, subMembers, subErr := e.loadTemplateCompositeNode(ctx, reader, renderer, refID, seen)
			if subErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				continue
			}
			root.subTemplates = append(root.subTemplates, subRoot)
			ordered = append(ordered, subMembers...)
		}
		if content == nil {
			continue
		}
		for _, layer := range content.children {
			if !layer.matchesOFD("Layer") || layerOrder(layer.attr("Type")) != order {
				continue
			}
			dp := layer.attr("DrawParam")
			defaults := renderer.drawParamDefaults(dp, nil)
			var drawParams []string
			if dp != "" {
				drawParams = []string{dp}
			}
			if err := collect(layer, defaults, drawParams); err != nil {
				return nil, err
			}
		}
	}
	idCounts := make(map[string]int, len(root.children))
	for _, item := range root.children {
		if id := editorObjectID(item.object); id != "" {
			idCounts[id]++
		}
	}
	for _, item := range root.children {
		if id := editorObjectID(item.object); id != "" && idCounts[id] == 1 {
			if len(root.states) != 0 {
				item.setStates(root.states)
			}
			e.restoreCompositeNodeTextLayout(item)
		}
	}
	root.expanded = true
	return ordered, nil
}

// writeTemplateTree 递归写回模板页及发生改动的嵌套子模板，合并菱形重复展开副本并在单次事务提交全部变更
// 入参: page 页面索引, root 模板根节点
// 返回: bool 是否有模板发生实际变更, error 合并、写回或提交错误
func (e *Editor) writeTemplateTree(page int, root *editorCompositeNode) (bool, error) {
	if len(root.subTemplates) == 0 {
		restore := e.bindCompositeNodeScope(nil, root)
		defer restore()
		if err := e.ensureTemplateNodeIDs(root); err != nil {
			return false, err
		}
		data, changed, err := e.writeCompositeNode(root)
		if err != nil || !changed {
			return false, err
		}
		if err := e.remapTemplateStructureObjects(page, root.pageID, root.remaps, func() error {
			return e.writeTemplateScope(page, root.pageID, data, root.states)
		}); err != nil {
			return false, err
		}
		return true, nil
	}
	groups := make(map[string][]*editorCompositeNode)
	var order []string
	var walk func(*editorCompositeNode)
	walk = func(node *editorCompositeNode) {
		for _, sub := range node.subTemplates {
			walk(sub)
		}
		if !templateNodeSelfDirty(node) {
			return
		}
		key := templateStateKey(node.pageID)
		if len(groups[key]) == 0 {
			order = append(order, key)
		}
		groups[key] = append(groups[key], node)
	}
	walk(root)
	if len(order) == 0 {
		return false, nil
	}
	type dirtyTemplate struct {
		node *editorCompositeNode
		data []byte
	}
	var dirty []dirtyTemplate
	for _, key := range order {
		node, data, changed, err := e.writeTemplateCopies(groups[key])
		if err != nil {
			return false, err
		}
		if changed {
			dirty = append(dirty, dirtyTemplate{node: node, data: data})
		}
	}
	if len(dirty) == 0 {
		return false, nil
	}
	if err := e.Transaction(func(editor *Editor) error {
		for _, item := range dirty {
			node, data := item.node, item.data
			if err := editor.remapTemplateStructureObjects(page, node.pageID, node.remaps, func() error {
				return editor.writeTemplateScope(page, node.pageID, data, node.states)
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return false, err
	}
	return true, nil
}

// writeTemplateCopies 将同一物理模板的一个或多个脏副本合并为单一无冲突模板XML与状态映射
// 入参: nodes 同物理模板的脏副本列表
// 返回: *editorCompositeNode 合并后的代表节点, []byte 新模板XML, bool 是否发生实际变更, error 冲突或编码错误
func (e *Editor) writeTemplateCopies(nodes []*editorCompositeNode) (*editorCompositeNode, []byte, bool, error) {
	base := nodes[0]
	restore := e.bindCompositeNodeScope(nil, base)
	defer restore()
	if len(nodes) == 1 {
		if err := e.ensureTemplateNodeIDs(base); err != nil {
			return nil, nil, false, err
		}
		data, changed, err := e.writeCompositeNode(base)
		return base, data, changed, err
	}
	for _, copyNode := range nodes[1:] {
		if !bytes.Equal(copyNode.data, base.data) || len(copyNode.children) != len(base.children) {
			return nil, nil, false, fmt.Errorf("conflicting edits to duplicated template %q", base.pageID)
		}
		if copyNode.changed {
			base.changed = true
		}
		for ci, child := range copyNode.children {
			if !compositeNodeDirty(child) {
				continue
			}
			if !compositeNodeDirty(base.children[ci]) {
				base.children[ci] = child
				continue
			}
			if !compositeNodesEquivalent(base.children[ci], child) {
				return nil, nil, false, fmt.Errorf("conflicting edits to duplicated template %q", base.pageID)
			}
		}
		base.remaps = append(base.remaps, copyNode.remaps...)
	}
	if err := e.ensureTemplateNodeIDs(base); err != nil {
		return nil, nil, false, err
	}
	var rawPatches []editorXMLPatch
	for _, copyNode := range nodes {
		rawPatches = append(rawPatches, copyNode.patches...)
	}
	var dirtyChildren []*editorCompositeNode
	for _, child := range base.children {
		childData, childChanged, err := e.writeCompositeNode(child)
		if err != nil {
			return nil, nil, false, err
		}
		if childChanged {
			if child.span.parent != nil {
				childData, err = editorXMLStripInheritedNamespaces(childData, child.span.parent)
				if err != nil {
					return nil, nil, false, err
				}
			}
			rawPatches = append(rawPatches, editorXMLPatch{child.span.start, child.span.end, childData})
			base.remaps = append(base.remaps, child.remaps...)
			dirtyChildren = append(dirtyChildren, child)
		}
	}
	mergedPatches, err := mergeTemplatePatches(rawPatches, len(base.data), base.pageID)
	if err != nil {
		return nil, nil, false, err
	}
	initial := base.inheritedStates
	mergedStates := maps.Clone(initial)
	if mergedStates == nil {
		mergedStates = make(map[string]editorCompositeState)
	}
	deletedIDs := make(map[string]bool)
	updatedStates := make(map[string]editorCompositeState)
	for _, copyNode := range nodes {
		for id := range initial {
			if _, ok := copyNode.states[id]; !ok {
				deletedIDs[id] = true
			}
		}
		for id, st := range copyNode.states {
			if orig, ok := initial[id]; !ok || !compositeStateEqual(orig, st) {
				if prev, exists := updatedStates[id]; exists && !compositeStateEqual(prev, st) {
					return nil, nil, false, fmt.Errorf("conflicting edits to duplicated template %q", base.pageID)
				}
				updatedStates[id] = st
			}
		}
	}
	for id := range updatedStates {
		if deletedIDs[id] {
			return nil, nil, false, fmt.Errorf("conflicting edits to duplicated template %q", base.pageID)
		}
	}
	for id := range deletedIDs {
		delete(mergedStates, id)
	}
	maps.Copy(mergedStates, updatedStates)
	for _, child := range dirtyChildren {
		removeCompositeStates(mergedStates, child.node)
		maps.Copy(mergedStates, child.states)
	}
	statesChanged := (len(mergedStates) != 0 || len(initial) != 0) && !compositeStatesMapEqual(mergedStates, initial)
	changed := base.changed || len(mergedPatches) != 0 || statesChanged
	data := editorPatchXML(base.data, mergedPatches)
	base.states = mergedStates
	return base, data, changed, nil
}

// ensureTemplateNodeIDs 为模板页内发生修改且缺少或重复标识的图元分配唯一标识，不改动未修改图元
// 入参: root 模板根节点
// 返回: error 标识分配错误
func (e *Editor) ensureTemplateNodeIDs(root *editorCompositeNode) error {
	idCounts := make(map[string]int, len(root.children))
	for _, child := range root.children {
		if id := editorObjectID(child.object); id != "" {
			idCounts[id]++
		}
	}
	for _, child := range root.children {
		if !compositeNodeDirty(child) {
			continue
		}
		oldID := editorObjectID(child.object)
		if oldID != "" && idCounts[oldID] <= 1 {
			continue
		}
		newID, err := e.nextID()
		if err != nil {
			return err
		}
		if oldID != "" {
			idCounts[oldID]--
			if from := editorResourceID(oldID); from != "" {
				if to := editorResourceID(newID); to != "" {
					child.remaps = append(child.remaps, map[string]string{from: to})
				}
			}
		}
		if state, ok := child.states[oldID]; ok {
			delete(child.states, oldID)
			child.states[newID] = state
		}
		idCounts[newID]++
		child.assignID = newID
		child.changed = true
	}
	return nil
}

// setTemplateState 更新指定模板的会话排版及裁剪状态副本
// 入参: stateKey 归一化模板键值, states 新模板状态映射
func (e *Editor) setTemplateState(stateKey string, states map[string]editorCompositeState) {
	if e.source == nil {
		return
	}
	next := *e.source
	statesByID := maps.Clone(next.templateStates)
	if statesByID == nil {
		statesByID = make(map[string]map[string]editorCompositeState)
	}
	if len(states) == 0 {
		delete(statesByID, stateKey)
	} else {
		statesByID[stateKey] = maps.Clone(states)
	}
	next.templateStates = statesByID
	e.source = &next
}

// writeTemplateScope 写回修改后的模板页XML及会话状态，隔离跨模板或正文共享路径并保留撤销重做
// 入参: page 页面索引, templateID 模板标识, data 新模板页XML, states 模板会话状态
// 返回: error 读写、隔离或提交错误
func (e *Editor) writeTemplateScope(page int, templateID string, data []byte, states map[string]editorCompositeState) error {
	if page < 0 || page >= len(e.pages) {
		return fmt.Errorf("page index %d out of range", page)
	}
	return e.Transaction(func(_ *Editor) error {
		var r *Reader
		if e.canReuseSourceReader() {
			r = e.source.reader
		} else {
			var err error
			r, err = e.reader(nil)
			if err != nil {
				return err
			}
			defer r.Close()
		}
		doc, err := r.docStructure()
		if err != nil {
			return err
		}
		tpl, err := editorTemplateDefinition(r, templateID)
		if err != nil {
			return err
		}
		name := r.resolvePackagePath(r.ResPath(tpl.BaseLoc))
		currentData, err := r.readFile(name)
		if err != nil {
			return err
		}
		stateKey := templateStateKey(tpl.ID)
		var existing map[string]editorCompositeState
		if e.source != nil {
			existing = e.source.templateStates[stateKey]
		}
		xmlChanged := !bytes.Equal(currentData, data)
		if !xmlChanged && len(e.resources) == 0 {
			if len(existing) == 0 && len(states) == 0 || compositeStatesMapEqual(existing, states) {
				return nil
			}
			e.setTemplateState(stateKey, states)
			e.recordChangeScope(EditorChanges{All: true})
			return nil
		}
		parts := map[string][]byte{name: data}
		rootDir := strings.TrimPrefix(strings.ReplaceAll(r.rootDir, "\\", "/"), "/")
		shared := slices.ContainsFunc(doc.Pages.Page, func(ref Page) bool { return r.resolvePackagePath(resPathFast(r, rootDir, ref.BaseLoc)) == name })
		if !shared {
			for _, other := range doc.CommonData.TemplatePage {
				if !sameResourceID(other.ID, tpl.ID) && r.resolvePackagePath(resPathFast(r, rootDir, other.BaseLoc)) == name {
					shared = true
					break
				}
			}
		}
		if shared {
			private := packageAvailableName(r, parts, name)
			delete(parts, name)
			parts[private] = data
			document, err := r.readFile(r.documentRoot)
			if err != nil {
				return err
			}
			entry, err := parseEditorXML(document)
			if err != nil {
				return err
			}
			refNode, err := editorFindStructureID(entry.child("CommonData"), "TemplatePage", "ID", tpl.ID)
			if err != nil {
				return err
			}
			parts[r.documentRoot], err = editorStructureAttribute(document, refNode, "BaseLoc", "/"+private)
			if err != nil {
				return err
			}
		}
		if err := e.commitLayerTemplateParts(r, parts); err != nil {
			return err
		}
		e.setTemplateState(stateKey, states)
		e.fontRenderer = nil
		return nil
	})
}

// templateScopeKeys 收集模板操作涉及的全部标引作用域键值，含当前页、自身与嵌套子模板及绑定该模板或其祖先模板的页面
// 入参: page 页面索引, templateID 模板标识
// 返回: []string 去重后的作用域键值列表, error 读取错误
func (e *Editor) templateScopeKeys(page int, templateID string) ([]string, error) {
	seen := make(map[string]bool)
	var keys []string
	add := func(id string) {
		if key := editorResourceID(id); key != "" && !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	if page >= 0 && page < len(e.pages) {
		add(e.pages[page].ID)
	}
	add(templateID)
	targetKey := editorResourceID(templateID)
	boundTargets := make(map[string]bool)
	if targetKey != "" {
		boundTargets[targetKey] = true
	}
	if e.source != nil && targetKey != "" {
		ctx := context.Background()
		var reader *Reader
		cleanup := func() {}
		if e.canReuseSourceReader() {
			reader = e.source.reader
		} else {
			var err error
			reader, err = e.readerContext(ctx, nil)
			if err != nil {
				return nil, err
			}
			cleanup = func() { _ = reader.Close() }
		}
		doc, err := reader.docContext(ctx)
		if err != nil {
			cleanup()
			return nil, err
		}
		if len(doc.CommonData.TemplatePage) != 0 {
			childrenOf := make(map[string][]string, len(doc.CommonData.TemplatePage))
			parentsOf := make(map[string][]string, len(doc.CommonData.TemplatePage))
			for _, tpl := range doc.CommonData.TemplatePage {
				parentKey := editorResourceID(tpl.ID)
				if parentKey == "" {
					continue
				}
				header, hErr := reader.readPageHeaderContext(ctx, Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc})
				if hErr != nil {
					continue
				}
				for _, sub := range header.Template {
					if childKey := editorResourceID(sub.TemplateID); childKey != "" {
						childrenOf[parentKey] = append(childrenOf[parentKey], childKey)
						parentsOf[childKey] = append(parentsOf[childKey], parentKey)
					}
				}
			}
			downVisited := map[string]bool{targetKey: true}
			downQueue := []string{targetKey}
			for len(downQueue) != 0 {
				cur := downQueue[0]
				downQueue = downQueue[1:]
				for _, childKey := range childrenOf[cur] {
					if !downVisited[childKey] {
						downVisited[childKey] = true
						add(childKey)
						downQueue = append(downQueue, childKey)
					}
				}
			}
			upQueue := []string{targetKey}
			for len(upQueue) != 0 {
				cur := upQueue[0]
				upQueue = upQueue[1:]
				for _, parentKey := range parentsOf[cur] {
					if !boundTargets[parentKey] {
						boundTargets[parentKey] = true
						upQueue = append(upQueue, parentKey)
					}
				}
			}
		}
		cleanup()
	}
	refs, err := e.TemplateReferences()
	if err != nil {
		return nil, err
	}
	for _, ref := range refs {
		if key := editorResourceID(ref.Template.TemplateID); key != "" && boundTargets[key] {
			add(ref.PageID)
		}
	}
	return keys, nil
}

// remapTemplateStructureObjects 将模板图元修改和标引编号迁移作为一次操作提交，覆盖当前页、模板标识及全部绑定页面
// 入参: page 页面索引, templateID 模板标识, remaps 按修改顺序记录的编号映射, edit 图元修改
// 返回: error 图元修改或读取错误
func (e *Editor) remapTemplateStructureObjects(page int, templateID string, remaps []map[string]string, edit func() error) error {
	if len(remaps) == 0 || e.source == nil || e.source.document.CustomTags.Path == "" && len(e.source.document.CustomTags.CustomTag) == 0 {
		return edit()
	}
	return e.Transaction(func(editor *Editor) error {
		if err := edit(); err != nil {
			return err
		}
		keys, err := editor.templateScopeKeys(page, templateID)
		if err != nil {
			return err
		}
		if len(keys) == 0 {
			return nil
		}
		if editor.structureRemaps == nil {
			editor.structureRemaps = make(map[string][]map[string]string)
		}
		for _, key := range keys {
			next := slices.Clone(editor.structureRemaps[key])
			for _, ids := range remaps {
				if len(ids) != 0 {
					next = append(next, maps.Clone(ids))
				}
			}
			editor.structureRemaps[key] = next
		}
		return nil
	})
}

// cleanupCompositeRichTextMetadata 清理内部删除或解组对象关联的富文本标引，模板路径同步覆盖模板标识及全部绑定页面
// 入参: page 页面索引, path 父路径, ids 受影响的图元标识列表
// 返回: error 标引编辑或删除错误
func (e *Editor) cleanupCompositeRichTextMetadata(page int, path ObjectPath, ids []string) error {
	if path.Template == "" {
		return e.cleanupRichTextMetadata(page, ids)
	}
	if e.source == nil || len(ids) == 0 {
		return nil
	}
	scopeKeys, err := e.templateScopeKeys(page, path.Template)
	if err != nil || len(scopeKeys) == 0 {
		return err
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
	index := e.richTextMetadataIndex()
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
	linksByScope := make(map[string]map[string][]string, len(scopeKeys))
	removedByScope := make(map[string]map[string]bool, len(scopeKeys))
	for _, scopeKey := range scopeKeys {
		links, err := structureRemapLinks(ctx, e.structureRemaps[scopeKey])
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
	order := slices.Sorted(maps.Keys(entries))
	for _, tagIdx := range slices.Backward(order) {
		tags, tagErr := e.source.reader.CustomTagsContext(ctx)
		if tagErr != nil {
			return tagErr
		}
		if tagIdx < 0 || tagIdx >= len(tags) {
			continue
		}
		tag := tags[tagIdx]
		name := e.source.reader.resolvePackagePath(e.source.reader.ResPath(tag.FileLoc))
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
		name, err = e.isolateSharedTagFile(ctx, tags, tagIdx, name, "Tags/RichText.xml", parts)
		if err != nil {
			return err
		}
		parts[name] = updated
		if err := e.commitAnnotationPartsContext(ctx, e.source, parts); err != nil {
			return err
		}
		e.invalidateCustomTagsCache()
	}
	return nil
}

// clearTemplateState 移除指定模板的会话状态缓存，用于模板替换或删除
// 入参: id 模板标识
func (e *Editor) clearTemplateState(id string) {
	if e.source == nil || len(e.source.templateStates) == 0 {
		return
	}
	key := templateStateKey(id)
	if _, ok := e.source.templateStates[key]; !ok {
		return
	}
	next := *e.source
	next.templateStates = maps.Clone(next.templateStates)
	delete(next.templateStates, key)
	e.source = &next
}

// Templates 直接返回当前文档及版本的模板清单，不创建编辑器，省略的ZOrder返回Background
// 返回: []TemplatePage 独立模板定义副本, error 文档读取错误
func (r *Reader) Templates() ([]TemplatePage, error) {
	doc, err := r.docInternal()
	if err != nil {
		return nil, err
	}
	result := append([]TemplatePage{}, doc.CommonData.TemplatePage...)
	for i := range result {
		result[i].ZOrder = editorTemplateOrder(result[i].ZOrder)
	}
	return result, nil
}

// TemplateReferences 只读枚举当前文档及所选版本全部普通页面的模板引用，不创建编辑器或遍历其他文档、版本
// 返回独立副本，按页面索引及页内引用文件顺序排列；无引用时返回空切片，读取失败时不返回部分结果
// 返回: []TemplateReference 引用定位及绑定层次清单, error 文档或页面读取错误
func (r *Reader) TemplateReferences() ([]TemplateReference, error) {
	ctx := context.Background()
	doc, err := r.docInternal()
	if err != nil {
		return nil, err
	}
	if err := r.preloadPageHeadersContext(ctx, doc.Pages.Page); err != nil {
		return nil, err
	}
	result := []TemplateReference{}
	for i, item := range doc.Pages.Page {
		page, err := r.readPageHeaderContext(ctx, item)
		if err != nil {
			return nil, err
		}
		for _, ref := range page.Template {
			result = append(result, TemplateReference{PageIndex: i, PageID: item.ID, Template: ref})
		}
	}
	return result, nil
}

// resolveTemplateMemberChainContext 按与渲染器一致的绘制顺序定位模板展开第memberIndex个成员所属的模板链
// 入参: ctx 取消Context, templateID 顶层模板标识, memberIndex 零基成员序号
// 返回: []TemplatePage 由顶层模板至实际所属子模板的祖先链, error 越界、读取或取消错误
func (r *Reader) resolveTemplateMemberChainContext(ctx context.Context, templateID string, memberIndex int) ([]TemplatePage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if memberIndex < 0 {
		return nil, fmt.Errorf("template member index %d out of range", memberIndex)
	}
	doc, err := r.docContext(ctx)
	if err != nil {
		return nil, err
	}
	templates := doc.CommonData.TemplatePage
	tplOrder := func(ref Template) int {
		kind := ref.ZOrder
		if kind == "" {
			for _, item := range templates {
				if sameResourceID(item.ID, ref.TemplateID) {
					kind = item.ZOrder
					break
				}
			}
		}
		if kind == "" {
			kind = "Background"
		}
		return layerOrder(kind)
	}
	count := 0
	var walk func(id string, stack []TemplatePage, seen map[string]bool) ([]TemplatePage, bool, error)
	walk = func(id string, stack []TemplatePage, seen map[string]bool) ([]TemplatePage, bool, error) {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		tpl, err := editorTemplateDefinitionContext(ctx, r, id)
		if err != nil {
			if len(stack) == 0 || ctx.Err() != nil {
				return nil, false, err
			}
			return nil, false, nil
		}
		key := templateStateKey(tpl.ID)
		seen[key] = true
		defer delete(seen, key)
		tplPath := r.resolvePackagePath(r.ResPath(tpl.BaseLoc))
		raw, err := r.readFileViewContext(ctx, tplPath)
		if err != nil {
			if len(stack) == 0 || ctx.Err() != nil {
				return nil, false, err
			}
			return nil, false, nil
		}
		root, err := parseEditorXMLContext(ctx, raw)
		if err != nil {
			if len(stack) == 0 || ctx.Err() != nil {
				return nil, false, err
			}
			return nil, false, nil
		}
		curStack := append(stack, tpl)
		content := root.child("Content")
		var countContainer func(*editorXML) bool
		countContainer = func(container *editorXML) bool {
			for _, child := range container.children {
				if classifyOFDNamespace(child.name.Space) == ofdXMLUnknown {
					continue
				}
				switch child.name.Local {
				case "PageBlock":
					if countContainer(child) {
						return true
					}
				case "TextObject", "PathObject", "ImageObject", "CompositeObject":
					if count == memberIndex {
						return true
					}
					count++
				}
			}
			return false
		}
		for order := range 3 {
			for _, child := range root.children {
				if !child.matchesOFD("Template") {
					continue
				}
				refID := child.attr("TemplateID")
				if refID == "" || tplOrder(Template{TemplateID: refID, ZOrder: child.attr("ZOrder")}) != order || seen[templateStateKey(refID)] {
					continue
				}
				foundChain, found, subErr := walk(refID, curStack, seen)
				if subErr != nil {
					return nil, false, subErr
				}
				if found {
					return foundChain, true, nil
				}
			}
			if content == nil {
				continue
			}
			for _, layer := range content.children {
				if !layer.matchesOFD("Layer") || layerOrder(layer.attr("Type")) != order {
					continue
				}
				if countContainer(layer) {
					return slices.Clone(curStack), true, nil
				}
			}
		}
		return nil, false, nil
	}
	chain, found, err := walk(templateID, nil, make(map[string]bool))
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("template member index %d out of range", memberIndex)
	}
	return chain, nil
}
