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
	"cmp"
	"context"
	"encoding/xml"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/go-text/typesetting/segmenter"
	"golang.org/x/text/unicode/bidi"
)

// textGlyph 绘制字形
type textGlyph struct {
	Text    string
	GlyphID int
}

// textGlyphTransformEntry 按字符位置排序的字形变换项
type textGlyphTransformEntry struct {
	CodePosition int
	CodeCount    int
	Glyphs       []textGlyph
}

// textGlyphTransformCursor 基于有序切片的线性游标，消除逐对象临时map分配
type textGlyphTransformCursor struct {
	entries []textGlyphTransformEntry
	index   int
}

// TextPositioner 按OFD坐标、阅读方向及增量定位连续字形，不依赖字体或绘图库
type TextPositioner struct {
	xs, ys, dxs, dys textPositionValues
	xSign, ySign     float64
	current          Point
	started          bool
}

// textPositionValues 按需读取定位数值及重复位移，不展开重复数组
type textPositionValues struct {
	data       string
	value      float64
	repeat     int
	compressed bool
	present    bool
}

// textLineTransform 保存按字符位置排序的字形计数变换
type textLineTransform struct {
	codePosition int
	codeCount    int
	glyphCount   int
}

// textLineScanner 顺序判断文本段换行，使用线性游标复用继承坐标和字符到字形的变换
type textLineScanner struct {
	size       float64
	enabled    bool
	started    bool
	hasFirstX  bool
	hasPrevX   bool
	hasPrevY   bool
	firstX     float64
	prevX      float64
	prevY      float64
	previous   TextCode
	offset     int
	pending    []CGTransform
	transforms []textLineTransform
	cursor     int
}

// configuredTextShaper 将会话选项传递给每次换行后的塑形
type configuredTextShaper struct {
	FontShaperOptions
	options TextShapeOptions
}

// parseHex4Code 解析4位十六进制ASCII字符为uint16
// 入参: s 长度不少于4的字符串
// 返回: uint16 解析数值, bool 是否合法十六进制
func parseHex4Code(s string) (uint16, bool) {
	var v uint16
	for i := range 4 {
		c := s[i]
		var d uint16
		switch {
		case c >= '0' && c <= '9':
			d = uint16(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint16(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = uint16(c-'A') + 10
		default:
			return 0, false
		}
		v = v<<4 | d
	}
	return v, true
}

// textCodeRuneCount 零分配统计文本编码中的字符数，识别转义及XML排版空白
// 入参: value 文本编码内容
// 返回: int 字符数量
func textCodeRuneCount(value string) int {
	if strings.ContainsAny(value, "\r\n") {
		value = strings.TrimSpace(value)
	}
	if !strings.Contains(value, "\\") {
		return utf8.RuneCountInString(value)
	}
	count := 0
	for i := 0; i < len(value); {
		if value[i] == '\\' && i+5 <= len(value) {
			if code, ok := parseHex4Code(value[i+1 : i+5]); ok {
				decoded := rune(code)
				if !utf16.IsSurrogate(decoded) {
					count++
					i += 5
					continue
				}
				if decoded >= 0xd800 && decoded <= 0xdbff && i+10 <= len(value) && value[i+5] == '\\' {
					if low, ok := parseHex4Code(value[i+6 : i+10]); ok && low >= 0xdc00 && low <= 0xdfff {
						count++
						i += 10
						continue
					}
				}
			}
		}
		_, width := utf8.DecodeRuneInString(value[i:])
		count++
		i += width
	}
	return count
}

// textRuneGlyphs 转换文本字符为绘制字形
// 入参: runes 文本字符
// 返回: []textGlyph 绘制字形列表
func textRuneGlyphs(runes []rune) []textGlyph {
	glyphs := make([]textGlyph, len(runes))
	for i, r := range runes {
		glyphs[i] = textGlyph{Text: string(r), GlyphID: -1}
	}
	return glyphs
}

// indexGlyphSpans 为索引字形生成指向单占位符的原文区间
// 入参: count 字形数量
// 返回: [][2]int 字符区间列表
func indexGlyphSpans(count int) [][2]int {
	spans := make([][2]int, count)
	for i := range spans {
		spans[i] = [2]int{0, 1}
	}
	return spans
}

// textCodeXMLValue 将空格转义还原为字符，供XML写出层统一编码
// 入参: value OFD文字编码
// 返回: string 待写出的文字编码
func textCodeXMLValue(value string) string {
	if !strings.Contains(value, `\0020`) {
		return value
	}
	if strings.ContainsAny(value, "\r\n") {
		return escapeOFDText(string(textCodeRunes(value)))
	}
	return strings.ReplaceAll(value, `\0020`, " ")
}

// textCodeRunes 获取文本编码字符
// 入参: value 文本编码内容
// 返回: []rune 文本字符
func textCodeRunes(value string) []rune {
	runes, _ := textCodeRunesContext(nil, value)
	return runes
}

// parseHex4Runes 零分配解析4位十六进制rune转义编码为16位无符号值
// 入参: runes 字符切片, start 起始下标
// 返回: uint16 解码值, bool 是否全部为合法十六进制数字
func parseHex4Runes(runes []rune, start int) (uint16, bool) {
	var v uint16
	for k := range 4 {
		r := runes[start+k]
		var d uint16
		switch {
		case r >= '0' && r <= '9':
			d = uint16(r - '0')
		case r >= 'a' && r <= 'f':
			d = uint16(r-'a') + 10
		case r >= 'A' && r <= 'F':
			d = uint16(r-'A') + 10
		default:
			return 0, false
		}
		v = (v << 4) | d
	}
	return v, true
}

// textCodeRunesContext 解码文本字符及转义序列，长文本分段检查取消
// 入参: ctx 取消上下文，可为nil, value 文本编码内容
// 返回: []rune 文本字符, error 取消错误
func textCodeRunesContext(ctx context.Context, value string) ([]rune, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if strings.ContainsAny(value, "\r\n") {
		value = strings.TrimSpace(value)
	}
	runes := []rune(value)
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if !strings.Contains(value, "\\") {
		return runes, nil
	}
	written := 0
	for i := 0; i < len(runes); i++ {
		if ctx != nil && written&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		char := runes[i]
		if char == '\\' && i+4 < len(runes) {
			if code, ok := parseHex4Runes(runes, i+1); ok {
				decoded := rune(code)
				if !utf16.IsSurrogate(decoded) {
					char = decoded
					i += 4
				} else if decoded >= 0xd800 && decoded <= 0xdbff && i+9 < len(runes) && runes[i+5] == '\\' {
					if low, lowOK := parseHex4Runes(runes, i+6); lowOK && low >= 0xdc00 && low <= 0xdfff {
						char = utf16.DecodeRune(decoded, rune(low))
						i += 9
					}
				}
			}
		}
		runes[written] = char
		written++
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return runes[:written], nil
}

// textCodeText 零分配快速解码不含转义与换行的TextCode文本，其余回退完整转义解码
// 入参: value 文本编码内容
// 返回: string 解码后文本
func textCodeText(value string) string {
	if strings.ContainsAny(value, "\r\n") {
		value = strings.TrimSpace(value)
	}
	if !strings.Contains(value, "\\") && utf8.ValidString(value) {
		return value
	}
	return string(textCodeRunes(value))
}

// textGlyphFromPrepared 按已定位字体快速映射字形ID或CID为绘制字形
// 入参: prepared 已准备字体, glyphID 字形ID或CID
// 返回: textGlyph 绘制字形
func textGlyphFromPrepared(prepared *PreparedFont, glyphID int) textGlyph {
	if glyphID >= 0 && glyphID <= 0xFFFF && prepared != nil {
		id := uint16(glyphID)
		if len(prepared.cidToGID) > 0 {
			if prepared.preferCID {
				if gid, ok := prepared.cidToGID[id]; ok {
					return textGlyph{GlyphID: int(gid)}
				}
			}
			if prepared.numGlyphs > 0 && id < prepared.numGlyphs {
				return textGlyph{GlyphID: int(id)}
			}
			if gid, ok := prepared.cidToGID[id]; ok {
				return textGlyph{GlyphID: int(gid)}
			}
		}
		if !prepared.hasPacked {
			if prepared.numGlyphs == 0 || id < prepared.numGlyphs {
				return textGlyph{GlyphID: int(id)}
			}
			return textGlyph{GlyphID: glyphID}
		}
		if prepared.preferCID {
			if r, ok := prepared.CIDs[id]; ok {
				return textGlyph{Text: string(r), GlyphID: glyphID}
			}
		}
		if r, ok := prepared.Glyphs[id]; ok {
			return textGlyph{Text: string(r), GlyphID: glyphID}
		}
		if r, ok := prepared.CIDs[id]; ok {
			return textGlyph{Text: string(r), GlyphID: glyphID}
		}
	}
	return textGlyph{GlyphID: glyphID}
}

// appendParsedTextGlyphs 无额外整数切片分配地将空格分隔的字形编号追加为绘制字形
// 入参: dst 目标切片, prepared 已准备字体, glyphs 字形编号文本, limit 最大数量限制，非正数表示不限
// 返回: []textGlyph 追加后的字形切片, int 本次新增数量
func appendParsedTextGlyphs(dst []textGlyph, prepared *PreparedFont, glyphs string, limit int) ([]textGlyph, int) {
	added := 0
	for i := 0; i < len(glyphs); {
		field, next := nextField(glyphs, i, false)
		i = next
		if field == "" {
			break
		}
		id, err := strconv.Atoi(field)
		if err != nil {
			continue
		}
		dst = append(dst, textGlyphFromPrepared(prepared, id))
		added++
		if limit > 0 && added >= limit {
			break
		}
	}
	return dst, added
}

// NewTextPositioner 创建单个TextCode的定位器，按阅读方向应用增量位移
// 入参: code 文本定位数据, direction 阅读方向角度
// 返回: TextPositioner 字形定位器
func NewTextPositioner(code TextCode, direction int) TextPositioner {
	xSign, ySign := 1.0, 1.0
	if direction == 180 {
		xSign = -1
	} else if direction == 270 {
		ySign = -1
	}
	return TextPositioner{
		xs:    textPositionValues{data: code.X, compressed: strings.Contains(code.X, "g")},
		ys:    textPositionValues{data: code.Y, compressed: strings.Contains(code.Y, "g")},
		dxs:   textPositionValues{data: code.DeltaX, compressed: strings.Contains(code.DeltaX, "g")},
		dys:   textPositionValues{data: code.DeltaY, compressed: strings.Contains(code.DeltaY, "g")},
		xSign: xSign,
		ySign: ySign,
	}
}

// newTextLineScanner 创建独立的换行扫描器，不修改文字对象
// 入参: obj 定位文字
// 返回: textLineScanner 扫描状态
func newTextLineScanner(obj TextObject) textLineScanner {
	return textLineScanner{size: obj.Size, enabled: len(obj.TextCode) > 1 && obj.ReadDirection == 0 && obj.CharDirection == 0, hasPrevX: true, hasPrevY: true, previous: TextCode{X: "0", Y: "0"}, pending: obj.CGTransform}
}

// textCodeOrigins 按标准继承文本段原点，首段缺失坐标时以零横坐标和字体上升高度容错恢复
// 入参: codes 文本段, ascent 对象坐标系下的字体上升高度
// 返回: []TextCode 定位文本段，不修改原始数据
func textCodeOrigins(codes []TextCode, ascent float64) []TextCode {
	for i, code := range codes {
		if code.X != "" && code.Y != "" {
			continue
		}
		result := slices.Clone(codes)
		var x, y string
		if i > 0 {
			x, y = firstPositionCoord(codes[i-1].X), firstPositionCoord(codes[i-1].Y)
		} else {
			x, y = "0", ofdNumber(ascent)
		}
		for j := i; j < len(result); j++ {
			if result[j].X == "" {
				result[j].X = x
			}
			if result[j].Y == "" {
				result[j].Y = y
			}
			x, y = firstPositionCoord(result[j].X), firstPositionCoord(result[j].Y)
		}
		return result
	}
	return codes
}

// firstPositionValue 提取坐标序列的首个有限数值
// 入参: value 坐标属性文本
// 返回: float64 首个坐标数值, bool 是否解析成功
func firstPositionValue(value string) (float64, bool) {
	values := textPositionValues{data: value, compressed: strings.Contains(value, "g")}
	return values.next()
}

// firstPositionCoord 提取坐标序列的首个原点分量
// 入参: value 坐标属性文本
// 返回: string 首个坐标值
func firstPositionCoord(value string) string {
	if number, ok := firstPositionValue(value); ok {
		return ofdNumber(number)
	}
	return value
}

// textCodeGlyphCount 按文本段的字符起点统计实际字形数量
// 入参: code 文本段, offset 对象内字符起点, transforms 已解析的字符到字形变换
// 返回: int 字形数量
func textCodeGlyphCount(code TextCode, offset int, transforms map[int][2]int) int {
	if code.Index != "" {
		count := 0
		for _, field := range strings.Fields(code.Index) {
			first, last, interval := strings.Cut(field, "-")
			start, err := strconv.ParseUint(first, 10, 16)
			if err != nil {
				continue
			}
			if !interval {
				count++
				continue
			}
			end, err := strconv.ParseUint(last, 10, 16)
			if err == nil && end >= start {
				count += int(end-start) + 1
			}
		}
		return count
	}
	count := textCodeRuneCount(code.Value)
	if len(transforms) == 0 || count == 0 {
		return count
	}
	glyphs := 0
	for i := 0; i < count; {
		if transform, ok := transforms[offset+i]; ok && transform[0] <= count-i {
			i += transform[0]
			glyphs += transform[1]
		} else {
			i++
			glyphs++
		}
	}
	return glyphs
}

// textCodeGlyphCountLinear 使用线性游标按文本段的字符起点统计实际字形数量
// 入参: code 文本段, offset 对象内字符起点, transforms 按位置升序排列的变换列表, cursor 游标位置指针
// 返回: int 字形数量
func textCodeGlyphCountLinear(code TextCode, offset int, transforms []textLineTransform, cursor *int) int {
	if code.Index != "" {
		return textCodeGlyphCount(code, offset, nil)
	}
	count := textCodeRuneCount(code.Value)
	if len(transforms) == 0 || count == 0 {
		return count
	}
	glyphs := 0
	idx := *cursor
	if idx >= len(transforms) || transforms[idx].codePosition > offset {
		idx = 0
	}
	for i := 0; i < count; {
		pos := offset + i
		for idx < len(transforms) && transforms[idx].codePosition < pos {
			idx++
		}
		if idx < len(transforms) && transforms[idx].codePosition == pos && transforms[idx].codeCount <= count-i {
			i += transforms[idx].codeCount
			glyphs += transforms[idx].glyphCount
			idx++
		} else {
			i++
			glyphs++
		}
	}
	*cursor = idx
	return glyphs
}

// countGlyphIDFields 无分配统计字形编号列表中的有效整数数量
// 入参: glyphs 空格分隔的字形编号文本, limit 数量上限，非正数不限制
// 返回: int 有效字形数量
func countGlyphIDFields(glyphs string, limit int) int {
	count := 0
	for i := 0; i < len(glyphs); {
		field, next := nextField(glyphs, i, false)
		i = next
		if field == "" {
			break
		}
		if _, err := strconv.Atoi(field); err != nil {
			continue
		}
		count++
		if limit > 0 && count >= limit {
			return limit
		}
	}
	return count
}

// LayoutText 按自有字体度量重排横向文字，保留绘制属性，可显式启用字体塑形
// 不修改文档，通过AddObject或UpdateObject提交；选项随标准文字定位保存，重新打开时恢复
// 入参: obj 文字对象, value 原文, options 段落排版选项, metrics 字体度量
// 返回: error 错误信息
func LayoutText(obj *TextObject, value string, options TextLayout, metrics FontMetrics) error {
	synBold := options.SyntheticBoldAdvance && obj != nil && obj.Weight >= 600
	if synBold {
		if sfnt, ok := asSFNTFontMetrics(metrics); ok {
			if fontBold, _ := sfnt.styleFlags(); fontBold {
				synBold = false
			}
		}
	}
	return layoutText(obj, value, options, metrics, synBold)
}

// layoutText 按指定合成粗体标志执行普通文字段落排版
// 入参: obj 文字对象, value 原文, options 段落排版选项, metrics 字体度量, syntheticBold 是否启用合成粗体步进增量
// 返回: error 错误信息
func layoutText(obj *TextObject, value string, options TextLayout, metrics FontMetrics, syntheticBold bool) error {
	if obj == nil || metrics == nil {
		return fmt.Errorf("text object and font metrics are required")
	}
	if metrics.UnitsPerEm() == 0 {
		return fmt.Errorf("font units per em must be positive")
	}
	if obj.ReadDirection != 0 || obj.CharDirection != 0 {
		return fmt.Errorf("automatic text layout requires horizontal text")
	}
	if !finite(obj.Size) || obj.Size <= 0 || !finite(obj.HScale) || obj.HScale < 0 {
		return fmt.Errorf("invalid text dimensions")
	}
	value = strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\r", "\n")
	if !utf8.ValidString(value) || strings.Contains(value, "\t") || strings.Trim(value, "\n") == "" {
		return fmt.Errorf("text must contain UTF-8 characters without tabs")
	}
	lineHeight := options.LineHeight
	if !finite(lineHeight) || lineHeight < 0 {
		return fmt.Errorf("line height must be finite and nonnegative")
	}
	if !finite(options.LetterSpacing) {
		return fmt.Errorf("letter spacing must be finite")
	}
	if !finite(options.WordSpacing) {
		return fmt.Errorf("word spacing must be finite")
	}
	if !finite(options.LeftIndent) || !finite(options.RightIndent) || !finite(options.FirstLineIndent) {
		return fmt.Errorf("paragraph indents must be finite")
	}
	if !slices.Contains([]string{"", "left", "center", "right", "justify", "distributed"}, options.Align) {
		return fmt.Errorf("invalid text alignment %q", options.Align)
	}
	var width float64
	if options.Wrap || options.Align != "" && options.Align != "left" || options.LeftIndent != 0 || options.RightIndent != 0 || options.FirstLineIndent != 0 {
		box, err := obj.TextFrame()
		if err != nil {
			return err
		}
		width = box.W - options.LeftIndent - options.RightIndent
		if !finite(width) || width <= 0 || !finite(width-options.FirstLineIndent) || width-options.FirstLineIndent <= 0 {
			return fmt.Errorf("paragraph indents leave no text width")
		}
	}
	hScale := obj.HScale
	if hScale == 0 {
		hScale = 1
	}
	ascender, descender, gap := metrics.VerticalMetrics()
	unit := obj.Size / float64(metrics.UnitsPerEm())
	if lineHeight == 0 {
		lineHeight = math.Max(obj.Size, float64(int(ascender)+int(descender)+int(gap))*unit)
	}
	if options.AutoBidi && !options.Shaping.Bidi {
		for _, char := range value {
			properties, _ := bidi.LookupRune(char)
			switch properties.Class() {
			case bidi.R, bidi.AL, bidi.RLE, bidi.RLO, bidi.RLI, bidi.FSI:
				options.Shaping.Bidi = true
			}
			if options.Shaping.Bidi {
				break
			}
		}
	}
	if options.Shape || options.Shaping != (TextShapeOptions{}) {
		return layoutShapedText(obj, value, options, metrics, width, lineHeight, hScale, float64(ascender)*unit, syntheticBold)
	}
	boldExtra := obj.Size * richSyntheticBoldAdvanceRatio * hScale
	var codes []TextCode
	var missing []rune
	for _, paragraph := range strings.Split(value, "\n") {
		runes := []rune(paragraph)
		advances := make([]float64, len(runes))
		for i, char := range runes {
			glyph := metrics.GlyphIndex(char)
			if glyph == 0 {
				missing = append(missing, char)
				continue
			}
			adv := float64(metrics.GlyphAdvance(glyph)) * unit * hScale
			if syntheticBold && isSyntheticBoldAdvanceRune(char) && adv > 0 {
				adv += boldExtra
			}
			advances[i] = adv
		}
		if len(missing) != 0 {
			continue
		}
		spaceTextAdvances(runes, advances, options.LetterSpacing)
		applyWordSpacingAdvances(runes, advances, options.WordSpacing)
		for _, advance := range advances {
			if !finite(advance) {
				return fmt.Errorf("text advance exceeds finite range")
			}
		}
		var paraSizes []float64
		if options.AutoSpace || options.CompressPunct {
			paraSizes = make([]float64, len(runes))
			for ri := range paraSizes {
				paraSizes[ri] = obj.Size
			}
		}
		lines := breakTextLinesWithOptions(runes, paraSizes, advances, width, options.Wrap, options.LetterSpacing, options.FirstLineIndent, options.AutoSpace, options.CompressPunct)
		for i, line := range lines {
			indent := 0.0
			if i == 0 {
				indent = options.FirstLineIndent
			}
			lineRunes := runes[line[0]:line[1]]
			lineAdvances := advances[line[0]:line[1]]
			var lineSizes []float64
			if options.AutoSpace || options.CompressPunct {
				lineSizes = paraSizes[line[0]:line[1]]
				lineAdvances = slices.Clone(lineAdvances)
				applyEastAsianTextSpacing(lineRunes, lineSizes, lineAdvances, options.AutoSpace, options.CompressPunct)
				if options.Wrap && options.CompressPunct {
					if lw := shapedLineWidth(lineRunes, lineAdvances, options.LetterSpacing); lw > width-indent {
						compressEastAsianLinePunct(lineRunes, lineSizes, lineAdvances, lw-(width-indent))
					}
				}
			}
			x, deltas := alignTextLineWithOptions(lineRunes, lineSizes, lineAdvances, width-indent, options.Align, i+1 < len(lines), options.LetterSpacing, nil, options.AutoSpace)
			x += options.LeftIndent + indent
			y := float64(ascender)*unit + float64(len(codes))*lineHeight
			if !finite(x) || !finite(y) {
				return fmt.Errorf("text position exceeds finite range")
			}
			codes = append(codes, TextCode{X: ofdNumber(x), Y: ofdNumber(y), DeltaX: deltas, Value: escapeOFDText(string(runes[line[0]:line[1]]))})
		}
	}
	if err := missingGlyphError(obj.Font, missing); err != nil {
		return err
	}
	obj.TextCode = codes
	obj.CGTransform = nil
	autoWidth := options == (TextLayout{})
	if obj.layout != nil && obj.layout.options == options {
		autoWidth = obj.layout.autoWidth
	}
	obj.layout = &textLayout{value: value, options: options, autoWidth: autoWidth}
	return nil
}

// layoutShapedText 将显式塑形结果保存为标准文字定位，成功前不修改对象
// 入参: obj 文字对象, value 原文, options 排版选项, metrics 字体度量, width 行宽, lineHeight 行高, hScale 横向比例, baseline 首行基线, syntheticBold 是否启用合成粗体步进增量
// 返回: error 塑形或排版错误
func layoutShapedText(obj *TextObject, value string, options TextLayout, metrics FontMetrics, width, lineHeight, hScale, baseline float64, syntheticBold bool) error {
	shaper, ok := metrics.(FontShaper)
	if !ok {
		return fmt.Errorf("font shaping: %w", ErrBackendUnavailable)
	}
	if options.Shaping != (TextShapeOptions{}) {
		configured, ok := metrics.(FontShaperOptions)
		if !ok {
			return fmt.Errorf("font shaping options: %w", ErrBackendUnavailable)
		}
		shaper = configuredTextShaper{FontShaperOptions: configured, options: options.Shaping}
	}
	boldExtra := obj.Size * richSyntheticBoldAdvanceRatio * hScale
	var codes []TextCode
	var transforms []CGTransform
	offset := 0
	for _, paragraph := range strings.Split(value, "\n") {
		runes := []rune(paragraph)
		paragraphGlyphs, advances, err := shapeTextLine(shaper, runes, obj.Font, obj.Size, hScale, options.LetterSpacing)
		if err != nil {
			return err
		}
		if syntheticBold {
			applySyntheticBoldClusterAdvances(runes, paragraphGlyphs, advances, boldExtra)
		}
		applyWordSpacingAdvances(runes, advances, options.WordSpacing)
		var paraSizes []float64
		if options.AutoSpace || options.CompressPunct {
			paraSizes = make([]float64, len(runes))
			for ri := range paraSizes {
				paraSizes[ri] = obj.Size
			}
		}
		lines := breakTextLinesWithOptions(runes, paraSizes, advances, width, options.Wrap, options.LetterSpacing, options.FirstLineIndent, options.AutoSpace, options.CompressPunct)
		for i := 0; i < len(lines); i++ {
			line := lines[i]
			indent := 0.0
			if i == 0 {
				indent = options.FirstLineIndent
			}
			available := width - indent
			glyphs, lineAdvances := paragraphGlyphs, advances
			if line[0] != 0 || line[1] != len(runes) {
				lineRunes := runes[line[0]:line[1]]
				glyphs, lineAdvances, err = shapeTextLine(shaper, lineRunes, obj.Font, obj.Size, hScale, options.LetterSpacing)
				if err != nil {
					return err
				}
				if syntheticBold {
					applySyntheticBoldClusterAdvances(lineRunes, glyphs, lineAdvances, boldExtra)
				}
				applyWordSpacingAdvances(lineRunes, lineAdvances, options.WordSpacing)
			}
			var lineSizes []float64
			applyLineEA := func() {
				if !options.AutoSpace && !options.CompressPunct {
					return
				}
				lineRunes := runes[line[0]:line[1]]
				lineSizes = paraSizes[line[0]:line[1]]
				lineAdvances = slices.Clone(lineAdvances)
				applyEastAsianTextSpacing(lineRunes, lineSizes, lineAdvances, options.AutoSpace, options.CompressPunct)
				if options.Wrap && options.CompressPunct {
					if lw := shapedLineWidth(lineRunes, lineAdvances, options.LetterSpacing); lw > available {
						compressEastAsianLinePunct(lineRunes, lineSizes, lineAdvances, lw-available)
					}
				}
			}
			applyLineEA()
			for options.Wrap && shapedLineWidth(runes[line[0]:line[1]], lineAdvances, options.LetterSpacing) > available+1e-6 {
				var seg segmenter.Segmenter
				seg.Init(runes[line[0]:line[1]])
				previous := 0
				for it := seg.GraphemeIterator(); it.Next(); {
					previous = it.Grapheme().Offset
				}
				if previous == 0 {
					break
				}
				oldEnd := line[1]
				line[1] = line[0] + previous
				if i+1 < len(lines) {
					lines[i+1][0] = line[1]
				} else {
					lines = append(lines, [2]int{line[1], oldEnd})
				}
				lines[i] = line
				lineRunes := runes[line[0]:line[1]]
				glyphs, lineAdvances, err = shapeTextLine(shaper, lineRunes, obj.Font, obj.Size, hScale, options.LetterSpacing)
				if err != nil {
					return err
				}
				if syntheticBold {
					applySyntheticBoldClusterAdvances(lineRunes, glyphs, lineAdvances, boldExtra)
				}
				applyWordSpacingAdvances(lineRunes, lineAdvances, options.WordSpacing)
				applyLineEA()
			}
			chars := runes[line[0]:line[1]]
			var clusters map[int]bool
			if options.Align == "distributed" {
				clusters = make(map[int]bool)
				for _, glyph := range glyphs {
					clusters[glyph.Cluster] = true
				}
			}
			x, delta := alignTextLineWithOptions(chars, lineSizes, lineAdvances, available, options.Align, i+1 < len(lines), options.LetterSpacing, clusters, options.AutoSpace)
			if options.Shaping.Direction == "rtl" {
				for j := len(chars) - 1; j >= 0 && chars[j] == ' '; j-- {
					x -= lineAdvances[j]
				}
			}
			x += options.LeftIndent + indent
			y := baseline + float64(len(codes))*lineHeight
			if !finite(x) || !finite(y) {
				return fmt.Errorf("text position exceeds finite range")
			}
			adjusted := parseFloats(delta)
			extra := make([]float64, len(chars)+1)
			raw := make([]float64, len(chars))
			for _, glyph := range glyphs {
				raw[glyph.Cluster] += glyph.Advance * hScale
			}
			for j := range chars {
				advance := lineAdvances[j]
				if j < len(adjusted) {
					advance = adjusted[j]
				}
				extra[j+1] = extra[j] + advance - raw[j]
			}
			code := TextCode{X: ofdNumber(x), Y: ofdNumber(y), Value: escapeOFDText(string(chars))}
			var dx, dy []string
			var lastX, lastY float64
			var visualShifts map[int]float64
			if options.Shaping.Bidi {
				visualShifts = bidiClusterShifts(glyphs, extra)
			}
			for j, glyph := range glyphs {
				shift := extra[glyph.Cluster]
				if options.Shaping.Bidi {
					shift = visualShifts[glyph.Cluster]
				} else if options.Shaping.Direction == "rtl" {
					shift = extra[len(chars)] - extra[glyph.Cluster] - options.LetterSpacing
				}
				gx, gy := x+glyph.X*hScale+shift, y+glyph.Y
				if !finite(gx) || !finite(gy) {
					return fmt.Errorf("shaped position exceeds finite range")
				}
				if j == 0 {
					code.X, code.Y = ofdNumber(gx), ofdNumber(gy)
				} else {
					dx, dy = append(dx, ofdNumber(gx-lastX)), append(dy, ofdNumber(gy-lastY))
				}
				lastX, lastY = gx, gy
			}
			code.DeltaX, code.DeltaY = strings.Join(dx, " "), strings.Join(dy, " ")
			for j := 0; j < len(glyphs); {
				end := j + 1
				for end < len(glyphs) && glyphs[end].Cluster == glyphs[j].Cluster {
					end++
				}
				next := len(chars)
				if end < len(glyphs) {
					next = glyphs[end].Cluster
				}
				cluster := glyphs[j].Cluster
				codeCount, glyphCount := next-cluster, end-j
				if codeCount == 1 && glyphCount == 1 && metrics != nil && glyphs[j].Glyph != 0 && glyphs[j].Glyph == metrics.GlyphIndex(chars[cluster]) {
					j = end
					continue
				}
				ids := make([]string, glyphCount)
				for k := j; k < end; k++ {
					ids[k-j] = strconv.Itoa(int(glyphs[k].Glyph))
				}
				transforms = append(transforms, CGTransform{CodePosition: offset + cluster, CodeCount: codeCount, GlyphCount: glyphCount, Glyphs: strings.Join(ids, " ")})
				j = end
			}
			codes = append(codes, code)
			offset += len(chars)
		}
	}
	obj.TextCode, obj.CGTransform = codes, transforms
	obj.layout = &textLayout{value: value, options: options}
	return nil
}

// isSyntheticBoldAdvanceRune 判断字符是否应叠加合成粗体步进增量
// 入参: ch 待判断字符
// 返回: bool 是否为有效非空白基字符
func isSyntheticBoldAdvanceRune(ch rune) bool {
	return !unicode.IsSpace(ch) && !unicode.Is(unicode.Mn, ch) && !unicode.Is(unicode.Cf, ch)
}

// applySyntheticBoldClusterAdvances 按塑形簇区间为包含正步进字形与有效基字符的簇各叠加一次合成粗体步进增量
// 入参: runes 逻辑字符序列, glyphs 按逻辑簇递增的塑形字形, steps 待更新字符步进, boldExtra 单簇增量
func applySyntheticBoldClusterAdvances(runes []rune, glyphs []ShapedGlyph, steps []float64, boldExtra float64) {
	if boldExtra <= 0 || len(glyphs) == 0 {
		return
	}
	for i := 0; i < len(glyphs); {
		end := i + 1
		for end < len(glyphs) && glyphs[end].Cluster == glyphs[i].Cluster {
			end++
		}
		start := glyphs[i].Cluster
		next := len(runes)
		if end < len(glyphs) {
			next = glyphs[end].Cluster
		}
		if start >= 0 && start < next && next <= len(steps) {
			hasPositiveAdvance := false
			for _, glyph := range glyphs[i:end] {
				if glyph.Advance > 0 {
					hasPositiveAdvance = true
					break
				}
			}
			if hasPositiveAdvance {
				hasBaseRune := false
				for _, ch := range runes[start:next] {
					if isSyntheticBoldAdvanceRune(ch) {
						hasBaseRune = true
						break
					}
				}
				if hasBaseRune {
					if next-start == 1 {
						steps[start] += boldExtra
					} else {
						share := boldExtra / float64(next-start)
						for j := start; j < next; j++ {
							steps[j] += share
						}
					}
				}
			}
		}
		i = end
	}
}

// bidiClusterShifts 按视觉簇顺序累计字距和两端对齐产生的偏移
// 入参: glyphs 逻辑顺序字形, extra 逻辑字符累计偏移
// 返回: map[int]float64 各簇的视觉偏移
func bidiClusterShifts(glyphs []ShapedGlyph, extra []float64) map[int]float64 {
	type cluster struct {
		index, order int
		extra        float64
	}
	var clusters []cluster
	for i := 0; i < len(glyphs); {
		end := i + 1
		for end < len(glyphs) && glyphs[end].Cluster == glyphs[i].Cluster {
			end++
		}
		next := len(extra) - 1
		if end < len(glyphs) {
			next = glyphs[end].Cluster
		}
		clusters = append(clusters, cluster{glyphs[i].Cluster, glyphs[i].VisualOrder, extra[next] - extra[glyphs[i].Cluster]})
		i = end
	}
	slices.SortFunc(clusters, func(a, b cluster) int { return a.order - b.order })
	shifts := make(map[int]float64, len(clusters))
	var offset float64
	for _, cluster := range clusters {
		shifts[cluster.index] = offset
		offset += cluster.extra
	}
	return shifts
}

// shapeTextLine 检查可选后端的簇映射，按原文字符分配塑形步进
// 入参: shaper 字体塑形器, runes 单行字符, font 字体标识, size 字号, scale 横向比例, spacing 字距
// 返回: []ShapedGlyph 字形, []float64 含字距的字符步进, error 塑形错误
func shapeTextLine(shaper FontShaper, runes []rune, font string, size, scale, spacing float64) ([]ShapedGlyph, []float64, error) {
	glyphs, err := shaper.ShapeText(string(runes), size)
	if err != nil {
		return nil, nil, err
	}
	if len(runes) > 0 && (len(glyphs) == 0 || glyphs[0].Cluster != 0) {
		return nil, nil, fmt.Errorf("shaper omitted source text")
	}
	advances := make([]float64, len(runes))
	var missing []rune
	for i, glyph := range glyphs {
		if glyph.Cluster < 0 || glyph.Cluster >= len(runes) || i > 0 && glyph.Cluster < glyphs[i-1].Cluster || glyph.Glyph >= shaper.NumGlyphs() || !finite(glyph.X) || !finite(glyph.Y) || !finite(glyph.Advance) {
			return nil, nil, fmt.Errorf("invalid shaped glyph")
		}
		advances[glyph.Cluster] += glyph.Advance * scale
	}
	for i := 0; i < len(glyphs); {
		end := i + 1
		for end < len(glyphs) && glyphs[end].Cluster == glyphs[i].Cluster {
			end++
		}
		next := len(runes)
		if end < len(glyphs) {
			next = glyphs[end].Cluster
		}
		start := glyphs[i].Cluster
		if slices.ContainsFunc(glyphs[i:end], func(glyph ShapedGlyph) bool { return glyph.Glyph == 0 }) {
			before := len(missing)
			for _, char := range runes[start:next] {
				if shaper.GlyphIndex(char) == 0 {
					missing = append(missing, char)
				}
			}
			if len(missing) == before {
				missing = append(missing, runes[start:next]...)
			}
		}
		advance := advances[start] / float64(next-start)
		for j := start; j < next; j++ {
			advances[j] = advance
		}
		i = end
	}
	if err := missingGlyphError(font, missing); err != nil {
		return nil, nil, err
	}
	spaceTextAdvances(runes, advances, spacing)
	if slices.ContainsFunc(advances, func(value float64) bool { return !finite(value) }) {
		return nil, nil, fmt.Errorf("shaped advance exceeds finite range")
	}
	return glyphs, advances, nil
}

// shapedLineWidth 计算不含尾随空格和末尾字距的行宽
// 入参: runes 行内字符, advances 字符步进, spacing 字距
// 返回: float64 行宽
func shapedLineWidth(runes []rune, advances []float64, spacing float64) float64 {
	end := len(runes)
	for end > 0 && runes[end-1] == ' ' {
		end--
	}
	width := 0.0
	for _, advance := range advances[:end] {
		width += advance
	}
	if end > 0 {
		width -= spacing
	}
	return width
}

// splitGlyphIDs 按逗号和空白拆分子集或连字字形编号列表
// 入参: raw 原始字形编号字符串
// 返回: []string 字形编号切片
func splitGlyphIDs(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
}

// validateTextGlyphs 校验显式字形编号及原文区间，按CodePosition稳定排序并兼容逗号或空白分隔
// 入参: obj 文字对象, glyphCount 字体字形数量
// 返回: error 无效映射
func validateTextGlyphs(obj TextObject, glyphCount int) error {
	if len(obj.CGTransform) == 0 {
		return nil
	}
	var ends []int
	total := 0
	for _, code := range obj.TextCode {
		total += len(textCodeRunes(code.Value))
		ends = append(ends, total)
	}
	transforms := slices.Clone(obj.CGTransform)
	slices.SortStableFunc(transforms, func(a, b CGTransform) int { return cmp.Compare(a.CodePosition, b.CodePosition) })
	previous, boundary := 0, 0
	for _, transform := range transforms {
		start, count := transform.CodePosition, transform.CodeCount
		if start < previous || count <= 0 || start >= total || count > total-start {
			return fmt.Errorf("invalid glyph character range")
		}
		end := start + count
		for ends[boundary] <= start {
			boundary++
		}
		if end > ends[boundary] {
			return fmt.Errorf("glyph mapping crosses text codes")
		}
		ids := splitGlyphIDs(transform.Glyphs)
		if len(ids) == 0 || len(ids) != transform.GlyphCount {
			return fmt.Errorf("invalid glyph count")
		}
		for _, value := range ids {
			id, err := strconv.ParseUint(value, 10, 16)
			if err != nil || id >= uint64(glyphCount) {
				return fmt.Errorf("invalid glyph index %q", value)
			}
		}
		previous = end
	}
	return nil
}

// lookup 按单调递增的字符偏移查找对应变换，保留同位置后写覆盖语义
// 入参: pos 文本对象内字符偏移
// 返回: textGlyphTransformEntry 匹配变换, bool 是否命中
func (c *textGlyphTransformCursor) lookup(pos int) (textGlyphTransformEntry, bool) {
	if c == nil || len(c.entries) == 0 {
		return textGlyphTransformEntry{}, false
	}
	if c.index >= len(c.entries) || c.entries[c.index].CodePosition > pos {
		c.index = 0
	}
	for c.index < len(c.entries) && c.entries[c.index].CodePosition < pos {
		c.index++
	}
	if c.index < len(c.entries) && c.entries[c.index].CodePosition == pos {
		return c.entries[c.index], true
	}
	return textGlyphTransformEntry{}, false
}

// glyphsInto 复用目标缓冲切片使用线性游标将文本字符与CGTransform展开为绘制字形列表
// 入参: dst 复用目标切片, runes 文本字符, codeOffset 文本编码偏移
// 返回: []textGlyph 绘制字形列表
func (c *textGlyphTransformCursor) glyphsInto(dst []textGlyph, runes []rune, codeOffset int) []textGlyph {
	if c == nil || len(c.entries) == 0 {
		if cap(dst) < len(runes) {
			return textRuneGlyphs(runes)
		}
		dst = dst[:len(runes)]
		for i, r := range runes {
			dst[i] = textGlyph{Text: string(r), GlyphID: -1}
		}
		return dst
	}
	glyphs := dst[:0]
	if cap(glyphs) < len(runes) {
		glyphs = make([]textGlyph, 0, len(runes))
	}
	for i := 0; i < len(runes); {
		if entry, ok := c.lookup(codeOffset + i); ok && i+entry.CodeCount <= len(runes) {
			glyphs = append(glyphs, entry.Glyphs...)
			i += entry.CodeCount
			continue
		}
		glyphs = append(glyphs, textGlyph{Text: string(runes[i]), GlyphID: -1})
		i++
	}
	return glyphs
}

// spans 使用线性游标将绘制字形映射到原文字符区间，零map查找
// 入参: runes 原文字符, codeOffset 文本编码偏移
// 返回: [][2]int 每个字形对应的字符起止位置
func (c *textGlyphTransformCursor) spans(runes []rune, codeOffset int) [][2]int {
	spans := make([][2]int, 0, len(runes))
	if c == nil || len(c.entries) == 0 {
		for i := range runes {
			spans = append(spans, [2]int{i, i + 1})
		}
		return spans
	}
	for i := 0; i < len(runes); {
		if entry, ok := c.lookup(codeOffset + i); ok && i+entry.CodeCount <= len(runes) {
			if entry.CodeCount == len(entry.Glyphs) {
				for k := range entry.Glyphs {
					spans = append(spans, [2]int{i + k, i + k + 1})
				}
			} else {
				for range entry.Glyphs {
					spans = append(spans, [2]int{i, i + entry.CodeCount})
				}
			}
			i += entry.CodeCount
			continue
		}
		spans = append(spans, [2]int{i, i + 1})
		i++
	}
	return spans
}

// Text 获取定位后的文字，横向换行以换行符分隔，字形索引以占位字符表示
// 返回: string 原文
func (obj TextObject) Text() string {
	if len(obj.TextCode) == 0 {
		return ""
	}
	if len(obj.TextCode) == 1 {
		code := obj.TextCode[0]
		if code.Index == "" {
			return textCodeText(code.Value)
		}
		return "\uFFFC"
	}
	lines := newTextLineScanner(obj)
	var text strings.Builder
	for _, code := range obj.TextCode {
		if lines.next(code) {
			text.WriteByte('\n')
		}
		if code.Index == "" {
			text.WriteString(textCodeText(code.Value))
		} else {
			text.WriteRune('\uFFFC')
		}
	}
	return text.String()
}

// UnmarshalXML 解析标准文字节点，保留跨TextCode的字形位置映射并统一为对象内全局字符索引
// 入参: decoder XML解码器, start 起始节点
// 返回: error 解码错误
func (obj *TextObject) UnmarshalXML(decoder *xml.Decoder, start xml.StartElement) error {
	return obj.unmarshalXMLDepth(decoder, start, 0)
}

// unmarshalXMLDepth 按裁剪嵌套深度限制解析标准文字节点
// 入参: decoder XML解码器, start 起始节点, depth 当前裁剪嵌套深度
// 返回: error 解码错误
func (obj *TextObject) unmarshalXMLDepth(decoder *xml.Decoder, start xml.StartElement, depth int) error {
	type pendingTransform struct {
		item       CGTransform
		afterCodes int
	}
	var value TextObject
	for _, attr := range start.Attr {
		if attr.Name.Space != "" {
			continue
		}
		switch attr.Name.Local {
		case "ID":
			value.ID = attr.Value
		case "Name":
			value.Name = attr.Value
		case "Boundary":
			value.Boundary = attr.Value
		case "DrawParam":
			value.DrawParam = attr.Value
		case "LineWidth":
			v, err := parseXMLFloat(attr.Value)
			if err != nil {
				return err
			}
			value.LineWidth = v
			value.LineWidthSet = v == 0
		case "Cap":
			value.Cap = attr.Value
		case "DashPattern":
			value.DashPattern = attr.Value
			value.DashPatternSet = attr.Value == ""
		case "DashOffset":
			v, err := parseXMLFloat(attr.Value)
			if err != nil {
				return err
			}
			value.DashOffset = &v
		case "Join":
			value.Join = attr.Value
		case "MiterLimit":
			v, err := parseXMLFloat(attr.Value)
			if err != nil {
				return err
			}
			value.MiterLimit = v
			value.MiterLimitSet = v == 0
		case "Font":
			value.Font = attr.Value
		case "Size":
			v, err := parseXMLFloat(attr.Value)
			if err != nil {
				return err
			}
			value.Size = v
		case "Weight":
			v, err := parseXMLInt(attr.Value)
			if err != nil {
				return err
			}
			value.Weight = v
			value.WeightSet = true
		case "Italic":
			v, err := parseXMLBool(attr.Value)
			if err != nil {
				return err
			}
			value.Italic = v
			value.ItalicSet = true
		case "HScale":
			v, err := parseXMLFloat(attr.Value)
			if err != nil {
				return err
			}
			value.HScale = v
		case "ReadDirection":
			v, err := parseXMLInt(attr.Value)
			if err != nil {
				return err
			}
			value.ReadDirection = v
		case "CharDirection":
			v, err := parseXMLInt(attr.Value)
			if err != nil {
				return err
			}
			value.CharDirection = v
		case "CTM":
			value.CTM = attr.Value
		case "Alpha":
			v, err := parseXMLInt(attr.Value)
			if err != nil {
				return err
			}
			value.Alpha = &v
		case "Visible":
			v, err := parseXMLBool(attr.Value)
			if err != nil {
				return err
			}
			value.Visible = &v
		case "Fill":
			v, err := parseXMLBool(attr.Value)
			if err != nil {
				return err
			}
			value.Fill = &v
		case "Stroke":
			v, err := parseXMLBool(attr.Value)
			if err != nil {
				return err
			}
			value.Stroke = &v
		}
	}
	var pending []pendingTransform
	if err := decodeOFDChildren(decoder, start, func(d *xml.Decoder, node xml.StartElement) error {
		switch node.Name.Local {
		case "FillColor":
			return d.DecodeElement(&value.FillColor, &node)
		case "StrokeColor":
			return d.DecodeElement(&value.StrokeColor, &node)
		case "Clips":
			var clips Clips
			if err := clips.unmarshalXMLDepth(d, node, depth+1); err != nil {
				return err
			}
			value.Clips = &clips
			return nil
		case "Actions":
			return decodeOFDActions(d, node, &value.Actions)
		case "CGTransform":
			var item CGTransform
			if err := d.DecodeElement(&item, &node); err != nil {
				return err
			}
			pending = append(pending, pendingTransform{item: item, afterCodes: len(value.TextCode)})
			return nil
		case "TextCode":
			var code TextCode
			if err := code.UnmarshalXML(d, node); err != nil {
				return err
			}
			value.TextCode = append(value.TextCode, code)
			return nil
		}
		return d.Skip()
	}); err != nil {
		return err
	}
	if len(pending) != 0 && len(value.TextCode) != 0 {
		offsets := make([]int, len(value.TextCode))
		lengths := make([]int, len(value.TextCode))
		total := 0
		for i, code := range value.TextCode {
			offsets[i] = total
			lengths[i] = len(textCodeRunes(code.Value))
			total += lengths[i]
		}
		valid := make([]CGTransform, 0, len(pending))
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
				if n := len(strings.Fields(item.Glyphs)); n > 0 {
					item.GlyphCount = n
				} else {
					item.GlyphCount = 1
				}
			}
			item.CodePosition = pos
			valid = append(valid, item)
		}
		value.CGTransform = valid
	}
	*obj = value
	return nil
}

// GetDeltaX 获取X轴偏移量数组
// 返回: []float64 偏移量数组
func (tc *TextCode) GetDeltaX() []float64 {
	return parseFloats(tc.DeltaX)
}

// GetDeltaY 获取Y轴偏移量数组
// 返回: []float64 偏移量数组
func (tc *TextCode) GetDeltaY() []float64 {
	return parseFloats(tc.DeltaY)
}

// UnmarshalXML 解析文字定位及原文，不使用带外部命名空间的定位属性
// 入参: decoder XML解码器, start 文字节点
// 返回: error 解码错误
func (code *TextCode) UnmarshalXML(decoder *xml.Decoder, start xml.StartElement) error {
	*code = TextCode{}
	for _, attr := range start.Attr {
		if attr.Name.Space != "" {
			continue
		}
		switch attr.Name.Local {
		case "X":
			code.X = attr.Value
		case "Y":
			code.Y = attr.Value
		case "DeltaX":
			code.DeltaX = attr.Value
		case "DeltaY":
			code.DeltaY = attr.Value
		case "Index":
			code.Index = attr.Value
		}
	}
	text, err := decodeXMLCharData(decoder, start)
	if err != nil {
		return err
	}
	code.Value = text
	return nil
}

// UnmarshalXML 解析字形变换，省略的字符数和字形数均取1
// 入参: decoder XML解码器, start 变换起始节点
// 返回: error 解码错误
func (transform *CGTransform) UnmarshalXML(decoder *xml.Decoder, start xml.StartElement) error {
	*transform = CGTransform{CodeCount: 1, GlyphCount: 1}
	for _, attr := range start.Attr {
		if attr.Name.Space != "" {
			continue
		}
		var target *int
		switch attr.Name.Local {
		case "CodePosition":
			target = &transform.CodePosition
		case "CodeCount":
			target = &transform.CodeCount
		case "GlyphCount":
			target = &transform.GlyphCount
		}
		if target != nil {
			value, err := strconv.Atoi(strings.TrimSpace(attr.Value))
			if err != nil {
				return err
			}
			*target = value
		}
	}
	return decodeOFDChildren(decoder, start, func(d *xml.Decoder, node xml.StartElement) error {
		if node.Name.Local == "Glyphs" {
			return d.DecodeElement(&transform.Glyphs, &node)
		}
		return d.Skip()
	})
}

// pathStyle 提取文字绘制属性和变换，供路径描边处理复用
// 返回: PathObject 绘制属性
func (obj TextObject) pathStyle() PathObject {
	return PathObject{CTM: obj.CTM, DrawParam: obj.DrawParam, Alpha: obj.Alpha, Fill: obj.Fill, Stroke: obj.Stroke,
		FillColor: obj.FillColor, StrokeColor: obj.StrokeColor, LineWidth: obj.LineWidth, LineWidthSet: obj.LineWidthSet,
		Cap: obj.Cap, Join: obj.Join, MiterLimit: obj.MiterLimit, MiterLimitSet: obj.MiterLimitSet, DashPattern: obj.DashPattern,
		DashPatternSet: obj.DashPatternSet, DashOffset: obj.DashOffset}
}

// withPathStyle 替换共用绘制属性，保留文字内容、字体及定位
// 入参: style 绘制属性
// 返回: TextObject 修改后的文字对象
func (obj TextObject) withPathStyle(style PathObject) TextObject {
	obj.DrawParam, obj.Alpha, obj.Fill, obj.Stroke = style.DrawParam, style.Alpha, style.Fill, style.Stroke
	obj.FillColor, obj.StrokeColor = style.FillColor, style.StrokeColor
	obj.LineWidth, obj.LineWidthSet = style.LineWidth, style.LineWidthSet
	obj.Cap, obj.Join, obj.MiterLimit = style.Cap, style.Join, style.MiterLimit
	obj.MiterLimitSet = style.MiterLimitSet
	obj.DashPattern, obj.DashPatternSet, obj.DashOffset = style.DashPattern, style.DashPatternSet, style.DashOffset
	return obj
}

// textObjectFontID 获取文本对象字体ID
// 入参: text 文本对象
// 返回: string 字体ID
func (r *Renderer) textObjectFontID(text TextObject) string {
	return text.Font
}

// textObjectGlyphTransformCursorInto 复用调用方缓冲构建基于线性游标的有序字形变换表，零map分配
// 入参: fontID 字体ID, text 文本对象, entriesBuf 复用变换项缓冲, poolBuf 复用字形缓冲
// 返回: textGlyphTransformCursor 线性游标, []textGlyphTransformEntry 复用变换项切片, []textGlyph 复用字形切片
func (r *Renderer) textObjectGlyphTransformCursorInto(fontID string, text TextObject, entriesBuf []textGlyphTransformEntry, poolBuf []textGlyph) (textGlyphTransformCursor, []textGlyphTransformEntry, []textGlyph) {
	if fontID == "" || len(text.CGTransform) == 0 {
		return textGlyphTransformCursor{}, entriesBuf[:0], poolBuf[:0]
	}
	prepared := r.preparedFontForID(fontID)
	entries := entriesBuf[:0]
	if cap(entries) < len(text.CGTransform) {
		entries = make([]textGlyphTransformEntry, 0, len(text.CGTransform))
	}
	estGlyphs := len(text.CGTransform) * 2
	sumGlyphs := 0
	for _, transform := range text.CGTransform {
		if transform.GlyphCount > 0 {
			sumGlyphs += transform.GlyphCount
		} else {
			sumGlyphs++
		}
	}
	if sumGlyphs > estGlyphs {
		estGlyphs = sumGlyphs
	}
	pool := poolBuf[:0]
	if cap(pool) < estGlyphs {
		pool = make([]textGlyph, 0, estGlyphs)
	}
	sorted := true
	hasDup := false
	for _, transform := range text.CGTransform {
		start := len(pool)
		var count int
		pool, count = appendParsedTextGlyphs(pool, prepared, transform.Glyphs, transform.GlyphCount)
		if count == 0 {
			continue
		}
		codeCount := transform.CodeCount
		if codeCount <= 0 {
			codeCount = 1
		}
		if len(entries) > 0 {
			prev := entries[len(entries)-1].CodePosition
			if transform.CodePosition < prev {
				sorted = false
			} else if transform.CodePosition == prev {
				hasDup = true
			}
		}
		entries = append(entries, textGlyphTransformEntry{
			CodePosition: transform.CodePosition,
			CodeCount:    codeCount,
			Glyphs:       pool[start : start+count : start+count],
		})
	}
	if len(entries) == 0 {
		return textGlyphTransformCursor{}, entries[:0], pool[:0]
	}
	if !sorted {
		slices.SortStableFunc(entries, func(a, b textGlyphTransformEntry) int {
			return a.CodePosition - b.CodePosition
		})
		hasDup = true
	}
	if hasDup {
		out := entries[:0]
		for i := range entries {
			if len(out) > 0 && out[len(out)-1].CodePosition == entries[i].CodePosition {
				out[len(out)-1] = entries[i]
			} else {
				out = append(out, entries[i])
			}
		}
		entries = out
	}
	return textGlyphTransformCursor{entries: entries}, entries, pool
}

// preparedFontForID 优先返回原生准备字体，未命中时回退带私用区映射的准备字体
// 入参: fontID 字体ID
// 返回: *PreparedFont 已准备字体
func (r *Renderer) preparedFontForID(fontID string) *PreparedFont {
	if prepared := r.preparedNativeFonts[fontID]; prepared != nil {
		return prepared
	}
	return r.preparedFonts[fontID]
}

// textGlyphFromID 获取字形ID对应的绘制字形，原生路径优先直接返回uint16 GID
// 入参: fontID 字体ID, glyphID 字形ID或CID
// 返回: textGlyph 绘制字形
func (r *Renderer) textGlyphFromID(fontID string, glyphID int) textGlyph {
	if glyphID >= 0 && glyphID <= 0xFFFF {
		if prepared := r.preparedFontForID(fontID); prepared != nil {
			id := uint16(glyphID)
			if len(prepared.cidToGID) > 0 {
				if prepared.preferCID {
					if gid, ok := prepared.cidToGID[id]; ok {
						return textGlyph{GlyphID: int(gid)}
					}
				}
				if prepared.numGlyphs > 0 && id < prepared.numGlyphs {
					return textGlyph{GlyphID: int(id)}
				}
				if gid, ok := prepared.cidToGID[id]; ok {
					return textGlyph{GlyphID: int(gid)}
				}
			}
			if !prepared.hasPacked {
				return textGlyph{GlyphID: glyphID}
			}
			if mapped, ok := r.fontGlyphRune(fontID, glyphID); ok {
				return textGlyph{Text: string(mapped), GlyphID: -1}
			}
		}
	}
	return textGlyph{GlyphID: glyphID}
}

// fontGlyphRune 获取字形ID对应的包装字体字符
// 入参: fontID 字体ID, glyphID 字形ID或CID
// 返回: rune 包装字体字符, bool 是否存在
func (r *Renderer) fontGlyphRune(fontID string, glyphID int) (rune, bool) {
	if glyphID < 0 || glyphID > 0xFFFF {
		return 0, false
	}
	id := uint16(glyphID)
	prepared := r.preparedFonts[fontID]
	if prepared == nil {
		return 0, false
	}
	if prepared.preferCID {
		if mapped, ok := prepared.CIDs[id]; ok {
			return mapped, true
		}
	}
	if mapped, ok := prepared.Glyphs[id]; ok {
		return mapped, true
	}
	if mapped, ok := prepared.CIDs[id]; ok {
		return mapped, true
	}
	return 0, false
}

// parseIndexGlyphs 解析索引字形
// 入参: indexStr 索引字符串, fontID 字体ID
// 返回: []textGlyph 绘制字形列表
func (r *Renderer) parseIndexGlyphs(indexStr, fontID string) []textGlyph {
	parts := strings.Fields(indexStr)
	result := make([]textGlyph, 0, len(parts))
	for _, p := range parts {
		if startText, endText, ok := strings.Cut(p, "-"); ok {
			if !strings.Contains(endText, "-") {
				start, err1 := strconv.ParseUint(startText, 10, 16)
				end, err2 := strconv.ParseUint(endText, 10, 16)
				if err1 != nil || err2 != nil || start > end {
					continue
				}
				for k := start; k <= end; k++ {
					result = append(result, r.textGlyphFromID(fontID, int(k)))
				}
			}
		} else {
			val, err := strconv.ParseUint(p, 10, 16)
			if err != nil {
				continue
			}
			result = append(result, r.textGlyphFromID(fontID, int(val)))
		}
	}
	return result
}

// Next 根据坐标与位移返回下一个字形原点
// 返回: Point 字形原点
func (p *TextPositioner) Next() Point {
	if p.started {
		if p.dxs.repeat > 0 || p.dxs.data != "" {
			p.dxs.next()
		}
		if p.dys.repeat > 0 || p.dys.data != "" {
			p.dys.next()
		}
		if p.dxs.present {
			p.current.X += p.xSign * p.dxs.value
		}
		if p.dys.present {
			p.current.Y += p.ySign * p.dys.value
		}
	}
	if p.xs.repeat > 0 || p.xs.data != "" {
		if x, ok := p.xs.next(); ok {
			p.current.X = x
		}
	}
	if p.ys.repeat > 0 || p.ys.data != "" {
		if y, ok := p.ys.next(); ok {
			p.current.Y = y
		}
	}
	p.started = true
	return p.current
}

// next 读取下一个定位数值
// 返回: float64 数值, bool 是否存在
func (v *textPositionValues) next() (float64, bool) {
	if v.repeat > 0 {
		v.repeat--
		return v.value, true
	}
	if v.data == "" {
		return v.value, false
	}
	return v.read()
}

// read 解析剩余定位字段并保存重复计数
// 返回: float64 数值, bool 是否存在
func (v *textPositionValues) read() (float64, bool) {
	count, pending := 0, false
	for field := v.field(); field != ""; field = v.field() {
		if v.compressed && field == "g" {
			pending = true
			continue
		}
		if pending {
			var err error
			count, err = strconv.Atoi(field)
			if err != nil {
				count = 0
			}
			pending = false
			continue
		}
		value, ok := parseOFDFloat(field)
		if count > 0 {
			repeat := count
			count = 0
			if ok {
				v.value, v.repeat, v.present = value, repeat-1, true
				return value, true
			}
			continue
		}
		if ok {
			v.value, v.present = value, true
			return value, true
		}
	}
	return v.value, false
}

// field 读取定位数组中的下一个字段
// 返回: string 数值或重复标记，无剩余字段时为空
func (v *textPositionValues) field() string {
	field, next := nextField(v.data, 0, true)
	v.data = v.data[next:]
	return field
}

// glyphCount 首次需要字形范围时构建有序变换列表，后续文本段线性游标复用结果
// 入参: code 文本段, offset 对象内字符起点
// 返回: int 字形数量
func (s *textLineScanner) glyphCount(code TextCode, offset int) int {
	if len(s.pending) != 0 {
		s.transforms = make([]textLineTransform, 0, len(s.pending))
		sorted := true
		hasDup := false
		for _, transform := range s.pending {
			if transform.CodePosition < 0 {
				continue
			}
			glyphs := countGlyphIDFields(transform.Glyphs, transform.GlyphCount)
			if glyphs <= 0 {
				continue
			}
			if len(s.transforms) > 0 {
				prev := s.transforms[len(s.transforms)-1].codePosition
				if transform.CodePosition < prev {
					sorted = false
				} else if transform.CodePosition == prev {
					hasDup = true
				}
			}
			s.transforms = append(s.transforms, textLineTransform{
				codePosition: transform.CodePosition,
				codeCount:    max(1, transform.CodeCount),
				glyphCount:   glyphs,
			})
		}
		if !sorted {
			slices.SortStableFunc(s.transforms, func(a, b textLineTransform) int {
				return a.codePosition - b.codePosition
			})
			hasDup = true
		}
		if hasDup {
			out := s.transforms[:0]
			for _, item := range s.transforms {
				if len(out) > 0 && out[len(out)-1].codePosition == item.codePosition {
					out[len(out)-1] = item
				} else {
					out = append(out, item)
				}
			}
			s.transforms = out
		}
		s.pending = nil
	}
	return textCodeGlyphCountLinear(code, offset, s.transforms, &s.cursor)
}

// next 继承文本段原点并根据实际字形范围判断是否换行
// 入参: code 按文档顺序传入的文本段
// 返回: bool 当前段前是否换行
func (s *textLineScanner) next(code TextCode) bool {
	if !s.enabled {
		return false
	}
	previous, offset := s.previous, s.offset
	prevX, okPrevX := s.prevX, s.hasPrevX
	prevY, okPrevY := s.prevY, s.hasPrevY
	if s.started && (len(s.pending) != 0 || len(s.transforms) != 0) {
		s.offset += textCodeRuneCount(previous.Value)
	}
	var x, y float64
	var okX, okY bool
	if code.X == "" {
		if okPrevX {
			x, okX = prevX, true
			code.X = ofdNumber(prevX)
		} else {
			code.X = previous.X
		}
	} else {
		x, okX = firstPositionValue(code.X)
	}
	if code.Y == "" {
		if okPrevY {
			y, okY = prevY, true
			code.Y = ofdNumber(prevY)
		} else {
			code.Y = previous.Y
		}
	} else if code.Y == previous.Y && okPrevY {
		y, okY = prevY, true
	} else {
		y, okY = firstPositionValue(code.Y)
	}
	s.previous = code
	s.prevX, s.hasPrevX = x, okX
	s.prevY, s.hasPrevY = y, okY
	if !s.started {
		s.started, s.firstX, s.hasFirstX = true, x, okX
		return false
	}
	if !okX || !s.hasFirstX || !okY || !okPrevY {
		return false
	}
	if x == s.firstX && y != prevY {
		return true
	}
	if !okPrevX || s.size <= 0 || y-prevY < s.size/2 || previous.DeltaY != "" || code.DeltaY != "" {
		return false
	}
	count := s.glyphCount(previous, offset)
	if count == 0 {
		return false
	}
	right := prevX + s.size
	positioner := NewTextPositioner(previous, 0)
	for range count {
		right = math.Max(right, positioner.Next().X+s.size)
	}
	return x <= right
}

// ShapeText 使用固定选项塑形单行原文
// 入参: value 原文, size 毫米字号
// 返回: []ShapedGlyph 字形, error 塑形错误
func (s configuredTextShaper) ShapeText(value string, size float64) ([]ShapedGlyph, error) {
	return s.ShapeTextWithOptions(value, size, s.options)
}
