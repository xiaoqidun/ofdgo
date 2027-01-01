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
	"crypto/sha256"
	"errors"
	"image"
	"math"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
	"weak"

	"github.com/xiaoqidun/gfxgo"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	"github.com/xiaoqidun/ooxgo"
	"github.com/xiaoqidun/xpsgo"
)

// defaultCacheBytes 定义默认缓存总预算及类别扩展基准
const defaultCacheBytes = 256 << 20

// defaultMaxEntryBytes 定义包内单条目默认最大解压字节数
const defaultMaxEntryBytes = 512 << 20

// glyphOutlineShardCount 定义字形轮廓缓存的分片数量
const glyphOutlineShardCount = 64

// svgCompactGlyphShardCount 定义紧凑SVG字形缓存的分片数量
const svgCompactGlyphShardCount = 64

// ooxFontDigestCacheLimit 定义跨文档OOX字体字节摘要缓存的最大条目数
const ooxFontDigestCacheLimit = 64

// defaultOOXFontOnce与defaultOOXFontCache为无显式Runtime时跨文档复用的默认系统字体缓存
var (
	defaultOOXFontOnce  sync.Once
	defaultOOXFontCache *ooxgo.FontCache
)

// RuntimeOptions 设置共享计算、派生缓存与快照预算，字节预算不限制进程实际分配
// Parallelism为0时使用GOMAXPROCS，MemoryLimit为0时不指定计算预算
// CacheBytes为0时使用256MiB，SnapshotBytes为0时使用缓存预算的一半，负值禁用相应缓存
// MaxEntryBytes为0时单条目解压上限取512MiB，负值不限制单条目解压大小
// AvailableMemory返回可用于新增任务的字节数，同时作为缓存动态上限，需支持并发且不可重入Runtime
type RuntimeOptions struct {
	Parallelism     int
	MemoryLimit     int64
	CacheBytes      int64
	SnapshotBytes   int64
	MaxEntryBytes   int64
	AvailableMemory func() int64
}

// Runtime 协调共享缓存与计算任务，通过NewRuntime创建，可跨阅读器使用，不可复制
// 缓存仅持有存活实例的弱引用，Clear释放派生数据，不关闭输入或取消任务
type Runtime struct {
	options          RuntimeOptions
	snapshotDisabled bool
	pool             *ConversionPool
	activeRenders    atomic.Int32
	mu               sync.Mutex
	used             atomic.Int64
	limit            atomic.Int64
	checked          atomic.Int64
	orderHead        *cacheNode
	orderTail        *cacheNode
	orderLen         int
	sharded          []shardedCacheHook
	ooxFontOnce      sync.Once
	ooxFontCache     atomic.Pointer[ooxgo.FontCache]
	ooxDigestOnce    sync.Once
	ooxFontDigests   atomic.Pointer[ooxFontDigestCache]
}

// shardedCacheHook 保存分片缓存的弱存活检查、单步淘汰与全量清理回调
type shardedCacheHook struct {
	alive func() bool
	evict func(force bool) bool
	clear func()
}

// glyphOutlineEntry 保存单位EM空间字形轮廓、惰性gfxgo路径与Second-Chance访问位
type glyphOutlineEntry struct {
	key        glyphOutlineKey
	path       GeometryPath
	gfxPath    atomic.Pointer[gfxgo.Path]
	gfxEmpty   atomic.Bool
	cost       int
	referenced atomic.Bool
	prev       *glyphOutlineEntry
	next       *glyphOutlineEntry
}

// glyphOutlineShard 保存字形轮廓缓存单个分片的独立锁、哈希表与侵入式双向链表
type glyphOutlineShard struct {
	mu      sync.RWMutex
	entries map[glyphOutlineKey]*glyphOutlineEntry
	head    *glyphOutlineEntry
	tail    *glyphOutlineEntry
	used    int
}

// shardedGlyphOutlineCache 使用64独立分片与原子全局记账缓存单位EM空间字形轮廓
type shardedGlyphOutlineCache struct {
	runtime    *Runtime
	limit      int
	shardLimit int
	evictClock atomic.Uint32
	shards     [glyphOutlineShardCount]glyphOutlineShard
}

// glyphOutlineBatchItem 保存批量写入分片字形轮廓缓存的单条数据
type glyphOutlineBatchItem struct {
	key  glyphOutlineKey
	path GeometryPath
	cost int
}

// svgCompactGlyphCacheEntry 保存紧凑SVG字形缓存条目与Second-Chance访问位
type svgCompactGlyphCacheEntry struct {
	key        svgCompactGlyphKey
	value      svgCompactGlyphEntry
	cost       int
	referenced atomic.Bool
	prev       *svgCompactGlyphCacheEntry
	next       *svgCompactGlyphCacheEntry
}

// svgCompactGlyphShard 保存紧凑SVG字形缓存单个分片的独立锁、哈希表与侵入式双向链表
type svgCompactGlyphShard struct {
	mu      sync.RWMutex
	entries map[svgCompactGlyphKey]*svgCompactGlyphCacheEntry
	head    *svgCompactGlyphCacheEntry
	tail    *svgCompactGlyphCacheEntry
	used    int
}

// shardedSVGCompactGlyphCache 使用64独立分片无全局锁缓存预序列化毫米级SVG字形
type shardedSVGCompactGlyphCache struct {
	runtime    *Runtime
	limit      int
	shardLimit int
	used       atomic.Int64
	evictClock atomic.Uint32
	shards     [svgCompactGlyphShardCount]svgCompactGlyphShard
}

// pngEncoderCacheKey 区分跨Fork渲染器共享的并发安全无损PNG编码器
type pngEncoderCacheKey struct{}

// cacheNodeOwner 为全局淘汰节点提供零闭包弱存活探测与本地淘汰钩子
type cacheNodeOwner interface {
	nodeAlive() bool
	nodeEvict()
}

// cacheNode 保存共享缓存成本、唯一扣减标记、Clock访问位与侵入式全局淘汰链表指针
type cacheNode struct {
	cost       int64
	removed    atomic.Bool
	referenced atomic.Bool
	prev       *cacheNode
	next       *cacheNode
	inOrder    bool
	owner      cacheNodeOwner
}

// renderCacheNode 将全局淘汰节点与弱引用缓存句柄合并为单次堆分配对象，消除双闭包与list.Element装箱
type renderCacheNode[K comparable, V any] struct {
	cacheNode
	cache weak.Pointer[renderCache[K, V]]
	entry weak.Pointer[renderCacheEntry[K, V]]
}

// renderCache 按估算字节数限制派生渲染数据，淘汰不修改源资源
type renderCache[K comparable, V any] struct {
	mu          sync.RWMutex
	runtime     *Runtime
	budget      *imageCacheBudget
	limit, used int
	entries     map[K]*renderCacheEntry[K, V]
	head        *renderCacheEntry[K, V]
	tail        *renderCacheEntry[K, V]
	count       int
	loading     map[K]*renderCacheLoad[V]
}

// renderCacheLoad 合并同一数据的并发加载，不持有已完成任务
type renderCacheLoad[V any] struct {
	done  chan struct{}
	value V
	err   error
}

// renderCacheEntry 保存缓存值、Clock访问位、内存成本及侵入式双向链表指针
type renderCacheEntry[K comparable, V any] struct {
	key        K
	value      V
	cost       int
	node       *cacheNode
	referenced atomic.Bool
	prev       *renderCacheEntry[K, V]
	next       *renderCacheEntry[K, V]
}

// imageBudgetCacheKey 区分跨渲染器共享的图像缓存联合水位控制器
type imageBudgetCacheKey struct{}

// imageEffectCacheKey 区分跨渲染器共享的透明与蒙版图像合成缓存
type imageEffectCacheKey struct{}

// gfxSurfaceCacheKey 区分跨渲染器共享的只读光栅图像Surface缓存
type gfxSurfaceCacheKey struct{}

// imageBudgetMember 为共享图像水位控制器提供单步最冷条目淘汰能力
type imageBudgetMember interface {
	evictOneForGroup() bool
}

// imageCacheBudget 统一协调imageCache、imageEffectCache与gfxSurfaceCache的联合内存水位上限
type imageCacheBudget struct {
	limit   int64
	used    atomic.Int64
	mu      sync.Mutex
	members []imageBudgetMember
	cursor  atomic.Uint32
}

// gfxSurfaceCall 表示按资源路径去重中的共享Surface并发解码任务
type gfxSurfaceCall struct {
	done chan struct{}
	surf *gfxgo.Surface
	err  error
}

// gfxSurfaceCache 管理跨页复用的文档公共与模板图像Surface预算缓存及跨页复现探测
type gfxSurfaceCache struct {
	cache    *renderCache[image.Image, *gfxgo.Surface]
	mu       sync.RWMutex
	seenPath map[string]struct{}
	seenSVG  map[svgImageResourceKey]struct{}
	byPath   map[string]weak.Pointer[gfxgo.Surface]
	inflight map[string]*gfxSurfaceCall
}

// ooxFontDigestKey 按不可变字体切片首地址与字节长度标识并发去重摘要缓存键
type ooxFontDigestKey struct {
	ptr  *byte
	size int
}

// ooxFontDigestEntry 保存字体摘要并持有只读切片头引用以防止底层数组被回收复用
type ooxFontDigestEntry struct {
	raw []byte
	sum [32]byte
}

// ooxFontDigestCall 表示同一不可变字体切片并发计算SHA-256的并发去重状态
type ooxFontDigestCall struct {
	done chan struct{}
	sum  [32]byte
}

// ooxFontDigestCache 提供并发安全且有界的不可变OOX字体SHA-256并发去重缓存，消除重复哈希开销
type ooxFontDigestCache struct {
	runtime  *Runtime
	used     atomic.Int64
	mu       sync.RWMutex
	entries  map[ooxFontDigestKey]ooxFontDigestEntry
	order    []ooxFontDigestKey
	inflight map[ooxFontDigestKey]*ooxFontDigestCall
}

// newOOXFontDigestCache 创建独立的有界OOX字体SHA-256并发去重缓存
// 返回: *ooxFontDigestCache 字体摘要缓存实例
func newOOXFontDigestCache() *ooxFontDigestCache {
	return &ooxFontDigestCache{
		entries:  make(map[ooxFontDigestKey]ooxFontDigestEntry, 16),
		inflight: make(map[ooxFontDigestKey]*ooxFontDigestCall),
	}
}

// newRuntimeOOXFontDigestCache 创建受Runtime缓存策略、禁用语义与内存预算托管的OOX字体摘要缓存
// 入参: runtime 共享运行时策略
// 返回: *ooxFontDigestCache 字体摘要缓存实例
func newRuntimeOOXFontDigestCache(runtime *Runtime) *ooxFontDigestCache {
	cache := &ooxFontDigestCache{
		runtime:  runtime,
		entries:  make(map[ooxFontDigestKey]ooxFontDigestEntry, 16),
		inflight: make(map[ooxFontDigestKey]*ooxFontDigestCall),
	}
	if runtime != nil {
		ref := weak.Make(cache)
		runtime.registerShardedCache(shardedCacheHook{
			alive: func() bool { return ref.Value() != nil },
			evict: func(bool) bool {
				if c := ref.Value(); c != nil {
					return c.evictOldest()
				}
				return false
			},
			clear: func() {
				if c := ref.Value(); c != nil {
					c.clear()
				}
			},
		})
	}
	return cache
}

// NewRuntime 创建共享运行时调度与缓存策略，不启动任务或修改进程全局配置
// 入参: options 并行及内存选项
// 返回: *Runtime 共享运行时策略, error 参数错误
func NewRuntime(options RuntimeOptions) (*Runtime, error) {
	pool, err := NewConversionPool(ConversionPoolOptions{Parallelism: options.Parallelism, MemoryLimit: options.MemoryLimit, AvailableMemory: options.AvailableMemory})
	if err != nil {
		return nil, err
	}
	cacheDisabled := options.CacheBytes < 0
	snapshotDisabled := options.SnapshotBytes < 0 || options.SnapshotBytes == 0 && cacheDisabled
	if options.CacheBytes == 0 {
		options.CacheBytes = defaultCacheBytes
	}
	options.CacheBytes = max(0, options.CacheBytes)
	if options.SnapshotBytes == 0 {
		options.SnapshotBytes = options.CacheBytes / 2
	}
	if cacheDisabled {
		options.SnapshotBytes = max(0, options.SnapshotBytes)
	} else {
		options.SnapshotBytes = max(0, min(options.SnapshotBytes, options.CacheBytes))
	}
	if options.MaxEntryBytes == 0 {
		options.MaxEntryBytes = defaultMaxEntryBytes
	}
	runtime := &Runtime{options: options, snapshotDisabled: snapshotDisabled, pool: pool}
	runtime.limit.Store(options.CacheBytes)
	return runtime, nil
}

// WithRuntime 设置阅读器及派生编辑器共享的运行时策略
// 入参: runtime 共享运行时策略，nil使用默认策略
// 返回: ReaderOption 阅读选项
func WithRuntime(runtime *Runtime) ReaderOption {
	return func(options *readerOptions) { options.runtime = runtime }
}

// newRenderCache 按类别基准分配共享预算，较大总预算同比扩展类别额度
// 入参: runtime 共享运行时策略, baseline 类别基准预算
// 返回: *renderCache 缓存实例
func newRenderCache[K comparable, V any](runtime *Runtime, baseline int) *renderCache[K, V] {
	if runtime == nil {
		return &renderCache[K, V]{limit: baseline}
	}
	limit := min(runtime.options.CacheBytes, int64(int(^uint(0)>>1)-1))
	if baseline > 0 && limit > int64(baseline) {
		share := int64(baseline)
		if limit > defaultCacheBytes {
			scaled := float64(baseline) * (float64(limit) / defaultCacheBytes)
			share = limit
			if scaled < float64(limit) {
				share = int64(scaled)
			}
		}
		limit = min(limit, share)
	}
	return &renderCache[K, V]{runtime: runtime, limit: int(limit)}
}

// sharedBackendCache 获取或初始化指定键名的线程安全共享缓存
// 入参: r 渲染器, key 缓存标识键, limit 容量上限字节数
// 返回: *renderCache[K, V] 共享缓存
func sharedBackendCache[K comparable, V any](r *Renderer, key any, limit int) *renderCache[K, V] {
	r.sharedBackendMu.RLock()
	state, ok := r.sharedBackendStates[key]
	r.sharedBackendMu.RUnlock()
	if ok {
		return state.(*renderCache[K, V])
	}
	r.sharedBackendMu.Lock()
	if state, ok = r.sharedBackendStates[key]; ok {
		r.sharedBackendMu.Unlock()
		return state.(*renderCache[K, V])
	}
	if r.sharedBackendStates == nil {
		r.sharedBackendStates = make(map[any]any)
	}
	cache := newRenderCache[K, V](r.runtime(), limit)
	r.sharedBackendStates[key] = cache
	r.sharedBackendMu.Unlock()
	return cache
}

// rasterCommandCost 按保留容量估算中立指令成本，不含临时后端路径及借用图片
// 入参: command 绘制指令
// 返回: int 字节成本
func rasterCommandCost(command RasterCommand) int {
	cost := 512 + (cap(command.Path)+cap(command.Clip))*56
	if command.Stroke != nil {
		cost += 128 + cap(command.Stroke.Dashes)*8
	}
	if command.Paint.Gradient != nil {
		cost += 256 + cap(command.Paint.Gradient.Stops)*64
		if mesh := command.Paint.Gradient.Mesh; mesh != nil {
			cost += 32 + cap(mesh.Triangles)*240
		}
	}
	return cost
}

// rasterCommandsCost 估算整组指令保留的内存，同一图片实例只计一次
// 入参: commands 绘制指令, limit 缓存预算
// 返回: int 估算字节数，超预算时返回预算加一
func rasterCommandsCost(commands []RasterCommand, limit int) int {
	limit = max(0, limit)
	cost := 0
	var images map[image.Image]bool
	for _, command := range commands {
		part := rasterCommandCost(command)
		if part < 0 || part > limit-cost {
			return limit + 1
		}
		cost += part
		if command.Image == nil {
			continue
		}
		if reflect.ValueOf(command.Image).Kind() == reflect.Pointer {
			if images[command.Image] {
				continue
			}
			if images == nil {
				images = make(map[image.Image]bool)
			}
			images[command.Image] = true
		}
		part = baseimage.StorageCost(unwrapEncodedImage(command.Image), limit-cost)
		if part > limit-cost {
			return limit + 1
		}
		cost += part
	}
	return cost
}

// newShardedGlyphOutlineCache 按共享运行时预算创建64分片单位EM空间字形轮廓缓存
// 入参: runtime 共享运行时策略, baseline 类别基准预算
// 返回: *shardedGlyphOutlineCache 分片字形轮廓缓存
func newShardedGlyphOutlineCache(runtime *Runtime, baseline int) *shardedGlyphOutlineCache {
	limit := baseline
	if runtime != nil {
		lim := min(runtime.options.CacheBytes, int64(int(^uint(0)>>1)-1))
		if baseline > 0 && lim > int64(baseline) {
			share := int64(baseline)
			if lim > defaultCacheBytes {
				scaled := float64(baseline) * (float64(lim) / defaultCacheBytes)
				share = lim
				if scaled < float64(lim) {
					share = int64(scaled)
				}
			}
			lim = min(lim, share)
		}
		limit = int(lim)
	}
	shardLimit := 0
	if limit > 0 {
		shardLimit = max(1, (limit+glyphOutlineShardCount-1)/glyphOutlineShardCount)
	}
	cache := &shardedGlyphOutlineCache{
		runtime:    runtime,
		limit:      limit,
		shardLimit: shardLimit,
	}
	if runtime != nil {
		ref := weak.Make(cache)
		runtime.registerShardedCache(shardedCacheHook{
			alive: func() bool { return ref.Value() != nil },
			evict: func(force bool) bool {
				c := ref.Value()
				if c == nil {
					return false
				}
				return c.evictOne(force)
			},
			clear: func() {
				if c := ref.Value(); c != nil {
					c.clear()
				}
			},
		})
	}
	return cache
}

// glyphOutlineShardIndex 将字形轮廓键散列到64个独立分片之一
// 入参: key 字形轮廓缓存键
// 返回: uint32 分片下标
func glyphOutlineShardIndex(key glyphOutlineKey) uint32 {
	h := uint32(key.glyph)*2654435761 ^ uint32(key.digest[0])<<3 ^ uint32(key.digest[1])<<7
	if key.bold {
		h ^= 0x9e3779b9
	}
	return (h ^ (h >> 16)) & (glyphOutlineShardCount - 1)
}

// newShardedSVGCompactGlyphCache 按共享运行时预算创建64分片无全局锁紧凑SVG字形缓存
// 入参: runtime 共享运行时策略, baseline 类别基准预算
// 返回: *shardedSVGCompactGlyphCache 64分片紧凑SVG字形缓存
func newShardedSVGCompactGlyphCache(runtime *Runtime, baseline int) *shardedSVGCompactGlyphCache {
	limit := baseline
	if runtime != nil {
		lim := min(runtime.options.CacheBytes, int64(int(^uint(0)>>1)-1))
		if baseline > 0 && lim > int64(baseline) {
			share := int64(baseline)
			if lim > defaultCacheBytes {
				scaled := float64(baseline) * (float64(lim) / defaultCacheBytes)
				share = lim
				if scaled < float64(lim) {
					share = int64(scaled)
				}
			}
			lim = min(lim, share)
		}
		limit = int(lim)
	}
	shardLimit := 0
	if limit > 0 {
		shardLimit = min(limit, max(4096, (limit+svgCompactGlyphShardCount-1)/svgCompactGlyphShardCount))
	}
	cache := &shardedSVGCompactGlyphCache{
		runtime:    runtime,
		limit:      limit,
		shardLimit: shardLimit,
	}
	if runtime != nil {
		ref := weak.Make(cache)
		runtime.registerShardedCache(shardedCacheHook{
			alive: func() bool { return ref.Value() != nil },
			evict: func(force bool) bool {
				c := ref.Value()
				if c == nil {
					return false
				}
				return c.evictOne(force)
			},
			clear: func() {
				if c := ref.Value(); c != nil {
					c.clear()
				}
			},
		})
	}
	return cache
}

// svgCompactGlyphShardIndex 将紧凑SVG字形键散列到64个独立分片之一
// 入参: key 紧凑SVG字形缓存键
// 返回: uint32 分片下标
func svgCompactGlyphShardIndex(key svgCompactGlyphKey) uint32 {
	h := uint32(key.glyph)*2654435761 ^ uint32(key.prec)*2246822519 ^ uint32(key.digest[0])<<3 ^ uint32(key.digest[1])<<11
	m := key.a ^ (key.b << 1) ^ (key.c >> 1) ^ (key.d << 3)
	h ^= uint32(m) ^ uint32(m>>32)
	return (h ^ (h >> 16)) & (svgCompactGlyphShardCount - 1)
}

// ConversionPool 返回运行时策略共享的转换调度器
// 返回: *ConversionPool 转换调度器
func (r *Runtime) ConversionPool() *ConversionPool {
	if r == nil {
		return nil
	}
	return r.pool
}

// Acquire 等待一个计算任务及其估算工作集额度，允许超预算任务独占执行
// 调用方必须调用返回的释放函数，重复释放无效，不可持有额度再嵌套申请
// 入参: ctx 等待上下文, memory 估算字节数，零值仅限制并行
// 返回: func() 释放额度, error 参数或取消错误
func (r *Runtime) Acquire(ctx context.Context, memory int64) (func(), error) {
	if memory < 0 {
		return nil, errors.New("invalid task memory")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil || r.pool == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return func() {}, nil
	}
	if err := r.pool.acquire(ctx, true, memory); err != nil {
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(func() { r.pool.release(true, memory) }) }, nil
}

// Clear 释放当前缓存，正在计算的任务完成后仍可写入新缓存
func (r *Runtime) Clear() {
	if r == nil {
		return
	}
	for r.evictOne(true) {
	}
	r.mu.Lock()
	hooks := make([]shardedCacheHook, 0, len(r.sharded))
	kept := r.sharded[:0]
	for _, h := range r.sharded {
		if h.alive != nil && !h.alive() {
			continue
		}
		kept = append(kept, h)
		hooks = append(hooks, h)
	}
	r.sharded = kept
	r.mu.Unlock()
	for _, h := range hooks {
		if h.clear != nil {
			h.clear()
		}
	}
	if fc := r.ooxFontCache.Load(); fc != nil {
		fc.Clear()
	}
	if dc := r.ooxFontDigests.Load(); dc != nil {
		dc.clear()
	}
}

// registerShardedCache 向Runtime登记弱引用分片缓存回调以参与全局预算回收与Clear清理
// 入参: hook 分片缓存回调集合
func (r *Runtime) registerShardedCache(hook shardedCacheHook) {
	if r == nil {
		return
	}
	r.mu.Lock()
	kept := r.sharded[:0]
	for _, h := range r.sharded {
		if h.alive == nil || h.alive() {
			kept = append(kept, h)
		}
	}
	r.sharded = append(kept, hook)
	r.mu.Unlock()
}

// evictShardedOne 从已登记的存活分片缓存中淘汰一条冷条目
// 入参: force 是否跳过热度标记强制淘汰
// 返回: bool 是否成功淘汰条目
func (r *Runtime) evictShardedOne(force bool) bool {
	r.mu.Lock()
	if len(r.sharded) == 0 {
		r.mu.Unlock()
		return false
	}
	hooks := make([]shardedCacheHook, 0, len(r.sharded))
	kept := r.sharded[:0]
	for _, h := range r.sharded {
		if h.alive != nil && !h.alive() {
			continue
		}
		kept = append(kept, h)
		hooks = append(hooks, h)
	}
	r.sharded = kept
	r.mu.Unlock()
	for _, h := range hooks {
		if h.evict != nil && h.evict(force) {
			return true
		}
	}
	return false
}

// CacheUsage 返回当前登记的派生缓存估算字节数，不含任务临时内存
// 返回: int64 缓存成本
func (r *Runtime) CacheUsage() int64 {
	if r == nil {
		return 0
	}
	total := r.used.Load()
	if fc := r.ooxFontCache.Load(); fc != nil {
		total += fc.MemoryBytes()
	}
	return total
}

// ooxDefaultFontCache 返回跨文档并发共享的默认ooxgo系统字体缓存，按需仅初始化一次
// 返回: *ooxgo.FontCache 共享字体缓存
func (r *Runtime) ooxDefaultFontCache() *ooxgo.FontCache {
	if r == nil {
		defaultOOXFontOnce.Do(func() {
			defaultOOXFontCache = ooxgo.NewFontCache(ooxgo.FontOptions{})
		})
		return defaultOOXFontCache
	}
	if fc := r.ooxFontCache.Load(); fc != nil {
		return fc
	}
	r.ooxFontOnce.Do(func() {
		r.ooxFontCache.Store(ooxgo.NewFontCache(ooxgo.FontOptions{}))
	})
	return r.ooxFontCache.Load()
}

// ooxFontDigestCache 返回受Runtime缓存策略与预算托管的字体摘要缓存，Runtime为空时返回独立会话实例避免跨文档滞留
// 返回: *ooxFontDigestCache 字体摘要缓存
func (r *Runtime) ooxFontDigestCache() *ooxFontDigestCache {
	if r == nil {
		return newOOXFontDigestCache()
	}
	if dc := r.ooxFontDigests.Load(); dc != nil {
		return dc
	}
	r.ooxDigestOnce.Do(func() {
		r.ooxFontDigests.Store(newRuntimeOOXFontDigestCache(r))
	})
	return r.ooxFontDigests.Load()
}

// parallelism 返回运行时允许的最大并发计算核数
// 返回: int 并发核数
func (r *Runtime) parallelism() int {
	if r != nil && r.pool != nil {
		return r.pool.Parallelism()
	}
	if r != nil && r.options.Parallelism > 0 {
		return r.options.Parallelism
	}
	return max(1, runtime.GOMAXPROCS(0))
}

// beginRender 递增活跃渲染计数并返回幂等释放闭包
// 返回: func() 渲染结束释放函数
func (r *Runtime) beginRender() func() {
	if r == nil {
		return func() {}
	}
	r.activeRenders.Add(1)
	var done atomic.Bool
	return func() {
		if done.CompareAndSwap(false, true) {
			r.activeRenders.Add(-1)
		}
	}
}

// renderWorkers 按显式配置或当前活跃渲染数动态分配单页光栅并行工作核数
// 入参: explicit 调用方显式指定的工作核数
// 返回: int 建议工作核数
func (r *Runtime) renderWorkers(explicit int) int {
	if explicit > 0 {
		return explicit
	}
	if r == nil {
		return 0
	}
	p := r.parallelism()
	active := max(1, int(r.activeRenders.Load()))
	return max(1, p/active)
}

// snapshotSpillLimit 返回快照缓冲的内存溢出阈值，负值表示禁用内存缓冲并立即落盘
// 返回: int64 溢出阈值字节数
func (r *Runtime) snapshotSpillLimit() int64 {
	if r == nil {
		return editorSnapshotArchiveLimit
	}
	if r.snapshotDisabled {
		return -1
	}
	if r.options.SnapshotBytes > 0 {
		return r.options.SnapshotBytes
	}
	return editorSnapshotArchiveLimit
}

// context 为未指定转换池的操作附加运行时调度器
// 入参: ctx 操作上下文
// 返回: context.Context 计算上下文
func (r *Runtime) context(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil || r.pool == nil || ctx.Value(conversionPoolKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, conversionPoolKey{}, r.pool)
}

// refresh 按当前可用内存节流刷新动态预算并在锁外收缩缓存
func (r *Runtime) refresh() {
	if r.options.AvailableMemory == nil {
		return
	}
	now := time.Now().UnixNano()
	last := r.checked.Load()
	if last != 0 && now-last < int64(250*time.Millisecond) {
		return
	}
	if !r.checked.CompareAndSwap(last, now) {
		return
	}
	limit := min(r.options.CacheBytes, max(0, r.options.AvailableMemory()))
	r.limit.Store(limit)
	r.trim(limit)
}

// reserve 在写入前淘汰旧条目直到满足预算
// 入参: cost 待写入条目的估算字节数
func (r *Runtime) reserve(cost int64) {
	limit := r.limit.Load()
	for r.used.Load()+cost > limit {
		if !r.evictOne(false) {
			return
		}
	}
}

// trim 将全局缓存使用量收缩到上限以内
// 入参: limit 目标缓存上限
func (r *Runtime) trim(limit int64) {
	for r.used.Load() > limit {
		if !r.evictOne(false) {
			return
		}
	}
}

// pushOrderFrontLocked 在持有Runtime锁时将节点插入全局侵入式淘汰链表头部
// 入参: node 待插入节点
func (r *Runtime) pushOrderFrontLocked(node *cacheNode) {
	if node == nil || node.inOrder {
		return
	}
	node.prev = nil
	node.next = r.orderHead
	if r.orderHead != nil {
		r.orderHead.prev = node
	} else {
		r.orderTail = node
	}
	r.orderHead = node
	node.inOrder = true
	r.orderLen++
}

// removeOrderLocked 在持有Runtime锁时将节点从全局侵入式淘汰链表摘除
// 入参: node 待摘除节点
func (r *Runtime) removeOrderLocked(node *cacheNode) {
	if node == nil || !node.inOrder {
		return
	}
	if node.prev != nil {
		node.prev.next = node.next
	} else {
		r.orderHead = node.next
	}
	if node.next != nil {
		node.next.prev = node.prev
	} else {
		r.orderTail = node.prev
	}
	node.prev = nil
	node.next = nil
	node.inOrder = false
	r.orderLen--
}

// moveOrderFrontLocked 在持有Runtime锁时将已在链表中的节点移至头部
// 入参: node 目标节点
func (r *Runtime) moveOrderFrontLocked(node *cacheNode) {
	if node == nil || !node.inOrder || r.orderHead == node {
		return
	}
	r.removeOrderLocked(node)
	r.pushOrderFrontLocked(node)
}

// detachNodes 批量从全局淘汰链表移除已本地删除的节点
// 入参: nodes 待移除节点切片
func (r *Runtime) detachNodes(nodes []*cacheNode) {
	if len(nodes) == 0 {
		return
	}
	r.mu.Lock()
	for _, node := range nodes {
		if node != nil && node.inOrder {
			r.removeOrderLocked(node)
		}
	}
	r.mu.Unlock()
}

// evictOne 按Second-Chance Clock弹出最冷节点并顺带回收失效弱引用僵尸节点，释放运行时锁后执行本地淘汰
// 入参: force 是否跳过热度标记强制弹出队尾节点
// 返回: bool 是否成功弹出节点
func (r *Runtime) evictOne(force bool) bool {
	r.mu.Lock()
	n := r.orderLen
	if n == 0 {
		r.mu.Unlock()
		return r.evictShardedOne(force)
	}
	var victim *cacheNode
	if !force {
		limit := min(64, n)
		for range limit {
			node := r.orderTail
			if node == nil {
				break
			}
			if node.removed.Load() || (node.owner != nil && !node.owner.nodeAlive()) {
				r.removeOrderLocked(node)
				if node.removed.CompareAndSwap(false, true) {
					r.used.Add(-node.cost)
				}
				r.mu.Unlock()
				return true
			}
			if node.referenced.Swap(false) {
				r.moveOrderFrontLocked(node)
				continue
			}
			r.removeOrderLocked(node)
			victim = node
			break
		}
	}
	if victim == nil {
		if node := r.orderTail; node != nil {
			r.removeOrderLocked(node)
			victim = node
		}
	}
	r.mu.Unlock()
	if victim == nil {
		return false
	}
	if victim.removed.CompareAndSwap(false, true) {
		r.used.Add(-victim.cost)
		if victim.owner != nil && victim.owner.nodeAlive() {
			victim.owner.nodeEvict()
		}
	}
	return true
}

// nodeAlive 判断弱引用的缓存实例及对应条目是否仍存活
// 返回: bool 是否存活
func (n *renderCacheNode[K, V]) nodeAlive() bool {
	return n.cache.Value() != nil && n.entry.Value() != nil
}

// nodeEvict 在锁外安全淘汰仍匹配当前节点的本地缓存条目
func (n *renderCacheNode[K, V]) nodeEvict() {
	cache := n.cache.Value()
	if cache == nil {
		return
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	current := n.entry.Value()
	if current == nil {
		return
	}
	if cache.entries[current.key] != current || current.node != &n.cacheNode {
		return
	}
	cache.used -= current.cost
	if cache.budget != nil {
		cache.budget.used.Add(-int64(current.cost))
	}
	cache.unlinkLocal(current)
	delete(cache.entries, current.key)
}

// pushLocalFront 在持有本地锁时将条目插入本地侵入式链表头部
// 入参: entry 待插入条目
func (c *renderCache[K, V]) pushLocalFront(entry *renderCacheEntry[K, V]) {
	entry.prev = nil
	entry.next = c.head
	if c.head != nil {
		c.head.prev = entry
	} else {
		c.tail = entry
	}
	c.head = entry
	c.count++
}

// unlinkLocal 在持有本地锁时将条目从本地侵入式链表摘除
// 入参: entry 待摘除条目
func (c *renderCache[K, V]) unlinkLocal(entry *renderCacheEntry[K, V]) {
	if entry.prev != nil {
		entry.prev.next = entry.next
	} else {
		c.head = entry.next
	}
	if entry.next != nil {
		entry.next.prev = entry.prev
	} else {
		c.tail = entry.prev
	}
	entry.prev = nil
	entry.next = nil
	c.count--
}

// moveLocalFront 在持有本地锁时将条目移至本地链表头部
// 入参: entry 目标条目
func (c *renderCache[K, V]) moveLocalFront(entry *renderCacheEntry[K, V]) {
	if c.head == entry {
		return
	}
	c.unlinkLocal(entry)
	c.pushLocalFront(entry)
}

// evictLocalVictim 在持有写锁时按Second-Chance Clock淘汰本地最冷条目并返回待摘除全局节点
// 返回: *cacheNode 待从全局队列摘除的节点
func (c *renderCache[K, V]) evictLocalVictim() *cacheNode {
	n := c.count
	if n == 0 {
		return nil
	}
	limit := min(64, n)
	for range limit {
		entry := c.tail
		if entry == nil {
			return nil
		}
		if entry.referenced.Swap(false) {
			c.moveLocalFront(entry)
			continue
		}
		return c.removeLocal(entry)
	}
	if entry := c.tail; entry != nil {
		return c.removeLocal(entry)
	}
	return nil
}

// putLocked 在持有本地缓存锁时替换本地条目并按本地预算淘汰
// 入参: key 缓存键, value 缓存值, cost 字节成本
func (c *renderCache[K, V]) putLocked(key K, value V, cost int) {
	if existing := c.entries[key]; existing != nil {
		c.removeLocal(existing)
	}
	if cost <= 0 || cost > c.limit {
		return
	}
	if c.entries == nil {
		c.entries = make(map[K]*renderCacheEntry[K, V])
	}
	for cost > c.limit-c.used && c.count > 0 {
		c.evictLocalVictim()
	}
	entry := &renderCacheEntry[K, V]{key: key, value: value, cost: cost}
	c.pushLocalFront(entry)
	c.entries[key] = entry
	c.used += cost
}

// removeLocal 删除本地条目并在未扣减时归还全局字节计数，需持有本地缓存锁
// 入参: entry 缓存条目
// 返回: *cacheNode 待从全局队列摘除的节点
func (c *renderCache[K, V]) removeLocal(entry *renderCacheEntry[K, V]) *cacheNode {
	c.used -= entry.cost
	if c.budget != nil {
		c.budget.used.Add(-int64(entry.cost))
	}
	c.unlinkLocal(entry)
	delete(c.entries, entry.key)
	if entry.node != nil && entry.node.removed.CompareAndSwap(false, true) {
		c.runtime.used.Add(-entry.node.cost)
		return entry.node
	}
	return nil
}

// attachBudget 将缓存幂等绑定到联合图像内存水位控制器
// 入参: b 联合水位控制器
func (c *renderCache[K, V]) attachBudget(b *imageCacheBudget) {
	if c == nil || b == nil {
		return
	}
	c.mu.Lock()
	if c.budget == b {
		c.mu.Unlock()
		return
	}
	prev := c.budget
	used := int64(c.used)
	c.budget = b
	if prev != nil && used > 0 {
		prev.used.Add(-used)
	}
	if used > 0 {
		b.used.Add(used)
	}
	c.mu.Unlock()
	if prev != nil {
		prev.unregister(c)
	}
	b.register(c)
}

// detachBudget 清空缓存条目并从联合图像水位控制器注销，归还全部本地、联合水位与全局预算计数
func (c *renderCache[K, V]) detachBudget() {
	if c == nil {
		return
	}
	var detached []*cacheNode
	c.mu.Lock()
	for c.tail != nil {
		if node := c.removeLocal(c.tail); node != nil {
			detached = append(detached, node)
		}
	}
	prev := c.budget
	c.budget = nil
	c.mu.Unlock()
	if c.runtime != nil {
		c.runtime.detachNodes(detached)
	}
	if prev != nil {
		prev.unregister(c)
	}
}

// delete 精准移除指定键对应的缓存条目并归还本地、联合水位与全局预算计数
// 入参: key 缓存键
func (c *renderCache[K, V]) delete(key K) {
	if c == nil {
		return
	}
	var node *cacheNode
	c.mu.Lock()
	if existing := c.entries[key]; existing != nil {
		node = c.removeLocal(existing)
	}
	c.mu.Unlock()
	if c.runtime != nil && node != nil {
		c.runtime.detachNodes([]*cacheNode{node})
	}
}

// evictOneForGroup 供联合图像水位控制器按Clock顺序淘汰一条最冷本地条目
// 返回: bool 是否成功淘汰一条条目
func (c *renderCache[K, V]) evictOneForGroup() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	if c.count == 0 {
		c.mu.Unlock()
		return false
	}
	node := c.evictLocalVictim()
	c.mu.Unlock()
	if c.runtime != nil && node != nil {
		c.runtime.detachNodes([]*cacheNode{node})
	}
	return true
}

// clear 释放已有缓存条目并归还共享预算，不取消正在加载的任务
func (c *renderCache[K, V]) clear() {
	if c == nil {
		return
	}
	var detached []*cacheNode
	c.mu.Lock()
	for c.tail != nil {
		if node := c.removeLocal(c.tail); node != nil {
			detached = append(detached, node)
		}
	}
	c.mu.Unlock()
	if c.runtime != nil {
		c.runtime.detachNodes(detached)
	}
}

// get 在共享读锁快路读取缓存并以无锁原子标位记录Clock访问热度
// 入参: key 缓存键
// 返回: V 缓存值, bool 是否命中
func (c *renderCache[K, V]) get(key K) (V, bool) {
	c.mu.RLock()
	if entry := c.entries[key]; entry != nil {
		if !entry.referenced.Load() {
			entry.referenced.Store(true)
		}
		if entry.node != nil && !entry.node.referenced.Load() {
			entry.node.referenced.Store(true)
		}
		value := entry.value
		c.mu.RUnlock()
		return value, true
	}
	c.mu.RUnlock()
	var zero V
	return zero, false
}

// put 缓存预算内的派生数据，超大单项不进入缓存
// 入参: key 缓存键, value 缓存值, cost 字节成本
func (c *renderCache[K, V]) put(key K, value V, cost int) {
	r := c.runtime
	if r != nil {
		r.refresh()
	}
	var detached []*cacheNode
	if cost <= 0 || cost > c.limit || r != nil && int64(cost) > r.limit.Load() {
		c.mu.Lock()
		if existing := c.entries[key]; existing != nil {
			if node := c.removeLocal(existing); node != nil {
				detached = append(detached, node)
			}
		}
		c.mu.Unlock()
		if r != nil {
			r.detachNodes(detached)
		}
		return
	}
	if r != nil {
		r.reserve(int64(cost))
	}
	var added *cacheNode
	c.mu.Lock()
	if existing := c.entries[key]; existing != nil {
		if node := c.removeLocal(existing); node != nil {
			detached = append(detached, node)
		}
	}
	if c.entries == nil {
		c.entries = make(map[K]*renderCacheEntry[K, V])
	}
	for cost > c.limit-c.used && c.count > 0 {
		if node := c.evictLocalVictim(); node != nil {
			detached = append(detached, node)
		}
	}
	entry := &renderCacheEntry[K, V]{key: key, value: value, cost: cost}
	c.pushLocalFront(entry)
	c.entries[key] = entry
	c.used += cost
	budget := c.budget
	if budget != nil {
		budget.used.Add(int64(cost))
	}
	if r != nil {
		rcNode := &renderCacheNode[K, V]{
			cacheNode: cacheNode{cost: int64(cost)},
			cache:     weak.Make(c),
			entry:     weak.Make(entry),
		}
		rcNode.owner = rcNode
		entry.node = &rcNode.cacheNode
		r.used.Add(int64(cost))
		added = &rcNode.cacheNode
	}
	c.mu.Unlock()
	if budget != nil && budget.used.Load() > budget.limit {
		budget.trim()
	}
	if r != nil {
		if len(detached) != 0 || added != nil {
			r.mu.Lock()
			for _, node := range detached {
				if node != nil && node.inOrder {
					r.removeOrderLocked(node)
				}
			}
			if added != nil && !added.removed.Load() {
				r.pushOrderFrontLocked(added)
			}
			r.mu.Unlock()
		}
		if limit := r.limit.Load(); r.used.Load() > limit {
			r.trim(limit)
		}
	}
}

// load 复用缓存并合并并发请求，命中走读锁快路，等待取消不影响正在读取的任务
// 入参: ctx 当前任务上下文, key 缓存键, read 加载数据及其内存成本
// 返回: V 缓存值, error 读取或取消错误
func (c *renderCache[K, V]) load(ctx context.Context, key K, read func() (V, int, error)) (V, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var zero V
	for {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		c.mu.RLock()
		if entry := c.entries[key]; entry != nil {
			if !entry.referenced.Load() {
				entry.referenced.Store(true)
			}
			if entry.node != nil && !entry.node.referenced.Load() {
				entry.node.referenced.Store(true)
			}
			value := entry.value
			c.mu.RUnlock()
			return value, nil
		}
		c.mu.RUnlock()
		c.mu.Lock()
		if entry := c.entries[key]; entry != nil {
			if !entry.referenced.Load() {
				entry.referenced.Store(true)
			}
			if entry.node != nil && !entry.node.referenced.Load() {
				entry.node.referenced.Store(true)
			}
			value := entry.value
			c.mu.Unlock()
			return value, nil
		}
		if pending := c.loading[key]; pending != nil {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return zero, ctx.Err()
			case <-pending.done:
				if errors.Is(pending.err, context.Canceled) || errors.Is(pending.err, context.DeadlineExceeded) {
					continue
				}
				return pending.value, pending.err
			}
		}
		if c.loading == nil {
			c.loading = make(map[K]*renderCacheLoad[V])
		}
		pending := &renderCacheLoad[V]{done: make(chan struct{}), err: errors.New("cache loading interrupted")}
		c.loading[key] = pending
		c.mu.Unlock()
		defer func() {
			c.mu.Lock()
			delete(c.loading, key)
			close(pending.done)
			c.mu.Unlock()
		}()
		value, cost, err := read()
		if err == nil {
			err = ctx.Err()
		}
		pending.value, pending.err = value, err
		if err == nil {
			c.put(key, value, cost)
		}
		return value, err
	}
}

// clearOnPathCaseChange 标记效果图像缓存受包路径大小写兼容模式影响
func (imageEffectCacheKey) clearOnPathCaseChange() {}

// clearOnPathCaseChange 标记光栅图像Surface缓存受包路径大小写兼容模式影响
func (gfxSurfaceCacheKey) clearOnPathCaseChange() {}

// clear 释放共享Surface缓存及已见资源路径与SVG图像键集合
func (c *gfxSurfaceCache) clear() {
	if c == nil {
		return
	}
	c.cache.clear()
	c.mu.Lock()
	c.seenPath = nil
	c.seenSVG = nil
	c.byPath = nil
	c.mu.Unlock()
}

// getByPath 按规范资源路径以读锁快路查询仍在共享Surface缓存中存活的只读Surface
// 入参: resPath 规范化图像资源路径
// 返回: *gfxgo.Surface 共享表面, bool 是否命中
func (c *gfxSurfaceCache) getByPath(resPath string) (*gfxgo.Surface, bool) {
	if c == nil || resPath == "" {
		return nil, false
	}
	c.mu.RLock()
	ptr, ok := c.byPath[resPath]
	c.mu.RUnlock()
	if !ok {
		return nil, false
	}
	if surf := ptr.Value(); surf != nil {
		return surf, true
	}
	c.mu.Lock()
	if cur, exists := c.byPath[resPath]; exists && cur.Value() == nil {
		delete(c.byPath, resPath)
	}
	c.mu.Unlock()
	return nil, false
}

// loadShared 按规范资源路径并发合并同一图像的Surface解码与缓存写入，命中走读锁快路
// 入参: ctx 取消上下文, resPath 规范化图像资源路径, rawKey 源图像指针键, loader 表面构建回调
// 返回: *gfxgo.Surface 共享只读表面, error 解码或取消错误
func (c *gfxSurfaceCache) loadShared(ctx context.Context, resPath string, rawKey image.Image, loader func() (*gfxgo.Surface, int, error)) (*gfxgo.Surface, error) {
	if c == nil || c.cache == nil {
		surf, _, err := loader()
		return surf, err
	}
	if resPath == "" {
		return c.cache.load(ctx, rawKey, loader)
	}
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		c.mu.RLock()
		ptr, ok := c.byPath[resPath]
		c.mu.RUnlock()
		if ok {
			if surf := ptr.Value(); surf != nil {
				return surf, nil
			}
		}
		c.mu.Lock()
		if ptr, ok := c.byPath[resPath]; ok {
			if surf := ptr.Value(); surf != nil {
				c.mu.Unlock()
				return surf, nil
			}
			delete(c.byPath, resPath)
		}
		if call, waiting := c.inflight[resPath]; waiting {
			c.mu.Unlock()
			if ctx == nil {
				<-call.done
			} else {
				select {
				case <-call.done:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			if call.err == nil && call.surf != nil {
				return call.surf, nil
			}
			if ctx != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if call.err != nil && !errors.Is(call.err, context.Canceled) && !errors.Is(call.err, context.DeadlineExceeded) {
				return nil, call.err
			}
			continue
		}
		call := &gfxSurfaceCall{done: make(chan struct{}), err: errors.New("surface loading interrupted")}
		if c.inflight == nil {
			c.inflight = make(map[string]*gfxSurfaceCall, 8)
		}
		c.inflight[resPath] = call
		c.mu.Unlock()
		var surf *gfxgo.Surface
		var err error
		completed := false
		defer func() {
			c.mu.Lock()
			if completed {
				if err == nil && surf != nil {
					if c.byPath == nil {
						c.byPath = make(map[string]weak.Pointer[gfxgo.Surface], 16)
					}
					if len(c.byPath) >= 1024 {
						clear(c.byPath)
					}
					c.byPath[resPath] = weak.Make(surf)
				}
				call.surf = surf
				call.err = err
			}
			delete(c.inflight, resPath)
			close(call.done)
			c.mu.Unlock()
		}()
		surf, err = c.cache.load(ctx, rawKey, loader)
		completed = true
		return surf, err
	}
}

// maxItemBytes 返回允许长期驻留跨页Surface缓存的单张图像字节上限
// 返回: int 单张上限字节数
func (c *gfxSurfaceCache) maxItemBytes() int {
	if c == nil || c.cache == nil {
		return 0
	}
	return c.cache.limit / 2
}

// isSeen 判断文档图像资源路径是否已被记录过，用于在批导出模式下识别跨页复用图
// 入参: resPath 规范化图像资源路径
// 返回: bool 是否曾被访问
func (c *gfxSurfaceCache) isSeen(resPath string) bool {
	if c == nil || resPath == "" {
		return false
	}
	c.mu.RLock()
	_, ok := c.seenPath[resPath]
	c.mu.RUnlock()
	return ok
}

// markAndCheckShared 记录文档图像资源路径并在第二次及以上跨页复现时返回true，已见路径走读锁快路
// 入参: resPath 规范化图像资源路径
// 返回: bool 是否已被跨页复用
func (c *gfxSurfaceCache) markAndCheckShared(resPath string) bool {
	if c == nil || resPath == "" {
		return false
	}
	c.mu.RLock()
	_, seen := c.seenPath[resPath]
	c.mu.RUnlock()
	if seen {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seenPath == nil {
		c.seenPath = make(map[string]struct{})
	}
	if _, ok := c.seenPath[resPath]; ok {
		return true
	}
	if len(c.seenPath) >= 1024 {
		clear(c.seenPath)
	}
	c.seenPath[resPath] = struct{}{}
	if cut := strings.IndexByte(resPath, '\x00'); cut > 0 {
		basePath := resPath[:cut]
		if _, exists := c.seenPath[basePath]; !exists && len(c.seenPath) < 1024 {
			c.seenPath[basePath] = struct{}{}
		}
	}
	return false
}

// markAndCheckSharedSVGKey 记录SVG编码图像键并在第二次及以上出现时返回true，已见键走读锁快路
// 入参: key SVG图像编码缓存键
// 返回: bool 是否已二次复现
func (c *gfxSurfaceCache) markAndCheckSharedSVGKey(key svgImageResourceKey) bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	_, seen := c.seenSVG[key]
	c.mu.RUnlock()
	if seen {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seenSVG == nil {
		c.seenSVG = make(map[svgImageResourceKey]struct{})
	}
	if _, ok := c.seenSVG[key]; ok {
		return true
	}
	if len(c.seenSVG) >= 1024 {
		clear(c.seenSVG)
	}
	c.seenSVG[key] = struct{}{}
	return false
}

// pushFront 将紧凑SVG字形条目插入侵入式双向链表头部
// 入参: e 待插入条目
func (s *svgCompactGlyphShard) pushFront(e *svgCompactGlyphCacheEntry) {
	e.prev = nil
	e.next = s.head
	if s.head != nil {
		s.head.prev = e
	} else {
		s.tail = e
	}
	s.head = e
}

// moveToFront 将紧凑SVG字形条目移至侵入式双向链表头部
// 入参: e 待移动条目
func (s *svgCompactGlyphShard) moveToFront(e *svgCompactGlyphCacheEntry) {
	if s.head == e {
		return
	}
	if e.prev != nil {
		e.prev.next = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		s.tail = e.prev
	}
	e.prev = nil
	e.next = s.head
	if s.head != nil {
		s.head.prev = e
	} else {
		s.tail = e
	}
	s.head = e
}

// remove 从紧凑SVG字形分片移除条目并扣减分片占用字节
// 入参: e 待移除条目
// 返回: int 释放的字节数
func (s *svgCompactGlyphShard) remove(e *svgCompactGlyphCacheEntry) int {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		s.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		s.tail = e.prev
	}
	e.prev = nil
	e.next = nil
	delete(s.entries, e.key)
	s.used -= e.cost
	return e.cost
}

// evictVictimLocked 在持有分片写锁时按Second-Chance Clock淘汰最冷紧凑SVG字形条目
// 入参: force 是否跳过热度标记强制淘汰
// 返回: int 释放的字节数
func (s *svgCompactGlyphShard) evictVictimLocked(force bool) int {
	if s.tail == nil {
		return 0
	}
	if !force {
		limit := min(64, len(s.entries))
		for range limit {
			e := s.tail
			if e == nil {
				return 0
			}
			if e.referenced.Swap(false) {
				s.moveToFront(e)
				continue
			}
			return s.remove(e)
		}
	}
	if s.tail != nil {
		return s.remove(s.tail)
	}
	return 0
}

// get 在对应分片读锁下查询紧凑SVG字形条目并无锁标记热度
// 入参: key 紧凑SVG字形缓存键
// 返回: svgCompactGlyphEntry 缓存条目, bool 是否命中
func (c *shardedSVGCompactGlyphCache) get(key svgCompactGlyphKey) (svgCompactGlyphEntry, bool) {
	if c == nil || c.limit <= 0 {
		return svgCompactGlyphEntry{}, false
	}
	s := &c.shards[svgCompactGlyphShardIndex(key)]
	s.mu.RLock()
	e := s.entries[key]
	if e != nil {
		if !e.referenced.Load() {
			e.referenced.Store(true)
		}
		val := e.value
		s.mu.RUnlock()
		return val, true
	}
	s.mu.RUnlock()
	return svgCompactGlyphEntry{}, false
}

// put 写入单条紧凑SVG字形条目并原子计入Runtime字节使用量，按分片与全局预算触发回收
// 入参: key 缓存键, value 缓存值, cost 估算字节成本
func (c *shardedSVGCompactGlyphCache) put(key svgCompactGlyphKey, value svgCompactGlyphEntry, cost int) {
	if c == nil {
		return
	}
	r := c.runtime
	if r != nil {
		r.refresh()
	}
	if cost <= 0 || c.limit <= 0 || cost > c.shardLimit || r != nil && int64(cost) > r.limit.Load() {
		return
	}
	s := &c.shards[svgCompactGlyphShardIndex(key)]
	var delta int64
	s.mu.Lock()
	if existing := s.entries[key]; existing != nil {
		existing.referenced.Store(true)
		s.mu.Unlock()
		return
	}
	if s.entries == nil {
		s.entries = make(map[svgCompactGlyphKey]*svgCompactGlyphCacheEntry, 16)
	}
	for cost > c.shardLimit-s.used && s.tail != nil {
		delta -= int64(s.evictVictimLocked(false))
	}
	entry := &svgCompactGlyphCacheEntry{key: key, value: value, cost: cost}
	s.pushFront(entry)
	s.entries[key] = entry
	s.used += cost
	delta += int64(cost)
	s.mu.Unlock()
	if delta != 0 {
		total := c.used.Add(delta)
		if r != nil {
			r.used.Add(delta)
		}
		for total > int64(c.limit) {
			if !c.evictOne(false) {
				break
			}
			total = c.used.Load()
		}
		if r != nil {
			if limit := r.limit.Load(); r.used.Load() > limit {
				r.trim(limit)
			}
		}
	}
}

// evictOne 轮询64分片淘汰一条最冷紧凑SVG字形条目并原子归还Runtime字节使用量
// 入参: force 是否强制淘汰
// 返回: bool 是否成功淘汰
func (c *shardedSVGCompactGlyphCache) evictOne(force bool) bool {
	if c == nil {
		return false
	}
	start := c.evictClock.Add(1) - 1
	for i := range uint32(svgCompactGlyphShardCount) {
		s := &c.shards[(start+i)&(svgCompactGlyphShardCount-1)]
		s.mu.Lock()
		freed := s.evictVictimLocked(force)
		s.mu.Unlock()
		if freed > 0 {
			c.used.Add(-int64(freed))
			if c.runtime != nil {
				c.runtime.used.Add(-int64(freed))
			}
			return true
		}
	}
	return false
}

// clear 释放所有分片紧凑SVG字形条目并原子归还Runtime字节计数
func (c *shardedSVGCompactGlyphCache) clear() {
	if c == nil {
		return
	}
	var freed int64
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		freed += int64(s.used)
		s.entries = nil
		s.head = nil
		s.tail = nil
		s.used = 0
		s.mu.Unlock()
	}
	if freed > 0 {
		c.used.Add(-freed)
		if c.runtime != nil {
			c.runtime.used.Add(-freed)
		}
	}
}

// pushFront 将条目插入侵入式双向链表头部
// 入参: e 待插入条目
func (s *glyphOutlineShard) pushFront(e *glyphOutlineEntry) {
	e.prev = nil
	e.next = s.head
	if s.head != nil {
		s.head.prev = e
	} else {
		s.tail = e
	}
	s.head = e
}

// moveToFront 将已有条目移至侵入式双向链表头部
// 入参: e 待移动条目
func (s *glyphOutlineShard) moveToFront(e *glyphOutlineEntry) {
	if s.head == e {
		return
	}
	if e.prev != nil {
		e.prev.next = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		s.tail = e.prev
	}
	e.prev = nil
	e.next = s.head
	if s.head != nil {
		s.head.prev = e
	} else {
		s.tail = e
	}
	s.head = e
}

// remove 从分片哈希表与侵入式链表移除条目并扣减分片占用字节
// 入参: e 待移除条目
// 返回: int 释放的字节数
func (s *glyphOutlineShard) remove(e *glyphOutlineEntry) int {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		s.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		s.tail = e.prev
	}
	e.prev = nil
	e.next = nil
	delete(s.entries, e.key)
	s.used -= e.cost
	return e.cost
}

// evictVictimLocked 在持有分片写锁时按Second-Chance Clock淘汰最冷条目
// 入参: force 是否跳过热度标记强制淘汰
// 返回: int 释放的字节数，无条目返回0
func (s *glyphOutlineShard) evictVictimLocked(force bool) int {
	if s.tail == nil {
		return 0
	}
	if !force {
		limit := min(64, len(s.entries))
		for range limit {
			e := s.tail
			if e == nil {
				return 0
			}
			if e.referenced.Swap(false) {
				s.moveToFront(e)
				continue
			}
			return s.remove(e)
		}
	}
	if s.tail != nil {
		return s.remove(s.tail)
	}
	return 0
}

// gfxOutline 惰性转换并原子缓存单位EM空间闭合gfxgo.Path供光栅路径零拷贝复用
// 返回: gfxgo.Path 闭合EM路径, bool 是否非空有效
func (e *glyphOutlineEntry) gfxOutline() (gfxgo.Path, bool) {
	if e == nil || len(e.path) == 0 {
		return gfxgo.Path{}, false
	}
	if p := e.gfxPath.Load(); p != nil {
		return *p, !p.Empty()
	}
	if e.gfxEmpty.Load() {
		return gfxgo.Path{}, false
	}
	p, err := geometryPathToGfxPath(nil, geometryClose(e.path))
	if err != nil || p.Empty() {
		e.gfxEmpty.Store(true)
		return gfxgo.Path{}, false
	}
	stored := new(gfxgo.Path)
	*stored = p
	if e.gfxPath.CompareAndSwap(nil, stored) {
		return *stored, true
	}
	if existing := e.gfxPath.Load(); existing != nil {
		return *existing, !existing.Empty()
	}
	return *stored, true
}

// get 在对应分片读锁下查询单位EM空间字形轮廓并无锁标记热度
// 入参: key 字形轮廓缓存键
// 返回: GeometryPath 只读EM轮廓, bool 是否命中
func (c *shardedGlyphOutlineCache) get(key glyphOutlineKey) (GeometryPath, bool) {
	if c == nil || c.limit <= 0 {
		return nil, false
	}
	s := &c.shards[glyphOutlineShardIndex(key)]
	s.mu.RLock()
	e := s.entries[key]
	if e != nil {
		if !e.referenced.Load() {
			e.referenced.Store(true)
		}
		path := e.path
		s.mu.RUnlock()
		return path, true
	}
	s.mu.RUnlock()
	return nil, false
}

// getEntry 在对应分片读锁下查询完整字形轮廓缓存条目并无锁标记热度
// 入参: key 字形轮廓缓存键
// 返回: *glyphOutlineEntry 缓存条目指针, bool 是否命中
func (c *shardedGlyphOutlineCache) getEntry(key glyphOutlineKey) (*glyphOutlineEntry, bool) {
	if c == nil || c.limit <= 0 {
		return nil, false
	}
	s := &c.shards[glyphOutlineShardIndex(key)]
	s.mu.RLock()
	e := s.entries[key]
	if e != nil {
		if !e.referenced.Load() {
			e.referenced.Store(true)
		}
		s.mu.RUnlock()
		return e, true
	}
	s.mu.RUnlock()
	return nil, false
}

// put 写入单条EM字形轮廓并原子计入Runtime字节使用量，仅超全局预算时触发回收
// 入参: key 字形轮廓键, path 只读EM轮廓, cost 估算字节数
// 返回: *glyphOutlineEntry 生效条目指针
func (c *shardedGlyphOutlineCache) put(key glyphOutlineKey, path GeometryPath, cost int) *glyphOutlineEntry {
	if c == nil {
		return &glyphOutlineEntry{key: key, path: path, cost: cost}
	}
	r := c.runtime
	if r != nil {
		r.refresh()
	}
	if cost <= 0 || c.limit <= 0 || cost > c.shardLimit || r != nil && int64(cost) > r.limit.Load() {
		return &glyphOutlineEntry{key: key, path: path, cost: cost}
	}
	s := &c.shards[glyphOutlineShardIndex(key)]
	var delta int64
	s.mu.Lock()
	if existing := s.entries[key]; existing != nil {
		existing.referenced.Store(true)
		s.mu.Unlock()
		return existing
	}
	if s.entries == nil {
		s.entries = make(map[glyphOutlineKey]*glyphOutlineEntry, 16)
	}
	for cost > c.shardLimit-s.used && s.tail != nil {
		delta -= int64(s.evictVictimLocked(false))
	}
	entry := &glyphOutlineEntry{key: key, path: path, cost: cost}
	s.pushFront(entry)
	s.entries[key] = entry
	s.used += cost
	delta += int64(cost)
	s.mu.Unlock()
	if r != nil && delta != 0 {
		total := r.used.Add(delta)
		if limit := r.limit.Load(); total > limit {
			r.trim(limit)
		}
	}
	return entry
}

// putBatch 批量写入未命中的EM字形轮廓，降低全局预算刷新与原子计数争用
// 入参: items 待写入条目切片
func (c *shardedGlyphOutlineCache) putBatch(items []glyphOutlineBatchItem) {
	if c == nil || c.limit <= 0 || len(items) == 0 {
		return
	}
	r := c.runtime
	var rtLimit int64
	if r != nil {
		r.refresh()
		rtLimit = r.limit.Load()
	}
	var totalDelta int64
	for _, item := range items {
		if item.cost <= 0 || item.cost > c.shardLimit || (r != nil && int64(item.cost) > rtLimit) {
			continue
		}
		s := &c.shards[glyphOutlineShardIndex(item.key)]
		s.mu.Lock()
		if existing := s.entries[item.key]; existing != nil {
			existing.referenced.Store(true)
			s.mu.Unlock()
			continue
		}
		if s.entries == nil {
			s.entries = make(map[glyphOutlineKey]*glyphOutlineEntry, 16)
		}
		for item.cost > c.shardLimit-s.used && s.tail != nil {
			totalDelta -= int64(s.evictVictimLocked(false))
		}
		entry := &glyphOutlineEntry{key: item.key, path: item.path, cost: item.cost}
		s.pushFront(entry)
		s.entries[item.key] = entry
		s.used += item.cost
		totalDelta += int64(item.cost)
		s.mu.Unlock()
	}
	if r != nil && totalDelta != 0 {
		total := r.used.Add(totalDelta)
		if limit := r.limit.Load(); total > limit {
			r.trim(limit)
		}
	}
}

// evictOne 轮询64分片淘汰一条最冷字形轮廓条目并原子归还Runtime字节使用量
// 入参: force 是否强制淘汰
// 返回: bool 是否成功淘汰
func (c *shardedGlyphOutlineCache) evictOne(force bool) bool {
	if c == nil {
		return false
	}
	start := c.evictClock.Add(1) - 1
	for i := range uint32(glyphOutlineShardCount) {
		s := &c.shards[(start+i)&(glyphOutlineShardCount-1)]
		s.mu.Lock()
		freed := s.evictVictimLocked(force)
		s.mu.Unlock()
		if freed > 0 {
			if c.runtime != nil {
				c.runtime.used.Add(-int64(freed))
			}
			return true
		}
	}
	return false
}

// clear 释放所有分片条目并原子归还Runtime字节计数
func (c *shardedGlyphOutlineCache) clear() {
	if c == nil {
		return
	}
	var freed int64
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		freed += int64(s.used)
		s.entries = nil
		s.head = nil
		s.tail = nil
		s.used = 0
		s.mu.Unlock()
	}
	if c.runtime != nil && freed > 0 {
		c.runtime.used.Add(-freed)
	}
}

// register 将缓存成员幂等注册到联合图像水位控制器
// 入参: member 缓存成员
func (b *imageCacheBudget) register(member imageBudgetMember) {
	if b == nil || member == nil {
		return
	}
	b.mu.Lock()
	for _, existing := range b.members {
		if existing == member {
			b.mu.Unlock()
			return
		}
	}
	b.members = append(b.members, member)
	b.mu.Unlock()
}

// unregister 将指定缓存成员从联合图像水位控制器移除并置零末尾槽位
// 入参: member 待注销缓存成员
func (b *imageCacheBudget) unregister(member imageBudgetMember) {
	if b == nil || member == nil {
		return
	}
	b.mu.Lock()
	for i, existing := range b.members {
		if existing == member {
			last := len(b.members) - 1
			b.members[i] = b.members[last]
			b.members[last] = nil
			b.members = b.members[:last]
			break
		}
	}
	b.mu.Unlock()
}

// trim 轮询淘汰联合水位控制器下各缓存最冷条目直至总占用回到水位以内
func (b *imageCacheBudget) trim() {
	if b == nil || b.limit <= 0 {
		return
	}
	for b.used.Load() > b.limit {
		b.mu.Lock()
		n := len(b.members)
		if n == 0 {
			b.mu.Unlock()
			return
		}
		var snap [4]imageBudgetMember
		members := snap[:0]
		if n > len(snap) {
			members = make([]imageBudgetMember, 0, n)
		}
		members = append(members, b.members...)
		b.mu.Unlock()
		start := int(b.cursor.Add(1)-1) % len(members)
		evicted := false
		for i := range members {
			if members[(start+i)%len(members)].evictOneForGroup() {
				evicted = true
				break
			}
		}
		if !evicted {
			return
		}
	}
}

// imageBudget 获取跨渲染器共享的图像缓存联合水位控制器并同步绑定imageCache
// 返回: *imageCacheBudget 联合水位控制器
func (r *Renderer) imageBudget() *imageCacheBudget {
	if r == nil {
		return nil
	}
	r.sharedBackendMu.RLock()
	state, ok := r.sharedBackendStates[imageBudgetCacheKey{}]
	r.sharedBackendMu.RUnlock()
	if ok {
		b := state.(*imageCacheBudget)
		if r.imageCache != nil {
			r.imageCache.attachBudget(b)
		}
		return b
	}
	r.sharedBackendMu.Lock()
	if state, ok = r.sharedBackendStates[imageBudgetCacheKey{}]; ok {
		r.sharedBackendMu.Unlock()
		b := state.(*imageCacheBudget)
		if r.imageCache != nil {
			r.imageCache.attachBudget(b)
		}
		return b
	}
	if r.sharedBackendStates == nil {
		r.sharedBackendStates = make(map[any]any)
	}
	probe := newRenderCache[struct{}, struct{}](r.runtime(), imageCacheLimit)
	b := &imageCacheBudget{limit: int64(probe.limit)}
	r.sharedBackendStates[imageBudgetCacheKey{}] = b
	r.sharedBackendMu.Unlock()
	if r.imageCache != nil {
		r.imageCache.attachBudget(b)
	}
	return b
}

// imageEffectCache 获取跨渲染器共享的透明与蒙版图像合成缓存，纳入统一图像内存水位
// 返回: *renderCache[imageEffectKey, image.Image] 效果图像缓存
func (r *Renderer) imageEffectCache() *renderCache[imageEffectKey, image.Image] {
	cache := sharedBackendCache[imageEffectKey, image.Image](r, imageEffectCacheKey{}, 32<<20)
	if budget := r.imageBudget(); budget != nil {
		cache.attachBudget(budget)
	}
	return cache
}

// gfxSurfaceCache 获取跨渲染器共享的只读光栅图像Surface缓存，纳入统一图像内存水位
// 返回: *gfxSurfaceCache 图像Surface预算缓存
func (r *Renderer) gfxSurfaceCache() *gfxSurfaceCache {
	if r == nil {
		return nil
	}
	r.sharedBackendMu.RLock()
	state, ok := r.sharedBackendStates[gfxSurfaceCacheKey{}]
	r.sharedBackendMu.RUnlock()
	if ok {
		return state.(*gfxSurfaceCache)
	}
	budget := r.imageBudget()
	r.sharedBackendMu.Lock()
	if state, ok = r.sharedBackendStates[gfxSurfaceCacheKey{}]; ok {
		r.sharedBackendMu.Unlock()
		return state.(*gfxSurfaceCache)
	}
	if r.sharedBackendStates == nil {
		r.sharedBackendStates = make(map[any]any)
	}
	surfCache := newRenderCache[image.Image, *gfxgo.Surface](r.runtime(), 64<<20)
	if budget != nil {
		surfCache.attachBudget(budget)
	}
	cache := &gfxSurfaceCache{cache: surfCache}
	r.sharedBackendStates[gfxSurfaceCacheKey{}] = cache
	r.sharedBackendMu.Unlock()
	return cache
}

// sharedPNGEncoder 获取或按需创建跨Fork共享的并发安全无损PNG编码器
// 返回: *gfxgo.PNGEncoder 并发安全PNG编码器
func (r *Renderer) sharedPNGEncoder() *gfxgo.PNGEncoder {
	if r == nil {
		return nil
	}
	r.sharedBackendMu.RLock()
	if r.pngEncoder != nil {
		enc := r.pngEncoder
		r.sharedBackendMu.RUnlock()
		return enc
	}
	r.sharedBackendMu.RUnlock()
	r.sharedBackendMu.Lock()
	if r.pngEncoder != nil {
		enc := r.pngEncoder
		r.sharedBackendMu.Unlock()
		return enc
	}
	if state, ok := r.sharedBackendStates[pngEncoderCacheKey{}]; ok {
		enc := state.(*gfxgo.PNGEncoder)
		r.pngEncoder = enc
		r.sharedBackendMu.Unlock()
		return enc
	}
	if r.sharedBackendStates == nil {
		r.sharedBackendStates = make(map[any]any)
	}
	enc := gfxgo.NewPNGEncoder()
	r.sharedBackendStates[pngEncoderCacheKey{}] = enc
	r.pngEncoder = enc
	r.sharedBackendMu.Unlock()
	return enc
}

// forkSharedState 将默认后端的线程安全共享缓存传递给Fork子渲染器
// 入参: src 源渲染器, dst 目标子渲染器
func (DefaultBackend) forkSharedState(src, dst *Renderer) {
	svgRes := src.svgImageResources()
	svgIdx := src.svgImageIndex()
	svgTpl := src.svgTemplateFragments()
	svgGlyphs := src.svgCompactGlyphs()
	searchTpl := src.searchTemplatePrechecks()
	imgBudget := src.imageBudget()
	imgEff := src.imageEffectCache()
	gfxSurf := src.gfxSurfaceCache()
	gfxPat := src.gfxSharedPatterns()
	pngEnc := src.sharedPNGEncoder()
	var stampState *stampContentState
	var svgStamp *renderCache[svgStampKey, *svgStampFragment]
	if isDefaultStampBackends(src.backends) {
		stampState = src.stampContentState()
		svgStamp = src.svgStampFragments()
	}
	dst.sharedBackendMu.Lock()
	if dst.sharedBackendStates == nil {
		dst.sharedBackendStates = make(map[any]any)
	}
	dst.sharedBackendStates[svgResourceCacheKey{}] = svgRes
	dst.sharedBackendStates[svgImageIndexCacheKey{}] = svgIdx
	dst.sharedBackendStates[svgTemplateCacheKey{}] = svgTpl
	dst.sharedBackendStates[svgCompactGlyphCacheKey{}] = svgGlyphs
	dst.sharedBackendStates[searchTemplateCacheKey{}] = searchTpl
	dst.sharedBackendStates[imageBudgetCacheKey{}] = imgBudget
	dst.sharedBackendStates[imageEffectCacheKey{}] = imgEff
	dst.sharedBackendStates[gfxSurfaceCacheKey{}] = gfxSurf
	dst.sharedBackendStates[gfxSharedPatternCacheKey{}] = gfxPat
	dst.sharedBackendStates[pngEncoderCacheKey{}] = pngEnc
	dst.pngEncoder = pngEnc
	if stampState != nil {
		dst.sharedBackendStates[stampContentStateKey{}] = stampState
		dst.sharedBackendStates[svgStampCacheKey{}] = svgStamp
	}
	dst.sharedBackendMu.Unlock()
	if dst.imageCache != nil && imgBudget != nil {
		dst.imageCache.attachBudget(imgBudget)
	}
}

// pdfMaxStreamBytes 返回透传至pdfgo的流最大解压字节上限，负值表示不限制，nil运行时回退默认策略
// 返回: int64 PDF单流最大解压字节数
func (r *Runtime) pdfMaxStreamBytes() int64 {
	if r == nil {
		return 0
	}
	return r.options.MaxEntryBytes
}

// applyXPSLimits 将运行时的单条目解压字节上限透传至xpsgo资源限制，负值映射为最大正整数以解除单部件限制
// 入参: limits 待更新的XPS资源限制指针
func (r *Runtime) applyXPSLimits(limits *xpsgo.Limits) {
	if r == nil || limits == nil {
		return
	}
	limit := r.options.MaxEntryBytes
	if limit < 0 {
		limits.MaxPartBytes = math.MaxInt64
		limits.MaxPackageBytes = math.MaxInt64
		limits.MaxMetadataBytes = math.MaxInt64
		return
	}
	if limit > 0 {
		limits.MaxPartBytes = limit
		if limits.MaxPackageBytes > 0 && limits.MaxPackageBytes < limit {
			limits.MaxPackageBytes = limit
		}
		if limit > defaultMaxEntryBytes && limits.MaxMetadataBytes > 0 && limits.MaxMetadataBytes < limit {
			limits.MaxMetadataBytes = limit
		}
	}
}

// sum 并发去重计算并按Runtime策略与预算缓存不可变字体字节切片的SHA-256摘要
// 入参: data 只读不可变字体字节切片
// 返回: [32]byte SHA-256摘要
func (c *ooxFontDigestCache) sum(data []byte) [32]byte {
	if len(data) == 0 {
		return [32]byte{}
	}
	if c == nil {
		return sha256.Sum256(data)
	}
	r := c.runtime
	cost := int64(len(data)) + 128
	storeAllowed := true
	if r != nil {
		r.refresh()
		limit := r.limit.Load()
		storeAllowed = limit > 0 && cost <= limit
	}
	key := ooxFontDigestKey{ptr: unsafe.SliceData(data), size: len(data)}
	c.mu.RLock()
	if entry, ok := c.entries[key]; ok {
		c.mu.RUnlock()
		return entry.sum
	}
	c.mu.RUnlock()
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok {
		c.mu.Unlock()
		return entry.sum
	}
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		<-call.done
		return call.sum
	}
	call := &ooxFontDigestCall{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()
	sum := sha256.Sum256(data)
	call.sum = sum
	if storeAllowed && r != nil {
		r.reserve(cost)
	}
	var total, limit int64
	updated := false
	c.mu.Lock()
	delete(c.inflight, key)
	canStore := storeAllowed
	if r != nil {
		limit = r.limit.Load()
		canStore = limit > 0 && cost <= limit
	}
	if canStore {
		if _, exists := c.entries[key]; !exists {
			var delta int64
			if len(c.order) >= ooxFontDigestCacheLimit {
				oldest := c.order[0]
				copy(c.order, c.order[1:])
				c.order[len(c.order)-1] = ooxFontDigestKey{}
				c.order = c.order[:len(c.order)-1]
				if evicted, ok := c.entries[oldest]; ok {
					delete(c.entries, oldest)
					freed := int64(len(evicted.raw)) + 128
					c.used.Add(-freed)
					delta -= freed
				}
			}
			c.entries[key] = ooxFontDigestEntry{raw: data, sum: sum}
			c.order = append(c.order, key)
			c.used.Add(cost)
			delta += cost
			if r != nil && delta != 0 {
				total = r.used.Add(delta)
				updated = true
			}
		}
	}
	c.mu.Unlock()
	close(call.done)
	if r != nil && updated && total > limit {
		r.trim(limit)
	}
	return sum
}

// evictOldest 淘汰最旧一条字体摘要并置零队列槽位，同步扣减本地与Runtime缓存占用
// 返回: bool 是否成功淘汰条目
func (c *ooxFontDigestCache) evictOldest() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	if len(c.order) == 0 {
		c.mu.Unlock()
		return false
	}
	oldest := c.order[0]
	copy(c.order, c.order[1:])
	c.order[len(c.order)-1] = ooxFontDigestKey{}
	c.order = c.order[:len(c.order)-1]
	if evicted, ok := c.entries[oldest]; ok {
		delete(c.entries, oldest)
		freed := int64(len(evicted.raw)) + 128
		c.used.Add(-freed)
		if c.runtime != nil && freed > 0 {
			c.runtime.used.Add(-freed)
		}
	}
	c.mu.Unlock()
	return true
}

// clear 清空已缓存的字体摘要与底层字节引用，同步归还Runtime缓存占用
func (c *ooxFontDigestCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	freed := c.used.Swap(0)
	clear(c.entries)
	clear(c.order)
	c.order = nil
	if c.runtime != nil && freed > 0 {
		c.runtime.used.Add(-freed)
	}
	c.mu.Unlock()
}
