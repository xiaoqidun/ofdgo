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
	"fmt"
	"image"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	"github.com/xiaoqidun/xpsgo"
)

// xpsSharedImageCacheLimit 限制多核并发导入期间常驻的图像解码像素LRU缓存字节上限
const xpsSharedImageCacheLimit = 128 << 20

// xpsPageStagePool 跨页复用并行暂存区切片容量，降低多页转换中的小切片重复分配
var xpsPageStagePool = sync.Pool{
	New: func() any { return &xpsPageStage{} },
}

// xpsCachedFont 保存并发共享解析后的单面字体资源、度量、快速边界元数据与摘要
type xpsCachedFont struct {
	hash    [32]byte
	parsed  *FontResource
	metrics FontMetrics
	fast    *xpsFontFastMetrics
}

// xpsCachedImage 保存并发共享读取或转码后的图像字节、尺寸、格式、可选像素与摘要
type xpsCachedImage struct {
	digest  [32]byte
	raw     []byte
	decoded image.Image
	size    image.Point
	format  string
	isRaw   bool
}

// xpsCachedImagePayload 保存可被LRU淘汰的图像原始编码与解码像素载荷
type xpsCachedImagePayload struct {
	raw     []byte
	decoded image.Image
	size    image.Point
	format  string
	isRaw   bool
}

// xpsFontLoad 合并多个工作Goroutine对同一字体URI的并发解码请求
type xpsFontLoad struct {
	done chan struct{}
	font *xpsCachedFont
	err  error
}

// xpsImageMetaLoad 保存轻量常驻图像摘要与并发加载同步信号
type xpsImageMetaLoad struct {
	done   chan struct{}
	digest [32]byte
	size   image.Point
	format string
	isRaw  bool
	err    error
}

// xpsSharedParseCache 在单次多核并发导入期间去重缓存字体、常驻图像元数据、色彩变换与有界像素载荷
type xpsSharedParseCache struct {
	mu            sync.Mutex
	fonts         map[string]*xpsFontLoad
	imageMeta     map[string]*xpsImageMetaLoad
	imagePayloads *renderCache[string, xpsCachedImagePayload]
	colorResolver *xpsgo.ColorResolver
}

// xpsHubFont 表示由原子共享资源中心分配最终文档级ID的XPS字体条目
type xpsHubFont struct {
	id       string
	cacheKey string
	cached   *xpsCachedFont
	synced   bool
}

// xpsHubImage 表示由原子共享资源中心分配最终文档级ID的XPS图像条目
type xpsHubImage struct {
	id          string
	cacheKey    xpsImageCacheKey
	imagePart   string
	profilePart string
	digest      [32]byte
	cached      *xpsCachedImage
	synced      bool
}

// xpsHubColorSpace 表示由原子共享资源中心分配最终文档级ID的XPS颜色空间条目
type xpsHubColorSpace struct {
	id      string
	key     [32]byte
	model   string
	profile *colorProfile
	icc     []byte
	synced  bool
}

// xpsSharedResHub 维护XPS并发导入的原子递增ID分配器与全局去重资源表，消除主协程串行重映射
type xpsSharedResHub struct {
	nextID       atomic.Uint64
	mu           sync.Mutex
	fontsByKey   map[string]*xpsHubFont
	fontsByHash  map[[32]byte]*xpsHubFont
	imagesByKey  map[xpsImageCacheKey]*xpsHubImage
	imagesByHash map[[32]byte]*xpsHubImage
	csByKey      map[[32]byte]*xpsHubColorSpace
}

// xpsPageStage 记录单页并发遍历引用到的共享资源条目指针，由主协程零重映射同步到主编辑器
type xpsPageStage struct {
	fonts       []*xpsHubFont
	images      []*xpsHubImage
	colorSpaces []*xpsHubColorSpace
}

// xpsPageTask 保存单页并发场景转换结果与完成信号
type xpsPageTask struct {
	localPage int
	header    *xpsgo.PageHeader
	headerErr error
	hasHeader bool
	objects   []GraphicObject
	stage     *xpsPageStage
	fontUsage map[string]*editorPageFontUsage
	report    ImportReport
	err       error
	done      chan struct{}
}

// newXPSSharedParseCache 创建多核并发页面解析共享缓存
// 入参: rt 运行时预算管理器
// 返回: *xpsSharedParseCache 共享解析缓存
func newXPSSharedParseCache(rt *Runtime) *xpsSharedParseCache {
	return &xpsSharedParseCache{
		fonts:         make(map[string]*xpsFontLoad),
		imageMeta:     make(map[string]*xpsImageMetaLoad),
		imagePayloads: newRenderCache[string, xpsCachedImagePayload](rt, xpsSharedImageCacheLimit),
	}
}

// xpsImageSharedKey 为跨Goroutine共享缓存构造图像键，无外部ICC配置时直接复用imagePart零分配
// 入参: key 图像值类型缓存键
// 返回: string 共享缓存键
func xpsImageSharedKey(key xpsImageCacheKey) string {
	if key.profilePart == "" {
		return key.imagePart
	}
	return key.imagePart + "\x00" + key.profilePart
}

// acquireXPSPageStage 从对象池借用并重置单页暂存区
// 返回: *xpsPageStage 清空后的暂存区
func acquireXPSPageStage() *xpsPageStage {
	stage := xpsPageStagePool.Get().(*xpsPageStage)
	clear(stage.fonts)
	clear(stage.images)
	clear(stage.colorSpaces)
	stage.fonts = stage.fonts[:0]
	stage.images = stage.images[:0]
	stage.colorSpaces = stage.colorSpaces[:0]
	return stage
}

// releaseXPSPageStage 清理暂存区指针引用后归还对象池复用切片容量
// 入参: stage 已提交完毕的暂存区
func releaseXPSPageStage(stage *xpsPageStage) {
	if stage == nil {
		return
	}
	clear(stage.fonts)
	clear(stage.images)
	clear(stage.colorSpaces)
	stage.fonts = stage.fonts[:0]
	stage.images = stage.images[:0]
	stage.colorSpaces = stage.colorSpaces[:0]
	if cap(stage.fonts) <= 64 && cap(stage.images) <= 64 && cap(stage.colorSpaces) <= 16 {
		xpsPageStagePool.Put(stage)
	}
}

// xpsCachedImageCost 估算图像缓存条目的内存占用字节数
// 入参: payload 图像载荷
// 返回: int 估算字节数
func xpsCachedImageCost(payload xpsCachedImagePayload) int {
	cost := len(payload.raw) + 256
	if payload.decoded != nil {
		b := payload.decoded.Bounds()
		if w, h := b.Dx(), b.Dy(); w > 0 && h > 0 {
			pixels := int64(w) * int64(h) * 4
			if pixels > int64(xpsSharedImageCacheLimit) {
				return xpsSharedImageCacheLimit
			}
			cost += int(pixels)
		}
	}
	return cost
}

// newXPSSharedResHub 基于主编辑器当前最大ID与已注册资源初始化XPS并发共享资源中心
// 入参: p 主XPS导入器
// 返回: *xpsSharedResHub 共享资源中心
func newXPSSharedResHub(p *xpsImporter) *xpsSharedResHub {
	h := &xpsSharedResHub{
		fontsByKey:   make(map[string]*xpsHubFont, len(p.fonts)+8),
		fontsByHash:  make(map[[32]byte]*xpsHubFont, len(p.fontByHash)+8),
		imagesByKey:  make(map[xpsImageCacheKey]*xpsHubImage, len(p.images)+8),
		imagesByHash: make(map[[32]byte]*xpsHubImage, len(p.imageByHash)+8),
		csByKey:      make(map[[32]byte]*xpsHubColorSpace, len(p.colorSpaces)+4),
	}
	if p.editor != nil {
		h.nextID.Store(p.editor.currentMaxID())
	}
	for hash, f := range p.fontByHash {
		if f != nil && f.id != "" {
			entry := &xpsHubFont{id: f.id, synced: true}
			h.fontsByHash[hash] = entry
		}
	}
	for key, f := range p.fonts {
		if f != nil && f.id != "" {
			h.fontsByKey[key] = &xpsHubFont{id: f.id, cacheKey: key, synced: true}
		}
	}
	for hash, id := range p.imageByHash {
		if id != "" {
			h.imagesByHash[hash] = &xpsHubImage{id: id, digest: hash, synced: true}
		}
	}
	for key, id := range p.images {
		if id != "" {
			h.imagesByKey[key] = &xpsHubImage{id: id, cacheKey: key, synced: true}
		}
	}
	for key, id := range p.colorSpaces {
		if id != "" {
			h.csByKey[key] = &xpsHubColorSpace{id: id, key: key, synced: true}
		}
	}
	return h
}

// allocID 原子分配文档级全局唯一单元标识并校验ST_ID上限
// 返回: string 最终文档级ID, error 标识耗尽错误
func (h *xpsSharedResHub) allocID() (string, error) {
	for {
		cur := h.nextID.Load()
		if cur >= maxUnitID {
			return "", fmt.Errorf("MaxUnitID exceeds uint32 range")
		}
		if h.nextID.CompareAndSwap(cur, cur+1) {
			return formatUnitID(cur + 1), nil
		}
	}
}

// registerFont 并发去重登记XPS字体并直接返回最终文档级ID
// 入参: cacheKey 字体缓存键, cached 已解析字体
// 返回: *xpsHubFont 共享字体条目, error 标识耗尽错误
func (h *xpsSharedResHub) registerFont(cacheKey string, cached *xpsCachedFont) (*xpsHubFont, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if existing, ok := h.fontsByKey[cacheKey]; ok {
		return existing, nil
	}
	if existing, ok := h.fontsByHash[cached.hash]; ok {
		h.fontsByKey[cacheKey] = existing
		return existing, nil
	}
	id, err := h.allocID()
	if err != nil {
		return nil, err
	}
	entry := &xpsHubFont{id: id, cacheKey: cacheKey, cached: cached}
	h.fontsByKey[cacheKey] = entry
	h.fontsByHash[cached.hash] = entry
	return entry, nil
}

// lookupImageByKey 无解码快速命中共享资源中心已登记的图像条目
// 入参: cacheKey 图像缓存键
// 返回: *xpsHubImage 已登记条目，未命中返回nil
func (h *xpsSharedResHub) lookupImageByKey(cacheKey xpsImageCacheKey) *xpsHubImage {
	if cacheKey == (xpsImageCacheKey{}) {
		return nil
	}
	h.mu.Lock()
	entry := h.imagesByKey[cacheKey]
	h.mu.Unlock()
	return entry
}

// registerImage 并发去重登记XPS图像并直接返回最终文档级ID
// 入参: cacheKey 图像缓存键, imagePart 源图像部件, profilePart 源ICC部件, cached 图像数据
// 返回: *xpsHubImage 共享图像条目, error 标识耗尽错误
func (h *xpsSharedResHub) registerImage(cacheKey xpsImageCacheKey, imagePart, profilePart string, cached *xpsCachedImage) (*xpsHubImage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if cacheKey != (xpsImageCacheKey{}) {
		if existing, ok := h.imagesByKey[cacheKey]; ok {
			return existing, nil
		}
	}
	if existing, ok := h.imagesByHash[cached.digest]; ok {
		if cacheKey != (xpsImageCacheKey{}) {
			h.imagesByKey[cacheKey] = existing
		}
		return existing, nil
	}
	id, err := h.allocID()
	if err != nil {
		return nil, err
	}
	entry := &xpsHubImage{
		id:          id,
		cacheKey:    cacheKey,
		imagePart:   imagePart,
		profilePart: profilePart,
		digest:      cached.digest,
		cached:      cached,
	}
	h.imagesByHash[cached.digest] = entry
	if cacheKey != (xpsImageCacheKey{}) {
		h.imagesByKey[cacheKey] = entry
	}
	return entry, nil
}

// registerColorSpace 并发校验并去重登记ICC颜色空间，直接返回最终文档级ID
// 入参: key 色彩内容摘要, model 颜色模型, icc ICC配置数据
// 返回: *xpsHubColorSpace 共享颜色空间条目, error 校验或标识耗尽错误
func (h *xpsSharedResHub) registerColorSpace(key [32]byte, model string, icc []byte) (*xpsHubColorSpace, error) {
	model = strings.ToUpper(model)
	if model != "GRAY" && model != "RGB" && model != "CMYK" {
		return nil, fmt.Errorf("unsupported color space %q", model)
	}
	h.mu.Lock()
	if existing, ok := h.csByKey[key]; ok {
		h.mu.Unlock()
		return existing, nil
	}
	h.mu.Unlock()
	var profile *colorProfile
	if len(icc) > 0 {
		var err error
		profile, err = parseColorProfile(model, icc)
		if err != nil {
			return nil, err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if existing, ok := h.csByKey[key]; ok {
		return existing, nil
	}
	id, err := h.allocID()
	if err != nil {
		return nil, err
	}
	entry := &xpsHubColorSpace{id: id, key: key, model: model, profile: profile, icc: icc}
	h.csByKey[key] = entry
	return entry, nil
}

// loadFont 合并并发字体解码请求，相同字体URI仅解混淆与解析一次
// 入参: ctx 取消上下文, key 字体缓存键, load 实际加载回调
// 返回: *xpsCachedFont 只读字体结果, error 加载或取消错误
func (c *xpsSharedParseCache) loadFont(ctx context.Context, key string, load func() (*xpsCachedFont, error)) (*xpsCachedFont, error) {
	c.mu.Lock()
	entry, ok := c.fonts[key]
	if !ok {
		entry = &xpsFontLoad{done: make(chan struct{})}
		c.fonts[key] = entry
		c.mu.Unlock()
		entry.font, entry.err = load()
		if entry.err != nil {
			c.mu.Lock()
			if c.fonts[key] == entry {
				delete(c.fonts, key)
			}
			c.mu.Unlock()
		}
		close(entry.done)
		return entry.font, entry.err
	}
	c.mu.Unlock()
	select {
	case <-entry.done:
		return entry.font, entry.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// loadImage 合并并发图像读取与转码请求，常驻保留内容摘要，解码像素受有界LRU管控
// 入参: ctx 取消上下文, key 图像缓存键, load 实际加载回调
// 返回: *xpsCachedImage 只读图像结果, error 加载或取消错误
func (c *xpsSharedParseCache) loadImage(ctx context.Context, key string, load func() (*xpsCachedImage, error)) (*xpsCachedImage, error) {
	c.mu.Lock()
	entry, ok := c.imageMeta[key]
	if !ok {
		entry = &xpsImageMetaLoad{done: make(chan struct{})}
		c.imageMeta[key] = entry
		c.mu.Unlock()
		loaded, err := load()
		c.mu.Lock()
		if err != nil || loaded == nil {
			entry.err = err
			if c.imageMeta[key] == entry {
				delete(c.imageMeta, key)
			}
			c.mu.Unlock()
			close(entry.done)
			return nil, err
		}
		entry.digest = loaded.digest
		entry.size = loaded.size
		entry.format = loaded.format
		entry.isRaw = loaded.isRaw
		payload := xpsCachedImagePayload{raw: loaded.raw, decoded: loaded.decoded, size: loaded.size, format: loaded.format, isRaw: loaded.isRaw}
		if cost := xpsCachedImageCost(payload); cost <= xpsSharedImageCacheLimit {
			c.imagePayloads.put(key, payload, cost)
		}
		c.mu.Unlock()
		close(entry.done)
		return loaded, nil
	}
	c.mu.Unlock()
	select {
	case <-entry.done:
		if entry.err != nil {
			return nil, entry.err
		}
		c.mu.Lock()
		payload, hit := c.imagePayloads.get(key)
		c.mu.Unlock()
		if hit {
			return &xpsCachedImage{digest: entry.digest, raw: payload.raw, decoded: payload.decoded, size: payload.size, format: payload.format, isRaw: payload.isRaw}, nil
		}
		return &xpsCachedImage{digest: entry.digest, size: entry.size, format: entry.format, isRaw: entry.isRaw}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// releaseImagePayload 在图像已注册进编辑器后释放LRU中的解码像素和字节引用
// 入参: key 图像缓存键
func (c *xpsSharedParseCache) releaseImagePayload(key string) {
	if c == nil || key == "" {
		return
	}
	c.mu.Lock()
	if c.imagePayloads != nil {
		c.imagePayloads.put(key, xpsCachedImagePayload{}, 0)
	}
	c.mu.Unlock()
}

// addFont 在页级暂存区记录本页使用的共享字体条目，待主协程零重映射挂载
// 入参: entry 共享字体条目
func (s *xpsPageStage) addFont(entry *xpsHubFont) {
	if entry != nil {
		s.fonts = append(s.fonts, entry)
	}
}

// addImage 在页级暂存区记录本页使用的共享图像条目，待主协程零重映射挂载
// 入参: entry 共享图像条目
func (s *xpsPageStage) addImage(entry *xpsHubImage) {
	if entry != nil {
		s.images = append(s.images, entry)
	}
}

// addColorSpace 在页级暂存区记录本页使用的共享颜色空间条目，待主协程零重映射挂载
// 入参: entry 共享颜色空间条目
func (s *xpsPageStage) addColorSpace(entry *xpsHubColorSpace) {
	if entry != nil {
		s.colorSpaces = append(s.colorSpaces, entry)
	}
}

// forkForWorker 为单页并发解析创建不触碰主编辑器的隔离导入器副本
// 入参: shared 多Goroutine共享只读解析缓存, hub 原子共享资源中心
// 返回: *xpsImporter 隔离工作副本
func (p *xpsImporter) forkForWorker(shared *xpsSharedParseCache, hub *xpsSharedResHub) *xpsImporter {
	return &xpsImporter{
		runtime:        p.runtime,
		reader:         p.reader,
		source:         p.source,
		colorResolver:  shared.colorResolver,
		fontResources:  p.fontResources,
		fontBackend:    p.fontBackend,
		format:         p.format,
		docIndex:       p.docIndex,
		pageOffset:     p.pageOffset,
		pageCount:      p.pageCount,
		sourcePages:    p.sourcePages,
		sourceDocs:     p.sourceDocs,
		globalToLocal:  p.globalToLocal,
		selectedOnly:   p.selectedOnly,
		pagePartIndex:  p.pagePartIndex,
		pagePartLower:  p.pagePartLower,
		pageIDs:        p.pageIDs,
		rasterDPI:      p.rasterDPI,
		strict:         p.strict,
		compression:    p.compression,
		fonts:          make(map[string]*xpsImportedFont, 8),
		fontByHash:     make(map[[32]byte]*xpsImportedFont, 8),
		images:         make(map[xpsImageCacheKey]string, 4),
		imageByHash:    make(map[[32]byte]string, 4),
		colorSpaces:    make(map[[32]byte]string, 2),
		iccProfileCS:   make(map[xpsProfileCacheKey]string, 2),
		warningSeen:    make(map[Diagnostic]bool, 4),
		workerFonts:    make(map[string]*xpsCachedFont, 8),
		trackFontUsage: p.trackFontUsage,
		stage:          acquireXPSPageStage(),
		hub:            hub,
		shared:         shared,
	}
}

// resetForPage 清空工作Goroutine的页级映射并重置暂存区，跨页复用map容量、池化暂存区与无锁只读字体缓存
// 入参: ctx 取消上下文
func (p *xpsImporter) resetForPage(ctx context.Context) {
	clear(p.fonts)
	clear(p.fontByHash)
	clear(p.images)
	clear(p.imageByHash)
	clear(p.colorSpaces)
	clear(p.iccProfileCS)
	clear(p.warningSeen)
	p.stage = acquireXPSPageStage()
	p.report = ImportReport{}
	p.ctx = ctx
}

// registerEncodedImage 按内容摘要去重注册已编码PNG或JPEG图像，并发模式下直取共享中心最终ID
// 入参: ctx 取消上下文, encoded 已编码图像字节, decoded 已解码图像像素
// 返回: string 资源标识, error 注册错误
func (p *xpsImporter) registerEncodedImage(ctx context.Context, encoded []byte, decoded image.Image) (string, error) {
	digest := sha256.Sum256(encoded)
	if resID, ok := p.imageByHash[digest]; ok {
		return resID, nil
	}
	if p.hub != nil && p.stage != nil {
		var sz image.Point
		if decoded != nil {
			sz = decoded.Bounds().Size()
		}
		format := ""
		if baseimage.IsPNG(encoded) {
			format = "png"
		} else if baseimage.IsJPEG(encoded) {
			format = "jpeg"
		}
		if sz.X <= 0 || sz.Y <= 0 || format == "" {
			if cfg, fmtName, err := baseimage.DecodeConfigDataContext(ctx, encoded); err == nil && cfg.Width > 0 && cfg.Height > 0 {
				sz = image.Point{X: cfg.Width, Y: cfg.Height}
				format = fmtName
			}
		}
		entry, err := p.hub.registerImage(xpsImageCacheKey{}, "", "", &xpsCachedImage{digest: digest, raw: encoded, decoded: decoded, size: sz, format: format, isRaw: false})
		if err != nil {
			return "", err
		}
		p.stage.addImage(entry)
		p.imageByHash[digest] = entry.id
		return entry.id, nil
	}
	resID, err := p.editor.addDecodedImageContext(ctx, encoded, decoded)
	if err != nil {
		return "", err
	}
	p.imageByHash[digest] = resID
	return resID, nil
}

// convertPagesParallel 使用有界工作池并发遍历多页XPS场景，并在主Goroutine按页序确定性注册资源与提交页面
// 入参: ctx 取消上下文, pages 待转换的文档内零基页序号列表, onPageCommitted 每页提交后的回调，可为nil
// 返回: error 转换、提交或取消错误
func (p *xpsImporter) convertPagesParallel(ctx context.Context, pages []int, onPageCommitted func(localPage int) error) error {
	if len(pages) == 0 {
		return ctx.Err()
	}
	def := defaultRenderBackends()
	workers := 1
	if runtime.GOOS != "js" && runtime.GOARCH != "wasm" && sameBackend(p.fontResources, def.FontResources) && sameBackend(p.fontBackend, def.Fonts) {
		workers = min(len(pages), conversionWorkers(ctx))
	}
	if workers <= 1 {
		for _, localPage := range pages {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := p.convertReaderPage(ctx, localPage); err != nil {
				return fmt.Errorf("import XPS page %d: %w", localPage+1, err)
			}
			if onPageCommitted != nil {
				if err := onPageCommitted(localPage); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := p.editor.prepareSourceIDs(); err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	shared := newXPSSharedParseCache(p.runtime)
	if p.source != nil {
		shared.colorResolver = p.source.NewColorResolver()
	}
	hub := newXPSSharedResHub(p)
	if p.editor != nil {
		p.editor.sharedIDAlloc = &hub.nextID
		defer func() {
			p.editor.sharedIDAlloc = nil
			if hi := hub.nextID.Load(); hi > p.editor.maxID {
				p.editor.maxID = hi
			}
		}()
	}
	window := workers * 2
	jobs := make(chan *xpsPageTask, window)
	inflight := make(chan *xpsPageTask, window)
	walkOpts := xpsgo.WalkOptions{
		ExpandVisualBrush:      true,
		ExpandTiledVisualBrush: false,
		ResolveGlyphOutlines:   false,
		IncludeInvisible:       true,
		RenderFallbackDPI:      p.rasterDPI,
	}
	var workerWG sync.WaitGroup
	for range workers {
		workerWG.Add(1)
		go func() {
			defer workerWG.Done()
			var workerScratch xpsTextScratch
			workerClipCache := make(map[xpsClipCacheKey]xpsClipCacheEntry, 16)
			workerGlyphBounds := make(map[xpsImportGlyphBoundsKey]xpsUnitBox, 64)
			workerImp := p.forkForWorker(shared, hub)
			for task := range jobs {
				if err := runCtx.Err(); err != nil {
					task.err = err
					close(task.done)
					continue
				}
				globalPage := p.globalPageIndex(task.localPage)
				workerImp.resetForPage(runCtx)
				clear(workerClipCache)
				conv := &xpsSceneConverter{
					importer:    workerImp,
					ctx:         runCtx,
					pageIndex:   task.localPage,
					objects:     make([]GraphicObject, 0, 128),
					scratch:     &workerScratch,
					clipCache:   workerClipCache,
					glyphBounds: workerGlyphBounds,
				}
				localWalk := walkOpts
				walkErr := workerImp.reader.Walk(runCtx, globalPage, conv.visitor(), &localWalk)
				clear(workerClipCache)
				conv.clearPendingImageLink()
				if walkErr != nil {
					task.err = walkErr
				} else {
					if task.localPage >= 0 && task.localPage < len(p.pageHeadersDone) && !p.pageHeadersDone[task.localPage] {
						task.header = conv.capturedPageHeader()
						if task.header == nil {
							task.header, task.headerErr = p.reader.PageHeader(runCtx, globalPage)
						}
						task.hasHeader = true
					}
					task.objects = conv.objects
					task.stage = workerImp.stage
					task.fontUsage = conv.fontUsage
					task.report = workerImp.report
				}
				close(task.done)
			}
		}()
	}
	var producerWG sync.WaitGroup
	producerWG.Add(1)
	go func() {
		defer producerWG.Done()
		defer close(jobs)
		defer close(inflight)
		for _, localPage := range pages {
			task := &xpsPageTask{localPage: localPage, done: make(chan struct{})}
			select {
			case <-runCtx.Done():
				return
			case inflight <- task:
			}
			select {
			case <-runCtx.Done():
				task.err = runCtx.Err()
				close(task.done)
				return
			case jobs <- task:
			}
		}
	}()
	finish := func() {
		cancel()
		producerWG.Wait()
		workerWG.Wait()
	}
	for range pages {
		task, ok := <-inflight
		if !ok {
			finish()
			return runCtx.Err()
		}
		select {
		case <-task.done:
		case <-ctx.Done():
			finish()
			return ctx.Err()
		}
		if task.err != nil {
			finish()
			return fmt.Errorf("import XPS page %d: %w", task.localPage+1, task.err)
		}
		if task.hasHeader {
			if err := p.applyPageHeader(ctx, task.localPage, task.header, task.headerErr); err != nil {
				finish()
				return fmt.Errorf("import XPS page %d: %w", task.localPage+1, err)
			}
		}
		if err := p.commitStagedPage(ctx, task.localPage, task.objects, task.stage, task.fontUsage, task.report, shared); err != nil {
			releaseXPSPageStage(task.stage)
			finish()
			return fmt.Errorf("import XPS page %d: %w", task.localPage+1, err)
		}
		releaseXPSPageStage(task.stage)
		task.objects = nil
		task.stage = nil
		task.fontUsage = nil
		if onPageCommitted != nil {
			if err := onPageCommitted(task.localPage); err != nil {
				finish()
				return err
			}
		}
	}
	finish()
	return ctx.Err()
}

// commitStagedPage 在主Goroutine零重映射挂载共享中心已分配最终ID的新增资源并按页序提交页面对象
// 入参: ctx 取消上下文, localPage 文档内零基页序号, objects 页面对象列表, stage 暂存资源集, fontUsage 页级预收集字体用字, pageReport 单页统计与告警, shared 共享解析缓存
// 返回: error 注册或提交错误
func (p *xpsImporter) commitStagedPage(ctx context.Context, localPage int, objects []GraphicObject, stage *xpsPageStage, fontUsage map[string]*editorPageFontUsage, pageReport ImportReport, shared *xpsSharedParseCache) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if stage != nil {
		for _, item := range stage.fonts {
			if item == nil || item.synced {
				continue
			}
			p.editor.attachPreallocatedFont(item.id, item.cached.parsed, item.cached.metrics, item.cached.hash)
			imported := &xpsImportedFont{
				id:         item.id,
				metrics:    item.cached.metrics,
				fast:       item.cached.fast,
				fontName:   item.cached.parsed.Font.FontName,
				familyName: item.cached.parsed.Font.FamilyName,
				bold:       item.cached.parsed.Font.Bold,
			}
			p.fonts[item.cacheKey] = imported
			p.fontByHash[item.cached.hash] = imported
			item.synced = true
		}
		for _, item := range stage.images {
			if item == nil || item.synced {
				continue
			}
			cached := item.cached
			if (cached == nil || len(cached.raw) == 0 || cached.size.X <= 0 || cached.format == "") && item.imagePart != "" {
				reloaded, err := p.decodeXPSImage(ctx, item.imagePart, item.profilePart)
				if err != nil {
					return err
				}
				cached = reloaded
			}
			if cached == nil || len(cached.raw) == 0 || cached.size.X <= 0 || cached.size.Y <= 0 || cached.format == "" {
				return fmt.Errorf("invalid XPS image resource %s", item.imagePart)
			}
			p.editor.attachPreallocatedImage(item.id, cached.raw, cached.size, cached.format, cached.digest, CompressionOptions{}, false)
			cached.decoded = nil
			item.cached = nil
			shared.releaseImagePayload(xpsImageSharedKey(item.cacheKey))
			p.imageByHash[item.digest] = item.id
			if item.cacheKey != (xpsImageCacheKey{}) {
				p.images[item.cacheKey] = item.id
			}
			item.synced = true
		}
		for _, item := range stage.colorSpaces {
			if item == nil || item.synced {
				continue
			}
			p.editor.attachPreallocatedColorSpace(item.id, item.model, item.profile, item.icc)
			p.colorSpaces[item.key] = item.id
			item.synced = true
		}
	}
	if len(objects) > 0 {
		if targetIdx := p.editorPageIndex(localPage); targetIdx >= 0 {
			val := &editorValidation{Editor: p.editor}
			if err := val.appendValidatedObjects(ctx, targetIdx, objects, p.trackFontUsage, fontUsage); err != nil {
				return err
			}
		}
	}
	p.report.TextObjects += pageReport.TextObjects
	p.report.PathObjects += pageReport.PathObjects
	p.report.ImageObjects += pageReport.ImageObjects
	p.report.Links += pageReport.Links
	for _, w := range pageReport.Warnings {
		p.addWarning(w)
	}
	return nil
}
