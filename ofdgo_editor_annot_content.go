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
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// editorFileBackup 保存单次增量提交覆盖前的文件快照，用于失败回滚与撤销重做
type editorFileBackup struct {
	data        []byte
	existed     bool
	inBase      bool
	wasDeleted  bool
	inFileNames bool
}

// editorPageHeaderBackup 保存单次增量提交失效前的页头缓存快照
type editorPageHeaderBackup struct {
	content PageContent
	existed bool
}

// editorResFileBackup 保存单次增量提交失效前的资源文件解析缓存快照
type editorResFileBackup struct {
	parsed  *parsedRes
	existed bool
}

// fastAnnotXMLNSBinding 保存零分配待消费字体扫描过程中的命名空间前缀绑定
type fastAnnotXMLNSBinding struct {
	prefix []byte
	isOFD  bool
}

// canCommitIncrementalParts 判断本次改动能否在不重建整包根索引的前提下增量提交
// 入参: base 原包, parts 待写入条目
// 返回: bool 是否允许走增量提交快路径
func canCommitIncrementalParts(base *editorSource, parts map[string][]byte) bool {
	if base == nil || base.reader == nil || base.reader.ofd == nil || base.document == nil || len(parts) == 0 {
		return false
	}
	reader := base.reader
	ofdPath := reader.resolvePackagePath("OFD.xml")
	for name := range parts {
		clean := reader.resolvePackagePath(name)
		if clean == ofdPath || strings.EqualFold(clean, "OFD.xml") || !validPackagePath(clean) {
			return false
		}
	}
	return true
}

// xmlRootLocalName 解析XML字节流的根元素名称
// 入参: data XML字节内容
// 返回: xml.Name 根元素名称, bool 是否成功解析
func xmlRootLocalName(data []byte) (xml.Name, bool) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err != nil {
			return xml.Name{}, false
		}
		if start, ok := tok.(xml.StartElement); ok {
			return start.Name, true
		}
	}
}

// annotationPartsAffectFonts 判断增量包提交是否影响文档级字体声明、模板页或页面局部PageRes
// 入参: ctx 取消上下文, base 原包快照, prevDoc 原文档结构, doc 新文档结构, reader 新阅读器, inPlace 是否原地更新, docChanged/versionChanged/docResDirty 各类变更标记, dirtyResFiles/dirtyPageHeaders 受影响缓存路径, backups 文件备份, pageHeaderBackups 页头备份, updates 变更文件集
// 返回: bool 是否影响字体声明
func annotationPartsAffectFonts(ctx context.Context, base *editorSource, prevDoc, doc *Document, reader *Reader, inPlace, docChanged, versionChanged, docResDirty bool, dirtyResFiles, dirtyPageHeaders []string, backups map[string]editorFileBackup, pageHeaderBackups map[string]editorPageHeaderBackup, updates map[string][]byte) bool {
	if docResDirty || len(dirtyResFiles) != 0 || versionChanged {
		return true
	}
	if prevDoc == nil && base != nil {
		prevDoc = base.document
	}
	if docChanged && prevDoc != nil && doc != nil {
		if !slices.Equal(prevDoc.CommonData.PublicRes, doc.CommonData.PublicRes) || !slices.Equal(prevDoc.CommonData.DocumentRes, doc.CommonData.DocumentRes) || !slices.Equal(prevDoc.CommonData.TemplatePage, doc.CommonData.TemplatePage) {
			return true
		}
	}
	checkFonts := func(r *Reader) bool {
		if r == nil {
			return false
		}
		for _, f := range r.fontCache {
			if f != nil && f.FontFile != "" {
				if _, hit := updates[r.resolvePackagePath(r.ResPath(f.FontFile))]; hit {
					return true
				}
			}
		}
		for _, parsed := range r.resFileCache {
			if parsed == nil {
				continue
			}
			for _, f := range parsed.fonts.exact {
				if f != nil && f.FontFile != "" {
					if _, hit := updates[r.resolvePackagePath(r.ResPath(f.FontFile))]; hit {
						return true
					}
				}
			}
		}
		return false
	}
	if checkFonts(base.reader) || (reader != base.reader && checkFonts(reader)) {
		return true
	}
	checkTemplates := func(r *Reader, d *Document) bool {
		if r == nil || d == nil {
			return false
		}
		for _, tpl := range d.CommonData.TemplatePage {
			if _, hit := updates[r.resolvePackagePath(r.ResPath(tpl.BaseLoc))]; hit {
				return true
			}
		}
		return false
	}
	if checkTemplates(base.reader, prevDoc) || checkTemplates(reader, doc) {
		return true
	}
	readOldFileBytes := func(name string) ([]byte, bool, bool) {
		if !inPlace {
			if !base.reader.hasPackageFile(name) {
				return nil, false, true
			}
			oldData, err := base.reader.readFileViewContext(ctx, name)
			if err != nil {
				return nil, true, false
			}
			return oldData, true, true
		}
		if backup, ok := backups[name]; ok {
			if backup.existed {
				return backup.data, true, true
			}
			if !backup.inBase {
				return nil, false, true
			}
			backing := base.reader.detachedCopy()
			defer backing.releaseZipScratch()
			backing.files = nil
			backing.deleted = nil
			oldData, err := backing.readFileViewContext(ctx, name)
			if err != nil {
				return nil, true, false
			}
			return oldData, true, true
		}
		if !base.reader.hasPackageFile(name) {
			return nil, false, true
		}
		oldData, err := base.reader.readFileViewContext(ctx, name)
		if err != nil {
			return nil, true, false
		}
		return oldData, true, true
	}
	readOldPageRes := func(name string) ([]string, bool, bool) {
		if backup, ok := pageHeaderBackups[name]; ok && backup.existed {
			return backup.content.PageRes, true, true
		}
		if !inPlace {
			if oldHdr, ok := base.reader.pageHeaderCache[name]; ok {
				return oldHdr.PageRes, true, true
			}
		} else if _, overridden := backups[name]; !overridden {
			if oldHdr, ok := base.reader.pageHeaderCache[name]; ok {
				return oldHdr.PageRes, true, true
			}
		}
		oldData, existed, ok := readOldFileBytes(name)
		if !ok || !existed {
			return nil, existed, ok
		}
		parsed, parseErr := parsePageHeaderReaderContext(ctx, bytes.NewReader(oldData))
		if parseErr != nil {
			return nil, true, false
		}
		return parsed.PageRes, true, true
	}
	readNewPageRes := func(name string) ([]string, bool) {
		if newData, ok := updates[name]; ok {
			parsed, err := parsePageHeaderReaderContext(ctx, bytes.NewReader(newData))
			if err != nil {
				return nil, false
			}
			return parsed.PageRes, true
		}
		if newHdr, ok := reader.pageHeaderCache[name]; ok {
			return newHdr.PageRes, true
		}
		newData, err := reader.readFileViewContext(ctx, name)
		if err != nil {
			return nil, false
		}
		parsed, err := parsePageHeaderReaderContext(ctx, bytes.NewReader(newData))
		if err != nil {
			return nil, false
		}
		return parsed.PageRes, true
	}
	if docChanged && prevDoc != nil && doc != nil {
		pageKey := func(id string) string {
			if key := editorResourceID(id); key != "" {
				return key
			}
			return id
		}
		oldPages := make(map[string]string, len(prevDoc.Pages.Page))
		for _, page := range prevDoc.Pages.Page {
			oldPages[pageKey(page.ID)] = base.reader.resolvePackagePath(base.reader.ResPath(page.BaseLoc))
		}
		newPages := make(map[string]string, len(doc.Pages.Page))
		for _, page := range doc.Pages.Page {
			newPages[pageKey(page.ID)] = reader.resolvePackagePath(reader.ResPath(page.BaseLoc))
		}
		for id, oldPath := range oldPages {
			newPath, exists := newPages[id]
			if !exists {
				oldRes, existed, ok := readOldPageRes(oldPath)
				if !ok || (existed && len(oldRes) != 0) {
					return true
				}
				continue
			}
			if newPath != oldPath {
				oldRes, _, oldOK := readOldPageRes(oldPath)
				newRes, newOK := readNewPageRes(newPath)
				if !oldOK || !newOK || !slices.Equal(oldRes, newRes) {
					return true
				}
			}
		}
		for id, newPath := range newPages {
			if _, exists := oldPages[id]; !exists {
				newRes, newOK := readNewPageRes(newPath)
				if !newOK || len(newRes) != 0 {
					return true
				}
			}
		}
	}
	pagePaths := make(map[string]bool, len(dirtyPageHeaders))
	for _, name := range dirtyPageHeaders {
		pagePaths[name] = true
	}
	if doc != nil {
		for _, page := range doc.Pages.Page {
			name := reader.resolvePackagePath(reader.ResPath(page.BaseLoc))
			if _, hit := updates[name]; hit {
				pagePaths[name] = true
			}
		}
	}
	for name := range pagePaths {
		newData, ok := updates[name]
		if !ok {
			continue
		}
		newHdr, err := parsePageHeaderReaderContext(ctx, bytes.NewReader(newData))
		if err != nil {
			return true
		}
		oldRes, existed, oldOK := readOldPageRes(name)
		if !oldOK {
			return true
		}
		if !existed {
			if len(newHdr.PageRes) != 0 {
				return true
			}
			continue
		}
		if !slices.Equal(oldRes, newHdr.PageRes) {
			return true
		}
	}
	knownNonRes := make(map[string]bool)
	recordDocNonRes := func(r *Reader, d *Document) {
		if r == nil {
			return
		}
		if r.documentRoot != "" {
			knownNonRes[r.resolvePackagePath(r.documentRoot)] = true
		}
		if r.versionInfo != nil && r.versionInfo.Location != "" {
			knownNonRes[r.resolvePackagePath(r.versionInfo.Location)] = true
		}
		for name := range r.annotationFiles {
			knownNonRes[name] = true
		}
		if d == nil {
			return
		}
		if d.Annotations != "" {
			knownNonRes[r.resolvePackagePath(r.ResPath(d.Annotations))] = true
		}
		if strings.TrimSpace(d.Attachments.Path) != "" {
			knownNonRes[r.resolvePackagePath(r.ResPath(d.Attachments.Path))] = true
		}
		if strings.TrimSpace(d.CustomTags.Path) != "" {
			knownNonRes[r.resolvePackagePath(r.ResPath(d.CustomTags.Path))] = true
		}
		if strings.TrimSpace(d.Extensions.Path) != "" {
			knownNonRes[r.resolvePackagePath(r.ResPath(d.Extensions.Path))] = true
		}
	}
	recordDocNonRes(base.reader, prevDoc)
	recordDocNonRes(reader, doc)
	isOFDResXML := func(data []byte) bool {
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) == 0 || trimmed[0] != '<' {
			return false
		}
		root, ok := xmlRootLocalName(trimmed)
		return ok && root.Local == "Res" && classifyOFDNamespace(root.Space) != ofdXMLUnknown
	}
	for name, data := range updates {
		if pagePaths[name] {
			continue
		}
		if isOFDResXML(data) {
			return true
		}
		if knownNonRes[name] {
			continue
		}
		trimmed := bytes.TrimSpace(data)
		if !strings.EqualFold(path.Ext(name), ".xml") && (len(trimmed) == 0 || trimmed[0] != '<') {
			continue
		}
		oldData, existed, oldOK := readOldFileBytes(name)
		if !oldOK || (existed && isOFDResXML(oldData)) {
			return true
		}
	}
	return false
}

// docOnlyAnnotationPathChanged 判断两份文档结构是否仅在Annotations索引路径字段上存在差异
// 入参: prev 原文档结构, next 新文档结构
// 返回: bool 是否仅Annotations字段变化
func docOnlyAnnotationPathChanged(prev, next *Document) bool {
	if prev == nil || next == nil {
		return false
	}
	a, b := *prev, *next
	a.Annotations, b.Annotations = "", ""
	a.Attachments.Attachment, b.Attachments.Attachment = nil, nil
	a.CustomTags.CustomTag, b.CustomTags.CustomTag = nil, nil
	a.Extensions.Extension, b.Extensions.Extension = nil, nil
	return documentStructureEqual(a, b)
}

// normalizeScopedPages 校验、去重并升序排列脏页索引列表
// 入参: pages 候选零基页码列表, pageCount 当前文档总页数
// 返回: []int 有效有序页码列表, bool 是否全部合法且非空
func normalizeScopedPages(pages []int, pageCount int) ([]int, bool) {
	if len(pages) == 0 || pageCount <= 0 {
		return nil, false
	}
	out := make([]int, 0, len(pages))
	for _, idx := range pages {
		if idx < 0 || idx >= pageCount {
			return nil, false
		}
		out = append(out, idx)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	return out, len(out) > 0
}

// inferAnnotationScopedPages 当提交文件全部属于注解索引与单页注解文件时推断受影响的精准页码列表
// 入参: pages 当前编辑页面列表, updates 本次提交的包文件映射, docPath 文档根路径, docOnlyAnnot 文档根是否仅注解路径变化, prevAnnPath 原注解索引路径, nextAnnPath 新注解索引路径, prevAnnFiles 原注解文件到页映射, nextAnnFiles 新注解文件到页映射, prevPageAnnFiles 原页到注解文件映射, nextPageAnnFiles 新页到注解文件映射
// 返回: []int 受影响零基页码列表, bool 是否为纯注解局部页变更
func inferAnnotationScopedPages(pages []PageContent, updates map[string][]byte, docPath string, docOnlyAnnot bool, prevAnnPath, nextAnnPath string, prevAnnFiles, nextAnnFiles, prevPageAnnFiles, nextPageAnnFiles map[string][]string) ([]int, bool) {
	if len(pages) == 0 || len(updates) == 0 {
		return nil, false
	}
	affectedIDs := make(map[string]bool)
	for name := range updates {
		if name == docPath {
			if !docOnlyAnnot {
				return nil, false
			}
			continue
		}
		if (prevAnnPath != "" && name == prevAnnPath) || (nextAnnPath != "" && name == nextAnnPath) {
			continue
		}
		matched := false
		if list := prevAnnFiles[name]; len(list) > 0 {
			matched = true
			for _, pid := range list {
				affectedIDs[pid] = true
			}
		}
		if list := nextAnnFiles[name]; len(list) > 0 {
			matched = true
			for _, pid := range list {
				affectedIDs[pid] = true
			}
		}
		if !matched {
			return nil, false
		}
	}
	for pid, prevList := range prevPageAnnFiles {
		if !slices.Equal(prevList, nextPageAnnFiles[pid]) {
			affectedIDs[pid] = true
		}
	}
	for pid, nextList := range nextPageAnnFiles {
		if !slices.Equal(prevPageAnnFiles[pid], nextList) {
			affectedIDs[pid] = true
		}
	}
	if len(affectedIDs) == 0 {
		return nil, false
	}
	byID := make(map[string]int, len(pages)*2)
	for i, page := range pages {
		byID[page.ID] = i
		if norm := editorResourceID(page.ID); norm != "" {
			if _, exists := byID[norm]; !exists {
				byID[norm] = i
			}
		}
	}
	result := make([]int, 0, len(affectedIDs))
	for pid := range affectedIDs {
		idx, ok := byID[pid]
		if !ok {
			if norm := editorResourceID(pid); norm != "" {
				idx, ok = byID[norm]
			}
		}
		if !ok {
			return nil, false
		}
		result = append(result, idx)
	}
	slices.Sort(result)
	result = slices.Compact(result)
	return result, len(result) > 0
}

// restoreBaseResources 恢复前段资源状态并保留后续新注册的尾部资源
// 入参: current 当前资源切片, target 目标基础资源快照
// 返回: []editorResource 合并后的独立资源切片
func restoreBaseResources(current, target []editorResource) []editorResource {
	if len(current) <= len(target) {
		return slices.Clone(target)
	}
	merged := make([]editorResource, len(current))
	copy(merged, target)
	copy(merged[len(target):], current[len(target):])
	return merged
}

// fastXMLMaySkipPendingFonts 判断UTF-8 XML字节流是否必然不含任何资源引用属性名或元素名
// 入参: data 原始XML字节
// 返回: bool 是否可零开销安全跳过
func fastXMLMaySkipPendingFonts(data []byte) bool {
	n := len(data)
	if n == 0 {
		return true
	}
	if n >= 2 && (data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0) {
		return false
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return false
	}
	i := 0
	if n >= 3 && data[0] == 0xef && data[1] == 0xbb && data[2] == 0xbf {
		i = 3
	}
	for i < n && isFastXMLSpace(data[i]) {
		i++
	}
	if i+5 < n && data[i] == '<' && data[i+1] == '?' && data[i+2] == 'x' && data[i+3] == 'm' && data[i+4] == 'l' && (isFastXMLSpace(data[i+5]) || data[i+5] == '?') {
		end := bytes.Index(data[i+5:], []byte("?>"))
		if end < 0 || !parseFastXMLDeclEncoding(data[i+5:i+5+end]) {
			return false
		}
	}
	return bytes.Index(data, []byte("Font")) < 0 &&
		bytes.Index(data, []byte("ResourceID")) < 0 &&
		bytes.Index(data, []byte("Substitution")) < 0 &&
		bytes.Index(data, []byte("ImageMask")) < 0 &&
		bytes.Index(data, []byte("Relative")) < 0 &&
		bytes.Index(data, []byte("DrawParam")) < 0 &&
		bytes.Index(data, []byte("ColorSpace")) < 0 &&
		bytes.Index(data, []byte("Thumbnail")) < 0 &&
		bytes.Index(data, []byte("TemplateID")) < 0 &&
		bytes.Index(data, []byte("PageID")) < 0 &&
		bytes.Index(data, []byte("PageRef")) < 0 &&
		bytes.Index(data, []byte("RefId")) < 0
}

// isFastOFDNamespaceBytes 零分配判断命名空间URI字节是否属于标准或无限定OFD命名空间
// 入参: uri 命名空间URI字节
// 返回: bool 是否为OFD命名空间
func isFastOFDNamespaceBytes(uri []byte) bool {
	return len(uri) == 0 || string(uri) == ofdNamespace2016 || string(uri) == ofdNamespaceLegacy
}

// resolveFastOFDElementNS 解析当前元素前缀在命名空间栈中是否指向OFD命名空间
// 入参: fullName 元素完整名, bindings 活动命名空间绑定切片
// 返回: bool 是否属于OFD命名空间, bool 前缀是否成功解析
func resolveFastOFDElementNS(fullName []byte, bindings []fastAnnotXMLNSBinding) (bool, bool) {
	colon := bytes.IndexByte(fullName, ':')
	if colon < 0 {
		for k := len(bindings) - 1; k >= 0; k-- {
			if len(bindings[k].prefix) == 0 {
				return bindings[k].isOFD, true
			}
		}
		return true, true
	}
	prefix := fullName[:colon]
	for k := len(bindings) - 1; k >= 0; k-- {
		if bytes.Equal(bindings[k].prefix, prefix) {
			return bindings[k].isOFD, true
		}
	}
	return false, false
}

// scanFastOFDPendingFontRefs 对UTF-8标准XML执行零分配扫描并原子消费命中的待处理字体键，遇复杂语法返回false回退
// 入参: data XML字节, pending 待消费字体规范键集合, consumed 已消费键输出切片
// 返回: bool 是否完成快速扫描
func scanFastOFDPendingFontRefs(data []byte, pending map[string]bool, consumed *[]string) bool {
	n := len(data)
	i := 0
	if n >= 3 && data[0] == 0xef && data[1] == 0xbb && data[2] == 0xbf {
		i = 3
	}
	for i < n && isFastXMLSpace(data[i]) {
		i++
	}
	if i >= n || data[i] != '<' {
		return false
	}
	if i+5 < n && data[i+1] == '?' && data[i+2] == 'x' && data[i+3] == 'm' && data[i+4] == 'l' && (isFastXMLSpace(data[i+5]) || data[i+5] == '?') {
		end := bytes.Index(data[i+5:], []byte("?>"))
		if end < 0 || !parseFastXMLDeclEncoding(data[i+5:i+5+end]) {
			return false
		}
		i += 5 + end + 2
		for i < n && isFastXMLSpace(data[i]) {
			i++
		}
		if i >= n || data[i] != '<' {
			return false
		}
	}
	var nameStack [64][]byte
	var nsMarks [64]int
	var nsBuf [16]fastAnnotXMLNSBinding
	var textRefStack [64]bool
	var refAttrVals [16][]byte
	var hits [][]byte
	depth, nsLen := 0, 0
	textStart := -1
	checkHit := func(val []byte, textOnly bool) bool {
		if bytes.IndexByte(val, '&') >= 0 {
			return false
		}
		if norm, ok := normalizeFastResourceIDBytes(val); ok {
			if pending[string(norm)] {
				hits = append(hits, norm)
			}
			return true
		}
		if !textOnly {
			if pending[string(val)] {
				hits = append(hits, val)
			}
		}
		return true
	}
	for i < n {
		rel := bytes.IndexByte(data[i:], '<')
		if rel < 0 {
			return false
		}
		if textStart >= 0 {
			if !checkHit(data[textStart:i+rel], true) {
				return false
			}
			textStart = -1
		}
		i += rel
		if i+1 >= n {
			return false
		}
		next := data[i+1]
		if next == '!' || next == '?' {
			return false
		}
		if next == '/' {
			i += 2
			nameStart := i
			for i < n && !isFastXMLSpace(data[i]) && data[i] != '>' {
				if data[i] == '<' || data[i] == '/' {
					return false
				}
				i++
			}
			closeName := data[nameStart:i]
			for i < n && isFastXMLSpace(data[i]) {
				i++
			}
			if i >= n || data[i] != '>' || depth == 0 || !bytes.Equal(nameStack[depth-1], closeName) {
				return false
			}
			depth--
			nsLen = nsMarks[depth]
			i++
			if depth == 0 {
				for i < n && isFastXMLSpace(data[i]) {
					i++
				}
				if i != n {
					return false
				}
				for _, hit := range hits {
					if pending[string(hit)] {
						key := string(hit)
						delete(pending, key)
						*consumed = append(*consumed, key)
					}
				}
				return true
			}
			continue
		}
		if depth >= len(nameStack) {
			return false
		}
		if depth > 0 && textRefStack[depth-1] {
			return false
		}
		i++
		nameStart := i
		for i < n && !isFastXMLSpace(data[i]) && data[i] != '>' && data[i] != '/' {
			ch := data[i]
			if ch == '<' || ch == '=' || ch == '"' || ch == '\'' {
				return false
			}
			i++
		}
		fullName := data[nameStart:i]
		if len(fullName) == 0 {
			return false
		}
		savedNS := nsLen
		refCount := 0
		selfClosing := false
		for {
			hadSpace := false
			for i < n && isFastXMLSpace(data[i]) {
				hadSpace = true
				i++
			}
			if i >= n {
				return false
			}
			if data[i] == '>' {
				i++
				break
			}
			if data[i] == '/' {
				if i+1 >= n || data[i+1] != '>' {
					return false
				}
				selfClosing = true
				i += 2
				break
			}
			if !hadSpace {
				return false
			}
			attrStart := i
			for i < n && !isFastXMLSpace(data[i]) && data[i] != '=' {
				ch := data[i]
				if ch == '<' || ch == '>' || ch == '/' || ch == '"' || ch == '\'' {
					return false
				}
				i++
			}
			attrName := data[attrStart:i]
			if len(attrName) == 0 {
				return false
			}
			for i < n && isFastXMLSpace(data[i]) {
				i++
			}
			if i >= n || data[i] != '=' {
				return false
			}
			i++
			for i < n && isFastXMLSpace(data[i]) {
				i++
			}
			if i >= n || (data[i] != '"' && data[i] != '\'') {
				return false
			}
			quote := data[i]
			i++
			valEnd := bytes.IndexByte(data[i:], quote)
			if valEnd < 0 {
				return false
			}
			val := data[i : i+valEnd]
			if bytes.IndexByte(val, '<') >= 0 {
				return false
			}
			i += valEnd + 1
			if string(attrName) == "xmlns" {
				if bytes.IndexByte(val, '&') >= 0 || nsLen >= len(nsBuf) {
					return false
				}
				nsBuf[nsLen] = fastAnnotXMLNSBinding{prefix: nil, isOFD: isFastOFDNamespaceBytes(val)}
				nsLen++
				continue
			}
			if len(attrName) > 6 && string(attrName[:6]) == "xmlns:" {
				if bytes.IndexByte(val, '&') >= 0 || nsLen >= len(nsBuf) {
					return false
				}
				nsBuf[nsLen] = fastAnnotXMLNSBinding{prefix: attrName[6:], isOFD: isFastOFDNamespaceBytes(val)}
				nsLen++
				continue
			}
			if bytes.IndexByte(attrName, ':') < 0 && editorObjectReferenceBytes(attrName) {
				if refCount >= len(refAttrVals) {
					return false
				}
				refAttrVals[refCount] = val
				refCount++
			}
		}
		isOFD, ok := resolveFastOFDElementNS(fullName, nsBuf[:nsLen])
		if !ok {
			return false
		}
		if isOFD {
			for r := range refCount {
				if !checkHit(refAttrVals[r], false) {
					return false
				}
			}
		}
		if !selfClosing {
			local := fullName
			if colon := bytes.IndexByte(fullName, ':'); colon >= 0 {
				local = fullName[colon+1:]
			}
			wantText := isOFD && (string(local) == "Thumbnail" || string(local) == "Substitution")
			nameStack[depth] = fullName
			nsMarks[depth] = savedNS
			textRefStack[depth] = wantText
			depth++
			if wantText {
				textStart = i
			}
		} else {
			nsLen = savedNS
			if depth == 0 {
				for i < n && isFastXMLSpace(data[i]) {
					i++
				}
				if i != n {
					return false
				}
				for _, hit := range hits {
					if pending[string(hit)] {
						key := string(hit)
						delete(pending, key)
						*consumed = append(*consumed, key)
					}
				}
				return true
			}
		}
	}
	return false
}

// AddAnnotation 新增标准注解并分配独立标识，外观中的基本对象使用注解局部毫米坐标
// Appearance.Objects为空时使用分类对象集合，输入对象及资源不被修改
// 入参: index 页面索引, annotation 注解内容，ID由编辑器生成，空LastModDate使用当前日期
// 返回: string 注解标识, error 错误信息
func (e *Editor) AddAnnotation(index int, annotation Annotation) (string, error) {
	rollback := e.snapshotResources()
	id, data, err := e.prepareAnnotation(index, annotation)
	if err != nil {
		e.restoreResources(rollback)
		return "", err
	}
	if err := e.appendAnnotations(index, data, true); err != nil {
		e.restoreResources(rollback)
		return "", err
	}
	return id, nil
}

// Annotation 获取注解的独立内容快照，修改原注解应使用局部编辑方法以保留扩展字段
// 入参: index 页面索引, id 注解标识
// 返回: Annotation 注解内容, error 错误信息
func (e *Editor) Annotation(index int, id string) (Annotation, error) {
	data, err := e.annotationXML(index, id)
	var annotation Annotation
	if err == nil {
		err = xml.Unmarshal(data, &annotation)
	}
	return annotation, err
}

// AnnotationTexts 按绘制顺序读取注解外观中的文字，展开复合资源并去重，不依赖字体或渲染后端
// 入参: index 页面索引, id 注解标识
// 返回: []string 文字列表, error 注解读取或资源引用错误
func (e *Editor) AnnotationTexts(index int, id string) ([]string, error) {
	defer e.bindPageIndex(index)()
	annotation, err := e.Annotation(index, id)
	if err != nil {
		return nil, err
	}
	reader, err := e.reader(nil)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	content, err := reader.PageContentByIndex(index)
	if err != nil {
		return nil, err
	}
	texts := make([]string, 0)
	seen := make(map[string]bool)
	visiting := make(map[*CompositeGraphicUnit]bool)
	collected := make(map[*CompositeGraphicUnit]bool)
	var collect func([]GraphicObject) error
	collect = func(objects []GraphicObject) error {
		for _, object := range objects {
			switch object.Type {
			case "TextObject":
				value := object.TextObject.Text()
				if !seen[value] {
					seen[value] = true
					texts = append(texts, value)
				}
			case "CompositeObject":
				resID := object.CompositeObject.ResourceID
				if resID != "" {
					ref, _ := reader.resolveCompositeScoped(content.pageResources, resID)
					if ref == nil || visiting[ref] {
						return fmt.Errorf("invalid composite resource %q", resID)
					}
					if !collected[ref] {
						visiting[ref] = true
						var children []GraphicObject
						for child := range ref.objects() {
							children = append(children, child)
						}
						if err := collect(children); err != nil {
							return err
						}
						delete(visiting, ref)
						collected[ref] = true
					}
				}
			}
		}
		return nil
	}
	if annotation.Appearance != nil {
		if err := collect(annotation.Appearance.Objects); err != nil {
			return nil, err
		}
	}
	return texts, nil
}

// prepareAnnotation 校验注解并分配外观标识，提交由调用方事务或独立导入文档负责
// 入参: index 页面索引, annotation 注解内容
// 返回: string 注解标识, []byte 标准XML, error 校验错误
func (e *Editor) prepareAnnotation(index int, annotation Annotation) (string, []byte, error) {
	id, _, data, err := e.prepareAnnotationWithIDs(index, annotation)
	return id, data, err
}

// prepareAnnotationWithIDs 校验注解、分配并返回外观子对象标识列表，避免调用方重解析XML
// 入参: index 页面索引, annotation 注解内容
// 返回: string 注解标识, []string 外观子对象标识列表, []byte 标准XML, error 校验错误
func (e *Editor) prepareAnnotationWithIDs(index int, annotation Annotation) (string, []string, []byte, error) {
	if index < 0 || index >= len(e.pages) {
		return "", nil, nil, fmt.Errorf("page index %d out of range", index)
	}
	defer e.bindPageIndex(index)()
	if !slices.Contains([]string{"Link", "Path", "Highlight", "Stamp", "Watermark"}, annotation.Type) {
		return "", nil, nil, fmt.Errorf("invalid annotation type %q", annotation.Type)
	}
	if annotation.Appearance == nil {
		return "", nil, nil, fmt.Errorf("annotation has no appearance")
	}
	if _, err := creationBox(annotation.Appearance.Boundary); err != nil {
		return "", nil, nil, err
	}
	if err := e.prepareSourceIDs(); err != nil {
		return "", nil, nil, err
	}
	id, err := e.nextID()
	if err != nil {
		return "", nil, nil, err
	}
	objects := annotation.Appearance.Objects
	if len(objects) == 0 {
		objects = nil
		for _, object := range annotation.Appearance.TextObject {
			objects = append(objects, GraphicObject{Type: "TextObject", TextObject: &object})
		}
		for _, object := range annotation.Appearance.PathObject {
			objects = append(objects, GraphicObject{Type: "PathObject", PathObject: &object})
		}
		for _, object := range annotation.Appearance.ImageObject {
			objects = append(objects, GraphicObject{Type: "ImageObject", ImageObject: &object})
		}
		if len(annotation.Appearance.CompositeObject) != 0 {
			return "", nil, nil, fmt.Errorf("use composite copy to insert existing complex content")
		}
	}
	if uint64(len(objects)) > maxUnitID-e.currentMaxID() {
		return "", nil, nil, fmt.Errorf("MaxUnitID exceeds uint32 range")
	}
	var content bytes.Buffer
	var objectIDs []string
	if len(objects) != 0 {
		objectIDs = make([]string, 0, len(objects))
		content.Grow(len(objects) * 192)
	}
	for _, object := range objects {
		objID, err := e.nextID()
		if err != nil {
			return "", nil, nil, err
		}
		prepared, err := e.prepareObject(objID, cloneEditorData(object))
		if err != nil {
			return "", nil, nil, err
		}
		data, err := editorObjectXML(prepared)
		if err != nil {
			return "", nil, nil, err
		}
		objectIDs = append(objectIDs, objID)
		content.Write(bytes.TrimPrefix(data, []byte(xml.Header)))
	}
	date := annotation.LastModDate
	if date == "" {
		date = time.Now().Format("2006-01-02")
	} else if _, err := time.Parse("2006-01-02", date); err != nil {
		return "", nil, nil, fmt.Errorf("invalid annotation date %q: %w", date, err)
	}
	if annotation.Parameters != nil {
		for _, parameter := range annotation.Parameters.Parameter {
			if parameter.Name == "" {
				return "", nil, nil, fmt.Errorf("empty annotation parameter name")
			}
		}
	}
	var out bytes.Buffer
	out.Grow(256 + content.Len() + len(annotation.Remark))
	out.WriteString(`<ofd:Annot ID="`)
	_ = xml.EscapeText(&out, []byte(id))
	out.WriteString(`" Type="`)
	_ = xml.EscapeText(&out, []byte(annotation.Type))
	out.WriteString(`" Creator="`)
	_ = xml.EscapeText(&out, []byte(annotation.Creator))
	out.WriteString(`" LastModDate="`)
	_ = xml.EscapeText(&out, []byte(date))
	out.WriteByte('"')
	if annotation.Subtype != "" {
		out.WriteString(` Subtype="`)
		_ = xml.EscapeText(&out, []byte(annotation.Subtype))
		out.WriteByte('"')
	}
	if annotation.Visible != nil {
		out.WriteString(` Visible="`)
		out.WriteString(strconv.FormatBool(*annotation.Visible))
		out.WriteByte('"')
	}
	if annotation.Print != nil {
		out.WriteString(` Print="`)
		out.WriteString(strconv.FormatBool(*annotation.Print))
		out.WriteByte('"')
	}
	if annotation.NoZoom {
		out.WriteString(` NoZoom="true"`)
	}
	if annotation.NoRotate {
		out.WriteString(` NoRotate="true"`)
	}
	if annotation.ReadOnly != nil {
		out.WriteString(` ReadOnly="`)
		out.WriteString(strconv.FormatBool(*annotation.ReadOnly))
		out.WriteByte('"')
	}
	out.WriteString(` xmlns:ofd="`)
	out.WriteString(ofdNamespace2016)
	out.WriteString(`">`)
	if annotation.Remark != "" {
		out.WriteString(`<ofd:Remark>`)
		_ = xml.EscapeText(&out, []byte(annotation.Remark))
		out.WriteString(`</ofd:Remark>`)
	}
	if annotation.Parameters != nil && len(annotation.Parameters.Parameter) != 0 {
		out.WriteString(`<ofd:Parameters>`)
		for _, parameter := range annotation.Parameters.Parameter {
			out.WriteString(`<ofd:Parameter Name="`)
			_ = xml.EscapeText(&out, []byte(parameter.Name))
			out.WriteString(`">`)
			_ = xml.EscapeText(&out, []byte(parameter.Value))
			out.WriteString(`</ofd:Parameter>`)
		}
		out.WriteString(`</ofd:Parameters>`)
	}
	out.WriteString(`<ofd:Appearance Boundary="`)
	_ = xml.EscapeText(&out, []byte(annotation.Appearance.Boundary))
	out.WriteString(`">`)
	out.Write(content.Bytes())
	out.WriteString(`</ofd:Appearance></ofd:Annot>`)
	return id, objectIDs, out.Bytes(), nil
}

// annotationXML 按ST_ID数值读取唯一注解的原文，不以类型、大小或可见性筛选
// 入参: index 页面索引, id 注解标识
// 返回: []byte 注解XML, error 错误信息
func (e *Editor) annotationXML(index int, id string) ([]byte, error) {
	if index < 0 || index >= len(e.pages) {
		return nil, fmt.Errorf("page index %d out of range", index)
	}
	key := editorResourceID(id)
	if key == "" {
		return nil, fmt.Errorf("invalid annotation ID %q", id)
	}
	if e.pendingImport != nil && !e.materializingPending {
		if err := e.ensurePendingPageContext(context.Background(), index); err != nil {
			return nil, err
		}
	}
	if e.source == nil || e.source.document.Annotations == "" {
		return nil, fmt.Errorf("page has no annotations")
	}
	reader := e.source.reader
	name := reader.ResPath(e.source.document.Annotations)
	data, err := reader.readFile(name)
	if err != nil {
		return nil, err
	}
	root, err := parseEditorXML(data)
	if err != nil {
		return nil, err
	}
	var result []byte
	pageID := editorResourceID(e.pages[index].ID)
	for _, ref := range root.children {
		if !ref.matchesOFD("Page") || pageID == "" || editorResourceID(ref.attr("PageID")) != pageID || ref.child("FileLoc") == nil {
			continue
		}
		file, err := editorPageLocation(reader, nil, name, strings.TrimSpace(editorImportText(data, ref.child("FileLoc"))))
		if err != nil {
			return nil, err
		}
		content, err := reader.readFile(file)
		if err != nil {
			return nil, err
		}
		page, err := parseEditorXML(content)
		if err != nil {
			return nil, err
		}
		for _, node := range page.children {
			if !node.matchesOFD("Annot") || editorResourceID(node.attr("ID")) != key {
				continue
			}
			if result != nil {
				return nil, fmt.Errorf("ambiguous annotation ID %q", id)
			}
			result, err = editorXMLStandalone(content[node.start:node.end], node)
			if err != nil {
				return nil, err
			}
		}
	}
	if result == nil {
		return nil, fmt.Errorf("annotation %q not found", id)
	}
	return result, nil
}

// appendAnnotations 在独立页面注解文件末尾追加原文，保留原索引及未知内容
// 入参: index 页面索引, annotations 注解XML片段, generated 是否为自产内容
// 返回: error 错误信息
func (e *Editor) appendAnnotations(index int, annotations []byte, generated bool) error {
	return e.appendPageAnnotations(context.Background(), []int{index}, [][]byte{annotations}, generated)
}

// appendPageAnnotations 向多个页面批量追加注解原文，单次解析与提交包快照
// 入参: ctx 取消上下文, indexes 页面索引列表, annotations 按页对应的注解XML片段, generated 是否为自产内容
// 返回: error 错误信息
func (e *Editor) appendPageAnnotations(ctx context.Context, indexes []int, annotations [][]byte, generated bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(indexes) == 0 {
		return nil
	}
	base := e.source
	var err error
	if base == nil {
		base, err = e.importBaseContext(ctx)
		if err != nil {
			return err
		}
	}
	reader := base.reader
	if generated && len(indexes) == 1 && base.document.Annotations != "" {
		pageID := e.pages[indexes[0]].ID
		if files := reader.pageAnnotFiles[pageID]; len(files) > 0 {
			existing := files[0]
			if len(reader.annotationFiles[existing]) == 1 {
				if content, readErr := reader.readFileViewContext(ctx, existing); readErr == nil {
					added := bytes.TrimPrefix(annotations[0], []byte(xml.Header))
					if patched, ok := appendOFDXMLBeforeClosing(content, "PageAnnot", added); ok {
						next := *base
						if !next.annotationPages[pageID] {
							pages := maps.Clone(next.annotationPages)
							if pages == nil {
								pages = make(map[string]bool)
							}
							pages[pageID] = true
							next.annotationPages = pages
						}
						return e.commitAnnotationPartsModeScopedPagesContext(ctx, &next, map[string][]byte{existing: patched}, true, indexes)
					}
				}
			}
		}
	}
	if generated && base.document.Annotations == "" {
		name := packageAvailableName(reader, nil, e.packageName("Annotations.xml"))
		parts := make(map[string][]byte, len(indexes)+2)
		reserved := map[string][]byte{name: nil}
		var indexBuf bytes.Buffer
		indexBuf.Grow(128 + len(indexes)*96)
		indexBuf.WriteString(`<ofd:Annotations xmlns:ofd="`)
		indexBuf.WriteString(ofdNamespace2016)
		indexBuf.WriteString(`">`)
		pagePrefix := `<ofd:PageAnnot xmlns:ofd="` + ofdNamespace2016 + `">`
		pageSuffix := `</ofd:PageAnnot>`
		for i, index := range indexes {
			if err := ctx.Err(); err != nil {
				return err
			}
			added := bytes.TrimPrefix(annotations[i], []byte(xml.Header))
			content := make([]byte, 0, len(pagePrefix)+len(added)+len(pageSuffix))
			content = append(content, pagePrefix...)
			content = append(content, added...)
			content = append(content, pageSuffix...)
			file := packageAvailableName(reader, reserved, e.packageName(path.Join("Annotations", "Page_"+e.pages[index].ID+".xml")))
			reserved[file] = nil
			parts[file] = content
			indexBuf.WriteString(`<ofd:Page PageID="`)
			_ = xml.EscapeText(&indexBuf, []byte(e.pages[index].ID))
			indexBuf.WriteString(`"><ofd:FileLoc>/`)
			_ = xml.EscapeText(&indexBuf, []byte(file))
			indexBuf.WriteString(`</ofd:FileLoc></ofd:Page>`)
		}
		indexBuf.WriteString(`</ofd:Annotations>`)
		parts[name] = indexBuf.Bytes()
		docName := reader.documentRoot
		docData, err := reader.readFileViewContext(ctx, docName)
		if err != nil {
			return err
		}
		doc, err := parseEditorXMLContext(ctx, docData)
		if err != nil {
			return err
		}
		position := doc.close
		for _, child := range doc.children {
			if slices.Contains([]string{"CustomTags", "Attachments", "Extensions"}, child.name.Local) {
				position = child.start
				break
			}
		}
		patch := editorXMLPatch{position, position, doc.textXML("Annotations", "/"+name)}
		if node := doc.child("Annotations"); node != nil {
			var value bytes.Buffer
			_ = xml.EscapeText(&value, []byte("/"+name))
			patch = editorXMLContent(docData, node, value.Bytes())
		}
		parts[docName] = editorPatchXML(docData, []editorXMLPatch{patch})
		next := *base
		pages := maps.Clone(next.annotationPages)
		if pages == nil {
			pages = make(map[string]bool, len(indexes))
		}
		for _, index := range indexes {
			pages[e.pages[index].ID] = true
		}
		next.annotationPages = pages
		return e.commitAnnotationPartsModeScopedPagesContext(ctx, &next, parts, true, indexes)
	}
	name := reader.ResPath(base.document.Annotations)
	var data []byte
	if base.document.Annotations == "" {
		name = packageAvailableName(reader, nil, e.packageName("Annotations.xml"))
		data, err = editorXMLContainer("Annotations", nil, nil)
	} else {
		name = reader.resolvePackagePath(name)
		data, err = reader.readFileViewContext(ctx, name)
	}
	if err != nil {
		return err
	}
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return err
	}
	refs := make(map[string]*editorXML)
	existingFiles := make(map[string]string)
	fileCounts := make(map[string]int)
	for _, item := range root.children {
		if !item.matchesOFD("Page") {
			continue
		}
		pid := editorResourceID(item.attr("PageID"))
		loc := item.child("FileLoc")
		if loc != nil {
			shared, locErr := editorPageLocation(reader, nil, name, strings.TrimSpace(editorImportText(data, loc)))
			if locErr == nil {
				fileCounts[shared]++
				if pid != "" && refs[pid] == nil {
					refs[pid] = item
					existingFiles[pid] = shared
				}
			}
		} else if pid != "" && refs[pid] == nil {
			refs[pid] = item
		}
	}
	parts := make(map[string][]byte, len(indexes)+2)
	reserved := map[string][]byte{name: nil}
	var dataPatches []editorXMLPatch
	var newEntries []byte
	for i, index := range indexes {
		if err := ctx.Err(); err != nil {
			return err
		}
		pageID := editorResourceID(e.pages[index].ID)
		ref := refs[pageID]
		existing := existingFiles[pageID]
		var content []byte
		if ref != nil {
			if ref.child("FileLoc") == nil {
				return fmt.Errorf("annotation page has no FileLoc")
			}
			if existing == "" {
				loc := ref.child("FileLoc")
				existing, err = editorPageLocation(reader, nil, name, strings.TrimSpace(editorImportText(data, loc)))
				if err != nil {
					return err
				}
			}
			content, err = reader.readFileViewContext(ctx, existing)
			if err != nil {
				return err
			}
		} else {
			content, err = editorXMLContainer("PageAnnot", nil, nil)
			if err != nil {
				return err
			}
		}
		added := bytes.TrimPrefix(annotations[i], []byte(xml.Header))
		if generated {
			if patched, ok := appendOFDXMLBeforeClosing(content, "PageAnnot", added); ok {
				content = patched
			} else {
				page, err := parseEditorXMLContext(ctx, content)
				if err != nil {
					return err
				}
				added, err = editorXMLGenerated(added, page.name.Space)
				if err != nil {
					return err
				}
				if page.open == page.end {
					content = editorPatchXML(content, []editorXMLPatch{editorXMLContent(content, page, added)})
				} else {
					content = editorPatchXML(content, []editorXMLPatch{{page.close, page.close, added}})
				}
			}
		} else {
			page, err := parseEditorXMLContext(ctx, content)
			if err != nil {
				return err
			}
			if page.open == page.end {
				content = editorPatchXML(content, []editorXMLPatch{editorXMLContent(content, page, added)})
			} else {
				content = editorPatchXML(content, []editorXMLPatch{{page.close, page.close, added}})
			}
		}
		file := existing
		if file != "" && fileCounts[file] > 1 {
			file = ""
		}
		if file == "" {
			file = packageAvailableName(reader, reserved, e.packageName(path.Join("Annotations", "Page_"+e.pages[index].ID+".xml")))
		}
		reserved[file] = nil
		parts[file] = content
		if ref != nil {
			if file != existing {
				loc := ref.child("FileLoc")
				var value bytes.Buffer
				_ = xml.EscapeText(&value, []byte("/"+file))
				dataPatches = append(dataPatches, editorXMLContent(data, loc, value.Bytes()))
			}
		} else {
			entry, err := root.containerXML("Page", ofdAttrs{{Name: xml.Name{Local: "PageID"}, Value: e.pages[index].ID}}, root.textXML("FileLoc", "/"+file))
			if err != nil {
				return err
			}
			newEntries = append(newEntries, bytes.TrimPrefix(entry, []byte(xml.Header))...)
		}
	}
	if len(newEntries) > 0 {
		if root.open == root.end {
			dataPatches = append(dataPatches, editorXMLContent(data, root, newEntries))
		} else {
			dataPatches = append(dataPatches, editorXMLPatch{root.close, root.close, newEntries})
		}
	}
	if len(dataPatches) > 0 {
		data = editorPatchXML(data, dataPatches)
	}
	parts[name] = data
	if base.document.Annotations == "" {
		docName := reader.documentRoot
		docData, err := reader.readFileViewContext(ctx, docName)
		if err != nil {
			return err
		}
		doc, err := parseEditorXMLContext(ctx, docData)
		if err != nil {
			return err
		}
		position := doc.close
		for _, child := range doc.children {
			if slices.Contains([]string{"CustomTags", "Attachments", "Extensions"}, child.name.Local) {
				position = child.start
				break
			}
		}
		patch := editorXMLPatch{position, position, doc.textXML("Annotations", "/"+name)}
		if node := doc.child("Annotations"); node != nil {
			var value bytes.Buffer
			_ = xml.EscapeText(&value, []byte("/"+name))
			patch = editorXMLContent(docData, node, value.Bytes())
		}
		parts[docName] = editorPatchXML(docData, []editorXMLPatch{patch})
	}
	next := *base
	pages := maps.Clone(next.annotationPages)
	if pages == nil {
		pages = make(map[string]bool)
	}
	for _, index := range indexes {
		pages[e.pages[index].ID] = true
	}
	next.annotationPages = pages
	return e.commitAnnotationPartsModeScopedPagesContext(ctx, &next, parts, true, indexes)
}

// annotationFiles 获取仍被引用的注解文件，保留原文件中的未知页引用
// 返回: []string 文件路径
func (e *Editor) annotationFiles() []string {
	if e.source == nil || e.source.reader == nil {
		return nil
	}
	if !e.source.reader.annotIndexLoaded && e.source.document != nil && e.source.document.Annotations != "" {
		ctx := context.Background()
		if e.output != nil && e.output.ctx != nil {
			ctx = e.output.ctx
		}
		_ = e.source.reader.ensureAnnotationIndexContext(ctx)
	}
	if len(e.source.reader.annotationFiles) == 0 {
		return nil
	}
	removed := make(map[string]bool)
	e.source.forEachPage(func(id string, _ *editorSourcePage) bool {
		removed[editorResourceID(id)] = true
		return true
	})
	for id := range e.source.annotationPages {
		removed[editorResourceID(id)] = true
	}
	for _, page := range e.pages {
		delete(removed, editorResourceID(page.ID))
	}
	delete(removed, "")
	var files []string
	for name, pages := range e.source.reader.annotationFiles {
		for _, page := range pages {
			if !removed[editorResourceID(page)] {
				files = append(files, name)
				break
			}
		}
	}
	return files
}

// commitAnnotationParts 提交独立注解包快照，新建文档复用导入包基底
// 入参: base 原包, parts 修改的文件
// 返回: error 错误信息
func (e *Editor) commitAnnotationParts(base *editorSource, parts map[string][]byte) error {
	return e.commitAnnotationPartsContext(context.Background(), base, parts)
}

// commitAnnotationPartsContext 准备并增量提交包快照，避免每次写入全量复制与重建索引
// 入参: ctx 取消上下文, base 原包, parts 修改的文件
// 返回: error 结构、读取或取消错误
func (e *Editor) commitAnnotationPartsContext(ctx context.Context, base *editorSource, parts map[string][]byte) error {
	return e.commitAnnotationPartsModeScopedContext(ctx, base, parts, false, -1)
}

// commitAnnotationPartsModeContext 按追加或常规修改语义增量提交包快照并精准失效受影响缓存
// 入参: ctx 取消上下文, base 原包, parts 修改的文件, appendOnly 是否为不缩减原包引用的纯追加写入
// 返回: error 结构、读取或取消错误
func (e *Editor) commitAnnotationPartsModeContext(ctx context.Context, base *editorSource, parts map[string][]byte, appendOnly bool) error {
	return e.commitAnnotationPartsModeScopedContext(ctx, base, parts, appendOnly, -1)
}

// commitAnnotationPartsModeScopedContext 执行增量包快照提交并在scopedPage>=0时收敛脏页范围
// 入参: ctx 取消上下文, base 原包, parts 修改的文件, appendOnly 是否纯追加, scopedPage 单页索引
// 返回: error 结构、读取或取消错误
func (e *Editor) commitAnnotationPartsModeScopedContext(ctx context.Context, base *editorSource, parts map[string][]byte, appendOnly bool, scopedPage int) error {
	if scopedPage >= 0 {
		return e.commitAnnotationPartsModeScopedPagesContext(ctx, base, parts, appendOnly, []int{scopedPage})
	}
	return e.commitAnnotationPartsModeScopedPagesContext(ctx, base, parts, appendOnly, nil)
}

// commitAnnotationPartsModeScopedPagesContext 执行增量包快照提交并在满足局部页条件时收敛脏页范围
// 入参: ctx 取消上下文, base 原包, parts 修改的文件, appendOnly 是否纯追加, scopedPages 受影响页码列表
// 返回: error 结构、读取或取消错误
func (e *Editor) commitAnnotationPartsModeScopedPagesContext(ctx context.Context, base *editorSource, parts map[string][]byte, appendOnly bool, scopedPages []int) error {
	parts, err := base.reader.versionChanges(ctx, parts)
	if err != nil {
		return err
	}
	if !canCommitIncrementalParts(base, parts) {
		return e.commitAnnotationPartsFullContext(ctx, base, parts)
	}
	updates := make(map[string][]byte, len(parts))
	docPath := base.reader.resolvePackagePath(base.reader.documentRoot)
	versionPath := ""
	if base.reader.versionInfo != nil {
		versionPath = base.reader.resolvePackagePath(base.reader.versionInfo.Location)
	}
	annPath := ""
	if base.document.Annotations != "" {
		annPath = base.reader.resolvePackagePath(base.reader.ResPath(base.document.Annotations))
	}
	attPath := ""
	if strings.TrimSpace(base.document.Attachments.Path) != "" {
		attPath = base.reader.resolvePackagePath(base.reader.ResPath(base.document.Attachments.Path))
	}
	tagPath := ""
	if strings.TrimSpace(base.document.CustomTags.Path) != "" {
		tagPath = base.reader.resolvePackagePath(base.reader.ResPath(base.document.CustomTags.Path))
	}
	extPath := ""
	if strings.TrimSpace(base.document.Extensions.Path) != "" {
		extPath = base.reader.resolvePackagePath(base.reader.ResPath(base.document.Extensions.Path))
	}
	docResSet := make(map[string]bool, len(base.document.CommonData.PublicRes)+len(base.document.CommonData.DocumentRes))
	for _, res := range base.document.CommonData.PublicRes {
		docResSet[base.reader.resolvePackagePath(base.reader.ResPath(res))] = true
	}
	for _, res := range base.document.CommonData.DocumentRes {
		docResSet[base.reader.resolvePackagePath(base.reader.ResPath(res))] = true
	}
	docChanged, annChanged, attChanged, tagChanged, extChanged := false, false, false, false, false
	versionChanged, docResDirty, nonXMLDirty := false, false, false
	var dirtyResFiles []string
	var dirtyPageHeaders []string
	for name, data := range parts {
		if err := ctx.Err(); err != nil {
			return err
		}
		name = base.reader.resolvePackagePath(name)
		if !validPackagePath(name) {
			return fmt.Errorf("invalid package path: %q", name)
		}
		updates[name] = data
		if !strings.HasSuffix(strings.ToLower(name), ".xml") {
			nonXMLDirty = true
		}
		if name == docPath {
			docChanged = true
		}
		if versionPath != "" && name == versionPath {
			versionChanged = true
		}
		if annPath != "" && name == annPath {
			annChanged = true
		}
		if attPath != "" && name == attPath {
			attChanged = true
		}
		if tagPath != "" && name == tagPath {
			tagChanged = true
		}
		if extPath != "" && name == extPath {
			extChanged = true
		}
		if base.reader.resFileCache[name] != nil || base.reader.resourcesRead[name] {
			dirtyResFiles = append(dirtyResFiles, name)
		}
		if docResSet[name] {
			docResDirty = true
		}
		if _, isPage := base.reader.pageHeaderCache[name]; isPage {
			dirtyPageHeaders = append(dirtyPageHeaders, name)
		}
	}
	inPlace := base.reader == e.ownedReader && e.ownedOwner == e && e.transactionChanges == nil && e.ownedTx == nil && !docResDirty && !versionChanged
	var reader *Reader
	committed := false
	defer func() {
		if !committed && !inPlace && reader != nil {
			reader.releaseZipScratch()
		}
	}()
	var backups map[string]editorFileBackup
	var pageHeaderBackups map[string]editorPageHeaderBackup
	var resFileBackups map[string]editorResFileBackup
	prevDoc := base.reader.doc
	prevAnnFiles := base.reader.annotationFiles
	prevPageAnnFiles := base.reader.pageAnnotFiles
	prevAnnotLoaded := base.reader.annotIndexLoaded
	setupCopy := func() {
		files := maps.Clone(base.reader.files)
		if files == nil {
			files = make(map[string][]byte, len(updates))
		}
		deleted := maps.Clone(base.reader.deleted)
		for name, data := range updates {
			files[name] = data
			delete(deleted, name)
			delete(deleted, cleanPackagePath(name))
		}
		copied := base.reader.detachedCopy()
		copied.encHold = nil
		copied.files = files
		copied.deleted = deleted
		copied.fileNames = nil
		copied.runtime = e.runtime
		copied.pageHeaderCache = maps.Clone(base.reader.pageHeaderCache)
		for _, name := range dirtyPageHeaders {
			delete(copied.pageHeaderCache, name)
		}
		copied.resFileCache = maps.Clone(base.reader.resFileCache)
		for _, name := range dirtyResFiles {
			delete(copied.resFileCache, name)
		}
		reader = copied
	}
	if inPlace {
		reader = base.reader
		backups = make(map[string]editorFileBackup, len(updates))
		if reader.files == nil {
			reader.files = make(map[string][]byte, len(updates))
		}
		for name, data := range updates {
			oldData, existed := reader.files[name]
			clean := cleanPackagePath(name)
			wasDeleted := reader.deleted[name] || reader.deleted[clean]
			inFileNames := reader.fileNames != nil && reader.fileNames[name]
			inBase := !existed && !wasDeleted && reader.hasPackageFile(name)
			backups[name] = editorFileBackup{data: oldData, existed: existed, inBase: inBase, wasDeleted: wasDeleted, inFileNames: inFileNames}
			reader.files[name] = data
			delete(reader.deleted, name)
			delete(reader.deleted, clean)
			if reader.fileNames != nil {
				reader.fileNames[name] = true
			}
		}
		if len(dirtyPageHeaders) != 0 {
			pageHeaderBackups = make(map[string]editorPageHeaderBackup, len(dirtyPageHeaders))
			for _, name := range dirtyPageHeaders {
				hdr, existed := reader.pageHeaderCache[name]
				pageHeaderBackups[name] = editorPageHeaderBackup{content: hdr, existed: existed}
				delete(reader.pageHeaderCache, name)
			}
		}
		if len(dirtyResFiles) != 0 {
			resFileBackups = make(map[string]editorResFileBackup, len(dirtyResFiles))
			for _, name := range dirtyResFiles {
				parsed, existed := reader.resFileCache[name]
				resFileBackups[name] = editorResFileBackup{parsed: parsed, existed: existed}
				delete(reader.resFileCache, name)
			}
		}
	} else {
		setupCopy()
	}
	restoreInPlace := func() {
		if !inPlace {
			return
		}
		for name, backup := range backups {
			if backup.existed {
				reader.files[name] = backup.data
			} else {
				delete(reader.files, name)
				if backup.wasDeleted {
					if reader.deleted == nil {
						reader.deleted = make(map[string]bool)
					}
					reader.deleted[name] = true
				}
				if reader.fileNames != nil && !backup.inFileNames {
					delete(reader.fileNames, name)
				}
			}
		}
		for name, backup := range pageHeaderBackups {
			if backup.existed {
				reader.pageHeaderCache[name] = backup.content
			}
		}
		for name, backup := range resFileBackups {
			if backup.existed {
				reader.resFileCache[name] = backup.parsed
			}
		}
	}
	if versionChanged && base.reader.versionInfo != nil {
		oldInfo := base.reader.versionInfo
		updatedVersion, vErr := reader.readDocumentVersionContext(ctx, oldInfo.ID, oldInfo.Location)
		if vErr != nil {
			restoreInPlace()
			return vErr
		}
		updatedVersion.Index, updatedVersion.Current = oldInfo.Index, oldInfo.Current
		reader.versionInfo = &updatedVersion
		if updatedVersion.DocRoot != oldInfo.DocRoot {
			reader.documentRoot = updatedVersion.DocRoot
			reader.rootDir = path.Dir(updatedVersion.DocRoot)
			docChanged = true
		}
	}
	doc := base.document
	if docChanged {
		var docErr error
		doc, docErr = reader.parseDocumentOnlyContext(ctx)
		if docErr != nil {
			restoreInPlace()
			return docErr
		}
		if doc.Annotations != base.document.Annotations {
			annChanged = true
		}
		if doc.Extensions.Path != base.document.Extensions.Path {
			extChanged = true
		}
		if !slices.Equal(doc.CommonData.PublicRes, base.document.CommonData.PublicRes) || !slices.Equal(doc.CommonData.DocumentRes, base.document.CommonData.DocumentRes) {
			docResDirty = true
			if inPlace {
				restoreInPlace()
				inPlace = false
				backups = nil
				pageHeaderBackups = nil
				resFileBackups = nil
				setupCopy()
			}
		}
	} else if attChanged || tagChanged || extChanged {
		copied := *doc
		if attChanged {
			copied.Attachments.Attachment = nil
		}
		if tagChanged {
			copied.CustomTags.CustomTag = nil
		}
		if extChanged {
			copied.Extensions.Extension = nil
		}
		doc = &copied
	}
	if docResDirty {
		if err := reader.reloadDocumentResourcesContext(ctx, doc); err != nil {
			restoreInPlace()
			return err
		}
	} else if len(dirtyResFiles) != 0 {
		reader.imageCatalog = nil
		reader.resourceInfoCache = nil
		reader.sharedResourceList = nil
	}
	newAnnFiles, newPageAnnFiles := reader.annotationFiles, reader.pageAnnotFiles
	if annChanged {
		probe := reader.detachedCopy()
		defer probe.releaseZipScratch()
		probe.doc = doc
		probe.annotIndexLoaded = false
		probe.annotationFiles = nil
		probe.pageAnnotFiles = nil
		probe.pageAnnotCanon = nil
		_, _ = probe.annotationIndexContext(ctx, doc)
		if err := ctx.Err(); err != nil {
			restoreInPlace()
			return err
		}
		newAnnFiles, newPageAnnFiles = probe.annotationFiles, probe.pageAnnotFiles
	}
	if err := ctx.Err(); err != nil {
		restoreInPlace()
		return err
	}
	before, after := e.source, *base
	beforeResources := e.resources
	resources := beforeResources
	if before == nil {
		beforeResources = slices.Clone(beforeResources)
		resources = slices.Clone(beforeResources)
		for i := range resources {
			if err := ctx.Err(); err != nil {
				restoreInPlace()
				return err
			}
			resource := &resources[i]
			if resource.font != nil {
				resource.font = cloneEditorData(resource.font)
				if resource.name != "" {
					resource.font.FontFile = "/" + resource.name
				}
			}
			if resource.image != nil {
				resource.image = cloneEditorData(resource.image)
				if resource.name != "" {
					resource.image.MediaFile = "/" + resource.name
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		restoreInPlace()
		return err
	}
	reader.doc = doc
	reader.resourceInfoCache = nil
	reader.sharedResourceList = nil
	if docChanged || len(dirtyPageHeaders) != 0 || len(dirtyResFiles) != 0 {
		reader.imageCatalog = nil
	}
	if docChanged {
		reader.docPageIDs, reader.docPageIDsDoc, reader.docPageIDsLen = nil, nil, 0
	}
	if annChanged {
		reader.annotationFiles = newAnnFiles
		reader.pageAnnotFiles = newPageAnnFiles
		reader.pageAnnotCanon = nil
		reader.annots = nil
		reader.pageAnnotsLoaded = nil
		reader.annotCanon = nil
		reader.annotCanonLen = 0
		reader.annotIndexLoaded = true
	} else if len(reader.annots) != 0 || len(reader.pageAnnotsLoaded) != 0 {
		if !reader.annotIndexLoaded && doc != nil && doc.Annotations != "" {
			_ = reader.ensureAnnotationIndexContext(ctx)
		}
		var dirtyPages []string
		for name := range updates {
			if pages := reader.annotationFiles[name]; len(pages) > 0 {
				dirtyPages = append(dirtyPages, pages...)
			}
		}
		if len(dirtyPages) > 0 {
			if !inPlace {
				reader.annots = maps.Clone(reader.annots)
				reader.pageAnnotsLoaded = maps.Clone(reader.pageAnnotsLoaded)
			}
			for _, pageID := range dirtyPages {
				delete(reader.annots, pageID)
				delete(reader.pageAnnotsLoaded, pageID)
			}
			reader.annotCanon = nil
			reader.annotCanonLen = 0
		}
	}
	if docChanged || attChanged {
		after.attachmentIDs = nil
	}
	if docChanged || tagChanged {
		after.customTagCount = 0
		after.customTagCountReady = false
		after.richTextTagKnown = false
		after.richTextTagPath = ""
		after.richTextTagIndex = -1
		after.tableTagKnown = false
		after.tableTagPath = ""
		after.tableTagIndex = -1
	}
	fontsChanged := annotationPartsAffectFonts(ctx, base, prevDoc, doc, reader, inPlace, docChanged, versionChanged, docResDirty, dirtyResFiles, dirtyPageHeaders, backups, pageHeaderBackups, updates)
	fontCacheDirty := fontsChanged || nonXMLDirty
	if docResDirty || len(dirtyResFiles) != 0 || len(dirtyPageHeaders) != 0 {
		after.pageResLoaded = false
		after.pageResList = nil
	}
	if fontCacheDirty {
		e.resetFontCache()
	} else if !inPlace {
		e.fontRenderer = nil
	}
	if appendOnly {
		after.recordAppendOnlyFiles(updates)
	} else {
		after.mayShrinkResources = true
	}
	after.reader, after.document = reader, doc
	e.resources = resources
	e.source = &after
	e.ownedReader = reader
	committed = true
	e.ownedOwner = e
	e.ownedTx = e.transactionChanges
	e.syncPackageNameCache(before, &after)
	e.syncSourceFontIndexAfterCommit(before, &after, reader, updates, docChanged, annChanged, tagChanged, extChanged, versionChanged, docResDirty, len(dirtyResFiles) != 0, len(dirtyPageHeaders) != 0)
	fontsOverwritten := fontsChanged
	var consumed []string
	if !e.materializingPending {
		consumed = e.consumePendingFontsInPartsFast(updates)
	}
	if len(consumed) != 0 {
		fontsChanged = true
		if slices.Contains(consumed, "") {
			fontsOverwritten = true
		}
		if e.transactionConsumed != nil {
			*e.transactionConsumed = append(*e.transactionConsumed, consumed...)
		}
	}
	scope := EditorChanges{All: true, FontsChanged: fontsChanged, FontsOverwritten: fontsOverwritten}
	if !versionChanged && !fontsChanged && !docResDirty && !attChanged && !extChanged && len(dirtyResFiles) == 0 && len(dirtyPageHeaders) == 0 && !nonXMLDirty {
		if !docChanged && !annChanged && len(scopedPages) > 0 {
			if normalized, ok := normalizeScopedPages(scopedPages, len(e.pages)); ok {
				scope = EditorChanges{Pages: normalized}
			}
		} else if !tagChanged {
			nextAnnPath := ""
			if doc != nil && doc.Annotations != "" {
				nextAnnPath = reader.resolvePackagePath(reader.ResPath(doc.Annotations))
			}
			docOnlyAnnot := !docChanged || docOnlyAnnotationPathChanged(base.document, doc)
			if inferred, ok := inferAnnotationScopedPages(e.pages, updates, docPath, docOnlyAnnot, annPath, nextAnnPath, prevAnnFiles, newAnnFiles, prevPageAnnFiles, newPageAnnFiles); ok {
				if len(scopedPages) > 0 {
					merged := append(append([]int(nil), inferred...), scopedPages...)
					if normalized, valid := normalizeScopedPages(merged, len(e.pages)); valid {
						inferred = normalized
					}
				}
				scope = EditorChanges{Pages: inferred}
			}
		}
	}
	if change := e.recordChangeScope(scope); change != nil {
		if len(consumed) != 0 {
			change.consumedFonts = append(change.consumedFonts, consumed...)
		}
		if inPlace {
			change.undo = func(e *Editor) {
				for name, backup := range backups {
					if backup.existed {
						reader.files[name] = backup.data
					} else {
						delete(reader.files, name)
						if backup.wasDeleted {
							if reader.deleted == nil {
								reader.deleted = make(map[string]bool)
							}
							reader.deleted[name] = true
						}
						if reader.fileNames != nil && !backup.inFileNames {
							delete(reader.fileNames, name)
						}
					}
				}
				for name, backup := range pageHeaderBackups {
					if backup.existed {
						reader.pageHeaderCache[name] = backup.content
					}
				}
				for name, backup := range resFileBackups {
					if backup.existed {
						reader.resFileCache[name] = backup.parsed
					}
				}
				reader.doc = prevDoc
				if extChanged && prevDoc != nil && strings.TrimSpace(prevDoc.Extensions.Path) != "" {
					prevDoc.Extensions.Extension = nil
				}
				reader.resourceInfoCache = nil
				reader.sharedResourceList = nil
				if docChanged || len(pageHeaderBackups) != 0 || len(resFileBackups) != 0 {
					reader.imageCatalog = nil
				}
				reader.docPageIDs, reader.docPageIDsDoc, reader.docPageIDsLen = nil, nil, 0
				reader.annotationFiles = prevAnnFiles
				reader.pageAnnotFiles = prevPageAnnFiles
				reader.pageAnnotCanon = nil
				reader.annots = nil
				reader.pageAnnotsLoaded = nil
				reader.annotCanon = nil
				reader.annotCanonLen = 0
				reader.annotIndexLoaded = prevAnnotLoaded
				if fontCacheDirty || len(resFileBackups) != 0 {
					e.resetFontCache()
				}
				if before == nil {
					e.resources = restoreBaseResources(e.resources, beforeResources)
				}
				e.source = before
				e.invalidateSourceFontCache(false)
				e.alignSourceRuntime()
			}
			change.redo = func(e *Editor) {
				for name, data := range updates {
					reader.files[name] = data
					delete(reader.deleted, name)
					delete(reader.deleted, cleanPackagePath(name))
					reader.ensureFileNames()[name] = true
				}
				for name := range pageHeaderBackups {
					delete(reader.pageHeaderCache, name)
				}
				for name := range resFileBackups {
					delete(reader.resFileCache, name)
				}
				reader.doc = doc
				if extChanged && doc != nil && strings.TrimSpace(doc.Extensions.Path) != "" {
					doc.Extensions.Extension = nil
				}
				reader.resourceInfoCache = nil
				reader.sharedResourceList = nil
				if docChanged || len(pageHeaderBackups) != 0 || len(resFileBackups) != 0 {
					reader.imageCatalog = nil
				}
				reader.docPageIDs, reader.docPageIDsDoc, reader.docPageIDsLen = nil, nil, 0
				reader.annotationFiles = newAnnFiles
				reader.pageAnnotFiles = newPageAnnFiles
				reader.pageAnnotCanon = nil
				reader.annots = nil
				reader.pageAnnotsLoaded = nil
				reader.annotCanon = nil
				reader.annotCanonLen = 0
				if annChanged {
					reader.annotIndexLoaded = true
				}
				if fontCacheDirty || len(resFileBackups) != 0 {
					e.resetFontCache()
				}
				if before == nil {
					e.resources = restoreBaseResources(e.resources, resources)
				}
				e.source = &after
				e.invalidateSourceFontCache(false)
				e.alignSourceRuntime()
			}
		} else {
			change.undo = func(e *Editor) {
				if before == nil {
					e.resources = restoreBaseResources(e.resources, beforeResources)
				}
				e.source = before
				e.invalidateSourceFontCache(false)
				if fontCacheDirty {
					e.resetFontCache()
				} else {
					e.fontRenderer = nil
				}
				e.alignSourceRuntime()
			}
			change.redo = func(e *Editor) {
				if before == nil {
					e.resources = restoreBaseResources(e.resources, resources)
				}
				e.source = &after
				e.invalidateSourceFontCache(false)
				if fontCacheDirty {
					e.resetFontCache()
				} else {
					e.fontRenderer = nil
				}
				e.alignSourceRuntime()
			}
		}
	}
	return nil
}

// alignSourceRuntime 在撤销或重做恢复源快照后对齐共享运行时策略
func (e *Editor) alignSourceRuntime() {
	if e.source == nil || e.source.reader == nil || e.source.reader.runtime == e.runtime {
		return
	}
	if e.source.reader == e.ownedReader {
		e.source.reader.runtime = e.runtime
		e.source.reader.pageContents = newRenderCache[pageContentKey, PageContent](e.runtime, 16<<20)
		e.source.reader.stampSealCache = newStampSealCache(e.runtime)
		return
	}
	source := *e.source
	source.reader = cloneEditorReader(source.reader)
	source.reader.runtime = e.runtime
	source.reader.pageContents = newRenderCache[pageContentKey, PageContent](e.runtime, 16<<20)
	source.reader.stampSealCache = newStampSealCache(e.runtime)
	e.source = &source
}

// commitAnnotationPartsFullContext 完整重建包快照与索引，用于根入口或资源索引变更时的回退路径
// 入参: ctx 取消上下文, base 原包, parts 修改的文件
// 返回: error 结构、读取或取消错误
func (e *Editor) commitAnnotationPartsFullContext(ctx context.Context, base *editorSource, parts map[string][]byte) error {
	files := maps.Clone(base.reader.files)
	if files == nil {
		files = make(map[string][]byte)
	}
	updates := make(map[string][]byte, len(parts))
	for name, data := range parts {
		if err := ctx.Err(); err != nil {
			return err
		}
		name = base.reader.resolvePackagePath(name)
		if !validPackagePath(name) {
			return fmt.Errorf("invalid package path: %q", name)
		}
		files[name] = data
		updates[name] = data
	}
	deleted := maps.Clone(base.reader.currentDeleted())
	for name := range updates {
		delete(deleted, name)
		delete(deleted, cleanPackagePath(name))
	}
	reader := &Reader{zip: base.reader.zip, fastZip: base.reader.fastZip, encrypted: base.reader.encryptedSource(), sourceFile: base.reader.sourceFile, files: files, deleted: deleted, encryption: base.reader.encryption, documentIndex: base.reader.documentIndex, selectedVersion: base.reader.selectedVersion, pageContents: base.reader.pageContents, runtime: e.runtime, compatibility: base.reader.compatibility}
	committed := false
	defer func() {
		if !committed {
			reader.releaseZipScratch()
		}
	}()
	if err := reader.initRootContext(ctx); err != nil {
		return err
	}
	doc, err := reader.docStructureContext(ctx)
	if err != nil {
		return err
	}
	_, _ = reader.annotationIndexContext(ctx, doc)
	if err := ctx.Err(); err != nil {
		return err
	}
	reader.annotIndexLoaded = true
	before, after := e.source, *base
	after.reader, after.document = reader, doc
	after.attachmentIDs = nil
	after.customTagCount = 0
	after.customTagCountReady = false
	after.pageResLoaded = false
	after.pageResList = nil
	after.richTextTagKnown = false
	after.richTextTagPath = ""
	after.richTextTagIndex = -1
	after.tableTagKnown = false
	after.tableTagPath = ""
	after.tableTagIndex = -1
	after.mayShrinkResources = true
	beforeResources := e.resources
	resources := beforeResources
	if before == nil {
		beforeResources = slices.Clone(beforeResources)
		resources = slices.Clone(beforeResources)
		for i := range resources {
			if err := ctx.Err(); err != nil {
				return err
			}
			resource := &resources[i]
			if resource.font != nil {
				resource.font = cloneEditorData(resource.font)
				if resource.name != "" {
					resource.font.FontFile = "/" + resource.name
				}
			}
			if resource.image != nil {
				resource.image = cloneEditorData(resource.image)
				if resource.name != "" {
					resource.image.MediaFile = "/" + resource.name
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	e.resources = resources
	e.source = &after
	committed = true
	e.resetFontCache()
	e.ownedReader = reader
	e.ownedOwner = e
	e.ownedTx = e.transactionChanges
	e.syncPackageNameCache(before, &after)
	e.invalidateSourceFontCache(false)
	fontsChanged := before == nil || !sameEditorSourceFonts(before, &after)
	if !fontsChanged && len(updates) != 0 {
		ofdPath := reader.resolvePackagePath("OFD.xml")
		for name := range updates {
			if name == ofdPath || strings.EqualFold(name, "OFD.xml") {
				fontsChanged = true
				break
			}
		}
		if !fontsChanged && !sameEditorSourceFonts(base, &after) {
			fontsChanged = true
		}
		if !fontsChanged {
			docPath := base.reader.resolvePackagePath(base.reader.documentRoot)
			newDocPath := reader.resolvePackagePath(reader.documentRoot)
			_, docChanged := updates[docPath]
			if !docChanged && newDocPath != docPath {
				docChanged = true
			}
			versionChanged := false
			if base.reader.versionInfo != nil {
				_, versionChanged = updates[base.reader.resolvePackagePath(base.reader.versionInfo.Location)]
			}
			prevDoc := base.document
			if prevDoc == nil {
				prevDoc = base.reader.doc
			}
			docResDirty := false
			if prevDoc != nil {
				for _, res := range prevDoc.CommonData.PublicRes {
					if _, hit := updates[base.reader.resolvePackagePath(base.reader.ResPath(res))]; hit {
						docResDirty = true
						break
					}
				}
				if !docResDirty {
					for _, res := range prevDoc.CommonData.DocumentRes {
						if _, hit := updates[base.reader.resolvePackagePath(base.reader.ResPath(res))]; hit {
							docResDirty = true
							break
						}
					}
				}
			}
			var dirtyResFiles, dirtyPageHeaders []string
			for name := range updates {
				if base.reader.resFileCache[name] != nil || base.reader.resourcesRead[name] {
					dirtyResFiles = append(dirtyResFiles, name)
				}
				if _, isPage := base.reader.pageHeaderCache[name]; isPage {
					dirtyPageHeaders = append(dirtyPageHeaders, name)
				}
			}
			fontsChanged = annotationPartsAffectFonts(ctx, base, prevDoc, doc, reader, false, docChanged, versionChanged, docResDirty, dirtyResFiles, dirtyPageHeaders, nil, nil, updates)
		}
	}
	fontsOverwritten := fontsChanged
	var consumed []string
	if !e.materializingPending {
		consumed = e.consumePendingFontsInPartsFast(updates)
	}
	if len(consumed) != 0 {
		fontsChanged = true
		if slices.Contains(consumed, "") {
			fontsOverwritten = true
		}
		if e.transactionConsumed != nil {
			*e.transactionConsumed = append(*e.transactionConsumed, consumed...)
		}
	}
	if change := e.recordChangeScope(EditorChanges{All: true, FontsChanged: fontsChanged, FontsOverwritten: fontsOverwritten}); change != nil {
		if len(consumed) != 0 {
			change.consumedFonts = append(change.consumedFonts, consumed...)
		}
		change.undo = func(e *Editor) {
			if before == nil {
				e.resources = restoreBaseResources(e.resources, beforeResources)
			}
			e.source = before
			e.invalidateSourceFontCache(false)
			e.resetFontCache()
			e.alignSourceRuntime()
		}
		change.redo = func(e *Editor) {
			if before == nil {
				e.resources = restoreBaseResources(e.resources, resources)
			}
			e.source = &after
			e.invalidateSourceFontCache(false)
			e.resetFontCache()
			e.alignSourceRuntime()
		}
	}
	return nil
}

// annotationScope 将注解外观作为内部编辑根容器，保留标准页块结构和坐标约定
// 入参: page 页面索引, path 注解内部路径
// 返回: *Reader 预览, *Renderer 度量器, *editorCompositeNode 根, []*editorCompositeNode 成员, error 错误信息
func (e *Editor) annotationScope(page int, path ObjectPath) (*Reader, *Renderer, *editorCompositeNode, []*editorCompositeNode, error) {
	defer e.bindPageIndex(page)()
	data, err := e.annotationXML(page, path.Annotation)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	annotation, err := parseEditorXML(data)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	appearance := annotation.child("Appearance")
	if appearance == nil {
		return nil, nil, nil, nil, fmt.Errorf("annotation has no appearance")
	}
	data, err = editorXMLStandalone(data[appearance.start:appearance.end], appearance)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	root, err := newEditorCompositeNode(data)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	root.pageID = e.pages[page].ID
	root.setStates(e.source.annotationStates[e.pages[page].ID+"/"+editorResourceID(path.Annotation)])
	reader, err := e.reader(nil)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	content, err := reader.PageContentByIndex(page)
	if err != nil {
		reader.Close()
		return nil, nil, nil, nil, err
	}
	renderer := e.newRenderer(reader)
	renderer.bindPageResources(content)
	root.parent, root.visible, root.boundaryInCTM = IdentityMatrix(), true, true
	scope := root
	for depth := 0; ; depth++ {
		members, loadErr := e.compositeMembers(scope, reader, renderer, make(map[string]bool))
		if loadErr != nil {
			err = loadErr
			break
		}
		if depth == len(path.Children) {
			for i, member := range members {
				member.index = i
			}
			return reader, renderer, root, members, nil
		}
		i := path.Children[depth]
		if i < 0 || i >= len(members) {
			err = fmt.Errorf("annotation member index %d out of range", i)
			break
		}
		scope = members[i]
	}
	reader.Close()
	return nil, nil, nil, nil, err
}

// writeAnnotationScope 只替换外观片段并保存会话排版状态，不改写注解元数据和动作
// 入参: page 页面索引, id 注解标识, data 外观XML, states 内部编辑状态
// 返回: error 错误信息
func (e *Editor) writeAnnotationScope(page int, id string, data []byte, states map[string]editorCompositeState) error {
	if page < 0 || page >= len(e.pages) {
		return fmt.Errorf("page index %d out of range", page)
	}
	key := editorResourceID(id)
	if key == "" {
		return fmt.Errorf("missing or duplicate annotation ID %q", id)
	}
	if e.source == nil || e.source.document.Annotations == "" {
		return fmt.Errorf("page has no annotations")
	}
	reader := e.source.reader
	name, err := editorPageLocation(reader, nil, "", "/"+reader.ResPath(e.source.document.Annotations))
	if err != nil {
		return err
	}
	indexData, err := reader.readFile(name)
	if err != nil {
		return err
	}
	root, err := parseEditorXML(indexData)
	if err != nil {
		return err
	}
	parts := make(map[string][]byte)
	var patches []editorXMLPatch
	found := false
	pageID := editorResourceID(e.pages[page].ID)
	for _, ref := range root.children {
		if !ref.matchesOFD("Page") || pageID == "" || editorResourceID(ref.attr("PageID")) != pageID {
			continue
		}
		loc := ref.child("FileLoc")
		if loc == nil {
			return fmt.Errorf("annotation page has no FileLoc")
		}
		file, err := editorPageLocation(reader, nil, name, strings.TrimSpace(editorImportText(indexData, loc)))
		if err != nil {
			return err
		}
		content, err := reader.readFile(file)
		if err != nil {
			return err
		}
		pageNode, err := parseEditorXML(content)
		if err != nil {
			return err
		}
		var changes []editorXMLPatch
		for _, node := range pageNode.children {
			if !node.matchesOFD("Annot") || editorResourceID(node.attr("ID")) != key {
				continue
			}
			if found {
				return fmt.Errorf("ambiguous annotation ID %q", key)
			}
			found = true
			fragment, err := editorXMLStandalone(content[node.start:node.end], node)
			if err != nil {
				return err
			}
			annotRoot, err := parseEditorXML(fragment)
			if err != nil {
				return err
			}
			appearance := annotRoot.child("Appearance")
			if appearance == nil {
				return fmt.Errorf("annotation %q has no appearance", id)
			}
			value, err := editorAnnotationDate(editorPatchXML(fragment, []editorXMLPatch{{appearance.start, appearance.end, bytes.TrimPrefix(data, []byte(xml.Header))}}))
			if err != nil {
				return err
			}
			if !bytes.Equal(value, content[node.start:node.end]) {
				changes = append(changes, editorXMLPatch{node.start, node.end, value})
			}
		}
		if len(changes) == 0 {
			continue
		}
		sharedFile := false
		for _, other := range root.children {
			if other == ref || !other.matchesOFD("Page") || other.child("FileLoc") == nil {
				continue
			}
			shared, err := editorPageLocation(reader, nil, name, strings.TrimSpace(editorImportText(indexData, other.child("FileLoc"))))
			if err == nil && shared == file {
				sharedFile = true
				break
			}
		}
		if sharedFile {
			file = packageAvailableName(reader, parts, e.packageName(path.Join("Annotations", "Page_"+e.pages[page].ID+".xml")))
			var escaped bytes.Buffer
			_ = xml.EscapeText(&escaped, []byte("/"+file))
			patches = append(patches, editorXMLContent(indexData, loc, escaped.Bytes()))
		}
		parts[file] = editorPatchXML(content, changes)
	}
	if !found {
		return fmt.Errorf("annotation %q not found", id)
	}
	if len(patches) != 0 {
		parts[name] = editorPatchXML(indexData, patches)
	}
	stateKey := e.pages[page].ID + "/" + key
	var existing map[string]editorCompositeState
	if e.source != nil {
		existing = e.source.annotationStates[stateKey]
	}
	if len(parts) == 0 {
		if len(existing) == 0 && len(states) == 0 || compositeStatesMapEqual(existing, states) {
			return nil
		}
		before := e.source
		after := *before
		statesByID := maps.Clone(after.annotationStates)
		if statesByID == nil {
			statesByID = make(map[string]map[string]editorCompositeState)
		}
		if len(states) == 0 {
			delete(statesByID, stateKey)
		} else {
			statesByID[stateKey] = maps.Clone(states)
		}
		after.annotationStates = statesByID
		e.source = &after
		if change := e.recordChange(page); change != nil {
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
	base, err := e.annotationStructureSource(page, map[string]bool{key: true})
	if err != nil {
		return err
	}
	next := *base
	statesByID := maps.Clone(next.annotationStates)
	if statesByID == nil {
		statesByID = make(map[string]map[string]editorCompositeState)
	}
	if len(states) == 0 {
		delete(statesByID, stateKey)
	} else {
		statesByID[stateKey] = maps.Clone(states)
	}
	next.annotationStates = statesByID
	return e.commitAnnotationPartsModeScopedPagesContext(context.Background(), &next, parts, false, []int{page})
}

// consumePendingFontsInPartsFast 优先通过零分配UTF-8字节扫描消费待处理字体引用，复杂XML自动回退标准解码
// 入参: parts 待提交包文件映射
// 返回: []string 本次消费的字体规范键
func (e *Editor) consumePendingFontsInPartsFast(parts map[string][]byte) []string {
	if len(e.pendingFonts) == 0 || len(parts) == 0 {
		return nil
	}
	var consumed []string
	if e.pendingFonts[""] {
		delete(e.pendingFonts, "")
		consumed = append(consumed, "")
	}
	if len(e.pendingFonts) == 0 {
		return consumed
	}
	for _, data := range parts {
		if len(e.pendingFonts) == 0 {
			break
		}
		if fastXMLMaySkipPendingFonts(data) {
			continue
		}
		if scanFastOFDPendingFontRefs(data, e.pendingFonts, &consumed) {
			continue
		}
		refs, err := editorResourceReferences(data)
		if err != nil {
			continue
		}
		for _, ref := range refs {
			key := editorResourceID(ref)
			if key == "" {
				key = ref
			}
			if e.pendingFonts[key] {
				delete(e.pendingFonts, key)
				consumed = append(consumed, key)
			}
		}
	}
	return consumed
}

// addAuxiliaryStructureXMLBatch 批量提交无图元引用的自产PDF辅助标引XML，消除逐条O(N^2)索引重写与文件命名扫描
// 入参: ctx 取消上下文, tag 共享标引入口元数据, datas 独立辅助XML数据列表
// 返回: error 校验、提交或取消错误
func (e *Editor) addAuxiliaryStructureXMLBatch(ctx context.Context, tag CustomTag, datas [][]byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(datas) == 0 {
		return nil
	}
	if len(datas) == 1 {
		_, err := e.addValidatedStructureXML(ctx, tag, datas[0], nil)
		return err
	}
	if strings.TrimSpace(tag.NameSpace) == "" && strings.TrimSpace(tag.TypeID) == "" || tag.FileLoc != "" {
		return fmt.Errorf("custom tag requires NameSpace or TypeID and an automatically assigned FileLoc")
	}
	if !structureXMLText(tag.TypeID) || !structureXMLText(tag.NameSpace) || !structureXMLText(tag.SchemaLoc) {
		return fmt.Errorf("invalid custom tag metadata")
	}
	base := e.source
	var err error
	if base == nil {
		base, err = e.importBaseContext(ctx)
		if err != nil {
			return err
		}
	}
	if tag.SchemaLoc != "" {
		name := base.reader.ResPath(tag.SchemaLoc)
		if _, err := base.reader.readFileViewContext(ctx, name); err != nil {
			return err
		}
		tag.SchemaLoc = "/" + name
	}
	reader := base.reader
	resUsed := make(map[string]struct{}, len(e.resources))
	for _, resource := range e.resources {
		resUsed[resource.name] = struct{}{}
	}
	tagTemplate := path.Join(e.packageDirectory(), "Tags/Tag.xml")
	tagBase, tagExt := strings.TrimSuffix(tagTemplate, path.Ext(tagTemplate)), path.Ext(tagTemplate)
	tagPaths := make([]string, len(datas))
	parts := make(map[string][]byte, len(datas)+2)
	nextIdx := 0
	for i, data := range datas {
		if err := ctx.Err(); err != nil {
			return err
		}
		for {
			candidate := tagTemplate
			if nextIdx != 0 {
				candidate = tagBase + "_" + strconv.Itoa(nextIdx) + tagExt
			}
			nextIdx++
			if reader.hasPackageFile(candidate) {
				continue
			}
			if _, used := resUsed[candidate]; used {
				continue
			}
			tagPaths[i] = candidate
			parts[candidate] = data
			break
		}
	}
	var typeAttrBuf, nsAttrBuf, schemaBuf bytes.Buffer
	if tag.TypeID != "" {
		typeAttrBuf.WriteString(` TypeID="`)
		_ = xml.EscapeText(&typeAttrBuf, []byte(tag.TypeID))
		typeAttrBuf.WriteByte('"')
	}
	if tag.NameSpace != "" {
		nsAttrBuf.WriteString(` NameSpace="`)
		_ = xml.EscapeText(&nsAttrBuf, []byte(tag.NameSpace))
		nsAttrBuf.WriteByte('"')
	}
	if tag.SchemaLoc != "" {
		schemaBuf.WriteString(`<ofd:SchemaLoc>`)
		_ = xml.EscapeText(&schemaBuf, []byte(tag.SchemaLoc))
		schemaBuf.WriteString(`</ofd:SchemaLoc>`)
	}
	entryPrefix := `<ofd:CustomTag` + typeAttrBuf.String() + nsAttrBuf.String() + `>` + schemaBuf.String() + `<ofd:FileLoc>/`
	entrySuffix := `</ofd:FileLoc></ofd:CustomTag>`
	var entriesBuf bytes.Buffer
	entriesBuf.Grow(len(datas) * (len(entryPrefix) + len(tagTemplate) + 8 + len(entrySuffix)))
	for _, p := range tagPaths {
		entriesBuf.WriteString(entryPrefix)
		_ = xml.EscapeText(&entriesBuf, []byte(p))
		entriesBuf.WriteString(entrySuffix)
	}
	entriesBytes := entriesBuf.Bytes()
	startIdx := 0
	committedFast := false
	if base.document.CustomTags.Path != "" && base.customTagCountReady {
		indexName := reader.ResPath(base.document.CustomTags.Path)
		if existing, readErr := reader.readFileViewContext(ctx, indexName); readErr == nil {
			if patched, ok := appendOFDXMLBeforeClosing(existing, "CustomTags", entriesBytes); ok {
				startIdx = base.customTagCount
				parts[indexName] = patched
				committedFast = true
			}
		}
	}
	if !committedFast {
		name, index, container, existingEntries, err := editorStructureIndexContext(ctx, base, nil)
		if err != nil {
			return err
		}
		startIdx = len(existingEntries)
		if container.name.Space == ofdNamespace2016 {
			if patched, ok := appendOFDXMLBeforeClosing(index, "CustomTags", entriesBytes); ok {
				parts[name] = patched
			} else if container.open == container.end {
				parts[name] = editorPatchXML(index, []editorXMLPatch{editorXMLContent(index, container, entriesBytes)})
			} else {
				parts[name] = editorPatchXML(index, []editorXMLPatch{{container.close, container.close, entriesBytes}})
			}
		} else {
			var fallbackEntries []byte
			var attrs ofdAttrs
			attrs.add("TypeID", tag.TypeID)
			attrs.add("NameSpace", tag.NameSpace)
			for _, p := range tagPaths {
				var content []byte
				if tag.SchemaLoc != "" {
					content = append(content, container.textXML("SchemaLoc", tag.SchemaLoc)...)
				}
				content = append(content, container.textXML("FileLoc", "/"+p)...)
				entry, encErr := container.containerXML("CustomTag", attrs, content)
				if encErr != nil {
					return encErr
				}
				fallbackEntries = append(fallbackEntries, entry...)
			}
			if container.open == container.end {
				parts[name] = editorPatchXML(index, []editorXMLPatch{editorXMLContent(index, container, fallbackEntries)})
			} else {
				parts[name] = editorPatchXML(index, []editorXMLPatch{{container.close, container.close, fallbackEntries}})
			}
		}
		if base.document.CustomTags.Path == "" && name != reader.documentRoot {
			docName := reader.documentRoot
			docData, err := reader.readFileViewContext(ctx, docName)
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
	}
	if err := e.commitStructurePartsContext(ctx, base, parts, nil, startIdx, false); err != nil {
		return err
	}
	if e.source != nil {
		prev := e.source
		updated := *prev
		if len(e.structureRemaps) != 0 && len(datas) > 1 {
			updated.structureStarts = maps.Clone(prev.structureStarts)
			if updated.structureStarts == nil {
				updated.structureStarts = make(map[int]map[string]int, len(datas))
			}
			starts := e.structureRemapStarts()
			for i := 1; i < len(datas); i++ {
				updated.structureStarts[startIdx+i] = maps.Clone(starts)
			}
		}
		updated.customTagCount = startIdx + len(datas)
		updated.customTagCountReady = true
		e.source = &updated
		e.syncPackageNameCache(prev, &updated)
		e.syncSourceFontIndexPointer(prev, &updated)
	}
	return nil
}

// addValidatedStructureXML 提交已完成对象存在性校验的自产结构标引XML，跳过整包快照重建与重复扫描
// 入参: ctx 取消上下文, tag 标引入口, data 独立结构XML数据, objects 已验证的页级图元引用集合
// 返回: int 标引索引, error 校验、提交或取消错误
func (e *Editor) addValidatedStructureXML(ctx context.Context, tag CustomTag, data []byte, objects map[string]map[string]bool) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if strings.TrimSpace(tag.NameSpace) == "" && strings.TrimSpace(tag.TypeID) == "" || tag.FileLoc != "" {
		return 0, fmt.Errorf("custom tag requires NameSpace or TypeID and an automatically assigned FileLoc")
	}
	if !structureXMLText(tag.TypeID) || !structureXMLText(tag.NameSpace) || !structureXMLText(tag.SchemaLoc) {
		return 0, fmt.Errorf("invalid custom tag metadata")
	}
	base := e.source
	var err error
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
						e.syncPackageNameCache(prev, &updated)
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
		e.syncPackageNameCache(prev, &updated)
		e.syncSourceFontIndexPointer(prev, &updated)
	}
	return len(entries), nil
}
