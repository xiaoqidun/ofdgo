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
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"math"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/xiaoqidun/gfxgo"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// xpsMaxImagePixels 定义XPS与OpenXPS读写、转换及打印统一使用的单图最大解码像素上限
const xpsMaxImagePixels uint64 = 128 << 20

// xpsStreamShardCount 指定XPS会话字体与图像哈希分片数量
const xpsStreamShardCount = 16

// xpsFontCall 合并同一字体摘要的并发解析与延迟注册请求
type xpsFontCall struct {
	done     chan struct{}
	entry    *xpsExportFont
	ok       bool
	canceled bool
}

// xpsImageCall 合并同一图像摘要的并发流式写出请求
type xpsImageCall struct {
	done  chan struct{}
	entry xpsExportImage
	err   error
}

// xpsFontShard 隔离单个哈希分片的字体注册去重表与在途调用
type xpsFontShard struct {
	mu       sync.Mutex
	entries  map[[32]byte]*xpsExportFont
	inflight map[[32]byte]*xpsFontCall
}

// xpsImageShard 隔离单个哈希分片的图像写出去重表与在途调用
type xpsImageShard struct {
	mu       sync.Mutex
	entries  map[[32]byte]xpsExportImage
	inflight map[[32]byte]*xpsImageCall
}

// xpsStreamSession 管理单次XPS或OpenXPS流式写出期间共享的字体与图像去重缓存
type xpsStreamSession struct {
	ctx         context.Context
	writer      *xpsgo.StreamWriter
	renderer    *Renderer
	compression CompressionOptions
	mu          sync.Mutex
	fontShards  [xpsStreamShardCount]xpsFontShard
	imageShards [xpsStreamShardCount]xpsImageShard
	pngEncoder  *gfxgo.PNGEncoder
	pageAnchors map[int][]xpsPageAnchor
	anchorSeen  map[string]bool
	errVal      atomic.Pointer[error]
}

// xpsCompiledPage 保存单页XPS页面预备结果与错误
type xpsCompiledPage struct {
	prepared *xpsgo.PreparedPage
	err      error
}

// xpsGlyphBoundsKey 按字体、字形与毫米字号缓存XPS字形包围盒
type xpsGlyphBoundsKey struct {
	digest [32]byte
	font   *PreparedFont
	gid    uint16
	size   float64
}

// xpsPageAnchor 记录目标页面需注入的命名坐标锚点
type xpsPageAnchor struct {
	name string
	x    float64
	y    float64
}

// xpsExportFont 缓存延迟子集化注册后的字体URI、解析模型与惰性反向cmap表
type xpsExportFont struct {
	uri         string
	resource    *xpsgo.FontResource
	reverseOnce sync.Once
	reverseCmap map[uint16]rune
}

// xpsExportImage 缓存已写入流式写出器的图像URI与96DPI逻辑视图框尺寸
type xpsExportImage struct {
	uri      string
	viewboxW float64
	viewboxH float64
}

// xpsPreloadedPage 保存在链接预扫阶段已读取的页面原始XML、只读解析内容与延迟链接标记，供渲染阶段复用以消除重复解压
type xpsPreloadedPage struct {
	raw              []byte
	content          *PageContent
	needCompileLinks bool
}

// RenderXPS 按指定方言流式输出多页XPS 1.0或OpenXPS文档，保留文字、矢量、图像、书签、链接与元数据
// 入参: ctx 取消Context, r 渲染器, format 格式标识xps或oxps, pages 待输出页面列表, writer 输出流, progress 进度回调
// 返回: error 导出或取消错误
func (DefaultBackend) RenderXPS(ctx context.Context, r *Renderer, format string, pages []RenderDocumentPage, writer io.Writer, progress func(int, int) error) error {
	if r == nil {
		return fmt.Errorf("renderer is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(pages) == 0 {
		return fmt.Errorf("no pages found")
	}
	xpsFormat, err := codecxps.OutputFormat(format)
	if err != nil {
		return err
	}
	for i, page := range pages {
		if !rasterPositive(page.Box.W) || !rasterPositive(page.Box.H) {
			return fmt.Errorf("invalid XPS page %d size: %g x %g", i+1, page.Box.W, page.Box.H)
		}
	}
	swOpts := xpsStreamWriteOptions(r.compression, false)
	sw, err := xpsgo.NewStreamWriter(ctx, writer, xpsFormat, &swOpts)
	if err != nil {
		return err
	}
	session := newXPSStreamSession(ctx, sw, r, r.compression)
	if err := session.writeDocumentPages(ctx, r, pages, progress); err != nil {
		return err
	}
	if !r.printing {
		if err := session.writeMetadata(ctx, r); err != nil {
			return err
		}
	}
	return sw.Close(ctx)
}

// xpsStreamWriteOptions 根据OFD压缩策略与流式交错参数构造xpsgo.StreamWriteOptions
// 入参: compression OFD压缩选项, earlyContentTypes 是否前置写入内容类型表
// 返回: xpsgo.StreamWriteOptions 流式写出选项
func xpsStreamWriteOptions(compression CompressionOptions, earlyContentTypes bool) xpsgo.StreamWriteOptions {
	swOpts := xpsgo.DefaultStreamWriteOptions()
	swOpts.AutoDiscard = true
	swOpts.Compact = true
	swOpts.EarlyContentTypes = earlyContentTypes
	swOpts.MaxImagePixels = xpsMaxImagePixels
	switch compression.Mode {
	case CompressionLossless, CompressionLossy:
		swOpts.Compression = xpsgo.CompressionOptimize
	default:
		swOpts.Compression = xpsgo.CompressionDeflate
	}
	return swOpts
}

// recordErr 记录首个会话级错误，后续错误不覆盖首个原因
// 入参: err 错误值
func (s *xpsStreamSession) recordErr(err error) {
	if s == nil || err == nil {
		return
	}
	s.errVal.CompareAndSwap(nil, &err)
}

// sessionErr 返回会话级首个已记录错误
// 返回: error 已记录错误，无错误时返回nil
func (s *xpsStreamSession) sessionErr() error {
	if s == nil {
		return nil
	}
	if ptr := s.errVal.Load(); ptr != nil {
		return *ptr
	}
	return nil
}

// writeDocumentPages 在当前StreamWriter中开启一个固定文档并逐页写出全部内容与大纲
// 入参: ctx 取消Context, r 渲染器, pages 页面列表, progress 进度回调
// 返回: error 写出错误
func (s *xpsStreamSession) writeDocumentPages(ctx context.Context, r *Renderer, pages []RenderDocumentPage, progress func(int, int) error) error {
	docIdx, err := s.writer.BeginDocument(ctx)
	if err != nil {
		return err
	}
	docPart, _ := s.writer.DocumentPart(docIdx)
	geometry, err := r.Geometry()
	if err != nil {
		return err
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	pageIDToIndex := make(map[string]int, len(pages))
	for i, p := range pages {
		if p.Source.ID != "" {
			pageIDToIndex[p.Source.ID] = i
		} else if p.Content != nil && p.Content.ID != "" {
			pageIDToIndex[p.Content.ID] = i
		}
	}
	workers := 1
	if len(pages) > 1 && r.OnPageText == nil && r.reader != nil && rendererUsesDefaultBackends(r.backends) {
		w := conversionWorkers(r.runtime().context(ctx))
		if w > 1 {
			workers = min(len(pages), min(w, 8))
		}
	}
	if r.reader != nil {
		if r.renderAnnotations {
			if _, docErr := r.reader.docContext(ctx); docErr == nil {
				if err := r.reader.ensureAnnotationIndexContext(ctx); err != nil {
					return err
				}
			} else if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		if err := r.reader.ensureSignatureIndexContext(ctx); err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
	}
	var forkedRenderers []*Renderer
	var cleanupForks []*Renderer
	defer func() {
		for _, forked := range cleanupForks {
			_ = forked.Close()
		}
	}()
	if workers > 1 {
		forkedRenderers = make([]*Renderer, 0, workers)
		for range workers {
			forked, forkErr := r.Fork(ctx)
			if forkErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				forkedRenderers = nil
				break
			}
			forkedRenderers = append(forkedRenderers, forked)
			cleanupForks = append(cleanupForks, forked)
		}
		if len(forkedRenderers) == 0 {
			workers = 1
		}
	}
	s.pageAnchors = make(map[int][]xpsPageAnchor)
	s.anchorSeen = make(map[string]bool)
	var cachedLinks map[int][]PageLink
	var preloaded []xpsPreloadedPage
	if !r.printing {
		cachedLinks, preloaded, err = s.collectNavigationAnchors(ctx, r, docIdx, pages, pageIDToIndex, forkedRenderers)
		if err != nil {
			return err
		}
	}
	docBase := ""
	if slash := strings.LastIndexByte(docPart, '/'); slash >= 0 {
		docBase = docPart[:slash+1]
	}
	compilePage := func(pageCtx context.Context, pageRenderer *Renderer, pageGeom GeometryBackend, glyphBounds map[xpsGlyphBoundsKey]Box, idx int) xpsCompiledPage {
		if err := pageCtx.Err(); err != nil {
			return xpsCompiledPage{err: err}
		}
		pageCopy := pages[idx]
		var content *PageContent
		var err error
		if idx < len(preloaded) {
			if preloaded[idx].content != nil {
				content = preloaded[idx].content
			} else if len(preloaded[idx].raw) > 0 && pageRenderer.reader != nil {
				content, err = xpsDecodePageFromRaw(pageCtx, pageRenderer.reader, pageCopy.Source, preloaded[idx].raw)
				preloaded[idx].raw = nil
			}
		}
		if content == nil && err == nil {
			if pageCopy.Content != nil {
				content = pageCopy.Content
			} else if pageRenderer.reader != nil && pageCopy.Source.BaseLoc != "" {
				content, err = pageRenderer.reader.readPageContentReadOnly(pageCtx, pageCopy.Source, false, false)
			} else {
				content, err = pageCopy.ReadContent(pageCtx, pageRenderer.reader)
			}
		}
		if err != nil {
			return xpsCompiledPage{err: fmt.Errorf("failed to read page %d: %w", idx+1, err)}
		}
		wXPS := pageCopy.Box.W * codecxps.UnitPerMM
		hXPS := pageCopy.Box.H * codecxps.UnitPerMM
		xpsPage := xpsgo.NewPage(wXPS, hXPS, "zh-CN")
		if docBase != "" {
			xpsPage.Part = fmt.Sprintf("%sPages/%d.fpage", docBase, idx+1)
		}
		anchorName := fmt.Sprintf("page_%d_%d", docIdx+1, idx+1)
		xpsPage.Name = anchorName
		xpsPage.LinkTargets = append(xpsPage.LinkTargets, anchorName)
		pr := &xpsPageRenderer{
			ctx:         pageCtx,
			session:     s,
			renderer:    pageRenderer,
			geometry:    pageGeom,
			page:        xpsPage,
			widthMM:     pageCopy.Box.W,
			heightMM:    pageCopy.Box.H,
			glyphBounds: glyphBounds,
		}
		if err := pr.renderPage(content, !pageRenderer.transparentBackground); err != nil {
			return xpsCompiledPage{err: fmt.Errorf("failed to render XPS page %d: %w", idx+1, err)}
		}
		if sessErr := s.sessionErr(); sessErr != nil {
			return xpsCompiledPage{err: fmt.Errorf("failed to render XPS page %d: %w", idx+1, sessErr)}
		}
		if !pageRenderer.printing {
			links := cachedLinks[idx]
			if len(links) == 0 && (len(pages) == 1 || (idx < len(preloaded) && preloaded[idx].needCompileLinks)) {
				var linkErr error
				links, linkErr = pageRenderer.PageLinksContext(pageCtx, content)
				if linkErr != nil {
					return xpsCompiledPage{err: fmt.Errorf("failed to read page %d links: %w", idx+1, linkErr)}
				}
				if len(pages) == 1 {
					for _, link := range links {
						if link.URI == "" && link.Dest != nil && link.Dest.PageID != "" {
							if targetIdx, ok := resourceValue(pageIDToIndex, link.Dest.PageID); ok {
								s.registerDestAnchor(docIdx, targetIdx, pages, link.Dest)
							}
						}
					}
				}
			}
			s.appendPageAnchors(xpsPage, idx)
			s.appendPageLinks(links, xpsPage, docIdx, docPart, pages, pageIDToIndex)
		}
		prepared, err := s.writer.PreparePage(pageCtx, xpsPage)
		if err != nil {
			return xpsCompiledPage{err: fmt.Errorf("failed to write XPS page %d: %w", idx+1, err)}
		}
		return xpsCompiledPage{prepared: prepared}
	}
	pageParts := make([]string, len(pages))
	commitPage := func(i int, prepared *xpsgo.PreparedPage) error {
		pagePart, err := s.writer.AddPreparedPage(ctx, prepared)
		if err != nil {
			return fmt.Errorf("failed to write XPS page %d: %w", i+1, err)
		}
		pageParts[i] = pagePart
		pages[i].Content = nil
		if i < len(preloaded) {
			preloaded[i] = xpsPreloadedPage{}
		}
		if progress != nil {
			if err := progress(i+1, len(pages)); err != nil {
				return err
			}
		}
		return nil
	}
	if workers == 1 {
		glyphBounds := make(map[xpsGlyphBoundsKey]Box)
		for i := range pages {
			res := compilePage(ctx, r, geometry, glyphBounds, i)
			if res.err != nil {
				return res.err
			}
			if err := commitPage(i, res.prepared); err != nil {
				return err
			}
		}
	} else {
		workerCtx, cancelWorkers := context.WithCancel(ctx)
		window := min(len(pages), len(forkedRenderers)*2)
		jobs := make(chan int, window)
		slots := make([]chan xpsCompiledPage, window)
		for k := range window {
			slots[k] = make(chan xpsCompiledPage, 1)
		}
		var wg sync.WaitGroup
		for _, forked := range forkedRenderers {
			wg.Add(1)
			go func(workerRenderer *Renderer) {
				defer wg.Done()
				workerGeom, gErr := workerRenderer.Geometry()
				glyphBounds := make(map[xpsGlyphBoundsKey]Box)
				for idx := range jobs {
					if gErr != nil {
						slots[idx%window] <- xpsCompiledPage{err: gErr}
						continue
					}
					slots[idx%window] <- compilePage(workerCtx, workerRenderer, workerGeom, glyphBounds, idx)
				}
			}(forked)
		}
		nextSend := 0
		for nextSend < window {
			jobs <- nextSend
			nextSend++
		}
		var closeJobsOnce sync.Once
		closeJobs := func() {
			closeJobsOnce.Do(func() {
				close(jobs)
			})
		}
		stopWorkers := func() {
			cancelWorkers()
			closeJobs()
			wg.Wait()
		}
		var loopErr error
		for i := range pages {
			res := <-slots[i%window]
			if res.err != nil {
				loopErr = res.err
			} else {
				if nextSend < len(pages) {
					jobs <- nextSend
					nextSend++
				}
				if err := commitPage(i, res.prepared); err != nil {
					loopErr = err
				}
			}
			if loopErr != nil {
				cancelWorkers()
				closeJobs()
				for k := i + 1; k < nextSend; k++ {
					<-slots[k%window]
				}
				break
			}
		}
		stopWorkers()
		if loopErr != nil {
			return loopErr
		}
	}
	if !r.printing {
		if err := s.writeOutlines(ctx, r, docIdx, docPart, pages, pageParts, pageIDToIndex); err != nil {
			return err
		}
	}
	return s.writer.EndDocument(ctx)
}

// unpremultiplyRGBA 将预乘color.RGBA还原为非预乘color.NRGBA
// 入参: c 预乘RGBA颜色
// 返回: color.NRGBA 非预乘颜色
func unpremultiplyRGBA(c color.RGBA) color.NRGBA {
	if c.A == 0 {
		return color.NRGBA{}
	}
	if c.A == 255 {
		return color.NRGBA{R: c.R, G: c.G, B: c.B, A: 255}
	}
	a := uint32(c.A)
	return color.NRGBA{
		R: uint8(min(255, (uint32(c.R)*255+a/2)/a)),
		G: uint8(min(255, (uint32(c.G)*255+a/2)/a)),
		B: uint8(min(255, (uint32(c.B)*255+a/2)/a)),
		A: c.A,
	}
}

// xpsDestAnchorName 按OFD跳转目标计算只读XPS锚点名称与精确坐标，不修改会话状态
// 入参: docIdx 当前文档序号, targetIdx 目标零基页序, pages 待导出页面列表, dest 跳转目标
// 返回: string XPS命名锚点名称, float64 X坐标, float64 Y坐标, bool 是否为页内精确坐标锚点
func xpsDestAnchorName(docIdx, targetIdx int, pages []RenderDocumentPage, dest *Dest) (string, float64, float64, bool) {
	pageAnchor := fmt.Sprintf("page_%d_%d", docIdx+1, targetIdx+1)
	if dest == nil || targetIdx < 0 || targetIdx >= len(pages) {
		return pageAnchor, 0, 0, false
	}
	if dest.Left == nil && dest.Top == nil && (dest.Type == "" || dest.Type == "Fit" || dest.Type == "FitB") {
		return pageAnchor, 0, 0, false
	}
	pageBox := pages[targetIdx].Box
	leftMM, topMM := 0.0, 0.0
	if dest.Left != nil && finite(*dest.Left) {
		leftMM = *dest.Left - pageBox.X
	}
	if dest.Top != nil && finite(*dest.Top) {
		topMM = *dest.Top - pageBox.Y
	}
	maxW := max(0.0, pageBox.W-0.01)
	maxH := max(0.0, pageBox.H-0.01)
	leftMM = min(max(0.0, leftMM), maxW)
	topMM = min(max(0.0, topMM), maxH)
	xXPS := leftMM * codecxps.UnitPerMM
	yXPS := topMM * codecxps.UnitPerMM
	qx := int64(math.Round(xXPS * 100))
	qy := int64(math.Round(yXPS * 100))
	return fmt.Sprintf("dest_%d_%d_%d_%d", docIdx+1, targetIdx+1, qx, qy), xXPS, yXPS, true
}

// registerDestAnchor 为OFD跳转目标分配或复用XPS整页或页内精确坐标锚点名称
// 入参: docIdx 当前文档序号, targetIdx 目标零基页序, pages 待导出页面列表, dest 跳转目标
// 返回: string XPS命名锚点名称
func (s *xpsStreamSession) registerDestAnchor(docIdx, targetIdx int, pages []RenderDocumentPage, dest *Dest) string {
	name, xXPS, yXPS, precise := xpsDestAnchorName(docIdx, targetIdx, pages, dest)
	if !precise {
		return name
	}
	if !s.anchorSeen[name] {
		s.anchorSeen[name] = true
		s.pageAnchors[targetIdx] = append(s.pageAnchors[targetIdx], xpsPageAnchor{name: name, x: xXPS, y: yXPS})
	}
	return name
}

// xpsRawXMLActionFlags 检测原始XML字节是否可能包含动作以及页内Goto跳转，以区分纯外链页与跨页锚点页
// 入参: raw 原始XML字节, checkTplAct 模板是否含动作, checkTplGoto 模板是否含Goto, checkCompAct 复合图元是否含动作, checkCompGoto 复合图元是否含Goto
// 返回: bool 是否可能含动作, bool 是否可能含页内Goto跳转
func xpsRawXMLActionFlags(raw []byte, checkTplAct, checkTplGoto, checkCompAct, checkCompGoto bool) (bool, bool) {
	if len(raw) == 0 {
		return false, false
	}
	if len(raw) >= 2 && (raw[0] == 0xff && raw[1] == 0xfe || raw[0] == 0xfe && raw[1] == 0xff) {
		return true, true
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return true, true
	}
	hasActions, hasGoto := false, false
	if bytes.Contains(raw, []byte("Actions")) {
		hasActions = true
		if bytes.Contains(raw, []byte("Goto")) {
			hasGoto = true
		}
	}
	if bytes.Contains(raw, []byte("CompositeObject")) {
		hasPageRes := bytes.Contains(raw, []byte("PageRes"))
		if checkCompAct || hasPageRes {
			hasActions = true
		}
		if checkCompGoto || hasPageRes {
			hasGoto = true
		}
	}
	if (checkTplAct || checkTplGoto) && bytes.Contains(raw, []byte("Template")) {
		if checkTplAct {
			hasActions = true
		}
		if checkTplGoto {
			hasGoto = true
		}
	}
	return hasActions, hasGoto
}

// xpsRawXMLMayHaveActions 检测原始XML字节是否可能包含动作、组合图元或模板引用
// 入参: raw 原始XML字节, checkTemplate 是否检查模板引用, checkComposite 是否检查文档级复合图元引用
// 返回: bool 可能存在动作时为真
func xpsRawXMLMayHaveActions(raw []byte, checkTemplate, checkComposite bool) bool {
	hasActions, _ := xpsRawXMLActionFlags(raw, checkTemplate, checkTemplate, checkComposite, checkComposite)
	return hasActions
}

// newXPSStreamSession 创建包含分片去重缓存与共享PNG编码器的XPS流式写出会话
// 入参: ctx 取消Context, writer XPS流式写出器, renderer 渲染器, compression 压缩选项
// 返回: *xpsStreamSession 初始化后的写出会话
func newXPSStreamSession(ctx context.Context, writer *xpsgo.StreamWriter, renderer *Renderer, compression CompressionOptions) *xpsStreamSession {
	return &xpsStreamSession{
		ctx:         ctx,
		writer:      writer,
		renderer:    renderer,
		compression: compression,
		pngEncoder:  gfxgo.NewPNGEncoder(),
	}
}

// xpsDecodePageFromRaw 使用已读取的页面原始XML字节直接构建只读PageContent，免去二次ZIP解压
// 入参: ctx 取消Context, r 阅读器, page 页面索引描述, raw 已解压页面XML字节
// 返回: *PageContent 只读页面内容, error 解析或资源加载错误
func xpsDecodePageFromRaw(ctx context.Context, r *Reader, page Page, raw []byte) (*PageContent, error) {
	if r.pageReady != nil && !r.pageReady[page.ID] {
		return nil, ErrIncompleteDocument
	}
	if r.doc == nil && r.ofd != nil {
		if _, err := r.docStructureContext(ctx); err != nil {
			return nil, err
		}
	}
	content, err := decodePageContent(ctx, raw, false, false)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal page content: %w", err)
	}
	content.ID = page.ID
	fullPath := r.ResPath(page.BaseLoc)
	content.pageResources, err = r.collectPageResourcesContext(ctx, fullPath, &content)
	if err != nil {
		return nil, err
	}
	content.Area, err = r.resolvePageAreaContext(ctx, content.Area, content.Template)
	if err != nil {
		return nil, err
	}
	if _, err := r.pageAnnotationsContext(ctx, page.ID); err != nil {
		return nil, err
	}
	if err := r.ensurePageStampsContext(ctx, page.ID); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &content, nil
}

// xpsProbePageLinks 判定未预加载页面是否含动作或页内Goto跳转，同时返回已读取原始XML字节及内存源标记
// 入参: ctx 取消Context, r 渲染器, source 页面描述, checkTplAct 模板是否含动作, checkTplGoto 模板是否含Goto, checkCompAct 复合图元是否含动作, checkCompGoto 复合图元是否含Goto
// 返回: bool 是否可能含动作, bool 是否可能含Goto跳转, []byte 已解压原始XML字节, bool 原始字节是否已在内存映射中, error 注释读取或取消错误
func xpsProbePageLinks(ctx context.Context, r *Renderer, source Page, checkTplAct, checkTplGoto, checkCompAct, checkCompGoto bool) (bool, bool, []byte, bool, error) {
	if r.reader == nil || source.BaseLoc == "" || source.ID == "" {
		return true, true, nil, false, nil
	}
	if r.reader.pageReady != nil && !r.reader.pageReady[source.ID] {
		return true, true, nil, false, nil
	}
	fullPath := r.reader.ResPath(source.BaseLoc)
	cleanPath := r.reader.resolvePackagePath(fullPath)
	_, inMem := r.reader.files[cleanPath]
	if r.reader.memPages != nil && !inMem && r.reader.memPages[cleanPath] != nil {
		return true, true, nil, false, nil
	}
	if r.renderAnnotations && readerMayHavePageAnnotations(r.reader, source.ID) {
		annots, err := r.reader.pageAnnotationsContext(ctx, source.ID)
		if err != nil {
			return false, false, nil, false, err
		}
		if len(annots) > 0 {
			return true, true, nil, false, nil
		}
	}
	raw, err := r.reader.readFileViewContext(ctx, fullPath)
	if err != nil {
		if ctx.Err() != nil {
			return false, false, nil, false, ctx.Err()
		}
		return true, true, nil, false, nil
	}
	hasActions, hasGoto := xpsRawXMLActionFlags(raw, checkTplAct, checkTplGoto, checkCompAct, checkCompGoto)
	return hasActions, hasGoto, raw, inMem, nil
}

// collectNavigationAnchors 在逐页写出前按需并多核预扫大纲与页内Goto跳转，收集目标页锚点并复用已读页面消除二次解压
// 入参: ctx 取消Context, r 渲染器, docIdx 文档序号, pages 待导出页面列表, pageIDToIndex 页ID到导出页序映射, forkedRenderers 可复用并行渲染器集合
// 返回: map[int][]PageLink 每页链接缓存, []xpsPreloadedPage 有界预加载页面缓存, error 读取或取消错误
func (s *xpsStreamSession) collectNavigationAnchors(ctx context.Context, r *Renderer, docIdx int, pages []RenderDocumentPage, pageIDToIndex map[string]int, forkedRenderers []*Renderer) (map[int][]PageLink, []xpsPreloadedPage, error) {
	var doc *Document
	if r.reader != nil {
		var err error
		doc, err = r.reader.docContext(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
		} else if doc != nil && len(doc.Outlines.OutlineElem) > 0 {
			bookmarks := xpsDocumentBookmarks(doc)
			var walkOutlines func(nodes []OutlineElem)
			walkOutlines = func(nodes []OutlineElem) {
				for _, node := range nodes {
					for _, act := range node.Actions {
						if dest := gotoDest(act.Goto, bookmarks); dest != nil && dest.PageID != "" {
							if targetIdx, ok := resourceValue(pageIDToIndex, dest.PageID); ok {
								s.registerDestAnchor(docIdx, targetIdx, pages, dest)
								break
							}
						}
					}
					if len(node.OutlineElem) > 0 {
						walkOutlines(node.OutlineElem)
					}
				}
			}
			walkOutlines(doc.Outlines.OutlineElem)
		}
	}
	if len(pages) <= 1 {
		return nil, nil, nil
	}
	anyCompAct, anyCompGoto := false, false
	if r.reader != nil && doc != nil {
		checkResList := func(locs []string) (bool, bool) {
			act, gt := false, false
			for _, loc := range locs {
				raw, rErr := r.reader.readFileViewContext(ctx, r.reader.ResPath(loc))
				if rErr != nil {
					return true, true
				}
				a, g := xpsRawXMLActionFlags(raw, false, false, false, false)
				act = act || a
				gt = gt || g
				if act && gt {
					break
				}
			}
			return act, gt
		}
		a1, g1 := checkResList(doc.CommonData.PublicRes)
		a2, g2 := checkResList(doc.CommonData.DocumentRes)
		anyCompAct = a1 || a2
		anyCompGoto = g1 || g2
	}
	anyTplAct, anyTplGoto := false, false
	if r.reader != nil && doc != nil && len(doc.CommonData.TemplatePage) > 0 {
		for _, tpl := range doc.CommonData.TemplatePage {
			raw, rErr := r.reader.readFileViewContext(ctx, r.reader.ResPath(tpl.BaseLoc))
			if rErr != nil {
				anyTplAct, anyTplGoto = true, true
				break
			}
			a, g := xpsRawXMLActionFlags(raw, true, true, anyCompAct, anyCompGoto)
			anyTplAct = anyTplAct || a
			anyTplGoto = anyTplGoto || g
			if anyTplAct && anyTplGoto {
				break
			}
		}
	}
	const preloadBudget int64 = 64 << 20
	preloaded := make([]xpsPreloadedPage, len(pages))
	perPageLinks := make([][]PageLink, len(pages))
	var preloadUsed atomic.Int64
	tryReserve := func(size int64) bool {
		if size <= 0 {
			return false
		}
		if preloadUsed.Add(size) <= preloadBudget {
			return true
		}
		preloadUsed.Add(-size)
		return false
	}
	scanOne := func(scanCtx context.Context, scanRenderer *Renderer, i int) error {
		if err := scanCtx.Err(); err != nil {
			return err
		}
		var raw []byte
		inMem := false
		if pages[i].Content == nil && scanRenderer.reader != nil {
			hasActions, hasGoto, rawBytes, rawInMem, probeErr := xpsProbePageLinks(scanCtx, scanRenderer, pages[i].Source, anyTplAct, anyTplGoto, anyCompAct, anyCompGoto)
			if probeErr != nil {
				return probeErr
			}
			raw = rawBytes
			inMem = rawInMem
			if !hasGoto {
				if !inMem && len(raw) > 0 && tryReserve(int64(len(raw))) {
					preloaded[i].raw = raw
				}
				if hasActions {
					preloaded[i].needCompileLinks = true
				}
				return nil
			}
		}
		var content *PageContent
		var err error
		if pages[i].Content != nil {
			content = pages[i].Content
		} else if len(raw) > 0 && scanRenderer.reader != nil {
			content, err = xpsDecodePageFromRaw(scanCtx, scanRenderer.reader, pages[i].Source, raw)
		} else if scanRenderer.reader != nil && pages[i].Source.BaseLoc != "" {
			content, err = scanRenderer.reader.readPageContentReadOnly(scanCtx, pages[i].Source, false, false)
		} else {
			pageCopy := pages[i]
			content, err = pageCopy.ReadContent(scanCtx, scanRenderer.reader)
		}
		if err != nil {
			return fmt.Errorf("failed to read page %d: %w", i+1, err)
		}
		if content == nil {
			return nil
		}
		if pages[i].Content == nil {
			est := int64(max(4096, len(raw)*8))
			if tryReserve(est) {
				preloaded[i].content = content
			} else if !inMem && len(raw) > 0 && tryReserve(int64(len(raw))) {
				preloaded[i].raw = raw
			}
		}
		links, err := scanRenderer.PageLinksContext(scanCtx, content)
		if err != nil {
			return fmt.Errorf("failed to read page %d links: %w", i+1, err)
		}
		if len(links) > 0 {
			perPageLinks[i] = links
		}
		return nil
	}
	if len(forkedRenderers) > 1 && len(pages) >= 8 {
		scanCtx, cancelScan := context.WithCancel(ctx)
		defer cancelScan()
		var nextIdx atomic.Int64
		var firstErr atomic.Pointer[error]
		var wg sync.WaitGroup
		for _, forked := range forkedRenderers {
			wg.Add(1)
			go func(workerRenderer *Renderer) {
				defer wg.Done()
				for {
					i := int(nextIdx.Add(1) - 1)
					if i >= len(pages) || scanCtx.Err() != nil {
						return
					}
					if err := scanOne(scanCtx, workerRenderer, i); err != nil {
						if firstErr.CompareAndSwap(nil, &err) {
							cancelScan()
						}
						return
					}
				}
			}(forked)
		}
		wg.Wait()
		if errPtr := firstErr.Load(); errPtr != nil {
			return nil, nil, *errPtr
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	} else {
		for i := range pages {
			if err := scanOne(ctx, r, i); err != nil {
				return nil, nil, err
			}
		}
	}
	var pageLinks map[int][]PageLink
	for i, links := range perPageLinks {
		if len(links) == 0 {
			continue
		}
		if pageLinks == nil {
			pageLinks = make(map[int][]PageLink)
		}
		pageLinks[i] = links
		for _, link := range links {
			if link.URI == "" && link.Dest != nil && link.Dest.PageID != "" {
				if targetIdx, ok := resourceValue(pageIDToIndex, link.Dest.PageID); ok {
					s.registerDestAnchor(docIdx, targetIdx, pages, link.Dest)
				}
			}
		}
	}
	return pageLinks, preloaded, nil
}

// appendPageAnchors 向目标XPS页追加透明无画刷命名路径元素并登记至LinkTargets以支持页内精确跳转
// 入参: xpsPage 目标XPS页, pageIdx 当前导出零基页序
func (s *xpsStreamSession) appendPageAnchors(xpsPage *xpsgo.Page, pageIdx int) {
	anchors := s.pageAnchors[pageIdx]
	for _, anchor := range anchors {
		geo, err := xpsgo.NewGeometryBuilder(xpsgo.GeometryNonZero).
			MoveTo(xpsgo.Point{X: anchor.x, Y: anchor.y}).
			LineTo(xpsgo.Point{X: anchor.x + 0.01, Y: anchor.y}).
			LineTo(xpsgo.Point{X: anchor.x + 0.01, Y: anchor.y + 0.01}).
			Close().
			Build()
		if err != nil {
			continue
		}
		marker := xpsgo.NewPath(geo)
		marker.Name = anchor.name
		xpsPage.Elements = append(xpsPage.Elements, marker)
		xpsPage.LinkTargets = append(xpsPage.LinkTargets, anchor.name)
	}
}

// gfxPathToXPSGeometry 将OFD页面左上角原点毫米坐标系的gfxgo路径转换为XPS Geometry
// 入参: path 源路径, rule 填充规则
// 返回: *xpsgo.Geometry XPS路径几何, error 构建错误
func gfxPathToXPSGeometry(path gfxgo.Path, rule xpsgo.GeometryFillRule) (*xpsgo.Geometry, error) {
	if path.Empty() {
		return nil, nil
	}
	curves := path.ToCurves(0.01)
	gb := xpsgo.NewGeometryBuilder(rule)
	mapPt := func(pt gfxgo.Point) xpsgo.Point {
		return xpsgo.Point{X: pt.X * codecxps.UnitPerMM, Y: pt.Y * codecxps.UnitPerMM}
	}
	var movePt xpsgo.Point
	pendingMove := false
	hasFigure := false
	hasSeg := false
	commitMove := func() bool {
		if pendingMove {
			gb.MoveTo(movePt)
			pendingMove = false
			hasFigure = true
			hasSeg = false
			return true
		}
		return hasFigure
	}
	for seg := range curves.Segments() {
		switch seg.Verb {
		case gfxgo.VerbMove:
			movePt = mapPt(seg.P0)
			pendingMove = true
			hasSeg = false
		case gfxgo.VerbLine:
			if commitMove() {
				gb.LineTo(mapPt(seg.P0))
				hasSeg = true
			}
		case gfxgo.VerbQuad:
			if commitMove() {
				gb.QuadTo(mapPt(seg.P0), mapPt(seg.P1))
				hasSeg = true
			}
		case gfxgo.VerbCubic:
			if commitMove() {
				gb.CubicTo(mapPt(seg.P0), mapPt(seg.P1), mapPt(seg.P2))
				hasSeg = true
			}
		case gfxgo.VerbClose:
			if hasSeg {
				gb.Close()
				hasSeg = false
				pendingMove = true
			}
		}
	}
	if !hasFigure {
		return nil, nil
	}
	return gb.Build()
}

// svgLinkPathToXPSGeometry 将OFD页面左上角原点毫米坐标系的SVG热区路径转换为XPS Geometry
// 入参: svgPath SVG路径字符串
// 返回: *xpsgo.Geometry XPS路径几何
func svgLinkPathToXPSGeometry(svgPath string) *xpsgo.Geometry {
	parsed, err := gfxgo.ParseSVGPath(svgPath)
	if err != nil || parsed.Empty() {
		return nil
	}
	geo, err := gfxPathToXPSGeometry(parsed, xpsgo.GeometryNonZero)
	if err != nil || geo == nil || len(geo.Figures) == 0 {
		return nil
	}
	return geo
}

// appendPageLinks 将OFD页面中的跳转与外链动作映射为XPS透明热区NavigateURI元素
// 入参: links 预扫描缓存的页面链接, xpsPage 目标XPS页, docIdx 当前文档索引, docPart 文档部件URI, pages 待导出页面列表, pageIDToIndex 页ID到索引映射
func (s *xpsStreamSession) appendPageLinks(links []PageLink, xpsPage *xpsgo.Page, docIdx int, docPart string, pages []RenderDocumentPage, pageIDToIndex map[string]int) {
	if docPart == "" || len(links) == 0 {
		return
	}
	for _, link := range links {
		uri := ""
		if link.URI != "" {
			if candidate := strings.TrimSpace(link.URI); candidate != "" && !strings.ContainsAny(candidate, "\r\n\t\x00") && sanitizeXMLString(candidate) == candidate {
				if u, uErr := url.Parse(candidate); uErr == nil && (u.Scheme != "" || strings.HasPrefix(candidate, "//")) {
					uri = candidate
				}
			}
		} else if link.Dest != nil && link.Dest.PageID != "" {
			if targetIdx, ok := resourceValue(pageIDToIndex, link.Dest.PageID); ok {
				anchor, _, _, _ := xpsDestAnchorName(docIdx, targetIdx, pages, link.Dest)
				uri = fmt.Sprintf("%s#%s", docPart, anchor)
			}
		}
		if uri == "" {
			continue
		}
		var geo *xpsgo.Geometry
		if link.Path != "" {
			geo = svgLinkPathToXPSGeometry(link.Path)
		}
		if geo == nil {
			lb := link.Box
			if lb.W <= 0 || lb.H <= 0 {
				continue
			}
			x0 := lb.X * codecxps.UnitPerMM
			y0 := lb.Y * codecxps.UnitPerMM
			x1 := (lb.X + lb.W) * codecxps.UnitPerMM
			y1 := (lb.Y + lb.H) * codecxps.UnitPerMM
			var err error
			geo, err = xpsgo.NewGeometryBuilder(xpsgo.GeometryNonZero).
				MoveTo(xpsgo.Point{X: x0, Y: y0}).
				LineTo(xpsgo.Point{X: x1, Y: y0}).
				LineTo(xpsgo.Point{X: x1, Y: y1}).
				LineTo(xpsgo.Point{X: x0, Y: y1}).
				Close().
				Build()
			if err != nil {
				continue
			}
		}
		hotspot := xpsgo.NewPath(geo)
		hotspot.Fill = xpsgo.SolidBrush(nil)
		u := uri
		hotspot.NavigateURI = &u
		xpsPage.Elements = append(xpsPage.Elements, hotspot)
	}
}

// xpsDocumentBookmarks 提取文档命名书签映射，供大纲与跳转目标解析
// 入参: doc OFD文档模型
// 返回: map[string]Dest 书签名到跳转目标映射
func xpsDocumentBookmarks(doc *Document) map[string]Dest {
	if doc == nil || len(doc.Bookmarks.Bookmark) == 0 {
		return nil
	}
	bookmarks := make(map[string]Dest, len(doc.Bookmarks.Bookmark))
	for _, item := range doc.Bookmarks.Bookmark {
		if item.Name != "" {
			bookmarks[item.Name] = item.Dest
		}
	}
	return bookmarks
}

// resolveOutlineNodeTarget 查找大纲节点自身或子孙中首个位于导出页集内的有效跳转目标
// 入参: node 大纲节点, pageIDToIndex 页ID到索引映射, bookmarks 文档命名书签映射
// 返回: int 导出页索引，未命中返回-1, *Dest 对应跳转目标
func resolveOutlineNodeTarget(node OutlineElem, pageIDToIndex map[string]int, bookmarks map[string]Dest) (int, *Dest) {
	for _, act := range node.Actions {
		if dest := gotoDest(act.Goto, bookmarks); dest != nil && dest.PageID != "" {
			if idx, ok := resourceValue(pageIDToIndex, dest.PageID); ok {
				return idx, dest
			}
		}
	}
	for _, child := range node.OutlineElem {
		if idx, dest := resolveOutlineNodeTarget(child, pageIDToIndex, bookmarks); idx >= 0 {
			return idx, dest
		}
	}
	return -1, nil
}

// writeOutlines 将OFD文档目录大纲树映射为XPS DocumentStructure并写入流式写出器
// 入参: ctx 取消Context, r 渲染器, docIdx 文档序号, docPart 文档部件URI, pages 待导出页面列表, pageParts 已写出页部件列表, pageIDToIndex 页ID映射
// 返回: error 写入错误
func (s *xpsStreamSession) writeOutlines(ctx context.Context, r *Renderer, docIdx int, docPart string, pages []RenderDocumentPage, pageParts []string, pageIDToIndex map[string]int) error {
	if r.reader == nil || len(pageParts) == 0 || docPart == "" {
		return nil
	}
	doc, err := r.reader.docContext(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return nil
	}
	if doc == nil || len(doc.Outlines.OutlineElem) == 0 {
		return nil
	}
	bookmarks := xpsDocumentBookmarks(doc)
	var entries []xpsgo.OutlineEntry
	var walk func(nodes []OutlineElem, level int32)
	walk = func(nodes []OutlineElem, level int32) {
		for _, node := range nodes {
			targetIdx, targetDest := resolveOutlineNodeTarget(node, pageIDToIndex, bookmarks)
			if targetIdx < 0 || targetIdx >= len(pageParts) {
				continue
			}
			anchor := s.registerDestAnchor(docIdx, targetIdx, pages, targetDest)
			target := fmt.Sprintf("%s#%s", docPart, anchor)
			desc := strings.TrimSpace(sanitizeXMLString(node.Title))
			if desc == "" {
				desc = fmt.Sprintf("Page %d", targetIdx+1)
			}
			entries = append(entries, xpsgo.OutlineEntry{
				Level:       level,
				Target:      target,
				Description: desc,
			})
			if len(node.OutlineElem) > 0 {
				walk(node.OutlineElem, level+1)
			}
		}
	}
	walk(doc.Outlines.OutlineElem, 1)
	if len(entries) == 0 {
		return nil
	}
	structure := &xpsgo.DocumentStructure{
		Outline: &xpsgo.DocumentOutline{
			Language: "zh-CN",
			Entries:  entries,
		},
	}
	return s.writer.SetDocumentStructure(ctx, docIdx, structure)
}

// formatXPSCoreDate 将OFD日期文本格式化为OPC核心属性可接受的完整UTC W3CDTF时间戳
// 入参: value 源日期文本
// 返回: string 格式化后的UTC时间戳，非法或缺少日精度时返回空
func formatXPSCoreDate(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	if parsed, err := time.Parse("2006-01-02", trimmed); err == nil {
		return parsed.UTC().Format("2006-01-02T15:04:05Z")
	}
	if date, day, _, err := codecpdf.MetadataDate(trimmed, true); err == nil && day {
		return date.UTC().Format("2006-01-02T15:04:05Z")
	}
	for _, layout := range []string{"2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05", "20060102150405", "20060102"} {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			return parsed.UTC().Format("2006-01-02T15:04:05Z")
		}
	}
	if strings.HasPrefix(trimmed, "D:") {
		if date, day, _, err := codecpdf.MetadataDate(trimmed, false); err == nil && day {
			return date.UTC().Format("2006-01-02T15:04:05Z")
		}
	}
	return ""
}

// sanitizeXMLString 清除非法UTF-8序列与XML 1.0禁止的控制字符
// 入参: s 源文本
// 返回: string 净化后的XML安全文本
func sanitizeXMLString(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if r == 0x09 || r == 0x0A || r == 0x0D || (r >= 0x20 && r <= 0xD7FF) || (r >= 0xE000 && r <= 0xFFFD) || (r >= 0x10000 && r <= 0x10FFFF) {
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}

// writeMetadata 将OFD DocInfo映射为OPC CoreProperties写入流式写出器
// 入参: ctx 取消Context, r 渲染器
// 返回: error 写入错误
func (s *xpsStreamSession) writeMetadata(ctx context.Context, r *Renderer) error {
	if r.reader == nil || r.reader.ofd == nil {
		return nil
	}
	docIdx := r.reader.DocumentIndex()
	if docIdx < 0 || docIdx >= len(r.reader.ofd.DocBody) {
		return nil
	}
	info := r.reader.ofd.DocBody[docIdx].DocInfo
	props := xpsgo.CoreProperties{}
	hasAny := false
	setStr := func(dst **string, val string) {
		if v := strings.TrimSpace(sanitizeXMLString(val)); v != "" {
			*dst = &v
			hasAny = true
		}
	}
	setStr(&props.Title, info.Title)
	setStr(&props.Creator, info.Author)
	setStr(&props.Subject, info.Subject)
	setStr(&props.Description, info.Abstract)
	setStr(&props.Category, info.DocUsage)
	setStr(&props.Identifier, info.DocID)
	setStr(&props.Created, formatXPSCoreDate(info.CreationDate))
	setStr(&props.Modified, formatXPSCoreDate(info.ModDate))
	if len(info.Keywords) > 0 {
		joined := strings.Join(info.Keywords, ", ")
		setStr(&props.Keywords, joined)
	}
	if !hasAny {
		return nil
	}
	return s.writer.SetCoreProperties(ctx, props)
}

// emitImage 将图片输出为精确定位的XPS ImageBrush Path元素，保留原图直通与独立几何裁剪
// 入参: img 图像对象, placed 像素到OFD页面毫米矩阵, clip 可选页面裁剪路径
// 返回: error 编码或构建错误
func (r *xpsPageRenderer) emitImage(img image.Image, placed Matrix, clip *GeometryPath) error {
	if img == nil {
		return nil
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return nil
	}
	fw, fh := float64(w), float64(h)
	var clipGeo *xpsgo.Geometry
	if clip != nil {
		if len(*clip) == 0 {
			return nil
		}
		outline, err := geometryRectangle(Box{W: fw, H: fh}).Transform(placed)
		contained := false
		if err == nil {
			if rect, ok := geometryRectangleBounds(*clip); ok {
				if ob, bErr := outline.Bounds(); bErr == nil {
					contained = ob.X >= rect.X-1e-6 && ob.Y >= rect.Y-1e-6 && ob.X+ob.W <= rect.X+rect.W+1e-6 && ob.Y+ob.H <= rect.Y+rect.H+1e-6
				}
			} else {
				contained = geometryConvexContains(*clip, outline)
			}
		}
		if !contained {
			gp, gErr := geometryToGfxPath(*clip)
			if gErr != nil {
				return gErr
			}
			clipGeo, err = gfxPathToXPSGeometry(gp, xpsgo.GeometryNonZero)
			if err != nil {
				return err
			}
			if clipGeo == nil || len(clipGeo.Figures) == 0 {
				return nil
			}
		}
	}
	info, err := r.session.addImage(r.ctx, img, placed)
	if err != nil {
		return err
	}
	u := codecxps.UnitPerMM
	xpsMat := xpsgo.Matrix{
		A: placed.a * u,
		B: placed.b * u,
		C: placed.c * u,
		D: placed.d * u,
		E: placed.e * u,
		F: placed.f * u,
	}
	rectGeo, err := xpsgo.NewGeometryBuilder(xpsgo.GeometryNonZero).
		MoveTo(xpsgo.Point{X: 0, Y: 0}).
		LineTo(xpsgo.Point{X: fw, Y: 0}).
		LineTo(xpsgo.Point{X: fw, Y: fh}).
		LineTo(xpsgo.Point{X: 0, Y: fh}).
		Close().
		Build()
	if err != nil {
		return err
	}
	vb := xpsgo.Rect{Width: info.viewboxW, Height: info.viewboxH}
	vp := xpsgo.Rect{Width: fw, Height: fh}
	brush := xpsgo.ImageBrush(info.uri, vb, vp)
	pathObj := xpsgo.NewPath(rectGeo)
	pathObj.Fill = brush
	pathObj.RenderTransform = &xpsMat
	if clipGeo != nil {
		holder := xpsgo.NewCanvas()
		holder.Clip = clipGeo
		holder.Elements = append(holder.Elements, pathObj)
		r.appendElement(holder)
		return nil
	}
	r.appendElement(pathObj)
	return nil
}

// addImage 优先对符合规范且无色彩空间或方向转换的原生PNG/JPEG原字节直通写入流式写出器，否则解码并按压缩配置编码去重写入
// 入参: ctx 取消Context, img 源图像, placed 像素到OFD页面毫米矩阵
// 返回: xpsExportImage 已写入图像信息, error 编码或写入错误
func (s *xpsStreamSession) addImage(ctx context.Context, img image.Image, placed Matrix) (xpsExportImage, error) {
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if encoded, ok := img.(*EncodedImage); ok && s.compression.Mode != CompressionLossy && encoded.inner != nil && !encoded.inner.NeedsColorTransform() {
		raw := encoded.Bytes()
		if vbW, vbH, direct := xpsRawImageViewbox(raw, w, h); direct {
			digest, _ := encoded.ContentMeta()
			if expImg, rawErr := s.addRawImageWithDigest(ctx, raw, digest, vbW, vbH); rawErr == nil {
				return expImg, nil
			} else if ctx.Err() != nil {
				return xpsExportImage{}, ctx.Err()
			}
		}
	}
	pixels, err := baseimage.PixelDataContext(ctx, img)
	if err != nil {
		return xpsExportImage{}, err
	}
	if s.compression.Mode == CompressionLossy && s.compression.ImageDPI() > 0 {
		widthMM := math.Hypot(placed.a, placed.b) * float64(w)
		heightMM := math.Hypot(placed.c, placed.d) * float64(h)
		targetW := int(math.Round(widthMM * float64(s.compression.ImageDPI()) / 25.4))
		targetH := int(math.Round(heightMM * float64(s.compression.ImageDPI()) / 25.4))
		if targetW > 0 && targetH > 0 && (targetW < w || targetH < h) {
			resized, rErr := gfxgo.ResizeImageContext(ctx, pixels, min(w, targetW), min(h, targetH), gfxgo.FilterBicubic)
			if rErr != nil {
				return xpsExportImage{}, rErr
			}
			pixels = resized
		}
	}
	return s.addGoImage(ctx, pixels)
}

// xpsRawImageViewbox 计算原生PNG或JPEG字节在XPS 96DPI坐标系下的精确ImageBrush Viewbox宽高
// 入参: raw 原始图像字节, w 像素宽度, h 像素高度
// 返回: float64 Viewbox宽(DIP), float64 Viewbox高(DIP), bool 是否允许零重编码直通
func xpsRawImageViewbox(raw []byte, w, h int) (float64, float64, bool) {
	if len(raw) == 0 || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	dpiX, dpiY := 96.0, 96.0
	switch {
	case baseimage.IsPNG(raw):
		px, py, ok := xpsPNGEffectiveDPI(raw)
		if !ok {
			return 0, 0, false
		}
		dpiX, dpiY = px, py
	case baseimage.IsJPEG(raw):
		jx, jy, ok := xpsJPEGEffectiveDPI(raw)
		if !ok {
			return 0, 0, false
		}
		dpiX, dpiY = jx, jy
	default:
		return 0, 0, false
	}
	vbW := float64(w) * 96.0 / dpiX
	vbH := float64(h) * 96.0 / dpiY
	if !finite(vbW) || !finite(vbH) || vbW <= 0 || vbH <= 0 {
		return 0, 0, false
	}
	return vbW, vbH, true
}

// xpsPNGEffectiveDPI 按XPS与WPF规则提取PNG的96DPI有效物理分辨率
// 入参: data PNG原始字节
// 返回: float64 横向DPI, float64 纵向DPI, bool 是否可安全直通
func xpsPNGEffectiveDPI(data []byte) (float64, float64, bool) {
	dpiX, dpiY := 96.0, 96.0
	for offset := 8; offset+12 <= len(data); {
		n := uint64(binary.BigEndian.Uint32(data[offset:]))
		if n > uint64(len(data)-offset-12) {
			return 0, 0, false
		}
		kind := string(data[offset+4 : offset+8])
		if kind == "acTL" {
			return 0, 0, false
		}
		payload := data[offset+8 : offset+8+int(n)]
		if kind == "pHYs" {
			if len(payload) != 9 {
				return 0, 0, false
			}
			x := binary.BigEndian.Uint32(payload[0:4])
			y := binary.BigEndian.Uint32(payload[4:8])
			unit := payload[8]
			switch unit {
			case 0:
				if x == 0 || y == 0 {
					return 0, 0, false
				}
				dpiX, dpiY = 96.0, 96.0
			case 1:
				if x == 0 || y == 0 {
					return 0, 0, false
				}
				dpiX, dpiY = float64(x)*0.0254, float64(y)*0.0254
			default:
				return 0, 0, false
			}
		}
		offset += 12 + int(n)
		if kind == "IEND" {
			break
		}
	}
	return dpiX, dpiY, true
}

// xpsJPEGEffectiveDPI 按XPS与WPF规则提取JPEG的JFIF与EXIF有效物理分辨率
// 入参: data JPEG原始字节
// 返回: float64 横向DPI, float64 纵向DPI, bool 是否可安全直通
func xpsJPEGEffectiveDPI(data []byte) (float64, float64, bool) {
	dpiX, dpiY := 96.0, 96.0
	jfifAbs := false
	hasExif, exifAbs := false, false
	exifX, exifY := 96.0, 96.0
	for offset := 2; offset < len(data); {
		if data[offset] != 0xff {
			return 0, 0, false
		}
		for offset < len(data) && data[offset] == 0xff {
			offset++
		}
		if offset >= len(data) {
			break
		}
		marker := data[offset]
		offset++
		if marker == 0xda || marker == 0xd9 {
			break
		}
		if marker == 0x01 || marker >= 0xd0 && marker <= 0xd7 {
			continue
		}
		if offset+2 > len(data) {
			return 0, 0, false
		}
		n := int(binary.BigEndian.Uint16(data[offset:]))
		if n < 2 || offset+n > len(data) {
			return 0, 0, false
		}
		payload := data[offset+2 : offset+n]
		if marker == 0xe0 && len(payload) >= 14 && bytes.Equal(payload[:5], []byte("JFIF\x00")) {
			unit := payload[7]
			x := binary.BigEndian.Uint16(payload[8:10])
			y := binary.BigEndian.Uint16(payload[10:12])
			switch unit {
			case 0:
				if x == 0 || y == 0 {
					return 0, 0, false
				}
				dpiX, dpiY, jfifAbs = 96.0, 96.0, false
			case 1:
				if x == 0 || y == 0 {
					return 0, 0, false
				}
				dpiX, dpiY, jfifAbs = float64(x), float64(y), true
			case 2:
				if x == 0 || y == 0 {
					return 0, 0, false
				}
				dpiX, dpiY, jfifAbs = float64(x)*2.54, float64(y)*2.54, true
			default:
				return 0, 0, false
			}
		} else if marker == 0xe1 && bytes.HasPrefix(payload, []byte("Exif\x00\x00")) {
			ex, ey, present, abs, ok := xpsTIFFIFDDPI(payload[6:])
			if !ok {
				return 0, 0, false
			}
			if present {
				exifX, exifY, hasExif, exifAbs = ex, ey, true, abs
			}
		}
		offset += n
	}
	if hasExif && (exifAbs || !jfifAbs) {
		dpiX, dpiY = exifX, exifY
	}
	return dpiX, dpiY, true
}

// xpsTIFFIFDDPI 从EXIF主目录中提取XResolution、YResolution、ResolutionUnit有效DPI并拦截非正向Orientation
// 入参: data EXIF数据
// 返回: float64 横向DPI, float64 纵向DPI, bool 是否存在分辨率标签, bool 是否绝对分辨率, bool 校验是否通过
func xpsTIFFIFDDPI(data []byte) (float64, float64, bool, bool, bool) {
	if len(data) < 8 {
		return 0, 0, false, false, false
	}
	var order binary.ByteOrder
	switch string(data[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 0, 0, false, false, false
	}
	if order.Uint16(data[2:4]) != 42 {
		return 0, 0, false, false, false
	}
	offset := uint64(order.Uint32(data[4:8]))
	if offset < 8 || offset+2 > uint64(len(data)) {
		return 0, 0, false, false, false
	}
	count := uint64(order.Uint16(data[offset : offset+2]))
	if offset+2+count*12 > uint64(len(data)) {
		return 0, 0, false, false, false
	}
	unit := uint16(2)
	hasX, hasY := false, false
	var rx, ry float64
	for i := range count {
		entry := data[offset+2+i*12 : offset+14+i*12]
		tag := order.Uint16(entry[0:2])
		kind := order.Uint16(entry[2:4])
		num := order.Uint32(entry[4:8])
		switch tag {
		case 0x112:
			if kind != 3 || num != 1 || order.Uint16(entry[8:10]) != 1 {
				return 0, 0, false, false, false
			}
		case 0x128:
			if kind != 3 || num != 1 {
				return 0, 0, false, false, false
			}
			unit = order.Uint16(entry[8:10])
		case 0x11a, 0x11b:
			if kind != 5 || num != 1 {
				return 0, 0, false, false, false
			}
			at := uint64(order.Uint32(entry[8:12]))
			if at+8 > uint64(len(data)) {
				return 0, 0, false, false, false
			}
			nVal := order.Uint32(data[at : at+4])
			dVal := order.Uint32(data[at+4 : at+8])
			if nVal == 0 || dVal == 0 {
				return 0, 0, false, false, false
			}
			v := float64(nVal) / float64(dVal)
			if tag == 0x11a {
				rx, hasX = v, true
			} else {
				ry, hasY = v, true
			}
		}
	}
	if !hasX && !hasY {
		return 96.0, 96.0, false, false, true
	}
	if hasX != hasY {
		return 0, 0, false, false, false
	}
	switch unit {
	case 1:
		return 96.0, 96.0, true, false, true
	case 2:
		return rx, ry, true, true, true
	case 3:
		return rx * 2.54, ry * 2.54, true, true, true
	default:
		return 0, 0, false, false, false
	}
}

// addRawImage 按摘要去重写入原始PNG或JPEG字节流
// 入参: ctx 取消Context, raw 原始编码字节, vbW 96DPI逻辑视图框宽度, vbH 96DPI逻辑视图框高度
// 返回: xpsExportImage 图像信息, error 写入错误
func (s *xpsStreamSession) addRawImage(ctx context.Context, raw []byte, vbW, vbH float64) (xpsExportImage, error) {
	return s.addRawImageWithDigest(ctx, raw, [32]byte{}, vbW, vbH)
}

// addRawImageWithDigest 按哈希分片singleflight去重写入原始图像字节流，避免重复SHA-256与并发重复写
// 入参: ctx 取消Context, raw 原始编码字节, digest 预计算SHA-256摘要，零值时自动计算, vbW 96DPI逻辑视图框宽度, vbH 96DPI逻辑视图框高度
// 返回: xpsExportImage 图像信息, error 写入错误
func (s *xpsStreamSession) addRawImageWithDigest(ctx context.Context, raw []byte, digest [32]byte, vbW, vbH float64) (xpsExportImage, error) {
	if digest == ([32]byte{}) {
		digest = sha256.Sum256(raw)
	}
	shard := &s.imageShards[digest[0]&(xpsStreamShardCount-1)]
	for {
		shard.mu.Lock()
		if existing, ok := shard.entries[digest]; ok {
			shard.mu.Unlock()
			return existing, nil
		}
		if call, ok := shard.inflight[digest]; ok {
			shard.mu.Unlock()
			select {
			case <-call.done:
			case <-ctx.Done():
				return xpsExportImage{}, ctx.Err()
			}
			if call.err == nil {
				return call.entry, nil
			}
			if errors.Is(call.err, context.Canceled) || errors.Is(call.err, context.DeadlineExceeded) {
				if err := ctx.Err(); err != nil {
					return xpsExportImage{}, err
				}
				continue
			}
			return xpsExportImage{}, call.err
		}
		call := &xpsImageCall{done: make(chan struct{})}
		if shard.inflight == nil {
			shard.inflight = make(map[[32]byte]*xpsImageCall)
		}
		shard.inflight[digest] = call
		shard.mu.Unlock()
		var entry xpsExportImage
		var err error
		func() {
			defer func() {
				call.entry, call.err = entry, err
				shard.mu.Lock()
				if err == nil && entry.uri != "" {
					if shard.entries == nil {
						shard.entries = make(map[[32]byte]xpsExportImage)
					}
					shard.entries[digest] = entry
				}
				if shard.inflight[digest] == call {
					delete(shard.inflight, digest)
				}
				shard.mu.Unlock()
				close(call.done)
			}()
			var uri string
			uri, err = s.writer.AddImageWithOptions(ctx, raw, &xpsgo.AddImageOptions{Deduplicate: false})
			if err == nil {
				entry = xpsExportImage{uri: uri, viewboxW: vbW, viewboxH: vbH}
			}
		}()
		return entry, err
	}
}

// addGoImage 按压缩选项将Go图像编码为PNG或JPEG并去重写入流式写出器
// 入参: ctx 取消Context, img 像素图像
// 返回: xpsExportImage 图像信息, error 编码或写入错误
func (s *xpsStreamSession) addGoImage(ctx context.Context, img image.Image) (xpsExportImage, error) {
	b := img.Bounds()
	fw, fh := float64(b.Dx()), float64(b.Dy())
	var buf bytes.Buffer
	opaque := pdfImageOpaque(img)
	if s.compression.Mode == CompressionLossy && opaque {
		quality := s.compression.ImageQuality()
		if quality <= 0 {
			quality = 85
		}
		if err := gfxgo.EncodeJPEGContext(ctx, &buf, img, gfxgo.JPEGEncodeOptions{Quality: quality, OptimizeCoding: true}); err == nil {
			return s.addRawImage(ctx, buf.Bytes(), fw, fh)
		}
		buf.Reset()
	}
	level := 5
	if s.compression.Mode == CompressionLossless {
		level = 6
	}
	if err := gfxgo.EncodePNGContext(ctx, &buf, img, gfxgo.PNGEncodeOptions{CompressionLevel: level, Workers: 1, Encoder: s.pngEncoder, KnownOpaque: opaque}); err != nil {
		return xpsExportImage{}, err
	}
	return s.addRawImage(ctx, buf.Bytes(), fw, fh)
}
