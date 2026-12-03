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
	"crypto/sha256"
	"errors"
	"image/color"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/tdewolff/canvas"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// xpsPositionedGlyph 保存单个已定位字形的编号与双坐标系坐标
type xpsPositionedGlyph struct {
	gid     uint16
	xpsX    float64
	xpsY    float64
	canvasX float64
	canvasY float64
}

// xpsPositionedCluster 保存单个字形簇的真实原文及关联定位字形列表
type xpsPositionedCluster struct {
	text   string
	glyphs []xpsPositionedGlyph
}

// isPackedGlyphRune 判断码点是否落入内部打包字形私用区范围
// 入参: ch Unicode码点
// 返回: bool 是否为内部打包私用区码点
func isPackedGlyphRune(ch rune) bool {
	return ch >= 0xF0000 && ch <= 0xFFFFF
}

// cleanGlyphText 过滤内部打包私用区码点、非法UTF-8与XML 1.0禁止字符，并将换行规范为空格以符合XPS UnicodeString约束
// 入参: s 候选文本
// 返回: string 清洗后文本
func cleanGlyphText(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		ch, size := utf8.DecodeRuneInString(s[i:])
		if ch == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if isPackedGlyphRune(ch) {
			return ""
		}
		if ch == '\r' || ch == '\n' {
			b.WriteByte(' ')
		} else if ch == '\t' || (ch >= 0x20 && ch <= 0xD7FF) || (ch >= 0xE000 && ch <= 0xFFFD) || (ch >= 0x10000 && ch <= 0x10FFFF) {
			b.WriteRune(ch)
		}
		i += size
	}
	return b.String()
}

// xpsTextNeedsClip 判断文本对象是否需要外层XPS裁剪，已完整覆盖全部字形的矩形裁剪可直接省略
// 入参: r 渲染器, face 字体外观, glyphs 已定位字形列表, gm 字形变换矩阵, fillClip 裁剪路径
// 返回: bool 是否需要输出裁剪容器
func xpsTextNeedsClip(r *Renderer, face *canvas.FontFace, glyphs []xpsPositionedGlyph, gm canvas.Matrix, fillClip *canvas.Path) bool {
	if fillClip == nil {
		return false
	}
	if face.FauxBold > 0 {
		return true
	}
	rect, ok := rectangularPath(fillClip)
	if !ok {
		return true
	}
	const tol = 1e-4
	rect = canvas.Rect{X0: rect.X0 - tol, Y0: rect.Y0 - tol, X1: rect.X1 + tol, Y1: rect.Y1 + tol}
	for _, g := range glyphs {
		cached := r.cachedTextGlyph(face, textGlyph{GlyphID: int(g.gid)})
		if r.renderError != nil {
			return true
		}
		if cached.path == nil || cached.path.Empty() {
			continue
		}
		box := cached.bounds.Transform(canvas.Identity.Translate(g.canvasX, g.canvasY).Mul(gm))
		if !rect.Contains(box) {
			return true
		}
	}
	return false
}

// renderOFDText 将OFD文本对象直接编码为原生可搜索可复制的XPS Glyphs元素，遇到不支持情形返回false以回退矢量路径
// 入参: r 渲染器, face 字体外观, fontID 字体标识, obj 文本对象, transforms 字形映射, pageH 页高, bx 对象边界横坐标, by 对象边界纵坐标, ctm 合并变换, localCTM 局部变换, parentCTM 父变换, boundaryInCTM 边界参与父变换, hScale 水平缩放, useTextMatrix 是否使用文字矩阵, glyphMatrix 字形矩阵, fillRGBA 填充色, fillClip 裁剪路径, view 当前画布视图变换
// 返回: bool 是否已以原生Glyphs完成输出
func (pr *xpsPageRenderer) renderOFDText(
	r *Renderer,
	face *canvas.FontFace,
	fontID string,
	obj TextObject,
	transforms map[int]textGlyphTransform,
	pageH, bx, by float64,
	ctm, localCTM Matrix,
	parentCTM *Matrix,
	boundaryInCTM bool,
	hScale float64,
	useTextMatrix bool,
	glyphMatrix canvas.Matrix,
	fillRGBA color.RGBA,
	fillClip *canvas.Path,
	view canvas.Matrix,
) bool {
	if pr.err != nil || pr.session.err != nil || face == nil || face.Font == nil || obj.CharDirection != 0 {
		return pr.err != nil || pr.session.err != nil
	}
	if fillClip != nil && fillClip.Empty() {
		return true
	}
	emSizeXPS := face.Size * codecxps.UnitPerMM
	if !finite(emSizeXPS) || emSizeXPS <= 1e-4 {
		return false
	}
	exportedFont, ok := pr.session.registerCanvasFont(face.Font)
	if pr.session.err != nil {
		pr.err = pr.session.err
		return true
	}
	if !ok || exportedFont == nil || exportedFont.resource == nil || exportedFont.resource.UnitsPerEm == 0 {
		return false
	}
	gm := canvas.Identity
	if useTextMatrix {
		gm = gm.Mul(glyphMatrix)
	}
	if hScale != 1 {
		gm = gm.Scale(hScale, 1)
	}
	clipGM := gm
	if face.FauxItalic != 0 {
		gm = gm.Mul(canvas.Identity.Shear(face.FauxItalic, 0))
	}
	viewLin := canvas.Matrix{{view[0][0], view[0][1], 0}, {view[1][0], view[1][1], 0}}
	totalGM := viewLin.Mul(gm)
	xpsLin := xpsgo.Matrix{A: totalGM[0][0], B: -totalGM[1][0], C: -totalGM[0][1], D: totalGM[1][1]}
	hasLin := !codecxps.IsIdentity(xpsLin)
	invLin := codecxps.Identity()
	if hasLin {
		var invOK bool
		invLin, invOK = codecxps.Invert(xpsLin)
		if !invOK {
			return false
		}
	}
	var elements []xpsgo.Element
	var allGlyphs []xpsPositionedGlyph
	sameRun := func(prev, cur xpsPositionedGlyph) bool {
		dx, dy := cur.xpsX-prev.xpsX, cur.xpsY-prev.xpsY
		if hasLin {
			dx, dy = invLin.A*dx+invLin.C*dy, invLin.B*dx+invLin.D*dy
		}
		return math.Abs(dy) <= 1e-2 && dx >= 0
	}
	flushRun := func(run []xpsPositionedCluster) bool {
		if len(run) == 0 {
			return true
		}
		totalGlyphs := 0
		hasAnyText := false
		texts := make([]string, len(run))
		for i, cl := range run {
			totalGlyphs += len(cl.glyphs)
			texts[i] = cleanGlyphText(cl.text)
			if texts[i] != "" {
				hasAnyText = true
			}
		}
		if totalGlyphs == 0 {
			return true
		}
		first := run[0].glyphs[0]
		origin := xpsgo.Point{X: first.xpsX, Y: first.xpsY}
		localXs := make([]float64, 0, totalGlyphs)
		for _, cl := range run {
			for _, g := range cl.glyphs {
				dx, dy := g.xpsX-origin.X, g.xpsY-origin.Y
				if hasLin {
					dx = invLin.A*dx + invLin.C*dy
				}
				localXs = append(localXs, dx)
			}
		}
		clusters := make([]xpsgo.GlyphBuildCluster, len(run))
		gIdx := 0
		for ci, cl := range run {
			txt := texts[ci]
			if hasAnyText && txt == "" {
				txt = " "
			}
			items := make([]xpsgo.GlyphBuildItem, len(cl.glyphs))
			for gi, g := range cl.glyphs {
				item := xpsgo.GlyphBuildItem{GlyphID: g.gid}
				if gIdx+1 < totalGlyphs {
					adv := (localXs[gIdx+1] - localXs[gIdx]) * 100.0 / emSizeXPS
					if !finite(adv) || adv < -1e-4 {
						return false
					}
					if adv < 0 {
						adv = 0
					}
					item.AdvanceWidth = adv
					item.HasAdvanceWidth = true
				}
				items[gi] = item
				gIdx++
			}
			clusters[ci] = xpsgo.GlyphBuildCluster{Text: txt, Glyphs: items}
		}
		opts := &xpsgo.GlyphsBuildOptions{
			Fill:                    xpsgo.SolidBrush(unpremultiplyRGBA(fillRGBA)),
			OmitDefaultAdvanceWidth: true,
		}
		if face.FauxBold > 0 {
			opts.StyleSimulations = xpsgo.StyleSimulationBold
		}
		emitOrigin := origin
		if hasLin {
			emitOrigin = xpsgo.Point{}
			mat := xpsgo.Matrix{A: xpsLin.A, B: xpsLin.B, C: xpsLin.C, D: xpsLin.D, E: origin.X, F: origin.Y}
			opts.RenderTransform = &mat
		}
		gb := xpsgo.NewGlyphsBuilder(exportedFont.uri, exportedFont.resource, emSizeXPS)
		glyphsElem, err := gb.BuildClusters(pr.session.ctx, clusters, emitOrigin, opts)
		if err != nil || glyphsElem == nil {
			if pr.session.ctx.Err() != nil {
				pr.err = pr.session.ctx.Err()
			}
			return false
		}
		elements = append(elements, glyphsElem)
		return true
	}
	resolveGlyph := func(glyph textGlyph, pos Point) (xpsPositionedGlyph, bool) {
		var canvasX, canvasY float64
		if boundaryInCTM && parentCTM != nil {
			tx, ty := localCTM.Transform(pos.X, pos.Y)
			tx, ty = parentCTM.Transform(tx+bx, ty+by)
			canvasX, canvasY = tx, pageH-ty
		} else {
			tx, ty := ctm.Transform(pos.X, pos.Y)
			canvasX, canvasY = tx+bx, pageH-(ty+by)
		}
		gid, resolved := r.pdfSingleGlyphID(face, glyph)
		if !resolved {
			if strings.TrimSpace(glyph.Text) == "" {
				if spaceID := r.canvasGlyphIndex(face.Font, ' '); spaceID != 0 {
					gid, resolved = spaceID, true
				}
			}
			if !resolved {
				return xpsPositionedGlyph{}, false
			}
		}
		dst := view.Dot(canvas.Point{X: canvasX, Y: canvasY})
		pg := xpsPositionedGlyph{
			gid:     gid,
			xpsX:    dst.X * codecxps.UnitPerMM,
			xpsY:    (pr.heightMM - dst.Y) * codecxps.UnitPerMM,
			canvasX: canvasX,
			canvasY: canvasY,
		}
		allGlyphs = append(allGlyphs, pg)
		return pg, true
	}
	var reverseCmap map[uint16]rune
	reverseLoaded := false
	lookupCmapRune := func(gid uint16) string {
		if gid == 0 {
			return ""
		}
		if !reverseLoaded {
			reverseLoaded = true
			reverseCmap = basefont.ReverseCmap(face.Font.Tables["cmap"])
		}
		if ch, ok := reverseCmap[gid]; ok && !isPackedGlyphRune(ch) {
			return string(ch)
		}
		return ""
	}
	codePos := 0
	for _, tc := range obj.TextCode {
		runes := textCodeRunes(tc.Value)
		positioner := NewTextPositioner(tc, obj.ReadDirection)
		var run []xpsPositionedCluster
		var lastGlyph xpsPositionedGlyph
		hasLast := false
		pushSegment := func(seg xpsPositionedCluster) bool {
			if len(seg.glyphs) == 0 {
				return true
			}
			if hasLast && (!sameRun(lastGlyph, seg.glyphs[0]) || !sameRun(run[0].glyphs[0], seg.glyphs[0])) {
				if !flushRun(run) {
					return false
				}
				run = run[:0]
			}
			run = append(run, seg)
			lastGlyph = seg.glyphs[len(seg.glyphs)-1]
			hasLast = true
			return true
		}
		pushCluster := func(cl xpsPositionedCluster) bool {
			if len(cl.glyphs) == 0 {
				return true
			}
			start := 0
			for k := 1; k < len(cl.glyphs); k++ {
				if !sameRun(cl.glyphs[k-1], cl.glyphs[k]) {
					segText := ""
					if start == 0 {
						segText = cl.text
					}
					if !pushSegment(xpsPositionedCluster{text: segText, glyphs: cl.glyphs[start:k]}) {
						return false
					}
					start = k
				}
			}
			segText := ""
			if start == 0 {
				segText = cl.text
			}
			return pushSegment(xpsPositionedCluster{text: segText, glyphs: cl.glyphs[start:]})
		}
		if tc.Index != "" {
			glyphs := r.parseIndexGlyphs(tc.Index, fontID)
			for i, glyph := range glyphs {
				pg, ok := resolveGlyph(glyph, positioner.Next())
				if !ok {
					return false
				}
				txt := ""
				if len(runes) == len(glyphs) {
					txt = string(runes[i])
				} else if cleaned := cleanGlyphText(glyph.Text); cleaned != "" {
					txt = cleaned
				} else {
					txt = lookupCmapRune(pg.gid)
				}
				if !pushCluster(xpsPositionedCluster{text: txt, glyphs: []xpsPositionedGlyph{pg}}) {
					return false
				}
			}
		} else {
			for i := 0; i < len(runes); {
				if tr, ok := transforms[codePos+i]; ok && i+tr.CodeCount <= len(runes) {
					chunk := runes[i : i+tr.CodeCount]
					if len(chunk) == len(tr.Glyphs) {
						for k, g := range tr.Glyphs {
							pg, resolved := resolveGlyph(g, positioner.Next())
							if !resolved {
								return false
							}
							if !pushCluster(xpsPositionedCluster{text: string(chunk[k]), glyphs: []xpsPositionedGlyph{pg}}) {
								return false
							}
						}
					} else {
						pgs := make([]xpsPositionedGlyph, len(tr.Glyphs))
						for k, g := range tr.Glyphs {
							pg, resolved := resolveGlyph(g, positioner.Next())
							if !resolved {
								return false
							}
							pgs[k] = pg
						}
						if !pushCluster(xpsPositionedCluster{text: string(chunk), glyphs: pgs}) {
							return false
						}
					}
					i += tr.CodeCount
					continue
				}
				g := textGlyph{Text: string(runes[i]), GlyphID: -1}
				pg, resolved := resolveGlyph(g, positioner.Next())
				if !resolved {
					return false
				}
				if !pushCluster(xpsPositionedCluster{text: string(runes[i]), glyphs: []xpsPositionedGlyph{pg}}) {
					return false
				}
				i++
			}
		}
		if !flushRun(run) {
			return false
		}
		codePos += len(runes)
	}
	if len(elements) == 0 {
		return true
	}
	if xpsTextNeedsClip(r, face, allGlyphs, clipGM, fillClip) {
		clipGeo, err := canvasPathToXPSGeometry(fillClip, view, pr.heightMM, xpsgo.GeometryNonZero)
		if err != nil {
			return false
		}
		if clipGeo == nil || len(clipGeo.Figures) == 0 {
			return true
		}
		wrapper := xpsgo.NewCanvas()
		wrapper.Clip = clipGeo
		wrapper.Elements = elements
		pr.appendElement(wrapper)
		return true
	}
	for _, elem := range elements {
		pr.appendElement(elem)
	}
	return true
}

// RenderText 将canvas.Text输出为可搜索可复制的XPS Glyphs元素，复杂字形或缺失SFNT时回退为矢量路径
// 入参: text 文字排版结果, m 变换矩阵
func (r *xpsPageRenderer) RenderText(text *canvas.Text, m canvas.Matrix) {
	if r.err != nil || r.session.err != nil || text == nil || text.Empty() {
		if r.err == nil && r.session.err != nil {
			r.err = r.session.err
		}
		return
	}
	if !r.canEmitTextAsGlyphs(text) {
		text.RenderTo(r, m, 0)
		return
	}
	var built []xpsgo.Element
	ok := true
	text.WalkSpans(func(x, y float64, span canvas.TextSpan) {
		if !ok || r.err != nil || r.session.err != nil {
			return
		}
		if !span.IsText() {
			ok = false
			return
		}
		elem, emitted := r.buildGlyphsSpan(x, y, span, m)
		if r.session.err != nil {
			r.err = r.session.err
			return
		}
		if !emitted || elem == nil {
			ok = false
			return
		}
		built = append(built, elem)
	})
	if r.err != nil {
		return
	}
	if !ok {
		text.RenderTo(r, m, 0)
		return
	}
	text.RenderDecorationsTo(r, m, 0)
	for _, elem := range built {
		r.appendElement(elem)
	}
}

// canEmitTextAsGlyphs 判断文本块是否适合以原生XPS Glyphs输出
// 入参: text 文本排版结果
// 返回: bool 是否全为纯文本Span
func (r *xpsPageRenderer) canEmitTextAsGlyphs(text *canvas.Text) bool {
	if text.WritingMode != canvas.HorizontalTB {
		return false
	}
	valid := true
	text.WalkSpans(func(_, _ float64, span canvas.TextSpan) {
		if !span.IsText() || span.Face == nil || span.Face.Font == nil || len(span.Glyphs) == 0 {
			valid = false
		}
	})
	return valid
}

// buildGlyphsSpan 尝试将单个横排纯色文本Span通过RegisterDeferredFont和GlyphsBuilder构建为原生XPS Glyphs
// 入参: x Span局部横坐标, y Span局部纵坐标, span 文本片段, m 变换矩阵
// 返回: xpsgo.Element 字形元素, bool 是否成功构建
func (r *xpsPageRenderer) buildGlyphsSpan(x, y float64, span canvas.TextSpan, m canvas.Matrix) (xpsgo.Element, bool) {
	if span.Face == nil || span.Face.Font == nil || len(span.Glyphs) == 0 {
		return nil, false
	}
	if span.Face.Fill.Gradient != nil || span.Face.Fill.Pattern != nil || span.Face.Fill.Color.A == 0 {
		return nil, false
	}
	emSizeXPS := span.Face.Size * codecxps.UnitPerMM
	if !finite(emSizeXPS) || emSizeXPS <= 1e-4 {
		return nil, false
	}
	exportedFont, ok := r.session.registerCanvasFont(span.Face.Font)
	if !ok || exportedFont == nil || exportedFont.resource == nil || exportedFont.resource.UnitsPerEm == 0 {
		return nil, false
	}
	upem := float64(exportedFont.resource.UnitsPerEm)
	hasAnyText := false
	cleanedTexts := make([]string, len(span.Glyphs))
	for i, g := range span.Glyphs {
		cleanedTexts[i] = cleanGlyphText(g.Text)
		if cleanedTexts[i] != "" {
			hasAnyText = true
		}
	}
	clusters := make([]xpsgo.GlyphBuildCluster, 0, len(span.Glyphs))
	for i, g := range span.Glyphs {
		adv := float64(g.XAdvance) * 100.0 / upem
		uOff := float64(g.XOffset) * 100.0 / upem
		vOff := float64(g.YOffset) * 100.0 / upem
		hasU := math.Abs(uOff) > 1e-4
		if !hasU {
			uOff = 0
		}
		hasV := math.Abs(vOff) > 1e-4
		if !hasV {
			vOff = 0
		}
		item := xpsgo.GlyphBuildItem{
			GlyphID:         g.ID,
			AdvanceWidth:    adv,
			HasAdvanceWidth: true,
			UOffset:         uOff,
			HasUOffset:      hasU,
			VOffset:         vOff,
			HasVOffset:      hasV,
		}
		txt := cleanedTexts[i]
		if hasAnyText && txt == "" {
			txt = " "
		}
		clusters = append(clusters, xpsgo.GlyphBuildCluster{
			Text:   txt,
			Glyphs: []xpsgo.GlyphBuildItem{item},
		})
	}
	spanM := m.Translate(x, y)
	if span.Face.FauxItalic != 0 {
		spanM = spanM.Shear(span.Face.FauxItalic, 0)
	}
	xpsMat := xpsgo.Matrix{
		A: spanM[0][0],
		B: -spanM[1][0],
		C: -spanM[0][1],
		D: spanM[1][1],
		E: spanM[0][2] * codecxps.UnitPerMM,
		F: (r.heightMM - spanM[1][2]) * codecxps.UnitPerMM,
	}
	opts := &xpsgo.GlyphsBuildOptions{
		Fill:                    xpsgo.SolidBrush(unpremultiplyRGBA(span.Face.Fill.Color)),
		OmitDefaultAdvanceWidth: true,
	}
	if span.Face.FauxBold > 0 {
		opts.StyleSimulations = xpsgo.StyleSimulationBold
	}
	origin := xpsgo.Point{X: xpsMat.E, Y: xpsMat.F}
	linear := xpsgo.Matrix{A: xpsMat.A, B: xpsMat.B, C: xpsMat.C, D: xpsMat.D}
	if !codecxps.IsIdentity(linear) {
		origin = xpsgo.Point{}
		matCopy := xpsMat
		opts.RenderTransform = &matCopy
	}
	gb := xpsgo.NewGlyphsBuilder(exportedFont.uri, exportedFont.resource, emSizeXPS)
	glyphs, err := gb.BuildClusters(r.session.ctx, clusters, origin, opts)
	if err != nil || glyphs == nil {
		if r.session.ctx.Err() != nil {
			r.err = r.session.ctx.Err()
		}
		return nil, false
	}
	return glyphs, true
}

// registerCanvasFont 提取canvas.Font的SFNT数据并按内容哈希去重注册为延迟子集化混淆字体
// 入参: font canvas字体对象
// 返回: *xpsExportFont 已注册字体, bool 是否成功
func (s *xpsStreamSession) registerCanvasFont(font *canvas.Font) (*xpsExportFont, bool) {
	if font == nil || len(font.Tables) == 0 {
		return nil, false
	}
	return s.registerSFNTData(basefont.SFNTData(font.Tables))
}

// registerSFNTData 按内容哈希去重注册原始SFNT字体数据为延迟子集化混淆字体
// 入参: data SFNT字体字节
// 返回: *xpsExportFont 已注册字体, bool 是否成功
func (s *xpsStreamSession) registerSFNTData(data []byte) (*xpsExportFont, bool) {
	if len(data) == 0 {
		return nil, false
	}
	if err := s.ctx.Err(); err != nil {
		s.err = err
		return nil, false
	}
	key := sha256.Sum256(data)
	if existing, ok := s.fonts[key]; ok {
		return existing, existing != nil
	}
	parsed, err := xpsgo.ParseFontResource(s.ctx, data, 0)
	if err != nil || parsed == nil {
		if s.ctx.Err() != nil {
			s.err = s.ctx.Err()
		}
		return nil, false
	}
	obfuscate := true
	uri, err := s.writer.RegisterDeferredFont(s.ctx, data, &xpsgo.AddFontOptions{
		Obfuscate: &obfuscate,
	})
	if err != nil {
		if s.ctx.Err() != nil {
			s.err = s.ctx.Err()
			return nil, false
		}
		if errors.Is(err, xpsgo.ErrRestricted) || errors.Is(err, xpsgo.ErrUnsupported) {
			s.fonts[key] = nil
			return nil, false
		}
		s.err = err
		return nil, false
	}
	entry := &xpsExportFont{uri: uri, resource: parsed}
	s.fonts[key] = entry
	return entry, true
}
