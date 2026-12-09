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
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// glyphOutlinesComplete 判断字形事件是否具备完整可用的矢量轮廓，避免纯位图字体或缺失轮廓被静默丢弃
// 入参: ev 字形绘制事件
// 返回: bool 轮廓是否完整可用
func glyphOutlinesComplete(ev xpsgo.WalkGlyphsEvent) bool {
	if len(ev.Outlines) != len(ev.Glyphs) || len(ev.Outlines) == 0 {
		return false
	}
	var units []uint16
	nonEmpty := 0
	for i, outline := range ev.Outlines {
		if outline != nil && len(outline.Figures) > 0 {
			nonEmpty++
			continue
		}
		g := ev.Glyphs[i]
		if g.TextStart < 0 || g.TextEnd <= g.TextStart {
			return false
		}
		if units == nil {
			units = utf16.Encode([]rune(ev.Text))
		}
		if g.TextEnd > len(units) {
			return false
		}
		chunk := string(utf16.Decode(units[g.TextStart:g.TextEnd]))
		if chunk == "" {
			return false
		}
		for _, r := range chunk {
			if !unicode.IsSpace(r) {
				return false
			}
		}
	}
	return nonEmpty > 0
}

// resolveGlyphOutlines 仅在必须退化为矢量轮廓时按需单行解析字形几何，命中xpsgo跨页轮廓缓存
// 入参: ctx 取消Context, ev 字形绘制事件
// 返回: xpsgo.WalkGlyphsEvent 附带轮廓的事件, bool 轮廓是否完整可用, error 取消错误
func (c *xpsSceneConverter) resolveGlyphOutlines(ctx context.Context, ev xpsgo.WalkGlyphsEvent) (xpsgo.WalkGlyphsEvent, bool, error) {
	if glyphOutlinesComplete(ev) {
		return ev, true, nil
	}
	if c.importer == nil || c.importer.source == nil {
		return ev, false, nil
	}
	outlines, err := c.importer.source.ResolveGlyphsOutlines(ctx, ev)
	if err != nil {
		if ctx.Err() != nil {
			return ev, false, ctx.Err()
		}
		return ev, false, nil
	}
	ev.Outlines = outlines
	return ev, glyphOutlinesComplete(ev), nil
}

// onGlyphs 将XPS字形序列转换为OFD TextObject，支持ODTTF解混淆、TTC拆面、字形簇与轮廓回退
// 入参: ctx 取消Context, ev 字形绘制事件
// 返回: error 转换错误
func (c *xpsSceneConverter) onGlyphs(ctx context.Context, ev xpsgo.WalkGlyphsEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.capturePageState(ev.State)
	c.clearPendingImageLink()
	if len(ev.Glyphs) == 0 {
		return nil
	}
	if ev.Fill != nil {
		hasSpecialEffect := ev.State.OpacityMask != nil || ev.State.Negative || ev.State.PrintColor.Mode == xpsgo.PrintColorGrayscale || ev.State.PrintColor.Mode == xpsgo.PrintColorMonochrome
		otherReasons := ev.FallbackReasons &^ (xpsgo.FallbackVisualBrushTile | xpsgo.FallbackImageTile | xpsgo.FallbackMissingWatermarkFont)
		if !hasSpecialEffect && ev.NeedsRasterFallback && otherReasons == xpsgo.FallbackBitmapFont {
			resolvedEv, ok, err := c.resolveGlyphOutlines(ctx, ev)
			if err != nil {
				return err
			}
			if ok {
				return c.emitGlyphOutlines(ctx, resolvedEv)
			}
		}
		if hasSpecialEffect || (ev.NeedsRasterFallback && (otherReasons != 0 || ev.FallbackReasons == xpsgo.FallbackNone)) {
			if c.importer.strict {
				return fmt.Errorf("XPS glyphs require raster fallback in strict mode")
			}
			if elem := ev.Element(); elem != nil {
				return c.rasterizeElement(ctx, elem, ev.State)
			}
			return nil
		}
	}
	importedFont, err := c.importer.loadFont(ctx, ev.FontURI, ev.CollectionIndex, ev.HasCollectionIndex)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrBackendUnavailable) || c.importer.strict {
			return err
		}
		resolvedEv, ok, outlineErr := c.resolveGlyphOutlines(ctx, ev)
		if outlineErr != nil {
			return outlineErr
		}
		if ok {
			return c.emitGlyphOutlines(ctx, resolvedEv)
		}
		c.importer.addWarning(Diagnostic{Document: c.importer.docIndex + 1, Page: c.pageIndex + 1, Part: ev.FontPart, Element: "Glyphs", Message: err.Error()})
		if elem := ev.Element(); elem != nil {
			return c.rasterizeElement(ctx, elem, ev.State)
		}
		return nil
	}
	return c.emitTextWithExactPositions(ctx, ev, importedFont)
}

// xpsGlyphsBoundsMM 按字体真实度量、字形包围盒与可选轮廓经linearMat精确计算OFD TextObject毫米外接框
// 入参: ev 字形绘制事件, font 已注册字体, sizeMM 毫米字号, linearMat 字形线性变换矩阵, boldSim 是否粗体模拟
// 返回: Box 毫米外接框
func xpsGlyphsBoundsMM(ev xpsgo.WalkGlyphsEvent, font *xpsImportedFont, sizeMM float64, linearMat xpsgo.Matrix, boldSim bool) Box {
	ascentMM, descentMM := sizeMM*0.9, sizeMM*0.25
	var upem float64
	if font != nil && font.metrics != nil {
		upem = float64(font.metrics.UnitsPerEm())
		if upem > 0 {
			asc, desc, _ := font.metrics.VerticalMetrics()
			if asc > 0 || desc > 0 {
				ascentMM = float64(asc) * sizeMM / upem
				descentMM = float64(desc) * sizeMM / upem
			}
		}
	}
	if ascentMM < sizeMM*0.5 {
		ascentMM = sizeMM * 0.85
	}
	if descentMM < sizeMM*0.1 {
		descentMM = sizeMM * 0.2
	}
	var glyphBounds FontGlyphBounds
	if font != nil && font.metrics != nil {
		glyphBounds, _ = font.metrics.(FontGlyphBounds)
	}
	boldPad := 0.0
	if boldSim {
		boldPad = sizeMM * 0.04
	}
	var minX, minY, maxX, maxY float64
	found := false
	addPoint := func(x, y float64) {
		if !finite(x) || !finite(y) {
			return
		}
		if !found {
			minX, maxX, minY, maxY, found = x, x, y, y, true
			return
		}
		minX, maxX = min(minX, x), max(maxX, x)
		minY, maxY = min(minY, y), max(maxY, y)
	}
	for _, g := range ev.Glyphs {
		gx := g.Transform.E * codecxps.MMPerUnit
		gy := g.Transform.F * codecxps.MMPerUnit
		advMM := sizeMM * 0.5
		if font != nil && font.metrics != nil && upem > 0 {
			if adv := font.metrics.GlyphAdvance(g.Index); adv > 0 {
				advMM = float64(adv) * sizeMM / upem
			}
		}
		lx0, ly0, lx1, ly1 := 0.0, -ascentMM, advMM, descentMM
		if glyphBounds != nil {
			if gb, err := glyphBounds.GlyphBounds(g.Index, sizeMM); err == nil && gb.W > 0 && gb.H > 0 {
				lx0 = min(lx0, gb.X)
				ly0 = min(ly0, gb.Y)
				lx1 = max(lx1, gb.X+gb.W)
				ly1 = max(ly1, gb.Y+gb.H)
			}
		}
		lx0 -= boldPad
		ly0 -= boldPad
		lx1 += boldPad
		ly1 += boldPad
		corners := [4]xpsgo.Point{
			{X: lx0, Y: ly0},
			{X: lx1, Y: ly0},
			{X: lx1, Y: ly1},
			{X: lx0, Y: ly1},
		}
		for _, c := range corners {
			p := codecxps.ApplyPoint(linearMat, c)
			addPoint(gx+p.X, gy+p.Y)
		}
	}
	if !found {
		first := ev.Glyphs[0]
		px := first.Transform.E * codecxps.MMPerUnit
		py := first.Transform.F * codecxps.MMPerUnit
		minX, maxX = px-sizeMM*0.5, px+sizeMM*0.5
		minY, maxY = py-sizeMM, py+sizeMM*0.3
	}
	scale := max(1.0, max(math.Hypot(linearMat.A, linearMat.B), math.Hypot(linearMat.C, linearMat.D)))
	margin := max(0.05, sizeMM*scale*0.03)
	minX -= margin
	minY -= margin
	maxX += margin
	maxY += margin
	return xpsRectToBox(xpsgo.Rect{X: minX, Y: minY, Width: maxX - minX, Height: maxY - minY})
}

// emitTextWithExactPositions 构建带精确定位、字体模拟与CGTransform映射的OFD TextObject
// 入参: ctx 取消Context, ev 字形绘制事件, font 已注册字体
// 返回: error 转换错误
func (c *xpsSceneConverter) emitTextWithExactPositions(ctx context.Context, ev xpsgo.WalkGlyphsEvent, font *xpsImportedFont) error {
	sizeMM := ev.FontSize * codecxps.MMPerUnit
	if sizeMM <= 1e-6 {
		return nil
	}
	boldSim := ev.StyleSimulations == xpsgo.StyleSimulationBold || ev.StyleSimulations == xpsgo.StyleSimulationBoldItalic
	italicSim := ev.StyleSimulations == xpsgo.StyleSimulationItalic || ev.StyleSimulations == xpsgo.StyleSimulationBoldItalic
	linearMat := xpsgo.Matrix{A: ev.State.Matrix.A, B: ev.State.Matrix.B, C: ev.State.Matrix.C, D: ev.State.Matrix.D}
	shear := math.Tan(20 * math.Pi / 180)
	if ev.IsSideways && italicSim {
		linearMat = codecxps.Multiply(linearMat, xpsgo.Matrix{A: shear, B: -1, C: 1, D: 0})
	} else if ev.IsSideways {
		linearMat = codecxps.Multiply(linearMat, xpsgo.Matrix{A: 0, B: -1, C: 1, D: 0})
	} else if italicSim {
		linearMat = codecxps.Multiply(linearMat, xpsgo.Matrix{A: 1, B: 0, C: -shear, D: 1})
	}
	box := xpsGlyphsBoundsMM(ev, font, sizeMM, linearMat, boldSim)
	fillColor, fallback, err := c.importer.buildBrush(ctx, ev.Fill, ev.State, ev.State.Opacity, box)
	if err != nil {
		return err
	}
	if fallback {
		if c.importer.strict {
			return fmt.Errorf("XPS glyphs brush requires raster fallback in strict mode")
		}
		if elem := ev.Element(); elem != nil {
			return c.rasterizeElement(ctx, elem, ev.State)
		}
		return nil
	}
	useCTM := !codecxps.IsIdentity(linearMat)
	invLin := codecxps.Identity()
	if useCTM {
		var ok bool
		invLin, ok = codecxps.Invert(linearMat)
		if !ok {
			resolvedEv, okOutline, outlineErr := c.resolveGlyphOutlines(ctx, ev)
			if outlineErr != nil {
				return outlineErr
			}
			if okOutline {
				return c.emitGlyphOutlines(ctx, resolvedEv)
			}
			return nil
		}
	}
	if c.scratch == nil {
		c.scratch = &xpsTextScratch{}
	}
	textStr, cgs, startX, startY, deltaX, deltaY := buildOFDTextPayload(ev, font, box, invLin, useCTM, c.scratch)
	if textStr == "" {
		return nil
	}
	tc := TextCode{
		X:      codecxps.FormatNumbers(startX),
		Y:      codecxps.FormatNumbers(startY),
		DeltaX: deltaX,
		DeltaY: deltaY,
		Value:  textStr,
	}
	actions := c.resolveActions(ctx, ev.State)
	textObj := c.arena.allocText()
	textObj.Boundary = codecxps.FormatNumbers(box.X, box.Y, box.W, box.H)
	textObj.Font = font.id
	textObj.Size = sizeMM
	textObj.Fill = c.arena.allocBool(fillColor != nil)
	textObj.Stroke = c.arena.allocBool(false)
	textObj.FillColor = fillColor
	textObj.TextCode = c.arena.allocTextCode(tc)
	textObj.CGTransform = cgs
	textObj.Actions = actions
	if useCTM {
		textObj.CTM = codecxps.FormatMatrix(linearMat)
	}
	if boldSim {
		textObj.Weight = 700
		textObj.WeightSet = true
		if fillColor != nil && !font.bold && basefont.NoSyntheticBold(font.fontName, font.familyName) {
			textObj.Stroke = c.arena.allocBool(true)
			textObj.StrokeColor = (*StrokeColor)(fillColor)
			textObj.LineWidth = sizeMM * 0.02
			textObj.LineWidthSet = true
		}
	}
	clips, emptyClip := c.buildClips(ev.State.Clip, box)
	if emptyClip {
		return nil
	}
	if clips != nil {
		textObj.Clips = clips
	}
	c.deferStreamLinkIfNeeded(ev.State, actions, box, clips)
	c.objects = append(c.objects, GraphicObject{Type: "TextObject", TextObject: textObj})
	c.importer.report.TextObjects++
	return nil
}

// buildOFDTextPayload 根据XPS字形页面锚点、局部逆变换与簇映射构造OFD TextCode坐标与CGTransform，复用临时切片与字符串缓冲
// 入参: ev 字形绘制事件, font 已注册字体, box 对象毫米外接框, invLin 线性逆矩阵, useCTM 是否启用对象CTM, scratch 可复用缓冲
// 返回: string 文本内容, []CGTransform 字形映射, float64 起始X, float64 起始Y, string 横向步进, string 纵向步进
func buildOFDTextPayload(ev xpsgo.WalkGlyphsEvent, font *xpsImportedFont, box Box, invLin xpsgo.Matrix, useCTM bool, scratch *xpsTextScratch) (string, []CGTransform, float64, float64, string, string) {
	n := len(ev.Glyphs)
	if n == 0 {
		return "", nil, 0, 0, "", ""
	}
	if scratch == nil {
		scratch = &xpsTextScratch{}
	}
	if cap(scratch.locs) < n {
		scratch.locs = make([]xpsgo.Point, n)
	}
	locs := scratch.locs[:n]
	for i, g := range ev.Glyphs {
		rel := xpsgo.Point{
			X: g.Transform.E*codecxps.MMPerUnit - box.X,
			Y: g.Transform.F*codecxps.MMPerUnit - box.Y,
		}
		if useCTM {
			locs[i] = codecxps.ApplyPoint(invLin, rel)
		} else {
			locs[i] = rel
		}
	}
	dxStr, dyStr := "", ""
	if n > 1 {
		m := n - 1
		if cap(scratch.dxVals) < m {
			scratch.dxVals = make([]float64, m)
		}
		if cap(scratch.dyVals) < m {
			scratch.dyVals = make([]float64, m)
		}
		dxVals := scratch.dxVals[:m]
		dyVals := scratch.dyVals[:m]
		hasDX, hasDY := false, false
		for i := 1; i < n; i++ {
			dx := locs[i].X - locs[i-1].X
			dy := locs[i].Y - locs[i-1].Y
			if math.Abs(dx) > 1e-6 {
				hasDX = true
			}
			if math.Abs(dy) > 1e-6 {
				hasDY = true
			}
			dxVals[i-1] = dx
			dyVals[i-1] = dy
		}
		if hasDX {
			dxStr = codecxps.FormatNumbers(dxVals...)
		}
		if hasDY {
			dyStr = codecxps.FormatNumbers(dyVals...)
		}
	}
	units := scratch.units[:0]
	for _, r := range ev.Text {
		if r <= 0xFFFF {
			units = append(units, uint16(r))
		} else {
			r1, r2 := utf16.EncodeRune(r)
			units = append(units, uint16(r1), uint16(r2))
		}
	}
	scratch.units = units
	scratch.textBuilder.Reset()
	scratch.textBuilder.Grow(len(ev.Text))
	var cgs []CGTransform
	codePos := 0
	for i := 0; i < n; {
		clusterID := ev.Glyphs[i].Cluster
		j := i + 1
		for j < n && ev.Glyphs[j].Cluster == clusterID {
			j++
		}
		tStart, tEnd := ev.Glyphs[i].TextStart, ev.Glyphs[i].TextEnd
		for k := i + 1; k < j; k++ {
			if ev.Glyphs[k].TextStart < tStart {
				tStart = ev.Glyphs[k].TextStart
			}
			if ev.Glyphs[k].TextEnd > tEnd {
				tEnd = ev.Glyphs[k].TextEnd
			}
		}
		runes := scratch.runes[:0]
		if tStart >= 0 && tEnd > tStart && tEnd <= len(units) {
			for u := tStart; u < tEnd; u++ {
				r1 := rune(units[u])
				if r1 < 0xD800 || r1 > 0xDFFF {
					runes = append(runes, r1)
				} else if r1 <= 0xDBFF && u+1 < tEnd && units[u+1] >= 0xDC00 && units[u+1] <= 0xDFFF {
					runes = append(runes, utf16.DecodeRune(r1, rune(units[u+1])))
					u++
				} else {
					runes = append(runes, utf8.RuneError)
				}
			}
		}
		if len(runes) == 0 {
			runes = append(runes, ' ')
		}
		scratch.runes = runes
		codeCount := len(runes)
		glyphCount := j - i
		for _, char := range runes {
			if char < ' ' || char == '\\' || char == '\ufffe' || char == '\uffff' {
				fmt.Fprintf(&scratch.textBuilder, "\\%04X", char)
			} else {
				scratch.textBuilder.WriteRune(char)
			}
		}
		needCG := codeCount != glyphCount || ev.BidiLevel&1 == 1
		if !needCG {
			for k, r := range runes {
				if ev.Glyphs[i+k].ExplicitIndex || font == nil || font.metrics == nil {
					needCG = true
					break
				}
				if gid := font.metrics.GlyphIndex(r); gid == 0 || gid != ev.Glyphs[i+k].Index {
					needCG = true
					break
				}
			}
		}
		if needCG {
			scratch.gidBuilder.Reset()
			for k := i; k < j; k++ {
				if k > i {
					scratch.gidBuilder.WriteByte(' ')
				}
				scratch.numBuf = strconv.AppendUint(scratch.numBuf[:0], uint64(ev.Glyphs[k].Index), 10)
				scratch.gidBuilder.Write(scratch.numBuf)
			}
			cgs = append(cgs, CGTransform{
				CodePosition: codePos,
				CodeCount:    codeCount,
				GlyphCount:   glyphCount,
				Glyphs:       scratch.gidBuilder.String(),
			})
		}
		codePos += codeCount
		i = j
	}
	return scratch.textBuilder.String(), cgs, locs[0].X, locs[0].Y, dxStr, dyStr
}

// emitGlyphOutlines 将字形矢量轮廓直接输出为OFD PathObject集合
// 入参: ctx 取消Context, ev 字形绘制事件
// 返回: error 转换错误
func (c *xpsSceneConverter) emitGlyphOutlines(ctx context.Context, ev xpsgo.WalkGlyphsEvent) error {
	toMM := codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit)
	state := ev.State
	actions := c.resolveActions(ctx, state)
	elem := ev.Element()
	for i, outline := range ev.Outlines {
		if outline == nil || len(outline.Figures) == 0 {
			continue
		}
		glyphMat := toMM
		if outline.Transform == nil && i < len(ev.Glyphs) {
			glyphMat = codecxps.Multiply(toMM, ev.Glyphs[i].Transform)
		}
		beforeObjs := len(c.objects)
		beforeDeferred := len(c.importer.deferredLinks)
		rasterized, err := c.emitFilledGeometry(ctx, outline, glyphMat, ev.Fill, state, state.Opacity, actions, elem)
		if err != nil {
			return err
		}
		if rasterized {
			return nil
		}
		if len(c.objects) > beforeObjs || len(c.importer.deferredLinks) > beforeDeferred {
			actions = nil
			state.NavigateURI = ""
		}
	}
	return nil
}

// loadFont 读取、解混淆并拆包XPS字体，按内容哈希去重注册至OFD编辑器，并发模式下写入页级暂存区
// 入参: ctx 取消Context, fontURI 字体部件URI, collectionIndex TTC面索引, hasCollection 是否声明集合索引
// 返回: *xpsImportedFont 已注册或暂存字体记录, error 加载或解析错误
func (p *xpsImporter) loadFont(ctx context.Context, fontURI string, collectionIndex uint32, hasCollection bool) (*xpsImportedFont, error) {
	baseURI, _, _ := strings.Cut(fontURI, "#")
	lookupURI := fontURI
	cacheKey := baseURI
	if hasCollection {
		cacheKey = baseURI + "#" + strconv.FormatUint(uint64(collectionIndex), 10)
		lookupURI = cacheKey
	}
	if cached, ok := p.fonts[cacheKey]; ok {
		return cached, nil
	}
	readFont := func() (*xpsCachedFont, error) {
		fontRes, err := p.source.Font(ctx, lookupURI)
		if err != nil {
			return nil, fmt.Errorf("load XPS font %s: %w", fontURI, err)
		}
		sfnt, err := fontRes.StandaloneData(ctx)
		if err != nil {
			return nil, fmt.Errorf("extract XPS font %s: %w", fontURI, err)
		}
		if len(sfnt) == 0 {
			return nil, fmt.Errorf("empty XPS font %s", fontURI)
		}
		if p.fontResources == nil || p.fontBackend == nil {
			return nil, fmt.Errorf("font backend: %w", ErrBackendUnavailable)
		}
		fontName := fontRes.PostScriptName
		if fontName == "" {
			fontName = fontRes.FullName
		}
		if fontName == "" {
			fontName = fontRes.FamilyName
		}
		if fontName == "" {
			fontName = strings.TrimSuffix(path.Base(fontRes.Part), path.Ext(fontRes.Part))
		}
		ext := ".ttf"
		if fontRes.IsCFF {
			ext = ".otf"
		}
		parsed, err := p.fontResources.OpenFontResource(FontFile{Name: fontName + ext, Data: sfnt}, 0)
		if err != nil {
			if fixed, repaired, _, _, fixErr := basefont.FixDataAggressive(sfnt, true, true); fixErr == nil && fixed && len(repaired) > 0 {
				if retryParsed, retryErr := p.fontResources.OpenFontResource(FontFile{Name: fontName + ext, Data: repaired}, 0); retryErr == nil {
					parsed, err, sfnt = retryParsed, nil, repaired
				}
			}
		}
		if err != nil {
			return nil, fmt.Errorf("parse XPS font %s: %w", fontURI, err)
		}
		metrics, err := p.fontBackend.OpenFont(parsed.Data)
		if err != nil {
			return nil, fmt.Errorf("open XPS font metrics %s: %w", fontURI, err)
		}
		return &xpsCachedFont{hash: sha256.Sum256(sfnt), parsed: parsed, metrics: metrics}, nil
	}
	var loaded *xpsCachedFont
	var err error
	if p.shared != nil {
		loaded, err = p.shared.loadFont(ctx, cacheKey, readFont)
	} else {
		loaded, err = readFont()
	}
	if err != nil {
		return nil, err
	}
	if existing, ok := p.fontByHash[loaded.hash]; ok {
		p.fonts[cacheKey] = existing
		return existing, nil
	}
	var id string
	if p.stage != nil {
		id = p.stage.addFont(cacheKey, loaded)
	} else {
		id, err = p.editor.addFontResource(loaded.parsed, loaded.hash)
		if err != nil {
			return nil, fmt.Errorf("register XPS font %s: %w", fontURI, err)
		}
		p.editor.fontMetrics[id] = loaded.metrics
	}
	imported := &xpsImportedFont{
		id:         id,
		metrics:    loaded.metrics,
		fontName:   loaded.parsed.Font.FontName,
		familyName: loaded.parsed.Font.FamilyName,
		bold:       loaded.parsed.Font.Bold,
	}
	p.fonts[cacheKey] = imported
	p.fontByHash[loaded.hash] = imported
	return imported, nil
}
