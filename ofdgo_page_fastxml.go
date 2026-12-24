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

// maxStreamTemplateDepth 限制流式纯文本提取的模板递归嵌套深度上限
const maxStreamTemplateDepth = 16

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
	arena          *graphicObjectArena
	localArena     graphicObjectArena
	intern         [64]string
	internLens     [64]uint8
	internLen      int
	scratchCodes   []TextCode
	scratchPending []fastPendingTransform
	scratchCG      []CGTransform
	scratchOffsets []int
	scratchLengths []int
	textScratch    []byte
	chunkScratch   []byte
	orderBufs      [3]bytes.Buffer
	steps          int
	clipDepth      int
	patternDepth   int
	failed         bool
	err            error
}

// sharedStreamTemplateEntry 保存单飞模板纯文本流式提取结果
type sharedStreamTemplateEntry struct {
	done chan struct{}
	data []byte
	ok   bool
	err  error
}

// sharedStreamTemplateCache 在并行TXT提取的多个worker之间单飞共享只读模板页纯文本
type sharedStreamTemplateCache struct {
	mu    sync.Mutex
	items map[string]*sharedStreamTemplateEntry
}

// fastPendingTransform 记录与TextCode交错出现的CGTransform位置，语义与TextObject.UnmarshalXML一致
type fastPendingTransform struct {
	item       CGTransform
	afterCodes int
}

// streamPageTextConfig 保存零DOM流式纯文本提取的页面级上下文与延迟资源状态
type streamPageTextConfig struct {
	renderer       *Renderer
	pagePath       string
	pageResPaths   []string
	pageResBound   bool
	pageResUnbind  func()
	hasPhysicalBox bool
	templates      []Template
	orderBufs      *[3]bytes.Buffer
	orderStarts    [3]int
	orderEnds      [3]int
	startOutLen    int
	usedBuckets    bool
	lastOrder      int
	out            *bytes.Buffer
	tplCache       map[string][]byte
	sharedTplCache *sharedStreamTemplateCache
	seenComposites map[*CompositeGraphicUnit]bool
}

// decodePageContentFast 在标准UTF-8页面XML上执行零反射流式解码，遇到特殊编码或异常语法返回false以回退标准库
// 入参: ctx 取消Context, data 页面原始字节, textOnly 是否仅提取文字所需对象, fillTyped 是否同时填充Layer按类型切片
// 返回: PageContent 页面内容, bool 是否完成快速解码, error 取消错误
func decodePageContentFast(ctx context.Context, data []byte, textOnly, fillTyped bool) (PageContent, bool, error) {
	return decodePageContentFastWithArena(ctx, data, textOnly, fillTyped, nil)
}

// decodePageContentFastPooled 使用池化pageContentArena执行只读零反射页面解码，返回释放回调供消费后立即归还池
// 入参: ctx 取消Context, data 页面原始字节, textOnly 是否仅提取文字所需对象
// 返回: PageContent 页面内容, func() 池化分配器释放回调, bool 是否完成快速解码, error 取消错误
func decodePageContentFastPooled(ctx context.Context, data []byte, textOnly bool) (PageContent, func(), bool, error) {
	pa := acquirePageContentArena()
	content, ok, err := decodePageContentFastWithArena(ctx, data, textOnly, false, &pa.arena)
	if !ok || err != nil {
		pa.Release()
		return PageContent{}, nopZipRelease, ok, err
	}
	return content, pa.release, true, nil
}

// decodePageContentFastWithArena 使用指定图元分配器执行零反射页面解码，arena为nil时使用独立分配
// 入参: ctx 取消Context, data 页面原始字节, textOnly 是否仅提取文字所需对象, fillTyped 是否填充按类型切片, arena 可选池化图元分配器
// 返回: PageContent 页面内容, bool 是否完成快速解码, error 取消错误
func decodePageContentFastWithArena(ctx context.Context, data []byte, textOnly, fillTyped bool, arena *graphicObjectArena) (PageContent, bool, error) {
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
	if arena != nil {
		s.arena = arena
	} else {
		s.localArena = graphicObjectArena{}
		s.arena = &s.localArena
	}
	s.internLen = 0
	s.scratchCodes = s.scratchCodes[:0]
	s.scratchPending = s.scratchPending[:0]
	s.scratchCG = s.scratchCG[:0]
	s.scratchOffsets = s.scratchOffsets[:0]
	s.scratchLengths = s.scratchLengths[:0]
	s.steps = 0
	s.clipDepth = 0
	s.patternDepth = 0
	s.failed = false
	s.err = nil
	defer func() {
		s.ctx = nil
		s.data = nil
		s.arena = nil
		s.localArena = graphicObjectArena{}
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
		if cap(s.textScratch) > 64<<10 {
			s.textScratch = nil
		} else {
			s.textScratch = s.textScratch[:0]
		}
		if cap(s.chunkScratch) > 64<<10 {
			s.chunkScratch = nil
		} else {
			s.chunkScratch = s.chunkScratch[:0]
		}
		s.clipDepth = 0
		s.patternDepth = 0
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

// allocArenaString 在当前图元分配器不可变分块字符串Arena上切出只读字符串，无分配器时回退普通拷贝
// 入参: raw 原始UTF-8字节切片
// 返回: string 只读字符串
func (s *fastXMLScanner) allocArenaString(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	if s.arena != nil {
		return s.arena.allocString(raw)
	}
	return string(raw)
}

// decodeAttr 解码XML属性值字节并优先在页面不可变字符串Arena上分配，保留\t与\n以与Go encoding/xml等价
// 入参: raw 原始属性值字节
// 返回: string 解码后字符串, bool 是否合法
func (s *fastXMLScanner) decodeAttr(raw []byte) (string, bool) {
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
		return s.allocArenaString(raw), true
	}
	buf := s.chunkScratch[:0]
	for i := 0; i < len(raw); {
		b := raw[i]
		if b == '\r' {
			buf = append(buf, '\n')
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
				s.chunkScratch = buf[:0]
				return "", false
			}
			buf = utf8.AppendRune(buf, r)
			i += adv
			continue
		}
		buf = append(buf, b)
		i++
	}
	v := s.allocArenaString(buf)
	s.chunkScratch = buf[:0]
	return v, true
}

// decodeTextChunk 解码XML字符数据区段并优先在页面不可变字符串Arena上分配，统一CRLF/CR为LF并校验非法序列
// 入参: raw 原始文本区段字节
// 返回: string 解码后文本, bool 是否合法
func (s *fastXMLScanner) decodeTextChunk(raw []byte) (string, bool) {
	if len(raw) == 0 {
		return "", true
	}
	hasSpecial := false
	for i, b := range raw {
		if b == '&' || b == '\r' {
			hasSpecial = true
		} else if b == ']' && i+2 < len(raw) && raw[i+1] == ']' && raw[i+2] == '>' {
			return "", false
		} else if b < 0x20 && b != '\t' && b != '\n' {
			return "", false
		}
	}
	if !hasSpecial {
		return s.allocArenaString(raw), true
	}
	buf, ok := appendDecodedXMLTextBytes(s.chunkScratch[:0], raw)
	if !ok {
		return "", false
	}
	v := s.allocArenaString(buf)
	s.chunkScratch = buf[:0]
	return v, true
}

// decodeAttrIntern 解码XML短属性值并在当前页面64槽驻留表与不可变字符串Arena上零堆分配复用高频属性
// 入参: raw 原始属性值字节
// 返回: string 解码后字符串, bool 是否合法
func (s *fastXMLScanner) decodeAttrIntern(raw []byte) (string, bool) {
	n := len(raw)
	if n == 0 {
		return "", true
	}
	if n <= 48 {
		hasSpecial := false
		for _, b := range raw {
			if b == '&' || b == '\r' {
				hasSpecial = true
				break
			}
		}
		if !hasSpecial {
			un := uint8(n)
			for i := 0; i < s.internLen; i++ {
				if s.internLens[i] == un && s.intern[i] == string(raw) {
					return s.intern[i], true
				}
			}
			v := s.allocArenaString(raw)
			if s.internLen < len(s.intern) {
				s.intern[s.internLen] = v
				s.internLens[s.internLen] = un
				s.internLen++
			}
			return v, true
		}
	}
	return s.decodeAttr(raw)
}

// validFastXMLControlBytes 校验字节切片不含XML 1.0非法控制字符
// 入参: raw 原始字节切片
// 返回: bool 是否不含非法控制字节
func validFastXMLControlBytes(raw []byte) bool {
	for _, b := range raw {
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
			return false
		}
	}
	return true
}

// validFastXMLAttrEntities 校验属性值中的全部实体引用均合法
// 入参: raw 属性值原始字节切片
// 返回: bool 是否全部实体合法
func validFastXMLAttrEntities(raw []byte) bool {
	for i := 0; i < len(raw); {
		rel := bytes.IndexByte(raw[i:], '&')
		if rel < 0 {
			return true
		}
		i += rel
		_, adv, ok := decodeXMLEntity(raw[i:])
		if !ok {
			return false
		}
		i += adv
	}
	return true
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
	if idx < 0 || bytes.Contains(s.data[s.pos:s.pos+idx], []byte("--")) || !validFastXMLControlBytes(s.data[s.pos:s.pos+idx]) {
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
	if !validFastXMLControlBytes(body) {
		s.failed = true
		return false
	}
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
		if lt > 0 && !validFastXMLCharData(d[s.pos:s.pos+lt]) {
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
				if idx < 0 || !validFastXMLControlBytes(d[s.pos+9:s.pos+9+idx]) {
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

// skipStartTagStrict 从'<'处严格校验并跳过起始标签头，可选拒绝带前缀属性并校验空白分隔、实体与闭合
// 入参: startPos '<'字节偏移, rejectPrefixed 是否遇带前缀属性时交由外层回退解析
// 返回: []byte 完整标签名, int 标签后偏移, bool 是否自闭合, bool 是否需交外层完整解析, bool 词法是否合法
func (s *fastXMLScanner) skipStartTagStrict(startPos int, rejectPrefixed bool) ([]byte, int, bool, bool, bool) {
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
		if c == '<' || c == '"' || c == '\'' || c == '=' || c < 0x20 {
			return nil, 0, false, false, false
		}
		if c == ':' {
			if colon >= 0 {
				return nil, 0, false, false, false
			}
			colon = p
		}
		p++
	}
	if p == nameStart || p >= n {
		return nil, 0, false, false, false
	}
	fullName := d[nameStart:p]
	var prefix []byte
	if colon >= 0 {
		prefix = d[nameStart:colon]
		if len(prefix) == 0 || p-colon-1 == 0 {
			return nil, 0, false, false, false
		}
	}
	nsMark := len(s.ns)
	type prefixedItem struct {
		prefix []byte
		local  []byte
	}
	var seenLocal [32][]byte
	seenLocalLen := 0
	var prefixed [8]prefixedItem
	prefixedLen := 0
	selfEnd := false
	closed := false
	for {
		wsStart := p
		for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
			p++
		}
		if p >= n {
			s.popNS(nsMark)
			return nil, 0, false, false, false
		}
		if d[p] == '>' {
			p++
			closed = true
			break
		}
		if d[p] == '/' {
			if p+1 >= n || d[p+1] != '>' {
				s.popNS(nsMark)
				return nil, 0, false, false, false
			}
			selfEnd = true
			p += 2
			closed = true
			break
		}
		if p == wsStart {
			s.popNS(nsMark)
			return nil, 0, false, false, false
		}
		aStart := p
		aColon := -1
		for p < n {
			c := d[p]
			if c == '=' || c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
				break
			}
			if c == '<' || c == '"' || c == '\'' || c < 0x20 {
				s.popNS(nsMark)
				return nil, 0, false, false, false
			}
			if c == ':' {
				if aColon >= 0 {
					s.popNS(nsMark)
					return nil, 0, false, false, false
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
			s.popNS(nsMark)
			return nil, 0, false, false, false
		}
		p++
		for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
			p++
		}
		if p >= n || (d[p] != '"' && d[p] != '\'') {
			s.popNS(nsMark)
			return nil, 0, false, false, false
		}
		quote := d[p]
		p++
		vStart := p
		vRel := bytes.IndexByte(d[p:], quote)
		if vRel < 0 {
			s.popNS(nsMark)
			return nil, 0, false, false, false
		}
		val := d[vStart : vStart+vRel]
		p = vStart + vRel + 1
		hasAmp := false
		for _, b := range val {
			if b == '<' || b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
				s.popNS(nsMark)
				return nil, 0, false, false, false
			}
			if b == '&' {
				hasAmp = true
			}
		}
		if hasAmp && !validFastXMLAttrEntities(val) {
			s.popNS(nsMark)
			return nil, 0, false, false, false
		}
		if aColon >= 0 {
			if rejectPrefixed {
				s.popNS(nsMark)
				return nil, 0, false, true, true
			}
			aPrefix := d[aStart:aColon]
			aLocal := d[aColon+1 : aEnd]
			if len(aPrefix) == 0 || len(aLocal) == 0 {
				s.popNS(nsMark)
				return nil, 0, false, false, false
			}
			if len(aPrefix) == 5 && string(aPrefix) == "xmlns" {
				if string(aLocal) == "xmlns" {
					s.popNS(nsMark)
					return nil, 0, false, false, false
				}
				uri, ok := decodeXMLAttrValue(val)
				if !ok || (string(aLocal) == "xml" && uri != XMLNamespace) {
					s.popNS(nsMark)
					return nil, 0, false, false, false
				}
				s.ns = append(s.ns, fastXMLNSBinding{prefix: string(aLocal), uri: uri})
				continue
			}
			if prefixedLen >= len(prefixed) {
				s.popNS(nsMark)
				return nil, 0, false, false, false
			}
			prefixed[prefixedLen] = prefixedItem{prefix: aPrefix, local: aLocal}
			prefixedLen++
			continue
		}
		aLocal := d[aStart:aEnd]
		if len(aLocal) == 5 && string(aLocal) == "xmlns" {
			if rejectPrefixed {
				s.popNS(nsMark)
				return nil, 0, false, true, true
			}
			uri, ok := decodeXMLAttrValue(val)
			if !ok {
				s.popNS(nsMark)
				return nil, 0, false, false, false
			}
			s.ns = append(s.ns, fastXMLNSBinding{prefix: "", uri: uri})
			continue
		}
		if seenLocalLen >= len(seenLocal) {
			s.popNS(nsMark)
			return nil, 0, false, false, false
		}
		for i := 0; i < seenLocalLen; i++ {
			if bytes.Equal(seenLocal[i], aLocal) {
				s.popNS(nsMark)
				return nil, 0, false, false, false
			}
		}
		seenLocal[seenLocalLen] = aLocal
		seenLocalLen++
	}
	if !closed {
		s.popNS(nsMark)
		return nil, 0, false, false, false
	}
	for i := nsMark + 1; i < len(s.ns); i++ {
		for j := nsMark; j < i; j++ {
			if s.ns[i].prefix == s.ns[j].prefix {
				s.popNS(nsMark)
				return nil, 0, false, false, false
			}
		}
	}
	if len(prefix) > 0 && s.lookupNS(prefix) == "" {
		s.popNS(nsMark)
		return nil, 0, false, false, false
	}
	if prefixedLen > 0 {
		var resolvedURI [8]string
		for i := 0; i < prefixedLen; i++ {
			uri := s.lookupNS(prefixed[i].prefix)
			if uri == "" {
				s.popNS(nsMark)
				return nil, 0, false, false, false
			}
			resolvedURI[i] = uri
			for j := 0; j < i; j++ {
				if resolvedURI[j] == uri && bytes.Equal(prefixed[j].local, prefixed[i].local) {
					s.popNS(nsMark)
					return nil, 0, false, false, false
				}
			}
		}
	}
	if selfEnd {
		s.popNS(nsMark)
	}
	return fullName, p, selfEnd, false, true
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
	if colon >= 0 && s.lookupNS(d[nameStart:colon]) == "" {
		return false, true
	}
	nsMark := len(s.ns)
	fullName, endPos, selfEnd, fallback, ok := s.skipStartTagStrict(s.pos, true)
	if fallback {
		s.popNS(nsMark)
		return false, true
	}
	if !ok {
		s.popNS(nsMark)
		s.failed = true
		return true, false
	}
	s.pos = endPos
	if selfEnd {
		return true, true
	}
	return true, s.skipElement(fastXMLTag{fullName: fullName, nsMark: nsMark})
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
		if c == '<' || c == '"' || c == '\'' || c == '=' || c < 0x20 {
			s.failed = true
			return fastXMLTag{}, false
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
	type prefixedAttr struct {
		prefix []byte
		local  []byte
	}
	var prefixedBuf [8]prefixedAttr
	prefixedLen := 0
	selfEnd := false
	for {
		wsStart := p
		for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
			p++
		}
		if p >= n {
			s.popNS(nsMark)
			s.failed = true
			return fastXMLTag{}, false
		}
		if d[p] == '>' {
			p++
			break
		}
		if d[p] == '/' {
			if p+1 >= n || d[p+1] != '>' {
				s.popNS(nsMark)
				s.failed = true
				return fastXMLTag{}, false
			}
			selfEnd = true
			p += 2
			break
		}
		if p == wsStart {
			s.popNS(nsMark)
			s.failed = true
			return fastXMLTag{}, false
		}
		aStart := p
		aColon := -1
		for p < n {
			c := d[p]
			if c == '=' || c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
				break
			}
			if c == '<' || c == '"' || c == '\'' || c < 0x20 {
				s.popNS(nsMark)
				s.failed = true
				return fastXMLTag{}, false
			}
			if c == ':' {
				if aColon >= 0 {
					s.popNS(nsMark)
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
			s.popNS(nsMark)
			s.failed = true
			return fastXMLTag{}, false
		}
		p++
		for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
			p++
		}
		if p >= n || (d[p] != '"' && d[p] != '\'') {
			s.popNS(nsMark)
			s.failed = true
			return fastXMLTag{}, false
		}
		quote := d[p]
		p++
		vStart := p
		vRel := bytes.IndexByte(d[p:], quote)
		if vRel < 0 {
			s.popNS(nsMark)
			s.failed = true
			return fastXMLTag{}, false
		}
		val := d[vStart : vStart+vRel]
		p = vStart + vRel + 1
		hasAmp := false
		for _, b := range val {
			if b == '<' || b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
				s.popNS(nsMark)
				s.failed = true
				return fastXMLTag{}, false
			}
			if b == '&' {
				hasAmp = true
			}
		}
		if hasAmp && !validFastXMLAttrEntities(val) {
			s.popNS(nsMark)
			s.failed = true
			return fastXMLTag{}, false
		}
		if aColon >= 0 {
			aPrefix := d[aStart:aColon]
			aLocal := d[aColon+1 : aEnd]
			if len(aPrefix) == 0 || len(aLocal) == 0 {
				s.popNS(nsMark)
				s.failed = true
				return fastXMLTag{}, false
			}
			if len(aPrefix) == 5 && string(aPrefix) == "xmlns" {
				if string(aLocal) == "xmlns" {
					s.popNS(nsMark)
					s.failed = true
					return fastXMLTag{}, false
				}
				uri, ok := s.decodeAttrIntern(val)
				if !ok || (string(aLocal) == "xml" && uri != XMLNamespace) {
					s.popNS(nsMark)
					s.failed = true
					return fastXMLTag{}, false
				}
				s.ns = append(s.ns, fastXMLNSBinding{prefix: string(aLocal), uri: uri})
				continue
			}
			if hasAmp || prefixedLen >= len(prefixedBuf) {
				s.popNS(nsMark)
				s.failed = true
				return fastXMLTag{}, false
			}
			prefixedBuf[prefixedLen] = prefixedAttr{prefix: aPrefix, local: aLocal}
			prefixedLen++
			continue
		}
		aLocal := d[aStart:aEnd]
		if len(aLocal) == 5 && string(aLocal) == "xmlns" {
			uri, ok := s.decodeAttrIntern(val)
			if !ok {
				s.popNS(nsMark)
				s.failed = true
				return fastXMLTag{}, false
			}
			s.ns = append(s.ns, fastXMLNSBinding{prefix: "", uri: uri})
			continue
		}
		s.attrPool = append(s.attrPool, fastXMLAttr{local: aLocal, val: val})
	}
	for i := nsMark + 1; i < len(s.ns); i++ {
		for j := nsMark; j < i; j++ {
			if s.ns[i].prefix == s.ns[j].prefix {
				s.popNS(nsMark)
				s.failed = true
				return fastXMLTag{}, false
			}
		}
	}
	if hasDuplicateFastAttrs(s.attrPool) {
		s.popNS(nsMark)
		s.failed = true
		return fastXMLTag{}, false
	}
	if prefixedLen > 0 {
		var resolvedURI [8]string
		for i := 0; i < prefixedLen; i++ {
			uri := s.lookupNS(prefixedBuf[i].prefix)
			if uri == "" {
				s.popNS(nsMark)
				s.failed = true
				return fastXMLTag{}, false
			}
			resolvedURI[i] = uri
			for j := 0; j < i; j++ {
				if resolvedURI[j] == uri && bytes.Equal(prefixedBuf[j].local, prefixedBuf[i].local) {
					s.popNS(nsMark)
					s.failed = true
					return fastXMLTag{}, false
				}
			}
		}
	}
	s.pos = p
	space := s.lookupNS(prefix)
	if len(prefix) > 0 && space == "" {
		s.popNS(nsMark)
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

// skipElement 字节级跳过当前起始标签对应的整棵子树并严格校验嵌套起止标签配对与XML良构性
// 入参: tag 当前元素起始标签
// 返回: bool 是否正常跳完
func (s *fastXMLScanner) skipElement(tag fastXMLTag) bool {
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return true
	}
	type skipFrame struct {
		name   []byte
		nsMark int
	}
	var stackBuf [32]skipFrame
	stack := stackBuf[:0]
	stack = append(stack, skipFrame{name: tag.fullName, nsMark: tag.nsMark})
	d := s.data
	n := len(d)
	for len(stack) > 0 && s.pos < n {
		s.steps++
		if s.steps&255 == 0 && s.ctx.Err() != nil {
			s.popNS(tag.nsMark)
			s.failed = true
			return false
		}
		lt := bytes.IndexByte(d[s.pos:], '<')
		if lt < 0 {
			s.popNS(tag.nsMark)
			s.failed = true
			return false
		}
		if lt > 0 && !validFastXMLCharData(d[s.pos:s.pos+lt]) {
			s.popNS(tag.nsMark)
			s.failed = true
			return false
		}
		s.pos += lt
		if s.pos+1 >= n {
			s.popNS(tag.nsMark)
			s.failed = true
			return false
		}
		c := d[s.pos+1]
		if c == '/' {
			gt := bytes.IndexByte(d[s.pos+2:], '>')
			if gt < 0 {
				s.popNS(tag.nsMark)
				s.failed = true
				return false
			}
			endName := trimRightASCIIWhitespace(d[s.pos+2 : s.pos+2+gt])
			top := stack[len(stack)-1]
			if !bytes.Equal(endName, top.name) {
				s.popNS(tag.nsMark)
				s.failed = true
				return false
			}
			stack = stack[:len(stack)-1]
			s.popNS(top.nsMark)
			s.pos += 2 + gt + 1
			continue
		}
		if c == '!' {
			if s.pos+4 <= n && d[s.pos+2] == '-' && d[s.pos+3] == '-' {
				s.pos += 4
				if !s.skipComment() {
					s.popNS(tag.nsMark)
					return false
				}
				continue
			}
			if s.pos+9 <= n && bytes.Equal(d[s.pos:s.pos+9], []byte("<![CDATA[")) {
				idx := bytes.Index(d[s.pos+9:], []byte("]]>"))
				if idx < 0 || !validFastXMLControlBytes(d[s.pos+9:s.pos+9+idx]) {
					s.popNS(tag.nsMark)
					s.failed = true
					return false
				}
				s.pos += 9 + idx + 3
				continue
			}
			s.popNS(tag.nsMark)
			s.failed = true
			return false
		}
		if c == '?' {
			s.pos += 2
			if !s.skipPI() {
				s.popNS(tag.nsMark)
				return false
			}
			continue
		}
		if len(stack) >= 256 {
			s.popNS(tag.nsMark)
			s.failed = true
			return false
		}
		childNSMark := len(s.ns)
		childName, endPos, selfEnd, _, ok := s.skipStartTagStrict(s.pos, false)
		if !ok {
			s.popNS(tag.nsMark)
			s.failed = true
			return false
		}
		s.pos = endPos
		if !selfEnd {
			stack = append(stack, skipFrame{name: childName, nsMark: childNSMark})
		}
	}
	if len(stack) != 0 {
		s.popNS(tag.nsMark)
		s.failed = true
		return false
	}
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
				return s.decodeTextChunk(d[start:endPos])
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
				if !validFastXMLControlBytes(cdata) {
					s.failed = true
					return "", false
				}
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
					v, ok := s.decodeAttrIntern(a.val)
					if !ok {
						return false
					}
					tpl.TemplateID = v
				case "ZOrder":
					v, ok := s.decodeAttrIntern(a.val)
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
	content.Layer = s.arena.allocLayers()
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
			v, ok := s.decodeAttr(a.val)
			if !ok {
				return false
			}
			layer.ID = v
		case "Type":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			layer.Type = v
		case "DrawParam":
			v, ok := s.decodeAttrIntern(a.val)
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
	layer.Objects = s.arena.allocObjects(est)
	var blocks *[]PageBlock
	if fillTyped {
		blocks = &layer.PageBlock
	}
	if !s.decodeLayerChildren(parent, &layer.Objects, blocks, nil, textOnly, fillTyped) {
		return false
	}
	layer.Objects = s.arena.commitObjects(layer.Objects)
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
					v, ok := s.decodeAttrIntern(a.val)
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
			v, ok := s.decodeAttr(a.val)
			if !ok {
				return false
			}
			value.ID = v
		case "Name":
			v, ok := s.decodeAttr(a.val)
			if !ok {
				return false
			}
			value.Name = v
		case "Boundary":
			v, ok := s.decodeAttr(a.val)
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
			v, ok := s.decodeAttrIntern(a.val)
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
					v, ok := s.decodeAttrIntern(a.val)
					if !ok {
						return false
					}
					code.X = v
				case "Y":
					v, ok := s.decodeAttrIntern(a.val)
					if !ok {
						return false
					}
					code.Y = v
				case "DeltaX":
					v, ok := s.decodeAttr(a.val)
					if !ok {
						return false
					}
					code.DeltaX = v
				case "DeltaY":
					v, ok := s.decodeAttr(a.val)
					if !ok {
						return false
					}
					code.DeltaY = v
				case "Index":
					v, ok := s.decodeAttr(a.val)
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
			v, ok := s.decodeAttr(a.val)
			if !ok {
				return false
			}
			p.ID = v
		case "Name":
			v, ok := s.decodeAttr(a.val)
			if !ok {
				return false
			}
			p.Name = v
		case "Boundary":
			v, ok := s.decodeAttr(a.val)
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
			v, ok := s.decodeAttrIntern(a.val)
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
			v, ok := s.decodeAttr(a.val)
			if !ok {
				return false
			}
			img.ID = v
		case "Name":
			v, ok := s.decodeAttr(a.val)
			if !ok {
				return false
			}
			img.Name = v
		case "Boundary":
			v, ok := s.decodeAttr(a.val)
			if !ok {
				return false
			}
			img.Boundary = v
		case "DrawParam":
			v, ok := s.decodeAttrIntern(a.val)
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
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			img.Cap = v
		case "Join":
			v, ok := s.decodeAttrIntern(a.val)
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
			v, ok := s.decodeAttrIntern(a.val)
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
			v, ok := s.decodeAttr(a.val)
			if !ok {
				return false
			}
			img.Substitution = v
		case "ImageMask":
			v, ok := s.decodeAttr(a.val)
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
			border, ok := s.decodeImageBorder(child)
			if !ok {
				return false
			}
			img.Border = border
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
			v, ok := s.decodeAttr(a.val)
			if !ok {
				return false
			}
			c.ID = v
		case "Name":
			v, ok := s.decodeAttr(a.val)
			if !ok {
				return false
			}
			c.Name = v
		case "ResourceID":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			c.ResourceID = v
		case "Boundary":
			v, ok := s.decodeAttr(a.val)
			if !ok {
				return false
			}
			c.Boundary = v
		case "CTM":
			v, ok := s.decodeAttrIntern(a.val)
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
			v, ok := s.decodeAttrIntern(a.val)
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
			pat, ok := s.decodePattern(child)
			if !ok {
				return nil, false
			}
			fc.Pattern = pat
		case "GouraudShd":
			shd, ok := s.decodeGouraudShd(child)
			if !ok {
				return nil, false
			}
			fc.GouraudShd = shd
		case "LaGouraudShd":
			shd, ok := s.decodeLaGouraudShd(child)
			if !ok {
				return nil, false
			}
			fc.LaGouraudShd = shd
		case "LaGourandShd":
			shd, ok := s.decodeLaGouraudShd(child)
			if !ok {
				return nil, false
			}
			schemaMesh = shd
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

// decodeImageBorder 零反射解析图像边框属性与边框颜色，保留缺省线宽与显式零值的区别
// 入参: tag Border起始标签
// 返回: *ImageBorder 图像边框, bool 是否成功
func (s *fastXMLScanner) decodeImageBorder(tag fastXMLTag) (*ImageBorder, bool) {
	border := &ImageBorder{}
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "LineWidth":
			v, ok := parseFastXMLFloat(a.val)
			if !ok {
				return nil, false
			}
			border.LineWidth = s.arena.allocFloat64(v)
		case "HorizonalCornerRadius":
			v, ok := parseFastXMLFloat(a.val)
			if !ok {
				return nil, false
			}
			border.HorizonalCornerRadius = v
		case "VerticalCornerRadius":
			v, ok := parseFastXMLFloat(a.val)
			if !ok {
				return nil, false
			}
			border.VerticalCornerRadius = v
		case "DashOffset":
			v, ok := parseFastXMLFloat(a.val)
			if !ok {
				return nil, false
			}
			border.DashOffset = v
		case "DashPattern":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return nil, false
			}
			border.DashPattern = v
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return border, true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return border, !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "BorderColor" {
			if !s.skipElement(child) {
				return nil, false
			}
			continue
		}
		fc, ok := s.decodeFillColor(child)
		if !ok {
			return nil, false
		}
		border.BorderColor = (*StrokeColor)(fc)
	}
}

// decodePattern 零反射解析底纹参数与CellContent单元内容，带最大嵌套深度保护防自嵌套栈溢出
// 入参: tag Pattern起始标签
// 返回: *Pattern 底纹对象, bool 是否成功
func (s *fastXMLScanner) decodePattern(tag fastXMLTag) (*Pattern, bool) {
	if s.patternDepth >= maxPatternDepth {
		s.err = fmt.Errorf("pattern nesting depth exceeds limit %d", maxPatternDepth)
		s.failed = true
		return nil, false
	}
	s.patternDepth++
	defer func() {
		s.patternDepth--
	}()
	p := &Pattern{}
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "ReflectMethod":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return nil, false
			}
			p.ReflectMethod = v
		case "RelativeTo":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return nil, false
			}
			p.RelativeTo = v
		case "CTM":
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return nil, false
			}
			p.CTM = v
		case "Width":
			if len(trimASCIIWhitespace(a.val)) != 0 {
				v, ok := parseFastXMLFloat(a.val)
				if !ok {
					return nil, false
				}
				p.Width = v
			}
		case "Height":
			if len(trimASCIIWhitespace(a.val)) != 0 {
				v, ok := parseFastXMLFloat(a.val)
				if !ok {
					return nil, false
				}
				p.Height = v
			}
		case "XStep":
			if len(trimASCIIWhitespace(a.val)) != 0 {
				v, ok := parseFastXMLFloat(a.val)
				if !ok {
					return nil, false
				}
				p.XStep = v
			}
		case "YStep":
			if len(trimASCIIWhitespace(a.val)) != 0 {
				v, ok := parseFastXMLFloat(a.val)
				if !ok {
					return nil, false
				}
				p.YStep = v
			}
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return p, true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return p, !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "CellContent" {
			if !s.skipElement(child) {
				return nil, false
			}
			continue
		}
		if !s.decodePatternContent(child, &p.CellContent) {
			return nil, false
		}
	}
}

// decodePatternContent 零反射解析底纹单元CellContent并保持对象绘制顺序与按类型切片等价
// 入参: tag CellContent起始标签, pc 输出单元内容指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodePatternContent(tag fastXMLTag, pc *PatternContent) bool {
	*pc = PatternContent{}
	for _, a := range tag.attrs {
		if string(a.local) == "Thumbnail" {
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return false
			}
			pc.Thumbnail = v
			break
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return true
	}
	if !s.decodeLayerChildren(tag, &pc.Objects, &pc.PageBlock, nil, false, true) {
		return false
	}
	s.popNS(tag.nsMark)
	if len(pc.Objects) > 0 {
		fillTypedObjects(pc.Objects, &pc.TextObject, &pc.PathObject, &pc.ImageObject, &pc.CompositeObject)
	}
	return true
}

// decodeGouraudShd 零反射解析高洛德渐变参数、控制点列表与背景色
// 入参: tag GouraudShd起始标签
// 返回: *GouraudShd 高洛德渐变, bool 是否成功
func (s *fastXMLScanner) decodeGouraudShd(tag fastXMLTag) (*GouraudShd, bool) {
	shd := &GouraudShd{}
	for _, a := range tag.attrs {
		if string(a.local) == "Extend" && len(trimASCIIWhitespace(a.val)) != 0 {
			v, ok := parseFastXMLInt(a.val)
			if !ok {
				return nil, false
			}
			shd.Extend = v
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
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return nil, false
			}
			continue
		}
		switch string(child.local) {
		case "Point":
			pt, ok := s.decodeShdPoint(child)
			if !ok {
				return nil, false
			}
			shd.Point = append(shd.Point, pt)
		case "BackColor":
			c, ok := s.decodeShdColor(child)
			if !ok {
				return nil, false
			}
			shd.BackColor = &c
		default:
			if !s.skipElement(child) {
				return nil, false
			}
		}
	}
}

// decodeLaGouraudShd 零反射解析格构高洛德渐变参数、控制点列表与背景色
// 入参: tag LaGouraudShd或LaGourandShd起始标签
// 返回: *LaGouraudShd 格构高洛德渐变, bool 是否成功
func (s *fastXMLScanner) decodeLaGouraudShd(tag fastXMLTag) (*LaGouraudShd, bool) {
	shd := &LaGouraudShd{}
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "Extend":
			if len(trimASCIIWhitespace(a.val)) != 0 {
				v, ok := parseFastXMLInt(a.val)
				if !ok {
					return nil, false
				}
				shd.Extend = v
			}
		case "VerticesPerRow":
			if len(trimASCIIWhitespace(a.val)) != 0 {
				v, ok := parseFastXMLInt(a.val)
				if !ok {
					return nil, false
				}
				shd.VerticesPerRow = v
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
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return nil, false
			}
			continue
		}
		switch string(child.local) {
		case "Point":
			pt, ok := s.decodeShdPoint(child)
			if !ok {
				return nil, false
			}
			shd.Point = append(shd.Point, pt)
		case "BackColor":
			c, ok := s.decodeShdColor(child)
			if !ok {
				return nil, false
			}
			shd.BackColor = &c
		default:
			if !s.skipElement(child) {
				return nil, false
			}
		}
	}
}

// decodeShdPoint 零反射解析网格渐变控制点坐标、连接标志与颜色
// 入参: tag Point起始标签
// 返回: ShdPoint 控制点, bool 是否成功
func (s *fastXMLScanner) decodeShdPoint(tag fastXMLTag) (ShdPoint, bool) {
	var pt ShdPoint
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "X":
			if len(trimASCIIWhitespace(a.val)) != 0 {
				v, ok := parseFastXMLFloat(a.val)
				if !ok {
					return ShdPoint{}, false
				}
				pt.X = v
			}
		case "Y":
			if len(trimASCIIWhitespace(a.val)) != 0 {
				v, ok := parseFastXMLFloat(a.val)
				if !ok {
					return ShdPoint{}, false
				}
				pt.Y = v
			}
		case "EdgeFlag":
			if len(trimASCIIWhitespace(a.val)) != 0 {
				v, ok := parseFastXMLInt(a.val)
				if !ok {
					return ShdPoint{}, false
				}
				pt.EdgeFlag = v
			}
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return pt, true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return pt, !s.failed
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "Color" {
			if !s.skipElement(child) {
				return ShdPoint{}, false
			}
			continue
		}
		color, ok := s.decodeShdColor(child)
		if !ok {
			return ShdPoint{}, false
		}
		pt.Color = color
	}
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
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return nil, false
			}
			shd.StartPoint = v
		case "EndPoint":
			v, ok := s.decodeAttrIntern(a.val)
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
			v, ok := s.decodeAttrIntern(a.val)
			if !ok {
				return nil, false
			}
			shd.StartPoint = v
		case "EndPoint":
			v, ok := s.decodeAttrIntern(a.val)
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
			if len(a.val) != 0 {
				seg.positionMissing = false
				if len(trimASCIIWhitespace(a.val)) != 0 {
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
				v, ok := s.decodeAttrIntern(a.val)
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
						v, ok := s.decodeAttrIntern(a.val)
						if !ok {
							return nil, false
						}
						cmd.Point1 = v
					case "Point2":
						v, ok := s.decodeAttrIntern(a.val)
						if !ok {
							return nil, false
						}
						cmd.Point2 = v
					case "Point3":
						v, ok := s.decodeAttrIntern(a.val)
						if !ok {
							return nil, false
						}
						cmd.Point3 = v
					case "EllipseSize":
						v, ok := s.decodeAttrIntern(a.val)
						if !ok {
							return nil, false
						}
						cmd.EllipseSize = v
					case "RotationAngle":
						v, ok := s.decodeAttrIntern(a.val)
						if !ok {
							return nil, false
						}
						cmd.RotationAngle = v
					case "LargeArc":
						v, ok := s.decodeAttrIntern(a.val)
						if !ok {
							return nil, false
						}
						cmd.LargeArc = v
					case "SweepDirection":
						v, ok := s.decodeAttrIntern(a.val)
						if !ok {
							return nil, false
						}
						cmd.SweepDirection = v
					case "EndPoint":
						v, ok := s.decodeAttrIntern(a.val)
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
					v, ok := s.decodeAttrIntern(a.val)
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
			v, ok := s.decodeAttrIntern(a.val)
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
			v, ok := s.decodeAttr(a.val)
			if !ok {
				return nil, false
			}
			u.URI = v
		case "Base":
			v, ok := s.decodeAttrIntern(a.val)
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
			v, ok := s.decodeAttrIntern(a.val)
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
			v, ok := s.decodeAttrIntern(a.val)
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
			v, ok := s.decodeAttrIntern(a.val)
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
						v, ok := s.decodeAttrIntern(a.val)
						if !ok {
							return nil, false
						}
						area.DrawParam = v
					case "CTM":
						v, ok := s.decodeAttrIntern(a.val)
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

// decodeXMLAttrValue 解码XML属性值字节，保留\t与\n并展开标准与数字字符实体以与Go encoding/xml等价
// 入参: raw 原始属性值字节
// 返回: string 解码后字符串, bool 是否合法
func decodeXMLAttrValue(raw []byte) (string, bool) {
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

// decodeXMLTextChunk 解码XML文本区段，统一CRLF/CR为LF、校验非法序列并展开实体引用
// 入参: raw 原始文本区段字节
// 返回: string 解码后文本, bool 是否合法
func decodeXMLTextChunk(raw []byte) (string, bool) {
	if len(raw) == 0 {
		return "", true
	}
	hasSpecial := false
	for i, b := range raw {
		if b == '&' || b == '\r' {
			hasSpecial = true
		} else if b == ']' && i+2 < len(raw) && raw[i+1] == ']' && raw[i+2] == '>' {
			return "", false
		} else if b < 0x20 && b != '\t' && b != '\n' {
			return "", false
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

// isXML10Char 判断码点是否位于XML 1.0规范允许的合法字符范围内
// 入参: r Unicode码点
// 返回: bool 是否合法
func isXML10Char(r rune) bool {
	return r == 0x09 || r == 0x0A || r == 0x0D ||
		r >= 0x20 && r <= 0xD7FF ||
		r >= 0xE000 && r <= 0xFFFD ||
		r >= 0x10000 && r <= 0x10FFFF
}

// decodeXMLEntity 解析标准XML预定义实体及十进制、小写十六进制数字字符引用，代理项按Go encoding/xml转为U+FFFD，非法控制码点与越界码点回退标准库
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
		if len(name) >= 2 && name[1] == 'x' {
			if len(name) < 3 {
				return 0, 0, false
			}
			code, err = strconv.ParseUint(string(name[2:]), 16, 64)
		} else {
			if len(name) < 2 {
				return 0, 0, false
			}
			code, err = strconv.ParseUint(string(name[1:]), 10, 64)
		}
		if err != nil || code > utf8.MaxRune {
			return 0, 0, false
		}
		r := rune(code)
		if r >= 0xD800 && r <= 0xDFFF {
			return utf8.RuneError, adv, true
		}
		if !isXML10Char(r) {
			return 0, 0, false
		}
		return r, adv, true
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
	return parseOFDFastFloatCore(b)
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
	s.localArena = graphicObjectArena{}
	s.arena = &s.localArena
	s.internLen = 0
	s.scratchCodes = s.scratchCodes[:0]
	s.scratchPending = s.scratchPending[:0]
	s.scratchCG = s.scratchCG[:0]
	s.scratchOffsets = s.scratchOffsets[:0]
	s.scratchLengths = s.scratchLengths[:0]
	s.steps = 0
	s.clipDepth = 0
	s.patternDepth = 0
	s.failed = false
	s.err = nil
	defer func() {
		s.ctx = nil
		s.data = nil
		s.arena = nil
		s.localArena = graphicObjectArena{}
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
		if cap(s.textScratch) > 64<<10 {
			s.textScratch = nil
		} else {
			s.textScratch = s.textScratch[:0]
		}
		if cap(s.chunkScratch) > 64<<10 {
			s.chunkScratch = nil
		} else {
			s.chunkScratch = s.chunkScratch[:0]
		}
		s.clipDepth = 0
		s.patternDepth = 0
		s.err = nil
		if cap(s.scratchCodes) <= 1024 && cap(s.scratchPending) <= 1024 && cap(s.attrPool) <= 512 {
			fastXMLScannerPool.Put(s)
		}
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

// spillOutToBuckets 将当前页直写到out中的各阶文本精确拆入对应图层桶并还原调用方原有前缀
func (cfg *streamPageTextConfig) spillOutToBuckets() {
	if cfg.usedBuckets {
		return
	}
	if cfg.out.Len() > cfg.startOutLen {
		rawOut := cfg.out.Bytes()
		for o := range 3 {
			if cfg.orderStarts[o] >= 0 && cfg.orderEnds[o] > cfg.orderStarts[o] {
				cfg.orderBufs[o].Write(rawOut[cfg.orderStarts[o]:cfg.orderEnds[o]])
			}
		}
		cfg.out.Truncate(cfg.startOutLen)
	}
	cfg.usedBuckets = true
}

// ensurePageRes 在首次遇到页面级复合图元或需字体度量的文本对象时按需绑定页面私有资源
// 返回: error 资源加载或取消错误
func (cfg *streamPageTextConfig) ensurePageRes() error {
	if cfg.pageResBound || len(cfg.pageResPaths) == 0 || cfg.renderer == nil || cfg.renderer.reader == nil {
		return nil
	}
	cfg.pageResBound = true
	parsed, err := cfg.renderer.reader.collectPageResourcesContext(cfg.renderer.pageContext, cfg.pagePath, &PageContent{PageRes: cfg.pageResPaths})
	if err != nil {
		return err
	}
	if len(parsed) > 0 {
		cfg.pageResUnbind = cfg.renderer.bindParsedResources(parsed)
	}
	return nil
}

// close 解除延迟绑定的页面私有资源作用域
func (cfg *streamPageTextConfig) close() {
	if cfg.pageResUnbind != nil {
		cfg.pageResUnbind()
		cfg.pageResUnbind = nil
	}
}

// appendStreamTextBytes 向目标文本缓冲追加一段非空文本并自动插入对象间换行分隔符
// 入参: dst 目标输出缓冲, raw 待写入UTF-8字节切片
func appendStreamTextBytes(dst *bytes.Buffer, raw []byte) {
	if len(raw) == 0 {
		return
	}
	if dst.Len() > 0 {
		dst.WriteByte('\n')
	}
	dst.Write(raw)
}

// appendStreamTextString 向目标文本缓冲追加一段非空字符串并自动插入对象间换行分隔符
// 入参: dst 目标输出缓冲, raw 待写入UTF-8字符串
func appendStreamTextString(dst *bytes.Buffer, raw string) {
	if raw == "" {
		return
	}
	if dst.Len() > 0 {
		dst.WriteByte('\n')
	}
	dst.WriteString(raw)
}

// containsPlaceholderBytes 检查UTF-8字节切片是否包含U+00A4占位字符(0xC2 0xA4)
// 入参: b 待检字节切片
// 返回: bool 是否包含U+00A4
func containsPlaceholderBytes(b []byte) bool {
	for i := 0; i+1 < len(b); i++ {
		if b[i] == 0xC2 && b[i+1] == 0xA4 {
			return true
		}
	}
	return false
}

// boxHasNonPositiveSizeBytes 零分配纯字节检测原始Boundary属性宽或高是否非正
// 入参: raw 原始Boundary字节切片
// 返回: bool 是否合法且宽或高<=0
func boxHasNonPositiveSizeBytes(raw []byte) bool {
	if len(raw) == 0 || bytes.IndexByte(raw, '&') >= 0 {
		return false
	}
	end := len(raw)
	for end > 0 && (raw[end-1] == ' ' || raw[end-1] == '\t' || raw[end-1] == '\r' || raw[end-1] == '\n') {
		end--
	}
	if end == 0 {
		return false
	}
	hStart := end
	for hStart > 0 && raw[hStart-1] != ' ' && raw[hStart-1] != '\t' && raw[hStart-1] != '\r' && raw[hStart-1] != '\n' {
		hStart--
	}
	hRaw := raw[hStart:end]
	wEnd := hStart
	for wEnd > 0 && (raw[wEnd-1] == ' ' || raw[wEnd-1] == '\t' || raw[wEnd-1] == '\r' || raw[wEnd-1] == '\n') {
		wEnd--
	}
	if wEnd == 0 {
		return false
	}
	wStart := wEnd
	for wStart > 0 && raw[wStart-1] != ' ' && raw[wStart-1] != '\t' && raw[wStart-1] != '\r' && raw[wStart-1] != '\n' {
		wStart--
	}
	wRaw := raw[wStart:wEnd]
	isSimplePositive := func(b []byte) bool {
		if len(b) == 0 {
			return false
		}
		hasNonZero := false
		seenDot := false
		for _, c := range b {
			if c >= '1' && c <= '9' {
				hasNonZero = true
			} else if c == '0' {
			} else if c == '.' && !seenDot {
				seenDot = true
			} else {
				return false
			}
		}
		return hasNonZero
	}
	if isSimplePositive(wRaw) && isSimplePositive(hRaw) {
		return false
	}
	box, err := ParseBox(string(raw))
	return err == nil && (box.W <= 0 || box.H <= 0)
}

// ofdXMLChildSpace 零分配判断子节点命名空间是否属于同一OFD结构，避免为xml.Name构造string
// 入参: parentSpace 父元素命名空间, childSpace 子元素命名空间
// 返回: bool 是否属于同一OFD结构
func ofdXMLChildSpace(parentSpace, childSpace string) bool {
	return classifyOFDNamespace(childSpace) != ofdXMLUnknown || childSpace == parentSpace
}

// tryFastSkipTextSubElement 在零DOM流式文本扫描时免属性解析跳过TextObject内非TextCode子节点
// 入参: allowSkipCG 是否允许惰性跳过CGTransform
// 返回: bool 是否命中可跳过节点, bool 跳过的是否为CGTransform, bool 跳过过程是否无语法错误
func (s *fastXMLScanner) tryFastSkipTextSubElement(allowSkipCG bool) (bool, bool, bool) {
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
				return false, false, true
			}
			colon = p
		}
		p++
	}
	if p == nameStart || p >= n {
		return false, false, true
	}
	local := d[nameStart:p]
	if colon >= 0 {
		local = d[colon+1 : p]
	}
	isCG := len(local) == 11 && string(local) == "CGTransform"
	if !((allowSkipCG && isCG) ||
		len(local) == 9 && string(local) == "FillColor" ||
		len(local) == 11 && string(local) == "StrokeColor" ||
		len(local) == 5 && string(local) == "Clips" ||
		len(local) == 7 && string(local) == "Actions") {
		return false, false, true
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
		return true, isCG, false
	}
	s.pos = p
	if selfEnd {
		return true, isCG, true
	}
	return true, isCG, s.skipElement(fastXMLTag{fullName: fullName, nsMark: len(s.ns)})
}

// nextTextChildOrEnd 在TextObject内部扫描下一个需解析子节点，自动免属性快速跳过非TextCode元素
// 入参: parentFull 父标签完整名称, allowSkipCG 是否允许惰性跳过CGTransform
// 返回: fastXMLTag 子标签, bool 本次推进期间是否跳过了CGTransform, bool 是否找到子标签
func (s *fastXMLScanner) nextTextChildOrEnd(parentFull []byte, allowSkipCG bool) (fastXMLTag, bool, bool) {
	s.steps++
	if s.steps&255 == 0 {
		if s.ctx.Err() != nil {
			s.failed = true
			return fastXMLTag{}, false, false
		}
	}
	d := s.data
	n := len(d)
	skippedCG := false
	for s.pos < n {
		idx := bytes.IndexByte(d[s.pos:], '<')
		if idx < 0 {
			s.failed = true
			return fastXMLTag{}, skippedCG, false
		}
		s.pos += idx
		if s.pos+1 >= n {
			s.failed = true
			return fastXMLTag{}, skippedCG, false
		}
		next := d[s.pos+1]
		if next == '/' {
			gt := bytes.IndexByte(d[s.pos+2:], '>')
			if gt < 0 {
				s.failed = true
				return fastXMLTag{}, skippedCG, false
			}
			endName := trimRightASCIIWhitespace(d[s.pos+2 : s.pos+2+gt])
			if !bytes.Equal(endName, parentFull) {
				s.failed = true
				return fastXMLTag{}, skippedCG, false
			}
			s.pos += 2 + gt + 1
			return fastXMLTag{}, skippedCG, false
		}
		if next == '!' {
			if s.pos+4 <= n && d[s.pos+2] == '-' && d[s.pos+3] == '-' {
				s.pos += 4
				if !s.skipComment() {
					return fastXMLTag{}, skippedCG, false
				}
				continue
			}
			if s.pos+9 <= n && bytes.Equal(d[s.pos:s.pos+9], []byte("<![CDATA[")) {
				ci := bytes.Index(d[s.pos+9:], []byte("]]>"))
				if ci < 0 {
					s.failed = true
					return fastXMLTag{}, skippedCG, false
				}
				s.pos += 9 + ci + 3
				continue
			}
			s.failed = true
			return fastXMLTag{}, skippedCG, false
		}
		if next == '?' {
			s.pos += 2
			if !s.skipPI() {
				return fastXMLTag{}, skippedCG, false
			}
			continue
		}
		if matched, isCG, ok := s.tryFastSkipTextSubElement(allowSkipCG); matched {
			if !ok {
				return fastXMLTag{}, skippedCG, false
			}
			if isCG {
				skippedCG = true
			}
			continue
		}
		tag, ok := s.parseStartTag(s.pos)
		return tag, skippedCG, ok
	}
	s.failed = true
	return fastXMLTag{}, skippedCG, false
}

// readCharDataBytes 读取简单文本元素字节内容并闭合元素，纯文本零分配返回原切片视图，遇实体或CDATA写入dst
// 入参: tag 起始标签, dst 可复用解码缓冲
// 返回: []byte 文本字节, bool 是否成功读取
func (s *fastXMLScanner) readCharDataBytes(tag fastXMLTag, dst []byte) ([]byte, bool) {
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return nil, true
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
				chunk := d[start:endPos]
				hasSpecial := false
				for i, b := range chunk {
					if b == '&' || b == '\r' {
						hasSpecial = true
					} else if b == ']' && i+2 < len(chunk) && chunk[i+1] == ']' && chunk[i+2] == '>' {
						s.failed = true
						return nil, false
					} else if b < 0x20 && b != '\t' && b != '\n' {
						s.failed = true
						return nil, false
					}
				}
				if !hasSpecial {
					return chunk, true
				}
				out, ok := appendDecodedXMLTextBytes(dst[:0], chunk)
				if !ok {
					s.failed = true
					return nil, false
				}
				if cap(out) > cap(s.chunkScratch) {
					s.chunkScratch = out[:0]
				}
				return out, true
			}
		}
	}
	out := dst[:0]
	for s.pos < n {
		idx := bytes.IndexByte(d[s.pos:], '<')
		if idx < 0 {
			s.failed = true
			return nil, false
		}
		if idx > 0 {
			var ok bool
			out, ok = appendDecodedXMLTextBytes(out, d[s.pos:s.pos+idx])
			if !ok {
				s.failed = true
				return nil, false
			}
		}
		s.pos += idx
		if s.pos+1 >= n {
			s.failed = true
			return nil, false
		}
		next := d[s.pos+1]
		if next == '/' {
			gt := bytes.IndexByte(d[s.pos+2:], '>')
			if gt < 0 {
				s.failed = true
				return nil, false
			}
			endName := trimRightASCIIWhitespace(d[s.pos+2 : s.pos+2+gt])
			if !bytes.Equal(endName, tag.fullName) {
				s.failed = true
				return nil, false
			}
			s.pos += 2 + gt + 1
			s.popNS(tag.nsMark)
			if cap(out) > cap(s.chunkScratch) {
				s.chunkScratch = out[:0]
			}
			return out, true
		}
		if next == '!' {
			if s.pos+4 <= n && d[s.pos+2] == '-' && d[s.pos+3] == '-' {
				s.pos += 4
				if !s.skipComment() {
					return nil, false
				}
				continue
			}
			if s.pos+9 <= n && bytes.Equal(d[s.pos:s.pos+9], []byte("<![CDATA[")) {
				ci := bytes.Index(d[s.pos+9:], []byte("]]>"))
				if ci < 0 {
					s.failed = true
					return nil, false
				}
				cdata := d[s.pos+9 : s.pos+9+ci]
				if !validFastXMLControlBytes(cdata) {
					s.failed = true
					return nil, false
				}
				out = appendNormalizedXMLNewlines(out, cdata)
				s.pos += 9 + ci + 3
				continue
			}
		}
		if next == '?' {
			s.pos += 2
			if !s.skipPI() {
				return nil, false
			}
			continue
		}
		s.failed = true
		return nil, false
	}
	s.failed = true
	return nil, false
}

// appendNormalizedXMLNewlines 按XML 1.0规范将\r\n与孤立\r归一化为\n追加至dst
// 入参: dst 目标切片, raw 原始字节
// 返回: []byte 追加结果
func appendNormalizedXMLNewlines(dst, raw []byte) []byte {
	if bytes.IndexByte(raw, '\r') < 0 {
		return append(dst, raw...)
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\r' {
			if i+1 < len(raw) && raw[i+1] == '\n' {
				i++
			}
			dst = append(dst, '\n')
			continue
		}
		dst = append(dst, raw[i])
	}
	return dst
}

// appendDecodedXMLTextBytes 零字符串分配解码XML字符数据实体与换行并追加至dst，同时校验非法序列
// 入参: dst 目标切片, raw 原始字符数据切片
// 返回: []byte 解码后字节切片, bool 是否合法
func appendDecodedXMLTextBytes(dst, raw []byte) ([]byte, bool) {
	hasAmp := false
	for i, b := range raw {
		if b == '&' {
			hasAmp = true
		} else if b == ']' && i+2 < len(raw) && raw[i+1] == ']' && raw[i+2] == '>' {
			return nil, false
		} else if b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
			return nil, false
		}
	}
	if !hasAmp {
		return appendNormalizedXMLNewlines(dst, raw), true
	}
	for i := 0; i < len(raw); {
		b := raw[i]
		if b == '&' {
			r, n, ok := decodeXMLEntity(raw[i:])
			if !ok {
				return nil, false
			}
			dst = utf8.AppendRune(dst, r)
			i += n
			continue
		}
		if b == '\r' {
			if i+1 < len(raw) && raw[i+1] == '\n' {
				i++
			}
			dst = append(dst, '\n')
			i++
			continue
		}
		dst = append(dst, b)
		i++
	}
	return dst, true
}

// streamExtractPageText 直接从池化XML字节单遍流式提取页面纯文本，跳过所有非文本图元与DOM构造，遇复杂编码或异常安全回退
// 入参: ctx 取消Context, page 页面入口, out 目标纯文本输出缓冲, tplCache 可选模板纯文本复用缓存
// 返回: bool 是否完成流式提取, error 读取或取消错误
func (r *Renderer) streamExtractPageText(ctx context.Context, page Page, out *bytes.Buffer, tplCache map[string][]byte) (bool, error) {
	return r.streamExtractPageTextDepth(ctx, page, out, tplCache, nil, nil, 0)
}

// streamExtractPageTextShared 使用跨worker单飞共享只读模板文本缓存执行零DOM流式页面纯文本提取
// 入参: ctx 取消Context, page 页面入口, out 目标纯文本输出缓冲, sharedCache 跨worker共享模板文本缓存
// 返回: bool 是否完成流式提取, error 读取或取消错误
func (r *Renderer) streamExtractPageTextShared(ctx context.Context, page Page, out *bytes.Buffer, sharedCache *sharedStreamTemplateCache) (bool, error) {
	return r.streamExtractPageTextDepth(ctx, page, out, nil, sharedCache, nil, 0)
}

// streamExtractPageTextDepth 在受控模板递归深度与环路检测保护下执行零DOM流式页面纯文本提取
// 入参: ctx 取消Context, page 页面入口, out 目标纯文本输出缓冲, tplCache 单线程模板缓存, sharedCache 跨worker单飞共享模板缓存, visited 已访问模板标识与路径栈, depth 当前模板递归深度
// 返回: bool 是否完成流式提取, error 读取或取消错误
func (r *Renderer) streamExtractPageTextDepth(ctx context.Context, page Page, out *bytes.Buffer, tplCache map[string][]byte, sharedCache *sharedStreamTemplateCache, visited map[string]bool, depth int) (bool, error) {
	if r == nil || r.reader == nil || r.OnPageText != nil || r.printing {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if r.renderAnnotations && r.reader != nil {
		if r.reader.doc != nil || r.reader.ofd != nil {
			if err := r.reader.ensureAnnotationIndexContext(ctx); err != nil {
				return false, err
			}
		}
		if readerMayHavePageAnnotations(r.reader, page.ID) && readerPageAnnotationsMayHaveText(ctx, r.reader, page.ID) {
			return false, nil
		}
	}
	pagePath := r.reader.ResPath(page.BaseLoc)
	clean := r.reader.resolvePackagePath(pagePath)
	_, memPages, _ := r.reader.currentOverlayMaps()
	if memPages[clean] != nil {
		return false, nil
	}
	data, release, err := r.reader.readFileViewPooledContext(ctx, clean)
	if err != nil {
		return false, err
	}
	defer release()
	if len(data) < 7 {
		return false, nil
	}
	pos := 0
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		pos = 3
	} else if data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0 {
		return false, nil
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	s := fastXMLScannerPool.Get().(*fastXMLScanner)
	s.ctx = ctx
	s.data = data
	s.pos = pos
	s.ns = s.ns[:0]
	s.attrPool = s.attrPool[:0]
	s.localArena = graphicObjectArena{}
	s.arena = &s.localArena
	s.internLen = 0
	s.scratchCodes = s.scratchCodes[:0]
	s.scratchPending = s.scratchPending[:0]
	s.scratchCG = s.scratchCG[:0]
	s.scratchOffsets = s.scratchOffsets[:0]
	s.scratchLengths = s.scratchLengths[:0]
	s.textScratch = s.textScratch[:0]
	s.chunkScratch = s.chunkScratch[:0]
	for k := range s.orderBufs {
		s.orderBufs[k].Reset()
	}
	s.steps = 0
	s.clipDepth = 0
	s.patternDepth = 0
	s.failed = false
	s.err = nil
	defer func() {
		s.ctx = nil
		s.data = nil
		s.arena = nil
		s.localArena = graphicObjectArena{}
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
		if cap(s.textScratch) > 64<<10 {
			s.textScratch = nil
		} else {
			s.textScratch = s.textScratch[:0]
		}
		if cap(s.chunkScratch) > 64<<10 {
			s.chunkScratch = nil
		} else {
			s.chunkScratch = s.chunkScratch[:0]
		}
		for k := range s.orderBufs {
			if s.orderBufs[k].Cap() > 64<<10 {
				s.orderBufs[k] = bytes.Buffer{}
			} else {
				s.orderBufs[k].Reset()
			}
		}
		s.clipDepth = 0
		s.patternDepth = 0
		s.err = nil
		if cap(s.scratchCodes) <= 1024 && cap(s.scratchPending) <= 1024 && cap(s.attrPool) <= 512 {
			fastXMLScannerPool.Put(s)
		}
	}()
	tag, ok := s.nextStartTag()
	if !ok || s.failed || string(tag.local) != "Page" {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return false, nil
	}
	startOutLen := out.Len()
	cfg := streamPageTextConfig{
		renderer:       r,
		pagePath:       pagePath,
		orderBufs:      &s.orderBufs,
		orderStarts:    [3]int{-1, -1, -1},
		orderEnds:      [3]int{-1, -1, -1},
		startOutLen:    startOutLen,
		lastOrder:      -1,
		out:            out,
		tplCache:       tplCache,
		sharedTplCache: sharedCache,
	}
	defer cfg.close()
	if !tag.selfEnd {
		if !s.streamPageChildren(tag, &cfg) {
			out.Truncate(startOutLen)
			if s.err != nil {
				return false, s.err
			}
			if err := ctx.Err(); err != nil {
				return false, err
			}
			return false, nil
		}
	}
	s.popNS(tag.nsMark)
	if !s.skipTrailingMisc() {
		out.Truncate(startOutLen)
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return false, nil
	}
	if !cfg.hasPhysicalBox && len(cfg.templates) == 0 {
		if r.reader.doc == nil || strings.TrimSpace(r.reader.doc.CommonData.PageArea.PhysicalBox) == "" {
			out.Truncate(startOutLen)
			return false, nil
		}
		if box, bErr := ParseBox(r.reader.doc.CommonData.PageArea.PhysicalBox); bErr != nil || box.W <= 0 || box.H <= 0 {
			out.Truncate(startOutLen)
			return false, nil
		}
	}
	if cfg.usedBuckets || len(cfg.templates) > 0 {
		if len(cfg.templates) > 0 && depth == 0 && clean != "" {
			if visited == nil {
				visited = make(map[string]bool, 4)
			}
			locKey := "loc:" + clean
			visited[locKey] = true
			defer delete(visited, locKey)
		}
		for order := range 3 {
			for _, ref := range cfg.templates {
				if r.templateOrder(ref) != order {
					continue
				}
				tplBytes, tplOK, tplErr := r.streamTemplateText(ctx, ref.TemplateID, tplCache, sharedCache, visited, depth)
				if tplErr != nil {
					out.Truncate(startOutLen)
					return false, tplErr
				}
				if !tplOK {
					out.Truncate(startOutLen)
					return false, nil
				}
				appendStreamTextBytes(out, tplBytes)
			}
			if cfg.orderBufs[order].Len() > 0 {
				appendStreamTextBytes(out, cfg.orderBufs[order].Bytes())
			}
		}
	}
	return true, ctx.Err()
}

// streamTemplateText 零DOM提取并按模板ID复用模板页纯文本，支持单线程缓存与跨worker单飞共享缓存
// 入参: ctx 取消Context, templateID 模板标识, tplCache 单线程缓存, sharedCache 跨worker单飞共享缓存, visited 已访问模板标识与路径栈, depth 当前递归深度
// 返回: []byte 模板纯文本, bool 是否成功流式提取, error 读取或取消错误
func (r *Renderer) streamTemplateText(ctx context.Context, templateID string, tplCache map[string][]byte, sharedCache *sharedStreamTemplateCache, visited map[string]bool, depth int) ([]byte, bool, error) {
	if depth >= maxStreamTemplateDepth {
		return nil, false, nil
	}
	canonicalID := editorResourceID(templateID)
	if canonicalID == "" {
		canonicalID = templateID
	}
	idKey := "id:" + canonicalID
	if visited != nil && visited[idKey] {
		return nil, false, nil
	}
	if r.streamTemplateSelfReferenced(templateID, visited) {
		return nil, false, nil
	}
	if sharedCache != nil && depth == 0 {
		sharedCache.mu.Lock()
		if sharedCache.items == nil {
			sharedCache.items = make(map[string]*sharedStreamTemplateEntry, 4)
		}
		entry, exists := sharedCache.items[canonicalID]
		if !exists {
			entry = &sharedStreamTemplateEntry{done: make(chan struct{})}
			sharedCache.items[canonicalID] = entry
			sharedCache.mu.Unlock()
			var data []byte
			var ok bool
			var err error
			completed := false
			func() {
				defer func() {
					if !completed || err != nil {
						sharedCache.mu.Lock()
						if sharedCache.items[canonicalID] == entry {
							delete(sharedCache.items, canonicalID)
						}
						sharedCache.mu.Unlock()
					}
					close(entry.done)
				}()
				data, ok, err = r.streamTemplateTextCompute(ctx, templateID, canonicalID, nil, nil, make(map[string]bool, 4), depth)
				entry.data, entry.ok, entry.err = data, ok, err
				completed = true
			}()
			return data, ok, err
		}
		sharedCache.mu.Unlock()
		select {
		case <-entry.done:
			if entry.err != nil {
				return r.streamTemplateTextCompute(ctx, templateID, canonicalID, nil, nil, visited, depth)
			}
			return entry.data, entry.ok, nil
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	if tplCache != nil {
		if cached, hit := tplCache[canonicalID]; hit {
			return cached, true, nil
		}
	}
	return r.streamTemplateTextCompute(ctx, templateID, canonicalID, tplCache, sharedCache, visited, depth)
}

// streamTemplateSelfReferenced 检查目标模板规范路径是否已存在于当前已访问路径栈中，用于阻断页级自引用进入共享缓存
// 入参: templateID 模板标识, visited 已访问标识与路径栈
// 返回: bool 是否命中路径自引用
func (r *Renderer) streamTemplateSelfReferenced(templateID string, visited map[string]bool) bool {
	if len(visited) == 0 || r.reader == nil || r.reader.doc == nil {
		return false
	}
	for _, tpl := range r.reader.currentTemplates() {
		if sameResourceID(tpl.ID, templateID) {
			if tpl.BaseLoc == "" {
				return false
			}
			cleanLoc := r.reader.resolvePackagePath(r.reader.ResPath(tpl.BaseLoc))
			return cleanLoc != "" && visited["loc:"+cleanLoc]
		}
	}
	return false
}

// streamTemplateTextCompute 执行单次模板页流式纯文本提取并更新单线程缓存
// 入参: ctx 取消Context, templateID 模板标识, canonicalID 规范模板标识, tplCache 单线程缓存, sharedCache 共享缓存, visited 已访问栈, depth 当前深度
// 返回: []byte 模板纯文本, bool 是否成功流式提取, error 读取或取消错误
func (r *Renderer) streamTemplateTextCompute(ctx context.Context, templateID, canonicalID string, tplCache map[string][]byte, sharedCache *sharedStreamTemplateCache, visited map[string]bool, depth int) ([]byte, bool, error) {
	idKey := "id:" + canonicalID
	if r.reader == nil || r.reader.doc == nil {
		return nil, true, nil
	}
	var baseLoc string
	for _, tpl := range r.reader.currentTemplates() {
		if sameResourceID(tpl.ID, templateID) {
			baseLoc = tpl.BaseLoc
			break
		}
	}
	if baseLoc == "" {
		return nil, true, nil
	}
	cleanLoc := r.reader.resolvePackagePath(r.reader.ResPath(baseLoc))
	locKey := "loc:" + cleanLoc
	if visited != nil && cleanLoc != "" && visited[locKey] {
		return nil, false, nil
	}
	if visited == nil {
		visited = make(map[string]bool, 4)
	}
	visited[idKey] = true
	if cleanLoc != "" {
		visited[locKey] = true
	}
	defer func() {
		delete(visited, idKey)
		if cleanLoc != "" {
			delete(visited, locKey)
		}
	}()
	var buf bytes.Buffer
	ok, err := r.streamExtractPageTextDepth(ctx, Page{BaseLoc: baseLoc}, &buf, tplCache, sharedCache, visited, depth+1)
	if err != nil || !ok {
		return nil, ok, err
	}
	res := bytes.Clone(buf.Bytes())
	if tplCache != nil {
		tplCache[canonicalID] = res
	}
	return res, true, nil
}

// streamPageChildren 流式扫描Page直接子节点提取Template、PageRes与Content文本并跳过非文本节点
// 入参: parent Page起始标签, cfg 页面流式配置
// 返回: bool 是否成功扫描
func (s *fastXMLScanner) streamPageChildren(parent fastXMLTag, cfg *streamPageTextConfig) bool {
	for {
		child, ok := s.nextChildOrEnd(parent.fullName)
		if !ok {
			return !s.failed
		}
		if !ofdXMLChildSpace(parent.space, child.space) {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		switch string(child.local) {
		case "Area":
			var area PageArea
			if !s.decodePageArea(child, &area) {
				return false
			}
			if pb := strings.TrimSpace(area.PhysicalBox); pb != "" {
				box, err := ParseBox(pb)
				if err != nil || box.W <= 0 || box.H <= 0 {
					return false
				}
				cfg.hasPhysicalBox = true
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
			cfg.templates = append(cfg.templates, tpl)
			cfg.spillOutToBuckets()
		case "PageRes":
			loc, ok := s.readCharData(child)
			if !ok {
				return false
			}
			cfg.pageResPaths = append(cfg.pageResPaths, loc)
		case "Content":
			if !s.streamContent(child, cfg) {
				return false
			}
		default:
			if !s.skipElement(child) {
				return false
			}
		}
	}
}

// streamContent 流式遍历Content下的全部Layer并按标准图层顺序路由纯文本输出
// 入参: parent Content起始标签, cfg 页面流式配置
// 返回: bool 是否成功扫描
func (s *fastXMLScanner) streamContent(parent fastXMLTag, cfg *streamPageTextConfig) bool {
	if parent.selfEnd {
		s.popNS(parent.nsMark)
		return true
	}
	for {
		child, ok := s.nextChildOrEnd(parent.fullName)
		if !ok {
			s.popNS(parent.nsMark)
			return !s.failed
		}
		if !ofdXMLChildSpace(parent.space, child.space) || string(child.local) != "Layer" {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		layerType := ""
		for _, a := range child.attrs {
			if len(a.local) == 4 && string(a.local) == "Type" {
				v, ok := decodeXMLAttrValue(a.val)
				if !ok {
					return false
				}
				layerType = v
			}
		}
		order := layerOrder(layerType)
		if !cfg.usedBuckets && order < cfg.lastOrder {
			cfg.spillOutToBuckets()
		}
		var dst *bytes.Buffer
		beforeLen := 0
		if cfg.usedBuckets {
			dst = &cfg.orderBufs[order]
		} else {
			dst = cfg.out
			beforeLen = cfg.out.Len()
			cfg.lastOrder = order
		}
		if !child.selfEnd {
			if !s.streamContainerChildren(child, cfg, dst) {
				return false
			}
		}
		if !cfg.usedBuckets {
			afterLen := cfg.out.Len()
			if afterLen > beforeLen {
				if cfg.orderStarts[order] < 0 {
					segStart := beforeLen
					if beforeLen > 0 {
						segStart = beforeLen + 1
					}
					cfg.orderStarts[order] = segStart
				}
				cfg.orderEnds[order] = afterLen
			}
		}
		s.popNS(child.nsMark)
	}
}

// streamContainerChildren 流式扫描Layer或PageBlock内子节点，直接跳过PathObject与ImageObject
// 入参: parent 容器起始标签, cfg 页面流式配置, dst 当前阶纯文本输出缓冲
// 返回: bool 是否成功扫描
func (s *fastXMLScanner) streamContainerChildren(parent fastXMLTag, cfg *streamPageTextConfig, dst *bytes.Buffer) bool {
	for {
		child, ok := s.nextChildOrEndSkip(parent.fullName, true)
		if !ok {
			return !s.failed
		}
		if !ofdXMLChildSpace(parent.space, child.space) {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		switch string(child.local) {
		case "TextObject":
			if !s.streamTextObject(child, cfg, dst) {
				return false
			}
		case "CompositeObject":
			if !s.streamCompositeObject(child, cfg, dst) {
				return false
			}
		case "PageBlock":
			visible := true
			for _, a := range child.attrs {
				if len(a.local) == 7 && string(a.local) == "Visible" {
					v, ok := parseFastXMLBool(a.val)
					if !ok {
						return false
					}
					visible = v
				}
			}
			if !visible || child.selfEnd {
				if !s.skipElement(child) {
					return false
				}
				continue
			}
			if !s.streamContainerChildren(child, cfg, dst) {
				return false
			}
			s.popNS(child.nsMark)
		default:
			if !s.skipElement(child) {
				return false
			}
		}
	}
}

// streamCompositeObject 解析复合图元引用并直接从已加载复合图元资源中递归提取纯文本
// 入参: tag CompositeObject起始标签, cfg 页面流式配置, dst 输出缓冲
// 返回: bool 是否成功
func (s *fastXMLScanner) streamCompositeObject(tag fastXMLTag, cfg *streamPageTextConfig, dst *bytes.Buffer) bool {
	visible := true
	var boundaryRaw, resIDRaw []byte
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "Visible":
			v, ok := parseFastXMLBool(a.val)
			if !ok {
				return false
			}
			visible = v
		case "Boundary":
			boundaryRaw = a.val
		case "ResourceID":
			resIDRaw = a.val
		}
	}
	if !visible {
		return s.skipElement(tag)
	}
	if !tag.selfEnd {
		return false
	}
	s.popNS(tag.nsMark)
	if len(boundaryRaw) > 0 && boxHasNonPositiveSizeBytes(boundaryRaw) {
		return false
	}
	if len(resIDRaw) == 0 {
		return true
	}
	resID, ok := decodeXMLAttrValue(resIDRaw)
	if !ok || resID == "" {
		return true
	}
	if err := cfg.ensurePageRes(); err != nil {
		s.err = err
		return false
	}
	ref := cfg.renderer.compositeDefinition(resID)
	if ref == nil {
		return true
	}
	if (ref.extentSet || ref.Width != 0 || ref.Height != 0) && (ref.Width <= 0 || ref.Height <= 0) {
		return false
	}
	if err := streamExtractCompositeUnitText(cfg.renderer, ref, dst, &cfg.seenComposites); err != nil {
		s.err = err
		return false
	}
	return true
}

// streamExtractCompositeUnitText 递归遍历内存复合图元定义中的文本对象并直接写入纯文本缓冲
// 入参: r 渲染器, unit 复合图元定义, dst 输出缓冲, refs 循环引用检测表指针
// 返回: error 循环引用或文本提取错误
func streamExtractCompositeUnitText(r *Renderer, unit *CompositeGraphicUnit, dst *bytes.Buffer, refs *map[*CompositeGraphicUnit]bool) error {
	if unit == nil {
		return nil
	}
	if *refs != nil && (*refs)[unit] {
		return fmt.Errorf("cyclic composite resource %q", unit.ID)
	}
	if *refs == nil {
		*refs = make(map[*CompositeGraphicUnit]bool, 4)
	}
	(*refs)[unit] = true
	defer delete(*refs, unit)
	for member := range unit.objects() {
		switch member.Type {
		case "TextObject":
			if member.TextObject == nil {
				continue
			}
			if member.TextObject.Visible != nil && !*member.TextObject.Visible {
				continue
			}
			pos, err := r.positionText(*member.TextObject, RenderState{}, textPosContentOnly)
			if err != nil {
				return err
			}
			appendStreamTextString(dst, pos.Run.Text)
		case "CompositeObject":
			if member.CompositeObject == nil {
				continue
			}
			if member.CompositeObject.Visible != nil && !*member.CompositeObject.Visible {
				continue
			}
			if member.CompositeObject.Boundary != "" && boxHasNonPositiveSize(member.CompositeObject.Boundary) {
				continue
			}
			if member.CompositeObject.ResourceID != "" {
				if sub := r.compositeDefinition(member.CompositeObject.ResourceID); sub != nil {
					if err := streamExtractCompositeUnitText(r, sub, dst, refs); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// parseFirstFastFloatBytes 零分配解析坐标字节切片的首个有限浮点值，遇实体或压缩格式标记回退
// 入参: raw 原始坐标属性字节切片
// 返回: float64 首个数值, bool 是否解析出有限数, bool 是否需回退精确路径
func parseFirstFastFloatBytes(raw []byte) (float64, bool, bool) {
	if len(raw) == 0 {
		return 0, false, false
	}
	if bytes.IndexByte(raw, '&') >= 0 || bytes.IndexByte(raw, 'g') >= 0 {
		return 0, false, true
	}
	i := 0
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\r' || raw[i] == '\n') {
		i++
	}
	if i >= len(raw) {
		return 0, false, false
	}
	j := i
	for j < len(raw) && raw[j] != ' ' && raw[j] != '\t' && raw[j] != '\r' && raw[j] != '\n' {
		j++
	}
	v, ok := parseFastXMLFloat(raw[i:j])
	if !ok || !finite(v) {
		return 0, false, true
	}
	return v, true, false
}

// streamTextObject 零DOM流式扫描TextObject，单段与常规多段文本零分配直接写出，遇缩进换行或占位符无缝回退精确路径
// 入参: tag TextObject起始标签, cfg 页面流式配置, dst 输出缓冲
// 返回: bool 是否成功扫描
func (s *fastXMLScanner) streamTextObject(tag fastXMLTag, cfg *streamPageTextConfig, dst *bytes.Buffer) bool {
	visible := true
	var boundaryRaw, fontRaw, sizeRaw []byte
	readDir, charDir := 0, 0
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "Visible":
			v, ok := parseFastXMLBool(a.val)
			if !ok {
				return false
			}
			visible = v
		case "Boundary":
			boundaryRaw = a.val
		case "Font":
			fontRaw = a.val
		case "Size":
			sizeRaw = a.val
		case "ReadDirection":
			v, ok := parseFastXMLInt(a.val)
			if !ok {
				return false
			}
			readDir = v
		case "CharDirection":
			v, ok := parseFastXMLInt(a.val)
			if !ok {
				return false
			}
			charDir = v
		}
	}
	if !visible || tag.selfEnd || boxHasNonPositiveSizeBytes(boundaryRaw) {
		return s.skipElement(tag)
	}
	size := 3.5
	if len(sizeRaw) > 0 {
		if parsedSize, ok := parseFastXMLFloat(sizeRaw); ok && finite(parsedSize) && parsedSize > 0 {
			size = parsedSize
		}
	}
	bodyStartPos := s.pos
	bodyNSMark := len(s.ns)
	horiz := readDir == 0 && charDir == 0
	objBuf := s.textScratch[:0]
	codeCount := 0
	var firstX, prevY float64
	var hasFirstX, hasPrevX, hasPrevY, firstHasXRaw, firstHasYRaw, prevHasDY bool
	var prevYRaw []byte
	needExact := false
	for {
		child, _, ok := s.nextTextChildOrEnd(tag.fullName, true)
		if !ok {
			if s.failed {
				s.popNS(tag.nsMark)
				return false
			}
			break
		}
		if !ofdXMLChildSpace(tag.space, child.space) {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		if len(child.local) != 8 || string(child.local) != "TextCode" {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		var xRaw, yRaw, dyRaw, idxRaw []byte
		for _, a := range child.attrs {
			switch string(a.local) {
			case "X":
				xRaw = a.val
			case "Y":
				yRaw = a.val
			case "DeltaY":
				dyRaw = a.val
			case "Index":
				idxRaw = a.val
			}
		}
		if len(idxRaw) > 0 {
			needExact = true
			break
		}
		chunk, ok := s.readCharDataBytes(child, s.chunkScratch[:0])
		if !ok {
			return false
		}
		if bytes.IndexByte(chunk, '\\') >= 0 || bytes.IndexByte(chunk, '\n') >= 0 || bytes.IndexByte(chunk, '\r') >= 0 || containsPlaceholderBytes(chunk) || !utf8.Valid(chunk) {
			needExact = true
			break
		}
		if codeCount == 0 {
			if horiz {
				firstHasXRaw = len(xRaw) > 0
				firstHasYRaw = len(yRaw) > 0
				if firstHasXRaw {
					var fb bool
					firstX, hasFirstX, fb = parseFirstFastFloatBytes(xRaw)
					if fb {
						needExact = true
						break
					}
					hasPrevX = hasFirstX
				}
				if firstHasYRaw {
					var fb bool
					prevY, hasPrevY, fb = parseFirstFastFloatBytes(yRaw)
					if fb {
						needExact = true
						break
					}
					prevYRaw = yRaw
				}
				prevHasDY = len(dyRaw) > 0
			}
			objBuf = append(objBuf, chunk...)
			codeCount = 1
			continue
		}
		if horiz {
			if !firstHasXRaw || !firstHasYRaw || len(xRaw) == 0 || len(yRaw) == 0 {
				needExact = true
				break
			}
			x, okX, fbX := parseFirstFastFloatBytes(xRaw)
			if fbX {
				needExact = true
				break
			}
			var y float64
			var okY bool
			if hasPrevY && bytes.Equal(yRaw, prevYRaw) {
				y, okY = prevY, true
			} else {
				var fbY bool
				y, okY, fbY = parseFirstFastFloatBytes(yRaw)
				if fbY {
					needExact = true
					break
				}
			}
			if okX && hasFirstX && okY && hasPrevY {
				if x == firstX && y != prevY {
					objBuf = append(objBuf, '\n')
				} else if hasPrevX && size > 0 && y-prevY >= size/2 && !prevHasDY && len(dyRaw) == 0 {
					needExact = true
					break
				}
			}
			hasPrevX = okX
			prevY, hasPrevY = y, okY
			prevYRaw = yRaw
			prevHasDY = len(dyRaw) > 0
		}
		objBuf = append(objBuf, chunk...)
		codeCount++
	}
	s.textScratch = objBuf[:0]
	if !needExact {
		s.popNS(tag.nsMark)
		if len(objBuf) > 0 {
			appendStreamTextBytes(dst, objBuf)
		}
		return true
	}
	s.pos = bodyStartPos
	s.popNS(bodyNSMark)
	codes := s.scratchCodes[:0]
	pending := s.scratchPending[:0]
	for {
		child, _, ok := s.nextTextChildOrEnd(tag.fullName, false)
		if !ok {
			if s.failed {
				s.popNS(tag.nsMark)
				s.scratchCodes = codes[:0]
				s.scratchPending = pending[:0]
				return false
			}
			break
		}
		if !ofdXMLChildSpace(tag.space, child.space) {
			if !s.skipElement(child) {
				s.scratchCodes = codes[:0]
				s.scratchPending = pending[:0]
				return false
			}
			continue
		}
		switch string(child.local) {
		case "TextCode":
			var tc TextCode
			for _, a := range child.attrs {
				switch string(a.local) {
				case "X":
					v, ok := decodeXMLAttrValue(a.val)
					if !ok {
						s.scratchCodes = codes[:0]
						s.scratchPending = pending[:0]
						return false
					}
					tc.X = v
				case "Y":
					v, ok := decodeXMLAttrValue(a.val)
					if !ok {
						s.scratchCodes = codes[:0]
						s.scratchPending = pending[:0]
						return false
					}
					tc.Y = v
				case "DeltaX":
					v, ok := decodeXMLAttrValue(a.val)
					if !ok {
						s.scratchCodes = codes[:0]
						s.scratchPending = pending[:0]
						return false
					}
					tc.DeltaX = v
				case "DeltaY":
					v, ok := decodeXMLAttrValue(a.val)
					if !ok {
						s.scratchCodes = codes[:0]
						s.scratchPending = pending[:0]
						return false
					}
					tc.DeltaY = v
				case "Index":
					v, ok := decodeXMLAttrValue(a.val)
					if !ok {
						s.scratchCodes = codes[:0]
						s.scratchPending = pending[:0]
						return false
					}
					tc.Index = v
				}
			}
			val, ok := s.readCharData(child)
			if !ok {
				s.scratchCodes = codes[:0]
				s.scratchPending = pending[:0]
				return false
			}
			tc.Value = val
			codes = append(codes, tc)
		case "CGTransform":
			cg, ok := s.decodeCGTransform(child)
			if !ok {
				s.scratchCodes = codes[:0]
				s.scratchPending = pending[:0]
				return false
			}
			pending = append(pending, fastPendingTransform{item: cg, afterCodes: len(codes)})
		default:
			if !s.skipElement(child) {
				s.scratchCodes = codes[:0]
				s.scratchPending = pending[:0]
				return false
			}
		}
	}
	s.popNS(tag.nsMark)
	if len(codes) == 0 {
		s.scratchCodes = codes[:0]
		s.scratchPending = pending[:0]
		return true
	}
	if len(codes) == 1 && len(pending) == 0 && codes[0].Index == "" {
		rawText := textCodeText(codes[0].Value)
		if !strings.ContainsRune(rawText, '\u00a4') {
			appendStreamTextString(dst, rawText)
			s.scratchCodes = codes[:0]
			s.scratchPending = pending[:0]
			return true
		}
	}
	fontID := ""
	if len(fontRaw) > 0 {
		var ok bool
		fontID, ok = s.decodeAttrIntern(fontRaw)
		if !ok {
			s.scratchCodes = codes[:0]
			s.scratchPending = pending[:0]
			return false
		}
	}
	obj := TextObject{
		Font:          fontID,
		Size:          size,
		ReadDirection: readDir,
		CharDirection: charDir,
		TextCode:      codes,
	}
	if len(pending) > 0 {
		offsets := s.scratchOffsets[:0]
		lengths := s.scratchLengths[:0]
		total := 0
		for _, tc := range codes {
			offsets = append(offsets, total)
			n := countTextCodeRunes(tc.Value)
			lengths = append(lengths, n)
			total += n
		}
		s.scratchOffsets = offsets
		s.scratchLengths = lengths
		cgOut := s.scratchCG[:0]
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
			case entry.afterCodes < len(codes):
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
			cgOut = append(cgOut, item)
		}
		obj.CGTransform = cgOut
		s.scratchCG = cgOut
	}
	needPageRes := len(obj.TextCode) > 1 && obj.ReadDirection == 0 && obj.CharDirection == 0 && obj.TextCode[0].Y == ""
	if !needPageRes && len(cfg.pageResPaths) > 0 && strings.ContainsRune(obj.Text(), '\u00a4') {
		needPageRes = true
	}
	if needPageRes {
		if err := cfg.ensurePageRes(); err != nil {
			s.scratchCodes = codes[:0]
			s.scratchPending = pending[:0]
			s.scratchCG = s.scratchCG[:0]
			s.err = err
			return false
		}
	}
	pos, err := cfg.renderer.positionText(obj, RenderState{}, textPosContentOnly)
	s.scratchCodes = codes[:0]
	s.scratchPending = pending[:0]
	s.scratchCG = s.scratchCG[:0]
	if err != nil {
		s.err = err
		return false
	}
	appendStreamTextString(dst, pos.Run.Text)
	return true
}

// decodeResFast 在标准UTF-8资源XML上执行零反射流式解码，遇特殊编码或异常语法返回false以回退标准库
// 入参: ctx 取消Context, data 资源XML原始字节
// 返回: Res 资源结构, bool 是否完成快速解码, error 取消错误
func decodeResFast(ctx context.Context, data []byte) (Res, bool, error) {
	if err := ctx.Err(); err != nil {
		return Res{}, false, err
	}
	if len(data) < 7 {
		return Res{}, false, nil
	}
	pos := 0
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		pos = 3
	} else if data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0 {
		return Res{}, false, nil
	}
	s := fastXMLScannerPool.Get().(*fastXMLScanner)
	s.ctx = ctx
	s.data = data
	s.pos = pos
	s.ns = s.ns[:0]
	s.attrPool = s.attrPool[:0]
	s.localArena = graphicObjectArena{}
	s.arena = &s.localArena
	s.internLen = 0
	s.scratchCodes = s.scratchCodes[:0]
	s.scratchPending = s.scratchPending[:0]
	s.scratchCG = s.scratchCG[:0]
	s.scratchOffsets = s.scratchOffsets[:0]
	s.scratchLengths = s.scratchLengths[:0]
	s.steps = 0
	s.clipDepth = 0
	s.patternDepth = 0
	s.failed = false
	s.err = nil
	defer func() {
		s.ctx = nil
		s.data = nil
		s.arena = nil
		s.localArena = graphicObjectArena{}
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
		if cap(s.textScratch) > 64<<10 {
			s.textScratch = nil
		} else {
			s.textScratch = s.textScratch[:0]
		}
		if cap(s.chunkScratch) > 64<<10 {
			s.chunkScratch = nil
		} else {
			s.chunkScratch = s.chunkScratch[:0]
		}
		s.clipDepth = 0
		s.patternDepth = 0
		s.err = nil
		if cap(s.scratchCodes) <= 1024 && cap(s.scratchPending) <= 1024 && cap(s.attrPool) <= 512 {
			fastXMLScannerPool.Put(s)
		}
	}()
	root, ok := s.nextStartTag()
	if !ok || s.failed || string(root.local) != "Res" {
		if s.err != nil {
			return Res{}, false, s.err
		}
		if err := ctx.Err(); err != nil {
			return Res{}, false, err
		}
		return Res{}, false, nil
	}
	res := Res{XMLName: xml.Name{Space: root.space, Local: "Res"}}
	for _, a := range root.attrs {
		if string(a.local) == "BaseLoc" {
			v, decOK := s.decodeAttrIntern(a.val)
			if !decOK {
				return Res{}, false, nil
			}
			res.BaseLoc = v
			break
		}
	}
	if !root.selfEnd {
		parentName := res.XMLName
		for {
			child, childOK := s.nextChildOrEnd(root.fullName)
			if !childOK {
				if s.failed {
					return Res{}, false, s.err
				}
				break
			}
			if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
				if !s.skipElement(child) {
					return Res{}, false, s.err
				}
				continue
			}
			switch string(child.local) {
			case "ColorSpaces":
				if !s.decodeResColorSpaces(child, &res.ColorSpaces.ColorSpace) {
					return Res{}, false, s.err
				}
			case "Fonts":
				if !s.decodeResFonts(child, &res.Fonts.Font) {
					return Res{}, false, s.err
				}
			case "MultiMedias":
				if !s.decodeResMultiMedias(child, &res.MultiMedias.MultiMedia) {
					return Res{}, false, s.err
				}
			case "DrawParams":
				if !s.decodeResDrawParams(child, &res.DrawParams.DrawParam) {
					return Res{}, false, s.err
				}
			case "CompositeGraphicUnits":
				if !s.decodeResCompositeUnits(child, &res.CompositeGraphicUnits.CompositeGraphicUnit) {
					return Res{}, false, s.err
				}
			default:
				if !s.skipElement(child) {
					return Res{}, false, s.err
				}
			}
		}
		s.popNS(root.nsMark)
	}
	if !s.skipTrailingMisc() {
		if err := ctx.Err(); err != nil {
			return Res{}, false, err
		}
		return Res{}, false, s.err
	}
	return res, true, nil
}

// decodeResColorSpaces 零反射解码ColorSpaces集合
// 入参: parent ColorSpaces起始标签, dst 输出颜色空间切片指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeResColorSpaces(parent fastXMLTag, dst *[]ColorSpace) bool {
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
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "ColorSpace" {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		cs := ColorSpace{BitsPerComponent: 8}
		for _, a := range child.attrs {
			switch string(a.local) {
			case "ID":
				v, decOK := s.decodeAttr(a.val)
				if !decOK {
					return false
				}
				cs.ID = v
			case "Type":
				v, decOK := s.decodeAttrIntern(a.val)
				if !decOK {
					return false
				}
				cs.Type = v
			case "Profile":
				v, decOK := s.decodeAttr(a.val)
				if !decOK {
					return false
				}
				cs.Profile = v
			case "BitsPerComponent":
				if len(trimASCIIWhitespace(a.val)) != 0 {
					bits, decOK := parseFastXMLInt(a.val)
					if !decOK {
						return false
					}
					cs.BitsPerComponent = bits
					cs.bitsSet = true
				}
			}
		}
		if !child.selfEnd {
			csName := xml.Name{Space: child.space, Local: string(child.local)}
			for {
				sub, subOK := s.nextChildOrEnd(child.fullName)
				if !subOK {
					s.popNS(child.nsMark)
					if s.failed {
						return false
					}
					break
				}
				if !ofdXMLChild(csName, xml.Name{Space: sub.space, Local: string(sub.local)}) || string(sub.local) != "Palette" {
					if !s.skipElement(sub) {
						return false
					}
					continue
				}
				if !sub.selfEnd {
					palName := xml.Name{Space: sub.space, Local: string(sub.local)}
					for {
						cv, cvOK := s.nextChildOrEnd(sub.fullName)
						if !cvOK {
							s.popNS(sub.nsMark)
							if s.failed {
								return false
							}
							break
						}
						if !ofdXMLChild(palName, xml.Name{Space: cv.space, Local: string(cv.local)}) || string(cv.local) != "CV" {
							if !s.skipElement(cv) {
								return false
							}
							continue
						}
						text, textOK := s.readCharData(cv)
						if !textOK {
							return false
						}
						cs.Palette = append(cs.Palette, text)
					}
				} else {
					s.popNS(sub.nsMark)
				}
			}
		} else {
			s.popNS(child.nsMark)
		}
		*dst = append(*dst, cs)
	}
}

// decodeResFonts 零反射解码Fonts集合
// 入参: parent Fonts起始标签, dst 输出字体切片指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeResFonts(parent fastXMLTag, dst *[]Font) bool {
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
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "Font" {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		font := Font{Charset: "unicode"}
		for _, a := range child.attrs {
			switch string(a.local) {
			case "ID":
				v, decOK := s.decodeAttr(a.val)
				if !decOK {
					return false
				}
				font.ID = v
			case "FontName":
				v, decOK := s.decodeAttrIntern(a.val)
				if !decOK {
					return false
				}
				font.FontName = v
			case "FamilyName":
				v, decOK := s.decodeAttrIntern(a.val)
				if !decOK {
					return false
				}
				font.FamilyName = v
			case "Charset":
				v, decOK := s.decodeAttrIntern(a.val)
				if !decOK {
					return false
				}
				if strings.TrimSpace(v) != "" {
					font.Charset = v
				}
			case "Italic":
				if len(trimASCIIWhitespace(a.val)) != 0 {
					flag, decOK := parseFastXMLBool(a.val)
					if !decOK {
						return false
					}
					font.Italic = flag
				}
			case "Bold":
				if len(trimASCIIWhitespace(a.val)) != 0 {
					flag, decOK := parseFastXMLBool(a.val)
					if !decOK {
						return false
					}
					font.Bold = flag
				}
			case "Serif":
				if len(trimASCIIWhitespace(a.val)) != 0 {
					flag, decOK := parseFastXMLBool(a.val)
					if !decOK {
						return false
					}
					font.Serif = flag
				}
			case "FixedWidth":
				if len(trimASCIIWhitespace(a.val)) != 0 {
					flag, decOK := parseFastXMLBool(a.val)
					if !decOK {
						return false
					}
					font.FixedWidth = flag
				}
			}
		}
		if !child.selfEnd {
			fontName := xml.Name{Space: child.space, Local: string(child.local)}
			for {
				sub, subOK := s.nextChildOrEnd(child.fullName)
				if !subOK {
					s.popNS(child.nsMark)
					if s.failed {
						return false
					}
					break
				}
				if !ofdXMLChild(fontName, xml.Name{Space: sub.space, Local: string(sub.local)}) || string(sub.local) != "FontFile" {
					if !s.skipElement(sub) {
						return false
					}
					continue
				}
				text, textOK := s.readCharData(sub)
				if !textOK {
					return false
				}
				font.FontFile = text
			}
		} else {
			s.popNS(child.nsMark)
		}
		*dst = append(*dst, font)
	}
}

// decodeResMultiMedias 零反射解码MultiMedias集合
// 入参: parent MultiMedias起始标签, dst 输出多媒体切片指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeResMultiMedias(parent fastXMLTag, dst *[]MultiMedia) bool {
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
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "MultiMedia" {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		var mm MultiMedia
		for _, a := range child.attrs {
			switch string(a.local) {
			case "ID":
				v, decOK := s.decodeAttr(a.val)
				if !decOK {
					return false
				}
				mm.ID = v
			case "Type":
				v, decOK := s.decodeAttrIntern(a.val)
				if !decOK {
					return false
				}
				mm.Type = v
			case "Format":
				v, decOK := s.decodeAttrIntern(a.val)
				if !decOK {
					return false
				}
				mm.Format = v
			}
		}
		if !child.selfEnd {
			mmName := xml.Name{Space: child.space, Local: string(child.local)}
			for {
				sub, subOK := s.nextChildOrEnd(child.fullName)
				if !subOK {
					s.popNS(child.nsMark)
					if s.failed {
						return false
					}
					break
				}
				if !ofdXMLChild(mmName, xml.Name{Space: sub.space, Local: string(sub.local)}) || string(sub.local) != "MediaFile" {
					if !s.skipElement(sub) {
						return false
					}
					continue
				}
				text, textOK := s.readCharData(sub)
				if !textOK {
					return false
				}
				mm.MediaFile = text
			}
		} else {
			s.popNS(child.nsMark)
		}
		*dst = append(*dst, mm)
	}
}

// decodeResDrawParams 零反射解码DrawParams集合
// 入参: parent DrawParams起始标签, dst 输出绘制参数切片指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeResDrawParams(parent fastXMLTag, dst *[]DrawParam) bool {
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
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "DrawParam" {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		var dp DrawParam
		for _, a := range child.attrs {
			switch string(a.local) {
			case "ID":
				v, decOK := s.decodeAttr(a.val)
				if !decOK {
					return false
				}
				dp.ID = v
			case "Relative":
				v, decOK := s.decodeAttrIntern(a.val)
				if !decOK {
					return false
				}
				dp.Relative = v
			case "Join":
				v, decOK := s.decodeAttrIntern(a.val)
				if !decOK {
					return false
				}
				dp.Join = v
			case "Cap":
				v, decOK := s.decodeAttrIntern(a.val)
				if !decOK {
					return false
				}
				dp.Cap = v
			case "DashPattern":
				v, decOK := s.decodeAttrIntern(a.val)
				if !decOK {
					return false
				}
				dp.DashPattern = v
				dp.DashPatternSet = v == ""
			case "LineWidth":
				if len(trimASCIIWhitespace(a.val)) != 0 {
					num, decOK := parseFastXMLFloat(a.val)
					if !decOK {
						return false
					}
					dp.LineWidth = num
				}
				dp.LineWidthSet = dp.LineWidth == 0
			case "MiterLimit":
				if len(trimASCIIWhitespace(a.val)) != 0 {
					num, decOK := parseFastXMLFloat(a.val)
					if !decOK {
						return false
					}
					dp.MiterLimit = num
				}
				dp.MiterLimitSet = dp.MiterLimit == 0
			case "DashOffset":
				val := 0.0
				if len(trimASCIIWhitespace(a.val)) != 0 {
					var decOK bool
					val, decOK = parseFastXMLFloat(a.val)
					if !decOK {
						return false
					}
				}
				dp.DashOffset = s.arena.allocFloat64(val)
			}
		}
		if !child.selfEnd {
			dpName := xml.Name{Space: child.space, Local: string(child.local)}
			for {
				sub, subOK := s.nextChildOrEnd(child.fullName)
				if !subOK {
					s.popNS(child.nsMark)
					if s.failed {
						return false
					}
					break
				}
				if !ofdXMLChild(dpName, xml.Name{Space: sub.space, Local: string(sub.local)}) {
					if !s.skipElement(sub) {
						return false
					}
					continue
				}
				switch string(sub.local) {
				case "FillColor":
					fc, fcOK := s.decodeFillColor(sub)
					if !fcOK {
						return false
					}
					dp.FillColor = fc
				case "StrokeColor":
					fc, fcOK := s.decodeFillColor(sub)
					if !fcOK {
						return false
					}
					sc := StrokeColor(*fc)
					dp.StrokeColor = &sc
				default:
					if !s.skipElement(sub) {
						return false
					}
				}
			}
		} else {
			s.popNS(child.nsMark)
		}
		*dst = append(*dst, dp)
	}
}

// decodeResCompositeUnits 零反射解码CompositeGraphicUnits集合
// 入参: parent CompositeGraphicUnits起始标签, dst 输出复合图元切片指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeResCompositeUnits(parent fastXMLTag, dst *[]CompositeGraphicUnit) bool {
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
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "CompositeGraphicUnit" {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		var cgu CompositeGraphicUnit
		for _, a := range child.attrs {
			switch string(a.local) {
			case "ID":
				v, decOK := s.decodeAttr(a.val)
				if !decOK {
					return false
				}
				cgu.ID = v
			case "Width":
				if len(a.val) != 0 {
					cgu.extentSet = true
					num, decOK := parseFastXMLFloat(a.val)
					if !decOK {
						return false
					}
					cgu.Width = num
				}
			case "Height":
				if len(a.val) != 0 {
					cgu.extentSet = true
					num, decOK := parseFastXMLFloat(a.val)
					if !decOK {
						return false
					}
					cgu.Height = num
				}
			}
		}
		if !child.selfEnd {
			if !s.decodeResCompositeChildren(child, &cgu) {
				return false
			}
		}
		s.popNS(child.nsMark)
		*dst = append(*dst, cgu)
	}
}

// decodeResCompositeChildren 零反射解码CompositeGraphicUnit或其Content子节点内容
// 入参: parent 容器起始标签, cgu 目标复合图元
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeResCompositeChildren(parent fastXMLTag, cgu *CompositeGraphicUnit) bool {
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
		case "Thumbnail":
			v, decOK := s.readCharData(child)
			if !decOK {
				return false
			}
			cgu.Thumbnail = strings.TrimSpace(v)
		case "Substitution":
			v, decOK := s.readCharData(child)
			if !decOK {
				return false
			}
			cgu.Substitution = strings.TrimSpace(v)
		case "Content":
			if !child.selfEnd {
				if !s.decodeResCompositeChildren(child, cgu) {
					return false
				}
			}
			s.popNS(child.nsMark)
		case "TextObject":
			obj := s.arena.allocText()
			if !s.decodeTextObject(child, obj, false) {
				return false
			}
			cgu.Objects = append(cgu.Objects, GraphicObject{Type: "TextObject", TextObject: obj})
			cgu.TextObject = append(cgu.TextObject, *obj)
		case "PathObject":
			obj := s.arena.allocPath()
			if !s.decodePathObject(child, obj) {
				return false
			}
			cgu.Objects = append(cgu.Objects, GraphicObject{Type: "PathObject", PathObject: obj})
			cgu.PathObject = append(cgu.PathObject, *obj)
		case "ImageObject":
			obj := s.arena.allocImage()
			if !s.decodeImageObject(child, obj) {
				return false
			}
			cgu.Objects = append(cgu.Objects, GraphicObject{Type: "ImageObject", ImageObject: obj})
			cgu.ImageObject = append(cgu.ImageObject, *obj)
		case "CompositeObject":
			obj := s.arena.allocComposite()
			if !s.decodeCompositeObject(child, obj, false) {
				return false
			}
			cgu.Objects = append(cgu.Objects, GraphicObject{Type: "CompositeObject", CompositeObject: obj})
			cgu.CompositeObject = append(cgu.CompositeObject, *obj)
		case "PageBlock":
			var id string
			for _, a := range child.attrs {
				if string(a.local) == "ID" {
					v, decOK := s.decodeAttrIntern(a.val)
					if !decOK {
						return false
					}
					id = v
					break
				}
			}
			block := PageBlock{ID: id}
			before := len(cgu.Objects)
			if !child.selfEnd {
				if !s.decodeLayerChildren(child, &cgu.Objects, &block.PageBlock, []string{id}, false, true) {
					return false
				}
			}
			s.popNS(child.nsMark)
			if len(cgu.Objects) > before {
				added := cgu.Objects[before:]
				block.Objects = make([]GraphicObject, len(added))
				copy(block.Objects, added)
				for i := range added {
					if len(added[i].pageBlocks) != 1 {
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
			cgu.PageBlock = append(cgu.PageBlock, block)
		default:
			if !s.skipElement(child) {
				return false
			}
		}
	}
}

// acquireFastXMLScanner 校验UTF-8输入并从对象池借用初始化完成的快速XML扫描器
// 入参: ctx 取消Context, data 原始XML字节, minLen 最小有效长度
// 返回: *fastXMLScanner 扫描器, bool 是否可执行快速解码, error 取消错误
func acquireFastXMLScanner(ctx context.Context, data []byte, minLen int) (*fastXMLScanner, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if len(data) < minLen {
		return nil, false, nil
	}
	pos := 0
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		pos = 3
	} else if data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0 {
		return nil, false, nil
	}
	s := fastXMLScannerPool.Get().(*fastXMLScanner)
	s.ctx = ctx
	s.data = data
	s.pos = pos
	s.ns = s.ns[:0]
	s.attrPool = s.attrPool[:0]
	s.localArena = graphicObjectArena{}
	s.arena = &s.localArena
	s.internLen = 0
	s.scratchCodes = s.scratchCodes[:0]
	s.scratchPending = s.scratchPending[:0]
	s.scratchCG = s.scratchCG[:0]
	s.scratchOffsets = s.scratchOffsets[:0]
	s.scratchLengths = s.scratchLengths[:0]
	s.steps = 0
	s.clipDepth = 0
	s.patternDepth = 0
	s.failed = false
	s.err = nil
	return s, true, nil
}

// releaseFastXMLScanner 清理扫描器引用并归还全局对象池
// 入参: s 待归还扫描器
func releaseFastXMLScanner(s *fastXMLScanner) {
	s.ctx = nil
	s.data = nil
	s.arena = nil
	s.localArena = graphicObjectArena{}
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
	if cap(s.textScratch) > 64<<10 {
		s.textScratch = nil
	} else {
		s.textScratch = s.textScratch[:0]
	}
	if cap(s.chunkScratch) > 64<<10 {
		s.chunkScratch = nil
	} else {
		s.chunkScratch = s.chunkScratch[:0]
	}
	s.clipDepth = 0
	s.patternDepth = 0
	s.err = nil
	if cap(s.scratchCodes) <= 1024 && cap(s.scratchPending) <= 1024 && cap(s.attrPool) <= 512 {
		fastXMLScannerPool.Put(s)
	}
}

// hasDuplicateFastAttrs 检查单个标签属性列表是否存在重复本地属性名或过多属性，触发时回退标准库
// 入参: attrs 属性列表
// 返回: bool 是否存在重复或超限
func hasDuplicateFastAttrs(attrs []fastXMLAttr) bool {
	n := len(attrs)
	if n <= 1 {
		return false
	}
	if n > 32 {
		return true
	}
	for i := 1; i < n; i++ {
		for j := 0; j < i; j++ {
			if bytes.Equal(attrs[i].local, attrs[j].local) {
				return true
			}
		}
	}
	return false
}

// nextStrictChildOrEnd 在父元素体内扫描直接子标签或父结束标签，同时校验跳过字符数据的XML良构性
// 入参: parentFullName 父元素完整标签名
// 返回: fastXMLTag 子标签, bool 是否为子标签
func (s *fastXMLScanner) nextStrictChildOrEnd(parentFullName []byte) (fastXMLTag, bool) {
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
		if lt > 0 && !validFastXMLCharData(d[s.pos:s.pos+lt]) {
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
				if idx < 0 || !validFastXMLControlBytes(d[s.pos+9:s.pos+9+idx]) {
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
		return s.parseStartTag(s.pos)
	}
	s.failed = true
	return fastXMLTag{}, false
}

// decodeDocumentFastFull 全零反射解析标准UTF-8 Document.xml，遇复杂ExtensionData或畸形语法返回false回退标准库
// 入参: ctx 取消Context, data Document.xml原始字节
// 返回: Document 文档结构, bool 是否完成快速解码, error 取消错误
func decodeDocumentFastFull(ctx context.Context, data []byte) (Document, bool, error) {
	s, ok, err := acquireFastXMLScanner(ctx, data, 10)
	if !ok || err != nil {
		return Document{}, false, err
	}
	defer releaseFastXMLScanner(s)
	root, ok := s.nextStartTag()
	if !ok || s.failed || string(root.local) != "Document" || hasDuplicateFastAttrs(root.attrs) {
		if err := ctx.Err(); err != nil {
			return Document{}, false, err
		}
		return Document{}, false, s.err
	}
	doc := Document{XMLName: xml.Name{Space: root.space, Local: "Document"}, Permissions: DefaultPermissions()}
	if !root.selfEnd {
		rootName := doc.XMLName
		for {
			child, childOK := s.nextStrictChildOrEnd(root.fullName)
			if !childOK {
				if s.failed {
					if err := ctx.Err(); err != nil {
						return Document{}, false, err
					}
					return Document{}, false, s.err
				}
				break
			}
			if hasDuplicateFastAttrs(child.attrs) {
				return Document{}, false, nil
			}
			if !ofdXMLChild(rootName, xml.Name{Space: child.space, Local: string(child.local)}) {
				if !s.skipElement(child) {
					return Document{}, false, s.err
				}
				continue
			}
			switch string(child.local) {
			case "CommonData":
				if !s.decodeDocCommonData(child, &doc.CommonData) {
					return Document{}, false, s.err
				}
			case "Pages":
				if !s.decodeDocPages(child, &doc.Pages) {
					return Document{}, false, s.err
				}
			case "Outlines":
				if !s.decodeDocOutlines(child, &doc.Outlines) {
					return Document{}, false, s.err
				}
			case "Permissions":
				doc.hasPermissions = true
				if !s.decodeDocPermissions(child, &doc.Permissions) {
					return Document{}, false, s.err
				}
			case "Actions":
				if !s.decodeActions(child, &doc.Actions) {
					return Document{}, false, s.err
				}
			case "VPreferences":
				vp := &VPreferences{}
				if !s.decodeDocVPreferences(child, vp) {
					return Document{}, false, s.err
				}
				doc.VPreferences = vp
			case "Bookmarks":
				if !s.decodeDocBookmarks(child, &doc.Bookmarks) {
					return Document{}, false, s.err
				}
			case "Annotations":
				v, vOK := s.readCharData(child)
				if !vOK {
					return Document{}, false, s.err
				}
				doc.Annotations = v
			case "Attachments":
				if !s.decodeDocAttachments(child, &doc.Attachments) {
					return Document{}, false, s.err
				}
			case "CustomTags":
				if !s.decodeDocCustomTags(child, &doc.CustomTags) {
					return Document{}, false, s.err
				}
			case "Extensions":
				if !s.decodeDocExtensions(child, &doc.Extensions) {
					return Document{}, false, s.err
				}
			default:
				if !s.skipElement(child) {
					return Document{}, false, s.err
				}
			}
		}
		s.popNS(root.nsMark)
	}
	if !s.skipTrailingMisc() {
		if err := ctx.Err(); err != nil {
			return Document{}, false, err
		}
		return Document{}, false, s.err
	}
	return doc, true, nil
}

// decodeDocCommonData 零反射解析Document.CommonData节点
// 入参: parent CommonData起始标签, common 输出公共数据指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeDocCommonData(parent fastXMLTag, common *CommonData) bool {
	*common = CommonData{}
	if parent.selfEnd {
		s.popNS(parent.nsMark)
		return true
	}
	parentName := xml.Name{Space: parent.space, Local: string(parent.local)}
	for {
		child, ok := s.nextStrictChildOrEnd(parent.fullName)
		if !ok {
			s.popNS(parent.nsMark)
			return !s.failed
		}
		if hasDuplicateFastAttrs(child.attrs) {
			return false
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		switch string(child.local) {
		case "MaxUnitID":
			raw, vOK := s.readCharData(child)
			if !vOK {
				return false
			}
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" {
				common.MaxUnitID = 0
			} else {
				v, err := strconv.ParseUint(trimmed, 10, 64)
				if err != nil {
					return false
				}
				common.MaxUnitID = v
			}
		case "PageArea":
			if !s.decodePageArea(child, &common.PageArea) {
				return false
			}
		case "PublicRes":
			v, vOK := s.readCharData(child)
			if !vOK {
				return false
			}
			common.PublicRes = append(common.PublicRes, v)
		case "DocumentRes":
			v, vOK := s.readCharData(child)
			if !vOK {
				return false
			}
			common.DocumentRes = append(common.DocumentRes, v)
		case "TemplatePage":
			var tpl TemplatePage
			for _, a := range child.attrs {
				switch string(a.local) {
				case "ID":
					v, vOK := s.decodeAttr(a.val)
					if !vOK {
						return false
					}
					tpl.ID = v
				case "Name":
					v, vOK := s.decodeAttr(a.val)
					if !vOK {
						return false
					}
					tpl.Name = v
				case "BaseLoc":
					v, vOK := s.decodeAttr(a.val)
					if !vOK {
						return false
					}
					tpl.BaseLoc = v
				case "ZOrder":
					v, vOK := s.decodeAttrIntern(a.val)
					if !vOK {
						return false
					}
					tpl.ZOrder = v
				}
			}
			if !s.skipElement(child) {
				return false
			}
			common.TemplatePage = append(common.TemplatePage, tpl)
		case "DefaultCS":
			raw, vOK := s.readCharData(child)
			if !vOK {
				return false
			}
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" {
				common.DefaultCS = 0
			} else {
				v, err := strconv.ParseUint(trimmed, 10, 64)
				if err != nil {
					return false
				}
				common.DefaultCS = v
			}
		default:
			if !s.skipElement(child) {
				return false
			}
		}
	}
}

// decodeDocPages 零反射单块打包解析Document.Pages下全部Page条目，保持十万页级低分配吞吐
// 入参: parent Pages起始标签, pages 输出页面列表指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeDocPages(parent fastXMLTag, pages *Pages) bool {
	*pages = Pages{}
	if parent.selfEnd {
		s.popNS(parent.nsMark)
		return true
	}
	rem := len(s.data) - s.pos
	est := min(max(4, rem/56), 1<<20)
	spans := make([]fastPageSpan, 0, est)
	var arena strings.Builder
	if rem > 64 {
		arena.Grow(min(rem*5/8+64, 32<<20))
	}
	parentName := xml.Name{Space: parent.space, Local: string(parent.local)}
	for {
		child, ok := s.nextStrictChildOrEnd(parent.fullName)
		if !ok {
			s.popNS(parent.nsMark)
			if s.failed {
				return false
			}
			break
		}
		if hasDuplicateFastAttrs(child.attrs) {
			return false
		}
		if string(child.local) != "Page" || !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		var sp fastPageSpan
		for _, a := range child.attrs {
			if len(a.local) == 2 && a.local[0] == 'I' && a.local[1] == 'D' {
				var vOK bool
				sp.idOff, sp.idLen, vOK = appendXMLAttrToBuilder(&arena, a.val)
				if !vOK {
					return false
				}
			} else if len(a.local) == 7 && string(a.local) == "BaseLoc" {
				var vOK bool
				sp.locOff, sp.locLen, vOK = appendXMLAttrToBuilder(&arena, a.val)
				if !vOK {
					return false
				}
			}
		}
		if !s.skipElement(child) {
			return false
		}
		spans = append(spans, sp)
	}
	if len(spans) == 0 {
		return true
	}
	packed := arena.String()
	list := make([]Page, len(spans))
	for i, sp := range spans {
		var p Page
		if sp.idLen > 0 {
			p.ID = packed[sp.idOff : sp.idOff+sp.idLen]
		}
		if sp.locLen > 0 {
			p.BaseLoc = packed[sp.locOff : sp.locOff+sp.locLen]
		}
		list[i] = p
	}
	pages.Page = list
	return true
}

// decodeDocOutlines 零反射解析Document.Outlines集合
// 入参: parent Outlines起始标签, outlines 输出大纲集合指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeDocOutlines(parent fastXMLTag, outlines *Outlines) bool {
	*outlines = Outlines{}
	if parent.selfEnd {
		s.popNS(parent.nsMark)
		return true
	}
	parentName := xml.Name{Space: parent.space, Local: string(parent.local)}
	for {
		child, ok := s.nextStrictChildOrEnd(parent.fullName)
		if !ok {
			s.popNS(parent.nsMark)
			return !s.failed
		}
		if hasDuplicateFastAttrs(child.attrs) {
			return false
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "OutlineElem" {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		elem, eOK := s.decodeDocOutlineElem(child, 0)
		if !eOK {
			return false
		}
		outlines.OutlineElem = append(outlines.OutlineElem, elem)
	}
}

// decodeDocOutlineElem 零反射递归解析大纲节点、子大纲与动作，保留默认展开状态语义
// 入参: tag OutlineElem起始标签, depth 当前递归深度
// 返回: OutlineElem 大纲节点, bool 是否成功
func (s *fastXMLScanner) decodeDocOutlineElem(tag fastXMLTag, depth int) (OutlineElem, bool) {
	if depth > 256 {
		return OutlineElem{}, false
	}
	elem := OutlineElem{Expanded: true}
	for _, a := range tag.attrs {
		switch string(a.local) {
		case "Title":
			v, ok := s.decodeAttr(a.val)
			if !ok {
				return OutlineElem{}, false
			}
			elem.Title = v
		case "Count":
			if len(trimASCIIWhitespace(a.val)) != 0 {
				v, ok := parseFastXMLInt(a.val)
				if !ok {
					return OutlineElem{}, false
				}
				elem.Count = v
			}
		case "Expanded":
			elem.Expanded = false
			if len(trimASCIIWhitespace(a.val)) != 0 {
				v, ok := parseFastXMLBool(a.val)
				if !ok {
					return OutlineElem{}, false
				}
				elem.Expanded = v
			}
		}
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return elem, true
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	for {
		child, ok := s.nextStrictChildOrEnd(tag.fullName)
		if !ok {
			s.popNS(tag.nsMark)
			return elem, !s.failed
		}
		if hasDuplicateFastAttrs(child.attrs) {
			return OutlineElem{}, false
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return OutlineElem{}, false
			}
			continue
		}
		switch string(child.local) {
		case "Actions":
			if !s.decodeActions(child, &elem.Actions) {
				return OutlineElem{}, false
			}
		case "OutlineElem":
			sub, sOK := s.decodeDocOutlineElem(child, depth+1)
			if !sOK {
				return OutlineElem{}, false
			}
			elem.OutlineElem = append(elem.OutlineElem, sub)
		default:
			if !s.skipElement(child) {
				return OutlineElem{}, false
			}
		}
	}
}

// decodeDocPermissions 零反射解析Document.Permissions权限节点并应用GB/T 33190默认值
// 入参: parent Permissions起始标签, perm 输出权限指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeDocPermissions(parent fastXMLTag, perm *Permissions) bool {
	*perm = DefaultPermissions()
	if parent.selfEnd {
		s.popNS(parent.nsMark)
		return true
	}
	parentName := xml.Name{Space: parent.space, Local: string(parent.local)}
	for {
		child, ok := s.nextStrictChildOrEnd(parent.fullName)
		if !ok {
			s.popNS(parent.nsMark)
			return !s.failed
		}
		if hasDuplicateFastAttrs(child.attrs) {
			return false
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		switch string(child.local) {
		case "Edit", "Annot", "Export", "Signature", "Watermark", "PrintScreen":
			raw, vOK := s.readCharData(child)
			if !vOK {
				return false
			}
			val, err := strconv.ParseBool(strings.TrimSpace(raw))
			if err != nil {
				return false
			}
			switch string(child.local) {
			case "Edit":
				perm.Edit = val
			case "Annot":
				perm.Annot = val
			case "Export":
				perm.Export = val
			case "Signature":
				perm.Signature = val
			case "Watermark":
				perm.Watermark = val
			case "PrintScreen":
				perm.PrintScreen = val
			}
		case "Print":
			for _, a := range child.attrs {
				switch string(a.local) {
				case "Printable":
					v, vOK := parseFastXMLBool(a.val)
					if !vOK {
						return false
					}
					perm.Print = v
				case "Copies":
					v, vOK := parseFastXMLInt(a.val)
					if !vOK {
						return false
					}
					perm.Copies = v
				}
			}
			if !s.skipElement(child) {
				return false
			}
		case "ValidPeriod":
			vp := &ValidPeriod{}
			for _, a := range child.attrs {
				switch string(a.local) {
				case "StartDate":
					v, vOK := s.decodeAttr(a.val)
					if !vOK {
						return false
					}
					vp.StartDate = strings.TrimSpace(v)
				case "EndDate":
					v, vOK := s.decodeAttr(a.val)
					if !vOK {
						return false
					}
					vp.EndDate = strings.TrimSpace(v)
				}
			}
			if !s.skipElement(child) {
				return false
			}
			perm.ValidPeriod = vp
		default:
			if !s.skipElement(child) {
				return false
			}
		}
	}
}

// decodeDocVPreferences 零反射解析Document.VPreferences视图首选项并精确应用标准默认值
// 入参: parent VPreferences起始标签, vp 输出视图首选项指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeDocVPreferences(parent fastXMLTag, vp *VPreferences) bool {
	*vp = VPreferences{
		PageMode:     "None",
		PageLayout:   "OneColumn",
		TabDisplay:   "DocTitle",
		HideToolbar:  new(bool),
		HideMenubar:  new(bool),
		HideWindowUI: new(bool),
	}
	zoomSet := false
	if !parent.selfEnd {
		parentName := xml.Name{Space: parent.space, Local: string(parent.local)}
		for {
			child, ok := s.nextStrictChildOrEnd(parent.fullName)
			if !ok {
				if s.failed {
					return false
				}
				break
			}
			if hasDuplicateFastAttrs(child.attrs) {
				return false
			}
			if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
				if !s.skipElement(child) {
					return false
				}
				continue
			}
			switch string(child.local) {
			case "PageMode":
				raw, vOK := s.readCharData(child)
				if !vOK {
					return false
				}
				if trimmed := strings.TrimSpace(raw); trimmed != "" {
					vp.PageMode = trimmed
				}
			case "PageLayout":
				raw, vOK := s.readCharData(child)
				if !vOK {
					return false
				}
				if trimmed := strings.TrimSpace(raw); trimmed != "" {
					vp.PageLayout = trimmed
				}
			case "TabDisplay":
				raw, vOK := s.readCharData(child)
				if !vOK {
					return false
				}
				if trimmed := strings.TrimSpace(raw); trimmed != "" {
					vp.TabDisplay = trimmed
				}
			case "HideToolbar":
				raw, vOK := s.readCharData(child)
				if !vOK {
					return false
				}
				val, err := strconv.ParseBool(strings.TrimSpace(raw))
				if err != nil {
					return false
				}
				vp.HideToolbar = &val
			case "HideMenubar":
				raw, vOK := s.readCharData(child)
				if !vOK {
					return false
				}
				val, err := strconv.ParseBool(strings.TrimSpace(raw))
				if err != nil {
					return false
				}
				vp.HideMenubar = &val
			case "HideWindowUI":
				raw, vOK := s.readCharData(child)
				if !vOK {
					return false
				}
				val, err := strconv.ParseBool(strings.TrimSpace(raw))
				if err != nil {
					return false
				}
				vp.HideWindowUI = &val
			case "ZoomMode":
				zoomSet = true
				vp.Zoom = nil
				raw, vOK := s.readCharData(child)
				if !vOK {
					return false
				}
				if trimmed := strings.TrimSpace(raw); trimmed != "" {
					vp.ZoomMode = trimmed
				}
			case "Zoom":
				zoomSet = true
				vp.ZoomMode = ""
				raw, vOK := s.readCharData(child)
				if !vOK {
					return false
				}
				val, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
				if err != nil {
					return false
				}
				vp.Zoom = &val
			default:
				if !s.skipElement(child) {
					return false
				}
			}
		}
	}
	s.popNS(parent.nsMark)
	if !zoomSet {
		vp.ZoomMode = "Default"
	}
	return true
}

// decodeDocBookmarks 零反射解析Document.Bookmarks书签列表
// 入参: parent Bookmarks起始标签, bookmarks 输出书签集合指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeDocBookmarks(parent fastXMLTag, bookmarks *Bookmarks) bool {
	*bookmarks = Bookmarks{}
	if parent.selfEnd {
		s.popNS(parent.nsMark)
		return true
	}
	parentName := xml.Name{Space: parent.space, Local: string(parent.local)}
	for {
		child, ok := s.nextStrictChildOrEnd(parent.fullName)
		if !ok {
			s.popNS(parent.nsMark)
			return !s.failed
		}
		if hasDuplicateFastAttrs(child.attrs) {
			return false
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "Bookmark" {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		var bm Bookmark
		for _, a := range child.attrs {
			if string(a.local) == "Name" {
				v, vOK := s.decodeAttr(a.val)
				if !vOK {
					return false
				}
				bm.Name = v
				break
			}
		}
		if !child.selfEnd {
			bmName := xml.Name{Space: child.space, Local: string(child.local)}
			for {
				sub, subOK := s.nextStrictChildOrEnd(child.fullName)
				if !subOK {
					if s.failed {
						return false
					}
					break
				}
				if hasDuplicateFastAttrs(sub.attrs) {
					return false
				}
				if !ofdXMLChild(bmName, xml.Name{Space: sub.space, Local: string(sub.local)}) || string(sub.local) != "Dest" {
					if !s.skipElement(sub) {
						return false
					}
					continue
				}
				dest, dOK := s.decodeActionDest(sub)
				if !dOK {
					return false
				}
				bm.Dest = *dest
			}
		}
		s.popNS(child.nsMark)
		bookmarks.Bookmark = append(bookmarks.Bookmark, bm)
	}
}

// decodeDocMixedIndex 零反射解析混合路径文本与直接子项的容器元素（Attachments/CustomTags/Extensions）
// 入参: parent 容器起始标签, pathOut 输出路径文本指针, onChild 直接子元素处理回调
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeDocMixedIndex(parent fastXMLTag, pathOut *string, onChild func(fastXMLTag) bool) bool {
	if parent.selfEnd {
		s.popNS(parent.nsMark)
		*pathOut = ""
		return true
	}
	d := s.data
	n := len(d)
	var text strings.Builder
	var first string
	hasFirst := false
	appendChunk := func(chunk string) {
		if !hasFirst {
			first = chunk
			hasFirst = true
			return
		}
		if text.Len() == 0 {
			text.WriteString(first)
		}
		text.WriteString(chunk)
	}
	parentName := xml.Name{Space: parent.space, Local: string(parent.local)}
	for s.pos < n {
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
		if lt > 0 {
			chunk, ok := s.decodeTextChunk(d[s.pos : s.pos+lt])
			if !ok {
				s.failed = true
				return false
			}
			appendChunk(chunk)
			s.pos += lt
		}
		if s.pos+1 >= n {
			s.failed = true
			return false
		}
		next := d[s.pos+1]
		if next == '/' {
			endStart := s.pos + 2
			gt := bytes.IndexByte(d[endStart:], '>')
			if gt < 0 {
				s.failed = true
				return false
			}
			endName := trimRightASCIIWhitespace(d[endStart : endStart+gt])
			if !bytes.Equal(endName, parent.fullName) {
				s.failed = true
				return false
			}
			s.pos = endStart + gt + 1
			s.popNS(parent.nsMark)
			if text.Len() > 0 {
				*pathOut = text.String()
			} else {
				*pathOut = first
			}
			return true
		}
		if next == '!' {
			if s.pos+4 <= n && d[s.pos+2] == '-' && d[s.pos+3] == '-' {
				s.pos += 4
				if !s.skipComment() {
					return false
				}
				continue
			}
			if s.pos+9 <= n && bytes.Equal(d[s.pos:s.pos+9], []byte("<![CDATA[")) {
				ci := bytes.Index(d[s.pos+9:], []byte("]]>"))
				if ci < 0 {
					s.failed = true
					return false
				}
				cdata := d[s.pos+9 : s.pos+9+ci]
				if bytes.IndexByte(cdata, '\r') >= 0 {
					appendChunk(normalizeXMLNewlines(cdata))
				} else {
					appendChunk(s.allocArenaString(cdata))
				}
				s.pos += 9 + ci + 3
				continue
			}
			s.failed = true
			return false
		}
		if next == '?' {
			s.pos += 2
			if !s.skipPI() {
				return false
			}
			continue
		}
		child, ok := s.parseStartTag(s.pos)
		if !ok || hasDuplicateFastAttrs(child.attrs) {
			return false
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return false
			}
			continue
		}
		if !onChild(child) {
			return false
		}
	}
	s.failed = true
	return false
}

// decodeDocAttachments 零反射解析Document.Attachments索引路径或内联附件列表
// 入参: parent Attachments起始标签, dst 输出附件集合指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeDocAttachments(parent fastXMLTag, dst *Attachments) bool {
	*dst = Attachments{XMLName: xml.Name{Space: parent.space, Local: string(parent.local)}}
	return s.decodeDocMixedIndex(parent, &dst.Path, func(child fastXMLTag) bool {
		if string(child.local) != "Attachment" {
			return s.skipElement(child)
		}
		att := Attachment{Visible: true, Usage: "none"}
		for _, a := range child.attrs {
			switch string(a.local) {
			case "ID":
				v, ok := s.decodeAttr(a.val)
				if !ok {
					return false
				}
				att.ID = v
			case "Name":
				v, ok := s.decodeAttr(a.val)
				if !ok {
					return false
				}
				att.Name = v
			case "Format":
				v, ok := s.decodeAttrIntern(a.val)
				if !ok {
					return false
				}
				att.Format = v
			case "CreationDate":
				v, ok := s.decodeAttr(a.val)
				if !ok {
					return false
				}
				att.CreationDate = v
			case "ModDate":
				v, ok := s.decodeAttr(a.val)
				if !ok {
					return false
				}
				att.ModDate = v
			case "Size":
				v, ok := parseFastXMLFloat(a.val)
				if !ok {
					return false
				}
				att.Size = s.arena.allocFloat64(v)
			case "Visible":
				v, ok := parseFastXMLBool(a.val)
				if !ok {
					return false
				}
				att.Visible = v
			case "Usage":
				v, ok := s.decodeAttrIntern(a.val)
				if !ok {
					return false
				}
				att.Usage = v
			}
		}
		if !child.selfEnd {
			attName := xml.Name{Space: child.space, Local: string(child.local)}
			for {
				sub, ok := s.nextStrictChildOrEnd(child.fullName)
				if !ok {
					if s.failed {
						return false
					}
					break
				}
				if hasDuplicateFastAttrs(sub.attrs) {
					return false
				}
				if !ofdXMLChild(attName, xml.Name{Space: sub.space, Local: string(sub.local)}) || string(sub.local) != "FileLoc" {
					if !s.skipElement(sub) {
						return false
					}
					continue
				}
				v, vOK := s.readCharData(sub)
				if !vOK {
					return false
				}
				att.FileLoc = v
			}
		}
		s.popNS(child.nsMark)
		dst.Attachment = append(dst.Attachment, att)
		return true
	})
}

// decodeDocCustomTags 零反射解析Document.CustomTags索引路径或内联标引列表
// 入参: parent CustomTags起始标签, dst 输出自定义标引集合指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeDocCustomTags(parent fastXMLTag, dst *CustomTags) bool {
	*dst = CustomTags{XMLName: xml.Name{Space: parent.space, Local: string(parent.local)}}
	return s.decodeDocMixedIndex(parent, &dst.Path, func(child fastXMLTag) bool {
		if string(child.local) != "CustomTag" {
			return s.skipElement(child)
		}
		var tag CustomTag
		for _, a := range child.attrs {
			switch string(a.local) {
			case "TypeID":
				v, ok := s.decodeAttr(a.val)
				if !ok {
					return false
				}
				tag.TypeID = v
			case "NameSpace":
				v, ok := s.decodeAttrIntern(a.val)
				if !ok {
					return false
				}
				tag.NameSpace = v
			}
		}
		if !child.selfEnd {
			tagName := xml.Name{Space: child.space, Local: string(child.local)}
			for {
				sub, ok := s.nextStrictChildOrEnd(child.fullName)
				if !ok {
					if s.failed {
						return false
					}
					break
				}
				if hasDuplicateFastAttrs(sub.attrs) {
					return false
				}
				if !ofdXMLChild(tagName, xml.Name{Space: sub.space, Local: string(sub.local)}) {
					if !s.skipElement(sub) {
						return false
					}
					continue
				}
				switch string(sub.local) {
				case "SchemaLoc":
					v, vOK := s.readCharData(sub)
					if !vOK {
						return false
					}
					tag.SchemaLoc = v
				case "FileLoc":
					v, vOK := s.readCharData(sub)
					if !vOK {
						return false
					}
					tag.FileLoc = v
				default:
					if !s.skipElement(sub) {
						return false
					}
				}
			}
		}
		s.popNS(child.nsMark)
		dst.CustomTag = append(dst.CustomTag, tag)
		return true
	})
}

// decodeDocExtensions 零反射解析Document.Extensions路径或不含复杂Data节点的扩展列表，遇Data节点返回false交标准库保留原文
// 入参: parent Extensions起始标签, dst 输出扩展集合指针
// 返回: bool 是否成功
func (s *fastXMLScanner) decodeDocExtensions(parent fastXMLTag, dst *Extensions) bool {
	*dst = Extensions{XMLName: xml.Name{Space: parent.space, Local: string(parent.local)}}
	return s.decodeDocMixedIndex(parent, &dst.Path, func(child fastXMLTag) bool {
		if string(child.local) != "Extension" {
			return s.skipElement(child)
		}
		var ext Extension
		for _, a := range child.attrs {
			switch string(a.local) {
			case "AppName":
				v, ok := s.decodeAttr(a.val)
				if !ok {
					return false
				}
				ext.AppName = v
			case "Company":
				v, ok := s.decodeAttr(a.val)
				if !ok {
					return false
				}
				ext.Company = v
			case "AppVersion":
				v, ok := s.decodeAttr(a.val)
				if !ok {
					return false
				}
				ext.AppVersion = v
			case "Date":
				v, ok := s.decodeAttr(a.val)
				if !ok {
					return false
				}
				ext.Date = v
			case "RefId":
				v, ok := s.decodeAttr(a.val)
				if !ok {
					return false
				}
				ext.RefID = v
			}
		}
		if !child.selfEnd {
			extName := xml.Name{Space: child.space, Local: string(child.local)}
			for {
				sub, ok := s.nextStrictChildOrEnd(child.fullName)
				if !ok {
					if s.failed {
						return false
					}
					break
				}
				if hasDuplicateFastAttrs(sub.attrs) {
					return false
				}
				if !ofdXMLChild(extName, xml.Name{Space: sub.space, Local: string(sub.local)}) {
					if !s.skipElement(sub) {
						return false
					}
					continue
				}
				switch string(sub.local) {
				case "Property":
					var prop Property
					for _, a := range sub.attrs {
						switch string(a.local) {
						case "Name":
							v, vOK := s.decodeAttr(a.val)
							if !vOK {
								return false
							}
							prop.Name = v
						case "Type":
							v, vOK := s.decodeAttrIntern(a.val)
							if !vOK {
								return false
							}
							prop.Type = v
						}
					}
					v, vOK := s.readCharData(sub)
					if !vOK {
						return false
					}
					prop.Value = v
					ext.Property = append(ext.Property, prop)
					ext.order = append(ext.order, extensionItem{kind: "Property", index: len(ext.Property) - 1})
				case "ExtendData":
					v, vOK := s.readCharData(sub)
					if !vOK {
						return false
					}
					ext.ExtendData = append(ext.ExtendData, v)
					ext.order = append(ext.order, extensionItem{kind: "ExtendData", index: len(ext.ExtendData) - 1})
				case "Data":
					return false
				default:
					if !s.skipElement(sub) {
						return false
					}
				}
			}
		}
		s.popNS(child.nsMark)
		dst.Extension = append(dst.Extension, ext)
		return true
	})
}

// decodeAnnotationsFast 零反射解析Annotations.xml注解索引
// 入参: ctx 取消Context, data Annotations.xml原始字节
// 返回: Annotations 注解索引, bool 是否完成快速解码, error 取消错误
func decodeAnnotationsFast(ctx context.Context, data []byte) (Annotations, bool, error) {
	s, ok, err := acquireFastXMLScanner(ctx, data, 13)
	if !ok || err != nil {
		return Annotations{}, false, err
	}
	defer releaseFastXMLScanner(s)
	root, ok := s.nextStartTag()
	if !ok || s.failed || string(root.local) != "Annotations" || hasDuplicateFastAttrs(root.attrs) {
		if err := ctx.Err(); err != nil {
			return Annotations{}, false, err
		}
		return Annotations{}, false, s.err
	}
	res := Annotations{XMLName: xml.Name{Space: root.space, Local: "Annotations"}}
	if !root.selfEnd {
		rootName := res.XMLName
		for {
			child, childOK := s.nextStrictChildOrEnd(root.fullName)
			if !childOK {
				if s.failed {
					if err := ctx.Err(); err != nil {
						return Annotations{}, false, err
					}
					return Annotations{}, false, s.err
				}
				break
			}
			if hasDuplicateFastAttrs(child.attrs) {
				return Annotations{}, false, nil
			}
			if !ofdXMLChild(rootName, xml.Name{Space: child.space, Local: string(child.local)}) || string(child.local) != "Page" {
				if !s.skipElement(child) {
					return Annotations{}, false, s.err
				}
				continue
			}
			var page AnnPage
			for _, a := range child.attrs {
				if string(a.local) == "PageID" {
					v, vOK := s.decodeAttr(a.val)
					if !vOK {
						return Annotations{}, false, nil
					}
					page.PageID = v
					break
				}
			}
			if !child.selfEnd {
				pageName := xml.Name{Space: child.space, Local: string(child.local)}
				for {
					sub, subOK := s.nextStrictChildOrEnd(child.fullName)
					if !subOK {
						if s.failed {
							return Annotations{}, false, s.err
						}
						break
					}
					if hasDuplicateFastAttrs(sub.attrs) {
						return Annotations{}, false, nil
					}
					if !ofdXMLChild(pageName, xml.Name{Space: sub.space, Local: string(sub.local)}) || string(sub.local) != "FileLoc" {
						if !s.skipElement(sub) {
							return Annotations{}, false, s.err
						}
						continue
					}
					v, vOK := s.readCharData(sub)
					if !vOK {
						return Annotations{}, false, s.err
					}
					page.FileLoc = v
				}
			}
			s.popNS(child.nsMark)
			res.Page = append(res.Page, page)
		}
		s.popNS(root.nsMark)
	}
	if !s.skipTrailingMisc() {
		if err := ctx.Err(); err != nil {
			return Annotations{}, false, err
		}
		return Annotations{}, false, s.err
	}
	return res, true, nil
}

// decodeSignaturesFast 零反射解析Signatures.xml签名列表索引
// 入参: ctx 取消Context, data Signatures.xml原始字节
// 返回: Signatures 签名列表, bool 是否完成快速解码, error 取消错误
func decodeSignaturesFast(ctx context.Context, data []byte) (Signatures, bool, error) {
	s, ok, err := acquireFastXMLScanner(ctx, data, 12)
	if !ok || err != nil {
		return Signatures{}, false, err
	}
	defer releaseFastXMLScanner(s)
	root, ok := s.nextStartTag()
	if !ok || s.failed || string(root.local) != "Signatures" || hasDuplicateFastAttrs(root.attrs) {
		if err := ctx.Err(); err != nil {
			return Signatures{}, false, err
		}
		return Signatures{}, false, s.err
	}
	res := Signatures{XMLName: xml.Name{Space: root.space, Local: "Signatures"}}
	if !root.selfEnd {
		for {
			child, childOK := s.nextStrictChildOrEnd(root.fullName)
			if !childOK {
				if s.failed {
					if err := ctx.Err(); err != nil {
						return Signatures{}, false, err
					}
					return Signatures{}, false, s.err
				}
				break
			}
			if hasDuplicateFastAttrs(child.attrs) {
				return Signatures{}, false, nil
			}
			switch string(child.local) {
			case "MaxSignId":
				v, vOK := s.readCharData(child)
				if !vOK {
					return Signatures{}, false, s.err
				}
				res.MaxSignID = v
			case "Signature":
				var sig Signature
				for _, a := range child.attrs {
					switch string(a.local) {
					case "ID":
						v, vOK := s.decodeAttr(a.val)
						if !vOK {
							return Signatures{}, false, nil
						}
						sig.ID = v
					case "BaseLoc":
						v, vOK := s.decodeAttr(a.val)
						if !vOK {
							return Signatures{}, false, nil
						}
						sig.BaseLoc = v
					case "Type":
						v, vOK := s.decodeAttrIntern(a.val)
						if !vOK {
							return Signatures{}, false, nil
						}
						sig.Type = SignType(v)
					}
				}
				if !s.skipElement(child) {
					return Signatures{}, false, s.err
				}
				res.List = append(res.List, sig)
			default:
				if !s.skipElement(child) {
					return Signatures{}, false, s.err
				}
			}
		}
		s.popNS(root.nsMark)
	}
	if !s.skipTrailingMisc() {
		if err := ctx.Err(); err != nil {
			return Signatures{}, false, err
		}
		return Signatures{}, false, s.err
	}
	return res, true, nil
}

// decodeSignatureIndexFast 零反射解析单个Signature.xml索引信息，跳过包含大量Reference节点的References子树
// 入参: ctx 取消Context, data Signature.xml原始字节
// 返回: SignatureFile 仅含印章索引所需字段的签名结构, bool 是否完成快速解码, error 取消错误
func decodeSignatureIndexFast(ctx context.Context, data []byte) (SignatureFile, bool, error) {
	s, ok, err := acquireFastXMLScanner(ctx, data, 11)
	if !ok || err != nil {
		return SignatureFile{}, false, err
	}
	defer releaseFastXMLScanner(s)
	root, ok := s.nextStartTag()
	if !ok || s.failed || string(root.local) != "Signature" || hasDuplicateFastAttrs(root.attrs) {
		if err := ctx.Err(); err != nil {
			return SignatureFile{}, false, err
		}
		return SignatureFile{}, false, s.err
	}
	res := SignatureFile{XMLName: xml.Name{Space: root.space, Local: "Signature"}}
	if !root.selfEnd {
		for {
			child, childOK := s.nextStrictChildOrEnd(root.fullName)
			if !childOK {
				if s.failed {
					if err := ctx.Err(); err != nil {
						return SignatureFile{}, false, err
					}
					return SignatureFile{}, false, s.err
				}
				break
			}
			if hasDuplicateFastAttrs(child.attrs) {
				return SignatureFile{}, false, nil
			}
			switch string(child.local) {
			case "SignedValue":
				v, vOK := s.readCharData(child)
				if !vOK {
					return SignatureFile{}, false, s.err
				}
				res.SignedValue = v
			case "SignedInfo":
				if !child.selfEnd {
					for {
						sub, subOK := s.nextStrictChildOrEnd(child.fullName)
						if !subOK {
							if s.failed {
								return SignatureFile{}, false, s.err
							}
							break
						}
						if hasDuplicateFastAttrs(sub.attrs) {
							return SignatureFile{}, false, nil
						}
						switch string(sub.local) {
						case "Seal":
							if !sub.selfEnd {
								for {
									locTag, locOK := s.nextStrictChildOrEnd(sub.fullName)
									if !locOK {
										if s.failed {
											return SignatureFile{}, false, s.err
										}
										break
									}
									if hasDuplicateFastAttrs(locTag.attrs) {
										return SignatureFile{}, false, nil
									}
									if string(locTag.local) == "BaseLoc" {
										v, vOK := s.readCharData(locTag)
										if !vOK {
											return SignatureFile{}, false, s.err
										}
										res.SignedInfo.Seal.BaseLoc = v
									} else if !s.skipElement(locTag) {
										return SignatureFile{}, false, s.err
									}
								}
							}
							s.popNS(sub.nsMark)
						case "StampAnnot":
							var stamp SignatureStamp
							for _, a := range sub.attrs {
								switch string(a.local) {
								case "ID":
									v, vOK := s.decodeAttr(a.val)
									if !vOK {
										return SignatureFile{}, false, nil
									}
									stamp.ID = v
								case "PageRef":
									v, vOK := s.decodeAttrIntern(a.val)
									if !vOK {
										return SignatureFile{}, false, nil
									}
									stamp.PageRef = v
								case "Boundary":
									v, vOK := s.decodeAttr(a.val)
									if !vOK {
										return SignatureFile{}, false, nil
									}
									stamp.Boundary = v
								case "Clip":
									v, vOK := s.decodeAttr(a.val)
									if !vOK {
										return SignatureFile{}, false, nil
									}
									stamp.Clip = v
								}
							}
							if !s.skipElement(sub) {
								return SignatureFile{}, false, s.err
							}
							res.SignedInfo.StampAnnot = append(res.SignedInfo.StampAnnot, stamp)
						default:
							if !s.skipElement(sub) {
								return SignatureFile{}, false, s.err
							}
						}
					}
				}
				s.popNS(child.nsMark)
			default:
				if !s.skipElement(child) {
					return SignatureFile{}, false, s.err
				}
			}
		}
		s.popNS(root.nsMark)
	}
	if !s.skipTrailingMisc() {
		if err := ctx.Err(); err != nil {
			return SignatureFile{}, false, err
		}
		return SignatureFile{}, false, s.err
	}
	return res, true, nil
}
