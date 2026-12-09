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
	"io"
	"strings"
)

// 包内引用分为无引用、原始数据及OFD结构文件
const (
	packageReferenceNone = iota
	packageReferenceData
	packageReferenceXML
)

// depFileRef 保存快速依赖扫描器收集的单条包内文件引用
type depFileRef struct {
	target string
	kind   int
}

// depElemFrame 保存快速依赖扫描器的元素栈帧与命名空间作用域
type depElemFrame struct {
	fullName []byte
	local    string
	space    string
	nsMark   int
	capture  bool
}

// packageReference 根据节点位置识别文件引用，不将签名摘要引用或扩展数据解释为结构依赖
// 入参: root 文件根节点, parent 父节点, name 当前节点, attribute 属性名称，空值表示节点文本
// 返回: int 引用类别
func packageReference(root, parent, name, attribute string) int {
	if attribute != "" {
		switch attribute {
		case "BaseLoc":
			switch {
			case root == "OFD" && parent == "Versions" && name == "Version",
				root == "Document" && parent == "Pages" && name == "Page",
				root == "Document" && parent == "CommonData" && name == "TemplatePage",
				root == "Signatures" && parent == "Signatures" && name == "Signature",
				root == "Res" && parent == "CompositeGraphicUnits" && name == "CompositeGraphicUnit":
				return packageReferenceXML
			}
		case "Link":
			if root == "Res" && name == "DrawParam" {
				return packageReferenceXML
			}
		case "Profile":
			if root == "Res" && name == "ColorSpace" {
				return packageReferenceData
			}
		}
		return packageReferenceNone
	}
	switch name {
	case "DocRoot":
		if root == "OFD" && parent == "DocBody" || root == "DocVersion" && parent == "DocVersion" {
			return packageReferenceXML
		}
	case "Signatures":
		if root == "OFD" && parent == "DocBody" {
			return packageReferenceXML
		}
	case "Cover":
		if root == "OFD" && parent == "DocInfo" {
			return packageReferenceData
		}
	case "PublicRes", "DocumentRes":
		if root == "Document" && parent == "CommonData" {
			return packageReferenceXML
		}
	case "PageRes":
		if root == "Page" && parent == "Page" {
			return packageReferenceXML
		}
	case "Annotations", "Attachments", "CustomTags", "Extensions":
		if root == "Document" && parent == "Document" {
			return packageReferenceXML
		}
	case "FileLoc":
		switch {
		case root == "Annotations" && parent == "Page":
			return packageReferenceXML
		case (root == "Attachments" || root == "Document") && parent == "Attachment", (root == "CustomTags" || root == "Document") && parent == "CustomTag":
			return packageReferenceData
		}
	case "File":
		if root == "DocVersion" && parent == "FileList" {
			return packageReferenceData
		}
	case "FontFile":
		if root == "Res" && parent == "Font" {
			return packageReferenceData
		}
	case "MediaFile":
		if root == "Res" && parent == "MultiMedia" {
			return packageReferenceData
		}
	case "Profile":
		if root == "Res" && parent == "ColorSpace" {
			return packageReferenceData
		}
	case "SignedValue":
		if root == "Signature" && parent == "Signature" {
			return packageReferenceData
		}
	case "BaseLoc":
		if root == "Signature" && parent == "Seal" {
			return packageReferenceData
		}
	case "SchemaLoc":
		if (root == "CustomTags" || root == "Document") && parent == "CustomTag" {
			return packageReferenceData
		}
	case "ExtendData":
		if parent == "Extension" {
			return packageReferenceData
		}
	}
	return packageReferenceNone
}

// documentFiles 汇总指定文档及版本依赖，共享结构只解析一次，不读取附件等原始数据
// 入参: ctx 取消Context, indexes 文档索引，为空时不扫描任何文档
// 返回: map[string]bool 包内文件路径, error 读取或取消错误
func (r *Reader) documentFiles(ctx context.Context, indexes ...int) (map[string]bool, error) {
	files, _, err := r.documentDependencies(ctx, indexes...)
	return files, err
}

// documentFilesScoped 汇总指定文档及版本依赖，在多文档共享签名列表中仅追踪归属指定文档的签名条目
// 入参: ctx 取消Context, indexes 文档索引，为空时不扫描任何文档
// 返回: map[string]bool 包内文件路径, error 读取或取消错误
func (r *Reader) documentFilesScoped(ctx context.Context, indexes ...int) (map[string]bool, error) {
	files, _, err := r.documentDependenciesScoped(ctx, true, indexes...)
	return files, err
}

// documentDependencies 合并指定入口的依赖图，区分结构文件与原始数据
// 入参: ctx 取消Context, indexes 文档索引，为空时返回空集合
// 返回: map[string]bool 全部依赖, map[string]bool 结构文件, error 读取或取消错误
func (r *Reader) documentDependencies(ctx context.Context, indexes ...int) (map[string]bool, map[string]bool, error) {
	return r.documentDependenciesScoped(ctx, false, indexes...)
}

// documentDependenciesScoped 合并指定入口的依赖图，可选按文档归属筛选共享签名列表条目
// 入参: ctx 取消Context, filterSharedSignatures 是否按归属筛选多文档共享签名列表, indexes 文档索引，为空时返回空集合
// 返回: map[string]bool 全部依赖, map[string]bool 结构文件, error 读取或取消错误
func (r *Reader) documentDependenciesScoped(ctx context.Context, filterSharedSignatures bool, indexes ...int) (map[string]bool, map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	selected := make(map[int]bool, len(indexes))
	for _, index := range indexes {
		if index < 0 || index >= r.DocumentCount() {
			return nil, nil, fmt.Errorf("document index out of range: %d", index)
		}
		selected[index] = true
	}
	selectedCount := len(selected)
	var queue []string
	seen := make(map[string]bool)
	queued := make(map[string]bool)
	structures := make(map[string]bool)
	if selectedCount == 0 {
		return seen, structures, ctx.Err()
	}
	add := func(name string, kind int) {
		name = r.resolvePackagePath(name)
		seen[name] = true
		if kind == packageReferenceXML && !queued[name] {
			queued[name] = true
			queue = append(queue, name)
		}
	}
	data, releaseOFD, err := r.readFileViewPooledContext(ctx, "OFD.xml")
	if err != nil {
		return nil, nil, err
	}
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		releaseOFD()
		return nil, nil, err
	}
	sigListOwners := make(map[string][]int)
	var collect func(*editorXML, int) error
	collect = func(node *editorXML, docIdx int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !node.matchesOFD(node.name.Local) {
			return nil
		}
		parent := node.parent.name.Local
		if kind := packageReference("OFD", parent, node.name.Local, ""); kind != packageReferenceNone {
			if value := strings.TrimSpace(editorImportText(data, node)); value != "" {
				target := resolveResourcePath("OFD.xml", "", value)
				add(target, kind)
				if filterSharedSignatures && parent == "DocBody" && node.name.Local == "Signatures" {
					if cleanTarget := r.resolvePackagePath(target); validPackagePath(cleanTarget) {
						sigListOwners[cleanTarget] = append(sigListOwners[cleanTarget], docIdx)
					}
				}
			}
		}
		for _, attr := range node.attrs {
			if attr.Name.Space != "" || strings.TrimSpace(attr.Value) == "" {
				continue
			}
			if kind := packageReference("OFD", parent, node.name.Local, attr.Name.Local); kind != packageReferenceNone {
				add(resolveResourcePath("OFD.xml", "", attr.Value), kind)
			}
		}
		for _, child := range node.children {
			if err := collect(child, docIdx); err != nil {
				return err
			}
		}
		return nil
	}
	index := 0
	for _, body := range root.children {
		if !body.matchesOFD("DocBody") {
			continue
		}
		if selected[index] {
			if err := collect(body, index); err != nil {
				releaseOFD()
				return nil, nil, err
			}
			delete(selected, index)
		}
		index++
	}
	releaseOFD()
	if len(selected) != 0 {
		return nil, nil, fmt.Errorf("document body not found")
	}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		actual := queue[0]
		queue = queue[1:]
		if !r.hasPackageFile(actual) {
			continue
		}
		structures[actual] = true
		cleanActual := cleanPackagePath(actual)
		if owners := sigListOwners[cleanActual]; filterSharedSignatures && len(owners) != 0 && r.ofd != nil && len(r.ofd.DocBody) > 1 && selectedCount < len(r.ofd.DocBody) {
			handled, scopeErr := r.addScopedSignatureListDependencies(ctx, cleanActual, owners, add)
			if scopeErr != nil {
				return nil, nil, scopeErr
			}
			if handled {
				continue
			}
		}
		if err := r.documentFileReferences(ctx, actual, false, add); err != nil {
			return nil, nil, err
		}
	}
	return seen, structures, ctx.Err()
}

// addScopedSignatureListDependencies 在多文档共享签名列表中仅将归属指定文档集合的签名描述加入依赖队列
// 入参: ctx 取消Context, listPath 规范化签名列表路径, owners 引用该列表的文档索引列表, add 接收引用路径及类别
// 返回: bool 是否已完成作用域筛选, error 读取或取消错误
func (r *Reader) addScopedSignatureListDependencies(ctx context.Context, listPath string, owners []int, add func(string, int)) (bool, error) {
	data, release, err := r.readFileViewPooledContext(ctx, listPath)
	if err != nil {
		return false, err
	}
	var list Signatures
	unmarshalErr := xml.Unmarshal(data, &list)
	release()
	if unmarshalErr != nil {
		return false, nil
	}
	if len(list.List) == 0 {
		return true, nil
	}
	allowed := make(map[[2]string]bool, len(list.List))
	for _, docIdx := range owners {
		view := r.deriveView(nil, docIdx, nil)
		view.fileIndex, view.fileNames, view.ofd = r.fileIndex, r.fileNames, r.ofd
		keys, scoped, err := view.currentDocumentSignatureKeys(ctx, listPath, list)
		if err != nil {
			return false, err
		}
		if !scoped {
			return false, nil
		}
		for key := range keys {
			allowed[key] = true
		}
	}
	for _, entry := range list.List {
		sigPath := cleanPackagePath(signatureRefPath(listPath, entry.BaseLoc))
		if validPackagePath(sigPath) && allowed[[2]string{entry.ID, sigPath}] {
			add(sigPath, packageReferenceXML)
		}
	}
	return true, ctx.Err()
}

// documentFileReferences 流式扫描结构文件，支持同一作用域内的未知命名空间
// 入参: ctx 取消Context, name 文件路径, rejectUnknown 是否拒绝无法识别的扩展节点, add 接收引用路径及类别
// 返回: error 读取或结构错误
func (r *Reader) documentFileReferences(ctx context.Context, name string, rejectUnknown bool, add func(string, int)) error {
	return r.scanDocumentFileReferences(ctx, name, rejectUnknown, add, nil, nil)
}

// scanDocumentFileReferences 流式扫描文件依赖，按需记录引用节点位置，不构建完整节点树
// 入参: ctx 取消Context, name 文件路径, rejectUnknown 是否拒绝未知扩展, add 接收依赖, record 接收引用位置，可为nil, inspect 检查节点，可为nil
// 返回: error 读取、结构或取消错误
func (r *Reader) scanDocumentFileReferences(ctx context.Context, name string, rejectUnknown bool, add func(string, int), record func(*editorXML, string, string), inspect func(xml.StartElement) error) error {
	if record == nil && inspect == nil {
		data, release, err := r.readFileViewPooledContext(ctx, name)
		if err != nil {
			return err
		}
		refs, handled, fastErr := scanDocumentFileReferencesFast(ctx, data, name, rejectUnknown)
		release()
		if fastErr != nil {
			return fastErr
		}
		if handled {
			for _, ref := range refs {
				add(ref.target, ref.kind)
			}
			return nil
		}
	}
	input, err := r.openFile(name)
	if err != nil {
		return err
	}
	defer input.Close()
	decoder := xml.NewDecoder(imageInput{ReadCloser: input, ctx: ctx})
	var stack []xml.Name
	var positions []*editorXML
	root, base := "", ""
	var text strings.Builder
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		start := int(decoder.InputOffset())
		token, err := decoder.Token()
		if err == io.EOF {
			if root == "" {
				return fmt.Errorf("empty document dependency: %s", name)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("document dependency %s: %w", name, err)
		}
		switch node := token.(type) {
		case xml.StartElement:
			if inspect != nil {
				if err := inspect(node); err != nil {
					return err
				}
			}
			parent := ""
			if len(stack) == 0 {
				if root != "" {
					return fmt.Errorf("multiple XML roots in %s", name)
				}
				root = node.Name.Local
			} else {
				owner := stack[len(stack)-1]
				parent = owner.Local
				if classifyOFDNamespace(node.Name.Space) == ofdXMLUnknown && node.Name.Space != owner.Space {
					if rejectUnknown {
						return fmt.Errorf("cannot determine document dependencies in %s", name)
					}
					if err := decoder.Skip(); err != nil {
						return err
					}
					continue
				}
			}
			if parent == "Extension" && node.Name.Local == "Data" {
				if err := decoder.Skip(); err != nil {
					return err
				}
				continue
			}
			var position *editorXML
			for _, attr := range node.Attr {
				if attr.Name.Space != "" || strings.TrimSpace(attr.Value) == "" {
					continue
				}
				if len(stack) == 0 && root == "Res" && attr.Name.Local == "BaseLoc" {
					base = attr.Value
				} else if kind := packageReference(root, parent, node.Name.Local, attr.Name.Local); kind != packageReferenceNone {
					target := resolveResourcePath(name, base, attr.Value)
					add(target, kind)
					if record != nil {
						if position == nil {
							position = &editorXML{name: node.Name, attrs: node.Attr, start: start, open: int(decoder.InputOffset())}
						}
						record(position, attr.Name.Local, target)
					}
				}
			}
			if record != nil {
				if position == nil && packageReference(root, parent, node.Name.Local, "") != packageReferenceNone {
					position = &editorXML{name: node.Name, attrs: node.Attr, start: start, open: int(decoder.InputOffset())}
				}
				positions = append(positions, position)
			}
			stack = append(stack, node.Name)
			text.Reset()
		case xml.CharData:
			if len(stack) >= 2 && packageReference(root, stack[len(stack)-2].Local, stack[len(stack)-1].Local, "") != packageReferenceNone {
				text.Write(node)
			}
		case xml.EndElement:
			var position *editorXML
			if record != nil {
				position = positions[len(positions)-1]
				if position != nil {
					position.close, position.end = start, int(decoder.InputOffset())
				}
				positions = positions[:len(positions)-1]
			}
			if len(stack) >= 2 {
				kind := packageReference(root, stack[len(stack)-2].Local, node.Name.Local, "")
				if value := strings.TrimSpace(text.String()); kind != packageReferenceNone && value != "" {
					target := resolveResourcePath(name, base, value)
					add(target, kind)
					if record != nil {
						record(position, "", target)
					}
				}
			}
			stack = stack[:len(stack)-1]
			text.Reset()
		}
	}
}

// depKnownLocalName 将已知OFD依赖节点名映射为编译期常量字符串，避免热路径堆分配
// 入参: b 本地标签名字节
// 返回: string 本地标签名，无需关注时返回空串
func depKnownLocalName(b []byte) string {
	switch string(b) {
	case "OFD":
		return "OFD"
	case "DocBody":
		return "DocBody"
	case "DocInfo":
		return "DocInfo"
	case "Versions":
		return "Versions"
	case "Version":
		return "Version"
	case "DocVersion":
		return "DocVersion"
	case "FileList":
		return "FileList"
	case "File":
		return "File"
	case "Document":
		return "Document"
	case "CommonData":
		return "CommonData"
	case "Pages":
		return "Pages"
	case "Page":
		return "Page"
	case "TemplatePage":
		return "TemplatePage"
	case "Res":
		return "Res"
	case "CompositeGraphicUnits":
		return "CompositeGraphicUnits"
	case "CompositeGraphicUnit":
		return "CompositeGraphicUnit"
	case "DrawParam":
		return "DrawParam"
	case "ColorSpace":
		return "ColorSpace"
	case "Font":
		return "Font"
	case "FontFile":
		return "FontFile"
	case "MultiMedia":
		return "MultiMedia"
	case "MediaFile":
		return "MediaFile"
	case "Profile":
		return "Profile"
	case "Signatures":
		return "Signatures"
	case "Signature":
		return "Signature"
	case "SignedValue":
		return "SignedValue"
	case "Seal":
		return "Seal"
	case "BaseLoc":
		return "BaseLoc"
	case "DocRoot":
		return "DocRoot"
	case "Cover":
		return "Cover"
	case "PublicRes":
		return "PublicRes"
	case "DocumentRes":
		return "DocumentRes"
	case "PageRes":
		return "PageRes"
	case "Annotations":
		return "Annotations"
	case "Attachments":
		return "Attachments"
	case "Attachment":
		return "Attachment"
	case "CustomTags":
		return "CustomTags"
	case "CustomTag":
		return "CustomTag"
	case "Extensions":
		return "Extensions"
	case "Extension":
		return "Extension"
	case "Data":
		return "Data"
	case "ExtendData":
		return "ExtendData"
	case "FileLoc":
		return "FileLoc"
	case "SchemaLoc":
		return "SchemaLoc"
	default:
		return ""
	}
}

// scanDocumentFileReferencesFast 使用单遍零回溯UTF-8字节扫描器提取包内结构依赖，遇未知编码或异常语法返回handled=false回退标准库
// 入参: ctx 取消Context, data 文件原始字节, name 文件包内路径, rejectUnknown 是否拒绝未知扩展命名空间
// 返回: []depFileRef 发现的依赖列表, bool 是否完成快速扫描, error 取消错误
func scanDocumentFileReferencesFast(ctx context.Context, data []byte, name string, rejectUnknown bool) ([]depFileRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if len(data) < 3 {
		return nil, false, nil
	}
	pos := 0
	if data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		pos = 3
	} else if data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0 {
		return nil, false, nil
	}
	s := fastDocScanner{ctx: ctx, data: data, pos: pos, ns: make([]fastXMLNSBinding, 0, 8)}
	var stack []depElemFrame
	var refs []depFileRef
	var text strings.Builder
	root, base := "", ""
	d := data
	n := len(d)
	for {
		s.steps++
		if s.steps&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
		}
		if len(stack) == 0 {
			s.skipWS()
			if s.pos >= n {
				if root == "" {
					return nil, false, nil
				}
				return refs, true, nil
			}
			if d[s.pos] != '<' {
				return nil, false, nil
			}
		} else {
			lt := bytes.IndexByte(d[s.pos:], '<')
			if lt < 0 {
				return nil, false, nil
			}
			if lt > 0 {
				chunk := d[s.pos : s.pos+lt]
				if stack[len(stack)-1].capture {
					decoded, ok := decodeXMLTextChunk(chunk)
					if !ok {
						return nil, false, nil
					}
					text.WriteString(decoded)
				} else if !validFastXMLCharData(chunk) {
					return nil, false, nil
				}
				s.pos += lt
			}
		}
		if s.pos+1 >= n {
			return nil, false, nil
		}
		next := d[s.pos+1]
		if next == '!' {
			if s.pos+4 <= n && d[s.pos+2] == '-' && d[s.pos+3] == '-' {
				s.pos += 4
				if !s.skipComment() {
					return nil, false, nil
				}
				continue
			}
			if len(stack) > 0 && s.pos+9 <= n && bytes.Equal(d[s.pos:s.pos+9], []byte("<![CDATA[")) {
				idx := bytes.Index(d[s.pos+9:], []byte("]]>"))
				if idx < 0 {
					return nil, false, nil
				}
				if stack[len(stack)-1].capture {
					text.Write(d[s.pos+9 : s.pos+9+idx])
				}
				s.pos += 9 + idx + 3
				continue
			}
			return nil, false, nil
		}
		if next == '?' {
			s.pos += 2
			if !s.skipPI() {
				return nil, false, nil
			}
			continue
		}
		if next == '/' {
			if len(stack) == 0 {
				return nil, false, nil
			}
			endStart := s.pos + 2
			gt := bytes.IndexByte(d[endStart:], '>')
			if gt < 0 {
				return nil, false, nil
			}
			endName := bytes.TrimRight(d[endStart:endStart+gt], " \t\r\n")
			top := stack[len(stack)-1]
			if !bytes.Equal(endName, top.fullName) {
				return nil, false, nil
			}
			s.pos = endStart + gt + 1
			if top.capture && len(stack) >= 2 {
				kind := packageReference(root, stack[len(stack)-2].local, top.local, "")
				if value := strings.TrimSpace(text.String()); kind != packageReferenceNone && value != "" {
					refs = append(refs, depFileRef{target: resolveResourcePath(name, base, value), kind: kind})
				}
			}
			s.popNS(top.nsMark)
			stack = stack[:len(stack)-1]
			text.Reset()
			continue
		}
		p := s.pos + 1
		if p >= n || !validFastXMLNameStart(d[p]) {
			return nil, false, nil
		}
		nameStart := p
		colon := -1
		for p < n {
			c := d[p]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
				break
			}
			if c == ':' {
				if colon >= 0 {
					return nil, false, nil
				}
				colon = p
			} else if c == '<' || c == '"' || c == '\'' || c == '=' || c < 0x20 {
				return nil, false, nil
			}
			p++
		}
		if p == nameStart || p >= n {
			return nil, false, nil
		}
		fullName := d[nameStart:p]
		var prefix, localBytes []byte
		if colon >= 0 {
			prefix = d[nameStart:colon]
			localBytes = d[colon+1 : p]
			if len(prefix) == 0 || len(localBytes) == 0 || !validFastXMLNameStart(localBytes[0]) {
				return nil, false, nil
			}
		} else {
			localBytes = fullName
		}
		nsMark := len(s.ns)
		var baseLocRaw, linkRaw, profileRaw []byte
		var hasBaseLoc, hasLink, hasProfile, selfEnd bool
		var seenAttrs [12][]byte
		seenCount := 0
		needSpace := false
		for {
			wsStart := p
			for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
				p++
			}
			if p >= n {
				return nil, false, nil
			}
			if d[p] == '>' {
				p++
				break
			}
			if d[p] == '/' {
				if p+1 >= n || d[p+1] != '>' {
					return nil, false, nil
				}
				selfEnd = true
				p += 2
				break
			}
			if needSpace && p == wsStart {
				return nil, false, nil
			}
			if !validFastXMLNameStart(d[p]) {
				return nil, false, nil
			}
			aStart := p
			aColon := -1
			for p < n {
				c := d[p]
				if c == '=' || c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
					break
				}
				if c == ':' {
					if aColon >= 0 {
						return nil, false, nil
					}
					aColon = p
				} else if c == '<' || c == '"' || c == '\'' || c < 0x20 {
					return nil, false, nil
				}
				p++
			}
			aEnd := p
			for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
				p++
			}
			if aEnd == aStart || p >= n || d[p] != '=' {
				return nil, false, nil
			}
			p++
			for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
				p++
			}
			if p >= n || (d[p] != '"' && d[p] != '\'') {
				return nil, false, nil
			}
			quote := d[p]
			p++
			vStart := p
			hasAmp := false
			for p < n && d[p] != quote {
				b := d[p]
				if b == '<' || b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
					return nil, false, nil
				}
				if b == '&' {
					hasAmp = true
				}
				p++
			}
			if p >= n {
				return nil, false, nil
			}
			val := d[vStart:p]
			p++
			needSpace = true
			fullAttr := d[aStart:aEnd]
			if seenCount >= len(seenAttrs) {
				return nil, false, nil
			}
			for i := 0; i < seenCount; i++ {
				if bytes.Equal(seenAttrs[i], fullAttr) {
					return nil, false, nil
				}
			}
			seenAttrs[seenCount] = fullAttr
			seenCount++
			if aColon >= 0 {
				aPrefix := d[aStart:aColon]
				aLocal := d[aColon+1 : aEnd]
				if len(aPrefix) == 0 || len(aLocal) == 0 || !validFastXMLNameStart(aLocal[0]) {
					return nil, false, nil
				}
				if len(aPrefix) == 5 && string(aPrefix) == "xmlns" {
					uri, ok := decodeXMLAttrValue(val)
					if !ok {
						return nil, false, nil
					}
					s.ns = append(s.ns, fastXMLNSBinding{prefix: string(aLocal), uri: uri})
					continue
				}
				if len(aPrefix) != 3 || aPrefix[0] != 'x' || aPrefix[1] != 'm' || aPrefix[2] != 'l' {
					return nil, false, nil
				}
				if hasAmp {
					if _, ok := decodeXMLAttrValue(val); !ok {
						return nil, false, nil
					}
				}
				continue
			}
			aLocal := d[aStart:aEnd]
			if len(aLocal) == 5 && string(aLocal) == "xmlns" {
				uri, ok := decodeXMLAttrValue(val)
				if !ok {
					return nil, false, nil
				}
				s.ns = append(s.ns, fastXMLNSBinding{prefix: "", uri: uri})
				continue
			}
			switch string(aLocal) {
			case "BaseLoc":
				baseLocRaw = val
				hasBaseLoc = true
			case "Link":
				linkRaw = val
				hasLink = true
			case "Profile":
				profileRaw = val
				hasProfile = true
			default:
				if hasAmp {
					if _, ok := decodeXMLAttrValue(val); !ok {
						return nil, false, nil
					}
				}
			}
		}
		space, bound := s.lookupNS(prefix)
		if !bound {
			return nil, false, nil
		}
		s.pos = p
		local := depKnownLocalName(localBytes)
		parent := ""
		if len(stack) == 0 {
			if root != "" {
				return nil, false, nil
			}
			root = local
			if root == "" {
				root = string(localBytes)
			}
		} else {
			owner := stack[len(stack)-1]
			parent = owner.local
			if classifyOFDNamespace(space) == ofdXMLUnknown && space != owner.space {
				if rejectUnknown {
					return nil, false, nil
				}
				if !selfEnd && !s.skipElement(fullName) {
					return nil, false, nil
				}
				s.popNS(nsMark)
				continue
			}
		}
		if parent == "Extension" && local == "Data" {
			if !selfEnd && !s.skipElement(fullName) {
				return nil, false, nil
			}
			s.popNS(nsMark)
			continue
		}
		if hasBaseLoc {
			v, ok := decodeXMLAttrValue(baseLocRaw)
			if !ok {
				return nil, false, nil
			}
			if strings.TrimSpace(v) != "" {
				if len(stack) == 0 && root == "Res" {
					base = v
				} else if kind := packageReference(root, parent, local, "BaseLoc"); kind != packageReferenceNone {
					refs = append(refs, depFileRef{target: resolveResourcePath(name, base, v), kind: kind})
				}
			}
		}
		if hasLink {
			v, ok := decodeXMLAttrValue(linkRaw)
			if !ok {
				return nil, false, nil
			}
			if strings.TrimSpace(v) != "" {
				if kind := packageReference(root, parent, local, "Link"); kind != packageReferenceNone {
					refs = append(refs, depFileRef{target: resolveResourcePath(name, base, v), kind: kind})
				}
			}
		}
		if hasProfile {
			v, ok := decodeXMLAttrValue(profileRaw)
			if !ok {
				return nil, false, nil
			}
			if strings.TrimSpace(v) != "" {
				if kind := packageReference(root, parent, local, "Profile"); kind != packageReferenceNone {
					refs = append(refs, depFileRef{target: resolveResourcePath(name, base, v), kind: kind})
				}
			}
		}
		if selfEnd {
			s.popNS(nsMark)
			text.Reset()
			continue
		}
		capture := len(stack) >= 1 && packageReference(root, parent, local, "") != packageReferenceNone
		stack = append(stack, depElemFrame{fullName: fullName, local: local, space: space, nsMark: nsMark, capture: capture})
		text.Reset()
	}
}
