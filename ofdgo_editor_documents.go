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
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"
)

// editorDocumentIdentity 标记编辑状态所属的逻辑文档与版本代次，不持有页面或资源数据
type editorDocumentIdentity struct {
	directory string
	docToken  uint64
	version   string
	verToken  uint64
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
	e.recordTransaction(before)
	return nil
}

// DocumentInfo 获取指定文档信息的独立副本，不切换当前文档
// 入参: index 文档索引，从0开始
// 返回: DocInfo 文档信息, error 索引错误
func (e *Editor) DocumentInfo(index int) (DocInfo, error) {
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
	if reflect.DeepEqual(before, info) {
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
		reader.files[reader.resolvePackagePath("OFD.xml")] = updated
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
		ignoreCase := reader.compatibility.IgnorePathCase
		for name := range reader.fileNames {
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
			reader.files[directory+strings.TrimPrefix(name, "Doc_0")] = content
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
		reader.files[reader.resolvePackagePath("OFD.xml")] = editorPatchXML(data, []editorXMLPatch{{position, position, bytes.TrimPrefix(body, []byte(xml.Header))}})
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
		reader.files[reader.resolvePackagePath("OFD.xml")] = editorPatchXML(data, patches)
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
				for name := range reader.fileNames {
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
		if reader.zip != nil {
			pruneReaderZip(reader, func(file *zip.File) bool {
				return !removed[cleanPackagePath(file.Name)]
			})
		}
		if src := reader.encryptedSource(); src != nil {
			reader.setEncryptedSource(src.omit(removed))
		}
		if len(updatedLists) != 0 {
			if reader.files == nil {
				reader.files = make(map[string][]byte, len(updatedLists)+1)
			}
			maps.Copy(reader.files, updatedLists)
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

// matches 判断两个编辑状态是否属于同一逻辑文档与版本实例
// 入参: other 另一编辑状态的文档身份
// 返回: bool 是否为同一文档版本
func (identity editorDocumentIdentity) matches(other editorDocumentIdentity) bool {
	return identity == other
}

// editDocumentsWithIdentity 在独立快照中修改文档入口并同步更新逻辑文档与版本代次
// 入参: ctx 取消上下文, keepVersion 是否保留已选历史版本, sameDoc 是否停留在当前逻辑文档与版本, edit 修改包快照并返回新的当前文档索引, afterAdopt 提交前更新代次的回调
// 返回: error 修改或取消错误
func (e *Editor) editDocumentsWithIdentity(ctx context.Context, keepVersion, sameDoc bool, edit func(*Reader, []byte, *editorXML) (int, error), afterAdopt func(*Editor, *Reader)) error {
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
	index, sameDoc, err := edit(reader, data, root)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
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
	e.recordTransaction(before)
	return nil
}

// adoptDocumentReader 接入已加载的编辑入口并按是否保持同一逻辑文档与版本合并会话状态和淘汰文件记录
// 入参: ctx 取消上下文, reader 不拥有输入文件的独立阅读器, retiredTags 已淘汰的旧标引路径, sameDoc 是否停留在当前逻辑文档与版本
// 返回: error 编辑器初始化错误
func (e *Editor) adoptDocumentReader(ctx context.Context, reader *Reader, retiredTags map[string]bool, sameDoc bool) error {
	if reader.zip != nil && reader.sourceFile == nil {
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
		for _, resource := range e.resources {
			if err := ctx.Err(); err != nil {
				return err
			}
			if resource.font == nil || resource.font.FontFile == "" || !next.source.reader.fileNames[resource.name] {
				continue
			}
			if slices.ContainsFunc(next.resources, func(item editorResource) bool { return item.font != nil && item.font.ID == resource.font.ID }) {
				continue
			}
			data, readErr := next.source.reader.readFileViewContext(ctx, resource.name)
			if readErr != nil {
				return readErr
			}
			cloned := editorResource{name: resource.name, data: data, font: cloneEditorData(resource.font), subset: resource.subset}
			if e.source == nil || !e.source.reader.fileNames[resource.name] || resource.drawSource == editorSessionNewFontMark {
				cloned.drawSource = editorSessionNewFontMark
			}
			next.resources = append(next.resources, cloned)
			if parsed := e.fonts[resource.font.ID]; parsed != nil && bytes.Equal(parsed.Data, data) {
				next.fonts[resource.font.ID] = parsed
			}
		}
		if err := next.retainLoadedStates(ctx, e); err != nil {
			return err
		}
		next.source.fallbackDocID = e.source.fallbackDocID
		next.source.fromNew = e.source.fromNew
		next.source.mayShrinkResources = next.source.mayShrinkResources || e.source.mayShrinkResources || e.hasEmbeddedSessionFonts()
		next.source.removedAttachments = maps.Clone(e.source.removedAttachments)
		next.source.idsReady = next.source.idsReady || e.source.idsReady
	}
	next.history, next.historyIndex, next.historyLimit = e.history, e.historyIndex, e.historyLimit
	next.revision, next.serial = e.revision, e.serial
	next.OnWriteProgress, next.output = e.OnWriteProgress, e.output
	next.encryption = e.encryption
	next.encHold = e.encHold
	next.saveTarget, next.sourceFile = e.saveTarget, e.sourceFile
	next.backends, next.fontDirs, next.fontFS = e.backends, e.fontDirs, e.fontFS
	next.SetResources(e.runtimeResources)
	next.validatedPaths = e.validatedPaths
	next.identityCounter = e.identityCounter
	next.docTokens = e.docTokens
	next.verTokens = e.verTokens
	*e = *next
	e.syncEncryptionHold()
	return nil
}

// editorVersionTokenKey 构造逻辑文档目录与版本标识的代次键
// 入参: directory 规范化文档目录, version 版本标识
// 返回: string 复合代次键
func editorVersionTokenKey(directory, version string) string {
	return directory + "\x00" + version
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
