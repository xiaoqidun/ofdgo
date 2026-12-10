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
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
)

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
	return slices.ContainsFunc(node.children, compositeNodeDirty)
}

// templateScope 将模板页作为复合编辑根容器，按标准图层顺序展开全部顶层图元并绑定模板局部资源
// 入参: page 页面索引, path 模板内部路径
// 返回: *Reader 预览读取器, *Renderer 度量器, *editorCompositeNode 模板根, []*editorCompositeNode 成员, error 错误信息
func (e *Editor) templateScope(page int, path ObjectPath) (*Reader, *Renderer, *editorCompositeNode, []*editorCompositeNode, error) {
	if page < 0 || page >= len(e.pages) {
		return nil, nil, nil, nil, fmt.Errorf("page index %d out of range", page)
	}
	reader, err := e.reader(nil)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	tpl, err := editorTemplateDefinition(reader, path.Template)
	if err != nil {
		reader.Close()
		return nil, nil, nil, nil, err
	}
	tplPath := reader.ResPath(tpl.BaseLoc)
	data, err := reader.readFile(tplPath)
	if err != nil {
		reader.Close()
		return nil, nil, nil, nil, err
	}
	root, err := newEditorCompositeNode(data)
	if err != nil {
		reader.Close()
		return nil, nil, nil, nil, err
	}
	root.pageID = tpl.ID
	if e.source != nil {
		root.setStates(e.source.templateStates[templateStateKey(tpl.ID)])
	}
	tplPage, err := reader.PageContent(Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc})
	if err != nil {
		reader.Close()
		return nil, nil, nil, nil, err
	}
	renderer := e.newRenderer(reader)
	renderer.bindPageResources(tplPage)
	root.parent, root.visible, root.boundaryInCTM = IdentityMatrix(), true, true
	if err := e.collectTemplateMembers(root, renderer); err != nil {
		reader.Close()
		return nil, nil, nil, nil, err
	}
	scope := root
	for depth := 0; ; depth++ {
		var members []*editorCompositeNode
		if depth == 0 {
			members = root.children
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
			return reader, renderer, root, members, nil
		}
		i := path.Children[depth]
		if i < 0 || i >= len(members) {
			err = fmt.Errorf("template member index %d out of range", i)
			break
		}
		scope = members[i]
	}
	reader.Close()
	return nil, nil, nil, nil, err
}

// collectTemplateMembers 按背景、正文、前景顺序展开模板页全部图层及页块内的直接图元
// 入参: root 模板根节点, renderer 模板度量器
// 返回: error 解析或结构错误
func (e *Editor) collectTemplateMembers(root *editorCompositeNode, renderer *Renderer) error {
	content := root.node.child("Content")
	if content == nil {
		root.expanded = true
		return nil
	}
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
				item.parent, item.boundaryInCTM, item.defaults, item.visible, item.span = IdentityMatrix(), true, defaults, true, child
				item.drawParams = drawParams
				item.owner = root
				root.children = append(root.children, item)
			}
		}
		return nil
	}
	for order := range 3 {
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
				return err
			}
		}
	}
	idCounts := make(map[string]int, len(root.children))
	for _, item := range root.children {
		if id := editorObjectID(item.object); id != "" {
			idCounts[id]++
		}
	}
	if len(root.states) != 0 {
		for _, item := range root.children {
			if id := editorObjectID(item.object); id != "" && idCounts[id] == 1 {
				item.setStates(root.states)
				e.restoreCompositeNodeTextLayout(item)
			}
		}
	}
	root.expanded = true
	return nil
}

// ensureTemplateNodeIDs 为模板页内发生修改且缺少或重复标识的图元分配唯一标识，不改动未修改图元
// 入参: root 模板根节点
// 返回: error 标识分配或XML修改错误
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
		patch, err := editorXMLAttributePatch(child.data, child.node, "ID", newID)
		if err != nil {
			return err
		}
		nextData := editorPatchXML(child.data, []editorXMLPatch{patch})
		updated, err := newEditorCompositeNode(nextData)
		if err != nil {
			return err
		}
		if oldID != "" {
			idCounts[oldID]--
			if state, ok := child.states[oldID]; ok {
				delete(child.states, oldID)
				if child.states == nil {
					child.states = make(map[string]editorCompositeState)
				}
				child.states[newID] = state
			}
		}
		idCounts[newID]++
		child.data = nextData
		child.node = updated.node
		child.object = updated.object
		child.changed = true
	}
	return nil
}

// writeTemplateScope 写回修改后的模板页XML及会话状态，隔离跨模板或正文共享路径并保留撤销重做
// 入参: page 页面索引, templateID 模板标识, data 新模板页XML, states 模板会话状态
// 返回: error 读写、隔离或提交错误
func (e *Editor) writeTemplateScope(page int, templateID string, data []byte, states map[string]editorCompositeState) error {
	if page < 0 || page >= len(e.pages) {
		return fmt.Errorf("page index %d out of range", page)
	}
	return e.Transaction(func(_ *Editor) error {
		r, err := e.reader(nil)
		if err != nil {
			return err
		}
		defer r.Close()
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
			if len(existing) == 0 && len(states) == 0 || reflect.DeepEqual(existing, states) {
				return nil
			}
			before := e.source
			after := *before
			statesByID := maps.Clone(after.templateStates)
			if statesByID == nil {
				statesByID = make(map[string]map[string]editorCompositeState)
			}
			if len(states) == 0 {
				delete(statesByID, stateKey)
			} else {
				statesByID[stateKey] = maps.Clone(states)
			}
			after.templateStates = statesByID
			e.source = &after
			if change := e.recordChangeScope(EditorChanges{All: true}); change != nil {
				change.undo = func(e *Editor) {
					e.source = before
					e.invalidateSourceFontCache(false)
					e.alignSourceRuntime()
				}
				change.redo = func(e *Editor) {
					e.source = &after
					e.alignSourceRuntime()
				}
			}
			return nil
		}
		parts := map[string][]byte{name: data}
		rootDir := strings.TrimPrefix(strings.ReplaceAll(r.rootDir, "\\", "/"), "/")
		shared := slices.ContainsFunc(doc.Pages.Page, func(ref Page) bool { return resPathFast(r, rootDir, ref.BaseLoc) == name })
		if !shared {
			for _, other := range doc.CommonData.TemplatePage {
				if !sameResourceID(other.ID, tpl.ID) && resPathFast(r, rootDir, other.BaseLoc) == name {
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
		if e.source != nil {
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
		e.fontRenderer = nil
		return nil
	})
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
