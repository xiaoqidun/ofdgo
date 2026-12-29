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
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/xiaoqidun/gfxgo"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
)

// sharedSmallImageThreshold 定义无需二次出现即纳入共享Surface缓存的小图像像素字节阈值
const sharedSmallImageThreshold = 512 << 10

// OFDCompiler 使用库自有页面语义，字体和几何操作交给当前后端配置
type OFDCompiler struct{}

// pdfPageScopeNode 链式驻留页面局部资源作用域序列，确保多页并发缓存隔离且不被回收复用
type pdfPageScopeNode struct {
	res  *parsedRes
	prev *pdfPageScopeNode
}

// semanticStyle 保存已继承的路径颜色、页面描边参数与对象局部描边参数
type semanticStyle struct {
	fill, stroke *FillColor
	options      StrokeOptions
	localOptions StrokeOptions
}

// gfxClipLayer 表示压入gfxgo原生裁剪栈的单层精确路径、填充规则与可选轴对齐矩形标记
type gfxClipLayer struct {
	path   gfxgo.Path
	rule   gfxgo.FillRule
	isRect bool
	rect   Box
}

// gfxSharedPatternCacheKey 区分跨页与跨Fork共享的只读底纹子场景缓存
type gfxSharedPatternCacheKey struct{}

// gfxSharedPatternKey 标识不含页面局部资源与坐标依赖的跨页只读底纹子场景
type gfxSharedPatternKey struct {
	scene          gfxPatternSceneKey
	compat         CompatibilityOptions
	renderingStamp bool
}

// semanticCompiler 将公共页面语义编译为路径和原始图片，绘制、搜索和度量共享定位
type semanticCompiler struct {
	renderer                             *Renderer
	geometry                             GeometryBackend
	page                                 *RasterPage
	text                                 PageText
	measurement                          ObjectMeasurement
	measure, contours, textOnly, pattern bool
	patterns                             *renderCache[patternCellKey, []RasterCommand]
	patternReferences                    map[*Pattern]bool
	patternPage                          *Matrix
	pageScopes                           map[pdfPageScopeNode]*pdfPageScopeNode
	gfxRec                               *gfxgo.Recorder
	gfxScale                             float64
	gfxPxScale                           gfxgo.Matrix
	gfxPageW                             float64
	gfxPageH                             float64
	gfxPixelH                            int
	gfxState                             *gfxRecordState
	gfxPattern                           bool
	gfxNonSRGB                           bool
	gfxPatterns                          map[gfxPatternSceneKey]*gfxgo.Scene
	gfxStampStack                        map[stampContentKey]bool
}

// patternTileBoundsValid 校验底纹平铺起止网格索引是否为有限值且处于安全整数范围，防止整型转换溢出
// 入参: startXF 起始列, endXF 结束列, startYF 起始行, endYF 结束行
// 返回: bool 网格范围是否安全有效
func patternTileBoundsValid(startXF, endXF, startYF, endYF float64) bool {
	if !finite(startXF) || !finite(endXF) || !finite(startYF) || !finite(endYF) {
		return false
	}
	const minTile = float64(math.MinInt / 2)
	const maxTile = float64(math.MaxInt / 2)
	return startXF >= minTile && endXF <= maxTile && startYF >= minTile && endYF <= maxTile
}

// newSemanticCompiler 绑定当前字体和几何能力，底纹缓存按需惰性构建
// 入参: r 渲染器
// 返回: *semanticCompiler 编译器, error 能力错误
func newSemanticCompiler(r *Renderer) (*semanticCompiler, error) {
	geometry, err := r.Geometry()
	if err != nil {
		return nil, err
	}
	return &semanticCompiler{renderer: r, geometry: geometry}, nil
}

// rectGfxPath 借用池化PathBuilder构造轴对齐矩形gfxgo.Path
// 入参: rect 目标矩形
// 返回: gfxgo.Path 矩形路径
func rectGfxPath(rect gfxgo.Rect) gfxgo.Path {
	b := gfxPathBuilderPool.Get().(*gfxgo.PathBuilder)
	b.AddRect(rect)
	p := b.Build()
	b.Reset()
	gfxPathBuilderPool.Put(b)
	return p
}

// isDefaultGeometryBackend 判断几何后端是否为内置默认实现
// 入参: geometry 几何后端
// 返回: bool 是否为内置默认后端
func isDefaultGeometryBackend(geometry GeometryBackend) bool {
	switch geometry.(type) {
	case DefaultBackend, *DefaultBackend:
		return true
	default:
		return false
	}
}

// geometryPathToGfxBuilder 将页面GeometryPath展开椭圆弧并写入池化PathBuilder，避免中间gfxgo.Path堆分配
// 入参: geometry 几何后端, b 路径构造器, path 页面几何路径
// 返回: bool 路径是否为空, error 展开或校验错误
func geometryPathToGfxBuilder(geometry GeometryBackend, b *gfxgo.PathBuilder, path GeometryPath) (bool, error) {
	if len(path) == 0 {
		return true, nil
	}
	for _, s := range path {
		if s.Verb == GeometryArc {
			curves, ok := geometry.(GeometryCurves)
			if !ok {
				return true, fmt.Errorf("geometry curves: %w", ErrBackendUnavailable)
			}
			var err error
			path, err = curves.Curves(path)
			if err != nil {
				return true, err
			}
			break
		}
	}
	return geometryToGfxBuilder(b, path)
}

// abbreviatedDataToGfxBuilder 单遍解析OFD紧缩路径并原地应用矩阵写入PathBuilder，同步收集控制点或描边保守包围盒跳过Build分配
// 入参: b 路径构造器, data 紧缩路径字符串, matrix 目标仿射矩阵, closeSubpaths 是否自动闭合开放子路径, strokeOpts 可选描边样式，非nil时返回精确保守描边包围盒
// 返回: Box 目标包围盒, bool 是否含有效有限范围, bool 路径是否为空, bool 是否走直写快轨, error 路径解析错误
func abbreviatedDataToGfxBuilder(b *gfxgo.PathBuilder, data string, matrix Matrix, closeSubpaths bool, strokeOpts *StrokeOptions) (Box, bool, bool, bool, error) {
	if data == "" {
		return Box{}, false, true, true, nil
	}
	hasArc := false
	invalidCoord := false
	open := false
	hasPoint := false
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	var tracker directStrokeBoundsTracker
	if strokeOpts != nil {
		tracker.init(*strokeOpts)
	}
	addPt := func(x, y float64) {
		if !hasPoint {
			minX, maxX = x, x
			minY, maxY = y, y
			hasPoint = true
			return
		}
		if x < minX {
			minX = x
		} else if x > maxX {
			maxX = x
		}
		if y < minY {
			minY = y
		} else if y > maxY {
			maxY = y
		}
	}
	_, err := walkGeometryPath(data, func(s GeometrySegment) {
		if hasArc || invalidCoord {
			return
		}
		switch s.Verb {
		case GeometryMove:
			if closeSubpaths && open {
				b.Close()
			}
			ex, ey := matrix.Transform(s.End.X, s.End.Y)
			if !finite(ex) || !finite(ey) {
				invalidCoord = true
				return
			}
			addPt(ex, ey)
			b.MoveTo(gfxgo.Pt(ex, ey))
			open = true
			tracker.moveTo(ex, ey)
		case GeometryLine:
			ex, ey := matrix.Transform(s.End.X, s.End.Y)
			if !finite(ex) || !finite(ey) {
				invalidCoord = true
				return
			}
			addPt(ex, ey)
			b.LineTo(gfxgo.Pt(ex, ey))
			open = true
			tracker.lineTo(ex, ey)
		case GeometryQuad:
			c1x, c1y := matrix.Transform(s.Control1.X, s.Control1.Y)
			ex, ey := matrix.Transform(s.End.X, s.End.Y)
			if !finite(c1x) || !finite(c1y) || !finite(ex) || !finite(ey) {
				invalidCoord = true
				return
			}
			addPt(c1x, c1y)
			addPt(ex, ey)
			b.QuadTo(gfxgo.Pt(c1x, c1y), gfxgo.Pt(ex, ey))
			open = true
			tracker.curveTo()
		case GeometryCubic:
			c1x, c1y := matrix.Transform(s.Control1.X, s.Control1.Y)
			c2x, c2y := matrix.Transform(s.Control2.X, s.Control2.Y)
			ex, ey := matrix.Transform(s.End.X, s.End.Y)
			if !finite(c1x) || !finite(c1y) || !finite(c2x) || !finite(c2y) || !finite(ex) || !finite(ey) {
				invalidCoord = true
				return
			}
			addPt(c1x, c1y)
			addPt(c2x, c2y)
			addPt(ex, ey)
			b.CubicTo(gfxgo.Pt(c1x, c1y), gfxgo.Pt(c2x, c2y), gfxgo.Pt(ex, ey))
			open = true
			tracker.curveTo()
		case GeometryClose:
			b.Close()
			open = false
			tracker.closePath()
		case GeometryArc:
			hasArc = true
		}
	})
	if err != nil {
		return Box{}, false, true, false, err
	}
	if hasArc || invalidCoord {
		return Box{}, false, true, false, nil
	}
	if closeSubpaths && open {
		b.Close()
	}
	if !hasPoint {
		return Box{}, false, true, true, nil
	}
	if strokeOpts == nil {
		return Box{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}, true, false, true, nil
	}
	out, ok := tracker.finish(minX, minY, maxX, maxY)
	return out, ok, false, true, nil
}

// abbreviatedDataToGfxPath 单遍解析OFD紧缩路径并原地应用矩阵直写gfxgo.Path，遇椭圆弧返回ok=false回退曲线展开
// 入参: data 紧缩路径字符串, matrix 目标仿射矩阵, closeSubpaths 是否自动闭合开放子路径
// 返回: gfxgo.Path 目标路径, bool 是否走直写快轨, error 路径解析或坐标溢出错误
func abbreviatedDataToGfxPath(data string, matrix Matrix, closeSubpaths bool) (gfxgo.Path, bool, error) {
	if data == "" {
		return gfxgo.Path{}, true, nil
	}
	b := gfxPathBuilderPool.Get().(*gfxgo.PathBuilder)
	_, _, empty, okDirect, err := abbreviatedDataToGfxBuilder(b, data, matrix, closeSubpaths, nil)
	if err != nil || !okDirect || empty {
		b.Reset()
		gfxPathBuilderPool.Put(b)
		return gfxgo.Path{}, okDirect, err
	}
	p := b.Build()
	b.Reset()
	gfxPathBuilderPool.Put(b)
	return p, true, nil
}

// paintVisible 判断画刷是否产生可见输出
// 入参: paint 画刷
// 返回: bool 是否可见
func paintVisible(paint Paint) bool {
	return paint.Kind != PaintNone && (paint.Kind != PaintSolid || paint.Color.A != 0)
}

// matrixIsSimilarity 判断二维线性矩阵是否为非退化相似变换
// 入参: m 变换矩阵
// 返回: bool 是否为等比正交变换
func matrixIsSimilarity(m Matrix) bool {
	s1 := m.a*m.a + m.b*m.b
	s2 := m.c*m.c + m.d*m.d
	if s1 <= 0 || s2 <= 0 {
		return false
	}
	dot := m.a*m.c + m.b*m.d
	ref := max(s1, s2, 1e-12)
	return math.Abs(s1-s2) <= 1e-6*ref && math.Abs(dot) <= 1e-6*ref
}

// semanticGradient 保留渐变周期、延伸与椭圆坐标
// 入参: paint 渐变画刷, matrix 渐变父矩阵
// 返回: *RasterGradient 光栅渐变, Matrix 局部到页面矩阵
func semanticGradient(paint Paint, matrix Matrix) (*RasterGradient, Matrix) {
	s := paint.Gradient
	extend, _ := strconv.Atoi(s.Extend)
	period := 1.0
	length := math.Hypot(s.End.X-s.Start.X, s.End.Y-s.Start.Y)
	if s.MapUnit > 0 && length > 0 {
		period = s.MapUnit / length
	}
	g := &RasterGradient{Start: RasterPoint{s.Start.X, s.Start.Y}, End: RasterPoint{s.End.X, s.End.Y}, R0: s.StartRadius, R1: s.EndRadius, Stops: s.Stops, Spread: &RasterSpread{Extend: extend, MapType: s.MapType, Period: period}}
	g.Sample = s.Sample
	if paint.Kind == PaintRadial {
		g.Kind = RasterRadial
		if s.Eccentricity > 0 && s.Eccentricity < 1 {
			angle := s.Angle * math.Pi / 180
			view := TranslationMatrix(s.Start.X, s.Start.Y).Multiply(Matrix{a: math.Cos(angle), b: math.Sin(angle), c: -math.Sin(angle), d: math.Cos(angle)}).Multiply(Matrix{a: 1, d: math.Sqrt(1 - s.Eccentricity*s.Eccentricity)}).Multiply(TranslationMatrix(-s.Start.X, -s.Start.Y))
			inverse, _ := view.Invert()
			g.End.X, g.End.Y = inverse.Transform(g.End.X, g.End.Y)
			matrix = matrix.Multiply(view)
		}
	}
	return g, matrix
}

// reflectShdPosition 获取镜像周期内的位置
// 入参: position 渐变位置
// 返回: float64 周期内的位置
func reflectShdPosition(position float64) float64 {
	index := math.Floor(position)
	position -= index
	if math.Mod(index, 2) != 0 {
		return 1 - position
	}
	return position
}

// geometryCircle 构建标准圆弧，不提前折线化
// 入参: center 圆心, radius 半径
// 返回: GeometryPath 圆路径
func geometryCircle(center RasterPoint, radius float64) GeometryPath {
	return GeometryPath{
		{Verb: GeometryMove, End: Point{X: center.X + radius, Y: center.Y}},
		{Verb: GeometryArc, RadiusX: radius, RadiusY: radius, Sweep: true, End: Point{X: center.X - radius, Y: center.Y}},
		{Verb: GeometryArc, RadiusX: radius, RadiusY: radius, Sweep: true, End: Point{X: center.X + radius, Y: center.Y}},
		{Verb: GeometryClose},
	}
}

// fillAlphaByte 将可选对象透明度转换为预乘黑色Alpha字节
// 入参: alpha 对象透明度
// 返回: uint8 Alpha字节
func fillAlphaByte(alpha *int) uint8 {
	if alpha == nil {
		return 255
	}
	return uint8(clampColor(*alpha))
}

// normalizeDashOffset 零分配校验并按完整周期归约虚线偏移至非负半开区间
// 入参: offset 虚线偏移, dashes 虚线间隔序列
// 返回: float64 归约后的偏移, bool 虚线序列是否有效
func normalizeDashOffset(offset float64, dashes []float64) (float64, bool) {
	if len(dashes) == 0 {
		return 0, false
	}
	total := 0.0
	for _, d := range dashes {
		if !finite(d) || d < 0 {
			return 0, false
		}
		total += d
	}
	if len(dashes)%2 == 1 {
		total *= 2
	}
	if !finite(total) || total <= 0 {
		return 0, false
	}
	if !finite(offset) {
		offset = 0
	} else {
		offset = math.Mod(offset, total)
		if offset < 0 {
			offset += total
		}
		if offset >= total || offset == 0 {
			offset = 0
		}
	}
	return offset, true
}

// normalizeDashPattern 按完整周期常数时间归约虚线偏移至非负半开区间
// 入参: offset 虚线偏移, dashes 虚线间隔序列
// 返回: float64 归约后的偏移, []float64 有效虚线间隔副本
func normalizeDashPattern(offset float64, dashes []float64) (float64, []float64) {
	normalized, ok := normalizeDashOffset(offset, dashes)
	if !ok {
		return 0, nil
	}
	return normalized, slices.Clone(dashes)
}

// scaleDashPattern 单次拷贝并在缩放前后按完整周期归约虚线偏移，消除重复slices.Clone分配
// 入参: offset 虚线偏移, dashes 虚线间隔序列, scale 缩放因子
// 返回: float64 缩放归约后的偏移, []float64 缩放后的虚线间隔副本
func scaleDashPattern(offset float64, dashes []float64, scale float64) (float64, []float64) {
	if len(dashes) == 0 {
		if finite(offset) {
			return 0, nil
		}
		return offset, nil
	}
	if !finite(offset) {
		scaled := make([]float64, len(dashes))
		for i, d := range dashes {
			scaled[i] = d * scale
		}
		return offset, scaled
	}
	if normalizedOffset, ok := normalizeDashOffset(offset, dashes); ok {
		scaled := make([]float64, len(dashes))
		for i, d := range dashes {
			scaled[i] = d * scale
		}
		if finalOffset, finalOK := normalizeDashOffset(normalizedOffset*scale, scaled); finalOK {
			return finalOffset, scaled
		}
		return 0, nil
	}
	allZero := true
	for _, d := range dashes {
		if !finite(d) || d != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		return 0, nil
	}
	scaled := make([]float64, len(dashes))
	for i, d := range dashes {
		scaled[i] = d * scale
	}
	return offset * scale, scaled
}

// imageBorderObject 共用图像圆角边框的标准路径与样式
// 入参: object 图像对象, box 物理范围
// 返回: PathObject 边框
func imageBorderObject(object ImageObject, box Box) PathObject {
	border := object.Border
	width := defaultPathLineWidth
	if border.LineWidth != nil {
		width = *border.LineWidth
	}
	w, h := box.W, box.H
	data := fmt.Sprintf("M 0 0 L %g 0 L %g %g L 0 %g C", w, w, h, h)
	rx, ry := min(border.HorizonalCornerRadius, w/2), min(border.VerticalCornerRadius, h/2)
	if rx > 0 && ry > 0 {
		data = fmt.Sprintf("M 0 %g A %g %g 0 0 1 %g 0 L %g 0 A %g %g 0 0 1 %g %g L %g %g A %g %g 0 0 1 %g %g L %g %g A %g %g 0 0 1 0 %g C",
			ry, rx, ry, rx, w-rx, rx, ry, w, ry, w, h-ry, rx, ry, w-rx, h, rx, h, rx, ry, h-ry)
	}
	return PathObject{Boundary: object.Boundary, LineWidth: width, DashOffset: &border.DashOffset, DashPattern: border.DashPattern, Alpha: object.Alpha, StrokeColor: border.BorderColor, AbbreviatedData: data}
}

// estimateGfxPatternSceneCost 估算跨页共享底纹子场景的实际内存成本，计入操作指令、路径、文字与图像像素
// 入参: r 渲染器, pattern 底纹画刷, built 已录制子场景, tileScale 平铺单元等效像素比例
// 返回: int 估算字节数
func estimateGfxPatternSceneCost(r *Renderer, pattern *PatternPaint, built *gfxgo.Scene, tileScale float64) int {
	if built == nil {
		return 512
	}
	cost := 1024 + built.OpCount()*512
	if pattern == nil || pattern.Pattern == nil {
		return cost
	}
	copies := 1
	switch pattern.ReflectMethod {
	case "Column", "Row":
		copies = 2
	case "RowAndColumn":
		copies = 4
	}
	var seenImages map[string]struct{}
	for obj := range pattern.CellContent.objects() {
		switch obj.Type {
		case "PathObject":
			if obj.PathObject != nil {
				cost += copies * len(obj.PathObject.AbbreviatedData) * 16
			}
		case "TextObject":
			if obj.TextObject != nil {
				for _, tc := range obj.TextObject.TextCode {
					cost += copies * len(tc.Value) * 256
				}
			}
		case "ImageObject":
			if obj.ImageObject != nil {
				imgPath := ""
				if r != nil {
					imgPath = r.resolveImageObjectPath(*obj.ImageObject)
				}
				if imgPath != "" {
					if _, dup := seenImages[imgPath]; dup {
						continue
					}
					if seenImages == nil {
						seenImages = make(map[string]struct{})
					}
					seenImages[imgPath] = struct{}{}
				}
				imgBytes := 64 << 10
				matched := false
				if r != nil && imgPath != "" && r.imageCache != nil {
					if img, ok := r.imageCache.get(imgPath); ok && img != nil {
						b := img.Bounds()
						if px := int64(b.Dx()) * int64(b.Dy()) * 4; px > 0 {
							imgBytes = int(min(px, int64(16<<20)))
							matched = true
						}
					}
				}
				if !matched {
					if box, err := ParseBox(obj.ImageObject.Boundary); err == nil && box.W > 0 && box.H > 0 {
						px := int64(math.Ceil(box.W*tileScale)) * int64(math.Ceil(box.H*tileScale)) * 4
						if px > int64(imgBytes) {
							imgBytes = int(min(px, int64(16<<20)))
						}
					}
				}
				cost += imgBytes
			}
		case "CompositeObject":
			cost += copies * 4096
		}
	}
	return max(512, cost)
}

// semanticPaintToGfx 将非底纹OFD语义画刷直接映射为gfxgo.Paint，供直录文字与描边复用
// 入参: paint 语义画刷, shadingMatrix 渐变与网格变换矩阵
// 返回: gfxgo.Paint 引擎画刷, error 渐变矩阵错误
func semanticPaintToGfx(paint Paint, shadingMatrix Matrix) (gfxgo.Paint, error) {
	switch paint.Kind {
	case PaintSolid:
		return gfxgo.Solid(gfxgo.FromPremulRGBA(paint.Color)), nil
	case PaintLinear, PaintRadial:
		grad, view := semanticGradient(paint, shadingMatrix)
		if _, ok := view.Invert(); !ok {
			return gfxgo.Paint{}, fmt.Errorf("invalid shading transform")
		}
		return rasterPaintToGfx(RasterPaint{Color: paint.Color, Gradient: grad}, gfxgo.Affine(view.a, view.b, view.c, view.d, view.e, view.f))
	case PaintMesh:
		if _, ok := shadingMatrix.Invert(); !ok {
			return gfxgo.Paint{}, fmt.Errorf("invalid mesh shading transform")
		}
		return rasterPaintToGfx(RasterPaint{Color: paint.Color, Gradient: &RasterGradient{Kind: RasterMesh, Mesh: paint.Mesh}}, gfxgo.Affine(shadingMatrix.a, shadingMatrix.b, shadingMatrix.c, shadingMatrix.d, shadingMatrix.e, shadingMatrix.f))
	default:
		return gfxgo.Paint{}, fmt.Errorf("unsupported direct glyph paint kind")
	}
}

// acquireCompiledImageSurface 为直录gfxgo场景获取图像表面，对无色彩空间转换的原始JPEG与PNG直接解码为Surface并在单页与批导出中池化回收
// 入参: ctx 取消Context, img 图像, resPath 可选图像资源路径, shared 是否明确跨页共享, pagePrivate 是否页面私有资源, state 录制状态
// 返回: *gfxgo.Surface 预乘表面, image.Rectangle 像素边界, error 解码或取消错误
func acquireCompiledImageSurface(ctx context.Context, img image.Image, resPath string, shared, pagePrivate bool, state *gfxRecordState) (*gfxgo.Surface, image.Rectangle, error) {
	rawKey := unwrapEncodedImage(img)
	encoded, ok := rawKey.(*baseimage.EncodedImage)
	isJPEG := ok && encoded.MIME() == "image/jpeg" && !encoded.NeedsColorTransform()
	isPNG := ok && encoded.MIME() == "image/png" && !encoded.NeedsColorTransform()
	if !isJPEG && !isPNG {
		return acquireImageSurface(ctx, img, resPath, shared, pagePrivate, state)
	}
	if state.pageSurfaces != nil {
		if cached, hit := state.pageSurfaces[rawKey]; hit {
			bounds := img.Bounds()
			if bounds.Dx() != cached.Width || bounds.Dy() != cached.Height {
				bounds = image.Rect(bounds.Min.X, bounds.Min.Y, bounds.Min.X+cached.Width, bounds.Min.Y+cached.Height)
			}
			return cached, bounds, nil
		}
	}
	bounds := img.Bounds()
	pxBytes := int64(bounds.Dx()) * int64(bounds.Dy()) * 4
	canCache := state.surfaceCache != nil && pxBytes > 0 && pxBytes <= int64(state.surfaceCache.maxItemBytes())
	var useSharedCache bool
	if state.batchExport {
		useSharedCache = canCache && (shared || state.surfaceCache.markAndCheckShared(resPath))
	} else {
		useSharedCache = canCache && (shared || (!pagePrivate && pxBytes < sharedSmallImageThreshold) || state.surfaceCache.markAndCheckShared(resPath))
	}
	opts := gfxgo.JPEGDecodeOptions{Workers: renderJPEGWorkers(ctx)}
	decodeDirect := func(pooled bool) (*gfxgo.Surface, error) {
		if isJPEG {
			if pooled {
				return gfxgo.DecodeJPEGToSurfacePooledContext(ctx, encoded.Bytes(), opts)
			}
			return gfxgo.DecodeJPEGToSurfaceContext(ctx, encoded.Bytes(), opts)
		}
		return decodePNGSurfaceContext(ctx, encoded.Bytes(), pooled)
	}
	var surf *gfxgo.Surface
	var err error
	if useSharedCache {
		surf, err = state.surfaceCache.loadShared(ctx, resPath, rawKey, func() (*gfxgo.Surface, int, error) {
			s, decErr := decodeDirect(false)
			if decErr != nil {
				return nil, 0, decErr
			}
			return s, s.Stride * s.Height, nil
		})
	} else if state.transient {
		surf, err = decodeDirect(true)
		if err == nil {
			state.pooledSurfaces = append(state.pooledSurfaces, surf)
		}
	} else {
		surf, err = decodeDirect(false)
	}
	if err != nil {
		return nil, image.Rectangle{}, err
	}
	if bounds.Dx() != surf.Width || bounds.Dy() != surf.Height {
		bounds = image.Rect(bounds.Min.X, bounds.Min.Y, bounds.Min.X+surf.Width, bounds.Min.Y+surf.Height)
	}
	if state.pageSurfaces == nil {
		state.pageSurfaces = make(map[image.Image]*gfxgo.Surface)
	}
	state.pageSurfaces[rawKey] = surf
	return surf, bounds, nil
}

// Name 返回页面编译器标识
// 返回: string 编译器标识
func (OFDCompiler) Name() string { return "ofd" }

// patternCache 按需惰性构建旧光栅指令路径使用的底纹单元格缓存
// 返回: *renderCache[patternCellKey, []RasterCommand] 底纹单元格缓存
func (c *semanticCompiler) patternCache() *renderCache[patternCellKey, []RasterCommand] {
	if c.patterns == nil {
		c.patterns = newRenderCache[patternCellKey, []RasterCommand](nil, 8<<20)
	}
	return c.patterns
}

// CompilePage 使用公共OFD语义和配置的字形、几何能力编译页面
// 入参: ctx 取消上下文, r 渲染器, page 页面
// 返回: *RasterPage 绘制页面, error 编译或取消错误
func (OFDCompiler) CompilePage(ctx context.Context, r *Renderer, page *PageContent) (*RasterPage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	defer r.bindPageResources(page)()
	box, err := r.PageBoxContext(ctx, page)
	if err != nil {
		return nil, err
	}
	c, err := newSemanticCompiler(r)
	if err != nil {
		return nil, err
	}
	c.page = &RasterPage{Width: box.W, Height: box.H, DPI: r.dpi}
	if _, _, err := c.page.PixelSize(); err != nil {
		return nil, err
	}
	if box.X != 0 || box.Y != 0 {
		shift := TranslationMatrix(-box.X, -box.Y)
		c.patternPage = &shift
	}
	if !r.transparentBackground {
		if err := c.fill(geometryRectangle(Box{W: box.W, H: box.H}), Paint{Kind: PaintSolid, Color: color.RGBA{255, 255, 255, 255}}, false, nil, IdentityMatrix(), IdentityMatrix()); err != nil {
			return nil, err
		}
	}
	if err := r.WalkPageContext(ctx, page, c); err != nil {
		return nil, err
	}
	if r.OnPageText != nil {
		r.OnPageText(page, &c.text)
	}
	return c.page, nil
}

// PageText 提取与页面绘制相同定位的原文，不读取图片像素与签章媒体
// 入参: ctx 取消上下文, r 渲染器, page 页面
// 返回: *PageText 页面文字, error 定位或取消错误
func (OFDCompiler) PageText(ctx context.Context, r *Renderer, page *PageContent) (*PageText, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prevCtx, prevTextOnly := r.pageContext, r.textOnly
	r.pageContext, r.textOnly = ctx, true
	defer func() { r.pageContext, r.textOnly = prevCtx, prevTextOnly }()
	defer r.bindPageResources(page)()
	if _, err := r.PageBoxContext(ctx, page); err != nil {
		return nil, err
	}
	c, err := newSemanticCompiler(r)
	if err != nil {
		return nil, err
	}
	c.textOnly = true
	if err := r.WalkPageContext(ctx, page, c); err != nil {
		return nil, err
	}
	return &c.text, nil
}

// MeasureObject 复用文字和图形编译规则收集范围，不分配页面像素
// 入参: ctx 取消上下文, r 渲染器, object 对象, options 度量上下文
// 返回: ObjectMeasurement 对象范围与轮廓, error 度量或取消错误
func (OFDCompiler) MeasureObject(ctx context.Context, r *Renderer, object GraphicObject, options MeasureOptions) (ObjectMeasurement, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ObjectMeasurement{}, err
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	if len(r.pageResources) > 0 {
		defer r.bindParsedResources(r.pageResources)()
	}
	c, err := newSemanticCompiler(r)
	if err != nil {
		return ObjectMeasurement{}, err
	}
	boundary, ctm := editorGeometry(object)
	box, err := ParseBox(boundary)
	if err != nil {
		return ObjectMeasurement{}, err
	}
	if !finite(box.X+box.W) || !finite(box.Y+box.H) {
		return ObjectMeasurement{}, fmt.Errorf("boundary coordinates must be finite")
	}
	if box.W < 0 || box.H < 0 {
		return ObjectMeasurement{}, fmt.Errorf("boundary dimensions must be non-negative")
	}
	if ctm != "" {
		if _, err := creationNumbers(ctm, 6); err != nil {
			return ObjectMeasurement{}, err
		}
	}
	c.measure = true
	c.contours = options.Contours
	err = r.WalkObjectContext(ctx, &object, RenderState{Defaults: options.Defaults, Parent: options.Parent, BoundaryInCTM: options.BoundaryInCTM, Clip: options.Clip}, c)
	return c.measurement, err
}

// DrawObject 解释叶子对象，不调用任何具体页面编译器
// 入参: object 源对象, state 继承状态
// 返回: error 编译错误
func (c *semanticCompiler) DrawObject(object *GraphicObject, state RenderState) error {
	if state.Hidden {
		return nil
	}
	switch object.Type {
	case "TextObject":
		return c.textObject(*object.TextObject, state)
	case "PathObject":
		if !c.textOnly {
			return c.pathObject(*object.PathObject, state)
		}
	case "ImageObject":
		if !c.textOnly {
			return c.imageObject(*object.ImageObject, state)
		}
	default:
		return fmt.Errorf("unsupported graphic object %q", object.Type)
	}
	return nil
}

// BeginTransparencyGroup 在非度量且非纯文本模式下开启离屏透明组
// 入参: alpha 对象级透明度
// 返回: bool 是否开启了透明组
func (c *semanticCompiler) BeginTransparencyGroup(alpha uint8) bool {
	if c.measure || c.textOnly {
		return false
	}
	if c.gfxRec != nil {
		if alpha == 255 {
			return false
		}
		c.gfxRec.SetMatrix(c.gfxPxScale)
		c.gfxRec.PushLayer(gfxgo.LayerSpec{Opacity: new(float32(alpha) / 255.0), Isolated: true})
		return true
	}
	if c.page == nil {
		return false
	}
	c.page.Commands = append(c.page.Commands, RasterCommand{Group: RasterGroupBegin, GroupAlpha: alpha})
	return true
}

// EndTransparencyGroup 结束当前离屏透明组
func (c *semanticCompiler) EndTransparencyGroup() {
	if c.gfxRec != nil {
		c.gfxRec.PopLayer()
		return
	}
	if c.page != nil {
		c.page.Commands = append(c.page.Commands, RasterCommand{Group: RasterGroupEnd})
	}
}

// segments 转换光栅曲线，仅在输出边界展开椭圆弧
// 入参: path 页面路径
// 返回: []RasterSegment 光栅路径, error 能力或路径错误
func (c *semanticCompiler) segments(path GeometryPath) ([]RasterSegment, error) {
	for _, segment := range path {
		if segment.Verb == GeometryArc {
			curves, ok := c.geometry.(GeometryCurves)
			if !ok {
				return nil, fmt.Errorf("geometry curves: %w", ErrBackendUnavailable)
			}
			var err error
			path, err = curves.Curves(path)
			if err != nil {
				return nil, err
			}
			break
		}
	}
	result := make([]RasterSegment, 0, len(path))
	for _, s := range path {
		segment := RasterSegment{End: RasterPoint{s.End.X, s.End.Y}, Control1: RasterPoint{s.Control1.X, s.Control1.Y}, Control2: RasterPoint{s.Control2.X, s.Control2.Y}}
		switch s.Verb {
		case GeometryMove:
			segment.Verb = RasterMove
		case GeometryLine:
			segment.Verb = RasterLine
		case GeometryQuad:
			segment.Verb = RasterQuad
		case GeometryCubic:
			segment.Verb = RasterCubic
		case GeometryClose:
			segment.Verb = RasterClose
		default:
			return nil, fmt.Errorf("unsupported raster geometry %d", s.Verb)
		}
		result = append(result, segment)
	}
	return result, nil
}

// addBounds 收集精确范围和独立轮廓，不分配页面像素
// 入参: path 页面路径, evenOdd 奇偶规则
// 返回: error 几何错误
func (c *semanticCompiler) addBounds(path GeometryPath, evenOdd bool) error {
	if len(path) == 0 {
		return nil
	}
	box, err := c.geometry.Bounds(path)
	if err != nil {
		return err
	}
	c.measurement.Bounds = unionTextBox(c.measurement.Bounds, box)
	if c.contours {
		svg, err := geometryClose(path).SVG()
		if err != nil {
			return err
		}
		c.measurement.Contours = append(c.measurement.Contours, ObjectContour{Path: svg, EvenOdd: evenOdd})
	}
	return nil
}

// fill 应用对象裁剪、底纹和渐变，不改变输入路径
// 入参: path 页面路径, paint 画刷, evenOdd 奇偶规则, clip 对象裁剪, matrix 图案矩阵, shadingMatrix 渐变矩阵
// 返回: error 几何或编译错误
func (c *semanticCompiler) fill(path GeometryPath, paint Paint, evenOdd bool, clip *GeometryPath, matrix, shadingMatrix Matrix) error {
	if len(path) == 0 || paint.Kind == PaintNone || paint.Kind == PaintSolid && paint.Color.A == 0 {
		return nil
	}
	path = geometryClose(path)
	if !c.measure && paint.Kind != PaintPattern {
		return c.command(path, paint, evenOdd, clip, shadingMatrix, nil)
	}
	if !c.measure && paint.Kind == PaintPattern && c.gfxRec != nil {
		return c.fillPatternGfxShared(path, evenOdd, clip, paint.Pattern, matrix)
	}
	var err error
	if evenOdd && (clip != nil || paint.Kind == PaintPattern || paint.Gradient != nil || paint.Mesh != nil) {
		path, err = c.geometry.Normalize(path, true)
		if err != nil {
			return err
		}
		evenOdd = false
	}
	path, err = clipGeometry(c.geometry, path, clip)
	if err != nil || len(path) == 0 {
		return err
	}
	if paint.Gradient != nil {
		path, err = c.shadingClip(path, paint, shadingMatrix)
		if err != nil || len(path) == 0 {
			return err
		}
	}
	if c.measure {
		if paint.Mesh != nil && paint.Mesh.Background.A == 0 {
			outline, err := c.geometry.Normalize(paint.Mesh.outline(), false)
			if err != nil {
				return err
			}
			outline, err = c.geometry.Transform(outline, shadingMatrix)
			if err != nil {
				return err
			}
			path, err = clipGeometry(c.geometry, path, &outline)
			if err != nil {
				return err
			}
		}
		return c.addBounds(path, evenOdd)
	}
	if paint.Kind == PaintPattern {
		return c.fillPattern(path, paint.Pattern, matrix)
	}
	return nil
}

// commandGfx 将单条路径填充或描边直接录制到gfxgo.Recorder，免除中间RasterSegment与RasterCommand分配
// 入参: path 页面路径, paint 画刷, evenOdd 奇偶规则, clip 绘制裁剪, shadingMatrix 渐变矩阵, stroke 页面描边样式
// 返回: error 路径、样式或矩阵错误
func (c *semanticCompiler) commandGfx(path GeometryPath, paint Paint, evenOdd bool, clip *GeometryPath, shadingMatrix Matrix, stroke *StrokeOptions) error {
	if clip != nil && len(*clip) == 0 {
		return nil
	}
	if stroke != nil {
		if err := validateStrokeOptions(*stroke); err != nil {
			return err
		}
	}
	var clipPath gfxgo.Path
	if clip != nil && len(*clip) > 0 {
		var err error
		clipPath, err = geometryPathToGfxPath(c.geometry, *clip)
		if err != nil {
			return err
		}
		if clipPath.Empty() {
			return nil
		}
	}
	hasClip := !clipPath.Empty()
	if paint.Gradient == nil && paint.Mesh == nil {
		b := gfxPathBuilderPool.Get().(*gfxgo.PathBuilder)
		empty, err := geometryPathToGfxBuilder(c.geometry, b, path)
		if err != nil || empty {
			b.Reset()
			gfxPathBuilderPool.Put(b)
			return err
		}
		gfxPaint := gfxgo.Solid(gfxgo.FromPremulRGBA(paint.Color))
		c.gfxRec.SetMatrix(c.gfxPxScale)
		if hasClip {
			c.gfxRec.PushClip(clipPath, gfxgo.FillNonZero)
		}
		if stroke != nil {
			style := gfxStrokeStyleFromOptions(*stroke)
			if style.Tolerance <= 0 {
				style.Tolerance = max(0.002, 0.25/c.gfxScale)
			}
			c.gfxRec.StrokeBuilder(b, style, gfxPaint)
		} else {
			rule := gfxgo.FillNonZero
			if evenOdd {
				rule = gfxgo.FillEvenOdd
			}
			c.gfxRec.FillBuilder(b, rule, gfxPaint)
		}
		b.Reset()
		gfxPathBuilderPool.Put(b)
		if hasClip {
			c.gfxRec.PopClip()
		}
		return nil
	}
	var grad *RasterGradient
	var view Matrix
	if paint.Gradient != nil {
		grad, view = semanticGradient(paint, shadingMatrix)
	} else {
		grad = &RasterGradient{Kind: RasterMesh, Mesh: paint.Mesh}
		view = shadingMatrix
	}
	inverse, ok := view.Invert()
	if !ok {
		if paint.Mesh != nil {
			return fmt.Errorf("invalid mesh shading transform")
		}
		return fmt.Errorf("invalid shading transform")
	}
	viewGfx := gfxgo.Affine(view.a, view.b, view.c, view.d, view.e, view.f)
	if stroke != nil {
		b := gfxPathBuilderPool.Get().(*gfxgo.PathBuilder)
		empty, err := geometryPathToGfxBuilder(c.geometry, b, path)
		if err != nil || empty {
			b.Reset()
			gfxPathBuilderPool.Put(b)
			return err
		}
		gfxPaint, err := rasterPaintToGfx(RasterPaint{Color: paint.Color, Gradient: grad}, viewGfx)
		if err != nil {
			b.Reset()
			gfxPathBuilderPool.Put(b)
			return err
		}
		style := gfxStrokeStyleFromOptions(*stroke)
		if style.Tolerance <= 0 {
			style.Tolerance = max(0.002, 0.25/c.gfxScale)
		}
		c.gfxRec.SetMatrix(c.gfxPxScale)
		if hasClip {
			c.gfxRec.PushClip(clipPath, gfxgo.FillNonZero)
		}
		c.gfxRec.StrokeBuilder(b, style, gfxPaint)
		b.Reset()
		gfxPathBuilderPool.Put(b)
		if hasClip {
			c.gfxRec.PopClip()
		}
		return nil
	}
	localPath, err := c.geometry.Transform(path, inverse)
	if err != nil {
		return err
	}
	b := gfxPathBuilderPool.Get().(*gfxgo.PathBuilder)
	empty, err := geometryPathToGfxBuilder(c.geometry, b, localPath)
	if err != nil || empty {
		b.Reset()
		gfxPathBuilderPool.Put(b)
		return err
	}
	gfxPaint, err := rasterPaintToGfx(RasterPaint{Color: paint.Color, Gradient: grad}, gfxgo.Identity())
	if err != nil {
		b.Reset()
		gfxPathBuilderPool.Put(b)
		return err
	}
	if hasClip {
		c.gfxRec.SetMatrix(c.gfxPxScale)
		c.gfxRec.PushClip(clipPath, gfxgo.FillNonZero)
	}
	rule := gfxgo.FillNonZero
	if evenOdd {
		rule = gfxgo.FillEvenOdd
	}
	c.gfxRec.SetMatrix(c.gfxPxScale.Mul(viewGfx))
	c.gfxRec.FillBuilder(b, rule, gfxPaint)
	b.Reset()
	gfxPathBuilderPool.Put(b)
	if hasClip {
		c.gfxRec.PopClip()
	}
	return nil
}

// command 保留路径、画刷与绘制裁剪，不提前求几何交集或展开描边
// 入参: path 页面路径, paint 画刷, evenOdd 奇偶规则, clip 绘制裁剪, shadingMatrix 渐变矩阵, stroke 页面描边样式
// 返回: error 路径或矩阵错误
func (c *semanticCompiler) command(path GeometryPath, paint Paint, evenOdd bool, clip *GeometryPath, shadingMatrix Matrix, stroke *StrokeOptions) error {
	if c.gfxRec != nil {
		return c.commandGfx(path, paint, evenOdd, clip, shadingMatrix, stroke)
	}
	var err error
	command := RasterCommand{Paint: RasterPaint{Color: paint.Color}, EvenOdd: evenOdd, Transform: RasterMatrix{1, 0, 0, 1, 0, 0}}
	command.Stroke = stroke
	if clip != nil {
		command.Clip, err = c.segments(*clip)
		if err != nil {
			return err
		}
	}
	if paint.Gradient != nil {
		gradient, view := semanticGradient(paint, shadingMatrix)
		inverse, ok := view.Invert()
		if !ok {
			return fmt.Errorf("invalid shading transform")
		}
		path, err = c.geometry.Transform(path, inverse)
		if err != nil {
			return err
		}
		command.Transform = RasterMatrix(view.Values())
		command.Paint.Gradient = gradient
	}
	if paint.Mesh != nil {
		inverse, ok := shadingMatrix.Invert()
		if !ok {
			return fmt.Errorf("invalid mesh shading transform")
		}
		path, err = c.geometry.Transform(path, inverse)
		if err != nil {
			return err
		}
		command.Transform = RasterMatrix(shadingMatrix.Values())
		command.Paint.Gradient = &RasterGradient{Kind: RasterMesh, Mesh: paint.Mesh}
	}
	command.Path, err = c.segments(path)
	if err != nil {
		return err
	}
	c.page.Commands = append(c.page.Commands, command)
	return nil
}

// stroke 将普通描边交给绘制后端，度量和底纹仍使用精确几何轮廓
// 入参: path 页面路径, paint 画刷, options 页面描边样式, clip 对象裁剪, matrix 图案矩阵, shadingMatrix 渐变矩阵
// 返回: error 描边或编译错误
func (c *semanticCompiler) stroke(path GeometryPath, paint Paint, options StrokeOptions, clip *GeometryPath, matrix, shadingMatrix Matrix) error {
	if len(path) == 0 || paint.Kind == PaintNone || paint.Kind == PaintSolid && paint.Color.A == 0 {
		return nil
	}
	if !c.measure && paint.Kind != PaintPattern {
		return c.command(path, paint, false, clip, shadingMatrix, &options)
	}
	outline, err := c.geometry.Stroke(path, options)
	if err != nil {
		return err
	}
	return c.fill(outline, paint, false, clip, matrix, shadingMatrix)
}

// objectStyle 合并继承与对象样式，不修改共享绘制参数
// 入参: object 路径样式, defaults 继承样式, linear 组合变换
// 返回: semanticStyle 解析样式
func (c *semanticCompiler) objectStyle(object PathObject, defaults *DrawParam, linear Matrix) semanticStyle {
	defaults = c.renderer.drawParamDefaults(object.DrawParam, defaults)
	style := semanticStyle{options: StrokeOptions{Width: defaultPathLineWidth, Cap: "Butt", Join: "Miter", MiterLimit: defaultMiterLimit}}
	if defaults != nil {
		style.fill = defaults.FillColor
		style.stroke = (*FillColor)(defaults.StrokeColor)
		if defaults.LineWidth > 0 || defaults.LineWidthSet {
			style.options.Width = defaults.LineWidth
		}
		if defaults.Cap != "" {
			style.options.Cap = defaults.Cap
		}
		if defaults.Join != "" {
			style.options.Join = defaults.Join
		}
		if defaults.MiterLimit > 0 || defaults.MiterLimitSet {
			style.options.MiterLimit = defaults.MiterLimit
			style.options.MiterLimitSet = defaults.MiterLimitSet
		}
		style.options.Dashes = parseFloats(defaults.DashPattern)
		if defaults.DashOffset != nil {
			style.options.DashOffset = *defaults.DashOffset
		}
	}
	if object.FillColor != nil {
		style.fill = object.FillColor
	}
	if object.StrokeColor != nil {
		style.stroke = (*FillColor)(object.StrokeColor)
	}
	if object.LineWidth > 0 || object.LineWidthSet {
		style.options.Width = object.LineWidth
	}
	if object.Cap != "" {
		style.options.Cap = object.Cap
	}
	if object.Join != "" {
		style.options.Join = object.Join
	}
	if object.MiterLimit > 0 || object.MiterLimitSet {
		style.options.MiterLimit = object.MiterLimit
		style.options.MiterLimitSet = object.MiterLimitSet
	}
	if object.DashPattern != "" || object.DashPatternSet {
		style.options.Dashes = parseFloats(object.DashPattern)
	}
	if object.DashOffset != nil {
		style.options.DashOffset = *object.DashOffset
	}
	style.fill = withFillAlpha(style.fill, object.Alpha)
	style.stroke = withFillAlpha(style.stroke, object.Alpha)
	style.localOptions = style.options
	style.localOptions.Width = c.renderer.localStrokeWidth(style.localOptions.Width, linear)
	if scale := math.Sqrt(math.Abs(linear.a*linear.d - linear.b*linear.c)); scale > 0 {
		style.options.Width *= scale
		style.options.DashOffset, style.options.Dashes = scaleDashPattern(style.options.DashOffset, style.options.Dashes, scale)
	} else if len(style.options.Dashes) > 0 {
		style.options.Dashes = slices.Clone(style.options.Dashes)
	}
	style.options.Width = c.renderer.deviceLineWidth(style.options.Width)
	return style
}

// pathObject 编译填充、描边和虚线路径
// 入参: object 路径对象, state 继承状态
// 返回: error 路径或画刷错误
func (c *semanticCompiler) pathObject(object PathObject, state RenderState) error {
	if object.Visible != nil && !*object.Visible {
		return nil
	}
	shouldFill := object.Fill != nil && *object.Fill
	shouldStroke := object.Stroke == nil || *object.Stroke
	if !shouldFill && !shouldStroke {
		return nil
	}
	objAlpha := fillAlphaByte(object.Alpha)
	if !c.measure && objAlpha == 0 {
		return nil
	}
	matrix, linear := renderObjectMatrix(object.Boundary, NewMatrix(object.CTM), state)
	var clip *GeometryPath
	var patternClip *GeometryPath
	var gfxLayers []gfxClipLayer
	if c.gfxRec != nil && !c.measure {
		layers, clipBounds, hasClipBounds, clippedOut, clipErr := c.resolveGfxClipStack(object.Clips, object.Boundary, NewMatrix(object.CTM), state)
		if clipErr != nil {
			return clipErr
		}
		if clippedOut {
			return nil
		}
		gfxLayers = layers
		if len(layers) > 0 && hasClipBounds {
			rect := geometryRectangle(clipBounds)
			patternClip = &rect
		}
	} else {
		var clipErr error
		clip, clipErr = c.renderer.objectGeometryClip(object.Clips, object.Boundary, NewMatrix(object.CTM), state)
		if clipErr != nil {
			return clipErr
		}
	}
	useGroup := !c.measure && shouldFill && shouldStroke && objAlpha < 255
	styleObj := object
	if useGroup {
		styleObj.Alpha = nil
	}
	style := c.objectStyle(styleObj, state.Defaults, linear)
	shading, _ := renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
	var fillPaint Paint
	var err error
	if shouldFill {
		fillPaint, err = c.renderer.ResolvePaint(style.fill)
		if err != nil {
			return err
		}
	}
	var strokePaint Paint
	if shouldStroke {
		strokePaint = Paint{Kind: PaintSolid, Color: color.RGBA{A: fillAlphaByte(styleObj.Alpha)}}
		if style.stroke != nil {
			strokePaint, err = c.renderer.ResolvePaint(style.stroke)
			if err != nil {
				return err
			}
		}
	}
	if useGroup && (!paintVisible(fillPaint) || !paintVisible(strokePaint)) {
		useGroup = false
		style = c.objectStyle(object, state.Defaults, linear)
		if shouldFill {
			fillPaint, err = c.renderer.ResolvePaint(style.fill)
			if err != nil {
				return err
			}
		}
		if shouldStroke {
			strokePaint = Paint{Kind: PaintSolid, Color: color.RGBA{A: objAlpha}}
			if style.stroke != nil {
				strokePaint, err = c.renderer.ResolvePaint(style.stroke)
				if err != nil {
					return err
				}
			}
		}
	}
	fillVis := shouldFill && paintVisible(fillPaint)
	strokeVis := shouldStroke && paintVisible(strokePaint)
	if !c.measure && !fillVis && !strokeVis {
		return nil
	}
	if c.gfxRec != nil && !c.measure && isDefaultGeometryBackend(c.geometry) && strings.IndexByte(object.AbbreviatedData, 'A') < 0 {
		if (!fillVis || fillPaint.Kind == PaintSolid) && (!strokeVis || (strokePaint.Kind == PaintSolid && matrixIsSimilarity(linear))) {
			b := gfxPathBuilderPool.Get().(*gfxgo.PathBuilder)
			var directStroke *StrokeOptions
			if len(gfxLayers) > 0 && strokeVis && finite(style.options.Width) && style.options.Width > 0 {
				directStroke = &style.options
			}
			pb, hasPB, empty, okDirect, directErr := abbreviatedDataToGfxBuilder(b, object.AbbreviatedData, matrix, false, directStroke)
			if directErr != nil {
				b.Reset()
				gfxPathBuilderPool.Put(b)
				return directErr
			}
			if okDirect {
				if empty {
					b.Reset()
					gfxPathBuilderPool.Put(b)
					return nil
				}
				if strokeVis {
					if err := validateStrokeOptions(style.options); err != nil {
						b.Reset()
						gfxPathBuilderPool.Put(b)
						return err
					}
				}
				if len(gfxLayers) > 0 {
					var targetBounds *Box
					if hasPB && finite(pb.X) && finite(pb.Y) && finite(pb.W) && finite(pb.H) {
						targetBounds = &pb
					}
					pushed := c.pushGfxClipStack(gfxLayers, targetBounds)
					defer c.popGfxClipStack(pushed)
				}
				if useGroup {
					c.BeginTransparencyGroup(objAlpha)
					defer c.EndTransparencyGroup()
				}
				c.gfxRec.SetMatrix(c.gfxPxScale)
				if fillVis {
					rule := gfxgo.FillNonZero
					if object.Rule == "Even-Odd" {
						rule = gfxgo.FillEvenOdd
					}
					c.gfxRec.FillBuilder(b, rule, gfxgo.Solid(gfxgo.FromPremulRGBA(fillPaint.Color)))
				}
				if strokeVis {
					st := gfxStrokeStyleFromOptions(style.options)
					if st.Tolerance <= 0 {
						st.Tolerance = max(0.002, 0.25/c.gfxScale)
					}
					c.gfxRec.StrokeBuilder(b, st, gfxgo.Solid(gfxgo.FromPremulRGBA(strokePaint.Color)))
				}
				b.Reset()
				gfxPathBuilderPool.Put(b)
				return nil
			}
			b.Reset()
			gfxPathBuilderPool.Put(b)
		}
	}
	local := object
	local.Boundary = "0 0 1 1"
	local.CTM = ""
	localPath, err := c.geometry.Path(local)
	if err != nil {
		return err
	}
	path, err := c.geometry.Transform(localPath, matrix)
	if err != nil {
		return err
	}
	if len(gfxLayers) > 0 {
		var targetBounds *Box
		var bounds Box
		hasBounds, boundsOK := false, true
		if shouldFill && paintVisible(fillPaint) {
			if pb, bErr := path.Bounds(); bErr == nil {
				bounds, hasBounds = pb, true
			} else {
				boundsOK = false
			}
		}
		if boundsOK && shouldStroke && paintVisible(strokePaint) && len(localPath) > 0 {
			if matrixIsSimilarity(linear) {
				if sb, ok := strokePathConservativeBounds(path, style.options); ok {
					if hasBounds {
						bounds = richUnion(bounds, sb)
					} else {
						bounds, hasBounds = sb, true
					}
				} else {
					boundsOK = false
				}
			} else {
				boundsOK = false
			}
		}
		if boundsOK && hasBounds {
			targetBounds = &bounds
		}
		pushed := c.pushGfxClipStack(gfxLayers, targetBounds)
		defer c.popGfxClipStack(pushed)
	}
	if useGroup {
		c.BeginTransparencyGroup(objAlpha)
		defer c.EndTransparencyGroup()
	}
	if shouldFill {
		fillClip := clip
		if fillClip == nil && fillPaint.Kind == PaintPattern {
			fillClip = patternClip
		}
		if err := c.fill(path, fillPaint, object.Rule == "Even-Odd", fillClip, shading, shading); err != nil {
			return err
		}
	}
	if shouldStroke {
		strokeClip := clip
		if strokeClip == nil && strokePaint.Kind == PaintPattern {
			strokeClip = patternClip
		}
		if !matrixIsSimilarity(linear) && len(localPath) > 0 && paintVisible(strokePaint) {
			outline, err := c.geometry.Stroke(localPath, style.localOptions)
			if err != nil {
				return err
			}
			outline, err = c.geometry.Transform(outline, matrix)
			if err != nil {
				return err
			}
			return c.fill(outline, strokePaint, false, strokeClip, shading, shading)
		}
		return c.stroke(path, strokePaint, style.options, strokeClip, shading, shading)
	}
	return nil
}

// textObject 共用字形定位处理绘制、原文提取和轮廓
// 入参: object 文字对象, state 继承状态
// 返回: error 字体或几何错误
func (c *semanticCompiler) textObject(object TextObject, state RenderState) error {
	if state.Hidden || object.Visible != nil && !*object.Visible {
		return nil
	}
	shouldFill := object.Fill == nil || *object.Fill
	shouldStroke := object.Stroke != nil && *object.Stroke
	needText := !c.pattern && (c.textOnly || c.renderer.OnPageText != nil)
	if !shouldFill && !shouldStroke && !needText {
		return nil
	}
	useNativeClip := c.gfxRec != nil && !c.measure && !c.textOnly && !needText && (object.Clips != nil || state.Clip != nil)
	var nativePatternClip *GeometryPath
	if useNativeClip {
		layers, clipBounds, hasClipBounds, clippedOut, clipErr := c.resolveGfxClipStack(object.Clips, object.Boundary, NewMatrix(object.CTM), state)
		if clipErr != nil {
			return clipErr
		}
		if clippedOut {
			return nil
		}
		if len(layers) > 0 {
			pushed := c.pushGfxClipStack(layers, nil)
			defer c.popGfxClipStack(pushed)
			if hasClipBounds {
				rect := geometryRectangle(clipBounds)
				nativePatternClip = &rect
			}
		}
		object.Clips = nil
		state.Clip = nil
	}
	if c.gfxRec != nil && !c.measure && !c.textOnly {
		objAlpha := fillAlphaByte(object.Alpha)
		if objAlpha == 0 && !needText {
			return nil
		}
		if objAlpha > 0 {
			_, linear := renderObjectMatrix(object.Boundary, NewMatrix(object.CTM), state)
			useGroup := shouldFill && shouldStroke && objAlpha < 255
			styleObj := object.pathStyle()
			if useGroup {
				styleObj.Alpha = nil
			}
			style := c.objectStyle(styleObj, state.Defaults, linear)
			shading, _ := renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
			fill := Paint{Kind: PaintSolid, Color: color.RGBA{A: fillAlphaByte(styleObj.Alpha)}}
			if style.fill != nil {
				var err error
				fill, err = c.renderer.ResolvePaint(style.fill)
				if err != nil {
					return err
				}
			}
			var stroke Paint
			if shouldStroke {
				var err error
				stroke, err = c.renderer.ResolvePaint(style.stroke)
				if err != nil {
					return err
				}
			}
			if useGroup && (!paintVisible(fill) || !paintVisible(stroke)) {
				useGroup = false
				style = c.objectStyle(object.pathStyle(), state.Defaults, linear)
				fill = Paint{Kind: PaintSolid, Color: color.RGBA{A: objAlpha}}
				if style.fill != nil {
					var err error
					fill, err = c.renderer.ResolvePaint(style.fill)
					if err != nil {
						return err
					}
				}
				if shouldStroke {
					var err error
					stroke, err = c.renderer.ResolvePaint(style.stroke)
					if err != nil {
						return err
					}
				}
			}
			fillVis := shouldFill && paintVisible(fill)
			strokeVis := shouldStroke && paintVisible(stroke)
			nonUniform := strokeVis && !matrixIsSimilarity(linear)
			if !fillVis && !strokeVis && !needText {
				return nil
			}
			if (!fillVis || fill.Kind != PaintPattern) && (!strokeVis || (stroke.Kind != PaintPattern && !nonUniform)) {
				directRun, ok, err := c.renderer.prepareDirectGlyphRun(object, state, needText)
				if err != nil {
					return err
				}
				if ok {
					if needText && directRun.textRun.Text != "" {
						c.text.Runs = append(c.text.Runs, directRun.textRun)
					}
					if len(directRun.run.Glyphs) == 0 || (!fillVis && !strokeVis) {
						return nil
					}
					var fillGfxPaint, strokeGfxPaint gfxgo.Paint
					if fillVis {
						fillGfxPaint, err = semanticPaintToGfx(fill, shading)
						if err != nil {
							return err
						}
					}
					if strokeVis {
						if err := validateStrokeOptions(style.options); err != nil {
							return err
						}
						strokeGfxPaint, err = semanticPaintToGfx(stroke, shading)
						if err != nil {
							return err
						}
					}
					var clipPath gfxgo.Path
					if !useNativeClip {
						if directRun.hasClipRect {
							clipPath = rectGfxPath(gfxgo.RectXYWH(directRun.clipRect.X, directRun.clipRect.Y, directRun.clipRect.W, directRun.clipRect.H))
						} else if directRun.clip != nil && len(*directRun.clip) > 0 {
							clipPath, err = geometryPathToGfxPath(c.geometry, *directRun.clip)
							if err != nil {
								return err
							}
							if clipPath.Empty() {
								return nil
							}
						}
					}
					if useGroup {
						c.BeginTransparencyGroup(objAlpha)
						defer c.EndTransparencyGroup()
					}
					c.gfxRec.SetMatrix(c.gfxPxScale)
					if !clipPath.Empty() {
						c.gfxRec.PushClip(clipPath, gfxgo.FillNonZero)
					}
					if fillVis {
						c.gfxRec.DrawGlyphRun(directRun.run, fillGfxPaint)
					}
					if strokeVis {
						st := gfxStrokeStyleFromOptions(style.options)
						if st.Tolerance <= 0 {
							st.Tolerance = max(0.002, 0.25/c.gfxScale)
						}
						for _, g := range directRun.run.Glyphs {
							emPath, okOutline := directRun.run.Outline(g.GID)
							if !okOutline || emPath.Empty() {
								continue
							}
							gm := gfxgo.Translate(g.X, g.Y).Mul(directRun.run.FontMatrix)
							c.gfxRec.Stroke(emPath.Transform(gm), st, strokeGfxPaint)
						}
					}
					if !clipPath.Empty() {
						c.gfxRec.PopClip()
					}
					return nil
				}
			}
		}
	}
	mode := textPosGlyphsOnly
	if c.textOnly && c.renderer.textContentOnly {
		mode = textPosContentOnly
	} else if c.textOnly || (c.measure && !c.contours) || (!c.measure && needText && fillAlphaByte(object.Alpha) == 0) {
		mode = textPosMetricsOnly
	} else if c.measure || needText {
		mode = textPosFull
	}
	positioned, err := c.renderer.positionText(object, state, mode)
	if err != nil {
		return err
	}
	if positioned.Clip != nil && len(*positioned.Clip) == 0 {
		return nil
	}
	if useNativeClip {
		positioned.Clip = nil
	}
	if needText && positioned.Run.Text != "" {
		c.text.Runs = append(c.text.Runs, positioned.Run)
	}
	if c.textOnly || !shouldFill && !shouldStroke {
		return nil
	}
	if c.measure && !c.contours {
		for _, box := range positioned.Run.Boxes {
			c.measurement.Bounds = unionTextBox(c.measurement.Bounds, box)
		}
		return nil
	}
	objAlpha := fillAlphaByte(object.Alpha)
	if !c.measure && objAlpha == 0 {
		return nil
	}
	_, linear := renderObjectMatrix(object.Boundary, NewMatrix(object.CTM), state)
	useGroup := !c.measure && shouldFill && shouldStroke && objAlpha < 255 && len(positioned.Glyphs) > 0
	styleObj := object.pathStyle()
	if useGroup {
		styleObj.Alpha = nil
	}
	style := c.objectStyle(styleObj, state.Defaults, linear)
	shading, _ := renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
	fill := Paint{Kind: PaintSolid, Color: color.RGBA{A: fillAlphaByte(styleObj.Alpha)}}
	if style.fill != nil {
		fill, err = c.renderer.ResolvePaint(style.fill)
		if err != nil {
			return err
		}
	}
	var stroke Paint
	if shouldStroke {
		stroke, err = c.renderer.ResolvePaint(style.stroke)
		if err != nil {
			return err
		}
	}
	if useGroup && (!paintVisible(fill) || !paintVisible(stroke)) {
		useGroup = false
		style = c.objectStyle(object.pathStyle(), state.Defaults, linear)
		fill = Paint{Kind: PaintSolid, Color: color.RGBA{A: objAlpha}}
		if style.fill != nil {
			fill, err = c.renderer.ResolvePaint(style.fill)
			if err != nil {
				return err
			}
		}
		if shouldStroke {
			stroke, err = c.renderer.ResolvePaint(style.stroke)
			if err != nil {
				return err
			}
		}
	}
	if useGroup {
		c.BeginTransparencyGroup(objAlpha)
		defer c.EndTransparencyGroup()
	}
	nonUniform := shouldStroke && !matrixIsSimilarity(linear)
	var invLinear Matrix
	if nonUniform {
		var ok bool
		invLinear, ok = linear.Invert()
		if !ok {
			nonUniform = false
		}
	}
	for _, glyph := range positioned.Glyphs {
		if shouldFill {
			fillClip := positioned.Clip
			if fillClip == nil && fill.Kind == PaintPattern {
				fillClip = nativePatternClip
			}
			if err := c.fill(glyph.Path, fill, false, fillClip, shading, shading); err != nil {
				return err
			}
		}
		if shouldStroke && len(glyph.Path) > 0 {
			strokeClip := positioned.Clip
			if strokeClip == nil && stroke.Kind == PaintPattern {
				strokeClip = nativePatternClip
			}
			if nonUniform && paintVisible(stroke) {
				localGlyph, err := c.geometry.Transform(glyph.Path, invLinear)
				if err != nil {
					return err
				}
				outline, err := c.geometry.Stroke(localGlyph, style.localOptions)
				if err != nil {
					return err
				}
				outline, err = c.geometry.Transform(outline, linear)
				if err != nil {
					return err
				}
				if err := c.fill(outline, stroke, false, strokeClip, shading, shading); err != nil {
					return err
				}
				continue
			}
			if err := c.stroke(glyph.Path, stroke, style.options, strokeClip, shading, shading); err != nil {
				return err
			}
		}
	}
	return nil
}

// fillPattern 在对象裁剪区域内展开底纹，保留单元反射和继承样式
// 入参: clip 绘制区域, pattern 底纹, object 对象原点矩阵
// 返回: error 编译错误
func (c *semanticCompiler) fillPattern(clip GeometryPath, pattern *PatternPaint, object Matrix) error {
	xstep, ystep := pattern.XStep, pattern.YStep
	if xstep <= 0 {
		xstep = pattern.Width
	}
	if ystep <= 0 {
		ystep = pattern.Height
	}
	if xstep <= 0 || ystep <= 0 {
		return fmt.Errorf("invalid pattern cell size")
	}
	matrix := NewMatrix(pattern.CTM)
	if pattern.RelativeTo != "Page" {
		matrix = object.Multiply(matrix)
	} else if c.patternPage != nil {
		matrix = c.patternPage.Multiply(matrix)
	}
	inverse, ok := matrix.Invert()
	if !ok {
		return fmt.Errorf("invalid pattern transform")
	}
	if pattern.Width <= 0 || pattern.Height <= 0 || pattern.CellContent.empty() {
		return nil
	}
	box, err := c.geometry.Bounds(clip)
	if err != nil {
		return err
	}
	box = inverse.TransformBox(box)
	segments, err := c.segments(clip)
	if err != nil {
		return err
	}
	startXF := math.Floor((box.X-pattern.Width)/xstep) - 1
	endXF := math.Ceil((box.X+box.W)/xstep) + 1
	startYF := math.Floor((box.Y-pattern.Height)/ystep) - 1
	endYF := math.Ceil((box.Y+box.H)/ystep) + 1
	if !patternTileBoundsValid(startXF, endXF, startYF, endYF) {
		return fmt.Errorf("invalid pattern bounds")
	}
	countX, countY := endXF-startXF+1, endYF-startYF+1
	if countX <= 0 || countY <= 0 {
		return nil
	}
	if !finite(countX * countY) {
		return fmt.Errorf("invalid pattern bounds")
	}
	patternAlpha := fillAlphaByte(pattern.Alpha)
	if patternAlpha == 0 {
		return nil
	}
	objectCount := 0
	for range pattern.CellContent.objects() {
		objectCount++
		if objectCount > 1 {
			break
		}
	}
	useGroup := patternAlpha < 255 && (objectCount > 1 || (countX > 1 && xstep < pattern.Width) || (countY > 1 && ystep < pattern.Height))
	if useGroup {
		c.page.Commands = append(c.page.Commands, RasterCommand{Group: RasterGroupBegin, GroupAlpha: patternAlpha})
	}
	for x, end := int(startXF), int(endXF); x <= end; x++ {
		for y, end := int(startYF), int(endYF); y <= end; y++ {
			if c.renderer.pageContext != nil {
				if err := c.renderer.pageContext.Err(); err != nil {
					return err
				}
			}
			tile := matrix.Multiply(TranslationMatrix(float64(x)*xstep, float64(y)*ystep))
			if x%2 != 0 && (pattern.ReflectMethod == "Column" || pattern.ReflectMethod == "RowAndColumn") {
				tile = tile.Multiply(Matrix{a: -1, d: 1, e: pattern.Width})
			}
			if y%2 != 0 && (pattern.ReflectMethod == "Row" || pattern.ReflectMethod == "RowAndColumn") {
				tile = tile.Multiply(Matrix{a: 1, d: -1, f: pattern.Height})
			}
			commands, err := c.patternCell(pattern, tile, useGroup)
			if err != nil {
				return err
			}
			if err := c.appendClippedCommands(commands, clip, segments); err != nil {
				return err
			}
		}
	}
	if useGroup {
		c.page.Commands = append(c.page.Commands, RasterCommand{Group: RasterGroupEnd})
	}
	return nil
}

// shadingClip 按渐变延伸规则裁剪绘制与选区，避免只在采样时隐藏区间外像素
// 入参: path 页面路径, paint 渐变画刷, matrix 渐变父矩阵
// 返回: GeometryPath 可见路径, error 几何错误
func (c *semanticCompiler) shadingClip(path GeometryPath, paint Paint, matrix Matrix) (GeometryPath, error) {
	gradient, view := semanticGradient(paint, matrix)
	spread := gradient.Spread
	if gradient.Kind == RasterRadial && math.Hypot(gradient.End.X-gradient.Start.X, gradient.End.Y-gradient.Start.Y) >= math.Abs(gradient.R1-gradient.R0) {
		return path, nil
	}
	if spread == nil || spread.Extend == 3 {
		return path, nil
	}
	inverse, ok := view.Invert()
	if !ok {
		return nil, nil
	}
	local, err := c.geometry.Transform(path, inverse)
	if err != nil {
		return nil, err
	}
	if gradient.Kind == RasterLinear {
		dx, dy := gradient.End.X-gradient.Start.X, gradient.End.Y-gradient.Start.Y
		axis := Matrix{a: dx, b: dy, c: -dy, d: dx, e: gradient.Start.X, f: gradient.Start.Y}
		inv, ok := axis.Invert()
		if !ok {
			return nil, nil
		}
		box, err := c.geometry.Bounds(local)
		if err != nil {
			return nil, err
		}
		box = inv.TransformBox(box)
		end := box.X + box.W
		if spread.Extend&1 == 0 {
			box.X = math.Max(box.X, 0)
		}
		if spread.Extend&2 == 0 {
			end = math.Min(end, 1)
		}
		box.W = end - box.X
		if box.W <= 0 {
			return nil, nil
		}
		clip, err := c.geometry.Transform(geometryRectangle(box), axis)
		if err != nil {
			return nil, err
		}
		local, err = c.geometry.Combine(local, clip, GeometryIntersect)
		if err != nil {
			return nil, err
		}
	} else {
		inner, outer, r0, r1, extend := gradient.Start, gradient.End, gradient.R0, gradient.R1, spread.Extend
		if r1 < r0 {
			inner, outer, r0, r1 = outer, inner, r1, r0
			extend = (extend&1)<<1 | (extend&2)>>1
		}
		if extend&2 == 0 {
			local, err = c.geometry.Combine(local, geometryCircle(outer, r1), GeometryIntersect)
			if err != nil {
				return nil, err
			}
		}
		if extend&1 == 0 && r0 > 0 {
			local, err = c.geometry.Combine(local, geometryCircle(inner, r0), GeometrySubtract)
			if err != nil {
				return nil, err
			}
		}
	}
	return c.geometry.Transform(local, view)
}

// resolveGfxClipStack 为gfxgo直录后端将父裁剪、对象边界与多层显式Clips拆解为原生裁剪栈，免去跨层平面布尔求交
// 入参: clips 对象显式裁剪, boundary 对象边界, local 对象局部矩阵, state 继承状态
// 返回: []gfxClipLayer 待压栈裁剪层, Box 已知裁剪包围盒交集, bool 是否存在有效包围盒, bool 是否已完全裁空, error 路径或嵌套深度错误
func (c *semanticCompiler) resolveGfxClipStack(clips *Clips, boundary string, local Matrix, state RenderState) ([]gfxClipLayer, Box, bool, bool, error) {
	var hasRect bool
	var rectBox Box
	var hasBounds bool
	var clipBounds Box
	var nonRect []gfxClipLayer
	intersectBounds := func(b Box) bool {
		if !hasBounds {
			clipBounds = b
			hasBounds = true
			return b.W > 0 && b.H > 0
		}
		x0 := max(clipBounds.X, b.X)
		y0 := max(clipBounds.Y, b.Y)
		x1 := min(clipBounds.X+clipBounds.W, b.X+b.W)
		y1 := min(clipBounds.Y+clipBounds.H, b.Y+b.H)
		if x1 <= x0 || y1 <= y0 {
			return false
		}
		clipBounds = Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
		return true
	}
	addGeomPath := func(gp GeometryPath, rule gfxgo.FillRule) (bool, error) {
		if len(gp) == 0 {
			return true, nil
		}
		if rule == gfxgo.FillNonZero {
			if rb, ok := geometryRectangleBounds(gp); ok {
				if rb.W <= 0 || rb.H <= 0 {
					return true, nil
				}
				if !hasRect {
					rectBox = rb
					hasRect = true
				} else {
					x0 := max(rectBox.X, rb.X)
					y0 := max(rectBox.Y, rb.Y)
					x1 := min(rectBox.X+rectBox.W, rb.X+rb.W)
					y1 := min(rectBox.Y+rectBox.H, rb.Y+rb.H)
					if x1 <= x0 || y1 <= y0 {
						return true, nil
					}
					rectBox = Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
				}
				if !intersectBounds(rb) {
					return true, nil
				}
				return false, nil
			}
		}
		p, err := geometryPathToGfxPath(c.geometry, gp)
		if err != nil {
			return false, err
		}
		if p.Empty() {
			return true, nil
		}
		pb := p.Bounds()
		if !intersectBounds(Box{X: pb.Min.X, Y: pb.Min.Y, W: pb.Width(), H: pb.Height()}) {
			return true, nil
		}
		nonRect = append(nonRect, gfxClipLayer{path: p, rule: rule})
		return false, nil
	}
	if state.Clip != nil {
		if err := state.Clip.validate(); err != nil {
			return nil, Box{}, false, false, err
		}
		if empty, err := addGeomPath(*state.Clip, gfxgo.FillNonZero); err != nil || empty {
			return nil, Box{}, false, empty, err
		}
	}
	if boundary != "" {
		box, err := ParseBox(boundary)
		if err != nil {
			return nil, Box{}, false, false, err
		}
		if box.W <= 0 || box.H <= 0 {
			return nil, Box{}, false, true, nil
		}
		bmat, _ := renderObjectMatrix(boundary, IdentityMatrix(), state)
		if isDefaultGeometryBackend(c.geometry) {
			x0, y0 := bmat.Transform(0, 0)
			x1, y1 := bmat.Transform(box.W, 0)
			x2, y2 := bmat.Transform(box.W, box.H)
			x3, y3 := bmat.Transform(0, box.H)
			if !finite(x0) || !finite(y0) || !finite(x1) || !finite(y1) || !finite(x2) || !finite(y2) || !finite(x3) || !finite(y3) {
				return nil, Box{}, false, false, fmt.Errorf("non-finite geometry coordinate")
			}
			minX := min(min(x0, x1), min(x2, x3))
			minY := min(min(y0, y1), min(y2, y3))
			maxX := max(max(x0, x1), max(x2, x3))
			maxY := max(max(y0, y1), max(y2, y3))
			if (bmat.b == 0 && bmat.c == 0) || (bmat.a == 0 && bmat.d == 0) {
				rb := Box{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}
				if rb.W <= 0 || rb.H <= 0 {
					return nil, Box{}, false, true, nil
				}
				if !hasRect {
					rectBox = rb
					hasRect = true
				} else {
					rx0 := max(rectBox.X, rb.X)
					ry0 := max(rectBox.Y, rb.Y)
					rx1 := min(rectBox.X+rectBox.W, rb.X+rb.W)
					ry1 := min(rectBox.Y+rectBox.H, rb.Y+rb.H)
					if rx1 <= rx0 || ry1 <= ry0 {
						return nil, Box{}, false, true, nil
					}
					rectBox = Box{X: rx0, Y: ry0, W: rx1 - rx0, H: ry1 - ry0}
				}
				if !intersectBounds(rb) {
					return nil, Box{}, false, true, nil
				}
			} else {
				if !intersectBounds(Box{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}) {
					return nil, Box{}, false, true, nil
				}
				b := gfxPathBuilderPool.Get().(*gfxgo.PathBuilder)
				b.MoveTo(gfxgo.Pt(x0, y0))
				b.LineTo(gfxgo.Pt(x1, y1))
				b.LineTo(gfxgo.Pt(x2, y2))
				b.LineTo(gfxgo.Pt(x3, y3))
				b.Close()
				p := b.Build()
				b.Reset()
				gfxPathBuilderPool.Put(b)
				nonRect = append(nonRect, gfxClipLayer{path: p, rule: gfxgo.FillNonZero})
			}
		} else {
			rectPath, err := c.geometry.Transform(geometryRectangle(Box{W: box.W, H: box.H}), bmat)
			if err != nil {
				return nil, Box{}, false, false, err
			}
			if empty, err := addGeomPath(rectPath, gfxgo.FillNonZero); err != nil || empty {
				return nil, Box{}, false, empty, err
			}
		}
	}
	if clips != nil {
		if c.renderer.clipDepth >= maxClipDepth {
			return nil, Box{}, false, false, fmt.Errorf("clip nesting depth exceeds limit %d", maxClipDepth)
		}
		c.renderer.clipDepth++
		defer func() {
			c.renderer.clipDepth--
		}()
		clipMat, _ := renderObjectMatrix(boundary, local, state)
		if !clips.usesObjectMatrix() {
			clipMat, _ = renderObjectMatrix(boundary, IdentityMatrix(), state)
		}
		for _, clip := range clips.Clip {
			var singleArea *ClipArea
			var singlePath *PathObject
			canDirect := true
			for ai := range clip.Area {
				area := &clip.Area[ai]
				if len(area.Text) > 0 {
					canDirect = false
					break
				}
				for pi := range area.Path {
					po := &area.Path[pi]
					if po.Visible != nil && !*po.Visible {
						continue
					}
					if singlePath != nil || (po.Stroke != nil && *po.Stroke) {
						canDirect = false
						break
					}
					singleArea = area
					singlePath = po
				}
				if !canDirect {
					break
				}
			}
			if canDirect {
				if singlePath == nil {
					return nil, Box{}, false, true, nil
				}
				areaCTM := clipMat.Multiply(NewMatrix(singleArea.CTM))
				pBox, _ := ParseBox(singlePath.Boundary)
				pLocal := NewMatrix(singlePath.CTM)
				m := areaCTM.Multiply(TranslationMatrix(pBox.X, pBox.Y)).Multiply(pLocal)
				rule := gfxgo.FillNonZero
				if singlePath.Rule == "Even-Odd" {
					rule = gfxgo.FillEvenOdd
				}
				if isDefaultGeometryBackend(c.geometry) && strings.IndexByte(singlePath.AbbreviatedData, 'A') < 0 {
					gp, okDirect, directErr := abbreviatedDataToGfxPath(singlePath.AbbreviatedData, m, true)
					if directErr != nil {
						return nil, Box{}, false, false, directErr
					}
					if okDirect {
						if gp.Empty() {
							return nil, Box{}, false, true, nil
						}
						pb := gp.Bounds()
						if !intersectBounds(Box{X: pb.Min.X, Y: pb.Min.Y, W: pb.Width(), H: pb.Height()}) {
							return nil, Box{}, false, true, nil
						}
						nonRect = append(nonRect, gfxClipLayer{path: gp, rule: rule})
					} else {
						raw, err := ParseGeometryPath(singlePath.AbbreviatedData)
						if err != nil {
							return nil, Box{}, false, false, err
						}
						if len(raw) == 0 {
							return nil, Box{}, false, true, nil
						}
						transformed, err := c.geometry.Transform(geometryClose(raw), m)
						if err != nil {
							return nil, Box{}, false, false, err
						}
						if empty, err := addGeomPath(transformed, rule); err != nil || empty {
							return nil, Box{}, false, empty, err
						}
					}
				} else {
					raw, err := ParseGeometryPath(singlePath.AbbreviatedData)
					if err != nil {
						return nil, Box{}, false, false, err
					}
					if len(raw) == 0 {
						return nil, Box{}, false, true, nil
					}
					transformed, err := c.geometry.Transform(geometryClose(raw), m)
					if err != nil {
						return nil, Box{}, false, false, err
					}
					if empty, err := addGeomPath(transformed, rule); err != nil || empty {
						return nil, Box{}, false, empty, err
					}
				}
				if singlePath.Boundary != "" || singlePath.Clips != nil {
					subLayers, _, _, subEmpty, subErr := c.resolveGfxClipStack(singlePath.Clips, singlePath.Boundary, pLocal, RenderState{Parent: &areaCTM, BoundaryInCTM: true})
					if subErr != nil {
						return nil, Box{}, false, false, subErr
					}
					if subEmpty {
						return nil, Box{}, false, true, nil
					}
					for _, sl := range subLayers {
						if sl.isRect {
							if !hasRect {
								rectBox = sl.rect
								hasRect = true
							} else {
								x0 := max(rectBox.X, sl.rect.X)
								y0 := max(rectBox.Y, sl.rect.Y)
								x1 := min(rectBox.X+rectBox.W, sl.rect.X+sl.rect.W)
								y1 := min(rectBox.Y+rectBox.H, sl.rect.Y+sl.rect.H)
								if x1 <= x0 || y1 <= y0 {
									return nil, Box{}, false, true, nil
								}
								rectBox = Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
							}
							if !intersectBounds(sl.rect) {
								return nil, Box{}, false, true, nil
							}
							continue
						}
						pb := sl.path.Bounds()
						if !intersectBounds(Box{X: pb.Min.X, Y: pb.Min.Y, W: pb.Width(), H: pb.Height()}) {
							return nil, Box{}, false, true, nil
						}
						nonRect = append(nonRect, sl)
					}
				}
				continue
			}
			unionClip, err := c.geometry.Clip(c.renderer, &Clips{Clip: []Clip{clip}}, clipMat, nil)
			if err != nil {
				return nil, Box{}, false, false, err
			}
			if unionClip == nil || len(*unionClip) == 0 {
				return nil, Box{}, false, true, nil
			}
			if empty, err := addGeomPath(*unionClip, gfxgo.FillNonZero); err != nil || empty {
				return nil, Box{}, false, empty, err
			}
		}
	}
	layers := make([]gfxClipLayer, 0, len(nonRect)+1)
	if hasRect {
		layers = append(layers, gfxClipLayer{rule: gfxgo.FillNonZero, isRect: true, rect: rectBox})
	}
	layers = append(layers, nonRect...)
	return layers, clipBounds, hasBounds, false, nil
}

// pushGfxClipStack 将原生裁剪层压入gfxgo.Recorder裁剪栈，按可选目标外接矩形跳过冗余全包含矩形层并延迟构造矩形路径
// 入参: layers 裁剪层列表, targetBounds 可选目标图元外接矩形
// 返回: int 实际压栈层数
func (c *semanticCompiler) pushGfxClipStack(layers []gfxClipLayer, targetBounds *Box) int {
	pushed := 0
	const clipEps = 1e-5
	for _, layer := range layers {
		if targetBounds != nil && layer.isRect &&
			layer.rect.X <= targetBounds.X+clipEps &&
			layer.rect.Y <= targetBounds.Y+clipEps &&
			targetBounds.X+targetBounds.W <= layer.rect.X+layer.rect.W+clipEps &&
			targetBounds.Y+targetBounds.H <= layer.rect.Y+layer.rect.H+clipEps {
			continue
		}
		if pushed == 0 {
			c.gfxRec.SetMatrix(c.gfxPxScale)
		}
		clipPath := layer.path
		if layer.isRect && clipPath.Empty() {
			clipPath = rectGfxPath(gfxgo.RectXYWH(layer.rect.X, layer.rect.Y, layer.rect.W, layer.rect.H))
		}
		c.gfxRec.PushClip(clipPath, layer.rule)
		pushed++
	}
	return pushed
}

// popGfxClipStack 成对弹出指定层数的gfxgo.Recorder裁剪栈
// 入参: count 已压栈层数
func (c *semanticCompiler) popGfxClipStack(count int) {
	for range count {
		c.gfxRec.PopClip()
	}
}

// DrawStamp 保留签章图片和嵌套OFD的绘制顺序，不混入正文搜索
// 入参: stamp 印章
// 返回: error 印章解析或编译错误
func (c *semanticCompiler) DrawStamp(stamp Stamp) error {
	return c.sharedStamp(stamp, (*semanticCompiler).drawStampContent)
}

// imageObject 共用图片定位、裁剪和边框，边框仅受父裁剪与显式Clips限制而不受图像Boundary裁剪
// 入参: object 图片对象, state 继承状态
// 返回: error 资源或几何错误
func (c *semanticCompiler) imageObject(object ImageObject, state RenderState) error {
	if object.Visible != nil && !*object.Visible || object.Alpha != nil && *object.Alpha == 0 {
		return nil
	}
	box, _ := ParseBox(object.Boundary)
	local := NewMatrix(object.CTM)
	if object.CTM == "" {
		local = Matrix{a: box.W, d: box.H}
	}
	matrix, _ := renderObjectMatrix(object.Boundary, local, state)
	var clip *GeometryPath
	var gfxClips []gfxClipLayer
	var gfxClipEmpty bool
	var err error
	if c.gfxRec != nil && !c.measure {
		gfxClips, _, _, gfxClipEmpty, err = c.resolveGfxClipStack(object.Clips, object.Boundary, local, state)
	} else {
		clip, err = c.renderer.objectGeometryClip(object.Clips, object.Boundary, local, state)
	}
	if err != nil {
		return err
	}
	var border PathObject
	hasBorder := object.Border != nil
	if hasBorder {
		border = imageBorderObject(object, box)
		if border.LineWidth == 0 {
			hasBorder = false
		}
	}
	useGroup := !c.measure && hasBorder && object.Alpha != nil && clampColor(*object.Alpha) < 255
	imgAlpha := object.Alpha
	if useGroup {
		c.BeginTransparencyGroup(uint8(clampColor(*object.Alpha)))
		defer c.EndTransparencyGroup()
		imgAlpha = nil
		border.Alpha = nil
	}
	if c.measure {
		path, err := c.geometry.Transform(geometryRectangle(Box{W: 1, H: 1}), matrix)
		if err != nil {
			return err
		}
		path, err = clipGeometry(c.geometry, path, clip)
		if err != nil {
			return err
		}
		if err = c.addBounds(path, false); err != nil {
			return err
		}
	} else if !gfxClipEmpty {
		if c.gfxRec != nil && c.gfxState != nil && c.gfxState.surfaceCache != nil && c.renderer.reader != nil {
			if directResPath := c.renderer.resolveImageObjectPath(object); directResPath != "" {
				actualRes := c.renderer.reader.resolvePackagePath(directResPath)
				_, resOver := c.renderer.reader.files[actualRes]
				if !resOver {
					effAlpha := uint8(255)
					if imgAlpha != nil {
						effAlpha = uint8(clampColor(*imgAlpha))
					}
					transparentStamp := c.renderer.renderingStamp && c.renderer.compatibility.TransparentStampBackground
					relaxMask := c.renderer.compatibility.RelaxImageMask && object.ImageMask != ""
					maskPath := ""
					maskOK := true
					if object.ImageMask != "" {
						if resolved, ok := c.renderer.reader.resolveResPathScoped(c.renderer.pageResources, object.ImageMask); ok {
							maskPath = c.renderer.reader.resolvePackagePath(cleanPackagePath(c.renderer.reader.ResPath(resolved)))
							_, maskOver := c.renderer.reader.files[maskPath]
							if maskOver {
								maskOK = false
							}
						} else {
							maskOK = false
						}
					}
					if maskOK {
						lookupKey := actualRes
						if maskPath != "" || effAlpha != 255 || transparentStamp {
							lookupKey = actualRes + "\x00" + maskPath + "\x00" + strconv.Itoa(int(effAlpha))
							if transparentStamp {
								lookupKey += "\x00s"
							}
							if relaxMask {
								lookupKey += "\x00r"
							}
						}
						if cachedSurf, hit := c.gfxState.surfaceCache.getByPath(lookupKey); hit && cachedSurf.Width > 0 && cachedSurf.Height > 0 {
							placed := matrix.Multiply(Matrix{a: 1 / float64(cachedSurf.Width), d: 1 / float64(cachedSurf.Height)})
							c.drawGfxSurfaceWithClips(cachedSurf, image.Rect(0, 0, cachedSurf.Width, cachedSurf.Height), placed, gfxClips, object.interpolate)
							goto imageBorder
						}
					}
				}
			}
		}
		img, effectKey, hasEffectKey, err := c.renderer.imageObjectWithEffects(object, imgAlpha)
		if err != nil {
			return err
		}
		resPath := ""
		if hasEffectKey {
			resPath = effectKey.resPath
			if effectKey.maskPath != "" || effectKey.alpha != 255 || effectKey.transparentStamp {
				resPath = effectKey.resPath + "\x00" + effectKey.maskPath + "\x00" + strconv.Itoa(int(effectKey.alpha))
				if effectKey.transparentStamp {
					resPath += "\x00s"
				}
				if effectKey.relaxMask {
					resPath += "\x00r"
				}
			}
		} else {
			if resolvedPath := c.renderer.resolveImageObjectPath(object); resolvedPath != "" && c.renderer.reader != nil {
				resPath = c.renderer.reader.resolvePackagePath(resolvedPath)
			}
		}
		bounds := img.Bounds()
		placed := matrix.Multiply(Matrix{a: 1 / float64(bounds.Dx()), d: 1 / float64(bounds.Dy())}).Multiply(TranslationMatrix(-float64(bounds.Min.X), -float64(bounds.Min.Y)))
		pagePrivate := c.renderer.isPageLocalImageObject(object)
		batchExport := c.gfxState != nil && c.gfxState.batchExport
		shared := c.renderer.renderingTemplate || (!batchExport && !pagePrivate && int64(bounds.Dx())*int64(bounds.Dy())*4 < sharedSmallImageThreshold)
		if c.gfxRec != nil {
			if err := c.addGfxImageWithClips(img, resPath, placed, gfxClips, object.interpolate, shared, pagePrivate); err != nil {
				return err
			}
			if c.gfxState != nil && c.gfxState.surfaceCache != nil && resPath != "" {
				if _, cached := c.gfxState.surfaceCache.getByPath(resPath); cached {
					if hasEffectKey {
						c.renderer.imageEffectCache().delete(effectKey)
					} else if _, isEnc := img.(*EncodedImage); !isEnc && c.renderer.imageCache != nil {
						c.renderer.imageCache.delete(resPath)
					}
				}
			}
		} else if err := c.addImageWithLocality(img, resPath, placed, clip, object.interpolate, shared, pagePrivate); err != nil {
			return err
		}
	}
imageBorder:
	if hasBorder {
		borderClip, err := c.renderer.imageBorderClip(object.Clips, object.Boundary, local, state)
		if err != nil {
			return err
		}
		origin, _ := renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
		border.Boundary = ""
		return c.pathObject(border, RenderState{Parent: &origin, BoundaryInCTM: true, Clip: borderClip})
	}
	return nil
}

// fillPatternGfxShared 在直录底纹前后对接跨页共享底纹子场景缓存，仅缓存不含页面局部资源依赖的只读子场景
// 入参: path 页面路径, evenOdd 是否奇偶填充规则, clip 可选页面裁剪, pattern 底纹画刷, object 对象原点矩阵
// 返回: error 编译或取消错误
func (c *semanticCompiler) fillPatternGfxShared(path GeometryPath, evenOdd bool, clip *GeometryPath, pattern *PatternPaint, object Matrix) error {
	if c.gfxPattern || c.gfxNonSRGB || len(c.renderer.pageResources) != 0 || (c.renderer.reader != nil && len(c.renderer.reader.files) > 0) || pattern == nil || pattern.Pattern == nil {
		return c.fillPatternGfx(path, evenOdd, clip, pattern, object)
	}
	xstep, ystep := pattern.XStep, pattern.YStep
	if xstep <= 0 {
		xstep = pattern.Width
	}
	if ystep <= 0 {
		ystep = pattern.Height
	}
	if xstep <= 0 || ystep <= 0 || pattern.Width <= 0 || pattern.Height <= 0 {
		return c.fillPatternGfx(path, evenOdd, clip, pattern, object)
	}
	matrix := NewMatrix(pattern.CTM)
	if pattern.RelativeTo != "Page" {
		matrix = object.Multiply(matrix)
	} else if c.patternPage != nil {
		matrix = c.patternPage.Multiply(matrix)
	}
	tileScale := max(c.gfxScale*math.Sqrt(math.Abs(matrix.a*matrix.d-matrix.b*matrix.c)), 1)
	sceneKey := gfxPatternSceneKey{
		pattern:       pattern.Pattern,
		dpi:           c.renderer.dpi,
		printing:      c.renderer.printing,
		printContents: c.renderer.printContents,
		reflect:       pattern.ReflectMethod,
		xstep:         xstep,
		ystep:         ystep,
		tileScale:     tileScale,
	}
	sharedKey := gfxSharedPatternKey{
		scene:          sceneKey,
		compat:         c.renderer.compatibility.normalized(),
		renderingStamp: c.renderer.renderingStamp,
	}
	sharedCache := c.renderer.gfxSharedPatterns()
	_, inPage := c.gfxPatterns[sceneKey]
	fromShared := false
	if !inPage {
		if cached, ok := sharedCache.get(sharedKey); ok && cached != nil {
			if c.gfxPatterns == nil {
				c.gfxPatterns = make(map[gfxPatternSceneKey]*gfxgo.Scene)
			}
			c.gfxPatterns[sceneKey] = cached
			fromShared = true
		}
	}
	if err := c.fillPatternGfx(path, evenOdd, clip, pattern, object); err != nil {
		return err
	}
	if !inPage && !fromShared {
		if built, ok := c.gfxPatterns[sceneKey]; ok && built != nil {
			sharedCache.put(sharedKey, built, estimateGfxPatternSceneCost(c.renderer, pattern, built, tileScale))
		}
	}
	return nil
}

// addImageWithLocality 保留图像资源与跨页复用标记，指导光栅层在池化临时解码与共享Surface缓存间分流
// 入参: img 图像, resPath 可选图像资源路径, matrix 像素到页面矩阵, clip 页面裁剪, interpolate 可选插值开关, shared 是否明确跨页共享, pagePrivate 是否页面私有资源
// 返回: error 裁剪转换错误
func (c *semanticCompiler) addImageWithLocality(img image.Image, resPath string, matrix Matrix, clip *GeometryPath, interpolate *bool, shared, pagePrivate bool) error {
	if clip != nil {
		if len(*clip) == 0 {
			return nil
		}
		if box, ok := geometryRectangleBounds(*clip); ok {
			bounds := img.Bounds()
			visible := matrix.TransformBox(Box{X: float64(bounds.Min.X), Y: float64(bounds.Min.Y), W: float64(bounds.Dx()), H: float64(bounds.Dy())})
			const clipEps = 1e-5
			if box.X <= visible.X+clipEps && box.Y <= visible.Y+clipEps && visible.X+visible.W <= box.X+box.W+clipEps && visible.Y+visible.H <= box.Y+box.H+clipEps {
				clip = nil
			}
		} else {
			bounds := img.Bounds()
			outline, err := geometryRectangle(Box{X: float64(bounds.Min.X), Y: float64(bounds.Min.Y), W: float64(bounds.Dx()), H: float64(bounds.Dy())}).Transform(matrix)
			if err != nil {
				return err
			}
			if geometryConvexContains(*clip, outline) {
				clip = nil
			}
		}
	}
	if c.gfxRec != nil {
		ctx := c.renderer.pageContext
		if ctx == nil {
			ctx = context.Background()
		}
		surf, bounds, err := acquireCompiledImageSurface(ctx, img, resPath, shared, pagePrivate, c.gfxState)
		if err != nil {
			return err
		}
		var clipPath gfxgo.Path
		if clip != nil && len(*clip) > 0 {
			clipPath, err = geometryPathToGfxPath(c.geometry, *clip)
			if err != nil {
				return err
			}
			if clipPath.Empty() {
				return nil
			}
		}
		pm := RasterMatrix(matrix.Values())
		for i := range pm {
			pm[i] *= c.gfxScale
		}
		pm[5] += float64(c.gfxPixelH) - c.gfxPageH*c.gfxScale
		filter := gfxgo.FilterAuto
		if baseimage.UseNearestNeighbor(bounds, [6]float64(pm), interpolate) {
			filter = gfxgo.FilterNearest
		}
		m := c.gfxPxScale.Mul(gfxgo.Affine(matrix.a, matrix.b, matrix.c, matrix.d, matrix.e, matrix.f))
		if bounds.Min.X != 0 || bounds.Min.Y != 0 {
			m = m.Mul(gfxgo.Translate(float64(bounds.Min.X), float64(bounds.Min.Y)))
		}
		surf, bounds, m, err = downsampleGfxSurfaceForDisplay(ctx, surf, bounds, m, pm, filter, c.gfxState)
		if err != nil {
			return err
		}
		if !clipPath.Empty() {
			c.gfxRec.SetMatrix(c.gfxPxScale)
			c.gfxRec.PushClip(clipPath, gfxgo.FillNonZero)
		}
		c.gfxRec.SetMatrix(m)
		c.gfxRec.DrawImage(surf, gfxgo.RectXYWH(0, 0, float64(bounds.Dx()), float64(bounds.Dy())), filter, 1)
		if !clipPath.Empty() {
			c.gfxRec.PopClip()
		}
		return nil
	}
	command := RasterCommand{Image: img, Interpolate: interpolate, Transform: RasterMatrix(matrix.Values()), imageShared: shared, imagePagePrivate: pagePrivate, imageResPath: resPath}
	if clip != nil {
		var err error
		command.Clip, err = c.segments(*clip)
		if err != nil {
			return err
		}
	}
	c.page.Commands = append(c.page.Commands, command)
	return nil
}

// drawStampContent 解释未缓存的签章内容，保持嵌套文档及裁剪语义
// 入参: stamp 印章
// 返回: error 印章解析或编译错误
func (c *semanticCompiler) drawStampContent(stamp Stamp) error {
	if c.textOnly || c.measure || len(stamp.Data) == 0 {
		return nil
	}
	ctx := c.renderer.pageContext
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if stamp.Type == "ofd" {
		var opts []ReaderOption
		if runtime := c.renderer.runtime(); runtime != nil {
			opts = append(opts, WithRuntime(runtime))
		}
		if c.renderer.compatibility.IgnorePathCase {
			opts = append(opts, WithCompatibility(CompatibilityOptions{IgnorePathCase: true}))
		}
		reader, err := NewReader(&Input{reader: bytes.NewReader(stamp.Data), size: int64(len(stamp.Data))}, opts...)
		if err != nil {
			return err
		}
		defer reader.Close()
		document, err := reader.docContext(ctx)
		if err != nil {
			return err
		}
		if !rasterPositive(stamp.Box.W) || !rasterPositive(stamp.Box.H) || stamp.Clip != nil && (!rasterPositive(stamp.Clip.W) || !rasterPositive(stamp.Clip.H)) {
			return nil
		}
		clipBox := stamp.Box
		if stamp.Clip != nil {
			x0 := max(clipBox.X, stamp.Box.X+stamp.Clip.X)
			y0 := max(clipBox.Y, stamp.Box.Y+stamp.Clip.Y)
			x1 := min(clipBox.X+clipBox.W, stamp.Box.X+stamp.Clip.X+stamp.Clip.W)
			y1 := min(clipBox.Y+clipBox.H, stamp.Box.Y+stamp.Clip.Y+stamp.Clip.H)
			clipBox = Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
		}
		var clip GeometryPath
		var segments []RasterSegment
		if rasterPositive(clipBox.W) && rasterPositive(clipBox.H) {
			clip = geometryRectangle(clipBox)
			if c.gfxRec == nil {
				segments, err = c.segments(clip)
				if err != nil {
					return err
				}
			}
		}
		renderer := c.renderer.syncChildRenderer(reader)
		renderer.transparentBackground = true
		renderer.compatibility = CompatibilityOptions{
			IgnorePathCase:             c.renderer.compatibility.IgnorePathCase,
			RelaxImageMask:             c.renderer.compatibility.RelaxImageMask,
			TransparentStampBackground: c.renderer.compatibility.TransparentStampBackground,
		}
		renderer.renderingStamp = true
		if len(clip) > 0 {
			if alpha := c.renderer.compatibility.stampAlphaByte(); alpha < 255 {
				if c.BeginTransparencyGroup(alpha) {
					defer c.EndTransparencyGroup()
				}
			}
		}
		var gfxClipPath gfxgo.Path
		if c.gfxRec != nil && len(clip) > 0 {
			gfxClipPath, err = geometryPathToGfxPath(c.geometry, clip)
			if err != nil {
				return err
			}
			if !gfxClipPath.Empty() {
				c.gfxRec.SetMatrix(c.gfxPxScale)
				c.gfxRec.PushClip(gfxClipPath, gfxgo.FillNonZero)
				defer c.gfxRec.PopClip()
			}
		}
		for _, reference := range document.Pages.Page {
			content, err := reader.readPageContentReadOnly(ctx, reference, false, false)
			if err != nil {
				return err
			}
			if c.gfxRec != nil {
				sbox, err := renderer.PageBoxContext(ctx, content)
				if err != nil {
					return err
				}
				if len(clip) == 0 || !rasterPositive(sbox.W) || !rasterPositive(sbox.H) {
					continue
				}
				matrix := TranslationMatrix(stamp.Box.X, stamp.Box.Y).Multiply(Matrix{a: stamp.Box.W / sbox.W, d: stamp.Box.H / sbox.H})
				detScale := math.Sqrt(math.Abs(matrix.a*matrix.d - matrix.b*matrix.c))
				if !rasterPositive(detScale) {
					detScale = 1
				}
				stampScale := c.gfxScale * detScale
				subPixelH := max(1, int(math.Floor(sbox.H*stampScale+0.5)))
				subRec := gfxRecorderPool.Get().(*gfxgo.Recorder)
				subRec.Reset()
				stampCompiler := &semanticCompiler{
					renderer:      renderer,
					geometry:      c.geometry,
					patterns:      c.patterns,
					gfxRec:        subRec,
					gfxScale:      stampScale,
					gfxPxScale:    gfxgo.Identity(),
					gfxPageW:      sbox.W,
					gfxPageH:      sbox.H,
					gfxPixelH:     subPixelH,
					gfxState:      c.gfxState,
					gfxNonSRGB:    c.gfxNonSRGB,
					gfxStampStack: c.gfxStampStack,
				}
				if sbox.X != 0 || sbox.Y != 0 {
					shift := TranslationMatrix(-sbox.X, -sbox.Y)
					stampCompiler.patternPage = &shift
				}
				prevChildCtx := renderer.pageContext
				renderer.pageContext = ctx
				unbindRes := renderer.bindPageResources(content)
				walkErr := renderer.WalkPageContext(ctx, content, stampCompiler)
				unbindRes()
				renderer.pageContext = prevChildCtx
				if walkErr != nil {
					subRec.Reset()
					gfxRecorderPool.Put(subRec)
					return walkErr
				}
				subScene := subRec.Finish()
				gfxRecorderPool.Put(subRec)
				if !subScene.Empty() {
					c.gfxRec.SetMatrix(c.gfxPxScale)
					c.gfxRec.DrawScene(subScene, gfxgo.Affine(matrix.a, matrix.b, matrix.c, matrix.d, matrix.e, matrix.f), 1)
				}
				continue
			}
			page, err := renderer.CompilePageContext(ctx, content)
			if err != nil {
				return err
			}
			if len(clip) == 0 {
				continue
			}
			matrix := TranslationMatrix(stamp.Box.X, stamp.Box.Y).Multiply(Matrix{a: stamp.Box.W / page.Width, d: stamp.Box.H / page.Height})
			for _, command := range page.Commands {
				if err := ctx.Err(); err != nil {
					return err
				}
				if command.Group == RasterGroupNone {
					command.Transform = RasterMatrix(matrix.Multiply(MatrixFromValues([6]float64(command.Transform))).Values())
					if command.Stroke != nil {
						stroke := *command.Stroke
						scale := math.Sqrt(math.Abs(matrix.a*matrix.d - matrix.b*matrix.c))
						stroke.Width *= scale
						stroke.DashOffset, stroke.Dashes = scaleDashPattern(stroke.DashOffset, stroke.Dashes, scale)
						command.Stroke = &stroke
					}
				}
				if command.Clip != nil {
					rasterMat := RasterMatrix(matrix.Values())
					command.Clip = slices.Clone(command.Clip)
					for i := range command.Clip {
						segment := command.Clip[i]
						segment.End = rasterMat.Apply(segment.End)
						segment.Control1 = rasterMat.Apply(segment.Control1)
						segment.Control2 = rasterMat.Apply(segment.Control2)
						command.Clip[i] = segment
					}
				}
				if err := c.appendClippedCommands([]RasterCommand{command}, clip, segments); err != nil {
					return err
				}
			}
		}
		return nil
	}
	img, _, err := baseimage.DecodeContext(ctx, stamp.Data)
	if err != nil {
		return err
	}
	transparentWhite := c.renderer.compatibility.TransparentStampBackground
	alpha := c.renderer.compatibility.stampAlphaByte()
	if transparentWhite || alpha < 255 {
		img, err = baseimage.ApplyStampCompatibility(ctx, img, transparentWhite, alpha)
		if err != nil {
			return err
		}
	}
	return c.stampImage(wrapEncodedImage(img), stamp)
}

// stampImage 按印章裁剪区域放置图像
// 入参: img 印章图像, stamp 印章
// 返回: error 编译错误
func (c *semanticCompiler) stampImage(img image.Image, stamp Stamp) error {
	if c.gfxRec == nil {
		if _, err := baseimage.PixelDataTransientContext(c.renderer.pageContext, unwrapEncodedImage(img)); err != nil {
			return err
		}
	}
	box := stamp.Box
	var clip *GeometryPath
	if stamp.Clip != nil {
		path := geometryRectangle(Box{X: box.X + stamp.Clip.X, Y: box.Y + stamp.Clip.Y, W: stamp.Clip.W, H: stamp.Clip.H})
		clip = &path
	}
	bounds := img.Bounds()
	matrix := TranslationMatrix(box.X, box.Y).Multiply(Matrix{a: box.W / float64(bounds.Dx()), d: box.H / float64(bounds.Dy())}).Multiply(TranslationMatrix(-float64(bounds.Min.X), -float64(bounds.Min.Y)))
	return c.addImageWithLocality(img, "", matrix, clip, nil, true, false)
}

// drawGfxSurfaceWithClips 将已缓存gfxgo.Surface连同原生裁剪栈直接写入录制器
// 入参: surf 只读表面, bounds 像素边界, matrix 像素到页面矩阵, layers 原生裁剪层, interpolate 可选插值开关
func (c *semanticCompiler) drawGfxSurfaceWithClips(surf *gfxgo.Surface, bounds image.Rectangle, matrix Matrix, layers []gfxClipLayer, interpolate *bool) {
	visible := matrix.TransformBox(Box{X: float64(bounds.Min.X), Y: float64(bounds.Min.Y), W: float64(bounds.Dx()), H: float64(bounds.Dy())})
	for _, layer := range layers {
		if layer.isRect && (visible.X+visible.W <= layer.rect.X || layer.rect.X+layer.rect.W <= visible.X || visible.Y+visible.H <= layer.rect.Y || layer.rect.Y+layer.rect.H <= visible.Y) {
			return
		}
	}
	pm := RasterMatrix(matrix.Values())
	for i := range pm {
		pm[i] *= c.gfxScale
	}
	pm[5] += float64(c.gfxPixelH) - c.gfxPageH*c.gfxScale
	filter := gfxgo.FilterAuto
	if baseimage.UseNearestNeighbor(bounds, [6]float64(pm), interpolate) {
		filter = gfxgo.FilterNearest
	}
	m := c.gfxPxScale.Mul(gfxgo.Affine(matrix.a, matrix.b, matrix.c, matrix.d, matrix.e, matrix.f))
	if bounds.Min.X != 0 || bounds.Min.Y != 0 {
		m = m.Mul(gfxgo.Translate(float64(bounds.Min.X), float64(bounds.Min.Y)))
	}
	ctx := c.renderer.pageContext
	if ctx == nil {
		ctx = context.Background()
	}
	if scaled, sb, sm, err := downsampleGfxSurfaceForDisplay(ctx, surf, bounds, m, pm, filter, c.gfxState); err == nil {
		surf, bounds, m = scaled, sb, sm
	}
	pushed := c.pushGfxClipStack(layers, &visible)
	c.gfxRec.SetMatrix(m)
	c.gfxRec.DrawImage(surf, gfxgo.RectXYWH(0, 0, float64(bounds.Dx()), float64(bounds.Dy())), filter, 1)
	c.popGfxClipStack(pushed)
}

// addGfxImageWithClips 直接借助gfxgo原生嵌套裁剪栈绘制图像，避免几何裁剪预求交并在完全被裁时跳过像素解码
// 入参: img 图像, resPath 可选图像资源路径, matrix 像素到页面矩阵, layers 原生裁剪层列表, interpolate 可选插值开关, shared 是否明确跨页共享, pagePrivate 是否页面私有资源
// 返回: error 解码或绘制错误
func (c *semanticCompiler) addGfxImageWithClips(img image.Image, resPath string, matrix Matrix, layers []gfxClipLayer, interpolate *bool, shared, pagePrivate bool) error {
	rawBounds := img.Bounds()
	visible := matrix.TransformBox(Box{X: float64(rawBounds.Min.X), Y: float64(rawBounds.Min.Y), W: float64(rawBounds.Dx()), H: float64(rawBounds.Dy())})
	for _, layer := range layers {
		if layer.isRect && (visible.X+visible.W <= layer.rect.X || layer.rect.X+layer.rect.W <= visible.X || visible.Y+visible.H <= layer.rect.Y || layer.rect.Y+layer.rect.H <= visible.Y) {
			return nil
		}
	}
	ctx := c.renderer.pageContext
	if ctx == nil {
		ctx = context.Background()
	}
	surf, bounds, err := acquireCompiledImageSurface(ctx, img, resPath, shared, pagePrivate, c.gfxState)
	if err != nil {
		return err
	}
	c.drawGfxSurfaceWithClips(surf, bounds, matrix, layers, interpolate)
	return nil
}

// localStrokeWidth 按页面设备最小线宽约束折算对象局部描边线宽
// 入参: width 对象局部线宽, linear 线性变换矩阵
// 返回: float64 修正后的局部线宽
func (r *Renderer) localStrokeWidth(width float64, linear Matrix) float64 {
	scale := math.Sqrt(math.Abs(linear.a*linear.d - linear.b*linear.c))
	if scale <= 0 {
		return r.deviceLineWidth(width)
	}
	if width == 0 {
		return r.deviceLineWidth(0) / scale
	}
	if width > 0 {
		minWidth := r.deviceLineWidth(width*scale) / scale
		if width < minWidth {
			return minWidth
		}
	}
	return width
}

// resolveImageObjectPath 解析图像对象实际引用的规范化包内路径，未绑定归档时返回空串
// 入参: object 图像对象
// 返回: string 规范化包内资源路径
func (r *Renderer) resolveImageObjectPath(object ImageObject) string {
	if r == nil || r.reader == nil {
		return ""
	}
	primary, fallback := object.ResourceID, object.Substitution
	if object.Substitution != "" && !sameResourceID(object.Substitution, object.ResourceID) && (r.printing || r.dpi >= 300) {
		primary, fallback = object.Substitution, object.ResourceID
	}
	if resolved, ok := r.reader.resolveResPathScoped(r.pageResources, primary); ok {
		return cleanPackagePath(r.reader.ResPath(resolved))
	}
	if fallback != "" && !sameResourceID(fallback, primary) {
		if resolved, ok := r.reader.resolveResPathScoped(r.pageResources, fallback); ok {
			return cleanPackagePath(r.reader.ResPath(resolved))
		}
	}
	return ""
}

// gfxSharedPatterns 获取挂在Renderer.sharedBackendStates上的线程安全跨页只读底纹子场景缓存
// 返回: *renderCache[gfxSharedPatternKey, *gfxgo.Scene] 共享底纹子场景缓存
func (r *Renderer) gfxSharedPatterns() *renderCache[gfxSharedPatternKey, *gfxgo.Scene] {
	return sharedBackendCache[gfxSharedPatternKey, *gfxgo.Scene](r, gfxSharedPatternCacheKey{}, 16<<20)
}

// isPageLocalImageObject 判断图像对象是否由当前页面局部资源声明且非模板页资源
// 入参: object 图像对象
// 返回: bool 是否为页面私有图像资源
func (r *Renderer) isPageLocalImageObject(object ImageObject) bool {
	if r == nil || r.renderingTemplate || len(r.pageResources) == 0 {
		return false
	}
	id := object.ResourceID
	if object.Substitution != "" && !sameResourceID(object.Substitution, object.ResourceID) && (r.printing || r.dpi >= 300) {
		id = object.Substitution
	}
	for i := len(r.pageResources) - 1; i >= 0; i-- {
		if p, ok := r.pageResources[i].resPaths.get(id); ok && p != "" {
			return true
		}
	}
	return false
}

// clearOnPathCaseChange 标记跨页底纹子场景缓存受包路径大小写兼容模式影响
func (gfxSharedPatternCacheKey) clearOnPathCaseChange() {}
