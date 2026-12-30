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
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// structureMaxDepth 限制标引XML树的最大嵌套深度
const structureMaxDepth = 128

// 流式校验模式枚举
const (
	structureVerifyKnownResource structureVerifyMode = iota
	structureVerifyTextTag
	structureVerifyRichTextTag
	structureVerifyTableTag
	structureVerifyHeaderFooterTag
	structureVerifyBarcodeTag
	structureVerifyCanBind
	structureVerifyRootMatch
)

// structureVerifyMode 标识单遍流式标引校验的业务规则
type structureVerifyMode uint8

// structureRawAttr 保存标签扫描阶段的原始属性名与解码值
type structureRawAttr struct {
	prefix  []byte
	local   []byte
	value   string
	isXMLNS bool
}

// structureNSBinding 保存命名空间前缀栈条目
type structureNSBinding struct {
	prefix string
	uri    string
}

// structureBuildFrame 保存建树模式单层节点的瞬态状态
type structureBuildFrame struct {
	fullName    []byte
	name        string
	namespace   string
	attrs       []StructureAttribute
	nsMark      int
	childStart  int
	official    bool
	textStart   int
	textEnd     int
	hasText     bool
	useTextBuf  bool
	textBuilder *strings.Builder
}

// structureVerifyFrame 保存零建树流式校验模式的单层栈帧
type structureVerifyFrame struct {
	fullName      []byte
	local         string
	namespace     string
	nsMark        int
	childCount    int
	official      bool
	isObjectRef   bool
	pageRef       string
	hasPageRef    bool
	attrCount     int
	hasNonWS      bool
	captureText   bool
	textStart     int
	textEnd       int
	hasText       bool
	useTextBuf    bool
	invoiceObjRef bool
}

// structureXMLScanner 在UTF-8字节切片上执行零回溯标引XML扫描
type structureXMLScanner struct {
	ctx          context.Context
	data         []byte
	pos          int
	steps        int
	ns           []structureNSBinding
	rawAttrs     []structureRawAttr
	seenNames    []xml.Name
	seenMap      map[xml.Name]bool
	intern       map[string]string
	fallback     bool
	err          error
	textBufPool  []*strings.Builder
	streamBuf    strings.Builder
	rootBuf      strings.Builder
	entryBuf     strings.Builder
	hasRootText  bool
	rootTextFrom int
	rootTextTo   int
	useRootBuf   bool
}

// parseStructureFast 使用零回溯UTF-8字节扫描器构建标引树，遇非UTF-8或DTD时返回ok=false回退标准库
// 入参: ctx 取消Context, data 原始XML字节, tag 标引入口
// 返回: *StructureNode 根节点, bool 是否完成快速解析, error 解析或取消错误
func parseStructureFast(ctx context.Context, data []byte, tag CustomTag) (*StructureNode, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	if len(data) == 0 {
		return nil, true, fmt.Errorf("empty custom tag document")
	}
	if !structureFastEligible(data) {
		return nil, false, nil
	}
	s := structureXMLScanner{
		ctx:       ctx,
		data:      data,
		ns:        make([]structureNSBinding, 0, 8),
		rawAttrs:  make([]structureRawAttr, 0, 8),
		seenNames: make([]xml.Name, 0, 8),
		intern:    make(map[string]string, 16),
	}
	var stack [structureMaxDepth]structureBuildFrame
	depth := 0
	var root *StructureNode
	var rootNS string
	var rootOfficial bool
	pendingChildren := make([]StructureNode, 0, min(max(len(data)/128, 8), 4096))
	n := len(data)
	for s.pos < n {
		s.steps++
		if s.steps&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, true, err
			}
		}
		if data[s.pos] != '<' {
			textStart := s.pos
			rel := bytes.IndexByte(data[s.pos:], '<')
			var textEnd int
			if rel < 0 {
				textEnd = n
			} else {
				textEnd = s.pos + rel
			}
			s.pos = textEnd
			chunk := data[textStart:textEnd]
			if bytes.Contains(chunk, []byte("]]>")) {
				return nil, true, fmt.Errorf("XML syntax error: invalid ]]> in character data")
			}
			if depth == 0 {
				if !structureChunkAllWS(chunk, &s.fallback) {
					if s.fallback {
						return nil, false, nil
					}
					return nil, true, fmt.Errorf("text outside custom tag root")
				}
				continue
			}
			if !s.appendBuildText(&stack[depth-1], textStart, textEnd, false) {
				if s.fallback {
					return nil, false, nil
				}
				return nil, true, s.err
			}
			continue
		}
		if s.pos+1 >= n {
			return nil, true, fmt.Errorf("unexpected EOF in XML")
		}
		next := data[s.pos+1]
		if next == '/' {
			if depth == 0 {
				return nil, true, fmt.Errorf("XML syntax error: unexpected end element")
			}
			if !s.consumeEndTag(stack[depth-1].fullName) {
				if s.fallback {
					return nil, false, nil
				}
				return nil, true, s.err
			}
			node, err := s.finishBuildFrame(&stack[depth-1], &pendingChildren)
			if err != nil {
				return nil, true, err
			}
			depth--
			if depth == 0 {
				root = &node
			} else {
				pendingChildren = append(pendingChildren, node)
			}
			continue
		}
		if next == '!' {
			if s.pos+4 <= n && data[s.pos+2] == '-' && data[s.pos+3] == '-' {
				s.pos += 4
				if !s.skipComment() {
					if s.fallback {
						return nil, false, nil
					}
					return nil, true, s.err
				}
				continue
			}
			if s.pos+9 <= n && bytes.Equal(data[s.pos:s.pos+9], []byte("<![CDATA[")) {
				s.pos += 9
				rel := bytes.Index(data[s.pos:], []byte("]]>"))
				if rel < 0 {
					return nil, true, fmt.Errorf("XML syntax error: unclosed CDATA")
				}
				cdStart, cdEnd := s.pos, s.pos+rel
				s.pos = cdEnd + 3
				if depth == 0 {
					if !structureRawAllWS(data[cdStart:cdEnd]) {
						return nil, true, fmt.Errorf("text outside custom tag root")
					}
					continue
				}
				if !s.appendBuildText(&stack[depth-1], cdStart, cdEnd, true) {
					if s.fallback {
						return nil, false, nil
					}
					return nil, true, s.err
				}
				continue
			}
			return nil, false, nil
		}
		if next == '?' {
			s.pos += 2
			if !s.skipPI() {
				if s.fallback {
					return nil, false, nil
				}
				return nil, true, s.err
			}
			continue
		}
		if depth >= structureMaxDepth {
			return nil, true, fmt.Errorf("custom tag structure limit exceeded")
		}
		if depth == 0 && root != nil {
			return nil, true, fmt.Errorf("multiple custom tag roots")
		}
		fullName, local, space, attrs, nsMark, selfEnd, ok := s.parseStartTagBuild()
		if !ok {
			if s.fallback {
				return nil, false, nil
			}
			return nil, true, s.err
		}
		var official bool
		if depth == 0 {
			rootNS = space
			rootOfficial = structureOfficial(tag, rootNS)
			official = rootOfficial
		} else {
			official = stack[depth-1].official && space == rootNS
		}
		frame := &stack[depth]
		frame.fullName = fullName
		frame.name = local
		frame.namespace = space
		frame.attrs = attrs
		frame.nsMark = nsMark
		frame.childStart = len(pendingChildren)
		frame.official = official
		frame.hasText = false
		frame.useTextBuf = false
		frame.textStart = 0
		frame.textEnd = 0
		if selfEnd {
			node, err := s.finishBuildFrame(frame, &pendingChildren)
			if err != nil {
				return nil, true, err
			}
			if depth == 0 {
				root = &node
			} else {
				pendingChildren = append(pendingChildren, node)
			}
			continue
		}
		depth++
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	if depth != 0 {
		return nil, true, fmt.Errorf("XML syntax error: unexpected EOF")
	}
	if root == nil {
		return nil, true, fmt.Errorf("empty custom tag document")
	}
	if structureInvoiceReferences(root) {
		var bind func(*StructureNode)
		bind = func(node *StructureNode) {
			if node.Name == "ObjectRef" {
				for _, attr := range node.Attributes {
					if attr.Name == "PageRef" && attr.Namespace == "" {
						node.References = []StructureReference{{PageID: attr.Value, ObjectIDs: structureObjectIDs(node.Text)}}
					}
				}
			}
			for i := range node.Children {
				bind(&node.Children[i])
			}
		}
		bind(root)
	}
	return root, true, nil
}

// collectStructureReferencesStream 零建树单遍流式校验标引XML并提取可绑定ObjectRef列表
// 入参: ctx 取消Context, data 标引XML字节, tag 标引入口
// 返回: []StructureReference 提取的图元引用, error 解析、限额、非法ObjectRef或取消错误
func collectStructureReferencesStream(ctx context.Context, data []byte, tag CustomTag) ([]StructureReference, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	trimmed := bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty custom tag document")
	}
	if !structureFastEligible(trimmed) {
		return collectStructureReferencesFallback(ctx, data, tag)
	}
	refs, ok, err := collectStructureReferencesFast(ctx, trimmed, tag)
	if !ok {
		return collectStructureReferencesFallback(ctx, data, tag)
	}
	return refs, err
}

// collectStructureReferencesFallback 回退标准解析提取标引引用列表
// 入参: ctx 取消Context, data 原始XML字节, tag 标引入口
// 返回: []StructureReference 图元引用列表, error 解析或引用错误
func collectStructureReferencesFallback(ctx context.Context, data []byte, tag CustomTag) ([]StructureReference, error) {
	tree, err := parseStructureStd(ctx, data, tag)
	if err != nil {
		return nil, err
	}
	return collectStructureNodeRefs(ctx, tree, tag)
}

// collectStructureNodeRefs 遍历已解析标引树收集全部引用并校验ObjectRef叶子约束
// 入参: ctx 取消Context, root 标引根节点, tag 标引入口
// 返回: []StructureReference 图元引用列表, error 校验或取消错误
func collectStructureNodeRefs(ctx context.Context, root *StructureNode, tag CustomTag) ([]StructureReference, error) {
	var refs []StructureReference
	var collect func(*StructureNode, bool) error
	collect = func(node *StructureNode, official bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		official = official && node.Namespace == root.Namespace
		if official && node.Name == "ObjectRef" && len(node.Children) != 0 {
			return fmt.Errorf("ObjectRef cannot contain child nodes")
		}
		refs = append(refs, node.References...)
		for i := range node.Children {
			if err := collect(&node.Children[i], official); err != nil {
				return err
			}
		}
		return nil
	}
	if err := collect(root, structureOfficial(tag, root.Namespace) || structureInvoiceReferences(root)); err != nil {
		return nil, err
	}
	return refs, nil
}

// collectStructureReferencesFast 执行零建树单遍流式扫描并同步收集公文或发票ObjectRef引用
// 入参: ctx 取消Context, data 已去BOM的UTF-8字节, tag 标引入口
// 返回: []StructureReference 图元引用列表, bool 是否完成快速扫描, error 解析、约束或取消错误
func collectStructureReferencesFast(ctx context.Context, data []byte, tag CustomTag) ([]StructureReference, bool, error) {
	s := structureXMLScanner{
		ctx:       ctx,
		data:      data,
		ns:        make([]structureNSBinding, 0, 8),
		rawAttrs:  make([]structureRawAttr, 0, 8),
		seenNames: make([]xml.Name, 0, 8),
		intern:    make(map[string]string, 16),
	}
	var stack [structureMaxDepth]structureVerifyFrame
	depth := 0
	rootSeen := false
	var rootName, rootNS string
	var checkInvoice bool
	invoiceKnown := false
	invoiceValid := true
	invoiceRefs := 0
	var officialRefs []StructureReference
	var invRefs []StructureReference
	n := len(data)
	for s.pos < n {
		s.steps++
		if s.steps&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, true, err
			}
		}
		if data[s.pos] != '<' {
			textStart := s.pos
			rel := bytes.IndexByte(data[s.pos:], '<')
			var textEnd int
			if rel < 0 {
				textEnd = n
			} else {
				textEnd = s.pos + rel
			}
			s.pos = textEnd
			chunk := data[textStart:textEnd]
			if bytes.Contains(chunk, []byte("]]>")) {
				return nil, true, fmt.Errorf("XML syntax error: invalid ]]> in character data")
			}
			if depth == 0 {
				if !structureChunkAllWS(chunk, &s.fallback) {
					if s.fallback {
						return nil, false, nil
					}
					return nil, true, fmt.Errorf("text outside custom tag root")
				}
				continue
			}
			if !s.appendVerifyText(&stack[depth-1], depth, textStart, textEnd, false, structureVerifyCanBind) {
				if s.fallback {
					return nil, false, nil
				}
				return nil, true, s.err
			}
			continue
		}
		if s.pos+1 >= n {
			return nil, true, fmt.Errorf("unexpected EOF in XML")
		}
		next := data[s.pos+1]
		if next == '/' {
			if depth == 0 {
				return nil, true, fmt.Errorf("XML syntax error: unexpected end element")
			}
			frame := &stack[depth-1]
			if !s.consumeEndTag(frame.fullName) {
				if s.fallback {
					return nil, false, nil
				}
				return nil, true, s.err
			}
			if err := s.finishCollectFrame(frame, rootNS, checkInvoice, &invoiceValid, &invoiceRefs, &officialRefs, &invRefs); err != nil {
				return nil, true, err
			}
			depth--
			continue
		}
		if next == '!' {
			if s.pos+4 <= n && data[s.pos+2] == '-' && data[s.pos+3] == '-' {
				s.pos += 4
				if !s.skipComment() {
					if s.fallback {
						return nil, false, nil
					}
					return nil, true, s.err
				}
				continue
			}
			if s.pos+9 <= n && bytes.Equal(data[s.pos:s.pos+9], []byte("<![CDATA[")) {
				s.pos += 9
				rel := bytes.Index(data[s.pos:], []byte("]]>"))
				if rel < 0 {
					return nil, true, fmt.Errorf("XML syntax error: unclosed CDATA")
				}
				cdStart, cdEnd := s.pos, s.pos+rel
				s.pos = cdEnd + 3
				if depth == 0 {
					if !structureRawAllWS(data[cdStart:cdEnd]) {
						return nil, true, fmt.Errorf("text outside custom tag root")
					}
					continue
				}
				if !s.appendVerifyText(&stack[depth-1], depth, cdStart, cdEnd, true, structureVerifyCanBind) {
					if s.fallback {
						return nil, false, nil
					}
					return nil, true, s.err
				}
				continue
			}
			return nil, false, nil
		}
		if next == '?' {
			s.pos += 2
			if !s.skipPI() {
				if s.fallback {
					return nil, false, nil
				}
				return nil, true, s.err
			}
			continue
		}
		if depth >= structureMaxDepth {
			return nil, true, fmt.Errorf("custom tag structure limit exceeded")
		}
		if depth == 0 && rootSeen {
			return nil, true, fmt.Errorf("multiple custom tag roots")
		}
		fullName, local, space, attrCount, pageRef, hasPageRef, nsMark, selfEnd, ok := s.parseStartTagVerify()
		if !ok {
			if s.fallback {
				return nil, false, nil
			}
			return nil, true, s.err
		}
		var official bool
		if depth == 0 {
			rootSeen = true
			rootName, rootNS = local, space
			official = structureOfficial(tag, rootNS)
			if rootNS == ofdNamespace2016 && rootName == "root" {
				checkInvoice = true
			} else if (rootNS == structureNamespaceEInvoice2016 || rootNS == InvoiceStandardEDRM2019) && (rootName == "eInvoice" || rootName == "root") {
				checkInvoice = true
				invoiceKnown = rootName == "eInvoice"
			}
		} else {
			stack[depth-1].childCount++
			official = stack[depth-1].official && space == rootNS
			if checkInvoice && depth == 1 && local == "InvoiceNo" && space == rootNS {
				invoiceKnown = true
			}
		}
		isObjRef := official && local == "ObjectRef"
		invObjRef := checkInvoice && local == "ObjectRef" && (space == rootNS || space == ofdNamespace2016)
		capture := isObjRef || invObjRef
		frame := &stack[depth]
		frame.fullName = fullName
		frame.local = local
		frame.namespace = space
		frame.nsMark = nsMark
		frame.childCount = 0
		frame.official = official
		frame.isObjectRef = isObjRef
		frame.pageRef = pageRef
		frame.hasPageRef = hasPageRef
		frame.attrCount = attrCount
		frame.hasNonWS = false
		frame.captureText = capture
		frame.textStart = 0
		frame.textEnd = 0
		frame.hasText = false
		frame.useTextBuf = false
		frame.invoiceObjRef = invObjRef
		if capture {
			s.streamBuf.Reset()
		}
		if selfEnd {
			if err := s.finishCollectFrame(frame, rootNS, checkInvoice, &invoiceValid, &invoiceRefs, &officialRefs, &invRefs); err != nil {
				return nil, true, err
			}
			continue
		}
		depth++
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	if depth != 0 {
		return nil, true, fmt.Errorf("XML syntax error: unexpected EOF")
	}
	if !rootSeen {
		return nil, true, fmt.Errorf("empty custom tag document")
	}
	if checkInvoice && invoiceKnown && invoiceValid && invoiceRefs > 0 {
		return invRefs, true, nil
	}
	return officialRefs, true, nil
}

// encodeStructureNodeFast 零反射直写标引树为标准XML字节，语义与encodeStructureNodeContext完全一致
// 入参: ctx 取消Context, node 根节点
// 返回: []byte XML字节, error 校验、深度或取消错误
func encodeStructureNodeFast(ctx context.Context, node StructureNode) ([]byte, error) {
	var buf bytes.Buffer
	buf.Grow(256)
	var write func(StructureNode, int, string) error
	write = func(cur StructureNode, depth int, parentDefaultNS string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > structureMaxDepth {
			return fmt.Errorf("custom tag structure limit exceeded")
		}
		if err := validateStructureNode(cur); err != nil {
			return err
		}
		buf.WriteByte('<')
		nextDefaultNS := parentDefaultNS
		switch cur.Namespace {
		case XMLNamespace:
			buf.WriteString("xml:")
			buf.WriteString(cur.Name)
		case "":
			buf.WriteString(cur.Name)
			if depth == 1 || parentDefaultNS != "" {
				buf.WriteString(` xmlns=""`)
			}
			nextDefaultNS = ""
		default:
			buf.WriteString(cur.Name)
			if cur.Namespace != parentDefaultNS {
				buf.WriteString(` xmlns="`)
				writeXMLAttrEscaped(&buf, cur.Namespace)
				buf.WriteByte('"')
				nextDefaultNS = cur.Namespace
			}
		}
		var attrNS map[string]string
		nsSeq := 0
		for _, attr := range cur.Attributes {
			buf.WriteByte(' ')
			switch attr.Namespace {
			case "":
				buf.WriteString(attr.Name)
			case XMLNamespace:
				buf.WriteString("xml:")
				buf.WriteString(attr.Name)
			default:
				if attrNS == nil {
					attrNS = make(map[string]string, 2)
				}
				prefix, exists := attrNS[attr.Namespace]
				if !exists {
					nsSeq++
					prefix = "_ns" + strconv.Itoa(nsSeq)
					attrNS[attr.Namespace] = prefix
					buf.WriteString("xmlns:")
					buf.WriteString(prefix)
					buf.WriteString(`="`)
					writeXMLAttrEscaped(&buf, attr.Namespace)
					buf.WriteString(`" `)
				}
				buf.WriteString(prefix)
				buf.WriteByte(':')
				buf.WriteString(attr.Name)
			}
			buf.WriteString(`="`)
			writeXMLAttrEscaped(&buf, attr.Value)
			buf.WriteByte('"')
		}
		buf.WriteByte('>')
		if cur.Text != "" {
			writeXMLTextEscaped(&buf, cur.Text)
		}
		for i := range cur.Children {
			if err := write(cur.Children[i], depth+1, nextDefaultNS); err != nil {
				return err
			}
		}
		buf.WriteString("</")
		if cur.Namespace == XMLNamespace {
			buf.WriteString("xml:")
		}
		buf.WriteString(cur.Name)
		buf.WriteByte('>')
		return nil
	}
	if err := write(node, 1, ""); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeXMLAttrEscaped 按XML 1.0规范转义属性值字符串并追加至缓冲
// 入参: buf 目标缓冲, s 原始字符串
func writeXMLAttrEscaped(buf *bytes.Buffer, s string) {
	last := 0
	for i := 0; i < len(s); i++ {
		var esc string
		switch s[i] {
		case '"':
			esc = "&#34;"
		case '&':
			esc = "&amp;"
		case '<':
			esc = "&lt;"
		case '>':
			esc = "&gt;"
		case '\t':
			esc = "&#x9;"
		case '\n':
			esc = "&#xA;"
		case '\r':
			esc = "&#xD;"
		default:
			continue
		}
		buf.WriteString(s[last:i])
		buf.WriteString(esc)
		last = i + 1
	}
	buf.WriteString(s[last:])
}

// writeXMLTextEscaped 按XML 1.0规范转义元素字符数据并追加至缓冲
// 入参: buf 目标缓冲, s 原始字符串
func writeXMLTextEscaped(buf *bytes.Buffer, s string) {
	last := 0
	for i := 0; i < len(s); i++ {
		var esc string
		switch s[i] {
		case '&':
			esc = "&amp;"
		case '<':
			esc = "&lt;"
		case '>':
			esc = "&gt;"
		case '\r':
			esc = "&#xD;"
		default:
			continue
		}
		buf.WriteString(s[last:i])
		buf.WriteString(esc)
		last = i + 1
	}
	buf.WriteString(s[last:])
}

// verifyStructureStream 零构建StructureNode树地单遍流式校验标引XML的合法性与安全性
// 入参: ctx 取消Context, data 标引XML字节, tag 标引入口, mode 校验模式
// 返回: bool 是否通过安全规则, error XML解析或取消错误
func verifyStructureStream(ctx context.Context, data []byte, tag CustomTag, mode structureVerifyMode) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	trimmed := bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	if len(trimmed) == 0 {
		return false, fmt.Errorf("empty custom tag document")
	}
	if !structureFastEligible(trimmed) {
		return verifyStructureFallback(ctx, data, tag, mode)
	}
	safe, ok, err := verifyStructureStreamFast(ctx, trimmed, tag, mode)
	if !ok {
		return verifyStructureFallback(ctx, data, tag, mode)
	}
	return safe, err
}

// verifyStructureFallback 遇到非UTF-8或DTD时回退标准解析路径完成语义一致的安全校验
// 入参: ctx 取消Context, data 原始XML字节, tag 标引入口, mode 校验模式
// 返回: bool 是否通过安全规则, error 解析或取消错误
func verifyStructureFallback(ctx context.Context, data []byte, tag CustomTag, mode structureVerifyMode) (bool, error) {
	root, err := parseStructureStd(ctx, data, tag)
	if err != nil {
		return false, err
	}
	switch mode {
	case structureVerifyTextTag:
		if root.Name != "Text" || root.Namespace != textNamespace || len(root.Attributes) != 0 || !textMetadataFontSafe(root.Text) {
			return false, nil
		}
		for _, child := range root.Children {
			if child.Name != "ObjectRef" || child.Namespace != textNamespace || len(child.Children) != 0 || len(child.Attributes) != 1 || child.Attributes[0].Namespace != "" || child.Attributes[0].Name != "PageRef" {
				return false, nil
			}
		}
		return true, nil
	case structureVerifyRichTextTag:
		if root.Name != "RichText" || root.Namespace != richTextNamespace || len(root.Attributes) != 0 {
			return false, nil
		}
		if isRichTextAggregateRoot(root) {
			for _, item := range root.Children {
				if item.Name != "Entry" || item.Namespace != richTextNamespace || len(item.Attributes) != 0 || !richTextMetadataFontSafe(item.Text) {
					return false, nil
				}
				for _, child := range item.Children {
					if child.Name != "ObjectRef" || child.Namespace != richTextNamespace || len(child.Children) != 0 || len(child.Attributes) != 1 || child.Attributes[0].Namespace != "" || child.Attributes[0].Name != "PageRef" {
						return false, nil
					}
				}
			}
			return true, nil
		}
		if !richTextMetadataFontSafe(root.Text) {
			return false, nil
		}
		for _, child := range root.Children {
			if child.Name != "ObjectRef" || child.Namespace != richTextNamespace || len(child.Children) != 0 || len(child.Attributes) != 1 || child.Attributes[0].Namespace != "" || child.Attributes[0].Name != "PageRef" {
				return false, nil
			}
		}
		return true, nil
	case structureVerifyTableTag:
		if root.Name != "Table" || root.Namespace != tableNamespace || len(root.Attributes) != 0 || strings.TrimSpace(root.Text) != "" {
			return false, nil
		}
		for _, item := range root.Children {
			if item.Name != "Entry" || item.Namespace != tableNamespace || len(item.Attributes) != 0 || !tableMetadataFontSafe(item.Text) {
				return false, nil
			}
			for _, child := range item.Children {
				if child.Name != "ObjectRef" || child.Namespace != tableNamespace || len(child.Children) != 0 || len(child.Attributes) != 1 || child.Attributes[0].Namespace != "" || child.Attributes[0].Name != "PageRef" {
					return false, nil
				}
			}
		}
		return true, nil
	case structureVerifyHeaderFooterTag:
		if root.Name != "HeaderFooter" || root.Namespace != headerFooterNamespace || len(root.Attributes) != 0 || strings.TrimSpace(root.Text) != "" {
			return false, nil
		}
		for _, item := range root.Children {
			if item.Name != "Entry" || item.Namespace != headerFooterNamespace || len(item.Attributes) != 0 || !headerFooterMetadataFontSafe(item.Text) {
				return false, nil
			}
			for _, child := range item.Children {
				if child.Name != "ObjectRef" || child.Namespace != headerFooterNamespace || len(child.Children) != 0 || len(child.Attributes) != 1 || child.Attributes[0].Namespace != "" || child.Attributes[0].Name != "PageRef" {
					return false, nil
				}
			}
		}
		return true, nil
	case structureVerifyBarcodeTag:
		if root.Name != "Barcode" || root.Namespace != barcodeNamespace || len(root.Attributes) != 0 || strings.TrimSpace(root.Text) != "" {
			return false, nil
		}
		for _, item := range root.Children {
			if item.Name != "Entry" || item.Namespace != barcodeNamespace || len(item.Attributes) != 0 || !barcodeMetadataFontSafe(item.Text) {
				return false, nil
			}
			for _, child := range item.Children {
				if child.Name != "ObjectRef" || child.Namespace != barcodeNamespace || len(child.Children) != 0 || len(child.Attributes) != 1 || child.Attributes[0].Namespace != "" || child.Attributes[0].Name != "PageRef" {
					return false, nil
				}
			}
		}
		return true, nil
	case structureVerifyCanBind:
		return structureOfficial(tag, root.Namespace) || structureInvoiceReferences(root), nil
	case structureVerifyRootMatch:
		if tag.TypeID == textTagType && tag.NameSpace == textNamespace {
			return root.Name == "Text" && root.Namespace == textNamespace, nil
		}
		if tag.TypeID == richTextTagType && tag.NameSpace == richTextNamespace {
			return root.Name == "RichText" && root.Namespace == richTextNamespace, nil
		}
		if tag.TypeID == tableTagType && tag.NameSpace == tableNamespace {
			return root.Name == "Table" && root.Namespace == tableNamespace, nil
		}
		if tag.TypeID == headerFooterTagType && tag.NameSpace == headerFooterNamespace {
			return root.Name == "HeaderFooter" && root.Namespace == headerFooterNamespace, nil
		}
		if tag.TypeID == barcodeTagType && tag.NameSpace == barcodeNamespace {
			return root.Name == "Barcode" && root.Namespace == barcodeNamespace, nil
		}
		return false, nil
	default:
		return knownResourceSafeCustomTag(tag, root), nil
	}
}

// verifyStructureStreamFast 执行零节点分配的单遍流式XML校验与规则判定
// 入参: ctx 取消Context, data 已去BOM的UTF-8字节, tag 标引入口, mode 校验模式
// 返回: bool 是否安全, bool 是否完成快速校验, error 解析或取消错误
func verifyStructureStreamFast(ctx context.Context, data []byte, tag CustomTag, mode structureVerifyMode) (bool, bool, error) {
	s := structureXMLScanner{
		ctx:       ctx,
		data:      data,
		ns:        make([]structureNSBinding, 0, 8),
		rawAttrs:  make([]structureRawAttr, 0, 8),
		seenNames: make([]xml.Name, 0, 8),
		intern:    make(map[string]string, 16),
	}
	var stack [structureMaxDepth]structureVerifyFrame
	depth := 0
	rootSeen := false
	var rootName, rootNS string
	var rootAttrCount, rootChildCount int
	var rootNonWS bool
	var checkInvoice bool
	invoiceKnown := false
	invoiceValid := true
	invoiceRefs := 0
	safe := true
	richSawEntry := false
	richSawObjRef := false
	n := len(data)
	for s.pos < n {
		s.steps++
		if s.steps&255 == 0 {
			if err := ctx.Err(); err != nil {
				return false, true, err
			}
		}
		if data[s.pos] != '<' {
			textStart := s.pos
			rel := bytes.IndexByte(data[s.pos:], '<')
			var textEnd int
			if rel < 0 {
				textEnd = n
			} else {
				textEnd = s.pos + rel
			}
			s.pos = textEnd
			chunk := data[textStart:textEnd]
			if bytes.Contains(chunk, []byte("]]>")) {
				return false, true, fmt.Errorf("XML syntax error: invalid ]]> in character data")
			}
			if depth == 0 {
				if !structureChunkAllWS(chunk, &s.fallback) {
					if s.fallback {
						return false, false, nil
					}
					return false, true, fmt.Errorf("text outside custom tag root")
				}
				continue
			}
			if !s.appendVerifyText(&stack[depth-1], depth, textStart, textEnd, false, mode) {
				if s.fallback {
					return false, false, nil
				}
				return false, true, s.err
			}
			continue
		}
		if s.pos+1 >= n {
			return false, true, fmt.Errorf("unexpected EOF in XML")
		}
		next := data[s.pos+1]
		if next == '/' {
			if depth == 0 {
				return false, true, fmt.Errorf("XML syntax error: unexpected end element")
			}
			frame := &stack[depth-1]
			if !s.consumeEndTag(frame.fullName) {
				if s.fallback {
					return false, false, nil
				}
				return false, true, s.err
			}
			if err := s.finishVerifyFrame(frame, depth, rootNS, mode, checkInvoice, &invoiceValid, &invoiceRefs, &safe, &rootNonWS); err != nil {
				return false, true, err
			}
			depth--
			continue
		}
		if next == '!' {
			if s.pos+4 <= n && data[s.pos+2] == '-' && data[s.pos+3] == '-' {
				s.pos += 4
				if !s.skipComment() {
					if s.fallback {
						return false, false, nil
					}
					return false, true, s.err
				}
				continue
			}
			if s.pos+9 <= n && bytes.Equal(data[s.pos:s.pos+9], []byte("<![CDATA[")) {
				s.pos += 9
				rel := bytes.Index(data[s.pos:], []byte("]]>"))
				if rel < 0 {
					return false, true, fmt.Errorf("XML syntax error: unclosed CDATA")
				}
				cdStart, cdEnd := s.pos, s.pos+rel
				s.pos = cdEnd + 3
				if depth == 0 {
					if !structureRawAllWS(data[cdStart:cdEnd]) {
						return false, true, fmt.Errorf("text outside custom tag root")
					}
					continue
				}
				if !s.appendVerifyText(&stack[depth-1], depth, cdStart, cdEnd, true, mode) {
					if s.fallback {
						return false, false, nil
					}
					return false, true, s.err
				}
				continue
			}
			return false, false, nil
		}
		if next == '?' {
			s.pos += 2
			if !s.skipPI() {
				if s.fallback {
					return false, false, nil
				}
				return false, true, s.err
			}
			continue
		}
		if depth >= structureMaxDepth {
			return false, true, fmt.Errorf("custom tag structure limit exceeded")
		}
		if depth == 0 && rootSeen {
			return false, true, fmt.Errorf("multiple custom tag roots")
		}
		fullName, local, space, attrCount, pageRef, hasPageRef, nsMark, selfEnd, ok := s.parseStartTagVerify()
		if !ok {
			if s.fallback {
				return false, false, nil
			}
			return false, true, s.err
		}
		var official bool
		if depth == 0 {
			rootSeen = true
			rootName, rootNS, rootAttrCount = local, space, attrCount
			official = structureOfficial(tag, rootNS)
			switch mode {
			case structureVerifyTextTag:
				if rootName != "Text" || rootNS != textNamespace || rootAttrCount != 0 {
					safe = false
				}
			case structureVerifyRichTextTag:
				if rootName != "RichText" || rootNS != richTextNamespace || rootAttrCount != 0 {
					safe = false
				}
			case structureVerifyTableTag:
				if rootName != "Table" || rootNS != tableNamespace || rootAttrCount != 0 {
					safe = false
				}
			case structureVerifyHeaderFooterTag:
				if rootName != "HeaderFooter" || rootNS != headerFooterNamespace || rootAttrCount != 0 {
					safe = false
				}
			case structureVerifyBarcodeTag:
				if rootName != "Barcode" || rootNS != barcodeNamespace || rootAttrCount != 0 {
					safe = false
				}
			case structureVerifyCanBind:
				if !official {
					if rootNS == ofdNamespace2016 && rootName == "root" {
						checkInvoice = true
					} else if (rootNS == structureNamespaceEInvoice2016 || rootNS == InvoiceStandardEDRM2019) && (rootName == "eInvoice" || rootName == "root") {
						checkInvoice = true
						invoiceKnown = rootName == "eInvoice"
					}
				}
			case structureVerifyRootMatch:
				if tag.TypeID == textTagType && tag.NameSpace == textNamespace {
					safe = rootName == "Text" && rootNS == textNamespace
				} else if tag.TypeID == richTextTagType && tag.NameSpace == richTextNamespace {
					safe = rootName == "RichText" && rootNS == richTextNamespace
				} else if tag.TypeID == tableTagType && tag.NameSpace == tableNamespace {
					safe = rootName == "Table" && rootNS == tableNamespace
				} else if tag.TypeID == headerFooterTagType && tag.NameSpace == headerFooterNamespace {
					safe = rootName == "HeaderFooter" && rootNS == headerFooterNamespace
				} else if tag.TypeID == barcodeTagType && tag.NameSpace == barcodeNamespace {
					safe = rootName == "Barcode" && rootNS == barcodeNamespace
				} else {
					safe = false
				}
			case structureVerifyKnownResource:
				if !isKnownResourceSafeTagMeta(tag) {
					safe = false
				} else if !(tag.TypeID == pdfMetadataTagType && (tag.NameSpace == pdfMetadataRDF || tag.NameSpace == pdfMetadataXML) && (rootNS == pdfMetadataRDF || rootNS == pdfMetadataXML)) {
					if strings.TrimSpace(tag.NameSpace) != "" && rootNS != tag.NameSpace {
						safe = false
					} else if tag.TypeID == structureTypeInvoice || !official {
						if rootNS == ofdNamespace2016 && rootName == "root" {
							checkInvoice = true
						} else if (rootNS == structureNamespaceEInvoice2016 || rootNS == InvoiceStandardEDRM2019) && (rootName == "eInvoice" || rootName == "root") {
							checkInvoice = true
							invoiceKnown = rootName == "eInvoice"
						}
					}
				}
			}
		} else {
			stack[depth-1].childCount++
			if depth == 1 {
				rootChildCount++
			}
			official = stack[depth-1].official && space == rootNS
			if checkInvoice && depth == 1 && local == "InvoiceNo" && space == rootNS {
				invoiceKnown = true
			}
			switch mode {
			case structureVerifyTextTag:
				if depth == 1 {
					if local != "ObjectRef" || space != textNamespace || attrCount != 1 || !hasPageRef {
						safe = false
					}
				} else {
					safe = false
				}
			case structureVerifyRichTextTag:
				if depth == 1 {
					if local == "Entry" && space == richTextNamespace && attrCount == 0 {
						richSawEntry = true
					} else if local == "ObjectRef" && space == richTextNamespace && attrCount == 1 && hasPageRef {
						richSawObjRef = true
					} else {
						safe = false
					}
				} else if depth == 2 {
					if !richSawEntry || stack[1].local != "Entry" || local != "ObjectRef" || space != richTextNamespace || attrCount != 1 || !hasPageRef {
						safe = false
					}
				} else {
					safe = false
				}
			case structureVerifyTableTag:
				if depth == 1 {
					if local != "Entry" || space != tableNamespace || attrCount != 0 {
						safe = false
					}
				} else if depth == 2 {
					if stack[1].local != "Entry" || local != "ObjectRef" || space != tableNamespace || attrCount != 1 || !hasPageRef {
						safe = false
					}
				} else {
					safe = false
				}
			case structureVerifyHeaderFooterTag:
				if depth == 1 {
					if local != "Entry" || space != headerFooterNamespace || attrCount != 0 {
						safe = false
					}
				} else if depth == 2 {
					if stack[1].local != "Entry" || local != "ObjectRef" || space != headerFooterNamespace || attrCount != 1 || !hasPageRef {
						safe = false
					}
				} else {
					safe = false
				}
			case structureVerifyBarcodeTag:
				if depth == 1 {
					if local != "Entry" || space != barcodeNamespace || attrCount != 0 {
						safe = false
					}
				} else if depth == 2 {
					if stack[1].local != "Entry" || local != "ObjectRef" || space != barcodeNamespace || attrCount != 1 || !hasPageRef {
						safe = false
					}
				} else {
					safe = false
				}
			}
		}
		isObjRef := official && local == "ObjectRef"
		invObjRef := checkInvoice && local == "ObjectRef" && (space == rootNS || space == ofdNamespace2016)
		capture := isObjRef || invObjRef || mode == structureVerifyTextTag && depth == 0 || mode == structureVerifyRichTextTag && (depth == 0 || depth == 1 && local == "Entry") || (mode == structureVerifyTableTag || mode == structureVerifyHeaderFooterTag || mode == structureVerifyBarcodeTag) && depth == 1 && local == "Entry"
		frame := &stack[depth]
		frame.fullName = fullName
		frame.local = local
		frame.namespace = space
		frame.nsMark = nsMark
		frame.childCount = 0
		frame.official = official
		frame.isObjectRef = isObjRef
		frame.pageRef = pageRef
		frame.hasPageRef = hasPageRef
		frame.attrCount = attrCount
		frame.hasNonWS = false
		frame.captureText = capture
		frame.textStart = 0
		frame.textEnd = 0
		frame.hasText = false
		frame.useTextBuf = false
		frame.invoiceObjRef = invObjRef
		if capture {
			if (mode == structureVerifyRichTextTag || mode == structureVerifyTableTag || mode == structureVerifyHeaderFooterTag || mode == structureVerifyBarcodeTag) && depth == 1 && local == "Entry" {
				s.entryBuf.Reset()
			} else if isObjRef || invObjRef {
				s.streamBuf.Reset()
			}
		}
		if selfEnd {
			if err := s.finishVerifyFrame(frame, depth+1, rootNS, mode, checkInvoice, &invoiceValid, &invoiceRefs, &safe, &rootNonWS); err != nil {
				return false, true, err
			}
			continue
		}
		depth++
	}
	if err := ctx.Err(); err != nil {
		return false, true, err
	}
	if depth != 0 {
		return false, true, fmt.Errorf("XML syntax error: unexpected EOF")
	}
	if !rootSeen {
		return false, true, fmt.Errorf("empty custom tag document")
	}
	switch mode {
	case structureVerifyTextTag:
		if !safe {
			return false, true, nil
		}
		return textMetadataFontSafe(s.rootTextString()), true, nil
	case structureVerifyRichTextTag:
		if !safe || richSawEntry && richSawObjRef {
			return false, true, nil
		}
		if richSawEntry {
			return !rootNonWS, true, nil
		}
		return richTextMetadataFontSafe(s.rootTextString()), true, nil
	case structureVerifyTableTag, structureVerifyHeaderFooterTag, structureVerifyBarcodeTag:
		if !safe || rootNonWS {
			return false, true, nil
		}
		return true, true, nil
	case structureVerifyCanBind:
		return structureOfficial(tag, rootNS) || checkInvoice && invoiceKnown && invoiceValid && invoiceRefs > 0, true, nil
	case structureVerifyRootMatch:
		return safe, true, nil
	default:
		if !safe {
			return false, true, nil
		}
		if tag.TypeID == pdfMetadataTagType && (tag.NameSpace == pdfMetadataRDF || tag.NameSpace == pdfMetadataXML) && (rootNS == pdfMetadataRDF || rootNS == pdfMetadataXML) {
			return true, true, nil
		}
		invoiceMatch := checkInvoice && invoiceKnown && invoiceValid && invoiceRefs > 0
		if tag.TypeID == structureTypeInvoice {
			if invoiceMatch {
				return true, true, nil
			}
			return rootName == "eInvoice" && rootChildCount == 0 && !rootNonWS && (rootNS == "" || rootNS == structureNamespaceEInvoice2016 || rootNS == InvoiceStandardEDRM2019), true, nil
		}
		if structureOfficial(tag, rootNS) {
			return true, true, nil
		}
		if strings.TrimSpace(rootNS) == "" || rootNS != tag.NameSpace {
			return false, true, nil
		}
		return invoiceMatch || tag.TypeID == pdfAuxiliaryTagType && rootNS == pdfStructureNamespace || tag.TypeID == pdfInformationTagType && rootNS == pdfInformationNamespace, true, nil
	}
}

// structureFastEligible 快速判断XML字节是否满足UTF-8无DTD直接扫描前置条件
// 入参: data 已去UTF-8 BOM的原始字节
// 返回: bool 是否可进入快速字节扫描器
func structureFastEligible(data []byte) bool {
	if len(data) >= 2 && (data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0) {
		return false
	}
	if bytes.Contains(data, []byte("<!DOCTYPE")) || bytes.Contains(data, []byte("<!ENTITY")) {
		return false
	}
	return true
}

// structureASCIINameValid 校验ASCII XML名称的合法性
// 入参: name 原始字节切片
// 返回: bool 是否合法
func structureASCIINameValid(name []byte) bool {
	if len(name) == 0 {
		return false
	}
	c0 := name[0]
	if !(c0 >= 'A' && c0 <= 'Z' || c0 >= 'a' && c0 <= 'z' || c0 == '_') {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

// xmlDeclUTF8 检查XML声明体中是否未指定编码或指定为UTF-8
// 入参: body <?xml与?>之间的字节内容
// 返回: bool 是否为UTF-8编码
func xmlDeclUTF8(body []byte) bool {
	idx := bytes.Index(body, []byte("encoding"))
	if idx < 0 {
		return true
	}
	p := idx + len("encoding")
	for p < len(body) && (body[p] == ' ' || body[p] == '\t' || body[p] == '\r' || body[p] == '\n') {
		p++
	}
	if p >= len(body) || body[p] != '=' {
		return true
	}
	p++
	for p < len(body) && (body[p] == ' ' || body[p] == '\t' || body[p] == '\r' || body[p] == '\n') {
		p++
	}
	if p >= len(body) || body[p] != '"' && body[p] != '\'' {
		return false
	}
	quote := body[p]
	p++
	end := bytes.IndexByte(body[p:], quote)
	if end < 0 {
		return false
	}
	enc := strings.TrimSpace(string(body[p : p+end]))
	return enc == "" || strings.EqualFold(enc, "utf-8") || strings.EqualFold(enc, "utf8")
}

// structureRawAllWS 判断原始字节切片是否仅包含XML空白字符
// 入参: raw 字节切片
// 返回: bool 是否全为空白
func structureRawAllWS(raw []byte) bool {
	for _, b := range raw {
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			return false
		}
	}
	return true
}

// structureChunkAllWS 判断根外文本块在实体解码后是否仅包含XML空白字符
// 入参: chunk 文本字节切片, fallback 遇未知实体时置true
// 返回: bool 是否全为空白
func structureChunkAllWS(chunk []byte, fallback *bool) bool {
	hasEntity := false
	for _, b := range chunk {
		if b == '&' {
			hasEntity = true
			break
		}
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			return false
		}
	}
	if !hasEntity {
		return true
	}
	decoded, ok := decodeXMLTextChunk(chunk)
	if !ok {
		*fallback = true
		return false
	}
	return strings.Trim(decoded, " \t\r\n") == ""
}

// validEditorResourceIDBytes 零分配校验十进制正uint32图元或资源标识
// 入参: raw 待校验字节切片
// 返回: bool 是否为合法非零ST_ID
func validEditorResourceIDBytes(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var v uint64
	for _, b := range raw {
		if b < '0' || b > '9' {
			return false
		}
		v = v*10 + uint64(b-'0')
		if v > maxUnitID {
			return false
		}
	}
	return v != 0
}

// validateStructureObjectIDsBytes 零分配校验ObjectRef原始字节文本中的图元标识列表
// 入参: raw ObjectRef文本字节切片
// 返回: error 校验失败错误
func validateStructureObjectIDsBytes(raw []byte) error {
	count := 0
	i := 0
	n := len(raw)
	for i < n {
		for i < n && (raw[i] == ',' || raw[i] == ' ' || raw[i] == '\n' || raw[i] == '\r' || raw[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		start := i
		for i < n && raw[i] != ',' && raw[i] != ' ' && raw[i] != '\n' && raw[i] != '\r' && raw[i] != '\t' {
			i++
		}
		tok := raw[start:i]
		if !validEditorResourceIDBytes(tok) {
			return fmt.Errorf("invalid custom tag object identifier: %s", string(tok))
		}
		count++
	}
	if count == 0 {
		return fmt.Errorf("custom tag ObjectRef requires PageRef and object identifiers")
	}
	return nil
}

// validateStructureObjectIDsString 零分配校验ObjectRef字符串中的图元标识列表
// 入参: value ObjectRef文本
// 返回: error 校验失败错误
func validateStructureObjectIDsString(value string) error {
	count := 0
	i := 0
	n := len(value)
	for i < n {
		for i < n && (value[i] == ',' || value[i] == ' ' || value[i] == '\n' || value[i] == '\r' || value[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		start := i
		for i < n && value[i] != ',' && value[i] != ' ' && value[i] != '\n' && value[i] != '\r' && value[i] != '\t' {
			i++
		}
		tok := value[start:i]
		id, err := strconv.ParseUint(tok, 10, 32)
		if err != nil || id == 0 {
			return fmt.Errorf("invalid custom tag object identifier: %s", tok)
		}
		count++
	}
	if count == 0 {
		return fmt.Errorf("custom tag ObjectRef requires PageRef and object identifiers")
	}
	return nil
}

// parseStructureStd 使用标准encoding/xml回退解析非UTF-8或含DTD的标引XML
// 入参: ctx 取消Context, data 标引XML, tag 标引入口
// 返回: *StructureNode 根节点, error 解析、限额或取消错误
func parseStructureStd(ctx context.Context, data []byte, tag CustomTag) (*StructureNode, error) {
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	d := xml.NewDecoder(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx})
	var root *StructureNode
	var stack []*StructureNode
	var text []*strings.Builder
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		token, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch token := token.(type) {
		case xml.StartElement:
			if len(stack) >= structureMaxDepth {
				return nil, fmt.Errorf("custom tag structure limit exceeded")
			}
			if len(stack) == len(text) {
				text = append(text, new(strings.Builder))
			}
			node := StructureNode{Name: token.Name.Local, Namespace: token.Name.Space}
			attributes := make(map[xml.Name]bool, len(token.Attr))
			for _, attr := range token.Attr {
				if attributes[attr.Name] {
					return nil, fmt.Errorf("duplicate custom tag attribute")
				}
				attributes[attr.Name] = true
				if attr.Name.Space != "xmlns" && !(attr.Name.Space == "" && attr.Name.Local == "xmlns") {
					node.Attributes = append(node.Attributes, StructureAttribute{Name: attr.Name.Local, Namespace: attr.Name.Space, Value: attr.Value})
				}
			}
			if len(stack) == 0 {
				if root != nil {
					return nil, fmt.Errorf("multiple custom tag roots")
				}
				root = &node
				stack = append(stack, root)
			} else {
				parent := stack[len(stack)-1]
				parent.Children = append(parent.Children, node)
				stack = append(stack, &parent.Children[len(parent.Children)-1])
			}
		case xml.CharData:
			if len(stack) > 0 {
				text[len(stack)-1].Write(token)
			} else if strings.Trim(string(token), " \t\r\n") != "" {
				return nil, fmt.Errorf("text outside custom tag root")
			}
		case xml.EndElement:
			node := stack[len(stack)-1]
			builder := text[len(stack)-1]
			node.Text = builder.String()
			builder.Reset()
			official := structureOfficial(tag, root.Namespace)
			for _, parent := range stack {
				official = official && parent.Namespace == root.Namespace
			}
			if official && node.Name == "ObjectRef" && len(node.Children) == 0 {
				var page string
				for _, attr := range node.Attributes {
					if attr.Name == "PageRef" && attr.Namespace == "" {
						page = attr.Value
					}
				}
				ids := structureObjectIDs(node.Text)
				if editorResourceID(page) == "" || len(ids) == 0 {
					return nil, fmt.Errorf("custom tag ObjectRef requires PageRef and object identifiers")
				}
				for _, id := range ids {
					if editorResourceID(id) == "" {
						return nil, fmt.Errorf("invalid custom tag object identifier: %s", id)
					}
				}
				node.References = []StructureReference{{PageID: page, ObjectIDs: ids}}
			}
			stack = stack[:len(stack)-1]
		}
	}
	if root == nil {
		return nil, fmt.Errorf("empty custom tag document")
	}
	if structureInvoiceReferences(root) {
		var bind func(*StructureNode)
		bind = func(node *StructureNode) {
			if node.Name == "ObjectRef" {
				for _, attr := range node.Attributes {
					if attr.Name == "PageRef" && attr.Namespace == "" {
						node.References = []StructureReference{{PageID: attr.Value, ObjectIDs: structureObjectIDs(node.Text)}}
					}
				}
			}
			for i := range node.Children {
				bind(&node.Children[i])
			}
		}
		bind(root)
	}
	return root, nil
}

// finishCollectFrame 闭合引用收集模式的栈帧并记录ObjectRef引用
// 入参: frame 当前栈帧, rootNS 根命名空间, checkInvoice 是否校验发票结构, invoiceValid 发票有效标志指针, invoiceRefs 发票引用计数指针, officialRefs 公文引用输出, invRefs 发票引用输出
// 返回: error 校验错误
func (s *structureXMLScanner) finishCollectFrame(frame *structureVerifyFrame, rootNS string, checkInvoice bool, invoiceValid *bool, invoiceRefs *int, officialRefs, invRefs *[]StructureReference) error {
	s.popNS(frame.nsMark)
	var text string
	if frame.isObjectRef || frame.invoiceObjRef {
		if frame.useTextBuf {
			text = s.streamBuf.String()
		} else if frame.hasText {
			text = string(s.data[frame.textStart:frame.textEnd])
		}
	}
	if frame.isObjectRef {
		if frame.childCount != 0 {
			return fmt.Errorf("ObjectRef cannot contain child nodes")
		}
		ids := structureObjectIDs(text)
		if editorResourceID(frame.pageRef) == "" || len(ids) == 0 {
			return fmt.Errorf("custom tag ObjectRef requires PageRef and object identifiers")
		}
		for _, id := range ids {
			if editorResourceID(id) == "" {
				return fmt.Errorf("invalid custom tag object identifier: %s", id)
			}
		}
		*officialRefs = append(*officialRefs, StructureReference{PageID: frame.pageRef, ObjectIDs: ids})
	}
	if checkInvoice && *invoiceValid {
		if frame.invoiceObjRef {
			ids := structureObjectIDs(text)
			okIDs := frame.childCount == 0 && len(ids) != 0 && editorResourceID(frame.pageRef) != ""
			if okIDs {
				for _, id := range ids {
					if editorResourceID(id) == "" {
						okIDs = false
						break
					}
				}
			}
			if !okIDs {
				*invoiceValid = false
			} else {
				*invoiceRefs++
				*invRefs = append(*invRefs, StructureReference{PageID: frame.pageRef, ObjectIDs: ids})
			}
		} else if frame.namespace != rootNS {
			*invoiceValid = false
		} else if frame.local == "ObjectData" {
			if frame.childCount != 0 {
				*invoiceValid = false
			}
		} else if frame.hasNonWS {
			*invoiceValid = false
		}
	}
	return nil
}

// finishBuildFrame 闭合建树模式当前栈帧并生成StructureNode，精准一次分配Children切片
// 入参: frame 当前栈帧, pendingChildren 平铺子节点暂存缓冲指针
// 返回: StructureNode 完整节点, error 校验错误
func (s *structureXMLScanner) finishBuildFrame(frame *structureBuildFrame, pendingChildren *[]StructureNode) (StructureNode, error) {
	s.popNS(frame.nsMark)
	var text string
	if frame.useTextBuf {
		text = frame.textBuilder.String()
		frame.textBuilder.Reset()
		s.textBufPool = append(s.textBufPool, frame.textBuilder)
		frame.textBuilder = nil
	} else if frame.hasText {
		text = string(s.data[frame.textStart:frame.textEnd])
	}
	childCount := len(*pendingChildren) - frame.childStart
	var children []StructureNode
	if childCount > 0 {
		children = make([]StructureNode, childCount)
		copy(children, (*pendingChildren)[frame.childStart:])
		clear((*pendingChildren)[frame.childStart:])
		*pendingChildren = (*pendingChildren)[:frame.childStart]
	}
	node := StructureNode{
		Name:       frame.name,
		Namespace:  frame.namespace,
		Text:       text,
		Attributes: frame.attrs,
		Children:   children,
	}
	if frame.official && node.Name == "ObjectRef" && childCount == 0 {
		var page string
		for _, attr := range node.Attributes {
			if attr.Name == "PageRef" && attr.Namespace == "" {
				page = attr.Value
			}
		}
		ids := structureObjectIDs(node.Text)
		if editorResourceID(page) == "" || len(ids) == 0 {
			return StructureNode{}, fmt.Errorf("custom tag ObjectRef requires PageRef and object identifiers")
		}
		for _, id := range ids {
			if editorResourceID(id) == "" {
				return StructureNode{}, fmt.Errorf("invalid custom tag object identifier: %s", id)
			}
		}
		node.References = []StructureReference{{PageID: page, ObjectIDs: ids}}
	}
	return node, nil
}

// finishVerifyFrame 闭合流式校验模式当前栈帧并即时核验ObjectRef、发票结构与富文本条目
// 入参: frame 当前栈帧, depth 当前深度(1基), rootNS 根命名空间, mode 校验模式, checkInvoice 是否校验发票结构, invoiceValid 发票有效标志指针, invoiceRefs 发票引用计数指针, safe 安全标志指针, rootNonWS 根非空文本标志指针
// 返回: error 结构解析错误
func (s *structureXMLScanner) finishVerifyFrame(frame *structureVerifyFrame, depth int, rootNS string, mode structureVerifyMode, checkInvoice bool, invoiceValid *bool, invoiceRefs *int, safe, rootNonWS *bool) error {
	s.popNS(frame.nsMark)
	if depth == 1 && frame.hasNonWS {
		*rootNonWS = true
	}
	if frame.isObjectRef && frame.childCount == 0 {
		if editorResourceID(frame.pageRef) == "" {
			return fmt.Errorf("custom tag ObjectRef requires PageRef and object identifiers")
		}
		if frame.useTextBuf {
			if err := validateStructureObjectIDsString(s.streamBuf.String()); err != nil {
				return err
			}
		} else if frame.hasText {
			if err := validateStructureObjectIDsBytes(s.data[frame.textStart:frame.textEnd]); err != nil {
				return err
			}
		} else {
			return fmt.Errorf("custom tag ObjectRef requires PageRef and object identifiers")
		}
	}
	if checkInvoice && *invoiceValid {
		if frame.invoiceObjRef {
			okIDs := false
			if frame.childCount == 0 && editorResourceID(frame.pageRef) != "" {
				if frame.useTextBuf {
					okIDs = validateStructureObjectIDsString(s.streamBuf.String()) == nil
				} else if frame.hasText {
					okIDs = validateStructureObjectIDsBytes(s.data[frame.textStart:frame.textEnd]) == nil
				}
			}
			if !okIDs {
				*invoiceValid = false
			} else {
				*invoiceRefs++
			}
		} else if frame.namespace != rootNS {
			*invoiceValid = false
		} else if frame.local == "ObjectData" {
			if frame.childCount != 0 {
				*invoiceValid = false
			}
		} else if frame.hasNonWS {
			*invoiceValid = false
		}
	}
	if (mode == structureVerifyRichTextTag || mode == structureVerifyTableTag || mode == structureVerifyHeaderFooterTag || mode == structureVerifyBarcodeTag) && depth == 2 && frame.local == "Entry" && *safe {
		var entryText string
		if frame.useTextBuf {
			entryText = s.entryBuf.String()
		} else if frame.hasText {
			entryText = string(s.data[frame.textStart:frame.textEnd])
		}
		if mode == structureVerifyRichTextTag && !richTextMetadataFontSafe(entryText) || mode == structureVerifyTableTag && !tableMetadataFontSafe(entryText) || mode == structureVerifyHeaderFooterTag && !headerFooterMetadataFontSafe(entryText) || mode == structureVerifyBarcodeTag && !barcodeMetadataFontSafe(entryText) {
			*safe = false
		}
	}
	return nil
}

// rootTextString 返回流式校验阶段累积的根节点直接文本
// 返回: string 根节点文本
func (s *structureXMLScanner) rootTextString() string {
	if s.useRootBuf {
		return s.rootBuf.String()
	}
	if s.hasRootText {
		return string(s.data[s.rootTextFrom:s.rootTextTo])
	}
	return ""
}

// appendBuildText 向建树栈帧追加字符数据或CDATA，单段纯UTF-8零缓冲直接切片引用
// 入参: frame 目标栈帧, start 起始偏移, end 结束偏移, cdata 是否为CDATA区段
// 返回: bool 是否成功
func (s *structureXMLScanner) appendBuildText(frame *structureBuildFrame, start, end int, cdata bool) bool {
	if start == end {
		return true
	}
	raw := s.data[start:end]
	hasSpecial := false
	for i := 0; i < len(raw); {
		b := raw[i]
		if b == '\r' || !cdata && b == '&' {
			hasSpecial = true
		}
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
			s.fallback = true
			return false
		}
		if b >= utf8.RuneSelf {
			r, size := utf8.DecodeRune(raw[i:])
			if r == utf8.RuneError && size == 1 {
				s.fallback = true
				return false
			}
			i += size
			continue
		}
		i++
	}
	if !hasSpecial && !frame.hasText && !frame.useTextBuf {
		frame.textStart = start
		frame.textEnd = end
		frame.hasText = true
		return true
	}
	if !frame.useTextBuf {
		frame.textBuilder = s.acquireTextBuilder()
		if frame.hasText {
			frame.textBuilder.Write(s.data[frame.textStart:frame.textEnd])
		}
		frame.useTextBuf = true
	}
	return s.writeDecodedText(frame.textBuilder, raw, cdata)
}

// appendVerifyText 向流式校验栈帧追加字符数据，仅在需要文本内容的节点才缓存字符串
// 入参: frame 目标栈帧, depth 当前深度(1基), start 起始偏移, end 结束偏移, cdata 是否为CDATA区段, mode 校验模式
// 返回: bool 是否成功
func (s *structureXMLScanner) appendVerifyText(frame *structureVerifyFrame, depth, start, end int, cdata bool, mode structureVerifyMode) bool {
	if start == end {
		return true
	}
	raw := s.data[start:end]
	hasSpecial := false
	nonWS := false
	for i := 0; i < len(raw); {
		b := raw[i]
		if b >= utf8.RuneSelf {
			r, size := utf8.DecodeRune(raw[i:])
			if r == utf8.RuneError && size == 1 {
				s.fallback = true
				return false
			}
			if !unicode.IsSpace(r) {
				nonWS = true
			}
			i += size
			continue
		}
		if b == '\r' || !cdata && b == '&' {
			hasSpecial = true
		}
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
			s.fallback = true
			return false
		}
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			nonWS = true
		}
		i++
	}
	if !frame.captureText {
		if !hasSpecial {
			if nonWS {
				frame.hasNonWS = true
			}
			return true
		}
		for i := 0; i < len(raw); {
			b := raw[i]
			if b == '\r' {
				if i+1 < len(raw) && raw[i+1] == '\n' {
					i += 2
				} else {
					i++
				}
				continue
			}
			if !cdata && b == '&' {
				r, adv, ok := decodeXMLEntity(raw[i:])
				if !ok {
					s.fallback = true
					return false
				}
				if !unicode.IsSpace(r) {
					frame.hasNonWS = true
				}
				i += adv
				continue
			}
			if b >= utf8.RuneSelf {
				r, size := utf8.DecodeRune(raw[i:])
				if !unicode.IsSpace(r) {
					frame.hasNonWS = true
				}
				i += size
				continue
			}
			if b != ' ' && b != '\t' && b != '\n' {
				frame.hasNonWS = true
			}
			i++
		}
		return true
	}
	if depth == 1 && (mode == structureVerifyTextTag || mode == structureVerifyRichTextTag) {
		if !hasSpecial && !s.hasRootText && !s.useRootBuf {
			s.rootTextFrom, s.rootTextTo, s.hasRootText = start, end, true
			if nonWS {
				frame.hasNonWS = true
			}
			return true
		}
		if !s.useRootBuf {
			s.rootBuf.Reset()
			if s.hasRootText {
				s.rootBuf.Write(s.data[s.rootTextFrom:s.rootTextTo])
			}
			s.useRootBuf = true
		}
		before := s.rootBuf.Len()
		if !s.writeDecodedText(&s.rootBuf, raw, cdata) {
			return false
		}
		if strings.TrimSpace(s.rootBuf.String()[before:]) != "" {
			frame.hasNonWS = true
		}
		return true
	}
	if !hasSpecial && !frame.hasText && !frame.useTextBuf {
		frame.textStart, frame.textEnd, frame.hasText = start, end, true
		if nonWS {
			frame.hasNonWS = true
		}
		return true
	}
	target := &s.streamBuf
	if (mode == structureVerifyRichTextTag || mode == structureVerifyTableTag || mode == structureVerifyHeaderFooterTag || mode == structureVerifyBarcodeTag) && depth == 2 && frame.local == "Entry" {
		target = &s.entryBuf
	}
	if !frame.useTextBuf {
		target.Reset()
		if frame.hasText {
			target.Write(s.data[frame.textStart:frame.textEnd])
		}
		frame.useTextBuf = true
	}
	before := target.Len()
	if !s.writeDecodedText(target, raw, cdata) {
		return false
	}
	if strings.TrimSpace(target.String()[before:]) != "" {
		frame.hasNonWS = true
	}
	return true
}

// acquireTextBuilder 从内部缓冲池获取可复用的strings.Builder
// 返回: *strings.Builder 文本缓冲
func (s *structureXMLScanner) acquireTextBuilder() *strings.Builder {
	if n := len(s.textBufPool); n > 0 {
		b := s.textBufPool[n-1]
		s.textBufPool = s.textBufPool[:n-1]
		b.Reset()
		return b
	}
	return new(strings.Builder)
}

// writeDecodedText 按XML 1.0规范统一换行符并解码实体，写入目标缓冲
// 入参: out 输出缓冲, raw 原始字节, cdata 是否为CDATA
// 返回: bool 是否合法
func (s *structureXMLScanner) writeDecodedText(out *strings.Builder, raw []byte, cdata bool) bool {
	out.Grow(len(raw))
	for i := 0; i < len(raw); {
		b := raw[i]
		if b == '\r' {
			out.WriteByte('\n')
			if i+1 < len(raw) && raw[i+1] == '\n' {
				i += 2
			} else {
				i++
			}
			continue
		}
		if !cdata && b == '&' {
			r, adv, ok := decodeXMLEntity(raw[i:])
			if !ok {
				s.fallback = true
				return false
			}
			out.WriteRune(r)
			i += adv
			continue
		}
		out.WriteByte(b)
		i++
	}
	return true
}

// internBytes 复用常见XML节点名、属性名与短命名空间字符串以消除重复分配
// 入参: raw 待驻留字节切片
// 返回: string 字符串
func (s *structureXMLScanner) internBytes(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	if len(raw) <= 64 {
		if v, ok := s.intern[string(raw)]; ok {
			return v
		}
		v := string(raw)
		if len(s.intern) < 256 {
			s.intern[v] = v
		}
		return v
	}
	return string(raw)
}

// lookupElementNS 解析元素命名空间，无前缀取默认命名空间，未绑定前缀按encoding/xml语义返回前缀本身
// 入参: prefix 前缀字节切片
// 返回: string 展开后命名空间
func (s *structureXMLScanner) lookupElementNS(prefix []byte) string {
	if len(prefix) == 0 {
		for i := len(s.ns) - 1; i >= 0; i-- {
			if s.ns[i].prefix == "" {
				return s.ns[i].uri
			}
		}
		return ""
	}
	return s.lookupPrefixedNS(prefix)
}

// lookupPrefixedNS 解析带前缀元素或属性的命名空间
// 入参: prefix 非空前缀字节切片
// 返回: string 展开后命名空间
func (s *structureXMLScanner) lookupPrefixedNS(prefix []byte) string {
	if len(prefix) == 3 && prefix[0] == 'x' && prefix[1] == 'm' && prefix[2] == 'l' {
		return XMLNamespace
	}
	for i := len(s.ns) - 1; i >= 0; i-- {
		if len(s.ns[i].prefix) == len(prefix) && s.ns[i].prefix == string(prefix) {
			return s.ns[i].uri
		}
	}
	return s.internBytes(prefix)
}

// popNS 恢复命名空间栈到进入当前元素前的标记深度
// 入参: mark 栈深度标记
func (s *structureXMLScanner) popNS(mark int) {
	if mark <= len(s.ns) {
		s.ns = s.ns[:mark]
	}
}

// skipComment 跳过XML注释体至-->，拒绝注释内出现非法--
// 返回: bool 是否合法
func (s *structureXMLScanner) skipComment() bool {
	d := s.data
	idx := bytes.Index(d[s.pos:], []byte("--"))
	if idx < 0 || s.pos+idx+2 >= len(d) || d[s.pos+idx+2] != '>' {
		s.err = fmt.Errorf("XML syntax error: invalid comment")
		return false
	}
	s.pos += idx + 3
	return true
}

// skipPI 跳过处理指令至?>，若xml声明指定非UTF-8编码则触发回退
// 返回: bool 是否合法
func (s *structureXMLScanner) skipPI() bool {
	d := s.data
	n := len(d)
	tStart := s.pos
	for s.pos < n {
		c := d[s.pos]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '?' {
			break
		}
		s.pos++
	}
	if s.pos == tStart {
		s.err = fmt.Errorf("XML syntax error: empty processing instruction target")
		return false
	}
	target := d[tStart:s.pos]
	idx := bytes.Index(d[s.pos:], []byte("?>"))
	if idx < 0 {
		s.err = fmt.Errorf("XML syntax error: unclosed processing instruction")
		return false
	}
	body := d[s.pos : s.pos+idx]
	s.pos += idx + 2
	if len(target) == 3 && (target[0] == 'x' || target[0] == 'X') && (target[1] == 'm' || target[1] == 'M') && (target[2] == 'l' || target[2] == 'L') {
		if !xmlDeclUTF8(body) {
			s.fallback = true
			return false
		}
	}
	return true
}

// consumeEndTag 校验并消费闭合标签</fullName>
// 入参: expected 期望的原始标签全名
// 返回: bool 是否匹配闭合
func (s *structureXMLScanner) consumeEndTag(expected []byte) bool {
	d := s.data
	p := s.pos + 2
	gt := bytes.IndexByte(d[p:], '>')
	if gt < 0 {
		s.err = fmt.Errorf("XML syntax error: unclosed end tag")
		return false
	}
	raw := trimRightASCIIWhitespace(d[p : p+gt])
	if !bytes.Equal(raw, expected) {
		s.err = fmt.Errorf("XML syntax error: end tag </%s> does not match <%s>", raw, expected)
		return false
	}
	s.pos = p + gt + 1
	return true
}

// scanStartTagRaw 解析开始标签的原始名称与属性列表并压入命名空间声明
// 返回: []byte 原始全名, []byte 前缀, []byte 本地名, int 进入前ns标记, bool 是否自闭合, bool 是否成功
func (s *structureXMLScanner) scanStartTagRaw() ([]byte, []byte, []byte, int, bool, bool) {
	d := s.data
	n := len(d)
	p := s.pos + 1
	nameStart := p
	colon := -1
	for p < n {
		c := d[p]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
			break
		}
		if c == ':' {
			if colon >= 0 {
				s.fallback = true
				return nil, nil, nil, 0, false, false
			}
			colon = p
		} else if c >= utf8.RuneSelf {
			s.fallback = true
			return nil, nil, nil, 0, false, false
		}
		p++
	}
	if p == nameStart || p >= n {
		s.err = fmt.Errorf("XML syntax error: invalid start tag")
		return nil, nil, nil, 0, false, false
	}
	fullName := d[nameStart:p]
	var prefix, local []byte
	if colon >= 0 {
		prefix = d[nameStart:colon]
		local = d[colon+1 : p]
		if !structureASCIINameValid(prefix) || !structureASCIINameValid(local) {
			s.err = fmt.Errorf("XML syntax error: invalid tag name")
			return nil, nil, nil, 0, false, false
		}
	} else {
		local = fullName
		if !structureASCIINameValid(local) {
			s.err = fmt.Errorf("XML syntax error: invalid tag name")
			return nil, nil, nil, 0, false, false
		}
	}
	nsMark := len(s.ns)
	s.rawAttrs = s.rawAttrs[:0]
	selfEnd := false
	needWS := false
	for {
		wsStart := p
		for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
			p++
		}
		if p >= n {
			s.err = fmt.Errorf("XML syntax error: unclosed start tag")
			return nil, nil, nil, 0, false, false
		}
		if d[p] == '>' {
			p++
			break
		}
		if d[p] == '/' {
			if p+1 >= n || d[p+1] != '>' {
				s.err = fmt.Errorf("XML syntax error: invalid self-closing tag")
				return nil, nil, nil, 0, false, false
			}
			selfEnd = true
			p += 2
			break
		}
		if needWS && p == wsStart {
			s.err = fmt.Errorf("XML syntax error: expected whitespace between attributes")
			return nil, nil, nil, 0, false, false
		}
		needWS = true
		aStart := p
		aColon := -1
		for p < n {
			c := d[p]
			if c == '=' || c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
				break
			}
			if c == ':' {
				if aColon >= 0 {
					s.fallback = true
					return nil, nil, nil, 0, false, false
				}
				aColon = p
			} else if c >= utf8.RuneSelf {
				s.fallback = true
				return nil, nil, nil, 0, false, false
			}
			p++
		}
		aEnd := p
		for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
			p++
		}
		if aEnd == aStart || p >= n || d[p] != '=' {
			s.err = fmt.Errorf("XML syntax error: expected '=' after attribute name")
			return nil, nil, nil, 0, false, false
		}
		p++
		for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
			p++
		}
		if p >= n || d[p] != '"' && d[p] != '\'' {
			s.err = fmt.Errorf("XML syntax error: expected quoted attribute value")
			return nil, nil, nil, 0, false, false
		}
		quote := d[p]
		p++
		vStart := p
		vRel := bytes.IndexByte(d[p:], quote)
		if vRel < 0 {
			s.err = fmt.Errorf("XML syntax error: unclosed attribute value")
			return nil, nil, nil, 0, false, false
		}
		valRaw := d[vStart : vStart+vRel]
		p = vStart + vRel + 1
		if bytes.IndexByte(valRaw, '<') >= 0 {
			s.err = fmt.Errorf("XML syntax error: '<' in attribute value")
			return nil, nil, nil, 0, false, false
		}
		val, ok := s.decodeAttrValue(valRaw)
		if !ok {
			return nil, nil, nil, 0, false, false
		}
		var aPrefix, aLocal []byte
		if aColon >= 0 {
			aPrefix = d[aStart:aColon]
			aLocal = d[aColon+1 : aEnd]
			if !structureASCIINameValid(aPrefix) || !structureASCIINameValid(aLocal) {
				s.err = fmt.Errorf("XML syntax error: invalid attribute name")
				return nil, nil, nil, 0, false, false
			}
		} else {
			aLocal = d[aStart:aEnd]
			if !structureASCIINameValid(aLocal) {
				s.err = fmt.Errorf("XML syntax error: invalid attribute name")
				return nil, nil, nil, 0, false, false
			}
		}
		isXMLNS := false
		if len(aPrefix) == 0 && len(aLocal) == 5 && string(aLocal) == "xmlns" {
			isXMLNS = true
			s.ns = append(s.ns, structureNSBinding{prefix: "", uri: val})
		} else if len(aPrefix) == 5 && string(aPrefix) == "xmlns" {
			isXMLNS = true
			s.ns = append(s.ns, structureNSBinding{prefix: s.internBytes(aLocal), uri: val})
		}
		s.rawAttrs = append(s.rawAttrs, structureRawAttr{prefix: aPrefix, local: aLocal, value: val, isXMLNS: isXMLNS})
	}
	s.pos = p
	return fullName, prefix, local, nsMark, selfEnd, true
}

// parseStartTagBuild 解析开始标签并返回建树所需的精确属性切片及展开命名空间
// 返回: []byte 原始全名, string 本地名, string 命名空间, []StructureAttribute 属性切片, int ns标记, bool 自闭合, bool 成功
func (s *structureXMLScanner) parseStartTagBuild() ([]byte, string, string, []StructureAttribute, int, bool, bool) {
	fullName, prefix, local, nsMark, selfEnd, ok := s.scanStartTagRaw()
	if !ok {
		return nil, "", "", nil, 0, false, false
	}
	space := s.lookupElementNS(prefix)
	localStr := s.internBytes(local)
	rawCount := len(s.rawAttrs)
	if rawCount == 0 {
		return fullName, localStr, space, nil, nsMark, selfEnd, true
	}
	nonNS := 0
	for i := range rawCount {
		if !s.rawAttrs[i].isXMLNS {
			nonNS++
		}
	}
	var attrs []StructureAttribute
	if nonNS > 0 {
		attrs = make([]StructureAttribute, 0, nonNS)
	}
	useMap := rawCount > 8
	if useMap {
		if s.seenMap == nil {
			s.seenMap = make(map[xml.Name]bool, rawCount)
		} else {
			clear(s.seenMap)
		}
	} else {
		s.seenNames = s.seenNames[:0]
	}
	for i := range rawCount {
		ra := s.rawAttrs[i]
		aLocal := s.internBytes(ra.local)
		var aSpace string
		if ra.isXMLNS {
			if len(ra.prefix) != 0 {
				aSpace = "xmlns"
			}
		} else if len(ra.prefix) != 0 {
			aSpace = s.lookupPrefixedNS(ra.prefix)
		}
		name := xml.Name{Space: aSpace, Local: aLocal}
		if useMap {
			if s.seenMap[name] {
				s.err = fmt.Errorf("duplicate custom tag attribute")
				return nil, "", "", nil, 0, false, false
			}
			s.seenMap[name] = true
		} else {
			for _, prev := range s.seenNames {
				if prev == name {
					s.err = fmt.Errorf("duplicate custom tag attribute")
					return nil, "", "", nil, 0, false, false
				}
			}
			s.seenNames = append(s.seenNames, name)
		}
		if !ra.isXMLNS {
			attrs = append(attrs, StructureAttribute{Name: aLocal, Namespace: aSpace, Value: ra.value})
		}
	}
	return fullName, localStr, space, attrs, nsMark, selfEnd, true
}

// parseStartTagVerify 零属性切片分配地解析开始标签，执行重复属性校验并提取PageRef
// 返回: []byte 原始全名, string 本地名, string 命名空间, int 非命名空间属性数, string PageRef值, bool 是否含PageRef, int ns标记, bool 自闭合, bool 成功
func (s *structureXMLScanner) parseStartTagVerify() ([]byte, string, string, int, string, bool, int, bool, bool) {
	fullName, prefix, local, nsMark, selfEnd, ok := s.scanStartTagRaw()
	if !ok {
		return nil, "", "", 0, "", false, 0, false, false
	}
	space := s.lookupElementNS(prefix)
	localStr := s.internBytes(local)
	rawCount := len(s.rawAttrs)
	if rawCount == 0 {
		return fullName, localStr, space, 0, "", false, nsMark, selfEnd, true
	}
	useMap := rawCount > 8
	if useMap {
		if s.seenMap == nil {
			s.seenMap = make(map[xml.Name]bool, rawCount)
		} else {
			clear(s.seenMap)
		}
	} else {
		s.seenNames = s.seenNames[:0]
	}
	attrCount := 0
	var pageRef string
	hasPageRef := false
	for i := range rawCount {
		ra := s.rawAttrs[i]
		aLocal := s.internBytes(ra.local)
		var aSpace string
		if ra.isXMLNS {
			if len(ra.prefix) != 0 {
				aSpace = "xmlns"
			}
		} else if len(ra.prefix) != 0 {
			aSpace = s.lookupPrefixedNS(ra.prefix)
		}
		name := xml.Name{Space: aSpace, Local: aLocal}
		if useMap {
			if s.seenMap[name] {
				s.err = fmt.Errorf("duplicate custom tag attribute")
				return nil, "", "", 0, "", false, 0, false, false
			}
			s.seenMap[name] = true
		} else {
			for _, prev := range s.seenNames {
				if prev == name {
					s.err = fmt.Errorf("duplicate custom tag attribute")
					return nil, "", "", 0, "", false, 0, false, false
				}
			}
			s.seenNames = append(s.seenNames, name)
		}
		if !ra.isXMLNS {
			attrCount++
			if aSpace == "" && aLocal == "PageRef" {
				pageRef = ra.value
				hasPageRef = true
			}
		}
	}
	return fullName, localStr, space, attrCount, pageRef, hasPageRef, nsMark, selfEnd, true
}

// decodeAttrValue 解码并校验UTF-8属性值，遇非法UTF-8或未知实体触发回退
// 入参: raw 原始属性值字节
// 返回: string 解码后字符串, bool 是否成功
func (s *structureXMLScanner) decodeAttrValue(raw []byte) (string, bool) {
	if len(raw) == 0 {
		return "", true
	}
	hasSpecial := false
	for i := 0; i < len(raw); {
		b := raw[i]
		if b == '&' || b == '\r' {
			hasSpecial = true
		}
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
			s.fallback = true
			return "", false
		}
		if b >= utf8.RuneSelf {
			r, size := utf8.DecodeRune(raw[i:])
			if r == utf8.RuneError && size == 1 {
				s.fallback = true
				return "", false
			}
			i += size
			continue
		}
		i++
	}
	if !hasSpecial {
		return s.internBytes(raw), true
	}
	val, ok := decodeXMLTextChunk(raw)
	if !ok {
		s.fallback = true
		return "", false
	}
	return val, true
}
