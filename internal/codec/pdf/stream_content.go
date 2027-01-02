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

package pdf

import (
	"cmp"
	"image/color"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/pdfgo"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/unicode/norm"
)

// SimplePathMove等常量标识零中间分配PDF路径快路的操作段类型
const (
	SimplePathMove uint8 = iota
	SimplePathLine
	SimplePathQuad
	SimplePathCubic
	SimplePathClose
)

// defaultPDFDashes 保存PDF页面默认无虚线状态只读切片，避免每页重复分配
var defaultPDFDashes = []float64{0}

// SimplePathSeg 保存已变换到PDF毫米坐标的单条路径段，供ContentBuilder直接流式写出
type SimplePathSeg struct {
	Verb   uint8
	X0, Y0 float64
	X1, Y1 float64
	X2, Y2 float64
}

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

// TextScopeMark 保存顺序构建原生文字外层作用域的回滚与闭合状态
type TextScopeMark struct {
	active         bool
	savedBufLen    int
	savedSpans     int
	savedState     contentGState
	hasClip        bool
	hasActualText  bool
	hasStyle       bool
	prevForcedMode bool
	prevMode       int
	prevOverrideGS bool
	addedGS        pdfgo.Name
}

// ContentBuilder 单遍构建PDF页面或Form内容流，直接完成文字合并、伪粗体、ActualText与矢量裁剪
type ContentBuilder struct {
	sink             ContentResourceSink
	buf              []byte
	resources        ContentResources
	state            contentGState
	inText           bool
	spanCount        int
	localGlyphMaps   map[*FontEntry]map[uint16]uint16
	forcedTextMode   bool
	forcedRenderMode int
	forcedTextGS     bool
	dashScratch      []float64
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
	b.buf = pdfgo.AppendNumber(b.buf, PtPerMM, 7)
	b.buf = append(b.buf, " 0 0 "...)
	b.buf = pdfgo.AppendNumber(b.buf, PtPerMM, 7)
	b.buf = append(b.buf, " 0 0 cm"...)
	return b
}

// defaultPageGState 返回ISO 32000-1页面默认图形状态
// 返回: contentGState 页面默认图形状态
func defaultPageGState() contentGState {
	return contentGState{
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
		dashes:         defaultPDFDashes,
		textPos:        gfxgo.Identity(),
		textRenderMode: 0,
	}
}

// NewContentBuilder 创建页面内容流构建器并按ISO 32000-1页面默认值初始化图形状态
// 入参: sink 全局资源登记回调
// 返回: *ContentBuilder 内容流构建器
func NewContentBuilder(sink ContentResourceSink) *ContentBuilder {
	return newContentBuilder(sink, defaultPageGState())
}

// NewFormContentBuilder 创建Form XObject内容流构建器，不假设继承自调用点的图形状态为默认值
// 入参: sink 全局资源登记回调
// 返回: *ContentBuilder Form内容流构建器
func NewFormContentBuilder(sink ContentResourceSink) *ContentBuilder {
	return newContentBuilder(sink, unknownGState())
}

// appendCoord 按数值量级紧凑格式化PDF坐标或尺寸，常规毫米坐标保留3位小数，小于1毫米保留4位小数
// 入参: dst 目标字节切片, v 数值
// 返回: []byte 追加后的字节切片
func appendCoord(dst []byte, v float64) []byte {
	prec := 3
	if math.Abs(v) < 1 {
		prec = 4
	}
	return pdfgo.AppendNumber(dst, v, prec)
}

// appendColorChannel 紧凑格式化8位归一化颜色通道，3位小数可逐bit无损还原256级灰阶与RGB
// 入参: dst 目标字节切片, v 归一化颜色通道
// 返回: []byte 追加后的字节切片
func appendColorChannel(dst []byte, v float64) []byte {
	return pdfgo.AppendNumber(dst, v, 3)
}

// appendMatrixLinear 按量级紧凑格式化PDF仿射矩阵线性分量，兼顾旋转精度与内容流体积
// 入参: dst 目标字节切片, v 矩阵分量
// 返回: []byte 追加后的字节切片
func appendMatrixLinear(dst []byte, v float64) []byte {
	prec := 6
	if math.Abs(v) >= 1 {
		prec = 5
	}
	return pdfgo.AppendNumber(dst, v, prec)
}

// appendClipPathOps 将PDF页面坐标系裁剪路径转为紧凑PDF裁剪指令并追加W n
// 入参: dst 目标缓冲, clip 裁剪路径
// 返回: []byte 追加后的缓冲
func appendClipPathOps(dst []byte, clip gfxgo.Path) []byte {
	return appendClipPathOpsRule(dst, clip, false)
}

// appendClipPathOpsRule 将PDF页面坐标系裁剪路径转为紧凑PDF裁剪指令并按绕数规则追加W n或W* n
// 入参: dst 目标缓冲, clip 裁剪路径, evenOdd 是否采用奇偶规则裁剪
// 返回: []byte 追加后的缓冲
func appendClipPathOpsRule(dst []byte, clip gfxgo.Path, evenOdd bool) []byte {
	clipOp := " W n"
	if evenOdd {
		clipOp = " W* n"
	}
	if rect, ok := transformedAxisRect(clip, gfxgo.Identity(), false); ok {
		dst = append(dst, ' ')
		dst = appendCoord(dst, rect.Min.X)
		dst = append(dst, ' ')
		dst = appendCoord(dst, rect.Min.Y)
		dst = append(dst, ' ')
		dst = appendCoord(dst, rect.Width())
		dst = append(dst, ' ')
		dst = appendCoord(dst, rect.Height())
		dst = append(dst, " re"...)
		return append(dst, clipOp...)
	}
	dst, _ = appendTransformedPathPDF(dst, clip, gfxgo.Identity(), false)
	return append(dst, clipOp...)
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
			dst = appendCoord(dst, p.X)
			dst = append(dst, ' ')
			dst = appendCoord(dst, p.Y)
			dst = append(dst, " m"...)
			prev, start = p, p
		case gfxgo.VerbLine:
			p := m.TransformPoint(seg.P0)
			dst = append(dst, ' ')
			dst = appendCoord(dst, p.X)
			dst = append(dst, ' ')
			dst = appendCoord(dst, p.Y)
			dst = append(dst, " l"...)
			prev = p
		case gfxgo.VerbQuad:
			cp := m.TransformPoint(seg.P0)
			end := m.TransformPoint(seg.P1)
			c1 := gfxgo.Pt(prev.X+2*(cp.X-prev.X)/3, prev.Y+2*(cp.Y-prev.Y)/3)
			c2 := gfxgo.Pt(end.X+2*(cp.X-end.X)/3, end.Y+2*(cp.Y-end.Y)/3)
			dst = append(dst, ' ')
			dst = appendCoord(dst, c1.X)
			dst = append(dst, ' ')
			dst = appendCoord(dst, c1.Y)
			dst = append(dst, ' ')
			dst = appendCoord(dst, c2.X)
			dst = append(dst, ' ')
			dst = appendCoord(dst, c2.Y)
			dst = append(dst, ' ')
			dst = appendCoord(dst, end.X)
			dst = append(dst, ' ')
			dst = appendCoord(dst, end.Y)
			dst = append(dst, " c"...)
			prev = end
		case gfxgo.VerbCubic:
			c1 := m.TransformPoint(seg.P0)
			c2 := m.TransformPoint(seg.P1)
			end := m.TransformPoint(seg.P2)
			dst = append(dst, ' ')
			dst = appendCoord(dst, c1.X)
			dst = append(dst, ' ')
			dst = appendCoord(dst, c1.Y)
			dst = append(dst, ' ')
			dst = appendCoord(dst, c2.X)
			dst = append(dst, ' ')
			dst = appendCoord(dst, c2.Y)
			dst = append(dst, ' ')
			dst = appendCoord(dst, end.X)
			dst = append(dst, ' ')
			dst = appendCoord(dst, end.Y)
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

// simplePathAxisRect 识别已变换简单路径段是否为单一轴对齐矩形以启用紧凑re操作符
// 入参: segs PDF毫米坐标路径段, requireClosed 是否要求显式闭合
// 返回: gfxgo.Rect 矩形范围, bool 是否为单一轴对齐矩形
func simplePathAxisRect(segs []SimplePathSeg, requireClosed bool) (gfxgo.Rect, bool) {
	if len(segs) < 4 || len(segs) > 6 {
		return gfxgo.Rect{}, false
	}
	var pts [5]gfxgo.Point
	n := 0
	closed := false
	for _, seg := range segs {
		switch seg.Verb {
		case SimplePathMove:
			if n != 0 {
				return gfxgo.Rect{}, false
			}
			pts[0] = gfxgo.Pt(seg.X0, seg.Y0)
			n = 1
		case SimplePathLine:
			if closed || n == 0 || n >= 5 {
				return gfxgo.Rect{}, false
			}
			pts[n] = gfxgo.Pt(seg.X0, seg.Y0)
			n++
		case SimplePathClose:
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

// appendTextStrokeStylePrefix 追加文本描边线宽、线端、线接、虚线与描边色PDF指令
// 入参: dst 目标字节切片, style 文本描边样式
// 返回: []byte 追加后的字节切片
func appendTextStrokeStylePrefix(dst []byte, style TextStrokeStyle) []byte {
	dst = append(dst, ' ')
	dst = appendCoord(dst, style.LineWidth)
	dst = append(dst, " w"...)
	lineCap := 0
	switch style.LineCap {
	case gfxgo.CapRound:
		lineCap = 1
	case gfxgo.CapSquare:
		lineCap = 2
	}
	dst = append(dst, ' ', byte('0'+lineCap), ' ', 'J')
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
	dst = append(dst, ' ', byte('0'+lineJoin), ' ', 'j')
	if lineJoin == 0 {
		dst = append(dst, ' ')
		dst = appendCoord(dst, miterLimit)
		dst = append(dst, " M"...)
	}
	var dashBuf [16]float64
	dashPhase, arr := normalizePDFDashInto(dashBuf[:0], style.DashOffset, style.Dashes)
	dst = appendPDFDash(dst, dashPhase, arr)
	c := style.StrokeColor
	if c.A == 0 {
		dst = append(dst, " 0 G"...)
	} else if c.R == c.G && c.G == c.B {
		dst = append(dst, ' ')
		dst = appendColorChannel(dst, unpremultiplyChannel(c.R, c.A))
		dst = append(dst, " G"...)
	} else {
		dst = append(dst, ' ')
		dst = appendColorChannel(dst, unpremultiplyChannel(c.R, c.A))
		dst = append(dst, ' ')
		dst = appendColorChannel(dst, unpremultiplyChannel(c.G, c.A))
		dst = append(dst, ' ')
		dst = appendColorChannel(dst, unpremultiplyChannel(c.B, c.A))
		dst = append(dst, " RG"...)
	}
	return dst
}

// isPrintableASCII 检查字符串是否全部由可由WinAnsiEncoding直接表达的ASCII可打印字符组成
// 入参: s 输入字符串
// 返回: bool 是否全为可打印ASCII
func isPrintableASCII(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7E {
			return false
		}
	}
	return true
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

// normalizeDashPhaseInto 复用调用方缓冲按完整周期归约PDF虚线数组与相位至非负半开区间
// 入参: dst 复用目标切片, dashPhase 虚线相位, dashArray 虚线数组
// 返回: float64 归约后的相位, []float64 偶数周期有效虚线数组
func normalizeDashPhaseInto(dst []float64, dashPhase float64, dashArray []float64) (float64, []float64) {
	if len(dashArray) == 0 {
		return 0, nil
	}
	half := 0.0
	for _, d := range dashArray {
		if !finite(d) || d < 0 {
			return 0, nil
		}
		half += d
	}
	total := half
	odd := len(dashArray)%2 == 1
	if odd {
		total = half * 2
	}
	if !finite(total) || total <= 0 {
		return 0, nil
	}
	arr := dashArray
	if odd {
		need := len(dashArray) * 2
		if cap(dst) >= need {
			dst = dst[:need]
		} else {
			dst = make([]float64, need)
		}
		copy(dst, dashArray)
		copy(dst[len(dashArray):], dashArray)
		arr = dst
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

// normalizePDFDashInto 复用调用方缓冲归约PDF虚线数组与相位，全零时退化为实线
// 入参: dst 复用目标切片, dashPhase 虚线相位, dashArray 虚线数组
// 返回: float64 归约后的相位, []float64 有效非全零虚线数组
func normalizePDFDashInto(dst []float64, dashPhase float64, dashArray []float64) (float64, []float64) {
	dashPhase, arr := normalizeDashPhaseInto(dst, dashPhase, dashArray)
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
		dst = pdfgo.AppendNumber(dst, d, 4)
	}
	dst = append(dst, "] "...)
	dst = pdfgo.AppendNumber(dst, dashPhase, 4)
	return append(dst, " d"...)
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

// Reset 清空资源集合并保留底层映射容量供跨页复用
func (r *ContentResources) Reset() {
	clear(r.Fonts)
	clear(r.XObjects)
	clear(r.ExtGStates)
	clear(r.Patterns)
}

// Clone 复制当前引用的非空资源子表，供异步写出与页面复用隔离
// 返回: *ContentResources 独立资源副本
func (r *ContentResources) Clone() *ContentResources {
	out := &ContentResources{}
	if len(r.Fonts) > 0 {
		out.Fonts = maps.Clone(r.Fonts)
	}
	if len(r.XObjects) > 0 {
		out.XObjects = maps.Clone(r.XObjects)
	}
	if len(r.ExtGStates) > 0 {
		out.ExtGStates = maps.Clone(r.ExtGStates)
	}
	if len(r.Patterns) > 0 {
		out.Patterns = maps.Clone(r.Patterns)
	}
	return out
}

// AppendKey 零分配将确定性资源签名追加到目标切片，复用调用方排序缓冲
// 入参: dst 目标字节切片, sortScratch 可选排序复用切片指针
// 返回: []byte 追加签名后的切片
func (r *ContentResources) AppendKey(dst []byte, sortScratch *[]pdfgo.Name) []byte {
	var stackKeys [16]pdfgo.Name
	appendMap := func(tag byte, m map[pdfgo.Name]pdfgo.Reference) {
		if len(m) == 0 {
			return
		}
		dst = append(dst, tag)
		if len(m) == 1 {
			for k, v := range m {
				dst = append(dst, k...)
				dst = append(dst, '=')
				dst = strconv.AppendInt(dst, v.Number, 10)
				dst = append(dst, ';')
			}
			return
		}
		var keys []pdfgo.Name
		if sortScratch != nil {
			keys = (*sortScratch)[:0]
		} else if len(m) <= len(stackKeys) {
			keys = stackKeys[:0]
		} else {
			keys = make([]pdfgo.Name, 0, len(m))
		}
		for k := range m {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, func(a, b pdfgo.Name) int { return cmp.Compare(a, b) })
		for _, k := range keys {
			dst = append(dst, k...)
			dst = append(dst, '=')
			dst = strconv.AppendInt(dst, m[k].Number, 10)
			dst = append(dst, ';')
		}
		if sortScratch != nil {
			*sortScratch = keys[:0]
		}
	}
	appendMap('F', r.Fonts)
	appendMap('X', r.XObjects)
	appendMap('G', r.ExtGStates)
	appendMap('P', r.Patterns)
	return dst
}

// Key 生成确定性资源签名，用于跨页共享完全相同的Resources间接对象
// 返回: string 资源签名字符串
func (r *ContentResources) Key() string {
	var buf [256]byte
	return string(r.AppendKey(buf[:0], nil))
}

// Reset 重置页面内容流构建器以便工作协程跨页复用缓冲、资源表与局部字形映射缓存
func (b *ContentBuilder) Reset() {
	if cap(b.buf) > 1<<20 {
		b.buf = make([]byte, 0, 1024)
	} else {
		b.buf = b.buf[:0]
	}
	b.buf = pdfgo.AppendNumber(b.buf, PtPerMM, 7)
	b.buf = append(b.buf, " 0 0 "...)
	b.buf = pdfgo.AppendNumber(b.buf, PtPerMM, 7)
	b.buf = append(b.buf, " 0 0 cm"...)
	b.resources.Reset()
	b.state = defaultPageGState()
	b.inText = false
	b.spanCount = 0
	b.forcedTextMode = false
	b.forcedRenderMode = 0
	b.forcedTextGS = false
	if cap(b.dashScratch) > 64 {
		b.dashScratch = nil
	} else {
		b.dashScratch = b.dashScratch[:0]
	}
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
	return b.spanCount
}

// EndText 闭合当前活跃的PDF文字对象并在非零渲染模式时复位0 Tr
func (b *ContentBuilder) EndText() {
	if !b.inText {
		return
	}
	if b.state.textRenderMode > 0 {
		b.buf = append(b.buf, " 0 Tr"...)
		b.state.textRenderMode = 0
	}
	b.buf = append(b.buf, " ET"...)
	b.inText = false
}

// appendSimplePathOps 将已变换的PDF毫米坐标路径段流式追加到内容流，自动优化矩形re、二次转三次曲线与尾部h剥离
// 入参: segs PDF毫米坐标路径段, stripTrailingClose 是否剥离尾部h, requireClosed 矩形快路是否要求显式闭合, closeOpen 是否自动闭合开放子路径
// 返回: bool 尾部是否含闭合指令
func (b *ContentBuilder) appendSimplePathOps(segs []SimplePathSeg, stripTrailingClose, requireClosed, closeOpen bool) bool {
	if rect, ok := simplePathAxisRect(segs, requireClosed); ok {
		b.buf = append(b.buf, ' ')
		b.buf = appendCoord(b.buf, rect.Min.X)
		b.buf = append(b.buf, ' ')
		b.buf = appendCoord(b.buf, rect.Min.Y)
		b.buf = append(b.buf, ' ')
		b.buf = appendCoord(b.buf, rect.Width())
		b.buf = append(b.buf, ' ')
		b.buf = appendCoord(b.buf, rect.Height())
		b.buf = append(b.buf, " re"...)
		return false
	}
	dst := b.buf
	var prevX, prevY, startX, startY float64
	open := false
	lastClosed := false
	lastCloseOffset := -1
	for _, seg := range segs {
		if closeOpen && seg.Verb == SimplePathMove && open {
			lastCloseOffset = len(dst)
			dst = append(dst, " h"...)
			open = false
		}
		lastClosed = false
		lastCloseOffset = -1
		switch seg.Verb {
		case SimplePathMove:
			dst = append(dst, ' ')
			dst = appendCoord(dst, seg.X0)
			dst = append(dst, ' ')
			dst = appendCoord(dst, seg.Y0)
			dst = append(dst, " m"...)
			prevX, prevY, startX, startY = seg.X0, seg.Y0, seg.X0, seg.Y0
			open = true
		case SimplePathLine:
			dst = append(dst, ' ')
			dst = appendCoord(dst, seg.X0)
			dst = append(dst, ' ')
			dst = appendCoord(dst, seg.Y0)
			dst = append(dst, " l"...)
			prevX, prevY = seg.X0, seg.Y0
			open = true
		case SimplePathQuad:
			c1x := prevX + 2*(seg.X0-prevX)/3
			c1y := prevY + 2*(seg.Y0-prevY)/3
			c2x := seg.X1 + 2*(seg.X0-seg.X1)/3
			c2y := seg.Y1 + 2*(seg.Y0-seg.Y1)/3
			dst = append(dst, ' ')
			dst = appendCoord(dst, c1x)
			dst = append(dst, ' ')
			dst = appendCoord(dst, c1y)
			dst = append(dst, ' ')
			dst = appendCoord(dst, c2x)
			dst = append(dst, ' ')
			dst = appendCoord(dst, c2y)
			dst = append(dst, ' ')
			dst = appendCoord(dst, seg.X1)
			dst = append(dst, ' ')
			dst = appendCoord(dst, seg.Y1)
			dst = append(dst, " c"...)
			prevX, prevY = seg.X1, seg.Y1
			open = true
		case SimplePathCubic:
			dst = append(dst, ' ')
			dst = appendCoord(dst, seg.X0)
			dst = append(dst, ' ')
			dst = appendCoord(dst, seg.Y0)
			dst = append(dst, ' ')
			dst = appendCoord(dst, seg.X1)
			dst = append(dst, ' ')
			dst = appendCoord(dst, seg.Y1)
			dst = append(dst, ' ')
			dst = appendCoord(dst, seg.X2)
			dst = append(dst, ' ')
			dst = appendCoord(dst, seg.Y2)
			dst = append(dst, " c"...)
			prevX, prevY = seg.X2, seg.Y2
			open = true
		case SimplePathClose:
			lastCloseOffset = len(dst)
			dst = append(dst, " h"...)
			lastClosed = true
			prevX, prevY = startX, startY
			open = false
		}
	}
	if closeOpen && open {
		lastCloseOffset = len(dst)
		dst = append(dst, " h"...)
		lastClosed = true
	}
	if stripTrailingClose && lastClosed && lastCloseOffset >= 0 {
		b.buf = dst[:lastCloseOffset]
		return true
	}
	b.buf = dst
	return lastClosed
}

// RenderSimplePath 零中间Path分配直接将已变换到PDF毫米坐标的路径段写出为紧凑PDF绘制指令，支持矩形或路径裁剪
// 入参: segs PDF毫米坐标路径段, style 纯色填充或描边样式, closeOpen 仅填充时是否自动闭合开放子路径, hasClipRect 是否施加轴对齐矩形裁剪, clipRect 矩形裁剪区域, clipPath 非矩形裁剪路径
func (b *ContentBuilder) RenderSimplePath(segs []SimplePathSeg, style PathStyle, closeOpen, hasClipRect bool, clipRect gfxgo.Rect, clipPath gfxgo.Path) {
	if len(segs) == 0 {
		return
	}
	b.EndText()
	hasClip := hasClipRect || !clipPath.Empty()
	var saved contentGState
	if hasClip {
		saved = b.cloneState()
		b.buf = append(b.buf, " q"...)
		if hasClipRect {
			b.buf = append(b.buf, ' ')
			b.buf = appendCoord(b.buf, clipRect.Min.X)
			b.buf = append(b.buf, ' ')
			b.buf = appendCoord(b.buf, clipRect.Min.Y)
			b.buf = append(b.buf, ' ')
			b.buf = appendCoord(b.buf, clipRect.Width())
			b.buf = append(b.buf, ' ')
			b.buf = appendCoord(b.buf, clipRect.Height())
			b.buf = append(b.buf, " re W n"...)
		} else {
			b.buf = appendClipPathOps(b.buf, clipPath)
		}
	}
	id := gfxgo.Identity()
	if style.HasFill && !style.HasStroke {
		b.setFill(style.Fill, id)
		b.appendSimplePathOps(segs, false, false, closeOpen)
		if style.FillRule == gfxgo.FillEvenOdd {
			b.buf = append(b.buf, " f*"...)
		} else {
			b.buf = append(b.buf, " f"...)
		}
	} else if !style.HasFill && style.HasStroke {
		b.setStroke(style.Stroke, id)
		b.setStrokeStyle(style.Style)
		closed := b.appendSimplePathOps(segs, true, true, false)
		if closed {
			b.buf = append(b.buf, " s"...)
		} else {
			b.buf = append(b.buf, " S"...)
		}
	} else if style.HasFill && style.HasStroke {
		sameAlpha := style.Fill.Kind == gfxgo.PaintSolid && style.Stroke.Kind == gfxgo.PaintSolid && style.Fill.Color.ToRGBA8().A == style.Stroke.Color.ToRGBA8().A
		if sameAlpha {
			b.setFill(style.Fill, id)
			b.setStroke(style.Stroke, id)
			b.setStrokeStyle(style.Style)
			closed := b.appendSimplePathOps(segs, true, true, false)
			if closed {
				b.buf = append(b.buf, " b"...)
			} else {
				b.buf = append(b.buf, " B"...)
			}
			if style.FillRule == gfxgo.FillEvenOdd {
				b.buf = append(b.buf, '*')
			}
		} else {
			b.setFill(style.Fill, id)
			b.appendSimplePathOps(segs, false, false, closeOpen)
			if style.FillRule == gfxgo.FillEvenOdd {
				b.buf = append(b.buf, " f*"...)
			} else {
				b.buf = append(b.buf, " f"...)
			}
			b.setStroke(style.Stroke, id)
			b.setStrokeStyle(style.Style)
			closed := b.appendSimplePathOps(segs, true, true, false)
			if closed {
				b.buf = append(b.buf, " s"...)
			} else {
				b.buf = append(b.buf, " S"...)
			}
		}
	}
	if hasClip {
		b.buf = append(b.buf, " Q"...)
		b.state = saved
	}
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
				var dashBuf [16]float64
				st.DashOffset, st.Dashes = normalizeDashPhaseInto(dashBuf[:0], st.DashOffset, st.Dashes)
				if len(st.Dashes) > 0 && scale != 1 {
					var scaled []float64
					if len(st.Dashes) <= len(dashBuf) {
						scaled = dashBuf[:len(st.Dashes)]
					} else {
						scaled = make([]float64, len(st.Dashes))
					}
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
	b.spanCount++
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
	if b.forcedTextMode {
		b.setTextRenderMode(b.forcedRenderMode)
	} else if fauxBold > 0 {
		b.setTextRenderMode(2)
		b.setStroke(fill, m)
		b.setLineWidth(fauxBold * size * 2)
		b.setLineCap(gfxgo.CapRound)
		b.setLineJoin(gfxgo.JoinRound, 10)
		b.setDashes(0, nil)
	} else {
		b.setTextRenderMode(0)
	}
	b.writeGlyphs(vertical, glyphs)
}

// BeginNativeTextScope 按从外到内顺序追加裁剪、ActualText与文本描边样式前缀，零memmove替代事后insertBytes
// 入参: clip 页面坐标系裁剪路径, actualText 可选ActualText原文, style 可选文本渲染与描边样式
// 返回: TextScopeMark 用于闭合或无字形时截断回滚的作用域标记
func (b *ContentBuilder) BeginNativeTextScope(clip gfxgo.Path, actualText string, style *TextStrokeStyle) TextScopeMark {
	return b.BeginNativeTextScopeWithRule(clip, false, actualText, style)
}

// BeginNativeTextScopeWithRule 按指定绕数规则追加裁剪、ActualText与文本描边样式前缀，支持非零与奇偶裁剪
// 入参: clip 页面坐标系裁剪路径, clipEvenOdd 是否采用奇偶规则裁剪, actualText 可选ActualText原文, style 可选文本渲染与描边样式
// 返回: TextScopeMark 用于闭合或无字形时截断回滚的作用域标记
func (b *ContentBuilder) BeginNativeTextScopeWithRule(clip gfxgo.Path, clipEvenOdd bool, actualText string, style *TextStrokeStyle) TextScopeMark {
	hasClip := !clip.Empty()
	var encodedActual pdfgo.String
	hasActual := false
	if actualText != "" {
		if enc, err := pdfgo.EncodeTextString(actualText); err == nil {
			encodedActual = enc
			hasActual = true
		}
	}
	hasStyle := style != nil && style.RenderMode >= 0 && style.RenderMode <= 7
	if !hasClip && !hasActual && !hasStyle {
		return TextScopeMark{}
	}
	b.EndText()
	mark := TextScopeMark{
		active:         true,
		savedBufLen:    len(b.buf),
		savedSpans:     b.spanCount,
		savedState:     b.cloneState(),
		hasClip:        hasClip,
		hasActualText:  hasActual,
		hasStyle:       hasStyle,
		prevForcedMode: b.forcedTextMode,
		prevMode:       b.forcedRenderMode,
		prevOverrideGS: b.forcedTextGS,
	}
	if hasClip {
		b.buf = append(b.buf, " q"...)
		b.buf = appendClipPathOpsRule(b.buf, clip, clipEvenOdd)
	}
	if hasActual {
		b.buf = append(b.buf, " /Span<</ActualText"...)
		b.buf = pdfgo.AppendString(b.buf, []byte(encodedActual))
		b.buf = append(b.buf, ">>BDC"...)
	}
	if hasStyle {
		b.buf = append(b.buf, " q"...)
		if style.RenderMode == 1 || style.RenderMode == 2 {
			b.buf = appendTextStrokeStylePrefix(b.buf, *style)
			c := style.StrokeColor
			if style.RenderMode == 2 && style.HasFill {
				if style.FillAlpha != c.A || c.A != 255 {
					gsName, gsRef := b.sink.OpacityPairGS(style.FillAlpha, c.A)
					if b.resources.ExtGStates == nil || b.resources.ExtGStates[gsName] == (pdfgo.Reference{}) {
						mark.addedGS = gsName
					}
					b.addExtGState(gsName, gsRef)
					b.buf = append(b.buf, " /"...)
					b.buf = append(b.buf, gsName...)
					b.buf = append(b.buf, " gs"...)
					if style.FillAlpha != c.A {
						b.forcedTextGS = true
					} else {
						b.state.alpha = c.A
						b.state.alphaValid = true
					}
				}
			} else if style.RenderMode == 1 || !style.HasFill {
				if c.A != 255 || !b.state.alphaValid || b.state.alpha != c.A {
					gsName, gsRef := b.sink.OpacityGS(c.A)
					if b.resources.ExtGStates == nil || b.resources.ExtGStates[gsName] == (pdfgo.Reference{}) {
						mark.addedGS = gsName
					}
					b.addExtGState(gsName, gsRef)
					b.buf = append(b.buf, " /"...)
					b.buf = append(b.buf, gsName...)
					b.buf = append(b.buf, " gs"...)
				}
				b.forcedTextGS = true
			}
		}
		b.forcedTextMode = true
		b.forcedRenderMode = style.RenderMode
	}
	return mark
}

// EndNativeTextScope 闭合顺序文字作用域，若作用域内未输出任何可见字形则直接截断回滚缓冲与状态
// 入参: mark 作用域标记, hasGlyphs 是否实际输出了字形
func (b *ContentBuilder) EndNativeTextScope(mark TextScopeMark, hasGlyphs bool) {
	if !mark.active {
		return
	}
	b.forcedTextMode = mark.prevForcedMode
	b.forcedRenderMode = mark.prevMode
	b.forcedTextGS = mark.prevOverrideGS
	if !hasGlyphs {
		b.inText = false
		b.buf = b.buf[:mark.savedBufLen]
		b.spanCount = mark.savedSpans
		b.state = mark.savedState
		if mark.addedGS != "" && b.resources.ExtGStates != nil {
			delete(b.resources.ExtGStates, mark.addedGS)
		}
		return
	}
	b.EndText()
	if mark.hasStyle {
		b.buf = append(b.buf, " Q"...)
	}
	if mark.hasActualText {
		b.buf = append(b.buf, " EMC"...)
	}
	if mark.hasClip {
		b.buf = append(b.buf, " Q"...)
	}
	if mark.hasStyle || mark.hasClip {
		b.state = mark.savedState
	}
}

// WriteInvisibleActualText 使用内置标准Type1字体在指定位置写出3 Tr不可见ActualText层，优先保留真实ASCII编码并消除硬编码占位字母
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
	b.buf = append(b.buf, " q"...)
	if !clip.Empty() {
		b.buf = appendClipPathOps(b.buf, clip)
	}
	b.buf = append(b.buf, " /Span<</ActualText"...)
	b.buf = pdfgo.AppendString(b.buf, []byte(encoded))
	b.buf = append(b.buf, ">>BDC BT 3 Tr /"...)
	b.buf = append(b.buf, name...)
	b.buf = append(b.buf, ' ')
	b.buf = pdfgo.AppendNumber(b.buf, fontSize, 4)
	b.buf = append(b.buf, " Tf"...)
	b.appendMatrixOp(m, " Tm")
	b.buf = append(b.buf, ' ')
	if isPrintableASCII(text) {
		b.buf = pdfgo.AppendString(b.buf, []byte(text))
	} else {
		b.buf = append(b.buf, "( )"...)
	}
	b.buf = append(b.buf, "Tj 0 Tr ET EMC Q"...)
}

// DrawImage 绘制PDF图像XObject并按需施加原生矢量裁剪，隔离图形状态
// 入参: name XObject资源名, ref XObject引用, imgW 图像像素宽, imgH 图像像素高, m 像素到毫米变换矩阵, clip 页面裁剪路径
func (b *ContentBuilder) DrawImage(name pdfgo.Name, ref pdfgo.Reference, imgW, imgH int, m gfxgo.Matrix, clip gfxgo.Path) {
	b.DrawImageAlpha(name, ref, imgW, imgH, m, clip, 255)
}

// DrawImageAlpha 绘制带常量透明度ExtGState与可选矢量裁剪的PDF图像XObject，支持半透明原始JPEG或PNG零解码直通
// 入参: name XObject资源名, ref XObject引用, imgW 图像像素宽, imgH 图像像素高, m 像素到毫米变换矩阵, clip 页面裁剪路径, alpha 常量不透明度
func (b *ContentBuilder) DrawImageAlpha(name pdfgo.Name, ref pdfgo.Reference, imgW, imgH int, m gfxgo.Matrix, clip gfxgo.Path, alpha uint8) {
	b.DrawImageAlphaWithClipRule(name, ref, imgW, imgH, m, clip, false, alpha)
}

// DrawImageAlphaWithClipRule 绘制带常量透明度ExtGState与可选绕数规则矢量裁剪的PDF图像XObject
// 入参: name XObject资源名, ref XObject引用, imgW 图像像素宽, imgH 图像像素高, m 像素到毫米变换矩阵, clip 页面裁剪路径, clipEvenOdd 是否采用奇偶规则裁剪, alpha 常量不透明度
func (b *ContentBuilder) DrawImageAlphaWithClipRule(name pdfgo.Name, ref pdfgo.Reference, imgW, imgH int, m gfxgo.Matrix, clip gfxgo.Path, clipEvenOdd bool, alpha uint8) {
	b.EndText()
	b.addXObject(name, ref)
	b.buf = append(b.buf, " q"...)
	if !clip.Empty() {
		b.buf = appendClipPathOpsRule(b.buf, clip, clipEvenOdd)
	} else {
		p := m.AffineParams()
		if math.Abs(p[1]) > 1e-9 || math.Abs(p[2]) > 1e-9 {
			w, h := float64(imgW), float64(imgH)
			bl := m.TransformPoint(gfxgo.Pt(0, 0))
			br := m.TransformPoint(gfxgo.Pt(w, 0))
			tl := m.TransformPoint(gfxgo.Pt(0, h))
			tr := m.TransformPoint(gfxgo.Pt(w, h))
			b.buf = append(b.buf, ' ')
			b.buf = appendCoord(b.buf, bl.X)
			b.buf = append(b.buf, ' ')
			b.buf = appendCoord(b.buf, bl.Y)
			b.buf = append(b.buf, " m "...)
			b.buf = appendCoord(b.buf, tl.X)
			b.buf = append(b.buf, ' ')
			b.buf = appendCoord(b.buf, tl.Y)
			b.buf = append(b.buf, " l "...)
			b.buf = appendCoord(b.buf, tr.X)
			b.buf = append(b.buf, ' ')
			b.buf = appendCoord(b.buf, tr.Y)
			b.buf = append(b.buf, " l "...)
			b.buf = appendCoord(b.buf, br.X)
			b.buf = append(b.buf, ' ')
			b.buf = appendCoord(b.buf, br.Y)
			b.buf = append(b.buf, " l h W n"...)
		}
	}
	if !b.state.alphaValid || b.state.alpha != alpha {
		gsName, gsRef := b.sink.OpacityGS(alpha)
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

// FillTilingPattern 使用原生PDF彩色Tiling Pattern填充路径，自动管理裁剪栈与不透明度状态
// 入参: name Pattern资源名, ref Pattern流对象引用, path 页面毫米坐标路径, evenOdd 是否奇偶填充规则, clip 可选PDF坐标裁剪路径, alpha 八位透明度
func (b *ContentBuilder) FillTilingPattern(name pdfgo.Name, ref pdfgo.Reference, path gfxgo.Path, evenOdd bool, clip gfxgo.Path, alpha uint8) {
	if path.Empty() || alpha == 0 {
		return
	}
	b.EndText()
	b.addPattern(name, ref)
	hasClip := !clip.Empty()
	var saved contentGState
	if hasClip {
		saved = b.cloneState()
		b.buf = append(b.buf, " q"...)
		b.buf = appendClipPathOps(b.buf, clip)
	}
	b.setAlpha(alpha)
	b.buf = append(b.buf, " /Pattern cs /"...)
	b.buf = append(b.buf, name...)
	b.buf = append(b.buf, " scn"...)
	b.state.fillValid = false
	b.appendPathAndFill(path, gfxgo.Identity(), evenOdd)
	if hasClip {
		b.buf = append(b.buf, " Q"...)
		b.state = saved
	}
}

// cloneState 返回当前只读图形状态快照，dashes保持不可变语义零拷贝共享
// 返回: contentGState 状态副本
func (b *ContentBuilder) cloneState() contentGState {
	return b.state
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
	if b.forcedTextGS {
		return
	}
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

// setFill 设置当前填充颜色或渐变，渐变按统一透明度同步图形状态
// 入参: fill 填充画刷, m 当前矩阵
func (b *ContentBuilder) setFill(fill gfxgo.Paint, m gfxgo.Matrix) {
	if fill.Kind == gfxgo.PaintPattern || fill.Kind == gfxgo.PaintImage {
		return
	}
	if fill.Kind == gfxgo.PaintLinear || fill.Kind == gfxgo.PaintRadial {
		alpha := uint8(255)
		if uniformAlpha, ok := ShadingPaintUniformAlpha(fill); ok {
			alpha = uniformAlpha
		}
		b.setAlpha(alpha)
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
		b.buf = appendColorChannel(b.buf, unpremultiplyChannel(c.R, c.A))
		b.buf = append(b.buf, " g"...)
	} else {
		b.buf = append(b.buf, ' ')
		b.buf = appendColorChannel(b.buf, unpremultiplyChannel(c.R, c.A))
		b.buf = append(b.buf, ' ')
		b.buf = appendColorChannel(b.buf, unpremultiplyChannel(c.G, c.A))
		b.buf = append(b.buf, ' ')
		b.buf = appendColorChannel(b.buf, unpremultiplyChannel(c.B, c.A))
		b.buf = append(b.buf, " rg"...)
	}
	b.setAlpha(c.A)
	b.state.fillColor = c
	b.state.fillValid = true
}

// setStroke 设置当前描边颜色或渐变，渐变按统一透明度同步图形状态
// 入参: stroke 描边画刷, m 当前矩阵
func (b *ContentBuilder) setStroke(stroke gfxgo.Paint, m gfxgo.Matrix) {
	if stroke.Kind == gfxgo.PaintPattern || stroke.Kind == gfxgo.PaintImage {
		return
	}
	if stroke.Kind == gfxgo.PaintLinear || stroke.Kind == gfxgo.PaintRadial {
		alpha := uint8(255)
		if uniformAlpha, ok := ShadingPaintUniformAlpha(stroke); ok {
			alpha = uniformAlpha
		}
		b.setAlpha(alpha)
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
		b.buf = appendColorChannel(b.buf, unpremultiplyChannel(c.R, c.A))
		b.buf = append(b.buf, " G"...)
	} else {
		b.buf = append(b.buf, ' ')
		b.buf = appendColorChannel(b.buf, unpremultiplyChannel(c.R, c.A))
		b.buf = append(b.buf, ' ')
		b.buf = appendColorChannel(b.buf, unpremultiplyChannel(c.G, c.A))
		b.buf = append(b.buf, ' ')
		b.buf = appendColorChannel(b.buf, unpremultiplyChannel(c.B, c.A))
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
	b.buf = appendCoord(b.buf, lineWidth)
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
		b.buf = pdfgo.AppendNumber(b.buf, miterLimit, 4)
		b.buf = append(b.buf, " M"...)
		b.state.miterLimit = miterLimit
	}
}

// setDashes 更新PDF虚线模式及相位
// 入参: dashPhase 虚线相位, dashArray 虚线数组
func (b *ContentBuilder) setDashes(dashPhase float64, dashArray []float64) {
	dashPhase, arr := normalizePDFDashInto(b.dashScratch[:0], dashPhase, dashArray)
	if len(arr) > 0 && cap(arr) <= 64 && len(dashArray)%2 == 1 {
		b.dashScratch = arr[:0]
	}
	if len(arr) == 0 {
		if len(b.state.dashes) == 1 && b.state.dashes[0] == 0 {
			return
		}
		b.buf = append(b.buf, " [] 0 d"...)
		b.state.dashes = defaultPDFDashes
		return
	}
	if len(b.state.dashes) == len(arr)+1 && b.state.dashes[len(arr)] == dashPhase && slices.Equal(b.state.dashes[:len(arr)], arr) {
		return
	}
	b.buf = appendPDFDash(b.buf, dashPhase, arr)
	dashes := make([]float64, len(arr)+1)
	copy(dashes, arr)
	dashes[len(arr)] = dashPhase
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
	b.buf = pdfgo.AppendNumber(b.buf, size, 4)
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
		b.buf = appendCoord(b.buf, d.X)
		b.buf = append(b.buf, ' ')
		b.buf = appendCoord(b.buf, d.Y)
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
	if len(glyphs) == 0 || b.state.font == nil || b.state.fontEntry == nil {
		return
	}
	entry := b.state.fontEntry
	if entry.StandardName != "" && (b.state.font.SFNT == nil || b.state.font.SFNT.UnitsPerEm() == 0) {
		b.appendGlyphString(entry, glyphs)
		b.buf = append(b.buf, "Tj"...)
		b.state.textDirty = true
		return
	}
	if b.state.font.SFNT == nil || b.state.font.SFNT.UnitsPerEm() == 0 {
		return
	}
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
			pdfW = int(math.Round(f * float64(sfnt.GlyphAdvance(glyph.ID))))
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
			pdfW = int(math.Round(f * float64(sfnt.GlyphAdvance(glyph.ID))))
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
		if glyph.Text != "" {
			if r, sz := utf8.DecodeRuneInString(glyph.Text); sz == len(glyph.Text) && r != utf8.RuneError && r != '\uFFFD' {
				entry.BindUnicode(glyph.ID, r)
			}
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
	b.buf = appendMatrixLinear(b.buf, p[0])
	b.buf = append(b.buf, ' ')
	b.buf = appendMatrixLinear(b.buf, p[1])
	b.buf = append(b.buf, ' ')
	b.buf = appendMatrixLinear(b.buf, p[2])
	b.buf = append(b.buf, ' ')
	b.buf = appendMatrixLinear(b.buf, p[3])
	b.buf = append(b.buf, ' ')
	b.buf = appendCoord(b.buf, p[4])
	b.buf = append(b.buf, ' ')
	b.buf = appendCoord(b.buf, p[5])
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
		b.buf = appendCoord(b.buf, rect.Min.X)
		b.buf = append(b.buf, ' ')
		b.buf = appendCoord(b.buf, rect.Min.Y)
		b.buf = append(b.buf, ' ')
		b.buf = appendCoord(b.buf, rect.Width())
		b.buf = append(b.buf, ' ')
		b.buf = appendCoord(b.buf, rect.Height())
		b.buf = append(b.buf, " re"...)
		return false
	}
	var closed bool
	b.buf, closed = appendTransformedPathPDF(b.buf, path, m, stripTrailingClose)
	return closed
}
