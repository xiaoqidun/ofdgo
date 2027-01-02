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
	"context"
	"fmt"
	"image"
	"image/color"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/xiaoqidun/gfxgo"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
)

// 光栅色彩空间枚举
const (
	_ rasterColorSpaceKind = iota
	rasterColorSpaceLinear
	rasterColorSpaceSRGB
	rasterColorSpaceGamma
)

// 光栅后端接收的路径指令
const (
	RasterMove RasterVerb = iota
	RasterLine
	RasterQuad
	RasterCubic
	RasterClose
)

// 光栅透明组指令：常规绘制、开启透明组与结束透明组
const (
	RasterGroupNone RasterGroupKind = iota
	RasterGroupBegin
	RasterGroupEnd
)

// 光栅透明组混合模式：正常覆盖与正片叠底
const (
	RasterBlendNormal RasterBlendMode = iota
	RasterBlendMultiply
)

// 光栅渐变类型：轴向、径向和网格
const (
	RasterLinear RasterGradientKind = iota
	RasterRadial
	RasterMesh
)

// renderRGBAPoolLimit 限制池化复用的单张RGBA画布最大字节数，超大画布精确分配用完直交GC不滞留池中
const renderRGBAPoolLimit = 64 << 20

// transientImageSurfaceThreshold 定义启用临时解码与池化Surface的单张图像解码像素字节阈值
const transientImageSurfaceThreshold = 8 << 20

// gfxRecorderPool与gfxPathBuilderPool复用gfxgo场景录制器与路径构造器以降低页级分配
var (
	gfxRecorderPool = sync.Pool{
		New: func() any {
			return gfxgo.NewRecorder()
		},
	}
	gfxPathBuilderPool = sync.Pool{
		New: func() any {
			return new(gfxgo.PathBuilder)
		},
	}
)

// rasterColorSpaceKind 表示光栅输出的色彩空间类型
type rasterColorSpaceKind uint8

// RasterColorSpace 指定光栅输出的色彩空间，零值采用默认色彩空间
type RasterColorSpace struct {
	kind  rasterColorSpaceKind
	gamma float64
}

// DefaultBackend 内置页面编译与绘制后端，ColorSpace仅影响光栅输出
type DefaultBackend struct {
	ColorSpace RasterColorSpace
}

// RasterPage 已解析的光栅绘制页面，单位为毫米，页面坐标原点在左上角
// DPI决定像素尺寸和编译时的字形、描边精度，修改DPI后应重新编译
// 页面及其引用资源在渲染期间只读，不用于重建或保存OFD
type RasterPage struct {
	Width, Height float64
	DPI           float64
	Commands      []RasterCommand
}

// RasterMatrix 按a、b、c、d、e、f排列的仿射矩阵，零值不是单位矩阵
type RasterMatrix [6]float64

// RasterPoint 路径或渐变坐标
type RasterPoint struct{ X, Y float64 }

// RasterVerb 路径指令
type RasterVerb uint8

// RasterSegment 路径片段，RasterMove和RasterLine使用End，RasterQuad使用Control1和End
type RasterSegment struct {
	Verb               RasterVerb
	Control1, Control2 RasterPoint
	End                RasterPoint
}

// RasterGroupKind 光栅透明组指令类型
type RasterGroupKind uint8

// RasterBlendMode 光栅透明组混合模式
type RasterBlendMode uint8

// RasterCommand 填充路径、绘制图像或管理透明组，Image非空时为图像指令
// Interpolate为可选内存态图像插值开关，非空时优先于默认缩放插值策略
// Group非零时为透明组边界指令，GroupAlpha为开启透明组时的整体透明度，GroupBlend为透明组混合模式
// EvenOdd仅控制填充规则，不影响描边
// Transform将局部坐标映射到页面，图像局部坐标与image.Image的像素坐标一致
// Clip为页面坐标裁剪，适用于路径、图像和透明组，nil表示不裁剪，空切片表示全部裁去
// Stroke非空时为描边，宽度与虚线使用页面毫米，不随Transform再次缩放
type RasterCommand struct {
	Path             []RasterSegment
	Paint            RasterPaint
	EvenOdd          bool
	Transform        RasterMatrix
	Image            image.Image
	Interpolate      *bool
	Clip             []RasterSegment
	Stroke           *StrokeOptions
	Group            RasterGroupKind
	GroupAlpha       uint8
	GroupBlend       RasterBlendMode
	imageShared      bool
	imagePagePrivate bool
	imageResPath     string
}

// RasterPaint 预乘RGBA纯色或渐变，Gradient非空时忽略Color
type RasterPaint struct {
	Color    color.RGBA
	Gradient *RasterGradient
}

// RasterGradientKind 渐变类型
type RasterGradientKind uint8

// RasterGradient 局部坐标下的轴向、双圆径向或三角网格渐变
// 轴向及径向渐变的Spread为空时延续边界颜色，网格渐变使用Mesh
// Sample可选，按单位区间采样源颜色变换，优先于Stops且不负责几何延伸
type RasterGradient struct {
	Kind       RasterGradientKind
	Start, End RasterPoint
	R0, R1     float64
	Stops      []ColorStop
	Spread     *RasterSpread
	Mesh       *MeshShading
	Sample     func(float64) color.RGBA
}

// RasterSpread 保存OFD渐变延伸和周期，nil表示连续延伸
type RasterSpread struct {
	Extend  int
	MapType string
	Period  float64
}

// RasterScene 固定尺寸、DPI、字体和资源的可重复绘制场景
// 每次Render返回独立图像；源图像只读借用，修改页面或配置后应重新准备
type RasterScene interface {
	Render() (image.Image, error)
}

// RasterSceneBackend 可选的光栅预编译能力，不改变后端选择
type RasterSceneBackend interface {
	RasterBackend
	Prepare(page *RasterPage) (RasterScene, error)
}

// RasterSceneUpdater 可选的增量场景能力，保持原后端与显式几何配置
// Update按新页面的完整内容及DPI使派生数据失效，失败时原场景仍可绘制
// 图片仍为只读借用，编辑图片应提供新资源；修改后端配置应重新Prepare
type RasterSceneUpdater interface {
	RasterScene
	Update(page *RasterPage) error
}

// RasterSceneReuseBackend 可选的跨快照复用能力，不改变显式后端选择
// 实现必须验证前次场景及配置，返回独立快照，不能修改仍可使用的旧场景
type RasterSceneReuseBackend interface {
	RasterSceneBackend
	PrepareReuse(page *RasterPage, previous RasterScene) (RasterScene, error)
}

// rasterContextScene 包内可选的带上下文取消绘制场景接口
type rasterContextScene interface {
	renderContext(ctx context.Context) (image.Image, error)
}

// rasterPooledScene 包内可选的复用持久化或池化RGBA画布绘制接口，调用方用毕须执行归还回调
type rasterPooledScene interface {
	renderPooledContext(ctx context.Context) (*image.RGBA, bool, func(), error)
}

// rasterContextPreparer 包内可选的带上下文取消场景预编译接口
type rasterContextPreparer interface {
	prepareContext(ctx context.Context, page *RasterPage) (RasterScene, error)
}

// rasterPreparationKey 隔离渲染器私有的前次场景
type rasterPreparationKey struct{}

// rasterPreparationState 记录前次场景及实际后端配置
type rasterPreparationState struct {
	backend RasterBackend
	scene   RasterScene
}

// rasterScene 复用后端无关指令，图片保持只读引用
type rasterScene struct {
	backend RasterBackend
	page    *RasterPage
}

// gfxCompiledScene 保存不可变预编译矢量场景、提升背景、像素尺寸及可选临时池化图像表面
type gfxCompiledScene struct {
	scene          *gfxgo.Scene
	background     *gfxgo.Color
	w, h           int
	pooledSurfaces []*gfxgo.Surface
}

// gfxRecordState 保存单次场景录制期间的局部图像去重表、共享Surface缓存及待释放池化表面
type gfxRecordState struct {
	pageSurfaces   map[image.Image]*gfxgo.Surface
	surfaceCache   *gfxSurfaceCache
	pooledSurfaces []*gfxgo.Surface
	transient      bool
	batchExport    bool
}

// gfxRasterScene 持有预编译gfxgo不可变场景，支持并发无锁重复渲染与原子更新
type gfxRasterScene struct {
	backend DefaultBackend
	space   gfxgo.ColorSpace
	current atomic.Pointer[gfxCompiledScene]
}

// init 注册默认渲染后端组合
func init() {
	if err := RegisterRenderBackend("default", defaultRenderBackends); err != nil {
		panic(err)
	}
}

// rasterBlendToGfx 将光栅透明组混合模式转换为gfxgo混合模式
// 入参: mode 光栅透明组混合模式
// 返回: gfxgo.BlendMode gfxgo混合模式
func rasterBlendToGfx(mode RasterBlendMode) gfxgo.BlendMode {
	if mode == RasterBlendMultiply {
		return gfxgo.BlendMultiply
	}
	return gfxgo.BlendNormal
}

// defaultRasterBackend 判断光栅后端是否为内置DefaultBackend并返回其值副本
// 入参: backend 光栅后端
// 返回: DefaultBackend 默认后端值, bool 是否为默认后端
func defaultRasterBackend(backend RasterBackend) (DefaultBackend, bool) {
	switch b := backend.(type) {
	case DefaultBackend:
		return b, true
	case *DefaultBackend:
		if b != nil {
			return *b, true
		}
	}
	return DefaultBackend{}, false
}

// LinearColorSpace 返回线性光栅色彩空间
// 返回: RasterColorSpace 线性色彩空间
func LinearColorSpace() RasterColorSpace {
	return RasterColorSpace{kind: rasterColorSpaceLinear}
}

// SRGBColorSpace 返回sRGB光栅色彩空间
// 返回: RasterColorSpace sRGB色彩空间
func SRGBColorSpace() RasterColorSpace {
	return RasterColorSpace{kind: rasterColorSpaceSRGB}
}

// GammaColorSpace 返回指定Gamma值的光栅色彩空间，非正或非有限值回退默认色彩空间
// 入参: gamma 伽马指数
// 返回: RasterColorSpace Gamma色彩空间
func GammaColorSpace(gamma float64) RasterColorSpace {
	if !finite(gamma) || gamma <= 0 {
		return RasterColorSpace{}
	}
	return RasterColorSpace{kind: rasterColorSpaceGamma, gamma: gamma}
}

// PrepareRasterScene 准备绘制快照，未实现预编译的后端复用公共指令
// 入参: backend 光栅后端, page 绘制页面
// 返回: RasterScene 可重复绘制场景, error 准备错误
func PrepareRasterScene(backend RasterBackend, page *RasterPage) (RasterScene, error) {
	if backend == nil {
		return nil, fmt.Errorf("raster scene: %w", ErrBackendUnavailable)
	}
	if _, _, err := page.PixelSize(); err != nil {
		return nil, err
	}
	if provider, ok := backend.(RasterSceneBackend); ok {
		return provider.Prepare(page)
	}
	return &rasterScene{backend: backend, page: cloneRasterPage(page)}, nil
}

// noopRenderRelease 提供复用调用方独占画布时的零分配空归还回调
func noopRenderRelease() {}

// extractSceneBackground 探测首条覆盖整页的无裁剪不透明纯色轴对齐矩形并提升为渲染背景色
// 入参: page 只读页面, w 目标像素宽, h 目标像素高, scale 像素每毫米比例
// 返回: *gfxgo.Color 提升后的背景色，不可提升时为nil, []RasterCommand 剩余绘制指令
func extractSceneBackground(page *RasterPage, w, h int, scale float64) (*gfxgo.Color, []RasterCommand) {
	if len(page.Commands) == 0 {
		return nil, page.Commands
	}
	cmd := page.Commands[0]
	if cmd.Group != RasterGroupNone || cmd.Image != nil || cmd.Stroke != nil || cmd.Clip != nil || cmd.Paint.Gradient != nil || cmd.Paint.Color.A != 255 {
		return nil, page.Commands
	}
	var pts [4]RasterPoint
	n := len(cmd.Path)
	if n == 5 && cmd.Path[0].Verb == RasterMove && cmd.Path[1].Verb == RasterLine && cmd.Path[2].Verb == RasterLine && cmd.Path[3].Verb == RasterLine && cmd.Path[4].Verb == RasterClose {
		pts = [4]RasterPoint{cmd.Path[0].End, cmd.Path[1].End, cmd.Path[2].End, cmd.Path[3].End}
	} else if n == 6 && cmd.Path[0].Verb == RasterMove && cmd.Path[1].Verb == RasterLine && cmd.Path[2].Verb == RasterLine && cmd.Path[3].Verb == RasterLine && cmd.Path[4].Verb == RasterLine && cmd.Path[5].Verb == RasterClose && cmd.Path[4].End == cmd.Path[0].End {
		pts = [4]RasterPoint{cmd.Path[0].End, cmd.Path[1].End, cmd.Path[2].End, cmd.Path[3].End}
	} else {
		return nil, page.Commands
	}
	var q [4]RasterPoint
	for i, pt := range pts {
		p := cmd.Transform.Apply(pt)
		px, py := p.X*scale, p.Y*scale
		if !finite(px) || !finite(py) {
			return nil, page.Commands
		}
		q[i] = RasterPoint{X: px, Y: py}
	}
	const eps = 1e-6
	hv := math.Abs(q[0].Y-q[1].Y) <= eps && math.Abs(q[1].X-q[2].X) <= eps && math.Abs(q[2].Y-q[3].Y) <= eps && math.Abs(q[3].X-q[0].X) <= eps
	vh := math.Abs(q[0].X-q[1].X) <= eps && math.Abs(q[1].Y-q[2].Y) <= eps && math.Abs(q[2].X-q[3].X) <= eps && math.Abs(q[3].Y-q[0].Y) <= eps
	if !hv && !vh {
		return nil, page.Commands
	}
	minX := min(min(q[0].X, q[1].X), min(q[2].X, q[3].X))
	maxX := max(max(q[0].X, q[1].X), max(q[2].X, q[3].X))
	minY := min(min(q[0].Y, q[1].Y), min(q[2].Y, q[3].Y))
	maxY := max(max(q[0].Y, q[1].Y), max(q[2].Y, q[3].Y))
	fw, fh := float64(w), float64(h)
	needX := min(fw, page.Width*scale)
	needY := min(fh, page.Height*scale)
	if minX > eps || minY > eps || maxX < needX-eps || maxY < needY-eps || fw-maxX > 0.5+eps || fh-maxY > 0.5+eps {
		return nil, page.Commands
	}
	bg := gfxgo.FromPremulRGBA(cmd.Paint.Color)
	return &bg, page.Commands[1:]
}

// acquireRasterImageSurface 按图像共享属性与尺寸分流获取只读或临时池化gfxgo.Surface
// 入参: ctx 取消上下文, cmd 图像绘制指令, state 当前场景录制状态
// 返回: *gfxgo.Surface 图像表面, image.Rectangle 图像边界, error 解码、转换或取消错误
func acquireRasterImageSurface(ctx context.Context, cmd RasterCommand, state *gfxRecordState) (*gfxgo.Surface, image.Rectangle, error) {
	return acquireImageSurface(ctx, cmd.Image, cmd.imageResPath, cmd.imageShared, cmd.imagePagePrivate, state)
}

// acquireImageSurface 按图像共享属性与尺寸分流获取只读或临时池化gfxgo.Surface
// 入参: ctx 取消上下文, img 源图像, resPath 可选图像资源路径, shared 是否跨页共享, pagePrivate 是否页面私有资源, state 当前场景录制状态
// 返回: *gfxgo.Surface 图像表面, image.Rectangle 图像边界, error 解码、转换或取消错误
func acquireImageSurface(ctx context.Context, img image.Image, resPath string, shared, pagePrivate bool, state *gfxRecordState) (*gfxgo.Surface, image.Rectangle, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, image.Rectangle{}, err
		}
	}
	rawKey := unwrapEncodedImage(img)
	ptrKey := isPointerImage(rawKey)
	if ptrKey && state.pageSurfaces != nil {
		if cached, ok := state.pageSurfaces[rawKey]; ok {
			bounds := img.Bounds()
			if bounds.Dx() != cached.Width || bounds.Dy() != cached.Height {
				bounds = image.Rect(bounds.Min.X, bounds.Min.Y, bounds.Min.X+cached.Width, bounds.Min.Y+cached.Height)
			}
			return cached, bounds, nil
		}
	}
	bounds := img.Bounds()
	pxBytes := int64(bounds.Dx()) * int64(bounds.Dy()) * 4
	if _, ok := rawKey.(interface{ Packed1Bit() ([]byte, int, bool) }); ok {
		pxBytes = int64((bounds.Dx()+7)/8) * int64(bounds.Dy())
	}
	canCache := state.surfaceCache != nil && ptrKey && pxBytes > 0 && pxBytes <= int64(state.surfaceCache.maxItemBytes())
	var useSharedCache bool
	if state.batchExport {
		useSharedCache = canCache && (shared || state.surfaceCache.markAndCheckShared(resPath))
	} else {
		useSharedCache = canCache && (shared || (!pagePrivate && pxBytes < transientImageSurfaceThreshold) || state.surfaceCache.markAndCheckShared(resPath))
	}
	var surf *gfxgo.Surface
	var err error
	if useSharedCache {
		surf, err = state.surfaceCache.loadShared(ctx, resPath, rawKey, func() (*gfxgo.Surface, int, error) {
			source, decErr := baseimage.PixelDataTransientContext(ctx, rawKey)
			if decErr != nil {
				return nil, 0, decErr
			}
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					return nil, 0, err
				}
			}
			s, convErr := gfxgo.SurfaceFromImageContext(ctx, source, gfxgo.SRGB())
			source = nil
			if convErr != nil {
				return nil, 0, convErr
			}
			return s, s.Stride * s.Height, nil
		})
		if err != nil {
			return nil, image.Rectangle{}, err
		}
		if bounds.Dx() != surf.Width || bounds.Dy() != surf.Height {
			bounds = image.Rect(bounds.Min.X, bounds.Min.Y, bounds.Min.X+surf.Width, bounds.Min.Y+surf.Height)
		}
	} else {
		source, decErr := baseimage.PixelDataTransientContext(ctx, rawKey)
		if decErr != nil {
			return nil, image.Rectangle{}, decErr
		}
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, image.Rectangle{}, err
			}
		}
		bounds = source.Bounds()
		if state.transient && (state.batchExport || pagePrivate || pxBytes >= transientImageSurfaceThreshold || !canCache) {
			surf, err = gfxgo.SurfaceFromImagePooledContext(ctx, source, gfxgo.SRGB())
			source = nil
			if err != nil {
				return nil, image.Rectangle{}, err
			}
			state.pooledSurfaces = append(state.pooledSurfaces, surf)
		} else {
			surf, err = gfxgo.SurfaceFromImageContext(ctx, source, gfxgo.SRGB())
			source = nil
			if err != nil {
				return nil, image.Rectangle{}, err
			}
		}
	}
	if ptrKey {
		if state.pageSurfaces == nil {
			state.pageSurfaces = make(map[image.Image]*gfxgo.Surface)
		}
		state.pageSurfaces[rawKey] = surf
	}
	return surf, bounds, nil
}

// downsampleGfxSurfaceForDisplay 当超大图相对目标渲染像素显著缩小时按2倍安全超采样降采样，降低内存带宽且保证目标分辨率画质零损失
// 入参: ctx 取消上下文, surf 源像素表面, bounds 像素边界, m 录制器变换矩阵, pm 像素到目标画布实际变换矩阵, filter 重采样模式, state 录制状态
// 返回: *gfxgo.Surface 输出表面, image.Rectangle 有效边界, gfxgo.Matrix 调整后变换矩阵, error 缩放或取消错误
func downsampleGfxSurfaceForDisplay(ctx context.Context, surf *gfxgo.Surface, bounds image.Rectangle, m gfxgo.Matrix, pm RasterMatrix, filter gfxgo.FilterMode, state *gfxRecordState) (*gfxgo.Surface, image.Rectangle, gfxgo.Matrix, error) {
	if surf == nil || filter == gfxgo.FilterNearest {
		return surf, bounds, m, nil
	}
	srcW, srcH := surf.Width, surf.Height
	if srcW <= 0 || srcH <= 0 || (int64(srcW)*int64(srcH) < 2<<20 && srcW <= 2048 && srcH <= 2048) {
		return surf, bounds, m, nil
	}
	dstW := math.Hypot(pm[0], pm[1]) * float64(srcW)
	dstH := math.Hypot(pm[2], pm[3]) * float64(srcH)
	if !finite(dstW) || !finite(dstH) || dstW <= 0 || dstH <= 0 {
		return surf, bounds, m, nil
	}
	if float64(srcW) < dstW*2.5 && float64(srcH) < dstH*2.5 {
		return surf, bounds, m, nil
	}
	downW := min(srcW, max(1, int(math.Ceil(dstW*2))))
	downH := min(srcH, max(1, int(math.Ceil(dstH*2))))
	if downW >= srcW && downH >= srcH {
		return surf, bounds, m, nil
	}
	var scaled *gfxgo.Surface
	var err error
	pooled := state != nil && state.transient
	if pooled {
		scaled, err = gfxgo.ScaleSurfacePooledContext(ctx, surf, downW, downH, gfxgo.FilterAuto)
	} else {
		scaled, err = gfxgo.ScaleSurfaceContext(ctx, surf, downW, downH, gfxgo.FilterAuto)
	}
	if err != nil {
		return nil, image.Rectangle{}, gfxgo.Matrix{}, err
	}
	if pooled {
		replaced := false
		if n := len(state.pooledSurfaces); n > 0 && state.pooledSurfaces[n-1] == surf {
			if state.pageSurfaces != nil {
				for k, v := range state.pageSurfaces {
					if v == surf {
						delete(state.pageSurfaces, k)
					}
				}
			}
			surf.Release()
			state.pooledSurfaces[n-1] = scaled
			replaced = true
		}
		if !replaced {
			state.pooledSurfaces = append(state.pooledSurfaces, scaled)
		}
	}
	adj := m.Mul(gfxgo.Scale(float64(srcW)/float64(downW), float64(srcH)/float64(downH)))
	return scaled, image.Rect(0, 0, downW, downH), adj, nil
}

// defaultRenderBackends 创建默认后端组合，调用方可按职责替换任意后端
// 返回: RenderBackends 默认后端组合
func defaultRenderBackends() RenderBackends {
	backend := DefaultBackend{}
	return RenderBackends{FontResources: SFNTBackend{}, Fonts: SFNTBackend{}, Geometry: backend, Compiler: backend, Raster: backend, SVG: backend, PDF: backend, XPS: backend}
}

// rasterPositive 判断正有限数
// 入参: v 待检查数值
// 返回: bool 是否为正有限数
func rasterPositive(v float64) bool { return v > 0 && !math.IsInf(v, 0) && !math.IsNaN(v) }

// rasterRadialDomain 求延伸区间内半径非负的最后一个双圆参数
// 入参: a 二次项系数, b 一次项系数, c 常数项, radius 起始半径, delta 半径变化, extend 延伸标志
// 返回: float64 参数, bool 是否覆盖采样点
func rasterRadialDomain(a, b, c, radius, delta float64, extend int) (float64, bool) {
	x, y := math.NaN(), math.NaN()
	if a == 0 {
		if b != 0 {
			x = -c / b
		}
	} else if d := b*b - 4*a*c; d >= 0 {
		q := -.5 * (b + math.Copysign(math.Sqrt(d), b))
		if q == 0 {
			x = -b / (2 * a)
		} else {
			x, y = q/a, c/q
		}
	}
	best := math.Inf(-1)
	for _, t := range [2]float64{x, y} {
		if !finite(t) || radius+delta*t < 0 || t < 0 && extend&1 == 0 || t > 1 && extend&2 == 0 {
			continue
		}
		best = math.Max(best, t)
	}
	return best, !math.IsInf(best, -1)
}

// rasterRadialPosition 求双圆渐变中半径非负的有效参数
// 入参: a 二次项系数, b 一次项系数, c 常数项, radius 起始半径, delta 半径增量
// 返回: float64 渐变位置，范围为0至1
func rasterRadialPosition(a, b, c, radius, delta float64) float64 {
	x, y := math.NaN(), math.NaN()
	if a == 0 {
		if b != 0 {
			x = -c / b
		}
	} else if d := b*b - 4*a*c; d >= 0 {
		q := -0.5 * (b + math.Copysign(math.Sqrt(d), b))
		if q == 0 {
			x = -b / (2 * a)
		} else {
			x, y = q/a, c/q
			if x > y {
				x, y = y, x
			}
		}
	}
	for _, t := range [2]float64{y, x} {
		if t >= 0 && t <= 1 && radius+delta*t >= 0 {
			return t
		}
	}
	for _, t := range [2]float64{x, y} {
		if t > 0 && radius+delta*t >= 0 {
			return 1
		}
	}
	return 0
}

// rasterCommandGeometry 共用指令的页面变换、描边与裁剪，不修改路径或样式
// 入参: geometry 几何后端, command 绘制指令
// 返回: GeometryPath 页面轮廓, error 几何或指令错误
func rasterCommandGeometry(geometry GeometryBackend, command RasterCommand) (GeometryPath, error) {
	if command.Group != RasterGroupNone {
		return nil, nil
	}
	if command.Clip != nil && len(command.Clip) == 0 {
		return nil, nil
	}
	var path GeometryPath
	if command.Image != nil {
		bounds := command.Image.Bounds()
		if bounds.Empty() {
			return nil, nil
		}
		path = geometryRectangle(Box{X: float64(bounds.Min.X), Y: float64(bounds.Min.Y), W: float64(bounds.Dx()), H: float64(bounds.Dy())})
	} else {
		if len(command.Path) == 0 || command.Paint.Gradient == nil && command.Paint.Color.A == 0 {
			return nil, nil
		}
		for _, segment := range command.Path {
			if segment.Verb > RasterClose {
				return nil, fmt.Errorf("unsupported raster path verb %d", segment.Verb)
			}
		}
		path = geometryFromRaster(command.Path)
	}
	matrix := MatrixFromValues([6]float64(command.Transform))
	path, err := geometry.Transform(path, matrix)
	if err != nil {
		return nil, err
	}
	if command.Image == nil && command.Stroke != nil {
		if err := validateStrokeOptions(*command.Stroke); err != nil {
			return nil, err
		}
		path, err = geometry.Stroke(path, *command.Stroke)
		if err != nil {
			return nil, err
		}
	} else if command.EvenOdd && command.Clip != nil {
		path, err = geometry.Normalize(path, true)
		if err != nil {
			return nil, err
		}
	}
	if command.Clip != nil {
		for _, segment := range command.Clip {
			if segment.Verb > RasterClose {
				return nil, fmt.Errorf("unsupported raster clip verb %d", segment.Verb)
			}
		}
		clip := geometryFromRaster(command.Clip)
		path, err = clipGeometry(geometry, path, &clip)
		if err != nil {
			return nil, err
		}
	}
	return path, nil
}

// cloneRasterPage 隔离可变指令，源图片按接口约定只读借用
// 入参: page 绘制页面
// 返回: *RasterPage 指令快照
func cloneRasterPage(page *RasterPage) *RasterPage {
	result := *page
	result.Commands = slices.Clone(page.Commands)
	for i := range result.Commands {
		cmd := &result.Commands[i]
		cmd.Path, cmd.Clip = slices.Clone(cmd.Path), slices.Clone(cmd.Clip)
		if cmd.Interpolate != nil {
			v := *cmd.Interpolate
			cmd.Interpolate = &v
		}
		if cmd.Stroke != nil {
			stroke := *cmd.Stroke
			stroke.Dashes = slices.Clone(stroke.Dashes)
			cmd.Stroke = &stroke
		}
		if cmd.Paint.Gradient != nil {
			gradient := *cmd.Paint.Gradient
			gradient.Stops = slices.Clone(gradient.Stops)
			if gradient.Mesh != nil {
				mesh := *gradient.Mesh
				mesh.Triangles = slices.Clone(mesh.Triangles)
				gradient.Mesh = &mesh
			}
			if gradient.Spread != nil {
				spread := *gradient.Spread
				gradient.Spread = &spread
			}
			cmd.Paint.Gradient = &gradient
		}
	}
	return &result
}

// mulRasterMatrix 组合两个光栅仿射变换，先应用m再应用t
// 入参: t 外层变换, m 内层变换
// 返回: RasterMatrix 组合变换
func mulRasterMatrix(t, m RasterMatrix) RasterMatrix {
	return RasterMatrix{
		t[0]*m[0] + t[2]*m[1],
		t[1]*m[0] + t[3]*m[1],
		t[0]*m[2] + t[2]*m[3],
		t[1]*m[2] + t[3]*m[3],
		t[0]*m[4] + t[2]*m[5] + t[4],
		t[1]*m[4] + t[3]*m[5] + t[5],
	}
}

// transformRasterSegments 按仿射变换映射光栅路径片段，保留nil与空切片的裁剪语义差异
// 入参: segments 原始路径片段, m 仿射变换
// 返回: []RasterSegment 变换后路径片段
func transformRasterSegments(segments []RasterSegment, m RasterMatrix) []RasterSegment {
	if segments == nil {
		return nil
	}
	out := make([]RasterSegment, len(segments))
	for i, seg := range segments {
		next := RasterSegment{Verb: seg.Verb}
		switch seg.Verb {
		case RasterMove, RasterLine:
			next.End = m.Apply(seg.End)
		case RasterQuad:
			next.Control1 = m.Apply(seg.Control1)
			next.End = m.Apply(seg.End)
		case RasterCubic:
			next.Control1 = m.Apply(seg.Control1)
			next.Control2 = m.Apply(seg.Control2)
			next.End = m.Apply(seg.End)
		}
		out[i] = next
	}
	return out
}

// rasterSegmentsIntersectsViewport 判断变换后的路径控制点包围盒是否与视口相交
// 入参: segments 路径片段, m 局部到视口毫米变换, margin 外扩毫米边距, tileW 视口宽度, tileH 视口高度
// 返回: bool 是否可能落在视口内
func rasterSegmentsIntersectsViewport(segments []RasterSegment, m RasterMatrix, margin, tileW, tileH float64) bool {
	minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	include := func(p RasterPoint) bool {
		pt := m.Apply(p)
		if !finite(pt.X) || !finite(pt.Y) {
			return false
		}
		minX = math.Min(minX, pt.X)
		minY = math.Min(minY, pt.Y)
		maxX = math.Max(maxX, pt.X)
		maxY = math.Max(maxY, pt.Y)
		return true
	}
	for _, seg := range segments {
		switch seg.Verb {
		case RasterMove, RasterLine:
			if !include(seg.End) {
				return true
			}
		case RasterQuad:
			if !include(seg.End) || !include(seg.Control1) {
				return true
			}
		case RasterCubic:
			if !include(seg.End) || !include(seg.Control1) || !include(seg.Control2) {
				return true
			}
		case RasterClose:
		default:
			return true
		}
	}
	if minX > maxX || minY > maxY {
		return false
	}
	return maxX+margin >= 0 && minX-margin <= tileW && maxY+margin >= 0 && minY-margin <= tileH
}

// rasterCommandIntersectsViewport 判断变换后的单条绘制指令是否可能影响目标视口
// 入参: cmd 已变换到视口坐标系的绘制指令, tileW 视口宽度, tileH 视口高度, scale 像素每毫米比例
// 返回: bool 是否可能落在视口内
func rasterCommandIntersectsViewport(cmd RasterCommand, tileW, tileH, scale float64) bool {
	margin := 2.0 / scale
	if cmd.Image != nil {
		b := cmd.Image.Bounds()
		if b.Empty() {
			return false
		}
		minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
		for _, pt := range [4]RasterPoint{
			{float64(b.Min.X), float64(b.Min.Y)},
			{float64(b.Max.X), float64(b.Min.Y)},
			{float64(b.Min.X), float64(b.Max.Y)},
			{float64(b.Max.X), float64(b.Max.Y)},
		} {
			p := cmd.Transform.Apply(pt)
			if !finite(p.X) || !finite(p.Y) {
				return true
			}
			minX = math.Min(minX, p.X)
			minY = math.Min(minY, p.Y)
			maxX = math.Max(maxX, p.X)
			maxY = math.Max(maxY, p.Y)
		}
		return maxX+margin >= 0 && minX-margin <= tileW && maxY+margin >= 0 && minY-margin <= tileH
	}
	if len(cmd.Path) == 0 || cmd.Paint.Gradient == nil && cmd.Paint.Color.A == 0 {
		return false
	}
	if cmd.Stroke != nil {
		miter := 1.0
		if cmd.Stroke.Join == "" || cmd.Stroke.Join == "Miter" {
			ml := cmd.Stroke.MiterLimit
			if ml <= 0 && !cmd.Stroke.MiterLimitSet {
				ml = defaultMiterLimit
			}
			miter = math.Max(math.Sqrt2, max(1.0, ml))
		} else if cmd.Stroke.Cap == "Square" {
			miter = math.Sqrt2
		}
		extra := cmd.Stroke.Width * miter / 2
		if !finite(extra) {
			return true
		}
		margin += extra
	}
	return rasterSegmentsIntersectsViewport(cmd.Path, cmd.Transform, margin, tileW, tileH)
}

// clipRasterCommandsToViewport 将绘制指令变换到局部视口坐标系并剔除视口外指令
// 入参: commands 源页面指令列表, t 源页毫米到视口毫米变换, factor 线性缩放倍率, tileW 视口宽度, tileH 视口高度, scale 像素每毫米比例
// 返回: []RasterCommand 视口内变换后的指令列表
func clipRasterCommandsToViewport(commands []RasterCommand, t RasterMatrix, factor, tileW, tileH, scale float64) []RasterCommand {
	identity := RasterMatrix{1, 0, 0, 1, 0, 0}
	clipMargin := 2.0 / scale
	var out []RasterCommand
	for i := 0; i < len(commands); i++ {
		cmd := commands[i]
		if cmd.Group == RasterGroupBegin {
			end := findRasterGroupEnd(commands, i)
			if cmd.GroupAlpha == 0 || (cmd.Clip != nil && len(cmd.Clip) == 0) || end <= i+1 {
				i = end
				continue
			}
			groupClip := transformRasterSegments(cmd.Clip, t)
			if len(groupClip) > 0 && !rasterSegmentsIntersectsViewport(groupClip, identity, clipMargin, tileW, tileH) {
				i = end
				continue
			}
			children := clipRasterCommandsToViewport(commands[i+1:end], t, factor, tileW, tileH, scale)
			if len(children) > 0 {
				beginCmd := cmd
				beginCmd.Clip = groupClip
				out = append(out, beginCmd)
				out = append(out, children...)
				out = append(out, RasterCommand{Group: RasterGroupEnd})
			}
			i = end
			continue
		}
		if cmd.Group == RasterGroupEnd {
			continue
		}
		if cmd.Clip != nil && len(cmd.Clip) == 0 {
			continue
		}
		next := cmd
		next.Transform = mulRasterMatrix(t, cmd.Transform)
		if cmd.Stroke != nil {
			stroke := *cmd.Stroke
			stroke.Width *= factor
			stroke.DashOffset, stroke.Dashes = scaleDashPattern(stroke.DashOffset, stroke.Dashes, factor)
			next.Stroke = &stroke
		}
		if cmd.Clip != nil {
			next.Clip = transformRasterSegments(cmd.Clip, t)
			if len(next.Clip) > 0 && !rasterSegmentsIntersectsViewport(next.Clip, identity, clipMargin, tileW, tileH) {
				continue
			}
		}
		if !rasterCommandIntersectsViewport(next, tileW, tileH, scale) {
			continue
		}
		out = append(out, next)
	}
	return out
}

// printCompileDPI 计算源页编译分辨率，仅在超过整型像素缓冲乘法上限时夹紧防溢出
// 入参: width 源页宽度, height 源页高度, desiredDPI 目标有效分辨率
// 返回: float64 安全编译分辨率
func printCompileDPI(width, height, desiredDPI float64) float64 {
	if !rasterPositive(width) || !rasterPositive(height) || !rasterPositive(desiredDPI) {
		return desiredDPI
	}
	maxPixels := float64(math.MaxInt / 4)
	maxByArea := 25.4 * math.Sqrt(maxPixels/(width*height))
	maxByEdge := 25.4 * float64(math.MaxInt) / math.Max(width, height)
	return math.Min(desiredDPI, math.Min(maxByArea, maxByEdge))
}

// transformRasterPageTile 将已编译源页映射到目标纸面的局部像素视口，仅分配当前瓦片所需像素
// 入参: page 已编译源页, rect 纸面像素裁剪区, dpi 纸面输出分辨率, m 源页毫米到纸面毫米变换, sourceW 源页宽度, sourceH 源页高度
// 返回: *RasterPage 瓦片光栅页面, image.Rectangle 瓦片在目标纸面上的像素范围
func transformRasterPageTile(page *RasterPage, rect image.Rectangle, dpi float64, m [6]float64, sourceW, sourceH float64) (*RasterPage, image.Rectangle) {
	if page == nil || rect.Empty() || !rasterPositive(dpi) || !rasterPositive(sourceW) || !rasterPositive(sourceH) {
		return nil, image.Rectangle{}
	}
	scale := dpi / 25.4
	sMinX, sMinY, sMaxX, sMaxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for _, pt := range [4][2]float64{{0, 0}, {sourceW, 0}, {sourceW, sourceH}, {0, sourceH}} {
		x := m[0]*pt[0] + m[2]*pt[1] + m[4]
		y := m[1]*pt[0] + m[3]*pt[1] + m[5]
		if !finite(x) || !finite(y) {
			return nil, image.Rectangle{}
		}
		sMinX = math.Min(sMinX, x)
		sMinY = math.Min(sMinY, y)
		sMaxX = math.Max(sMaxX, x)
		sMaxY = math.Max(sMaxY, y)
	}
	pagePxRect := image.Rect(int(math.Floor(sMinX*scale)), int(math.Floor(sMinY*scale)), int(math.Ceil(sMaxX*scale)), int(math.Ceil(sMaxY*scale)))
	targetRect := rect.Intersect(pagePxRect)
	if targetRect.Empty() {
		return nil, image.Rectangle{}
	}
	vx, vy := float64(targetRect.Min.X)/scale, float64(targetRect.Min.Y)/scale
	tileW, tileH := float64(targetRect.Dx())/scale, float64(targetRect.Dy())/scale
	t := RasterMatrix{m[0], m[1], m[2], m[3], m[4] - vx, m[5] - vy}
	factor := math.Hypot(m[0], m[1])
	commands := clipRasterCommandsToViewport(page.Commands, t, factor, tileW, tileH, scale)
	if len(commands) == 0 {
		return nil, image.Rectangle{}
	}
	axisAligned := (math.Abs(m[0]) < 1e-12 || math.Abs(m[1]) < 1e-12) && (math.Abs(m[2]) < 1e-12 || math.Abs(m[3]) < 1e-12)
	covered := axisAligned && sMinX <= vx+1e-6 && sMaxX >= vx+tileW-1e-6 && sMinY <= vy+1e-6 && sMaxY >= vy+tileH-1e-6
	if !covered {
		p0 := t.Apply(RasterPoint{0, 0})
		p1 := t.Apply(RasterPoint{sourceW, 0})
		p2 := t.Apply(RasterPoint{sourceW, sourceH})
		p3 := t.Apply(RasterPoint{0, sourceH})
		pageClip := []RasterSegment{
			{Verb: RasterMove, End: p0},
			{Verb: RasterLine, End: p1},
			{Verb: RasterLine, End: p2},
			{Verb: RasterLine, End: p3},
			{Verb: RasterClose},
		}
		wrapped := make([]RasterCommand, 0, len(commands)+2)
		wrapped = append(wrapped, RasterCommand{Group: RasterGroupBegin, GroupAlpha: 255, Clip: pageClip})
		wrapped = append(wrapped, commands...)
		wrapped = append(wrapped, RasterCommand{Group: RasterGroupEnd})
		commands = wrapped
	}
	return &RasterPage{Width: tileW, Height: tileH, DPI: dpi, Commands: commands}, targetRect
}

// geometryPathToGfxPath 将库几何路径直接转换为gfxgo.Path，仅在含椭圆弧时展开曲线
// 入参: geometry 可选几何后端（无椭圆弧时可为nil）, path 几何路径
// 返回: gfxgo.Path 不可变路径, error 未知指令或展开错误
func geometryPathToGfxPath(geometry GeometryBackend, path GeometryPath) (gfxgo.Path, error) {
	if len(path) == 0 {
		return gfxgo.Path{}, nil
	}
	for _, s := range path {
		if s.Verb == GeometryArc {
			curves, ok := geometry.(GeometryCurves)
			if !ok {
				return gfxgo.Path{}, fmt.Errorf("geometry curves: %w", ErrBackendUnavailable)
			}
			var err error
			path, err = curves.Curves(path)
			if err != nil {
				return gfxgo.Path{}, err
			}
			break
		}
	}
	b := gfxPathBuilderPool.Get().(*gfxgo.PathBuilder)
	for _, s := range path {
		switch s.Verb {
		case GeometryMove:
			b.MoveTo(gfxgo.Pt(s.End.X, s.End.Y))
		case GeometryLine:
			b.LineTo(gfxgo.Pt(s.End.X, s.End.Y))
		case GeometryQuad:
			b.QuadTo(gfxgo.Pt(s.Control1.X, s.Control1.Y), gfxgo.Pt(s.End.X, s.End.Y))
		case GeometryCubic:
			b.CubicTo(gfxgo.Pt(s.Control1.X, s.Control1.Y), gfxgo.Pt(s.Control2.X, s.Control2.Y), gfxgo.Pt(s.End.X, s.End.Y))
		case GeometryClose:
			b.Close()
		default:
			b.Reset()
			gfxPathBuilderPool.Put(b)
			return gfxgo.Path{}, fmt.Errorf("unsupported raster geometry %d", s.Verb)
		}
	}
	built := b.BuildAndReset()
	gfxPathBuilderPool.Put(b)
	return built, nil
}

// buildRasterSegmentsToGfxPath 复用PathBuilder将光栅路径段切片零分配构造成不可变gfxgo.Path
// 入参: b 复用路径构造器, segments 光栅路径段
// 返回: gfxgo.Path 不可变路径, error 未知指令错误
func buildRasterSegmentsToGfxPath(b *gfxgo.PathBuilder, segments []RasterSegment) (gfxgo.Path, error) {
	if len(segments) == 0 {
		return gfxgo.Path{}, nil
	}
	for _, s := range segments {
		switch s.Verb {
		case RasterMove:
			b.MoveTo(gfxgo.Pt(s.End.X, s.End.Y))
		case RasterLine:
			b.LineTo(gfxgo.Pt(s.End.X, s.End.Y))
		case RasterQuad:
			b.QuadTo(gfxgo.Pt(s.Control1.X, s.Control1.Y), gfxgo.Pt(s.End.X, s.End.Y))
		case RasterCubic:
			b.CubicTo(gfxgo.Pt(s.Control1.X, s.Control1.Y), gfxgo.Pt(s.Control2.X, s.Control2.Y), gfxgo.Pt(s.End.X, s.End.Y))
		case RasterClose:
			b.Close()
		default:
			b.Reset()
			return gfxgo.Path{}, fmt.Errorf("unsupported path verb %d", s.Verb)
		}
	}
	return b.BuildAndReset(), nil
}

// rasterMatrixToGfx 将光栅仿射矩阵转换为gfxgo.Matrix
// 入参: m 光栅仿射矩阵
// 返回: gfxgo.Matrix 引擎变换矩阵
func rasterMatrixToGfx(m RasterMatrix) gfxgo.Matrix {
	return gfxgo.Affine(m[0], m[1], m[2], m[3], m[4], m[5])
}

// nativeGfxMeshPaint 判断网格是否可直接无损转换至gfxgo原生BVH网格着色器
// 入参: m 网格定义, localMat 局部变换矩阵
// 返回: gfxgo.Paint 原生网格着色器, bool 是否命中原生通道
func nativeGfxMeshPaint(m *MeshShading, localMat gfxgo.Matrix) (gfxgo.Paint, bool) {
	if m == nil {
		return gfxgo.Paint{}, false
	}
	tris := make([]gfxgo.MeshTriangle, len(m.Triangles))
	toVertex := func(v MeshVertex) (gfxgo.MeshVertex, bool) {
		if v.profile != nil || v.Alpha < 0 || v.Alpha > 1 {
			return gfxgo.MeshVertex{}, false
		}
		var col gfxgo.Color
		switch v.Space {
		case "", "RGB":
			if v.Values[0] < 0 || v.Values[0] > 1 || v.Values[1] < 0 || v.Values[1] > 1 || v.Values[2] < 0 || v.Values[2] > 1 {
				return gfxgo.MeshVertex{}, false
			}
			col = gfxgo.Color{R: float32(v.Values[0]), G: float32(v.Values[1]), B: float32(v.Values[2]), A: float32(v.Alpha)}
		case "GRAY", "Gray":
			if v.Values[0] < 0 || v.Values[0] > 1 {
				return gfxgo.MeshVertex{}, false
			}
			g := float32(v.Values[0])
			col = gfxgo.Color{R: g, G: g, B: g, A: float32(v.Alpha)}
		default:
			return gfxgo.MeshVertex{}, false
		}
		return gfxgo.MeshVertex{Pos: gfxgo.Pt(v.Point.X, v.Point.Y), Color: col}, true
	}
	for i, tri := range m.Triangles {
		a, okA := toVertex(tri[0])
		b, okB := toVertex(tri[1])
		c, okC := toVertex(tri[2])
		if !okA || !okB || !okC {
			return gfxgo.Paint{}, false
		}
		tris[i] = gfxgo.MeshTriangle{A: a, B: b, C: c}
	}
	var bg *gfxgo.Color
	if m.Background.A > 0 {
		c := gfxgo.FromPremulRGBA(m.Background)
		bg = &c
	}
	paint := gfxgo.MeshGradient(tris, bg)
	paint.Mesh.Matrix = localMat
	return paint, true
}

// rasterPaintToGfx 将光栅画刷转换为gfxgo.Paint，支持纯色、原生渐变、函数采样渐变及网格着色器
// 入参: p 光栅画刷, localMat 渐变局部附加变换矩阵
// 返回: gfxgo.Paint 引擎着色器, error 不支持的渐变类型错误
func rasterPaintToGfx(p RasterPaint, localMat gfxgo.Matrix) (gfxgo.Paint, error) {
	g := p.Gradient
	if g == nil {
		return gfxgo.Solid(gfxgo.FromPremulRGBA(p.Color)), nil
	}
	if g.Kind == RasterMesh {
		if meshPaint, ok := nativeGfxMeshPaint(g.Mesh, localMat); ok {
			return meshPaint, nil
		}
		sampler := g.Mesh.NewSampler()
		return gfxgo.ShaderPaint(func(pt gfxgo.Point) gfxgo.Color {
			return gfxgo.FromPremulRGBA(sampler.At(pt.X, pt.Y))
		}, localMat), nil
	}
	if g.Kind != RasterLinear && g.Kind != RasterRadial {
		return gfxgo.Paint{}, fmt.Errorf("unsupported gradient %d", g.Kind)
	}
	if g.Sample != nil || len(g.Stops) > 0 {
		spread := gfxgo.SpreadPad
		extStart, extEnd := true, true
		period := 0.0
		native := true
		if g.Spread != nil {
			extStart = g.Spread.Extend&1 != 0
			extEnd = g.Spread.Extend&2 != 0
			period = g.Spread.Period
			switch g.Spread.MapType {
			case "", "Direct":
				spread = gfxgo.SpreadPad
			case "Repeat":
				spread = gfxgo.SpreadRepeat
			case "Reflect":
				spread = gfxgo.SpreadReflect
			default:
				native = false
			}
		}
		if native {
			var stops []gfxgo.ColorStop
			if g.Sample == nil {
				stops = make([]gfxgo.ColorStop, len(g.Stops))
				for i, s := range g.Stops {
					stops[i] = gfxgo.ColorStop{Offset: s.Offset, Color: gfxgo.FromPremulRGBA(s.Color)}
				}
			}
			var paint gfxgo.Paint
			if g.Kind == RasterLinear {
				paint = gfxgo.LinearGradient(gfxgo.Pt(g.Start.X, g.Start.Y), gfxgo.Pt(g.End.X, g.End.Y), stops, spread)
			} else {
				paint = gfxgo.RadialGradient(gfxgo.Pt(g.Start.X, g.Start.Y), g.R0, gfxgo.Pt(g.End.X, g.End.Y), g.R1, stops, spread)
			}
			if g.Sample != nil {
				sampleFn := g.Sample
				paint.Gradient.Sample = func(t float64) gfxgo.Color {
					return gfxgo.FromPremulRGBA(sampleFn(t))
				}
				if g.Kind == RasterRadial && g.Spread == nil {
					bg := gfxgo.FromPremulRGBA(sampleFn(0))
					paint.Gradient.Background = &bg
				}
			} else if g.Kind == RasterRadial && g.Spread == nil {
				bg := stops[0].Color
				paint.Gradient.Background = &bg
			}
			paint.Gradient.Period = period
			paint.Gradient.ExtendStart = extStart
			paint.Gradient.ExtendEnd = extEnd
			paint.Gradient.Interp = gfxgo.GradientInterpPremul
			paint.Gradient.Matrix = localMat
			return paint, nil
		}
	}
	return gfxgo.ShaderPaint(func(pt gfxgo.Point) gfxgo.Color {
		return gfxgo.FromPremulRGBA(g.At(pt.X, pt.Y))
	}, localMat), nil
}

// findRasterGroupEnd 查找与起始透明组指令配对的结束指令索引
// 入参: commands 指令切片, begin 起始指令索引
// 返回: int 配对结束指令索引，未配对时返回切片末位
func findRasterGroupEnd(commands []RasterCommand, begin int) int {
	depth := 0
	for i := begin; i < len(commands); i++ {
		switch commands[i].Group {
		case RasterGroupBegin:
			depth++
		case RasterGroupEnd:
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return len(commands)
}

// release 归还一次性渲染期间借用的全部池化图像表面，幂等且nil安全
func (s *gfxCompiledScene) release() {
	if s == nil || len(s.pooledSurfaces) == 0 {
		return
	}
	for i, surf := range s.pooledSurfaces {
		if surf != nil {
			surf.Release()
			s.pooledSurfaces[i] = nil
		}
	}
	s.pooledSurfaces = nil
}

// canDirectGfxCompile 判断渲染器是否全部使用内置默认编译、几何与光栅后端，允许一步直录gfxgo.Scene
// 返回: DefaultBackend 默认光栅后端, bool 是否支持直录
func (r *Renderer) canDirectGfxCompile() (DefaultBackend, bool) {
	if r == nil {
		return DefaultBackend{}, false
	}
	b, ok := defaultRasterBackend(r.backends.Raster)
	if !ok {
		return DefaultBackend{}, false
	}
	switch c := r.backends.Compiler.(type) {
	case DefaultBackend, OFDCompiler:
	case *DefaultBackend:
		if c == nil {
			return DefaultBackend{}, false
		}
	case *OFDCompiler:
		if c == nil {
			return DefaultBackend{}, false
		}
	default:
		return DefaultBackend{}, false
	}
	switch g := r.backends.Geometry.(type) {
	case DefaultBackend:
	case *DefaultBackend:
		if g == nil {
			return DefaultBackend{}, false
		}
	default:
		return DefaultBackend{}, false
	}
	return b, true
}

// PreparePage 编译并准备当前配置的独立页面快照，按后端能力复用未修改指令
// 每次重新解释源页面，按内容使模板、签章、字体及样式派生数据失效
// 入参: page 源页面
// 返回: RasterScene 可重复绘制场景, error 编译或准备错误
func (r *Renderer) PreparePage(page *PageContent) (RasterScene, error) {
	return r.PreparePageContext(context.Background(), page)
}

// PreparePageContext 按取消上下文编译并准备当前配置的独立页面快照
// 入参: ctx 取消上下文，nil使用后台上下文, page 源页面
// 返回: RasterScene 可重复绘制场景, error 编译、准备或取消错误
func (r *Renderer) PreparePageContext(ctx context.Context, page *PageContent) (RasterScene, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.backends.Raster == nil {
		return nil, fmt.Errorf("raster scene: %w", ErrBackendUnavailable)
	}
	if b, ok := r.canDirectGfxCompile(); ok {
		compiled, err := b.compileDirectGfxScene(ctx, r, page, r.gfxSurfaceCache(), false)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			compiled.release()
			return nil, err
		}
		scene := &gfxRasterScene{backend: b, space: b.ColorSpace.gfxSpace()}
		scene.current.Store(compiled)
		return scene, nil
	}
	compiled, err := r.CompilePageContext(ctx, page)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if backend, ok := r.backends.Raster.(RasterSceneReuseBackend); ok {
		state, _ := r.backendStates[rasterPreparationKey{}].(rasterPreparationState)
		var previous RasterScene
		if sameBackend(state.backend, r.backends.Raster) {
			previous = state.scene
		}
		scene, err := backend.PrepareReuse(compiled, previous)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r.backendStates[rasterPreparationKey{}] = rasterPreparationState{backend: r.backends.Raster, scene: scene}
		return scene, nil
	}
	if preparer, ok := r.backends.Raster.(rasterContextPreparer); ok {
		scene, err := preparer.prepareContext(ctx, compiled)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return scene, nil
	}
	scene, err := PrepareRasterScene(r.backends.Raster, compiled)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return scene, nil
}

// compilePageGfxScene 编译页面为不可变gfxgo场景，全默认后端走一步直录，自定义编译或几何后端自动走CompilePage回退
// 入参: ctx 取消上下文, page 页面内容, b 默认光栅后端, surfaceCache 跨页图像表面缓存, transient 是否允许单次池化大Surface
// 返回: *gfxCompiledScene 预编译场景与像素尺寸, error 编译或取消错误
func (r *Renderer) compilePageGfxScene(ctx context.Context, page *PageContent, b DefaultBackend, surfaceCache *gfxSurfaceCache, transient bool) (*gfxCompiledScene, error) {
	if direct, ok := r.canDirectGfxCompile(); ok {
		return direct.compileDirectGfxScene(ctx, r, page, surfaceCache, transient)
	}
	compiled, err := r.CompilePageContext(ctx, page)
	if err != nil {
		return nil, err
	}
	return b.compileGfxSceneWithOptions(ctx, compiled, surfaceCache, transient)
}

// internalRasterBackend 获取矢量导出内部局部采样可用的光栅后端
// 返回: RasterBackend 光栅后端，未配置且非仅禁用图像输出时为nil
func (r *Renderer) internalRasterBackend() RasterBackend {
	if r.backends.Raster != nil {
		return r.backends.Raster
	}
	if r.rasterDisabled {
		return DefaultBackend{}
	}
	return nil
}

// Name 返回默认后端标识
// 返回: string 后端标识
func (DefaultBackend) Name() string { return "default" }

// OpenFont 使用独立字体后端读取字体度量
// 入参: data 字体数据
// 返回: FontMetrics 字体度量, error 解析错误
func (DefaultBackend) OpenFont(data []byte) (FontMetrics, error) {
	return (SFNTBackend{}).OpenFont(data)
}

// OpenFontByDigest 使用独立字体后端按可选摘要读取字体度量
// 入参: data 字体数据, digest 可选内容SHA-256摘要
// 返回: FontMetrics 字体度量, error 解析错误
func (DefaultBackend) OpenFontByDigest(data []byte, digest [32]byte) (FontMetrics, error) {
	return (SFNTBackend{}).OpenFontByDigest(data, digest)
}

// ResolveFont 使用独立字体后端解析字体来源
// 入参: r 渲染器, id 字体标识, exact 是否禁止无关回退
// 返回: ResolvedFont 字体与来源, error 解析错误
func (DefaultBackend) ResolveFont(r *Renderer, id string, exact bool) (ResolvedFont, error) {
	return (SFNTBackend{}).ResolveFont(r, id, exact)
}

// CompilePage 使用公共OFD语义编译器编译页面
// 入参: ctx 取消上下文, r 渲染器, page 页面内容
// 返回: *RasterPage 绘制页面, error 编译或取消错误
func (DefaultBackend) CompilePage(ctx context.Context, r *Renderer, page *PageContent) (*RasterPage, error) {
	if r == nil {
		return nil, fmt.Errorf("renderer is nil")
	}
	if page == nil {
		return nil, fmt.Errorf("page is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return (OFDCompiler{}).CompilePage(ctx, r, page)
}

// PageText 使用公共OFD语义编译器提取页面原文与坐标
// 入参: ctx 取消上下文, r 渲染器, page 页面内容
// 返回: *PageText 页面文字, error 提取或取消错误
func (DefaultBackend) PageText(ctx context.Context, r *Renderer, page *PageContent) (*PageText, error) {
	return (OFDCompiler{}).PageText(ctx, r, page)
}

// MeasureObject 使用公共OFD语义编译器计算对象精确范围与可选轮廓
// 入参: ctx 取消上下文, r 渲染器, object 对象, options 度量选项
// 返回: ObjectMeasurement 对象度量, error 度量或取消错误
func (DefaultBackend) MeasureObject(ctx context.Context, r *Renderer, object GraphicObject, options MeasureOptions) (ObjectMeasurement, error) {
	return (OFDCompiler{}).MeasureObject(ctx, r, object, options)
}

// Prepare 预编译只读光栅页面为不可变矢量场景，重复渲染时免去指令录制开销
// 入参: page 只读页面
// 返回: RasterScene 可重复绘制场景, error 准备错误
func (b DefaultBackend) Prepare(page *RasterPage) (RasterScene, error) {
	return b.prepareContext(context.Background(), page)
}

// Render 按取消上下文绘制已编译页面，不修改输入数据
// 入参: ctx 取消上下文, page 只读页面
// 返回: image.Image 图像, error 绘制或取消错误
func (b DefaultBackend) Render(ctx context.Context, page *RasterPage) (image.Image, error) {
	return b.renderTransientImage(ctx, page, nil)
}

// renderTransientImage 一次性编译并光栅化页面为独立RGBA图像，渲染完毕立即归还临时池化图像表面
// 入参: ctx 取消上下文, page 只读页面, surfaceCache 可选跨页共享图像Surface缓存
// 返回: image.Image 独立图像, error 绘制或取消错误
func (b DefaultBackend) renderTransientImage(ctx context.Context, page *RasterPage, surfaceCache *gfxSurfaceCache) (image.Image, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	compiled, err := b.compileGfxSceneWithOptions(ctx, page, surfaceCache, true)
	if err != nil {
		return nil, err
	}
	defer compiled.release()
	img := image.NewRGBA(image.Rect(0, 0, compiled.w, compiled.h))
	if err := gfxgo.RenderInto(ctx, compiled.scene, img, gfxgo.RenderOptions{
		ColorSpace: b.ColorSpace.gfxSpace(),
		Background: compiled.background,
		Workers:    renderTileWorkers(ctx),
		GlyphCache: gfxgo.DefaultGlyphCache(),
	}); err != nil {
		return nil, err
	}
	return img, nil
}

// renderCompiledImage 将已预编译的gfxCompiledScene光栅化为独立RGBA图像、返回不透明标志并释放临时池化表面
// 入参: ctx 取消上下文, rt 可选共享运行时, compiled 已编译场景
// 返回: *image.RGBA 独立图像, bool 是否全画布不透明, error 绘制或取消错误
func (b DefaultBackend) renderCompiledImage(ctx context.Context, rt *Runtime, compiled *gfxCompiledScene) (*image.RGBA, bool, error) {
	defer compiled.release()
	if rt != nil {
		defer rt.beginRender()()
	}
	workers := renderTileWorkers(ctx)
	if workers <= 0 && rt != nil {
		workers = rt.renderWorkers(0)
	}
	space := b.ColorSpace.gfxSpace()
	bg := compiled.background
	if bg == nil {
		bg = &gfxgo.Transparent
	}
	img := image.NewRGBA(image.Rect(0, 0, compiled.w, compiled.h))
	dstSurf := gfxgo.Surface{
		Width:    compiled.w,
		Height:   compiled.h,
		Stride:   img.Stride,
		Channels: 4,
		Format:   gfxgo.PixelRGBA8Premul,
		Space:    space,
		Data:     img.Pix,
	}
	if err := gfxgo.Render(ctx, compiled.scene, &dstSurf, gfxgo.RenderOptions{
		ColorSpace: space,
		Background: bg,
		Workers:    workers,
		GlyphCache: gfxgo.DefaultGlyphCache(),
	}); err != nil {
		return nil, false, err
	}
	return img, dstSurf.Opaque, nil
}

// renderCompiledPooled 将已预编译的gfxCompiledScene光栅化至共享gfxgo.Surface池（超大画布按需精确分配用完直交GC）并返回不透明标志
// 入参: ctx 取消上下文, rt 可选共享运行时, compiled 已编译场景
// 返回: *image.RGBA 目标画布, bool 是否全画布不透明, func() 画布归还回调, error 绘制或取消错误
func (b DefaultBackend) renderCompiledPooled(ctx context.Context, rt *Runtime, compiled *gfxCompiledScene) (*image.RGBA, bool, func(), error) {
	defer compiled.release()
	if rt != nil {
		defer rt.beginRender()()
	}
	workers := renderTileWorkers(ctx)
	if workers <= 0 && rt != nil {
		workers = rt.renderWorkers(0)
	}
	space := b.ColorSpace.gfxSpace()
	bg := compiled.background
	if bg == nil {
		bg = &gfxgo.Transparent
	}
	if int64(compiled.w) > renderRGBAPoolLimit/4/int64(max(1, compiled.h)) {
		buf := image.NewRGBA(image.Rect(0, 0, compiled.w, compiled.h))
		dstSurf := gfxgo.Surface{
			Width:    compiled.w,
			Height:   compiled.h,
			Stride:   buf.Stride,
			Channels: 4,
			Format:   gfxgo.PixelRGBA8Premul,
			Space:    space,
			Data:     buf.Pix,
		}
		if err := gfxgo.Render(ctx, compiled.scene, &dstSurf, gfxgo.RenderOptions{
			ColorSpace: space,
			Background: bg,
			Workers:    workers,
			GlyphCache: gfxgo.DefaultGlyphCache(),
		}); err != nil {
			return nil, false, nil, err
		}
		return buf, dstSurf.Opaque, noopRenderRelease, nil
	}
	dstSurf, err := gfxgo.AcquireSurface(compiled.w, compiled.h, gfxgo.PixelRGBA8Premul, space)
	if err != nil {
		return nil, false, nil, err
	}
	if err := gfxgo.Render(ctx, compiled.scene, dstSurf, gfxgo.RenderOptions{
		ColorSpace: space,
		Background: bg,
		Workers:    workers,
		GlyphCache: gfxgo.DefaultGlyphCache(),
	}); err != nil {
		dstSurf.Release()
		return nil, false, nil, err
	}
	return dstSurf.AsRGBA(), dstSurf.Opaque, dstSurf.Release, nil
}

// RenderInto 按取消上下文在调用方独占的紧密RGBA缓冲中重新绘制，不修改页面或保留缓冲
// 入参: ctx 取消上下文, page 只读页面, target 原点为零且尺寸匹配的目标缓冲
// 返回: error 参数、取消或绘制错误
func (b DefaultBackend) RenderInto(ctx context.Context, page *RasterPage, target *image.RGBA) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	w, h, err := page.PixelSize()
	if err != nil {
		return err
	}
	if target == nil || target.Rect != image.Rect(0, 0, w, h) || target.Stride != 4*w || len(target.Pix) < 4*w*h {
		return fmt.Errorf("invalid raster target buffer")
	}
	compiled, err := b.compileGfxSceneWithOptions(ctx, page, nil, true)
	if err != nil {
		return err
	}
	defer compiled.release()
	bg := compiled.background
	if bg == nil {
		bg = &gfxgo.Transparent
	}
	return gfxgo.RenderInto(ctx, compiled.scene, target, gfxgo.RenderOptions{
		ColorSpace: b.ColorSpace.gfxSpace(),
		Background: bg,
		Workers:    renderTileWorkers(ctx),
		GlyphCache: gfxgo.DefaultGlyphCache(),
	})
}

// prepareContext 按取消上下文预编译只读页面为不可变gfxRasterScene
// 入参: ctx 取消上下文, page 只读页面
// 返回: RasterScene 预编译场景, error 编译或取消错误
func (b DefaultBackend) prepareContext(ctx context.Context, page *RasterPage) (RasterScene, error) {
	compiled, err := b.compileGfxScene(ctx, page)
	if err != nil {
		return nil, err
	}
	scene := &gfxRasterScene{backend: b, space: b.ColorSpace.gfxSpace()}
	scene.current.Store(compiled)
	return scene, nil
}

// compileGfxScene 将只读RasterPage录制成不可变gfxgo.Scene
// 入参: ctx 取消上下文, page 只读页面
// 返回: *gfxCompiledScene 预编译场景与像素尺寸, error 校验、录制或取消错误
func (b DefaultBackend) compileGfxScene(ctx context.Context, page *RasterPage) (*gfxCompiledScene, error) {
	return b.compileGfxSceneWithOptions(ctx, page, nil, false)
}

// compileGfxSceneWithOptions 将只读RasterPage录制成不可变gfxgo.Scene并按需启用跨页Surface缓存与临时池化
// 入参: ctx 取消上下文, page 只读页面, surfaceCache 可选跨页共享图像Surface缓存, transient 是否允许单次池化大Surface
// 返回: *gfxCompiledScene 预编译场景与像素尺寸, error 校验、录制或取消错误
func (b DefaultBackend) compileGfxSceneWithOptions(ctx context.Context, page *RasterPage, surfaceCache *gfxSurfaceCache, transient bool) (*gfxCompiledScene, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w, h, err := page.PixelSize()
	if err != nil {
		return nil, err
	}
	scale := page.DPI / 25.4
	pxScale := gfxgo.Scale(scale, scale)
	bg, commands := extractSceneBackground(page, w, h, scale)
	rec := gfxRecorderPool.Get().(*gfxgo.Recorder)
	rec.Reset()
	state := &gfxRecordState{
		surfaceCache: surfaceCache,
		transient:    transient,
		batchExport:  batchRasterExportFromContext(ctx),
	}
	ok := false
	defer func() {
		if !ok {
			rec.Reset()
			gfxRecorderPool.Put(rec)
			for _, surf := range state.pooledSurfaces {
				if surf != nil {
					surf.Release()
				}
			}
		}
	}()
	if err := b.recordRasterCommands(ctx, rec, page, commands, scale, pxScale, h, state); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	scene := rec.Finish()
	gfxRecorderPool.Put(rec)
	ok = true
	return &gfxCompiledScene{scene: scene, background: bg, w: w, h: h, pooledSurfaces: state.pooledSurfaces}, nil
}

// compileDirectGfxScene 一步将OFD页面语义直接录制为不可变gfxgo.Scene，免除中间RasterCommand切片与二次转译
// 入参: ctx 取消上下文, r 渲染器, page 页面内容, surfaceCache 可选跨页共享图像Surface缓存, transient 是否允许单次池化大Surface
// 返回: *gfxCompiledScene 预编译场景与像素尺寸, error 编译、录制或取消错误
func (b DefaultBackend) compileDirectGfxScene(ctx context.Context, r *Renderer, page *PageContent, surfaceCache *gfxSurfaceCache, transient bool) (*gfxCompiledScene, error) {
	if r == nil {
		return nil, fmt.Errorf("renderer is nil")
	}
	if page == nil {
		return nil, fmt.Errorf("page is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.compatibility.Validate(); err != nil {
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
	w, h, err := (&RasterPage{Width: box.W, Height: box.H, DPI: r.dpi}).PixelSize()
	if err != nil {
		return nil, err
	}
	c, err := newSemanticCompiler(r)
	if err != nil {
		return nil, err
	}
	scale := r.dpi / 25.4
	pxScale := gfxgo.Scale(scale, scale)
	rec := gfxRecorderPool.Get().(*gfxgo.Recorder)
	rec.Reset()
	state := &gfxRecordState{
		surfaceCache: surfaceCache,
		transient:    transient,
		batchExport:  batchRasterExportFromContext(ctx),
	}
	ok := false
	defer func() {
		if !ok {
			rec.Reset()
			gfxRecorderPool.Put(rec)
			for _, surf := range state.pooledSurfaces {
				if surf != nil {
					surf.Release()
				}
			}
		}
	}()
	c.gfxRec = rec
	c.gfxScale = scale
	c.gfxPxScale = pxScale
	c.gfxPageW = box.W
	c.gfxPageH = box.H
	c.gfxPixelH = h
	c.gfxState = state
	c.gfxNonSRGB = !b.ColorSpace.gfxSpace().IsSRGB()
	if box.X != 0 || box.Y != 0 {
		shift := TranslationMatrix(-box.X, -box.Y)
		c.patternPage = &shift
	}
	var bg *gfxgo.Color
	if !r.transparentBackground {
		white := gfxgo.White
		bg = &white
	}
	if err := r.WalkPageContext(ctx, page, c); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.OnPageText != nil {
		r.OnPageText(page, &c.text)
	}
	scene := rec.Finish()
	gfxRecorderPool.Put(rec)
	ok = true
	return &gfxCompiledScene{scene: scene, background: bg, w: w, h: h, pooledSurfaces: state.pooledSurfaces}, nil
}

// recordRasterCommands 将RasterCommand序列录制为gfxgo场景指令并支持嵌套透明组与裁剪
// 入参: ctx 取消上下文, rec 场景录制器, page 页面定义, commands 指令切片, scale 像素每毫米比例, pxScale 像素缩放矩阵, pageH 页面像素高, state 录制状态
// 返回: error 录制或取消错误
func (b DefaultBackend) recordRasterCommands(ctx context.Context, rec *gfxgo.Recorder, page *RasterPage, commands []RasterCommand, scale float64, pxScale gfxgo.Matrix, pageH int, state *gfxRecordState) error {
	pb := gfxPathBuilderPool.Get().(*gfxgo.PathBuilder)
	defer func() {
		pb.Reset()
		gfxPathBuilderPool.Put(pb)
	}()
	for i := 0; i < len(commands); i++ {
		if i&31 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		cmd := commands[i]
		if cmd.Group == RasterGroupBegin {
			end := findRasterGroupEnd(commands, i)
			if cmd.GroupAlpha == 0 || end <= i+1 || (cmd.Clip != nil && len(cmd.Clip) == 0) {
				i = end
				continue
			}
			var clipPath gfxgo.Path
			if len(cmd.Clip) > 0 {
				var err error
				clipPath, err = buildRasterSegmentsToGfxPath(pb, cmd.Clip)
				if err != nil {
					return err
				}
			}
			if cmd.GroupAlpha == 255 && cmd.GroupBlend == RasterBlendNormal {
				if !clipPath.Empty() {
					rec.SetMatrix(pxScale)
					rec.PushClip(clipPath, gfxgo.FillNonZero)
					if err := b.recordRasterCommands(ctx, rec, page, commands[i+1:end], scale, pxScale, pageH, state); err != nil {
						return err
					}
					rec.PopClip()
				} else {
					if err := b.recordRasterCommands(ctx, rec, page, commands[i+1:end], scale, pxScale, pageH, state); err != nil {
						return err
					}
				}
				i = end
				continue
			}
			spec := gfxgo.LayerSpec{
				Opacity:  new(float32(cmd.GroupAlpha) / 255.0),
				Blend:    rasterBlendToGfx(cmd.GroupBlend),
				Isolated: true,
				Clip:     clipPath,
				ClipRule: gfxgo.FillNonZero,
			}
			rec.SetMatrix(pxScale)
			rec.PushLayer(spec)
			if err := b.recordRasterCommands(ctx, rec, page, commands[i+1:end], scale, pxScale, pageH, state); err != nil {
				return err
			}
			rec.PopLayer()
			i = end
			continue
		}
		if cmd.Group == RasterGroupEnd {
			continue
		}
		if cmd.Clip != nil && len(cmd.Clip) == 0 {
			continue
		}
		hasClip := len(cmd.Clip) > 0
		if hasClip {
			clipPath, err := buildRasterSegmentsToGfxPath(pb, cmd.Clip)
			if err != nil {
				return err
			}
			rec.SetMatrix(pxScale)
			rec.PushClip(clipPath, gfxgo.FillNonZero)
		}
		if cmd.Image != nil {
			surf, bounds, err := acquireRasterImageSurface(ctx, cmd, state)
			if err != nil {
				return fmt.Errorf("raster image %d: %w", i, err)
			}
			pm := page.PixelTransform(cmd.Transform, pageH)
			filter := gfxgo.FilterAuto
			if baseimage.UseNearestNeighbor(bounds, [6]float64(pm), cmd.Interpolate) {
				filter = gfxgo.FilterNearest
			}
			m := pxScale.Mul(rasterMatrixToGfx(cmd.Transform))
			if bounds.Min.X != 0 || bounds.Min.Y != 0 {
				m = m.Mul(gfxgo.Translate(float64(bounds.Min.X), float64(bounds.Min.Y)))
			}
			surf, bounds, m, err = downsampleGfxSurfaceForDisplay(ctx, surf, bounds, m, pm, filter, state)
			if err != nil {
				return fmt.Errorf("raster image %d: %w", i, err)
			}
			rec.SetMatrix(m)
			rec.DrawImage(surf, gfxgo.RectXYWH(0, 0, float64(bounds.Dx()), float64(bounds.Dy())), filter, 1)
			if hasClip {
				rec.PopClip()
			}
			continue
		}
		if len(cmd.Path) == 0 || (cmd.Paint.Gradient == nil && cmd.Paint.Color.A == 0) {
			if hasClip {
				rec.PopClip()
			}
			continue
		}
		if cmd.Stroke != nil {
			options := *cmd.Stroke
			if err := validateStrokeOptions(options); err != nil {
				return err
			}
			localGfxMat := rasterMatrixToGfx(cmd.Transform)
			paintMat := gfxgo.Identity()
			if cmd.Paint.Gradient != nil {
				paintMat = localGfxMat
			}
			paint, err := rasterPaintToGfx(cmd.Paint, paintMat)
			if err != nil {
				return fmt.Errorf("raster command %d: %w", i, err)
			}
			rawPath, err := buildRasterSegmentsToGfxPath(pb, cmd.Path)
			if err != nil {
				return fmt.Errorf("raster command %d: %w", i, err)
			}
			pagePath := rawPath
			if !localGfxMat.IsIdentity() {
				pagePath = rawPath.Transform(localGfxMat)
			}
			style := gfxStrokeStyleFromOptions(options)
			if style.Tolerance <= 0 {
				style.Tolerance = max(0.002, 0.25/scale)
			}
			rec.SetMatrix(pxScale)
			rec.Stroke(pagePath, style, paint)
			if hasClip {
				rec.PopClip()
			}
			continue
		}
		p, err := buildRasterSegmentsToGfxPath(pb, cmd.Path)
		if err != nil {
			return fmt.Errorf("raster command %d: %w", i, err)
		}
		paint, err := rasterPaintToGfx(cmd.Paint, gfxgo.Identity())
		if err != nil {
			return fmt.Errorf("raster command %d: %w", i, err)
		}
		rule := gfxgo.FillNonZero
		if cmd.EvenOdd {
			rule = gfxgo.FillEvenOdd
		}
		rec.SetMatrix(pxScale.Mul(rasterMatrixToGfx(cmd.Transform)))
		rec.Fill(p, rule, paint)
		if hasClip {
			rec.PopClip()
		}
	}
	return nil
}

// PixelSize 检查页面尺寸并计算目标像素大小，合法正尺寸至少保留一个像素，仅防护整型像素缓冲乘法溢出
// 返回: int 宽度, int 高度, error 无效尺寸
func (p *RasterPage) PixelSize() (int, int, error) {
	if p == nil || !rasterPositive(p.Width) || !rasterPositive(p.Height) || !rasterPositive(p.DPI) {
		return 0, 0, fmt.Errorf("invalid raster page size or DPI")
	}
	scale := p.DPI / 25.4
	if !rasterPositive(scale) {
		return 0, 0, fmt.Errorf("invalid raster page size or DPI")
	}
	w, h := math.Max(1, math.Floor(p.Width*scale+0.5)), math.Max(1, math.Floor(p.Height*scale+0.5))
	if !rasterPositive(w) || !rasterPositive(h) || w > float64(math.MaxInt) || h > float64(math.MaxInt) || !finite(w*h) {
		return 0, 0, fmt.Errorf("invalid raster pixel dimensions: %g x %g", w, h)
	}
	iw, ih := int(w), int(h)
	if iw <= 0 || ih <= 0 || int64(iw) > int64(math.MaxInt/4)/int64(ih) {
		return 0, 0, fmt.Errorf("invalid raster pixel dimensions: %g x %g", w, h)
	}
	return iw, ih, nil
}

// Bounds 度量已编译指令的页面坐标范围，不重新定位文字或读取图片像素
// 包含描边、指令裁剪与透明组裁剪，跳过零透明度或空裁剪透明组，不应用页面边界，不排除图片透明像素或渐变透明区域
// 入参: geometry 几何后端
// 返回: Box 毫米坐标范围, error 几何或指令错误
func (p *RasterPage) Bounds(geometry GeometryBackend) (Box, error) {
	return p.BoundsContext(context.Background(), geometry)
}

// BoundsContext 按上下文度量只读绘制指令，取消或失败时不返回部分范围
// 入参: ctx 取消上下文, geometry 几何后端
// 返回: Box 毫米坐标范围, error 取消、几何或指令错误
func (p *RasterPage) BoundsContext(ctx context.Context, geometry GeometryBackend) (Box, error) {
	if err := ctx.Err(); err != nil {
		return Box{}, err
	}
	if p == nil {
		return Box{}, fmt.Errorf("invalid raster page")
	}
	if geometry == nil {
		return Box{}, fmt.Errorf("raster bounds: %w", ErrBackendUnavailable)
	}
	var box Box
	var groupClips []GeometryPath
	activeGroupClips := 0
	for index := 0; index < len(p.Commands); index++ {
		if err := ctx.Err(); err != nil {
			return Box{}, err
		}
		command := p.Commands[index]
		if command.Group == RasterGroupBegin {
			for _, segment := range command.Clip {
				if segment.Verb > RasterClose {
					return Box{}, fmt.Errorf("raster command %d bounds: unsupported raster clip verb %d", index, segment.Verb)
				}
			}
			if command.GroupAlpha == 0 || command.Clip != nil && len(command.Clip) == 0 {
				index = findRasterGroupEnd(p.Commands, index)
				continue
			}
			var clip GeometryPath
			if len(command.Clip) > 0 {
				clip = geometryFromRaster(command.Clip)
				activeGroupClips++
			}
			groupClips = append(groupClips, clip)
			continue
		}
		if command.Group == RasterGroupEnd {
			if n := len(groupClips); n > 0 {
				if len(groupClips[n-1]) > 0 {
					activeGroupClips--
				}
				groupClips = groupClips[:n-1]
			}
			continue
		}
		path, err := rasterCommandGeometry(geometry, command)
		if err == nil && len(path) > 0 && activeGroupClips > 0 {
			if command.Image == nil && command.Stroke == nil && command.EvenOdd && command.Clip == nil {
				path, err = geometry.Normalize(path, true)
			}
			for _, clip := range groupClips {
				if err != nil || len(path) == 0 {
					break
				}
				if len(clip) == 0 {
					continue
				}
				path, err = clipGeometry(geometry, path, &clip)
			}
		}
		if err == nil {
			var bounds Box
			bounds, err = geometry.Bounds(path)
			box = unionTextBox(box, bounds)
		}
		if err != nil {
			return Box{}, fmt.Errorf("raster command %d bounds: %w", index, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return Box{}, err
	}
	return box, nil
}

// PixelTransform 将页面毫米变换转换为像素变换，保留尺寸取整后的原点位置
// 入参: m 局部到页面变换, height 目标像素高度
// 返回: RasterMatrix 局部到像素变换
func (p *RasterPage) PixelTransform(m RasterMatrix, height int) RasterMatrix {
	scale := p.DPI / 25.4
	for i := range m {
		m[i] *= scale
	}
	m[5] += float64(height) - p.Height*scale
	return m
}

// Apply 将局部点映射到目标坐标
// 入参: p 局部点
// 返回: RasterPoint 目标点
func (m RasterMatrix) Apply(p RasterPoint) RasterPoint {
	return RasterPoint{m[0]*p.X + m[2]*p.Y + m[4], m[1]*p.X + m[3]*p.Y + m[5]}
}

// Inverse 求有限逆矩阵，复用几何变换的溢出、下溢及相消处理
// 返回: RasterMatrix 逆矩阵, error 无效矩阵
func (m RasterMatrix) Inverse() (RasterMatrix, error) {
	inverse, ok := MatrixFromValues([6]float64(m)).Invert()
	if !ok {
		return RasterMatrix{}, fmt.Errorf("invalid raster transform")
	}
	return RasterMatrix(inverse.Values()), nil
}

// At 采样局部坐标下的渐变，使用预乘颜色插值
// 入参: x 横坐标, y 纵坐标
// 返回: color.RGBA 采样颜色
func (g *RasterGradient) At(x, y float64) color.RGBA {
	if g.Kind == RasterMesh {
		return g.Mesh.At(x, y)
	}
	dx, dy := g.End.X-g.Start.X, g.End.Y-g.Start.Y
	px, py := x-g.Start.X, y-g.Start.Y
	t := 0.0
	if g.Kind == RasterRadial {
		dr := g.R1 - g.R0
		a, b, c := dx*dx+dy*dy-dr*dr, -2*(px*dx+py*dy+g.R0*dr), px*px+py*py-g.R0*g.R0
		if g.Spread == nil {
			t = rasterRadialPosition(a, b, c, g.R0, dr)
		} else if math.Hypot(dx, dy) < math.Abs(dr) {
			d := b*b - 4*a*c
			if a == 0 || !(d >= 0) {
				return color.RGBA{}
			}
			t = (-b - math.Copysign(math.Sqrt(d), dr)) / (2 * a)
		} else {
			var ok bool
			t, ok = rasterRadialDomain(a, b, c, g.R0, dr, g.Spread.Extend)
			if !ok {
				return color.RGBA{}
			}
		}
	} else if length := dx*dx + dy*dy; length > 0 {
		t = (px*dx + py*dy) / length
	}
	if spread := g.Spread; spread != nil {
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return color.RGBA{}
		}
		if t < 0 && spread.Extend&1 == 0 || t > 1 && spread.Extend&2 == 0 {
			return color.RGBA{}
		}
		period := spread.Period
		if period <= 0 {
			period = 1
		}
		switch spread.MapType {
		case "Repeat":
			t = math.Mod(t, period)
			if t < 0 {
				t += period
			}
			t /= period
		case "Reflect":
			t = reflectShdPosition(math.Mod(t, 2*period) / period)
		}
	}
	return g.colorAt(t)
}

// colorAt 插值有序颜色节点
// 入参: t 渐变位置
// 返回: color.RGBA 预乘颜色
func (g *RasterGradient) colorAt(t float64) color.RGBA {
	if math.IsNaN(t) {
		return color.RGBA{}
	}
	if g.Sample != nil {
		return g.Sample(t)
	}
	if len(g.Stops) == 0 {
		return color.RGBA{}
	}
	if t <= g.Stops[0].Offset {
		return g.Stops[0].Color
	}
	for i := 1; i < len(g.Stops); i++ {
		before, after := g.Stops[i-1], g.Stops[i]
		if t < after.Offset {
			u := uint32((t-before.Offset)/(after.Offset-before.Offset)*65535 + 0.5)
			blend := func(a, b uint8) uint8 { return uint8(((65535-u)*uint32(a)*257 + u*uint32(b)*257) >> 24) }
			return color.RGBA{blend(before.Color.R, after.Color.R), blend(before.Color.G, after.Color.G), blend(before.Color.B, after.Color.B), blend(before.Color.A, after.Color.A)}
		}
	}
	return g.Stops[len(g.Stops)-1].Color
}

// Render 绘制固定快照
// 返回: image.Image 独立图像, error 绘制错误
func (s *rasterScene) Render() (image.Image, error) {
	return s.backend.Render(context.Background(), s.page)
}

// Render 绘制预编译矢量场景，返回独立图像
// 返回: image.Image 独立图像, error 绘制错误
func (s *gfxRasterScene) Render() (image.Image, error) {
	return s.renderContext(context.Background())
}

// Update 按新页面重新编译矢量场景，失败时保留原场景不变
// 入参: page 新的只读页面
// 返回: error 编译错误
func (s *gfxRasterScene) Update(page *RasterPage) error {
	compiled, err := s.backend.compileGfxScene(context.Background(), page)
	if err != nil {
		return err
	}
	s.current.Store(compiled)
	return nil
}

// renderContext 按取消上下文将预编译矢量场景光栅化为独立RGBA图像
// 入参: ctx 取消上下文
// 返回: image.Image 独立图像, error 绘制或取消错误
func (s *gfxRasterScene) renderContext(ctx context.Context) (image.Image, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cur := s.current.Load()
	img := image.NewRGBA(image.Rect(0, 0, cur.w, cur.h))
	if err := gfxgo.RenderInto(ctx, cur.scene, img, gfxgo.RenderOptions{
		ColorSpace: s.space,
		Background: cur.background,
		Workers:    renderTileWorkers(ctx),
		GlyphCache: gfxgo.DefaultGlyphCache(),
	}); err != nil {
		return nil, err
	}
	return img, nil
}

// renderPooledContext 按取消上下文将预编译矢量场景光栅化至共享gfxgo.Surface池（超大画布用完直交GC）并返回不透明标志
// 入参: ctx 取消上下文
// 返回: *image.RGBA 临时画布, bool 是否全画布不透明, func() 归还回调, error 绘制或取消错误
func (s *gfxRasterScene) renderPooledContext(ctx context.Context) (*image.RGBA, bool, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, nil, err
	}
	cur := s.current.Load()
	bg := cur.background
	if bg == nil {
		bg = &gfxgo.Transparent
	}
	if int64(cur.w) > renderRGBAPoolLimit/4/int64(max(1, cur.h)) {
		buf := image.NewRGBA(image.Rect(0, 0, cur.w, cur.h))
		dstSurf := gfxgo.Surface{
			Width:    cur.w,
			Height:   cur.h,
			Stride:   buf.Stride,
			Channels: 4,
			Format:   gfxgo.PixelRGBA8Premul,
			Space:    s.space,
			Data:     buf.Pix,
		}
		if err := gfxgo.Render(ctx, cur.scene, &dstSurf, gfxgo.RenderOptions{
			ColorSpace: s.space,
			Background: bg,
			Workers:    renderTileWorkers(ctx),
			GlyphCache: gfxgo.DefaultGlyphCache(),
		}); err != nil {
			return nil, false, nil, err
		}
		return buf, dstSurf.Opaque, noopRenderRelease, nil
	}
	dstSurf, err := gfxgo.AcquireSurface(cur.w, cur.h, gfxgo.PixelRGBA8Premul, s.space)
	if err != nil {
		return nil, false, nil, err
	}
	if err := gfxgo.Render(ctx, cur.scene, dstSurf, gfxgo.RenderOptions{
		ColorSpace: s.space,
		Background: bg,
		Workers:    renderTileWorkers(ctx),
		GlyphCache: gfxgo.DefaultGlyphCache(),
	}); err != nil {
		dstSurf.Release()
		return nil, false, nil, err
	}
	return dstSurf.AsRGBA(), dstSurf.Opaque, dstSurf.Release, nil
}

// gfxSpace 转换为gfxgo光栅色彩空间：默认与Linear对应编码值直接混合（gfxgo.SRGB），SRGB对应线性光混合（gfxgo.LinearSRGB）
// 返回: gfxgo.ColorSpace 目标色彩空间
func (s RasterColorSpace) gfxSpace() gfxgo.ColorSpace {
	switch s.kind {
	case rasterColorSpaceSRGB:
		return gfxgo.LinearSRGB()
	case rasterColorSpaceGamma:
		if finite(s.gamma) && s.gamma > 0 {
			return gfxgo.GammaColorSpace(s.gamma)
		}
	}
	return gfxgo.SRGB()
}
