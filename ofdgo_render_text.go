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
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/xiaoqidun/gfxgo"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
)

// 文字定位模式：完整度量与字形、仅绘制字形、仅提取原文、仅计算度量与选区
const (
	textPosFull textPositionMode = iota
	textPosGlyphsOnly
	textPosContentOnly
	textPosMetricsOnly
)

// textPositionMode 控制文字定位是否计算字符包围盒和选区跨度
type textPositionMode uint8

// PositionedGlyph 保存页面坐标字形与对应原文区间
type PositionedGlyph struct {
	Path       GeometryPath
	Start, End int
	fontDigest [32]byte
	fontPtr    *PreparedFont
	glyphID    uint16
	flags      uint8
	size       float64
	linear     [4]float64
	x, y       float64
}

// PositionedText 保存绘制、搜索和度量共同使用的定位结果
// Glyphs中的路径和Clip为只读页面坐标，Run保留原文而非包装字符
type PositionedText struct {
	Glyphs []PositionedGlyph
	Run    TextRun
	Clip   *GeometryPath
	Matrix Matrix
}

// glyphOutlineKey 按字体、字形编号与伪粗体状态区分单位EM空间字形轮廓
type glyphOutlineKey struct {
	digest [32]byte
	font   *PreparedFont
	glyph  uint16
	bold   bool
}

// directGlyphRun 保存直录模式下可直接提交给gfxgo.Recorder.DrawGlyphRun的字形片段、裁剪与可选同步TextRun
type directGlyphRun struct {
	run         gfxgo.GlyphRun
	clip        *GeometryPath
	clipRect    Box
	hasClipRect bool
	textRun     TextRun
}

// resolvedClip 保存值类型轴对齐矩形裁剪快轨或复杂路径裁剪，避免常规Boundary裁剪分配GeometryPath
type resolvedClip struct {
	rect    Box
	hasRect bool
	empty   bool
	path    *GeometryPath
}

// renderObjectMatrix 统一边界、局部变换与父变换的组合顺序
// 入参: boundary 对象边界, local 局部矩阵, state 继承状态
// 返回: Matrix 页面矩阵, Matrix 不含边界平移的组合矩阵
func renderObjectMatrix(boundary string, local Matrix, state RenderState) (Matrix, Matrix) {
	box, _ := ParseBox(boundary)
	linear := local
	if state.Parent != nil {
		linear = state.Parent.Multiply(local)
	}
	matrix := TranslationMatrix(box.X, box.Y).Multiply(linear)
	if state.BoundaryInCTM && state.Parent != nil {
		matrix = state.Parent.Multiply(TranslationMatrix(box.X, box.Y)).Multiply(local)
	}
	return matrix, linear
}

// textObjectSameColorStroke 判断文本对象是否已使用同色纯色填充与描边以模拟加粗
// 入参: r 渲染器, object 文本对象
// 返回: bool 是否为同色描边加粗文本
func textObjectSameColorStroke(r *Renderer, object TextObject) bool {
	if object.Stroke == nil || !*object.Stroke || object.Fill != nil && !*object.Fill {
		return false
	}
	if object.FillColor == nil || object.StrokeColor == nil {
		return false
	}
	if pdfSameSolidOFDColor(object.FillColor, (*FillColor)(object.StrokeColor)) {
		return true
	}
	fp, err1 := r.ResolvePaint(object.FillColor)
	sp, err2 := r.ResolvePaint((*FillColor)(object.StrokeColor))
	if err1 != nil || err2 != nil || fp.Kind != PaintSolid || sp.Kind != PaintSolid || fp.Color.A == 0 || sp.Color.A == 0 {
		return false
	}
	diff := func(a, b uint8) uint8 {
		if a >= b {
			return a - b
		}
		return b - a
	}
	return diff(fp.Color.R, sp.Color.R) <= 1 && diff(fp.Color.G, sp.Color.G) <= 1 && diff(fp.Color.B, sp.Color.B) <= 1 && diff(fp.Color.A, sp.Color.A) <= 1
}

// asSFNTFontMetrics 识别内置只读并发安全的SFNT字体度量实现
// 入参: metrics 字体度量接口
// 返回: sfntFontMetrics 内置字体度量值, bool 是否匹配
func asSFNTFontMetrics(metrics FontMetrics) (sfntFontMetrics, bool) {
	switch m := metrics.(type) {
	case sfntFontMetrics:
		return m, m.SFNT != nil
	case *sfntFontMetrics:
		if m != nil && m.SFNT != nil {
			return *m, true
		}
	}
	return sfntFontMetrics{}, false
}

// directGlyphFontID 根据字体SHA-256摘要与伪粗体状态生成稳定的非零字形缓存字体编号
// 入参: digest 字体数据SHA-256摘要, bold 是否伪粗体
// 返回: uint64 字体缓存编号, uint32 字形标志位
func directGlyphFontID(digest [32]byte, bold bool) (uint64, uint32) {
	id := binary.LittleEndian.Uint64(digest[0:8]) ^ binary.LittleEndian.Uint64(digest[8:16]) ^ binary.LittleEndian.Uint64(digest[16:24]) ^ binary.LittleEndian.Uint64(digest[24:32])
	var flags uint32
	if bold {
		flags = 1
	}
	if id == 0 {
		id = 1
	}
	return id, flags
}

// preparedFontStyleFlags 读取已准备字体的OpenType表以判定字库本身是否为粗体或斜体
// 入参: prepared 已准备字体, metrics 字体度量
// 返回: bool 字体本身是否为粗体, bool 字体本身是否为斜体
func preparedFontStyleFlags(prepared *PreparedFont, metrics FontMetrics) (bool, bool) {
	if sfnt, ok := asSFNTFontMetrics(metrics); ok {
		return sfnt.styleFlags()
	}
	if !prepared.available() {
		return false, false
	}
	data, err := prepared.materializeData()
	if err != nil || len(data) == 0 {
		return false, false
	}
	tables, err := basefont.FileTables(data, 0)
	if err != nil {
		return false, false
	}
	return sfntTableStyleFlags(tables)
}

// preparedFontBold 读取已准备字体的OpenType表以判定字库本身是否为粗体
// 入参: prepared 已准备字体, metrics 字体度量
// 返回: bool 字体本身是否为粗体
func preparedFontBold(prepared *PreparedFont, metrics FontMetrics) bool {
	bold, _ := preparedFontStyleFlags(prepared, metrics)
	return bold
}

// preparedFontItalic 读取已准备字体的OpenType表以判定字库本身是否为斜体
// 入参: prepared 已准备字体, metrics 字体度量
// 返回: bool 字体本身是否为斜体
func preparedFontItalic(prepared *PreparedFont, metrics FontMetrics) bool {
	_, italic := preparedFontStyleFlags(prepared, metrics)
	return italic
}

// directGlyphOutlineFunc 构造不捕获Renderer的线程安全EM空间字形轮廓回调供gfxgo字形缓存零拷贝复用
// 入参: sfnt 内置SFNT字体度量, digest 字体摘要, bold 是否伪粗体, outlines 共享分片字形轮廓缓存
// 返回: gfxgo.GlyphOutlineFunc 局部EM轮廓回调
func directGlyphOutlineFunc(sfnt sfntFontMetrics, digest [32]byte, bold bool, outlines *shardedGlyphOutlineCache) gfxgo.GlyphOutlineFunc {
	return func(gid uint32) (gfxgo.Path, bool) {
		if gid > math.MaxUint16 {
			return gfxgo.Path{}, false
		}
		g16 := uint16(gid)
		key := glyphOutlineKey{digest: digest, glyph: g16, bold: bold}
		if outlines != nil {
			if entry, ok := outlines.getEntry(key); ok {
				return entry.gfxOutline()
			}
		}
		var path GeometryPath
		var err error
		if bold {
			baseKey := glyphOutlineKey{digest: digest, glyph: g16}
			hasBase := false
			if outlines != nil {
				if base, ok := outlines.get(baseKey); ok {
					path = base
					hasBase = true
				}
			}
			if !hasBase {
				path, err = sfnt.GlyphOutline(g16, 1.0)
				if err != nil {
					return gfxgo.Path{}, false
				}
				if outlines != nil {
					outlines.put(baseKey, path, len(path)*96+128)
				}
			}
			if len(path) > 0 {
				path, err = gfxBoldGlyphPath(path, 0.04)
				if err != nil {
					return gfxgo.Path{}, false
				}
			}
		} else {
			path, err = sfnt.GlyphOutline(g16, 1.0)
			if err != nil {
				return gfxgo.Path{}, false
			}
		}
		if outlines != nil {
			entry := outlines.put(key, path, len(path)*96+128)
			return entry.gfxOutline()
		}
		if len(path) == 0 {
			return gfxgo.Path{}, false
		}
		p, err := geometryPathToGfxPath(nil, geometryClose(path))
		return p, err == nil && !p.Empty()
	}
}

// transformGlyphInto 将不含椭圆弧的字形轮廓原地变换写入预分配切片，减少逐字堆分配
// 入参: dst 预分配目标切片, path 原始字形轮廓, m 仿射变换矩阵
// 返回: GeometryPath 变换后的轮廓, bool 是否完成原地变换
func transformGlyphInto(dst []GeometrySegment, path GeometryPath, m Matrix) (GeometryPath, bool) {
	if len(path) == 0 {
		return nil, true
	}
	for i, s := range path {
		switch s.Verb {
		case GeometryMove, GeometryLine:
			ex, ey := m.Transform(s.End.X, s.End.Y)
			dst[i] = GeometrySegment{Verb: s.Verb, End: Point{X: ex, Y: ey}}
		case GeometryQuad:
			c1x, c1y := m.Transform(s.Control1.X, s.Control1.Y)
			ex, ey := m.Transform(s.End.X, s.End.Y)
			dst[i] = GeometrySegment{Verb: GeometryQuad, Control1: Point{X: c1x, Y: c1y}, End: Point{X: ex, Y: ey}}
		case GeometryCubic:
			c1x, c1y := m.Transform(s.Control1.X, s.Control1.Y)
			c2x, c2y := m.Transform(s.Control2.X, s.Control2.Y)
			ex, ey := m.Transform(s.End.X, s.End.Y)
			dst[i] = GeometrySegment{Verb: GeometryCubic, Control1: Point{X: c1x, Y: c1y}, Control2: Point{X: c2x, Y: c2y}, End: Point{X: ex, Y: ey}}
		case GeometryClose:
			ex, ey := m.Transform(s.End.X, s.End.Y)
			dst[i] = GeometrySegment{Verb: GeometryClose, End: Point{X: ex, Y: ey}}
		default:
			return nil, false
		}
	}
	return GeometryPath(dst[:len(path):len(path)]), true
}

// clipConvQuadByRect 使用栈上Sutherland-Hodgman精确裁剪凸四边形与轴对齐矩形并返回交集顶点
// 入参: quad 四个顶点, rect 裁剪矩形
// 返回: [8]Point 交集顶点缓冲, int 有效顶点数
func clipConvQuadByRect(quad [4]Point, rect Box) ([8]Point, int) {
	var bufA, bufB [8]Point
	copy(bufA[:4], quad[:])
	n := 4
	rx0, ry0, rx1, ry1 := rect.X, rect.Y, rect.X+rect.W, rect.Y+rect.H
	clipEdge := func(src *[8]Point, count int, dst *[8]Point, side int) int {
		if count == 0 {
			return 0
		}
		out := 0
		prev := src[count-1]
		inside := func(p Point) bool {
			switch side {
			case 0:
				return p.X >= rx0
			case 1:
				return p.X <= rx1
			case 2:
				return p.Y >= ry0
			default:
				return p.Y <= ry1
			}
		}
		intersect := func(a, b Point) Point {
			switch side {
			case 0:
				t := (rx0 - a.X) / (b.X - a.X)
				return Point{X: rx0, Y: a.Y + t*(b.Y-a.Y)}
			case 1:
				t := (rx1 - a.X) / (b.X - a.X)
				return Point{X: rx1, Y: a.Y + t*(b.Y-a.Y)}
			case 2:
				t := (ry0 - a.Y) / (b.Y - a.Y)
				return Point{X: a.X + t*(b.X-a.X), Y: ry0}
			default:
				t := (ry1 - a.Y) / (b.Y - a.Y)
				return Point{X: a.X + t*(b.X-a.X), Y: ry1}
			}
		}
		prevIn := inside(prev)
		for i := range count {
			cur := src[i]
			curIn := inside(cur)
			if curIn {
				if !prevIn {
					dst[out] = intersect(prev, cur)
					out++
				}
				dst[out] = cur
				out++
			} else if prevIn {
				dst[out] = intersect(prev, cur)
				out++
			}
			prev, prevIn = cur, curIn
		}
		return out
	}
	n = clipEdge(&bufA, n, &bufB, 0)
	n = clipEdge(&bufB, n, &bufA, 1)
	n = clipEdge(&bufA, n, &bufB, 2)
	n = clipEdge(&bufB, n, &bufA, 3)
	return bufA, n
}

// filterPlaceholderRunes 剔除无Unicode映射字形注入的U+00A4伪占位字符并生成字符索引重映射表
// 入参: rawText 原始拼接文本, object 文字对象, cursor 有序字形变换游标, metrics 字体度量，可为nil
// 返回: string 过滤后的纯文本, []int 字符索引重映射表, bool 是否发生过滤
func filterPlaceholderRunes(rawText string, object TextObject, cursor textGlyphTransformCursor, metrics FontMetrics) (string, []int, bool) {
	if !strings.ContainsRune(rawText, '\u00a4') {
		return rawText, nil, false
	}
	hasMetrics := metrics != nil
	var currencyGID uint16
	if hasMetrics {
		currencyGID = metrics.GlyphIndex('\u00a4')
	}
	entries := cursor.entries
	isPlaceholder := func(codePos int) bool {
		for _, tr := range entries {
			if tr.CodePosition > codePos {
				break
			}
			count := tr.CodeCount
			if count <= 0 {
				count = 1
			}
			if codePos >= tr.CodePosition && codePos < tr.CodePosition+count {
				if !hasMetrics || currencyGID == 0 {
					return true
				}
				return len(tr.Glyphs) != 1 || tr.Glyphs[0].GlyphID != int(currencyGID)
			}
		}
		return hasMetrics && currencyGID == 0
	}
	lines := newTextLineScanner(object)
	rawRunes := []rune(rawText)
	remap := make([]int, len(rawRunes)+1)
	var b strings.Builder
	b.Grow(len(rawText))
	rawIdx, outIdx, codeOffset := 0, 0, 0
	hasNonBreak := false
	for _, code := range object.TextCode {
		if lines.next(code) {
			if rawIdx < len(rawRunes) {
				remap[rawIdx] = outIdx
				b.WriteByte('\n')
				rawIdx++
				outIdx++
			}
		}
		if code.Index != "" {
			if rawIdx < len(rawRunes) {
				remap[rawIdx] = outIdx
				b.WriteRune('\uFFFC')
				rawIdx++
				outIdx++
				hasNonBreak = true
			}
			codeOffset += len(textCodeRunes(code.Value))
			continue
		}
		runes := textCodeRunes(code.Value)
		for i, ch := range runes {
			if rawIdx >= len(rawRunes) {
				break
			}
			remap[rawIdx] = outIdx
			if ch == '\u00a4' && isPlaceholder(codeOffset+i) {
				rawIdx++
				continue
			}
			b.WriteRune(ch)
			rawIdx++
			outIdx++
			if ch != '\n' {
				hasNonBreak = true
			}
		}
		codeOffset += len(runes)
	}
	for rawIdx < len(rawRunes) {
		remap[rawIdx] = outIdx
		ch := rawRunes[rawIdx]
		b.WriteRune(ch)
		rawIdx++
		outIdx++
		if ch != '\n' {
			hasNonBreak = true
		}
	}
	remap[len(rawRunes)] = outIdx
	if outIdx == len(rawRunes) {
		return rawText, nil, false
	}
	if !hasNonBreak {
		clear(remap)
		return "", remap, true
	}
	return b.String(), remap, true
}

// boxHasNonPositiveSize 零分配快检OFD Boundary矩形宽高是否非正，非标准格式时回退ParseBox判定
// 入参: boundary 矩形边界属性字符串
// 返回: bool 是否合法且宽或高小于等于0
func boxHasNonPositiveSize(boundary string) bool {
	end := len(boundary)
	for end > 0 && (boundary[end-1] == ' ' || boundary[end-1] == '\t' || boundary[end-1] == '\r' || boundary[end-1] == '\n') {
		end--
	}
	if end == 0 {
		return false
	}
	hStart := end
	for hStart > 0 && boundary[hStart-1] != ' ' && boundary[hStart-1] != '\t' && boundary[hStart-1] != '\r' && boundary[hStart-1] != '\n' {
		hStart--
	}
	hStr := boundary[hStart:end]
	wEnd := hStart
	for wEnd > 0 && (boundary[wEnd-1] == ' ' || boundary[wEnd-1] == '\t' || boundary[wEnd-1] == '\r' || boundary[wEnd-1] == '\n') {
		wEnd--
	}
	if wEnd == 0 {
		return false
	}
	wStart := wEnd
	for wStart > 0 && boundary[wStart-1] != ' ' && boundary[wStart-1] != '\t' && boundary[wStart-1] != '\r' && boundary[wStart-1] != '\n' {
		wStart--
	}
	wStr := boundary[wStart:wEnd]
	isSimplePositive := func(s string) bool {
		if len(s) == 0 {
			return false
		}
		hasNonZero := false
		seenDot := false
		for i := range len(s) {
			c := s[i]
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
	if isSimplePositive(wStr) && isSimplePositive(hStr) {
		return false
	}
	box, err := ParseBox(boundary)
	return err == nil && (box.W <= 0 || box.H <= 0)
}

// transformAndMeasureGlyphBox 复用暂存切片变换字形轮廓并按需计算裁剪后的精确边界
// 入参: geometry 几何后端, path 字形轮廓, transform 目标仿射矩阵, clip 可选裁剪路径, needClip 是否执行几何裁剪, scratch 复用段切片指针
// 返回: Box 变换及裁剪后的边界, error 变换或裁剪错误
func transformAndMeasureGlyphBox(geometry GeometryBackend, path GeometryPath, transform Matrix, clip *GeometryPath, needClip bool, scratch *[]GeometrySegment) (Box, error) {
	if cap(*scratch) < len(path) {
		*scratch = make([]GeometrySegment, len(path))
	}
	placed, ok := transformGlyphInto((*scratch)[:len(path)], path, transform)
	if !ok {
		var err error
		placed, err = geometry.Transform(path, transform)
		if err != nil {
			return Box{}, err
		}
	}
	if needClip {
		return clipGeometryBounds(geometry, placed, clip)
	}
	return placed.Bounds()
}

// appendTextCodeRunes 将OFD文本编码解码为Unicode字符并追加至目标缓冲，常规短文本零堆分配
// 入参: dst 目标字符缓冲, value 文本编码内容
// 返回: []rune 解码后字符切片
func appendTextCodeRunes(dst []rune, value string) []rune {
	if !strings.ContainsAny(value, "\r\n\\") {
		for i := 0; i < len(value); {
			if b := value[i]; b < utf8.RuneSelf {
				dst = append(dst, rune(b))
				i++
				continue
			}
			ch, sz := utf8.DecodeRuneInString(value[i:])
			dst = append(dst, ch)
			i += sz
		}
		return dst
	}
	forEachTextCodeRune(value, func(ch rune) {
		dst = append(dst, ch)
	})
	return dst
}

// cachedSFNTGlyphIndex 通过渲染器内512槽固定直映快表加速sfnt.GlyphIndex查找，未命中无缝回退完整cmap查找
// 入参: sfnt 内置SFNT字体度量, ch Unicode码点
// 返回: uint16 字形编号
func (r *Renderer) cachedSFNTGlyphIndex(sfnt sfntFontMetrics, ch rune) uint16 {
	raw := sfnt.SFNT
	if raw == nil {
		return sfnt.GlyphIndex(ch)
	}
	cache := r.glyphIdxCache
	if cache == nil {
		cache = new([512]rendererGlyphIndexSlot)
		r.glyphIdxCache = cache
	}
	idx := (uint32(ch)*2654435761 ^ uint32(raw.NumGlyphs())*2246822519) & 511
	slot := &cache[idx]
	if slot.sfnt == raw && slot.ch == ch {
		return slot.gid
	}
	gid := sfnt.GlyphIndex(ch)
	slot.sfnt = raw
	slot.ch = ch
	slot.gid = gid
	return gid
}

// prepareDirectGlyphRun 为直录模式下的实色文字快速构建gfxgo.GlyphRun，按需同步采集文本与选区并跳过冗余Boundary矩形裁剪
// 入参: object 文字对象, state 继承状态, needText 是否同步采集页面文本与字框
// 返回: directGlyphRun 定位字形片段, bool 是否命中直录字形缓存通道, error 字体或几何错误
func (r *Renderer) prepareDirectGlyphRun(object TextObject, state RenderState, needText bool) (directGlyphRun, bool, error) {
	if state.Hidden || object.Visible != nil && !*object.Visible {
		return directGlyphRun{}, true, nil
	}
	if state.clipEmpty() {
		return directGlyphRun{}, true, nil
	}
	var geometry GeometryBackend
	if needText {
		var err error
		geometry, err = r.Geometry()
		if err != nil {
			return directGlyphRun{}, false, err
		}
		switch geometry.(type) {
		case DefaultBackend, *DefaultBackend:
		default:
			return directGlyphRun{}, false, nil
		}
	}
	size := object.Size
	if !finite(size) || size <= 0 {
		size = 3.5
	}
	local := NewMatrix(object.CTM)
	matrix, linear := renderObjectMatrix(object.Boundary, local, state)
	rc, err := r.resolveObjectClip(object.Clips, object.Boundary, local, state)
	if err != nil {
		return directGlyphRun{}, false, err
	}
	if rc.empty {
		return directGlyphRun{}, true, nil
	}
	horizontal := object.HScale
	if !finite(horizontal) || horizontal <= 0 {
		horizontal = 1
	}
	id := object.Font
	prepared, err := r.prepareFontNative(id)
	if err != nil {
		return directGlyphRun{}, false, err
	}
	if !prepared.available() {
		if needText {
			return directGlyphRun{}, false, nil
		}
		return directGlyphRun{}, true, nil
	}
	metrics, err := r.preparedMetricsLazy(prepared)
	if err != nil {
		return directGlyphRun{}, false, err
	}
	sfnt, ok := asSFNTFontMetrics(metrics)
	if !ok || prepared.digest == ([32]byte{}) {
		return directGlyphRun{}, false, nil
	}
	weight := object.Weight
	italic := object.Italic
	bold := weight >= 600 && !textObjectSameColorStroke(r, object)
	if definition := r.fontDefinition(id); definition != nil {
		if bold && basefont.NoSyntheticBold(definition.FontName, definition.FamilyName) {
			bold = false
		}
		if definition.Bold {
			bold = true
		}
		if definition.Italic {
			italic = true
		}
	}
	if bold || italic {
		fontBold, fontItalic := sfnt.styleFlags()
		if bold && fontBold {
			bold = false
		}
		if italic && fontItalic {
			italic = false
		}
	}
	if needText && (bold || italic) {
		return directGlyphRun{}, false, nil
	}
	ascent, descent, _ := sfnt.VerticalMetrics()
	upem := max(float64(sfnt.UnitsPerEm()), 1)
	unit := size / upem
	object.TextCode = textCodeOrigins(object.TextCode, float64(ascent)*unit)
	trCursor, trEntries, trGlyphs := r.textObjectGlyphTransformCursorInto(id, object, r.trEntryBuf, r.trGlyphBuf)
	r.trEntryBuf = trEntries
	r.trGlyphBuf = trGlyphs
	var textRun TextRun
	var runeRemap []int
	var lines textLineScanner
	if needText {
		effectiveObj := object
		effectiveObj.Size = size
		rawText := effectiveObj.Text()
		filteredText, remap, _ := filterPlaceholderRunes(rawText, effectiveObj, trCursor, metrics)
		runeRemap = remap
		if filteredText != "" {
			textRun = TextRun{ID: object.ID, Text: filteredText, Boxes: make([]Box, utf8.RuneCountInString(filteredText))}
		}
		lines = newTextLineScanner(effectiveObj)
	}
	angle := float64(object.CharDirection) * math.Pi / 180
	rotate := Matrix{a: math.Cos(angle), b: math.Sin(angle), c: -math.Sin(angle), d: math.Cos(angle)}
	glyphMat := Matrix{a: linear.a, b: linear.b, c: linear.c, d: linear.d}.Multiply(rotate).Multiply(Matrix{a: horizontal, d: 1})
	if italic {
		glyphMat = glyphMat.Multiply(Matrix{a: 1, c: -0.3, d: 1})
	}
	fontMat := gfxgo.Affine(glyphMat.a*size, glyphMat.b*size, glyphMat.c*size, glyphMat.d*size, 0, 0)
	if !finite(fontMat[0]) || !finite(fontMat[1]) || !finite(fontMat[3]) || !finite(fontMat[4]) {
		return directGlyphRun{}, false, nil
	}
	clipRect := rc.rect
	clipIsRect := rc.hasRect
	allInsideBoundary := clipIsRect
	numGlyphs := sfnt.NumGlyphs()
	totalEst := 0
	for _, code := range object.TextCode {
		totalEst += len(code.Value)
	}
	items := r.directGlyphBuf[:0]
	if wantCap := min(totalEst, 256); cap(items) < wantCap {
		items = make([]gfxgo.GlyphItem, 0, wantCap)
	}
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	var scratchPlaced []GeometrySegment
	var glyphBuf [32]textGlyph
	codeOffset, textOffset := 0, 0
	for _, code := range object.TextCode {
		if needText && lines.next(code) {
			textOffset++
		}
		var idBuf [64]uint16
		var ids []uint16
		var spans [][2]int
		runeCount := 0
		if code.Index == "" && len(trCursor.entries) == 0 {
			ids = idBuf[:0]
			val := code.Value
			if !strings.ContainsAny(val, "\r\n\\") {
				for byteIdx := 0; byteIdx < len(val); {
					if b := val[byteIdx]; b < utf8.RuneSelf {
						ids = append(ids, r.cachedSFNTGlyphIndex(sfnt, rune(b)))
						byteIdx++
						continue
					}
					ch, sz := utf8.DecodeRuneInString(val[byteIdx:])
					ids = append(ids, r.cachedSFNTGlyphIndex(sfnt, ch))
					byteIdx += sz
				}
			} else {
				forEachTextCodeRune(val, func(ch rune) {
					ids = append(ids, r.cachedSFNTGlyphIndex(sfnt, ch))
				})
			}
			runeCount = len(ids)
		} else {
			var runeBuf [64]rune
			runes := appendTextCodeRunes(runeBuf[:0], code.Value)
			runeCount = len(runes)
			var glyphs []textGlyph
			if code.Index != "" {
				glyphs = r.parseIndexGlyphs(code.Index, id)
				if needText {
					spans = indexGlyphSpans(len(glyphs))
				}
			} else {
				glyphs = trCursor.glyphsInto(glyphBuf[:0], runes, codeOffset)
				if needText {
					spans = trCursor.spans(runes, codeOffset)
				}
			}
			if len(glyphs) <= len(idBuf) {
				ids = idBuf[:len(glyphs)]
			} else {
				ids = make([]uint16, len(glyphs))
			}
			for i, glyph := range glyphs {
				if glyph.GlyphID > math.MaxUint16 || glyph.GlyphID < 0 && glyph.Text == "" {
					return directGlyphRun{}, false, fmt.Errorf("invalid glyph index %d", glyph.GlyphID)
				}
				gid := uint16(glyph.GlyphID)
				if glyph.GlyphID < 0 {
					ch, _ := utf8.DecodeRuneInString(glyph.Text)
					gid = r.cachedSFNTGlyphIndex(sfnt, ch)
				}
				ids[i] = gid
			}
		}
		positioner := NewTextPositioner(code, object.ReadDirection)
		for i, gid := range ids {
			if i&63 == 0 && r.pageContext != nil {
				if err := r.pageContext.Err(); err != nil {
					return directGlyphRun{}, false, err
				}
			}
			if gid >= numGlyphs {
				return directGlyphRun{}, false, fmt.Errorf("invalid glyph or size")
			}
			origin := positioner.Next()
			x, y := matrix.Transform(origin.X, origin.Y)
			if !finite(x) || !finite(y) {
				return directGlyphRun{}, false, nil
			}
			if x < minX {
				minX = x
			}
			if x > maxX {
				maxX = x
			}
			if y < minY {
				minY = y
			}
			if y > maxY {
				maxY = y
			}
			items = append(items, gfxgo.GlyphItem{GID: uint32(gid), X: x, Y: y})
			if needText {
				shape, err := sfnt.GlyphBounds(gid, size)
				if err != nil {
					return directGlyphRun{}, false, err
				}
				hasShape := shape != (Box{})
				transform := Matrix{a: glyphMat.a, b: glyphMat.b, c: glyphMat.c, d: glyphMat.d, e: x, f: y}
				if allInsideBoundary && hasShape {
					checkShape := shape
					if bold {
						pad := size * 0.04
						checkShape = Box{X: shape.X - pad, Y: shape.Y - pad, W: shape.W + 2*pad, H: shape.H + 2*pad}
					}
					gbox := transform.TransformBox(checkShape)
					if gbox.X < clipRect.X || gbox.Y < clipRect.Y || gbox.X+gbox.W > clipRect.X+clipRect.W || gbox.Y+gbox.H > clipRect.Y+clipRect.H {
						allInsideBoundary = false
					}
				}
				width := float64(sfnt.GlyphAdvance(gid)) * unit
				bounds := Box{Y: -float64(ascent) * unit, W: width, H: (float64(ascent) + float64(descent)) * unit}
				if hasShape {
					bounds = unionTextBox(bounds, shape)
				}
				var box Box
				if hasShape {
					var pathErr error
					box, pathErr = r.resolveClippedGlyphBoxResolved(geometry, prepared, metrics, gid, size, nil, shape, transform, &rc, &scratchPlaced)
					if pathErr != nil {
						return directGlyphRun{}, false, pathErr
					}
				}
				spanStart, spanEnd := i, i+1
				if spans != nil {
					spanStart, spanEnd = spans[i][0], spans[i][1]
				}
				startIdx, endIdx := textOffset+spanStart, textOffset+spanEnd
				if runeRemap != nil {
					maxPos := len(runeRemap) - 1
					startIdx = runeRemap[min(startIdx, maxPos)]
					endIdx = runeRemap[min(endIdx, maxPos)]
				}
				if startIdx < endIdx {
					for j := startIdx; j < endIdx && j < len(textRun.Boxes); j++ {
						textRun.Boxes[j] = unionTextBox(textRun.Boxes[j], box)
					}
					if err := textRun.addGeometrySpanResolved(geometry, startIdx, endIdx, bounds, transform, &rc); err != nil {
						return directGlyphRun{}, false, err
					}
				}
			}
		}
		codeOffset += runeCount
		if needText {
			if code.Index == "" {
				textOffset += runeCount
			} else {
				textOffset++
			}
		}
	}
	if !needText && allInsideBoundary && len(items) > 0 {
		linearGlyph := Matrix{a: glyphMat.a, b: glyphMat.b, c: glyphMat.c, d: glyphMat.d}
		var boldPad float64
		if bold {
			boldPad = size * 0.04
		}
		globalShape, hasGlobal := sfnt.fontGlobalBounds(size)
		var globalBase Box
		needRefine := true
		if hasGlobal {
			if boldPad > 0 {
				globalShape = Box{X: globalShape.X - boldPad, Y: globalShape.Y - boldPad, W: globalShape.W + 2*boldPad, H: globalShape.H + 2*boldPad}
			}
			globalBase = linearGlyph.TransformBox(globalShape)
			if globalBase.X+minX >= clipRect.X && globalBase.Y+minY >= clipRect.Y && globalBase.X+globalBase.W+maxX <= clipRect.X+clipRect.W && globalBase.Y+globalBase.H+maxY <= clipRect.Y+clipRect.H {
				needRefine = false
			}
		}
		if needRefine {
			var releaseBatch func()
			for _, item := range items {
				if hasGlobal && globalBase.X+item.X >= clipRect.X && globalBase.Y+item.Y >= clipRect.Y && globalBase.X+globalBase.W+item.X <= clipRect.X+clipRect.W && globalBase.Y+globalBase.H+item.Y <= clipRect.Y+clipRect.H {
					continue
				}
				shape, ok, hit := sfnt.cachedFastGlyphBounds(uint16(item.GID), size)
				if !hit {
					if releaseBatch == nil {
						releaseBatch = sfnt.BeginGlyphBatch()
					}
					shape, ok = sfnt.fastGlyphBounds(uint16(item.GID), size)
				}
				if !ok {
					allInsideBoundary = false
					break
				}
				if shape == (Box{}) {
					continue
				}
				if boldPad > 0 {
					shape = Box{X: shape.X - boldPad, Y: shape.Y - boldPad, W: shape.W + 2*boldPad, H: shape.H + 2*boldPad}
				}
				gbox := Matrix{a: glyphMat.a, b: glyphMat.b, c: glyphMat.c, d: glyphMat.d, e: item.X, f: item.Y}.TransformBox(shape)
				if gbox.X < clipRect.X || gbox.Y < clipRect.Y || gbox.X+gbox.W > clipRect.X+clipRect.W || gbox.Y+gbox.H > clipRect.Y+clipRect.H {
					allInsideBoundary = false
					break
				}
			}
			if releaseBatch != nil {
				releaseBatch()
			}
		}
	}
	var resultClip *GeometryPath
	var resultClipRect Box
	hasClipRect := false
	if !allInsideBoundary {
		if rc.hasRect {
			resultClipRect = rc.rect
			hasClipRect = true
		} else {
			resultClip = rc.materialize()
		}
	}
	if len(items) == 0 {
		return directGlyphRun{clip: resultClip, clipRect: resultClipRect, hasClipRect: hasClipRect, textRun: textRun}, true, nil
	}
	asc := max(float64(ascent)*unit, size)
	desc := max(float64(descent)*unit, size*0.5)
	padBox := Matrix{a: glyphMat.a, b: glyphMat.b, c: glyphMat.c, d: glyphMat.d}.TransformBox(Box{
		X: -size * 1.5,
		Y: -asc * 1.5,
		W: size * 3.5,
		H: (asc + desc) * 1.5,
	})
	fontID, flags := directGlyphFontID(prepared.digest, bold)
	r.directGlyphBuf = items
	outlineKey := directGlyphOutlineCacheKey{fontID: fontID, bold: bold}
	outlineFn := r.directOutlineFuncs[outlineKey]
	if outlineFn == nil {
		outlineFn = directGlyphOutlineFunc(sfnt, prepared.digest, bold, r.glyphOutlines)
		if r.directOutlineFuncs == nil {
			r.directOutlineFuncs = make(map[directGlyphOutlineCacheKey]gfxgo.GlyphOutlineFunc, 8)
		}
		r.directOutlineFuncs[outlineKey] = outlineFn
	}
	bounds := gfxgo.Rect{
		Min: gfxgo.Pt(minX+padBox.X, minY+padBox.Y),
		Max: gfxgo.Pt(maxX+padBox.X+padBox.W, maxY+padBox.Y+padBox.H),
	}
	if bounds.Empty() {
		bounds = gfxgo.Rect{
			Min: gfxgo.Pt(minX-size, minY-size),
			Max: gfxgo.Pt(maxX+size, maxY+size),
		}
	}
	return directGlyphRun{
		run: gfxgo.GlyphRun{
			FontID:     fontID,
			Glyphs:     items,
			FontMatrix: fontMat,
			Rule:       gfxgo.FillNonZero,
			Flags:      flags,
			Bounds:     bounds,
			Outline:    outlineFn,
		},
		clip:        resultClip,
		clipRect:    resultClipRect,
		hasClipRect: hasClipRect,
		textRun:     textRun,
	}, true, nil
}

// PositionText 定位文字、字形与搜索范围，不依赖页面输出后端
// 入参: object 文字对象, state 继承状态
// 返回: *PositionedText 定位结果, error 字体或几何错误
func (r *Renderer) PositionText(object TextObject, state RenderState) (*PositionedText, error) {
	return r.positionText(object, state, textPosFull)
}

// positionText 提取原文，按需计算字形轮廓与搜索范围
// 入参: object 文字对象, state 继承状态, mode 定位模式
// 返回: *PositionedText 定位结果, error 字体或几何错误
func (r *Renderer) positionText(object TextObject, state RenderState, mode textPositionMode) (*PositionedText, error) {
	result := &PositionedText{}
	if state.Hidden || object.Visible != nil && !*object.Visible {
		return result, nil
	}
	if state.clipEmpty() {
		return result, nil
	}
	size := object.Size
	if !finite(size) || size <= 0 {
		size = 3.5
	}
	effectiveObj := object
	effectiveObj.Size = size
	if mode == textPosContentOnly {
		if object.Boundary != "" && boxHasNonPositiveSize(object.Boundary) {
			return result, nil
		}
		var metrics FontMetrics
		if len(object.TextCode) > 1 && object.ReadDirection == 0 && object.CharDirection == 0 {
			if object.TextCode[0].Y == "" {
				prepared, err := r.prepareFontNative(object.Font)
				if err != nil {
					return nil, err
				}
				if prepared.available() {
					metrics, err = r.preparedMetricsLazy(prepared)
					if err != nil {
						return nil, err
					}
					ascent, _, _ := metrics.VerticalMetrics()
					unit := size / float64(metrics.UnitsPerEm())
					effectiveObj.TextCode = textCodeOrigins(object.TextCode, float64(ascent)*unit)
				}
			} else {
				effectiveObj.TextCode = textCodeOrigins(object.TextCode, 0)
			}
		}
		rawText := effectiveObj.Text()
		if strings.ContainsRune(rawText, '\u00a4') {
			if metrics == nil {
				if prepared, err := r.prepareFontNative(object.Font); err == nil && prepared.available() {
					metrics, _ = r.preparedMetricsLazy(prepared)
				}
			}
			trCursor, trEntries, trGlyphs := r.textObjectGlyphTransformCursorInto(object.Font, effectiveObj, r.trEntryBuf, r.trGlyphBuf)
			r.trEntryBuf = trEntries
			r.trGlyphBuf = trGlyphs
			rawText, _, _ = filterPlaceholderRunes(rawText, effectiveObj, trCursor, metrics)
		}
		if rawText != "" {
			result.Run = TextRun{ID: object.ID, Text: rawText}
		}
		return result, nil
	}
	needMetrics := mode == textPosFull || mode == textPosMetricsOnly
	needGlyphs := mode == textPosFull || mode == textPosGlyphsOnly
	geometry, err := r.Geometry()
	if err != nil {
		return nil, err
	}
	local := NewMatrix(object.CTM)
	matrix, linear := renderObjectMatrix(object.Boundary, local, state)
	result.Matrix = matrix
	rc, err := r.resolveObjectClip(object.Clips, object.Boundary, local, state)
	if err != nil {
		return nil, err
	}
	if rc.empty {
		if mode != textPosMetricsOnly {
			result.Clip = new(GeometryPath)
		}
		return result, nil
	}
	if mode != textPosMetricsOnly {
		result.Clip = rc.materialize()
	}
	horizontal := object.HScale
	if !finite(horizontal) || horizontal <= 0 {
		horizontal = 1
	}
	id := object.Font
	prepared, err := r.prepareFontNative(id)
	if err != nil {
		return nil, err
	}
	if !prepared.available() {
		if mode != textPosGlyphsOnly {
			rawText := effectiveObj.Text()
			if strings.ContainsRune(rawText, '\u00a4') {
				trCursor, trEntries, trGlyphs := r.textObjectGlyphTransformCursorInto(id, effectiveObj, r.trEntryBuf, r.trGlyphBuf)
				r.trEntryBuf = trEntries
				r.trGlyphBuf = trGlyphs
				rawText, _, _ = filterPlaceholderRunes(rawText, effectiveObj, trCursor, nil)
			}
			if rawText != "" {
				result.Run = TextRun{ID: object.ID, Text: rawText}
				if needMetrics {
					result.Run.Boxes = make([]Box, utf8.RuneCountInString(rawText))
				}
			}
		}
		if !needMetrics || len(result.Run.Boxes) == 0 {
			return result, nil
		}
		box, _ := ParseBox(object.Boundary)
		boundary, _ := renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
		path, err := geometry.Transform(geometryRectangle(Box{W: box.W, H: box.H}), boundary)
		if err != nil {
			return nil, err
		}
		path, err = clipGeometry(geometry, path, rc.materialize())
		if err != nil {
			return nil, err
		}
		box, err = geometry.Bounds(path)
		if err != nil {
			return nil, err
		}
		for i := range result.Run.Boxes {
			result.Run.Boxes[i] = box
		}
		return result, nil
	}
	metrics, err := r.preparedMetrics(prepared)
	if err != nil {
		return nil, err
	}
	weight := object.Weight
	italic := object.Italic
	bold := weight >= 600 && !textObjectSameColorStroke(r, object)
	if definition := r.fontDefinition(id); definition != nil {
		if bold && basefont.NoSyntheticBold(definition.FontName, definition.FamilyName) {
			bold = false
		}
		if definition.Bold {
			bold = true
		}
		if definition.Italic {
			italic = true
		}
	}
	if bold || italic {
		fontBold, fontItalic := preparedFontStyleFlags(prepared, metrics)
		if fontBold {
			bold = false
		}
		if fontItalic {
			italic = false
		}
	}
	ascent, descent, _ := metrics.VerticalMetrics()
	unit := size / float64(metrics.UnitsPerEm())
	object.TextCode = textCodeOrigins(object.TextCode, float64(ascent)*unit)
	effectiveObj.TextCode = object.TextCode
	trCursor, trEntries, trGlyphs := r.textObjectGlyphTransformCursorInto(id, object, r.trEntryBuf, r.trGlyphBuf)
	r.trEntryBuf = trEntries
	r.trGlyphBuf = trGlyphs
	var runeRemap []int
	if mode != textPosGlyphsOnly {
		rawText := effectiveObj.Text()
		filteredText, remap, _ := filterPlaceholderRunes(rawText, effectiveObj, trCursor, metrics)
		runeRemap = remap
		if filteredText != "" {
			result.Run = TextRun{ID: object.ID, Text: filteredText}
			if needMetrics {
				result.Run.Boxes = make([]Box, utf8.RuneCountInString(filteredText))
			}
		}
	}
	var isDefaultGeom bool
	switch geometry.(type) {
	case DefaultBackend, *DefaultBackend:
		isDefaultGeom = true
	}
	codeOffset, textOffset := 0, 0
	angle := float64(object.CharDirection) * math.Pi / 180
	rotate := Matrix{a: math.Cos(angle), b: math.Sin(angle), c: -math.Sin(angle), d: math.Cos(angle)}
	glyphLinear := Matrix{a: linear.a, b: linear.b, c: linear.c, d: linear.d}.Multiply(rotate)
	glyphMat := glyphLinear.Multiply(Matrix{a: horizontal, d: 1})
	inlineItalic := italic && !needMetrics && isDefaultGeom
	if inlineItalic {
		glyphMat = glyphMat.Multiply(Matrix{a: 1, c: -0.3, d: 1})
	}
	var lines textLineScanner
	if needMetrics {
		lines = newTextLineScanner(effectiveObj)
	}
	clipEmpty := rc.empty
	var glyphBoundsProvider FontGlyphBounds
	if isDefaultGeom && !bold && !italic {
		glyphBoundsProvider, _ = metrics.(FontGlyphBounds)
	}
	lazyOutlines := !needGlyphs && glyphBoundsProvider != nil
	var scratchPlaced []GeometrySegment
	var glyphBuf [32]textGlyph
	for _, code := range object.TextCode {
		if needMetrics && lines.next(code) {
			textOffset++
		}
		var idBuf [64]uint16
		var ids []uint16
		var spans [][2]int
		runeCount := 0
		if code.Index == "" && len(trCursor.entries) == 0 {
			ids = idBuf[:0]
			val := code.Value
			if !strings.ContainsAny(val, "\r\n\\") {
				for byteIdx := 0; byteIdx < len(val); {
					if b := val[byteIdx]; b < utf8.RuneSelf {
						ids = append(ids, metrics.GlyphIndex(rune(b)))
						byteIdx++
						continue
					}
					ch, sz := utf8.DecodeRuneInString(val[byteIdx:])
					ids = append(ids, metrics.GlyphIndex(ch))
					byteIdx += sz
				}
			} else {
				forEachTextCodeRune(val, func(ch rune) {
					ids = append(ids, metrics.GlyphIndex(ch))
				})
			}
			runeCount = len(ids)
		} else {
			var runeBuf [64]rune
			runes := appendTextCodeRunes(runeBuf[:0], code.Value)
			runeCount = len(runes)
			var glyphs []textGlyph
			if code.Index != "" {
				glyphs = r.parseIndexGlyphs(code.Index, id)
				if needMetrics {
					spans = indexGlyphSpans(len(glyphs))
				}
			} else {
				glyphs = trCursor.glyphsInto(glyphBuf[:0], runes, codeOffset)
				if needMetrics {
					spans = trCursor.spans(runes, codeOffset)
				}
			}
			if len(glyphs) <= len(idBuf) {
				ids = idBuf[:len(glyphs)]
			} else {
				ids = make([]uint16, len(glyphs))
			}
			for i, glyph := range glyphs {
				if glyph.GlyphID > math.MaxUint16 || glyph.GlyphID < 0 && glyph.Text == "" {
					return nil, fmt.Errorf("invalid glyph index %d", glyph.GlyphID)
				}
				gid := uint16(glyph.GlyphID)
				if glyph.GlyphID < 0 {
					ch, _ := utf8.DecodeRuneInString(glyph.Text)
					gid = metrics.GlyphIndex(ch)
				}
				ids[i] = gid
			}
		}
		var paths []GeometryPath
		if !lazyOutlines {
			paths, err = r.preparedOutlinesEM(prepared, metrics, ids, nil)
			if err != nil {
				return nil, err
			}
		}
		var segArena []GeometrySegment
		segOff := 0
		if needGlyphs {
			result.Glyphs = slices.Grow(result.Glyphs, len(ids))
			if isDefaultGeom && !bold && (!italic || inlineItalic) {
				totalSegs := 0
				for _, p := range paths {
					totalSegs += len(p)
				}
				if totalSegs > 0 {
					segArena = make([]GeometrySegment, totalSegs)
				}
			}
		}
		emLinear := glyphMat.Multiply(Matrix{a: size, d: size})
		positioner := NewTextPositioner(code, object.ReadDirection)
		for i, gid := range ids {
			if i%64 == 0 && r.pageContext != nil {
				if err := r.pageContext.Err(); err != nil {
					return nil, err
				}
			}
			origin := positioner.Next()
			x, y := matrix.Transform(origin.X, origin.Y)
			transform := Matrix{a: glyphMat.a, b: glyphMat.b, c: glyphMat.c, d: glyphMat.d, e: x, f: y}
			if lazyOutlines {
				shape, err := glyphBoundsProvider.GlyphBounds(gid, size)
				if err != nil {
					return nil, err
				}
				hasShape := shape != (Box{})
				width := float64(metrics.GlyphAdvance(gid)) * unit
				bounds := Box{Y: -float64(ascent) * unit, W: width, H: (float64(ascent) + float64(descent)) * unit}
				if hasShape {
					bounds = unionTextBox(bounds, shape)
				}
				var box Box
				if hasShape && !clipEmpty {
					var pathErr error
					box, pathErr = r.resolveClippedGlyphBoxResolved(geometry, prepared, metrics, gid, size, nil, shape, transform, &rc, &scratchPlaced)
					if pathErr != nil {
						return nil, pathErr
					}
				}
				spanStart, spanEnd := i, i+1
				if spans != nil {
					spanStart, spanEnd = spans[i][0], spans[i][1]
				}
				startIdx, endIdx := textOffset+spanStart, textOffset+spanEnd
				if runeRemap != nil {
					maxPos := len(runeRemap) - 1
					startIdx = runeRemap[min(startIdx, maxPos)]
					endIdx = runeRemap[min(endIdx, maxPos)]
				}
				if startIdx < endIdx {
					for j := startIdx; j < endIdx && j < len(result.Run.Boxes); j++ {
						result.Run.Boxes[j] = unionTextBox(result.Run.Boxes[j], box)
					}
					if err := result.Run.addGeometrySpanResolved(geometry, startIdx, endIdx, bounds, transform, &rc); err != nil {
						return nil, err
					}
				}
				continue
			}
			path := paths[i]
			pathScaled := false
			if bold && len(path) > 0 {
				if isDefaultGeom {
					path, err = r.preparedBoldOutlineEM(prepared, gid, path)
					if err != nil {
						return nil, err
					}
				} else {
					sizedPath, err := geometry.Transform(path, Matrix{a: size, d: size})
					if err != nil {
						return nil, err
					}
					outline, err := geometry.Stroke(sizedPath, StrokeOptions{Width: size * 0.04, Join: "Round", Cap: "Round"})
					if err != nil {
						return nil, err
					}
					path, err = geometry.Combine(sizedPath, outline, GeometryUnion)
					if err != nil {
						return nil, err
					}
					pathScaled = true
				}
			}
			if italic && !inlineItalic {
				path, err = geometry.Transform(path, Matrix{a: 1, c: -0.3, d: 1})
				if err != nil {
					return nil, err
				}
			}
			placeTransform := Matrix{a: emLinear.a, b: emLinear.b, c: emLinear.c, d: emLinear.d, e: x, f: y}
			if pathScaled {
				placeTransform = transform
			}
			if !needMetrics {
				var placed GeometryPath
				if segArena != nil && segOff+len(path) <= len(segArena) {
					var ok bool
					if placed, ok = transformGlyphInto(segArena[segOff:segOff+len(path)], path, placeTransform); ok {
						segOff += len(path)
					} else {
						placed, err = geometry.Transform(path, placeTransform)
					}
				} else {
					placed, err = geometry.Transform(path, placeTransform)
				}
				if err != nil {
					return nil, err
				}
				var fontPtr *PreparedFont
				if prepared.digest == ([32]byte{}) {
					fontPtr = prepared
				}
				var glyphFlags uint8
				if bold {
					glyphFlags |= 1
				}
				if italic && !inlineItalic {
					glyphFlags |= 2
				}
				result.Glyphs = append(result.Glyphs, PositionedGlyph{
					Path:       placed,
					fontDigest: prepared.digest,
					fontPtr:    fontPtr,
					glyphID:    gid,
					flags:      glyphFlags,
					size:       size,
					linear:     [4]float64{glyphMat.a, glyphMat.b, glyphMat.c, glyphMat.d},
					x:          x,
					y:          y,
				})
				continue
			}
			width := float64(metrics.GlyphAdvance(gid)) * unit
			bounds := Box{Y: -float64(ascent) * unit, W: width, H: (float64(ascent) + float64(descent)) * unit}
			var shape Box
			if len(path) > 0 {
				if glyphBoundsProvider != nil {
					shape, err = glyphBoundsProvider.GlyphBounds(gid, size)
				} else {
					shape, err = geometry.Bounds(path)
					if err == nil && !pathScaled {
						shape = Box{X: shape.X * size, Y: shape.Y * size, W: shape.W * size, H: shape.H * size}
					}
				}
				if err != nil {
					return nil, err
				}
				bounds = unionTextBox(bounds, shape)
			}
			var box Box
			var placed GeometryPath
			if !needGlyphs {
				if len(path) > 0 && !clipEmpty {
					if isDefaultGeom {
						box, err = r.resolveClippedGlyphBoxResolved(geometry, prepared, metrics, gid, size, path, shape, transform, &rc, &scratchPlaced)
						if err != nil {
							return nil, err
						}
					} else {
						placed, err = geometry.Transform(path, placeTransform)
						if err != nil {
							return nil, err
						}
						box, err = clipGeometryBounds(geometry, placed, rc.materialize())
						if err != nil {
							return nil, err
						}
					}
				}
			} else {
				if segArena != nil && segOff+len(path) <= len(segArena) {
					var ok bool
					if placed, ok = transformGlyphInto(segArena[segOff:segOff+len(path)], path, placeTransform); ok {
						segOff += len(path)
					} else {
						placed, err = geometry.Transform(path, placeTransform)
					}
				} else {
					placed, err = geometry.Transform(path, placeTransform)
				}
				if err != nil {
					return nil, err
				}
				box, err = clipGeometryBounds(geometry, placed, result.Clip)
				if err != nil {
					return nil, err
				}
			}
			spanStart, spanEnd := i, i+1
			if spans != nil {
				spanStart, spanEnd = spans[i][0], spans[i][1]
			}
			startIdx, endIdx := textOffset+spanStart, textOffset+spanEnd
			if runeRemap != nil {
				maxPos := len(runeRemap) - 1
				startIdx = runeRemap[min(startIdx, maxPos)]
				endIdx = runeRemap[min(endIdx, maxPos)]
			}
			if startIdx < endIdx {
				for j := startIdx; j < endIdx && j < len(result.Run.Boxes); j++ {
					result.Run.Boxes[j] = unionTextBox(result.Run.Boxes[j], box)
				}
				if err := result.Run.addGeometrySpanResolved(geometry, startIdx, endIdx, bounds, transform, &rc); err != nil {
					return nil, err
				}
			}
			if needGlyphs {
				var fontPtr *PreparedFont
				if prepared.digest == ([32]byte{}) {
					fontPtr = prepared
				}
				var glyphFlags uint8
				if bold {
					glyphFlags |= 1
				}
				if italic && !inlineItalic {
					glyphFlags |= 2
				}
				result.Glyphs = append(result.Glyphs, PositionedGlyph{
					Path:       placed,
					Start:      startIdx,
					End:        endIdx,
					fontDigest: prepared.digest,
					fontPtr:    fontPtr,
					glyphID:    gid,
					flags:      glyphFlags,
					size:       size,
					linear:     [4]float64{glyphMat.a, glyphMat.b, glyphMat.c, glyphMat.d},
					x:          x,
					y:          y,
				})
			}
		}
		codeOffset += runeCount
		if needMetrics {
			if code.Index == "" {
				textOffset += runeCount
			} else {
				textOffset++
			}
		}
	}
	return result, nil
}

// preparedMetrics 复用已包装字体的后端度量，不混用不同后端实例
// 入参: prepared 已包装字体
// 返回: FontMetrics 字体度量, error 字体解析错误
func (r *Renderer) preparedMetrics(prepared *PreparedFont) (FontMetrics, error) {
	if prepared != nil && prepared.lazyMetrics != nil {
		return prepared.lazyMetrics, nil
	}
	data, err := prepared.materializeData()
	if err != nil {
		return nil, err
	}
	if prepared.digest == ([32]byte{}) {
		prepared.digest = r.fontDigest(data)
	}
	key := prepared.digest
	return r.fontMetrics.load(r.pageContext, key, func() (FontMetrics, int, error) {
		metrics, err := openFontWithDigest(r.backendState.font(), data, key, true)
		return metrics, len(data) + 512, err
	})
}

// preparedOutlineEMSingle 按单字形编号查分片缓存并按需懒加载单位EM空间轮廓
// 入参: prepared 字体, metrics 度量, gid 字形编号
// 返回: GeometryPath 只读EM轮廓, error 能力或解析错误
func (r *Renderer) preparedOutlineEMSingle(prepared *PreparedFont, metrics FontMetrics, gid uint16) (GeometryPath, error) {
	key := glyphOutlineKey{digest: prepared.digest, glyph: gid}
	if key.digest == ([32]byte{}) {
		key.font = prepared
	}
	if path, ok := r.glyphOutlines.get(key); ok {
		return path, nil
	}
	var path GeometryPath
	var err error
	if provider, ok := metrics.(FontOutlines); ok {
		path, err = provider.GlyphOutline(gid, 1.0)
	} else if batch, ok := metrics.(FontOutlineBatch); ok {
		var paths []GeometryPath
		paths, err = batch.GlyphOutlines([]uint16{gid}, 1.0)
		if err == nil && len(paths) != 1 {
			return nil, fmt.Errorf("font outline batch returned %d paths for 1 glyph", len(paths))
		}
		if err == nil {
			path = paths[0]
		}
	} else {
		return nil, fmt.Errorf("font outlines: %w", ErrBackendUnavailable)
	}
	if err != nil {
		return nil, err
	}
	r.glyphOutlines.put(key, path, len(path)*96+128)
	return path, nil
}

// preparedBoldOutlineEM 从64分片缓存获取或按EM单位生成伪粗体字形轮廓
// 入参: prepared 字体, gid 字形编号, emPath 常规单位EM轮廓
// 返回: GeometryPath 伪粗体单位EM轮廓, error 几何错误
func (r *Renderer) preparedBoldOutlineEM(prepared *PreparedFont, gid uint16, emPath GeometryPath) (GeometryPath, error) {
	if len(emPath) == 0 {
		return nil, nil
	}
	boldKey := glyphOutlineKey{digest: prepared.digest, glyph: gid, bold: true}
	if boldKey.digest == ([32]byte{}) {
		boldKey.font = prepared
	}
	if cached, ok := r.glyphOutlines.get(boldKey); ok {
		return cached, nil
	}
	boldPath, err := gfxBoldGlyphPath(emPath, 0.04)
	if err != nil {
		return nil, err
	}
	r.glyphOutlines.put(boldKey, boldPath, len(boldPath)*96+128)
	return boldPath, nil
}

// resolveClippedGlyphBoxResolved 基于值类型矩形裁剪快轨计算字形精确边界，仅在发生截断时按需物化裁剪路径
// 入参: geometry 几何后端, prepared 已准备字体, metrics 字体度量, gid 字形编号, size 毫米字号, emPath 已有EM轮廓或nil触发惰性加载, shape 未变换字形边界, transform 目标变换矩阵, rc 已解析裁剪, scratch 复用段切片指针
// 返回: Box 最终字形边界, error 轮廓加载、变换或裁剪错误
func (r *Renderer) resolveClippedGlyphBoxResolved(geometry GeometryBackend, prepared *PreparedFont, metrics FontMetrics, gid uint16, size float64, emPath GeometryPath, shape Box, transform Matrix, rc *resolvedClip, scratch *[]GeometrySegment) (Box, error) {
	if rc == nil || rc.none() {
		return r.resolveClippedGlyphBox(geometry, prepared, metrics, gid, size, emPath, shape, transform, nil, false, Box{}, scratch)
	}
	if rc.empty {
		return Box{}, nil
	}
	tbox := transform.TransformBox(shape)
	if rc.hasRect && (tbox.X+tbox.W <= rc.rect.X || tbox.X >= rc.rect.X+rc.rect.W || tbox.Y+tbox.H <= rc.rect.Y || tbox.Y >= rc.rect.Y+rc.rect.H) {
		return Box{}, nil
	}
	insideClip := rc.hasRect && tbox.X >= rc.rect.X && tbox.Y >= rc.rect.Y && tbox.X+tbox.W <= rc.rect.X+rc.rect.W && tbox.Y+tbox.H <= rc.rect.Y+rc.rect.H
	if insideClip && transform.b == 0 && transform.c == 0 {
		return tbox, nil
	}
	if emPath == nil {
		var err error
		emPath, err = r.preparedOutlineEMSingle(prepared, metrics, gid)
		if err != nil {
			return Box{}, err
		}
	}
	if len(emPath) == 0 {
		return Box{}, nil
	}
	var clipPath *GeometryPath
	if !insideClip {
		clipPath = rc.materialize()
	}
	return transformAndMeasureGlyphBox(geometry, emPath, transform.Multiply(Matrix{a: size, d: size}), clipPath, !insideClip, scratch)
}

// resolveClippedGlyphBox 计算字形在裁剪与仿射变换下的精确边界，轴对齐且全在矩形裁剪内时跳过轮廓并在需要时惰性加载EM轮廓
// 入参: geometry 几何后端, prepared 已准备字体, metrics 字体度量, gid 字形编号, size 毫米字号, emPath 已有EM轮廓或nil触发惰性加载, shape 未变换字形边界, transform 目标变换矩阵, clip 可选裁剪路径, clipIsRect 裁剪是否为矩形, clipRect 矩形裁剪框, scratch 复用段切片指针
// 返回: Box 最终字形边界, error 轮廓加载、变换或裁剪错误
func (r *Renderer) resolveClippedGlyphBox(geometry GeometryBackend, prepared *PreparedFont, metrics FontMetrics, gid uint16, size float64, emPath GeometryPath, shape Box, transform Matrix, clip *GeometryPath, clipIsRect bool, clipRect Box, scratch *[]GeometrySegment) (Box, error) {
	tbox := transform.TransformBox(shape)
	if clipIsRect && (tbox.X+tbox.W <= clipRect.X || tbox.X >= clipRect.X+clipRect.W || tbox.Y+tbox.H <= clipRect.Y || tbox.Y >= clipRect.Y+clipRect.H) {
		return Box{}, nil
	}
	insideClip := clip == nil || (clipIsRect && tbox.X >= clipRect.X && tbox.Y >= clipRect.Y && tbox.X+tbox.W <= clipRect.X+clipRect.W && tbox.Y+tbox.H <= clipRect.Y+clipRect.H)
	if insideClip && transform.b == 0 && transform.c == 0 {
		return tbox, nil
	}
	if emPath == nil {
		var err error
		emPath, err = r.preparedOutlineEMSingle(prepared, metrics, gid)
		if err != nil {
			return Box{}, err
		}
	}
	if len(emPath) == 0 {
		return Box{}, nil
	}
	return transformAndMeasureGlyphBox(geometry, emPath, transform.Multiply(Matrix{a: size, d: size}), clip, !insideClip, scratch)
}

// preparedOutlines 按毫米字号提取字形轮廓，内部复用EM空间分片缓存并按字号缩放
// 入参: prepared 字体, metrics 度量, glyphs 字形编号, size 毫米字号
// 返回: []GeometryPath 同序只读轮廓, error 能力或解析错误
func (r *Renderer) preparedOutlines(prepared *PreparedFont, metrics FontMetrics, glyphs []uint16, size float64) ([]GeometryPath, error) {
	emPaths, err := r.preparedOutlinesEM(prepared, metrics, glyphs, nil)
	if err != nil {
		return nil, err
	}
	if size == 1.0 {
		return emPaths, nil
	}
	scaleMat := Matrix{a: size, d: size}
	scaled := make([]GeometryPath, len(emPaths))
	cache := make(map[uint16]GeometryPath, len(emPaths))
	for i, gid := range glyphs {
		if len(emPaths[i]) == 0 {
			continue
		}
		if p, ok := cache[gid]; ok {
			scaled[i] = p
			continue
		}
		dst := make([]GeometrySegment, len(emPaths[i]))
		p, ok := transformGlyphInto(dst, emPaths[i], scaleMat)
		if !ok {
			geometry, gErr := r.Geometry()
			if gErr != nil {
				return nil, gErr
			}
			p, gErr = geometry.Transform(emPaths[i], scaleMat)
			if gErr != nil {
				return nil, gErr
			}
		}
		cache[gid] = p
		scaled[i] = p
	}
	return scaled, nil
}

// preparedOutlinesEM 批量查询分片缓存并按需提取未命中的单位EM空间字形轮廓，支持复用输出切片
// 入参: prepared 字体, metrics 度量, glyphs 字形编号, dst 可选复用结果切片
// 返回: []GeometryPath 同序只读EM轮廓, error 能力或解析错误
func (r *Renderer) preparedOutlinesEM(prepared *PreparedFont, metrics FontMetrics, glyphs []uint16, dst []GeometryPath) ([]GeometryPath, error) {
	key := glyphOutlineKey{digest: prepared.digest}
	if key.digest == ([32]byte{}) {
		key.font = prepared
	}
	var result []GeometryPath
	if cap(dst) >= len(glyphs) {
		result = dst[:len(glyphs)]
		clear(result)
	} else {
		result = make([]GeometryPath, len(glyphs))
	}
	var indices []int
	var missing []uint16
	var unique map[uint16]int
	for i, glyph := range glyphs {
		if i%64 == 0 && r.pageContext != nil {
			if err := r.pageContext.Err(); err != nil {
				return nil, err
			}
		}
		key.glyph = glyph
		if path, ok := r.glyphOutlines.get(key); ok {
			result[i] = path
			continue
		}
		if indices == nil {
			indices = make([]int, len(glyphs))
			for j := range indices {
				indices[j] = -1
			}
			unique = make(map[uint16]int)
		}
		index, ok := unique[glyph]
		if !ok {
			index = len(missing)
			unique[glyph] = index
			missing = append(missing, glyph)
		}
		indices[i] = index
	}
	if len(missing) == 0 {
		return result, nil
	}
	var paths []GeometryPath
	if batch, ok := metrics.(FontOutlineBatch); ok {
		var err error
		paths, err = batch.GlyphOutlines(missing, 1.0)
		if err != nil {
			return nil, err
		}
		if len(paths) != len(missing) {
			return nil, fmt.Errorf("font outline batch returned %d paths for %d glyphs", len(paths), len(missing))
		}
	} else {
		provider, ok := metrics.(FontOutlines)
		if !ok {
			return nil, fmt.Errorf("font outlines: %w", ErrBackendUnavailable)
		}
		paths = make([]GeometryPath, len(missing))
		for i, glyph := range missing {
			if r.pageContext != nil {
				if err := r.pageContext.Err(); err != nil {
					return nil, err
				}
			}
			var err error
			paths[i], err = provider.GlyphOutline(glyph, 1.0)
			if err != nil {
				return nil, err
			}
		}
	}
	if r.pageContext != nil {
		if err := r.pageContext.Err(); err != nil {
			return nil, err
		}
	}
	var batchBuf [16]glyphOutlineBatchItem
	batchItems := batchBuf[:0]
	if len(paths) > len(batchBuf) {
		batchItems = make([]glyphOutlineBatchItem, 0, len(paths))
	}
	for i, path := range paths {
		key.glyph = missing[i]
		batchItems = append(batchItems, glyphOutlineBatchItem{key: key, path: path, cost: len(path)*96 + 128})
	}
	r.glyphOutlines.putBatch(batchItems)
	for i, index := range indices {
		if index >= 0 {
			result[i] = paths[index]
		}
	}
	return result, nil
}

// resolveObjectClip 合并对象外接矩形、显式裁剪和父裁剪，轴对齐矩形路径全程零GeometryPath分配
// 入参: clips 对象裁剪, boundary 边界, local 局部矩阵, state 继承状态
// 返回: resolvedClip 值类型或路径裁剪, error 几何错误
func (r *Renderer) resolveObjectClip(clips *Clips, boundary string, local Matrix, state RenderState) (resolvedClip, error) {
	if state.clipEmpty() {
		return resolvedClip{empty: true}, nil
	}
	var rc resolvedClip
	isDefault := r.isDefaultGeometry()
	if state.Clip != nil {
		rc.path = state.Clip
		if isDefault {
			if rect, ok := geometryRectangleBounds(*state.Clip); ok {
				rc.rect = rect
				rc.hasRect = true
			}
		}
	} else if state.HasClipRect {
		rc.rect = state.ClipRect
		rc.hasRect = true
	}
	if boundary != "" {
		box, err := ParseBox(boundary)
		if err != nil {
			return resolvedClip{}, err
		}
		if box.W <= 0 || box.H <= 0 {
			return resolvedClip{empty: true}, nil
		}
		matrix, _ := renderObjectMatrix(boundary, IdentityMatrix(), state)
		if isDefault && matrix.b == 0 && matrix.c == 0 && finite(matrix.a) && finite(matrix.d) && finite(matrix.e) && finite(matrix.f) && (rc.path == nil || rc.hasRect) {
			if matrix.a == 0 || matrix.d == 0 {
				return resolvedClip{empty: true}, nil
			}
			bRect := axisAlignedExtentBox(box.W, box.H, matrix)
			if rc.hasRect {
				inter, ok := intersectBox(rc.rect, bRect)
				if !ok {
					return resolvedClip{empty: true}, nil
				}
				rc = resolvedClip{rect: inter, hasRect: true}
			} else {
				rc = resolvedClip{rect: bRect, hasRect: true}
			}
		} else {
			clip, err := r.geometryExtentClip(box.W, box.H, matrix, rc.materialize())
			if err != nil {
				return resolvedClip{}, err
			}
			if clip != nil && len(*clip) == 0 {
				return resolvedClip{empty: true}, nil
			}
			rc = resolvedClip{path: clip}
			if isDefault && clip != nil {
				if rect, ok := geometryRectangleBounds(*clip); ok {
					rc.rect = rect
					rc.hasRect = true
				}
			}
		}
	}
	if clips == nil {
		return rc, nil
	}
	matrix, _ := renderObjectMatrix(boundary, local, state)
	if !clips.usesObjectMatrix() {
		matrix, _ = renderObjectMatrix(boundary, IdentityMatrix(), state)
	}
	geometry, err := r.Geometry()
	if err != nil {
		return resolvedClip{}, err
	}
	clip, err := geometry.Clip(r, clips, matrix, rc.materialize())
	if err != nil {
		return resolvedClip{}, err
	}
	if clip != nil && len(*clip) == 0 {
		return resolvedClip{empty: true}, nil
	}
	res := resolvedClip{path: clip}
	if isDefault && clip != nil {
		if rect, ok := geometryRectangleBounds(*clip); ok {
			res.rect = rect
			res.hasRect = true
		}
	}
	return res, nil
}

// objectGeometryClip 合并对象外接矩形、显式裁剪和父裁剪
// 入参: clips 对象裁剪, boundary 边界, local 局部矩阵, state 继承状态
// 返回: *GeometryPath 页面裁剪, error 几何错误
func (r *Renderer) objectGeometryClip(clips *Clips, boundary string, local Matrix, state RenderState) (*GeometryPath, error) {
	rc, err := r.resolveObjectClip(clips, boundary, local, state)
	if err != nil {
		return nil, err
	}
	return rc.materialize(), nil
}

// imageBorderClip 计算图像边框裁剪，保留父裁剪与显式Clips但豁免图像自身Boundary裁剪
// 入参: clips 对象裁剪, boundary 图像边界, local 局部矩阵, state 继承状态
// 返回: *GeometryPath 页面裁剪, error 几何错误
func (r *Renderer) imageBorderClip(clips *Clips, boundary string, local Matrix, state RenderState) (*GeometryPath, error) {
	parent := state.materializeClip()
	if clips == nil {
		return parent, nil
	}
	matrix, _ := renderObjectMatrix(boundary, local, state)
	if !clips.usesObjectMatrix() {
		matrix, _ = renderObjectMatrix(boundary, IdentityMatrix(), state)
	}
	geometry, err := r.Geometry()
	if err != nil {
		return nil, err
	}
	return geometry.Clip(r, clips, matrix, parent)
}

// none 判断是否存在任何有效裁剪限制
// 返回: bool 是否无裁剪
func (c *resolvedClip) none() bool {
	return c == nil || (!c.empty && !c.hasRect && c.path == nil)
}

// materialize 按需物化并缓存裁剪路径指针，空裁剪或已有路径时直接返回
// 返回: *GeometryPath 页面坐标裁剪路径
func (c *resolvedClip) materialize() *GeometryPath {
	if c == nil {
		return nil
	}
	if c.path != nil {
		return c.path
	}
	if c.empty {
		p := new(GeometryPath)
		c.path = p
		return p
	}
	if !c.hasRect {
		return nil
	}
	p := geometryRectangle(c.rect)
	c.path = &p
	return c.path
}

// addGeometrySpanResolved 以公共几何语义收集文字选择区域，矩形裁剪走零物化快轨
// 入参: geometry 几何后端, start 起始字符, end 结束字符, bounds 局部范围, matrix 页面变换, rc 已解析裁剪
// 返回: error 几何错误
func (run *TextRun) addGeometrySpanResolved(geometry GeometryBackend, start, end int, bounds Box, matrix Matrix, rc *resolvedClip) error {
	if rc == nil || rc.none() {
		return run.addGeometrySpan(geometry, start, end, bounds, matrix, nil)
	}
	if rc.empty {
		return nil
	}
	if !rc.hasRect {
		return run.addGeometrySpan(geometry, start, end, bounds, matrix, rc.materialize())
	}
	inverse, ok := matrix.Invert()
	if !ok || bounds.W <= 0 || bounds.H <= 0 {
		return nil
	}
	x0, y0 := matrix.Transform(bounds.X, bounds.Y)
	x1, y1 := matrix.Transform(bounds.X+bounds.W, bounds.Y)
	x2, y2 := matrix.Transform(bounds.X+bounds.W, bounds.Y+bounds.H)
	x3, y3 := matrix.Transform(bounds.X, bounds.Y+bounds.H)
	pts, count := clipConvQuadByRect([4]Point{{X: x0, Y: y0}, {X: x1, Y: y1}, {X: x2, Y: y2}, {X: x3, Y: y3}}, rc.rect)
	if count < 3 {
		return nil
	}
	area2 := 0.0
	for i := range count {
		j := (i + 1) % count
		area2 += pts[i].X*pts[j].Y - pts[j].X*pts[i].Y
	}
	if math.Abs(area2) <= 1e-12 {
		return nil
	}
	minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for i := range count {
		lx, ly := inverse.Transform(pts[i].X, pts[i].Y)
		if lx < minX {
			minX = lx
		}
		if lx > maxX {
			maxX = lx
		}
		if ly < minY {
			minY = ly
		}
		if ly > maxY {
			maxY = ly
		}
	}
	bounds = Box{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}
	if bounds.W < 0 || bounds.H <= 0 {
		return nil
	}
	matrix = matrix.Multiply(TranslationMatrix(bounds.X, bounds.Y)).Multiply(Matrix{a: bounds.W, d: bounds.H})
	if n := len(run.Spans); n > 0 && run.Spans[n-1].Start == start && run.Spans[n-1].End == end {
		previous := MatrixFromValues(run.Spans[n-1].Matrix)
		if prevInv, ok := previous.Invert(); ok {
			box := unionTextBox(Box{W: 1, H: 1}, prevInv.Multiply(matrix).TransformBox(Box{W: 1, H: 1}))
			matrix = previous.Multiply(TranslationMatrix(box.X, box.Y)).Multiply(Matrix{a: box.W, d: box.H})
		}
		run.Spans = run.Spans[:n-1]
	}
	run.Spans = append(run.Spans, TextSpan{Start: start, End: end, Matrix: matrix.Values()})
	return nil
}

// addGeometrySpan 以公共几何语义收集文字选择区域，保留旋转和斜切
// 入参: geometry 几何后端, start 起始字符, end 结束字符, bounds 局部范围, matrix 页面变换, clip 页面裁剪
// 返回: error 几何错误
func (run *TextRun) addGeometrySpan(geometry GeometryBackend, start, end int, bounds Box, matrix Matrix, clip *GeometryPath) error {
	inverse, ok := matrix.Invert()
	if !ok {
		return nil
	}
	if clip != nil {
		if len(*clip) == 0 {
			return nil
		}
		if rect, ok := geometryRectangleBounds(*clip); ok {
			if bounds.W <= 0 || bounds.H <= 0 {
				return nil
			}
			x0, y0 := matrix.Transform(bounds.X, bounds.Y)
			x1, y1 := matrix.Transform(bounds.X+bounds.W, bounds.Y)
			x2, y2 := matrix.Transform(bounds.X+bounds.W, bounds.Y+bounds.H)
			x3, y3 := matrix.Transform(bounds.X, bounds.Y+bounds.H)
			pts, count := clipConvQuadByRect([4]Point{{X: x0, Y: y0}, {X: x1, Y: y1}, {X: x2, Y: y2}, {X: x3, Y: y3}}, rect)
			if count < 3 {
				return nil
			}
			area2 := 0.0
			for i := range count {
				j := (i + 1) % count
				area2 += pts[i].X*pts[j].Y - pts[j].X*pts[i].Y
			}
			if math.Abs(area2) <= 1e-12 {
				return nil
			}
			minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
			for i := range count {
				lx, ly := inverse.Transform(pts[i].X, pts[i].Y)
				if lx < minX {
					minX = lx
				}
				if lx > maxX {
					maxX = lx
				}
				if ly < minY {
					minY = ly
				}
				if ly > maxY {
					maxY = ly
				}
			}
			bounds = Box{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}
		} else {
			path, err := geometry.Transform(geometryRectangle(bounds), matrix)
			if err != nil {
				return err
			}
			path, err = clipGeometry(geometry, path, clip)
			if err != nil {
				return err
			}
			if len(path) == 0 {
				return nil
			}
			path, err = geometry.Transform(path, inverse)
			if err != nil {
				return err
			}
			bounds, err = geometry.Bounds(path)
			if err != nil {
				return err
			}
		}
	}
	if bounds.W < 0 || bounds.H <= 0 {
		return nil
	}
	matrix = matrix.Multiply(TranslationMatrix(bounds.X, bounds.Y)).Multiply(Matrix{a: bounds.W, d: bounds.H})
	if n := len(run.Spans); n > 0 && run.Spans[n-1].Start == start && run.Spans[n-1].End == end {
		previous := MatrixFromValues(run.Spans[n-1].Matrix)
		if inverse, ok := previous.Invert(); ok {
			box := unionTextBox(Box{W: 1, H: 1}, inverse.Multiply(matrix).TransformBox(Box{W: 1, H: 1}))
			matrix = previous.Multiply(TranslationMatrix(box.X, box.Y)).Multiply(Matrix{a: box.W, d: box.H})
		}
		run.Spans = run.Spans[:n-1]
	}
	run.Spans = append(run.Spans, TextSpan{Start: start, End: end, Matrix: matrix.Values()})
	return nil
}
