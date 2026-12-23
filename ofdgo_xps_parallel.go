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
	"context"
	"crypto/sha256"
	"fmt"
	"image"
	"runtime"
	"strconv"
	"sync"

	"github.com/xiaoqidun/xpsgo"
)

// xpsSharedImageCacheLimit 限制多核并发导入期间常驻的图像解码像素LRU缓存字节上限
const xpsSharedImageCacheLimit = 128 << 20

// xpsFontPlaceholders 预分配高频字体占位符，避免并发页级暂存反复拼接字符串
var xpsFontPlaceholders = [16]string{
	"__xps_font_0", "__xps_font_1", "__xps_font_2", "__xps_font_3",
	"__xps_font_4", "__xps_font_5", "__xps_font_6", "__xps_font_7",
	"__xps_font_8", "__xps_font_9", "__xps_font_10", "__xps_font_11",
	"__xps_font_12", "__xps_font_13", "__xps_font_14", "__xps_font_15",
}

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

// xpsCachedImage 保存并发共享读取或转码后的图像字节、可选像素与摘要
type xpsCachedImage struct {
	digest  [32]byte
	raw     []byte
	decoded image.Image
	isRaw   bool
}

// xpsCachedImagePayload 保存可被LRU淘汰的图像原始编码与解码像素载荷
type xpsCachedImagePayload struct {
	raw     []byte
	decoded image.Image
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

// xpsStagedFont 记录并发单页暂存的占位字体条目
type xpsStagedFont struct {
	placeholder string
	cacheKey    string
	cached      *xpsCachedFont
}

// xpsStagedImage 记录并发单页暂存的占位图像条目
type xpsStagedImage struct {
	placeholder string
	cacheKey    xpsImageCacheKey
	imagePart   string
	profilePart string
	cached      *xpsCachedImage
}

// xpsStagedColorSpace 记录并发单页暂存的占位ICC颜色空间条目
type xpsStagedColorSpace struct {
	placeholder string
	key         [32]byte
	model       string
	icc         []byte
}

// xpsPageStage 保存单页并发遍历产生的待注册资源队列，由主Goroutine按页序确定性提交
type xpsPageStage struct {
	fonts       []xpsStagedFont
	images      []xpsStagedImage
	colorSpaces []xpsStagedColorSpace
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

// remapXPSColor 零分配重映射XPS填充或描边色中的颜色空间及图案单元格资源标识
// 入参: color 颜色指针, idMap 占位标识到真实标识映射表
func remapXPSColor(color *FillColor, idMap map[string]string) {
	if color == nil {
		return
	}
	if color.ColorSpace != "" {
		if next, ok := idMap[color.ColorSpace]; ok {
			color.ColorSpace = next
		}
	}
	if color.AxialShd != nil {
		for i := range color.AxialShd.Segment {
			cs := color.AxialShd.Segment[i].Color.ColorSpace
			if cs != "" {
				if next, ok := idMap[cs]; ok {
					color.AxialShd.Segment[i].Color.ColorSpace = next
				}
			}
		}
	}
	if color.RadialShd != nil {
		for i := range color.RadialShd.Segment {
			cs := color.RadialShd.Segment[i].Color.ColorSpace
			if cs != "" {
				if next, ok := idMap[cs]; ok {
					color.RadialShd.Segment[i].Color.ColorSpace = next
				}
			}
		}
	}
	if color.Pattern != nil {
		cell := &color.Pattern.CellContent
		if cell.Thumbnail != "" {
			if next, ok := idMap[cell.Thumbnail]; ok {
				cell.Thumbnail = next
			}
		}
		remapXPSGraphicObjects(cell.Objects, idMap, true)
	}
}

// remapXPSClips 零分配重映射XPS裁剪集合内的嵌套对象资源标识
// 入参: clips 裁剪集合, idMap 占位标识到真实标识映射表
func remapXPSClips(clips *Clips, idMap map[string]string) {
	if clips == nil {
		return
	}
	for i := range clips.Clip {
		areas := clips.Clip[i].Area
		for j := range areas {
			area := &areas[j]
			for k := range area.Path {
				p := &area.Path[k]
				if p.FillColor != nil {
					remapXPSColor(p.FillColor, idMap)
				}
				if p.StrokeColor != nil {
					remapXPSColor((*FillColor)(p.StrokeColor), idMap)
				}
			}
			for k := range area.Text {
				t := &area.Text[k]
				if next, ok := idMap[t.Font]; ok {
					t.Font = next
				}
				if t.FillColor != nil {
					remapXPSColor(t.FillColor, idMap)
				}
				if t.StrokeColor != nil {
					remapXPSColor((*FillColor)(t.StrokeColor), idMap)
				}
			}
		}
	}
}

// remapXPSGraphicObjects 零分配原地重映射XPS单页暂存图元的资源占位标识，避免seen Interface装箱与闭包分配
// 入参: objects 待重映射对象切片, idMap 占位标识到真实标识映射表, hasNonFont 是否存在图像或颜色空间重映射
func remapXPSGraphicObjects(objects []GraphicObject, idMap map[string]string, hasNonFont bool) {
	if len(idMap) == 0 || len(objects) == 0 {
		return
	}
	for i := range objects {
		obj := &objects[i]
		switch obj.Type {
		case "TextObject":
			t := obj.TextObject
			if t == nil {
				continue
			}
			if next, ok := idMap[t.Font]; ok {
				t.Font = next
			}
			if hasNonFont {
				if t.FillColor != nil {
					remapXPSColor(t.FillColor, idMap)
				}
				if t.StrokeColor != nil {
					remapXPSColor((*FillColor)(t.StrokeColor), idMap)
				}
				if t.Clips != nil {
					remapXPSClips(t.Clips, idMap)
				}
			}
		case "PathObject":
			if !hasNonFont {
				continue
			}
			p := obj.PathObject
			if p == nil {
				continue
			}
			if p.FillColor != nil {
				remapXPSColor(p.FillColor, idMap)
			}
			if p.StrokeColor != nil {
				remapXPSColor((*FillColor)(p.StrokeColor), idMap)
			}
			if p.Clips != nil {
				remapXPSClips(p.Clips, idMap)
			}
		case "ImageObject":
			if !hasNonFont {
				continue
			}
			im := obj.ImageObject
			if im == nil {
				continue
			}
			if next, ok := idMap[im.ResourceID]; ok {
				im.ResourceID = next
			}
			if im.Clips != nil {
				remapXPSClips(im.Clips, idMap)
			}
		case "CompositeObject":
			if !hasNonFont {
				continue
			}
			cp := obj.CompositeObject
			if cp == nil {
				continue
			}
			if next, ok := idMap[cp.ResourceID]; ok {
				cp.ResourceID = next
			}
			if cp.Clips != nil {
				remapXPSClips(cp.Clips, idMap)
			}
		}
	}
}

// remapXPSFontUsage 将页级字体用字表中的占位字体标识重映射为真实编辑器字体标识，合并同源去重项
// 入参: usage 页级用字表, idMap 占位标识到真实标识映射表
// 返回: map[string]*editorPageFontUsage 真实标识用字表
func remapXPSFontUsage(usage map[string]*editorPageFontUsage, idMap map[string]string) map[string]*editorPageFontUsage {
	if len(usage) == 0 || len(idMap) == 0 {
		return usage
	}
	out := make(map[string]*editorPageFontUsage, len(usage))
	for placeholder, rec := range usage {
		if rec == nil {
			continue
		}
		realID := placeholder
		if mapped, ok := idMap[placeholder]; ok {
			realID = mapped
		}
		existing := out[realID]
		if existing == nil {
			out[realID] = rec
			continue
		}
		existing.ascii[0] |= rec.ascii[0]
		existing.ascii[1] |= rec.ascii[1]
		if len(rec.chars) > 0 {
			if existing.chars == nil {
				existing.chars = make(map[rune]bool, len(rec.chars))
			}
			for r := range rec.chars {
				existing.chars[r] = true
			}
		}
		if len(rec.glyphs) > 0 {
			if existing.glyphs == nil {
				existing.glyphs = make(map[uint16]bool, len(rec.glyphs))
			}
			for gid := range rec.glyphs {
				existing.glyphs[gid] = true
			}
		}
		existing.mapped = existing.mapped || rec.mapped
	}
	return out
}

// loadFont 合并并发字体解码请求，相同字体URI仅解混淆与解析一次
// 入参: ctx 取消Context, key 字体缓存键, load 实际加载回调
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
// 入参: ctx 取消Context, key 图像缓存键, load 实际加载回调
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
		entry.isRaw = loaded.isRaw
		payload := xpsCachedImagePayload{raw: loaded.raw, decoded: loaded.decoded, isRaw: loaded.isRaw}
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
			return &xpsCachedImage{digest: entry.digest, raw: payload.raw, decoded: payload.decoded, isRaw: payload.isRaw}, nil
		}
		return &xpsCachedImage{digest: entry.digest, isRaw: entry.isRaw}, nil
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

// addFont 在页级暂存区登记占位字体并返回占位标识
// 入参: cacheKey 字体缓存键, cached 已解析字体
// 返回: string 占位字体标识
func (s *xpsPageStage) addFont(cacheKey string, cached *xpsCachedFont) string {
	idx := len(s.fonts)
	var placeholder string
	if idx < len(xpsFontPlaceholders) {
		placeholder = xpsFontPlaceholders[idx]
	} else {
		placeholder = "__xps_font_" + strconv.Itoa(idx)
	}
	s.fonts = append(s.fonts, xpsStagedFont{placeholder: placeholder, cacheKey: cacheKey, cached: cached})
	return placeholder
}

// addImage 在页级暂存区登记占位图像并返回占位标识
// 入参: cacheKey 图像缓存键, imagePart 源图像部件, profilePart 源ICC部件, cached 图像数据
// 返回: string 占位图像标识
func (s *xpsPageStage) addImage(cacheKey xpsImageCacheKey, imagePart, profilePart string, cached *xpsCachedImage) string {
	placeholder := "__xps_img_" + strconv.Itoa(len(s.images))
	s.images = append(s.images, xpsStagedImage{placeholder: placeholder, cacheKey: cacheKey, imagePart: imagePart, profilePart: profilePart, cached: cached})
	return placeholder
}

// addColorSpace 在页级暂存区登记占位颜色空间并返回占位标识
// 入参: key 色彩内容摘要, model 颜色模型, icc ICC配置数据
// 返回: string 占位颜色空间标识
func (s *xpsPageStage) addColorSpace(key [32]byte, model string, icc []byte) string {
	placeholder := "__xps_cs_" + strconv.Itoa(len(s.colorSpaces))
	s.colorSpaces = append(s.colorSpaces, xpsStagedColorSpace{placeholder: placeholder, key: key, model: model, icc: icc})
	return placeholder
}

// forkForWorker 为单页并发解析创建不触碰主编辑器的隔离导入器副本
// 入参: shared 多Goroutine共享只读解析缓存
// 返回: *xpsImporter 隔离工作副本
func (p *xpsImporter) forkForWorker(shared *xpsSharedParseCache) *xpsImporter {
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
		shared:         shared,
	}
}

// resetForPage 清空工作Goroutine的页级映射并重置暂存区，跨页复用map容量、池化暂存区与无锁只读字体缓存
// 入参: ctx 取消Context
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

// registerEncodedImage 按内容摘要去重注册已编码PNG或JPEG图像，并发模式下写入页级暂存区
// 入参: ctx 取消Context, encoded 已编码图像字节, decoded 已解码图像像素
// 返回: string 资源标识或占位标识, error 注册错误
func (p *xpsImporter) registerEncodedImage(ctx context.Context, encoded []byte, decoded image.Image) (string, error) {
	digest := sha256.Sum256(encoded)
	if resID, ok := p.imageByHash[digest]; ok {
		return resID, nil
	}
	if p.stage != nil {
		placeholder := p.stage.addImage(xpsImageCacheKey{}, "", "", &xpsCachedImage{digest: digest, raw: encoded, decoded: decoded, isRaw: false})
		p.imageByHash[digest] = placeholder
		return placeholder, nil
	}
	resID, err := p.editor.addDecodedImageContext(ctx, encoded, decoded)
	if err != nil {
		return "", err
	}
	p.imageByHash[digest] = resID
	return resID, nil
}

// convertPagesParallel 使用有界工作池并发遍历多页XPS场景，并在主Goroutine按页序确定性注册资源与提交页面
// 入参: ctx 取消Context, pages 待转换的文档内零基页序号列表, onPageCommitted 每页提交后的回调，可为nil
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
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	shared := newXPSSharedParseCache(p.runtime)
	if p.source != nil {
		shared.colorResolver = p.source.NewColorResolver()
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
			workerImp := p.forkForWorker(shared)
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

// commitStagedPage 在主Goroutine按页序确定性注册暂存资源、回填真实标识、累加统计并提交页面对象
// 入参: ctx 取消Context, localPage 文档内零基页序号, objects 页面对象列表, stage 暂存资源集, fontUsage 页级预收集字体用字, pageReport 单页统计与告警, shared 共享解析缓存
// 返回: error 注册或提交错误
func (p *xpsImporter) commitStagedPage(ctx context.Context, localPage int, objects []GraphicObject, stage *xpsPageStage, fontUsage map[string]*editorPageFontUsage, pageReport ImportReport, shared *xpsSharedParseCache) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var idMap map[string]string
	hasNonFont := false
	if stage != nil {
		total := len(stage.fonts) + len(stage.images) + len(stage.colorSpaces)
		hasNonFont = len(stage.images) > 0 || len(stage.colorSpaces) > 0
		if total > 0 {
			idMap = make(map[string]string, total)
		}
		for _, item := range stage.fonts {
			if existing, ok := p.fonts[item.cacheKey]; ok {
				idMap[item.placeholder] = existing.id
				continue
			}
			if existing, ok := p.fontByHash[item.cached.hash]; ok {
				p.fonts[item.cacheKey] = existing
				idMap[item.placeholder] = existing.id
				continue
			}
			id, err := p.editor.addFontResource(item.cached.parsed, item.cached.hash)
			if err != nil {
				return fmt.Errorf("register XPS font %s: %w", item.cacheKey, err)
			}
			p.editor.fontMetrics[id] = item.cached.metrics
			imported := &xpsImportedFont{
				id:         id,
				metrics:    item.cached.metrics,
				fast:       item.cached.fast,
				fontName:   item.cached.parsed.Font.FontName,
				familyName: item.cached.parsed.Font.FamilyName,
				bold:       item.cached.parsed.Font.Bold,
			}
			p.fonts[item.cacheKey] = imported
			p.fontByHash[item.cached.hash] = imported
			idMap[item.placeholder] = id
		}
		for _, item := range stage.images {
			if item.cacheKey != (xpsImageCacheKey{}) {
				if id, ok := p.images[item.cacheKey]; ok {
					idMap[item.placeholder] = id
					continue
				}
			}
			if id, ok := p.imageByHash[item.cached.digest]; ok {
				if item.cacheKey != (xpsImageCacheKey{}) {
					p.images[item.cacheKey] = id
				}
				idMap[item.placeholder] = id
				continue
			}
			var id string
			var err error
			if len(item.cached.raw) == 0 && item.imagePart != "" {
				id, err = p.loadImage(ctx, item.imagePart, item.profilePart)
			} else if item.cached.isRaw {
				id, err = p.editor.AddImageContext(ctx, item.cached.raw)
				if err != nil && item.imagePart != "" && ctx.Err() == nil {
					id, err = p.loadImage(ctx, item.imagePart, item.profilePart)
				}
			} else {
				id, err = p.editor.addDecodedImageContext(ctx, item.cached.raw, item.cached.decoded)
			}
			item.cached.decoded = nil
			if err != nil {
				return err
			}
			shared.releaseImagePayload(xpsImageSharedKey(item.cacheKey))
			p.imageByHash[item.cached.digest] = id
			if item.cacheKey != (xpsImageCacheKey{}) {
				p.images[item.cacheKey] = id
			}
			idMap[item.placeholder] = id
		}
		for _, item := range stage.colorSpaces {
			if id, ok := p.colorSpaces[item.key]; ok {
				idMap[item.placeholder] = id
				continue
			}
			id, err := p.editor.AddColorSpace(ColorSpace{Type: item.model, BitsPerComponent: 8}, item.icc)
			if err != nil {
				return err
			}
			p.colorSpaces[item.key] = id
			idMap[item.placeholder] = id
		}
	}
	if len(idMap) > 0 {
		remapXPSGraphicObjects(objects, idMap, hasNonFont)
		fontUsage = remapXPSFontUsage(fontUsage, idMap)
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
