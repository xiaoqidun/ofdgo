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
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-text/typesetting/segmenter"
)

// textTagType 标识普通文字编辑标引，正文使用标准文字图元
const textTagType = "OFDGo.Text"

// textNamespace 标识普通文字编辑语义的命名空间，版本仅随不兼容的语义变更升级
const textNamespace = "https://ofdgo.aite.me/ns/text/1"

// richSyntheticBoldAdvanceRatio 与OOXGo合成粗体对齐的单字步进增量比例
const richSyntheticBoldAdvanceRatio = 0.032

// errNoTextReplaced 内部事务回滚哨兵，用于零替换时避免残留无用字体和空撤销记录
var errNoTextReplaced = errors.New("no text replaced")

// MissingGlyphError 字体缺字错误，FontID为OFD字体资源标识，FontName为字体名，Characters按首次出现顺序保留不重复的缺失字符
// 可通过errors.As从编辑错误中取得，不表示字体缺失或文件损坏
type MissingGlyphError struct {
	FontID     string `json:"fontID"`
	FontName   string `json:"fontName,omitempty"`
	Characters string `json:"characters"`
	Location   string `json:"location,omitempty"`
}

// TextLayout 本地横向段落选项
// Shape显式启用FontShaper，保存为标准TextCode和CGTransform，不改变阅读时的原文定位
// Shaping提供可比较的塑形选项，非零值也会启用塑形，并随排版元数据保存
// Wrap按CTM变换前的边界宽度折行，Align为left、center、right、justify或distributed
// LineHeight为毫米单位的基线间距，0使用字体度量；LetterSpacing为字素间的附加毫米间距，可为负
// WordSpacing为ASCII空格字符的附加毫米间距，可为负，用于保留全半角平衡宽空格等版面语义
// LeftIndent和RightIndent为左右缩进，FirstLineIndent为每段首行相对左缩进的偏移，单位为毫米
// AutoBidi自动识别双向文字并启用塑形，零值保持显式换行和左对齐
// AutoSpace启用中日韩文字与拉丁字母数字间的自动微距，CompressPunct启用东亚全角标点挤压
// SyntheticBoldAdvance启用与合成粗体对齐的字符步进增量，仅对非真粗体字库的粗体文字（TextObject的Weight>=600或RichText的Bold）生效，避免无独立粗体字库在重排时整体缩窄
type TextLayout struct {
	AutoBidi             bool
	AutoSpace            bool
	CompressPunct        bool
	SyntheticBoldAdvance bool
	Shape                bool
	Shaping              TextShapeOptions
	Wrap                 bool
	Align                string
	LineHeight           float64
	LetterSpacing        float64
	WordSpacing          float64
	LeftIndent           float64
	RightIndent          float64
	FirstLineIndent      float64
}

// TextStyle 文字样式增量
// Font为空时保留原字体，Size单位为毫米且为0时保留原字号
// Color为OFD的RGB分量字符串，空值保留原颜色，修改时保留原透明度
// Reflow显式重新排版，默认保留原文定位
type TextStyle struct {
	Font   string
	Size   float64
	Color  string
	Reflow bool
}

// TextReplaceOptions 指定正文查找并替换的匹配与排版参数
type TextReplaceOptions struct {
	Search   SearchOptions
	Font     string
	FontData []byte
	Reflow   bool
}

// TextReplaceResult 返回批量正文替换的统计与涉及页码
type TextReplaceResult struct {
	Replaced int   `json:"replaced"`
	Skipped  int   `json:"skipped"`
	Pages    []int `json:"pages,omitempty"`
}

// textLayout 保存可恢复的原文与排版选项，不参与阅读渲染
type textLayout struct {
	value     string
	options   TextLayout
	autoWidth bool
}

// textMetadata 保存原文、选项与标准定位摘要
type textMetadata struct {
	Text      string     `json:"text"`
	Layout    TextLayout `json:"layout"`
	AutoWidth bool       `json:"autoWidth"`
	Digest    string     `json:"digest"`
}

// richRangeEdit 保存待批量应用于同一富文本对象的单个码点区间替换
type richRangeEdit struct {
	start       int
	end         int
	replacement string
}

// templateTextKey 唯一标识模板页内（含嵌套复合对象内）的成员文字对象，用于多页共享模板替换去重
type templateTextKey struct {
	templateKey string
	pathKey     string
	index       int
}

// templateTextHit 表示在模板页内精确定位到的单处文字或富文本匹配
type templateTextHit struct {
	templateID     string
	templateKey    string
	parentChildren []int
	index          int
	rich           bool
	start          int
	end            int
}

// templateTextEditGroup 汇总同一模板成员在一次批量替换中的多处不重叠修改
type templateTextEditGroup struct {
	templateID     string
	templateKey    string
	parentChildren []int
	index          int
	rich           bool
	firstPage      int
	edits          []richRangeEdit
	seenRanges     map[[2]int]bool
	pages          map[int]bool
}

// cachedTemplateRichMember 缓存模板内富文本复合对象的成员偏移表以加速批量查找
type cachedTemplateRichMember struct {
	rich         RichText
	memberOffset map[string]int
}

// cachedTemplateMembers 缓存单个模板页或嵌套复合容器的成员列表、富文本索引及子容器缓存
type cachedTemplateMembers struct {
	members  []CompositeMember
	rich     map[int]*cachedTemplateRichMember
	notRich  map[int]bool
	children map[int]*cachedTemplateMembers
}

// pageTableTextHit 记录表格复合对象内部单个文本成员所属主单元格与码点偏移
type pageTableTextHit struct {
	masterIdx int
	offset    int
}

// cachedPageTable 保存单页内单个结构化表格的解析快照与成员映射
type cachedPageTable struct {
	id         string
	hasBox     bool
	box        Box
	tbl        Table
	masters    []tableMasterCoord
	memberCell map[string]pageTableTextHit
}

// pageTableMatchCache 缓存单页结构化表格定位索引以避免批量替换重复解析
type pageTableMatchCache struct {
	loaded bool
	tables []cachedPageTable
}

// missingGlyphError 汇总缺失字符，无缺字时返回nil
// 入参: id 字体资源标识, characters 缺失字符
// 返回: error 缺字诊断
func missingGlyphError(id string, characters []rune) error {
	if len(characters) == 0 {
		return nil
	}
	seen := make(map[rune]bool)
	var value strings.Builder
	for _, char := range characters {
		if !seen[char] {
			seen[char] = true
			value.WriteRune(char)
		}
	}
	return &MissingGlyphError{FontID: id, Characters: value.String()}
}

// rewriteTextDeltas 按需读取并局部替换字符步进，保留末尾附加位移及其重复编码
// 入参: value 原位移, old 原字符, replacement 替换字符, start 起点, end 终点, oldAdvance 原字符步进, advance 新增字符步进
// 返回: string 更新后的位移数组
func rewriteTextDeltas(value string, old, replacement []rune, start, end int, oldAdvance func(int, rune) float64, advance func(rune) float64) string {
	deltas := textPositionValues{data: value, compressed: true}
	steps := make([]float64, len(old))
	complete := len(old) == 0
	for i, char := range old {
		steps[i] = oldAdvance(i, char)
		delta, ok := deltas.next()
		if ok || i < len(old)-1 && deltas.present {
			steps[i] = delta
		}
		complete = ok
	}
	tracking := 0.0
	if len(old) > 0 && (len(old) > 1 || deltas.present) {
		index := min(start, max(0, len(old)-2))
		tracking = steps[index] - oldAdvance(index, old[index])
	}
	if !complete && start == len(old) && len(old) > 0 && len(replacement) > 0 {
		steps[len(old)-1] += tracking
	}
	result := append([]float64(nil), steps[:start]...)
	for _, char := range replacement {
		result = append(result, advance(char)+tracking)
	}
	result = append(result, steps[end:]...)
	if !complete {
		result = result[:len(result)-1]
	}
	var output strings.Builder
	write := func(field string) {
		if output.Len() != 0 {
			output.WriteByte(' ')
		}
		output.WriteString(field)
	}
	for _, delta := range result {
		write(ofdNumber(delta))
	}
	if deltas.repeat > 0 {
		if deltas.repeat > 1 {
			write("g")
			write(strconv.Itoa(deltas.repeat))
		}
		write(ofdNumber(deltas.value))
	}
	if tail := strings.TrimSpace(deltas.data); tail != "" {
		write(tail)
	}
	return output.String()
}

// isEastAsianAutoSpaceCJK 判断码点是否属于触发中西文自动间距的东亚表意或假名文字
// 入参: r 字符码点
// 返回: bool 是否为东亚正文字符
func isEastAsianAutoSpaceCJK(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) ||
		(r >= 0x3400 && r <= 0x4DBF) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0x3040 && r <= 0x30FF) ||
		(r >= 0xAC00 && r <= 0xD7AF) ||
		(r >= 0x20000 && r <= 0x2FA1F)
}

// isEastAsianAutoSpaceLatinOrDigit 判断码点是否属于触发中西文自动间距的拉丁字母或数字
// 入参: r 字符码点
// 返回: bool 是否为拉丁字母或数字
func isEastAsianAutoSpaceLatinOrDigit(r rune) bool {
	return (r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= 0x00C0 && r <= 0x024F && unicode.IsLetter(r))
}

// isEastAsianAutoSpacePair 判断相邻两字符是否构成中西文或中数字自动微距边界
// 入参: prev 前一字符, next 后一字符
// 返回: bool 是否需要自动微距
func isEastAsianAutoSpacePair(prev, next rune) bool {
	return (isEastAsianAutoSpaceCJK(prev) && isEastAsianAutoSpaceLatinOrDigit(next)) ||
		(isEastAsianAutoSpaceLatinOrDigit(prev) && isEastAsianAutoSpaceCJK(next))
}

// isFullWidthOpenPunctRune 判断码点是否为东亚全角开标点
// 入参: r 字符码点
// 返回: bool 是否为全角开标点
func isFullWidthOpenPunctRune(r rune) bool {
	switch r {
	case '（', '《', '【', '「', '『', '“', '‘', '〔', '〈', '｛', '［', '〖', '〘', '〚', '〝':
		return true
	}
	return false
}

// isFullWidthCloseOrStopPunctRune 判断码点是否为东亚全角闭标点或句读标点
// 入参: r 字符码点
// 返回: bool 是否为全角闭标点或句读标点
func isFullWidthCloseOrStopPunctRune(r rune) bool {
	switch r {
	case '，', '。', '、', '；', '：', '！', '？', '）', '》', '】', '」', '』', '”', '’', '〕', '〉', '｝', '］', '．', '〗', '〙', '〛', '〞':
		return true
	}
	return false
}

// isEastAsianPunctPairCompressible 判断连续两个全角标点是否触发半格挤压
// 入参: prev 前一标点, next 后一标点
// 返回: bool 是否应挤压半格
func isEastAsianPunctPairCompressible(prev, next rune) bool {
	prevClose := isFullWidthCloseOrStopPunctRune(prev)
	prevOpen := isFullWidthOpenPunctRune(prev)
	nextClose := isFullWidthCloseOrStopPunctRune(next)
	nextOpen := isFullWidthOpenPunctRune(next)
	return (prevClose && (nextClose || nextOpen)) || (prevOpen && nextOpen)
}

// eastAsianCharSize 返回指定位置字符的有效字号，缺失时回落邻近或默认字号
// 入参: sizes 字符字号数组, idx 字符索引
// 返回: float64 有效字号（单位mm）
func eastAsianCharSize(sizes []float64, idx int) float64 {
	if idx >= 0 && idx < len(sizes) && sizes[idx] > 0 {
		return sizes[idx]
	}
	for _, s := range sizes {
		if s > 0 {
			return s
		}
	}
	return 0
}

// applyEastAsianTextSpacing 向字符步进施加中西文自动微距与连续全角标点对挤压
// 入参: runes 字符序列, sizes 字符字号, advances 待更新步进, autoSpace 是否启用自动微距, compressPunct 是否启用标点挤压
func applyEastAsianTextSpacing(runes []rune, sizes, advances []float64, autoSpace, compressPunct bool) {
	if (!autoSpace && !compressPunct) || len(runes) < 2 || len(advances) < len(runes) {
		return
	}
	for i := 0; i+1 < len(runes); i++ {
		if autoSpace && isEastAsianAutoSpacePair(runes[i], runes[i+1]) {
			sz := max(eastAsianCharSize(sizes, i), eastAsianCharSize(sizes, i+1))
			if sz > 0 {
				advances[i] += sz * 0.25
			}
			continue
		}
		if compressPunct && isEastAsianPunctPairCompressible(runes[i], runes[i+1]) {
			sz := eastAsianCharSize(sizes, i)
			if nextSz := eastAsianCharSize(sizes, i+1); nextSz > 0 && (sz <= 0 || nextSz < sz) {
				sz = nextSz
			}
			if sz > 0 {
				advances[i] = max(sz*0.35, advances[i]-sz*0.50)
			}
		}
	}
}

// eastAsianLinePunctCompressCap 计算单行内全角开闭与句读标点可用于吸收轻微超宽的最大压缩总量
// 入参: runes 行字符, sizes 字符字号, advances 当前步进
// 返回: float64 可压缩总宽度（单位mm）
func eastAsianLinePunctCompressCap(runes []rune, sizes, advances []float64) float64 {
	total := 0.0
	for k, r := range runes {
		sz := eastAsianCharSize(sizes, k)
		if sz <= 0 {
			continue
		}
		if isFullWidthCloseOrStopPunctRune(r) {
			if k+1 < len(runes) && isEastAsianPunctPairCompressible(r, runes[k+1]) {
				continue
			}
			if capW := min(sz*0.28, max(0, advances[k]-sz*0.55)); capW > 1e-4 {
				total += capW
			}
		} else if isFullWidthOpenPunctRune(r) && k > 0 {
			if isEastAsianPunctPairCompressible(runes[k-1], r) {
				continue
			}
			if capW := min(sz*0.28, max(0, advances[k-1]-sz*0.35)); capW > 1e-4 {
				total += capW
			}
		}
	}
	return total
}

// compressEastAsianLinePunct 按比例压缩行内全角标点白边以吸收行末轻微超宽
// 入参: runes 行字符, sizes 字符字号, advances 待扣减步进, overflow 超宽量（单位mm）
// 返回: bool 是否完全吸收超宽量
func compressEastAsianLinePunct(runes []rune, sizes, advances []float64, overflow float64) bool {
	if overflow <= 0 || len(runes) == 0 || len(advances) < len(runes) {
		return overflow <= 0
	}
	total := eastAsianLinePunctCompressCap(runes, sizes, advances)
	if total < overflow {
		return false
	}
	ratio := overflow / total
	for k, r := range runes {
		sz := eastAsianCharSize(sizes, k)
		if sz <= 0 {
			continue
		}
		if isFullWidthCloseOrStopPunctRune(r) {
			if k+1 < len(runes) && isEastAsianPunctPairCompressible(r, runes[k+1]) {
				continue
			}
			if capW := min(sz*0.28, max(0, advances[k]-sz*0.55)); capW > 1e-4 {
				advances[k] -= capW * ratio
			}
		} else if isFullWidthOpenPunctRune(r) && k > 0 {
			if isEastAsianPunctPairCompressible(runes[k-1], r) {
				continue
			}
			if capW := min(sz*0.28, max(0, advances[k-1]-sz*0.35)); capW > 1e-4 {
				advances[k-1] -= capW * ratio
			}
		}
	}
	return true
}

// breakTextLines 优先使用Unicode断行机会，过长词仅在字素边界折行，不丢弃空白
// 入参: runes 段落字符, advances 含字距的字符步进, width 本地排版宽度, wrap 是否自动折行, spacing 附加字距, indent 首行缩进
// 返回: [][2]int 各行的字符起止索引，左闭右开
func breakTextLines(runes []rune, advances []float64, width float64, wrap bool, spacing, indent float64) [][2]int {
	return breakTextLinesWithOptions(runes, nil, advances, width, wrap, spacing, indent, false, false)
}

// breakTextLinesWithOptions 在支持中西文自动微距与东亚标点挤压条件下执行Unicode断行
// 入参: runes 段落字符, sizes 字符字号, advances 含字距的字符步进, width 本地排版宽度, wrap 是否自动折行, spacing 附加字距, indent 首行缩进, autoSpace 是否启用自动微距, compressPunct 是否启用标点挤压
// 返回: [][2]int 各行的字符起止索引，左闭右开
func breakTextLinesWithOptions(runes []rune, sizes, advances []float64, width float64, wrap bool, spacing, indent float64, autoSpace, compressPunct bool) [][2]int {
	if !wrap || len(runes) == 0 {
		return [][2]int{{0, len(runes)}}
	}
	work := advances
	if autoSpace || compressPunct {
		work = slices.Clone(advances)
		applyEastAsianTextSpacing(runes, sizes, work, autoSpace, compressPunct)
	}
	visibleAll := len(runes)
	for visibleAll > 0 && runes[visibleAll-1] == ' ' {
		visibleAll--
	}
	if visibleAll == 0 {
		return [][2]int{{0, len(runes)}}
	}
	totalW, hasNeg := 0.0, false
	for i := 0; i < visibleAll; i++ {
		if work[i] < 0 {
			hasNeg = true
			break
		}
		totalW += work[i]
	}
	if !hasNeg && totalW-spacing <= width-indent {
		return [][2]int{{0, len(runes)}}
	}
	var seg segmenter.Segmenter
	seg.Init(runes)
	breaks := make([]bool, len(runes)+1)
	for it := seg.LineIterator(); it.Next(); {
		line := it.Line()
		breaks[line.Offset+len(line.Text)] = true
	}
	var ends []int
	for it := seg.GraphemeIterator(); it.Next(); {
		cluster := it.Grapheme()
		ends = append(ends, cluster.Offset+len(cluster.Text))
	}
	sums := make([]float64, len(runes)+1)
	for i, advance := range work {
		sums[i+1] = sums[i] + advance
	}
	var lines [][2]int
	for start, cursor := 0, 0; start < len(runes); {
		available := width
		if start == 0 {
			available -= indent
		}
		end, legal, next := start, start, cursor
		for next < len(ends) {
			candidate := ends[next]
			visible := candidate
			for visible > start && runes[visible-1] == ' ' {
				visible--
			}
			length := sums[visible] - sums[start]
			if visible > start {
				length -= spacing
				if (autoSpace || compressPunct) && visible < len(runes) && work[visible-1] != advances[visible-1] {
					length -= work[visible-1] - advances[visible-1]
				}
			}
			if length > available && end > start {
				var subSizes []float64
				if len(sizes) >= visible {
					subSizes = sizes[start:visible]
				}
				if compressPunct {
					saved, restored := 0.0, false
					if visible > start && visible < len(runes) && work[visible-1] != advances[visible-1] {
						saved = work[visible-1]
						work[visible-1] = advances[visible-1]
						restored = true
					}
					capW := eastAsianLinePunctCompressCap(runes[start:visible], subSizes, work[start:visible])
					if restored {
						work[visible-1] = saved
					}
					if capW >= length-available {
						end = candidate
						next++
						if breaks[end] {
							legal = end
						}
						continue
					}
				}
				break
			}
			end = candidate
			next++
			if breaks[end] {
				legal = end
			}
			if length > available {
				break
			}
		}
		if end < len(runes) && legal > start {
			end = legal
		}
		lines = append(lines, [2]int{start, end})
		start = end
		for cursor < len(ends) && ends[cursor] <= start {
			cursor++
		}
	}
	return lines
}

// alignTextLineWithOptions 在支持中西文自动间距优先伸展条件下将行对齐转换为标准X和DeltaX
// 入参: runes 行内字符, sizes 字符字号, advances 含字距的字符步进, width 本地排版宽度, alignment 对齐方式, justify 是否允许本行两端对齐, spacing 附加字距, clusters 可选塑形簇起点, autoSpace 是否启用自动微距优先伸展
// 返回: float64 行首X坐标, string 字符间的DeltaX序列
func alignTextLineWithOptions(runes []rune, sizes, advances []float64, width float64, alignment string, justify bool, spacing float64, clusters map[int]bool, autoSpace bool) (float64, string) {
	end := len(runes)
	for end > 0 && runes[end-1] == ' ' {
		end--
	}
	length := 0.0
	for _, advance := range advances[:end] {
		length += advance
	}
	if end > 0 {
		length -= spacing
	}
	x, extra := 0.0, max(0, width-length)
	if alignment == "center" {
		x = extra / 2
	} else if alignment == "right" {
		x = extra
	}
	gaps := make(map[int]bool)
	if alignment == "justify" && justify && extra > 0 {
		var seg segmenter.Segmenter
		seg.Init(runes[:end])
		for it := seg.LineIterator(); it.Next(); {
			line := it.Line()
			at := line.Offset + len(line.Text)
			if at < end {
				gaps[at-1] = true
			}
		}
	}
	if alignment == "distributed" && extra > 0 {
		var seg segmenter.Segmenter
		seg.Init(runes[:end])
		for it := seg.GraphemeIterator(); it.Next(); {
			cluster := it.Grapheme()
			at := cluster.Offset + len(cluster.Text)
			if at < end && (clusters == nil || clusters[at]) {
				gaps[at-1] = true
			}
		}
	}
	extras := make([]float64, max(0, len(runes)-1))
	if extra > 0 && len(gaps) > 0 {
		rem := extra
		if alignment == "justify" && autoSpace {
			autoCap := 0.0
			for idx := 0; idx+1 < end; idx++ {
				if gaps[idx] && isEastAsianAutoSpacePair(runes[idx], runes[idx+1]) {
					if sz := max(eastAsianCharSize(sizes, idx), eastAsianCharSize(sizes, idx+1)); sz > 0 {
						autoCap += sz * 0.25
					}
				}
			}
			if autoCap > 0 {
				take := min(rem, autoCap)
				for idx := 0; idx+1 < end; idx++ {
					if gaps[idx] && isEastAsianAutoSpacePair(runes[idx], runes[idx+1]) {
						if sz := max(eastAsianCharSize(sizes, idx), eastAsianCharSize(sizes, idx+1)); sz > 0 {
							extras[idx] += take * ((sz * 0.25) / autoCap)
						}
					}
				}
				rem -= take
			}
		}
		if rem > 1e-6 {
			otherCount := 0
			if alignment == "justify" && autoSpace {
				for idx := 0; idx+1 < end; idx++ {
					if gaps[idx] && !isEastAsianAutoSpacePair(runes[idx], runes[idx+1]) {
						otherCount++
					}
				}
			}
			if otherCount > 0 {
				each := rem / float64(otherCount)
				for idx := 0; idx+1 < end; idx++ {
					if gaps[idx] && !isEastAsianAutoSpacePair(runes[idx], runes[idx+1]) {
						extras[idx] += each
					}
				}
			} else {
				each := rem / float64(len(gaps))
				for idx := 0; idx+1 < end; idx++ {
					if gaps[idx] {
						extras[idx] += each
					}
				}
			}
		}
	}
	deltas := make([]string, max(0, len(runes)-1))
	for i := range deltas {
		deltas[i] = ofdNumber(advances[i] + extras[i])
	}
	return x, strings.Join(deltas, " ")
}

// applyWordSpacingAdvances 将空格附加毫米间距叠加到每个ASCII空格步进上
// 入参: runes 字符序列, advances 待更新步进, wordSpacing 空格附加间距（单位mm）
func applyWordSpacingAdvances(runes []rune, advances []float64, wordSpacing float64) {
	if wordSpacing == 0 {
		return
	}
	limit := min(len(runes), len(advances))
	for i := 0; i < limit; i++ {
		if runes[i] == ' ' {
			advances[i] = max(0, advances[i]+wordSpacing)
		}
	}
}

// spaceTextAdvances 将字距加入各字素末尾，不拆散组合字符
// 入参: runes 段落字符, advances 待更新的字符步进, spacing 附加毫米字距
func spaceTextAdvances(runes []rune, advances []float64, spacing float64) {
	if spacing == 0 {
		return
	}
	var seg segmenter.Segmenter
	seg.Init(runes)
	for it := seg.GraphemeIterator(); it.Next(); {
		cluster := it.Grapheme()
		advances[cluster.Offset+len(cluster.Text)-1] += spacing
	}
}

// textAdvanceDeltas 按步进函数生成字符间的标准增量位移序列
// 入参: content 字符序列, advance 字符步进函数
// 返回: string 空格分隔的位移序列
func textAdvanceDeltas(content []rune, advance func(rune) float64) string {
	if len(content) <= 1 {
		return ""
	}
	deltas := make([]string, len(content)-1)
	for i := range deltas {
		deltas[i] = ofdNumber(advance(content[i]))
	}
	return strings.Join(deltas, " ")
}

// fillMissingTextDeltas 尽量保留原有自定义字距，仅在缺失或长度不足时按新字体步进补齐
// 入参: raw 原增量位移序列, runes 字符序列, advance 新字体字符步进函数
// 返回: string 补齐后的增量位移序列
func fillMissingTextDeltas(raw string, runes []rune, advance func(rune) float64) string {
	need := len(runes) - 1
	if need <= 0 {
		return raw
	}
	if raw == "" {
		return textAdvanceDeltas(runes, advance)
	}
	values := textPositionValues{data: raw, compressed: true}
	existing := make([]float64, 0, need)
	for len(existing) < need {
		v, ok := values.next()
		if !ok {
			break
		}
		existing = append(existing, v)
	}
	if len(existing) == need {
		return raw
	}
	deltas := make([]string, need)
	for i := 0; i < len(existing); i++ {
		deltas[i] = ofdNumber(existing[i])
	}
	for i := len(existing); i < need; i++ {
		deltas[i] = ofdNumber(advance(runes[i]))
	}
	return strings.Join(deltas, " ")
}

// updateTextDeltasForFont 在更换新字体并清除旧子集CGTransform后按新字体度量补齐缺失步进并保留自定义字距
// 入参: obj 文字对象指针, sfnt 新字体度量
func updateTextDeltasForFont(obj *TextObject, sfnt FontMetrics) {
	unit := obj.Size / float64(sfnt.UnitsPerEm())
	if obj.HScale != 0 {
		unit *= obj.HScale
	}
	vertical := obj.ReadDirection == 90 || obj.ReadDirection == 270
	advance := func(char rune) float64 {
		return float64(sfnt.GlyphAdvance(sfnt.GlyphIndex(char))) * unit
	}
	verticalAdvance := func(char rune) float64 {
		if obj.CharDirection == 90 || obj.CharDirection == 270 {
			return advance(char)
		}
		return obj.Size
	}
	for i := range obj.TextCode {
		if obj.TextCode[i].Index != "" {
			continue
		}
		runes := textCodeRunes(obj.TextCode[i].Value)
		if vertical {
			obj.TextCode[i].DeltaY = fillMissingTextDeltas(obj.TextCode[i].DeltaY, runes, verticalAdvance)
			continue
		}
		obj.TextCode[i].DeltaX = fillMissingTextDeltas(obj.TextCode[i].DeltaX, runes, advance)
	}
}

// textHasComplexHorizontalOffsets 判断水平文本定位是否存在负横向步进或非零纵向偏移
// 入参: obj 文本对象
// 返回: bool 是否包含需要重排的复杂定位偏移
func textHasComplexHorizontalOffsets(obj TextObject) bool {
	for _, code := range obj.TextCode {
		if code.DeltaX != "" {
			for _, value := range parseFloats(code.DeltaX) {
				if value < 0 {
					return true
				}
			}
		}
		if code.DeltaY != "" {
			for _, value := range parseFloats(code.DeltaY) {
				if value != 0 {
					return true
				}
			}
		}
	}
	return false
}

// textHasCombinedCGTransform 判断字形映射列表是否包含多对一或一对多组合映射
// 入参: transforms 字形映射列表
// 返回: bool 是否包含组合映射
func textHasCombinedCGTransform(transforms []CGTransform) bool {
	for _, transform := range transforms {
		if transform.CodeCount != transform.GlyphCount {
			return true
		}
	}
	return false
}

// rewriteTextCGTransforms 按单段增删区间平移并裁剪一对一字形映射，保留未改字符原字形
// 入参: transforms 已按位置排序的一对一字形映射, editStart 替换起点, editEnd 替换终点, insertLen 新增字符数
// 返回: []CGTransform 更新后的字形映射列表
func rewriteTextCGTransforms(transforms []CGTransform, editStart, editEnd, insertLen int) []CGTransform {
	delta := insertLen - (editEnd - editStart)
	result := make([]CGTransform, 0, len(transforms))
	for _, transform := range transforms {
		tStart := transform.CodePosition
		tEnd := tStart + transform.CodeCount
		if tEnd <= editStart {
			result = append(result, transform)
			continue
		}
		if tStart >= editEnd {
			transform.CodePosition += delta
			result = append(result, transform)
			continue
		}
		glyphs := splitGlyphIDs(transform.Glyphs)
		if tStart < editStart {
			keep := editStart - tStart
			result = append(result, CGTransform{
				CodePosition: tStart,
				CodeCount:    keep,
				GlyphCount:   keep,
				Glyphs:       strings.Join(glyphs[:keep], " "),
			})
		}
		if tEnd > editEnd {
			keepStart := editEnd - tStart
			keep := tEnd - editEnd
			result = append(result, CGTransform{
				CodePosition: editEnd + delta,
				CodeCount:    keep,
				GlyphCount:   keep,
				Glyphs:       strings.Join(glyphs[keepStart:], " "),
			})
		}
	}
	return result
}

// expandReplaceText 在正则模式下结合前后上下文展开捕获组占位符，字面模式原样返回替换文本
// 入参: compiled 预编译查询, before 命中前文, matched 命中原文, after 命中后文, replacement 替换模板
// 返回: string 展开后的替换内容
func expandReplaceText(compiled *compiledSearchQuery, before, matched, after, replacement string) string {
	if compiled == nil || compiled.re == nil {
		return replacement
	}
	if before != "" || after != "" {
		full := before + matched + after
		wantStart, wantEnd := len(before), len(before)+len(matched)
		for _, sub := range compiled.re.FindAllStringSubmatchIndex(full, -1) {
			if len(sub) >= 2 && sub[0] == wantStart && sub[1] == wantEnd {
				return string(compiled.re.ExpandString(nil, replacement, full, sub))
			}
		}
	}
	sub := compiled.re.FindStringSubmatchIndex(matched)
	if sub == nil {
		return replacement
	}
	return string(compiled.re.ExpandString(nil, replacement, matched, sub))
}

// matchBoxesOverlapObject 校验搜索命中的视口高亮框是否与页面物理对象边界在容差内相交
// 入参: boxes 视口高亮框, pageBox 页面物理原点区域, objBox 对象物理边界
// 返回: bool 是否相交
func matchBoxesOverlapObject(boxes []Box, pageBox, objBox Box) bool {
	if len(boxes) == 0 {
		return true
	}
	expanded := Box{X: objBox.X - 2, Y: objBox.Y - 2, W: objBox.W + 4, H: objBox.H + 4}
	for _, b := range boxes {
		pb := Box{X: b.X + pageBox.X, Y: b.Y + pageBox.Y, W: b.W, H: b.H}
		if boxesIntersect(pb, expanded) {
			return true
		}
	}
	return false
}

// templateChildrenPathKey 将模板内嵌套复合子路径序号格式化为唯一去重键
// 入参: children 嵌套子路径序号列表
// 返回: string 规范化路径键
func templateChildrenPathKey(children []int) string {
	if len(children) == 0 {
		return ""
	}
	var b strings.Builder
	for i, idx := range children {
		if i > 0 {
			b.WriteByte('/')
		}
		b.WriteString(strconv.Itoa(idx))
	}
	return b.String()
}

// newPageTableMatchCache 创建单页表格定位缓存
// 返回: *pageTableMatchCache 缓存实例
func newPageTableMatchCache() *pageTableMatchCache {
	return &pageTableMatchCache{}
}

// matchRichTextRange 在已解析富文本内按大小写策略与上下文匹配精准码点区间
// 入参: rich 已解析富文本, match 搜索命中项, targetApprox 近似起始码点（负数表示不按偏移优先）, caseSensitive 是否区分大小写
// 返回: int 起始码点, int 结束码点, bool 是否精确定位
func matchRichTextRange(rich RichText, match TextMatch, targetApprox int, caseSensitive bool) (int, int, bool) {
	fullRunes := []rune(rich.Text())
	needle := []rune(match.Text)
	if len(needle) == 0 {
		return 0, 0, false
	}
	eq := func(a, b string) bool {
		if caseSensitive {
			return a == b
		}
		return strings.EqualFold(a, b)
	}
	type span struct{ s, e int }
	var candidates []span
	for i := 0; i+len(needle) <= len(fullRunes); i++ {
		if eq(string(fullRunes[i:i+len(needle)]), match.Text) {
			candidates = append(candidates, span{i, i + len(needle)})
		}
	}
	if len(candidates) == 0 {
		compactNeedle := compactSearchText(match.Text)
		compactLen := utf8.RuneCountInString(compactNeedle)
		if compactLen > 0 {
			for i := 0; i < len(fullRunes); i++ {
				if unicode.IsSpace(fullRunes[i]) {
					continue
				}
				var acc strings.Builder
				accRunes := 0
				for j := i; j < len(fullRunes); j++ {
					if !unicode.IsSpace(fullRunes[j]) {
						acc.WriteRune(fullRunes[j])
						accRunes++
					}
					if accRunes >= compactLen {
						if eq(acc.String(), compactNeedle) {
							candidates = append(candidates, span{i, j + 1})
						}
						break
					}
				}
			}
		}
	}
	if len(candidates) == 0 {
		return 0, 0, false
	}
	best := candidates[0]
	bestScore := math.MaxInt
	beforeRunes := []rune(match.Before)
	afterRunes := []rune(match.After)
	for _, cand := range candidates {
		score := 0
		if targetApprox >= 0 {
			dist := cand.s - targetApprox
			if dist < 0 {
				dist = -dist
			}
			score = dist
		}
		if len(beforeRunes) > 0 {
			bLen := min(len(beforeRunes), cand.s)
			if bLen > 0 && !eq(string(fullRunes[cand.s-bLen:cand.s]), string(beforeRunes[len(beforeRunes)-bLen:])) {
				score += 10000
			}
		}
		if len(afterRunes) > 0 {
			aLen := min(len(afterRunes), len(fullRunes)-cand.e)
			if aLen > 0 && !eq(string(fullRunes[cand.e:cand.e+aLen]), string(afterRunes[:aLen])) {
				score += 10000
			}
		}
		if score < bestScore {
			bestScore = score
			best = cand
		}
	}
	return best.s, best.e, true
}

// locateSelectionMatchRange 将多对象搜索命中区段映射为合并选区文本中的严格连续码点区间
// 入参: analysis 文本选区分析结果, parts 命中对象片段, matched 命中原文
// 返回: int 选区起始码点, int 选区结束码点, bool 是否成功定位
func locateSelectionMatchRange(analysis TextSelectionAnalysis, parts []TextMatchPart, matched string) (int, int, bool) {
	partRange := make(map[string][2]int, len(analysis.Parts))
	for _, p := range analysis.Parts {
		partRange[p.ID] = [2]int{p.Start, p.End}
	}
	type interval struct{ s, e int }
	intervals := make([]interval, 0, len(parts))
	for _, part := range parts {
		pr, ok := partRange[part.ID]
		if !ok {
			return 0, 0, false
		}
		s, e := pr[0]+part.Start, pr[0]+part.End
		if s < pr[0] || e > pr[1] || e < s {
			return 0, 0, false
		}
		intervals = append(intervals, interval{s, e})
	}
	if len(intervals) == 0 {
		return 0, 0, false
	}
	slices.SortFunc(intervals, func(a, b interval) int {
		if a.s < b.s {
			return -1
		}
		if a.s > b.s {
			return 1
		}
		return 0
	})
	analysisRunes := []rune(analysis.Text)
	minPos, maxPos := intervals[0].s, intervals[0].e
	for _, iv := range intervals[1:] {
		if iv.s > maxPos {
			gap := string(analysisRunes[maxPos:iv.s])
			if gap != "\n" && gap != " " {
				return 0, 0, false
			}
		}
		if iv.e > maxPos {
			maxPos = iv.e
		}
	}
	if minPos < 0 || maxPos < minPos || maxPos > len(analysisRunes) {
		return 0, 0, false
	}
	if matched != "" && !strings.EqualFold(compactSearchText(string(analysisRunes[minPos:maxPos])), compactSearchText(matched)) {
		return 0, 0, false
	}
	return minPos, maxPos, true
}

// replaceRichTextRange 替换RichText中指定码点区间的内容并尽量保留原位置字符样式
// 入参: rich 原始富文本, start 起始码点, end 结束码点, replacement 替换内容, fontID 可选覆盖字体
// 返回: RichText 更新后的富文本
func replaceRichTextRange(rich RichText, start, end int, replacement, fontID string) RichText {
	result := cloneEditorData(rich)
	var runs []RichTextRun
	pos := 0
	inserted := false
	for _, run := range result.Runs {
		r := []rune(run.Text)
		nextPos := pos + len(r)
		if nextPos <= start || pos >= end {
			runs = append(runs, run)
			pos = nextPos
			continue
		}
		if pos < start {
			runs = append(runs, RichTextRun{Text: string(r[:start-pos]), Format: run.Format})
		}
		if !inserted {
			if replacement != "" {
				format := run.Format
				if fontID != "" {
					format.Font = fontID
				}
				runs = append(runs, RichTextRun{Text: replacement, Format: format})
			}
			inserted = true
		}
		if nextPos > end {
			runs = append(runs, RichTextRun{Text: string(r[end-pos:]), Format: run.Format})
		}
		pos = nextPos
	}
	if !inserted && replacement != "" && len(result.Runs) > 0 {
		format := result.Runs[len(result.Runs)-1].Format
		if fontID != "" {
			format.Font = fontID
		}
		runs = append(runs, RichTextRun{Text: replacement, Format: format})
	}
	result.Runs = slices.Clip(runs)
	return result
}

// Error 返回缺失字符、Unicode码点、字体名与位置诊断
// 返回: string 错误描述
func (e *MissingGlyphError) Error() string {
	if e == nil {
		return ""
	}
	var codes []string
	for _, char := range e.Characters {
		codes = append(codes, fmt.Sprintf("%q(U+%04X)", char, char))
	}
	label := fmt.Sprintf("%q", e.FontID)
	if name := strings.TrimSpace(e.FontName); name != "" && name != e.FontID {
		label = fmt.Sprintf("%q(%s)", e.FontID, name)
	}
	msg := fmt.Sprintf("font %s does not contain %s", label, strings.Join(codes, ", "))
	if loc := strings.TrimSpace(e.Location); loc != "" {
		msg = fmt.Sprintf("%s at %s", msg, loc)
	}
	return msg
}

// StyleText 原子更新同页文字样式，全部校验通过后提交一次撤销记录
// 已知段落重新排版；原布局未知时替换字体和颜色保留坐标，不允许自动调整字号
// 入参: page 页面索引, ids 文字对象标识, style 样式增量
// 返回: error 错误信息
func (e *Editor) StyleText(page int, ids []string, style TextStyle) (err error) {
	defer e.bindPageIndex(page)()
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil {
		return err
	}
	rollback := e.snapshotResources()
	defer func() {
		if err != nil {
			e.restoreResources(rollback)
		}
	}()
	updates, err := e.styleTextObjects(objects, style)
	if err != nil {
		return err
	}
	return e.UpdateObjects(page, updates)
}

// UpdateTextContent 修改文字内容及样式，原文保留定位，已知段落按排版选项重排
// 原文等长替换保留全部位移，单个TextCode内增删仅调整局部步进，跨定位段增删需显式重排
// 入参: page 页面索引, id 文字对象标识, value 新内容, style 样式增量
// 返回: error 错误信息
func (e *Editor) UpdateTextContent(page int, id, value string, style TextStyle) (err error) {
	defer e.bindPageIndex(page)()
	capability, err := e.ObjectCapabilities(page, id)
	if err != nil {
		return err
	}
	if !capability.ReplaceFont && (style != (TextStyle{}) || !capability.Transform) {
		return capability.editError()
	}
	object, err := e.Object(page, id)
	if err != nil {
		return err
	}
	if !capability.LayoutKnown && style == (TextStyle{}) {
		if object.Type != "TextObject" {
			return fmt.Errorf("object %q is not text", id)
		}
		if err := e.RewriteText(object.TextObject, value); err != nil {
			return err
		}
		return e.updateObjects(page, []GraphicObject{object}, true)
	}
	rollback := e.snapshotResources()
	defer func() {
		if err != nil {
			e.restoreResources(rollback)
		}
	}()
	before := cloneEditorData(*object.TextObject)
	reflow := style.Reflow
	if reflow {
		if object.TextObject.ReadDirection != 0 || object.TextObject.CharDirection != 0 {
			return &EditError{Code: EditLayoutRequired, Err: fmt.Errorf("paragraph layout requires horizontal text")}
		}
		if style.Font != "" {
			object.TextObject.Font = style.Font
		}
		if style.Size != 0 {
			object.TextObject.Size = style.Size
		}
		layout := TextLayout{AutoBidi: true}
		if capability.LayoutKnown {
			_, layout = object.TextObject.TextLayout()
		}
		if err := e.layoutTextPreservingOrigin(object.TextObject, value, layout, before); err != nil {
			return err
		}
		style.Font, style.Size = "", 0
		style.Reflow = false
	}
	if capability.LayoutKnown && !reflow && (style.Font != "" || style.Size != 0) {
		if style.Font != "" {
			object.TextObject.Font = style.Font
		}
		if style.Size != 0 {
			object.TextObject.Size = style.Size
		}
		style.Font, style.Size = "", 0
	}
	if !capability.LayoutKnown && !reflow && style.Font != "" {
		if err := e.RewriteTextWithFont(object.TextObject, value, style.Font); err != nil {
			return err
		}
		style.Font = ""
	}
	updates, err := e.styleTextObjects([]GraphicObject{object}, style)
	if err != nil {
		return err
	}
	text := updates[0].TextObject
	if reflow {
		return e.updateObjects(page, updates, true)
	}
	if capability.LayoutKnown {
		_, layout := text.TextLayout()
		err = e.layoutTextPreservingOrigin(text, value, layout, before)
	} else {
		err = e.RewriteText(text, value)
	}
	if err != nil {
		return err
	}
	return e.updateObjects(page, updates, true)
}

// RewritePageText 按目标页面资源作用域保留原定位重写文字，不修改文档或历史
// 入参: page 页面索引, text 文字对象, value 新内容
// 返回: error 页面、字体或定位错误
func (e *Editor) RewritePageText(page int, text *TextObject, value string) error {
	if _, err := e.page(page); err != nil {
		return err
	}
	defer e.bindPageIndex(page)()
	return e.RewriteText(text, value)
}

// RewriteText 保留原文的字形定位，不修改对象样式或文档
// 等长替换保留各字原位；单段增删保留前缀和后缀步进，新增字符沿用局部字距
// 方向、缩放和修饰原样保留；单段纵排沿用现有纵向步进，其他复杂布局仅支持等长替换，合并字形需显式重排
// 首段缺失坐标仅在临时校验中恢复，不改写源坐标
// 入参: obj 原文字对象, value 新内容
// 返回: error 错误信息
func (e *Editor) RewriteText(obj *TextObject, value string) error {
	value = strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\r", "\n")
	if !utf8.ValidString(value) || strings.Contains(value, "\t") || strings.Trim(value, "\n") == "" {
		return fmt.Errorf("text must contain UTF-8 characters without tabs")
	}
	check := cloneEditorData(*obj)
	check.TextCode = textCodeOrigins(check.TextCode, 0)
	if err := e.prepareText(&check); err != nil {
		var missing *MissingGlyphError
		if !errors.As(err, &missing) {
			return err
		}
	}
	sfnt, err := e.editorFont(obj.Font)
	if err != nil {
		return err
	}
	old, next := []rune(obj.Text()), []rune(value)
	vertical := (obj.ReadDirection == 90 || obj.ReadDirection == 270) && obj.CharDirection == 0 && len(obj.TextCode) == 1 && (obj.TextCode[0].DeltaY != "" || len(old) == 1)
	reverseHorizontal := obj.ReadDirection == 180 && obj.CharDirection == 0 && len(obj.TextCode) == 1 && (obj.TextCode[0].DeltaX != "" || len(old) == 1)
	shapedLayout := obj.layout != nil && (obj.layout.options.Shape || obj.layout.options.Shaping != (TextShapeOptions{}) || obj.layout.options.AutoBidi)
	complex := obj.ReadDirection != 0 && !vertical && !reverseHorizontal || obj.CharDirection != 0 || textHasCombinedCGTransform(obj.CGTransform) || shapedLayout || obj.ReadDirection == 0 && textHasComplexHorizontalOffsets(*obj)
	if complex && len(old) != len(next) {
		return &EditError{Code: EditLayoutRequired, Err: fmt.Errorf("changing positioned text length requires explicit layout")}
	}
	var start, end, nextEnd int
	var missing []rune
	if len(old) == len(next) {
		for i, char := range next {
			if old[i] == char {
				continue
			}
			if char != '\n' && sfnt.GlyphIndex(char) == 0 {
				missing = append(missing, char)
			}
		}
	} else {
		for start < min(len(old), len(next)) && old[start] == next[start] {
			start++
		}
		end, nextEnd = len(old), len(next)
		for end > start && nextEnd > start && old[end-1] == next[nextEnd-1] {
			end--
			nextEnd--
		}
		for _, char := range next[start:nextEnd] {
			if char != '\n' && sfnt.GlyphIndex(char) == 0 {
				missing = append(missing, char)
			}
		}
	}
	if err := missingGlyphError(obj.Font, missing); err != nil {
		return err
	}
	codes := append([]TextCode(nil), obj.TextCode...)
	transforms := append([]CGTransform(nil), obj.CGTransform...)
	lines := newTextLineScanner(*obj)
	var editStart, editEnd, insertLen int
	if len(old) == len(next) {
		offset := 0
		for i := range codes {
			if lines.next(codes[i]) {
				if next[offset] != '\n' {
					return &EditError{Code: EditLayoutRequired, Err: fmt.Errorf("changing text lines requires explicit layout")}
				}
				offset++
			}
			end := offset + len(textCodeRunes(codes[i].Value))
			content := string(next[offset:end])
			if strings.Contains(content, "\n") {
				return &EditError{Code: EditLayoutRequired, Err: fmt.Errorf("changing text lines requires explicit layout")}
			}
			if content != string(textCodeRunes(codes[i].Value)) {
				codes[i].Value = escapeOFDText(content)
			}
			offset = end
		}
	} else {
		if strings.ContainsAny(string(old[start:end])+string(next[start:nextEnd]), "\n") {
			return &EditError{Code: EditLayoutRequired, Err: fmt.Errorf("changing text lines requires explicit layout")}
		}
		offset, codePos, changed := 0, 0, false
		for i := range codes {
			if lines.next(codes[i]) {
				offset++
			}
			runes := textCodeRunes(codes[i].Value)
			limit := offset + len(runes)
			if start >= offset && end <= limit {
				from, to := start-offset, end-offset
				replacement := next[start:nextEnd]
				content := append(append(append([]rune(nil), runes[:from]...), replacement...), runes[to:]...)
				if len(content) == 0 {
					return &EditError{Code: EditLayoutRequired, Err: fmt.Errorf("removing a positioned text run requires explicit layout")}
				}
				unit := obj.Size / float64(sfnt.UnitsPerEm())
				if obj.HScale != 0 {
					unit *= obj.HScale
				}
				var oldGlyphs map[int]uint16
				if !vertical && len(transforms) > 0 {
					oldGlyphs = make(map[int]uint16)
					for _, mapping := range transforms {
						glyphs := parseInts(mapping.Glyphs)
						for j, g := range glyphs {
							if j < mapping.CodeCount {
								oldGlyphs[mapping.CodePosition+j] = uint16(g)
							}
						}
					}
				}
				advance := func(char rune) float64 {
					if vertical {
						return 0
					}
					return float64(sfnt.GlyphAdvance(sfnt.GlyphIndex(char))) * unit
				}
				oldAdvance := func(idx int, char rune) float64 {
					if vertical {
						return 0
					}
					if gid, ok := oldGlyphs[codePos+idx]; ok {
						return float64(sfnt.GlyphAdvance(gid)) * unit
					}
					return advance(char)
				}
				if codes[i].DeltaX != "" {
					codes[i].DeltaX = rewriteTextDeltas(codes[i].DeltaX, runes, replacement, from, to, oldAdvance, advance)
				} else if !vertical && len(content) > 1 {
					deltas := make([]string, len(content)-1)
					for pos := range deltas {
						if pos < from {
							deltas[pos] = ofdNumber(oldAdvance(pos, runes[pos]))
						} else if pos < from+len(replacement) {
							deltas[pos] = ofdNumber(advance(replacement[pos-from]))
						} else {
							origIdx := to + (pos - from - len(replacement))
							deltas[pos] = ofdNumber(oldAdvance(origIdx, content[pos]))
						}
					}
					codes[i].DeltaX = strings.Join(deltas, " ")
				}
				if codes[i].DeltaY != "" {
					verticalAdvance := func(rune) float64 {
						if vertical {
							return obj.Size
						}
						return 0
					}
					codes[i].DeltaY = rewriteTextDeltas(codes[i].DeltaY, runes, replacement, from, to, func(_ int, r rune) float64 { return verticalAdvance(r) }, verticalAdvance)
				} else if vertical && len(content) > 1 {
					codes[i].DeltaY = textAdvanceDeltas(content, func(rune) float64 { return obj.Size })
				}
				codes[i].Value = escapeOFDText(string(content))
				editStart, editEnd, insertLen = codePos+from, codePos+to, len(replacement)
				changed = true
				break
			}
			offset = limit
			codePos += len(runes)
		}
		if !changed {
			return &EditError{Code: EditLayoutRequired, Err: fmt.Errorf("editing across positioned text runs requires explicit layout")}
		}
	}
	check = *obj
	check.TextCode = codes
	slices.SortStableFunc(transforms, func(a, b CGTransform) int { return cmp.Compare(a.CodePosition, b.CodePosition) })
	if len(old) == len(next) {
		position, mapping := 0, 0
		for i, code := range codes {
			before, after := textCodeRunes(obj.TextCode[i].Value), textCodeRunes(code.Value)
			for j, char := range after {
				if before[j] == char {
					continue
				}
				for mapping < len(transforms) && position+j >= transforms[mapping].CodePosition+transforms[mapping].CodeCount {
					mapping++
				}
				if mapping < len(transforms) && position+j >= transforms[mapping].CodePosition {
					transform := &transforms[mapping]
					if transform.CodeCount != transform.GlyphCount {
						return &EditError{Code: EditLayoutRequired, Err: fmt.Errorf("changing a combined glyph requires explicit layout")}
					}
					glyphs := splitGlyphIDs(transform.Glyphs)
					glyphs[position+j-transform.CodePosition] = strconv.Itoa(int(sfnt.GlyphIndex(char)))
					transform.Glyphs = strings.Join(glyphs, " ")
				}
			}
			position += len(after)
		}
	} else if len(transforms) > 0 {
		transforms = rewriteTextCGTransforms(transforms, editStart, editEnd, insertLen)
	}
	check.CGTransform = transforms
	if _, err := creationBox(check.Boundary); err != nil {
		return err
	}
	if err := validateEditorGeometry(GraphicObject{Type: "TextObject", TextObject: &check}); err != nil {
		return err
	}
	obj.TextCode, obj.CGTransform, obj.layout = codes, transforms, nil
	return nil
}

// RewriteTextWithFont 更换字体并修改定位文字，换用完整新字体时清除旧子集CGTransform并按新字体度量更新步进
// 入参: obj 文字对象, value 新内容, fontID 目标字体，空值沿用原字体
// 返回: error 字体、定位或字形错误
func (e *Editor) RewriteTextWithFont(obj *TextObject, value, fontID string) error {
	value = strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\r", "\n")
	if fontID == "" || fontID == obj.Font {
		return e.RewriteText(obj, value)
	}
	text := cloneEditorData(*obj)
	if err := validateTextGlyphs(text, 1<<16); err != nil {
		return err
	}
	if textHasCombinedCGTransform(text.CGTransform) {
		return &EditError{Code: EditLayoutRequired, Err: fmt.Errorf("changing the font of combined glyphs requires explicit layout")}
	}
	font, err := e.editorFont(fontID)
	if err != nil {
		return err
	}
	var missing []rune
	for _, char := range value {
		if char != '\n' && font.GlyphIndex(char) == 0 {
			missing = append(missing, char)
		}
	}
	if err := missingGlyphError(fontID, missing); err != nil {
		return err
	}
	hadCGTransform := len(text.CGTransform) != 0
	text.Font, text.CGTransform = fontID, nil
	if err := e.RewriteText(&text, value); err != nil {
		return err
	}
	if hadCGTransform {
		updateTextDeltasForFont(&text, font)
	}
	*obj = text
	return nil
}

// TextLayout 获取最近一次排版的原文与选项，区分软换行和显式换行
// 信息仅在当前编辑过程保留，读取OFD时返回定位后的文字和默认选项
// 返回: string 原文, TextLayout 排版选项
func (obj TextObject) TextLayout() (string, TextLayout) {
	if obj.layout != nil {
		return obj.layout.value, obj.layout.options
	}
	return obj.Text(), TextLayout{}
}

// SearchText 在当前编辑态文档（包含未保存修改与自定义字体配置）中按页序流式检索文字
// 入参: ctx 取消上下文，nil使用后台上下文, query 检索关键词, visit 命中回调，返回错误立即停止, indices 可选零基页码列表，省略则检索全部页面
// 返回: error 检索、回调或取消错误
func (e *Editor) SearchText(ctx context.Context, query string, visit func(int, TextMatch) error, indices ...int) error {
	return e.SearchTextWithOptions(ctx, query, SearchOptions{}, visit, indices...)
}

// SearchTextWithOptions 在当前编辑态文档中按检索选项流式检索文字，自动包含尚未保存的编辑改动
// 入参: ctx 取消上下文，nil使用后台上下文, query 检索关键词或正则, options 检索选项, visit 命中回调，返回错误立即停止, indices 可选零基页码列表，省略则检索全部页面
// 返回: error 检索、正则、回调或取消错误
func (e *Editor) SearchTextWithOptions(ctx context.Context, query string, options SearchOptions, visit func(int, TextMatch) error, indices ...int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if e == nil {
		return fmt.Errorf("editor is nil")
	}
	if len(indices) == 0 {
		if err := e.EnsureComplete(ctx); err != nil {
			return err
		}
	} else {
		if err := e.ensurePendingPagesContext(ctx, indices); err != nil {
			return err
		}
	}
	reader, err := e.readerContext(ctx, nil)
	if err != nil {
		return err
	}
	defer reader.Close()
	renderer := e.newRenderer(reader)
	return renderer.SearchTextWithOptions(ctx, query, options, visit, indices...)
}

// ReplaceTextMatch 替换页面上单处搜索命中，支持单对象、跨对象及富文本对象，单次撤销恢复
// 入参: page 页面索引, match 搜索命中项, query 原始搜索条件（正则捕获展开用）, replacement 替换内容, options 替换选项
// 返回: error 校验、缺字或编辑错误
func (e *Editor) ReplaceTextMatch(page int, match TextMatch, query, replacement string, options TextReplaceOptions) error {
	return e.ReplaceTextMatchContext(context.Background(), page, match, query, replacement, options)
}

// ReplaceTextMatchContext 按取消上下文替换页面上单处搜索命中，支持单对象、跨对象及富文本对象，单次撤销恢复
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面索引, match 搜索命中项, query 原始搜索条件（正则捕获展开用）, replacement 替换内容, options 替换选项
// 返回: error 校验、缺字、编辑或取消错误
func (e *Editor) ReplaceTextMatchContext(ctx context.Context, page int, match TextMatch, query, replacement string, options TextReplaceOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.ensurePendingPageContext(ctx, page); err != nil {
		return err
	}
	if !utf8.ValidString(replacement) || strings.ContainsAny(replacement, "\r\t") {
		return fmt.Errorf("invalid replacement text")
	}
	var compiled *compiledSearchQuery
	if options.Search.Regex && query != "" {
		var err error
		compiled, err = compileSearchQuery(query, options.Search)
		if err != nil {
			return err
		}
	}
	actual := expandReplaceText(compiled, match.Before, match.Text, match.After, replacement)
	return e.Transaction(func(e *Editor) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		defer e.bindPageIndex(page)()
		fontID := options.Font
		if len(options.FontData) > 0 {
			id, err := e.AddFont(FontFile{Data: options.FontData}, 0)
			if err != nil {
				return err
			}
			fontID = id
		}
		return e.replaceSingleMatch(page, match, actual, fontID, options.Reflow, options.Search.CaseSensitive, nil)
	})
}

// ReplaceText 按搜索选项批量替换指定页或全文档中的匹配正文，整批写入单次撤销事务
// 入参: pages 零基页码列表（为空时替换全部页面）, query 搜索条件, replacement 替换内容, options 替换选项
// 返回: TextReplaceResult 替换与跳过统计, error 正则、参数或致命编辑错误
func (e *Editor) ReplaceText(pages []int, query, replacement string, options TextReplaceOptions) (TextReplaceResult, error) {
	return e.ReplaceTextContext(context.Background(), pages, query, replacement, options)
}

// ReplaceTextContext 按取消上下文与搜索选项批量替换指定页或全文档中的匹配正文，整批写入单次撤销事务
// 入参: ctx 取消上下文，nil使用后台上下文, pages 零基页码列表（为空时替换全部页面）, query 搜索条件, replacement 替换内容, options 替换选项
// 返回: TextReplaceResult 替换与跳过统计, error 正则、参数、编辑或取消错误
func (e *Editor) ReplaceTextContext(ctx context.Context, pages []int, query, replacement string, options TextReplaceOptions) (TextReplaceResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return TextReplaceResult{}, err
	}
	if query == "" {
		return TextReplaceResult{}, fmt.Errorf("search query is empty")
	}
	if !utf8.ValidString(replacement) || strings.ContainsAny(replacement, "\r\t") {
		return TextReplaceResult{}, fmt.Errorf("invalid replacement text")
	}
	compiled, err := compileSearchQuery(query, options.Search)
	if err != nil {
		return TextReplaceResult{}, err
	}
	indices, err := exportPageIndices(e.PageCount(), pages)
	if err != nil {
		return TextReplaceResult{}, err
	}
	if err := e.ensurePendingPagesContext(ctx, indices); err != nil {
		return TextReplaceResult{}, err
	}
	var result TextReplaceResult
	var firstMissing *MissingGlyphError
	err = e.Transaction(func(e *Editor) error {
		fontID := options.Font
		fontAdded := false
		ensureFont := func() (string, error) {
			if !fontAdded && len(options.FontData) > 0 {
				id, addErr := e.AddFont(FontFile{Data: options.FontData}, 0)
				if addErr != nil {
					return "", addErr
				}
				fontID = id
				fontAdded = true
			}
			return fontID, nil
		}
		reader, err := e.Reader(ctx)
		if err != nil {
			return err
		}
		defer reader.Close()
		renderer := e.newRenderer(reader)
		tplGroups := make(map[templateTextKey]*templateTextEditGroup)
		tplOrder := make([]templateTextKey, 0)
		tplCache := make(map[string]*cachedTemplateMembers)
		replacedPageSet := make(map[int]bool)
		for _, page := range indices {
			if err := ctx.Err(); err != nil {
				return err
			}
			text, err := renderer.PageTextByIndexContext(ctx, page)
			if err != nil {
				return err
			}
			var matches []TextMatch
			if err := text.searchCompiled(ctx, compiled, func(m TextMatch) error {
				matches = append(matches, m)
				return nil
			}); err != nil {
				return err
			}
			if len(matches) == 0 {
				continue
			}
			pageBox, err := e.pageAreaBox(page)
			if err != nil {
				return err
			}
			richEdits := make(map[string][]richRangeEdit)
			richOrder := make([]string, 0)
			type tableCellKey struct {
				row int
				col int
			}
			tableEdits := make(map[string]map[tableCellKey][]richRangeEdit)
			tableOrder := make([]string, 0)
			tableCache := newPageTableMatchCache()
			var plainMatches []TextMatch
			for _, m := range matches {
				if compID, start, end, ok := e.locateRichTextMatch(page, pageBox, m, options.Search.CaseSensitive); ok {
					if _, seen := richEdits[compID]; !seen {
						richOrder = append(richOrder, compID)
					}
					richEdits[compID] = append(richEdits[compID], richRangeEdit{
						start:       start,
						end:         end,
						replacement: expandReplaceText(compiled, m.Before, m.Text, m.After, replacement),
					})
					continue
				}
				if tblID, row, col, start, end, ok := e.locateTableCellMatchCached(page, pageBox, m, options.Search.CaseSensitive, tableCache); ok {
					byCell, seen := tableEdits[tblID]
					if !seen {
						byCell = make(map[tableCellKey][]richRangeEdit)
						tableEdits[tblID] = byCell
						tableOrder = append(tableOrder, tblID)
					}
					key := tableCellKey{row: row, col: col}
					byCell[key] = append(byCell[key], richRangeEdit{
						start:       start,
						end:         end,
						replacement: expandReplaceText(compiled, m.Before, m.Text, m.After, replacement),
					})
					continue
				}
				if !e.isTopLevelTextMatch(page, pageBox, m, options.Search.CaseSensitive) {
					if hit, ok := e.locateTemplateTextMatch(page, pageBox, m, options.Search.CaseSensitive, tplCache); ok {
						pathKey := templateChildrenPathKey(hit.parentChildren)
						key := templateTextKey{templateKey: hit.templateKey, pathKey: pathKey, index: hit.index}
						group, exists := tplGroups[key]
						if !exists {
							group = &templateTextEditGroup{
								templateID:     hit.templateID,
								templateKey:    hit.templateKey,
								parentChildren: slices.Clone(hit.parentChildren),
								index:          hit.index,
								rich:           hit.rich,
								firstPage:      page,
								seenRanges:     make(map[[2]int]bool),
								pages:          make(map[int]bool),
							}
							tplGroups[key] = group
							tplOrder = append(tplOrder, key)
						}
						group.pages[page] = true
						span := [2]int{hit.start, hit.end}
						if !group.seenRanges[span] {
							group.seenRanges[span] = true
							group.edits = append(group.edits, richRangeEdit{
								start:       hit.start,
								end:         hit.end,
								replacement: expandReplaceText(compiled, m.Before, m.Text, m.After, replacement),
							})
						}
						continue
					}
				}
				plainMatches = append(plainMatches, m)
			}
			pageReplaced := 0
			for _, compID := range richOrder {
				edits := richEdits[compID]
				slices.SortFunc(edits, func(a, b richRangeEdit) int {
					if a.start > b.start {
						return -1
					}
					if a.start < b.start {
						return 1
					}
					return 0
				})
				rich, richErr := e.RichText(page, compID)
				if richErr != nil {
					result.Skipped += len(edits)
					continue
				}
				fid, fErr := ensureFont()
				if fErr != nil {
					return fErr
				}
				updated := rich
				applied := 0
				lastStart := math.MaxInt
				for _, ed := range edits {
					if ed.end > lastStart {
						result.Skipped++
						continue
					}
					updated = replaceRichTextRange(updated, ed.start, ed.end, ed.replacement, fid)
					lastStart = ed.start
					applied++
				}
				if applied == 0 {
					continue
				}
				var saveErr error
				if strings.ReplaceAll(updated.Text(), "\n", "") == "" {
					saveErr = e.DeleteObject(page, compID)
				} else if options.Reflow {
					saveErr = e.UpdateRichTextFlow(page, compID, updated)
				} else {
					saveErr = e.UpdateRichText(page, compID, updated)
				}
				if saveErr != nil {
					saveErr = e.enrichMissingGlyphError(saveErr, "")
					var missing *MissingGlyphError
					if errors.As(saveErr, &missing) && firstMissing == nil {
						firstMissing = missing
					}
					result.Skipped += applied
					continue
				}
				result.Replaced += applied
				pageReplaced += applied
			}
			for _, tblID := range tableOrder {
				byCell := tableEdits[tblID]
				totalEdits := 0
				for _, edits := range byCell {
					totalEdits += len(edits)
				}
				fid, fErr := ensureFont()
				if fErr != nil {
					return fErr
				}
				applied := 0
				skipped := 0
				mutErr := e.MutateTable(page, tblID, func(tbl *Table) error {
					for key, edits := range byCell {
						if key.row < 0 || key.row >= len(tbl.Cells) || key.col < 0 || key.col >= len(tbl.Cells[key.row]) || tbl.Cells[key.row][key.col].Covered {
							skipped += len(edits)
							continue
						}
						slices.SortFunc(edits, func(a, b richRangeEdit) int {
							if a.start > b.start {
								return -1
							}
							if a.start < b.start {
								return 1
							}
							return 0
						})
						cellRT := tbl.Cells[key.row][key.col].Content
						lastStart := math.MaxInt
						cellApplied := 0
						for _, ed := range edits {
							if ed.end > lastStart {
								skipped++
								continue
							}
							cellRT = replaceRichTextRange(cellRT, ed.start, ed.end, ed.replacement, fid)
							lastStart = ed.start
							cellApplied++
						}
						if cellApplied > 0 {
							tbl.Cells[key.row][key.col].Content = cellRT
							applied += cellApplied
						}
					}
					return nil
				})
				if mutErr != nil {
					mutErr = e.enrichMissingGlyphError(mutErr, "")
					var missing *MissingGlyphError
					if errors.As(mutErr, &missing) && firstMissing == nil {
						firstMissing = missing
					}
					result.Skipped += totalEdits
					continue
				}
				result.Skipped += skipped
				result.Replaced += applied
				pageReplaced += applied
			}
			promoted := make(map[string]string)
			for i := len(plainMatches) - 1; i >= 0; i-- {
				m := plainMatches[i]
				fid, fErr := ensureFont()
				if fErr != nil {
					return fErr
				}
				actual := expandReplaceText(compiled, m.Before, m.Text, m.After, replacement)
				if repErr := e.replaceSingleMatch(page, m, actual, fid, options.Reflow, options.Search.CaseSensitive, promoted); repErr != nil {
					var missing *MissingGlyphError
					if errors.As(repErr, &missing) && firstMissing == nil {
						firstMissing = missing
					}
					result.Skipped++
					continue
				}
				result.Replaced++
				pageReplaced++
			}
			if pageReplaced > 0 {
				replacedPageSet[page] = true
			}
		}
		if len(tplOrder) > 0 {
			type pendingTemplateDelete struct {
				templateID     string
				parentChildren []int
				firstPage      int
				indexes        []int
				applied        int
				pages          map[int]bool
			}
			deleteMap := make(map[string]*pendingTemplateDelete)
			deleteOrder := make([]string, 0)
			for _, key := range tplOrder {
				group := tplGroups[key]
				slices.SortFunc(group.edits, func(a, b richRangeEdit) int {
					if a.start > b.start {
						return -1
					}
					if a.start < b.start {
						return 1
					}
					return 0
				})
				fid, fErr := ensureFont()
				if fErr != nil {
					return fErr
				}
				tplPath := ObjectPath{Template: group.templateID, Children: group.parentChildren}
				members, memErr := e.CompositeObjectsAt(group.firstPage, tplPath, []int{group.index})
				if memErr != nil || len(members) == 0 {
					result.Skipped += len(group.edits)
					continue
				}
				member := members[0]
				delKey := group.templateKey + "|" + key.pathKey
				if group.rich {
					rich, _, _, richErr := e.CompositeRichText(group.firstPage, member)
					if richErr != nil {
						result.Skipped += len(group.edits)
						continue
					}
					updated := rich
					applied := 0
					lastStart := math.MaxInt
					for _, ed := range group.edits {
						if ed.end > lastStart {
							result.Skipped++
							continue
						}
						updated = replaceRichTextRange(updated, ed.start, ed.end, ed.replacement, fid)
						lastStart = ed.start
						applied++
					}
					if applied == 0 {
						continue
					}
					if strings.ReplaceAll(updated.Text(), "\n", "") == "" {
						del, exists := deleteMap[delKey]
						if !exists {
							del = &pendingTemplateDelete{templateID: group.templateID, parentChildren: slices.Clone(group.parentChildren), firstPage: group.firstPage, pages: make(map[int]bool)}
							deleteMap[delKey] = del
							deleteOrder = append(deleteOrder, delKey)
						}
						del.indexes = append(del.indexes, group.index)
						del.applied += applied
						for p := range group.pages {
							del.pages[p] = true
						}
						continue
					}
					saveErr := e.UpdateCompositeRichText(group.firstPage, tplPath, group.index, updated, 0, 0)
					if saveErr != nil {
						saveErr = e.enrichMissingGlyphError(saveErr, "")
						var missing *MissingGlyphError
						if errors.As(saveErr, &missing) && firstMissing == nil {
							firstMissing = missing
						}
						result.Skipped += applied
						continue
					}
					result.Replaced += applied
					for p := range group.pages {
						replacedPageSet[p] = true
					}
					continue
				}
				if member.Object.Type != "TextObject" || member.Object.TextObject == nil {
					result.Skipped += len(group.edits)
					continue
				}
				runes := []rune(member.Object.TextObject.Text())
				applied := 0
				lastStart := math.MaxInt
				for _, ed := range group.edits {
					if ed.start < 0 || ed.end < ed.start || ed.end > len(runes) || ed.end > lastStart {
						result.Skipped++
						continue
					}
					repRunes := []rune(ed.replacement)
					next := make([]rune, 0, len(runes)-(ed.end-ed.start)+len(repRunes))
					next = append(next, runes[:ed.start]...)
					next = append(next, repRunes...)
					next = append(next, runes[ed.end:]...)
					runes = next
					lastStart = ed.start
					applied++
				}
				if applied == 0 {
					continue
				}
				nextText := string(runes)
				if strings.ReplaceAll(nextText, "\n", "") == "" {
					del, exists := deleteMap[delKey]
					if !exists {
						del = &pendingTemplateDelete{templateID: group.templateID, parentChildren: slices.Clone(group.parentChildren), firstPage: group.firstPage, pages: make(map[int]bool)}
						deleteMap[delKey] = del
						deleteOrder = append(deleteOrder, delKey)
					}
					del.indexes = append(del.indexes, group.index)
					del.applied += applied
					for p := range group.pages {
						del.pages[p] = true
					}
					continue
				}
				saveErr := e.updateTemplateTextValue(group.firstPage, tplPath, group.index, nextText, fid, options.Reflow)
				if saveErr != nil {
					var missing *MissingGlyphError
					if errors.As(saveErr, &missing) && firstMissing == nil {
						firstMissing = missing
					}
					result.Skipped += applied
					continue
				}
				result.Replaced += applied
				for p := range group.pages {
					replacedPageSet[p] = true
				}
			}
			slices.SortStableFunc(deleteOrder, func(a, b string) int {
				return cmp.Compare(len(deleteMap[b].parentChildren), len(deleteMap[a].parentChildren))
			})
			for _, delKey := range deleteOrder {
				del := deleteMap[delKey]
				if err := e.DeleteCompositeObjects(del.firstPage, ObjectPath{Template: del.templateID, Children: del.parentChildren}, del.indexes); err != nil {
					result.Skipped += del.applied
					continue
				}
				result.Replaced += del.applied
				for p := range del.pages {
					replacedPageSet[p] = true
				}
			}
		}
		if len(replacedPageSet) > 0 {
			result.Pages = make([]int, 0, len(replacedPageSet))
			for p := range replacedPageSet {
				result.Pages = append(result.Pages, p)
			}
			slices.Sort(result.Pages)
		}
		if result.Replaced == 0 {
			if firstMissing != nil {
				return firstMissing
			}
			return errNoTextReplaced
		}
		return nil
	})
	if errors.Is(err, errNoTextReplaced) {
		return result, nil
	}
	if err != nil {
		if result.Replaced == 0 && firstMissing != nil && errors.Is(err, firstMissing) {
			return result, firstMissing
		}
		return TextReplaceResult{}, err
	}
	return result, nil
}

// textDigest 计算与字体编号无关的文字定位摘要
// 返回: string 摘要
func (obj TextObject) textDigest() string {
	codes := append([]TextCode(nil), obj.TextCode...)
	for i := range codes {
		codes[i].Value = string(textCodeRunes(codes[i].Value))
	}
	data, _ := json.Marshal(codes)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// textMetadata 编码普通文字的排版语义，与标准定位一起保存
// 返回: string 元数据, error 编码错误
func (obj TextObject) textMetadata() (string, error) {
	if obj.layout == nil {
		return "", nil
	}
	data, err := json.Marshal(textMetadata{Text: obj.layout.value, Layout: obj.layout.options, AutoWidth: obj.layout.autoWidth, Digest: obj.textDigest()})
	return string(data), err
}

// enrichMissingGlyphError 为缺字错误补充字体名称与可选出错位置信息
// 入参: err 原始错误, location 可选出错位置描述
// 返回: error 补充后的错误
func (e *Editor) enrichMissingGlyphError(err error, location string) error {
	var missing *MissingGlyphError
	if !errors.As(err, &missing) || missing == nil {
		return err
	}
	if missing.FontName == "" && missing.FontID != "" {
		missing.FontName = e.fontDisplayName(missing.FontID)
	}
	if missing.Location == "" && location != "" {
		missing.Location = location
	}
	return err
}

// fontDisplayName 根据字体资源标识解析可读字体名
// 入参: id 字体资源标识
// 返回: string 字体名称（未找到时为空）
func (e *Editor) fontDisplayName(id string) string {
	key := editorResourceID(id)
	if key == "" {
		return ""
	}
	for _, res := range e.resources {
		if res.font != nil && editorResourceID(res.font.ID) == key {
			if name := strings.TrimSpace(res.font.FontName); name != "" {
				return name
			}
			return strings.TrimSpace(res.font.FamilyName)
		}
	}
	if e.source != nil && e.source.reader != nil {
		if fonts, err := e.source.reader.DocumentFonts(); err == nil {
			for _, f := range fonts {
				if editorResourceID(f.ID) == key {
					if name := strings.TrimSpace(f.FontName); name != "" {
						return name
					}
					return strings.TrimSpace(f.FamilyName)
				}
			}
		}
	}
	return ""
}

// styleTextObjects 生成文字样式副本，不提交文档或历史
// 入参: objects 原文字对象, style 样式增量
// 返回: []GraphicObject 更新对象, error 错误信息
func (e *Editor) styleTextObjects(objects []GraphicObject, style TextStyle) ([]GraphicObject, error) {
	updates := make([]GraphicObject, len(objects))
	for i, object := range objects {
		id := editorObjectID(object)
		if object.Type != "TextObject" {
			return nil, fmt.Errorf("object %q is not text", id)
		}
		updates[i] = cloneEditorData(object)
		text := updates[i].TextObject
		before := cloneEditorData(*text)
		value, layout := text.TextLayout()
		known := e.objectOrigin(id) == nil || text.layout != nil
		if style.Reflow {
			if text.ReadDirection != 0 || text.CharDirection != 0 {
				return nil, &EditError{Code: EditLayoutRequired, Err: fmt.Errorf("paragraph layout requires horizontal text")}
			}
			known = true
			layout.AutoBidi = true
		}
		fontChanged := style.Font != "" && style.Font != text.Font
		sizeChanged := style.Size != 0 && style.Size != text.Size
		if sizeChanged && !known {
			return nil, &EditError{Code: EditUnsupportedObject, Err: fmt.Errorf("object %q requires explicit paragraph layout before changing size", id)}
		}
		if fontChanged {
			if known {
				text.Font = style.Font
			} else if err := e.replaceTextFont(text, style.Font); err != nil {
				return nil, err
			}
		}
		if sizeChanged {
			text.Size = style.Size
		}
		if known && (fontChanged || sizeChanged || style.Reflow) {
			if err := e.layoutTextPreservingOrigin(text, value, layout, before); err != nil {
				return nil, err
			}
		}
		if style.Color != "" {
			if err := creationColor(&FillColor{Value: style.Color}); err != nil {
				return nil, err
			}
			var r, g, b float64
			fmt.Sscan(style.Color, &r, &g, &b)
			value, err := e.RGBColor(color.NRGBA{R: uint8(math.Round(r)), G: uint8(math.Round(g)), B: uint8(math.Round(b)), A: 255})
			if err != nil {
				return nil, err
			}
			if text.FillColor != nil {
				value.Alpha = text.FillColor.Alpha
			}
			text.FillColor = value
		}
	}
	return updates, nil
}

// replaceTextFont 更换字体并重建字形索引，保留原文字定位
// 入参: text 文字对象, id 目标字体标识
// 返回: error 错误信息
func (e *Editor) replaceTextFont(text *TextObject, id string) error {
	if text.Font == id {
		return nil
	}
	if len(text.CGTransform) == 0 {
		text.Font = id
		return nil
	}
	if err := validateTextGlyphs(*text, 1<<16); err != nil {
		return err
	}
	font, err := e.editorFont(id)
	if err != nil {
		return err
	}
	var chars []rune
	for _, code := range text.TextCode {
		chars = append(chars, textCodeRunes(code.Value)...)
	}
	transforms := append([]CGTransform(nil), text.CGTransform...)
	var missing []rune
	for i := range transforms {
		transform := &transforms[i]
		if transform.CodeCount != transform.GlyphCount {
			return &EditError{Code: EditLayoutRequired, Err: fmt.Errorf("changing the font of combined glyphs requires explicit layout")}
		}
		glyphs := make([]string, transform.CodeCount)
		for j := range glyphs {
			char := chars[transform.CodePosition+j]
			glyph := font.GlyphIndex(char)
			if glyph == 0 {
				missing = append(missing, char)
			}
			glyphs[j] = strconv.Itoa(int(glyph))
		}
		transform.Glyphs = strings.Join(glyphs, " ")
	}
	if err := missingGlyphError(id, missing); err != nil {
		return err
	}
	text.Font, text.CGTransform = id, transforms
	return nil
}

// replaceSingleMatch 在当前事务内应用单处搜索命中替换，自动路由至单对象、选区重排或富文本对象
// 入参: page 页面索引, match 命中描述, replacement 实际替换文本, fontID 替换字体标识, reflow 是否允许重排, caseSensitive 是否区分大小写, promoted 同页已升格旧ID到新富文本ID映射
// 返回: error 替换错误
func (e *Editor) replaceSingleMatch(page int, match TextMatch, replacement, fontID string, reflow, caseSensitive bool, promoted map[string]string) error {
	pageBox, err := e.pageAreaBox(page)
	if err != nil {
		return err
	}
	parts := match.Parts
	if len(parts) == 0 {
		parts = []TextMatchPart{{ID: match.ID, Run: match.Run, Start: match.Start, End: match.End}}
	}
	matchTextEq := func(a, b string) bool {
		if caseSensitive {
			return a == b
		}
		return strings.EqualFold(a, b)
	}
	if len(promoted) > 0 {
		for _, part := range parts {
			if targetComp := promoted[editorResourceID(part.ID)]; targetComp != "" {
				if start, end, ok := e.locateRichTextRange(page, targetComp, match, -1, caseSensitive); ok {
					return e.applyRichTextMatch(page, targetComp, start, end, replacement, fontID)
				}
			}
		}
	}
	if len(parts) == 1 {
		part := parts[0]
		obj, objErr := e.Object(page, part.ID)
		if objErr == nil && obj.Type == "TextObject" {
			objBox, ok := objectBoundaryBox(obj)
			runes := []rune(obj.TextObject.Text())
			if part.Start >= 0 && part.End >= part.Start && part.End <= len(runes) && (!ok || matchBoxesOverlapObject(match.Boxes, pageBox, objBox)) && matchTextEq(string(runes[part.Start:part.End]), match.Text) {
				return e.replaceTopLevelText(page, part.ID, *obj.TextObject, part.Start, part.End, replacement, fontID, reflow)
			}
		}
		if compID, start, end, ok := e.locateRichTextMatch(page, pageBox, match, caseSensitive); ok {
			return e.applyRichTextMatch(page, compID, start, end, replacement, fontID)
		}
		if tblID, row, col, start, end, ok := e.locateTableCellMatch(page, pageBox, match, caseSensitive); ok {
			return e.applyTableCellMatch(page, tblID, row, col, start, end, replacement, fontID)
		}
		if hit, ok := e.locateTemplateTextMatch(page, pageBox, match, caseSensitive, nil); ok {
			return e.applyTemplateTextMatch(page, hit, replacement, fontID, reflow)
		}
		if objErr != nil {
			return objErr
		}
		return fmt.Errorf("matched object %q is not editable text", part.ID)
	}
	ids := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	allTopText := true
	for _, part := range parts {
		if seen[part.ID] {
			continue
		}
		seen[part.ID] = true
		obj, objErr := e.Object(page, part.ID)
		if objErr != nil || obj.Type != "TextObject" {
			allTopText = false
			break
		}
		if objBox, ok := objectBoundaryBox(obj); ok && !matchBoxesOverlapObject(match.Boxes, pageBox, objBox) {
			allTopText = false
			break
		}
		ids = append(ids, part.ID)
	}
	if !allTopText {
		if compID, start, end, ok := e.locateRichTextMatch(page, pageBox, match, caseSensitive); ok {
			return e.applyRichTextMatch(page, compID, start, end, replacement, fontID)
		}
		if tblID, row, col, start, end, ok := e.locateTableCellMatch(page, pageBox, match, caseSensitive); ok {
			return e.applyTableCellMatch(page, tblID, row, col, start, end, replacement, fontID)
		}
		if hit, ok := e.locateTemplateTextMatch(page, pageBox, match, caseSensitive, nil); ok {
			return e.applyTemplateTextMatch(page, hit, replacement, fontID, reflow)
		}
		return fmt.Errorf("matched objects are not directly editable text")
	}
	analysis, err := e.AnalyzeTextSelection(page, TextSelection{IDs: ids})
	if err != nil {
		return err
	}
	selStart, selEnd, ok := locateSelectionMatchRange(analysis, parts, match.Text)
	if !ok {
		return fmt.Errorf("failed to locate text selection match range")
	}
	repLen := utf8.RuneCountInString(replacement)
	if repLen == 0 || repLen == selEnd-selStart {
		edit := TextSelectionEdit{Start: selStart, End: selEnd, Text: replacement, Font: fontID}
		if err := e.UpdateTextSelection(page, analysis.Selection, edit); err == nil {
			return nil
		}
	}
	if !analysis.Reflow {
		return &EditError{Code: EditLayoutRequired, Err: fmt.Errorf("matched selection requires reflow")}
	}
	rich := replaceRichTextRange(analysis.RichText, selStart, selEnd, replacement, fontID)
	if strings.ReplaceAll(rich.Text(), "\n", "") == "" {
		return e.DeleteObjects(page, ids)
	}
	var beforeComps map[string]bool
	if promoted != nil {
		beforeComps = e.pageCompositeIDSet(page)
	}
	if err := e.UpdateTextSelection(page, analysis.Selection, TextSelectionEdit{Reflow: &rich, Width: analysis.Bounds.W}); err != nil {
		return err
	}
	if promoted != nil {
		if newComp := e.findNewPageCompositeID(page, beforeComps); newComp != "" {
			for _, oldID := range ids {
				promoted[editorResourceID(oldID)] = newComp
			}
		}
	}
	return nil
}

// replaceTopLevelText 替换页面顶层单个TextObject中的字符区间，优先原位保真并在需要时自动重排
// 入参: page 页面索引, id 对象标识, text 当前文字对象, start 起始字符索引, end 结束字符索引, replacement 替换文本, fontID 字体标识, reflow 是否强制重排
// 返回: error 编辑错误
func (e *Editor) replaceTopLevelText(page int, id string, text TextObject, start, end int, replacement, fontID string, reflow bool) error {
	runes := []rune(text.Text())
	if start < 0 || end < start || end > len(runes) {
		return fmt.Errorf("match range [%d:%d] out of bounds", start, end)
	}
	next := string(runes[:start]) + replacement + string(runes[end:])
	if strings.ReplaceAll(next, "\n", "") == "" {
		return e.DeleteObject(page, id)
	}
	style := TextStyle{Font: fontID, Reflow: reflow}
	err := e.UpdateTextContent(page, id, next, style)
	if err == nil {
		return nil
	}
	var editErr *EditError
	if !reflow && errors.As(err, &editErr) && editErr.Code == EditLayoutRequired {
		style.Reflow = true
		return e.UpdateTextContent(page, id, next, style)
	}
	return err
}

// applyRichTextMatch 对已定位的富文本对象执行码点区间替换，完整保留缺字等编辑错误
// 入参: page 页面索引, compID 复合对象标识, start 起始码点, end 结束码点, replacement 替换内容, fontID 可选覆盖字体
// 返回: error 编辑错误
func (e *Editor) applyRichTextMatch(page int, compID string, start, end int, replacement, fontID string) error {
	rich, err := e.RichText(page, compID)
	if err != nil {
		return err
	}
	updated := replaceRichTextRange(rich, start, end, replacement, fontID)
	if strings.ReplaceAll(updated.Text(), "\n", "") == "" {
		return e.DeleteObject(page, compID)
	}
	return e.UpdateRichText(page, compID, updated)
}

// applyTableCellMatch 对已定位的结构化表格单元格执行码点区间替换并自动重算表格布局
// 入参: page 页面索引, tableID 表格对象标识, row/col 单元格行列索引, start/end 码点区间, replacement 替换文本, fontID 可选字体标识
// 返回: error 编辑错误
func (e *Editor) applyTableCellMatch(page int, tableID string, row, col, start, end int, replacement, fontID string) error {
	err := e.MutateTable(page, tableID, func(tbl *Table) error {
		if row < 0 || row >= len(tbl.Cells) || col < 0 || col >= len(tbl.Cells[row]) || tbl.Cells[row][col].Covered {
			return fmt.Errorf("table cell (%d,%d) is not editable", row, col)
		}
		tbl.Cells[row][col].Content = replaceRichTextRange(tbl.Cells[row][col].Content, start, end, replacement, fontID)
		return nil
	})
	return e.enrichMissingGlyphError(err, "")
}

// locateTableCellMatch 校验搜索命中归属的结构化表格主单元格并定位其精确码点区间
// 入参: page 页面索引, pageBox 页面物理边界, match 搜索命中项, caseSensitive 是否区分大小写
// 返回: string 表格对象标识, int 行索引, int 列索引, int 起始码点, int 结束码点, bool 是否精确定位
func (e *Editor) locateTableCellMatch(page int, pageBox Box, match TextMatch, caseSensitive bool) (string, int, int, int, int, bool) {
	return e.locateTableCellMatchCached(page, pageBox, match, caseSensitive, nil)
}

// locateTableCellMatchCached 复用单页表格索引缓存定位搜索命中归属的主单元格与码点区间
// 入参: page 页面索引, pageBox 页面物理边界, match 搜索命中项, caseSensitive 是否区分大小写, cache 可选单页缓存
// 返回: string 表格对象标识, int 行索引, int 列索引, int 起始码点, int 结束码点, bool 是否精确定位
func (e *Editor) locateTableCellMatchCached(page int, pageBox Box, match TextMatch, caseSensitive bool, cache *pageTableMatchCache) (string, int, int, int, int, bool) {
	parts := match.Parts
	if len(parts) == 0 {
		parts = []TextMatchPart{{ID: match.ID, Run: match.Run, Start: match.Start, End: match.End}}
	}
	if cache == nil {
		cache = newPageTableMatchCache()
	}
	if !cache.loaded {
		cache.loaded = true
		content, err := e.page(page)
		if err != nil {
			return "", 0, 0, 0, 0, false
		}
		type cellSpanRange struct {
			masterIdx int
			minAnchor int
		}
		for _, layer := range content.Content.Layer {
			for _, object := range layer.Objects {
				if object.Type != "CompositeObject" {
					continue
				}
				id := object.CompositeObject.ID
				compBox, hasBox := objectBoundaryBox(object)
				_, entry, tbl, err := e.loadTableObject(page, id)
				if err != nil {
					continue
				}
				members, err := e.CompositeObjects(page, ObjectPath{ID: id})
				if err != nil || len(members) == 0 {
					continue
				}
				masters := tableMasterCoords(tbl)
				if len(masters) == 0 || len(masters) != len(entry.metadata.Anchors) {
					continue
				}
				ranges := make([]cellSpanRange, 0, len(masters))
				for mi, anchors := range entry.metadata.Anchors {
					minA := -1
					for _, a := range anchors {
						if a >= 0 && (minA < 0 || a < minA) {
							minA = a
						}
					}
					if minA >= 0 {
						ranges = append(ranges, cellSpanRange{masterIdx: mi, minAnchor: minA})
					}
				}
				slices.SortFunc(ranges, func(a, b cellSpanRange) int {
					if a.minAnchor < b.minAnchor {
						return -1
					}
					if a.minAnchor > b.minAnchor {
						return 1
					}
					return 0
				})
				memberCell := make(map[string]pageTableTextHit, len(members))
				for ri, rg := range ranges {
					endIdx := len(members)
					if ri+1 < len(ranges) {
						endIdx = ranges[ri+1].minAnchor
					}
					cum := 0
					for idx := rg.minAnchor; idx < endIdx && idx < len(members); idx++ {
						m := members[idx]
						if m.Object.Type == "TextObject" && m.Object.TextObject != nil {
							mid := m.Object.TextObject.ID
							if _, exists := memberCell[mid]; !exists {
								memberCell[mid] = pageTableTextHit{masterIdx: rg.masterIdx, offset: cum}
							}
							cum += utf8.RuneCountInString(m.Object.TextObject.Text())
						}
					}
				}
				cache.tables = append(cache.tables, cachedPageTable{
					id:         id,
					hasBox:     hasBox,
					box:        compBox,
					tbl:        tbl,
					masters:    masters,
					memberCell: memberCell,
				})
			}
		}
	}
	for i := range cache.tables {
		ct := &cache.tables[i]
		if ct.hasBox && !matchBoxesOverlapObject(match.Boxes, pageBox, ct.box) {
			continue
		}
		firstHit, ok0 := ct.memberCell[parts[0].ID]
		if !ok0 {
			continue
		}
		sameCell := true
		for _, part := range parts[1:] {
			h, exists := ct.memberCell[part.ID]
			if !exists || h.masterIdx != firstHit.masterIdx {
				sameCell = false
				break
			}
		}
		if !sameCell {
			continue
		}
		coord := ct.masters[firstHit.masterIdx]
		cellRT := ct.tbl.Cells[coord.row][coord.col].Content
		targetApprox := firstHit.offset + parts[0].Start
		if s, endPos, matched := matchRichTextRange(cellRT, match, targetApprox, caseSensitive); matched {
			return ct.id, coord.row, coord.col, s, endPos, true
		}
	}
	return "", 0, 0, 0, 0, false
}

// locateRichTextMatch 严格校验搜索命中归属的顶层富文本对象并定位其精确码点区间
// 入参: page 页面索引, pageBox 页面物理边界, match 搜索命中项, caseSensitive 是否区分大小写
// 返回: string 归属复合对象标识, int 起始码点, int 结束码点, bool 是否精确定位
func (e *Editor) locateRichTextMatch(page int, pageBox Box, match TextMatch, caseSensitive bool) (string, int, int, bool) {
	content, err := e.page(page)
	if err != nil {
		return "", 0, 0, false
	}
	parts := match.Parts
	if len(parts) == 0 {
		parts = []TextMatchPart{{ID: match.ID, Run: match.Run, Start: match.Start, End: match.End}}
	}
	for _, layer := range content.Content.Layer {
		for _, object := range layer.Objects {
			if object.Type != "CompositeObject" {
				continue
			}
			id := object.CompositeObject.ID
			compBox, ok := objectBoundaryBox(object)
			if ok && !matchBoxesOverlapObject(match.Boxes, pageBox, compBox) {
				continue
			}
			rich, err := e.RichText(page, id)
			if err != nil {
				continue
			}
			members, err := e.CompositeObjects(page, ObjectPath{ID: id})
			if err != nil || len(members) == 0 {
				continue
			}
			memberOffset := make(map[string]int, len(members))
			cum := 0
			for _, m := range members {
				if m.Object.Type == "TextObject" {
					mid := m.Object.TextObject.ID
					if _, exists := memberOffset[mid]; !exists {
						memberOffset[mid] = cum
					}
					cum += utf8.RuneCountInString(m.Object.TextObject.Text())
				}
			}
			belongs := true
			for _, part := range parts {
				if _, exists := memberOffset[part.ID]; !exists {
					belongs = false
					break
				}
			}
			if !belongs {
				continue
			}
			targetApprox := memberOffset[parts[0].ID] + parts[0].Start
			if s, endPos, matched := matchRichTextRange(rich, match, targetApprox, caseSensitive); matched {
				return id, s, endPos, true
			}
		}
	}
	return "", 0, 0, false
}

// locateRichTextRange 在指定富文本复合对象内按大小写策略与上下文匹配精准码点区间
// 入参: page 页面索引, compID 复合对象标识, match 搜索命中项, targetApprox 近似起始码点（负数表示不按偏移优先）, caseSensitive 是否区分大小写
// 返回: int 起始码点, int 结束码点, bool 是否精确定位
func (e *Editor) locateRichTextRange(page int, compID string, match TextMatch, targetApprox int, caseSensitive bool) (int, int, bool) {
	rich, err := e.RichText(page, compID)
	if err != nil {
		return 0, 0, false
	}
	return matchRichTextRange(rich, match, targetApprox, caseSensitive)
}

// isTopLevelTextMatch 判断搜索命中是否归属当前页正文顶层文字对象
// 入参: page 页面索引, pageBox 页面物理边界, match 搜索命中项, caseSensitive 是否区分大小写
// 返回: bool 是否属于正文顶层文字对象
func (e *Editor) isTopLevelTextMatch(page int, pageBox Box, match TextMatch, caseSensitive bool) bool {
	parts := match.Parts
	if len(parts) == 0 {
		parts = []TextMatchPart{{ID: match.ID, Run: match.Run, Start: match.Start, End: match.End}}
	}
	if len(parts) == 1 {
		part := parts[0]
		obj, err := e.Object(page, part.ID)
		if err != nil || obj.Type != "TextObject" || obj.TextObject == nil {
			return false
		}
		objBox, ok := objectBoundaryBox(obj)
		if ok && !matchBoxesOverlapObject(match.Boxes, pageBox, objBox) {
			return false
		}
		runes := []rune(obj.TextObject.Text())
		if part.Start < 0 || part.End < part.Start || part.End > len(runes) {
			return false
		}
		slice := string(runes[part.Start:part.End])
		if caseSensitive {
			return slice == match.Text
		}
		return strings.EqualFold(slice, match.Text)
	}
	for _, part := range parts {
		obj, err := e.Object(page, part.ID)
		if err != nil || obj.Type != "TextObject" || obj.TextObject == nil {
			return false
		}
		if objBox, ok := objectBoundaryBox(obj); ok && !matchBoxesOverlapObject(match.Boxes, pageBox, objBox) {
			return false
		}
	}
	return true
}

// locateTemplateTextMatch 在页面绑定的模板页（含嵌套子模板与嵌套复合对象）中精确定位搜索命中对应的普通文字或富文本成员
// 入参: page 页面索引, pageBox 页面物理边界, match 搜索命中项, caseSensitive 是否区分大小写, cache 可选跨页模板成员缓存
// 返回: templateTextHit 模板命中位置, bool 是否定位成功
func (e *Editor) locateTemplateTextMatch(page int, pageBox Box, match TextMatch, caseSensitive bool, cache map[string]*cachedTemplateMembers) (templateTextHit, bool) {
	templates, err := e.PageTemplates(page)
	if err != nil || len(templates) == 0 {
		return templateTextHit{}, false
	}
	parts := match.Parts
	if len(parts) == 0 {
		parts = []TextMatchPart{{ID: match.ID, Run: match.Run, Start: match.Start, End: match.End}}
	}
	seenTpl := make(map[string]bool, len(templates))
	for _, ref := range templates {
		tplID := ref.TemplateID
		if tplID == "" {
			continue
		}
		tplKey := templateStateKey(tplID)
		if seenTpl[tplKey] {
			continue
		}
		seenTpl[tplKey] = true
		var entry *cachedTemplateMembers
		if cache != nil {
			entry = cache[tplKey]
		}
		if entry == nil {
			members, memErr := e.CompositeObjects(page, ObjectPath{Template: tplID})
			if memErr != nil {
				continue
			}
			entry = &cachedTemplateMembers{members: members}
			if cache != nil {
				cache[tplKey] = entry
			}
		}
		if hit, ok := e.locateTemplateTextMatchInEntry(page, pageBox, tplID, tplKey, nil, entry, match, parts, caseSensitive); ok {
			return hit, true
		}
	}
	return templateTextHit{}, false
}

// locateTemplateTextMatchInEntry 在单个模板或嵌套复合容器成员列表中递归精确定位搜索命中
// 入参: page 页面索引, pageBox 页面物理边界, tplID 模板标识, tplKey 规范化模板键, parentChildren 当前嵌套子路径, entry 成员缓存, match 搜索命中项, parts 命中片段列表, caseSensitive 是否区分大小写
// 返回: templateTextHit 模板命中位置, bool 是否定位成功
func (e *Editor) locateTemplateTextMatchInEntry(page int, pageBox Box, tplID, tplKey string, parentChildren []int, entry *cachedTemplateMembers, match TextMatch, parts []TextMatchPart, caseSensitive bool) (templateTextHit, bool) {
	if entry == nil {
		return templateTextHit{}, false
	}
	for idx, m := range entry.members {
		if m.Bounds.W > 0 && m.Bounds.H > 0 && !matchBoxesOverlapObject(match.Boxes, pageBox, m.Bounds) {
			continue
		}
		if m.Object.Type == "TextObject" && m.Object.TextObject != nil && len(parts) == 1 {
			part := parts[0]
			if m.Object.TextObject.ID != part.ID {
				continue
			}
			runes := []rune(m.Object.TextObject.Text())
			if part.Start < 0 || part.End < part.Start || part.End > len(runes) {
				continue
			}
			slice := string(runes[part.Start:part.End])
			if caseSensitive && slice != match.Text || !caseSensitive && !strings.EqualFold(slice, match.Text) {
				continue
			}
			return templateTextHit{templateID: tplID, templateKey: tplKey, parentChildren: slices.Clone(parentChildren), index: idx, start: part.Start, end: part.End}, true
		}
		if m.Object.Type == "CompositeObject" && m.Object.CompositeObject != nil {
			childPath := append(slices.Clone(parentChildren), idx)
			var richEntry *cachedTemplateRichMember
			if entry.rich != nil {
				richEntry = entry.rich[idx]
			}
			if richEntry == nil && (entry.notRich == nil || !entry.notRich[idx]) {
				rich, _, _, richErr := e.CompositeRichText(page, m)
				if richErr == nil {
					subMembers, subErr := e.CompositeObjects(page, ObjectPath{Template: tplID, Children: childPath})
					if subErr == nil && len(subMembers) > 0 {
						offsets := make(map[string]int, len(subMembers))
						cum := 0
						for _, sub := range subMembers {
							if sub.Object.Type == "TextObject" && sub.Object.TextObject != nil {
								mid := sub.Object.TextObject.ID
								if _, exists := offsets[mid]; !exists {
									offsets[mid] = cum
								}
								cum += utf8.RuneCountInString(sub.Object.TextObject.Text())
							}
						}
						richEntry = &cachedTemplateRichMember{rich: rich, memberOffset: offsets}
						if entry.rich == nil {
							entry.rich = make(map[int]*cachedTemplateRichMember)
						}
						entry.rich[idx] = richEntry
					}
				}
				if richEntry == nil {
					if entry.notRich == nil {
						entry.notRich = make(map[int]bool)
					}
					entry.notRich[idx] = true
				}
			}
			if richEntry != nil {
				belongs := true
				for _, part := range parts {
					if _, exists := richEntry.memberOffset[part.ID]; !exists {
						belongs = false
						break
					}
				}
				if belongs {
					targetApprox := richEntry.memberOffset[parts[0].ID] + parts[0].Start
					if s, endPos, matched := matchRichTextRange(richEntry.rich, match, targetApprox, caseSensitive); matched {
						return templateTextHit{templateID: tplID, templateKey: tplKey, parentChildren: slices.Clone(parentChildren), index: idx, rich: true, start: s, end: endPos}, true
					}
				}
				continue
			}
			if len(childPath) > 16 {
				continue
			}
			var subEntry *cachedTemplateMembers
			if entry.children != nil {
				subEntry = entry.children[idx]
			}
			if subEntry == nil {
				subMembers, subErr := e.CompositeObjects(page, ObjectPath{Template: tplID, Children: childPath})
				subEntry = &cachedTemplateMembers{}
				if subErr == nil {
					subEntry.members = subMembers
				}
				if entry.children == nil {
					entry.children = make(map[int]*cachedTemplateMembers)
				}
				entry.children[idx] = subEntry
			}
			if hit, ok := e.locateTemplateTextMatchInEntry(page, pageBox, tplID, tplKey, childPath, subEntry, match, parts, caseSensitive); ok {
				return hit, true
			}
		}
	}
	return templateTextHit{}, false
}

// updateTemplateTextValue 更新模板内普通文字对象内容并在需要时自动重排
// 入参: page 页面索引, tplPath 模板根路径, index 成员序号, next 新文本, fontID 可选字体标识, reflow 是否强制重排
// 返回: error 编辑或字体错误
func (e *Editor) updateTemplateTextValue(page int, tplPath ObjectPath, index int, next, fontID string, reflow bool) error {
	style := TextStyle{Font: fontID, Reflow: reflow}
	err := e.UpdateCompositeText(page, tplPath, index, next, style)
	if err == nil {
		return nil
	}
	var editErr *EditError
	if !reflow && errors.As(err, &editErr) && editErr.Code == EditLayoutRequired {
		style.Reflow = true
		err = e.UpdateCompositeText(page, tplPath, index, next, style)
	}
	if err != nil {
		return e.enrichMissingGlyphError(err, "")
	}
	return nil
}

// applyTemplateTextMatch 在模板页内应用单处文字或富文本匹配替换，清空时自动删除对应成员
// 入参: page 页面索引, hit 模板命中位置, replacement 替换文本, fontID 可选字体标识, reflow 是否允许重排
// 返回: error 编辑错误
func (e *Editor) applyTemplateTextMatch(page int, hit templateTextHit, replacement, fontID string, reflow bool) error {
	tplPath := ObjectPath{Template: hit.templateID, Children: hit.parentChildren}
	members, err := e.CompositeObjectsAt(page, tplPath, []int{hit.index})
	if err != nil || len(members) == 0 {
		return err
	}
	member := members[0]
	if hit.rich {
		rich, _, _, richErr := e.CompositeRichText(page, member)
		if richErr != nil {
			return richErr
		}
		updated := replaceRichTextRange(rich, hit.start, hit.end, replacement, fontID)
		if strings.ReplaceAll(updated.Text(), "\n", "") == "" {
			return e.DeleteCompositeObjects(page, tplPath, []int{hit.index})
		}
		if err := e.UpdateCompositeRichText(page, tplPath, hit.index, updated, 0, 0); err != nil {
			return e.enrichMissingGlyphError(err, "")
		}
		return nil
	}
	if member.Object.Type != "TextObject" || member.Object.TextObject == nil {
		return fmt.Errorf("template member %d is not editable text", hit.index)
	}
	runes := []rune(member.Object.TextObject.Text())
	if hit.start < 0 || hit.end < hit.start || hit.end > len(runes) {
		return fmt.Errorf("match range [%d:%d] out of bounds", hit.start, hit.end)
	}
	next := string(runes[:hit.start]) + replacement + string(runes[hit.end:])
	if strings.ReplaceAll(next, "\n", "") == "" {
		return e.DeleteCompositeObjects(page, tplPath, []int{hit.index})
	}
	return e.updateTemplateTextValue(page, tplPath, hit.index, next, fontID, reflow)
}

// pageCompositeIDSet 收集当前页面全部顶层复合对象的归一化标识集合
// 入参: page 零基页码
// 返回: map[string]bool 复合对象标识集合
func (e *Editor) pageCompositeIDSet(page int) map[string]bool {
	out := make(map[string]bool)
	content, err := e.page(page)
	if err != nil {
		return out
	}
	for _, layer := range content.Content.Layer {
		for _, obj := range layer.Objects {
			if obj.Type == "CompositeObject" {
				out[editorResourceID(obj.CompositeObject.ID)] = true
			}
		}
	}
	return out
}

// findNewPageCompositeID 查找页面中相对原集合新增的顶层复合对象标识
// 入参: page 零基页码, before 变更前复合对象归一化标识集合
// 返回: string 新增复合对象原始标识，不存在时为空
func (e *Editor) findNewPageCompositeID(page int, before map[string]bool) string {
	content, err := e.page(page)
	if err != nil {
		return ""
	}
	for _, layer := range content.Content.Layer {
		for _, obj := range layer.Objects {
			if obj.Type == "CompositeObject" && !before[editorResourceID(obj.CompositeObject.ID)] {
				return obj.CompositeObject.ID
			}
		}
	}
	return ""
}

// textObjectOriginOffset 计算已有文字对象相对默认排版的水平与顶部基线偏移
// 入参: before 原文字对象快照, nextLayout 目标段落选项
// 返回: float64 水平偏移dx, float64 垂直基线偏移dy, bool 是否存在有效原始坐标
func (e *Editor) textObjectOriginOffset(before TextObject, nextLayout TextLayout) (float64, float64, bool) {
	if len(before.TextCode) == 0 {
		return 0, 0, false
	}
	oldBaseline, hasOldBaseline := 0.0, false
	computeOldBaseline := func() float64 {
		if hasOldBaseline {
			return oldBaseline
		}
		oldBaseline = before.Size
		if font, fErr := e.editorFont(before.Font); fErr == nil && font.UnitsPerEm() > 0 {
			asc, _, _ := font.VerticalMetrics()
			oldBaseline = float64(asc) * before.Size / float64(font.UnitsPerEm())
		}
		hasOldBaseline = true
		return oldBaseline
	}
	ascent := 0.0
	if before.TextCode[0].Y == "" {
		ascent = computeOldBaseline()
	}
	resolved := textCodeOrigins(before.TextCode, ascent)
	originX, okX := firstPositionValue(resolved[0].X)
	originY, okY := firstPositionValue(resolved[0].Y)
	if !okX || !okY || !finite(originX) || !finite(originY) {
		return 0, 0, false
	}
	if nextLayout.Align == "center" || nextLayout.Align == "right" {
		dy := originY - computeOldBaseline()
		if !finite(dy) {
			dy = 0
		}
		return 0, dy, true
	}
	oldValue, oldLayout := before.TextLayout()
	baseX := oldLayout.LeftIndent + oldLayout.FirstLineIndent
	probe := cloneEditorData(before)
	if pErr := e.LayoutText(&probe, oldValue, oldLayout); pErr == nil && len(probe.TextCode) > 0 {
		if px, ok := firstPositionValue(probe.TextCode[0].X); ok && finite(px) {
			baseX = px
		}
		dy := 0.0
		if py, ok := firstPositionValue(probe.TextCode[0].Y); ok && finite(py) {
			dy = originY - py
		} else {
			dy = originY - computeOldBaseline()
		}
		dx := originX - baseX
		if !finite(dx) {
			dx = 0
		}
		if !finite(dy) {
			dy = 0
		}
		return dx, dy, true
	}
	dy := originY - computeOldBaseline()
	dx := originX - baseX
	if oldLayout.Align == "center" || oldLayout.Align == "right" {
		dx = 0
	}
	if !finite(dx) {
		dx = 0
	}
	if !finite(dy) {
		dy = 0
	}
	return dx, dy, true
}

// layoutTextPreservingOrigin 按目标段落选项重排已有文字并保持原首行偏移与顶部锚点
// 入参: obj 目标文字对象, value 新文本, layout 目标段落选项, before 重排前文字快照
// 返回: error 排版或字形错误
func (e *Editor) layoutTextPreservingOrigin(obj *TextObject, value string, layout TextLayout, before TextObject) error {
	dx, dy, hasOrigin := e.textObjectOriginOffset(before, layout)
	if err := e.LayoutText(obj, value, layout); err != nil {
		return err
	}
	if !hasOrigin || len(obj.TextCode) == 0 || (math.Abs(dx) <= 1e-6 && math.Abs(dy) <= 1e-6) {
		return nil
	}
	for i := range obj.TextCode {
		code := &obj.TextCode[i]
		cx, _ := strconv.ParseFloat(code.X, 64)
		cy, _ := strconv.ParseFloat(code.Y, 64)
		code.X, code.Y = ofdNumber(cx+dx), ofdNumber(cy+dy)
	}
	return nil
}
