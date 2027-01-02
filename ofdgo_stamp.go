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
	"fmt"
	"image"
	"image/color"
	"math"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/xiaoqidun/gfxgo"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
)

// defaultWhiteBgTable与defaultWhiteBgChan为默认阈值225预建精确去白底查找表
var (
	defaultWhiteBgOnce  sync.Once
	defaultWhiteBgTable [256]whiteBgEntry
	defaultWhiteBgChan  [65][256]uint8
)

// VisualSealOptions 描述纯Go高清透明可视印章生成参数
type VisualSealOptions struct {
	Style    string
	Title    string
	SubTitle string
	Code     string
	Color    string
	WidthMM  float64
	HeightMM float64
	DPI      float64
	Inverted bool
	FontData []byte
}

// whiteBgEntry 保存单个最小通道亮度值对应的去白底查找表项
type whiteBgEntry struct {
	factor   float64
	inv      float64
	bg       float64
	alpha255 uint8
	kind     uint8
}

// ensureDefaultWhiteBgTables 按需预计算默认阈值225的去白底平滑过渡与通道反混合表
func ensureDefaultWhiteBgTables() {
	defaultWhiteBgOnce.Do(func() {
		buildWhiteBgTable(225, &defaultWhiteBgTable)
		for minC := 161; minC <= 224; minC++ {
			e := defaultWhiteBgTable[minC]
			idx := minC - 161
			for ch := 0; ch < 256; ch++ {
				v := math.Max(0, math.Min(255, (float64(ch)-e.bg)*e.inv))
				defaultWhiteBgChan[idx][ch] = uint8(math.Round(v))
			}
		}
	})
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
	if dpi == 0 {
		dpi = 300
	}
	if !finite(dpi) || dpi < 72 || dpi > 600 {
		return nil, fmt.Errorf("seal dpi %.1f out of range", dpi)
	}
	wMM, hMM := options.WidthMM, options.HeightMM
	if !finite(wMM) || !finite(hMM) || wMM < 0 || hMM < 0 {
		return nil, fmt.Errorf("seal size %.1fx%.1fmm out of range", wMM, hMM)
	}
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
	rgba, err := parseVisualSealColor(options.Color)
	if err != nil {
		return nil, err
	}
	sealColor := gfxgo.FromPremulRGBA(color.RGBA{R: rgba.R, G: rgba.G, B: rgba.B, A: 255})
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
	if err := validateVisualSealText(style, options, font); err != nil {
		return nil, err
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
		drawSquareSeal(rec, pxScale, wMM, hMM, sealColor, font, options)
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
	if err := gfxgo.EncodePNGContext(context.Background(), &buf, img, gfxgo.PNGEncodeOptions{CompressionLevel: 5, TextChunks: ofdPNGTextChunks}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// buildWhiteBgTable 按指定白色阈值构造256项精确去白底参数查找表
// 入参: threshold 白色亮度阈值, table 目标256项参数表
func buildWhiteBgTable(threshold uint8, table *[256]whiteBgEntry) {
	whiteDist := 255.0 - float64(threshold)
	solidDist := math.Min(255.0, whiteDist+65.0)
	span := math.Max(1.0, solidDist-whiteDist)
	for minC := 0; minC < 256; minC++ {
		dist := 255.0 - float64(minC)
		if dist <= whiteDist {
			table[minC] = whiteBgEntry{kind: 0}
			continue
		}
		if dist >= solidDist {
			table[minC] = whiteBgEntry{factor: 1.0, alpha255: 255, kind: 1}
			continue
		}
		t := (dist - whiteDist) / span
		factor := t * t * (3.0 - 2.0*t)
		if factor <= 0 {
			table[minC] = whiteBgEntry{kind: 0}
			continue
		}
		alpha := math.Round(255.0 * factor)
		if alpha <= 0 {
			table[minC] = whiteBgEntry{kind: 0}
			continue
		}
		table[minC] = whiteBgEntry{
			factor:   factor,
			inv:      1.0 / factor,
			bg:       255.0 * (1.0 - factor),
			alpha255: uint8(min(255, int(alpha))),
			kind:     2,
		}
	}
}

// RemoveWhiteBackground 将签名照片或浅色底图的白色背景平滑转为透明Alpha并反混合去白边，输出透明PNG
// 入参: data 原图字节（PNG/JPEG/GIF/WebP/BMP/TIFF）, threshold 白色亮度阈值（0时默认225）
// 返回: []byte 透明底PNG字节, error 解码或编码错误
func RemoveWhiteBackground(data []byte, threshold uint8) ([]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("empty image data")
	}
	src, _, err := baseimage.DecodeContext(context.Background(), data)
	if err != nil {
		return nil, err
	}
	pixels, err := baseimage.PixelDataContext(context.Background(), src)
	if err != nil {
		return nil, err
	}
	bounds := pixels.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("empty image dimensions")
	}
	useDefault := threshold == 0 || threshold == 225
	var customTable [256]whiteBgEntry
	var table *[256]whiteBgEntry
	if useDefault {
		ensureDefaultWhiteBgTables()
		table = &defaultWhiteBgTable
	} else {
		buildWhiteBgTable(threshold, &customTable)
		table = &customTable
	}
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	writePixel := func(dstRow []byte, off int, r, g, b, a uint8) {
		if a == 0 {
			return
		}
		minC := min(r, min(g, b))
		e := table[minC]
		if e.kind == 0 {
			return
		}
		if e.kind == 1 {
			dstRow[off], dstRow[off+1], dstRow[off+2], dstRow[off+3] = r, g, b, a
			return
		}
		var outA uint8
		if a == 255 {
			outA = e.alpha255
		} else {
			alpha := math.Round(float64(a) * e.factor)
			if alpha <= 0 {
				return
			}
			outA = uint8(min(255, int(alpha)))
		}
		if useDefault {
			ch := &defaultWhiteBgChan[int(minC)-161]
			dstRow[off], dstRow[off+1], dstRow[off+2], dstRow[off+3] = ch[r], ch[g], ch[b], outA
			return
		}
		dstRow[off] = uint8(math.Round(math.Max(0, math.Min(255, (float64(r)-e.bg)*e.inv))))
		dstRow[off+1] = uint8(math.Round(math.Max(0, math.Min(255, (float64(g)-e.bg)*e.inv))))
		dstRow[off+2] = uint8(math.Round(math.Max(0, math.Min(255, (float64(b)-e.bg)*e.inv))))
		dstRow[off+3] = outA
	}
	switch typed := pixels.(type) {
	case *image.NRGBA:
		rowBytes := w * 4
		for y := 0; y < h; y++ {
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+rowBytes]
			srcOff := typed.PixOffset(bounds.Min.X, bounds.Min.Y+y)
			srcRow := typed.Pix[srcOff : srcOff+rowBytes]
			for i := 0; i < rowBytes; i += 4 {
				writePixel(dstRow, i, srcRow[i], srcRow[i+1], srcRow[i+2], srcRow[i+3])
			}
		}
	case *image.RGBA:
		rowBytes := w * 4
		for y := 0; y < h; y++ {
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+rowBytes]
			srcOff := typed.PixOffset(bounds.Min.X, bounds.Min.Y+y)
			srcRow := typed.Pix[srcOff : srcOff+rowBytes]
			for i := 0; i < rowBytes; i += 4 {
				a := srcRow[i+3]
				if a == 0 {
					continue
				}
				r, g, b := srcRow[i], srcRow[i+1], srcRow[i+2]
				if a != 255 {
					da := uint32(a)
					r = uint8(((min(uint32(r), da) * 0xffff) / da) >> 8)
					g = uint8(((min(uint32(g), da) * 0xffff) / da) >> 8)
					b = uint8(((min(uint32(b), da) * 0xffff) / da) >> 8)
				}
				writePixel(dstRow, i, r, g, b, a)
			}
		}
	case *image.YCbCr:
		sub := typed.SubsampleRatio
		fast1x := sub == image.YCbCrSubsampleRatio444 || sub == image.YCbCrSubsampleRatio440
		fast2x := (sub == image.YCbCrSubsampleRatio422 || sub == image.YCbCrSubsampleRatio420) && (bounds.Min.X&1) == 0
		for y := 0; y < h; y++ {
			sy := bounds.Min.Y + y
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w*4]
			yOff := typed.YOffset(bounds.Min.X, sy)
			yRow := typed.Y[yOff : yOff+w]
			if fast1x {
				cOff := typed.COffset(bounds.Min.X, sy)
				cbRow := typed.Cb[cOff : cOff+w]
				crRow := typed.Cr[cOff : cOff+w]
				for x := 0; x < w; x++ {
					r, g, b := color.YCbCrToRGB(yRow[x], cbRow[x], crRow[x])
					writePixel(dstRow, x*4, r, g, b, 255)
				}
			} else if fast2x {
				cOff := typed.COffset(bounds.Min.X, sy)
				cw := (w + 1) >> 1
				cbRow := typed.Cb[cOff : cOff+cw]
				crRow := typed.Cr[cOff : cOff+cw]
				for x := 0; x < w; x++ {
					cx := x >> 1
					r, g, b := color.YCbCrToRGB(yRow[x], cbRow[cx], crRow[cx])
					writePixel(dstRow, x*4, r, g, b, 255)
				}
			} else {
				for x := 0; x < w; x++ {
					ci := typed.COffset(bounds.Min.X+x, sy)
					r, g, b := color.YCbCrToRGB(yRow[x], typed.Cb[ci], typed.Cr[ci])
					writePixel(dstRow, x*4, r, g, b, 255)
				}
			}
		}
	case *image.Gray:
		var grayLUT [256][4]byte
		for v := 0; v < 256; v++ {
			writePixel(grayLUT[v][:], 0, uint8(v), uint8(v), uint8(v), 255)
		}
		for y := 0; y < h; y++ {
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w*4]
			srcOff := typed.PixOffset(bounds.Min.X, bounds.Min.Y+y)
			srcRow := typed.Pix[srcOff : srcOff+w]
			for x := 0; x < w; x++ {
				px := grayLUT[srcRow[x]]
				if px[3] != 0 {
					off := x * 4
					dstRow[off], dstRow[off+1], dstRow[off+2], dstRow[off+3] = px[0], px[1], px[2], px[3]
				}
			}
		}
	default:
		for y := 0; y < h; y++ {
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w*4]
			sy := bounds.Min.Y + y
			for x := 0; x < w; x++ {
				c := color.NRGBAModel.Convert(pixels.At(bounds.Min.X+x, sy)).(color.NRGBA)
				writePixel(dstRow, x*4, c.R, c.G, c.B, c.A)
			}
		}
	}
	var buf bytes.Buffer
	if err := gfxgo.EncodePNGContext(context.Background(), &buf, dst, gfxgo.PNGEncodeOptions{CompressionLevel: 5, TextChunks: ofdPNGTextChunks}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// parseVisualSealColor 解析印章颜色字符串（支持空值默认红、#RGB/#RRGGBB或空格分隔RGB）
// 入参: raw 颜色字符串
// 返回: color.NRGBA 解析结果, error 非法颜色错误
func parseVisualSealColor(raw string) (color.NRGBA, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return color.NRGBA{R: 214, G: 29, B: 36, A: 255}, nil
	}
	if strings.HasPrefix(trimmed, "#") {
		hex := trimmed[1:]
		if len(hex) == 3 {
			hex = string([]byte{hex[0], hex[0], hex[1], hex[1], hex[2], hex[2]})
		}
		if len(hex) != 6 {
			return color.NRGBA{}, fmt.Errorf("invalid visual seal color %q", raw)
		}
		v, err := strconv.ParseUint(hex, 16, 32)
		if err != nil {
			return color.NRGBA{}, fmt.Errorf("invalid visual seal color %q", raw)
		}
		return color.NRGBA{R: uint8(v >> 16), G: uint8((v >> 8) & 0xFF), B: uint8(v & 0xFF), A: 255}, nil
	}
	fields := strings.Fields(trimmed)
	if len(fields) != 3 {
		return color.NRGBA{}, fmt.Errorf("invalid visual seal color %q", raw)
	}
	var ch [3]uint8
	for i, f := range fields {
		v, err := strconv.ParseFloat(f, 64)
		if err != nil || !finite(v) || v < 0 || v > 255 {
			return color.NRGBA{}, fmt.Errorf("invalid visual seal color %q", raw)
		}
		ch[i] = uint8(math.Round(v))
	}
	return color.NRGBA{R: ch[0], G: ch[1], B: ch[2], A: 255}, nil
}

// validateVisualSealText 校验印章文本编码、字体可用性与字形完整性，纯边框无文字场景直接放行
// 入参: style 规整后的印章样式, options 印章选项, font 可选字体轮廓接口
// 返回: error 编码、缺失字体或缺字错误
func validateVisualSealText(style string, options VisualSealOptions, font FontOutlines) error {
	var parts []string
	switch style {
	case "square":
		title := strings.TrimSpace(options.Title)
		if title != "" {
			parts = append(parts, string(formatSquareSealChars(title)))
		}
	default:
		for _, text := range []string{options.Title, options.SubTitle, options.Code} {
			if trimmed := strings.TrimSpace(text); trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
	}
	if len(parts) == 0 {
		return nil
	}
	for _, part := range parts {
		if !utf8.ValidString(part) || strings.ContainsAny(part, "\r\n\t") {
			return fmt.Errorf("visual seal text contains unsupported control characters")
		}
	}
	if font == nil {
		return fmt.Errorf("visual seal text requires a font")
	}
	var missing []rune
	seen := make(map[rune]bool)
	for _, part := range parts {
		for _, r := range part {
			if unicode.IsSpace(r) {
				continue
			}
			if font.GlyphIndex(r) == 0 && !seen[r] {
				seen[r] = true
				missing = append(missing, r)
			}
		}
	}
	if len(missing) > 0 {
		return &MissingGlyphError{Characters: string(missing)}
	}
	return nil
}

// formatSquareSealChars 对纯汉字二字或非印结尾三字私章自动补齐四字印文，不篡改非汉字或以印结尾三字原名
// 入参: title 去除首尾空白后的印文
// 返回: []rune 最终排布字符序列
func formatSquareSealChars(title string) []rune {
	chars := []rune(title)
	if len(chars) == 0 || !allHanRunes(chars) {
		return chars
	}
	if len(chars) == 2 {
		return append(chars, '之', '印')
	}
	if len(chars) == 3 && chars[2] != '印' {
		return append(chars, '印')
	}
	return chars
}

// allHanRunes 判断字符序列是否全部为汉字
// 入参: chars 字符序列
// 返回: bool 是否全为汉字
func allHanRunes(chars []rune) bool {
	for _, r := range chars {
		if !unicode.Is(unicode.Han, r) {
			return false
		}
	}
	return len(chars) > 0
}

// drawRoundSeal 绘制标准圆形公章（双环、居中五角星、上弧标题、居中副标与下弧防伪码）
// 入参: rec 矢量录制器, pxScale 像素缩放矩阵, w 宽度mm, h 高度mm, col 印章色, font 可选字体, options 印章选项
func drawRoundSeal(rec *gfxgo.Recorder, pxScale gfxgo.Matrix, w, h float64, col gfxgo.Color, font FontOutlines, options VisualSealOptions) {
	cx, cy := w/2, h/2
	half := math.Min(w, h) / 2
	strokeW := math.Min(half*0.18, math.Max(0.45, half*0.06))
	if half >= 12 {
		strokeW = math.Max(0.9, half*0.06)
	}
	outerPad := math.Min(0.35, half*0.04)
	ringGap := math.Min(0.75, half*0.09)
	r := half - strokeW/2 - outerPad
	innerR := math.Max(half*0.55, r-strokeW/2-ringGap)
	innerStroke := math.Min(0.28, half*0.03)
	paint := gfxgo.Solid(col)
	rec.SetMatrix(pxScale)
	rec.Stroke(sealEllipsePath(cx, cy, r, r), gfxgo.StrokeStyle{Width: strokeW, Join: gfxgo.JoinRound, Cap: gfxgo.CapRound}, paint)
	rec.Stroke(sealEllipsePath(cx, cy, innerR, innerR), gfxgo.StrokeStyle{Width: innerStroke, Join: gfxgo.JoinRound, Cap: gfxgo.CapRound}, paint)
	starOuter := innerR * 0.31
	rec.Fill(sealStarPath(cx, cy, starOuter, starOuter*0.382), gfxgo.FillNonZero, paint)
	if font == nil {
		return
	}
	title := []rune(strings.TrimSpace(options.Title))
	if len(title) > 0 {
		fontSize := math.Min(4.6, math.Max(1.0, innerR*0.24))
		arcPad := math.Min(1.1, innerR*0.12)
		arcR := math.Max(innerR*0.42, innerR-fontSize*0.58-arcPad)
		drawArcText(rec, pxScale, font, title, cx, cy, arcR, arcR, -math.Pi/2, math.Pi*1.28, fontSize, 0.18, false, paint)
	}
	if sub := strings.TrimSpace(options.SubTitle); sub != "" {
		subSize := math.Min(3.6, math.Max(0.9, innerR*0.185))
		drawCenteredLine(rec, pxScale, font, sub, cx, cy+innerR*0.48, innerR*1.05, subSize, paint)
	}
	if code := []rune(strings.TrimSpace(options.Code)); len(code) > 0 {
		codeSize := math.Min(2.2, math.Max(0.8, innerR*0.115))
		codePad := math.Min(0.9, innerR*0.10)
		codeR := math.Max(innerR*0.42, innerR-codeSize*0.58-codePad)
		drawArcText(rec, pxScale, font, code, cx, cy, codeR, codeR, math.Pi/2, math.Pi*0.78, codeSize, 0.12, true, paint)
	}
}

// drawOvalSeal 绘制标准椭圆财务/发票专用章
// 入参: rec 矢量录制器, pxScale 像素缩放矩阵, w 宽度mm, h 高度mm, col 印章色, font 可选字体, options 印章选项
func drawOvalSeal(rec *gfxgo.Recorder, pxScale gfxgo.Matrix, w, h float64, col gfxgo.Color, font FontOutlines, options VisualSealOptions) {
	cx, cy := w/2, h/2
	minHalf := math.Min(w, h) / 2
	strokeW := math.Min(1.0, math.Max(0.4, minHalf*0.12))
	outerPad := math.Min(0.35, minHalf*0.04)
	ringGap := math.Min(1.15, minHalf*0.16)
	rx, ry := w/2-strokeW/2-outerPad, h/2-strokeW/2-outerPad
	irx, iry := math.Max(w*0.28, rx-ringGap), math.Max(h*0.28, ry-ringGap)
	innerStroke := math.Min(0.25, minHalf*0.03)
	paint := gfxgo.Solid(col)
	rec.SetMatrix(pxScale)
	rec.Stroke(sealEllipsePath(cx, cy, rx, ry), gfxgo.StrokeStyle{Width: strokeW, Join: gfxgo.JoinRound, Cap: gfxgo.CapRound}, paint)
	rec.Stroke(sealEllipsePath(cx, cy, irx, iry), gfxgo.StrokeStyle{Width: innerStroke, Join: gfxgo.JoinRound, Cap: gfxgo.CapRound}, paint)
	if font == nil {
		return
	}
	title := []rune(strings.TrimSpace(options.Title))
	if len(title) > 0 {
		fontSize := math.Min(3.6, math.Max(0.9, iry*0.25))
		pad := math.Min(0.9, iry*0.12)
		arx, ary := math.Max(irx*0.42, irx-fontSize*0.58-pad), math.Max(iry*0.42, iry-fontSize*0.58-pad)
		drawArcText(rec, pxScale, font, title, cx, cy, arx, ary, -math.Pi/2, math.Pi*1.15, fontSize, 0.16, false, paint)
	}
	if code := strings.TrimSpace(options.Code); code != "" {
		drawCenteredLine(rec, pxScale, font, code, cx, cy+math.Min(0.4, iry*0.06), irx*1.45, math.Min(2.8, math.Max(0.8, iry*0.19)), paint)
	}
	if sub := strings.TrimSpace(options.SubTitle); sub != "" {
		drawCenteredLine(rec, pxScale, font, sub, cx, cy+iry*0.48, irx*1.25, math.Min(3.2, math.Max(0.8, iry*0.23)), paint)
	}
}

// drawSquareSeal 绘制方形私章或法人章（支持朱文阳刻与透明镂空白文阴刻）
// 入参: rec 矢量录制器, pxScale 像素缩放矩阵, w 宽度mm, h 高度mm, col 印章色, font 可选字体, options 印章选项
func drawSquareSeal(rec *gfxgo.Recorder, pxScale gfxgo.Matrix, w, h float64, col gfxgo.Color, font FontOutlines, options VisualSealOptions) {
	side := math.Min(w, h)
	pad := math.Min(0.8, side*0.06)
	var outer gfxgo.PathBuilder
	outer.AddRect(gfxgo.RectXYWH(pad, pad, w-pad*2, h-pad*2))
	paint := gfxgo.Solid(col)
	textPaint := paint
	rec.SetMatrix(pxScale)
	if options.Inverted {
		rec.Fill(outer.Build(), gfxgo.FillNonZero, paint)
		textPaint = gfxgo.Solid(gfxgo.Black)
	} else {
		strokeW := math.Min(side*0.12, math.Max(0.45, side*0.055))
		if side >= 16 {
			strokeW = math.Max(0.85, side*0.055)
		}
		rec.Stroke(outer.Build(), gfxgo.StrokeStyle{Width: strokeW, Join: gfxgo.JoinMiter, Cap: gfxgo.CapSquare}, paint)
	}
	if font == nil {
		return
	}
	chars := formatSquareSealChars(strings.TrimSpace(options.Title))
	if len(chars) == 0 {
		return
	}
	if options.Inverted {
		rec.PushLayer(gfxgo.LayerSpec{Blend: gfxgo.BlendDstOut})
		defer rec.PopLayer()
	}
	inner := math.Max(side*0.55, side-pad*2-math.Min(3.2, side*0.16))
	if len(chars) == 4 && allHanRunes(chars) {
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
	minSide := math.Min(w, h)
	outerPad := math.Min(0.8, minSide*0.07)
	innerPad := math.Min(1.9, minSide*0.16)
	outerW := math.Min(0.85, minSide*0.08)
	innerW := math.Min(0.25, minSide*0.025)
	paint := gfxgo.Solid(col)
	rec.SetMatrix(pxScale)
	var b1, b2 gfxgo.PathBuilder
	b1.AddRect(gfxgo.RectXYWH(outerPad, outerPad, w-outerPad*2, h-outerPad*2))
	b2.AddRect(gfxgo.RectXYWH(innerPad, innerPad, w-innerPad*2, h-innerPad*2))
	rec.Stroke(b1.Build(), gfxgo.StrokeStyle{Width: outerW, Join: gfxgo.JoinMiter, Cap: gfxgo.CapSquare}, paint)
	rec.Stroke(b2.Build(), gfxgo.StrokeStyle{Width: innerW, Join: gfxgo.JoinMiter, Cap: gfxgo.CapSquare}, paint)
	sepY := h * 0.56
	var sep gfxgo.PathBuilder
	sep.MoveTo(gfxgo.Pt(innerPad, sepY))
	sep.LineTo(gfxgo.Pt(w-innerPad, sepY))
	rec.Stroke(sep.Build(), gfxgo.StrokeStyle{Width: innerW}, paint)
	if font == nil {
		return
	}
	textMaxW := math.Max(w*0.5, w-innerPad*2-math.Min(2.2, minSide*0.15))
	if title := strings.TrimSpace(options.Title); title != "" {
		drawCenteredLine(rec, pxScale, font, title, w/2, (innerPad+sepY)/2, textMaxW, math.Min(6.0, math.Max(1.0, h*0.32)), paint)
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
		drawCenteredLine(rec, pxScale, font, line2, w/2, (sepY+h-innerPad)/2, textMaxW, math.Min(3.6, math.Max(0.9, h*0.18)), paint)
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
