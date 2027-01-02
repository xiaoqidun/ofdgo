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
	"io"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// DocumentVersionInfo 文档版本信息，Location、DocRoot及Files中的路径均相对于包根目录
// Index为版本号，Version为该版本适用的格式版本，CreationDate保留原始日期文本
type DocumentVersionInfo struct {
	ID           string
	Index        int32
	Current      bool
	Location     string
	Version      string
	Name         string
	CreationDate string
	DocRoot      string
	Files        []VersionFile
}

// VersionFile 文档版本中的文件标识与包内路径
type VersionFile struct {
	ID       string
	Location string
}

// versionSignatureScope 保存多版本签章归属判定的文件与页面索引
type versionSignatureScope struct {
	listPath            string
	listInVersion       bool
	versionLoc          string
	versionDocRoot      string
	versionFiles        map[string]bool
	versionPages        map[string]bool
	otherVersionRoots   map[string]bool
	otherVersionFiles   map[string]bool
	explicitSigs        map[string]bool
	lockingExplicitSigs map[string]bool
	hasExplicitSig      bool
	sharesMainRoot      bool
}

// versionScopeCacheKey 按文档索引、版本标识、签名列表路径与全部签名条目路径唯一区分只读归档版本作用域
type versionScopeCacheKey struct {
	docIndex   int
	versionID  string
	versionLoc string
	listPath   string
	sigCount   int
	sigLocs    string
}

// versionScopeStore 为只读归档并发安全缓存多版本签章作用域与版本页面ID集合
type versionScopeStore struct {
	mu             sync.RWMutex
	ignoreCase     bool
	scopes         map[versionScopeCacheKey]*versionSignatureScope
	pagesByDocRoot map[string]map[string]bool
}

// versionEditFile 保存结构文件及引用位置，仅在改写时读取尚未加载的原文
type versionEditFile struct {
	reader *Reader
	name   string
	data   []byte
	links  []versionEditLink
}

// versionEditLink 记录文件引用的位置与包内目标
type versionEditLink struct {
	node      *editorXML
	attribute string
	target    string
}

// versionEditGraph 保存一个入口的结构文件与全部直接、间接文件依赖
type versionEditGraph struct {
	files map[string]*versionEditFile
	used  map[string]bool
}

// decodeVersionSignaturesContext 优先零反射解析签名列表XML并在非UTF-8或含DTD时回退标准库
// 入参: ctx 取消上下文, data 签名列表XML字节
// 返回: Signatures 解析后的签名列表, bool 是否解析成功且包含条目
func decodeVersionSignaturesContext(ctx context.Context, data []byte) (Signatures, bool) {
	if list, fastOK, fastErr := decodeSignaturesFast(ctx, data); fastErr == nil && fastOK {
		return list, len(list.List) > 0
	} else if fastErr != nil {
		return Signatures{}, false
	}
	var list Signatures
	if xml.Unmarshal(data, &list) != nil || len(list.List) == 0 {
		return Signatures{}, false
	}
	return list, true
}

// parseDocumentVersionFast 使用池化无反射fastXMLScanner解析版本描述XML，遇到冷门语法时返回false回退标准解码器
// 入参: ctx 取消上下文, id 期望版本标识, location 版本描述包内路径, data 原始XML字节
// 返回: DocumentVersionInfo 版本信息, bool 是否由快速扫描器处理完毕, error 结构、校验或取消错误
func parseDocumentVersionFast(ctx context.Context, id, location string, data []byte) (DocumentVersionInfo, bool, error) {
	if err := ctx.Err(); err != nil {
		return DocumentVersionInfo{}, false, err
	}
	if len(data) < 12 {
		return DocumentVersionInfo{}, false, nil
	}
	pos := 0
	if data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		pos = 3
	} else if data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0 {
		return DocumentVersionInfo{}, false, nil
	}
	s := fastXMLScannerPool.Get().(*fastXMLScanner)
	defer func() {
		resetHeaderFastScanner(s)
		if cap(s.scratchCodes) <= 1024 && cap(s.scratchPending) <= 1024 && cap(s.attrPool) <= 512 {
			fastXMLScannerPool.Put(s)
		}
	}()
	s.ctx = ctx
	s.data = data
	s.pos = pos
	s.ns = s.ns[:0]
	s.attrPool = s.attrPool[:0]
	s.localArena = graphicObjectArena{}
	s.arena = &s.localArena
	s.steps = 0
	s.failed = false
	s.err = nil
	fail := func() (DocumentVersionInfo, bool, error) {
		if s.err != nil {
			return DocumentVersionInfo{}, false, s.err
		}
		if err := ctx.Err(); err != nil {
			return DocumentVersionInfo{}, false, err
		}
		return DocumentVersionInfo{}, false, nil
	}
	rootTag, ok := s.nextStartTag()
	if !ok {
		return fail()
	}
	if string(rootTag.local) != "DocVersion" {
		return DocumentVersionInfo{}, true, fmt.Errorf("invalid version descriptor %s", location)
	}
	var rootID, ver, name, creationDate string
	for _, a := range rootTag.attrs {
		val, decOK := s.decodeAttr(a.val)
		if !decOK {
			return fail()
		}
		switch string(a.local) {
		case "ID":
			rootID = val
		case "Version":
			ver = val
		case "Name":
			name = val
		case "CreationDate":
			creationDate = val
		}
	}
	if strings.TrimSpace(rootID) != id {
		return DocumentVersionInfo{}, true, fmt.Errorf("invalid version descriptor %s", location)
	}
	info := DocumentVersionInfo{ID: id, Location: location, Version: ver, Name: name, CreationDate: creationDate}
	var files, entry bool
	ids := map[string]bool{id: true}
	if !rootTag.selfEnd {
		for {
			child, hasChild := s.nextChildOrEnd(rootTag.fullName)
			if s.failed {
				return fail()
			}
			if !hasChild {
				break
			}
			isOFD := child.space == "" || classifyOFDNamespace(child.space) != ofdXMLUnknown
			switch {
			case isOFD && string(child.local) == "FileList":
				if files {
					return DocumentVersionInfo{}, true, fmt.Errorf("duplicate version FileList in %s", location)
				}
				files = true
				if !child.selfEnd {
					for {
						fc, hasFC := s.nextChildOrEnd(child.fullName)
						if s.failed {
							return fail()
						}
						if !hasFC {
							break
						}
						if (fc.space == "" || classifyOFDNamespace(fc.space) != ofdXMLUnknown) && string(fc.local) == "File" {
							var fileID string
							for _, a := range fc.attrs {
								if string(a.local) == "ID" {
									val, decOK := s.decodeAttr(a.val)
									if !decOK {
										return fail()
									}
									fileID = strings.TrimSpace(val)
									break
								}
							}
							if !ofdXMLIDValid(fileID) || ids[fileID] {
								return DocumentVersionInfo{}, true, fmt.Errorf("invalid or duplicate version file ID %q", fileID)
							}
							ids[fileID] = true
							var val string
							if !fc.selfEnd {
								var txtOK bool
								val, txtOK = s.readCharData(fc)
								if !txtOK {
									return fail()
								}
							}
							locName, locErr := versionFileLocation(location, val)
							if locErr != nil {
								return DocumentVersionInfo{}, true, locErr
							}
							info.Files = append(info.Files, VersionFile{ID: fileID, Location: locName})
						} else if !fc.selfEnd && !s.skipElement(fc) {
							return fail()
						}
						s.popNS(fc.nsMark)
					}
				}
			case isOFD && string(child.local) == "DocRoot":
				if entry {
					return DocumentVersionInfo{}, true, fmt.Errorf("duplicate version DocRoot in %s", location)
				}
				var val string
				if !child.selfEnd {
					var txtOK bool
					val, txtOK = s.readCharData(child)
					if !txtOK {
						return fail()
					}
				}
				docRoot, locErr := versionFileLocation(location, val)
				if locErr != nil {
					return DocumentVersionInfo{}, true, locErr
				}
				info.DocRoot = docRoot
				entry = true
			default:
				if !child.selfEnd && !s.skipElement(child) {
					return fail()
				}
			}
			s.popNS(child.nsMark)
		}
	}
	s.popNS(rootTag.nsMark)
	if !s.skipTrailingMisc() || s.pos != len(s.data) {
		return fail()
	}
	if !files || !entry {
		return DocumentVersionInfo{}, true, fmt.Errorf("missing version FileList or DocRoot in %s", location)
	}
	for _, file := range info.Files {
		if err := ctx.Err(); err != nil {
			return DocumentVersionInfo{}, true, err
		}
		if file.Location == info.DocRoot {
			return info, true, nil
		}
	}
	return DocumentVersionInfo{}, true, fmt.Errorf("version DocRoot absent from FileList: %s", info.DocRoot)
}

// probeRootElementFast 使用池化无反射fastXMLScanner从前导字节快速探测XML根元素名称
// 入参: ctx 取消上下文, data 前导UTF-8字节
// 返回: xml.Name 根元素名, bool 是否完成快速探测, error 取消错误
func probeRootElementFast(ctx context.Context, data []byte) (xml.Name, bool, error) {
	if err := ctx.Err(); err != nil {
		return xml.Name{}, false, err
	}
	if len(data) < 3 {
		return xml.Name{}, false, nil
	}
	pos := 0
	if data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		pos = 3
	} else if data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0 {
		return xml.Name{}, false, nil
	}
	s := fastXMLScannerPool.Get().(*fastXMLScanner)
	defer func() {
		resetHeaderFastScanner(s)
		if cap(s.scratchCodes) <= 1024 && cap(s.scratchPending) <= 1024 && cap(s.attrPool) <= 512 {
			fastXMLScannerPool.Put(s)
		}
	}()
	s.ctx = ctx
	s.data = data
	s.pos = pos
	s.ns = s.ns[:0]
	s.attrPool = s.attrPool[:0]
	s.localArena = graphicObjectArena{}
	s.arena = &s.localArena
	s.steps = 0
	s.failed = false
	s.err = nil
	tag, ok := s.nextStartTag()
	if !ok {
		if s.err != nil {
			return xml.Name{}, false, s.err
		}
		return xml.Name{}, false, ctx.Err()
	}
	return xml.Name{Space: tag.space, Local: string(tag.local)}, true, nil
}

// parseVersionEntries 校验一个文档的版本列表，复用已解析的主入口节点
// 入参: ctx 取消上下文, body 文档入口节点
// 返回: []DocumentVersionInfo 版本入口属性, error 结构或取消错误
func parseVersionEntries(ctx context.Context, body *editorXML) ([]DocumentVersionInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	versions := body.child("Versions")
	if versions == nil {
		return nil, nil
	}
	if body.childAt("Versions", 1) != nil {
		return nil, fmt.Errorf("multiple version lists")
	}
	var result []DocumentVersionInfo
	ids := make(map[string]bool)
	for _, node := range versions.children {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !node.matchesOFD("Version") {
			continue
		}
		id := strings.TrimSpace(node.attr("ID"))
		if !ofdXMLIDValid(id) || ids[id] {
			return nil, fmt.Errorf("invalid or duplicate version ID %q", id)
		}
		ids[id] = true
		index, err := strconv.ParseInt(strings.TrimSpace(node.attr("Index")), 10, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid version Index for %s: %w", id, err)
		}
		current := false
		if node.hasAttr("Current") {
			switch strings.TrimSpace(node.attr("Current")) {
			case "true", "1":
				current = true
			case "false", "0":
			default:
				return nil, fmt.Errorf("invalid version Current for %s", id)
			}
		}
		location, err := versionFileLocation("OFD.xml", node.attr("BaseLoc"))
		if err != nil {
			return nil, fmt.Errorf("version %s: %w", id, err)
		}
		result = append(result, DocumentVersionInfo{ID: id, Index: int32(index), Current: current, Location: location})
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("empty version list")
	}
	return result, nil
}

// versionFileLocation 解析版本描述中的ST_Loc，拒绝空路径和包外路径
// 入参: owner 所在XML路径, value 引用路径
// 返回: string 包内路径, error 路径错误
func versionFileLocation(owner, value string) (string, error) {
	name := resolveResourcePath(owner, "", value)
	if name == "" || !validPackagePath(name) {
		return "", fmt.Errorf("invalid version file location %q", value)
	}
	return name, nil
}

// versionScopeSigLocsKey 将签名列表全部BaseLoc无碰撞编码为缓存键字段
// 入参: list 签名列表条目
// 返回: string 唯一编码键
func versionScopeSigLocsKey(list []Signature) string {
	switch len(list) {
	case 0:
		return ""
	case 1:
		return list[0].BaseLoc
	}
	total := 0
	for _, item := range list {
		total += len(item.BaseLoc) + 6
	}
	var b strings.Builder
	b.Grow(total)
	var numBuf [20]byte
	for _, item := range list {
		b.Write(strconv.AppendInt(numBuf[:0], int64(len(item.BaseLoc)), 10))
		b.WriteByte(':')
		b.WriteString(item.BaseLoc)
		b.WriteByte('|')
	}
	return b.String()
}

// pruneExtractedSignatureList 移除提取版本签名列表中指向缺失文件的悬空签名条目
// 入参: ctx 取消上下文, loc 签名列表包内路径, raw 原签名列表XML, files 提取版本包含的文件集合
// 返回: []byte 清理后的XML, error 解析或取消错误
func pruneExtractedSignatureList(ctx context.Context, loc string, raw []byte, files map[string]bool) ([]byte, error) {
	root, err := parseEditorXMLContext(ctx, raw)
	if err != nil {
		return nil, err
	}
	var patches []editorXMLPatch
	for _, node := range root.children {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !node.matchesOFD("Signature") {
			continue
		}
		sigPath := cleanPackagePath(signatureRefPath(loc, node.attr("BaseLoc")))
		if !validPackagePath(sigPath) || !files[sigPath] {
			patches = append(patches, editorXMLPatch{start: node.start, end: node.end})
		}
	}
	if len(patches) == 0 {
		return raw, nil
	}
	return editorPatchXML(raw, patches), nil
}

// versionEditLinkRelative 判断结构文件内的引用原文是否为相对路径
// 入参: source 结构文件原文, link 引用项
// 返回: bool 是否为相对路径
func versionEditLinkRelative(source []byte, link versionEditLink) bool {
	var value string
	if link.attribute == "" {
		value = editorImportText(source, link.node)
	} else {
		value = link.node.attr(link.attribute)
	}
	trimmed := strings.ReplaceAll(strings.TrimSpace(value), "\\", "/")
	return trimmed != "" && !strings.HasPrefix(trimmed, "/")
}

// lookupScope 查询已缓存的只读版本签章归属作用域
// 入参: key 作用域缓存键
// 返回: *versionSignatureScope 命中作用域, bool 是否命中
func (s *versionScopeStore) lookupScope(key versionScopeCacheKey) (*versionSignatureScope, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.RLock()
	v, ok := s.scopes[key]
	s.mu.RUnlock()
	return v, ok
}

// storeScope 写入只读版本签章归属作用域缓存
// 入参: key 作用域缓存键, scope 已构造的只读作用域
func (s *versionScopeStore) storeScope(key versionScopeCacheKey, scope *versionSignatureScope) {
	if s == nil || scope == nil {
		return
	}
	s.mu.Lock()
	if s.scopes == nil {
		s.scopes = make(map[versionScopeCacheKey]*versionSignatureScope, 8)
	}
	s.scopes[key] = scope
	s.mu.Unlock()
}

// lookupPages 查询指定版本文档根路径已解析的页面ID集合
// 入参: docRoot 规范化文档根路径
// 返回: map[string]bool 页面ID集合, bool 是否命中
func (s *versionScopeStore) lookupPages(docRoot string) (map[string]bool, bool) {
	if s == nil || docRoot == "" {
		return nil, false
	}
	s.mu.RLock()
	v, ok := s.pagesByDocRoot[docRoot]
	s.mu.RUnlock()
	return v, ok
}

// storePages 写入指定版本文档根路径的只读页面ID集合缓存
// 入参: docRoot 规范化文档根路径, pages 页面ID集合
func (s *versionScopeStore) storePages(docRoot string, pages map[string]bool) {
	if s == nil || docRoot == "" || pages == nil {
		return
	}
	s.mu.Lock()
	if s.pagesByDocRoot == nil {
		s.pagesByDocRoot = make(map[string]map[string]bool, 4)
	}
	s.pagesByDocRoot[docRoot] = pages
	s.mu.Unlock()
}

// DocumentVersionCount 获取当前文档的版本数量，不读取版本描述文件
// 返回: int 版本数量, error 入口读取或结构错误
func (r *Reader) DocumentVersionCount() (int, error) {
	if r.documentIndex >= 0 && r.documentIndex < r.DocumentCount() && !r.ofd.DocBody[r.documentIndex].versioned {
		return 0, nil
	}
	entries, err := r.documentVersionEntries()
	return len(entries), err
}

// DocumentVersions 按入口顺序读取当前文档的版本信息，不切换文档或读取文件清单中的内容
// 返回独立副本；没有版本列表时返回nil，不以版本号推测默认版本
// 返回: []DocumentVersionInfo 版本信息, error 读取或描述错误
func (r *Reader) DocumentVersions() ([]DocumentVersionInfo, error) {
	return r.DocumentVersionsContext(context.Background())
}

// DocumentVersionsContext 按入口顺序读取版本信息，支持取消描述文件和文件清单的解析
// 返回独立副本，不切换当前版本，也不读取文件清单中的内容
// 入参: ctx 取消上下文
// 返回: []DocumentVersionInfo 版本信息, error 读取、描述或取消错误
func (r *Reader) DocumentVersionsContext(ctx context.Context) ([]DocumentVersionInfo, error) {
	entries, err := r.documentVersionEntriesContext(ctx)
	if err != nil {
		return nil, err
	}
	for i, entry := range entries {
		info, err := r.readDocumentVersionContext(ctx, entry.ID, entry.Location)
		if err != nil {
			return nil, fmt.Errorf("version %s: %w", entry.ID, err)
		}
		info.Index, info.Current = entry.Index, entry.Current
		entries[i] = info
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

// documentVersionEntries 读取当前文档的版本入口，不提前加载各版本描述
// 返回: []DocumentVersionInfo 入口属性, error 读取或描述错误
func (r *Reader) documentVersionEntries() ([]DocumentVersionInfo, error) {
	return r.documentVersionEntriesContext(context.Background())
}

// documentVersionEntriesContext 读取版本入口，优先直读已解析OFD.DocBody.Versions并在需要时响应取消
// 入参: ctx 取消上下文
// 返回: []DocumentVersionInfo 入口属性, error 读取、描述或取消错误
func (r *Reader) documentVersionEntriesContext(ctx context.Context) ([]DocumentVersionInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.documentIndex < 0 || r.documentIndex >= r.DocumentCount() {
		return nil, fmt.Errorf("no docbody found")
	}
	body := r.ofd.DocBody[r.documentIndex]
	if !body.versioned {
		return nil, nil
	}
	if body.Versions != nil && len(body.Versions.Version) > 0 {
		result := make([]DocumentVersionInfo, 0, len(body.Versions.Version))
		ids := make(map[string]bool, len(body.Versions.Version))
		for _, v := range body.Versions.Version {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			id := strings.TrimSpace(v.ID)
			if !ofdXMLIDValid(id) || ids[id] {
				return nil, fmt.Errorf("invalid or duplicate version ID %q", id)
			}
			ids[id] = true
			location, err := versionFileLocation("OFD.xml", v.BaseLoc)
			if err != nil {
				return nil, fmt.Errorf("version %s: %w", id, err)
			}
			result = append(result, DocumentVersionInfo{ID: id, Index: v.Index, Current: v.Current, Location: location})
		}
		return result, nil
	}
	data, err := r.readFileViewContext(ctx, "OFD.xml")
	if err != nil {
		return nil, err
	}
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return nil, err
	}
	bodyNode := root.childAt("DocBody", r.documentIndex)
	if bodyNode == nil {
		return nil, fmt.Errorf("document body not found: %d", r.documentIndex)
	}
	return parseVersionEntries(ctx, bodyNode)
}

// readDocumentVersionContext 读取版本描述，优先通过池化缓冲与fastXMLScanner零反射解析，异常语法回退标准解码器
// 入参: ctx 取消上下文, id 入口中的版本标识, location 描述文件路径
// 返回: DocumentVersionInfo 版本信息, error 读取、描述或取消错误
func (r *Reader) readDocumentVersionContext(ctx context.Context, id, location string) (DocumentVersionInfo, error) {
	if err := ctx.Err(); err != nil {
		return DocumentVersionInfo{}, err
	}
	raw, release, err := r.readFileViewPooledContext(ctx, location)
	if err != nil {
		return DocumentVersionInfo{}, err
	}
	if info, ok, fastErr := parseDocumentVersionFast(ctx, id, location, raw); ok || fastErr != nil {
		release()
		return info, fastErr
	}
	decoder := xml.NewDecoder(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(raw)), ctx: ctx})
	defer release()
	var info DocumentVersionInfo
	var root, parent *editorXML
	var files, entry bool
	ids := map[string]bool{id: true}
	for {
		if err := ctx.Err(); err != nil {
			return DocumentVersionInfo{}, err
		}
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return DocumentVersionInfo{}, err
		}
		switch start := token.(type) {
		case xml.StartElement:
			node := &editorXML{name: start.Name, attrs: start.Attr, parent: parent}
			if parent == nil {
				if root != nil || start.Name.Local != "DocVersion" || strings.TrimSpace(node.attr("ID")) != id {
					return DocumentVersionInfo{}, fmt.Errorf("invalid version descriptor %s", location)
				}
				root, parent = node, node
				info = DocumentVersionInfo{ID: id, Location: location, Version: node.attr("Version"), Name: node.attr("Name"), CreationDate: node.attr("CreationDate")}
				continue
			}
			switch {
			case parent == root && node.matchesOFD("FileList"):
				if files {
					return DocumentVersionInfo{}, fmt.Errorf("duplicate version FileList in %s", location)
				}
				files, parent = true, node
			case parent == root && node.matchesOFD("DocRoot"):
				if entry {
					return DocumentVersionInfo{}, fmt.Errorf("duplicate version DocRoot in %s", location)
				}
				var value string
				if err := decoder.DecodeElement(&value, &start); err != nil {
					return DocumentVersionInfo{}, err
				}
				info.DocRoot, err = versionFileLocation(location, value)
				if err != nil {
					return DocumentVersionInfo{}, err
				}
				entry = true
			case parent != root && node.matchesOFD("File"):
				fileID := strings.TrimSpace(node.attr("ID"))
				if !ofdXMLIDValid(fileID) || ids[fileID] {
					return DocumentVersionInfo{}, fmt.Errorf("invalid or duplicate version file ID %q", fileID)
				}
				ids[fileID] = true
				var value string
				if err := decoder.DecodeElement(&value, &start); err != nil {
					return DocumentVersionInfo{}, err
				}
				name, err := versionFileLocation(location, value)
				if err != nil {
					return DocumentVersionInfo{}, err
				}
				info.Files = append(info.Files, VersionFile{ID: fileID, Location: name})
			default:
				if err := decoder.Skip(); err != nil {
					return DocumentVersionInfo{}, err
				}
			}
		case xml.EndElement:
			parent = parent.parent
		}
	}
	if !files || !entry {
		return DocumentVersionInfo{}, fmt.Errorf("missing version FileList or DocRoot in %s", location)
	}
	for _, file := range info.Files {
		if err := ctx.Err(); err != nil {
			return DocumentVersionInfo{}, err
		}
		if file.Location == info.DocRoot {
			return info, nil
		}
	}
	return DocumentVersionInfo{}, fmt.Errorf("version DocRoot absent from FileList: %s", info.DocRoot)
}

// DocumentRoot 获取当前阅读入口的包内路径，不改写OFD中的主入口
// 未显式选择时使用唯一的Current版本；没有默认版本时使用主入口，多个默认版本返回错误
// 返回: string 阅读入口, error 版本选择或描述错误
func (r *Reader) DocumentRoot() (string, error) {
	return r.DocumentRootContext(context.Background())
}

// DocumentRootContext 获取当前阅读入口，解析版本列表和文件清单时响应取消
// 取消或失败时不缓存本次选择结果，入口选择规则与DocumentRoot相同
// 入参: ctx 取消上下文
// 返回: string 阅读入口, error 版本选择、读取或取消错误
func (r *Reader) DocumentRootContext(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if r.documentRoot != "" {
		return r.documentRoot, nil
	}
	if r.documentIndex < 0 || r.documentIndex >= r.DocumentCount() {
		return "", fmt.Errorf("no docbody found")
	}
	body := r.ofd.DocBody[r.documentIndex]
	if r.selectedVersion != nil && *r.selectedVersion == "" || !body.versioned && r.selectedVersion == nil {
		root, err := versionFileLocation("OFD.xml", body.DocRoot)
		if err == nil {
			r.documentRoot = root
		}
		return root, err
	}
	entries, err := r.documentVersionEntriesContext(ctx)
	if err != nil {
		return "", err
	}
	var selected *DocumentVersionInfo
	for i := range entries {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		entry := &entries[i]
		if r.selectedVersion != nil && entry.ID == *r.selectedVersion || r.selectedVersion == nil && entry.Current {
			if selected != nil {
				return "", fmt.Errorf("multiple current document versions")
			}
			selected = entry
		}
	}
	if selected == nil {
		if r.selectedVersion != nil {
			return "", fmt.Errorf("document version not found: %s", *r.selectedVersion)
		}
		root, err := versionFileLocation("OFD.xml", body.DocRoot)
		if err == nil {
			r.documentRoot = root
		}
		return root, err
	}
	info, err := r.readDocumentVersionContext(ctx, selected.ID, selected.Location)
	if err != nil {
		return "", fmt.Errorf("version %s: %w", selected.ID, err)
	}
	info.Index, info.Current = selected.Index, selected.Current
	if err := ctx.Err(); err != nil {
		return "", err
	}
	r.documentRoot, r.versionInfo = info.DocRoot, &info
	return r.documentRoot, nil
}

// DocumentVersionID 获取当前阅读的版本标识，主入口返回空字符串
// 返回: string 版本标识, error 版本选择或描述错误
func (r *Reader) DocumentVersionID() (string, error) {
	if _, err := r.DocumentRoot(); err != nil {
		return "", err
	}
	if r.versionInfo == nil {
		return "", nil
	}
	return r.versionInfo.ID, nil
}

// DocumentVersion 创建指定版本的独立阅读器，保留整个包，不改变当前阅读器或共享可变缓存
// 返回值不关闭输入文件，使用期间不得关闭持有输入文件的原阅读器
// 入参: id 版本标识，空值显式选择主入口；Document可重新按Current选择默认版本
// 返回: *Reader 版本阅读器, error 选择或读取错误
func (r *Reader) DocumentVersion(id string) (*Reader, error) {
	return r.DocumentVersionContext(context.Background(), id)
}

// DocumentVersionContext 创建指定版本的独立阅读器，读取版本及关联内容时响应取消
// 返回值不关闭输入文件，使用期间不得关闭持有输入文件的原阅读器
// 入参: ctx 取消上下文, id 版本标识，空值选择主入口
// 返回: *Reader 版本阅读器, error 读取或取消错误
func (r *Reader) DocumentVersionContext(ctx context.Context, id string) (*Reader, error) {
	next := r.deriveView(nil, r.documentIndex, &id)
	next.pdfDestinations = r.pdfDestinations.clone()
	if err := next.initRootContext(ctx); err != nil {
		next.releaseZipScratch()
		return nil, err
	}
	if _, err := next.docContext(ctx); err != nil {
		next.releaseZipScratch()
		return nil, err
	}
	next.bindEncryptionHold()
	return next, nil
}

// ExtractVersion 将当前文档的指定版本提取为独立阅读器，可继续编辑或另存，不改变原包
// 仅保留版本文件清单中的文件并重建单文档入口，不保留版本列表；原签名可能因入口变化而失效
// 文件内容按需读取，使用期间不得关闭持有输入文件的原阅读器；返回值不关闭输入文件
// 入参: id 版本标识，空值选择唯一的Current版本，没有默认版本或存在歧义时返回错误
// 返回: *Reader 版本阅读器, error 选择、读取或文件缺失错误
func (r *Reader) ExtractVersion(id string) (*Reader, error) {
	return r.ExtractVersionContext(context.Background(), id)
}

// ExtractVersionContext 将指定版本提取为独立阅读器，扫描、读取和解析时响应取消
// 文件保留范围、入口选择和输入文件生命周期与ExtractVersion相同，取消或失败不改变原包
// 入参: ctx 取消上下文, id 版本标识，空值选择唯一的Current版本
// 返回: *Reader 版本阅读器, error 选择、读取或取消错误
func (r *Reader) ExtractVersionContext(ctx context.Context, id string) (*Reader, error) {
	entries, err := r.documentVersionEntriesContext(ctx)
	if err != nil {
		return nil, err
	}
	var selected *DocumentVersionInfo
	for i := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry := &entries[i]
		if id != "" && entry.ID == id || id == "" && entry.Current {
			if selected != nil {
				return nil, fmt.Errorf("multiple current document versions")
			}
			selected = entry
		}
	}
	if selected == nil {
		if id == "" {
			return nil, fmt.Errorf("no current document version")
		}
		return nil, fmt.Errorf("document version not found: %s", id)
	}
	version, err := r.readDocumentVersionContext(ctx, selected.ID, selected.Location)
	if err != nil {
		return nil, fmt.Errorf("version %s: %w", selected.ID, err)
	}
	files := make(map[string]bool, len(version.Files))
	for _, file := range version.Files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		actual := r.resolvePackagePath(file.Location)
		if !r.hasPackageFile(actual) {
			return nil, fmt.Errorf("version %s file not found: %s", selected.ID, file.Location)
		}
		files[actual] = true
	}
	root, overrides, err := r.extractedVersionRootWithOverrides(ctx, version, files)
	if err != nil {
		return nil, err
	}
	next := &Reader{path: r.path, sourceFile: r.sourceFile, files: map[string][]byte{"OFD.xml": root}, encryption: r.encryption, runtime: r.runtime, compatibility: r.compatibility}
	maps.Copy(next.files, overrides)
	for name := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !strings.EqualFold(name, "OFD.xml") && overrides[name] == nil {
			if data, ok := r.files[name]; ok {
				next.files[name] = data
			}
		}
	}
	srcZip := r.zip
	if srcZip == nil && r.fastZip != nil {
		var err error
		srcZip, err = r.fastZip.stdZipReader()
		if err != nil {
			return nil, err
		}
	}
	if srcZip != nil {
		var kept []*zip.File
		for _, file := range srcZip.File {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			name := cleanPackagePath(file.Name)
			if !strings.EqualFold(name, "OFD.xml") && files[name] && overrides[name] == nil && !file.FileInfo().IsDir() {
				kept = append(kept, file)
			}
		}
		next.zip = &zip.Reader{Comment: srcZip.Comment, File: kept}
		registerFastZipDecompressor(next.zip)
		next.archiveID = nextReaderArchiveID.Add(1)
		next.maxIDCache = &archiveMaxIDCache{}
	}
	if src := r.encryptedSource(); src != nil {
		keep := make(map[string]bool, len(files))
		for name := range files {
			if !strings.EqualFold(name, "OFD.xml") && overrides[name] == nil {
				keep[name] = true
			}
		}
		next.setEncryptedSource(src.filter(keep))
	}
	if err := next.initRootContext(ctx); err != nil {
		next.releaseZipScratch()
		return nil, err
	}
	if _, err := next.docStructureContext(ctx); err != nil {
		next.releaseZipScratch()
		return nil, err
	}
	next.bindEncryptionHold()
	return next, nil
}

// documentEntryContext 解析指定文档的阅读入口，当前文档保留显式选择
// 入参: ctx 取消上下文, index 文档索引
// 返回: string 包内路径, error 选择、读取或取消错误
func (r *Reader) documentEntryContext(ctx context.Context, index int) (string, error) {
	if index == r.documentIndex {
		return r.DocumentRootContext(ctx)
	}
	view := r.detachedCopy()
	defer view.releaseZipScratch()
	view.documentIndex, view.documentRoot = index, ""
	view.selectedVersion, view.versionInfo = nil, nil
	return view.DocumentRootContext(ctx)
}

// versionSignaturesContext 按OFD入口解析包级签名路径并在读取归属信息时响应取消
// 入参: ctx 取消上下文, location OFD入口中的签名路径
// 返回: string 签名路径，不属于该版本时为空
func (r *Reader) versionSignaturesContext(ctx context.Context, location string) string {
	if location == "" {
		return ""
	}
	name := resolveResourcePath("OFD.xml", "", location)
	if !validPackagePath(name) {
		return ""
	}
	if r.versionInfo == nil {
		return "/" + name
	}
	for _, file := range r.versionInfo.Files {
		if cleanPackagePath(file.Location) == name {
			return "/" + name
		}
	}
	own, ownMatches := r.versionOwnSignatureListContext(ctx, *r.versionInfo, path.Dir(name))
	if own == "" {
		if r.versionHasMatchedSignature(ctx, name) {
			return "/" + name
		}
		return ""
	}
	nameMatches := r.versionMatchedSignatureKeys(ctx, name)
	if len(nameMatches) == 0 {
		return "/" + own
	}
	for key := range ownMatches {
		if !nameMatches[key] {
			return "/" + own
		}
	}
	return "/" + name
}

// versionHasMatchedSignature 零反射惰性检测指定签名列表是否存在任意归属当前版本的签名，命中首条即早停
// 入参: ctx 取消上下文, listPath 规范化签名列表路径
// 返回: bool 是否存在归属当前版本的签名
func (r *Reader) versionHasMatchedSignature(ctx context.Context, listPath string) bool {
	if !r.hasPackageFile(listPath) {
		return false
	}
	data, err := r.readFileViewContext(ctx, listPath)
	if err != nil {
		return false
	}
	list, ok := decodeVersionSignaturesContext(ctx, data)
	if !ok {
		return false
	}
	scope, err := r.buildVersionSignatureScope(ctx, listPath, list)
	if err != nil {
		return false
	}
	for _, sigRef := range list.List {
		if r.versionSignatureMatches(ctx, scope, sigRef) {
			return true
		}
	}
	return false
}

// versionMatchedSignatureKeys 零反射收集指定签名列表中归属当前版本的签名条目键集合
// 入参: ctx 取消上下文, listPath 规范化签名列表路径
// 返回: map[[2]string]bool 归属当前版本的签名标识与路径键集合
func (r *Reader) versionMatchedSignatureKeys(ctx context.Context, listPath string) map[[2]string]bool {
	if !r.hasPackageFile(listPath) {
		return nil
	}
	data, err := r.readFileViewContext(ctx, listPath)
	if err != nil {
		return nil
	}
	list, ok := decodeVersionSignaturesContext(ctx, data)
	if !ok {
		return nil
	}
	scope, err := r.buildVersionSignatureScope(ctx, listPath, list)
	if err != nil {
		return nil
	}
	var keys map[[2]string]bool
	for _, sigRef := range list.List {
		if !r.versionSignatureMatches(ctx, scope, sigRef) {
			continue
		}
		if keys == nil {
			keys = make(map[[2]string]bool)
		}
		keys[[2]string{sigRef.ID, cleanPackagePath(signatureRefPath(listPath, sigRef.BaseLoc))}] = true
	}
	return keys
}

// probeRootElementContext 流式仅读取XML首个StartElement即刻关闭流，避免整文件解压与反序列化
// 入参: ctx 取消上下文, name 包内文件路径
// 返回: xml.Name 根元素名称与命名空间, bool 是否存在有效根元素, error 取消错误
func (r *Reader) probeRootElementContext(ctx context.Context, name string) (xml.Name, bool, error) {
	if err := ctx.Err(); err != nil {
		return xml.Name{}, false, err
	}
	clean := cleanPackagePath(name)
	if !validPackagePath(clean) {
		return xml.Name{}, false, nil
	}
	var src io.Reader
	var closer io.Closer
	if data, ok := r.files[clean]; ok {
		if name, fastOK, fastErr := probeRootElementFast(ctx, data[:min(len(data), 4096)]); fastErr != nil {
			return xml.Name{}, false, fastErr
		} else if fastOK {
			return name, true, nil
		}
		src = bytes.NewReader(data)
	} else {
		rc, err := r.openFile(clean)
		if err != nil {
			if ctx.Err() != nil {
				return xml.Name{}, false, ctx.Err()
			}
			return xml.Name{}, false, nil
		}
		var prefix [4096]byte
		n, rErr := io.ReadFull(imageInput{ReadCloser: rc, ctx: ctx}, prefix[:])
		if rErr != nil && rErr != io.EOF && rErr != io.ErrUnexpectedEOF {
			_ = rc.Close()
			if ctx.Err() != nil {
				return xml.Name{}, false, ctx.Err()
			}
			return xml.Name{}, false, nil
		}
		if name, fastOK, fastErr := probeRootElementFast(ctx, prefix[:n]); fastErr != nil {
			_ = rc.Close()
			return xml.Name{}, false, fastErr
		} else if fastOK {
			_ = rc.Close()
			return name, true, nil
		}
		src, closer = io.MultiReader(bytes.NewReader(prefix[:n]), imageInput{ReadCloser: rc, ctx: ctx}), rc
	}
	if closer != nil {
		defer closer.Close()
	}
	decoder := xml.NewDecoder(src)
	for {
		if err := ctx.Err(); err != nil {
			return xml.Name{}, false, err
		}
		tok, err := decoder.Token()
		if err != nil {
			if ctx.Err() != nil {
				return xml.Name{}, false, ctx.Err()
			}
			return xml.Name{}, false, nil
		}
		if se, ok := tok.(xml.StartElement); ok {
			return se.Name, true, nil
		}
	}
}

// versionOwnSignatureListContext 从当前版本文件清单中查找包含本版本有效签名的独立签名列表及其匹配键集合
// 入参: ctx 取消上下文, version 当前版本描述, preferredDir 优先匹配的目录路径
// 返回: string 命中的独立签名列表包内路径，未命中返回空字符串, map[[2]string]bool 命中的签名键集合
func (r *Reader) versionOwnSignatureListContext(ctx context.Context, version DocumentVersionInfo, preferredDir string) (string, map[[2]string]bool) {
	if ctx.Err() != nil || len(version.Files) == 0 {
		return "", nil
	}
	type candidate struct {
		path    string
		sameDir bool
		matches int
		keys    map[[2]string]bool
	}
	docRootLoc := cleanPackagePath(version.DocRoot)
	versionLoc := cleanPackagePath(version.Location)
	seen := make(map[string]bool, len(version.Files))
	var best candidate
	for _, file := range version.Files {
		if ctx.Err() != nil {
			return "", nil
		}
		loc := cleanPackagePath(file.Location)
		if !validPackagePath(loc) || seen[loc] || loc == "OFD.xml" || loc == docRootLoc || loc == versionLoc || !strings.EqualFold(path.Ext(loc), ".xml") {
			continue
		}
		seen[loc] = true
		rootName, ok, probeErr := r.probeRootElementContext(ctx, loc)
		if probeErr != nil || !ok || rootName.Local != "Signatures" || classifyOFDNamespace(rootName.Space) == ofdXMLUnknown {
			continue
		}
		raw, err := r.readFileViewContext(ctx, loc)
		if err != nil {
			continue
		}
		list, ok := decodeVersionSignaturesContext(ctx, raw)
		if !ok {
			continue
		}
		scope, err := r.buildVersionSignatureScope(ctx, loc, list)
		if err != nil {
			continue
		}
		var keys map[[2]string]bool
		for _, sigRef := range list.List {
			sigPath := cleanPackagePath(signatureRefPath(loc, sigRef.BaseLoc))
			if !validPackagePath(sigPath) || !r.hasPackageFile(sigPath) {
				continue
			}
			if r.versionSignatureMatches(ctx, scope, sigRef) {
				if keys == nil {
					keys = make(map[[2]string]bool)
				}
				keys[[2]string{sigRef.ID, sigPath}] = true
			}
		}
		if len(keys) == 0 {
			continue
		}
		cand := candidate{
			path:    loc,
			sameDir: preferredDir != "" && path.Dir(loc) == preferredDir,
			matches: len(keys),
			keys:    keys,
		}
		if best.path == "" ||
			cand.sameDir != best.sameDir && cand.sameDir ||
			cand.sameDir == best.sameDir && (cand.matches > best.matches || cand.matches == best.matches && cand.path < best.path) {
			best = cand
		}
	}
	return best.path, best.keys
}

// buildVersionSignatureScope 构建当前版本的签章归属判定上下文
// 入参: ctx 取消上下文, listPath 规范化签名列表路径, list 签名列表
// 返回: *versionSignatureScope 归属上下文, error 读取或取消错误
func (r *Reader) buildVersionSignatureScope(ctx context.Context, listPath string, list Signatures) (*versionSignatureScope, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanList := r.resolvePackagePath(listPath)
	versionLoc := r.resolvePackagePath(r.versionInfo.Location)
	versionDocRoot := r.resolvePackagePath(r.versionInfo.DocRoot)
	files, memPages, _ := r.currentOverlayMaps()
	canCache := len(files) == 0 && len(memPages) == 0 && r.versionScopeCache != nil && r.versionScopeCache.ignoreCase == r.compatibility.ignorePathCase()
	var cacheKey versionScopeCacheKey
	if canCache {
		cacheKey = versionScopeCacheKey{
			docIndex:   r.documentIndex,
			versionID:  r.versionInfo.ID,
			versionLoc: versionLoc,
			listPath:   cleanList,
			sigCount:   len(list.List),
			sigLocs:    versionScopeSigLocsKey(list.List),
		}
		if cached, ok := r.versionScopeCache.lookupScope(cacheKey); ok {
			return cached, nil
		}
	}
	scope := &versionSignatureScope{
		listPath:          cleanList,
		versionLoc:        versionLoc,
		versionDocRoot:    versionDocRoot,
		versionFiles:      make(map[string]bool, len(r.versionInfo.Files)+2),
		otherVersionRoots: make(map[string]bool),
		otherVersionFiles: make(map[string]bool),
		explicitSigs:      make(map[string]bool),
	}
	if validPackagePath(versionLoc) {
		scope.versionFiles[versionLoc] = true
	}
	if validPackagePath(versionDocRoot) {
		scope.versionFiles[versionDocRoot] = true
	}
	for _, file := range r.versionInfo.Files {
		clean := r.resolvePackagePath(file.Location)
		if !validPackagePath(clean) {
			continue
		}
		scope.versionFiles[clean] = true
		if clean == cleanList {
			scope.listInVersion = true
		}
	}
	for _, sigRef := range list.List {
		sigPath := r.resolvePackagePath(signatureRefPath(cleanList, sigRef.BaseLoc))
		if validPackagePath(sigPath) && scope.versionFiles[sigPath] {
			scope.hasExplicitSig = true
			scope.explicitSigs[sigPath] = true
		}
	}
	if !scope.listInVersion && validPackagePath(versionLoc) && len(scope.explicitSigs) != 0 {
		for sigPath := range scope.explicitSigs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			data, err := r.readFileViewContext(ctx, sigPath)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				continue
			}
			sigFile, err := parseSignatureFile(data)
			if err != nil {
				continue
			}
			for _, ref := range sigFile.SignedInfo.References.Reference {
				if r.resolvePackagePath(signatureRefPath(sigPath, ref.FileRef)) == versionLoc {
					if scope.lockingExplicitSigs == nil {
						scope.lockingExplicitSigs = make(map[string]bool)
					}
					scope.lockingExplicitSigs[sigPath] = true
					break
				}
			}
		}
	}
	pagesReady := !validPackagePath(versionDocRoot)
	if canCache && validPackagePath(versionDocRoot) {
		if cachedPages, ok := r.versionScopeCache.lookupPages(versionDocRoot); ok {
			scope.versionPages = cachedPages
			pagesReady = true
		}
	}
	if scope.versionPages == nil {
		pagesParsed := false
		if r.doc != nil && r.resolvePackagePath(r.documentRoot) == versionDocRoot {
			pages := make(map[string]bool, len(r.doc.Pages.Page))
			for _, page := range r.doc.Pages.Page {
				if id := editorResourceID(page.ID); id != "" {
					pages[id] = true
				}
			}
			scope.versionPages = pages
			pagesParsed = true
		} else if validPackagePath(versionDocRoot) {
			data, release, err := r.readFileViewPooledContext(ctx, versionDocRoot)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
			} else {
				var parsedPages []Page
				fastDoc, _, fastOK, fastErr := decodeDocumentFastCore(ctx, data, false)
				if fastErr != nil {
					release()
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
				} else if fastOK {
					release()
					parsedPages = fastDoc.Pages.Page
					pagesParsed = true
				} else {
					var doc documentPageList
					uErr := xml.Unmarshal(data, &doc)
					release()
					if uErr == nil {
						parsedPages = doc.Pages.Page
						pagesParsed = true
					}
				}
				if pagesParsed {
					pages := make(map[string]bool, len(parsedPages))
					for _, page := range parsedPages {
						if id := editorResourceID(page.ID); id != "" {
							pages[id] = true
						}
					}
					scope.versionPages = pages
				}
			}
		}
		if scope.versionPages == nil {
			scope.versionPages = make(map[string]bool)
		}
		pagesReady = pagesParsed
		if canCache && pagesParsed && ctx.Err() == nil && validPackagePath(versionDocRoot) {
			r.versionScopeCache.storePages(versionDocRoot, scope.versionPages)
		}
	}
	versions, err := r.DocumentVersionsContext(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	} else {
		for _, v := range versions {
			if v.ID == r.versionInfo.ID {
				continue
			}
			if loc := cleanPackagePath(v.Location); validPackagePath(loc) && loc != versionLoc {
				scope.otherVersionRoots[loc] = true
			}
			if dr := cleanPackagePath(v.DocRoot); validPackagePath(dr) && dr != versionDocRoot {
				scope.otherVersionRoots[dr] = true
			}
			for _, file := range v.Files {
				if clean := cleanPackagePath(file.Location); validPackagePath(clean) {
					scope.otherVersionFiles[clean] = true
				}
			}
		}
	}
	if r.ofd != nil && r.documentIndex >= 0 && r.documentIndex < len(r.ofd.DocBody) {
		if mainDoc := r.ofd.DocBody[r.documentIndex].DocRoot; mainDoc != "" {
			if dr := cleanPackagePath(resolveResourcePath("OFD.xml", "", mainDoc)); validPackagePath(dr) {
				if dr != versionDocRoot {
					scope.otherVersionRoots[dr] = true
				} else {
					scope.sharesMainRoot = true
				}
			}
		}
		for docIdx, otherBody := range r.ofd.DocBody {
			if docIdx == r.documentIndex {
				continue
			}
			if otherBody.DocRoot != "" {
				if dr := cleanPackagePath(resolveResourcePath("OFD.xml", "", otherBody.DocRoot)); validPackagePath(dr) && dr != versionDocRoot {
					scope.otherVersionRoots[dr] = true
				}
			}
			if otherBody.versioned {
				otherVersions, verErr := r.documentVersionsForIndex(ctx, docIdx)
				if verErr != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					continue
				}
				for _, ov := range otherVersions {
					if loc := cleanPackagePath(ov.Location); validPackagePath(loc) && loc != versionLoc {
						scope.otherVersionRoots[loc] = true
					}
					if dr := cleanPackagePath(ov.DocRoot); validPackagePath(dr) && dr != versionDocRoot {
						scope.otherVersionRoots[dr] = true
					}
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if canCache && pagesReady {
		r.versionScopeCache.storeScope(cacheKey, scope)
	}
	return scope, nil
}

// versionSignatureMatches 判断单条签名是否归属当前选中版本
// 入参: ctx 取消上下文, scope 归属判定上下文, sigRef 签名条目
// 返回: bool 是否归属当前版本
func (r *Reader) versionSignatureMatches(ctx context.Context, scope *versionSignatureScope, sigRef Signature) bool {
	if scope == nil {
		return true
	}
	sigPath := cleanPackagePath(signatureRefPath(scope.listPath, sigRef.BaseLoc))
	if !validPackagePath(sigPath) {
		return false
	}
	if scope.versionFiles[sigPath] {
		return true
	}
	inOtherVersion := scope.otherVersionFiles[sigPath]
	data, err := r.readFileViewContext(ctx, sigPath)
	if err != nil {
		return !inOtherVersion && scope.listInVersion && !scope.hasExplicitSig
	}
	sigFile, err := parseSignatureFile(data)
	if err != nil {
		return !inOtherVersion && scope.listInVersion && !scope.hasExplicitSig
	}
	ownValue := ""
	if sigFile.SignedValue != "" {
		if p := cleanPackagePath(signatureRefPath(sigPath, sigFile.SignedValue)); validPackagePath(p) {
			ownValue = p
		}
	}
	ownSeal := ""
	if sigFile.SignedInfo.Seal.BaseLoc != "" {
		if p := cleanPackagePath(signatureRefPath(sigPath, sigFile.SignedInfo.Seal.BaseLoc)); validPackagePath(p) {
			ownSeal = p
		}
	}
	hitsVersionLoc := false
	hitsDocRoot := false
	hitsOtherRoot := false
	hitsVersionFile := false
	hitsExplicitSig := false
	hitsLockingExplicitSig := false
	nonSharedRefs := 0
	for _, ref := range sigFile.SignedInfo.References.Reference {
		refPath := cleanPackagePath(signatureRefPath(sigPath, ref.FileRef))
		if !validPackagePath(refPath) || refPath == "OFD.xml" || refPath == scope.listPath || refPath == sigPath || refPath == ownValue || refPath == ownSeal {
			continue
		}
		nonSharedRefs++
		if refPath == scope.versionLoc {
			hitsVersionLoc = true
		}
		if refPath == scope.versionDocRoot {
			hitsDocRoot = true
		}
		if scope.otherVersionRoots[refPath] {
			hitsOtherRoot = true
		}
		if scope.versionFiles[refPath] {
			hitsVersionFile = true
		}
		if scope.explicitSigs[refPath] {
			hitsExplicitSig = true
		}
		if scope.lockingExplicitSigs[refPath] {
			hitsLockingExplicitSig = true
		}
	}
	if hitsOtherRoot {
		return false
	}
	if inOtherVersion {
		return hitsVersionLoc
	}
	if hitsVersionLoc && (scope.listInVersion || hitsExplicitSig && (!scope.sharesMainRoot || hitsLockingExplicitSig)) {
		return true
	}
	if scope.sharesMainRoot && (!scope.listInVersion || scope.hasExplicitSig) {
		return false
	}
	if hitsDocRoot {
		return true
	}
	if scope.listInVersion && !scope.hasExplicitSig {
		return true
	}
	if hitsVersionFile {
		return true
	}
	if nonSharedRefs == 0 {
		for _, stamp := range sigFile.SignedInfo.StampAnnot {
			if scope.versionPages[editorResourceID(stamp.PageRef)] {
				return true
			}
		}
	}
	return false
}

// extractedVersionRoot 重建版本副本入口，保留元数据及命名空间，移除其他文档、版本列表与悬空签名
// 入参: ctx 取消上下文, version 版本描述, files 版本包含的文件
// 返回: []byte 主入口XML, error 读取、结构或取消错误
func (r *Reader) extractedVersionRoot(ctx context.Context, version DocumentVersionInfo, files map[string]bool) ([]byte, error) {
	root, _, err := r.extractedVersionRootWithOverrides(ctx, version, files)
	return root, err
}

// extractedVersionRootWithOverrides 重建版本副本入口并返回清理悬空条目后的覆盖签名列表
// 入参: ctx 取消上下文, version 版本描述, files 版本包含的文件
// 返回: []byte 主入口XML, map[string][]byte 覆盖文件, error 读取、结构或取消错误
func (r *Reader) extractedVersionRootWithOverrides(ctx context.Context, version DocumentVersionInfo, files map[string]bool) ([]byte, map[string][]byte, error) {
	data, err := r.readFileViewContext(ctx, "OFD.xml")
	if err != nil {
		return nil, nil, err
	}
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return nil, nil, err
	}
	body := root.childAt("DocBody", r.documentIndex)
	if body == nil {
		return nil, nil, fmt.Errorf("document entry not found: %d", r.documentIndex)
	}
	var patches []editorXMLPatch
	for _, child := range root.children {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if child.matchesOFD("DocBody") && child != body {
			patches = append(patches, editorXMLPatch{start: child.start, end: child.end})
		}
	}
	entry := body.child("DocRoot")
	if entry != nil {
		patches = append(patches, editorXMLContent(data, entry, editorFontXMLText(version.DocRoot)))
	}
	if versions := body.child("Versions"); versions != nil {
		var replacement []byte
		if entry == nil {
			replacement = body.textXML("DocRoot", version.DocRoot)
		}
		patches = append(patches, editorXMLPatch{versions.start, versions.end, replacement})
	} else if entry == nil {
		return nil, nil, fmt.Errorf("document entry not found: %d", r.documentIndex)
	}
	selectedSigList := ""
	var selectedRaw []byte
	selectedDangling := 0
	sigNode := body.child("Signatures")
	if sigNode != nil {
		name := cleanPackagePath(resolveResourcePath("OFD.xml", "", editorImportText(data, sigNode)))
		matchRefs, danglingRefs, raw, isList, err := r.inspectExtractedSignatureList(ctx, name, files)
		if err != nil {
			return nil, nil, err
		}
		if isList && matchRefs > 0 {
			selectedSigList, selectedRaw, selectedDangling = name, raw, danglingRefs
			patches = append(patches, editorXMLContent(data, sigNode, editorFontXMLText("/"+name)))
		} else {
			if isList && matchRefs == 0 {
				delete(files, name)
			}
			preferredDir := ""
			if validPackagePath(name) {
				preferredDir = path.Dir(name)
			}
			fallback, err := r.extractedVersionSignaturesPath(ctx, version, files, preferredDir)
			if err != nil {
				return nil, nil, err
			}
			if fallback != "" {
				matchRefs, danglingRefs, raw, isList, err = r.inspectExtractedSignatureList(ctx, fallback, files)
				if err != nil {
					return nil, nil, err
				}
				if isList && matchRefs > 0 {
					selectedSigList, selectedRaw, selectedDangling = fallback, raw, danglingRefs
				}
				patches = append(patches, editorXMLContent(data, sigNode, editorFontXMLText("/"+fallback)))
			} else {
				patches = append(patches, editorXMLPatch{start: sigNode.start, end: sigNode.end})
			}
		}
	} else if len(version.Files) != 0 {
		fallback, err := r.extractedVersionSignaturesPath(ctx, version, files, "")
		if err != nil {
			return nil, nil, err
		}
		if fallback != "" {
			matchRefs, danglingRefs, raw, isList, err := r.inspectExtractedSignatureList(ctx, fallback, files)
			if err != nil {
				return nil, nil, err
			}
			if isList && matchRefs > 0 {
				selectedSigList, selectedRaw, selectedDangling = fallback, raw, danglingRefs
			}
			patches = append(patches, editorXMLPatch{start: body.close, end: body.close, data: body.textXML("Signatures", "/"+fallback)})
		}
	}
	for _, file := range version.Files {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		loc := cleanPackagePath(file.Location)
		if loc == selectedSigList || !files[loc] {
			continue
		}
		matchRefs, danglingRefs, _, isList, err := r.inspectExtractedSignatureList(ctx, loc, files)
		if err != nil {
			return nil, nil, err
		}
		if isList && matchRefs == 0 && danglingRefs > 0 {
			delete(files, loc)
		}
	}
	var overrides map[string][]byte
	if selectedSigList != "" && selectedDangling > 0 {
		pruned, err := pruneExtractedSignatureList(ctx, selectedSigList, selectedRaw, files)
		if err != nil {
			return nil, nil, err
		}
		overrides = map[string][]byte{selectedSigList: pruned}
	}
	if info := body.child("DocInfo"); info != nil {
		if cover := info.child("Cover"); cover != nil {
			name := cleanPackagePath(resolveResourcePath("OFD.xml", "", editorImportText(data, cover)))
			if validPackagePath(name) && files[name] {
				patches = append(patches, editorXMLContent(data, cover, editorFontXMLText("/"+name)))
			} else {
				patches = append(patches, editorXMLPatch{start: cover.start, end: cover.end})
			}
		}
	}
	data = editorPatchXML(data, patches)
	if version.Version != "" {
		root, err = parseEditorXMLContext(ctx, data)
		if err != nil {
			return nil, nil, err
		}
		data, err = editorXMLAttribute(data, root, "Version", version.Version)
	}
	if err == nil {
		err = ctx.Err()
	}
	return data, overrides, err
}

// inspectExtractedSignatureList 检查提取文件集中的候选签名列表，统计有效与悬空签名条目
// 入参: ctx 取消上下文, loc 候选签名列表包内路径, files 提取版本包含的文件集合
// 返回: int 有效签名数, int 悬空签名数, []byte 原文, bool 是否标准签名列表, error 取消错误
func (r *Reader) inspectExtractedSignatureList(ctx context.Context, loc string, files map[string]bool) (int, int, []byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, nil, false, err
	}
	if !validPackagePath(loc) || !files[loc] || loc == "OFD.xml" || !strings.EqualFold(path.Ext(loc), ".xml") {
		return 0, 0, nil, false, nil
	}
	raw, err := r.readFileViewContext(ctx, loc)
	if err != nil {
		if ctx.Err() != nil {
			return 0, 0, nil, false, ctx.Err()
		}
		return 0, 0, nil, false, nil
	}
	var sigList struct {
		XMLName xml.Name `xml:"Signatures"`
		Signatures
	}
	if err := xml.Unmarshal(raw, &sigList); err != nil || sigList.XMLName.Local != "Signatures" || classifyOFDNamespace(sigList.XMLName.Space) == ofdXMLUnknown {
		return 0, 0, nil, false, nil
	}
	matchRefs, danglingRefs := 0, 0
	for _, sigRef := range sigList.List {
		sigPath := cleanPackagePath(signatureRefPath(loc, sigRef.BaseLoc))
		if validPackagePath(sigPath) && files[sigPath] {
			matchRefs++
		} else {
			danglingRefs++
		}
	}
	return matchRefs, danglingRefs, raw, true, ctx.Err()
}

// extractedVersionSignaturesPath 从版本文件清单中查找合法且引用本版本签名的签名列表路径
// 入参: ctx 取消上下文, version 版本描述, files 版本包含的文件, preferredDir 优先匹配的目录路径
// 返回: string 命中的签名列表包内路径, error 取消错误
func (r *Reader) extractedVersionSignaturesPath(ctx context.Context, version DocumentVersionInfo, files map[string]bool, preferredDir string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(version.Files) == 0 {
		return "", nil
	}
	type signaturesCandidate struct {
		path      string
		sameDir   bool
		matchRefs int
	}
	seen := make(map[string]bool, len(version.Files))
	var best signaturesCandidate
	for _, file := range version.Files {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		loc := cleanPackagePath(file.Location)
		if !validPackagePath(loc) || seen[loc] || !files[loc] || loc == "OFD.xml" || !strings.EqualFold(path.Ext(loc), ".xml") {
			continue
		}
		seen[loc] = true
		matchRefs, _, _, isList, err := r.inspectExtractedSignatureList(ctx, loc, files)
		if err != nil {
			return "", err
		}
		if !isList || matchRefs == 0 {
			continue
		}
		cand := signaturesCandidate{
			path:      loc,
			sameDir:   preferredDir != "" && path.Dir(loc) == preferredDir,
			matchRefs: matchRefs,
		}
		if best.path == "" ||
			cand.sameDir != best.sameDir && cand.sameDir ||
			cand.sameDir == best.sameDir && (cand.matchRefs > best.matchRefs || cand.matchRefs == best.matchRefs && cand.path < best.path) {
			best = cand
		}
	}
	return best.path, ctx.Err()
}

// versionFileDependencies 流式汇总版本入口的标准文件引用，不保留页面节点或读取二进制资源
// 入参: ctx 取消上下文, entry 文档入口, parts 待修改条目, generated 本次自产页面及引用
// 返回: map[string]bool 引用路径, error 读取、结构或取消错误
func (r *Reader) versionFileDependencies(ctx context.Context, entry string, parts map[string][]byte, generated map[string]editorGeneratedReferences) (map[string]bool, error) {
	used, _, err := r.versionDependencies(ctx, entry, parts, generated)
	return used, err
}

// versionDependencies 从指定入口汇总文件依赖和结构文件，不混入其他版本或读取二进制资源
// 入参: ctx 取消上下文, entry 文档入口, parts 待修改条目, generated 本次自产页面及引用
// 返回: map[string]bool 全部依赖, map[string]bool 结构文件, error 读取、结构或取消错误
func (r *Reader) versionDependencies(ctx context.Context, entry string, parts map[string][]byte, generated map[string]editorGeneratedReferences) (map[string]bool, map[string]bool, error) {
	view := r.detachedCopy()
	defer view.releaseZipScratch()
	var normParts map[string][]byte
	if len(parts) != 0 {
		view.files = maps.Clone(r.files)
		if view.files == nil {
			view.files = make(map[string][]byte, len(parts))
		}
		normParts = make(map[string][]byte, len(parts))
		for name, data := range parts {
			actual := r.resolvePackagePath(name)
			view.files[actual] = data
			normParts[actual] = data
		}
	}
	normGen := generated
	if len(generated) != 0 {
		normGen = make(map[string]editorGeneratedReferences, len(generated))
		for name, known := range generated {
			normGen[r.resolvePackagePath(name)] = known
		}
	}
	entry = view.resolvePackagePath(entry)
	used := map[string]bool{entry: true}
	queued := map[string]bool{entry: true}
	queue := []string{entry}
	add := func(name string, kind int) {
		name = view.resolvePackagePath(name)
		used[name] = true
		if kind == packageReferenceXML && !queued[name] {
			queued[name] = true
			queue = append(queue, name)
		}
	}
	for len(queue) != 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		name := queue[0]
		queue = queue[1:]
		if data, ok := normParts[name]; ok && normGen[name].stagedLeaf(data) {
			continue
		}
		if err := view.documentFileReferences(ctx, name, false, add); err != nil {
			return nil, nil, err
		}
	}
	return used, queued, ctx.Err()
}

// versionEditGraph 流式建立标准文件依赖图，不保留完整XML节点树或解压后的原包文件
// 入参: ctx 取消上下文, entry 文档入口, parts 待修改条目, generated 本次自产页面及引用
// 返回: *versionEditGraph 依赖图, error 读取、结构或取消错误
func (r *Reader) versionEditGraph(ctx context.Context, entry string, parts map[string][]byte, generated map[string]editorGeneratedReferences) (*versionEditGraph, error) {
	view := r.detachedCopy()
	defer view.releaseZipScratch()
	var normParts map[string][]byte
	if len(parts) != 0 {
		view.files = maps.Clone(r.files)
		if view.files == nil {
			view.files = make(map[string][]byte, len(parts))
		}
		normParts = make(map[string][]byte, len(parts))
		for name, data := range parts {
			actual := r.resolvePackagePath(name)
			view.files[actual] = data
			normParts[actual] = data
		}
	}
	normGen := generated
	if len(generated) != 0 {
		normGen = make(map[string]editorGeneratedReferences, len(generated))
		for name, known := range generated {
			normGen[r.resolvePackagePath(name)] = known
		}
	}
	entry = view.resolvePackagePath(entry)
	graph := &versionEditGraph{files: make(map[string]*versionEditFile), used: make(map[string]bool)}
	queue := []string{entry}
	queued := map[string]bool{entry: true}
	for len(queue) != 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := queue[0]
		queue = queue[1:]
		data, ok := normParts[name]
		if ok && normGen[name].stagedLeaf(data) {
			graph.files[name], graph.used[name] = &versionEditFile{}, true
			continue
		}
		file := &versionEditFile{reader: view, name: name, data: view.files[name]}
		graph.files[name], graph.used[name] = file, true
		add := func(target string, kind int) {
			target = view.resolvePackagePath(target)
			graph.used[target] = true
			if kind == packageReferenceXML && !queued[target] {
				queued[target] = true
				queue = append(queue, target)
			}
		}
		record := func(node *editorXML, attribute, target string) {
			file.links = append(file.links, versionEditLink{node: node, attribute: attribute, target: view.resolvePackagePath(target)})
		}
		if err := view.scanDocumentFileReferences(ctx, name, false, add, record, nil); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return graph, nil
}

// versionSharedFiles 汇总其他版本、主入口及其他文档依赖，保护共享条目不被覆盖
// 入参: ctx 取消上下文
// 返回: map[string]bool 受保护路径, error 读取或结构错误
func (r *Reader) versionSharedFiles(ctx context.Context) (map[string]bool, error) {
	shared, err := r.versionPreservedFiles(ctx)
	if err != nil {
		return nil, err
	}
	var indexes []int
	for index := range r.DocumentCount() {
		if index != r.documentIndex {
			indexes = append(indexes, index)
		}
	}
	files, err := r.documentFiles(ctx, indexes...)
	if err != nil {
		return nil, err
	}
	maps.Copy(shared, files)
	return shared, nil
}

// currentVersioned 判断当前文档是否声明版本列表
// 返回: bool 是否版本化文档
func (r *Reader) currentVersioned() bool {
	return r != nil && r.ofd != nil && r.documentIndex >= 0 && r.documentIndex < len(r.ofd.DocBody) && r.ofd.DocBody[r.documentIndex].versioned
}

// packageVersioned 判断包内是否存在声明版本列表的文档
// 返回: bool 整包是否包含版本化文档
func (r *Reader) packageVersioned() bool {
	if r == nil || r.ofd == nil {
		return false
	}
	for _, body := range r.ofd.DocBody {
		if body.versioned {
			return true
		}
	}
	return false
}

// documentNonCurrentVersionFiles 收集指定版本化文档全部非当前版本及原始主入口依赖，其他文档纳入全部版本
// 入参: ctx 取消上下文, index 文档索引
// 返回: map[string]bool 受保护文件路径, error 读取、结构或取消错误
func (r *Reader) documentNonCurrentVersionFiles(ctx context.Context, index int) (map[string]bool, error) {
	return r.documentInactiveVersionFiles(ctx, index, true)
}

// documentInactiveVersionFiles 汇总指定版本化文档的非活动版本与原始入口依赖
// 入参: ctx 取消上下文, index 文档索引, preserveAllOtherDoc 查询非当前文档时是否保护其全部版本
// 返回: map[string]bool 受保护文件路径, error 读取、结构或取消错误
func (r *Reader) documentInactiveVersionFiles(ctx context.Context, index int, preserveAllOtherDoc bool) (map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil || r.ofd == nil || index < 0 || index >= len(r.ofd.DocBody) || !r.ofd.DocBody[index].versioned {
		return nil, nil
	}
	otherDoc := index != r.documentIndex
	view := r.detachedCopy()
	defer view.releaseZipScratch()
	if otherDoc {
		view.documentIndex, view.documentRoot = index, ""
		view.selectedVersion, view.versionInfo = nil, nil
	}
	if _, err := view.DocumentRootContext(ctx); err != nil {
		return nil, err
	}
	versions, err := view.DocumentVersionsContext(ctx)
	if err != nil {
		return nil, err
	}
	shared := make(map[string]bool)
	for _, version := range versions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if (!otherDoc || !preserveAllOtherDoc) && view.versionInfo != nil && version.ID == view.versionInfo.ID {
			continue
		}
		shared[view.resolvePackagePath(version.Location)] = true
		for _, file := range version.Files {
			shared[view.resolvePackagePath(file.Location)] = true
		}
		if version.DocRoot != "" && view.hasPackageFile(version.DocRoot) {
			deps, depErr := view.versionFileDependencies(ctx, version.DocRoot, nil, nil)
			if depErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
			} else {
				maps.Copy(shared, deps)
			}
		}
	}
	if (otherDoc && preserveAllOtherDoc || view.versionInfo != nil) && view.ofd.DocBody[index].DocRoot != "" {
		entry, err := versionFileLocation("OFD.xml", view.ofd.DocBody[index].DocRoot)
		if err != nil {
			return nil, err
		}
		files, err := view.versionFileDependencies(ctx, entry, nil, nil)
		if err != nil {
			return nil, err
		}
		maps.Copy(shared, files)
	}
	return shared, ctx.Err()
}

// versionPreservedFiles 汇总当前文档封面、签章及全包所有版本化文档的非当前版本与原始入口依赖
// 入参: ctx 取消上下文
// 返回: map[string]bool 需要保留的文件, error 读取或取消错误
func (r *Reader) versionPreservedFiles(ctx context.Context) (map[string]bool, error) {
	return r.versionPreservedFilesMode(ctx, true)
}

// packageVersionPreservedFiles 汇总全包各文档非活动历史版本与原始入口依赖，供全包字体处理裁剪各文档活动版本独占字体
// 入参: ctx 取消上下文
// 返回: map[string]bool 需要保留的文件, error 读取或取消错误
func (r *Reader) packageVersionPreservedFiles(ctx context.Context) (map[string]bool, error) {
	return r.versionPreservedFilesMode(ctx, false)
}

// versionPreservedFilesMode 按多文档保护模式汇总封面、签章与历史版本依赖
// 入参: ctx 取消上下文, preserveAllOtherDoc 是否将非当前文档的活动版本一并保护
// 返回: map[string]bool 需要保留的文件, error 读取或取消错误
func (r *Reader) versionPreservedFilesMode(ctx context.Context, preserveAllOtherDoc bool) (map[string]bool, error) {
	shared := make(map[string]bool)
	if r.documentRoot == "" && r.currentVersioned() {
		if _, err := r.DocumentRootContext(ctx); err != nil {
			return nil, err
		}
	}
	data, err := r.readFileViewContext(ctx, "OFD.xml")
	if err != nil {
		return nil, err
	}
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return nil, err
	}
	body := root.childAt("DocBody", r.documentIndex)
	if info := body.child("DocInfo"); info != nil {
		if cover := info.child("Cover"); cover != nil {
			name, err := versionFileLocation("OFD.xml", editorImportText(data, cover))
			if err != nil {
				return nil, err
			}
			shared[r.resolvePackagePath(name)] = true
		}
	}
	if r.versionInfo != nil {
		if sigNode := body.child("Signatures"); sigNode != nil {
			sigList, err := versionFileLocation("OFD.xml", editorImportText(data, sigNode))
			if err == nil && sigList != "" {
				sigList = r.resolvePackagePath(sigList)
				listData, readErr := r.readFileViewContext(ctx, sigList)
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				var list Signatures
				if readErr == nil && xml.Unmarshal(listData, &list) == nil {
					_, otherEntries, filterErr := r.filterViewSignatures(ctx, sigList, list)
					if filterErr != nil {
						return nil, filterErr
					}
					for _, item := range otherEntries {
						if err := ctx.Err(); err != nil {
							return nil, err
						}
						sigPath := r.resolvePackagePath(resolveResourcePath(sigList, "", item.BaseLoc))
						if !validPackagePath(sigPath) {
							continue
						}
						shared[sigPath] = true
						owned, protected, sigErr := r.signatureRemovalFiles(ctx, sigPath)
						if err := ctx.Err(); err != nil {
							return nil, err
						}
						if sigErr == nil {
							for name := range owned {
								shared[r.resolvePackagePath(name)] = true
							}
							for name := range protected {
								shared[r.resolvePackagePath(name)] = true
							}
							delete(shared, "")
							delete(shared, ".")
						}
					}
				}
				if !shared[sigList] {
					listShared, shareErr := r.currentSignatureListShared(ctx, sigList)
					if shareErr != nil {
						return nil, shareErr
					}
					if listShared {
						shared[sigList] = true
					}
				}
			}
		}
	}
	for index := range r.DocumentCount() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !r.ofd.DocBody[index].versioned {
			continue
		}
		files, err := r.documentInactiveVersionFiles(ctx, index, preserveAllOtherDoc)
		if err != nil {
			return nil, err
		}
		maps.Copy(shared, files)
	}
	return shared, nil
}

// versionResourceFiles 分别记录当前入口依赖与完整扫描范围，其他文档和版本清单用于保护共享引用
// 入参: ctx 取消上下文, parts 待写入条目, generated 本次自产页面及引用
// 返回: map[string]bool 当前入口依赖, map[string]bool 扫描范围，非版本文档均为nil, error 读取或结构错误
func (r *Reader) versionResourceFiles(ctx context.Context, parts map[string][]byte, generated map[string]editorGeneratedReferences) (map[string]bool, map[string]bool, error) {
	if !r.currentVersioned() {
		return nil, nil, nil
	}
	entry, err := r.DocumentRootContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	files, err := r.versionFileDependencies(ctx, entry, parts, generated)
	if err != nil {
		return nil, nil, err
	}
	selected := maps.Clone(files)
	if r.versionInfo != nil {
		for _, file := range r.versionInfo.Files {
			files[r.resolvePackagePath(file.Location)] = true
		}
	}
	var indexes []int
	for index := range r.DocumentCount() {
		if index != r.documentIndex {
			indexes = append(indexes, index)
		}
	}
	other, err := r.documentFiles(ctx, indexes...)
	if err != nil {
		return nil, nil, err
	}
	maps.Copy(files, other)
	return selected, files, nil
}

// versionChanges 隔离当前文档或版本修改涉及的共享文件，同步版本清单，不修改输入包或修改集
// 入参: ctx 取消上下文, changes 待写入条目
// 返回: map[string][]byte 隔离后的修改集, error 读取、引用或结构错误
func (r *Reader) versionChanges(ctx context.Context, changes map[string][]byte) (map[string][]byte, error) {
	return r.versionOutputChanges(ctx, changes, nil, nil)
}

// versionFileUnchanged 分块比较原文件与待写入内容，读取失败时保留替换内容
// 入参: ctx 取消上下文, name 包内路径, data 待写入内容, buffer 复用缓冲区，比较ZIP条目时按需分配
// 返回: bool 内容相同, error 取消错误
func (r *Reader) versionFileUnchanged(ctx context.Context, name string, data []byte, buffer *[]byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	name = r.resolvePackagePath(name)
	if original, ok := r.files[name]; ok {
		if len(original) != len(data) {
			return false, nil
		}
		for offset := 0; offset < len(data); {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			end := offset + min(32*1024, len(data)-offset)
			if !bytes.Equal(original[offset:end], data[offset:end]) {
				return false, nil
			}
			offset = end
		}
		return true, ctx.Err()
	}
	var input io.ReadCloser
	if size, ok := r.archiveUncompressedSize(name); ok {
		if size != uint64(len(data)) {
			return false, nil
		}
		var err error
		input, err = r.openFile(name)
		if err != nil {
			return false, nil
		}
	} else if src := r.encryptedSource(); src != nil && src.has(name) {
		var err error
		input, err = src.open(name)
		if err != nil {
			return false, nil
		}
	} else {
		return false, nil
	}
	defer input.Close()
	if len(*buffer) == 0 {
		*buffer = make([]byte, 32*1024)
	}
	reader := imageInput{ReadCloser: input, ctx: ctx}
	for len(data) != 0 {
		block := (*buffer)[:min(len(*buffer), len(data))]
		if _, err := io.ReadFull(&reader, block); err != nil {
			return false, ctx.Err()
		}
		if !bytes.Equal(block, data[:len(block)]) {
			return false, nil
		}
		data = data[len(block):]
	}
	n, err := reader.Read((*buffer)[:1])
	return n == 0 && err == io.EOF, ctx.Err()
}

// versionOutputChanges 隔离文档或版本改动并同步删除清单，失败时不修改调用方清单
// 入参: ctx 取消上下文, changes 待写入条目, removed 待删除条目，返回前移除受保护路径, generated 本次自产页面及引用，随隔离路径更新
// 返回: map[string][]byte 隔离后的修改集, error 读取、引用或结构错误
func (r *Reader) versionOutputChanges(ctx context.Context, changes map[string][]byte, removed map[string]bool, generated map[string]editorGeneratedReferences) (map[string][]byte, error) {
	return r.versionOutputChangesWithRemaps(ctx, changes, removed, generated, nil)
}

// versionOutputChangesWithRemaps 隔离文档或版本改动，合并外部路径替换映射并同步版本清单
// 入参: ctx 取消上下文, changes 待写入条目, removed 待删除条目, generated 本次自产页面及引用, remaps 外部已产出的路径替换映射
// 返回: map[string][]byte 隔离后的修改集, error 读取、引用或结构错误
func (r *Reader) versionOutputChangesWithRemaps(ctx context.Context, changes map[string][]byte, removed map[string]bool, generated map[string]editorGeneratedReferences, remaps map[string]string) (map[string][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entry, err := r.DocumentRootContext(ctx)
	if err != nil {
		return nil, err
	}
	if r.DocumentCount() == 1 && !r.currentVersioned() || len(changes) == 0 && len(removed) == 0 && len(remaps) == 0 {
		return changes, ctx.Err()
	}
	parts := make(map[string][]byte, len(changes))
	var rawGenerated map[string]editorGeneratedReferences
	for rawName, data := range changes {
		actual := r.resolvePackagePath(rawName)
		parts[actual] = data
		if len(generated) != 0 {
			if known, ok := generated[actual]; ok {
				if rawGenerated == nil {
					rawGenerated = make(map[string]editorGeneratedReferences, len(generated))
				}
				rawGenerated[actual] = known
			} else if known, ok := generated[rawName]; ok {
				if rawGenerated == nil {
					rawGenerated = make(map[string]editorGeneratedReferences, len(generated))
				}
				rawGenerated[actual] = known
			}
		}
	}
	var buffer []byte
	for name, data := range parts {
		if rawGenerated[name].stagedLeaf(data) {
			continue
		}
		same, err := r.versionFileUnchanged(ctx, name, data, &buffer)
		if err != nil {
			return nil, err
		}
		if same {
			delete(parts, name)
		}
	}
	if len(parts) == 0 && len(removed) == 0 && len(remaps) == 0 {
		return parts, ctx.Err()
	}
	preserved, err := r.versionPreservedFiles(ctx)
	if err != nil {
		return nil, err
	}
	var otherIndexes []int
	for index := range r.DocumentCount() {
		if index != r.documentIndex {
			otherIndexes = append(otherIndexes, index)
		}
	}
	shared := maps.Clone(preserved)
	if len(otherIndexes) != 0 {
		otherFiles, err := r.documentFiles(ctx, otherIndexes...)
		if err != nil {
			return nil, err
		}
		maps.Copy(shared, otherFiles)
	}
	ofdPath := r.resolvePackagePath("OFD.xml")
	if r.versionInfo == nil && len(removed) == 0 {
		changed := false
		for name := range parts {
			if !strings.EqualFold(name, "OFD.xml") && shared[name] {
				changed = true
				break
			}
		}
		if !changed {
			return parts, ctx.Err()
		}
	}
	graph, err := r.versionEditGraph(ctx, entry, parts, rawGenerated)
	if err != nil {
		return nil, err
	}
	outputRemoved := removed
	if len(removed) != 0 {
		normRemoved := make(map[string]bool, len(removed))
		for rawName := range removed {
			normRemoved[r.resolvePackagePath(rawName)] = true
		}
		removed = normRemoved
	}
	for name := range removed {
		if graph.used[name] {
			delete(removed, name)
		} else {
			delete(parts, name)
		}
	}
	owned := maps.Clone(graph.used)
	if r.versionInfo != nil {
		for _, file := range r.versionInfo.Files {
			owned[r.resolvePackagePath(file.Location)] = true
		}
	}
	var normRemaps map[string]string
	if len(remaps) != 0 {
		normRemaps = make(map[string]string, len(remaps))
		for source, target := range remaps {
			cleanSource := r.resolvePackagePath(source)
			cleanTarget := r.resolvePackagePath(target)
			if validPackagePath(cleanSource) && validPackagePath(cleanTarget) {
				normRemaps[cleanSource] = cleanTarget
			}
		}
	}
	paths := make(map[string]string)
	reserved := maps.Clone(parts)
	var pending []string
	allocate := func(name string) {
		target := packageAvailableName(r, reserved, name)
		paths[name], reserved[target] = target, nil
		pending = append(pending, name)
	}
	for _, name := range slices.Sorted(maps.Keys(parts)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !strings.EqualFold(name, "OFD.xml") && shared[name] && owned[name] && normRemaps[name] == "" {
			allocate(name)
		}
	}
	parents := make(map[string][]string)
	for _, name := range slices.Sorted(maps.Keys(graph.files)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, link := range graph.files[name].links {
			parents[link.target] = append(parents[link.target], name)
		}
	}
	for i := 0; i < len(pending); i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, name := range parents[pending[i]] {
			if shared[name] && paths[name] == "" {
				allocate(name)
			}
		}
	}
	for name, file := range graph.files {
		data, err := file.rewrite(ctx, paths)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(data, file.data) {
			parts[name] = data
		}
	}
	for source, target := range paths {
		data, ok := parts[source]
		if !ok {
			data, err = r.readFileViewContext(ctx, source)
			if err != nil {
				return nil, err
			}
		}
		parts[target] = data
		delete(parts, source)
	}
	if r.versionInfo != nil {
		manifestPaths := paths
		manifestUsed := graph.used
		if len(normRemaps) != 0 {
			manifestPaths = maps.Clone(paths)
			manifestUsed = maps.Clone(graph.used)
			for cleanSource, cleanTarget := range normRemaps {
				manifestPaths[cleanSource] = cleanTarget
				manifestUsed[cleanTarget] = true
			}
		}
		if err := r.versionManifest(ctx, parts, manifestPaths, manifestUsed, shared, removed); err != nil {
			return nil, err
		}
	} else if target := paths[r.resolvePackagePath(entry)]; target != "" {
		data, ok := parts[ofdPath]
		if !ok {
			data, err = r.readFileViewContext(ctx, ofdPath)
			if err != nil {
				return nil, err
			}
		}
		root, err := parseEditorXMLContext(ctx, data)
		if err != nil {
			return nil, err
		}
		node := root.childAt("DocBody", r.documentIndex).child("DocRoot")
		parts[ofdPath] = editorPatchXML(data, []editorXMLPatch{editorXMLContent(data, node, editorFontXMLText("/"+target))})
	}
	retainedShared := shared
	if len(removed) != 0 && len(otherIndexes) != 0 && len(parts) != 0 {
		afterView := r.detachedCopy()
		defer afterView.releaseZipScratch()
		afterView.files = maps.Clone(r.files)
		if afterView.files == nil {
			afterView.files = make(map[string][]byte, len(parts))
		}
		for name, data := range parts {
			if data != nil {
				afterView.files[name] = data
			}
		}
		afterFiles, err := afterView.documentFiles(ctx, otherIndexes...)
		if err != nil {
			return nil, err
		}
		retainedShared = maps.Clone(preserved)
		maps.Copy(retainedShared, afterFiles)
	}
	for name := range removed {
		if retainedShared[name] {
			delete(removed, name)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for rawName := range outputRemoved {
		if !removed[r.resolvePackagePath(rawName)] {
			delete(outputRemoved, rawName)
		}
	}
	if len(generated) != 0 {
		for rawName := range maps.Clone(generated) {
			actual := r.resolvePackagePath(rawName)
			if actual != rawName && validPackagePath(actual) {
				generated[actual] = generated[rawName]
				delete(generated, rawName)
			}
		}
		for source, target := range paths {
			if known := generated[source]; known.stagedLeaf(parts[target]) {
				generated[target] = known
				delete(generated, source)
			}
		}
	}
	return parts, nil
}

// versionManifest 更新所选版本的入口与文件清单，保留已有文件标识及扩展字段
// 入参: ctx 取消上下文, parts 输出条目, paths 隔离路径, used 当前内容依赖, shared 其他入口依赖, removed 当前版本移除的文件
// 返回: error 描述读取或XML编码错误
func (r *Reader) versionManifest(ctx context.Context, parts map[string][]byte, paths map[string]string, used, shared, removed map[string]bool) error {
	version := r.versionInfo
	data, err := r.readFileViewContext(ctx, version.Location)
	if err != nil {
		return err
	}
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return err
	}
	list := root.child("FileList")
	var patches []editorXMLPatch
	listed := make(map[string]bool)
	ids := map[string]bool{version.ID: true}
	for _, node := range list.children {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !node.matchesOFD("File") {
			continue
		}
		ids[strings.TrimSpace(node.attr("ID"))] = true
		name, err := versionFileLocation(version.Location, editorImportText(data, node))
		if err != nil {
			return err
		}
		name = r.resolvePackagePath(name)
		if removed[name] {
			patches = append(patches, editorXMLPatch{start: node.start, end: node.end})
			continue
		}
		if target := paths[name]; target != "" {
			name = target
			patches = append(patches, editorXMLContent(data, node, editorFontXMLText("/"+target)))
		}
		listed[name] = true
	}
	var added []byte
	serial := 0
	for _, name := range slices.Sorted(maps.Keys(used)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if target := paths[name]; target != "" {
			name = target
		}
		if listed[name] {
			continue
		}
		id := ""
		for id == "" || ids[id] {
			serial++
			id = "file" + strconv.Itoa(serial)
		}
		ids[id], listed[name] = true, true
		item, err := list.containerXML("File", ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: id}}, editorFontXMLText("/"+name))
		if err != nil {
			return err
		}
		added = append(added, bytes.TrimPrefix(item, []byte(xml.Header))...)
	}
	if len(added) != 0 {
		patches = append(patches, editorXMLPatch{list.close, list.close, added})
	}
	if target := paths[r.resolvePackagePath(version.DocRoot)]; target != "" {
		patches = append(patches, editorXMLContent(data, root.child("DocRoot"), editorFontXMLText("/"+target)))
	}
	updated := editorPatchXML(data, patches)
	if bytes.Equal(updated, data) {
		return nil
	}
	name := r.resolvePackagePath(version.Location)
	if shared[name] {
		name = packageAvailableName(r, parts, name)
		ofdPath := r.resolvePackagePath("OFD.xml")
		entry, ok := parts[ofdPath]
		if !ok {
			entry, err = r.readFileViewContext(ctx, ofdPath)
			if err != nil {
				return err
			}
		}
		root, err := parseEditorXMLContext(ctx, entry)
		if err != nil {
			return err
		}
		for _, node := range root.childAt("DocBody", r.documentIndex).child("Versions").children {
			if node.matchesOFD("Version") && node.attr("ID") == version.ID {
				fragment, err := editorXMLAttribute(entry, node, "BaseLoc", "/"+name)
				if err != nil {
					return err
				}
				parts[ofdPath] = editorPatchXML(entry, []editorXMLPatch{{node.start, node.end, fragment}})
				break
			}
		}
	}
	parts[name] = updated
	return nil
}

// rewrite 按需读取并更新已隔离或跨目录迁移文件的引用，保留其余XML结构
// 入参: ctx 取消上下文, paths 路径映射表
// 返回: []byte 重写后的数据, error 读取、解析或取消错误
func (file *versionEditFile) rewrite(ctx context.Context, paths map[string]string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dirChanged := paths[file.name] != "" && path.Dir(paths[file.name]) != path.Dir(file.name)
	needed := dirChanged && len(file.links) != 0
	if !needed {
		for _, link := range file.links {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if paths[link.target] != "" {
				needed = true
				break
			}
		}
	}
	if !needed {
		return file.data, nil
	}
	source := file.data
	if source == nil {
		var err error
		source, err = file.reader.readFileViewContext(ctx, file.name)
		if err != nil {
			return nil, err
		}
	}
	var patches []editorXMLPatch
	headers := make(map[*editorXML][]versionEditLink)
	for _, link := range file.links {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		mapped := paths[link.target]
		if mapped == "" {
			if !dirChanged || !versionEditLinkRelative(source, link) {
				continue
			}
			mapped = link.target
		}
		if link.attribute == "" {
			patches = append(patches, editorXMLContent(source, link.node, editorFontXMLText("/"+mapped)))
		} else {
			headers[link.node] = append(headers[link.node], versionEditLink{node: link.node, attribute: link.attribute, target: mapped})
		}
	}
	for node, links := range headers {
		data := source[node.start:node.end]
		for _, link := range links {
			root, err := parseEditorXMLContext(ctx, data)
			if err != nil {
				return nil, err
			}
			data, err = editorXMLAttribute(data, root, link.attribute, "/"+link.target)
			if err != nil {
				return nil, err
			}
		}
		root, err := parseEditorXMLContext(ctx, data)
		if err != nil {
			return nil, err
		}
		if node.open == node.end {
			patches = append(patches, editorXMLPatch{node.start, node.end, data})
		} else {
			patches = append(patches, editorXMLPatch{node.start, node.open, data[:root.open]})
		}
	}
	if len(patches) == 0 {
		return file.data, nil
	}
	return editorPatchXML(source, patches), ctx.Err()
}
