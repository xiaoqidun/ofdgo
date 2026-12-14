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
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// fastPow10Table 预计算0至15次幂10的精确IEEE-754双精度值，供无分配十进制浮点解析查表
var fastPow10Table = [16]float64{
	1, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7,
	1e8, 1e9, 1e10, 1e11, 1e12, 1e13, 1e14, 1e15,
}

// fastXMLScannerPool 复用页面快速XML扫描器的解析期临时缓冲切片
var fastXMLScannerPool = sync.Pool{
	New: func() any {
		return &fastXMLScanner{
			ns:             make([]fastXMLNSBinding, 0, 8),
			attrPool:       make([]fastXMLAttr, 0, 32),
			scratchCodes:   make([]TextCode, 0, 16),
			scratchPending: make([]fastPendingTransform, 0, 16),
			scratchCG:      make([]CGTransform, 0, 16),
			scratchOffsets: make([]int, 0, 16),
			scratchLengths: make([]int, 0, 16),
		}
	},
}

// fastXMLNSBinding 保存单个命名空间前缀绑定记录
type fastXMLNSBinding struct {
	prefix string
	uri    string
}

// fastXMLAttr 保存已扫描属性的无前缀本地名与值切片，不提前逃逸为字符串
type fastXMLAttr struct {
	local []byte
	val   []byte
}

// fastXMLTag 保存单个起始标签的名称、命名空间及属性窗口
type fastXMLTag struct {
	startPos int
	fullName []byte
	prefix   []byte
	local    []byte
	space    string
	selfEnd  bool
	nsMark   int
	attrs    []fastXMLAttr
}

// fastXMLScanner 在只读UTF-8字节切片上执行零反射OFD页面XML扫描
type fastXMLScanner struct {
	ctx            context.Context
	data           []byte
	pos            int
	ns             []fastXMLNSBinding
	attrPool       []fastXMLAttr
	arena          graphicObjectArena
	intern         [24]string
	internLen      int
	scratchCodes   []TextCode
	scratchPending []fastPendingTransform
	scratchCG      []CGTransform
	scratchOffsets []int
	scratchLengths []int
	steps          int
	clipDepth      int
	failed         bool
	err            error
}

// fastPendingTransform 记录与TextCode交错出现的CGTransform位置，语义与TextObject.UnmarshalXML一致
type fastPendingTransform struct {
	item       CGTransform
	afterCodes int
}

// decodePageContentFast 在标准UTF-8页面XML上执行零反射流式解码，遇到特殊编码或异常语法返回false以回退标准库
// 入参: ctx 取消Context, data 页面原始字节, textOnly 是否仅提取文字所需对象, fillTyped 是否同时填充Layer按类型切片
// 返回: PageContent 页面内容, bool 是否完成快速解码, error 取消错误
func decodePageContentFast(ctx context.Context, data []byte, textOnly, fillTyped bool) (PageContent, bool, error) {
	if err := ctx.Err(); err != nil {
		return PageContent{}, false, err
	}
	if len(data) < 7 {
		return PageContent{}, false, nil
	}
	pos := 0
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		pos = 3
	} else if data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0 {
		return PageContent{}, false, nil
	}
	s := fastXMLScannerPool.Get().(*fastXMLScanner)
	s.ctx = ctx
	s.data = data
	s.pos = pos
	s.ns = s.ns[:0]
	s.attrPool = s.attrPool[:0]
	s.arena = graphicObjectArena{}
	s.internLen = 0
	s.scratchCodes = s.scratchCodes[:0]
	s.scratchPending = s.scratchPending[:0]
	s.scratchCG = s.scratchCG[:0]
	s.scratchOffsets = s.scratchOffsets[:0]
	s.scratchLengths = s.scratchLengths[:0]
	s.steps = 0
	s.clipDepth = 0
	s.failed = false
	s.err = nil
	defer func() {
		s.ctx = nil
		s.data = nil
		s.arena = graphicObjectArena{}
		clear(s.ns[:cap(s.ns)])
		s.ns = s.ns[:0]
		clear(s.attrPool[:cap(s.attrPool)])
		s.attrPool = s.attrPool[:0]
		clear(s.intern[:s.internLen])
		s.internLen = 0
		clear(s.scratchCodes[:cap(s.scratchCodes)])
		s.scratchCodes = s.scratchCodes[:0]
		clear(s.scratchPending[:cap(s.scratchPending)])
		s.scratchPending = s.scratchPending[:0]
		clear(s.scratchCG[:cap(s.scratchCG)])
		s.scratchCG = s.scratchCG[:0]
		s.scratchOffsets = s.scratchOffsets[:0]
		s.scratchLengths = s.scratchLengths[:0]
		s.err = nil
		if cap(s.scratchCodes) <= 1024 && cap(s.scratchPending) <= 1024 && cap(s.attrPool) <= 512 {
			fastXMLScannerPool.Put(s)
		}
	}()
	tag, ok := s.nextStartTag()
	if !ok || s.failed || string(tag.local) != "Page" {
		if s.err != nil {
			return PageContent{}, false, s.err
		}
		if err := ctx.Err(); err != nil {
			return PageContent{}, false, err
		}
		return PageContent{}, false, nil
	}
	content := PageContent{XMLName: xml.Name{Space: tag.space, Local: "Page"}}
	if !tag.selfEnd {
		if !s.decodePageChildren(tag, &content, textOnly, fillTyped) {
			if s.err != nil {
				return PageContent{}, false, s.err
			}
			if err := ctx.Err(); err != nil {
				return PageContent{}, false, err
			}
			return PageContent{}, false, nil
		}
	}
	s.popNS(tag.nsMark)
	if !s.skipTrailingMisc() {
		if err := ctx.Err(); err != nil {
			return PageContent{}, false, err
		}
		return PageContent{}, false, nil
	}
	return content, true, nil
}

// lookupNS 按命名空间栈自顶向下解析前缀对应的URI
// 入参: prefix 命名空间前缀，空切片表示默认命名空间
// 返回: string 命名空间URI
func (s *fastXMLScanner) lookupNS(prefix []byte) string {
	if len(prefix) == 3 && prefix[0] == 'x' && prefix[1] == 'm' && prefix[2] == 'l' {
		return XMLNamespace
	}
	for i := len(s.ns) - 1; i >= 0; i-- {
		if len(s.ns[i].prefix) == len(prefix) && (len(prefix) == 0 || s.ns[i].prefix == string(prefix)) {
			return s.ns[i].uri
		}
	}
	return ""
}

// popNS 恢复命名空间栈到进入当前元素前的标记深度
// 入参: mark 栈深度标记
func (s *fastXMLScanner) popNS(mark int) {
	if mark <= len(s.ns) {
		s.ns = s.ns[:mark]
	}
}

// decodeAttrIntern 解码XML短属性值并在当前页面定长表内零分配驻留高频重复串
// 入参: raw 原始属性值字节
// 返回: string 解码后字符串, bool 是否合法
func (s *fastXMLScanner) decodeAttrIntern(raw []byte) (string, bool) {
	if len(raw) == 0 {
		return "", true
	}
	if len(raw) <= 48 {
		hasSpecial := false
		for _, b := range raw {
			if b == '&' || b == '\r' || b == '\n' || b == '\t' {
				hasSpecial = true
				break
			}
		}
		if !hasSpecial {
			for i := 0; i < s.internLen; i++ {
				if s.intern[i] == string(raw) {
					return s.intern[i], true
				}
			}
			v := string(raw)
			if s.internLen < len(s.intern) {
				s.intern[s.internLen] = v
				s.internLen++
			}
			return v, true
		}
	}
	return decodeXMLAttrValue(raw)
}

// skipWS 跳过XML空白字符
func (s *fastXMLScanner) skipWS() {
	d := s.data
	p := s.pos
	n := len(d)
	for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
		p++
	}
	s.pos = p
}

// skipComment 跳过XML注释体（调用前已越过"<!--"）
// 返回: bool 是否正常闭合
func (s *fastXMLScanner) skipComment() bool {
	idx := bytes.Index(s.data[s.pos:], []byte("-->"))
	if idx < 0 {
		s.failed = true
		return false
	}
	s.pos += idx + 3
	return true
}

// skipPI 跳过XML处理指令（调用前已越过"<?"），并在xml声明含非UTF-8编码时触发回退
// 返回: bool 是否允许继续快速扫描
func (s *fastXMLScanner) skipPI() bool {
	start := s.pos
	idx := bytes.Index(s.data[start:], []byte("?>"))
	if idx < 0 {
		s.failed = true
		return false
	}
	body := s.data[start : start+idx]
	s.pos = start + idx + 2
	if len(body) >= 3 && (body[0] == 'x' || body[0] == 'X') && (body[1] == 'm' || body[1] == 'M') && (body[2] == 'l' || body[2] == 'L') {
		if len(body) == 3 || body[3] == ' ' || body[3] == '\t' || body[3] == '\r' || body[3] == '\n' {
			if ei := bytes.Index(body, []byte("encoding")); ei >= 0 {
				rest := body[ei+8:]
				eq := bytes.IndexByte(rest, '=')
				if eq < 0 {
					s.failed = true
					return false
				}
				rest = bytes.TrimLeft(rest[eq+1:], " \t\r\n")
				if len(rest) < 2 || (rest[0] != '"' && rest[0] != '\'') {
					s.failed = true
					return false
				}
				q := rest[0]
				end := bytes.IndexByte(rest[1:], q)
				if end < 0 {
					s.failed = true
					return false
				}
				enc := strings.ToLower(strings.TrimSpace(string(rest[1 : 1+end])))
				if enc != "" && enc != "utf-8" && enc != "utf8" {
					s.failed = true
					return false
				}
			}
		}
	}
	return true
}

// skipTrailingMisc 检查文档根闭合后的尾部仅含合法空白、注释或处理指令
// 返回: bool 尾部是否合法
func (s *fastXMLScanner) skipTrailingMisc() bool {
	for {
		s.skipWS()
		if s.pos >= len(s.data) {
			return true
		}
		if s.data[s.pos] != '<' {
			return false
		}
		if s.pos+4 <= len(s.data) && s.data[s.pos+1] == '!' && s.data[s.pos+2] == '-' && s.data[s.pos+3] == '-' {
			s.pos += 4
			if !s.skipComment() {
				return false
			}
			continue
		}
		if s.pos+2 <= len(s.data) && s.data[s.pos+1] == '?' {
			s.pos += 2
			if !s.skipPI() {
				return false
			}
			continue
		}
		return false
	}
}

// nextStartTag 跳过前导空白、注释与处理指令并解析下一个起始标签
// 返回: fastXMLTag 标签描述, bool 是否成功读取
func (s *fastXMLScanner) nextStartTag() (fastXMLTag, bool) {
	for {
		s.skipWS()
		if s.pos >= len(s.data) || s.data[s.pos] != '<' {
			s.failed = true
			return fastXMLTag{}, false
		}
		if s.pos+4 <= len(s.data) && s.data[s.pos+1] == '!' && s.data[s.pos+2] == '-' && s.data[s.pos+3] == '-' {
			s.pos += 4
			if !s.skipComment() {
				return fastXMLTag{}, false
			}
			continue
		}
		if s.pos+2 <= len(s.data) && s.data[s.pos+1] == '?' {
			s.pos += 2
			if !s.skipPI() {
				return fastXMLTag{}, false
			}
			continue
		}
		if s.pos+1 >= len(s.data) || s.data[s.pos+1] == '/' || s.data[s.pos+1] == '!' {
			s.failed = true
			return fastXMLTag{}, false
		}
		return s.parseStartTag(s.pos)
	}
}

// nextChildOrEnd 在父元素体内扫描下一个直接子起始标签或匹配父元素的结束标签
// 入参: parentFullName 父元素完整标签名
// 返回: fastXMLTag 子标签, bool 是否为子标签(false且未失败表示遇到父闭合标签)
func (s *fastXMLScanner) nextChildOrEnd(parentFullName []byte) (fastXMLTag, bool) {
	return s.nextChildOrEndSkip(parentFullName, false)
}

// nextChildOrEndSkip 在父元素体内扫描下一个直接子起始标签，按需零属性解析跳过PathObject与ImageObject整棵子树
// 入参: parentFullName 父元素完整标签名, skipPathImage 是否跳过路径与图像图元
// 返回: fastXMLTag 子标签, bool 是否为子标签(false且未失败表示遇到父闭合标签)
func (s *fastXMLScanner) nextChildOrEndSkip(parentFullName []byte, skipPathImage bool) (fastXMLTag, bool) {
	s.steps++
	if s.steps&255 == 0 {
		if s.ctx.Err() != nil {
			s.failed = true
			return fastXMLTag{}, false
		}
	}
	d := s.data
	n := len(d)
	for s.pos < n {
		lt := bytes.IndexByte(d[s.pos:], '<')
		if lt < 0 {
			s.failed = true
			return fastXMLTag{}, false
		}
		s.pos += lt
		if s.pos+1 >= n {
			s.failed = true
			return fastXMLTag{}, false
		}
		next := d[s.pos+1]
		if next == '/' {
			endStart := s.pos + 2
			gt := bytes.IndexByte(d[endStart:], '>')
			if gt < 0 {
				s.failed = true
				return fastXMLTag{}, false
			}
			endName := trimRightASCIIWhitespace(d[endStart : endStart+gt])
			if !bytes.Equal(endName, parentFullName) {
				s.failed = true
				return fastXMLTag{}, false
			}
			s.pos = endStart + gt + 1
			return fastXMLTag{}, false
		}
		if next == '!' {
			if s.pos+4 <= n && d[s.pos+2] == '-' && d[s.pos+3] == '-' {
				s.pos += 4
				if !s.skipComment() {
					return fastXMLTag{}, false
				}
				continue
			}
			if s.pos+9 <= n && bytes.Equal(d[s.pos:s.pos+9], []byte("<![CDATA[")) {
				idx := bytes.Index(d[s.pos+9:], []byte("]]>"))
				if idx < 0 {
					s.failed = true
					return fastXMLTag{}, false
				}
				s.pos += 9 + idx + 3
				continue
			}
			s.failed = true
			return fastXMLTag{}, false
		}
		if next == '?' {
			s.pos += 2
			if !s.skipPI() {
				return fastXMLTag{}, false
			}
			continue
		}
		if skipPathImage {
			if skipped, ok := s.tryFastSkipPathOrImage(); skipped {
				if !ok {
					return fastXMLTag{}, false
				}
				continue
			}
		}
		return s.parseStartTag(s.pos)
	}
	s.failed = true
	return fastXMLTag{}, false
}

// tryFastSkipPathOrImage 在textOnly模式下免属性解析地直接跳过PathObject或ImageObject元素及其子树
// 返回: bool 是否命中PathObject或ImageObject, bool 跳过过程是否正常无语法错误
func (s *fastXMLScanner) tryFastSkipPathOrImage() (bool, bool) {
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
				return false, true
			}
			colon = p
		}
		p++
	}
	if p == nameStart || p >= n {
		return false, true
	}
	local := d[nameStart:p]
	if colon >= 0 {
		local = d[colon+1 : p]
	}
	if !(len(local) == 10 && string(local) == "PathObject" || len(local) == 11 && string(local) == "ImageObject") {
		return false, true
	}
	fullName := d[nameStart:p]
	inQuote := byte(0)
	selfEnd := false
	for p < n {
		b := d[p]
		if inQuote != 0 {
			if b == inQuote {
				inQuote = 0
			}
			p++
			continue
		}
		if b == '"' || b == '\'' {
			inQuote = b
			p++
			continue
		}
		if b == '>' {
			selfEnd = d[p-1] == '/'
			p++
			break
		}
		p++
	}
	if inQuote != 0 || p > n {
		s.failed = true
		return true, false
	}
	s.pos = p
	if selfEnd {
		return true, true
	}
	return true, s.skipElement(fastXMLTag{fullName: fullName, nsMark: len(s.ns)})
}

// parseStartTag 从'<'位置解析标签名、命名空间绑定和属性列表
// 入参: startPos '<'在源切片中的字节偏移
// 返回: fastXMLTag 标签信息, bool 是否解析成功
func (s *fastXMLScanner) parseStartTag(startPos int) (fastXMLTag, bool) {
	d := s.data
	n := len(d)
	p := startPos + 1
	nameStart := p
	colon := -1
	for p < n {
		c := d[p]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
			break
		}
		if c == ':' {
			if colon >= 0 {
				s.failed = true
				return fastXMLTag{}, false
			}
			colon = p
		}
		p++
	}
	if p == nameStart || p >= n {
		s.failed = true
		return fastXMLTag{}, false
	}
	fullName := d[nameStart:p]
	var prefix, local []byte
	if colon >= 0 {
		prefix = d[nameStart:colon]
		local = d[colon+1 : p]
		if len(prefix) == 0 || len(local) == 0 {
			s.failed = true
			return fastXMLTag{}, false
		}
	} else {
		local = fullName
	}
	nsMark := len(s.ns)
	s.attrPool = s.attrPool[:0]
	selfEnd := false
	for {
		for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
			p++
		}
		if p >= n {
			s.failed = true
			return fastXMLTag{}, false
		}
		if d[p] == '>' {
			p++
			break
		}
		if d[p] == '/' {
			if p+1 >= n || d[p+1] != '>' {
				s.failed = true
				return fastXMLTag{}, false
			}
			selfEnd = true
			p += 2
			break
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
					s.failed = true
					return fastXMLTag{}, false
				}
				aColon = p
			}
			p++
		}
		aEnd := p
		for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
			p++
		}
		if aEnd == aStart || p >= n || d[p] != '=' {
			s.failed = true
			return fastXMLTag{}, false
		}
		p++
		for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
			p++
		}
		if p >= n || (d[p] != '"' && d[p] != '\'') {
			s.failed = true
			return fastXMLTag{}, false
		}
		quote := d[p]
		p++
		vStart := p
		vRel := bytes.IndexByte(d[p:], quote)
		if vRel < 0 {
			s.failed = true
			return fastXMLTag{}, false
		}
		val := d[vStart : vStart+vRel]
		p = vStart + vRel + 1
		if aColon >= 0 {
			aPrefix := d[aStart:aColon]
			aLocal := d[aColon+1 : aEnd]
			if len(aPrefix) == 0 || len(aLocal) == 0 {
				s.failed = true
				return fastXMLTag{}, false
			}
			if len(aPrefix) == 5 && string(aPrefix) == "xmlns" {
				uri, ok := decodeXMLAttrValue(val)
				if !ok {
					s.failed = true
					return fastXMLTag{}, false
				}
				s.ns = append(s.ns, fastXMLNSBinding{prefix: string(aLocal), uri: uri})
				continue
			}
			if bytes.IndexByte(val, '&') >= 0 {
				s.failed = true
				return fastXMLTag{}, false
			}
			continue
		}
		aLocal := d[aStart:aEnd]
		if len(aLocal) == 5 && string(aLocal) == "xmlns" {
			uri, ok := decodeXMLAttrValue(val)
			if !ok {
				s.failed = true
				return fastXMLTag{}, false
			}
			s.ns = append(s.ns, fastXMLNSBinding{prefix: "", uri: uri})
			continue
		}
		s.attrPool = append(s.attrPool, fastXMLAttr{local: aLocal, val: val})
	}
	s.pos = p
	space := s.lookupNS(prefix)
	if len(prefix) > 0 && space == "" {
		s.failed = true
		return fastXMLTag{}, false
	}
	return fastXMLTag{
		startPos: startPos,
		fullName: fullName,
		prefix:   prefix,
		local:    local,
		space:    space,
		selfEnd:  selfEnd,
		nsMark:   nsMark,
		attrs:    s.attrPool,
	}, true
}

// skipElement 字节级跳过当前起始标签对应的整棵子树（不含自闭合标签的额外扫描）
// 入参: tag 当前元素起始标签
// 返回: bool 是否正常跳完
func (s *fastXMLScanner) skipElement(tag fastXMLTag) bool {
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return true
	}
	depth := 1
	d := s.data
	n := len(d)
	for depth > 0 && s.pos < n {
		s.steps++
		if s.steps&255 == 0 && s.ctx.Err() != nil {
			s.failed = true
			return false
		}
		lt := bytes.IndexByte(d[s.pos:], '<')
		if lt < 0 {
			s.failed = true
			return false
		}
		s.pos += lt
		if s.pos+1 >= n {
			s.failed = true
			return false
		}
		c := d[s.pos+1]
		if c == '/' {
			gt := bytes.IndexByte(d[s.pos+2:], '>')
			if gt < 0 {
				s.failed = true
				return false
			}
			depth--
			if depth == 0 {
				endName := trimRightASCIIWhitespace(d[s.pos+2 : s.pos+2+gt])
				if !bytes.Equal(endName, tag.fullName) {
					s.failed = true
					return false
				}
			}
			s.pos += 2 + gt + 1
			continue
		}
		if c == '!' {
			if s.pos+4 <= n && d[s.pos+2] == '-' && d[s.pos+3] == '-' {
				s.pos += 4
				if !s.skipComment() {
					return false
				}
				continue
			}
			if s.pos+9 <= n && bytes.Equal(d[s.pos:s.pos+9], []byte("<![CDATA[")) {
				idx := bytes.Index(d[s.pos+9:], []byte("]]>"))
				if idx < 0 {
					s.failed = true
					return false
				}
				s.pos += 9 + idx + 3
				continue
			}
			s.failed = true
			return false
		}
		if c == '?' {
			s.pos += 2
			if !s.skipPI() {
				return false
			}
			continue
		}
		p := s.pos + 2
		inQuote := byte(0)
		for p < n {
			b := d[p]
			if inQuote != 0 {
				if b == inQuote {
					inQuote = 0
				}
				p++
				continue
			}
			if b == '"' || b == '\'' {
				inQuote = b
				p++
				continue
			}
			if b == '>' {
				if d[p-1] != '/' {
					depth++
				}
				p++
				break
			}
			p++
		}
		if inQuote != 0 || p > n {
			s.failed = true
			return false
		}
		s.pos = p
	}
	if depth != 0 {
		s.failed = true
		return false
	}
	s.popNS(tag.nsMark)
	return true
}

// readCharData 读取简单文本元素内的全部字符数据并闭合该元素，遇嵌套子元素返回false回退标准解码器
// 入参: tag 当前元素起始标签
// 返回: string 解码后字符内容, bool 是否成功
func (s *fastXMLScanner) readCharData(tag fastXMLTag) (string, bool) {
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return "", true
	}
	d := s.data
	n := len(d)
	start := s.pos
	lt := bytes.IndexByte(d[start:], '<')
	if lt >= 0 && start+lt+1 < n && d[start+lt+1] == '/' {
		endPos := start + lt
		gt := bytes.IndexByte(d[endPos+2:], '>')
		if gt >= 0 {
			endName := trimRightASCIIWhitespace(d[endPos+2 : endPos+2+gt])
			if bytes.Equal(endName, tag.fullName) {
				s.pos = endPos + 2 + gt + 1
				s.popNS(tag.nsMark)
				return decodeXMLTextChunk(d[start:endPos])
			}
		}
	}
	var out strings.Builder
	for s.pos < n {
		idx := bytes.IndexByte(d[s.pos:], '<')
		if idx < 0 {
			s.failed = true
			return "", false
		}
		if idx > 0 {
			chunk, ok := decodeXMLTextChunk(d[s.pos : s.pos+idx])
			if !ok {
				s.failed = true
				return "", false
			}
			out.WriteString(chunk)
		}
		s.pos += idx
		if s.pos+1 >= n {
			s.failed = true
			return "", false
		}
		next := d[s.pos+1]
		if next == '/' {
			gt := bytes.IndexByte(d[s.pos+2:], '>')
			if gt < 0 {
				s.failed = true
				return "", false
			}
			endName := trimRightASCIIWhitespace(d[s.pos+2 : s.pos+2+gt])
			if !bytes.Equal(endName, tag.fullName) {
				s.failed = true
				return "", false
			}
			s.pos += 2 + gt + 1
			s.popNS(tag.nsMark)
			return out.String(), true
		}
		if next == '!' {
			if s.pos+4 <= n && d[s.pos+2] == '-' && d[s.pos+3] == '-' {
				s.pos += 4
				if !s.skipComment() {
					return "", false
				}
				continue
			}
			if s.pos+9 <= n && bytes.Equal(d[s.pos:s.pos+9], []byte("<![CDATA[")) {
				ci := bytes.Index(d[s.pos+9:], []byte("]]>"))
				if ci < 0 {
					s.failed = true
					return "", false
				}
				cdata := d[s.pos+9 : s.pos+9+ci]
				if bytes.IndexByte(cdata, '\r') >= 0 {
					out.WriteString(normalizeXMLNewlines(cdata))
				} else {
					out.Write(cdata)
				}
				s.pos += 9 + ci + 3
				continue
			}
		}
		if next == '?' {
			s.pos += 2
			if !s.skipPI() {
				return "", false
			}
			continue
		}
		s.failed = true
		return "", false
	}
	s.failed = true
	return "", false
}

// decodeSubtreeViaStd 将冷门复杂子树（渐变、底纹、动作或边框）包裹当前活跃命名空间后委托标准xml.Decoder解码
// 入参: tag 子树根标签, decodeElem 解码回调
// 返回: bool 是否解码成功
func (s *fastXMLScanner) decodeSubtreeViaStd(tag fastXMLTag, decodeElem func(*xml.Decoder, xml.StartElement) error) bool {
	nsSnapshot := make([]fastXMLNSBinding, tag.nsMark)
	copy(nsSnapshot, s.ns[:tag.nsMark])
	startPos := tag.startPos
	if !s.skipElement(tag) {
		return false
	}
	raw := s.data[startPos:s.pos]
	var wrapped bytes.Buffer
	wrapped.Grow(len(raw) + 64 + len(nsSnapshot)*48)
	wrapped.WriteString("<_w")
	seen := make(map[string]bool, len(nsSnapshot))
	for i := len(nsSnapshot) - 1; i >= 0; i-- {
		b := nsSnapshot[i]
		if seen[b.prefix] {
			continue
		}
		seen[b.prefix] = true
		if b.prefix == "" {
			wrapped.WriteString(` xmlns="`)
		} else {
			wrapped.WriteString(` xmlns:`)
			wrapped.WriteString(b.prefix)
			wrapped.WriteString(`="`)
		}
		_ = xml.EscapeText(&wrapped, []byte(b.uri))
		wrapped.WriteByte('"')
	}
	wrapped.WriteByte('>')
	wrapped.Write(raw)
	wrapped.WriteString("</_w>")
	dec := xml.NewDecoder(bytes.NewReader(wrapped.Bytes()))
	for {
		tok, err := dec.Token()
		if err != nil {
			s.failed = true
			return false
		}
		if st, ok := tok.(xml.StartElement); ok && st.Name.Local == "_w" {
			break
		}
	}
	for {
		tok, err := dec.Token()
		if err != nil {
			s.failed = true
			return false
		}
		if st, ok := tok.(xml.StartElement); ok {
			if err := decodeElem(dec, ofdXMLStart(st)); err != nil {
				s.failed = true
				return false
			}
			return true
		}
	}
}

// decodePageChildren 解析Page根节点下的Area、Template、PageRes、Content和Actions
// 入参: parent Page起始标签, page 输出页面内容, textOnly 仅文字模式, fillTyped 是否填充按类型切片
// 返回: bool 是否成功
func (s *fastXMLScanner) decodePageChildren(parent fastXMLTag, page *PageContent, textOnly, fillTyped bool) bool {
	parentName := xml.Name{Space: parent.space, Local: string(parent.local)}
	for {
		child, ok := s.nextChildOrEnd(parent.fullName)
		if !ok {
			return !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		switch string(child.local) {
		case "Area":
			if !s.decodePageArea(child, &page.Area) {
				return false
			}
		case "Template":
			var tpl Template
			for _, a := range child.attrs {
				switch string(a.local) {
				case "TemplateID":
					v, ok := decodeXMLAttrValue(a.val)
					if !ok {
						return false
					}
					tpl.TemplateID = v
				case "ZOrder":
					v, ok := decodeXMLAttrValue(a.val)
					if !ok {
						return false
					}
					tpl.ZOrder = v
				}
			}
			if !s.skipElement(child) {
				return false
			}
			page.Template = append(page.Template, tpl)
		case "PageRes":
			loc, ok := s.readCharData(child)
			if !ok {
				return false
			}
			page.PageRes = append(page.PageRes, loc)
		case "Content":
			if !s.decodeContent(child, &page.Content, textOnly, fillTyped) {
				return false
			}
		case "Actions":
			if textOnly {
				if !s.skipElement(child) {
					return false
				}
				continue
			}
			if !s.decodeActions(child, &page.Actions) {
				return false
			}
		default:
			if !s.skipElement(child) {
				return false
			}
		}
	}
}

// decodePageArea 解析PageArea节点下的四类盒模型坐标文本
// 入参: parent Area起始标签, area 输出页面区域
// 返回: bool 是否成功
func (s *fastXMLScanner) decodePageArea(parent fastXMLTag, area *PageArea) bool {
	*area = PageArea{}
	if parent.selfEnd {
		s.popNS(parent.nsMark)
		return true
	}
	parentName := xml.Name{Space: parent.space, Local: string(parent.local)}
	for {
		child, ok := s.nextChildOrEnd(parent.fullName)
		if !ok {
			s.popNS(parent.nsMark)
			return !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		switch string(child.local) {
		case "PhysicalBox":
			v, ok := s.readCharData(child)
			if !ok {
				return false
			}
			area.PhysicalBox = v
		case "ApplicationBox":
			v, ok := s.readCharData(child)
			if !ok {
				return false
			}
			area.ApplicationBox = v
		case "ContentBox":
			v, ok := s.readCharData(child)
			if !ok {
				return false
			}
			area.ContentBox = v
		case "BleedBox":
			v, ok := s.readCharData(child)
			if !ok {
				return false
			}
			area.BleedBox = v
		default:
			if !s.skipElement(child) {
				return false
			}
		}
	}
}

// decodeContent 解析Content容器下的所有Layer节点
// 入参: parent Content起始标签, content 输出内容容器, textOnly 仅文字模式, fillTyped 是否填充按类型切片
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeContent(parent fastXMLTag, content *Content, textOnly, fillTyped bool) bool {
	*content = Content{}
	if parent.selfEnd {
		s.popNS(parent.nsMark)
		return true
	}
	parentName := xml.Name{Space: parent.space, Local: string(parent.local)}
	for {
		child, ok := s.nextChildOrEnd(parent.fullName)
		if !ok {
			s.popNS(parent.nsMark)
			return !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "Layer" {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		var layer Layer
		if !s.decodeLayer(child, &layer, textOnly, fillTyped) {
			return false
		}
		content.Layer = append(content.Layer, layer)
	}
}

// decodeLayer 解析单个Layer并按剩余字节预分配Objects容量以消除扩容拷贝
// 入参: parent Layer起始标签, layer 输出图层, textOnly 仅文字模式, fillTyped 是否填充按类型切片
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeLayer(parent fastXMLTag, layer *Layer, textOnly, fillTyped bool) bool {
	*layer = Layer{}
	for _, a := range parent.attrs {
		switch string(a.local) {
		case "ID":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			layer.ID = v
		case "Type":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			layer.Type = v
		case "DrawParam":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			layer.DrawParam = v
		}
	}
	if parent.selfEnd {
		s.popNS(parent.nsMark)
		return true
	}
	rem := len(s.data) - s.pos
	est := min(max(rem/512, 4), 2048)
	if textOnly {
		est = min(max(rem/1024, 4), 1024)
	}
	layer.Objects = make([]GraphicObject, 0, est)
	var blocks *[]PageBlock
	if fillTyped {
		blocks = &layer.PageBlock
	}
	if !s.decodeLayerChildren(parent, &layer.Objects, blocks, nil, textOnly, fillTyped) {
		return false
	}
	s.popNS(parent.nsMark)
	if fillTyped && len(layer.Objects) > 0 {
		fillTypedObjects(layer.Objects, &layer.TextObject, &layer.PathObject, &layer.ImageObject, &layer.CompositeObject)
	}
	return true
}

// decodeLayerChildren 解析Layer或PageBlock内的所有图元并原地写入Objects切片，按需同步装配PageBlock树
// 入参: parent 容器标签, objects 图元输出切片指针, blocks 可选页块树输出切片指针, blockStack 当前页块层级栈, textOnly 仅文字模式, fillTyped 是否填充按类型切片与页块树
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeLayerChildren(parent fastXMLTag, objects *[]GraphicObject, blocks *[]PageBlock, blockStack []string, textOnly, fillTyped bool) bool {
	parentName := xml.Name{Space: parent.space, Local: string(parent.local)}
	for {
		child, ok := s.nextChildOrEndSkip(parent.fullName, textOnly)
		if !ok {
			return !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		switch string(child.local) {
		case "TextObject":
			obj := s.arena.allocText()
			if !s.decodeTextObject(child, obj, textOnly) {
				return false
			}
			*objects = append(*objects, GraphicObject{Type: "TextObject", TextObject: obj, pageBlocks: blockStack})
		case "PathObject":
			if textOnly {
				if !s.skipElement(child) {
					return false
				}
				continue
			}
			obj := s.arena.allocPath()
			if !s.decodePathObject(child, obj) {
				return false
			}
			*objects = append(*objects, GraphicObject{Type: "PathObject", PathObject: obj, pageBlocks: blockStack})
		case "ImageObject":
			if textOnly {
				if !s.skipElement(child) {
					return false
				}
				continue
			}
			obj := s.arena.allocImage()
			if !s.decodeImageObject(child, obj) {
				return false
			}
			*objects = append(*objects, GraphicObject{Type: "ImageObject", ImageObject: obj, pageBlocks: blockStack})
		case "CompositeObject":
			obj := s.arena.allocComposite()
			if !s.decodeCompositeObject(child, obj, textOnly) {
				return false
			}
			*objects = append(*objects, GraphicObject{Type: "CompositeObject", CompositeObject: obj, pageBlocks: blockStack})
		case "PageBlock":
			if len(blockStack) >= maxPageBlockDepth {
				s.err = fmt.Errorf("page block nesting depth exceeds limit %d", maxPageBlockDepth)
				s.failed = true
				return false
			}
			var id string
			for _, a := range child.attrs {
				if string(a.local) == "ID" {
					v, ok := decodeXMLAttrValue(a.val)
					if !ok {
						return false
					}
					id = v
					break
				}
			}
			nextStack := make([]string, len(blockStack)+1)
			copy(nextStack, blockStack)
			nextStack[len(blockStack)] = id
			if fillTyped && blocks != nil {
				block := PageBlock{ID: id}
				before := len(*objects)
				if !child.selfEnd {
					if !s.decodeLayerChildren(child, objects, &block.PageBlock, nextStack, textOnly, true) {
						return false
					}
				}
				s.popNS(child.nsMark)
				if len(*objects) > before {
					added := (*objects)[before:]
					block.Objects = make([]GraphicObject, len(added))
					copy(block.Objects, added)
					depth := len(nextStack)
					for i := range added {
						if len(added[i].pageBlocks) != depth {
							continue
						}
						switch added[i].Type {
						case "TextObject":
							block.TextObject = append(block.TextObject, *added[i].TextObject)
						case "PathObject":
							block.PathObject = append(block.PathObject, *added[i].PathObject)
						case "ImageObject":
							block.ImageObject = append(block.ImageObject, *added[i].ImageObject)
						case "CompositeObject":
							block.CompositeObject = append(block.CompositeObject, *added[i].CompositeObject)
						}
					}
				}
				*blocks = append(*blocks, block)
				continue
			}
			if !child.selfEnd {
				if !s.decodeLayerChildren(child, objects, nil, nextStack, textOnly, false) {
					return false
				}
			}
			s.popNS(child.nsMark)
		default:
			if !s.skipElement(child) {
				return false
			}
		}
	}
}

// decodeTextObject 原地解析TextObject属性与子元素，完整保留CGTransform与TextCode位置对应语义
// 入参: tag TextObject起始标签, value 输出文本对象指针, textOnly 仅文字模式
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeTextObject(tag fastXMLTag, value *TextObject, textOnly bool) bool {
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "ID":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			value.ID = v
		case "Name":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			value.Name = v
		case "Boundary":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			value.Boundary = v
		case "DrawParam":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			value.DrawParam = v
		case "LineWidth":
			if textOnly {
				continue
			}
			v, ok := parseFastXMLFloat(a.val)
			if !ok {
				return false
			}
			value.LineWidth = v
			value.LineWidthSet = v == 0
		case "Cap":
			if textOnly {
				continue
			}
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			value.Cap = v
		case "DashPattern":
			if textOnly {
				continue
			}
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			value.DashPattern = v
			value.DashPatternSet = v == ""
		case "DashOffset":
			if textOnly {
				continue
			}
			v, ok := parseFastXMLFloat(a.val)
			if !ok {
				return false
			}
			value.DashOffset = s.arena.allocFloat64(v)
		case "Join":
			if textOnly {
				continue
			}
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			value.Join = v
		case "MiterLimit":
			if textOnly {
				continue
			}
			v, ok := parseFastXMLFloat(a.val)
			if !ok {
				return false
			}
			value.MiterLimit = v
			value.MiterLimitSet = v == 0
		case "Font":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			value.Font = v
		case "Size":
			v, ok := parseFastXMLFloat(a.val)
			if !ok {
				return false
			}
			value.Size = v
		case "Weight":
			v, ok := parseFastXMLInt(a.val)
			if !ok {
				return false
			}
			value.Weight = v
			value.WeightSet = true
		case "Italic":
			v, ok := parseFastXMLBool(a.val)
			if !ok {
				return false
			}
			value.Italic = v
			value.ItalicSet = true
		case "HScale":
			v, ok := parseFastXMLFloat(a.val)
			if !ok {
				return false
			}
			value.HScale = v
		case "ReadDirection":
			v, ok := parseFastXMLInt(a.val)
			if !ok {
				return false
			}
			value.ReadDirection = v
		case "CharDirection":
			v, ok := parseFastXMLInt(a.val)
			if !ok {
				return false
			}
			value.CharDirection = v
		case "CTM":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			value.CTM = v
		case "Alpha":
			if textOnly {
				continue
			}
			v, ok := parseFastXMLInt(a.val)
			if !ok {
				return false
			}
			value.Alpha = s.arena.allocInt(v)
		case "Visible":
			v, ok := parseFastXMLBool(a.val)
			if !ok {
				return false
			}
			value.Visible = s.arena.allocBool(v)
		case "Fill":
			if textOnly {
				continue
			}
			v, ok := parseFastXMLBool(a.val)
			if !ok {
				return false
			}
			value.Fill = s.arena.allocBool(v)
		case "Stroke":
			if textOnly {
				continue
			}
			v, ok := parseFastXMLBool(a.val)
			if !ok {
				return false
			}
			value.Stroke = s.arena.allocBool(v)
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	baseCodes := len(s.scratchCodes)
	basePending := len(s.scratchPending)
	defer func() {
		s.scratchCodes = s.scratchCodes[:baseCodes]
		s.scratchPending = s.scratchPending[:basePending]
	}()
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			if s.failed {
				return false
			}
			break
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		switch string(child.local) {
		case "TextCode":
			var code TextCode
			for _, a := range child.attrs {
				switch string(a.local) {
				case "X":
					v, ok := decodeXMLAttrValue(a.val)
					if !ok {
						return false
					}
					code.X = v
				case "Y":
					v, ok := decodeXMLAttrValue(a.val)
					if !ok {
						return false
					}
					code.Y = v
				case "DeltaX":
					v, ok := decodeXMLAttrValue(a.val)
					if !ok {
						return false
					}
					code.DeltaX = v
				case "DeltaY":
					v, ok := decodeXMLAttrValue(a.val)
					if !ok {
						return false
					}
					code.DeltaY = v
				case "Index":
					v, ok := decodeXMLAttrValue(a.val)
					if !ok {
						return false
					}
					code.Index = v
				}
			}
			text, ok := s.readCharData(child)
			if !ok {
				return false
			}
			code.Value = text
			s.scratchCodes = append(s.scratchCodes, code)
		case "FillColor":
			if textOnly {
				if !s.skipElement(child) {
					return false
				}
				continue
			}
			fc, ok := s.decodeFillColor(child)
			if !ok {
				return false
			}
			value.FillColor = fc
		case "StrokeColor":
			if textOnly {
				if !s.skipElement(child) {
					return false
				}
				continue
			}
			sc, ok := s.decodeFillColor(child)
			if !ok {
				return false
			}
			value.StrokeColor = (*StrokeColor)(sc)
		case "CGTransform":
			item, ok := s.decodeCGTransform(child)
			if !ok {
				return false
			}
			s.scratchPending = append(s.scratchPending, fastPendingTransform{item: item, afterCodes: len(s.scratchCodes) - baseCodes})
		case "Clips":
			clips, ok := s.decodeClips(child)
			if !ok {
				return false
			}
			value.Clips = clips
		case "Actions":
			if textOnly {
				if !s.skipElement(child) {
					return false
				}
				continue
			}
			if !s.decodeActions(child, &value.Actions) {
				return false
			}
		default:
			if !s.skipElement(child) {
				return false
			}
		}
	}
	s.popNS(tag.nsMark)
	codes := s.scratchCodes[baseCodes:]
	if len(codes) != 0 {
		value.TextCode = s.arena.allocTextCodes(codes)
	}
	pending := s.scratchPending[basePending:]
	if len(pending) != 0 && len(value.TextCode) != 0 {
		nCodes := len(value.TextCode)
		if cap(s.scratchOffsets) < nCodes {
			s.scratchOffsets = make([]int, nCodes)
		} else {
			s.scratchOffsets = s.scratchOffsets[:nCodes]
		}
		if cap(s.scratchLengths) < nCodes {
			s.scratchLengths = make([]int, nCodes)
		} else {
			s.scratchLengths = s.scratchLengths[:nCodes]
		}
		offsets := s.scratchOffsets
		lengths := s.scratchLengths
		total := 0
		for i, code := range value.TextCode {
			offsets[i] = total
			lengths[i] = countTextCodeRunes(code.Value)
			total += lengths[i]
		}
		baseCG := len(s.scratchCG)
		for _, entry := range pending {
			item := entry.item
			if item.CodePosition < 0 {
				continue
			}
			pos := item.CodePosition
			switch {
			case entry.afterCodes == 0:
				if pos >= total {
					continue
				}
			case entry.afterCodes < len(value.TextCode):
				segLen := lengths[entry.afterCodes]
				if pos < segLen {
					pos += offsets[entry.afterCodes]
				} else if pos >= total {
					continue
				}
			default:
				if pos >= total {
					continue
				}
			}
			if item.CodeCount <= 0 {
				item.CodeCount = 1
			}
			if item.CodeCount > total-pos {
				item.CodeCount = total - pos
			}
			if item.GlyphCount <= 0 {
				if n := countASCIIFields(item.Glyphs); n > 0 {
					item.GlyphCount = n
				} else {
					item.GlyphCount = 1
				}
			}
			item.CodePosition = pos
			s.scratchCG = append(s.scratchCG, item)
		}
		if len(s.scratchCG) > baseCG {
			value.CGTransform = s.arena.allocCGTransforms(s.scratchCG[baseCG:])
		}
		s.scratchCG = s.scratchCG[:baseCG]
	}
	return true
}

// decodeCGTransform 解析单个CGTransform节点及其Glyphs子节点
// 入参: tag CGTransform起始标签
// 返回: CGTransform 字形变换, bool 是否成功
func (s *fastXMLScanner) decodeCGTransform(tag fastXMLTag) (CGTransform, bool) {
	tr := CGTransform{CodeCount: 1, GlyphCount: 1}
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "CodePosition":
			v, ok := parseFastXMLInt(a.val)
			if !ok {
				return CGTransform{}, false
			}
			tr.CodePosition = v
		case "CodeCount":
			v, ok := parseFastXMLInt(a.val)
			if !ok {
				return CGTransform{}, false
			}
			tr.CodeCount = v
		case "GlyphCount":
			v, ok := parseFastXMLInt(a.val)
			if !ok {
				return CGTransform{}, false
			}
			tr.GlyphCount = v
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return tr, true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return tr, !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return CGTransform{}, false
			}
			continue
		}
		if string(child.local) == "Glyphs" {
			v, ok := s.readCharData(child)
			if !ok {
				return CGTransform{}, false
			}
			tr.Glyphs = v
		} else if !s.skipElement(child) {
			return CGTransform{}, false
		}
	}
}

// decodePathObject 原地解析PathObject属性与子元素
// 入参: tag PathObject起始标签, p 输出路径对象指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodePathObject(tag fastXMLTag, p *PathObject) bool {
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "ID":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			p.ID = v
		case "Name":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			p.Name = v
		case "Boundary":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			p.Boundary = v
		case "DrawParam":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			p.DrawParam = v
		case "LineWidth":
			v, ok := parseFastXMLFloat(a.val)
			if !ok {
				return false
			}
			p.LineWidth = v
			p.LineWidthSet = v == 0
		case "Join":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			p.Join = v
		case "Cap":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			p.Cap = v
		case "DashOffset":
			v, ok := parseFastXMLFloat(a.val)
			if !ok {
				return false
			}
			p.DashOffset = s.arena.allocFloat64(v)
		case "DashPattern":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			p.DashPattern = v
			p.DashPatternSet = v == ""
		case "MiterLimit":
			v, ok := parseFastXMLFloat(a.val)
			if !ok {
				return false
			}
			p.MiterLimit = v
			p.MiterLimitSet = v == 0
		case "CTM":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			p.CTM = v
		case "Alpha":
			v, ok := parseFastXMLInt(a.val)
			if !ok {
				return false
			}
			p.Alpha = s.arena.allocInt(v)
		case "Visible":
			v, ok := parseFastXMLBool(a.val)
			if !ok {
				return false
			}
			p.Visible = s.arena.allocBool(v)
		case "Stroke":
			v, ok := parseFastXMLBool(a.val)
			if !ok {
				return false
			}
			p.Stroke = s.arena.allocBool(v)
		case "Fill":
			v, ok := parseFastXMLBool(a.val)
			if !ok {
				return false
			}
			p.Fill = s.arena.allocBool(v)
		case "Rule":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			p.Rule = v
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		switch string(child.local) {
		case "AbbreviatedData":
			text, ok := s.readCharData(child)
			if !ok {
				return false
			}
			p.AbbreviatedData = text
		case "FillColor":
			fc, ok := s.decodeFillColor(child)
			if !ok {
				return false
			}
			p.FillColor = fc
		case "StrokeColor":
			sc, ok := s.decodeFillColor(child)
			if !ok {
				return false
			}
			p.StrokeColor = (*StrokeColor)(sc)
		case "Clips":
			clips, ok := s.decodeClips(child)
			if !ok {
				return false
			}
			p.Clips = clips
		case "Actions":
			if !s.decodeActions(child, &p.Actions) {
				return false
			}
		default:
			if !s.skipElement(child) {
				return false
			}
		}
	}
}

// decodeImageObject 原地解析ImageObject属性与子元素
// 入参: tag ImageObject起始标签, img 输出图像对象指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeImageObject(tag fastXMLTag, img *ImageObject) bool {
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "ID":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			img.ID = v
		case "Name":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			img.Name = v
		case "Boundary":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			img.Boundary = v
		case "DrawParam":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			img.DrawParam = v
		case "LineWidth":
			v, ok := parseFastXMLFloat(a.val)
			if !ok {
				return false
			}
			img.LineWidth = v
			img.LineWidthSet = v == 0
		case "Cap":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			img.Cap = v
		case "Join":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			img.Join = v
		case "MiterLimit":
			v, ok := parseFastXMLFloat(a.val)
			if !ok {
				return false
			}
			img.MiterLimit = v
			img.MiterLimitSet = v == 0
		case "DashOffset":
			v, ok := parseFastXMLFloat(a.val)
			if !ok {
				return false
			}
			img.DashOffset = s.arena.allocFloat64(v)
		case "DashPattern":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			img.DashPattern = v
			img.DashPatternSet = v == ""
		case "ResourceID":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			img.ResourceID = v
		case "Substitution":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			img.Substitution = v
		case "ImageMask":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			img.ImageMask = v
		case "CTM":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			img.CTM = v
		case "Alpha":
			v, ok := parseFastXMLInt(a.val)
			if !ok {
				return false
			}
			img.Alpha = s.arena.allocInt(v)
		case "Visible":
			v, ok := parseFastXMLBool(a.val)
			if !ok {
				return false
			}
			img.Visible = s.arena.allocBool(v)
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		switch string(child.local) {
		case "Border":
			if !s.decodeSubtreeViaStd(child, func(d *xml.Decoder, st xml.StartElement) error {
				return d.DecodeElement(&img.Border, &st)
			}) {
				return false
			}
		case "Clips":
			clips, ok := s.decodeClips(child)
			if !ok {
				return false
			}
			img.Clips = clips
		case "Actions":
			if !s.decodeActions(child, &img.Actions) {
				return false
			}
		default:
			if !s.skipElement(child) {
				return false
			}
		}
	}
}

// decodeCompositeObject 原地解析CompositeObject属性与子元素
// 入参: tag CompositeObject起始标签, c 输出复合对象指针, textOnly 仅文字模式
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeCompositeObject(tag fastXMLTag, c *CompositeObject, textOnly bool) bool {
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "ID":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			c.ID = v
		case "Name":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			c.Name = v
		case "ResourceID":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			c.ResourceID = v
		case "Boundary":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			c.Boundary = v
		case "CTM":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			c.CTM = v
		case "DrawParam":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			c.DrawParam = v
		case "Cap":
			if textOnly {
				continue
			}
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			c.Cap = v
		case "Join":
			if textOnly {
				continue
			}
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			c.Join = v
		case "DashPattern":
			if textOnly {
				continue
			}
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return false
			}
			c.DashPattern = v
			c.DashPatternSet = v == ""
		case "LineWidth":
			if textOnly {
				continue
			}
			if len(bytes.TrimSpace(a.val)) != 0 {
				v, ok := parseFastXMLFloat(a.val)
				if !ok {
					return false
				}
				c.LineWidth = v
				c.LineWidthSet = v == 0
			}
		case "MiterLimit":
			if textOnly {
				continue
			}
			if len(bytes.TrimSpace(a.val)) != 0 {
				v, ok := parseFastXMLFloat(a.val)
				if !ok {
					return false
				}
				c.MiterLimit = v
				c.MiterLimitSet = v == 0
			}
		case "DashOffset":
			if textOnly {
				continue
			}
			if len(bytes.TrimSpace(a.val)) != 0 {
				v, ok := parseFastXMLFloat(a.val)
				if !ok {
					return false
				}
				c.DashOffset = s.arena.allocFloat64(v)
			}
		case "Alpha":
			if textOnly {
				continue
			}
			if len(bytes.TrimSpace(a.val)) != 0 {
				v, ok := parseFastXMLInt(a.val)
				if !ok {
					return false
				}
				c.Alpha = s.arena.allocInt(v)
			}
		case "Visible":
			if len(bytes.TrimSpace(a.val)) != 0 {
				v, ok := parseFastXMLBool(a.val)
				if !ok {
					return false
				}
				c.Visible = s.arena.allocBool(v)
			}
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		switch string(child.local) {
		case "Clips":
			clips, ok := s.decodeClips(child)
			if !ok {
				return false
			}
			c.Clips = clips
		case "Actions":
			if textOnly {
				if !s.skipElement(child) {
					return false
				}
				continue
			}
			if !s.decodeActions(child, &c.Actions) {
				return false
			}
		default:
			if !s.skipElement(child) {
				return false
			}
		}
	}
}

// decodeFillColor 零反射解析纯色、轴向渐变与径向渐变FillColor或StrokeColor，网格和底纹子元素局部回退标准库
// 入参: tag 颜色起始标签
// 返回: *FillColor 颜色指针, bool 是否成功
func (s *fastXMLScanner) decodeFillColor(tag fastXMLTag) (*FillColor, bool) {
	fc := s.arena.allocFillColor()
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "Value":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return nil, false
			}
			fc.Value = v
		case "ColorSpace":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return nil, false
			}
			fc.ColorSpace = v
		case "Index":
			v := 0
			if len(trimASCIIWhitespace(a.val)) != 0 {
				var ok bool
				v, ok = parseFastXMLInt(a.val)
				if !ok {
					return nil, false
				}
			}
			fc.Index = s.arena.allocInt(v)
		case "Alpha":
			v := 0
			if len(trimASCIIWhitespace(a.val)) != 0 {
				var ok bool
				v, ok = parseFastXMLInt(a.val)
				if !ok {
					return nil, false
				}
			}
			fc.Alpha = s.arena.allocInt(v)
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return fc, true
	}
	savedPos := s.pos
	s.skipWS()
	if s.pos+2 < len(s.data) && s.data[s.pos] == '<' && s.data[s.pos+1] == '/' {
		gt := bytes.IndexByte(s.data[s.pos+2:], '>')
		if gt < 0 || !bytes.Equal(trimRightASCIIWhitespace(s.data[s.pos+2:s.pos+2+gt]), tag.fullName) {
			s.failed = true
			return nil, false
		}
		s.pos += 2 + gt + 1
		s.popNS(tag.nsMark)
		return fc, true
	}
	s.pos = savedPos
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	var schemaMesh *LaGouraudShd
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			if s.failed {
				return nil, false
			}
			break
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return nil, false
			}
			continue
		}
		switch string(child.local) {
		case "AxialShd":
			shd, ok := s.decodeAxialShd(child)
			if !ok {
				return nil, false
			}
			fc.AxialShd = shd
		case "RadialShd":
			shd, ok := s.decodeRadialShd(child)
			if !ok {
				return nil, false
			}
			fc.RadialShd = shd
		case "Pattern":
			if !s.decodeSubtreeViaStd(child, func(d *xml.Decoder, st xml.StartElement) error {
				return d.DecodeElement(&fc.Pattern, &st)
			}) {
				return nil, false
			}
		case "GouraudShd":
			if !s.decodeSubtreeViaStd(child, func(d *xml.Decoder, st xml.StartElement) error {
				return d.DecodeElement(&fc.GouraudShd, &st)
			}) {
				return nil, false
			}
		case "LaGouraudShd":
			if !s.decodeSubtreeViaStd(child, func(d *xml.Decoder, st xml.StartElement) error {
				return d.DecodeElement(&fc.LaGouraudShd, &st)
			}) {
				return nil, false
			}
		case "LaGourandShd":
			if !s.decodeSubtreeViaStd(child, func(d *xml.Decoder, st xml.StartElement) error {
				return d.DecodeElement(&schemaMesh, &st)
			}) {
				return nil, false
			}
		default:
			fc.unsupported = true
			if !s.skipElement(child) {
				return nil, false
			}
		}
	}
	if fc.LaGouraudShd == nil {
		fc.LaGouraudShd = schemaMesh
	}
	s.popNS(tag.nsMark)
	return fc, true
}

// decodeAxialShd 零反射解析轴向渐变参数及其Segment分段列表
// 入参: tag AxialShd起始标签
// 返回: *AxialShd 轴向渐变, bool 是否成功
func (s *fastXMLScanner) decodeAxialShd(tag fastXMLTag) (*AxialShd, bool) {
	shd := &AxialShd{}
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "MapType":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return nil, false
			}
			shd.MapType = v
		case "Extend":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return nil, false
			}
			shd.Extend = v
		case "StartPoint":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return nil, false
			}
			shd.StartPoint = v
		case "EndPoint":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return nil, false
			}
			shd.EndPoint = v
		case "MapUnit":
			if len(trimASCIIWhitespace(a.val)) != 0 {
				v, ok := parseFastXMLFloat(a.val)
				if !ok {
					return nil, false
				}
				shd.MapUnit = v
			}
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return shd, true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return shd, !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "Segment" {
			if !s.skipElement(child) {
				return nil, false
			}
			continue
		}
		seg, ok := s.decodeShdSegment(child)
		if !ok {
			return nil, false
		}
		shd.Segment = append(shd.Segment, seg)
	}
}

// decodeRadialShd 零反射解析径向渐变参数及其Segment分段列表
// 入参: tag RadialShd起始标签
// 返回: *RadialShd 径向渐变, bool 是否成功
func (s *fastXMLScanner) decodeRadialShd(tag fastXMLTag) (*RadialShd, bool) {
	shd := &RadialShd{}
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "MapType":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return nil, false
			}
			shd.MapType = v
		case "Extend":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return nil, false
			}
			shd.Extend = v
		case "StartPoint":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return nil, false
			}
			shd.StartPoint = v
		case "EndPoint":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return nil, false
			}
			shd.EndPoint = v
		case "MapUnit":
			if len(trimASCIIWhitespace(a.val)) != 0 {
				v, ok := parseFastXMLFloat(a.val)
				if !ok {
					return nil, false
				}
				shd.MapUnit = v
			}
		case "Eccentricity":
			if len(trimASCIIWhitespace(a.val)) != 0 {
				v, ok := parseFastXMLFloat(a.val)
				if !ok {
					return nil, false
				}
				shd.Eccentricity = v
			}
		case "Angle":
			if len(trimASCIIWhitespace(a.val)) != 0 {
				v, ok := parseFastXMLFloat(a.val)
				if !ok {
					return nil, false
				}
				shd.Angle = v
			}
		case "StartRadius":
			if len(trimASCIIWhitespace(a.val)) != 0 {
				v, ok := parseFastXMLFloat(a.val)
				if !ok {
					return nil, false
				}
				shd.StartRadius = v
			}
		case "EndRadius":
			if len(trimASCIIWhitespace(a.val)) != 0 {
				v, ok := parseFastXMLFloat(a.val)
				if !ok {
					return nil, false
				}
				shd.EndRadius = v
			}
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return shd, true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return shd, !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "Segment" {
			if !s.skipElement(child) {
				return nil, false
			}
			continue
		}
		seg, ok := s.decodeShdSegment(child)
		if !ok {
			return nil, false
		}
		shd.Segment = append(shd.Segment, seg)
	}
}

// decodeShdSegment 零反射解析渐变分段及其Color子元素，保留Position缺省标记
// 入参: tag Segment起始标签
// 返回: ShdSegment 渐变分段, bool 是否成功
func (s *fastXMLScanner) decodeShdSegment(tag fastXMLTag) (ShdSegment, bool) {
	seg := ShdSegment{positionMissing: true}
	for _, a := range tag.attrs {
		if string(a.local) == "Position" {
			raw, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return ShdSegment{}, false
			}
			if raw != "" {
				seg.positionMissing = false
				if strings.TrimSpace(raw) != "" {
					v, ok := parseFastXMLFloat(a.val)
					if !ok {
						return ShdSegment{}, false
					}
					seg.Position = v
				}
			}
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return seg, true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return seg, !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "Color" {
			if !s.skipElement(child) {
				return ShdSegment{}, false
			}
			continue
		}
		color, ok := s.decodeShdColor(child)
		if !ok {
			return ShdSegment{}, false
		}
		seg.Color = color
	}
}

// decodeShdColor 零反射解析渐变基本颜色属性并跳过扩展子节点
// 入参: tag Color起始标签
// 返回: ShdColor 渐变颜色, bool 是否成功
func (s *fastXMLScanner) decodeShdColor(tag fastXMLTag) (ShdColor, bool) {
	var color ShdColor
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "Value":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return ShdColor{}, false
			}
			color.Value = v
		case "ColorSpace":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return ShdColor{}, false
			}
			color.ColorSpace = v
		case "Index":
			v := 0
			if len(trimASCIIWhitespace(a.val)) != 0 {
				var ok bool
				v, ok = parseFastXMLInt(a.val)
				if !ok {
					return ShdColor{}, false
				}
			}
			color.Index = s.arena.allocInt(v)
		case "Alpha":
			v := 0
			if len(trimASCIIWhitespace(a.val)) != 0 {
				var ok bool
				v, ok = parseFastXMLInt(a.val)
				if !ok {
					return ShdColor{}, false
				}
			}
			color.Alpha = s.arena.allocInt(v)
		}
	}
	if !s.skipElement(tag) {
		return ShdColor{}, false
	}
	return color, true
}

// decodeActions 零反射解析标准OFD Actions容器及其Action子节点
// 入参: tag Actions起始标签, actions 动作接收切片指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeActions(tag fastXMLTag, actions *[]Action) bool {
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "Action" {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		act, ok := s.decodeAction(child)
		if !ok {
			return false
		}
		*actions = append(*actions, act)
	}
}

// decodeAction 零反射解析单个Action元素及其Region/Goto/URI/GotoA/Sound/Movie子节点
// 入参: tag Action起始标签
// 返回: Action 动作结构, bool 是否成功
func (s *fastXMLScanner) decodeAction(tag fastXMLTag) (Action, bool) {
	var act Action
	for _, a := range tag.attrs {
		if string(a.local) == "Event" {
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return Action{}, false
			}
			act.Event = v
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return act, true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return act, !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return Action{}, false
			}
			continue
		}
		switch string(child.local) {
		case "Region":
			region, ok := s.decodeActionRegion(child)
			if !ok {
				return Action{}, false
			}
			act.Region = region
		case "Goto":
			g, ok := s.decodeActionGoto(child)
			if !ok {
				return Action{}, false
			}
			act.Goto = g
		case "URI":
			u, ok := s.decodeActionURI(child)
			if !ok {
				return Action{}, false
			}
			act.URI = u
		case "GotoA":
			ga, ok := s.decodeActionGotoA(child)
			if !ok {
				return Action{}, false
			}
			act.GotoA = ga
		case "Sound":
			snd, ok := s.decodeActionSound(child)
			if !ok {
				return Action{}, false
			}
			act.Sound = snd
		case "Movie":
			mov, ok := s.decodeActionMovie(child)
			if !ok {
				return Action{}, false
			}
			act.Movie = mov
		default:
			if !s.skipElement(child) {
				return Action{}, false
			}
		}
	}
}

// decodeActionRegion 零反射解析Action中的Region及其Area路径指令序列
// 入参: tag Region起始标签
// 返回: *Region 动作区域, bool 是否成功
func (s *fastXMLScanner) decodeActionRegion(tag fastXMLTag) (*Region, bool) {
	region := &Region{}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return region, true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return region, !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "Area" {
			if !s.skipElement(child) {
				return nil, false
			}
			continue
		}
		var area RegionArea
		for _, a := range child.attrs {
			if string(a.local) == "Start" {
				v, ok := decodeXMLAttrValue(a.val)
				if !ok {
					return nil, false
				}
				area.Start = v
			}
		}
		if !child.selfEnd {
			areaName := xml.Name{Space: child.space, Local: string(child.local)}
			for {
				cmdTag, ok := s.nextChildOrEnd(child.fullName)
				if !ok {
					if s.failed {
						return nil, false
					}
					break
				}
				cmdType := string(cmdTag.local)
				if !ofdXMLChild(areaName, xml.Name{Space: cmdTag.space, Local: cmdType}) || !validRegionCommandType(cmdType) {
					if !s.skipElement(cmdTag) {
						return nil, false
					}
					continue
				}
				cmd := RegionCommand{Type: cmdType}
				for _, a := range cmdTag.attrs {
					switch string(a.local) {
					case "Point1":
						v, ok := decodeXMLAttrValue(a.val)
						if !ok {
							return nil, false
						}
						cmd.Point1 = v
					case "Point2":
						v, ok := decodeXMLAttrValue(a.val)
						if !ok {
							return nil, false
						}
						cmd.Point2 = v
					case "Point3":
						v, ok := decodeXMLAttrValue(a.val)
						if !ok {
							return nil, false
						}
						cmd.Point3 = v
					case "EllipseSize":
						v, ok := decodeXMLAttrValue(a.val)
						if !ok {
							return nil, false
						}
						cmd.EllipseSize = v
					case "RotationAngle":
						v, ok := decodeXMLAttrValue(a.val)
						if !ok {
							return nil, false
						}
						cmd.RotationAngle = v
					case "LargeArc":
						v, ok := decodeXMLAttrValue(a.val)
						if !ok {
							return nil, false
						}
						cmd.LargeArc = v
					case "SweepDirection":
						v, ok := decodeXMLAttrValue(a.val)
						if !ok {
							return nil, false
						}
						cmd.SweepDirection = v
					case "EndPoint":
						v, ok := decodeXMLAttrValue(a.val)
						if !ok {
							return nil, false
						}
						cmd.EndPoint = v
					}
				}
				if !s.skipElement(cmdTag) {
					return nil, false
				}
				area.Command = append(area.Command, cmd)
			}
		}
		s.popNS(child.nsMark)
		region.Area = append(region.Area, area)
	}
}

// decodeActionGoto 零反射解析Action中的Goto跳转目标与书签节点
// 入参: tag Goto起始标签
// 返回: *Goto 跳转动作, bool 是否成功
func (s *fastXMLScanner) decodeActionGoto(tag fastXMLTag) (*Goto, bool) {
	g := &Goto{}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return g, true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return g, !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return nil, false
			}
			continue
		}
		switch string(child.local) {
		case "Dest":
			d, ok := s.decodeActionDest(child)
			if !ok {
				return nil, false
			}
			g.Dest = d
		case "Bookmark":
			bm := &GotoBookmark{}
			for _, a := range child.attrs {
				if string(a.local) == "Name" {
					v, ok := decodeXMLAttrValue(a.val)
					if !ok {
						return nil, false
					}
					bm.Name = v
				}
			}
			if !s.skipElement(child) {
				return nil, false
			}
			g.Bookmark = bm
		default:
			if !s.skipElement(child) {
				return nil, false
			}
		}
	}
}

// decodeActionDest 零反射解析Goto目标坐标属性及可选子元素覆盖，遇非有限浮点时失败回退
// 入参: tag Dest起始标签
// 返回: *Dest 跳转目标, bool 是否成功
func (s *fastXMLScanner) decodeActionDest(tag fastXMLTag) (*Dest, bool) {
	dest := &Dest{}
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "Type":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return nil, false
			}
			dest.Type = v
		case "PageID":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return nil, false
			}
			dest.PageID = v
		case "Left":
			v, ok := parseFastXMLFloat(a.val)
			if !ok || !finite(v) {
				s.failed = true
				return nil, false
			}
			dest.Left = s.arena.allocFloat64(v)
		case "Right":
			v, ok := parseFastXMLFloat(a.val)
			if !ok || !finite(v) {
				s.failed = true
				return nil, false
			}
			dest.Right = s.arena.allocFloat64(v)
		case "Top":
			v, ok := parseFastXMLFloat(a.val)
			if !ok || !finite(v) {
				s.failed = true
				return nil, false
			}
			dest.Top = s.arena.allocFloat64(v)
		case "Bottom":
			v, ok := parseFastXMLFloat(a.val)
			if !ok || !finite(v) {
				s.failed = true
				return nil, false
			}
			dest.Bottom = s.arena.allocFloat64(v)
		case "Zoom":
			v, ok := parseFastXMLFloat(a.val)
			if !ok || !finite(v) {
				s.failed = true
				return nil, false
			}
			dest.Zoom = s.arena.allocFloat64(v)
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return dest, true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return dest, !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return nil, false
			}
			continue
		}
		var target **float64
		switch string(child.local) {
		case "Left":
			target = &dest.Left
		case "Right":
			target = &dest.Right
		case "Top":
			target = &dest.Top
		case "Bottom":
			target = &dest.Bottom
		case "Zoom":
			target = &dest.Zoom
		default:
			if !s.skipElement(child) {
				return nil, false
			}
			continue
		}
		text, ok := s.readCharData(child)
		if !ok {
			return nil, false
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		if err != nil || !finite(v) {
			s.failed = true
			return nil, false
		}
		*target = s.arena.allocFloat64(v)
	}
}

// decodeActionURI 零反射解析URI动作属性
// 入参: tag URI起始标签
// 返回: *URI 动作结构, bool 是否成功
func (s *fastXMLScanner) decodeActionURI(tag fastXMLTag) (*URI, bool) {
	u := &URI{}
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "URI":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return nil, false
			}
			u.URI = v
		case "Base":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return nil, false
			}
			u.Base = v
		case "Target":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return nil, false
			}
			u.Target = v
		}
	}
	if !s.skipElement(tag) {
		return nil, false
	}
	return u, true
}

// decodeActionGotoA 零反射解析GotoA附件动作属性
// 入参: tag GotoA起始标签
// 返回: *GotoA 动作结构, bool 是否成功
func (s *fastXMLScanner) decodeActionGotoA(tag fastXMLTag) (*GotoA, bool) {
	ga := &GotoA{}
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "AttachID":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return nil, false
			}
			ga.AttachID = v
		case "NewWindow":
			v, ok := parseFastXMLBool(a.val)
			if !ok {
				return nil, false
			}
			ga.NewWindow = s.arena.allocBool(v)
		}
	}
	if !s.skipElement(tag) {
		return nil, false
	}
	return ga, true
}

// decodeActionSound 零反射解析Sound音频动作属性
// 入参: tag Sound起始标签
// 返回: *Sound 音频动作, bool 是否成功
func (s *fastXMLScanner) decodeActionSound(tag fastXMLTag) (*Sound, bool) {
	snd := &Sound{}
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "ResourceID":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return nil, false
			}
			snd.ResourceID = v
		case "Volume":
			v, ok := parseFastXMLInt(a.val)
			if !ok {
				return nil, false
			}
			snd.Volume = s.arena.allocInt(v)
		case "Repeat":
			v, ok := parseFastXMLBool(a.val)
			if !ok {
				return nil, false
			}
			snd.Repeat = v
		case "Synchronous":
			v, ok := parseFastXMLBool(a.val)
			if !ok {
				return nil, false
			}
			snd.Synchronous = v
		}
	}
	if !s.skipElement(tag) {
		return nil, false
	}
	return snd, true
}

// decodeActionMovie 零反射解析Movie视频动作属性并应用默认Play操作
// 入参: tag Movie起始标签
// 返回: *Movie 视频动作, bool 是否成功
func (s *fastXMLScanner) decodeActionMovie(tag fastXMLTag) (*Movie, bool) {
	mov := &Movie{Operator: "Play"}
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "ResourceID":
			v, ok := decodeXMLAttrValue(a.val)
			if !ok {
				return nil, false
			}
			mov.ResourceID = v
		case "Operator":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return nil, false
			}
			mov.Operator = v
		}
	}
	if !s.skipElement(tag) {
		return nil, false
	}
	return mov, true
}

// decodeClips 原地解析Clips、Clip、Area及其中的Path与Text裁剪对象，保留旧命名空间TransFlag兼容语义
// 入参: tag Clips起始标签
// 返回: *Clips 裁剪集合, bool 是否成功
func (s *fastXMLScanner) decodeClips(tag fastXMLTag) (*Clips, bool) {
	if s.clipDepth >= maxClipDepth {
		s.err = fmt.Errorf("clip nesting depth exceeds limit %d", maxClipDepth)
		s.failed = true
		return nil, false
	}
	s.clipDepth++
	defer func() {
		s.clipDepth--
	}()
	clips := &Clips{}
	if classifyOFDNamespace(tag.space) == ofdXMLLegacy {
		transform := true
		clips.TransFlag = &transform
	}
	for _, a := range tag.attrs {
		if string(a.local) == "TransFlag" {
			v, ok := parseFastXMLBool(a.val)
			if !ok {
				return nil, false
			}
			clips.TransFlag = &v
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return clips, true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return clips, !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "Clip" {
			if !s.skipElement(child) {
				return nil, false
			}
			continue
		}
		var clip Clip
		if !child.selfEnd {
			clipName := xml.Name{Space: child.space, Local: string(child.local)}
			for {
				areaTag, ok := s.nextChildOrEnd(child.fullName)
				if !ok {
					if s.failed {
						return nil, false
					}
					break
				}
				if !ofdXMLChild(clipName, xml.Name{Space: areaTag.space, Local: string(areaTag.local)}) || string(areaTag.local) != "Area" {
					if !s.skipElement(areaTag) {
						return nil, false
					}
					continue
				}
				var area ClipArea
				for _, a := range areaTag.attrs {
					switch string(a.local) {
					case "DrawParam":
						v, ok := decodeXMLAttrValue(a.val)
						if !ok {
							return nil, false
						}
						area.DrawParam = v
					case "CTM":
						v, ok := decodeXMLAttrValue(a.val)
						if !ok {
							return nil, false
						}
						area.CTM = v
					}
				}
				if !areaTag.selfEnd {
					areaName := xml.Name{Space: areaTag.space, Local: string(areaTag.local)}
					for {
						sub, ok := s.nextChildOrEnd(areaTag.fullName)
						if !ok {
							if s.failed {
								return nil, false
							}
							break
						}
						if !ofdXMLChild(areaName, xml.Name{Space: sub.space, Local: string(sub.local)}) {
							if !s.skipElement(sub) {
								return nil, false
							}
							continue
						}
						switch string(sub.local) {
						case "Path":
							var po PathObject
							if !s.decodePathObject(sub, &po) {
								return nil, false
							}
							area.Path = append(area.Path, po)
						case "Text":
							var to TextObject
							if !s.decodeTextObject(sub, &to, false) {
								return nil, false
							}
							area.Text = append(area.Text, to)
						default:
							if !s.skipElement(sub) {
								return nil, false
							}
						}
					}
				}
				s.popNS(areaTag.nsMark)
				clip.Area = append(clip.Area, area)
			}
		}
		s.popNS(child.nsMark)
		clips.Clip = append(clips.Clip, clip)
	}
}

// decodeXMLAttrValue 解码XML属性值字节，按XML 1.0规范折叠空白字符并展开标准与数字字符实体
// 入参: raw 原始属性值字节
// 返回: string 解码后字符串, bool 是否合法
func decodeXMLAttrValue(raw []byte) (string, bool) {
	if len(raw) == 0 {
		return "", true
	}
	hasSpecial := false
	for _, b := range raw {
		if b == '&' || b == '\r' || b == '\n' || b == '\t' {
			hasSpecial = true
			break
		}
	}
	if !hasSpecial {
		return string(raw), true
	}
	var out strings.Builder
	out.Grow(len(raw))
	for i := 0; i < len(raw); {
		b := raw[i]
		if b == '\r' {
			out.WriteByte(' ')
			if i+1 < len(raw) && raw[i+1] == '\n' {
				i += 2
			} else {
				i++
			}
			continue
		}
		if b == '\n' || b == '\t' {
			out.WriteByte(' ')
			i++
			continue
		}
		if b == '&' {
			r, adv, ok := decodeXMLEntity(raw[i:])
			if !ok {
				return "", false
			}
			out.WriteRune(r)
			i += adv
			continue
		}
		out.WriteByte(b)
		i++
	}
	return out.String(), true
}

// decodeXMLTextChunk 解码XML文本区段，统一CRLF/CR为LF并展开实体引用
// 入参: raw 原始文本区段字节
// 返回: string 解码后文本, bool 是否合法
func decodeXMLTextChunk(raw []byte) (string, bool) {
	if len(raw) == 0 {
		return "", true
	}
	hasSpecial := false
	for _, b := range raw {
		if b == '&' || b == '\r' {
			hasSpecial = true
			break
		}
	}
	if !hasSpecial {
		return string(raw), true
	}
	var out strings.Builder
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
		if b == '&' {
			r, adv, ok := decodeXMLEntity(raw[i:])
			if !ok {
				return "", false
			}
			out.WriteRune(r)
			i += adv
			continue
		}
		out.WriteByte(b)
		i++
	}
	return out.String(), true
}

// normalizeXMLNewlines 将CDATA中的CRLF与单独CR统一规范化为LF
// 入参: raw 原始字节
// 返回: string 规范化文本
func normalizeXMLNewlines(raw []byte) string {
	var out strings.Builder
	out.Grow(len(raw))
	for i := 0; i < len(raw); {
		if raw[i] == '\r' {
			out.WriteByte('\n')
			if i+1 < len(raw) && raw[i+1] == '\n' {
				i += 2
			} else {
				i++
			}
			continue
		}
		out.WriteByte(raw[i])
		i++
	}
	return out.String()
}

// decodeXMLEntity 解析标准XML预定义实体及十进制、十六进制数字字符引用
// 入参: raw 以'&'开头的切片
// 返回: rune 解码字符, int 消耗字节数, bool 是否为受支持的合法实体
func decodeXMLEntity(raw []byte) (rune, int, bool) {
	semi := bytes.IndexByte(raw, ';')
	if semi < 2 || semi > 12 {
		return 0, 0, false
	}
	name := raw[1:semi]
	adv := semi + 1
	if name[0] == '#' {
		var code uint64
		var err error
		if len(name) >= 2 && (name[1] == 'x' || name[1] == 'X') {
			if len(name) < 3 {
				return 0, 0, false
			}
			code, err = strconv.ParseUint(string(name[2:]), 16, 32)
		} else {
			code, err = strconv.ParseUint(string(name[1:]), 10, 32)
		}
		if err != nil || code == 0 || code > utf8.MaxRune || (code >= 0xD800 && code <= 0xDFFF) {
			return 0, 0, false
		}
		return rune(code), adv, true
	}
	switch string(name) {
	case "lt":
		return '<', adv, true
	case "gt":
		return '>', adv, true
	case "amp":
		return '&', adv, true
	case "quot":
		return '"', adv, true
	case "apos":
		return '\'', adv, true
	default:
		return 0, 0, false
	}
}

// trimRightASCIIWhitespace 内联裁剪尾部ASCII空白字符，替代bytes.TrimRight热路径开销
// 入参: b 字节切片
// 返回: []byte 裁剪后的切片视图
func trimRightASCIIWhitespace(b []byte) []byte {
	for len(b) > 0 {
		switch b[len(b)-1] {
		case ' ', '\t', '\r', '\n':
			b = b[:len(b)-1]
		default:
			return b
		}
	}
	return b
}

// trimASCIIWhitespace 内联裁剪首尾ASCII空白字符
// 入参: b 字节切片
// 返回: []byte 裁剪后的切片视图
func trimASCIIWhitespace(b []byte) []byte {
	for len(b) > 0 {
		switch b[0] {
		case ' ', '\t', '\r', '\n':
			b = b[1:]
		default:
			return trimRightASCIIWhitespace(b)
		}
	}
	return b
}

// parseFastASCIIFloat 无分配解析常规十进制浮点字节，在15位有效数字内与strconv.ParseFloat逐位等价
// 入参: b 已裁剪首尾空白的字节切片
// 返回: float64 浮点值, bool 是否命中快速路径
func parseFastASCIIFloat(b []byte) (float64, bool) {
	n := len(b)
	if n == 0 {
		return 0, false
	}
	i := 0
	neg := false
	switch b[0] {
	case '-':
		neg = true
		i = 1
	case '+':
		i = 1
	}
	if i >= n {
		return 0, false
	}
	var mant uint64
	digits := 0
	sigDigits := 0
	fracDigits := 0
	seenDot := false
	for ; i < n; i++ {
		c := b[i]
		if c >= '0' && c <= '9' {
			d := uint64(c - '0')
			digits++
			if seenDot {
				fracDigits++
				if fracDigits >= len(fastPow10Table) {
					return 0, false
				}
			}
			if mant != 0 || d != 0 {
				sigDigits++
				if sigDigits > 15 {
					return 0, false
				}
				mant = mant*10 + d
			}
			continue
		}
		if c == '.' && !seenDot {
			seenDot = true
			continue
		}
		return 0, false
	}
	if digits == 0 {
		return 0, false
	}
	v := float64(mant)
	if fracDigits > 0 && mant != 0 {
		v /= fastPow10Table[fracDigits]
	}
	if neg {
		v = -v
	}
	return v, true
}

// parseFastASCIIInt 无分配解析常规十进制整数字节
// 入参: b 已裁剪首尾空白的字节切片
// 返回: int 整数值, bool 是否命中快速路径
func parseFastASCIIInt(b []byte) (int, bool) {
	n := len(b)
	if n == 0 || n > 18 {
		return 0, false
	}
	i := 0
	neg := false
	switch b[0] {
	case '-':
		neg = true
		i = 1
	case '+':
		i = 1
	}
	if i >= n {
		return 0, false
	}
	var v int64
	for ; i < n; i++ {
		c := b[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int64(c-'0')
	}
	if neg {
		v = -v
	}
	if strconv.IntSize == 32 && (v < -1<<31 || v > 1<<31-1) {
		return 0, false
	}
	return int(v), true
}

// parseFastXMLFloat 零分配解析常见XML浮点属性字节，含实体或超长科学计数法时回退标准库
// 入参: raw 属性值字节
// 返回: float64 浮点值, bool 是否解析成功
func parseFastXMLFloat(raw []byte) (float64, bool) {
	if bytes.IndexByte(raw, '&') >= 0 {
		s, ok := decodeXMLAttrValue(raw)
		if !ok {
			return 0, false
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		return v, err == nil
	}
	trimmed := trimASCIIWhitespace(raw)
	if len(trimmed) == 0 {
		return 0, false
	}
	if v, ok := parseFastASCIIFloat(trimmed); ok {
		return v, true
	}
	v, err := strconv.ParseFloat(string(trimmed), 64)
	return v, err == nil
}

// parseFastXMLInt 零分配解析XML整数属性字节
// 入参: raw 属性值字节
// 返回: int 整数值, bool 是否解析成功
func parseFastXMLInt(raw []byte) (int, bool) {
	if bytes.IndexByte(raw, '&') >= 0 {
		s, ok := decodeXMLAttrValue(raw)
		if !ok {
			return 0, false
		}
		v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 0)
		return int(v), err == nil
	}
	trimmed := trimASCIIWhitespace(raw)
	if len(trimmed) == 0 {
		return 0, false
	}
	if v, ok := parseFastASCIIInt(trimmed); ok {
		return v, true
	}
	v, err := strconv.ParseInt(string(trimmed), 10, 0)
	return int(v), err == nil
}

// parseFastXMLBool 零分配解析XML布尔属性字节
// 入参: raw 属性值字节
// 返回: bool 布尔值, bool 是否解析成功
func parseFastXMLBool(raw []byte) (bool, bool) {
	if bytes.IndexByte(raw, '&') >= 0 {
		s, ok := decodeXMLAttrValue(raw)
		if !ok {
			return false, false
		}
		v, err := strconv.ParseBool(strings.TrimSpace(s))
		return v, err == nil
	}
	trimmed := trimASCIIWhitespace(raw)
	if len(trimmed) == 4 && string(trimmed) == "true" {
		return true, true
	}
	if len(trimmed) == 5 && string(trimmed) == "false" {
		return false, true
	}
	v, err := strconv.ParseBool(string(trimmed))
	return v, err == nil
}

// countTextCodeRunes 零分配统计TextCode文本解码后的字符数，仅在含反斜杠转义时回退完整解码
// 入参: value 文本编码字符串
// 返回: int 字符数量
func countTextCodeRunes(value string) int {
	if strings.ContainsAny(value, "\r\n") {
		value = strings.TrimSpace(value)
	}
	if strings.IndexByte(value, '\\') >= 0 {
		return len(textCodeRunes(value))
	}
	return utf8.RuneCountInString(value)
}

// countASCIIFields 零分配统计以空白分隔的词段数量，遇非ASCII字节回退strings.Fields保证等价
// 入参: s 原始字符串
// 返回: int 词段数量
func countASCIIFields(s string) int {
	count := 0
	inField := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			return len(strings.Fields(s))
		}
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
			inField = false
		} else if !inField {
			inField = true
			count++
		}
	}
	return count
}

// decodePageAnnotFast 在标准UTF-8分页注释XML上执行零反射流式解码，遇非常规语法返回false以回退标准库
// 入参: ctx 取消Context, data 分页注释XML字节
// 返回: PageAnnot 分页注释模型, bool 是否完成快速解码, error 取消错误
func decodePageAnnotFast(ctx context.Context, data []byte) (PageAnnot, bool, error) {
	if err := ctx.Err(); err != nil {
		return PageAnnot{}, false, err
	}
	if len(data) < 11 {
		return PageAnnot{}, false, nil
	}
	pos := 0
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		pos = 3
	} else if data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0 {
		return PageAnnot{}, false, nil
	}
	s := fastXMLScannerPool.Get().(*fastXMLScanner)
	s.ctx = ctx
	s.data = data
	s.pos = pos
	s.ns = s.ns[:0]
	s.attrPool = s.attrPool[:0]
	s.arena = graphicObjectArena{}
	s.internLen = 0
	s.scratchCodes = s.scratchCodes[:0]
	s.scratchPending = s.scratchPending[:0]
	s.scratchCG = s.scratchCG[:0]
	s.scratchOffsets = s.scratchOffsets[:0]
	s.scratchLengths = s.scratchLengths[:0]
	s.steps = 0
	s.clipDepth = 0
	s.failed = false
	s.err = nil
	defer func() {
		s.ctx = nil
		s.data = nil
		s.arena = graphicObjectArena{}
		clear(s.ns[:cap(s.ns)])
		s.ns = s.ns[:0]
		clear(s.attrPool[:cap(s.attrPool)])
		s.attrPool = s.attrPool[:0]
		clear(s.intern[:s.internLen])
		s.internLen = 0
		clear(s.scratchCodes[:cap(s.scratchCodes)])
		s.scratchCodes = s.scratchCodes[:0]
		clear(s.scratchPending[:cap(s.scratchPending)])
		s.scratchPending = s.scratchPending[:0]
		clear(s.scratchCG[:cap(s.scratchCG)])
		s.scratchCG = s.scratchCG[:0]
		s.scratchOffsets = s.scratchOffsets[:0]
		s.scratchLengths = s.scratchLengths[:0]
		s.err = nil
		fastXMLScannerPool.Put(s)
	}()
	root, ok := s.nextStartTag()
	if !ok {
		return PageAnnot{}, false, s.err
	}
	if string(root.local) != "PageAnnot" {
		return PageAnnot{}, false, nil
	}
	pageAnnot := PageAnnot{XMLName: xml.Name{Space: root.space, Local: string(root.local)}}
	if !root.selfEnd {
		parentName := pageAnnot.XMLName
		for {
			child, childOK := s.nextChildOrEnd(root.fullName)
			if !childOK {
				if s.failed {
					return PageAnnot{}, false, s.err
				}
				break
			}
			if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "Annot" {
				if !s.skipElement(child) {
					return PageAnnot{}, false, s.err
				}
				continue
			}
			annot, aOK := s.decodeAnnotation(child)
			if !aOK {
				return PageAnnot{}, false, s.err
			}
			pageAnnot.Annot = append(pageAnnot.Annot, annot)
		}
		s.popNS(root.nsMark)
	}
	if !s.skipTrailingMisc() {
		return PageAnnot{}, false, s.err
	}
	return pageAnnot, true, nil
}

// decodeAnnotation 零反射解析单个Annot元素及其Remark、Parameters与Appearance子节点
// 入参: tag Annot起始标签
// 返回: Annotation 批注模型, bool 是否成功
func (s *fastXMLScanner) decodeAnnotation(tag fastXMLTag) (Annotation, bool) {
	var a Annotation
	for _, attr := range tag.attrs {
		switch string(attr.local) {
		case "ID":
			v, ok := s.decodeAttrIntern(attr.val)
			if !ok {
				return Annotation{}, false
			}
			a.ID = v
		case "Type":
			v, ok := s.decodeAttrIntern(attr.val)
			if !ok {
				return Annotation{}, false
			}
			a.Type = v
		case "Subtype":
			v, ok := s.decodeAttrIntern(attr.val)
			if !ok {
				return Annotation{}, false
			}
			a.Subtype = v
		case "Creator":
			v, ok := s.decodeAttrIntern(attr.val)
			if !ok {
				return Annotation{}, false
			}
			a.Creator = v
		case "LastModDate":
			v, ok := s.decodeAttrIntern(attr.val)
			if !ok {
				return Annotation{}, false
			}
			a.LastModDate = v
		case "Visible":
			v, ok := parseFastXMLBool(attr.val)
			if !ok {
				return Annotation{}, false
			}
			a.Visible = s.arena.allocBool(v)
		case "Print":
			v, ok := parseFastXMLBool(attr.val)
			if !ok {
				return Annotation{}, false
			}
			a.Print = s.arena.allocBool(v)
		case "NoZoom":
			v, ok := parseFastXMLBool(attr.val)
			if !ok {
				return Annotation{}, false
			}
			a.NoZoom = v
		case "NoRotate":
			v, ok := parseFastXMLBool(attr.val)
			if !ok {
				return Annotation{}, false
			}
			a.NoRotate = v
		case "ReadOnly":
			v, ok := parseFastXMLBool(attr.val)
			if !ok {
				return Annotation{}, false
			}
			a.ReadOnly = s.arena.allocBool(v)
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return a, true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return a, !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return Annotation{}, false
			}
			continue
		}
		switch string(child.local) {
		case "Remark":
			text, ok := s.readCharData(child)
			if !ok {
				return Annotation{}, false
			}
			a.Remark = text
		case "Parameters":
			params, ok := s.decodeAnnotationParameters(child)
			if !ok {
				return Annotation{}, false
			}
			a.Parameters = params
		case "Appearance":
			app, ok := s.decodeAppearance(child)
			if !ok {
				return Annotation{}, false
			}
			a.Appearance = app
		default:
			if !s.skipElement(child) {
				return Annotation{}, false
			}
		}
	}
}

// decodeAnnotationParameters 零反射解析Annotation的Parameters容器及其Parameter子节点
// 入参: tag Parameters起始标签
// 返回: *AnnotationParameters 参数集合, bool 是否成功
func (s *fastXMLScanner) decodeAnnotationParameters(tag fastXMLTag) (*AnnotationParameters, bool) {
	params := &AnnotationParameters{}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return params, true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return params, !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "Parameter" {
			if !s.skipElement(child) {
				return nil, false
			}
			continue
		}
		var name string
		for _, attr := range child.attrs {
			if string(attr.local) == "Name" {
				v, vOK := s.decodeAttrIntern(attr.val)
				if !vOK {
					return nil, false
				}
				name = v
			}
		}
		val, vOK := s.readCharData(child)
		if !vOK {
			return nil, false
		}
		params.Parameter = append(params.Parameter, AnnotationParameter{Name: name, Value: val})
	}
}

// decodeAppearance 零反射解析注释外观Appearance及其图元与PageBlock子节点
// 入参: tag Appearance起始标签
// 返回: *Appearance 注释外观, bool 是否成功
func (s *fastXMLScanner) decodeAppearance(tag fastXMLTag) (*Appearance, bool) {
	app := &Appearance{}
	for _, attr := range tag.attrs {
		if string(attr.local) == "Boundary" {
			v, ok := s.decodeAttrIntern(attr.val)
			if !ok {
				s.popNS(tag.nsMark)
				return nil, false
			}
			app.Boundary = v
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return app, true
	}
	if !s.decodeLayerChildren(tag, &app.Objects, &app.PageBlock, nil, false, true) {
		s.popNS(tag.nsMark)
		return nil, false
	}
	s.popNS(tag.nsMark)
	if len(app.Objects) > 0 {
		fillTypedObjects(app.Objects, &app.TextObject, &app.PathObject, &app.ImageObject, &app.CompositeObject)
	}
	return app, true
}
