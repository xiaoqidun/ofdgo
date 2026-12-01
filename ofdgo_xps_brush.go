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
	"crypto/sha256"
	"fmt"
	"image/png"
	"math"
	"strconv"
	"strings"

	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// buildBrush 将XPS画刷转换为OFD填充色（纯色、ICC色、轴向渐变、径向渐变或平铺图案），无法无损表达时标记fallback
// 入参: ctx 取消上下文, brush XPS画刷, state 当前图形状态, opacity 累计不透明度, objBox 对象毫米外接框
// 返回: *FillColor OFD填充色, bool 是否需要局部光栅回退, error 解析错误
func (p *xpsImporter) buildBrush(ctx context.Context, brush *xpsgo.Brush, state xpsgo.WalkState, opacity float64, objBox Box) (*FillColor, bool, error) {
	if brush == nil {
		return nil, false, nil
	}
	basePart := brush.Part
	if basePart == "" {
		basePart = state.PagePart
	}
	if basePart == "" {
		basePart = "/"
	}
	totalOpacity := clampUnit(opacity) * clampUnit(brush.Opacity)
	if totalOpacity <= 1e-6 {
		return nil, false, nil
	}
	switch brush.Kind {
	case xpsgo.BrushSolidColor:
		fc, err := p.buildSolidFillColor(ctx, basePart, brush.Color, totalOpacity)
		return fc, false, err
	case xpsgo.BrushLinearGradient:
		return p.buildLinearGradient(ctx, brush, basePart, state, totalOpacity, objBox)
	case xpsgo.BrushRadialGradient:
		return p.buildRadialGradient(ctx, brush, basePart, state, totalOpacity, objBox)
	case xpsgo.BrushImage, xpsgo.BrushVisual:
		if brush.TileMode == xpsgo.TileNone {
			return nil, true, nil
		}
		return p.buildTilePattern(ctx, brush, basePart, state, totalOpacity)
	default:
		return nil, true, nil
	}
}

// buildSolidFillColor 将XPS纯色（sRGB、scRGB、ContextColor+ICC）转换为OFD FillColor
// 入参: ctx 取消上下文, basePart 相对ICC基准部件, value XPS颜色, opacity 额外不透明度
// 返回: *FillColor OFD纯色节点, error 色彩解析错误
func (p *xpsImporter) buildSolidFillColor(ctx context.Context, basePart string, value xpsgo.Color, opacity float64) (*FillColor, error) {
	resolved, err := p.source.ResolveColor(ctx, basePart, value, nil)
	if err != nil {
		return nil, err
	}
	return p.resolvedColorToFill(ctx, basePart, value, resolved, opacity)
}

// resolvedColorToFill 根据解算颜色生成保留ICC配置或标准sRGB的OFD FillColor
// 入参: ctx 取消上下文, basePart 基准部件, raw 原始颜色定义, resolved 已解算颜色, opacity 附加不透明度
// 返回: *FillColor OFD填充色, error 颜色空间注册错误
func (p *xpsImporter) resolvedColorToFill(ctx context.Context, basePart string, raw xpsgo.Color, resolved xpsgo.ResolvedColor, opacity float64) (*FillColor, error) {
	alphaByte := xpsClampByte(clampUnit(resolved.Alpha) * clampUnit(opacity))
	if alphaByte <= 0 {
		return nil, nil
	}
	var alphaPtr *int
	if alphaByte < 255 {
		a := alphaByte
		alphaPtr = &a
	}
	if raw.Space == xpsgo.ColorContext && raw.ProfileURI != "" {
		csModel := strings.ToUpper(strings.TrimSpace(resolved.ProfileSpace))
		if (csModel == "CMYK" || csModel == "RGB" || csModel == "GRAY") && len(raw.Components) > 0 {
			wantN := map[string]int{"GRAY": 1, "RGB": 3, "CMYK": 4}[csModel]
			if len(raw.Components) == wantN {
				if icc, iccErr := p.source.ColorProfileFrom(ctx, basePart, raw.ProfileURI); iccErr == nil && len(icc) > 0 {
					csID, csErr := p.registerICCColorSpace(csModel, icc)
					if csErr == nil && csID != "" {
						vals := make([]string, wantN)
						for i, comp := range raw.Components {
							vals[i] = strconv.Itoa(xpsClampByte(comp))
						}
						return &FillColor{
							Value:      strings.Join(vals, " "),
							ColorSpace: csID,
							Alpha:      alphaPtr,
						}, nil
					}
				}
			}
		}
	}
	return &FillColor{
		Value: fmt.Sprintf("%d %d %d", resolved.SRGB.R, resolved.SRGB.G, resolved.SRGB.B),
		Alpha: alphaPtr,
	}, nil
}

// registerICCColorSpace 按色彩模型与ICC内容哈希去重注册OFD颜色空间
// 入参: model 颜色空间模型GRAY/RGB/CMYK, icc ICC配置字节
// 返回: string 颜色空间资源ID, error 注册错误
func (p *xpsImporter) registerICCColorSpace(model string, icc []byte) (string, error) {
	h := sha256.New()
	_, _ = h.Write([]byte(model))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(icc)
	var key [32]byte
	h.Sum(key[:0])
	if id, ok := p.colorSpaces[key]; ok {
		return id, nil
	}
	id, err := p.editor.AddColorSpace(ColorSpace{Type: model, BitsPerComponent: 8}, icc)
	if err != nil {
		return "", err
	}
	p.colorSpaces[key] = id
	return id, nil
}

// buildLinearGradient 将XPS线性渐变转换为OFD AxialShd轴向渐变
// 入参: ctx 取消上下文, brush 线性渐变画刷, basePart 基准部件, state 图形状态, opacity 累计不透明度, objBox 对象毫米外接框
// 返回: *FillColor 轴向渐变填充, bool 是否需要回退, error 错误
func (p *xpsImporter) buildLinearGradient(ctx context.Context, brush *xpsgo.Brush, basePart string, state xpsgo.WalkState, opacity float64, objBox Box) (*FillColor, bool, error) {
	rg, err := p.source.ResolveGradientStops(ctx, brush, basePart, state, &xpsgo.GradientResolveOptions{ResampleScRGB: true})
	if err != nil {
		return nil, true, nil
	}
	if len(rg.Stops) == 0 {
		return nil, false, nil
	}
	if rg.Degenerate || len(rg.Stops) == 1 {
		last := rg.Stops[len(rg.Stops)-1]
		fc, err := p.resolvedColorToFill(ctx, basePart, xpsgo.Color{}, last.Color, opacity)
		return fc, false, err
	}
	startPage := codecxps.ApplyPoint(rg.ShadingToPage, rg.StartPoint)
	endPage := codecxps.ApplyPoint(rg.ShadingToPage, rg.EndPoint)
	sx := startPage.X*codecxps.MMPerUnit - objBox.X
	sy := startPage.Y*codecxps.MMPerUnit - objBox.Y
	ex := endPage.X*codecxps.MMPerUnit - objBox.X
	ey := endPage.Y*codecxps.MMPerUnit - objBox.Y
	span := math.Hypot(ex-sx, ey-sy)
	if span <= 1e-6 {
		last := rg.Stops[len(rg.Stops)-1]
		fc, err := p.resolvedColorToFill(ctx, basePart, xpsgo.Color{}, last.Color, opacity)
		return fc, false, err
	}
	segments := buildShdSegments(rg.Stops, opacity)
	if len(segments) == 0 {
		return nil, false, nil
	}
	mapType := codecxps.MapSpreadMethod(rg.SpreadMethod)
	mapUnit := 0.0
	if mapType == "Repeat" || mapType == "Reflect" {
		mapUnit = span
	}
	return &FillColor{
		AxialShd: &AxialShd{
			MapType:    mapType,
			MapUnit:    mapUnit,
			Extend:     "3",
			StartPoint: codecxps.FormatNumbers(sx, sy),
			EndPoint:   codecxps.FormatNumbers(ex, ey),
			Segment:    segments,
		},
	}, false, nil
}

// buildRadialGradient 将XPS椭圆径向渐变按奇异值分解为OFD RadialShd离心率与旋转角
// 入参: ctx 取消上下文, brush 径向渐变画刷, basePart 基准部件, state 图形状态, opacity 累计不透明度, objBox 对象毫米外接框
// 返回: *FillColor 径向渐变填充, bool 是否需要回退, error 错误
func (p *xpsImporter) buildRadialGradient(ctx context.Context, brush *xpsgo.Brush, basePart string, state xpsgo.WalkState, opacity float64, objBox Box) (*FillColor, bool, error) {
	rg, err := p.source.ResolveGradientStops(ctx, brush, basePart, state, &xpsgo.GradientResolveOptions{ResampleScRGB: true})
	if err != nil {
		return nil, true, nil
	}
	if len(rg.Stops) == 0 {
		return nil, false, nil
	}
	if rg.Degenerate || rg.Radius <= 1e-6 || len(rg.Stops) == 1 {
		last := rg.Stops[len(rg.Stops)-1]
		fc, err := p.resolvedColorToFill(ctx, basePart, xpsgo.Color{}, last.Color, opacity)
		return fc, false, err
	}
	m := codecxps.Multiply(codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit), rg.ShadingToPage)
	xx := m.A*m.A + m.C*m.C
	yy := m.B*m.B + m.D*m.D
	xy := m.A*m.B + m.C*m.D
	major := (xx + yy + math.Hypot(xx-yy, 2*xy)) / 2
	det := m.A*m.D - m.B*m.C
	if !finite(major) || !finite(det) || major <= 1e-12 || math.Abs(det) <= 1e-12 {
		return nil, true, nil
	}
	scale := math.Sqrt(major)
	eccentricity := math.Sqrt(max(0.0, 1.0-det*det/(major*major)))
	if !finite(eccentricity) || eccentricity >= 1.0-1e-6 {
		return nil, true, nil
	}
	angle := math.Atan2(2*xy, xx-yy) * 90.0 / math.Pi
	if eccentricity <= 1e-6 {
		eccentricity = 0
		angle = 0
	}
	endRadius := rg.Radius * scale
	if !finite(endRadius) || endRadius <= 1e-6 {
		last := rg.Stops[len(rg.Stops)-1]
		fc, err := p.resolvedColorToFill(ctx, basePart, xpsgo.Color{}, last.Color, opacity)
		return fc, false, err
	}
	start := codecxps.ApplyPoint(m, rg.Focus)
	end := codecxps.ApplyPoint(m, rg.Center)
	segments := buildShdSegments(rg.Stops, opacity)
	if len(segments) == 0 {
		return nil, false, nil
	}
	mapType := codecxps.MapSpreadMethod(rg.SpreadMethod)
	mapUnit := 0.0
	if mapType == "Repeat" || mapType == "Reflect" {
		mapUnit = endRadius
	}
	return &FillColor{
		RadialShd: &RadialShd{
			MapType:      mapType,
			MapUnit:      mapUnit,
			Eccentricity: eccentricity,
			Angle:        angle,
			Extend:       "3",
			StartPoint:   codecxps.FormatNumbers(start.X-objBox.X, start.Y-objBox.Y),
			StartRadius:  0,
			EndPoint:     codecxps.FormatNumbers(end.X-objBox.X, end.Y-objBox.Y),
			EndRadius:    endRadius,
			Segment:      segments,
		},
	}, false, nil
}

// buildTilePattern 将XPS平铺ImageBrush或VisualBrush转换为OFD Pattern图案填充
// 入参: ctx 取消上下文, brush 平铺画刷, basePart 基准部件, state 图形状态, opacity 累计不透明度
// 返回: *FillColor 图案填充, bool 是否需要回退, error 错误
func (p *xpsImporter) buildTilePattern(ctx context.Context, brush *xpsgo.Brush, basePart string, state xpsgo.WalkState, opacity float64) (*FillColor, bool, error) {
	patInfo, err := xpsgo.ResolveBrushTilePattern(brush, state.Matrix)
	if err != nil || patInfo == nil || patInfo.TileWidth <= 1e-6 || patInfo.TileHeight <= 1e-6 {
		return nil, true, nil
	}
	tileImg, _, err := p.source.RenderBrushTileWithState(ctx, brush, basePart, state, &xpsgo.RenderOptions{DPI: p.rasterDPI})
	if err != nil || tileImg == nil || tileImg.Bounds().Empty() {
		return nil, true, nil
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, tileImg); err != nil {
		return nil, false, err
	}
	encoded := pngBuf.Bytes()
	digest := sha256.Sum256(encoded)
	resID, ok := p.imageByHash[digest]
	if !ok {
		resID, err = p.editor.addDecodedImageContext(ctx, encoded, tileImg)
		if err != nil {
			return nil, false, err
		}
		p.imageByHash[digest] = resID
	}
	tileW := patInfo.TileWidth * codecxps.MMPerUnit
	tileH := patInfo.TileHeight * codecxps.MMPerUnit
	patToPageMM := codecxps.Multiply(codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit), patInfo.PatternToPage)
	ctm := codecxps.Multiply(patToPageMM, codecxps.Scale(codecxps.UnitPerMM, codecxps.UnitPerMM))
	cellImg := ImageObject{
		Boundary:   codecxps.FormatNumbers(0, 0, tileW, tileH),
		CTM:        codecxps.FormatNumbers(tileW, 0, 0, tileH, 0, 0),
		ResourceID: resID,
	}
	alphaByte := xpsClampByte(opacity)
	if alphaByte < 255 {
		a := alphaByte
		cellImg.Alpha = &a
	}
	pattern := &Pattern{
		Width:         tileW,
		Height:        tileH,
		XStep:         tileW,
		YStep:         tileH,
		ReflectMethod: codecxps.MapReflectMethod(brush.TileMode),
		RelativeTo:    "Page",
		CTM:           codecxps.FormatMatrix(ctm),
		CellContent: PatternContent{
			Objects: []GraphicObject{{Type: "ImageObject", ImageObject: cellImg}},
		},
	}
	return &FillColor{Pattern: pattern}, false, nil
}

// buildShdSegments 将规范化解算的渐变停靠点序列化为OFD ShdSegment列表
// 入参: stops 渐变停靠点, opacity 综合不透明度
// 返回: []ShdSegment OFD渐变分段
func buildShdSegments(stops []xpsgo.ResolvedGradientStop, opacity float64) []ShdSegment {
	segments := make([]ShdSegment, 0, len(stops))
	for _, stop := range stops {
		pos := clampUnit(stop.Offset)
		alphaByte := xpsClampByte(clampUnit(stop.Color.Alpha) * clampUnit(opacity))
		var alphaPtr *int
		if alphaByte < 255 {
			a := alphaByte
			alphaPtr = &a
		}
		segments = append(segments, ShdSegment{
			Position: pos,
			Color: ShdColor{
				Value: fmt.Sprintf("%d %d %d", stop.Color.SRGB.R, stop.Color.SRGB.G, stop.Color.SRGB.B),
				Alpha: alphaPtr,
			},
		})
	}
	return segments
}

// clampUnit 将浮点值夹紧到[0,1]区间
// 入参: v 浮点值
// 返回: float64 夹紧后数值
func clampUnit(v float64) float64 {
	if math.IsNaN(v) || v <= 0 {
		return 0
	}
	if v >= 1 {
		return 1
	}
	return v
}
