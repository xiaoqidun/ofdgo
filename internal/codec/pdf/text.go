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
	"math"
	"slices"

	"github.com/xiaoqidun/pdfgo"
)

// EqualColorSpace 零反射比较两个PDF颜色空间指针是否等价
// 入参: a 左颜色空间, b 右颜色空间
// 返回: bool 是否完全等价
func EqualColorSpace(a, b *pdfgo.ColorSpace) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Equal(b)
}

// EqualProcessColorants 零反射比较两个PDF过程色通道映射是否等价
// 入参: a 左过程色, b 右过程色
// 返回: bool 是否完全等价
func EqualProcessColorants(a, b *pdfgo.ProcessColorants) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return EqualColorSpace(a.Space, b.Space) && (a.Channels == nil) == (b.Channels == nil) && slices.Equal(a.Channels, b.Channels)
}

// EqualColorantPaint 零反射比较两个PDF专色画刷快照是否等价
// 入参: a 左专色画刷, b 右专色画刷
// 返回: bool 是否完全等价
func EqualColorantPaint(a, b *pdfgo.ColorantPaint) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Space == b.Space && (a.Tints == nil) == (b.Tints == nil) && slices.Equal(a.Tints, b.Tints)
}

// EqualTextClip 零反射比较两个PDF文字裁剪节点是否等价
// 入参: a 左文字裁剪, b 右文字裁剪
// 返回: bool 是否完全等价
func EqualTextClip(a, b *pdfgo.TextClip) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Font == b.Font && a.Matrix == b.Matrix && a.Size == b.Size && a.HorizontalScale == b.HorizontalScale &&
		(a.Glyphs == nil) == (b.Glyphs == nil) && (a.Positions == nil) == (b.Positions == nil) &&
		slices.Equal(a.Glyphs, b.Glyphs) && slices.Equal(a.Positions, b.Positions)
}

// EqualClipNodes 零反射逐段比较两条PDF裁剪链表是否完全一致
// 入参: a 左裁剪链表, b 右裁剪链表
// 返回: bool 是否完全一致
func EqualClipNodes(a, b *pdfgo.ClipNode) bool {
	if a == b {
		return true
	}
	if a.Len() != b.Len() {
		return false
	}
	for a != nil && b != nil {
		if a == b {
			return true
		}
		pa, pb := &a.Path, &b.Path
		if pa.EvenOdd != pb.EvenOdd || (pa.Ops == nil) != (pb.Ops == nil) || (pa.Points == nil) != (pb.Points == nil) || (pa.Text == nil) != (pb.Text == nil) {
			return false
		}
		if len(pa.Ops) != len(pb.Ops) || len(pa.Points) != len(pb.Points) || len(pa.Text) != len(pb.Text) {
			return false
		}
		if !slices.Equal(pa.Ops, pb.Ops) || !slices.Equal(pa.Points, pb.Points) {
			return false
		}
		for j := range pa.Text {
			if !EqualTextClip(pa.Text[j], pb.Text[j]) {
				return false
			}
		}
		a, b = a.Parent, b.Parent
	}
	return a == b
}

// EqualShadingPattern 零反射递归比较两个PDF着色图案是否等价
// 入参: a 左着色图案, b 右着色图案
// 返回: bool 是否完全等价
func EqualShadingPattern(a, b *pdfgo.ShadingPattern) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if !EqualPaint(a.Paint, b.Paint) || !EqualStyle(a.Style, b.Style) {
		return false
	}
	if a.Background == b.Background {
		return true
	}
	if a.Background == nil || b.Background == nil {
		return false
	}
	return EqualPaint(*a.Background, *b.Background)
}

// equalFloat4Ptr 比较两个四元浮点数组指针是否同空或值相等
// 入参: a 左指针, b 右指针
// 返回: bool 是否相等
func equalFloat4Ptr(a, b *[4]float64) bool {
	if a == b {
		return true
	}
	return a != nil && b != nil && *a == *b
}

// equalRectPtr 比较两个PDF矩形指针是否同空或值相等
// 入参: a 左指针, b 右指针
// 返回: bool 是否相等
func equalRectPtr(a, b *pdfgo.Rectangle) bool {
	if a == b {
		return true
	}
	return a != nil && b != nil && *a == *b
}

// EqualAxialGradient 零反射比较两个PDF轴向渐变指针是否完全等价，含未展开函数或专色变换时仅指针相等才判定等价
// 入参: a 左轴向渐变, b 右轴向渐变
// 返回: bool 是否完全等价
func EqualAxialGradient(a, b *pdfgo.AxialGradient) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if len(a.Stops) == 0 || len(b.Stops) == 0 || a.ColorantSpace() != nil || b.ColorantSpace() != nil {
		return false
	}
	return a.Start == b.Start && a.End == b.End && a.Matrix == b.Matrix && a.Extend == b.Extend && a.Intent == b.Intent &&
		EqualColorSpace(a.Space, b.Space) && equalFloat4Ptr(a.Background, b.Background) && equalRectPtr(a.Bounds, b.Bounds) &&
		slices.Equal(a.Stops, b.Stops)
}

// EqualRadialGradient 零反射比较两个PDF径向渐变指针是否完全等价，含未展开函数或专色变换时仅指针相等才判定等价
// 入参: a 左径向渐变, b 右径向渐变
// 返回: bool 是否完全等价
func EqualRadialGradient(a, b *pdfgo.RadialGradient) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if len(a.Stops) == 0 || len(b.Stops) == 0 || a.ColorantSpace() != nil || b.ColorantSpace() != nil {
		return false
	}
	return a.Matrix == b.Matrix && a.Start == b.Start && a.End == b.End && a.StartRadius == b.StartRadius && a.EndRadius == b.EndRadius &&
		a.Extend == b.Extend && a.Intent == b.Intent &&
		EqualColorSpace(a.Space, b.Space) && equalFloat4Ptr(a.Background, b.Background) && equalRectPtr(a.Bounds, b.Bounds) &&
		slices.Equal(a.Stops, b.Stops)
}

// EqualPaint 零反射比较两个PDF画刷是否完全等价
// 入参: a 左画刷, b 右画刷
// 返回: bool 是否完全等价
func EqualPaint(a, b pdfgo.Paint) bool {
	if a.RGB != b.RGB || a.Values != b.Values || a.Alpha != b.Alpha || a.None != b.None || a.SourceSpace != b.SourceSpace || a.HasCMYK != b.HasCMYK || a.HasCMYK && a.CMYK != b.CMYK {
		return false
	}
	if !EqualAxialGradient(a.Axial, b.Axial) || !EqualRadialGradient(a.Radial, b.Radial) || a.Function != b.Function || a.Mesh != b.Mesh || a.Tiling != b.Tiling {
		return false
	}
	if !EqualShadingPattern(a.Shading, b.Shading) {
		return false
	}
	if !EqualColorSpace(a.Space, b.Space) || !EqualProcessColorants(a.Process, b.Process) || !EqualColorantPaint(a.Colorant, b.Colorant) {
		return false
	}
	return true
}

// EqualStyle 零反射比较两个PDF图形样式是否完全等价
// 入参: a 左样式, b 右样式
// 返回: bool 是否完全等价
func EqualStyle(a, b pdfgo.Style) bool {
	if a.LineWidth != b.LineWidth || a.Cap != b.Cap || a.Join != b.Join || a.MiterLimit != b.MiterLimit || a.DashPhase != b.DashPhase || a.StrokeAdjust != b.StrokeAdjust || a.FillOverprint != b.FillOverprint || a.StrokeOverprint != b.StrokeOverprint || a.OverprintMode != b.OverprintMode || a.RenderingIntent != b.RenderingIntent || a.BlackPointCompensation != b.BlackPointCompensation || a.BlendMode != b.BlendMode || a.AlphaIsShape != b.AlphaIsShape || a.SoftMask != b.SoftMask || a.Halftone != b.Halftone || a.Transfer != b.Transfer || a.ColorConversion != b.ColorConversion {
		return false
	}
	if (a.Dash == nil) != (b.Dash == nil) || !slices.Equal(a.Dash, b.Dash) {
		return false
	}
	if a.Smoothness != b.Smoothness && (a.Smoothness == nil || b.Smoothness == nil || *a.Smoothness != *b.Smoothness) {
		return false
	}
	if a.Antialias != b.Antialias && (a.Antialias == nil || b.Antialias == nil || *a.Antialias != *b.Antialias) {
		return false
	}
	if a.HalftoneOrigin != b.HalftoneOrigin && (a.HalftoneOrigin == nil || b.HalftoneOrigin == nil || *a.HalftoneOrigin != *b.HalftoneOrigin) {
		return false
	}
	if !EqualPaint(a.Fill, b.Fill) || !EqualPaint(a.Stroke, b.Stroke) {
		return false
	}
	return EqualClipNodes(a.Clips, b.Clips)
}

// MergeReplacement 统一同一替换区段内的坐标原点，不重新塑形或调整字距
// 入参: marks 连续文字图元, replacement 整段原文
// 返回: *pdfgo.TextMark 合并文字, bool 是否可等价合并
func MergeReplacement(marks []*pdfgo.TextMark, replacement *pdfgo.ReplacementText) (*pdfgo.TextMark, bool) {
	first := marks[0]
	style := first.Style
	paint := style.Fill
	if first.Font == nil || len(first.Font.Program) == 0 || first.Mode != 0 || first.Size <= 0 || first.HorizontalScale <= 0 || first.Clip != nil || style.SoftMask != nil || style.Transfer != nil || style.AlphaIsShape || style.FillOverprint || paint.Alpha != 1 || !NormalBlend(style.BlendMode) || paint.Tiling != nil || paint.Shading != nil || paint.Axial != nil || paint.Radial != nil || paint.Mesh != nil || paint.Function != nil {
		return nil, false
	}
	inverse, ok := first.Matrix.Inverse()
	if !ok {
		return nil, false
	}
	count := 0
	sequence := first.Sequence
	for _, mark := range marks {
		if mark.Font != first.Font || mark.Size != first.Size || mark.HorizontalScale != first.HorizontalScale || mark.Mode != first.Mode || mark.Clip != nil || len(mark.Glyphs) != len(mark.Positions) || !EqualStyle(mark.Style, style) {
			return nil, false
		}
		if mark.Matrix[0] != first.Matrix[0] || mark.Matrix[1] != first.Matrix[1] || mark.Matrix[2] != first.Matrix[2] || mark.Matrix[3] != first.Matrix[3] {
			return nil, false
		}
		count += len(mark.Glyphs)
		sequence = commonSequence(sequence, mark.Sequence)
	}
	if count == 0 {
		return nil, false
	}
	merged := *first
	merged.Replacement = replacement
	merged.Sequence = sequence
	merged.Glyphs = make([]pdfgo.Glyph, 0, count)
	merged.Positions = make([]pdfgo.Point, 0, count)
	for _, mark := range marks {
		dx, dy := mark.Matrix[4]-first.Matrix[4], mark.Matrix[5]-first.Matrix[5]
		offset := pdfgo.Point{X: inverse[0]*dx + inverse[2]*dy, Y: inverse[1]*dx + inverse[3]*dy}
		for _, point := range mark.Positions {
			point.X += offset.X
			point.Y += offset.Y
			if math.IsNaN(point.X) || math.IsNaN(point.Y) || math.IsInf(point.X, 0) || math.IsInf(point.Y, 0) {
				return nil, false
			}
			merged.Positions = append(merged.Positions, point)
		}
		merged.Glyphs = append(merged.Glyphs, mark.Glyphs...)
	}
	return &merged, true
}

// commonSequence 查找两个内容区段的最近共同外层，不将合并内容归入单个子区段
// 入参: first 首个区段, second 后续区段
// 返回: *pdfgo.ContentSequence 共同区段，没有共同区段时为空
func commonSequence(first, second *pdfgo.ContentSequence) *pdfgo.ContentSequence {
	if first == second {
		return first
	}
	if first == nil || second == nil {
		return nil
	}
	depth := func(sequence *pdfgo.ContentSequence) int {
		count := 0
		for ; sequence != nil; sequence = sequence.Parent {
			count++
		}
		return count
	}
	a, b := depth(first), depth(second)
	for ; a > b; a-- {
		first = first.Parent
	}
	for ; b > a; b-- {
		second = second.Parent
	}
	for first != second {
		first, second = first.Parent, second.Parent
	}
	return first
}
