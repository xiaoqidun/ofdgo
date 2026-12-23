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
	"math"
	"strconv"
	"strings"

	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// xpsFormatRGB 使用栈上缓冲将RGB三字节格式化为OFD颜色值，常见纯黑与纯白返回零分配常量
// 入参: r 红通道, g 绿通道, b 蓝通道
// 返回: string OFD颜色值字符串
func xpsFormatRGB(r, g, b uint8) string {
	if r == 0 && g == 0 && b == 0 {
		return "0 0 0"
	}
	if r == 255 && g == 255 && b == 255 {
		return "255 255 255"
	}
	var buf [16]byte
	out := strconv.AppendUint(buf[:0], uint64(r), 10)
	out = append(out, ' ')
	out = strconv.AppendUint(out, uint64(g), 10)
	out = append(out, ' ')
	out = strconv.AppendUint(out, uint64(b), 10)
	return string(out)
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
				Value: xpsFormatRGB(stop.Color.SRGB.R, stop.Color.SRGB.G, stop.Color.SRGB.B),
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

// buildBrush 将XPS画刷转换为OFD填充色（纯色、ICC色、轴向渐变、径向渐变或平铺图案），无法无损表达时标记fallback
// 入参: ctx 取消Context, brush XPS画刷, state 当前图形状态, opacity 累计不透明度, objBox 对象毫米外接框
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

// buildSolidFillColor 将XPS纯色（sRGB、scRGB、ContextColor+ICC）转换为OFD FillColor，sRGB本地直算免加锁并复用ColorResolver
// 入参: ctx 取消Context, basePart 相对ICC基准部件, value XPS颜色, opacity 额外不透明度
// 返回: *FillColor OFD纯色节点, error 色彩解析错误
func (p *xpsImporter) buildSolidFillColor(ctx context.Context, basePart string, value xpsgo.Color, opacity float64) (*FillColor, error) {
	if value.Space == xpsgo.ColorSRGB && len(value.Components) == 3 && finite(value.Alpha) && value.Alpha >= 0 && value.Alpha <= 1 && finite(value.Components[0]) && finite(value.Components[1]) && finite(value.Components[2]) && value.Components[0] >= 0 && value.Components[0] <= 1 && value.Components[1] >= 0 && value.Components[1] <= 1 && value.Components[2] >= 0 && value.Components[2] <= 1 {
		alphaByte := xpsClampByte(value.Alpha * clampUnit(opacity))
		if alphaByte <= 0 {
			return nil, nil
		}
		var alphaPtr *int
		if alphaByte < 255 {
			a := alphaByte
			alphaPtr = &a
		}
		return &FillColor{
			Value: xpsFormatRGB(uint8(xpsClampByte(value.Components[0])), uint8(xpsClampByte(value.Components[1])), uint8(xpsClampByte(value.Components[2]))),
			Alpha: alphaPtr,
		}, nil
	}
	resolver := p.colorResolver
	if resolver == nil && p.source != nil {
		resolver = p.source.NewColorResolver()
		p.colorResolver = resolver
	}
	var resolved xpsgo.ResolvedColor
	var err error
	if resolver != nil {
		resolved, err = resolver.ResolveColor(ctx, basePart, value, nil)
	} else {
		resolved, err = p.source.ResolveColor(ctx, basePart, value, nil)
	}
	if err != nil {
		return nil, err
	}
	return p.resolvedColorToFill(ctx, basePart, value, resolved, opacity)
}

// resolvedColorToFill 根据解算颜色生成保留ICC配置或标准sRGB的OFD FillColor，按配置URI缓存颜色空间ID免重读ICC
// 入参: ctx 取消Context, basePart 基准部件, raw 原始颜色定义, resolved 已解算颜色, opacity 附加不透明度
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
		var wantN int
		switch csModel {
		case "GRAY":
			wantN = 1
		case "RGB":
			wantN = 3
		case "CMYK":
			wantN = 4
		}
		if wantN > 0 && len(raw.Components) == wantN {
			profKey := xpsProfileCacheKey{basePart: basePart, profileURI: raw.ProfileURI, model: csModel}
			csID, cached := p.iccProfileCS[profKey]
			if !cached {
				if icc, iccErr := p.source.ColorProfileFrom(ctx, basePart, raw.ProfileURI); iccErr == nil && len(icc) > 0 {
					if regID, csErr := p.registerICCColorSpace(csModel, icc); csErr == nil && regID != "" {
						csID = regID
					}
				}
				if p.iccProfileCS == nil {
					p.iccProfileCS = make(map[xpsProfileCacheKey]string, 4)
				}
				p.iccProfileCS[profKey] = csID
			}
			if csID != "" {
				var buf [24]byte
				out := buf[:0]
				for i, comp := range raw.Components {
					if i > 0 {
						out = append(out, ' ')
					}
					out = strconv.AppendInt(out, int64(xpsClampByte(comp)), 10)
				}
				return &FillColor{
					Value:      string(out),
					ColorSpace: csID,
					Alpha:      alphaPtr,
				}, nil
			}
		}
	}
	return &FillColor{
		Value: xpsFormatRGB(resolved.SRGB.R, resolved.SRGB.G, resolved.SRGB.B),
		Alpha: alphaPtr,
	}, nil
}

// registerICCColorSpace 按色彩模型与ICC内容哈希去重注册OFD颜色空间，并发模式下写入页级暂存区
// 入参: model 颜色空间模型GRAY/RGB/CMYK, icc ICC配置字节
// 返回: string 颜色空间资源ID或占位标识, error 注册错误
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
	if p.stage != nil {
		placeholder := p.stage.addColorSpace(key, model, icc)
		p.colorSpaces[key] = placeholder
		return placeholder, nil
	}
	id, err := p.editor.AddColorSpace(ColorSpace{Type: model, BitsPerComponent: 8}, icc)
	if err != nil {
		return "", err
	}
	p.colorSpaces[key] = id
	return id, nil
}

// buildLinearGradient 将XPS线性渐变转换为OFD AxialShd轴向渐变
// 入参: ctx 取消Context, brush 线性渐变画刷, basePart 基准部件, state 图形状态, opacity 累计不透明度, objBox 对象毫米外接框
// 返回: *FillColor 轴向渐变填充, bool 是否需要回退, error 错误
func (p *xpsImporter) buildLinearGradient(ctx context.Context, brush *xpsgo.Brush, basePart string, state xpsgo.WalkState, opacity float64, objBox Box) (*FillColor, bool, error) {
	rg, err := p.source.ResolveGradientStops(ctx, brush, basePart, state, &xpsgo.GradientResolveOptions{ResampleScRGB: true})
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, true, nil
	}
	if rg.Constant {
		fc, err := p.resolvedColorToFill(ctx, basePart, xpsgo.Color{}, rg.ConstantColor, opacity)
		return fc, false, err
	}
	if len(rg.Stops) == 0 {
		return nil, false, nil
	}
	if rg.Degenerate || len(rg.Stops) == 1 {
		last := rg.Stops[len(rg.Stops)-1]
		fc, err := p.resolvedColorToFill(ctx, basePart, xpsgo.Color{}, last.Color, opacity)
		return fc, false, err
	}
	totalMat := state.Matrix
	if totalMat == (xpsgo.Matrix{}) {
		totalMat = codecxps.Identity()
	}
	if brush.Transform != nil {
		totalMat = codecxps.Multiply(totalMat, *brush.Transform)
	}
	m := codecxps.Multiply(codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit), totalMat)
	dx := brush.EndPoint.X - brush.StartPoint.X
	dy := brush.EndPoint.Y - brush.StartPoint.Y
	dLenSq := dx*dx + dy*dy
	if !finite(dLenSq) || dLenSq <= 1e-12 {
		last := rg.Stops[len(rg.Stops)-1]
		fc, err := p.resolvedColorToFill(ctx, basePart, xpsgo.Color{}, last.Color, opacity)
		return fc, false, err
	}
	inv, ok := codecxps.Invert(m)
	if !ok {
		return nil, true, nil
	}
	ux, uy := dx/dLenSq, dy/dLenSq
	gx := inv.A*ux + inv.B*uy
	gy := inv.C*ux + inv.D*uy
	gLenSq := gx*gx + gy*gy
	if !finite(gLenSq) || gLenSq <= 1e-18 {
		return nil, true, nil
	}
	startMM := codecxps.ApplyPoint(m, brush.StartPoint)
	vx, vy := gx/gLenSq, gy/gLenSq
	sx := startMM.X - objBox.X
	sy := startMM.Y - objBox.Y
	ex := sx + vx
	ey := sy + vy
	span := math.Hypot(vx, vy)
	if !finite(span) || span <= 1e-6 {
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
// 入参: ctx 取消Context, brush 径向渐变画刷, basePart 基准部件, state 图形状态, opacity 累计不透明度, objBox 对象毫米外接框
// 返回: *FillColor 径向渐变填充, bool 是否需要回退, error 错误
func (p *xpsImporter) buildRadialGradient(ctx context.Context, brush *xpsgo.Brush, basePart string, state xpsgo.WalkState, opacity float64, objBox Box) (*FillColor, bool, error) {
	rg, err := p.source.ResolveGradientStops(ctx, brush, basePart, state, &xpsgo.GradientResolveOptions{ResampleScRGB: true})
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, true, nil
	}
	if rg.Constant {
		fc, err := p.resolvedColorToFill(ctx, basePart, xpsgo.Color{}, rg.ConstantColor, opacity)
		return fc, false, err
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
	focus := rg.Focus
	dx, dy := focus.X-rg.Center.X, focus.Y-rg.Center.Y
	dist := math.Hypot(dx, dy)
	if dist >= rg.Radius*(1-1e-4) && dist > 1e-12 {
		scaleFocus := rg.Radius * (1 - 1e-3) / dist
		focus = xpsgo.Point{X: rg.Center.X + dx*scaleFocus, Y: rg.Center.Y + dy*scaleFocus}
	}
	start := codecxps.ApplyPoint(m, focus)
	end := codecxps.ApplyPoint(m, rg.Center)
	segments := buildShdSegments(rg.Stops, opacity)
	if len(segments) == 0 {
		return nil, false, nil
	}
	mapType := codecxps.MapSpreadMethod(rg.SpreadMethod)
	mapUnit := 0.0
	if mapType == "Repeat" || mapType == "Reflect" {
		centerDist := math.Hypot(end.X-start.X, end.Y-start.Y)
		if centerDist > 1e-6 {
			mapUnit = centerDist
		} else {
			mapUnit = endRadius
		}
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

// buildTilePattern 将XPS平铺ImageBrush或VisualBrush转换为OFD Pattern图案填充，纯矢量TileTile画刷优先输出矢量单元格
// 入参: ctx 取消Context, brush 平铺画刷, basePart 基准部件, state 图形状态, opacity 累计不透明度
// 返回: *FillColor 图案填充, bool 是否需要回退, error 错误
func (p *xpsImporter) buildTilePattern(ctx context.Context, brush *xpsgo.Brush, basePart string, state xpsgo.WalkState, opacity float64) (*FillColor, bool, error) {
	patInfo, err := xpsgo.ResolveBrushTilePattern(brush, state.Matrix)
	if err != nil || patInfo == nil || patInfo.TileWidth <= 1e-6 || patInfo.TileHeight <= 1e-6 {
		return nil, true, nil
	}
	tileW := patInfo.TileWidth * codecxps.MMPerUnit
	tileH := patInfo.TileHeight * codecxps.MMPerUnit
	patToPageMM := codecxps.Multiply(codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit), patInfo.PatternToPage)
	ctm := codecxps.Multiply(patToPageMM, codecxps.Scale(codecxps.UnitPerMM, codecxps.UnitPerMM))
	if brush.Kind == xpsgo.BrushVisual && brush.TileMode == xpsgo.TileRepeat && brush.Visual != nil && (opacity >= 0.9999 || xpsCountDrawOps(brush.Visual, 2) <= 1) {
		if objects, ok, vErr := p.buildVectorTileObjects(ctx, brush.Visual, basePart, state, patInfo.ViewboxToTile, opacity); vErr != nil {
			return nil, false, vErr
		} else if ok && len(objects) > 0 {
			pattern := &Pattern{
				Width:         tileW,
				Height:        tileH,
				XStep:         tileW,
				YStep:         tileH,
				ReflectMethod: "Normal",
				RelativeTo:    "Page",
				CTM:           codecxps.FormatMatrix(ctm),
				CellContent:   PatternContent{Objects: objects},
			}
			return &FillColor{Pattern: pattern}, false, nil
		}
	}
	tileBrush := *brush
	tileBrush.Opacity = 1
	tileImg, _, err := p.source.RenderBrushTileWithState(ctx, &tileBrush, basePart, state, &xpsgo.RenderOptions{DPI: p.rasterDPI, Limits: xpsgo.RenderLimits{MaxImagePixels: xpsMaxImagePixels}})
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, true, nil
	}
	if tileImg == nil || tileImg.Bounds().Empty() {
		return nil, true, nil
	}
	var pngBuf bytes.Buffer
	if err := encodePDFPNGContext(ctx, &pngBuf, tileImg, pdfImageOpaque(tileImg), 1); err != nil {
		return nil, false, err
	}
	resID, err := p.registerEncodedImage(ctx, pngBuf.Bytes(), tileImg)
	if err != nil {
		return nil, false, err
	}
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
			Objects: []GraphicObject{{Type: "ImageObject", ImageObject: &cellImg}},
		},
	}
	return &FillColor{Pattern: pattern}, false, nil
}

// buildVectorTileObjects 尝试将无复杂回退的纯矢量VisualBrush单元格直接转换为OFD矢量图元列表
// 入参: ctx 取消Context, root 瓦片根视觉元素, basePart 资源基准部件, state 父级图形状态, viewboxToTile 视图到瓦片矩阵, opacity 累计不透明度
// 返回: []GraphicObject 矢量图元列表, bool 是否可纯矢量表达, error 错误
func (p *xpsImporter) buildVectorTileObjects(ctx context.Context, root xpsgo.Element, basePart string, state xpsgo.WalkState, viewboxToTile xpsgo.Matrix, opacity float64) ([]GraphicObject, bool, error) {
	toMM := codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit)
	conv := &xpsSceneConverter{importer: p, ctx: ctx, pageIndex: -1}
	var objects []GraphicObject
	var walk func(elem xpsgo.Element, mat xpsgo.Matrix, op float64, clips []xpsgo.WalkClip, depth int) (bool, error)
	walk = func(elem xpsgo.Element, mat xpsgo.Matrix, op float64, clips []xpsgo.WalkClip, depth int) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if elem == nil || depth > 16 {
			return elem == nil, nil
		}
		switch v := elem.(type) {
		case *xpsgo.Canvas:
			if v.OpacityMask != nil {
				return false, nil
			}
			localOp := clampUnit(v.Opacity)
			if localOp < 0.9999 && xpsCountDrawOps(v, 2) > 1 {
				return false, nil
			}
			nextMat := mat
			if v.RenderTransform != nil {
				nextMat = codecxps.Multiply(nextMat, *v.RenderTransform)
			}
			nextClips := clips
			if v.Clip != nil {
				nextClips = append(append([]xpsgo.WalkClip(nil), clips...), xpsgo.WalkClip{Geometry: v.Clip, Matrix: nextMat})
			}
			for _, child := range v.Elements {
				ok, err := walk(child, nextMat, op*localOp, nextClips, depth+1)
				if err != nil || !ok {
					return false, err
				}
			}
			return true, nil
		case *xpsgo.Path:
			if v.Data == nil || (v.Fill == nil && v.Stroke == nil) {
				return true, nil
			}
			if v.OpacityMask != nil {
				return false, nil
			}
			localOp := clampUnit(v.Opacity)
			if v.Fill != nil && v.Stroke != nil && v.StrokeThickness > 0 && op*localOp < 0.9999 {
				return false, nil
			}
			nextMat := mat
			if v.RenderTransform != nil {
				nextMat = codecxps.Multiply(nextMat, *v.RenderTransform)
			}
			nextClips := clips
			if v.Clip != nil {
				nextClips = append(append([]xpsgo.WalkClip(nil), clips...), xpsgo.WalkClip{Geometry: v.Clip, Matrix: nextMat})
			}
			pageMat := codecxps.Multiply(toMM, nextMat)
			effMat := codecxps.EffectiveMatrix(v.Data, pageMat)
			cellState := state
			cellState.PagePart = basePart
			cellState.Matrix = nextMat
			cellState.Opacity = op * localOp
			cellState.Clip = nextClips
			cellState.NavigateURI = ""
			if v.Fill != nil {
				if v.Fill.Kind == xpsgo.BrushImage || v.Fill.Kind == xpsgo.BrushVisual {
					return false, nil
				}
				bounds, ok := codecxps.GeometryBounds(v.Data, pageMat)
				if ok {
					box := xpsRectToBox(bounds)
					if abbr, valid := codecxps.GeometryToAbbreviatedData(v.Data, pageMat, box.X, box.Y, true); valid {
						fc, fb, err := p.buildBrush(ctx, v.Fill, cellState, cellState.Opacity, box)
						if err != nil {
							return false, err
						}
						if fb {
							return false, nil
						}
						if fc != nil {
							clips, emptyClip := conv.buildClips(nextClips, box)
							if !emptyClip {
								fillTrue, strokeFalse := true, false
								po := PathObject{
									Boundary:        codecxps.FormatNumbers(box.X, box.Y, box.W, box.H),
									Fill:            &fillTrue,
									Stroke:          &strokeFalse,
									FillColor:       fc,
									AbbreviatedData: abbr,
									Clips:           clips,
								}
								if v.Data.FillRule == xpsgo.GeometryEvenOdd {
									po.Rule = "Even-Odd"
								}
								objects = append(objects, GraphicObject{Type: "PathObject", PathObject: &po})
							}
						}
					}
				}
			}
			if v.Stroke != nil && v.StrokeThickness > 0 {
				if v.Stroke.Kind == xpsgo.BrushImage || v.Stroke.Kind == xpsgo.BrushVisual {
					return false, nil
				}
				walkEv := xpsgo.WalkPathEvent{
					Data:               v.Data,
					Stroke:             v.Stroke,
					StrokeThickness:    v.StrokeThickness,
					StrokeDashArray:    v.StrokeDashArray,
					StrokeDashOffset:   v.StrokeDashOffset,
					StrokeDashCap:      v.StrokeDashCap,
					StrokeStartLineCap: v.StrokeStartLineCap,
					StrokeEndLineCap:   v.StrokeEndLineCap,
					StrokeLineJoin:     v.StrokeLineJoin,
					StrokeMiterLimit:   v.StrokeMiterLimit,
				}
				if codecxps.NeedsStrokeOutline(walkEv, effMat) {
					return false, nil
				}
				bounds, ok := codecxps.GeometryBounds(v.Data, pageMat)
				if ok {
					scale, _ := codecxps.IsUniformScale(effMat)
					if scale <= 0 {
						scale = codecxps.MMPerUnit
					}
					lineWidth := v.StrokeThickness * scale
					pad := lineWidth * max(1.0, v.StrokeMiterLimit)
					bounds.X -= pad
					bounds.Y -= pad
					bounds.Width += pad * 2
					bounds.Height += pad * 2
					box := xpsRectToBox(bounds)
					if abbr, valid := codecxps.GeometryToAbbreviatedData(v.Data, pageMat, box.X, box.Y, false); valid {
						fc, fb, err := p.buildBrush(ctx, v.Stroke, cellState, cellState.Opacity, box)
						if err != nil {
							return false, err
						}
						if fb {
							return false, nil
						}
						if fc != nil {
							clips, emptyClip := conv.buildClips(nextClips, box)
							if !emptyClip {
								fillFalse, strokeTrue := false, true
								po := PathObject{
									Boundary:        codecxps.FormatNumbers(box.X, box.Y, box.W, box.H),
									Fill:            &fillFalse,
									Stroke:          &strokeTrue,
									StrokeColor:     (*StrokeColor)(fc),
									LineWidth:       lineWidth,
									LineWidthSet:    true,
									Cap:             codecxps.MapLineCap(v.StrokeStartLineCap),
									Join:            codecxps.MapLineJoin(v.StrokeLineJoin),
									AbbreviatedData: abbr,
									Clips:           clips,
								}
								if v.StrokeMiterLimit > 0 {
									po.MiterLimit = v.StrokeMiterLimit
									po.MiterLimitSet = true
								}
								if len(v.StrokeDashArray) > 0 {
									scaled := make([]float64, len(v.StrokeDashArray))
									for i, d := range v.StrokeDashArray {
										scaled[i] = d * lineWidth
									}
									if len(scaled) == 1 {
										scaled = append(scaled, scaled[0])
									}
									po.DashPattern = codecxps.FormatNumbers(scaled...)
									po.DashPatternSet = true
									if v.StrokeDashOffset != 0 {
										off := v.StrokeDashOffset * lineWidth
										po.DashOffset = &off
									}
								}
								objects = append(objects, GraphicObject{Type: "PathObject", PathObject: &po})
							}
						}
					}
				}
			}
			return true, nil
		default:
			return false, nil
		}
	}
	ok, err := walk(root, viewboxToTile, opacity, nil, 0)
	if err != nil || !ok {
		return nil, false, err
	}
	return objects, true, nil
}
