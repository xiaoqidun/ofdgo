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
	"container/list"
	"context"
	"errors"
	"image"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/xiaoqidun/gfxgo"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
)

// defaultCacheBytes 定义默认缓存总预算及类别扩展基准
const defaultCacheBytes = 256 << 20

// defaultMaxEntryBytes 定义包内单条目默认最大解压字节数
const defaultMaxEntryBytes = 512 << 20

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
	order            list.List
}

// cacheNode 保存共享缓存成本、唯一扣减标记、Clock访问位与弱引用淘汰操作
type cacheNode struct {
	cost       int64
	removed    atomic.Bool
	referenced atomic.Bool
	element    *list.Element
	alive      func() bool
	evict      func()
}

// renderCache 按估算字节数限制派生渲染数据，淘汰不修改源资源
type renderCache[K comparable, V any] struct {
	mu          sync.RWMutex
	runtime     *Runtime
	limit, used int
	entries     map[K]*list.Element
	order       list.List
	loading     map[K]*renderCacheLoad[V]
}

// renderCacheLoad 合并同一数据的并发加载，不持有已完成任务
type renderCacheLoad[V any] struct {
	done  chan struct{}
	value V
	err   error
}

// renderCacheEntry 保存缓存值、Clock访问位及内存成本
type renderCacheEntry[K comparable, V any] struct {
	key        K
	value      V
	cost       int
	node       *cacheNode
	referenced atomic.Bool
}

// imageEffectCacheKey 区分跨渲染器共享的透明与蒙版图像合成缓存
type imageEffectCacheKey struct{}

// gfxSurfaceCacheKey 区分跨渲染器共享的只读光栅图像Surface缓存
type gfxSurfaceCacheKey struct{}

// gfxSurfaceCache 管理跨页复用的文档公共与模板图像Surface预算缓存及跨页复现探测
type gfxSurfaceCache struct {
	cache    *renderCache[image.Image, *gfxgo.Surface]
	mu       sync.Mutex
	seenPath map[string]struct{}
}

// clearOnPathCaseChange 标记效果图像缓存受包路径大小写兼容模式影响
func (imageEffectCacheKey) clearOnPathCaseChange() {}

// clearOnPathCaseChange 标记光栅图像Surface缓存受包路径大小写兼容模式影响
func (gfxSurfaceCacheKey) clearOnPathCaseChange() {}

// clear 释放共享Surface缓存及已见资源路径集合
func (c *gfxSurfaceCache) clear() {
	if c == nil {
		return
	}
	c.cache.clear()
	c.mu.Lock()
	c.seenPath = nil
	c.mu.Unlock()
}

// maxItemBytes 返回允许长期驻留跨页Surface缓存的单张图像字节上限
// 返回: int 单张上限字节数
func (c *gfxSurfaceCache) maxItemBytes() int {
	if c == nil || c.cache == nil {
		return 0
	}
	return c.cache.limit / 2
}

// markAndCheckShared 记录文档图像资源路径并在第二次及以上跨页复现时返回true
// 入参: resPath 规范化图像资源路径
// 返回: bool 是否已被跨页复用
func (c *gfxSurfaceCache) markAndCheckShared(resPath string) bool {
	if c == nil || resPath == "" {
		return false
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
	return false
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
// 入参: ctx 等待Context, memory 估算字节数，零值仅限制并行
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
}

// CacheUsage 返回当前登记的派生缓存估算字节数，不含任务临时内存
// 返回: int64 缓存成本
func (r *Runtime) CacheUsage() int64 {
	if r == nil {
		return 0
	}
	return r.used.Load()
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

// evictLocalVictim 在持有写锁时按Second-Chance Clock淘汰本地最冷条目并返回待摘除全局节点
// 返回: *cacheNode 待从全局队列摘除的节点
func (c *renderCache[K, V]) evictLocalVictim() *cacheNode {
	n := c.order.Len()
	if n == 0 {
		return nil
	}
	limit := min(64, n)
	for range limit {
		item := c.order.Back()
		if item == nil {
			return nil
		}
		entry := item.Value.(*renderCacheEntry[K, V])
		if entry.referenced.Swap(false) {
			c.order.MoveToFront(item)
			continue
		}
		return c.removeLocal(item)
	}
	if item := c.order.Back(); item != nil {
		return c.removeLocal(item)
	}
	return nil
}

// putLocked 在持有本地缓存锁时替换本地条目并按本地预算淘汰
// 入参: key 缓存键, value 缓存值, cost 字节成本
func (c *renderCache[K, V]) putLocked(key K, value V, cost int) {
	if item := c.entries[key]; item != nil {
		c.removeLocal(item)
	}
	if cost <= 0 || cost > c.limit {
		return
	}
	if c.entries == nil {
		c.entries = make(map[K]*list.Element)
	}
	for cost > c.limit-c.used && c.order.Len() > 0 {
		c.evictLocalVictim()
	}
	entry := &renderCacheEntry[K, V]{key: key, value: value, cost: cost}
	item := c.order.PushFront(entry)
	c.entries[key] = item
	c.used += cost
}

// removeLocal 删除本地条目并在未扣减时归还全局字节计数，需持有本地缓存锁
// 入参: item 缓存条目
// 返回: *cacheNode 待从全局队列摘除的节点
func (c *renderCache[K, V]) removeLocal(item *list.Element) *cacheNode {
	entry := item.Value.(*renderCacheEntry[K, V])
	c.used -= entry.cost
	c.order.Remove(item)
	delete(c.entries, entry.key)
	if entry.node != nil && entry.node.removed.CompareAndSwap(false, true) {
		c.runtime.used.Add(-entry.node.cost)
		return entry.node
	}
	return nil
}

// clear 释放已有缓存条目并归还共享预算，不取消正在加载的任务
func (c *renderCache[K, V]) clear() {
	if c == nil {
		return
	}
	var detached []*cacheNode
	c.mu.Lock()
	for c.order.Len() != 0 {
		if node := c.removeLocal(c.order.Back()); node != nil {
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
	if item := c.entries[key]; item != nil {
		entry := item.Value.(*renderCacheEntry[K, V])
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
		if item := c.entries[key]; item != nil {
			if node := c.removeLocal(item); node != nil {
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
	if item := c.entries[key]; item != nil {
		if node := c.removeLocal(item); node != nil {
			detached = append(detached, node)
		}
	}
	if c.entries == nil {
		c.entries = make(map[K]*list.Element)
	}
	for cost > c.limit-c.used && c.order.Len() > 0 {
		if node := c.evictLocalVictim(); node != nil {
			detached = append(detached, node)
		}
	}
	entry := &renderCacheEntry[K, V]{key: key, value: value, cost: cost}
	item := c.order.PushFront(entry)
	c.entries[key] = item
	c.used += cost
	if r != nil {
		ref, entryRef := weak.Make(c), weak.Make(item)
		var node *cacheNode
		node = &cacheNode{
			cost: int64(cost),
			alive: func() bool {
				return ref.Value() != nil && entryRef.Value() != nil
			},
			evict: func() {
				cache := ref.Value()
				if cache == nil {
					return
				}
				cache.mu.Lock()
				defer cache.mu.Unlock()
				previous := entryRef.Value()
				if previous == nil {
					return
				}
				current := previous.Value.(*renderCacheEntry[K, V])
				if cache.entries[current.key] != previous || current.node != node {
					return
				}
				cache.used -= current.cost
				cache.order.Remove(previous)
				delete(cache.entries, current.key)
			},
		}
		entry.node = node
		r.used.Add(int64(cost))
		added = node
	}
	c.mu.Unlock()
	if r != nil {
		if len(detached) != 0 || added != nil {
			r.mu.Lock()
			for _, node := range detached {
				if node.element != nil {
					r.order.Remove(node.element)
					node.element = nil
				}
			}
			if added != nil && !added.removed.Load() {
				added.element = r.order.PushFront(added)
			}
			r.mu.Unlock()
		}
		if limit := r.limit.Load(); r.used.Load() > limit {
			r.trim(limit)
		}
	}
}

// load 复用缓存并合并并发请求，命中走读锁快路，等待取消不影响正在读取的任务
// 入参: ctx 当前任务Context, key 缓存键, read 加载数据及其内存成本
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
		if item := c.entries[key]; item != nil {
			entry := item.Value.(*renderCacheEntry[K, V])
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
		if item := c.entries[key]; item != nil {
			entry := item.Value.(*renderCacheEntry[K, V])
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
// 入参: ctx 操作Context
// 返回: context.Context 计算Context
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

// detachNodes 批量从全局淘汰链表移除已本地删除的节点
// 入参: nodes 待移除节点切片
func (r *Runtime) detachNodes(nodes []*cacheNode) {
	if len(nodes) == 0 {
		return
	}
	r.mu.Lock()
	for _, node := range nodes {
		if node.element != nil {
			r.order.Remove(node.element)
			node.element = nil
		}
	}
	r.mu.Unlock()
}

// evictOne 按Second-Chance Clock弹出最冷节点并顺带回收失效弱引用僵尸节点，释放运行时锁后执行本地淘汰
// 入参: force 是否跳过热度标记强制弹出队尾节点
// 返回: bool 是否成功弹出节点
func (r *Runtime) evictOne(force bool) bool {
	r.mu.Lock()
	n := r.order.Len()
	if n == 0 {
		r.mu.Unlock()
		return false
	}
	var victim *cacheNode
	if !force {
		limit := min(64, n)
		for range limit {
			item := r.order.Back()
			if item == nil {
				break
			}
			node := item.Value.(*cacheNode)
			if node.removed.Load() || (node.alive != nil && !node.alive()) {
				r.order.Remove(item)
				node.element = nil
				if node.removed.CompareAndSwap(false, true) {
					r.used.Add(-node.cost)
				}
				r.mu.Unlock()
				return true
			}
			if node.referenced.Swap(false) {
				r.order.MoveToFront(item)
				continue
			}
			r.order.Remove(item)
			node.element = nil
			victim = node
			break
		}
	}
	if victim == nil {
		if item := r.order.Back(); item != nil {
			node := item.Value.(*cacheNode)
			r.order.Remove(item)
			node.element = nil
			victim = node
		}
	}
	r.mu.Unlock()
	if victim == nil {
		return false
	}
	if victim.removed.CompareAndSwap(false, true) {
		r.used.Add(-victim.cost)
		if victim.alive == nil || victim.alive() {
			victim.evict()
		}
	}
	return true
}

// sharedBackendCache 获取或初始化指定键名的线程安全共享缓存
// 入参: r 渲染器, key 缓存标识键, limit 容量上限字节数
// 返回: *renderCache[K, V] 共享缓存
func sharedBackendCache[K comparable, V any](r *Renderer, key any, limit int) *renderCache[K, V] {
	if state, ok := r.sharedBackendStates[key]; ok {
		return state.(*renderCache[K, V])
	}
	if r.sharedBackendStates == nil {
		r.sharedBackendStates = make(map[any]any)
	}
	cache := newRenderCache[K, V](r.runtime(), limit)
	r.sharedBackendStates[key] = cache
	return cache
}

// imageEffectCache 获取跨渲染器共享的透明与蒙版图像合成缓存
// 返回: *renderCache[imageEffectKey, image.Image] 效果图像缓存
func (r *Renderer) imageEffectCache() *renderCache[imageEffectKey, image.Image] {
	return sharedBackendCache[imageEffectKey, image.Image](r, imageEffectCacheKey{}, 32<<20)
}

// gfxSurfaceCache 获取跨渲染器共享的只读光栅图像Surface缓存
// 返回: *gfxSurfaceCache 图像Surface预算缓存
func (r *Renderer) gfxSurfaceCache() *gfxSurfaceCache {
	if r == nil {
		return nil
	}
	if state, ok := r.sharedBackendStates[gfxSurfaceCacheKey{}]; ok {
		return state.(*gfxSurfaceCache)
	}
	if r.sharedBackendStates == nil {
		r.sharedBackendStates = make(map[any]any)
	}
	cache := &gfxSurfaceCache{cache: newRenderCache[image.Image, *gfxgo.Surface](r.runtime(), 64<<20)}
	r.sharedBackendStates[gfxSurfaceCacheKey{}] = cache
	return cache
}

// forkSharedState 将默认后端的线程安全共享缓存传递给Fork子渲染器
// 入参: src 源渲染器, dst 目标子渲染器
func (DefaultBackend) forkSharedState(src, dst *Renderer) {
	dst.sharedBackendStates[svgResourceCacheKey{}] = src.svgImageResources()
	dst.sharedBackendStates[svgImageIndexCacheKey{}] = src.svgImageIndex()
	dst.sharedBackendStates[svgTemplateCacheKey{}] = src.svgTemplateFragments()
	dst.sharedBackendStates[imageEffectCacheKey{}] = src.imageEffectCache()
	dst.sharedBackendStates[gfxSurfaceCacheKey{}] = src.gfxSurfaceCache()
	dst.sharedBackendStates[gfxSharedPatternCacheKey{}] = src.gfxSharedPatterns()
	if isDefaultStampBackends(src.backends) {
		dst.sharedBackendStates[stampContentStateKey{}] = src.stampContentState()
		dst.sharedBackendStates[svgStampCacheKey{}] = src.svgStampFragments()
	}
}
