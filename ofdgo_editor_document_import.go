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
	"slices"
	"strconv"
	"strings"
)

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
// 入参: ctx 取消Context, reader 目标阅读器, data 根索引原文, root 根索引节点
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
	for name := range reader.fileNames {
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
// 入参: ctx 取消Context, input 外部文档输入, documents 来源零基文档索引，nil表示全部文档, at 目标插入位置, options 外部导入选项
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
	if err := options.Compatibility.Validate(); err != nil {
		return nil, err
	}
	if err := options.Compression.Validate(); err != nil {
		return nil, err
	}
	if !finite(options.FallbackRasterDPI) || options.FallbackRasterDPI < 0 {
		return nil, fmt.Errorf("invalid fallback raster DPI")
	}
	if options.DocumentIndex != 0 {
		return nil, fmt.Errorf("document import does not support document index")
	}
	var parsedReaderOpts readerOptions
	for _, opt := range options.ReaderOptions {
		if opt != nil {
			opt(&parsedReaderOpts)
		}
	}
	for i := range parsedReaderOpts.credentials {
		clear(parsedReaderOpts.credentials[i].Password)
	}
	if parsedReaderOpts.hasDocumentIndex && parsedReaderOpts.documentIndex != 0 {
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
// 入参: ctx 取消Context, source 来源阅读器, indexes 从0开始的文档索引，nil表示全部，空切片不导入, at 从0开始的插入位置，可等于文档数, options 导入选项
// 返回: []int 新文档索引, error 校验、导入或取消错误
func (e *Editor) ImportDocumentsContext(ctx context.Context, source *Reader, indexes []int, at int, options DocumentImportOptions) ([]int, error) {
	if e == nil {
		return nil, fmt.Errorf("nil editor")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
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
		reader.files[reader.resolvePackagePath("OFD.xml")] = editorPatchXML(target, []editorXMLPatch{{start: position, end: position, data: inserted.Bytes()}})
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
