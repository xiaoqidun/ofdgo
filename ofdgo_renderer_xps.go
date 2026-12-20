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
	pageWorkers int
	pageAnchors map[int][]xpsPageAnchor
	anchorSeen  map[string]bool
	errVal      atomic.Pointer[error]
}

// xpsCompiledPage 保存单页XPS页面预备结果与错误
type xpsCompiledPage struct {
	prepared *xpsgo.PreparedPage
	err      error
}

// xpsGlyphBoundsKey 按字体与字形缓存归一化EM空间XPS字形包围盒
type xpsGlyphBoundsKey struct {
	digest [32]byte
	font   *PreparedFont
	gid    uint16
}

// xpsPageScratch 保存单个XPS页面编译工作线程跨页复用的几何构建器与临时切片缓冲
type xpsPageScratch struct {
	pathGB           *xpsgo.GeometryBuilder
	clipGB           *xpsgo.GeometryBuilder
	glyphBounds      map[xpsGlyphBoundsKey]Box
	pendingBuf       xpsPendingGlyphRun
	scratchTexts     []string
	scratchLocalXs   []float64
	scratchClusters  []xpsgo.GlyphBuildCluster
	scratchItems     []xpsgo.GlyphBuildItem
	scratchStops     []xpsgo.GradientStop
	scratchStopComps []float64
	scratchDashes    []float64
	scratchAllGlyphs []xpsPositionedGlyph
	scratchRun       []xpsPositionedCluster
	scratchRunSpans  [][2]int
	scratchOutlines  []GeometryPath
	trEntryBuf       []textGlyphTransformEntry
	trGlyphBuf       []textGlyph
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

// xpsPreloadedPage 保存在链接预扫阶段已读取的页面原始XML、释放回调、批注、只读解析内容与延迟链接标记，供渲染阶段复用以消除重复解压
type xpsPreloadedPage struct {
	raw              []byte
	rawRelease       func()
	content          *PageContent
	annots           []Annotation
	annotsLoaded     bool
	needCompileLinks bool
}

// newXPSPageScratch 创建单个XPS工作线程跨页复用的临时缓冲集合
// 返回: *xpsPageScratch 初始化后的复用缓冲
func newXPSPageScratch() *xpsPageScratch {
	return &xpsPageScratch{
		pathGB:      xpsgo.NewGeometryBuilder(xpsgo.GeometryNonZero),
		clipGB:      xpsgo.NewGeometryBuilder(xpsgo.GeometryNonZero),
		glyphBounds: make(map[xpsGlyphBoundsKey]Box, 128),
	}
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

// xpsDecodePageFromRawPooled 使用池化页内存竞技场将已读取页面XML解码为只读PageContent并返回释放回调
// 入参: ctx 取消Context, r 阅读器, page 页面索引描述, raw 已解压页面XML字节
// 返回: *PageContent 只读页面内容, func() 归还池回调, error 解析或资源加载错误
func xpsDecodePageFromRawPooled(ctx context.Context, r *Reader, page Page, raw []byte) (*PageContent, func(), error) {
	if r.pageReady != nil && !r.pageReady[page.ID] {
		return nil, nil, ErrIncompleteDocument
	}
	if r.doc == nil && r.ofd != nil {
		if _, err := r.docStructureContext(ctx); err != nil {
			return nil, nil, err
		}
	}
	content, release, err := decodePageContentPooled(ctx, raw, false)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to unmarshal page content: %w", err)
	}
	cleanup := func() {
		if release != nil {
			release()
		}
	}
	content.ID = page.ID
	fullPath := r.ResPath(page.BaseLoc)
	content.pageResources, err = r.collectPageResourcesContext(ctx, fullPath, &content)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	content.Area, err = r.resolvePageAreaContext(ctx, content.Area, content.Template)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	if _, err := r.pageAnnotationsContext(ctx, page.ID); err != nil {
		cleanup()
		return nil, nil, err
	}
	if err := r.ensurePageStampsContext(ctx, page.ID); err != nil {
		cleanup()
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return nil, nil, err
	}
	return &content, release, nil
}

// xpsAnnotationsGotoDests 轻量扫描页面批注外观图元中的CLICK事件Goto跳转目标，不含复合图元时避免整页反序列化
// 入参: annots 页面批注切片, bookmarks 文档命名书签映射
// 返回: []Dest 批注内Goto跳转目标, bool 批注是否含动作, bool 批注是否含复合图元需要完整回退
func xpsAnnotationsGotoDests(annots []Annotation, bookmarks map[string]Dest) ([]Dest, bool, bool) {
	var dests []Dest
	hasActions := false
	collectActs := func(acts []Action) {
		if len(acts) == 0 {
			return
		}
		hasActions = true
		for _, act := range acts {
			if act.Event == "CLICK" && act.Goto != nil {
				if dest := gotoDest(act.Goto, bookmarks); dest != nil && dest.PageID != "" {
					dests = append(dests, *dest)
				}
			}
		}
	}
	for i := range annots {
		a := &annots[i]
		if a.Visible != nil && !*a.Visible || a.Appearance == nil {
			continue
		}
		for obj := range a.Appearance.objects() {
			switch obj.Type {
			case "TextObject":
				if obj.TextObject != nil {
					collectActs(obj.TextObject.Actions)
				}
			case "PathObject":
				if obj.PathObject != nil {
					collectActs(obj.PathObject.Actions)
				}
			case "ImageObject":
				if obj.ImageObject != nil {
					collectActs(obj.ImageObject.Actions)
				}
			case "CompositeObject":
				return nil, true, true
			}
		}
	}
	return dests, hasActions, false
}

// xpsProbePageLinks 判定未预加载页面是否含动作或页内Goto跳转，同时返回池化读取的原始XML字节、释放回调、批注及内存源标记
// 入参: ctx 取消Context, r 渲染器, source 页面描述, checkTplAct 模板是否含动作, checkTplGoto 模板是否含Goto, checkCompAct 复合图元是否含动作, checkCompGoto 复合图元是否含Goto
// 返回: bool 是否可能含动作, bool 是否可能含Goto跳转, []byte 已解压原始XML字节, func() 字节缓冲释放回调, bool 原始字节是否已在内存映射中, []Annotation 已加载批注, bool 是否已加载批注, error 注释读取或取消错误
func xpsProbePageLinks(ctx context.Context, r *Renderer, source Page, checkTplAct, checkTplGoto, checkCompAct, checkCompGoto bool) (bool, bool, []byte, func(), bool, []Annotation, bool, error) {
	if r.reader == nil || source.BaseLoc == "" || source.ID == "" {
		return true, true, nil, nil, false, nil, false, nil
	}
	if r.reader.pageReady != nil && !r.reader.pageReady[source.ID] {
		return true, true, nil, nil, false, nil, false, nil
	}
	fullPath := r.reader.ResPath(source.BaseLoc)
	cleanPath := r.reader.resolvePackagePath(fullPath)
	_, inMem := r.reader.files[cleanPath]
	if r.reader.memPages != nil && !inMem && r.reader.memPages[cleanPath] != nil {
		return true, true, nil, nil, false, nil, false, nil
	}
	var loadedAnnots []Annotation
	annotsLoaded := false
	if r.renderAnnotations && readerMayHavePageAnnotations(r.reader, source.ID) {
		annots, err := r.reader.pageAnnotationsContext(ctx, source.ID)
		if err != nil {
			return false, false, nil, nil, false, nil, false, err
		}
		loadedAnnots = annots
		annotsLoaded = true
	}
	raw, release, err := r.reader.readFileViewPooledContext(ctx, fullPath)
	if err != nil {
		if ctx.Err() != nil {
			return false, false, nil, nil, false, nil, false, ctx.Err()
		}
		return true, true, nil, nil, false, loadedAnnots, annotsLoaded, nil
	}
	hasActions, hasGoto := xpsRawXMLActionFlags(raw, checkTplAct, checkTplGoto, checkCompAct, checkCompGoto)
	return hasActions, hasGoto, raw, release, inMem, loadedAnnots, annotsLoaded, nil
}

// xpsScanRawGotoDests 轻量扫描原始页面XML中的Actions块并提取可见图元的CLICK事件Goto目标，支持Template与Visible免整页反序列化
// 入参: raw 页面原始XML字节, bookmarks 文档命名书签映射
// 返回: []Dest 页面内Goto跳转目标列表, bool 是否安全命中轻量扫描路径
func xpsScanRawGotoDests(raw []byte, bookmarks map[string]Dest) ([]Dest, bool) {
	if len(raw) < 7 || bytes.IndexByte(raw, 0) >= 0 {
		return nil, false
	}
	pos := 0
	if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
		pos = 3
	} else if raw[0] == 0xFE && raw[1] == 0xFF || raw[0] == 0xFF && raw[1] == 0xFE {
		return nil, false
	}
	if bytes.Contains(raw, []byte("<!--")) || bytes.Contains(raw, []byte("<![CDATA[")) || bytes.Contains(raw, []byte("<!ENTITY")) {
		return nil, false
	}
	if bytes.Contains(raw, []byte("CompositeObject")) && bytes.Contains(raw, []byte("PageRes")) {
		return nil, false
	}
	s := fastXMLScannerPool.Get().(*fastXMLScanner)
	s.ctx = context.Background()
	s.data = raw
	s.pos = pos
	s.ns = s.ns[:0]
	s.attrPool = s.attrPool[:0]
	s.localArena = graphicObjectArena{}
	s.arena = &s.localArena
	s.internLen = 0
	s.steps = 0
	s.clipDepth = 0
	s.failed = false
	s.err = nil
	defer func() {
		s.ctx = nil
		s.data = nil
		s.arena = nil
		s.localArena = graphicObjectArena{}
		clear(s.ns[:cap(s.ns)])
		s.ns = s.ns[:0]
		clear(s.attrPool[:cap(s.attrPool)])
		s.attrPool = s.attrPool[:0]
		clear(s.intern[:s.internLen])
		s.internLen = 0
		s.err = nil
		fastXMLScannerPool.Put(s)
	}()
	root, ok := s.nextStartTag()
	if !ok || s.failed || string(root.local) != "Page" {
		return nil, false
	}
	if root.selfEnd {
		return nil, true
	}
	if bytes.Contains(raw[s.pos:], []byte("xmlns")) {
		return nil, false
	}
	if bytes.Contains(raw[s.pos:], []byte("Visible")) {
		return xpsScanRawGotoDestsVisible(s, raw, bookmarks)
	}
	var dests []Dest
	var actions []Action
	needle := []byte("Actions")
	for cur := s.pos; cur < len(raw); {
		rel := bytes.Index(raw[cur:], needle)
		if rel < 0 {
			break
		}
		idx := cur + rel
		after := idx + len(needle)
		if idx == 0 || (raw[idx-1] != '<' && raw[idx-1] != ':') {
			cur = after
			continue
		}
		if after >= len(raw) {
			return nil, false
		}
		c := raw[after]
		if c != '>' && c != '/' && c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			cur = after
			continue
		}
		lt := idx - 1
		for lt >= cur && raw[lt] != '<' {
			if raw[lt] == '>' || raw[lt] == '/' || raw[lt] == ' ' || raw[lt] == '\t' || raw[lt] == '\r' || raw[lt] == '\n' {
				lt = -1
				break
			}
			lt--
		}
		if lt < cur || lt+1 >= len(raw) || raw[lt+1] == '/' {
			cur = after
			continue
		}
		s.pos = lt + 1
		tag, tagOK := s.parseStartTag(lt)
		if !tagOK || s.failed {
			return nil, false
		}
		if string(tag.local) != "Actions" {
			cur = s.pos
			continue
		}
		actions = actions[:0]
		if !s.decodeActions(tag, &actions) || s.failed {
			return nil, false
		}
		for _, act := range actions {
			if act.Event == "CLICK" && act.Goto != nil {
				if dest := gotoDest(act.Goto, bookmarks); dest != nil && dest.PageID != "" {
					dests = append(dests, *dest)
				}
			}
		}
		cur = s.pos
	}
	return dests, true
}

// xpsScanRawGotoDestsVisible 单趟无反射状态机跟踪祖先Visible状态并提取可见Actions块中的CLICK事件Goto目标
// 入参: s 已定位至Page根元素之后的快速XML扫描器, raw 页面原始XML字节, bookmarks 文档命名书签映射
// 返回: []Dest 可见Goto跳转目标列表, bool 是否安全命中轻量扫描路径
func xpsScanRawGotoDestsVisible(s *fastXMLScanner, raw []byte, bookmarks map[string]Dest) ([]Dest, bool) {
	var dests []Dest
	var actions []Action
	var hiddenStack [64]bool
	depth := 1
	hiddenDepth := 0
	n := len(raw)
	cur := s.pos
	for cur < n {
		rel := bytes.IndexByte(raw[cur:], '<')
		if rel < 0 {
			break
		}
		tagStart := cur + rel
		if tagStart+1 >= n {
			return nil, false
		}
		next := raw[tagStart+1]
		if next == '?' {
			end := bytes.Index(raw[tagStart+2:], []byte("?>"))
			if end < 0 {
				return nil, false
			}
			cur = tagStart + 2 + end + 2
			continue
		}
		if next == '!' {
			return nil, false
		}
		if next == '/' {
			end := bytes.IndexByte(raw[tagStart+2:], '>')
			if end < 0 {
				return nil, false
			}
			depth--
			if depth < 0 {
				return nil, false
			}
			if depth > 0 && hiddenStack[depth] {
				hiddenDepth--
				hiddenStack[depth] = false
			}
			cur = tagStart + 2 + end + 1
			if depth == 0 {
				break
			}
			continue
		}
		pos := tagStart + 1
		nameStart := pos
		colon := -1
		for pos < n && !isXMLByteSpace(raw[pos]) && raw[pos] != '>' && raw[pos] != '/' {
			b := raw[pos]
			if b == '<' || b == '"' || b == '\'' || b == '=' {
				return nil, false
			}
			if b == ':' {
				colon = pos
			}
			pos++
		}
		if pos == nameStart {
			return nil, false
		}
		local := raw[nameStart:pos]
		if colon >= 0 {
			local = raw[colon+1 : pos]
		}
		if len(local) == 7 && string(local) == "Actions" {
			s.pos = tagStart + 1
			tag, tagOK := s.parseStartTag(tagStart)
			if !tagOK || s.failed {
				return nil, false
			}
			actions = actions[:0]
			if !s.decodeActions(tag, &actions) || s.failed {
				return nil, false
			}
			if hiddenDepth == 0 {
				for _, act := range actions {
					if act.Event == "CLICK" && act.Goto != nil {
						if dest := gotoDest(act.Goto, bookmarks); dest != nil && dest.PageID != "" {
							dests = append(dests, *dest)
						}
					}
				}
			}
			cur = s.pos
			continue
		}
		selfClose := false
		isHidden := false
		for {
			for pos < n && isXMLByteSpace(raw[pos]) {
				pos++
			}
			if pos >= n {
				return nil, false
			}
			if raw[pos] == '>' {
				pos++
				break
			}
			if raw[pos] == '/' {
				if pos+1 >= n || raw[pos+1] != '>' {
					return nil, false
				}
				selfClose = true
				pos += 2
				break
			}
			aStart := pos
			aColon := -1
			for pos < n && !isXMLByteSpace(raw[pos]) && raw[pos] != '=' {
				b := raw[pos]
				if b == '<' || b == '>' || b == '/' || b == '"' || b == '\'' {
					return nil, false
				}
				if b == ':' {
					aColon = pos
				}
				pos++
			}
			if pos == aStart {
				return nil, false
			}
			aLocal := raw[aStart:pos]
			if aColon >= 0 {
				aLocal = raw[aColon+1 : pos]
			}
			for pos < n && isXMLByteSpace(raw[pos]) {
				pos++
			}
			if pos >= n || raw[pos] != '=' {
				return nil, false
			}
			pos++
			for pos < n && isXMLByteSpace(raw[pos]) {
				pos++
			}
			if pos >= n || (raw[pos] != '"' && raw[pos] != '\'') {
				return nil, false
			}
			quote := raw[pos]
			pos++
			valStart := pos
			endQ := bytes.IndexByte(raw[pos:], quote)
			if endQ < 0 {
				return nil, false
			}
			aVal := raw[valStart : valStart+endQ]
			pos += endQ + 1
			if len(aLocal) == 7 && string(aLocal) == "Visible" {
				if string(aVal) == "false" {
					isHidden = true
				} else if string(aVal) != "true" {
					return nil, false
				}
			}
		}
		if !selfClose {
			if depth >= len(hiddenStack) {
				return nil, false
			}
			hiddenStack[depth] = isHidden
			if isHidden {
				hiddenDepth++
			}
			depth++
		}
		cur = pos
	}
	if depth != 0 {
		return nil, false
	}
	return dests, true
}

// fillXPSGeometryBuilder 复用GeometryBuilder将OFD页面左上角原点毫米坐标系路径转换为XPS几何视图或独立副本
// 入参: gb 可复用几何构建器, path 源路径, rule 填充规则, filled 子路径是否参与填充, viewOnly 是否返回零拷贝只读视图
// 返回: *xpsgo.Geometry XPS路径几何, error 构建错误
func fillXPSGeometryBuilder(gb *xpsgo.GeometryBuilder, path gfxgo.Path, rule xpsgo.GeometryFillRule, filled, viewOnly bool) (*xpsgo.Geometry, error) {
	if path.Empty() {
		return nil, nil
	}
	curves := path
	for seg := range path.Segments() {
		if seg.Verb == gfxgo.VerbConic {
			curves = path.ToCurves(0.01)
			break
		}
	}
	if gb == nil {
		gb = xpsgo.NewGeometryBuilder(rule)
	} else {
		gb.Reset(rule)
	}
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
			if !filled {
				gb.SetFilled(false)
			}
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
	if viewOnly {
		return gb.View()
	}
	return gb.Build()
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
		if act.Goto == nil {
			continue
		}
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
			workers = min(len(pages), w)
		}
	}
	s.pageWorkers = workers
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
			s.pageWorkers = 1
		}
	}
	s.pageAnchors = make(map[int][]xpsPageAnchor)
	s.anchorSeen = make(map[string]bool)
	var cachedLinks map[int][]PageLink
	var preloaded []xpsPreloadedPage
	defer func() {
		for i := range preloaded {
			if preloaded[i].rawRelease != nil {
				preloaded[i].rawRelease()
				preloaded[i].rawRelease = nil
				preloaded[i].raw = nil
			}
		}
	}()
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
	compilePage := func(pageCtx context.Context, pageRenderer *Renderer, pageGeom GeometryBackend, scratch *xpsPageScratch, idx int) xpsCompiledPage {
		if err := pageCtx.Err(); err != nil {
			return xpsCompiledPage{err: err}
		}
		pageCopy := pages[idx]
		var content *PageContent
		var contentRelease func()
		var err error
		if idx < len(preloaded) {
			if preloaded[idx].annotsLoaded && pageRenderer.reader != nil && pageCopy.Source.ID != "" {
				pageRenderer.reader.seedPageAnnotations(pageCopy.Source.ID, preloaded[idx].annots)
			}
			if preloaded[idx].content != nil {
				content = preloaded[idx].content
			} else if len(preloaded[idx].raw) > 0 && pageRenderer.reader != nil {
				if pageRenderer.OnPageText == nil {
					content, contentRelease, err = xpsDecodePageFromRawPooled(pageCtx, pageRenderer.reader, pageCopy.Source, preloaded[idx].raw)
				} else {
					content, err = xpsDecodePageFromRaw(pageCtx, pageRenderer.reader, pageCopy.Source, preloaded[idx].raw)
				}
				if preloaded[idx].rawRelease != nil {
					preloaded[idx].rawRelease()
					preloaded[idx].rawRelease = nil
				}
				preloaded[idx].raw = nil
			}
		}
		if content == nil && err == nil {
			if pageCopy.Content != nil {
				content = pageCopy.Content
			} else if pageRenderer.reader != nil && pageCopy.Source.BaseLoc != "" {
				if pageRenderer.OnPageText == nil {
					content, contentRelease, err = pageRenderer.reader.readPageContentUncachedPooled(pageCtx, pageCopy.Source, false)
				} else {
					content, err = pageRenderer.reader.readPageContentUncached(pageCtx, pageCopy.Source, false)
				}
			} else {
				content, err = pageCopy.ReadContent(pageCtx, pageRenderer.reader)
			}
		}
		if contentRelease != nil {
			defer contentRelease()
		}
		if err != nil {
			return xpsCompiledPage{err: fmt.Errorf("failed to read page %d: %w", idx+1, err)}
		}
		wXPS := pageCopy.Box.W * codecxps.UnitPerMM
		hXPS := pageCopy.Box.H * codecxps.UnitPerMM
		pagePart := fmt.Sprintf("/Documents/%d/Pages/%d.fpage", docIdx+1, idx+1)
		if docBase != "" {
			pagePart = fmt.Sprintf("%sPages/%d.fpage", docBase, idx+1)
		}
		anchorName := fmt.Sprintf("page_%d_%d", docIdx+1, idx+1)
		builder, err := s.writer.NewDirectPageBuilder(pagePart, wXPS, hXPS, "zh-CN", &xpsgo.DirectPageOptions{
			Name:        anchorName,
			LinkTargets: []string{anchorName},
		})
		if err != nil {
			return xpsCompiledPage{err: fmt.Errorf("failed to create XPS page %d: %w", idx+1, err)}
		}
		defer builder.Close()
		pr := &xpsPageRenderer{
			ctx:         pageCtx,
			session:     s,
			renderer:    pageRenderer,
			geometry:    pageGeom,
			builder:     builder,
			scratch:     scratch,
			widthMM:     pageCopy.Box.W,
			heightMM:    pageCopy.Box.H,
			glyphBounds: scratch.glyphBounds,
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
			if err := s.appendPageAnchorsDirect(builder, scratch.pathGB, idx); err != nil {
				return xpsCompiledPage{err: fmt.Errorf("failed to write XPS page %d anchors: %w", idx+1, err)}
			}
			if err := s.appendPageLinksDirect(links, builder, scratch.pathGB, docIdx, docPart, pages, pageIDToIndex); err != nil {
				return xpsCompiledPage{err: fmt.Errorf("failed to write XPS page %d links: %w", idx+1, err)}
			}
		}
		prepared, err := builder.FinishPreparedPage(pageCtx)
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
			if preloaded[i].rawRelease != nil {
				preloaded[i].rawRelease()
			}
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
		scratch := newXPSPageScratch()
		for i := range pages {
			res := compilePage(ctx, r, geometry, scratch, i)
			if res.err != nil {
				return res.err
			}
			if err := commitPage(i, res.prepared); err != nil {
				return err
			}
		}
	} else {
		workerCtx, cancelWorkers := context.WithCancel(ctx)
		window := min(len(pages), max(len(forkedRenderers)+4, min(len(forkedRenderers)*2, 32)))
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
				scratch := newXPSPageScratch()
				for idx := range jobs {
					if gErr != nil {
						slots[idx%window] <- xpsCompiledPage{err: gErr}
						continue
					}
					slots[idx%window] <- compilePage(workerCtx, workerRenderer, workerGeom, scratch, idx)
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

// collectNavigationAnchors 在逐页写出前按需并多核预扫大纲与页内Goto跳转，收集目标页锚点并复用已读页面消除二次解压
// 入参: ctx 取消Context, r 渲染器, docIdx 文档序号, pages 待导出页面列表, pageIDToIndex 页ID到导出页序映射, forkedRenderers 可复用并行渲染器集合
// 返回: map[int][]PageLink 每页链接缓存, []xpsPreloadedPage 有界预加载页面缓存, error 读取或取消错误
func (s *xpsStreamSession) collectNavigationAnchors(ctx context.Context, r *Renderer, docIdx int, pages []RenderDocumentPage, pageIDToIndex map[string]int, forkedRenderers []*Renderer) (map[int][]PageLink, []xpsPreloadedPage, error) {
	var doc *Document
	var docBookmarks map[string]Dest
	if r.reader != nil {
		var err error
		doc, err = r.reader.docContext(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
		} else if doc != nil {
			docBookmarks = xpsDocumentBookmarks(doc)
			if len(doc.Outlines.OutlineElem) > 0 {
				var walkOutlines func(nodes []OutlineElem)
				walkOutlines = func(nodes []OutlineElem) {
					for _, node := range nodes {
						for _, act := range node.Actions {
							if act.Goto == nil {
								continue
							}
							if dest := gotoDest(act.Goto, docBookmarks); dest != nil && dest.PageID != "" {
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
	if r.reader != nil && doc != nil {
		for _, tpl := range r.reader.currentTemplates() {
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
	const preloadBudget int64 = 192 << 20
	const contentBudget int64 = 48 << 20
	preloaded := make([]xpsPreloadedPage, len(pages))
	releasePreloaded := func() {
		for i := range preloaded {
			if preloaded[i].rawRelease != nil {
				preloaded[i].rawRelease()
				preloaded[i].rawRelease = nil
				preloaded[i].raw = nil
			}
		}
	}
	perPageLinks := make([][]PageLink, len(pages))
	perPageDests := make([][]Dest, len(pages))
	var preloadUsed atomic.Int64
	var contentUsed atomic.Int64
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
	tryReserveContent := func(size int64) bool {
		if size <= 0 {
			return false
		}
		if contentUsed.Add(size) > contentBudget {
			contentUsed.Add(-size)
			return false
		}
		if tryReserve(size) {
			return true
		}
		contentUsed.Add(-size)
		return false
	}
	scanOne := func(scanCtx context.Context, scanRenderer *Renderer, i int) error {
		if err := scanCtx.Err(); err != nil {
			return err
		}
		var raw []byte
		var rawRelease func()
		defer func() {
			if rawRelease != nil {
				rawRelease()
			}
		}()
		inMem := false
		if pages[i].Content == nil && scanRenderer.reader != nil {
			hasActions, hasGoto, rawBytes, releaseFn, rawInMem, loadedAnnots, annotsLoaded, probeErr := xpsProbePageLinks(scanCtx, scanRenderer, pages[i].Source, anyTplAct, anyTplGoto, anyCompAct, anyCompGoto)
			if probeErr != nil {
				return probeErr
			}
			raw = rawBytes
			rawRelease = releaseFn
			inMem = rawInMem
			if annotsLoaded {
				preloaded[i].annots = loadedAnnots
				preloaded[i].annotsLoaded = true
			}
			var annotDests []Dest
			annotComp := false
			if len(loadedAnnots) > 0 {
				var annotAct bool
				annotDests, annotAct, annotComp = xpsAnnotationsGotoDests(loadedAnnots, docBookmarks)
				if annotAct {
					hasActions = true
				}
			}
			if !annotComp {
				if !hasGoto {
					if len(annotDests) > 0 {
						perPageDests[i] = annotDests
					}
					if !inMem && len(raw) > 0 && tryReserve(int64(len(raw))) {
						preloaded[i].raw = raw
						preloaded[i].rawRelease = rawRelease
						rawRelease = nil
					}
					if hasActions {
						preloaded[i].needCompileLinks = true
					}
					return nil
				}
				if !anyTplGoto && !anyCompGoto && len(raw) > 0 {
					if dests, ok := xpsScanRawGotoDests(raw, docBookmarks); ok {
						if len(annotDests) > 0 {
							dests = append(dests, annotDests...)
						}
						if len(dests) > 0 {
							perPageDests[i] = dests
						}
						if !inMem && tryReserve(int64(len(raw))) {
							preloaded[i].raw = raw
							preloaded[i].rawRelease = rawRelease
							rawRelease = nil
						}
						preloaded[i].needCompileLinks = true
						return nil
					}
				}
			}
		}
		var content *PageContent
		var err error
		if pages[i].Content != nil {
			content = pages[i].Content
		} else if len(raw) > 0 && scanRenderer.reader != nil {
			content, err = xpsDecodePageFromRaw(scanCtx, scanRenderer.reader, pages[i].Source, raw)
		} else if scanRenderer.reader != nil && pages[i].Source.BaseLoc != "" {
			content, err = scanRenderer.reader.readPageContentUncached(scanCtx, pages[i].Source, false)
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
			if tryReserveContent(est) {
				preloaded[i].content = content
			} else if !inMem && len(raw) > 0 && tryReserve(int64(len(raw))) {
				preloaded[i].raw = raw
				preloaded[i].rawRelease = rawRelease
				rawRelease = nil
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
			releasePreloaded()
			return nil, nil, *errPtr
		}
		if err := ctx.Err(); err != nil {
			releasePreloaded()
			return nil, nil, err
		}
	} else {
		for i := range pages {
			if err := scanOne(ctx, r, i); err != nil {
				releasePreloaded()
				return nil, nil, err
			}
		}
	}
	for _, dests := range perPageDests {
		for j := range dests {
			if targetIdx, ok := resourceValue(pageIDToIndex, dests[j].PageID); ok {
				s.registerDestAnchor(docIdx, targetIdx, pages, &dests[j])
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

// appendPageAnchorsDirect 向流式直写页面追加透明无画刷命名路径元素并登记至LinkTargets以支持页内精确跳转
// 入参: builder 流式直写页面构建器, pathGB 复用的路径几何构建器, pageIdx 当前导出零基页序
// 返回: error 写出或锚点登记错误
func (s *xpsStreamSession) appendPageAnchorsDirect(builder *xpsgo.DirectPageBuilder, pathGB *xpsgo.GeometryBuilder, pageIdx int) error {
	anchors := s.pageAnchors[pageIdx]
	for _, anchor := range anchors {
		geo, err := pathGB.Reset(xpsgo.GeometryNonZero).
			MoveTo(xpsgo.Point{X: anchor.x, Y: anchor.y}).
			LineTo(xpsgo.Point{X: anchor.x + 0.01, Y: anchor.y}).
			LineTo(xpsgo.Point{X: anchor.x + 0.01, Y: anchor.y + 0.01}).
			Close().
			View()
		if err != nil {
			continue
		}
		if err := builder.WritePathDirect(geo, &xpsgo.DirectPathOptions{Name: anchor.name}); err != nil {
			return err
		}
		if err := builder.AddLinkTarget(anchor.name); err != nil {
			return err
		}
	}
	return nil
}

// appendPageLinksDirect 将OFD页面中的跳转与外链动作流式直写为XPS透明热区NavigateURI元素
// 入参: links 页面链接列表, builder 流式直写页面构建器, pathGB 复用的路径几何构建器, docIdx 当前文档索引, docPart 文档部件URI, pages 待导出页面列表, pageIDToIndex 页ID到索引映射
// 返回: error 写出错误
func (s *xpsStreamSession) appendPageLinksDirect(links []PageLink, builder *xpsgo.DirectPageBuilder, pathGB *xpsgo.GeometryBuilder, docIdx int, docPart string, pages []RenderDocumentPage, pageIDToIndex map[string]int) error {
	if docPart == "" || len(links) == 0 {
		return nil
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
			if parsed, err := gfxgo.ParseSVGPath(link.Path); err == nil && !parsed.Empty() {
				if built, gErr := fillXPSGeometryBuilder(pathGB, parsed, xpsgo.GeometryNonZero, true, true); gErr == nil && built != nil && len(built.Figures) > 0 {
					geo = built
				}
			}
		}
		if geo == nil {
			lb := link.Box
			if lb.W <= 0 || lb.H <= 0 {
				continue
			}
			var err error
			geo, err = pathGB.Reset(xpsgo.GeometryNonZero).
				Rect(xpsgo.Rect{
					X:      lb.X * codecxps.UnitPerMM,
					Y:      lb.Y * codecxps.UnitPerMM,
					Width:  lb.W * codecxps.UnitPerMM,
					Height: lb.H * codecxps.UnitPerMM,
				}).
				View()
			if err != nil {
				continue
			}
		}
		u := uri
		if err := builder.WritePathDirect(geo, &xpsgo.DirectPathOptions{
			Fill:        xpsgo.TransparentDirectBrush(),
			NavigateURI: &u,
		}); err != nil {
			return err
		}
	}
	return nil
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
	totalWorkers := conversionWorkers(ctx)
	pngWorkers := max(1, totalWorkers/max(1, s.pageWorkers))
	if pngWorkers == 1 && b.Dx()*b.Dy() >= 512*512 {
		pngWorkers = min(4, totalWorkers)
	}
	if err := gfxgo.EncodePNGContext(ctx, &buf, img, gfxgo.PNGEncodeOptions{CompressionLevel: level, Workers: pngWorkers, Encoder: s.pngEncoder, KnownOpaque: opaque}); err != nil {
		return xpsExportImage{}, err
	}
	return s.addRawImage(ctx, buf.Bytes(), fw, fh)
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
			clipGeo, err = fillXPSGeometryBuilder(r.ensureScratch().clipGB, gp, xpsgo.GeometryNonZero, true, true)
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
	vb := xpsgo.Rect{Width: info.viewboxW, Height: info.viewboxH}
	vp := xpsgo.Rect{Width: fw, Height: fh}
	r.flushPendingGlyphs()
	if clipGeo != nil {
		if err := r.builder.PushCanvas(&xpsgo.DirectCanvasOptions{Clip: clipGeo}); err != nil {
			return err
		}
	}
	rectGeo, err := r.ensureScratch().pathGB.Reset(xpsgo.GeometryNonZero).
		Rect(xpsgo.Rect{Width: fw, Height: fh}).
		View()
	if err != nil {
		if clipGeo != nil {
			_ = r.builder.PopCanvas()
		}
		return err
	}
	if err := r.builder.WritePathDirect(rectGeo, &xpsgo.DirectPathOptions{
		Fill:            xpsgo.ImageDirectBrush(info.uri, vb, vp),
		RenderTransform: &xpsMat,
	}); err != nil {
		if clipGeo != nil {
			_ = r.builder.PopCanvas()
		}
		return err
	}
	if clipGeo != nil {
		return r.builder.PopCanvas()
	}
	return nil
}
