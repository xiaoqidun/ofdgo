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
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"regexp"
	"regexp/syntax"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

// searchPrecheckBufPool 复用全文预筛归一化字节缓冲，消除多份临时字符串副本
var searchPrecheckBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 0, 4096)
		return &buf
	},
}

// searchTemplateCacheKey 区分跨渲染器共享的全文搜索模板页预筛文本缓存
type searchTemplateCacheKey struct{}

// searchTemplateKey 按规范模板标识、模板定位路径、覆写版本与大小写折叠模式索引预筛文本
type searchTemplateKey struct {
	templateID   string
	path         string
	overwriteRev uint64
	fold         bool
}

// searchTemplateEntry 保存模板页按绘制顺序归并后的预筛文本与可信标记
type searchTemplateEntry struct {
	text []byte
	ok   bool
}

// pageTextSearchCache 绑定只读切片快照、元素头指纹与惰性构建的搜索索引以支持同PageText零重建复用
type pageTextSearchCache struct {
	runsPtr     *TextRun
	runsLen     int
	fingerprint uint64
	index       *TextSearchIndex
}

// PageTextCache 按内存预算保留最近访问的页面文字索引
// 缓存后不得修改PageText，页面或字体变化时须删除对应条目
type PageTextCache struct {
	cache *renderCache[int, *pageTextEntry]
}

// TextSearchIndex 保存不可变的文字搜索快照，可并行搜索，不随源文字修改
// 页面或字体变化后需由调用方重新构建
type TextSearchIndex struct {
	runs         []TextRun
	groups       []textSearchGroup
	crossStreams [4]atomic.Pointer[crossLineStream]
}

// PageText 页面文字，按绘制顺序保留文本对象，不包含图像和签名外观
// 搜索缓存假定Runs内容为只读快照，原地修改内部切片元素坐标时应新建PageText
type PageText struct {
	Runs  []TextRun `json:"runs"`
	cache unsafe.Pointer
}

// TextRun 文本对象原文及逐字符区域，坐标以页面左上角为原点，单位为毫米
// Boxes与Text的Unicode字符一一对应，缺少字体时使用文本对象区域，缺省区域不影响文字搜索
type TextRun struct {
	ID    string     `json:"id"`
	Text  string     `json:"text"`
	Boxes []Box      `json:"boxes"`
	Spans []TextSpan `json:"spans"`
}

// TextSpan 可选文字区间，Start和End为Unicode字符偏移
// Matrix依次为a、b、c、d、e、f，将单位矩形映射到页面左上角为原点的毫米坐标
type TextSpan struct {
	Start  int        `json:"start"`
	End    int        `json:"end"`
	Matrix [6]float64 `json:"matrix"`
}

// TextMatch 文字匹配结果，ID和Run定位首个对象，Start和End为该对象内的Unicode字符区间
// 跨对象匹配通过Parts保留各对象区间，Text和Boxes包含完整命中
type TextMatch struct {
	ID     string          `json:"id"`
	Run    int             `json:"run"`
	Start  int             `json:"start"`
	End    int             `json:"end"`
	Before string          `json:"before"`
	Text   string          `json:"text"`
	After  string          `json:"after"`
	Boxes  []Box           `json:"boxes"`
	Parts  []TextMatchPart `json:"parts,omitempty"`
}

// TextMatchPart 跨对象匹配中的原文区间，Start和End为对象内Unicode字符偏移
type TextMatchPart struct {
	ID    string `json:"id"`
	Run   int    `json:"run"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

// SearchOptions 指定文本搜索的匹配模式
type SearchOptions struct {
	CaseSensitive bool `json:"caseSensitive,omitempty"`
	WholeWord     bool `json:"wholeWord,omitempty"`
	Regex         bool `json:"regex,omitempty"`
	CrossLine     bool `json:"crossLine,omitempty"`
}

// compiledSearchQuery 保存预编译的搜索条件以复用在多页和多分组匹配中
type compiledSearchQuery struct {
	options      SearchOptions
	raw          string
	target       string
	compact      string
	re           *regexp.Regexp
	prefix       string
	prefixFolded bool
	anyOf        []string
	anyOfFolded  bool
	reNoBoundary bool
}

// crossLineChar 记录跨行文本流中单个字符的原始文本对象与字符偏移
type crossLineChar struct {
	run  int
	char int
}

// crossLineStream 保存按阅读顺序拼接的整页跨行文本流及字符来源映射
type crossLineStream struct {
	runes   []rune
	raw     string
	folded  string
	sources []crossLineChar
}

// searchPageResult 保存并发页面搜索构建的索引，由主协程严格按页序流式匹配回调
type searchPageResult struct {
	index       int
	searchIndex *TextSearchIndex
	err         error
}

// searchPageJob 表示并发搜索队列中的单个页面任务
type searchPageJob struct {
	pos   int
	index int
}

// pageTextEntry 将页面原文和派生搜索索引放在同一预算与失效范围内
type pageTextEntry struct {
	text   *PageText
	search *TextSearchIndex
}

// textSearchGroup 保存同行连续文字及Unicode字符映射
type textSearchGroup struct {
	first   int
	last    int
	offsets []int
	runes   []rune
	raw     string
	folded  string
}

// textPageTokens 保留文字及其复合图元和裁剪，跳过独立路径与图片
type textPageTokens struct {
	*xml.Decoder
	parents []string
}

// textRunGeometry 保存文本对象首尾端点的页面坐标、阅读方向及行高
type textRunGeometry struct {
	valid       bool
	fromSpans   bool
	startX      float64
	startY      float64
	endX        float64
	endY        float64
	startDirX   float64
	startDirY   float64
	endDirX     float64
	endDirY     float64
	startH      float64
	endH        float64
	startBoxTop float64
	startBoxBot float64
	endBoxTop   float64
	endBoxBot   float64
}

// NewPageTextCache 创建文字索引缓存，预算包含字符区域和条目开销
// 入参: bytes 内存预算，非正数禁用缓存
// 返回: *PageTextCache 独立缓存
func NewPageTextCache(bytes int) *PageTextCache {
	return &PageTextCache{cache: newRenderCache[int, *pageTextEntry](nil, max(0, bytes))}
}

// NewTextSearchIndex 创建独立搜索快照，复制字符区域，保留Unicode折叠和跨对象匹配
// 入参: ctx 取消上下文, text 页面原文
// 返回: *TextSearchIndex 不可变索引, error 参数或取消错误
func NewTextSearchIndex(ctx context.Context, text *PageText) (*TextSearchIndex, error) {
	if text == nil {
		return nil, fmt.Errorf("missing page text")
	}
	copy := PageText{Runs: slices.Clone(text.Runs)}
	for i := range copy.Runs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		copy.Runs[i].Boxes = slices.Clone(copy.Runs[i].Boxes)
	}
	index, err := copy.searchIndex(ctx)
	if err != nil {
		return nil, err
	}
	for i := range copy.Runs {
		copy.Runs[i].Spans = nil
	}
	return index, nil
}

// foldText 统一Unicode大小写等价字符，保留字符数量
// 入参: text 原文
// 返回: string 匹配用文字
func foldText(text string) string {
	return strings.Map(foldRune, text)
}

// foldRune 统一单个Unicode大小写等价字符，对CJK等无大小写区段走直通快路
// 入参: char 原字符
// 返回: rune 匹配字符
func foldRune(char rune) rune {
	if char < utf8.RuneSelf {
		if char >= 'a' && char <= 'z' {
			return char - ('a' - 'A')
		}
		return char
	}
	if char >= 0x2E80 && char <= 0xA4CF || char >= 0xAC00 && char <= 0xD7AF || char >= 0xF900 && char <= 0xFAFF || char >= 0xFE30 && char <= 0xFE6F || char >= 0x20000 && char <= 0x323AF {
		return char
	}
	folded := char
	for next := unicode.SimpleFold(char); next != char; next = unicode.SimpleFold(next) {
		folded = min(folded, next)
	}
	return folded
}

// runFlowDirection 依据文本对象内部首尾有效字框估算多字符对象的书写方向单位向量
// 入参: run 文本对象
// 返回: float64 X向分量, float64 Y向分量, bool 是否有效
func runFlowDirection(run TextRun) (float64, float64, bool) {
	var first, last Box
	count := 0
	for _, box := range run.Boxes {
		if box.W <= 0 || box.H <= 0 {
			continue
		}
		if count == 0 {
			first = box
		}
		last = box
		count++
	}
	if count < 2 {
		return 0, 0, false
	}
	dx := (last.X + last.W/2) - (first.X + first.W/2)
	dy := (last.Y + last.H/2) - (first.Y + first.H/2)
	length := math.Hypot(dx, dy)
	if !finite(length) || length <= 1e-6 {
		return 0, 0, false
	}
	return dx / length, dy / length, true
}

// spanSegmentMetrics 解析单个文本选区区间的起止点、中点、前进单位方向与字高
// 入参: span 文本选区区间
// 返回: float64 起点X, float64 起点Y, float64 终点X, float64 终点Y, float64 中点X, float64 中点Y, float64 方向X, float64 方向Y, float64 字高, bool 是否有效
func spanSegmentMetrics(span TextSpan) (startX, startY, endX, endY, midX, midY, ux, uy, h float64, ok bool) {
	m := span.Matrix
	a, b, c, d, e, f := m[0], m[1], m[2], m[3], m[4], m[5]
	h = math.Hypot(c, d)
	if !finite(h) || h <= 0 {
		return 0, 0, 0, 0, 0, 0, 0, 0, 0, false
	}
	w := math.Hypot(a, b)
	if !finite(w) {
		return 0, 0, 0, 0, 0, 0, 0, 0, 0, false
	}
	if w > 1e-6 {
		ux, uy = a/w, b/w
	} else {
		ux, uy = d/h, -c/h
	}
	startX, startY = e+c/2, f+d/2
	endX, endY = e+a+c/2, f+b+d/2
	midX, midY = (startX+endX)/2, (startY+endY)/2
	if !finite(startX) || !finite(startY) || !finite(endX) || !finite(endY) {
		return 0, 0, 0, 0, 0, 0, 0, 0, 0, false
	}
	return startX, startY, endX, endY, midX, midY, ux, uy, h, true
}

// adjacentTextRuns 判断绘制顺序相邻的横排、竖排或旋转文字是否连续，缺少定位时保持独立
// 入参: before 前对象, after 后对象
// 返回: bool 是否可连续搜索
func adjacentTextRuns(before, after TextRun) bool {
	if before.Text == "" || after.Text == "" || len(before.Boxes) != utf8.RuneCountInString(before.Text) || len(after.Boxes) == 0 {
		return false
	}
	if len(before.Spans) > 0 && len(after.Spans) > 0 {
		var aEndX, aEndY, aMidX, aMidY, aux, auy, ah float64
		aOK := false
		for i := len(before.Spans) - 1; i >= 0; i-- {
			_, _, ex, ey, mx, my, ux, uy, h, ok := spanSegmentMetrics(before.Spans[i])
			if ok {
				aEndX, aEndY, aMidX, aMidY, aux, auy, ah, aOK = ex, ey, mx, my, ux, uy, h, true
				break
			}
		}
		var bStartX, bStartY, bMidX, bMidY, bux, buy, bh float64
		bOK := false
		for _, sp := range after.Spans {
			sx, sy, _, _, mx, my, ux, uy, h, ok := spanSegmentMetrics(sp)
			if ok {
				bStartX, bStartY, bMidX, bMidY, bux, buy, bh, bOK = sx, sy, mx, my, ux, uy, h, true
				break
			}
		}
		if aOK && bOK && aux*bux+auy*buy >= 0.9 {
			minH, maxH := math.Min(ah, bh), math.Max(ah, bh)
			if minH > 0 && maxH <= minH*2.2 {
				dx, dy := bStartX-aEndX, bStartY-aEndY
				along := dx*aux + dy*auy
				perp := math.Abs(-dx*auy + dy*aux)
				step := (bMidX-aMidX)*aux + (bMidY-aMidY)*auy
				if perp <= minH*0.25 && along >= -minH*0.15 && along <= minH*0.35 && step > 0 {
					return true
				}
			}
		}
	}
	a, b := before.Boxes[len(before.Boxes)-1], after.Boxes[0]
	if a.W <= 0 || a.H <= 0 || b.W <= 0 || b.H <= 0 {
		return false
	}
	aFlowX, aFlowY, aHasFlow := runFlowDirection(before)
	bFlowX, bFlowY, bHasFlow := runFlowDirection(after)
	if aHasFlow && bHasFlow && aFlowX*bFlowX+aFlowY*bFlowY < 0.85 {
		return false
	}
	aVertical := aHasFlow && math.Abs(aFlowY) > math.Abs(aFlowX)
	bVertical := bHasFlow && math.Abs(bFlowY) > math.Abs(bFlowX)
	aHorizontal := aHasFlow && math.Abs(aFlowX) >= math.Abs(aFlowY)
	bHorizontal := bHasFlow && math.Abs(bFlowX) >= math.Abs(bFlowY)
	if !aVertical && !bVertical {
		size := math.Min(a.H, b.H)
		gap := b.X - a.X - a.W
		if math.Abs(a.Y+a.H/2-b.Y-b.H/2) <= size*0.25 && gap >= -size*0.15 && gap <= size*0.35 && b.X > a.X {
			return true
		}
		if (aHasFlow && aFlowX < -0.5) || (bHasFlow && bFlowX < -0.5) {
			revGap := a.X - b.X - b.W
			if math.Abs(a.Y+a.H/2-b.Y-b.H/2) <= size*0.25 && revGap >= -size*0.15 && revGap <= size*0.35 && b.X < a.X {
				return true
			}
		}
	}
	if !aHorizontal && !bHorizontal {
		size := math.Min(a.W, b.W)
		if math.Max(a.W, b.W) <= size*2.2 && math.Abs(a.X+a.W/2-b.X-b.W/2) <= size*0.25 {
			upward := (aHasFlow && aFlowY < -0.5) || (bHasFlow && bFlowY < -0.5)
			if !upward {
				gap := b.Y - a.Y - a.H
				if gap >= -size*0.15 && gap <= size*0.35 && b.Y > a.Y {
					return true
				}
			} else {
				gap := a.Y - b.Y - b.H
				if gap >= -size*0.15 && gap <= size*0.35 && b.Y < a.Y {
					return true
				}
			}
		}
	}
	if aHasFlow || bHasFlow {
		ux, uy := aFlowX, aFlowY
		if !aHasFlow {
			ux, uy = bFlowX, bFlowY
		}
		dx := (b.X + b.W/2) - (a.X + a.W/2)
		dy := (b.Y + b.H/2) - (a.Y + a.H/2)
		along := dx*ux + dy*uy
		perp := math.Abs(-dx*uy + dy*ux)
		aProj := a.W*math.Abs(ux) + a.H*math.Abs(uy)
		bProj := b.W*math.Abs(ux) + b.H*math.Abs(uy)
		aCross := a.W*math.Abs(uy) + a.H*math.Abs(ux)
		bCross := b.W*math.Abs(uy) + b.H*math.Abs(ux)
		size := math.Min(aCross, bCross)
		if size > 0 && math.Max(aCross, bCross) <= size*2.2 {
			gap := along - (aProj+bProj)/2
			if perp <= size*0.25 && gap >= -size*0.15 && gap <= size*0.35 && along > 0 {
				return true
			}
		}
	}
	return false
}

// unionTextBox 合并同一字符的字形区域
// 入参: a 已有区域, b 新区域
// 返回: Box 合并区域
func unionTextBox(a, b Box) Box {
	if a.W <= 0 || a.H <= 0 {
		return b
	}
	if b.W <= 0 || b.H <= 0 {
		return a
	}
	x, y := math.Min(a.X, b.X), math.Min(a.Y, b.Y)
	return Box{X: x, Y: y, W: math.Max(a.X+a.W, b.X+b.W) - x, H: math.Max(a.Y+a.H, b.Y+b.H) - y}
}

// compactSearchText 移除搜索折叠文本中的所有Unicode空白以支持跨分段预筛
// 入参: s 已折叠的搜索文本
// 返回: string 去空白文本
func compactSearchText(s string) string {
	if strings.IndexFunc(s, unicode.IsSpace) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

// isCJKTextRune 判断字符是否属于中日韩文字或全角标点
// 入参: r 字符
// 返回: bool 是否为中日韩或全角字符
func isCJKTextRune(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) || r >= 0x3000 && r <= 0x303F || r >= 0xFF00 && r <= 0xFFEF
}

// extractTextRunGeometry 提取文本对象首尾端点定位及方向，无有效定位时返回valid为false
// 入参: run 文本对象
// 返回: textRunGeometry 文本几何定位信息
func extractTextRunGeometry(run TextRun) textRunGeometry {
	spanEdge := func(span TextSpan) (startX, startY, endX, endY, ux, uy, h float64, ok bool) {
		m := span.Matrix
		a, b, c, d, e, f := m[0], m[1], m[2], m[3], m[4], m[5]
		h = math.Hypot(c, d)
		if !finite(h) || h <= 0 {
			return 0, 0, 0, 0, 0, 0, 0, false
		}
		w := math.Hypot(a, b)
		if !finite(w) {
			return 0, 0, 0, 0, 0, 0, 0, false
		}
		if w > 1e-6 {
			ux, uy = a/w, b/w
		} else {
			ux, uy = d/h, -c/h
		}
		startX, startY = e+c/2, f+d/2
		endX, endY = e+a+c/2, f+b+d/2
		if !finite(startX) || !finite(startY) || !finite(endX) || !finite(endY) {
			return 0, 0, 0, 0, 0, 0, 0, false
		}
		return startX, startY, endX, endY, ux, uy, h, true
	}
	if len(run.Spans) > 0 {
		var geom textRunGeometry
		for _, span := range run.Spans {
			sx, sy, _, _, ux, uy, h, ok := spanEdge(span)
			if ok {
				geom.startX, geom.startY, geom.startDirX, geom.startDirY, geom.startH = sx, sy, ux, uy, h
				geom.valid, geom.fromSpans = true, true
				break
			}
		}
		if geom.valid {
			for i := len(run.Spans) - 1; i >= 0; i-- {
				_, _, ex, ey, ux, uy, h, ok := spanEdge(run.Spans[i])
				if ok {
					geom.endX, geom.endY, geom.endDirX, geom.endDirY, geom.endH = ex, ey, ux, uy, h
					return geom
				}
			}
		}
	}
	var first, last Box
	hasBox := false
	maxH := 0.0
	for _, box := range run.Boxes {
		if box.W > 0 && box.H > 0 {
			if !hasBox {
				first = box
				hasBox = true
			}
			last = box
			maxH = math.Max(maxH, box.H)
		}
	}
	if !hasBox {
		return textRunGeometry{}
	}
	return textRunGeometry{
		valid:       true,
		startX:      first.X,
		startY:      first.Y + first.H/2,
		endX:        last.X + last.W,
		endY:        last.Y + last.H/2,
		startDirX:   1,
		endDirX:     1,
		startH:      maxH,
		endH:        maxH,
		startBoxTop: first.Y,
		startBoxBot: first.Y + first.H,
		endBoxTop:   last.Y,
		endBoxBot:   last.Y + last.H,
	}
}

// textRunSeparator 依据相邻文本对象的基线方向与空间距离计算拼接分隔符
// 入参: prevText 前文本, prev 前几何定位, currText 后文本, curr 后几何定位
// 返回: string 空串、空格或换行符
func textRunSeparator(prevText string, prev textRunGeometry, currText string, curr textRunGeometry) string {
	if !prev.valid || !curr.valid {
		return "\n"
	}
	if strings.HasSuffix(prevText, "\n") || strings.HasPrefix(currText, "\n") {
		return ""
	}
	if prev.endDirX*curr.startDirX+prev.endDirY*curr.startDirY < 0.9 {
		return "\n"
	}
	refH := math.Min(prev.endH, curr.startH)
	maxH := math.Max(prev.endH, curr.startH)
	if refH <= 0 || maxH > refH*3 {
		return "\n"
	}
	ux, uy := prev.endDirX, prev.endDirY
	dx, dy := curr.startX-prev.endX, curr.startY-prev.endY
	along := dx*ux + dy*uy
	perp := math.Abs(-dx*uy + dy*ux)
	if prev.fromSpans || curr.fromSpans {
		if perp > maxH*0.45 {
			return "\n"
		}
	} else {
		sameBand := !(prev.endBoxBot < curr.startBoxTop-0.15*maxH || curr.startBoxBot < prev.endBoxTop-0.15*maxH)
		if !sameBand && perp > maxH*0.45 {
			return "\n"
		}
	}
	if along < -refH*0.35 || along > maxH*2.5 {
		return "\n"
	}
	prevLast, _ := utf8.DecodeLastRuneInString(prevText)
	currFirst, _ := utf8.DecodeRuneInString(currText)
	if unicode.IsSpace(prevLast) || unicode.IsSpace(currFirst) {
		return ""
	}
	cjk := isCJKTextRune(prevLast) || isCJKTextRune(currFirst)
	threshold := refH * 0.32
	if prev.fromSpans && curr.fromSpans {
		threshold = refH * 0.18
		if cjk {
			threshold = refH * 0.5
		}
	} else if cjk {
		threshold = refH * 0.65
	}
	if along >= threshold {
		return " "
	}
	return ""
}

// extractRegexLiteralFromAST 从正则子树中提取必选出现的连续字面量
// 入参: ast 正则语法树节点, caseSensitive 是否区分大小写
// 返回: string 去空白后的预筛字面量, bool 预筛时是否应对候选文本执行大小写折叠
func extractRegexLiteralFromAST(ast *syntax.Regexp, caseSensitive bool) (string, bool) {
	if ast == nil {
		return "", false
	}
	var best string
	bestFolded := !caseSensitive
	consider := func(raw string, folded bool) {
		if folded {
			raw = foldText(raw)
		}
		compact := compactSearchText(raw)
		if len(compact) > len(best) {
			best = compact
			bestFolded = folded
		}
	}
	var walk func(node *syntax.Regexp)
	walk = func(node *syntax.Regexp) {
		if node == nil {
			return
		}
		switch node.Op {
		case syntax.OpLiteral:
			if len(node.Rune) > 0 {
				consider(string(node.Rune), !caseSensitive || node.Flags&syntax.FoldCase != 0)
			}
		case syntax.OpCapture:
			if len(node.Sub) == 1 {
				walk(node.Sub[0])
			}
		case syntax.OpConcat:
			var cur strings.Builder
			curFolded := !caseSensitive
			flush := func() {
				if cur.Len() > 0 {
					consider(cur.String(), curFolded)
					cur.Reset()
					curFolded = !caseSensitive
				}
			}
			for _, sub := range node.Sub {
				for sub != nil && sub.Op == syntax.OpCapture && len(sub.Sub) == 1 {
					sub = sub.Sub[0]
				}
				if sub != nil && sub.Op == syntax.OpLiteral && len(sub.Rune) > 0 {
					if sub.Flags&syntax.FoldCase != 0 {
						curFolded = true
					}
					cur.WriteString(string(sub.Rune))
					continue
				}
				flush()
				if sub != nil && sub.Op == syntax.OpConcat {
					walk(sub)
				}
			}
			flush()
		}
	}
	walk(ast)
	return best, bestFolded
}

// extractRegexAnyOfFromAST 从顶层或拼接节点内的析取正则子树提取完备必选字面量集合
// 入参: ast 正则语法树节点, caseSensitive 是否区分大小写
// 返回: []string 必选字面量候选集, bool 是否折叠大小写
func extractRegexAnyOfFromAST(ast *syntax.Regexp, caseSensitive bool) ([]string, bool) {
	for ast != nil && ast.Op == syntax.OpCapture && len(ast.Sub) == 1 {
		ast = ast.Sub[0]
	}
	if ast == nil {
		return nil, false
	}
	extractAlt := func(alt *syntax.Regexp) ([]string, bool) {
		if alt == nil || alt.Op != syntax.OpAlternate || len(alt.Sub) < 2 || len(alt.Sub) > 16 {
			return nil, false
		}
		items := make([]string, 0, len(alt.Sub))
		anyFolded := !caseSensitive
		rawItems := make([]string, 0, len(alt.Sub))
		for _, sub := range alt.Sub {
			lit, folded := extractRegexLiteralFromAST(sub, caseSensitive)
			if lit == "" {
				return nil, false
			}
			if folded {
				anyFolded = true
			}
			rawItems = append(rawItems, lit)
		}
		seen := make(map[string]bool, len(rawItems))
		for _, lit := range rawItems {
			if anyFolded {
				lit = foldText(lit)
			}
			if !seen[lit] {
				seen[lit] = true
				items = append(items, lit)
			}
		}
		return items, anyFolded
	}
	if ast.Op == syntax.OpAlternate {
		return extractAlt(ast)
	}
	if ast.Op == syntax.OpConcat {
		var best []string
		bestMinLen := 0
		bestFolded := false
		for _, sub := range ast.Sub {
			for sub != nil && sub.Op == syntax.OpCapture && len(sub.Sub) == 1 {
				sub = sub.Sub[0]
			}
			if sub != nil && sub.Op == syntax.OpAlternate {
				items, folded := extractAlt(sub)
				if len(items) == 0 {
					continue
				}
				minLen := len(items[0])
				for _, it := range items[1:] {
					if len(it) < minLen {
						minLen = len(it)
					}
				}
				if len(best) == 0 || minLen > bestMinLen {
					best = items
					bestMinLen = minLen
					bestFolded = folded
				}
			}
		}
		return best, bestFolded
	}
	return nil, false
}

// regexASTHasNoBoundary 判断正则语法树是否完全不含行/文本/词边界断言，满足子串匹配必推出超串匹配
// 入参: node 正则语法树节点
// 返回: bool 是否不含任何边界断言
func regexASTHasNoBoundary(node *syntax.Regexp) bool {
	if node == nil {
		return true
	}
	switch node.Op {
	case syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText, syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return false
	}
	for _, sub := range node.Sub {
		if !regexASTHasNoBoundary(sub) {
			return false
		}
	}
	return true
}

// compileSearchQuery 预编译搜索条件和正则表达式
// 入参: query 原始搜索文本, options 搜索选项
// 返回: *compiledSearchQuery 预编译查询条件, error 正则语法错误
func compileSearchQuery(query string, options SearchOptions) (*compiledSearchQuery, error) {
	if query == "" {
		return nil, nil
	}
	compiled := &compiledSearchQuery{options: options, raw: query}
	if options.Regex {
		pattern := query
		if !options.CaseSensitive {
			pattern = "(?i)" + pattern
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("invalid search regex: %w", err)
		}
		compiled.re = re
		ast, astErr := syntax.Parse(pattern, syntax.Perl)
		if astErr == nil && ast != nil {
			compiled.reNoBoundary = regexASTHasNoBoundary(ast)
			if prefix, folded := extractRegexLiteralFromAST(ast, options.CaseSensitive); prefix != "" {
				compiled.prefix = prefix
				compiled.prefixFolded = folded
			} else if anyOf, folded := extractRegexAnyOfFromAST(ast, options.CaseSensitive); len(anyOf) > 0 {
				compiled.anyOf = anyOf
				compiled.anyOfFolded = folded
			}
		}
		if compiled.prefix == "" && len(compiled.anyOf) == 0 {
			if prefix, _ := re.LiteralPrefix(); prefix != "" {
				if options.CaseSensitive {
					compiled.prefix = compactSearchText(prefix)
				} else {
					compiled.prefix = compactSearchText(foldText(prefix))
					compiled.prefixFolded = true
				}
			}
		}
		return compiled, nil
	}
	if options.CaseSensitive {
		compiled.target = query
		compiled.compact = compactSearchText(query)
	} else {
		compiled.target = foldText(query)
		compiled.compact = compactSearchText(compiled.target)
	}
	return compiled, nil
}

// isSearchWordRune 判断字符是否属于按全词边界校验的拉丁字母、数字或下划线
// 入参: r 待判定字符
// 返回: bool 是否为词边界字符
func isSearchWordRune(r rune) bool {
	if r == '_' {
		return true
	}
	if isCJKTextRune(r) {
		return false
	}
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// isWholeWordMatch 校验字符区间两端是否满足全词边界要求
// 入参: runes 完整字符切片, start 起始字符索引, end 结束字符索引
// 返回: bool 是否满足全词匹配
func isWholeWordMatch(runes []rune, start, end int) bool {
	if start >= end || start < 0 || end > len(runes) {
		return false
	}
	if isSearchWordRune(runes[start]) && start > 0 && isSearchWordRune(runes[start-1]) {
		return false
	}
	if isSearchWordRune(runes[end-1]) && end < len(runes) && isSearchWordRune(runes[end]) {
		return false
	}
	return true
}

// regexHasStartAnchor 判断正则表达式在字符类外部是否包含行首或文本首锚点
// 入参: pattern 原始正则表达式
// 返回: bool 是否含行首或文本首锚点
func regexHasStartAnchor(pattern string) bool {
	inClass := false
	escaped := false
	for i := 0; i < len(pattern); i++ {
		ch := pattern[i]
		if escaped {
			if !inClass && ch == 'A' {
				return true
			}
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if inClass {
			if ch == ']' {
				inClass = false
			}
			continue
		}
		if ch == '[' {
			inClass = true
			if i+1 < len(pattern) && pattern[i+1] == '^' {
				i++
			}
			if i+1 < len(pattern) && pattern[i+1] == ']' {
				i++
			}
			continue
		}
		if ch == '^' {
			return true
		}
	}
	return false
}

// searchDecodePageFromRawPooled 使用池化页块分配器将已解压页面XML解码为只读纯文本PageContent并返回释放回调
// 入参: ctx 取消Context, rd 阅读器, page 页面引用, raw 已解压页面XML原文
// 返回: *PageContent 只读页面内容, func() 归还池回调, error 读取或解码错误
func searchDecodePageFromRawPooled(ctx context.Context, rd *Reader, page Page, raw []byte) (*PageContent, func(), error) {
	snap := rd.activeLiveSnapshot()
	pageReady := rd.pageReady
	if snap != nil {
		pageReady = snap.pageReady
	}
	if pageReady != nil && !pageReady[page.ID] {
		return nil, nil, ErrIncompleteDocument
	}
	if rd.doc == nil && rd.ofd != nil {
		if _, err := rd.docStructureContext(ctx); err != nil {
			return nil, nil, err
		}
	}
	fullPath := rd.ResPath(page.BaseLoc)
	content, release, err := decodePageContentPooled(ctx, raw, true)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("failed to unmarshal page content: %w", err)
	}
	cleanup := func() {
		if release != nil {
			release()
		}
	}
	content.ID = page.ID
	content.pageResources, err = rd.collectPageResourcesContext(ctx, fullPath, &content)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	content.Area, err = rd.resolvePageAreaContext(ctx, content.Area, content.Template)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return nil, nil, err
	}
	return &content, release, nil
}

// skipRawXMLElement 字节级快速跳过已打开非文本元素的整棵子树直至配对闭合标签
// 入参: data 原始XML字节, pos 起始标签'>'之后偏移, fullName 起始完整标签名
// 返回: int 闭合标签'>'之后偏移, bool 是否正常闭合
func skipRawXMLElement(data []byte, pos int, fullName []byte) (int, bool) {
	depth := 1
	n := len(data)
	for depth > 0 && pos < n {
		lt := bytes.IndexByte(data[pos:], '<')
		if lt < 0 {
			return pos, false
		}
		pos += lt
		if pos+1 >= n {
			return pos, false
		}
		c := data[pos+1]
		if c == '/' {
			gt := bytes.IndexByte(data[pos+2:], '>')
			if gt < 0 {
				return pos, false
			}
			depth--
			if depth == 0 {
				endName := trimRightASCIIWhitespace(data[pos+2 : pos+2+gt])
				if !bytes.Equal(endName, fullName) {
					return pos, false
				}
			}
			pos += 2 + gt + 1
			continue
		}
		if c == '!' {
			if pos+4 <= n && data[pos+2] == '-' && data[pos+3] == '-' {
				end := bytes.Index(data[pos+4:], []byte("-->"))
				if end < 0 || bytes.Contains(data[pos+4:pos+4+end], []byte("--")) {
					return pos, false
				}
				pos += 4 + end + 3
				continue
			}
			if pos+9 <= n && bytes.Equal(data[pos:pos+9], []byte("<![CDATA[")) {
				end := bytes.Index(data[pos+9:], []byte("]]>"))
				if end < 0 {
					return pos, false
				}
				pos += 9 + end + 3
				continue
			}
			return pos, false
		}
		if c == '?' {
			end := bytes.Index(data[pos+2:], []byte("?>"))
			if end < 0 {
				return pos, false
			}
			pos += 2 + end + 2
			continue
		}
		p := pos + 2
		inQuote := byte(0)
		for p < n {
			b := data[p]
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
				if data[p-1] != '/' {
					depth++
				}
				p++
				break
			}
			p++
		}
		if inQuote != 0 || p > n {
			return pos, false
		}
		pos = p
	}
	return pos, depth == 0
}

// appendNormalizedTextCodeBytes 解码含反斜杠十六进制转义的TextCode字节切片并归一化追加，遇U+00A4返回false保守放行
// 入参: dst 目标缓冲, seg 原始UTF-8字节切片, fold 是否折叠大小写
// 返回: []byte 追加后的缓冲, bool 是否可安全预筛
func appendNormalizedTextCodeBytes(dst []byte, seg []byte, fold bool) ([]byte, bool) {
	n := len(seg)
	for i := 0; i < n; {
		if seg[i] == '\\' && i+5 <= n {
			if code, ok := parseHex4Code(string(seg[i+1 : i+5])); ok {
				decoded := rune(code)
				if !utf16.IsSurrogate(decoded) {
					if decoded == '\u00a4' {
						return dst, false
					}
					dst = appendNormalizedSearchRune(dst, decoded, fold)
					i += 5
					continue
				}
				if decoded >= 0xd800 && decoded <= 0xdbff && i+10 <= n && seg[i+5] == '\\' {
					if low, ok := parseHex4Code(string(seg[i+6 : i+10])); ok && low >= 0xdc00 && low <= 0xdfff {
						dst = appendNormalizedSearchRune(dst, utf16.DecodeRune(decoded, rune(low)), fold)
						i += 10
						continue
					}
				}
			}
		}
		b := seg[i]
		if b < utf8.RuneSelf {
			if b != ' ' && b != '\t' && b != '\n' && b != '\r' && b != '\v' && b != '\f' {
				if fold && b >= 'a' && b <= 'z' {
					b -= 'a' - 'A'
				}
				dst = append(dst, b)
			}
			i++
			continue
		}
		r, size := utf8.DecodeRune(seg[i:])
		if r == '\u00a4' {
			return dst, false
		}
		dst = appendNormalizedSearchRune(dst, r, fold)
		i += size
	}
	return dst, true
}

// scanRawPageTextBuckets 单趟XML状态机将页面Layer的TextCode归一化文本按Background/Body/Foreground三桶收集并记录Template引用
// 入参: data 页面或模板XML原文, fold 是否执行大小写折叠, allowTemplates 是否允许收集Template引用, singleBodyOnly 是否仅接受单Body图层, buckets 复用三桶缓冲
// 返回: [3][]byte 三桶归一化文本, []Template 引用的模板列表, bool 是否可信(遇复杂结构或畸形XML返回false)
func scanRawPageTextBuckets(data []byte, fold, allowTemplates, singleBodyOnly bool, buckets [3][]byte) ([3][]byte, []Template, bool) {
	n := len(data)
	i := 0
	if n >= 3 && data[0] == 0xef && data[1] == 0xbb && data[2] == 0xbf {
		i = 3
	}
	var stackBuf [64][]byte
	stack := stackBuf[:0]
	var tplStack [4]Template
	tpls := tplStack[:0]
	rootDone := false
	inTextCode := false
	textCodeSegs := 0
	textCodeHasBackslash := false
	layerCount := 0
	layerDepth := 0
	curBucket := 1
	for i < n {
		rel := bytes.IndexByte(data[i:], '<')
		if rel < 0 {
			for j := i; j < n; j++ {
				if !isXMLByteSpace(data[j]) {
					return buckets, nil, false
				}
			}
			break
		}
		seg := data[i : i+rel]
		if len(seg) > 0 {
			if len(stack) == 0 {
				for _, b := range seg {
					if !isXMLByteSpace(b) {
						return buckets, nil, false
					}
				}
			} else if inTextCode {
				textCodeSegs++
				hasBackslash := bytes.IndexByte(seg, '\\') >= 0
				if hasBackslash {
					textCodeHasBackslash = true
				}
				hasAmp := bytes.IndexByte(seg, '&') >= 0
				if textCodeHasBackslash && (hasAmp || textCodeSegs > 1) {
					return buckets, nil, false
				}
				if hasBackslash {
					var ok bool
					buckets[curBucket], ok = appendNormalizedTextCodeBytes(buckets[curBucket], seg, fold)
					if !ok {
						return buckets, nil, false
					}
				} else if hasAmp {
					var ok bool
					buckets[curBucket], ok = appendSimpleXMLUnescapedNormalized(buckets[curBucket], seg, fold)
					if !ok {
						return buckets, nil, false
					}
				} else {
					var ok bool
					buckets[curBucket], ok = appendNormalizedSearchBytesChecked(buckets[curBucket], seg, fold)
					if !ok {
						return buckets, nil, false
					}
				}
			} else if bytes.IndexByte(seg, '&') >= 0 {
				return buckets, nil, false
			}
		}
		i += rel
		if i+1 >= n {
			return buckets, nil, false
		}
		next := data[i+1]
		if next == '?' {
			end := bytes.Index(data[i+2:], []byte("?>"))
			if end < 0 {
				return buckets, nil, false
			}
			i += 2 + end + 2
			continue
		}
		if next == '!' {
			if i+9 <= n && bytes.Equal(data[i:i+9], []byte("<![CDATA[")) {
				end := bytes.Index(data[i+9:], []byte("]]>"))
				if end < 0 {
					return buckets, nil, false
				}
				if inTextCode {
					cdata := data[i+9 : i+9+end]
					textCodeSegs++
					hasBackslash := bytes.IndexByte(cdata, '\\') >= 0
					if hasBackslash {
						textCodeHasBackslash = true
					}
					if textCodeHasBackslash && textCodeSegs > 1 {
						return buckets, nil, false
					}
					var ok bool
					if hasBackslash {
						buckets[curBucket], ok = appendNormalizedTextCodeBytes(buckets[curBucket], cdata, fold)
					} else {
						buckets[curBucket], ok = appendNormalizedSearchBytesChecked(buckets[curBucket], cdata, fold)
					}
					if !ok {
						return buckets, nil, false
					}
				}
				i += 9 + end + 3
				continue
			}
			return buckets, nil, false
		}
		if next == '/' {
			if len(stack) == 0 {
				return buckets, nil, false
			}
			pos := i + 2
			nameStart := pos
			for pos < n && !isXMLByteSpace(data[pos]) && data[pos] != '>' {
				if data[pos] == '<' || data[pos] == '/' || data[pos] == '"' || data[pos] == '\'' {
					return buckets, nil, false
				}
				pos++
			}
			if pos == nameStart {
				return buckets, nil, false
			}
			closeName := data[nameStart:pos]
			for pos < n && isXMLByteSpace(data[pos]) {
				pos++
			}
			if pos >= n || data[pos] != '>' {
				return buckets, nil, false
			}
			top := stack[len(stack)-1]
			if !bytes.Equal(top, closeName) {
				return buckets, nil, false
			}
			if len(stack) == layerDepth {
				layerDepth = 0
				curBucket = 1
			}
			stack = stack[:len(stack)-1]
			inTextCode = false
			textCodeSegs = 0
			textCodeHasBackslash = false
			if len(stack) == 0 {
				rootDone = true
			}
			i = pos + 1
			continue
		}
		if rootDone {
			return buckets, nil, false
		}
		pos := i + 1
		nameStart := pos
		colon := -1
		for pos < n && !isXMLByteSpace(data[pos]) && data[pos] != '>' && data[pos] != '/' {
			b := data[pos]
			if b == '<' || b == '"' || b == '\'' || b == '=' {
				return buckets, nil, false
			}
			if b == ':' {
				if colon >= 0 {
					return buckets, nil, false
				}
				colon = pos
			}
			pos++
		}
		if pos == nameStart || colon == nameStart || colon == pos-1 {
			return buckets, nil, false
		}
		fullName := data[nameStart:pos]
		local := fullName
		if colon >= 0 {
			local = data[colon+1 : pos]
		}
		isLayer := false
		isTextObject := false
		isTextCode := false
		isTemplate := false
		enterSkip := false
		switch len(local) {
		case 5:
			if string(local) == "Layer" {
				if layerDepth > 0 || (singleBodyOnly && layerCount > 0) {
					return buckets, nil, false
				}
				layerCount++
				isLayer = true
			} else if len(stack) > 0 && string(local) == "Clips" {
				enterSkip = true
			}
		case 6:
			if len(stack) > 0 && string(local) == "Border" {
				enterSkip = true
			}
		case 7:
			if len(stack) > 0 && (string(local) == "Pattern" || string(local) == "Actions") {
				enterSkip = true
			}
		case 8:
			if string(local) == "TextCode" {
				isTextCode = true
			} else if string(local) == "Template" {
				if !allowTemplates || len(stack) != 1 {
					return buckets, nil, false
				}
				isTemplate = true
			}
		case 9:
			if len(stack) > 0 && string(local) == "FillColor" {
				enterSkip = true
			}
		case 10:
			if len(stack) > 0 && string(local) == "PathObject" {
				enterSkip = true
			} else if len(stack) > 0 && string(local) == "TextObject" {
				isTextObject = true
			}
		case 11:
			if len(stack) > 0 && (string(local) == "CellContent" || string(local) == "StrokeColor" || string(local) == "ImageObject" || string(local) == "CGTransform") {
				enterSkip = true
			}
		case 15:
			if string(local) == "CompositeObject" {
				return buckets, nil, false
			}
		}
		if enterSkip {
			inQuote := byte(0)
			selfClose := false
			for pos < n {
				b := data[pos]
				if inQuote != 0 {
					if b == inQuote {
						inQuote = 0
					}
					pos++
					continue
				}
				if b == '"' || b == '\'' {
					inQuote = b
					pos++
					continue
				}
				if b == '>' {
					selfClose = data[pos-1] == '/'
					pos++
					break
				}
				pos++
			}
			if inQuote != 0 || pos > n {
				return buckets, nil, false
			}
			if !selfClose {
				var ok bool
				pos, ok = skipRawXMLElement(data, pos, fullName)
				if !ok {
					return buckets, nil, false
				}
			}
			i = pos
			continue
		}
		nextBucket := 1
		var tplID, tplZOrder []byte
		selfClose := false
		for {
			for pos < n && isXMLByteSpace(data[pos]) {
				pos++
			}
			if pos >= n {
				return buckets, nil, false
			}
			if data[pos] == '>' {
				pos++
				break
			}
			if data[pos] == '/' {
				if pos+1 >= n || data[pos+1] != '>' {
					return buckets, nil, false
				}
				selfClose = true
				pos += 2
				break
			}
			aStart := pos
			aColon := -1
			for pos < n && !isXMLByteSpace(data[pos]) && data[pos] != '=' {
				b := data[pos]
				if b == '<' || b == '>' || b == '/' || b == '"' || b == '\'' {
					return buckets, nil, false
				}
				if b == ':' {
					aColon = pos
				}
				pos++
			}
			if pos == aStart {
				return buckets, nil, false
			}
			aLocal := data[aStart:pos]
			if aColon >= 0 {
				aLocal = data[aColon+1 : pos]
			}
			for pos < n && isXMLByteSpace(data[pos]) {
				pos++
			}
			if pos >= n || data[pos] != '=' {
				return buckets, nil, false
			}
			pos++
			for pos < n && isXMLByteSpace(data[pos]) {
				pos++
			}
			if pos >= n || (data[pos] != '"' && data[pos] != '\'') {
				return buckets, nil, false
			}
			quote := data[pos]
			pos++
			valStart := pos
			endQ := bytes.IndexByte(data[pos:], quote)
			if endQ < 0 || bytes.IndexByte(data[valStart:valStart+endQ], '<') >= 0 {
				return buckets, nil, false
			}
			aVal := data[valStart : valStart+endQ]
			pos += endQ + 1
			if pos < n && !isXMLByteSpace(data[pos]) && data[pos] != '>' && data[pos] != '/' {
				return buckets, nil, false
			}
			if enterSkip || aColon >= 0 {
				continue
			}
			switch len(aLocal) {
			case 4:
				if isLayer && string(aLocal) == "Type" && len(aVal) > 0 {
					switch string(aVal) {
					case "Body":
						nextBucket = 1
					case "Background":
						if singleBodyOnly {
							return buckets, nil, false
						}
						nextBucket = 0
					case "Foreground":
						if singleBodyOnly {
							return buckets, nil, false
						}
						nextBucket = 2
					default:
						return buckets, nil, false
					}
				}
			case 5:
				if isTextCode && string(aLocal) == "Index" {
					return buckets, nil, false
				}
			case 6:
				if isTemplate && string(aLocal) == "ZOrder" {
					if len(aVal) > 0 && string(aVal) != "Background" && string(aVal) != "Body" && string(aVal) != "Foreground" {
						return buckets, nil, false
					}
					tplZOrder = aVal
				}
			case 7:
				if string(aLocal) == "Visible" && string(aVal) != "true" {
					if isTextObject && string(aVal) == "false" {
						enterSkip = true
					} else {
						return buckets, nil, false
					}
				}
			case 10:
				if isTemplate && string(aLocal) == "TemplateID" {
					if bytes.IndexByte(aVal, '&') >= 0 {
						return buckets, nil, false
					}
					tplID = aVal
				}
			}
		}
		if enterSkip {
			if !selfClose {
				var ok bool
				pos, ok = skipRawXMLElement(data, pos, fullName)
				if !ok {
					return buckets, nil, false
				}
			}
			i = pos
			continue
		}
		if isTemplate {
			if len(tplID) == 0 {
				return buckets, nil, false
			}
			tpls = append(tpls, Template{TemplateID: string(tplID), ZOrder: string(tplZOrder)})
		}
		if !selfClose {
			if inTextCode || len(stack) >= len(stackBuf) {
				return buckets, nil, false
			}
			stack = append(stack, fullName)
			if isTextCode {
				inTextCode = true
				textCodeSegs = 0
				textCodeHasBackslash = false
			}
			if isLayer {
				layerDepth = len(stack)
				curBucket = nextBucket
			}
		} else if len(stack) == 0 {
			rootDone = true
		}
		i = pos
	}
	if !rootDone || len(stack) != 0 {
		return buckets, nil, false
	}
	return buckets, tpls, true
}

// appendNormalizedSearchBytesChecked 单趟扫描UTF-8字节切片执行去空白与大小写折叠，遇U+00A4占位符返回false保守放行
// 入参: dst 目标缓冲, seg 原始UTF-8字节, fold 是否折叠大小写
// 返回: []byte 追加后的缓冲, bool 是否不含U+00A4
func appendNormalizedSearchBytesChecked(dst []byte, seg []byte, fold bool) ([]byte, bool) {
	if containsPlaceholderBytes(seg) {
		return dst, false
	}
	return appendNormalizedSearchBytes(dst, seg, fold), true
}

// appendNormalizedSearchRune 一步完成Unicode去空白与可选大小写折叠并追加至字节缓冲
// 入参: dst 目标缓冲, ch 待处理字符, fold 是否折叠大小写
// 返回: []byte 追加后的缓冲
func appendNormalizedSearchRune(dst []byte, ch rune, fold bool) []byte {
	if ch < utf8.RuneSelf {
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\v' || ch == '\f' {
			return dst
		}
		if fold && ch >= 'a' && ch <= 'z' {
			ch -= 'a' - 'A'
		}
		return append(dst, byte(ch))
	}
	if unicode.IsSpace(ch) {
		return dst
	}
	if fold && !(ch >= 0x4E00 && ch <= 0x9FFF) {
		ch = foldRune(ch)
	}
	return utf8.AppendRune(dst, ch)
}

// appendNormalizedSearchBytes 单趟扫描UTF-8字节切片，一步执行去空白与可选大小写折叠
// 入参: dst 目标缓冲, seg 原始UTF-8字节, fold 是否折叠大小写
// 返回: []byte 追加后的缓冲
func appendNormalizedSearchBytes(dst []byte, seg []byte, fold bool) []byte {
	n := len(seg)
	for i := 0; i < n; {
		b := seg[i]
		if b < utf8.RuneSelf {
			if b != ' ' && b != '\t' && b != '\n' && b != '\r' && b != '\v' && b != '\f' {
				if fold && b >= 'a' && b <= 'z' {
					b -= 'a' - 'A'
				}
				dst = append(dst, b)
			}
			i++
			continue
		}
		r, size := utf8.DecodeRune(seg[i:])
		if !unicode.IsSpace(r) {
			if !fold || (r >= 0x4E00 && r <= 0x9FFF) {
				if r != utf8.RuneError || size == 3 {
					dst = append(dst, seg[i:i+size]...)
				} else {
					dst = utf8.AppendRune(dst, r)
				}
			} else {
				fr := foldRune(r)
				if fr == r && (r != utf8.RuneError || size == 3) {
					dst = append(dst, seg[i:i+size]...)
				} else {
					dst = utf8.AppendRune(dst, fr)
				}
			}
		}
		i += size
	}
	return dst
}

// appendSimpleXMLUnescapedNormalized 解码XML内置实体与数字字符引用并一步归一化追加至字节缓冲，遇未知实体返回false
// 入参: dst 目标缓冲, seg 原始XML文本字节, fold 是否折叠大小写
// 返回: []byte 追加后的缓冲, bool 是否全部解码成功
func appendSimpleXMLUnescapedNormalized(dst []byte, seg []byte, fold bool) ([]byte, bool) {
	i := 0
	n := len(seg)
	for i < n {
		amp := bytes.IndexByte(seg[i:], '&')
		if amp < 0 {
			return appendNormalizedSearchBytesChecked(dst, seg[i:], fold)
		}
		if amp > 0 {
			var ok bool
			dst, ok = appendNormalizedSearchBytesChecked(dst, seg[i:i+amp], fold)
			if !ok {
				return dst, false
			}
		}
		i += amp + 1
		semi := bytes.IndexByte(seg[i:], ';')
		if semi <= 0 {
			return dst, false
		}
		entity := seg[i : i+semi]
		i += semi + 1
		switch string(entity) {
		case "amp":
			dst = append(dst, '&')
		case "lt":
			dst = append(dst, '<')
		case "gt":
			dst = append(dst, '>')
		case "quot":
			dst = append(dst, '"')
		case "apos":
			dst = append(dst, '\'')
		default:
			if entity[0] != '#' || len(entity) < 2 {
				return dst, false
			}
			var code rune
			if entity[1] == 'x' {
				if len(entity) < 3 {
					return dst, false
				}
				for _, c := range entity[2:] {
					code <<= 4
					switch {
					case c >= '0' && c <= '9':
						code |= rune(c - '0')
					case c >= 'a' && c <= 'f':
						code |= rune(c - 'a' + 10)
					case c >= 'A' && c <= 'F':
						code |= rune(c - 'A' + 10)
					default:
						return dst, false
					}
					if code > utf8.MaxRune {
						return dst, false
					}
				}
			} else {
				for _, c := range entity[1:] {
					if c < '0' || c > '9' {
						return dst, false
					}
					code = code*10 + rune(c-'0')
					if code > utf8.MaxRune {
						return dst, false
					}
				}
			}
			if !utf8.ValidRune(code) || code == '\u00a4' || code == '\\' {
				return dst, false
			}
			dst = appendNormalizedSearchRune(dst, code, fold)
		}
	}
	return dst, true
}

// pageTextFingerprint 计算TextRun切片各元素字符串与切片头指针及长度的零分配轻量指纹
// 入参: runs 文本对象切片
// 返回: uint64 元素头组合指纹
func pageTextFingerprint(runs []TextRun) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for i := range runs {
		r := &runs[i]
		h = (h ^ uint64(uintptr(unsafe.Pointer(unsafe.StringData(r.ID))))) * prime64
		h = (h ^ uint64(len(r.ID))) * prime64
		h = (h ^ uint64(uintptr(unsafe.Pointer(unsafe.StringData(r.Text))))) * prime64
		h = (h ^ uint64(len(r.Text))) * prime64
		h = (h ^ uint64(uintptr(unsafe.Pointer(unsafe.SliceData(r.Boxes))))) * prime64
		h = (h ^ uint64(len(r.Boxes))) * prime64
		h = (h ^ uint64(uintptr(unsafe.Pointer(unsafe.SliceData(r.Spans))))) * prime64
		h = (h ^ uint64(len(r.Spans))) * prime64
	}
	return h
}

// containsAnySearchNeedle 检查字节缓冲是否包含任一查询锚点
// 入参: buf 已归一化字节缓冲, needles 非空查询锚点列表
// 返回: bool 是否命中任一锚点
func containsAnySearchNeedle(buf []byte, needles []string) bool {
	if len(buf) == 0 {
		return false
	}
	for _, needle := range needles {
		if bytes.Contains(buf, unsafe.Slice(unsafe.StringData(needle), len(needle))) {
			return true
		}
	}
	return false
}

// precheckWholeWordBytesInJoined 在多TextObject拼接字节流上执行带对象边界容错的保守全词判定，绝不产生假阴性
// 入参: joined 拼接字节串, target 查询目标串, boundaries 对象边界字节偏移递增表
// 返回: bool 是否存在任一满足全词边界的匹配
func precheckWholeWordBytesInJoined(joined string, target string, boundaries []int) bool {
	if target == "" {
		return false
	}
	firstRune, _ := utf8.DecodeRuneInString(target)
	lastRune, _ := utf8.DecodeLastRuneInString(target)
	needLeft := isSearchWordRune(firstRune)
	needRight := isSearchWordRune(lastRune)
	isBoundary := func(pos int) bool {
		idx := sort.SearchInts(boundaries, pos)
		return idx < len(boundaries) && boundaries[idx] == pos
	}
	for offset := 0; offset <= len(joined)-len(target); {
		found := strings.Index(joined[offset:], target)
		if found < 0 {
			return false
		}
		start := offset + found
		end := start + len(target)
		leftOK := !needLeft || start == 0 || isBoundary(start)
		if !leftOK {
			prev, _ := utf8.DecodeLastRuneInString(joined[:start])
			leftOK = !isSearchWordRune(prev)
		}
		rightOK := !needRight || end == len(joined) || isBoundary(end)
		if !rightOK {
			next, _ := utf8.DecodeRuneInString(joined[end:])
			rightOK = !isSearchWordRune(next)
		}
		if leftOK && rightOK {
			return true
		}
		_, w := utf8.DecodeRuneInString(joined[start:])
		if w <= 0 {
			return false
		}
		offset = start + w
	}
	return false
}

// matchWholeWordRegexInSlice 在单个独立文本切片上执行无锚点正则的全词判定
// 入参: seg 单个文本对象切片, re 预编译无边界断言正则
// 返回: bool 是否存在满足全词边界的正则匹配
func matchWholeWordRegexInSlice(seg string, re *regexp.Regexp) bool {
	for offset := 0; offset < len(seg); {
		loc := re.FindStringIndex(seg[offset:])
		if loc == nil {
			return false
		}
		start := offset + loc[0]
		end := offset + loc[1]
		if start == end {
			_, w := utf8.DecodeRuneInString(seg[start:])
			if w <= 0 {
				return false
			}
			offset = start + w
			continue
		}
		firstRune, _ := utf8.DecodeRuneInString(seg[start:end])
		lastRune, _ := utf8.DecodeLastRuneInString(seg[start:end])
		leftOK := !isSearchWordRune(firstRune) || start == 0
		if !leftOK {
			prev, _ := utf8.DecodeLastRuneInString(seg[:start])
			leftOK = !isSearchWordRune(prev)
		}
		rightOK := !isSearchWordRune(lastRune) || end == len(seg)
		if !rightOK {
			next, _ := utf8.DecodeRuneInString(seg[end:])
			rightOK = !isSearchWordRune(next)
		}
		if leftOK && rightOK {
			return true
		}
		_, w := utf8.DecodeRuneInString(seg[start:])
		if w <= 0 {
			return false
		}
		offset = start + w
	}
	return false
}

// precheckWholeWordRegexInJoined 先按单个TextObject文本切片逐个匹配全词正则，再校验跨对象拼接全词匹配，彻底消灭贪婪吞并假阴性
// 入参: joined 拼接原文串, re 预编译无边界断言正则, boundaries 对象边界字节偏移递增表
// 返回: bool 是否存在任一满足全词边界的正则匹配
func precheckWholeWordRegexInJoined(joined string, re *regexp.Regexp, boundaries []int) bool {
	prev := 0
	segCount := 0
	for _, b := range boundaries {
		if b <= prev || b > len(joined) {
			continue
		}
		segCount++
		if matchWholeWordRegexInSlice(joined[prev:b], re) {
			return true
		}
		prev = b
	}
	if prev < len(joined) {
		segCount++
		if matchWholeWordRegexInSlice(joined[prev:], re) {
			return true
		}
	}
	if segCount <= 1 {
		return false
	}
	isBoundary := func(pos int) bool {
		idx := sort.SearchInts(boundaries, pos)
		return idx < len(boundaries) && boundaries[idx] == pos
	}
	for offset := 0; offset < len(joined); {
		loc := re.FindStringIndex(joined[offset:])
		if loc == nil {
			return false
		}
		start := offset + loc[0]
		end := offset + loc[1]
		if start == end {
			_, w := utf8.DecodeRuneInString(joined[start:])
			if w <= 0 {
				return false
			}
			offset = start + w
			continue
		}
		firstRune, _ := utf8.DecodeRuneInString(joined[start:end])
		lastRune, _ := utf8.DecodeLastRuneInString(joined[start:end])
		leftOK := !isSearchWordRune(firstRune) || start == 0 || isBoundary(start)
		if !leftOK {
			prevR, _ := utf8.DecodeLastRuneInString(joined[:start])
			leftOK = !isSearchWordRune(prevR)
		}
		rightOK := !isSearchWordRune(lastRune) || end == len(joined) || isBoundary(end)
		if !rightOK {
			nextR, _ := utf8.DecodeRuneInString(joined[end:])
			rightOK = !isSearchWordRune(nextR)
		}
		if leftOK && rightOK {
			return true
		}
		if leftOK && !rightOK {
			for bi := sort.SearchInts(boundaries, start+1); bi < len(boundaries) && boundaries[bi] < end; bi++ {
				if matchWholeWordRegexInSlice(joined[start:boundaries[bi]], re) {
					return true
				}
			}
		}
		_, w := utf8.DecodeRuneInString(joined[start:])
		if w <= 0 {
			return false
		}
		offset = start + w
	}
	return false
}

// clearOnPathCaseChange 标记模板预筛缓存受包路径大小写兼容模式影响
func (searchTemplateCacheKey) clearOnPathCaseChange() {}

// searchTemplatePrechecks 获取派生渲染器共享的模板页预筛文本单飞缓存
// 返回: *renderCache[searchTemplateKey, searchTemplateEntry] 共享预筛缓存
func (r *Renderer) searchTemplatePrechecks() *renderCache[searchTemplateKey, searchTemplateEntry] {
	return sharedBackendCache[searchTemplateKey, searchTemplateEntry](r, searchTemplateCacheKey{}, 4<<20)
}

// PageText 提取页面及启用注释的原文，复用当前编译器的字体和几何语义
// 入参: page 页面内容
// 返回: *PageText 页面文字, error 错误信息
func (r *Renderer) PageText(page *PageContent) (*PageText, error) {
	return r.PageTextContext(context.Background(), page)
}

// PageTextContext 提取页面原文及字形位置，取消时不返回部分结果
// 入参: ctx 取消Context，nil使用后台Context, page 页面内容
// 返回: *PageText 页面文字, error 提取或取消错误
func (r *Renderer) PageTextContext(ctx context.Context, page *PageContent) (*PageText, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.backends.Compiler == nil {
		return nil, fmt.Errorf("%w: page text", ErrBackendUnavailable)
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	text, err := r.backends.Compiler.PageText(ctx, r, page)
	if canceled := ctx.Err(); canceled != nil {
		return nil, canceled
	}
	return text, err
}

// PageTextByIndex 按页面索引提取文字，避免解析独立路径和图片图元
// 入参: index 页面索引，从0开始
// 返回: *PageText 页面文字, error 错误信息
func (r *Renderer) PageTextByIndex(index int) (*PageText, error) {
	return r.PageTextByIndexContext(context.Background(), index)
}

// PageTextByIndexContext 按索引读取页面并提取文字，读取和页内计算均响应取消
// 入参: ctx 取消Context，nil使用后台Context, index 页面索引，从0开始
// 返回: *PageText 页面文字, error 读取、提取或取消错误
func (r *Renderer) PageTextByIndexContext(ctx context.Context, index int) (*PageText, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	doc, err := r.reader.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	if index < 0 || index >= len(doc.Pages.Page) {
		return nil, fmt.Errorf("page index %d out of range", index)
	}
	page, err := r.reader.readPageContent(ctx, doc.Pages.Page[index], true, false)
	if err != nil {
		return nil, err
	}
	return r.PageTextContext(ctx, page)
}

// SearchText 逐页搜索原文并立即返回匹配，不保留整本文字或识别图像
// 入参: ctx 取消Context，页面读取、文字提取及匹配时检查, query 搜索文字, visit 零基页码和匹配访问函数, indices 页码，省略则全部，按原页序去重
// 返回: error 页面提取、取消或访问错误
func (r *Renderer) SearchText(ctx context.Context, query string, visit func(int, TextMatch) error, indices ...int) error {
	return r.SearchTextWithOptions(ctx, query, SearchOptions{}, visit, indices...)
}

// SearchTextWithOptions 按指定选项逐页搜索原文并立即返回匹配，不保留整本文字或识别图像
// 入参: ctx 取消Context, query 搜索文字, options 搜索选项, visit 零基页码和匹配访问函数, indices 页码，省略则全部，按原页序去重
// 返回: error 正则、页面提取、取消或访问错误
func (r *Renderer) SearchTextWithOptions(ctx context.Context, query string, options SearchOptions, visit func(int, TextMatch) error, indices ...int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	compiled, err := compileSearchQuery(query, options)
	if err != nil || compiled == nil {
		return err
	}
	doc, err := r.reader.docStructureContext(ctx)
	if err != nil {
		return err
	}
	if r.renderAnnotations && r.reader.HasAnnotations() {
		if err := r.reader.ensureAnnotationIndexContext(ctx); err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
	}
	indices, err = exportPageIndices(len(doc.Pages.Page), indices)
	if err != nil {
		return err
	}
	if len(indices) >= 4 {
		workers := min(runtime.GOMAXPROCS(0), 8, len(indices)/2)
		if workers < 2 && len(indices) >= 4 && runtime.GOMAXPROCS(0) >= 2 {
			workers = 2
		}
		if shared := r.runtime(); shared != nil && shared.options.Parallelism > 0 && shared.options.Parallelism < workers {
			workers = shared.options.Parallelism
		}
		if workers > 1 {
			return r.searchTextParallel(ctx, doc.Pages.Page, indices, compiled, workers, visit)
		}
	}
	for _, index := range indices {
		if err := ctx.Err(); err != nil {
			return err
		}
		text, matched, err := r.searchPageTextByIndexContext(ctx, doc.Pages.Page[index], compiled)
		if err != nil {
			return fmt.Errorf("failed to search page %d: %w", index+1, err)
		}
		if !matched || text == nil {
			continue
		}
		if err := text.searchCompiledDirect(ctx, compiled, func(match TextMatch) error { return visit(index, match) }); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// forkTextReadOnly 创建轻量只读文本渲染器副本，共享底层字体、字形轮廓与模板缓存并跳过无关渲染后端状态拷贝
// 入参: ctx 取消Context
// 返回: *Renderer 轻量只读文本渲染器, error 准备或取消错误
func (r *Renderer) forkTextReadOnly(ctx context.Context) (*Renderer, error) {
	if r == nil || r.reader == nil {
		return nil, fmt.Errorf("renderer is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reader, err := r.reader.Fork(ctx)
	if err != nil {
		return nil, err
	}
	next := newForkedRenderer(r, reader, true)
	composites := r.compositeGraphicUnits
	if r.hasBaseScope {
		composites = r.scopedComposites
	}
	if len(composites) > 0 && !sameMapPointer(next.compositeGraphicUnits, composites) {
		merged := make(map[string]*CompositeGraphicUnit, len(next.compositeGraphicUnits)+len(composites))
		maps.Copy(merged, next.compositeGraphicUnits)
		maps.Copy(merged, composites)
		next.compositeGraphicUnits = merged
		reader.compositeGraphicUnitCache = merged
	}
	next.ownsReader = true
	next.rasterDisabled = true
	next.textContentOnly = r.textContentOnly
	next.glyphOutlines = r.glyphOutlines
	clear(next.outputPassword)
	next.outputPassword = nil
	return next, nil
}

// searchTextParallel 使用有限工作Goroutine并发预筛和提取多页文字，严格按页序回调并响应取消
// 入参: ctx 取消Context, pages 页面列表, indices 待搜页码, compiled 预编译查询条件, workers 工作Goroutine数, visit 匹配访问函数
// 返回: error 提取、取消或访问错误
func (r *Renderer) searchTextParallel(ctx context.Context, pages []Page, indices []int, compiled *compiledSearchQuery, workers int, visit func(int, TextMatch) error) error {
	searchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	clones := make([]*Renderer, 0, workers)
	defer func() {
		for _, clone := range clones {
			if clone != nil && clone.reader != nil {
				_ = clone.reader.Close()
			}
		}
	}()
	for range workers {
		forked, err := r.forkTextReadOnly(searchCtx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			for _, index := range indices {
				if err := ctx.Err(); err != nil {
					return err
				}
				text, matched, err := r.searchPageTextByIndexContext(ctx, pages[index], compiled)
				if err != nil {
					return fmt.Errorf("failed to search page %d: %w", index+1, err)
				}
				if !matched || text == nil {
					continue
				}
				if err := text.searchCompiledDirect(ctx, compiled, func(match TextMatch) error { return visit(index, match) }); err != nil {
					return err
				}
			}
			return ctx.Err()
		}
		clones = append(clones, forked)
	}
	window := min(len(indices), workers*2)
	jobs := make(chan searchPageJob, window)
	slots := make([]chan searchPageResult, window)
	for i := range slots {
		slots[i] = make(chan searchPageResult, 1)
	}
	preserveNewlines := compiled.options.Regex || strings.Contains(compiled.raw, "\n")
	queryHasSpace := !compiled.options.Regex && strings.ContainsRune(compiled.raw, ' ')
	var wg sync.WaitGroup
	for _, worker := range clones {
		wg.Add(1)
		go func(renderer *Renderer) {
			defer wg.Done()
			for job := range jobs {
				if err := searchCtx.Err(); err != nil {
					slots[job.pos%window] <- searchPageResult{index: job.index, err: err}
					continue
				}
				text, matched, err := renderer.searchPageTextByIndexContext(searchCtx, pages[job.index], compiled)
				var searchIndex *TextSearchIndex
				if err == nil && matched && text != nil {
					searchIndex, err = text.searchIndex(searchCtx)
					if err == nil && compiled.options.CrossLine {
						_ = searchIndex.crossLineStreamCached(preserveNewlines, queryHasSpace)
					}
				}
				slots[job.pos%window] <- searchPageResult{index: job.index, searchIndex: searchIndex, err: err}
			}
		}(worker)
	}
	nextSend := 0
	for nextSend < window {
		jobs <- searchPageJob{pos: nextSend, index: indices[nextSend]}
		nextSend++
	}
	var firstErr error
	for nextRecv := 0; nextRecv < len(indices); nextRecv++ {
		res := <-slots[nextRecv%window]
		if firstErr == nil {
			if res.err != nil {
				if ctx.Err() != nil {
					firstErr = ctx.Err()
				} else {
					firstErr = fmt.Errorf("failed to search page %d: %w", res.index+1, res.err)
				}
				cancel()
			} else if res.searchIndex != nil {
				if err := res.searchIndex.searchCompiled(searchCtx, compiled, func(match TextMatch) error {
					return visit(res.index, match)
				}); err != nil {
					firstErr = err
					cancel()
				}
			}
		}
		if firstErr == nil && nextSend < len(indices) {
			jobs <- searchPageJob{pos: nextSend, index: indices[nextSend]}
			nextSend++
		} else if nextRecv+1 >= nextSend {
			break
		}
	}
	cancel()
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

// searchPageTextByIndexContext 先通过原始字节及零字体纯文本预筛未命中页且不污染渲染缓存，仅对候选页计算几何包围盒
// 入参: ctx 取消Context, pageRef 页面引用, compiled 预编译查询条件
// 返回: *PageText 页面文本, bool 是否可能命中, error 读取或计算错误
func (r *Renderer) searchPageTextByIndexContext(ctx context.Context, pageRef Page, compiled *compiledSearchQuery) (*PageText, bool, error) {
	var rawData []byte
	var rawRelease func()
	defer func() {
		if rawRelease != nil {
			rawRelease()
		}
	}()
	var singleNeedle [1]string
	var needles []string
	fold := false
	if compiled != nil {
		if !compiled.options.Regex && compiled.compact != "" {
			singleNeedle[0] = compiled.compact
			needles = singleNeedle[:]
			fold = !compiled.options.CaseSensitive
		} else if compiled.options.Regex && compiled.prefix != "" {
			singleNeedle[0] = compiled.prefix
			needles = singleNeedle[:]
			fold = compiled.prefixFolded
		} else if compiled.options.Regex && len(compiled.anyOf) > 0 {
			needles = compiled.anyOf
			fold = compiled.anyOfFolded
		}
		if len(needles) > 0 {
			mayMatch, data, release, err := r.precheckRawPageTextNeedlesContext(ctx, pageRef, needles, fold)
			if err != nil {
				return nil, false, err
			}
			if !mayMatch {
				return nil, false, ctx.Err()
			}
			rawData = data
			rawRelease = release
		}
	}
	var page *PageContent
	var pageRelease func()
	var err error
	if rawData != nil {
		page, pageRelease, err = searchDecodePageFromRawPooled(ctx, r.reader, pageRef, rawData)
		if rawRelease != nil {
			rawRelease()
			rawRelease = nil
		}
	} else {
		page, pageRelease, err = r.reader.readPageContentUncachedPooled(ctx, pageRef, true)
	}
	if err != nil {
		return nil, false, err
	}
	if pageRelease != nil {
		defer pageRelease()
	}
	if compiled != nil {
		if mayMatch := r.precheckPlainPageTextCompiled(ctx, page, compiled, needles, fold); !mayMatch {
			return nil, false, ctx.Err()
		}
	}
	text, err := r.PageTextContext(ctx, page)
	if err != nil {
		return nil, false, err
	}
	return text, true, nil
}

// precheckRawPageTextNeedlesContext 零反射提取常规页面TextCode原始字节并匹配单个或析取查询锚点集合
// 入参: ctx 取消Context, pageRef 页面引用, needles 已规范化的查询锚点列表, fold 是否忽略大小写折叠
// 返回: bool 是否可能命中, []byte 移交的已解压字节, func() 释放回调, error 读取或取消错误
func (r *Renderer) precheckRawPageTextNeedlesContext(ctx context.Context, pageRef Page, needles []string, fold bool) (bool, []byte, func(), error) {
	if r == nil || r.reader == nil {
		return true, nil, nil, nil
	}
	if r.renderAnnotations && r.reader.HasAnnotations() {
		if err := r.reader.ensureAnnotationIndexContext(ctx); err != nil {
			if ctx.Err() != nil {
				return false, nil, nil, ctx.Err()
			}
			return true, nil, nil, nil
		}
		if readerMayHavePageAnnotations(r.reader, pageRef.ID) && readerPageAnnotationsMayHaveText(ctx, r.reader, pageRef.ID) {
			return true, nil, nil, nil
		}
	}
	pagePath := r.reader.ResPath(pageRef.BaseLoc)
	cleanPath := r.reader.resolvePackagePath(pagePath)
	if r.reader.currentMemPages()[cleanPath] != nil {
		return true, nil, nil, nil
	}
	data, release, err := r.reader.readFileViewPooledContext(ctx, pagePath)
	if err != nil {
		return false, nil, nil, err
	}
	mayMatch := r.precheckRawPageTextNeedlesWithTemplates(ctx, data, needles, fold)
	if !mayMatch || ctx.Err() != nil {
		release()
		return mayMatch, nil, nil, ctx.Err()
	}
	return true, data, release, nil
}

// loadTemplatePrecheckText 单飞读取并缓存模板页按Background/Body/Foreground顺序归一化后的预筛文本
// 入参: ctx 取消Context, templateID 模板标识, fold 是否大小写折叠
// 返回: searchTemplateEntry 预筛文本与可信标志, error 取消或缓存错误
func (r *Renderer) loadTemplatePrecheckText(ctx context.Context, templateID string, fold bool) (searchTemplateEntry, error) {
	if r == nil || r.reader == nil {
		return searchTemplateEntry{ok: false}, nil
	}
	if r.reader.doc == nil && r.reader.ofd != nil {
		if _, err := r.reader.docStructureContext(ctx); err != nil {
			return searchTemplateEntry{ok: false}, err
		}
	}
	var loc string
	found := false
	for _, tpl := range r.reader.currentTemplates() {
		if sameResourceID(tpl.ID, templateID) {
			loc = tpl.BaseLoc
			found = true
			break
		}
	}
	if !found || loc == "" {
		return searchTemplateEntry{ok: true}, nil
	}
	fullPath := r.reader.ResPath(loc)
	cleanPath := r.reader.resolvePackagePath(fullPath)
	if r.reader.currentMemPages()[cleanPath] != nil {
		return searchTemplateEntry{ok: false}, nil
	}
	canonicalID := editorResourceID(templateID)
	if canonicalID == "" {
		canonicalID = templateID
	}
	pathKey := cleanPath
	if pathKey == "" {
		pathKey = fullPath
	}
	key := searchTemplateKey{templateID: canonicalID, path: pathKey, overwriteRev: r.reader.liveOverwriteRev(), fold: fold}
	return r.searchTemplatePrechecks().load(ctx, key, func() (searchTemplateEntry, int, error) {
		raw, release, err := r.reader.readFileViewPooledContext(ctx, fullPath)
		if err != nil {
			if ctx.Err() != nil {
				return searchTemplateEntry{}, 0, ctx.Err()
			}
			return searchTemplateEntry{ok: false}, 64, nil
		}
		var b0Stack [512]byte
		var b2Stack [512]byte
		bodyPtr := searchPrecheckBufPool.Get().(*[]byte)
		buckets := [3][]byte{b0Stack[:0], (*bodyPtr)[:0], b2Stack[:0]}
		var subTpls []Template
		var ok bool
		buckets, subTpls, ok = scanRawPageTextBuckets(raw, fold, true, false, buckets)
		release()
		defer func() {
			if cap(buckets[1]) <= 256<<10 {
				*bodyPtr = buckets[1][:0]
				searchPrecheckBufPool.Put(bodyPtr)
			}
		}()
		if !ok || len(subTpls) > 0 {
			return searchTemplateEntry{ok: false}, 64, nil
		}
		total := len(buckets[0]) + len(buckets[1]) + len(buckets[2])
		if total == 0 {
			return searchTemplateEntry{ok: true}, 64, nil
		}
		out := make([]byte, 0, total)
		out = append(out, buckets[0]...)
		out = append(out, buckets[1]...)
		out = append(out, buckets[2]...)
		return searchTemplateEntry{text: out, ok: true}, len(out) + 64, nil
	})
}

// precheckRawPageTextWithTemplates 支持多Layer按Type三桶收集与单飞模板文本按ZOrder安全归并的页面快速预筛
// 入参: ctx 取消Context, data 页面XML原文, needle 已规范化查询锚点, fold 是否折叠大小写
// 返回: bool 是否可能命中或需保守放行
func (r *Renderer) precheckRawPageTextWithTemplates(ctx context.Context, data []byte, needle string, fold bool) bool {
	needles := [1]string{needle}
	return r.precheckRawPageTextNeedlesWithTemplates(ctx, data, needles[:], fold)
}

// precheckRawPageTextNeedlesWithTemplates 支持多Layer按Type三桶收集与模板归并的单锚点及析取锚点快速预筛
// 入参: ctx 取消Context, data 页面XML原文, needles 查询锚点列表, fold 是否折叠大小写
// 返回: bool 是否可能命中或需保守放行
func (r *Renderer) precheckRawPageTextNeedlesWithTemplates(ctx context.Context, data []byte, needles []string, fold bool) bool {
	if r.printing && (r.printContents == "annotations" || r.printContents == "forms") {
		return true
	}
	var b0Stack [512]byte
	var b2Stack [512]byte
	bodyPtr := searchPrecheckBufPool.Get().(*[]byte)
	buckets := [3][]byte{b0Stack[:0], (*bodyPtr)[:0], b2Stack[:0]}
	var tpls []Template
	var ok bool
	buckets, tpls, ok = scanRawPageTextBuckets(data, fold, true, false, buckets)
	defer func() {
		if cap(buckets[1]) <= 256<<10 {
			*bodyPtr = buckets[1][:0]
			searchPrecheckBufPool.Put(bodyPtr)
		}
	}()
	if !ok {
		return true
	}
	if len(tpls) == 0 && len(buckets[0]) == 0 && len(buckets[2]) == 0 {
		return containsAnySearchNeedle(buckets[1], needles)
	}
	var tplEntriesStack [4]searchTemplateEntry
	var tplOrdersStack [4]int
	tplEntries := tplEntriesStack[:0]
	tplOrders := tplOrdersStack[:0]
	totalLen := len(buckets[0]) + len(buckets[1]) + len(buckets[2])
	for _, ref := range tpls {
		entry, err := r.loadTemplatePrecheckText(ctx, ref.TemplateID, fold)
		if err != nil || !entry.ok {
			return true
		}
		tplEntries = append(tplEntries, entry)
		tplOrders = append(tplOrders, r.templateOrder(ref))
		totalLen += len(entry.text)
	}
	if totalLen == 0 {
		return false
	}
	mergedPtr := searchPrecheckBufPool.Get().(*[]byte)
	merged := (*mergedPtr)[:0]
	if cap(merged) < totalLen {
		merged = make([]byte, 0, totalLen)
	}
	for order := range 3 {
		for ti, ord := range tplOrders {
			if ord == order && len(tplEntries[ti].text) > 0 {
				merged = append(merged, tplEntries[ti].text...)
			}
		}
		if len(buckets[order]) > 0 {
			merged = append(merged, buckets[order]...)
		}
	}
	matched := containsAnySearchNeedle(merged, needles)
	if cap(merged) <= 256<<10 {
		*mergedPtr = merged[:0]
		searchPrecheckBufPool.Put(mergedPtr)
	}
	return matched
}

// walkFastPlainPageTextObjects 按绘制顺序遍历页面可见文本对象，供零字体纯文本预筛安全剪枝
// 入参: ctx 取消Context, page 页面内容, emit 逐TextObject回调(返回false中止并返回不完整)
// 返回: bool 是否可安全完成零字体预筛
func (r *Renderer) walkFastPlainPageTextObjects(ctx context.Context, page *PageContent, emit func(*TextObject) bool) bool {
	if page == nil || r == nil || r.reader == nil {
		return false
	}
	if r.reader.doc == nil && r.reader.ofd != nil {
		if _, err := r.reader.docStructureContext(ctx); err != nil {
			return false
		}
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	defer r.bindPageResources(page)()
	var visitedUnits map[*CompositeGraphicUnit]bool
	var collectObj func(GraphicObject) bool
	collectObj = func(obj GraphicObject) bool {
		if ctx.Err() != nil {
			return false
		}
		switch obj.Type {
		case "TextObject", "Text":
			t := obj.TextObject
			if t.Visible != nil && !*t.Visible {
				return true
			}
			return emit(t)
		case "CompositeObject":
			c := obj.CompositeObject
			if c.Visible != nil && !*c.Visible {
				return true
			}
			if c.ResourceID != "" {
				unit := r.compositeDefinition(c.ResourceID)
				if unit != nil {
					if visitedUnits != nil && visitedUnits[unit] {
						return false
					}
					if visitedUnits == nil {
						visitedUnits = make(map[*CompositeGraphicUnit]bool, 4)
					}
					visitedUnits[unit] = true
					for child := range unit.objects() {
						if !collectObj(child) {
							delete(visitedUnits, unit)
							return false
						}
					}
					delete(visitedUnits, unit)
				}
			}
		}
		return true
	}
	collectLayers := func(layers []Layer, order int) bool {
		for _, layer := range layers {
			if layerOrder(layer.Type) != order {
				continue
			}
			for obj := range (PatternContent{Objects: layer.Objects, TextObject: layer.TextObject, PathObject: layer.PathObject, ImageObject: layer.ImageObject, CompositeObject: layer.CompositeObject, PageBlock: layer.PageBlock}).objects() {
				if !collectObj(obj) {
					return false
				}
			}
		}
		return true
	}
	var collectTemplate func(tplID string, tplPage *PageContent, seen map[string]bool) bool
	collectTemplate = func(tplID string, tplPage *PageContent, seen map[string]bool) bool {
		restoreTpl := r.bindParsedResources(tplPage.pageResources)
		for tplOrder := range 3 {
			if len(tplPage.Template) > 0 {
				if seen == nil {
					seen = map[string]bool{templateStateKey(tplID): true}
				}
				for _, subRef := range tplPage.Template {
					if r.templateOrder(subRef) != tplOrder {
						continue
					}
					subKey := templateStateKey(subRef.TemplateID)
					if subKey == "" || seen[subKey] {
						continue
					}
					subPage := r.loadTemplate(subRef.TemplateID)
					if subPage == nil {
						if ctx.Err() != nil {
							restoreTpl()
							return false
						}
						continue
					}
					seen[subKey] = true
					ok := collectTemplate(subRef.TemplateID, subPage, seen)
					delete(seen, subKey)
					if !ok {
						restoreTpl()
						return false
					}
				}
			}
			if !collectLayers(tplPage.Content.Layer, tplOrder) {
				restoreTpl()
				return false
			}
		}
		restoreTpl()
		return true
	}
	for order := range 3 {
		if r.printing && (r.printContents == "annotations" || r.printContents == "forms") {
			break
		}
		if r.reader.doc != nil {
			for _, ref := range page.Template {
				if r.templateOrder(ref) != order {
					continue
				}
				tplPage := r.loadTemplate(ref.TemplateID)
				if tplPage == nil {
					if ctx.Err() != nil {
						return false
					}
					continue
				}
				if !collectTemplate(ref.TemplateID, tplPage, nil) {
					return false
				}
			}
		}
		if !collectLayers(page.Content.Layer, order) {
			return false
		}
	}
	if r.renderAnnotations {
		annots, err := r.reader.pageAnnotationsContext(ctx, page.ID)
		if err != nil {
			return false
		}
		for i := range annots {
			annot := annots[i]
			if r.printing && annot.Print != nil && !*annot.Print {
				continue
			}
			if r.printing && (r.printContents == "document" && annot.Subtype != "Widget" || r.printContents == "forms" && annot.Subtype != "Widget" || r.printContents == "annotations" && annot.Subtype == "Widget") {
				continue
			}
			if r.printing && annot.Print == nil && annot.Parameters != nil {
				for _, parameter := range annot.Parameters.Parameter {
					if parameter.Name == "PDF.Printable" && (parameter.Value == "true" || parameter.Value == "false") {
						visible := parameter.Value == "true"
						annot.Visible = &visible
						break
					}
				}
			}
			if annot.Visible != nil && !*annot.Visible {
				continue
			}
			for obj := range annot.Appearance.objects() {
				if !collectObj(*obj) {
					return false
				}
			}
		}
	}
	return true
}

// walkFastPlainPageText 按实际绘制顺序遍历页面可读TextCode原文字串，仅对索引字形等复杂情形返回false
// 入参: ctx 取消Context, page 页面内容, emit 逐TextCode文本回调
// 返回: bool 是否可安全预筛
func (r *Renderer) walkFastPlainPageText(ctx context.Context, page *PageContent, emit func(string)) bool {
	return r.walkFastPlainPageTextObjects(ctx, page, func(t *TextObject) bool {
		for _, tc := range t.TextCode {
			if tc.Index != "" {
				return false
			}
			if tc.Value == "" {
				continue
			}
			emit(tc.Value)
		}
		return true
	})
}

// precheckPlainPageTextCompiled 零字体二阶段精确纯文本剪枝，彻底跳过未命中页的positionText与逐字坐标展开
// 入参: ctx 取消Context, page 已解码只读页面内容, compiled 预编译查询条件, needles 紧凑锚点列表, fold 紧凑锚点是否折叠
// 返回: bool 是否可能命中(返回false保证100%无假阴性)
func (r *Renderer) precheckPlainPageTextCompiled(ctx context.Context, page *PageContent, compiled *compiledSearchQuery, needles []string, fold bool) bool {
	compactPtr := searchPrecheckBufPool.Get().(*[]byte)
	compactBuf := (*compactPtr)[:0]
	defer func() {
		if cap(compactBuf) <= 256<<10 {
			*compactPtr = compactBuf[:0]
			searchPrecheckBufPool.Put(compactPtr)
		}
	}()
	needJoined := !compiled.options.CrossLine && (!compiled.options.Regex || compiled.reNoBoundary) ||
		(!compiled.options.Regex && compiled.options.CrossLine && !strings.ContainsAny(compiled.target, " \t\r\n"))
	joinedFold := !compiled.options.Regex && !compiled.options.CaseSensitive
	var joinedPtr *[]byte
	var joinedBuf []byte
	var boundaryStack [128]int
	boundaries := boundaryStack[:0]
	if needJoined {
		joinedPtr = searchPrecheckBufPool.Get().(*[]byte)
		joinedBuf = (*joinedPtr)[:0]
		defer func() {
			if cap(joinedBuf) <= 256<<10 {
				*joinedPtr = joinedBuf[:0]
				searchPrecheckBufPool.Put(joinedPtr)
			}
		}()
	}
	hasText := false
	hasClipOrZeroBox := false
	hasMultiTextCodeRisk := false
	multiTextCodeSensitive := needJoined && (compiled.options.Regex || compiled.options.WholeWord || strings.IndexFunc(compiled.target, unicode.IsSpace) >= 0)
	complete := r.walkFastPlainPageTextObjects(ctx, page, func(t *TextObject) bool {
		if len(t.TextCode) == 0 {
			return true
		}
		if multiTextCodeSensitive && len(t.TextCode) > 1 {
			hasMultiTextCodeRisk = true
		}
		objHasText := false
		for _, tc := range t.TextCode {
			if tc.Index != "" {
				return false
			}
			val := tc.Value
			if val == "" {
				continue
			}
			if strings.ContainsAny(val, "\r\n") {
				val = strings.TrimSpace(val)
			}
			if val == "" {
				continue
			}
			objHasText = true
			if !strings.Contains(val, "\\") {
				rawBytes := unsafe.Slice(unsafe.StringData(val), len(val))
				if containsPlaceholderBytes(rawBytes) {
					return false
				}
				if len(needles) > 0 {
					compactBuf = appendNormalizedSearchBytes(compactBuf, rawBytes, fold)
				}
				if needJoined {
					if joinedFold {
						for _, ch := range val {
							joinedBuf = utf8.AppendRune(joinedBuf, foldRune(ch))
						}
					} else {
						joinedBuf = append(joinedBuf, rawBytes...)
					}
				}
				continue
			}
			hasPlaceholder := false
			forEachTextCodeRune(val, func(ch rune) {
				if ch == '\u00a4' {
					hasPlaceholder = true
					return
				}
				if len(needles) > 0 {
					compactBuf = appendNormalizedSearchRune(compactBuf, ch, fold)
				}
				if needJoined {
					if joinedFold {
						ch = foldRune(ch)
					}
					joinedBuf = utf8.AppendRune(joinedBuf, ch)
				}
			})
			if hasPlaceholder {
				return false
			}
		}
		if objHasText {
			hasText = true
			if t.Clips != nil && len(t.Clips.Clip) > 0 {
				hasClipOrZeroBox = true
			} else if t.Boundary != "" && boxHasNonPositiveSizeBytes(unsafe.Slice(unsafe.StringData(t.Boundary), len(t.Boundary))) {
				hasClipOrZeroBox = true
			}
			if needJoined && compiled.options.WholeWord {
				boundaries = append(boundaries, len(joinedBuf))
			}
		}
		return true
	})
	if !complete {
		return true
	}
	if !hasText {
		return false
	}
	if len(needles) > 0 && !containsAnySearchNeedle(compactBuf, needles) {
		return false
	}
	if !needJoined || hasClipOrZeroBox || hasMultiTextCodeRisk {
		return true
	}
	joined := unsafe.String(unsafe.SliceData(joinedBuf), len(joinedBuf))
	if !compiled.options.Regex {
		if compiled.options.WholeWord {
			return precheckWholeWordBytesInJoined(joined, compiled.target, boundaries)
		}
		return strings.Contains(joined, compiled.target)
	}
	if compiled.options.WholeWord {
		return precheckWholeWordRegexInJoined(joined, compiled.re, boundaries)
	}
	return compiled.re.MatchString(joined)
}

// matchFastPlainPageText 零rune分配流式归一化页面文本并检查是否包含紧凑查询锚点
// 入参: ctx 取消Context, page 页面内容, needle 紧凑查询锚点, fold 是否折叠大小写
// 返回: bool 是否命中锚点, bool 是否可安全预筛
func (r *Renderer) matchFastPlainPageText(ctx context.Context, page *PageContent, needle string, fold bool) (bool, bool) {
	bufPtr := searchPrecheckBufPool.Get().(*[]byte)
	buf := (*bufPtr)[:0]
	defer func() {
		if cap(buf) <= 256<<10 {
			*bufPtr = buf[:0]
			searchPrecheckBufPool.Put(bufPtr)
		}
	}()
	hasPlaceholder := false
	complete := r.walkFastPlainPageText(ctx, page, func(val string) {
		if hasPlaceholder {
			return
		}
		if strings.ContainsAny(val, "\r\n") {
			val = strings.TrimSpace(val)
		}
		if !strings.Contains(val, "\\") {
			rawBytes := unsafe.Slice(unsafe.StringData(val), len(val))
			if containsPlaceholderBytes(rawBytes) {
				hasPlaceholder = true
				return
			}
			buf = appendNormalizedSearchBytes(buf, rawBytes, fold)
			return
		}
		forEachTextCodeRune(val, func(ch rune) {
			if ch == '\u00a4' {
				hasPlaceholder = true
				return
			}
			buf = appendNormalizedSearchRune(buf, ch, fold)
		})
	})
	if !complete || hasPlaceholder {
		return false, false
	}
	return bytes.Contains(buf, unsafe.Slice(unsafe.StringData(needle), len(needle))), true
}

// Get 获取文字索引并更新最近访问顺序
// 入参: index 页面索引
// 返回: *PageText 文字索引，未命中时为nil
func (c *PageTextCache) Get(index int) *PageText {
	entry, _ := c.cache.get(index)
	if entry == nil {
		return nil
	}
	return entry.text
}

// Put 缓存完整文字索引，超出预算的单页不驱逐其他页面
// 入参: index 页面索引, text 文字索引，nil删除已有条目
func (c *PageTextCache) Put(index int, text *PageText) {
	if text == nil {
		c.Delete(index)
		return
	}
	size := text.MemorySize() + 128
	if size > int64(c.cache.limit) {
		c.Delete(index)
		return
	}
	c.cache.put(index, &pageTextEntry{text: text}, int(size))
}

// Delete 删除页面索引并释放预算
// 入参: index 页面索引
func (c *PageTextCache) Delete(index int) {
	c.cache.mu.Lock()
	defer c.cache.mu.Unlock()
	if entry := c.cache.entries[index]; entry != nil {
		c.cache.removeLocal(entry)
	}
}

// Clear 清空缓存和计费状态
func (c *PageTextCache) Clear() {
	c.cache.clear()
}

// Len 返回缓存页面数
// 返回: int 已缓存页面数
func (c *PageTextCache) Len() int {
	c.cache.mu.RLock()
	defer c.cache.mu.RUnlock()
	return len(c.cache.entries)
}

// Range 按缓存顺序遍历，遍历期间不得访问当前缓存
// 入参: visit 访问函数，返回false停止遍历
func (c *PageTextCache) Range(visit func(int, *PageText) bool) {
	c.cache.mu.RLock()
	defer c.cache.mu.RUnlock()
	for entry := c.cache.tail; entry != nil; entry = entry.prev {
		if !visit(entry.key, entry.value.text) {
			return
		}
	}
}

// SearchEach 在已缓存页面上搜索，派生索引与原文共用预算及失效范围
// 入参: ctx 取消Context, index 页面索引, query 搜索文字, visit 匹配访问函数
// 返回: bool 是否命中页面缓存, error 取消或访问错误
func (c *PageTextCache) SearchEach(ctx context.Context, index int, query string, visit func(TextMatch) error) (bool, error) {
	return c.SearchEachWithOptions(ctx, index, query, SearchOptions{}, visit)
}

// SearchEachWithOptions 在已缓存页面上按指定选项搜索，派生索引与原文共用预算及失效范围
// 入参: ctx 取消Context, index 页面索引, query 搜索文字, options 搜索选项, visit 匹配访问函数
// 返回: bool 是否命中页面缓存, error 取消、正则或访问错误
func (c *PageTextCache) SearchEachWithOptions(ctx context.Context, index int, query string, options SearchOptions, visit func(TextMatch) error) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	entry, ok := c.cache.get(index)
	if !ok {
		return false, ctx.Err()
	}
	search := entry.search
	if search == nil {
		var err error
		search, err = entry.text.searchIndex(ctx)
		if err != nil {
			return true, err
		}
		cost := entry.text.MemorySize() + search.searchSize() + 128
		c.cache.mu.Lock()
		if current := c.cache.entries[index]; current != nil && current.value == entry && cost <= int64(c.cache.limit) {
			c.cache.putLocked(index, &pageTextEntry{text: entry.text, search: search}, int(cost))
		}
		c.cache.mu.Unlock()
	}
	return true, search.SearchEachWithOptions(ctx, query, options, visit)
}

// SearchEach 在不可变索引中逐项搜索，回调返回错误时立即停止
// 入参: ctx 取消Context, query 搜索文字, visit 匹配访问函数
// 返回: error 取消或访问错误
func (p *TextSearchIndex) SearchEach(ctx context.Context, query string, visit func(TextMatch) error) error {
	return p.SearchEachWithOptions(ctx, query, SearchOptions{}, visit)
}

// SearchEachWithOptions 在不可变索引中按指定选项逐项搜索，回调返回错误时立即停止
// 入参: ctx 取消Context, query 搜索文字, options 搜索选项, visit 匹配访问函数
// 返回: error 取消、正则或访问错误
func (p *TextSearchIndex) SearchEachWithOptions(ctx context.Context, query string, options SearchOptions, visit func(TextMatch) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	compiled, err := compileSearchQuery(query, options)
	if err != nil || compiled == nil {
		return err
	}
	return p.searchCompiled(ctx, compiled, visit)
}

// MemorySize 估算独立搜索快照的总内存占用
// 返回: int64 估算字节数
func (p *TextSearchIndex) MemorySize() int64 {
	return (&PageText{Runs: p.runs}).MemorySize() + p.searchSize()
}

// buildCrossLineStream 按阅读顺序与几何分行语义拼接页面文本构建跨行匹配流
// 入参: preserveNewlines 真实换行处是否保留换行符, queryHasSpace 字面查询是否包含空格
// 返回: crossLineStream 跨行文本流
func (p *TextSearchIndex) buildCrossLineStream(preserveNewlines, queryHasSpace bool) crossLineStream {
	totalBytes := len(p.groups)
	totalRunes := len(p.groups)
	anyFolded := false
	for i := range p.groups {
		g := &p.groups[i]
		totalBytes += len(g.raw)
		totalRunes += len(g.runes)
		if !anyFolded && g.folded != g.raw {
			anyFolded = true
		}
	}
	var rawBuf, foldedBuf strings.Builder
	rawBuf.Grow(totalBytes)
	if anyFolded {
		foldedBuf.Grow(totalBytes)
	}
	runes := make([]rune, 0, totalRunes)
	sources := make([]crossLineChar, 0, totalRunes)
	appendSep := func(ch byte) {
		rawBuf.WriteByte(ch)
		if anyFolded {
			foldedBuf.WriteByte(ch)
		}
		runes = append(runes, rune(ch))
		sources = append(sources, crossLineChar{run: -1})
	}
	isNonCJKWord := func(r rune) bool {
		return !isCJKTextRune(r) && (unicode.IsLetter(r) || unicode.IsDigit(r))
	}
	isWesternPunct := func(r rune) bool {
		switch r {
		case ',', ';', ':', '.', ')', ']', '!', '?':
			return true
		}
		return false
	}
	cachedGeomIdx := -1
	var cachedGeom textRunGeometry
	for gi := range p.groups {
		group := &p.groups[gi]
		if gi > 0 && len(runes) > 0 && len(group.runes) > 0 {
			prevGroup := &p.groups[gi-1]
			prevIdx := prevGroup.last - 1
			var prevGeom textRunGeometry
			if prevIdx == cachedGeomIdx {
				prevGeom = cachedGeom
			} else {
				prevGeom = extractTextRunGeometry(p.runs[prevIdx])
			}
			currGeom := extractTextRunGeometry(p.runs[group.first])
			if group.first == group.last-1 {
				cachedGeomIdx = group.first
				cachedGeom = currGeom
			} else {
				cachedGeomIdx = -1
			}
			sep := textRunSeparator(p.runs[prevIdx].Text, prevGeom, p.runs[group.first].Text, currGeom)
			prev := runes[len(runes)-1]
			next := group.runes[0]
			if sep == " " {
				if !unicode.IsSpace(prev) && !unicode.IsSpace(next) {
					appendSep(' ')
				}
			} else if sep == "\n" {
				if preserveNewlines {
					if prev != '\n' {
						appendSep('\n')
					}
				} else if !unicode.IsSpace(prev) && !unicode.IsSpace(next) {
					needSpace := (isNonCJKWord(prev) || isWesternPunct(prev)) && isNonCJKWord(next)
					if !needSpace && queryHasSpace && (isCJKTextRune(prev) && isNonCJKWord(next) || isNonCJKWord(prev) && isCJKTextRune(next)) {
						needSpace = true
					}
					if needSpace {
						appendSep(' ')
					}
				}
			}
		} else if group.first == group.last-1 && len(group.runes) > 0 && gi+1 < len(p.groups) {
			cachedGeomIdx = group.first
			cachedGeom = extractTextRunGeometry(p.runs[group.first])
		}
		rawBuf.WriteString(group.raw)
		if anyFolded {
			foldedBuf.WriteString(group.folded)
		}
		runes = append(runes, group.runes...)
		for idx := group.first; idx < group.last; idx++ {
			k := idx - group.first
			count := group.offsets[k+1] - group.offsets[k]
			for charIdx := range count {
				sources = append(sources, crossLineChar{run: idx, char: charIdx})
			}
		}
	}
	raw := rawBuf.String()
	folded := raw
	if anyFolded {
		folded = foldedBuf.String()
	}
	return crossLineStream{runes: runes, raw: raw, folded: folded, sources: sources}
}

// searchCompiled 使用预编译查询在索引中执行单行或跨行匹配
// 入参: ctx 取消Context, compiled 预编译查询条件, visit 匹配访问函数
// 返回: error 取消或访问错误
func (p *TextSearchIndex) searchCompiled(ctx context.Context, compiled *compiledSearchQuery, visit func(TextMatch) error) error {
	if compiled == nil {
		return ctx.Err()
	}
	if compiled.options.CrossLine {
		return p.searchCrossLine(ctx, compiled, visit)
	}
	for _, group := range p.groups {
		text := group.folded
		if compiled.options.CaseSensitive || compiled.options.Regex {
			text = group.raw
		}
		if err := p.searchBuffer(ctx, text, group.runes, compiled, func(start, end int) error {
			return visit(p.groupMatch(group, start, end))
		}); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// crossLineStreamCached 惰性构建并原子缓存指定组合的跨行匹配流，并发安全且零重复拼接
// 入参: preserveNewlines 真实换行处是否保留换行符, queryHasSpace 字面查询是否包含空格
// 返回: crossLineStream 跨行文本流
func (p *TextSearchIndex) crossLineStreamCached(preserveNewlines, queryHasSpace bool) crossLineStream {
	slot := 0
	if preserveNewlines {
		slot |= 1
	}
	if queryHasSpace {
		slot |= 2
	}
	if cached := p.crossStreams[slot].Load(); cached != nil {
		return *cached
	}
	built := p.buildCrossLineStream(preserveNewlines, queryHasSpace)
	if p.crossStreams[slot].CompareAndSwap(nil, &built) {
		return built
	}
	if cached := p.crossStreams[slot].Load(); cached != nil {
		return *cached
	}
	return built
}

// searchCrossLine 在整页跨行拼接流中搜索并将命中还原为精确的多对象区间与高亮框
// 入参: ctx 取消Context, compiled 预编译查询条件, visit 匹配访问函数
// 返回: error 取消或访问错误
func (p *TextSearchIndex) searchCrossLine(ctx context.Context, compiled *compiledSearchQuery, visit func(TextMatch) error) error {
	preserveNewlines := compiled.options.Regex || strings.Contains(compiled.raw, "\n")
	queryHasSpace := !compiled.options.Regex && strings.ContainsRune(compiled.raw, ' ')
	stream := p.crossLineStreamCached(preserveNewlines, queryHasSpace)
	if len(stream.runes) == 0 {
		return ctx.Err()
	}
	text := stream.folded
	if compiled.options.CaseSensitive || compiled.options.Regex {
		text = stream.raw
	}
	return p.searchBuffer(ctx, text, stream.runes, compiled, func(start, end int) error {
		match, ok := p.streamMatch(stream, start, end)
		if !ok {
			return nil
		}
		return visit(match)
	})
}

// searchBuffer 在单段文本中执行字面或正则匹配并校验全词边界
// 入参: ctx 取消Context, text 搜索文本, runes 原文字符切片, compiled 预编译查询, emit 命中字符区间回调
// 返回: error 取消或回调错误
func (p *TextSearchIndex) searchBuffer(ctx context.Context, text string, runes []rune, compiled *compiledSearchQuery, emit func(start, end int) error) error {
	if compiled.options.Regex {
		hasStartAnchor := regexHasStartAnchor(compiled.raw)
		if !compiled.options.WholeWord || hasStartAnchor {
			locs := compiled.re.FindAllStringIndex(text, -1)
			prevByte, codeOffset := 0, 0
			for _, loc := range locs {
				if err := ctx.Err(); err != nil {
					return err
				}
				if loc[0] == loc[1] {
					continue
				}
				start := codeOffset + utf8.RuneCountInString(text[prevByte:loc[0]])
				end := start + utf8.RuneCountInString(text[loc[0]:loc[1]])
				prevByte, codeOffset = loc[1], end
				if !compiled.options.WholeWord || isWholeWordMatch(runes, start, end) {
					if err := emit(start, end); err != nil {
						return err
					}
				}
			}
			return ctx.Err()
		}
		codeOffset := 0
		for offset := 0; offset < len(text); {
			if err := ctx.Err(); err != nil {
				return err
			}
			loc := compiled.re.FindStringIndex(text[offset:])
			if loc == nil {
				break
			}
			matchStartByte := offset + loc[0]
			matchEndByte := offset + loc[1]
			start := codeOffset + utf8.RuneCountInString(text[offset:matchStartByte])
			if loc[0] == loc[1] {
				_, w := utf8.DecodeRuneInString(text[matchStartByte:])
				if w <= 0 {
					break
				}
				offset = matchStartByte + w
				codeOffset = start + 1
				continue
			}
			end := start + utf8.RuneCountInString(text[matchStartByte:matchEndByte])
			if isWholeWordMatch(runes, start, end) {
				if err := emit(start, end); err != nil {
					return err
				}
				offset = matchEndByte
				codeOffset = end
			} else {
				_, w := utf8.DecodeRuneInString(text[matchStartByte:])
				if w <= 0 {
					break
				}
				offset = matchStartByte + w
				codeOffset = start + 1
			}
		}
		return ctx.Err()
	}
	query := compiled.target
	length := utf8.RuneCountInString(query)
	codeOffset := 0
	for offset := 0; offset < len(text); {
		if err := ctx.Err(); err != nil {
			return err
		}
		found := strings.Index(text[offset:], query)
		if found < 0 {
			break
		}
		start := codeOffset + utf8.RuneCountInString(text[offset:offset+found])
		matchByte := offset + found
		end := start + length
		if !compiled.options.WholeWord || isWholeWordMatch(runes, start, end) {
			if err := emit(start, end); err != nil {
				return err
			}
			offset = matchByte + len(query)
			codeOffset = end
		} else {
			_, w := utf8.DecodeRuneInString(text[matchByte:])
			if w <= 0 {
				break
			}
			offset = matchByte + w
			codeOffset = start + 1
		}
	}
	return ctx.Err()
}

// groupMatch 将行分组内的字符命中区间转换为TextMatch结构
// 入参: group 行文本分组, start 起始字符索引, end 结束字符索引
// 返回: TextMatch 匹配结果
func (p *TextSearchIndex) groupMatch(group textSearchGroup, start, end int) TextMatch {
	first, last, offsets, runes := group.first, group.last, group.offsets, group.runes
	begin := sort.Search(len(offsets)-1, func(i int) bool { return offsets[i+1] > start })
	match := TextMatch{ID: p.runs[first+begin].ID, Run: first + begin, Start: start - offsets[begin], End: min(end, offsets[begin+1]) - offsets[begin],
		Before: string(runes[max(0, start-16):start]), Text: string(runes[start:end]), After: string(runes[end:min(len(runes), end+16)])}
	for index := begin; index < last-first && offsets[index] < end; index++ {
		run := p.runs[first+index]
		from, to := max(start, offsets[index])-offsets[index], min(end, offsets[index+1])-offsets[index]
		if end > offsets[begin+1] {
			match.Parts = append(match.Parts, TextMatchPart{ID: run.ID, Run: first + index, Start: from, End: to})
		}
		for _, box := range run.Boxes[min(from, len(run.Boxes)):min(to, len(run.Boxes))] {
			if box.W > 0 && box.H > 0 && (len(match.Boxes) == 0 || match.Boxes[len(match.Boxes)-1] != box) {
				match.Boxes = append(match.Boxes, box)
			}
		}
	}
	return match
}

// streamMatch 将跨行流内的字符命中区间还原为TextMatch结构
// 入参: stream 跨行文本流, start 起始字符索引, end 结束字符索引
// 返回: TextMatch 匹配结果, bool 是否包含有效原文对象
func (p *TextSearchIndex) streamMatch(stream crossLineStream, start, end int) (TextMatch, bool) {
	var parts []TextMatchPart
	var boxes []Box
	for i := start; i < end; i++ {
		src := stream.sources[i]
		if src.run < 0 {
			continue
		}
		run := p.runs[src.run]
		if len(parts) > 0 && parts[len(parts)-1].Run == src.run && parts[len(parts)-1].End == src.char {
			parts[len(parts)-1].End = src.char + 1
		} else {
			parts = append(parts, TextMatchPart{ID: run.ID, Run: src.run, Start: src.char, End: src.char + 1})
		}
		if src.char < len(run.Boxes) {
			box := run.Boxes[src.char]
			if box.W > 0 && box.H > 0 && (len(boxes) == 0 || boxes[len(boxes)-1] != box) {
				boxes = append(boxes, box)
			}
		}
	}
	if len(parts) == 0 {
		return TextMatch{}, false
	}
	match := TextMatch{
		ID:     parts[0].ID,
		Run:    parts[0].Run,
		Start:  parts[0].Start,
		End:    parts[0].End,
		Before: string(stream.runes[max(0, start-16):start]),
		Text:   string(stream.runes[start:end]),
		After:  string(stream.runes[end:min(len(stream.runes), end+16)]),
		Boxes:  boxes,
	}
	if len(parts) > 1 {
		match.Parts = parts
	}
	return match, true
}

// searchSize 估算派生分组占用，不重复计费共享的页面文字
// 返回: int64 派生索引字节数
func (p *TextSearchIndex) searchSize() int64 {
	size := int64(unsafe.Sizeof(*p)) + int64(cap(p.groups))*int64(unsafe.Sizeof(textSearchGroup{}))
	for _, group := range p.groups {
		size += int64(cap(group.offsets))*int64(unsafe.Sizeof(int(0))) + int64(cap(group.runes))*4 + int64(len(group.raw)) + int64(len(group.folded))
	}
	return size
}

// MemorySize 估算文字索引占用，包含切片容量和字符串内容
// 返回: int64 估算字节数，共享字符串按各次引用计费
func (p *PageText) MemorySize() int64 {
	size := int64(unsafe.Sizeof(*p)) + int64(cap(p.Runs))*int64(unsafe.Sizeof(TextRun{}))
	for _, run := range p.Runs {
		size += int64(len(run.ID)) + int64(len(run.Text))
		size += int64(cap(run.Boxes))*int64(unsafe.Sizeof(Box{})) + int64(cap(run.Spans))*int64(unsafe.Sizeof(TextSpan{}))
	}
	return size
}

// String 按文本对象顺序合并原文，以换行分隔非空对象
// 返回: string 页面原文
func (p *PageText) String() string {
	var text strings.Builder
	_, _ = p.WriteTo(&text)
	return text.String()
}

// WriteTo 按文本对象顺序输出UTF-8原文，以换行分隔非空对象，不拼接整页字符串
// 入参: writer 输出流
// 返回: int64 已写字节数, error 写入错误，出错时可能已有部分输出
func (p *PageText) WriteTo(writer io.Writer) (int64, error) {
	return p.writeTo(writer, false)
}

// Search 按原文进行忽略大小写的字面匹配，拼接同一行紧邻的文本对象，不识别图像
// 入参: query 搜索文字
// 返回: []TextMatch 匹配结果及上下文
func (p *PageText) Search(query string) []TextMatch {
	return p.SearchWithOptions(query, SearchOptions{})
}

// SearchWithOptions 按指定选项搜索原文，支持大小写敏感、全词匹配、正则与跨行搜索
// 入参: query 搜索文字, options 搜索选项
// 返回: []TextMatch 匹配结果及上下文
func (p *PageText) SearchWithOptions(query string, options SearchOptions) []TextMatch {
	var matches []TextMatch
	_ = p.SearchEachWithOptions(context.Background(), query, options, func(match TextMatch) error {
		matches = append(matches, match)
		return nil
	})
	return matches
}

// SearchEach 逐项返回忽略大小写的字面匹配，拼接同一行紧邻对象，在索引构建及匹配之间检查取消
// 入参: ctx 取消Context, query 搜索文字, visit 匹配访问函数，可返回错误停止
// 返回: error 取消或访问错误
func (p *PageText) SearchEach(ctx context.Context, query string, visit func(TextMatch) error) error {
	return p.SearchEachWithOptions(ctx, query, SearchOptions{}, visit)
}

// SearchEachWithOptions 按指定选项逐项返回匹配，在索引构建及匹配之间检查取消
// 入参: ctx 取消Context, query 搜索文字, options 搜索选项, visit 匹配访问函数，可返回错误停止
// 返回: error 取消、正则或访问错误
func (p *PageText) SearchEachWithOptions(ctx context.Context, query string, options SearchOptions, visit func(TextMatch) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	compiled, err := compileSearchQuery(query, options)
	if err != nil || compiled == nil {
		return err
	}
	return p.searchCompiled(ctx, compiled, visit)
}

// writeTo 按空间定位智能重组同行相邻文本对象，无定位信息时回退逐对象换行
// 入参: writer 输出流, separator 是否需要前导换行
// 返回: int64 已写字节数, error 写入错误
func (p *PageText) writeTo(writer io.Writer, separator bool) (int64, error) {
	var written int64
	var prevText string
	var prevGeom textRunGeometry
	hasPrev := false
	for _, run := range p.Runs {
		if run.Text == "" {
			continue
		}
		currGeom := extractTextRunGeometry(run)
		sep := ""
		if !hasPrev {
			if separator {
				sep = "\n"
			}
		} else {
			sep = textRunSeparator(prevText, prevGeom, run.Text, currGeom)
		}
		if sep != "" {
			n, err := io.WriteString(writer, sep)
			written += int64(n)
			if err != nil {
				return written, err
			}
			if n != len(sep) {
				return written, io.ErrShortWrite
			}
		}
		n, err := io.WriteString(writer, run.Text)
		written += int64(n)
		if err != nil {
			return written, err
		}
		if n != len(run.Text) {
			return written, io.ErrShortWrite
		}
		prevText = run.Text
		prevGeom = currGeom
		hasPrev = true
	}
	return written, nil
}

// searchCompiledDirect 对一次性即抛页面文字直接构建搜索索引并匹配，跳过指纹计算与缓存回写
// 入参: ctx 取消Context, compiled 预编译查询条件, visit 匹配访问函数
// 返回: error 取消或访问错误
func (p *PageText) searchCompiledDirect(ctx context.Context, compiled *compiledSearchQuery, visit func(TextMatch) error) error {
	if compiled == nil {
		return ctx.Err()
	}
	index, err := p.searchIndex(ctx)
	if err != nil {
		return err
	}
	return index.searchCompiled(ctx, compiled, visit)
}

// searchCompiled 使用预编译查询条件执行页面搜索，惰性复用索引与跨行匹配流
// 入参: ctx 取消Context, compiled 预编译查询条件, visit 匹配访问函数
// 返回: error 取消或访问错误
func (p *PageText) searchCompiled(ctx context.Context, compiled *compiledSearchQuery, visit func(TextMatch) error) error {
	if compiled == nil {
		return ctx.Err()
	}
	var index *TextSearchIndex
	runsLen := len(p.Runs)
	var runsPtr *TextRun
	if runsLen > 0 {
		runsPtr = unsafe.SliceData(p.Runs)
	}
	fingerprint := pageTextFingerprint(p.Runs)
	if cached := (*pageTextSearchCache)(atomic.LoadPointer(&p.cache)); cached != nil && cached.runsLen == runsLen && cached.runsPtr == runsPtr && cached.fingerprint == fingerprint {
		index = cached.index
	} else {
		var err error
		index, err = p.searchIndex(ctx)
		if err != nil {
			return err
		}
		entry := &pageTextSearchCache{runsPtr: runsPtr, runsLen: runsLen, fingerprint: fingerprint, index: index}
		if cached == nil {
			if !atomic.CompareAndSwapPointer(&p.cache, nil, unsafe.Pointer(entry)) {
				if latest := (*pageTextSearchCache)(atomic.LoadPointer(&p.cache)); latest != nil && latest.runsLen == runsLen && latest.runsPtr == runsPtr && latest.fingerprint == fingerprint {
					index = latest.index
				}
			}
		} else {
			atomic.StorePointer(&p.cache, unsafe.Pointer(entry))
		}
	}
	return index.searchCompiled(ctx, compiled, visit)
}

// searchIndex 为只读文字构建同行分组、字符偏移和大小写折叠
// 入参: ctx 取消Context
// 返回: *TextSearchIndex 搜索索引, error 取消错误
func (p *PageText) searchIndex(ctx context.Context) (*TextSearchIndex, error) {
	result := &TextSearchIndex{runs: p.Runs}
	if len(p.Runs) == 0 {
		return result, ctx.Err()
	}
	var spanStack [64][2]int
	spans := spanStack[:0]
	totalOffsets := 0
	totalRunes := 0
	for first := 0; first < len(p.Runs); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		last := first + 1
		for last < len(p.Runs) && adjacentTextRuns(p.Runs[last-1], p.Runs[last]) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			last++
		}
		spans = append(spans, [2]int{first, last})
		totalOffsets += last - first + 1
		for index := first; index < last; index++ {
			totalRunes += utf8.RuneCountInString(p.Runs[index].Text)
		}
		first = last
	}
	offsetsArena := make([]int, totalOffsets)
	runesArena := make([]rune, 0, totalRunes)
	result.groups = make([]textSearchGroup, 0, len(spans))
	offPos := 0
	for _, sp := range spans {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		first, last := sp[0], sp[1]
		offCount := last - first + 1
		offsets := offsetsArena[offPos : offPos+offCount : offPos+offCount]
		offPos += offCount
		var raw string
		if last == first+1 {
			raw = p.Runs[first].Text
			offsets[0] = 0
			offsets[1] = utf8.RuneCountInString(raw)
		} else {
			byteLen := 0
			for index := first; index < last; index++ {
				byteLen += len(p.Runs[index].Text)
			}
			var source strings.Builder
			source.Grow(byteLen)
			offsets[0] = 0
			for index := first; index < last; index++ {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				txt := p.Runs[index].Text
				source.WriteString(txt)
				offsets[index-first+1] = offsets[index-first] + utf8.RuneCountInString(txt)
			}
			raw = source.String()
		}
		runeStart := len(runesArena)
		var foldedBuf strings.Builder
		hasFolded := false
		polled := 0
		for byteIdx, char := range raw {
			if polled&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			polled++
			runesArena = append(runesArena, char)
			fc := foldRune(char)
			if !hasFolded {
				if fc != char {
					hasFolded = true
					foldedBuf.Grow(len(raw))
					foldedBuf.WriteString(raw[:byteIdx])
					foldedBuf.WriteRune(fc)
				}
			} else {
				foldedBuf.WriteRune(fc)
			}
		}
		runeEnd := len(runesArena)
		folded := raw
		if hasFolded {
			folded = foldedBuf.String()
		}
		result.groups = append(result.groups, textSearchGroup{
			first:   first,
			last:    last,
			offsets: offsets,
			runes:   runesArena[runeStart:runeEnd:runeEnd],
			raw:     raw,
			folded:  folded,
		})
	}
	return result, ctx.Err()
}

// Token 读取文字页面所需的XML节点，跳过独立路径、图片、裁剪与纯绘制属性
// 返回: xml.Token XML节点, error 错误信息
func (d *textPageTokens) Token() (xml.Token, error) {
	for {
		token, err := d.Decoder.Token()
		if err != nil {
			return nil, err
		}
		switch node := token.(type) {
		case xml.StartElement:
			if len(d.parents) > 0 {
				parent := d.parents[len(d.parents)-1]
				skip := false
				switch node.Name.Local {
				case "PathObject", "ImageObject":
					switch parent {
					case "Layer", "PageBlock", "CompositeGraphicUnit", "CompositeObject":
						skip = true
					}
				case "Clips", "FillColor", "StrokeColor", "Actions", "Border":
					switch parent {
					case "TextObject", "CompositeObject", "Layer", "PageBlock", "CompositeGraphicUnit", "Page":
						skip = true
					}
				}
				if skip {
					if err := d.Decoder.Skip(); err != nil {
						return nil, err
					}
					continue
				}
			}
			d.parents = append(d.parents, node.Name.Local)
		case xml.EndElement:
			d.parents = d.parents[:len(d.parents)-1]
		}
		return token, nil
	}
}
