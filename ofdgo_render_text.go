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
	"encoding/binary"
	"fmt"
	"math"
	"slices"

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

// glyphOutlineKey 区分字体、字形、毫米字号与伪粗体状态
type glyphOutlineKey struct {
	digest [32]byte
	font   *PreparedFont
	glyph  uint16
	size   float64
	bold   bool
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

// sfntTablesBold 依据字体自身OS/2字重与head粗体标志判定是否本身已是粗体
// 入参: tables OpenType字表映射
// 返回: bool 字体本身是否为粗体
func sfntTablesBold(tables map[string][]byte) bool {
	if os2 := tables["OS/2"]; len(os2) >= 6 && binary.BigEndian.Uint16(os2[4:6]) >= 700 {
		return true
	}
	if head := tables["head"]; len(head) >= 46 && binary.BigEndian.Uint16(head[44:46])&1 != 0 {
		return true
	}
	return false
}

// sfntTablesItalic 检查字体OS/2与head表是否声明字库本身为斜体
// 入参: tables OpenType原始表数据
// 返回: bool 字体本身是否为斜体
func sfntTablesItalic(tables map[string][]byte) bool {
	if os2 := tables["OS/2"]; len(os2) >= 64 && binary.BigEndian.Uint16(os2[62:64])&1 != 0 {
		return true
	}
	if head := tables["head"]; len(head) >= 46 && binary.BigEndian.Uint16(head[44:46])&2 != 0 {
		return true
	}
	return false
}

// preparedFontBold 读取已准备字体的OpenType表以判定字库本身是否为粗体
// 入参: prepared 已准备字体, metrics 字体度量
// 返回: bool 字体本身是否为粗体
func preparedFontBold(prepared *PreparedFont, metrics FontMetrics) bool {
	if sfnt, ok := metrics.(*sfntFontMetrics); ok && sfnt != nil && sfnt.SFNT != nil {
		return sfntTablesBold(sfnt.Tables)
	}
	if prepared == nil || len(prepared.Data) == 0 {
		return false
	}
	tables, err := basefont.FileTables(prepared.Data, 0)
	if err != nil {
		return false
	}
	return sfntTablesBold(tables)
}

// preparedFontItalic 读取已准备字体的OpenType表以判定字库本身是否为斜体
// 入参: prepared 已准备字体, metrics 字体度量
// 返回: bool 字体本身是否为斜体
func preparedFontItalic(prepared *PreparedFont, metrics FontMetrics) bool {
	if sfnt, ok := metrics.(*sfntFontMetrics); ok && sfnt != nil && sfnt.SFNT != nil {
		return sfntTablesItalic(sfnt.Tables)
	}
	if prepared == nil || len(prepared.Data) == 0 {
		return false
	}
	tables, err := basefont.FileTables(prepared.Data, 0)
	if err != nil {
		return false
	}
	return sfntTablesItalic(tables)
}

// PositionText 定位文字、字形与搜索范围，不依赖页面输出后端
// 入参: object 文字对象, state 继承状态
// 返回: *PositionedText 定位结果, error 字体或几何错误
func (r *Renderer) PositionText(object TextObject, state RenderState) (*PositionedText, error) {
	return r.positionText(object, state, textPosFull)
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

// positionText 提取原文，按需计算字形轮廓与搜索范围
// 入参: object 文字对象, state 继承状态, mode 定位模式
// 返回: *PositionedText 定位结果, error 字体或几何错误
func (r *Renderer) positionText(object TextObject, state RenderState, mode textPositionMode) (*PositionedText, error) {
	size := object.Size
	if !finite(size) || size <= 0 {
		size = 3.5
	}
	effectiveObj := object
	effectiveObj.Size = size
	result := &PositionedText{}
	if mode == textPosContentOnly {
		if state.Hidden || object.Visible != nil && !*object.Visible {
			result.Run = TextRun{ID: object.ID, Text: effectiveObj.Text()}
			return result, nil
		}
		if len(object.TextCode) > 1 && object.ReadDirection == 0 && object.CharDirection == 0 {
			if object.TextCode[0].Y == "" {
				prepared, err := r.prepareFontNative(object.Font)
				if err != nil {
					return nil, err
				}
				if len(prepared.Data) > 0 {
					metrics, err := r.preparedMetrics(prepared)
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
		result.Run = TextRun{ID: object.ID, Text: effectiveObj.Text()}
		return result, nil
	}
	needMetrics := mode == textPosFull || mode == textPosMetricsOnly
	needGlyphs := mode == textPosFull || mode == textPosGlyphsOnly
	if mode != textPosGlyphsOnly {
		result.Run = TextRun{ID: object.ID, Text: effectiveObj.Text()}
		if needMetrics {
			result.Run.Boxes = make([]Box, len([]rune(result.Run.Text)))
		}
	}
	if state.Hidden || object.Visible != nil && !*object.Visible {
		return result, nil
	}
	geometry, err := r.Geometry()
	if err != nil {
		return nil, err
	}
	local := NewMatrix(object.CTM)
	matrix, linear := renderObjectMatrix(object.Boundary, local, state)
	result.Matrix = matrix
	result.Clip, err = r.objectGeometryClip(object.Clips, object.Boundary, local, state)
	if err != nil {
		return nil, err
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
	if len(prepared.Data) == 0 {
		if !needMetrics {
			return result, nil
		}
		box, _ := ParseBox(object.Boundary)
		boundary, _ := renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
		path, err := geometry.Transform(geometryRectangle(Box{W: box.W, H: box.H}), boundary)
		if err != nil {
			return nil, err
		}
		path, err = clipGeometry(geometry, path, result.Clip)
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
	bold := weight >= 700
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
	if bold && preparedFontBold(prepared, metrics) {
		bold = false
	}
	if italic && preparedFontItalic(prepared, metrics) {
		italic = false
	}
	ascent, descent, _ := metrics.VerticalMetrics()
	unit := size / float64(metrics.UnitsPerEm())
	origCodes := object.TextCode
	object.TextCode = textCodeOrigins(origCodes, float64(ascent)*unit)
	effectiveObj.TextCode = object.TextCode
	if mode != textPosGlyphsOnly && len(object.TextCode) > 0 && &object.TextCode[0] != &origCodes[0] {
		if text := effectiveObj.Text(); text != result.Run.Text {
			result.Run.Text = text
			if needMetrics {
				result.Run.Boxes = make([]Box, len([]rune(text)))
			}
		}
	}
	var isDefaultGeom bool
	switch geometry.(type) {
	case DefaultBackend, *DefaultBackend:
		isDefaultGeom = true
	}
	transforms := r.textObjectGlyphTransforms(id, object)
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
	var clipRect Box
	clipIsRect := false
	if isDefaultGeom && result.Clip != nil && len(*result.Clip) > 0 {
		clipRect, clipIsRect = geometryRectangleBounds(*result.Clip)
	}
	clipEmpty := result.Clip != nil && len(*result.Clip) == 0
	var glyphBoundsProvider FontGlyphBounds
	if isDefaultGeom && !bold && !italic {
		glyphBoundsProvider, _ = metrics.(FontGlyphBounds)
	}
	var scratchPlaced []GeometrySegment
	for _, code := range object.TextCode {
		if needMetrics && lines.next(code) {
			textOffset++
		}
		runes := textCodeRunes(code.Value)
		var idBuf [64]uint16
		var ids []uint16
		var spans [][2]int
		if code.Index == "" && len(transforms) == 0 {
			if len(runes) <= len(idBuf) {
				ids = idBuf[:len(runes)]
			} else {
				ids = make([]uint16, len(runes))
			}
			for i, r := range runes {
				ids[i] = metrics.GlyphIndex(r)
			}
			if needMetrics {
				spans = textGlyphSpans(runes, nil, codeOffset)
			}
		} else {
			var glyphs []textGlyph
			if code.Index != "" {
				glyphs = r.parseIndexGlyphs(code.Index, id)
				if needMetrics {
					spans = indexGlyphSpans(len(glyphs))
				}
			} else {
				glyphs = textCodeGlyphs(runes, transforms, codeOffset)
				if needMetrics {
					spans = textGlyphSpans(runes, transforms, codeOffset)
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
					characters := []rune(glyph.Text)
					gid = metrics.GlyphIndex(characters[0])
				}
				ids[i] = gid
			}
		}
		paths, err := r.preparedOutlines(prepared, metrics, ids, size)
		if err != nil {
			return nil, err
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
		positioner := NewTextPositioner(code, object.ReadDirection)
		for i, gid := range ids {
			if i%64 == 0 && r.pageContext != nil {
				if err := r.pageContext.Err(); err != nil {
					return nil, err
				}
			}
			path := paths[i]
			origin := positioner.Next()
			if bold && len(path) > 0 {
				if isDefaultGeom {
					boldKey := glyphOutlineKey{digest: prepared.digest, glyph: gid, size: size, bold: true}
					if boldKey.digest == ([32]byte{}) {
						boldKey.font = prepared
					}
					if cached, ok := r.glyphOutlines.get(boldKey); ok {
						path = cached
					} else {
						path, err = gfxBoldGlyphPath(path, size*0.04)
						if err != nil {
							return nil, err
						}
						r.glyphOutlines.put(boldKey, path, len(path)*96+128)
					}
				} else {
					outline, err := geometry.Stroke(path, StrokeOptions{Width: size * 0.04, Join: "Round", Cap: "Round"})
					if err != nil {
						return nil, err
					}
					path, err = geometry.Combine(path, outline, GeometryUnion)
					if err != nil {
						return nil, err
					}
				}
			}
			if italic && !inlineItalic {
				path, err = geometry.Transform(path, Matrix{a: 1, c: -0.3, d: 1})
				if err != nil {
					return nil, err
				}
			}
			x, y := matrix.Transform(origin.X, origin.Y)
			transform := Matrix{a: glyphMat.a, b: glyphMat.b, c: glyphMat.c, d: glyphMat.d, e: x, f: y}
			if !needMetrics {
				var placed GeometryPath
				if segArena != nil && segOff+len(path) <= len(segArena) {
					var ok bool
					if placed, ok = transformGlyphInto(segArena[segOff:segOff+len(path)], path, transform); ok {
						segOff += len(path)
					} else {
						placed, err = geometry.Transform(path, transform)
					}
				} else {
					placed, err = geometry.Transform(path, transform)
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
						tbox := transform.TransformBox(shape)
						if clipIsRect && (tbox.X+tbox.W <= clipRect.X || tbox.X >= clipRect.X+clipRect.W || tbox.Y+tbox.H <= clipRect.Y || tbox.Y >= clipRect.Y+clipRect.H) {
							box = Box{}
						} else if result.Clip == nil || (clipIsRect && tbox.X >= clipRect.X && tbox.Y >= clipRect.Y && tbox.X+tbox.W <= clipRect.X+clipRect.W && tbox.Y+tbox.H <= clipRect.Y+clipRect.H) {
							if transform.b == 0 && transform.c == 0 {
								box = tbox
							} else {
								if cap(scratchPlaced) < len(path) {
									scratchPlaced = make([]GeometrySegment, len(path))
								}
								var ok bool
								if placed, ok = transformGlyphInto(scratchPlaced[:len(path)], path, transform); !ok {
									placed, err = geometry.Transform(path, transform)
									if err != nil {
										return nil, err
									}
								}
								box, err = placed.Bounds()
								if err != nil {
									return nil, err
								}
							}
						} else {
							if cap(scratchPlaced) < len(path) {
								scratchPlaced = make([]GeometrySegment, len(path))
							}
							var ok bool
							if placed, ok = transformGlyphInto(scratchPlaced[:len(path)], path, transform); !ok {
								placed, err = geometry.Transform(path, transform)
								if err != nil {
									return nil, err
								}
							}
							box, err = clipGeometryBounds(geometry, placed, result.Clip)
							if err != nil {
								return nil, err
							}
						}
					} else {
						placed, err = geometry.Transform(path, transform)
						if err != nil {
							return nil, err
						}
						box, err = clipGeometryBounds(geometry, placed, result.Clip)
						if err != nil {
							return nil, err
						}
					}
				}
			} else {
				if segArena != nil && segOff+len(path) <= len(segArena) {
					var ok bool
					if placed, ok = transformGlyphInto(segArena[segOff:segOff+len(path)], path, transform); ok {
						segOff += len(path)
					} else {
						placed, err = geometry.Transform(path, transform)
					}
				} else {
					placed, err = geometry.Transform(path, transform)
				}
				if err != nil {
					return nil, err
				}
				box, err = clipGeometryBounds(geometry, placed, result.Clip)
				if err != nil {
					return nil, err
				}
			}
			span := spans[i]
			startIdx, endIdx := textOffset+span[0], textOffset+span[1]
			for j := startIdx; j < endIdx; j++ {
				result.Run.Boxes[j] = unionTextBox(result.Run.Boxes[j], box)
			}
			if err := result.Run.addGeometrySpan(geometry, startIdx, endIdx, bounds, transform, result.Clip); err != nil {
				return nil, err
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
		codeOffset += len(runes)
		if needMetrics {
			if code.Index == "" {
				textOffset += len(runes)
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
	if prepared.digest == ([32]byte{}) {
		prepared.digest = r.fontDigest(prepared.Data)
	}
	key := prepared.digest
	return r.fontMetrics.load(r.pageContext, key, func() (FontMetrics, int, error) {
		metrics, err := r.backends.Fonts.OpenFont(prepared.Data)
		return metrics, len(prepared.Data) + 512, err
	})
}

// preparedOutlines 批量提取缓存未命中的字形，保留原始编号顺序，不触发塑形
// 入参: prepared 字体, metrics 度量, glyphs 字形编号, size 毫米字号
// 返回: []GeometryPath 同序只读轮廓, error 能力或解析错误
func (r *Renderer) preparedOutlines(prepared *PreparedFont, metrics FontMetrics, glyphs []uint16, size float64) ([]GeometryPath, error) {
	key := glyphOutlineKey{digest: prepared.digest, size: size}
	if key.digest == ([32]byte{}) {
		key.font = prepared
	}
	result := make([]GeometryPath, len(glyphs))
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
		paths, err = batch.GlyphOutlines(missing, size)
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
			paths[i], err = provider.GlyphOutline(glyph, size)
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
	for i, path := range paths {
		key.glyph = missing[i]
		r.glyphOutlines.put(key, path, len(path)*96+128)
	}
	for i, index := range indices {
		if index >= 0 {
			result[i] = paths[index]
		}
	}
	return result, nil
}

// objectGeometryClip 合并对象外接矩形、显式裁剪和父裁剪
// 入参: clips 对象裁剪, boundary 边界, local 局部矩阵, state 继承状态
// 返回: *GeometryPath 页面裁剪, error 几何错误
func (r *Renderer) objectGeometryClip(clips *Clips, boundary string, local Matrix, state RenderState) (*GeometryPath, error) {
	clip := state.Clip
	if boundary != "" {
		box, err := ParseBox(boundary)
		if err != nil {
			return nil, err
		}
		if box.W <= 0 || box.H <= 0 {
			return new(GeometryPath), nil
		}
		matrix, _ := renderObjectMatrix(boundary, IdentityMatrix(), state)
		clip, err = r.geometryExtentClip(box.W, box.H, matrix, clip)
		if err != nil {
			return nil, err
		}
	}
	if clips == nil {
		return clip, nil
	}
	matrix, _ := renderObjectMatrix(boundary, local, state)
	if !clips.usesObjectMatrix() {
		matrix, _ = renderObjectMatrix(boundary, IdentityMatrix(), state)
	}
	geometry, err := r.Geometry()
	if err != nil {
		return nil, err
	}
	return geometry.Clip(r, clips, matrix, clip)
}

// imageBorderClip 计算图像边框裁剪，保留父裁剪与显式Clips但豁免图像自身Boundary裁剪
// 入参: clips 对象裁剪, boundary 图像边界, local 局部矩阵, state 继承状态
// 返回: *GeometryPath 页面裁剪, error 几何错误
func (r *Renderer) imageBorderClip(clips *Clips, boundary string, local Matrix, state RenderState) (*GeometryPath, error) {
	if clips == nil {
		return state.Clip, nil
	}
	matrix, _ := renderObjectMatrix(boundary, local, state)
	if !clips.usesObjectMatrix() {
		matrix, _ = renderObjectMatrix(boundary, IdentityMatrix(), state)
	}
	geometry, err := r.Geometry()
	if err != nil {
		return nil, err
	}
	return geometry.Clip(r, clips, matrix, state.Clip)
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
