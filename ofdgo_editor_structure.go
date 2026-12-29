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
	"path"
	"slices"
	"strings"
)

// structureRemapLinks 合并按操作顺序记录的编号迁移，保留一对多关系并排除重复边
// 入参: ctx 取消上下文, remaps 图元编号迁移记录
// 返回: map[string][]string 原编号及其迁移目标, error 取消错误
func structureRemapLinks(ctx context.Context, remaps []map[string]string) (map[string][]string, error) {
	links := make(map[string][]string)
	seen := make(map[[2]string]bool)
	for _, ids := range remaps {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for from, to := range ids {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			key := [2]string{from, to}
			if from == to || seen[key] {
				continue
			}
			seen[key] = true
			links[from] = append(links[from], to)
		}
	}
	return links, ctx.Err()
}

// structureMappedIDs 沿编号迁移关系收集当前仍可达的图元，同一来源的结果不重复
// 入参: ctx 取消上下文, id 原编号, links 编号迁移关系, remaining 当前页面可达图元
// 返回: []string 保留的原编号及迁移后的编号, error 取消错误
func structureMappedIDs(ctx context.Context, id string, links map[string][]string, remaining map[string]bool) ([]string, error) {
	var result []string
	pending := []string{id}
	seen := make(map[string]bool)
	for len(pending) != 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id = pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if seen[id] {
			continue
		}
		seen[id] = true
		if remaining[id] {
			result = append(result, id)
		}
		for i := len(links[id]) - 1; i >= 0; i-- {
			pending = append(pending, links[id][i])
		}
	}
	return result, nil
}

// structurePageObjectIDs 收集页面、模板、复合资源及注释外观中的图元标识，不加载字体或图像
// 入参: ctx 取消上下文, reader 资源已加载的阅读器, page 页面引用
// 返回: map[string]bool 可达图元标识, error 页面读取或遍历错误
func structurePageObjectIDs(ctx context.Context, reader *Reader, page Page) (map[string]bool, error) {
	if _, err := reader.docContext(ctx); err != nil {
		return nil, err
	}
	isTemplate := false
	for _, tpl := range reader.currentTemplates() {
		if sameResourceID(tpl.ID, page.ID) && tpl.BaseLoc == page.BaseLoc {
			isTemplate = true
			break
		}
	}
	content, err := reader.readPageContentReadOnly(ctx, page, false, isTemplate)
	if err != nil {
		return nil, err
	}
	renderer := NewRenderer(reader, WithAnnotations(true))
	renderer.pageContext = ctx
	visitor := &structureObjectVisitor{objects: make(map[string]bool)}
	if err := renderer.WalkPage(content, visitor); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return visitor.objects, nil
}

// rewriteStructureReferences 仅改写已识别公文命名空间的叶子引用，保留其他XML字节
// 入参: ctx 取消上下文, data 原始标引, tag 标引入口, rewrite 引用映射，空标识列表表示删除引用
// 返回: []byte 修改后的标引, error 解析或取消错误
func rewriteStructureReferences(ctx context.Context, data []byte, tag CustomTag, rewrite func(string, []string) (string, []string, error)) ([]byte, error) {
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return nil, err
	}
	if !structureOfficial(tag, root.name.Space) {
		structure, err := parseStructure(ctx, data, tag)
		if err != nil {
			return nil, err
		}
		if !structureInvoiceReferences(structure) {
			return data, nil
		}
	}
	var patches []editorXMLPatch
	isRichText := tag.TypeID == richTextTagType && root.name.Space == richTextNamespace || tag.TypeID == tableTagType && root.name.Space == tableNamespace || tag.TypeID == barcodeTagType && root.name.Space == barcodeNamespace
	var walk func(*editorXML, int) (int, int, error)
	walk = func(node *editorXML, depth int) (int, int, error) {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		if depth > 128 {
			return 0, 0, fmt.Errorf("custom tag structure limit exceeded")
		}
		if node.name.Space != root.name.Space {
			return 0, 0, nil
		}
		if node.name.Local == "ObjectRef" && len(node.children) == 0 {
			value := strings.TrimSpace(editorImportText(data, node))
			ids := structureObjectIDs(value)
			if len(ids) == 0 {
				return 0, 0, nil
			}
			page, next, err := rewrite(node.attr("PageRef"), ids)
			if err != nil {
				return 0, 0, err
			}
			if len(next) == 0 {
				patches = append(patches, editorXMLPatch{start: node.start, end: node.end})
				return 1, 1, nil
			}
			if strings.Join(next, ",") != strings.Join(ids, ",") {
				var text bytes.Buffer
				_ = xml.EscapeText(&text, []byte(strings.Join(next, ",")))
				patches = append(patches, editorXMLContent(data, node, text.Bytes()))
			}
			if page != node.attr("PageRef") {
				patch, err := editorXMLAttributePatch(data, node, "PageRef", page)
				if err != nil {
					return 0, 0, err
				}
				patches = append(patches, patch)
			}
			return 1, 0, nil
		}
		patchMark := len(patches)
		totalRefs, removedRefs := 0, 0
		for _, child := range node.children {
			childTotal, childRemoved, err := walk(child, depth+1)
			if err != nil {
				return 0, 0, err
			}
			totalRefs += childTotal
			removedRefs += childRemoved
		}
		if isRichText && node.name.Local == "Entry" && totalRefs > 0 && removedRefs == totalRefs {
			patches = append(patches[:patchMark], editorXMLPatch{start: node.start, end: node.end})
		}
		return totalRefs, removedRefs, nil
	}
	if _, _, err := walk(root, 1); err != nil {
		return nil, err
	}
	if len(patches) == 0 {
		return data, nil
	}
	return editorPatchXML(data, patches), nil
}

// editorStructureIndex 读取或准备当前文档的标引索引，保留内联入口和未知扩展
// 入参: base 编辑包快照, parts 本次输出条目，可为nil
// 返回: string 索引文件路径, []byte 原文, *editorXML 容器, []*editorXML 标引入口, error 读取错误
func editorStructureIndex(base *editorSource, parts map[string][]byte) (string, []byte, *editorXML, []*editorXML, error) {
	return editorStructureIndexContext(context.Background(), base, parts)
}

// editorStructureIndexContext 读取或准备标引索引，文件读取及解析期间响应取消
// 入参: ctx 取消上下文, base 编辑包快照, parts 本次输出条目，可为nil
// 返回: string 索引路径, []byte 原文, *editorXML 容器, []*editorXML 入口, error 读取或取消错误
func editorStructureIndexContext(ctx context.Context, base *editorSource, parts map[string][]byte) (string, []byte, *editorXML, []*editorXML, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, nil, nil, err
	}
	name := base.reader.documentRoot
	if base.document.CustomTags.Path != "" {
		name = base.reader.ResPath(base.document.CustomTags.Path)
	}
	data, ok := parts[name]
	if !ok {
		var err error
		data, err = base.reader.readFileViewContext(ctx, name)
		if err != nil {
			return "", nil, nil, nil, err
		}
	}
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return "", nil, nil, nil, err
	}
	if base.document.CustomTags.Path == "" {
		container := root.child("CustomTags")
		if container == nil || len(container.children) == 0 {
			name = packageAvailableName(base.reader, nil, path.Join(base.reader.rootDir, "CustomTags.xml"))
			data, err = (&editorXML{name: xml.Name{Space: root.name.Space}}).containerXML("CustomTags", nil, nil)
			if err == nil {
				data = append([]byte(xml.Header), data...)
				root, err = parseEditorXMLContext(ctx, data)
			}
			if err != nil {
				return "", nil, nil, nil, err
			}
		} else {
			root = container
		}
	}
	var entries []*editorXML
	for _, child := range root.children {
		if child.matchesOFD("CustomTag") {
			entries = append(entries, child)
		}
	}
	return name, data, root, entries, nil
}

// editorStructureNode 按完整XML子节点索引定位，与Reader.Structure的路径一致
// 入参: root 根节点, path 从0开始的路径
// 返回: *editorXML 节点, error 路径错误
func editorStructureNode(root *editorXML, path []int) (*editorXML, error) {
	for _, index := range path {
		if index < 0 || index >= len(root.children) {
			return nil, fmt.Errorf("custom tag node not found")
		}
		root = root.children[index]
	}
	return root, nil
}

// editorCustomTagEntryXML 编码标引入口节点，parent为空时复用标准ofd前缀作用域
// 入参: parent 目标标引索引容器，可为nil, tag 标引入口
// 返回: []byte CustomTag节点XML, error 编码错误
func editorCustomTagEntryXML(parent *editorXML, tag CustomTag) ([]byte, error) {
	if parent == nil {
		parent = &editorXML{name: xml.Name{Space: ofdNamespace2016}, attrs: []xml.Attr{{Name: xml.Name{Space: "xmlns", Local: "ofd"}, Value: ofdNamespace2016}}}
	}
	var attrs ofdAttrs
	attrs.add("TypeID", tag.TypeID)
	attrs.add("NameSpace", tag.NameSpace)
	var content []byte
	if tag.SchemaLoc != "" {
		content = append(content, parent.textXML("SchemaLoc", tag.SchemaLoc)...)
	}
	content = append(content, parent.textXML("FileLoc", tag.FileLoc)...)
	return parent.containerXML("CustomTag", attrs, content)
}

// pruneStructureReferences 迁移公文图元编号并清理已删除的引用，保留未知标引和原有悬空引用
// 改动进入输出快照，由既有文档及版本隔离流程维护共享文件
// 入参: ctx 取消上下文, parts 输出覆盖条目, generated 本次编码结果及扫描记录
// 返回: map[string]bool 已清空且待淘汰的标引文件路径, error 读取、解析或取消错误
func (e *Editor) pruneStructureReferences(ctx context.Context, parts map[string][]byte, generated map[string]editorGeneratedReferences) (map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.source.document.CustomTags.Path == "" && len(e.source.document.CustomTags.CustomTag) == 0 {
		return nil, nil
	}
	tags, err := e.source.reader.CustomTagsContext(ctx)
	if err != nil {
		return nil, err
	}
	knownTags, err := e.source.reader.structureReferenceTags(ctx, tags)
	if err != nil {
		return nil, err
	}
	for i, tag := range tags {
		if tag.TypeID == textTagType && tag.NameSpace == textNamespace {
			knownTags[i] = false
		}
	}
	if !slices.Contains(knownTags, true) {
		return nil, nil
	}
	templates := e.source.reader.currentTemplates()
	pages := make(map[string]bool, len(e.pages)+len(templates))
	for _, page := range e.pages {
		pages[editorResourceID(page.ID)] = true
	}
	for _, tpl := range templates {
		if id := editorResourceID(tpl.ID); id != "" {
			pages[id] = true
		}
	}
	removedPages := make(map[string]bool)
	for id := range e.source.retiredTemplates {
		if !pages[id] {
			removedPages[id] = true
		}
	}
	removedObjects := make(map[string]map[string]bool)
	pageRemaps := make(map[string]map[string][]string)
	remainingObjects := make(map[string]map[string]bool)
	var snapshot *Reader
	defer func() {
		if snapshot != nil {
			snapshot.releaseZipScratch()
		}
	}()
	var snapshotPages map[string]Page
	sources := make(map[string]*editorSourcePage, e.source.pageLen()+len(e.source.structureObjects))
	e.source.forEachPage(func(id string, source *editorSourcePage) bool {
		sources[editorResourceID(id)] = source
		return true
	})
	for id := range e.source.structureObjects {
		if _, ok := sources[id]; !ok {
			sources[id] = nil
		}
	}
	for id := range e.structureRemaps {
		if pages[id] {
			if _, ok := sources[id]; !ok {
				sources[id] = nil
			}
		}
	}
	for key, source := range sources {
		if !pages[key] {
			removedPages[key] = true
			continue
		}
		known := e.source.structureObjects[key]
		changed := false
		if source != nil {
			_, changed = parts[e.source.reader.ResPath(source.ref.BaseLoc)]
			changed = changed && source.original != nil
		}
		if !changed && len(known) == 0 && len(e.structureRemaps[key]) == 0 {
			continue
		}
		if snapshot == nil {
			reader := e.source.reader
			files := make(map[string][]byte, len(reader.files)+len(parts))
			maps.Copy(files, reader.files)
			maps.Copy(files, parts)
			snapshot = reader.deriveView(files, reader.documentIndex, reader.selectedVersion)
			snapshot.encryption = e.encryption
			if err := snapshot.initRootContext(ctx); err != nil {
				return nil, err
			}
			doc, err := snapshot.docStructureContext(ctx)
			if err != nil {
				return nil, err
			}
			snapshotPages = make(map[string]Page, len(doc.Pages.Page)+len(doc.CommonData.TemplatePage))
			for _, page := range doc.Pages.Page {
				snapshotPages[editorResourceID(page.ID)] = page
			}
			for _, tpl := range doc.CommonData.TemplatePage {
				if id := editorResourceID(tpl.ID); id != "" {
					if _, exists := snapshotPages[id]; !exists {
						snapshotPages[id] = Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc}
					}
				}
			}
		}
		original := make(map[string]bool)
		if source != nil {
			var err error
			original, err = structurePageObjectIDs(ctx, e.source.reader, source.ref)
			if err != nil {
				return nil, err
			}
		}
		maps.Copy(original, known)
		page := snapshotPages[key]
		name := snapshot.resolvePackagePath(snapshot.ResPath(page.BaseLoc))
		scanned := generated[name]
		remaining := scanned.objects
		if remaining == nil || !scanned.matches(parts[name]) {
			var err error
			remaining, err = structurePageObjectIDs(ctx, snapshot, page)
			if err != nil {
				return nil, err
			}
		} else if snapshot.doc.Annotations != "" {
			if _, err := snapshot.docContext(ctx); err != nil {
				return nil, err
			}
			annots, err := snapshot.pageAnnotationsContext(ctx, page.ID)
			if err != nil {
				return nil, err
			}
			visitor := &structureObjectVisitor{objects: maps.Clone(remaining)}
			renderer := NewRenderer(snapshot)
			renderer.pageContext = ctx
			for _, annotation := range annots {
				if err := renderer.walkAnnotation(annotation, visitor); err != nil {
					return nil, err
				}
			}
			remaining = visitor.objects
		}
		remainingObjects[key] = remaining
		links, err := structureRemapLinks(ctx, e.structureRemaps[key])
		if err != nil {
			return nil, err
		}
		related := make(map[string][]string)
		for from, targets := range links {
			for _, to := range targets {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				related[from] = append(related[from], to)
				related[to] = append(related[to], from)
			}
		}
		for id := range remaining {
			if len(related[id]) != 0 {
				original[id] = true
			}
		}
		pending := slices.Collect(maps.Keys(original))
		for len(pending) != 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			id := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			for _, next := range related[id] {
				if !original[next] {
					original[next] = true
					pending = append(pending, next)
				}
			}
		}
		for id := range original {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if len(links[id]) != 0 {
				if pageRemaps[key] == nil {
					pageRemaps[key] = make(map[string][]string)
				}
				pageRemaps[key][id] = links[id]
			}
			if !remaining[id] {
				if removedObjects[key] == nil {
					removedObjects[key] = make(map[string]bool)
				}
				removedObjects[key][id] = true
			}
		}
	}
	if len(removedPages) == 0 && len(removedObjects) == 0 && len(pageRemaps) == 0 {
		return nil, nil
	}
	protected := make(map[string]bool)
	for index, tag := range tags {
		if !knownTags[index] {
			protected[e.source.reader.ResPath(tag.FileLoc)] = true
		}
	}
	isolated := make(map[string]string)
	originals := make(map[string][]byte)
	redirects := make(map[int]string)
	removedEntries := make(map[int]bool)
	keptFiles := make(map[string]bool)
	emptyTagFiles := make(map[string]bool)
	for index, tag := range tags {
		if !knownTags[index] {
			continue
		}
		name := e.source.reader.ResPath(tag.FileLoc)
		data, ok := originals[name]
		if !ok {
			data, ok = parts[name]
			if !ok {
				data, err = e.source.reader.readFileViewContext(ctx, name)
				if err != nil {
					return nil, err
				}
			}
			originals[name] = data
		}
		remaps := pageRemaps
		if starts := e.source.structureStarts[index]; len(starts) != 0 {
			remaps = maps.Clone(pageRemaps)
			for page, start := range starts {
				if _, tracked := remainingObjects[page]; !tracked {
					continue
				}
				var pending []map[string]string
				if start < len(e.structureRemaps[page]) {
					pending = e.structureRemaps[page][start:]
				}
				links, err := structureRemapLinks(ctx, pending)
				if err != nil {
					return nil, err
				}
				remaps[page] = links
			}
		}
		mappedObjects := make(map[string]map[string][]string)
		keptRefs := 0
		updated, err := rewriteStructureReferences(ctx, data, tag, func(page string, ids []string) (string, []string, error) {
			key := editorResourceID(page)
			if removedPages[key] {
				return page, nil, nil
			}
			kept := make([]string, 0, len(ids))
			for _, id := range ids {
				canonical := editorResourceID(id)
				if len(remaps[key][canonical]) != 0 {
					mapped, ok := mappedObjects[key][canonical]
					if !ok {
						var err error
						mapped, err = structureMappedIDs(ctx, canonical, remaps[key], remainingObjects[key])
						if err != nil {
							return "", nil, err
						}
						if mappedObjects[key] == nil {
							mappedObjects[key] = make(map[string][]string)
						}
						mappedObjects[key][canonical] = mapped
					}
					kept = append(kept, mapped...)
				} else if !removedObjects[key][canonical] {
					kept = append(kept, id)
				}
			}
			keptRefs += len(kept)
			return page, kept, nil
		})
		if err != nil {
			return nil, err
		}
		isBarcode := tag.TypeID == barcodeTagType && tag.NameSpace == barcodeNamespace
		isPayloadTag := isBarcode || tag.TypeID == richTextTagType && tag.NameSpace == richTextNamespace || tag.TypeID == tableTagType && tag.NameSpace == tableNamespace
		if !bytes.Equal(data, updated) {
			if isBarcode {
				e.pruneComposites = true
			}
			if isPayloadTag && keptRefs == 0 {
				removedEntries[index] = true
				if !protected[name] {
					emptyTagFiles[name] = true
				}
				continue
			}
			if protected[name] {
				target := isolated[name]
				if target == "" {
					target = packageAvailableName(e.source.reader, parts, path.Join(e.packageDirectory(), "Tags", "Tag.xml"))
					isolated[name] = target
				}
				redirects[index] = target
				name = target
			}
			parts[name] = updated
			keptFiles[name] = true
		} else {
			keptFiles[name] = true
		}
	}
	var retiredTags map[string]bool
	for name := range emptyTagFiles {
		if !keptFiles[name] {
			delete(parts, name)
			if retiredTags == nil {
				retiredTags = make(map[string]bool, len(emptyTagFiles))
			}
			retiredTags[name] = true
		}
	}
	if len(redirects) != 0 || len(removedEntries) != 0 {
		if err := e.patchStructureEntries(parts, redirects, removedEntries); err != nil {
			return nil, err
		}
	}
	return retiredTags, nil
}

// patchStructureEntries 一次改写或移除输出快照中的标引入口，保留同次页面及索引改动
// 入参: parts 输出覆盖条目, targets 标引入口序号及新内容路径, removed 待移除的标引入口序号集合
// 返回: error 索引读取或路径改写错误
func (e *Editor) patchStructureEntries(parts map[string][]byte, targets map[int]string, removed map[int]bool) error {
	name, data, _, entries, err := editorStructureIndex(e.source, parts)
	if err != nil {
		return err
	}
	patches := make([]editorXMLPatch, 0, len(targets)+len(removed))
	for index := range removed {
		if index < 0 || index >= len(entries) {
			return fmt.Errorf("custom tag structure not found: %d", index)
		}
		patches = append(patches, editorXMLPatch{start: entries[index].start, end: entries[index].end})
	}
	for index, target := range targets {
		if removed[index] {
			continue
		}
		if index < 0 || index >= len(entries) {
			return fmt.Errorf("custom tag structure not found: %d", index)
		}
		loc := entries[index].child("FileLoc")
		if loc == nil {
			return fmt.Errorf("custom tag requires FileLoc")
		}
		var value bytes.Buffer
		if err := xml.EscapeText(&value, []byte("/"+target)); err != nil {
			return err
		}
		patches = append(patches, editorXMLContent(data, loc, value.Bytes()))
	}
	parts[name] = editorPatchXML(data, patches)
	return nil
}

// remapStructureObjects 将图元修改和标引编号迁移作为一次操作提交，映射只作用于当前页
// 入参: page 页面索引, remaps 按修改顺序记录的编号映射, edit 图元修改
// 返回: error 图元修改错误
func (e *Editor) remapStructureObjects(page int, remaps []map[string]string, edit func() error) error {
	if len(remaps) == 0 || e.source == nil || e.source.document.CustomTags.Path == "" && len(e.source.document.CustomTags.CustomTag) == 0 {
		return edit()
	}
	return e.Transaction(func(editor *Editor) error {
		if err := edit(); err != nil {
			return err
		}
		if editor.structureRemaps == nil {
			editor.structureRemaps = make(map[string][]map[string]string)
		}
		key := editorResourceID(editor.pages[page].ID)
		next := slices.Clone(editor.structureRemaps[key])
		for _, ids := range remaps {
			if len(ids) != 0 {
				next = append(next, maps.Clone(ids))
			}
		}
		editor.structureRemaps[key] = next
		return nil
	})
}

// structureRemapStarts 记录各页面已应用的编号迁移位置，不与后续编辑共享可变状态
// 返回: map[string]int 页面编号及已应用的迁移记录数
func (e *Editor) structureRemapStarts() map[string]int {
	starts := make(map[string]int, len(e.structureRemaps))
	for page, remaps := range e.structureRemaps {
		starts[page] = len(remaps)
	}
	return starts
}

// annotationStructureSource 记录被修改注释原有的外观图元，供保存时清理失效标引
// 入参: page 页面索引, wanted 待修改注释标识
// 返回: *editorSource 保留已知图元的包快照, error 读取或遍历错误
func (e *Editor) annotationStructureSource(page int, wanted map[string]bool) (*editorSource, error) {
	base := e.source
	if base.document.CustomTags.Path == "" && len(base.document.CustomTags.CustomTag) == 0 {
		return base, nil
	}
	tags, err := base.reader.CustomTags()
	if err != nil {
		return nil, err
	}
	knownTags, err := base.reader.structureReferenceTags(context.Background(), tags)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(knownTags, true) {
		return base, nil
	}
	if _, err := base.reader.docInternal(); err != nil {
		return nil, err
	}
	if source := base.page(e.pages[page].ID); source != nil {
		if _, err := base.reader.PageContent(source.ref); err != nil {
			return nil, err
		}
	}
	annots, err := base.reader.pageAnnotationsContext(context.Background(), e.pages[page].ID)
	if err != nil {
		return nil, err
	}
	visitor := &structureObjectVisitor{objects: make(map[string]bool)}
	renderer := NewRenderer(base.reader)
	for _, annotation := range annots {
		if wanted[editorResourceID(annotation.ID)] {
			if err := renderer.walkAnnotation(annotation, visitor); err != nil {
				return nil, err
			}
		}
	}
	next := *base
	next.structureObjects = maps.Clone(base.structureObjects)
	if next.structureObjects == nil {
		next.structureObjects = make(map[string]map[string]bool)
	}
	key := editorResourceID(e.pages[page].ID)
	maps.Copy(visitor.objects, next.structureObjects[key])
	next.structureObjects[key] = visitor.objects
	return &next, nil
}

// structures 迁移所选页面的公文标引，按已迁移图元映射引用，不猜测其他行业的引用规则
// 返回: []byte 标引索引条目, error 读取、解析或取消错误
func (m *editorPageImport) structures() ([]byte, error) {
	tags, err := m.reader.CustomTagsContext(m.ctx)
	if err != nil {
		return nil, err
	}
	knownTags, err := m.reader.structureReferenceTags(m.ctx, tags)
	if err != nil {
		return nil, err
	}
	var entries []byte
	for i, tag := range tags {
		if !knownTags[i] {
			continue
		}
		data, err := m.readFile(m.reader.ResPath(tag.FileLoc))
		if err != nil {
			return nil, err
		}
		count := 0
		updated, err := rewriteStructureReferences(m.ctx, data, tag, func(page string, ids []string) (string, []string, error) {
			key := editorImportKey(page)
			if !m.pages[key] {
				if _, ok := m.templateParts[key]; !ok {
					return page, nil, nil
				}
			}
			var mapped []string
			for _, id := range ids {
				if value := m.ids[editorImportKey(id)]; value != "" {
					mapped = append(mapped, value)
				}
			}
			count += len(mapped)
			return m.ids[key], mapped, nil
		})
		if err != nil {
			return nil, err
		}
		if count == 0 {
			continue
		}
		name := packageAvailableName(m.target, m.files, path.Join(m.directory, "Tags", fmt.Sprintf("Tag_%d.xml", i)))
		m.files[name] = updated
		var content []byte
		if tag.SchemaLoc != "" {
			schema, err := m.copyData(m.reader.ResPath(tag.SchemaLoc), path.Join(m.directory, "Tags", path.Base(tag.SchemaLoc)), false)
			if err != nil {
				return nil, err
			}
			content = append(content, editorXMLText("SchemaLoc", "/"+strings.TrimPrefix(schema, "/"))...)
		}
		content = append(content, editorXMLText("FileLoc", "/"+name)...)
		var attrs ofdAttrs
		attrs.add("TypeID", tag.TypeID)
		attrs.add("NameSpace", tag.NameSpace)
		entry, err := editorXMLContainer("CustomTag", attrs, content)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry...)
	}
	return entries, nil
}

// Structure 获取当前编辑状态的标引，包括页面和图元删除后的引用调整
// 返回: []Structure 标引结构, error 快照或解析错误
func (e *Editor) Structure() ([]Structure, error) {
	r, err := e.reader(nil)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return r.Structure()
}

// AddStructure 添加独立标引及根节点，FileLoc由库分配，不接收外部内容路径
// SchemaLoc仅允许引用包内已有文件，不访问网络或验证业务Schema
// 入参: tag 类型、命名空间及可选Schema位置, root 根节点
// 返回: int 从0开始的标引索引, error 校验或提交错误
func (e *Editor) AddStructure(tag CustomTag, root StructureNode) (int, error) {
	data, err := encodeStructureNode(root)
	if err != nil {
		return 0, err
	}
	return e.addStructureXML(context.Background(), tag, data)
}

// AddStructureXML 添加XML标引原文，保留处理指令、注释、前缀及混合文本
// FileLoc由库分配，SchemaLoc仅引用包内已有文件，返回后不再引用输入数据
// 入参: tag 标引入口, data 完整XML
// 返回: int 从0开始的标引索引, error 解析、引用或提交错误
func (e *Editor) AddStructureXML(tag CustomTag, data []byte) (int, error) {
	return e.AddStructureXMLContext(context.Background(), tag, data)
}

// AddStructureXMLContext 校验并保存XML标引原文，取消或失败时不提交编辑状态
// 入参: ctx 取消上下文, tag 标引入口, data 完整XML
// 返回: int 从0开始的标引索引, error 解析、引用、提交或取消错误
func (e *Editor) AddStructureXMLContext(ctx context.Context, tag CustomTag, data []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return e.addStructureXML(ctx, tag, bytes.Clone(data))
}

// UpdateStructureXML 替换标引XML原文，保留入口属性并隔离共享内容文件
// 入参: index 标引索引, data 完整XML，返回后不再引用输入数据
// 返回: error 索引、解析、引用或提交错误
func (e *Editor) UpdateStructureXML(index int, data []byte) error {
	return e.UpdateStructureXMLContext(context.Background(), index, data)
}

// UpdateStructureXMLContext 校验并原子替换标引原文，相同内容不产生撤销记录
// 入参: ctx 取消上下文, index 标引索引, data 完整XML
// 返回: error 索引、解析、引用、提交或取消错误
func (e *Editor) UpdateStructureXMLContext(ctx context.Context, index int, data []byte) error {
	return e.editStructureContext(ctx, index, func([]byte, *editorXML, CustomTag) ([]byte, error) {
		return bytes.Clone(data), nil
	})
}

// DeleteStructure 删除标引入口，不删除正文或其他入口共享的资源
// 入参: index 从0开始的标引索引
// 返回: error 索引或提交错误
func (e *Editor) DeleteStructure(index int) error {
	if e.source == nil {
		return fmt.Errorf("custom tag structure not found: %d", index)
	}
	name, data, _, entries, err := editorStructureIndex(e.source, nil)
	if err != nil {
		return err
	}
	if index < 0 || index >= len(entries) {
		return fmt.Errorf("custom tag structure not found: %d", index)
	}
	node := entries[index]
	base := *e.source
	base.structureStarts = make(map[int]map[string]int, len(e.source.structureStarts))
	for entry, starts := range e.source.structureStarts {
		if entry < index {
			base.structureStarts[entry] = starts
		} else if entry > index {
			base.structureStarts[entry-1] = starts
		}
	}
	if locNode := node.child("FileLoc"); locNode != nil {
		target := e.source.reader.resolvePackagePath(e.source.reader.ResPath(e.source.reader.resourceLocation(name, "", strings.TrimSpace(editorImportText(data, locNode)))))
		if validPackagePath(target) {
			shared := false
			for i, other := range entries {
				if i == index {
					continue
				}
				if otherLoc := other.child("FileLoc"); otherLoc != nil {
					otherTarget := e.source.reader.resolvePackagePath(e.source.reader.ResPath(e.source.reader.resourceLocation(name, "", strings.TrimSpace(editorImportText(data, otherLoc)))))
					if otherTarget == target {
						shared = true
						break
					}
				}
			}
			if !shared {
				retired := maps.Clone(base.retiredAttachments)
				if retired == nil {
					retired = make(map[string]bool)
				}
				retired[target] = true
				base.retiredAttachments = retired
			}
		}
	}
	return e.commitAnnotationParts(&base, map[string][]byte{name: editorPatchXML(data, []editorXMLPatch{{node.start, node.end, nil}})})
}

// AddStructureNode 在指定父节点末尾添加子树，空路径表示根节点
// 入参: index 标引索引, parent 从0开始的节点路径, node 新节点及子树
// 返回: []int 新节点路径, error 校验或提交错误
func (e *Editor) AddStructureNode(index int, parent []int, node StructureNode) ([]int, error) {
	encoded, err := encodeStructureNode(node)
	if err != nil {
		return nil, err
	}
	var result []int
	err = e.editStructure(index, func(data []byte, root *editorXML, tag CustomTag) ([]byte, error) {
		target, err := editorStructureNode(root, parent)
		if err != nil {
			return nil, err
		}
		structure, err := parseStructure(context.Background(), data, tag)
		if err != nil {
			return nil, err
		}
		if (structureOfficial(tag, root.name.Space) || structureInvoiceReferences(structure)) && target.name.Space == root.name.Space && target.name.Local == "ObjectRef" {
			return nil, fmt.Errorf("ObjectRef cannot contain child nodes")
		}
		content := bytes.Clone(encoded)
		if target.open != target.end {
			content = append(bytes.Clone(data[target.open:target.close]), content...)
		}
		result = append(slices.Clone(parent), len(target.children))
		return editorPatchXML(data, []editorXMLPatch{editorXMLContent(data, target, content)}), nil
	})
	return result, err
}

// UpdateStructureNode 修改节点名称、命名空间、属性和直接文本，保留子节点、注释及处理指令
// node的Children和References必须为空，图元关联通过SetStructureReferences维护
// 入参: index 标引索引, path 从0开始的节点路径, node 节点字段
// 返回: error 校验或提交错误
func (e *Editor) UpdateStructureNode(index int, path []int, node StructureNode) error {
	if len(node.Children) != 0 || len(node.References) != 0 {
		return fmt.Errorf("use node operations to edit children or references")
	}
	return e.editStructure(index, func(data []byte, root *editorXML, _ CustomTag) ([]byte, error) {
		target, err := editorStructureNode(root, path)
		if err != nil {
			return nil, err
		}
		updated, err := updateStructureNodeXML(data, target, node)
		if err != nil {
			return nil, err
		}
		return editorPatchXML(data, []editorXMLPatch{{target.start, target.end, updated}}), nil
	})
}

// DeleteStructureNode 删除节点及其子树，根节点须通过DeleteStructure删除
// 入参: index 标引索引, path 从0开始的非空节点路径
// 返回: error 路径或提交错误
func (e *Editor) DeleteStructureNode(index int, path []int) error {
	if len(path) == 0 {
		return fmt.Errorf("delete the structure entry to remove its root")
	}
	return e.editStructure(index, func(data []byte, root *editorXML, _ CustomTag) ([]byte, error) {
		node, err := editorStructureNode(root, path)
		if err != nil {
			return nil, err
		}
		return editorPatchXML(data, []editorXMLPatch{{node.start, node.end, nil}}), nil
	})
}

// SetStructureReferences 替换公文节点的直接ObjectRef，保留其他子节点和原文
// 按输入顺序绑定图元，允许跨页和重复引用；空列表解除绑定，不修改版式内容
// 入参: index 标引索引, path 节点路径, references 页面标识和有序图元标识
// 返回: error 类型、目标校验或提交错误
func (e *Editor) SetStructureReferences(index int, path []int, references []StructureReference) error {
	return e.editStructure(index, func(data []byte, root *editorXML, tag CustomTag) ([]byte, error) {
		node, err := editorStructureNode(root, path)
		if err != nil {
			return nil, err
		}
		structure, err := parseStructure(context.Background(), data, tag)
		if err != nil {
			return nil, err
		}
		if !(structureOfficial(tag, root.name.Space) || structureInvoiceReferences(structure)) || node.name.Local == "ObjectRef" {
			return nil, fmt.Errorf("custom tag does not support ObjectRef binding")
		}
		for parent := node; parent != nil; parent = parent.parent {
			if parent.name.Space != root.name.Space {
				return nil, fmt.Errorf("cannot bind objects inside an extension namespace")
			}
		}
		var added []byte
		for _, ref := range references {
			if editorResourceID(ref.PageID) == "" || len(ref.ObjectIDs) == 0 {
				return nil, fmt.Errorf("ObjectRef requires a page and object identifiers")
			}
			for _, id := range ref.ObjectIDs {
				if editorResourceID(id) == "" {
					return nil, fmt.Errorf("invalid custom tag object identifier: %s", id)
				}
			}
			encoded, err := encodeStructureNode(StructureNode{Name: "ObjectRef", Namespace: root.name.Space, Attributes: []StructureAttribute{{Name: "PageRef", Value: ref.PageID}}, Text: strings.Join(ref.ObjectIDs, ",")})
			if err != nil {
				return nil, err
			}
			added = append(added, encoded...)
		}
		var content []byte
		if node.open != node.end {
			var patches []editorXMLPatch
			for _, child := range node.children {
				if child.name.Space == root.name.Space && child.name.Local == "ObjectRef" {
					patches = append(patches, editorXMLPatch{child.start - node.open, child.end - node.open, nil})
				}
			}
			content = editorPatchXML(data[node.open:node.close], patches)
		}
		content = append(content, added...)
		return editorPatchXML(data, []editorXMLPatch{editorXMLContent(data, node, content)}), nil
	})
}

// addStructureXML 接管独立XML数据并提交标引，复用编码或解码结果而不再次复制
// 入参: ctx 取消上下文, tag 标引入口, data 独立XML数据，提交后不再修改
// 返回: int 标引索引, error 校验、提交或取消错误
func (e *Editor) addStructureXML(ctx context.Context, tag CustomTag, data []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if strings.TrimSpace(tag.NameSpace) == "" && strings.TrimSpace(tag.TypeID) == "" || tag.FileLoc != "" {
		return 0, fmt.Errorf("custom tag requires NameSpace or TypeID and an automatically assigned FileLoc")
	}
	if !structureXMLText(tag.TypeID) || !structureXMLText(tag.NameSpace) || !structureXMLText(tag.SchemaLoc) {
		return 0, fmt.Errorf("invalid custom tag metadata")
	}
	refs, err := collectStructureReferencesStream(ctx, data, tag)
	if err != nil {
		return 0, err
	}
	objects, err := e.validateStructureRefsListContext(ctx, refs, nil)
	if err != nil {
		return 0, err
	}
	base := e.source
	if base == nil {
		base, err = e.importBaseContext(ctx)
		if err != nil {
			return 0, err
		}
	}
	if tag.SchemaLoc != "" {
		name := base.reader.ResPath(tag.SchemaLoc)
		if _, err := base.reader.readFileViewContext(ctx, name); err != nil {
			return 0, err
		}
		tag.SchemaLoc = "/" + name
	}
	tag.FileLoc = "/" + e.packageName("Tags/Tag.xml")
	if base.document.CustomTags.Path != "" && base.customTagCountReady {
		indexName := base.reader.ResPath(base.document.CustomTags.Path)
		if existing, readErr := base.reader.readFileViewContext(ctx, indexName); readErr == nil {
			entry, encErr := editorCustomTagEntryXML(nil, tag)
			if encErr == nil {
				entry = bytes.TrimPrefix(entry, []byte(xml.Header))
				if patched, ok := appendOFDXMLBeforeClosing(existing, "CustomTags", entry); ok {
					idx := base.customTagCount
					parts := map[string][]byte{strings.TrimPrefix(tag.FileLoc, "/"): data, indexName: patched}
					if err := e.commitStructurePartsContext(ctx, base, parts, objects, idx, false); err != nil {
						return 0, err
					}
					if e.source != nil {
						prev := e.source
						updated := *prev
						updated.customTagCount = idx + 1
						updated.customTagCountReady = true
						e.source = &updated
						e.syncSourceFontIndexPointer(prev, &updated)
					}
					return idx, nil
				}
			}
		}
	}
	name, index, container, entries, err := editorStructureIndexContext(ctx, base, nil)
	if err != nil {
		return 0, err
	}
	entry, err := editorCustomTagEntryXML(container, tag)
	if err != nil {
		return 0, err
	}
	parts := map[string][]byte{strings.TrimPrefix(tag.FileLoc, "/"): data}
	if container.open != container.end {
		entry = append(bytes.Clone(index[container.open:container.close]), entry...)
	}
	parts[name] = editorPatchXML(index, []editorXMLPatch{editorXMLContent(index, container, entry)})
	if base.document.CustomTags.Path == "" && name != base.reader.documentRoot {
		docName := base.reader.documentRoot
		docData, err := base.reader.readFileViewContext(ctx, docName)
		if err != nil {
			return 0, err
		}
		doc, err := parseEditorXMLContext(ctx, docData)
		if err != nil {
			return 0, err
		}
		parts[docName], err = editorXMLSetText(docData, doc, [][2]string{{"CustomTags", "/" + name}})
		if err != nil {
			return 0, err
		}
	}
	if err := e.commitStructurePartsContext(ctx, base, parts, objects, len(entries), false); err != nil {
		return 0, err
	}
	if e.source != nil {
		prev := e.source
		updated := *prev
		updated.customTagCount = len(entries) + 1
		updated.customTagCountReady = true
		e.source = &updated
		e.syncSourceFontIndexPointer(prev, &updated)
	}
	return len(entries), nil
}

// editStructure 验证完整标引后原子提交，隔离共享入口并保留未修改的XML
// 入参: index 标引索引, edit 内容变换
// 返回: error 校验、解析或提交错误
func (e *Editor) editStructure(index int, edit func([]byte, *editorXML, CustomTag) ([]byte, error)) error {
	return e.editStructureContext(context.Background(), index, edit)
}

// editStructureContext 校验并提交标引编辑，快照读取及引用遍历期间响应取消
// 入参: ctx 取消上下文, index 标引索引, edit 内容变换
// 返回: error 校验、解析、提交或取消错误
func (e *Editor) editStructureContext(ctx context.Context, index int, edit func([]byte, *editorXML, CustomTag) ([]byte, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.source == nil {
		return fmt.Errorf("custom tag structure not found: %d", index)
	}
	tags, err := e.source.reader.CustomTagsContext(ctx)
	if err != nil {
		return err
	}
	if index < 0 || index >= len(tags) {
		return fmt.Errorf("custom tag structure not found: %d", index)
	}
	tag := tags[index]
	name := e.source.reader.ResPath(tag.FileLoc)
	snapshot, err := e.Reader(ctx)
	if err != nil {
		return err
	}
	defer snapshot.Close()
	current, err := snapshot.CustomTagsContext(ctx)
	if err != nil {
		return err
	}
	if index >= len(current) {
		return fmt.Errorf("custom tag structure not found: %d", index)
	}
	data, err := snapshot.readFileViewContext(ctx, snapshot.ResPath(current[index].FileLoc))
	if err != nil {
		return err
	}
	if _, err := parseStructure(ctx, data, tag); err != nil {
		return err
	}
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return err
	}
	updated, err := edit(data, root, tag)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if bytes.Equal(data, updated) {
		return nil
	}
	tree, err := parseStructure(ctx, updated, tag)
	if err != nil {
		return err
	}
	objects, err := e.validateStructureReferencesContext(ctx, tree, tag, snapshot)
	if err != nil {
		return err
	}
	parts := make(map[string][]byte)
	name, err = e.isolateSharedTagFile(ctx, tags, index, name, "Tags/Tag.xml", parts)
	if err != nil {
		return err
	}
	parts[name] = updated
	return e.commitStructurePartsContext(ctx, e.source, parts, objects, index, true)
}

// commitStructurePartsContext 准备标引引用记录并原子提交，取消时保留原编辑状态
// 入参: ctx 取消上下文, base 原包, parts 修改条目, objects 有效图元, index 标引入口序号, existing 是否修改既有标引入口
// 返回: error 提交或取消错误
func (e *Editor) commitStructurePartsContext(ctx context.Context, base *editorSource, parts map[string][]byte, objects map[string]map[string]bool, index int, existing bool) error {
	return e.commitStructurePartsPageContext(ctx, base, parts, objects, index, -1, existing)
}

// commitStructurePartsPageContext 提交内部标引更新，page>=0时保持单页脏页范围避免多页整文档刷新
// 入参: ctx 取消上下文, base 当前包快照, parts 变更文件, objects 涉及页图元引用, index 标引序号, page 单页索引, existing 是否修改既有标引入口
// 返回: error 提交或取消错误
func (e *Editor) commitStructurePartsPageContext(ctx context.Context, base *editorSource, parts map[string][]byte, objects map[string]map[string]bool, index, page int, existing bool) error {
	next := *base
	if len(e.structureRemaps) != 0 {
		next.structureStarts = maps.Clone(base.structureStarts)
		if next.structureStarts == nil {
			next.structureStarts = make(map[int]map[string]int)
		}
		if existing {
			next.structureStarts[index] = e.structureRemapStartsForPages(base.structureStarts[index])
		} else {
			next.structureStarts[index] = e.structureRemapStarts()
		}
	}
	next.structureObjects = maps.Clone(base.structureObjects)
	if len(objects) != 0 && next.structureObjects == nil {
		next.structureObjects = make(map[string]map[string]bool)
	}
	for pageID, ids := range objects {
		if err := ctx.Err(); err != nil {
			return err
		}
		known := make(map[string]bool, len(next.structureObjects[pageID])+len(ids))
		maps.Copy(known, next.structureObjects[pageID])
		maps.Copy(known, ids)
		next.structureObjects[pageID] = known
	}
	return e.commitAnnotationPartsModeScopedContext(ctx, &next, parts, false, page)
}

// structureRemapStartsForPages 推进已物化普通页的重映射水位，并保留未物化非普通页作用域的原水位
// 入参: prev 标引入口原有水位映射
// 返回: map[string]int 更新后的水位映射
func (e *Editor) structureRemapStartsForPages(prev map[string]int) map[string]int {
	starts := maps.Clone(prev)
	if starts == nil {
		starts = make(map[string]int, len(e.structureRemaps))
	}
	for i := range e.pages {
		if key := editorResourceID(e.pages[i].ID); key != "" {
			if n := len(e.structureRemaps[key]); n != 0 {
				starts[key] = n
			}
		}
	}
	return starts
}

// hasPendingStructureRemaps 判断指定标引入口是否存在尚未物化到文件的普通页编号重映射
// 入参: base 当前包快照, index 标引入口序号
// 返回: bool 是否存在待物化的重映射
func (e *Editor) hasPendingStructureRemaps(base *editorSource, index int) bool {
	if len(e.structureRemaps) == 0 {
		return false
	}
	var starts map[string]int
	if base != nil {
		starts = base.structureStarts[index]
	}
	for i := range e.pages {
		key := editorResourceID(e.pages[i].ID)
		if key != "" && len(e.structureRemaps[key]) > starts[key] {
			return true
		}
	}
	return false
}

// readStructureTagMaterialized 读取标引文件字节，存在未物化重映射时经快照将旧编号更新为当前有效编号
// 入参: ctx 取消上下文, base 当前包快照, index 标引入口序号, name 标引包内路径
// 返回: []byte 标引XML字节, error 读取、快照或取消错误
func (e *Editor) readStructureTagMaterialized(ctx context.Context, base *editorSource, index int, name string) ([]byte, error) {
	if !e.hasPendingStructureRemaps(base, index) {
		return base.reader.readFileViewContext(ctx, name)
	}
	snapshot, err := e.Reader(ctx)
	if err != nil {
		return nil, err
	}
	defer snapshot.Close()
	current, err := snapshot.CustomTagsContext(ctx)
	if err != nil {
		return nil, err
	}
	if index < 0 || index >= len(current) {
		return nil, fmt.Errorf("custom tag structure not found: %d", index)
	}
	data, err := snapshot.readFileViewContext(ctx, snapshot.ResPath(current[index].FileLoc))
	if err != nil {
		return nil, err
	}
	return bytes.Clone(data), nil
}

// isolateSharedTagFile 在标引文件被多个入口共享时执行写时复制并重定向当前入口FileLoc
// 入参: ctx 取消上下文, tags 当前标引入口列表, index 目标标引序号, name 当前文件路径, defaultFile 默认新文件名, parts 待提交文件映射
// 返回: string 隔离后的目标文件路径, error 索引读取或重定向错误
func (e *Editor) isolateSharedTagFile(ctx context.Context, tags []CustomTag, index int, name, defaultFile string, parts map[string][]byte) (string, error) {
	for i, other := range tags {
		if i != index && e.source.reader.ResPath(other.FileLoc) == name {
			indexName, indexData, _, entries, err := editorStructureIndexContext(ctx, e.source, nil)
			if err != nil {
				return "", err
			}
			if index < 0 || index >= len(entries) {
				return "", fmt.Errorf("custom tag structure not found: %d", index)
			}
			isolated := packageAvailableName(e.source.reader, parts, e.packageName(defaultFile))
			loc := entries[index].child("FileLoc")
			if loc == nil {
				return "", fmt.Errorf("custom tag requires FileLoc")
			}
			var value bytes.Buffer
			_ = xml.EscapeText(&value, []byte("/"+isolated))
			parts[indexName] = editorPatchXML(indexData, []editorXMLPatch{editorXMLContent(indexData, loc, value.Bytes())})
			return isolated, nil
		}
	}
	return name, nil
}

// validateStructureReferencesContext 校验当前文档及版本的引用，遍历及快照读取期间响应取消
// 入参: ctx 取消上下文, root 标引树, tag 标引入口, r 可复用的编辑快照
// 返回: map[string]map[string]bool 已校验目标, error 引用或取消错误
func (e *Editor) validateStructureReferencesContext(ctx context.Context, root *StructureNode, tag CustomTag, r *Reader) (map[string]map[string]bool, error) {
	refs, err := collectStructureNodeRefs(ctx, root, tag)
	if err != nil {
		return nil, err
	}
	return e.validateStructureRefsListContext(ctx, refs, r)
}

// validateStructureRefsListContext 校验提取后的引用列表指向的页面与图元在当前文档中存在
// 入参: ctx 取消上下文, refs 图元引用列表, r 可复用的编辑快照
// 返回: map[string]map[string]bool 已校验目标, error 引用或取消错误
func (e *Editor) validateStructureRefsListContext(ctx context.Context, refs []StructureReference, r *Reader) (map[string]map[string]bool, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if r == nil {
		if fast, ok, err := e.validateStructureReferencesFast(ctx, refs); err != nil {
			return nil, err
		} else if ok {
			return fast, nil
		}
	}
	if r == nil {
		var err error
		r, err = e.Reader(ctx)
		if err != nil {
			return nil, err
		}
		defer r.Close()
	}
	doc, err := r.docContext(ctx)
	if err != nil {
		return nil, err
	}
	renderer := e.newRenderer(r)
	renderer.pageContext = ctx
	pages := signaturePageNumbers(doc)
	checked := make(map[int]map[string]bool)
	result := make(map[string]map[string]bool)
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, _ := resourceValue(pages, ref.PageID)
		if page == 0 {
			return nil, fmt.Errorf("custom tag page not found: %s", ref.PageID)
		}
		objects := checked[page]
		if objects == nil {
			content, err := r.readPageContentByIndexReadOnly(ctx, page-1, false)
			if err != nil {
				return nil, err
			}
			visitor := &structureObjectVisitor{objects: make(map[string]bool)}
			if err := renderer.WalkPage(content, visitor); err != nil {
				return nil, err
			}
			objects = visitor.objects
			checked[page] = objects
		}
		for _, id := range ref.ObjectIDs {
			if !objects[editorResourceID(id)] {
				return nil, fmt.Errorf("custom tag object not found: %s/%s", ref.PageID, id)
			}
			key := editorResourceID(ref.PageID)
			if result[key] == nil {
				result[key] = make(map[string]bool)
			}
			result[key][editorResourceID(id)] = true
		}
	}
	return result, nil
}

// validateStructureReferencesFast 优先通过内存页对象索引校验引用，避免批量添加时重复打包整本快照
// 入参: ctx 取消上下文, refs 待校验引用集合
// 返回: map[string]map[string]bool 已校验目标, bool 是否全部命中内存快路径, error 取消错误
func (e *Editor) validateStructureReferencesFast(ctx context.Context, refs []StructureReference) (map[string]map[string]bool, bool, error) {
	pageMap := make(map[string]int, len(e.pages))
	for i := range e.pages {
		if id := editorResourceID(e.pages[i].ID); id != "" {
			pageMap[id] = i
		}
	}
	result := make(map[string]map[string]bool)
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		pageKey := editorResourceID(ref.PageID)
		pageIdx, exists := pageMap[pageKey]
		if !exists {
			return nil, false, nil
		}
		content := &e.pages[pageIdx]
		if e.source != nil && e.source.page(content.ID) != nil && e.source.page(content.ID).original == nil {
			return nil, false, nil
		}
		positions := e.objectPositions(content)
		for _, id := range ref.ObjectIDs {
			objKey := editorResourceID(id)
			if objKey == "" {
				return nil, false, nil
			}
			_, found := positions[id]
			if !found && objKey != id {
				_, found = positions[objKey]
			}
			if !found {
				return nil, false, nil
			}
			if result[pageKey] == nil {
				result[pageKey] = make(map[string]bool)
			}
			result[pageKey][objKey] = true
		}
	}
	return result, true, nil
}
