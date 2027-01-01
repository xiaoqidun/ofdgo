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
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-text/typesetting/di"
	typefont "github.com/go-text/typesetting/font"
	"github.com/go-text/typesetting/segmenter"
	"github.com/go-text/typesetting/shaping"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	"golang.org/x/text/unicode/bidi"
)

// 富文本字形墨迹外接框与双向分段字体有界缓存容量常量
const (
	richGlyphBoundsCacheLimit = 4096
	richBidiFaceCacheLimit    = 16
)

// ErrNotRichText 表示对象没有富文本信息且不属于可提升的普通文字
var ErrNotRichText = errors.New("object is not rich text")

// RichText 保存有序文字片段及段落选项，长度和范围使用Unicode码点而非字节
// Paragraphs为空时所有段落沿用Layout，否则数量必须与LF分隔的段落一致
// AutoWidth在不折行时按各段自然宽度确定文本框，指定宽度调整后关闭
type RichText struct {
	AutoWidth  bool                `json:"autoWidth,omitempty"`
	Runs       []RichTextRun       `json:"runs"`
	Layout     TextLayout          `json:"layout"`
	Paragraphs []RichTextParagraph `json:"paragraphs,omitempty"`
}

// RichTextParagraph 保存显式段落选项，空值沿用Layout，按LF分隔的段落顺序排列
type RichTextParagraph struct {
	Align           string   `json:"align"`
	LineHeight      *float64 `json:"lineHeight,omitempty"`
	LetterSpacing   *float64 `json:"letterSpacing,omitempty"`
	LeftIndent      *float64 `json:"leftIndent,omitempty"`
	RightIndent     *float64 `json:"rightIndent,omitempty"`
	FirstLineIndent *float64 `json:"firstLineIndent,omitempty"`
}

// RichTextRun 保存文字及完整格式，换行使用LF，长度单位为毫米
type RichTextRun struct {
	Text   string     `json:"text"`
	Format TextFormat `json:"format"`
}

// TextFormat 保存完整文字格式，Font为当前文档字体资源标识，颜色使用OFD RGB分量
type TextFormat struct {
	Font       string  `json:"font"`
	Size       float64 `json:"size"`
	Color      string  `json:"color"`
	Bold       bool    `json:"bold"`
	Italic     bool    `json:"italic"`
	Underline  bool    `json:"underline"`
	Strikeout  bool    `json:"strikeout"`
	Shadow     bool    `json:"shadow"`
	Background string  `json:"background"`
}

// TextFormatPatch 保存格式增量，nil保持原值，false和空背景显式清除对应格式
type TextFormatPatch struct {
	Font       *string  `json:"font,omitempty"`
	Size       *float64 `json:"size,omitempty"`
	Color      *string  `json:"color,omitempty"`
	Bold       *bool    `json:"bold,omitempty"`
	Italic     *bool    `json:"italic,omitempty"`
	Underline  *bool    `json:"underline,omitempty"`
	Strikeout  *bool    `json:"strikeout,omitempty"`
	Shadow     *bool    `json:"shadow,omitempty"`
	Background *string  `json:"background,omitempty"`
}

// richLayoutLine 保存富文本单行逻辑字符结束偏移与排版后行底纵坐标
type richLayoutLine struct {
	end    int
	bottom float64
}

// richLayoutSpanBox 保存富文本单个视觉片段的逻辑字符区间与局部物理边界
type richLayoutSpanBox struct {
	start int
	end   int
	box   Box
}

// richLayout 保存局部标准对象、含墨迹的边界、视觉片段盒及各片段的字体锚点序号
type richLayout struct {
	width     float64
	objects   []GraphicObject
	bounds    Box
	anchors   []int
	lines     []richLayoutLine
	spanBoxes []richLayoutSpanBox
}

// richGlyphBoundsKey 标识单个字形在特定字体、字号与合成样式下的原点外接框缓存键
type richGlyphBoundsKey struct {
	fontID   uint32
	sizeBits uint64
	gid      uint16
	bold     bool
	italic   bool
}

// richGlyphBoundsEntry 保存单个字形在原点处的墨迹外接框及空路径标记
type richGlyphBoundsEntry struct {
	box   Box
	empty bool
}

// richGlyphBoundsCache 为编辑器提供4096项有界字形墨迹外接框环形缓存
type richGlyphBoundsCache struct {
	fontIDs map[string]uint32
	entries map[richGlyphBoundsKey]richGlyphBoundsEntry
	ring    []richGlyphBoundsKey
	pos     int
}

// richBidiFaceCache 为编辑器提供16项有界双向分段字体环形缓存
type richBidiFaceCache struct {
	entries map[string]*typefont.Face
	ring    []string
	pos     int
}

// richMetrics 保存片段字体、共用基线度量和实际需要的合成样式
type richMetrics struct {
	font                    FontMetrics
	fontKey                 string
	ascent, descent, height float64
	bold, italic            bool
	outlines                map[uint16]GeometryPath
}

// richSpan 保存方向和格式均一致的逻辑区间及行内视觉坐标
type richSpan struct {
	start, end, owner int
	rtl               bool
	glyphs            []ShapedGlyph
	x, width          float64
}

// richContextShaper 将带上下文的区间塑形接入已有簇校验流程
type richContextShaper struct {
	FontShaperRun
	text       []rune
	start, end int
	options    TextShapeOptions
}

// validateRichLayout 校验富文本段落的有限数值及枚举
// 入参: v 段落选项
// 返回: error 无效选项
func validateRichLayout(v TextLayout) error {
	if !finite(v.LineHeight) || v.LineHeight < 0 || !finite(v.LetterSpacing) || !finite(v.WordSpacing) || !finite(v.LeftIndent) || !finite(v.RightIndent) || !finite(v.FirstLineIndent) {
		return fmt.Errorf("invalid rich text layout dimensions")
	}
	switch v.Align {
	case "", "left", "center", "right", "justify", "distributed":
	default:
		return fmt.Errorf("invalid rich text alignment")
	}
	return nil
}

// richTextBoundaries 返回包含首尾位置的扩展字素边界
// 入参: value 原文
// 返回: map[int]bool 有效码点边界
func richTextBoundaries(value string) map[int]bool {
	runes := []rune(value)
	result := map[int]bool{0: true, len(runes): true}
	var seg segmenter.Segmenter
	seg.Init(runes)
	for it := seg.GraphemeIterator(); it.Next(); {
		g := it.Grapheme()
		result[g.Offset] = true
	}
	return result
}

// normalizeRichText 合并相同格式，保留空文档的插入格式
// 入参: v 完整富文本
// 返回: RichText 归一化副本
func normalizeRichText(v RichText) RichText {
	runs := make([]RichTextRun, 0, len(v.Runs))
	for _, run := range v.Runs {
		if len(runs) > 0 && runs[len(runs)-1].Format == run.Format {
			runs[len(runs)-1].Text += run.Text
		} else {
			runs = append(runs, run)
		}
	}
	if len(runs) == 0 && len(v.Runs) > 0 {
		runs = append(runs, RichTextRun{Format: v.Runs[0].Format})
	}
	v.Runs = runs
	return v
}

// richParagraphOptions 以整段原文检测双向排版，与普通文字的自动模式一致
// 入参: chars 段落字符, options 排版选项
// 返回: TextLayout 生效的段落排版选项
func richParagraphOptions(chars []rune, options TextLayout) TextLayout {
	if options.AutoBidi && !options.Shaping.Bidi {
		for _, char := range chars {
			p, _ := bidi.LookupRune(char)
			switch p.Class() {
			case bidi.R, bidi.AL, bidi.RLE, bidi.RLO, bidi.RLI, bidi.FSI:
				options.Shaping.Bidi = true
			}
		}
	}
	return options
}

// richShapeLine 按方向、脚本和格式塑形整行，跨同格式片段合并，保留区间外的塑形上下文
// 入参: chars 行字符, owners 字符所属运行段索引, value 富文本, metrics 字体度量, options 排版选项, face 分段字体
// 返回: []richSpan 塑形片段, []float64 字符步进, error 塑形或缺字错误
func richShapeLine(chars []rune, owners []int, value RichText, metrics []richMetrics, options TextLayout, face *typefont.Face) ([]richSpan, []float64, error) {
	advances := make([]float64, len(chars))
	if len(chars) == 0 {
		return nil, advances, nil
	}
	direction := di.DirectionLTR
	if options.Shaping.Direction == "rtl" {
		direction = di.DirectionRTL
	}
	parts := []shaping.Input{{Text: chars, RunEnd: len(chars), Direction: direction}}
	if options.Shaping.Bidi {
		var segmenter shaping.Segmenter
		parts = segmenter.Split(parts[0], shapingFace{face})
	}
	var spans []richSpan
	for _, part := range parts {
		for start := part.RunStart; start < part.RunEnd; {
			owner := owners[start]
			format := value.Runs[owner].Format
			end := start + 1
			for end < part.RunEnd && value.Runs[owners[end]].Format == format {
				end++
			}
			font := metrics[owner].font
			synBold := options.SyntheticBoldAdvance && metrics[owner].bold
			boldExtra := format.Size * richSyntheticBoldAdvanceRatio
			span := richSpan{start: start, end: end, owner: owner, rtl: part.Direction.Progression() == di.TowardTopLeft}
			if options.Shape || options.Shaping != (TextShapeOptions{}) {
				settings := options.Shaping
				settings.Bidi = false
				if options.Shaping.Bidi {
					settings.Direction = "ltr"
					if span.rtl {
						settings.Direction = "rtl"
					}
					if settings.Script == "" {
						settings.Script = part.Script.String()
					}
				}
				shaper, ok := font.(FontShaper)
				if !ok {
					return nil, nil, fmt.Errorf("rich text shaping: %w", ErrBackendUnavailable)
				}
				if contextual, ok := font.(FontShaperRun); ok {
					shaper = richContextShaper{FontShaperRun: contextual, text: chars, start: start, end: end, options: settings}
				} else if settings != (TextShapeOptions{}) {
					configured, ok := font.(FontShaperOptions)
					if !ok {
						return nil, nil, fmt.Errorf("rich text shaping options: %w", ErrBackendUnavailable)
					}
					shaper = configuredTextShaper{FontShaperOptions: configured, options: settings}
				}
				glyphs, steps, err := shapeTextLine(shaper, chars[start:end], format.Font, format.Size, 1, 0)
				if err != nil {
					return nil, nil, err
				}
				if synBold {
					applySyntheticBoldClusterAdvances(chars[start:end], glyphs, steps, boldExtra)
				}
				span.glyphs = glyphs
				copy(advances[start:end], steps)
			} else {
				var missing []rune
				var x float64
				for i, char := range chars[start:end] {
					id := font.GlyphIndex(char)
					if id == 0 {
						missing = append(missing, char)
					}
					step := float64(font.GlyphAdvance(id)) * format.Size / float64(font.UnitsPerEm())
					if synBold && isSyntheticBoldAdvanceRune(char) && step > 0 {
						step += boldExtra
					}
					span.glyphs = append(span.glyphs, ShapedGlyph{Glyph: id, Cluster: i, VisualOrder: i, X: x, Advance: step})
					advances[start+i] = step
					x += step
				}
				if err := missingGlyphError(format.Font, missing); err != nil {
					return nil, nil, err
				}
			}
			spans = append(spans, span)
			start = end
		}
	}
	spaceTextAdvances(chars, advances, options.LetterSpacing)
	applyWordSpacingAdvances(chars, advances, options.WordSpacing)
	var sum float64
	for _, advance := range advances {
		sum += advance
		if !finite(advance) || !finite(sum) {
			return nil, nil, fmt.Errorf("rich text advance overflow")
		}
	}
	return spans, advances, nil
}

// richPositionSpans 按核心排版相同的方向分组规则排列片段，按视觉簇分配字距及两端对齐
// 入参: spans 塑形片段, steps 字符步进, options 排版选项, x 行起始横坐标
// 返回: error 坐标溢出错误
func richPositionSpans(spans []richSpan, steps []float64, options TextLayout, x float64) error {
	order := make([]int, len(spans))
	for i := range order {
		order[i] = i
	}
	rtl := options.Shaping.Direction == "rtl"
	for start := 0; start < len(order); {
		end := start + 1
		for end < len(order) && spans[end].rtl == spans[start].rtl {
			end++
		}
		if spans[start].rtl != rtl {
			slices.Reverse(order[start:end])
		}
		start = end
	}
	if rtl {
		slices.Reverse(order)
	}
	for _, index := range order {
		span := &spans[index]
		extra := make([]float64, span.end-span.start+1)
		raw := make([]float64, span.end-span.start)
		for _, glyph := range span.glyphs {
			raw[glyph.Cluster] += glyph.Advance
		}
		for j, step := range steps[span.start:span.end] {
			extra[j+1] = extra[j] + step - raw[j]
			span.width += step
		}
		shifts := bidiClusterShifts(span.glyphs, extra)
		span.x = x
		for j := range span.glyphs {
			glyph := &span.glyphs[j]
			glyph.X += x + shifts[glyph.Cluster]
			if !finite(glyph.X) {
				return fmt.Errorf("rich text position overflow")
			}
		}
		x += span.width
		if !finite(x) {
			return fmt.Errorf("rich text position overflow")
		}
	}
	return nil
}

// richSpanText 将逻辑原文和绝对视觉位置写为标准字符字形映射，仅在偏离默认字符映射或非一对一簇时输出字形变换
// 入参: chars 行字符, span 塑形片段, format 文字格式, font 字体度量, baseline 基线纵坐标
// 返回: TextObject 标准文字对象
func richSpanText(chars []rune, span richSpan, format TextFormat, font FontMetrics, baseline float64) TextObject {
	text := richTextObject(format)
	code := TextCode{Value: escapeOFDText(string(chars[span.start:span.end]))}
	dx, dy := make([]string, 0, len(span.glyphs)), make([]string, 0, len(span.glyphs))
	for i, glyph := range span.glyphs {
		if i == 0 {
			code.X, code.Y = ofdNumber(glyph.X), ofdNumber(baseline+glyph.Y)
		} else {
			dx = append(dx, ofdNumber(glyph.X-span.glyphs[i-1].X))
			dy = append(dy, ofdNumber(glyph.Y-span.glyphs[i-1].Y))
		}
	}
	code.DeltaX, code.DeltaY = strings.Join(dx, " "), strings.Join(dy, " ")
	text.TextCode = []TextCode{code}
	for i := 0; i < len(span.glyphs); {
		end := i + 1
		for end < len(span.glyphs) && span.glyphs[end].Cluster == span.glyphs[i].Cluster {
			end++
		}
		next := span.end - span.start
		if end < len(span.glyphs) {
			next = span.glyphs[end].Cluster
		}
		cluster := span.glyphs[i].Cluster
		codeCount, glyphCount := next-cluster, end-i
		if codeCount == 1 && glyphCount == 1 && font != nil && span.glyphs[i].Glyph != 0 && span.glyphs[i].Glyph == font.GlyphIndex(chars[span.start+cluster]) {
			i = end
			continue
		}
		ids := make([]string, glyphCount)
		for j := i; j < end; j++ {
			ids[j-i] = strconv.Itoa(int(span.glyphs[j].Glyph))
		}
		text.CGTransform = append(text.CGTransform, CGTransform{CodePosition: cluster, CodeCount: codeCount, GlyphCount: glyphCount, Glyphs: strings.Join(ids, " ")})
		i = end
	}
	return text
}

// richSpanOutline 使用现有字体及几何后端生成与文字合成样式一致的墨迹
// 入参: span 塑形片段, format 文字格式, metrics 字体度量指针, geometry 几何后端, baseline 基线纵坐标
// 返回: GeometryPath 合成轮廓路径, error 轮廓计算错误
func richSpanOutline(span richSpan, format TextFormat, metrics *richMetrics, geometry GeometryBackend, baseline float64) (GeometryPath, error) {
	font, ok := metrics.font.(FontOutlines)
	if !ok {
		return nil, fmt.Errorf("rich text outlines: %w", ErrBackendUnavailable)
	}
	if metrics.outlines == nil {
		metrics.outlines = make(map[uint16]GeometryPath)
	}
	var result GeometryPath
	for _, glyph := range span.glyphs {
		path, exists := metrics.outlines[glyph.Glyph]
		if !exists {
			var err error
			path, err = font.GlyphOutline(glyph.Glyph, format.Size)
			if err != nil {
				return nil, err
			}
			if metrics.bold && len(path) > 0 {
				stroke, err := geometry.Stroke(path, StrokeOptions{Width: format.Size * 0.04, Join: "Round", Cap: "Round"})
				if err != nil {
					return nil, err
				}
				path, err = geometry.Combine(path, stroke, GeometryUnion)
				if err != nil {
					return nil, err
				}
			}
			metrics.outlines[glyph.Glyph] = path
		}
		if len(path) == 0 {
			continue
		}
		matrix := TranslationMatrix(glyph.X, baseline+glyph.Y)
		if metrics.italic {
			matrix = matrix.Multiply(Matrix{a: 1, c: -0.3, d: 1})
		}
		placed, err := geometry.Transform(path, matrix)
		if err != nil {
			return nil, err
		}
		result = append(result, placed...)
	}
	return result, nil
}

// richTextObject 构造具有显式填充和标准字重的文字对象
// 入参: format 文字格式
// 返回: TextObject 文字对象
func richTextObject(format TextFormat) TextObject {
	fill, stroke := true, false
	weight := 400
	if format.Bold {
		weight = 700
	}
	return TextObject{Font: format.Font, Size: format.Size, Weight: weight, Italic: format.Italic, Fill: &fill, Stroke: &stroke, FillColor: fillColorFromString(richColor(format.Color))}
}

// richColor 将空前景色转换为标准黑色
// 入参: value 颜色文本
// 返回: string 标准RGB颜色值
func richColor(value string) string {
	if value == "" {
		return "0 0 0"
	}
	return value
}

// richUnion 合并排版范围和墨迹范围，保留负坐标及零宽空行
// 入参: a 矩形范围, b 矩形范围
// 返回: Box 合并后的外接矩形
func richUnion(a, b Box) Box {
	x, y := math.Min(a.X, b.X), math.Min(a.Y, b.Y)
	return Box{X: x, Y: y, W: math.Max(a.X+a.W, b.X+b.W) - x, H: math.Max(a.Y+a.H, b.Y+b.H) - y}
}

// richRectangle 使用标准填充路径绘制背景或文字装饰
// 入参: box 局部矩形范围, color 填充色值
// 返回: GraphicObject 路径图元
func richRectangle(box Box, color string) GraphicObject {
	fill, stroke := true, false
	return GraphicObject{Type: "PathObject", PathObject: &PathObject{Boundary: editorBoxString(box), Fill: &fill, Stroke: &stroke, FillColor: fillColorFromString(color), AbbreviatedData: fmt.Sprintf("M 0 0 L %s 0 L %s %s L 0 %s C", ofdNumber(box.W), ofdNumber(box.W), ofdNumber(box.H), ofdNumber(box.H))}}
}

// resetRichTextCaches 清空编辑器富文本墨迹外接框与双向分段字体有界缓存
func (e *Editor) resetRichTextCaches() {
	e.richGlyphBounds = nil
	e.richBidiFaces = nil
}

// richBidiFace 从有界缓存获取或按需解析双向分段字体，避免重复重序列化整份TTF
// 入参: fontKey 字体作用域缓存键, font 字体度量接口
// 返回: *typefont.Face 分段字体, error 解析错误
func (e *Editor) richBidiFace(fontKey string, font FontMetrics) (*typefont.Face, error) {
	if e.richBidiFaces != nil {
		if cached, ok := e.richBidiFaces.entries[fontKey]; ok {
			return cached, nil
		}
	}
	parsed, err := typefont.ParseTTF(bytes.NewReader(font.Write()))
	if err != nil {
		return nil, err
	}
	if e.richBidiFaces == nil {
		e.richBidiFaces = &richBidiFaceCache{
			entries: make(map[string]*typefont.Face, 4),
			ring:    make([]string, 0, richBidiFaceCacheLimit),
		}
	}
	cache := e.richBidiFaces
	if len(cache.ring) < richBidiFaceCacheLimit {
		cache.ring = append(cache.ring, fontKey)
	} else {
		delete(cache.entries, cache.ring[cache.pos])
		cache.ring[cache.pos] = fontKey
		cache.pos = (cache.pos + 1) % richBidiFaceCacheLimit
	}
	cache.entries[fontKey] = parsed
	return parsed, nil
}

// richGlyphBoundsEntry 查询或计算单个字形在原点处的墨迹外接框，不构造整行轮廓与粗体布尔并集
// 入参: font 轮廓字体, fontKey 字体作用域缓存键, size 字号, sizeBits 字号位表示, bold 是否合成加粗, italic 是否合成斜体, gid 字形编号, geometry 几何后端
// 返回: richGlyphBoundsEntry 原点墨迹外接框, error 轮廓或几何错误
func (e *Editor) richGlyphBoundsEntry(font FontOutlines, fontKey string, size float64, sizeBits uint64, bold, italic bool, gid uint16, geometry GeometryBackend) (richGlyphBoundsEntry, error) {
	cache := e.richGlyphBounds
	if cache == nil {
		cache = &richGlyphBoundsCache{
			fontIDs: make(map[string]uint32, 4),
			entries: make(map[richGlyphBoundsKey]richGlyphBoundsEntry, 128),
			ring:    make([]richGlyphBoundsKey, 0, 128),
		}
		e.richGlyphBounds = cache
	}
	fid, ok := cache.fontIDs[fontKey]
	if !ok {
		fid = uint32(len(cache.fontIDs) + 1)
		cache.fontIDs[fontKey] = fid
	}
	key := richGlyphBoundsKey{fontID: fid, sizeBits: sizeBits, gid: gid, bold: bold, italic: italic}
	if entry, hit := cache.entries[key]; hit {
		return entry, nil
	}
	path, err := font.GlyphOutline(gid, size)
	if err != nil {
		return richGlyphBoundsEntry{}, err
	}
	var entry richGlyphBoundsEntry
	if len(path) == 0 {
		entry.empty = true
	} else {
		var stroke GeometryPath
		if bold {
			stroke, err = geometry.Stroke(path, StrokeOptions{Width: size * 0.04, Join: "Round", Cap: "Round"})
			if err != nil {
				return richGlyphBoundsEntry{}, err
			}
		}
		if italic {
			shear := Matrix{a: 1, c: -0.3, d: 1}
			path, err = geometry.Transform(path, shear)
			if err != nil {
				return richGlyphBoundsEntry{}, err
			}
			if len(stroke) > 0 {
				stroke, err = geometry.Transform(stroke, shear)
				if err != nil {
					return richGlyphBoundsEntry{}, err
				}
			}
		}
		box, err := geometry.Bounds(path)
		if err != nil {
			return richGlyphBoundsEntry{}, err
		}
		if len(stroke) > 0 {
			strokeBox, err := geometry.Bounds(stroke)
			if err != nil {
				return richGlyphBoundsEntry{}, err
			}
			box = richUnion(box, strokeBox)
		}
		entry.box = box
	}
	if len(cache.ring) < richGlyphBoundsCacheLimit {
		cache.ring = append(cache.ring, key)
	} else {
		delete(cache.entries, cache.ring[cache.pos])
		cache.ring[cache.pos] = key
		cache.pos = (cache.pos + 1) % richGlyphBoundsCacheLimit
	}
	cache.entries[key] = entry
	return entry, nil
}

// richSpanBounds 利用仿射平移不变性直接叠加有界字形原点外接框，不构造整行墨迹路径
// 入参: span 塑形片段, format 文字格式, metrics 字体度量, geometry 几何后端, baseline 基线纵坐标
// 返回: Box 片段墨迹外接框, bool 是否包含非空墨迹, error 轮廓或几何错误
func (e *Editor) richSpanBounds(span richSpan, format TextFormat, metrics richMetrics, geometry GeometryBackend, baseline float64) (Box, bool, error) {
	font, ok := metrics.font.(FontOutlines)
	if !ok {
		return Box{}, false, fmt.Errorf("rich text outlines: %w", ErrBackendUnavailable)
	}
	var bounds Box
	hasBounds := false
	sizeBits := math.Float64bits(format.Size)
	for _, glyph := range span.glyphs {
		entry, err := e.richGlyphBoundsEntry(font, metrics.fontKey, format.Size, sizeBits, metrics.bold, metrics.italic, glyph.Glyph, geometry)
		if err != nil {
			return Box{}, false, err
		}
		if entry.empty {
			continue
		}
		placed := Box{X: entry.box.X + glyph.X, Y: entry.box.Y + baseline + glyph.Y, W: entry.box.W, H: entry.box.H}
		if !hasBounds {
			bounds = placed
			hasBounds = true
		} else {
			bounds = richUnion(bounds, placed)
		}
	}
	return bounds, hasBounds, nil
}

// ParagraphLayout 返回指定段落覆盖后的排版选项
// 入参: index 段落序号
// 返回: TextLayout 有效段落选项
func (v RichText) ParagraphLayout(index int) TextLayout {
	options := v.Layout
	if index < 0 || index >= len(v.Paragraphs) {
		return options
	}
	p := v.Paragraphs[index]
	if p.Align != "" {
		options.Align = p.Align
	}
	for _, pair := range []struct{ source, target *float64 }{{p.LineHeight, &options.LineHeight}, {p.LetterSpacing, &options.LetterSpacing}, {p.LeftIndent, &options.LeftIndent}, {p.RightIndent, &options.RightIndent}, {p.FirstLineIndent, &options.FirstLineIndent}} {
		if pair.source != nil {
			*pair.target = *pair.source
		}
	}
	return options
}

// Text 返回包含显式换行的原文，不包含排版产生的软换行
// 返回: string 完整原文
func (v RichText) Text() string {
	if len(v.Runs) == 1 {
		return v.Runs[0].Text
	}
	var text strings.Builder
	for _, run := range v.Runs {
		text.WriteString(run.Text)
	}
	return text.String()
}

// Len 返回原文的Unicode码点数量
// 返回: int 码点数量
func (v RichText) Len() int {
	total := 0
	for _, run := range v.Runs {
		total += utf8.RuneCountInString(run.Text)
	}
	return total
}

// Validate 校验文字、格式、段落选项及跨片段的字素边界，不加载字体
// 返回: error 无效文字、格式或边界
func (v RichText) Validate() error {
	if len(v.Runs) == 0 {
		return fmt.Errorf("rich text requires at least one run")
	}
	if err := validateRichLayout(v.Layout); err != nil {
		return err
	}
	if len(v.Paragraphs) != 0 {
		breaks := 0
		for _, run := range v.Runs {
			breaks += strings.Count(run.Text, "\n")
		}
		if len(v.Paragraphs) != breaks+1 {
			return fmt.Errorf("rich text paragraph count does not match text")
		}
	}
	for index := range v.Paragraphs {
		if err := validateRichLayout(v.ParagraphLayout(index)); err != nil {
			return err
		}
	}
	var bounds map[int]bool
	if len(v.Runs) > 1 {
		bounds = richTextBoundaries(v.Text())
	}
	position := 0
	for _, run := range v.Runs {
		if !utf8.ValidString(run.Text) || !structureXMLText(run.Text) || strings.ContainsAny(run.Text, "\r\t") {
			return fmt.Errorf("rich text requires XML-compatible UTF-8 and LF line breaks without tabs")
		}
		if bounds != nil && !bounds[position] {
			return fmt.Errorf("rich text format boundary splits a grapheme")
		}
		position += utf8.RuneCountInString(run.Text)
		if err := run.Format.validate(); err != nil {
			return err
		}
	}
	return nil
}

// Slice 返回半开范围的独立片段，空范围保留插入位置的格式
// 入参: start 起点, end 终点
// 返回: RichText 独立片段, error 无效范围
func (v RichText) Slice(start, end int) (RichText, error) {
	if err := v.checkRange(start, end); err != nil {
		return RichText{}, err
	}
	result := RichText{AutoWidth: v.AutoWidth, Layout: v.Layout, Runs: v.sliceRuns(start, end)}
	if len(v.Paragraphs) > 0 {
		chars := []rune(v.Text())
		first := strings.Count(string(chars[:start]), "\n")
		count := strings.Count(string(chars[start:end]), "\n") + 1
		result.Paragraphs = cloneEditorData(v.Paragraphs[first : first+count])
	}
	if len(result.Runs) == 0 {
		position := 0
		format := v.Runs[len(v.Runs)-1].Format
		for _, run := range v.Runs {
			position += utf8.RuneCountInString(run.Text)
			if start < position {
				format = run.Format
				break
			}
		}
		result.Runs = []RichTextRun{{Format: format}}
	}
	return result, nil
}

// Replace 原子替换半开范围，空片段列表表示删除，相邻相同格式自动合并
// 入参: start 起点, end 终点, runs 替换片段
// 返回: error 范围或内容错误
func (v *RichText) Replace(start, end int, runs []RichTextRun) error {
	if v == nil {
		return fmt.Errorf("nil rich text")
	}
	if err := v.checkRange(start, end); err != nil {
		return err
	}
	next := RichText{AutoWidth: v.AutoWidth, Layout: v.Layout, Runs: v.sliceRuns(0, start)}
	next.Runs = append(next.Runs, runs...)
	next.Runs = append(next.Runs, v.sliceRuns(end, v.Len())...)
	if len(next.Runs) == 0 {
		caret, _ := v.Slice(start, start)
		next.Runs = caret.Runs
	}
	if len(v.Paragraphs) > 0 {
		chars := []rune(v.Text())
		first := strings.Count(string(chars[:start]), "\n")
		last := first + strings.Count(string(chars[start:end]), "\n")
		next.Paragraphs = slices.Clone(v.Paragraphs[:first])
		count := 1
		for _, run := range runs {
			count += strings.Count(run.Text, "\n")
		}
		for range count {
			next.Paragraphs = append(next.Paragraphs, v.Paragraphs[first])
		}
		next.Paragraphs = append(next.Paragraphs, v.Paragraphs[last+1:]...)
		next.Paragraphs = cloneEditorData(next.Paragraphs)
	}
	next = normalizeRichText(next)
	if err := next.Validate(); err != nil {
		return err
	}
	*v = next
	return nil
}

// ApplyFormat 原子修改半开范围的格式，空范围不改变正文
// 入参: start 起点, end 终点, patch 格式增量
// 返回: error 范围或格式错误
func (v *RichText) ApplyFormat(start, end int, patch TextFormatPatch) error {
	if v == nil {
		return fmt.Errorf("nil rich text")
	}
	part, err := v.Slice(start, end)
	if err != nil {
		return err
	}
	for i := range part.Runs {
		part.Runs[i].Format = patch.apply(part.Runs[i].Format)
	}
	if err := part.Validate(); err != nil {
		return err
	}
	if start == end {
		return nil
	}
	paragraphs := v.Paragraphs
	if err := v.Replace(start, end, part.Runs); err != nil {
		return err
	}
	v.Paragraphs = paragraphs
	return nil
}

// AlignParagraphs 修改光标所在或半开选区涉及的段落，选区末端不包含下一段首
// 入参: start 起点, end 终点, align 对齐方式
// 返回: error 无效范围或对齐方式
func (v *RichText) AlignParagraphs(start, end int, align string) error {
	if err := v.FormatParagraphs(start, end, RichTextParagraph{Align: align}); err != nil {
		return err
	}
	if align == "" {
		chars := []rune(v.Text())
		first := strings.Count(string(chars[:start]), "\n")
		last := strings.Count(string(chars[:max(start, end-1)]), "\n")
		for i := first; i <= last; i++ {
			v.Paragraphs[i].Align = ""
		}
	}
	return nil
}

// FormatParagraphs 修改当前或选中段落的显式选项，未提供的字段保持原值
// 入参: start 起点, end 终点, patch 段落增量
// 返回: error 范围或排版错误
func (v *RichText) FormatParagraphs(start, end int, patch RichTextParagraph) error {
	if v == nil {
		return fmt.Errorf("nil rich text")
	}
	if err := v.checkRange(start, end); err != nil {
		return err
	}
	if err := validateRichLayout((RichText{Paragraphs: []RichTextParagraph{patch}}).ParagraphLayout(0)); err != nil {
		return err
	}
	chars := []rune(v.Text())
	first := strings.Count(string(chars[:start]), "\n")
	last := first
	if end > start {
		last = strings.Count(string(chars[:end-1]), "\n")
	}
	paragraphs := slices.Clone(v.Paragraphs)
	if len(paragraphs) == 0 {
		paragraphs = make([]RichTextParagraph, strings.Count(v.Text(), "\n")+1)
	}
	for i := first; i <= last; i++ {
		p := &paragraphs[i]
		if patch.Align != "" {
			p.Align = patch.Align
		}
		for _, pair := range []struct {
			source *float64
			target **float64
		}{{patch.LineHeight, &p.LineHeight}, {patch.LetterSpacing, &p.LetterSpacing}, {patch.LeftIndent, &p.LeftIndent}, {patch.RightIndent, &p.RightIndent}, {patch.FirstLineIndent, &p.FirstLineIndent}} {
			if pair.source != nil {
				value := *pair.source
				*pair.target = &value
			}
		}
	}
	v.Paragraphs = paragraphs
	return nil
}

// RichTextFonts 提取富文本实际引用的独立字体数据，供跨文档保存和复制使用
// 入参: value 富文本内容
// 返回: map[string][]byte 字体标识及数据, error 字体读取错误
func (e *Editor) RichTextFonts(value RichText) (map[string][]byte, error) {
	fonts := make(map[string][]byte)
	for _, run := range value.Runs {
		if run.Text == "" || fonts[run.Format.Font] != nil {
			continue
		}
		data, err := e.FontData(run.Format.Font)
		if err != nil {
			return nil, err
		}
		fonts[run.Format.Font] = data
	}
	return fonts, nil
}

// RichTextFontsAt 按指定页面与对象路径的局部资源作用域提取富文本实际引用的独立字体数据
// 入参: page 页面索引, path 目标对象路径, value 富文本内容
// 返回: map[string][]byte 字体标识及数据, error 路径或字体读取错误
func (e *Editor) RichTextFontsAt(page int, path ObjectPath, value RichText) (map[string][]byte, error) {
	restore, err := e.bindObjectPathScope(context.Background(), page, path)
	if err != nil {
		return nil, err
	}
	defer restore()
	return e.RichTextFonts(value)
}

// ImportRichText 注册富文本引用的外来字体并返回独立内容，失败时不保留新增资源
// 未提供数据的字体标识保留为当前文档引用，调用方可在外层事务中同时创建或更新对象
// 入参: value 富文本内容, fonts 外来字体标识及数据
// 返回: RichText 已映射字体标识的内容, error 字体注册错误
func (e *Editor) ImportRichText(value RichText, fonts map[string][]byte) (RichText, error) {
	value = cloneEditorData(value)
	used := make(map[string]bool)
	for _, run := range value.Runs {
		used[run.Format.Font] = true
	}
	err := e.Transaction(func(editor *Editor) error {
		registered := make(map[string]string)
		for _, key := range slices.Sorted(maps.Keys(fonts)) {
			if !used[key] {
				continue
			}
			id, err := editor.AddFont(FontFile{Data: fonts[key]}, 0)
			if err != nil {
				return err
			}
			registered[key] = id
		}
		for i := range value.Runs {
			if id := registered[value.Runs[i].Format.Font]; id != "" {
				value.Runs[i].Format.Font = id
			}
		}
		return nil
	})
	if err != nil {
		return RichText{}, err
	}
	return value, nil
}

// LayoutRichText 生成局部坐标的标准文字和路径，不修改页面或编辑历史
// 边界包含内容的排版高度和溢出墨迹，不包含空余段落宽度，可能有负的X或Y
// 非标准RGB文档按需复用或注册RGB颜色空间，返回对象可直接用于当前文档
// 注册不产生修订或撤销记录；失败时不保留新增资源和资源编号
// 提交对象后应创建新的Reader；已有Reader是独立快照，不包含新注册的资源
// 返回值的资源编号属于当前资源视图，切换文档、版本或替换资源快照后须重新排版
// 入参: value 富文本内容, width 段落排版宽度
// 返回: []GraphicObject 生成的标准图元, Box 局部边界, error 排版或资源错误
func (e *Editor) LayoutRichText(value RichText, width float64) ([]GraphicObject, Box, error) {
	result, err := e.layoutRichText(value, width)
	if err != nil {
		return nil, Box{}, err
	}
	err = e.Transaction(func(editor *Editor) error {
		for i := range result.objects {
			if err := editor.richTextColors(&result.objects[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, Box{}, err
	}
	return result.objects, result.bounds, nil
}

// ShapeText 返回区间相对簇索引，同时保留完整行提供的上下文
// 入参: _ 忽略的局部字符串, size 字号
// 返回: []ShapedGlyph 塑形字形列表, error 塑形错误
func (s richContextShaper) ShapeText(_ string, size float64) ([]ShapedGlyph, error) {
	glyphs, err := s.ShapeTextRun(s.text, s.start, s.end, size, s.options)
	if err != nil {
		return nil, err
	}
	for i := range glyphs {
		glyphs[i].Cluster -= s.start
	}
	return glyphs, nil
}

// validate 校验完整文字格式，不解析文档资源
// 返回: error 格式错误
func (f TextFormat) validate() error {
	if strings.TrimSpace(f.Font) == "" || !finite(f.Size) || f.Size <= 0 {
		return fmt.Errorf("rich text requires a font and positive finite size")
	}
	for _, color := range []string{f.Color, f.Background} {
		if color != "" {
			if err := validateRGBAColor(color); err != nil {
				return fmt.Errorf("rich text %w", err)
			}
		}
	}
	return nil
}

// checkRange 检查半开范围及其字素边界
// 入参: start 起点, end 终点
// 返回: error 无效范围
func (v RichText) checkRange(start, end int) error {
	if err := v.Validate(); err != nil {
		return err
	}
	bounds := richTextBoundaries(v.Text())
	if start < 0 || end < start || end > v.Len() || !bounds[start] || !bounds[end] {
		return fmt.Errorf("rich text range must end at grapheme boundaries")
	}
	return nil
}

// sliceRuns 提取已校验范围，不保留空片段
// 入参: start 起点, end 终点
// 返回: []RichTextRun 独立片段
func (v RichText) sliceRuns(start, end int) []RichTextRun {
	var result []RichTextRun
	position := 0
	for _, run := range v.Runs {
		chars := []rune(run.Text)
		a, b := max(0, start-position), min(len(chars), end-position)
		if a < b {
			result = append(result, RichTextRun{Text: string(chars[a:b]), Format: run.Format})
		}
		position += len(chars)
	}
	return result
}

// apply 应用显式给出的格式字段
// 入参: f 完整原格式
// 返回: TextFormat 修改后的格式
func (p TextFormatPatch) apply(f TextFormat) TextFormat {
	if p.Font != nil {
		f.Font = *p.Font
	}
	if p.Size != nil {
		f.Size = *p.Size
	}
	if p.Color != nil {
		f.Color = *p.Color
	}
	if p.Bold != nil {
		f.Bold = *p.Bold
	}
	if p.Italic != nil {
		f.Italic = *p.Italic
	}
	if p.Underline != nil {
		f.Underline = *p.Underline
	}
	if p.Strikeout != nil {
		f.Strikeout = *p.Strikeout
	}
	if p.Shadow != nil {
		f.Shadow = *p.Shadow
	}
	if p.Background != nil {
		f.Background = *p.Background
	}
	return f
}

// layoutRichText 统一计算段落换行、视觉顺序和基线，颜色资源由调用方绑定
// 入参: value 富文本内容, width 段落排版宽度
// 返回: richLayout 排版结果, error 校验或塑形错误
func (e *Editor) layoutRichText(value RichText, width float64) (richLayout, error) {
	if err := value.Validate(); err != nil {
		return richLayout{}, err
	}
	options := value.Layout
	if !finite(width) || width <= 0 {
		return richLayout{}, fmt.Errorf("invalid rich text width or indents")
	}
	geometry, err := e.Geometry()
	if err != nil {
		return richLayout{}, err
	}
	metrics := make([]richMetrics, len(value.Runs))
	result := richLayout{anchors: make([]int, len(value.Runs))}
	owners := make([]int, 0, value.Len())
	for i, run := range value.Runs {
		font, fontKey, err := e.editorFontWithKey(run.Format.Font)
		if err != nil {
			return richLayout{}, err
		}
		if font.UnitsPerEm() == 0 {
			return richLayout{}, fmt.Errorf("invalid font units")
		}
		a, d, g := font.VerticalMetrics()
		unit := run.Format.Size / float64(font.UnitsPerEm())
		bold, italic := e.richSynthetic(run.Format)
		metrics[i] = richMetrics{font: font, fontKey: fontKey, ascent: float64(a) * unit, descent: float64(d) * unit, height: max(run.Format.Size, float64(int(a)+int(d)+int(g))*unit), bold: bold, italic: italic}
		if !finite(metrics[i].height) {
			return richLayout{}, fmt.Errorf("rich text metrics overflow")
		}
		result.anchors[i] = -1
		for range []rune(run.Text) {
			owners = append(owners, i)
		}
	}
	chars := []rune(value.Text())
	var face *typefont.Face
	type shapedParagraph struct {
		spans    []richSpan
		advances []float64
	}
	var preShaped []shapedParagraph
	if value.AutoWidth && !options.Wrap {
		width = 1
		for start, paragraphIndex := 0, 0; start <= len(chars); paragraphIndex++ {
			end := start
			for end < len(chars) && chars[end] != '\n' {
				end++
			}
			paragraph := chars[start:end]
			local := richParagraphOptions(paragraph, value.ParagraphLayout(paragraphIndex))
			if local.Shaping.Bidi && face == nil && len(paragraph) > 0 {
				m0 := metrics[owners[start]]
				face, err = e.richBidiFace(m0.fontKey, m0.font)
				if err != nil {
					return richLayout{}, err
				}
			}
			paraSpans, advances, err := richShapeLine(paragraph, owners[start:end], value, metrics, local, face)
			if err != nil {
				return richLayout{}, err
			}
			preShaped = append(preShaped, shapedParagraph{spans: paraSpans, advances: advances})
			measureAdv := advances
			if local.AutoSpace || local.CompressPunct {
				measureAdv = slices.Clone(advances)
				paraSizes := make([]float64, len(paragraph))
				for pi := range paragraph {
					paraSizes[pi] = value.Runs[owners[start+pi]].Format.Size
				}
				applyEastAsianTextSpacing(paragraph, paraSizes, measureAdv, local.AutoSpace, local.CompressPunct)
			}
			length := shapedLineWidth(paragraph, measureAdv, local.LetterSpacing)
			width = max(width, local.LeftIndent+local.RightIndent+max(0, local.FirstLineIndent)+1, local.LeftIndent+local.RightIndent+local.FirstLineIndent+length)
			if end == len(chars) {
				break
			}
			start = end + 1
		}
	}
	result.width = width
	var underlays []GraphicObject
	var shadows []GraphicObject
	var y float64
	for start, paragraphIndex := 0, 0; start <= len(chars); paragraphIndex++ {
		end := start
		for end < len(chars) && chars[end] != '\n' {
			end++
		}
		paragraph := chars[start:end]
		local := value.ParagraphLayout(paragraphIndex)
		available := width - local.LeftIndent - local.RightIndent
		if !finite(available) || available <= 0 || !finite(available-local.FirstLineIndent) || available-local.FirstLineIndent <= 0 {
			return richLayout{}, fmt.Errorf("invalid rich text width or indents")
		}
		local = richParagraphOptions(paragraph, local)
		if local.Shaping.Bidi && face == nil && len(paragraph) > 0 {
			m0 := metrics[owners[start]]
			face, err = e.richBidiFace(m0.fontKey, m0.font)
			if err != nil {
				return richLayout{}, fmt.Errorf("rich text segmentation font: %w", err)
			}
		}
		var paraSpans []richSpan
		var advances []float64
		if paragraphIndex < len(preShaped) {
			paraSpans, advances = preShaped[paragraphIndex].spans, preShaped[paragraphIndex].advances
		} else {
			paraSpans, advances, err = richShapeLine(paragraph, owners[start:end], value, metrics, local, face)
			if err != nil {
				return richLayout{}, err
			}
		}
		var paraSizes []float64
		if local.AutoSpace || local.CompressPunct {
			paraSizes = make([]float64, len(paragraph))
			for pi := range paragraph {
				paraSizes[pi] = value.Runs[owners[start+pi]].Format.Size
			}
		}
		lines := breakTextLinesWithOptions(paragraph, paraSizes, advances, available, local.Wrap, local.LetterSpacing, local.FirstLineIndent, local.AutoSpace, local.CompressPunct)
		canReusePara := len(lines) == 1 && lines[0][0] == 0 && lines[0][1] == len(paragraph)
		for lineIndex := 0; lineIndex < len(lines); lineIndex++ {
			line := lines[lineIndex]
			indent := 0.0
			if lineIndex == 0 {
				indent = local.FirstLineIndent
			}
			var spans []richSpan
			var steps []float64
			var lineSizes []float64
			for {
				lineRunes := paragraph[line[0]:line[1]]
				if canReusePara {
					spans, steps = paraSpans, advances
					canReusePara = false
				} else {
					spans, steps, err = richShapeLine(lineRunes, owners[start+line[0]:start+line[1]], value, metrics, local, face)
					if err != nil {
						return richLayout{}, err
					}
				}
				if local.AutoSpace || local.CompressPunct {
					lineSizes = paraSizes[line[0]:line[1]]
					applyEastAsianTextSpacing(lineRunes, lineSizes, steps, local.AutoSpace, local.CompressPunct)
					if local.Wrap && local.CompressPunct {
						if lw := shapedLineWidth(lineRunes, steps, local.LetterSpacing); lw > available-indent {
							compressEastAsianLinePunct(lineRunes, lineSizes, steps, lw-(available-indent))
						}
					}
				}
				if !local.Wrap || shapedLineWidth(lineRunes, steps, local.LetterSpacing) <= available-indent+1e-6 {
					break
				}
				previous := 0
				for at := range richTextBoundaries(string(lineRunes)) {
					if at < line[1]-line[0] {
						previous = max(previous, at)
					}
				}
				if previous == 0 {
					break
				}
				oldEnd := line[1]
				line[1] = line[0] + previous
				if lineIndex+1 < len(lines) {
					lines[lineIndex+1][0] = line[1]
				} else {
					lines = append(lines, [2]int{line[1], oldEnd})
				}
				lines[lineIndex] = line
			}
			from, to := start+line[0], start+line[1]
			fallback := len(value.Runs) - 1
			if from < len(owners) {
				fallback = owners[from]
			}
			ascent, descent, height := 0.0, 0.0, 0.0
			for pos := from; pos < max(from+1, to); pos++ {
				index := fallback
				if pos < to {
					index = owners[pos]
				}
				m := metrics[index]
				ascent, descent, height = max(ascent, m.ascent), max(descent, m.descent), max(height, m.height)
			}
			height = max(height, ascent+descent)
			var clusters map[int]bool
			if local.Align == "distributed" {
				clusters = make(map[int]bool)
				for _, span := range spans {
					for _, glyph := range span.glyphs {
						clusters[span.start+glyph.Cluster] = true
					}
				}
			}
			x, delta := alignTextLineWithOptions(chars[from:to], lineSizes, steps, available-indent, local.Align, lineIndex+1 < len(lines), local.LetterSpacing, clusters, local.AutoSpace)
			copy(steps, parseFloats(delta))
			if local.Shaping.Direction == "rtl" {
				for j := to - from - 1; j >= 0 && chars[from+j] == ' '; j-- {
					x -= steps[j]
				}
			}
			x += local.LeftIndent + indent
			if err := richPositionSpans(spans, steps, local, x); err != nil {
				return richLayout{}, err
			}
			lineBounds := Box{X: x, Y: y, H: height}
			if result.bounds.H == 0 {
				result.bounds = lineBounds
			} else {
				result.bounds = richUnion(result.bounds, lineBounds)
			}
			for _, span := range spans {
				format := value.Runs[span.owner].Format
				for _, glyph := range span.glyphs {
					if !finite(y + ascent + glyph.Y) {
						return richLayout{}, fmt.Errorf("rich text position overflow")
					}
				}
				text := richSpanText(chars[from:to], span, format, metrics[span.owner].font, y+ascent)
				var ink GeometryPath
				if format.Shadow {
					ink, err = richSpanOutline(span, format, &metrics[span.owner], geometry, y+ascent)
					if err != nil {
						return richLayout{}, err
					}
					if len(ink) > 0 {
						box, err := geometry.Bounds(ink)
						if err != nil {
							return richLayout{}, err
						}
						result.bounds = richUnion(result.bounds, box)
					}
				} else {
					box, hasInk, err := e.richSpanBounds(span, format, metrics[span.owner], geometry, y+ascent)
					if err != nil {
						return richLayout{}, err
					}
					if hasInk {
						result.bounds = richUnion(result.bounds, box)
					}
				}
				decorationWidth := max(0, span.width-local.LetterSpacing)
				if format.Background != "" && decorationWidth > 0 {
					underlays = append(underlays, richRectangle(Box{X: span.x, Y: y, W: decorationWidth, H: height}, format.Background))
				}
				if format.Shadow && len(ink) > 0 {
					shift := format.Size * 0.06
					shadow, err := geometry.Transform(ink, TranslationMatrix(shift, shift))
					if err != nil {
						return richLayout{}, err
					}
					path, err := geometryClipPath(shadow)
					if err != nil {
						return richLayout{}, err
					}
					path.FillColor = &FillColor{Value: "128 128 128"}
					shadows = append(shadows, GraphicObject{Type: "PathObject", PathObject: &path})
				}
				anchor := len(result.objects)
				for _, owner := range owners[from+span.start : from+span.end] {
					if result.anchors[owner] < 0 {
						result.anchors[owner] = anchor
					}
				}
				result.objects = append(result.objects, GraphicObject{Type: "TextObject", TextObject: &text})
				thickness := max(0.05, format.Size*0.05)
				if format.Underline && decorationWidth > 0 {
					result.objects = append(result.objects, richRectangle(Box{X: span.x, Y: y + ascent + format.Size*0.1, W: decorationWidth, H: thickness}, richColor(format.Color)))
				}
				if format.Strikeout && decorationWidth > 0 {
					result.objects = append(result.objects, richRectangle(Box{X: span.x, Y: y + ascent - format.Size*0.3, W: decorationWidth, H: thickness}, richColor(format.Color)))
				}
				result.bounds = richUnion(result.bounds, Box{X: span.x, Y: y, W: max(0, span.width), H: height})
				if span.width > 0 {
					result.spanBoxes = append(result.spanBoxes, richLayoutSpanBox{
						start: from + span.start,
						end:   from + span.end,
						box:   Box{X: span.x, Y: y, W: span.width, H: height},
					})
				}
			}
			advance := height
			if local.LineHeight > 0 {
				advance = local.LineHeight
			}
			y += advance
			if !finite(y) {
				return richLayout{}, fmt.Errorf("rich text layout overflow")
			}
			result.lines = append(result.lines, richLayoutLine{end: to, bottom: y})
		}
		if end == len(chars) {
			break
		}
		start = end + 1
	}
	underlays = append(underlays, shadows...)
	for i, anchor := range result.anchors {
		if anchor >= 0 {
			result.anchors[i] += len(underlays)
		}
	}
	result.objects = append(underlays, result.objects...)
	for _, object := range result.objects {
		if object.Type == "PathObject" {
			box, err := ParseBox(object.PathObject.Boundary)
			if err != nil {
				return richLayout{}, err
			}
			result.bounds = richUnion(result.bounds, box)
		}
	}
	if !finite(result.bounds.X) || !finite(result.bounds.Y) || !finite(result.bounds.W) || !finite(result.bounds.H) || result.bounds.H <= 0 {
		return richLayout{}, fmt.Errorf("rich text layout overflow")
	}
	if result.bounds.W == 0 {
		result.bounds.W = min(width, value.Runs[0].Format.Size)
	}
	for i, anchor := range result.anchors {
		if anchor >= 0 {
			continue
		}
		text := richTextObject(value.Runs[i].Format)
		visible := false
		text.Visible = &visible
		text.TextCode = []TextCode{{X: "0", Y: ofdNumber(metrics[i].ascent), Value: " "}}
		result.anchors[i] = len(result.objects)
		result.objects = append(result.objects, GraphicObject{Type: "TextObject", TextObject: &text})
	}
	for i := range result.objects {
		if result.objects[i].Type != "TextObject" {
			continue
		}
		text := result.objects[i].TextObject
		text.Boundary = editorBoxString(result.bounds)
		for j := range text.TextCode {
			code := &text.TextCode[j]
			x, _ := strconv.ParseFloat(code.X, 64)
			y, _ := strconv.ParseFloat(code.Y, 64)
			code.X = ofdNumber(x - result.bounds.X)
			code.Y = ofdNumber(y - result.bounds.Y)
		}
	}
	return result, nil
}

// richSynthetic 与标准绘制一样避免对已加粗或倾斜的字体重复合成
// 入参: format 文字格式
// 返回: bool 是否合成加粗, bool 是否合成斜体
func (e *Editor) richSynthetic(format TextFormat) (bool, bool) {
	bold, italic := format.Bold, format.Italic
	if !bold && !italic {
		return false, false
	}
	id := format.Font
	if key := editorResourceID(id); key != "" {
		id = key
	}
	var definition *Font
	if id != "" {
		for _, resource := range e.resources {
			if resource.font != nil && (resource.font.ID == id || editorResourceID(resource.font.ID) == id) {
				definition = resource.font
				break
			}
		}
		if definition == nil {
			if localFont, ok := e.pageScopeFont(id); ok && localFont != nil {
				definition = localFont
			}
		}
		if definition == nil && e.source != nil && e.source.reader != nil {
			definition = e.source.reader.fontDefinition(id)
		}
	}
	if definition != nil {
		bold = bold && !definition.Bold
		italic = italic && !definition.Italic
		if bold && basefont.NoSyntheticBold(definition.FontName, definition.FamilyName) {
			bold = false
		}
	}
	if (bold || italic) && id != "" {
		if metrics, err := e.editorFont(id); err == nil {
			if sfnt, ok := asSFNTFontMetrics(metrics); ok {
				fontBold, fontItalic := sfnt.styleFlags()
				if fontBold {
					bold = false
				}
				if fontItalic {
					italic = false
				}
			}
		}
	}
	return bold, italic
}
