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

package pdf

import (
	"bytes"
	"cmp"
	"image/color"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/pdfgo"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/unicode/norm"
)

// ContentResourceSink 为内容流构建器提供线程安全的全局PDF资源登记回调
type ContentResourceSink interface {
	FontResource(font *FontSource, vertical bool) (pdfgo.Name, pdfgo.Reference, *FontEntry)
	OpacityGS(alpha uint8) (pdfgo.Name, pdfgo.Reference)
	OpacityPairGS(fillAlpha, strokeAlpha uint8) (pdfgo.Name, pdfgo.Reference)
	StandardType1Font(baseFont string) (pdfgo.Name, pdfgo.Reference)
	ShadingPattern(paint gfxgo.Paint, m gfxgo.Matrix) (pdfgo.Name, pdfgo.Reference)
}

// PathStyle 描述PDF矢量路径的填充与描边参数（线宽与虚线单位均为毫米）
type PathStyle struct {
	Fill      gfxgo.Paint
	Stroke    gfxgo.Paint
	HasFill   bool
	HasStroke bool
	FillRule  gfxgo.FillRule
	Style     gfxgo.StrokeStyle
}

// TextGlyph 描述单个PDF文本输出字形及其设计单位步进增量
type TextGlyph struct {
	ID       uint16
	Text     string
	XAdvance int32
	YAdvance int32
	Vertical bool
}

// TextStrokeStyle 描述PDF原生文本渲染模式与描边样式，线宽与虚线单位均为毫米
type TextStrokeStyle struct {
	RenderMode  int
	FillAlpha   uint8
	HasFill     bool
	StrokeColor color.RGBA
	LineWidth   float64
	LineCap     gfxgo.LineCap
	LineJoin    gfxgo.LineJoin
	MiterLimit  float64
	DashOffset  float64
	Dashes      []float64
}

// ContentResources 记录单个页面或Form内容流实际引用的PDF资源集合
type ContentResources struct {
	Fonts      map[pdfgo.Name]pdfgo.Reference
	XObjects   map[pdfgo.Name]pdfgo.Reference
	ExtGStates map[pdfgo.Name]pdfgo.Reference
	Patterns   map[pdfgo.Name]pdfgo.Reference
}

// ContentBuilder 单遍构建PDF页面或Form内容流，直接完成文字合并、伪粗体、ActualText与矢量裁剪
type ContentBuilder struct {
	sink           ContentResourceSink
	buf            []byte
	resources      ContentResources
	state          contentGState
	inText         bool
	isolateNext    bool
	hasSavedState  bool
	savedState     contentGState
	spanStarts     []int
	localGlyphMaps map[*FontEntry]map[uint16]uint16
}

// contentGState 保存当前内容流的PDF图形状态缓存
type contentGState struct {
	alpha          uint8
	alphaValid     bool
	fillColor      color.RGBA
	fillValid      bool
	strokeColor    color.RGBA
	strokeValid    bool
	lineWidth      float64
	lineCap        int
	lineJoin       int
	miterLimit     float64
	dashes         []float64
	font           *FontSource
	fontEntry      *FontEntry
	fontSize       float64
	fontVertical   bool
	textPos        gfxgo.Matrix
	textDirty      bool
	textRenderMode int
}

// unknownGState 返回所有图形状态均未确定的初始状态，用于Form XObject或状态失效恢复
// 返回: contentGState 全未知图形状态
func unknownGState() contentGState {
	return contentGState{
		lineWidth:      -1,
		lineCap:        -1,
		lineJoin:       -1,
		miterLimit:     -1,
		textPos:        gfxgo.Identity(),
		textRenderMode: -1,
	}
}

// newContentBuilder 使用指定初始图形状态创建内容流构建器并写入毫米到点缩放矩阵
// 入参: sink 全局资源登记回调, state 初始图形状态
// 返回: *ContentBuilder 内容流构建器
func newContentBuilder(sink ContentResourceSink, state contentGState) *ContentBuilder {
	b := &ContentBuilder{
		sink:  sink,
		buf:   make([]byte, 0, 1024),
		state: state,
	}
	b.buf = appendCompactFloatBytes(b.buf, PtPerMM, 7)
	b.buf = append(b.buf, " 0 0 "...)
	b.buf = appendCompactFloatBytes(b.buf, PtPerMM, 7)
	b.buf = append(b.buf, " 0 0 cm"...)
	return b
}

// NewContentBuilder 创建页面内容流构建器并按ISO 32000-1页面默认值初始化图形状态
// 入参: sink 全局资源登记回调
// 返回: *ContentBuilder 内容流构建器
func NewContentBuilder(sink ContentResourceSink) *ContentBuilder {
	return newContentBuilder(sink, contentGState{
		alpha:          255,
		alphaValid:     true,
		fillColor:      color.RGBA{A: 255},
		fillValid:      true,
		strokeColor:    color.RGBA{A: 255},
		strokeValid:    true,
		lineWidth:      1,
		lineCap:        0,
		lineJoin:       0,
		miterLimit:     10,
		dashes:         []float64{0},
		textPos:        gfxgo.Identity(),
		textRenderMode: 0,
	})
}

// NewFormContentBuilder 创建Form XObject内容流构建器，不假设继承自调用点的图形状态为默认值
// 入参: sink 全局资源登记回调
// 返回: *ContentBuilder Form内容流构建器
func NewFormContentBuilder(sink ContentResourceSink) *ContentBuilder {
	return newContentBuilder(sink, unknownGState())
}

// appendClipPathOps 将PDF页面坐标系裁剪路径转为紧凑PDF裁剪指令并追加W n
// 入参: dst 目标缓冲, clip 裁剪路径
// 返回: []byte 追加后的缓冲
func appendClipPathOps(dst []byte, clip gfxgo.Path) []byte {
	if rect, ok := transformedAxisRect(clip, gfxgo.Identity(), false); ok {
		dst = append(dst, ' ')
		dst = appendCompactFloatBytes(dst, rect.Min.X, 4)
		dst = append(dst, ' ')
		dst = appendCompactFloatBytes(dst, rect.Min.Y, 4)
		dst = append(dst, ' ')
		dst = appendCompactFloatBytes(dst, rect.Width(), 4)
		dst = append(dst, ' ')
		dst = appendCompactFloatBytes(dst, rect.Height(), 4)
		return append(dst, " re W n"...)
	}
	dst, _ = appendTransformedPathPDF(dst, clip, gfxgo.Identity(), false)
	return append(dst, " W n"...)
}

// transformedAxisRect 识别变换后为单一轴对齐矩形的路径以启用紧凑re操作符
// 入参: path 源路径, m 变换矩阵, requireClosed 是否要求显式闭合
// 返回: gfxgo.Rect 矩形范围, bool 是否为单一轴对齐矩形
func transformedAxisRect(path gfxgo.Path, m gfxgo.Matrix, requireClosed bool) (gfxgo.Rect, bool) {
	if path.Empty() {
		return gfxgo.Rect{}, false
	}
	var pts [5]gfxgo.Point
	n := 0
	closed := false
	for seg := range path.Segments() {
		switch seg.Verb {
		case gfxgo.VerbMove:
			if n != 0 {
				return gfxgo.Rect{}, false
			}
			pts[0] = m.TransformPoint(seg.P0)
			n = 1
		case gfxgo.VerbLine:
			if closed || n == 0 || n >= 5 {
				return gfxgo.Rect{}, false
			}
			pts[n] = m.TransformPoint(seg.P0)
			n++
		case gfxgo.VerbClose:
			if closed {
				return gfxgo.Rect{}, false
			}
			closed = true
		default:
			return gfxgo.Rect{}, false
		}
	}
	if n == 5 {
		if pts[4].Dist(pts[0]) > 1e-6 {
			return gfxgo.Rect{}, false
		}
		n = 4
	}
	if n != 4 || (requireClosed && !closed) {
		return gfxgo.Rect{}, false
	}
	a, b, c, d := pts[0], pts[1], pts[2], pts[3]
	const eps = 1e-6
	eq := func(u, v float64) bool { return math.Abs(u-v) <= eps }
	axisAligned := (eq(a.Y, b.Y) && eq(b.X, c.X) && eq(c.Y, d.Y) && eq(d.X, a.X)) ||
		(eq(a.X, b.X) && eq(b.Y, c.Y) && eq(c.X, d.X) && eq(d.Y, a.Y))
	if !axisAligned {
		return gfxgo.Rect{}, false
	}
	x0, x1 := min(a.X, c.X), max(a.X, c.X)
	y0, y1 := min(a.Y, c.Y), max(a.Y, c.Y)
	if x1 <= x0 || y1 <= y0 {
		return gfxgo.Rect{}, false
	}
	return gfxgo.Rect{Min: gfxgo.Pt(x0, y0), Max: gfxgo.Pt(x1, y1)}, true
}

// appendTransformedPathPDF 零拷贝变换并序列化gfxgo路径为紧凑PDF路径指令，Conic自动转为三次贝塞尔
// 入参: dst 目标字节切片, path 源路径, m 变换矩阵, stripTrailingClose 是否剥离尾部h指令
// 返回: []byte 追加后的切片, bool 尾部是否含闭合指令
func appendTransformedPathPDF(dst []byte, path gfxgo.Path, m gfxgo.Matrix, stripTrailingClose bool) ([]byte, bool) {
	curves := path.ToCurves(0.01)
	var prev, start gfxgo.Point
	lastClosed := false
	lastCloseOffset := -1
	for seg := range curves.Segments() {
		lastClosed = false
		lastCloseOffset = -1
		switch seg.Verb {
		case gfxgo.VerbMove:
			p := m.TransformPoint(seg.P0)
			dst = append(dst, ' ')
			dst = appendCompactFloatBytes(dst, p.X, 4)
			dst = append(dst, ' ')
			dst = appendCompactFloatBytes(dst, p.Y, 4)
			dst = append(dst, " m"...)
			prev, start = p, p
		case gfxgo.VerbLine:
			p := m.TransformPoint(seg.P0)
			dst = append(dst, ' ')
			dst = appendCompactFloatBytes(dst, p.X, 4)
			dst = append(dst, ' ')
			dst = appendCompactFloatBytes(dst, p.Y, 4)
			dst = append(dst, " l"...)
			prev = p
		case gfxgo.VerbQuad:
			cp := m.TransformPoint(seg.P0)
			end := m.TransformPoint(seg.P1)
			c1 := gfxgo.Pt(prev.X+2*(cp.X-prev.X)/3, prev.Y+2*(cp.Y-prev.Y)/3)
			c2 := gfxgo.Pt(end.X+2*(cp.X-end.X)/3, end.Y+2*(cp.Y-end.Y)/3)
			dst = append(dst, ' ')
			dst = appendCompactFloatBytes(dst, c1.X, 4)
			dst = append(dst, ' ')
			dst = appendCompactFloatBytes(dst, c1.Y, 4)
			dst = append(dst, ' ')
			dst = appendCompactFloatBytes(dst, c2.X, 4)
			dst = append(dst, ' ')
			dst = appendCompactFloatBytes(dst, c2.Y, 4)
			dst = append(dst, ' ')
			dst = appendCompactFloatBytes(dst, end.X, 4)
			dst = append(dst, ' ')
			dst = appendCompactFloatBytes(dst, end.Y, 4)
			dst = append(dst, " c"...)
			prev = end
		case gfxgo.VerbCubic:
			c1 := m.TransformPoint(seg.P0)
			c2 := m.TransformPoint(seg.P1)
			end := m.TransformPoint(seg.P2)
			dst = append(dst, ' ')
			dst = appendCompactFloatBytes(dst, c1.X, 4)
			dst = append(dst, ' ')
			dst = appendCompactFloatBytes(dst, c1.Y, 4)
			dst = append(dst, ' ')
			dst = appendCompactFloatBytes(dst, c2.X, 4)
			dst = append(dst, ' ')
			dst = appendCompactFloatBytes(dst, c2.Y, 4)
			dst = append(dst, ' ')
			dst = appendCompactFloatBytes(dst, end.X, 4)
			dst = append(dst, ' ')
			dst = appendCompactFloatBytes(dst, end.Y, 4)
			dst = append(dst, " c"...)
			prev = end
		case gfxgo.VerbClose:
			lastCloseOffset = len(dst)
			dst = append(dst, " h"...)
			lastClosed = true
			prev = start
		}
	}
	if stripTrailingClose && lastClosed && lastCloseOffset >= 0 {
		dst = dst[:lastCloseOffset]
		return dst, true
	}
	return dst, lastClosed
}

// isPDFDelimiterOrSpace 判断字节是否为PDF词法空白或分隔符
// 入参: c 字节值
// 返回: bool 是否为空白或分隔符
func isPDFDelimiterOrSpace(c byte) bool {
	switch c {
	case 0x00, '\t', '\n', '\f', '\r', ' ', '(', ')', '<', '>', '[', ']', '{', '}', '/', '%':
		return true
	default:
		return false
	}
}

// Dictionary 将资源集合转换为标准PDF Resources字典
// 返回: pdfgo.Dictionary 资源字典
func (r *ContentResources) Dictionary() pdfgo.Dictionary {
	dict := make(pdfgo.Dictionary)
	if len(r.Fonts) > 0 {
		sub := make(pdfgo.Dictionary, len(r.Fonts))
		for k, v := range r.Fonts {
			sub[k] = v
		}
		dict["Font"] = sub
	}
	if len(r.XObjects) > 0 {
		sub := make(pdfgo.Dictionary, len(r.XObjects))
		for k, v := range r.XObjects {
			sub[k] = v
		}
		dict["XObject"] = sub
	}
	if len(r.ExtGStates) > 0 {
		sub := make(pdfgo.Dictionary, len(r.ExtGStates))
		for k, v := range r.ExtGStates {
			sub[k] = v
		}
		dict["ExtGState"] = sub
	}
	if len(r.Patterns) > 0 {
		sub := make(pdfgo.Dictionary, len(r.Patterns))
		for k, v := range r.Patterns {
			sub[k] = v
		}
		dict["Pattern"] = sub
	}
	return dict
}

// Key 生成确定性资源签名，用于跨页共享完全相同的Resources间接对象
// 返回: string 资源签名字符串
func (r *ContentResources) Key() string {
	var buf bytes.Buffer
	writeMap := func(tag byte, m map[pdfgo.Name]pdfgo.Reference) {
		if len(m) == 0 {
			return
		}
		buf.WriteByte(tag)
		keys := make([]pdfgo.Name, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, func(a, b pdfgo.Name) int { return cmp.Compare(a, b) })
		for _, k := range keys {
			buf.WriteString(string(k))
			buf.WriteByte('=')
			buf.WriteString(strconv.FormatInt(m[k].Number, 10))
			buf.WriteByte(';')
		}
	}
	writeMap('F', r.Fonts)
	writeMap('X', r.XObjects)
	writeMap('G', r.ExtGStates)
	writeMap('P', r.Patterns)
	return buf.String()
}

// Resources 返回当前内容流实际引用的资源集合
// 返回: *ContentResources 资源集合
func (b *ContentBuilder) Resources() *ContentResources {
	return &b.resources
}

// Bytes 结束未闭合文本对象并返回最终内容流字节
// 返回: []byte 内容流字节
func (b *ContentBuilder) Bytes() []byte {
	b.EndText()
	return b.buf
}

// SpanCount 返回当前已记录的文字span计数
// 返回: int span数量
func (b *ContentBuilder) SpanCount() int {
	return len(b.spanStarts)
}

// IsolateNextText 断开与前驱文字对象的BT合并，并在首个隔离文字span处记录图形状态快照
func (b *ContentBuilder) IsolateNextText() {
	b.EndText()
	b.isolateNext = true
}

// ClearTextIsolation 清除当前文字对象隔离快照
func (b *ContentBuilder) ClearTextIsolation() {
	b.isolateNext = false
	b.hasSavedState = false
}

// EndText 闭合当前活跃的PDF文字对象
func (b *ContentBuilder) EndText() {
	if !b.inText {
		return
	}
	b.buf = append(b.buf, " ET"...)
	b.inText = false
}

// matrixIsSimilarity 判断仿射矩阵线性部分是否为等比正交相似变换
// 入参: m 变换矩阵
// 返回: float64 缩放倍率, bool 是否为相似变换
func matrixIsSimilarity(m gfxgo.Matrix) (float64, bool) {
	if !m.IsAffine() {
		return 0, false
	}
	p := m.AffineParams()
	s1 := p[0]*p[0] + p[1]*p[1]
	s2 := p[2]*p[2] + p[3]*p[3]
	if s1 <= 0 || s2 <= 0 {
		return 0, false
	}
	dot := p[0]*p[2] + p[1]*p[3]
	if math.Abs(s1-s2) > max(s1, s2)*1e-6 || math.Abs(dot) > math.Sqrt(s1*s2)*1e-6 {
		return 0, false
	}
	scale := math.Sqrt(math.Abs(m.Determinant()))
	return scale, finite(scale) && scale > 0
}

// RenderPathWithClip 在独立图形状态中施加原生矢量裁剪路径并输出单条PDF路径指令
// 入参: path 几何路径, style 绘制样式, m 变换矩阵, clip 页面坐标系裁剪路径
func (b *ContentBuilder) RenderPathWithClip(path gfxgo.Path, style PathStyle, m gfxgo.Matrix, clip gfxgo.Path) {
	if path.Empty() {
		return
	}
	if clip.Empty() {
		b.RenderPath(path, style, m)
		return
	}
	b.EndText()
	saved := b.cloneState()
	b.buf = append(b.buf, " q"...)
	b.buf = appendClipPathOps(b.buf, clip)
	b.RenderPath(path, style, m)
	b.buf = append(b.buf, " Q"...)
	b.state = saved
}

// RenderPath 按gfxgo路径样式与变换矩阵直接写出紧凑PDF绘图指令
// 入参: path 几何路径, style 绘制样式, m 变换矩阵
func (b *ContentBuilder) RenderPath(path gfxgo.Path, style PathStyle, m gfxgo.Matrix) {
	if path.Empty() {
		return
	}
	b.EndText()
	st := style.Style
	strokeUnsupported := st.Join == gfxgo.JoinArcs || st.Join == gfxgo.JoinMiterClip || st.Align != gfxgo.AlignCenter || st.StartCap != nil || st.EndCap != nil || st.DashCap != nil
	if !strokeUnsupported && style.HasStroke {
		if scale, ok := matrixIsSimilarity(m); ok {
			st.Width *= scale
			if len(st.Dashes) > 0 {
				st.DashOffset, st.Dashes = normalizeDashPhase(st.DashOffset, st.Dashes)
				if len(st.Dashes) > 0 && scale != 1 {
					scaled := make([]float64, len(st.Dashes))
					for i, v := range st.Dashes {
						scaled[i] = v * scale
					}
					st.Dashes = scaled
					st.DashOffset *= scale
				}
			}
		} else {
			strokeUnsupported = true
		}
	}
	if !style.HasStroke || !strokeUnsupported {
		if style.HasFill && !style.HasStroke {
			b.setFill(style.Fill, m)
			b.appendPathAndFill(path, m, style.FillRule == gfxgo.FillEvenOdd)
		} else if !style.HasFill && style.HasStroke {
			b.setStroke(style.Stroke, m)
			b.setStrokeStyle(st)
			closed := b.appendPath(path, m, true, true)
			if closed {
				b.buf = append(b.buf, " s"...)
			} else {
				b.buf = append(b.buf, " S"...)
			}
		} else if style.HasFill && style.HasStroke {
			sameAlpha := style.Fill.Kind == gfxgo.PaintSolid && style.Stroke.Kind == gfxgo.PaintSolid && style.Fill.Color.ToRGBA8().A == style.Stroke.Color.ToRGBA8().A
			if sameAlpha {
				b.setFill(style.Fill, m)
				b.setStroke(style.Stroke, m)
				b.setStrokeStyle(st)
				closed := b.appendPath(path, m, true, true)
				if closed {
					b.buf = append(b.buf, " b"...)
				} else {
					b.buf = append(b.buf, " B"...)
				}
				if style.FillRule == gfxgo.FillEvenOdd {
					b.buf = append(b.buf, '*')
				}
			} else {
				b.setFill(style.Fill, m)
				b.appendPathAndFill(path, m, style.FillRule == gfxgo.FillEvenOdd)
				b.setStroke(style.Stroke, m)
				b.setStrokeStyle(st)
				closed := b.appendPath(path, m, true, true)
				if closed {
					b.buf = append(b.buf, " s"...)
				} else {
					b.buf = append(b.buf, " S"...)
				}
			}
		}
		return
	}
	if style.HasFill {
		b.setFill(style.Fill, m)
		b.appendPathAndFill(path, m, style.FillRule == gfxgo.FillEvenOdd)
	}
	stroked, err := gfxgo.StrokePath(path, style.Style)
	if err != nil || stroked.Empty() {
		return
	}
	b.setFill(style.Stroke, m)
	b.appendPathAndFill(stroked, m, false)
}

// RenderGlyphs 直接向PDF内容流写出单段定位字形，自动合并BT块并精确控制TJ步进
// 入参: font 字体来源, size 字号(毫米), vertical 是否竖排, fill 填充画刷, m 文字变换矩阵, fauxBold 伪粗体比例, fauxItalic 伪斜体错切, glyphs 字形序列
func (b *ContentBuilder) RenderGlyphs(font *FontSource, size float64, vertical bool, fill gfxgo.Paint, m gfxgo.Matrix, fauxBold, fauxItalic float64, glyphs []TextGlyph) {
	if len(glyphs) == 0 || font == nil {
		return
	}
	if b.isolateNext {
		b.EndText()
		b.isolateNext = false
		b.savedState = b.cloneState()
		b.hasSavedState = true
	}
	spanStart := len(b.buf)
	b.spanStarts = append(b.spanStarts, spanStart)
	if !b.inText {
		b.buf = append(b.buf, " BT"...)
		b.state.textPos = gfxgo.Identity()
		b.state.textDirty = false
		b.inText = true
	}
	b.setFill(fill, m)
	b.setFont(font, size, vertical)
	posMat := m
	if fauxItalic != 0 {
		posMat = posMat.Mul(gfxgo.Skew(fauxItalic, 0))
	}
	b.setTextPosition(posMat)
	if fauxBold > 0 {
		b.setTextRenderMode(2)
		b.setStroke(fill, m)
		b.setLineWidth(fauxBold * size * 2)
	} else {
		b.setTextRenderMode(0)
	}
	b.writeGlyphs(vertical, glyphs)
}

// WrapFauxBold 为指定起始span之后的文字区间原地注入Tr=2填充并细描边状态
// 入参: firstSpan 起始span序号, lineWidth 描边线宽(毫米), fillColor 填充颜色
func (b *ContentBuilder) WrapFauxBold(firstSpan int, lineWidth float64, fillColor color.RGBA) {
	if lineWidth <= 0 {
		return
	}
	b.WrapTextStyle(firstSpan, TextStrokeStyle{
		RenderMode:  2,
		FillAlpha:   fillColor.A,
		HasFill:     true,
		StrokeColor: fillColor,
		LineWidth:   lineWidth,
		LineCap:     gfxgo.CapRound,
		LineJoin:    gfxgo.JoinRound,
	})
}

// WrapRenderMode 为指定起始span之后的文字区间原地注入指定PDF文本渲染模式并安全恢复0 Tr
// 入参: firstSpan 起始span序号, mode 文本渲染模式编号
func (b *ContentBuilder) WrapRenderMode(firstSpan int, mode int) {
	b.WrapTextStyle(firstSpan, TextStrokeStyle{RenderMode: mode})
}

// WrapTextStyle 为指定起始span之后的文字区间原地包裹文本渲染模式与描边图形状态并安全恢复0 Tr
// 入参: firstSpan 起始span序号, style 文本渲染模式与描边样式
func (b *ContentBuilder) WrapTextStyle(firstSpan int, style TextStrokeStyle) {
	if firstSpan < 0 || firstSpan >= len(b.spanStarts) || style.RenderMode < 0 || style.RenderMode > 7 {
		return
	}
	b.EndText()
	start := b.spanStarts[firstSpan]
	if start < 0 || start >= len(b.buf) {
		return
	}
	var prefix []byte
	prefix = append(prefix, " q"...)
	var overrideGS []byte
	if style.RenderMode == 1 || style.RenderMode == 2 {
		prefix = append(prefix, ' ')
		prefix = appendCompactFloatBytes(prefix, style.LineWidth, 4)
		prefix = append(prefix, " w"...)
		lineCap := 0
		switch style.LineCap {
		case gfxgo.CapRound:
			lineCap = 1
		case gfxgo.CapSquare:
			lineCap = 2
		}
		prefix = append(prefix, ' ', byte('0'+lineCap), ' ', 'J')
		lineJoin := 0
		miterLimit := 10.0
		switch style.LineJoin {
		case gfxgo.JoinRound:
			lineJoin = 1
		case gfxgo.JoinBevel:
			lineJoin = 2
		default:
			if style.MiterLimit > 0 && finite(style.MiterLimit) {
				miterLimit = style.MiterLimit
			}
		}
		prefix = append(prefix, ' ', byte('0'+lineJoin), ' ', 'j')
		if lineJoin == 0 {
			prefix = append(prefix, ' ')
			prefix = appendCompactFloatBytes(prefix, miterLimit, 4)
			prefix = append(prefix, " M"...)
		}
		dashPhase, arr := normalizePDFDash(style.DashOffset, style.Dashes)
		prefix = appendPDFDash(prefix, dashPhase, arr)
		c := style.StrokeColor
		if c.A == 0 {
			prefix = append(prefix, " 0 G"...)
		} else if c.R == c.G && c.G == c.B {
			prefix = append(prefix, ' ')
			prefix = appendCompactFloatBytes(prefix, unpremultiplyChannel(c.R, c.A), 4)
			prefix = append(prefix, " G"...)
		} else {
			prefix = append(prefix, ' ')
			prefix = appendCompactFloatBytes(prefix, unpremultiplyChannel(c.R, c.A), 4)
			prefix = append(prefix, ' ')
			prefix = appendCompactFloatBytes(prefix, unpremultiplyChannel(c.G, c.A), 4)
			prefix = append(prefix, ' ')
			prefix = appendCompactFloatBytes(prefix, unpremultiplyChannel(c.B, c.A), 4)
			prefix = append(prefix, " RG"...)
		}
		if style.RenderMode == 2 && style.HasFill {
			if style.FillAlpha != c.A || c.A != 255 {
				gsName, gsRef := b.sink.OpacityPairGS(style.FillAlpha, c.A)
				b.addExtGState(gsName, gsRef)
				prefix = append(prefix, " /"...)
				prefix = append(prefix, gsName...)
				prefix = append(prefix, " gs"...)
				if style.FillAlpha != c.A {
					overrideGS = append(append([]byte{'/'}, gsName...), " gs"...)
				}
			}
		} else if style.RenderMode == 1 && (c.A != 255 || !b.state.alphaValid || b.state.alpha != c.A || (b.hasSavedState && (!b.savedState.alphaValid || b.savedState.alpha != c.A))) {
			gsName, gsRef := b.sink.OpacityGS(c.A)
			b.addExtGState(gsName, gsRef)
			prefix = append(prefix, " /"...)
			prefix = append(prefix, gsName...)
			prefix = append(prefix, " gs"...)
			overrideGS = append(append([]byte{'/'}, gsName...), " gs"...)
		}
	}
	b.injectTextRenderMode(start, style.RenderMode, overrideGS)
	b.insertBytes(start, prefix)
	b.buf = append(b.buf, " 0 Tr Q"...)
	b.restoreAfterQ()
}

// WriteInvisibleActualText 使用内置标准Type1字体在指定位置写出3 Tr不可见ActualText占位层
// 入参: m 文本矩阵, fontSize 字号(毫米), text 原文内容, clip 可选页面坐标系裁剪路径
func (b *ContentBuilder) WriteInvisibleActualText(m gfxgo.Matrix, fontSize float64, text string, clip gfxgo.Path) {
	if text == "" {
		return
	}
	encoded, err := pdfgo.EncodeTextString(text)
	if err != nil {
		return
	}
	if !finite(fontSize) || fontSize <= 0 {
		fontSize = 3.5
	}
	b.EndText()
	name, ref := b.sink.StandardType1Font("Helvetica")
	b.addFont(name, ref)
	var actual bytes.Buffer
	actual.WriteString(" /Span<</ActualText")
	appendPDFLiteralString(&actual, []byte(encoded))
	actual.WriteString(">>BDC")
	b.buf = append(b.buf, " q"...)
	if !clip.Empty() {
		b.buf = appendClipPathOps(b.buf, clip)
	}
	b.buf = append(b.buf, actual.Bytes()...)
	b.buf = append(b.buf, " BT 3 Tr /"...)
	b.buf = append(b.buf, name...)
	b.buf = append(b.buf, ' ')
	b.buf = appendCompactFloatBytes(b.buf, fontSize, 4)
	b.buf = append(b.buf, " Tf"...)
	b.appendMatrixOp(m, " Tm")
	b.buf = append(b.buf, " (x)Tj 0 Tr ET EMC Q"...)
}

// WrapActualText 为指定起始span之后的文字区间原地包裹Marked Content ActualText标记
// 入参: firstSpan 起始span序号, text 原文内容
func (b *ContentBuilder) WrapActualText(firstSpan int, text string) {
	if firstSpan < 0 || firstSpan >= len(b.spanStarts) {
		return
	}
	b.EndText()
	start := b.spanStarts[firstSpan]
	if start < 0 || start >= len(b.buf) {
		return
	}
	encoded, err := pdfgo.EncodeTextString(text)
	if err != nil {
		return
	}
	var prefix bytes.Buffer
	prefix.WriteString(" /Span<</ActualText")
	appendPDFLiteralString(&prefix, []byte(encoded))
	prefix.WriteString(">>BDC")
	b.insertBytes(start, prefix.Bytes())
	b.buf = append(b.buf, " EMC"...)
}

// WrapClip 为指定起始span之后的文字区间原地包裹PDF原生矢量裁剪路径
// 入参: firstSpan 起始span序号, clip 页面坐标系裁剪路径
func (b *ContentBuilder) WrapClip(firstSpan int, clip gfxgo.Path) {
	if clip.Empty() || firstSpan < 0 || firstSpan >= len(b.spanStarts) {
		return
	}
	b.EndText()
	start := b.spanStarts[firstSpan]
	if start < 0 || start >= len(b.buf) {
		return
	}
	var prefix []byte
	prefix = append(prefix, " q"...)
	prefix = appendClipPathOps(prefix, clip)
	b.insertBytes(start, prefix)
	b.buf = append(b.buf, " Q"...)
	b.restoreAfterQ()
}

// DrawImage 绘制PDF图像XObject并按需施加原生矢量裁剪，隔离图形状态
// 入参: name XObject资源名, ref XObject引用, imgW 图像像素宽, imgH 图像像素高, m 像素到毫米变换矩阵, clip 页面裁剪路径
func (b *ContentBuilder) DrawImage(name pdfgo.Name, ref pdfgo.Reference, imgW, imgH int, m gfxgo.Matrix, clip gfxgo.Path) {
	b.EndText()
	b.addXObject(name, ref)
	b.buf = append(b.buf, " q"...)
	if !clip.Empty() {
		b.buf = appendClipPathOps(b.buf, clip)
	} else {
		p := m.AffineParams()
		if math.Abs(p[1]) > 1e-9 || math.Abs(p[2]) > 1e-9 {
			w, h := float64(imgW), float64(imgH)
			bl := m.TransformPoint(gfxgo.Pt(0, 0))
			br := m.TransformPoint(gfxgo.Pt(w, 0))
			tl := m.TransformPoint(gfxgo.Pt(0, h))
			tr := m.TransformPoint(gfxgo.Pt(w, h))
			b.buf = append(b.buf, ' ')
			b.buf = appendCompactFloatBytes(b.buf, bl.X, 4)
			b.buf = append(b.buf, ' ')
			b.buf = appendCompactFloatBytes(b.buf, bl.Y, 4)
			b.buf = append(b.buf, " m "...)
			b.buf = appendCompactFloatBytes(b.buf, tl.X, 4)
			b.buf = append(b.buf, ' ')
			b.buf = appendCompactFloatBytes(b.buf, tl.Y, 4)
			b.buf = append(b.buf, " l "...)
			b.buf = appendCompactFloatBytes(b.buf, tr.X, 4)
			b.buf = append(b.buf, ' ')
			b.buf = appendCompactFloatBytes(b.buf, tr.Y, 4)
			b.buf = append(b.buf, " l "...)
			b.buf = appendCompactFloatBytes(b.buf, br.X, 4)
			b.buf = append(b.buf, ' ')
			b.buf = appendCompactFloatBytes(b.buf, br.Y, 4)
			b.buf = append(b.buf, " l h W n"...)
		}
	}
	if !b.state.alphaValid || b.state.alpha != 255 {
		gsName, gsRef := b.sink.OpacityGS(255)
		b.addExtGState(gsName, gsRef)
		b.buf = append(b.buf, " /"...)
		b.buf = append(b.buf, gsName...)
		b.buf = append(b.buf, " gs"...)
	}
	scaled := m.Mul(gfxgo.Scale(float64(imgW), float64(imgH)))
	b.appendMatrixOp(scaled, " cm")
	b.buf = append(b.buf, " /"...)
	b.buf = append(b.buf, name...)
	b.buf = append(b.buf, " Do Q"...)
}

// DrawForm 在当前内容流中调用PDF Form XObject，支持裁剪、仿射变换与透明度隔离
// 入参: name Form资源名, ref Form引用, m 变换矩阵, clip 页面裁剪路径, alpha 整体透明度
func (b *ContentBuilder) DrawForm(name pdfgo.Name, ref pdfgo.Reference, m gfxgo.Matrix, clip gfxgo.Path, alpha uint8) {
	b.EndText()
	b.addXObject(name, ref)
	b.buf = append(b.buf, " q"...)
	if !clip.Empty() {
		b.buf = appendClipPathOps(b.buf, clip)
	}
	if !b.state.alphaValid || alpha != b.state.alpha {
		gsName, gsRef := b.sink.OpacityGS(alpha)
		b.addExtGState(gsName, gsRef)
		b.buf = append(b.buf, " /"...)
		b.buf = append(b.buf, gsName...)
		b.buf = append(b.buf, " gs"...)
	}
	if !m.IsZero() && !m.IsIdentity() {
		b.appendMatrixOp(m, " cm")
	}
	b.buf = append(b.buf, " /"...)
	b.buf = append(b.buf, name...)
	b.buf = append(b.buf, " Do Q"...)
}

// insertBytes 在内容流指定位置原地插入字节片段并平移后续span偏移
// 入参: pos 插入偏移, data 待插入字节
func (b *ContentBuilder) insertBytes(pos int, data []byte) {
	n := len(data)
	if n == 0 {
		return
	}
	oldLen := len(b.buf)
	b.buf = append(b.buf, data...)
	copy(b.buf[pos+n:], b.buf[pos:oldLen])
	copy(b.buf[pos:pos+n], data)
	for i := range b.spanStarts {
		if b.spanStarts[i] > pos {
			b.spanStarts[i] += n
		}
	}
}

// injectTextRenderMode 在指定区间内将顶层0 Tr替换为目标渲染模式并在顶层BT后注入，按需同步gs状态
// 入参: start 区间起始偏移, mode 目标文本渲染模式编号, overrideGS 可选替换BT内ExtGState指令
func (b *ContentBuilder) injectTextRenderMode(start int, mode int, overrideGS []byte) {
	type bufEdit struct {
		relStart int
		relEnd   int
		repl     []byte
	}
	segment := b.buf[start:]
	var edits []bufEdit
	trOp := []byte{' ', byte('0' + mode), ' ', 'T', 'r'}
	parenDepth := 0
	for i := 0; i < len(segment); i++ {
		c := segment[i]
		if parenDepth > 0 {
			if c == '\\' {
				i++
			} else if c == '(' {
				parenDepth++
			} else if c == ')' {
				parenDepth--
			}
			continue
		}
		if c == '(' {
			parenDepth = 1
			continue
		}
		if c == '0' && i+3 < len(segment) && segment[i+1] == ' ' && segment[i+2] == 'T' && segment[i+3] == 'r' {
			prevOK := i == 0 || isPDFDelimiterOrSpace(segment[i-1])
			nextOK := i+4 == len(segment) || isPDFDelimiterOrSpace(segment[i+4])
			if prevOK && nextOK {
				segment[i] = byte('0' + mode)
				i += 3
				continue
			}
		}
		if c == 'B' && i+1 < len(segment) && segment[i+1] == 'T' {
			prevOK := i == 0 || isPDFDelimiterOrSpace(segment[i-1])
			nextOK := i+2 == len(segment) || isPDFDelimiterOrSpace(segment[i+2])
			if prevOK && nextOK {
				edits = append(edits, bufEdit{relStart: i + 2, relEnd: i + 2, repl: trOp})
				i++
				continue
			}
		}
		if len(overrideGS) > 0 && c == '/' && i+6 < len(segment) && segment[i+1] == 'G' && segment[i+2] == 'S' {
			prevOK := i == 0 || isPDFDelimiterOrSpace(segment[i-1])
			if prevOK {
				j := i + 3
				for j < len(segment) && segment[j] >= '0' && segment[j] <= '9' {
					j++
				}
				if j > i+3 && j < len(segment) && segment[j] == '_' {
					u := j + 1
					for u < len(segment) && segment[u] >= '0' && segment[u] <= '9' {
						u++
					}
					if u > j+1 {
						j = u
					}
				}
				if j > i+3 && j+3 <= len(segment) && segment[j] == ' ' && segment[j+1] == 'g' && segment[j+2] == 's' {
					end := j + 3
					if end == len(segment) || isPDFDelimiterOrSpace(segment[end]) {
						edits = append(edits, bufEdit{relStart: i, relEnd: end, repl: overrideGS})
						i = end - 1
					}
				}
			}
		}
	}
	if len(edits) == 0 {
		return
	}
	deltaTotal := 0
	for _, e := range edits {
		deltaTotal += len(e.repl) - (e.relEnd - e.relStart)
	}
	rebuilt := make([]byte, 0, len(segment)+deltaTotal)
	pos := 0
	for _, e := range edits {
		rebuilt = append(rebuilt, segment[pos:e.relStart]...)
		rebuilt = append(rebuilt, e.repl...)
		pos = e.relEnd
	}
	rebuilt = append(rebuilt, segment[pos:]...)
	b.buf = append(b.buf[:start], rebuilt...)
	for i, off := range b.spanStarts {
		if off <= start {
			continue
		}
		shift := 0
		for _, e := range edits {
			if start+e.relStart <= off {
				shift += len(e.repl) - (e.relEnd - e.relStart)
			}
		}
		if shift != 0 {
			b.spanStarts[i] = off + shift
		}
	}
}

// cloneState 复制当前图形状态快照
// 返回: contentGState 状态副本
func (b *ContentBuilder) cloneState() contentGState {
	st := b.state
	if len(st.dashes) > 0 {
		st.dashes = slices.Clone(st.dashes)
	}
	return st
}

// restoreAfterQ 在q...Q隔离块闭合后恢复状态缓存，避免状态追踪漂移
func (b *ContentBuilder) restoreAfterQ() {
	if b.hasSavedState {
		b.state = b.savedState
		if len(b.state.dashes) > 0 {
			b.state.dashes = slices.Clone(b.state.dashes)
		}
		return
	}
	b.state = unknownGState()
}

// addFont 登记内容流引用的字体资源
// 入参: name 字体资源名, ref 字体对象引用
func (b *ContentBuilder) addFont(name pdfgo.Name, ref pdfgo.Reference) {
	if b.resources.Fonts == nil {
		b.resources.Fonts = make(map[pdfgo.Name]pdfgo.Reference)
	}
	b.resources.Fonts[name] = ref
}

// addXObject 登记内容流引用的XObject资源
// 入参: name XObject资源名, ref XObject对象引用
func (b *ContentBuilder) addXObject(name pdfgo.Name, ref pdfgo.Reference) {
	if b.resources.XObjects == nil {
		b.resources.XObjects = make(map[pdfgo.Name]pdfgo.Reference)
	}
	b.resources.XObjects[name] = ref
}

// addExtGState 登记内容流引用的扩展图形状态资源
// 入参: name 状态资源名, ref 状态对象引用
func (b *ContentBuilder) addExtGState(name pdfgo.Name, ref pdfgo.Reference) {
	if b.resources.ExtGStates == nil {
		b.resources.ExtGStates = make(map[pdfgo.Name]pdfgo.Reference)
	}
	b.resources.ExtGStates[name] = ref
}

// addPattern 登记内容流引用的底纹或渐变资源
// 入参: name Pattern资源名, ref Pattern对象引用
func (b *ContentBuilder) addPattern(name pdfgo.Name, ref pdfgo.Reference) {
	if b.resources.Patterns == nil {
		b.resources.Patterns = make(map[pdfgo.Name]pdfgo.Reference)
	}
	b.resources.Patterns[name] = ref
}

// setAlpha 同步当前非描边与描边透明度图形状态
// 入参: alpha 八位透明度值
func (b *ContentBuilder) setAlpha(alpha uint8) {
	if b.state.alphaValid && alpha == b.state.alpha {
		return
	}
	name, ref := b.sink.OpacityGS(alpha)
	b.addExtGState(name, ref)
	b.buf = append(b.buf, " /"...)
	b.buf = append(b.buf, name...)
	b.buf = append(b.buf, " gs"...)
	b.state.alpha = alpha
	b.state.alphaValid = true
}

// unpremultiplyChannel 将预乘颜色通道还原并限幅至[0,1]范围
// 入参: v 预乘通道值, a 透明度通道值
// 返回: float64 归一化非预乘通道值
func unpremultiplyChannel(v, a uint8) float64 {
	if a == 0 {
		return 0
	}
	if v >= a {
		return 1
	}
	return float64(v) / float64(a)
}

// setFill 设置当前填充颜色或渐变，渐变前强制重置不透明状态
// 入参: fill 填充画刷, m 当前矩阵
func (b *ContentBuilder) setFill(fill gfxgo.Paint, m gfxgo.Matrix) {
	if fill.Kind == gfxgo.PaintPattern || fill.Kind == gfxgo.PaintImage {
		return
	}
	if fill.Kind == gfxgo.PaintLinear || fill.Kind == gfxgo.PaintRadial {
		b.setAlpha(255)
		name, ref := b.sink.ShadingPattern(fill, m)
		b.addPattern(name, ref)
		b.buf = append(b.buf, " /Pattern cs /"...)
		b.buf = append(b.buf, name...)
		b.buf = append(b.buf, " scn"...)
		b.state.fillValid = false
		return
	}
	c := fill.Color.ToRGBA8()
	if b.state.fillValid && c == b.state.fillColor && b.state.alphaValid && b.state.alpha == c.A {
		return
	}
	if c.A == 0 {
		b.buf = append(b.buf, " 0 g"...)
	} else if c.R == c.G && c.R == c.B {
		b.buf = append(b.buf, ' ')
		b.buf = appendCompactFloatBytes(b.buf, unpremultiplyChannel(c.R, c.A), 4)
		b.buf = append(b.buf, " g"...)
	} else {
		b.buf = append(b.buf, ' ')
		b.buf = appendCompactFloatBytes(b.buf, unpremultiplyChannel(c.R, c.A), 4)
		b.buf = append(b.buf, ' ')
		b.buf = appendCompactFloatBytes(b.buf, unpremultiplyChannel(c.G, c.A), 4)
		b.buf = append(b.buf, ' ')
		b.buf = appendCompactFloatBytes(b.buf, unpremultiplyChannel(c.B, c.A), 4)
		b.buf = append(b.buf, " rg"...)
	}
	b.setAlpha(c.A)
	b.state.fillColor = c
	b.state.fillValid = true
}

// setStroke 设置当前描边颜色或渐变，渐变前强制重置不透明状态
// 入参: stroke 描边画刷, m 当前矩阵
func (b *ContentBuilder) setStroke(stroke gfxgo.Paint, m gfxgo.Matrix) {
	if stroke.Kind == gfxgo.PaintPattern || stroke.Kind == gfxgo.PaintImage {
		return
	}
	if stroke.Kind == gfxgo.PaintLinear || stroke.Kind == gfxgo.PaintRadial {
		b.setAlpha(255)
		name, ref := b.sink.ShadingPattern(stroke, m)
		b.addPattern(name, ref)
		b.buf = append(b.buf, " /Pattern CS /"...)
		b.buf = append(b.buf, name...)
		b.buf = append(b.buf, " SCN"...)
		b.state.strokeValid = false
		return
	}
	c := stroke.Color.ToRGBA8()
	if b.state.strokeValid && c == b.state.strokeColor && b.state.alphaValid && b.state.alpha == c.A {
		return
	}
	if c.A == 0 {
		b.buf = append(b.buf, " 0 G"...)
	} else if c.R == c.G && c.R == c.B {
		b.buf = append(b.buf, ' ')
		b.buf = appendCompactFloatBytes(b.buf, unpremultiplyChannel(c.R, c.A), 4)
		b.buf = append(b.buf, " G"...)
	} else {
		b.buf = append(b.buf, ' ')
		b.buf = appendCompactFloatBytes(b.buf, unpremultiplyChannel(c.R, c.A), 4)
		b.buf = append(b.buf, ' ')
		b.buf = appendCompactFloatBytes(b.buf, unpremultiplyChannel(c.G, c.A), 4)
		b.buf = append(b.buf, ' ')
		b.buf = appendCompactFloatBytes(b.buf, unpremultiplyChannel(c.B, c.A), 4)
		b.buf = append(b.buf, " RG"...)
	}
	b.setAlpha(c.A)
	b.state.strokeColor = c
	b.state.strokeValid = true
}

// setStrokeStyle 同步线宽、线端、线接与虚线样式
// 入参: style gfxgo描边样式
func (b *ContentBuilder) setStrokeStyle(style gfxgo.StrokeStyle) {
	b.setLineWidth(style.Width)
	b.setLineCap(style.Cap)
	limit := 0.0
	if style.MiterLimit != nil {
		limit = *style.MiterLimit
	}
	b.setLineJoin(style.Join, limit)
	b.setDashes(style.DashOffset, style.Dashes)
}

// setLineWidth 更新PDF描边线宽
// 入参: lineWidth 线宽(毫米)
func (b *ContentBuilder) setLineWidth(lineWidth float64) {
	if lineWidth == b.state.lineWidth {
		return
	}
	b.buf = append(b.buf, ' ')
	b.buf = appendCompactFloatBytes(b.buf, lineWidth, 4)
	b.buf = append(b.buf, " w"...)
	b.state.lineWidth = lineWidth
}

// setLineCap 更新PDF线端样式
// 入参: capStyle gfxgo线帽样式
func (b *ContentBuilder) setLineCap(capStyle gfxgo.LineCap) {
	lineCap := 0
	switch capStyle {
	case gfxgo.CapRound:
		lineCap = 1
	case gfxgo.CapSquare:
		lineCap = 2
	}
	if lineCap == b.state.lineCap {
		return
	}
	b.buf = append(b.buf, ' ', byte('0'+lineCap), ' ', 'J')
	b.state.lineCap = lineCap
}

// setLineJoin 更新PDF线接与斜接限制
// 入参: joinStyle gfxgo线接样式, limit 斜接上限
func (b *ContentBuilder) setLineJoin(joinStyle gfxgo.LineJoin, limit float64) {
	lineJoin := 0
	miterLimit := 10.0
	switch joinStyle {
	case gfxgo.JoinRound:
		lineJoin = 1
	case gfxgo.JoinBevel:
		lineJoin = 2
	default:
		if limit > 0 && finite(limit) {
			miterLimit = limit
		}
	}
	if lineJoin != b.state.lineJoin {
		b.buf = append(b.buf, ' ', byte('0'+lineJoin), ' ', 'j')
		b.state.lineJoin = lineJoin
	}
	if lineJoin == 0 && miterLimit != b.state.miterLimit {
		b.buf = append(b.buf, ' ')
		b.buf = appendCompactFloatBytes(b.buf, miterLimit, 4)
		b.buf = append(b.buf, " M"...)
		b.state.miterLimit = miterLimit
	}
}

// normalizeDashPhase 按完整周期常数时间归约PDF虚线数组与相位至非负半开区间
// 入参: dashPhase 虚线相位, dashArray 虚线数组
// 返回: float64 归约后的相位, []float64 偶数周期有效虚线数组
func normalizeDashPhase(dashPhase float64, dashArray []float64) (float64, []float64) {
	if len(dashArray) == 0 {
		return 0, nil
	}
	arr := dashArray
	if len(arr)%2 == 1 {
		arr = append(slices.Clone(arr), arr...)
	}
	total := 0.0
	for _, d := range arr {
		if !finite(d) || d < 0 {
			return 0, nil
		}
		total += d
	}
	if !finite(total) || total <= 0 {
		return 0, nil
	}
	if !finite(dashPhase) {
		return 0, arr
	}
	dashPhase = math.Mod(dashPhase, total)
	if dashPhase < 0 {
		dashPhase += total
	}
	if dashPhase >= total || dashPhase == 0 {
		dashPhase = 0
	}
	return dashPhase, arr
}

// normalizePDFDash 按完整周期归约PDF虚线数组与相位，并在4位小数格式化全零时退化为实线
// 入参: dashPhase 虚线相位, dashArray 虚线数组
// 返回: float64 归约后的相位, []float64 有效非全零虚线数组
func normalizePDFDash(dashPhase float64, dashArray []float64) (float64, []float64) {
	dashPhase, arr := normalizeDashPhase(dashPhase, dashArray)
	if len(arr) == 0 {
		return 0, nil
	}
	for _, d := range arr {
		if d >= 5e-5 {
			return dashPhase, arr
		}
	}
	return 0, nil
}

// appendPDFDash 向PDF内容流追加虚线数组与相位操作符
// 入参: dst 目标字节切片, dashPhase 归约后的相位, arr 有效非全零虚线数组
// 返回: []byte 追加后的字节切片
func appendPDFDash(dst []byte, dashPhase float64, arr []float64) []byte {
	if len(arr) == 0 {
		return append(dst, " [] 0 d"...)
	}
	dst = append(dst, " ["...)
	for i, d := range arr {
		if i > 0 {
			dst = append(dst, ' ')
		}
		dst = appendCompactFloatBytes(dst, d, 4)
	}
	dst = append(dst, "] "...)
	dst = appendCompactFloatBytes(dst, dashPhase, 4)
	return append(dst, " d"...)
}

// setDashes 更新PDF虚线模式及相位
// 入参: dashPhase 虚线相位, dashArray 虚线数组
func (b *ContentBuilder) setDashes(dashPhase float64, dashArray []float64) {
	dashPhase, arr := normalizePDFDash(dashPhase, dashArray)
	dashes := make([]float64, len(arr)+1)
	copy(dashes, arr)
	dashes[len(arr)] = dashPhase
	if len(dashes) == 1 {
		dashes[0] = 0
	}
	if slices.Equal(dashes, b.state.dashes) {
		return
	}
	b.buf = appendPDFDash(b.buf, dashPhase, arr)
	b.state.dashes = dashes
}

// setFont 更新当前文字字体、字号与书写方向
// 入参: font 字体来源, size 字号(毫米), vertical 是否竖排
func (b *ContentBuilder) setFont(font *FontSource, size float64, vertical bool) {
	if font == b.state.font && size == b.state.fontSize && vertical == b.state.fontVertical && b.state.fontEntry != nil {
		return
	}
	name, ref, entry := b.sink.FontResource(font, vertical)
	b.addFont(name, ref)
	b.buf = append(b.buf, " /"...)
	b.buf = append(b.buf, name...)
	b.buf = append(b.buf, ' ')
	b.buf = appendCompactFloatBytes(b.buf, size, 4)
	b.buf = append(b.buf, " Tf"...)
	b.state.font = font
	b.state.fontEntry = entry
	b.state.fontSize = size
	b.state.fontVertical = vertical
}

// setTextPosition 更新PDF文字矩阵，线性部分一致时输出更紧凑的Td指令
// 入参: m 目标文字矩阵
func (b *ContentBuilder) setTextPosition(m gfxgo.Matrix) {
	if !b.state.textDirty && m == b.state.textPos {
		return
	}
	ap := m.AffineParams()
	bp := b.state.textPos.AffineParams()
	sameLinear := math.Abs(ap[0]-bp[0]) <= 1e-9 && math.Abs(ap[1]-bp[1]) <= 1e-9 && math.Abs(ap[2]-bp[2]) <= 1e-9 && math.Abs(ap[3]-bp[3]) <= 1e-9
	if inv, ok := b.state.textPos.Invert(); ok && sameLinear {
		d := inv.TransformPoint(gfxgo.Pt(ap[4], ap[5]))
		b.buf = append(b.buf, ' ')
		b.buf = appendCompactFloatBytes(b.buf, d.X, 4)
		b.buf = append(b.buf, ' ')
		b.buf = appendCompactFloatBytes(b.buf, d.Y, 4)
		b.buf = append(b.buf, " Td"...)
	} else {
		b.appendMatrixOp(m, " Tm")
	}
	b.state.textPos = m
	b.state.textDirty = false
}

// setTextRenderMode 更新PDF文字渲染模式
// 入参: mode 渲染模式编号
func (b *ContentBuilder) setTextRenderMode(mode int) {
	if mode == b.state.textRenderMode {
		return
	}
	b.buf = append(b.buf, ' ', byte('0'+mode), ' ', 'T', 'r')
	b.state.textRenderMode = mode
}

// writeGlyphs 编码并写入字形序列及精确字距调整，对齐整数W宽度以消除长行累计漂移
// 入参: vertical 是否竖排, glyphs 字形列表
func (b *ContentBuilder) writeGlyphs(vertical bool, glyphs []TextGlyph) {
	if len(glyphs) == 0 || b.state.font == nil || b.state.fontEntry == nil || b.state.font.SFNT == nil || b.state.font.SFNT.UnitsPerEm() == 0 {
		return
	}
	entry := b.state.fontEntry
	sfnt := b.state.font.SFNT
	f := 1000.0 / float64(sfnt.UnitsPerEm())
	hasAdjust := false
	var targetPos float64
	pdfPos := 0
	for j, glyph := range glyphs {
		if j == len(glyphs)-1 {
			break
		}
		var pdfW int
		if !vertical || !glyph.Vertical {
			pdfW = int(f*float64(sfnt.GlyphAdvance(glyph.ID)) + 0.5)
			targetPos += f * float64(glyph.XAdvance)
		} else {
			pdfW = -int(math.Round(f * float64(sfnt.GlyphVerticalAdvance(glyph.ID))))
			targetPos += f * float64(glyph.YAdvance)
		}
		adj := int(math.Round(float64(pdfPos+pdfW) - targetPos))
		if adj != 0 {
			hasAdjust = true
			break
		}
		pdfPos += pdfW
	}
	if !hasAdjust {
		b.appendGlyphString(entry, glyphs)
		b.buf = append(b.buf, "Tj"...)
		b.state.textDirty = true
		return
	}
	b.buf = append(b.buf, '[')
	start := 0
	targetPos = 0
	pdfPos = 0
	for j, glyph := range glyphs {
		if j == len(glyphs)-1 {
			break
		}
		var pdfW int
		if !vertical || !glyph.Vertical {
			pdfW = int(f*float64(sfnt.GlyphAdvance(glyph.ID)) + 0.5)
			targetPos += f * float64(glyph.XAdvance)
		} else {
			pdfW = -int(math.Round(f * float64(sfnt.GlyphVerticalAdvance(glyph.ID))))
			targetPos += f * float64(glyph.YAdvance)
		}
		adj := int(math.Round(float64(pdfPos+pdfW) - targetPos))
		pdfPos += pdfW - adj
		if adj != 0 {
			b.appendGlyphString(entry, glyphs[start:j+1])
			b.buf = strconv.AppendInt(b.buf, int64(adj), 10)
			start = j + 1
		}
	}
	if start < len(glyphs) {
		b.appendGlyphString(entry, glyphs[start:])
	}
	b.buf = append(b.buf, "]TJ"...)
	b.state.textDirty = true
}

// appendGlyphString 将字形序列按标准字体WinAnsi或子集CID双字节写入PDF字面量串
// 入参: entry 字体登记项, glyphs 字形切片
func (b *ContentBuilder) appendGlyphString(entry *FontEntry, glyphs []TextGlyph) {
	b.buf = append(b.buf, '(')
	if entry.StandardName != "" {
		for _, glyph := range glyphs {
			s := norm.NFC.String(glyph.Text)
			for _, r := range s {
				c, ok := charmap.Windows1252.EncodeRune(r)
				if !ok && strings.TrimSpace(glyph.Text) == "" {
					c = ' '
				}
				b.appendEscapedByte(c)
			}
		}
		b.buf = append(b.buf, ')')
		return
	}
	var local map[uint16]uint16
	if b.localGlyphMaps != nil {
		local = b.localGlyphMaps[entry]
	}
	if local == nil {
		if b.localGlyphMaps == nil {
			b.localGlyphMaps = make(map[*FontEntry]map[uint16]uint16, 8)
		}
		local = make(map[uint16]uint16, 64)
		b.localGlyphMaps[entry] = local
	}
	for _, glyph := range glyphs {
		gid, ok := local[glyph.ID]
		if !ok {
			gid = entry.MapGlyph(glyph.ID)
			local[glyph.ID] = gid
		}
		b.appendEscapedByte(byte(gid >> 8))
		b.appendEscapedByte(byte(gid))
	}
	b.buf = append(b.buf, ')')
}

// appendEscapedByte 向PDF字面量字符串追加单个转义字节
// 入参: c 字节值
func (b *ContentBuilder) appendEscapedByte(c byte) {
	switch c {
	case '\n':
		b.buf = append(b.buf, '\\', 'n')
	case '\r':
		b.buf = append(b.buf, '\\', 'r')
	case '\t':
		b.buf = append(b.buf, '\\', 't')
	case '\b':
		b.buf = append(b.buf, '\\', 'b')
	case '\f':
		b.buf = append(b.buf, '\\', 'f')
	case '\\', '(', ')':
		b.buf = append(b.buf, '\\', c)
	default:
		b.buf = append(b.buf, c)
	}
}

// appendMatrixOp 追加6参数PDF仿射变换操作符
// 入参: m 仿射变换矩阵, op 操作符文本(含前导空格)
func (b *ContentBuilder) appendMatrixOp(m gfxgo.Matrix, op string) {
	p := m.AffineParams()
	b.buf = append(b.buf, ' ')
	b.buf = appendCompactFloatBytes(b.buf, p[0], 6)
	b.buf = append(b.buf, ' ')
	b.buf = appendCompactFloatBytes(b.buf, p[1], 6)
	b.buf = append(b.buf, ' ')
	b.buf = appendCompactFloatBytes(b.buf, p[2], 6)
	b.buf = append(b.buf, ' ')
	b.buf = appendCompactFloatBytes(b.buf, p[3], 6)
	b.buf = append(b.buf, ' ')
	b.buf = appendCompactFloatBytes(b.buf, p[4], 4)
	b.buf = append(b.buf, ' ')
	b.buf = appendCompactFloatBytes(b.buf, p[5], 4)
	b.buf = append(b.buf, op...)
}

// appendPathAndFill 追加路径与填充操作符
// 入参: path 几何路径, m 变换矩阵, evenOdd 是否奇偶填充规则
func (b *ContentBuilder) appendPathAndFill(path gfxgo.Path, m gfxgo.Matrix, evenOdd bool) {
	b.appendPath(path, m, false, false)
	if evenOdd {
		b.buf = append(b.buf, " f*"...)
	} else {
		b.buf = append(b.buf, " f"...)
	}
}

// appendPath 追加变换后的PDF路径指令，对轴对齐矩形输出紧凑re指令
// 入参: path 几何路径, m 变换矩阵, stripTrailingClose 是否剥离尾部闭合符, requireClosed 是否要求显式闭合
// 返回: bool 路径是否以闭合指令结尾
func (b *ContentBuilder) appendPath(path gfxgo.Path, m gfxgo.Matrix, stripTrailingClose, requireClosed bool) bool {
	if rect, ok := transformedAxisRect(path, m, requireClosed); ok {
		b.buf = append(b.buf, ' ')
		b.buf = appendCompactFloatBytes(b.buf, rect.Min.X, 4)
		b.buf = append(b.buf, ' ')
		b.buf = appendCompactFloatBytes(b.buf, rect.Min.Y, 4)
		b.buf = append(b.buf, ' ')
		b.buf = appendCompactFloatBytes(b.buf, rect.Width(), 4)
		b.buf = append(b.buf, ' ')
		b.buf = appendCompactFloatBytes(b.buf, rect.Height(), 4)
		b.buf = append(b.buf, " re"...)
		return false
	}
	var closed bool
	b.buf, closed = appendTransformedPathPDF(b.buf, path, m, stripTrailingClose)
	return closed
}
