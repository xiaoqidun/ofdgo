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
	"archive/zip"
	"bytes"
	"compress/zlib"
	"context"
	"crypto"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"math"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"github.com/xiaoqidun/gfxgo"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	"github.com/xiaoqidun/ooxgo"
	"github.com/xiaoqidun/pdfgo"
)

// ooxDirectPDFRawImageMaxEntries 限制单次OOX直出PDF会话解码前原始图像单飞缓存条目上限
const ooxDirectPDFRawImageMaxEntries = 512

// ooxDirectRenderConfig 汇总从ConvertOptions与RendererOptions解析出的OOX直通渲染参数
type ooxDirectRenderConfig struct {
	renderer           *Renderer
	dpi                float64
	transparentBG      bool
	htmlOptions        HTMLOptions
	useDefaultBackends bool
	hasOnPageText      bool
	outPassword        []byte
}

// ooxDirectPDFImageRef 保存已写入流式PDF的去重图像XObject名称、引用与像素尺寸
type ooxDirectPDFImageRef struct {
	name pdfgo.Name
	ref  pdfgo.Reference
	w    int
	h    int
}

// ooxDirectPDFImageKey 按图像内容摘要、透明度与目标压缩尺寸区分跨页复用PDF图像XObject
type ooxDirectPDFImageKey struct {
	sum     [32]byte
	targetW int
	targetH int
	alpha   bool
}

// ooxDirectPDFPageLink 描述页面中待绑定至最终PDF页面引用的超链接热区
type ooxDirectPDFPageLink struct {
	rectPt     gfxgo.Rect
	uri        string
	targetPage int
	targetYPt  float64
}

// ooxDirectPDFCompiledPage 保存单页OOX场景编译与Flate预压缩后的PDF输出载荷
type ooxDirectPDFCompiledPage struct {
	widthPt          float64
	heightPt         float64
	compressed       []byte
	resources        *codecpdf.ContentResources
	usesTransparency bool
	links            []ooxDirectPDFPageLink
	err              error
}

// ooxDirectPDFClip 保存已变换至PDF毫米坐标系的裁剪路径及其绕数填充规则
type ooxDirectPDFClip struct {
	path gfxgo.Path
	rule gfxgo.FillRule
}

// ooxDirectPDFFontCall 保存同一字体切片在多工作协程并发解析时的并发去重状态
type ooxDirectPDFFontCall struct {
	done chan struct{}
	src  *codecpdf.FontSource
}

// ooxDirectPDFBlendGS 保存按PDF混合模式去重分配的ExtGState名称、对象引用与模式名
type ooxDirectPDFBlendGS struct {
	name pdfgo.Name
	ref  pdfgo.Reference
	bm   pdfgo.Name
}

// ooxDirectPDFRawImageKey 按原始图像字节摘要、长度与目标降采样尺寸在解码前去重
type ooxDirectPDFRawImageKey struct {
	sum     [32]byte
	length  int
	targetW int
	targetH int
}

// ooxDirectPDFRawImageCall 合并并发页对同一原始图像的首次解码、探测与PDF写出请求
type ooxDirectPDFRawImageCall struct {
	done chan struct{}
	ref  ooxDirectPDFImageRef
	err  error
}

// ooxDirectPDFSession 协调OOX直出PDF全流程的共享字体子集、图像去重、图形资源与并发流式写入
type ooxDirectPDFSession struct {
	sw             *pdfgo.StreamWriter
	fonts          *codecpdf.FontRegistry
	graphics       *codecpdf.GraphicResourceRegistry
	fontCache      *ooxgo.FontCache
	fontDigests    *ooxFontDigestCache
	warnings       *ooxWarningCollector
	compression    CompressionOptions
	pdfComp        pdfgo.CompressionOptions
	compressLevel  int
	fallbackDPI    float64
	writeMu        sync.Mutex
	writeErr       error
	fontMu         sync.RWMutex
	fontSources    map[ooxFontKey]*codecpdf.FontSource
	fontByPtr      map[ooxFontPtrKey]*codecpdf.FontSource
	fontFlight     map[ooxFontPtrKey]*ooxDirectPDFFontCall
	fontOTMeta     map[[32]byte]*ooxFontOTMeta
	fontDataKeep   [][]byte
	blendMu        sync.Mutex
	blendGSMap     map[pdfgo.Name]ooxDirectPDFBlendGS
	pendingBlendGS []ooxDirectPDFBlendGS
	imageMu        sync.Mutex
	images         map[ooxDirectPDFImageKey]ooxDirectPDFImageRef
	rawImageMu     sync.Mutex
	rawImages      map[ooxDirectPDFRawImageKey]ooxDirectPDFImageRef
	rawImageFlight map[ooxDirectPDFRawImageKey]*ooxDirectPDFRawImageCall
	imageSeq       int
	formSeq        int
}

// ooxDirectPDFPageBuilder 维护单页PageScene到PDF内容流编译期间的坐标系、裁剪栈、分段混合流与链接收集状态
type ooxDirectPDFPageBuilder struct {
	ctx        context.Context
	session    *ooxDirectPDFSession
	cb         *codecpdf.ContentBuilder
	isForm     bool
	sceneBg    gfxgo.Color
	streamBuf  []byte
	mergedRes  *codecpdf.ContentResources
	usedBlend  bool
	widthPt    float64
	heightPt   float64
	ptToPDFMM  gfxgo.Matrix
	links      []ooxDirectPDFPageLink
	localFonts map[ooxFontPtrKey]*codecpdf.FontSource
	localOT    map[*codecpdf.FontSource]*ooxFontOTMeta
	glyphBuf   []codecpdf.TextGlyph
	clipMarks  []codecpdf.TextScopeMark
}

// ooxDirectResolveRenderConfig 解析ConvertOptions与RendererOptions中的渲染参数供直通分流判定
// 入参: rt 运行时策略, options 转换选项
// 返回: ooxDirectRenderConfig 汇总后的直通配置, error 兼容选项校验错误
func ooxDirectResolveRenderConfig(rt *Runtime, options ConvertOptions) (ooxDirectRenderConfig, error) {
	if rt == nil {
		rt, _ = NewRuntime(RuntimeOptions{})
	}
	r := NewRenderer(&Reader{runtime: rt}, options.RendererOptions...)
	if err := r.compatibility.Validate(); err != nil {
		_ = r.Close()
		return ooxDirectRenderConfig{}, err
	}
	if options.Backends != nil {
		WithRenderBackends(*options.Backends)(r)
	}
	htmlOpts := r.HTML()
	if htmlOptionsActive(options.HTML) {
		htmlOpts = cloneHTMLOptions(options.HTML)
	}
	dpi := r.dpi
	if !finite(dpi) || dpi <= 0 {
		dpi = 300.0
	}
	return ooxDirectRenderConfig{
		renderer:           r,
		dpi:                dpi,
		transparentBG:      r.transparentBackground,
		htmlOptions:        htmlOpts,
		useDefaultBackends: ooxBackendsAreDefault(r.backends) && !r.rasterDisabled,
		hasOnPageText:      r.OnPageText != nil,
		outPassword:        slices.Clone(r.outputPassword),
	}, nil
}

// ooxDirectFinalizeReport 汇总诊断警告与数字签名到转换报告
// 入参: ctx 取消上下文, report 转换报告指针, rd ooxgo阅读器, warnings 诊断收集器, ooxImport Office导入选项
func ooxDirectFinalizeReport(ctx context.Context, report *ConvertReport, rd *ooxgo.Reader, warnings *ooxWarningCollector, ooxImport OOXImportOptions) {
	if warnings != nil {
		ooxWarnMacros(rd, warnings)
		if list := warnings.drain(); len(list) > 0 {
			report.Warnings = append(report.Warnings, list...)
		}
	}
	if sigs := ooxCollectSignatures(ctx, rd, ooxImport.SignatureVerifyOptions, ooxImport.SignatureRevocationVerifier); len(sigs) > 0 {
		report.Signatures = sigs
	}
}

// ooxInjectSVGCreatorMetadata 在SVG根元素开标签后注入OFDGo制作软件元数据块
// 入参: raw 原始SVG字节切片
// 返回: []byte 注入metadata后的SVG字节切片
func ooxInjectSVGCreatorMetadata(raw []byte) []byte {
	if len(raw) == 0 || bytes.Contains(raw, []byte(ofdCreator)) {
		return raw
	}
	svgIdx := bytes.Index(raw, []byte("<svg"))
	if svgIdx < 0 {
		return raw
	}
	closeRel := bytes.IndexByte(raw[svgIdx:], '>')
	if closeRel < 0 {
		return raw
	}
	insertAt := svgIdx + closeRel + 1
	out := make([]byte, 0, len(raw)+len(svgCreatorMetadata))
	out = append(out, raw[:insertAt]...)
	out = append(out, svgCreatorMetadata...)
	out = append(out, raw[insertAt:]...)
	return out
}

// ooxDirectJPEGQuality 根据压缩选项映射直出JPEG的画质参数
// 入参: comp 压缩选项
// 返回: int JPEG画质(1..100)
func ooxDirectJPEGQuality(comp CompressionOptions) int {
	if comp.Mode == CompressionLossy {
		return comp.ImageQuality()
	}
	return 95
}

// ooxDirectEffectiveDPI 根据已校验渲染器DPI与有损压缩目标DPI计算最终光栅分辨率
// 入参: baseDPI 渲染器基准DPI, comp 压缩选项
// 返回: float64 生效光栅DPI
func ooxDirectEffectiveDPI(baseDPI float64, comp CompressionOptions) float64 {
	dpi := baseDPI
	if comp.Mode == CompressionLossy {
		if target := float64(comp.ImageDPI()); target > 0 && target < dpi {
			dpi = target
		}
	}
	return dpi
}

// runOOXDirectPages 按需通过ooxgo.Renderer.Fork滑窗并发执行单页直通任务并按页序消费，单核、WASM或Fork失败时自动串行回退
// 入参: ctx 取消上下文, base 基础ooxgo渲染器, indices 零基页索引切片, minParallel 启用并发的最小页数, errLabel 页失败错误前缀, workerErrMsg 工作Goroutine异常退出提示, makeWorker Goroutine局部状态与单页处理构造器, consume 按页序消费回调
// 返回: error 首个执行、消费或取消错误
func runOOXDirectPages[T any](
	ctx context.Context,
	base *ooxgo.Renderer,
	indices []int,
	minParallel int,
	errLabel string,
	workerErrMsg string,
	makeWorker func() (func(context.Context, *ooxgo.Renderer, int) (T, error), func()),
	consume func(pos, srcIdx int, val T) error,
) error {
	return runOOXDirectPagesWithWorkers(ctx, base, indices, minParallel, 0, errLabel, workerErrMsg, makeWorker, consume)
}

// runOOXDirectPagesWithWorkers 按指定页面并发上限通过ooxgo.Renderer.Fork滑窗并发执行单页直通任务并按页序消费
// 入参: ctx 取消上下文, base 基础ooxgo渲染器, indices 零基页索引切片, minParallel 启用并发的最小页数, maxWorkers 页面并发上限(<=0使用默认可用核数), errLabel 页失败错误前缀, workerErrMsg 工作Goroutine异常退出提示, makeWorker Goroutine局部状态与单页处理构造器, consume 按页序消费回调
// 返回: error 首个执行、消费或取消错误
func runOOXDirectPagesWithWorkers[T any](
	ctx context.Context,
	base *ooxgo.Renderer,
	indices []int,
	minParallel int,
	maxWorkers int,
	errLabel string,
	workerErrMsg string,
	makeWorker func() (func(context.Context, *ooxgo.Renderer, int) (T, error), func()),
	consume func(pos, srcIdx int, val T) error,
) error {
	runSerial := func() error {
		process, cleanup := makeWorker()
		defer cleanup()
		for i, srcIdx := range indices {
			if err := ctx.Err(); err != nil {
				return err
			}
			val, err := process(ctx, base, srcIdx)
			if err != nil {
				return fmt.Errorf("%s %d: %w", errLabel, srcIdx+1, err)
			}
			if err := consume(i, srcIdx, val); err != nil {
				return err
			}
		}
		return nil
	}
	workers := 1
	if len(indices) >= minParallel && runtime.GOOS != "js" && runtime.GOARCH != "wasm" {
		limit := conversionWorkers(ctx)
		if maxWorkers > 0 && maxWorkers < limit {
			limit = maxWorkers
		}
		workers = min(len(indices), limit)
	}
	if workers <= 1 {
		return runSerial()
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	forked := make([]*ooxgo.Renderer, 0, workers)
	for range workers {
		fr, fErr := base.Fork(runCtx)
		if fErr != nil {
			for _, opened := range forked {
				_ = opened.Close()
			}
			forked = nil
			break
		}
		forked = append(forked, fr)
	}
	if len(forked) == 0 {
		cancel()
		return runSerial()
	}
	defer func() {
		for _, fr := range forked {
			_ = fr.Close()
		}
	}()
	type pageJob struct {
		pos    int
		srcIdx int
	}
	type pageRes struct {
		pos    int
		srcIdx int
		val    T
		err    error
	}
	window := min(len(indices), len(forked)+1)
	jobs := make(chan pageJob, window)
	results := make(chan pageRes, window)
	var wg sync.WaitGroup
	for _, fr := range forked {
		wg.Add(1)
		go func(localR *ooxgo.Renderer) {
			defer wg.Done()
			var curJob pageJob
			hasCur := false
			defer func() {
				if rv := recover(); rv != nil {
					pErr := fmt.Errorf("panic: %v", rv)
					if !hasCur {
						pErr = fmt.Errorf("worker panic: %v", rv)
					}
					select {
					case results <- pageRes{pos: curJob.pos, srcIdx: curJob.srcIdx, err: pErr}:
					case <-runCtx.Done():
					}
				}
			}()
			process, cleanup := makeWorker()
			defer cleanup()
			for job := range jobs {
				curJob = job
				hasCur = true
				if runCtx.Err() != nil {
					select {
					case results <- pageRes{pos: job.pos, srcIdx: job.srcIdx, err: runCtx.Err()}:
					case <-runCtx.Done():
					}
					continue
				}
				val, rErr := process(runCtx, localR, job.srcIdx)
				hasCur = false
				select {
				case results <- pageRes{pos: job.pos, srcIdx: job.srcIdx, val: val, err: rErr}:
				case <-runCtx.Done():
				}
			}
		}(fr)
	}
	go func() {
		wg.Wait()
		close(results)
	}()
	dispatched := 0
	jobsClosed := false
	closeJobs := func() {
		if !jobsClosed {
			close(jobs)
			jobsClosed = true
		}
	}
	ready := make(map[int]pageRes, window)
	var pipeErr error
	recordResult := func(res pageRes, ok bool) {
		if !ok {
			if pipeErr == nil {
				pipeErr = fmt.Errorf("%s", workerErrMsg)
			}
			closeJobs()
			return
		}
		if res.err != nil && pipeErr == nil {
			pipeErr = fmt.Errorf("%s %d: %w", errLabel, res.srcIdx+1, res.err)
			cancel()
			closeJobs()
		}
		ready[res.pos] = res
	}
	for nextPos := 0; nextPos < len(indices); nextPos++ {
		for !jobsClosed && dispatched < len(indices) && dispatched-nextPos < window {
			select {
			case jobs <- pageJob{pos: dispatched, srcIdx: indices[dispatched]}:
				dispatched++
			case res, ok := <-results:
				recordResult(res, ok)
			case <-ctx.Done():
				pipeErr = ctx.Err()
				cancel()
				closeJobs()
			}
			if pipeErr != nil {
				break
			}
		}
		if pipeErr != nil {
			break
		}
		if dispatched == len(indices) {
			closeJobs()
		}
		for {
			if _, ok := ready[nextPos]; ok {
				break
			}
			select {
			case res, ok := <-results:
				recordResult(res, ok)
			case <-ctx.Done():
				pipeErr = ctx.Err()
				cancel()
				closeJobs()
			}
			if pipeErr != nil {
				break
			}
		}
		if pipeErr != nil {
			break
		}
		res := ready[nextPos]
		delete(ready, nextPos)
		if res.err != nil {
			pipeErr = fmt.Errorf("%s %d: %w", errLabel, res.srcIdx+1, res.err)
			break
		}
		if err := consume(res.pos, res.srcIdx, res.val); err != nil {
			pipeErr = err
			break
		}
	}
	cancel()
	closeJobs()
	for range results {
	}
	return pipeErr
}

// convertOOXDirect 在Convert中对OOX源文档分流至直出渲染、直出PDF与同格式无损直通三大通道
// 入参: ctx 取消上下文, input 随机输入源, size 输入字节数, writer 输出流, format 目标格式, options 转换选项, rt 生效运行时, password 源解密口令, decrypter 证书私钥解密器, outPassword 输出加密口令, encryptedOOX 源是否加密, report 转换报告模板, progress 进度回调
// 返回: bool 是否已由直通通道完成处理, ConvertReport 转换报告, error 错误信息
func convertOOXDirect(ctx context.Context, input *Input, size int64, writer io.Writer, format string, options ConvertOptions, rt *Runtime, password []byte, decrypter crypto.Decrypter, outPassword []byte, encryptedOOX bool, report ConvertReport, progress func(string, int, int) error) (bool, ConvertReport, error) {
	cfg, err := ooxDirectResolveRenderConfig(rt, options)
	if err != nil {
		return true, report, err
	}
	defer cfg.release()
	if len(outPassword) == 0 && len(cfg.outPassword) > 0 {
		if !formatSupportsPasswordEncryption(format) {
			return true, report, fmt.Errorf("output format %s does not support encryption: %w", format, ErrEncryptionPolicyRequired)
		}
		outPassword = cfg.outPassword
	}
	if !cfg.useDefaultBackends || cfg.hasOnPageText {
		return false, report, nil
	}
	switch format {
	case FormatPNG, FormatJPG, FormatSVG, FormatTXT, FormatHTML:
		rep, rErr := convertOOXDirectRender(ctx, input, size, writer, format, options, rt, cfg, password, decrypter, report, progress)
		return true, rep, rErr
	case FormatPDF:
		rep, pErr := ooxDirectToPDF(ctx, input, size, writer, options, rt, cfg, password, decrypter, outPassword, report, progress)
		return true, rep, pErr
	case FormatDOCX, FormatXLSX, FormatPPTX:
		return convertOOXSameFormatDirect(ctx, input, size, writer, format, options, rt, cfg, password, decrypter, outPassword, encryptedOOX, report, progress)
	default:
		return false, report, nil
	}
}

// ooxDirectMapPPTXLoadedSlideIndices 将PagesInfo逻辑页列表映射为已加载幻灯片与SlideTimeline对应的零基下标
// 入参: infos 逻辑页元数据切片
// 返回: []int 与infos等长的已加载幻灯片下标切片，无法匹配项为-1
func ooxDirectMapPPTXLoadedSlideIndices(infos []ooxgo.PageInfo) []int {
	out := make([]int, len(infos))
	byPart := make(map[string]int, len(infos))
	byOrig := make(map[int]int, len(infos))
	nextIdx := 0
	for i, info := range infos {
		if part := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(info.PartPath), "/")); part != "" {
			if idx, ok := byPart[part]; ok {
				out[i] = idx
				continue
			}
			byPart[part] = nextIdx
			if info.SlideIndex >= 0 {
				byOrig[info.SlideIndex] = nextIdx
			}
			out[i] = nextIdx
			nextIdx++
			continue
		}
		if info.SlideIndex >= 0 {
			if idx, ok := byOrig[info.SlideIndex]; ok {
				out[i] = idx
				continue
			}
			byOrig[info.SlideIndex] = nextIdx
			out[i] = nextIdx
			nextIdx++
			continue
		}
		out[i] = -1
	}
	return out
}

// ooxDirectResolveAutoHTMLMode 为OOX直出HTML在HTMLModeAuto下按最新ooxgo规则统一判定目标模式，兼容跳过隐藏页后的幻灯片索引映射
// 入参: ctx 取消上下文, rd ooxgo阅读器, format 源文档格式, indices 选中的零基页索引列表
// 返回: ooxgo.HTMLMode 统一后的HTML导出模式
func ooxDirectResolveAutoHTMLMode(ctx context.Context, rd *ooxgo.Reader, format string, indices []int) ooxgo.HTMLMode {
	if format != FormatPPTX || rd == nil || len(indices) == 0 {
		return ooxgo.HTMLModeFixed
	}
	if len(indices) > 1 {
		return ooxgo.HTMLModeSlides
	}
	infos, err := rd.PagesInfo(ctx)
	if err != nil || indices[0] < 0 || indices[0] >= len(infos) {
		return ooxgo.HTMLModeFixed
	}
	info := infos[indices[0]]
	if info.IsNotes {
		return ooxgo.HTMLModeFixed
	}
	loadedMap := ooxDirectMapPPTXLoadedSlideIndices(infos)
	loadedIdx := loadedMap[indices[0]]
	if loadedIdx < 0 {
		return ooxgo.HTMLModeFixed
	}
	if tl, tlErr := rd.SlideTimeline(ctx, loadedIdx); tlErr == nil && tl != nil {
		if len(tl.Tracks) > 0 || len(tl.ClickSteps) > 0 || tl.Transition != nil {
			return ooxgo.HTMLModeSlides
		}
	}
	if pres, pErr := rd.PresentationContext(ctx); pErr == nil && pres != nil && loadedIdx < len(pres.Slides) && pres.Slides[loadedIdx] != nil && pres.Slides[loadedIdx].Transition != nil {
		return ooxgo.HTMLModeSlides
	}
	return ooxgo.HTMLModeFixed
}

// ooxDirectSlideHasMediaElement 递归判断幻灯片或备注页元素树中是否包含图片、音视频或矢量媒体内容
// 入参: elems 元素切片
// 返回: bool 是否包含关联媒体或图形元素
func ooxDirectSlideHasMediaElement(elems []*ooxgo.SlideElement) bool {
	for _, el := range elems {
		if el == nil || el.Hidden {
			continue
		}
		if el.Kind == "image" || el.Kind == "picture" || el.Kind == "media" || el.Kind == "audio" || el.Kind == "video" || el.Kind == "chart" || el.Kind == "table" || el.Kind == "ole" || len(el.ImageData) > 0 || len(el.SVGData) > 0 || el.Media != nil || el.Table != nil || el.Chart != nil || el.SmartArt != nil {
			return true
		}
		for i := range el.Children {
			if ooxDirectSlideHasMediaElement([]*ooxgo.SlideElement{&el.Children[i]}) {
				return true
			}
		}
	}
	return false
}

// ooxDirectResolveHTMLIncludeNotes 在PPTX开启备注页与HTML备注时精细区分备注页、批注与流式关联媒体
// 入参: ctx 取消上下文, rd ooxgo阅读器, format 源格式, mode 生效HTML模式, includeNotesSlides 是否包含独立备注页, wantIncludeNotes 调用方HTML.IncludeNotes设置, subPages 当前导出的逻辑页切片
// 返回: bool 是否向下游开启IncludeNotes
func ooxDirectResolveHTMLIncludeNotes(ctx context.Context, rd *ooxgo.Reader, format string, mode ooxgo.HTMLMode, includeNotesSlides, wantIncludeNotes bool, subPages []int) bool {
	if !wantIncludeNotes {
		return false
	}
	if format != FormatPPTX || !includeNotesSlides || rd == nil {
		return true
	}
	if mode == ooxgo.HTMLModeFlow {
		return true
	}
	infos, err := rd.PagesInfo(ctx)
	if err != nil || len(infos) == 0 {
		return true
	}
	pres, pErr := rd.PresentationContext(ctx)
	if pErr != nil || pres == nil {
		return true
	}
	loadedMap := ooxDirectMapPPTXLoadedSlideIndices(infos)
	notesPageCovered := make(map[int]bool)
	slideSelected := make(map[int]bool)
	slideInfoHasNotes := make(map[int]bool)
	for _, idx := range subPages {
		if idx < 0 || idx >= len(infos) {
			continue
		}
		info := infos[idx]
		loadedIdx := loadedMap[idx]
		if loadedIdx < 0 {
			continue
		}
		if info.IsNotes {
			notesPageCovered[loadedIdx] = true
		} else {
			slideSelected[loadedIdx] = true
			if info.HasNotes {
				slideInfoHasNotes[loadedIdx] = true
			}
		}
	}
	for loadedIdx := range slideSelected {
		if loadedIdx < 0 || loadedIdx >= len(pres.Slides) || pres.Slides[loadedIdx] == nil {
			continue
		}
		sl := pres.Slides[loadedIdx]
		if len(sl.Comments) > 0 {
			return true
		}
		if (slideInfoHasNotes[loadedIdx] || sl.HasNotes() || ooxDirectSlideHasMediaElement(sl.NotesElements)) && !notesPageCovered[loadedIdx] {
			return true
		}
	}
	return false
}

// convertOOXDirectRender 执行OOX到PNG/JPG/SVG/TXT/HTML的全链路直通输出，不再绕道构建OFD编辑器
// 入参: ctx 取消上下文, input 随机输入源, size 输入字节数, writer 输出流, format 目标格式, options 转换选项, rt 运行时策略, cfg 直通渲染配置, password 源解密口令, decrypter 证书解密器, report 转换报告模板, progress 进度回调
// 返回: ConvertReport 转换报告, error 转换错误
func convertOOXDirectRender(ctx context.Context, input *Input, size int64, writer io.Writer, format string, options ConvertOptions, rt *Runtime, cfg ooxDirectRenderConfig, password []byte, decrypter crypto.Decrypter, report ConvertReport, progress func(string, int, int) error) (ConvertReport, error) {
	warnings := newOOXWarningCollector()
	fontCache, fontOpts, hasCustomFonts, closeFontCache := ooxResolveFontCache(rt, cfg.renderer)
	if closeFontCache != nil {
		defer closeFontCache()
	}
	includeNotes := options.OOXImport.IncludeNotesSlides
	openOpts := ooxBuildOpenOptions(rt, input, password, decrypter, options.Strict, options.SkipHiddenSlides, includeNotes, options.OOXImport, fontCache, fontOpts, hasCustomFonts, warnings)
	openOpts = append(openOpts, ooxOpenTuningOptions(ctx, rt, true)...)
	ooxDoc, err := ooxgo.OpenContext(ctx, input, size, openOpts...)
	if err != nil {
		return report, wrapOOXOpenError(err, len(password) > 0 || decrypter != nil)
	}
	defer ooxDoc.Close()
	if actual := ooxFormatString(ooxDoc.Format()); actual != "" {
		report.InputFormat = actual
	}
	totalPages, err := ooxDoc.PageCount(ctx)
	if err != nil {
		return report, fmt.Errorf("read Office page count: %w", err)
	}
	if totalPages <= 0 {
		return report, fmt.Errorf("Office document contains no pages")
	}
	indices, err := resolveConvertPageIndices(totalPages, options.Pages, options.PageRange)
	if err != nil {
		return report, err
	}
	report.Pages = len(indices)
	if err := progress("pages", len(indices), len(indices)); err != nil {
		return report, err
	}
	dpi := ooxDirectEffectiveDPI(cfg.dpi, options.Compression)
	renderOpts := ooxgo.RenderOptions{
		DPI:                 dpi,
		PNGCompressionLevel: options.Compression.pngLevel(),
		JPEGQuality:         ooxDirectJPEGQuality(options.Compression),
		SceneOutlineMode:    ooxgo.SceneOutlineSkip,
	}
	if cfg.transparentBG && format == FormatPNG {
		tr := gfxgo.Transparent
		renderOpts.Background = &tr
	}
	ooxRenderer, err := ooxgo.NewRenderer(ooxDoc, renderOpts)
	if err != nil {
		return report, err
	}
	defer ooxRenderer.Close()
	countingWriter := convertWriter{ctx: ctx, writer: writer, count: &report.Bytes}
	bufferedOut, flushOut, releaseOut := acquireConvertOutput(writer, countingWriter)
	defer releaseOut()
	switch format {
	case FormatTXT:
		if err := progress("export", 0, len(indices)); err != nil {
			return report, err
		}
		written := false
		for i, pageIdx := range indices {
			if err := ctx.Err(); err != nil {
				return report, err
			}
			pt, tErr := ooxRenderer.PageText(ctx, pageIdx)
			if tErr != nil {
				return report, fmt.Errorf("export page %d: %w", pageIdx+1, tErr)
			}
			text := ""
			if pt != nil {
				text = pt.Text
			}
			if text != "" {
				if written {
					if _, wErr := io.WriteString(bufferedOut, "\n"); wErr != nil {
						return report, wErr
					}
				}
				if _, wErr := io.WriteString(bufferedOut, text); wErr != nil {
					return report, wErr
				}
				written = true
			}
			if err := progress("export", i+1, len(indices)); err != nil {
				return report, err
			}
		}
	case FormatHTML:
		htmlOpts := cfg.htmlOptions
		ooxMode := ooxgo.HTMLModeAuto
		switch htmlOpts.Mode {
		case HTMLModeFixed:
			ooxMode = ooxgo.HTMLModeFixed
		case HTMLModeFlow:
			ooxMode = ooxgo.HTMLModeFlow
		case HTMLModeSlides:
			ooxMode = ooxgo.HTMLModeSlides
		}
		var includeOutlinePtr *bool
		if htmlOpts.IncludeOutline != nil {
			v := *htmlOpts.IncludeOutline
			includeOutlinePtr = &v
		}
		var interactivePtr *bool
		if htmlOpts.InteractiveAnimations != nil {
			v := *htmlOpts.InteractiveAnimations
			interactivePtr = &v
		}
		if options.PageOutput != nil && ooxMode == ooxgo.HTMLModeAuto {
			ooxMode = ooxDirectResolveAutoHTMLMode(ctx, ooxDoc, report.InputFormat, indices)
		}
		writeSingleOrMultiHTML := func(target io.Writer, subPages []int) error {
			effectiveMode := ooxMode
			if effectiveMode == ooxgo.HTMLModeAuto {
				effectiveMode = ooxDirectResolveAutoHTMLMode(ctx, ooxDoc, report.InputFormat, subPages)
			}
			includeNotesPanel := ooxDirectResolveHTMLIncludeNotes(ctx, ooxDoc, report.InputFormat, effectiveMode, includeNotes, htmlOpts.IncludeNotes, subPages)
			return ooxRenderer.ExportHTML(ctx, target, ooxgo.HTMLOptions{
				Title:                 htmlOpts.Title,
				Lang:                  htmlOpts.Lang,
				Mode:                  effectiveMode,
				Generator:             ofdCreator,
				IncludeOutline:        includeOutlinePtr,
				IncludeNotes:          includeNotesPanel,
				InteractiveAnimations: interactivePtr,
				AutoPlayMs:            htmlOpts.AutoPlayMs,
				Pages:                 subPages,
				Embed:                 htmlOpts.Embed,
				SVGOptions: ooxgo.SVGOptions{
					TextAsPath: htmlOpts.TextAsPath,
				},
			})
		}
		if options.PageOutput != nil {
			for i, pageIdx := range indices {
				if err := progress("export", i, len(indices)); err != nil {
					return report, err
				}
				if err := options.PageOutput(pageIdx, func(output io.Writer) error {
					return writeSingleOrMultiHTML(convertWriter{ctx: ctx, writer: output, count: &report.Bytes}, []int{pageIdx})
				}); err != nil {
					return report, fmt.Errorf("export page %d: %w", pageIdx+1, err)
				}
			}
			if err := progress("export", len(indices), len(indices)); err != nil {
				return report, err
			}
		} else {
			if err := progress("export", 0, len(indices)); err != nil {
				return report, err
			}
			if err := writeSingleOrMultiHTML(bufferedOut, indices); err != nil {
				return report, err
			}
			if err := progress("export", len(indices), len(indices)); err != nil {
				return report, err
			}
		}
	default:
		if err := convertOOXDirectPagedFormat(ctx, ooxDoc, ooxRenderer, rt, indices, format, renderOpts, bufferedOut, &report, options.PageOutput, progress); err != nil {
			return report, err
		}
	}
	if flushOut != nil {
		if err := flushOut(); err != nil {
			return report, err
		}
	}
	ooxDirectFinalizeReport(ctx, &report, ooxDoc, warnings, options.OOXImport)
	return report, ctx.Err()
}

// ooxDirectEstimateCanvasBytes 按OOX首页尺寸与目标DPI估算单页光栅画布RGBA字节数
// 入参: ctx 取消上下文, doc ooxgo阅读器, indices 导出页索引, dpi 目标分辨率DPI
// 返回: int64 估算单页画布字节数
func ooxDirectEstimateCanvasBytes(ctx context.Context, doc *ooxgo.Reader, indices []int, dpi float64) int64 {
	if doc == nil || len(indices) == 0 || !finite(dpi) || dpi <= 0 {
		return 0
	}
	infos, err := doc.PagesInfo(ctx)
	if err != nil || indices[0] < 0 || indices[0] >= len(infos) {
		return 0
	}
	wPt, hPt := infos[indices[0]].Width, infos[indices[0]].Height
	if !finite(wPt) || !finite(hPt) || wPt <= 0 || hPt <= 0 {
		return 0
	}
	pxW := max(1, int64(math.Ceil(wPt*dpi/72.0)))
	pxH := max(1, int64(math.Ceil(hPt*dpi/72.0)))
	if pxW > math.MaxInt64/4/pxH {
		return math.MaxInt64 / 4
	}
	return pxW * pxH * 4
}

// convertOOXDirectPagedFormat 并行或串行直出OOX单页PNG/JPG/SVG并按需写入PageOutput或标准ZIP容器
// 光栅格式接入与OFD->PNG一致的页间/页内并行核数自适应协同调度
// 入参: ctx 取消上下文, ooxDoc ooxgo阅读器, ooxRenderer ooxgo渲染器, rt 生效运行时, indices 零基页索引, format 目标格式(png/jpg/svg), renderOpts 光栅渲染选项, writer ZIP输出流, report 转换报告指针, pageOutput 逐页回调, progress 进度回调
// 返回: error 导出或取消错误
func convertOOXDirectPagedFormat(ctx context.Context, ooxDoc *ooxgo.Reader, ooxRenderer *ooxgo.Renderer, rt *Runtime, indices []int, format string, renderOpts ooxgo.RenderOptions, writer io.Writer, report *ConvertReport, pageOutput func(int, func(io.Writer) error) error, progress func(string, int, int) error) error {
	pageWorkers := 0
	if (format == FormatPNG || format == FormatJPG) && runtime.GOOS != "js" && runtime.GOARCH != "wasm" {
		totalWorkers := conversionWorkers(ctx)
		memBudget := int64(defaultRasterParallelBudget)
		if rt != nil && rt.pool != nil {
			if lim := rt.pool.memoryLimit(); lim > 0 {
				memBudget = lim
			}
		}
		canvasBytes := ooxDirectEstimateCanvasBytes(ctx, ooxDoc, indices, renderOpts.DPI)
		pw, iw := planAdaptiveRasterWorkers(totalWorkers, len(indices), canvasBytes, memBudget, false)
		pageWorkers = pw
		renderOpts.Workers = iw
	}
	renderOne := func(runCtx context.Context, r *ooxgo.Renderer, pageIdx int, dst *bytes.Buffer) error {
		dst.Reset()
		switch format {
		case FormatPNG:
			metaW := &imageMetadataWriter{writer: dst, skip: 33, data: ofdPNGSoftwareTextChunk}
			return r.RenderPagePNGWithOptions(runCtx, pageIdx, metaW, renderOpts)
		case FormatJPG:
			metaW := &imageMetadataWriter{writer: dst, skip: 2, data: ofdJPEGXMPSegment}
			return r.RenderPageJPEGWithOptions(runCtx, pageIdx, metaW, renderOpts.JPEGQuality, renderOpts)
		case FormatSVG:
			var raw bytes.Buffer
			if err := r.RenderPageSVG(runCtx, pageIdx, &raw, ooxgo.SVGOptions{}); err != nil {
				return err
			}
			_, err := dst.Write(ooxInjectSVGCreatorMetadata(raw.Bytes()))
			return err
		default:
			return fmt.Errorf("unsupported direct paged format %s", format)
		}
	}
	var zw *zip.Writer
	digits := 1
	ext := format
	if pageOutput == nil {
		report.OutputFormat = OutputFormat{Value: "zip", Label: "ZIP", Extension: "zip", MIME: "application/zip"}
		zw = zip.NewWriter(writer)
		for n := len(indices); n >= 10; n /= 10 {
			digits++
		}
	}
	emitPage := func(pos, pageIdx int, data []byte) error {
		if pageOutput != nil {
			if err := progress("export", pos, len(indices)); err != nil {
				return err
			}
			if err := pageOutput(pageIdx, func(output io.Writer) error {
				_, wErr := io.Copy(convertWriter{ctx: ctx, writer: output, count: &report.Bytes}, bytes.NewReader(data))
				return wErr
			}); err != nil {
				return fmt.Errorf("export page %d: %w", pageIdx+1, err)
			}
			return nil
		}
		if err := progress("export", pos, len(indices)); err != nil {
			return err
		}
		method := zip.Deflate
		if format == FormatPNG || format == FormatJPG {
			method = zip.Store
		}
		fh := &zip.FileHeader{
			Name:   fmt.Sprintf("%0*d.%s", digits, pos+1, ext),
			Method: method,
		}
		fh.Modified = time.Now().UTC()
		entryW, err := zw.CreateHeader(fh)
		if err != nil {
			return err
		}
		if _, err := entryW.Write(data); err != nil {
			return err
		}
		return nil
	}
	if err := runOOXDirectPagesWithWorkers(ctx, ooxRenderer, indices, 2, pageWorkers, "export page", "Office direct export workers exited unexpectedly", func() (func(context.Context, *ooxgo.Renderer, int) ([]byte, error), func()) {
		var buf bytes.Buffer
		return func(runCtx context.Context, localR *ooxgo.Renderer, pageIdx int) ([]byte, error) {
			if err := renderOne(runCtx, localR, pageIdx, &buf); err != nil {
				return nil, err
			}
			return bytes.Clone(buf.Bytes()), nil
		}, func() {}
	}, emitPage); err != nil {
		return err
	}
	if zw != nil {
		if err := zw.Close(); err != nil {
			return err
		}
	}
	return progress("export", len(indices), len(indices))
}

// ooxFilterXLSXSheetNames 将SheetFilter列表映射为工作簿中的真实工作表名集合，优先精确匹配再委托ooxgo.MatchSheetName回退
// 入参: wb Excel工作簿模型, rawFilter 调用方指定的工作表筛选名列表
// 返回: map[string]bool 命中的真实工作表名集合
func ooxFilterXLSXSheetNames(wb *ooxgo.Workbook, rawFilter []string) map[string]bool {
	matched := make(map[string]bool)
	if wb == nil || len(wb.Sheets) == 0 || len(rawFilter) == 0 {
		return matched
	}
	for _, want := range rawFilter {
		foundExact := false
		for _, sh := range wb.Sheets {
			if sh != nil && sh.Name == want {
				matched[sh.Name] = true
				foundExact = true
			}
		}
		if foundExact {
			continue
		}
		for _, sh := range wb.Sheets {
			if sh != nil && ooxgo.MatchSheetName(sh.Name, want) {
				matched[sh.Name] = true
			}
		}
	}
	return matched
}

// ooxCanDirectSelectXLSXSheets 校验选中页码是否按递增顺序完整覆盖一张或多张整表，仅全表命中时允许无损整表直通
// 入参: ranges 工作表分页区间切片, pageIndices 选中的零基页索引, filterSheets 可选工作表名过滤集合, hasSheetFilter 是否启用工作表名过滤
// 返回: map[string]bool 需保留的工作表名集合, int 命中的总页数, bool 是否可无损整表直通
func ooxCanDirectSelectXLSXSheets(ranges []ooxgo.SheetPageRange, pageIndices []int, filterSheets map[string]bool, hasSheetFilter bool) (map[string]bool, int, bool) {
	if len(ranges) == 0 || len(pageIndices) == 0 {
		return nil, 0, false
	}
	pageSet := make(map[int]bool, len(pageIndices))
	for i, pi := range pageIndices {
		if i > 0 && pi <= pageIndices[i-1] {
			return nil, 0, false
		}
		pageSet[pi] = true
	}
	keepNames := make(map[string]bool)
	covered := 0
	for _, rg := range ranges {
		if rg.StartPage < 0 || rg.PageCount <= 0 {
			continue
		}
		hits := 0
		endPage := rg.StartPage + rg.PageCount
		for p := rg.StartPage; p < endPage; p++ {
			if pageSet[p] {
				hits++
			}
		}
		if hits == 0 {
			continue
		}
		if hits != rg.PageCount {
			return nil, 0, false
		}
		if hasSheetFilter && !filterSheets[rg.SheetName] {
			return nil, 0, false
		}
		keepNames[rg.SheetName] = true
		covered += hits
	}
	if len(keepNames) == 0 || covered != len(pageIndices) {
		return nil, 0, false
	}
	return keepNames, covered, true
}

// convertOOXSameFormatDirect 执行OOX同格式无损直通（支持改密、保留加密、改压缩、PPTX选页/隐藏页过滤与XLSX工作表/选页过滤）
// 入参: ctx 取消上下文, input 随机输入源, size 输入字节数, writer 输出流, format 目标格式, options 转换选项, rt 运行时策略, cfg 直通配置, password 源解密口令, decrypter 证书解密器, outPassword 输出加密口令, encryptedOOX 源是否加密, report 转换报告模板, progress 进度回调
// 返回: bool 是否已由同格式直通完成处理, ConvertReport 转换报告, error 错误信息
func convertOOXSameFormatDirect(ctx context.Context, input *Input, size int64, writer io.Writer, format string, options ConvertOptions, rt *Runtime, cfg ooxDirectRenderConfig, password []byte, decrypter crypto.Decrypter, outPassword []byte, encryptedOOX bool, report ConvertReport, progress func(string, int, int) error) (bool, ConvertReport, error) {
	warnings := newOOXWarningCollector()
	fontCache, fontOpts, hasCustomFonts, closeFontCache := ooxResolveFontCache(rt, cfg.renderer)
	if closeFontCache != nil {
		defer closeFontCache()
	}
	openOpts := ooxBuildOpenOptions(rt, input, password, decrypter, options.Strict, false, false, options.OOXImport, fontCache, fontOpts, hasCustomFonts, warnings)
	openOpts = append(openOpts, ooxOpenTuningOptions(ctx, rt, false)...)
	ooxDoc, err := ooxgo.OpenContext(ctx, input, size, openOpts...)
	if err != nil {
		return true, report, wrapOOXOpenError(err, len(password) > 0 || decrypter != nil)
	}
	defer ooxDoc.Close()
	actual := ooxFormatString(ooxDoc.Format())
	if actual != "" {
		report.InputFormat = actual
	}
	if actual != format {
		return false, report, nil
	}
	if options.FontMode != FontKeep || options.Compression.Mode == CompressionLossy || ooxExportOptionsActive(options.OOXExport) || ooxImportTransformsSameFormat(actual, options.OOXImport) {
		return false, report, nil
	}
	hasPageSelect := options.Pages != nil || strings.TrimSpace(options.PageRange) != ""
	hasSheetFilter := actual == FormatXLSX && len(options.OOXImport.SheetFilter) > 0
	if actual == FormatDOCX && hasPageSelect {
		return false, report, nil
	}
	compLevel, hasCompLevel := options.Compression.zipFlateLevel()
	var writeOpts []ooxgo.WriteOption
	if hasCompLevel {
		writeOpts = append(writeOpts, ooxgo.WithCompressionLevel(compLevel))
	}
	if len(outPassword) > 0 {
		encPwd := slices.Clone(outPassword)
		defer clear(encPwd)
		writeOpts = append(writeOpts, ooxgo.WithEncryption(ooxgo.EncryptionOptions{
			Password: encPwd,
		}))
	}
	canSkipUnchanged := !hasPageSelect && !hasSheetFilter && !(actual == FormatPPTX && options.SkipHiddenSlides) && !encryptedOOX && !hasCompLevel && len(outPassword) == 0
	if options.SkipUnchanged && canSkipUnchanged {
		pageCount, pErr := ooxDoc.PageCount(ctx)
		if pErr != nil {
			return true, report, pErr
		}
		report.Pages = pageCount
		report.Unchanged = true
		ooxDirectFinalizeReport(ctx, &report, ooxDoc, warnings, options.OOXImport)
		return true, report, ctx.Err()
	}
	if writer == nil {
		return true, report, fmt.Errorf("missing output writer")
	}
	countingWriter := convertWriter{ctx: ctx, writer: writer, count: &report.Bytes}
	bufferedOut, flushOut, releaseOut := acquireConvertOutput(writer, countingWriter)
	defer releaseOut()
	switch {
	case actual == FormatPPTX && (hasPageSelect || options.SkipHiddenSlides):
		pres, pErr := ooxDoc.PresentationContext(ctx)
		if pErr != nil {
			return true, report, pErr
		}
		visIndices := make([]int, 0, len(pres.Slides))
		for i, sl := range pres.Slides {
			if options.SkipHiddenSlides && sl != nil && sl.Hidden {
				continue
			}
			visIndices = append(visIndices, i)
		}
		if len(visIndices) == 0 {
			return true, report, fmt.Errorf("Office document contains no pages")
		}
		keptVis, err := resolveConvertPageIndices(len(visIndices), options.Pages, options.PageRange)
		if err != nil {
			return true, report, err
		}
		keepOrig := make(map[int]bool, len(keptVis))
		for _, vIdx := range keptVis {
			keepOrig[visIndices[vIdx]] = true
		}
		for i := len(pres.Slides) - 1; i >= 0; i-- {
			if !keepOrig[i] {
				if err := pres.DeleteSlide(i); err != nil {
					return true, report, err
				}
			}
		}
		report.Pages = len(pres.Slides)
		if err := progress("write", 0, report.Pages); err != nil {
			return true, report, err
		}
		allWriteOpts := append([]ooxgo.WriteOption{ooxgo.WithPreserveOriginalParts(true)}, writeOpts...)
		if _, err := pres.WriteToContext(ctx, bufferedOut, allWriteOpts...); err != nil {
			return true, report, err
		}
	case actual == FormatXLSX && (hasPageSelect || hasSheetFilter):
		totalPages, pErr := ooxDoc.PageCount(ctx)
		if pErr != nil {
			return true, report, pErr
		}
		var pageIndices []int
		if hasPageSelect {
			pageIndices, err = resolveConvertPageIndices(totalPages, options.Pages, options.PageRange)
			if err != nil {
				return true, report, err
			}
		}
		wb, wErr := ooxDoc.WorkbookContext(ctx)
		if wErr != nil {
			return true, report, wErr
		}
		sheetRanges, rErr := ooxDoc.SheetPageRanges(ctx)
		if hasPageSelect && rErr != nil {
			return true, report, rErr
		}
		keepNames := make(map[string]bool)
		if hasSheetFilter {
			keepNames = ooxFilterXLSXSheetNames(wb, options.OOXImport.SheetFilter)
		}
		coveredPages := 0
		if hasPageSelect {
			exactKeep, exactPages, okDirect := ooxCanDirectSelectXLSXSheets(sheetRanges, pageIndices, keepNames, hasSheetFilter)
			if !okDirect {
				return false, report, nil
			}
			keepNames = exactKeep
			coveredPages = exactPages
		}
		if len(keepNames) == 0 {
			return true, report, fmt.Errorf("no sheets selected")
		}
		for i := len(wb.Sheets) - 1; i >= 0; i-- {
			if sh := wb.Sheets[i]; sh != nil && !keepNames[sh.Name] {
				if err := wb.DeleteSheet(sh.Name); err != nil {
					return true, report, err
				}
			}
		}
		if hasPageSelect {
			report.Pages = coveredPages
		} else {
			keptPages := 0
			for _, rg := range sheetRanges {
				if keepNames[rg.SheetName] && rg.PageCount > 0 {
					keptPages += rg.PageCount
				}
			}
			if keptPages > 0 {
				report.Pages = keptPages
			} else if totalPages > 0 {
				report.Pages = totalPages
			} else {
				report.Pages = len(wb.Sheets)
			}
		}
		if err := progress("write", 0, report.Pages); err != nil {
			return true, report, err
		}
		allWriteOpts := append([]ooxgo.WriteOption{ooxgo.WithPreserveOriginalParts(true)}, writeOpts...)
		if _, err := wb.WriteToContext(ctx, bufferedOut, allWriteOpts...); err != nil {
			return true, report, err
		}
	default:
		pageCount, pErr := ooxDoc.PageCount(ctx)
		if pErr != nil {
			return true, report, pErr
		}
		report.Pages = pageCount
		if err := progress("write", 0, report.Pages); err != nil {
			return true, report, err
		}
		switch {
		case !encryptedOOX && !hasCompLevel && len(outPassword) == 0:
			if _, err := io.Copy(bufferedOut, io.NewSectionReader(input, 0, size)); err != nil {
				return true, report, err
			}
			report.Unchanged = true
		case !encryptedOOX && !hasCompLevel && len(outPassword) > 0:
			if err := ooxgo.EncryptStreamContext(ctx, bufferedOut, io.NewSectionReader(input, 0, size), size, ooxgo.EncryptionOptions{
				Password: outPassword,
			}); err != nil {
				return true, report, err
			}
		case encryptedOOX && !hasCompLevel && len(outPassword) == 0:
			if _, err := ooxgo.DecryptStreamContext(ctx, bufferedOut, input, size, openOpts...); err != nil {
				return true, report, wrapOOXOpenError(err, len(password) > 0 || decrypter != nil)
			}
		default:
			pkg, pkgErr := ooxgo.OpenOPCPackageContext(ctx, input, size, openOpts...)
			if pkgErr != nil {
				return true, report, wrapOOXOpenError(pkgErr, len(password) > 0 || decrypter != nil)
			}
			defer pkg.Close()
			if _, wErr := pkg.WriteToContext(ctx, bufferedOut, writeOpts...); wErr != nil {
				return true, report, wErr
			}
		}
	}
	if flushOut != nil {
		if err := flushOut(); err != nil {
			return true, report, err
		}
	}
	if err := progress("write", report.Pages, report.Pages); err != nil {
		return true, report, err
	}
	ooxDirectFinalizeReport(ctx, &report, ooxDoc, warnings, options.OOXImport)
	return true, report, ctx.Err()
}

// ooxDirectPDFInfoDict 将OOXML文档属性转换为标准PDF文档信息字典并写入Creator与Producer
// 入参: props OOXML文档属性
// 返回: pdfgo.Dictionary 文档信息字典, error 编码错误
func ooxDirectPDFInfoDict(props ooxgo.DocumentProperties) (pdfgo.Dictionary, error) {
	dict := make(pdfgo.Dictionary)
	creator := strings.TrimSpace(props.Application)
	if creator == "" {
		creator = ofdCreator
	}
	for _, field := range []struct {
		key   pdfgo.Name
		value string
	}{
		{"Title", strings.TrimSpace(props.Title)},
		{"Subject", strings.TrimSpace(props.Subject)},
		{"Author", strings.TrimSpace(props.Creator)},
		{"Keywords", strings.TrimSpace(props.Keywords)},
		{"Creator", creator},
	} {
		if field.value == "" {
			continue
		}
		encoded, err := pdfgo.EncodeTextString(field.value)
		if err != nil {
			return nil, err
		}
		dict[field.key] = encoded
	}
	dict["Producer"] = pdfgo.String(ofdCreator)
	if created, ok := formatPDFDate(props.Created); ok {
		dict["CreationDate"] = pdfgo.String(created)
	} else {
		dict["CreationDate"] = pdfgo.String(pdfgo.FormatDate(time.Now().UTC()))
	}
	if modified, ok := formatPDFDate(props.Modified); ok {
		dict["ModDate"] = pdfgo.String(modified)
	}
	return dict, nil
}

// ooxDirectMapPDFOutlines 将OOXML多级大纲树映射为面向已选PDF页面的NavOutline切片
// 入参: items OOXML大纲树, globalToLocal 源逻辑页到导出页下标映射, pageRefs PDF页面引用切片, pageHeightsPt 各导出页高度pt
// 返回: []codecpdf.NavOutline 先序PDF大纲条目列表
func ooxDirectMapPDFOutlines(items []ooxgo.OutlineItem, globalToLocal map[int]int, pageRefs []pdfgo.Reference, pageHeightsPt []float64) []codecpdf.NavOutline {
	if len(items) == 0 || len(pageRefs) == 0 {
		return nil
	}
	var out []codecpdf.NavOutline
	var walk func(list []ooxgo.OutlineItem, depth int)
	walk = func(list []ooxgo.OutlineItem, depth int) {
		for _, it := range list {
			title := strings.TrimSpace(it.Title)
			if title == "" {
				continue
			}
			var actions []pdfgo.NavigationAction
			if localIdx, ok := globalToLocal[it.Page]; ok && localIdx >= 0 && localIdx < len(pageRefs) {
				topPt := pageHeightsPt[localIdx]
				if finite(it.Top) && it.Top > 0 && it.Top < pageHeightsPt[localIdx] {
					topPt = pageHeightsPt[localIdx] - it.Top
				}
				actions = []pdfgo.NavigationAction{{
					Destination: &pdfgo.Destination{
						Page:       pageRefs[localIdx],
						Mode:       "XYZ",
						Parameters: pdfgo.Array{nil, pdfgo.Real(topPt), nil},
					},
				}}
			}
			lvl := max(it.Level, depth)
			if len(actions) > 0 || len(it.Children) > 0 {
				out = append(out, codecpdf.NavOutline{
					Title:   title,
					Level:   lvl,
					Actions: actions,
				})
				if len(it.Children) > 0 {
					walk(it.Children, lvl+1)
				}
			}
		}
	}
	walk(items, 0)
	return out
}

// ooxMatrixMaxScale 计算仿射变换线性部分的精确最大奇异值缩放因子，用于放大组离屏包围盒外扩防裁切
// 入参: m 仿射变换矩阵
// 返回: float64 最大缩放因子(正有限值)
func ooxMatrixMaxScale(m gfxgo.Matrix) float64 {
	if m.IsZero() {
		return 1.0
	}
	p := m.AffineParams()
	a, b, c, d := p[0], p[1], p[2], p[3]
	s1 := a*a + b*b + c*c + d*d
	diff := (a*a + b*b) - (c*c + d*d)
	cross := 2 * (a*c + b*d)
	s2 := math.Hypot(diff, cross)
	scale := math.Sqrt(max((s1+s2)*0.5, 0))
	if !finite(scale) || scale <= 0 {
		return 1.0
	}
	return scale
}

// ooxJPEGExifOrientation 解析TIFF格式Exif载荷IFD0中的Orientation标签(0x0112)
// 入参: exif 去除Exif\x00\x00头后的TIFF字节
// 返回: int 方向值(1..8，未声明默认1), bool TIFF头与目录结构是否合法
func ooxJPEGExifOrientation(exif []byte) (int, bool) {
	if len(exif) < 8 {
		return 0, false
	}
	var order binary.ByteOrder
	switch string(exif[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 0, false
	}
	if order.Uint16(exif[2:4]) != 42 {
		return 0, false
	}
	ifdOff := uint64(order.Uint32(exif[4:8]))
	if ifdOff < 8 || ifdOff+2 > uint64(len(exif)) {
		return 0, false
	}
	count := int(order.Uint16(exif[ifdOff : ifdOff+2]))
	if ifdOff+2+uint64(count)*12 > uint64(len(exif)) {
		return 0, false
	}
	for i := range count {
		entOff := ifdOff + 2 + uint64(i)*12
		tag := order.Uint16(exif[entOff : entOff+2])
		if tag != 0x0112 {
			continue
		}
		typ := order.Uint16(exif[entOff+2 : entOff+4])
		num := order.Uint32(exif[entOff+4 : entOff+8])
		if typ != 3 || num < 1 {
			return 0, false
		}
		ori := int(order.Uint16(exif[entOff+8 : entOff+10]))
		if ori < 1 || ori > 8 {
			return 0, false
		}
		return ori, true
	}
	return 1, true
}

// ooxDirectInspectJPEG 完整扫描JPEG全部段直至SOS/EOI，识别APP1 Exif方向、APP2 ICC_PROFILE及Adobe RGB标记
// 入参: data JPEG编码字节
// 返回: int Exif方向值(1..8), bool 是否含ICC_PROFILE段, bool 是否允许无损原始直通
func ooxDirectInspectJPEG(data []byte) (int, bool, bool) {
	if len(data) < 4 || data[0] != 0xff || data[1] != 0xd8 {
		return 1, false, false
	}
	orientation := 1
	hasICC := false
	rawSafe := true
	pos := 2
	for pos < len(data) {
		if data[pos] != 0xff {
			return orientation, hasICC, false
		}
		for pos < len(data) && data[pos] == 0xff {
			pos++
		}
		if pos >= len(data) {
			return orientation, hasICC, false
		}
		marker := data[pos]
		pos++
		if marker == 0xda || marker == 0xd9 {
			break
		}
		if marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7) {
			continue
		}
		if pos+2 > len(data) {
			return orientation, hasICC, false
		}
		segLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		if segLen < 2 || pos+segLen > len(data) {
			return orientation, hasICC, false
		}
		payload := data[pos+2 : pos+segLen]
		pos += segLen
		switch marker {
		case 0xe1:
			if bytes.HasPrefix(payload, []byte("Exif\x00\x00")) {
				ori, ok := ooxJPEGExifOrientation(payload[6:])
				if !ok {
					rawSafe = false
				} else if ori != 1 {
					orientation = ori
					rawSafe = false
				}
			}
		case 0xe2:
			if bytes.HasPrefix(payload, []byte("ICC_PROFILE\x00")) {
				hasICC = true
			}
		case 0xc0, 0xc1, 0xc2, 0xc3, 0xc5, 0xc6, 0xc7, 0xc9, 0xca, 0xcb, 0xcd, 0xce, 0xcf:
			if len(payload) >= 6 && payload[5] == 4 {
				rawSafe = false
			}
		case 0xee:
			if len(payload) >= 12 && bytes.HasPrefix(payload, []byte("Adobe")) && payload[11] != 1 {
				rawSafe = false
			}
		}
	}
	return orientation, hasICC, rawSafe
}

// ooxExifSourceCoord 将EXIF方向矫正后的目标像素坐标反向映射为源图像局部坐标
// 入参: dx 目标横坐标, dy 目标纵坐标, w 源宽度, h 源高度, orientation EXIF方向编号(2..8)
// 返回: int 源横坐标, int 源纵坐标
func ooxExifSourceCoord(dx, dy, w, h, orientation int) (int, int) {
	switch orientation {
	case 2:
		return w - 1 - dx, dy
	case 3:
		return w - 1 - dx, h - 1 - dy
	case 4:
		return dx, h - 1 - dy
	case 5:
		return dy, dx
	case 6:
		return dy, h - 1 - dx
	case 7:
		return w - 1 - dy, h - 1 - dx
	case 8:
		return w - 1 - dy, dx
	default:
		return dx, dy
	}
}

// ooxApplyExifOrientation 按EXIF方向(2..8)旋转或翻转已解码图像以还原正向显示像素，常见像素格式基于Bounds偏移直操快路径
// 入参: src 原始解码图像, orientation EXIF方向编号
// 返回: image.Image 方向矫正后的图像
func ooxApplyExifOrientation(src image.Image, orientation int) image.Image {
	if src == nil || orientation < 2 || orientation > 8 {
		return src
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return src
	}
	dw, dh := w, h
	if orientation >= 5 {
		dw, dh = h, w
	}
	minX, minY := b.Min.X, b.Min.Y
	switch s := src.(type) {
	case *image.NRGBA:
		dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
		dstPix := dst.Pix
		dstStride := dst.Stride
		srcPix := s.Pix
		for dy := range dh {
			dRow := dy * dstStride
			for dx := range dw {
				sx, sy := ooxExifSourceCoord(dx, dy, w, h, orientation)
				si := s.PixOffset(minX+sx, minY+sy)
				di := dRow + dx*4
				dstPix[di] = srcPix[si]
				dstPix[di+1] = srcPix[si+1]
				dstPix[di+2] = srcPix[si+2]
				dstPix[di+3] = srcPix[si+3]
			}
		}
		return dst
	case *image.RGBA:
		dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
		dstPix := dst.Pix
		dstStride := dst.Stride
		srcPix := s.Pix
		for dy := range dh {
			dRow := dy * dstStride
			for dx := range dw {
				sx, sy := ooxExifSourceCoord(dx, dy, w, h, orientation)
				si := s.PixOffset(minX+sx, minY+sy)
				di := dRow + dx*4
				dstPix[di] = srcPix[si]
				dstPix[di+1] = srcPix[si+1]
				dstPix[di+2] = srcPix[si+2]
				dstPix[di+3] = srcPix[si+3]
			}
		}
		return dst
	case *image.YCbCr:
		dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
		dstPix := dst.Pix
		dstStride := dst.Stride
		yPix := s.Y
		cbPix := s.Cb
		crPix := s.Cr
		for dy := range dh {
			dRow := dy * dstStride
			for dx := range dw {
				sx, sy := ooxExifSourceCoord(dx, dy, w, h, orientation)
				yi := s.YOffset(minX+sx, minY+sy)
				ci := s.COffset(minX+sx, minY+sy)
				r, g, bl := color.YCbCrToRGB(yPix[yi], cbPix[ci], crPix[ci])
				di := dRow + dx*4
				dstPix[di] = r
				dstPix[di+1] = g
				dstPix[di+2] = bl
				dstPix[di+3] = 0xff
			}
		}
		return dst
	}
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	for dy := range dh {
		for dx := range dw {
			sx, sy := ooxExifSourceCoord(dx, dy, w, h, orientation)
			dst.Set(dx, dy, src.At(minX+sx, minY+sy))
		}
	}
	return dst
}

// ooxDirectTryRawJPEGImage 完整扫描JPEG APP1(Exif)与APP2(ICC_PROFILE)段，在无需旋转与非sRGB色彩转换时直通原始JPEG字节
// 入参: ctx 取消上下文, data 图像原始编码字节
// 返回: *codecpdf.RawImage 原始图像描述，需解码矫正或不支持直通时返回nil
func ooxDirectTryRawJPEGImage(ctx context.Context, data []byte) *codecpdf.RawImage {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil
	}
	orientation, hasICC, rawSafe := ooxDirectInspectJPEG(data)
	if !rawSafe || orientation != 1 {
		return nil
	}
	var w, h int
	var cm color.Model
	if hasICC {
		enc, format, err := baseimage.DecodeContext(ctx, data)
		if err != nil || format != "jpeg" {
			return nil
		}
		eImg, ok := enc.(*baseimage.EncodedImage)
		if !ok || eImg.NeedsColorTransform() {
			return nil
		}
		b := eImg.Bounds()
		w, h = b.Dx(), b.Dy()
		cm = eImg.ColorModel()
	} else {
		cfg, format, err := baseimage.DecodeConfigDataContext(ctx, data)
		if err != nil || format != "jpeg" {
			return nil
		}
		w, h = cfg.Width, cfg.Height
		cm = cfg.ColorModel
	}
	if w <= 0 || h <= 0 {
		return nil
	}
	cs := "DeviceRGB"
	if cm == color.GrayModel {
		cs = "DeviceGray"
	} else if cm == color.CMYKModel {
		return nil
	}
	return &codecpdf.RawImage{
		Data:             data,
		Width:            w,
		Height:           h,
		BitsPerComponent: 8,
		ColorSpace:       cs,
		Filter:           "DCTDecode",
	}
}

// ooxDirectToPDF 实现DOCX/XLSX/PPTX经ViewPageScene零拷贝直出PDF的完整流式引擎（支持真字体子集、矢量、图像、超链接、书签、元数据与AES-256加密）
// 入参: ctx 取消上下文, input 随机输入源, size 输入字节数, writer 输出流, options 转换选项, rt 运行时策略, cfg 直通配置, password 源解密口令, decrypter 证书解密器, outPassword PDF输出口令, report 转换报告模板, progress 进度回调
// 返回: ConvertReport 转换报告, error 转换错误
func ooxDirectToPDF(ctx context.Context, input *Input, size int64, writer io.Writer, options ConvertOptions, rt *Runtime, cfg ooxDirectRenderConfig, password []byte, decrypter crypto.Decrypter, outPassword []byte, report ConvertReport, progress func(string, int, int) error) (ConvertReport, error) {
	warnings := newOOXWarningCollector()
	fontCache, fontOpts, hasCustomFonts, closeFontCache := ooxResolveFontCache(rt, cfg.renderer)
	if closeFontCache != nil {
		defer closeFontCache()
	}
	openOpts := ooxBuildOpenOptions(rt, input, password, decrypter, options.Strict, options.SkipHiddenSlides, options.OOXImport.IncludeNotesSlides, options.OOXImport, fontCache, fontOpts, hasCustomFonts, warnings)
	openOpts = append(openOpts, ooxOpenTuningOptions(ctx, rt, true)...)
	ooxDoc, err := ooxgo.OpenContext(ctx, input, size, openOpts...)
	if err != nil {
		return report, wrapOOXOpenError(err, len(password) > 0 || decrypter != nil)
	}
	defer ooxDoc.Close()
	if actual := ooxFormatString(ooxDoc.Format()); actual != "" {
		report.InputFormat = actual
	}
	totalPages, err := ooxDoc.PageCount(ctx)
	if err != nil {
		return report, fmt.Errorf("read Office page count: %w", err)
	}
	if totalPages <= 0 {
		return report, fmt.Errorf("Office document contains no pages")
	}
	indices, err := resolveConvertPageIndices(totalPages, options.Pages, options.PageRange)
	if err != nil {
		return report, err
	}
	report.Pages = len(indices)
	if err := progress("pages", len(indices), len(indices)); err != nil {
		return report, err
	}
	ooxRenderer, err := ooxgo.NewRenderer(ooxDoc, ooxgo.RenderOptions{
		SceneOutlineMode: ooxgo.SceneOutlineSkip,
	})
	if err != nil {
		return report, err
	}
	defer ooxRenderer.Close()
	pageWidthsPt := make([]float64, len(indices))
	pageHeightsPt := make([]float64, len(indices))
	globalToLocal := make(map[int]int, len(indices))
	sameSize := true
	for i, srcIdx := range indices {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		wPt, hPt, sErr := ooxRenderer.PageSize(ctx, srcIdx)
		if sErr != nil {
			if err := ctx.Err(); err != nil {
				return report, err
			}
			if errors.Is(sErr, context.Canceled) || errors.Is(sErr, context.DeadlineExceeded) {
				return report, sErr
			}
		}
		if sErr != nil || !finite(wPt) || !finite(hPt) || wPt <= 0 || hPt <= 0 {
			wPt, hPt = ooxDefaultWidthPt, ooxDefaultHeightPt
		}
		pageWidthsPt[i] = wPt
		pageHeightsPt[i] = hPt
		globalToLocal[srcIdx] = i
		if i > 0 && (math.Abs(wPt-pageWidthsPt[0]) > 1e-3 || math.Abs(hPt-pageHeightsPt[0]) > 1e-3) {
			sameSize = false
		}
	}
	countingWriter := convertWriter{ctx: ctx, writer: writer, count: &report.Bytes}
	bufferedOut, flushOut, releaseOut := acquireConvertOutput(writer, countingWriter)
	defer releaseOut()
	compressLevel := zlib.DefaultCompression
	if options.Compression.Mode == CompressionLossless {
		compressLevel = zlib.BestCompression
	}
	var commonMediaBox pdfgo.Array
	var commonWidthPt, commonHeightPt float64
	if sameSize {
		commonWidthPt, commonHeightPt = pageWidthsPt[0], pageHeightsPt[0]
		commonMediaBox = pdfgo.Array{pdfgo.Integer(0), pdfgo.Integer(0), pdfgo.Real(commonWidthPt), pdfgo.Real(commonHeightPt)}
	}
	var enc *pdfgo.EncryptionOptions
	if len(outPassword) > 0 {
		pw := slices.Clone(outPassword)
		defer clear(pw)
		enc = &pdfgo.EncryptionOptions{UserPassword: pw, OwnerPassword: pw}
	}
	sw, err := pdfgo.NewStreamWriter(ctx, bufferedOut, pdfgo.StreamWriterOptions{
		PageCount:        len(indices),
		PagesMediaBox:    commonMediaBox,
		CompressionLevel: compressLevel,
		Encryption:       enc,
	})
	if err != nil {
		return report, err
	}
	fallbackDPI := options.FallbackRasterDPI
	if !finite(fallbackDPI) || fallbackDPI <= 0 {
		fallbackDPI = ooxSVGFallbackDPI
	}
	fontDigests := rt.ooxFontDigestCache()
	if hasCustomFonts {
		fontDigests = newOOXFontDigestCache()
	}
	session := &ooxDirectPDFSession{
		sw:            sw,
		fonts:         codecpdf.NewFontRegistry(sw.AllocRef, true, true, compressLevel),
		graphics:      codecpdf.NewGraphicResourceRegistry(sw.AllocRef),
		fontCache:     fontCache,
		fontDigests:   fontDigests,
		warnings:      warnings,
		compression:   options.Compression,
		pdfComp:       options.Compression.pdfOptions(),
		compressLevel: compressLevel,
		fallbackDPI:   fallbackDPI,
		fontSources:   make(map[ooxFontKey]*codecpdf.FontSource),
		fontByPtr:     make(map[ooxFontPtrKey]*codecpdf.FontSource),
		fontFlight:    make(map[ooxFontPtrKey]*ooxDirectPDFFontCall),
		images:        make(map[ooxDirectPDFImageKey]ooxDirectPDFImageRef),
	}
	navWriter := codecpdf.NewNavWriter(sw)
	pageRefs := sw.PageRefs()
	var pageGroupRef pdfgo.Reference
	ensurePageGroup := func() (pdfgo.Reference, error) {
		if pageGroupRef.Number != 0 {
			return pageGroupRef, nil
		}
		pageGroupRef = sw.AllocRef()
		session.writeMu.Lock()
		wErr := sw.WriteObject(pageGroupRef, pdfgo.Dictionary{
			"Type": pdfgo.Name("Group"),
			"S":    pdfgo.Name("Transparency"),
			"I":    pdfgo.Boolean(true),
			"CS":   pdfgo.Name("DeviceRGB"),
		})
		if wErr != nil && session.writeErr == nil {
			session.writeErr = wErr
		}
		session.writeMu.Unlock()
		return pageGroupRef, wErr
	}
	commitPage := func(i int, compiled ooxDirectPDFCompiledPage) error {
		if compiled.err != nil {
			return fmt.Errorf("render Office page %d to PDF: %w", indices[i]+1, compiled.err)
		}
		wPt, hPt := compiled.widthPt, compiled.heightPt
		if wPt <= 0 || hPt <= 0 {
			wPt, hPt = pageWidthsPt[i], pageHeightsPt[i]
		}
		pageWidthsPt[i], pageHeightsPt[i] = wPt, hPt
		session.writeMu.Lock()
		if session.writeErr != nil {
			wErr := session.writeErr
			session.writeMu.Unlock()
			return wErr
		}
		contentRef := sw.AllocRef()
		if wErr := sw.WritePreencodedStream(contentRef, pdfgo.Dictionary{"Filter": pdfgo.Name("FlateDecode")}, compiled.compressed); wErr != nil {
			session.writeErr = wErr
			session.writeMu.Unlock()
			return wErr
		}
		resRef, rErr := session.graphics.ResourceDictRef(sw, compiled.resources)
		if rErr != nil {
			session.writeErr = rErr
			session.writeMu.Unlock()
			return rErr
		}
		session.writeMu.Unlock()
		pageDict := pdfgo.Dictionary{
			"Type":      pdfgo.Name("Page"),
			"Parent":    sw.PageParent(i),
			"Contents":  contentRef,
			"Resources": resRef,
		}
		if commonMediaBox == nil || math.Abs(wPt-commonWidthPt) > 1e-3 || math.Abs(hPt-commonHeightPt) > 1e-3 {
			pageDict["MediaBox"] = pdfgo.Array{pdfgo.Integer(0), pdfgo.Integer(0), pdfgo.Real(wPt), pdfgo.Real(hPt)}
		}
		if compiled.usesTransparency {
			gRef, gErr := ensurePageGroup()
			if gErr != nil {
				return gErr
			}
			pageDict["Group"] = gRef
		}
		if len(compiled.links) > 0 {
			type seenPDFLink struct {
				uri      string
				localIdx int
				destTop  float64
				rect     pdfgo.Rectangle
			}
			var seenLinks []seenPDFLink
			navLinks := make([]codecpdf.NavLink, 0, len(compiled.links))
			for _, lk := range compiled.links {
				var actions []pdfgo.NavigationAction
				localIdx := -1
				destTop := 0.0
				normURI := ""
				if lk.targetPage >= 0 {
					if idx, ok := globalToLocal[lk.targetPage]; ok && idx >= 0 && idx < len(pageRefs) {
						localIdx = idx
						destTop = pageHeightsPt[localIdx]
						if finite(lk.targetYPt) && lk.targetYPt > 0 && lk.targetYPt < pageHeightsPt[localIdx] {
							destTop = pageHeightsPt[localIdx] - lk.targetYPt
						}
						actions = []pdfgo.NavigationAction{{
							Destination: &pdfgo.Destination{
								Page:       pageRefs[localIdx],
								Mode:       "XYZ",
								Parameters: pdfgo.Array{nil, pdfgo.Real(destTop), nil},
							},
						}}
					}
				} else if uri := sanitizeLinkURI(lk.uri, false); uri != "" {
					normURI = uri
					actions = []pdfgo.NavigationAction{{URI: uri}}
				}
				if len(actions) == 0 {
					continue
				}
				rect := pdfgo.Rectangle{
					XMin: lk.rectPt.Min.X,
					YMin: hPt - lk.rectPt.Max.Y,
					XMax: lk.rectPt.Max.X,
					YMax: hPt - lk.rectPt.Min.Y,
				}
				if rect.XMax < rect.XMin {
					rect.XMin, rect.XMax = rect.XMax, rect.XMin
				}
				if rect.YMax < rect.YMin {
					rect.YMin, rect.YMax = rect.YMax, rect.YMin
				}
				dup := false
				for _, prev := range seenLinks {
					sameTarget := false
					if localIdx >= 0 && prev.localIdx == localIdx && math.Abs(destTop-prev.destTop) <= 1.0 {
						sameTarget = true
					} else if localIdx < 0 && prev.localIdx < 0 && normURI == prev.uri {
						sameTarget = true
					}
					if !sameTarget {
						continue
					}
					if math.Abs(rect.XMin-prev.rect.XMin) <= 1.5 && math.Abs(rect.YMin-prev.rect.YMin) <= 1.5 && math.Abs(rect.XMax-prev.rect.XMax) <= 1.5 && math.Abs(rect.YMax-prev.rect.YMax) <= 1.5 {
						dup = true
						break
					}
					ix0, iy0 := max(rect.XMin, prev.rect.XMin), max(rect.YMin, prev.rect.YMin)
					ix1, iy1 := min(rect.XMax, prev.rect.XMax), min(rect.YMax, prev.rect.YMax)
					if ix1 > ix0 && iy1 > iy0 {
						interArea := (ix1 - ix0) * (iy1 - iy0)
						a1 := (rect.XMax - rect.XMin) * (rect.YMax - rect.YMin)
						a2 := (prev.rect.XMax - prev.rect.XMin) * (prev.rect.YMax - prev.rect.YMin)
						minArea := min(a1, a2)
						if minArea > 0 && interArea >= minArea*0.75 {
							dup = true
							break
						}
					}
				}
				if dup {
					continue
				}
				seenLinks = append(seenLinks, seenPDFLink{uri: normURI, localIdx: localIdx, destTop: destTop, rect: rect})
				navLinks = append(navLinks, codecpdf.NavLink{
					Rect:    rect,
					Actions: actions,
				})
			}
			if len(navLinks) > 0 {
				session.writeMu.Lock()
				linkRefs, lErr := navWriter.WritePageLinks(ctx, navLinks)
				if lErr != nil && session.writeErr == nil {
					session.writeErr = lErr
				}
				session.writeMu.Unlock()
				if lErr != nil {
					return lErr
				}
				if len(linkRefs) > 0 {
					pageDict["Annots"] = linkRefs
				}
			}
		}
		session.writeMu.Lock()
		wErr := sw.WriteObject(pageRefs[i], pageDict)
		if wErr != nil && session.writeErr == nil {
			session.writeErr = wErr
		}
		session.writeMu.Unlock()
		if wErr != nil {
			return wErr
		}
		return progress("export", i+1, len(indices))
	}
	if err := progress("export", 0, len(indices)); err != nil {
		return report, err
	}
	if err := runOOXDirectPages(ctx, ooxRenderer, indices, 3, "render Office page to PDF", "Office direct PDF workers exited unexpectedly", func() (func(context.Context, *ooxgo.Renderer, int) (ooxDirectPDFCompiledPage, error), func()) {
		zw := gfxgo.AcquireZlibWriter(nil, session.zlibLevel())
		var zbuf []byte
		return func(runCtx context.Context, localR *ooxgo.Renderer, srcIdx int) (ooxDirectPDFCompiledPage, error) {
			compiled := session.compilePage(runCtx, localR, srcIdx, zw, &zbuf)
			return compiled, compiled.err
		}, func() { gfxgo.ReleaseZlibWriter(zw) }
	}, func(pos, _ int, compiled ooxDirectPDFCompiledPage) error {
		return commitPage(pos, compiled)
	}); err != nil {
		return report, err
	}
	if err := session.fonts.WriteAll(ctx, sw, max(1, conversionWorkers(ctx))); err != nil {
		return report, err
	}
	if err := session.graphics.FlushPending(sw); err != nil {
		return report, err
	}
	if err := session.flushBlendExtGStates(); err != nil {
		return report, err
	}
	catalog := make(pdfgo.Dictionary)
	if items, oErr := ooxDoc.Outlines(ctx); oErr != nil {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if errors.Is(oErr, context.Canceled) || errors.Is(oErr, context.DeadlineExceeded) {
			return report, oErr
		}
	} else if len(items) > 0 {
		navOutlines := ooxDirectMapPDFOutlines(items, globalToLocal, pageRefs, pageHeightsPt)
		if len(navOutlines) > 0 {
			if outlineRef, ok, wErr := navWriter.WriteOutlines(ctx, navOutlines); wErr != nil {
				return report, wErr
			} else if ok {
				catalog["Outlines"] = outlineRef
			}
		}
	}
	var props ooxgo.DocumentProperties
	if p, pErr := ooxDoc.Properties(); pErr == nil {
		props = p
	}
	info, err := ooxDirectPDFInfoDict(props)
	if err != nil {
		return report, err
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if err := sw.Finish(catalog, info); err != nil {
		return report, err
	}
	if flushOut != nil {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if err := flushOut(); err != nil {
			return report, err
		}
	}
	ooxDirectFinalizeReport(ctx, &report, ooxDoc, warnings, options.OOXImport)
	return report, ctx.Err()
}

// ooxDirectPDFBlendName 将非Normal的gfxgo.BlendMode映射为标准PDF ExtGState /BM名称
// 入参: mode 图形混合模式
// 返回: pdfgo.Name PDF混合模式名称, bool 是否为有效的非Normal混合模式
func ooxDirectPDFBlendName(mode gfxgo.BlendMode) (pdfgo.Name, bool) {
	switch mode {
	case gfxgo.BlendMultiply:
		return "Multiply", true
	case gfxgo.BlendScreen:
		return "Screen", true
	case gfxgo.BlendOverlay:
		return "Overlay", true
	case gfxgo.BlendDarken:
		return "Darken", true
	case gfxgo.BlendLighten:
		return "Lighten", true
	case gfxgo.BlendColorDodge:
		return "ColorDodge", true
	case gfxgo.BlendColorBurn:
		return "ColorBurn", true
	case gfxgo.BlendHardLight:
		return "HardLight", true
	case gfxgo.BlendSoftLight:
		return "SoftLight", true
	case gfxgo.BlendDifference:
		return "Difference", true
	case gfxgo.BlendExclusion:
		return "Exclusion", true
	case gfxgo.BlendHue:
		return "Hue", true
	case gfxgo.BlendSaturation:
		return "Saturation", true
	case gfxgo.BlendColor:
		return "Color", true
	case gfxgo.BlendLuminosity:
		return "Luminosity", true
	default:
		return "", false
	}
}

// ooxDirectMergePDFResources 将源内容流资源表合并到目标内容流资源表
// 入参: dst 目标资源表, src 源资源表
func ooxDirectMergePDFResources(dst, src *codecpdf.ContentResources) {
	if dst == nil || src == nil {
		return
	}
	if len(src.Fonts) > 0 {
		if dst.Fonts == nil {
			dst.Fonts = make(map[pdfgo.Name]pdfgo.Reference, len(src.Fonts))
		}
		for k, v := range src.Fonts {
			dst.Fonts[k] = v
		}
	}
	if len(src.XObjects) > 0 {
		if dst.XObjects == nil {
			dst.XObjects = make(map[pdfgo.Name]pdfgo.Reference, len(src.XObjects))
		}
		for k, v := range src.XObjects {
			dst.XObjects[k] = v
		}
	}
	if len(src.ExtGStates) > 0 {
		if dst.ExtGStates == nil {
			dst.ExtGStates = make(map[pdfgo.Name]pdfgo.Reference, len(src.ExtGStates))
		}
		for k, v := range src.ExtGStates {
			dst.ExtGStates[k] = v
		}
	}
	if len(src.Patterns) > 0 {
		if dst.Patterns == nil {
			dst.Patterns = make(map[pdfgo.Name]pdfgo.Reference, len(src.Patterns))
		}
		for k, v := range src.Patterns {
			dst.Patterns[k] = v
		}
	}
}

// ooxDirectTextLinkRectPt 计算SceneText在页面pt坐标系下的超链接热区，水平显式盒保持精确边界，竖排/缺宽高/缩放走完整包围盒估算
// 入参: t 场景文本图元, matPt 局部到页面pt矩阵
// 返回: gfxgo.Rect 页面pt坐标热区矩形
func ooxDirectTextLinkRectPt(t *ooxgo.SceneText, matPt gfxgo.Matrix) gfxgo.Rect {
	if t == nil {
		return gfxgo.Rect{}
	}
	if !t.Vertical && t.Width > 0 && t.Height > 0 && (t.CharScaleX == 0 || math.Abs(t.CharScaleX-1.0) <= 1e-4) && math.Abs(t.CharSpacing) <= 1e-4 {
		return gfxgo.RectXYWH(t.X, t.Y, t.Width, t.Height).Transform(matPt)
	}
	return ooxDirectTextBoundsPt(t, matPt)
}

// ooxDirectTextBoundsPt 精确估算SceneText经竖排、字距、水平缩放、装饰线与描边外扩后的世界pt包围盒
// 入参: t 场景文本图元, matPt 局部到页面pt矩阵
// 返回: gfxgo.Rect 世界pt坐标包围盒
func ooxDirectTextBoundsPt(t *ooxgo.SceneText, matPt gfxgo.Matrix) gfxgo.Rect {
	if t == nil {
		return gfxgo.Rect{}
	}
	sizePt := t.FontSize
	if !finite(sizePt) || sizePt <= 0 {
		sizePt = 11.0
	}
	ascPt := sizePt * 0.85
	descPt := sizePt * 0.25
	baseY := t.Baseline
	if !finite(baseY) || baseY == 0 {
		baseY = t.Y + ascPt
	}
	scaleX := t.CharScaleX
	if !finite(scaleX) || scaleX <= 0 {
		scaleX = 1.0
	}
	charSpacing := t.CharSpacing
	if !finite(charSpacing) {
		charSpacing = 0
	}
	vMode := strings.ToLower(strings.TrimSpace(t.VerticalMode))
	if t.Vertical && vMode == "" {
		vMode = "eavert"
	}
	isStackVert := t.Vertical && !t.Kumimoji && (vMode == "eavert" || vMode == "wordartvert" || vMode == "mongolianvert")
	isRotVert := t.Vertical && !t.Kumimoji && (vMode == "vert" || vMode == "vert270")
	hasUnderline := t.Underline || (strings.TrimSpace(t.UnderlineStyle) != "" && !strings.EqualFold(strings.TrimSpace(t.UnderlineStyle), "none"))
	hasEmphasis := strings.TrimSpace(t.EmphasisMark) != "" && !strings.EqualFold(strings.TrimSpace(t.EmphasisMark), "none")
	var localRect gfxgo.Rect
	effMat := matPt
	if isStackVert {
		colW := max(t.Width, sizePt*scaleX)
		defaultStep := sizePt * 1.12
		colTop := min(t.Y, baseY-ascPt)
		colBot := colTop + max(t.Height, sizePt)
		if len(t.Glyphs) > 0 {
			hasExplicitX := false
			for i := 1; i < len(t.Glyphs); i++ {
				if t.Glyphs[i].X > 1e-4 {
					hasExplicitX = true
					break
				}
			}
			curY := baseY
			spacingAcc := 0.0
			seenBase := false
			minX, maxX := t.X, t.X+colW
			for i, g := range t.Glyphs {
				isMark := unicode.Is(unicode.Mn, g.Rune) || unicode.Is(unicode.Me, g.Rune)
				if !isMark {
					if seenBase {
						spacingAcc += charSpacing
					}
					seenBase = true
					if hasExplicitX {
						curY = baseY + g.X*scaleX + spacingAcc
					}
					step := defaultStep
					if hasExplicitX && i+1 < len(t.Glyphs) {
						if dx := (t.Glyphs[i+1].X - g.X) * scaleX; dx > sizePt*0.2 {
							step = dx
						}
					} else if g.Advance > sizePt*0.5 {
						step = g.Advance
					}
					topY := curY - ascPt - g.YOffset
					botY := topY + max(step, sizePt)
					if topY < colTop {
						colTop = topY
					}
					if botY > colBot {
						colBot = botY
					}
					if !hasExplicitX {
						curY += step + charSpacing
					}
				}
				gx0 := t.X + g.XOffset*scaleX
				gx1 := gx0 + max(g.Advance*scaleX, sizePt*scaleX)
				if gx0 < minX {
					minX = gx0
				}
				if gx1 > maxX {
					maxX = gx1
				}
			}
			padX := sizePt * 0.25
			if hasUnderline || hasEmphasis {
				padX = max(padX, sizePt*0.55+3.0)
			}
			localRect = gfxgo.Rect{
				Min: gfxgo.Pt(minX-padX, colTop-sizePt*0.2),
				Max: gfxgo.Pt(maxX+padX, colBot+sizePt*0.25),
			}
		} else {
			nRunes := max(utf8.RuneCountInString(t.Text), 1)
			estH := float64(nRunes)*defaultStep + float64(max(nRunes-1, 0))*max(charSpacing, 0)
			if colTop+estH > colBot {
				colBot = colTop + estH
			}
			padX := sizePt * 0.25
			if hasUnderline || hasEmphasis {
				padX = max(padX, sizePt*0.55+3.0)
			}
			localRect = gfxgo.Rect{
				Min: gfxgo.Pt(t.X-padX, colTop-sizePt*0.2),
				Max: gfxgo.Pt(t.X+colW+padX, colBot+sizePt*0.25),
			}
		}
	} else {
		minX := t.X
		maxX := t.X + max(t.Width, 0)
		minY := min(t.Y, baseY-ascPt)
		maxY := max(t.Y+max(t.Height, sizePt*1.2), baseY+descPt)
		if len(t.Glyphs) > 0 {
			spacingAcc := 0.0
			seenBase := false
			for _, g := range t.Glyphs {
				isMark := unicode.Is(unicode.Mn, g.Rune) || unicode.Is(unicode.Me, g.Rune)
				if !isMark {
					if seenBase {
						spacingAcc += charSpacing
					}
					seenBase = true
				}
				gx := t.X + g.X*scaleX + spacingAcc + g.XOffset*scaleX
				gy := baseY - g.YOffset
				adv := g.Advance * scaleX
				if gx < minX {
					minX = gx
				}
				if endX := gx + max(adv, sizePt*scaleX*0.6); endX > maxX {
					maxX = endX
				}
				if gy-ascPt < minY {
					minY = gy - ascPt
				}
				if gy+descPt > maxY {
					maxY = gy + descPt
				}
				if g.Extra != nil && len(g.Extra.BitmapData) > 0 && g.Extra.BitmapMetrics.HasMetrics && g.Extra.BitmapMetrics.PPEM > 0 {
					bm := g.Extra.BitmapMetrics
					pxScale := sizePt / float64(bm.PPEM)
					bw := bm.Width * pxScale * scaleX
					bh := bm.Height * pxScale
					var bmRect gfxgo.Rect
					if bm.IsOriginOnly {
						bmRect = gfxgo.RectXYWH(gx+bm.OriginX*pxScale*scaleX, gy-bm.OriginY*pxScale-bh, bw, bh)
					} else {
						bmRect = gfxgo.RectXYWH(gx+bm.BearingX*pxScale*scaleX, gy-bm.BearingY*pxScale, bw, bh)
					}
					if bmRect.Min.X < minX {
						minX = bmRect.Min.X
					}
					if bmRect.Max.X > maxX {
						maxX = bmRect.Max.X
					}
					if bmRect.Min.Y < minY {
						minY = bmRect.Min.Y
					}
					if bmRect.Max.Y > maxY {
						maxY = bmRect.Max.Y
					}
				}
			}
		} else {
			nRunes := max(utf8.RuneCountInString(t.Text), 1)
			estW := float64(nRunes)*sizePt*scaleX + float64(max(nRunes-1, 0))*max(charSpacing, 0)
			if t.X+estW > maxX {
				maxX = t.X + estW
			}
		}
		if maxX-minX < sizePt*scaleX {
			maxX = minX + sizePt*scaleX
		}
		if hasUnderline {
			maxY = max(maxY, baseY+max(sizePt*0.45, 3.0))
		}
		if hasEmphasis {
			minY = min(minY, baseY-ascPt-max(sizePt*0.35, 3.0))
			maxY = max(maxY, baseY+max(sizePt*0.45, 3.0))
		}
		localRect = gfxgo.Rect{
			Min: gfxgo.Pt(minX-sizePt*0.25, minY-sizePt*0.15),
			Max: gfxgo.Pt(maxX+sizePt*0.35, maxY+sizePt*0.15),
		}
		if isRotVert {
			rw := max(maxX-t.X, sizePt)
			rh := max(t.Height, sizePt*1.2)
			var rotMat gfxgo.Matrix
			if vMode == "vert" {
				rotMat = gfxgo.Translate(t.X+rh, t.Y).Mul(gfxgo.Rotate(math.Pi * 0.5)).Mul(gfxgo.Translate(-t.X, -t.Y))
			} else {
				rotMat = gfxgo.Translate(t.X, t.Y+rw).Mul(gfxgo.Rotate(-math.Pi * 0.5)).Mul(gfxgo.Translate(-t.X, -t.Y))
			}
			effMat = ooxCombineMatrix(matPt, rotMat)
		}
	}
	tb := localRect.Transform(effMat)
	if t.Stroke != nil && t.Stroke.Width > 0 {
		pad := t.Stroke.Width * ooxMatrixMaxScale(effMat) * 2.5
		tb = gfxgo.Rect{Min: gfxgo.Pt(tb.Min.X-pad, tb.Min.Y-pad), Max: gfxgo.Pt(tb.Max.X+pad, tb.Max.Y+pad)}
	}
	return tb
}

// ooxDirectEstimateSubBoundsPt 估算子场景元素切片变换后的世界pt联合包围盒
// 入参: elems 子场景元素切片, baseMat 外层变换矩阵
// 返回: gfxgo.Rect 世界pt包围盒
func ooxDirectEstimateSubBoundsPt(elems []ooxgo.SceneElement, baseMat gfxgo.Matrix) gfxgo.Rect {
	var ub gfxgo.Rect
	matStack := []gfxgo.Matrix{baseMat}
	effStack := []*ooxgo.SceneEffects{nil}
	for _, el := range elems {
		cur := matStack[len(matStack)-1]
		curEff := effStack[len(effStack)-1]
		switch el.Kind {
		case ooxgo.SceneElementGroupPush:
			next := cur
			nextEff := curEff
			if el.Group != nil {
				next = ooxCombineMatrix(cur, el.Group.Matrix)
				if el.Group.Effects != nil {
					nextEff = el.Group.Effects
				}
			}
			matStack = append(matStack, next)
			effStack = append(effStack, nextEff)
		case ooxgo.SceneElementGroupPop:
			if len(matStack) > 1 {
				matStack = matStack[:len(matStack)-1]
				effStack = effStack[:len(effStack)-1]
			}
		case ooxgo.SceneElementPath:
			if el.Path != nil && !el.Path.Path.Empty() {
				mp := ooxCombineMatrix(cur, el.Path.Matrix)
				pb := el.Path.Path.Transform(mp).Bounds()
				if el.Path.Stroke != nil && el.Path.Stroke.Width > 0 {
					pad := el.Path.Stroke.Width * ooxMatrixMaxScale(mp) * 2.5
					pb = gfxgo.Rect{Min: gfxgo.Pt(pb.Min.X-pad, pb.Min.Y-pad), Max: gfxgo.Pt(pb.Max.X+pad, pb.Max.Y+pad)}
				}
				eff := el.Path.Effects
				if eff == nil {
					eff = curEff
				}
				ub = ub.Union(ooxEstimateEffectBoundsPt(pb, eff, mp))
			}
		case ooxgo.SceneElementImage:
			if el.Image != nil && !el.Image.Bounds.Empty() {
				mp := ooxCombineMatrix(cur, el.Image.Matrix)
				eff := el.Image.Effects
				if eff == nil {
					eff = curEff
				}
				if ooxDirectImageHas3D(el.Image) {
					ub = ub.Union(ooxImage3DBoundsPt(el.Image, mp, eff))
				} else {
					ub = ub.Union(ooxEstimateEffectBoundsPt(el.Image.Bounds.Transform(mp), eff, mp))
				}
			}
		case ooxgo.SceneElementText:
			if el.Text != nil && (el.Text.Text != "" || len(el.Text.Glyphs) > 0) {
				mp := ooxCombineMatrix(cur, el.Text.Matrix)
				tb := ooxDirectTextBoundsPt(el.Text, mp)
				eff := el.Text.Effects
				if eff == nil {
					eff = curEff
				}
				ub = ub.Union(ooxEstimateEffectBoundsPt(tb, eff, mp))
			}
		}
	}
	return ub
}

// ooxDirectGlyphsText 提取场景文本或其字形序列的Unicode可读原文用于PDF不可见ActualText层
// 入参: raw 原始文本字符串, glyphs 字形切片
// 返回: string 合并后的文本内容
func ooxDirectGlyphsText(raw string, glyphs []ooxgo.SceneGlyph) string {
	if raw != "" {
		return raw
	}
	var sb strings.Builder
	for _, g := range glyphs {
		if g.Extra != nil && g.Extra.Cluster != "" {
			sb.WriteString(g.Extra.Cluster)
		} else if g.Rune != 0 {
			sb.WriteRune(g.Rune)
		}
	}
	return sb.String()
}

// ooxSFNTPhysicalStyle 从SFNT字体OS/2与head表提取字面真实物理粗体与斜体标志
// 入参: sfnt 已解析的SFNT字体
// 返回: bool 是否真实物理粗体, bool 是否真实物理斜体
func ooxSFNTPhysicalStyle(sfnt *basefont.SFNT) (bool, bool) {
	if sfnt == nil || len(sfnt.Tables) == 0 {
		return false, false
	}
	bold, italic := false, false
	if os2 := sfnt.Tables["OS/2"]; len(os2) >= 64 {
		fsSelection := binary.BigEndian.Uint16(os2[62:64])
		if fsSelection&(1<<5) != 0 {
			bold = true
		}
		if fsSelection&(1<<0) != 0 || fsSelection&(1<<9) != 0 {
			italic = true
		}
	}
	if head := sfnt.Tables["head"]; len(head) >= 46 {
		macStyle := binary.BigEndian.Uint16(head[44:46])
		if macStyle&(1<<0) != 0 {
			bold = true
		}
		if macStyle&(1<<1) != 0 {
			italic = true
		}
	}
	return bold, italic
}

// ooxDirectImageHas3D 判断SceneImage是否携带DrawingML三维场景或三维形状属性
// 入参: img 场景图像
// 返回: bool 是否含三维属性
func ooxDirectImageHas3D(img *ooxgo.SceneImage) bool {
	return img != nil && (img.Scene3D != nil || img.Shape3D != nil)
}

// ooxDirectHashImage 直接遍历图像像素缓冲计算SHA-256去重摘要，避免非RGBA图像触发二次PNG编码回退
// 入参: img 解码后的源图像
// 返回: [32]byte 像素内容摘要
func ooxDirectHashImage(img image.Image) [32]byte {
	var zero [32]byte
	if img == nil {
		return zero
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return zero
	}
	hasher := sha256.New()
	var hdr [12]byte
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(w))
	binary.LittleEndian.PutUint32(hdr[8:12], uint32(h))
	writeRows := func(tag uint32, pix []byte, stride, rowBytes int, pixOffset func(x, y int) int) [32]byte {
		binary.LittleEndian.PutUint32(hdr[0:4], tag)
		_, _ = hasher.Write(hdr[:])
		if stride == rowBytes && pixOffset(b.Min.X, b.Min.Y) == 0 && len(pix) == h*rowBytes {
			_, _ = hasher.Write(pix)
		} else {
			for y := b.Min.Y; y < b.Max.Y; y++ {
				off := pixOffset(b.Min.X, y)
				if off >= 0 && off+rowBytes <= len(pix) {
					_, _ = hasher.Write(pix[off : off+rowBytes])
				}
			}
		}
		var out [32]byte
		copy(out[:], hasher.Sum(nil))
		return out
	}
	switch im := img.(type) {
	case *image.RGBA:
		return writeRows(1, im.Pix, im.Stride, w*4, im.PixOffset)
	case *image.NRGBA:
		return writeRows(2, im.Pix, im.Stride, w*4, im.PixOffset)
	case *image.Gray:
		return writeRows(3, im.Pix, im.Stride, w, im.PixOffset)
	case *image.RGBA64:
		return writeRows(4, im.Pix, im.Stride, w*8, im.PixOffset)
	case *image.NRGBA64:
		return writeRows(5, im.Pix, im.Stride, w*8, im.PixOffset)
	case *image.Gray16:
		return writeRows(6, im.Pix, im.Stride, w*2, im.PixOffset)
	case *image.CMYK:
		return writeRows(7, im.Pix, im.Stride, w*4, im.PixOffset)
	case *image.YCbCr:
		binary.LittleEndian.PutUint32(hdr[0:4], 8)
		_, _ = hasher.Write(hdr[:])
		var ratioBuf [4]byte
		binary.LittleEndian.PutUint32(ratioBuf[:], uint32(im.SubsampleRatio))
		_, _ = hasher.Write(ratioBuf[:])
		for y := b.Min.Y; y < b.Max.Y; y++ {
			off := im.YOffset(b.Min.X, y)
			if off >= 0 && off+w <= len(im.Y) {
				_, _ = hasher.Write(im.Y[off : off+w])
			}
		}
		var prevRowOff = -1
		for y := b.Min.Y; y < b.Max.Y; y++ {
			rowOff := im.COffset(b.Min.X, y)
			if rowOff == prevRowOff {
				continue
			}
			prevRowOff = rowOff
			rowEnd := im.COffset(b.Max.X-1, y) + 1
			if rowOff >= 0 && rowEnd >= rowOff && rowEnd <= len(im.Cb) && rowEnd <= len(im.Cr) {
				_, _ = hasher.Write(im.Cb[rowOff:rowEnd])
				_, _ = hasher.Write(im.Cr[rowOff:rowEnd])
			}
		}
		var out [32]byte
		copy(out[:], hasher.Sum(nil))
		return out
	case *image.Paletted:
		binary.LittleEndian.PutUint32(hdr[0:4], 9)
		_, _ = hasher.Write(hdr[:])
		palBuf := make([]byte, 4+len(im.Palette)*8)
		binary.LittleEndian.PutUint32(palBuf[0:4], uint32(len(im.Palette)))
		for i, c := range im.Palette {
			r, g, bl, a := c.RGBA()
			base := 4 + i*8
			binary.LittleEndian.PutUint16(palBuf[base:base+2], uint16(r))
			binary.LittleEndian.PutUint16(palBuf[base+2:base+4], uint16(g))
			binary.LittleEndian.PutUint16(palBuf[base+4:base+6], uint16(bl))
			binary.LittleEndian.PutUint16(palBuf[base+6:base+8], uint16(a))
		}
		_, _ = hasher.Write(palBuf)
		for y := b.Min.Y; y < b.Max.Y; y++ {
			off := im.PixOffset(b.Min.X, y)
			if off >= 0 && off+w <= len(im.Pix) {
				_, _ = hasher.Write(im.Pix[off : off+w])
			}
		}
		var out [32]byte
		copy(out[:], hasher.Sum(nil))
		return out
	}
	binary.LittleEndian.PutUint32(hdr[0:4], 10)
	_, _ = hasher.Write(hdr[:])
	rowBuf := make([]byte, w*8)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := range w {
			r, g, bl, a := img.At(b.Min.X+x, y).RGBA()
			base := x * 8
			binary.LittleEndian.PutUint16(rowBuf[base:base+2], uint16(r))
			binary.LittleEndian.PutUint16(rowBuf[base+2:base+4], uint16(g))
			binary.LittleEndian.PutUint16(rowBuf[base+4:base+6], uint16(bl))
			binary.LittleEndian.PutUint16(rowBuf[base+6:base+8], uint16(a))
		}
		_, _ = hasher.Write(rowBuf)
	}
	var out [32]byte
	copy(out[:], hasher.Sum(nil))
	return out
}

// release 释放直通配置持有的渲染器并清零临时输出口令缓冲
func (c *ooxDirectRenderConfig) release() {
	if c == nil {
		return
	}
	clear(c.outPassword)
	c.outPassword = nil
	if c.renderer != nil {
		_ = c.renderer.Close()
		c.renderer = nil
	}
}

// zlibLevel 返回gfxgo.ZlibWriter有效的压缩级别(0..9)
// 返回: int 压缩级别
func (s *ooxDirectPDFSession) zlibLevel() int {
	if s.compressLevel == zlib.BestCompression {
		return 9
	}
	if s.compressLevel >= 0 && s.compressLevel <= 9 {
		return s.compressLevel
	}
	return 6
}

// FontResource 实现codecpdf.ContentResourceSink接口，登记并返回文档级去重PDF字体引用
// 入参: font 字体来源, vertical 是否竖排
// 返回: pdfgo.Name 字体资源名, pdfgo.Reference 对象引用, *codecpdf.FontEntry 字体条目
func (s *ooxDirectPDFSession) FontResource(font *codecpdf.FontSource, vertical bool) (pdfgo.Name, pdfgo.Reference, *codecpdf.FontEntry) {
	return s.fonts.Register(font, vertical)
}

// OpacityGS 实现codecpdf.ContentResourceSink接口，返回去重透明度图形状态
// 入参: alpha 八位透明度
// 返回: pdfgo.Name 状态名, pdfgo.Reference 引用
func (s *ooxDirectPDFSession) OpacityGS(alpha uint8) (pdfgo.Name, pdfgo.Reference) {
	return s.graphics.OpacityGS(alpha)
}

// OpacityPairGS 实现codecpdf.ContentResourceSink接口，返回独立填充/描边透明度图形状态
// 入参: fillAlpha 填充透明度, strokeAlpha 描边透明度
// 返回: pdfgo.Name 状态名, pdfgo.Reference 引用
func (s *ooxDirectPDFSession) OpacityPairGS(fillAlpha, strokeAlpha uint8) (pdfgo.Name, pdfgo.Reference) {
	return s.graphics.OpacityPairGS(fillAlpha, strokeAlpha)
}

// OpacityBlendGS 实现codecpdf.ContentResourceSink接口，返回带混合模式的透明度图形状态
// 入参: alpha 八位透明度, blend 混合模式
// 返回: pdfgo.Name 状态名, pdfgo.Reference 引用
func (s *ooxDirectPDFSession) OpacityBlendGS(alpha uint8, blend gfxgo.BlendMode) (pdfgo.Name, pdfgo.Reference) {
	return s.graphics.OpacityBlendGS(alpha, blend)
}

// StandardType1Font 实现codecpdf.ContentResourceSink接口，返回内置Type1字体引用
// 入参: baseFont 标准字体名
// 返回: pdfgo.Name 字体名, pdfgo.Reference 引用
func (s *ooxDirectPDFSession) StandardType1Font(baseFont string) (pdfgo.Name, pdfgo.Reference) {
	return s.graphics.StandardType1Font(baseFont)
}

// ShadingPattern 实现codecpdf.ContentResourceSink接口，返回去重渐变Pattern引用
// 入参: paint 渐变画刷, m 变换矩阵
// 返回: pdfgo.Name 图案名, pdfgo.Reference 引用
func (s *ooxDirectPDFSession) ShadingPattern(paint gfxgo.Paint, m gfxgo.Matrix) (pdfgo.Name, pdfgo.Reference) {
	return s.graphics.ShadingPattern(paint, m)
}

// blendExtGState 线程安全登记并返回指定PDF混合模式对应的共享ExtGState名称与对象引用
// 入参: bm PDF混合模式名称
// 返回: pdfgo.Name ExtGState资源名, pdfgo.Reference 对象引用
func (s *ooxDirectPDFSession) blendExtGState(bm pdfgo.Name) (pdfgo.Name, pdfgo.Reference) {
	s.blendMu.Lock()
	defer s.blendMu.Unlock()
	if s.blendGSMap == nil {
		s.blendGSMap = make(map[pdfgo.Name]ooxDirectPDFBlendGS)
	}
	if item, ok := s.blendGSMap[bm]; ok {
		return item.name, item.ref
	}
	ref := s.sw.AllocRef()
	item := ooxDirectPDFBlendGS{
		name: pdfgo.Name("BM" + string(bm)),
		ref:  ref,
		bm:   bm,
	}
	s.blendGSMap[bm] = item
	s.pendingBlendGS = append(s.pendingBlendGS, item)
	return item.name, item.ref
}

// flushBlendExtGStates 将会话期间登记的混合模式ExtGState字典批量写入PDF流
// 返回: error 写入错误
func (s *ooxDirectPDFSession) flushBlendExtGStates() error {
	s.blendMu.Lock()
	items := s.pendingBlendGS
	s.pendingBlendGS = nil
	s.blendMu.Unlock()
	for _, item := range items {
		dict := pdfgo.Dictionary{
			"Type": pdfgo.Name("ExtGState"),
			"BM":   item.bm,
		}
		s.writeMu.Lock()
		wErr := s.sw.WriteObject(item.ref, dict)
		if wErr != nil && s.writeErr == nil {
			s.writeErr = wErr
		}
		s.writeMu.Unlock()
		if wErr != nil {
			return wErr
		}
	}
	return nil
}

// writeFormStream 线程安全写出带隔离Transparency Group的PDF Form XObject并返回资源名与对象引用
// 入参: widthPt 表单宽度pt, heightPt 表单高度pt, rawStream 未压缩Form内容流, res Form引用的资源字典
// 返回: pdfgo.Name Form资源名, pdfgo.Reference 对象引用, error 写入错误
func (s *ooxDirectPDFSession) writeFormStream(widthPt, heightPt float64, rawStream []byte, res *codecpdf.ContentResources) (pdfgo.Name, pdfgo.Reference, error) {
	zw := gfxgo.AcquireZlibWriter(nil, s.zlibLevel())
	compressed := zw.CompressAppend(nil, rawStream)
	gfxgo.ReleaseZlibWriter(zw)
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.writeErr != nil {
		return "", pdfgo.Reference{}, s.writeErr
	}
	resRef, rErr := s.graphics.ResourceDictRef(s.sw, res)
	if rErr != nil {
		s.writeErr = rErr
		return "", pdfgo.Reference{}, rErr
	}
	formRef := s.sw.AllocRef()
	dict := codecpdf.FormXObjectDict(widthPt*ooxMMPerPt, heightPt*ooxMMPerPt, resRef, true)
	dict["Filter"] = pdfgo.Name("FlateDecode")
	if wErr := s.sw.WritePreencodedStream(formRef, dict, compressed); wErr != nil {
		s.writeErr = wErr
		return "", pdfgo.Reference{}, wErr
	}
	s.formSeq++
	return pdfgo.Name(fmt.Sprintf("Fm%d", s.formSeq)), formRef, nil
}

// resolveFontSource 并发去重并安全解析缓存只读SFNT或TTC单字面为PDF子集字体源
// 入参: data 字体原始字节, fontIdx 集合字面索引, family 字体族名
// 返回: *codecpdf.FontSource PDF字体来源，无效返回nil
func (s *ooxDirectPDFSession) resolveFontSource(data []byte, fontIdx int, family string) *codecpdf.FontSource {
	if len(data) == 0 {
		return nil
	}
	ptrKey := ooxFontPtrKey{ptr: unsafe.SliceData(data), size: len(data), index: fontIdx}
	s.fontMu.RLock()
	if cached, ok := s.fontByPtr[ptrKey]; ok {
		s.fontMu.RUnlock()
		return cached
	}
	s.fontMu.RUnlock()
	s.fontMu.Lock()
	if cached, ok := s.fontByPtr[ptrKey]; ok {
		s.fontMu.Unlock()
		return cached
	}
	if s.fontFlight == nil {
		s.fontFlight = make(map[ooxFontPtrKey]*ooxDirectPDFFontCall)
	}
	if s.fontByPtr == nil {
		s.fontByPtr = make(map[ooxFontPtrKey]*codecpdf.FontSource)
	}
	if s.fontSources == nil {
		s.fontSources = make(map[ooxFontKey]*codecpdf.FontSource)
	}
	if call, ok := s.fontFlight[ptrKey]; ok {
		s.fontMu.Unlock()
		<-call.done
		return call.src
	}
	call := &ooxDirectPDFFontCall{done: make(chan struct{})}
	s.fontFlight[ptrKey] = call
	s.fontMu.Unlock()
	var resolved *codecpdf.FontSource
	defer func() {
		call.src = resolved
		s.fontMu.Lock()
		delete(s.fontFlight, ptrKey)
		if resolved != nil {
			if _, exists := s.fontByPtr[ptrKey]; !exists {
				s.fontByPtr[ptrKey] = resolved
				s.fontDataKeep = append(s.fontDataKeep, data)
			}
		}
		s.fontMu.Unlock()
		close(call.done)
	}()
	fileHash := s.fontDigests.sum(data)
	key := ooxFontKey{hash: fileHash, index: fontIdx}
	s.fontMu.RLock()
	if cached, ok := s.fontSources[key]; ok {
		s.fontMu.RUnlock()
		resolved = cached
		return cached
	}
	s.fontMu.RUnlock()
	raw := data
	faceDigest := fileHash
	if len(raw) >= 4 && string(raw[:4]) == "ttcf" {
		extracted, err := extractCollectionFontCached(raw, fontIdx)
		if err != nil || len(extracted) == 0 {
			return nil
		}
		raw = extracted
		faceDigest = sha256.Sum256(raw)
	}
	sfnt, err := basefont.ParseSFNTCachedImmutableByDigest(faceDigest, raw)
	if err != nil || sfnt == nil || sfnt.UnitsPerEm() == 0 {
		return nil
	}
	physBold, physItalic := ooxSFNTPhysicalStyle(sfnt)
	src, err := codecpdf.NewFontSourceFromSFNT(family, raw, sfnt, faceDigest, physBold, physItalic)
	if err != nil {
		return nil
	}
	s.fontMu.Lock()
	if existing, ok := s.fontSources[key]; ok {
		s.fontMu.Unlock()
		resolved = existing
		return existing
	}
	s.fontSources[key] = src
	s.fontMu.Unlock()
	resolved = src
	return src
}

// resolveFontOTMeta 并发安全解析并缓存单套PDF字体源的OpenType排版元数据
// 入参: src PDF字体来源
// 返回: *ooxFontOTMeta OpenType排版元数据，无表数据时返回nil
func (s *ooxDirectPDFSession) resolveFontOTMeta(src *codecpdf.FontSource) *ooxFontOTMeta {
	if src == nil || src.SFNT == nil || len(src.SFNT.Tables) == 0 {
		return nil
	}
	s.fontMu.RLock()
	if meta, ok := s.fontOTMeta[src.Digest]; ok {
		s.fontMu.RUnlock()
		return meta
	}
	s.fontMu.RUnlock()
	meta := ooxParseFontOTMeta(src.SFNT.Tables)
	s.fontMu.Lock()
	if s.fontOTMeta == nil {
		s.fontOTMeta = make(map[[32]byte]*ooxFontOTMeta, 16)
	}
	if existing, ok := s.fontOTMeta[src.Digest]; ok {
		s.fontMu.Unlock()
		return existing
	}
	s.fontOTMeta[src.Digest] = meta
	s.fontMu.Unlock()
	return meta
}

// writeImageStream 线程安全编码、去重并流式写出PDF Image XObject及其可选软蒙版
// 入参: ctx 取消上下文, raw 原始直通流（可为nil）, img 解码图像（raw为nil时使用）, key 去重键, target 目标降采样尺寸
// 返回: ooxDirectPDFImageRef 图像引用信息, error 编码或写入错误
func (s *ooxDirectPDFSession) writeImageStream(ctx context.Context, raw *codecpdf.RawImage, img image.Image, key ooxDirectPDFImageKey, target image.Point) (ooxDirectPDFImageRef, error) {
	s.imageMu.Lock()
	if cached, ok := s.images[key]; ok {
		s.imageMu.Unlock()
		return cached, nil
	}
	s.imageMu.Unlock()
	var encoded codecpdf.EncodedImageStream
	var err error
	if raw != nil {
		encoded, err = codecpdf.EncodeRawImageStream(ctx, raw, s.pdfComp, target)
	} else {
		encoded, err = codecpdf.EncodePDFImageStreamInterpolate(ctx, img, s.pdfComp, target, s.compressLevel, nil)
	}
	if err != nil {
		return ooxDirectPDFImageRef{}, err
	}
	w, h := 0, 0
	if iv, ok := encoded.Dict["Width"].(pdfgo.Integer); ok {
		w = int(iv)
	}
	if iv, ok := encoded.Dict["Height"].(pdfgo.Integer); ok {
		h = int(iv)
	}
	s.imageMu.Lock()
	defer s.imageMu.Unlock()
	if cached, ok := s.images[key]; ok {
		return cached, nil
	}
	s.writeMu.Lock()
	if s.writeErr != nil {
		wErr := s.writeErr
		s.writeMu.Unlock()
		return ooxDirectPDFImageRef{}, wErr
	}
	if len(encoded.SMaskData) > 0 && len(encoded.SMaskDict) > 0 {
		smRef := s.sw.AllocRef()
		if wErr := s.sw.WritePreencodedStream(smRef, encoded.SMaskDict, encoded.SMaskData); wErr != nil {
			s.writeErr = wErr
			s.writeMu.Unlock()
			return ooxDirectPDFImageRef{}, wErr
		}
		encoded.Dict["SMask"] = smRef
	}
	imgRef := s.sw.AllocRef()
	if wErr := s.sw.WritePreencodedStream(imgRef, encoded.Dict, encoded.Data); wErr != nil {
		s.writeErr = wErr
		s.writeMu.Unlock()
		return ooxDirectPDFImageRef{}, wErr
	}
	s.writeMu.Unlock()
	s.imageSeq++
	rec := ooxDirectPDFImageRef{
		name: pdfgo.Name(fmt.Sprintf("Im%d", s.imageSeq)),
		ref:  imgRef,
		w:    w,
		h:    h,
	}
	s.images[key] = rec
	return rec, nil
}

// getOrBuildRawImage 按原始图像摘要与目标尺寸在解码前执行有界singleflight去重，免除跨页重复解码与编码
// 入参: ctx 取消上下文, key 原始图像去重键, build 首次探测或解码写出回调
// 返回: ooxDirectPDFImageRef 图像引用信息, error 解码或写入错误
func (s *ooxDirectPDFSession) getOrBuildRawImage(ctx context.Context, key ooxDirectPDFRawImageKey, build func() (ooxDirectPDFImageRef, error)) (ooxDirectPDFImageRef, error) {
	for {
		s.rawImageMu.Lock()
		if cached, ok := s.rawImages[key]; ok {
			s.rawImageMu.Unlock()
			return cached, nil
		}
		if call, ok := s.rawImageFlight[key]; ok {
			s.rawImageMu.Unlock()
			select {
			case <-call.done:
			case <-ctx.Done():
				return ooxDirectPDFImageRef{}, ctx.Err()
			}
			if call.err == nil {
				return call.ref, nil
			}
			if (errors.Is(call.err, context.Canceled) || errors.Is(call.err, context.DeadlineExceeded)) && ctx.Err() == nil {
				continue
			}
			return ooxDirectPDFImageRef{}, call.err
		}
		call := &ooxDirectPDFRawImageCall{done: make(chan struct{})}
		if s.rawImageFlight == nil {
			s.rawImageFlight = make(map[ooxDirectPDFRawImageKey]*ooxDirectPDFRawImageCall)
		}
		s.rawImageFlight[key] = call
		s.rawImageMu.Unlock()
		var ref ooxDirectPDFImageRef
		var err error
		func() {
			defer func() {
				call.ref, call.err = ref, err
				s.rawImageMu.Lock()
				if err == nil && ref.w > 0 && ref.h > 0 {
					if s.rawImages == nil {
						s.rawImages = make(map[ooxDirectPDFRawImageKey]ooxDirectPDFImageRef)
					}
					if len(s.rawImages) >= ooxDirectPDFRawImageMaxEntries {
						clear(s.rawImages)
					}
					s.rawImages[key] = ref
				}
				if s.rawImageFlight[key] == call {
					delete(s.rawImageFlight, key)
				}
				s.rawImageMu.Unlock()
				close(call.done)
			}()
			ref, err = build()
		}()
		return ref, err
	}
}

// compilePage 零拷贝访问ooxRenderer.ViewPageScene并将单页编译压缩为PDF页面载荷
// 入参: ctx 取消上下文, r ooxgo渲染器, srcIdx 源逻辑页索引, zw 复用zlib压缩器, zbuf 复用压缩缓冲指针
// 返回: ooxDirectPDFCompiledPage 编译后的单页PDF载荷
func (s *ooxDirectPDFSession) compilePage(ctx context.Context, r *ooxgo.Renderer, srcIdx int, zw *gfxgo.ZlibWriter, zbuf *[]byte) ooxDirectPDFCompiledPage {
	var result ooxDirectPDFCompiledPage
	err := r.ViewPageScene(ctx, srcIdx, func(scene *ooxgo.PageScene) error {
		if scene == nil {
			return nil
		}
		wPt, hPt := scene.Width, scene.Height
		if !finite(wPt) || !finite(hPt) || wPt <= 0 || hPt <= 0 {
			wPt, hPt = ooxDefaultWidthPt, ooxDefaultHeightPt
		}
		result.widthPt = wPt
		result.heightPt = hPt
		pb := &ooxDirectPDFPageBuilder{
			ctx:        ctx,
			session:    s,
			cb:         codecpdf.NewContentBuilder(s),
			widthPt:    wPt,
			heightPt:   hPt,
			ptToPDFMM:  gfxgo.Affine(ooxMMPerPt, 0, 0, -ooxMMPerPt, 0, hPt*ooxMMPerPt),
			localFonts: make(map[ooxFontPtrKey]*codecpdf.FontSource, 8),
			localOT:    make(map[*codecpdf.FontSource]*ooxFontOTMeta, 8),
		}
		if err := pb.renderScene(scene); err != nil {
			return err
		}
		raw, res := pb.finishStream()
		scratch := zw.CompressAppend((*zbuf)[:0], raw)
		*zbuf = scratch
		comp := make([]byte, len(scratch))
		copy(comp, scratch)
		if cap(scratch) > 1<<20 {
			*zbuf = nil
		}
		result.compressed = comp
		if res != nil {
			result.resources = res.Clone()
			result.usesTransparency = pb.usedBlend || len(res.ExtGStates) > 0 || len(res.XObjects) > 0 || len(res.Patterns) > 0
		} else {
			result.usesTransparency = pb.usedBlend
		}
		result.links = pb.links
		return nil
	})
	if err != nil {
		result.err = err
	}
	return result
}

// renderScene 遍历单页PageScene的背景、矢量、文字、图像与链接热区并写入ContentBuilder
// 入参: scene 只读页面场景视图
// 返回: error 渲染或取消错误
func (b *ooxDirectPDFPageBuilder) renderScene(scene *ooxgo.PageScene) error {
	b.sceneBg = scene.Background
	if scene.Background.A > 0 && !(scene.Background.R > 0.999 && scene.Background.G > 0.999 && scene.Background.B > 0.999 && scene.Background.A > 0.999) {
		var bgPath gfxgo.PathBuilder
		bgPath.AddRect(gfxgo.RectXYWH(0, 0, b.widthPt, b.heightPt))
		b.cb.RenderPath(bgPath.Build(), codecpdf.PathStyle{
			Fill:     gfxgo.Solid(scene.Background),
			HasFill:  true,
			FillRule: gfxgo.FillNonZero,
		}, b.ptToPDFMM)
	}
	if err := b.emitElements(scene.Elements, ooxGroupFrame{matrix: gfxgo.Identity(), opacity: 1.0}, nil); err != nil {
		return err
	}
	for _, lk := range scene.Links {
		if lk.Bounds.Empty() {
			continue
		}
		b.links = append(b.links, ooxDirectPDFPageLink{
			rectPt:     lk.Bounds,
			uri:        lk.URI,
			targetPage: lk.TargetPage,
			targetYPt:  lk.TargetY,
		})
	}
	return nil
}

// pushClips 将裁剪栈中全部非空PDF毫米路径按外到内及各自绕数规则逐层压入复用裁剪作用域栈并返回压入前深度
// 入参: clips 当前裁剪路径栈
// 返回: int 压入前的标记栈基址，供popClips回滚
func (b *ooxDirectPDFPageBuilder) pushClips(clips []ooxDirectPDFClip) int {
	base := len(b.clipMarks)
	if len(clips) == 0 {
		return base
	}
	for _, c := range clips {
		if c.path.Empty() {
			continue
		}
		b.clipMarks = append(b.clipMarks, b.cb.BeginNativeTextScopeWithRule(c.path, c.rule == gfxgo.FillEvenOdd, "", nil))
	}
	return base
}

// popClips 按后进先出顺序闭合自base起压入的嵌套裁剪路径作用域并严格还原PDF图形状态栈
// 入参: base pushClips返回的标记栈基址
func (b *ooxDirectPDFPageBuilder) popClips(base int) {
	for i := len(b.clipMarks) - 1; i >= base; i-- {
		b.cb.EndNativeTextScope(b.clipMarks[i], true)
	}
	b.clipMarks = b.clipMarks[:base]
}

// renderPathWithClips 在完整嵌套裁剪链保护下输出单条PDF矢量路径
// 入参: path 几何路径, style 绘制样式, m 变换矩阵, clips 当前裁剪路径栈
func (b *ooxDirectPDFPageBuilder) renderPathWithClips(path gfxgo.Path, style codecpdf.PathStyle, m gfxgo.Matrix, clips []ooxDirectPDFClip) {
	if path.Empty() {
		return
	}
	marks := b.pushClips(clips)
	b.cb.RenderPath(path, style, m)
	b.popClips(marks)
}

// newCB 按当前构建器是否属于Form XObject创建对应的PDF内容流构建器
// 返回: *codecpdf.ContentBuilder 内容流构建器
func (b *ooxDirectPDFPageBuilder) newCB() *codecpdf.ContentBuilder {
	if b.isForm {
		return codecpdf.NewFormContentBuilder(b.session)
	}
	return codecpdf.NewContentBuilder(b.session)
}

// resolveLocalFontOTMeta 在单页编译期间优先命中页内OpenType元数据快表再查询会话缓存
// 入参: src PDF字体来源
// 返回: *ooxFontOTMeta OpenType排版元数据
func (b *ooxDirectPDFPageBuilder) resolveLocalFontOTMeta(src *codecpdf.FontSource) *ooxFontOTMeta {
	if src == nil || src.SFNT == nil {
		return nil
	}
	if b.localOT == nil {
		b.localOT = make(map[*codecpdf.FontSource]*ooxFontOTMeta, 8)
	}
	if meta, ok := b.localOT[src]; ok {
		return meta
	}
	meta := b.session.resolveFontOTMeta(src)
	b.localOT[src] = meta
	return meta
}

// renderOffscreenWithBg 将指定子场景按可选背景色以高精度离屏光栅化后贴入PDF
// 入参: boundsPt 世界pt包围盒, opacity 累计不透明度, clips 当前裁剪栈, bg 可选离屏背景色（nil按透明底渲染）, elems 子场景元素切片
// 返回: error 渲染或写入错误
func (b *ooxDirectPDFPageBuilder) renderOffscreenWithBg(boundsPt gfxgo.Rect, opacity float64, clips []ooxDirectPDFClip, bg *gfxgo.Color, elems []ooxgo.SceneElement) error {
	if boundsPt.Empty() || len(elems) == 0 {
		return nil
	}
	_, _, effScale, ok := ooxClampRasterSize(boundsPt.Width(), boundsPt.Height(), b.session.fallbackDPI)
	if !ok {
		return nil
	}
	dpi := effScale * 72.0
	if bg == nil {
		tr := gfxgo.Transparent
		bg = &tr
	}
	opts := ooxgo.RenderOptions{
		DPI:        dpi,
		Background: bg,
		FontCache:  b.session.fontCache,
	}
	if b.session != nil && b.session.warnings != nil {
		opts.Warning = b.session.warnings.add
	}
	rgba, err := ooxgo.RenderSubScene(b.ctx, elems, boundsPt, opts)
	if err != nil || rgba == nil {
		return err
	}
	return b.drawDecodedImage(rgba, nil, boundsPt, gfxgo.Identity(), opacity, clips)
}

// renderOffscreenAndDraw 将需要特效、复杂混合或图案渐变的局部子场景以高精度离屏光栅化后贴入PDF
// 入参: boundsPt 世界pt包围盒, opacity 累计不透明度, clips 当前裁剪栈, elems 子场景元素切片
// 返回: error 渲染或写入错误
func (b *ooxDirectPDFPageBuilder) renderOffscreenAndDraw(boundsPt gfxgo.Rect, opacity float64, clips []ooxDirectPDFClip, elems []ooxgo.SceneElement) error {
	return b.renderOffscreenWithBg(boundsPt, opacity, clips, nil, elems)
}

// collectSubLinks 遍历即将走离屏光栅化通道的透明组子元素树并保留组内文本超链接热区
// 入参: elems 组内子场景元素切片, baseMat 外层已合并的组变换矩阵
func (b *ooxDirectPDFPageBuilder) collectSubLinks(elems []ooxgo.SceneElement, baseMat gfxgo.Matrix) {
	if len(elems) == 0 {
		return
	}
	matStack := []gfxgo.Matrix{baseMat}
	for _, el := range elems {
		cur := matStack[len(matStack)-1]
		switch el.Kind {
		case ooxgo.SceneElementGroupPush:
			next := cur
			if el.Group != nil {
				next = ooxCombineMatrix(cur, el.Group.Matrix)
			}
			matStack = append(matStack, next)
		case ooxgo.SceneElementGroupPop:
			if len(matStack) > 1 {
				matStack = matStack[:len(matStack)-1]
			}
		case ooxgo.SceneElementText:
			if t := el.Text; t != nil {
				if uri := strings.TrimSpace(t.LinkURI); uri != "" {
					matPt := ooxCombineMatrix(cur, t.Matrix)
					if linkRect := ooxDirectTextLinkRectPt(t, matPt); !linkRect.Empty() {
						b.links = append(b.links, ooxDirectPDFPageLink{
							rectPt:     linkRect,
							uri:        uri,
							targetPage: -1,
						})
					}
				}
			}
		}
	}
}

// drawDecodedImage 将解码图像或直通图像流编码为去重PDF Image XObject并绘制至目标局部pt矩形
// 入参: img 解码图像（raw非nil时可为nil）, raw 原始直通流, fullRectPt 局部pt坐标目标矩形, matPt 局部到页面pt矩阵, opacity 累计不透明度, clips 裁剪栈
// 返回: error 编码或写入错误
func (b *ooxDirectPDFPageBuilder) drawDecodedImage(img image.Image, raw *codecpdf.RawImage, fullRectPt gfxgo.Rect, matPt gfxgo.Matrix, opacity float64, clips []ooxDirectPDFClip) error {
	if fullRectPt.Empty() || (img == nil && raw == nil) {
		return nil
	}
	var sum [32]byte
	if raw != nil {
		sum = sha256.Sum256(raw.Data)
	} else {
		sum = ooxDirectHashImage(img)
	}
	worldRect := fullRectPt.Transform(matPt)
	var target image.Point
	if b.session.compression.Mode == CompressionLossy {
		target = codecpdf.TargetImageSize(worldRect.Width()*ooxMMPerPt, worldRect.Height()*ooxMMPerPt, b.session.compression.ImageDPI())
	}
	key := ooxDirectPDFImageKey{
		sum:     sum,
		targetW: target.X,
		targetH: target.Y,
		alpha:   raw == nil,
	}
	ref, err := b.session.writeImageStream(b.ctx, raw, img, key, target)
	if err != nil {
		return err
	}
	return b.drawImageRef(ref, fullRectPt, matPt, opacity, clips)
}

// drawImageRef 使用已写出的PDF Image XObject引用将图像绘制至目标局部pt矩形
// 入参: ref 已写出图像引用信息, fullRectPt 局部pt坐标目标矩形, matPt 局部到页面pt矩阵, opacity 累计不透明度, clips 裁剪栈
// 返回: error 绘制错误
func (b *ooxDirectPDFPageBuilder) drawImageRef(ref ooxDirectPDFImageRef, fullRectPt gfxgo.Rect, matPt gfxgo.Matrix, opacity float64, clips []ooxDirectPDFClip) error {
	if ref.w <= 0 || ref.h <= 0 {
		return nil
	}
	pixToLocalPt := gfxgo.Affine(
		fullRectPt.Width()/float64(ref.w), 0,
		0, -fullRectPt.Height()/float64(ref.h),
		fullRectPt.Min.X, fullRectPt.Max.Y,
	)
	imgMat := b.ptToPDFMM.Mul(matPt).Mul(pixToLocalPt)
	alphaByte := uint8(clampUnitByte(ooxClampOpacity(opacity)))
	nonEmpty := make([]ooxDirectPDFClip, 0, len(clips))
	for _, c := range clips {
		if !c.path.Empty() {
			nonEmpty = append(nonEmpty, c)
		}
	}
	if len(nonEmpty) == 0 {
		b.cb.DrawImageAlpha(ref.name, ref.ref, ref.w, ref.h, imgMat, gfxgo.Path{}, alphaByte, gfxgo.BlendNormal)
		return nil
	}
	last := nonEmpty[len(nonEmpty)-1]
	outerMarks := b.pushClips(nonEmpty[:len(nonEmpty)-1])
	b.cb.DrawImageAlphaWithClipRule(ref.name, ref.ref, ref.w, ref.h, imgMat, last.path, last.rule == gfxgo.FillEvenOdd, alphaByte, gfxgo.BlendNormal)
	b.popClips(outerMarks)
	return nil
}

// flushCurrentCB 将当前内容流构建器内容隔离包入q/Q写入页面流并合并资源字典后重置构建器
func (b *ooxDirectPDFPageBuilder) flushCurrentCB() {
	if b.cb == nil {
		return
	}
	b.cb.EndText()
	raw := b.cb.Bytes()
	if len(raw) > 0 {
		if len(b.streamBuf) > 0 {
			b.streamBuf = append(b.streamBuf, ' ')
		}
		b.streamBuf = append(b.streamBuf, "q "...)
		b.streamBuf = append(b.streamBuf, raw...)
		b.streamBuf = append(b.streamBuf, " Q"...)
		if b.mergedRes == nil {
			b.mergedRes = &codecpdf.ContentResources{}
		}
		ooxDirectMergePDFResources(b.mergedRes, b.cb.Resources())
	}
	b.cb = b.newCB()
}

// finishStream 返回单页或子表单最终内容流字节与合并后的资源表
// 返回: []byte 内容流字节, *codecpdf.ContentResources 资源字典
func (b *ooxDirectPDFPageBuilder) finishStream() ([]byte, *codecpdf.ContentResources) {
	if !b.usedBlend && len(b.streamBuf) == 0 {
		b.cb.EndText()
		return b.cb.Bytes(), b.cb.Resources()
	}
	b.flushCurrentCB()
	return b.streamBuf, b.mergedRes
}

// withBlendMode 在独立PDF图形状态q /BM gs ... Q中执行绘制回调以精确应用非Normal混合模式
// 入参: mode 目标图形混合模式, fn 子构建器绘制回调
// 返回: error 绘制错误
func (b *ooxDirectPDFPageBuilder) withBlendMode(mode gfxgo.BlendMode, fn func(sub *ooxDirectPDFPageBuilder) error) error {
	bm, ok := ooxDirectPDFBlendName(mode)
	if !ok {
		return fn(b)
	}
	b.usedBlend = true
	b.flushCurrentCB()
	sub := &ooxDirectPDFPageBuilder{
		ctx:        b.ctx,
		session:    b.session,
		cb:         b.newCB(),
		isForm:     b.isForm,
		sceneBg:    b.sceneBg,
		widthPt:    b.widthPt,
		heightPt:   b.heightPt,
		ptToPDFMM:  b.ptToPDFMM,
		localFonts: b.localFonts,
		localOT:    b.localOT,
	}
	if err := fn(sub); err != nil {
		return err
	}
	if len(sub.links) > 0 {
		b.links = append(b.links, sub.links...)
	}
	subRaw, subRes := sub.finishStream()
	if len(subRaw) == 0 {
		return nil
	}
	gsName, gsRef := b.session.blendExtGState(bm)
	if b.mergedRes == nil {
		b.mergedRes = &codecpdf.ContentResources{}
	}
	if b.mergedRes.ExtGStates == nil {
		b.mergedRes.ExtGStates = make(map[pdfgo.Name]pdfgo.Reference)
	}
	b.mergedRes.ExtGStates[gsName] = gsRef
	ooxDirectMergePDFResources(b.mergedRes, subRes)
	if len(b.streamBuf) > 0 {
		b.streamBuf = append(b.streamBuf, ' ')
	}
	b.streamBuf = append(b.streamBuf, "q /"...)
	b.streamBuf = append(b.streamBuf, gsName...)
	b.streamBuf = append(b.streamBuf, " gs "...)
	b.streamBuf = append(b.streamBuf, subRaw...)
	b.streamBuf = append(b.streamBuf, " Q"...)
	return nil
}

// drawFormWithClips 在嵌套裁剪链保护下将PDF Transparency Group Form XObject贴回页面
// 入参: name Form资源名, ref Form引用, opacity 整体不透明度, clips 当前裁剪栈
func (b *ooxDirectPDFPageBuilder) drawFormWithClips(name pdfgo.Name, ref pdfgo.Reference, opacity float64, clips []ooxDirectPDFClip) {
	alphaByte := uint8(clampUnitByte(ooxClampOpacity(opacity)))
	inv := 1.0 / codecpdf.PtPerMM
	formMat := gfxgo.Scale(inv, inv)
	marks := b.pushClips(clips)
	b.cb.DrawForm(name, ref, formMat, gfxgo.Path{}, alphaByte, gfxgo.BlendNormal)
	b.popClips(marks)
}

// emitIsolatedBlendForm 将带PDF原生非Normal混合模式的组或单图元封装入独立隔离Transparency Group Form XObject后贴回页面
// 入参: mode PDF混合模式, opacity 整体不透明度, clips 外层裁剪栈, build 表单内部绘制回调
// 返回: error 表单构建或写出错误
func (b *ooxDirectPDFPageBuilder) emitIsolatedBlendForm(mode gfxgo.BlendMode, opacity float64, clips []ooxDirectPDFClip, build func(formPB *ooxDirectPDFPageBuilder) error) error {
	formPB := &ooxDirectPDFPageBuilder{
		ctx:        b.ctx,
		session:    b.session,
		cb:         codecpdf.NewFormContentBuilder(b.session),
		isForm:     true,
		sceneBg:    b.sceneBg,
		widthPt:    b.widthPt,
		heightPt:   b.heightPt,
		ptToPDFMM:  b.ptToPDFMM,
		localFonts: b.localFonts,
		localOT:    b.localOT,
	}
	if err := build(formPB); err != nil {
		return err
	}
	if len(formPB.links) > 0 {
		b.links = append(b.links, formPB.links...)
	}
	formRaw, formRes := formPB.finishStream()
	if len(formRaw) == 0 {
		return nil
	}
	formName, formRef, fErr := b.session.writeFormStream(b.widthPt, b.heightPt, formRaw, formRes)
	if fErr != nil {
		return fErr
	}
	return b.withBlendMode(mode, func(drawPB *ooxDirectPDFPageBuilder) error {
		drawPB.drawFormWithClips(formName, formRef, opacity, clips)
		return nil
	})
}

// emitElements 递归处理PageScene显示列表中的组、裁剪、路径、文本与图像图元
// 入参: elems 场景元素切片, initState 初始累计状态, initClips 初始裁剪栈
// 返回: error 渲染或取消错误
func (b *ooxDirectPDFPageBuilder) emitElements(elems []ooxgo.SceneElement, initState ooxGroupFrame, initClips []ooxDirectPDFClip) error {
	groupStack := []ooxGroupFrame{initState}
	clipStack := append([]ooxDirectPDFClip(nil), initClips...)
	var clipDepth []int
	compositeNonNativeBlend := func(endIdx int, targetBoundsPt gfxgo.Rect, curClips []ooxDirectPDFClip) error {
		if targetBoundsPt.Empty() {
			return nil
		}
		prefix := ooxCloseScenePrefix(elems, endIdx)
		if len(prefix) == 0 {
			return nil
		}
		if (!initState.matrix.IsZero() && !initState.matrix.IsIdentity()) || (initState.opacity > 0 && initState.opacity < 1-1e-4) || ooxHasActiveEffects(initState.effects) {
			wrapped := make([]ooxgo.SceneElement, 0, len(prefix)+2)
			wrapped = append(wrapped, ooxgo.SceneElement{
				Kind: ooxgo.SceneElementGroupPush,
				Group: &ooxgo.SceneGroup{
					Matrix:  initState.matrix,
					Opacity: ooxClampOpacity(initState.opacity),
					Effects: initState.effects,
				},
			})
			wrapped = append(wrapped, prefix...)
			wrapped = append(wrapped, ooxgo.SceneElement{Kind: ooxgo.SceneElementGroupPop})
			prefix = wrapped
		}
		if len(initClips) > 0 {
			if invMM, okInv := b.ptToPDFMM.Invert(); okInv {
				wrapped := make([]ooxgo.SceneElement, 0, len(prefix)+len(initClips)*2)
				pushed := 0
				for _, ic := range initClips {
					if ic.path.Empty() {
						continue
					}
					wrapped = append(wrapped, ooxgo.SceneElement{
						Kind: ooxgo.SceneElementClipPush,
						Clip: &ooxgo.SceneClip{
							Path: ic.path.Transform(invMM),
							Rule: ic.rule,
						},
					})
					pushed++
				}
				if pushed > 0 {
					wrapped = append(wrapped, prefix...)
					for range pushed {
						wrapped = append(wrapped, ooxgo.SceneElement{Kind: ooxgo.SceneElementClipPop})
					}
					prefix = wrapped
				}
			}
		}
		var bgPtr *gfxgo.Color
		if b.sceneBg.A > 1e-6 {
			bg := b.sceneBg
			bgPtr = &bg
		}
		return b.renderOffscreenWithBg(targetBoundsPt, 1.0, curClips, bgPtr, prefix)
	}
	for i := 0; i < len(elems); i++ {
		if err := b.ctx.Err(); err != nil {
			return err
		}
		el := elems[i]
		cur := groupStack[len(groupStack)-1]
		switch el.Kind {
		case ooxgo.SceneElementGroupPush:
			grpBlend := el.BlendMode
			if el.Group != nil && ooxIsNonNormalBlend(el.Group.BlendMode) {
				grpBlend = el.Group.BlendMode
			}
			_, hasPDFBlend := ooxDirectPDFBlendName(grpBlend)
			hasNonNativeBlend := ooxIsNonNormalBlend(grpBlend) && !hasPDFBlend
			hasGroupOp := el.Group != nil && el.Group.Opacity > 0 && el.Group.Opacity < 1-1e-4
			hasGroupEff := el.Group != nil && ooxHasActiveEffects(el.Group.Effects)
			if hasGroupOp || hasGroupEff || hasPDFBlend || hasNonNativeBlend {
				if popIdx := ooxFindMatchingGroupPop(elems, i); popIdx > i+1 {
					sub := elems[i+1 : popIdx]
					visCount, _ := ooxAnalyzeGroupContents(sub)
					if (hasGroupOp && visCount > 1) || hasGroupEff || hasPDFBlend || hasNonNativeBlend {
						grpMat := cur.matrix
						grpOp := 1.0
						var grpEff *ooxgo.SceneEffects
						if el.Group != nil {
							grpMat = ooxCombineMatrix(cur.matrix, el.Group.Matrix)
							grpOp = ooxClampOpacity(el.Group.Opacity)
							grpEff = el.Group.Effects
						}
						if hasNonNativeBlend {
							ub := ooxDirectEstimateSubBoundsPt(sub, grpMat)
							if !ub.Empty() {
								eff := grpEff
								if eff == nil {
									eff = cur.effects
								}
								rb := ooxEstimateEffectBoundsPt(ub, eff, grpMat)
								if err := compositeNonNativeBlend(popIdx, rb, clipStack); err != nil {
									return err
								}
								b.collectSubLinks(sub, grpMat)
								i = popIdx
								continue
							}
						}
						if hasPDFBlend && !hasGroupEff {
							if err := b.emitIsolatedBlendForm(grpBlend, cur.opacity*grpOp, clipStack, func(formPB *ooxDirectPDFPageBuilder) error {
								return formPB.emitElements(sub, ooxGroupFrame{matrix: grpMat, opacity: 1.0, effects: cur.effects}, nil)
							}); err != nil {
								return err
							}
							i = popIdx
							continue
						}
						ub := ooxDirectEstimateSubBoundsPt(sub, grpMat)
						if !ub.Empty() {
							eff := grpEff
							if eff == nil {
								eff = cur.effects
							}
							rb := ooxEstimateEffectBoundsPt(ub, eff, grpMat)
							wrapped := make([]ooxgo.SceneElement, 0, len(sub)+4)
							wrapped = append(wrapped, ooxgo.SceneElement{
								Kind:  ooxgo.SceneElementGroupPush,
								Group: &ooxgo.SceneGroup{Opacity: 1, Matrix: cur.matrix},
							})
							headEl := elems[i]
							headEl.BlendMode = gfxgo.BlendNormal
							if headEl.Group != nil {
								gCopy := *headEl.Group
								gCopy.BlendMode = gfxgo.BlendNormal
								headEl.Group = &gCopy
							}
							wrapped = append(wrapped, headEl)
							wrapped = append(wrapped, elems[i+1:popIdx+1]...)
							wrapped = append(wrapped, ooxgo.SceneElement{Kind: ooxgo.SceneElementGroupPop})
							if err := b.withBlendMode(grpBlend, func(drawPB *ooxDirectPDFPageBuilder) error {
								return drawPB.renderOffscreenAndDraw(rb, cur.opacity, clipStack, wrapped)
							}); err != nil {
								return err
							}
							b.collectSubLinks(sub, grpMat)
							i = popIdx
							continue
						}
					}
				}
			}
			next := cur
			if el.Group != nil {
				next.matrix = ooxCombineMatrix(cur.matrix, el.Group.Matrix)
				next.opacity = cur.opacity * ooxClampOpacity(el.Group.Opacity)
				if el.Group.Effects != nil {
					next.effects = el.Group.Effects
				}
			}
			groupStack = append(groupStack, next)
		case ooxgo.SceneElementGroupPop:
			if len(groupStack) > 1 {
				groupStack = groupStack[:len(groupStack)-1]
			}
		case ooxgo.SceneElementClipPush:
			pushed := 0
			if el.Clip != nil && !el.Clip.Path.Empty() {
				cm := b.ptToPDFMM.Mul(ooxCombineMatrix(cur.matrix, el.Clip.Matrix))
				clipStack = append(clipStack, ooxDirectPDFClip{
					path: el.Clip.Path.Transform(cm),
					rule: el.Clip.Rule,
				})
				pushed = 1
			}
			clipDepth = append(clipDepth, pushed)
		case ooxgo.SceneElementClipPop:
			if len(clipDepth) > 0 {
				pushed := clipDepth[len(clipDepth)-1]
				clipDepth = clipDepth[:len(clipDepth)-1]
				if pushed > 0 && len(clipStack) >= len(initClips)+pushed {
					clipStack = clipStack[:len(clipStack)-pushed]
				}
			}
		case ooxgo.SceneElementPath:
			if ooxIsNonNormalBlend(el.BlendMode) {
				if el.Path == nil || el.Path.Path.Empty() {
					continue
				}
				if _, ok := ooxDirectPDFBlendName(el.BlendMode); ok {
					pCopy := *el.Path
					pOp := cur.opacity * ooxClampOpacity(pCopy.Opacity)
					pCopy.Opacity = 1.0
					if err := b.emitIsolatedBlendForm(el.BlendMode, pOp, clipStack, func(formPB *ooxDirectPDFPageBuilder) error {
						return formPB.emitPath(&pCopy, ooxGroupFrame{matrix: cur.matrix, opacity: 1.0, effects: cur.effects}, nil)
					}); err != nil {
						return err
					}
					continue
				}
				mp := ooxCombineMatrix(cur.matrix, el.Path.Matrix)
				pb := el.Path.Path.Transform(mp).Bounds()
				if el.Path.Stroke != nil && el.Path.Stroke.Width > 0 {
					pad := el.Path.Stroke.Width * ooxMatrixMaxScale(mp) * 2.5
					pb = gfxgo.Rect{Min: gfxgo.Pt(pb.Min.X-pad, pb.Min.Y-pad), Max: gfxgo.Pt(pb.Max.X+pad, pb.Max.Y+pad)}
				}
				eff := el.Path.Effects
				if eff == nil {
					eff = cur.effects
				}
				rb := ooxEstimateEffectBoundsPt(pb, eff, mp)
				if err := compositeNonNativeBlend(i, rb, clipStack); err != nil {
					return err
				}
				continue
			}
			if err := b.emitPath(el.Path, cur, clipStack); err != nil {
				return err
			}
		case ooxgo.SceneElementText:
			if ooxIsNonNormalBlend(el.BlendMode) {
				if el.Text == nil || (el.Text.Text == "" && len(el.Text.Glyphs) == 0) {
					continue
				}
				if _, ok := ooxDirectPDFBlendName(el.BlendMode); ok {
					if err := b.emitIsolatedBlendForm(el.BlendMode, cur.opacity, clipStack, func(formPB *ooxDirectPDFPageBuilder) error {
						return formPB.emitText(el.Text, ooxGroupFrame{matrix: cur.matrix, opacity: 1.0, effects: cur.effects}, nil)
					}); err != nil {
						return err
					}
					continue
				}
				mp := ooxCombineMatrix(cur.matrix, el.Text.Matrix)
				tb := ooxDirectTextBoundsPt(el.Text, mp)
				eff := el.Text.Effects
				if eff == nil {
					eff = cur.effects
				}
				rb := ooxEstimateEffectBoundsPt(tb, eff, mp)
				if err := compositeNonNativeBlend(i, rb, clipStack); err != nil {
					return err
				}
				if uri := strings.TrimSpace(el.Text.LinkURI); uri != "" {
					if linkRect := ooxDirectTextLinkRectPt(el.Text, mp); !linkRect.Empty() {
						b.links = append(b.links, ooxDirectPDFPageLink{rectPt: linkRect, uri: uri, targetPage: -1})
					}
				}
				if actualText := ooxDirectGlyphsText(el.Text.Text, el.Text.Glyphs); actualText != "" {
					sizePt := el.Text.FontSize
					if !finite(sizePt) || sizePt <= 0 {
						sizePt = 11.0
					}
					baseY := el.Text.Baseline
					if !finite(baseY) || baseY == 0 {
						baseY = el.Text.Y + sizePt*0.85
					}
					mMM := b.ptToPDFMM.Mul(mp)
					o := mMM.TransformPoint(gfxgo.Pt(el.Text.X, baseY))
					ex := mMM.TransformPoint(gfxgo.Pt(el.Text.X+1.0, baseY))
					ey := mMM.TransformPoint(gfxgo.Pt(el.Text.X, baseY-1.0))
					tm := gfxgo.Affine((ex.X-o.X)/ooxMMPerPt, (ex.Y-o.Y)/ooxMMPerPt, (ey.X-o.X)/ooxMMPerPt, (ey.Y-o.Y)/ooxMMPerPt, o.X, o.Y)
					marks := b.pushClips(clipStack)
					b.cb.WriteInvisibleActualText(tm, sizePt*ooxMMPerPt, actualText, gfxgo.Path{})
					b.popClips(marks)
				}
				continue
			}
			if err := b.emitText(el.Text, cur, clipStack); err != nil {
				return err
			}
		case ooxgo.SceneElementImage:
			if ooxIsNonNormalBlend(el.BlendMode) {
				if el.Image == nil || el.Image.Bounds.Empty() {
					continue
				}
				if _, ok := ooxDirectPDFBlendName(el.BlendMode); ok {
					if err := b.withBlendMode(el.BlendMode, func(drawPB *ooxDirectPDFPageBuilder) error {
						return drawPB.emitImage(el.Image, cur, clipStack)
					}); err != nil {
						return err
					}
					continue
				}
				mp := ooxCombineMatrix(cur.matrix, el.Image.Matrix)
				eff := el.Image.Effects
				if eff == nil {
					eff = cur.effects
				}
				var rb gfxgo.Rect
				if ooxDirectImageHas3D(el.Image) {
					rb = ooxImage3DBoundsPt(el.Image, mp, eff)
				} else {
					rb = ooxEstimateEffectBoundsPt(el.Image.Bounds.Transform(mp), eff, mp)
				}
				if err := compositeNonNativeBlend(i, rb, clipStack); err != nil {
					return err
				}
				continue
			}
			if err := b.emitImage(el.Image, cur, clipStack); err != nil {
				return err
			}
		}
	}
	return nil
}

// emitPath 将单个ScenePath编译为PDF矢量路径或高精度离屏特效图像
// 入参: p 场景路径, state 累计状态, clips 当前裁剪栈
// 返回: error 渲染错误
func (b *ooxDirectPDFPageBuilder) emitPath(p *ooxgo.ScenePath, state ooxGroupFrame, clips []ooxDirectPDFClip) error {
	if p == nil || p.Path.Empty() {
		return nil
	}
	hasFill := p.Fill.Kind != ooxgo.ScenePaintNone
	hasStroke := p.Stroke != nil && p.Stroke.Paint.Kind != ooxgo.ScenePaintNone && p.Stroke.Width > 0
	if !hasFill && !hasStroke {
		return nil
	}
	effOp := state.opacity * ooxClampOpacity(p.Opacity)
	if effOp <= 1e-6 {
		return nil
	}
	matPt := ooxCombineMatrix(state.matrix, p.Matrix)
	eff := p.Effects
	if eff == nil {
		eff = state.effects
	}
	fillPaint, fillVisible, fillNative := ooxNativePDFScenePaint(p.Fill, effOp)
	hasFill = hasFill && fillVisible
	var strokePaint gfxgo.Paint
	strokeNative := true
	if hasStroke {
		var strokeVisible bool
		strokePaint, strokeVisible, strokeNative = ooxNativePDFScenePaint(p.Stroke.Paint, effOp)
		hasStroke = strokeVisible
	}
	if !hasFill && !hasStroke {
		return nil
	}
	var strokeCompound string
	if hasStroke && p.Stroke.Extra != nil {
		strokeCompound = strings.TrimSpace(p.Stroke.Extra.Compound)
	}
	needsOffscreen := ooxHasActiveEffects(eff) || (hasFill && !fillNative) || (hasStroke && !strokeNative) || (hasStroke && strokeCompound != "" && strings.ToLower(strokeCompound) != "sng")
	if needsOffscreen {
		wb := p.Path.Transform(matPt).Bounds()
		if hasStroke {
			pad := p.Stroke.Width * ooxMatrixMaxScale(matPt) * 2.5
			wb = gfxgo.Rect{Min: gfxgo.Pt(wb.Min.X-pad, wb.Min.Y-pad), Max: gfxgo.Pt(wb.Max.X+pad, wb.Max.Y+pad)}
		}
		rb := ooxEstimateEffectBoundsPt(wb, eff, matPt)
		pcopy := *p
		pcopy.Matrix = matPt
		pcopy.Effects = eff
		pcopy.Opacity = effOp
		return b.renderOffscreenAndDraw(rb, 1.0, clips, []ooxgo.SceneElement{{Kind: ooxgo.SceneElementPath, Path: &pcopy}})
	}
	mMM := b.ptToPDFMM.Mul(matPt)
	style := codecpdf.PathStyle{
		Fill:      fillPaint,
		HasFill:   hasFill,
		Stroke:    strokePaint,
		HasStroke: hasStroke,
		FillRule:  p.FillRule,
	}
	if style.HasStroke {
		var dashes []float64
		var dashOffset float64
		if p.Stroke.Extra != nil {
			dashOffset = p.Stroke.Extra.DashOffset
			if len(p.Stroke.Extra.Dash) > 0 {
				dashes = make([]float64, len(p.Stroke.Extra.Dash))
				for i, d := range p.Stroke.Extra.Dash {
					dashes[i] = max(d, 1e-3)
				}
			}
		}
		miter := p.Stroke.MiterLimit
		if !finite(miter) || miter <= 0 {
			miter = 10.0
		}
		style.Style = gfxgo.StrokeStyle{
			Width:      max(p.Stroke.Width, 1e-4),
			Cap:        p.Stroke.Cap,
			Join:       p.Stroke.Join,
			MiterLimit: &miter,
			Dashes:     dashes,
			DashOffset: dashOffset,
		}
	}
	b.renderPathWithClips(p.Path, style, mMM, clips)
	if style.HasStroke && p.Stroke.Extra != nil && (p.Stroke.Extra.HeadEnd != nil || p.Stroke.Extra.TailEnd != nil) {
		if hTip, hDir, tTip, tDir, ok := ooxPathEndpoints(p.Path); ok {
			emitArrow := func(tip, dir gfxgo.Point, end *ooxgo.SceneLineEnd) {
				ap, openStroke := ooxBuildArrowHeadPath(tip, dir, end, p.Stroke.Width)
				if ap.Empty() {
					return
				}
				if openStroke {
					b.renderPathWithClips(ap, codecpdf.PathStyle{
						Stroke:    strokePaint,
						HasStroke: true,
						Style: gfxgo.StrokeStyle{
							Width: style.Style.Width,
							Cap:   gfxgo.CapRound,
							Join:  gfxgo.JoinRound,
						},
					}, mMM, clips)
				} else {
					b.renderPathWithClips(ap, codecpdf.PathStyle{
						Fill:     strokePaint,
						HasFill:  true,
						FillRule: gfxgo.FillNonZero,
					}, mMM, clips)
				}
			}
			emitArrow(hTip, hDir, p.Stroke.Extra.HeadEnd)
			emitArrow(tTip, tDir, p.Stroke.Extra.TailEnd)
		}
	}
	return nil
}

// resolveLocalFontSource 在单页编译期间优先命中页内指针快表再查会话共享字体缓存
// 入参: data 字体字节, idx 集合字面索引, family 字体族
// 返回: *codecpdf.FontSource PDF字体来源
func (b *ooxDirectPDFPageBuilder) resolveLocalFontSource(data []byte, idx int, family string) *codecpdf.FontSource {
	if len(data) == 0 {
		return nil
	}
	ptrKey := ooxFontPtrKey{ptr: unsafe.SliceData(data), size: len(data), index: idx}
	if src, ok := b.localFonts[ptrKey]; ok {
		return src
	}
	src := b.session.resolveFontSource(data, idx, family)
	if src != nil {
		b.localFonts[ptrKey] = src
	}
	return src
}

// emitDirectTextUnderline 在当前PDF裁剪作用域内绘制指定线型的水平文本下划线（支持双线、粗线、虚线、波浪与按词下划线）
// 入参: uStyle 线型名称, uy 纵坐标pt, startX 起始横坐标pt, endX 结束横坐标pt, sizePt 字号pt, thick 基础线宽pt, clr 下划线颜色, wordSegs 按词下划线区间列表, mMM 局部pt到PDF毫米矩阵
func (b *ooxDirectPDFPageBuilder) emitDirectTextUnderline(uStyle string, uy, startX, endX, sizePt, thick float64, clr gfxgo.Color, wordSegs [][2]float64, mMM gfxgo.Matrix) {
	if clr.A <= 1e-6 || endX <= startX {
		return
	}
	paint := gfxgo.Solid(clr)
	emitLine := func(yPt, wPt float64, dash []float64) {
		var pb gfxgo.PathBuilder
		pb.MoveTo(gfxgo.Pt(startX, yPt))
		pb.LineTo(gfxgo.Pt(endX, yPt))
		b.cb.RenderPath(pb.Build(), codecpdf.PathStyle{
			Stroke:    paint,
			HasStroke: true,
			Style:     gfxgo.StrokeStyle{Width: wPt, Cap: gfxgo.CapButt, Join: gfxgo.JoinMiter, Dashes: dash},
		}, mMM)
	}
	heavy := thick * 2.0
	switch uStyle {
	case "dbl", "double":
		emitLine(uy, thick*0.85, nil)
		emitLine(uy+thick*2.2, thick*0.85, nil)
	case "heavy", "thick":
		emitLine(uy+thick, heavy, nil)
	case "dotted":
		emitLine(uy+thick*0.5, thick, []float64{thick, thick * 1.5})
	case "dottedheavy":
		emitLine(uy+thick, heavy, []float64{heavy, heavy * 1.2})
	case "dash", "dashed":
		emitLine(uy+thick*0.5, thick, []float64{thick * 4.0, thick * 2.5})
	case "dashheavy", "dashedheavy":
		emitLine(uy+thick, heavy, []float64{heavy * 3.5, heavy * 2.0})
	case "dashlong":
		emitLine(uy+thick*0.5, thick, []float64{thick * 8.0, thick * 3.0})
	case "dashlongheavy":
		emitLine(uy+thick, heavy, []float64{heavy * 6.0, heavy * 2.5})
	case "dotdash", "dashdot":
		emitLine(uy+thick*0.5, thick, []float64{thick * 4.0, thick * 2.0, thick, thick * 2.0})
	case "dotdashheavy", "dashdotheavy":
		emitLine(uy+thick, heavy, []float64{heavy * 3.5, heavy * 1.8, heavy, heavy * 1.8})
	case "dotdotdash", "dashdotdot":
		emitLine(uy+thick*0.5, thick, []float64{thick * 4.0, thick * 2.0, thick, thick * 2.0, thick, thick * 2.0})
	case "dotdotdashheavy", "dashdotdotheavy":
		emitLine(uy+thick, heavy, []float64{heavy * 3.5, heavy * 1.6, heavy, heavy * 1.6, heavy, heavy * 1.6})
	case "wave", "wavy", "wavyheavy", "wavydbl", "wavydouble":
		w := max(thick*0.9, 0.5)
		if uStyle == "wavyheavy" {
			w = max(thick*1.8, 1.0)
		} else if uStyle == "wavydbl" || uStyle == "wavydouble" {
			w = max(thick*0.8, 0.45)
		}
		amp := max(sizePt*0.09, 0.9)
		step := max(sizePt*0.24, 2.5)
		emitWave := func(wAcross float64) {
			var pb gfxgo.PathBuilder
			pb.MoveTo(gfxgo.Pt(startX, wAcross))
			sign := 1.0
			for pos := startX; pos < endX; pos += step {
				nextPos := min(pos+step, endX)
				mid := 0.5 * (pos + nextPos)
				pb.QuadTo(gfxgo.Pt(mid, wAcross+sign*amp), gfxgo.Pt(nextPos, wAcross))
				sign = -sign
			}
			b.cb.RenderPath(pb.Build(), codecpdf.PathStyle{
				Stroke:    paint,
				HasStroke: true,
				Style:     gfxgo.StrokeStyle{Width: w, Cap: gfxgo.CapRound, Join: gfxgo.JoinRound},
			}, mMM)
		}
		emitWave(uy + amp)
		if uStyle == "wavydbl" || uStyle == "wavydouble" {
			emitWave(uy + amp + max(sizePt*0.18, thick*2.2))
		}
	case "words":
		var pb gfxgo.PathBuilder
		for _, seg := range wordSegs {
			if seg[1] > seg[0] {
				pb.MoveTo(gfxgo.Pt(seg[0], uy+thick*0.5))
				pb.LineTo(gfxgo.Pt(seg[1], uy+thick*0.5))
			}
		}
		if wp := pb.Build(); !wp.Empty() {
			b.cb.RenderPath(wp, codecpdf.PathStyle{
				Stroke:    paint,
				HasStroke: true,
				Style:     gfxgo.StrokeStyle{Width: thick, Cap: gfxgo.CapButt, Join: gfxgo.JoinMiter},
			}, mMM)
		}
	default:
		emitLine(uy+thick*0.5, thick, nil)
	}
}

// emitDirectTextEmphasisMarks 在当前PDF裁剪作用域内按字形中心点绘制着重号装饰
// 入参: em 着重号样式名, centers 中心点坐标列表pt, sizePt 字号pt, clr 颜色, mMM 局部pt到PDF毫米矩阵
func (b *ooxDirectPDFPageBuilder) emitDirectTextEmphasisMarks(em string, centers []gfxgo.Point, sizePt float64, clr gfxgo.Color, mMM gfxgo.Matrix) {
	if len(centers) == 0 || clr.A <= 1e-6 {
		return
	}
	er := max(sizePt*0.075, 0.7)
	var pb gfxgo.PathBuilder
	for _, pt := range centers {
		switch em {
		case "circle":
			pb.AddCircle(pt, er*1.1)
		case "comma":
			pb.MoveTo(gfxgo.Pt(pt.X-er*0.8, pt.Y-er*0.9))
			pb.LineTo(gfxgo.Pt(pt.X+er*0.9, pt.Y+er*0.2))
			pb.LineTo(gfxgo.Pt(pt.X+er*0.2, pt.Y+er*1.0))
			pb.Close()
		default:
			pb.AddCircle(pt, er)
		}
	}
	mp := pb.Build()
	if mp.Empty() {
		return
	}
	paint := gfxgo.Solid(clr)
	if em == "circle" {
		b.cb.RenderPath(mp, codecpdf.PathStyle{
			Stroke:    paint,
			HasStroke: true,
			Style:     gfxgo.StrokeStyle{Width: max(sizePt*0.04, 0.45), Cap: gfxgo.CapRound, Join: gfxgo.JoinRound},
		}, mMM)
		return
	}
	b.cb.RenderPath(mp, codecpdf.PathStyle{
		Fill:     paint,
		HasFill:  true,
		FillRule: gfxgo.FillNonZero,
	}, mMM)
}

// emitText 将SceneText写出为真字体子集PDF文本流（含下划线、着重号、删除线、背景、彩色字形与特效叠加）
// 入参: t 场景文本, state 累计状态, clips 裁剪栈
// 返回: error 渲染错误
func (b *ooxDirectPDFPageBuilder) emitText(t *ooxgo.SceneText, state ooxGroupFrame, clips []ooxDirectPDFClip) error {
	if t == nil || (t.Text == "" && len(t.Glyphs) == 0) {
		return nil
	}
	effOp := state.opacity
	if effOp <= 1e-6 {
		return nil
	}
	matPt := ooxCombineMatrix(state.matrix, t.Matrix)
	eff := t.Effects
	if eff == nil {
		eff = state.effects
	}
	if uri := strings.TrimSpace(t.LinkURI); uri != "" {
		if linkRect := ooxDirectTextLinkRectPt(t, matPt); !linkRect.Empty() {
			b.links = append(b.links, ooxDirectPDFPageLink{
				rectPt:     linkRect,
				uri:        uri,
				targetPage: -1,
			})
		}
	}
	if t.Background != nil && t.Background.A > 0 && t.Width > 0 && t.Height > 0 {
		bgClr := *t.Background
		bgClr.A *= float32(effOp)
		var bgPath gfxgo.PathBuilder
		bgPath.AddRect(gfxgo.RectXYWH(t.X, t.Y, t.Width, t.Height))
		b.renderPathWithClips(bgPath.Build(), codecpdf.PathStyle{
			Fill:     gfxgo.Solid(bgClr),
			HasFill:  true,
			FillRule: gfxgo.FillNonZero,
		}, b.ptToPDFMM.Mul(matPt), clips)
	}
	sizePt := t.FontSize
	if !finite(sizePt) || sizePt <= 0 {
		sizePt = 11.0
	}
	ascPt := sizePt * 0.85
	baseY := t.Baseline
	if !finite(baseY) || baseY == 0 {
		baseY = t.Y + ascPt
	}
	scaleX := t.CharScaleX
	if !finite(scaleX) || scaleX <= 0 {
		scaleX = 1.0
	}
	charSpacing := t.CharSpacing
	if !finite(charSpacing) {
		charSpacing = 0
	}
	var fillPaint gfxgo.Paint
	hasFill := false
	complexFill := false
	if t.Fill != nil && t.Fill.Kind != ooxgo.ScenePaintNone {
		if t.Fill.Kind == ooxgo.ScenePaintSolid {
			fillPaint, hasFill, _ = ooxNativePDFScenePaint(*t.Fill, effOp)
		} else if _, vis, _ := ooxNativePDFScenePaint(*t.Fill, effOp); vis {
			complexFill = true
		}
	} else {
		c := t.Color
		c.A *= float32(effOp)
		if c.A > 1e-6 {
			fillPaint = gfxgo.Solid(c)
			hasFill = true
		}
	}
	if !complexFill {
		for _, g := range t.Glyphs {
			if g.Extra == nil {
				continue
			}
			if len(g.Extra.BitmapData) > 0 && (strings.EqualFold(strings.TrimSpace(g.Extra.BitmapFormat), "svg") || ooxIsSVGData(g.Extra.BitmapData)) {
				complexFill = true
				break
			}
			for _, cl := range g.Extra.ColorLayers {
				if cl.LayerOp != ooxgo.ColorGlyphLayerOpPaint || cl.HasComposite || (cl.HasClipBox && !cl.ClipBox.Empty()) || !cl.ClipOutline.Empty() {
					complexFill = true
					break
				}
				if cl.Paint != nil && cl.Paint.Kind != ooxgo.ScenePaintNone {
					tp := ooxTransformGlyphPaint(cl.Paint, cl.StopUseForeground, t.Color, gfxgo.Identity())
					if _, vis, native := ooxNativePDFScenePaint(tp, effOp); vis && !native {
						complexFill = true
						break
					}
				}
			}
			if complexFill {
				break
			}
		}
	}
	mMM := b.ptToPDFMM.Mul(matPt)
	sizeMM := sizePt * ooxMMPerPt
	buildTextMatrix := func(xPt, yPt float64) gfxgo.Matrix {
		o := mMM.TransformPoint(gfxgo.Pt(xPt, yPt))
		ex := mMM.TransformPoint(gfxgo.Pt(xPt+1.0, yPt))
		ey := mMM.TransformPoint(gfxgo.Pt(xPt, yPt-1.0))
		tm := gfxgo.Affine(
			(ex.X-o.X)/ooxMMPerPt, (ex.Y-o.Y)/ooxMMPerPt,
			(ey.X-o.X)/ooxMMPerPt, (ey.Y-o.Y)/ooxMMPerPt,
			o.X, o.Y,
		)
		if math.Abs(scaleX-1.0) > 1e-4 {
			tm = tm.Mul(gfxgo.Scale(scaleX, 1.0))
		}
		return tm
	}
	complexStroke := t.Stroke != nil && t.Stroke.Paint.Kind != ooxgo.ScenePaintNone && t.Stroke.Paint.Kind != ooxgo.ScenePaintSolid && t.Stroke.Width > 0
	if ooxHasActiveEffects(eff) || t.Emboss || t.Imprint || t.Vertical || complexFill || complexStroke {
		tb := ooxDirectTextBoundsPt(t, matPt)
		rb := ooxEstimateEffectBoundsPt(tb, eff, matPt)
		tcopy := *t
		tcopy.Matrix = matPt
		tcopy.Effects = eff
		tcopy.Background = nil
		if err := b.renderOffscreenAndDraw(rb, effOp, clips, []ooxgo.SceneElement{{Kind: ooxgo.SceneElementText, Text: &tcopy}}); err != nil {
			return err
		}
		if actualText := ooxDirectGlyphsText(t.Text, t.Glyphs); actualText != "" {
			marks := b.pushClips(clips)
			b.cb.WriteInvisibleActualText(buildTextMatrix(t.X, baseY), sizeMM, actualText, gfxgo.Path{})
			b.popClips(marks)
		}
		return nil
	}
	var strokeStyle *codecpdf.TextStrokeStyle
	var outlineStrokePaint gfxgo.Paint
	hasOutlineStroke := false
	if t.Stroke != nil && t.Stroke.Paint.Kind == ooxgo.ScenePaintSolid && t.Stroke.Width > 0 {
		sc := t.Stroke.Paint.Color
		sc.A *= float32(effOp)
		strokeRGBA := sc.ToRGBA8()
		if sc.A > 1e-6 && strokeRGBA.A > 0 {
			mode := 1
			if hasFill {
				mode = 2
			}
			fillAlpha := uint8(255)
			if hasFill {
				fillAlpha = fillPaint.Color.ToRGBA8().A
			}
			strokeScale := ooxMMPerPt
			if s := math.Sqrt(math.Abs(mMM.Determinant())); finite(s) && s > 0 {
				strokeScale = s
			}
			strokeStyle = &codecpdf.TextStrokeStyle{
				RenderMode:  mode,
				FillAlpha:   fillAlpha,
				HasFill:     hasFill,
				StrokeColor: strokeRGBA,
				LineWidth:   max(t.Stroke.Width, 1e-4) * strokeScale,
				LineCap:     t.Stroke.Cap,
				LineJoin:    t.Stroke.Join,
				MiterLimit:  max(t.Stroke.MiterLimit, 4.0),
			}
			outlineStrokePaint = gfxgo.Solid(sc)
			hasOutlineStroke = true
		}
	}
	if !hasFill && strokeStyle == nil {
		return nil
	}
	uStyle := strings.ToLower(strings.TrimSpace(t.UnderlineStyle))
	hasUnderline := t.Underline || (uStyle != "" && uStyle != "none")
	em := strings.ToLower(strings.TrimSpace(t.EmphasisMark))
	hasEmphasis := em != "" && em != "none"
	type directGlyphLayout struct {
		baseXPt float64
		gxPt    float64
		gyPt    float64
		advPt   float64
		isMark  bool
		fontSrc *codecpdf.FontSource
		gid     uint16
	}
	glyphs := t.Glyphs
	layouts := make([]directGlyphLayout, len(glyphs))
	spacingAcc := 0.0
	seenBase := false
	measuredEnd := 0.0
	for i := range glyphs {
		g := &glyphs[i]
		fam := t.FontFamily
		var fontData []byte
		var fontIndex int
		if g.Font != nil {
			if g.Font.Family != "" {
				fam = g.Font.Family
			}
			fontData = g.Font.Data
			fontIndex = g.Font.Index
		}
		fontSrc := b.resolveLocalFontSource(fontData, fontIndex, fam)
		gid := g.GID
		if gid == 0 && g.Rune != 0 && fontSrc != nil && fontSrc.SFNT != nil {
			gid = fontSrc.SFNT.GlyphIndex(g.Rune)
		}
		isMark := ooxFontIsMarkGlyph(b.resolveLocalFontOTMeta(fontSrc), gid, g.Rune)
		if !isMark {
			if seenBase {
				spacingAcc += charSpacing
			}
			seenBase = true
		}
		gxRel := g.X*scaleX + spacingAcc
		effXOff := g.XOffset * scaleX
		advPt := g.Advance * scaleX
		if !isMark {
			if endX := gxRel + advPt; endX > measuredEnd {
				measuredEnd = endX
			}
		}
		layouts[i] = directGlyphLayout{
			baseXPt: t.X + gxRel,
			gxPt:    t.X + gxRel + effXOff,
			gyPt:    baseY - g.YOffset,
			advPt:   advPt,
			isMark:  isMark,
			fontSrc: fontSrc,
			gid:     gid,
		}
	}
	lineW := t.Width
	if measuredEnd > 0 && (lineW <= 0 || math.Abs(scaleX-1.0) > 1e-4 || charSpacing != 0) {
		lineW = measuredEnd
	}
	noGlyphVisibleText := len(glyphs) == 0 && strings.TrimSpace(t.Text) != ""
	if len(glyphs) == 0 && lineW <= 0 && t.Text != "" {
		rc := utf8.RuneCountInString(t.Text)
		lineW = float64(rc)*sizePt*0.55*scaleX + max(float64(rc-1), 0)*charSpacing
	}
	hasDecor := (lineW > 0 && (hasUnderline || t.Strikeout || t.DoubleStrike)) || (hasEmphasis && (len(glyphs) > 0 || noGlyphVisibleText))
	if len(glyphs) == 0 && !noGlyphVisibleText && !hasDecor {
		return nil
	}
	if noGlyphVisibleText {
		plain := *t
		plain.Matrix = matPt
		plain.Effects = nil
		plain.Background = nil
		plain.Underline = false
		plain.UnderlineStyle = ""
		plain.Strikeout = false
		plain.DoubleStrike = false
		plain.EmphasisMark = ""
		tb := ooxDirectTextBoundsPt(&plain, matPt)
		if err := b.renderOffscreenAndDraw(tb, effOp, clips, []ooxgo.SceneElement{{Kind: ooxgo.SceneElementText, Text: &plain}}); err != nil {
			return err
		}
	}
	clipMarks := b.pushClips(clips)
	defer b.popClips(clipMarks)
	if noGlyphVisibleText {
		b.cb.WriteInvisibleActualText(buildTextMatrix(t.X, baseY), sizeMM, t.Text, gfxgo.Path{})
	}
	var textMark codecpdf.TextScopeMark
	textScopeOpen := false
	textScopeEmitted := false
	closeNativeScope := func() {
		if !textScopeOpen {
			return
		}
		b.cb.EndText()
		b.cb.EndNativeTextScope(textMark, textScopeEmitted)
		textScopeOpen = false
		textScopeEmitted = false
	}
	openNativeScope := func() {
		if textScopeOpen {
			return
		}
		textMark = b.cb.BeginNativeTextScope(gfxgo.Path{}, "", strokeStyle)
		textScopeOpen = true
		textScopeEmitted = false
	}
	glyphActualText := func(g ooxgo.SceneGlyph) string {
		if g.Extra != nil && g.Extra.Cluster != "" {
			return g.Extra.Cluster
		}
		if g.Rune != 0 {
			return string(g.Rune)
		}
		return ""
	}
	glyphSkew := func(g ooxgo.SceneGlyph, fontSrc *codecpdf.FontSource) float64 {
		wantItalic := t.Italic || g.Italic
		fontIsItalic := (g.Font != nil && g.Font.Italic) || (fontSrc != nil && fontSrc.Italic)
		if wantItalic && !fontIsItalic {
			return 0.22 * sizePt
		}
		return 0
	}
	for i := 0; i < len(glyphs); {
		g := glyphs[i]
		gl := layouts[i]
		gxPt := gl.gxPt
		gyPt := gl.gyPt
		if g.Extra != nil && len(g.Extra.ColorLayers) > 0 {
			closeNativeScope()
			gm := gfxgo.Affine(sizePt*scaleX, 0, glyphSkew(g, gl.fontSrc), -sizePt, gxPt, gyPt)
			for _, cl := range g.Extra.ColorLayers {
				if cl.Outline.Empty() {
					continue
				}
				lp := cl.Outline.Transform(gm)
				layerAlpha := ooxClampOpacity(cl.Alpha)
				var lPaint gfxgo.Paint
				var okP bool
				if cl.Paint != nil && cl.Paint.Kind != ooxgo.ScenePaintNone {
					tp := ooxTransformGlyphPaint(cl.Paint, cl.StopUseForeground, t.Color, gm)
					var vis, native bool
					lPaint, vis, native = ooxNativePDFScenePaint(tp, effOp*layerAlpha)
					okP = vis && native
				} else if cl.UseForeground {
					c := fillPaint.Color
					c.A *= float32(layerAlpha)
					lPaint, okP = gfxgo.Solid(c), hasFill && c.A > 1e-6
				} else {
					c := cl.Color
					c.A *= float32(effOp * layerAlpha)
					lPaint, okP = gfxgo.Solid(c), c.A > 1e-6
				}
				if okP {
					b.cb.RenderPath(lp, codecpdf.PathStyle{Fill: lPaint, HasFill: true, FillRule: gfxgo.FillNonZero}, mMM)
				}
			}
			if txtStr := glyphActualText(g); txtStr != "" {
				b.cb.WriteInvisibleActualText(buildTextMatrix(gxPt, gyPt), sizeMM, txtStr, gfxgo.Path{})
			}
			i++
			continue
		}
		if g.Extra != nil && len(g.Extra.BitmapData) > 0 {
			closeNativeScope()
			dec, _, dErr := baseimage.DecodePixelsContext(b.ctx, g.Extra.BitmapData)
			if dErr != nil {
				if b.ctx.Err() != nil {
					return b.ctx.Err()
				}
				if errors.Is(dErr, context.Canceled) || errors.Is(dErr, context.DeadlineExceeded) {
					return dErr
				}
				if b.session != nil && b.session.warnings != nil {
					b.session.warnings.add(ooxgo.Diagnostic{
						Stage:   "render",
						Code:    "glyph_bitmap_decode_failed",
						Message: dErr.Error(),
					})
				}
			} else if dec != nil {
				bmRect := gfxgo.RectXYWH(gxPt, gyPt-ascPt, max(gl.advPt, sizePt*scaleX), sizePt)
				bm := g.Extra.BitmapMetrics
				if bm.HasMetrics && bm.PPEM > 0 {
					pxScale := sizePt / float64(bm.PPEM)
					bw := bm.Width * pxScale * scaleX
					bh := bm.Height * pxScale
					if bm.IsOriginOnly {
						bmRect = gfxgo.RectXYWH(gxPt+bm.OriginX*pxScale*scaleX, gyPt-bm.OriginY*pxScale-bh, bw, bh)
					} else {
						bmRect = gfxgo.RectXYWH(gxPt+bm.BearingX*pxScale*scaleX, gyPt-bm.BearingY*pxScale, bw, bh)
					}
				}
				if err := b.drawDecodedImage(dec, nil, bmRect, matPt, effOp, nil); err != nil {
					return err
				}
			}
			emittedNativeText := false
			if g.Extra.BitmapMetrics.DrawOutlines {
				if gl.fontSrc != nil && gl.fontSrc.SFNT != nil {
					upem := float64(gl.fontSrc.SFNT.UnitsPerEm())
					advDesign := int32(math.Round(gl.advPt / (sizePt * scaleX) * upem))
					openNativeScope()
					fauxBold := 0.0
					if (t.Bold || g.Bold) && !gl.fontSrc.Bold {
						fauxBold = 0.025
					}
					fauxItalic := 0.0
					if (t.Italic || g.Italic) && !gl.fontSrc.Italic {
						fauxItalic = 0.22
					}
					b.cb.RenderGlyphs(gl.fontSrc, sizeMM, false, fillPaint, buildTextMatrix(gxPt, gyPt), fauxBold, fauxItalic, []codecpdf.TextGlyph{{
						ID:       gl.gid,
						Text:     glyphActualText(g),
						XAdvance: advDesign,
					}})
					textScopeEmitted = true
					closeNativeScope()
					emittedNativeText = true
				} else if outline, ok := g.GlyphOutline(); ok && !outline.Empty() {
					gm := gfxgo.Affine(sizePt*scaleX, 0, glyphSkew(g, gl.fontSrc), -sizePt, gxPt, gyPt)
					st := codecpdf.PathStyle{Fill: fillPaint, HasFill: hasFill, FillRule: gfxgo.FillNonZero}
					if hasOutlineStroke {
						miter := max(t.Stroke.MiterLimit, 4.0)
						st.Stroke = outlineStrokePaint
						st.HasStroke = true
						st.Style = gfxgo.StrokeStyle{
							Width:      max(t.Stroke.Width, 1e-4),
							Cap:        t.Stroke.Cap,
							Join:       t.Stroke.Join,
							MiterLimit: &miter,
						}
					}
					b.cb.RenderPath(outline.Transform(gm), st, mMM)
				}
			}
			if !emittedNativeText {
				if txtStr := glyphActualText(g); txtStr != "" {
					b.cb.WriteInvisibleActualText(buildTextMatrix(gxPt, gyPt), sizeMM, txtStr, gfxgo.Path{})
				}
			}
			i++
			continue
		}
		isBold := t.Bold || g.Bold
		isItalic := t.Italic || g.Italic
		fontSrc := gl.fontSrc
		if fontSrc == nil || fontSrc.SFNT == nil {
			closeNativeScope()
			if outline, ok := g.GlyphOutline(); ok && !outline.Empty() {
				gm := gfxgo.Affine(sizePt*scaleX, 0, glyphSkew(g, fontSrc), -sizePt, gxPt, gyPt)
				st := codecpdf.PathStyle{Fill: fillPaint, HasFill: hasFill, FillRule: gfxgo.FillNonZero}
				if hasOutlineStroke {
					miter := max(t.Stroke.MiterLimit, 4.0)
					st.Stroke = outlineStrokePaint
					st.HasStroke = true
					st.Style = gfxgo.StrokeStyle{
						Width:      max(t.Stroke.Width, 1e-4),
						Cap:        t.Stroke.Cap,
						Join:       t.Stroke.Join,
						MiterLimit: &miter,
					}
				}
				b.cb.RenderPath(outline.Transform(gm), st, mMM)
			}
			if txtStr := glyphActualText(g); txtStr != "" {
				b.cb.WriteInvisibleActualText(buildTextMatrix(gxPt, gyPt), sizeMM, txtStr, gfxgo.Path{})
			}
			i++
			continue
		}
		upem := float64(fontSrc.SFNT.UnitsPerEm())
		runStartX := gxPt
		runBaseY := gyPt
		pdfGlyphs := b.glyphBuf[:0]
		for i < len(glyphs) {
			cur := glyphs[i]
			curL := layouts[i]
			if cur.Extra != nil && (len(cur.Extra.ColorLayers) > 0 || len(cur.Extra.BitmapData) > 0) {
				break
			}
			if math.Abs(curL.gyPt-runBaseY) > 1e-3 {
				break
			}
			cBold := t.Bold || cur.Bold
			cItalic := t.Italic || cur.Italic
			if curL.fontSrc != fontSrc || cBold != isBold || cItalic != isItalic {
				break
			}
			txtStr := glyphActualText(cur)
			advPt := curL.advPt
			if i+1 < len(glyphs) {
				nextG := glyphs[i+1]
				nextL := layouts[i+1]
				if (nextG.Extra == nil || (len(nextG.Extra.ColorLayers) == 0 && len(nextG.Extra.BitmapData) == 0)) && math.Abs(nextL.gyPt-runBaseY) <= 1e-3 {
					advPt = nextL.gxPt - curL.gxPt
				}
			}
			advDesign := int32(math.Round(advPt / (sizePt * scaleX) * upem))
			pdfGlyphs = append(pdfGlyphs, codecpdf.TextGlyph{
				ID:       curL.gid,
				Text:     txtStr,
				XAdvance: advDesign,
			})
			i++
		}
		if len(pdfGlyphs) > 0 {
			openNativeScope()
			fauxBold := 0.0
			if isBold && !fontSrc.Bold {
				fauxBold = 0.025
			}
			fauxItalic := 0.0
			if isItalic && !fontSrc.Italic {
				fauxItalic = 0.22
			}
			b.cb.RenderGlyphs(fontSrc, sizeMM, false, fillPaint, buildTextMatrix(runStartX, runBaseY), fauxBold, fauxItalic, pdfGlyphs)
			textScopeEmitted = true
		}
		b.glyphBuf = pdfGlyphs[:0]
	}
	closeNativeScope()
	if hasDecor {
		thick := max(sizePt*0.065, 0.45)
		baseDecorColor := t.Color
		if t.Fill != nil && t.Fill.Kind == ooxgo.ScenePaintSolid && t.Fill.Color.A > 1e-6 {
			baseDecorColor = t.Fill.Color
		}
		if hasUnderline && lineW > 0 {
			uClr := baseDecorColor
			if t.UnderlineColor != nil && t.UnderlineColor.A > 0 {
				uClr = *t.UnderlineColor
			}
			uClr.A *= float32(effOp)
			uy := baseY + max(sizePt*0.12, 0.8)
			var wordSegs [][2]float64
			if uStyle == "words" {
				inWord := false
				wStart, wEnd := 0.0, 0.0
				if len(glyphs) > 0 {
					for i := range glyphs {
						if layouts[i].isMark {
							continue
						}
						if glyphs[i].Rune == ' ' || glyphs[i].Rune == '\t' {
							if inWord && wEnd > wStart {
								wordSegs = append(wordSegs, [2]float64{wStart, wEnd})
							}
							inWord = false
						} else {
							if !inWord {
								wStart = layouts[i].baseXPt
								inWord = true
							}
							wEnd = layouts[i].baseXPt + layouts[i].advPt
						}
					}
				} else if rc := utf8.RuneCountInString(t.Text); rc > 0 {
					step := lineW / float64(rc)
					idx := 0
					for _, r := range t.Text {
						x0 := t.X + float64(idx)*step
						x1 := x0 + step
						if r == ' ' || r == '\t' {
							if inWord && wEnd > wStart {
								wordSegs = append(wordSegs, [2]float64{wStart, wEnd})
							}
							inWord = false
						} else {
							if !inWord {
								wStart = x0
								inWord = true
							}
							wEnd = x1
						}
						idx++
					}
				}
				if inWord && wEnd > wStart {
					wordSegs = append(wordSegs, [2]float64{wStart, wEnd})
				}
			}
			b.emitDirectTextUnderline(uStyle, uy, t.X, t.X+lineW, sizePt, thick, uClr, wordSegs, mMM)
		}
		if lineW > 0 && (t.DoubleStrike || t.Strikeout) {
			sClr := baseDecorColor
			sClr.A *= float32(effOp)
			if sClr.A > 1e-6 {
				drawStrike := func(yPt, wPt float64) {
					var pb gfxgo.PathBuilder
					pb.MoveTo(gfxgo.Pt(t.X, yPt))
					pb.LineTo(gfxgo.Pt(t.X+lineW, yPt))
					b.cb.RenderPath(pb.Build(), codecpdf.PathStyle{
						Stroke:    gfxgo.Solid(sClr),
						HasStroke: true,
						Style:     gfxgo.StrokeStyle{Width: wPt, Cap: gfxgo.CapButt, Join: gfxgo.JoinMiter},
					}, mMM)
				}
				if t.DoubleStrike {
					drawStrike(baseY-sizePt*0.36+thick*0.425, thick*0.85)
					drawStrike(baseY-sizePt*0.21+thick*0.425, thick*0.85)
				} else {
					drawStrike(baseY-sizePt*0.30+thick*0.5, thick)
				}
			}
		}
		if hasEmphasis && (len(glyphs) > 0 || noGlyphVisibleText) {
			emClr := baseDecorColor
			emClr.A *= float32(effOp)
			ey := baseY - ascPt - max(sizePt*0.14, 1.2)
			if em == "underdot" {
				ey = baseY + max(sizePt*0.24, 1.8)
			}
			var centers []gfxgo.Point
			if len(glyphs) > 0 {
				centers = make([]gfxgo.Point, 0, len(glyphs))
				for i := range glyphs {
					g := glyphs[i]
					if !unicode.IsSpace(g.Rune) && g.Rune != 0 && !layouts[i].isMark {
						cx := layouts[i].baseXPt + max(layouts[i].advPt, sizePt*scaleX*0.5)*0.5
						centers = append(centers, gfxgo.Pt(cx, ey))
					}
				}
			} else if rc := utf8.RuneCountInString(t.Text); rc > 0 {
				step := lineW / float64(rc)
				centers = make([]gfxgo.Point, 0, rc)
				idx := 0
				for _, r := range t.Text {
					if !unicode.IsSpace(r) && !unicode.Is(unicode.Mn, r) && !unicode.Is(unicode.Me, r) {
						centers = append(centers, gfxgo.Pt(t.X+(float64(idx)+0.5)*step, ey))
					}
					idx++
				}
			}
			b.emitDirectTextEmphasisMarks(em, centers, sizePt, emClr, mMM)
		}
	}
	return nil
}

// emitImage 将SceneImage（支持原图直通、裁剪、特效、3D、EMF/WMF与矢量SVG）写出为PDF Image XObject
// 入参: img 场景图像, state 累计状态, clips 当前裁剪栈
// 返回: error 解码、编码或写入错误
func (b *ooxDirectPDFPageBuilder) emitImage(img *ooxgo.SceneImage, state ooxGroupFrame, clips []ooxDirectPDFClip) error {
	if img == nil || img.Bounds.Empty() {
		return nil
	}
	effOp := state.opacity * ooxClampOpacity(img.Opacity)
	if effOp <= 1e-6 {
		return nil
	}
	matPt := ooxCombineMatrix(state.matrix, img.Matrix)
	eff := img.Effects
	if eff == nil {
		eff = state.effects
	}
	lowFmt := strings.ToLower(strings.TrimSpace(img.Format))
	isSVG := lowFmt == "svg" || (lowFmt == "" && ooxIsSVGData(img.Data))
	isMetafile := lowFmt == "emf" || lowFmt == "wmf" || ooxIsMetafileData(img.Data)
	isTile := img.ImageEffects != nil && img.ImageEffects.Tile
	has3D := ooxDirectImageHas3D(img)
	if ooxHasActiveEffects(eff) || isSVG || isMetafile || isTile || has3D || len(img.Data) == 0 {
		wb := img.Bounds.Transform(matPt)
		rb := ooxEstimateEffectBoundsPt(wb, eff, matPt)
		if has3D {
			pad := 0.0
			if img.Shape3D != nil {
				pad += max(img.Shape3D.ExtrusionHeight, 0) + max(img.Shape3D.ContourWidth, 0) + max(img.Shape3D.BevelTopWidth, 0) + max(img.Shape3D.BevelBottomWidth, 0)
			}
			if img.Scene3D != nil {
				pad = max(pad, max(wb.Width(), wb.Height())*0.15)
			}
			if pad > 0 {
				rb = gfxgo.Rect{
					Min: gfxgo.Pt(rb.Min.X-pad, rb.Min.Y-pad),
					Max: gfxgo.Pt(rb.Max.X+pad, rb.Max.Y+pad),
				}
			}
		}
		icopy := *img
		icopy.Matrix = matPt
		icopy.Effects = eff
		icopy.Opacity = effOp
		return b.renderOffscreenAndDraw(rb, 1.0, clips, []ooxgo.SceneElement{{Kind: ooxgo.SceneElementImage, Image: &icopy}})
	}
	visRect := img.Bounds
	fullRect, hasCrop := ooxCropFullRect(visRect, img.Crop)
	effClips := clips
	if hasCrop {
		var cp gfxgo.PathBuilder
		cp.AddRect(visRect)
		cropMM := cp.Build().Transform(b.ptToPDFMM.Mul(matPt))
		effClips = append(slices.Clone(clips), ooxDirectPDFClip{
			path: cropMM,
			rule: gfxgo.FillNonZero,
		})
	}
	hasColorEff := ooxHasImageColorEffects(img.ImageEffects)
	if !hasColorEff {
		worldRect := fullRect.Transform(matPt)
		var target image.Point
		if b.session.compression.Mode == CompressionLossy {
			target = codecpdf.TargetImageSize(worldRect.Width()*ooxMMPerPt, worldRect.Height()*ooxMMPerPt, b.session.compression.ImageDPI())
		}
		rawSum := sha256.Sum256(img.Data)
		rawKey := ooxDirectPDFRawImageKey{sum: rawSum, length: len(img.Data), targetW: target.X, targetH: target.Y}
		ref, rErr := b.session.getOrBuildRawImage(b.ctx, rawKey, func() (ooxDirectPDFImageRef, error) {
			raw := ooxDirectTryRawJPEGImage(b.ctx, img.Data)
			if raw == nil && baseimage.IsPNG(img.Data) {
				raw = probePDFRawPNG(b.ctx, img.Data, true)
				if raw == nil {
					raw = probePDFRawRGBAPNG(b.ctx, img.Data, true)
				}
			}
			if raw != nil {
				imgKey := ooxDirectPDFImageKey{sum: sha256.Sum256(raw.Data), targetW: target.X, targetH: target.Y, alpha: false}
				return b.session.writeImageStream(b.ctx, raw, nil, imgKey, target)
			}
			dec, _, dErr := baseimage.DecodePixelsContext(b.ctx, img.Data)
			if dErr != nil || dec == nil {
				if dErr == nil {
					dErr = fmt.Errorf("empty decoded image")
				}
				return ooxDirectPDFImageRef{}, dErr
			}
			if baseimage.IsJPEG(img.Data) {
				if orientation, _, _ := ooxDirectInspectJPEG(img.Data); orientation >= 2 && orientation <= 8 {
					dec = ooxApplyExifOrientation(dec, orientation)
				}
			}
			imgKey := ooxDirectPDFImageKey{sum: ooxDirectHashImage(dec), targetW: target.X, targetH: target.Y, alpha: true}
			return b.session.writeImageStream(b.ctx, nil, dec, imgKey, target)
		})
		if rErr == nil {
			return b.drawImageRef(ref, fullRect, matPt, effOp, effClips)
		}
		if b.ctx.Err() != nil {
			return b.ctx.Err()
		}
		if errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded) {
			return rErr
		}
		wb := img.Bounds.Transform(matPt)
		rb := ooxEstimateEffectBoundsPt(wb, eff, matPt)
		icopy := *img
		icopy.Matrix = matPt
		icopy.Effects = eff
		icopy.Opacity = effOp
		if fbErr := b.renderOffscreenAndDraw(rb, 1.0, clips, []ooxgo.SceneElement{{Kind: ooxgo.SceneElementImage, Image: &icopy}}); fbErr != nil {
			if b.ctx.Err() != nil {
				return b.ctx.Err()
			}
			if errors.Is(fbErr, context.Canceled) || errors.Is(fbErr, context.DeadlineExceeded) {
				return fbErr
			}
			if b.session != nil && b.session.warnings != nil {
				b.session.warnings.add(ooxgo.Diagnostic{
					Stage:   "render",
					Code:    "image_decode_failed",
					Message: fbErr.Error(),
				})
			}
			return nil
		}
		if b.session != nil && b.session.warnings != nil {
			b.session.warnings.add(ooxgo.Diagnostic{
				Stage:   "render",
				Code:    "image_decode_fallback",
				Message: rErr.Error(),
			})
		}
		return nil
	}
	dec, _, err := baseimage.DecodePixelsContext(b.ctx, img.Data)
	if err != nil || dec == nil {
		if b.ctx.Err() != nil {
			return b.ctx.Err()
		}
		if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return err
		}
		wb := img.Bounds.Transform(matPt)
		rb := ooxEstimateEffectBoundsPt(wb, eff, matPt)
		icopy := *img
		icopy.Matrix = matPt
		icopy.Effects = eff
		icopy.Opacity = effOp
		if fbErr := b.renderOffscreenAndDraw(rb, 1.0, clips, []ooxgo.SceneElement{{Kind: ooxgo.SceneElementImage, Image: &icopy}}); fbErr != nil {
			if b.ctx.Err() != nil {
				return b.ctx.Err()
			}
			if errors.Is(fbErr, context.Canceled) || errors.Is(fbErr, context.DeadlineExceeded) {
				return fbErr
			}
			if b.session != nil && b.session.warnings != nil {
				b.session.warnings.add(ooxgo.Diagnostic{
					Stage:   "render",
					Code:    "image_decode_failed",
					Message: fbErr.Error(),
				})
			}
			return nil
		}
		if err != nil && b.session != nil && b.session.warnings != nil {
			b.session.warnings.add(ooxgo.Diagnostic{
				Stage:   "render",
				Code:    "image_decode_fallback",
				Message: err.Error(),
			})
		}
		return nil
	}
	if baseimage.IsJPEG(img.Data) {
		if orientation, _, _ := ooxDirectInspectJPEG(img.Data); orientation >= 2 && orientation <= 8 {
			dec = ooxApplyExifOrientation(dec, orientation)
		}
	}
	applied, aErr := ooxApplyImageColorEffectsContext(b.ctx, dec, img.ImageEffects)
	if aErr != nil {
		return aErr
	}
	if applied != nil {
		dec = applied
	}
	return b.drawDecodedImage(dec, nil, fullRect, matPt, effOp, effClips)
}
