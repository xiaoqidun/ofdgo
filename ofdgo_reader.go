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
	"context"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"os"
	"path"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/xiaoqidun/gfxgo"
)

// ambiguousLowerPath 标记归档中存在多个仅大小写不同的同名路径
const ambiguousLowerPath = "\x00"

// maxZipEntryPrealloc 限制单条目解压前按声明大小的预分配上限，防止畸形头触发内存放大
const maxZipEntryPrealloc = 8 << 20

// maxZipPooledBuf 限制分档对象池复用的单条目解压缓冲上限
const maxZipPooledBuf = 2 << 20

// defaultPageContentCacheBytes 定义页面解析结果缓存的默认总预算
const defaultPageContentCacheBytes = 32 << 20

// defaultResFileCacheBytes 定义跨Fork共享页面资源表缓存的默认总预算
const defaultResFileCacheBytes = 16 << 20

// maxPageContentCacheXMLBytes 限制允许进入缓存的单页XML最大字节数
const maxPageContentCacheXMLBytes = 4 << 20

// defaultPageRawCacheBytes 定义导出预扫头单次解压页流的默认滑动窗口内存预算
const defaultPageRawCacheBytes = 16 << 20

// maxPageRawCacheEntryBytes 限制单次解压页流缓存允许收纳的单页最大字节数
const maxPageRawCacheEntryBytes = 64 << 10

// defaultPageHeaderCacheLimit 限制页面头部共享LRU缓存的最大常驻条目数
const defaultPageHeaderCacheLimit = 4096

// errResFileNotExist 标记共享资源文件缓存加载时遇到包内缺失文件
var errResFileNotExist = errors.New("resource file not exist")

// ErrIncompleteDocument 表示渐进阅读快照尚未包含请求的页面或完整文档
var ErrIncompleteDocument = errors.New("document content is incomplete")

// ErrEntryTooLarge 表示包内单条目解压后体积超出大小限制
var ErrEntryTooLarge = errors.New("package entry exceeds size limit")

// nextReaderArchiveID 为只读ZIP阅读器分配唯一缓存标识
var nextReaderArchiveID atomic.Uint64

// zipReadBufTiers 定义池化ZIP解压缓冲的分档容量，最高2MiB
var zipReadBufTiers = [6]int{4 << 10, 16 << 10, 64 << 10, 256 << 10, 1 << 20, maxZipPooledBuf}

// zipReadBufPools 按容量分档池化短生命周期ZIP解压缓冲
var zipReadBufPools [len(zipReadBufTiers)]sync.Pool

// zipSmallCompBufPool 池化小条目单次ReadAt合并读取LFH与压缩体的临时缓冲
var zipSmallCompBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, fastZipInlineMaxCompSize+256)
		return &b
	},
}

// nopZipRelease 表示无需归还对象池的空释放回调
var nopZipRelease = func() {}

// pageHeaderScannerPool 复用页面头部零反射快扫临时缓冲
var pageHeaderScannerPool = sync.Pool{
	New: func() any {
		return &pageHeaderScanner{buf: make([]byte, 4096)}
	},
}

// Reader OFD文件阅读器
// Reader及共享它的Renderer需串行调用
type Reader struct {
	path                      string
	zip                       *zip.Reader
	fastZip                   *fastZipReader
	closer                    io.Closer
	ofd                       *OFD
	rootDir                   string
	resMap                    map[string]string
	sourceFile                os.FileInfo
	archiveID                 uint64
	memoryID                  uint64
	encArchiveID              uint64
	encArchiveSrc             *encryptedPackageSource
	runtime                   *Runtime
	pdfDestinations           *pdfDestinations
	resFileCache              map[string]*parsedRes
	resFiles                  *renderCache[string, *parsedRes]
	declaredFonts             *declaredFontsStore
	sharedFontFaces           *fontFaceStore
	sharedResourceList        *resourceListStore
	sigIndex                  *signatureIndexStore
	resourcesRead             map[string]bool
	resourceFilesByKind       map[string]map[string]string
	imageCatalog              []ImageInfo
	resourceInfoCache         []ResourceInfo
	mediaCache                map[string]MultiMedia
	fontCache                 map[string]*Font
	fontResourcesRead         bool
	fontFaces                 map[string][]*FontFace
	colorSpaceCache           map[string]*ColorSpace
	colorProfiles             map[colorProfileKey]*colorProfile
	drawParamCache            map[string]*DrawParam
	compositeGraphicUnitCache map[string]*CompositeGraphicUnit
	docColorSpaces            *resourceIndex[*ColorSpace]
	docMedias                 *resourceIndex[MultiMedia]
	docResPaths               *resourceIndex[string]
	docFonts                  *resourceIndex[*Font]
	docDrawParams             *resourceIndex[*DrawParam]
	docComposites             *resourceIndex[*CompositeGraphicUnit]
	pageHeaderCache           map[string]PageContent
	pageHeaders               *pageHeaderStore
	pageRawCache              *pageRawStore
	exportTemplates           *exportTemplateCountCache
	stampSealCache            *stampSealCache
	pageReady                 map[string]bool
	memPages                  map[string]*PageContent
	liveState                 *readerLiveStore
	liveSelf                  *Reader
	pageContents              *renderCache[pageContentKey, PageContent]
	doc                       *Document
	relatedPending            bool
	annotIndexLoaded          bool
	sigIndexLoaded            bool
	documentIndex             int
	documentRoot              string
	selectedVersion           *string
	versionInfo               *DocumentVersionInfo
	stamps                    map[string][]Stamp
	pendingStamps             map[string][]Stamp
	annots                    map[string][]Annotation
	annotationFiles           map[string][]string
	pageAnnotFiles            map[string][]string
	pageAnnotsLoaded          map[string]bool
	pageStampsLoaded          map[string]bool
	fileIndex                 map[string]uint32
	files                     map[string][]byte
	deleted                   map[string]bool
	fileNames                 map[string]bool
	encryption                *encryptionState
	encrypted                 *encryptedPackageSource
	encHold                   *encryptionHold
	maxIDCache                *archiveMaxIDCache
	docPageIDs                map[uint32]uint32
	docPageIDsDoc             *Document
	docPageIDsLen             int
	pageAnnotCanon            map[string]string
	annotCanon                map[string]string
	annotCanonLen             int
	pendingStampKeys          map[string][]string
	stampCanon                map[string]string
	stampCanonLen             int
	uncompactedFonts          bool
	forked                    bool
	compatibility             CompatibilityOptions
	archiveLower              map[string]string
	versionScopeCache         *versionScopeStore
	zipReadScratch            *zipReadBufHandle
	zipReadScratchBusy        uint32
	zipScratchRelease         func()
	zipFlate                  *gfxgo.FlateReader
}

// pageContentKey 按只读归档路径、内存覆盖内容摘要及解析模式区分缓存，不包含文档资源和区域继承
type pageContentKey struct {
	archiveID   uint64
	memOverride bool
	memDigest   [32]byte
	path        string
	textOnly    bool
	typed       bool
}

// documentPageList 仅读取文档中的页面索引，统计页数时不构建其他结构
type documentPageList struct {
	Pages Pages
}

// resLoadState 在批量加载文档资源文件期间维护归一化标识到原始键的常数时间索引
type resLoadState struct {
	colorSpaces   map[string]string
	medias        map[string]string
	resPaths      map[string]string
	fonts         map[string]string
	drawParams    map[string]string
	composites    map[string]string
	filesByKind   map[string]map[string]string
	idxColorSpace map[string][]string
	idxMedias     map[string][]string
	idxResPaths   map[string][]string
	idxFonts      map[string][]string
	idxDrawParams map[string][]string
	idxComposites map[string][]string
}

// limitedEntryReader 限制包内单条目解压字节数，超限时返回明确错误而非静默截断
type limitedEntryReader struct {
	io.ReadCloser
	name      string
	remaining int64
	limit     int64
}

// pageHeaderEntry 保存页面头部LRU缓存节点及其对应的内存源切片标识
type pageHeaderEntry struct {
	name    string
	content PageContent
	source  []byte
	prev    int
	next    int
}

// pageHeaderStore 在只读阅读器及派生视图间并发共享有界LRU页面头部缓存
type pageHeaderStore struct {
	mu    sync.Mutex
	limit int
	items map[string]pageHeaderEntry
	index map[string]int
	nodes []pageHeaderEntry
	free  []int
	head  int
	tail  int
}

// pageRawEntry 保存池化页面原始XML缓冲句柄及实际有效字节数
type pageRawEntry struct {
	handle *zipReadBufHandle
	size   int
}

// pageRawStore 在有界内存预算内缓存预扫头阶段已校验CRC32的池化原始页面XML，供导出阶段消费即归还池避免二次解压与堆分配
type pageRawStore struct {
	used  atomic.Int64
	limit int64
	mu    sync.Mutex
	items map[string]pageRawEntry
}

// exportTemplateCountCache 缓存collectExportPagesMode一趟扫头顺带统计的模板引用计数
type exportTemplateCountCache struct {
	doc      *Document
	length   int
	allPages bool
	indices  []int
	counts   map[string]int
}

// readerLiveSnapshot 保存渐进增量阅读器的不可变写时复制快照，替换指针后对所有并发Fork视图原子可见
type readerLiveSnapshot struct {
	memPages            map[string]*PageContent
	files               map[string][]byte
	deleted             map[string]bool
	fileNames           map[string]bool
	pageReady           map[string]bool
	docFonts            *resourceIndex[*Font]
	fontCache           map[string]*Font
	docMedias           *resourceIndex[MultiMedia]
	mediaCache          map[string]MultiMedia
	docResPaths         *resourceIndex[string]
	resMap              map[string]string
	docColorSpaces      *resourceIndex[*ColorSpace]
	colorSpaceCache     map[string]*ColorSpace
	docDrawParams       *resourceIndex[*DrawParam]
	drawParamCache      map[string]*DrawParam
	docComposites       *resourceIndex[*CompositeGraphicUnit]
	compositeUnitCache  map[string]*CompositeGraphicUnit
	resourceFilesByKind map[string]map[string]string
	resourcesRead       map[string]bool
	templates           []TemplatePage
	pdfDestinations     *pdfDestinations
}

// readerLiveStore 通过原子指针管理不可变增量快照，支持写时复制更新与无锁并发读取
type readerLiveStore struct {
	curr         atomic.Pointer[readerLiveSnapshot]
	overwriteRev atomic.Uint64
}

// pageHeaderScanner 复用单工作协程的解压器与缓冲区以快速解析页面头部
type pageHeaderScanner struct {
	flate *gfxgo.FlateReader
	buf   []byte
	xml   *fastXMLScanner
}

// archiveMaxIDCache 在不可变归档及其派生阅读器间并发共享已扫描的最大标识
type archiveMaxIDCache struct {
	mu        sync.RWMutex
	archiveID uint64
	encrypted *encryptedPackageSource
	ready     bool
	maxID     uint64
}

// zipReadBufHandle 封装分档池化解压缓冲及其零分配归还闭包
type zipReadBufHandle struct {
	buf     []byte
	tier    int
	inUse   atomic.Bool
	release func()
}

// fastPageSpan 记录单个页面标识与路径在打包字符串缓冲中的字节区间
type fastPageSpan struct {
	idOff  uint32
	idLen  uint32
	locOff uint32
	locLen uint32
}

// fastDocTag 保存文档快速扫描器解析出的起始标签元数据
type fastDocTag struct {
	fullName []byte
	prefix   []byte
	local    []byte
	space    string
	selfEnd  bool
	nsMark   int
	idRaw    []byte
	locRaw   []byte
	hasID    bool
	hasLoc   bool
}

// fastDocScanner 在只读UTF-8字节切片上执行Document.xml与Pages列表的零反射扫描
type fastDocScanner struct {
	ctx   context.Context
	data  []byte
	pos   int
	ns    []fastXMLNSBinding
	steps int
}

// WithDocumentIndex 设置打开OFD时默认选中的文档索引，从0开始
// 入参: index 文档索引
// 返回: ReaderOption 阅读选项
func WithDocumentIndex(index int) ReaderOption {
	return func(options *readerOptions) {
		options.documentIndex = index
		options.hasDocumentIndex = true
	}
}

// WithVersion 设置打开OFD时选中的历史版本标识，空字符串表示主文档入口
// 入参: id 版本标识
// 返回: ReaderOption 阅读选项
func WithVersion(id string) ReaderOption {
	return func(options *readerOptions) {
		value := id
		options.versionID = &value
	}
}

// mergeMapResourceOverride 按十进制等价标识批量覆盖字典中的旧资源条目
// 入参: dst 目标字典, src 新资源表, normIndex 归一化键到原始键索引
func mergeMapResourceOverride[T any](dst, src map[string]T, normIndex *map[string]string) {
	if len(src) == 0 {
		return
	}
	idx := *normIndex
	if idx == nil {
		idx = make(map[string]string, len(dst)+len(src))
		for existing := range dst {
			if key := editorResourceID(existing); key != "" {
				idx[key] = existing
			}
		}
		*normIndex = idx
	}
	for id, value := range src {
		if key := editorResourceID(id); key != "" {
			if prev, ok := idx[key]; ok && prev != id {
				delete(dst, prev)
			}
			idx[key] = id
		}
		dst[id] = value
	}
}

// mergeResourceIndexOverride 按高优先级资源表覆盖目标索引中的同名十进制条目
// 入参: dst 文档级目标索引, src 当前资源文件局部索引, normIndex 归一化键到原始键列表索引
func mergeResourceIndexOverride[T comparable](dst, src *resourceIndex[T], normIndex *map[string][]string) {
	if len(src.exact) == 0 {
		return
	}
	idx := *normIndex
	if idx == nil {
		idx = make(map[string][]string, len(dst.exact)+len(src.exact))
		for existing := range dst.exact {
			if key := editorResourceID(existing); key != "" {
				idx[key] = append(idx[key], existing)
			}
		}
		*normIndex = idx
	}
	if len(dst.exact) != 0 {
		for id := range src.exact {
			if key := editorResourceID(id); key != "" {
				if olds := idx[key]; len(olds) != 0 {
					for _, existing := range olds {
						delete(dst.exact, existing)
					}
					delete(dst.canonical, key)
					delete(dst.ambiguous, key)
					delete(idx, key)
				}
			}
		}
	}
	for id, value := range src.exact {
		dst.put(id, value)
		if key := editorResourceID(id); key != "" {
			idx[key] = append(idx[key], id)
		}
	}
}

// mergeResourceFilesByKind 按资源类别批量记录声明文件路径并覆写等价旧标识
// 入参: r 阅读器, kind 资源类别, src 资源精确表, fullPath 资源XML包内路径, state 批量加载状态
func mergeResourceFilesByKind[T any](r *Reader, kind string, src map[string]T, fullPath string, state *resLoadState) {
	if len(src) == 0 {
		return
	}
	if r.resourceFilesByKind == nil {
		r.resourceFilesByKind = make(map[string]map[string]string)
	}
	bucket := r.resourceFilesByKind[kind]
	if bucket == nil {
		bucket = make(map[string]string, len(src))
		r.resourceFilesByKind[kind] = bucket
	}
	if state.filesByKind == nil {
		state.filesByKind = make(map[string]map[string]string)
	}
	idx := state.filesByKind[kind]
	if idx == nil {
		idx = make(map[string]string, len(bucket)+len(src))
		for existing := range bucket {
			if key := editorResourceID(existing); key != "" {
				idx[key] = existing
			}
		}
		state.filesByKind[kind] = idx
	}
	for id := range src {
		if key := editorResourceID(id); key != "" {
			if prev, ok := idx[key]; ok && prev != id {
				delete(bucket, prev)
			}
			idx[key] = id
		}
		bucket[id] = fullPath
	}
}

// validPackagePath 判断规范化路径是否位于包内
// 入参: name 规范化路径
// 返回: bool 是否有效
func validPackagePath(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.HasPrefix(name, "../") && !strings.HasPrefix(name, "/") && !strings.ContainsAny(name, ":\x00")
}

// isCleanValidPackagePath 单遍零分配判断路径是否已规范化且位于包内
// 入参: name 原始路径
// 返回: bool 是否无需清理且合法
func isCleanValidPackagePath(name string) bool {
	n := len(name)
	if n == 0 || name[0] == '/' || name[n-1] == '/' {
		return false
	}
	segStart := true
	for i := 0; i < n; i++ {
		b := name[i]
		if b == '\\' || b == ':' || b == 0 {
			return false
		}
		if b == '/' {
			if segStart {
				return false
			}
			segStart = true
			continue
		}
		if segStart && b == '.' {
			if i+1 == n || name[i+1] == '/' {
				return false
			}
			if name[i+1] == '.' && (i+2 == n || name[i+2] == '/') {
				return false
			}
		}
		segStart = false
	}
	return true
}

// isZipDirEntry 零分配判断ZIP条目是否为目录，避免构造os.FileInfo接口
// 入参: f ZIP文件条目
// 返回: bool 是否为目录条目
func isZipDirEntry(f *zip.File) bool {
	if len(f.Name) > 0 && f.Name[len(f.Name)-1] == '/' {
		return true
	}
	if f.ExternalAttrs == 0 {
		return false
	}
	return f.Mode().IsDir()
}

// cleanPackagePath 清理包内文件路径
// 入参: name 文件路径
// 返回: string 清理后的文件路径
func cleanPackagePath(name string) string {
	if isCleanValidPackagePath(name) {
		return name
	}
	name = strings.ReplaceAll(name, "\\", "/")
	name = strings.TrimLeft(name, "/")
	return path.Clean(name)
}

// resolveResourcePath 解析资源文件路径
// 入参: resPath 资源文件路径, baseLoc 资源基准路径, filePath 文件路径
// 返回: string 资源文件路径
func resolveResourcePath(resPath, baseLoc, filePath string) string {
	p := strings.TrimSpace(filePath)
	if p == "" {
		return ""
	}
	p = strings.ReplaceAll(p, "\\", "/")
	if strings.HasPrefix(p, "/") {
		return cleanPackagePath(p)
	}
	res := strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(resPath), "\\", "/"), "/")
	dir := path.Dir(res)
	baseLoc = strings.ReplaceAll(strings.TrimSpace(baseLoc), "\\", "/")
	if strings.HasPrefix(baseLoc, "/") {
		dir = cleanPackagePath(baseLoc)
	} else if baseLoc != "" {
		dir = path.Join(dir, baseLoc)
	}
	return strings.TrimLeft(path.Join(dir, p), "/")
}

// decodePageContentPooled 优先使用池化pageContentArena解析只读页面内容，调用方消费完成后须调用release归还对象池
// 入参: ctx 取消Context, data 页面XML, textOnly 是否仅读取文字
// 返回: PageContent 页面内容, func() 释放回调, error 解析错误
func decodePageContentPooled(ctx context.Context, data []byte, textOnly bool) (PageContent, func(), error) {
	if fast, release, ok, err := decodePageContentFastPooled(ctx, data, textOnly); ok || err != nil {
		return fast, release, err
	}
	var content PageContent
	decoder := xml.NewDecoder(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx})
	var err error
	if textOnly {
		err = xml.NewTokenDecoder(&textPageTokens{Decoder: decoder}).Decode(&content)
	} else {
		err = decoder.Decode(&content)
	}
	return content, nopZipRelease, err
}

// decodePageContent 解析未应用页面资源和区域继承的原始内容
// 入参: ctx 取消Context, data 页面XML, textOnly 是否仅读取文字, fillTyped 是否填充Layer按类型对象切片
// 返回: PageContent 页面内容, error 解析错误
func decodePageContent(ctx context.Context, data []byte, textOnly, fillTyped bool) (PageContent, error) {
	if fast, ok, err := decodePageContentFast(ctx, data, textOnly, fillTyped); ok || err != nil {
		return fast, err
	}
	var content PageContent
	decoder := xml.NewDecoder(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx})
	var err error
	if textOnly {
		err = xml.NewTokenDecoder(&textPageTokens{Decoder: decoder}).Decode(&content)
	} else {
		err = decoder.Decode(&content)
	}
	return content, err
}

// newPageHeaderStore 创建具有指定容量上限的有界LRU页面头部缓存
// 入参: limit 最大条目数，非正数采用默认值
// 返回: *pageHeaderStore 页面头部缓存
func newPageHeaderStore(limit int) *pageHeaderStore {
	if limit <= 0 {
		limit = defaultPageHeaderCacheLimit
	}
	return &pageHeaderStore{limit: limit, head: -1, tail: -1}
}

// parsePageHeaderFast 使用池化无反射fastXMLScanner解析页面头部直至Content或Page闭合
// 入参: ctx 取消Context, data 页面原始或前导UTF-8字节
// 返回: PageContent 页面头部, bool 是否成功完成无反射解析, error 取消错误
func parsePageHeaderFast(ctx context.Context, data []byte) (PageContent, bool, error) {
	if err := ctx.Err(); err != nil {
		return PageContent{}, false, err
	}
	s := fastXMLScannerPool.Get().(*fastXMLScanner)
	content, ok, err := parsePageHeaderFastWith(ctx, s, data)
	resetHeaderFastScanner(s)
	if cap(s.scratchCodes) <= 1024 && cap(s.scratchPending) <= 1024 && cap(s.attrPool) <= 512 {
		fastXMLScannerPool.Put(s)
	}
	return content, ok, err
}

// resetHeaderFastScanner 清理头部快速扫描器引用的输入切片与临时表，防止挂留底层字节数组
// 入参: s 待清理的扫描器
func resetHeaderFastScanner(s *fastXMLScanner) {
	s.ctx = nil
	s.data = nil
	s.arena = nil
	s.localArena = graphicObjectArena{}
	clear(s.ns[:cap(s.ns)])
	s.ns = s.ns[:0]
	clear(s.attrPool[:cap(s.attrPool)])
	s.attrPool = s.attrPool[:0]
	if cap(s.textScratch) > 64<<10 {
		s.textScratch = nil
	} else {
		s.textScratch = s.textScratch[:0]
	}
	if cap(s.chunkScratch) > 64<<10 {
		s.chunkScratch = nil
	} else {
		s.chunkScratch = s.chunkScratch[:0]
	}
	s.failed = false
	s.err = nil
}

// parsePageHeaderFastWith 在复用扫描器上执行无反射页面头部解析，支持Area、Template与PageRes
// 入参: ctx 取消Context, s 复用扫描器, data 页面原始或前导UTF-8字节
// 返回: PageContent 页面头部, bool 是否成功完成解析, error 取消错误
func parsePageHeaderFastWith(ctx context.Context, s *fastXMLScanner, data []byte) (PageContent, bool, error) {
	if len(data) < 7 {
		return PageContent{}, false, nil
	}
	pos := 0
	if data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		pos = 3
	} else if data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0 {
		return PageContent{}, false, nil
	}
	s.ctx = ctx
	s.data = data
	s.pos = pos
	s.ns = s.ns[:0]
	s.attrPool = s.attrPool[:0]
	s.localArena = graphicObjectArena{}
	s.arena = &s.localArena
	s.steps = 0
	s.failed = false
	s.err = nil
	fail := func() (PageContent, bool, error) {
		if s.err != nil {
			return PageContent{}, false, s.err
		}
		if err := ctx.Err(); err != nil {
			return PageContent{}, false, err
		}
		return PageContent{}, false, nil
	}
	tag, ok := s.nextStartTag()
	if !ok || s.failed || string(tag.local) != "Page" {
		return fail()
	}
	if tag.selfEnd {
		s.popNS(tag.nsMark)
		return PageContent{}, true, nil
	}
	parentName := xml.Name{Space: tag.space, Local: string(tag.local)}
	var content PageContent
	hasArea := false
	for {
		child, ok := s.nextChildOrEnd(tag.fullName)
		if !ok {
			if s.failed {
				return fail()
			}
			s.popNS(tag.nsMark)
			return content, true, nil
		}
		if !ofdXMLChild(parentName, xml.Name{Space: child.space, Local: string(child.local)}) {
			if !s.skipElement(child) {
				return fail()
			}
			continue
		}
		switch string(child.local) {
		case "Area":
			if hasArea || !s.decodePageArea(child, &content.Area) {
				return fail()
			}
			hasArea = true
		case "Template":
			var tpl Template
			for _, a := range child.attrs {
				switch string(a.local) {
				case "TemplateID":
					v, ok := decodeXMLAttrValue(a.val)
					if !ok {
						return fail()
					}
					tpl.TemplateID = v
				case "ZOrder":
					v, ok := decodeXMLAttrValue(a.val)
					if !ok {
						return fail()
					}
					tpl.ZOrder = v
				}
			}
			if !s.skipElement(child) {
				return fail()
			}
			content.Template = append(content.Template, tpl)
		case "PageRes":
			loc, ok := s.readCharData(child)
			if !ok {
				return fail()
			}
			content.PageRes = append(content.PageRes, loc)
		case "Content":
			s.popNS(tag.nsMark)
			return content, true, nil
		default:
			if !s.skipElement(child) {
				return fail()
			}
		}
	}
}

// parsePageHeaderReaderContext 从字节流解析页面头部直到Content节点
// 入参: ctx 取消Context, input 页面字节流
// 返回: PageContent 页面头部, error 解析或取消错误
func parsePageHeaderReaderContext(ctx context.Context, input io.Reader) (PageContent, error) {
	var content PageContent
	d := xml.NewDecoder(input)
	var root xml.Name
scan:
	for {
		if err := ctx.Err(); err != nil {
			return PageContent{}, err
		}
		token, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return PageContent{}, err
		}
		if start, ok := token.(xml.StartElement); ok {
			if root.Local == "" {
				if start.Name.Local != "Page" {
					return PageContent{}, fmt.Errorf("expected Page root, got %s", start.Name.Local)
				}
				root = start.Name
				continue
			}
			if !ofdXMLChild(root, start.Name) {
				if err := d.Skip(); err != nil {
					return PageContent{}, err
				}
				continue
			}
			start = ofdXMLStart(start)
			switch start.Name.Local {
			case "Template":
				var template Template
				if err := d.DecodeElement(&template, &start); err != nil {
					return PageContent{}, err
				}
				content.Template = append(content.Template, template)
			case "Area":
				if err := d.DecodeElement(&content.Area, &start); err != nil {
					return PageContent{}, err
				}
			case "PageRes":
				var res string
				if err := d.DecodeElement(&res, &start); err != nil {
					return PageContent{}, err
				}
				content.PageRes = append(content.PageRes, res)
			case "Content":
				break scan
			default:
				if err := d.Skip(); err != nil {
					return PageContent{}, err
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return PageContent{}, err
	}
	return content, nil
}

// readHeaderPrefix 读取最多len(buf)字节的页面前导数据
// 入参: reader 输入流, buf 复用缓冲
// 返回: int 已读字节数, error 读取错误
func readHeaderPrefix(reader io.Reader, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := reader.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// isXMLSpace 判断字节是否为XML空白字符
// 入参: b 待检字节
// 返回: bool 是否为空白字符
func isXMLSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

// scanXMLTagEnd 扫描XML起始标签直至闭合右尖括号，感知属性值引号
// 入参: data XML字节, pos 标签名后起始偏移
// 返回: int 闭合后的下一偏移, bool 是否自闭合, bool 是否扫描成功
func scanXMLTagEnd(data []byte, pos int) (int, bool, bool) {
	for i := pos; i < len(data); i++ {
		switch data[i] {
		case '"', '\'':
			quote := data[i]
			i++
			for i < len(data) && data[i] != quote {
				if data[i] == '<' {
					return 0, false, false
				}
				i++
			}
			if i >= len(data) {
				return 0, false, false
			}
		case '<':
			return 0, false, false
		case '>':
			return i + 1, i > pos && data[i-1] == '/', true
		}
	}
	return 0, false, false
}

// sameByteSlice 判断两个字节切片是否引用同一段内存和长度，用于识别内存文件覆盖
// 入参: a 原切片, b 当前切片
// 返回: bool 是否同源同长
func sameByteSlice(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return (a == nil) == (b == nil)
	}
	return &a[0] == &b[0]
}

// resPathFast 对常见规范相对路径快速拼接，特殊路径回退至完整ResPath
// 入参: r 阅读器, rootDir 已清理文档根目录, baseLoc 页面相对路径
// 返回: string 规范化包内路径
func resPathFast(r *Reader, rootDir, baseLoc string) string {
	if rootDir != "" && baseLoc != "" && baseLoc[0] != '/' && baseLoc[0] != '.' && baseLoc[0] > ' ' && baseLoc[len(baseLoc)-1] > ' ' && !strings.Contains(baseLoc, "\\") && !strings.Contains(baseLoc, "..") && !strings.Contains(baseLoc, "//") {
		if rootDir == "." {
			return baseLoc
		}
		return rootDir + "/" + baseLoc
	}
	return r.ResPath(baseLoc)
}

// cloneDocVersions 深拷贝文档版本列表
// 入参: versions 原版本列表指针
// 返回: *DocVersions 独立副本
func cloneDocVersions(versions *DocVersions) *DocVersions {
	if versions == nil {
		return nil
	}
	return &DocVersions{Version: slices.Clone(versions.Version)}
}

// cloneDocInfo 深拷贝文档元数据，隔离关键词与自定义数据切片
// 入参: info 原文档元数据
// 返回: *DocInfo 独立副本
func cloneDocInfo(info *DocInfo) *DocInfo {
	if info == nil {
		return nil
	}
	copied := *info
	copied.Keywords = slices.Clone(info.Keywords)
	if info.CustomDatas != nil {
		copied.CustomDatas = &CustomDatas{CustomData: slices.Clone(info.CustomDatas.CustomData)}
	}
	return &copied
}

// cloneAction 深拷贝单个文档动作及其所有指针和切片字段
// 入参: action 原动作
// 返回: Action 独立副本
func cloneAction(action Action) Action {
	copied := Action{Event: action.Event}
	if action.Region != nil {
		areas := make([]RegionArea, len(action.Region.Area))
		for i, area := range action.Region.Area {
			areas[i] = RegionArea{Start: area.Start, Command: slices.Clone(area.Command)}
		}
		copied.Region = &Region{Area: areas}
	}
	if action.Goto != nil {
		gotoCopy := &Goto{}
		if action.Goto.Dest != nil {
			dest := action.Goto.Dest.effective()
			gotoCopy.Dest = &dest
		}
		if action.Goto.Bookmark != nil {
			bookmark := *action.Goto.Bookmark
			gotoCopy.Bookmark = &bookmark
		}
		copied.Goto = gotoCopy
	}
	if action.URI != nil {
		uri := *action.URI
		copied.URI = &uri
	}
	if action.GotoA != nil {
		gotoA := GotoA{AttachID: action.GotoA.AttachID}
		if action.GotoA.NewWindow != nil {
			v := *action.GotoA.NewWindow
			gotoA.NewWindow = &v
		}
		copied.GotoA = &gotoA
	}
	if action.Sound != nil {
		sound := *action.Sound
		if action.Sound.Volume != nil {
			v := *action.Sound.Volume
			sound.Volume = &v
		}
		copied.Sound = &sound
	}
	if action.Movie != nil {
		movie := *action.Movie
		copied.Movie = &movie
	}
	return copied
}

// cloneActions 深拷贝动作切片
// 入参: actions 原动作列表
// 返回: []Action 独立副本
func cloneActions(actions []Action) []Action {
	if actions == nil {
		return nil
	}
	result := make([]Action, len(actions))
	for i, action := range actions {
		result[i] = cloneAction(action)
	}
	return result
}

// cloneOutlines 递归深拷贝文档大纲切片及其动作列表
// 入参: outlines 原大纲列表
// 返回: []OutlineElem 独立副本
func cloneOutlines(outlines []OutlineElem) []OutlineElem {
	if outlines == nil {
		return nil
	}
	result := make([]OutlineElem, len(outlines))
	for i, elem := range outlines {
		result[i] = OutlineElem{
			Title:       elem.Title,
			Count:       elem.Count,
			Expanded:    elem.Expanded,
			Actions:     cloneActions(elem.Actions),
			OutlineElem: cloneOutlines(elem.OutlineElem),
		}
	}
	return result
}

// cloneBookmarks 深拷贝书签切片及其跳转目标指针字段
// 入参: bookmarks 原书签列表
// 返回: []Bookmark 独立副本
func cloneBookmarks(bookmarks []Bookmark) []Bookmark {
	if bookmarks == nil {
		return nil
	}
	result := make([]Bookmark, len(bookmarks))
	for i, bookmark := range bookmarks {
		result[i] = Bookmark{Name: bookmark.Name, Dest: bookmark.Dest.effective()}
	}
	return result
}

// cloneExtensions 深拷贝扩展项切片及其属性、扩展数据与节点属性切片
// 入参: extensions 原扩展项列表
// 返回: []Extension 独立副本
func cloneExtensions(extensions []Extension) []Extension {
	if extensions == nil {
		return nil
	}
	result := make([]Extension, len(extensions))
	for i, ext := range extensions {
		ext.Property = slices.Clone(ext.Property)
		ext.ExtendData = slices.Clone(ext.ExtendData)
		ext.order = slices.Clone(ext.order)
		if ext.Data != nil {
			data := make([]ExtensionData, len(ext.Data))
			for j, item := range ext.Data {
				item.Attr = slices.Clone(item.Attr)
				item.namespaces = slices.Clone(item.namespaces)
				data[j] = item
			}
			ext.Data = data
		}
		result[i] = ext
	}
	return result
}

// cloneDocument 深拷贝文档结构，保留权限声明标记并隔离全部切片与指针字段
// 入参: doc 原文档结构
// 返回: *Document 独立副本
func cloneDocument(doc *Document) *Document {
	if doc == nil {
		return nil
	}
	copied := *doc
	copied.CommonData.PublicRes = slices.Clone(doc.CommonData.PublicRes)
	copied.CommonData.DocumentRes = slices.Clone(doc.CommonData.DocumentRes)
	copied.CommonData.TemplatePage = slices.Clone(doc.CommonData.TemplatePage)
	copied.Pages.Page = slices.Clone(doc.Pages.Page)
	copied.Outlines.OutlineElem = cloneOutlines(doc.Outlines.OutlineElem)
	copied.Permissions = *clonePermissions(&doc.Permissions)
	copied.Actions = cloneActions(doc.Actions)
	copied.VPreferences = cloneVPreferences(doc.VPreferences)
	copied.Bookmarks.Bookmark = cloneBookmarks(doc.Bookmarks.Bookmark)
	if doc.Attachments.Attachment != nil {
		attachments := make([]Attachment, len(doc.Attachments.Attachment))
		for i, attachment := range doc.Attachments.Attachment {
			attachment.Size = cloneFloat64Ptr(attachment.Size)
			attachments[i] = attachment
		}
		copied.Attachments.Attachment = attachments
	}
	copied.CustomTags.CustomTag = slices.Clone(doc.CustomTags.CustomTag)
	copied.Extensions.Extension = cloneExtensions(doc.Extensions.Extension)
	return &copied
}

// estimateParsedResCost 估算单个已解析资源表在有界共享缓存中的内存成本
// 入参: parsed 已解析资源表
// 返回: int 估算字节数
func estimateParsedResCost(parsed *parsedRes) int {
	if parsed == nil {
		return 128
	}
	count := len(parsed.colorSpaces.exact) + len(parsed.medias.exact) + len(parsed.fonts.exact) + len(parsed.drawParams.exact) + len(parsed.composites.exact)
	return max(512, 256+count*256)
}

// recordLowerPath 登记归档条目的小写路径映射，同小写键出现不同路径时标记歧义
// 入参: lower 小写路径映射表, name 规范化条目路径
func recordLowerPath(lower map[string]string, name string) {
	key := strings.ToLower(name)
	if existing, ok := lower[key]; !ok {
		lower[key] = name
	} else if existing != name {
		lower[key] = ambiguousLowerPath
	}
}

// zipReadBufTier 返回可容纳指定字节数的最小缓冲池档位，超出2MiB上限时返回-1
// 入参: need 所需字节数
// 返回: int 档位索引，超限时为-1
func zipReadBufTier(need int) int {
	for i, capSize := range zipReadBufTiers {
		if need <= capSize {
			return i
		}
	}
	return -1
}

// acquireZipReadBuf 从分档对象池借用解压缓冲句柄，超限时返回nil
// 入参: need 所需最小容量
// 返回: *zipReadBufHandle 池化缓冲句柄
func acquireZipReadBuf(need int) *zipReadBufHandle {
	tier := zipReadBufTier(need)
	if tier < 0 {
		return nil
	}
	if v := zipReadBufPools[tier].Get(); v != nil {
		h := v.(*zipReadBufHandle)
		h.inUse.Store(true)
		return h
	}
	h := &zipReadBufHandle{buf: make([]byte, zipReadBufTiers[tier]), tier: tier}
	h.inUse.Store(true)
	h.release = h.put
	return h
}

// readFastZipContext 复用池化解压器读取自研只读ZIP条目，严格校验CRC32、长度与entryLimit
// 入参: ctx 取消Context, fz 只读ZIP索引器, idx 条目下标, name 条目路径, limit 最大解压字节上限
// 返回: []byte 解压后的完整字节, error 读取、校验、超限或取消错误
func readFastZipContext(ctx context.Context, fz *fastZipReader, idx int, name string, limit int64) ([]byte, error) {
	data, _, err := readFastZipInternal(ctx, fz, idx, name, limit, false)
	return data, err
}

// readFastZipPooledWithScratchContext 优先复用调用方独占池化缓冲与解压器读取只读ZIP条目，并发或超限时回退全局分档池
// 入参: ctx 取消Context, fz 只读ZIP索引器, idx 条目下标, name 条目路径, limit 最大解压字节上限, scratch 独占缓冲指针, busy 原子占用标志指针, releaseFn 释放函数指针, flate 独占Flate解压器指针
// 返回: []byte 只读解压字节, func() 缓冲归还回调, error 读取、校验、超限或取消错误
func readFastZipPooledWithScratchContext(ctx context.Context, fz *fastZipReader, idx int, name string, limit int64, scratch **zipReadBufHandle, busy *uint32, releaseFn *func(), flate **gfxgo.FlateReader) ([]byte, func(), error) {
	if scratch == nil || busy == nil || !atomic.CompareAndSwapUint32(busy, 0, 1) {
		return readFastZipInternal(ctx, fz, idx, name, limit, true)
	}
	keepBusy := false
	defer func() {
		if !keepBusy {
			atomic.StoreUint32(busy, 0)
		}
	}()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, nopZipRelease, err
		}
	}
	ent := fz.entry(idx)
	method := ent.method
	compSize := ent.compSize
	uncompSize := ent.uncompSize
	wantCRC := ent.crc32
	ensureScratch := func(need int) []byte {
		if *scratch != nil && cap((*scratch).buf) >= need {
			return (*scratch).buf[:cap((*scratch).buf)]
		}
		next := acquireZipReadBuf(need)
		if next == nil {
			return nil
		}
		if *scratch != nil {
			(*scratch).put()
		}
		*scratch = next
		return next.buf[:cap(next.buf)]
	}
	getRelease := func() func() {
		if releaseFn != nil {
			if *releaseFn == nil {
				*releaseFn = func() {
					atomic.StoreUint32(busy, 0)
				}
			}
			return *releaseFn
		}
		return func() {
			atomic.StoreUint32(busy, 0)
		}
	}
	if method == zip.Store {
		if compSize == uncompSize && uncompSize <= maxZipEntryPrealloc && (limit <= 0 || uncompSize <= uint64(limit)) {
			size := int(uncompSize)
			if size == 0 {
				if _, err := fz.dataOffset(idx); err != nil {
					return nil, nopZipRelease, err
				}
				if crc32.ChecksumIEEE(nil) != wantCRC {
					return nil, nopZipRelease, zip.ErrChecksum
				}
				return nil, nopZipRelease, nil
			}
			if size > maxZipPooledBuf {
				return readFastZipInternal(ctx, fz, idx, name, limit, true)
			}
			buf := ensureScratch(size)
			out := buf[:size]
			if size <= fastZipInlineMaxCompSize {
				bp := acquireZipSmallCompBuf()
				raw, compBuf, ok, rerr := fz.readSmallEntryRaw(idx, *bp)
				*bp = compBuf
				if rerr != nil {
					releaseZipSmallCompBuf(bp)
					return nil, nopZipRelease, rerr
				}
				if ok {
					copy(out, raw)
					releaseZipSmallCompBuf(bp)
				} else {
					releaseZipSmallCompBuf(bp)
					if err := readFastZipStoreFull(ctx, fz, idx, out); err != nil {
						return nil, nopZipRelease, err
					}
				}
			} else if err := readFastZipStoreFull(ctx, fz, idx, out); err != nil {
				return nil, nopZipRelease, err
			}
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					return nil, nopZipRelease, err
				}
			}
			if crc32.ChecksumIEEE(out) != wantCRC {
				return nil, nopZipRelease, zip.ErrChecksum
			}
			keepBusy = true
			return out, getRelease(), nil
		}
		raw, err := fz.openRaw(idx)
		if err != nil {
			return nil, nopZipRelease, err
		}
		return readStreamBoundedCore(ctx, raw, uncompSize, wantCRC, name, limit, true)
	}
	if method != zip.Deflate {
		return nil, nopZipRelease, zip.ErrAlgorithm
	}
	if method == zip.Deflate && compSize <= fastZipInlineMaxCompSize && (uncompSize <= maxZipEntryPrealloc || (limit > 0 && limit <= maxZipEntryPrealloc)) {
		bp := acquireZipSmallCompBuf()
		rawComp, compBuf, ok, rerr := fz.readSmallEntryRaw(idx, *bp)
		*bp = compBuf
		if rerr != nil {
			releaseZipSmallCompBuf(bp)
			return nil, nopZipRelease, rerr
		}
		if ok {
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					releaseZipSmallCompBuf(bp)
					return nil, nopZipRelease, err
				}
			}
			prealloc := 512
			if uncompSize > 0 {
				est := uncompSize
				if limit > 0 && est > uint64(limit) {
					est = uint64(limit)
				}
				if est > maxZipEntryPrealloc {
					est = maxZipEntryPrealloc
				}
				prealloc = int(est)
			}
			var base []byte
			usingScratch := prealloc <= maxZipPooledBuf
			if usingScratch {
				base = ensureScratch(prealloc)
			} else {
				base = make([]byte, prealloc)
			}
			out, derr := decompressFastZipSmall(base[:0], rawComp, uncompSize, wantCRC, name, limit)
			releaseZipSmallCompBuf(bp)
			if derr != nil {
				return nil, nopZipRelease, derr
			}
			if len(out) == 0 {
				return []byte{}, nopZipRelease, nil
			}
			if usingScratch && len(base) > 0 && &out[0] == &base[0] {
				keepBusy = true
				return out, getRelease(), nil
			}
			return out, nopZipRelease, nil
		}
		releaseZipSmallCompBuf(bp)
	}
	raw, err := fz.openRaw(idx)
	if err != nil {
		return nil, nopZipRelease, err
	}
	var fr *gfxgo.FlateReader
	if flate != nil {
		if *flate == nil {
			*flate = gfxgo.AcquireFlateReader(raw)
		} else {
			_ = (*flate).Reset(raw, nil)
		}
		fr = *flate
	} else {
		fr = gfxgo.AcquireFlateReader(raw)
		defer gfxgo.ReleaseFlateReader(fr)
	}
	prealloc := 512
	if uncompSize > 0 {
		est := uncompSize
		if limit > 0 && est > uint64(limit) {
			est = uint64(limit)
		}
		if est > maxZipEntryPrealloc {
			est = maxZipEntryPrealloc
		}
		prealloc = int(est)
	}
	if prealloc > maxZipPooledBuf {
		return readStreamBoundedCore(ctx, fr, uncompSize, wantCRC, name, limit, true)
	}
	usingScratch := true
	out := ensureScratch(prealloc)[:0]
	var sum uint32
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, nopZipRelease, err
			}
		}
		if len(out) == cap(out) {
			if uncompSize > 0 && uint64(len(out)) == uncompSize {
				var probe [1]byte
				pn, perr := fr.Read(probe[:])
				if pn == 0 && perr == io.EOF {
					break
				}
				if pn > 0 {
					if limit > 0 && int64(len(out))+int64(pn) > limit {
						return nil, nopZipRelease, fmt.Errorf("package entry %s (%d bytes): %w", name, limit, ErrEntryTooLarge)
					}
					return nil, nopZipRelease, zip.ErrChecksum
				}
				if perr != nil {
					return nil, nopZipRelease, perr
				}
				continue
			}
			nextCap := cap(out) * 2
			if nextCap < 4096 {
				nextCap = 4096
			}
			if limit > 0 && int64(nextCap)-1 > limit {
				nextCap = int(limit) + 1
			}
			if usingScratch && nextCap <= maxZipPooledBuf {
				next := acquireZipReadBuf(nextCap)
				grown := next.buf[:len(out)]
				copy(grown, out)
				if *scratch != nil {
					(*scratch).put()
				}
				*scratch = next
				out = grown
			} else {
				grown := make([]byte, len(out), nextCap)
				copy(grown, out)
				usingScratch = false
				out = grown
			}
		}
		readEnd := cap(out)
		if readEnd-len(out) > 256<<10 {
			readEnd = len(out) + 256<<10
		}
		if limit > 0 {
			if rem := limit - int64(len(out)); rem < int64(readEnd-len(out)) {
				readEnd = len(out) + int(rem) + 1
			}
		}
		n, readErr := fr.Read(out[len(out):readEnd])
		if n > 0 {
			chunk := out[len(out) : len(out)+n]
			sum = crc32.Update(sum, crc32.IEEETable, chunk)
			out = out[:len(out)+n]
			if limit > 0 && int64(len(out)) > limit {
				return nil, nopZipRelease, fmt.Errorf("package entry %s (%d bytes): %w", name, limit, ErrEntryTooLarge)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, nopZipRelease, readErr
		}
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, nopZipRelease, err
		}
	}
	if uint64(len(out)) != uncompSize || sum != wantCRC {
		return nil, nopZipRelease, zip.ErrChecksum
	}
	if !usingScratch {
		return out, nopZipRelease, nil
	}
	keepBusy = true
	return out, getRelease(), nil
}

// acquireZipSmallCompBuf 从对象池借用小条目合并读取缓冲
// 返回: *[]byte 临时读取缓冲指针
func acquireZipSmallCompBuf() *[]byte {
	return zipSmallCompBufPool.Get().(*[]byte)
}

// releaseZipSmallCompBuf 将合理容量的小条目读取缓冲归还对象池
// 入参: bp 临时读取缓冲指针
func releaseZipSmallCompBuf(bp *[]byte) {
	if bp == nil {
		return
	}
	if cap(*bp) <= 256<<10 {
		*bp = (*bp)[:0]
		zipSmallCompBufPool.Put(bp)
	}
}

// decompressFastZipSmall 使用有界切片快路解压已读入内存的小Deflate条目并校验长度与CRC32
// 入参: dst 目标前缀缓冲, rawComp 原始压缩体, uncompSize 预期解压长度, wantCRC 预期CRC32, name 条目路径, limit 最大解压字节上限
// 返回: []byte 解压结果切片, error 超限、校验或格式错误
func decompressFastZipSmall(dst, rawComp []byte, uncompSize uint64, wantCRC uint32, name string, limit int64) ([]byte, error) {
	var maxOut int64
	limitIsSizeCap := false
	if uncompSize > 0 {
		if limit > 0 && uncompSize >= uint64(limit) {
			maxOut = limit
			limitIsSizeCap = true
		} else {
			maxOut = int64(uncompSize)
		}
	} else if limit > 0 {
		maxOut = limit
		limitIsSizeCap = true
	} else {
		maxOut = 1
	}
	out, err := gfxgo.DecompressFlateLimit(dst, rawComp, maxOut)
	if err != nil {
		if errors.Is(err, gfxgo.ErrLimit) {
			if limitIsSizeCap {
				return nil, fmt.Errorf("package entry %s (%d bytes): %w", name, limit, ErrEntryTooLarge)
			}
			return nil, zip.ErrChecksum
		}
		return nil, err
	}
	if uint64(len(out)) != uncompSize || crc32.ChecksumIEEE(out) != wantCRC {
		return nil, zip.ErrChecksum
	}
	return out, nil
}

// readFastZipInternal 统一读取自研只读ZIP的Store与Deflate条目，按需复用分档池化缓冲
// 入参: ctx 取消Context, fz 只读ZIP索引器, idx 条目下标, name 条目路径, limit 最大解压字节上限, pooled 是否启用池化缓冲
// 返回: []byte 解压字节, func() 归还回调, error 读取、校验、超限或取消错误
func readFastZipInternal(ctx context.Context, fz *fastZipReader, idx int, name string, limit int64, pooled bool) ([]byte, func(), error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, nopZipRelease, err
		}
	}
	ent := fz.entry(idx)
	method := ent.method
	compSize := ent.compSize
	uncompSize := ent.uncompSize
	wantCRC := ent.crc32
	if method == zip.Store {
		if compSize == uncompSize && uncompSize <= maxZipEntryPrealloc && (limit <= 0 || uncompSize <= uint64(limit)) {
			size := int(uncompSize)
			var handle *zipReadBufHandle
			var out []byte
			if pooled && size > 0 && size <= maxZipPooledBuf {
				handle = acquireZipReadBuf(size)
				out = handle.buf[:size]
			} else {
				out = make([]byte, size)
			}
			if size == 0 {
				if _, err := fz.dataOffset(idx); err != nil {
					if handle != nil {
						handle.put()
					}
					return nil, nopZipRelease, err
				}
			} else if size <= fastZipInlineMaxCompSize {
				bp := acquireZipSmallCompBuf()
				raw, compBuf, ok, rerr := fz.readSmallEntryRaw(idx, *bp)
				*bp = compBuf
				if rerr != nil {
					releaseZipSmallCompBuf(bp)
					if handle != nil {
						handle.put()
					}
					return nil, nopZipRelease, rerr
				}
				if ok {
					copy(out, raw)
					releaseZipSmallCompBuf(bp)
				} else {
					releaseZipSmallCompBuf(bp)
					if err := readFastZipStoreFull(ctx, fz, idx, out); err != nil {
						if handle != nil {
							handle.put()
						}
						return nil, nopZipRelease, err
					}
				}
			} else if err := readFastZipStoreFull(ctx, fz, idx, out); err != nil {
				if handle != nil {
					handle.put()
				}
				return nil, nopZipRelease, err
			}
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					if handle != nil {
						handle.put()
					}
					return nil, nopZipRelease, err
				}
			}
			if crc32.ChecksumIEEE(out) != wantCRC {
				if handle != nil {
					handle.put()
				}
				return nil, nopZipRelease, zip.ErrChecksum
			}
			if handle != nil {
				return out, handle.release, nil
			}
			return out, nopZipRelease, nil
		}
		raw, err := fz.openRaw(idx)
		if err != nil {
			return nil, nopZipRelease, err
		}
		return readStreamBoundedCore(ctx, raw, uncompSize, wantCRC, name, limit, pooled)
	}
	if method != zip.Deflate {
		return nil, nopZipRelease, zip.ErrAlgorithm
	}
	if method == zip.Deflate && compSize <= fastZipInlineMaxCompSize && (uncompSize <= maxZipEntryPrealloc || (limit > 0 && limit <= maxZipEntryPrealloc)) {
		bp := acquireZipSmallCompBuf()
		rawComp, compBuf, ok, rerr := fz.readSmallEntryRaw(idx, *bp)
		*bp = compBuf
		if rerr != nil {
			releaseZipSmallCompBuf(bp)
			return nil, nopZipRelease, rerr
		}
		if ok {
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					releaseZipSmallCompBuf(bp)
					return nil, nopZipRelease, err
				}
			}
			prealloc := 512
			if uncompSize > 0 {
				est := uncompSize
				if limit > 0 && est > uint64(limit) {
					est = uint64(limit)
				}
				if est > maxZipEntryPrealloc {
					est = maxZipEntryPrealloc
				}
				prealloc = int(est)
			}
			var handle *zipReadBufHandle
			var base []byte
			if pooled && prealloc <= maxZipPooledBuf {
				handle = acquireZipReadBuf(prealloc)
				base = handle.buf
			} else {
				base = make([]byte, prealloc)
			}
			out, derr := decompressFastZipSmall(base[:0], rawComp, uncompSize, wantCRC, name, limit)
			releaseZipSmallCompBuf(bp)
			if derr != nil {
				if handle != nil {
					handle.put()
				}
				return nil, nopZipRelease, derr
			}
			if len(out) == 0 {
				if handle != nil {
					handle.put()
				}
				return []byte{}, nopZipRelease, nil
			}
			if handle != nil {
				if len(base) > 0 && &out[0] == &base[0] {
					return out, handle.release, nil
				}
				handle.put()
			}
			return out, nopZipRelease, nil
		}
		releaseZipSmallCompBuf(bp)
	}
	raw, err := fz.openRaw(idx)
	if err != nil {
		return nil, nopZipRelease, err
	}
	fr := gfxgo.AcquireFlateReader(raw)
	defer gfxgo.ReleaseFlateReader(fr)
	return readStreamBoundedCore(ctx, fr, uncompSize, wantCRC, name, limit, pooled)
}

// readFastZipStoreFull 直接按偏移分块读取Store条目完整内容，跳过SectionReader分配
// 入参: ctx 取消Context, fz 只读ZIP索引器, idx 条目下标, dst 目标缓冲
// 返回: error 读取或取消错误
func readFastZipStoreFull(ctx context.Context, fz *fastZipReader, idx int, dst []byte) error {
	size := len(dst)
	for off := 0; off < size; {
		if ctx != nil && off > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		end := min(off+256<<10, size)
		for pos := off; pos < end; {
			n, err := fz.readCompressedAt(idx, dst[pos:end], int64(pos))
			pos += n
			if pos == end {
				break
			}
			if err != nil {
				if err == io.EOF {
					return io.ErrUnexpectedEOF
				}
				return err
			}
			if n == 0 {
				return io.ErrUnexpectedEOF
			}
		}
		off = end
	}
	return nil
}

// readStreamBoundedCore 按有界预分配或分档池化缓冲读取数据流并校验长度与CRC32
// 入参: ctx 取消Context, src 数据流, uncompSize 预期解压长度, wantCRC 预期CRC32, name 条目路径, limit 最大解压字节上限, pooled 是否启用池化缓冲
// 返回: []byte 解压字节, func() 归还回调, error 读取、校验、超限或取消错误
func readStreamBoundedCore(ctx context.Context, src io.Reader, uncompSize uint64, wantCRC uint32, name string, limit int64, pooled bool) ([]byte, func(), error) {
	prealloc := 512
	if uncompSize > 0 {
		est := uncompSize
		if limit > 0 && est > uint64(limit) {
			est = uint64(limit)
		}
		if est > maxZipEntryPrealloc {
			est = maxZipEntryPrealloc
		}
		prealloc = int(est)
	}
	var handle *zipReadBufHandle
	var out []byte
	if pooled && prealloc <= maxZipPooledBuf {
		handle = acquireZipReadBuf(prealloc)
		out = handle.buf[:0]
	} else {
		out = make([]byte, 0, prealloc)
	}
	var sum uint32
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				if handle != nil {
					handle.put()
				}
				return nil, nopZipRelease, err
			}
		}
		if len(out) == cap(out) {
			if uncompSize > 0 && uint64(len(out)) == uncompSize {
				var probe [1]byte
				pn, perr := src.Read(probe[:])
				if pn == 0 && perr == io.EOF {
					break
				}
				if pn > 0 {
					if limit > 0 && int64(len(out))+int64(pn) > limit {
						if handle != nil {
							handle.put()
						}
						return nil, nopZipRelease, fmt.Errorf("package entry %s (%d bytes): %w", name, limit, ErrEntryTooLarge)
					}
					if handle != nil {
						handle.put()
					}
					return nil, nopZipRelease, zip.ErrChecksum
				}
				if perr != nil {
					if handle != nil {
						handle.put()
					}
					return nil, nopZipRelease, perr
				}
				continue
			}
			nextCap := cap(out) * 2
			if nextCap < 4096 {
				nextCap = 4096
			}
			if limit > 0 && int64(nextCap)-1 > limit {
				nextCap = int(limit) + 1
			}
			var nextHandle *zipReadBufHandle
			var grown []byte
			if pooled && nextCap <= maxZipPooledBuf {
				nextHandle = acquireZipReadBuf(nextCap)
				grown = nextHandle.buf[:len(out)]
			} else {
				grown = make([]byte, len(out), nextCap)
			}
			copy(grown, out)
			if handle != nil {
				handle.put()
			}
			handle = nextHandle
			out = grown
		}
		readEnd := cap(out)
		if readEnd-len(out) > 256<<10 {
			readEnd = len(out) + 256<<10
		}
		if limit > 0 {
			if rem := limit - int64(len(out)); rem < int64(readEnd-len(out)) {
				readEnd = len(out) + int(rem) + 1
			}
		}
		n, readErr := src.Read(out[len(out):readEnd])
		if n > 0 {
			chunk := out[len(out) : len(out)+n]
			sum = crc32.Update(sum, crc32.IEEETable, chunk)
			out = out[:len(out)+n]
			if limit > 0 && int64(len(out)) > limit {
				if handle != nil {
					handle.put()
				}
				return nil, nopZipRelease, fmt.Errorf("package entry %s (%d bytes): %w", name, limit, ErrEntryTooLarge)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			if handle != nil {
				handle.put()
			}
			return nil, nopZipRelease, readErr
		}
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			if handle != nil {
				handle.put()
			}
			return nil, nopZipRelease, err
		}
	}
	if uint64(len(out)) != uncompSize || sum != wantCRC {
		if handle != nil {
			handle.put()
		}
		return nil, nopZipRelease, zip.ErrChecksum
	}
	if handle != nil {
		return out, handle.release, nil
	}
	return out, nopZipRelease, nil
}

// readZipFileContext 复用池化解压器与有界预分配读取ZIP条目，严格校验CRC32、长度与entryLimit
// 入参: ctx 取消Context, zf ZIP条目, name 条目路径, limit 最大解压字节上限
// 返回: []byte 解压后的完整字节, error 读取、校验、超限或取消错误
func readZipFileContext(ctx context.Context, zf *zip.File, name string, limit int64) ([]byte, error) {
	data, _, err := readZipFileInternal(ctx, zf, name, limit, false)
	return data, err
}

// readZipFilePooledWithScratchContext 优先复用调用方独占池化缓冲与解压器读取只读ZIP条目，重入、并发或超限时回退全局分档池
// 入参: ctx 取消Context, zf ZIP条目, name 条目路径, limit 最大解压字节上限, scratch 独占池化缓冲句柄指针, busy 原子占用标志指针, releaseFn 预绑定释放函数指针, flate 独占Flate解压器指针
// 返回: []byte 只读解压字节, func() 缓冲归还回调, error 读取、校验、超限或取消错误
func readZipFilePooledWithScratchContext(ctx context.Context, zf *zip.File, name string, limit int64, scratch **zipReadBufHandle, busy *uint32, releaseFn *func(), flate **gfxgo.FlateReader) ([]byte, func(), error) {
	if scratch == nil || busy == nil || !atomic.CompareAndSwapUint32(busy, 0, 1) {
		return readZipFileInternal(ctx, zf, name, limit, true)
	}
	keepBusy := false
	defer func() {
		if !keepBusy {
			atomic.StoreUint32(busy, 0)
		}
	}()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, nopZipRelease, err
		}
	}
	raw, err := zf.OpenRaw()
	if err != nil {
		return nil, nopZipRelease, err
	}
	ensureScratch := func(need int) []byte {
		if *scratch != nil && cap((*scratch).buf) >= need {
			return (*scratch).buf[:cap((*scratch).buf)]
		}
		next := acquireZipReadBuf(need)
		if next == nil {
			return nil
		}
		if *scratch != nil {
			(*scratch).put()
		}
		*scratch = next
		return next.buf[:cap(next.buf)]
	}
	getRelease := func() func() {
		if releaseFn != nil {
			if *releaseFn == nil {
				*releaseFn = func() {
					atomic.StoreUint32(busy, 0)
				}
			}
			return *releaseFn
		}
		return func() {
			atomic.StoreUint32(busy, 0)
		}
	}
	if zf.Method == zip.Store {
		if zf.CompressedSize64 == zf.UncompressedSize64 && zf.UncompressedSize64 <= maxZipEntryPrealloc && (limit <= 0 || zf.UncompressedSize64 <= uint64(limit)) {
			size := int(zf.UncompressedSize64)
			if size == 0 {
				if crc32.ChecksumIEEE(nil) != zf.CRC32 {
					return nil, nopZipRelease, zip.ErrChecksum
				}
				return nil, nopZipRelease, nil
			}
			if size > maxZipPooledBuf {
				return readZipFileInternal(ctx, zf, name, limit, true)
			}
			buf := ensureScratch(size)
			out := buf[:size]
			if size <= 256<<10 {
				if _, err := io.ReadFull(raw, out); err != nil {
					return nil, nopZipRelease, err
				}
			} else {
				for off := 0; off < size; {
					if ctx != nil {
						if err := ctx.Err(); err != nil {
							return nil, nopZipRelease, err
						}
					}
					end := min(off+256<<10, size)
					if _, err := io.ReadFull(raw, out[off:end]); err != nil {
						return nil, nopZipRelease, err
					}
					off = end
				}
			}
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					return nil, nopZipRelease, err
				}
			}
			if crc32.ChecksumIEEE(out) != zf.CRC32 {
				return nil, nopZipRelease, zip.ErrChecksum
			}
			keepBusy = true
			return out, getRelease(), nil
		}
		return readZipStreamBoundedInternal(ctx, raw, zf, name, limit, true)
	}
	var fr *gfxgo.FlateReader
	if flate != nil {
		if *flate == nil {
			*flate = gfxgo.AcquireFlateReader(raw)
		} else {
			_ = (*flate).Reset(raw, nil)
		}
		fr = *flate
	} else {
		fr = gfxgo.AcquireFlateReader(raw)
		defer gfxgo.ReleaseFlateReader(fr)
	}
	prealloc := 512
	if zf.UncompressedSize64 > 0 {
		est := zf.UncompressedSize64
		if limit > 0 && est > uint64(limit) {
			est = uint64(limit)
		}
		if est > maxZipEntryPrealloc {
			est = maxZipEntryPrealloc
		}
		prealloc = int(est)
	}
	if prealloc > maxZipPooledBuf {
		return readZipStreamBoundedInternal(ctx, fr, zf, name, limit, true)
	}
	usingScratch := true
	out := ensureScratch(prealloc)[:0]
	var sum uint32
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, nopZipRelease, err
			}
		}
		if len(out) == cap(out) {
			if zf.UncompressedSize64 > 0 && uint64(len(out)) == zf.UncompressedSize64 {
				var probe [1]byte
				pn, perr := fr.Read(probe[:])
				if pn == 0 && perr == io.EOF {
					break
				}
				if pn > 0 {
					if limit > 0 && int64(len(out))+int64(pn) > limit {
						return nil, nopZipRelease, fmt.Errorf("package entry %s (%d bytes): %w", name, limit, ErrEntryTooLarge)
					}
					return nil, nopZipRelease, zip.ErrChecksum
				}
				if perr != nil {
					return nil, nopZipRelease, perr
				}
				continue
			}
			nextCap := cap(out) * 2
			if nextCap < 4096 {
				nextCap = 4096
			}
			if limit > 0 && int64(nextCap)-1 > limit {
				nextCap = int(limit) + 1
			}
			if usingScratch && nextCap <= maxZipPooledBuf {
				next := acquireZipReadBuf(nextCap)
				grown := next.buf[:len(out)]
				copy(grown, out)
				if *scratch != nil {
					(*scratch).put()
				}
				*scratch = next
				out = grown
			} else {
				grown := make([]byte, len(out), nextCap)
				copy(grown, out)
				usingScratch = false
				out = grown
			}
		}
		readEnd := cap(out)
		if readEnd-len(out) > 256<<10 {
			readEnd = len(out) + 256<<10
		}
		if limit > 0 {
			if rem := limit - int64(len(out)); rem < int64(readEnd-len(out)) {
				readEnd = len(out) + int(rem) + 1
			}
		}
		n, readErr := fr.Read(out[len(out):readEnd])
		if n > 0 {
			chunk := out[len(out) : len(out)+n]
			sum = crc32.Update(sum, crc32.IEEETable, chunk)
			out = out[:len(out)+n]
			if limit > 0 && int64(len(out)) > limit {
				return nil, nopZipRelease, fmt.Errorf("package entry %s (%d bytes): %w", name, limit, ErrEntryTooLarge)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, nopZipRelease, readErr
		}
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, nopZipRelease, err
		}
	}
	if zf.UncompressedSize64 != 0 && uint64(len(out)) != zf.UncompressedSize64 || sum != zf.CRC32 {
		return nil, nopZipRelease, zip.ErrChecksum
	}
	if !usingScratch {
		return out, nopZipRelease, nil
	}
	keepBusy = true
	return out, getRelease(), nil
}

// readZipFilePooledContext 复用池化解压器与分档缓冲读取只读ZIP条目，调用方须在解析后调用release
// 入参: ctx 取消Context, zf ZIP条目, name 条目路径, limit 最大解压字节上限
// 返回: []byte 只读解压字节, func() 缓冲归还回调, error 读取、校验、超限或取消错误
func readZipFilePooledContext(ctx context.Context, zf *zip.File, name string, limit int64) ([]byte, func(), error) {
	return readZipFileInternal(ctx, zf, name, limit, true)
}

// readZipFileInternal 统一执行Store与Deflate条目读取，按需使用分档池化缓冲以零GC压力复用内存
// 入参: ctx 取消Context, zf ZIP条目, name 条目路径, limit 最大解压字节上限, pooled 是否启用池化缓冲
// 返回: []byte 解压字节, func() 归还回调, error 读取、校验、超限或取消错误
func readZipFileInternal(ctx context.Context, zf *zip.File, name string, limit int64, pooled bool) ([]byte, func(), error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, nopZipRelease, err
		}
	}
	raw, err := zf.OpenRaw()
	if err != nil {
		return nil, nopZipRelease, err
	}
	if zf.Method == zip.Store {
		if zf.CompressedSize64 == zf.UncompressedSize64 && zf.UncompressedSize64 <= maxZipEntryPrealloc && (limit <= 0 || zf.UncompressedSize64 <= uint64(limit)) {
			size := int(zf.UncompressedSize64)
			var handle *zipReadBufHandle
			var out []byte
			if pooled && size > 0 && size <= maxZipPooledBuf {
				handle = acquireZipReadBuf(size)
				out = handle.buf[:size]
			} else {
				out = make([]byte, size)
			}
			if size <= 256<<10 {
				if size > 0 {
					if _, err := io.ReadFull(raw, out); err != nil {
						if handle != nil {
							handle.put()
						}
						return nil, nopZipRelease, err
					}
				}
			} else {
				for off := 0; off < size; {
					if ctx != nil {
						if err := ctx.Err(); err != nil {
							if handle != nil {
								handle.put()
							}
							return nil, nopZipRelease, err
						}
					}
					end := min(off+256<<10, size)
					if _, err := io.ReadFull(raw, out[off:end]); err != nil {
						if handle != nil {
							handle.put()
						}
						return nil, nopZipRelease, err
					}
					off = end
				}
			}
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					if handle != nil {
						handle.put()
					}
					return nil, nopZipRelease, err
				}
			}
			if crc32.ChecksumIEEE(out) != zf.CRC32 {
				if handle != nil {
					handle.put()
				}
				return nil, nopZipRelease, zip.ErrChecksum
			}
			if handle != nil {
				return out, handle.release, nil
			}
			return out, nopZipRelease, nil
		}
		return readZipStreamBoundedInternal(ctx, raw, zf, name, limit, pooled)
	}
	fr := gfxgo.AcquireFlateReader(raw)
	defer gfxgo.ReleaseFlateReader(fr)
	return readZipStreamBoundedInternal(ctx, fr, zf, name, limit, pooled)
}

// readZipStreamBoundedInternal 按有界精确预分配或分档池化缓冲流式读取条目，读满声明长度时以栈探测EOF避免无谓翻倍扩容
// 入参: ctx 取消Context, src 数据流, zf ZIP条目, name 条目路径, limit 最大解压字节上限, pooled 是否启用池化缓冲
// 返回: []byte 完整条目字节, func() 归还回调, error 读取、校验、超限或取消错误
func readZipStreamBoundedInternal(ctx context.Context, src io.Reader, zf *zip.File, name string, limit int64, pooled bool) ([]byte, func(), error) {
	prealloc := 512
	if zf.UncompressedSize64 > 0 {
		est := zf.UncompressedSize64
		if limit > 0 && est > uint64(limit) {
			est = uint64(limit)
		}
		if est > maxZipEntryPrealloc {
			est = maxZipEntryPrealloc
		}
		prealloc = int(est)
	}
	var handle *zipReadBufHandle
	var out []byte
	if pooled && prealloc <= maxZipPooledBuf {
		handle = acquireZipReadBuf(prealloc)
		out = handle.buf[:0]
	} else {
		out = make([]byte, 0, prealloc)
	}
	var sum uint32
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				if handle != nil {
					handle.put()
				}
				return nil, nopZipRelease, err
			}
		}
		if len(out) == cap(out) {
			if zf.UncompressedSize64 > 0 && uint64(len(out)) == zf.UncompressedSize64 {
				var probe [1]byte
				pn, perr := src.Read(probe[:])
				if pn == 0 && perr == io.EOF {
					break
				}
				if pn > 0 {
					if limit > 0 && int64(len(out))+int64(pn) > limit {
						if handle != nil {
							handle.put()
						}
						return nil, nopZipRelease, fmt.Errorf("package entry %s (%d bytes): %w", name, limit, ErrEntryTooLarge)
					}
					if handle != nil {
						handle.put()
					}
					return nil, nopZipRelease, zip.ErrChecksum
				}
				if perr != nil {
					if handle != nil {
						handle.put()
					}
					return nil, nopZipRelease, perr
				}
				continue
			}
			nextCap := cap(out) * 2
			if nextCap < 4096 {
				nextCap = 4096
			}
			if limit > 0 && int64(nextCap)-1 > limit {
				nextCap = int(limit) + 1
			}
			var nextHandle *zipReadBufHandle
			var grown []byte
			if pooled && nextCap <= maxZipPooledBuf {
				nextHandle = acquireZipReadBuf(nextCap)
				grown = nextHandle.buf[:len(out)]
			} else {
				grown = make([]byte, len(out), nextCap)
			}
			copy(grown, out)
			if handle != nil {
				handle.put()
			}
			handle = nextHandle
			out = grown
		}
		readEnd := cap(out)
		if readEnd-len(out) > 256<<10 {
			readEnd = len(out) + 256<<10
		}
		if limit > 0 {
			if rem := limit - int64(len(out)); rem < int64(readEnd-len(out)) {
				readEnd = len(out) + int(rem) + 1
			}
		}
		n, readErr := src.Read(out[len(out):readEnd])
		if n > 0 {
			chunk := out[len(out) : len(out)+n]
			sum = crc32.Update(sum, crc32.IEEETable, chunk)
			out = out[:len(out)+n]
			if limit > 0 && int64(len(out)) > limit {
				if handle != nil {
					handle.put()
				}
				return nil, nopZipRelease, fmt.Errorf("package entry %s (%d bytes): %w", name, limit, ErrEntryTooLarge)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			if handle != nil {
				handle.put()
			}
			return nil, nopZipRelease, readErr
		}
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			if handle != nil {
				handle.put()
			}
			return nil, nopZipRelease, err
		}
	}
	if uint64(len(out)) != zf.UncompressedSize64 || sum != zf.CRC32 {
		if handle != nil {
			handle.put()
		}
		return nil, nopZipRelease, zip.ErrChecksum
	}
	if handle != nil {
		return out, handle.release, nil
	}
	return out, nopZipRelease, nil
}

// mergePageArea 按字段补全页面区域中未声明的矩形框
// 入参: dst 当前页面区域, src 父级页面区域
// 返回: PageArea 合并后的页面区域
func mergePageArea(dst, src PageArea) PageArea {
	if strings.TrimSpace(dst.PhysicalBox) == "" {
		dst.PhysicalBox = src.PhysicalBox
	}
	if strings.TrimSpace(dst.ApplicationBox) == "" {
		dst.ApplicationBox = src.ApplicationBox
	}
	if strings.TrimSpace(dst.ContentBox) == "" {
		dst.ContentBox = src.ContentBox
	}
	if strings.TrimSpace(dst.BleedBox) == "" {
		dst.BleedBox = src.BleedBox
	}
	return dst
}

// decodeDocumentXMLContext 解析Document.xml，优先启用零反射Pages快速扫描，遇特殊编码或异常语法回退标准库
// 入参: ctx 取消Context, data Document.xml原始字节
// 返回: Document 文档结构, error 解析或取消错误
func decodeDocumentXMLContext(ctx context.Context, data []byte) (Document, error) {
	if doc, ok, err := decodeDocumentFast(ctx, data); ok || err != nil {
		return doc, err
	}
	var doc Document
	decoder := xml.NewDecoder(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx})
	if err := decoder.Decode(&doc); err != nil {
		return Document{}, err
	}
	if err := ctx.Err(); err != nil {
		return Document{}, err
	}
	return doc, nil
}

// decodeDocumentFast 对标准UTF-8 Document.xml执行全零反射解析，遇复杂扩展数据或畸形语法返回false回退标准库
// 入参: ctx 取消Context, data Document.xml原始字节
// 返回: Document 文档结构, bool 是否完成快速解码, error 取消错误
func decodeDocumentFast(ctx context.Context, data []byte) (Document, bool, error) {
	return decodeDocumentFastFull(ctx, data)
}

// decodeDocumentPageCountFast 零分配扫描标准UTF-8 Document.xml并统计页数，异常语法回退标准库
// 入参: ctx 取消Context, data Document.xml原始字节
// 返回: int 页数, bool 是否完成快速扫描, error 取消错误
func decodeDocumentPageCountFast(ctx context.Context, data []byte) (int, bool, error) {
	_, count, ok, err := decodeDocumentFastCore(ctx, data, true)
	return count, ok, err
}

// decodeDocumentFastCore 统一执行Document.xml的快速Pages解析或页数统计，任何不确定或异常语法返回ok=false回退标准库
// 入参: ctx 取消Context, data Document.xml原始字节, countOnly 是否仅统计页数
// 返回: Document 文档结构, int 页数, bool 是否由快速路径处理, error 取消或标准骨架解码错误
func decodeDocumentFastCore(ctx context.Context, data []byte, countOnly bool) (Document, int, bool, error) {
	if err := ctx.Err(); err != nil {
		return Document{}, 0, false, err
	}
	if len(data) < 10 {
		return Document{}, 0, false, nil
	}
	pos := 0
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		pos = 3
	} else if data[0] == 0xFE && data[1] == 0xFF || data[0] == 0xFF && data[1] == 0xFE || data[0] == 0 || data[1] == 0 {
		return Document{}, 0, false, nil
	}
	s := fastDocScanner{ctx: ctx, data: data, pos: pos, ns: make([]fastXMLNSBinding, 0, 8)}
	rootTag, ok := s.nextStartTag(false)
	if !ok {
		if err := ctx.Err(); err != nil {
			return Document{}, 0, false, err
		}
		return Document{}, 0, false, nil
	}
	if string(rootTag.local) != "Document" {
		return Document{}, 0, false, nil
	}
	rootName := xml.Name{Space: rootTag.space, Local: "Document"}
	if rootTag.selfEnd {
		s.popNS(rootTag.nsMark)
		if !s.skipTrailingMisc() {
			if err := ctx.Err(); err != nil {
				return Document{}, 0, false, err
			}
			return Document{}, 0, false, nil
		}
		return Document{XMLName: rootName, Permissions: DefaultPermissions()}, 0, true, nil
	}
	var pages Pages
	pageCount := 0
	hasPages := false
	pagesStart, pagesEnd := 0, 0
	for {
		childStart, childTag, isChild, ok := s.nextChildOrEnd(rootTag.fullName, false)
		if !ok {
			if err := ctx.Err(); err != nil {
				return Document{}, 0, false, err
			}
			return Document{}, 0, false, nil
		}
		if !isChild {
			break
		}
		if len(childTag.local) == 5 && string(childTag.local) == "Pages" && ofdXMLChild(rootName, xml.Name{Space: childTag.space, Local: "Pages"}) {
			if hasPages {
				return Document{}, 0, false, nil
			}
			parsedPages, count, scanOK := s.scanPages(childTag, countOnly)
			if !scanOK {
				if err := ctx.Err(); err != nil {
					return Document{}, 0, false, err
				}
				return Document{}, 0, false, nil
			}
			hasPages = true
			pages = parsedPages
			pageCount = count
			pagesStart = childStart
			pagesEnd = s.pos
			s.popNS(childTag.nsMark)
			continue
		}
		if !childTag.selfEnd && !s.skipElement(childTag.fullName) {
			if err := ctx.Err(); err != nil {
				return Document{}, 0, false, err
			}
			return Document{}, 0, false, nil
		}
		s.popNS(childTag.nsMark)
	}
	s.popNS(rootTag.nsMark)
	if !s.skipTrailingMisc() {
		if err := ctx.Err(); err != nil {
			return Document{}, 0, false, err
		}
		return Document{}, 0, false, nil
	}
	if countOnly {
		return Document{}, pageCount, true, nil
	}
	if !hasPages {
		return Document{}, 0, false, nil
	}
	skeleton := make([]byte, 0, pagesStart+len(data)-pagesEnd)
	skeleton = append(skeleton, data[:pagesStart]...)
	skeleton = append(skeleton, data[pagesEnd:]...)
	var doc Document
	decoder := xml.NewDecoder(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(skeleton)), ctx: ctx})
	if err := decoder.Decode(&doc); err != nil {
		return Document{}, 0, false, nil
	}
	if err := ctx.Err(); err != nil {
		return Document{}, 0, false, err
	}
	doc.Pages = pages
	return doc, len(pages.Page), true, nil
}

// validFastXMLNameStart 判断字节是否可作为XML标签名或属性名首字节
// 入参: b 首字节
// 返回: bool 是否合法
func validFastXMLNameStart(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b == '_' || b >= 0x80
}

// validFastXMLCharData 校验非捕获字符数据不含非法实体、非法结束序列或非法控制字节
// 入参: raw 字符数据字节切片
// 返回: bool 是否可直接跳过
func validFastXMLCharData(raw []byte) bool {
	for i := 0; i < len(raw); {
		b := raw[i]
		if b == '&' {
			_, adv, ok := decodeXMLEntity(raw[i:])
			if !ok {
				return false
			}
			i += adv
			continue
		}
		if b == ']' && i+2 < len(raw) && raw[i+1] == ']' && raw[i+2] == '>' {
			return false
		}
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
			return false
		}
		i++
	}
	return true
}

// appendXMLAttrToBuilder 零临时分配地将XML属性值按encoding/xml语义解码并追加至打包字符串构建器
// 入参: b 目标构建器, raw 原始属性字节
// 返回: uint32 写入起始偏移, uint32 写入字节长度, bool 是否合法UTF-8且解码成功
func appendXMLAttrToBuilder(b *strings.Builder, raw []byte) (uint32, uint32, bool) {
	if len(raw) == 0 {
		return 0, 0, true
	}
	start := uint32(b.Len())
	hasSpecial := false
	hasHigh := false
	for _, c := range raw {
		if c == '&' || c == '\r' {
			hasSpecial = true
		} else if c >= 0x80 {
			hasHigh = true
		}
	}
	if hasHigh && !utf8.Valid(raw) {
		return 0, 0, false
	}
	if !hasSpecial {
		_, _ = b.Write(raw)
		return start, uint32(len(raw)), true
	}
	for i := 0; i < len(raw); {
		c := raw[i]
		if c == '\r' {
			_ = b.WriteByte('\n')
			if i+1 < len(raw) && raw[i+1] == '\n' {
				i += 2
			} else {
				i++
			}
			continue
		}
		if c == '&' {
			r, adv, ok := decodeXMLEntity(raw[i:])
			if !ok {
				return 0, 0, false
			}
			_, _ = b.WriteRune(r)
			i += adv
			continue
		}
		_ = b.WriteByte(c)
		i++
	}
	return start, uint32(b.Len()) - start, true
}

// parseDocPageIDUint32 将OFD十进制正整数页面标识解析为无分配uint32键
// 入参: value 原始或规范页面标识
// 返回: uint32 正整数标识, bool 是否合法
func parseDocPageIDUint32(value string) (uint32, bool) {
	n := len(value)
	if n == 0 {
		return 0, false
	}
	start, end := 0, n
	for start < end && (value[start] == ' ' || value[start] == '\t' || value[start] == '\r' || value[start] == '\n') {
		start++
	}
	for end > start && (value[end-1] == ' ' || value[end-1] == '\t' || value[end-1] == '\r' || value[end-1] == '\n') {
		end--
	}
	if start >= end {
		return 0, false
	}
	var id uint64
	for i := start; i < end; i++ {
		c := value[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		id = id*10 + uint64(c-'0')
		if id > 0xFFFFFFFF {
			return 0, false
		}
	}
	if id == 0 {
		return 0, false
	}
	return uint32(id), true
}

// OFD 返回包入口OFD.xml的只读深拷贝副本，避免篡改内部状态
// 返回: OFD 入口结构副本
func (r *Reader) OFD() OFD {
	if r == nil || r.ofd == nil {
		return OFD{}
	}
	doc := *r.ofd
	if r.ofd.DocBody != nil {
		doc.DocBody = make([]DocBody, len(r.ofd.DocBody))
		for i, body := range r.ofd.DocBody {
			body.DocInfo = *cloneDocInfo(&body.DocInfo)
			body.Versions = cloneDocVersions(body.Versions)
			doc.DocBody[i] = body
		}
	}
	return doc
}

// Path 返回打开阅读器时记录的源文件路径
// 返回: string 文件路径
func (r *Reader) Path() string {
	if r == nil {
		return ""
	}
	return r.path
}

// RootDir 返回当前文档根目录路径
// 返回: string 文档根目录
func (r *Reader) RootDir() string {
	if r == nil {
		return ""
	}
	return r.rootDir
}

// Close 关闭阅读器持有的文件并释放当前实例占用的敏感凭据租约，重复调用安全
// 返回: error 错误信息
func (r *Reader) Close() error {
	if r == nil {
		return nil
	}
	r.encHold.release()
	r.encHold = nil
	r.encryption = nil
	r.encrypted = nil
	r.releaseZipScratch()
	if !r.forked && r.pageRawCache != nil {
		r.pageRawCache.clear()
	}
	r.exportTemplates = nil
	if r.closer != nil {
		closer := r.closer
		r.closer = nil
		return closer.Close()
	}
	return nil
}

// Fork 创建保留当前文档及历史版本的独立只读视图，不复制包内文件数据
// 创建过程需与原实例串行，返回后可并行读取，公开结构及底层输入不得并发修改
// 返回值不持有输入所有权，全部视图使用结束前不得关闭或替换原输入
// 入参: ctx 取消上下文
// 返回: *Reader 独立阅读器, error 准备或取消错误
func (r *Reader) Fork(ctx context.Context) (*Reader, error) {
	if _, err := r.docStructureContext(ctx); err != nil {
		return nil, err
	}
	if r.pageContents == nil {
		r.pageContents = newRenderCache[pageContentKey, PageContent](r.runtime, defaultPageContentCacheBytes)
	}
	if r.pageHeaders == nil {
		r.pageHeaders = newPageHeaderStore(defaultPageHeaderCacheLimit)
	}
	files := r.currentFiles()
	if len(r.pageHeaderCache) > 0 {
		r.pageHeaders.mergeFromMap(r.pageHeaderCache, func(name string) []byte {
			resolved := r.resolvePackagePath(name)
			if data, ok := files[resolved]; ok {
				return data
			}
			return nil
		})
	}
	if r.resFiles == nil {
		r.resFiles = newRenderCache[string, *parsedRes](r.runtime, defaultResFileCacheBytes)
	}
	if len(r.resFileCache) > 0 {
		for name, parsed := range r.resFileCache {
			if parsed == nil {
				continue
			}
			cleanName := cleanPackagePath(name)
			resolved := r.resolvePackagePath(cleanName)
			if _, inFiles := files[resolved]; !inFiles {
				if _, hit := r.resFiles.get(cleanName); !hit {
					r.resFiles.put(cleanName, parsed, estimateParsedResCost(parsed))
				}
			}
		}
	}
	if r.stampSealCache == nil {
		r.stampSealCache = newStampSealCache(r.runtime)
	}
	if r.maxIDCache == nil {
		r.maxIDCache = &archiveMaxIDCache{}
	}
	if r.declaredFonts == nil {
		r.declaredFonts = &declaredFontsStore{}
	}
	if r.sharedFontFaces == nil {
		r.sharedFontFaces = &fontFaceStore{ignoreCase: r.compatibility.IgnorePathCase}
	}
	if r.sharedResourceList == nil {
		r.sharedResourceList = &resourceListStore{}
	}
	if r.sigIndex == nil {
		r.sigIndex = &signatureIndexStore{}
	}
	r.ensureEncArchiveID()
	if r.archiveID == 0 && r.encryptedSource() == nil {
		r.ensureMemoryID()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.doc.Annotations != "" || r.doc.Signatures != "" || len(r.annots) > 0 || len(r.pageAnnotFiles) > 0 || len(r.stamps) > 0 || len(r.pendingStamps) > 0 {
		r.ensureDocPageIDs()
	}
	r.ensureLiveStore()
	next := *r
	doc := *r.doc
	next.doc = &doc
	if next.docPageIDs != nil {
		next.docPageIDsDoc = next.doc
	} else {
		next.docPageIDsDoc = nil
		next.docPageIDsLen = 0
	}
	next.closer = nil
	next.encHold = nil
	next.forked = true
	next.liveSelf = nil
	r.forkMutableState(&next)
	next.bindEncryptionHold()
	return &next, nil
}

// DocumentCount 获取包内文档数量
// 返回: int 文档数量
func (r *Reader) DocumentCount() int {
	if r.ofd == nil {
		return 0
	}
	return len(r.ofd.DocBody)
}

// DocumentIndex 获取当前文档索引，从0开始
// 返回: int 文档索引
func (r *Reader) DocumentIndex() int {
	return r.documentIndex
}

// DocumentPageCount 获取指定文档页数，不切换当前文档或加载资源、注释和签名
// 入参: index 文档索引，从0开始
// 返回: int 页数, error 错误信息
func (r *Reader) DocumentPageCount(index int) (int, error) {
	return r.DocumentPageCountContext(context.Background(), index)
}

// DocumentPageCountContext 获取指定文档页数，读取和解析时响应取消，不加载关联资源
// 入参: ctx 取消Context, index 文档索引，从0开始
// 返回: int 页数, error 选择、读取或取消错误
func (r *Reader) DocumentPageCountContext(ctx context.Context, index int) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if index < 0 || index >= r.DocumentCount() {
		return 0, fmt.Errorf("document index %d out of range", index)
	}
	if index == r.documentIndex && r.doc != nil {
		return len(r.doc.Pages.Page), nil
	}
	view := *r
	view.detachZipScratch()
	defer view.releaseZipScratch()
	root, err := view.documentEntryContext(ctx, index)
	if err != nil {
		return 0, err
	}
	data, release, err := r.readFileViewPooledContext(ctx, root)
	if err != nil {
		return 0, err
	}
	defer release()
	if count, ok, fastErr := decodeDocumentPageCountFast(ctx, data); ok || fastErr != nil {
		if fastErr != nil {
			return 0, fastErr
		}
		if index == r.documentIndex {
			r.documentRoot, r.versionInfo = view.documentRoot, view.versionInfo
		}
		return count, nil
	}
	var doc documentPageList
	decoder := xml.NewDecoder(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx})
	if err := decoder.Decode(&doc); err != nil {
		return 0, fmt.Errorf("failed to unmarshal document.xml: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if index == r.documentIndex {
		r.documentRoot, r.versionInfo = view.documentRoot, view.versionInfo
	}
	return len(doc.Pages.Page), nil
}

// Document 创建指定文档的独立阅读器，不改变当前文档或混用资源缓存
// 返回的阅读器不关闭输入文件，使用期间不得关闭持有输入文件的原阅读器
// 入参: index 文档索引，从0开始
// 返回: *Reader 文档阅读器, error 错误信息
func (r *Reader) Document(index int) (*Reader, error) {
	return r.DocumentContext(context.Background(), index)
}

// DocumentContext 创建指定文档的独立阅读器，读取结构和关联内容时响应取消
// 返回值不关闭输入文件，使用期间不得关闭持有输入文件的原阅读器
// 入参: ctx 取消Context, index 文档索引，从0开始
// 返回: *Reader 文档阅读器, error 读取或取消错误
func (r *Reader) DocumentContext(ctx context.Context, index int) (*Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if index < 0 || index >= r.DocumentCount() {
		return nil, fmt.Errorf("document index %d out of range", index)
	}
	next := r.deriveView(nil, index, nil)
	next.pdfDestinations = r.pdfDestinations.clone()
	if err := next.initRootContext(ctx); err != nil {
		next.releaseZipScratch()
		return nil, err
	}
	if _, err := next.docStructureContext(ctx); err != nil {
		next.releaseZipScratch()
		return nil, err
	}
	next.bindEncryptionHold()
	return next, nil
}

// Doc 获取当前文档结构的独立副本
// 返回: *Document 文档结构副本, error 错误信息
func (r *Reader) Doc() (*Document, error) {
	return r.DocContext(context.Background())
}

// DocContext 获取当前文档结构及关联内容的独立副本，取消或失败时保留原阅读状态
// 入参: ctx 取消上下文
// 返回: *Document 文档结构副本, error 读取或取消错误
func (r *Reader) DocContext(ctx context.Context) (*Document, error) {
	doc, err := r.docContext(ctx)
	if err != nil {
		return nil, err
	}
	return cloneDocument(doc), nil
}

// docInternal 返回内部共享文档结构供包内只读使用
// 返回: *Document 内部文档结构, error 错误信息
func (r *Reader) docInternal() (*Document, error) {
	return r.docContext(context.Background())
}

// docContext 加载当前文档结构及关联内容并返回内部共享结构，供包内只读路径避免额外拷贝
// 入参: ctx 取消上下文
// 返回: *Document 内部文档结构, error 读取或取消错误
func (r *Reader) docContext(ctx context.Context) (*Document, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.doc != nil && !r.relatedPending {
		return r.doc, nil
	}
	view := *r
	view.detachZipScratch()
	defer view.releaseZipScratch()
	if r.doc == nil {
		r.cloneMutableState(&view)
	} else {
		view.annots = maps.Clone(r.annots)
		view.stamps = maps.Clone(r.stamps)
		view.pendingStamps = maps.Clone(r.pendingStamps)
		view.annotationFiles = maps.Clone(r.annotationFiles)
		view.pageAnnotFiles = maps.Clone(r.pageAnnotFiles)
		view.pageAnnotsLoaded = maps.Clone(r.pageAnnotsLoaded)
		view.pageStampsLoaded = maps.Clone(r.pageStampsLoaded)
		view.pageAnnotCanon = nil
		view.annotCanon = nil
		view.annotCanonLen = 0
		view.pendingStampKeys = nil
		view.stampCanon = nil
		view.stampCanonLen = 0
	}
	doc, err := view.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	if view.relatedPending {
		if err := view.ensureAllAnnotationsContext(ctx); err != nil {
			return nil, err
		}
		if err := view.ensureAllStampsContext(ctx); err != nil {
			return nil, err
		}
		view.relatedPending = false
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.doc == nil {
		r.commitDocumentStructure(&view)
	} else {
		r.relatedPending = view.relatedPending
	}
	r.annots, r.stamps, r.pendingStamps = view.annots, view.stamps, view.pendingStamps
	r.annotationFiles, r.pageAnnotFiles = view.annotationFiles, view.pageAnnotFiles
	r.pageAnnotsLoaded, r.pageStampsLoaded = view.pageAnnotsLoaded, view.pageStampsLoaded
	r.annotIndexLoaded, r.sigIndexLoaded = view.annotIndexLoaded, view.sigIndexLoaded
	r.pageAnnotCanon, r.annotCanon, r.annotCanonLen = view.pageAnnotCanon, view.annotCanon, view.annotCanonLen
	r.pendingStampKeys, r.stampCanon, r.stampCanonLen = view.pendingStampKeys, view.stampCanon, view.stampCanonLen
	return doc, nil
}

// DocStructure 获取当前文档结构与资源索引的独立副本，不预加载全包批注与印章媒体
// 返回: *Document 文档结构副本, error 错误信息
func (r *Reader) DocStructure() (*Document, error) {
	return r.DocStructureContext(context.Background())
}

// DocStructureContext 获取当前文档结构与资源索引的独立副本并响应取消，批注与印章保留按需惰性加载
// 入参: ctx 取消上下文
// 返回: *Document 文档结构副本, error 读取或取消错误
func (r *Reader) DocStructureContext(ctx context.Context) (*Document, error) {
	doc, err := r.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	return cloneDocument(doc), nil
}

// PageContent 获取页面内容
// 每次返回独立的页面内容，修改后可传入Renderer重绘，不会写回原文件
// 入参: page 页面对象
// 返回: *PageContent 页面内容, error 错误信息
func (r *Reader) PageContent(page Page) (*PageContent, error) {
	return r.PageContentContext(context.Background(), page)
}

// PageContentContext 读取独立页面内容，取消时不返回部分页面
// 入参: ctx 取消Context, page 页面对象
// 返回: *PageContent 页面内容, error 读取、解析或取消错误
func (r *Reader) PageContentContext(ctx context.Context, page Page) (*PageContent, error) {
	content, _, err := r.readPageContentInternal(ctx, page, false, false, true, false, false)
	return content, err
}

// PageCount 获取当前文档总页数，不加载注解或签名
// 返回: int 页数, error 错误信息
func (r *Reader) PageCount() (int, error) {
	doc, err := r.docStructure()
	if err != nil {
		return 0, err
	}
	return len(doc.Pages.Page), nil
}

// PageContentByIndex 按当前文档页面顺序读取页面内容
// 入参: index 页面索引，从0开始
// 返回: *PageContent 页面内容, error 错误信息
func (r *Reader) PageContentByIndex(index int) (*PageContent, error) {
	return r.PageContentByIndexContext(context.Background(), index)
}

// PageContentByIndexContext 按当前文档页面顺序读取独立页面内容
// 入参: ctx 取消Context, index 页面索引，从0开始
// 返回: *PageContent 页面内容, error 索引、读取或取消错误
func (r *Reader) PageContentByIndexContext(ctx context.Context, index int) (*PageContent, error) {
	doc, err := r.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	if index < 0 || index >= len(doc.Pages.Page) {
		return nil, fmt.Errorf("page index %d out of range", index)
	}
	return r.PageContentContext(ctx, doc.Pages.Page[index])
}

// ReadPageContentReadOnlyContext 按零基页面索引读取只读页面内容，跳过深拷贝与分类切片复制，返回值不得修改
// 入参: ctx 取消Context, index 页面索引，从0开始
// 返回: *PageContent 只读页面内容, error 索引、读取或取消错误
func (r *Reader) ReadPageContentReadOnlyContext(ctx context.Context, index int) (*PageContent, error) {
	if r == nil {
		return nil, fmt.Errorf("reader is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return r.readPageContentByIndexReadOnly(ctx, index, false)
}

// PageArea 读取页面区域，不解析页面图元
// 入参: page 页面对象
// 返回: PageArea 页面区域, error 错误信息
func (r *Reader) PageArea(page Page) (PageArea, error) {
	return r.PageAreaContext(context.Background(), page)
}

// PageAreaContext 读取页面区域并解析模板继承，不解析页面图元
// 入参: ctx 取消Context, page 页面对象
// 返回: PageArea 页面区域, error 读取、解析或取消错误
func (r *Reader) PageAreaContext(ctx context.Context, page Page) (PageArea, error) {
	if r.doc == nil && r.ofd != nil {
		if _, err := r.docStructureContext(ctx); err != nil {
			return PageArea{}, err
		}
	}
	content, err := r.readPageHeaderContext(ctx, page)
	if err != nil {
		return PageArea{}, err
	}
	return r.resolvePageAreaContext(ctx, content.Area, content.Template)
}

// PageAreas 批量读取页面区域，大页数时并行预读未缓存页头
// 入参: pages 页面列表
// 返回: []PageArea 页面区域列表, error 读取或解析错误
func (r *Reader) PageAreas(pages []Page) ([]PageArea, error) {
	return r.PageAreasContext(context.Background(), pages)
}

// PageAreasContext 批量读取页面区域并解析模板继承，大页数时并行预读未缓存页头
// 入参: ctx 取消Context, pages 页面列表
// 返回: []PageArea 页面区域列表, error 读取、解析或取消错误
func (r *Reader) PageAreasContext(ctx context.Context, pages []Page) ([]PageArea, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	doc, err := r.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	if len(pages) == 0 {
		return []PageArea{}, nil
	}
	rootDir := strings.TrimPrefix(strings.ReplaceAll(r.rootDir, "\\", "/"), "/")
	if rootDir == "" {
		if docRoot, rootErr := r.DocumentRootContext(ctx); rootErr == nil {
			r.rootDir = path.Dir(docRoot)
			rootDir = strings.TrimPrefix(strings.ReplaceAll(r.rootDir, "\\", "/"), "/")
		}
	}
	names := make([]string, len(pages))
	for i, page := range pages {
		names[i] = r.resolvePackagePath(resPathFast(r, rootDir, page.BaseLoc))
	}
	if err := r.preloadPageHeaderNamesContext(ctx, names); err != nil {
		return nil, err
	}
	defaultArea := doc.CommonData.PageArea
	hasTemplates := len(r.currentTemplates()) > 0
	areas := make([]PageArea, len(pages))
	store := r.pageHeaders
	files := r.currentFiles()
	for i, name := range names {
		var content PageContent
		var ok bool
		if content, ok = r.pageHeaderCache[name]; !ok && store != nil {
			fileData, inFiles := files[name]
			content, ok = store.get(name, fileData, inFiles)
		}
		if !ok {
			var readErr error
			content, readErr = r.readPageHeaderContext(ctx, pages[i])
			if readErr != nil {
				return nil, readErr
			}
		}
		if strings.TrimSpace(content.Area.PhysicalBox) != "" {
			areas[i] = content.Area
			continue
		}
		if !hasTemplates || len(content.Template) == 0 {
			areas[i] = mergePageArea(content.Area, defaultArea)
			continue
		}
		area, resErr := r.resolvePageAreaContext(ctx, content.Area, content.Template)
		if resErr != nil {
			return nil, resErr
		}
		areas[i] = area
	}
	return areas, ctx.Err()
}

// PageFont 按当前页面局部PageRes优先的作用域查找字体声明，不扫描未读取页面
// 入参: page 已读取页面内容，可为nil, id 字体资源标识
// 返回: Font 字体声明, bool 是否命中
func (r *Reader) PageFont(page *PageContent, id string) (Font, bool) {
	if r == nil || id == "" {
		return Font{}, false
	}
	if _, err := r.docStructure(); err != nil {
		return Font{}, false
	}
	var local []*parsedRes
	if page != nil {
		local = page.pageResources
	}
	font, ok := r.resolveFontScoped(local, id)
	if !ok || font == nil {
		return Font{}, false
	}
	return *font, true
}

// DocumentFonts 获取文档级PublicRes与DocumentRes中声明的字体列表，不扫描分页PageRes
// 返回: []Font 文档级字体声明列表, error 结构读取错误
func (r *Reader) DocumentFonts() ([]Font, error) {
	if _, err := r.docStructure(); err != nil {
		return nil, err
	}
	fonts := make([]Font, 0, len(r.fontCache))
	for _, id := range slices.Sorted(maps.Keys(r.fontCache)) {
		if font := r.fontCache[id]; font != nil {
			fonts = append(fonts, *font)
		}
	}
	return fonts, nil
}

// ResPath 按当前文档目录解析ST_Loc，包内绝对路径以根目录为基准
// 入参: resLink 资源链接
// 返回: string 完整路径
func (r *Reader) ResPath(resLink string) string {
	if resLink == "" {
		return ""
	}
	resLink = strings.ReplaceAll(resLink, "\\", "/")
	resLink = strings.TrimSpace(resLink)
	if resLink == "" {
		return ""
	}
	if strings.HasPrefix(resLink, "/") {
		return cleanPackagePath(resLink)
	}
	if r.rootDir == "" {
		if docRoot, err := r.DocumentRoot(); err == nil {
			r.rootDir = path.Dir(docRoot)
		}
	}
	resLink = path.Clean(resLink)
	rootDir := strings.TrimPrefix(strings.ReplaceAll(r.rootDir, "\\", "/"), "/")
	return cleanPackagePath(path.Join(rootDir, resLink))
}

// ResData 获取资源文件数据
// 入参: resLink 资源链接
// 返回: []byte 资源数据, error 错误信息
func (r *Reader) ResData(resLink string) ([]byte, error) {
	fullPath := r.ResPath(resLink)
	return r.readFile(fullPath)
}

// Version 获取OFD版本号
// 返回: string 版本号
func (r *Reader) Version() string {
	if r.ofd == nil {
		return ""
	}
	return r.ofd.Version
}

// DocType 获取文档类型
// 返回: string 文档类型
func (r *Reader) DocType() string {
	if r.ofd == nil {
		return ""
	}
	return r.ofd.DocType
}

// DocInfo 获取文档元数据的独立副本
// 返回: *DocInfo 元数据副本, error 错误信息
func (r *Reader) DocInfo() (*DocInfo, error) {
	return r.DocInfoContext(context.Background())
}

// DocInfoContext 按取消上下文获取文档元数据的独立副本
// 入参: ctx 取消上下文，nil使用后台上下文
// 返回: *DocInfo 元数据副本, error 取消或读取错误
func (r *Reader) DocInfoContext(ctx context.Context) (*DocInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil || r.ofd == nil || r.documentIndex < 0 || r.documentIndex >= len(r.ofd.DocBody) {
		return nil, fmt.Errorf("no docbody found")
	}
	return cloneDocInfo(&r.ofd.DocBody[r.documentIndex].DocInfo), nil
}

// PlainText 提取当前文档全部或指定页面的纯文本，非空页面之间以换行分隔
// 入参: indices 零基页面索引，省略则提取全部页面，按原页序去重
// 返回: string 纯文本内容, error 提取错误
func (r *Reader) PlainText(indices ...int) (string, error) {
	return r.PlainTextContext(context.Background(), indices...)
}

// PlainTextContext 按取消上下文提取当前文档全部或指定页面的纯文本，非空页面之间以换行分隔
// 入参: ctx 取消上下文，nil使用后台上下文, indices 零基页面索引，省略则提取全部页面，按原页序去重
// 返回: string 纯文本内容, error 提取或取消错误
func (r *Reader) PlainTextContext(ctx context.Context, indices ...int) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if r == nil {
		return "", fmt.Errorf("reader is nil")
	}
	var buf bytes.Buffer
	if err := NewRenderer(r).RenderToMultiPageTextContext(ctx, &buf, indices...); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// Permissions 获取文档权限信息的独立副本，不加载注解或签名
// 返回: *Permissions 权限信息副本, error 错误信息
func (r *Reader) Permissions() (*Permissions, error) {
	doc, err := r.docStructure()
	if err != nil {
		return nil, err
	}
	return clonePermissions(&doc.Permissions), nil
}

// Outlines 获取文档大纲的独立副本，不加载注解或签名
// 返回: []OutlineElem 大纲列表副本, error 错误信息
func (r *Reader) Outlines() ([]OutlineElem, error) {
	return r.OutlinesContext(context.Background())
}

// OutlinesContext 按取消上下文获取文档大纲的独立副本，不加载注解或签名
// 入参: ctx 取消上下文，nil使用后台上下文
// 返回: []OutlineElem 大纲列表副本, error 读取或取消错误
func (r *Reader) OutlinesContext(ctx context.Context) ([]OutlineElem, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, fmt.Errorf("reader is nil")
	}
	doc, err := r.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	return cloneOutlines(doc.Outlines.OutlineElem), nil
}

// Actions 获取文档动作的独立副本，不加载注解或签名
// 返回: []Action 动作列表副本, error 错误信息
func (r *Reader) Actions() ([]Action, error) {
	doc, err := r.docStructure()
	if err != nil {
		return nil, err
	}
	return cloneActions(doc.Actions), nil
}

// Bookmarks 获取文档书签的独立副本，不加载注解或签名
// 返回: []Bookmark 书签列表副本, error 错误信息
func (r *Reader) Bookmarks() ([]Bookmark, error) {
	doc, err := r.docStructure()
	if err != nil {
		return nil, err
	}
	return cloneBookmarks(doc.Bookmarks.Bookmark), nil
}

// Attachments 获取独立的附件列表，修改返回值不影响阅读器缓存
// 返回: []Attachment 附件列表, error 错误信息
func (r *Reader) Attachments() ([]Attachment, error) {
	return r.AttachmentsContext(context.Background())
}

// AttachmentsContext 获取独立的附件列表，不加载无关注解或签名
// 取消或失败时不缓存未完成的附件清单，修改返回值不影响缓存
// 入参: ctx 取消上下文
// 返回: []Attachment 附件列表, error 读取、解析或取消错误
func (r *Reader) AttachmentsContext(ctx context.Context) ([]Attachment, error) {
	return r.attachmentsContext(ctx, false)
}

// OpenAttachment 打开附件文件流，调用方负责关闭，完整读取后校验ZIP数据
// 入参: id 附件标识
// 返回: io.ReadCloser 附件文件流, error 错误信息
func (r *Reader) OpenAttachment(id string) (io.ReadCloser, error) {
	return r.OpenAttachmentContext(context.Background(), id)
}

// OpenAttachmentContext 打开可取消读取的附件文件流，调用方负责关闭
// 完整读取后校验ZIP数据，不加载无关注解或签名
// 入参: ctx 取消Context, id 附件标识
// 返回: io.ReadCloser 附件文件流, error 读取或取消错误
func (r *Reader) OpenAttachmentContext(ctx context.Context, id string) (io.ReadCloser, error) {
	attachments, err := r.attachmentsContext(ctx, true)
	if err != nil {
		return nil, err
	}
	for _, attachment := range attachments {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if attachment.ID == id {
			stream, err := r.openFile(r.ResPath(attachment.FileLoc))
			if err != nil {
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				stream.Close()
				return nil, err
			}
			return imageInput{ReadCloser: stream, ctx: ctx}, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("attachment not found: %s", id)
}

// AttachmentData 获取附件文件数据
// 入参: id 附件标识
// 返回: []byte 附件数据, error 错误信息
func (r *Reader) AttachmentData(id string) ([]byte, error) {
	return r.AttachmentDataContext(context.Background(), id)
}

// AttachmentDataContext 获取独立的附件数据，读取失败或取消时不返回部分内容
// 入参: ctx 取消Context, id 附件标识
// 返回: []byte 附件数据, error 读取或取消错误
func (r *Reader) AttachmentDataContext(ctx context.Context, id string) ([]byte, error) {
	stream, err := r.OpenAttachmentContext(ctx, id)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	data, err := io.ReadAll(stream)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return data, nil
}

// CustomTags 获取自定义标引
// 返回的文件路径可直接传入ResData读取
// 返回: []CustomTag 自定义标引列表, error 错误信息
func (r *Reader) CustomTags() ([]CustomTag, error) {
	return r.CustomTagsContext(context.Background())
}

// CustomTagsContext 读取当前文档及版本的标引清单，取消或失败时不缓存未完成的清单
// 不加载标引内容、页面、注解或签名；返回的文件路径可直接传入ResData读取
// 入参: ctx 取消上下文
// 返回: []CustomTag 自定义标引列表, error 读取、解析或取消错误
func (r *Reader) CustomTagsContext(ctx context.Context) ([]CustomTag, error) {
	doc, err := r.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(doc.CustomTags.Path) != "" && doc.CustomTags.CustomTag == nil {
		var customTags CustomTags
		partPath, err := r.readDocumentPartContext(ctx, doc.CustomTags.Path, &customTags)
		if err != nil {
			return nil, err
		}
		for i := range customTags.CustomTag {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			tag := &customTags.CustomTag[i]
			tag.SchemaLoc = r.resourceLocation(partPath, "", tag.SchemaLoc)
			tag.FileLoc = r.resourceLocation(partPath, "", tag.FileLoc)
		}
		if customTags.CustomTag == nil {
			customTags.CustomTag = []CustomTag{}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		doc.CustomTags.CustomTag = customTags.CustomTag
	}
	return slices.Clone(doc.CustomTags.CustomTag), nil
}

// CustomDatas 获取自定义数据
// 返回: []CustomData 自定义数据列表, error 错误信息
func (r *Reader) CustomDatas() ([]CustomData, error) {
	info, err := r.DocInfo()
	if err != nil {
		return nil, err
	}
	if info.CustomDatas == nil {
		return nil, nil
	}
	return info.CustomDatas.CustomData, nil
}

// Extensions 获取扩展项，不加载注解或签名
// 返回的文件路径可直接传入ResData读取
// 返回: []Extension 扩展项列表, error 错误信息
func (r *Reader) Extensions() ([]Extension, error) {
	return r.ExtensionsContext(context.Background())
}

// ExtensionsContext 读取当前文档及版本的扩展项，取消或失败时不缓存未完成清单
// 入参: ctx 取消上下文
// 返回: []Extension 扩展项列表, error 读取、解析或取消错误
func (r *Reader) ExtensionsContext(ctx context.Context) ([]Extension, error) {
	doc, err := r.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(doc.Extensions.Path) != "" && doc.Extensions.Extension == nil {
		var extensions Extensions
		partPath, err := r.readDocumentPartContext(ctx, doc.Extensions.Path, &extensions)
		if err != nil {
			return nil, err
		}
		for i := range extensions.Extension {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			extension := &extensions.Extension[i]
			for j := range extension.ExtendData {
				extension.ExtendData[j] = r.resourceLocation(partPath, "", extension.ExtendData[j])
			}
		}
		if extensions.Extension == nil {
			extensions.Extension = []Extension{}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		doc.Extensions.Extension = extensions.Extension
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return cloneExtensions(doc.Extensions.Extension), nil
}

// encryptedSource 返回当前阅读器关联的按需解密源，优先使用直接挂载的实例
// 返回: *encryptedPackageSource 加密源，非加密包时为nil
func (r *Reader) encryptedSource() *encryptedPackageSource {
	if r == nil {
		return nil
	}
	if r.encrypted != nil {
		return r.encrypted
	}
	if r.zip == nil && r.fastZip == nil && r.encryption != nil && r.encryption.source != nil {
		return r.encryption.source
	}
	return nil
}

// effectiveArchiveID 返回当前只读ZIP或加密归档的稳定标识，无有效不可变归档时返回0
// 返回: uint64 归档标识
func (r *Reader) effectiveArchiveID() uint64 {
	if r == nil {
		return 0
	}
	if r.archiveID != 0 {
		return r.archiveID
	}
	if src := r.encryptedSource(); src != nil && r.encArchiveSrc == src && r.encArchiveID != 0 {
		return r.encArchiveID
	}
	return 0
}

// ensureEncArchiveID 为当前加密包按需分配并绑定唯一只读归档标识
// 返回: uint64 加密归档标识
func (r *Reader) ensureEncArchiveID() uint64 {
	if r == nil {
		return 0
	}
	src := r.encryptedSource()
	if src == nil {
		return 0
	}
	if r.encArchiveSrc != src || r.encArchiveID == 0 {
		r.encArchiveSrc = src
		r.encArchiveID = nextReaderArchiveID.Add(1)
	}
	return r.encArchiveID
}

// ensureMemoryID 为内存型阅读器按需分配唯一递增标识
// 返回: uint64 内存阅读器标识
func (r *Reader) ensureMemoryID() uint64 {
	if r == nil {
		return 0
	}
	if r.memoryID == 0 {
		r.memoryID = nextReaderArchiveID.Add(1)
	}
	return r.memoryID
}

// liveOverwriteRev 返回实时快照发生非追加覆写的累计版本号
// 返回: uint64 覆写版本号
func (r *Reader) liveOverwriteRev() uint64 {
	if r == nil || r.liveState == nil {
		return 0
	}
	return r.liveState.overwriteRev.Load()
}

// deriveView 基于当前阅读器派生保留底层输入、加密源与共享缓存的轻量视图
// 入参: files 替换的文件覆盖层，nil表示复用原覆盖层, docIndex 文档索引, selectedVersion 显式版本选择，nil表示不指定
// 返回: *Reader 派生视图
func (r *Reader) deriveView(files map[string][]byte, docIndex int, selectedVersion *string) *Reader {
	viewFiles := r.currentFiles()
	stampCache := r.stampSealCache
	if files != nil {
		viewFiles = files
		stampCache = nil
	}
	var ver *string
	if selectedVersion != nil {
		id := *selectedVersion
		ver = &id
	}
	sameVersion := (r.selectedVersion == nil && selectedVersion == nil) || (r.selectedVersion != nil && selectedVersion != nil && *r.selectedVersion == *selectedVersion)
	pageReady := r.currentPageReady()
	memPages := r.currentMemPages()
	resFiles := r.resFiles
	declaredFonts := r.declaredFonts
	sharedFontFaces := r.sharedFontFaces
	sharedResourceList := r.sharedResourceList
	sigIndex := r.sigIndex
	if files != nil || docIndex != r.documentIndex || !sameVersion {
		pageReady = nil
		memPages = nil
		resFiles = nil
		declaredFonts = nil
		sharedFontFaces = nil
		sharedResourceList = nil
		sigIndex = nil
	}
	return &Reader{
		path:               r.path,
		zip:                r.zip,
		fastZip:            r.fastZip,
		encrypted:          r.encryptedSource(),
		sourceFile:         r.sourceFile,
		archiveID:          r.archiveID,
		memoryID:           r.memoryID,
		encArchiveID:       r.encArchiveID,
		encArchiveSrc:      r.encArchiveSrc,
		files:              viewFiles,
		deleted:            r.currentDeleted(),
		encryption:         r.encryption,
		documentIndex:      docIndex,
		selectedVersion:    ver,
		pageReady:          pageReady,
		memPages:           memPages,
		pageContents:       r.pageContents,
		pageHeaders:        r.pageHeaders,
		resFiles:           resFiles,
		declaredFonts:      declaredFonts,
		sharedFontFaces:    sharedFontFaces,
		sharedResourceList: sharedResourceList,
		sigIndex:           sigIndex,
		stampSealCache:     stampCache,
		maxIDCache:         r.maxIDCache,
		runtime:            r.runtime,
		uncompactedFonts:   r.uncompactedFonts,
		compatibility:      r.compatibility,
		archiveLower:       r.archiveLower,
		versionScopeCache:  r.versionScopeCache,
	}
}

// forkMutableState 为只读Fork视图轻量隔离并发可能写入的字段，复享只读静态文档索引与线程安全共享存储
// 入参: next 目标只读子阅读器
func (r *Reader) forkMutableState(next *Reader) {
	if r == nil || next == nil {
		return
	}
	files := r.currentFiles()
	memPages := r.currentMemPages()
	next.pageHeaderCache = nil
	if len(files) > 0 && len(r.resFileCache) > 0 {
		var overrides map[string]*parsedRes
		for name, parsed := range r.resFileCache {
			resolved := r.resolvePackagePath(name)
			if _, inFiles := files[resolved]; inFiles {
				if overrides == nil {
					overrides = make(map[string]*parsedRes)
				}
				overrides[name] = parsed
			}
		}
		next.resFileCache = overrides
	} else {
		next.resFileCache = nil
	}
	if len(files) > 0 || len(memPages) > 0 || r.declaredFonts == nil || !r.declaredFonts.isReady(r.compatibility.IgnorePathCase) {
		next.fontResourcesRead = false
	}
	if len(r.colorProfiles) > 0 {
		next.colorProfiles = maps.Clone(r.colorProfiles)
	} else {
		next.colorProfiles = nil
	}
	if len(r.fontFaces) > 0 && (len(files) > 0 || len(memPages) > 0 || r.sharedFontFaces == nil) {
		next.fontFaces = maps.Clone(r.fontFaces)
	} else {
		next.fontFaces = nil
	}
	next.pdfDestinations = r.currentPDFDestinations()
	if r.annotIndexLoaded {
		next.annotationFiles = r.annotationFiles
		next.pageAnnotFiles = r.pageAnnotFiles
		if r.doc != nil && r.doc.Annotations != "" && len(files) == 0 && len(memPages) == 0 && len(r.annots) == 0 {
			next.annots = nil
			next.pageAnnotsLoaded = nil
		} else {
			if len(r.annots) > 0 {
				next.annots = maps.Clone(r.annots)
			} else {
				next.annots = nil
			}
			if len(r.pageAnnotsLoaded) > 0 {
				next.pageAnnotsLoaded = maps.Clone(r.pageAnnotsLoaded)
			} else {
				next.pageAnnotsLoaded = nil
			}
		}
	} else {
		next.annotationFiles = nil
		next.pageAnnotFiles = nil
		next.pageAnnotsLoaded = nil
		if len(r.annots) > 0 {
			next.annots = maps.Clone(r.annots)
		} else {
			next.annots = nil
		}
	}
	if r.sigIndexLoaded && r.doc != nil && r.doc.Signatures != "" && len(files) == 0 && len(memPages) == 0 && len(r.stamps) == 0 && r.sigIndex != nil && r.sigIndex.isReady(r.compatibility.IgnorePathCase) {
		next.sigIndexLoaded = false
		next.stamps = nil
		next.pendingStamps = nil
		next.pageStampsLoaded = nil
	} else {
		if len(r.stamps) > 0 {
			next.stamps = maps.Clone(r.stamps)
		} else {
			next.stamps = nil
		}
		if len(r.pendingStamps) > 0 {
			next.pendingStamps = maps.Clone(r.pendingStamps)
		} else {
			next.pendingStamps = nil
		}
		if len(r.pageStampsLoaded) > 0 {
			next.pageStampsLoaded = maps.Clone(r.pageStampsLoaded)
		} else {
			next.pageStampsLoaded = nil
		}
	}
	next.pageAnnotCanon = nil
	next.annotCanon = nil
	next.annotCanonLen = 0
	next.pendingStampKeys = nil
	next.stampCanon = nil
	next.stampCanonLen = 0
	next.detachZipScratch()
	next.exportTemplates = nil
}

// detachZipScratch 分离浅拷贝副本的ZIP暂存缓冲避免与原阅读器共享或双归还
func (r *Reader) detachZipScratch() {
	r.zipReadScratch = nil
	r.zipReadScratchBusy = 0
	r.zipScratchRelease = nil
	r.zipFlate = nil
}

// releaseZipScratch 归还当前阅读器持有的ZIP暂存缓冲与解压器
func (r *Reader) releaseZipScratch() {
	if atomic.CompareAndSwapUint32(&r.zipReadScratchBusy, 0, 1) {
		if r.zipReadScratch != nil {
			r.zipReadScratch.put()
			r.zipReadScratch = nil
		}
		if r.zipFlate != nil {
			gfxgo.ReleaseFlateReader(r.zipFlate)
			r.zipFlate = nil
		}
		r.zipScratchRelease = nil
		atomic.StoreUint32(&r.zipReadScratchBusy, 0)
	}
}

// cloneMutableState 深拷贝阅读器上的全部可变资源缓存、索引、批注与印章状态到目标实例
// 入参: next 待填充独立可变状态的目标阅读器
func (r *Reader) cloneMutableState(next *Reader) {
	if r == nil || next == nil {
		return
	}
	spaces := make(map[*ColorSpace]*ColorSpace)
	fonts := make(map[*Font]*Font)
	drawParams := make(map[*DrawParam]*DrawParam)
	composites := make(map[*CompositeGraphicUnit]*CompositeGraphicUnit)
	if r.resFileCache != nil {
		next.resFileCache = make(map[string]*parsedRes, len(r.resFileCache))
		for k, v := range r.resFileCache {
			next.resFileCache[k] = v.cloneWith(spaces, fonts, drawParams, composites)
		}
	} else {
		next.resFileCache = nil
	}
	next.colorSpaceCache = cloneResourceMapPtr(r.colorSpaceCache, spaces, cloneColorSpacePtr)
	next.docColorSpaces = cloneResourceIndexPtr(r.docColorSpaces, spaces, cloneColorSpacePtr)
	next.colorProfiles = maps.Clone(r.colorProfiles)
	next.fontCache = cloneResourceMapPtr(r.fontCache, fonts, cloneFontPtr)
	next.docFonts = cloneResourceIndexPtr(r.docFonts, fonts, cloneFontPtr)
	if r.fontFaces != nil {
		next.fontFaces = make(map[string][]*FontFace, len(r.fontFaces))
		for k, faces := range r.fontFaces {
			if faces != nil {
				copied := make([]*FontFace, len(faces))
				for i, f := range faces {
					if f != nil {
						cf := *f
						copied[i] = &cf
					}
				}
				next.fontFaces[k] = copied
			}
		}
	} else {
		next.fontFaces = nil
	}
	next.fontResourcesRead = r.fontResourcesRead
	next.drawParamCache = cloneResourceMapPtr(r.drawParamCache, drawParams, cloneDrawParamPtr)
	next.docDrawParams = cloneResourceIndexPtr(r.docDrawParams, drawParams, cloneDrawParamPtr)
	next.compositeGraphicUnitCache = cloneResourceMapPtr(r.compositeGraphicUnitCache, composites, cloneCompositeUnitPtr)
	next.docComposites = cloneResourceIndexPtr(r.docComposites, composites, cloneCompositeUnitPtr)
	next.resMap = maps.Clone(r.resMap)
	next.docResPaths = r.docResPaths.clone()
	next.mediaCache = maps.Clone(r.mediaCache)
	next.docMedias = r.docMedias.clone()
	next.resourcesRead = maps.Clone(r.resourcesRead)
	if r.resourceFilesByKind != nil {
		next.resourceFilesByKind = make(map[string]map[string]string, len(r.resourceFilesByKind))
		for k, inner := range r.resourceFilesByKind {
			next.resourceFilesByKind[k] = maps.Clone(inner)
		}
	} else {
		next.resourceFilesByKind = nil
	}
	next.imageCatalog = slices.Clone(r.imageCatalog)
	if r.resourceInfoCache != nil {
		next.resourceInfoCache = slices.Clone(r.resourceInfoCache)
		for i := range next.resourceInfoCache {
			next.resourceInfoCache[i].References = slices.Clone(next.resourceInfoCache[i].References)
		}
	} else {
		next.resourceInfoCache = nil
	}
	next.pdfDestinations = r.pdfDestinations.clone()
	if r.pageHeaderCache != nil {
		next.pageHeaderCache = make(map[string]PageContent, len(r.pageHeaderCache))
		for k, v := range r.pageHeaderCache {
			next.pageHeaderCache[k] = copyEditorPageContent(v)
		}
	} else {
		next.pageHeaderCache = nil
	}
	next.pageHeaders = r.pageHeaders
	next.stampSealCache = r.stampSealCache
	next.maxIDCache = r.maxIDCache
	if r.annots != nil {
		next.annots = make(map[string][]Annotation, len(r.annots))
		for k, v := range r.annots {
			next.annots[k] = copyEditorAnnotations(v)
		}
	} else {
		next.annots = nil
	}
	next.stamps = cloneEditorMap(r.stamps)
	next.pendingStamps = cloneEditorMap(r.pendingStamps)
	next.annotationFiles = cloneStringSliceMap(r.annotationFiles)
	next.pageAnnotFiles = cloneStringSliceMap(r.pageAnnotFiles)
	next.pageAnnotsLoaded = maps.Clone(r.pageAnnotsLoaded)
	next.pageStampsLoaded = maps.Clone(r.pageStampsLoaded)
	next.pageAnnotCanon = nil
	next.annotCanon = nil
	next.annotCanonLen = 0
	next.pendingStampKeys = nil
	next.stampCanon = nil
	next.stampCanonLen = 0
	next.relatedPending = r.relatedPending
	next.annotIndexLoaded = r.annotIndexLoaded
	next.sigIndexLoaded = r.sigIndexLoaded
	next.detachZipScratch()
}

// docStructure 读取文档及资源索引，关联注解和签名由Doc按需解析
// 返回: *Document 文档结构, error 错误信息
func (r *Reader) docStructure() (*Document, error) {
	return r.docStructureContext(context.Background())
}

// docStructureContext 读取文档及资源索引，取消或失败时保留原阅读状态
// 入参: ctx 取消上下文
// 返回: *Document 文档结构, error 读取、解析或取消错误
func (r *Reader) docStructureContext(ctx context.Context) (*Document, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.doc != nil {
		return r.doc, nil
	}
	if r.ofd == nil || r.documentIndex < 0 || r.documentIndex >= len(r.ofd.DocBody) {
		return nil, fmt.Errorf("no docbody found")
	}
	docAttr := r.ofd.DocBody[r.documentIndex]
	view := *r
	view.detachZipScratch()
	defer view.releaseZipScratch()
	docRootPath, err := view.DocumentRootContext(ctx)
	if err != nil {
		return nil, err
	}
	view.rootDir = path.Dir(docRootPath)
	data, release, err := view.readFileViewPooledContext(ctx, docRootPath)
	if err != nil {
		return nil, err
	}
	doc, err := decodeDocumentXMLContext(ctx, data)
	release()
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal document.xml: %w", err)
	}
	view.doc = &doc
	doc.Signatures = view.versionSignaturesContext(ctx, docAttr.Signatures)
	if len(r.resFileCache) == 0 && len(r.resourcesRead) == 0 && len(r.resMap) == 0 && len(r.mediaCache) == 0 && len(r.fontCache) == 0 && len(r.colorSpaceCache) == 0 && len(r.colorProfiles) == 0 && len(r.drawParamCache) == 0 && len(r.compositeGraphicUnitCache) == 0 && len(r.resourceFilesByKind) == 0 && len(r.fontFaces) == 0 && len(r.pageHeaderCache) == 0 && len(r.annots) == 0 && len(r.stamps) == 0 && len(r.pendingStamps) == 0 {
		view.resFileCache = nil
		view.resourcesRead = nil
		view.resourceFilesByKind = nil
		view.resMap = nil
		view.mediaCache = nil
		view.fontCache = nil
		view.fontFaces = nil
		view.colorSpaceCache = nil
		view.colorProfiles = nil
		view.drawParamCache = nil
		view.compositeGraphicUnitCache = nil
		view.docColorSpaces = &resourceIndex[*ColorSpace]{}
		view.docMedias = &resourceIndex[MultiMedia]{}
		view.docResPaths = &resourceIndex[string]{}
		view.docFonts = &resourceIndex[*Font]{}
		view.docDrawParams = &resourceIndex[*DrawParam]{}
		view.docComposites = &resourceIndex[*CompositeGraphicUnit]{}
	} else {
		r.cloneMutableState(&view)
	}
	loadState := &resLoadState{}
	allRes := make([]string, 0, len(doc.CommonData.PublicRes)+len(doc.CommonData.DocumentRes))
	allRes = append(allRes, doc.CommonData.PublicRes...)
	allRes = append(allRes, doc.CommonData.DocumentRes...)
	if err := view.preloadDocResContext(ctx, allRes); err != nil {
		return nil, err
	}
	for _, res := range allRes {
		if err := view.loadResContext(ctx, res, loadState); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	view.doc, view.relatedPending = &doc, true
	r.commitDocumentStructure(&view)
	return r.doc, nil
}

// commitDocumentStructure 提交已完成的文档读取，空目标直接move接管并保留既有共享资源索引
// 入参: view 已验证的独立读取状态
func (r *Reader) commitDocumentStructure(view *Reader) {
	if len(r.resFileCache) == 0 {
		r.resFileCache = view.resFileCache
	} else {
		maps.Copy(r.resFileCache, view.resFileCache)
	}
	if len(r.resourcesRead) == 0 {
		r.resourcesRead = view.resourcesRead
	} else {
		maps.Copy(r.resourcesRead, view.resourcesRead)
	}
	if len(r.resourceFilesByKind) == 0 {
		r.resourceFilesByKind = view.resourceFilesByKind
	} else {
		for k, v := range view.resourceFilesByKind {
			if r.resourceFilesByKind[k] == nil {
				r.resourceFilesByKind[k] = v
				continue
			}
			maps.Copy(r.resourceFilesByKind[k], v)
		}
	}
	if len(r.resMap) == 0 {
		r.resMap = view.resMap
	} else {
		maps.Copy(r.resMap, view.resMap)
	}
	if len(r.mediaCache) == 0 {
		r.mediaCache = view.mediaCache
	} else {
		maps.Copy(r.mediaCache, view.mediaCache)
	}
	if len(r.fontCache) == 0 {
		r.fontCache = view.fontCache
	} else {
		maps.Copy(r.fontCache, view.fontCache)
	}
	if r.fontCache == nil {
		r.fontCache = make(map[string]*Font)
	}
	if len(r.colorSpaceCache) == 0 {
		r.colorSpaceCache = view.colorSpaceCache
	} else {
		maps.Copy(r.colorSpaceCache, view.colorSpaceCache)
	}
	if len(r.colorProfiles) == 0 {
		r.colorProfiles = view.colorProfiles
	} else {
		maps.Copy(r.colorProfiles, view.colorProfiles)
	}
	if len(r.drawParamCache) == 0 {
		r.drawParamCache = view.drawParamCache
	} else {
		maps.Copy(r.drawParamCache, view.drawParamCache)
	}
	if len(r.compositeGraphicUnitCache) == 0 {
		r.compositeGraphicUnitCache = view.compositeGraphicUnitCache
	} else {
		maps.Copy(r.compositeGraphicUnitCache, view.compositeGraphicUnitCache)
	}
	r.docColorSpaces = view.docColorSpaces
	r.docMedias = view.docMedias
	r.docResPaths = view.docResPaths
	r.docFonts = view.docFonts
	r.docDrawParams = view.docDrawParams
	r.docComposites = view.docComposites
	r.documentRoot, r.versionInfo, r.rootDir = view.documentRoot, view.versionInfo, view.rootDir
	r.doc, r.relatedPending = view.doc, view.relatedPending
	r.docPageIDs, r.docPageIDsDoc, r.docPageIDsLen = nil, nil, 0
}

// ensureDocPageIDs 构建无指针紧凑的文档页面规范标识到页索引映射，消除万页级GC指针扫描
func (r *Reader) ensureDocPageIDs() {
	if r == nil || r.doc == nil {
		return
	}
	pages := r.doc.Pages.Page
	if r.docPageIDs != nil && r.docPageIDsDoc == r.doc && r.docPageIDsLen == len(pages) {
		return
	}
	index := make(map[uint32]uint32, len(pages))
	for i, page := range pages {
		if id, ok := parseDocPageIDUint32(page.ID); ok {
			if _, exists := index[id]; !exists {
				index[id] = uint32(i)
			}
		}
	}
	r.docPageIDs = index
	r.docPageIDsDoc = r.doc
	r.docPageIDsLen = len(pages)
}

// resolveDocPageIDByCanon 按规范十进制标识常数时间查找文档内首个匹配的页面原文标识
// 入参: key 规范化十进制页面标识
// 返回: string 页面原文标识, bool 是否命中
func (r *Reader) resolveDocPageIDByCanon(key string) (string, bool) {
	if r == nil || r.doc == nil || key == "" {
		return "", false
	}
	id, ok := parseDocPageIDUint32(key)
	if !ok {
		return "", false
	}
	r.ensureDocPageIDs()
	if idx, exists := r.docPageIDs[id]; exists && int(idx) < len(r.doc.Pages.Page) {
		return r.doc.Pages.Page[idx].ID, true
	}
	return "", false
}

// parseDocumentOnlyContext 仅解码当前文档根XML结构，不重新加载文档级资源索引
// 入参: ctx 取消上下文
// 返回: *Document 文档结构, error 读取、解析或取消错误
func (r *Reader) parseDocumentOnlyContext(ctx context.Context) (*Document, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.ofd == nil || r.documentIndex < 0 || r.documentIndex >= len(r.ofd.DocBody) {
		return nil, fmt.Errorf("no docbody found")
	}
	docRootPath := r.documentRoot
	if docRootPath == "" {
		var err error
		docRootPath, err = r.DocumentRootContext(ctx)
		if err != nil {
			return nil, err
		}
	}
	data, release, err := r.readFileViewPooledContext(ctx, docRootPath)
	if err != nil {
		return nil, err
	}
	doc, err := decodeDocumentXMLContext(ctx, data)
	release()
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal document.xml: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	doc.Signatures = r.versionSignaturesContext(ctx, r.ofd.DocBody[r.documentIndex].Signatures)
	return &doc, nil
}

// reloadDocumentResourcesContext 复用未修改的resFileCache并重建文档级聚合资源索引
// 入参: ctx 取消Context, doc 当前文档结构
// 返回: error 读取或取消错误
func (r *Reader) reloadDocumentResourcesContext(ctx context.Context, doc *Document) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.resourcesRead = make(map[string]bool)
	r.resourceFilesByKind = make(map[string]map[string]string)
	r.resMap = make(map[string]string)
	r.mediaCache = make(map[string]MultiMedia)
	r.fontCache = make(map[string]*Font)
	r.fontFaces = make(map[string][]*FontFace)
	r.colorSpaceCache = make(map[string]*ColorSpace)
	r.colorProfiles = make(map[colorProfileKey]*colorProfile)
	r.drawParamCache = make(map[string]*DrawParam)
	r.compositeGraphicUnitCache = make(map[string]*CompositeGraphicUnit)
	r.docColorSpaces = &resourceIndex[*ColorSpace]{}
	r.docMedias = &resourceIndex[MultiMedia]{}
	r.docResPaths = &resourceIndex[string]{}
	r.docFonts = &resourceIndex[*Font]{}
	r.docDrawParams = &resourceIndex[*DrawParam]{}
	r.docComposites = &resourceIndex[*CompositeGraphicUnit]{}
	r.imageCatalog = nil
	r.resourceInfoCache = nil
	r.sharedResourceList = &resourceListStore{}
	r.sharedFontFaces = &fontFaceStore{ignoreCase: r.compatibility.IgnorePathCase}
	r.fontResourcesRead = false
	r.declaredFonts = &declaredFontsStore{}
	loadState := &resLoadState{}
	for _, res := range doc.CommonData.PublicRes {
		if err := r.loadResContext(ctx, res, loadState); err != nil {
			return err
		}
	}
	for _, res := range doc.CommonData.DocumentRes {
		if err := r.loadResContext(ctx, res, loadState); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// attachmentsContext 按调用方所有权读取附件清单，库内只读访问不复制完整清单
// 入参: ctx 取消Context, readonly 是否允许借用只读清单
// 返回: []Attachment 附件列表, error 读取、解析或取消错误
func (r *Reader) attachmentsContext(ctx context.Context, readonly bool) ([]Attachment, error) {
	doc, err := r.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	items := doc.Attachments.Attachment
	pending := strings.TrimSpace(doc.Attachments.Path) != "" && items == nil
	if pending {
		var attachments Attachments
		partPath, err := r.readDocumentPartContext(ctx, doc.Attachments.Path, &attachments)
		if err != nil {
			return nil, err
		}
		for i := range attachments.Attachment {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			attachment := &attachments.Attachment[i]
			if fileLoc := resolveResourcePath(partPath, "", attachment.FileLoc); fileLoc != "" {
				attachment.FileLoc = "/" + fileLoc
			}
		}
		if attachments.Attachment == nil {
			attachments.Attachment = []Attachment{}
		}
		items = attachments.Attachment
	}
	attachments := items
	if !readonly {
		if items != nil {
			attachments = make([]Attachment, len(items))
		}
		for i := range items {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			attachments[i] = items[i]
			if attachments[i].Size != nil {
				size := *attachments[i].Size
				attachments[i].Size = &size
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if pending {
		doc.Attachments.Attachment = items
	}
	return attachments, nil
}

// initRoot 读取根节点信息
// 返回: error 错误信息
func (r *Reader) initRoot() error {
	return r.initRootContext(context.Background())
}

// initRootContext 重建包索引与主入口，取消或失败时保留原阅读状态
// 入参: ctx 取消上下文
// 返回: error 索引、读取、解析或取消错误
func (r *Reader) initRootContext(ctx context.Context) error {
	if r.runtime == nil {
		r.runtime, _ = NewRuntime(RuntimeOptions{})
	}
	view := *r
	view.detachZipScratch()
	defer view.releaseZipScratch()
	reuseIndex := (r.fastZip != nil && r.zip == nil || r.fileIndex != nil && (!r.compatibility.IgnorePathCase || r.archiveLower != nil)) && r.ofd == nil && r.encryptedSource() == nil && len(r.files) == 0 && len(r.memPages) == 0
	if !reuseIndex {
		if err := view.indexPackageContext(ctx); err != nil {
			return err
		}
	}
	data, release, err := view.readFileViewPooledContext(ctx, "OFD.xml")
	if err != nil {
		return fmt.Errorf("failed to read ofd.xml: %w", err)
	}
	var ofd OFD
	decoder := xml.NewDecoder(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx})
	err = decoder.Decode(&ofd)
	release()
	if err != nil {
		return fmt.Errorf("failed to unmarshal ofd.xml: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.fileIndex, r.fileNames, r.archiveLower = view.fileIndex, view.fileNames, view.archiveLower
	if (r.zip != nil || r.fastZip != nil) && r.archiveID == 0 {
		r.archiveID = nextReaderArchiveID.Add(1)
	}
	r.ensureEncArchiveID()
	if r.archiveID == 0 && r.encryptedSource() == nil && r.memoryID == 0 {
		r.memoryID = nextReaderArchiveID.Add(1)
	}
	if r.pageContents == nil {
		r.pageContents = newRenderCache[pageContentKey, PageContent](r.runtime, defaultPageContentCacheBytes)
	}
	r.ofd = &ofd
	r.doc, r.versionInfo = nil, nil
	r.documentRoot, r.rootDir = "", ""
	r.relatedPending, r.fontResourcesRead = false, false
	r.annotIndexLoaded, r.sigIndexLoaded = false, false
	r.imageCatalog = nil
	r.resourceInfoCache = nil
	r.sharedResourceList = &resourceListStore{}
	r.stamps, r.pendingStamps, r.annots, r.annotationFiles = nil, nil, nil, nil
	r.pageAnnotFiles, r.pageAnnotsLoaded, r.pageStampsLoaded = nil, nil, nil
	r.resFileCache = nil
	r.resFiles = newRenderCache[string, *parsedRes](r.runtime, defaultResFileCacheBytes)
	r.declaredFonts = &declaredFontsStore{}
	r.sharedFontFaces = &fontFaceStore{ignoreCase: r.compatibility.IgnorePathCase}
	r.sigIndex = &signatureIndexStore{}
	r.versionScopeCache = &versionScopeStore{ignoreCase: r.compatibility.IgnorePathCase}
	r.resMap = nil
	r.resourcesRead = nil
	r.mediaCache = nil
	r.resourceFilesByKind = nil
	r.fontCache = nil
	r.fontFaces = nil
	r.colorSpaceCache = nil
	r.colorProfiles = nil
	r.drawParamCache = nil
	r.compositeGraphicUnitCache = nil
	r.docColorSpaces = &resourceIndex[*ColorSpace]{}
	r.docMedias = &resourceIndex[MultiMedia]{}
	r.docResPaths = &resourceIndex[string]{}
	r.docFonts = &resourceIndex[*Font]{}
	r.docDrawParams = &resourceIndex[*DrawParam]{}
	r.docComposites = &resourceIndex[*CompositeGraphicUnit]{}
	r.pageHeaderCache = nil
	r.pageHeaders = nil
	if r.pageRawCache != nil {
		r.pageRawCache.clear()
		r.pageRawCache = nil
	}
	r.exportTemplates = nil
	r.stampSealCache = nil
	if r.maxIDCache == nil {
		r.maxIDCache = &archiveMaxIDCache{}
	}
	r.docPageIDs, r.docPageIDsDoc, r.docPageIDsLen = nil, nil, 0
	r.pageAnnotCanon, r.annotCanon, r.annotCanonLen = nil, nil, 0
	r.pendingStampKeys, r.stampCanon, r.stampCanonLen = nil, nil, 0
	return nil
}

// indexPackageContext 建立大小写敏感的包索引，纯只读ZIP跳过冗余fileNames映射并以无指针下标表存zip.File索引
// 入参: ctx 取消上下文
// 返回: error 路径或取消错误
func (r *Reader) indexPackageContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.fastZip != nil && r.zip == nil {
		fileStep := 0
		for name := range r.files {
			if fileStep&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			fileStep++
			if !isCleanValidPackagePath(name) {
				if name != cleanPackagePath(name) || !validPackagePath(name) {
					return fmt.Errorf("invalid package path: %q", name)
				}
			}
		}
		r.fileIndex, r.fileNames, r.archiveLower = nil, nil, nil
		return ctx.Err()
	}
	count := 0
	if r.zip != nil {
		count = len(r.zip.File)
	}
	mapCap := count
	if r.zip != nil && count > 8192 {
		mapCap = 0
		for _, f := range r.zip.File {
			if !isZipDirEntry(f) {
				mapCap++
			}
		}
	}
	src := r.encryptedSource()
	needNames := len(r.files) > 0 || src != nil
	index := make(map[string]uint32, mapCap)
	var names map[string]bool
	if needNames {
		names = make(map[string]bool, mapCap+len(r.files))
	}
	var lower map[string]string
	if r.compatibility.IgnorePathCase {
		lower = make(map[string]string, mapCap)
	}
	if r.zip != nil {
		for i, f := range r.zip.File {
			if i&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if isZipDirEntry(f) {
				continue
			}
			name := f.Name
			if !isCleanValidPackagePath(name) {
				name = cleanPackagePath(name)
				if !validPackagePath(name) {
					return fmt.Errorf("invalid package path: %q", f.Name)
				}
			}
			before := len(index)
			index[name] = uint32(i)
			if len(index) == before {
				prevName := f.Name
				for j := range i {
					pf := r.zip.File[j]
					if isZipDirEntry(pf) {
						continue
					}
					pn := pf.Name
					if !isCleanValidPackagePath(pn) {
						pn = cleanPackagePath(pn)
					}
					if pn == name {
						prevName = pf.Name
						break
					}
				}
				return fmt.Errorf("ambiguous package paths: %q and %q", prevName, f.Name)
			}
			if names != nil {
				names[name] = true
			}
			if lower != nil {
				recordLowerPath(lower, name)
			}
		}
	}
	fileStep := 0
	for name := range r.files {
		if fileStep&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		fileStep++
		if !isCleanValidPackagePath(name) {
			if name != cleanPackagePath(name) || !validPackagePath(name) {
				return fmt.Errorf("invalid package path: %q", name)
			}
		}
		names[name] = true
	}
	if src != nil {
		for _, name := range src.names() {
			if err := ctx.Err(); err != nil {
				return err
			}
			names[name] = true
			if lower != nil {
				recordLowerPath(lower, name)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.fileIndex, r.fileNames, r.archiveLower = index, names, lower
	return nil
}

// ensureFileNames 在需要可写或枚举全包文件名集合时按需惰性物化r.fileNames
// 返回: map[string]bool 包内规范化路径集合
func (r *Reader) ensureFileNames() map[string]bool {
	if r == nil {
		return nil
	}
	if snap := r.activeLiveSnapshot(); snap != nil && snap.fileNames != nil {
		return snap.fileNames
	}
	if r.fileNames != nil {
		return r.fileNames
	}
	files := r.currentFiles()
	deleted := r.currentDeleted()
	memPages := r.currentMemPages()
	src := r.encryptedSource()
	n := r.archiveEntryCount() + len(files) + len(memPages)
	names := make(map[string]bool, n)
	if r.fastZip != nil && r.zip == nil {
		for i := range r.fastZip.fileCount() {
			name := r.fastZip.name(i)
			if !deleted[name] {
				names[name] = true
			}
		}
	} else {
		for name := range r.fileIndex {
			if !deleted[name] {
				names[name] = true
			}
		}
	}
	for name := range files {
		names[name] = true
	}
	for name := range memPages {
		names[name] = true
	}
	if src != nil {
		for _, name := range src.names() {
			if !deleted[name] {
				names[name] = true
			}
		}
	}
	r.fileNames = names
	return names
}

// forEachPackagePath 遍历当前可见的全部包内规范化路径(底层只读视图加内存覆盖并跳过已删墓碑)，零全量map物化
// 入参: fn 路径访问回调，返回false提前停止
func (r *Reader) forEachPackagePath(fn func(name string) bool) {
	if r == nil || fn == nil {
		return
	}
	files := r.currentFiles()
	deleted := r.currentDeleted()
	memPages := r.currentMemPages()
	src := r.encryptedSource()
	for name := range files {
		if !fn(name) {
			return
		}
	}
	for name, page := range memPages {
		if page == nil {
			continue
		}
		if _, inFiles := files[name]; inFiles {
			continue
		}
		if !fn(name) {
			return
		}
	}
	if r.fastZip != nil && r.zip == nil {
		for i := range r.fastZip.fileCount() {
			name := r.fastZip.name(i)
			if deleted[name] {
				continue
			}
			if _, inFiles := files[name]; inFiles {
				continue
			}
			if memPages[name] != nil {
				continue
			}
			if !fn(name) {
				return
			}
		}
	} else {
		for name := range r.fileIndex {
			if deleted[name] {
				continue
			}
			if _, inFiles := files[name]; inFiles {
				continue
			}
			if memPages[name] != nil {
				continue
			}
			if !fn(name) {
				return
			}
		}
	}
	if src != nil {
		for _, name := range src.names() {
			if deleted[name] {
				continue
			}
			if _, inFiles := files[name]; inFiles {
				continue
			}
			if memPages[name] != nil {
				continue
			}
			if r.hasArchivePath(name) {
				continue
			}
			if !fn(name) {
				return
			}
		}
	}
}

// markPackageFilesDeleted 在增量墓碑表记录逻辑删除条目并同步刷新缓存标识，避免物化底层fastZip
// 入参: removed 待删除规范化路径集合
func (r *Reader) markPackageFilesDeleted(removed map[string]bool) {
	if r == nil || len(removed) == 0 {
		return
	}
	if r.deleted == nil {
		r.deleted = make(map[string]bool, len(removed))
	}
	for name := range removed {
		clean := cleanPackagePath(name)
		if clean == "" {
			continue
		}
		delete(r.files, clean)
		r.deleted[clean] = true
		if r.fileNames != nil {
			delete(r.fileNames, clean)
		}
	}
	r.archiveID = nextReaderArchiveID.Add(1)
	r.maxIDCache = &archiveMaxIDCache{}
	r.archiveLower = nil
}

// clearPackageFileDeleted 解除指定路径的逻辑删除墓碑并在已物化文件名缓存中同步恢复条目可见性
// 入参: name 规范化包内路径
func (r *Reader) clearPackageFileDeleted(name string) {
	if r == nil || (len(r.deleted) == 0 && r.fileNames == nil) {
		return
	}
	clean := cleanPackagePath(name)
	if clean == "" {
		return
	}
	delete(r.deleted, clean)
	if r.fileNames != nil {
		r.fileNames[clean] = true
	}
}

// hasArchive 判断阅读器是否挂载了底层只读ZIP或标准ZIP归档
// 返回: bool 是否挂载归档
func (r *Reader) hasArchive() bool {
	return r != nil && (r.fastZip != nil || r.zip != nil)
}

// archiveEntryCount 返回底层归档的非目录文件条目数量
// 返回: int 归档条目数
func (r *Reader) archiveEntryCount() int {
	if r == nil {
		return 0
	}
	if r.fastZip != nil && r.zip == nil {
		return r.fastZip.fileCount()
	}
	return len(r.fileIndex)
}

// hasArchivePath 判断规范化路径是否存在于底层归档索引中
// 入参: clean 规范化包内路径
// 返回: bool 是否命中
func (r *Reader) hasArchivePath(clean string) bool {
	if r == nil {
		return false
	}
	if r.fastZip != nil && r.zip == nil {
		_, ok := r.fastZip.lookup(clean)
		return ok
	}
	_, ok := r.fileIndex[clean]
	return ok
}

// forEachArchivePath 遍历底层归档全部未被逻辑删除的非目录规范化路径，回调返回false提前终止
// 入参: fn 路径访问回调
func (r *Reader) forEachArchivePath(fn func(name string) bool) {
	if r == nil || fn == nil {
		return
	}
	deleted := r.currentDeleted()
	if r.fastZip != nil && r.zip == nil {
		for i := range r.fastZip.fileCount() {
			name := r.fastZip.name(i)
			if deleted[name] {
				continue
			}
			if !fn(name) {
				return
			}
		}
		return
	}
	for name := range r.fileIndex {
		if deleted[name] {
			continue
		}
		if !fn(name) {
			return
		}
	}
}

// archiveUncompressedSize 返回规范化路径在底层归档中声明的未压缩字节数
// 入参: clean 规范化包内路径
// 返回: uint64 未压缩字节数, bool 是否命中
func (r *Reader) archiveUncompressedSize(clean string) (uint64, bool) {
	if r == nil {
		return 0, false
	}
	if r.fastZip != nil && r.zip == nil {
		idx, ok := r.fastZip.lookup(clean)
		if !ok {
			return 0, false
		}
		return r.fastZip.entry(idx).uncompSize, true
	}
	if zf, ok := r.zipFileByClean(clean); ok {
		return zf.UncompressedSize64, true
	}
	return 0, false
}

// materializeStdZip 按需从自研只读ZIP索引器惰性物化标准*zip.Reader与fileIndex，仅供编辑、签章与加密冷路径调用
// 入参: ctx 取消Context, clearFast 物化后是否解绑fastZip防止后续裁剪不同步
// 返回: error 物化或索引错误
func (r *Reader) materializeStdZip(ctx context.Context, clearFast bool) error {
	if r == nil || r.zip != nil || r.fastZip == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	zr, err := r.fastZip.stdZipReader()
	if err != nil {
		return err
	}
	prevZip := r.zip
	prevFast := r.fastZip
	r.zip = zr
	if clearFast {
		r.fastZip = nil
	}
	if err := r.indexPackageContext(ctx); err != nil {
		r.zip = prevZip
		r.fastZip = prevFast
		return err
	}
	return nil
}

// zipFileByClean 按规范化路径从无指针下标索引查回对应*zip.File条目
// 入参: clean 规范化包路径
// 返回: *zip.File 压缩条目, bool 是否命中
func (r *Reader) zipFileByClean(clean string) (*zip.File, bool) {
	if r == nil || r.zip == nil {
		return nil, false
	}
	idx, ok := r.fileIndex[clean]
	if !ok || int(idx) >= len(r.zip.File) {
		return nil, false
	}
	return r.zip.File[idx], true
}

// ensureArchiveLower 为已加载的只读归档与加密源按需构建小写路径索引
func (r *Reader) ensureArchiveLower() {
	if r.archiveLower != nil {
		return
	}
	src := r.encryptedSource()
	if r.fastZip != nil && r.zip == nil {
		r.fastZip.ensureLowerIndex()
		n := r.fastZip.fileCount()
		if n == 0 && src == nil {
			return
		}
		lower := make(map[string]string, n)
		for i := range n {
			recordLowerPath(lower, r.fastZip.name(i))
		}
		if src != nil {
			for _, name := range src.names() {
				recordLowerPath(lower, name)
			}
		}
		r.archiveLower = lower
		return
	}
	if len(r.fileIndex) == 0 && src == nil {
		return
	}
	lower := make(map[string]string, len(r.fileIndex))
	for name := range r.fileIndex {
		recordLowerPath(lower, name)
	}
	if src != nil {
		for _, name := range src.names() {
			recordLowerPath(lower, name)
		}
	}
	r.archiveLower = lower
}

// resolvePackagePath 解析逻辑包内路径对应的实际条目路径，精确匹配优先，忽略大小写仅在匹配唯一时回退
// 入参: name 包内路径
// 返回: string 规范化实际路径
func (r *Reader) resolvePackagePath(name string) string {
	clean := cleanPackagePath(name)
	if !validPackagePath(clean) {
		return clean
	}
	files, memPages, fileNames := r.currentOverlayMaps()
	deleted := r.currentDeleted()
	if _, ok := files[clean]; ok {
		return clean
	}
	if memPages[clean] != nil {
		return clean
	}
	if !deleted[clean] {
		if r.hasArchivePath(clean) {
			return clean
		}
		src := r.encryptedSource()
		if src != nil && src.has(clean) {
			return clean
		}
		if fileNames[clean] {
			return clean
		}
	}
	if !r.compatibility.IgnorePathCase {
		return clean
	}
	src := r.encryptedSource()
	lower := strings.ToLower(clean)
	match := ""
	count := 0
	record := func(candidate string) {
		if candidate == "" {
			return
		}
		if candidate == ambiguousLowerPath {
			count = 2
			return
		}
		if count == 0 {
			match = candidate
			count = 1
		} else if match != candidate {
			count = 2
		}
	}
	if r.fastZip != nil && r.zip == nil {
		if len(deleted) == 0 {
			if idx, amb, ok := r.fastZip.lookupLower(lower); ok {
				if amb {
					count = 2
				} else {
					record(r.fastZip.name(idx))
				}
			}
		} else {
			for i := range r.fastZip.fileCount() {
				candidate := r.fastZip.name(i)
				if !deleted[candidate] && strings.ToLower(candidate) == lower {
					record(candidate)
					if count > 1 {
						return clean
					}
				}
			}
		}
		if src != nil {
			if actual, ok := src.resolve(clean, true); ok && !deleted[actual] {
				record(actual)
			}
		}
	} else if r.archiveLower != nil && len(deleted) == 0 {
		record(r.archiveLower[lower])
	} else {
		for candidate := range r.fileIndex {
			if !deleted[candidate] && strings.ToLower(candidate) == lower {
				record(candidate)
				if count > 1 {
					return clean
				}
			}
		}
		if src != nil {
			if actual, ok := src.resolve(clean, true); ok && !deleted[actual] {
				record(actual)
			}
		}
	}
	if count > 1 {
		return clean
	}
	for candidate := range files {
		if strings.ToLower(candidate) == lower {
			record(candidate)
			if count > 1 {
				return clean
			}
		}
	}
	for candidate, page := range memPages {
		if page != nil && strings.ToLower(candidate) == lower {
			record(candidate)
			if count > 1 {
				return clean
			}
		}
	}
	if count == 1 {
		return match
	}
	return clean
}

// readFile 读取文档内的文件
// 入参: name 文件名
// 返回: []byte 文件内容, error 错误信息
func (r *Reader) readFile(name string) ([]byte, error) {
	data, borrowed, err := r.readFileData(name)
	if borrowed {
		data = bytes.Clone(data)
	}
	return data, err
}

// readFileView 借用已加载文件或读取压缩文件，返回数据不得修改
// 入参: name 文件名
// 返回: []byte 只读文件内容, error 错误信息
func (r *Reader) readFileView(name string) ([]byte, error) {
	data, _, err := r.readFileData(name)
	return data, err
}

// readFileViewPooledContext 读取只读包内文件并复用分档解压缓冲，调用方在解析完成后须调用release归还缓冲
// 入参: ctx 取消Context, name 文件名
// 返回: []byte 只读文件内容, func() 缓冲归还回调, error 读取或取消错误
func (r *Reader) readFileViewPooledContext(ctx context.Context, name string) (data []byte, release func(), err error) {
	return r.readFileViewPooled(ctx, name, true)
}

// readFileViewPooledDetachedContext 读取只读包内文件并直连全局分档解压池，不占用Reader独占暂存缓冲，适用于跨调用托管字节视图
// 入参: ctx 取消Context, loc 文件名
// 返回: []byte 只读文件内容, func() 缓冲归还回调, error 读取或取消错误
func (r *Reader) readFileViewPooledDetachedContext(ctx context.Context, loc string) (data []byte, release func(), err error) {
	return r.readFileViewPooled(ctx, loc, false)
}

// readFileViewPooled 读取只读包内文件并按需选择独占暂存缓冲或全局分档解压池
// 入参: ctx 取消Context, name 文件名, useScratch 是否复用Reader独占暂存缓冲
// 返回: []byte 只读文件内容, func() 缓冲归还回调, error 读取或取消错误
func (r *Reader) readFileViewPooled(ctx context.Context, name string, useScratch bool) (data []byte, release func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, nopZipRelease, err
	}
	clean := r.resolvePackagePath(name)
	files, memPages, _ := r.currentOverlayMaps()
	if data, ok := files[clean]; ok {
		return data, nopZipRelease, nil
	}
	if page := memPages[clean]; page != nil {
		data, err := encodeOFDXMLContext(ctx, func(x *ofdXML) { x.page(*page) })
		return data, nopZipRelease, err
	}
	if r.currentDeleted()[clean] {
		return nil, nopZipRelease, fmt.Errorf("file not found: %s: %w", clean, os.ErrNotExist)
	}
	if r.fastZip != nil && r.zip == nil {
		if idx, ok := r.fastZip.lookup(clean); ok {
			m := r.fastZip.entry(idx).method
			if m == zip.Deflate || m == zip.Store {
				if useScratch {
					return readFastZipPooledWithScratchContext(ctx, r.fastZip, idx, clean, r.entryLimit(), &r.zipReadScratch, &r.zipReadScratchBusy, &r.zipScratchRelease, &r.zipFlate)
				}
				return readFastZipInternal(ctx, r.fastZip, idx, clean, r.entryLimit(), true)
			}
		}
	} else if zf, ok := r.packageFile(clean); ok && (zf.Method == zip.Deflate || zf.Method == zip.Store) {
		if useScratch {
			return readZipFilePooledWithScratchContext(ctx, zf, clean, r.entryLimit(), &r.zipReadScratch, &r.zipReadScratchBusy, &r.zipScratchRelease, &r.zipFlate)
		}
		return readZipFileInternal(ctx, zf, clean, r.entryLimit(), true)
	}
	input, err := r.openFile(clean)
	if err != nil {
		return nil, nopZipRelease, err
	}
	defer input.Close()
	data, err = io.ReadAll(imageInput{ReadCloser: input, ctx: ctx})
	if err != nil {
		return nil, nopZipRelease, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nopZipRelease, err
	}
	return data, nopZipRelease, nil
}

// readFileViewContext 读取包内文件并响应取消，已加载数据直接借用
// 入参: ctx 取消Context, name 文件名
// 返回: []byte 只读文件内容, error 读取或取消错误
func (r *Reader) readFileViewContext(ctx context.Context, name string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	clean := r.resolvePackagePath(name)
	files, memPages, _ := r.currentOverlayMaps()
	if data, ok := files[clean]; ok {
		return data, nil
	}
	if page := memPages[clean]; page != nil {
		return encodeOFDXMLContext(ctx, func(x *ofdXML) { x.page(*page) })
	}
	if r.currentDeleted()[clean] {
		return nil, fmt.Errorf("file not found: %s: %w", clean, os.ErrNotExist)
	}
	if r.fastZip != nil && r.zip == nil {
		if idx, ok := r.fastZip.lookup(clean); ok {
			m := r.fastZip.entry(idx).method
			if m == zip.Deflate || m == zip.Store {
				return readFastZipContext(ctx, r.fastZip, idx, clean, r.entryLimit())
			}
		}
	} else if zf, ok := r.packageFile(clean); ok && (zf.Method == zip.Deflate || zf.Method == zip.Store) {
		return readZipFileContext(ctx, zf, clean, r.entryLimit())
	}
	input, err := r.openFile(clean)
	if err != nil {
		return nil, err
	}
	defer input.Close()
	data, err := io.ReadAll(imageInput{ReadCloser: input, ctx: ctx})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return data, nil
}

// entryLimit 返回单条目最大解压字节数，0或负值表示不限制
// 返回: int64 字节上限
func (r *Reader) entryLimit() int64 {
	if r.runtime != nil {
		return r.runtime.options.MaxEntryBytes
	}
	return defaultMaxEntryBytes
}

// readFileData 统一解析包内路径并区分缓存借用与独立读取
// 入参: name 文件名
// 返回: []byte 文件内容, bool 是否借用缓存, error 错误信息
func (r *Reader) readFileData(name string) ([]byte, bool, error) {
	name = r.resolvePackagePath(name)
	files, memPages, _ := r.currentOverlayMaps()
	if data, ok := files[name]; ok {
		return data, true, nil
	}
	if page := memPages[name]; page != nil {
		data, err := encodeOFDXMLContext(context.Background(), func(x *ofdXML) { x.page(*page) })
		return data, false, err
	}
	if r.currentDeleted()[name] {
		return nil, false, fmt.Errorf("file not found: %s: %w", name, os.ErrNotExist)
	}
	if r.fastZip != nil && r.zip == nil {
		if idx, ok := r.fastZip.lookup(name); ok {
			m := r.fastZip.entry(idx).method
			if m == zip.Deflate || m == zip.Store {
				data, err := readFastZipContext(nil, r.fastZip, idx, name, r.entryLimit())
				return data, false, err
			}
			input, err := r.openFile(name)
			if err != nil {
				return nil, false, err
			}
			defer input.Close()
			data, err := io.ReadAll(input)
			return data, false, err
		}
	} else if zf, ok := r.packageFile(name); ok {
		if zf.Method == zip.Deflate || zf.Method == zip.Store {
			data, err := readZipFileContext(nil, zf, name, r.entryLimit())
			return data, false, err
		}
		input, err := r.openFile(name)
		if err != nil {
			return nil, false, err
		}
		defer input.Close()
		data, err := io.ReadAll(input)
		return data, false, err
	}
	if src := r.encryptedSource(); src != nil && src.has(name) {
		input, err := r.openFile(name)
		if err != nil {
			return nil, false, err
		}
		defer input.Close()
		data, err := io.ReadAll(input)
		return data, false, err
	}
	return nil, false, fmt.Errorf("file not found: %s: %w", name, os.ErrNotExist)
}

// openFile 打开文档内的文件流
// 入参: name 文件名
// 返回: io.ReadCloser 文件流, error 错误信息
func (r *Reader) openFile(name string) (io.ReadCloser, error) {
	name = r.resolvePackagePath(name)
	files, memPages, _ := r.currentOverlayMaps()
	if data, ok := files[name]; ok {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	if page := memPages[name]; page != nil {
		data, err := encodeOFDXMLContext(context.Background(), func(x *ofdXML) { x.page(*page) })
		if err != nil {
			return nil, err
		}
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	if r.currentDeleted()[name] {
		return nil, fmt.Errorf("file not found: %s: %w", name, os.ErrNotExist)
	}
	if r.fastZip != nil && r.zip == nil {
		if idx, ok := r.fastZip.lookup(name); ok {
			rc, err := r.fastZip.open(idx)
			if err != nil {
				return nil, err
			}
			if limit := r.entryLimit(); limit > 0 {
				return &limitedEntryReader{ReadCloser: rc, name: name, remaining: limit, limit: limit}, nil
			}
			return rc, nil
		}
	} else if f, ok := r.packageFile(name); ok {
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		if limit := r.entryLimit(); limit > 0 {
			return &limitedEntryReader{ReadCloser: rc, name: name, remaining: limit, limit: limit}, nil
		}
		return rc, nil
	}
	if src := r.encryptedSource(); src != nil && src.has(name) {
		rc, err := src.open(name)
		if err != nil {
			return nil, err
		}
		if limit := r.entryLimit(); limit > 0 {
			return &limitedEntryReader{ReadCloser: rc, name: name, remaining: limit, limit: limit}, nil
		}
		return rc, nil
	}
	return nil, fmt.Errorf("file not found: %s: %w", name, os.ErrNotExist)
}

// packageFile 获取包内文件
// 入参: name 文件路径
// 返回: *zip.File 压缩包文件, bool 是否存在
func (r *Reader) packageFile(name string) (*zip.File, bool) {
	return r.zipFileByClean(r.resolvePackagePath(name))
}

// hasPackageFile 判断规范化包内路径对应的物理文件是否存在于当前包中
// 入参: name 包内路径
// 返回: bool 是否存在
func (r *Reader) hasPackageFile(name string) bool {
	clean := r.resolvePackagePath(name)
	if clean == "" || clean == "." {
		return false
	}
	files, memPages, _ := r.currentOverlayMaps()
	if _, ok := files[clean]; ok {
		return true
	}
	if memPages[clean] != nil {
		return true
	}
	if r.currentDeleted()[clean] {
		return false
	}
	if r.hasArchivePath(clean) {
		return true
	}
	if src := r.encryptedSource(); src != nil {
		return src.has(clean)
	}
	return false
}

// resourceFileByKind 按资源类别查找文档级声明所在的资源XML路径
// 入参: kind 资源类别，空字符串按标准类别依次匹配, id 资源标识
// 返回: string 资源XML路径, bool 是否命中
func (r *Reader) resourceFileByKind(kind, id string) (string, bool) {
	byKind := r.resourceFilesByKind
	if snap := r.activeLiveSnapshot(); snap != nil {
		byKind = snap.resourceFilesByKind
	}
	switch kind {
	case "Image", "Audio", "Video":
		kind = "MultiMedia"
	case "":
		for _, k := range []string{"Font", "MultiMedia", "ColorSpace", "DrawParam", "CompositeGraphicUnit"} {
			if name, ok := resourceValue(byKind[k], id); ok && name != "" {
				return name, true
			}
		}
		return "", false
	}
	return resourceValue(byKind[kind], id)
}

// loadResContext 加载文档级资源索引并借助批量索引状态以常数时间覆写旧条目
// 入参: ctx 取消Context, resPath 资源路径, state 批量加载状态
// 返回: error 取消错误
func (r *Reader) loadResContext(ctx context.Context, resPath string, state *resLoadState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if resPath == "" {
		return nil
	}
	fullPath := r.ResPath(resPath)
	if r.resourcesRead[fullPath] {
		return nil
	}
	parsed, err := r.parseResFileContext(ctx, fullPath)
	if err != nil || parsed == nil {
		return err
	}
	r.applyParsedRes(parsed, state)
	return ctx.Err()
}

// applyParsedRes 将已解析的资源表原子合并到文档级全局索引与缓存
// 入参: parsed 已解析的资源表, state 批量加载索引状态
func (r *Reader) applyParsedRes(parsed *parsedRes, state *resLoadState) {
	if parsed == nil {
		return
	}
	if r.resFileCache == nil {
		r.resFileCache = make(map[string]*parsedRes)
	}
	r.resFileCache[parsed.path] = parsed
	if r.resourcesRead == nil {
		r.resourcesRead = make(map[string]bool)
	}
	if r.docColorSpaces == nil {
		r.docColorSpaces = &resourceIndex[*ColorSpace]{}
	}
	if r.docMedias == nil {
		r.docMedias = &resourceIndex[MultiMedia]{}
	}
	if r.docResPaths == nil {
		r.docResPaths = &resourceIndex[string]{}
	}
	if r.docFonts == nil {
		r.docFonts = &resourceIndex[*Font]{}
	}
	if r.docDrawParams == nil {
		r.docDrawParams = &resourceIndex[*DrawParam]{}
	}
	if r.docComposites == nil {
		r.docComposites = &resourceIndex[*CompositeGraphicUnit]{}
	}
	if r.colorSpaceCache == nil && len(parsed.colorSpaces.exact) > 0 {
		r.colorSpaceCache = make(map[string]*ColorSpace, len(parsed.colorSpaces.exact))
	}
	mergeResourceIndexOverride(r.docColorSpaces, &parsed.colorSpaces, &state.idxColorSpace)
	mergeMapResourceOverride(r.colorSpaceCache, parsed.colorSpaces.exact, &state.colorSpaces)
	mergeResourceFilesByKind(r, "ColorSpace", parsed.colorSpaces.exact, parsed.path, state)
	if r.mediaCache == nil && len(parsed.medias.exact) > 0 {
		r.mediaCache = make(map[string]MultiMedia, len(parsed.medias.exact))
	}
	mergeResourceIndexOverride(r.docMedias, &parsed.medias, &state.idxMedias)
	mergeMapResourceOverride(r.mediaCache, parsed.medias.exact, &state.medias)
	mergeResourceFilesByKind(r, "MultiMedia", parsed.medias.exact, parsed.path, state)
	if r.resMap == nil && len(parsed.resPaths.exact) > 0 {
		r.resMap = make(map[string]string, len(parsed.resPaths.exact))
	}
	mergeResourceIndexOverride(r.docResPaths, &parsed.resPaths, &state.idxResPaths)
	mergeMapResourceOverride(r.resMap, parsed.resPaths.exact, &state.resPaths)
	if r.fontCache == nil && len(parsed.fonts.exact) > 0 {
		r.fontCache = make(map[string]*Font, len(parsed.fonts.exact))
	}
	mergeResourceIndexOverride(r.docFonts, &parsed.fonts, &state.idxFonts)
	mergeMapResourceOverride(r.fontCache, parsed.fonts.exact, &state.fonts)
	mergeResourceFilesByKind(r, "Font", parsed.fonts.exact, parsed.path, state)
	if r.drawParamCache == nil && len(parsed.drawParams.exact) > 0 {
		r.drawParamCache = make(map[string]*DrawParam, len(parsed.drawParams.exact))
	}
	mergeResourceIndexOverride(r.docDrawParams, &parsed.drawParams, &state.idxDrawParams)
	mergeMapResourceOverride(r.drawParamCache, parsed.drawParams.exact, &state.drawParams)
	mergeResourceFilesByKind(r, "DrawParam", parsed.drawParams.exact, parsed.path, state)
	if r.compositeGraphicUnitCache == nil && len(parsed.composites.exact) > 0 {
		r.compositeGraphicUnitCache = make(map[string]*CompositeGraphicUnit, len(parsed.composites.exact))
	}
	mergeResourceIndexOverride(r.docComposites, &parsed.composites, &state.idxComposites)
	mergeMapResourceOverride(r.compositeGraphicUnitCache, parsed.composites.exact, &state.composites)
	mergeResourceFilesByKind(r, "CompositeGraphicUnit", parsed.composites.exact, parsed.path, state)
	r.resourcesRead[parsed.path] = true
}

// parseResFileContext 解析单个资源文件并接入跨Fork共享有界缓存，不覆写文档级全局映射
// 入参: ctx 取消Context, fullPath 规范化资源文件包内路径
// 返回: *parsedRes 独立资源表, error 读取、解析或取消错误
func (r *Reader) parseResFileContext(ctx context.Context, fullPath string) (*parsedRes, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fullPath = cleanPackagePath(fullPath)
	if fullPath == "" || fullPath == "." {
		return nil, nil
	}
	if r.resFileCache != nil {
		if cached, ok := r.resFileCache[fullPath]; ok {
			return cached, nil
		}
	}
	resolvedPath := r.resolvePackagePath(fullPath)
	_, inFiles := r.currentFiles()[resolvedPath]
	if !inFiles && r.resFiles != nil {
		parsed, err := r.resFiles.load(ctx, fullPath, func() (*parsedRes, int, error) {
			p, cost, decErr := r.decodeResFileContext(ctx, fullPath)
			if decErr != nil {
				return nil, 0, decErr
			}
			if p == nil {
				return nil, 0, errResFileNotExist
			}
			return p, cost, nil
		})
		if errors.Is(err, errResFileNotExist) {
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, err
		}
		if !r.forked && parsed != nil {
			if r.resFileCache == nil {
				r.resFileCache = make(map[string]*parsedRes)
			}
			r.resFileCache[fullPath] = parsed
		}
		return parsed, nil
	}
	parsed, _, err := r.decodeResFileContext(ctx, fullPath)
	if err != nil {
		return nil, err
	}
	if parsed == nil {
		return nil, ctx.Err()
	}
	if r.resFileCache == nil {
		r.resFileCache = make(map[string]*parsedRes)
	}
	r.resFileCache[fullPath] = parsed
	return parsed, nil
}

// preloadDocResContext 在包含多个独立资源文件时并行预解码至共享与局部缓存，保持最终按原声明顺序合并
// 入参: ctx 取消Context, resPaths 资源相对路径列表
// 返回: error 预解码或取消错误
func (r *Reader) preloadDocResContext(ctx context.Context, resPaths []string) error {
	if len(resPaths) < 2 || r.encryptedSource() != nil {
		return nil
	}
	workers := min(conversionWorkers(ctx), 8)
	if workers <= 1 {
		return nil
	}
	unique := make([]string, 0, len(resPaths))
	inFilesFlags := make([]bool, 0, len(resPaths))
	seen := make(map[string]bool, len(resPaths))
	files := r.currentFiles()
	for _, raw := range resPaths {
		if raw == "" {
			continue
		}
		fullPath := cleanPackagePath(r.ResPath(raw))
		if fullPath == "" || fullPath == "." || seen[fullPath] || r.resourcesRead[fullPath] {
			continue
		}
		if r.resFileCache != nil {
			if _, ok := r.resFileCache[fullPath]; ok {
				continue
			}
		}
		_, inFiles := files[r.resolvePackagePath(fullPath)]
		if !inFiles && r.resFiles != nil {
			if cached, ok := r.resFiles.get(fullPath); ok && cached != nil {
				if !r.forked {
					if r.resFileCache == nil {
						r.resFileCache = make(map[string]*parsedRes, len(resPaths))
					}
					r.resFileCache[fullPath] = cached
				}
				continue
			}
		}
		seen[fullPath] = true
		unique = append(unique, fullPath)
		inFilesFlags = append(inFilesFlags, inFiles)
	}
	if len(unique) < 2 {
		return nil
	}
	workers = min(workers, len(unique))
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make([]*parsedRes, len(unique))
	jobs := make(chan int, len(unique))
	for i := range unique {
		jobs <- i
	}
	close(jobs)
	var errMu sync.Mutex
	var firstErr error
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := *r
			local.detachZipScratch()
			defer local.releaseZipScratch()
			for idx := range jobs {
				if runCtx.Err() != nil {
					return
				}
				fullPath := unique[idx]
				var parsed *parsedRes
				var err error
				if !inFilesFlags[idx] && r.resFiles != nil {
					parsed, err = r.resFiles.load(runCtx, fullPath, func() (*parsedRes, int, error) {
						p, cost, decErr := local.decodeResFileContext(runCtx, fullPath)
						if decErr != nil {
							return nil, 0, decErr
						}
						if p == nil {
							return nil, 0, errResFileNotExist
						}
						return p, cost, nil
					})
					if errors.Is(err, errResFileNotExist) {
						parsed, err = nil, nil
					}
				} else {
					parsed, _, err = local.decodeResFileContext(runCtx, fullPath)
				}
				if err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
						cancel()
					}
					errMu.Unlock()
					return
				}
				results[idx] = parsed
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for i, fullPath := range unique {
		if results[i] == nil {
			continue
		}
		if !inFilesFlags[i] && r.resFiles != nil && r.forked {
			continue
		}
		if r.resFileCache == nil {
			r.resFileCache = make(map[string]*parsedRes, len(unique))
		}
		r.resFileCache[fullPath] = results[i]
	}
	return nil
}

// decodeResFileContext 读取并解码单个资源XML为parsedRes结构及其估算成本
// 入参: ctx 取消Context, fullPath 规范化资源文件包内路径
// 返回: *parsedRes 资源表, int 估算成本字节数, error 读取、解析或取消错误
func (r *Reader) decodeResFileContext(ctx context.Context, fullPath string) (*parsedRes, int, error) {
	data, release, err := r.readFileViewPooledContext(ctx, fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, nil
		}
		return nil, 0, fmt.Errorf("failed to read resource %s: %w", fullPath, err)
	}
	dataLen := len(data)
	res, fastOK, fastErr := decodeResFast(ctx, data)
	if fastErr != nil {
		release()
		return nil, 0, fastErr
	}
	if !fastOK {
		decoder := xml.NewDecoder(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx})
		err = decoder.Decode(&res)
	}
	release()
	if err != nil {
		return nil, 0, fmt.Errorf("failed to unmarshal resource %s: %w", fullPath, err)
	}
	parsed := &parsedRes{path: fullPath}
	baseLoc := res.BaseLoc
	for i := range res.ColorSpaces.ColorSpace {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		cs := res.ColorSpaces.ColorSpace[i]
		if cs.Profile != "" {
			cs.Profile = r.resourceLocation(fullPath, baseLoc, cs.Profile)
		}
		parsed.colorSpaces.put(cs.ID, &cs)
	}
	for _, mm := range res.MultiMedias.MultiMedia {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		if mm.MediaFile != "" {
			if finalPath := r.resourceLocation(fullPath, baseLoc, mm.MediaFile); finalPath != "" {
				mm.MediaFile = finalPath
				parsed.medias.put(mm.ID, mm)
				parsed.resPaths.put(mm.ID, finalPath)
			}
		}
	}
	for i := range res.Fonts.Font {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		f := res.Fonts.Font[i]
		if f.FontFile != "" {
			f.FontFile = r.resourceLocation(fullPath, baseLoc, f.FontFile)
		}
		parsed.fonts.put(f.ID, &f)
	}
	for i := range res.DrawParams.DrawParam {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		dp := res.DrawParams.DrawParam[i]
		parsed.drawParams.put(dp.ID, &dp)
	}
	for i := range res.CompositeGraphicUnits.CompositeGraphicUnit {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		cgu := res.CompositeGraphicUnits.CompositeGraphicUnit[i]
		parsed.composites.put(cgu.ID, &cgu)
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	cost := max(estimateParsedResCost(parsed), dataLen*2)
	return parsed, cost, nil
}

// collectPageResourcesContext 收集当前页面或模板页自身的局部资源表
// 入参: ctx 取消Context, fullPath 页面文件路径, content 页面内容
// 返回: []*parsedRes 局部资源列表, error 取消错误
func (r *Reader) collectPageResourcesContext(ctx context.Context, fullPath string, content *PageContent) ([]*parsedRes, error) {
	var list []*parsedRes
	for _, res := range content.PageRes {
		parsed, err := r.parseResFileContext(ctx, resolveResourcePath(fullPath, "", res))
		if err != nil {
			return nil, err
		}
		if parsed != nil {
			list = append(list, parsed)
		}
	}
	return list, ctx.Err()
}

// resolveColorSpaceScoped 按页面局部资源优先查找颜色空间
// 入参: pageResources 页面局部资源, id 资源标识
// 返回: *ColorSpace 颜色空间, bool 是否存在
func (r *Reader) resolveColorSpaceScoped(pageResources []*parsedRes, id string) (*ColorSpace, bool) {
	for i := len(pageResources) - 1; i >= 0; i-- {
		if cs, ok := pageResources[i].colorSpaces.get(id); ok && cs != nil {
			return cs, true
		}
	}
	if r == nil {
		return nil, false
	}
	docColorSpaces, colorSpaceCache := r.docColorSpaces, r.colorSpaceCache
	if snap := r.activeLiveSnapshot(); snap != nil {
		docColorSpaces, colorSpaceCache = snap.docColorSpaces, snap.colorSpaceCache
	}
	if cs, ok := docColorSpaces.get(id); ok && cs != nil {
		return cs, true
	}
	cs, ok := resourceValue(colorSpaceCache, id)
	return cs, ok && cs != nil
}

// resolveResPathScoped 按页面局部资源优先查找媒体路径
// 入参: pageResources 页面局部资源, id 资源标识
// 返回: string 媒体路径, bool 是否存在
func (r *Reader) resolveResPathScoped(pageResources []*parsedRes, id string) (string, bool) {
	for i := len(pageResources) - 1; i >= 0; i-- {
		if p, ok := pageResources[i].resPaths.get(id); ok && p != "" {
			return p, true
		}
	}
	if r == nil {
		return "", false
	}
	docResPaths, resMap := r.docResPaths, r.resMap
	if snap := r.activeLiveSnapshot(); snap != nil {
		docResPaths, resMap = snap.docResPaths, snap.resMap
	}
	if p, ok := docResPaths.get(id); ok && p != "" {
		return p, true
	}
	p, ok := resourceValue(resMap, id)
	return p, ok && p != ""
}

// resolveFontScoped 按页面局部资源优先查找字体定义
// 入参: pageResources 页面局部资源, id 资源标识
// 返回: *Font 字体定义, bool 是否存在
func (r *Reader) resolveFontScoped(pageResources []*parsedRes, id string) (*Font, bool) {
	for i := len(pageResources) - 1; i >= 0; i-- {
		if f, ok := pageResources[i].fonts.get(id); ok && f != nil {
			return f, true
		}
	}
	if r == nil {
		return nil, false
	}
	docFonts, fontCache := r.docFonts, r.fontCache
	if snap := r.activeLiveSnapshot(); snap != nil {
		docFonts, fontCache = snap.docFonts, snap.fontCache
	}
	if f, ok := docFonts.get(id); ok && f != nil {
		return f, true
	}
	f, ok := resourceValue(fontCache, id)
	return f, ok && f != nil
}

// resolveCompositeScoped 按页面局部资源优先查找复合图元定义
// 入参: pageResources 页面局部资源, id 资源标识
// 返回: *CompositeGraphicUnit 复合图元定义, bool 是否存在
func (r *Reader) resolveCompositeScoped(pageResources []*parsedRes, id string) (*CompositeGraphicUnit, bool) {
	for i := len(pageResources) - 1; i >= 0; i-- {
		if unit, ok := pageResources[i].composites.get(id); ok && unit != nil {
			return unit, true
		}
	}
	if r == nil {
		return nil, false
	}
	docComposites, compositeCache := r.currentComposites()
	if unit, ok := docComposites.get(id); ok && unit != nil {
		return unit, true
	}
	unit, ok := resourceValue(compositeCache, id)
	return unit, ok && unit != nil
}

// resolveMediaScoped 按页面局部资源优先查找多媒体定义
// 入参: pageResources 页面局部资源, id 资源标识
// 返回: MultiMedia 多媒体定义, bool 是否存在
func (r *Reader) resolveMediaScoped(pageResources []*parsedRes, id string) (MultiMedia, bool) {
	for i := len(pageResources) - 1; i >= 0; i-- {
		if m, ok := pageResources[i].medias.get(id); ok {
			return m, true
		}
	}
	if r == nil {
		return MultiMedia{}, false
	}
	docMedias, mediaCache := r.docMedias, r.mediaCache
	if snap := r.activeLiveSnapshot(); snap != nil {
		docMedias, mediaCache = snap.docMedias, snap.mediaCache
	}
	if m, ok := docMedias.get(id); ok {
		return m, true
	}
	return resourceValue(mediaCache, id)
}

// resourceLocation 按资源XML所在位置解析文件，文档目录外的共享文件保留绝对路径
// 入参: name 资源XML包内路径, base 资源基准目录, file 文件声明
// 返回: string 可供ResPath解析的文件位置
func (r *Reader) resourceLocation(name, base, file string) string {
	location := resolveResourcePath(name, base, file)
	if location == "" {
		return ""
	}
	if r.compatibility.IgnorePathCase {
		location = r.resolvePackagePath(location)
	}
	root := cleanPackagePath(r.rootDir)
	if root != "." && strings.HasPrefix(location, root+"/") {
		return strings.TrimPrefix(location, root+"/")
	}
	return "/" + location
}

// readPageContent 读取只读页面内容，供库内渲染、导出与文字检索零拷贝复用
// 入参: ctx 取消Context, page 页面对象, textOnly 是否仅用于文字提取, template 是否按模板页读取
// 返回: *PageContent 页面内容, error 错误信息
func (r *Reader) readPageContent(ctx context.Context, page Page, textOnly, template bool) (*PageContent, error) {
	return r.readPageContentReadOnly(ctx, page, textOnly, template)
}

// readPageContentReadOnly 读取只读页面内容，命中缓存时跳过深拷贝直接共享图元切片
// 入参: ctx 取消Context, page 页面对象, textOnly 是否仅用于文字提取, template 是否按模板页读取
// 返回: *PageContent 只读页面内容, error 错误信息
func (r *Reader) readPageContentReadOnly(ctx context.Context, page Page, textOnly, template bool) (*PageContent, error) {
	content, _, err := r.readPageContentInternal(ctx, page, textOnly, template, false, false, false)
	return content, err
}

// readPageContentUncached 无缓存直读只读页面内容，命中已有缓存时复用，未命中时不写入pageContents预算缓存
// 入参: ctx 取消Context, page 页面对象, textOnly 是否仅用于文字提取
// 返回: *PageContent 只读页面内容, error 读取或取消错误
func (r *Reader) readPageContentUncached(ctx context.Context, page Page, textOnly bool) (*PageContent, error) {
	content, _, err := r.readPageContentInternal(ctx, page, textOnly, false, false, true, false)
	return content, err
}

// readPageContentUncachedPooled 使用池化pageContentArena无缓存直读只读页面内容，消费完毕后须调用release归还对象池
// 入参: ctx 取消Context, page 页面对象, textOnly 是否仅用于文字提取
// 返回: *PageContent 只读页面内容, func() 释放回调, error 读取或取消错误
func (r *Reader) readPageContentUncachedPooled(ctx context.Context, page Page, textOnly bool) (*PageContent, func(), error) {
	return r.readPageContentInternal(ctx, page, textOnly, false, false, true, true)
}

// readPageContentByIndexReadOnly 按页面索引读取只读页面内容，避免构造冗余分类切片与深克隆
// 入参: ctx 取消Context, index 页面索引，从0开始, textOnly 是否仅用于文字提取
// 返回: *PageContent 只读页面内容, error 索引、读取或取消错误
func (r *Reader) readPageContentByIndexReadOnly(ctx context.Context, index int, textOnly bool) (*PageContent, error) {
	doc, err := r.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	if index < 0 || index >= len(doc.Pages.Page) {
		return nil, fmt.Errorf("page index %d out of range", index)
	}
	return r.readPageContentReadOnly(ctx, doc.Pages.Page[index], textOnly, false)
}

// activeLiveSnapshot 返回当前阅读器绑定的最新不可变增量快照，已分叉覆写文件层的临时视图返回nil
// 返回: *readerLiveSnapshot 不可变增量快照
func (r *Reader) activeLiveSnapshot() *readerLiveSnapshot {
	if r == nil || r.liveState == nil {
		return nil
	}
	if !r.forked && r.liveSelf != r {
		return nil
	}
	return r.liveState.curr.Load()
}

// captureLiveSnapshot 捕获阅读器当前字段构成不可变增量快照基线
// 返回: readerLiveSnapshot 当前状态快照
func (r *Reader) captureLiveSnapshot() readerLiveSnapshot {
	var templates []TemplatePage
	if r.doc != nil {
		templates = r.doc.CommonData.TemplatePage
	}
	return readerLiveSnapshot{
		memPages:            r.memPages,
		files:               r.files,
		deleted:             r.deleted,
		fileNames:           r.fileNames,
		pageReady:           r.pageReady,
		docFonts:            r.docFonts,
		fontCache:           r.fontCache,
		docMedias:           r.docMedias,
		mediaCache:          r.mediaCache,
		docResPaths:         r.docResPaths,
		resMap:              r.resMap,
		docColorSpaces:      r.docColorSpaces,
		colorSpaceCache:     r.colorSpaceCache,
		docDrawParams:       r.docDrawParams,
		drawParamCache:      r.drawParamCache,
		docComposites:       r.docComposites,
		compositeUnitCache:  r.compositeGraphicUnitCache,
		resourceFilesByKind: r.resourceFilesByKind,
		resourcesRead:       r.resourcesRead,
		templates:           templates,
		pdfDestinations:     r.pdfDestinations,
	}
}

// ensureLiveStore 初始化并返回原子不可变快照存储，供Fork视图共享最新增量状态
// 返回: *readerLiveStore 原子快照存储
func (r *Reader) ensureLiveStore() *readerLiveStore {
	if r == nil {
		return nil
	}
	if r.liveState != nil && (r.forked || r.liveSelf == r) {
		return r.liveState
	}
	store := &readerLiveStore{}
	snap := r.captureLiveSnapshot()
	store.curr.Store(&snap)
	r.liveState = store
	r.liveSelf = r
	return store
}

// publishLiveSnapshot 原子替换增量快照并同步主阅读器字段，无需排空并发Fork读者
// 入参: snap 待发布的增量快照
func (r *Reader) publishLiveSnapshot(snap *readerLiveSnapshot) {
	r.publishLiveSnapshotMode(snap, false, false)
}

// publishLiveSnapshotOverwrite 原子替换增量快照并按需前置递增覆写修订号，消除先发布后递增竞态窗口
// 入参: snap 待发布的增量快照, forceOverwrite 是否强制递增覆写修订号
func (r *Reader) publishLiveSnapshotOverwrite(snap *readerLiveSnapshot, forceOverwrite bool) {
	r.publishLiveSnapshotMode(snap, false, forceOverwrite)
}

// publishAppendOnlyLiveSnapshot 原子替换纯追加渐进快照并保持覆写修订号不变，供渲染器保留旧资源与字体缓存
// 入参: snap 纯追加增量快照
func (r *Reader) publishAppendOnlyLiveSnapshot(snap *readerLiveSnapshot) {
	r.publishLiveSnapshotMode(snap, true, false)
}

// publishLiveSnapshotMode 按是否纯追加模式原子发布增量快照并同步主阅读器字段
// 入参: snap 待发布的增量快照, appendOnly 是否纯追加模式, forceOverwrite 是否强制递增覆写修订号
func (r *Reader) publishLiveSnapshotMode(snap *readerLiveSnapshot, appendOnly, forceOverwrite bool) {
	if r == nil || snap == nil {
		return
	}
	store := r.ensureLiveStore()
	if !appendOnly {
		prevFiles, prevMemPages, prevFonts := r.files, r.memPages, r.fontCache
		if prev := store.curr.Load(); prev != nil {
			prevFiles, prevMemPages, prevFonts = prev.files, prev.memPages, prev.fontCache
		}
		if forceOverwrite || !appendOnlyOverlayFiles(prevFiles, snap.files, r) || !appendOnlyMemPages(prevMemPages, snap.memPages, r) || !appendOnlyFontCache(prevFonts, snap.fontCache) {
			store.overwriteRev.Add(1)
		}
	}
	store.curr.Store(snap)
	r.memPages = snap.memPages
	r.files = snap.files
	r.deleted = snap.deleted
	r.fileNames = snap.fileNames
	r.pageReady = snap.pageReady
	r.docFonts = snap.docFonts
	r.fontCache = snap.fontCache
	r.docMedias = snap.docMedias
	r.mediaCache = snap.mediaCache
	r.docResPaths = snap.docResPaths
	r.resMap = snap.resMap
	r.docColorSpaces = snap.docColorSpaces
	r.colorSpaceCache = snap.colorSpaceCache
	r.docDrawParams = snap.docDrawParams
	r.drawParamCache = snap.drawParamCache
	r.docComposites = snap.docComposites
	r.compositeGraphicUnitCache = snap.compositeUnitCache
	r.resourceFilesByKind = snap.resourceFilesByKind
	r.resourcesRead = snap.resourcesRead
	r.pdfDestinations = snap.pdfDestinations
}

// currentOverlayMaps 单次原子加载获取一致的内存文件、内存页面与文件名映射
// 返回: map[string][]byte 内存文件, map[string]*PageContent 内存页面, map[string]bool 文件名集合
func (r *Reader) currentOverlayMaps() (map[string][]byte, map[string]*PageContent, map[string]bool) {
	if snap := r.activeLiveSnapshot(); snap != nil {
		fileNames := snap.fileNames
		if fileNames == nil {
			fileNames = r.fileNames
		}
		return snap.files, snap.memPages, fileNames
	}
	return r.files, r.memPages, r.fileNames
}

// currentFiles 无锁获取最新内存覆盖文件表
// 返回: map[string][]byte 内存文件表
func (r *Reader) currentFiles() map[string][]byte {
	if snap := r.activeLiveSnapshot(); snap != nil {
		return snap.files
	}
	return r.files
}

// currentDeleted 无锁获取最新逻辑删除墓碑表
// 返回: map[string]bool 逻辑删除表
func (r *Reader) currentDeleted() map[string]bool {
	if snap := r.activeLiveSnapshot(); snap != nil {
		return snap.deleted
	}
	return r.deleted
}

// currentMemPages 无锁获取最新内存直挂页面表
// 返回: map[string]*PageContent 内存页面表
func (r *Reader) currentMemPages() map[string]*PageContent {
	if snap := r.activeLiveSnapshot(); snap != nil {
		return snap.memPages
	}
	return r.memPages
}

// currentPageReady 无锁获取最新页面就绪状态表
// 返回: map[string]bool 页面就绪状态表
func (r *Reader) currentPageReady() map[string]bool {
	if snap := r.activeLiveSnapshot(); snap != nil {
		return snap.pageReady
	}
	return r.pageReady
}

// currentPDFDestinations 无锁获取最新PDF目标语义映射
// 返回: *pdfDestinations 目标映射
func (r *Reader) currentPDFDestinations() *pdfDestinations {
	if snap := r.activeLiveSnapshot(); snap != nil {
		return snap.pdfDestinations
	}
	return r.pdfDestinations
}

// currentDrawParams 无锁获取最新文档级绘制参数索引与缓存表
// 返回: *resourceIndex[*DrawParam] 绘制参数索引, map[string]*DrawParam 绘制参数缓存表
func (r *Reader) currentDrawParams() (*resourceIndex[*DrawParam], map[string]*DrawParam) {
	if r == nil {
		return nil, nil
	}
	if snap := r.activeLiveSnapshot(); snap != nil {
		return snap.docDrawParams, snap.drawParamCache
	}
	return r.docDrawParams, r.drawParamCache
}

// currentComposites 无锁获取最新文档级复合图元索引与缓存表
// 返回: *resourceIndex[*CompositeGraphicUnit] 复合图元索引, map[string]*CompositeGraphicUnit 复合图元缓存表
func (r *Reader) currentComposites() (*resourceIndex[*CompositeGraphicUnit], map[string]*CompositeGraphicUnit) {
	if r == nil {
		return nil, nil
	}
	if snap := r.activeLiveSnapshot(); snap != nil {
		return snap.docComposites, snap.compositeUnitCache
	}
	return r.docComposites, r.compositeGraphicUnitCache
}

// currentTemplates 无锁获取最新文档级模板页声明列表
// 返回: []TemplatePage 模板页声明列表
func (r *Reader) currentTemplates() []TemplatePage {
	if r == nil {
		return nil
	}
	if snap := r.activeLiveSnapshot(); snap != nil && len(snap.templates) > 0 {
		return snap.templates
	}
	if r.doc != nil {
		return r.doc.CommonData.TemplatePage
	}
	return nil
}

// currentFonts 无锁获取最新文档字体索引与缓存映射
// 返回: *resourceIndex[*Font] 字体索引, map[string]*Font 字体缓存表
func (r *Reader) currentFonts() (*resourceIndex[*Font], map[string]*Font) {
	if r == nil {
		return nil, nil
	}
	if snap := r.activeLiveSnapshot(); snap != nil {
		return snap.docFonts, snap.fontCache
	}
	return r.docFonts, r.fontCache
}

// materializeMemPagesContext 将阅读器中仅存于内存直挂表的页面按需编码为XML并写入目标文件表
// 入参: ctx 取消上下文, dst 目标文件字节映射
// 返回: error 编码或取消错误
func (r *Reader) materializeMemPagesContext(ctx context.Context, dst map[string][]byte) error {
	memPages := r.currentMemPages()
	if len(memPages) == 0 {
		return nil
	}
	for name, page := range memPages {
		if page == nil {
			continue
		}
		if _, exists := dst[name]; exists {
			continue
		}
		data, err := encodeOFDXMLContext(ctx, func(x *ofdXML) { x.page(*page) })
		if err != nil {
			return err
		}
		dst[name] = data
	}
	return nil
}

// readPageContentInternal 读取页面内容并按需克隆、绕过缓存写入或启用只读池化分配器
// 入参: ctx 取消Context, page 页面对象, textOnly 是否仅用于文字提取, template 是否按模板页读取, clone 是否深拷贝缓存对象, noCache 未命中时是否跳过写入pageContents缓存, pooled 是否启用池化分配器
// 返回: *PageContent 页面内容, func() 池化分配器释放回调, error 错误信息
func (r *Reader) readPageContentInternal(ctx context.Context, page Page, textOnly, template, clone, noCache, pooled bool) (*PageContent, func(), error) {
	snap := r.activeLiveSnapshot()
	pageReady := r.pageReady
	files := r.files
	memPages := r.memPages
	if snap != nil {
		pageReady = snap.pageReady
		files = snap.files
		memPages = snap.memPages
	}
	if !template && pageReady != nil && !pageReady[page.ID] {
		return nil, nopZipRelease, ErrIncompleteDocument
	}
	if r.doc == nil && r.ofd != nil {
		if _, err := r.docStructureContext(ctx); err != nil {
			return nil, nopZipRelease, err
		}
	}
	fullPath := r.ResPath(page.BaseLoc)
	resolvedPath := r.resolvePackagePath(fullPath)
	fileData, inFiles := files[resolvedPath]
	var content PageContent
	var err error
	arenaRelease := nopZipRelease
	if !template && memPages != nil && !inFiles && memPages[resolvedPath] != nil {
		direct := memPages[resolvedPath]
		if clone {
			content, err = clonePageContentWithTyped(ctx, *direct)
			if err != nil {
				return nil, nopZipRelease, err
			}
		} else {
			content = *direct
		}
	} else if noCache {
		hit := false
		if r.pageContents != nil && !inFiles {
			if aid := r.effectiveArchiveID(); aid != 0 {
				key := pageContentKey{archiveID: aid, path: resolvedPath, textOnly: textOnly}
				if cached, ok := r.pageContents.get(key); ok {
					content, hit = cached, true
				} else {
					key.typed = true
					if cached, ok := r.pageContents.get(key); ok {
						content, hit = cached, true
					}
				}
			}
		}
		if !hit {
			decodeRaw := func(raw []byte) {
				if pooled && !clone {
					content, arenaRelease, err = decodePageContentPooled(ctx, raw, textOnly)
				} else {
					content, err = decodePageContent(ctx, raw, textOnly, clone)
				}
			}
			if inFiles {
				decodeRaw(fileData)
			} else if raw, release, ok := r.pageRawCache.take(resolvedPath); ok {
				decodeRaw(raw)
				release()
			} else {
				data, release, readErr := r.readFileViewPooledContext(ctx, resolvedPath)
				if readErr != nil {
					return nil, nopZipRelease, readErr
				}
				decodeRaw(data)
				release()
			}
		}
	} else {
		if r.pageContents == nil {
			r.pageContents = newRenderCache[pageContentKey, PageContent](r.runtime, defaultPageContentCacheBytes)
		}
		maxCacheData := min(maxPageContentCacheXMLBytes, max(0, (r.pageContents.limit-4096)/4))
		loadCached := func(key pageContentKey, loader func(typed bool) (PageContent, int, error)) (PageContent, error) {
			var parsed PageContent
			var loadErr error
			if !clone {
				typedKey := key
				typedKey.typed = true
				if cached, ok := r.pageContents.get(typedKey); ok {
					parsed = cached
				} else {
					parsed, loadErr = r.pageContents.load(ctx, key, func() (PageContent, int, error) {
						return loader(false)
					})
				}
			} else {
				parsed, loadErr = r.pageContents.load(ctx, key, func() (PageContent, int, error) {
					return loader(true)
				})
			}
			if loadErr != nil {
				return PageContent{}, loadErr
			}
			if clone {
				return clonePageContentWithTyped(ctx, parsed)
			}
			return parsed, nil
		}
		if r.hasArchive() && r.archiveID != 0 && !inFiles {
			uncompSize, ok := r.archiveUncompressedSize(resolvedPath)
			if !ok {
				return nil, nopZipRelease, fmt.Errorf("file not found: %s: %w", resolvedPath, os.ErrNotExist)
			}
			if uncompSize > uint64(maxCacheData) {
				if raw, release, ok := r.pageRawCache.take(resolvedPath); ok {
					content, err = decodePageContent(ctx, raw, textOnly, clone)
					release()
				} else {
					data, release, readErr := r.readFileViewPooledContext(ctx, resolvedPath)
					if readErr != nil {
						return nil, nopZipRelease, readErr
					}
					content, err = decodePageContent(ctx, data, textOnly, clone)
					release()
				}
			} else {
				key := pageContentKey{archiveID: r.archiveID, path: resolvedPath, textOnly: textOnly, typed: clone}
				content, err = loadCached(key, func(typed bool) (PageContent, int, error) {
					if raw, release, ok := r.pageRawCache.take(resolvedPath); ok {
						defer release()
						decoded, decErr := decodePageContent(ctx, raw, textOnly, typed)
						return decoded, len(raw)*4 + 4096, decErr
					}
					data, release, readErr := r.readFileViewPooledContext(ctx, resolvedPath)
					if readErr != nil {
						return PageContent{}, 0, readErr
					}
					defer release()
					decoded, decErr := decodePageContent(ctx, data, textOnly, typed)
					return decoded, len(data)*4 + 4096, decErr
				})
			}
		} else if !inFiles && r.encryptedSource() != nil {
			eid := r.effectiveArchiveID()
			if eid == 0 && !r.forked {
				eid = r.ensureEncArchiveID()
			}
			if eid == 0 || maxCacheData <= 0 {
				data, release, readErr := r.readFileViewPooledContext(ctx, resolvedPath)
				if readErr != nil {
					return nil, nopZipRelease, readErr
				}
				content, err = decodePageContent(ctx, data, textOnly, clone)
				release()
			} else {
				key := pageContentKey{archiveID: eid, path: resolvedPath, textOnly: textOnly, typed: clone}
				content, err = loadCached(key, func(typed bool) (PageContent, int, error) {
					data, release, readErr := r.readFileViewPooledContext(ctx, resolvedPath)
					if readErr != nil {
						return PageContent{}, 0, readErr
					}
					defer release()
					decoded, decErr := decodePageContent(ctx, data, textOnly, typed)
					if decErr != nil {
						return PageContent{}, 0, decErr
					}
					if len(data) > maxCacheData {
						return decoded, r.pageContents.limit + 1, nil
					}
					return decoded, len(data)*4 + 4096, nil
				})
			}
		} else if inFiles {
			if len(fileData) > maxCacheData {
				content, err = decodePageContent(ctx, fileData, textOnly, clone)
			} else {
				key := pageContentKey{
					archiveID:   r.effectiveArchiveID(),
					memOverride: true,
					memDigest:   sha256.Sum256(fileData),
					path:        resolvedPath,
					textOnly:    textOnly,
					typed:       clone,
				}
				content, err = loadCached(key, func(typed bool) (PageContent, int, error) {
					decoded, decErr := decodePageContent(ctx, fileData, textOnly, typed)
					return decoded, len(fileData)*4 + 4096, decErr
				})
			}
		} else if raw, release, ok := r.pageRawCache.take(resolvedPath); ok {
			content, err = decodePageContent(ctx, raw, textOnly, clone)
			release()
		} else {
			data, release, readErr := r.readFileViewPooledContext(ctx, resolvedPath)
			if readErr != nil {
				return nil, nopZipRelease, readErr
			}
			content, err = decodePageContent(ctx, data, textOnly, clone)
			release()
		}
	}
	if err != nil {
		arenaRelease()
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nopZipRelease, err
		}
		return nil, nopZipRelease, fmt.Errorf("failed to unmarshal page content: %w", err)
	}
	content.ID = page.ID
	var areaTemplates []Template
	if !template {
		areaTemplates = content.Template
	}
	content.pageResources, err = r.collectPageResourcesContext(ctx, fullPath, &content)
	if err != nil {
		arenaRelease()
		return nil, nopZipRelease, err
	}
	content.Area, err = r.resolvePageAreaContext(ctx, content.Area, areaTemplates)
	if err != nil {
		arenaRelease()
		return nil, nopZipRelease, err
	}
	if !template && !textOnly {
		if r.doc == nil || r.doc.Annotations != "" || len(r.annots) > 0 || len(r.pageAnnotFiles) > 0 {
			if _, err := r.pageAnnotationsContext(ctx, page.ID); err != nil {
				arenaRelease()
				return nil, nopZipRelease, err
			}
		} else {
			r.annotIndexLoaded = true
		}
		if r.doc == nil || r.doc.Signatures != "" || len(r.stamps) > 0 || len(r.pendingStamps) > 0 {
			if err := r.ensurePageStampsContext(ctx, page.ID); err != nil {
				arenaRelease()
				return nil, nopZipRelease, err
			}
		} else {
			r.sigIndexLoaded = true
		}
	}
	if err := ctx.Err(); err != nil {
		arenaRelease()
		return nil, nopZipRelease, err
	}
	return &content, arenaRelease, nil
}

// readPageHeader 读取页面区域、模板引用和资源声明
// 入参: page 页面对象
// 返回: PageContent 页面头部, error 错误信息
func (r *Reader) readPageHeader(page Page) (PageContent, error) {
	return r.readPageHeaderContext(context.Background(), page)
}

// readPageHeaderContext 读取并缓存页面头部，取消时不缓存部分结果
// 入参: ctx 取消Context, page 页面对象
// 返回: PageContent 页面头部, error 读取、解析或取消错误
func (r *Reader) readPageHeaderContext(ctx context.Context, page Page) (PageContent, error) {
	if err := ctx.Err(); err != nil {
		return PageContent{}, err
	}
	name := r.resolvePackagePath(r.ResPath(page.BaseLoc))
	if content, ok := r.pageHeaderCache[name]; ok {
		return content, nil
	}
	fileData, inFiles := r.currentFiles()[name]
	if content, ok := r.pageHeaders.get(name, fileData, inFiles); ok {
		return content, nil
	}
	var content PageContent
	var err error
	if inFiles {
		if fast, ok, ferr := parsePageHeaderFast(ctx, fileData); ferr != nil {
			return PageContent{}, ferr
		} else if ok {
			content = fast
		} else {
			content, err = parsePageHeaderReaderContext(ctx, bytes.NewReader(fileData))
		}
	} else if r.hasArchive() && r.currentMemPages()[name] == nil && !r.currentDeleted()[name] {
		scanner := pageHeaderScannerPool.Get().(*pageHeaderScanner)
		content, err = scanner.parse(ctx, r, name, r.pageRawCache != nil)
		scanner.close()
		pageHeaderScannerPool.Put(scanner)
	} else {
		content, err = r.parsePageHeaderStreamContext(ctx, name)
	}
	if err != nil {
		return PageContent{}, err
	}
	if r.pageHeaders == nil {
		r.pageHeaders = newPageHeaderStore(defaultPageHeaderCacheLimit)
	}
	var source []byte
	if inFiles {
		source = fileData
	}
	r.pageHeaders.put(name, content, source)
	return content, nil
}

// preloadPageHeadersContext 并行预读未缓存的页面头部并写入共享缓存
// 入参: ctx 取消Context, pages 待预读页面列表
// 返回: error 取消错误
func (r *Reader) preloadPageHeadersContext(ctx context.Context, pages []Page) error {
	return r.preloadPageHeadersModeContext(ctx, pages, false)
}

// preloadExportPageHeadersContext 为多页导出并行预读页面头部，超大批量导出跳过16MiB原始页流滞留
// 入参: ctx 取消Context, pages 待导出页面列表
// 返回: error 取消错误
func (r *Reader) preloadExportPageHeadersContext(ctx context.Context, pages []Page) error {
	return r.preloadPageHeadersModeContext(ctx, pages, len(pages) <= 256)
}

// preloadPageHeadersModeContext 按是否缓存原始页流并行预读页面头部
// 入参: ctx 取消Context, pages 待预读页面列表, cacheRaw 是否在有界预算内保留单次解压页流
// 返回: error 取消错误
func (r *Reader) preloadPageHeadersModeContext(ctx context.Context, pages []Page, cacheRaw bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rootDir := strings.TrimPrefix(strings.ReplaceAll(r.rootDir, "\\", "/"), "/")
	names := make([]string, len(pages))
	for i, page := range pages {
		names[i] = r.resolvePackagePath(resPathFast(r, rootDir, page.BaseLoc))
	}
	return r.preloadPageHeaderNamesModeContext(ctx, names, cacheRaw)
}

// preloadPageHeaderNamesContext 按规范化路径列表并行预读未缓存的页面头部
// 入参: ctx 取消Context, pageNames 规范化包内路径列表
// 返回: error 取消错误
func (r *Reader) preloadPageHeaderNamesContext(ctx context.Context, pageNames []string) error {
	return r.preloadPageHeaderNamesModeContext(ctx, pageNames, false)
}

// preloadPageHeaderNamesModeContext 按规范化路径列表预读页面头部并按需填充单次解压滑动窗口，覆盖小文档与大文档
// 入参: ctx 取消Context, pageNames 规范化包内路径列表, cacheRaw 是否在有界预算内缓存原始页流
// 返回: error 取消错误
func (r *Reader) preloadPageHeaderNamesModeContext(ctx context.Context, pageNames []string, cacheRaw bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(pageNames) == 0 {
		return nil
	}
	workers := runtime.GOMAXPROCS(0)
	if r.runtime != nil && r.runtime.options.Parallelism > 0 && r.runtime.options.Parallelism < workers {
		workers = r.runtime.options.Parallelism
	}
	seen := make(map[string]bool, len(pageNames))
	names := make([]string, 0, len(pageNames))
	store := r.pageHeaders
	if store != nil {
		store.mu.Lock()
	}
	files := r.currentFiles()
	for _, name := range pageNames {
		name = r.resolvePackagePath(name)
		if name == "" || seen[name] {
			continue
		}
		if _, cached := r.pageHeaderCache[name]; cached {
			continue
		}
		if store != nil && store.hasLocked(name, files) {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	if store != nil {
		store.mu.Unlock()
	}
	if len(names) == 0 {
		return nil
	}
	if cacheRaw && len(names) > 256 {
		cacheRaw = false
	}
	if r.pageHeaders == nil {
		r.pageHeaders = newPageHeaderStore(defaultPageHeaderCacheLimit)
	}
	if cacheRaw && r.hasArchive() && r.pageRawCache == nil {
		r.pageRawCache = &pageRawStore{limit: defaultPageRawCacheBytes}
	}
	contents := make([]PageContent, len(names))
	valid := make([]bool, len(names))
	if workers <= 1 || len(names) < 8 {
		scanner := pageHeaderScannerPool.Get().(*pageHeaderScanner)
		defer func() {
			scanner.close()
			pageHeaderScannerPool.Put(scanner)
		}()
		for i, name := range names {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if content, err := scanner.parse(ctx, r, name, cacheRaw); err == nil {
				contents[i] = content
				valid[i] = true
			}
		}
	} else {
		if maxW := max(2, len(names)/4); workers > maxW {
			workers = maxW
		}
		chunk := min(32, max(1, len(names)/(workers*2)))
		var next atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				scanner := pageHeaderScannerPool.Get().(*pageHeaderScanner)
				defer func() {
					scanner.close()
					pageHeaderScannerPool.Put(scanner)
				}()
				for {
					start := int(next.Add(int64(chunk)) - int64(chunk))
					if start >= len(names) || ctx.Err() != nil {
						return
					}
					end := min(start+chunk, len(names))
					for idx := start; idx < end; idx++ {
						if ctx.Err() != nil {
							return
						}
						if content, err := scanner.parse(ctx, r, names[idx], cacheRaw); err == nil {
							contents[idx] = content
							valid[idx] = true
						}
					}
				}
			}()
		}
		wg.Wait()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.pageHeaders.putBatch(names, contents, valid, files)
	return nil
}

// parsePageHeaderStreamContext 流式解析单个页面头部，不修改共享缓存
// 入参: ctx 取消Context, name 规范化包内路径
// 返回: PageContent 页面头部, error 读取、解析或取消错误
func (r *Reader) parsePageHeaderStreamContext(ctx context.Context, name string) (PageContent, error) {
	if err := ctx.Err(); err != nil {
		return PageContent{}, err
	}
	f, err := r.openFile(name)
	if err != nil {
		return PageContent{}, err
	}
	defer f.Close()
	return parsePageHeaderReaderContext(ctx, imageInput{ReadCloser: f, ctx: ctx})
}

// resolvePageArea 解析页面区域的继承关系
// 入参: area 页面区域, templates 模板引用
// 返回: PageArea 页面区域, error 错误信息
func (r *Reader) resolvePageArea(area PageArea, templates []Template) (PageArea, error) {
	return r.resolvePageAreaContext(context.Background(), area, templates)
}

// resolvePageAreaContext 按页面、模板页和文档公共数据顺序解析页面区域继承，读取过程中响应取消
// 入参: ctx 取消Context, area 页面区域, templates 模板引用
// 返回: PageArea 页面区域, error 读取或取消错误
func (r *Reader) resolvePageAreaContext(ctx context.Context, area PageArea, templates []Template) (PageArea, error) {
	if err := ctx.Err(); err != nil {
		return PageArea{}, err
	}
	if strings.TrimSpace(area.PhysicalBox) != "" || r.doc == nil {
		return area, nil
	}
	templatesList := r.currentTemplates()
	for _, ref := range templates {
		for _, template := range templatesList {
			if err := ctx.Err(); err != nil {
				return PageArea{}, err
			}
			if !sameResourceID(template.ID, ref.TemplateID) {
				continue
			}
			content, err := r.readPageHeaderContext(ctx, Page{BaseLoc: template.BaseLoc})
			if err != nil {
				return PageArea{}, err
			}
			area = mergePageArea(area, content.Area)
			if strings.TrimSpace(area.PhysicalBox) != "" {
				return area, nil
			}
			break
		}
	}
	return mergePageArea(area, r.doc.CommonData.PageArea), nil
}

// readDocumentPartContext 读取并解析文档关联文件，传递取消信号到文件读取和XML解码
// 入参: ctx 取消Context, loc 文件位置, value 文档结构
// 返回: string 文件路径, error 读取、解析或取消错误
func (r *Reader) readDocumentPartContext(ctx context.Context, loc string, value any) (string, error) {
	fullPath := r.ResPath(strings.TrimSpace(loc))
	data, release, err := r.readFileViewPooledContext(ctx, fullPath)
	if err != nil {
		return "", err
	}
	decoder := xml.NewDecoder(imageInput{ReadCloser: io.NopCloser(bytes.NewReader(data)), ctx: ctx})
	err = decoder.Decode(value)
	release()
	if err != nil {
		return "", fmt.Errorf("failed to unmarshal %s: %w", path.Base(fullPath), err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return fullPath, nil
}

// UnmarshalXML 按文档命名空间读取页面列表，跳过其他文档结构和扩展
// 入参: d XML解码器, start 起始节点
// 返回: error 解析错误
func (list *documentPageList) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	if start.Name.Local != "Document" {
		return fmt.Errorf("expected Document root, got %s", start.Name.Local)
	}
	*list = documentPageList{}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		if node.Name.Local == "Pages" {
			return d.DecodeElement(&list.Pages, &node)
		}
		return d.Skip()
	})
}

// Read 读取数据并累计单条目解压字节数
// 入参: data 目标缓冲
// 返回: int 读取字节数, error 读取或超限错误
func (l *limitedEntryReader) Read(data []byte) (int, error) {
	if int64(len(data)) > l.remaining+1 {
		data = data[:l.remaining+1]
	}
	n, err := l.ReadCloser.Read(data)
	l.remaining -= int64(n)
	if l.remaining < 0 {
		return n, fmt.Errorf("package entry %s (%d bytes): %w", l.name, l.limit, ErrEntryTooLarge)
	}
	return n, err
}

// initLocked 在持锁状态下初始化有界LRU底层表并校验上限
// 入参: hint 初始容量提示
func (s *pageHeaderStore) initLocked(hint int) {
	if s.limit <= 0 {
		s.limit = defaultPageHeaderCacheLimit
	}
	if s.index == nil {
		initCap := min(max(hint, 16), s.limit)
		s.index = make(map[string]int, initCap)
		s.nodes = make([]pageHeaderEntry, 0, initCap)
		s.head = -1
		s.tail = -1
		s.items = nil
	}
}

// hasLocked 在持锁状态下检查指定路径页面头部是否已有效命中缓存
// 入参: name 规范化包内路径, files 内存覆盖文件映射
// 返回: bool 是否命中有效缓存
func (s *pageHeaderStore) hasLocked(name string, files map[string][]byte) bool {
	if s.index == nil {
		return false
	}
	idx, ok := s.index[name]
	if !ok {
		return false
	}
	entry := &s.nodes[idx]
	fileData, inFiles := files[name]
	return !inFiles && entry.source == nil || inFiles && sameByteSlice(entry.source, fileData)
}

// moveToFrontLocked 在持锁状态下将节点移动到双向链表头部
// 入参: idx 节点下标
func (s *pageHeaderStore) moveToFrontLocked(idx int) {
	if idx == s.head {
		return
	}
	node := &s.nodes[idx]
	if node.prev >= 0 {
		s.nodes[node.prev].next = node.next
	}
	if node.next >= 0 {
		s.nodes[node.next].prev = node.prev
	} else {
		s.tail = node.prev
	}
	node.prev = -1
	node.next = s.head
	if s.head >= 0 {
		s.nodes[s.head].prev = idx
	} else {
		s.tail = idx
	}
	s.head = idx
}

// putLocked 在持锁状态下写入或刷新条目并在超出容量上限时淘汰最久未使用节点
// 入参: name 规范化包内路径, content 页面头部, source 内存覆盖字节切片
func (s *pageHeaderStore) putLocked(name string, content PageContent, source []byte) {
	if idx, ok := s.index[name]; ok {
		s.nodes[idx].content = content
		s.nodes[idx].source = source
		s.moveToFrontLocked(idx)
		return
	}
	var idx int
	if len(s.index) >= s.limit && s.tail >= 0 {
		idx = s.tail
		old := &s.nodes[idx]
		delete(s.index, old.name)
		s.tail = old.prev
		if s.tail >= 0 {
			s.nodes[s.tail].next = -1
		} else {
			s.head = -1
		}
		*old = pageHeaderEntry{name: name, content: content, source: source, prev: -1, next: s.head}
	} else if n := len(s.free); n > 0 {
		idx = s.free[n-1]
		s.free = s.free[:n-1]
		s.nodes[idx] = pageHeaderEntry{name: name, content: content, source: source, prev: -1, next: s.head}
	} else {
		idx = len(s.nodes)
		s.nodes = append(s.nodes, pageHeaderEntry{name: name, content: content, source: source, prev: -1, next: s.head})
	}
	if s.head >= 0 {
		s.nodes[s.head].prev = idx
	} else {
		s.tail = idx
	}
	s.head = idx
	s.index[name] = idx
}

// mergeFromMap 将旧局部页面头部缓存并入共享LRU，保留已有条目并遵守上限
// 入参: cache 局部页面头部缓存, resolveSource 来源字节解析回调
func (s *pageHeaderStore) mergeFromMap(cache map[string]PageContent, resolveSource func(string) []byte) {
	if s == nil || len(cache) == 0 {
		return
	}
	s.mu.Lock()
	s.initLocked(len(cache))
	for name, content := range cache {
		if _, exists := s.index[name]; !exists {
			s.putLocked(name, content, resolveSource(name))
		}
	}
	s.mu.Unlock()
}

// get 按路径与内存覆盖状态查询页面头部缓存，命中时刷新LRU顺序
// 入参: name 规范化包内路径, fileData 内存文件字节, inFiles 是否存在内存覆盖
// 返回: PageContent 页面头部, bool 是否命中
func (s *pageHeaderStore) get(name string, fileData []byte, inFiles bool) (PageContent, bool) {
	if s == nil {
		return PageContent{}, false
	}
	s.mu.Lock()
	idx, ok := s.index[name]
	if !ok {
		s.mu.Unlock()
		return PageContent{}, false
	}
	entry := &s.nodes[idx]
	if !inFiles && entry.source == nil || inFiles && sameByteSlice(entry.source, fileData) {
		content := entry.content
		s.moveToFrontLocked(idx)
		s.mu.Unlock()
		return content, true
	}
	s.mu.Unlock()
	return PageContent{}, false
}

// put 写入单个页面头部缓存条目并在超限时按LRU淘汰
// 入参: name 规范化包内路径, content 页面头部, source 内存覆盖字节切片
func (s *pageHeaderStore) put(name string, content PageContent, source []byte) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.initLocked(16)
	s.putLocked(name, content, source)
	s.mu.Unlock()
}

// putBatch 批量写入预读完成的页面头部缓存条目并严格限制常驻条目上限
// 入参: names 路径列表, contents 页面头部列表, valid 有效标记列表, files 内存覆盖映射
func (s *pageHeaderStore) putBatch(names []string, contents []PageContent, valid []bool, files map[string][]byte) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.initLocked(len(names))
	start := 0
	if len(names) > s.limit {
		start = len(names) - s.limit
	}
	for i := start; i < len(names); i++ {
		if valid[i] {
			name := names[i]
			var source []byte
			if data, ok := files[name]; ok {
				source = data
			}
			s.putLocked(name, contents[i], source)
		}
	}
	s.mu.Unlock()
}

// canFit 快速判断当前滑动窗口预算是否允许收纳指定大小的页面原始字节
// 入参: size 预期解压字节数
// 返回: bool 是否允许收纳
func (s *pageRawStore) canFit(size int) bool {
	return s != nil && size > 0 && size <= maxPageRawCacheEntryBytes && s.used.Load()+int64(size) <= s.limit
}

// put 在有界内存预算内写入已校验CRC32的池化原始页面XML缓冲，未收纳时由调用方归还缓冲
// 入参: name 规范化包内路径, handle 池化缓冲句柄, size 有效字节数
// 返回: bool 是否写入成功
func (s *pageRawStore) put(name string, handle *zipReadBufHandle, size int) bool {
	if s == nil || handle == nil || size <= 0 || size > maxPageRawCacheEntryBytes || size > len(handle.buf) {
		return false
	}
	s.mu.Lock()
	if s.items == nil {
		s.items = make(map[string]pageRawEntry)
	}
	delta := int64(size)
	prev, hadPrev := s.items[name]
	if hadPrev {
		delta -= int64(prev.size)
	}
	cur := s.used.Load()
	if cur+delta > s.limit {
		s.mu.Unlock()
		return false
	}
	s.items[name] = pageRawEntry{handle: handle, size: size}
	s.used.Store(cur + delta)
	s.mu.Unlock()
	if hadPrev && prev.handle != nil {
		prev.handle.put()
	}
	return true
}

// take 取出并删除缓存中的池化原始页面XML字节及释放回调，实时释放滑动窗口预算
// 入参: name 规范化包内路径
// 返回: []byte 完整原始字节, func() 归还池回调, bool 是否命中
func (s *pageRawStore) take(name string) ([]byte, func(), bool) {
	if s == nil || s.used.Load() == 0 {
		return nil, nopZipRelease, false
	}
	s.mu.Lock()
	entry, ok := s.items[name]
	if ok {
		delete(s.items, name)
		s.used.Add(-int64(entry.size))
	}
	s.mu.Unlock()
	if !ok || entry.handle == nil {
		return nil, nopZipRelease, false
	}
	return entry.handle.buf[:entry.size], entry.handle.release, true
}

// clear 清空所有待消费的原始页面XML缓存并全部归还分档缓冲池
func (s *pageRawStore) clear() {
	if s == nil || s.used.Load() == 0 {
		return
	}
	s.mu.Lock()
	for _, entry := range s.items {
		if entry.handle != nil {
			entry.handle.put()
		}
	}
	clear(s.items)
	s.used.Store(0)
	s.mu.Unlock()
}

// parseFastHeader 复用单工作协程的fastXMLScanner无反射解析页面头部
// 入参: ctx 取消Context, data 页面前导或完整UTF-8字节
// 返回: PageContent 页面头部, bool 是否完成快速解析, error 取消错误
func (s *pageHeaderScanner) parseFastHeader(ctx context.Context, data []byte) (PageContent, bool, error) {
	if s.xml == nil {
		s.xml = fastXMLScannerPool.Get().(*fastXMLScanner)
	}
	content, ok, err := parsePageHeaderFastWith(ctx, s.xml, data)
	s.xml.ctx = nil
	s.xml.data = nil
	return content, ok, err
}

// parse 解析单个页面头部，优先复用解压器与无反射扫描器解析，并在预算内缓存单次解压页流
// 入参: ctx 取消Context, r 阅读器, name 规范化包内路径, cacheRaw 是否在预算内缓存整页原始字节
// 返回: PageContent 页面头部, error 读取、解析或取消错误
func (s *pageHeaderScanner) parse(ctx context.Context, r *Reader, name string, cacheRaw bool) (PageContent, error) {
	if err := ctx.Err(); err != nil {
		return PageContent{}, err
	}
	actual := r.resolvePackagePath(name)
	if _, inFiles := r.currentFiles()[actual]; !inFiles && r.currentMemPages()[actual] == nil && !r.currentDeleted()[actual] {
		var method uint16
		var compSize, uncompSize uint64
		var wantCRC uint32
		var openRaw func() (io.Reader, error)
		var readStoreFull func([]byte) error
		hasEntry := false
		if r.fastZip != nil && r.zip == nil {
			if idx, ok := r.fastZip.lookup(actual); ok {
				ent := r.fastZip.entry(idx)
				method = ent.method
				if method == zip.Deflate || method == zip.Store {
					compSize = ent.compSize
					uncompSize = ent.uncompSize
					wantCRC = ent.crc32
					openRaw = func() (io.Reader, error) { return r.fastZip.openRaw(idx) }
					readStoreFull = func(dst []byte) error { return readFastZipStoreFull(ctx, r.fastZip, idx, dst) }
					hasEntry = true
				}
			}
		} else if zf, ok := r.packageFile(actual); ok && (zf.Method == zip.Deflate || zf.Method == zip.Store) {
			method = zf.Method
			compSize = zf.CompressedSize64
			uncompSize = zf.UncompressedSize64
			wantCRC = zf.CRC32
			openRaw = zf.OpenRaw
			hasEntry = true
		}
		if hasEntry {
			if cacheRaw && r.pageRawCache != nil && uncompSize > 0 && uncompSize <= maxPageRawCacheEntryBytes {
				limit := r.entryLimit()
				if (limit <= 0 || uncompSize <= uint64(limit)) && r.pageRawCache.canFit(int(uncompSize)) && (method == zip.Deflate || compSize == uncompSize) {
					size := int(uncompSize)
					handle := acquireZipReadBuf(size)
					if handle != nil {
						full := handle.buf[:size]
						validFull := false
						if method == zip.Store && readStoreFull != nil {
							rerr := readStoreFull(full)
							validFull = rerr == nil && crc32.ChecksumIEEE(full) == wantCRC
						} else if raw, openErr := openRaw(); openErr == nil {
							if method == zip.Store {
								_, rerr := io.ReadFull(raw, full)
								validFull = rerr == nil && crc32.ChecksumIEEE(full) == wantCRC
							} else {
								if s.flate == nil {
									s.flate = gfxgo.AcquireFlateReader(raw)
								} else {
									_ = s.flate.Reset(raw, nil)
								}
								if _, rerr := io.ReadFull(s.flate, full); rerr == nil {
									var probe [1]byte
									pn, perr := s.flate.Read(probe[:])
									validFull = pn == 0 && perr == io.EOF && crc32.ChecksumIEEE(full) == wantCRC
								}
							}
						}
						if validFull {
							if content, fastOK, ferr := s.parseFastHeader(ctx, full); ferr != nil {
								handle.put()
								return PageContent{}, ferr
							} else if fastOK {
								if !r.pageRawCache.put(actual, handle, size) {
									handle.put()
								}
								return content, nil
							}
							content, perr := parsePageHeaderReaderContext(ctx, bytes.NewReader(full))
							if perr != nil || !r.pageRawCache.put(actual, handle, size) {
								handle.put()
							}
							return content, perr
						}
						handle.put()
					}
				}
			}
			if len(s.buf) == 0 {
				s.buf = make([]byte, 4096)
			}
			if raw, openErr := openRaw(); openErr == nil {
				var reader io.Reader = raw
				if method == zip.Deflate {
					if s.flate == nil {
						s.flate = gfxgo.AcquireFlateReader(raw)
					} else {
						_ = s.flate.Reset(raw, nil)
					}
					reader = s.flate
				}
				n, readErr := readHeaderPrefix(reader, s.buf)
				if readErr == nil || readErr == io.EOF {
					head := s.buf[:n]
					if content, fastOK, ferr := s.parseFastHeader(ctx, head); ferr != nil {
						return PageContent{}, ferr
					} else if fastOK {
						return content, nil
					}
				}
			}
		}
	}
	return r.parsePageHeaderStreamContext(ctx, name)
}

// close 归还复用的高速解压器与快速XML扫描器至全局池
func (s *pageHeaderScanner) close() {
	if s.flate != nil {
		gfxgo.ReleaseFlateReader(s.flate)
		s.flate = nil
	}
	if s.xml != nil {
		resetHeaderFastScanner(s.xml)
		if cap(s.xml.scratchCodes) <= 1024 && cap(s.xml.scratchPending) <= 1024 && cap(s.xml.attrPool) <= 512 {
			fastXMLScannerPool.Put(s.xml)
		}
		s.xml = nil
	}
}

// get 查询与当前不可变归档匹配的最大标识缓存
// 入参: archiveID 压缩归档标识, encrypted 加密源指针
// 返回: uint64 最大标识, bool 是否命中
func (c *archiveMaxIDCache) get(archiveID uint64, encrypted *encryptedPackageSource) (uint64, bool) {
	if c == nil || (archiveID == 0 && encrypted == nil) {
		return 0, false
	}
	c.mu.RLock()
	ok := c.ready && c.archiveID == archiveID && c.encrypted == encrypted
	value := c.maxID
	c.mu.RUnlock()
	return value, ok
}

// put 缓存当前不可变归档扫描完成的最大标识
// 入参: archiveID 压缩归档标识, encrypted 加密源指针, value 最大标识
func (c *archiveMaxIDCache) put(archiveID uint64, encrypted *encryptedPackageSource, value uint64) {
	if c == nil || (archiveID == 0 && encrypted == nil) {
		return
	}
	c.mu.Lock()
	c.archiveID = archiveID
	c.encrypted = encrypted
	c.maxID = value
	c.ready = true
	c.mu.Unlock()
}

// put 将解压缓冲句柄归还对应档位对象池，防止重复归还
func (h *zipReadBufHandle) put() {
	if !h.inUse.CompareAndSwap(true, false) {
		return
	}
	zipReadBufPools[h.tier].Put(h)
}

// lookupNS 按命名空间栈自顶向下解析前缀对应的URI，未绑定前缀返回空值与false
// 入参: prefix 前缀字节切片
// 返回: string 命名空间URI, bool 是否已绑定
func (s *fastDocScanner) lookupNS(prefix []byte) (string, bool) {
	if len(prefix) == 3 && prefix[0] == 'x' && prefix[1] == 'm' && prefix[2] == 'l' {
		return XMLNamespace, true
	}
	for i := len(s.ns) - 1; i >= 0; i-- {
		if len(s.ns[i].prefix) == len(prefix) && (len(prefix) == 0 || s.ns[i].prefix == string(prefix)) {
			return s.ns[i].uri, true
		}
	}
	if len(prefix) == 0 {
		return "", true
	}
	return "", false
}

// popNS 恢复命名空间栈到进入当前元素前的标记深度
// 入参: mark 栈深度标记
func (s *fastDocScanner) popNS(mark int) {
	if mark <= len(s.ns) {
		s.ns = s.ns[:mark]
	}
}

// skipWS 跳过XML空白字节
func (s *fastDocScanner) skipWS() {
	d := s.data
	p := s.pos
	n := len(d)
	for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
		p++
	}
	s.pos = p
}

// skipComment 跳过XML注释体并校验注释体内不含非法双连字符
// 返回: bool 是否正常闭合
func (s *fastDocScanner) skipComment() bool {
	idx := bytes.Index(s.data[s.pos:], []byte("-->"))
	if idx < 0 {
		return false
	}
	if bytes.Contains(s.data[s.pos:s.pos+idx], []byte("--")) {
		return false
	}
	s.pos += idx + 3
	return true
}

// skipPI 跳过XML处理指令并在xml声明含非UTF-8编码时返回false触发回退
// 返回: bool 是否允许继续快速扫描
func (s *fastDocScanner) skipPI() bool {
	start := s.pos
	idx := bytes.Index(s.data[start:], []byte("?>"))
	if idx < 0 {
		return false
	}
	body := s.data[start : start+idx]
	s.pos = start + idx + 2
	if len(body) >= 3 && (body[0] == 'x' || body[0] == 'X') && (body[1] == 'm' || body[1] == 'M') && (body[2] == 'l' || body[2] == 'L') {
		if len(body) == 3 || isXMLSpace(body[3]) {
			if ei := bytes.Index(body, []byte("encoding")); ei >= 0 {
				rest := body[ei+8:]
				eq := bytes.IndexByte(rest, '=')
				if eq < 0 {
					return false
				}
				rest = bytes.TrimLeft(rest[eq+1:], " \t\r\n")
				if len(rest) < 2 || (rest[0] != '"' && rest[0] != '\'') {
					return false
				}
				end := bytes.IndexByte(rest[1:], rest[0])
				if end < 0 {
					return false
				}
				enc := strings.ToLower(strings.TrimSpace(string(rest[1 : 1+end])))
				if enc != "" && enc != "utf-8" && enc != "utf8" {
					return false
				}
			}
		}
	}
	return true
}

// skipTrailingMisc 校验文档根闭合后尾部仅含合法空白、注释或处理指令
// 返回: bool 尾部是否合法
func (s *fastDocScanner) skipTrailingMisc() bool {
	for {
		s.skipWS()
		if s.pos >= len(s.data) {
			return true
		}
		if s.data[s.pos] != '<' {
			return false
		}
		if s.pos+4 <= len(s.data) && s.data[s.pos+1] == '!' && s.data[s.pos+2] == '-' && s.data[s.pos+3] == '-' {
			s.pos += 4
			if !s.skipComment() {
				return false
			}
			continue
		}
		if s.pos+2 <= len(s.data) && s.data[s.pos+1] == '?' {
			s.pos += 2
			if !s.skipPI() {
				return false
			}
			continue
		}
		return false
	}
}

// nextStartTag 跳过前导空白、注释与处理指令并解析下一个起始标签
// 入参: extractPage 是否提取Page元素的ID与BaseLoc属性
// 返回: fastDocTag 标签描述, bool 是否成功
func (s *fastDocScanner) nextStartTag(extractPage bool) (fastDocTag, bool) {
	for {
		s.skipWS()
		if s.pos >= len(s.data) || s.data[s.pos] != '<' {
			return fastDocTag{}, false
		}
		if s.pos+4 <= len(s.data) && s.data[s.pos+1] == '!' && s.data[s.pos+2] == '-' && s.data[s.pos+3] == '-' {
			s.pos += 4
			if !s.skipComment() {
				return fastDocTag{}, false
			}
			continue
		}
		if s.pos+2 <= len(s.data) && s.data[s.pos+1] == '?' {
			s.pos += 2
			if !s.skipPI() {
				return fastDocTag{}, false
			}
			continue
		}
		if s.pos+1 >= len(s.data) || s.data[s.pos+1] == '/' || s.data[s.pos+1] == '!' {
			return fastDocTag{}, false
		}
		return s.parseStartTag(s.pos, extractPage)
	}
}

// nextChildOrEnd 在父元素体内扫描下一个直接子起始标签或匹配父元素的结束标签
// 入参: parentFullName 父元素完整标签名, extractPage 是否提取Page属性
// 返回: int 标签起始偏移, fastDocTag 子标签, bool 是否为子标签, bool 扫描是否成功
func (s *fastDocScanner) nextChildOrEnd(parentFullName []byte, extractPage bool) (int, fastDocTag, bool, bool) {
	s.steps++
	if s.steps&4095 == 0 {
		if s.ctx.Err() != nil {
			return 0, fastDocTag{}, false, false
		}
	}
	d := s.data
	n := len(d)
	for s.pos < n {
		lt := bytes.IndexByte(d[s.pos:], '<')
		if lt < 0 {
			return 0, fastDocTag{}, false, false
		}
		if lt > 0 && !validFastXMLCharData(d[s.pos:s.pos+lt]) {
			return 0, fastDocTag{}, false, false
		}
		s.pos += lt
		if s.pos+1 >= n {
			return 0, fastDocTag{}, false, false
		}
		next := d[s.pos+1]
		if next == '/' {
			endStart := s.pos + 2
			gt := bytes.IndexByte(d[endStart:], '>')
			if gt < 0 {
				return 0, fastDocTag{}, false, false
			}
			endName := trimRightASCIIWhitespace(d[endStart : endStart+gt])
			if !bytes.Equal(endName, parentFullName) {
				return 0, fastDocTag{}, false, false
			}
			s.pos = endStart + gt + 1
			return 0, fastDocTag{}, false, true
		}
		if next == '!' {
			if s.pos+4 <= n && d[s.pos+2] == '-' && d[s.pos+3] == '-' {
				s.pos += 4
				if !s.skipComment() {
					return 0, fastDocTag{}, false, false
				}
				continue
			}
			if s.pos+9 <= n && bytes.Equal(d[s.pos:s.pos+9], []byte("<![CDATA[")) {
				idx := bytes.Index(d[s.pos+9:], []byte("]]>"))
				if idx < 0 {
					return 0, fastDocTag{}, false, false
				}
				s.pos += 9 + idx + 3
				continue
			}
			return 0, fastDocTag{}, false, false
		}
		if next == '?' {
			s.pos += 2
			if !s.skipPI() {
				return 0, fastDocTag{}, false, false
			}
			continue
		}
		startPos := s.pos
		tag, ok := s.parseStartTag(startPos, extractPage)
		if !ok {
			return 0, fastDocTag{}, false, false
		}
		return startPos, tag, true, true
	}
	return 0, fastDocTag{}, false, false
}

// parseStartTag 从'<'位置解析标签名、命名空间绑定与属性，按需零分配提取Page属性并校验重复属性与良构性
// 入参: startPos '<'所在偏移, extractPage 是否提取Page的ID与BaseLoc属性
// 返回: fastDocTag 标签信息, bool 是否合法
func (s *fastDocScanner) parseStartTag(startPos int, extractPage bool) (fastDocTag, bool) {
	d := s.data
	n := len(d)
	p := startPos + 1
	if p >= n || !validFastXMLNameStart(d[p]) {
		return fastDocTag{}, false
	}
	nameStart := p
	colon := -1
	for p < n {
		c := d[p]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
			break
		}
		if c == ':' {
			if colon >= 0 {
				return fastDocTag{}, false
			}
			colon = p
		} else if c == '<' || c == '"' || c == '\'' || c == '=' || c < 0x20 {
			return fastDocTag{}, false
		}
		p++
	}
	if p == nameStart || p >= n {
		return fastDocTag{}, false
	}
	fullName := d[nameStart:p]
	var prefix, local []byte
	if colon >= 0 {
		prefix = d[nameStart:colon]
		local = d[colon+1 : p]
		if len(prefix) == 0 || len(local) == 0 || !validFastXMLNameStart(local[0]) {
			return fastDocTag{}, false
		}
	} else {
		local = fullName
	}
	nsMark := len(s.ns)
	var seenAttrs [8][]byte
	seenCount := 0
	var idRaw, locRaw []byte
	var hasID, hasLoc, selfEnd bool
	needSpace := false
	for {
		wsStart := p
		for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
			p++
		}
		if p >= n {
			return fastDocTag{}, false
		}
		if d[p] == '>' {
			p++
			break
		}
		if d[p] == '/' {
			if p+1 >= n || d[p+1] != '>' {
				return fastDocTag{}, false
			}
			selfEnd = true
			p += 2
			break
		}
		if needSpace && p == wsStart {
			return fastDocTag{}, false
		}
		if !validFastXMLNameStart(d[p]) {
			return fastDocTag{}, false
		}
		aStart := p
		aColon := -1
		for p < n {
			c := d[p]
			if c == '=' || c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '>' || c == '/' {
				break
			}
			if c == ':' {
				if aColon >= 0 {
					return fastDocTag{}, false
				}
				aColon = p
			} else if c == '<' || c == '"' || c == '\'' || c < 0x20 {
				return fastDocTag{}, false
			}
			p++
		}
		aEnd := p
		for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
			p++
		}
		if aEnd == aStart || p >= n || d[p] != '=' {
			return fastDocTag{}, false
		}
		p++
		for p < n && (d[p] == ' ' || d[p] == '\t' || d[p] == '\n' || d[p] == '\r') {
			p++
		}
		if p >= n || (d[p] != '"' && d[p] != '\'') {
			return fastDocTag{}, false
		}
		quote := d[p]
		p++
		vStart := p
		end := bytes.IndexByte(d[vStart:], quote)
		if end < 0 {
			return fastDocTag{}, false
		}
		val := d[vStart : vStart+end]
		p = vStart + end + 1
		hasAmp := false
		for _, b := range val {
			if b == '<' || b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
				return fastDocTag{}, false
			}
			if b == '&' {
				hasAmp = true
			}
		}
		needSpace = true
		fullAttr := d[aStart:aEnd]
		if seenCount >= len(seenAttrs) {
			return fastDocTag{}, false
		}
		for i := 0; i < seenCount; i++ {
			if bytes.Equal(seenAttrs[i], fullAttr) {
				return fastDocTag{}, false
			}
		}
		seenAttrs[seenCount] = fullAttr
		seenCount++
		if aColon >= 0 {
			aPrefix := d[aStart:aColon]
			aLocal := d[aColon+1 : aEnd]
			if len(aPrefix) == 0 || len(aLocal) == 0 || !validFastXMLNameStart(aLocal[0]) {
				return fastDocTag{}, false
			}
			if len(aPrefix) == 5 && string(aPrefix) == "xmlns" {
				uri, ok := decodeXMLAttrValue(val)
				if !ok {
					return fastDocTag{}, false
				}
				s.ns = append(s.ns, fastXMLNSBinding{prefix: string(aLocal), uri: uri})
				continue
			}
			if len(aPrefix) != 3 || aPrefix[0] != 'x' || aPrefix[1] != 'm' || aPrefix[2] != 'l' {
				return fastDocTag{}, false
			}
			if hasAmp {
				if _, ok := decodeXMLAttrValue(val); !ok {
					return fastDocTag{}, false
				}
			}
			continue
		}
		aLocal := d[aStart:aEnd]
		if len(aLocal) == 5 && string(aLocal) == "xmlns" {
			uri, ok := decodeXMLAttrValue(val)
			if !ok {
				return fastDocTag{}, false
			}
			s.ns = append(s.ns, fastXMLNSBinding{prefix: "", uri: uri})
			continue
		}
		if extractPage && len(aLocal) == 2 && aLocal[0] == 'I' && aLocal[1] == 'D' {
			idRaw = val
			hasID = true
		} else if extractPage && len(aLocal) == 7 && string(aLocal) == "BaseLoc" {
			locRaw = val
			hasLoc = true
		} else if hasAmp {
			if _, ok := decodeXMLAttrValue(val); !ok {
				return fastDocTag{}, false
			}
		}
	}
	space, bound := s.lookupNS(prefix)
	if !bound {
		return fastDocTag{}, false
	}
	s.pos = p
	return fastDocTag{
		fullName: fullName,
		prefix:   prefix,
		local:    local,
		space:    space,
		selfEnd:  selfEnd,
		nsMark:   nsMark,
		idRaw:    idRaw,
		locRaw:   locRaw,
		hasID:    hasID,
		hasLoc:   hasLoc,
	}, true
}

// skipElement 严格校验并跳过已打开元素的全部子树直至匹配的闭合标签
// 入参: fullName 当前打开元素的完整标签名
// 返回: bool 是否正常闭合
func (s *fastDocScanner) skipElement(fullName []byte) bool {
	if s.pos+len(fullName)+3 <= len(s.data) && s.data[s.pos] == '<' && s.data[s.pos+1] == '/' {
		endStart := s.pos + 2
		if bytes.HasPrefix(s.data[endStart:], fullName) {
			after := endStart + len(fullName)
			for after < len(s.data) && isXMLSpace(s.data[after]) {
				after++
			}
			if after < len(s.data) && s.data[after] == '>' {
				s.pos = after + 1
				return true
			}
		}
	}
	type skipFrame struct {
		name   []byte
		nsMark int
	}
	stack := make([]skipFrame, 1, 8)
	stack[0] = skipFrame{name: fullName, nsMark: len(s.ns)}
	d := s.data
	n := len(d)
	for len(stack) > 0 {
		s.steps++
		if s.steps&4095 == 0 {
			if s.ctx.Err() != nil {
				return false
			}
		}
		lt := bytes.IndexByte(d[s.pos:], '<')
		if lt < 0 {
			return false
		}
		if lt > 0 && !validFastXMLCharData(d[s.pos:s.pos+lt]) {
			return false
		}
		s.pos += lt
		if s.pos+1 >= n {
			return false
		}
		next := d[s.pos+1]
		if next == '/' {
			endStart := s.pos + 2
			gt := bytes.IndexByte(d[endStart:], '>')
			if gt < 0 {
				return false
			}
			endName := trimRightASCIIWhitespace(d[endStart : endStart+gt])
			top := stack[len(stack)-1]
			if !bytes.Equal(endName, top.name) {
				return false
			}
			s.popNS(top.nsMark)
			stack = stack[:len(stack)-1]
			s.pos = endStart + gt + 1
			continue
		}
		if next == '!' {
			if s.pos+4 <= n && d[s.pos+2] == '-' && d[s.pos+3] == '-' {
				s.pos += 4
				if !s.skipComment() {
					return false
				}
				continue
			}
			if s.pos+9 <= n && bytes.Equal(d[s.pos:s.pos+9], []byte("<![CDATA[")) {
				idx := bytes.Index(d[s.pos+9:], []byte("]]>"))
				if idx < 0 {
					return false
				}
				s.pos += 9 + idx + 3
				continue
			}
			return false
		}
		if next == '?' {
			s.pos += 2
			if !s.skipPI() {
				return false
			}
			continue
		}
		tag, ok := s.parseStartTag(s.pos, false)
		if !ok {
			return false
		}
		if tag.selfEnd {
			s.popNS(tag.nsMark)
		} else {
			if len(stack) >= 256 {
				return false
			}
			stack = append(stack, skipFrame{name: tag.fullName, nsMark: tag.nsMark})
		}
	}
	return true
}

// scanPages 零反射高速扫描Pages节点下的全部Page条目，按容量预估与单块字符串Arena消除十万页扩容与零散堆分配
// 入参: pagesTag Pages起始标签, countOnly 是否仅统计页数
// 返回: Pages 页面列表, int 页面数量, bool 是否成功完成快速扫描
func (s *fastDocScanner) scanPages(pagesTag fastDocTag, countOnly bool) (Pages, int, bool) {
	if pagesTag.selfEnd {
		return Pages{}, 0, true
	}
	var spans []fastPageSpan
	var arena strings.Builder
	if !countOnly {
		rem := len(s.data) - s.pos
		est := min(max(4, rem/56), 1<<20)
		spans = make([]fastPageSpan, 0, est)
		if rem > 64 {
			arena.Grow(min(rem*5/8+64, 32<<20))
		}
	}
	count := 0
	for {
		_, tag, isChild, ok := s.nextChildOrEnd(pagesTag.fullName, true)
		if !ok {
			return Pages{}, 0, false
		}
		if !isChild {
			break
		}
		isPage := len(tag.local) == 4 && tag.local[0] == 'P' && tag.local[1] == 'a' && tag.local[2] == 'g' && tag.local[3] == 'e'
		if !isPage || !ofdXMLChildSpace(pagesTag.space, tag.space) {
			if !tag.selfEnd && !s.skipElement(tag.fullName) {
				return Pages{}, 0, false
			}
			s.popNS(tag.nsMark)
			continue
		}
		if !tag.selfEnd && !s.skipElement(tag.fullName) {
			return Pages{}, 0, false
		}
		s.popNS(tag.nsMark)
		if countOnly {
			if tag.hasID {
				if bytes.IndexByte(tag.idRaw, '&') >= 0 {
					if _, ok := decodeXMLAttrValue(tag.idRaw); !ok {
						return Pages{}, 0, false
					}
				}
			}
			if tag.hasLoc {
				if bytes.IndexByte(tag.locRaw, '&') >= 0 {
					if _, ok := decodeXMLAttrValue(tag.locRaw); !ok {
						return Pages{}, 0, false
					}
				}
			}
			count++
			continue
		}
		var sp fastPageSpan
		if tag.hasID {
			var ok bool
			sp.idOff, sp.idLen, ok = appendXMLAttrToBuilder(&arena, tag.idRaw)
			if !ok {
				return Pages{}, 0, false
			}
		}
		if tag.hasLoc {
			var ok bool
			sp.locOff, sp.locLen, ok = appendXMLAttrToBuilder(&arena, tag.locRaw)
			if !ok {
				return Pages{}, 0, false
			}
		}
		spans = append(spans, sp)
		count++
	}
	if countOnly || len(spans) == 0 {
		return Pages{}, count, true
	}
	packed := arena.String()
	pages := make([]Page, len(spans))
	for i, sp := range spans {
		var p Page
		if sp.idLen > 0 {
			p.ID = packed[sp.idOff : sp.idOff+sp.idLen]
		}
		if sp.locLen > 0 {
			p.BaseLoc = packed[sp.locOff : sp.locOff+sp.locLen]
		}
		pages[i] = p
	}
	return Pages{Page: pages}, len(pages), true
}
