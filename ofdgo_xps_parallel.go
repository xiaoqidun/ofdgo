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

// xpsCachedFont 保存并发共享解析后的单面字体资源、度量与摘要
type xpsCachedFont struct {
	hash    [32]byte
	parsed  *FontResource
	metrics FontMetrics
}

// xpsCachedImage 保存并发共享读取或转码后的图像字节、可选像素与摘要
type xpsCachedImage struct {
	digest  [32]byte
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

// xpsImageLoad 合并多个工作Goroutine对同一图像部件的并发解码请求
type xpsImageLoad struct {
	done chan struct{}
	img  *xpsCachedImage
	err  error
}

// xpsSharedParseCache 在单次多核并发导入期间去重缓存字体与图像解析结果
type xpsSharedParseCache struct {
	mu     sync.Mutex
	fonts  map[string]*xpsFontLoad
	images map[string]*xpsImageLoad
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
	cacheKey    string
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
	objects   []GraphicObject
	stage     *xpsPageStage
	report    ImportReport
	err       error
	done      chan struct{}
}

// newXPSSharedParseCache 创建多核并发页面解析共享缓存
// 返回: *xpsSharedParseCache 共享解析缓存
func newXPSSharedParseCache() *xpsSharedParseCache {
	return &xpsSharedParseCache{
		fonts:  make(map[string]*xpsFontLoad),
		images: make(map[string]*xpsImageLoad),
	}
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

// loadImage 合并并发图像读取与转码请求，相同图像部件仅解码一次
// 入参: ctx 取消Context, key 图像缓存键, load 实际加载回调
// 返回: *xpsCachedImage 只读图像结果, error 加载或取消错误
func (c *xpsSharedParseCache) loadImage(ctx context.Context, key string, load func() (*xpsCachedImage, error)) (*xpsCachedImage, error) {
	c.mu.Lock()
	entry, ok := c.images[key]
	if !ok {
		entry = &xpsImageLoad{done: make(chan struct{})}
		c.images[key] = entry
		c.mu.Unlock()
		entry.img, entry.err = load()
		if entry.err != nil {
			c.mu.Lock()
			if c.images[key] == entry {
				delete(c.images, key)
			}
			c.mu.Unlock()
		}
		close(entry.done)
		return entry.img, entry.err
	}
	c.mu.Unlock()
	select {
	case <-entry.done:
		return entry.img, entry.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// addFont 在页级暂存区登记占位字体并返回占位标识
// 入参: cacheKey 字体缓存键, cached 已解析字体
// 返回: string 占位字体标识
func (s *xpsPageStage) addFont(cacheKey string, cached *xpsCachedFont) string {
	placeholder := "__xps_font_" + strconv.Itoa(len(s.fonts))
	s.fonts = append(s.fonts, xpsStagedFont{placeholder: placeholder, cacheKey: cacheKey, cached: cached})
	return placeholder
}

// addImage 在页级暂存区登记占位图像并返回占位标识
// 入参: cacheKey 图像缓存键, imagePart 源图像部件, profilePart 源ICC部件, cached 图像数据
// 返回: string 占位图像标识
func (s *xpsPageStage) addImage(cacheKey, imagePart, profilePart string, cached *xpsCachedImage) string {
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
		resources:     p.resources,
		reader:        p.reader,
		source:        p.source,
		fontResources: p.fontResources,
		fontBackend:   p.fontBackend,
		format:        p.format,
		docIndex:      p.docIndex,
		pageOffset:    p.pageOffset,
		pageCount:     p.pageCount,
		pagePartIndex: p.pagePartIndex,
		pageIDs:       p.pageIDs,
		rasterDPI:     p.rasterDPI,
		strict:        p.strict,
		compression:   p.compression,
		fonts:         make(map[string]*xpsImportedFont),
		fontByHash:    make(map[[32]byte]*xpsImportedFont),
		images:        make(map[string]string),
		imageByHash:   make(map[[32]byte]string),
		colorSpaces:   make(map[[32]byte]string),
		warningSeen:   make(map[Diagnostic]bool),
		stage:         &xpsPageStage{},
		shared:        shared,
	}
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
		placeholder := p.stage.addImage("", "", "", &xpsCachedImage{digest: digest, raw: encoded, decoded: decoded, isRaw: false})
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
	shared := newXPSSharedParseCache()
	window := workers * 2
	jobs := make(chan *xpsPageTask, window)
	inflight := make(chan *xpsPageTask, window)
	walkOpts := xpsgo.WalkOptions{
		ExpandVisualBrush:      true,
		ExpandTiledVisualBrush: false,
		ResolveGlyphOutlines:   true,
		IncludeInvisible:       true,
		RenderFallbackDPI:      p.rasterDPI,
	}
	var workerWG sync.WaitGroup
	for range workers {
		workerWG.Add(1)
		go func() {
			defer workerWG.Done()
			for task := range jobs {
				if err := runCtx.Err(); err != nil {
					task.err = err
					close(task.done)
					continue
				}
				workerImp := p.forkForWorker(shared)
				workerImp.ctx = runCtx
				conv := &xpsSceneConverter{
					importer:  workerImp,
					ctx:       runCtx,
					pageIndex: task.localPage,
				}
				localWalk := walkOpts
				if err := workerImp.reader.Walk(runCtx, workerImp.pageOffset+task.localPage, conv.visitor(), &localWalk); err != nil {
					task.err = err
				} else {
					task.objects = conv.objects
					task.stage = workerImp.stage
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
		if err := p.commitStagedPage(ctx, task.localPage, task.objects, task.stage, task.report); err != nil {
			finish()
			return fmt.Errorf("import XPS page %d: %w", task.localPage+1, err)
		}
		task.objects = nil
		task.stage = nil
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
// 入参: ctx 取消Context, localPage 文档内零基页序号, objects 页面对象列表, stage 暂存资源集, pageReport 单页统计与告警
// 返回: error 注册或提交错误
func (p *xpsImporter) commitStagedPage(ctx context.Context, localPage int, objects []GraphicObject, stage *xpsPageStage, pageReport ImportReport) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var idMap map[string]string
	if stage != nil {
		total := len(stage.fonts) + len(stage.images) + len(stage.colorSpaces)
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
				fontName:   item.cached.parsed.Font.FontName,
				familyName: item.cached.parsed.Font.FamilyName,
				bold:       item.cached.parsed.Font.Bold,
			}
			p.fonts[item.cacheKey] = imported
			p.fontByHash[item.cached.hash] = imported
			idMap[item.placeholder] = id
		}
		for _, item := range stage.images {
			if item.cacheKey != "" {
				if id, ok := p.images[item.cacheKey]; ok {
					idMap[item.placeholder] = id
					continue
				}
			}
			if id, ok := p.imageByHash[item.cached.digest]; ok {
				if item.cacheKey != "" {
					p.images[item.cacheKey] = id
				}
				idMap[item.placeholder] = id
				continue
			}
			var id string
			var err error
			if item.cached.isRaw {
				id, err = p.editor.AddImageContext(ctx, item.cached.raw)
				if err != nil && item.imagePart != "" && ctx.Err() == nil {
					id, err = p.loadImage(ctx, item.imagePart, item.profilePart)
				}
			} else {
				id, err = p.editor.addDecodedImageContext(ctx, item.cached.raw, item.cached.decoded)
			}
			if err != nil {
				return err
			}
			p.imageByHash[item.cached.digest] = id
			if item.cacheKey != "" {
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
		remapGraphicObjects(objects, idMap)
	}
	if len(objects) > 0 {
		val := &editorValidation{Editor: p.editor}
		if err := val.appendOwnedObjects(ctx, localPage, objects); err != nil {
			return err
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
