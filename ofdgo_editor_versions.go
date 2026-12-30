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
	"archive/zip"
	"context"
	"encoding/xml"
	"fmt"
	"maps"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
)

// deletedVersionSignaturePlan 保存删除版本后需同步执行的签章入口与文件清理计划
type deletedVersionSignaturePlan struct {
	removeEntry  bool
	newEntry     string
	updatedFiles map[string][]byte
	removedFiles map[string]bool
}

// editorVersionDefault 修改版本入口的Current属性，不改变条目顺序或其他属性
// 入参: ctx 取消上下文, data OFD入口原文, body 文档节点, id 默认版本，空值取消默认版本
// 返回: []byte 更新后的入口, error 属性编码错误
func editorVersionDefault(ctx context.Context, data []byte, body *editorXML, id string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	list := body.child("Versions")
	if list == nil {
		return data, nil
	}
	var patches []editorXMLPatch
	for _, node := range list.children {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !node.matchesOFD("Version") {
			continue
		}
		current := node.attr("ID") == id
		if !current && !node.hasAttr("Current") {
			continue
		}
		fragment, err := editorXMLAttribute(data, node, "Current", strconv.FormatBool(current))
		if err != nil {
			return nil, err
		}
		patches = append(patches, editorXMLPatch{node.start, node.end, fragment})
	}
	return editorPatchXML(data, patches), nil
}

// DocumentVersions 获取当前编辑文档的版本信息，包含尚未写出的修改
// 返回: []DocumentVersionInfo 版本信息, error 读取错误
func (e *Editor) DocumentVersions() ([]DocumentVersionInfo, error) {
	return e.DocumentVersionsContext(context.Background())
}

// DocumentVersionsContext 获取包含未保存修改的版本信息，支持取消快照准备及描述读取
// 入参: ctx 取消上下文
// 返回: []DocumentVersionInfo 版本信息, error 读取或取消错误
func (e *Editor) DocumentVersionsContext(ctx context.Context) ([]DocumentVersionInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.source == nil {
		return nil, nil
	}
	if e.pendingImport != nil && !e.materializingPending {
		if err := e.EnsureComplete(ctx); err != nil {
			return nil, err
		}
	}
	reader, err := e.Reader(ctx)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return reader.DocumentVersionsContext(ctx)
}

// DocumentVersionID 获取当前编辑版本的标识，主入口返回空字符串
// 返回: string 版本标识, error 读取错误
func (e *Editor) DocumentVersionID() (string, error) {
	if e.source == nil {
		return "", nil
	}
	return e.source.reader.DocumentVersionID()
}

// SelectVersion 切换当前文档的编辑版本，保留各版本修改，不改变默认版本
// 切换及此前编辑均可通过Undo撤销；空标识选择主入口
// 入参: id 版本标识
// 返回: error 切换错误
func (e *Editor) SelectVersion(id string) error {
	return e.SelectVersionContext(context.Background(), id)
}

// SelectVersionContext 切换编辑版本并保留未保存修改，取消或失败时不改变编辑状态和历史
// 入参: ctx 取消上下文, id 版本标识，空值选择主入口
// 返回: error 切换或取消错误
func (e *Editor) SelectVersionContext(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.pendingImport != nil && !e.materializingPending {
		if err := e.EnsureComplete(ctx); err != nil {
			return err
		}
	}
	current, err := e.DocumentVersionID()
	if err != nil || current == id {
		return err
	}
	reader, retiredTags, err := e.snapshotReader(ctx, nil)
	if err != nil {
		return err
	}
	defer reader.Close()
	view, err := reader.DocumentVersionContext(ctx, id)
	if err != nil {
		return err
	}
	defer view.Close()
	before := e.transactionSnapshot()
	next := *e
	if err := next.adoptDocumentReader(ctx, view, retiredTags, false); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	*e = next
	e.recordTransaction(before, EditorChanges{All: true, FontsChanged: true, FontsOverwritten: true})
	return nil
}

// AddVersion 以当前编辑内容创建版本并选中，设为默认版本，可通过Undo撤销
// 初始共享文件，后续修改按需隔离；不自动写入创建日期，修改入口可能使已有签名失效
// 入参: name 版本名称，可为空
// 返回: string 新版本标识, error 创建错误
func (e *Editor) AddVersion(name string) (string, error) {
	return e.AddVersionContext(context.Background(), name)
}

// AddVersionContext 以当前内容创建并选中默认版本，取消或失败时不改变文档和撤销历史
// 初始共享文件，后续修改按需隔离，不自动写入创建日期
// 入参: ctx 取消上下文, name 版本名称，可为空
// 返回: string 新版本标识, error 创建或取消错误
func (e *Editor) AddVersionContext(ctx context.Context, name string) (string, error) {
	if e.pendingImport != nil && !e.materializingPending {
		if err := e.EnsureComplete(ctx); err != nil {
			return "", err
		}
	}
	var id string
	err := e.editDocumentsWithIdentity(ctx, true, false, func(reader *Reader, data []byte, root *editorXML) (int, error) {
		var versions []DocumentVersionInfo
		if body := root.childAt("DocBody", reader.documentIndex); body == nil || body.child("Versions") == nil || len(body.child("Versions").children) != 0 || body.childAt("Versions", 1) != nil {
			var err error
			versions, err = reader.documentVersionEntriesContext(ctx)
			if err != nil {
				return 0, err
			}
		}
		index := int32(0)
		for _, version := range versions {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			index = max(index, version.Index)
		}
		if index == math.MaxInt32 {
			return 0, fmt.Errorf("document version index exhausted")
		}
		index++
		ids := make(map[string]bool)
		var collect func(*editorXML) error
		collect = func(node *editorXML) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			ids[node.attr("ID")] = true
			for _, child := range node.children {
				if err := collect(child); err != nil {
					return err
				}
			}
			return nil
		}
		if err := collect(root); err != nil {
			return 0, err
		}
		for serial := int64(index); ; serial++ {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			id = "v" + strconv.FormatInt(serial, 10)
			if !ids[id] {
				break
			}
		}
		entry, err := reader.DocumentRootContext(ctx)
		if err != nil {
			return 0, err
		}
		entry = reader.resolvePackagePath(entry)
		if entry == "" {
			return 0, fmt.Errorf("document root is empty")
		}
		files, err := reader.versionSnapshotFiles(ctx)
		if err != nil {
			return 0, err
		}
		body := root.childAt("DocBody", reader.documentIndex)
		location := packageAvailableName(reader, nil, path.Join(path.Dir(entry), "Versions", "Version_"+strconv.FormatInt(int64(index), 10)+".xml"))
		attrs := ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: id}}
		format := reader.Version()
		if reader.versionInfo != nil && reader.versionInfo.Version != "" {
			format = reader.versionInfo.Version
		}
		attrs.add("Version", format)
		if name != "" {
			attrs.add("Name", name)
		}
		descriptor, err := encodeOFDXML(func(x *ofdXML) {
			x.root("DocVersion", attrs)
			x.start("FileList", nil)
			for serial, file := range slices.Sorted(maps.Keys(files)) {
				if err := ctx.Err(); err != nil {
					x.err = err
					return
				}
				x.start("File", ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: "file" + strconv.Itoa(serial+1)}})
				x.token(xml.CharData("/" + file))
				x.end("File")
			}
			x.end("FileList")
			x.text("DocRoot", "/"+entry)
			x.end("DocVersion")
		})
		if err != nil {
			return 0, err
		}
		descriptor, err = editorXMLGenerated(descriptor, body.name.Space)
		if err != nil {
			return 0, err
		}
		version, err := body.containerXML("Version", ofdAttrs{
			{Name: xml.Name{Local: "ID"}, Value: id},
			{Name: xml.Name{Local: "Index"}, Value: strconv.FormatInt(int64(index), 10)},
			{Name: xml.Name{Local: "Current"}, Value: "true"},
			{Name: xml.Name{Local: "BaseLoc"}, Value: "/" + location},
		}, nil)
		if err != nil {
			return 0, err
		}
		data, err = editorVersionDefault(ctx, data, body, "")
		if err != nil {
			return 0, err
		}
		root, err = parseEditorXMLContext(ctx, data)
		if err != nil {
			return 0, err
		}
		body = root.childAt("DocBody", reader.documentIndex)
		var patch editorXMLPatch
		if list := body.child("Versions"); list != nil {
			if list.open == list.end {
				patch = editorXMLContent(data, list, version)
			} else {
				patch = editorXMLPatch{list.close, list.close, version}
			}
		} else {
			list, err := body.containerXML("Versions", nil, version)
			if err != nil {
				return 0, err
			}
			position := body.child("DocRoot").end
			patch = editorXMLPatch{position, position, list}
		}
		reader.files[location] = descriptor
		reader.clearPackageFileDeleted(location)
		ofdPath := reader.resolvePackagePath("OFD.xml")
		reader.files[ofdPath] = editorPatchXML(data, []editorXMLPatch{patch})
		reader.clearPackageFileDeleted(ofdPath)
		reader.selectedVersion = &id
		return reader.documentIndex, nil
	}, func(next *Editor, _ *Reader) {
		next.allocateVersionToken(next.documentDirectory(), id)
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// SetDefaultVersion 设置下次打开使用的版本，不切换当前编辑入口，可通过Undo撤销
// 空标识取消默认版本并使用主入口，无主入口时不可取消；修改OFD.xml可能使已有签名失效
// 入参: id 版本标识
// 返回: error 设置错误
func (e *Editor) SetDefaultVersion(id string) error {
	return e.SetDefaultVersionContext(context.Background(), id)
}

// SetDefaultVersionContext 修改默认版本，取消或失败时保留编辑入口和撤销历史
// 入参: ctx 取消上下文, id 版本标识，空值取消默认版本
// 返回: error 设置或取消错误
func (e *Editor) SetDefaultVersionContext(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.pendingImport != nil && !e.materializingPending {
		if err := e.EnsureComplete(ctx); err != nil {
			return err
		}
	}
	if e.source == nil {
		if id == "" {
			return nil
		}
		return fmt.Errorf("document version not found: %s", id)
	}
	reader, retiredTags, err := e.snapshotReader(ctx, nil)
	if err != nil {
		return err
	}
	defer reader.Close()
	if id == "" && reader.ofd.DocBody[reader.documentIndex].DocRoot == "" {
		return fmt.Errorf("document has no main entry")
	}
	versions, err := reader.DocumentVersionsContext(ctx)
	if err != nil {
		return err
	}
	found, changed := id == "", false
	for _, version := range versions {
		if err := ctx.Err(); err != nil {
			return err
		}
		found = found || version.ID == id
		changed = changed || version.Current != (version.ID == id)
	}
	if !found {
		return fmt.Errorf("document version not found: %s", id)
	}
	if !changed {
		return ctx.Err()
	}
	return e.editDocumentSnapshotWithRetired(ctx, reader, retiredTags, true, e.source != nil, func(reader *Reader, data []byte, root *editorXML) (int, error) {
		current, err := reader.DocumentVersionID()
		if err != nil {
			return 0, err
		}
		updated, err := editorVersionDefault(ctx, data, root.childAt("DocBody", reader.documentIndex), id)
		if err != nil {
			return 0, err
		}
		ofdPath := reader.resolvePackagePath("OFD.xml")
		reader.files[ofdPath], reader.selectedVersion = updated, &current
		reader.clearPackageFileDeleted(ofdPath)
		return reader.documentIndex, nil
	})
}

// RenameVersion 修改版本名称，保留其他属性及扩展内容，可通过Undo撤销
// 描述文件被共享时不覆盖原文件；修改入口可能使已有签名失效
// 入参: id 版本标识, name 版本名称，空值清空名称
// 返回: error 修改错误
func (e *Editor) RenameVersion(id, name string) error {
	return e.RenameVersionContext(context.Background(), id, name)
}

// RenameVersionContext 修改版本名称，取消或失败时保留描述文件、共享资源和撤销历史
// 入参: ctx 取消上下文, id 版本标识, name 版本名称，空值清空名称
// 返回: error 修改或取消错误
func (e *Editor) RenameVersionContext(ctx context.Context, id, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.pendingImport != nil && !e.materializingPending {
		if err := e.EnsureComplete(ctx); err != nil {
			return err
		}
	}
	if e.source == nil {
		return fmt.Errorf("document version not found: %s", id)
	}
	reader, retiredTags, err := e.snapshotReader(ctx, nil)
	if err != nil {
		return err
	}
	defer reader.Close()
	versions, err := reader.DocumentVersionsContext(ctx)
	if err != nil {
		return err
	}
	index := slices.IndexFunc(versions, func(version DocumentVersionInfo) bool { return version.ID == id })
	if index < 0 {
		return fmt.Errorf("document version not found: %s", id)
	}
	if versions[index].Name == name {
		return ctx.Err()
	}
	return e.editDocumentSnapshotWithRetired(ctx, reader, retiredTags, true, e.source != nil, func(reader *Reader, data []byte, root *editorXML) (int, error) {
		version := versions[index]
		original, err := reader.readFileViewContext(ctx, version.Location)
		if err != nil {
			return 0, err
		}
		descriptor, err := parseEditorXMLContext(ctx, original)
		if err != nil {
			return 0, err
		}
		updated, err := editorXMLAttribute(original, descriptor, "Name", name)
		if err != nil {
			return 0, err
		}
		verLoc := reader.resolvePackagePath(version.Location)
		verShared := false
		for i, other := range versions {
			if i == index {
				continue
			}
			if reader.resolvePackagePath(other.Location) == verLoc {
				verShared = true
				break
			}
			for _, file := range other.Files {
				if reader.resolvePackagePath(file.Location) == verLoc {
					verShared = true
					break
				}
			}
			if verShared {
				break
			}
		}
		if !verShared {
			if bodyRoot := strings.TrimSpace(reader.ofd.DocBody[reader.documentIndex].DocRoot); bodyRoot != "" {
				if reader.resolvePackagePath(resolveResourcePath("OFD.xml", "", bodyRoot)) == verLoc {
					verShared = true
				}
			}
		}
		if !verShared && reader.DocumentCount() > 1 {
			var otherDocs []int
			for docIdx := range reader.DocumentCount() {
				if docIdx != reader.documentIndex {
					otherDocs = append(otherDocs, docIdx)
				}
			}
			otherFiles, otherErr := reader.documentFiles(ctx, otherDocs...)
			if otherErr != nil {
				return 0, otherErr
			}
			verShared = otherFiles[verLoc]
		}
		verProtected := false
		if !verShared {
			signedFiles, sigErr := reader.signatureReferenceFiles(ctx, -1)
			if sigErr != nil {
				return 0, sigErr
			}
			verProtected = signedFiles[verLoc] || signedFiles[cleanPackagePath(version.Location)]
		}
		if !verShared && !verProtected {
			reader.files[verLoc] = updated
			reader.clearPackageFileDeleted(verLoc)
			return reader.documentIndex, nil
		}
		location := packageAvailableName(reader, nil, verLoc)
		body := root.childAt("DocBody", reader.documentIndex)
		for _, node := range body.child("Versions").children {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if node.matchesOFD("Version") && node.attr("ID") == id {
				fragment, err := editorXMLAttribute(data, node, "BaseLoc", "/"+location)
				if err != nil {
					return 0, err
				}
				ofdPath := reader.resolvePackagePath("OFD.xml")
				reader.files[ofdPath] = editorPatchXML(data, []editorXMLPatch{{node.start, node.end, fragment}})
				reader.clearPackageFileDeleted(ofdPath)
				break
			}
		}
		reader.files[location] = updated
		reader.clearPackageFileDeleted(location)
		if err := reader.retireVersionFiles(ctx, map[string]bool{verLoc: true}); err != nil {
			return 0, err
		}
		return reader.documentIndex, nil
	})
}

// DeleteVersion 删除版本及其独占文件，可通过Undo撤销，不删除文档主入口
// 删除当前版本后转到剩余默认版本或主入口；修改入口可能使已有签名失效
// 无主入口时保留至少一个版本，需要替代默认版本时选择剩余版本中版本号最大的条目
// 入参: id 版本标识，不能为空
// 返回: error 删除错误
func (e *Editor) DeleteVersion(id string) error {
	return e.DeleteVersionContext(context.Background(), id)
}

// DeleteVersionContext 删除版本及其独占文件，取消或失败时保留当前状态和撤销历史
// 文档主入口及其他版本仍在使用的文件不删除
// 入参: ctx 取消上下文, id 版本标识，不能为空
// 返回: error 删除或取消错误
func (e *Editor) DeleteVersionContext(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.pendingImport != nil && !e.materializingPending {
		if err := e.EnsureComplete(ctx); err != nil {
			return err
		}
	}
	currentVersion, err := e.DocumentVersionID()
	if err != nil {
		return err
	}
	stayCurrent := currentVersion != id
	return e.editDocumentsWithIdentity(ctx, stayCurrent, stayCurrent && e.source != nil, func(reader *Reader, data []byte, root *editorXML) (int, error) {
		versions, err := reader.DocumentVersionsContext(ctx)
		if err != nil {
			return 0, err
		}
		index := slices.IndexFunc(versions, func(version DocumentVersionInfo) bool { return version.ID == id })
		if index < 0 {
			return 0, fmt.Errorf("document version not found: %s", id)
		}
		current, err := reader.DocumentVersionID()
		if err != nil {
			return 0, err
		}
		replacement := ""
		if reader.ofd.DocBody[reader.documentIndex].DocRoot == "" {
			if len(versions) == 1 {
				return 0, fmt.Errorf("document must retain at least one version")
			}
			var fallback *DocumentVersionInfo
			hasDefault := false
			for i := range versions {
				if err := ctx.Err(); err != nil {
					return 0, err
				}
				if i == index {
					continue
				}
				version := &versions[i]
				hasDefault = hasDefault || version.Current
				if fallback == nil || version.Index > fallback.Index {
					fallback = version
				}
			}
			if !hasDefault && (versions[index].Current || current == id) {
				replacement = fallback.ID
			}
		}
		sigPlan, err := reader.planDeletedVersionSignatures(ctx, versions, index)
		if err != nil {
			return 0, err
		}
		ofdPath := reader.resolvePackagePath("OFD.xml")
		list := root.childAt("DocBody", reader.documentIndex).child("Versions")
		for _, node := range list.children {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if node.matchesOFD("Version") && node.attr("ID") == id {
				if len(versions) == 1 {
					node = list
				}
				reader.files[ofdPath] = editorPatchXML(data, []editorXMLPatch{{start: node.start, end: node.end}})
				break
			}
		}
		if replacement != "" {
			data = reader.files[ofdPath]
			root, err = parseEditorXMLContext(ctx, data)
			if err != nil {
				return 0, err
			}
			reader.files[ofdPath], err = editorVersionDefault(ctx, data, root.childAt("DocBody", reader.documentIndex), replacement)
			if err != nil {
				return 0, err
			}
		}
		if sigPlan != nil {
			if sigPlan.removeEntry || sigPlan.newEntry != "" {
				data = reader.files[ofdPath]
				root, err = parseEditorXMLContext(ctx, data)
				if err != nil {
					return 0, err
				}
				if sigNode := root.childAt("DocBody", reader.documentIndex).child("Signatures"); sigNode != nil {
					if sigPlan.removeEntry {
						reader.files[ofdPath] = editorPatchXML(data, []editorXMLPatch{{start: sigNode.start, end: sigNode.end}})
					} else {
						reader.files[ofdPath] = editorPatchXML(data, []editorXMLPatch{editorXMLContent(data, sigNode, editorFontXMLText(sigPlan.newEntry))})
					}
				}
			}
			maps.Copy(reader.files, sigPlan.updatedFiles)
			for name := range sigPlan.updatedFiles {
				reader.clearPackageFileDeleted(name)
			}
		}
		reader.clearPackageFileDeleted(ofdPath)
		if current == id {
			reader.selectedVersion = nil
		}
		removed := map[string]bool{reader.resolvePackagePath(versions[index].Location): true}
		for _, file := range versions[index].Files {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			removed[reader.resolvePackagePath(file.Location)] = true
		}
		if sigPlan != nil {
			maps.Copy(removed, sigPlan.removedFiles)
		}
		if err := reader.retireVersionFiles(ctx, removed); err != nil {
			return 0, err
		}
		return reader.documentIndex, nil
	}, func(next *Editor, _ *Reader) {
		next.deleteVersionToken(next.documentDirectory(), id)
	})
}

// planDeletedVersionSignatures 计算删除指定版本后对文档签名入口、签名列表与独占签名文件的清理方案
// 入参: ctx 取消上下文, versions 删除前的全部版本信息, deletedIndex 待删版本索引
// 返回: *deletedVersionSignaturePlan 清理方案，无需改动时为nil, error 读取或取消错误
func (r *Reader) planDeletedVersionSignatures(ctx context.Context, versions []DocumentVersionInfo, deletedIndex int) (*deletedVersionSignaturePlan, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body := r.ofd.DocBody[r.documentIndex]
	if strings.TrimSpace(body.Signatures) == "" {
		return nil, nil
	}
	listPath := r.resolvePackagePath(resolveResourcePath("OFD.xml", "", body.Signatures))
	if !validPackagePath(listPath) {
		return nil, nil
	}
	listData, err := r.readFileViewContext(ctx, listPath)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	var list Signatures
	if err := xml.Unmarshal(listData, &list); err != nil {
		return nil, nil
	}
	hasMain := strings.TrimSpace(body.DocRoot) != ""
	mainDocRoot := ""
	if hasMain {
		mainDocRoot = r.resolvePackagePath(resolveResourcePath("OFD.xml", "", body.DocRoot))
	}
	target := versions[deletedIndex]
	targetLoc := r.resolvePackagePath(target.Location)
	targetDocRoot := r.resolvePackagePath(target.DocRoot)
	targetView := r.detachedCopy()
	defer targetView.releaseZipScratch()
	targetView.versionInfo = &target
	targetView.documentRoot = target.DocRoot
	targetView.doc = nil
	targetScope, err := targetView.buildVersionSignatureScope(ctx, listPath, list)
	if err != nil {
		return nil, err
	}
	type versionScopeEntry struct {
		view  *Reader
		scope *versionSignatureScope
	}
	otherScopes := make([]versionScopeEntry, 0, len(versions)-1)
	defer func() {
		for _, item := range otherScopes {
			item.view.releaseZipScratch()
		}
	}()
	otherVersionHasList := false
	for i := range versions {
		if i == deletedIndex {
			continue
		}
		ver := versions[i]
		for _, file := range ver.Files {
			if r.resolvePackagePath(file.Location) == listPath {
				otherVersionHasList = true
				break
			}
		}
		view := r.detachedCopy()
		view.versionInfo = &ver
		view.documentRoot = ver.DocRoot
		view.doc = nil
		scope, scopeErr := view.buildVersionSignatureScope(ctx, listPath, list)
		if scopeErr != nil {
			view.releaseZipScratch()
			return nil, scopeErr
		}
		otherScopes = append(otherScopes, versionScopeEntry{view: view, scope: scope})
	}
	docKeepKeys, docScoped, err := r.currentDocumentSignatureKeys(ctx, listPath, list)
	if err != nil {
		return nil, err
	}
	var retainedEntries []Signature
	var deletedEntries []Signature
	for _, entry := range list.List {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if docScoped {
			sigPath := cleanPackagePath(signatureRefPath(listPath, entry.BaseLoc))
			if !validPackagePath(sigPath) || !docKeepKeys[[2]string{entry.ID, sigPath}] {
				continue
			}
		}
		matchesOther := false
		for _, item := range otherScopes {
			if item.view.versionSignatureMatches(ctx, item.scope, entry) {
				matchesOther = true
				break
			}
		}
		if matchesOther {
			retainedEntries = append(retainedEntries, entry)
			continue
		}
		if !targetView.versionSignatureMatches(ctx, targetScope, entry) {
			retainedEntries = append(retainedEntries, entry)
			continue
		}
		sharesMain := false
		if hasMain && validPackagePath(mainDocRoot) && targetDocRoot == mainDocRoot {
			sigPath := cleanPackagePath(signatureRefPath(listPath, entry.BaseLoc))
			if validPackagePath(sigPath) {
				if _, refs, refErr := r.signatureRemovalFiles(ctx, sigPath); refErr == nil {
					if refs[mainDocRoot] && !refs[targetLoc] {
						sharesMain = true
					}
				} else if ctx.Err() != nil {
					return nil, ctx.Err()
				}
			}
		}
		if sharesMain {
			retainedEntries = append(retainedEntries, entry)
			continue
		}
		deletedEntries = append(deletedEntries, entry)
	}
	otherDocUsesList := false
	var otherDocIndexes []int
	for docIdx := range r.ofd.DocBody {
		if docIdx == r.documentIndex {
			continue
		}
		otherDocIndexes = append(otherDocIndexes, docIdx)
		if !otherDocUsesList {
			uses, useErr := r.documentUsesSignatureList(ctx, docIdx, listPath)
			if useErr != nil {
				return nil, useErr
			}
			otherDocUsesList = uses
		}
	}
	if len(otherDocIndexes) != 0 && !otherDocUsesList {
		otherFiles, otherErr := r.documentFiles(ctx, otherDocIndexes...)
		if otherErr != nil {
			return nil, otherErr
		}
		otherDocUsesList = otherFiles[listPath]
	}
	otherDocProtected, otherDocDigestRefs, err := r.documentSignatureReferences(ctx, otherDocIndexes, false)
	if err != nil {
		return nil, err
	}
	otherDocListLocked := otherDocDigestRefs[listPath]
	if len(deletedEntries) == 0 {
		if len(list.List) == 0 && !hasMain && !otherVersionHasList && !otherDocUsesList && targetScope.listInVersion {
			fallbackList, fbErr := r.findAnyRetainedVersionSignatureListExcluding(ctx, versions, deletedIndex, listPath)
			if fbErr != nil {
				return nil, fbErr
			}
			plan := &deletedVersionSignaturePlan{removedFiles: map[string]bool{listPath: true}}
			if fallbackList != "" {
				plan.newEntry = "/" + fallbackList
			} else {
				plan.removeEntry = true
			}
			return plan, nil
		}
		return nil, nil
	}
	plan := &deletedVersionSignaturePlan{
		updatedFiles: make(map[string][]byte),
		removedFiles: make(map[string]bool),
	}
	deletedKeys := make(map[[2]string]bool, len(deletedEntries))
	for _, entry := range deletedEntries {
		deletedKeys[[2]string{entry.ID, entry.BaseLoc}] = true
		sigPath := r.resolvePackagePath(signatureRefPath(listPath, entry.BaseLoc))
		if !validPackagePath(sigPath) {
			continue
		}
		if owned, _, refErr := r.signatureRemovalFiles(ctx, sigPath); refErr == nil {
			maps.Copy(plan.removedFiles, owned)
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		} else {
			plan.removedFiles[sigPath] = true
		}
	}
	pruneDeletedNodes := func() ([]byte, error) {
		listRoot, parseErr := parseEditorXMLContext(ctx, listData)
		if parseErr != nil {
			return nil, parseErr
		}
		var patches []editorXMLPatch
		for _, node := range listRoot.children {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if node.matchesOFD("Signature") && deletedKeys[[2]string{node.attr("ID"), node.attr("BaseLoc")}] {
				patches = append(patches, editorXMLPatch{start: node.start, end: node.end})
			}
		}
		if len(patches) == 0 {
			return nil, nil
		}
		return editorPatchXML(listData, patches), nil
	}
	sameDocProtected := make(map[string]bool)
	sameDocDigestRefs := make(map[string]bool)
	seenIndepLists := make(map[string]bool)
	for i := range versions {
		if i == deletedIndex {
			continue
		}
		for _, file := range versions[i].Files {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			loc := r.resolvePackagePath(file.Location)
			if !validPackagePath(loc) || loc == listPath || strings.EqualFold(loc, "OFD.xml") || seenIndepLists[loc] || !strings.EqualFold(path.Ext(loc), ".xml") {
				continue
			}
			seenIndepLists[loc] = true
			raw, readErr := r.readFileViewContext(ctx, loc)
			if readErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				continue
			}
			var probe struct {
				XMLName xml.Name `xml:"Signatures"`
				Signatures
			}
			if xml.Unmarshal(raw, &probe) != nil || probe.XMLName.Local != "Signatures" || classifyOFDNamespace(probe.XMLName.Space) == ofdXMLUnknown || len(probe.List) == 0 {
				continue
			}
			locKeepKeys, locScoped, keyErr := r.currentDocumentSignatureKeys(ctx, loc, probe.Signatures)
			if keyErr != nil {
				return nil, keyErr
			}
			for _, entry := range probe.List {
				sigPath := cleanPackagePath(signatureRefPath(loc, entry.BaseLoc))
				if !validPackagePath(sigPath) {
					continue
				}
				if locScoped && !locKeepKeys[[2]string{entry.ID, sigPath}] {
					continue
				}
				if owned, refs, refErr := r.signatureRemovalFiles(ctx, sigPath); refErr == nil {
					maps.Copy(sameDocProtected, owned)
					maps.Copy(sameDocProtected, refs)
					maps.Copy(sameDocDigestRefs, refs)
				} else if ctx.Err() != nil {
					return nil, ctx.Err()
				}
			}
		}
	}
	retainedKeys := make(map[[2]string]bool, len(retainedEntries))
	for _, entry := range retainedEntries {
		sigPath := cleanPackagePath(signatureRefPath(listPath, entry.BaseLoc))
		if !validPackagePath(sigPath) {
			continue
		}
		retainedKeys[[2]string{entry.ID, sigPath}] = true
		if owned, refs, refErr := r.signatureRemovalFiles(ctx, sigPath); refErr == nil {
			maps.Copy(sameDocProtected, owned)
			maps.Copy(sameDocProtected, refs)
			maps.Copy(sameDocDigestRefs, refs)
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	sameDocListLocked := sameDocDigestRefs[listPath]
	if len(retainedEntries) == 0 {
		if !otherDocUsesList {
			fallbackList, fbErr := r.findAnyRetainedVersionSignatureListExcluding(ctx, versions, deletedIndex, listPath)
			if fbErr != nil {
				return nil, fbErr
			}
			if fallbackList != "" {
				plan.newEntry = "/" + fallbackList
			} else {
				plan.removeEntry = true
			}
			if otherVersionHasList {
				if !otherDocProtected[listPath] && !otherDocListLocked && !sameDocListLocked {
					prunedList, pruneErr := pruneDeletedNodes()
					if pruneErr != nil {
						return nil, pruneErr
					}
					if prunedList != nil {
						plan.updatedFiles[listPath] = prunedList
					}
				}
			} else if !otherDocProtected[listPath] && !otherDocListLocked && !sameDocProtected[listPath] {
				plan.removedFiles[listPath] = true
			}
			return plan, nil
		}
		if otherDocProtected["OFD.xml"] {
			if otherDocListLocked || sameDocListLocked {
				return nil, nil
			}
			prunedList, pruneErr := pruneDeletedNodes()
			if pruneErr != nil || prunedList == nil {
				return nil, pruneErr
			}
			plan.updatedFiles[listPath] = prunedList
			return plan, nil
		}
		fallbackList, fbErr := r.findAnyRetainedVersionSignatureListExcluding(ctx, versions, deletedIndex, listPath)
		if fbErr != nil {
			return nil, fbErr
		}
		if fallbackList != "" {
			plan.newEntry = "/" + fallbackList
		} else {
			plan.removeEntry = true
		}
		if !otherDocListLocked && !sameDocListLocked {
			prunedOrig, pruneErr := r.pruneDetachedSharedSignatureList(ctx, listPath, listData, r.documentIndex, nil)
			if pruneErr != nil {
				return nil, pruneErr
			}
			if prunedOrig != nil {
				plan.updatedFiles[listPath] = prunedOrig
			}
		}
		return plan, nil
	}
	if !sameDocListLocked && !otherDocProtected["OFD.xml"] {
		fallbackList, fbErr := r.findRetainedVersionSignatureListExcluding(ctx, versions, deletedIndex, listPath, retainedKeys)
		if fbErr != nil {
			return nil, fbErr
		}
		if fallbackList != "" {
			plan.newEntry = "/" + fallbackList
			if !otherDocUsesList {
				if otherVersionHasList {
					if !otherDocProtected[listPath] && !otherDocListLocked {
						prunedList, pruneErr := pruneDeletedNodes()
						if pruneErr != nil {
							return nil, pruneErr
						}
						if prunedList != nil {
							plan.updatedFiles[listPath] = prunedList
						}
					}
				} else if !otherDocProtected[listPath] && !otherDocListLocked {
					plan.removedFiles[listPath] = true
				}
			} else if !otherDocListLocked {
				keepOnOrig := make(map[[2]string]bool)
				for _, item := range otherScopes {
					hasList := false
					for _, vf := range item.view.versionInfo.Files {
						if cleanPackagePath(vf.Location) == listPath {
							hasList = true
							break
						}
					}
					if !hasList {
						continue
					}
					for _, entry := range retainedEntries {
						if item.view.versionSignatureMatches(ctx, item.scope, entry) {
							if sigPath := cleanPackagePath(signatureRefPath(listPath, entry.BaseLoc)); validPackagePath(sigPath) {
								keepOnOrig[[2]string{entry.ID, sigPath}] = true
							}
						}
					}
				}
				prunedOrig, pruneErr := r.pruneDetachedSharedSignatureList(ctx, listPath, listData, r.documentIndex, keepOnOrig)
				if pruneErr != nil {
					return nil, pruneErr
				}
				if prunedOrig != nil {
					plan.updatedFiles[listPath] = prunedOrig
				}
			}
			return plan, nil
		}
	}
	if sameDocListLocked {
		return nil, nil
	}
	prunedList, err := pruneDeletedNodes()
	if err != nil || prunedList == nil {
		return nil, err
	}
	if !otherDocUsesList {
		if otherDocListLocked {
			return nil, nil
		}
		plan.updatedFiles[listPath] = prunedList
		return plan, nil
	}
	if otherDocProtected["OFD.xml"] {
		if otherDocListLocked {
			return nil, nil
		}
		plan.updatedFiles[listPath] = prunedList
		return plan, nil
	}
	filteredList, err := r.filterSignatureListXMLForCurrentDocument(ctx, listPath, prunedList)
	if err != nil {
		return nil, err
	}
	newListPath := packageAvailableName(r, nil, listPath)
	plan.updatedFiles[newListPath] = filteredList
	plan.newEntry = "/" + newListPath
	merged := maps.Clone(r.files)
	if merged == nil {
		merged = make(map[string][]byte, 1)
	}
	merged[newListPath] = filteredList
	view := r.deriveView(merged, r.documentIndex, r.selectedVersion)
	defer view.releaseZipScratch()
	keepOnOrig := make(map[[2]string]bool)
	for i := range versions {
		if i == deletedIndex {
			continue
		}
		ver := versions[i]
		verLoc := r.resolvePackagePath(ver.Location)
		if !validPackagePath(verLoc) {
			continue
		}
		hasList := false
		for _, file := range ver.Files {
			if r.resolvePackagePath(file.Location) == listPath {
				hasList = true
				break
			}
		}
		if !hasList {
			continue
		}
		if sameDocProtected[verLoc] || otherDocProtected[verLoc] {
			for _, item := range otherScopes {
				if item.view.versionInfo.ID != ver.ID {
					continue
				}
				for _, entry := range retainedEntries {
					if item.view.versionSignatureMatches(ctx, item.scope, entry) {
						if sigPath := cleanPackagePath(signatureRefPath(listPath, entry.BaseLoc)); validPackagePath(sigPath) {
							keepOnOrig[[2]string{entry.ID, sigPath}] = true
						}
					}
				}
			}
			continue
		}
		_, updatedVer, updateErr := signatureUpdateVersionManifest(ctx, view, verLoc, listPath, newListPath, []string{newListPath}, nil)
		if updateErr != nil {
			return nil, updateErr
		}
		if updatedVer != nil {
			plan.updatedFiles[verLoc] = updatedVer
		}
	}
	if !otherDocListLocked {
		prunedOrig, pruneErr := r.pruneDetachedSharedSignatureList(ctx, listPath, listData, r.documentIndex, keepOnOrig)
		if pruneErr != nil {
			return nil, pruneErr
		}
		if prunedOrig != nil {
			plan.updatedFiles[listPath] = prunedOrig
		}
	}
	return plan, ctx.Err()
}

// findRetainedVersionSignatureListExcluding 在排除指定版本后的其余版本清单中查找精确包含保留签名的列表
// 入参: ctx 取消上下文, versions 全部版本信息, excludedIndex 排除的版本索引, currentList 当前签名列表路径, retained 需保留的签名键集合
// 返回: string 命中的既有签名列表路径, error 取消错误
func (r *Reader) findRetainedVersionSignatureListExcluding(ctx context.Context, versions []DocumentVersionInfo, excludedIndex int, currentList string, retained map[[2]string]bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(retained) == 0 {
		return "", nil
	}
	cleanCurrent := cleanPackagePath(currentList)
	preferredDir := path.Dir(cleanCurrent)
	seen := make(map[string]bool)
	best := ""
	bestSameDir := false
	for i, version := range versions {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if i == excludedIndex {
			continue
		}
		for _, file := range version.Files {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			loc := cleanPackagePath(file.Location)
			if !validPackagePath(loc) || loc == cleanCurrent || loc == "OFD.xml" || seen[loc] || !strings.EqualFold(path.Ext(loc), ".xml") {
				continue
			}
			seen[loc] = true
			raw, readErr := r.readFileViewContext(ctx, loc)
			if readErr != nil {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				continue
			}
			var cand struct {
				XMLName xml.Name `xml:"Signatures"`
				Signatures
			}
			if xml.Unmarshal(raw, &cand) != nil || cand.XMLName.Local != "Signatures" || classifyOFDNamespace(cand.XMLName.Space) == ofdXMLUnknown || len(cand.List) != len(retained) {
				continue
			}
			candSeen := make(map[[2]string]bool, len(cand.List))
			matched := true
			for _, entry := range cand.List {
				key := [2]string{entry.ID, cleanPackagePath(signatureRefPath(loc, entry.BaseLoc))}
				if !retained[key] || candSeen[key] {
					matched = false
					break
				}
				candSeen[key] = true
			}
			if !matched || len(candSeen) != len(retained) {
				continue
			}
			sameDir := path.Dir(loc) == preferredDir
			if best == "" || sameDir != bestSameDir && sameDir || sameDir == bestSameDir && loc < best {
				best, bestSameDir = loc, sameDir
			}
		}
	}
	return best, ctx.Err()
}

// findAnyRetainedVersionSignatureListExcluding 在排除指定版本后的其余版本清单中查找任意有效的独立签名列表
// 入参: ctx 取消上下文, versions 全部版本信息, excludedIndex 排除的版本索引, currentList 当前签名列表路径
// 返回: string 命中的保留版本签名列表路径, error 取消错误
func (r *Reader) findAnyRetainedVersionSignatureListExcluding(ctx context.Context, versions []DocumentVersionInfo, excludedIndex int, currentList string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cleanCurrent := cleanPackagePath(currentList)
	preferredDir := path.Dir(cleanCurrent)
	type candidate struct {
		path    string
		current bool
		sameDir bool
		index   int32
		matches int
	}
	var best candidate
	for i := range versions {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if i == excludedIndex {
			continue
		}
		ver := versions[i]
		if err := func() error {
			verView := r.detachedCopy()
			defer verView.releaseZipScratch()
			verView.versionInfo = &ver
			verView.documentRoot = ver.DocRoot
			verView.doc = nil
			seen := make(map[string]bool, len(ver.Files))
			for _, file := range ver.Files {
				if err := ctx.Err(); err != nil {
					return err
				}
				loc := cleanPackagePath(file.Location)
				if !validPackagePath(loc) || loc == cleanCurrent || loc == "OFD.xml" || seen[loc] || !strings.EqualFold(path.Ext(loc), ".xml") {
					continue
				}
				seen[loc] = true
				raw, readErr := r.readFileViewContext(ctx, loc)
				if readErr != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					continue
				}
				var cand struct {
					XMLName xml.Name `xml:"Signatures"`
					Signatures
				}
				if xml.Unmarshal(raw, &cand) != nil || cand.XMLName.Local != "Signatures" || classifyOFDNamespace(cand.XMLName.Space) == ofdXMLUnknown || len(cand.List) == 0 {
					continue
				}
				scope, scopeErr := verView.buildVersionSignatureScope(ctx, loc, cand.Signatures)
				if scopeErr != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					continue
				}
				matches := 0
				for _, entry := range cand.List {
					sigPath := r.resolvePackagePath(signatureRefPath(loc, entry.BaseLoc))
					if !validPackagePath(sigPath) || !r.hasPackageFile(sigPath) {
						continue
					}
					if verView.versionSignatureMatches(ctx, scope, entry) {
						matches++
					}
				}
				if matches == 0 {
					continue
				}
				item := candidate{
					path:    loc,
					current: ver.Current,
					sameDir: preferredDir != "" && path.Dir(loc) == preferredDir,
					index:   ver.Index,
					matches: matches,
				}
				better := best.path == ""
				if !better && item.current != best.current {
					better = item.current
				} else if !better && item.sameDir != best.sameDir {
					better = item.sameDir
				} else if !better && item.index != best.index {
					better = item.index > best.index
				} else if !better && item.matches != best.matches {
					better = item.matches > best.matches
				} else if !better {
					better = item.path < best.path
				}
				if better {
					best = item
				}
			}
			return nil
		}(); err != nil {
			return "", err
		}
	}
	return best.path, ctx.Err()
}

// versionSnapshotFiles 汇总当前入口及其版本清单，补入适用的封面和签章文件
// 入参: ctx 取消上下文
// 返回: map[string]bool 快照文件, error 引用或读取错误
func (r *Reader) versionSnapshotFiles(ctx context.Context) (map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entry, err := r.DocumentRootContext(ctx)
	if err != nil {
		return nil, err
	}
	files, err := r.versionFileDependencies(ctx, entry, nil, nil)
	if err != nil {
		return nil, err
	}
	if r.versionInfo != nil {
		for _, file := range r.versionInfo.Files {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			files[r.resolvePackagePath(file.Location)] = true
		}
	}
	body := r.ofd.DocBody[r.documentIndex]
	data, err := r.readFileViewContext(ctx, "OFD.xml")
	if err != nil {
		return nil, err
	}
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return nil, err
	}
	if info := root.childAt("DocBody", r.documentIndex).child("DocInfo"); info != nil {
		if cover := info.child("Cover"); cover != nil {
			name, err := versionFileLocation("OFD.xml", editorImportText(data, cover))
			if err != nil {
				return nil, err
			}
			files[r.resolvePackagePath(name)] = true
		}
	}
	if signature := r.versionSignaturesContext(ctx, body.Signatures); signature != "" {
		listPath := r.resolvePackagePath(signature)
		listData, err := r.readFileViewContext(ctx, listPath)
		if err != nil {
			return nil, err
		}
		var list Signatures
		if err := xml.Unmarshal(listData, &list); err != nil {
			return nil, err
		}
		_, sharedWithOtherDoc, err := r.currentDocumentSignatureKeys(ctx, listPath, list)
		if err != nil {
			return nil, err
		}
		if !r.currentVersioned() && !sharedWithOtherDoc {
			signed, err := r.versionFileDependencies(ctx, listPath, nil, nil)
			if err != nil {
				return nil, err
			}
			maps.Copy(files, signed)
			for _, sigRef := range list.List {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				sigPath := r.resolvePackagePath(signatureRefPath(listPath, sigRef.BaseLoc))
				if err := r.collectSignatureEvidenceFiles(ctx, sigPath, files); err != nil {
					return nil, err
				}
			}
		} else {
			currentEntries, err := r.viewSignatureEntries(ctx, listPath, list)
			if err != nil {
				return nil, err
			}
			if len(currentEntries) == 0 {
				if len(list.List) != 0 {
					delete(files, listPath)
				}
			} else {
				for _, sigRef := range currentEntries {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					sigPath := r.resolvePackagePath(signatureRefPath(listPath, sigRef.BaseLoc))
					if !validPackagePath(sigPath) {
						continue
					}
					signed, err := r.versionFileDependencies(ctx, sigPath, nil, nil)
					if err != nil {
						return nil, err
					}
					maps.Copy(files, signed)
					if err := r.collectSignatureEvidenceFiles(ctx, sigPath, files); err != nil {
						return nil, err
					}
				}
				keepExistingList := false
				if r.versionInfo != nil && !files[listPath] {
					existingList, err := r.extractedVersionSignaturesPath(ctx, *r.versionInfo, files, path.Dir(listPath))
					if err != nil {
						return nil, err
					}
					if existingList != "" {
						if existingData, readErr := r.readFileViewContext(ctx, existingList); readErr == nil {
							var existing Signatures
							if xml.Unmarshal(existingData, &existing) == nil {
								existingKeys := make(map[[2]string]bool, len(existing.List))
								for _, entry := range existing.List {
									existingKeys[[2]string{entry.ID, cleanPackagePath(signatureRefPath(existingList, entry.BaseLoc))}] = true
								}
								keepExistingList = true
								for _, entry := range currentEntries {
									if !existingKeys[[2]string{entry.ID, cleanPackagePath(signatureRefPath(listPath, entry.BaseLoc))}] {
										keepExistingList = false
										break
									}
								}
							}
						}
					}
				}
				if !keepExistingList {
					files[listPath] = true
				}
			}
		}
	}
	for name := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !r.hasPackageFile(name) {
			return nil, fmt.Errorf("version file not found: %s", name)
		}
	}
	return files, ctx.Err()
}

// collectSignatureEvidenceFiles 解析签名描述并将包内存在的原始签名凭据文件纳入快照文件集
// 入参: ctx 取消上下文, sigPath 签名描述包内路径, files 快照文件集合
// 返回: error 取消错误
func (r *Reader) collectSignatureEvidenceFiles(ctx context.Context, sigPath string, files map[string]bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cleanSig := r.resolvePackagePath(sigPath)
	if !validPackagePath(cleanSig) {
		return nil
	}
	data, err := r.readFileViewContext(ctx, cleanSig)
	if err != nil {
		return ctx.Err()
	}
	sigFile, err := parseSignatureFile(data)
	if err != nil {
		return nil
	}
	for _, ref := range sigFile.SignedInfo.References.Reference {
		if err := ctx.Err(); err != nil {
			return err
		}
		if strings.TrimSpace(ref.FileRef) == "" {
			continue
		}
		refPath := r.resolvePackagePath(signatureRefPath(cleanSig, ref.FileRef))
		if validPackagePath(refPath) && r.hasPackageFile(refPath) && signatureEvidencePath(refPath) {
			files[refPath] = true
		}
	}
	return ctx.Err()
}

// retireVersionFiles 清理修改入口后不再被任何文档或版本引用的候选文件
// 入参: ctx 取消上下文, candidates 待清理路径，OFD.xml始终保留
// 返回: error 依赖读取或取消错误
func (r *Reader) retireVersionFiles(ctx context.Context, candidates map[string]bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	view := r.detachedCopy()
	defer view.releaseZipScratch()
	if err := view.initRootContext(ctx); err != nil {
		return err
	}
	indexes := make([]int, view.DocumentCount())
	for index := range indexes {
		indexes[index] = index
	}
	files, err := view.documentFiles(ctx, indexes...)
	if err != nil {
		return err
	}
	signedFiles, err := view.signatureReferenceFiles(ctx, -1)
	if err != nil {
		return err
	}
	maps.Copy(files, signedFiles)
	for name := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		delete(candidates, name)
		delete(candidates, r.resolvePackagePath(name))
	}
	delete(candidates, "OFD.xml")
	delete(candidates, r.resolvePackagePath("OFD.xml"))
	if len(candidates) != 0 {
		for name := range candidates {
			if err := ctx.Err(); err != nil {
				return err
			}
			delete(r.files, name)
		}
		if r.fastZip != nil && r.zip == nil {
			r.markPackageFilesDeleted(candidates)
		} else if r.zip != nil {
			pruneReaderZip(r, func(file *zip.File) bool {
				return !candidates[cleanPackagePath(file.Name)]
			})
		}
		if src := r.encryptedSource(); src != nil {
			r.setEncryptedSource(src.omit(candidates))
		}
	}
	return nil
}
