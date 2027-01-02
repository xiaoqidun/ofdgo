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
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
)

// editorDocumentIdentity 标记编辑状态所属的逻辑文档与版本代次，不持有页面或资源数据
type editorDocumentIdentity struct {
	directory string
	docToken  uint64
	version   string
	verToken  uint64
}

// DocumentImportOptions 整文档导入选项
// AllowDecrypted显式允许解密来源导入未加密目标
// OnProgress报告documents、resources、commit阶段，total为0表示总量未知
// 回调返回错误则放弃导入，回调不可重入修改编辑器
type DocumentImportOptions struct {
	AllowDecrypted bool
	OnProgress     func(stage string, completed, total int) error
}

// editorDocumentImport 保存文档依赖及原始引用位置
type editorDocumentImport struct {
	ctx          context.Context
	source       *Reader
	selectedDocs []int
	files        map[string]*versionEditFile
	borrowed     map[string]bool
	kinds        map[string]int
	queue        []string
	progress     editorProgress
}

// editorVersionTokenKey 构造逻辑文档目录与版本标识的代次键
// 入参: directory 规范化文档目录, version 版本标识
// 返回: string 复合代次键
func editorVersionTokenKey(directory, version string) string {
	return directory + "\x00" + version
}

// editorDocBodyDirectory 解析文档入口对应的逻辑包内目录，兼容仅含版本入口的文档
// 入参: ctx 取消上下文, reader 包阅读器, body 文档入口
// 返回: string 规范化文档目录
func editorDocBodyDirectory(ctx context.Context, reader *Reader, body DocBody) string {
	if root := cleanPackagePath(body.DocRoot); root != "" && root != "." {
		return cleanPackagePath(path.Dir(root))
	}
	if body.Versions != nil {
		for _, ver := range body.Versions.Version {
			loc := cleanPackagePath(resolveResourcePath("OFD.xml", "", ver.BaseLoc))
			if loc == "" {
				continue
			}
			data, err := reader.readFileViewContext(ctx, loc)
			if err != nil {
				continue
			}
			var desc struct {
				DocRoot string `xml:"DocRoot"`
			}
			if err := xml.Unmarshal(data, &desc); err == nil {
				if root := cleanPackagePath(resolveResourcePath(loc, "", desc.DocRoot)); root != "" && root != "." {
					return cleanPackagePath(path.Dir(root))
				}
			}
		}
	}
	return ""
}

// documentImportVersion 合并OFD格式版本
// 入参: target 目标版本, source 来源版本
// 返回: string 合并版本, error 版本错误
func documentImportVersion(target, source string) (string, error) {
	if source == "" || source == target {
		return target, nil
	}
	if target == "" {
		return source, nil
	}
	if (source == "1.0" || source == "1.1") && (target == "1.0" || target == "1.1") {
		return "1.1", nil
	}
	return "", fmt.Errorf("cannot merge OFD versions %q and %q", target, source)
}

// documentImportOccupied 保留目标全部文档及版本的已声明路径
// 入参: ctx 取消上下文, reader 目标阅读器, data 根索引原文, root 根索引节点
// 返回: map[string][]byte 占用路径, error 扫描错误
func documentImportOccupied(ctx context.Context, reader *Reader, data []byte, root *editorXML) (map[string][]byte, error) {
	migration := &editorDocumentImport{ctx: ctx, source: reader, files: make(map[string]*versionEditFile),
		kinds: make(map[string]int), progress: editorProgress(nil).withContext(ctx)}
	file := &versionEditFile{reader: reader, name: "OFD.xml", data: data}
	for _, body := range root.children {
		if body.matchesOFD("DocBody") {
			if err := migration.collect(file, root, body, ""); err != nil {
				return nil, err
			}
		}
	}
	if err := migration.load(true); err != nil {
		return nil, err
	}
	occupied := make(map[string][]byte, len(migration.kinds))
	for name := range migration.kinds {
		occupied[name] = nil
	}
	return occupied, nil
}

// documentImportTopDirs 收集目标包已占用的顶层目录与根级条目名称（小写规范化）
// 入参: reader 目标阅读器, occupied 目标文档已声明路径
// 返回: map[string]bool 已占用的顶层名称集合
func documentImportTopDirs(reader *Reader, occupied map[string][]byte) map[string]bool {
	used := make(map[string]bool)
	record := func(raw string) {
		clean := cleanPackagePath(raw)
		if clean == "" || clean == "." || clean == "OFD.xml" {
			return
		}
		top, _, _ := strings.Cut(clean, "/")
		if top != "" {
			used[strings.ToLower(top)] = true
		}
	}
	for name := range occupied {
		record(name)
	}
	for name := range reader.ensureFileNames() {
		record(name)
	}
	for name := range reader.files {
		record(name)
	}
	return used
}

// documentImportSourceTopDirs 提取待导入文档集合使用的独立顶层目录列表及是否存在根级文档入口
// 入参: ofdData 来源OFD.xml原文, root 来源OFD根节点, indexes 待导入文档索引, migration 已收集的依赖迁移状态
// 返回: []string 有序去重的顶层目录名, bool 是否存在包根目录文档
func documentImportSourceTopDirs(ofdData []byte, root *editorXML, indexes []int, migration *editorDocumentImport) ([]string, bool) {
	var tops []string
	seen := make(map[string]bool)
	hasRootDoc := false
	addPath := func(loc string) {
		clean := cleanPackagePath(loc)
		if !validPackagePath(clean) {
			return
		}
		if top, _, ok := strings.Cut(clean, "/"); ok {
			if !seen[top] {
				seen[top] = true
				tops = append(tops, top)
			}
		} else {
			hasRootDoc = true
		}
	}
	for _, index := range indexes {
		body := root.childAt("DocBody", index)
		if body == nil {
			continue
		}
		if docRoot := body.child("DocRoot"); docRoot != nil {
			addPath(resolveResourcePath("OFD.xml", "", editorImportText(ofdData, docRoot)))
		}
		if sig := body.child("Signatures"); sig != nil {
			addPath(resolveResourcePath("OFD.xml", "", editorImportText(ofdData, sig)))
		}
		if info := body.child("DocInfo"); info != nil {
			if cover := info.child("Cover"); cover != nil {
				addPath(resolveResourcePath("OFD.xml", "", editorImportText(ofdData, cover)))
			}
		}
		if versions := body.child("Versions"); versions != nil {
			for _, ver := range versions.children {
				if !ver.matchesOFD("Version") {
					continue
				}
				verLoc := resolveResourcePath("OFD.xml", "", ver.attr("BaseLoc"))
				addPath(verLoc)
				if vf := migration.files[verLoc]; vf != nil {
					for _, link := range vf.links {
						if link.attribute == "" && link.node != nil && link.node.matchesOFD("DocRoot") {
							addPath(link.target)
						}
					}
				}
			}
		}
	}
	return tops, hasRootDoc
}

// nextDocumentImportTopDir 按Doc_N命名序列分配尚未被占用的顶层目录名
// 入参: used 已占用的顶层名称集合（小写键）
// 返回: string 新的独立顶层目录名
func nextDocumentImportTopDir(used map[string]bool) string {
	for n := 0; ; n++ {
		candidate := "Doc_" + strconv.Itoa(n)
		if !used[strings.ToLower(candidate)] {
			return candidate
		}
	}
}

// DocumentCount 获取编辑包内的文档数量，新建编辑器包含一个当前文档
// 返回: int 文档数量
func (e *Editor) DocumentCount() int {
	if e.source == nil {
		return 1
	}
	return e.source.reader.DocumentCount()
}

// DocumentIndex 获取当前编辑文档索引，从0开始
// 返回: int 文档索引
func (e *Editor) DocumentIndex() int {
	if e.source == nil {
		return 0
	}
	return e.source.reader.DocumentIndex()
}

// SelectDocument 切换当前编辑的文档，保留各文档未保存修改，可通过Undo撤销
// 入参: index 文档索引，从0开始
// 返回: error 切换错误
func (e *Editor) SelectDocument(index int) error {
	return e.SelectDocumentContext(context.Background(), index)
}

// SelectDocumentContext 切换当前编辑的文档并保留未保存修改，取消或失败时不改变编辑状态和历史
// 入参: ctx 取消上下文, index 文档索引，从0开始
// 返回: error 切换或取消错误
func (e *Editor) SelectDocumentContext(ctx context.Context, index int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !e.materializingPending {
		if err := e.EnsureComplete(ctx); err != nil {
			return err
		}
	}
	if index < 0 || index >= e.DocumentCount() {
		return fmt.Errorf("document index %d out of range", index)
	}
	if index == e.DocumentIndex() {
		return ctx.Err()
	}
	reader, retiredTags, err := e.snapshotReader(ctx, nil)
	if err != nil {
		return err
	}
	defer reader.Close()
	target, err := reader.DocumentContext(ctx, index)
	if err != nil {
		return err
	}
	defer target.Close()
	before := e.transactionSnapshot()
	next := *e
	if err := next.adoptDocumentReader(ctx, target, retiredTags, false); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	*e = next
	e.recordTransaction(before, EditorChanges{All: true, FontsChanged: true, FontsOverwritten: true})
	return nil
}

// DocumentInfo 获取指定文档信息的独立副本，不切换当前文档
// 入参: index 文档索引，从0开始
// 返回: DocInfo 文档信息, error 索引错误
func (e *Editor) DocumentInfo(index int) (DocInfo, error) {
	if e.pendingImport != nil && !e.materializingPending && index != e.DocumentIndex() {
		if err := e.EnsureComplete(context.Background()); err != nil {
			return DocInfo{}, err
		}
	}
	if index < 0 || index >= e.DocumentCount() {
		return DocInfo{}, fmt.Errorf("document index %d out of range", index)
	}
	if index == e.DocumentIndex() {
		return cloneEditorData(e.Info), nil
	}
	info := cloneEditorData(e.source.reader.ofd.DocBody[index].DocInfo)
	if info.CustomDatas != nil {
		for i := range info.CustomDatas.CustomData {
			info.CustomDatas.CustomData[i].sourceIndex = i + 1
		}
	}
	return info, nil
}

// SetDocumentInfo 修改指定文档信息，保留扩展内容，不切换当前文档，可通过Undo撤销
// 入参: index 文档索引，从0开始, info 文档信息
// 返回: error 修改错误
func (e *Editor) SetDocumentInfo(index int, info DocInfo) error {
	return e.SetDocumentInfoContext(context.Background(), index, info)
}

// SetDocumentInfoContext 修改文档信息，取消或失败时保留元数据和撤销历史
// 入参: ctx 取消上下文, index 文档索引，从0开始, info 文档信息
// 返回: error 修改或取消错误
func (e *Editor) SetDocumentInfoContext(ctx context.Context, index int, info DocInfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	before, err := e.DocumentInfo(index)
	if err != nil {
		return err
	}
	if docInfoEqual(before, info) {
		return ctx.Err()
	}
	if index == e.DocumentIndex() {
		if err := ctx.Err(); err != nil {
			return err
		}
		e.SetInfo(info)
		return nil
	}
	return e.editDocumentsWithVersion(ctx, true, e.source != nil, func(reader *Reader, data []byte, _ *editorXML) (int, error) {
		updated, err := editorUpdateInfoXML(data, NewEditor().Info.DocID, index, before, info)
		if err != nil {
			return 0, err
		}
		ofdPath := reader.resolvePackagePath("OFD.xml")
		reader.files[ofdPath] = updated
		reader.clearPackageFileDeleted(ofdPath)
		return reader.DocumentIndex(), nil
	})
}

// AddDocument 在包内插入含一页的空白文档并选中，不修改输入包
// 当前文档的修改保留，新文档使用独立目录和文档标识；可通过Undo撤销
// 入参: title 文档标题, width 页面宽度, height 页面高度, at 插入位置，从0开始，可等于文档数量
// 返回: int 新文档索引, error 创建错误
func (e *Editor) AddDocument(title string, width, height float64, at int) (int, error) {
	return e.AddDocumentContext(context.Background(), title, width, height, at)
}

// AddDocumentContext 插入并选中空白文档，取消或失败时保留原包和撤销历史
// 入参: ctx 取消上下文, title 文档标题, width 页面宽度, height 页面高度, at 插入位置，从0开始，可等于文档数量
// 返回: int 新文档索引, error 创建或取消错误
func (e *Editor) AddDocumentContext(ctx context.Context, title string, width, height float64, at int) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if e.pendingImport != nil && !e.materializingPending {
		if err := e.EnsureComplete(ctx); err != nil {
			return 0, err
		}
	}
	if at < 0 || at > e.DocumentCount() {
		return 0, fmt.Errorf("document index %d out of range", at)
	}
	created := NewEditor()
	created.Info.Title = title
	if _, err := created.AddPage(width, height); err != nil {
		return 0, err
	}
	var addedDir string
	err := e.editDocumentsWithIdentity(ctx, false, false, func(reader *Reader, data []byte, root *editorXML) (int, error) {
		occupied := make(map[string]bool)
		ignoreCase := reader.compatibility.ignorePathCase()
		for name := range reader.ensureFileNames() {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			directory, _, _ := strings.Cut(name, "/")
			if ignoreCase {
				directory = strings.ToLower(directory)
			}
			occupied[directory] = true
		}
		directory := ""
		for number := 0; ; number++ {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			candidate := fmt.Sprintf("Doc_%d", number)
			key := candidate
			if ignoreCase {
				key = strings.ToLower(candidate)
			}
			if !occupied[key] {
				directory = candidate
				break
			}
		}
		addedDir = directory
		createdReader, err := created.Reader(ctx)
		if err != nil {
			return 0, err
		}
		defer createdReader.Close()
		for name, content := range createdReader.files {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if strings.EqualFold(name, "OFD.xml") {
				continue
			}
			target := directory + strings.TrimPrefix(name, "Doc_0")
			reader.files[target] = content
			reader.clearPackageFileDeleted(target)
		}
		for name, page := range createdReader.currentMemPages() {
			if page == nil {
				continue
			}
			if _, exists := createdReader.files[name]; exists {
				continue
			}
			pageData, encErr := encodeOFDXMLContext(ctx, func(x *ofdXML) { x.page(*page) })
			if encErr != nil {
				return 0, encErr
			}
			target := directory + strings.TrimPrefix(name, "Doc_0")
			reader.files[target] = pageData
			reader.clearPackageFileDeleted(target)
		}
		body, err := encodeOFDXML(func(x *ofdXML) {
			x.root("DocBody", nil)
			x.start("DocInfo", nil)
			for _, field := range [][2]string{{"DocID", created.Info.DocID}, {"Title", title}, {"CreationDate", created.Info.CreationDate}, {"Creator", ofdCreator}} {
				if field[1] != "" {
					x.text(field[0], field[1])
				}
			}
			x.end("DocInfo")
			x.text("DocRoot", directory+"/Document.xml")
			x.end("DocBody")
		})
		if err != nil {
			return 0, err
		}
		position := root.close
		if existing := root.childAt("DocBody", at); existing != nil {
			position = existing.start
		}
		ofdPath := reader.resolvePackagePath("OFD.xml")
		reader.files[ofdPath] = editorPatchXML(data, []editorXMLPatch{{position, position, bytes.TrimPrefix(body, []byte(xml.Header))}})
		reader.clearPackageFileDeleted(ofdPath)
		return at, nil
	}, func(next *Editor, _ *Reader) {
		next.allocateDocumentToken(addedDir)
	})
	if err != nil {
		return 0, err
	}
	return at, nil
}

// RenameDocument 修改指定文档标题，保留其余元数据和内容，可通过Undo撤销
// 入参: index 文档索引，从0开始, title 标题，空值移除标题
// 返回: error 修改错误
func (e *Editor) RenameDocument(index int, title string) error {
	return e.RenameDocumentContext(context.Background(), index, title)
}

// RenameDocumentContext 修改文档标题，取消或失败时保留其他元数据和撤销历史
// 入参: ctx 取消上下文, index 文档索引，从0开始, title 标题，空值移除标题
// 返回: error 修改或取消错误
func (e *Editor) RenameDocumentContext(ctx context.Context, index int, title string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := e.DocumentInfo(index)
	if err != nil {
		return err
	}
	info.Title = title
	return e.SetDocumentInfoContext(ctx, index, info)
}

// MoveDocument 调整包内文档顺序，当前文档随条目移动，不重写内容，可通过Undo撤销
// 入参: from 原文档索引, to 目标索引，均从0开始
// 返回: error 移动错误
func (e *Editor) MoveDocument(from, to int) error {
	return e.MoveDocumentContext(context.Background(), from, to)
}

// MoveDocumentContext 调整文档顺序，取消或失败时保留当前文档和撤销历史
// 入参: ctx 取消上下文, from 原文档索引, to 目标索引，均从0开始
// 返回: error 移动或取消错误
func (e *Editor) MoveDocumentContext(ctx context.Context, from, to int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !e.materializingPending {
		if err := e.EnsureComplete(ctx); err != nil {
			return err
		}
	}
	if from < 0 || from >= e.DocumentCount() || to < 0 || to >= e.DocumentCount() {
		return fmt.Errorf("document index out of range")
	}
	if from == to {
		return nil
	}
	return e.editDocumentsWithVersion(ctx, true, e.source != nil, func(reader *Reader, data []byte, root *editorXML) (int, error) {
		nodes := make([]*editorXML, 0, reader.DocumentCount())
		bodies := make([][]byte, 0, reader.DocumentCount())
		for _, body := range root.children {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if body.matchesOFD("DocBody") {
				nodes = append(nodes, body)
				bodies = append(bodies, data[body.start:body.end])
			}
		}
		if len(nodes) != reader.DocumentCount() {
			return 0, fmt.Errorf("document entry count mismatch")
		}
		moveEditorItem(bodies, from, to)
		var patches []editorXMLPatch
		for index, content := range bodies {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			body := nodes[index]
			patches = append(patches, editorXMLPatch{body.start, body.end, content})
		}
		ofdPath := reader.resolvePackagePath("OFD.xml")
		reader.files[ofdPath] = editorPatchXML(data, patches)
		reader.clearPackageFileDeleted(ofdPath)
		selected := reader.DocumentIndex()
		if selected == from {
			selected = to
		} else if from < selected && to >= selected {
			selected--
		} else if from > selected && to <= selected {
			selected++
		}
		return selected, nil
	})
}

// DeleteDocument 删除指定文档并清理独占文件，保留其他文档的共享资源，可通过Undo撤销
// 包内至少保留一个文档；删除当前文档时选中后一个，末尾则选中前一个
// 原签名保留，修改根索引或受保护文件可能使原签名失效
// 入参: index 文档索引，从0开始
// 返回: error 删除错误
func (e *Editor) DeleteDocument(index int) error {
	return e.DeleteDocumentContext(context.Background(), index)
}

// DeleteDocumentContext 删除指定文档及其独占文件，取消或失败时保留当前状态和撤销历史
// 包内至少保留一个文档，其他文档及版本仍在使用的文件不删除
// 入参: ctx 取消上下文, index 文档索引，从0开始
// 返回: error 删除或取消错误
func (e *Editor) DeleteDocumentContext(ctx context.Context, index int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !e.materializingPending {
		if err := e.EnsureComplete(ctx); err != nil {
			return err
		}
	}
	if index < 0 || index >= e.DocumentCount() {
		return fmt.Errorf("document index %d out of range", index)
	}
	if e.DocumentCount() == 1 {
		return fmt.Errorf("package must contain at least one document")
	}
	stay := index != e.DocumentIndex()
	var removedDir string
	return e.editDocumentsWithIdentity(ctx, stay, stay && e.source != nil, func(reader *Reader, data []byte, root *editorXML) (int, error) {
		removed, err := reader.documentFilesScoped(ctx, index)
		if err != nil {
			return 0, err
		}
		var others []int
		for other := range reader.ofd.DocBody {
			if other != index {
				others = append(others, other)
			}
		}
		kept, err := reader.documentFilesScoped(ctx, others...)
		if err != nil {
			return 0, err
		}
		signedKept, digestRefs, err := reader.documentSignatureReferences(ctx, others, true)
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return 0, err
		}
		maps.Copy(kept, signedKept)
		candidateLists := make(map[string]bool)
		otherVersions := make(map[int][]DocumentVersionInfo, len(others))
		for docIdx, docBody := range reader.ofd.DocBody {
			if strings.TrimSpace(docBody.Signatures) != "" {
				if clean := reader.resolvePackagePath(resolveResourcePath("OFD.xml", "", docBody.Signatures)); validPackagePath(clean) && kept[clean] {
					candidateLists[clean] = true
				}
			}
			if docBody.versioned {
				vers, verErr := reader.documentVersionsForIndex(ctx, docIdx)
				if verErr != nil {
					return 0, verErr
				}
				if docIdx != index {
					otherVersions[docIdx] = vers
				}
				for _, ver := range vers {
					for _, vf := range ver.Files {
						clean := reader.resolvePackagePath(vf.Location)
						if validPackagePath(clean) && !strings.EqualFold(clean, "OFD.xml") && kept[clean] && strings.EqualFold(path.Ext(clean), ".xml") && reader.hasPackageFile(clean) {
							candidateLists[clean] = true
						}
					}
				}
			}
		}
		updatedLists := make(map[string][]byte)
		isolatedLists := make(map[string]string)
		for _, sigListPath := range slices.Sorted(maps.Keys(candidateLists)) {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			listData, readErr := reader.readFileViewContext(ctx, sigListPath)
			if readErr != nil {
				return 0, readErr
			}
			var probe struct {
				XMLName xml.Name `xml:"Signatures"`
			}
			if xml.Unmarshal(listData, &probe) != nil || probe.XMLName.Local != "Signatures" || classifyOFDNamespace(probe.XMLName.Space) == ofdXMLUnknown {
				continue
			}
			prunedData, pruneErr := reader.pruneDetachedSharedSignatureList(ctx, sigListPath, listData, index, nil)
			if pruneErr != nil {
				return 0, pruneErr
			}
			if prunedData == nil {
				continue
			}
			if !digestRefs[sigListPath] {
				updatedLists[sigListPath] = prunedData
			} else {
				newListPath := packageAvailableName(reader, updatedLists, sigListPath)
				updatedLists[newListPath] = prunedData
				isolatedLists[sigListPath] = newListPath
			}
		}
		replacedInVer := make(map[string]map[string]bool)
		if len(isolatedLists) != 0 {
			merged := maps.Clone(reader.files)
			if merged == nil {
				merged = make(map[string][]byte, len(updatedLists))
			}
			maps.Copy(merged, updatedLists)
			for _, otherIdx := range others {
				otherVers := otherVersions[otherIdx]
				if len(otherVers) == 0 {
					continue
				}
				otherView := reader.deriveView(merged, otherIdx, nil)
				for _, ver := range otherVers {
					verLoc := reader.resolvePackagePath(ver.Location)
					if !validPackagePath(verLoc) || signedKept[verLoc] {
						continue
					}
					for _, vf := range ver.Files {
						clean := reader.resolvePackagePath(vf.Location)
						newListPath := isolatedLists[clean]
						if newListPath == "" {
							continue
						}
						_, updatedVer, updateErr := signatureUpdateVersionManifest(ctx, otherView, verLoc, clean, newListPath, []string{newListPath}, nil)
						if updateErr != nil {
							otherView.releaseZipScratch()
							return 0, updateErr
						}
						if updatedVer != nil {
							updatedLists[verLoc] = updatedVer
							merged[verLoc] = updatedVer
							if replacedInVer[verLoc] == nil {
								replacedInVer[verLoc] = make(map[string]bool)
							}
							replacedInVer[verLoc][clean] = true
						}
					}
				}
				otherView.releaseZipScratch()
			}
		}
		retainedLists := make(map[string]bool)
		for _, otherIdx := range others {
			otherBody := reader.ofd.DocBody[otherIdx]
			if strings.TrimSpace(otherBody.Signatures) != "" {
				if clean := reader.resolvePackagePath(resolveResourcePath("OFD.xml", "", otherBody.Signatures)); validPackagePath(clean) {
					if newPath := isolatedLists[clean]; newPath != "" {
						retainedLists[newPath] = true
					} else {
						retainedLists[clean] = true
					}
				}
			}
			for _, ver := range otherVersions[otherIdx] {
				verLoc := reader.resolvePackagePath(ver.Location)
				for _, vf := range ver.Files {
					clean := reader.resolvePackagePath(vf.Location)
					if !validPackagePath(clean) || strings.EqualFold(clean, "OFD.xml") || !strings.EqualFold(path.Ext(clean), ".xml") {
						continue
					}
					if newPath := isolatedLists[clean]; newPath != "" && replacedInVer[verLoc][clean] {
						retainedLists[newPath] = true
					} else {
						retainedLists[clean] = true
					}
				}
			}
		}
		for _, sigListPath := range slices.Sorted(maps.Keys(retainedLists)) {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			listData, ok := updatedLists[sigListPath]
			if !ok {
				var readErr error
				listData, readErr = reader.readFileViewContext(ctx, sigListPath)
				if readErr != nil {
					if ctx.Err() != nil {
						return 0, ctx.Err()
					}
					continue
				}
			}
			var probe struct {
				XMLName xml.Name `xml:"Signatures"`
				Signatures
			}
			if xml.Unmarshal(listData, &probe) != nil || probe.XMLName.Local != "Signatures" || classifyOFDNamespace(probe.XMLName.Space) == ofdXMLUnknown {
				continue
			}
			kept[sigListPath] = true
			for _, entry := range probe.List {
				sigPath := cleanPackagePath(signatureRefPath(sigListPath, entry.BaseLoc))
				if !validPackagePath(sigPath) {
					continue
				}
				if owned, _, sigErr := reader.signatureRemovalFiles(ctx, sigPath); sigErr == nil {
					maps.Copy(kept, owned)
				} else if ctx.Err() != nil {
					return 0, ctx.Err()
				} else if reader.hasPackageFile(sigPath) {
					kept[reader.resolvePackagePath(sigPath)] = true
				}
			}
		}
		directory := path.Dir(cleanPackagePath(reader.ofd.DocBody[index].DocRoot))
		sharedDir := false
		if directory != "." {
			prefix := directory + "/"
			for otherIdx, body := range reader.ofd.DocBody {
				if otherIdx == index {
					continue
				}
				if name := cleanPackagePath(body.DocRoot); name != "" && strings.HasPrefix(name, prefix) {
					sharedDir = true
					break
				}
				if body.Versions != nil {
					for _, ver := range body.Versions.Version {
						if vloc := cleanPackagePath(resolveResourcePath("OFD.xml", "", ver.BaseLoc)); vloc != "" && strings.HasPrefix(vloc, prefix) {
							sharedDir = true
							break
						}
					}
				}
				if sharedDir {
					break
				}
			}
			if !sharedDir {
				for name := range kept {
					if strings.HasPrefix(name, prefix) {
						sharedDir = true
						break
					}
				}
			}
			if !sharedDir {
				for name := range reader.ensureFileNames() {
					if err := ctx.Err(); err != nil {
						return 0, err
					}
					if strings.HasPrefix(name, prefix) {
						removed[name] = true
					}
				}
			}
		}
		targetDir := editorDocBodyDirectory(ctx, reader, reader.ofd.DocBody[index])
		removedDir = ""
		if targetDir != "" && !sharedDir {
			dirShared := false
			for otherIdx, body := range reader.ofd.DocBody {
				if otherIdx != index && editorDocBodyDirectory(ctx, reader, body) == targetDir {
					dirShared = true
					break
				}
			}
			if !dirShared {
				removedDir = targetDir
			}
		}
		for name := range kept {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			delete(removed, name)
		}
		ofdPath := reader.resolvePackagePath("OFD.xml")
		delete(removed, "OFD.xml")
		delete(removed, ofdPath)
		for name := range reader.files {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if removed[name] {
				delete(reader.files, name)
			}
		}
		if len(removed) != 0 {
			if reader.fastZip != nil && reader.zip == nil {
				reader.markPackageFilesDeleted(removed)
			} else if reader.zip != nil {
				pruneReaderZip(reader, func(file *zip.File) bool {
					return !removed[cleanPackagePath(file.Name)]
				})
			}
		}
		if src := reader.encryptedSource(); src != nil {
			reader.setEncryptedSource(src.omit(removed))
		}
		if len(updatedLists) != 0 {
			if reader.files == nil {
				reader.files = make(map[string][]byte, len(updatedLists)+1)
			}
			maps.Copy(reader.files, updatedLists)
			for name := range updatedLists {
				reader.clearPackageFileDeleted(name)
			}
		}
		body := root.childAt("DocBody", index)
		ofdPatches := []editorXMLPatch{{start: body.start, end: body.end}}
		if len(isolatedLists) != 0 {
			for _, otherIdx := range others {
				otherBody := root.childAt("DocBody", otherIdx)
				if otherBody == nil {
					continue
				}
				sigNode := otherBody.child("Signatures")
				if sigNode == nil {
					continue
				}
				origPath := reader.resolvePackagePath(resolveResourcePath("OFD.xml", "", editorImportText(data, sigNode)))
				if newListPath := isolatedLists[origPath]; newListPath != "" {
					ofdPatches = append(ofdPatches, editorXMLContent(data, sigNode, editorFontXMLText("/"+newListPath)))
				}
			}
		}
		reader.files[ofdPath] = editorPatchXML(data, ofdPatches)
		reader.clearPackageFileDeleted(ofdPath)
		selected := reader.DocumentIndex()
		if selected > index {
			selected--
		} else if selected == index {
			selected = min(index, reader.DocumentCount()-2)
		}
		return selected, nil
	}, func(next *Editor, _ *Reader) {
		if removedDir != "" {
			next.deleteDocumentToken(removedDir)
		}
	})
}

// editDocumentsWithIdentity 在独立快照中修改文档入口并同步更新逻辑文档与版本代次
// 入参: ctx 取消上下文, keepVersion 是否保留已选历史版本, sameDoc 是否停留在当前逻辑文档与版本, edit 修改包快照并返回新的当前文档索引, afterAdopt 提交前更新代次的回调
// 返回: error 修改或取消错误
func (e *Editor) editDocumentsWithIdentity(ctx context.Context, keepVersion, sameDoc bool, edit func(*Reader, []byte, *editorXML) (int, error), afterAdopt func(*Editor, *Reader)) error {
	if e.pendingImport != nil && !e.materializingPending {
		if err := e.EnsureComplete(ctx); err != nil {
			return err
		}
	}
	reader, retiredTags, err := e.snapshotReader(ctx, nil)
	if err != nil {
		return err
	}
	defer reader.Close()
	return e.editDocumentSnapshotCore(ctx, reader, retiredTags, keepVersion, func(r *Reader, data []byte, root *editorXML) (int, bool, error) {
		index, editErr := edit(r, data, root)
		return index, sameDoc, editErr
	}, afterAdopt)
}

// editDocumentsWithVersion 在独立快照中修改文档入口并显式控制是否保留当前版本与同文档会话状态
// 入参: ctx 取消上下文, keepVersion 是否保留已选历史版本, sameDoc 是否停留在当前逻辑文档与版本, edit 修改包快照并返回新的当前文档索引
// 返回: error 修改或取消错误
func (e *Editor) editDocumentsWithVersion(ctx context.Context, keepVersion, sameDoc bool, edit func(*Reader, []byte, *editorXML) (int, error)) error {
	return e.editDocumentsWithIdentity(ctx, keepVersion, sameDoc, edit, nil)
}

// editDocumentSnapshotWithRetired 修改已有独立快照的文档入口，按调用方指定保留或清空历史版本选择与会话状态
// 入参: ctx 取消上下文, reader 包含当前编辑内容的独立快照, retiredTags 已淘汰的旧标引路径, keepVersion 是否保留已选历史版本, sameDoc 是否停留在当前逻辑文档与版本, edit 修改快照并返回当前文档索引
// 返回: error 修改或取消错误
func (e *Editor) editDocumentSnapshotWithRetired(ctx context.Context, reader *Reader, retiredTags map[string]bool, keepVersion, sameDoc bool, edit func(*Reader, []byte, *editorXML) (int, error)) error {
	return e.editDocumentSnapshotCore(ctx, reader, retiredTags, keepVersion, func(r *Reader, data []byte, root *editorXML) (int, bool, error) {
		index, err := edit(r, data, root)
		return index, sameDoc, err
	}, nil)
}

// editDocumentSnapshotCore 执行快照级文档入口修改，按回调结果决定是否迁移当前文档会话状态并更新代次
// 入参: ctx 取消上下文, reader 包含当前编辑内容的独立快照, retiredTags 已淘汰的旧标引路径, keepVersion 是否保留已选历史版本, edit 修改快照并返回当前文档索引与是否保持同一逻辑文档, afterAdopt 提交前更新代次的回调
// 返回: error 修改或取消错误
func (e *Editor) editDocumentSnapshotCore(ctx context.Context, reader *Reader, retiredTags map[string]bool, keepVersion bool, edit func(*Reader, []byte, *editorXML) (int, bool, error), afterAdopt func(*Editor, *Reader)) error {
	data, err := reader.readFileViewContext(ctx, "OFD.xml")
	if err != nil {
		return err
	}
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return err
	}
	reader.files = maps.Clone(reader.files)
	reader.deleted = maps.Clone(reader.currentDeleted())
	index, sameDoc, err := edit(reader, data, root)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(reader.deleted) > 0 {
		for name := range reader.files {
			reader.clearPackageFileDeleted(name)
		}
	}
	before := e.transactionSnapshot()
	reader.documentIndex, reader.doc = index, nil
	if !keepVersion {
		reader.selectedVersion = nil
	}
	if err := reader.initRootContext(ctx); err != nil {
		return err
	}
	if _, err := reader.docContext(ctx); err != nil {
		return err
	}
	next := *e
	if err := next.adoptDocumentReader(ctx, reader, retiredTags, sameDoc); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if afterAdopt != nil {
		afterAdopt(&next, reader)
	}
	*e = next
	e.recordTransaction(before, EditorChanges{All: true, FontsChanged: !sameDoc, FontsOverwritten: !sameDoc})
	return nil
}

// adoptDocumentReader 接入已加载的编辑入口并按是否保持同一逻辑文档与版本合并会话状态和淘汰文件记录
// 入参: ctx 取消上下文, reader 不拥有输入文件的独立阅读器, retiredTags 已淘汰的旧标引路径, sameDoc 是否停留在当前逻辑文档与版本
// 返回: error 编辑器初始化错误
func (e *Editor) adoptDocumentReader(ctx context.Context, reader *Reader, retiredTags map[string]bool, sameDoc bool) error {
	if reader.hasArchive() && reader.sourceFile == nil {
		reader.sourceFile = e.sourceFile
	}
	sameDoc = sameDoc && e.source != nil
	next, err := reader.EditorContext(ctx)
	if err != nil {
		return err
	}
	nextHold := next.encHold
	defer func() {
		nextHold.release()
	}()
	var retired map[string]bool
	if e.source != nil && len(e.source.retiredAttachments) != 0 {
		retired = maps.Clone(e.source.retiredAttachments)
	}
	if len(retiredTags) != 0 {
		if retired == nil {
			retired = make(map[string]bool, len(retiredTags))
		}
		maps.Copy(retired, retiredTags)
	}
	next.source.retiredAttachments = retired
	if e.source == nil && next.DocumentCount() == 1 {
		next.source.fromNew = true
	}
	if sameDoc {
		if err := next.retainPendingResources(ctx, e); err != nil {
			return err
		}
		if _, err := next.retainMaterializedFonts(ctx, e); err != nil {
			return err
		}
		if len(e.pendingFonts) != 0 {
			for _, resource := range next.resources {
				if resource.font == nil {
					continue
				}
				if resource.upgradedSource && e.pendingFonts[""] {
					if next.pendingFonts == nil {
						next.pendingFonts = make(map[string]bool)
					}
					next.pendingFonts[""] = true
				}
				if key := editorResourceID(resource.font.ID); key != "" && e.pendingFonts[key] {
					if next.pendingFonts == nil {
						next.pendingFonts = make(map[string]bool)
					}
					next.pendingFonts[key] = true
				}
			}
		}
		if err := next.retainLoadedStates(ctx, e); err != nil {
			return err
		}
		next.source.fallbackDocID = e.source.fallbackDocID
		next.source.fromNew = e.source.fromNew
		next.source.mayShrinkResources = next.source.mayShrinkResources || e.source.mayShrinkResources || e.hasEmbeddedSessionFonts()
		next.source.removedAttachments = maps.Clone(e.source.removedAttachments)
		next.source.retiredTemplates = maps.Clone(e.source.retiredTemplates)
		next.source.structureObjects = cloneNestedMap(e.source.structureObjects)
		next.source.structureStarts = cloneNestedMap(e.source.structureStarts)
		next.source.idsReady = next.source.idsReady || e.source.idsReady
	}
	next.history, next.historyIndex, next.historyLimit, next.historyBaseRefs = e.history, e.historyIndex, e.historyLimit, e.historyBaseRefs
	next.revision, next.serial = e.revision, e.serial
	next.OnWriteProgress, next.output = e.OnWriteProgress, e.output
	next.encryption = e.encryption
	next.encHold = e.encHold
	next.saveTarget, next.sourceFile = e.saveTarget, e.sourceFile
	next.backendState, next.fontDirs, next.fontFS = e.backendState, e.fontDirs, e.fontFS
	next.SetRuntime(e.runtime)
	next.validatedPaths = e.validatedPaths
	next.identityCounter = e.identityCounter
	next.docTokens = e.docTokens
	next.verTokens = e.verTokens
	if e.hasPendingSource != nil {
		next.hasPendingSource = e.hasPendingSource
	}
	e.cowFreezeAll()
	e.pageCOW.release()
	*e = *next
	e.syncEncryptionHold()
	return nil
}

// nextIdentityToken 分配当前编辑会话内单调递增的文档或版本代次标识
// 返回: uint64 新的代次标识
func (e *Editor) nextIdentityToken() uint64 {
	if e.identityCounter == nil {
		e.identityCounter = new(uint64)
	}
	*e.identityCounter++
	return *e.identityCounter
}

// clearDirectoryVersionTokens 移除指定逻辑文档目录下的全部版本代次记录
// 入参: directory 规范化文档目录
func (e *Editor) clearDirectoryVersionTokens(directory string) {
	if len(e.verTokens) == 0 {
		return
	}
	prefix := directory + "\x00"
	var cloned map[string]uint64
	for key := range e.verTokens {
		if strings.HasPrefix(key, prefix) {
			if cloned == nil {
				cloned = maps.Clone(e.verTokens)
			}
			delete(cloned, key)
		}
	}
	if cloned != nil {
		e.verTokens = cloned
	}
}

// allocateDocumentToken 为新建或导入的逻辑文档目录分配新代次并清理旧版本代次
// 入参: directory 规范化文档目录
func (e *Editor) allocateDocumentToken(directory string) {
	directory = cleanPackagePath(directory)
	if directory == "" {
		return
	}
	next := maps.Clone(e.docTokens)
	if next == nil {
		next = make(map[string]uint64, 1)
	}
	next[directory] = e.nextIdentityToken()
	e.docTokens = next
	e.clearDirectoryVersionTokens(directory)
}

// deleteDocumentToken 移除已删除逻辑文档目录及其全部版本的代次记录
// 入参: directory 规范化文档目录
func (e *Editor) deleteDocumentToken(directory string) {
	directory = cleanPackagePath(directory)
	if directory == "" {
		return
	}
	if _, ok := e.docTokens[directory]; ok {
		next := maps.Clone(e.docTokens)
		delete(next, directory)
		e.docTokens = next
	}
	e.clearDirectoryVersionTokens(directory)
}

// allocateVersionToken 为新建逻辑版本分配新代次标识
// 入参: directory 规范化文档目录, version 版本标识
func (e *Editor) allocateVersionToken(directory, version string) {
	directory = cleanPackagePath(directory)
	if directory == "" || version == "" {
		return
	}
	next := maps.Clone(e.verTokens)
	if next == nil {
		next = make(map[string]uint64, 1)
	}
	next[editorVersionTokenKey(directory, version)] = e.nextIdentityToken()
	e.verTokens = next
}

// deleteVersionToken 移除已删除逻辑版本的代次记录
// 入参: directory 规范化文档目录, version 版本标识
func (e *Editor) deleteVersionToken(directory, version string) {
	directory = cleanPackagePath(directory)
	if directory == "" || version == "" {
		return
	}
	key := editorVersionTokenKey(directory, version)
	if _, ok := e.verTokens[key]; ok {
		next := maps.Clone(e.verTokens)
		delete(next, key)
		e.verTokens = next
	}
}

// documentRoot 获取当前文档的包内入口，区分不同文档的资源和标识域
// 返回: string 文档入口，新建单文档编辑器为空
func (e *Editor) documentRoot() string {
	if e.source == nil {
		return ""
	}
	return e.source.reader.documentRoot
}

// documentDirectory 获取当前文档的逻辑包内目录，版本写时复制不改变所属目录
// 返回: string 规范化文档目录，新建单文档编辑器为空
func (e *Editor) documentDirectory() string {
	if e.source == nil {
		return ""
	}
	if root := cleanPackagePath(e.documentRoot()); root != "" && root != "." {
		return cleanPackagePath(path.Dir(root))
	}
	return cleanPackagePath(e.source.directory)
}

// sameDocument 判断快照是否属于同一文档版本，区别删除后复用目录或版本号的新实例
// 入参: other 编辑快照
// 返回: bool 是否为同一文档版本
func (e *Editor) sameDocument(other *Editor) bool {
	return e.documentIdentity().matches(other.documentIdentity())
}

// documentIdentity 获取当前文档的逻辑目录、版本及会话代次，文档排序与写时复制不改变身份
// 返回: editorDocumentIdentity 文档身份
func (e *Editor) documentIdentity() editorDocumentIdentity {
	if e.source == nil {
		return editorDocumentIdentity{directory: "Doc_0", docToken: e.docTokens["Doc_0"]}
	}
	dir := e.documentDirectory()
	version, _ := e.DocumentVersionID()
	return editorDocumentIdentity{directory: dir, docToken: e.docTokens[dir], version: version, verToken: e.verTokens[editorVersionTokenKey(dir, version)]}
}

// ImportDocuments 导入整文档及历史版本并选中首项
// 入参: source 来源阅读器, indexes 从0开始的文档索引，nil表示全部，空切片不导入, at 从0开始的插入位置，可等于文档数
// 返回: []int 新文档索引, error 导入错误
func (e *Editor) ImportDocuments(source *Reader, indexes []int, at int) ([]int, error) {
	return e.ImportDocumentsContext(context.Background(), source, indexes, at, DocumentImportOptions{})
}

// ImportDocumentsWithOptions 按指定选项导入整文档
// 入参: source 来源阅读器, indexes 从0开始的文档索引，nil表示全部，空切片不导入, at 从0开始的插入位置，可等于文档数, options 导入选项
// 返回: []int 新文档索引, error 导入错误
func (e *Editor) ImportDocumentsWithOptions(source *Reader, indexes []int, at int, options DocumentImportOptions) ([]int, error) {
	return e.ImportDocumentsContext(context.Background(), source, indexes, at, options)
}

// ImportDocumentsFromInput 自动识别外部OFD、PDF、XPS或OpenXPS输入并将指定整文档导入当前编辑器
// documents为nil时导入外部包全部文档，空非nil切片不导入，不关闭调用方传入的input
// 入参: ctx 取消上下文, input 外部文档输入, documents 来源零基文档索引，nil表示全部文档, at 目标插入位置, options 外部导入选项
// 返回: []int 新文档索引, error 识别、转换、导入或取消错误
func (e *Editor) ImportDocumentsFromInput(ctx context.Context, input *Input, documents []int, at int, options ExternalImportOptions) ([]int, error) {
	if e == nil {
		return nil, fmt.Errorf("editor is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if at < 0 || at > e.DocumentCount() {
		return nil, fmt.Errorf("document index %d out of range", at)
	}
	if input == nil || input.Size() <= 0 {
		return nil, fmt.Errorf("empty document input")
	}
	parsed, docIndex, err := validateExternalImportOptions(options)
	for i := range parsed.credentials {
		clear(parsed.credentials[i].Password)
	}
	if err != nil {
		return nil, err
	}
	if docIndex != 0 {
		return nil, fmt.Errorf("document import does not support document index")
	}
	if documents != nil && len(documents) == 0 {
		return []int{}, ctx.Err()
	}
	merged := e.mergeExternalImportOptions(options)
	sourceReader, err := openImportSource(ctx, input, merged, false)
	if err != nil {
		return nil, err
	}
	defer sourceReader.Close()
	return e.ImportDocumentsContext(ctx, sourceReader, documents, at, merged.DocumentOptions)
}

// ImportDocumentsContext 原子导入文档并保留一次撤销记录
// 保持输入索引顺序，拒绝重复索引，返回后可关闭来源阅读器
// 保留签名数据和证书，入口或引用迁移后应重新验签
// 入参: ctx 取消上下文, source 来源阅读器, indexes 从0开始的文档索引，nil表示全部，空切片不导入, at 从0开始的插入位置，可等于文档数, options 导入选项
// 返回: []int 新文档索引, error 校验、导入或取消错误
func (e *Editor) ImportDocumentsContext(ctx context.Context, source *Reader, indexes []int, at int, options DocumentImportOptions) ([]int, error) {
	if e == nil {
		return nil, fmt.Errorf("editor is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !e.materializingPending {
		if err := e.EnsureComplete(ctx); err != nil {
			return nil, err
		}
	}
	if source == nil {
		return nil, fmt.Errorf("document import requires a source")
	}
	if at < 0 || at > e.DocumentCount() {
		return nil, fmt.Errorf("document index %d out of range", at)
	}
	if source.encryption != nil && e.encryption == nil && !options.AllowDecrypted {
		return nil, ErrEncryptionPolicyRequired
	}
	if indexes == nil {
		indexes = make([]int, source.DocumentCount())
		for index := range indexes {
			indexes[index] = index
		}
	} else {
		indexes = slices.Clone(indexes)
	}
	seen := make(map[int]bool, len(indexes))
	for _, index := range indexes {
		if index < 0 || index >= source.DocumentCount() || seen[index] {
			return nil, fmt.Errorf("invalid or duplicate document index %d", index)
		}
		seen[index] = true
	}
	if len(indexes) == 0 {
		return []int{}, ctx.Err()
	}
	migration := &editorDocumentImport{ctx: ctx, source: source, selectedDocs: indexes, files: make(map[string]*versionEditFile),
		borrowed: make(map[string]bool), kinds: make(map[string]int), progress: editorProgress(options.OnProgress).withContext(ctx)}
	if err := migration.progress.report("documents", 0, len(indexes)); err != nil {
		return nil, err
	}
	data, err := source.readFileViewContext(ctx, "OFD.xml")
	if err != nil {
		return nil, err
	}
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return nil, err
	}
	entry := &versionEditFile{reader: source, name: "OFD.xml", data: data}
	for position, index := range indexes {
		body := root.childAt("DocBody", index)
		if body == nil {
			return nil, fmt.Errorf("document body %d not found", index)
		}
		if err := migration.collect(entry, root, body, ""); err != nil {
			return nil, err
		}
		if err := migration.progress.report("documents", position+1, len(indexes)); err != nil {
			return nil, err
		}
	}
	if err := migration.load(false); err != nil {
		return nil, err
	}
	err = e.editDocumentsWithIdentity(ctx, false, false, func(reader *Reader, target []byte, targetRoot *editorXML) (int, error) {
		version, err := documentImportVersion(targetRoot.attr("Version"), root.attr("Version"))
		if err != nil {
			return 0, err
		}
		if version != targetRoot.attr("Version") {
			target, err = editorXMLAttribute(target, targetRoot, "Version", version)
			if err != nil {
				return 0, err
			}
			targetRoot, err = parseEditorXMLContext(ctx, target)
			if err != nil {
				return 0, err
			}
		}
		paths := make(map[string]string)
		occupied, err := documentImportOccupied(ctx, reader, target, targetRoot)
		if err != nil {
			return 0, err
		}
		occupiedTop := documentImportTopDirs(reader, occupied)
		sourceTops, hasRootDoc := documentImportSourceTopDirs(data, root, indexes, migration)
		topRemap := make(map[string]string, len(sourceTops))
		for _, top := range sourceTops {
			key := strings.ToLower(top)
			if occupiedTop[key] {
				mapped := nextDocumentImportTopDir(occupiedTop)
				topRemap[top] = mapped
				occupiedTop[strings.ToLower(mapped)] = true
			} else {
				occupiedTop[key] = true
			}
		}
		rootRemap := ""
		if hasRootDoc {
			for name := range migration.kinds {
				if _, exists := occupied[name]; exists || reader.hasPackageFile(name) {
					rootRemap = nextDocumentImportTopDir(occupiedTop)
					occupiedTop[strings.ToLower(rootRemap)] = true
					break
				}
			}
		}
		sortedNames := slices.Sorted(maps.Keys(migration.kinds))
		proposed := make(map[string]string, len(sortedNames))
		reserved := maps.Clone(occupied)
		var conflicts []string
		for _, name := range sortedNames {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			candidate := name
			if top, rest, ok := strings.Cut(name, "/"); ok {
				if mapped := topRemap[top]; mapped != "" {
					candidate = mapped + "/" + rest
				} else if rootRemap != "" && !slices.Contains(sourceTops, top) {
					candidate = rootRemap + "/" + name
				}
			} else if rootRemap != "" {
				candidate = rootRemap + "/" + name
			}
			proposed[name] = candidate
			if _, inRes := reserved[candidate]; !inRes && !reader.hasPackageFile(candidate) {
				reserved[candidate] = nil
				if candidate != name {
					paths[name] = candidate
				}
			} else {
				conflicts = append(conflicts, name)
			}
		}
		for _, name := range conflicts {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			candidate := packageAvailableName(reader, reserved, proposed[name])
			reserved[candidate] = nil
			if candidate != name {
				paths[name] = candidate
			}
		}
		for _, name := range slices.Sorted(maps.Keys(migration.files)) {
			file := migration.files[name]
			content, err := file.rewrite(ctx, paths)
			if err != nil {
				return 0, err
			}
			location := name
			if paths[name] != "" {
				location = paths[name]
			}
			if migration.borrowed[name] && len(content) == len(file.data) && (len(content) == 0 || &content[0] == &file.data[0]) {
				content = bytes.Clone(content)
			}
			reader.files[location] = content
			reader.clearPackageFileDeleted(location)
			file.data = nil
		}
		updated, err := entry.rewrite(ctx, paths)
		if err != nil {
			return 0, err
		}
		updatedRoot, err := parseEditorXMLContext(ctx, updated)
		if err != nil {
			return 0, err
		}
		usedVersionIDs := make(map[string]bool)
		for _, existingBody := range targetRoot.children {
			if !existingBody.matchesOFD("DocBody") {
				continue
			}
			if versions := existingBody.child("Versions"); versions != nil {
				for _, ver := range versions.children {
					if ver.matchesOFD("Version") {
						if vid := ver.attr("ID"); vid != "" {
							usedVersionIDs[vid] = true
						}
					}
				}
			}
		}
		nextVersionID := func(base string) string {
			if base == "" {
				base = "v1"
			}
			if !usedVersionIDs[base] {
				usedVersionIDs[base] = true
				return base
			}
			for n := 1; ; n++ {
				candidate := base + "_" + strconv.Itoa(n)
				if !usedVersionIDs[candidate] {
					usedVersionIDs[candidate] = true
					return candidate
				}
			}
		}
		var inserted bytes.Buffer
		for _, index := range indexes {
			body := updatedRoot.childAt("DocBody", index)
			content, err := editorXMLStandaloneContext(ctx, updated[body.start:body.end], body)
			if err != nil {
				return 0, err
			}
			bodyRoot, err := parseEditorXMLContext(ctx, content)
			if err != nil {
				return 0, err
			}
			if versions := bodyRoot.child("Versions"); versions != nil {
				var verPatches []editorXMLPatch
				for _, ver := range versions.children {
					if !ver.matchesOFD("Version") {
						continue
					}
					oldID := ver.attr("ID")
					newID := nextVersionID(oldID)
					if newID == oldID {
						continue
					}
					patch, err := editorXMLAttributePatch(content, ver, "ID", newID)
					if err != nil {
						return 0, err
					}
					verPatches = append(verPatches, patch)
					verLoc := reader.resolvePackagePath(resolveResourcePath("OFD.xml", "", ver.attr("BaseLoc")))
					if verData, ok := reader.files[verLoc]; ok {
						verRoot, parseErr := parseEditorXMLContext(ctx, verData)
						if parseErr != nil {
							return 0, parseErr
						}
						verUpdated, attrErr := editorXMLAttribute(verData, verRoot, "ID", newID)
						if attrErr != nil {
							return 0, attrErr
						}
						reader.files[verLoc] = verUpdated
						reader.clearPackageFileDeleted(verLoc)
					}
				}
				if len(verPatches) != 0 {
					content = editorPatchXML(content, verPatches)
				}
			}
			inserted.Write(content)
		}
		position := targetRoot.close
		if body := targetRoot.childAt("DocBody", at); body != nil {
			position = body.start
		}
		ofdPath := reader.resolvePackagePath("OFD.xml")
		reader.files[ofdPath] = editorPatchXML(target, []editorXMLPatch{{start: position, end: position, data: inserted.Bytes()}})
		reader.clearPackageFileDeleted(ofdPath)
		if err := migration.progress.report("commit", 0, 0); err != nil {
			return 0, err
		}
		return at, nil
	}, func(next *Editor, reader *Reader) {
		seen := make(map[string]bool, len(indexes))
		for i := range indexes {
			pos := at + i
			if pos < 0 || pos >= len(reader.ofd.DocBody) {
				continue
			}
			dir := editorDocBodyDirectory(ctx, reader, reader.ofd.DocBody[pos])
			if dir != "" && !seen[dir] {
				seen[dir] = true
				next.allocateDocumentToken(dir)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	result := make([]int, len(indexes))
	for index := range result {
		result[index] = at + index
	}
	return result, nil
}

// matches 判断两个编辑状态是否属于同一逻辑文档与版本实例
// 入参: other 另一编辑状态的文档身份
// 返回: bool 是否为同一文档版本
func (identity editorDocumentIdentity) matches(other editorDocumentIdentity) bool {
	return identity == other
}

// reference 记录已解析的包内引用并调度结构文件
// 入参: file 来源文件, node 引用节点, attribute 属性名, base 资源目录, value 引用值, kind 引用类别
// 返回: error 路径错误
func (m *editorDocumentImport) reference(file *versionEditFile, node *editorXML, attribute, base, value string, kind int) error {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	target := resolveResourcePath(file.name, base, value)
	if !validPackagePath(target) {
		return fmt.Errorf("invalid document import path %q", value)
	}
	if target == "OFD.xml" && attribute == "FileRef" && node.matchesOFD("Reference") {
		return nil
	}
	file.links = append(file.links, versionEditLink{node: node, attribute: attribute, target: target})
	if previous := m.kinds[target]; previous < kind {
		m.kinds[target] = kind
		m.queue = append(m.queue, target)
	}
	return nil
}

// filterSignatureList 按待导入文档作用域裁剪共享签名列表中未选文档的签名条目
// 入参: name 签名列表包内路径, data 原列表XML字节
// 返回: []byte 裁剪后字节, bool 是否发生修改, error 读取、解析或取消错误
func (m *editorDocumentImport) filterSignatureList(name string, data []byte) ([]byte, bool, error) {
	if err := m.ctx.Err(); err != nil {
		return nil, false, err
	}
	if m.source.ofd == nil {
		return data, false, nil
	}
	cleanList := cleanPackagePath(name)
	var list Signatures
	if err := xml.Unmarshal(data, &list); err != nil || len(list.List) == 0 {
		return data, false, nil
	}
	keepKeys := make(map[[2]string]bool, len(list.List))
	matchedOwner := false
	for _, docIdx := range m.selectedDocs {
		uses, err := m.source.documentUsesSignatureList(m.ctx, docIdx, cleanList)
		if err != nil {
			return nil, false, err
		}
		if !uses {
			continue
		}
		matchedOwner = true
		view := m.source.deriveView(nil, docIdx, nil)
		view.fileIndex, view.fileNames, view.ofd = m.source.fileIndex, m.source.fileNames, m.source.ofd
		keys, scoped, err := view.currentDocumentSignatureKeys(m.ctx, cleanList, list)
		view.releaseZipScratch()
		if err != nil {
			return nil, false, err
		}
		if !scoped {
			return data, false, nil
		}
		maps.Copy(keepKeys, keys)
	}
	if !matchedOwner {
		return data, false, nil
	}
	root, err := parseEditorXMLContext(m.ctx, data)
	if err != nil {
		return nil, false, err
	}
	var patches []editorXMLPatch
	for _, node := range root.children {
		if err := m.ctx.Err(); err != nil {
			return nil, false, err
		}
		if !node.matchesOFD("Signature") {
			continue
		}
		sigPath := cleanPackagePath(signatureRefPath(cleanList, node.attr("BaseLoc")))
		if !validPackagePath(sigPath) || !keepKeys[[2]string{node.attr("ID"), sigPath}] {
			patches = append(patches, editorXMLPatch{start: node.start, end: node.end})
		}
	}
	if len(patches) == 0 {
		return data, false, nil
	}
	return editorPatchXML(data, patches), true, m.ctx.Err()
}

// collect 收集标准引用并保持未知扩展载荷原文
// 入参: file 来源文件, root 文件根节点, node 当前节点, base 资源目录
// 返回: error 引用或取消错误
func (m *editorDocumentImport) collect(file *versionEditFile, root, node *editorXML, base string) error {
	if err := m.ctx.Err(); err != nil {
		return err
	}
	if !node.matchesOFD(node.name.Local) {
		return nil
	}
	if node == root && root.matchesOFD("Signatures") && len(m.selectedDocs) != 0 && len(m.selectedDocs) < m.source.DocumentCount() {
		filteredData, changed, err := m.filterSignatureList(file.name, file.data)
		if err != nil {
			return err
		}
		if changed {
			file.data = filteredData
			delete(m.borrowed, file.name)
			root, err = parseEditorXMLContext(m.ctx, file.data)
			if err != nil {
				return err
			}
			node = root
		}
	}
	parent := ""
	if node.parent != nil {
		parent = node.parent.name.Local
	}
	if parent == "Extension" && node.name.Local == "Data" {
		return nil
	}
	if root.matchesOFD("Res") {
		base = root.attr("BaseLoc")
	}
	for _, attribute := range node.attrs {
		if attribute.Name.Space != "" {
			continue
		}
		kind := packageReference(root.name.Local, parent, node.name.Local, attribute.Name.Local)
		if root.matchesOFD("Signature") && parent == "References" && node.matchesOFD("Reference") && attribute.Name.Local == "FileRef" {
			kind = packageReferenceData
		}
		if attribute.Name.Local == "FileLoc" && (parent == "Action" || parent == "Actions" || node.matchesOFD("GotoA") || node.matchesOFD("URI") || node.matchesOFD("Sound") || node.matchesOFD("Movie")) {
			kind = packageReferenceData
		}
		if kind != packageReferenceNone {
			if err := m.reference(file, node, attribute.Name.Local, base, attribute.Value, kind); err != nil {
				return err
			}
		}
	}
	kind := packageReference(root.name.Local, parent, node.name.Local, "")
	if node.matchesOFD("FileLoc") && (parent == "GotoA" || parent == "URI" || parent == "Sound" || parent == "Movie" || parent == "Action") {
		kind = packageReferenceData
	}
	if kind != packageReferenceNone {
		if err := m.reference(file, node, "", base, editorImportText(file.data, node), kind); err != nil {
			return err
		}
	}
	for _, child := range node.children {
		if err := m.collect(file, root, child, base); err != nil {
			return err
		}
	}
	return nil
}

// load 读取依赖并仅解析标准结构文件
// 入参: structuresOnly 是否只读取结构文件
// 返回: error 读取、解析或取消错误
func (m *editorDocumentImport) load(structuresOnly bool) error {
	parsed := make(map[string]bool)
	for position := 0; position < len(m.queue); position++ {
		if err := m.progress.report("resources", position, 0); err != nil {
			return err
		}
		name := m.queue[position]
		if structuresOnly && m.kinds[name] != packageReferenceXML {
			continue
		}
		file := m.files[name]
		if file == nil {
			_, cached := m.source.files[name]
			if !cached && !m.source.hasPackageFile(name) {
				continue
			}
			data, err := m.source.readFileViewContext(m.ctx, name)
			if err != nil {
				return fmt.Errorf("import document dependency %s: %w", name, err)
			}
			file = &versionEditFile{reader: m.source, name: name, data: data}
			m.files[name] = file
			if cached && m.borrowed != nil {
				m.borrowed[name] = true
			}
		}
		if m.kinds[name] == packageReferenceXML && !parsed[name] {
			parsed[name] = true
			root, err := parseEditorXMLContext(m.ctx, file.data)
			if err != nil {
				return err
			}
			if err := m.collect(file, root, root, ""); err != nil {
				return err
			}
		}
	}
	return m.progress.report("resources", len(m.files), len(m.files))
}
