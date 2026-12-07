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
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"
	"math"
	"strings"

	"github.com/xiaoqidun/gfxgo"
)

// VisualSealOptions 描述纯Go高清透明可视印章生成参数
type VisualSealOptions struct {
	Style    string  `json:"style"`
	Title    string  `json:"title"`
	SubTitle string  `json:"subTitle"`
	Code     string  `json:"code"`
	Color    string  `json:"color"`
	WidthMM  float64 `json:"widthMM"`
	HeightMM float64 `json:"heightMM"`
	DPI      float64 `json:"dpi"`
	Inverted bool    `json:"inverted"`
	FontData []byte  `json:"-"`
}

// GenerateVisualSeal 使用gfxgo高精度抗锯齿渲染圆形公章、椭圆财务章、方形私章或业务图章并返回透明PNG字节
// 入参: options 印章样式与文字配置
// 返回: []byte 透明底高清PNG字节, error 参数或渲染错误
func GenerateVisualSeal(options VisualSealOptions) ([]byte, error) {
	style := strings.ToLower(strings.TrimSpace(options.Style))
	if style == "" {
		style = "round"
	}
	switch style {
	case "round", "oval", "square", "business":
	default:
		return nil, fmt.Errorf("unsupported visual seal style %q", style)
	}
	dpi := options.DPI
	if dpi <= 0 {
		dpi = 300
	}
	if dpi < 72 || dpi > 600 {
		return nil, fmt.Errorf("seal dpi %.1f out of range", dpi)
	}
	wMM, hMM := options.WidthMM, options.HeightMM
	switch style {
	case "round":
		if wMM <= 0 {
			wMM = 42
		}
		hMM = wMM
	case "oval":
		if wMM <= 0 {
			wMM = 45
		}
		if hMM <= 0 {
			hMM = 30
		}
	case "square":
		if wMM <= 0 {
			wMM = 22
		}
		hMM = wMM
	case "business":
		if wMM <= 0 {
			wMM = 56
		}
		if hMM <= 0 {
			hMM = 24
		}
	}
	if wMM < 8 || wMM > 200 || hMM < 8 || hMM > 200 {
		return nil, fmt.Errorf("seal size %.1fx%.1fmm out of range", wMM, hMM)
	}
	colorRGB := strings.TrimSpace(options.Color)
	if colorRGB == "" {
		colorRGB = "214 29 36"
	}
	rgba := parseRGBString(colorRGB, color.NRGBA{R: 214, G: 29, B: 36, A: 255})
	sealColor := gfxgo.FromPremulRGBA(color.RGBA{R: rgba.R, G: rgba.G, B: rgba.B, A: 255})
	whiteColor := gfxgo.White
	var font FontOutlines
	if len(options.FontData) > 0 {
		fm, err := SFNTBackend{}.OpenFont(options.FontData)
		if err != nil {
			return nil, fmt.Errorf("load seal font: %w", err)
		}
		if fo, ok := fm.(FontOutlines); ok {
			font = fo
		}
	}
	scale := dpi / 25.4
	pxW := max(16, int(math.Ceil(wMM*scale)))
	pxH := max(16, int(math.Ceil(hMM*scale)))
	rec := gfxgo.NewRecorder()
	pxScale := gfxgo.Scale(scale, scale)
	rec.SetMatrix(pxScale)
	switch style {
	case "round":
		drawRoundSeal(rec, pxScale, wMM, hMM, sealColor, font, options)
	case "oval":
		drawOvalSeal(rec, pxScale, wMM, hMM, sealColor, font, options)
	case "square":
		drawSquareSeal(rec, pxScale, wMM, hMM, sealColor, whiteColor, font, options)
	case "business":
		drawBusinessSeal(rec, pxScale, wMM, hMM, sealColor, font, options)
	}
	img := image.NewRGBA(image.Rect(0, 0, pxW, pxH))
	if err := gfxgo.RenderInto(context.Background(), rec.Finish(), img, gfxgo.RenderOptions{
		ColorSpace: gfxgo.SRGB(),
		Background: &gfxgo.Transparent,
	}); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// RemoveWhiteBackground 将签名照片或浅色底图的白色背景平滑转为透明Alpha并保留深色墨迹，输出透明PNG
// 入参: data 原图字节（PNG/JPEG）, threshold 白色亮度阈值（0时默认225）
// 返回: []byte 透明底PNG字节, error 解码或编码错误
func RemoveWhiteBackground(data []byte, threshold uint8) ([]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("empty image data")
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	th := float64(threshold)
	if th <= 0 {
		th = 225
	}
	low := math.Max(0, th-65)
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.NRGBAModel.Convert(src.At(bounds.Min.X+x, bounds.Min.Y+y)).(color.NRGBA)
			if c.A == 0 {
				continue
			}
			lum := 0.299*float64(c.R) + 0.587*float64(c.G) + 0.114*float64(c.B)
			maxC := float64(max(c.R, max(c.G, c.B)))
			minC := float64(min(c.R, min(c.G, c.B)))
			chroma := maxC - minC
			if lum >= th && chroma < 30 {
				continue
			}
			alpha := float64(c.A)
			if lum > low && chroma < 40 {
				factor := (th - lum) / math.Max(1, th-low)
				alpha = math.Round(alpha * math.Max(0, math.Min(1, factor)))
			}
			dst.SetNRGBA(x, y, color.NRGBA{R: c.R, G: c.G, B: c.B, A: uint8(alpha)})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, dst); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// drawRoundSeal 绘制标准圆形公章（双环、居中五角星、上弧标题、居中副标与下弧防伪码）
// 入参: rec 矢量录制器, pxScale 像素缩放矩阵, w 宽度mm, h 高度mm, col 印章色, font 可选字体, options 印章选项
func drawRoundSeal(rec *gfxgo.Recorder, pxScale gfxgo.Matrix, w, h float64, col gfxgo.Color, font FontOutlines, options VisualSealOptions) {
	cx, cy := w/2, h/2
	half := math.Min(w, h) / 2
	strokeW := math.Max(0.9, half*0.06)
	r := half - strokeW/2 - 0.35
	innerR := r - strokeW/2 - 0.75
	paint := gfxgo.Solid(col)
	rec.SetMatrix(pxScale)
	rec.Stroke(sealEllipsePath(cx, cy, r, r), gfxgo.StrokeStyle{Width: strokeW, Join: gfxgo.JoinRound, Cap: gfxgo.CapRound}, paint)
	rec.Stroke(sealEllipsePath(cx, cy, innerR, innerR), gfxgo.StrokeStyle{Width: 0.28, Join: gfxgo.JoinRound, Cap: gfxgo.CapRound}, paint)
	starOuter := innerR * 0.31
	rec.Fill(sealStarPath(cx, cy, starOuter, starOuter*0.382), gfxgo.FillNonZero, paint)
	if font == nil {
		return
	}
	title := []rune(strings.TrimSpace(options.Title))
	if len(title) > 0 {
		fontSize := math.Min(4.6, math.Max(2.4, innerR*0.24))
		arcR := innerR - fontSize*0.58 - 1.1
		drawArcText(rec, pxScale, font, title, cx, cy, arcR, arcR, -math.Pi/2, math.Pi*1.28, fontSize, 0.18, false, paint)
	}
	if sub := strings.TrimSpace(options.SubTitle); sub != "" {
		subSize := math.Min(3.6, math.Max(2.0, innerR*0.185))
		drawCenteredLine(rec, pxScale, font, sub, cx, cy+innerR*0.48, innerR*1.05, subSize, paint)
	}
	if code := []rune(strings.TrimSpace(options.Code)); len(code) > 0 {
		codeSize := math.Min(2.2, math.Max(1.4, innerR*0.115))
		codeR := innerR - codeSize*0.58 - 0.9
		drawArcText(rec, pxScale, font, code, cx, cy, codeR, codeR, math.Pi/2, math.Pi*0.78, codeSize, 0.12, true, paint)
	}
}

// drawOvalSeal 绘制标准椭圆财务/发票专用章
// 入参: rec 矢量录制器, pxScale 像素缩放矩阵, w 宽度mm, h 高度mm, col 印章色, font 可选字体, options 印章选项
func drawOvalSeal(rec *gfxgo.Recorder, pxScale gfxgo.Matrix, w, h float64, col gfxgo.Color, font FontOutlines, options VisualSealOptions) {
	cx, cy := w/2, h/2
	strokeW := 1.0
	rx, ry := w/2-strokeW/2-0.35, h/2-strokeW/2-0.35
	irx, iry := rx-1.15, ry-1.15
	paint := gfxgo.Solid(col)
	rec.SetMatrix(pxScale)
	rec.Stroke(sealEllipsePath(cx, cy, rx, ry), gfxgo.StrokeStyle{Width: strokeW, Join: gfxgo.JoinRound, Cap: gfxgo.CapRound}, paint)
	rec.Stroke(sealEllipsePath(cx, cy, irx, iry), gfxgo.StrokeStyle{Width: 0.25, Join: gfxgo.JoinRound, Cap: gfxgo.CapRound}, paint)
	if font == nil {
		return
	}
	title := []rune(strings.TrimSpace(options.Title))
	if len(title) > 0 {
		fontSize := math.Min(3.6, math.Max(2.0, iry*0.25))
		arx, ary := irx-fontSize*0.58-0.9, iry-fontSize*0.58-0.9
		drawArcText(rec, pxScale, font, title, cx, cy, arx, ary, -math.Pi/2, math.Pi*1.15, fontSize, 0.16, false, paint)
	}
	if code := strings.TrimSpace(options.Code); code != "" {
		drawCenteredLine(rec, pxScale, font, code, cx, cy+0.4, irx*1.45, math.Min(2.8, iry*0.19), paint)
	}
	if sub := strings.TrimSpace(options.SubTitle); sub != "" {
		drawCenteredLine(rec, pxScale, font, sub, cx, cy+iry*0.48, irx*1.25, math.Min(3.2, iry*0.23), paint)
	}
}

// drawSquareSeal 绘制方形私章或法人章（支持朱文阳刻与白文阴刻）
// 入参: rec 矢量录制器, pxScale 像素缩放矩阵, w 宽度mm, h 高度mm, col 印章色, white 阴刻字色, font 可选字体, options 印章选项
func drawSquareSeal(rec *gfxgo.Recorder, pxScale gfxgo.Matrix, w, h float64, col, white gfxgo.Color, font FontOutlines, options VisualSealOptions) {
	pad := 0.8
	var outer gfxgo.PathBuilder
	outer.AddRect(gfxgo.RectXYWH(pad, pad, w-pad*2, h-pad*2))
	paint := gfxgo.Solid(col)
	textPaint := paint
	rec.SetMatrix(pxScale)
	if options.Inverted {
		rec.Fill(outer.Build(), gfxgo.FillNonZero, paint)
		textPaint = gfxgo.Solid(white)
	} else {
		rec.Stroke(outer.Build(), gfxgo.StrokeStyle{Width: math.Max(0.85, w*0.055), Join: gfxgo.JoinMiter, Cap: gfxgo.CapSquare}, paint)
	}
	if font == nil {
		return
	}
	chars := []rune(strings.TrimSpace(options.Title))
	if len(chars) == 0 {
		return
	}
	if len(chars) == 2 {
		chars = append(chars, '之', '印')
	} else if len(chars) == 3 {
		if chars[2] == '印' {
			chars = []rune{chars[0], chars[1], '之', '印'}
		} else {
			chars = append(chars, '印')
		}
	}
	inner := math.Min(w, h) - pad*2 - 3.2
	if len(chars) == 4 {
		cell := inner / 2
		size := cell * 0.82
		coords := [4][2]float64{
			{w/2 + cell/2, h/2 - cell/2},
			{w/2 + cell/2, h/2 + cell/2},
			{w/2 - cell/2, h/2 - cell/2},
			{w/2 - cell/2, h/2 + cell/2},
		}
		for i, ch := range chars {
			drawSingleGlyph(rec, pxScale, font, ch, coords[i][0], coords[i][1], size, 0, true, textPaint)
		}
		return
	}
	drawCenteredLine(rec, pxScale, font, string(chars), w/2, h/2, inner, math.Min(inner*0.42, inner/float64(len(chars))*1.1), textPaint)
}

// drawBusinessSeal 绘制带双线外框、主标题与副标/日期的业务审批章
// 入参: rec 矢量录制器, pxScale 像素缩放矩阵, w 宽度mm, h 高度mm, col 印章色, font 可选字体, options 印章选项
func drawBusinessSeal(rec *gfxgo.Recorder, pxScale gfxgo.Matrix, w, h float64, col gfxgo.Color, font FontOutlines, options VisualSealOptions) {
	paint := gfxgo.Solid(col)
	rec.SetMatrix(pxScale)
	var b1, b2 gfxgo.PathBuilder
	b1.AddRect(gfxgo.RectXYWH(0.8, 0.8, w-1.6, h-1.6))
	b2.AddRect(gfxgo.RectXYWH(1.9, 1.9, w-3.8, h-3.8))
	rec.Stroke(b1.Build(), gfxgo.StrokeStyle{Width: 0.85, Join: gfxgo.JoinMiter, Cap: gfxgo.CapSquare}, paint)
	rec.Stroke(b2.Build(), gfxgo.StrokeStyle{Width: 0.25, Join: gfxgo.JoinMiter, Cap: gfxgo.CapSquare}, paint)
	sepY := h * 0.56
	var sep gfxgo.PathBuilder
	sep.MoveTo(gfxgo.Pt(1.9, sepY))
	sep.LineTo(gfxgo.Pt(w-1.9, sepY))
	rec.Stroke(sep.Build(), gfxgo.StrokeStyle{Width: 0.25}, paint)
	if font == nil {
		return
	}
	if title := strings.TrimSpace(options.Title); title != "" {
		drawCenteredLine(rec, pxScale, font, title, w/2, (1.9+sepY)/2, w-6, math.Min(6.0, h*0.32), paint)
	}
	line2 := strings.TrimSpace(options.SubTitle)
	if code := strings.TrimSpace(options.Code); code != "" {
		if line2 != "" {
			line2 += "  " + code
		} else {
			line2 = code
		}
	}
	if line2 != "" {
		drawCenteredLine(rec, pxScale, font, line2, w/2, (sepY+h-1.9)/2, w-6, math.Min(3.6, h*0.18), paint)
	}
}

// sealGlyphAdvance 返回单个字符在指定字号下的排版宽度毫米值
// 入参: font 字体度量, upem 字体每EM单位数, ch 字符, size 字号mm
// 返回: float64 排版宽度mm
func sealGlyphAdvance(font FontOutlines, upem float64, ch rune, size float64) float64 {
	gid := font.GlyphIndex(ch)
	if gid == 0 {
		if ch == ' ' {
			return size * 0.35
		}
		return size * 0.65
	}
	adv := float64(font.GlyphAdvance(gid)) / upem * size
	if adv <= 0 {
		return size * 0.65
	}
	return adv
}

// sealVerticalMidOffset 返回字体在指定字号下相对于基线的视觉垂直中线偏移
// 入参: font 字体度量, size 字号mm
// 返回: float64 垂直中线偏移mm, bool 是否具有有效度量
func sealVerticalMidOffset(font FontOutlines, size float64) (float64, bool) {
	upem := float64(max(uint16(1), font.UnitsPerEm()))
	ascent, descent, _ := font.VerticalMetrics()
	if ascent == 0 && descent == 0 {
		return 0, false
	}
	return (float64(descent) - float64(ascent)) / (2 * upem) * size, true
}

// drawArcText 按真实字符宽度与精确弧长沿圆弧或椭圆弧排版绘制字符序列并自动缩字防重叠
// 入参: rec 录制器, pxScale 像素缩放, font 字体度量, chars 字符序列, cx 圆心X, cy 圆心Y, rx 横半轴, ry 纵半轴, centerAngle 中心角, maxSpan 最大张角, size 目标字号mm, gapRatio 字距比例, bottom 是否下弧正向排布, paint 填充画刷
func drawArcText(rec *gfxgo.Recorder, pxScale gfxgo.Matrix, font FontOutlines, chars []rune, cx, cy, rx, ry, centerAngle, maxSpan, size, gapRatio float64, bottom bool, paint gfxgo.Paint) {
	n := len(chars)
	if n == 0 || rx <= 0 || ry <= 0 || maxSpan <= 0 {
		return
	}
	const steps = 256
	angles := make([]float64, steps+1)
	cum := make([]float64, steps+1)
	startA := centerAngle - maxSpan/2
	stepA := maxSpan / float64(steps)
	pxPrev, pyPrev := rx*math.Cos(startA), ry*math.Sin(startA)
	angles[0] = startA
	for k := 1; k <= steps; k++ {
		a := startA + float64(k)*stepA
		px, py := rx*math.Cos(a), ry*math.Sin(a)
		angles[k] = a
		cum[k] = cum[k-1] + math.Hypot(px-pxPrev, py-pyPrev)
		pxPrev, pyPrev = px, py
	}
	midArc := cum[steps/2]
	totalMaxArc := cum[steps]
	upem := float64(max(uint16(1), font.UnitsPerEm()))
	normW := make([]float64, n)
	sumNormW := 0.0
	for i, ch := range chars {
		w := sealGlyphAdvance(font, upem, ch, 1.0)
		normW[i] = w
		sumNormW += w
	}
	effGap := gapRatio
	needArc := (sumNormW + float64(n-1)*effGap) * size
	if needArc > totalMaxArc {
		effGap = math.Min(effGap, 0.08)
		needArc = (sumNormW + float64(n-1)*effGap) * size
		if needArc > totalMaxArc {
			size *= totalMaxArc / needArc
			needArc = totalMaxArc
		}
	} else if n > 1 && !bottom {
		targetArc := totalMaxArc * 0.62
		if needArc < targetArc {
			extraGap := (targetArc - sumNormW*size) / float64(n-1)
			effGap = math.Min(0.35, math.Max(effGap, extraGap/size))
			needArc = (sumNormW + float64(n-1)*effGap) * size
		}
	}
	gap := effGap * size
	lookup := func(relS float64) float64 {
		target := math.Max(0, math.Min(totalMaxArc, midArc+relS))
		lo, hi := 0, steps
		for lo < hi {
			mid := (lo + hi) / 2
			if cum[mid] < target {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo == 0 {
			return angles[0]
		}
		seg := cum[lo] - cum[lo-1]
		if seg <= 0 {
			return angles[lo]
		}
		frac := (target - cum[lo-1]) / seg
		return angles[lo-1] + (angles[lo]-angles[lo-1])*frac
	}
	cursor := -needArc / 2
	for i, ch := range chars {
		w := normW[i] * size
		centerS := cursor + w/2
		cursor += w + gap
		queryS := centerS
		if bottom {
			queryS = -centerS
		}
		angle := lookup(queryS)
		x := cx + rx*math.Cos(angle)
		y := cy + ry*math.Sin(angle)
		dx := -rx * math.Sin(angle)
		dy := ry * math.Cos(angle)
		rot := math.Atan2(dy, dx)
		if bottom {
			rot = math.Atan2(-dy, -dx)
		}
		drawSingleGlyph(rec, pxScale, font, ch, x, y, size, rot, false, paint)
	}
}

// drawCenteredLine 在指定中心位置水平居中绘制单行文字并自动按最大宽度压缩字号
// 入参: rec 录制器, pxScale 像素缩放, font 字体度量, text 文本, cx 中心X, cy 基线中心Y, maxW 最大宽度mm, size 目标字号mm, paint 画刷
func drawCenteredLine(rec *gfxgo.Recorder, pxScale gfxgo.Matrix, font FontOutlines, text string, cx, cy, maxW, size float64, paint gfxgo.Paint) {
	runes := []rune(text)
	if len(runes) == 0 {
		return
	}
	upem := float64(max(uint16(1), font.UnitsPerEm()))
	advances := make([]float64, len(runes))
	total := 0.0
	for i, r := range runes {
		adv := sealGlyphAdvance(font, upem, r, size)
		advances[i] = adv
		total += adv
	}
	scaleX := 1.0
	if total > maxW && maxW > 0 {
		scaleX = maxW / total
		size *= scaleX
		total *= scaleX
	}
	cursor := cx - total/2
	for i, r := range runes {
		w := advances[i] * scaleX
		drawSingleGlyph(rec, pxScale, font, r, cursor+w/2, cy, size, 0, false, paint)
		cursor += w
	}
}

// drawSingleGlyph 将单个字符的矢量轮廓以指定中心与旋转角绘制到录制器
// 入参: rec 录制器, pxScale 像素缩放, font 字体度量, ch 字符, x 中心X(mm), y 中心Y(mm), size 字号mm, rot 旋转弧度, centerY 是否按轮廓几何中心垂直对齐, paint 画刷
func drawSingleGlyph(rec *gfxgo.Recorder, pxScale gfxgo.Matrix, font FontOutlines, ch rune, x, y, size, rot float64, centerY bool, paint gfxgo.Paint) {
	gid := font.GlyphIndex(ch)
	if gid == 0 {
		return
	}
	outline, err := font.GlyphOutline(gid, size)
	if err != nil || len(outline) == 0 {
		return
	}
	path, err := geometryToGfxPath(outline)
	if err != nil || path.Empty() {
		return
	}
	bounds, err := outline.Bounds()
	if err != nil {
		return
	}
	ox := -(bounds.X + bounds.W/2)
	oy := -(bounds.Y + bounds.H/2)
	if !centerY {
		if midY, ok := sealVerticalMidOffset(font, size); ok {
			oy = -midY
		}
	}
	m := pxScale.Mul(gfxgo.Translate(x, y))
	if rot != 0 {
		m = m.Mul(gfxgo.Rotate(rot))
	}
	m = m.Mul(gfxgo.Translate(ox, oy))
	rec.SetMatrix(m)
	rec.Fill(path, gfxgo.FillNonZero, paint)
}

// sealEllipsePath 使用四段贝塞尔曲线构造闭合圆或椭圆矢量路径
// 入参: cx 圆心X, cy 圆心Y, rx 横半轴, ry 纵半轴
// 返回: gfxgo.Path 闭合椭圆路径
func sealEllipsePath(cx, cy, rx, ry float64) gfxgo.Path {
	const k = 0.5522847498
	kx, ky := rx*k, ry*k
	var b gfxgo.PathBuilder
	b.MoveTo(gfxgo.Pt(cx+rx, cy))
	b.CubicTo(gfxgo.Pt(cx+rx, cy+ky), gfxgo.Pt(cx+kx, cy+ry), gfxgo.Pt(cx, cy+ry))
	b.CubicTo(gfxgo.Pt(cx-kx, cy+ry), gfxgo.Pt(cx-rx, cy+ky), gfxgo.Pt(cx-rx, cy))
	b.CubicTo(gfxgo.Pt(cx-rx, cy-ky), gfxgo.Pt(cx-kx, cy-ry), gfxgo.Pt(cx, cy-ry))
	b.CubicTo(gfxgo.Pt(cx+kx, cy-ry), gfxgo.Pt(cx+rx, cy-ky), gfxgo.Pt(cx+rx, cy))
	b.Close()
	return b.Build()
}

// sealStarPath 构造居中正五角星矢量填充路径
// 入参: cx 中心X, cy 中心Y, outerR 外顶点半径, innerR 内顶点半径
// 返回: gfxgo.Path 闭合五角星路径
func sealStarPath(cx, cy, outerR, innerR float64) gfxgo.Path {
	var b gfxgo.PathBuilder
	for i := 0; i < 10; i++ {
		r := outerR
		if i%2 == 1 {
			r = innerR
		}
		angle := -math.Pi/2 + float64(i)*math.Pi/5
		px := cx + r*math.Cos(angle)
		py := cy + r*math.Sin(angle)
		if i == 0 {
			b.MoveTo(gfxgo.Pt(px, py))
		} else {
			b.LineTo(gfxgo.Pt(px, py))
		}
	}
	b.Close()
	return b.Build()
}
