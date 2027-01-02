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
	"embed"
	"fmt"
	"image"
	"io/fs"
	"maps"
	"os"
	"reflect"
	"slices"
	"sync"

	"github.com/xiaoqidun/gfxgo"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
)

// defaultPathLineWidth 为默认描边宽度，单位为毫米
const defaultPathLineWidth = 0.353

// defaultMiterLimit 为默认尖角截断值
const defaultMiterLimit = 4.234

// Renderer 渲染器实现
// 通过NewRenderer创建，实例及共享的Reader需串行使用
// Fork创建独立任务实例，派生实例之间可并行渲染
// 外部字体缺失且无可用回退时不绘制对应文字，其余内容继续；字体状态可通过FontInfos查询
// OnPageText可选，接收页面绘制时同步提取的文字，不包含图案和签名外观
// OnExportProgress可选，同步回报文档导出的已处理页数及总页数，返回错误则停止，页数完成不代表写入成功
type Renderer struct {
	reader                *Reader
	ownsReader            bool
	dpi                   float64
	compression           CompressionOptions
	contentMode           ContentMode
	ooxExport             OOXExportOptions
	htmlOptions           HTMLOptions
	renderAnnotations     bool
	OnPageText            func(*PageContent, *PageText)
	OnExportProgress      func(completed, total int) error
	drawParams            map[string]*DrawParam
	resolvedDrawParams    map[string]*DrawParam
	resolvedDPDocIdx      *resourceIndex[*DrawParam]
	resolvedDPDocLen      int
	resolvedDPScopeLen    int
	compositeGraphicUnits map[string]*CompositeGraphicUnit
	hasBaseScope          bool
	scopedDrawParams      map[string]*DrawParam
	scopedComposites      map[string]*CompositeGraphicUnit
	pageResources         []*parsedRes
	templatePageCache     map[string]*PageContent
	templatePages         *renderCache[string, *PageContent]
	imageCache            *renderCache[string, image.Image]
	sharedImageCache      bool
	fontDirs              []string
	fontFS                []fs.FS
	pageText              *PageText
	pageContext           context.Context
	textOnly              bool
	printing              bool
	compactStrokes        bool
	printContents         string
	textContentOnly       bool
	knownSVGResources     map[string]bool
	svgIDPrefix           string
	svgPrecision          int
	svgPathMerge          SVGPathMergeOptions
	backendState          renderBackendState
	backendStates         map[any]any
	sharedBackendMu       sync.RWMutex
	sharedBackendStates   map[any]any
	forkMu                sync.Mutex
	boundFiles            map[string][]byte
	boundMemPages         map[string]*PageContent
	boundFonts            map[string]*Font
	boundPageReady        map[string]bool
	boundLiveStore        *readerLiveStore
	boundOverwriteRev     uint64
	resolvedFonts         map[resolvedFontKey]resolvedFontResult
	preparedFonts         map[string]*PreparedFont
	preparedNativeFonts   map[string]*PreparedFont
	fontPreparations      *renderCache[preparedFontCacheKey, PreparedFont]
	fontSourcesCache      *fontSourceCache
	fontMetrics           *renderCache[[32]byte, FontMetrics]
	glyphOutlines         *shardedGlyphOutlineCache
	renderError           error
	patternReferences     map[*Pattern]bool
	patternPage           *Matrix
	transparentEdges      map[image.Image]transparentEdgeResult
	transparentBackground bool
	compatibility         CompatibilityOptions
	renderingStamp        bool
	renderingTemplate     bool
	stampBox              Box
	stampBgPending        bool
	pngEncoder            *gfxgo.PNGEncoder
	trEntryBuf            []textGlyphTransformEntry
	trGlyphBuf            []textGlyph
	directGlyphBuf        []gfxgo.GlyphItem
	directOutlineFuncs    map[directGlyphOutlineCacheKey]gfxgo.GlyphOutlineFunc
	glyphIdxCache         *[512]rendererGlyphIndexSlot
	outputPassword        []byte
}

// rendererGlyphIndexSlot 为渲染器内固定大小直映快表单槽，缓存单字体Unicode码点到GID映射
type rendererGlyphIndexSlot struct {
	sfnt *basefont.SFNT
	ch   rune
	gid  uint16
}

// directGlyphOutlineCacheKey 按字体标识与粗体状态缓存直录字形轮廓回调闭包
type directGlyphOutlineCacheKey struct {
	fontID uint64
	bold   bool
}

// RendererOption 渲染器配置选项
type RendererOption func(*Renderer)

// sharedStateForker 为多后端提供并发Fork时的线程安全共享缓存继承钩子
type sharedStateForker interface {
	forkSharedState(src, dst *Renderer)
}

// backendCompatibilityResetter 清理单个后端在兼容选项变化后失效的局部状态
type backendCompatibilityResetter interface {
	resetCompatibility()
}

// sharedPathCacheKey 标识在包路径大小写兼容模式切换时需清理的共享缓存键
type sharedPathCacheKey interface {
	clearOnPathCaseChange()
}

// backendSyncChildInheriter 允许后端将父渲染器的只读缓存继承给同Goroutine子渲染器
type backendSyncChildInheriter interface {
	inheritSyncChild(child *Renderer)
}

// mergeScopedResources 按常数时间索引将页面局部资源合并至基准表，保留外部显式覆盖
// 入参: base 基准资源表, docIndex 文档级资源索引, docFallback 文档级回退表, hasReader 是否绑定阅读器, locals 各局部资源文件的精确表
// 返回: map[string]T 合并后的作用域资源表
func mergeScopedResources[T comparable](base map[string]T, docIndex *resourceIndex[T], docFallback map[string]T, hasReader bool, locals []map[string]T) map[string]T {
	var zero T
	totalLocal := 0
	for _, exact := range locals {
		totalLocal += len(exact)
	}
	scoped := make(map[string]T, len(base)+totalLocal)
	var baseIdx resourceIndex[T]
	normKeys := make(map[string][]string, len(base))
	for key, val := range base {
		scoped[key] = val
		baseIdx.put(key, val)
		if norm := editorResourceID(key); norm != "" {
			normKeys[norm] = append(normKeys[norm], key)
		}
	}
	var fallbackIdx *resourceIndex[T]
	for _, exact := range locals {
		for _, id := range slices.Sorted(maps.Keys(exact)) {
			val := exact[id]
			if existing, ok := baseIdx.get(id); ok && existing != zero {
				if !hasReader {
					continue
				}
				var docVal T
				if docIndex != nil {
					docVal, _ = docIndex.get(id)
				} else if len(docFallback) != 0 {
					if fallbackIdx == nil {
						fallbackIdx = &resourceIndex[T]{}
						for fk, fv := range docFallback {
							fallbackIdx.put(fk, fv)
						}
					}
					docVal, _ = fallbackIdx.get(id)
				}
				if existing != docVal {
					continue
				}
			}
			if norm := editorResourceID(id); norm != "" {
				for _, oldKey := range normKeys[norm] {
					if oldKey != id {
						delete(scoped, oldKey)
					}
				}
				normKeys[norm] = []string{id}
			}
			scoped[id] = val
		}
	}
	return scoped
}

// layerOrder 获取图层类型的绘制顺序
// 入参: kind 图层类型
// 返回: int 绘制顺序
func layerOrder(kind string) int {
	switch kind {
	case "Background":
		return 0
	case "Foreground":
		return 2
	}
	return 1
}

// sameMapPointer 判断两个映射是否指向同一底层哈希表或均为空，用于写时复制避免修改共享只读表
// 入参: a 左侧映射, b 右侧映射
// 返回: bool 是否为同一底层映射
func sameMapPointer[M ~map[K]V, K comparable, V any](a, b M) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

// newForkedRenderer 轻量构造派生渲染器并直接复用父渲染器的线程安全缓存，免去无谓新建与丢弃
// 入参: src 源渲染器, reader 独立子阅读器, shareImage 是否共享图像缓存
// 返回: *Renderer 轻量派生渲染器
func newForkedRenderer(src *Renderer, reader *Reader, shareImage bool) *Renderer {
	return newDerivedRenderer(src, reader, shareImage, true)
}

// newDerivedRenderer 构造派生或子渲染器，按需浅拷贝或直接共享sharedBackendStates避免冗余分配
// 入参: src 源渲染器, reader 子阅读器, shareImage 是否共享图像缓存, cloneSharedStates 是否浅拷贝共享后端状态映射
// 返回: *Renderer 派生渲染器
func newDerivedRenderer(src *Renderer, reader *Reader, shareImage, cloneSharedStates bool) *Renderer {
	if reader.runtime == nil {
		reader.runtime, _ = NewRuntime(RuntimeOptions{})
	}
	rt := reader.runtime
	imgCache := src.imageCache
	sharedImage := shareImage && imgCache != nil
	if !sharedImage {
		imgCache = newRenderCache[string, image.Image](rt, imageCacheLimit)
	}
	prepCache := src.fontPreparations
	if prepCache == nil {
		prepCache = newRenderCache[preparedFontCacheKey, PreparedFont](rt, 64<<20)
	}
	metricsCache := src.fontMetrics
	if metricsCache == nil {
		metricsCache = newRenderCache[[32]byte, FontMetrics](rt, 64<<20)
	}
	outlinesCache := src.glyphOutlines
	if outlinesCache == nil {
		outlinesCache = newShardedGlyphOutlineCache(rt, 16<<20)
	}
	var sourcesCache *fontSourceCache
	if src.fontSourcesCache != nil {
		sourcesCache = src.fontSourcesCache.child()
	} else {
		sourcesCache = newFontSourceCache(rt)
	}
	tplCache := make(map[string]*PageContent, len(src.templatePageCache))
	if shareImage {
		maps.Copy(tplCache, src.templatePageCache)
	}
	src.sharedBackendMu.RLock()
	sharedStates := make(map[any]any, len(src.sharedBackendStates))
	maps.Copy(sharedStates, src.sharedBackendStates)
	src.sharedBackendMu.RUnlock()
	if !shareImage {
		delete(sharedStates, imageBudgetCacheKey{})
		delete(sharedStates, imageEffectCacheKey{})
		delete(sharedStates, gfxSurfaceCacheKey{})
		delete(sharedStates, svgResourceCacheKey{})
	}
	_, drawParams := reader.currentDrawParams()
	_, composites := reader.currentComposites()
	next := &Renderer{
		reader:                reader,
		dpi:                   src.dpi,
		compression:           src.compression,
		contentMode:           src.contentMode,
		ooxExport:             cloneOOXExportOptions(src.ooxExport),
		htmlOptions:           cloneHTMLOptions(src.htmlOptions),
		renderAnnotations:     src.renderAnnotations,
		drawParams:            drawParams,
		compositeGraphicUnits: composites,
		templatePageCache:     tplCache,
		imageCache:            imgCache,
		sharedImageCache:      sharedImage,
		fontDirs:              slices.Clone(src.fontDirs),
		fontFS:                slices.Clone(src.fontFS),
		printing:              src.printing,
		printContents:         src.printContents,
		svgPathMerge:          src.svgPathMerge.normalize(),
		backendState:          src.backendState,
		backendStates:         make(map[any]any),
		sharedBackendStates:   sharedStates,
		resolvedFonts:         make(map[resolvedFontKey]resolvedFontResult),
		preparedFonts:         make(map[string]*PreparedFont),
		preparedNativeFonts:   make(map[string]*PreparedFont),
		fontPreparations:      prepCache,
		fontSourcesCache:      sourcesCache,
		fontMetrics:           metricsCache,
		glyphOutlines:         outlinesCache,
		transparentBackground: src.transparentBackground,
		compatibility:         src.compatibility,
		outputPassword:        slices.Clone(src.outputPassword),
	}
	next.syncBoundSnapshot(reader)
	if shareImage {
		next.templatePages = src.sharedTemplateCache()
	}
	return next
}

// sameForker 安全比较两个后端候选是否为同一实例，支持不可比较类型避免Panic
// 入参: left 左侧后端, right 右侧后端
// 返回: bool 是否为同一实例
func sameForker(left, right any) bool {
	lt, rt := reflect.TypeOf(left), reflect.TypeOf(right)
	if lt != rt {
		return false
	}
	if lt.Comparable() {
		return left == right
	}
	return reflect.DeepEqual(left, right)
}

// sameInheritFontFS 判断两个外部字体文件系统列表是否全部为不可变且等价实例
// 入参: left 原配置, right 新配置
// 返回: bool 是否一致
func sameInheritFontFS(left, right []fs.FS) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] == nil || right[i] == nil {
			if left[i] != right[i] {
				return false
			}
			continue
		}
		if lf, lok := left[i].(*FontFS); lok {
			rf, rok := right[i].(*FontFS)
			if !rok || lf != rf {
				return false
			}
			continue
		}
		le, lok := left[i].(embed.FS)
		re, rok := right[i].(embed.FS)
		if !lok || !rok || le != re {
			return false
		}
	}
	return true
}

// sameUnindexedReaderSource 判断两个无归档标识的阅读器是否共享同一底层来源
// 入参: left 原阅读器, right 新阅读器
// 返回: bool 是否同源
func sameUnindexedReaderSource(left, right *Reader) bool {
	if left.zip != right.zip || left.fastZip != right.fastZip || left.encryptedSource() != right.encryptedSource() || left.path != right.path {
		return false
	}
	if left.memoryID != 0 && right.memoryID != 0 && left.memoryID != right.memoryID {
		return false
	}
	if left.sourceFile == nil && right.sourceFile == nil {
		return true
	}
	return left.sourceFile != nil && right.sourceFile != nil && os.SameFile(left.sourceFile, right.sourceFile)
}

// appendOnlyOverlayFiles 判断内存覆盖映射是否为只读纯追加演进，旧路径未改写且不覆写底层归档条目
// 入参: prev 旧文件映射, next 新文件映射, base 基准阅读器
// 返回: bool 是否为纯追加演进
func appendOnlyOverlayFiles(prev, next map[string][]byte, base *Reader) bool {
	return appendOnlyOverlayFilesTransition(prev, next, base, nil)
}

// appendOnlyOverlayFilesTransition 判断内存覆盖映射是否为只读纯追加演进，允许未就绪骨架页迁入memPages
// 入参: prev 旧文件映射, next 新文件映射, base 基准阅读器, prevReady 旧页面就绪表
// 返回: bool 是否为纯追加演进
func appendOnlyOverlayFilesTransition(prev, next map[string][]byte, base *Reader, prevReady map[string]bool) bool {
	if len(prev) == 0 && len(next) == 0 {
		return true
	}
	var memPages map[string]*PageContent
	if prevReady != nil && base != nil {
		memPages = base.currentMemPages()
	}
	if len(prev) > len(next) && len(memPages) == 0 {
		return false
	}
	if len(prev) > 0 && sameMapPointer(prev, next) {
		return true
	}
	for name, oldData := range prev {
		newData, ok := next[name]
		if !ok {
			if memPages != nil && memPages[name] != nil && isUnreadyPagePath(base, prevReady, name) {
				continue
			}
			return false
		}
		if !sameByteSlice(oldData, newData) {
			return false
		}
	}
	if base != nil && (base.archiveEntryCount() > 0 || base.encryptedSource() != nil) {
		enc := base.encryptedSource()
		for name := range next {
			if _, existed := prev[name]; existed {
				continue
			}
			clean := cleanPackagePath(name)
			if base.hasArchivePath(clean) || (enc != nil && enc.has(clean)) {
				return false
			}
		}
	}
	return true
}

// isUnreadyPagePath 判断指定路径在旧就绪表中是否对应尚未就绪的骨架页面
// 入参: r 阅读器, ready 旧页面就绪映射, pagePath 规范化包内路径
// 返回: bool 是否为未就绪骨架页路径
func isUnreadyPagePath(r *Reader, ready map[string]bool, pagePath string) bool {
	if r == nil || r.doc == nil || ready == nil {
		return false
	}
	for _, page := range r.doc.Pages.Page {
		if cleanPackagePath(r.ResPath(page.BaseLoc)) == pagePath {
			return !ready[page.ID]
		}
	}
	return false
}

// appendOnlyMemPages 判断内存直挂页面映射是否为纯追加演进，旧页面未改写且不覆盖底层归档条目
// 入参: prev 旧内存页映射, next 新内存页映射, base 基准阅读器
// 返回: bool 是否为纯追加演进
func appendOnlyMemPages(prev, next map[string]*PageContent, base *Reader) bool {
	if len(prev) == 0 && len(next) == 0 {
		return true
	}
	if len(prev) > len(next) {
		return false
	}
	if len(prev) > 0 && sameMapPointer(prev, next) {
		return true
	}
	for name, oldPage := range prev {
		newPage, ok := next[name]
		if !ok || oldPage != newPage {
			return false
		}
	}
	if base != nil && (base.archiveEntryCount() > 0 || base.encryptedSource() != nil) {
		enc := base.encryptedSource()
		for name := range next {
			if _, existed := prev[name]; existed {
				continue
			}
			clean := cleanPackagePath(name)
			if base.hasArchivePath(clean) || (enc != nil && enc.has(clean)) {
				return false
			}
		}
	}
	return true
}

// appendOnlyFontCache 判断文档字体映射是否为纯追加演进，原有字体定义保持不变
// 入参: prev 旧字体映射, next 新字体映射
// 返回: bool 是否为纯追加演进
func appendOnlyFontCache(prev, next map[string]*Font) bool {
	if len(prev) == 0 {
		return true
	}
	if len(prev) > len(next) {
		return false
	}
	if sameMapPointer(prev, next) {
		return true
	}
	for id, oldFont := range prev {
		newFont, ok := next[id]
		if !ok || (oldFont != newFont && (oldFont == nil || newFont == nil || *oldFont != *newFont)) {
			return false
		}
	}
	return true
}

// mergeGraphicObjectAlpha 合并图形对象透明度
// 入参: obj 图形对象, alpha 父级透明度
// 返回: GraphicObject 合并后的图形对象
func mergeGraphicObjectAlpha(obj GraphicObject, alpha *int) GraphicObject {
	if alpha == nil {
		return obj
	}
	switch obj.Type {
	case "TextObject":
		if obj.TextObject != nil {
			copied := *obj.TextObject
			copied.Alpha = mergeAlpha(copied.Alpha, alpha)
			obj.TextObject = &copied
		}
	case "PathObject":
		if obj.PathObject != nil {
			copied := *obj.PathObject
			copied.Alpha = mergeAlpha(copied.Alpha, alpha)
			obj.PathObject = &copied
		}
	case "ImageObject":
		if obj.ImageObject != nil {
			copied := *obj.ImageObject
			copied.Alpha = mergeAlpha(copied.Alpha, alpha)
			obj.ImageObject = &copied
		}
	case "CompositeObject":
		if obj.CompositeObject != nil {
			copied := *obj.CompositeObject
			copied.Alpha = mergeAlpha(copied.Alpha, alpha)
			obj.CompositeObject = &copied
		}
	}
	return obj
}

// mergeDrawParam 合并绘制参数属性
// 入参: base 基础绘制参数, dp 覆盖绘制参数
// 返回: *DrawParam 合并后的绘制参数
func mergeDrawParam(base DrawParam, dp *DrawParam) *DrawParam {
	if dp.LineWidth > 0 || dp.LineWidthSet {
		base.LineWidth = dp.LineWidth
		base.LineWidthSet = dp.LineWidthSet
	}
	if dp.Join != "" {
		base.Join = dp.Join
	}
	if dp.Cap != "" {
		base.Cap = dp.Cap
	}
	if dp.DashPattern != "" || dp.DashPatternSet {
		base.DashPattern = dp.DashPattern
		base.DashPatternSet = dp.DashPatternSet
	}
	if dp.DashOffset != nil {
		base.DashOffset = dp.DashOffset
	}
	if dp.MiterLimit > 0 || dp.MiterLimitSet {
		base.MiterLimit = dp.MiterLimit
		base.MiterLimitSet = dp.MiterLimitSet
	}
	if dp.FillColor != nil {
		base.FillColor = dp.FillColor
	}
	if dp.StrokeColor != nil {
		base.StrokeColor = dp.StrokeColor
	}
	return &base
}

// Reader 返回当前渲染器绑定的阅读器实例
// 返回: *Reader 阅读器实例
func (r *Renderer) Reader() *Reader {
	if r == nil {
		return nil
	}
	return r.reader
}

// DPI 返回当前渲染分辨率
// 返回: float64 分辨率DPI
func (r *Renderer) DPI() float64 {
	if r == nil {
		return 0
	}
	return r.dpi
}

// SetDPI 更新渲染分辨率，拒绝非正数或非有限值以防止除零异常
// 入参: dpi 目标DPI值
// 返回: error 无效DPI或空渲染器错误
func (r *Renderer) SetDPI(dpi float64) error {
	if r == nil {
		return fmt.Errorf("renderer is nil")
	}
	if !finite(dpi) || dpi <= 0 {
		return fmt.Errorf("invalid DPI: %v", dpi)
	}
	r.dpi = dpi
	return nil
}

// RenderAnnotations 返回是否渲染页面注释外观
// 返回: bool 是否渲染注释
func (r *Renderer) RenderAnnotations() bool {
	if r == nil {
		return false
	}
	return r.renderAnnotations
}

// SetRenderAnnotations 设置是否渲染页面注释外观
// 入参: enabled 是否启用注释渲染
func (r *Renderer) SetRenderAnnotations(enabled bool) {
	if r != nil {
		r.renderAnnotations = enabled
	}
}

// TransparentBackground 返回是否关闭页面白色背景
// 返回: bool 是否透明背景
func (r *Renderer) TransparentBackground() bool {
	if r == nil {
		return false
	}
	return r.transparentBackground
}

// SetTransparentBackground 设置是否关闭页面白色背景
// 入参: enabled 是否透明背景
func (r *Renderer) SetTransparentBackground(enabled bool) {
	if r != nil {
		r.transparentBackground = enabled
	}
}

// Compression 返回当前导出编码压缩选项
// 返回: CompressionOptions 压缩选项
func (r *Renderer) Compression() CompressionOptions {
	if r == nil {
		return CompressionOptions{}
	}
	return r.compression
}

// SetCompression 设置导出编码压缩选项
// 入参: options 压缩选项
func (r *Renderer) SetCompression(options CompressionOptions) {
	if r != nil {
		r.compression = options
	}
}

// ContentMode 返回固定版式文档导出的内容形态
// 返回: ContentMode 内容形态
func (r *Renderer) ContentMode() ContentMode {
	if r == nil {
		return ContentModeVector
	}
	return r.contentMode
}

// SetContentMode 设置固定版式文档导出的内容形态
// 入参: mode 内容形态
func (r *Renderer) SetContentMode(mode ContentMode) {
	if r != nil {
		r.contentMode = mode
	}
}

// OOXExport 返回当前Office三格式导出选项
// 返回: OOXExportOptions Office导出选项
func (r *Renderer) OOXExport() OOXExportOptions {
	if r == nil {
		return OOXExportOptions{}
	}
	return cloneOOXExportOptions(r.ooxExport)
}

// SetOOXExport 设置Office三格式导出选项
// 入参: options Office导出选项
func (r *Renderer) SetOOXExport(options OOXExportOptions) {
	if r != nil {
		r.ooxExport = cloneOOXExportOptions(options)
	}
}

// SVGPathMerge 返回当前SVG路径合并选项
// 返回: SVGPathMergeOptions 路径合并选项
func (r *Renderer) SVGPathMerge() SVGPathMergeOptions {
	if r == nil {
		return SVGPathMergeOptions{}.normalize()
	}
	return r.svgPathMerge.normalize()
}

// SetSVGPathMerge 设置SVG路径合并选项
// 入参: options 路径合并选项
func (r *Renderer) SetSVGPathMerge(options SVGPathMergeOptions) {
	if r != nil {
		r.svgPathMerge = options.normalize()
	}
}

// SetOutputPassword 设置PDF/DOCX/XLSX/PPTX加密导出格式的输出口令，传空切片清除口令
// 入参: password 导出加密口令字节切片
func (r *Renderer) SetOutputPassword(password []byte) {
	if r == nil {
		return
	}
	clear(r.outputPassword)
	if len(password) > 0 {
		r.outputPassword = slices.Clone(password)
	} else {
		r.outputPassword = nil
	}
}

// InheritCache 跨快照继承源渲染器的线程安全内容派生缓存，不共享依赖旧包路径或非线程安全缓冲的状态
// sameFonts为true时沿用字体准备缓存，外部字体源与后端配置一致时同步复用只读字体索引与度量
// 继承过程须与src串行，完成后两个实例可安全并发渲染
// 入参: src 源渲染器, sameFonts 新旧快照字体声明是否一致
func (r *Renderer) InheritCache(src *Renderer, sameFonts bool) {
	if r == nil || src == nil || r == src {
		return
	}
	sameFontsBackend := r.backendState.sameFont(src.backendState)
	if sameFontsBackend {
		if src.fontMetrics != nil {
			r.fontMetrics = src.fontMetrics
		}
		if r.backendState.sameGeometry(src.backendState) && src.glyphOutlines != nil {
			r.glyphOutlines = src.glyphOutlines
		}
		if sameFonts && src.fontPreparations != nil {
			r.fontPreparations = src.fontPreparations
		}
	}
	if src.fontSourcesCache != nil && src.fontSourcesCache.shared != nil && src.fontSourcesCache.data != nil && src.fontSourcesCache.collections != nil && slices.Equal(r.fontDirs, src.fontDirs) && sameInheritFontFS(r.fontFS, src.fontFS) {
		var resolved *renderCache[fontSourceKey, fontSourceResolved]
		if sameFontsBackend && src.fontSourcesCache.resolved != nil {
			resolved = src.fontSourcesCache.resolved
		} else {
			resolved = newRenderCache[fontSourceKey, fontSourceResolved](r.runtime(), 64<<20)
		}
		r.fontSourcesCache = &fontSourceCache{
			shared:      src.fontSourcesCache.shared,
			data:        src.fontSourcesCache.data,
			collections: src.fontSourcesCache.collections,
			resolved:    resolved,
			embedded:    src.fontSourcesCache.embedded,
		}
	}
	if r.backendState.sameSVG(src.backendState) {
		src.sharedBackendMu.RLock()
		resCache, _ := src.sharedBackendStates[svgResourceCacheKey{}].(*renderCache[svgImageResourceKey, SVGImage])
		idxCache, _ := src.sharedBackendStates[svgImageIndexCacheKey{}].(*renderCache[svgImageIndexKey, svgImageIndexEntry])
		var compactCache *shardedSVGCompactGlyphCache
		if sameFontsBackend {
			compactCache, _ = src.sharedBackendStates[svgCompactGlyphCacheKey{}].(*shardedSVGCompactGlyphCache)
		}
		var stampCache *renderCache[svgStampKey, *svgStampFragment]
		if r.backendState.usesDefaultStamp() && src.backendState.usesDefaultStamp() && sameFontsBackend && slices.Equal(r.fontDirs, src.fontDirs) && sameInheritFontFS(r.fontFS, src.fontFS) {
			stampCache, _ = src.sharedBackendStates[svgStampCacheKey{}].(*renderCache[svgStampKey, *svgStampFragment])
		}
		src.sharedBackendMu.RUnlock()
		if resCache != nil || idxCache != nil || compactCache != nil || stampCache != nil {
			r.sharedBackendMu.Lock()
			if r.sharedBackendStates == nil {
				r.sharedBackendStates = make(map[any]any)
			}
			if resCache != nil {
				r.sharedBackendStates[svgResourceCacheKey{}] = resCache
			}
			if idxCache != nil {
				r.sharedBackendStates[svgImageIndexCacheKey{}] = idxCache
			}
			if compactCache != nil {
				r.sharedBackendStates[svgCompactGlyphCacheKey{}] = compactCache
			}
			if stampCache != nil {
				r.sharedBackendStates[svgStampCacheKey{}] = stampCache
			}
			r.sharedBackendMu.Unlock()
		}
	}
}

// Fork 创建独立渲染实例，复用只读资源及线程安全的派生数据缓存
// 创建过程需与原实例串行，输入生命周期遵循Reader.Fork，外部后端及字体文件系统需支持并行读取
// 页面文字及导出进度回调不继承
// 入参: ctx 取消上下文
// 返回: *Renderer 独立渲染器, error 准备或取消错误
func (r *Renderer) Fork(ctx context.Context) (*Renderer, error) {
	if r == nil || r.reader == nil {
		return nil, fmt.Errorf("renderer is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.forkMu.Lock()
	defer r.forkMu.Unlock()
	reader, err := r.reader.Fork(ctx)
	if err != nil {
		return nil, err
	}
	next := newForkedRenderer(r, reader, true)
	drawParams := r.drawParams
	composites := r.compositeGraphicUnits
	if r.hasBaseScope {
		drawParams = r.scopedDrawParams
		composites = r.scopedComposites
	}
	if len(drawParams) > 0 && !sameMapPointer(next.drawParams, drawParams) {
		merged := make(map[string]*DrawParam, len(next.drawParams)+len(drawParams))
		maps.Copy(merged, next.drawParams)
		maps.Copy(merged, drawParams)
		next.drawParams = merged
		reader.drawParamCache = merged
	}
	if len(composites) > 0 && !sameMapPointer(next.compositeGraphicUnits, composites) {
		merged := make(map[string]*CompositeGraphicUnit, len(next.compositeGraphicUnits)+len(composites))
		maps.Copy(merged, next.compositeGraphicUnits)
		maps.Copy(merged, composites)
		next.compositeGraphicUnits = merged
		reader.compositeGraphicUnitCache = merged
	}
	next.ownsReader = true
	var seenForkers []any
	if r.backendState.defaultMode {
		(DefaultBackend{}).forkSharedState(r, next)
		seenForkers = append(seenForkers, DefaultBackend{})
	}
	for _, candidate := range []any{r.backendState.backends.FontResources, r.backendState.backends.Compiler, r.backendState.backends.Raster, r.backendState.backends.Fonts, r.backendState.backends.Geometry, r.backendState.backends.SVG, r.backendState.backends.PDF, r.backendState.backends.XPS} {
		if candidate == nil {
			continue
		}
		duplicated := false
		for _, prev := range seenForkers {
			if sameForker(prev, candidate) {
				duplicated = true
				break
			}
		}
		if duplicated {
			continue
		}
		seenForkers = append(seenForkers, candidate)
		if forker, ok := candidate.(sharedStateForker); ok {
			forker.forkSharedState(r, next)
		}
	}
	return next, nil
}

// Close 释放渲染器自有图像缓存水位绑定并关闭Fork派生渲染器自有的Reader，不清理共享缓存，幂等且nil安全
// 返回: error 关闭错误
func (r *Renderer) Close() error {
	if r == nil {
		return nil
	}
	if !r.sharedImageCache {
		r.imageCache.detachBudget()
	}
	r.glyphIdxCache = nil
	r.sharedBackendMu.Lock()
	r.pngEncoder = nil
	r.sharedBackendMu.Unlock()
	clear(r.outputPassword)
	r.outputPassword = nil
	if !r.ownsReader {
		return nil
	}
	r.ownsReader = false
	if r.reader == nil {
		return nil
	}
	return r.reader.Close()
}

// ClearCache 释放派生字体、图片、模板与全部后端及共享后端缓存，不改变文档和渲染配置
func (r *Renderer) ClearCache() {
	if r == nil {
		return
	}
	r.imageCache.detachBudget()
	r.templatePages.clear()
	for _, state := range r.backendStates {
		if cache, ok := state.(interface{ clear() }); ok {
			cache.clear()
		} else if cache, ok := state.(interface{ Clear() }); ok {
			cache.Clear()
		}
	}
	r.backendStates = make(map[any]any)
	r.sharedBackendMu.Lock()
	for _, state := range r.sharedBackendStates {
		if cache, ok := state.(interface{ clear() }); ok {
			cache.clear()
		} else if cache, ok := state.(interface{ Clear() }); ok {
			cache.Clear()
		}
	}
	r.sharedBackendStates = make(map[any]any)
	r.templatePages = nil
	r.pngEncoder = nil
	r.sharedBackendMu.Unlock()
	r.imageCache = newRenderCache[string, image.Image](r.runtime(), imageCacheLimit)
	r.sharedImageCache = false
	r.templatePageCache = make(map[string]*PageContent)
	r.transparentEdges = nil
	r.glyphIdxCache = nil
	r.directOutlineFuncs = nil
	r.directGlyphBuf = nil
	r.trEntryBuf = nil
	r.trGlyphBuf = nil
	if r.fontSourcesCache != nil {
		r.fontSourcesCache.data.clear()
		r.fontSourcesCache.collections.clear()
		r.fontSourcesCache.resolved.clear()
		r.fontSourcesCache.embedded.clear()
	}
	r.fontPreparations.clear()
	r.fontMetrics.clear()
	r.glyphOutlines.clear()
	r.resetFontCache()
}

// SetFontDirs 替换外部字体目录并重置字体缓存
// 入参: dirs 字体目录
func (r *Renderer) SetFontDirs(dirs ...string) {
	if r == nil {
		return
	}
	r.fontDirs = append([]string(nil), dirs...)
	r.resetFontCache()
}

// SetFontFS 替换外部字体文件系统并重置字体缓存
// 入参: fsys 字体文件系统
func (r *Renderer) SetFontFS(fsys ...fs.FS) {
	if r == nil {
		return
	}
	r.fontFS = append([]fs.FS(nil), fsys...)
	r.resetFontCache()
}

// FontSources 返回外部字体配置副本，供自定义编译器和导出后端读取
// 内嵌字体通过Reader.FontData读取，系统字体由各实现自行匹配
// 返回: []string 字体目录, []fs.FS 字体文件系统
func (r *Renderer) FontSources() ([]string, []fs.FS) {
	if r == nil {
		return nil, nil
	}
	return append([]string(nil), r.fontDirs...), append([]fs.FS(nil), r.fontFS...)
}

// RebindReader 同步重绑阅读器快照并重置依赖旧快照的图片、模板与局部映射，避免命中脏缓存
// 入参: reader 新的阅读器快照
func (r *Renderer) RebindReader(reader *Reader) {
	if r == nil || reader == nil {
		return
	}
	if r.ownsReader && r.reader != nil && r.reader != reader {
		_ = r.reader.Close()
		r.ownsReader = false
	}
	if reader.runtime == nil {
		reader.runtime, _ = NewRuntime(RuntimeOptions{})
	}
	r.reader = reader
	_, r.drawParams = reader.currentDrawParams()
	r.resolvedDrawParams = nil
	r.resolvedDPDocIdx = nil
	r.resolvedDPDocLen = 0
	r.resolvedDPScopeLen = 0
	_, r.compositeGraphicUnits = reader.currentComposites()
	r.hasBaseScope = false
	r.scopedDrawParams = nil
	r.scopedComposites = nil
	r.pageResources = nil
	r.imageCache.detachBudget()
	r.imageCache = newRenderCache[string, image.Image](reader.runtime, imageCacheLimit)
	r.sharedImageCache = false
	r.templatePageCache = make(map[string]*PageContent)
	var oldSurf *gfxSurfaceCache
	r.sharedBackendMu.Lock()
	r.templatePages = nil
	r.pngEncoder = nil
	if r.sharedBackendStates != nil {
		if surf, ok := r.sharedBackendStates[gfxSurfaceCacheKey{}].(*gfxSurfaceCache); ok {
			oldSurf = surf
		}
		delete(r.sharedBackendStates, gfxSurfaceCacheKey{})
		delete(r.sharedBackendStates, gfxSharedPatternCacheKey{})
		delete(r.sharedBackendStates, searchTemplateCacheKey{})
		delete(r.sharedBackendStates, svgTemplateCacheKey{})
	}
	r.sharedBackendMu.Unlock()
	if oldSurf != nil {
		oldSurf.clear()
		oldSurf.cache.detachBudget()
	}
	r.backendStates = make(map[any]any)
	r.transparentEdges = nil
	r.glyphIdxCache = nil
	r.directOutlineFuncs = nil
	r.directGlyphBuf = nil
	r.trEntryBuf = nil
	r.trGlyphBuf = nil
	r.syncBoundSnapshot(reader)
	r.resetFontCache()
}

// RebindReaderIncremental 为同源同Runtime增量快照重绑阅读器，清除页面作用域与陈旧模板页并保留跨页派生缓存
// 纯追加型渐进快照保留imageCache、共享底纹及字体解析缓存，覆写修改型快照自动清理失效缓存
// 跨Runtime、归档标识不一致或不同来源将退化为完全重绑
// 入参: reader 新的阅读器快照
func (r *Renderer) RebindReaderIncremental(reader *Reader) {
	if r == nil || reader == nil {
		return
	}
	prev := r.reader
	if reader.runtime == nil {
		reader.runtime, _ = NewRuntime(RuntimeOptions{})
	}
	if prev == nil || prev.runtime != reader.runtime {
		r.RebindReader(reader)
		return
	}
	prevArchiveID := prev.effectiveArchiveID()
	newArchiveID := reader.effectiveArchiveID()
	if prevArchiveID != newArchiveID || (prevArchiveID == 0 && !sameUnindexedReaderSource(prev, reader)) {
		r.RebindReader(reader)
		return
	}
	if r.ownsReader && prev != reader {
		_ = prev.Close()
		r.ownsReader = false
	}
	appendOnly := r.isAppendOnlyTransition(prev, reader)
	r.reader = reader
	r.syncBoundSnapshot(reader)
	_, r.drawParams = reader.currentDrawParams()
	r.resolvedDrawParams = nil
	r.resolvedDPDocIdx = nil
	r.resolvedDPDocLen = 0
	r.resolvedDPScopeLen = 0
	_, r.compositeGraphicUnits = reader.currentComposites()
	r.hasBaseScope = false
	r.scopedDrawParams = nil
	r.scopedComposites = nil
	r.pageResources = nil
	r.templatePageCache = make(map[string]*PageContent)
	var oldSurf *gfxSurfaceCache
	r.sharedBackendMu.Lock()
	r.templatePages = nil
	if !appendOnly && r.sharedBackendStates != nil {
		if surf, ok := r.sharedBackendStates[gfxSurfaceCacheKey{}].(*gfxSurfaceCache); ok {
			oldSurf = surf
		}
		delete(r.sharedBackendStates, gfxSurfaceCacheKey{})
		delete(r.sharedBackendStates, gfxSharedPatternCacheKey{})
		delete(r.sharedBackendStates, searchTemplateCacheKey{})
		delete(r.sharedBackendStates, svgTemplateCacheKey{})
	}
	r.sharedBackendMu.Unlock()
	if oldSurf != nil {
		oldSurf.clear()
		oldSurf.cache.detachBudget()
	}
	r.transparentEdges = nil
	r.backendStates = make(map[any]any)
	if !appendOnly {
		r.resolvedFonts = make(map[resolvedFontKey]resolvedFontResult)
		r.preparedFonts = make(map[string]*PreparedFont)
		r.preparedNativeFonts = make(map[string]*PreparedFont)
		if r.fontSourcesCache != nil {
			r.fontSourcesCache.preparedLazy = nil
			r.fontSourcesCache.preparedLight = nil
		}
		r.imageCache.detachBudget()
		r.imageCache = newRenderCache[string, image.Image](reader.runtime, imageCacheLimit)
		r.sharedImageCache = false
	} else if r.imageCache == nil {
		r.imageCache = newRenderCache[string, image.Image](reader.runtime, imageCacheLimit)
		r.sharedImageCache = false
	}
	if r.fontSourcesCache == nil {
		r.fontSourcesCache = newFontSourceCache(reader.runtime)
	}
	if r.fontPreparations == nil {
		r.fontPreparations = newRenderCache[preparedFontCacheKey, PreparedFont](reader.runtime, 64<<20)
	}
	if r.fontMetrics == nil {
		r.fontMetrics = newRenderCache[[32]byte, FontMetrics](reader.runtime, 64<<20)
	}
	if r.glyphOutlines == nil {
		r.glyphOutlines = newShardedGlyphOutlineCache(reader.runtime, 16<<20)
	}
}

// BindPageResources 解析并绑定指定页面的局部资源作用域，返回恢复闭包
// 入参: page 页面内容
// 返回: func() 恢复之前的作用域状态
func (r *Renderer) BindPageResources(page *PageContent) func() {
	if r == nil {
		return func() {}
	}
	return r.bindPageResources(page)
}

// ResolvedDrawParam 查询当前绑定作用域内的有效绘制参数，自动合并Relative继承链且无XML重扫
// 优先命中当前页面PageRes作用域，再回退文档DocumentRes与PublicRes内存表
// 入参: id 绘制参数标识
// 返回: *DrawParam 合并后的独立绘制参数副本, bool 是否命中
func (r *Renderer) ResolvedDrawParam(id string) (*DrawParam, bool) {
	if r == nil || id == "" {
		return nil, false
	}
	if r.reader != nil {
		if r.reader.doc == nil && r.reader.ofd != nil {
			ctx := r.pageContext
			if ctx == nil {
				ctx = r.outputContext()
			}
			_, _ = r.reader.docStructureContext(ctx)
		}
		_, dpCache := r.reader.currentDrawParams()
		if dpCache != nil {
			if r.hasBaseScope {
				if r.scopedDrawParams == nil || len(r.scopedDrawParams) == 0 && len(dpCache) != 0 {
					r.scopedDrawParams = dpCache
					r.drawParams = r.mergeScopedDrawParams(r.scopedDrawParams, r.pageResources)
					r.resolvedDrawParams = nil
				}
			} else if r.drawParams == nil || len(r.drawParams) == 0 && len(dpCache) != 0 {
				r.drawParams = dpCache
				r.resolvedDrawParams = nil
			}
		}
	}
	dp := r.getDrawParam(id, nil)
	if dp == nil {
		return nil, false
	}
	cloned := cloneDrawParamPtr(dp)
	if raw := r.rawDrawParam(id); raw != nil && raw.ID != "" {
		cloned.ID = raw.ID
	} else {
		cloned.ID = id
	}
	cloned.Relative = ""
	return cloned, true
}

// bindPageResources 解析并绑定当前页面的局部资源作用域，返回恢复闭包
// 入参: page 页面内容
// 返回: func() 恢复之前的作用域状态
func (r *Renderer) bindPageResources(page *PageContent) func() {
	if page == nil {
		return r.bindParsedResources(nil)
	}
	ctx := r.pageContext
	if ctx == nil {
		ctx = r.outputContext()
	}
	if r.reader != nil && r.reader.doc == nil && r.reader.ofd != nil {
		_, _ = r.reader.docStructureContext(ctx)
	}
	res := page.pageResources
	if res == nil && len(page.PageRes) > 0 && r.reader != nil {
		basePath := ""
		if r.reader.doc != nil && page.ID != "" {
			for _, ref := range r.reader.doc.Pages.Page {
				if sameResourceID(ref.ID, page.ID) {
					basePath = r.reader.ResPath(ref.BaseLoc)
					break
				}
			}
		}
		if basePath == "" {
			basePath = r.reader.ResPath("Document.xml")
		}
		if collected, err := r.reader.collectPageResourcesContext(ctx, basePath, page); err == nil {
			res = collected
		}
	}
	return r.bindParsedResources(res)
}

// bindParsedResources 绑定指定的局部资源列表并同步局部绘制参数与复合图元作用域
// 入参: res 局部资源表列表
// 返回: func() 恢复之前的作用域状态
func (r *Renderer) bindParsedResources(res []*parsedRes) func() {
	prevRes := r.pageResources
	prevDrawParams := r.drawParams
	prevResolvedDP := r.resolvedDrawParams
	prevResolvedDocIdx := r.resolvedDPDocIdx
	prevResolvedDocLen := r.resolvedDPDocLen
	prevResolvedScopeLen := r.resolvedDPScopeLen
	prevComposites := r.compositeGraphicUnits
	prevHasBase := r.hasBaseScope
	prevBaseDP := r.scopedDrawParams
	prevBaseComp := r.scopedComposites
	if !r.hasBaseScope {
		r.hasBaseScope = true
		r.scopedDrawParams = prevDrawParams
		r.scopedComposites = prevComposites
	}
	r.pageResources = res
	r.drawParams = r.mergeScopedDrawParams(r.scopedDrawParams, res)
	r.resolvedDrawParams = nil
	r.compositeGraphicUnits = r.mergeScopedComposites(r.scopedComposites, res)
	return func() {
		r.pageResources = prevRes
		r.drawParams = prevDrawParams
		r.resolvedDrawParams = prevResolvedDP
		r.resolvedDPDocIdx = prevResolvedDocIdx
		r.resolvedDPDocLen = prevResolvedDocLen
		r.resolvedDPScopeLen = prevResolvedScopeLen
		r.compositeGraphicUnits = prevComposites
		r.hasBaseScope = prevHasBase
		r.scopedDrawParams = prevBaseDP
		r.scopedComposites = prevBaseComp
	}
}

// mergeScopedDrawParams 基于外部初始覆盖与文档资源合并当前页面局部绘制参数
// 入参: base 外部基准绘制参数表, res 当前页面局部资源
// 返回: map[string]*DrawParam 当前作用域绘制参数表
func (r *Renderer) mergeScopedDrawParams(base map[string]*DrawParam, res []*parsedRes) map[string]*DrawParam {
	locals := make([]map[string]*DrawParam, 0, len(res))
	for _, item := range res {
		if item != nil && len(item.drawParams.exact) > 0 {
			locals = append(locals, item.drawParams.exact)
		}
	}
	if len(locals) == 0 {
		return base
	}
	var docIndex *resourceIndex[*DrawParam]
	var docFallback map[string]*DrawParam
	if r.reader != nil {
		docIndex, docFallback = r.reader.currentDrawParams()
	}
	return mergeScopedResources(base, docIndex, docFallback, r.reader != nil, locals)
}

// mergeScopedComposites 基于外部初始覆盖与文档资源合并当前页面局部复合图元
// 入参: base 外部基准复合图元表, res 当前页面局部资源
// 返回: map[string]*CompositeGraphicUnit 当前作用域复合图元表
func (r *Renderer) mergeScopedComposites(base map[string]*CompositeGraphicUnit, res []*parsedRes) map[string]*CompositeGraphicUnit {
	locals := make([]map[string]*CompositeGraphicUnit, 0, len(res))
	for _, item := range res {
		if item != nil && len(item.composites.exact) > 0 {
			locals = append(locals, item.composites.exact)
		}
	}
	if len(locals) == 0 {
		return base
	}
	var docIndex *resourceIndex[*CompositeGraphicUnit]
	var docFallback map[string]*CompositeGraphicUnit
	if r.reader != nil {
		docIndex, docFallback = r.reader.currentComposites()
	}
	return mergeScopedResources(base, docIndex, docFallback, r.reader != nil, locals)
}

// hasCompositeOverride 判断外部基准表是否显式注入了覆盖文档定义的复合图元
// 入参: base 外部基准表, id 资源标识
// 返回: bool 是否存在外部显式覆盖
func (r *Renderer) hasCompositeOverride(base map[string]*CompositeGraphicUnit, id string) bool {
	existing, ok := resourceValue(base, id)
	if !ok || existing == nil {
		return false
	}
	if r.reader == nil {
		return true
	}
	var docVal *CompositeGraphicUnit
	if docComposites, compositeCache := r.reader.currentComposites(); docComposites != nil {
		docVal, _ = docComposites.get(id)
	} else {
		docVal, _ = resourceValue(compositeCache, id)
	}
	return existing != docVal
}

// fontDefinition 按页面局部资源优先查找字体定义
// 入参: id 字体资源标识
// 返回: *Font 字体定义
func (r *Renderer) fontDefinition(id string) *Font {
	if r.reader == nil {
		return nil
	}
	if font, ok := r.reader.resolveFontScoped(r.pageResources, id); ok {
		return font
	}
	return r.reader.fontDefinition(id)
}

// compositeDefinition 按外部覆盖与页面局部资源优先查找复合图元定义
// 入参: id 复合图元资源标识
// 返回: *CompositeGraphicUnit 复合图元定义
func (r *Renderer) compositeDefinition(id string) *CompositeGraphicUnit {
	base := r.compositeGraphicUnits
	if r.hasBaseScope {
		base = r.scopedComposites
	}
	if r.hasCompositeOverride(base, id) {
		unit, _ := resourceValue(base, id)
		return unit
	}
	if r.reader != nil {
		if scoped, found := r.reader.resolveCompositeScoped(r.pageResources, id); found {
			return scoped
		}
	}
	unit, _ := resourceValue(r.compositeGraphicUnits, id)
	return unit
}

// deviceLineWidth 按设备分辨率计算描边宽度，零线宽为一像素，正线宽保留物理宽度
// 入参: width 页面空间线宽，单位为毫米
// 返回: float64 设备描边宽度，单位为毫米
func (r *Renderer) deviceLineWidth(width float64) float64 {
	if width == 0 {
		return 25.4 / r.dpi
	}
	return width
}

// childRenderer 继承配置并复用字体文件索引、候选与数据，文档解析与回退状态保持独立
// 入参: reader 子阅读器
// 返回: *Renderer 子渲染器
func (r *Renderer) childRenderer(reader *Reader) *Renderer {
	if reader == nil {
		reader = &Reader{}
	}
	renderer := newDerivedRenderer(r, reader, false, true)
	renderer.pageContext = r.pageContext
	return renderer
}

// syncChildRenderer 派生同Goroutine同步子渲染器，复用父渲染器已有字体族缓存
// 入参: reader 子阅读器
// 返回: *Renderer 子渲染器
func (r *Renderer) syncChildRenderer(reader *Reader) *Renderer {
	renderer := r.childRenderer(reader)
	if r.reader != nil && r.backendStates != nil {
		for _, state := range r.backendStates {
			if inheriter, ok := state.(backendSyncChildInheriter); ok && inheriter != nil {
				inheriter.inheritSyncChild(renderer)
			}
		}
	}
	return renderer
}

// runtime 返回当前渲染器关联阅读器的共享运行时策略，未绑定阅读器时返回nil
// 返回: *Runtime 共享运行时策略
func (r *Renderer) runtime() *Runtime {
	if r == nil || r.reader == nil {
		return nil
	}
	return r.reader.runtime
}

// sharedTemplateCache 获取跨派生渲染器共享的模板页解析缓存
// 返回: *renderCache[string, *PageContent] 模板页缓存
func (r *Renderer) sharedTemplateCache() *renderCache[string, *PageContent] {
	r.sharedBackendMu.RLock()
	cache := r.templatePages
	r.sharedBackendMu.RUnlock()
	if cache != nil {
		return cache
	}
	r.sharedBackendMu.Lock()
	if r.templatePages == nil {
		r.templatePages = newRenderCache[string, *PageContent](r.runtime(), 16<<20)
	}
	cache = r.templatePages
	r.sharedBackendMu.Unlock()
	return cache
}

// syncBoundSnapshot 记录当前绑定阅读器的不可变快照基线，供增量重绑识别纯追加与覆写演进
// 入参: reader 当前绑定阅读器
func (r *Renderer) syncBoundSnapshot(reader *Reader) {
	if r == nil || reader == nil {
		return
	}
	r.boundFiles, r.boundMemPages, _ = reader.currentOverlayMaps()
	_, r.boundFonts = reader.currentFonts()
	r.boundPageReady = reader.currentPageReady()
	r.boundLiveStore = reader.liveState
	r.boundOverwriteRev = reader.liveOverwriteRev()
}

// isAppendOnlyTransition 判断新旧阅读器快照切换是否属于旧资源只读未变的纯追加模式
// 入参: prev 旧阅读器, next 新阅读器
// 返回: bool 是否为纯追加模式
func (r *Renderer) isAppendOnlyTransition(prev, next *Reader) bool {
	newFiles, newMemPages, _ := next.currentOverlayMaps()
	_, newFonts := next.currentFonts()
	if r.boundLiveStore != nil && r.boundLiveStore == next.liveState {
		return r.boundOverwriteRev == next.liveOverwriteRev() && appendOnlyFontCache(r.boundFonts, newFonts)
	}
	if prev == next {
		if next.liveState != nil && r.boundLiveStore == nil {
			return next.liveOverwriteRev() == 0 && appendOnlyOverlayFilesTransition(r.boundFiles, newFiles, next, r.boundPageReady) && appendOnlyMemPages(r.boundMemPages, newMemPages, next) && appendOnlyFontCache(r.boundFonts, newFonts)
		}
		if r.boundOverwriteRev != next.liveOverwriteRev() {
			return false
		}
		return appendOnlyOverlayFilesTransition(r.boundFiles, newFiles, next, r.boundPageReady) && appendOnlyMemPages(r.boundMemPages, newMemPages, next) && appendOnlyFontCache(r.boundFonts, newFonts)
	}
	if next.liveState != nil && (r.boundLiveStore == nil || next.liveOverwriteRev() > 0) {
		return false
	}
	if r.boundLiveStore != nil || prev.liveState != nil {
		return false
	}
	prevFiles, prevMemPages, _ := prev.currentOverlayMaps()
	_, prevFonts := prev.currentFonts()
	return appendOnlyOverlayFilesTransition(prevFiles, newFiles, next, prev.currentPageReady()) && appendOnlyMemPages(prevMemPages, newMemPages, prev) && appendOnlyFontCache(prevFonts, newFonts)
}

// loadTemplate 按标识数值加载模板页面，等价引用共用解析结果并跨Fork共享
// 入参: templateID 模板ID
// 返回: *PageContent 模板页面
func (r *Renderer) loadTemplate(templateID string) *PageContent {
	ctx := r.pageContext
	if ctx == nil {
		ctx = r.outputContext()
	}
	if err := ctx.Err(); err != nil {
		return nil
	}
	if key := editorResourceID(templateID); key != "" {
		templateID = key
	}
	if page := r.templatePageCache[templateID]; page != nil {
		return page
	}
	var targetLoc string
	found := false
	for _, tpl := range r.reader.currentTemplates() {
		if sameResourceID(tpl.ID, templateID) {
			targetLoc = tpl.BaseLoc
			found = true
			break
		}
	}
	if !found {
		return nil
	}
	page, err := r.sharedTemplateCache().load(ctx, templateID, func() (*PageContent, int, error) {
		loaded, readErr := r.reader.readPageContent(ctx, Page{BaseLoc: targetLoc}, false, true)
		if readErr != nil {
			return nil, 0, readErr
		}
		return loaded, 4096 + len(loaded.Content.Layer)*512, nil
	})
	if err != nil || page == nil {
		return nil
	}
	if r.templatePageCache == nil {
		r.templatePageCache = make(map[string]*PageContent)
	}
	r.templatePageCache[templateID] = page
	return page
}

// templateOrder 获取页面模板引用的绘制顺序，省略时继承文档模板页声明并回退背景层
// 入参: ref 页面模板引用
// 返回: int 绘制顺序
func (r *Renderer) templateOrder(ref Template) int {
	kind := ref.ZOrder
	if kind == "" && r.reader != nil {
		for _, tpl := range r.reader.currentTemplates() {
			if sameResourceID(tpl.ID, ref.TemplateID) {
				kind = tpl.ZOrder
				break
			}
		}
	}
	if kind == "" {
		kind = "Background"
	}
	return layerOrder(kind)
}

// drawParamDefaults 合并绘制参数默认样式
// 入参: id 绘制参数ID, defaults 默认绘制参数
// 返回: *DrawParam 合并后的绘制参数
func (r *Renderer) drawParamDefaults(id string, defaults *DrawParam) *DrawParam {
	if id == "" {
		return defaults
	}
	dp := r.getDrawParam(id, nil)
	if dp == nil {
		return defaults
	}
	if defaults == nil {
		return dp
	}
	return mergeDrawParam(*defaults, dp)
}

// compositeObjectDefaults 合并复合图元直接声明的描边属性与继承样式
// 入参: object 复合图元对象, defaults 父级默认绘制参数
// 返回: *DrawParam 合并后的绘制参数
func (r *Renderer) compositeObjectDefaults(object CompositeObject, defaults *DrawParam) *DrawParam {
	merged := r.drawParamDefaults(object.DrawParam, defaults)
	hasDirect := object.LineWidth > 0 || object.LineWidthSet || object.Join != "" || object.Cap != "" ||
		object.DashPattern != "" || object.DashPatternSet || object.DashOffset != nil || object.MiterLimit > 0 || object.MiterLimitSet
	if !hasDirect {
		return merged
	}
	var base DrawParam
	if merged != nil {
		base = *merged
	}
	override := &DrawParam{
		LineWidth: object.LineWidth, LineWidthSet: object.LineWidthSet,
		Join: object.Join, Cap: object.Cap,
		DashPattern: object.DashPattern, DashPatternSet: object.DashPatternSet, DashOffset: object.DashOffset,
		MiterLimit: object.MiterLimit, MiterLimitSet: object.MiterLimitSet,
	}
	return mergeDrawParam(base, override)
}

// rawDrawParam 按当前作用域映射与最新文档快照顺序查找绘制参数原始定义
// 入参: id 参数标识
// 返回: *DrawParam 绘制参数定义
func (r *Renderer) rawDrawParam(id string) *DrawParam {
	if dp, ok := resourceValue(r.drawParams, id); ok && dp != nil {
		return dp
	}
	if r.reader != nil {
		docIndex, docCache := r.reader.currentDrawParams()
		if dp, ok := docIndex.get(id); ok && dp != nil {
			return dp
		}
		if dp, ok := resourceValue(docCache, id); ok && dp != nil {
			return dp
		}
	}
	return nil
}

// getDrawParam 解析绘制参数继承链，无Relative时零分配直返，继承链走栈上判环与页级作用域缓存
// 入参: id 参数标识, visited 已访问资源
// 返回: *DrawParam 绘制参数
func (r *Renderer) getDrawParam(id string, visited map[*DrawParam]bool) *DrawParam {
	dp := r.rawDrawParam(id)
	if dp == nil {
		return nil
	}
	if visited != nil {
		if visited[dp] {
			return nil
		}
		if dp.Relative == "" {
			return dp
		}
		visited[dp] = true
		if base := r.getDrawParam(dp.Relative, visited); base != nil {
			return mergeDrawParam(*base, dp)
		}
		return dp
	}
	if dp.Relative == "" {
		return dp
	}
	if r.reader == nil || r.reader.ofd == nil {
		var stackBuf [8]*DrawParam
		stackBuf[0] = dp
		return r.resolveDrawParamChain(dp, stackBuf[:1], nil)
	}
	docIdx, docCache := r.reader.currentDrawParams()
	docLen := len(docCache)
	scopeLen := len(r.drawParams)
	if r.resolvedDrawParams != nil && r.resolvedDPDocIdx == docIdx && r.resolvedDPDocLen == docLen && r.resolvedDPScopeLen == scopeLen {
		if cached, ok := r.resolvedDrawParams[id]; ok {
			return cached
		}
	} else {
		r.resolvedDrawParams = make(map[string]*DrawParam, 8)
		r.resolvedDPDocIdx = docIdx
		r.resolvedDPDocLen = docLen
		r.resolvedDPScopeLen = scopeLen
	}
	var stackBuf [8]*DrawParam
	stackBuf[0] = dp
	resolved := r.resolveDrawParamChain(dp, stackBuf[:1], nil)
	r.resolvedDrawParams[id] = resolved
	return resolved
}

// resolveDrawParamChain 使用栈上固定数组判环展平绘制参数继承链，超深继承时回退映射
// 入参: dp 当前绘制参数, stack 已访问栈切片, overflow 超长链判环映射
// 返回: *DrawParam 展平后的绘制参数
func (r *Renderer) resolveDrawParamChain(dp *DrawParam, stack []*DrawParam, overflow map[*DrawParam]bool) *DrawParam {
	if dp.Relative == "" {
		return dp
	}
	next := r.rawDrawParam(dp.Relative)
	if next == nil {
		return dp
	}
	for _, seen := range stack {
		if seen == next {
			return dp
		}
	}
	if overflow != nil && overflow[next] {
		return dp
	}
	if next.Relative == "" {
		return mergeDrawParam(*next, dp)
	}
	if len(stack) < cap(stack) {
		stack = append(stack, next)
	} else {
		if overflow == nil {
			overflow = make(map[*DrawParam]bool, 8)
		}
		overflow[next] = true
	}
	base := r.resolveDrawParamChain(next, stack, overflow)
	if base != nil {
		return mergeDrawParam(*base, dp)
	}
	return dp
}
