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
	"encoding/xml"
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

// canReuseSourceReader 判断当前编辑器状态是否可只读复用源Reader而不重建包快照
// 返回: bool 是否可直接复用源Reader
func (e *Editor) canReuseSourceReader() bool {
	if e.source == nil || e.source.reader == nil || e.source.document == nil || len(e.resources) != 0 || e.outlines != nil || !reflect.DeepEqual(e.Info, e.source.info) || len(e.pages) != len(e.source.document.Pages.Page) {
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

// templateLocalScope 按需加载模板页自身的PageRes局部资源列表，满足只读条件时复用源Reader
// 入参: ctx 取消Context, templateID 模板标识
// 返回: []*parsedRes 模板局部资源列表, error 读取、解析或取消错误
func (e *Editor) templateLocalScope(ctx context.Context, templateID string) ([]*parsedRes, error) {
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
	if len(header.PageRes) == 0 {
		return nil, nil
	}
	return reader.collectPageResourcesContext(ctx, reader.ResPath(tpl.BaseLoc), &header)
}

// bindObjectPathScope 按目标路径绑定模板或页面局部PageRes作用域并返回恢复函数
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
		local, err := e.templateLocalScope(ctx, path.Template)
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
	tpl, err := editorTemplateDefinitionContext(ctx, reader, path.Template)
	if err != nil {
		cleanup()
		return nil, nil, nil, nil, nil, err
	}
	tplPath := reader.ResPath(tpl.BaseLoc)
	raw, err := reader.readFileViewContext(ctx, tplPath)
	if err != nil {
		cleanup()
		return nil, nil, nil, nil, nil, err
	}
	data := bytes.Clone(raw)
	root, err := newEditorCompositeNode(data)
	if err != nil {
		cleanup()
		return nil, nil, nil, nil, nil, err
	}
	root.pageID = tpl.ID
	if e.source != nil {
		root.setStates(e.source.templateStates[templateStateKey(tpl.ID)])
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
			cleanup()
			return nil, nil, nil, nil, nil, err
		}
	}
	renderer := e.newRenderer(reader)
	renderer.pageContext = ctx
	renderer.bindParsedResources(tplResources)
	root.parent, root.visible, root.boundaryInCTM = IdentityMatrix(), true, true
	if err := e.collectTemplateMembers(root, renderer); err != nil {
		cleanup()
		return nil, nil, nil, nil, nil, err
	}
	scope := root
	for depth := 0; ; depth++ {
		if err = ctx.Err(); err != nil {
			break
		}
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
			return reader, renderer, root, members, cleanup, nil
		}
		i := path.Children[depth]
		if i < 0 || i >= len(members) {
			err = fmt.Errorf("template member index %d out of range", i)
			break
		}
		scope = members[i]
	}
	cleanup()
	return nil, nil, nil, nil, nil, err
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
	for _, item := range root.children {
		if id := editorObjectID(item.object); id != "" && idCounts[id] == 1 {
			if len(root.states) != 0 {
				item.setStates(root.states)
			}
			e.restoreCompositeNodeTextLayout(item)
		}
	}
	root.expanded = true
	return nil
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
			if len(existing) == 0 && len(states) == 0 || reflect.DeepEqual(existing, states) {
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

// templateScopeKeys 收集模板操作涉及的全部标引作用域键值，含当前页、模板标识及所有绑定该模板的页面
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
	refs, err := e.TemplateReferences()
	if err != nil {
		return nil, err
	}
	for _, ref := range refs {
		if sameResourceID(ref.Template.TemplateID, templateID) {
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
		for i, other := range tags {
			if i != tagIdx && e.source.reader.ResPath(other.FileLoc) == name {
				indexName, indexData, _, idxEntries, idxErr := editorStructureIndexContext(ctx, e.source, nil)
				if idxErr != nil {
					return idxErr
				}
				name = packageAvailableName(e.source.reader, parts, e.packageName("Tags/RichText.xml"))
				loc := idxEntries[tagIdx].child("FileLoc")
				if loc == nil {
					return fmt.Errorf("custom tag requires FileLoc")
				}
				var value bytes.Buffer
				_ = xml.EscapeText(&value, []byte("/"+name))
				parts[indexName] = editorPatchXML(indexData, []editorXMLPatch{editorXMLContent(indexData, loc, value.Bytes())})
				break
			}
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
