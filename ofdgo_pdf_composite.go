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
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	"github.com/xiaoqidun/pdfgo"
)

// 图案标记保留设备四色通道及非零对象形状
const (
	pdfTransferChannels uint8 = 15
	pdfTransferShape    uint8 = 16
)

// pdfCompositeTileSize 限定单次合成块的像素边长，128x128配合16B预乘像素可完整驻留L2缓存
const pdfCompositeTileSize = 128

// NRGBA输出缓冲按2的幂次分档复用边界与文档级并发共享池上限
const (
	pdfCompositeNRGBAMinBucket = 12
	pdfCompositeNRGBAMaxBucket = 25
	pdfCompositeNRGBABuckets   = pdfCompositeNRGBAMaxBucket - pdfCompositeNRGBAMinBucket + 1
	pdfCompositeNRGBAMaxBytes  = 1 << pdfCompositeNRGBAMaxBucket
	pdfCompositeNRGBAPoolCap   = 48 << 20
	pdfCompositeLocalNRGBAMax  = 2 << 20
)

// 页面收集阶段统计的合成特性位标记，无相关特性时单遍直通跳过离屏合成扫描
const (
	pdfCompositeFlagOverprint uint32 = 1 << iota
	pdfCompositeFlagTransfer
	pdfCompositeFlagBlend
	pdfCompositeFlagSoftMask
	pdfCompositeFlagComplexPaint
	pdfCompositeFlagGroup
	pdfCompositeFlagForm
	pdfCompositeFlagDualAlpha
	pdfCompositeFlagColorConv
)

// pdfCompositeScratchPool 全局复用局部合成临时缓冲，消除反复分配与大块清零开销
var pdfCompositeScratchPool = sync.Pool{
	New: func() any { return &pdfCompositeScratch{} },
}

// pdfCompositeTilePool 全局复用双精度合成瓦片像素主缓冲
var pdfCompositeTilePool sync.Pool

// pdfCompositeTileRGBA32FPool 全局复用16字节预乘单精度瓦片主缓冲
var pdfCompositeTileRGBA32FPool sync.Pool

// pdfCompositeTile32PPool 全局复用24字节预乘单精度瓦片主缓冲
var pdfCompositeTile32PPool sync.Pool

// pdfCompositeNRGBABucketPools 按2的幂次分档全局复用局部合成NRGBA像素缓冲
var pdfCompositeNRGBABucketPools [pdfCompositeNRGBABuckets]sync.Pool

// pdfNodeArenaPool 跨文档与工作协程复用已清零的图元节点块分配器
var pdfNodeArenaPool = sync.Pool{
	New: func() any { return &pdfNodeArena{} },
}

// pdfTextKnockoutGroup 只读复用的文字挖空组标记常量，避免每个挖空文字对象堆分配
var pdfTextKnockoutGroup = pdfgo.GroupMark{Alpha: 1, Knockout: true}

// pdfMask32Entry 保存单精度软蒙版的三态结果，支持恒0跳过与恒1无蒙版快路
type pdfMask32Entry struct {
	data     []float32
	constVal float32
	isConst  bool
}

// pdfCompositeTileWorkerBuf 绑定至工作线程的可复用单精度合成缓冲，避免GC清空引发重复清零
type pdfCompositeTileWorkerBuf struct {
	scratch   *pdfCompositeScratch
	rgba32f   []codecpdf.RGBA32F
	pixels32p []codecpdf.CompositePixel32P
}

// pdfCompositeLocalBuf 保存单个页面工作协程独占的无锁可复用局部合成缓冲，消除跨页并发锁争用
type pdfCompositeLocalBuf struct {
	scratch     *pdfCompositeScratch
	scratchBusy bool
	tileRGBA32F []codecpdf.RGBA32F
	rgba32fBusy bool
	tile32P     []codecpdf.CompositePixel32P
	tile32PBusy bool
	tile64      []pdfCompositePixel
	tile64Busy  bool
	nrgbaPix    []byte
	nrgbaBusy   bool
}

// pdfNodeArena 为单个页面工作协程提供跨页复用的图元节点块分配器，每页结束清零指针并复用底层内存
type pdfNodeArena struct {
	nodes       []pdfCompositeNode
	nodesInUse  bool
	textChunks  [][]pdfgo.TextMark
	textIdx     int
	pathChunks  [][]pdfgo.PathMark
	pathIdx     int
	imageChunks [][]pdfgo.ImageMark
	imageIdx    int
	groupChunks [][]pdfgo.GroupMark
	groupIdx    int
	opsChunks   [][]pdfgo.PathOp
	opsIdx      int
	ptsChunks   [][]pdfgo.Point
	ptsIdx      int
	glyphChunks [][]pdfgo.Glyph
	glyphIdx    int
	posChunks   [][]pdfgo.Point
	posIdx      int
}

// pdfMaskLumEntry 保存软蒙版Luminosity三通道直接映射缓存条目
type pdfMaskLumEntry struct {
	k0, k1, k2 uint32
	val        float32
	gen        uint32
}

// pdfMaskAlphaEntry 保存软蒙版单通道直接映射缓存条目
type pdfMaskAlphaEntry struct {
	key uint32
	val float32
	gen uint32
}

// pdfColorSamplerEntry 保存渐变参数到混合颜色的直接映射缓存条目
type pdfColorSamplerEntry struct {
	key uint64
	val [4]float64
	gen uint32
}

// pdfCompositePool 绑定至文档导入会话的细粒度分锁长驻分档缓冲池，跨页面与并发瓦片无缝复用并免疫GC抖动清空
type pdfCompositePool struct {
	runtime       *Runtime
	nrgbaCap      int64
	scratchMu     sync.Mutex
	scratches     []*pdfCompositeScratch
	tileMu        sync.Mutex
	tileRGBA32Fs  [][]codecpdf.RGBA32F
	tile32Ps      [][]codecpdf.CompositePixel32P
	tile64s       [][]pdfCompositePixel
	nrgbaMu       [pdfCompositeNRGBABuckets]sync.Mutex
	nrgbaBuckets  [pdfCompositeNRGBABuckets][][]byte
	nrgbaBytes    atomic.Int64
	slotMu        sync.Mutex
	parallelSlots []*pdfCompositeTileWorkerBuf
}

// pdfFormSpan 保存单个普通表单边界及其覆盖的连续图元数量
type pdfFormSpan struct {
	mark  *pdfgo.FormMark
	count int
}

// pdfCompositeNode 保留局部合成所需的原始图元和透明组层级
type pdfCompositeNode struct {
	path       *pdfgo.PathMark
	text       *pdfgo.TextMark
	image      *pdfgo.ImageMark
	group      *pdfgo.GroupMark
	forms      []pdfFormSpan
	children   []pdfCompositeNode
	textObject *pdfgo.TextObject
	glyph      *pdfgo.TextMark
}

// pdfCompositePixel 复用内部PDF像素布局
type pdfCompositePixel = codecpdf.CompositePixel

// pdfCompositeTileJob 保存单个待渲染合成块的像素坐标与背景切片
type pdfCompositeTileJob struct {
	x, y, w, h int
	backdrop   []pdfCompositeNode
}

// pdfCompositor 在指定局部区域中按源颜色空间合成PDF图元
type pdfCompositor struct {
	importer           *pdfImporter
	box                Box
	width, height      int
	inverse            pdfgo.Matrix
	cache              *pdfCompositeCache
	scratch            *pdfCompositeScratch
	origins            *pdfOriginSet
	masks              map[*pdfgo.SoftMask][]float64
	masks32            map[*pdfgo.SoftMask][]float32
	parentMasks32      map[*pdfgo.SoftMask][]float32
	masks32State       map[*pdfgo.SoftMask]pdfMask32Entry
	parentMasks32State map[*pdfgo.SoftMask]pdfMask32Entry
	parentMaskStride   int
	parentMaskOffset   image.Point
	dirty              image.Rectangle
	inKnockout         bool
	clipMasks          map[pdfClipMaskKey]image.Image
	meshes             map[pdfMeshKey][]pdfShadingPixel
	gradients          map[pdfGradientKey][]pdfShadingPixel
	transfers          []*pdfgo.TransferFunction
	channels           []uint8
	transferModel      pdfgo.Name
	transferBlocked    bool
	shadingSource      bool
	softMask           bool
	parallel           bool
	parallelGeoms      map[pdfCompositeKey]pdfCompositeGeometry
	parallelSoftMask   map[*pdfgo.Image]bool
}

// pdfCompositeKey 区分图元的填充与描边几何
type pdfCompositeKey struct {
	path   *pdfgo.PathMark
	text   *pdfgo.TextMark
	image  *pdfgo.ImageMark
	stroke bool
}

// pdfCompositeSceneKey 隔离不同图案坐标系，在单页内共享场景缓存预算
type pdfCompositeSceneKey struct {
	owner *pdfCompositeCache
	mark  pdfCompositeKey
}

// pdfClipPathRefKey 按原始切片指针缓存单条无文字裁剪路径的哈希键
type pdfClipPathRefKey struct {
	ops     *pdfgo.PathOp
	opsLen  int
	points  *pdfgo.Point
	ptsLen  int
	evenOdd bool
	matrix  pdfgo.Matrix
}

// pdfClipMaskKey 区分块区域与分辨率下的复杂裁剪光栅蒙版
type pdfClipMaskKey struct {
	key    [32]byte
	box    Box
	width  int
	height int
	dpi    float64
}

// pdfCompositeClip 缓存规范化裁剪轮廓及其外接框与延迟光栅场景
type pdfCompositeClip struct {
	path   GeometryPath
	box    Box
	rect   Box
	isRect bool
	key    [32]byte
	scene  *RasterPage
}

// pdfCompositeGeometry 保存后端中立的绘制命令及其页面边界
type pdfCompositeGeometry struct {
	scene *RasterPage
	box   Box
	clip  *pdfCompositeClip
}

// pdfCompositeColorSampler 复用渐变几何和相同轴向参数的颜色，采用零哈希直接映射表与端点缓存消除map开销
type pdfCompositeColorSampler struct {
	paint      pdfgo.Paint
	space      *pdfgo.ColorSpace
	intent     pdfgo.Name
	conversion pdfgo.ColorConversion
	scratch    *pdfCompositeScratch
	cacheGen   uint32
	position   pdfgo.GradientPosition
	converter  pdfgo.ColorConverter
	colorants  *codecpdf.ShadingColorants
	convertBuf [4]float64
	negVal     [4]float64
	posVal     [4]float64
	lastKey    float64
	lastVal    [4]float64
	hasNeg     bool
	hasPos     bool
	hasLast    bool
	prepared   bool
	converted  bool
}

// pdfImageProcessKey 隔离图像的组空间及软蒙版采样，不复用错误的原生映射
type pdfImageProcessKey struct {
	image    *pdfgo.Image
	space    *pdfgo.ColorSpace
	softMask bool
}

// pdfImageGrayLUTKey 标识8位灰度图到3通道目标空间的预计算查找表
type pdfImageGrayLUTKey struct {
	source     *pdfgo.ColorSpace
	target     *pdfgo.ColorSpace
	intent     pdfgo.Name
	conversion pdfgo.ColorConversion
}

// pdfImageGrayLUTEntry 保存预计算的256级灰度颜色转换表
type pdfImageGrayLUTEntry struct {
	lut [256][3]float32
	ok  bool
}

// pdfCompositeImageColor 复用图像颜色变换及相邻相同分量的精确结果
type pdfCompositeImageColor struct {
	mark       *pdfgo.ImageMark
	space      *pdfgo.ColorSpace
	source     *pdfgo.ColorSpace
	intent     pdfgo.Name
	conversion pdfgo.ColorConversion
	converter  pdfgo.ColorConverter
	input      [4]float64
	output     [4]float64
	ready      bool
}

// pdfConservativeBounds 保存在PDF原始坐标系中的保守外接矩形，供O(1)相交排斥复用
type pdfConservativeBounds struct {
	rect      pdfgo.Rectangle
	empty     bool
	unbounded bool
}

// pdfCachedLinearMesh 缓存单页三角网格的线性颜色预评估结果，避免重复计算
type pdfCachedLinearMesh struct {
	colors [][3][4]float64
	linear []bool
}

// pdfGroupCacheKey 唯一标识透明组或共享静态挖空组的隐式文字对象，避免静态组指针在缓存中冲突
type pdfGroupCacheKey struct {
	group      *pdfgo.GroupMark
	textObject *pdfgo.TextObject
	firstText  *pdfgo.TextMark
}

// pdfCompositeRefImage 保存同页内按间接流引用复用的PDF图像元数据与已解码分量
type pdfCompositeRefImage struct {
	img  *pdfgo.Image
	comp *pdfgo.ImageComponents
}

// pdfCompositeCache 在单页内复用几何、图像分量及蒙版内容
type pdfCompositeCache struct {
	runtime         *Runtime
	geometry        *renderCache[pdfCompositeSceneKey, pdfCompositeGeometry]
	clips           *renderCache[[32]byte, *pdfCompositeClip]
	clipPathKeys    map[pdfClipPathRefKey][32]byte
	bounds          map[pdfCompositeKey]Box
	pdfNodeBounds   map[pdfCompositeKey]pdfConservativeBounds
	pdfGroupBounds  map[pdfGroupCacheKey]pdfConservativeBounds
	images          map[*pdfgo.Image]*pdfgo.ImageComponents
	imagesByRef     map[pdfSharedCompKey][]pdfCompositeRefImage
	imageMatrix     map[*pdfgo.ImageMark]pdfgo.Matrix
	imageProcesses  map[pdfImageProcessKey]*pdfgo.ImageProcess
	imageGrayLUTs   map[pdfImageGrayLUTKey]*pdfImageGrayLUTEntry
	imageColor      pdfCompositeImageColor
	masks           map[*pdfgo.SoftMask][]pdfCompositeNode
	meshes          map[*pdfgo.MeshGradient]*codecpdf.MeshPrepared
	meshErrors      map[*pdfgo.MeshGradient]error
	meshLinear      map[*pdfgo.MeshGradient]pdfCachedLinearMesh
	linearMeshes    *renderCache[pdfLinearMeshKey, []pdfgo.MeshTriangle]
	patterns        map[pdfgo.Paint]*pdfCompositePattern
	shadingPatterns map[*pdfgo.ShadingPattern][]pdfCompositeNode
	shadingSources  map[pdfShadingSourceKey][]pdfCompositeNode
	shadings        map[pdfGradientKey]pdfCompositeGeometry
	transfers       codecpdf.TransferCache
	textDisjoint    map[pdfGroupCacheKey]bool
	groups          map[pdfGroupCacheKey]Box
}

// pdfCompositeScratch 复用像素、蒙版、图像采样器与批量色彩转换缓冲，跨合成区域零分配复用
type pdfCompositeScratch struct {
	pixels         codecpdf.CompositeBuffers[pdfCompositePixel]
	rgba32f        [8][]codecpdf.RGBA32F
	pixels32p      [8][]codecpdf.CompositePixel32P
	masks          codecpdf.CompositeBuffers[float64]
	masks32        codecpdf.CompositeBuffers[float32]
	channels       codecpdf.CompositeBuffers[uint8]
	subRasters     [8][]byte
	batchSrc       []float64
	batchDst       []float64
	batchIdx       []int
	maskLumTable   [1024]pdfMaskLumEntry
	maskLumGen     uint32
	maskAlphaTable [256]pdfMaskAlphaEntry
	maskAlphaGen   uint32
	colorTable     [512]pdfColorSamplerEntry
	colorGen       uint32
	imgSampler     pdfCompositeImageSampler
}

// acquirePDFNodeArena 从全局池获取已清零的图元节点块分配器
// 返回: *pdfNodeArena 页级块分配器
func acquirePDFNodeArena() *pdfNodeArena {
	return pdfNodeArenaPool.Get().(*pdfNodeArena)
}

// releasePDFNodeArena 清零指针引用后将图元节点块分配器归还全局池
// 入参: a 待归还块分配器
func releasePDFNodeArena(a *pdfNodeArena) {
	if a == nil {
		return
	}
	a.reset()
	pdfNodeArenaPool.Put(a)
}

// pdfNRGBABucketIndex 计算指定字节数对应的2的幂次分档索引与档位容量
// 入参: need 所需字节数
// 返回: int 分档索引，越界返回-1, int 档位容量
func pdfNRGBABucketIndex(need int) (int, int) {
	if need <= 0 || need > pdfCompositeNRGBAMaxBytes {
		return -1, 0
	}
	capSize := 1 << pdfCompositeNRGBAMinBucket
	idx := 0
	for capSize < need {
		capSize <<= 1
		idx++
	}
	return idx, capSize
}

// clearDirtyRGBA32F 仅清零16字节预乘瓦片中被本次绘制触及的脏矩形，消除全块清零开销
// 入参: pixels 瓦片像素切片, stride 瓦片行跨度, dirty 脏矩形
func clearDirtyRGBA32F(pixels []codecpdf.RGBA32F, stride int, dirty image.Rectangle) {
	if dirty.Empty() {
		return
	}
	if dirty.Min.X == 0 && dirty.Max.X == stride {
		clear(pixels[dirty.Min.Y*stride : dirty.Max.Y*stride])
		return
	}
	for y := dirty.Min.Y; y < dirty.Max.Y; y++ {
		clear(pixels[y*stride+dirty.Min.X : y*stride+dirty.Max.X])
	}
}

// clearDirty32P 仅清零24字节预乘瓦片中被本次绘制触及的脏矩形，消除全块清零开销
// 入参: pixels 瓦片像素切片, stride 瓦片行跨度, dirty 脏矩形
func clearDirty32P(pixels []codecpdf.CompositePixel32P, stride int, dirty image.Rectangle) {
	if dirty.Empty() {
		return
	}
	if dirty.Min.X == 0 && dirty.Max.X == stride {
		clear(pixels[dirty.Min.Y*stride : dirty.Max.Y*stride])
		return
	}
	for y := dirty.Min.Y; y < dirty.Max.Y; y++ {
		clear(pixels[y*stride+dirty.Min.X : y*stride+dirty.Max.X])
	}
}

// clearTileNRGBA 清零目标NRGBA图像中单个空瓦片的矩形区域
// 入参: output 目标NRGBA图像, x 块左偏移, y 块上偏移, w 块宽, h 块高
func clearTileNRGBA(output *image.NRGBA, x, y, w, h int) {
	for ry := range h {
		off := (y+ry)*output.Stride + x*4
		clear(output.Pix[off : off+w*4])
	}
}

// clearSkippedTilesNRGBA 按已排序活动瓦片列表线性清零复用的脏输出图像中全部未覆盖空瓦片
// 入参: output 目标NRGBA图像, w 图像总宽, h 图像总高, jobs 已按行主序排列的活动瓦片列表
func clearSkippedTilesNRGBA(output *image.NRGBA, w, h int, jobs []pdfCompositeTileJob) {
	jobIdx := 0
	for y := 0; y < h; y += pdfCompositeTileSize {
		tileH := min(pdfCompositeTileSize, h-y)
		for x := 0; x < w; x += pdfCompositeTileSize {
			tileW := min(pdfCompositeTileSize, w-x)
			if jobIdx < len(jobs) && jobs[jobIdx].x == x && jobs[jobIdx].y == y {
				jobIdx++
				continue
			}
			clearTileNRGBA(output, x, y, tileW, tileH)
		}
	}
}

// acquireCompositeScratch 从全局池借用局部合成暂存器
// 返回: *pdfCompositeScratch 可独占复用的暂存器
func acquireCompositeScratch() *pdfCompositeScratch {
	return pdfCompositeScratchPool.Get().(*pdfCompositeScratch)
}

// releaseCompositeScratch 将局部合成暂存器归还全局池
// 入参: s 待归还暂存器
func releaseCompositeScratch(s *pdfCompositeScratch) {
	if s != nil {
		pdfCompositeScratchPool.Put(s)
	}
}

// acquireCompositeTile 从全局池借用双精度瓦片主像素切片
// 入参: count 所需像素数
// 返回: []pdfCompositePixel 瓦片缓冲
func acquireCompositeTile(count int) []pdfCompositePixel {
	if v := pdfCompositeTilePool.Get(); v != nil {
		buf := *v.(*[]pdfCompositePixel)
		if cap(buf) >= count {
			return buf[:count]
		}
	}
	return make([]pdfCompositePixel, count)
}

// releaseCompositeTile 归还双精度瓦片主像素切片至全局池
// 入参: buf 待归还切片
func releaseCompositeTile(buf []pdfCompositePixel) {
	if cap(buf) == 0 || cap(buf) > pdfCompositeTileSize*pdfCompositeTileSize {
		return
	}
	b := buf[:0]
	pdfCompositeTilePool.Put(&b)
}

// compositeNodeSupportsRGBA32F 递归判断节点树能否走16字节紧致预乘单精度路径
// 入参: node 合成节点, space 页面混合空间
// 返回: bool 是否允许走16字节预乘快路
func compositeNodeSupportsRGBA32F(node *pdfCompositeNode, space *pdfgo.ColorSpace) bool {
	if g := node.group; g != nil {
		if g.Knockout || g.AlphaIsShape {
			return false
		}
		if g.ColorSpace != nil && !g.ColorSpace.Equal(space) {
			if !(space.SRGBEquivalent() && g.ColorSpace.SRGBEquivalent()) {
				return false
			}
		}
		if !g.Isolated && !(g.Alpha == 1 && g.SoftMask == nil && codecpdf.NormalBlend(g.BlendMode)) {
			return false
		}
		for i := range node.children {
			if !compositeNodeSupportsRGBA32F(&node.children[i], space) {
				return false
			}
		}
		return true
	}
	s, fill, stroke := node.stylePtr()
	if s.AlphaIsShape || s.Transfer != nil || s.Halftone != nil || fill && stroke {
		return false
	}
	if fill && (s.Fill.Tiling != nil || s.Fill.Shading != nil) {
		return false
	}
	if stroke && (s.Stroke.Tiling != nil || s.Stroke.Shading != nil) {
		return false
	}
	return true
}

// compositeNodesSupportRGBA32F 检查节点切片是否全部满足16字节预乘快路条件
// 入参: nodes 节点切片, space 混合空间
// 返回: bool 是否允许走16字节预乘快路
func compositeNodesSupportRGBA32F(nodes []pdfCompositeNode, space *pdfgo.ColorSpace) bool {
	if space == nil || !space.SRGBEquivalent() && !(space.Model == "DeviceGray" && !space.Calibrated()) {
		return false
	}
	for i := range nodes {
		if !compositeNodeSupportsRGBA32F(&nodes[i], space) {
			return false
		}
	}
	return true
}

// compositeCanUseRGBA32F 判断局部合成区域是否满足无背景16字节紧致预乘单精度快路
// 入参: space 页面混合空间, hasTransfer 是否含设备传递函数, backdrop 背景节点列表, node 目标节点
// 返回: bool 是否启用16字节预乘快路
func compositeCanUseRGBA32F(space *pdfgo.ColorSpace, hasTransfer bool, backdrop []pdfCompositeNode, node pdfCompositeNode) bool {
	if len(backdrop) != 0 || hasTransfer || space == nil {
		return false
	}
	if !space.SRGBEquivalent() && !(space.Model == "DeviceGray" && !space.Calibrated()) {
		return false
	}
	return compositeNodeSupportsRGBA32F(&node, space)
}

// compositeNodeSupportsFast32 递归检查节点树是否满足常规sRGB或Gray单精度快路条件
// 入参: node 合成节点, space 页面混合空间
// 返回: bool 是否允许走单精度快路
func compositeNodeSupportsFast32(node *pdfCompositeNode, space *pdfgo.ColorSpace) bool {
	if g := node.group; g != nil {
		if g.ColorSpace != nil && !g.ColorSpace.Equal(space) {
			if !(space.SRGBEquivalent() && g.ColorSpace.SRGBEquivalent()) {
				return false
			}
		}
		for i := range node.children {
			if !compositeNodeSupportsFast32(&node.children[i], space) {
				return false
			}
		}
		return true
	}
	s, fill, stroke := node.stylePtr()
	if s.Transfer != nil || s.Halftone != nil || (fill && stroke && (s.FillOverprint || s.StrokeOverprint) && s.Fill.Alpha == s.Stroke.Alpha) {
		return false
	}
	if fill && (s.Fill.Tiling != nil || s.Fill.Shading != nil) {
		return false
	}
	if stroke && (s.Stroke.Tiling != nil || s.Stroke.Shading != nil) {
		return false
	}
	return true
}

// compositeNodesSupportFast32 检查节点切片是否全部满足单精度快路条件
// 入参: nodes 节点切片, space 混合空间
// 返回: bool 是否允许走单精度快路
func compositeNodesSupportFast32(nodes []pdfCompositeNode, space *pdfgo.ColorSpace) bool {
	if space == nil || !space.SRGBEquivalent() && !(space.Model == "DeviceGray" && !space.Calibrated()) {
		return false
	}
	for i := range nodes {
		if !compositeNodeSupportsFast32(&nodes[i], space) {
			return false
		}
	}
	return true
}

// compositeCanUseFast32 判断局部合成区域是否启用24字节单精度快路
// 入参: space 页面混合空间, hasTransfer 是否含设备传递函数, backdrop 背景节点列表, node 目标节点
// 返回: bool 是否启用单精度快路
func compositeCanUseFast32(space *pdfgo.ColorSpace, hasTransfer bool, backdrop []pdfCompositeNode, node pdfCompositeNode) bool {
	if hasTransfer || space == nil {
		return false
	}
	if !space.SRGBEquivalent() && !(space.Model == "DeviceGray" && !space.Calibrated()) {
		return false
	}
	if !compositeNodeSupportsFast32(&node, space) {
		return false
	}
	for i := range backdrop {
		if !compositeNodeSupportsFast32(&backdrop[i], space) {
			return false
		}
	}
	return true
}

// applyClipMask 将局部覆盖图像与当前块裁剪蒙版逐像素相乘并返回是否存在非零覆盖
// 入参: coverage 局部覆盖图像, mask 块裁剪蒙版, offset 局部区域在块内左上偏移
// 返回: image.Image 相乘后的覆盖图像, bool 是否存在非零覆盖
func applyClipMask(coverage, mask image.Image, offset image.Point) (image.Image, bool) {
	if dst, ok := coverage.(*image.RGBA); ok {
		if src, ok2 := mask.(*image.RGBA); ok2 {
			any := false
			tw, th := dst.Rect.Dx(), dst.Rect.Dy()
			sw, sh := src.Rect.Dx(), src.Rect.Dy()
			for y := range th {
				sy := offset.Y + y
				dRow := dst.Pix[y*dst.Stride : y*dst.Stride+tw*4]
				if sy < 0 || sy >= sh {
					clear(dRow)
					continue
				}
				sRow := src.Pix[sy*src.Stride:]
				for x := range tw {
					dOff := x * 4
					a := dRow[dOff+3]
					if a == 0 {
						continue
					}
					sx := offset.X + x
					if sx < 0 || sx >= sw {
						dRow[dOff], dRow[dOff+1], dRow[dOff+2], dRow[dOff+3] = 0, 0, 0, 0
						continue
					}
					m := sRow[sx*4+3]
					if m == 255 {
						any = true
						continue
					}
					if m == 0 {
						dRow[dOff], dRow[dOff+1], dRow[dOff+2], dRow[dOff+3] = 0, 0, 0, 0
						continue
					}
					v := uint8((uint32(a)*uint32(m) + 127) / 255)
					dRow[dOff], dRow[dOff+1], dRow[dOff+2], dRow[dOff+3] = v, v, v, v
					if v != 0 {
						any = true
					}
				}
			}
			return dst, any
		}
	}
	bounds := coverage.Bounds()
	out := image.NewRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	any := false
	for y := range bounds.Dy() {
		for x := range bounds.Dx() {
			a := baseimage.AlphaAt(coverage, x, y)
			if a == 0 {
				continue
			}
			m := baseimage.AlphaAt(mask, offset.X+x, offset.Y+y)
			if m == 0 {
				continue
			}
			v := uint8((uint64(a)*uint64(m)/65535 + 128) >> 8)
			if v != 0 {
				any = true
				off := y*out.Stride + x*4
				out.Pix[off], out.Pix[off+1], out.Pix[off+2], out.Pix[off+3] = v, v, v, v
			}
		}
	}
	return out, any
}

// directTextMark 提取可参与同行合并的直通文本图元，兼容逐字文本对象隐式组
// 入参: node 合成节点
// 返回: *pdfgo.TextMark 文本图元, bool 是否可提取
func directTextMark(node pdfCompositeNode) (*pdfgo.TextMark, bool) {
	if len(node.forms) != 0 {
		return nil, false
	}
	if node.text != nil && node.group == nil {
		return node.text, true
	}
	if node.textObject != nil && node.group != nil && node.group.Alpha == 1 && node.group.SoftMask == nil && node.group.ColorSpace == nil && codecpdf.NormalBlend(node.group.BlendMode) && len(node.children) == 1 {
		child := node.children[0]
		if child.text != nil && child.group == nil && len(child.forms) == 0 && (!node.group.Knockout || len(child.text.Glyphs) == 1 || canMergeDirectTextMark(child.text)) {
			return child.text, true
		}
	}
	return nil, false
}

// pdfSameColorSpace 判断两个颜色空间指针是否等价
// 入参: a 首空间, b 次空间
// 返回: bool 是否等价
func pdfSameColorSpace(a, b *pdfgo.ColorSpace) bool {
	return a == b || a != nil && b != nil && a.Equal(b)
}

// pdfSequenceHasStructure 判断内容区段或其祖先链是否包含MCID或间接结构对象标记
// 入参: seq 内容区段
// 返回: bool 是否包含结构绑定语义
func pdfSequenceHasStructure(seq *pdfgo.ContentSequence) bool {
	for cur := seq; cur != nil; cur = cur.Parent {
		if cur.HasMCID || cur.Properties["MCID"] != nil || cur.Object != (pdfgo.Reference{}) {
			return true
		}
	}
	return false
}

// pdfSameTextStyle 判断两个直通纯色文本图元的绘制样式是否完全等价
// 入参: a 首样式, b 后续样式, mode 文本渲染模式
// 返回: bool 是否完全等价
func pdfSameTextStyle(a, b pdfgo.Style, mode int) bool {
	if a.BlendMode != b.BlendMode || a.AlphaIsShape != b.AlphaIsShape || a.FillOverprint != b.FillOverprint || a.StrokeOverprint != b.StrokeOverprint || a.RenderingIntent != b.RenderingIntent || a.ColorConversion != b.ColorConversion || a.SoftMask != b.SoftMask || a.Transfer != b.Transfer || a.Halftone != b.Halftone || !sameClipChain(a.Clips, b.Clips) {
		return false
	}
	if mode != 1 {
		if a.Fill.Tiling != nil || b.Fill.Tiling != nil || a.Fill.Axial != nil || b.Fill.Axial != nil || a.Fill.Radial != nil || b.Fill.Radial != nil || a.Fill.Mesh != nil || b.Fill.Mesh != nil || a.Fill.Function != nil || b.Fill.Function != nil || a.Fill.Shading != nil || b.Fill.Shading != nil || !pdfSameGroupPaint(a.Fill, b.Fill) {
			return false
		}
	}
	if mode == 1 || mode == 2 {
		if a.LineWidth != b.LineWidth || a.Cap != b.Cap || a.Join != b.Join || a.MiterLimit != b.MiterLimit || a.DashPhase != b.DashPhase || a.StrokeAdjust != b.StrokeAdjust || !slices.Equal(a.Dash, b.Dash) || a.Stroke.Tiling != nil || b.Stroke.Tiling != nil || a.Stroke.Axial != nil || b.Stroke.Axial != nil || a.Stroke.Radial != nil || b.Stroke.Radial != nil || a.Stroke.Mesh != nil || b.Stroke.Mesh != nil || a.Stroke.Function != nil || b.Stroke.Function != nil || a.Stroke.Shading != nil || b.Stroke.Shading != nil || !pdfSameGroupPaint(a.Stroke, b.Stroke) {
			return false
		}
	}
	return true
}

// pdfGlyphAdvance 估算字形在文本坐标系中的水平前进宽
// 入参: glyph 字形, size 字号, hscale 水平缩放
// 返回: float64 文本坐标系前进宽
func pdfGlyphAdvance(glyph pdfgo.Glyph, size, hscale float64) float64 {
	if finite(glyph.Width) && glyph.Width > 0 {
		return glyph.Width / 1000 * size * hscale
	}
	return 0.5 * size * hscale
}

// pdfSameDirectGlyph 判断两个直通文本字形是否表示同一字符或字形编号
// 入参: a 首个字形, b 目标字形
// 返回: bool 是否为同一字形
func pdfSameDirectGlyph(a, b pdfgo.Glyph) bool {
	if a.Text != "" && b.Text != "" {
		return a.Text == b.Text
	}
	return a.HasID && b.HasID && a.ID == b.ID
}

// canMergeDirectTextMark 检查单个直通文本图元是否具备同行合并前提
// 入参: mark 文本图元
// 返回: bool 是否允许参与同行合并
func canMergeDirectTextMark(mark *pdfgo.TextMark) bool {
	if mark == nil || mark.Font == nil || mark.Font.Subtype == "Type3" || mark.Font.Vertical || mark.Size <= 0 || mark.HorizontalScale <= 0 || mark.Clip != nil || mark.Replacement != nil || (mark.Mode != 0 && mark.Mode != 1 && mark.Mode != 2 && mark.Mode != 3) || len(mark.Glyphs) == 0 || len(mark.Glyphs) != len(mark.Positions) {
		return false
	}
	s := mark.Style
	if s.SoftMask != nil || s.Transfer != nil || s.Halftone != nil || s.AlphaIsShape || s.FillOverprint || !codecpdf.NormalBlend(s.BlendMode) {
		return false
	}
	if mark.Mode != 1 {
		f := s.Fill
		if mark.Mode != 3 && f.Alpha != 1 {
			return false
		}
		if f.Tiling != nil || f.Axial != nil || f.Radial != nil || f.Mesh != nil || f.Function != nil || f.Shading != nil {
			return false
		}
	}
	if mark.Mode == 1 || mark.Mode == 2 {
		st := s.Stroke
		if s.StrokeOverprint || st.Alpha != 1 || st.Tiling != nil || st.Axial != nil || st.Radial != nil || st.Mesh != nil || st.Function != nil || st.Shading != nil {
			return false
		}
	}
	return true
}

// mergeDirectTextNodesWithMatrix 按页面变换矩阵以1e-4毫米基线精度严格无损合并同层相邻同行同样式文本图元
// 入参: nodes 待转换图元列表, start 起始索引, first 起始直通文本图元, pageMatrix 页面变换矩阵, hasDocStructure 文档是否存在逻辑结构树, allow 可选后续节点直通校验
// 返回: pdfgo.TextMark 合并结果, int 消费到的结束索引, bool 是否发生合并
func mergeDirectTextNodesWithMatrix(nodes []pdfCompositeNode, start int, first *pdfgo.TextMark, pageMatrix pdfgo.Matrix, hasDocStructure bool, allow func(pdfCompositeNode) bool) (pdfgo.TextMark, int, bool) {
	return mergeDirectTextNodesWithMatrixArena(nodes, start, first, pageMatrix, hasDocStructure, allow, nil)
}

// mergeDirectTextNodesWithMatrixArena 按页面变换矩阵严格无损合并相邻同行文本图元，可选复用页级块分配器承载合并切片
// 入参: nodes 待转换图元列表, start 起始索引, first 起始直通文本图元, pageMatrix 页面变换矩阵, hasDocStructure 文档是否存在逻辑结构树, allow 可选后续节点直通校验, arena 页级块分配器
// 返回: pdfgo.TextMark 合并结果, int 消费到的结束索引, bool 是否发生合并
func mergeDirectTextNodesWithMatrixArena(nodes []pdfCompositeNode, start int, first *pdfgo.TextMark, pageMatrix pdfgo.Matrix, hasDocStructure bool, allow func(pdfCompositeNode) bool, arena *pdfNodeArena) (pdfgo.TextMark, int, bool) {
	if !canMergeDirectTextMark(first) || start+1 >= len(nodes) {
		return pdfgo.TextMark{}, start + 1, false
	}
	inv0, ok := first.Matrix.Inverse()
	if !ok {
		return pdfgo.TextMark{}, start + 1, false
	}
	pageTextM := pageMatrix.Mul(first.Matrix)
	yScale := math.Hypot(pageTextM[2], pageTextM[3])
	if yScale <= 0 || !finite(yScale) {
		return pdfgo.TextMark{}, start + 1, false
	}
	yTol := 1e-4 / yScale
	em := first.Size * first.HorizontalScale
	minStep, maxStep, maxGap := -0.05*em, 4.0*em, 2.5*em
	lastPos := first.Positions[len(first.Positions)-1]
	prevX, prevY := lastPos.X, lastPos.Y
	prevStartX, prevStartY := first.Positions[0].X, first.Positions[0].Y
	baseY := first.Positions[0].Y
	prevGlyph := first.Glyphs[len(first.Glyphs)-1]
	prevFirstGlyph := first.Glyphs[0]
	firstGlyph := first.Glyphs[0]
	firstStartX, firstStartY := first.Positions[0].X, first.Positions[0].Y
	firstHasStruct := hasDocStructure || pdfSequenceHasStructure(first.Sequence)
	end := start + 1
	totalGlyphs := len(first.Glyphs)
	for end < len(nodes) {
		if allow != nil && !allow(nodes[end]) {
			break
		}
		m, ok := directTextMark(nodes[end])
		if !ok {
			break
		}
		if m.Font != first.Font || m.Size != first.Size || m.HorizontalScale != first.HorizontalScale || m.Mode != first.Mode || m.Clip != nil || m.Replacement != nil || len(m.Glyphs) == 0 || len(m.Glyphs) != len(m.Positions) {
			break
		}
		if (m.Mode == 1 || m.Mode == 2) && m.StrokeMatrix != first.StrokeMatrix {
			break
		}
		if m.Sequence != first.Sequence && (firstHasStruct || pdfSequenceHasStructure(m.Sequence)) {
			break
		}
		if m.Matrix[0] != first.Matrix[0] || m.Matrix[1] != first.Matrix[1] || m.Matrix[2] != first.Matrix[2] || m.Matrix[3] != first.Matrix[3] {
			break
		}
		if !pdfSameTextStyle(first.Style, m.Style, first.Mode) {
			break
		}
		dx, dy := m.Matrix[4]-first.Matrix[4], m.Matrix[5]-first.Matrix[5]
		ox, oy := inv0[0]*dx+inv0[2]*dy, inv0[1]*dx+inv0[3]*dy
		if !finite(ox) || !finite(oy) {
			break
		}
		firstPt := pdfgo.Point{X: m.Positions[0].X + ox, Y: m.Positions[0].Y + oy}
		if !finite(firstPt.X) || !finite(firstPt.Y) || math.Abs(firstPt.Y-prevY) > yTol || math.Abs(firstPt.Y-baseY) > yTol {
			break
		}
		stepX := firstPt.X - prevX
		refAdv := math.Min(pdfGlyphAdvance(prevGlyph, first.Size, first.HorizontalScale), em)
		if stepX < minStep || stepX > maxStep || stepX-refAdv > maxGap {
			break
		}
		curFirst := m.Glyphs[0]
		if math.Abs(stepX) < 0.08*em && pdfSameDirectGlyph(curFirst, prevGlyph) {
			break
		}
		if stepX < 0.25*refAdv && pdfSameDirectGlyph(curFirst, prevGlyph) {
			break
		}
		if math.Hypot(firstPt.X-prevStartX, firstPt.Y-prevStartY) < 0.08*em && pdfSameDirectGlyph(curFirst, prevFirstGlyph) {
			break
		}
		if math.Hypot(firstPt.X-firstStartX, firstPt.Y-firstStartY) < 0.08*em && pdfSameDirectGlyph(curFirst, firstGlyph) {
			break
		}
		valid := true
		for _, pt := range m.Positions {
			if !finite(pt.X+ox) || !finite(pt.Y+oy) {
				valid = false
				break
			}
		}
		if !valid {
			break
		}
		tail := m.Positions[len(m.Positions)-1]
		prevStartX, prevStartY = firstPt.X, firstPt.Y
		prevFirstGlyph = curFirst
		prevX, prevY = tail.X+ox, tail.Y+oy
		prevGlyph = m.Glyphs[len(m.Glyphs)-1]
		totalGlyphs += len(m.Glyphs)
		end++
	}
	if end == start+1 {
		return pdfgo.TextMark{}, end, false
	}
	merged := *first
	if arena != nil && totalGlyphs <= 256 {
		merged.Glyphs = arena.allocGlyphSlice(totalGlyphs)
		merged.Positions = arena.allocPosSlice(totalGlyphs)
	} else {
		merged.Glyphs = make([]pdfgo.Glyph, 0, totalGlyphs)
		merged.Positions = make([]pdfgo.Point, 0, totalGlyphs)
	}
	merged.Glyphs = append(merged.Glyphs, first.Glyphs...)
	merged.Positions = append(merged.Positions, first.Positions...)
	for k := start + 1; k < end; k++ {
		m, _ := directTextMark(nodes[k])
		dx, dy := m.Matrix[4]-first.Matrix[4], m.Matrix[5]-first.Matrix[5]
		ox, oy := inv0[0]*dx+inv0[2]*dy, inv0[1]*dx+inv0[3]*dy
		for _, pt := range m.Positions {
			mapped := pdfgo.Point{X: pt.X + ox, Y: pt.Y + oy}
			if math.Abs(mapped.Y-baseY) <= yTol {
				mapped.Y = baseY
			}
			merged.Positions = append(merged.Positions, mapped)
		}
		merged.Glyphs = append(merged.Glyphs, m.Glyphs...)
	}
	return merged, end, true
}

// pdfNodeHasHalftone 递归检查图元或透明组是否包含网屏设置
// 入参: node 待检查图元或透明组指针
// 返回: bool 是否含网屏设置
func pdfNodeHasHalftone(node *pdfCompositeNode) bool {
	if node.group != nil {
		for i := range node.children {
			if pdfNodeHasHalftone(&node.children[i]) {
				return true
			}
		}
		return false
	}
	s, _, _ := node.stylePtr()
	return s.Halftone != nil
}

// pdfBoxesDisjoint 用O(N log N)扫描线检测一组页面包围盒在给定安全余量下是否两两互不相交
// 入参: boxes 页面包围盒切片, pad 抗锯齿安全余量
// 返回: bool 是否全部两两互不相交
func pdfBoxesDisjoint(boxes []Box, pad float64) bool {
	if len(boxes) <= 1 {
		return true
	}
	type indexedBox struct {
		x0, y0, x1, y1 float64
	}
	valid := make([]indexedBox, 0, len(boxes))
	for _, b := range boxes {
		if !finite(b.X) || !finite(b.Y) || !finite(b.W) || !finite(b.H) {
			return false
		}
		if b.W <= 0 || b.H <= 0 {
			continue
		}
		valid = append(valid, indexedBox{x0: b.X - pad, y0: b.Y - pad, x1: b.X + b.W + pad, y1: b.Y + b.H + pad})
	}
	if len(valid) <= 1 {
		return true
	}
	slices.SortFunc(valid, func(a, b indexedBox) int {
		if a.x0 < b.x0 {
			return -1
		}
		if a.x0 > b.x0 {
			return 1
		}
		if a.y0 < b.y0 {
			return -1
		}
		if a.y0 > b.y0 {
			return 1
		}
		return 0
	})
	for i := range valid {
		ai := valid[i]
		for j := i + 1; j < len(valid); j++ {
			bj := valid[j]
			if bj.x0 >= ai.x1 {
				break
			}
			if bj.y0 < ai.y1 && bj.y1 > ai.y0 {
				return false
			}
		}
	}
	return true
}

// scaleCompositeNodeAlpha 返回不透明度已乘以alpha的新节点副本，绝不修改原始节点内存
// 入参: node 原始合成节点, alpha 待乘入的不透明度因子
// 返回: pdfCompositeNode 更新不透明度后的节点副本
func scaleCompositeNodeAlpha(node pdfCompositeNode, alpha float64) pdfCompositeNode {
	node.forms = nil
	if node.group != nil {
		g := *node.group
		combined := g.Alpha * alpha
		g.Alpha = 1
		g.Reference = pdfgo.Reference{}
		g.Stream = nil
		children := make([]pdfCompositeNode, len(node.children))
		for i := range node.children {
			children[i] = scaleCompositeNodeAlpha(node.children[i], combined)
		}
		node.group = &g
		node.children = children
		return node
	}
	if node.path != nil {
		m := *node.path
		m.Style.Fill.Alpha *= alpha
		m.Style.Stroke.Alpha *= alpha
		node.path = &m
		return node
	}
	if node.text != nil {
		m := *node.text
		m.Style.Fill.Alpha *= alpha
		m.Style.Stroke.Alpha *= alpha
		node.text = &m
		return node
	}
	if node.image != nil {
		m := *node.image
		m.Style.Fill.Alpha *= alpha
		node.image = &m
		return node
	}
	return node
}

// attachClipToNode 递归为节点树附加矢量裁剪路径并生成新副本，不修改原始节点
// 入参: node 原始节点, clip 矢量裁剪路径
// 返回: pdfCompositeNode 附加裁剪后的节点副本
func attachClipToNode(node pdfCompositeNode, clip pdfgo.Path) pdfCompositeNode {
	node.forms = nil
	if node.group != nil {
		g := *node.group
		g.Reference = pdfgo.Reference{}
		g.Stream = nil
		children := make([]pdfCompositeNode, len(node.children))
		for i := range node.children {
			children[i] = attachClipToNode(node.children[i], clip)
		}
		node.group = &g
		node.children = children
		return node
	}
	if node.path != nil {
		m := *node.path
		m.Style.Clips = m.Style.Clips.Append(clip)
		node.path = &m
		return node
	}
	if node.text != nil {
		m := *node.text
		m.Style.Clips = m.Style.Clips.Append(clip)
		node.text = &m
		return node
	}
	if node.image != nil {
		m := *node.image
		m.Style.Clips = m.Style.Clips.Append(clip)
		node.image = &m
		return node
	}
	return node
}

// compositeNodeHasText 递归检测可见合成节点子树中是否包含非零不透明度文字图元
// 入参: node 合成节点
// 返回: bool 是否包含有效文字图元
func compositeNodeHasText(node pdfCompositeNode) bool {
	if node.group != nil && node.group.Alpha <= 0 {
		return false
	}
	if node.text != nil {
		_, fill, stroke := node.stylePtr()
		if (fill || stroke) && (!fill || node.text.Style.Fill.Alpha <= 0) && (!stroke || node.text.Style.Stroke.Alpha <= 0) {
			return false
		}
		return true
	}
	for i := range node.children {
		if compositeNodeHasText(node.children[i]) {
			return true
		}
	}
	return false
}

// compositeClipContainsPath 判断目标裁剪链中是否已存在等价裁剪路径
// 入参: chain 裁剪链表, target 待查路径
// 返回: bool 是否已包含
func compositeClipContainsPath(chain *pdfgo.ClipNode, target pdfgo.Path) bool {
	for cur := chain; cur != nil; cur = cur.Parent {
		if sameClipPath(cur.Path, target) {
			return true
		}
	}
	return false
}

// mergeCompositeClips 将父节点继承的裁剪链无重复合并到子节点裁剪链
// 入参: outer 父级裁剪链, inner 子级裁剪链
// 返回: *pdfgo.ClipNode 合并后的裁剪链
func mergeCompositeClips(outer, inner *pdfgo.ClipNode) *pdfgo.ClipNode {
	if outer == nil {
		return inner
	}
	if inner == nil {
		return outer
	}
	merged := inner
	for _, clipPath := range outer.Slice() {
		if !compositeClipContainsPath(merged, clipPath) {
			merged = merged.Append(clipPath)
		}
	}
	return merged
}

// compositeWriteTileOutput 将合成块像素转换到sRGB并写入输出图像，优先使用批量ColorConverter转换与暂存缓冲复用
// 入参: ctx 取消Context, pixels 合成像素, output 输出图像, x 块左偏移, y 块上偏移, width 块宽, height 块高, space 混合空间, flatten 是否平铺白底, transfers 传递函数表, previousTransfers 背景传递函数表, device 设备空间名, scratch 可选复用暂存器
// 返回: error 转换或取消错误
func compositeWriteTileOutput(ctx context.Context, pixels []pdfCompositePixel, output *image.NRGBA, x, y, width, height int, space *pdfgo.ColorSpace, flatten bool, transfers, previousTransfers []*pdfgo.TransferFunction, device pdfgo.Name, scratch *pdfCompositeScratch) error {
	srgbSpace := &pdfgo.ColorSpace{Model: "DeviceRGB"}
	fastSRGB := transfers == nil && space.SRGBEquivalent()
	fastGray := transfers == nil && space != nil && space.Model == "DeviceGray" && !space.Calibrated()
	fastCMYK := transfers == nil && space != nil && space.Model == "DeviceCMYK" && !space.Calibrated()
	var converter pdfgo.ColorConverter
	useBatch := false
	srcComp := 0
	if transfers == nil && !fastSRGB && !fastGray && !fastCMYK && space != nil {
		var err error
		converter, err = srgbSpace.PrepareConversion(space, "RelativeColorimetric", pdfgo.ColorConversion{})
		if err != nil {
			return err
		}
		if space.Model != "Lab" && converter.SourceComponents() > 0 && converter.DestinationComponents() == 3 {
			srcComp = converter.SourceComponents()
			useBatch = true
		}
	}
	writeRows := func(y0, y1 int, reuse *pdfCompositeScratch) error {
		var batchSrc []float64
		var batchDst []float64
		var batchCols []int
		if useBatch {
			needSrc := width * srcComp
			needDst := width * 3
			if reuse != nil {
				if cap(reuse.batchSrc) < needSrc {
					reuse.batchSrc = make([]float64, 0, needSrc)
				}
				if cap(reuse.batchDst) < needDst {
					reuse.batchDst = make([]float64, 0, needDst)
				}
				if cap(reuse.batchIdx) < width {
					reuse.batchIdx = make([]int, 0, width)
				}
				batchSrc = reuse.batchSrc[:0]
				batchDst = reuse.batchDst[:0]
				batchCols = reuse.batchIdx[:0]
			} else {
				batchSrc = make([]float64, 0, needSrc)
				batchDst = make([]float64, 0, needDst)
				batchCols = make([]int, 0, width)
			}
		}
		var colorValues [4]float64
		var colorRGB [3]float64
		var convIn [4]float64
		var trIn [4]float64
		colorReady := false
		for ry := y0; ry < y1; ry++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			rowStart := ry * width
			pixRow := output.Pix[(y+ry)*output.Stride+x*4:]
			if useBatch {
				batchSrc = batchSrc[:0]
				batchCols = batchCols[:0]
				for rx := range width {
					pixel := &pixels[rowStart+rx]
					if pixel.Effect == 0 {
						continue
					}
					batchSrc = append(batchSrc, pixel.Values[:srcComp]...)
					batchCols = append(batchCols, rx)
				}
				if len(batchCols) == 0 {
					continue
				}
				batchDst = batchDst[:len(batchCols)*3]
				if err := converter.ConvertSlice(batchDst, batchSrc); err != nil {
					return err
				}
				for idx, rx := range batchCols {
					pixel := &pixels[rowStart+rx]
					r, g, b := batchDst[idx*3], batchDst[idx*3+1], batchDst[idx*3+2]
					alpha := pixel.Alpha
					if flatten {
						invA := 1 - alpha
						r = alpha*r + invA
						g = alpha*g + invA
						b = alpha*b + invA
						alpha = 1
					}
					off := rx * 4
					pixRow[off] = uint8(math.Round(r * 255))
					pixRow[off+1] = uint8(math.Round(g * 255))
					pixRow[off+2] = uint8(math.Round(b * 255))
					pixRow[off+3] = uint8(math.Round(alpha * 255))
				}
				continue
			}
			for rx := range width {
				i := rowStart + rx
				pixel := &pixels[i]
				if pixel.Effect == 0 && (transfers == nil || transfers[i] == previousTransfers[i]) {
					continue
				}
				var rgb [3]float64
				var err error
				if fastSRGB {
					rgb = [3]float64{pixel.Values[0], pixel.Values[1], pixel.Values[2]}
				} else if fastGray {
					g := pixel.Values[0]
					rgb = [3]float64{g, g, g}
				} else if fastCMYK {
					k := 1 - pixel.Values[3]
					rgb = [3]float64{(1 - pixel.Values[0]) * k, (1 - pixel.Values[1]) * k, (1 - pixel.Values[2]) * k}
				} else if transfers != nil && device == "DeviceCMYK" {
					trIn = pixel.Values
					if flatten {
						for j := range trIn {
							trIn[j] *= pixel.Alpha
						}
					}
					trIn, err = transfers[i].Apply(trIn[:], device, "")
					if err == nil {
						rgb, err = codecpdf.OutputColor(space, trIn)
					}
				} else if transfers != nil {
					convIn = pixel.Values
					rgb, err = space.SRGB(convIn[:space.Components()], "RelativeColorimetric")
				} else {
					if colorReady && pixel.Values == colorValues {
						rgb = colorRGB
					} else {
						convIn = pixel.Values
						converted, convErr := converter.Convert(convIn[:space.Components()])
						if convErr != nil {
							err = convErr
						} else {
							rgb = [3]float64{converted[0], converted[1], converted[2]}
							colorValues, colorRGB, colorReady = pixel.Values, rgb, true
						}
					}
				}
				if err != nil {
					return err
				}
				alpha := pixel.Alpha
				if flatten {
					if transfers == nil || device != "DeviceCMYK" {
						for j := range rgb {
							rgb[j] = pixel.Alpha*rgb[j] + 1 - pixel.Alpha
						}
					}
					alpha = 1
				}
				if transfers != nil && device != "DeviceCMYK" && transfers[i] != nil {
					trIn[0], trIn[1], trIn[2] = rgb[0], rgb[1], rgb[2]
					applied, tErr := transfers[i].Apply(trIn[:3], "DeviceRGB", "")
					if tErr != nil {
						return tErr
					}
					copy(rgb[:], applied[:3])
				}
				off := rx * 4
				pixRow[off] = uint8(math.Round(rgb[0] * 255))
				pixRow[off+1] = uint8(math.Round(rgb[1] * 255))
				pixRow[off+2] = uint8(math.Round(rgb[2] * 255))
				pixRow[off+3] = uint8(math.Round(alpha * 255))
			}
		}
		return nil
	}
	workers := conversionWorkers(ctx)
	if workers > 1 && transfers == nil && !fastSRGB && !fastGray && !fastCMYK && height >= 32 && width*height >= 4096 {
		if workers > height/8 {
			workers = max(1, height/8)
		}
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for w := range workers {
			y0 := w * height / workers
			y1 := (w + 1) * height / workers
			wg.Add(1)
			go func(idx, startY, endY int) {
				defer wg.Done()
				errs[idx] = writeRows(startY, endY, nil)
			}(w, y0, y1)
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				return err
			}
		}
		return nil
	}
	return writeRows(0, height, scratch)
}

// newPDFCompositePool 按运行时内存上限创建文档级合成缓冲池，强引用上限默认48MiB并随MemoryLimit收敛
// 入参: rt 可选共享运行时策略
// 返回: *pdfCompositePool 合成缓冲池
func newPDFCompositePool(rt *Runtime) *pdfCompositePool {
	capBytes := int64(pdfCompositeNRGBAPoolCap)
	if rt != nil && rt.options.MemoryLimit > 0 {
		capBytes = min(capBytes, max(int64(4<<20), rt.options.MemoryLimit/4))
	}
	return &pdfCompositePool{runtime: rt, nrgbaCap: capBytes}
}

// release 释放工作Goroutine私有合成缓冲并将可复用NRGBA切片归还全局分档池供后续文档复用
func (lb *pdfCompositeLocalBuf) release() {
	if lb == nil {
		return
	}
	if cap(lb.nrgbaPix) > 0 && cap(lb.nrgbaPix) <= pdfCompositeNRGBAMaxBytes {
		if idx, _ := pdfNRGBABucketIndex(cap(lb.nrgbaPix)); idx >= 0 {
			pix := lb.nrgbaPix[:0]
			pdfCompositeNRGBABucketPools[idx].Put(&pix)
		}
	}
	*lb = pdfCompositeLocalBuf{}
}

// reset 清空当前页使用的全部块内指针引用并复位索引，保留最多8个块供后续页面零分配复用
func (a *pdfNodeArena) reset() {
	if a == nil {
		return
	}
	clear(a.nodes)
	if cap(a.nodes) > 16384 {
		a.nodes = nil
	} else {
		a.nodes = a.nodes[:0]
	}
	a.nodesInUse = false
	for i := 0; i <= a.textIdx && i < len(a.textChunks); i++ {
		clear(a.textChunks[i])
		a.textChunks[i] = a.textChunks[i][:0]
	}
	if len(a.textChunks) > 8 {
		clear(a.textChunks[8:])
		a.textChunks = a.textChunks[:8]
	}
	a.textIdx = 0
	for i := 0; i <= a.pathIdx && i < len(a.pathChunks); i++ {
		clear(a.pathChunks[i])
		a.pathChunks[i] = a.pathChunks[i][:0]
	}
	if len(a.pathChunks) > 8 {
		clear(a.pathChunks[8:])
		a.pathChunks = a.pathChunks[:8]
	}
	a.pathIdx = 0
	for i := 0; i <= a.imageIdx && i < len(a.imageChunks); i++ {
		clear(a.imageChunks[i])
		a.imageChunks[i] = a.imageChunks[i][:0]
	}
	if len(a.imageChunks) > 8 {
		clear(a.imageChunks[8:])
		a.imageChunks = a.imageChunks[:8]
	}
	a.imageIdx = 0
	for i := 0; i <= a.groupIdx && i < len(a.groupChunks); i++ {
		clear(a.groupChunks[i])
		a.groupChunks[i] = a.groupChunks[i][:0]
	}
	if len(a.groupChunks) > 8 {
		clear(a.groupChunks[8:])
		a.groupChunks = a.groupChunks[:8]
	}
	a.groupIdx = 0
	for i := 0; i <= a.opsIdx && i < len(a.opsChunks); i++ {
		a.opsChunks[i] = a.opsChunks[i][:0]
	}
	if len(a.opsChunks) > 8 {
		clear(a.opsChunks[8:])
		a.opsChunks = a.opsChunks[:8]
	}
	a.opsIdx = 0
	for i := 0; i <= a.ptsIdx && i < len(a.ptsChunks); i++ {
		a.ptsChunks[i] = a.ptsChunks[i][:0]
	}
	if len(a.ptsChunks) > 8 {
		clear(a.ptsChunks[8:])
		a.ptsChunks = a.ptsChunks[:8]
	}
	a.ptsIdx = 0
	for i := 0; i <= a.glyphIdx && i < len(a.glyphChunks); i++ {
		clear(a.glyphChunks[i])
		a.glyphChunks[i] = a.glyphChunks[i][:0]
	}
	if len(a.glyphChunks) > 8 {
		clear(a.glyphChunks[8:])
		a.glyphChunks = a.glyphChunks[:8]
	}
	a.glyphIdx = 0
	for i := 0; i <= a.posIdx && i < len(a.posChunks); i++ {
		a.posChunks[i] = a.posChunks[i][:0]
	}
	if len(a.posChunks) > 8 {
		clear(a.posChunks[8:])
		a.posChunks = a.posChunks[:8]
	}
	a.posIdx = 0
}

// allocGlyphSlice 从页级块分配器切出定长字形容量供同行合并文本复用，消除小切片零散堆分配
// 入参: n 所需字形容量
// 返回: []pdfgo.Glyph 零长度指定容量且不共享尾部的切片
func (a *pdfNodeArena) allocGlyphSlice(n int) []pdfgo.Glyph {
	if len(a.glyphChunks) == 0 {
		a.glyphChunks = append(a.glyphChunks, make([]pdfgo.Glyph, 0, max(512, n)))
	}
	cur := a.glyphChunks[a.glyphIdx]
	if cap(cur)-len(cur) < n {
		a.glyphIdx++
		for a.glyphIdx < len(a.glyphChunks) && cap(a.glyphChunks[a.glyphIdx]) < n {
			a.glyphIdx++
		}
		if a.glyphIdx >= len(a.glyphChunks) {
			nextCap := min(4096, max(512, max(cap(cur)*2, n)))
			a.glyphChunks = append(a.glyphChunks, make([]pdfgo.Glyph, 0, nextCap))
			a.glyphIdx = len(a.glyphChunks) - 1
		}
		cur = a.glyphChunks[a.glyphIdx]
	}
	start := len(cur)
	a.glyphChunks[a.glyphIdx] = cur[:start+n]
	return cur[start : start : start+n]
}

// allocPosSlice 从页级块分配器切出定长字形位置容量供同行合并文本复用，消除小切片零散堆分配
// 入参: n 所需位置容量
// 返回: []pdfgo.Point 零长度指定容量且不共享尾部的切片
func (a *pdfNodeArena) allocPosSlice(n int) []pdfgo.Point {
	if len(a.posChunks) == 0 {
		a.posChunks = append(a.posChunks, make([]pdfgo.Point, 0, max(512, n)))
	}
	cur := a.posChunks[a.posIdx]
	if cap(cur)-len(cur) < n {
		a.posIdx++
		for a.posIdx < len(a.posChunks) && cap(a.posChunks[a.posIdx]) < n {
			a.posIdx++
		}
		if a.posIdx >= len(a.posChunks) {
			nextCap := min(4096, max(512, max(cap(cur)*2, n)))
			a.posChunks = append(a.posChunks, make([]pdfgo.Point, 0, nextCap))
			a.posIdx = len(a.posChunks) - 1
		}
		cur = a.posChunks[a.posIdx]
	}
	start := len(cur)
	a.posChunks[a.posIdx] = cur[:start+n]
	return cur[start : start : start+n]
}

// allocText 在页级块分配器中稳定存放文字图元并返回永不移动的指针
// 入参: mark 待存放文字图元
// 返回: *pdfgo.TextMark 稳定指针
func (a *pdfNodeArena) allocText(mark pdfgo.TextMark) *pdfgo.TextMark {
	if len(a.textChunks) == 0 {
		a.textChunks = append(a.textChunks, make([]pdfgo.TextMark, 0, 64))
	}
	cur := a.textChunks[a.textIdx]
	if len(cur) == cap(cur) {
		a.textIdx++
		if a.textIdx >= len(a.textChunks) {
			nextCap := min(1024, max(64, cap(cur)*2))
			a.textChunks = append(a.textChunks, make([]pdfgo.TextMark, 0, nextCap))
		}
		cur = a.textChunks[a.textIdx]
	}
	cur = append(cur, mark)
	a.textChunks[a.textIdx] = cur
	return &cur[len(cur)-1]
}

// allocPath 在页级块分配器中稳定存放路径图元及其指令点切片并返回永不移动的指针
// 入参: mark 待存放路径图元
// 返回: *pdfgo.PathMark 稳定指针
func (a *pdfNodeArena) allocPath(mark pdfgo.PathMark) *pdfgo.PathMark {
	if n := len(mark.Path.Ops); n > 0 {
		if n <= 256 {
			if len(a.opsChunks) == 0 {
				a.opsChunks = append(a.opsChunks, make([]pdfgo.PathOp, 0, 512))
			}
			cur := a.opsChunks[a.opsIdx]
			if cap(cur)-len(cur) < n {
				a.opsIdx++
				for a.opsIdx < len(a.opsChunks) && cap(a.opsChunks[a.opsIdx]) < n {
					a.opsIdx++
				}
				if a.opsIdx >= len(a.opsChunks) {
					nextCap := min(4096, max(512, max(cap(cur)*2, n)))
					a.opsChunks = append(a.opsChunks, make([]pdfgo.PathOp, 0, nextCap))
					a.opsIdx = len(a.opsChunks) - 1
				}
				cur = a.opsChunks[a.opsIdx]
			}
			start := len(cur)
			cur = append(cur, mark.Path.Ops...)
			a.opsChunks[a.opsIdx] = cur
			mark.Path.Ops = cur[start : start+n : start+n]
		} else {
			mark.Path.Ops = slices.Clone(mark.Path.Ops)
		}
	}
	if n := len(mark.Path.Points); n > 0 {
		if n <= 512 {
			if len(a.ptsChunks) == 0 {
				a.ptsChunks = append(a.ptsChunks, make([]pdfgo.Point, 0, 1024))
			}
			cur := a.ptsChunks[a.ptsIdx]
			if cap(cur)-len(cur) < n {
				a.ptsIdx++
				for a.ptsIdx < len(a.ptsChunks) && cap(a.ptsChunks[a.ptsIdx]) < n {
					a.ptsIdx++
				}
				if a.ptsIdx >= len(a.ptsChunks) {
					nextCap := min(4096, max(1024, max(cap(cur)*2, n)))
					a.ptsChunks = append(a.ptsChunks, make([]pdfgo.Point, 0, nextCap))
					a.ptsIdx = len(a.ptsChunks) - 1
				}
				cur = a.ptsChunks[a.ptsIdx]
			}
			start := len(cur)
			cur = append(cur, mark.Path.Points...)
			a.ptsChunks[a.ptsIdx] = cur
			mark.Path.Points = cur[start : start+n : start+n]
		} else {
			mark.Path.Points = slices.Clone(mark.Path.Points)
		}
	}
	if len(a.pathChunks) == 0 {
		a.pathChunks = append(a.pathChunks, make([]pdfgo.PathMark, 0, 128))
	}
	cur := a.pathChunks[a.pathIdx]
	if len(cur) == cap(cur) {
		a.pathIdx++
		if a.pathIdx >= len(a.pathChunks) {
			nextCap := min(1024, max(128, cap(cur)*2))
			a.pathChunks = append(a.pathChunks, make([]pdfgo.PathMark, 0, nextCap))
		}
		cur = a.pathChunks[a.pathIdx]
	}
	cur = append(cur, mark)
	a.pathChunks[a.pathIdx] = cur
	return &cur[len(cur)-1]
}

// allocImage 在页级块分配器中稳定存放图像图元并返回永不移动的指针
// 入参: mark 待存放图像图元
// 返回: *pdfgo.ImageMark 稳定指针
func (a *pdfNodeArena) allocImage(mark pdfgo.ImageMark) *pdfgo.ImageMark {
	if len(a.imageChunks) == 0 {
		a.imageChunks = append(a.imageChunks, make([]pdfgo.ImageMark, 0, 32))
	}
	cur := a.imageChunks[a.imageIdx]
	if len(cur) == cap(cur) {
		a.imageIdx++
		if a.imageIdx >= len(a.imageChunks) {
			nextCap := min(512, max(32, cap(cur)*2))
			a.imageChunks = append(a.imageChunks, make([]pdfgo.ImageMark, 0, nextCap))
		}
		cur = a.imageChunks[a.imageIdx]
	}
	cur = append(cur, mark)
	a.imageChunks[a.imageIdx] = cur
	return &cur[len(cur)-1]
}

// allocGroup 在页级块分配器中稳定存放透明组图元并返回永不移动的指针
// 入参: mark 待存放透明组图元
// 返回: *pdfgo.GroupMark 稳定指针
func (a *pdfNodeArena) allocGroup(mark pdfgo.GroupMark) *pdfgo.GroupMark {
	if len(a.groupChunks) == 0 {
		a.groupChunks = append(a.groupChunks, make([]pdfgo.GroupMark, 0, 32))
	}
	cur := a.groupChunks[a.groupIdx]
	if len(cur) == cap(cur) {
		a.groupIdx++
		if a.groupIdx >= len(a.groupChunks) {
			nextCap := min(256, max(32, cap(cur)*2))
			a.groupChunks = append(a.groupChunks, make([]pdfgo.GroupMark, 0, nextCap))
		}
		cur = a.groupChunks[a.groupIdx]
	}
	cur = append(cur, mark)
	a.groupChunks[a.groupIdx] = cur
	return &cur[len(cur)-1]
}

// maxNRGBABytes 返回当前合成缓冲池允许强引用驻留的NRGBA缓冲总字节上限
// 返回: int64 强引用上限字节数
func (p *pdfCompositePool) maxNRGBABytes() int64 {
	if p == nil {
		return 0
	}
	capBytes := p.nrgbaCap
	if capBytes <= 0 {
		capBytes = pdfCompositeNRGBAPoolCap
	}
	if p.runtime != nil && p.runtime.pool != nil {
		if lim := p.runtime.pool.memoryLimit(); lim > 0 {
			capBytes = min(capBytes, max(int64(4<<20), lim/4))
		}
	}
	return capBytes
}

// reset 释放文档级池持有的全部缓冲引用
func (p *pdfCompositePool) reset() {
	if p == nil {
		return
	}
	p.scratchMu.Lock()
	p.scratches = nil
	p.scratchMu.Unlock()
	p.tileMu.Lock()
	p.tileRGBA32Fs = nil
	p.tile32Ps = nil
	p.tile64s = nil
	p.tileMu.Unlock()
	for i := range p.nrgbaBuckets {
		p.nrgbaMu[i].Lock()
		for _, pix := range p.nrgbaBuckets[i] {
			if cap(pix) > 0 && cap(pix) <= pdfCompositeNRGBAMaxBytes {
				b := pix[:0]
				pdfCompositeNRGBABucketPools[i].Put(&b)
			}
		}
		p.nrgbaBuckets[i] = nil
		p.nrgbaMu[i].Unlock()
	}
	p.nrgbaBytes.Store(0)
	p.slotMu.Lock()
	p.parallelSlots = nil
	p.slotMu.Unlock()
}

// acquireWorkerBuf 从文档级并发池获取可复用并行瓦片工作缓冲
// 返回: *pdfCompositeTileWorkerBuf 独占工作缓冲
func (p *pdfCompositePool) acquireWorkerBuf() *pdfCompositeTileWorkerBuf {
	if p != nil {
		p.slotMu.Lock()
		if n := len(p.parallelSlots); n > 0 {
			w := p.parallelSlots[n-1]
			p.parallelSlots[n-1] = nil
			p.parallelSlots = p.parallelSlots[:n-1]
			p.slotMu.Unlock()
			return w
		}
		p.slotMu.Unlock()
	}
	return &pdfCompositeTileWorkerBuf{scratch: &pdfCompositeScratch{}}
}

// releaseWorkerBuf 将并行瓦片工作缓冲归还文档级并发池供后续合成区复用
// 入参: w 待归还工作缓冲
func (p *pdfCompositePool) releaseWorkerBuf(w *pdfCompositeTileWorkerBuf) {
	if p == nil || w == nil {
		return
	}
	p.slotMu.Lock()
	if len(p.parallelSlots) < 24 {
		p.parallelSlots = append(p.parallelSlots, w)
	}
	p.slotMu.Unlock()
}

// groupCacheKey 生成透明组或静态文字挖空组在页级缓存中的唯一键
// 返回: pdfGroupCacheKey 组缓存键
func (n pdfCompositeNode) groupCacheKey() pdfGroupCacheKey {
	key := pdfGroupCacheKey{group: n.group, textObject: n.textObject}
	if n.group == &pdfTextKnockoutGroup && len(n.children) != 0 {
		if n.children[0].text != nil {
			key.firstText = n.children[0].text
		} else {
			key.firstText = n.children[0].glyph
		}
	}
	return key
}

// direct 检查sRGB图元能否使用标准OFD透明度而无需背景合成
// 返回: bool 是否可直接转换
func (n *pdfCompositeNode) direct() bool {
	if g := n.group; g != nil {
		single := n.textObject != nil && len(n.children) == 1 && (n.children[0].glyph != nil || n.children[0].text != nil && len(n.children[0].text.Glyphs) == 1)
		if g.Knockout && !single || !g.Isolated && g.SoftMask != nil || !codecpdf.NormalBlend(g.BlendMode) || g.ColorSpace != nil && !g.ColorSpace.SRGBEquivalent() {
			return false
		}
		for i := range n.children {
			child := &n.children[i]
			if !child.direct() {
				return false
			}
			if g.Alpha != 1 && child.group == nil {
				style, _, _ := child.stylePtr()
				if style.SoftMask != nil {
					return false
				}
			}
		}
		return true
	}
	s, fill, stroke := n.stylePtr()
	if (n.image == nil || n.image.Image.ImageMask) && (fill && s.Fill.Shading != nil || stroke && s.Stroke.Shading != nil) {
		return false
	}
	if n.image != nil && n.image.Image.ImageMask && s.Fill.Tiling != nil {
		return false
	}
	if fill && stroke {
		sameAlpha := n.path != nil && s.Fill.Alpha == s.Stroke.Alpha && !s.AlphaIsShape && !s.FillOverprint && !s.StrokeOverprint
		if s.SoftMask != nil || !sameAlpha && (s.Fill.Alpha != 1 || s.Stroke.Alpha != 1) {
			return false
		}
	}
	if n.image != nil && s.FillOverprint {
		return false
	}
	return codecpdf.NormalBlend(s.BlendMode) && !(fill && s.FillOverprint && codecpdf.OverprintNeedsSeparation(s.Fill) || stroke && s.StrokeOverprint && codecpdf.OverprintNeedsSeparation(s.Stroke))
}

// stylePtr 返回图元图形状态指针，避免热路径拷贝数百字节Style值
// 返回: *pdfgo.Style 图形状态指针, bool 是否填充, bool 是否描边
func (n *pdfCompositeNode) stylePtr() (*pdfgo.Style, bool, bool) {
	if n.path != nil {
		return &n.path.Style, n.path.Fill, n.path.Stroke
	}
	if n.text != nil {
		mode := n.text.Mode % 4
		return &n.text.Style, mode == 0 || mode == 2, mode == 1 || mode == 2
	}
	return &n.image.Style, true, false
}

// style 获取图元实际使用的图形状态
// 返回: pdfgo.Style 图形状态, bool 是否填充, bool 是否描边
func (n pdfCompositeNode) style() (pdfgo.Style, bool, bool) {
	if n.path != nil {
		return n.path.Style, n.path.Fill, n.path.Stroke
	}
	if n.text != nil {
		mode := n.text.Mode % 4
		return n.text.Style, mode == 0 || mode == 2, mode == 1 || mode == 2
	}
	return n.image.Style, true, false
}

// emit 向现有转换器交付原始图元
// 入参: visitor 图元访问器
// 返回: error 转换错误
func (n pdfCompositeNode) emit(visitor pdfgo.Visitor) error {
	if n.path != nil {
		return visitor.Path(*n.path)
	}
	if n.text != nil {
		return visitor.Text(*n.text)
	}
	if n.image != nil {
		return visitor.Image(*n.image)
	}
	if n.textObject != nil || n.glyph != nil {
		for _, child := range n.children {
			if err := child.emit(visitor); err != nil {
				return err
			}
		}
		return nil
	}
	return visitor.Group(*n.group, func(v pdfgo.Visitor) error {
		for _, child := range n.children {
			if err := child.emit(v); err != nil {
				return err
			}
		}
		return nil
	})
}

// coverage 构建白色几何覆盖，颜色和透明度由合成器单独计算
// 入参: p 局部导入器, stroke 是否只取描边
// 返回: error 几何错误
func (n pdfCompositeNode) coverage(p *pdfImporter, stroke bool) error {
	if n.group != nil {
		for _, child := range n.children {
			if child.group != nil {
				if err := child.coverage(p, false); err != nil {
					return err
				}
				continue
			}
			_, fill, hasStroke := child.stylePtr()
			if fill {
				if err := child.coverage(p, false); err != nil {
					return err
				}
			}
			if hasStroke {
				if err := child.coverage(p, true); err != nil {
					return err
				}
			}
		}
		return nil
	}
	stylePtr, _, _ := n.stylePtr()
	style := *stylePtr
	style.Fill, style.Stroke = pdfgo.Paint{RGB: [3]float64{1, 1, 1}, Alpha: 1}, pdfgo.Paint{RGB: [3]float64{1, 1, 1}, Alpha: 1}
	style.SoftMask, style.BlendMode = nil, "Normal"
	style.Transfer = nil
	style.FillOverprint, style.StrokeOverprint = false, false
	if n.path != nil {
		mark := *n.path
		mark.Style = style
		mark.Fill, mark.Stroke = !stroke, stroke
		return p.path(mark)
	}
	if n.text != nil {
		mark := *n.text
		mark.Style = style
		mark.Mode = 0
		if stroke {
			mark.Mode = 1
		}
		return p.text(mark)
	}
	mark := n.image
	path := pdfgo.Path{
		Ops: []pdfgo.PathOp{pdfgo.PathMoveTo, pdfgo.PathLineTo, pdfgo.PathLineTo, pdfgo.PathLineTo, pdfgo.PathClose},
		Points: []pdfgo.Point{
			mark.Matrix.Apply(pdfgo.Point{}),
			mark.Matrix.Apply(pdfgo.Point{X: 1}),
			mark.Matrix.Apply(pdfgo.Point{X: 1, Y: 1}),
			mark.Matrix.Apply(pdfgo.Point{Y: 1}),
		},
	}
	return p.path(pdfgo.PathMark{Path: path, Style: style, Fill: true})
}

// expandDirty 将绘制影响区域并入当前合成器的有效脏矩形
// 入参: r 局部像素区域
func (c *pdfCompositor) expandDirty(r image.Rectangle) {
	if r.Empty() {
		return
	}
	if c.dirty.Empty() {
		c.dirty = r
		return
	}
	c.dirty = c.dirty.Union(r)
}

// coverage 复用已编译的覆盖场景，跳过与当前区域无交集的图元
// 几何编译前让出调度，避免单线程运行时积累已失效的临时对象
// 入参: node 图元, stroke 是否描边
// 返回: image.Image 当前区域覆盖或空值, error 编译或渲染错误
func (c *pdfCompositor) coverage(node pdfCompositeNode, stroke bool) (image.Image, error) {
	key := pdfCompositeKey{path: node.path, text: node.text, image: node.image, stroke: stroke}
	if b, ok := c.cache.bounds[key]; ok && (b.X >= c.box.X+c.box.W || b.Y >= c.box.Y+c.box.H || b.X+b.W <= c.box.X || b.Y+b.H <= c.box.Y) {
		return nil, nil
	}
	if node.text != nil && len(node.text.Font.Program) == 0 && node.text.Font.BoundingBox != nil {
		b := c.importer.compositeTextBounds(*node.text, stroke)
		if b.X >= c.box.X+c.box.W || b.Y >= c.box.Y+c.box.H || b.X+b.W <= c.box.X || b.Y+b.H <= c.box.Y {
			return nil, nil
		}
	}
	geometry, err := c.geometry(node, stroke)
	if err != nil {
		return nil, err
	}
	b := geometry.box
	if geometry.scene == nil || b.X >= c.box.X+c.box.W || b.Y >= c.box.Y+c.box.H || b.X+b.W <= c.box.X || b.Y+b.H <= c.box.Y {
		return nil, nil
	}
	var mask image.Image
	if geometry.clip != nil {
		mask, err = c.clipMask(geometry.clip)
		if err != nil || mask == nil {
			return nil, err
		}
	}
	target, err := c.acquireCoverage()
	if err != nil {
		return nil, err
	}
	coverage, err := c.importer.renderGroupSceneInto(geometry.scene, c.box, target)
	if err != nil {
		c.releaseCoverage(target)
		return nil, err
	}
	if mask != nil {
		applied, any := applyClipMask(coverage, mask, image.Point{})
		if !any {
			c.releaseCoverage(coverage)
			return nil, nil
		}
		if applied != coverage {
			c.releaseCoverage(coverage)
			coverage = applied
		}
	}
	return coverage, nil
}

// coverageRect 按图元边界与当前块的交集紧致像素框渲染覆盖缓冲，避免微小图元清空整块画布
// 入参: node 图元, stroke 是否描边
// 返回: image.Image 紧致覆盖图像, image.Rectangle 当前块内像素范围, error 编译或渲染错误
func (c *pdfCompositor) coverageRect(node pdfCompositeNode, stroke bool) (image.Image, image.Rectangle, error) {
	key := pdfCompositeKey{path: node.path, text: node.text, image: node.image, stroke: stroke}
	if b, ok := c.cache.bounds[key]; ok && (b.X >= c.box.X+c.box.W || b.Y >= c.box.Y+c.box.H || b.X+b.W <= c.box.X || b.Y+b.H <= c.box.Y) {
		return nil, image.Rectangle{}, nil
	}
	if node.text != nil && len(node.text.Font.Program) == 0 && node.text.Font.BoundingBox != nil {
		b := c.importer.compositeTextBounds(*node.text, stroke)
		if b.X >= c.box.X+c.box.W || b.Y >= c.box.Y+c.box.H || b.X+b.W <= c.box.X || b.Y+b.H <= c.box.Y {
			return nil, image.Rectangle{}, nil
		}
	}
	geometry, err := c.geometry(node, stroke)
	if err != nil {
		return nil, image.Rectangle{}, err
	}
	b := geometry.box
	if geometry.scene == nil || b.X >= c.box.X+c.box.W || b.Y >= c.box.Y+c.box.H || b.X+b.W <= c.box.X || b.Y+b.H <= c.box.Y {
		return nil, image.Rectangle{}, nil
	}
	region := c.pixelBounds(b)
	if region.Empty() {
		return nil, image.Rectangle{}, nil
	}
	var mask image.Image
	if geometry.clip != nil {
		mask, err = c.clipMask(geometry.clip)
		if err != nil || mask == nil {
			return nil, image.Rectangle{}, err
		}
	}
	step := 25.4 / c.importer.rasterDPI
	subBox := Box{X: c.box.X + float64(region.Min.X)*step, Y: c.box.Y + float64(region.Min.Y)*step, W: float64(region.Dx()) * step, H: float64(region.Dy()) * step}
	target, err := c.acquireCoverageBox(subBox)
	if err != nil {
		return nil, image.Rectangle{}, err
	}
	coverage, err := c.importer.renderGroupSceneInto(geometry.scene, subBox, target)
	if err != nil {
		c.releaseCoverage(target)
		return nil, image.Rectangle{}, err
	}
	if mask != nil {
		applied, any := applyClipMask(coverage, mask, region.Min)
		if !any {
			c.releaseCoverage(coverage)
			return nil, image.Rectangle{}, nil
		}
		if applied != coverage {
			c.releaseCoverage(coverage)
			coverage = applied
		}
	}
	return coverage, region, nil
}

// clipMask 在当前合成块按共享裁剪键缓存一次复杂非矩形裁剪的光栅蒙版
// 入参: clip 规范化裁剪
// 返回: image.Image 当前块裁剪蒙版或空值, error 编译或渲染错误
func (c *pdfCompositor) clipMask(clip *pdfCompositeClip) (image.Image, error) {
	if clip == nil || len(clip.path) == 0 {
		return nil, nil
	}
	b := clip.box
	if b.X >= c.box.X+c.box.W || b.Y >= c.box.Y+c.box.H || b.X+b.W <= c.box.X || b.Y+b.H <= c.box.Y {
		return nil, nil
	}
	key := pdfClipMaskKey{key: clip.key, box: c.box, width: c.width, height: c.height, dpi: c.importer.rasterDPI}
	if c.clipMasks != nil {
		if cached, ok := c.clipMasks[key]; ok {
			return cached, nil
		}
	}
	if clip.scene == nil {
		geometry, err := c.importer.renderer.Geometry()
		if err != nil {
			return nil, err
		}
		compiler := semanticCompiler{geometry: geometry, page: &RasterPage{Width: c.importer.pageWidth, Height: c.importer.pageHeight, DPI: c.importer.rasterDPI}}
		if err := compiler.command(clip.path, Paint{Color: color.RGBA{255, 255, 255, 255}}, false, nil, IdentityMatrix(), nil); err != nil {
			return nil, err
		}
		clip.scene = compiler.page
	}
	target, err := c.acquireCoverage()
	if err != nil {
		return nil, err
	}
	rendered, err := c.importer.renderGroupSceneInto(clip.scene, c.box, target)
	if err != nil {
		c.releaseCoverage(target)
		return nil, err
	}
	if rgba, ok := rendered.(*image.RGBA); ok {
		any := false
		for i := 3; i < len(rgba.Pix); i += 4 {
			if rgba.Pix[i] != 0 {
				any = true
				break
			}
		}
		if !any {
			c.releaseCoverage(rendered)
			rendered = nil
		}
	}
	if c.clipMasks == nil {
		c.clipMasks = map[pdfClipMaskKey]image.Image{}
	}
	c.clipMasks[key] = rendered
	return rendered, nil
}

// axisAlignedFullCoverage 判断无复杂裁剪的轴对齐矩形是否与当前块像素网格精确对齐，对齐时跳过覆盖光栅化
// 入参: node 图元, outline 是否描边
// 返回: image.Rectangle 当前块内满覆盖像素区域, bool 是否精确判定为满覆盖或空覆盖
func (c *pdfCompositor) axisAlignedFullCoverage(node pdfCompositeNode, outline bool) (image.Rectangle, bool) {
	if outline || node.text != nil || node.group != nil {
		return image.Rectangle{}, false
	}
	switch c.importer.editor.Backends().Compiler.(type) {
	case DefaultBackend, *DefaultBackend, OFDCompiler, *OFDCompiler:
	default:
		return image.Rectangle{}, false
	}
	var rect Box
	var style *pdfgo.Style
	if node.path != nil {
		var ok bool
		rect, ok = pdfClipAxisBox(node.path.Path, c.importer.matrix)
		if !ok || rect.W < 1e-6 || rect.H < 1e-6 {
			return image.Rectangle{}, false
		}
		style = &node.path.Style
	} else if node.image != nil {
		m := c.importer.matrix.Mul(node.image.Matrix)
		if !(m[1] == 0 && m[2] == 0 || m[0] == 0 && m[3] == 0) {
			return image.Rectangle{}, false
		}
		p0 := m.Apply(pdfgo.Point{})
		p1 := m.Apply(pdfgo.Point{X: 1, Y: 1})
		if !finite(p0.X) || !finite(p0.Y) || !finite(p1.X) || !finite(p1.Y) {
			return image.Rectangle{}, false
		}
		x0, x1 := math.Min(p0.X, p1.X), math.Max(p0.X, p1.X)
		y0, y1 := math.Min(p0.Y, p1.Y), math.Max(p0.Y, p1.Y)
		if x1-x0 < 1e-6 || y1-y0 < 1e-6 {
			return image.Rectangle{}, false
		}
		rect = Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
		style = &node.image.Style
	} else {
		return image.Rectangle{}, false
	}
	rx0, ry0, rx1, ry1 := rect.X, rect.Y, rect.X+rect.W, rect.Y+rect.H
	for cur := style.Clips; cur != nil; cur = cur.Parent {
		cb, ok := pdfClipAxisBox(cur.Path, c.importer.matrix)
		if !ok {
			return image.Rectangle{}, false
		}
		rx0, ry0 = math.Max(rx0, cb.X), math.Max(ry0, cb.Y)
		rx1, ry1 = math.Min(rx1, cb.X+cb.W), math.Min(ry1, cb.Y+cb.H)
		if rx1 <= rx0 || ry1 <= ry0 {
			return image.Rectangle{}, true
		}
	}
	rx0, ry0 = math.Max(rx0, 0), math.Max(ry0, 0)
	rx1, ry1 = math.Min(rx1, c.importer.pageWidth), math.Min(ry1, c.importer.pageHeight)
	if rx1 <= rx0 || ry1 <= ry0 {
		return image.Rectangle{}, true
	}
	x0, y0 := math.Max(rx0, c.box.X), math.Max(ry0, c.box.Y)
	x1, y1 := math.Min(rx1, c.box.X+c.box.W), math.Min(ry1, c.box.Y+c.box.H)
	if x1 <= x0 || y1 <= y0 {
		return image.Rectangle{}, true
	}
	step := 25.4 / c.importer.rasterDPI
	fx0, fy0 := (x0-c.box.X)/step, (y0-c.box.Y)/step
	fx1, fy1 := (x1-c.box.X)/step, (y1-c.box.Y)/step
	ix0, iy0 := math.Round(fx0), math.Round(fy0)
	ix1, iy1 := math.Round(fx1), math.Round(fy1)
	if math.Abs(fx0-ix0) > 1e-4 || math.Abs(fy0-iy0) > 1e-4 || math.Abs(fx1-ix1) > 1e-4 || math.Abs(fy1-iy1) > 1e-4 {
		return image.Rectangle{}, false
	}
	px0 := max(0, min(c.width, int(ix0)))
	py0 := max(0, min(c.height, int(iy0)))
	px1 := max(0, min(c.width, int(ix1)))
	py1 := max(0, min(c.height, int(iy1)))
	return image.Rect(px0, py0, px1, py1), true
}

// geometry 缓存图元或组的实际覆盖场景与像素对齐边界
// 入参: node 图元或组, stroke 是否描边
// 返回: pdfCompositeGeometry 覆盖场景, error 编译错误
func (c *pdfCompositor) geometry(node pdfCompositeNode, stroke bool) (pdfCompositeGeometry, error) {
	key := pdfCompositeKey{path: node.path, text: node.text, image: node.image, stroke: stroke}
	if c.parallel {
		if geom, ok := c.parallelGeoms[key]; ok {
			return geom, nil
		}
	}
	cache := c.cache.geometryCache()
	sceneKey := pdfCompositeSceneKey{owner: c.cache, mark: key}
	geometry, ok := cache.get(sceneKey)
	if !ok {
		runtime.Gosched()
		var err error
		geometry, err = c.importer.compileCoverage(node, stroke)
		if err != nil {
			return geometry, err
		}
		if c.cache.bounds == nil {
			c.cache.bounds = make(map[pdfCompositeKey]Box)
		}
		c.cache.bounds[key] = geometry.box
		cost := 256
		if geometry.scene != nil {
			cost += rasterCommandsCost(geometry.scene.Commands, cache.limit-cost)
		}
		cache.put(sceneKey, geometry, cost)
	}
	return geometry, nil
}

// geometryBounds 复用已度量边界，场景淘汰后不因范围判断而重新编译
// 入参: node 图元, stroke 是否描边
// 返回: Box 覆盖范围, error 编译错误
func (c *pdfCompositor) geometryBounds(node pdfCompositeNode, stroke bool) (Box, error) {
	key := pdfCompositeKey{path: node.path, text: node.text, image: node.image, stroke: stroke}
	if c.parallel {
		if geom, ok := c.parallelGeoms[key]; ok {
			return geom.box, nil
		}
	}
	if box, ok := c.cache.bounds[key]; ok {
		return box, nil
	}
	geometry, err := c.geometry(node, stroke)
	return geometry.box, err
}

// coverageBounds 合并实际覆盖边界并复用图元编译缓存，不采用字体估算范围
// 入参: node 图元或透明组
// 返回: Box 覆盖范围, error 编译或取消错误
func (c *pdfCompositor) coverageBounds(node pdfCompositeNode) (Box, error) {
	if err := c.importer.ctx.Err(); err != nil {
		return Box{}, err
	}
	var box Box
	if node.group != nil {
		for _, child := range node.children {
			bounds, err := c.coverageBounds(child)
			if err != nil {
				return Box{}, err
			}
			box = unionTextBox(box, bounds)
		}
		return box, nil
	}
	_, fill, stroke := node.stylePtr()
	for _, outline := range []bool{false, true} {
		if outline && !stroke || !outline && !fill {
			continue
		}
		bounds, err := c.geometryBounds(node, outline)
		if err != nil {
			return Box{}, err
		}
		box = unionTextBox(box, bounds)
	}
	return box, nil
}

// groupBounds 缓存组内实际覆盖范围，外部字体沿用描述符保守边界
// 入参: node 透明组
// 返回: Box 组覆盖范围, error 几何编译错误
func (c *pdfCompositor) groupBounds(node pdfCompositeNode) (Box, error) {
	key := node.groupCacheKey()
	if box, found := c.cache.groups[key]; found {
		return box, nil
	}
	var box Box
	for _, child := range node.children {
		if err := c.importer.ctx.Err(); err != nil {
			return Box{}, err
		}
		if child.group != nil {
			bounds, err := c.groupBounds(child)
			if err != nil {
				return Box{}, err
			}
			box = unionTextBox(box, bounds)
			continue
		}
		bounds, err := c.markBounds(child)
		if err != nil {
			return Box{}, err
		}
		box = unionTextBox(box, bounds)
	}
	if c.cache.groups == nil {
		c.cache.groups = make(map[pdfGroupCacheKey]Box)
	}
	c.cache.groups[key] = box
	return box, nil
}

// markBounds 合并图元的填充与描边范围，外部字体不在排除阶段加载
// 入参: node 基本图元
// 返回: Box 图元覆盖范围, error 几何编译错误
func (c *pdfCompositor) markBounds(node pdfCompositeNode) (Box, error) {
	_, fill, stroke := node.stylePtr()
	var box Box
	for _, outline := range []bool{false, true} {
		if outline && !stroke || !outline && !fill {
			continue
		}
		if node.text != nil && len(node.text.Font.Program) == 0 && node.text.Font.BoundingBox != nil {
			box = unionTextBox(box, c.importer.compositeTextBounds(*node.text, outline))
			continue
		}
		bounds, err := c.geometryBounds(node, outline)
		if err != nil {
			return Box{}, err
		}
		box = unionTextBox(box, bounds)
	}
	return box, nil
}

// pixelBounds 将页面范围映射到当前块，保留一像素余量供浮点边界与抗锯齿使用
// 入参: box 页面范围
// 返回: image.Rectangle 当前块内的像素范围
func (c *pdfCompositor) pixelBounds(box Box) image.Rectangle {
	if box.W <= 0 || box.H <= 0 {
		return image.Rectangle{}
	}
	step := 25.4 / c.importer.rasterDPI
	x0 := int(math.Max(0, math.Min(float64(c.width), math.Floor((box.X-c.box.X)/step)-1)))
	y0 := int(math.Max(0, math.Min(float64(c.height), math.Floor((box.Y-c.box.Y)/step)-1)))
	x1 := int(math.Max(0, math.Min(float64(c.width), math.Ceil((box.X+box.W-c.box.X)/step)+1)))
	y1 := int(math.Max(0, math.Min(float64(c.height), math.Ceil((box.Y+box.H-c.box.Y)/step)+1)))
	return image.Rect(x0, y0, x1, y1)
}

// acquireCoverage 借用当前块的独占画布，保留活动画布供嵌套合成读取
// 返回: *image.RGBA 未清空画布，不支持缓冲绘制的后端返回nil, error 无效绘制区域
func (c *pdfCompositor) acquireCoverage() (*image.RGBA, error) {
	return c.acquireCoverageBox(c.box)
}

// acquireCoverageBox 按目标页面范围借用紧致尺寸的独占覆盖画布，复用底层字节缓冲
// 入参: box 页面绘制范围
// 返回: *image.RGBA 未清空画布，不支持缓冲绘制的后端返回nil, error 无效绘制区域
func (c *pdfCompositor) acquireCoverageBox(box Box) (*image.RGBA, error) {
	if _, ok := c.importer.editor.Backends().Raster.(RasterBufferBackend); !ok {
		return nil, nil
	}
	page := RasterPage{Width: box.W, Height: box.H, DPI: c.importer.rasterDPI}
	w, h, err := page.PixelSize()
	if err != nil {
		return nil, err
	}
	if c.scratch == nil {
		c.scratch = &pdfCompositeScratch{}
	}
	need := 4 * w * h
	selected := -1
	for i, pix := range c.scratch.subRasters {
		if cap(pix) >= need && (selected < 0 || cap(pix) < cap(c.scratch.subRasters[selected])) {
			selected = i
		}
	}
	var pix []byte
	if selected >= 0 {
		pix = c.scratch.subRasters[selected][:need]
		c.scratch.subRasters[selected] = nil
	} else {
		allocCap := need
		const maxNeed = 4 * pdfCompositeTileSize * pdfCompositeTileSize
		if allocCap > 0 && allocCap <= maxNeed {
			if allocCap <= 32768 {
				allocCap = 32768
			} else {
				allocCap = maxNeed
			}
		}
		pix = make([]byte, need, allocCap)
	}
	return &image.RGBA{Pix: pix, Stride: 4 * w, Rect: image.Rect(0, 0, w, h)}, nil
}

// releaseCoverage 归还当前调用不再读取的画布，槽满时优先保留更大容量缓冲
// 入参: coverage 当前调用的覆盖图像
func (c *pdfCompositor) releaseCoverage(coverage image.Image) {
	if _, ok := c.importer.editor.Backends().Raster.(RasterBufferBackend); !ok || c.scratch == nil {
		return
	}
	if buffer, ok := coverage.(*image.RGBA); ok && buffer != nil && cap(buffer.Pix) <= 4*pdfCompositeTileSize*pdfCompositeTileSize {
		smallest := -1
		for i, stored := range c.scratch.subRasters {
			if stored == nil {
				c.scratch.subRasters[i] = buffer.Pix
				return
			}
			if smallest < 0 || cap(stored) < cap(c.scratch.subRasters[smallest]) {
				smallest = i
			}
		}
		if smallest >= 0 && cap(buffer.Pix) > cap(c.scratch.subRasters[smallest]) {
			c.scratch.subRasters[smallest] = buffer.Pix
		}
	}
}

// acquirePixels 为当前合成器借用独立像素缓冲
// 入参: count 所需像素数量
// 返回: []pdfCompositePixel 尚未初始化的独占缓冲
func (c *pdfCompositor) acquirePixels(count int) []pdfCompositePixel {
	if c.scratch == nil {
		c.scratch = &pdfCompositeScratch{}
	}
	return c.scratch.pixels.Acquire(count)
}

// releasePixels 归还当前调用已不再访问的像素缓冲
// 入参: pixels 当前调用借用的缓冲
func (c *pdfCompositor) releasePixels(pixels []pdfCompositePixel) {
	if c.scratch != nil {
		c.scratch.pixels.Release(pixels)
	}
}

// acquireMasks32 为当前合成器借用单精度软蒙版缓冲，按固定档位规整容量
// 入参: count 所需像素数量
// 返回: []float32 尚未初始化的单精度蒙版缓冲
func (c *pdfCompositor) acquireMasks32(count int) []float32 {
	if c.scratch == nil {
		c.scratch = &pdfCompositeScratch{}
	}
	selected := -1
	for i, buf := range c.scratch.masks32 {
		if cap(buf) >= count && (selected < 0 || cap(buf) < cap(c.scratch.masks32[selected])) {
			selected = i
		}
	}
	if selected >= 0 {
		buf := c.scratch.masks32[selected]
		c.scratch.masks32[selected] = nil
		return buf[:count]
	}
	allocCap := count
	const maxCap = pdfCompositeTileSize * pdfCompositeTileSize
	if allocCap > 0 && allocCap <= maxCap {
		if allocCap <= 8192 {
			allocCap = 8192
		} else {
			allocCap = maxCap
		}
	}
	return make([]float32, count, allocCap)
}

// releaseMasks32 归还单精度软蒙版缓冲，槽满时优先保留大容量切片
// 入参: mask 当前调用借用的蒙版缓冲
func (c *pdfCompositor) releaseMasks32(mask []float32) {
	if c.scratch == nil || len(mask) == 0 || cap(mask) > pdfCompositeTileSize*pdfCompositeTileSize {
		return
	}
	smallest := -1
	for i, stored := range c.scratch.masks32 {
		if stored == nil {
			c.scratch.masks32[i] = mask
			return
		}
		if smallest < 0 || cap(stored) < cap(c.scratch.masks32[smallest]) {
			smallest = i
		}
	}
	if smallest >= 0 && cap(mask) > cap(c.scratch.masks32[smallest]) {
		c.scratch.masks32[smallest] = mask
	}
}

// acquireChannels 借用图案通道标记，仅在设备函数需要时分配
// 入参: count 当前块像素数
// 返回: []uint8 尚未初始化的独占通道缓冲
func (c *pdfCompositor) acquireChannels(count int) []uint8 {
	if c.scratch == nil {
		c.scratch = &pdfCompositeScratch{}
	}
	return c.scratch.channels.Acquire(count)
}

// releaseChannels 归还不再参与嵌套合成的通道标记
// 入参: channels 当前调用借用的通道缓冲
func (c *pdfCompositor) releaseChannels(channels []uint8) {
	if c.scratch != nil {
		c.scratch.channels.Release(channels)
	}
}

// acquireRGBA32F 为当前合成器借用16字节预乘像素缓冲，按档位规整容量避免尺寸碎片分配
// 入参: count 所需像素数量
// 返回: []codecpdf.RGBA32F 尚未初始化的16字节预乘缓冲
func (c *pdfCompositor) acquireRGBA32F(count int) []codecpdf.RGBA32F {
	if c.scratch == nil {
		c.scratch = &pdfCompositeScratch{}
	}
	selected := -1
	for i, buf := range c.scratch.rgba32f {
		if cap(buf) >= count && (selected < 0 || cap(buf) < cap(c.scratch.rgba32f[selected])) {
			selected = i
		}
	}
	if selected >= 0 {
		buf := c.scratch.rgba32f[selected]
		c.scratch.rgba32f[selected] = nil
		return buf[:count]
	}
	allocCap := count
	const maxCap = pdfCompositeTileSize * pdfCompositeTileSize
	if allocCap > 0 && allocCap <= maxCap {
		if allocCap <= 4096 {
			allocCap = 4096
		} else {
			allocCap = maxCap
		}
	}
	return make([]codecpdf.RGBA32F, count, allocCap)
}

// releaseRGBA32F 归还16字节预乘像素缓冲，槽满时优先保留大容量切片
// 入参: pixels 当前调用借用的缓冲
func (c *pdfCompositor) releaseRGBA32F(pixels []codecpdf.RGBA32F) {
	if c.scratch == nil || len(pixels) == 0 || cap(pixels) > pdfCompositeTileSize*pdfCompositeTileSize {
		return
	}
	smallest := -1
	for i, stored := range c.scratch.rgba32f {
		if stored == nil {
			c.scratch.rgba32f[i] = pixels
			return
		}
		if smallest < 0 || cap(stored) < cap(c.scratch.rgba32f[smallest]) {
			smallest = i
		}
	}
	if smallest >= 0 && cap(pixels) > cap(c.scratch.rgba32f[smallest]) {
		c.scratch.rgba32f[smallest] = pixels
	}
}

// acquirePixels32P 为当前合成器借用24字节预乘像素缓冲，按档位规整容量避免尺寸碎片分配
// 入参: count 所需像素数量
// 返回: []codecpdf.CompositePixel32P 尚未初始化的24字节预乘缓冲
func (c *pdfCompositor) acquirePixels32P(count int) []codecpdf.CompositePixel32P {
	if c.scratch == nil {
		c.scratch = &pdfCompositeScratch{}
	}
	selected := -1
	for i, buf := range c.scratch.pixels32p {
		if cap(buf) >= count && (selected < 0 || cap(buf) < cap(c.scratch.pixels32p[selected])) {
			selected = i
		}
	}
	if selected >= 0 {
		buf := c.scratch.pixels32p[selected]
		c.scratch.pixels32p[selected] = nil
		return buf[:count]
	}
	allocCap := count
	const maxCap = pdfCompositeTileSize * pdfCompositeTileSize
	if allocCap > 0 && allocCap <= maxCap {
		if allocCap <= 4096 {
			allocCap = 4096
		} else {
			allocCap = maxCap
		}
	}
	return make([]codecpdf.CompositePixel32P, count, allocCap)
}

// releasePixels32P 归还24字节预乘像素缓冲，槽满时优先保留大容量切片
// 入参: pixels 当前调用借用的缓冲
func (c *pdfCompositor) releasePixels32P(pixels []codecpdf.CompositePixel32P) {
	if c.scratch == nil || len(pixels) == 0 || cap(pixels) > pdfCompositeTileSize*pdfCompositeTileSize {
		return
	}
	smallest := -1
	for i, stored := range c.scratch.pixels32p {
		if stored == nil {
			c.scratch.pixels32p[i] = pixels
			return
		}
		if smallest < 0 || cap(stored) < cap(c.scratch.pixels32p[smallest]) {
			smallest = i
		}
	}
	if smallest >= 0 && cap(pixels) > cap(c.scratch.pixels32p[smallest]) {
		c.scratch.pixels32p[smallest] = pixels
	}
}

// releaseSoftMasks 仅归还当前合成器本地创建的软蒙版缓冲，保留共享的复杂裁剪缓存与只读父软蒙版
func (c *pdfCompositor) releaseSoftMasks() {
	if c.scratch != nil {
		for _, mask := range c.masks {
			c.scratch.masks.Release(mask)
		}
		for _, mask := range c.masks32 {
			c.releaseMasks32(mask)
		}
		for _, entry := range c.masks32State {
			if len(entry.data) > 0 {
				c.releaseMasks32(entry.data)
			}
		}
	}
	clear(c.masks)
	clear(c.masks32)
	clear(c.masks32State)
}

// releaseMasks 在当前块绘制结束后归还蒙版与复杂裁剪掩码，不清空只读父软蒙版缓存
func (c *pdfCompositor) releaseMasks() {
	c.releaseSoftMasks()
	for _, mask := range c.clipMasks {
		if mask != nil {
			c.releaseCoverage(mask)
		}
	}
	clear(c.clipMasks)
}

// ensureCompositePool 按需为当前导入器初始化长生命周期合成缓冲池
// 返回: *pdfCompositePool 合成缓冲池
func (p *pdfImporter) ensureCompositePool() *pdfCompositePool {
	if p.compositePool == nil {
		p.compositePool = newPDFCompositePool(p.runtime)
	}
	return p.compositePool
}

// serialLocalBuf 仅在无并行瓦片Goroutine活跃时返回工作Goroutine私有无锁缓冲
// 返回: *pdfCompositeLocalBuf 私有缓冲或nil
func (p *pdfImporter) serialLocalBuf() *pdfCompositeLocalBuf {
	if p.localBuf != nil && (p.inParallelTiles == nil || p.inParallelTiles.Load() == 0) {
		return p.localBuf
	}
	return nil
}

// acquireCompositeScratch 优先无锁借用工作Goroutine私有暂存器，重入时回退文档级分锁池
// 返回: *pdfCompositeScratch 暂存器, bool 是否来自文档主池
func (p *pdfImporter) acquireCompositeScratch() (*pdfCompositeScratch, bool) {
	if lb := p.serialLocalBuf(); lb != nil && !lb.scratchBusy {
		lb.scratchBusy = true
		if lb.scratch == nil {
			lb.scratch = &pdfCompositeScratch{}
		}
		return lb.scratch, true
	}
	if p.compositePool != nil {
		pool := p.compositePool
		pool.scratchMu.Lock()
		if n := len(pool.scratches); n > 0 {
			s := pool.scratches[n-1]
			pool.scratches[n-1] = nil
			pool.scratches = pool.scratches[:n-1]
			pool.scratchMu.Unlock()
			return s, true
		}
		pool.scratchMu.Unlock()
		return &pdfCompositeScratch{}, true
	}
	return acquireCompositeScratch(), false
}

// releaseCompositeScratch 归还暂存器至私有无锁槽、文档级分锁池或全局池
// 入参: s 待归还暂存器, fromMain 是否来自文档主池
func (p *pdfImporter) releaseCompositeScratch(s *pdfCompositeScratch, fromMain bool) {
	if s == nil {
		return
	}
	if lb := p.serialLocalBuf(); lb != nil && lb.scratchBusy && lb.scratch == s {
		lb.scratchBusy = false
		return
	}
	if fromMain && p.compositePool != nil {
		pool := p.compositePool
		pool.scratchMu.Lock()
		if len(pool.scratches) < 24 {
			pool.scratches = append(pool.scratches, s)
			pool.scratchMu.Unlock()
			return
		}
		pool.scratchMu.Unlock()
	}
	releaseCompositeScratch(s)
}

// acquireTileRGBA32F 优先无锁借用私有16字节预乘瓦片缓冲，重入时回退文档级分锁池
// 入参: count 所需像素数
// 返回: []codecpdf.RGBA32F 已清零像素切片, bool 是否来自文档主池
func (p *pdfImporter) acquireTileRGBA32F(count int) ([]codecpdf.RGBA32F, bool) {
	if lb := p.serialLocalBuf(); lb != nil && !lb.rgba32fBusy {
		lb.rgba32fBusy = true
		if cap(lb.tileRGBA32F) < count {
			allocCap := max(count, pdfCompositeTileSize*pdfCompositeTileSize)
			lb.tileRGBA32F = make([]codecpdf.RGBA32F, count, allocCap)
		}
		return lb.tileRGBA32F[:count], true
	}
	if p.compositePool != nil {
		pool := p.compositePool
		pool.tileMu.Lock()
		for i := len(pool.tileRGBA32Fs) - 1; i >= 0; i-- {
			if cap(pool.tileRGBA32Fs[i]) >= count {
				buf := pool.tileRGBA32Fs[i]
				pool.tileRGBA32Fs[i] = pool.tileRGBA32Fs[len(pool.tileRGBA32Fs)-1]
				pool.tileRGBA32Fs[len(pool.tileRGBA32Fs)-1] = nil
				pool.tileRGBA32Fs = pool.tileRGBA32Fs[:len(pool.tileRGBA32Fs)-1]
				pool.tileMu.Unlock()
				return buf[:count], true
			}
		}
		pool.tileMu.Unlock()
		allocCap := max(count, pdfCompositeTileSize*pdfCompositeTileSize)
		return make([]codecpdf.RGBA32F, count, allocCap), true
	}
	if v := pdfCompositeTileRGBA32FPool.Get(); v != nil {
		buf := *v.(*[]codecpdf.RGBA32F)
		if cap(buf) >= count {
			return buf[:count], false
		}
	}
	allocCap := count
	if allocCap > 0 && allocCap < pdfCompositeTileSize*pdfCompositeTileSize {
		allocCap = pdfCompositeTileSize * pdfCompositeTileSize
	}
	return make([]codecpdf.RGBA32F, count, allocCap), false
}

// releaseTileRGBA32F 归还已清零的16字节预乘瓦片主缓冲
// 入参: buf 已清零缓冲, fromMain 是否来自文档主池
func (p *pdfImporter) releaseTileRGBA32F(buf []codecpdf.RGBA32F, fromMain bool) {
	if cap(buf) == 0 {
		return
	}
	if lb := p.serialLocalBuf(); lb != nil && lb.rgba32fBusy && cap(lb.tileRGBA32F) > 0 && &buf[:1][0] == &lb.tileRGBA32F[:1][0] {
		lb.rgba32fBusy = false
		return
	}
	if cap(buf) > pdfCompositeTileSize*pdfCompositeTileSize {
		return
	}
	if fromMain && p.compositePool != nil {
		pool := p.compositePool
		pool.tileMu.Lock()
		if len(pool.tileRGBA32Fs) < 24 {
			pool.tileRGBA32Fs = append(pool.tileRGBA32Fs, buf[:0])
			pool.tileMu.Unlock()
			return
		}
		pool.tileMu.Unlock()
	}
	b := buf[:0]
	pdfCompositeTileRGBA32FPool.Put(&b)
}

// acquireTile32P 优先无锁借用私有24字节预乘瓦片缓冲，重入时回退文档级分锁池
// 入参: count 所需像素数
// 返回: []codecpdf.CompositePixel32P 已清零像素切片, bool 是否来自文档主池
func (p *pdfImporter) acquireTile32P(count int) ([]codecpdf.CompositePixel32P, bool) {
	if lb := p.serialLocalBuf(); lb != nil && !lb.tile32PBusy {
		lb.tile32PBusy = true
		if cap(lb.tile32P) < count {
			allocCap := max(count, pdfCompositeTileSize*pdfCompositeTileSize)
			lb.tile32P = make([]codecpdf.CompositePixel32P, count, allocCap)
		}
		return lb.tile32P[:count], true
	}
	if p.compositePool != nil {
		pool := p.compositePool
		pool.tileMu.Lock()
		for i := len(pool.tile32Ps) - 1; i >= 0; i-- {
			if cap(pool.tile32Ps[i]) >= count {
				buf := pool.tile32Ps[i]
				pool.tile32Ps[i] = pool.tile32Ps[len(pool.tile32Ps)-1]
				pool.tile32Ps[len(pool.tile32Ps)-1] = nil
				pool.tile32Ps = pool.tile32Ps[:len(pool.tile32Ps)-1]
				pool.tileMu.Unlock()
				return buf[:count], true
			}
		}
		pool.tileMu.Unlock()
		allocCap := max(count, pdfCompositeTileSize*pdfCompositeTileSize)
		return make([]codecpdf.CompositePixel32P, count, allocCap), true
	}
	if v := pdfCompositeTile32PPool.Get(); v != nil {
		buf := *v.(*[]codecpdf.CompositePixel32P)
		if cap(buf) >= count {
			return buf[:count], false
		}
	}
	allocCap := count
	if allocCap > 0 && allocCap < pdfCompositeTileSize*pdfCompositeTileSize {
		allocCap = pdfCompositeTileSize * pdfCompositeTileSize
	}
	return make([]codecpdf.CompositePixel32P, count, allocCap), false
}

// releaseTile32P 归还已清零的24字节预乘瓦片主缓冲
// 入参: buf 已清零缓冲, fromMain 是否来自文档主池
func (p *pdfImporter) releaseTile32P(buf []codecpdf.CompositePixel32P, fromMain bool) {
	if cap(buf) == 0 {
		return
	}
	if lb := p.serialLocalBuf(); lb != nil && lb.tile32PBusy && cap(lb.tile32P) > 0 && &buf[:1][0] == &lb.tile32P[:1][0] {
		lb.tile32PBusy = false
		return
	}
	if cap(buf) > pdfCompositeTileSize*pdfCompositeTileSize {
		return
	}
	if fromMain && p.compositePool != nil {
		pool := p.compositePool
		pool.tileMu.Lock()
		if len(pool.tile32Ps) < 24 {
			pool.tile32Ps = append(pool.tile32Ps, buf[:0])
			pool.tileMu.Unlock()
			return
		}
		pool.tileMu.Unlock()
	}
	b := buf[:0]
	pdfCompositeTile32PPool.Put(&b)
}

// acquireTile64 优先无锁借用私有双精度瓦片缓冲，重入时回退文档级分锁池
// 入参: count 所需像素数
// 返回: []pdfCompositePixel 瓦片缓冲, bool 是否来自文档主池
func (p *pdfImporter) acquireTile64(count int) ([]pdfCompositePixel, bool) {
	if lb := p.serialLocalBuf(); lb != nil && !lb.tile64Busy {
		lb.tile64Busy = true
		if cap(lb.tile64) < count {
			allocCap := max(count, pdfCompositeTileSize*pdfCompositeTileSize)
			lb.tile64 = make([]pdfCompositePixel, count, allocCap)
		}
		return lb.tile64[:count], true
	}
	if p.compositePool != nil {
		pool := p.compositePool
		pool.tileMu.Lock()
		for i := len(pool.tile64s) - 1; i >= 0; i-- {
			if cap(pool.tile64s[i]) >= count {
				buf := pool.tile64s[i]
				pool.tile64s[i] = pool.tile64s[len(pool.tile64s)-1]
				pool.tile64s[len(pool.tile64s)-1] = nil
				pool.tile64s = pool.tile64s[:len(pool.tile64s)-1]
				pool.tileMu.Unlock()
				return buf[:count], true
			}
		}
		pool.tileMu.Unlock()
		allocCap := max(count, pdfCompositeTileSize*pdfCompositeTileSize)
		return make([]pdfCompositePixel, count, allocCap), true
	}
	return acquireCompositeTile(count), false
}

// releaseTile64 归还双精度瓦片主缓冲至私有无锁槽、文档级分锁池或全局池
// 入参: buf 瓦片缓冲, fromMain 是否来自文档主池
func (p *pdfImporter) releaseTile64(buf []pdfCompositePixel, fromMain bool) {
	if cap(buf) == 0 {
		return
	}
	if lb := p.serialLocalBuf(); lb != nil && lb.tile64Busy && cap(lb.tile64) > 0 && &buf[:1][0] == &lb.tile64[:1][0] {
		lb.tile64Busy = false
		return
	}
	if cap(buf) > pdfCompositeTileSize*pdfCompositeTileSize {
		return
	}
	if fromMain && p.compositePool != nil {
		pool := p.compositePool
		pool.tileMu.Lock()
		if len(pool.tile64s) < 24 {
			pool.tile64s = append(pool.tile64s, buf[:0])
			pool.tileMu.Unlock()
			return
		}
		pool.tileMu.Unlock()
	}
	releaseCompositeTile(buf)
}

// putNRGBAPixToPool 将NRGBA切片按容量归还至分桶独立锁文档池或全局分档池
// 入参: pix 待归还底层像素切片
func (p *pdfImporter) putNRGBAPixToPool(pix []byte) {
	c := cap(pix)
	if c == 0 || c > pdfCompositeNRGBAMaxBytes {
		return
	}
	idx, _ := pdfNRGBABucketIndex(c)
	if idx < 0 {
		return
	}
	pix = pix[:0]
	if p.compositePool != nil {
		pool := p.compositePool
		if pool.nrgbaBytes.Load()+int64(c) <= pool.maxNRGBABytes() {
			pool.nrgbaMu[idx].Lock()
			if len(pool.nrgbaBuckets[idx]) < 8 {
				pool.nrgbaBuckets[idx] = append(pool.nrgbaBuckets[idx], pix)
				pool.nrgbaMu[idx].Unlock()
				pool.nrgbaBytes.Add(int64(c))
				return
			}
			pool.nrgbaMu[idx].Unlock()
		}
	}
	pdfCompositeNRGBABucketPools[idx].Put(&pix)
}

// takeNRGBAPixFromPool 从分桶独立锁文档池或全局分档池借用不小于need字节的NRGBA切片，支持向上1档借用消除大块碎片分配
// 入参: idx 起始分档索引, need 所需字节数
// 返回: []byte 借用切片，未命中返回nil
func (p *pdfImporter) takeNRGBAPixFromPool(idx, need int) []byte {
	maxProbe := idx
	if need > pdfCompositeLocalNRGBAMax {
		maxProbe = min(idx+2, pdfCompositeNRGBABuckets-1)
	}
	if p.compositePool != nil {
		pool := p.compositePool
		for b := idx; b <= maxProbe; b++ {
			pool.nrgbaMu[b].Lock()
			if list := pool.nrgbaBuckets[b]; len(list) > 0 {
				pix := list[len(list)-1]
				list[len(list)-1] = nil
				pool.nrgbaBuckets[b] = list[:len(list)-1]
				pool.nrgbaMu[b].Unlock()
				pool.nrgbaBytes.Add(-int64(cap(pix)))
				return pix[:need]
			}
			pool.nrgbaMu[b].Unlock()
		}
	}
	for b := idx; b <= maxProbe; b++ {
		if v := pdfCompositeNRGBABucketPools[b].Get(); v != nil {
			pix := *v.(*[]byte)
			if cap(pix) >= need {
				return pix[:need]
			}
		}
	}
	return nil
}

// acquireCompositeNRGBA 优先无锁复用工作Goroutine私有中小缓冲，大图或重入走分桶独立锁共享池实现跨页跨核复用
// 入参: w 图像宽度, h 图像高度, needClear 是否要求返回全零像素
// 返回: *image.NRGBA 输出图像, bool 是否来自池化缓冲, bool 像素是否包含旧数据
func (p *pdfImporter) acquireCompositeNRGBA(w, h int, needClear bool) (*image.NRGBA, bool, bool) {
	need := w * h * 4
	idx, bucketCap := pdfNRGBABucketIndex(need)
	if idx < 0 {
		return image.NewNRGBA(image.Rect(0, 0, w, h)), false, false
	}
	if lb := p.serialLocalBuf(); lb != nil && !lb.nrgbaBusy && need <= pdfCompositeLocalNRGBAMax {
		lb.nrgbaBusy = true
		if cap(lb.nrgbaPix) >= need {
			pix := lb.nrgbaPix[:need]
			if needClear {
				clear(pix)
				return &image.NRGBA{Pix: pix, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}, true, false
			}
			return &image.NRGBA{Pix: pix, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}, true, true
		}
		if cap(lb.nrgbaPix) > 0 {
			p.putNRGBAPixToPool(lb.nrgbaPix)
			lb.nrgbaPix = nil
		}
		if pix := p.takeNRGBAPixFromPool(idx, need); pix != nil {
			lb.nrgbaPix = pix
			if needClear {
				clear(pix)
				return &image.NRGBA{Pix: pix, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}, true, false
			}
			return &image.NRGBA{Pix: pix, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}, true, true
		}
		lb.nrgbaPix = make([]byte, need, bucketCap)
		return &image.NRGBA{Pix: lb.nrgbaPix, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}, true, false
	}
	if pix := p.takeNRGBAPixFromPool(idx, need); pix != nil {
		if needClear {
			clear(pix)
			return &image.NRGBA{Pix: pix, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}, true, false
		}
		return &image.NRGBA{Pix: pix, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}, true, true
	}
	pix := make([]byte, need, bucketCap)
	return &image.NRGBA{Pix: pix, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}, true, false
}

// releaseCompositeNRGBA 将NRGBA底层切片无锁归还至私有槽或分桶独立锁文档池
// 入参: img 输出图像, pooled 是否来自池化分配
func (p *pdfImporter) releaseCompositeNRGBA(img *image.NRGBA, pooled bool) {
	if !pooled || img == nil || cap(img.Pix) == 0 {
		return
	}
	if lb := p.serialLocalBuf(); lb != nil && lb.nrgbaBusy && cap(lb.nrgbaPix) > 0 && &img.Pix[:1][0] == &lb.nrgbaPix[:1][0] {
		lb.nrgbaBusy = false
		return
	}
	p.putNRGBAPixToPool(img.Pix)
}

// compositingCache 按需创建单页合成缓存，页面切换时由导入器释放
// 返回: *pdfCompositeCache 当前页面缓存
func (p *pdfImporter) compositingCache() *pdfCompositeCache {
	if p.compositeCache == nil {
		p.compositeCache = &pdfCompositeCache{runtime: p.runtime, images: map[*pdfgo.Image]*pdfgo.ImageComponents{}, masks: map[*pdfgo.SoftMask][]pdfCompositeNode{}, meshes: map[*pdfgo.MeshGradient]*codecpdf.MeshPrepared{}}
	}
	return p.compositeCache
}

// compositeTextBounds 按字体描述符计算保守边界，仅用于排除不相交的外部字体
// 入参: mark 具有字体边界的文字, stroke 是否描边
// 返回: Box 包含描边和抗锯齿边缘的页面范围
func (p *pdfImporter) compositeTextBounds(mark pdfgo.TextMark, stroke bool) Box {
	b := mark.Font.BoundingBox
	matrix := p.matrix.Mul(mark.Matrix)
	minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for _, origin := range mark.Positions {
		for _, point := range [4]pdfgo.Point{{X: b.XMin, Y: b.YMin}, {X: b.XMax, Y: b.YMin}, {X: b.XMax, Y: b.YMax}, {X: b.XMin, Y: b.YMax}} {
			point = matrix.Apply(pdfgo.Point{X: origin.X + point.X*mark.Size*mark.HorizontalScale/1000, Y: origin.Y + point.Y*mark.Size/1000})
			minX, minY = math.Min(minX, point.X), math.Min(minY, point.Y)
			maxX, maxY = math.Max(maxX, point.X), math.Max(maxY, point.Y)
		}
	}
	box := Box{}
	if len(mark.Positions) != 0 {
		box = Box{X: minX, Y: minY, W: maxX - minX, H: maxY - minY}
	}
	marginX, marginY := 25.4/p.rasterDPI, 25.4/p.rasterDPI
	if stroke {
		m := mark.StrokeMatrix
		if m == (pdfgo.Matrix{}) {
			m = pdfgo.Identity()
		}
		m = p.matrix.Mul(m)
		distance := mark.Style.LineWidth / 2 * math.Max(1, mark.Style.MiterLimit)
		marginX += distance * (math.Abs(m[0]) + math.Abs(m[2]))
		marginY += distance * (math.Abs(m[1]) + math.Abs(m[3]))
	}
	return Box{X: box.X - marginX, Y: box.Y - marginY, W: box.W + 2*marginX, H: box.H + 2*marginY}
}

// collectCompositeNodes 收集原始绘制顺序并展开Type3字形，保留透明组层级
// 入参: walk 内容访问函数, widget 是否为表单外观
// 返回: []pdfCompositeNode 原始图元, error 解析错误
func (p *pdfImporter) collectCompositeNodes(walk func(pdfgo.Visitor) error, widget bool) ([]pdfCompositeNode, error) {
	return p.collectNodes(walk, widget, false)
}

// collectNodes 按模式收集原始图元，背景按需收集模式跳过告警、结构观察及文本替换
// 入参: walk 内容访问函数, widget 是否为表单外观, backdrop 是否仅用于背景合成
// 返回: []pdfCompositeNode 原始图元, error 解析错误
func (p *pdfImporter) collectNodes(walk func(pdfgo.Visitor) error, widget, backdrop bool) ([]pdfCompositeNode, error) {
	nodes, _, err := p.collectNodesWithFlags(walk, widget, backdrop)
	return nodes, err
}

// collectNodesWithFlags 在遍历页面流的同时收集合成特性位标记，供普通页面单遍直通跳过离屏探测
// 入参: walk 内容访问函数, widget 是否为表单外观, backdrop 是否仅用于背景合成
// 返回: []pdfCompositeNode 原始图元, uint32 合成特性位标记, error 解析错误
func (p *pdfImporter) collectNodesWithFlags(walk func(pdfgo.Visitor) error, widget, backdrop bool) ([]pdfCompositeNode, uint32, error) {
	var active map[*pdfgo.Font]map[string]bool
	var seenFonts map[*pdfgo.Font]bool
	var externalNames map[string]bool
	var embeddedFonts map[*pdfgo.Font]bool
	var textMarks []pdfgo.TextMark
	var pathMarks []pdfgo.PathMark
	var imageMarks []pdfgo.ImageMark
	var groupMarks []pdfgo.GroupMark
	var pathOps []pdfgo.PathOp
	var pathPts []pdfgo.Point
	var pageFlags uint32
	replacements := pdfTextReplacements{importer: p, widget: widget}
	warning := p.warning
	if backdrop {
		warning = func(pdfgo.Diagnostic) {}
	}
	var arena *pdfNodeArena
	if p.nodeArena != nil && (p.inParallelTiles == nil || p.inParallelTiles.Load() == 0) {
		arena = p.nodeArena
	}
	recordStyleFlags := func(s *pdfgo.Style, fill, stroke, isImage, isImageMask bool) {
		if s.FillOverprint || s.StrokeOverprint {
			pageFlags |= pdfCompositeFlagOverprint
		}
		if s.Transfer != nil || s.Halftone != nil {
			pageFlags |= pdfCompositeFlagTransfer
		}
		if !codecpdf.NormalBlend(s.BlendMode) {
			pageFlags |= pdfCompositeFlagBlend
		}
		if s.SoftMask != nil {
			pageFlags |= pdfCompositeFlagSoftMask
		}
		if s.ColorConversion != (pdfgo.ColorConversion{}) {
			pageFlags |= pdfCompositeFlagColorConv
		}
		if s.AlphaIsShape || fill && stroke && (s.Fill.Alpha != 1 || s.Stroke.Alpha != 1) {
			pageFlags |= pdfCompositeFlagDualAlpha
		}
		if !isImage || isImageMask {
			if fill && (s.Fill.Tiling != nil || s.Fill.Shading != nil || s.Fill.Axial != nil || s.Fill.Radial != nil || s.Fill.Mesh != nil || s.Fill.Function != nil) {
				pageFlags |= pdfCompositeFlagComplexPaint
			}
			if stroke && (s.Stroke.Tiling != nil || s.Stroke.Shading != nil || s.Stroke.Axial != nil || s.Stroke.Radial != nil || s.Stroke.Mesh != nil || s.Stroke.Function != nil) {
				pageFlags |= pdfCompositeFlagComplexPaint
			}
		}
	}
	storeText := func(mark pdfgo.TextMark) *pdfgo.TextMark {
		if backdrop {
			mark.Replacement = nil
		}
		if arena != nil {
			return arena.allocText(mark)
		}
		if len(textMarks) == cap(textMarks) {
			textMarks = make([]pdfgo.TextMark, 0, min(1024, max(8, cap(textMarks)*2)))
		}
		textMarks = append(textMarks, mark)
		return &textMarks[len(textMarks)-1]
	}
	storePath := func(mark pdfgo.PathMark) *pdfgo.PathMark {
		if arena != nil {
			return arena.allocPath(mark)
		}
		if n := len(mark.Path.Ops); n > 0 {
			if n <= 256 {
				if cap(pathOps)-len(pathOps) < n {
					nextCap := min(4096, max(64, cap(pathOps)*2))
					pathOps = make([]pdfgo.PathOp, 0, max(nextCap, n))
				}
				start := len(pathOps)
				pathOps = append(pathOps, mark.Path.Ops...)
				mark.Path.Ops = pathOps[start : start+n : start+n]
			} else {
				mark.Path.Ops = slices.Clone(mark.Path.Ops)
			}
		}
		if n := len(mark.Path.Points); n > 0 {
			if n <= 512 {
				if cap(pathPts)-len(pathPts) < n {
					nextCap := min(4096, max(64, cap(pathPts)*2))
					pathPts = make([]pdfgo.Point, 0, max(nextCap, n))
				}
				start := len(pathPts)
				pathPts = append(pathPts, mark.Path.Points...)
				mark.Path.Points = pathPts[start : start+n : start+n]
			} else {
				mark.Path.Points = slices.Clone(mark.Path.Points)
			}
		}
		if len(pathMarks) == cap(pathMarks) {
			pathMarks = make([]pdfgo.PathMark, 0, min(1024, max(8, cap(pathMarks)*2)))
		}
		pathMarks = append(pathMarks, mark)
		return &pathMarks[len(pathMarks)-1]
	}
	storeImage := func(mark pdfgo.ImageMark) *pdfgo.ImageMark {
		if arena != nil {
			return arena.allocImage(mark)
		}
		if len(imageMarks) == cap(imageMarks) {
			imageMarks = make([]pdfgo.ImageMark, 0, min(1024, max(8, cap(imageMarks)*2)))
		}
		imageMarks = append(imageMarks, mark)
		return &imageMarks[len(imageMarks)-1]
	}
	storeGroup := func(mark pdfgo.GroupMark) *pdfgo.GroupMark {
		if arena != nil {
			return arena.allocGroup(mark)
		}
		if len(groupMarks) == cap(groupMarks) {
			groupMarks = make([]pdfgo.GroupMark, 0, min(256, max(8, cap(groupMarks)*2)))
		}
		groupMarks = append(groupMarks, mark)
		return &groupMarks[len(groupMarks)-1]
	}
	var collect func(func(pdfgo.Visitor) error, *pdfgo.ReplacementText) ([]pdfCompositeNode, error)
	topLevel := true
	collect = func(walk func(pdfgo.Visitor) error, replacement *pdfgo.ReplacementText) ([]pdfCompositeNode, error) {
		var nodes []pdfCompositeNode
		useArenaNodes := topLevel && arena != nil && !arena.nodesInUse
		if useArenaNodes {
			topLevel = false
			arena.nodesInUse = true
			nodes = arena.nodes[:0]
		}
		v := p.newBaseVisitor()
		v.BorrowPaths = true
		if backdrop {
			v.Warning = warning
			v.PostScript = nil
		}
		if !backdrop {
			v.MarkedContent = func(mark pdfgo.MarkedContentMark) error {
				if mark.Replacement != nil {
					if mark.Operator == "EMC" {
						replacement = mark.Replacement.Parent
					} else {
						replacement = mark.Replacement
						if !mark.Hidden {
							span := replacements.span(replacement)
							if replacement.Parent == nil {
								span.offset = mark.Offset
							}
						}
					}
				}
				return replacements.markedContent(mark)
			}
		}
		v.Path = func(mark pdfgo.PathMark) error {
			if !backdrop {
				replacements.block(replacement)
				if err := p.halftone(mark.Style); err != nil {
					return err
				}
			}
			recordStyleFlags(&mark.Style, mark.Fill, mark.Stroke, false, false)
			nodes = append(nodes, pdfCompositeNode{path: storePath(mark)})
			return nil
		}
		v.Text = func(mark pdfgo.TextMark) error {
			if !backdrop {
				replacements.span(mark.Replacement)
				if mark.Font.Subtype != "Type3" && !seenFonts[mark.Font] {
					if seenFonts == nil {
						seenFonts = make(map[*pdfgo.Font]bool)
					}
					seenFonts[mark.Font] = true
					if len(mark.Font.Program) == 0 {
						if externalNames == nil {
							externalNames = make(map[string]bool)
						}
						name := codecpdf.EmbeddedFontName(mark.Font.Name)
						if !externalNames[basefont.NormalizeName(name)] {
							for _, candidate := range basefont.ExactCandidateNames(name) {
								externalNames[basefont.NormalizeName(candidate)] = true
							}
						}
					} else {
						if embeddedFonts == nil {
							embeddedFonts = make(map[*pdfgo.Font]bool)
						}
						embeddedFonts[mark.Font] = true
					}
				}
			}
			text := &nodes
			if mark.Object != nil && mark.Object.Knockout {
				pageFlags |= pdfCompositeFlagGroup
				if len(nodes) == 0 || nodes[len(nodes)-1].textObject != mark.Object {
					nodes = append(nodes, pdfCompositeNode{group: &pdfTextKnockoutGroup, textObject: mark.Object})
				}
				text = &nodes[len(nodes)-1].children
			}
			if mark.Font.Subtype != "Type3" {
				if !backdrop {
					if err := p.halftone(mark.Style); err != nil {
						return err
					}
				}
				paintMode := mark.Mode % 4
				needsFill := paintMode == 0 || paintMode == 2
				needsStroke := paintMode == 1 || paintMode == 2
				recordStyleFlags(&mark.Style, needsFill, needsStroke, false, false)
				if len(mark.Glyphs) > 1 && (mark.Style.AlphaIsShape || mark.Style.SoftMask != nil || !codecpdf.NormalBlend(mark.Style.BlendMode) || needsFill && mark.Style.Fill.Alpha != 1 || needsStroke && mark.Style.Stroke.Alpha != 1) {
					for i := range mark.Glyphs {
						glyph := mark
						glyph.Glyphs, glyph.Positions, glyph.Clip = mark.Glyphs[i:i+1], mark.Positions[i:i+1], nil
						*text = append(*text, pdfCompositeNode{text: storeText(glyph)})
					}
				} else {
					*text = append(*text, pdfCompositeNode{text: storeText(mark)})
				}
			} else {
				pageFlags |= pdfCompositeFlagGroup
				if active == nil {
					active = make(map[*pdfgo.Font]map[string]bool)
				}
				glyphs := active[mark.Font]
				if glyphs == nil {
					glyphs = make(map[string]bool)
					active[mark.Font] = glyphs
				}
				for index, glyph := range mark.Glyphs {
					if glyphs[glyph.Name] {
						return fmt.Errorf("recursive PDF Type3 glyph %q", glyph.Name)
					}
					glyphs[glyph.Name] = true
					source := mark
					if !backdrop {
						replacements.block(mark.Replacement)
					}
					children, err := collect(func(visitor pdfgo.Visitor) error { return p.reader.WalkType3Glyph(p.ctx, source, index, visitor) }, replacement)
					delete(glyphs, glyph.Name)
					if err != nil {
						return err
					}
					part := mark
					part.Glyphs, part.Positions = mark.Glyphs[index:index+1], mark.Positions[index:index+1]
					*text = append(*text, pdfCompositeNode{group: &pdfgo.GroupMark{Alpha: 1}, children: children, glyph: &part})
				}
			}
			return nil
		}
		v.Image = func(mark pdfgo.ImageMark) error {
			if !backdrop {
				replacements.block(replacement)
				if err := p.halftone(mark.Style); err != nil {
					return err
				}
			}
			recordStyleFlags(&mark.Style, true, false, true, mark.Image != nil && mark.Image.ImageMask)
			nodes = append(nodes, pdfCompositeNode{image: storeImage(mark)})
			return nil
		}
		v.Group = func(mark pdfgo.GroupMark, walk func(pdfgo.Visitor) error) error {
			if !mark.Page || mark.Knockout || mark.Alpha != 1 || mark.SoftMask != nil || mark.AlphaIsShape || !codecpdf.NormalBlend(mark.BlendMode) {
				pageFlags |= pdfCompositeFlagGroup
			}
			if !codecpdf.NormalBlend(mark.BlendMode) {
				pageFlags |= pdfCompositeFlagBlend
			}
			if mark.SoftMask != nil {
				pageFlags |= pdfCompositeFlagSoftMask
			}
			children, err := collect(walk, replacement)
			if err != nil {
				return err
			}
			nodes = append(nodes, pdfCompositeNode{group: storeGroup(mark), children: children})
			return nil
		}
		v.Form = func(mark pdfgo.FormMark, walk func(pdfgo.Visitor) error) error {
			pageFlags |= pdfCompositeFlagForm
			children, err := collect(walk, replacement)
			if err != nil {
				return err
			}
			if len(children) != 0 {
				formMark := mark
				children[0].forms = append([]pdfFormSpan{{mark: &formMark, count: len(children)}}, children[0].forms...)
				nodes = append(nodes, children...)
			}
			return nil
		}
		err := walk(v)
		if useArenaNodes && cap(nodes) <= 16384 {
			arena.nodes = nodes
		}
		return nodes, err
	}
	nodes, err := collect(walk, nil)
	if err != nil {
		return nil, 0, err
	}
	if backdrop {
		return nodes, pageFlags, nil
	}
	nodes, err = replacements.apply(nodes)
	if err != nil {
		return nil, 0, err
	}
	for font := range embeddedFonts {
		if !externalNames[basefont.NormalizeName(codecpdf.EmbeddedFontName(font.Name))] {
			continue
		}
		if err := p.ctx.Err(); err != nil {
			return nil, 0, err
		}
		if _, err := p.importedFont(font); err != nil {
			return nil, 0, err
		}
	}
	return nodes, pageFlags, nil
}

// ensureCompositeBackdrop 在并行或重复页注解需要与正文背景混合时按需收集当前页正文图元
// 返回: error 遍历或取消错误
func (p *pdfImporter) ensureCompositeBackdrop() error {
	if p.compositeBackdropPage == nil || p.compositeBackdropLoaded {
		return nil
	}
	collector := *p
	collector.warning = func(pdfgo.Diagnostic) {}
	collector.structureBindings = nil
	collector.objects = nil
	collector.report = ImportReport{}
	collector.resetWarnings()
	defer func() {
		if collector.references != nil && collector.references != p.references {
			if p.references == nil {
				p.references = collector.references
			} else {
				collector.references.Close()
			}
		}
		p.usedReferences = p.usedReferences || collector.usedReferences
	}()
	nodes, err := collector.collectNodes(func(visitor pdfgo.Visitor) error {
		return collector.reader.WalkPage(collector.ctx, p.compositeBackdropPage, visitor)
	}, false, true)
	if err != nil {
		return err
	}
	if len(nodes) == 1 && nodes[0].group != nil && nodes[0].group.Page && !nodes[0].group.Knockout {
		nodes = nodes[0].children
	}
	p.compositeBackdropLoaded = true
	p.compositeBackdropNodes = nodes
	if len(nodes) != 0 {
		combined := make([]pdfCompositeNode, 0, len(nodes)+len(p.compositeNodes))
		combined = append(combined, nodes...)
		combined = append(combined, p.compositeNodes...)
		p.compositeNodes = combined
	}
	return nil
}

// compositePage 保留独立不透明对象，基于收集阶段位标记让普通页面单遍直通并仅对需要背景参与的效果局部合成
// 入参: space 页面混合空间, walk 页面内容
// 返回: error 转换错误
func (p *pdfImporter) compositePage(space *pdfgo.ColorSpace, walk func(pdfgo.Visitor) error) error {
	nodes, flags, err := p.collectNodesWithFlags(walk, false, false)
	if err != nil {
		return err
	}
	if len(nodes) == 1 && nodes[0].group != nil && nodes[0].group.Page {
		space = nodes[0].group.ColorSpace
		if !nodes[0].group.Knockout {
			nodes = nodes[0].children
		}
	}
	implicitOverprint := false
	hasOverprintCandidate := flags&(pdfCompositeFlagOverprint|pdfCompositeFlagComplexPaint) != 0
	if space == nil {
		space = &pdfgo.ColorSpace{Model: "DeviceRGB"}
		if hasOverprintCandidate {
			found, err := p.processOverprint(nodes)
			if err != nil {
				return err
			}
			if found {
				space = &pdfgo.ColorSpace{Model: "DeviceCMYK"}
				implicitOverprint = true
			}
		}
	}
	clear(p.compositeNodes)
	p.compositeNodes = p.compositeNodes[:0]
	p.transferBackdrop = false
	p.compositeSpace = space
	prevImplicitOverprint := p.implicitOverprint
	p.implicitOverprint = implicitOverprint
	defer func() {
		p.implicitOverprint = prevImplicitOverprint
	}()
	var device pdfgo.Name
	if implicitOverprint && space.Model == "DeviceCMYK" && !space.Calibrated() {
		device = "DeviceCMYK"
	} else if !hasOverprintCandidate {
		device = "DeviceRGB"
	} else {
		device, err = p.transferDevice(space, nodes)
		if err != nil {
			return err
		}
	}
	p.transferModel = device
	hasTransfer := false
	if flags&pdfCompositeFlagTransfer != 0 {
		hasTransfer, err = p.compositeHasTransfer(nodes, device)
		if err != nil {
			return err
		}
	}
	if hasTransfer {
		if p.warning == nil {
			return &pdfgo.UnsupportedError{Feature: "device transfer function rasterization"}
		}
		if err := p.compositeRegion(nil, pdfCompositeNode{group: &pdfgo.GroupMark{Alpha: 1, ColorSpace: space}, children: nodes}, space, true); err != nil {
			return err
		}
		p.compositeNodes = append(p.compositeNodes[:0], nodes...)
		p.transferBackdrop = true
		return nil
	}
	const directNoFormFlags = pdfCompositeFlagOverprint | pdfCompositeFlagTransfer | pdfCompositeFlagBlend | pdfCompositeFlagSoftMask | pdfCompositeFlagComplexPaint | pdfCompositeFlagGroup | pdfCompositeFlagDualAlpha
	allDirect := space.SRGBEquivalent() && flags&directNoFormFlags == 0
	if allDirect && flags&pdfCompositeFlagForm == 0 {
		return p.emitPlainPageNodes(nodes)
	}
	return p.compositeObjectsWithFlags(nodes, false, flags&(pdfCompositeFlagForm|pdfCompositeFlagGroup) != 0, allDirect)
}

// emitPlainPageNodes 对经收集位标记确认无混合模式、软蒙版、套印、透明组与表单的普通页执行单遍直通输出
// 入参: nodes 同层普通图元切片
// 返回: error 转换错误
func (p *pdfImporter) emitPlainPageNodes(nodes []pdfCompositeNode) error {
	if len(nodes) == 0 {
		return p.ctx.Err()
	}
	if p.objects == nil {
		p.objects = &pdfObjectBuffer{}
	}
	p.objects.reserve(len(nodes))
	if need := len(p.compositeNodes) + len(nodes); cap(p.compositeNodes) < need {
		grown := make([]pdfCompositeNode, len(p.compositeNodes), need)
		copy(grown, p.compositeNodes)
		p.compositeNodes = grown
	}
	directVisitor := p.visitor()
	hasDocStructure := p.structureBindings != nil && p.hasDocumentStructure()
	for i := 0; i < len(nodes); i++ {
		node := &nodes[i]
		if first, ok := directTextMark(*node); ok {
			if merged, end, ok := mergeDirectTextNodesWithMatrixArena(nodes, i, first, p.matrix, hasDocStructure, nil, p.nodeArena); ok {
				if err := directVisitor.Text(merged); err != nil {
					return fmt.Errorf("convert graphic %d: %w", i+1, err)
				}
				stored := merged
				p.compositeNodes = append(p.compositeNodes, pdfCompositeNode{text: &stored})
				i = end - 1
				continue
			}
		}
		if err := node.emit(directVisitor); err != nil {
			return fmt.Errorf("convert graphic %d: %w", i+1, err)
		}
		p.compositeNodes = append(p.compositeNodes, *node)
	}
	return p.ctx.Err()
}

// emitDirectNode 输出单个已确认直通的节点，避免为单节点分配临时切片
// 入参: node 直通节点, visitor 目标访问器
// 返回: error 转换错误
func (p *pdfImporter) emitDirectNode(node *pdfCompositeNode, visitor pdfgo.Visitor) error {
	if node.textObject != nil || node.glyph != nil {
		return p.emitDirectNodes(node.children, visitor)
	}
	if node.group != nil {
		g := node.group
		if !g.Knockout && g.Alpha == 1 && g.SoftMask == nil && codecpdf.NormalBlend(g.BlendMode) && (g.ColorSpace == nil || g.ColorSpace.SRGBEquivalent()) {
			return p.emitDirectNodes(node.children, visitor)
		}
		children := node.children
		return visitor.Group(*g, func(v pdfgo.Visitor) error {
			return p.emitDirectNodes(children, v)
		})
	}
	return node.emit(visitor)
}

// emitDirectNodes 输出已确认直通的节点列表，并合并同层相邻同行同样式文本图元
// 入参: nodes 同层直通节点, visitor 目标访问器
// 返回: error 转换错误
func (p *pdfImporter) emitDirectNodes(nodes []pdfCompositeNode, visitor pdfgo.Visitor) error {
	hasDocStructure := p.structureBindings != nil && p.hasDocumentStructure()
	for i := 0; i < len(nodes); i++ {
		node := &nodes[i]
		if first, ok := directTextMark(*node); ok {
			if merged, end, ok := mergeDirectTextNodesWithMatrixArena(nodes, i, first, p.matrix, hasDocStructure, nil, p.nodeArena); ok {
				if err := visitor.Text(merged); err != nil {
					return err
				}
				i = end - 1
				continue
			}
		}
		if err := p.emitDirectNode(node, visitor); err != nil {
			return err
		}
	}
	return nil
}

// independentFromBackdrop 按ISO 32000-1第11章透明合成公式判断节点能否在透明底独立合成而无需前序背景
// 入参: node 当前图元或透明组, space 页面混合空间
// 返回: bool 是否与前序背景数学无关
func (p *pdfImporter) independentFromBackdrop(node pdfCompositeNode, space *pdfgo.ColorSpace) bool {
	if !space.SRGBEquivalent() {
		return false
	}
	if g := node.group; g != nil {
		if !codecpdf.NormalBlend(g.BlendMode) || g.AlphaIsShape {
			return false
		}
		if g.Isolated {
			return !pdfNodeHasHalftone(&node)
		}
		if g.Alpha != 1 || g.Knockout || g.SoftMask != nil || g.ColorSpace != nil && !g.ColorSpace.SRGBEquivalent() {
			return false
		}
		for i := range node.children {
			if !p.independentFromBackdrop(node.children[i], space) {
				return false
			}
		}
		return true
	}
	s, fill, stroke := node.stylePtr()
	if s.AlphaIsShape || s.FillOverprint || s.StrokeOverprint || s.Transfer != nil || s.Halftone != nil || !codecpdf.NormalBlend(s.BlendMode) {
		return false
	}
	if fill && s.Fill.Tiling != nil || stroke && s.Stroke.Tiling != nil {
		return false
	}
	return true
}

// pdfTextMarkDisjointGlyphs 校验多字形文本图元的全部字形实际轮廓在页面坐标中是否两两严格不相交
// 入参: mark 文本图元
// 返回: bool 是否可安全直通组透明度, error 几何后端错误
func (p *pdfImporter) pdfTextMarkDisjointGlyphs(mark *pdfgo.TextMark) (bool, error) {
	if mark == nil || len(mark.Glyphs) <= 1 || mark.Mode%4 == 3 {
		return true, nil
	}
	if mark.Mode%4 != 0 || mark.Font == nil || mark.Font.Subtype == "Type3" {
		return false, nil
	}
	geometry, err := p.renderer.Geometry()
	if err != nil {
		return false, err
	}
	switch geometry.(type) {
	case DefaultBackend, *DefaultBackend:
	default:
		return false, nil
	}
	outlines, transforms, handled, err := p.resolveDirectTextOutlines(*mark, false)
	if err != nil || !handled {
		return false, err
	}
	boxes := make([]Box, 0, len(outlines))
	for i, gPath := range outlines {
		pageMat := p.matrix.Mul(transforms[i])
		pagePath, tErr := geometry.Transform(gPath, MatrixFromValues([6]float64(pageMat)))
		if tErr != nil {
			return false, tErr
		}
		bounds, bErr := geometry.Bounds(pagePath)
		if bErr != nil {
			return false, bErr
		}
		if bounds.W <= 0 || bounds.H <= 0 {
			continue
		}
		boxes = append(boxes, bounds)
	}
	return pdfBoxesDisjoint(boxes, 2*(25.4/p.rasterDPI)), nil
}

// canPushAlphaIntoNode 检查隔离半透明组的子节点能否按ISO 32000-1第11.4.3节等价规则吸收组不透明度并直通原生OFD输出
// 入参: node 合成子节点指针, space 页面混合空间
// 返回: bool 是否可安全吸收不透明度并直通输出, error 几何或字体解析错误
func (p *pdfImporter) canPushAlphaIntoNode(node *pdfCompositeNode, space *pdfgo.ColorSpace) (bool, error) {
	if node == nil || !space.SRGBEquivalent() {
		return false, nil
	}
	if g := node.group; g != nil {
		if g.Knockout || g.AlphaIsShape || g.SoftMask != nil || !codecpdf.NormalBlend(g.BlendMode) {
			return false, nil
		}
		if g.ColorSpace != nil && !g.ColorSpace.SRGBEquivalent() {
			return false, nil
		}
		if !g.Isolated && g.Alpha != 1 {
			return false, nil
		}
		if len(node.children) == 0 {
			return true, nil
		}
		for i := range node.children {
			ok, err := p.canPushAlphaIntoNode(&node.children[i], space)
			if err != nil || !ok {
				return false, err
			}
		}
		if len(node.children) > 1 {
			boundsCalc := pdfCompositor{importer: p, cache: p.compositingCache()}
			boxes := make([]Box, len(node.children))
			for i := range node.children {
				var err error
				if node.children[i].group != nil {
					boxes[i], err = boundsCalc.groupBounds(node.children[i])
				} else {
					boxes[i], err = boundsCalc.markBounds(node.children[i])
				}
				if err != nil {
					return false, err
				}
			}
			if !pdfBoxesDisjoint(boxes, 2*(25.4/p.rasterDPI)) {
				return false, nil
			}
		}
		return true, nil
	}
	s, fill, stroke := node.stylePtr()
	if s.AlphaIsShape || s.SoftMask != nil || s.Transfer != nil || s.Halftone != nil || s.FillOverprint || s.StrokeOverprint || !codecpdf.NormalBlend(s.BlendMode) {
		return false, nil
	}
	if node.image != nil {
		if node.image.Image.ImageMask && (s.Fill.Axial != nil || s.Fill.Radial != nil || s.Fill.Function != nil || s.Fill.Mesh != nil || s.Fill.Shading != nil || s.Fill.Tiling != nil) {
			return false, nil
		}
		return true, nil
	}
	if fill && (s.Fill.Tiling != nil || s.Fill.Shading != nil) || stroke && (s.Stroke.Tiling != nil || s.Stroke.Shading != nil) {
		return false, nil
	}
	if fill && p.gradientError(s.Fill) != nil || stroke && p.gradientError(s.Stroke) != nil {
		return false, p.ctx.Err()
	}
	if fill && stroke {
		if node.path == nil || s.Fill.Alpha != s.Stroke.Alpha || !pdfSolidPaint(s.Fill) || !pdfSolidPaint(s.Stroke) {
			return false, nil
		}
	}
	if node.text != nil {
		if node.text.Clip != nil || node.text.Font == nil || node.text.Font.Subtype == "Type3" {
			return false, nil
		}
		if len(node.text.Glyphs) > 1 {
			return p.pdfTextMarkDisjointGlyphs(node.text)
		}
	}
	return true, nil
}

// tryStripNodeSoftMask 尝试将节点上的二值软蒙版无损转为矢量裁剪路径，免去光栅蒙版合成
// 入参: node 待处理节点
// 返回: pdfCompositeNode 剥离软蒙版后的节点, bool 是否成功转换为矢量裁剪
func (p *pdfImporter) tryStripNodeSoftMask(node pdfCompositeNode) (pdfCompositeNode, bool) {
	if node.group != nil {
		g := node.group
		if g.SoftMask == nil || g.Knockout || g.AlphaIsShape || node.textObject != nil || node.glyph != nil {
			return node, false
		}
		clip, err := p.maskClip(g.SoftMask)
		if err != nil {
			return node, false
		}
		stripped := attachClipToNode(node, clip)
		ng := *stripped.group
		ng.SoftMask = nil
		stripped.group = &ng
		return stripped, true
	}
	s, _, _ := node.stylePtr()
	if s.SoftMask == nil || s.AlphaIsShape {
		return node, false
	}
	clip, err := p.maskClip(s.SoftMask)
	if err != nil {
		return node, false
	}
	stripped := attachClipToNode(node, clip)
	switch {
	case stripped.path != nil:
		stripped.path.Style.SoftMask = nil
	case stripped.text != nil:
		stripped.text.Style.SoftMask = nil
	case stripped.image != nil:
		stripped.image.Style.SoftMask = nil
	}
	return stripped, true
}

// tryDirectDisjointAlphaGroup 对无软蒙版、无挖空、Normal混合的隔离半透明组执行不相交检测并直通原生OFD对象
// 入参: node 隔离半透明组节点, space 页面混合空间, hasTransfer 是否可能存在有效传递函数
// 返回: bool 是否已完成矢量直通输出, error 转换或几何错误
func (p *pdfImporter) tryDirectDisjointAlphaGroup(node *pdfCompositeNode, space *pdfgo.ColorSpace, hasTransfer bool) (bool, error) {
	children := node.children
	if len(children) == 0 {
		return true, nil
	}
	if pdfNodeHasHalftone(node) {
		return false, nil
	}
	for i := range children {
		ok, err := p.canPushAlphaIntoNode(&children[i], space)
		if err != nil || !ok {
			return false, err
		}
	}
	if len(children) > 1 {
		boundsCalc := pdfCompositor{importer: p, cache: p.compositingCache()}
		boxes := make([]Box, len(children))
		for i := range children {
			var err error
			if children[i].group != nil {
				boxes[i], err = boundsCalc.groupBounds(children[i])
			} else {
				boxes[i], err = boundsCalc.markBounds(children[i])
			}
			if err != nil {
				return false, err
			}
		}
		if !pdfBoxesDisjoint(boxes, 2*(25.4/p.rasterDPI)) {
			return false, nil
		}
	}
	alpha := node.group.Alpha
	scaled := make([]pdfCompositeNode, len(children))
	for i := range children {
		scaled[i] = scaleCompositeNodeAlpha(children[i], alpha)
	}
	return true, p.compositeObjectsWithTransfer(scaled, hasTransfer)
}

// compositeObjects 按绘制顺序转换图元并保留后续混合所需的背景
// 入参: nodes 待转换图元
// 返回: error 转换或合成错误
func (p *pdfImporter) compositeObjects(nodes []pdfCompositeNode) error {
	device := p.transferModel
	if device == "" {
		device = "DeviceRGB"
	}
	hasTransfer, err := p.compositeHasTransfer(nodes, device)
	if err != nil {
		return err
	}
	return p.compositeObjectsWithTransfer(nodes, hasTransfer)
}

// compositeObjectsWithTransfer 透传页级传递函数存在标记，无传递函数时O(1)跳过逐节点探测
// 入参: nodes 待转换图元, hasTransfer 当前节点集合是否可能包含有效设备传递函数
// 返回: error 转换或合成错误
func (p *pdfImporter) compositeObjectsWithTransfer(nodes []pdfCompositeNode, hasTransfer bool) error {
	return p.compositeObjectsWithFlags(nodes, hasTransfer, true, false)
}

// compositeObjectsWithFlags 按表单、直通与传递函数标记执行图元转换，普通页跳过逐节点直通探测
// 入参: nodes 待转换图元, hasTransfer 是否可能包含有效设备传递函数, scanForms 是否需要扫描局部表单频次, allDirect 是否已确认全部节点可直通输出
// 返回: error 转换或合成错误
func (p *pdfImporter) compositeObjectsWithFlags(nodes []pdfCompositeNode, hasTransfer, scanForms, allDirect bool) error {
	space := p.compositeSpace
	if space == nil {
		space = &pdfgo.ColorSpace{Model: "DeviceRGB"}
	}
	previousLocalForms := p.localFormCounts
	previousNeighborForms := p.neighborFormRefs
	if scanForms {
		p.localFormCounts = p.countLocalForms(nodes)
		p.recordPageForms(p.localFormCounts)
		if previousNeighborForms == nil && p.formRefCounts == nil && !p.hasReferenceDocuments() && len(p.pageOrder) >= 2 && len(p.localFormCounts) != 0 {
			p.neighborFormRefs = p.probeNeighborFormRefs(p.localFormCounts)
		}
	} else {
		p.localFormCounts = nil
	}
	defer func() {
		p.localFormCounts = previousLocalForms
		p.neighborFormRefs = previousNeighborForms
	}()
	if len(nodes) != 0 {
		if p.objects == nil {
			p.objects = &pdfObjectBuffer{}
		}
		p.objects.reserve(len(nodes))
		if need := len(p.compositeNodes) + len(nodes); cap(p.compositeNodes) < need {
			grown := make([]pdfCompositeNode, len(p.compositeNodes), need)
			copy(grown, p.compositeNodes)
			p.compositeNodes = grown
		}
	}
	var directVisitor pdfgo.Visitor
	hasDirectVisitor := false
	hasDocStructure := p.structureBindings != nil && p.hasDocumentStructure()
	device := p.transferModel
	if device == "" {
		device = "DeviceRGB"
	}
	cachedIdx := -1
	cachedDirect := false
	cachedTransfer := false
	for i := 0; i < len(nodes); i++ {
		if i&63 == 0 {
			if err := p.ctx.Err(); err != nil {
				return err
			}
		}
		node := &nodes[i]
		if len(node.forms) > 0 && !p.transferBackdrop {
			packed := false
			for _, span := range node.forms {
				if span.count <= 0 || span.count > len(nodes)-i || !p.shouldReuseForm(span.mark, span.count) {
					continue
				}
				ok, err := p.compositeForm(span.mark, nodes[i:i+span.count])
				if err != nil {
					return fmt.Errorf("convert form at graphic %d: %w", i+1, err)
				}
				if ok {
					p.compositeNodes = append(p.compositeNodes, nodes[i:i+span.count]...)
					i += span.count - 1
					packed = true
					break
				}
			}
			if packed {
				continue
			}
		}
		if node.group != nil && !node.group.Page && (node.group.Reference != (pdfgo.Reference{}) || node.group.Stream != nil) && !p.transferBackdrop && p.shouldReuseGroupForm(node.group, len(node.children)) {
			packed, err := p.compositeGroupForm(*node)
			if err != nil {
				return fmt.Errorf("convert group form at graphic %d: %w", i+1, err)
			}
			if packed {
				p.compositeNodes = append(p.compositeNodes, *node)
				continue
			}
		}
		curNode := *node
		direct := allDirect && !p.transferBackdrop && !hasTransfer
		transfer := false
		if !direct {
			var err error
			if cachedIdx == i && !p.transferBackdrop {
				direct = cachedDirect
				transfer = cachedTransfer
			} else {
				direct, err = p.directCompositeNode(curNode, space)
				if err != nil {
					return fmt.Errorf("inspect graphic %d: %w", i+1, err)
				}
				if hasTransfer {
					transfer, err = p.compositeHasTransferNode(&curNode, device)
					if err != nil {
						return err
					}
				}
			}
			if !direct && !p.transferBackdrop && !transfer && space.SRGBEquivalent() {
				if stripped, ok := p.tryStripNodeSoftMask(curNode); ok {
					curNode = stripped
					direct, err = p.directCompositeNode(curNode, space)
					if err != nil {
						return fmt.Errorf("inspect graphic %d: %w", i+1, err)
					}
				}
			}
			if p.transferBackdrop || transfer {
				direct = false
			}
		}
		if direct {
			if !hasDirectVisitor {
				directVisitor = p.visitor()
				hasDirectVisitor = true
			}
			if first, ok := directTextMark(curNode); ok {
				var allowNext func(pdfCompositeNode) bool
				if !allDirect || p.transferBackdrop || hasTransfer {
					probeIdx := i + 1
					allowNext = func(next pdfCompositeNode) bool {
						idx := probeIdx
						probeIdx++
						nextDirect, err := p.directCompositeNode(next, space)
						if err != nil {
							return false
						}
						nextTransfer := false
						if hasTransfer {
							nextTransfer, err = p.compositeHasTransferNode(&next, device)
							if err != nil {
								return false
							}
						}
						cachedIdx = idx
						cachedDirect = nextDirect
						cachedTransfer = nextTransfer
						return nextDirect && !nextTransfer
					}
				}
				if merged, end, ok := mergeDirectTextNodesWithMatrixArena(nodes, i, first, p.matrix, hasDocStructure, allowNext, p.nodeArena); ok {
					if err := directVisitor.Text(merged); err != nil {
						return fmt.Errorf("convert graphic %d: %w", i+1, err)
					}
					var stored *pdfgo.TextMark
					if p.nodeArena != nil {
						stored = p.nodeArena.allocText(merged)
					} else {
						cp := merged
						stored = &cp
					}
					p.compositeNodes = append(p.compositeNodes, pdfCompositeNode{text: stored})
					i = end - 1
					continue
				}
			}
			if err := p.emitDirectNode(&curNode, directVisitor); err != nil {
				return fmt.Errorf("convert graphic %d: %w", i+1, err)
			}
		} else {
			if !p.transferBackdrop && !transfer && space.SRGBEquivalent() && curNode.group != nil && curNode.textObject == nil && curNode.glyph == nil {
				g := curNode.group
				if !g.Knockout && !g.AlphaIsShape && g.SoftMask == nil && codecpdf.NormalBlend(g.BlendMode) && (g.ColorSpace == nil || g.ColorSpace.SRGBEquivalent()) {
					if g.Alpha == 1 {
						if !g.Isolated {
							if err := p.compositeObjectsWithTransfer(curNode.children, hasTransfer); err != nil {
								return err
							}
							continue
						}
						unpacked, uErr := p.unpackIsolatedContainerGroup(&curNode, space, hasTransfer, hasDocStructure)
						if uErr != nil {
							return uErr
						}
						if unpacked {
							continue
						}
					} else if g.Isolated && g.Alpha >= 0 && g.Alpha < 1 {
						handled, dErr := p.tryDirectDisjointAlphaGroup(&curNode, space, hasTransfer)
						if dErr != nil {
							return dErr
						}
						if handled {
							continue
						}
					}
				}
			}
			if p.warning == nil {
				return &pdfgo.UnsupportedError{Feature: "page color-space compositing"}
			}
			if !p.transferBackdrop && !transfer && p.independentFromBackdrop(curNode, space) {
				if err := p.compositeRegion(nil, curNode, space, false); err != nil {
					return fmt.Errorf("composite graphic %d: %w", i+1, err)
				}
			} else {
				if err := p.ensureCompositeBackdrop(); err != nil {
					return fmt.Errorf("composite graphic %d: %w", i+1, err)
				}
				if err := p.compositeRegion(p.compositeNodes, curNode, space, true); err != nil {
					return fmt.Errorf("composite graphic %d: %w", i+1, err)
				}
			}
		}
		p.compositeNodes = append(p.compositeNodes, curNode)
		p.transferBackdrop = p.transferBackdrop || transfer
	}
	return p.ctx.Err()
}

// unpackIsolatedContainerGroup 按ISO 32000-1第11.4.3节等价规则无损拆包纯容器孤立透明组
// 入参: node 孤立透明组节点, space 页面混合空间, hasTransfer 是否可能存在有效传递函数, hasDocStructure 文档是否存在逻辑结构树
// 返回: bool 是否已完成拆包输出, error 转换或合成错误
func (p *pdfImporter) unpackIsolatedContainerGroup(node *pdfCompositeNode, space *pdfgo.ColorSpace, hasTransfer, hasDocStructure bool) (bool, error) {
	children := node.children
	if len(children) == 0 {
		return true, nil
	}
	if pdfNodeHasHalftone(node) {
		return false, nil
	}
	needsBackdrop := make([]bool, len(children))
	anyNeedsBackdrop := false
	for i := range children {
		if !p.independentFromBackdrop(children[i], space) {
			needsBackdrop[i] = true
			anyNeedsBackdrop = true
		}
	}
	if !anyNeedsBackdrop {
		return true, p.compositeObjectsWithTransfer(children, hasTransfer)
	}
	if len(children) < 2 {
		return false, nil
	}
	n := len(children)
	boxes := make([]Box, n)
	boundsCalc := pdfCompositor{importer: p, cache: p.compositingCache()}
	for i := range children {
		var err error
		if children[i].group != nil {
			boxes[i], err = boundsCalc.groupBounds(children[i])
		} else {
			boxes[i], err = boundsCalc.markBounds(children[i])
		}
		if err != nil {
			return false, err
		}
	}
	parent := make([]int, n)
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	unite := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra != rb {
			if ra < rb {
				parent[rb] = ra
			} else {
				parent[ra] = rb
			}
		}
	}
	pad := 2 * (25.4 / p.rasterDPI)
	type indexedBox struct {
		idx            int
		x0, y0, x1, y1 float64
	}
	valid := make([]indexedBox, 0, n)
	for i, b := range boxes {
		if b.W <= 0 || b.H <= 0 {
			continue
		}
		valid = append(valid, indexedBox{idx: i, x0: b.X - pad, y0: b.Y - pad, x1: b.X + b.W + pad, y1: b.Y + b.H + pad})
	}
	slices.SortFunc(valid, func(a, b indexedBox) int {
		if a.x0 < b.x0 {
			return -1
		}
		if a.x0 > b.x0 {
			return 1
		}
		return a.idx - b.idx
	})
	for i := range valid {
		ai := valid[i]
		for j := i + 1; j < len(valid); j++ {
			bj := valid[j]
			if bj.x0 >= ai.x1 {
				break
			}
			if bj.y0 < ai.y1 && bj.y1 > ai.y0 {
				unite(ai.idx, bj.idx)
			}
		}
	}
	type component struct {
		minIdx  int
		maxIdx  int
		indices []int
		hasDep  bool
	}
	compMap := make(map[int]*component)
	comps := make([]*component, 0, 8)
	for i := range n {
		r := find(i)
		c := compMap[r]
		if c == nil {
			c = &component{minIdx: i, maxIdx: i}
			compMap[r] = c
			comps = append(comps, c)
		}
		c.indices = append(c.indices, i)
		c.maxIdx = i
		if needsBackdrop[i] {
			c.hasDep = true
		}
	}
	if len(comps) <= 1 {
		return false, nil
	}
	if hasDocStructure {
		for i := 1; i < len(comps); i++ {
			if comps[i].minIdx < comps[i-1].maxIdx {
				return false, nil
			}
		}
	}
	g := node.group
	for _, c := range comps {
		compNodes := make([]pdfCompositeNode, len(c.indices))
		for k, idx := range c.indices {
			item := children[idx]
			item.forms = nil
			compNodes[k] = item
		}
		if !c.hasDep {
			if err := p.compositeObjectsWithTransfer(compNodes, hasTransfer); err != nil {
				return false, err
			}
			continue
		}
		if p.warning == nil {
			return false, &pdfgo.UnsupportedError{Feature: "page color-space compositing"}
		}
		subGroup := *g
		subGroup.Reference = pdfgo.Reference{}
		subGroup.Stream = nil
		subNode := pdfCompositeNode{group: &subGroup, children: compNodes}
		if err := p.compositeRegion(nil, subNode, space, false); err != nil {
			return false, err
		}
		p.compositeNodes = append(p.compositeNodes, subNode)
	}
	return true, nil
}

// opaque 检查图元是否无需与页面背景混合
// 入参: n 待检查图元, space 当前混合空间
// 返回: bool 是否可直接保留, error 遮罩解析或取消错误
func (p *pdfImporter) opaque(n pdfCompositeNode, space *pdfgo.ColorSpace) (bool, error) {
	if n.group != nil {
		if err := p.ctx.Err(); err != nil {
			return false, err
		}
		g := n.group
		if g.Knockout && n.textObject == nil || g.Alpha != 1 || g.SoftMask != nil || !codecpdf.NormalBlend(g.BlendMode) || g.ColorSpace != nil && !g.ColorSpace.Equal(space) {
			return false, nil
		}
		for i := range n.children {
			if opaque, err := p.opaque(n.children[i], space); err != nil || !opaque {
				return false, err
			}
		}
		return true, nil
	}
	style, fill, stroke := n.stylePtr()
	if n.image != nil && style.FillOverprint {
		return false, nil
	}
	if style.SoftMask != nil || !codecpdf.NormalBlend(style.BlendMode) || fill && style.Fill.Alpha != 1 || stroke && style.Stroke.Alpha != 1 {
		return false, nil
	}
	if fill && style.FillOverprint && codecpdf.OverprintNeedsSeparation(style.Fill) || stroke && style.StrokeOverprint && codecpdf.OverprintNeedsSeparation(style.Stroke) {
		return false, nil
	}
	if fill && p.gradientError(style.Fill) != nil || stroke && p.gradientError(style.Stroke) != nil {
		return false, p.ctx.Err()
	}
	if n.image != nil {
		masked, err := n.image.Image.HasMask()
		return !masked, err
	}
	return true, nil
}

// compositeRegionBounds 复用内置后端的图元覆盖，自定义后端保留整组度量
// 入参: node 当前效果
// 返回: Box 覆盖范围, error 编译或取消错误
func (p *pdfImporter) compositeRegionBounds(node pdfCompositeNode) (Box, error) {
	if err := p.ctx.Err(); err != nil {
		return Box{}, err
	}
	switch p.editor.Backends().Compiler.(type) {
	case DefaultBackend, *DefaultBackend, OFDCompiler, *OFDCompiler:
		geometry, err := p.renderer.Geometry()
		if err != nil {
			return Box{}, err
		}
		switch geometry.(type) {
		case DefaultBackend, *DefaultBackend:
			c := pdfCompositor{importer: p, cache: p.compositingCache()}
			return c.coverageBounds(node)
		}
	}
	scene, box, err := p.compileGroup(func(local *pdfImporter) error {
		if node.group != nil {
			return node.coverage(local, false)
		}
		_, fill, stroke := node.stylePtr()
		if fill {
			if err := node.coverage(local, false); err != nil {
				return err
			}
		}
		if stroke {
			return node.coverage(local, true)
		}
		return nil
	})
	if err != nil || scene == nil {
		return Box{}, err
	}
	return box, nil
}

// emitCompositeTextLayer 为局部光栅化的透明组或混合模式节点中的文字补充3 Tr不可见可提取文本层，跳过零透明及裁空节点并继承父裁剪
// 入参: node 已完成光栅输出的合成节点, parentClips 继承自祖先节点的裁剪链
// 返回: error 伴生文本转换错误
func (p *pdfImporter) emitCompositeTextLayer(node pdfCompositeNode, parentClips *pdfgo.ClipNode) error {
	if node.group != nil && node.group.Alpha <= 0 {
		return nil
	}
	if node.text != nil {
		_, fill, stroke := node.stylePtr()
		if (fill || stroke) && (!fill || node.text.Style.Fill.Alpha <= 0) && (!stroke || node.text.Style.Stroke.Alpha <= 0) {
			return nil
		}
		mark := *node.text
		if parentClips != nil {
			mark.Style.Clips = mergeCompositeClips(parentClips, mark.Style.Clips)
		}
		if mark.Style.Clips != nil {
			if _, _, empty := pdfClipsIntersectionBox(mark.Style.Clips, p.matrix); empty {
				return nil
			}
		}
		if mark.RawMode != 3 && (fill || stroke) {
			if p.skipCompositeDuplicateText(mark, fill, stroke) {
				return nil
			}
		}
		mark.Mode = 3
		mark.Clip = nil
		mark.Style.SoftMask = nil
		mark.Style.BlendMode = "Normal"
		return p.text(mark)
	}
	clips := parentClips
	if g := node.group; g != nil && g.Bounds.XMax > g.Bounds.XMin && g.Bounds.YMax > g.Bounds.YMin {
		m := g.Matrix
		if m == (pdfgo.Matrix{}) {
			m = pdfgo.Identity()
		}
		b := g.Bounds
		groupRect := pdfgo.Path{
			Ops: []pdfgo.PathOp{pdfgo.PathMoveTo, pdfgo.PathLineTo, pdfgo.PathLineTo, pdfgo.PathLineTo, pdfgo.PathClose},
			Points: []pdfgo.Point{
				m.Apply(pdfgo.Point{X: b.XMin, Y: b.YMin}),
				m.Apply(pdfgo.Point{X: b.XMax, Y: b.YMin}),
				m.Apply(pdfgo.Point{X: b.XMax, Y: b.YMax}),
				m.Apply(pdfgo.Point{X: b.XMin, Y: b.YMax}),
			},
		}
		if !compositeClipContainsPath(clips, groupRect) {
			clips = clips.Append(groupRect)
		}
	}
	if node.glyph != nil && node.glyph.Style.Clips != nil {
		clips = mergeCompositeClips(clips, node.glyph.Style.Clips)
	}
	for i := range node.children {
		if err := p.emitCompositeTextLayer(node.children[i], clips); err != nil {
			return err
		}
	}
	return nil
}

// finishCompositeRegion 输出局部合成光栅图并按需补充透明组内文字的无填充无描边可提取文本层
// 入参: output 光栅图像, box 区域边界, node 原合成节点, origin 结构来源
// 返回: error 图像或伴生文本写入错误
func (p *pdfImporter) finishCompositeRegion(output *image.NRGBA, box Box, node pdfCompositeNode, origin pdfObjectOrigin) error {
	if err := p.appendRasterGroup(output, box, 1, origin); err != nil {
		return err
	}
	if compositeNodeHasText(node) {
		return p.emitCompositeTextLayer(node, nil)
	}
	return nil
}

// compositeRegion 按原始背景计算局部效果，不将组外文字和图形光栅化
// 入参: backdrop 前序图元, node 当前效果, space 页面混合空间, flatten 是否合并页面背景
// 返回: error 合成或保存错误
func (p *pdfImporter) compositeRegion(backdrop []pdfCompositeNode, node pdfCompositeNode, space *pdfgo.ColorSpace, flatten bool) error {
	box, err := p.compositeRegionBounds(node)
	if err != nil || box.W <= 0 || box.H <= 0 {
		return err
	}
	inverse, ok := p.matrix.Inverse()
	if !ok {
		return fmt.Errorf("invalid PDF compositing transform")
	}
	step := 25.4 / p.rasterDPI
	alignedX := math.Floor(box.X/step) * step
	alignedY := math.Floor(box.Y/step) * step
	alignedX1 := math.Ceil((box.X+box.W)/step) * step
	alignedY1 := math.Ceil((box.Y+box.H)/step) * step
	box = Box{X: alignedX, Y: alignedY, W: alignedX1 - alignedX, H: alignedY1 - alignedY}
	w, h, err := (&RasterPage{Width: box.W, Height: box.H, DPI: p.rasterDPI}).PixelSize()
	if err != nil {
		return err
	}
	box.W = float64(w) * step
	box.H = float64(h) * step
	if err := p.ctx.Err(); err != nil {
		return err
	}
	output, pooledOutput, outputDirty := p.acquireCompositeNRGBA(w, h, false)
	defer p.releaseCompositeNRGBA(output, pooledOutput)
	cache := p.compositingCache()
	tilesX := (w + pdfCompositeTileSize - 1) / pdfCompositeTileSize
	tilesY := (h + pdfCompositeTileSize - 1) / pdfCompositeTileSize
	var filteredBackdrop []pdfCompositeNode
	var tileBuckets [][]pdfCompositeNode
	if len(backdrop) != 0 {
		pad := 2 * step
		txMin, tyMin, txMax, tyMax := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
		targetFinite := true
		for _, pt := range [4]pdfgo.Point{
			{X: box.X - pad, Y: box.Y - pad},
			{X: box.X + box.W + pad, Y: box.Y - pad},
			{X: box.X + box.W + pad, Y: box.Y + box.H + pad},
			{X: box.X - pad, Y: box.Y + box.H + pad},
		} {
			p0 := inverse.Apply(pt)
			if !finite(p0.X) || !finite(p0.Y) {
				targetFinite = false
				break
			}
			txMin, tyMin = math.Min(txMin, p0.X), math.Min(tyMin, p0.Y)
			txMax, tyMax = math.Max(txMax, p0.X), math.Max(tyMax, p0.Y)
		}
		boundsCalc := pdfCompositor{importer: p, cache: cache}
		useBuckets := tilesX*tilesY > 1
		if useBuckets {
			tileBuckets = make([][]pdfCompositeNode, tilesX*tilesY)
		}
		tileMM := float64(pdfCompositeTileSize) * step
		for _, prev := range backdrop {
			if err := p.ctx.Err(); err != nil {
				return err
			}
			if targetFinite {
				pb := cache.conservativePDFBounds(prev, inverse, step)
				if pb.empty {
					continue
				}
				if !pb.unbounded && (pb.rect.XMax <= txMin || pb.rect.XMin >= txMax || pb.rect.YMax <= tyMin || pb.rect.YMin >= tyMax) {
					continue
				}
			}
			var prevBox Box
			if prev.group != nil {
				prevBox, err = boundsCalc.groupBounds(prev)
			} else {
				prevBox, err = boundsCalc.markBounds(prev)
			}
			if err != nil {
				return err
			}
			if prevBox.W <= 0 || prevBox.H <= 0 || prevBox.X >= box.X+box.W || prevBox.Y >= box.Y+box.H || prevBox.X+prevBox.W <= box.X || prevBox.Y+prevBox.H <= box.Y {
				continue
			}
			clippedX0 := math.Max(box.X, prevBox.X)
			clippedY0 := math.Max(box.Y, prevBox.Y)
			clippedX1 := math.Min(box.X+box.W, prevBox.X+prevBox.W)
			clippedY1 := math.Min(box.Y+box.H, prevBox.Y+prevBox.H)
			if clippedX1 <= clippedX0 || clippedY1 <= clippedY0 {
				continue
			}
			filteredBackdrop = append(filteredBackdrop, prev)
			if useBuckets {
				tx0 := max(0, min(tilesX-1, int(math.Floor((clippedX0-box.X-step)/tileMM))))
				ty0 := max(0, min(tilesY-1, int(math.Floor((clippedY0-box.Y-step)/tileMM))))
				tx1 := max(0, min(tilesX-1, int(math.Floor((clippedX1-box.X+step)/tileMM))))
				ty1 := max(0, min(tilesY-1, int(math.Floor((clippedY1-box.Y+step)/tileMM))))
				for ty := ty0; ty <= ty1; ty++ {
					rowOff := ty * tilesX
					for tx := tx0; tx <= tx1; tx++ {
						tileBuckets[rowOff+tx] = append(tileBuckets[rowOff+tx], prev)
					}
				}
			}
		}
	}
	tileCap := min(pdfCompositeTileSize, w) * min(pdfCompositeTileSize, h)
	scratch, scratchMain := p.acquireCompositeScratch()
	defer p.releaseCompositeScratch(scratch, scratchMain)
	var transfers []*pdfgo.TransferFunction
	var previousTransfers []*pdfgo.TransferFunction
	device := p.transferModel
	if device == "" {
		device = "DeviceRGB"
	}
	hasTransfer := false
	for _, nodes := range [][]pdfCompositeNode{filteredBackdrop, {node}} {
		found, err := p.compositeHasTransfer(nodes, device)
		if err != nil {
			return err
		}
		hasTransfer = hasTransfer || found
	}
	if hasTransfer {
		transfers = make([]*pdfgo.TransferFunction, tileCap)
		previousTransfers = make([]*pdfgo.TransferFunction, tileCap)
	}
	var origins pdfOriginSet
	if compositeCanUseFast32(space, hasTransfer, filteredBackdrop, node) {
		graySpace := space.Model == "DeviceGray" && !space.Calibrated()
		useRGBA32F := compositeCanUseRGBA32F(space, hasTransfer, filteredBackdrop, node)
		jobs, err := p.collectCompositeTileJobs(cache, box, step, w, h, tilesX, filteredBackdrop, tileBuckets, node)
		if err != nil {
			return err
		}
		if len(jobs) == 0 {
			if outputDirty {
				clear(output.Pix)
			}
			return p.appendRasterGroup(output, box, 1, origins.origin)
		}
		if outputDirty && len(jobs) < tilesX*tilesY {
			clearSkippedTilesNRGBA(output, w, h, jobs)
		}
		totalPixels := 0
		for _, job := range jobs {
			totalPixels += job.w * job.h
		}
		maxWorkers := conversionWorkers(p.ctx)
		workers := min(maxWorkers, 12)
		minJobs, minPixels := 4, 128*128
		if p.activePageWorkers != nil {
			active := int(p.activePageWorkers.Load())
			idle := maxWorkers - active + 1
			if idle >= 2 {
				workers = min(idle, 12)
			} else {
				workers = min(maxWorkers, 4)
				minJobs, minPixels = 24, 512*512
			}
		} else if p.imageWorkers == 1 {
			workers = min(workers, 8)
			minJobs, minPixels = 8, 256*1024
		}
		parallelDone := false
		if workers > 1 && len(jobs) >= minJobs && totalPixels >= minPixels {
			switch p.editor.Backends().Raster.(type) {
			case DefaultBackend, *DefaultBackend:
				parallelGeoms, parallelSoftMask, canParallel, preErr := p.prewarmFast32(cache, space, filteredBackdrop, node)
				if preErr != nil {
					return preErr
				}
				if canParallel {
					if useRGBA32F {
						err = p.runCompositeTilesRGBA32FParallel(jobs, node, space, box, step, inverse, cache, output, tileCap, graySpace, flatten, outputDirty, workers, parallelGeoms, parallelSoftMask, &origins)
					} else {
						err = p.runCompositeTiles32PParallel(jobs, node, space, box, step, inverse, cache, output, tileCap, graySpace, flatten, outputDirty, workers, parallelGeoms, parallelSoftMask, &origins)
					}
					if err != nil {
						return err
					}
					parallelDone = true
				}
			}
		}
		if !parallelDone {
			nodeSlice := [1]pdfCompositeNode{node}
			if useRGBA32F {
				buffer, fromPool := p.acquireTileRGBA32F(tileCap)
				defer p.releaseTileRGBA32F(buffer, fromPool)
				for _, job := range jobs {
					if err := p.ctx.Err(); err != nil {
						return err
					}
					c := pdfCompositor{
						importer: p,
						box:      Box{X: box.X + float64(job.x)*step, Y: box.Y + float64(job.y)*step, W: float64(job.w) * step, H: float64(job.h) * step},
						width:    job.w,
						height:   job.h,
						inverse:  inverse,
						cache:    cache,
						scratch:  scratch,
						origins:  &origins,
					}
					pixels := buffer[:job.w*job.h]
					if err := c.drawRGBA32F(nodeSlice[:], pixels, space); err != nil {
						clear(pixels)
						c.releaseMasks()
						return err
					}
					codecpdf.CompositeWriteTileOutputRGBA32F(pixels, job.w, c.dirty, output, job.x, job.y, job.w, job.h, graySpace, flatten, outputDirty)
					clearDirtyRGBA32F(pixels, job.w, c.dirty)
					c.releaseMasks()
				}
			} else {
				buffer, fromPool := p.acquireTile32P(tileCap)
				defer p.releaseTile32P(buffer, fromPool)
				for _, job := range jobs {
					if err := p.ctx.Err(); err != nil {
						return err
					}
					c := pdfCompositor{
						importer: p,
						box:      Box{X: box.X + float64(job.x)*step, Y: box.Y + float64(job.y)*step, W: float64(job.w) * step, H: float64(job.h) * step},
						width:    job.w,
						height:   job.h,
						inverse:  inverse,
						cache:    cache,
						scratch:  scratch,
						origins:  &origins,
					}
					pixels := buffer[:job.w*job.h]
					var bgDirty image.Rectangle
					if len(job.backdrop) != 0 {
						if err := c.draw32P(job.backdrop, pixels, space); err != nil {
							clear(pixels)
							c.releaseMasks()
							return err
						}
						bgDirty = c.dirty
						for ry := bgDirty.Min.Y; ry < bgDirty.Max.Y; ry++ {
							row := pixels[ry*job.w:]
							for rx := bgDirty.Min.X; rx < bgDirty.Max.X; rx++ {
								row[rx].Effect = 0
							}
						}
						c.dirty = image.Rectangle{}
					}
					if err := c.draw32P(nodeSlice[:], pixels, space); err != nil {
						clear(pixels)
						c.releaseMasks()
						return err
					}
					nodeDirty := c.dirty
					codecpdf.CompositeWriteTileOutput32P(pixels, job.w, nodeDirty, output, job.x, job.y, job.w, job.h, graySpace, flatten, outputDirty)
					clearDirty32P(pixels, job.w, bgDirty.Union(nodeDirty))
					c.releaseMasks()
				}
			}
		}
		return p.finishCompositeRegion(output, box, node, origins.origin)
	}
	if outputDirty {
		clear(output.Pix)
	}
	jobs, err := p.collectCompositeTileJobs(cache, box, step, w, h, tilesX, filteredBackdrop, tileBuckets, node)
	if err != nil {
		return err
	}
	if len(jobs) == 0 {
		return p.appendRasterGroup(output, box, 1, origins.origin)
	}
	buffer, tile64FromPool := p.acquireTile64(tileCap)
	defer p.releaseTile64(buffer, tile64FromPool)
	for _, job := range jobs {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		width, height := job.w, job.h
		c := pdfCompositor{importer: p, box: Box{X: box.X + float64(job.x)*step, Y: box.Y + float64(job.y)*step, W: float64(width) * step, H: float64(height) * step}, width: width, height: height, inverse: inverse, cache: cache, scratch: scratch, origins: &origins, masks: map[*pdfgo.SoftMask][]float64{}}
		if transfers != nil {
			c.transfers = transfers[:width*height]
			c.transferModel = device
			clear(c.transfers)
		}
		pixels := buffer[:width*height]
		clear(pixels)
		if len(job.backdrop) != 0 {
			if err := c.draw(job.backdrop, pixels, space); err != nil {
				c.releaseMasks()
				return err
			}
			for i := range pixels {
				pixels[i].Effect = 0
			}
		}
		copy(previousTransfers, c.transfers)
		if err := c.draw([]pdfCompositeNode{node}, pixels, space); err != nil {
			c.releaseMasks()
			return err
		}
		if err := compositeWriteTileOutput(p.ctx, pixels, output, job.x, job.y, width, height, space, flatten, c.transfers, previousTransfers, device, scratch); err != nil {
			c.releaseMasks()
			return err
		}
		c.releaseMasks()
	}
	return p.finishCompositeRegion(output, box, node, origins.origin)
}

// collectCompositeTileJobs 收集与目标图元或背景相交的非空合成块作业列表
// 入参: cache 单页合成缓存, box 总合成区域, step 像素毫米步长, w 总宽, h 总高, tilesX 横向块数, filteredBackdrop 全区过滤背景, tileBuckets 分块背景桶, node 目标图元
// 返回: []pdfCompositeTileJob 非空合成块列表, error 边界计算错误
func (p *pdfImporter) collectCompositeTileJobs(cache *pdfCompositeCache, box Box, step float64, w, h, tilesX int, filteredBackdrop []pdfCompositeNode, tileBuckets [][]pdfCompositeNode, node pdfCompositeNode) ([]pdfCompositeTileJob, error) {
	boundsCalc := pdfCompositor{importer: p, cache: cache}
	var leafBoxes []Box
	useLeafFilter := true
	var collectLeaves func(n pdfCompositeNode) error
	collectLeaves = func(n pdfCompositeNode) error {
		if !useLeafFilter {
			return nil
		}
		if n.group != nil {
			for i := range n.children {
				if err := collectLeaves(n.children[i]); err != nil {
					return err
				}
				if !useLeafFilter {
					return nil
				}
			}
			return nil
		}
		if len(leafBoxes) >= 128 {
			useLeafFilter = false
			return nil
		}
		b, err := boundsCalc.markBounds(n)
		if err != nil {
			return err
		}
		if !finite(b.X) || !finite(b.Y) || !finite(b.W) || !finite(b.H) {
			useLeafFilter = false
			return nil
		}
		if b.W > 0 && b.H > 0 {
			leafBoxes = append(leafBoxes, b)
		}
		return nil
	}
	if err := collectLeaves(node); err != nil {
		return nil, err
	}
	tilesY := (h + pdfCompositeTileSize - 1) / pdfCompositeTileSize
	jobs := make([]pdfCompositeTileJob, 0, tilesX*tilesY)
	for ty, y := 0, 0; y < h; ty, y = ty+1, y+pdfCompositeTileSize {
		for tx, x := 0, 0; x < w; tx, x = tx+1, x+pdfCompositeTileSize {
			width, height := min(pdfCompositeTileSize, w-x), min(pdfCompositeTileSize, h-y)
			if useLeafFilter {
				tx0 := box.X + float64(x)*step - step
				ty0 := box.Y + float64(y)*step - step
				tx1 := box.X + float64(x+width)*step + step
				ty1 := box.Y + float64(y+height)*step + step
				hit := false
				for _, lb := range leafBoxes {
					if lb.X < tx1 && lb.X+lb.W > tx0 && lb.Y < ty1 && lb.Y+lb.H > ty0 {
						hit = true
						break
					}
				}
				if !hit {
					continue
				}
			}
			tileBackdrop := filteredBackdrop
			if tileBuckets != nil {
				tileBackdrop = tileBuckets[ty*tilesX+tx]
			}
			jobs = append(jobs, pdfCompositeTileJob{x: x, y: y, w: width, h: height, backdrop: tileBackdrop})
		}
	}
	return jobs, nil
}

// prewarmFast32 在并行合成块启动前于主Goroutine预热全部几何、图像、软蒙版与网格缓存，确保并行期100%只读
// 入参: cache 单页合成缓存, space 混合空间, backdrop 背景图元列表, node 目标图元
// 返回: map[pdfCompositeKey]pdfCompositeGeometry 只读几何表, map[*pdfgo.Image]bool 图像软蒙版标记表, bool 是否允许并行执行, error 预热错误
func (p *pdfImporter) prewarmFast32(cache *pdfCompositeCache, space *pdfgo.ColorSpace, backdrop []pdfCompositeNode, node pdfCompositeNode) (map[pdfCompositeKey]pdfCompositeGeometry, map[*pdfgo.Image]bool, bool, error) {
	warm := pdfCompositor{importer: p, cache: cache}
	geoms := make(map[pdfCompositeKey]pdfCompositeGeometry, 16)
	softMasks := make(map[*pdfgo.Image]bool)
	type maskWarmKey struct {
		mask  *pdfgo.SoftMask
		space *pdfgo.ColorSpace
	}
	visitedMasks := make(map[maskWarmKey]bool)
	var rendererGeom GeometryBackend
	canParallel := true
	ensureClipScene := func(clip *pdfCompositeClip) error {
		if clip == nil || len(clip.path) == 0 || clip.scene != nil {
			return nil
		}
		if rendererGeom == nil {
			var err error
			rendererGeom, err = p.renderer.Geometry()
			if err != nil {
				return err
			}
		}
		compiler := semanticCompiler{geometry: rendererGeom, page: &RasterPage{Width: p.pageWidth, Height: p.pageHeight, DPI: p.rasterDPI}}
		if err := compiler.command(clip.path, Paint{Color: color.RGBA{255, 255, 255, 255}}, false, nil, IdentityMatrix(), nil); err != nil {
			return err
		}
		clip.scene = compiler.page
		return nil
	}
	var walkNodes func(nodes []pdfCompositeNode, curSpace *pdfgo.ColorSpace, isSoftMask bool) error
	prewarmMask := func(sm *pdfgo.SoftMask, inherited *pdfgo.ColorSpace) error {
		if sm == nil || !canParallel {
			return nil
		}
		smSpace := sm.ColorSpace
		if smSpace == nil {
			smSpace = inherited
		}
		key := maskWarmKey{mask: sm, space: smSpace}
		if visitedMasks[key] {
			return nil
		}
		visitedMasks[key] = true
		smNodes, ok := cache.masks[sm]
		if !ok {
			var err error
			smNodes, err = p.collectCompositeNodes(func(v pdfgo.Visitor) error { return sm.Walk(p.ctx, v) }, false)
			if err != nil {
				return err
			}
			cache.masks[sm] = smNodes
		}
		if !compositeNodesSupportFast32(smNodes, smSpace) {
			canParallel = false
			return nil
		}
		return walkNodes(smNodes, smSpace, true)
	}
	walkNodes = func(nodes []pdfCompositeNode, curSpace *pdfgo.ColorSpace, isSoftMask bool) error {
		for i := range nodes {
			if !canParallel {
				return nil
			}
			if err := p.ctx.Err(); err != nil {
				return err
			}
			n := nodes[i]
			if g := n.group; g != nil {
				subSpace := g.ColorSpace
				if subSpace == nil {
					subSpace = curSpace
				}
				if _, err := warm.groupBounds(n); err != nil {
					return err
				}
				if err := prewarmMask(g.SoftMask, subSpace); err != nil || !canParallel {
					return err
				}
				if err := walkNodes(n.children, subSpace, isSoftMask); err != nil || !canParallel {
					return err
				}
				continue
			}
			s, fill, stroke := n.stylePtr()
			if err := prewarmMask(s.SoftMask, curSpace); err != nil || !canParallel {
				return err
			}
			for _, outline := range []bool{false, true} {
				if outline && !stroke || !outline && !fill {
					continue
				}
				paint := s.Fill
				if outline {
					paint = s.Stroke
				}
				if n.image == nil || n.image.Image.ImageMask {
					if paint.Function != nil || paint.Axial != nil && (paint.Axial.Bounds != nil || paint.Axial.Background != nil) || paint.Radial != nil && (paint.Radial.Bounds != nil || paint.Radial.Background != nil) {
						canParallel = false
						return nil
					}
					if paint.Mesh != nil {
						if _, ok := cache.meshes[paint.Mesh]; !ok {
							prepared, err := codecpdf.PrepareMesh(p.ctx, paint.Mesh, p.matrix)
							if err != nil {
								return err
							}
							if cache.meshes == nil {
								cache.meshes = map[*pdfgo.MeshGradient]*codecpdf.MeshPrepared{}
							}
							cache.meshes[paint.Mesh] = prepared
						}
					}
				}
				key := pdfCompositeKey{path: n.path, text: n.text, image: n.image, stroke: outline}
				if _, ok := geoms[key]; !ok {
					geom, err := warm.geometry(n, outline)
					if err != nil {
						return err
					}
					if err := ensureClipScene(geom.clip); err != nil {
						return err
					}
					geoms[key] = geom
				}
			}
			if n.image != nil {
				mark := n.image
				if _, ok := cache.imageMatrix[mark]; !ok {
					inv, invOK := mark.Matrix.Inverse()
					if !invOK {
						return fmt.Errorf("invalid PDF image matrix")
					}
					if cache.imageMatrix == nil {
						cache.imageMatrix = make(map[*pdfgo.ImageMark]pdfgo.Matrix)
					}
					cache.imageMatrix[mark] = inv
				}
				proc, err := cache.imageProcess(p, mark.Image, curSpace, isSoftMask)
				if err != nil {
					return err
				}
				if proc == nil && cache.images[mark.Image] == nil {
					if _, dErr := cache.decodeImageComponents(p, mark.Image); dErr != nil {
						return dErr
					}
				}
				if proc == nil && !mark.Image.ImageMask && !mark.Image.Interpolate && curSpace != nil && curSpace.Components() == 3 {
					if src := cache.images[mark.Image]; src != nil && src.Space != nil && !curSpace.Equal(src.Space) && !(src.Space.Model == "DeviceGray" && !src.Space.Calibrated() && curSpace.Model == "DeviceRGB" && !curSpace.Calibrated()) {
						if _, _, isGray8 := src.Gray8Bytes(); isGray8 {
							lutKey := pdfImageGrayLUTKey{source: src.Space, target: curSpace, intent: mark.Style.RenderingIntent, conversion: mark.Style.ColorConversion}
							if cache.imageGrayLUTs == nil {
								cache.imageGrayLUTs = make(map[pdfImageGrayLUTKey]*pdfImageGrayLUTEntry)
							}
							if _, found := cache.imageGrayLUTs[lutKey]; !found {
								entry := &pdfImageGrayLUTEntry{}
								if conv, cErr := curSpace.PrepareConversion(src.Space, mark.Style.RenderingIntent, mark.Style.ColorConversion); cErr == nil {
									var in [1]float64
									entry.ok = true
									for gIdx := range 256 {
										in[0] = pdfInv255LUT64[gIdx]
										out, oErr := conv.Convert(in[:])
										if oErr != nil {
											entry.ok = false
											break
										}
										entry.lut[gIdx] = [3]float32{float32(out[0]), float32(out[1]), float32(out[2])}
									}
								}
								cache.imageGrayLUTs[lutKey] = entry
							}
						}
					}
				}
				if mark.Image.ImageMask || mark.Image.Mask != nil {
					if _, ok := softMasks[mark.Image]; !ok {
						soft, sErr := mark.Image.HasSoftMask()
						if sErr != nil {
							return sErr
						}
						softMasks[mark.Image] = soft
					}
				}
			}
		}
		return nil
	}
	if err := walkNodes(backdrop, space, false); err != nil {
		return nil, nil, false, err
	}
	if canParallel {
		if err := walkNodes([]pdfCompositeNode{node}, space, false); err != nil {
			return nil, nil, false, err
		}
	}
	return geoms, softMasks, canParallel, nil
}

// runCompositeTilesRGBA32FParallel 使用绑定导入器池的可复用工作缓冲并行渲染16字节预乘合成块
// 入参: jobs 非空合成块列表, node 目标图元, space 混合空间, box 总合成区域, step 像素毫米步长, inverse 页面逆矩阵, cache 单页只读缓存, output 目标输出图像, tileCap 块像素容量, graySpace 是否灰度空间, flatten 是否平铺白底, outputDirty 输出缓冲是否含残留像素, workers 并发工作数, parallelGeoms 预热只读几何表, parallelSoftMask 预热图像软蒙版表, origins 来源集合输出
// 返回: error 首个绘制或取消错误
func (p *pdfImporter) runCompositeTilesRGBA32FParallel(jobs []pdfCompositeTileJob, node pdfCompositeNode, space *pdfgo.ColorSpace, box Box, step float64, inverse pdfgo.Matrix, cache *pdfCompositeCache, output *image.NRGBA, tileCap int, graySpace, flatten, outputDirty bool, workers int, parallelGeoms map[pdfCompositeKey]pdfCompositeGeometry, parallelSoftMask map[*pdfgo.Image]bool, origins *pdfOriginSet) error {
	if p.inParallelTiles != nil {
		p.inParallelTiles.Add(1)
		defer p.inParallelTiles.Add(-1)
	}
	if workers > len(jobs) {
		workers = len(jobs)
	}
	pool := p.ensureCompositePool()
	jobOrigins := make([]pdfOriginSet, len(jobs))
	jobErrs := make([]error, len(jobs))
	var nextJob atomic.Int64
	var failed atomic.Bool
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wb := pool.acquireWorkerBuf()
			defer pool.releaseWorkerBuf(wb)
			if cap(wb.rgba32f) < tileCap {
				wb.rgba32f = make([]codecpdf.RGBA32F, tileCap, max(tileCap, pdfCompositeTileSize*pdfCompositeTileSize))
			}
			nodeSlice := [1]pdfCompositeNode{node}
			for {
				if failed.Load() || p.ctx.Err() != nil {
					return
				}
				idx := int(nextJob.Add(1) - 1)
				if idx >= len(jobs) {
					return
				}
				job := jobs[idx]
				c := pdfCompositor{
					importer:         p,
					box:              Box{X: box.X + float64(job.x)*step, Y: box.Y + float64(job.y)*step, W: float64(job.w) * step, H: float64(job.h) * step},
					width:            job.w,
					height:           job.h,
					inverse:          inverse,
					cache:            cache,
					scratch:          wb.scratch,
					origins:          &jobOrigins[idx],
					parallel:         true,
					parallelGeoms:    parallelGeoms,
					parallelSoftMask: parallelSoftMask,
				}
				pixels := wb.rgba32f[:job.w*job.h]
				err := c.drawRGBA32F(nodeSlice[:], pixels, space)
				if err == nil {
					codecpdf.CompositeWriteTileOutputRGBA32F(pixels, job.w, c.dirty, output, job.x, job.y, job.w, job.h, graySpace, flatten, outputDirty)
					clearDirtyRGBA32F(pixels, job.w, c.dirty)
				} else {
					clear(pixels)
				}
				c.releaseMasks()
				if err != nil {
					jobErrs[idx] = err
					failed.Store(true)
					return
				}
			}
		}()
	}
	wg.Wait()
	for _, err := range jobErrs {
		if err != nil {
			return err
		}
	}
	if err := p.ctx.Err(); err != nil {
		return err
	}
	for i := range jobOrigins {
		if jobOrigins[i].origin.sequence != nil {
			origins.add(jobOrigins[i].origin.sequence)
		}
		for _, seq := range jobOrigins[i].origin.related {
			origins.add(seq)
		}
	}
	return nil
}

// runCompositeTiles32PParallel 使用绑定导入器池的可复用工作缓冲并行渲染24字节预乘合成块
// 入参: jobs 非空合成块列表, node 目标图元, space 混合空间, box 总合成区域, step 像素毫米步长, inverse 页面逆矩阵, cache 单页只读缓存, output 目标输出图像, tileCap 块像素容量, graySpace 是否灰度空间, flatten 是否平铺白底, outputDirty 输出缓冲是否含残留像素, workers 并发工作数, parallelGeoms 预热只读几何表, parallelSoftMask 预热图像软蒙版表, origins 来源集合输出
// 返回: error 首个绘制或取消错误
func (p *pdfImporter) runCompositeTiles32PParallel(jobs []pdfCompositeTileJob, node pdfCompositeNode, space *pdfgo.ColorSpace, box Box, step float64, inverse pdfgo.Matrix, cache *pdfCompositeCache, output *image.NRGBA, tileCap int, graySpace, flatten, outputDirty bool, workers int, parallelGeoms map[pdfCompositeKey]pdfCompositeGeometry, parallelSoftMask map[*pdfgo.Image]bool, origins *pdfOriginSet) error {
	if p.inParallelTiles != nil {
		p.inParallelTiles.Add(1)
		defer p.inParallelTiles.Add(-1)
	}
	if workers > len(jobs) {
		workers = len(jobs)
	}
	pool := p.ensureCompositePool()
	jobOrigins := make([]pdfOriginSet, len(jobs))
	jobErrs := make([]error, len(jobs))
	var nextJob atomic.Int64
	var failed atomic.Bool
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wb := pool.acquireWorkerBuf()
			defer pool.releaseWorkerBuf(wb)
			if cap(wb.pixels32p) < tileCap {
				wb.pixels32p = make([]codecpdf.CompositePixel32P, tileCap, max(tileCap, pdfCompositeTileSize*pdfCompositeTileSize))
			}
			nodeSlice := [1]pdfCompositeNode{node}
			for {
				if failed.Load() || p.ctx.Err() != nil {
					return
				}
				idx := int(nextJob.Add(1) - 1)
				if idx >= len(jobs) {
					return
				}
				job := jobs[idx]
				c := pdfCompositor{
					importer:         p,
					box:              Box{X: box.X + float64(job.x)*step, Y: box.Y + float64(job.y)*step, W: float64(job.w) * step, H: float64(job.h) * step},
					width:            job.w,
					height:           job.h,
					inverse:          inverse,
					cache:            cache,
					scratch:          wb.scratch,
					origins:          &jobOrigins[idx],
					parallel:         true,
					parallelGeoms:    parallelGeoms,
					parallelSoftMask: parallelSoftMask,
				}
				pixels := wb.pixels32p[:job.w*job.h]
				var err error
				var bgDirty image.Rectangle
				if len(job.backdrop) != 0 {
					err = c.draw32P(job.backdrop, pixels, space)
					if err == nil {
						bgDirty = c.dirty
						for ry := bgDirty.Min.Y; ry < bgDirty.Max.Y; ry++ {
							row := pixels[ry*job.w:]
							for rx := bgDirty.Min.X; rx < bgDirty.Max.X; rx++ {
								row[rx].Effect = 0
							}
						}
						c.dirty = image.Rectangle{}
					}
				}
				if err == nil {
					err = c.draw32P(nodeSlice[:], pixels, space)
				}
				if err == nil {
					nodeDirty := c.dirty
					codecpdf.CompositeWriteTileOutput32P(pixels, job.w, nodeDirty, output, job.x, job.y, job.w, job.h, graySpace, flatten, outputDirty)
					clearDirty32P(pixels, job.w, bgDirty.Union(nodeDirty))
				} else {
					clear(pixels)
				}
				c.releaseMasks()
				if err != nil {
					jobErrs[idx] = err
					failed.Store(true)
					return
				}
			}
		}()
	}
	wg.Wait()
	for _, err := range jobErrs {
		if err != nil {
			return err
		}
	}
	if err := p.ctx.Err(); err != nil {
		return err
	}
	for i := range jobOrigins {
		if jobOrigins[i].origin.sequence != nil {
			origins.add(jobOrigins[i].origin.sequence)
		}
		for _, seq := range jobOrigins[i].origin.related {
			origins.add(seq)
		}
	}
	return nil
}

// geometryCache 限制完整覆盖场景的保留量，边界独立保存以便排除无交集图元
// 返回: *renderCache[pdfCompositeSceneKey, pdfCompositeGeometry] 单页场景缓存
func (c *pdfCompositeCache) geometryCache() *renderCache[pdfCompositeSceneKey, pdfCompositeGeometry] {
	if c.geometry == nil {
		c.geometry = newRenderCache[pdfCompositeSceneKey, pdfCompositeGeometry](c.runtime, 128<<20)
	}
	return c.geometry
}

// clipCache 限制页面及嵌套图案共享的只读裁剪轮廓
// 返回: *renderCache[[32]byte, *pdfCompositeClip] 裁剪缓存
func (c *pdfCompositeCache) clipCache() *renderCache[[32]byte, *pdfCompositeClip] {
	if c.clips == nil {
		c.clips = newRenderCache[[32]byte, *pdfCompositeClip](c.runtime, 32<<20)
	}
	return c.clips
}

// forAnnotation 派生批注坐标独立视图，共享所有坐标平移无关缓存并隔离受平移影响的页面几何缓存
// 返回: *pdfCompositeCache 批注合成缓存
func (c *pdfCompositeCache) forAnnotation() *pdfCompositeCache {
	if c == nil {
		return nil
	}
	if c.clipPathKeys == nil {
		c.clipPathKeys = make(map[pdfClipPathRefKey][32]byte)
	}
	if c.pdfNodeBounds == nil {
		c.pdfNodeBounds = make(map[pdfCompositeKey]pdfConservativeBounds)
	}
	if c.pdfGroupBounds == nil {
		c.pdfGroupBounds = make(map[pdfGroupCacheKey]pdfConservativeBounds)
	}
	if c.images == nil {
		c.images = make(map[*pdfgo.Image]*pdfgo.ImageComponents)
	}
	if c.imageProcesses == nil {
		c.imageProcesses = make(map[pdfImageProcessKey]*pdfgo.ImageProcess)
	}
	if c.imageGrayLUTs == nil {
		c.imageGrayLUTs = make(map[pdfImageGrayLUTKey]*pdfImageGrayLUTEntry)
	}
	if c.masks == nil {
		c.masks = make(map[*pdfgo.SoftMask][]pdfCompositeNode)
	}
	if c.meshes == nil {
		c.meshes = make(map[*pdfgo.MeshGradient]*codecpdf.MeshPrepared)
	}
	if c.shadingPatterns == nil {
		c.shadingPatterns = make(map[*pdfgo.ShadingPattern][]pdfCompositeNode)
	}
	if c.shadingSources == nil {
		c.shadingSources = make(map[pdfShadingSourceKey][]pdfCompositeNode)
	}
	if c.textDisjoint == nil {
		c.textDisjoint = make(map[pdfGroupCacheKey]bool)
	}
	return &pdfCompositeCache{
		runtime:         c.runtime,
		clipPathKeys:    c.clipPathKeys,
		pdfNodeBounds:   c.pdfNodeBounds,
		pdfGroupBounds:  c.pdfGroupBounds,
		images:          c.images,
		imageProcesses:  c.imageProcesses,
		imageGrayLUTs:   c.imageGrayLUTs,
		masks:           c.masks,
		meshes:          c.meshes,
		linearMeshes:    c.linearMeshes,
		shadingPatterns: c.shadingPatterns,
		shadingSources:  c.shadingSources,
		transfers:       c.transfers,
		textDisjoint:    c.textDisjoint,
	}
}

// conservativePDFBounds 计算并缓存节点在PDF原始坐标系中的保守轴对齐外接矩形
// 入参: node 目标节点, inverse 页面毫米坐标到PDF坐标的逆矩阵, step 单像素毫米步长
// 返回: pdfConservativeBounds 保守边界
func (c *pdfCompositeCache) conservativePDFBounds(node pdfCompositeNode, inverse pdfgo.Matrix, step float64) pdfConservativeBounds {
	if node.group != nil {
		key := node.groupCacheKey()
		if cached, ok := c.pdfGroupBounds[key]; ok {
			return cached
		}
		res := pdfConservativeBounds{empty: true}
		for _, child := range node.children {
			cb := c.conservativePDFBounds(child, inverse, step)
			if cb.unbounded {
				res = pdfConservativeBounds{unbounded: true}
				break
			}
			if cb.empty {
				continue
			}
			if res.empty {
				res = cb
			} else {
				res.rect.XMin = math.Min(res.rect.XMin, cb.rect.XMin)
				res.rect.YMin = math.Min(res.rect.YMin, cb.rect.YMin)
				res.rect.XMax = math.Max(res.rect.XMax, cb.rect.XMax)
				res.rect.YMax = math.Max(res.rect.YMax, cb.rect.YMax)
			}
		}
		if c.pdfGroupBounds == nil {
			c.pdfGroupBounds = make(map[pdfGroupCacheKey]pdfConservativeBounds)
		}
		c.pdfGroupBounds[key] = res
		return res
	}
	key := pdfCompositeKey{path: node.path, text: node.text, image: node.image}
	if cached, ok := c.pdfNodeBounds[key]; ok {
		return cached
	}
	store := func(v pdfConservativeBounds) pdfConservativeBounds {
		if c.pdfNodeBounds == nil {
			c.pdfNodeBounds = make(map[pdfCompositeKey]pdfConservativeBounds)
		}
		c.pdfNodeBounds[key] = v
		return v
	}
	hairlineX := 2 * step * (math.Abs(inverse[0]) + math.Abs(inverse[2]))
	hairlineY := 2 * step * (math.Abs(inverse[1]) + math.Abs(inverse[3]))
	if !finite(hairlineX) || !finite(hairlineY) {
		return store(pdfConservativeBounds{unbounded: true})
	}
	if node.path != nil {
		mark := node.path
		minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
		found := false
		for _, pt := range mark.Path.Points {
			if !finite(pt.X) || !finite(pt.Y) {
				return store(pdfConservativeBounds{unbounded: true})
			}
			minX, minY = math.Min(minX, pt.X), math.Min(minY, pt.Y)
			maxX, maxY = math.Max(maxX, pt.X), math.Max(maxY, pt.Y)
			found = true
		}
		if !found {
			return store(pdfConservativeBounds{empty: true})
		}
		dx, dy := hairlineX, hairlineY
		if mark.Stroke {
			m := mark.StrokeMatrix
			if m == (pdfgo.Matrix{}) {
				m = pdfgo.Identity()
			}
			half := math.Max(mark.Style.LineWidth/2*math.Max(1, mark.Style.MiterLimit), 0)
			dx += half * (math.Abs(m[0]) + math.Abs(m[2]))
			dy += half * (math.Abs(m[1]) + math.Abs(m[3]))
			if !finite(dx) || !finite(dy) {
				return store(pdfConservativeBounds{unbounded: true})
			}
		}
		return store(pdfConservativeBounds{rect: pdfgo.Rectangle{XMin: minX - dx, YMin: minY - dy, XMax: maxX + dx, YMax: maxY + dy}})
	}
	if node.image != nil {
		m := node.image.Matrix
		minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
		for _, pt := range [4]pdfgo.Point{{}, {X: 1}, {X: 1, Y: 1}, {Y: 1}} {
			p := m.Apply(pt)
			if !finite(p.X) || !finite(p.Y) {
				return store(pdfConservativeBounds{unbounded: true})
			}
			minX, minY = math.Min(minX, p.X), math.Min(minY, p.Y)
			maxX, maxY = math.Max(maxX, p.X), math.Max(maxY, p.Y)
		}
		return store(pdfConservativeBounds{rect: pdfgo.Rectangle{XMin: minX - hairlineX, YMin: minY - hairlineY, XMax: maxX + hairlineX, YMax: maxY + hairlineY}})
	}
	if node.text != nil {
		mark := node.text
		if len(mark.Positions) == 0 {
			return store(pdfConservativeBounds{empty: true})
		}
		font := mark.Font
		if font == nil || font.Subtype == "Type3" || !finite(mark.Size) || !finite(mark.HorizontalScale) {
			return store(pdfConservativeBounds{unbounded: true})
		}
		b := font.BoundingBox
		if b == nil {
			b = font.FallbackBoundingBox
		}
		if b == nil || !finite(b.XMin) || !finite(b.YMin) || !finite(b.XMax) || !finite(b.YMax) {
			return store(pdfConservativeBounds{unbounded: true})
		}
		minOX, minOY, maxOX, maxOY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
		for _, pos := range mark.Positions {
			if !finite(pos.X) || !finite(pos.Y) {
				return store(pdfConservativeBounds{unbounded: true})
			}
			minOX, minOY = math.Min(minOX, pos.X), math.Min(minOY, pos.Y)
			maxOX, maxOY = math.Max(maxOX, pos.X), math.Max(maxOY, pos.Y)
		}
		size := math.Abs(mark.Size)
		hscale := math.Abs(mark.HorizontalScale)
		x0 := (math.Min(b.XMin, -500) - 500) * size * hscale / 1000
		x1 := (math.Max(b.XMax, 1000) + 500) * size * hscale / 1000
		y0 := (math.Min(b.YMin, -500) - 500) * size / 1000
		y1 := (math.Max(b.YMax, 1000) + 500) * size / 1000
		lx0, lx1 := minOX+x0, maxOX+x1
		ly0, ly1 := minOY+y0, maxOY+y1
		minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
		for _, pt := range [4]pdfgo.Point{{X: lx0, Y: ly0}, {X: lx1, Y: ly0}, {X: lx1, Y: ly1}, {X: lx0, Y: ly1}} {
			p := mark.Matrix.Apply(pt)
			if !finite(p.X) || !finite(p.Y) {
				return store(pdfConservativeBounds{unbounded: true})
			}
			minX, minY = math.Min(minX, p.X), math.Min(minY, p.Y)
			maxX, maxY = math.Max(maxX, p.X), math.Max(maxY, p.Y)
		}
		dx, dy := hairlineX, hairlineY
		mode := mark.Mode % 4
		if mode == 1 || mode == 2 {
			m := mark.StrokeMatrix
			if m == (pdfgo.Matrix{}) {
				m = pdfgo.Identity()
			}
			half := math.Max(mark.Style.LineWidth/2*math.Max(1, mark.Style.MiterLimit), 0)
			dx += half * (math.Abs(m[0]) + math.Abs(m[2]))
			dy += half * (math.Abs(m[1]) + math.Abs(m[3]))
			if !finite(dx) || !finite(dy) {
				return store(pdfConservativeBounds{unbounded: true})
			}
		}
		return store(pdfConservativeBounds{rect: pdfgo.Rectangle{XMin: minX - dx, YMin: minY - dy, XMax: maxX + dx, YMax: maxY + dy}})
	}
	return store(pdfConservativeBounds{unbounded: true})
}

// decodeImageComponents 依次复用单页指针缓存、同页流引用缓存与跨页共享单飞缓存解码只读图像分量
// 入参: p PDF导入器, img 源图像
// 返回: *pdfgo.ImageComponents 只读颜色分量视图, error 解码或取消错误
func (c *pdfCompositeCache) decodeImageComponents(p *pdfImporter, img *pdfgo.Image) (*pdfgo.ImageComponents, error) {
	if source := c.images[img]; source != nil {
		return source, nil
	}
	allowRef := !p.hasReferenceDocuments()
	var refKey pdfSharedCompKey
	hasRef := allowRef && img != nil && img.Stream != nil && img.Stream.Reference != (pdfgo.Reference{})
	if hasRef {
		refKey = pdfSharedCompKey{
			ref:     img.Stream.Reference,
			w:       img.Width,
			h:       img.Height,
			bpc:     img.BitsPerComponent,
			imgMask: img.ImageMask,
			intent:  img.Intent,
			strict:  img.Warning == nil,
		}
		for _, item := range c.imagesByRef[refKey] {
			if pdfgo.EqualObject(item.img.ColorSpace, img.ColorSpace) && pdfgo.EqualObject(item.img.Decode, img.Decode) && pdfgo.EqualObject(item.img.Mask, img.Mask) && pdfgo.EqualObject(item.img.SoftMask, img.SoftMask) {
				c.images[img] = item.comp
				return item.comp, nil
			}
		}
	}
	var source *pdfgo.ImageComponents
	var err error
	if p.sharedImages != nil && hasRef {
		source, err = p.sharedImages.decodeComponents(p.ctx, img, true)
	} else {
		source, err = img.DecodeComponentsViewContext(p.ctx)
	}
	if err != nil {
		return nil, err
	}
	c.images[img] = source
	if hasRef {
		if c.imagesByRef == nil {
			c.imagesByRef = make(map[pdfSharedCompKey][]pdfCompositeRefImage)
		}
		c.imagesByRef[refKey] = append(c.imagesByRef[refKey], pdfCompositeRefImage{img: img, comp: source})
	}
	return source, nil
}
