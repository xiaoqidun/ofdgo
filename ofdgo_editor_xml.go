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
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// editorXML 保存XML节点的原文位置，不重写未修改的内容
type editorXML struct {
	name                    xml.Name
	attrs                   []xml.Attr
	start, open, close, end int
	children                []*editorXML
	parent                  *editorXML
}

// editorXMLPatch 替换原文中的连续区间
type editorXMLPatch struct {
	start, end int
	data       []byte
}

// editorXMLReader 在内存XML上直接读取字节，按块检查长词元的取消信号
type editorXMLReader struct {
	data   []byte
	offset int
	ctx    context.Context
}

// editorXMLAttrChange 描述单个标准属性的批量更新或删除项，value为nil表示删除
type editorXMLAttrChange struct {
	name  string
	value *string
}

// editorXMLPrefix 跳过UTF-8字节序标记和XML空白，探测后保留首个内容字节
// 入参: input 带缓冲的输入流，读取错误及取消信号由底层传递
// 返回: bool 是否以XML标记起始, error 读取错误
func editorXMLPrefix(input *bufio.Reader) (bool, error) {
	header, err := input.Peek(3)
	if err != nil && err != io.EOF {
		return false, err
	}
	if bytes.Equal(header, []byte{0xef, 0xbb, 0xbf}) {
		input.Discard(3)
	}
	for {
		if _, err := input.Peek(1); err != nil {
			if err == io.EOF {
				return false, nil
			}
			return false, err
		}
		chunk, _ := input.Peek(input.Buffered())
		count := 0
		for count < len(chunk) {
			switch chunk[count] {
			case ' ', '\t', '\r', '\n':
				count++
			default:
				input.Discard(count)
				return chunk[count] == '<', nil
			}
		}
		input.Discard(count)
	}
}

// parseEditorXML 解析节点位置，保留命名空间、注释和原始格式
// 入参: data XML原文
// 返回: *editorXML 根节点, error 错误信息
func parseEditorXML(data []byte) (*editorXML, error) {
	return parseEditorXMLContext(nil, data)
}

// parseEditorXMLContext 解析XML节点位置并响应取消，标准UTF-8文档优先走零反射字节流偏移扫描
// 入参: ctx 取消上下文，可为nil, data XML原文
// 返回: *editorXML 根节点, error 解析或取消错误
func parseEditorXMLContext(ctx context.Context, data []byte) (*editorXML, error) {
	if root, ok, err := parseEditorXMLFastContext(ctx, data); err != nil {
		return nil, err
	} else if ok {
		return root, nil
	}
	var input io.Reader = bytes.NewReader(data)
	if ctx != nil {
		input = &editorXMLReader{data: data, ctx: ctx}
	}
	d := xml.NewDecoder(input)
	var root *editorXML
	var stack []*editorXML
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		start := int(d.InputOffset())
		token, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch token := token.(type) {
		case xml.StartElement:
			node := &editorXML{name: token.Name, attrs: token.Attr, start: start, open: int(d.InputOffset())}
			if len(stack) == 0 {
				if root != nil {
					return nil, fmt.Errorf("multiple XML roots")
				}
				root = node
			} else {
				parent := stack[len(stack)-1]
				node.parent = parent
				parent.children = append(parent.children, node)
			}
			stack = append(stack, node)
		case xml.EndElement:
			node := stack[len(stack)-1]
			node.close, node.end = start, int(d.InputOffset())
			stack = stack[:len(stack)-1]
		}
	}
	if root == nil {
		return nil, fmt.Errorf("empty XML document")
	}
	return root, nil
}

// parseEditorXMLFastContext 在标准UTF-8且无DTD的XML字节切片上零反射扫描节点树与精确偏移，异常结构返回ok=false回退标准解码器
// 入参: ctx 取消上下文，可为nil, data XML原文
// 返回: *editorXML 根节点, bool 是否完成快速解析, error 取消错误
func parseEditorXMLFastContext(ctx context.Context, data []byte) (*editorXML, bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
	}
	n := len(data)
	if n < 3 {
		return nil, false, nil
	}
	pos := 0
	if data[0] == 0xef && data[1] == 0xbb && data[2] == 0xbf {
		pos = 3
	} else if data[0] == 0xfe && data[1] == 0xff || data[0] == 0xff && data[1] == 0xfe || data[0] == 0 || data[1] == 0 {
		return nil, false, nil
	}
	xmlStart := pos
	if !utf8.Valid(data[pos:]) {
		return nil, false, nil
	}
	type fastFrame struct {
		node     *editorXML
		fullName []byte
		nsMark   int
	}
	type rawAttr struct {
		prefix []byte
		local  []byte
		rawVal []byte
	}
	ns := make([]fastXMLNSBinding, 0, 8)
	lookupNS := func(prefix []byte) (string, bool) {
		if len(prefix) == 3 && prefix[0] == 'x' && prefix[1] == 'm' && prefix[2] == 'l' {
			return XMLNamespace, true
		}
		for i := len(ns) - 1; i >= 0; i-- {
			if len(ns[i].prefix) == len(prefix) && (len(prefix) == 0 || ns[i].prefix == string(prefix)) {
				return ns[i].uri, true
			}
		}
		return "", false
	}
	intern := make(map[string]string, 24)
	internBytes := func(b []byte) string {
		if len(b) == 0 {
			return ""
		}
		if v, ok := intern[string(b)]; ok {
			return v
		}
		s := string(b)
		if len(intern) < 128 {
			intern[s] = s
		}
		return s
	}
	estNodes := min(max(n/64, 8), 4096)
	nodeSlab := make([]editorXML, 0, estNodes)
	allocNode := func() *editorXML {
		if len(nodeSlab) == cap(nodeSlab) {
			nextCap := min(cap(nodeSlab)*2, 4096)
			nodeSlab = make([]editorXML, 0, nextCap)
		}
		idx := len(nodeSlab)
		nodeSlab = nodeSlab[:idx+1]
		return &nodeSlab[idx]
	}
	attrSlab := make([]xml.Attr, 0, estNodes*2)
	allocAttrs := func(count int) []xml.Attr {
		if count == 0 {
			return nil
		}
		if len(attrSlab)+count > cap(attrSlab) {
			attrSlab = make([]xml.Attr, 0, max(count, 512))
		}
		start := len(attrSlab)
		attrSlab = attrSlab[:start+count]
		return attrSlab[start : start+count : start+count]
	}
	rawAttrs := make([]rawAttr, 0, 16)
	stack := make([]fastFrame, 0, 16)
	var root *editorXML
	steps := 0
	for pos < n {
		steps++
		if steps&255 == 0 && ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
		}
		if data[pos] != '<' {
			rel := bytes.IndexByte(data[pos:], '<')
			end := n
			if rel >= 0 {
				end = pos + rel
			}
			chunk := data[pos:end]
			if len(stack) == 0 {
				for _, b := range chunk {
					if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
						return nil, false, nil
					}
				}
			} else {
				for i := 0; i < len(chunk); i++ {
					b := chunk[i]
					if b < 0x20 && b != '\t' && b != '\r' && b != '\n' {
						return nil, false, nil
					}
					if b == '&' {
						_, adv, ok := decodeXMLEntity(chunk[i:])
						if !ok {
							return nil, false, nil
						}
						i += adv - 1
					} else if b == ']' && i+2 < len(chunk) && chunk[i+1] == ']' && chunk[i+2] == '>' {
						return nil, false, nil
					}
				}
			}
			pos = end
			continue
		}
		if pos+1 >= n {
			return nil, false, nil
		}
		next := data[pos+1]
		if next == '!' {
			if pos+3 < n && data[pos+2] == '-' && data[pos+3] == '-' {
				endIdx := bytes.Index(data[pos+4:], []byte("-->"))
				if endIdx < 0 || bytes.Contains(data[pos+4:pos+4+endIdx], []byte("--")) {
					return nil, false, nil
				}
				pos += 4 + endIdx + 3
				continue
			}
			if pos+8 < n && bytes.Equal(data[pos+2:pos+9], []byte("[CDATA[")) {
				endIdx := bytes.Index(data[pos+9:], []byte("]]>"))
				if endIdx < 0 {
					return nil, false, nil
				}
				pos += 9 + endIdx + 3
				continue
			}
			return nil, false, nil
		}
		if next == '?' {
			endIdx := bytes.Index(data[pos+2:], []byte("?>"))
			if endIdx < 0 {
				return nil, false, nil
			}
			pi := data[pos+2 : pos+2+endIdx]
			if len(pi) >= 3 && (pi[0] == 'x' || pi[0] == 'X') && (pi[1] == 'm' || pi[1] == 'M') && (pi[2] == 'l' || pi[2] == 'L') {
				if pos != xmlStart {
					return nil, false, nil
				}
				if bytes.Contains(pi, []byte("encoding")) || bytes.Contains(pi, []byte("ENCODING")) {
					lower := bytes.ToLower(pi)
					if idx := bytes.Index(lower, []byte("encoding")); idx >= 0 {
						rest := lower[idx+8:]
						q1 := bytes.IndexAny(rest, `"'`)
						if q1 < 0 {
							return nil, false, nil
						}
						q2 := bytes.IndexByte(rest[q1+1:], rest[q1])
						if q2 < 0 {
							return nil, false, nil
						}
						enc := strings.TrimSpace(string(rest[q1+1 : q1+1+q2]))
						if enc != "utf-8" && enc != "utf8" {
							return nil, false, nil
						}
					}
				}
			}
			pos += 2 + endIdx + 2
			continue
		}
		if next == '/' {
			if len(stack) == 0 {
				return nil, false, nil
			}
			closeStart := pos
			pos += 2
			nameStart := pos
			for pos < n && !isFastXMLNameStop(data[pos]) {
				pos++
			}
			endName := data[nameStart:pos]
			for pos < n && (data[pos] == ' ' || data[pos] == '\t' || data[pos] == '\r' || data[pos] == '\n') {
				pos++
			}
			if pos >= n || data[pos] != '>' {
				return nil, false, nil
			}
			pos++
			top := stack[len(stack)-1]
			if !bytes.Equal(top.fullName, endName) {
				return nil, false, nil
			}
			top.node.close = closeStart
			top.node.end = pos
			stack = stack[:len(stack)-1]
			ns = ns[:top.nsMark]
			continue
		}
		tagStart := pos
		pos++
		nameStart := pos
		colon := -1
		for pos < n && !isFastXMLNameStop(data[pos]) {
			if data[pos] == ':' {
				if colon >= 0 {
					return nil, false, nil
				}
				colon = pos
			}
			pos++
		}
		if pos == nameStart {
			return nil, false, nil
		}
		fullName := data[nameStart:pos]
		var elemPrefix, elemLocal []byte
		if colon >= 0 {
			elemPrefix = data[nameStart:colon]
			elemLocal = data[colon+1 : pos]
			if len(elemPrefix) == 0 || len(elemLocal) == 0 {
				return nil, false, nil
			}
		} else {
			elemLocal = fullName
		}
		nsMark := len(ns)
		rawAttrs = rawAttrs[:0]
		selfEnd := false
		for {
			wsStart := pos
			for pos < n && (data[pos] == ' ' || data[pos] == '\t' || data[pos] == '\r' || data[pos] == '\n') {
				pos++
			}
			if pos >= n {
				return nil, false, nil
			}
			if data[pos] == '>' {
				pos++
				break
			}
			if data[pos] == '/' {
				if pos+1 >= n || data[pos+1] != '>' {
					return nil, false, nil
				}
				pos += 2
				selfEnd = true
				break
			}
			if pos == wsStart {
				return nil, false, nil
			}
			aStart := pos
			aColon := -1
			for pos < n && !isFastXMLNameStop(data[pos]) && data[pos] != '=' {
				if data[pos] == ':' {
					if aColon >= 0 {
						return nil, false, nil
					}
					aColon = pos
				}
				pos++
			}
			if pos == aStart {
				return nil, false, nil
			}
			var aPrefix, aLocal []byte
			if aColon >= 0 {
				aPrefix = data[aStart:aColon]
				aLocal = data[aColon+1 : pos]
				if len(aPrefix) == 0 || len(aLocal) == 0 {
					return nil, false, nil
				}
			} else {
				aLocal = data[aStart:pos]
			}
			for pos < n && (data[pos] == ' ' || data[pos] == '\t' || data[pos] == '\r' || data[pos] == '\n') {
				pos++
			}
			if pos >= n || data[pos] != '=' {
				return nil, false, nil
			}
			pos++
			for pos < n && (data[pos] == ' ' || data[pos] == '\t' || data[pos] == '\r' || data[pos] == '\n') {
				pos++
			}
			if pos >= n || (data[pos] != '"' && data[pos] != '\'') {
				return nil, false, nil
			}
			quote := data[pos]
			pos++
			valStart := pos
			relQ := bytes.IndexByte(data[pos:], quote)
			if relQ < 0 {
				return nil, false, nil
			}
			rawVal := data[valStart : pos+relQ]
			if bytes.IndexByte(rawVal, '<') >= 0 {
				return nil, false, nil
			}
			pos += relQ + 1
			rawAttrs = append(rawAttrs, rawAttr{prefix: aPrefix, local: aLocal, rawVal: rawVal})
		}
		openEnd := pos
		attrs := allocAttrs(len(rawAttrs))
		for i, ra := range rawAttrs {
			val, ok := decodeXMLAttrValue(ra.rawVal)
			if !ok {
				return nil, false, nil
			}
			if len(ra.prefix) == 0 && bytes.Equal(ra.local, []byte("xmlns")) {
				uri := internBytes([]byte(val))
				ns = append(ns, fastXMLNSBinding{prefix: "", uri: uri})
				attrs[i] = xml.Attr{Name: xml.Name{Local: "xmlns"}, Value: uri}
			} else if bytes.Equal(ra.prefix, []byte("xmlns")) {
				pfx := internBytes(ra.local)
				uri := internBytes([]byte(val))
				ns = append(ns, fastXMLNSBinding{prefix: pfx, uri: uri})
				attrs[i] = xml.Attr{Name: xml.Name{Space: "xmlns", Local: pfx}, Value: uri}
			} else {
				attrs[i] = xml.Attr{Name: xml.Name{Local: internBytes(ra.local)}, Value: val}
			}
		}
		for i, ra := range rawAttrs {
			if len(ra.prefix) > 0 && !bytes.Equal(ra.prefix, []byte("xmlns")) {
				uri, found := lookupNS(ra.prefix)
				if !found {
					return nil, false, nil
				}
				attrs[i].Name.Space = uri
			}
		}
		elemSpace := ""
		if len(elemPrefix) > 0 {
			uri, found := lookupNS(elemPrefix)
			if !found {
				return nil, false, nil
			}
			elemSpace = uri
		} else {
			elemSpace, _ = lookupNS(nil)
		}
		node := allocNode()
		node.name = xml.Name{Space: elemSpace, Local: internBytes(elemLocal)}
		node.attrs = attrs
		node.start = tagStart
		node.open = openEnd
		if len(stack) == 0 {
			if root != nil {
				return nil, false, nil
			}
			root = node
		} else {
			parent := stack[len(stack)-1].node
			node.parent = parent
			parent.children = append(parent.children, node)
		}
		if selfEnd {
			node.close = openEnd
			node.end = openEnd
			ns = ns[:nsMark]
		} else {
			stack = append(stack, fastFrame{node: node, fullName: fullName, nsMark: nsMark})
		}
	}
	if len(stack) != 0 || root == nil {
		return nil, false, nil
	}
	return root, true, nil
}

// isFastXMLNameStop 判断字节是否为XML标签或属性名的终止分隔符
// 入参: b 待判字节
// 返回: bool 是否为终止符
func isFastXMLNameStop(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '>' || b == '/' || b == '<'
}

// editorPatchXML 按位置应用互不重叠的替换，自动跳过越界或重叠区间避免切片越界
// 入参: data 原文, patches 替换区间列表
// 返回: []byte 替换后的数据
func editorPatchXML(data []byte, patches []editorXMLPatch) []byte {
	ordered := slices.Clone(patches)
	slices.SortStableFunc(ordered, func(a, b editorXMLPatch) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return a.end - b.end
	})
	valid := ordered[:0]
	position := 0
	size := len(data)
	for _, patch := range ordered {
		if patch.start < 0 || patch.end < patch.start || patch.end > len(data) || patch.start < position {
			continue
		}
		valid = append(valid, patch)
		size += len(patch.data) - (patch.end - patch.start)
		position = patch.end
	}
	var result bytes.Buffer
	if size > 0 {
		result.Grow(size)
	}
	position = 0
	for _, patch := range valid {
		result.Write(data[position:patch.start])
		result.Write(patch.data)
		position = patch.end
	}
	result.Write(data[position:])
	return result.Bytes()
}

// editorXMLContent 替换节点内部内容，兼容自闭合节点
// 入参: data 原文, node 节点, content 新内容
// 返回: editorXMLPatch 修改区间
func editorXMLContent(data []byte, node *editorXML, content []byte) editorXMLPatch {
	if node.open != node.end {
		return editorXMLPatch{node.open, node.close, content}
	}
	header := data[node.start:node.open]
	lt := bytes.IndexByte(header, '<')
	if lt < 0 {
		return editorXMLPatch{node.start, node.end, content}
	}
	tag := header[lt:]
	end := bytes.IndexAny(tag[1:], " \t\r\n/>") + 1
	name := tag[1:end]
	replacement := append(bytes.Clone(header[:len(header)-2]), '>')
	replacement = append(replacement, content...)
	replacement = append(replacement, []byte("</"+string(name)+">")...)
	return editorXMLPatch{node.start, node.end, replacement}
}

// editorXMLText 编码带独立命名空间的文本节点
// 入参: name 节点名称, value 文本
// 返回: []byte XML片段
func editorXMLText(name, value string) []byte {
	return (&editorXML{name: xml.Name{Space: ofdNamespace2016}}).textXML(name, value)
}

// editorXMLSetText 更新或追加直接子节点，保留其他节点
// 入参: data 原文, node 父节点, values 需要修改的字段
// 返回: []byte 修改后的XML, error 文本编码错误
func editorXMLSetText(data []byte, node *editorXML, values [][2]string) ([]byte, error) {
	var patches []editorXMLPatch
	var added []byte
	order := []string{"PhysicalBox", "ApplicationBox", "ContentBox", "BleedBox"}
	switch node.name.Local {
	case "DocInfo":
		order = []string{"DocID", "Title", "Author", "Subject", "Abstract", "CreationDate", "ModDate", "DocUsage", "Cover", "Keywords", "Creator", "CreatorVersion", "CustomDatas"}
	case "Document":
		order = []string{"CommonData", "Pages", "Outlines", "Permissions", "Actions", "VPreferences", "Bookmarks", "Annotations", "CustomTags", "Attachments", "Extensions"}
	case "DocBody":
		order = []string{"DocInfo", "DocRoot", "Versions", "Signatures"}
	}
	for _, value := range values {
		child := node.child(value[0])
		var encoded []byte
		if value[1] != "" {
			encoded = node.textXML(value[0], value[1])
		}
		if child != nil {
			if value[1] == "" {
				patches = append(patches, editorXMLPatch{child.start, child.end, nil})
			} else {
				encoded, err := editorXMLTextValue(data, child, editorImportText(data, child), value[1])
				if err != nil {
					return nil, err
				}
				patches = append(patches, editorXMLPatch{child.start, child.end, encoded})
			}
		} else if node.open == node.end {
			added = append(added, encoded...)
		} else if len(encoded) != 0 {
			position := node.close
			if targetIdx := slices.Index(order, value[0]); targetIdx >= 0 {
				for _, next := range node.children {
					if nextIdx := slices.Index(order, next.name.Local); nextIdx > targetIdx {
						position = next.start
						break
					}
				}
			}
			patches = append(patches, editorXMLPatch{position, position, encoded})
		}
	}
	if len(added) != 0 {
		patches = append(patches, editorXMLContent(data, node, added))
	}
	return editorPatchXML(data, patches), nil
}

// editorXMLTextValue 修改字段文本，保留命名空间、属性、扩展子节点和注释
// 入参: data 原XML, node 字段节点, before 原值, after 新值
// 返回: []byte 字段XML, error 编码错误
func editorXMLTextValue(data []byte, node *editorXML, before, after string) ([]byte, error) {
	if before == after {
		return data[node.start:node.end], nil
	}
	textCode := node.matchesOFD("TextCode")
	if textCode {
		after = textCodeXMLValue(after)
	}
	var content bytes.Buffer
	if err := xml.EscapeText(&content, []byte(after)); err != nil {
		return nil, err
	}
	if textCode && bytes.IndexByte(content.Bytes(), ' ') >= 0 {
		escaped := bytes.ReplaceAll(content.Bytes(), []byte(" "), []byte("&#x20;"))
		content.Reset()
		content.Write(escaped)
	}
	return editorXMLDirectText(data, node, content.Bytes())
}

// editorXMLDirectText 替换直接文本，保留子节点、注释和处理指令
// 入参: data 原XML, node 目标节点, text 已转义的文本
// 返回: []byte 节点片段, error XML解析错误
func editorXMLDirectText(data []byte, node *editorXML, text []byte) ([]byte, error) {
	var content bytes.Buffer
	content.Write(text)
	if node.open < node.close {
		inner := data[node.open:node.close]
		decoder := xml.NewDecoder(bytes.NewReader(inner))
		depth := 0
		for {
			start := decoder.InputOffset()
			token, err := decoder.RawToken()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			_, text := token.(xml.CharData)
			if !text || depth != 0 {
				content.Write(inner[start:decoder.InputOffset()])
			}
			switch token.(type) {
			case xml.StartElement:
				depth++
			case xml.EndElement:
				depth--
			}
		}
	}
	patch := editorXMLContent(data, node, content.Bytes())
	entry := append(bytes.Clone(data[node.start:patch.start]), patch.data...)
	return append(entry, data[patch.end:node.end]...), nil
}

// editorXMLObjects 递归登记图层和页块内的OFD对象位置，不进入外部扩展
// 入参: container 图层或页块, nodes 标识与节点映射
// 返回: error 错误信息
func editorXMLObjects(container *editorXML, nodes map[string]*editorXML) error {
	for _, node := range container.children {
		if !ofdXMLChild(container.name, node.name) {
			continue
		}
		if id := node.attr("ID"); id != "" {
			if nodes[id] != nil {
				return fmt.Errorf("duplicate object ID %q", id)
			}
			nodes[id] = node
		}
		if node.name.Local == "PageBlock" {
			if err := editorXMLObjects(node, nodes); err != nil {
				return err
			}
		}
	}
	return nil
}

// editorXMLAttributes 判断节点的命名空间与属性是否在编辑器支持范围内
// 入参: node 节点, allowed 允许的属性名称
// 返回: bool 是否支持
func editorXMLAttributes(node *editorXML, allowed string) bool {
	if classifyOFDNamespace(node.name.Space) == ofdXMLUnknown {
		return false
	}
	for _, attr := range node.attrs {
		if attr.Name.Space == "xmlns" || attr.Name.Local == "xmlns" && attr.Name.Space == "" {
			continue
		}
		if attr.Name.Space != "" || !slices.Contains(strings.Fields(allowed), attr.Name.Local) {
			return false
		}
	}
	return true
}

// editorXMLSupported 判断原文是否仅包含创建器能够保留的对象字段
// 入参: node 对象或子节点
// 返回: bool 是否支持完整编辑
func editorXMLSupported(node *editorXML) bool {
	var allowed, children string
	switch node.name.Local {
	case "TextObject", "Text":
		allowed, children = "Name Boundary CTM DrawParam Font Size HScale Weight ReadDirection CharDirection LineWidth MiterLimit Join Cap DashPattern DashOffset Italic Visible Stroke Fill Alpha", "Actions FillColor StrokeColor CGTransform TextCode"
		if node.name.Local == "TextObject" {
			allowed += " ID"
			children += " Clips"
		}
	case "CGTransform":
		allowed, children = "CodePosition CodeCount GlyphCount", "Glyphs"
	case "Glyphs":
	case "PathObject", "Path":
		allowed, children = "Name Boundary CTM DrawParam LineWidth MiterLimit Join Cap Rule DashPattern DashOffset Visible Stroke Fill Alpha", "Actions StrokeColor FillColor AbbreviatedData"
		if node.name.Local == "PathObject" {
			allowed += " ID"
			children += " Clips"
		}
	case "ImageObject":
		allowed, children = "ID Name Boundary CTM ResourceID Substitution ImageMask DrawParam LineWidth MiterLimit Join Cap DashPattern DashOffset Visible Alpha", "Actions Clips Border"
	case "Border":
		allowed, children = "LineWidth HorizonalCornerRadius VerticalCornerRadius DashOffset DashPattern", "BorderColor"
	case "TextCode":
		allowed = "X Y DeltaX DeltaY"
	case "FillColor", "StrokeColor", "BorderColor":
		allowed = "Value Alpha ColorSpace Index"
	case "Clips":
		allowed, children = "TransFlag", "Clip"
	case "Clip":
		children = "Area"
	case "Area":
		if node.parent != nil && node.parent.name.Local == "Region" {
			if !node.hasAttr("Start") {
				return false
			}
			allowed, children = "Start", "Move Line QuadraticBezier CubicBezier Arc Close"
		} else {
			allowed, children = "CTM DrawParam", "Path Text"
		}
	case "Actions":
		if len(node.children) == 0 {
			return false
		}
		children = "Action"
	case "Action":
		allowed, children = "Event", "Region Goto URI GotoA Sound Movie"
		targets := 0
		for i, child := range node.children {
			if child.name.Local == "Region" {
				if i != 0 {
					return false
				}
			} else {
				targets++
			}
		}
		if targets > 1 {
			return false
		}
	case "Region":
		if len(node.children) == 0 {
			return false
		}
		children = "Area"
	case "Move", "Line":
		allowed = "Point1"
	case "QuadraticBezier":
		allowed = "Point1 Point2"
	case "CubicBezier":
		allowed = "Point1 Point2 Point3"
	case "Arc":
		allowed = "SweepDirection LargeArc RotationAngle EllipseSize EndPoint"
	case "Close":
	case "Goto":
		if len(node.children) != 1 {
			return false
		}
		children = "Dest Bookmark"
	case "Dest":
		allowed = "Type PageID Left Top Right Bottom Zoom"
	case "Bookmark":
		allowed = "Name"
	case "URI":
		allowed = "URI Base Target"
	case "GotoA":
		allowed = "AttachID NewWindow"
	case "Sound":
		allowed = "ResourceID Volume Repeat Synchronous"
	case "Movie":
		allowed = "ResourceID Operator"
	case "AbbreviatedData":
	default:
		return false
	}
	if !editorXMLAttributes(node, allowed) {
		return false
	}
	for _, child := range node.children {
		if !slices.Contains(strings.Fields(children), child.name.Local) || !editorXMLSupported(child) {
			return false
		}
	}
	return true
}

// editorXMLTextEditable 判断文字对象XML除渐变和图案着色外是否仅含编辑器可保真修改的标准结构
// 入参: node 原始文字节点
// 返回: bool 是否支持文字替换、换字与重排
func editorXMLTextEditable(node *editorXML) bool {
	if editorXMLSupported(node) {
		return true
	}
	if node.name.Local != "TextObject" && node.name.Local != "Text" {
		return false
	}
	allowed := "Name Boundary CTM DrawParam Font Size HScale Weight ReadDirection CharDirection LineWidth MiterLimit Join Cap DashPattern DashOffset Italic Visible Stroke Fill Alpha"
	if node.name.Local == "TextObject" {
		allowed += " ID"
	}
	if !editorXMLAttributes(node, allowed) {
		return false
	}
	for _, child := range node.children {
		switch child.name.Local {
		case "FillColor", "StrokeColor":
			if !editorXMLAttributes(child, "Value Alpha ColorSpace Index") {
				return false
			}
			for _, sub := range child.children {
				switch sub.name.Local {
				case "AxialShd", "RadialShd", "GouraudShd", "LaGouraudShd", "Pattern":
				default:
					return false
				}
			}
		case "Actions", "CGTransform", "TextCode":
			if !editorXMLSupported(child) {
				return false
			}
		case "Clips":
			if node.name.Local != "TextObject" || !editorXMLSupported(child) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// editorXMLTransformable 判断对象是否支持保留原文的几何操作
// 入参: node 原始对象节点
// 返回: bool 是否支持
func editorXMLTransformable(node *editorXML) bool {
	var attrs string
	switch node.name.Local {
	case "TextObject":
		attrs = "ID Name Boundary CTM DrawParam Font Size HScale Weight ReadDirection CharDirection LineWidth MiterLimit Join Cap DashPattern DashOffset Italic Visible Stroke Fill Alpha"
	case "PathObject":
		attrs = "ID Name Boundary CTM DrawParam LineWidth MiterLimit Join Cap Rule DashPattern DashOffset Visible Stroke Fill Alpha"
	case "ImageObject":
		attrs = "ID Name Boundary CTM ResourceID Substitution ImageMask DrawParam LineWidth Cap Join MiterLimit DashOffset DashPattern Visible Alpha"
	case "CompositeObject", "CompositeGraphicUnit":
		attrs = "ID Name Boundary CTM ResourceID DrawParam LineWidth Cap Join MiterLimit DashOffset DashPattern Visible Alpha"
	default:
		return false
	}
	return editorXMLAttributes(node, attrs)
}

// editorXMLContainersSupported 判断父级容器是否仅含可保留的标识和样式
// 入参: node 对象节点
// 返回: bool 是否支持容器内操作
func editorXMLContainersSupported(node *editorXML) bool {
	for parent := node.parent; parent.name.Local != "Content"; parent = parent.parent {
		allowed := "ID"
		if parent.name.Local == "Layer" {
			allowed += " Type DrawParam"
		}
		if !editorXMLAttributes(parent, allowed) {
			return false
		}
	}
	return true
}

// editorXMLCopyable 判断内部标识能否按标准重映射，扩展节点的标识不作推断
// 入参: node 原始对象节点
// 返回: bool 是否支持保真复制
func editorXMLCopyable(node *editorXML) bool {
	if node.attr("ID") != "" && (editorResourceID(node.attr("ID")) == "" || classifyOFDNamespace(node.name.Space) == ofdXMLUnknown) {
		return false
	}
	for _, child := range node.children {
		if !editorXMLCopyable(child) {
			return false
		}
	}
	return true
}

// editorXMLObject 修改对象发生变化的属性与内容，保留原文中的显式默认值
// 有效样式快照在修改后展开原绘制参数，避免已清除的属性重新继承
// 入参: data 页面原文, node 原对象节点, before 原对象, after 新对象
// 返回: []byte 对象XML, error 错误信息
func editorXMLObject(data []byte, node *editorXML, before, after GraphicObject) ([]byte, error) {
	if before.Type != after.Type {
		encoded, err := editorObjectXML(after)
		if err != nil {
			return nil, err
		}
		return editorXMLGenerated(encoded, node.name.Space)
	}
	if node.attr("DrawParam") != "" && (before.Type == "TextObject" && before.TextObject.DrawParam == "" || before.Type == "PathObject" && before.PathObject.DrawParam == "" || before.Type == "ImageObject" && before.ImageObject.DrawParam == "") {
		before = GraphicObject{Type: before.Type}
		var err error
		switch before.Type {
		case "TextObject":
			err = xml.Unmarshal(data[node.start:node.end], &before.TextObject)
		case "PathObject":
			err = xml.Unmarshal(data[node.start:node.end], &before.PathObject)
		case "ImageObject":
			err = xml.Unmarshal(data[node.start:node.end], &before.ImageObject)
		}
		if err != nil {
			return nil, err
		}
	}
	oldXML, err := editorObjectXML(before)
	if err != nil {
		return nil, err
	}
	newXML, err := editorObjectXML(after)
	if err != nil {
		return nil, err
	}
	return editorXMLMerge(data, node, oldXML, newXML)
}

// editorXMLMerge 按标准编码的差异更新原节点，递归保留未变化的显式默认值与命名空间
// 入参: data 原文, node 原节点, oldXML 修改前编码, newXML 修改后编码
// 返回: []byte 更新节点, error 错误信息
func editorXMLMerge(data []byte, node *editorXML, oldXML, newXML []byte) ([]byte, error) {
	return editorXMLMergeNamespace(data, node, oldXML, newXML, node.name.Space)
}

// editorXMLMergeNamespace 合并节点差异，并向已换算的裁剪子树传递目标命名空间
// 入参: data 原文, node 原节点, oldXML 修改前编码, newXML 修改后编码, namespace 目标命名空间
// 返回: []byte 更新节点, error 解析错误
func editorXMLMergeNamespace(data []byte, node *editorXML, oldXML, newXML []byte, namespace string) ([]byte, error) {
	legacyClip := node.name.Local == "Clips" && (node.hasAttr("TransFlag") || classifyOFDNamespace(node.name.Space) == ofdXMLLegacy)
	if legacyClip {
		namespace = ofdNamespace2016
		var clips Clips
		if err := xml.Unmarshal(data[node.start:node.end], &clips); err != nil {
			return nil, err
		}
		clips.TransFlag = nil
		var err error
		oldXML, err = encodeOFDXML(func(x *ofdXML) { x.clips(&clips, "") })
		if err != nil {
			return nil, err
		}
	}
	oldNode, err := parseEditorXML(oldXML)
	if err != nil {
		return nil, err
	}
	newNode, err := parseEditorXML(newXML)
	if err != nil {
		return nil, err
	}
	changes := make(map[string]string)
	if legacyClip {
		changes["TransFlag"] = ""
	}
	for _, attr := range append(oldNode.attrs, newNode.attrs...) {
		if attr.Name.Space == "" && (oldNode.attr(attr.Name.Local) != newNode.attr(attr.Name.Local) || oldNode.hasAttr(attr.Name.Local) != newNode.hasAttr(attr.Name.Local)) {
			changes[attr.Name.Local] = newNode.attr(attr.Name.Local)
		}
	}
	contentChanged := !bytes.Equal(oldXML[oldNode.open:oldNode.close], newXML[newNode.open:newNode.close])
	if len(changes) == 0 && !contentChanged && namespace == node.name.Space {
		return bytes.Clone(data[node.start:node.end]), nil
	}
	d := xml.NewDecoder(bytes.NewReader(data[node.start:node.open]))
	token, err := d.RawToken()
	if err != nil {
		return nil, err
	}
	start := token.(xml.StartElement)
	if legacyClip || namespace != node.name.Space {
		start.Name.Space = editorXMLNamespacePrefix(node, "ofd")
		start.Attr = append(start.Attr, xml.Attr{Name: xml.Name{Space: "xmlns", Local: start.Name.Space}, Value: namespace})
	}
	var result bytes.Buffer
	name := start.Name.Local
	if start.Name.Space != "" {
		name = start.Name.Space + ":" + name
	}
	result.WriteString("<" + name)
	for _, attr := range start.Attr {
		if attr.Name.Space == "" {
			if value, ok := changes[attr.Name.Local]; ok {
				attr.Value = value
				delete(changes, attr.Name.Local)
				if !newNode.hasAttr(attr.Name.Local) {
					continue
				}
			}
		}
		key := attr.Name.Local
		if attr.Name.Space != "" {
			key = attr.Name.Space + ":" + key
		}
		result.WriteString(" " + key + "=\"")
		_ = xml.EscapeText(&result, []byte(attr.Value))
		result.WriteByte('"')
	}
	for _, attr := range newNode.attrs {
		if value, ok := changes[attr.Name.Local]; ok {
			result.WriteString(" " + attr.Name.Local + "=\"")
			_ = xml.EscapeText(&result, []byte(value))
			result.WriteByte('"')
		}
	}
	result.WriteByte('>')
	if contentChanged || namespace != node.name.Space {
		matching := len(node.children) > 0 && len(node.children) == len(oldNode.children) && len(node.children) == len(newNode.children)
		if matching {
			for i, child := range node.children {
				if !child.matchesOFD(oldNode.children[i].name.Local) || child.name.Local != newNode.children[i].name.Local {
					matching = false
					break
				}
			}
		}
		if matching {
			position := node.open
			for i, child := range node.children {
				before, after := oldNode.children[i], newNode.children[i]
				childNamespace := child.name.Space
				if childNamespace == node.name.Space {
					childNamespace = namespace
				}
				updated, err := editorXMLMergeNamespace(data, child, oldXML[before.start:before.end], newXML[after.start:after.end], childNamespace)
				if err != nil {
					return nil, err
				}
				result.Write(data[position:child.start])
				result.Write(updated)
				position = child.end
			}
			result.Write(data[position:node.close])
		} else {
			content, err := editorXMLMergeContent(data, node, oldXML, oldNode, newXML, newNode, namespace)
			if err != nil {
				return nil, err
			}
			result.Write(content)
		}
	} else if node.open != node.end {
		result.Write(data[node.open:node.close])
	}
	result.WriteString("</" + name + ">")
	return result.Bytes(), nil
}

// editorXMLMergeContent 按字段合并子节点，保留未修改字段、扩展节点和注释
// 入参: data 原文数据, node 原文节点, oldXML 修改前数据, oldNode 修改前节点, newXML 修改后数据, newNode 修改后节点, namespace 目标命名空间
// 返回: []byte 子节点内容, error 错误信息
func editorXMLMergeContent(data []byte, node *editorXML, oldXML []byte, oldNode *editorXML, newXML []byte, newNode *editorXML, namespace string) ([]byte, error) {
	if len(oldNode.children) == 0 && len(newNode.children) == 0 {
		updated, err := editorXMLTextValue(data, node, editorImportText(oldXML, oldNode), editorImportText(newXML, newNode))
		if err != nil {
			return nil, err
		}
		root, err := parseEditorXML(updated)
		if err != nil {
			return nil, err
		}
		return updated[root.open:root.close], nil
	}
	groups := func(root *editorXML, encoded bool) map[string][]*editorXML {
		result := make(map[string][]*editorXML)
		for _, child := range root.children {
			if encoded || child.matchesOFD(child.name.Local) {
				result[child.name.Local] = append(result[child.name.Local], child)
			}
		}
		return result
	}
	original, before, after := groups(node, false), groups(oldNode, true), groups(newNode, true)
	var names []string
	for _, child := range append(slices.Clone(newNode.children), oldNode.children...) {
		if !slices.Contains(names, child.name.Local) {
			names = append(names, child.name.Local)
		}
	}
	var patches []editorXMLPatch
	for _, name := range names {
		old, next, source := before[name], after[name], original[name]
		var oldData, newData []byte
		for _, child := range old {
			oldData = append(oldData, oldXML[child.start:child.end]...)
		}
		for _, child := range next {
			newData = append(newData, newXML[child.start:child.end]...)
		}
		if bytes.Equal(oldData, newData) && namespace == node.name.Space {
			continue
		}
		if len(source) > 0 && len(source) == len(old) {
			for i, child := range source {
				var encoded []byte
				if i < len(next) {
					var err error
					childNamespace := child.name.Space
					if childNamespace == node.name.Space {
						childNamespace = namespace
					}
					encoded, err = editorXMLMergeNamespace(data, child, oldXML[old[i].start:old[i].end], newXML[next[i].start:next[i].end], childNamespace)
					if err != nil {
						return nil, err
					}
				}
				patches = append(patches, editorXMLPatch{child.start - node.open, child.end - node.open, encoded})
			}
			if len(next) > len(source) {
				var added []byte
				for _, child := range next[len(source):] {
					fragment, err := editorXMLEncodedFragment(newXML, child, namespace)
					if err != nil {
						return nil, err
					}
					fragment, err = editorXMLStripInheritedNamespaces(fragment, node)
					if err != nil {
						return nil, err
					}
					added = append(added, fragment...)
				}
				position := source[len(source)-1].end - node.open
				patches = append(patches, editorXMLPatch{position, position, added})
			}
			continue
		}
		newData = nil
		for _, child := range next {
			fragment, err := editorXMLEncodedFragment(newXML, child, namespace)
			if err != nil {
				return nil, err
			}
			fragment, err = editorXMLStripInheritedNamespaces(fragment, node)
			if err != nil {
				return nil, err
			}
			newData = append(newData, fragment...)
		}
		if len(source) > 0 {
			for i, child := range source {
				var encoded []byte
				if i == 0 {
					encoded = newData
				}
				patches = append(patches, editorXMLPatch{child.start - node.open, child.end - node.open, encoded})
			}
		} else if len(next) > 0 {
			position := node.close
			for _, child := range newNode.children {
				if child.start > next[0].start && len(original[child.name.Local]) > 0 {
					position = original[child.name.Local][0].start
					break
				}
			}
			patches = append(patches, editorXMLPatch{position - node.open, position - node.open, newData})
		}
	}
	return editorPatchXML(data[node.open:node.close], patches), nil
}

// editorXMLEncodedFragment 补齐自产片段的继承声明，再按目标命名空间编码
// 入参: data 标准编码内容, node 待插入节点, namespace 目标命名空间
// 返回: []byte 独立片段, error 解析错误
func editorXMLEncodedFragment(data []byte, node *editorXML, namespace string) ([]byte, error) {
	fragment, err := editorXMLStandalone(data[node.start:node.end], node)
	if err != nil {
		return nil, err
	}
	if node.name.Space == "ofd" {
		root, err := parseEditorXML(fragment)
		if err != nil {
			return nil, err
		}
		position := root.open - 1
		if fragment[position-1] == '/' {
			position--
		}
		fragment = editorPatchXML(fragment, []editorXMLPatch{{position, position, []byte(" xmlns:ofd=\"" + ofdNamespace2016 + "\"")}})
	}
	return editorXMLGenerated(fragment, namespace)
}

// editorXMLAttributesChange 单次解码起始标签并批量更新或删除多个标准属性，保留命名空间前缀与其余属性
// 入参: data 原文, node 目标节点, changes 属性变更列表
// 返回: editorXMLPatch 标签补丁, error 编码错误
func editorXMLAttributesChange(data []byte, node *editorXML, changes []editorXMLAttrChange) (editorXMLPatch, error) {
	patch := editorXMLPatch{start: node.start, end: node.open, data: data[node.start:node.open]}
	needChange := false
	for _, ch := range changes {
		if ch.value == nil {
			if node.hasAttr(ch.name) {
				needChange = true
				break
			}
		} else if !node.hasAttr(ch.name) || node.attr(ch.name) != *ch.value {
			needChange = true
			break
		}
	}
	if !needChange {
		return patch, nil
	}
	d := xml.NewDecoder(bytes.NewReader(patch.data))
	token, err := d.RawToken()
	if err != nil {
		return editorXMLPatch{}, err
	}
	start := token.(xml.StartElement)
	for _, ch := range changes {
		found := false
		for i, attr := range start.Attr {
			if attr.Name.Space == "" && attr.Name.Local == ch.name {
				if ch.value == nil {
					start.Attr = append(start.Attr[:i], start.Attr[i+1:]...)
				} else {
					start.Attr[i].Value = *ch.value
				}
				found = true
				break
			}
		}
		if !found && ch.value != nil {
			start.Attr = append(start.Attr, xml.Attr{Name: xml.Name{Local: ch.name}, Value: *ch.value})
		}
	}
	encoded, err := encodeStartElementToken(start, node.open == node.end)
	if err != nil {
		return editorXMLPatch{}, err
	}
	patch.data = encoded
	return patch, nil
}

// editorXMLAttributePatch 生成标准属性的起始标签补丁，不复制子树
// 入参: data 原文, node 节点, name 属性名, value 新值
// 返回: editorXMLPatch 标签补丁, error 编码错误
func editorXMLAttributePatch(data []byte, node *editorXML, name, value string) (editorXMLPatch, error) {
	return editorXMLAttributeChange(data, node, name, &value)
}

// editorXMLAttributeChange 更新或删除标准属性，仅重写起始标签并保留命名空间前缀
// 入参: data 原文, node 节点, name 属性名, value 新值，nil表示删除
// 返回: editorXMLPatch 标签补丁, error 编码错误
func editorXMLAttributeChange(data []byte, node *editorXML, name string, value *string) (editorXMLPatch, error) {
	patch := editorXMLPatch{start: node.start, end: node.open, data: data[node.start:node.open]}
	if value == nil && !node.hasAttr(name) || value != nil && node.hasAttr(name) && node.attr(name) == *value {
		return patch, nil
	}
	d := xml.NewDecoder(bytes.NewReader(patch.data))
	token, err := d.RawToken()
	if err != nil {
		return editorXMLPatch{}, err
	}
	start := token.(xml.StartElement)
	found := false
	for i, attr := range start.Attr {
		if attr.Name.Space == "" && attr.Name.Local == name {
			if value == nil {
				start.Attr = append(start.Attr[:i], start.Attr[i+1:]...)
			} else {
				start.Attr[i].Value = *value
			}
			found = true
			break
		}
	}
	if !found && value != nil {
		start.Attr = append(start.Attr, xml.Attr{Name: xml.Name{Local: name}, Value: *value})
	}
	if start.Name.Space != "" {
		start.Name.Local = start.Name.Space + ":" + start.Name.Local
		start.Name.Space = ""
	}
	for i := range start.Attr {
		if attr := &start.Attr[i]; attr.Name.Space != "" {
			attr.Name.Local = attr.Name.Space + ":" + attr.Name.Local
			attr.Name.Space = ""
		}
	}
	var output bytes.Buffer
	encoder := xml.NewEncoder(&output)
	if err := encoder.EncodeToken(start); err != nil {
		return editorXMLPatch{}, err
	}
	if err := encoder.Flush(); err != nil {
		return editorXMLPatch{}, err
	}
	patch.data = output.Bytes()
	if node.open == node.end {
		patch.data = append(patch.data[:len(patch.data)-1], '/', '>')
	}
	return patch, nil
}

// editorXMLAttribute 修改单个标准属性，保留节点其余原文
// 入参: data 原文, node 节点, name 属性名, value 新值
// 返回: []byte 修改后的节点, error 错误信息
func editorXMLAttribute(data []byte, node *editorXML, name, value string) ([]byte, error) {
	before, err := editorXMLContainer(node.name.Local, ofdAttrs{{Name: xml.Name{Local: name}, Value: node.attr(name)}}, nil)
	if err != nil {
		return nil, err
	}
	after, err := editorXMLContainer(node.name.Local, ofdAttrs{{Name: xml.Name{Local: name}, Value: value}}, nil)
	if err != nil {
		return nil, err
	}
	return editorXMLMerge(data, node, before, after)
}

// editorXMLContainer 用标准编码器封装已编码的子节点
// 入参: name 节点名称, attrs 属性, content 子节点XML
// 返回: []byte XML片段, error 错误信息
func editorXMLContainer(name string, attrs ofdAttrs, content []byte) ([]byte, error) {
	return (&editorXML{name: xml.Name{Space: ofdNamespace2016}}).containerXML(name, attrs, content)
}

// editorXMLStandalone 补齐原对象继承的命名空间，使跨页复制不依赖原父节点
// 入参: data 对象XML, source 原节点
// 返回: []byte 独立XML片段, error 错误信息
func editorXMLStandalone(data []byte, source *editorXML) ([]byte, error) {
	return editorXMLStandaloneContext(nil, data, source)
}

// editorXMLStandaloneContext 补齐继承的命名空间，解析及生成片段期间响应取消
// 入参: ctx 取消上下文，可为nil, data 对象XML, source 原节点
// 返回: []byte 独立XML片段, error 解析或取消错误
func editorXMLStandaloneContext(ctx context.Context, data []byte, source *editorXML) ([]byte, error) {
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return nil, err
	}
	return editorXMLStandaloneRoot(ctx, data, source, root)
}

// editorXMLFragment 从已解析原文提取独立片段，复用根属性和开标签位置
// 入参: data 完整原文, source 原文节点
// 返回: []byte 独立片段, error 命名空间补齐错误
func editorXMLFragment(data []byte, source *editorXML) ([]byte, error) {
	root := *source
	root.open -= source.start
	return editorXMLStandaloneRoot(nil, data[source.start:source.end], source, &root)
}

// editorXMLStandaloneRoot 为已解析片段补齐祖先命名空间，不重复解析子节点
// 入参: ctx 取消上下文，可为nil, data 片段原文, source 原节点, root 片段根节点
// 返回: []byte 独立片段, error 取消错误
func editorXMLStandaloneRoot(ctx context.Context, data []byte, source, root *editorXML) ([]byte, error) {
	namespaces := make(map[string]string)
	for node := source.parent; node != nil; node = node.parent {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		for _, attr := range node.attrs {
			key := ""
			if attr.Name.Space == "xmlns" {
				key = "xmlns:" + attr.Name.Local
			}
			if attr.Name.Space == "" && attr.Name.Local == "xmlns" {
				key = "xmlns"
			}
			if key != "" {
				if _, exists := namespaces[key]; !exists {
					namespaces[key] = attr.Value
				}
			}
		}
	}
	if _, exists := namespaces["xmlns"]; !exists {
		namespaces["xmlns"] = ""
	}
	for _, attr := range root.attrs {
		if attr.Name.Space == "xmlns" {
			delete(namespaces, "xmlns:"+attr.Name.Local)
		}
		if attr.Name.Space == "" && attr.Name.Local == "xmlns" {
			delete(namespaces, "xmlns")
		}
	}
	var added bytes.Buffer
	keys := make([]string, 0, len(namespaces))
	for key := range namespaces {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		added.WriteString(" " + key + "=\"")
		_ = xml.EscapeText(&added, []byte(namespaces[key]))
		added.WriteByte('"')
	}
	position := root.open - 1
	if data[position-1] == '/' {
		position--
	}
	result := editorPatchXML(data, []editorXMLPatch{{position, position, added.Bytes()}})
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// editorXMLStripInheritedNamespaces 剥离片段根节点中与目标父作用域完全一致的冗余命名空间声明
// 入参: data XML片段, parent 目标父节点
// 返回: []byte 清理后的XML片段, error 解析错误
func editorXMLStripInheritedNamespaces(data []byte, parent *editorXML) ([]byte, error) {
	if len(data) == 0 || parent == nil {
		return data, nil
	}
	inherited := make(map[string]string)
	for cur := parent; cur != nil; cur = cur.parent {
		for _, attr := range cur.attrs {
			key := ""
			if attr.Name.Space == "xmlns" {
				key = "xmlns:" + attr.Name.Local
			} else if attr.Name.Space == "" && attr.Name.Local == "xmlns" {
				key = "xmlns"
			}
			if key != "" {
				if _, exists := inherited[key]; !exists {
					inherited[key] = attr.Value
				}
			}
		}
	}
	if _, exists := inherited["xmlns"]; !exists {
		inherited["xmlns"] = ""
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	var rootStart xml.StartElement
	start, open := -1, -1
	for {
		offset := int(d.InputOffset())
		token, err := d.RawToken()
		if err == io.EOF {
			return data, nil
		}
		if err != nil {
			return nil, err
		}
		if se, ok := token.(xml.StartElement); ok {
			start, open = offset, int(d.InputOffset())
			rootStart = se
			break
		}
	}
	if start < 0 || open <= start || open > len(data) {
		return data, nil
	}
	rel := bytes.IndexByte(data[start:open], '<')
	if rel < 0 {
		return data, nil
	}
	start += rel
	kept := make([]xml.Attr, 0, len(rootStart.Attr))
	stripped := false
	for _, attr := range rootStart.Attr {
		key := ""
		if attr.Name.Space == "xmlns" {
			key = "xmlns:" + attr.Name.Local
		} else if attr.Name.Space == "" && attr.Name.Local == "xmlns" {
			key = "xmlns"
		}
		if key != "" {
			if val, exists := inherited[key]; exists && val == attr.Value {
				stripped = true
				continue
			}
		}
		kept = append(kept, attr)
	}
	if !stripped {
		return data, nil
	}
	var openTag bytes.Buffer
	name := rootStart.Name.Local
	if rootStart.Name.Space != "" {
		name = rootStart.Name.Space + ":" + name
	}
	openTag.WriteByte('<')
	openTag.WriteString(name)
	for _, attr := range kept {
		key := attr.Name.Local
		if attr.Name.Space != "" {
			key = attr.Name.Space + ":" + key
		}
		openTag.WriteByte(' ')
		openTag.WriteString(key)
		openTag.WriteString(`="`)
		_ = xml.EscapeText(&openTag, []byte(attr.Value))
		openTag.WriteByte('"')
	}
	if open >= start+2 && data[open-2] == '/' {
		openTag.WriteString("/>")
	} else {
		openTag.WriteByte('>')
	}
	return editorPatchXML(data, []editorXMLPatch{{start, open, openTag.Bytes()}}), nil
}

// editorXMLGenerated 将自产标准片段用于指定命名空间，已标准化的旧版裁剪保持2016语义
// 入参: data 自产XML片段，不含待保留的源文件原文, namespace 目标命名空间
// 返回: []byte XML片段, error 解析错误
func editorXMLGenerated(data []byte, namespace string) ([]byte, error) {
	if namespace == ofdNamespace2016 || len(data) == 0 {
		return data, nil
	}
	header := []byte(`<context xmlns:ofd="` + ofdNamespace2016 + `">`)
	wrapped := append(bytes.Clone(header), bytes.TrimPrefix(data, []byte(xml.Header))...)
	end := len(wrapped)
	wrapped = append(wrapped, []byte(`</context>`)...)
	root, err := parseEditorXML(wrapped)
	if err != nil {
		return nil, err
	}
	prefix := editorXMLNamespacePrefix(root, "ofd")
	var patches []editorXMLPatch
	var visit func(*editorXML, bool) error
	visit = func(node *editorXML, declare bool) error {
		if node.name.Space != ofdNamespace2016 || namespace == ofdNamespaceLegacy && node.name.Local == "Clips" {
			value, err := editorXMLStandalone(wrapped[node.start:node.end], node)
			if err != nil {
				return err
			}
			patches = append(patches, editorXMLPatch{node.start, node.end, value})
			return nil
		}
		decoder := xml.NewDecoder(bytes.NewReader(wrapped[node.start:node.open]))
		token, err := decoder.RawToken()
		if err != nil {
			return err
		}
		start := token.(xml.StartElement)
		name := node.name.Local
		if namespace != "" {
			name = prefix + ":" + name
		}
		var output bytes.Buffer
		output.WriteString("<" + name)
		ofdDeclared := false
		for _, attr := range start.Attr {
			if attr.Name.Space == "xmlns" && attr.Name.Local == "ofd" {
				ofdDeclared = true
			}
			if namespace == "" && attr.Name.Space == "" && attr.Name.Local == "xmlns" {
				continue
			}
			key := attr.Name.Local
			if attr.Name.Space != "" {
				key = attr.Name.Space + ":" + key
			}
			output.WriteString(" " + key + `="`)
			_ = xml.EscapeText(&output, []byte(attr.Value))
			output.WriteByte('"')
		}
		if declare && !ofdDeclared {
			output.WriteString(` xmlns:ofd="` + ofdNamespace2016 + `"`)
		}
		if declare || namespace == "" {
			key := "xmlns"
			if namespace != "" {
				key = "xmlns:" + prefix
			}
			output.WriteString(" " + key + `="`)
			_ = xml.EscapeText(&output, []byte(namespace))
			output.WriteByte('"')
		}
		if node.open == node.end {
			output.WriteString("/>")
		} else {
			output.WriteByte('>')
			patches = append(patches, editorXMLPatch{node.close, node.end, []byte("</" + name + ">")})
		}
		patches = append(patches, editorXMLPatch{node.start, node.open, output.Bytes()})
		for _, child := range node.children {
			if err := visit(child, false); err != nil {
				return err
			}
		}
		return nil
	}
	for _, node := range root.children {
		if err := visit(node, true); err != nil {
			return nil, err
		}
	}
	patches = append(patches, editorXMLPatch{0, len(header), nil}, editorXMLPatch{end, len(wrapped), nil})
	return editorPatchXML(wrapped, patches), nil
}

// editorXMLNamespacePrefix 选择未被当前作用域及子树占用的命名空间前缀
// 入参: node 节点, base 首选前缀
// 返回: string 可用前缀
func editorXMLNamespacePrefix(node *editorXML, base string) string {
	used := make(map[string]bool)
	collect := func(current *editorXML) {
		for _, attr := range current.attrs {
			if attr.Name.Space == "xmlns" {
				used[attr.Name.Local] = true
			}
		}
	}
	for parent := node.parent; parent != nil; parent = parent.parent {
		collect(parent)
	}
	var visit func(*editorXML)
	visit = func(current *editorXML) {
		collect(current)
		for _, child := range current.children {
			visit(child)
		}
	}
	visit(node)
	prefix := base
	for index := 1; used[prefix]; index++ {
		prefix = base + strconv.Itoa(index)
	}
	return prefix
}

// child 查找OFD直接子节点
// 入参: name 节点名称
// 返回: *editorXML 节点，不存在时为nil
func (n *editorXML) child(name string) *editorXML {
	return n.childAt(name, 0)
}

// childAt 查找指定序号的OFD直接子节点
// 入参: name 节点名称, index 从0开始的节点序号
// 返回: *editorXML 节点，不存在时为nil
func (n *editorXML) childAt(name string, index int) *editorXML {
	for _, child := range n.children {
		if child.matchesOFD(name) {
			if index == 0 {
				return child
			}
			index--
		}
	}
	return nil
}

// attr 获取无命名空间的属性值
// 入参: name 属性名称
// 返回: string 属性值
func (n *editorXML) attr(name string) string {
	for _, attr := range n.attrs {
		if attr.Name.Space == "" && attr.Name.Local == name {
			return attr.Value
		}
	}
	return ""
}

// hasAttr 判断属性是否存在，区分空值与省略
// 入参: name 属性名称
// 返回: bool 是否存在
func (n *editorXML) hasAttr(name string) bool {
	return slices.ContainsFunc(n.attrs, func(attr xml.Attr) bool { return attr.Name.Space == "" && attr.Name.Local == name })
}

// ReadByte 读取XML词元字节，每4096字节检查取消状态
// 返回: byte 当前字节, error 取消或读取错误
func (r *editorXMLReader) ReadByte() (byte, error) {
	if r.offset&4095 == 0 {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
	}
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	b := r.data[r.offset]
	r.offset++
	return b, nil
}

// Read 读取XML原文字节并检查取消状态
// 入参: p 接收缓冲区
// 返回: int 已读字节数, error 取消或读取错误
func (r *editorXMLReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.offset:])
	r.offset += n
	return n, nil
}

// matchesOFD 匹配OFD节点，兼容与父节点一致的未知命名空间
// 入参: name 节点名称
// 返回: bool 是否匹配
func (n *editorXML) matchesOFD(name string) bool {
	if n.name.Local != name {
		return false
	}
	if n.parent == nil {
		return classifyOFDNamespace(n.name.Space) != ofdXMLUnknown
	}
	return ofdXMLChild(n.parent.name, n.name)
}

// hasOFDPrefixBinding 检查当前作用域是否已将ofd前缀绑定至目标命名空间
// 入参: space 目标命名空间
// 返回: bool 是否可直接复用父级ofd前缀声明
func (n *editorXML) hasOFDPrefixBinding(space string) bool {
	if n == nil || space == "" {
		return false
	}
	start := n
	if n.parent != nil {
		for _, attr := range n.attrs {
			if attr.Name.Space == "xmlns" && attr.Name.Local == "ofd" && attr.Value != space {
				return false
			}
		}
		start = n.parent
	}
	for cur := start; cur != nil; cur = cur.parent {
		for _, attr := range cur.attrs {
			if attr.Name.Space == "xmlns" && attr.Name.Local == "ofd" {
				return attr.Value == space
			}
		}
	}
	return false
}

// textXML 按所在节点的命名空间编码文本节点
// 入参: name 节点名称, value 文本
// 返回: []byte XML片段
func (n *editorXML) textXML(name, value string) []byte {
	var content bytes.Buffer
	_ = xml.EscapeText(&content, []byte(value))
	data, _ := n.containerXML(name, nil, content.Bytes())
	return data
}

// containerXML 按所在节点的命名空间封装子节点，不改写子节点原文
// 入参: name 节点名称, attrs 属性, content 子节点XML
// 返回: []byte XML片段, error 编码错误
func (n *editorXML) containerXML(name string, attrs ofdAttrs, content []byte) ([]byte, error) {
	var output bytes.Buffer
	if n.name.Space == "" {
		attrs = append(attrs, xml.Attr{Name: xml.Name{Local: "xmlns"}, Value: ""})
	} else {
		name = "ofd:" + name
		if !n.hasOFDPrefixBinding(n.name.Space) {
			attrs.add("xmlns:ofd", n.name.Space)
		}
	}
	value := struct {
		Content []byte `xml:",innerxml"`
	}{content}
	err := xml.NewEncoder(&output).EncodeElement(value, xml.StartElement{Name: xml.Name{Local: name}, Attr: attrs})
	return output.Bytes(), err
}
