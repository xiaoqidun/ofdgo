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
	"context"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/go-text/typesetting/segmenter"
)

// TextParagraph 保存页面版面自动聚合的逻辑文本段落及流式重排信息
type TextParagraph struct {
	IDs             []string
	Selection       TextSelection
	Analysis        TextSelectionAnalysis
	RichText        RichText
	Bounds          Box
	LineCount       int
	LineHeight      float64
	FirstLineIndent float64
	Align           string
	Reflow          bool
}

// paragraphCandidate 保存同容器内可用于段落聚类的横排文字候选信息
type paragraphCandidate struct {
	id                    string
	index                 int
	position              ObjectPosition
	bounds                Box
	baseline              float64
	endBaseline           float64
	left                  float64
	minLeft               float64
	visibleLeft           float64
	leadingSpaceWidth     float64
	leadingSpaceCount     int
	right                 float64
	lastRight             float64
	rawLastRight          float64
	hangRight             float64
	size                  float64
	descent               float64
	firstAdvance          float64
	firstUnitAdvance      float64
	firstUnitOpen         bool
	nativeWidth           float64
	charGaps              int
	trailingSpaceAdv      float64
	trailingSpaceCount    int
	text                  string
	color                 uint32
	bold                  bool
	leader                bool
	nonSpaceCount         int
	multiLine             bool
	lineCount             int
	autoSpaceHits         int
	autoSpacePairs        int
	punctCompHit          bool
	hasFullWidthPunct     bool
	spaceExtraMin         float64
	spaceExtraMax         float64
	spaceExtraCount       int
	synBold               bool
	synBoldHits           int
	synBoldPairs          int
	synBoldAboveMin       int
	synBoldExtraWidth     float64
	synBoldLastExtra      float64
	synBoldRightExtra     float64
	synBoldFirstExtra     float64
	synBoldFirstUnitExtra float64
}

// paragraphSynBoldLineStats 保存单行在原始坐标系下用于合成粗体与两端对齐判定的样本统计
type paragraphSynBoldLineStats struct {
	pairs           int
	hits            int
	aboveMin        int
	autoSpacePairs  int
	autoSpaceHits   int
	spaceExtraCount int
	spaceExtraMin   float64
	extraWidth      float64
	hasSpace        bool
	punctCompHit    bool
}

// paragraphObstacle 保存同容器内可能阻断段落聚合的非文本对象范围
type paragraphObstacle struct {
	bounds   Box
	isImage  bool
	isLeader bool
}

// paragraphObstacleIndex 按Y轴有序组织障碍物并维护前缀最大底边与独立引导符切片以实现O(log M)剪枝
type paragraphObstacleIndex struct {
	items      []paragraphObstacle
	prefixMaxY []float64
	leaders    []paragraphObstacle
}

// paragraphLine 表示按基线和列间距聚合后的单个逻辑行段
type paragraphLine struct {
	items             []paragraphCandidate
	bounds            Box
	baseline          float64
	endBaseline       float64
	left              float64
	minLeft           float64
	visibleLeft       float64
	leadingSpaceWidth float64
	leadingSpaceCount int
	right             float64
	lastRight         float64
	hangRight         float64
	size              float64
	descent           float64
	firstAdv          float64
	firstUnitAdv      float64
	nativeWidth       float64
	charGaps          int
	text              string
	dominantColor     uint32
	dominantSize      float64
	allBold           bool
	hasBold           bool
	hasLeader         bool
	lineCount         int
}

// isLeaderRune 判断字符是否属于目录或表单常见的制表引导符
// 入参: r 字符码点
// 返回: bool 是否为引导符
func isLeaderRune(r rune) bool {
	switch r {
	case '.', '·', '•', '．', '…', '⋯', '─', '━', '—', '―', '_', '-', '=':
		return true
	}
	return false
}

// isLeaderText 判断文本去掉空白后是否纯粹由重复引导符组成
// 入参: text 文本内容
// 返回: bool 是否为纯引导符文本
func isLeaderText(text string) bool {
	var kind rune
	count := 0
	for _, r := range text {
		if unicode.IsSpace(r) {
			continue
		}
		if !isLeaderRune(r) {
			return false
		}
		if count == 0 {
			kind = r
		} else if r != kind {
			return false
		}
		count++
	}
	if kind == '…' || kind == '⋯' {
		return count >= 3
	}
	return count >= 4
}

// containsLeaderRun 判断文本中是否包含连续重复的制表引导符序列
// 入参: text 文本内容
// 返回: bool 是否包含引导符序列
func containsLeaderRun(text string) bool {
	var prev rune
	count := 0
	for _, r := range text {
		if unicode.IsSpace(r) {
			continue
		}
		if !isLeaderRune(r) || r == '_' {
			prev, count = 0, 0
			continue
		}
		if r == prev {
			count++
		} else {
			prev, count = r, 1
		}
		if (prev == '…' || prev == '⋯') && count >= 3 || count >= 5 {
			return true
		}
	}
	return false
}

// summarizeParagraphLineStyle 统计逻辑行段按可见字符加权的主色、主字号及粗体状态
// 入参: items 行内候选列表
// 返回: uint32 主色RGB, float64 主字号, bool 是否全粗体, bool 是否含粗体
func summarizeParagraphLineStyle(items []paragraphCandidate) (uint32, float64, bool, bool) {
	if len(items) == 1 {
		item := items[0]
		hasContent := item.nonSpaceCount > 0
		return item.color, item.size, hasContent && item.bold, hasContent && item.bold
	}
	hasContent := false
	for _, item := range items {
		if item.nonSpaceCount > 0 {
			hasContent = true
			break
		}
	}
	colorWeights := make(map[uint32]int, len(items))
	sizeWeights := make(map[int]int, len(items))
	sizeValues := make(map[int]float64, len(items))
	dominantColor := uint32(0)
	bestColorWeight := -1
	dominantSize := 0.0
	bestSizeWeight := -1
	allBold := hasContent
	hasBold := false
	for _, item := range items {
		weight := item.nonSpaceCount
		if weight <= 0 {
			if hasContent {
				continue
			}
			weight = 1
		} else if item.bold {
			hasBold = true
		} else {
			allBold = false
		}
		colorWeights[item.color] += weight
		if colorWeights[item.color] > bestColorWeight {
			bestColorWeight = colorWeights[item.color]
			dominantColor = item.color
		}
		bucket := int(math.Round(item.size * 20))
		sizeWeights[bucket] += weight
		if _, exists := sizeValues[bucket]; !exists {
			sizeValues[bucket] = item.size
		}
		if sizeWeights[bucket] > bestSizeWeight {
			bestSizeWeight = sizeWeights[bucket]
			dominantSize = sizeValues[bucket]
		}
	}
	return dominantColor, dominantSize, allBold, hasBold
}

// paragraphFirstUnitAdvance 计算首行首个不可拆分断行单元的原生宽度、结束下标及是否未完结
// 入参: runes 首行字符序列, advances 对应字符原生步进
// 返回: float64 首断行单元宽度（单位mm）, int 首断行单元结束下标, bool 该单元是否覆盖到行尾且可能延续到相邻片段
func paragraphFirstUnitAdvance(runes []rune, advances []float64) (float64, int, bool) {
	n := min(len(runes), len(advances))
	if n == 0 || unicode.IsSpace(runes[0]) {
		return 0, 0, false
	}
	var seg segmenter.Segmenter
	seg.Init(runes[:n])
	rawEnd := n
	if it := seg.LineIterator(); it.Next() {
		line := it.Line()
		rawEnd = min(n, line.Offset+len(line.Text))
	}
	for rawEnd > 0 && unicode.IsSpace(runes[rawEnd-1]) {
		rawEnd--
	}
	i := 0
	for i < n && isFullWidthOpenPunctRune(runes[i]) {
		i++
	}
	end := max(rawEnd, i)
	if end == i && end < n && !unicode.IsSpace(runes[end]) {
		end++
	}
	for end < n && isHangingEndPunct(runes[end]) {
		end++
	}
	width := 0.0
	for k := 0; k < end; k++ {
		width += advances[k]
	}
	return width, end, end == n
}

// paragraphFirstUnitContinues 判断同一逻辑行内相邻片段是否延续首个不可拆分断行单元
// 入参: prev 前一个候选片段, curr 当前候选片段
// 返回: bool 是否延续首断行单元
func paragraphFirstUnitContinues(prev, curr paragraphCandidate) bool {
	gap := curr.left - prev.right
	if gap >= math.Min(prev.size, curr.size)*0.22 || curr.leadingSpaceCount != 0 || curr.firstUnitAdvance <= 0 {
		return false
	}
	prevRunes := []rune(prev.text)
	currRunes := []rune(curr.text)
	if len(prevRunes) == 0 || len(currRunes) == 0 {
		return false
	}
	pLast, cFirst := prevRunes[len(prevRunes)-1], currRunes[0]
	return isFullWidthOpenPunctRune(pLast) || isHangingEndPunct(cFirst) || (!isCJKTextRune(pLast) && !isCJKTextRune(cFirst) && (unicode.IsLetter(pLast) || unicode.IsDigit(pLast)) && (unicode.IsLetter(cFirst) || unicode.IsDigit(cFirst)))
}

// applySyntheticBoldLines 为启用合成粗体步进的段落行副本同步修正行宽、右边界、悬挂边界与首断行单元宽度
// 入参: lines 原始段落行切片
// 返回: []paragraphLine 修正后的独立段落行切片
func applySyntheticBoldLines(lines []paragraphLine) []paragraphLine {
	updated := slices.Clone(lines)
	for i := range updated {
		line := &updated[i]
		items := slices.Clone(line.items)
		line.items = items
		if len(items) > 0 {
			if items[0].synBold {
				line.firstAdv += items[0].synBoldFirstExtra
				line.firstUnitAdv += items[0].synBoldFirstUnitExtra
			}
			unitOpen := items[0].firstUnitOpen
			for j := 1; j < len(items) && unitOpen; j++ {
				if !paragraphFirstUnitContinues(items[j-1], items[j]) {
					break
				}
				if items[j].synBold {
					line.firstUnitAdv += items[j].synBoldFirstUnitExtra
				}
				unitOpen = items[j].firstUnitOpen
			}
		}
		maxItemRight := line.right
		for j := range items {
			if !items[j].synBold {
				if items[j].right > maxItemRight {
					maxItemRight = items[j].right
				}
				continue
			}
			if line.nativeWidth > 0 {
				line.nativeWidth += items[j].synBoldExtraWidth
			}
			oldRight := items[j].right
			if extra := items[j].synBoldLastExtra; extra > 0 {
				items[j].lastRight += extra
				if items[j].trailingSpaceCount == 0 {
					items[j].rawLastRight += extra
				}
				if items[j].right < items[j].lastRight {
					items[j].right = items[j].lastRight
				}
			}
			if extra := items[j].synBoldRightExtra; extra > 0 {
				if newRight := oldRight + extra; newRight > items[j].right {
					items[j].right = newRight
				}
			}
			if items[j].hangRight == oldRight && items[j].right > oldRight {
				items[j].hangRight = items[j].right
			}
			if items[j].right > maxItemRight {
				maxItemRight = items[j].right
			}
		}
		if len(items) > 0 {
			lastItem := items[len(items)-1]
			if lastItem.lastRight > line.lastRight {
				line.lastRight = lastItem.lastRight
			}
			if maxItemRight > line.right {
				if line.hangRight == line.right {
					line.hangRight = maxItemRight
				}
				line.right = maxItemRight
			}
		}
	}
	return updated
}

// singleCandidateLine 由单个候选文字构造独立逻辑行段
// 入参: c 候选文字
// 返回: paragraphLine 单对象行段
func singleCandidateLine(c paragraphCandidate) paragraphLine {
	bold := c.nonSpaceCount > 0 && c.bold
	hangRight := c.right
	if c.nonSpaceCount >= 2 && c.hangRight > c.left && c.hangRight < c.right {
		hangRight = c.hangRight
	}
	return paragraphLine{
		items:             []paragraphCandidate{c},
		bounds:            c.bounds,
		baseline:          c.baseline,
		endBaseline:       c.endBaseline,
		left:              c.left,
		minLeft:           c.minLeft,
		visibleLeft:       c.visibleLeft,
		leadingSpaceWidth: c.leadingSpaceWidth,
		leadingSpaceCount: c.leadingSpaceCount,
		right:             c.right,
		lastRight:         c.lastRight,
		hangRight:         hangRight,
		size:              c.size,
		descent:           c.descent,
		firstAdv:          c.firstAdvance,
		firstUnitAdv:      c.firstUnitAdvance,
		nativeWidth:       c.nativeWidth,
		charGaps:          c.charGaps,
		text:              c.text,
		dominantColor:     c.color,
		dominantSize:      c.size,
		allBold:           bold,
		hasBold:           bold,
		hasLeader:         c.leader || containsLeaderRun(c.text),
		lineCount:         c.lineCount,
	}
}

// selectionLineTolerance 返回同一逻辑行的基线垂直容差
// 入参: sizeA 第一字号, sizeB 第二字号，单位为毫米
// 返回: float64 基线容差，单位为毫米
func selectionLineTolerance(sizeA, sizeB float64) float64 {
	base := sizeA
	if sizeB > 0 && (base <= 0 || sizeB < base) {
		base = sizeB
	}
	return math.Max(0.35, base*0.35)
}

// boxesIntersect 判断两个非空轴对齐矩形是否存在重叠区域
// 入参: a 第一个矩形, b 第二个矩形
// 返回: bool 是否相交
func boxesIntersect(a, b Box) bool {
	if a.W <= 0 || a.H <= 0 || b.W <= 0 || b.H <= 0 {
		return false
	}
	return a.X < b.X+b.W && a.X+a.W > b.X && a.Y < b.Y+b.H && a.Y+a.H > b.Y
}

// paragraphObjectHidden 判断图形对象自身是否显式隐藏，避免隐藏图元阻隔段落聚合
// 入参: object 图形对象
// 返回: bool 是否显式隐藏
func paragraphObjectHidden(object GraphicObject) bool {
	switch object.Type {
	case "TextObject":
		return object.TextObject != nil && object.TextObject.Visible != nil && !*object.TextObject.Visible
	case "PathObject":
		return object.PathObject != nil && object.PathObject.Visible != nil && !*object.PathObject.Visible
	case "ImageObject":
		return object.ImageObject != nil && object.ImageObject.Visible != nil && !*object.ImageObject.Visible
	case "CompositeObject":
		return object.CompositeObject != nil && object.CompositeObject.Visible != nil && !*object.CompositeObject.Visible
	}
	return false
}

// paragraphBoundsAndIndent 汇总段落行的左右上下边界、最大字号、总视觉行数及首行缩进
// 入参: lines 段落行列表
// 返回: float64 段落左边界, float64 段落右边界, float64 顶边界, float64 底边界, float64 最大字号, int 总视觉行数, float64 首行缩进
func paragraphBoundsAndIndent(lines []paragraphLine) (float64, float64, float64, float64, float64, int, float64) {
	paraLeft := lines[0].minLeft
	paraRight := lines[0].right
	top := lines[0].bounds.Y
	bottom := lines[0].bounds.Y + lines[0].bounds.H
	maxSize := lines[0].size
	totalLines := lines[0].lineCount
	for _, line := range lines[1:] {
		if line.minLeft < paraLeft {
			paraLeft = line.minLeft
		}
		if line.right > paraRight {
			paraRight = line.right
		}
		if line.bounds.Y < top {
			top = line.bounds.Y
		}
		if line.bounds.Y+line.bounds.H > bottom {
			bottom = line.bounds.Y + line.bounds.H
		}
		if line.size > maxSize {
			maxSize = line.size
		}
		totalLines += line.lineCount
	}
	firstIndent := 0.0
	if len(lines) >= 2 {
		bodyLeft := lines[1].minLeft
		for _, line := range lines[2:] {
			if line.minLeft < bodyLeft {
				bodyLeft = line.minLeft
			}
		}
		bodyAligned := true
		for _, line := range lines[1:] {
			if math.Abs(line.minLeft-bodyLeft) > maxSize*0.65 {
				bodyAligned = false
				break
			}
		}
		if bodyAligned && lines[0].left-bodyLeft >= maxSize*0.75 && lines[0].left-bodyLeft <= maxSize*2.8 {
			skipFirstIndent := false
			if len(lines) == 2 {
				l0, l1 := lines[0], lines[1]
				rightAlignedShort := math.Abs(l0.right-l1.right) <= maxSize*0.18 && l1.right-l1.minLeft < maxSize*18 && !endsWithSentencePunctuation(l1.text)
				centeredShort := math.Abs((l0.minLeft+l0.right)/2-(l1.minLeft+l1.right)/2) <= maxSize*0.18 && l1.right-l0.right >= maxSize*0.5
				if rightAlignedShort || centeredShort {
					skipFirstIndent = true
				}
			}
			if !skipFirstIndent {
				firstIndent = math.Round((lines[0].left-bodyLeft)*100) / 100
				paraLeft = bodyLeft
			}
		}
	}
	return paraLeft, paraRight, top, bottom, maxSize, totalLines, firstIndent
}

// detectParagraphSyntheticBold 综合对象内与跨对象粗体间距及两端对齐特征判断是否启用合成粗体步进
// 入参: lines 原始未修正段落行列表
// 返回: bool 是否启用合成粗体步进
func detectParagraphSyntheticBold(lines []paragraphLine) bool {
	if len(lines) == 0 {
		return false
	}
	rowStats := make([]paragraphSynBoldLineStats, len(lines))
	totalPairs, totalHits, totalAboveMin := 0, 0, 0
	totalAutoPairs, totalAutoHits := 0, 0
	anyPunctCompHit := false
	for i, line := range lines {
		st := &rowStats[i]
		for j, item := range line.items {
			st.pairs += item.synBoldPairs
			st.hits += item.synBoldHits
			st.aboveMin += item.synBoldAboveMin
			st.autoSpacePairs += item.autoSpacePairs
			st.autoSpaceHits += item.autoSpaceHits
			if item.synBold {
				st.extraWidth += item.synBoldExtraWidth
			}
			if item.punctCompHit {
				st.punctCompHit = true
				anyPunctCompHit = true
			}
			if item.spaceExtraCount > 0 {
				if st.spaceExtraCount == 0 {
					st.spaceExtraMin = item.spaceExtraMin
				} else {
					st.spaceExtraMin = min(st.spaceExtraMin, item.spaceExtraMin)
				}
				st.spaceExtraCount += item.spaceExtraCount
			}
			if strings.ContainsRune(item.text, ' ') {
				st.hasSpace = true
			}
			if j == 0 {
				continue
			}
			prev := line.items[j-1]
			if prev.trailingSpaceCount == 1 && strings.HasSuffix(prev.text, " ") {
				extra := item.left - prev.rawLastRight
				if st.spaceExtraCount == 0 {
					st.spaceExtraMin = extra
				} else {
					st.spaceExtraMin = min(st.spaceExtraMin, extra)
				}
				st.spaceExtraCount++
				st.hasSpace = true
			}
			prevTrim := strings.TrimRightFunc(prev.text, unicode.IsSpace)
			currTrim := strings.TrimLeftFunc(item.text, unicode.IsSpace)
			if prevTrim != prev.text || currTrim != item.text {
				continue
			}
			prevRunes, currRunes := []rune(prev.text), []rune(item.text)
			if len(prevRunes) == 0 || len(currRunes) == 0 {
				continue
			}
			prevLast, currFirst := prevRunes[len(prevRunes)-1], currRunes[0]
			minSz := math.Min(prev.size, item.size)
			maxSz := math.Max(prev.size, item.size)
			threshold := minSz * 0.22
			if isCJKTextRune(prevLast) || isCJKTextRune(currFirst) {
				threshold = minSz * 0.55
			}
			gap := item.left - prev.right
			if gap >= threshold {
				st.hasSpace = true
				continue
			}
			if isEastAsianAutoSpacePair(prevLast, currFirst) {
				st.autoSpacePairs++
				if gap >= minSz*0.14 && gap <= minSz*0.60 {
					st.autoSpaceHits++
				}
				continue
			}
			if !prev.synBold || !item.synBold || prev.multiLine || item.multiLine || minSz <= 0 || maxSz-minSz > maxSz*0.02 {
				continue
			}
			if !isSyntheticBoldAdvanceRune(prevLast) || unicode.Is(unicode.Mn, currFirst) || unicode.Is(unicode.Cf, currFirst) || isFullWidthCloseOrStopPunctRune(prevLast) || isFullWidthOpenPunctRune(currFirst) {
				continue
			}
			prevEnd := prev.lastRight
			if prevEnd <= 0 {
				prevEnd = prev.right
			}
			synGap := item.left - prevEnd
			if synGap < -minSz*0.1 {
				continue
			}
			st.pairs++
			if synGap >= minSz*0.020 {
				st.aboveMin++
				if synGap <= minSz*0.048 {
					st.hits++
				}
			}
		}
		totalPairs += st.pairs
		totalHits += st.hits
		totalAboveMin += st.aboveMin
		totalAutoPairs += st.autoSpacePairs
		totalAutoHits += st.autoSpaceHits
	}
	if totalPairs == 0 {
		return false
	}
	if len(lines) < 2 {
		return totalHits > 0 && totalHits*2 >= totalPairs
	}
	preLeft, preRight, _, _, preMaxSize, _, preFirstIndent := paragraphBoundsAndIndent(lines)
	if detectParagraphAlign(lines, preLeft, preRight, preFirstIndent, preMaxSize) != "justify" {
		return totalHits > 0 && totalHits*2 >= totalPairs
	}
	justifyRight, _ := paragraphContentRight(lines, preLeft, preRight, preMaxSize)
	lineBodyRight := func(line paragraphLine) float64 {
		if justifyRight < preRight && line.hangRight > 0 && line.hangRight < line.right {
			return line.hangRight
		}
		return line.right
	}
	unstretchedHits, unstretchedPairs := 0, 0
	for i, line := range lines {
		if justifyRight-lineBodyRight(line) > preMaxSize*0.65 {
			unstretchedHits += rowStats[i].hits
			unstretchedPairs += rowStats[i].pairs
		}
	}
	if unstretchedPairs == 0 {
		last := rowStats[len(lines)-1]
		if last.pairs > 0 {
			unstretchedHits = last.hits
			unstretchedPairs = last.pairs
		}
	}
	if unstretchedPairs > 0 {
		return unstretchedHits > 0 && unstretchedHits*2 >= unstretchedPairs
	}
	if totalAboveMin*10 < totalPairs*8 {
		return false
	}
	for _, st := range rowStats {
		if st.pairs > 0 && st.spaceExtraCount > 0 && st.spaceExtraMin >= preMaxSize*0.08 && st.hits*2 >= st.pairs {
			return true
		}
	}
	if anyPunctCompHit {
		return false
	}
	autoSpace := totalAutoHits > 0 && totalAutoHits*2 >= totalAutoPairs
	for i := 0; i+1 < len(lines); i++ {
		line, next := lines[i], lines[i+1]
		st := rowStats[i]
		if st.hasSpace || line.nativeWidth <= 0 || strings.HasSuffix(line.text, "\n") || next.leadingSpaceCount != 0 {
			continue
		}
		nextUnit := next.firstUnitAdv
		if nextUnit <= 0 {
			nextUnit = next.firstAdv
		}
		if nextUnit <= 0 {
			continue
		}
		nextUnitSynExtra := 0.0
		if len(next.items) > 0 {
			if next.items[0].synBold {
				if next.firstUnitAdv > 0 {
					nextUnitSynExtra += next.items[0].synBoldFirstUnitExtra
				} else {
					nextUnitSynExtra += next.items[0].synBoldFirstExtra
				}
			}
			if next.firstUnitAdv > 0 {
				unitOpen := next.items[0].firstUnitOpen
				for j := 1; j < len(next.items) && unitOpen; j++ {
					if !paragraphFirstUnitContinues(next.items[j-1], next.items[j]) {
						break
					}
					if next.items[j].synBold {
						nextUnitSynExtra += next.items[j].synBoldFirstUnitExtra
					}
					unitOpen = next.items[j].firstUnitOpen
				}
			}
		}
		autoW := 0.0
		if autoSpace {
			rs := []rune(line.text)
			for k := 0; k+1 < len(rs); k++ {
				if isEastAsianAutoSpacePair(rs[k], rs[k+1]) {
					autoW += line.size * 0.25
				}
			}
		}
		indent := 0.0
		if i == 0 {
			indent = preFirstIndent
		}
		lastExtra := 0.0
		if len(line.items) > 0 && line.items[len(line.items)-1].synBold {
			lastExtra = line.items[len(line.items)-1].synBoldLastExtra
		}
		gapSynExtra := math.Max(0, st.extraWidth-lastExtra)
		baseW := indent + line.nativeWidth + autoW
		synW := baseW + gapSynExtra
		actualW := lineBodyRight(line) - preLeft
		if gapSynExtra > preMaxSize*0.15 && baseW+nextUnit <= actualW-preMaxSize*0.08 && synW+nextUnit+nextUnitSynExtra > actualW-preMaxSize*0.05 && actualW >= synW-preMaxSize*0.05 {
			return true
		}
	}
	return false
}

// objectBoundaryBox 解析对象自身的页面Boundary边界
// 入参: object 图形对象
// 返回: Box 对象边界, bool 是否有效
func objectBoundaryBox(object GraphicObject) (Box, bool) {
	boundary, _ := editorGeometry(object)
	if boundary == "" {
		return Box{}, false
	}
	box, err := ParseBox(boundary)
	if err != nil || !finite(box.X) || !finite(box.Y) || !finite(box.W) || !finite(box.H) || box.W <= 0 || box.H <= 0 {
		return Box{}, false
	}
	return box, true
}

// newParagraphObstacleIndex 构建按bounds.Y排序并含prefixMaxY剪枝表与独立引导符切片的障碍物索引
// 入参: obstacles 原始障碍物列表
// 返回: paragraphObstacleIndex 障碍物查询索引
func newParagraphObstacleIndex(obstacles []paragraphObstacle) paragraphObstacleIndex {
	if len(obstacles) == 0 {
		return paragraphObstacleIndex{}
	}
	items := make([]paragraphObstacle, 0, len(obstacles))
	for _, obs := range obstacles {
		if obs.bounds.W > 0 && obs.bounds.H > 0 {
			items = append(items, obs)
		}
	}
	if len(items) == 0 {
		return paragraphObstacleIndex{}
	}
	slices.SortFunc(items, func(a, b paragraphObstacle) int {
		if a.bounds.Y < b.bounds.Y {
			return -1
		}
		if a.bounds.Y > b.bounds.Y {
			return 1
		}
		if a.bounds.X < b.bounds.X {
			return -1
		}
		if a.bounds.X > b.bounds.X {
			return 1
		}
		return 0
	})
	prefixMaxY := make([]float64, len(items))
	var leaders []paragraphObstacle
	maxBottom := items[0].bounds.Y + items[0].bounds.H
	for i, obs := range items {
		bottom := obs.bounds.Y + obs.bounds.H
		if bottom > maxBottom {
			maxBottom = bottom
		}
		prefixMaxY[i] = maxBottom
		if obs.isLeader {
			leaders = append(leaders, obs)
		}
	}
	return paragraphObstacleIndex{items: items, prefixMaxY: prefixMaxY, leaders: leaders}
}

// hasVerticalBarrier 判断同一行两段文字之间是否存在竖线或图片阻隔
// 入参: left 左段右边缘, right 右段左边缘, top 行顶, bottom 行底, obstacles 非文本阻隔索引
// 返回: bool 是否存在垂直阻隔
func hasVerticalBarrier(left, right, top, bottom float64, obstacles *paragraphObstacleIndex) bool {
	if right <= left || obstacles == nil || len(obstacles.items) == 0 {
		return false
	}
	start, end := obstacles.rangeY(top, bottom)
	if start >= end {
		return false
	}
	gapBox := Box{X: left, Y: top, W: right - left, H: bottom - top}
	for _, obs := range obstacles.items[start:end] {
		if !boxesIntersect(obs.bounds, gapBox) {
			continue
		}
		if obs.isImage {
			return true
		}
		if obs.bounds.H >= (bottom-top)*0.7 && obs.bounds.W <= math.Max(1.5, right-left) {
			return true
		}
	}
	return false
}

// hasHorizontalBarrier 判断上下两行之间是否存在表格横线、分隔线或插图阻隔
// 入参: upper 上行, lower 下行, obstacles 非文本阻隔索引
// 返回: bool 是否存在水平阻隔
func hasHorizontalBarrier(upper, lower paragraphLine, obstacles *paragraphObstacleIndex) bool {
	if obstacles == nil || len(obstacles.items) == 0 {
		return false
	}
	x1 := math.Min(upper.left, lower.left)
	x2 := math.Max(upper.right, lower.right)
	width := x2 - x1
	if width <= 0 {
		return false
	}
	yTop := upper.endBaseline + math.Max(0.35, upper.size*0.12)
	yBottom := lower.baseline - lower.size*0.75
	if yBottom <= yTop {
		yTop = upper.endBaseline + 0.25
		yBottom = lower.baseline - lower.size*0.55
	}
	if yBottom <= yTop {
		return false
	}
	start, end := obstacles.rangeY(yTop, yBottom)
	if start >= end {
		return false
	}
	band := Box{X: x1, Y: yTop, W: width, H: yBottom - yTop}
	for _, obs := range obstacles.items[start:end] {
		if !boxesIntersect(obs.bounds, band) {
			continue
		}
		if obs.isImage {
			return true
		}
		overlapX := math.Min(obs.bounds.X+obs.bounds.W, x2) - math.Max(obs.bounds.X, x1)
		if overlapX >= width*0.3 && obs.bounds.H <= math.Max(2.5, (yBottom-yTop)*1.5) {
			return true
		}
	}
	return false
}

// buildParagraphLines 将同容器候选文字按基线聚类并按列间距和竖向阻隔切分为逻辑行段
// 入参: candidates 候选文字列表, obstacles 非文本阻隔索引, seedPos 种子在候选中的下标
// 返回: []paragraphLine 按垂直阅读顺序排列的行段列表, int 种子所在行段下标
func buildParagraphLines(candidates []paragraphCandidate, obstacles *paragraphObstacleIndex, seedPos int) ([]paragraphLine, int) {
	var singles, multis []int
	for i, c := range candidates {
		if c.multiLine {
			multis = append(multis, i)
		} else {
			singles = append(singles, i)
		}
	}
	sortByBaseline := func(idxs []int) {
		slices.SortFunc(idxs, func(a, b int) int {
			if candidates[a].baseline < candidates[b].baseline {
				return -1
			}
			if candidates[a].baseline > candidates[b].baseline {
				return 1
			}
			if candidates[a].left < candidates[b].left {
				return -1
			}
			if candidates[a].left > candidates[b].left {
				return 1
			}
			return 0
		})
	}
	sortByBaseline(singles)
	sortByBaseline(multis)
	type lineEntry struct {
		line    paragraphLine
		hasSeed bool
	}
	var entries []lineEntry
	hasAdjacentLeader := func(b Box, size float64) bool {
		if obstacles == nil || len(obstacles.leaders) == 0 {
			return false
		}
		reach := math.Max(size*4.0, 6.0)
		bBottom := b.Y + b.H
		boxRight := b.X + b.W
		for _, obs := range obstacles.leaders {
			if obs.bounds.Y >= bBottom {
				break
			}
			if obs.bounds.Y+obs.bounds.H <= b.Y {
				continue
			}
			overlapY := math.Min(bBottom, obs.bounds.Y+obs.bounds.H) - math.Max(b.Y, obs.bounds.Y)
			minH := math.Min(b.H, obs.bounds.H)
			if minH <= 0 || overlapY < minH*0.5 {
				continue
			}
			obsRight := obs.bounds.X + obs.bounds.W
			if obs.bounds.X < boxRight && obsRight > b.X {
				return true
			}
			if obs.bounds.X >= boxRight && obs.bounds.X-boxRight <= reach && !hasVerticalBarrier(boxRight, obs.bounds.X, math.Min(b.Y, obs.bounds.Y), math.Max(bBottom, obs.bounds.Y+obs.bounds.H), obstacles) {
				return true
			}
			if b.X >= obsRight && b.X-obsRight <= reach && !hasVerticalBarrier(obsRight, b.X, math.Min(b.Y, obs.bounds.Y), math.Max(bBottom, obs.bounds.Y+obs.bounds.H), obstacles) {
				return true
			}
		}
		return false
	}
	for _, idx := range multis {
		c := candidates[idx]
		line := singleCandidateLine(c)
		if !line.hasLeader {
			line.hasLeader = hasAdjacentLeader(line.bounds, line.size)
		}
		entries = append(entries, lineEntry{line: line, hasSeed: idx == seedPos})
	}
	for start := 0; start < len(singles); {
		first := candidates[singles[start]]
		end := start + 1
		prevY, prevSize := first.baseline, first.size
		for end < len(singles) {
			next := candidates[singles[end]]
			if next.baseline-prevY > selectionLineTolerance(prevSize, next.size) {
				break
			}
			prevY, prevSize = next.baseline, next.size
			end++
		}
		row := singles[start:end]
		slices.SortStableFunc(row, func(a, b int) int {
			if candidates[a].left < candidates[b].left {
				return -1
			}
			if candidates[a].left > candidates[b].left {
				return 1
			}
			return 0
		})
		segStart := 0
		for segStart < len(row) {
			segEnd := segStart + 1
			for segEnd < len(row) {
				prev := candidates[row[segEnd-1]]
				curr := candidates[row[segEnd]]
				if prev.leader || curr.leader {
					break
				}
				maxSize := math.Max(prev.size, curr.size)
				gap := curr.left - prev.right
				if gap > maxSize*2.2 || gap < -maxSize*0.18 {
					break
				}
				top := math.Min(prev.bounds.Y, curr.bounds.Y)
				bottom := math.Max(prev.bounds.Y+prev.bounds.H, curr.bounds.Y+curr.bounds.H)
				if hasVerticalBarrier(prev.right, curr.left, top, bottom, obstacles) {
					break
				}
				segEnd++
			}
			seg := paragraphLine{lineCount: 1}
			hasSeed := false
			allSingleLine := true
			totalNonSpace := 0
			lastNonSpaceIdx := -1
			unitOpen := false
			var sb strings.Builder
			for k := segStart; k < segEnd; k++ {
				candIdx := row[k]
				c := candidates[candIdx]
				if candIdx == seedPos {
					hasSeed = true
				}
				if c.multiLine || c.nativeWidth <= 0 {
					allSingleLine = false
				}
				totalNonSpace += c.nonSpaceCount
				if c.nonSpaceCount > 0 {
					lastNonSpaceIdx = len(seg.items)
				}
				seg.items = append(seg.items, c)
				seg.bounds = unionTextBox(seg.bounds, c.bounds)
				if k == segStart {
					seg.baseline = c.baseline
					seg.left = c.left
					seg.minLeft = c.minLeft
					seg.visibleLeft = c.visibleLeft
					seg.leadingSpaceWidth = c.leadingSpaceWidth
					seg.leadingSpaceCount = c.leadingSpaceCount
					seg.firstAdv = c.firstAdvance
					seg.firstUnitAdv = c.firstUnitAdvance
					unitOpen = c.firstUnitOpen
				} else {
					if c.minLeft < seg.minLeft {
						seg.minLeft = c.minLeft
					}
					if unitOpen {
						if paragraphFirstUnitContinues(candidates[row[k-1]], c) {
							seg.firstUnitAdv += c.firstUnitAdvance
							unitOpen = c.firstUnitOpen
						} else {
							unitOpen = false
						}
					}
				}
				seg.endBaseline = math.Max(seg.endBaseline, c.endBaseline)
				if c.right > seg.right {
					seg.right = c.right
				}
				seg.lastRight = seg.right
				if c.size > seg.size {
					seg.size = c.size
				}
				if c.descent > seg.descent {
					seg.descent = c.descent
				}
				if allSingleLine {
					if k > segStart {
						prevCand := candidates[row[k-1]]
						if prevCand.trailingSpaceCount > 0 {
							seg.nativeWidth += prevCand.trailingSpaceAdv
							seg.charGaps += prevCand.trailingSpaceCount
						}
						seg.charGaps++
					}
					seg.nativeWidth += c.nativeWidth
					seg.charGaps += c.charGaps
				}
				sb.WriteString(c.text)
			}
			seg.hangRight = seg.right
			if allSingleLine && totalNonSpace >= 2 && lastNonSpaceIdx >= 0 {
				lastItem := seg.items[lastNonSpaceIdx]
				if lastItem.hangRight > 0 && lastItem.hangRight < lastItem.right {
					prevMax := seg.left
					for i := 0; i < lastNonSpaceIdx; i++ {
						if seg.items[i].right > prevMax {
							prevMax = seg.items[i].right
						}
					}
					if hr := math.Max(prevMax, lastItem.hangRight); hr > seg.left && hr < seg.right {
						seg.hangRight = hr
					}
				}
			}
			if !allSingleLine {
				seg.nativeWidth = 0
				seg.charGaps = 0
			}
			seg.text = sb.String()
			seg.dominantColor, seg.dominantSize, seg.allBold, seg.hasBold = summarizeParagraphLineStyle(seg.items)
			for _, item := range seg.items {
				if item.leader {
					seg.hasLeader = true
					break
				}
			}
			if !seg.hasLeader {
				seg.hasLeader = containsLeaderRun(seg.text) || hasAdjacentLeader(seg.bounds, seg.size)
			}
			entries = append(entries, lineEntry{line: seg, hasSeed: hasSeed})
			segStart = segEnd
		}
		start = end
	}
	slices.SortStableFunc(entries, func(a, b lineEntry) int {
		if a.line.baseline < b.line.baseline {
			return -1
		}
		if a.line.baseline > b.line.baseline {
			return 1
		}
		if a.line.left < b.line.left {
			return -1
		}
		if a.line.left > b.line.left {
			return 1
		}
		return 0
	})
	lines := make([]paragraphLine, len(entries))
	seedLine := -1
	for i, entry := range entries {
		lines[i] = entry.line
		if entry.hasSeed {
			seedLine = i
		}
	}
	return lines, seedLine
}

// isHangingEndPunct 判断字符是否属于版心行尾允许悬挂溢出的常见标点
// 入参: r 字符码点
// 返回: bool 是否为行尾可悬挂标点
func isHangingEndPunct(r rune) bool {
	switch r {
	case '。', '，', '、', '；', '：', '！', '？', '”', '’', '）', '】', '》', '」', '』', '〉', '〕', '〗', '．',
		'.', ',', ';', ':', '!', '?', ')', ']', '"', '\'':
		return true
	}
	return false
}

// endsWithSentencePunctuation 判断行尾非空字符是否为常见句末标点
// 入参: text 行文本
// 返回: bool 是否以句末标点结束
func endsWithSentencePunctuation(text string) bool {
	trimmed := strings.TrimRightFunc(text, unicode.IsSpace)
	if trimmed == "" {
		return false
	}
	runes := []rune(trimmed)
	switch runes[len(runes)-1] {
	case '。', '！', '？', '；', '：', '.', '!', '?', ';', ':':
		return true
	}
	return false
}

// expandParagraphLines 从种子行段向上和向下贪心聚合属于同一逻辑段落的相邻行段
// 入参: lines 全容器逻辑行段列表, seedLine 种子行段下标, obstacles 非文本阻隔索引, usedLines 可选已归属行段标记
// 返回: []paragraphLine 按从上到下排列的段落行段列表, []int 选中行段在lines中的下标列表
func expandParagraphLines(lines []paragraphLine, seedLine int, obstacles *paragraphObstacleIndex, usedLines []bool) ([]paragraphLine, []int) {
	selected := []paragraphLine{lines[seedLine]}
	selectedIdxs := []int{seedLine}
	paraLeft := lines[seedLine].minLeft
	paraRight := lines[seedLine].right
	var spacings []float64
	alignMode := ""
	avgSpacing := func() float64 {
		if len(spacings) == 0 {
			return 0
		}
		sum := 0.0
		for _, v := range spacings {
			sum += v
		}
		return sum / float64(len(spacings))
	}
	styleCompatible := func(upper, lower paragraphLine) bool {
		if upper.hasLeader || lower.hasLeader {
			return false
		}
		if upper.dominantColor != lower.dominantColor {
			return false
		}
		if upper.allBold && !lower.hasBold || lower.allBold && !upper.hasBold {
			return false
		}
		upperDom, lowerDom := upper.dominantSize, lower.dominantSize
		if upperDom <= 0 {
			upperDom = upper.size
		}
		if lowerDom <= 0 {
			lowerDom = lower.size
		}
		maxDom := math.Max(upperDom, lowerDom)
		minDom := math.Min(upperDom, lowerDom)
		if minDom <= 0 || maxDom/minDom > 1.08 {
			return false
		}
		maxSize := math.Max(upper.size, lower.size)
		minSize := math.Min(upper.size, lower.size)
		return minSize > 0 && maxSize/minSize <= 1.18
	}
	compatible := func(upper, lower paragraphLine, allowUpperIndent bool) (float64, string, bool) {
		if !styleCompatible(upper, lower) {
			return 0, "", false
		}
		dy := lower.baseline - upper.endBaseline
		maxSize := math.Max(upper.size, lower.size)
		if dy < maxSize*0.85 || dy > maxSize*2.45 {
			return 0, "", false
		}
		if avg := avgSpacing(); avg > 0 && math.Abs(dy-avg) > math.Max(1.2, avg*0.3) {
			return 0, "", false
		}
		overlap := math.Min(upper.right, lower.right) - math.Max(upper.minLeft, lower.minLeft)
		if overlap <= 0 {
			return 0, "", false
		}
		leftDiff := math.Abs(upper.minLeft - lower.minLeft)
		visLeftDiff := math.Abs(upper.visibleLeft - lower.visibleLeft)
		rightDiff := math.Abs(upper.right - lower.right)
		centerDiff := math.Abs((upper.minLeft+upper.right)/2 - (lower.minLeft+lower.right)/2)
		upperHasBigSpace := upper.leadingSpaceWidth > maxSize*0.65
		lowerHasBigSpace := lower.leadingSpaceWidth > maxSize*0.65
		indentDelta := upper.visibleLeft - lower.visibleLeft
		isLeftAligned := leftDiff <= maxSize*0.65 && visLeftDiff <= maxSize*0.65
		isFirstIndent := allowUpperIndent && !lowerHasBigSpace && indentDelta >= maxSize*0.75 && indentDelta <= maxSize*2.8 && (upper.right >= lower.right-maxSize*2.5 || rightDiff <= maxSize*1.2)
		isCenterAligned := !upperHasBigSpace && !lowerHasBigSpace && centerDiff <= maxSize*0.65
		isRightAligned := !upperHasBigSpace && !lowerHasBigSpace && rightDiff <= maxSize*0.65
		mode := ""
		switch alignMode {
		case "left":
			if !isLeftAligned && !isFirstIndent {
				return 0, "", false
			}
			mode = "left"
		case "center":
			if !isCenterAligned {
				return 0, "", false
			}
			mode = "center"
		case "right":
			if !isRightAligned {
				return 0, "", false
			}
			mode = "right"
		default:
			if isLeftAligned || isFirstIndent {
				mode = "left"
			} else if isCenterAligned {
				mode = "center"
			} else if isRightAligned {
				mode = "right"
			} else {
				return 0, "", false
			}
		}
		if hasHorizontalBarrier(upper, lower, obstacles) {
			return 0, "", false
		}
		return dy, mode, true
	}
	findNext := func(current paragraphLine, down bool) int {
		best := -1
		bestDy := math.MaxFloat64
		for i, cand := range lines {
			var dy float64
			if down {
				dy = cand.baseline - current.endBaseline
			} else {
				dy = current.baseline - cand.endBaseline
			}
			if dy <= 0 || dy >= bestDy {
				continue
			}
			overlap := math.Min(current.right, cand.right) - math.Max(current.minLeft, cand.minLeft)
			if overlap <= 0 {
				continue
			}
			maxSize := math.Max(current.size, cand.size)
			if dy > maxSize*3.0 {
				continue
			}
			best = i
			bestDy = dy
		}
		return best
	}
	hasAlignedUpper := func(idx int, lower paragraphLine, dyLower float64) bool {
		curr := lines[idx]
		upperIdx := findNext(curr, false)
		if upperIdx < 0 || usedLines != nil && usedLines[upperIdx] {
			return false
		}
		upper := lines[upperIdx]
		if !styleCompatible(upper, curr) {
			return false
		}
		maxSize := math.Max(upper.size, curr.size)
		dyUpper := curr.baseline - upper.endBaseline
		if dyUpper < maxSize*0.85 || dyUpper > maxSize*2.45 {
			return false
		}
		if dyLower > 0 && dyUpper > dyLower*1.25 && dyUpper-dyLower > 1.0 {
			return false
		}
		sameLeft := math.Abs(upper.minLeft-curr.minLeft) <= maxSize*0.65 && math.Abs(upper.visibleLeft-curr.visibleLeft) <= maxSize*0.65
		upperIndent := upper.visibleLeft - curr.visibleLeft
		isFirstIndentUpper := upper.leadingSpaceWidth <= maxSize*0.65 && upperIndent >= maxSize*0.75 && upperIndent <= maxSize*2.8 && upper.right >= curr.right-maxSize*2.5
		if !sameLeft && !isFirstIndentUpper {
			return false
		}
		if endsWithSentencePunctuation(upper.text) && math.Max(curr.right, lower.right)-upper.lastRight > maxSize*2.2 {
			return false
		}
		return !hasHorizontalBarrier(upper, curr, obstacles)
	}
	isCenteredOrRightPair := func(upper, lower paragraphLine, maxSize float64) bool {
		if upper.leadingSpaceWidth > maxSize*0.65 || lower.leadingSpaceWidth > maxSize*0.65 {
			return false
		}
		centerDiff := math.Abs((upper.minLeft+upper.right)/2 - (lower.minLeft+lower.right)/2)
		if centerDiff <= maxSize*0.65 {
			return true
		}
		rightDiff := math.Abs(upper.right - lower.right)
		if rightDiff <= maxSize*0.65 && !strings.ContainsAny(upper.text, "：:") && !endsWithSentencePunctuation(upper.text) {
			indentDelta := lower.visibleLeft - upper.visibleLeft
			if indentDelta >= maxSize*0.75 && indentDelta <= maxSize*2.8 && upper.right-upper.minLeft >= maxSize*15 {
				return false
			}
			return true
		}
		return false
	}
	for {
		curr := selected[len(selected)-1]
		nextIdx := findNext(curr, true)
		if nextIdx < 0 || usedLines != nil && usedLines[nextIdx] {
			break
		}
		next := lines[nextIdx]
		maxSize := math.Max(curr.size, next.size)
		if endsWithSentencePunctuation(curr.text) && next.right-curr.lastRight > maxSize*2.2 {
			break
		}
		if next.right-curr.lastRight > maxSize*2.2 || next.visibleLeft-curr.visibleLeft >= maxSize*0.75 {
			if belowIdx := findNext(next, true); belowIdx >= 0 && (usedLines == nil || !usedLines[belowIdx]) {
				below := lines[belowIdx]
				belowSize := math.Max(next.size, below.size)
				dyBelow := below.baseline - next.endBaseline
				nextIndent := next.visibleLeft - below.visibleLeft
				if styleCompatible(next, below) && dyBelow >= belowSize*0.85 && dyBelow <= belowSize*2.45 &&
					nextIndent >= belowSize*0.75 && nextIndent <= belowSize*2.8 &&
					!hasHorizontalBarrier(next, below, obstacles) &&
					(next.right-curr.lastRight > maxSize*2.2 || math.Abs(below.visibleLeft-curr.visibleLeft) <= maxSize*0.65) {
					break
				}
			}
		}
		allowCenterOrRight := alignMode == "center" || alignMode == "right" || (alignMode == "" && !hasAlignedUpper(seedLine, next, next.baseline-curr.endBaseline) && isCenteredOrRightPair(curr, next, maxSize))
		if alignMode != "center" && len(selected) >= 2 && paraRight-curr.lastRight > maxSize*2.2 && (endsWithSentencePunctuation(curr.text) || curr.lastRight-curr.minLeft < (paraRight-paraLeft)*0.75) {
			break
		}
		if !allowCenterOrRight && ((next.left-paraLeft >= maxSize*0.75 && next.left-curr.minLeft >= maxSize*0.75) || (next.visibleLeft-paraLeft >= maxSize*0.75 && next.visibleLeft-curr.visibleLeft >= maxSize*0.75)) {
			break
		}
		dy, mode, ok := compatible(curr, next, len(selected) == 1 && !hasAlignedUpper(seedLine, next, next.baseline-curr.endBaseline))
		if !ok {
			break
		}
		if alignMode == "" {
			alignMode = mode
		}
		selected = append(selected, next)
		selectedIdxs = append(selectedIdxs, nextIdx)
		spacings = append(spacings, dy)
		if next.minLeft < paraLeft {
			paraLeft = next.minLeft
		}
		if next.right > paraRight {
			paraRight = next.right
		}
	}
	for {
		curr := selected[0]
		if alignMode != "center" && alignMode != "right" && len(selected) >= 2 && (curr.left-selected[1].minLeft >= math.Max(curr.size, selected[1].size)*0.75 || curr.visibleLeft-selected[1].visibleLeft >= math.Max(curr.size, selected[1].size)*0.75) {
			break
		}
		prevIdx := findNext(curr, false)
		if prevIdx < 0 || usedLines != nil && usedLines[prevIdx] {
			break
		}
		prev := lines[prevIdx]
		maxSize := math.Max(prev.size, curr.size)
		isCenterPair := prev.leadingSpaceWidth <= maxSize*0.65 && curr.leadingSpaceWidth <= maxSize*0.65 && math.Abs((prev.minLeft+prev.right)/2-(curr.minLeft+curr.right)/2) <= maxSize*0.65
		allowCenterOrRight := alignMode == "center" || alignMode == "right" || (alignMode == "" && isCenteredOrRightPair(prev, curr, maxSize))
		if alignMode != "center" && !(alignMode == "" && isCenterPair) && paraRight-prev.lastRight > maxSize*2.2 && (endsWithSentencePunctuation(prev.text) || prev.lastRight-prev.minLeft < (paraRight-paraLeft)*0.78) {
			break
		}
		if !allowCenterOrRight && len(selected) == 1 && (curr.left-prev.minLeft >= maxSize*0.75 || curr.visibleLeft-prev.visibleLeft >= maxSize*0.75) {
			break
		}
		dy, mode, ok := compatible(prev, curr, !hasAlignedUpper(prevIdx, curr, curr.baseline-prev.endBaseline))
		if !ok {
			break
		}
		if alignMode == "" {
			alignMode = mode
		}
		selected = append([]paragraphLine{prev}, selected...)
		selectedIdxs = append([]int{prevIdx}, selectedIdxs...)
		spacings = append(spacings, dy)
		if prev.minLeft < paraLeft {
			paraLeft = prev.minLeft
		}
		if prev.right > paraRight {
			paraRight = prev.right
		}
	}
	return selected, selectedIdxs
}

// paragraphContentRight 计算去除行尾悬挂标点外溢后的主体对齐右边界
// 入参: lines 段落行列表, paraLeft 段落左边界, paraRight 段落最大右边界, maxSize 最大字号
// 返回: float64 主体对齐右边界, bool 是否存在行尾悬挂标点外溢
func paragraphContentRight(lines []paragraphLine, paraLeft, paraRight, maxSize float64) (float64, bool) {
	if len(lines) < 2 || maxSize <= 0 {
		return paraRight, false
	}
	nonHangMax := paraLeft
	for _, line := range lines {
		r := line.hangRight
		if r <= 0 || r > line.right {
			r = line.right
		}
		if r > nonHangMax {
			nonHangMax = r
		}
	}
	if nonHangMax > paraLeft && paraRight-nonHangMax > maxSize*0.16 && paraRight-nonHangMax <= maxSize*1.25 {
		return nonHangMax, true
	}
	return paraRight, false
}

// detectParagraphAlign 根据行起止边界、中心位置与字符拉伸特征推断段落对齐方式
// 入参: lines 段落行列表, paraLeft 段落左边界, paraRight 段落右边界, firstIndent 首行缩进, maxSize 最大字号
// 返回: string 对齐方式（left、center、right或justify）
func detectParagraphAlign(lines []paragraphLine, paraLeft, paraRight, firstIndent, maxSize float64) string {
	if len(lines) < 2 {
		return "left"
	}
	tol := maxSize * 0.65
	tightTol := maxSize * 0.18
	center := (paraLeft + paraRight) / 2
	allLeft, allRight, allCenter := true, true, true
	maxLeftErr, maxRightErr, maxCenterErr := 0.0, 0.0, 0.0
	fullRightCount := 0
	for i, line := range lines {
		expectedLeft := paraLeft
		if i == 0 && firstIndent > 0 {
			expectedLeft += firstIndent
		}
		leftErr := math.Abs(line.left - expectedLeft)
		rightErr := math.Abs(line.right - paraRight)
		centerErr := math.Abs((line.left+line.right)/2 - center)
		if leftErr > maxLeftErr {
			maxLeftErr = leftErr
		}
		if rightErr > maxRightErr {
			maxRightErr = rightErr
		}
		if centerErr > maxCenterErr {
			maxCenterErr = centerErr
		}
		if leftErr > tol {
			allLeft = false
		}
		if rightErr > tol {
			allRight = false
		} else if i < len(lines)-1 {
			fullRightCount++
		}
		if centerErr > tol {
			allCenter = false
		}
	}
	if maxLeftErr > tightTol {
		if allCenter && maxCenterErr <= tightTol && maxCenterErr < maxLeftErr*0.5 {
			return "center"
		}
		if allRight && maxRightErr <= tightTol && maxRightErr < maxLeftErr*0.5 {
			return "right"
		}
	}
	justifyRight := paraRight
	if allLeft && fullRightCount < len(lines)-1 {
		if bodyRight, hasHang := paragraphContentRight(lines, paraLeft, paraRight, maxSize); hasHang {
			hangFullCount := 0
			for i := 0; i < len(lines)-1; i++ {
				line := lines[i]
				if math.Abs(line.right-bodyRight) <= tol || (line.hangRight > 0 && line.hangRight < line.right && line.right >= bodyRight-tol && line.hangRight <= bodyRight+tol) {
					hangFullCount++
				}
			}
			if hangFullCount >= len(lines)-1 {
				fullRightCount = hangFullCount
				justifyRight = bodyRight
			}
		}
	}
	if allLeft && fullRightCount >= len(lines)-1 {
		if len(lines) >= 3 {
			return "justify"
		}
		first, second := lines[0], lines[1]
		unitAdv := second.firstUnitAdv
		if unitAdv <= 0 {
			unitAdv = second.firstAdv
		}
		softWrap := !strings.HasSuffix(first.text, "\n") && second.leadingSpaceCount == 0 && first.lastRight+unitAdv >= justifyRight-maxSize*0.65
		if softWrap && first.nativeWidth > 0 && first.charGaps >= 4 {
			stretch0 := (first.right - first.left) - first.nativeWidth
			avg0 := stretch0 / float64(first.charGaps)
			avg1 := 0.0
			if second.nativeWidth > 0 && second.charGaps > 0 {
				avg1 = ((second.right - second.left) - second.nativeWidth) / float64(second.charGaps)
			}
			secondBodyRight := second.right
			if second.hangRight > 0 && second.hangRight < second.right && justifyRight < paraRight {
				secondBodyRight = second.hangRight
			}
			if stretch0 >= maxSize*0.12 && avg0 >= maxSize*0.004 && (avg0 > avg1+maxSize*0.003 || math.Abs(secondBodyRight-justifyRight) <= maxSize*0.25) {
				return "justify"
			}
		}
	}
	if allLeft {
		return "left"
	}
	if allCenter {
		return "center"
	}
	if allRight {
		return "right"
	}
	return "left"
}

// detectParagraphLetterSpacing 检测整段各行一致的正向字距设置，不误把两端对齐拉伸当作全段字距
// 入参: lines 段落行列表, maxSize 最大字号
// 返回: float64 推断出的均匀正字距（单位mm）
func detectParagraphLetterSpacing(lines []paragraphLine, maxSize float64) float64 {
	if len(lines) < 2 || maxSize <= 0 {
		return 0
	}
	minAvg, maxAvg := math.Inf(1), math.Inf(-1)
	for _, line := range lines {
		if line.nativeWidth <= 0 || line.charGaps < 3 {
			return 0
		}
		avg := ((line.right - line.left) - line.nativeWidth) / float64(line.charGaps)
		if !finite(avg) || avg < maxSize*0.04 || avg > maxSize*0.35 {
			return 0
		}
		if avg < minAvg {
			minAvg = avg
		}
		if avg > maxAvg {
			maxAvg = avg
		}
	}
	if maxAvg-minAvg > maxSize*0.035 {
		return 0
	}
	return math.Round(minAvg*100) / 100
}

// needsJoinSpace 判断软折行拼接的两行文本之间是否需要补充空格以防英文数字粘连
// 入参: left 上行文本, right 下行文本
// 返回: bool 是否需要补空格
func needsJoinSpace(left, right string) bool {
	if left == "" || right == "" {
		return false
	}
	lr := []rune(left)
	rr := []rune(right)
	a, b := lr[len(lr)-1], rr[0]
	if unicode.IsSpace(a) || unicode.IsSpace(b) || a == '-' {
		return false
	}
	isLatinWord := func(r rune) bool {
		return !isCJKTextRune(r) && (unicode.IsLetter(r) || unicode.IsDigit(r))
	}
	isWesternBreakPunct := func(r rune) bool {
		switch r {
		case ',', ';', ':', '.', ')', ']', '!', '?':
			return true
		}
		return false
	}
	return (isLatinWord(a) || isWesternBreakPunct(a)) && isLatinWord(b)
}

// paragraphSelectionIDs 将文本选区格式化为标准对象路径标识列表
// 入参: selection 文本选区
// 返回: []string 标准对象或模板成员路径标识列表
func paragraphSelectionIDs(selection TextSelection) []string {
	if selection.Root == nil {
		return slices.Clone(selection.IDs)
	}
	var prefix string
	switch {
	case selection.Root.Template != "":
		prefix = "template:" + url.QueryEscape(selection.Root.Template)
	case selection.Root.Annotation != "":
		prefix = "annotation:" + selection.Root.Annotation
	default:
		prefix = selection.Root.ID
	}
	for _, child := range selection.Root.Children {
		prefix += "/" + strconv.Itoa(child)
	}
	ids := make([]string, len(selection.Indexes))
	for i, idx := range selection.Indexes {
		ids[i] = prefix + "/" + strconv.Itoa(idx)
	}
	return ids
}

// paragraphReflowWidth 计算流式重排段落框宽，在保留原断行位置的前提下容纳轻微标点压缩与跨引擎子像素测量偏差
// 入参: lines 段落视觉行列表, softWrapped 各行是否软换行标记, paraLeft 段落左边界, paraRight 段落右边界, firstIndent 首行缩进, letterSpacing 字距, wordSpacing 空格附加间距, maxSize 最大字号, autoSpace 是否启用中西文自动微距, compressPunct 是否启用标点挤压
// 返回: float64 安全的段落重排框宽（单位mm）
func paragraphReflowWidth(lines []paragraphLine, softWrapped []bool, paraLeft, paraRight, firstIndent, letterSpacing, wordSpacing, maxSize float64, autoSpace, compressPunct bool) float64 {
	baseW := math.Max(maxSize, paraRight-paraLeft+0.05)
	if len(lines) < 2 || maxSize <= 0 || compressPunct {
		return baseW
	}
	lineAutoSpaceW := func(line paragraphLine) float64 {
		if !autoSpace {
			return 0
		}
		extra := 0.0
		rs := []rune(line.text)
		for k := 0; k+1 < len(rs); k++ {
			if isEastAsianAutoSpacePair(rs[k], rs[k+1]) {
				extra += line.size * 0.25
			}
		}
		return extra
	}
	lineWordSpaceW := func(line paragraphLine) float64 {
		if wordSpacing == 0 {
			return 0
		}
		return float64(strings.Count(strings.TrimRight(line.text, " "), " ")) * wordSpacing
	}
	maxSafeW := baseW + maxSize*0.8
	for i := 0; i+1 < len(lines); i++ {
		if !softWrapped[i] || lines[i].nativeWidth <= 0 {
			continue
		}
		nextUnit := lines[i+1].firstUnitAdv
		if nextUnit <= 0 {
			nextUnit = lines[i+1].firstAdv
		}
		if nextUnit <= 0 {
			continue
		}
		indent := 0.0
		if i == 0 {
			indent = firstIndent
		}
		natW := indent + lines[i].nativeWidth + lineAutoSpaceW(lines[i]) + lineWordSpaceW(lines[i]) + float64(lines[i].charGaps)*letterSpacing
		noPull := natW + nextUnit - math.Min(0.2, nextUnit*0.25)
		if noPull > baseW && noPull < maxSafeW {
			maxSafeW = noPull
		}
	}
	subpixelPad := math.Max(0.25, maxSize*0.06)
	width := baseW
	for i, line := range lines {
		if line.nativeWidth <= 0 {
			continue
		}
		indent := 0.0
		if i == 0 {
			indent = firstIndent
		}
		natW := indent + line.nativeWidth + lineAutoSpaceW(line) + lineWordSpaceW(line) + float64(line.charGaps)*letterSpacing
		if natW+0.05 <= maxSafeW {
			cand := math.Min(natW+subpixelPad, maxSafeW)
			if cand > width {
				width = cand
			}
		}
	}
	return width
}

// rangeY 通过两次二分查找剪枝定位与垂直区间(yTop, yBottom)可能重叠的障碍物切片范围
// 入参: yTop 区间顶边, yBottom 区间底边
// 返回: int 起始下标, int 结束下标(不含)
func (idx *paragraphObstacleIndex) rangeY(yTop, yBottom float64) (int, int) {
	if idx == nil || len(idx.items) == 0 || yBottom <= yTop {
		return 0, 0
	}
	lo, hi := 0, len(idx.items)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if idx.items[mid].bounds.Y < yBottom {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	end := lo
	if end == 0 || idx.prefixMaxY[end-1] <= yTop {
		return 0, 0
	}
	lo, hi = 0, end
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if idx.prefixMaxY[mid] <= yTop {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo, end
}

// paragraphSyntheticBold 查询当前局部资源作用域下指定字体是否需要合成粗体并写入局部缓存
// 入参: fontID 字体标识, cache 当前资源作用域局部缓存，可为nil
// 返回: bool 是否需要合成粗体
func (e *Editor) paragraphSyntheticBold(fontID string, cache map[string]bool) bool {
	if cache == nil {
		synBold, _ := e.richSynthetic(TextFormat{Font: fontID, Bold: true})
		return synBold
	}
	normID := fontID
	if key := editorResourceID(fontID); key != "" {
		normID = key
	}
	if cached, ok := cache[normID]; ok {
		return cached
	}
	synBold, _ := e.richSynthetic(TextFormat{Font: fontID, Bold: true})
	cache[normID] = synBold
	return synBold
}

// DetectTextParagraph 从指定文字对象出发自动探测同容器内逻辑段落并生成流式富文本
// 仅聚合水平正向、无阻隔且Z序安全的文本对象，独立单行或无法聚合时安全回退为单对象段落
// 入参: page 页面索引, seed 种子文字对象路径（支持页面顶层及复合对象内部）
// 返回: TextParagraph 探测到的段落信息, error 路径或对象错误
func (e *Editor) DetectTextParagraph(page int, seed ObjectPath) (TextParagraph, error) {
	return e.detectTextParagraph(page, seed, nil)
}

// DetectTextParagraphs 扫描页面顶层及绑定模板页全部可编辑横排文字并返回去重后的逻辑段落列表
// 入参: page 页面索引
// 返回: []TextParagraph 按阅读顺序排列的逻辑段落, error 页码或读取错误
func (e *Editor) DetectTextParagraphs(page int) ([]TextParagraph, error) {
	return e.DetectTextParagraphsContext(context.Background(), page)
}

// DetectTextParagraphsContext 按Context取消扫描页面顶层及绑定模板页全部可编辑横排文字并返回去重后的逻辑段落列表
// 入参: ctx 取消Context, page 页面索引
// 返回: []TextParagraph 按阅读顺序排列的逻辑段落, error 页码、取消或读取错误
func (e *Editor) DetectTextParagraphsContext(ctx context.Context, page int) ([]TextParagraph, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	restore, err := e.bindPageIndexContext(ctx, page)
	if err != nil {
		return nil, err
	}
	defer restore()
	content, err := e.page(page)
	if err != nil {
		return nil, err
	}
	info, err := e.PageObjectInfo(page)
	if err != nil {
		return nil, err
	}
	totalObjects := 0
	for i := range content.Content.Layer {
		totalObjects += len(content.Content.Layer[i].Objects)
	}
	pageCache := textSelectionPageCache{
		info:           info,
		layers:         make(map[string]*Layer, totalObjects),
		objects:        make(map[string]GraphicObject, totalObjects),
		resolved:       make(map[string]TextObject, totalObjects),
		containers:     make(map[string]*editorXML, totalObjects),
		containerOrder: make(map[textSelectionContainerKey][]int),
	}
	type containerBatch struct {
		layer        *Layer
		indexes      []int
		obstacles    []paragraphObstacle
		obsIndex     paragraphObstacleIndex
		lines        []paragraphLine
		lineByID     map[string]int
		candByID     map[string]paragraphCandidate
		leaderByID   map[string]paragraphCandidate
		hasTextSeeds bool
	}
	var batches []containerBatch
	synBoldCache := make(map[string]bool, 8)
	for li := range content.Content.Layer {
		layer := &content.Content.Layer[li]
		nodes := e.objectOrderNodes(page, layer)
		var parentOrder []*editorXML
		parentGroups := make(map[*editorXML][]int)
		for objIdx, object := range layer.Objects {
			id := editorObjectID(object)
			parent := e.objectOrderParent(nodes, id)
			if _, exists := parentGroups[parent]; !exists {
				parentOrder = append(parentOrder, parent)
			}
			parentGroups[parent] = append(parentGroups[parent], objIdx)
			if id != "" {
				pageCache.layers[id] = layer
				pageCache.objects[id] = object
				pageCache.containers[id] = parent
			}
		}
		for _, parent := range parentOrder {
			groupIndexes := parentGroups[parent]
			pageCache.containerOrder[textSelectionContainerKey{layer: layer, parent: parent}] = groupIndexes
			batch := containerBatch{layer: layer, indexes: groupIndexes}
			var candidates []paragraphCandidate
			for _, layerIdx := range groupIndexes {
				object := layer.Objects[layerIdx]
				id := editorObjectID(object)
				if object.Type != "TextObject" {
					if !paragraphObjectHidden(object) {
						if box, ok := objectBoundaryBox(object); ok {
							batch.obstacles = append(batch.obstacles, paragraphObstacle{bounds: box, isImage: object.Type == "ImageObject"})
						}
					}
					continue
				}
				entry, ok := info[id]
				if !ok || !entry.Capabilities.RewriteText {
					if !paragraphObjectHidden(object) {
						if box, ok := objectBoundaryBox(object); ok {
							batch.obstacles = append(batch.obstacles, paragraphObstacle{bounds: box, isImage: true, isLeader: isLeaderText(object.TextObject.Text())})
						}
					}
					continue
				}
				resolved, err := e.resolveEditorStyle(object, layer.DrawParam)
				if err != nil {
					if !paragraphObjectHidden(object) {
						if box, ok := objectBoundaryBox(object); ok {
							batch.obstacles = append(batch.obstacles, paragraphObstacle{bounds: box, isImage: true, isLeader: isLeaderText(object.TextObject.Text())})
						}
					}
					continue
				}
				box, err := ParseBox(object.TextObject.Boundary)
				if err != nil {
					continue
				}
				pageCache.resolved[id] = *resolved.TextObject
				matrix := TranslationMatrix(box.X, box.Y).Multiply(NewMatrix(object.TextObject.CTM))
				cand, valid := e.makeParagraphCandidateCached(id, entry.Position.Index, entry.Position, *resolved.TextObject, matrix, synBoldCache)
				if !valid {
					if !paragraphObjectHidden(object) {
						if txt := object.TextObject.Text(); strings.TrimSpace(txt) != "" {
							batch.obstacles = append(batch.obstacles, paragraphObstacle{bounds: box, isImage: true, isLeader: isLeaderText(txt)})
						}
					}
					continue
				}
				batch.hasTextSeeds = true
				if cand.leader {
					if batch.leaderByID == nil {
						batch.leaderByID = make(map[string]paragraphCandidate)
					}
					batch.leaderByID[id] = cand
					batch.obstacles = append(batch.obstacles, paragraphObstacle{bounds: cand.bounds, isImage: true, isLeader: true})
					continue
				}
				candidates = append(candidates, cand)
			}
			if !batch.hasTextSeeds {
				continue
			}
			if len(candidates) > 0 {
				batch.obsIndex = newParagraphObstacleIndex(batch.obstacles)
				batch.lines, _ = buildParagraphLines(candidates, &batch.obsIndex, -1)
				batch.lineByID = make(map[string]int, len(candidates))
				batch.candByID = make(map[string]paragraphCandidate, len(candidates))
				for lineIdx, line := range batch.lines {
					for _, item := range line.items {
						batch.lineByID[item.id] = lineIdx
						batch.candByID[item.id] = item
					}
				}
			}
			batches = append(batches, batch)
		}
	}
	snapshot := e.transactionSnapshotSharedSource()
	docID := e.documentIdentity()
	rev := e.revision
	analyze := func(selection TextSelection) (TextSelectionAnalysis, error) {
		analysis, err := snapshot.analyzeTextSelection(page, selection, &pageCache)
		if err != nil {
			return TextSelectionAnalysis{}, err
		}
		analysis.Selection.editor, analysis.Selection.document, analysis.Selection.revision = e, docID, rev
		analysis.Selection.page = page
		return cloneEditorData(analysis), nil
	}
	visited := make(map[string]bool, totalObjects)
	var result []TextParagraph
	for _, batch := range batches {
		usedLines := make([]bool, len(batch.lines))
		for _, layerIdx := range batch.indexes {
			object := batch.layer.Objects[layerIdx]
			if object.Type != "TextObject" {
				continue
			}
			id := object.TextObject.ID
			if visited[id] {
				continue
			}
			if cand, ok := batch.leaderByID[id]; ok {
				paragraph, err := e.buildTextParagraph(page, nil, []paragraphLine{singleCandidateLine(cand)}, cand, analyze)
				if err != nil {
					visited[id] = true
					continue
				}
				for _, memberID := range paragraph.Selection.IDs {
					visited[memberID] = true
				}
				result = append(result, paragraph)
				continue
			}
			lineIdx, ok := batch.lineByID[id]
			if !ok {
				visited[id] = true
				continue
			}
			line := batch.lines[lineIdx]
			if line.hasLeader {
				cand := batch.candByID[id]
				paragraph, err := e.buildTextParagraph(page, nil, []paragraphLine{singleCandidateLine(cand)}, cand, analyze)
				if err != nil {
					visited[id] = true
					continue
				}
				for _, memberID := range paragraph.Selection.IDs {
					visited[memberID] = true
				}
				result = append(result, paragraph)
				continue
			}
			partialVisited := false
			for _, item := range line.items {
				if visited[item.id] {
					partialVisited = true
					break
				}
			}
			if partialVisited {
				paragraph, err := e.detectTextParagraph(page, ObjectPath{ID: id}, visited)
				if err != nil {
					visited[id] = true
					continue
				}
				for _, memberID := range paragraph.Selection.IDs {
					visited[memberID] = true
				}
				result = append(result, paragraph)
				continue
			}
			selectedLines, selectedIdxs := expandParagraphLines(batch.lines, lineIdx, &batch.obsIndex, usedLines)
			paragraph, err := e.buildTextParagraph(page, nil, selectedLines, batch.candByID[id], analyze)
			if err != nil {
				visited[id] = true
				continue
			}
			for _, memberID := range paragraph.Selection.IDs {
				visited[memberID] = true
			}
			for _, idx := range selectedIdxs {
				allVisited := true
				for _, item := range batch.lines[idx].items {
					if !visited[item.id] {
						allVisited = false
						break
					}
				}
				if allVisited {
					usedLines[idx] = true
				}
			}
			result = append(result, paragraph)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if templates, tplErr := e.PageTemplates(page); tplErr == nil && len(templates) > 0 {
		seenTpl := make(map[string]bool, len(templates))
		for _, ref := range templates {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			tplID := ref.TemplateID
			if tplID == "" {
				continue
			}
			tplKey := templateStateKey(tplID)
			if seenTpl[tplKey] {
				continue
			}
			seenTpl[tplKey] = true
			tplParagraphs, err := e.detectTemplateTextParagraphsContext(ctx, page, tplID, &snapshot, &pageCache, docID, rev)
			if err != nil {
				return nil, err
			}
			result = append(result, tplParagraphs...)
		}
	}
	slices.SortStableFunc(result, func(a, b TextParagraph) int {
		if a.Bounds.Y < b.Bounds.Y {
			return -1
		}
		if a.Bounds.Y > b.Bounds.Y {
			return 1
		}
		if a.Bounds.X < b.Bounds.X {
			return -1
		}
		if a.Bounds.X > b.Bounds.X {
			return 1
		}
		return 0
	})
	for start := 0; start < len(result); {
		anchorY := result[start].Bounds.Y
		end := start + 1
		for end < len(result) && result[end].Bounds.Y-anchorY <= 1.0 {
			end++
		}
		slices.SortStableFunc(result[start:end], func(a, b TextParagraph) int {
			if a.Bounds.X < b.Bounds.X {
				return -1
			}
			if a.Bounds.X > b.Bounds.X {
				return 1
			}
			return 0
		})
		start = end
	}
	return result, nil
}

// detectTemplateTextParagraphsContext 扫描单个模板页内全部可编辑横排散行文字并聚合为互斥逻辑段落
// 入参: ctx 取消Context, page 页面索引, tplID 模板标识, snapshot 共享只读事务快照, cache 单页共享选区分析缓存, docID 文档身份, rev 当前修订号
// 返回: []TextParagraph 模板内探测到的逻辑段落, error 取消错误
func (e *Editor) detectTemplateTextParagraphsContext(ctx context.Context, page int, tplID string, snapshot *Editor, cache *textSelectionPageCache, docID editorDocumentIdentity, rev uint64) ([]TextParagraph, error) {
	_, renderer, _, nodes, cleanup, err := e.compositeScopeContext(ctx, page, ObjectPath{Template: tplID})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	defer cleanup()
	if len(nodes) == 0 {
		return nil, nil
	}
	hasText := false
	for _, node := range nodes {
		if node.object.Type == "TextObject" {
			hasText = true
			break
		}
	}
	if !hasText {
		return nil, nil
	}
	members, err := e.measureCompositeMembersOptionsContext(ctx, renderer, nodes, false, true)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	var parentOrder []*editorXML
	parentGroups := make(map[*editorXML][]int)
	for idx, node := range nodes {
		parent := node.span.parent
		if _, exists := parentGroups[parent]; !exists {
			parentOrder = append(parentOrder, parent)
		}
		parentGroups[parent] = append(parentGroups[parent], idx)
	}
	tplRoot := ObjectPath{Template: tplID}
	if cache == nil {
		cache = &textSelectionPageCache{}
	}
	cache.compositeRoot = &tplRoot
	cache.compositeRenderer = renderer
	cache.compositeNodes = nodes
	cache.compositeMembers = members
	cache.compositeGroups = parentGroups
	defer func() {
		cache.compositeRoot = nil
		cache.compositeRenderer = nil
		cache.compositeNodes = nil
		cache.compositeMembers = nil
		cache.compositeGroups = nil
	}()
	analyze := func(selection TextSelection) (TextSelectionAnalysis, error) {
		analysis, err := snapshot.analyzeTextSelection(page, selection, cache)
		if err != nil {
			return TextSelectionAnalysis{}, err
		}
		analysis.Selection.editor, analysis.Selection.document, analysis.Selection.revision = e, docID, rev
		analysis.Selection.page = page
		return cloneEditorData(analysis), nil
	}
	visited := make(map[int]bool, len(nodes))
	var result []TextParagraph
	for _, parent := range parentOrder {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		groupIndexes := parentGroups[parent]
		groupScope := renderer.pageResources
		if len(groupIndexes) > 0 && members[groupIndexes[0]].templateID != "" {
			groupScope = members[groupIndexes[0]].pageScope
		}
		prevScope := e.pageScope
		e.pageScope = groupScope
		synBoldCache := make(map[string]bool, 4)
		var candidates []paragraphCandidate
		var obstacles []paragraphObstacle
		var leaderByIdx map[int]paragraphCandidate
		hasTextSeeds := false
		for _, idx := range groupIndexes {
			member := members[idx]
			if member.Object.Type != "TextObject" {
				if !paragraphObjectHidden(member.Object) && member.Bounds.W > 0 && member.Bounds.H > 0 {
					obstacles = append(obstacles, paragraphObstacle{bounds: member.Bounds, isImage: member.Object.Type == "ImageObject"})
				}
				continue
			}
			if !member.Capabilities.RewriteText {
				if !paragraphObjectHidden(member.Object) && member.Bounds.W > 0 && member.Bounds.H > 0 {
					obstacles = append(obstacles, paragraphObstacle{bounds: member.Bounds, isImage: true, isLeader: isLeaderText(member.Object.TextObject.Text())})
				}
				continue
			}
			cand, valid := e.makeParagraphCandidateCached(member.Object.TextObject.ID, idx, member.Position, *member.Object.TextObject, member.Matrix, synBoldCache)
			if !valid {
				if !paragraphObjectHidden(member.Object) {
					if txt := member.Object.TextObject.Text(); strings.TrimSpace(txt) != "" && member.Bounds.W > 0 && member.Bounds.H > 0 {
						obstacles = append(obstacles, paragraphObstacle{bounds: member.Bounds, isImage: true, isLeader: isLeaderText(txt)})
					}
				}
				continue
			}
			hasTextSeeds = true
			if cand.leader {
				if leaderByIdx == nil {
					leaderByIdx = make(map[int]paragraphCandidate)
				}
				leaderByIdx[idx] = cand
				obstacles = append(obstacles, paragraphObstacle{bounds: cand.bounds, isImage: true, isLeader: true})
				continue
			}
			candidates = append(candidates, cand)
		}
		if !hasTextSeeds {
			e.pageScope = prevScope
			continue
		}
		var lines []paragraphLine
		var lineByIdx map[int]int
		var candByIdx map[int]paragraphCandidate
		obsIndex := newParagraphObstacleIndex(obstacles)
		if len(candidates) > 0 {
			lines, _ = buildParagraphLines(candidates, &obsIndex, -1)
			lineByIdx = make(map[int]int, len(candidates))
			candByIdx = make(map[int]paragraphCandidate, len(candidates))
			for lineIdx, line := range lines {
				for _, item := range line.items {
					lineByIdx[item.index] = lineIdx
					candByIdx[item.index] = item
				}
			}
		}
		usedLines := make([]bool, len(lines))
		for _, idx := range groupIndexes {
			member := members[idx]
			if member.Object.Type != "TextObject" || visited[idx] {
				continue
			}
			if cand, ok := leaderByIdx[idx]; ok {
				paragraph, err := e.buildTextParagraph(page, &tplRoot, []paragraphLine{singleCandidateLine(cand)}, cand, analyze)
				if err != nil {
					visited[idx] = true
					continue
				}
				for _, memberIdx := range paragraph.Selection.Indexes {
					visited[memberIdx] = true
				}
				result = append(result, paragraph)
				continue
			}
			lineIdx, ok := lineByIdx[idx]
			if !ok {
				visited[idx] = true
				continue
			}
			line := lines[lineIdx]
			if line.hasLeader {
				cand := candByIdx[idx]
				paragraph, err := e.buildTextParagraph(page, &tplRoot, []paragraphLine{singleCandidateLine(cand)}, cand, analyze)
				if err != nil {
					visited[idx] = true
					continue
				}
				for _, memberIdx := range paragraph.Selection.Indexes {
					visited[memberIdx] = true
				}
				result = append(result, paragraph)
				continue
			}
			partialVisited := false
			for _, item := range line.items {
				if visited[item.index] {
					partialVisited = true
					break
				}
			}
			if partialVisited {
				filtered := make([]paragraphCandidate, 0, len(candidates))
				filteredObs := slices.Clone(obstacles)
				seedPos := -1
				for _, item := range candidates {
					if visited[item.index] && item.index != idx {
						filteredObs = append(filteredObs, paragraphObstacle{bounds: item.bounds, isImage: true, isLeader: item.leader})
						continue
					}
					if item.index == idx {
						seedPos = len(filtered)
					}
					filtered = append(filtered, item)
				}
				if seedPos < 0 {
					visited[idx] = true
					continue
				}
				filteredObsIdx := newParagraphObstacleIndex(filteredObs)
				subLines, subSeedLine := buildParagraphLines(filtered, &filteredObsIdx, seedPos)
				if subSeedLine < 0 {
					visited[idx] = true
					continue
				}
				var chosen []paragraphLine
				if subLines[subSeedLine].hasLeader {
					chosen = []paragraphLine{singleCandidateLine(filtered[seedPos])}
				} else {
					chosen, _ = expandParagraphLines(subLines, subSeedLine, &filteredObsIdx, nil)
				}
				paragraph, err := e.buildTextParagraph(page, &tplRoot, chosen, filtered[seedPos], analyze)
				if err != nil {
					visited[idx] = true
					continue
				}
				for _, memberIdx := range paragraph.Selection.Indexes {
					visited[memberIdx] = true
				}
				result = append(result, paragraph)
				continue
			}
			selectedLines, selectedIdxs := expandParagraphLines(lines, lineIdx, &obsIndex, usedLines)
			paragraph, err := e.buildTextParagraph(page, &tplRoot, selectedLines, candByIdx[idx], analyze)
			if err != nil {
				visited[idx] = true
				continue
			}
			for _, memberIdx := range paragraph.Selection.Indexes {
				visited[memberIdx] = true
			}
			for _, selIdx := range selectedIdxs {
				allVisited := true
				for _, item := range lines[selIdx].items {
					if !visited[item.index] {
						allVisited = false
						break
					}
				}
				if allVisited {
					usedLines[selIdx] = true
				}
			}
			result = append(result, paragraph)
		}
		e.pageScope = prevScope
	}
	return result, nil
}

// validateSelectionOrder 允许无遮挡冲突的非连续Z序选区，阻止跳过与选区重叠的同容器对象
// 入参: page 页面索引, selection 文字选区, parts 选区成员, bounds 选区范围, layer 顶层图层, renderer 复合度量器, nodes 复合节点列表, cache 可选单页只读缓存
// 返回: error 叠压冲突错误
func (e *Editor) validateSelectionOrder(page int, selection TextSelection, parts []TextSelectionPart, bounds Box, layer *Layer, renderer *Renderer, nodes []*editorCompositeNode, cache *textSelectionPageCache) error {
	if len(parts) < 2 {
		return nil
	}
	positions := make([]int, len(parts))
	selected := make(map[int]bool, len(parts))
	for i, part := range parts {
		positions[i] = part.position.Index
		selected[part.position.Index] = true
	}
	slices.Sort(positions)
	contiguous := true
	for i := 1; i < len(positions); i++ {
		if positions[i] != positions[i-1]+1 {
			contiguous = false
			break
		}
	}
	if contiguous {
		return nil
	}
	minPos, maxPos := positions[0], positions[len(positions)-1]
	if selection.Root != nil {
		parent := parts[0].container
		if cache != nil && len(cache.compositeMembers) == len(nodes) {
			if group := cache.compositeGroups[parent]; len(group) != 0 {
				for pos := minPos + 1; pos < maxPos && pos < len(group); pos++ {
					if selected[pos] {
						continue
					}
					member := cache.compositeMembers[group[pos]]
					if paragraphObjectHidden(member.Object) {
						continue
					}
					if boxesIntersect(member.Bounds, bounds) {
						return fmt.Errorf("text selection skips overlapping container members")
					}
				}
				return nil
			}
		}
		var skipped []int
		order := 0
		for i, node := range nodes {
			if node.span.parent != parent {
				continue
			}
			if order > minPos && order < maxPos && !selected[order] && !paragraphObjectHidden(node.object) {
				skipped = append(skipped, i)
			}
			order++
		}
		if len(skipped) == 0 {
			return nil
		}
		members, err := e.measureCompositeSelection(renderer, nodes, skipped)
		if err != nil {
			return fmt.Errorf("text selection skips unselected container members")
		}
		for _, member := range members {
			if paragraphObjectHidden(member.Object) {
				continue
			}
			if boxesIntersect(member.Bounds, bounds) {
				return fmt.Errorf("text selection skips overlapping container members")
			}
		}
		return nil
	}
	if layer == nil {
		return fmt.Errorf("text selection skips unselected container members")
	}
	var containerIndexes []int
	if cache != nil {
		containerIndexes = cache.containerOrder[textSelectionContainerKey{layer: layer, parent: parts[0].container}]
	} else {
		_, containerIndexes = e.objectOrderIndexes(page, layer, parts[0].ID)
	}
	for pos, layerIdx := range containerIndexes {
		if pos <= minPos || pos >= maxPos || selected[pos] {
			continue
		}
		object := layer.Objects[layerIdx]
		if paragraphObjectHidden(object) {
			continue
		}
		box, ok := objectBoundaryBox(object)
		if !ok || boxesIntersect(box, bounds) {
			return fmt.Errorf("text selection skips overlapping container members")
		}
	}
	return nil
}

// detectTextParagraph 按排除集合探测同容器逻辑段落，确保批量扫描段落间严格互斥
// 入参: page 页面索引, seed 种子路径, excluded 已归属其他段落的顶层对象标识集合
// 返回: TextParagraph 探测到的段落信息, error 路径或对象错误
func (e *Editor) detectTextParagraph(page int, seed ObjectPath, excluded map[string]bool) (TextParagraph, error) {
	restore, err := e.bindObjectPathScope(context.Background(), page, seed)
	if err != nil {
		return TextParagraph{}, err
	}
	defer restore()
	kinds := 0
	if seed.ID != "" {
		kinds++
	}
	if seed.Template != "" {
		kinds++
	}
	if seed.Annotation != "" {
		kinds++
	}
	if seed.Signature != "" || kinds != 1 {
		return TextParagraph{}, fmt.Errorf("invalid text paragraph seed path")
	}
	var root *ObjectPath
	var seedID string
	var seedIdx int
	if len(seed.Children) > 0 {
		parent := cloneEditorData(seed)
		seedIdx = parent.Children[len(parent.Children)-1]
		parent.Children = slices.Clone(parent.Children[:len(parent.Children)-1])
		root = &parent
	} else {
		if seed.Annotation != "" || seed.Template != "" {
			return TextParagraph{}, fmt.Errorf("paragraph detection requires a text object")
		}
		seedID = seed.ID
	}
	synBoldCache := make(map[string]bool, 8)
	candidates, obstacles, seedPos, err := e.collectParagraphCandidates(page, root, seedID, seedIdx, excluded, synBoldCache)
	if err != nil {
		return TextParagraph{}, err
	}
	obsIndex := newParagraphObstacleIndex(obstacles)
	lines, seedLine := buildParagraphLines(candidates, &obsIndex, seedPos)
	if seedLine < 0 {
		return TextParagraph{}, fmt.Errorf("seed text object cannot be grouped")
	}
	analyze := func(selection TextSelection) (TextSelectionAnalysis, error) {
		return e.AnalyzeTextSelection(page, selection)
	}
	if lines[seedLine].hasLeader {
		return e.buildTextParagraph(page, root, []paragraphLine{singleCandidateLine(candidates[seedPos])}, candidates[seedPos], analyze)
	}
	selectedLines, _ := expandParagraphLines(lines, seedLine, &obsIndex, nil)
	return e.buildTextParagraph(page, root, selectedLines, candidates[seedPos], analyze)
}

// collectParagraphCandidates 收集与种子处于同一直接容器的横排候选文字及非文本阻隔范围
// 入参: page 页面索引, root 父复合路径（顶层为nil）, seedID 顶层种子标识, seedIdx 内部种子序号, excluded 已归属排除集合, synBoldCache 当前资源作用域合成粗体局部缓存
// 返回: []paragraphCandidate 候选文字, []paragraphObstacle 非文本阻隔, int 种子候选下标, error 错误信息
func (e *Editor) collectParagraphCandidates(page int, root *ObjectPath, seedID string, seedIdx int, excluded map[string]bool, synBoldCache map[string]bool) ([]paragraphCandidate, []paragraphObstacle, int, error) {
	var candidates []paragraphCandidate
	var obstacles []paragraphObstacle
	seedPos := -1
	if root != nil {
		_, renderer, _, nodes, cleanup, err := e.compositeScopeContext(context.Background(), page, *root)
		if err != nil {
			return nil, nil, -1, err
		}
		defer cleanup()
		if root.Template != "" && renderer != nil {
			prevScope := e.pageScope
			e.pageScope = renderer.pageResources
			defer func() { e.pageScope = prevScope }()
		}
		if seedIdx < 0 || seedIdx >= len(nodes) {
			return nil, nil, -1, fmt.Errorf("composite seed index %d out of range", seedIdx)
		}
		parent := nodes[seedIdx].span.parent
		var sameContainer []int
		for i, node := range nodes {
			if node.span.parent == parent {
				sameContainer = append(sameContainer, i)
			}
		}
		members, err := e.measureCompositeSelection(renderer, nodes, sameContainer)
		if err != nil {
			return nil, nil, -1, err
		}
		if len(members) > 0 && members[0].templateID != "" && members[0].pageScope != nil {
			prevScope := e.pageScope
			e.pageScope = members[0].pageScope
			defer func() { e.pageScope = prevScope }()
		}
		for i, member := range members {
			idx := sameContainer[i]
			if member.Object.Type != "TextObject" {
				if !paragraphObjectHidden(member.Object) && member.Bounds.W > 0 && member.Bounds.H > 0 {
					obstacles = append(obstacles, paragraphObstacle{bounds: member.Bounds, isImage: member.Object.Type == "ImageObject"})
				}
				continue
			}
			if !member.Capabilities.RewriteText {
				if idx == seedIdx {
					return nil, nil, -1, member.Capabilities.editError()
				}
				if !paragraphObjectHidden(member.Object) && member.Bounds.W > 0 && member.Bounds.H > 0 {
					obstacles = append(obstacles, paragraphObstacle{bounds: member.Bounds, isImage: true, isLeader: isLeaderText(member.Object.TextObject.Text())})
				}
				continue
			}
			cand, ok := e.makeParagraphCandidateCached(member.Object.TextObject.ID, idx, member.Position, *member.Object.TextObject, member.Matrix, synBoldCache)
			if !ok {
				if idx == seedIdx {
					return nil, nil, -1, fmt.Errorf("seed text object is not horizontal editable text")
				}
				if !paragraphObjectHidden(member.Object) {
					if txt := member.Object.TextObject.Text(); strings.TrimSpace(txt) != "" && member.Bounds.W > 0 && member.Bounds.H > 0 {
						obstacles = append(obstacles, paragraphObstacle{bounds: member.Bounds, isImage: true, isLeader: isLeaderText(txt)})
					}
				}
				continue
			}
			if idx == seedIdx {
				seedPos = len(candidates)
			} else if cand.leader {
				obstacles = append(obstacles, paragraphObstacle{bounds: cand.bounds, isImage: true, isLeader: true})
				continue
			}
			candidates = append(candidates, cand)
		}
		if seedPos < 0 {
			return nil, nil, -1, fmt.Errorf("seed text object not found")
		}
		return candidates, obstacles, seedPos, nil
	}
	layer, _, err := e.findObject(page, seedID)
	if err != nil {
		return nil, nil, -1, err
	}
	info, err := e.PageObjectInfo(page)
	if err != nil {
		return nil, nil, -1, err
	}
	_, containerIndexes := e.objectOrderIndexes(page, layer, seedID)
	for _, layerIdx := range containerIndexes {
		object := layer.Objects[layerIdx]
		id := editorObjectID(object)
		if object.Type != "TextObject" {
			if !paragraphObjectHidden(object) {
				if box, ok := objectBoundaryBox(object); ok {
					obstacles = append(obstacles, paragraphObstacle{bounds: box, isImage: object.Type == "ImageObject"})
				}
			}
			continue
		}
		if excluded != nil && excluded[id] && id != seedID {
			if !paragraphObjectHidden(object) {
				if box, ok := objectBoundaryBox(object); ok {
					obstacles = append(obstacles, paragraphObstacle{bounds: box, isImage: true, isLeader: isLeaderText(object.TextObject.Text())})
				}
			}
			continue
		}
		entry, ok := info[id]
		if !ok || !entry.Capabilities.RewriteText {
			if id == seedID {
				if ok {
					return nil, nil, -1, entry.Capabilities.editError()
				}
				return nil, nil, -1, fmt.Errorf("seed text object is not editable")
			}
			if !paragraphObjectHidden(object) {
				if box, ok := objectBoundaryBox(object); ok {
					obstacles = append(obstacles, paragraphObstacle{bounds: box, isImage: true, isLeader: isLeaderText(object.TextObject.Text())})
				}
			}
			continue
		}
		resolved, err := e.resolveEditorStyle(object, layer.DrawParam)
		if err != nil {
			if id == seedID {
				return nil, nil, -1, err
			}
			if !paragraphObjectHidden(object) {
				if box, ok := objectBoundaryBox(object); ok {
					obstacles = append(obstacles, paragraphObstacle{bounds: box, isImage: true, isLeader: isLeaderText(object.TextObject.Text())})
				}
			}
			continue
		}
		box, err := ParseBox(object.TextObject.Boundary)
		if err != nil {
			if id == seedID {
				return nil, nil, -1, err
			}
			continue
		}
		matrix := TranslationMatrix(box.X, box.Y).Multiply(NewMatrix(object.TextObject.CTM))
		cand, valid := e.makeParagraphCandidateCached(id, entry.Position.Index, entry.Position, *resolved.TextObject, matrix, synBoldCache)
		if !valid {
			if id == seedID {
				return nil, nil, -1, fmt.Errorf("seed text object is not horizontal editable text")
			}
			if !paragraphObjectHidden(object) {
				if txt := object.TextObject.Text(); strings.TrimSpace(txt) != "" {
					obstacles = append(obstacles, paragraphObstacle{bounds: box, isImage: true, isLeader: isLeaderText(txt)})
				}
			}
			continue
		}
		if id == seedID {
			seedPos = len(candidates)
		} else if cand.leader {
			obstacles = append(obstacles, paragraphObstacle{bounds: cand.bounds, isImage: true, isLeader: true})
			continue
		}
		candidates = append(candidates, cand)
	}
	if seedPos < 0 {
		return nil, nil, -1, fmt.Errorf("seed text object not found")
	}
	return candidates, obstacles, seedPos, nil
}

// makeParagraphCandidate 验证单个文字对象并计算其精确页面字形范围与基线信息
// 入参: id 对象标识, index 序号, pos 容器位置, t 解析后文字对象, m 局部到页面矩阵
// 返回: paragraphCandidate 候选信息, bool 是否可参与段落聚类
func (e *Editor) makeParagraphCandidate(id string, index int, pos ObjectPosition, t TextObject, m Matrix) (paragraphCandidate, bool) {
	return e.makeParagraphCandidateCached(id, index, pos, t, m, nil)
}

// makeParagraphCandidateCached 验证单个文字对象并使用当前资源作用域局部合成粗体缓存计算精确页面字形范围与基线信息
// 入参: id 对象标识, index 序号, pos 容器位置, t 解析后文字对象, m 局部到页面矩阵, synBoldCache 当前资源作用域合成粗体局部缓存
// 返回: paragraphCandidate 候选信息, bool 是否可参与段落聚类
func (e *Editor) makeParagraphCandidateCached(id string, index int, pos ObjectPosition, t TextObject, m Matrix, synBoldCache map[string]bool) (paragraphCandidate, bool) {
	if t.ReadDirection != 0 || t.CharDirection != 0 || math.Abs(m.b) > 1e-9 || math.Abs(m.c) > 1e-9 || m.a <= 0 || m.d <= 0 {
		return paragraphCandidate{}, false
	}
	if math.Abs(m.a-m.d) > 1e-9*math.Max(m.a, m.d) {
		return paragraphCandidate{}, false
	}
	if t.Clips != nil || len(t.Actions) != 0 || t.DrawParam != "" || t.Alpha != nil && *t.Alpha != 255 || t.Visible != nil && !*t.Visible || t.Stroke != nil && *t.Stroke || t.Fill != nil && !*t.Fill || t.HScale != 0 && t.HScale != 1 || t.Weight != 0 && t.Weight != 400 && t.Weight != 700 {
		return paragraphCandidate{}, false
	}
	var colorKey uint32
	if c := t.FillColor; c != nil {
		if c.Pattern != nil || c.AxialShd != nil || c.RadialShd != nil || c.GouraudShd != nil || c.LaGouraudShd != nil || c.unsupported {
			return paragraphCandidate{}, false
		}
		if c.Alpha != nil && *c.Alpha != 255 {
			return paragraphCandidate{}, false
		}
		col, err := e.Color(c)
		if err != nil || col.A != 255 {
			return paragraphCandidate{}, false
		}
		colorKey = uint32(col.R)<<16 | uint32(col.G)<<8 | uint32(col.B)
	}
	if err := validateTextGlyphs(t, 1<<16); err != nil {
		return paragraphCandidate{}, false
	}
	if textHasCombinedCGTransform(t.CGTransform) {
		return paragraphCandidate{}, false
	}
	points, err := e.selectionTextPoints(t)
	if err != nil || len(points) == 0 {
		return paragraphCandidate{}, false
	}
	font, err := e.editorFont(t.Font)
	if err != nil {
		return paragraphCandidate{}, false
	}
	upem := float64(font.UnitsPerEm())
	if upem <= 0 {
		return paragraphCandidate{}, false
	}
	glyphByPos := make(map[int]uint16)
	for _, mapping := range t.CGTransform {
		glyphs := parseInts(mapping.Glyphs)
		for j, g := range glyphs {
			if j < mapping.CodeCount {
				glyphByPos[mapping.CodePosition+j] = uint16(g)
			}
		}
	}
	text := t.Text()
	chars := []rune(text)
	var firstPt, lastPt, firstNonSpacePt, lastNonSpacePt Point
	hasVisible := false
	hasFirstNonSpace := false
	visibleCount := 0
	leadingSpaceCount := 0
	var firstLineRunes []rune
	var firstLineAdvs []float64
	var bounds, nonSpaceBounds Box
	multiLine := false
	lineCount := 1
	scale := t.HScale
	if scale == 0 {
		scale = 1
	}
	sizeMM := t.Size * m.d
	isSynBold := false
	if t.Weight == 700 {
		isSynBold = e.paragraphSyntheticBold(t.Font, synBoldCache)
	}
	descent := sizeMM * 0.2
	if _, desc, _ := font.VerticalMetrics(); desc > 0 {
		descent = float64(desc) * t.Size / upem * m.d
	}
	var firstAdv, lastAdv, lastNonSpaceAdv float64
	var lastNonSpaceRune rune
	nonSpaceCount := 0
	totalAdv, pendingSpaceAdv := 0.0, 0.0
	effectiveChars, pendingSpaceCount := 0, 0
	autoSpaceHits, autoSpacePairs := 0, 0
	punctCompHit, hasFullWidthPunct := false, false
	spaceExtraMin, spaceExtraMax, spaceExtraCount := 0.0, 0.0, 0
	synBoldHits, synBoldPairs, synBoldAboveMin := 0, 0, 0
	synBoldExtraWidth, lastNonSpaceSynBoldExtra, synBoldFirstExtra := 0.0, 0.0, 0.0
	maxNonSpaceSynRight := math.Inf(-1)
	var prevRune rune
	var prevX, prevAdv float64
	hasPrevChar := false
	for i, ch := range chars {
		if ch == '\n' {
			multiLine = true
			lineCount++
			hasPrevChar = false
			pendingSpaceAdv = 0
			pendingSpaceCount = 0
			continue
		}
		pt := points[i]
		px, py := m.Transform(pt.X, pt.Y)
		if !finite(px) || !finite(py) {
			return paragraphCandidate{}, false
		}
		glyph := font.GlyphIndex(ch)
		if mapped, ok := glyphByPos[visibleCount]; ok {
			glyph = mapped
		}
		adv := float64(font.GlyphAdvance(glyph)) * t.Size / upem * scale * m.a
		if !finite(adv) || adv <= 0 {
			adv = t.Size * m.a * 0.5
		}
		chSynBoldExtra := 0.0
		if isSynBold && isSyntheticBoldAdvanceRune(ch) && adv > 0 {
			chSynBoldExtra = sizeMM * richSyntheticBoldAdvanceRatio
		}
		if !multiLine {
			firstLineRunes = append(firstLineRunes, ch)
			firstLineAdvs = append(firstLineAdvs, adv)
		}
		if isFullWidthOpenPunctRune(ch) || isFullWidthCloseOrStopPunctRune(ch) {
			hasFullWidthPunct = true
		}
		if hasPrevChar {
			step := px - prevX
			if step < -sizeMM*0.1 {
				return paragraphCandidate{}, false
			}
			if prevRune == ' ' {
				extra := step - prevAdv
				if spaceExtraCount == 0 {
					spaceExtraMin, spaceExtraMax = extra, extra
				} else {
					spaceExtraMin = min(spaceExtraMin, extra)
					spaceExtraMax = max(spaceExtraMax, extra)
				}
				spaceExtraCount++
			}
			if isEastAsianAutoSpacePair(prevRune, ch) {
				autoSpacePairs++
				if gap := step - prevAdv; gap >= sizeMM*0.14 && gap <= sizeMM*0.60 {
					autoSpaceHits++
				}
			} else if isSynBold && isSyntheticBoldAdvanceRune(prevRune) && !unicode.Is(unicode.Mn, ch) && !unicode.Is(unicode.Cf, ch) && prevAdv > 0 && !(isFullWidthCloseOrStopPunctRune(prevRune) || isFullWidthOpenPunctRune(ch)) {
				synBoldPairs++
				if gap := step - prevAdv; gap >= sizeMM*0.020 {
					synBoldAboveMin++
					if gap <= sizeMM*0.048 {
						synBoldHits++
					}
				}
			}
			if !unicode.IsSpace(prevRune) && (isFullWidthCloseOrStopPunctRune(prevRune) || isFullWidthOpenPunctRune(ch)) && prevAdv > 0 && step > 0 && step < prevAdv*0.92 {
				punctCompHit = true
			}
		}
		prevRune, prevX, prevAdv, hasPrevChar = ch, px, adv, true
		if !hasVisible {
			firstPt, firstAdv, hasVisible = pt, adv, true
			synBoldFirstExtra = chSynBoldExtra
		}
		lastPt, lastAdv = pt, adv
		visibleCount++
		charBox := Box{X: px, Y: py - sizeMM, W: adv, H: sizeMM + descent}
		bounds = unionTextBox(bounds, charBox)
		if unicode.IsSpace(ch) {
			if !hasFirstNonSpace && !multiLine {
				leadingSpaceCount++
			}
			pendingSpaceAdv += adv
			pendingSpaceCount++
		} else {
			if !hasFirstNonSpace && !multiLine {
				firstNonSpacePt = pt
				hasFirstNonSpace = true
			}
			nonSpaceCount++
			totalAdv += pendingSpaceAdv + adv
			if !multiLine {
				synBoldExtraWidth += chSynBoldExtra
			}
			effectiveChars += pendingSpaceCount + 1
			pendingSpaceAdv = 0
			pendingSpaceCount = 0
			lastNonSpacePt, lastNonSpaceAdv, lastNonSpaceRune = pt, adv, ch
			lastNonSpaceSynBoldExtra = chSynBoldExtra
			if synRight := px + adv + chSynBoldExtra; synRight > maxNonSpaceSynRight {
				maxNonSpaceSynRight = synRight
			}
			nonSpaceBounds = unionTextBox(nonSpaceBounds, charBox)
		}
	}
	if !hasVisible || nonSpaceCount == 0 || !finite(bounds.X) || !finite(bounds.Y) || !finite(bounds.W) || !finite(bounds.H) || bounds.W <= 0 || bounds.H <= 0 {
		return paragraphCandidate{}, false
	}
	fx, fy := m.Transform(firstPt.X, firstPt.Y)
	visibleLeft := fx
	if hasFirstNonSpace {
		vfx, _ := m.Transform(firstNonSpacePt.X, firstNonSpacePt.Y)
		if finite(vfx) {
			visibleLeft = vfx
		}
	}
	leadingSpaceWidth := math.Max(0, visibleLeft-fx)
	firstUnitAdv, firstUnitEnd, firstUnitOpen := paragraphFirstUnitAdvance(firstLineRunes, firstLineAdvs)
	synBoldFirstUnitExtra := 0.0
	if isSynBold && firstUnitEnd > 0 {
		boldExtra := sizeMM * richSyntheticBoldAdvanceRatio
		for k := 0; k < firstUnitEnd; k++ {
			if isSyntheticBoldAdvanceRune(firstLineRunes[k]) && firstLineAdvs[k] > 0 {
				synBoldFirstUnitExtra += boldExtra
			}
		}
	}
	rawLX, _ := m.Transform(lastPt.X, lastPt.Y)
	rawLastRight := rawLX + lastAdv
	endPt, endAdv := lastPt, lastAdv
	effBounds := bounds
	if nonSpaceBounds.W > 0 && nonSpaceBounds.H > 0 {
		endPt, endAdv = lastNonSpacePt, lastNonSpaceAdv
		effBounds = Box{
			X: bounds.X,
			Y: bounds.Y,
			W: math.Max(0.01, nonSpaceBounds.X+nonSpaceBounds.W-bounds.X),
			H: bounds.H,
		}
	}
	lx, ly := m.Transform(endPt.X, endPt.Y)
	lastRight := lx + endAdv
	right := math.Max(lastRight, effBounds.X+effBounds.W)
	synBoldRightExtra := 0.0
	if isSynBold && maxNonSpaceSynRight > right {
		synBoldRightExtra = maxNonSpaceSynRight - right
	}
	hangRight := right
	if !multiLine && isHangingEndPunct(lastNonSpaceRune) && lx < right {
		hangRight = lx
	}
	minLeft := math.Min(fx, effBounds.X)
	nativeWidth := 0.0
	charGaps := 0
	if !multiLine && effectiveChars > 0 && totalAdv > 0 {
		nativeWidth = totalAdv
		charGaps = effectiveChars - 1
	}
	return paragraphCandidate{
		id:                    id,
		index:                 index,
		position:              pos,
		bounds:                effBounds,
		baseline:              fy,
		endBaseline:           ly,
		left:                  fx,
		minLeft:               minLeft,
		visibleLeft:           visibleLeft,
		leadingSpaceWidth:     leadingSpaceWidth,
		leadingSpaceCount:     leadingSpaceCount,
		right:                 right,
		lastRight:             lastRight,
		rawLastRight:          rawLastRight,
		hangRight:             hangRight,
		size:                  sizeMM,
		descent:               descent,
		firstAdvance:          firstAdv,
		firstUnitAdvance:      firstUnitAdv,
		firstUnitOpen:         firstUnitOpen,
		nativeWidth:           nativeWidth,
		charGaps:              charGaps,
		trailingSpaceAdv:      pendingSpaceAdv,
		trailingSpaceCount:    pendingSpaceCount,
		text:                  text,
		color:                 colorKey,
		bold:                  t.Weight == 700,
		leader:                isLeaderText(text),
		nonSpaceCount:         nonSpaceCount,
		multiLine:             multiLine,
		lineCount:             lineCount,
		autoSpaceHits:         autoSpaceHits,
		autoSpacePairs:        autoSpacePairs,
		punctCompHit:          punctCompHit,
		hasFullWidthPunct:     hasFullWidthPunct,
		spaceExtraMin:         spaceExtraMin,
		spaceExtraMax:         spaceExtraMax,
		spaceExtraCount:       spaceExtraCount,
		synBold:               isSynBold,
		synBoldHits:           synBoldHits,
		synBoldPairs:          synBoldPairs,
		synBoldAboveMin:       synBoldAboveMin,
		synBoldExtraWidth:     synBoldExtraWidth,
		synBoldLastExtra:      lastNonSpaceSynBoldExtra,
		synBoldRightExtra:     synBoldRightExtra,
		synBoldFirstExtra:     synBoldFirstExtra,
		synBoldFirstUnitExtra: synBoldFirstUnitExtra,
	}, true
}

// buildTextParagraph 将聚合后的逻辑行段校验并构造完整的TextParagraph与流式RichText
// 入参: page 页面索引, root 父复合路径, lines 聚合行段, seed 种子候选, analyze 选区分析回调
// 返回: TextParagraph 段落模型, error 分析错误
func (e *Editor) buildTextParagraph(page int, root *ObjectPath, lines []paragraphLine, seed paragraphCandidate, analyze func(TextSelection) (TextSelectionAnalysis, error)) (TextParagraph, error) {
	selection := TextSelection{Root: root}
	for _, line := range lines {
		for _, item := range line.items {
			if root != nil {
				selection.Indexes = append(selection.Indexes, item.index)
			} else {
				selection.IDs = append(selection.IDs, item.id)
			}
		}
	}
	analysis, err := analyze(selection)
	if err != nil {
		fallback := TextSelection{Root: root}
		if root != nil {
			fallback.Indexes = []int{seed.index}
		} else {
			fallback.IDs = []string{seed.id}
		}
		analysis, err = analyze(fallback)
		if err != nil {
			return TextParagraph{}, err
		}
		lines = []paragraphLine{singleCandidateLine(seed)}
	}
	runByKey := make(map[string]TextFormat, len(analysis.Parts))
	for i, part := range analysis.Parts {
		key := part.ID
		if root != nil {
			key = strconv.Itoa(part.Index)
		}
		if i < len(analysis.RichText.Runs) {
			runByKey[key] = analysis.RichText.Runs[i].Format
		}
	}
	synBoldAdvance := detectParagraphSyntheticBold(lines)
	if synBoldAdvance {
		lines = applySyntheticBoldLines(lines)
	}
	paraLeft, paraRight, top, bottom, maxSize, totalLines, firstIndent := paragraphBoundsAndIndent(lines)
	lineHeight := 0.0
	if len(lines) >= 2 {
		sumDy, count := 0.0, 0
		for i := 1; i < len(lines); i++ {
			dy := lines[i].baseline - lines[i-1].endBaseline
			if dy > 0 {
				sumDy += dy
				count++
			}
		}
		if count > 0 {
			lineHeight = math.Round((sumDy/float64(count))*100) / 100
		}
	}
	var runs []RichTextRun
	appendRun := func(text string, format TextFormat) {
		if text == "" {
			return
		}
		if len(runs) > 0 && runs[len(runs)-1].Format == format {
			runs[len(runs)-1].Text += text
			return
		}
		runs = append(runs, RichTextRun{Text: text, Format: format})
	}
	wrapRight, _ := paragraphContentRight(lines, paraLeft, paraRight, maxSize)
	pickSpaceFormat := func(preferred, fallback TextFormat) (TextFormat, float64, bool) {
		candidates := [2]TextFormat{preferred, fallback}
		for idx, cand := range candidates {
			if cand.Font == "" || (idx == 1 && cand.Font == preferred.Font) {
				continue
			}
			font, fErr := e.editorFont(cand.Font)
			if fErr != nil || font.UnitsPerEm() == 0 {
				continue
			}
			g := font.GlyphIndex(' ')
			if g == 0 {
				continue
			}
			spaceAdv := cand.Size * 0.35
			if a := float64(font.GlyphAdvance(g)) * cand.Size / float64(font.UnitsPerEm()); finite(a) && a > 0 {
				spaceAdv = a
			}
			return cand, spaceAdv, true
		}
		return TextFormat{}, 0, false
	}
	lineRunsList := make([][]RichTextRun, len(lines))
	lineLastFmts := make([]TextFormat, len(lines))
	autoSpaceHits, autoSpacePairs := 0, 0
	punctCompHit := false
	spaceExtraMin, spaceExtraMax, spaceExtraCount := 0.0, 0.0, 0
	addSpaceExtra := func(lo, hi float64, cnt int) {
		if cnt <= 0 {
			return
		}
		if spaceExtraCount == 0 {
			spaceExtraMin, spaceExtraMax = lo, hi
		} else {
			spaceExtraMin = min(spaceExtraMin, lo)
			spaceExtraMax = max(spaceExtraMax, hi)
		}
		spaceExtraCount += cnt
	}
	for i := range lines {
		line := &lines[i]
		var lastFmt TextFormat
		var lineRuns []RichTextRun
		appendLineRun := func(text string, format TextFormat) {
			if text == "" {
				return
			}
			if len(lineRuns) > 0 && lineRuns[len(lineRuns)-1].Format == format {
				lineRuns[len(lineRuns)-1].Text += text
				return
			}
			lineRuns = append(lineRuns, RichTextRun{Text: text, Format: format})
		}
		for j, item := range line.items {
			autoSpaceHits += item.autoSpaceHits
			autoSpacePairs += item.autoSpacePairs
			addSpaceExtra(item.spaceExtraMin, item.spaceExtraMax, item.spaceExtraCount)
			if item.punctCompHit {
				punctCompHit = true
			}
			key := item.id
			if root != nil {
				key = strconv.Itoa(item.index)
			}
			fmtStyle := runByKey[key]
			if j > 0 {
				prev := line.items[j-1]
				gap := item.left - prev.right
				if prev.trailingSpaceCount == 1 && strings.HasSuffix(prev.text, " ") {
					extra := item.left - prev.rawLastRight
					addSpaceExtra(extra, extra, 1)
				}
				prevTrim := strings.TrimRightFunc(prev.text, unicode.IsSpace)
				currTrim := strings.TrimLeftFunc(item.text, unicode.IsSpace)
				if prevTrim == prev.text && currTrim == item.text {
					prevRunes, currRunes := []rune(prev.text), []rune(item.text)
					threshold := math.Min(prev.size, item.size) * 0.22
					if len(prevRunes) > 0 && len(currRunes) > 0 {
						prevLast, currFirst := prevRunes[len(prevRunes)-1], currRunes[0]
						prevCJK := isCJKTextRune(prevLast)
						currCJK := isCJKTextRune(currFirst)
						if prevCJK || currCJK {
							threshold = math.Min(prev.size, item.size) * 0.55
						}
						if isEastAsianAutoSpacePair(prevLast, currFirst) {
							autoSpacePairs++
							minSz := math.Min(prev.size, item.size)
							if gap >= minSz*0.14 && gap <= minSz*0.60 {
								autoSpaceHits++
							}
						}
					}
					if gap >= threshold {
						if spaceFmt, spaceAdv, ok := pickSpaceFormat(fmtStyle, lastFmt); ok {
							appendLineRun(" ", spaceFmt)
							if line.nativeWidth > 0 {
								line.nativeWidth += spaceAdv
								line.charGaps++
							}
						}
					}
				}
			}
			appendLineRun(item.text, fmtStyle)
			lastFmt = fmtStyle
		}
		var textBuilder strings.Builder
		for _, lr := range lineRuns {
			textBuilder.WriteString(lr.Text)
		}
		line.text = textBuilder.String()
		lineRunsList[i] = lineRuns
		lineLastFmts[i] = lastFmt
	}
	letterSpacing := detectParagraphLetterSpacing(lines, maxSize)
	wordSpacing := 0.0
	if spaceExtraCount > 0 && maxSize > 0 {
		effMin := spaceExtraMin - letterSpacing
		effMax := spaceExtraMax - letterSpacing
		if effMin >= maxSize*0.08 && effMax <= maxSize*0.65 && effMax-effMin <= maxSize*0.04 {
			wordSpacing = math.Round(effMin*100) / 100
		}
	}
	alignLines := lines
	if letterSpacing > 0 || wordSpacing > 0 {
		alignLines = slices.Clone(lines)
		for i := range alignLines {
			if alignLines[i].nativeWidth > 0 {
				if letterSpacing > 0 && alignLines[i].charGaps > 0 {
					alignLines[i].nativeWidth += float64(alignLines[i].charGaps) * letterSpacing
				}
				if wordSpacing > 0 {
					alignLines[i].nativeWidth += float64(strings.Count(strings.TrimRight(alignLines[i].text, " "), " ")) * wordSpacing
				}
			}
		}
	}
	align := detectParagraphAlign(alignLines, paraLeft, paraRight, firstIndent, maxSize)
	autoSpace := autoSpaceHits > 0 && autoSpaceHits*2 >= autoSpacePairs
	softWrapped := make([]bool, len(lines))
	hasHardBreak := false
	for i := range lines {
		line := &lines[i]
		for _, lr := range lineRunsList[i] {
			appendRun(lr.Text, lr.Format)
		}
		if i+1 < len(lines) {
			next := lines[i+1]
			expectedLeft := paraLeft
			if i == 0 && firstIndent > 0 {
				expectedLeft += firstIndent
			}
			leftTol := maxSize * 0.65
			if align == "center" || align == "right" {
				leftTol = maxSize * 0.18
			}
			leftAligned := line.left <= expectedLeft+leftTol
			unitAdv := next.firstUnitAdv
			if unitAdv <= 0 {
				unitAdv = next.firstAdv
			}
			joinSpace := needsJoinSpace(line.text, next.text)
			if joinSpace {
				unitAdv += maxSize*0.35 + math.Max(0, wordSpacing)
			} else if autoSpace {
				prevTrim := strings.TrimRightFunc(line.text, unicode.IsSpace)
				if prevTrim != "" && next.text != "" {
					prevRunes := []rune(prevTrim)
					nextRunes := []rune(next.text)
					if isEastAsianAutoSpacePair(prevRunes[len(prevRunes)-1], nextRunes[0]) {
						unitAdv += maxSize * 0.25
					}
				}
			}
			availW := wrapRight - paraLeft
			usedW := line.lastRight - line.left
			if i == 0 && firstIndent > 0 {
				usedW += firstIndent
			}
			var softWrap bool
			if align == "center" {
				nextFullSingleUnit := next.firstUnitAdv > 0 && next.firstUnitAdv >= availW-maxSize*0.2
				shortCenteredTitle := len(lines) == 2 && usedW >= availW-maxSize*0.2 && availW < maxSize*15
				softWrap = !strings.HasSuffix(line.text, "\n") && !shortCenteredTitle && !nextFullSingleUnit && next.leadingSpaceCount == 0 && usedW+unitAdv > availW+0.02
			} else if align == "right" {
				softWrap = !strings.HasSuffix(line.text, "\n") && leftAligned && next.leadingSpaceCount == 0 && availW >= maxSize*15 && usedW+unitAdv > availW+0.02
			} else {
				softWrap = !strings.HasSuffix(line.text, "\n") && leftAligned && next.leadingSpaceCount == 0 && line.lastRight+unitAdv > wrapRight+0.02
			}
			softWrapped[i] = softWrap
			if softWrap {
				if joinSpace {
					var nextFmt TextFormat
					if len(next.items) > 0 {
						nextKey := next.items[0].id
						if root != nil {
							nextKey = strconv.Itoa(next.items[0].index)
						}
						nextFmt = runByKey[nextKey]
					}
					if spaceFmt, _, ok := pickSpaceFormat(lineLastFmts[i], nextFmt); ok {
						appendRun(" ", spaceFmt)
					}
				}
			} else {
				hasHardBreak = true
				appendRun("\n", lineLastFmts[i])
			}
		}
	}
	if hasHardBreak && firstIndent > 0 {
		firstIndent = 0
		align = detectParagraphAlign(alignLines, paraLeft, paraRight, 0, maxSize)
	}
	firstAscent := lines[0].size * 0.85
	if len(lines[0].items) > 0 {
		maxAscent := 0.0
		for _, item := range lines[0].items {
			key := item.id
			if root != nil {
				key = strconv.Itoa(item.index)
			}
			fmtStyle := runByKey[key]
			if font, err := e.editorFont(fmtStyle.Font); err == nil && font.UnitsPerEm() > 0 {
				a, _, _ := font.VerticalMetrics()
				if asc := float64(a) * fmtStyle.Size / float64(font.UnitsPerEm()); asc > maxAscent {
					maxAscent = asc
				}
			}
		}
		if maxAscent > 0 {
			firstAscent = maxAscent
		}
	}
	top = lines[0].baseline - firstAscent
	lastLine := lines[len(lines)-1]
	if endBottom := lastLine.endBaseline + lastLine.descent; endBottom > bottom {
		bottom = endBottom
	}
	compressPunct := punctCompHit
	if !compressPunct && len(lines) >= 2 {
		bodyW := paraRight - paraLeft
		for i, line := range lines {
			hasPunct := false
			for _, it := range line.items {
				if it.hasFullWidthPunct {
					hasPunct = true
					break
				}
			}
			if !hasPunct || line.nativeWidth <= 0 {
				continue
			}
			indent := 0.0
			if i == 0 {
				indent = firstIndent
			}
			if indent+line.nativeWidth > bodyW+maxSize*0.02 {
				compressPunct = true
				break
			}
		}
	}
	if len(lines) == 1 && len(lines[0].items) > 0 {
		if rawRight := lines[0].items[len(lines[0].items)-1].rawLastRight; rawRight > paraRight {
			paraRight = rawRight
		}
	}
	paraWidth := paragraphReflowWidth(lines, softWrapped, paraLeft, paraRight, firstIndent, letterSpacing, wordSpacing, maxSize, autoSpace, compressPunct)
	boundsX := paraLeft
	if extra := paraWidth - (paraRight - paraLeft); extra > 0 {
		switch align {
		case "center":
			boundsX -= extra / 2
		case "right":
			boundsX -= extra
		}
	}
	bounds := Box{X: boundsX, Y: top, W: paraWidth, H: math.Max(maxSize, bottom-top)}
	rich := RichText{
		Runs: runs,
		Layout: TextLayout{
			Wrap:                 totalLines > 1,
			Align:                align,
			LineHeight:           lineHeight,
			LetterSpacing:        letterSpacing,
			WordSpacing:          wordSpacing,
			FirstLineIndent:      firstIndent,
			AutoBidi:             true,
			AutoSpace:            autoSpace,
			CompressPunct:        compressPunct,
			SyntheticBoldAdvance: synBoldAdvance,
		},
	}
	return TextParagraph{
		IDs:             paragraphSelectionIDs(analysis.Selection),
		Selection:       analysis.Selection,
		Analysis:        analysis,
		RichText:        rich,
		Bounds:          bounds,
		LineCount:       totalLines,
		LineHeight:      lineHeight,
		FirstLineIndent: firstIndent,
		Align:           align,
		Reflow:          analysis.Reflow,
	}, nil
}

// shiftFollowingParagraphs 在段落重排高度变化后安全顺延同容器内同栏下方的后续文本块
// 仅在增高逼近撞车或缩短收拢正文空洞时平移，遇阻隔或越过页底安全区自动停止，属于同一撤销事务
// 入参: page 页面索引, root 父复合路径（顶层为nil）, selfID 新段落标识, selfIndex 复合内新段落序号, oldBox 原段落范围, newBox 新段落范围, lineHeight 行距
// 返回: error 变换错误
func (e *Editor) shiftFollowingParagraphs(page int, root *ObjectPath, selfID string, selfIndex int, oldBox, newBox Box, lineHeight float64) error {
	oldBottom := oldBox.Y + oldBox.H
	newBottom := newBox.Y + newBox.H
	deltaY := newBottom - oldBottom
	if math.Abs(deltaY) <= 0.25 {
		return nil
	}
	pageBox, err := e.pageAreaBox(page)
	if err != nil {
		return err
	}
	footerLimit := pageBox.Y + pageBox.H*0.9
	safeBottom := pageBox.Y + pageBox.H - 5
	if root != nil && (root.Template == "" || len(root.Children) != 0) {
		if parentBox, bErr := e.TargetsBounds(page, []ObjectPath{*root}); bErr == nil && parentBox.H > 0 {
			safeBottom = math.Min(safeBottom, parentBox.Y+parentBox.H)
			footerLimit = math.Max(safeBottom, footerLimit)
		}
	}
	type movableBlock struct {
		id     string
		index  int
		bounds Box
	}
	var below []movableBlock
	var barriers []Box
	hasColumnOverlap := func(box Box) bool {
		overlapX := math.Min(box.X+box.W, oldBox.X+oldBox.W) - math.Max(box.X, oldBox.X)
		minW := math.Min(box.W, oldBox.W)
		return overlapX > 0 && (minW <= 0 || overlapX >= minW*0.25)
	}
	if root != nil {
		members, err := e.CompositeObjects(page, *root)
		if err != nil || selfIndex < 0 || selfIndex >= len(members) {
			return nil
		}
		selfContainer := members[selfIndex].Position.Container
		for i, member := range members {
			if i == selfIndex || member.Position.Container != selfContainer {
				continue
			}
			box := member.Bounds
			if box.W <= 0 || box.H <= 0 || box.Y < oldBottom-0.5 {
				continue
			}
			if !hasColumnOverlap(box) {
				continue
			}
			if box.W > oldBox.W*1.6 || box.Y >= footerLimit {
				barriers = append(barriers, box)
				continue
			}
			isText := member.Object.Type == "TextObject"
			if !isText && member.Object.Type == "CompositeObject" {
				if _, _, _, richErr := e.CompositeRichText(page, member); richErr == nil {
					isText = true
				}
			}
			if !isText || !member.Capabilities.Transform {
				barriers = append(barriers, box)
				continue
			}
			below = append(below, movableBlock{index: i, bounds: box})
		}
	} else {
		if stamps, sErr := e.PageSignatureStampCapabilities(page); sErr == nil {
			for _, st := range stamps {
				if sb := st.Stamp.Box; sb.W > 0 && sb.H > 0 && sb.Y >= oldBottom-0.5 && hasColumnOverlap(sb) {
					barriers = append(barriers, sb)
				}
			}
		}
		layer, _, err := e.findObject(page, selfID)
		if err != nil {
			return nil
		}
		info, err := e.PageObjectInfo(page)
		if err != nil {
			return nil
		}
		_, containerIndexes := e.objectOrderIndexes(page, layer, selfID)
		for _, layerIdx := range containerIndexes {
			object := layer.Objects[layerIdx]
			id := editorObjectID(object)
			if id == selfID {
				continue
			}
			box, ok := objectBoundaryBox(object)
			if !ok || box.Y < oldBottom-0.5 {
				continue
			}
			if !hasColumnOverlap(box) {
				continue
			}
			if box.W > oldBox.W*1.6 || box.Y >= footerLimit {
				barriers = append(barriers, box)
				continue
			}
			isMovable := object.Type == "TextObject"
			if !isMovable && object.Type == "CompositeObject" {
				if _, richErr := e.RichText(page, id); richErr == nil {
					isMovable = true
				} else if _, tblErr := e.Table(page, id); tblErr == nil {
					isMovable = true
				}
			}
			if !isMovable && object.Type == "PathObject" && box.H <= 3.0 && box.W >= oldBox.W*0.35 {
				isMovable = true
			}
			if !isMovable && object.Type == "ImageObject" && box.W <= oldBox.W*1.15 && box.H < pageBox.H*0.75 {
				isMovable = true
			}
			entry, exists := info[id]
			if !isMovable || !exists || !entry.Capabilities.Transform {
				barriers = append(barriers, box)
				continue
			}
			below = append(below, movableBlock{id: id, bounds: box})
		}
	}
	if len(below) == 0 {
		return nil
	}
	slices.SortFunc(below, func(a, b movableBlock) int {
		if a.bounds.Y < b.bounds.Y {
			return -1
		}
		if a.bounds.Y > b.bounds.Y {
			return 1
		}
		if a.bounds.X < b.bounds.X {
			return -1
		}
		if a.bounds.X > b.bounds.X {
			return 1
		}
		return 0
	})
	type movableRow struct {
		items        []movableBlock
		top          float64
		bottom       float64
		anchorTop    float64
		anchorBottom float64
	}
	var rows []movableRow
	for _, item := range below {
		itemBottom := item.bounds.Y + item.bounds.H
		if len(rows) > 0 {
			last := &rows[len(rows)-1]
			anchorH := last.anchorBottom - last.anchorTop
			minH := math.Min(anchorH, item.bounds.H)
			maxH := math.Max(anchorH, item.bounds.H)
			overlapY := math.Min(last.anchorBottom, itemBottom) - math.Max(last.anchorTop, item.bounds.Y)
			if minH > 0 && overlapY >= minH*0.5 && maxH <= minH*2.2 {
				overlapsX := false
				for _, existing := range last.items {
					overlapX := math.Min(existing.bounds.X+existing.bounds.W, item.bounds.X+item.bounds.W) - math.Max(existing.bounds.X, item.bounds.X)
					minW := math.Min(existing.bounds.W, item.bounds.W)
					if minW > 0 && overlapX >= minW*0.4 {
						overlapsX = true
						break
					}
				}
				if !overlapsX {
					last.items = append(last.items, item)
					if itemBottom > last.bottom {
						last.bottom = itemBottom
					}
					continue
				}
			}
		}
		rows = append(rows, movableRow{items: []movableBlock{item}, top: item.bounds.Y, bottom: itemBottom, anchorTop: item.bounds.Y, anchorBottom: itemBottom})
	}
	firstBarrierY := safeBottom
	for _, b := range barriers {
		if b.Y < firstBarrierY {
			firstBarrierY = b.Y
		}
	}
	first := rows[0]
	if first.top >= firstBarrierY {
		return nil
	}
	step := lineHeight
	if step <= 0 {
		step = 5
	}
	if deltaY > 0 {
		if newBottom+0.5 <= first.top {
			return nil
		}
		var movableRows []movableRow
		for _, row := range rows {
			if row.top >= firstBarrierY {
				break
			}
			movableRows = append(movableRows, row)
		}
		shifts := make([]float64, len(movableRows))
		cursor := newBottom + 0.5
		for i, row := range movableRows {
			need := cursor - row.top
			if need <= 0.05 {
				break
			}
			push := math.Min(deltaY, need)
			if i == 0 && deltaY > push {
				push = deltaY
			}
			shifts[i] = push
			cursor = math.Max(cursor, row.bottom+push+0.5)
		}
		if cursor > firstBarrierY {
			return nil
		}
		if root != nil {
			var indexes []int
			var matrices []Matrix
			for i, row := range movableRows {
				if shifts[i] <= 0.05 {
					break
				}
				shift := TranslationMatrix(0, shifts[i])
				for _, item := range row.items {
					indexes = append(indexes, item.index)
					matrices = append(matrices, shift)
				}
			}
			if len(indexes) == 0 {
				return nil
			}
			return e.transformCompositeMemberMatrices(page, *root, indexes, matrices)
		}
		var ids []string
		var matrices []Matrix
		for i, row := range movableRows {
			if shifts[i] <= 0.05 {
				break
			}
			shift := TranslationMatrix(0, shifts[i])
			for _, item := range row.items {
				ids = append(ids, item.id)
				matrices = append(matrices, shift)
			}
		}
		if len(ids) == 0 {
			return nil
		}
		return e.transformSelection(page, ids, nil, matrices)
	}
	if first.top-oldBottom > step*2.5 {
		return nil
	}
	if first.top+deltaY < newBottom+0.25 {
		deltaY = newBottom + 0.25 - first.top
		if deltaY >= -0.25 {
			return nil
		}
	}
	var targets []movableBlock
	for _, row := range rows {
		if row.top >= firstBarrierY {
			break
		}
		targets = append(targets, row.items...)
	}
	shift := TranslationMatrix(0, deltaY)
	if root != nil {
		indexes := make([]int, len(targets))
		for i, item := range targets {
			indexes[i] = item.index
		}
		return e.TransformCompositeObjectsMatrix(page, *root, indexes, shift)
	}
	ids := make([]string, len(targets))
	for i, item := range targets {
		ids[i] = item.id
	}
	return e.TransformObjectsMatrix(page, ids, shift)
}
