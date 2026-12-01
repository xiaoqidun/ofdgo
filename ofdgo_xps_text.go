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
	"fmt"
	"math"
	"path"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// onGlyphs 将XPS字形序列转换为OFD TextObject，支持ODTTF解混淆、TTC拆面、字形簇与轮廓回退
// 入参: ctx 取消上下文, ev 字形绘制事件
// 返回: error 转换错误
func (c *xpsSceneConverter) onGlyphs(ctx context.Context, ev xpsgo.WalkGlyphsEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ev.Fill == nil || len(ev.Glyphs) == 0 {
		return nil
	}
	if ev.NeedsRasterFallback || ev.State.OpacityMask != nil || ev.State.Negative || ev.State.PrintColor.Mode == xpsgo.PrintColorGrayscale || ev.State.PrintColor.Mode == xpsgo.PrintColorMonochrome {
		if ev.FallbackReasons&xpsgo.FallbackBitmapFont != 0 && len(ev.Outlines) == len(ev.Glyphs) {
			return c.emitGlyphOutlines(ctx, ev)
		}
		if c.importer.strict {
			return fmt.Errorf("XPS glyphs require raster fallback in strict mode")
		}
		if elem := ev.Element(); elem != nil {
			return c.rasterizeElement(ctx, elem, ev.State)
		}
		return nil
	}
	importedFont, err := c.importer.loadFont(ctx, ev.FontURI, ev.CollectionIndex, ev.HasCollectionIndex)
	if err != nil {
		if len(ev.Outlines) > 0 {
			return c.emitGlyphOutlines(ctx, ev)
		}
		if c.importer.strict {
			return err
		}
		c.importer.addWarning(XPSDiagnostic{Document: c.importer.docIndex + 1, Page: c.pageIndex + 1, Part: ev.FontPart, Element: "Glyphs", Message: err.Error()})
		if elem := ev.Element(); elem != nil {
			return c.rasterizeElement(ctx, elem, ev.State)
		}
		return nil
	}
	return c.emitTextWithExactPositions(ctx, ev, importedFont)
}

// emitTextWithExactPositions 构建带精确定位、字体模拟与CGTransform映射的OFD TextObject
// 入参: ctx 取消上下文, ev 字形绘制事件, font 已注册字体
// 返回: error 转换错误
func (c *xpsSceneConverter) emitTextWithExactPositions(ctx context.Context, ev xpsgo.WalkGlyphsEvent, font *xpsImportedFont) error {
	sizeMM := ev.FontSize * codecxps.MMPerUnit
	if sizeMM <= 1e-6 {
		return nil
	}
	boldSim := ev.StyleSimulations == xpsgo.StyleSimulationBold || ev.StyleSimulations == xpsgo.StyleSimulationBoldItalic
	italicSim := ev.StyleSimulations == xpsgo.StyleSimulationItalic || ev.StyleSimulations == xpsgo.StyleSimulationBoldItalic
	linearMat := xpsgo.Matrix{A: ev.State.Matrix.A, B: ev.State.Matrix.B, C: ev.State.Matrix.C, D: ev.State.Matrix.D}
	if ev.IsSideways {
		linearMat = codecxps.Multiply(linearMat, xpsgo.Matrix{A: 0, B: -1, C: 1, D: 0})
	}
	if italicSim {
		linearMat = codecxps.Multiply(linearMat, xpsgo.Matrix{A: 1, B: 0, C: -math.Tan(20 * math.Pi / 180), D: 1})
	}
	firstPage := xpsgo.Point{X: ev.Glyphs[0].Origin.X * codecxps.MMPerUnit, Y: ev.Glyphs[0].Origin.Y * codecxps.MMPerUnit}
	scaleX := math.Hypot(ev.State.Matrix.A, ev.State.Matrix.B)
	scaleY := math.Hypot(ev.State.Matrix.C, ev.State.Matrix.D)
	padSize := sizeMM * max(1.0, max(scaleX, scaleY))
	minX, maxX := firstPage.X-padSize*0.5, firstPage.X+padSize*0.5
	minY, maxY := firstPage.Y-padSize*1.2, firstPage.Y+padSize*0.5
	for _, g := range ev.Glyphs {
		px := g.Origin.X * codecxps.MMPerUnit
		py := g.Origin.Y * codecxps.MMPerUnit
		ax := (g.Origin.X + g.Advance.X) * codecxps.MMPerUnit
		ay := (g.Origin.Y + g.Advance.Y) * codecxps.MMPerUnit
		minX = min(minX, min(px, ax)-padSize*0.5)
		maxX = max(maxX, max(px, ax)+padSize*0.5)
		minY = min(minY, min(py, ay)-padSize*1.2)
		maxY = max(maxY, max(py, ay)+padSize*0.5)
	}
	if len(ev.Outlines) == len(ev.Glyphs) {
		toMM := codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit)
		margin := max(0.1, padSize*0.05)
		for i, outline := range ev.Outlines {
			if outline == nil || len(outline.Figures) == 0 {
				continue
			}
			glyphMat := codecxps.Multiply(toMM, ev.Glyphs[i].Transform)
			if ob, ok := codecxps.GeometryBounds(outline, glyphMat); ok {
				minX = min(minX, ob.X-margin)
				maxX = max(maxX, ob.X+ob.Width+margin)
				minY = min(minY, ob.Y-margin)
				maxY = max(maxY, ob.Y+ob.Height+margin)
			}
		}
	}
	box := xpsRectToBox(xpsgo.Rect{X: minX, Y: minY, Width: maxX - minX, Height: maxY - minY})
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
	if fillColor == nil {
		return nil
	}
	useCTM := !codecxps.IsIdentity(linearMat)
	invLin := codecxps.Identity()
	if useCTM {
		var ok bool
		invLin, ok = codecxps.Invert(linearMat)
		if !ok {
			if len(ev.Outlines) > 0 {
				return c.emitGlyphOutlines(ctx, ev)
			}
			return nil
		}
	}
	textStr, cgs, startX, startY, deltaX, deltaY := buildOFDTextPayload(ev, font, box, invLin, useCTM)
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
	fillTrue := true
	actions := c.resolveActions(ctx, ev.State)
	textObj := TextObject{
		Boundary:    codecxps.FormatNumbers(box.X, box.Y, box.W, box.H),
		Font:        font.id,
		Size:        sizeMM,
		Fill:        &fillTrue,
		FillColor:   fillColor,
		TextCode:    []TextCode{tc},
		CGTransform: cgs,
		Actions:     actions,
	}
	if useCTM {
		textObj.CTM = codecxps.FormatMatrix(linearMat)
	}
	if boldSim {
		textObj.Weight = 700
		textObj.WeightSet = true
		if !font.bold && basefont.NoSyntheticBold(font.fontName, font.familyName) {
			strokeTrue := true
			strokeColor := (*StrokeColor)(fillColor)
			textObj.Stroke = &strokeTrue
			textObj.StrokeColor = strokeColor
			textObj.LineWidth = sizeMM * 0.02
			textObj.LineWidthSet = true
		}
	}
	clips := c.buildClips(ev.State.Clip, box)
	if clips != nil {
		textObj.Clips = clips
	}
	c.deferStreamLinkIfNeeded(ev.State, actions, box, clips)
	c.objects = append(c.objects, GraphicObject{Type: "TextObject", TextObject: textObj})
	c.importer.report.TextObjects++
	return nil
}

// buildOFDTextPayload 根据XPS字形页面锚点、局部逆变换与簇映射构造OFD TextCode坐标与CGTransform
// 入参: ev 字形绘制事件, font 已注册字体, box 对象毫米外接框, invLin 线性逆矩阵, useCTM 是否启用对象CTM
// 返回: string 文本内容, []CGTransform 字形映射, float64 起始X, float64 起始Y, string 横向步进, string 纵向步进
func buildOFDTextPayload(ev xpsgo.WalkGlyphsEvent, font *xpsImportedFont, box Box, invLin xpsgo.Matrix, useCTM bool) (string, []CGTransform, float64, float64, string, string) {
	n := len(ev.Glyphs)
	if n == 0 {
		return "", nil, 0, 0, "", ""
	}
	locs := make([]xpsgo.Point, n)
	for i, g := range ev.Glyphs {
		rel := xpsgo.Point{
			X: g.Origin.X*codecxps.MMPerUnit - box.X,
			Y: g.Origin.Y*codecxps.MMPerUnit - box.Y,
		}
		if useCTM {
			locs[i] = codecxps.ApplyPoint(invLin, rel)
		} else {
			locs[i] = rel
		}
	}
	var dxVals, dyVals []float64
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
		dxVals = append(dxVals, dx)
		dyVals = append(dyVals, dy)
	}
	dxStr, dyStr := "", ""
	if hasDX {
		dxStr = codecxps.FormatNumbers(dxVals...)
	}
	if hasDY {
		dyStr = codecxps.FormatNumbers(dyVals...)
	}
	var textBuilder strings.Builder
	var cgs []CGTransform
	units := utf16.Encode([]rune(ev.Text))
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
		chunk := ""
		if tStart >= 0 && tEnd > tStart && tEnd <= len(units) {
			chunk = string(utf16.Decode(units[tStart:tEnd]))
		}
		if chunk == "" {
			chunk = " "
		}
		codeCount := utf8.RuneCountInString(chunk)
		glyphCount := j - i
		textBuilder.WriteString(escapeOFDText(chunk))
		needCG := codeCount != glyphCount || ev.BidiLevel&1 == 1
		if !needCG && glyphCount == 1 {
			r, _ := utf8.DecodeRuneInString(chunk)
			if ev.Glyphs[i].ExplicitIndex || font == nil || font.metrics == nil {
				needCG = true
			} else if gid := font.metrics.GlyphIndex(r); gid == 0 || gid != ev.Glyphs[i].Index {
				needCG = true
			}
		}
		if needCG {
			var gids strings.Builder
			for k := i; k < j; k++ {
				if k > i {
					gids.WriteByte(' ')
				}
				gids.WriteString(strconv.FormatUint(uint64(ev.Glyphs[k].Index), 10))
			}
			cgs = append(cgs, CGTransform{
				CodePosition: codePos,
				CodeCount:    codeCount,
				GlyphCount:   glyphCount,
				Glyphs:       gids.String(),
			})
		}
		codePos += codeCount
		i = j
	}
	return textBuilder.String(), cgs, locs[0].X, locs[0].Y, dxStr, dyStr
}

// emitGlyphOutlines 将字形矢量轮廓直接输出为OFD PathObject集合
// 入参: ctx 取消上下文, ev 字形绘制事件
// 返回: error 转换错误
func (c *xpsSceneConverter) emitGlyphOutlines(ctx context.Context, ev xpsgo.WalkGlyphsEvent) error {
	toMM := codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit)
	actions := c.resolveActions(ctx, ev.State)
	for i, outline := range ev.Outlines {
		if outline == nil || len(outline.Figures) == 0 {
			continue
		}
		glyphMat := toMM
		if i < len(ev.Glyphs) {
			glyphMat = codecxps.Multiply(toMM, ev.Glyphs[i].Transform)
		}
		if err := c.emitFilledGeometry(ctx, outline, glyphMat, ev.Fill, ev.State, ev.State.Opacity, actions); err != nil {
			return err
		}
		actions = nil
	}
	return nil
}

// loadFont 读取、解混淆并拆包XPS字体，按内容哈希去重注册至OFD编辑器
// 入参: ctx 取消上下文, fontURI 字体部件URI, collectionIndex TTC面索引, hasCollection 是否声明集合索引
// 返回: *xpsImportedFont 已注册字体记录, error 加载或解析错误
func (p *xpsImporter) loadFont(ctx context.Context, fontURI string, collectionIndex uint32, hasCollection bool) (*xpsImportedFont, error) {
	cacheKey := fontURI
	if hasCollection {
		cacheKey = fontURI + "#" + strconv.FormatUint(uint64(collectionIndex), 10)
	}
	if cached, ok := p.fonts[cacheKey]; ok {
		return cached, nil
	}
	fontRes, err := p.source.Font(ctx, fontURI)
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
	if hasCollection && fontRes.IsCollection {
		if extracted, extErr := xpsgo.ExtractFontFace(sfnt, collectionIndex); extErr == nil && len(extracted) > 0 {
			sfnt = extracted
		}
	}
	hash := sha256.Sum256(sfnt)
	if existing, ok := p.fontByHash[hash]; ok {
		p.fonts[cacheKey] = existing
		return existing, nil
	}
	if p.editor.backends.FontResources == nil || p.editor.backends.Fonts == nil {
		return nil, fmt.Errorf("OFD font backend unavailable")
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
	parsed, err := p.editor.backends.FontResources.OpenFontResource(FontFile{Name: fontName + ext, Data: sfnt}, 0)
	if err != nil {
		return nil, fmt.Errorf("parse XPS font %s: %w", fontURI, err)
	}
	metrics, err := p.editor.backends.Fonts.OpenFont(parsed.Data)
	if err != nil {
		return nil, fmt.Errorf("open XPS font metrics %s: %w", fontURI, err)
	}
	id, err := p.editor.addFontResource(parsed, hash)
	if err != nil {
		return nil, fmt.Errorf("register XPS font %s: %w", fontURI, err)
	}
	p.editor.fontMetrics[id] = metrics
	imported := &xpsImportedFont{
		id:         id,
		metrics:    metrics,
		fontName:   parsed.Font.FontName,
		familyName: parsed.Font.FamilyName,
		bold:       parsed.Font.Bold,
	}
	p.fonts[cacheKey] = imported
	p.fontByHash[hash] = imported
	return imported, nil
}
