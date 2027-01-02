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
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/xiaoqidun/gfxgo"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
)

// sharedSmallImageThreshold 定义无需二次出现即纳入共享Surface缓存的小图像像素字节阈值
const sharedSmallImageThreshold = 512 << 10

// jpegScaledZigZag 记录JPEG标准ZigZag序号到自然8x8行列索引的映射
var jpegScaledZigZag = [64]uint8{
	0, 1, 8, 16, 9, 2, 3, 10,
	17, 24, 32, 25, 18, 11, 4, 5,
	12, 19, 26, 33, 40, 48, 41, 34,
	27, 20, 13, 6, 7, 14, 21, 28,
	35, 42, 49, 56, 57, 50, 43, 36,
	29, 22, 15, 23, 30, 37, 44, 51,
	58, 59, 52, 45, 38, 31, 39, 46,
	53, 60, 61, 54, 47, 55, 62, 63,
}

// jpegScaledIDCTOnce、jpegScaledIDCT4Basis与jpegScaledIDCT2Basis为JPEG降阶IDCT定点基矩阵与惰性初始化锁
var (
	jpegScaledIDCTOnce   sync.Once
	jpegScaledIDCT4Basis [4][4]int64
	jpegScaledIDCT2Basis [2][2]int64
)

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

// jpegScaledHuff 保存降阶JPEG解码使用的规范Huffman解码表
type jpegScaledHuff struct {
	valid     bool
	lut       [256]uint16
	maxCode   [16]int32
	valOffset [16]int32
	vals      [256]uint8
}

// jpegScaledBitReader 提供零分配JPEG熵流位读取与0xFF00字节填充剥离
type jpegScaledBitReader struct {
	data []byte
	pos  int
	bits uint64
	nbit int
	eof  bool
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

// ensureJPEGScaledIDCTBasis 按需预计算JPEG缩比4x4与2x2的IDCT定点数基表
func ensureJPEGScaledIDCTBasis() {
	jpegScaledIDCTOnce.Do(func() {
		const invSqrt2 = math.Sqrt2 / 2
		for m := range 4 {
			for k := range 4 {
				alpha := 1.0
				if k == 0 {
					alpha = invSqrt2
				}
				v := (alpha * 0.5) * math.Cos(float64(k)*math.Pi/16.0) * math.Cos(float64(2*m+1)*float64(k)*math.Pi/8.0)
				jpegScaledIDCT4Basis[m][k] = int64(math.Round(v * 65536.0))
			}
		}
		for m := range 2 {
			jpegScaledIDCT2Basis[m][0] = int64(math.Round((invSqrt2 * 0.5) * 65536.0))
			sign := 1.0
			if m == 1 {
				sign = -1.0
			}
			v1 := sign * 0.5 * math.Cos(math.Pi/16.0) * math.Cos(math.Pi/8.0) * invSqrt2
			jpegScaledIDCT2Basis[m][1] = int64(math.Round(v1 * 65536.0))
		}
	})
}

// buildJPEGScaledHuff 构建8位快查表与16位规范Huffman解码表
// 入参: h 目标表, counts 各长度码字数, vals 符号值表
// 返回: bool 表是否合法
func buildJPEGScaledHuff(h *jpegScaledHuff, counts, vals []byte) bool {
	*h = jpegScaledHuff{}
	code := int32(0)
	valIdx := 0
	for bits := 1; bits <= 16; bits++ {
		c := int(counts[bits-1])
		if valIdx+c > len(vals) {
			return false
		}
		if c == 0 {
			h.maxCode[bits-1] = -1
		} else {
			h.valOffset[bits-1] = int32(valIdx) - code
			for j := range c {
				sym := vals[valIdx+j]
				if bits <= 8 {
					pad := 8 - bits
					base := int(code) << uint(pad)
					fill := 1 << uint(pad)
					entry := uint16(bits)<<8 | uint16(sym)
					for k := range fill {
						h.lut[base+k] = entry
					}
				}
				h.vals[valIdx+j] = sym
				code++
			}
			h.maxCode[bits-1] = code - 1
			valIdx += c
		}
		code <<= 1
	}
	h.valid = true
	return true
}

// clampJPEGByte 将有符号采样值钳位至[0,255]字节范围
// 入参: v 采样值
// 返回: uint8 钳位像素值
func clampJPEGByte(v int32) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(v)
}

// ycbcrScaledToRGB 按ITU-T T.871定点公式将单个YCbCr像素转换为RGB
// 入参: y 亮度, cb 蓝差, cr 红差
// 返回: uint8 R, uint8 G, uint8 B
func ycbcrScaledToRGB(y, cb, cr uint8) (uint8, uint8, uint8) {
	yy1 := int32(y) * 0x10101
	cb1 := int32(cb) - 128
	cr1 := int32(cr) - 128
	r := yy1 + 91881*cr1
	if uint32(r)&0xff000000 == 0 {
		r >>= 16
	} else {
		r = ^(r >> 31)
	}
	g := yy1 - 22554*cb1 - 46802*cr1
	if uint32(g)&0xff000000 == 0 {
		g >>= 16
	} else {
		g = ^(g >> 31)
	}
	b := yy1 + 116130*cb1
	if uint32(b)&0xff000000 == 0 {
		b >>= 16
	} else {
		b = ^(b >> 31)
	}
	return uint8(r), uint8(g), uint8(b)
}

// chooseJPEGScaledDenom 根据源尺寸与目标显示像素矩阵选择满足2倍安全超采样的标准DCT降阶倍率(8、4或2)
// 入参: bounds 源像素边界, pm 像素到目标画布矩阵, filter 滤波模式
// 返回: int 降阶分母(8、4、2，不降阶返回1)
func chooseJPEGScaledDenom(bounds image.Rectangle, pm RasterMatrix, filter gfxgo.FilterMode) int {
	if filter == gfxgo.FilterNearest {
		return 1
	}
	srcW, srcH := bounds.Dx(), bounds.Dy()
	if srcW < 64 || srcH < 64 || (int64(srcW)*int64(srcH) < 2<<20 && srcW <= 2048 && srcH <= 2048) {
		return 1
	}
	dstW := math.Hypot(pm[0], pm[1]) * float64(srcW)
	dstH := math.Hypot(pm[2], pm[3]) * float64(srcH)
	if !finite(dstW) || !finite(dstH) || dstW <= 0 || dstH <= 0 {
		return 1
	}
	scaleX := float64(srcW) / (dstW * 2.0)
	scaleY := float64(srcH) / (dstH * 2.0)
	ratio := min(scaleX, scaleY)
	if ratio >= 8.0 && (srcW+7)/8 >= 1 && (srcH+7)/8 >= 1 {
		return 8
	}
	if ratio >= 4.0 && (srcW+3)/4 >= 1 && (srcH+3)/4 >= 1 {
		return 4
	}
	if ratio >= 2.0 && (srcW+1)/2 >= 1 && (srcH+1)/2 >= 1 {
		return 2
	}
	return 1
}

// decodeJPEGScaledBlock 解码单个8x8块并仅反量化目标降阶子块(1x1、2x2或4x4)内的有效系数
// 入参: br 位读取器, dcH DC表, acH AC表, qt 量化表, prevDC 上块DC, blockDim 目标子块边长(1、2或4), dst 输出像素块
// 返回: int32 新DC值, bool 是否解码成功
func decodeJPEGScaledBlock(br *jpegScaledBitReader, dcH, acH *jpegScaledHuff, qt *[64]int32, prevDC int32, blockDim int, dst *[16]uint8) (int32, bool) {
	s, ok := br.decodeHuff(dcH)
	if !ok || s > 11 {
		return 0, false
	}
	diff, ok := br.readExtend(int(s))
	if !ok {
		return 0, false
	}
	dc := prevDC + diff
	var coeff [16]int32
	coeff[0] = dc * qt[0]
	hasAC := false
	for k := 1; k < 64; {
		rs, ok := br.decodeHuff(acH)
		if !ok {
			return 0, false
		}
		if rs == 0 {
			break
		}
		run := int(rs >> 4)
		size := int(rs & 0x0F)
		if size == 0 {
			if run == 15 {
				k += 16
				continue
			}
			break
		}
		k += run
		if k >= 64 || size > 10 {
			return 0, false
		}
		val, ok := br.readExtend(size)
		if !ok {
			return 0, false
		}
		if blockDim > 1 {
			nat := jpegScaledZigZag[k]
			row := int(nat >> 3)
			col := int(nat & 7)
			if row < blockDim && col < blockDim {
				coeff[row*blockDim+col] = val * qt[nat]
				hasAC = true
			}
		}
		k++
	}
	if blockDim == 1 || !hasAC {
		v := clampJPEGByte(((coeff[0] + 4) >> 3) + 128)
		for i := range blockDim * blockDim {
			dst[i] = v
		}
		return dc, true
	}
	if blockDim == 2 {
		var tmp [4]int64
		for r := range 2 {
			c0, c1 := int64(coeff[r*2]), int64(coeff[r*2+1])
			tmp[r*2] = c0*jpegScaledIDCT2Basis[0][0] + c1*jpegScaledIDCT2Basis[0][1]
			tmp[r*2+1] = c0*jpegScaledIDCT2Basis[1][0] + c1*jpegScaledIDCT2Basis[1][1]
		}
		for c := range 2 {
			t0, t1 := tmp[c], tmp[2+c]
			for r := range 2 {
				sum := t0*jpegScaledIDCT2Basis[r][0] + t1*jpegScaledIDCT2Basis[r][1]
				dst[r*2+c] = clampJPEGByte(int32((sum+(1<<31))>>32) + 128)
			}
		}
		return dc, true
	}
	var tmp [16]int64
	for r := range 4 {
		c0, c1, c2, c3 := int64(coeff[r*4]), int64(coeff[r*4+1]), int64(coeff[r*4+2]), int64(coeff[r*4+3])
		for col := range 4 {
			b := &jpegScaledIDCT4Basis[col]
			tmp[r*4+col] = c0*b[0] + c1*b[1] + c2*b[2] + c3*b[3]
		}
	}
	for col := range 4 {
		t0, t1, t2, t3 := tmp[col], tmp[4+col], tmp[8+col], tmp[12+col]
		for r := range 4 {
			b := &jpegScaledIDCT4Basis[r]
			sum := t0*b[0] + t1*b[1] + t2*b[2] + t3*b[3]
			dst[r*4+col] = clampJPEGByte(int32((sum+(1<<31))>>32) + 128)
		}
	}
	return dc, true
}

// decodeJPEGScaledSurfaceContext 对标准8位Baseline Gray/YCbCr JPEG执行1/2、1/4或1/8标准DCT降阶IDCT解码至Surface，不支持格式返回ok=false交由全量解码回退
// 入参: ctx 取消上下文, data 原始JPEG字节, denom 降阶分母(2、4或8), pooled 是否分配池化Surface
// 返回: *gfxgo.Surface 解码表面, bool 是否命中降阶快路径, error 取消错误
func decodeJPEGScaledSurfaceContext(ctx context.Context, data []byte, denom int, pooled bool) (*gfxgo.Surface, bool, error) {
	if denom != 2 && denom != 4 && denom != 8 {
		return nil, false, nil
	}
	ensureJPEGScaledIDCTBasis()
	if len(data) < 20 || data[0] != 0xFF || data[1] != 0xD8 {
		return nil, false, nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
	}
	type compSpec struct {
		id    byte
		h, v  int
		qtIdx int
		dcTab int
		acTab int
	}
	var qt [4][64]int32
	var qtValid [4]bool
	var dcHuff [4]jpegScaledHuff
	var acHuff [4]jpegScaledHuff
	var comps [3]compSpec
	var width, height, nComp, ri int
	var hasSOF, hasJFIF, hasAdobe bool
	var adobeTransform byte
	pos := 2
	sosPos := -1
	for pos < len(data) {
		for pos < len(data) && data[pos] != 0xFF {
			pos++
		}
		for pos < len(data) && data[pos] == 0xFF {
			pos++
		}
		if pos >= len(data) {
			return nil, false, nil
		}
		marker := data[pos]
		pos++
		if marker == 0xD9 || marker == 0x00 || (marker >= 0xD0 && marker <= 0xD7) || marker == 0x01 {
			continue
		}
		if pos+2 > len(data) {
			return nil, false, nil
		}
		segLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		if segLen < 2 || pos+segLen > len(data) {
			return nil, false, nil
		}
		seg := data[pos+2 : pos+segLen]
		pos += segLen
		switch marker {
		case 0xE0:
			if len(seg) >= 5 && string(seg[:5]) == "JFIF\x00" {
				hasJFIF = true
			}
		case 0xEE:
			if len(seg) >= 12 && string(seg[:5]) == "Adobe" {
				hasAdobe = true
				adobeTransform = seg[11]
			}
		case 0xDB:
			for p := 0; p < len(seg); {
				pq := seg[p] >> 4
				tq := int(seg[p] & 0x0F)
				p++
				if pq != 0 || tq >= 4 || p+64 > len(seg) {
					return nil, false, nil
				}
				for i := range 64 {
					qt[tq][jpegScaledZigZag[i]] = int32(seg[p+i])
				}
				qtValid[tq] = true
				p += 64
			}
		case 0xC4:
			for p := 0; p < len(seg); {
				tc := seg[p] >> 4
				th := int(seg[p] & 0x0F)
				p++
				if tc > 1 || th >= 4 || p+16 > len(seg) {
					return nil, false, nil
				}
				counts := seg[p : p+16]
				p += 16
				total := 0
				for _, c := range counts {
					total += int(c)
				}
				if total > 256 || p+total > len(seg) {
					return nil, false, nil
				}
				vals := seg[p : p+total]
				p += total
				if tc == 0 {
					if !buildJPEGScaledHuff(&dcHuff[th], counts, vals) {
						return nil, false, nil
					}
				} else if !buildJPEGScaledHuff(&acHuff[th], counts, vals) {
					return nil, false, nil
				}
			}
		case 0xDD:
			if len(seg) != 2 {
				return nil, false, nil
			}
			ri = int(binary.BigEndian.Uint16(seg))
		case 0xC0:
			if hasSOF || len(seg) < 6 || seg[0] != 8 {
				return nil, false, nil
			}
			height = int(binary.BigEndian.Uint16(seg[1:3]))
			width = int(binary.BigEndian.Uint16(seg[3:5]))
			nComp = int(seg[5])
			if width <= 0 || height <= 0 || (nComp != 1 && nComp != 3) || len(seg) != 6+nComp*3 {
				return nil, false, nil
			}
			for i := range nComp {
				id := seg[6+i*3]
				hv := seg[6+i*3+1]
				tq := int(seg[6+i*3+2])
				h, v := int(hv>>4), int(hv&0x0F)
				if h < 1 || h > 2 || v < 1 || v > 2 || tq >= 4 {
					return nil, false, nil
				}
				comps[i] = compSpec{id: id, h: h, v: v, qtIdx: tq}
			}
			hasSOF = true
		case 0xC1, 0xC2, 0xC3, 0xC5, 0xC6, 0xC7, 0xC9, 0xCA, 0xCB, 0xCD, 0xCE, 0xCF:
			return nil, false, nil
		case 0xDA:
			if !hasSOF || len(seg) != 1+nComp*2+3 || int(seg[0]) != nComp {
				return nil, false, nil
			}
			if seg[1+nComp*2] != 0 || seg[1+nComp*2+1] != 63 || seg[1+nComp*2+2] != 0 {
				return nil, false, nil
			}
			for i := range nComp {
				id := seg[1+i*2]
				tdta := seg[1+i*2+1]
				if comps[i].id != id {
					return nil, false, nil
				}
				td, ta := int(tdta>>4), int(tdta&0x0F)
				if td >= 4 || ta >= 4 {
					return nil, false, nil
				}
				comps[i].dcTab = td
				comps[i].acTab = ta
			}
			sosPos = pos
		}
		if sosPos >= 0 {
			break
		}
	}
	if !hasSOF || sosPos < 0 {
		return nil, false, nil
	}
	if nComp == 3 {
		if hasAdobe && adobeTransform == 0 {
			return nil, false, nil
		}
		if !hasJFIF && !hasAdobe && comps[0].id == 'R' && comps[1].id == 'G' && comps[2].id == 'B' {
			return nil, false, nil
		}
		if comps[1].h != 1 || comps[1].v != 1 || comps[2].h != 1 || comps[2].v != 1 {
			return nil, false, nil
		}
	} else if comps[0].h != 1 || comps[0].v != 1 {
		return nil, false, nil
	}
	for i := range nComp {
		if !qtValid[comps[i].qtIdx] || !dcHuff[comps[i].dcTab].valid || !acHuff[comps[i].acTab].valid {
			return nil, false, nil
		}
	}
	blockDim := 8 / denom
	outW := (width + denom - 1) / denom
	outH := (height + denom - 1) / denom
	if outW <= 0 || outH <= 0 {
		return nil, false, nil
	}
	var surf *gfxgo.Surface
	var sErr error
	if pooled {
		surf, sErr = gfxgo.AcquireSurface(outW, outH, gfxgo.PixelRGBA8Premul, gfxgo.SRGB())
	} else {
		surf, sErr = gfxgo.NewSurface(outW, outH, gfxgo.PixelRGBA8Premul, gfxgo.SRGB())
	}
	if sErr != nil || surf == nil {
		return nil, false, nil
	}
	releaseOnFail := func() {
		if pooled {
			surf.Release()
		}
	}
	h0, v0 := comps[0].h, comps[0].v
	mcuCols := (width + h0*8 - 1) / (h0 * 8)
	mcuRows := (height + v0*8 - 1) / (v0 * 8)
	br := jpegScaledBitReader{data: data, pos: sosPos}
	var prevDC [3]int32
	var yBlks [4][16]uint8
	var cbBlk, crBlk [16]uint8
	mcuCount := 0
	rstExpected := byte(0)
	hasCancel := ctx != nil && ctx.Done() != nil
	for my := range mcuRows {
		if hasCancel && (my&15) == 0 {
			if err := ctx.Err(); err != nil {
				releaseOnFail()
				return nil, false, err
			}
		}
		for mx := range mcuCols {
			if ri > 0 && mcuCount > 0 && mcuCount%ri == 0 {
				if !br.syncRST(rstExpected) {
					releaseOnFail()
					return nil, false, nil
				}
				rstExpected = (rstExpected + 1) & 7
				prevDC = [3]int32{}
			}
			mcuCount++
			bi := 0
			for range v0 {
				for range h0 {
					dc, ok := decodeJPEGScaledBlock(&br, &dcHuff[comps[0].dcTab], &acHuff[comps[0].acTab], &qt[comps[0].qtIdx], prevDC[0], blockDim, &yBlks[bi])
					if !ok {
						releaseOnFail()
						return nil, false, nil
					}
					prevDC[0] = dc
					bi++
				}
			}
			if nComp == 1 {
				baseY := my * blockDim
				baseX := mx * blockDim
				maxY := min(blockDim, outH-baseY)
				maxX := min(blockDim, outW-baseX)
				for dy := range maxY {
					row := surf.Data[(baseY+dy)*surf.Stride+baseX*4:]
					src := yBlks[0][dy*blockDim:]
					for dx := range maxX {
						v := src[dx]
						o := dx * 4
						row[o], row[o+1], row[o+2], row[o+3] = v, v, v, 255
					}
				}
				continue
			}
			dcCb, ok := decodeJPEGScaledBlock(&br, &dcHuff[comps[1].dcTab], &acHuff[comps[1].acTab], &qt[comps[1].qtIdx], prevDC[1], blockDim, &cbBlk)
			if !ok {
				releaseOnFail()
				return nil, false, nil
			}
			prevDC[1] = dcCb
			dcCr, ok := decodeJPEGScaledBlock(&br, &dcHuff[comps[2].dcTab], &acHuff[comps[2].acTab], &qt[comps[2].qtIdx], prevDC[2], blockDim, &crBlk)
			if !ok {
				releaseOnFail()
				return nil, false, nil
			}
			prevDC[2] = dcCr
			mcuOutW := h0 * blockDim
			mcuOutH := v0 * blockDim
			baseY := my * mcuOutH
			baseX := mx * mcuOutW
			maxY := min(mcuOutH, outH-baseY)
			maxX := min(mcuOutW, outW-baseX)
			shiftX := h0 - 1
			shiftY := v0 - 1
			for dy := range maxY {
				row := surf.Data[(baseY+dy)*surf.Stride+baseX*4:]
				bv := dy / blockDim
				ly := dy - bv*blockDim
				cy := dy >> uint(shiftY)
				cRowOff := cy * blockDim
				for dx := range maxX {
					bh := dx / blockDim
					lx := dx - bh*blockDim
					cx := dx >> uint(shiftX)
					yv := yBlks[bv*h0+bh][ly*blockDim+lx]
					r, g, b := ycbcrScaledToRGB(yv, cbBlk[cRowOff+cx], crBlk[cRowOff+cx])
					o := dx * 4
					row[o], row[o+1], row[o+2], row[o+3] = r, g, b, 255
				}
			}
		}
	}
	return surf, true, nil
}

// acquireCompiledImageSurfaceForDisplay 为直录gfxgo场景获取图像表面，对大图缩小显示的原始Baseline JPEG按目标倍率启用标准DCT 1/2/1/4/1/8降阶IDCT
// 入参: ctx 取消Context, img 图像, resPath 可选图像资源路径, shared 是否明确跨页共享, pagePrivate 是否页面私有资源, state 录制状态, pm 目标显示像素矩阵, filter 滤波模式
// 返回: *gfxgo.Surface 预乘表面, image.Rectangle 像素边界, float64 横向降阶补偿比例, float64 纵向降阶补偿比例, error 解码或取消错误
func acquireCompiledImageSurfaceForDisplay(ctx context.Context, img image.Image, resPath string, shared, pagePrivate bool, state *gfxRecordState, pm RasterMatrix, filter gfxgo.FilterMode) (*gfxgo.Surface, image.Rectangle, float64, float64, error) {
	rawKey := unwrapEncodedImage(img)
	encoded, ok := rawKey.(*baseimage.EncodedImage)
	isJPEG := ok && encoded.MIME() == "image/jpeg" && !encoded.NeedsColorTransform()
	isPNG := ok && encoded.MIME() == "image/png" && !encoded.NeedsColorTransform()
	if !isJPEG && !isPNG {
		surf, bounds, err := acquireImageSurface(ctx, img, resPath, shared, pagePrivate, state)
		return surf, bounds, 1, 1, err
	}
	if state.pageSurfaces != nil {
		if cached, hit := state.pageSurfaces[rawKey]; hit {
			bounds := img.Bounds()
			if bounds.Dx() != cached.Width || bounds.Dy() != cached.Height {
				bounds = image.Rect(bounds.Min.X, bounds.Min.Y, bounds.Min.X+cached.Width, bounds.Min.Y+cached.Height)
			}
			return cached, bounds, 1, 1, nil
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
	if isJPEG && !useSharedCache && (bounds.Min.X == 0 && bounds.Min.Y == 0) {
		if denom := chooseJPEGScaledDenom(bounds, pm, filter); denom > 1 {
			pooled := state.transient
			if scaled, hit, sErr := decodeJPEGScaledSurfaceContext(ctx, encoded.Bytes(), denom, pooled); sErr != nil {
				return nil, image.Rectangle{}, 1, 1, sErr
			} else if hit && scaled != nil {
				if pooled {
					state.pooledSurfaces = append(state.pooledSurfaces, scaled)
				}
				sx := float64(bounds.Dx()) / float64(scaled.Width)
				sy := float64(bounds.Dy()) / float64(scaled.Height)
				return scaled, image.Rect(0, 0, scaled.Width, scaled.Height), sx, sy, nil
			}
		}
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
		return nil, image.Rectangle{}, 1, 1, err
	}
	if bounds.Dx() != surf.Width || bounds.Dy() != surf.Height {
		bounds = image.Rect(bounds.Min.X, bounds.Min.Y, bounds.Min.X+surf.Width, bounds.Min.Y+surf.Height)
	}
	if state.pageSurfaces == nil {
		state.pageSurfaces = make(map[image.Image]*gfxgo.Surface)
	}
	state.pageSurfaces[rawKey] = surf
	return surf, bounds, 1, 1, nil
}

// acquireCompiledImageSurface 为直录gfxgo场景获取图像表面，对无色彩空间转换的原始JPEG与PNG直接解码为Surface并在单页与批导出中池化回收
// 入参: ctx 取消Context, img 图像, resPath 可选图像资源路径, shared 是否明确跨页共享, pagePrivate 是否页面私有资源, state 录制状态
// 返回: *gfxgo.Surface 预乘表面, image.Rectangle 像素边界, error 解码或取消错误
func acquireCompiledImageSurface(ctx context.Context, img image.Image, resPath string, shared, pagePrivate bool, state *gfxRecordState) (*gfxgo.Surface, image.Rectangle, error) {
	surf, bounds, _, _, err := acquireCompiledImageSurfaceForDisplay(ctx, img, resPath, shared, pagePrivate, state, RasterMatrix{}, gfxgo.FilterNearest)
	return surf, bounds, err
}

// refill 将位缓冲补充至至少24位，遇到非填充标记停止前移
func (r *jpegScaledBitReader) refill() {
	for r.nbit <= 56 && !r.eof {
		if r.pos >= len(r.data) {
			r.eof = true
			return
		}
		b := r.data[r.pos]
		if b == 0xFF {
			if r.pos+1 >= len(r.data) {
				r.eof = true
				return
			}
			next := r.data[r.pos+1]
			if next == 0x00 {
				r.pos += 2
				r.bits = (r.bits << 8) | 0xFF
				r.nbit += 8
				continue
			}
			r.eof = true
			return
		}
		r.pos++
		r.bits = (r.bits << 8) | uint64(b)
		r.nbit += 8
	}
}

// decodeHuff 从位流解码单个Huffman符号
// 入参: h Huffman表
// 返回: byte 符号值, bool 是否解码成功
func (r *jpegScaledBitReader) decodeHuff(h *jpegScaledHuff) (byte, bool) {
	if r.nbit < 16 && !r.eof {
		r.refill()
	}
	if r.nbit >= 8 {
		peek := (r.bits >> uint(r.nbit-8)) & 0xFF
		if entry := h.lut[peek]; entry != 0 {
			r.nbit -= int(entry >> 8)
			return byte(entry), true
		}
	}
	code := int32(0)
	for length := 1; length <= 16; length++ {
		if r.nbit == 0 {
			r.refill()
			if r.nbit == 0 {
				return 0, false
			}
		}
		r.nbit--
		code = (code << 1) | int32((r.bits>>uint(r.nbit))&1)
		if code <= h.maxCode[length-1] {
			idx := code + h.valOffset[length-1]
			if idx < 0 || idx >= 256 {
				return 0, false
			}
			return h.vals[idx], true
		}
	}
	return 0, false
}

// readExtend 读取n位无符号值并按ITU-T T.81表F.12扩展为有符号差分或AC幅值
// 入参: n 位数
// 返回: int32 有符号数值, bool 是否读取成功
func (r *jpegScaledBitReader) readExtend(n int) (int32, bool) {
	if n == 0 {
		return 0, true
	}
	if r.nbit < n {
		r.refill()
		if r.nbit < n {
			return 0, false
		}
	}
	r.nbit -= n
	v := int32((r.bits >> uint(r.nbit)) & ((uint64(1) << uint(n)) - 1))
	if v < (int32(1) << uint(n-1)) {
		v -= (int32(1) << uint(n)) - 1
	}
	return v, true
}

// syncRST 跳过填充位并对齐至预期RSTm复位标记
// 入参: expected 期望RST编号(0..7)
// 返回: bool 是否对齐成功
func (r *jpegScaledBitReader) syncRST(expected byte) bool {
	r.bits = 0
	r.nbit = 0
	r.eof = false
	for r.pos < len(r.data) && r.data[r.pos] != 0xFF {
		r.pos++
	}
	for r.pos < len(r.data) && r.data[r.pos] == 0xFF {
		r.pos++
	}
	if r.pos >= len(r.data) || r.data[r.pos] != 0xD0+expected {
		return false
	}
	r.pos++
	return true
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
	return c.beginGroup(alpha, RasterBlendNormal)
}

// beginGroup 开启带指定不透明度与混合模式的离屏透明组，正常覆盖且满不透明时跳过
// 入参: alpha 整体不透明度, blend 混合模式
// 返回: bool 是否实际压入透明组
func (c *semanticCompiler) beginGroup(alpha uint8, blend RasterBlendMode) bool {
	if c.measure || c.textOnly {
		return false
	}
	if alpha == 255 && blend == RasterBlendNormal {
		return false
	}
	if c.gfxRec != nil {
		c.gfxRec.SetMatrix(c.gfxPxScale)
		c.gfxRec.PushLayer(gfxgo.LayerSpec{Opacity: new(float32(alpha) / 255.0), Blend: rasterBlendToGfx(blend), Isolated: true})
		return true
	}
	if c.page == nil {
		return false
	}
	c.page.Commands = append(c.page.Commands, RasterCommand{Group: RasterGroupBegin, GroupAlpha: alpha, GroupBlend: blend})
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
// 返回: []gfxClipLayer 待压栈裁剪层, Box 已知裁剪包围盒交集, bool 是否存在有效包围盒, bool 是否已完全裁空, error 路径或裁剪构建错误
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
					transparentStamp := c.renderer.renderingStamp && c.renderer.compatibility.transparentStampBackground()
					relaxMask := c.renderer.compatibility.relaxImageMask() && object.ImageMask != ""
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

// fillPatternGfxShared 在直录底纹前后以单飞并发去重对接跨页共享底纹子场景缓存，仅缓存不含页面局部资源依赖的只读子场景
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
		compat:         c.renderer.compatibility.Normalize(),
		renderingStamp: c.renderer.renderingStamp,
	}
	sharedCache := c.renderer.gfxSharedPatterns()
	if _, inPage := c.gfxPatterns[sceneKey]; !inPage {
		cols, rows := 1, 1
		switch pattern.ReflectMethod {
		case "Column":
			cols = 2
		case "Row":
			rows = 2
		case "RowAndColumn":
			cols, rows = 2, 2
		}
		reflected := cols > 1 || rows > 1
		canNative := patternCellNativeSafe(c.renderer, pattern, matrix)
		if canNative && reflected && (pattern.Width > xstep+1e-9 || pattern.Height > ystep+1e-9) {
			canNative = false
		}
		if canNative && !reflected && pattern.Width > xstep+1e-9 && pattern.Height > ystep+1e-9 {
			canNative = false
		}
		if canNative && !reflected && (pattern.Width > 7*xstep || pattern.Height > 7*ystep) {
			canNative = false
		}
		if canNative {
			var tileW, tileH float64
			if reflected {
				tileW, tileH = float64(cols)*xstep, float64(rows)*ystep
			} else {
				tileW, tileH = min(pattern.Width, xstep), min(pattern.Height, ystep)
			}
			devScaleX := max(math.Hypot(matrix.a, matrix.b)*c.gfxScale, 1)
			devScaleY := max(math.Hypot(matrix.c, matrix.d)*c.gfxScale, 1)
			if tileW*devScaleX <= 2048 && tileH*devScaleY <= 2048 {
				ctx := c.renderer.pageContext
				if ctx == nil {
					ctx = context.Background()
				}
				scene, loadErr := sharedCache.load(ctx, sharedKey, func() (*gfxgo.Scene, int, error) {
					built, bErr := c.buildNativePatternScene(ctx, pattern, xstep, ystep, cols, rows, tileScale)
					if bErr != nil {
						return nil, 0, bErr
					}
					return built, estimateGfxPatternSceneCost(c.renderer, pattern, built, tileScale), nil
				})
				if loadErr != nil {
					return loadErr
				}
				if scene != nil {
					if c.gfxPatterns == nil {
						c.gfxPatterns = make(map[gfxPatternSceneKey]*gfxgo.Scene)
					}
					c.gfxPatterns[sceneKey] = scene
				}
			}
		}
	}
	return c.fillPatternGfx(path, evenOdd, clip, pattern, object)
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
		pm := RasterMatrix(matrix.Values())
		for i := range pm {
			pm[i] *= c.gfxScale
		}
		pm[5] += float64(c.gfxPixelH) - c.gfxPageH*c.gfxScale
		initBounds := img.Bounds()
		filter := gfxgo.FilterAuto
		if baseimage.UseNearestNeighbor(initBounds, [6]float64(pm), interpolate) {
			filter = gfxgo.FilterNearest
		}
		surf, bounds, scaleX, scaleY, err := acquireCompiledImageSurfaceForDisplay(ctx, img, resPath, shared, pagePrivate, c.gfxState, pm, filter)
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
		if baseimage.UseNearestNeighbor(bounds, [6]float64(pm), interpolate) {
			filter = gfxgo.FilterNearest
		}
		m := c.gfxPxScale.Mul(gfxgo.Affine(matrix.a, matrix.b, matrix.c, matrix.d, matrix.e, matrix.f))
		if scaleX != 1 || scaleY != 1 {
			m = m.Mul(gfxgo.Scale(scaleX, scaleY))
			pm[0] *= scaleX
			pm[1] *= scaleX
			pm[2] *= scaleY
			pm[3] *= scaleY
		}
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
	if !rasterPositive(stamp.Box.W) || !rasterPositive(stamp.Box.H) || stamp.Clip != nil && (!rasterPositive(stamp.Clip.W) || !rasterPositive(stamp.Clip.H)) {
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
		if c.renderer.compatibility.ignorePathCase() {
			opts = append(opts, WithCompatibility(CompatibilityOptions{PathCase: PathCaseIgnore}))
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
			PathCase:        c.renderer.compatibility.PathCase,
			ImageMask:       c.renderer.compatibility.ImageMask,
			StampBackground: c.renderer.compatibility.StampBackground,
		}
		renderer.renderingStamp = true
		if len(clip) > 0 {
			alpha := c.renderer.compatibility.stampAlphaByte()
			blend := RasterBlendNormal
			if c.renderer.compatibility.multiplyStampBlend() {
				blend = RasterBlendMultiply
			}
			if c.beginGroup(alpha, blend) {
				defer c.EndTransparencyGroup()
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
	if img.Bounds().Empty() {
		return nil
	}
	transparentWhite := c.renderer.compatibility.transparentStampBackground()
	multiply := c.renderer.compatibility.multiplyStampBlend()
	alpha := c.renderer.compatibility.stampAlphaByte()
	imgAlpha := alpha
	if multiply {
		imgAlpha = 255
	}
	if transparentWhite || imgAlpha < 255 {
		img, err = baseimage.ApplyStampCompatibility(ctx, img, transparentWhite, imgAlpha)
		if err != nil {
			return err
		}
	}
	if multiply {
		if c.beginGroup(alpha, RasterBlendMultiply) {
			defer c.EndTransparencyGroup()
		}
	}
	return c.stampImage(wrapEncodedImage(img), stamp)
}

// stampImage 按印章裁剪区域放置图像
// 入参: img 印章图像, stamp 印章
// 返回: error 编译错误
func (c *semanticCompiler) stampImage(img image.Image, stamp Stamp) error {
	bounds := img.Bounds()
	if bounds.Empty() {
		return nil
	}
	box := stamp.Box
	var clip *GeometryPath
	if stamp.Clip != nil {
		x0 := max(box.X, box.X+stamp.Clip.X)
		y0 := max(box.Y, box.Y+stamp.Clip.Y)
		x1 := min(box.X+box.W, box.X+stamp.Clip.X+stamp.Clip.W)
		y1 := min(box.Y+box.H, box.Y+stamp.Clip.Y+stamp.Clip.H)
		if !rasterPositive(x1-x0) || !rasterPositive(y1-y0) {
			return nil
		}
		path := geometryRectangle(Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0})
		clip = &path
	}
	if c.gfxRec == nil {
		if _, err := baseimage.PixelDataTransientContext(c.renderer.pageContext, unwrapEncodedImage(img)); err != nil {
			return err
		}
	}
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
