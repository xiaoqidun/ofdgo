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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"hash/maphash"
	"image"
	"io"
	"maps"
	"math"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	"github.com/xiaoqidun/pdfgo"
)

// pdfInputBlockShift与pdfInputCacheSlots控制本地文件PDF随机读取的固定块只读页缓存规格(32KB×16槽=512KB)
const (
	pdfInputBlockShift = 15
	pdfInputBlockSize  = 1 << pdfInputBlockShift
	pdfInputCacheSlots = 16
	pdfInputPassBytes  = 4096
)

// pdfObjectChunkLimit限制导入暂存片段容量，pdfWarningPageLimit限制同类告警的页级展开条数
const (
	pdfObjectChunkLimit = 1024
	pdfWarningPageLimit = 8
)

// ErrPDFPassword 表示PDF需要正确的用户或所有者密码
var ErrPDFPassword = errors.New("pdf password required")

// pdfInputCacheSlot 保存单个32KB只读页缓存槽的并发锁、块索引与数据切片
type pdfInputCacheSlot struct {
	mu     sync.RWMutex
	block  int64
	length int
	data   []byte
}

// pdfInputPageCache 为非内存PDF输入提供并发安全的512KB直接映射只读页缓存，折叠小块ReadFile系统调用
type pdfInputPageCache struct {
	input *Input
	size  int64
	slots [pdfInputCacheSlots]pdfInputCacheSlot
}

// pdfDualMapHash 使用双种子maphash实现轻量级hash.Hash接口，用于进程内颜色空间与页面内容高速去重
type pdfDualMapHash struct {
	h1 maphash.Hash
	h2 maphash.Hash
}

// pdfWarningKey 按页码和原始消息聚合重复告警
type pdfWarningKey struct {
	page    int
	message string
}

// pdfWarningEntry 保存带重复计数的原始告警，供并发与注解合并使用
type pdfWarningEntry struct {
	diagnostic Diagnostic
	count      int
}

// pdfWarningState 保存告警聚合快照，支持页面取消或收尾失败时完整回滚
type pdfWarningState struct {
	length int
	total  int
	counts []int
}

// PDFFileSpecification 描述PDF引用的外部文件，不自动访问网络或本地路径
type PDFFileSpecification struct {
	Name        string
	Description string
	FileSystem  string
}

// PDFFileResolver 由调用方按文件说明读取外部文件字节
type PDFFileResolver func(context.Context, PDFFileSpecification) ([]byte, error)

// PDFReference 描述PDF引用表单的目标文件、页面选择及文件标识
// HasPageLabel为true时按PageLabel选择页面，否则使用从0开始的PageIndex
type PDFReference struct {
	File         PDFFileSpecification
	PageIndex    int64
	PageLabel    string
	HasPageLabel bool
	ID           [][]byte
}

// PDFReferenceSource 提供外部引用PDF的原始字节及可选解密参数
// Data为空时按PDF标准保留代理外观
type PDFReferenceSource struct {
	Data         []byte
	Password     []byte
	PasswordUTF8 bool
}

// PDFReferenceResolver 由调用方按引用描述提供外部目标PDF数据
type PDFReferenceResolver func(context.Context, PDFReference) (PDFReferenceSource, error)

// pdfImport 按页转换PDF，实例需串行使用，输入源由调用方持有至Close
// 页面阅读快照独立于后续转换，Finish完成全局结构后交付独立编辑文档
// 转换失败后可用Reset重建，输入及回调在会话存续期间须保持有效
type pdfImport struct {
	input             *Input
	inputCache        *pdfInputPageCache
	importer          *pdfImporter
	options           ImportOptions
	docID             string
	encryptionOptions *EncryptionOptions
	ready             []bool
	dupTemplates      map[int]string
	pageCompositeMeta map[int]pdfPageCompositeMeta
	syncMu            *sync.RWMutex
	live              *pdfLiveReader
	targetSync        *pdfLiveReader
	workerPool        *pdfPageWorkerPool
	err               error
	navigationPending bool
	finished          bool
	transferred       bool
	oneShot           bool
	streamSink        *pdfStreamOFDSink
}

// pdfHubExtFontKey 唯一标识共享中心中的外部引用字体声明
type pdfHubExtFontKey struct {
	name    string
	family  string
	charset string
	bold    bool
	italic  bool
}

// pdfHubResource 保存文档级原子分配最终ID的共享字体或图像资源，供跨工作协程零重映射复用
type pdfHubResource struct {
	id           string
	isFont       bool
	isExtFont    bool
	isImage      bool
	parsedFont   *FontResource
	fontMetrics  FontMetrics
	extFont      *Font
	fontChecksum [32]byte
	imgData      []byte
	imgSize      image.Point
	imgFormat    string
	imgChecksum  [32]byte
	optimized    CompressionOptions
	hasOptimized bool
}

// pdfSharedResHub 维护文档级原子递增ID分配器与并发安全全局字体/图像去重表，消除并行工作协程每页清表与全量remapGraphicObjects
type pdfSharedResHub struct {
	nextID      atomic.Uint64
	mu          sync.Mutex
	fontsByKey  map[editorResourceKey]*pdfHubResource
	extFonts    map[pdfHubExtFontKey]*pdfHubResource
	imagesByKey map[editorResourceKey]*pdfHubResource
	byID        map[string]*pdfHubResource
	synced      map[string]bool
}

// pdfPageWorker 保存可复用的PDF并发页面转换工作协程上下文及主编辑器资源映射表
type pdfPageWorker struct {
	slot       int
	input      *pdfWorkerInput
	reader     *pdfgo.Reader
	renderer   *Renderer
	editor     *Editor
	importer   *pdfImporter
	idMap      map[string]string
	serialOnly bool
	dirty      atomic.Bool
}

// pdfPageWorkerPool 管理常驻可复用的PDF并发页面转换工作槽，消除高频小批量翻页的冷启动与字体重复注册
type pdfPageWorkerPool struct {
	workers []*pdfPageWorker
}

// pdfDestUndoEntry 保存单条PDF目标映射的增量回滚记录
type pdfDestUndoEntry struct {
	key     pdfDestKey
	prev    PDFDestinationTarget
	existed bool
}

// pdfPageUndoLog 记录单页PDF转换或提交期间增量追加的映射键，取消时逆向回滚
type pdfPageUndoLog struct {
	destHad                 bool
	destEntries             []pdfDestUndoEntry
	attachmentIDs           []pdfAttachmentKey
	mediaResources          []pdfMediaFileKey
	mediaInstances          []pdfMediaInstanceKey
	modelAttachments        []*pdfgo.Stream
	fontWarnings            []string
	halftoneWarnings        []*pdfgo.Halftone
	halftoneWarningMessages []string
	isolatedGroupImages     []pdfIsolatedGroupKey
	renditionsHad           bool
	renditionMedia          []pdfgo.Reference
}

// pdfPageCommitTx 保存单页提交前的轻量回滚快照与增量回滚日志
type pdfPageCommitTx struct {
	savedPage          PageContent
	savedSource        *editorSource
	savedOwnedReader   *Reader
	savedOwnedOwner    *Editor
	savedOwnedTx       *EditorChanges
	savedOrigins       map[string]*editorObjectOrigin
	savedUsedRefs      bool
	savedReport        ImportReport
	savedWarnings      pdfWarningState
	hadBodyCounts      bool
	savedStructure     pdfStructureSnapshot
	savedPendingAnnots int
	savedPendingAux    int
	undo               pdfPageUndoLog
}

// pdfPendingPageAnnotation 暂存批量转换期间单页已准备好的注解XML与逻辑结构绑定
type pdfPendingPageAnnotation struct {
	editorIdx int
	data      []byte
	bindings  []pdfStructureObjectBinding
}

// pdfImportConfig 配置PDF内部按需选页下推与一次性导入行为
type pdfImportConfig struct {
	pages     []int
	pageRange string
	oneShot   bool
}

// pdfPreparedImageMeta 传递工作Goroutine已完成预处理的图像尺寸、格式与摘要
type pdfPreparedImageMeta struct {
	size     image.Point
	format   string
	checksum [32]byte
}

// pdfLiveReader 维护渐进PDF转换的常驻增量阅读器状态，采用写时复制兼容并发只读视图
type pdfLiveReader struct {
	mu             sync.RWMutex
	reader         *Reader
	syncedResCount int
	syncedPages    map[int]bool
	readyPages     map[string]bool
	sourceFiles    map[string][]byte
	syncedDestLen  int
	syncedOutlines []byte
	pageLocs       map[string]bool
	docResPath     string
}

// pdfImportInput 将输入读取绑定到当前转换上下文，非内存源自动启用32KB×16槽只读页缓存
type pdfImportInput struct {
	input    *Input
	cache    *pdfInputPageCache
	importer *pdfImporter
}

// pdfImporter 保存单次转换的对象与资源状态
type pdfImporter struct {
	runtime                 *Runtime
	ctx                     context.Context
	reader                  *pdfgo.Reader
	editor                  *Editor
	renderer                *Renderer
	report                  ImportReport
	matrix                  pdfgo.Matrix
	patternOffset           pdfgo.Point
	page                    int
	editorPage              int
	pageActionPage          int
	fontIDs                 map[*pdfgo.Font]string
	fonts                   map[*pdfgo.Font]*pdfImportedFont
	fontsByRef              map[pdfSharedFontRefKey]pdfWorkerRefFont
	fontPrograms            map[pdfFontProgramKey]*pdfImportedFont
	fontEmptyUnicode        map[*pdfgo.Font]map[uint64]struct{}
	symbolFonts             map[*pdfgo.Font]*pdfImportedFont
	externalFonts           map[string]*Font
	glyphUnitBounds         map[pdfGlyphBoundsKey]pdfCachedGlyphBounds
	glyphWarnings           map[pdfGlyphWarnKey]error
	ephemeral               bool
	resourceOwners          []*Editor
	fontWarnings            map[string]bool
	clipTexts               map[*pdfgo.TextClip]pdfClipTextEntry
	textOrigins             map[*pdfgo.ReplacementText]pdfObjectOrigin
	clipPaths               *renderCache[[32]byte, pdfClipPath]
	cmykSpace               string
	rgbSpace                string
	iccSpaces               map[pdfICCKey]string
	mergedColorSpaces       map[[32]byte]string
	pageBodyCounts          map[int][3]int
	objects                 *pdfObjectBuffer
	deferObjects            *pdfObjectBuffer
	structureBindings       *pdfStructureBindings
	annotationBindings      []pdfStructureObjectBinding
	formResources           *pdfFormCache
	validation              *editorValidation
	pages                   map[pdfgo.Reference]*pdfgo.Page
	pageOrder               []*pdfgo.Page
	pageIDs                 map[pdfgo.Reference]string
	pageIndexes             map[pdfgo.Reference]int
	selectedOnly            bool
	sourcePages             map[pdfgo.Reference]bool
	prunedAction            bool
	workerImageChecksums    map[string][32]byte
	workerFontChecksums     map[string][32]byte
	destinationBoxes        map[pdfgo.Reference]Box
	imageIDs                map[pdfImageKey][]pdfImageResource
	imageContents           *renderCache[pdfImageContentKey, pdfImageContent]
	attachmentIDs           map[pdfAttachmentKey]string
	modelAttachments        map[*pdfgo.Stream]string
	mediaResources          map[pdfMediaFileKey]pdfMediaResource
	mediaInstances          map[pdfMediaInstanceKey]pdfMediaResource
	movieBounds             map[*Movie]Box
	renditions              *pdfRenditionImport
	maskClips               map[*pdfgo.SoftMask]pdfgo.Path
	maskClipFailed          map[*pdfgo.SoftMask]error
	compositePool           *pdfCompositePool
	localBuf                *pdfCompositeLocalBuf
	nodeArena               *pdfNodeArena
	inParallelTiles         *atomic.Int32
	activePageWorkers       *atomic.Int32
	textItemsScratch        []pdfTextGlyphItem
	recentTexts             []pdfRecentTextRecord
	recentTextRows          map[int64][]int
	pageBox                 pdfgo.Rectangle
	pageWidth               float64
	pageHeight              float64
	localCoords             bool
	warning                 func(pdfgo.Diagnostic)
	warningIndex            map[pdfWarningKey]int
	warningMsgPages         map[string]int
	warningCounts           []int
	warningBases            []string
	warningTotal            int
	rasterDPI               float64
	rasterWarned            bool
	compositeCache          *pdfCompositeCache
	compositeNodes          []pdfCompositeNode
	compositeSpace          *pdfgo.ColorSpace
	implicitOverprint       bool
	compositeBackdropPage   *pdfgo.Page
	compositeBackdropLoaded bool
	compositeBackdropNodes  []pdfCompositeNode
	patternCells            *renderCache[pdfPatternCellKey, pdfPatternCell]
	patternOrigins          map[*Pattern]pdfObjectOrigin
	annotationData          []byte
	collectAnnotations      bool
	preparedAnnotations     []pdfPreparedAnnotation
	preRenderedWidgets      map[int]pdfPreRenderedWidget
	preRenderChainValid     bool
	currentAnnotIndex       int
	batchAnnotations        bool
	pendingAnnotations      []pdfPendingPageAnnotation
	pendingAuxiliary        *[][]byte
	committedAnnotObjects   map[string]map[string]bool
	resolveFile             pdfgo.FileResolver
	resolveReference        codecpdf.ReferenceSourceResolver
	references              *codecpdf.ReferenceCache
	usedReferences          bool
	halftoneWarnings        map[*pdfgo.Halftone]bool
	halftoneWarningMessages map[string]bool
	transferBackdrop        bool
	transferModel           pdfgo.Name
	compression             CompressionOptions
	fastPreview             bool
	imageWorkers            int
	imageScaleBoost         float64
	sharedImages            *pdfSharedImageCache
	sharedFonts             *pdfSharedFontCache
	sharedThreeD            *pdfSharedThreeDCache
	sharedHub               *pdfSharedResHub
	hubAddedIDs             []string
	hubShellIDs             map[string]bool
	formRefCounts           map[pdfgo.Reference]int
	seenFormPages           map[pdfgo.Reference]int
	pageSeenForms           map[pdfgo.Reference]bool
	localFormCounts         map[pdfFormIdentity]int
	neighborFormRefs        map[pdfgo.Reference]bool
	recordForms             bool
	formRecords             map[string]pdfFormRecord
	isolatedGroupImages     map[pdfIsolatedGroupKey]pdfIsolatedGroupImage
	undoLog                 *pdfPageUndoLog
}

// pdfObjectBuffer 分块收集导入对象，提交前只整理一次连续数据并支持结构化文本一次成型合并
type pdfObjectBuffer struct {
	parts        [][]GraphicObject
	sequences    []pdfObjectSequence
	pendingTexts []pdfPendingText
	size         int
}

// pdfObjectSequence 记录连续对象的来源区段，仅在区段变化时追加
type pdfObjectSequence struct {
	start int
	pdfObjectOrigin
}

// pdfObjectOrigin 保存图元的来源区段，混合区域同时保留参与合成的区段
type pdfObjectOrigin struct {
	sequence    *pdfgo.ContentSequence
	related     []*pdfgo.ContentSequence
	replacement bool
}

// pdfOriginSet 按首次出现顺序收集来源，仅在出现不同区段时分配去重表
type pdfOriginSet struct {
	origin  pdfObjectOrigin
	seen    map[*pdfgo.ContentSequence]bool
	started bool
}

// pdfWorkerInput 为并发工作视图提供带取消检查、共享只读页缓存与动态上下文切换的独立输入包装
type pdfWorkerInput struct {
	mu    sync.RWMutex
	input *Input
	cache *pdfInputPageCache
	ctx   context.Context
}

// pdfPageCompositeMeta 保存页面正文混合空间及设备传递状态，供并行提交与重复页复用
type pdfPageCompositeMeta struct {
	space            *pdfgo.ColorSpace
	transferModel    pdfgo.Name
	transferBackdrop bool
}

// pdfPageWorkResult 保存单个工作Goroutine完成的页面正文转换、预处注解及增量资源
type pdfPageWorkResult struct {
	pageIndex           int
	workerSlot          int
	objects             []GraphicObject
	bindings            []pdfStructureBinding
	observed            []*pdfgo.ContentSequence
	addedResources      []editorResource
	hubAddedIDs         []string
	addedFonts          map[string]*FontResource
	addedFontHashes     map[string][32]byte
	addedMetrics        map[string]FontMetrics
	addedImages         map[string]pdfPreparedImageMeta
	addedForms          map[string]pdfFormRecord
	optimizedImages     map[[32]byte]CompressionOptions
	compositeSpace      *pdfgo.ColorSpace
	transferModel       pdfgo.Name
	transferBackdrop    bool
	bodyReport          ImportReport
	report              ImportReport
	annotationsHandled  bool
	preparedAnnotations []pdfPreparedAnnotation
	preRenderedWidgets  map[int]pdfPreRenderedWidget
	warnings            []pdfWarningEntry
	needsSerial         bool
	err                 error
}

// pdfRemapState 承载零接口装箱的强类型图形对象资源标识重映射状态
type pdfRemapState struct {
	idMap      map[string]string
	chained    bool
	seenText   map[*TextObject]struct{}
	seenPath   map[*PathObject]struct{}
	seenImage  map[*ImageObject]struct{}
	seenComp   map[*CompositeObject]struct{}
	seenBlock  map[*PageBlock]struct{}
	seenColor  map[*FillColor]struct{}
	seenShdCol map[*ShdColor]struct{}
	seenAxial  map[*AxialShd]struct{}
	seenRadial map[*RadialShd]struct{}
	seenGour   map[*GouraudShd]struct{}
	seenLaGour map[*LaGouraudShd]struct{}
	seenPat    map[*Pattern]struct{}
	seenClips  map[*Clips]struct{}
	seenBorder map[*ImageBorder]struct{}
}

// newPDFSharedResHub 基于主编辑器当前最大ID与已有字体图像索引初始化并发共享资源中心
// 入参: mainEditor 主编辑器
// 返回: *pdfSharedResHub 共享资源中心
func newPDFSharedResHub(mainEditor *Editor) *pdfSharedResHub {
	h := &pdfSharedResHub{
		fontsByKey:  make(map[editorResourceKey]*pdfHubResource),
		extFonts:    make(map[pdfHubExtFontKey]*pdfHubResource),
		imagesByKey: make(map[editorResourceKey]*pdfHubResource),
		byID:        make(map[string]*pdfHubResource),
		synced:      make(map[string]bool),
	}
	if mainEditor == nil {
		return h
	}
	h.nextID.Store(mainEditor.currentMaxID())
	for _, res := range mainEditor.resources {
		if res.font != nil {
			h.synced[res.font.ID] = true
			if res.font.FontFile == "" {
				ek := pdfHubExtFontKey{name: res.font.FontName, family: res.font.FamilyName, charset: res.font.Charset, bold: res.font.Bold, italic: res.font.Italic}
				entry := &pdfHubResource{id: res.font.ID, isFont: true, isExtFont: true, extFont: res.font}
				h.extFonts[ek] = entry
				h.byID[res.font.ID] = entry
			} else if parsed := mainEditor.fonts[res.font.ID]; parsed != nil {
				entry := &pdfHubResource{id: res.font.ID, isFont: true, parsedFont: parsed, fontMetrics: mainEditor.fontMetrics[res.font.ID]}
				h.byID[res.font.ID] = entry
			}
		} else if res.image != nil {
			h.synced[res.image.ID] = true
			entry := &pdfHubResource{id: res.image.ID, isImage: true, imgSize: mainEditor.images[res.image.ID], imgFormat: strings.ToLower(res.image.Format)}
			h.byID[res.image.ID] = entry
		}
	}
	for k, id := range mainEditor.resourceID {
		entry := h.byID[id]
		if entry == nil {
			continue
		}
		if k.index == -1 && k.kind == "" && entry.isImage {
			entry.imgChecksum = k.checksum
			h.imagesByKey[k] = entry
		} else if k.index == 0 && k.kind == "" && entry.isFont && !entry.isExtFont {
			entry.fontChecksum = k.checksum
			h.fontsByKey[k] = entry
		}
	}
	return h
}

// newPDFInputPageCache 仅在底层输入非纯内存源时创建固定块只读页缓存
// 入参: input 输入源
// 返回: *pdfInputPageCache 页缓存实例，纯内存源或空文件返回nil
func newPDFInputPageCache(input *Input) *pdfInputPageCache {
	if input == nil || input.mem.Load() != nil {
		return nil
	}
	switch input.reader.(type) {
	case *bytes.Reader, *strings.Reader:
		return nil
	}
	size := input.Size()
	if size <= 0 {
		return nil
	}
	c := &pdfInputPageCache{input: input, size: size}
	for i := range c.slots {
		c.slots[i].block = -1
	}
	return c
}

// newPDFDualMapHash 初始化绑定进程双种子的128位高速非加密流式哈希器
// 返回: *pdfDualMapHash 哈希器实例
func newPDFDualMapHash() *pdfDualMapHash {
	h := &pdfDualMapHash{}
	h.h1.SetSeed(pdfFastHashSeed1)
	h.h2.SetSeed(pdfFastHashSeed2)
	return h
}

// newPDFImport 建立PDF页面索引和文档信息，不转换页面图元
// 内部复制输入密码供Reset使用，Close时清除；其他选项引用需保持有效
// 入参: ctx 取消Context, input 调用方持有的输入源, options 转换选项
// 返回: *pdfImport 增量转换会话, error 读取错误
func newPDFImport(ctx context.Context, input *Input, options ImportOptions) (*pdfImport, error) {
	return newPDFImportWithConfig(ctx, input, options, pdfImportConfig{})
}

// importPDFForConvert 在Convert路径下按需选页下推并一次性导入PDF文档，跳过全书深拷贝与未选页转换
// 入参: ctx 取消Context, input 随机输入源, options 导入选项, pages 零基页索引，可为nil, pageRange 一基页码表达式
// 返回: *Editor 编辑文档, ImportReport 导入报告, bool 是否已下推完成选页, error 导入错误
func importPDFForConvert(ctx context.Context, input *Input, options ImportOptions, pages []int, pageRange string) (*Editor, ImportReport, bool, error) {
	hasSelection := len(pages) > 0 || strings.TrimSpace(pageRange) != ""
	session, err := newPDFImportWithConfig(ctx, input, options, pdfImportConfig{
		pages:     pages,
		pageRange: pageRange,
		oneShot:   true,
	})
	if err != nil {
		return nil, ImportReport{}, hasSelection, err
	}
	defer session.Close()
	editor, report, err := session.Finish(ctx)
	return editor, report, hasSelection, err
}

// convertPDFToOFDStreaming 在oneShot明文PDF转OFD路径下按页流式压写ZIP并当场释放AST，不满足流式前提时无缝复用会话完成写出
// 入参: ctx 取消Context, input 随机输入源, options 导入选项, pages 零基页索引, pageRange 一基页码表达式, writer 输出流, writeProgress 写出进度回调
// 返回: ImportReport 导入报告, int 导出页数, error 转换或写入错误
func convertPDFToOFDStreaming(ctx context.Context, input *Input, options ImportOptions, pages []int, pageRange string, writer io.Writer, writeProgress func(string, int, int) error) (ImportReport, int, error) {
	session, err := newPDFImportWithConfig(ctx, input, options, pdfImportConfig{
		pages:     pages,
		pageRange: pageRange,
		oneShot:   true,
	})
	if err != nil {
		return ImportReport{}, 0, err
	}
	defer session.Close()
	if session.navigationPending {
		if err := session.ensureNavigation(ctx); err != nil {
			return ImportReport{}, 0, err
		}
	}
	importer := session.importer
	editor := importer.editor
	importer.ctx = importer.runtime.context(ctx)
	if err := importer.prepareStructure(importer.ctx); err != nil {
		return ImportReport{}, 0, fmt.Errorf("import PDF structure: %w", err)
	}
	canStream := editor != nil && editor.source == nil && len(editor.origins) == 0 && len(session.ready) >= 4 && importer.pendingAuxiliaryLen() == 0 && !importer.hasDocumentStructure() && !importer.catalogHasEmbeddedOrForm() && !importer.hasStreamBlockingFeatures(importer.ctx)
	if canStream {
		sink := newPDFStreamOFDSink(importer.ctx, editor, writer)
		session.streamSink = sink
		if err := session.finishPages(importer.ctx); err != nil {
			sink.abort()
			return ImportReport{}, 0, err
		}
		if editor.source == nil && importer.pendingAuxiliaryLen() == 0 {
			if !sink.hasStreamedPages() {
				if err := importer.promoteTemplatePages(importer.ctx); err != nil {
					sink.abort()
					return ImportReport{}, 0, fmt.Errorf("promote PDF templates: %w", err)
				}
			}
			report := importer.report
			pageCount := len(editor.pages)
			if _, err := sink.finish(importer.ctx, editor, importer.pendingAnnotations, editorProgress(writeProgress).withContext(importer.ctx)); err != nil {
				return ImportReport{}, 0, err
			}
			session.finished = true
			return report, pageCount, nil
		}
		sink.abort()
		session.streamSink = nil
		return ImportReport{}, 0, fmt.Errorf("PDF streaming conversion interrupted by source mutation")
	}
	editor, report, err := session.Finish(ctx)
	if err != nil {
		return ImportReport{}, 0, err
	}
	defer editor.Close()
	editor.OnWriteProgress = writeProgress
	_, err = editor.writeConvertedPDF(ctx, writer, options.Compression)
	return report, editor.PageCount(), err
}

// newPDFImportWithConfig 建立PDF页面索引与文档信息，支持按需选页前置校验下推与一次性模式
// 入参: ctx 取消Context, input 调用方持有的输入源, options 转换选项, cfg 内部配置
// 返回: *pdfImport 转换会话, error 读取或页码校验错误
func newPDFImportWithConfig(ctx context.Context, input *Input, options ImportOptions, cfg pdfImportConfig) (*pdfImport, error) {
	if options.Runtime == nil {
		options.Runtime, _ = NewRuntime(RuntimeOptions{})
	}
	ctx = options.Runtime.context(ctx)
	if input == nil {
		return nil, fmt.Errorf("missing source")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := options.Compression.Validate(); err != nil {
		return nil, err
	}
	if !finite(options.FallbackRasterDPI) || options.FallbackRasterDPI < 0 {
		return nil, fmt.Errorf("invalid PDF fallback raster DPI")
	}
	renderer := NewRenderer(&Reader{runtime: options.Runtime}, options.RendererOptions...)
	if err := renderer.compatibility.Validate(); err != nil {
		return nil, err
	}
	if options.FallbackRasterDPI != 0 {
		renderer.dpi = options.FallbackRasterDPI
	}
	rasterDPI := renderer.dpi
	if options.FallbackRasterDPI == 0 && options.Compression.Mode == CompressionLossy && options.Compression.ImageDPI() > 0 {
		rasterDPI = min(rasterDPI, float64(options.Compression.ImageDPI()))
	}
	keep := false
	options.Password = slices.Clone(options.Password)
	defer func() {
		if !keep {
			clear(options.Password)
		}
	}()
	progress := editorProgress(options.OnProgress).withContext(ctx)
	if err := progress.report("open", 0, 0); err != nil {
		return nil, err
	}
	editor := NewEditor()
	defer func() {
		if !keep {
			_ = editor.Close()
		}
	}()
	editor.runtime = options.Runtime
	editor.SetRenderBackends(renderer.Backends())
	editor.fontDirs, editor.fontFS = renderer.FontSources()
	editor.fontSourcesCache = renderer.fontSourcesCache
	importer := &pdfImporter{runtime: options.Runtime, ctx: ctx, editor: editor, renderer: renderer, report: ImportReport{InputFormat: FormatPDF, Documents: 1}, rasterDPI: rasterDPI, fastPreview: options.FastPreview, page: -1, fontIDs: map[*pdfgo.Font]string{}, fonts: map[*pdfgo.Font]*pdfImportedFont{}, pages: map[pdfgo.Reference]*pdfgo.Page{}, pageIDs: map[pdfgo.Reference]string{}, structureBindings: &pdfStructureBindings{}, sharedImages: newPDFSharedImageCacheWithRuntime(options.Runtime), sharedFonts: newPDFSharedFontCache(), sharedThreeD: newPDFSharedThreeDCache(), compositePool: newPDFCompositePool(options.Runtime), localBuf: &pdfCompositeLocalBuf{}, nodeArena: acquirePDFNodeArena(), inParallelTiles: &atomic.Int32{}}
	readOptions := pdfgo.ReaderOptions{Password: options.Password, PasswordUTF8: options.PasswordUTF8, ShapeText: importer.shapePDFText, Workers: conversionWorkers(ctx), CachePolicy: pdfgo.CacheStreaming}
	if !options.Strict {
		importer.warning = func(warning pdfgo.Diagnostic) {
			warning.Page = importer.page + 1
			importer.addWarning(warning)
		}
		readOptions.Warning = importer.warning
	}
	inputCache := newPDFInputPageCache(input)
	reader, err := pdfgo.NewReaderWithOptions(&pdfImportInput{input: input, cache: inputCache, importer: importer}, input.Size(), readOptions)
	if err != nil {
		return nil, wrapPDFOpenError(err, len(options.Password) > 0)
	}
	defer func() {
		if !keep {
			reader.Close()
		}
	}()
	importer.reader = reader
	outputIntents, err := reader.OutputIntents(ctx)
	if err != nil {
		return nil, fmt.Errorf("import PDF output intents: %w", err)
	}
	if len(outputIntents) != 0 {
		var profile []byte
		applicable := true
		for _, intent := range outputIntents {
			if intent.Subtype != "GTS_PDFA1" && intent.Subtype != "GTS_PDFX" || intent.Space == nil || len(intent.Profile) == 0 || profile != nil && !bytes.Equal(profile, intent.Profile) {
				applicable = false
				break
			}
			profile = intent.Profile
		}
		if applicable {
			if err := reader.SetDeviceColorProfile(profile); err != nil {
				return nil, fmt.Errorf("import PDF device color profile: %w", err)
			}
		} else {
			if options.Strict {
				return nil, &pdfgo.UnsupportedError{Feature: "PDF output intent conversion"}
			}
			importer.addWarning(pdfgo.Diagnostic{Message: "PDF output intents preserved as metadata; not applied to rendering"})
		}
	}
	importer.pageIndexes = make(map[pdfgo.Reference]int)
	importer.resolveFile = adaptPDFFileResolver(options.ResolveFile)
	importer.resolveReference = adaptPDFReferenceResolver(options.ResolveReference)
	importer.compression = options.Compression
	importer.references = &codecpdf.ReferenceCache{}
	defer func() {
		if !keep {
			importer.references.Close()
		}
	}()
	importer.halftoneWarnings = make(map[*pdfgo.Halftone]bool)
	if err := progress.report("pages", 0, 0); err != nil {
		return nil, err
	}
	hasSelection := len(cfg.pages) > 0 || strings.TrimSpace(cfg.pageRange) != ""
	if hasSelection {
		var allPages []*pdfgo.Page
		err = reader.WalkPages(ctx, func(_ int, page *pdfgo.Page) error {
			allPages = append(allPages, page)
			return nil
		})
		if err != nil {
			return nil, err
		}
		if len(allPages) == 0 {
			return nil, fmt.Errorf("PDF contains no pages")
		}
		selected := cfg.pages
		if strings.TrimSpace(cfg.pageRange) != "" {
			selected, err = ParsePageRange(cfg.pageRange, len(allPages))
			if err != nil {
				return nil, err
			}
		}
		indices, err := exportPageIndices(len(allPages), selected)
		if err != nil {
			return nil, err
		}
		if len(indices) < len(allPages) {
			importer.selectedOnly = true
			importer.sourcePages = make(map[pdfgo.Reference]bool, len(allPages))
			for _, page := range allPages {
				importer.sourcePages[page.Reference] = true
			}
		}
		for newIdx, srcIdx := range indices {
			page := allPages[srcIdx]
			_, width, height := codecpdf.PageMatrix(page)
			if _, err := editor.AddPage(pdfRoundMM(width), pdfRoundMM(height)); err != nil {
				return nil, err
			}
			importer.pages[page.Reference] = page
			importer.pageOrder = append(importer.pageOrder, page)
			importer.pageIDs[page.Reference] = editor.pages[newIdx].ID
			importer.pageIndexes[page.Reference] = newIdx
			if err := progress.report("pages", newIdx+1, len(indices)); err != nil {
				return nil, err
			}
		}
	} else {
		err = reader.WalkPages(ctx, func(index int, page *pdfgo.Page) error {
			_, width, height := codecpdf.PageMatrix(page)
			if _, err := editor.AddPage(pdfRoundMM(width), pdfRoundMM(height)); err != nil {
				return err
			}
			importer.pages[page.Reference] = page
			importer.pageOrder = append(importer.pageOrder, page)
			importer.pageIDs[page.Reference] = editor.pages[index].ID
			importer.pageIndexes[page.Reference] = index
			return progress.report("pages", index+1, 0)
		})
		if err != nil {
			return nil, err
		}
	}
	navigationPending := false
	if len(editor.pages) != 0 {
		importer.page = -1
		if err := importer.documentMetadata(ctx, options.Strict); err != nil {
			return nil, fmt.Errorf("import PDF metadata: %w", err)
		}
		if options.LazyNavigation {
			navigationPending = true
		} else {
			if err := importer.documentAttachments(ctx); err != nil {
				return nil, fmt.Errorf("import PDF attachments: %w", err)
			}
			if err := importer.outlines(ctx); err != nil {
				return nil, fmt.Errorf("import PDF outlines: %w", err)
			}
			if err := importer.documentOpenActions(ctx); err != nil {
				return nil, fmt.Errorf("import PDF document actions: %w", err)
			}
		}
		if options.Strict {
			if err := importer.prepareStructure(ctx); err != nil {
				return nil, fmt.Errorf("import PDF structure: %w", err)
			}
		}
		importer.page = 0
	}
	if len(editor.pages) == 0 {
		return nil, fmt.Errorf("PDF contains no pages")
	}
	if err := progress.report("convert", 0, len(editor.pages)); err != nil {
		return nil, err
	}
	editor.enablePrecollectedFontUsage()
	keep = true
	return &pdfImport{input: input, inputCache: inputCache, importer: importer, options: options, docID: editor.Info.DocID, ready: make([]bool, len(editor.pages)), syncMu: &sync.RWMutex{}, navigationPending: navigationPending, oneShot: cfg.oneShot}, nil
}

// hashPDFObject 按确定性规范序列化PDF对象写入哈希，间接引用保留对象编号
// 入参: h 目标哈希器, obj PDF对象, depth 递归深度
// 返回: bool 是否可安全指纹化
func hashPDFObject(h hash.Hash, obj pdfgo.Object, depth int) bool {
	if depth > 16 {
		return false
	}
	var buf [8]byte
	writeU64 := func(v uint64) {
		binary.LittleEndian.PutUint64(buf[:], v)
		h.Write(buf[:])
	}
	switch v := obj.(type) {
	case nil:
		h.Write([]byte{'N'})
	case pdfgo.Boolean:
		if v {
			h.Write([]byte{'B', 1})
		} else {
			h.Write([]byte{'B', 0})
		}
	case pdfgo.Integer:
		h.Write([]byte{'I'})
		writeU64(uint64(v))
	case pdfgo.Real:
		h.Write([]byte{'F'})
		writeU64(math.Float64bits(float64(v)))
	case pdfgo.Name:
		h.Write([]byte{'K'})
		writeU64(uint64(len(v)))
		h.Write([]byte(v))
	case pdfgo.String:
		h.Write([]byte{'S'})
		writeU64(uint64(len(v)))
		h.Write(v)
	case pdfgo.Reference:
		h.Write([]byte{'R'})
		writeU64(uint64(v.Number))
		writeU64(uint64(v.Generation))
	case pdfgo.Array:
		h.Write([]byte{'A'})
		writeU64(uint64(len(v)))
		for _, item := range v {
			if !hashPDFObject(h, item, depth+1) {
				return false
			}
		}
	case pdfgo.Dictionary:
		h.Write([]byte{'D'})
		writeU64(uint64(len(v)))
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, string(k))
		}
		sort.Strings(keys)
		for _, k := range keys {
			writeU64(uint64(len(k)))
			h.Write([]byte(k))
			if !hashPDFObject(h, v[pdfgo.Name(k)], depth+1) {
				return false
			}
		}
	case *pdfgo.Stream:
		if v == nil {
			h.Write([]byte{'N'})
			return true
		}
		h.Write([]byte{'M'})
		if !hashPDFObject(h, v.Dictionary, depth+1) {
			return false
		}
		writeU64(uint64(len(v.Data)))
		h.Write(v.Data)
	default:
		return false
	}
	return true
}

// rebindSequences 将工作视图采集的内容区段归属还原为主阅读器与原页面
// 入参: list 区段切片, from 工作阅读器, to 主阅读器, fromPage 工作页面, toPage 原页面
func rebindSequences(list []*pdfgo.ContentSequence, from, to *pdfgo.Reader, fromPage, toPage *pdfgo.Page) {
	seen := make(map[*pdfgo.ContentSequence]bool, len(list))
	for _, seq := range list {
		for cur := seq; cur != nil && !seen[cur]; cur = cur.Parent {
			seen[cur] = true
			if cur.Reader == from {
				cur.Reader = to
			}
			if cur.Page == fromPage {
				cur.Page = toPage
			}
		}
	}
}

// rebindSequence 沿父链还原单个内容区段的阅读器与页面归属
// 入参: seq 内容区段, from 工作阅读器, to 主阅读器, fromPage 工作页面, toPage 原页面
func rebindSequence(seq *pdfgo.ContentSequence, from, to *pdfgo.Reader, fromPage, toPage *pdfgo.Page) {
	for cur := seq; cur != nil; cur = cur.Parent {
		if cur.Reader == from {
			cur.Reader = to
		}
		if cur.Page == fromPage {
			cur.Page = toPage
		}
	}
}

// clearGraphicObjectID 递归清空对象及嵌套复合对象内部标识以便作为独立模板对象重新分配标识
// 入参: object 图形对象指针
func clearGraphicObjectID(object *GraphicObject) {
	switch object.Type {
	case "TextObject", "Text":
		object.TextObject.ID = ""
	case "PathObject", "Path":
		object.PathObject.ID = ""
	case "ImageObject":
		object.ImageObject.ID = ""
	case "CompositeObject":
		object.CompositeObject.ID = ""
	}
}

// colorSpaceResourceDigest 计算颜色空间类型、位深、调色板与ICC数据的确定性摘要
// 入参: space 颜色空间定义, profileData ICC配置文件字节
// 返回: [32]byte 颜色空间特征摘要
func colorSpaceResourceDigest(space ColorSpace, profileData []byte) [32]byte {
	h := newPDFDualMapHash()
	var buf [8]byte
	writeU64 := func(v uint64) {
		binary.LittleEndian.PutUint64(buf[:], v)
		h.Write(buf[:])
	}
	writeU64(uint64(len(space.Type)))
	h.Write([]byte(space.Type))
	writeU64(uint64(space.BitsPerComponent))
	writeU64(uint64(len(space.Palette)))
	for _, entry := range space.Palette {
		writeU64(uint64(len(entry)))
		h.Write([]byte(entry))
	}
	writeU64(uint64(len(profileData)))
	h.Write(profileData)
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// colorSpaceProfileData 解析颜色空间对应的ICC字节，支持共享Profile路径按资源切片回溯查找
// 入参: resource 目标颜色空间资源, source 可选源文档, pools 候选资源切片列表
// 返回: []byte ICC配置字节，无配置或未找到时返回nil
func colorSpaceProfileData(resource editorResource, source *editorSource, pools ...[]editorResource) []byte {
	if len(resource.data) != 0 {
		return resource.data
	}
	if resource.space == nil || resource.space.Profile == "" {
		return nil
	}
	target := cleanPackagePath(resource.space.Profile)
	if target != "" && target != "." {
		for _, pool := range pools {
			for _, item := range pool {
				if len(item.data) != 0 && item.name != "" && cleanPackagePath(item.name) == target {
					return item.data
				}
			}
		}
	}
	if source != nil && source.reader != nil {
		if data, err := source.reader.readFile(source.reader.ResPath(resource.space.Profile)); err == nil && len(data) != 0 {
			return data
		}
	}
	return nil
}

// isPDFHalftoneDedupWarning 判断诊断信息是否为需要文档级去重的半色调告警
// 入参: message 诊断消息
// 返回: bool 是否需要文档级去重
func isPDFHalftoneDedupWarning(message string) bool {
	return message == "PDF continuous-tone appearance retained; device halftone not transferred to OFD" ||
		message == "PDF continuous-tone appearance retained; device halftone origin not transferred to OFD"
}

// isPDFFontDedupWarning 判断诊断信息是否为需要文档级去重的字体告警
// 入参: message 诊断消息
// 返回: bool 是否需要文档级去重
func isPDFFontDedupWarning(message string) bool {
	return strings.HasPrefix(message, "PDF font ") && strings.HasSuffix(message, " has invalid hinting instructions; design outlines and original font retained") ||
		strings.HasPrefix(message, "PDF embedded font ") && strings.HasSuffix(message, " uses glyph with reconstructed side bearing")
}

// formatPDFWarningMessage 按重复次数格式化告警消息
// 入参: base 原始告警文本, count 累计次数
// 返回: string 展示文本
func formatPDFWarningMessage(base string, count int) string {
	if count > 1 {
		return fmt.Sprintf("%s (repeated %d times)", base, count)
	}
	return base
}

// wrapPDFOpenError 将底层PDF密码错误联合包装为ErrPDFPassword与通用凭据错误
// 入参: err 打开PDF返回的错误, hasPassword 是否提供了非空口令
// 返回: error 包装后的错误
func wrapPDFOpenError(err error, hasPassword bool) error {
	if errors.Is(err, pdfgo.ErrPassword) {
		credErr := ErrCredentialsRequired
		if hasPassword {
			credErr = ErrInvalidCredentials
		}
		return fmt.Errorf("%w: %w: %v", ErrPDFPassword, credErr, err)
	}
	return err
}

// pdfFileSpecificationFrom 将底层PDF文件说明转换为公开结构
// 入参: spec 底层文件说明
// 返回: PDFFileSpecification 公开文件说明
func pdfFileSpecificationFrom(spec pdfgo.FileSpecification) PDFFileSpecification {
	return PDFFileSpecification{
		Name:        spec.Name,
		Description: spec.Description,
		FileSystem:  string(spec.FileSystem),
	}
}

// adaptPDFFileResolver 将公开外部文件回调适配为底层PDF文件解析器
// 入参: resolver 公开外部文件回调
// 返回: pdfgo.FileResolver 底层文件解析器
func adaptPDFFileResolver(resolver PDFFileResolver) pdfgo.FileResolver {
	if resolver == nil {
		return nil
	}
	return func(ctx context.Context, spec pdfgo.FileSpecification) ([]byte, error) {
		return resolver(ctx, pdfFileSpecificationFrom(spec))
	}
}

// adaptPDFReferenceResolver 将公开引用解析回调适配为内部引用字节解析器
// 入参: resolver 公开引用解析回调
// 返回: codecpdf.ReferenceSourceResolver 内部引用字节解析器
func adaptPDFReferenceResolver(resolver PDFReferenceResolver) codecpdf.ReferenceSourceResolver {
	if resolver == nil {
		return nil
	}
	return func(ctx context.Context, reference pdfgo.ReferenceXObject) (codecpdf.ReferenceSource, error) {
		converted := PDFReference{
			File:      pdfFileSpecificationFrom(reference.File),
			PageIndex: reference.PageIndex,
		}
		if reference.PageLabel != nil {
			converted.PageLabel = *reference.PageLabel
			converted.HasPageLabel = true
		}
		if len(reference.ID) != 0 {
			converted.ID = make([][]byte, len(reference.ID))
			for i, id := range reference.ID {
				converted.ID[i] = bytes.Clone([]byte(id))
			}
		}
		source, err := resolver(ctx, converted)
		if err != nil {
			return codecpdf.ReferenceSource{}, err
		}
		return codecpdf.ReferenceSource{
			Data:         source.Data,
			Password:     source.Password,
			PasswordUTF8: source.PasswordUTF8,
		}, nil
	}
}

// remapGraphicObjects 强类型零装箱递归重映射图形对象中的字体、图像、颜色空间及复合图形资源标识
// 入参: objects 待重映射对象切片, idMap 旧标识到新标识映射表
func remapGraphicObjects(objects []GraphicObject, idMap map[string]string) {
	if len(idMap) == 0 || len(objects) == 0 {
		return
	}
	hasChange := false
	chained := false
	for k, v := range idMap {
		if k == v {
			continue
		}
		hasChange = true
		if !chained {
			if next, ok := idMap[v]; ok && next != v {
				chained = true
			}
		}
	}
	if !hasChange {
		return
	}
	state := pdfRemapState{idMap: idMap, chained: chained}
	for i := range objects {
		state.remapOne(&objects[i])
	}
}

// cloneMemoryPageContent 深拷贝单页内容，仅保留Objects供常驻阅读器零XML往返直挂
// 入参: ctx 取消上下文, page 编辑器内存页面
// 返回: *PageContent 独立隔离的页面内容副本, error 取消错误
func cloneMemoryPageContent(ctx context.Context, page PageContent) (*PageContent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	copied := page
	copied.XMLName = xml.Name{Space: ofdNamespace2016, Local: "Page"}
	copied.pageResources = nil
	copied.Template = slices.Clone(page.Template)
	copied.PageRes = slices.Clone(page.PageRes)
	copied.Actions = cloneEditorData(page.Actions)
	if len(page.Content.Layer) != 0 {
		layers := make([]Layer, len(page.Content.Layer))
		for i, srcLayer := range page.Content.Layer {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			layer := Layer{ID: srcLayer.ID, Type: srcLayer.Type, DrawParam: srcLayer.DrawParam}
			if len(srcLayer.Objects) != 0 {
				objects := make([]GraphicObject, len(srcLayer.Objects))
				for j, object := range srcLayer.Objects {
					if j&255 == 0 {
						if err := ctx.Err(); err != nil {
							return nil, err
						}
					}
					objects[j] = copyEditorGraphicObject(object)
				}
				layer.Objects = objects
			} else {
				layer = copyEditorLayer(srcLayer)
			}
			layers[i] = layer
		}
		copied.Content.Layer = layers
	} else {
		copied.Content.Layer = nil
	}
	return &copied, ctx.Err()
}

// isPDFImportCanceled 判断导入错误是否源于上下文取消或超时
// 入参: ctx 取消上下文, err 返回错误
// 返回: bool 是否为取消或超时错误
func isPDFImportCanceled(ctx context.Context, err error) bool {
	return err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx != nil && ctx.Err() != nil)
}

// pdfUsesDefaultBackends 判断PDF导入依赖的渲染后端是否均为默认实现，决定是否启用并行页面导入
// 入参: b 渲染器后端组合
// 返回: bool 是否全为默认后端
func pdfUsesDefaultBackends(b RenderBackends) bool {
	def := defaultRenderBackends()
	return sameBackend(b.FontResources, def.FontResources) &&
		sameBackend(b.Fonts, def.Fonts) &&
		sameBackend(b.Geometry, def.Geometry) &&
		sameBackend(b.Compiler, def.Compiler) &&
		sameBackend(b.Raster, def.Raster) &&
		sameBackend(b.SVG, def.SVG) &&
		sameBackend(b.PDF, def.PDF) &&
		sameBackend(b.XPS, def.XPS)
}

// cloneResourceFilesByKind 深拷贝资源类别到声明文件路径的二级映射表
// 入参: src 源映射表
// 返回: map[string]map[string]string 独立副本
func cloneResourceFilesByKind(src map[string]map[string]string) map[string]map[string]string {
	if len(src) == 0 {
		return make(map[string]map[string]string)
	}
	dst := make(map[string]map[string]string, len(src))
	for k, bucket := range src {
		dst[k] = maps.Clone(bucket)
	}
	return dst
}

// pdfAdaptivePageWorkers 按待转换页数与源PDF体积自适应收敛并行工作协程数，小文档零Fork串行直通
// 入参: ctx 取消上下文, pageCount 待转换页数, inputBytes 源PDF字节数
// 返回: int 推荐并行工作协程数
func pdfAdaptivePageWorkers(ctx context.Context, pageCount int, inputBytes int64) int {
	if pageCount <= 4 && inputBytes > 0 && inputBytes < 512<<10 {
		return 1
	}
	workers := min(pageCount, conversionWorkers(ctx))
	if workers <= 1 {
		return 1
	}
	if inputBytes > 0 && inputBytes < 2<<20 {
		if pageCount <= 4 {
			workers = min(workers, 2)
		} else if pageCount <= 8 {
			workers = min(workers, 4)
		}
	}
	return max(1, workers)
}

// allocID 原子分配文档级全局唯一单元标识并严格校验ST_ID上限
// 返回: string 全局唯一单元标识, error 标识耗尽错误
func (h *pdfSharedResHub) allocID() (string, error) {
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

// registerFont 并发去重登记嵌入字体并返回最终文档级ID
// 入参: parsed 已解析字体资源, metrics 字体度量, checksum 字体摘要
// 返回: *pdfHubResource 共享字体条目, error 标识耗尽错误
func (h *pdfSharedResHub) registerFont(parsed *FontResource, metrics FontMetrics, checksum [32]byte) (*pdfHubResource, error) {
	key := editorResourceKey{checksum: checksum}
	h.mu.Lock()
	defer h.mu.Unlock()
	if existing, ok := h.fontsByKey[key]; ok {
		return existing, nil
	}
	id, err := h.allocID()
	if err != nil {
		return nil, err
	}
	entry := &pdfHubResource{
		id:           id,
		isFont:       true,
		parsedFont:   parsed,
		fontMetrics:  metrics,
		fontChecksum: checksum,
	}
	h.fontsByKey[key] = entry
	h.byID[id] = entry
	return entry, nil
}

// registerExternalFont 并发去重登记外部字体并返回最终文档级ID
// 入参: name 字体名, family 族名, charset 字符集, bold 粗体, italic 斜体
// 返回: *pdfHubResource 共享外部字体条目, error 参数或标识错误
func (h *pdfSharedResHub) registerExternalFont(name, family, charset string, bold, italic bool) (*pdfHubResource, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("empty external font name")
	}
	family = strings.TrimSpace(family)
	if family == "" {
		family = name
	}
	charset = strings.TrimSpace(charset)
	ek := pdfHubExtFontKey{name: name, family: family, charset: charset, bold: bold, italic: italic}
	h.mu.Lock()
	defer h.mu.Unlock()
	if existing, ok := h.extFonts[ek]; ok {
		return existing, nil
	}
	id, err := h.allocID()
	if err != nil {
		return nil, err
	}
	fontDef := &Font{ID: id, FontName: name, FamilyName: family, Charset: charset, Bold: bold, Italic: italic}
	entry := &pdfHubResource{
		id:        id,
		isFont:    true,
		isExtFont: true,
		extFont:   fontDef,
	}
	h.extFonts[ek] = entry
	h.byID[id] = entry
	return entry, nil
}

// registerPreparedImage 并发去重登记已预处理图像并返回最终文档级ID
// 入参: data 图像字节, size 像素尺寸, format 格式名, checksum SHA-256摘要, opt 压缩配置, hasOpt 是否已执行有损优化
// 返回: *pdfHubResource 共享图像条目, error 格式或标识错误
func (h *pdfSharedResHub) registerPreparedImage(data []byte, size image.Point, format string, checksum [32]byte, opt CompressionOptions, hasOpt bool) (*pdfHubResource, error) {
	if (format != "png" && format != "jpeg" && format != "bmp" && format != "tiff" && format != "jbig2") || size.X <= 0 || size.Y <= 0 {
		return nil, fmt.Errorf("only PNG, JPEG, BMP, single-page TIFF and JBIG2 images are supported")
	}
	key := editorResourceKey{checksum: checksum, index: -1}
	h.mu.Lock()
	defer h.mu.Unlock()
	if existing, ok := h.imagesByKey[key]; ok {
		return existing, nil
	}
	id, err := h.allocID()
	if err != nil {
		return nil, err
	}
	entry := &pdfHubResource{
		id:           id,
		isImage:      true,
		imgData:      data,
		imgSize:      size,
		imgFormat:    format,
		imgChecksum:  checksum,
		optimized:    opt,
		hasOptimized: hasOpt,
	}
	h.imagesByKey[key] = entry
	h.byID[id] = entry
	return entry, nil
}

// get 根据最终ID读取共享资源条目
// 入参: id 文档级资源ID
// 返回: *pdfHubResource 资源条目
func (h *pdfSharedResHub) get(id string) *pdfHubResource {
	h.mu.Lock()
	entry := h.byID[id]
	h.mu.Unlock()
	return entry
}

// recordHubFontShell 在工作编辑器中登记零字节轻壳字体定义，主编辑器调用时直接挂载完整资源
// 入参: entry 共享字体条目
func (p *pdfImporter) recordHubFontShell(entry *pdfHubResource) {
	if entry == nil || p.editor == nil {
		return
	}
	if p.editor.tempIDPrefix == "" {
		if p.sharedHub != nil && !p.sharedHub.synced[entry.id] {
			if entry.isExtFont && entry.extFont != nil {
				p.editor.attachPreallocatedExternalFont(entry.id, entry.extFont)
			} else if entry.parsedFont != nil {
				p.editor.attachPreallocatedFont(entry.id, entry.parsedFont, entry.fontMetrics, entry.fontChecksum)
			}
			p.sharedHub.synced[entry.id] = true
		}
		return
	}
	if p.hubShellIDs == nil {
		p.hubShellIDs = make(map[string]bool)
	}
	if !p.hubShellIDs[entry.id] {
		p.hubShellIDs[entry.id] = true
		var def Font
		if entry.isExtFont && entry.extFont != nil {
			def = *entry.extFont
		} else if entry.parsedFont != nil {
			def = entry.parsedFont.Font
			def.ID = entry.id
		}
		p.editor.resources = append(p.editor.resources, editorResource{font: &def})
		p.editor.recordFontResource(&def)
		if entry.parsedFont != nil {
			p.editor.fonts[entry.id] = entry.parsedFont
		}
		if entry.fontMetrics != nil {
			p.editor.fontMetrics[entry.id] = entry.fontMetrics
		}
	}
	p.hubAddedIDs = append(p.hubAddedIDs, entry.id)
}

// recordHubImageShell 在工作编辑器中登记零字节轻壳图像定义，主编辑器调用时直接挂载完整资源
// 入参: id 文档级图像ID
func (p *pdfImporter) recordHubImageShell(id string) {
	if p.sharedHub == nil || p.editor == nil || id == "" {
		return
	}
	if p.editor.tempIDPrefix == "" {
		if !p.sharedHub.synced[id] {
			if entry := p.sharedHub.get(id); entry != nil {
				p.editor.attachPreallocatedImage(entry.id, entry.imgData, entry.imgSize, entry.imgFormat, entry.imgChecksum, entry.optimized, entry.hasOptimized)
				p.sharedHub.synced[id] = true
			}
		}
		return
	}
	if p.hubShellIDs == nil {
		p.hubShellIDs = make(map[string]bool)
	}
	if !p.hubShellIDs[id] {
		entry := p.sharedHub.get(id)
		if entry == nil {
			return
		}
		p.hubShellIDs[id] = true
		p.editor.resources = append(p.editor.resources, editorResource{
			image: &MultiMedia{ID: id, Type: "Image", Format: strings.ToUpper(entry.imgFormat)},
		})
		p.editor.images[id] = entry.imgSize
	}
	p.hubAddedIDs = append(p.hubAddedIDs, id)
}

// registerHubFont 通过文档级共享中心并发去重注册嵌入字体并返回最终文档级ID
// 入参: parsed 已解析字体, metrics 字体度量, checksum 内容摘要
// 返回: string 最终文档级字体ID, error 错误信息
func (p *pdfImporter) registerHubFont(parsed *FontResource, metrics FontMetrics, checksum [32]byte) (string, error) {
	if parsed == nil {
		return "", fmt.Errorf("missing font resource")
	}
	entry, err := p.sharedHub.registerFont(parsed, metrics, checksum)
	if err != nil {
		return "", err
	}
	p.recordHubFontShell(entry)
	return entry.id, nil
}

// registerHubExternalFont 通过文档级共享中心并发去重注册外部字体并返回最终文档级ID与定义
// 入参: name 字体名, family 族名, charset 字符集, bold 粗体, italic 斜体
// 返回: string 最终文档级字体ID, *Font 字体定义, error 错误信息
func (p *pdfImporter) registerHubExternalFont(name, family, charset string, bold, italic bool) (string, *Font, error) {
	entry, err := p.sharedHub.registerExternalFont(name, family, charset, bold, italic)
	if err != nil {
		return "", nil, err
	}
	p.recordHubFontShell(entry)
	return entry.id, entry.extFont, nil
}

// registerHubPreparedImage 通过文档级共享中心并发去重注册已预处理图像并返回最终文档级ID
// 入参: data 图像字节, size 像素尺寸, format 格式名, checksum SHA-256摘要, optimized 是否已优化
// 返回: string 最终文档级图像ID, error 格式错误
func (p *pdfImporter) registerHubPreparedImage(data []byte, size image.Point, format string, checksum [32]byte, optimized bool) (string, error) {
	entry, err := p.sharedHub.registerPreparedImage(data, size, format, checksum, p.compression, optimized)
	if err != nil {
		return "", err
	}
	p.recordHubImageShell(entry.id)
	return entry.id, nil
}

// catalogHasEmbeddedOrForm 轻量检测PDF目录是否声明了AcroForm、Names或Collection等可能触发源快照变更的结构
// 返回: bool 是否存在需回退常规写出的目录特性
func (p *pdfImporter) catalogHasEmbeddedOrForm() bool {
	if p == nil || p.reader == nil {
		return true
	}
	for _, key := range []pdfgo.Name{"AcroForm", "Collection", "AF", "OutputIntents", "AA"} {
		if obj, err := p.pdfCatalogObject(key); err != nil || obj != nil {
			return true
		}
	}
	if obj, err := p.pdfCatalogObject("Names"); err != nil {
		return true
	} else if names, ok := obj.(pdfgo.Dictionary); ok && names["EmbeddedFiles"] != nil {
		return true
	}
	return false
}

// hasStreamBlockingFeatures 轻量扫描各页字典与注释列表，提前识别会触发source变更或辅助标引的结构以回退常规路径
// 入参: ctx 取消上下文
// 返回: bool 是否存在需回退常规写出的页级特性
func (p *pdfImporter) hasStreamBlockingFeatures(ctx context.Context) bool {
	if p == nil || p.reader == nil {
		return true
	}
	for _, page := range p.pageOrder {
		if ctx.Err() != nil {
			return true
		}
		if page == nil {
			continue
		}
		if page.Dictionary["AA"] != nil || page.Dictionary["AF"] != nil {
			return true
		}
		rawAnnots := page.Dictionary["Annots"]
		if rawAnnots == nil {
			continue
		}
		resolved, err := p.reader.Resolve(rawAnnots)
		if err != nil {
			return true
		}
		arr, ok := resolved.(pdfgo.Array)
		if !ok {
			return true
		}
		for _, item := range arr {
			if ctx.Err() != nil {
				return true
			}
			annotObj, err := p.reader.Resolve(item)
			if err != nil {
				return true
			}
			dict, ok := annotObj.(pdfgo.Dictionary)
			if !ok {
				return true
			}
			subtype, _ := dict["Subtype"].(pdfgo.Name)
			switch string(subtype) {
			case "Link", "Text", "FreeText", "Line", "Square", "Circle", "Polygon", "PolyLine", "Highlight", "Underline", "Squiggly", "StrikeOut", "Stamp", "Caret", "Ink", "Popup":
			default:
				return true
			}
			if dict["AA"] != nil || dict["AF"] != nil {
				return true
			}
			if dict["AP"] == nil && dict["BS"] == nil && dict["Border"] != nil {
				return true
			}
			if dict["A"] != nil {
				actObj, err := p.reader.Resolve(dict["A"])
				if err != nil {
					return true
				}
				actDict, ok := actObj.(pdfgo.Dictionary)
				if !ok {
					return true
				}
				actType, _ := actDict["S"].(pdfgo.Name)
				if actType != "URI" && actType != "GoTo" {
					return true
				}
			}
		}
	}
	return false
}

// readAt 并发安全地从32KB直接映射只读页缓存读取区间字节，超大块直接透传避免污染缓存
// 入参: ctx 取消Context, dst 目标缓冲, off 起始文件偏移
// 返回: int 实际读取字节数, error 读取、EOF或取消错误
func (c *pdfInputPageCache) readAt(ctx context.Context, dst []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(dst) == 0 {
		return 0, nil
	}
	if off < 0 {
		return 0, fmt.Errorf("negative read offset")
	}
	if off >= c.size {
		return 0, io.EOF
	}
	if len(dst) > pdfInputPassBytes {
		return c.input.ReadAt(dst, off)
	}
	total := 0
	for total < len(dst) {
		curOff := off + int64(total)
		if curOff >= c.size {
			return total, io.EOF
		}
		blockIdx := curOff >> pdfInputBlockShift
		inBlock := int(curOff & (pdfInputBlockSize - 1))
		slot := &c.slots[blockIdx&(pdfInputCacheSlots-1)]
		slot.mu.RLock()
		if slot.block == blockIdx {
			avail := slot.length - inBlock
			if avail <= 0 {
				slot.mu.RUnlock()
				return total, io.EOF
			}
			n := copy(dst[total:], slot.data[inBlock:slot.length])
			slot.mu.RUnlock()
			total += n
			continue
		}
		slot.mu.RUnlock()
		if err := ctx.Err(); err != nil {
			return total, err
		}
		slot.mu.Lock()
		if slot.block != blockIdx {
			if slot.data == nil {
				slot.data = make([]byte, pdfInputBlockSize)
			}
			slot.block = -1
			slot.length = 0
			blockStart := blockIdx << pdfInputBlockShift
			want := int(min(int64(pdfInputBlockSize), c.size-blockStart))
			filled := 0
			var readErr error
			for filled < want {
				nr, err := c.input.ReadAt(slot.data[filled:want], blockStart+int64(filled))
				filled += nr
				if err != nil {
					readErr = err
					break
				}
				if nr == 0 {
					readErr = io.ErrUnexpectedEOF
					break
				}
			}
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				slot.mu.Unlock()
				return total, readErr
			}
			if filled == 0 {
				slot.mu.Unlock()
				return total, io.EOF
			}
			slot.block = blockIdx
			slot.length = filled
		}
		if inBlock >= slot.length {
			slot.mu.Unlock()
			return total, io.EOF
		}
		n := copy(dst[total:], slot.data[inBlock:slot.length])
		slot.mu.Unlock()
		total += n
	}
	return total, nil
}

// Write 将字节流同时写入两路独立maphash累加器
// 入参: p 输入字节切片
// 返回: int 写入字节数, error 恒为nil
func (h *pdfDualMapHash) Write(p []byte) (int, error) {
	_, _ = h.h1.Write(p)
	_, _ = h.h2.Write(p)
	return len(p), nil
}

// Sum 输出32字节去重键副本以兼容既有摘要映射表类型
// 入参: b 目标追加切片
// 返回: []byte 追加32字节指纹后的切片
func (h *pdfDualMapHash) Sum(b []byte) []byte {
	var out [32]byte
	s1 := h.h1.Sum64()
	s2 := h.h2.Sum64()
	binary.LittleEndian.PutUint64(out[0:8], s1)
	binary.LittleEndian.PutUint64(out[8:16], s2)
	binary.LittleEndian.PutUint64(out[16:24], s1^s2)
	out[24] = 0x5B
	return append(b, out[:]...)
}

// Reset 重置双路maphash状态
func (h *pdfDualMapHash) Reset() {
	h.h1.Reset()
	h.h2.Reset()
}

// Size 返回输出指纹字节数
// 返回: int 32字节
func (h *pdfDualMapHash) Size() int { return 32 }

// BlockSize 返回推荐块大小
// 返回: int 64字节
func (h *pdfDualMapHash) BlockSize() int { return 64 }

// remapID 原地替换单个非空资源标识
// 入参: id 待替换标识指针
func (s *pdfRemapState) remapID(id *string) {
	if *id == "" {
		return
	}
	if next, ok := s.idMap[*id]; ok {
		*id = next
	}
}

// remapShdColor 原地重映射渐变节点颜色空间标识
// 入参: color 渐变颜色指针
func (s *pdfRemapState) remapShdColor(color *ShdColor) {
	if color == nil {
		return
	}
	if s.chained {
		if _, ok := s.seenShdCol[color]; ok {
			return
		}
		if s.seenShdCol == nil {
			s.seenShdCol = make(map[*ShdColor]struct{}, 8)
		}
		s.seenShdCol[color] = struct{}{}
	}
	s.remapID(&color.ColorSpace)
}

// remapColor 递归重映射填充或描边颜色及其渐变、底纹中的资源标识
// 入参: color 填充或描边颜色指针
func (s *pdfRemapState) remapColor(color *FillColor) {
	if color == nil {
		return
	}
	if s.chained {
		if _, ok := s.seenColor[color]; ok {
			return
		}
		if s.seenColor == nil {
			s.seenColor = make(map[*FillColor]struct{}, 16)
		}
		s.seenColor[color] = struct{}{}
	}
	s.remapID(&color.ColorSpace)
	if color.AxialShd != nil {
		skip := false
		if s.chained {
			if _, ok := s.seenAxial[color.AxialShd]; ok {
				skip = true
			} else {
				if s.seenAxial == nil {
					s.seenAxial = make(map[*AxialShd]struct{}, 4)
				}
				s.seenAxial[color.AxialShd] = struct{}{}
			}
		}
		if !skip {
			for i := range color.AxialShd.Segment {
				s.remapShdColor(&color.AxialShd.Segment[i].Color)
			}
		}
	}
	if color.RadialShd != nil {
		skip := false
		if s.chained {
			if _, ok := s.seenRadial[color.RadialShd]; ok {
				skip = true
			} else {
				if s.seenRadial == nil {
					s.seenRadial = make(map[*RadialShd]struct{}, 4)
				}
				s.seenRadial[color.RadialShd] = struct{}{}
			}
		}
		if !skip {
			for i := range color.RadialShd.Segment {
				s.remapShdColor(&color.RadialShd.Segment[i].Color)
			}
		}
	}
	if color.GouraudShd != nil {
		skip := false
		if s.chained {
			if _, ok := s.seenGour[color.GouraudShd]; ok {
				skip = true
			} else {
				if s.seenGour == nil {
					s.seenGour = make(map[*GouraudShd]struct{}, 4)
				}
				s.seenGour[color.GouraudShd] = struct{}{}
			}
		}
		if !skip {
			for i := range color.GouraudShd.Point {
				s.remapShdColor(&color.GouraudShd.Point[i].Color)
			}
			s.remapShdColor(color.GouraudShd.BackColor)
		}
	}
	if color.LaGouraudShd != nil {
		skip := false
		if s.chained {
			if _, ok := s.seenLaGour[color.LaGouraudShd]; ok {
				skip = true
			} else {
				if s.seenLaGour == nil {
					s.seenLaGour = make(map[*LaGouraudShd]struct{}, 4)
				}
				s.seenLaGour[color.LaGouraudShd] = struct{}{}
			}
		}
		if !skip {
			for i := range color.LaGouraudShd.Point {
				s.remapShdColor(&color.LaGouraudShd.Point[i].Color)
			}
			s.remapShdColor(color.LaGouraudShd.BackColor)
		}
	}
	if color.Pattern != nil {
		if _, ok := s.seenPat[color.Pattern]; !ok {
			if s.seenPat == nil {
				s.seenPat = make(map[*Pattern]struct{}, 4)
			}
			s.seenPat[color.Pattern] = struct{}{}
			cell := &color.Pattern.CellContent
			s.remapID(&cell.Thumbnail)
			for i := range cell.Objects {
				s.remapOne(&cell.Objects[i])
			}
			for i := range cell.TextObject {
				s.remapText(&cell.TextObject[i])
			}
			for i := range cell.PathObject {
				s.remapPath(&cell.PathObject[i])
			}
			for i := range cell.ImageObject {
				s.remapImage(&cell.ImageObject[i])
			}
			for i := range cell.CompositeObject {
				s.remapComposite(&cell.CompositeObject[i])
			}
			for i := range cell.PageBlock {
				s.remapPageBlock(&cell.PageBlock[i])
			}
		}
	}
}

// remapClips 递归重映射裁剪区域内文本与路径对象的资源标识
// 入参: clips 裁剪集合指针
func (s *pdfRemapState) remapClips(clips *Clips) {
	if clips == nil {
		return
	}
	if _, ok := s.seenClips[clips]; ok {
		return
	}
	if s.seenClips == nil {
		s.seenClips = make(map[*Clips]struct{}, 8)
	}
	s.seenClips[clips] = struct{}{}
	for i := range clips.Clip {
		for j := range clips.Clip[i].Area {
			area := &clips.Clip[i].Area[j]
			s.remapID(&area.DrawParam)
			for k := range area.Text {
				s.remapText(&area.Text[k])
			}
			for k := range area.Path {
				s.remapPath(&area.Path[k])
			}
		}
	}
}

// remapText 原地重映射文本对象的字体、绘制参数、颜色与裁剪资源标识
// 入参: text 文本对象指针
func (s *pdfRemapState) remapText(text *TextObject) {
	if text == nil {
		return
	}
	if s.chained {
		if _, ok := s.seenText[text]; ok {
			return
		}
		if s.seenText == nil {
			s.seenText = make(map[*TextObject]struct{}, 16)
		}
		s.seenText[text] = struct{}{}
	}
	s.remapID(&text.Font)
	s.remapID(&text.DrawParam)
	if text.FillColor != nil {
		s.remapColor(text.FillColor)
	}
	if text.StrokeColor != nil {
		s.remapColor((*FillColor)(text.StrokeColor))
	}
	if text.Clips != nil {
		s.remapClips(text.Clips)
	}
}

// remapPath 原地重映射路径对象的绘制参数、颜色与裁剪资源标识
// 入参: path 路径对象指针
func (s *pdfRemapState) remapPath(path *PathObject) {
	if path == nil {
		return
	}
	if s.chained {
		if _, ok := s.seenPath[path]; ok {
			return
		}
		if s.seenPath == nil {
			s.seenPath = make(map[*PathObject]struct{}, 16)
		}
		s.seenPath[path] = struct{}{}
	}
	s.remapID(&path.DrawParam)
	if path.FillColor != nil {
		s.remapColor(path.FillColor)
	}
	if path.StrokeColor != nil {
		s.remapColor((*FillColor)(path.StrokeColor))
	}
	if path.Clips != nil {
		s.remapClips(path.Clips)
	}
}

// remapImage 原地重映射图像对象的媒体、遮罩、替代、边框与裁剪资源标识
// 入参: img 图像对象指针
func (s *pdfRemapState) remapImage(img *ImageObject) {
	if img == nil {
		return
	}
	if s.chained {
		if _, ok := s.seenImage[img]; ok {
			return
		}
		if s.seenImage == nil {
			s.seenImage = make(map[*ImageObject]struct{}, 8)
		}
		s.seenImage[img] = struct{}{}
	}
	s.remapID(&img.ResourceID)
	s.remapID(&img.ImageMask)
	s.remapID(&img.Substitution)
	s.remapID(&img.DrawParam)
	if img.Clips != nil {
		s.remapClips(img.Clips)
	}
	if img.Border != nil {
		skip := false
		if s.chained {
			if _, ok := s.seenBorder[img.Border]; ok {
				skip = true
			} else {
				if s.seenBorder == nil {
					s.seenBorder = make(map[*ImageBorder]struct{}, 4)
				}
				s.seenBorder[img.Border] = struct{}{}
			}
		}
		if !skip && img.Border.BorderColor != nil {
			s.remapColor((*FillColor)(img.Border.BorderColor))
		}
	}
}

// remapComposite 原地重映射复合图形对象的引用、绘制参数与裁剪资源标识
// 入参: comp 复合图形对象指针
func (s *pdfRemapState) remapComposite(comp *CompositeObject) {
	if comp == nil {
		return
	}
	if s.chained {
		if _, ok := s.seenComp[comp]; ok {
			return
		}
		if s.seenComp == nil {
			s.seenComp = make(map[*CompositeObject]struct{}, 8)
		}
		s.seenComp[comp] = struct{}{}
	}
	s.remapID(&comp.ResourceID)
	s.remapID(&comp.DrawParam)
	if comp.Clips != nil {
		s.remapClips(comp.Clips)
	}
}

// remapPageBlock 递归重映射页块内全部图形对象的资源标识
// 入参: block 页块指针
func (s *pdfRemapState) remapPageBlock(block *PageBlock) {
	if block == nil {
		return
	}
	if s.chained {
		if _, ok := s.seenBlock[block]; ok {
			return
		}
		if s.seenBlock == nil {
			s.seenBlock = make(map[*PageBlock]struct{}, 8)
		}
		s.seenBlock[block] = struct{}{}
	}
	for i := range block.Objects {
		s.remapOne(&block.Objects[i])
	}
	for i := range block.TextObject {
		s.remapText(&block.TextObject[i])
	}
	for i := range block.PathObject {
		s.remapPath(&block.PathObject[i])
	}
	for i := range block.ImageObject {
		s.remapImage(&block.ImageObject[i])
	}
	for i := range block.CompositeObject {
		s.remapComposite(&block.CompositeObject[i])
	}
	for i := range block.PageBlock {
		s.remapPageBlock(&block.PageBlock[i])
	}
}

// remapOne 分派重映射单个图形包装对象
// 入参: obj 图形对象指针
func (s *pdfRemapState) remapOne(obj *GraphicObject) {
	switch obj.Type {
	case "TextObject", "Text":
		s.remapText(obj.TextObject)
	case "PathObject", "Path":
		s.remapPath(obj.PathObject)
	case "ImageObject":
		s.remapImage(obj.ImageObject)
	case "CompositeObject":
		s.remapComposite(obj.CompositeObject)
	}
}

// newBaseVisitor 创建统一携带告警、引用解析与PostScript策略的基础访问器
// 返回: pdfgo.Visitor 基础访问器
func (p *pdfImporter) newBaseVisitor() pdfgo.Visitor {
	v := pdfgo.Visitor{Warning: p.warning, Reference: p.referencePage}
	if p.warning != nil {
		v.PostScript = func(pdfgo.PostScriptMark) error {
			p.addWarning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PostScript XObject skipped in OFD conversion"})
			return nil
		}
	}
	return v
}

// addWarning 记录单次告警并自动聚合同类重复条目
// 入参: warning 诊断条目
func (p *pdfImporter) addWarning(warning pdfgo.Diagnostic) {
	p.addWarningCount(Diagnostic{Page: warning.Page, Offset: warning.Offset, Message: warning.Message}, 1)
}

// addWarningCount 按指定次数累计同类告警，超页阈值时折叠至文档级汇总条目
// 入参: warning 原始诊断条目, count 出现次数
func (p *pdfImporter) addWarningCount(warning Diagnostic, count int) {
	if count <= 0 {
		count = 1
	}
	base := warning.Message
	p.warningTotal += count
	key := pdfWarningKey{page: warning.Page, message: base}
	if idx, ok := p.warningIndex[key]; ok {
		p.warningCounts[idx] += count
		p.report.Warnings[idx].Message = formatPDFWarningMessage(p.warningBases[idx], p.warningCounts[idx])
		return
	}
	if warning.Page > 0 && p.warningMsgPages[base] >= pdfWarningPageLimit {
		summaryKey := pdfWarningKey{page: 0, message: base}
		if idx, ok := p.warningIndex[summaryKey]; ok {
			p.warningCounts[idx] += count
			p.report.Warnings[idx].Message = formatPDFWarningMessage(p.warningBases[idx], p.warningCounts[idx])
			return
		}
		warning.Page = 0
		key = summaryKey
	}
	if p.warningIndex == nil {
		p.warningIndex = make(map[pdfWarningKey]int)
	}
	if warning.Page > 0 {
		if p.warningMsgPages == nil {
			p.warningMsgPages = make(map[string]int)
		}
		p.warningMsgPages[base]++
	}
	idx := len(p.report.Warnings)
	p.warningIndex[key] = idx
	p.warningBases = append(p.warningBases, base)
	p.warningCounts = append(p.warningCounts, count)
	warning.Message = formatPDFWarningMessage(base, count)
	p.report.Warnings = append(p.report.Warnings, warning)
}

// warningEntries 导出带原始消息及计数的告警切片，供并发或注解合并复用
// 返回: []pdfWarningEntry 告警条目
func (p *pdfImporter) warningEntries() []pdfWarningEntry {
	if len(p.report.Warnings) == 0 {
		return nil
	}
	entries := make([]pdfWarningEntry, len(p.report.Warnings))
	for i, w := range p.report.Warnings {
		count := 1
		if i < len(p.warningCounts) {
			count = p.warningCounts[i]
		}
		if i < len(p.warningBases) {
			w.Message = p.warningBases[i]
		}
		entries[i] = pdfWarningEntry{diagnostic: w, count: count}
	}
	return entries
}

// resetWarnings 清空局部或工作Goroutine的告警聚合状态
func (p *pdfImporter) resetWarnings() {
	p.report.Warnings = nil
	p.warningIndex = nil
	p.warningMsgPages = nil
	p.warningCounts = nil
	p.warningBases = nil
	p.warningTotal = 0
}

// saveWarningState 保存当前告警列表及计数快照
// 返回: pdfWarningState 快照状态
func (p *pdfImporter) saveWarningState() pdfWarningState {
	return pdfWarningState{
		length: len(p.report.Warnings),
		total:  p.warningTotal,
		counts: slices.Clone(p.warningCounts),
	}
}

// restoreWarningState 按快照还原告警列表、计数及索引
// 入参: state 快照状态
func (p *pdfImporter) restoreWarningState(state pdfWarningState) {
	p.report.Warnings = p.report.Warnings[:state.length:state.length]
	if state.length <= len(p.warningBases) {
		p.warningBases = p.warningBases[:state.length:state.length]
	}
	p.warningCounts = state.counts
	p.warningTotal = state.total
	if state.length == 0 {
		p.warningIndex = nil
		p.warningMsgPages = nil
		return
	}
	p.warningIndex = make(map[pdfWarningKey]int, state.length)
	p.warningMsgPages = make(map[string]int)
	for i := range state.length {
		base := p.warningBases[i]
		count := p.warningCounts[i]
		p.report.Warnings[i].Message = formatPDFWarningMessage(base, count)
		p.warningIndex[pdfWarningKey{page: p.report.Warnings[i].Page, message: base}] = i
		if p.report.Warnings[i].Page > 0 {
			p.warningMsgPages[base]++
		}
	}
}

// beginPage 初始化当前页面的坐标变换及全部逐页临时状态
// 入参: ctx 取消上下文, index 页面索引, page PDF页面
func (p *pdfImporter) beginPage(ctx context.Context, index int, page *pdfgo.Page) {
	p.ctx = ctx
	p.renderer.pageContext = ctx
	matrix, width, height := codecpdf.PageMatrix(page)
	p.matrix = matrix
	p.patternOffset = pdfgo.Point{}
	p.page = index
	p.editorPage = p.resolveEditorPageIndex(index)
	p.rasterWarned = false
	p.pageBox = page.CropBox
	p.pageWidth = width
	p.pageHeight = height
	p.localCoords = false
	p.objects = nil
	p.deferObjects = nil
	p.maskClips = make(map[*pdfgo.SoftMask]pdfgo.Path)
	p.maskClipFailed = nil
	p.clipTexts = make(map[*pdfgo.TextClip]pdfClipTextEntry)
	p.compositeCache = nil
	clear(p.compositeNodes)
	if cap(p.compositeNodes) > 8192 {
		p.compositeNodes = nil
	} else {
		p.compositeNodes = p.compositeNodes[:0]
	}
	p.compositeSpace = nil
	p.compositeBackdropPage = nil
	p.compositeBackdropLoaded = false
	p.compositeBackdropNodes = nil
	p.transferModel = ""
	p.transferBackdrop = false
	p.patternCells = nil
	p.patternOrigins = nil
	p.textOrigins = nil
	p.recentTexts = p.recentTexts[:0]
	if p.recentTextRows != nil {
		clear(p.recentTextRows)
	}
	p.clipPaths = nil
	p.localFormCounts = nil
	p.neighborFormRefs = nil
	p.pageSeenForms = nil
	p.imageScaleBoost = 0
	p.annotationData = nil
	p.annotationBindings = nil
	p.collectAnnotations = false
	p.preparedAnnotations = nil
	p.preRenderedWidgets = nil
	p.preRenderChainValid = false
	p.currentAnnotIndex = -1
	p.movieBounds = nil
}

// clearPageState 清空当前页面的临时状态，避免取消回滚后残留跨页数据
func (p *pdfImporter) clearPageState() {
	p.patternOffset = pdfgo.Point{}
	p.movieBounds = nil
	p.objects = nil
	p.recentTexts = p.recentTexts[:0]
	if p.recentTextRows != nil {
		clear(p.recentTextRows)
	}
	p.annotationData = nil
	p.annotationBindings = nil
	p.collectAnnotations = false
	p.preparedAnnotations = nil
	p.preRenderedWidgets = nil
	p.preRenderChainValid = false
	p.currentAnnotIndex = -1
	p.compositeCache = nil
	clear(p.compositeNodes)
	if cap(p.compositeNodes) > 8192 {
		p.compositeNodes = nil
	} else {
		p.compositeNodes = p.compositeNodes[:0]
	}
	p.compositeSpace = nil
	p.compositeBackdropPage = nil
	p.compositeBackdropLoaded = false
	p.compositeBackdropNodes = nil
	p.transferModel = ""
	p.transferBackdrop = false
	p.maskClips = nil
	p.maskClipFailed = nil
	p.patternCells = nil
	p.patternOrigins = nil
	p.clipTexts = nil
	p.textOrigins = nil
	p.recentTexts = p.recentTexts[:0]
	if p.recentTextRows != nil {
		clear(p.recentTextRows)
	}
	p.clipPaths = nil
	p.localFormCounts = nil
	p.neighborFormRefs = nil
	p.pageSeenForms = nil
	p.imageScaleBoost = 0
	if p.nodeArena != nil {
		p.nodeArena.reset()
	}
}

// hasReferenceDocuments 判断当前导入器是否可能存在来自非主文档的引用对象
// 返回: bool 是否使用外部或内嵌引用文档
func (p *pdfImporter) hasReferenceDocuments() bool {
	return p.resolveFile != nil || p.resolveReference != nil || p.usedReferences
}

// referencePage 衔接PDF访问器与当前导入会话的引用文档缓存
// 入参: ctx 取消上下文, source 来源文档, reference 引用目标
// 返回: *pdfgo.Page 目标页面，不可用时为空, error 取消或调用方解析错误
func (p *pdfImporter) referencePage(ctx context.Context, source *pdfgo.Reader, reference pdfgo.ReferenceXObject) (*pdfgo.Page, error) {
	if p.references == nil {
		p.references = &codecpdf.ReferenceCache{}
	}
	page, err := p.references.Resolve(ctx, source, reference, p.resolveFile, p.resolveReference, p.warning)
	if page != nil {
		p.usedReferences = true
	}
	return page, err
}

// mergeReferences 回传或关闭子导入器新建的外部引用缓存并合并引用标记
// 入参: child 子导入器
func (p *pdfImporter) mergeReferences(child *pdfImporter) {
	if child.references != nil && child.references != p.references {
		if p.references == nil {
			p.references = child.references
		} else {
			child.references.Close()
			child.references = p.references
		}
	}
	p.usedReferences = p.usedReferences || child.usedReferences
}

// pageAnnotations 保留不可显示的源注解声明，其他注解仍按原顺序读取
// 入参: ctx 取消上下文, page PDF页面
// 返回: []pdfgo.Annotation 可显示的注解, error 输入、取消或严格校验错误
func (p *pdfImporter) pageAnnotations(ctx context.Context, page *pdfgo.Page) ([]pdfgo.Annotation, error) {
	annotations, err := page.AnnotationsContext(ctx)
	if err == nil || p.warning == nil || !pdfAuxiliaryError(err) {
		return annotations, err
	}
	object := page.Dictionary["Annots"]
	if err := p.recoverPDFObject(ctx, "Page.Annots", object, err); err != nil {
		return nil, err
	}
	value, err := p.reader.Resolve(object)
	if err != nil {
		return nil, p.recoverPDFObject(ctx, "Page.Annots", object, err)
	}
	array, ok := value.(pdfgo.Array)
	if !ok {
		return nil, ctx.Err()
	}
	for index, object := range array {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		candidate := *page
		candidate.Dictionary = maps.Clone(page.Dictionary)
		candidate.Dictionary["Annots"] = pdfgo.Array{object}
		items, err := candidate.AnnotationsContext(ctx)
		if err != nil && pdfAuxiliaryError(err) {
			value, resolveErr := p.reader.Resolve(object)
			if resolveErr != nil && !pdfAuxiliaryError(resolveErr) {
				return nil, resolveErr
			}
			if dict, ok := value.(pdfgo.Dictionary); ok && dict["AP"] != nil {
				subtype, resolveErr := p.reader.Resolve(dict["Subtype"])
				if resolveErr != nil && !pdfAuxiliaryError(resolveErr) {
					return nil, resolveErr
				}
				if _, named := subtype.(pdfgo.Name); !named && resolveErr == nil {
					dict = maps.Clone(dict)
					dict["Subtype"] = pdfgo.Name("Stamp")
					candidate.Dictionary["Annots"] = pdfgo.Array{dict}
					items, err = candidate.AnnotationsContext(ctx)
				}
			}
		}
		if err != nil {
			if !pdfAuxiliaryError(err) {
				return nil, err
			}
			p.warning(pdfgo.Diagnostic{Message: fmt.Sprintf("PDF annotation %d retained without appearance: %v", index+1, err)})
			continue
		}
		if len(items) == 1 && items[0].Reference == (pdfgo.Reference{}) {
			items[0].Reference, _ = object.(pdfgo.Reference)
		}
		annotations = append(annotations, items...)
	}
	return annotations, ctx.Err()
}

// objectValidation 在单次导入中共享不可变资源的校验结果，隔离局部编辑器
// 返回: *editorValidation 当前编辑器的构建校验会话
func (p *pdfImporter) objectValidation() *editorValidation {
	if p.validation == nil || p.validation.Editor != p.editor {
		p.validation = &editorValidation{Editor: p.editor}
	}
	return p.validation
}

// appendSequenceObject 追加对象并保留来源区段，供复合对象优化核对边界
// 入参: object 独立导入对象, sequence 来源区段
func (p *pdfImporter) appendSequenceObject(object GraphicObject, sequence *pdfgo.ContentSequence) {
	p.appendOriginObject(object, pdfObjectOrigin{sequence: sequence})
}

// appendOriginObject 追加对象并保留全部来源区段
// 入参: object 独立导入对象, origin 来源区段
func (p *pdfImporter) appendOriginObject(object GraphicObject, origin pdfObjectOrigin) {
	if len(p.patternOrigins) != 0 {
		var fill *FillColor
		var stroke *StrokeColor
		switch object.Type {
		case "PathObject":
			fill, stroke = object.PathObject.FillColor, object.PathObject.StrokeColor
		case "TextObject":
			fill, stroke = object.TextObject.FillColor, object.TextObject.StrokeColor
		}
		if fill != nil {
			if source, ok := p.patternOrigins[fill.Pattern]; ok {
				origin = origin.merge(source)
			}
		}
		if stroke != nil {
			if source, ok := p.patternOrigins[stroke.Pattern]; ok {
				origin = origin.merge(source)
			}
		}
	}
	if p.objects == nil {
		p.objects = &pdfObjectBuffer{}
	}
	p.objects.appendOrigin(object, origin)
}

// commitObjects 将当前页面待转换对象写入编辑文档
// 返回: error 对象写入错误
func (p *pdfImporter) commitObjects() error {
	if p.objects.len() == 0 {
		return nil
	}
	objects, err := p.objects.data(p.ctx)
	if err != nil {
		return err
	}
	objects, mergedText, err := p.finalizeTextObjects(objects)
	p.deferObjects = nil
	if err != nil {
		return err
	}
	p.report.TextObjects -= mergedText
	objects, err = p.sharedClipObjects(objects)
	if err != nil {
		return err
	}
	var bindings []pdfStructureBinding
	if p.structureBindings != nil {
		bindings, err = p.objects.structureBindings(p.ctx)
		if err != nil {
			return err
		}
	}
	targetIdx := p.targetEditorPage()
	if targetIdx < 0 {
		p.objects = nil
		return nil
	}
	if err := p.objectValidation().appendOwnedObjects(p.ctx, targetIdx, objects); err != nil {
		return err
	}
	if p.structureBindings != nil {
		p.structureBindings.append(p.editor.pages[targetIdx].ID, objects, bindings)
	}
	p.objects = nil
	return nil
}

// resolveEditorPageIndex 将PDF源页零基索引映射到当前编辑器页面切片中的实时下标，已删除页返回-1
// 入参: sourceIndex PDF源页零基索引
// 返回: int 编辑器当前页面下标，未找到时返回-1
func (p *pdfImporter) resolveEditorPageIndex(sourceIndex int) int {
	if p == nil || p.editor == nil || sourceIndex < 0 {
		return -1
	}
	if sourceIndex >= len(p.pageOrder) {
		if sourceIndex < len(p.editor.pages) {
			return sourceIndex
		}
		return -1
	}
	targetID := p.pageIDs[p.pageOrder[sourceIndex].Reference]
	if targetID == "" {
		if sourceIndex < len(p.editor.pages) {
			return sourceIndex
		}
		return -1
	}
	if sourceIndex < len(p.editor.pages) && p.editor.pages[sourceIndex].ID == targetID {
		return sourceIndex
	}
	for i := range p.editor.pages {
		if p.editor.pages[i].ID == targetID {
			return i
		}
	}
	return -1
}

// targetEditorPage 返回当前正在转换页面对应的编辑器实时下标
// 返回: int 编辑器当前页面下标
func (p *pdfImporter) targetEditorPage() int {
	if p.editorPage >= 0 && p.editorPage < len(p.editor.pages) {
		return p.editorPage
	}
	return p.resolveEditorPageIndex(p.page)
}

// sourcePageID 返回PDF源页索引对应的初始OFD页面标识
// 入参: sourceIndex PDF源页零基索引
// 返回: string 页面标识
func (p *pdfImporter) sourcePageID(sourceIndex int) string {
	if sourceIndex >= 0 && sourceIndex < len(p.pageOrder) {
		if id := p.pageIDs[p.pageOrder[sourceIndex].Reference]; id != "" {
			return id
		}
	}
	if sourceIndex >= 0 && sourceIndex < len(p.editor.pages) {
		return p.editor.pages[sourceIndex].ID
	}
	return ""
}

// mergeColorSpaceResource 将工作Goroutine产生的颜色空间资源按特征去重合并到主编辑器
// 入参: resource 工作Goroutine颜色空间资源, batchResources 同页增量资源切片
// 返回: string 主编辑器颜色空间标识, error 注册错误
func (p *pdfImporter) mergeColorSpaceResource(resource editorResource, batchResources []editorResource) (string, error) {
	space := resource.space
	profileData := colorSpaceProfileData(resource, p.editor.source, batchResources, p.editor.resources)
	if space.Profile != "" && len(profileData) == 0 {
		return "", fmt.Errorf("missing ICC profile data for color space %s", space.Profile)
	}
	if space.Profile == "" && len(profileData) == 0 && len(space.Palette) == 0 {
		if space.Type == "CMYK" && space.BitsPerComponent == 16 {
			if p.cmykSpace == "" {
				cmykID, err := p.editor.nextID()
				if err != nil {
					return "", err
				}
				p.cmykSpace = cmykID
				p.editor.resources = append(p.editor.resources, editorResource{space: &ColorSpace{ID: p.cmykSpace, Type: "CMYK", BitsPerComponent: 16}})
			}
			return p.cmykSpace, nil
		}
		if space.Type == "RGB" && space.BitsPerComponent == 16 {
			if p.rgbSpace == "" {
				id, err := p.editor.AddColorSpace(ColorSpace{Type: "RGB", BitsPerComponent: 16}, nil)
				if err != nil {
					return "", err
				}
				p.rgbSpace = id
			}
			return p.rgbSpace, nil
		}
	}
	if p.mergedColorSpaces == nil {
		p.mergedColorSpaces = make(map[[32]byte]string)
		for _, existing := range p.editor.resources {
			if existing.space != nil {
				existingData := colorSpaceProfileData(existing, p.editor.source, p.editor.resources)
				if existing.space.Profile != "" && len(existingData) == 0 {
					continue
				}
				p.mergedColorSpaces[colorSpaceResourceDigest(*existing.space, existingData)] = existing.space.ID
			}
		}
	}
	key := colorSpaceResourceDigest(*space, profileData)
	if id, ok := p.mergedColorSpaces[key]; ok {
		return id, nil
	}
	id, err := p.editor.AddColorSpace(ColorSpace{Type: space.Type, BitsPerComponent: space.BitsPerComponent, Palette: space.Palette}, profileData)
	if err != nil {
		return "", err
	}
	p.mergedColorSpaces[key] = id
	return id, nil
}

// registerMergedForm 对重映射后的复合图形对象按内容去重并注册到主编辑器
// 入参: ctx 取消上下文, objects 已重映射的局部对象, width 资源宽度, height 资源高度
// 返回: string 主编辑器复合图形标识, error 编码或注册错误
func (p *pdfImporter) registerMergedForm(ctx context.Context, objects []GraphicObject, width, height float64) (string, error) {
	if p.formResources == nil || p.formResources.editor != p.editor {
		p.formResources = &pdfFormCache{editor: p.editor, entries: *newRenderCache[[32]byte, pdfFormResource](p.runtime, 32<<20)}
	}
	cache := p.formResources
	defer cache.reset()
	content, err := cache.encodeSlice(ctx, objects, width, height)
	if err != nil {
		return "", err
	}
	key := sha256.Sum256(content)
	resource, found := cache.entries.get(key)
	if !found || !bytes.Equal(resource.content, content) {
		id, err := p.objectValidation().addOwnedVector(ctx, objects, width, height)
		if err != nil {
			return "", err
		}
		resource = pdfFormResource{id: id}
		if len(content) <= cache.entries.limit-len(id)-128 {
			resource.content = bytes.Clone(content)
			cache.entries.put(key, resource, cap(resource.content)+len(id)+128)
		}
	}
	return resource.id, nil
}

// hasDocumentStructure 判断源PDF文档目录是否声明了有效逻辑结构树
// 返回: bool 文档是否存在逻辑结构树
func (p *pdfImporter) hasDocumentStructure() bool {
	if p.reader == nil {
		return false
	}
	if p.structureBindings != nil && p.structureBindings.invalid[p.reader] {
		return false
	}
	raw, err := p.pdfCatalogObject("StructTreeRoot")
	if err != nil {
		return true
	}
	if raw == nil {
		return false
	}
	value, err := p.reader.Resolve(raw)
	return err != nil || value != nil
}

// resourcesHaveStructure 递归检查页面资源中的XObject、Pattern与软蒙版组是否携带结构绑定字段
// 入参: ctx 取消上下文, resources 资源字典
// 返回: bool 是否存在带StructParents或StructParent的资源流
func (p *pdfImporter) resourcesHaveStructure(ctx context.Context, resources pdfgo.Dictionary) bool {
	if len(resources) == 0 || p.reader == nil {
		return false
	}
	seen := make(map[pdfgo.Reference]bool)
	var inspect func(dict pdfgo.Dictionary, depth int) bool
	inspectStream := func(entry pdfgo.Object, requireForm bool, depth int) bool {
		if ctx.Err() != nil {
			return true
		}
		if ref, ok := entry.(pdfgo.Reference); ok {
			if seen[ref] {
				return false
			}
			seen[ref] = true
		}
		resolved, err := p.reader.Resolve(entry)
		if err != nil {
			return true
		}
		stream, ok := resolved.(*pdfgo.Stream)
		if !ok || stream == nil {
			return false
		}
		if stream.Dictionary["StructParents"] != nil || stream.Dictionary["StructParent"] != nil {
			return true
		}
		if requireForm {
			subtype, err := p.reader.Resolve(stream.Dictionary["Subtype"])
			if err != nil {
				return true
			}
			if subtype != pdfgo.Name("Form") {
				return false
			}
		}
		resVal, err := p.reader.Resolve(stream.Dictionary["Resources"])
		if err != nil {
			return true
		}
		if resDict, ok := resVal.(pdfgo.Dictionary); ok && inspect(resDict, depth+1) {
			return true
		}
		return false
	}
	inspect = func(dict pdfgo.Dictionary, depth int) bool {
		if dict == nil || depth > 8 || ctx.Err() != nil {
			return depth > 8 || ctx.Err() != nil
		}
		xobjVal, err := p.reader.Resolve(dict["XObject"])
		if err != nil {
			return true
		}
		if xobjs, ok := xobjVal.(pdfgo.Dictionary); ok {
			for _, entry := range xobjs {
				if inspectStream(entry, true, depth) {
					return true
				}
			}
		}
		patVal, err := p.reader.Resolve(dict["Pattern"])
		if err != nil {
			return true
		}
		if pats, ok := patVal.(pdfgo.Dictionary); ok {
			for _, entry := range pats {
				if inspectStream(entry, false, depth) {
					return true
				}
			}
		}
		gsVal, err := p.reader.Resolve(dict["ExtGState"])
		if err != nil {
			return true
		}
		if states, ok := gsVal.(pdfgo.Dictionary); ok {
			for _, entry := range states {
				if ctx.Err() != nil {
					return true
				}
				if ref, ok := entry.(pdfgo.Reference); ok {
					if seen[ref] {
						continue
					}
					seen[ref] = true
				}
				resolved, err := p.reader.Resolve(entry)
				if err != nil {
					return true
				}
				gsDict, ok := resolved.(pdfgo.Dictionary)
				if !ok || gsDict == nil {
					continue
				}
				smaskObj := gsDict["SMask"]
				if smaskObj == nil {
					continue
				}
				if ref, ok := smaskObj.(pdfgo.Reference); ok {
					if seen[ref] {
						continue
					}
					seen[ref] = true
				}
				smaskVal, err := p.reader.Resolve(smaskObj)
				if err != nil {
					return true
				}
				if smaskDict, ok := smaskVal.(pdfgo.Dictionary); ok && smaskDict["G"] != nil && inspectStream(smaskDict["G"], false, depth) {
					return true
				}
			}
		}
		return false
	}
	return inspect(resources, 0)
}

// pageContentFingerprintDirect 在已确认页面无结构标记的前提下计算内容流与资源的确定性指纹
// 入参: ctx 取消Context, page PDF页面
// 返回: [32]byte 内容指纹, bool 是否满足安全复用条件
func (p *pdfImporter) pageContentFingerprintDirect(ctx context.Context, page *pdfgo.Page) ([32]byte, bool) {
	if page == nil || page.Dictionary["StructParents"] != nil || ctx.Err() != nil {
		return [32]byte{}, false
	}
	h := newPDFDualMapHash()
	var buf [8]byte
	writeU64 := func(v uint64) {
		binary.LittleEndian.PutUint64(buf[:], v)
		h.Write(buf[:])
	}
	contents := page.Dictionary["Contents"]
	if contents == nil {
		h.Write([]byte("C0"))
	} else {
		var refs []pdfgo.Reference
		if ref, ok := contents.(pdfgo.Reference); ok {
			resolved, err := p.reader.Resolve(ref)
			if err != nil {
				return [32]byte{}, false
			}
			if arr, ok := resolved.(pdfgo.Array); ok {
				for _, item := range arr {
					r, ok := item.(pdfgo.Reference)
					if !ok {
						return [32]byte{}, false
					}
					refs = append(refs, r)
				}
			} else if _, ok := resolved.(*pdfgo.Stream); ok {
				refs = append(refs, ref)
			} else {
				return [32]byte{}, false
			}
		} else if arr, ok := contents.(pdfgo.Array); ok {
			for _, item := range arr {
				r, ok := item.(pdfgo.Reference)
				if !ok {
					return [32]byte{}, false
				}
				refs = append(refs, r)
			}
		} else {
			return [32]byte{}, false
		}
		h.Write([]byte("CR"))
		writeU64(uint64(len(refs)))
		for _, ref := range refs {
			writeU64(uint64(ref.Number))
			writeU64(uint64(ref.Generation))
		}
	}
	for _, value := range []float64{page.CropBox.XMin, page.CropBox.YMin, page.CropBox.XMax, page.CropBox.YMax, page.MediaBox.XMin, page.MediaBox.YMin, page.MediaBox.XMax, page.MediaBox.YMax, page.UserUnit} {
		writeU64(math.Float64bits(value))
	}
	writeU64(uint64(page.Rotation))
	h.Write([]byte("RS"))
	if !hashPDFObject(h, page.Resources, 0) {
		return [32]byte{}, false
	}
	h.Write([]byte("GR"))
	if !hashPDFObject(h, page.Dictionary["Group"], 0) {
		return [32]byte{}, false
	}
	h.Write([]byte("TR"))
	if !hashPDFObject(h, page.Dictionary["Trans"], 0) {
		return [32]byte{}, false
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, true
}

// canParallelAnnotations 检查当前页全部注解是否仅依赖静态外观与本页背景，不含文档级目标、附件、媒体或触发动作
// 入参: ctx 工作上下文, annotations 当前页全部注解, strict 是否严格模式
// 返回: bool 是否可在工作Goroutine并发预处理
func (p *pdfImporter) canParallelAnnotations(ctx context.Context, annotations []pdfgo.Annotation, strict bool) bool {
	if len(annotations) == 0 {
		return true
	}
	markups, err := p.reader.ReadThreeDMarkups(ctx, annotations)
	if err != nil || len(markups) != 0 {
		return false
	}
	for _, annot := range annotations {
		switch annot.Subtype {
		case "Stamp", "Watermark", "Highlight", "Underline", "Squiggly", "StrikeOut", "Text", "FreeText", "Line", "Square", "Circle", "Polygon", "PolyLine", "Caret", "Ink", "Popup", "Widget", "Redact":
		default:
			return false
		}
		if annot.Dictionary["AA"] != nil || annot.Dictionary["OC"] != nil {
			return false
		}
		if annot.Subtype != "Widget" && annot.Dictionary["A"] != nil {
			return false
		}
		if annot.Subtype == "Widget" {
			if strict {
				return false
			}
			field, err := p.reader.ReadField(annot)
			if err != nil || field["AA"] != nil || field["OC"] != nil {
				return false
			}
		}
	}
	return true
}

// rollbackPageUndo 按增量回滚日志逆向撤回本页新增的PDF目标、附件、媒体、告警与组缓存条目
// 入参: log 增量回滚日志
func (p *pdfImporter) rollbackPageUndo(log *pdfPageUndoLog) {
	if log == nil {
		return
	}
	if !log.destHad {
		p.editor.pdfDestinations = nil
	} else if p.editor.pdfDestinations != nil {
		for i := len(log.destEntries) - 1; i >= 0; i-- {
			entry := log.destEntries[i]
			if entry.existed {
				p.editor.pdfDestinations.targets[entry.key] = entry.prev
			} else {
				delete(p.editor.pdfDestinations.targets, entry.key)
			}
		}
	}
	for i := len(log.attachmentIDs) - 1; i >= 0; i-- {
		delete(p.attachmentIDs, log.attachmentIDs[i])
	}
	for i := len(log.mediaResources) - 1; i >= 0; i-- {
		delete(p.mediaResources, log.mediaResources[i])
	}
	for i := len(log.mediaInstances) - 1; i >= 0; i-- {
		delete(p.mediaInstances, log.mediaInstances[i])
	}
	for i := len(log.modelAttachments) - 1; i >= 0; i-- {
		delete(p.modelAttachments, log.modelAttachments[i])
	}
	for i := len(log.fontWarnings) - 1; i >= 0; i-- {
		delete(p.fontWarnings, log.fontWarnings[i])
	}
	for i := len(log.halftoneWarnings) - 1; i >= 0; i-- {
		delete(p.halftoneWarnings, log.halftoneWarnings[i])
	}
	for i := len(log.halftoneWarningMessages) - 1; i >= 0; i-- {
		delete(p.halftoneWarningMessages, log.halftoneWarningMessages[i])
	}
	for i := len(log.isolatedGroupImages) - 1; i >= 0; i-- {
		delete(p.isolatedGroupImages, log.isolatedGroupImages[i])
	}
	if !log.renditionsHad {
		p.renditions = nil
	} else if p.renditions != nil {
		for i := len(log.renditionMedia) - 1; i >= 0; i-- {
			delete(p.renditions.media, log.renditionMedia[i])
		}
	}
}

// recordPDFDestination 写入PDF跳转目标并在活动事务内追加增量回滚记录
// 入参: dest OFD跳转目标, target PDF原始定位语义
func (p *pdfImporter) recordPDFDestination(dest Dest, target pdfgo.DestinationTarget) {
	if p.undoLog != nil {
		key := pdfDestinationKey(dest)
		var prev PDFDestinationTarget
		existed := false
		if p.editor.pdfDestinations != nil {
			prev, existed = p.editor.pdfDestinations.targets[key]
		}
		p.undoLog.destEntries = append(p.undoLog.destEntries, pdfDestUndoEntry{key: key, prev: prev, existed: existed})
	}
	p.editor.setPDFDestination(dest, target)
}

// recordUndoAttachmentID 记录本页新增附件键以便取消时回滚
// 入参: key 附件去重键
func (p *pdfImporter) recordUndoAttachmentID(key pdfAttachmentKey) {
	if p.undoLog != nil {
		p.undoLog.attachmentIDs = append(p.undoLog.attachmentIDs, key)
	}
}

// recordUndoMediaResource 记录本页新增媒体资源键以便取消时回滚
// 入参: key 媒体文件键
func (p *pdfImporter) recordUndoMediaResource(key pdfMediaFileKey) {
	if p.undoLog != nil {
		p.undoLog.mediaResources = append(p.undoLog.mediaResources, key)
	}
}

// recordUndoMediaInstance 记录本页新增媒体实例键以便取消时回滚
// 入参: key 媒体实例键
func (p *pdfImporter) recordUndoMediaInstance(key pdfMediaInstanceKey) {
	if p.undoLog != nil {
		p.undoLog.mediaInstances = append(p.undoLog.mediaInstances, key)
	}
}

// recordUndoModelAttachment 记录本页新增三维模型附件键以便取消时回滚
// 入参: stream 模型数据流指针
func (p *pdfImporter) recordUndoModelAttachment(stream *pdfgo.Stream) {
	if p.undoLog != nil {
		p.undoLog.modelAttachments = append(p.undoLog.modelAttachments, stream)
	}
}

// recordUndoFontWarning 记录本页新增字体去重告警键以便取消时回滚
// 入参: key 告警去重键
func (p *pdfImporter) recordUndoFontWarning(key string) {
	if p.undoLog != nil {
		p.undoLog.fontWarnings = append(p.undoLog.fontWarnings, key)
	}
}

// recordUndoHalftoneWarning 记录本页新增半调去重指针以便取消时回滚
// 入参: h 半调对象指针
func (p *pdfImporter) recordUndoHalftoneWarning(h *pdfgo.Halftone) {
	if p.undoLog != nil {
		p.undoLog.halftoneWarnings = append(p.undoLog.halftoneWarnings, h)
	}
}

// recordUndoHalftoneMessage 记录本页新增半调去重消息键以便取消时回滚
// 入参: msg 告警消息
func (p *pdfImporter) recordUndoHalftoneMessage(msg string) {
	if p.undoLog != nil {
		p.undoLog.halftoneWarningMessages = append(p.undoLog.halftoneWarningMessages, msg)
	}
}

// recordUndoIsolatedGroupImage 记录本页新增隔离组光栅缓存键以便取消时回滚
// 入参: key 隔离组缓存键
func (p *pdfImporter) recordUndoIsolatedGroupImage(key pdfIsolatedGroupKey) {
	if p.undoLog != nil {
		p.undoLog.isolatedGroupImages = append(p.undoLog.isolatedGroupImages, key)
	}
}

// recordUndoRenditionMedia 记录本页新增屏幕媒体映射键以便取消时回滚
// 入参: screen 屏幕注解间接引用
func (p *pdfImporter) recordUndoRenditionMedia(screen pdfgo.Reference) {
	if p.undoLog != nil {
		p.undoLog.renditionMedia = append(p.undoLog.renditionMedia, screen)
	}
}

// stageOrCommitAnnotations 在批量转换期间暂存单页注解数据，单页即时转换则立即提交
// 返回: error 注解提交或取消错误
func (p *pdfImporter) stageOrCommitAnnotations() error {
	if !p.batchAnnotations {
		return p.commitAnnotations()
	}
	if err := p.ctx.Err(); err != nil {
		return err
	}
	if len(p.annotationData) == 0 {
		return nil
	}
	targetIdx := p.targetEditorPage()
	if targetIdx < 0 {
		p.annotationData, p.annotationBindings = nil, nil
		return nil
	}
	p.pendingAnnotations = append(p.pendingAnnotations, pdfPendingPageAnnotation{
		editorIdx: targetIdx,
		data:      bytes.Clone(p.annotationData),
		bindings:  slices.Clone(p.annotationBindings),
	})
	p.annotationData, p.annotationBindings = nil, nil
	return nil
}

// pendingAuxiliaryLen 返回当前批量暂存的PDF辅助标引数量
// 返回: int 暂存条目数
func (p *pdfImporter) pendingAuxiliaryLen() int {
	if p == nil || p.pendingAuxiliary == nil {
		return 0
	}
	return len(*p.pendingAuxiliary)
}

// recordCommittedAnnotObjects 登记已成功提交到编辑器的页级注解图元标识，供逻辑结构快速校验
// 入参: pageID OFD页面标识, ids 注解图元标识列表
func (p *pdfImporter) recordCommittedAnnotObjects(pageID string, ids []string) {
	if p == nil || len(ids) == 0 {
		return
	}
	pageKey := editorResourceID(pageID)
	if pageKey == "" {
		return
	}
	if p.committedAnnotObjects == nil {
		p.committedAnnotObjects = make(map[string]map[string]bool)
	}
	set := p.committedAnnotObjects[pageKey]
	if set == nil {
		set = make(map[string]bool, len(ids))
		p.committedAnnotObjects[pageKey] = set
	}
	for _, id := range ids {
		if objKey := editorResourceID(id); objKey != "" {
			set[objKey] = true
		}
	}
}

// flushPendingAnnotations 将批量暂存的辅助标引及各页注解数据一次性提交至编辑器并登记全部结构绑定
// 入参: ctx 取消Context
// 返回: error 注解提交或取消错误
func (p *pdfImporter) flushPendingAnnotations(ctx context.Context) error {
	if p == nil {
		return nil
	}
	if p.pendingAuxiliary != nil && len(*p.pendingAuxiliary) != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		items := *p.pendingAuxiliary
		if err := p.editor.addAuxiliaryStructureXMLBatch(ctx, CustomTag{TypeID: pdfAuxiliaryTagType, NameSpace: pdfStructureNamespace}, items); err != nil {
			return err
		}
		clear(items)
		*p.pendingAuxiliary = nil
	}
	if len(p.pendingAnnotations) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	indexes := make([]int, 0, len(p.pendingAnnotations))
	datas := make([][]byte, 0, len(p.pendingAnnotations))
	posByPage := make(map[int]int, len(p.pendingAnnotations))
	for _, item := range p.pendingAnnotations {
		if item.editorIdx < 0 || item.editorIdx >= len(p.editor.pages) || len(item.data) == 0 {
			continue
		}
		if pos, ok := posByPage[item.editorIdx]; ok {
			datas[pos] = append(datas[pos], item.data...)
			continue
		}
		posByPage[item.editorIdx] = len(indexes)
		indexes = append(indexes, item.editorIdx)
		datas = append(datas, item.data)
	}
	if len(indexes) > 0 {
		if err := p.editor.appendPageAnnotations(ctx, indexes, datas, true); err != nil {
			return err
		}
	}
	for _, item := range p.pendingAnnotations {
		if item.editorIdx < 0 || item.editorIdx >= len(p.editor.pages) {
			continue
		}
		pageID := p.editor.pages[item.editorIdx].ID
		for _, binding := range item.bindings {
			p.recordCommittedAnnotObjects(pageID, binding.ids)
			if binding.source.object != (pdfgo.Reference{}) {
				if p.structureBindings.objects == nil {
					p.structureBindings.objects = make(map[pdfStructureObject][]StructureReference)
				}
				p.structureBindings.objects[binding.source] = append(p.structureBindings.objects[binding.source], StructureReference{PageID: pageID, ObjectIDs: binding.ids})
			}
			for _, content := range binding.content {
				ref := p.structureBindings.reference(pageID, content.sequence)
				ref.ObjectIDs = append(ref.ObjectIDs, binding.ids[content.start:content.end]...)
			}
		}
	}
	clear(p.pendingAnnotations)
	p.pendingAnnotations = nil
	return nil
}

// Format 返回源文档格式标识
// 返回: string 文档格式
func (p *pdfImport) Format() string {
	if p == nil || p.importer == nil {
		return ""
	}
	return "pdf"
}

// DocumentCount 返回源文档数量
// 返回: int 文档数量
func (p *pdfImport) DocumentCount() int {
	if p == nil || p.importer == nil {
		return 0
	}
	return 1
}

// PageCount 返回文档页数
// 返回: int 页面总数
func (p *pdfImport) PageCount() int { return len(p.ready) }

// Ready 返回指定页是否转换完成
// 入参: index 页面索引，从0开始
// 返回: bool 页面是否就绪
func (p *pdfImport) Ready(index int) bool {
	if p == nil {
		return false
	}
	if p.syncMu != nil {
		p.syncMu.RLock()
		defer p.syncMu.RUnlock()
	}
	return index >= 0 && index < len(p.ready) && p.ready[index]
}

// setReady 线程安全地更新单页就绪状态标记
// 入参: index 页面索引, ready 是否已就绪
func (p *pdfImport) setReady(index int, ready bool) {
	if p.syncMu != nil {
		p.syncMu.Lock()
		p.ready[index] = ready
		p.syncMu.Unlock()
		return
	}
	p.ready[index] = ready
}

// needsReset 判断PDF导入会话是否因不可恢复错误而需要Reset重建
// 返回: bool 是否需要重置会话
func (p *pdfImport) needsReset() bool {
	return p != nil && p.err != nil
}

// ensureNavigation 补齐延后解析的大纲、附件与文档打开动作，遇取消完整回滚且不置不可恢复错误
// 入参: ctx 取消Context
// 返回: error 解析或取消错误
func (p *pdfImport) ensureNavigation(ctx context.Context) (err error) {
	if p.importer == nil {
		return fmt.Errorf("PDF import is closed")
	}
	if p.finished || p.importer.editor == nil {
		return fmt.Errorf("PDF import is finished")
	}
	if p.err != nil {
		return p.err
	}
	if !p.navigationPending {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	importer := p.importer
	savedSource := importer.editor.source
	savedOwnedReader := importer.editor.ownedReader
	savedOwnedOwner := importer.editor.ownedOwner
	savedOwnedTx := importer.editor.ownedTx
	if savedSource != nil {
		importer.editor.ownedOwner = nil
	}
	savedOrigins := maps.Clone(importer.editor.origins)
	savedOutlines := slices.Clone(importer.editor.outlines)
	savedDestinations := importer.editor.pdfDestinations.clone()
	savedAttachmentIDs := maps.Clone(importer.attachmentIDs)
	savedMediaResources := maps.Clone(importer.mediaResources)
	savedMediaInstances := maps.Clone(importer.mediaInstances)
	savedRenditionsHad := importer.renditions != nil
	var savedRenditionMedia map[pdfgo.Reference][]pdfRenditionResource
	if savedRenditionsHad {
		savedRenditionMedia = maps.Clone(importer.renditions.media)
	}
	savedReport := importer.report
	savedWarnings := importer.saveWarningState()
	savedPage := importer.page
	defer func() {
		importer.page = savedPage
		if err == nil {
			if importer.editor.source == savedSource {
				importer.editor.ownedOwner = savedOwnedOwner
			}
			return
		}
		if isPDFImportCanceled(ctx, err) {
			if importer.editor.ownedReader != nil && importer.editor.ownedReader != savedOwnedReader {
				_ = importer.editor.ownedReader.Close()
			}
			importer.editor.source = savedSource
			importer.editor.origins = savedOrigins
			importer.editor.ownedReader = savedOwnedReader
			importer.editor.ownedOwner = savedOwnedOwner
			importer.editor.ownedTx = savedOwnedTx
			importer.editor.outlines = savedOutlines
			importer.editor.pdfDestinations = savedDestinations
			importer.editor.previewPages = nil
			importer.attachmentIDs = savedAttachmentIDs
			importer.mediaResources = savedMediaResources
			importer.mediaInstances = savedMediaInstances
			if !savedRenditionsHad {
				importer.renditions = nil
			} else if importer.renditions != nil {
				importer.renditions.media = savedRenditionMedia
			}
			importer.report = savedReport
			importer.restoreWarningState(savedWarnings)
			return
		}
		if importer.editor.source == savedSource {
			importer.editor.ownedOwner = savedOwnedOwner
		}
		p.err = err
	}()
	runCtx := importer.runtime.context(ctx)
	importer.ctx = runCtx
	importer.page = -1
	if err := importer.documentAttachments(runCtx); err != nil {
		return fmt.Errorf("import PDF attachments: %w", err)
	}
	if err := importer.outlines(runCtx); err != nil {
		return fmt.Errorf("import PDF outlines: %w", err)
	}
	if err := importer.documentOpenActions(runCtx); err != nil {
		return fmt.Errorf("import PDF document actions: %w", err)
	}
	p.navigationPending = false
	return nil
}

// Step 渐进推进单步PDF转换：依次转换未就绪页，全部页就绪后补齐延后导航
// 入参: ctx 取消Context
// 返回: bool 全部页面与导航是否已就绪, error 转换或取消错误
func (p *pdfImport) Step(ctx context.Context) (bool, error) {
	if p.importer == nil {
		return false, fmt.Errorf("PDF import is closed")
	}
	if p.finished || p.importer.editor == nil {
		return false, fmt.Errorf("PDF import is finished")
	}
	if p.err != nil {
		return false, p.err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	for i := range p.ready {
		if !p.ready[i] {
			if err := p.ConvertPage(ctx, i); err != nil {
				return false, err
			}
			for j := i + 1; j < len(p.ready); j++ {
				if !p.ready[j] {
					return false, nil
				}
			}
			return !p.navigationPending, nil
		}
	}
	if p.navigationPending {
		if err := p.ensureNavigation(ctx); err != nil {
			return false, err
		}
	}
	return true, nil
}

// convertPages 批量转换指定零基页码列表，多页未就绪时启用多核并行，遇取消回滚未提交页并保留已完成页
// 入参: ctx 取消Context, pages 目标零基页码列表
// 返回: error 转换或取消错误
func (p *pdfImport) convertPages(ctx context.Context, pages []int) error {
	if p.importer == nil {
		return fmt.Errorf("PDF import is closed")
	}
	if p.finished || p.importer.editor == nil {
		return fmt.Errorf("PDF import is finished")
	}
	if p.err != nil {
		return p.err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	seen := make(map[int]bool, len(pages))
	pending := make([]int, 0, len(pages))
	for _, index := range pages {
		if index < 0 || index >= len(p.ready) {
			return fmt.Errorf("invalid page index: %d", index)
		}
		if seen[index] || p.ready[index] {
			continue
		}
		seen[index] = true
		pending = append(pending, index)
	}
	if len(pending) == 0 {
		return nil
	}
	if len(pending) == 1 {
		return p.ConvertPage(ctx, pending[0])
	}
	importer := p.importer
	runCtx := importer.runtime.context(ctx)
	importer.ctx = runCtx
	prevBatch := importer.batchAnnotations
	importer.batchAnnotations = true
	if importer.pendingAuxiliary == nil {
		var aux [][]byte
		importer.pendingAuxiliary = &aux
	}
	defer func() {
		importer.batchAnnotations = prevBatch
	}()
	workers := 1
	if runtime.GOOS != "js" && runtime.GOARCH != "wasm" && pdfUsesDefaultBackends(importer.renderer.Backends()) && p.options.ResolveFile == nil && p.options.ResolveReference == nil {
		var inputSize int64
		if p.input != nil {
			inputSize = p.input.Size()
		}
		workers = pdfAdaptivePageWorkers(runCtx, len(pending), inputSize)
	}
	if workers <= 1 {
		for _, index := range pending {
			if err := p.ConvertPage(ctx, index); err != nil {
				return err
			}
		}
		return importer.flushPendingAnnotations(runCtx)
	}
	if err := p.finishPagesParallel(runCtx, pending, pending, nil, nil, workers); err != nil {
		if !isPDFImportCanceled(ctx, err) {
			p.err = err
		}
		return err
	}
	return importer.flushPendingAnnotations(runCtx)
}

// SetEncryption 设置转换文档的输出加密方式，不改变PDF读取凭据
// 入参: options 加密选项，nil取消输出加密
// 返回: error 加密配置错误
func (p *pdfImport) SetEncryption(options *EncryptionOptions) error {
	if p.importer == nil {
		return fmt.Errorf("PDF import is closed")
	}
	if p.finished || p.importer.editor == nil {
		return fmt.Errorf("PDF import is finished")
	}
	if err := p.importer.editor.SetEncryption(options); err != nil {
		return err
	}
	if p.encryptionOptions != nil {
		clear(p.encryptionOptions.Password)
	}
	p.encryptionOptions = cloneEncryptionOptions(options)
	return nil
}

// ConvertPage 转换指定页面，已完成的页面不重复处理
// 入参: ctx 取消上下文, index 页面索引，从0开始
// 返回: error 转换或取消错误
func (p *pdfImport) ConvertPage(ctx context.Context, index int) (err error) {
	if p.importer == nil {
		return fmt.Errorf("PDF import is closed")
	}
	if p.finished || p.importer.editor == nil {
		return fmt.Errorf("PDF import is finished")
	}
	if p.err != nil {
		return p.err
	}
	if index < 0 || index >= len(p.ready) {
		return fmt.Errorf("invalid page index: %d", index)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.ready[index] {
		return nil
	}
	importer := p.importer
	if p.transferred && importer.resolveEditorPageIndex(index) < 0 {
		p.setReady(index, true)
		return nil
	}
	tx := p.beginPageCommit(index, true)
	defer func() {
		p.finishPageCommit(ctx, index, tx, true, true, &err)
	}()
	ctx = importer.runtime.context(ctx)
	page := importer.pageOrder[index]
	importer.beginPage(ctx, index, page)
	if err := importer.pageOpenActions(ctx, page); err != nil {
		return fmt.Errorf("import PDF page %d actions: %w", index+1, err)
	}
	pageBuf := &pdfObjectBuffer{}
	importer.objects = pageBuf
	importer.deferObjects = pageBuf
	baseT, baseP, baseI := importer.report.TextObjects, importer.report.PathObjects, importer.report.ImageObjects
	if err := importer.compositePage(nil, func(visitor pdfgo.Visitor) error { return importer.reader.WalkPage(ctx, page, visitor) }); err != nil {
		return fmt.Errorf("import PDF page %d: %w", index+1, err)
	}
	bodyMeta := pdfPageCompositeMeta{space: importer.compositeSpace, transferModel: importer.transferModel, transferBackdrop: importer.transferBackdrop}
	if importer.pageBodyCounts == nil {
		importer.pageBodyCounts = make(map[int][3]int)
	}
	importer.pageBodyCounts[index] = [3]int{
		importer.report.TextObjects - baseT,
		importer.report.PathObjects - baseP,
		importer.report.ImageObjects - baseI,
	}
	if err := importer.annotations(ctx, page, p.options.Strict); err != nil {
		return fmt.Errorf("import PDF page %d: %w", index+1, err)
	}
	if err := importer.stageOrCommitAnnotations(); err != nil {
		return fmt.Errorf("import PDF page %d: %w", index+1, err)
	}
	beforeCommitText := importer.report.TextObjects
	if err := importer.commitObjects(); err != nil {
		return fmt.Errorf("import PDF page %d: %w", index+1, err)
	}
	if merged := beforeCommitText - importer.report.TextObjects; merged > 0 {
		counts := importer.pageBodyCounts[index]
		counts[0] -= merged
		importer.pageBodyCounts[index] = counts
	}
	importer.report.Pages++
	if err := editorProgress(p.options.OnProgress).withContext(ctx).report("convert", importer.report.Pages, len(p.ready)); err != nil {
		return err
	}
	importer.commitSeenForms(index)
	if p.pageCompositeMeta == nil {
		p.pageCompositeMeta = make(map[int]pdfPageCompositeMeta)
	}
	p.pageCompositeMeta[index] = bodyMeta
	p.setReady(index, true)
	return nil
}

// Reader 创建指定页的独立阅读快照，其他页仅保留尺寸和标识
// 未包含的页面返回ErrIncompleteDocument；index小于0时仅返回索引，完整编辑或导出须使用Finish
// 入参: ctx 取消上下文, index 页面索引
// 返回: *Reader 阅读快照, error 转换或构建错误
func (p *pdfImport) Reader(ctx context.Context, index int) (*Reader, error) {
	if p.importer == nil {
		return nil, fmt.Errorf("PDF import is closed")
	}
	if p.finished || p.importer.editor == nil {
		return nil, fmt.Errorf("PDF import is finished")
	}
	if p.err != nil {
		return nil, p.err
	}
	if index >= 0 {
		if err := p.ConvertPage(ctx, index); err != nil {
			return nil, err
		}
	}
	if err := p.importer.flushPendingAnnotations(ctx); err != nil {
		return nil, err
	}
	if p.live == nil {
		skeleton, err := p.importer.editor.skeletonReader(ctx)
		if err != nil {
			return nil, err
		}
		next := &pdfLiveReader{}
		next.bind(skeleton)
		p.syncMu.Lock()
		p.live = next
		p.syncMu.Unlock()
	}
	if err := p.live.sync(ctx, p.importer.editor, index); err != nil {
		return nil, err
	}
	return p.live.snapshot(index), nil
}

// SyncReader 按页增量同步已转换页面与新增资源到常驻阅读器，保留渲染器已有缓存
// 入参: ctx 取消上下文, target 常驻阅读器, index 目标页面索引，小于0仅同步文档级新增资源
// 返回: error 转换或同步错误
func (p *pdfImport) SyncReader(ctx context.Context, target *Reader, index int) error {
	if p.importer == nil {
		return fmt.Errorf("PDF import is closed")
	}
	if p.finished || p.importer.editor == nil {
		return fmt.Errorf("PDF import is finished")
	}
	if p.err != nil {
		return p.err
	}
	if target == nil || target.doc == nil {
		return fmt.Errorf("target reader is not initialized")
	}
	if index >= 0 {
		if index >= len(target.doc.Pages.Page) {
			return fmt.Errorf("invalid page index: %d", index)
		}
		if err := p.ConvertPage(ctx, index); err != nil {
			return err
		}
	}
	if err := p.importer.flushPendingAnnotations(ctx); err != nil {
		return err
	}
	if p.targetSync == nil || p.targetSync.reader != target {
		next := &pdfLiveReader{}
		next.bind(target)
		p.syncMu.Lock()
		p.targetSync = next
		p.syncMu.Unlock()
	}
	return p.targetSync.sync(ctx, p.importer.editor, index)
}

// SyncReaderPages 批量按需转换目标页面并将新增资源与多页内容单次原子同步至已有常驻阅读器
// 入参: ctx 取消上下文, target 常驻阅读器, pages 目标零基页索引列表
// 返回: error 转换或同步错误
func (p *pdfImport) SyncReaderPages(ctx context.Context, target *Reader, pages []int) error {
	if p.importer == nil {
		return fmt.Errorf("PDF import is closed")
	}
	if p.finished || p.importer.editor == nil {
		return fmt.Errorf("PDF import is finished")
	}
	if p.err != nil {
		return p.err
	}
	if target == nil || target.doc == nil {
		return fmt.Errorf("target reader is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	seen := make(map[int]bool, len(pages))
	valid := make([]int, 0, len(pages))
	for _, index := range pages {
		if index < 0 || index >= len(target.doc.Pages.Page) {
			return fmt.Errorf("invalid page index: %d", index)
		}
		if seen[index] {
			continue
		}
		seen[index] = true
		valid = append(valid, index)
	}
	if len(valid) > 0 {
		if err := p.convertPages(ctx, valid); err != nil {
			return err
		}
	}
	if err := p.importer.flushPendingAnnotations(ctx); err != nil {
		return err
	}
	if p.targetSync == nil || p.targetSync.reader != target {
		next := &pdfLiveReader{}
		next.bind(target)
		p.syncMu.Lock()
		p.targetSync = next
		p.syncMu.Unlock()
	}
	return p.targetSync.syncPages(ctx, p.importer.editor, valid)
}

// PageSynced 返回指定页面是否已增量同步到目标常驻阅读器
// 入参: target 常驻阅读器, index 页面索引，从0开始
// 返回: bool 页面是否已同步
func (p *pdfImport) PageSynced(target *Reader, index int) bool {
	if p == nil || target == nil || target.doc == nil || index < 0 || index >= len(target.doc.Pages.Page) {
		return false
	}
	p.syncMu.RLock()
	defer p.syncMu.RUnlock()
	if matched, synced := p.targetSync.pageSynced(target, index); matched {
		return synced
	}
	ready := target.currentPageReady()
	return ready != nil && ready[target.doc.Pages.Page[index].ID]
}

// PageText 直接读取已转换页面的文字，不创建整本文档的阅读快照，不包含注解外观
// 返回结果独立于转换会话，转换及提取失败时不返回部分文字
// renderer的Reader不参与提取，提供的渲染器须与本次提取串行使用
// 入参: ctx 取消上下文, index 零基页面索引, renderer 提取配置及字体来源缓存，nil沿用导入配置
// 返回: *PageText 页面文字, error 转换、提取或关闭错误
func (p *pdfImport) PageText(ctx context.Context, index int, renderer *Renderer) (*PageText, error) {
	if err := p.ConvertPage(ctx, index); err != nil {
		return nil, err
	}
	if p.live == nil {
		skeleton, err := p.importer.editor.skeletonReader(ctx)
		if err != nil {
			return nil, err
		}
		next := &pdfLiveReader{}
		next.bind(skeleton)
		p.syncMu.Lock()
		p.live = next
		p.syncMu.Unlock()
	}
	if err := p.live.sync(ctx, p.importer.editor, index); err != nil {
		return nil, err
	}
	if renderer == nil {
		renderer = p.importer.renderer
	}
	renderer = renderer.childRenderer(p.live.reader)
	return renderer.PageTextContext(ctx, &p.importer.editor.pages[index])
}

// PDFDestination 准备链接来源页并查询实时PDF定位语义，不修改已交付的阅读快照
// 入参: ctx 取消上下文, index 链接来源页，小于0仅查询文档动作, dest OFD动作目标
// 返回: PDFDestinationTarget 定位目标, bool 是否存在, error 页面转换或关闭错误
func (p *pdfImport) PDFDestination(ctx context.Context, index int, dest Dest) (PDFDestinationTarget, bool, error) {
	if p.importer == nil {
		return PDFDestinationTarget{}, false, fmt.Errorf("PDF import is closed")
	}
	if p.finished || p.importer.editor == nil {
		return PDFDestinationTarget{}, false, fmt.Errorf("PDF import is finished")
	}
	if p.err != nil {
		return PDFDestinationTarget{}, false, p.err
	}
	if err := ctx.Err(); err != nil {
		return PDFDestinationTarget{}, false, err
	}
	if index < 0 && p.navigationPending {
		if err := p.ensureNavigation(ctx); err != nil {
			return PDFDestinationTarget{}, false, err
		}
	}
	if index >= 0 {
		if err := p.ConvertPage(ctx, index); err != nil {
			return PDFDestinationTarget{}, false, err
		}
	}
	if targets := p.importer.editor.pdfDestinations; targets != nil {
		target, ok := targets.targets[pdfDestinationKey(dest)]
		return target, ok, nil
	}
	return PDFDestinationTarget{}, false, nil
}

// Finish 转换尚未就绪的页面并补全文档结构，返回独立编辑文档
// 入参: ctx 取消上下文
// 返回: *Editor 编辑文档, ImportReport 转换统计, error 转换错误
func (p *pdfImport) Finish(ctx context.Context) (*Editor, ImportReport, error) {
	if p.importer == nil {
		return nil, ImportReport{}, fmt.Errorf("PDF import is closed")
	}
	if p.finished || p.importer.editor == nil {
		return nil, ImportReport{}, fmt.Errorf("PDF import is finished")
	}
	if p.err != nil {
		return nil, ImportReport{}, p.err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, ImportReport{}, err
	}
	if p.navigationPending {
		if err := p.ensureNavigation(ctx); err != nil {
			return nil, ImportReport{}, err
		}
	}
	p.importer.ctx = p.importer.runtime.context(ctx)
	if err := p.importer.prepareStructure(p.importer.ctx); err != nil {
		if !isPDFImportCanceled(ctx, err) {
			p.err = err
		}
		return nil, ImportReport{}, fmt.Errorf("import PDF structure: %w", err)
	}
	if err := p.finishPages(ctx); err != nil {
		if !isPDFImportCanceled(ctx, err) {
			p.err = err
		}
		return nil, ImportReport{}, err
	}
	if err := p.importer.flushPendingAnnotations(p.importer.ctx); err != nil {
		if !isPDFImportCanceled(ctx, err) {
			p.err = err
		}
		return nil, ImportReport{}, err
	}
	importer := p.importer
	editor := importer.editor
	if p.oneShot {
		importer.ctx = importer.runtime.context(ctx)
		if err := importer.promoteTemplatePages(importer.ctx); err != nil {
			if !isPDFImportCanceled(ctx, err) {
				p.err = err
			}
			return nil, ImportReport{}, fmt.Errorf("promote PDF templates: %w", err)
		}
		if err := importer.documentStructures(importer.ctx); err != nil {
			if !isPDFImportCanceled(ctx, err) {
				p.err = err
			}
			return nil, ImportReport{}, fmt.Errorf("import PDF structure: %w", err)
		}
		p.docID = editor.Info.DocID
		p.finished = true
		importer.compositePool.reset()
		importer.compositePool = nil
		importer.localBuf.release()
		importer.localBuf = nil
		releasePDFNodeArena(importer.nodeArena)
		importer.nodeArena = nil
		importer.inParallelTiles = nil
		importer.textItemsScratch = nil
		importer.editor = nil
		return editor, importer.report, nil
	}
	savedPages := make(map[int]PageContent)
	savedResources := slices.Clone(editor.resources)
	savedMaxID := editor.maxID
	savedSource := editor.source
	savedOwnedReader := editor.ownedReader
	savedOwnedOwner := editor.ownedOwner
	savedOwnedTx := editor.ownedTx
	var savedOrigins map[string]*editorObjectOrigin
	if len(editor.origins) != 0 {
		savedOrigins = maps.Clone(editor.origins)
	}
	savedReport := importer.report
	savedWarnings := importer.saveWarningState()
	savedStructure := importer.structureBindings.snapshotFinish()
	if savedSource != nil {
		editor.ownedOwner = nil
	}
	backupModifiedPage := func(pageIndex int) {
		if _, exists := savedPages[pageIndex]; !exists {
			savedPages[pageIndex] = copyEditorPage(editor.pages[pageIndex])
		}
	}
	invalidateModifiedPages := func() {
		if len(savedPages) == 0 {
			return
		}
		changed := make([]int, 0, len(savedPages))
		for pageIndex := range savedPages {
			changed = append(changed, pageIndex)
		}
		p.invalidateLivePages(changed...)
	}
	rollbackFinish := func() {
		if editor.ownedReader != nil && editor.ownedReader != savedOwnedReader {
			_ = editor.ownedReader.Close()
		}
		for pageIndex, saved := range savedPages {
			editor.pages[pageIndex] = saved
		}
		editor.resources = savedResources
		editor.maxID = savedMaxID
		editor.source = savedSource
		editor.ownedReader = savedOwnedReader
		editor.ownedOwner = savedOwnedOwner
		editor.ownedTx = savedOwnedTx
		editor.origins = savedOrigins
		editor.previewPages = nil
		editor.nameCache = nil
		editor.precollectedFontValid = false
		importer.report = savedReport
		importer.restoreWarningState(savedWarnings)
		if importer.structureBindings != nil {
			importer.structureBindings.rollbackFinish(savedStructure)
		}
		invalidateModifiedPages()
	}
	importer.ctx = importer.runtime.context(ctx)
	if err := importer.promoteTemplatePagesWithBackup(importer.ctx, backupModifiedPage); err != nil {
		if isPDFImportCanceled(ctx, err) {
			rollbackFinish()
		} else {
			if editor.source == savedSource {
				editor.ownedOwner = savedOwnedOwner
			}
			p.err = err
		}
		return nil, ImportReport{}, fmt.Errorf("promote PDF templates: %w", err)
	}
	invalidateModifiedPages()
	if err := importer.documentStructures(importer.ctx); err != nil {
		if isPDFImportCanceled(ctx, err) {
			rollbackFinish()
		} else {
			if editor.source == savedSource {
				editor.ownedOwner = savedOwnedOwner
			}
			p.err = err
		}
		return nil, ImportReport{}, fmt.Errorf("import PDF structure: %w", err)
	}
	if editor.source == savedSource {
		editor.ownedOwner = savedOwnedOwner
	}
	p.docID = editor.Info.DocID
	p.finished = true
	if p.workerPool != nil {
		p.workerPool.close()
		p.workerPool = nil
	}
	if importer.sharedImages != nil {
		importer.sharedImages.clear()
	}
	importer.compositePool.reset()
	importer.compositePool = nil
	importer.editor = nil
	return editor, importer.report, nil
}

// Reset 放弃已转换内容并重建索引，保留文档标识及输出加密策略
// 失败时保留原会话，已交付的阅读快照不受影响；输入源仍由调用方持有
// 入参: ctx 本次重建的取消上下文
// 返回: error 重建错误
func (p *pdfImport) Reset(ctx context.Context) error {
	if p.importer == nil {
		return fmt.Errorf("PDF import is closed")
	}
	next, err := newPDFImport(ctx, p.input, p.options)
	if err != nil {
		return err
	}
	next.docID = p.docID
	next.importer.editor.Info.DocID = p.docID
	if p.encryptionOptions != nil {
		if err := next.SetEncryption(p.encryptionOptions); err != nil {
			_ = next.Close()
			return err
		}
	}
	p.Close()
	*p = *next
	return nil
}

// Close 释放PDF索引、引用缓存和转换状态，不关闭调用方的输入源
// 返回: error 关闭错误
func (p *pdfImport) Close() error {
	if p == nil || p.importer == nil {
		return nil
	}
	p.syncMu.Lock()
	live := p.live
	p.live, p.targetSync = nil, nil
	p.syncMu.Unlock()
	if live != nil && live.reader != nil {
		_ = live.reader.Close()
	}
	if p.workerPool != nil {
		p.workerPool.close()
		p.workerPool = nil
	}
	if p.importer.sharedImages != nil {
		p.importer.sharedImages.clear()
	}
	p.importer.compositePool.reset()
	p.importer.compositePool = nil
	p.importer.localBuf.release()
	p.importer.localBuf = nil
	releasePDFNodeArena(p.importer.nodeArena)
	p.importer.nodeArena = nil
	p.importer.inParallelTiles = nil
	p.importer.textItemsScratch = nil
	if !p.finished && !p.transferred && p.importer.editor != nil {
		_ = p.importer.editor.Close()
	}
	p.importer.references.Close()
	err := p.importer.reader.Close()
	p.importer = nil
	p.ready, p.dupTemplates, p.pageCompositeMeta = nil, nil, nil
	if p.encryptionOptions != nil {
		clear(p.encryptionOptions.Password)
		p.encryptionOptions = nil
	}
	clear(p.options.Password)
	p.options = ImportOptions{}
	p.input = nil
	return err
}

// finishPages 按页分组去重相同内容流并调度多核工作池并发转换，主Goroutine按页序确定性合并
// 入参: ctx 取消Context
// 返回: error 转换或取消错误
func (p *pdfImport) finishPages(ctx context.Context) error {
	var pending []int
	for index := range p.ready {
		if !p.ready[index] {
			pending = append(pending, index)
		}
	}
	return p.finishPagesList(ctx, pending, true)
}

// finishPagesList 对指定待转换页序执行资源频次扫描、内容指纹去重与多核工作池并发转换
// 入参: ctx 取消Context, pending 待转换页序, applyTemplates 是否将重复页提升为模板页
// 返回: error 转换或取消错误
func (p *pdfImport) finishPagesList(ctx context.Context, pending []int, applyTemplates bool) error {
	if len(pending) == 0 {
		return nil
	}
	importer := p.importer
	importer.ctx = importer.runtime.context(ctx)
	ctx = importer.ctx
	prevBatch := importer.batchAnnotations
	importer.batchAnnotations = true
	if importer.pendingAuxiliary == nil {
		var aux [][]byte
		importer.pendingAuxiliary = &aux
	}
	defer func() {
		importer.batchAnnotations = prevBatch
	}()
	needRefCounts := len(pending) >= 2 && importer.formRefCounts == nil
	needFingerprints := applyTemplates && !p.transferred
	var duplicateOf map[int]int
	var duplicateGroups map[int][]int
	var duplicateOrder []int
	var leaders []int
	var pageResStruct []bool
	if needRefCounts {
		checkStruct := needFingerprints && importer.hasDocumentStructure()
		formCounts, imageCounts, resStruct := importer.prescanPages(ctx, checkStruct)
		if err := ctx.Err(); err != nil {
			return err
		}
		importer.formRefCounts = formCounts
		importer.sharedImages.setRefCounts(imageCounts)
		pageResStruct = resStruct
	}
	if !needFingerprints {
		leaders = pending
	} else {
		hasDocStruct := importer.hasDocumentStructure()
		var markedPages map[pdfgo.Reference]bool
		if hasDocStruct && importer.structureBindings != nil && len(importer.structureBindings.marked) != 0 {
			markedPages = make(map[pdfgo.Reference]bool, len(importer.structureBindings.marked))
			for key := range importer.structureBindings.marked {
				if key.reader == importer.reader && key.page != (pdfgo.Reference{}) {
					markedPages[key.page] = true
				}
			}
		}
		pageFP := func(index int) ([32]byte, bool) {
			page := importer.pageOrder[index]
			if page == nil || page.Dictionary["StructParents"] != nil || ctx.Err() != nil {
				return [32]byte{}, false
			}
			if hasDocStruct {
				if markedPages[page.Reference] {
					return [32]byte{}, false
				}
				if pageResStruct != nil {
					if pageResStruct[index] {
						return [32]byte{}, false
					}
				} else if importer.resourcesHaveStructure(ctx, page.Resources) {
					return [32]byte{}, false
				}
			}
			return importer.pageContentFingerprintDirect(ctx, page)
		}
		fingerprintLeaders := make(map[[32]byte]int)
		duplicateOf = make(map[int]int)
		duplicateGroups = make(map[int][]int)
		for index := range importer.pageOrder {
			if !p.ready[index] {
				continue
			}
			if fp, ok := pageFP(index); ok {
				if _, exists := fingerprintLeaders[fp]; !exists {
					fingerprintLeaders[fp] = index
				}
			}
		}
		for _, index := range pending {
			if err := ctx.Err(); err != nil {
				return err
			}
			if fp, ok := pageFP(index); ok {
				if leader, exists := fingerprintLeaders[fp]; exists {
					duplicateOf[index] = leader
					if len(duplicateGroups[leader]) == 0 {
						duplicateOrder = append(duplicateOrder, leader)
					}
					duplicateGroups[leader] = append(duplicateGroups[leader], index)
					continue
				}
				fingerprintLeaders[fp] = index
			}
			leaders = append(leaders, index)
		}
	}
	workers := 1
	if runtime.GOOS != "js" && runtime.GOARCH != "wasm" && pdfUsesDefaultBackends(importer.renderer.Backends()) && p.options.ResolveFile == nil && p.options.ResolveReference == nil && len(leaders) > 1 {
		var inputSize int64
		if p.input != nil {
			inputSize = p.input.Size()
		}
		workers = pdfAdaptivePageWorkers(ctx, len(leaders), inputSize)
	}
	if workers <= 1 {
		for _, index := range pending {
			if leader, dup := duplicateOf[index]; dup {
				if err := p.convertDuplicatePage(ctx, index, leader); err != nil {
					return err
				}
				continue
			}
			if err := p.ConvertPage(ctx, index); err != nil {
				return err
			}
			if p.streamSink != nil && len(duplicateGroups[index]) == 0 {
				if targetIdx := importer.targetEditorPage(); targetIdx >= 0 {
					if err := p.streamSink.offerPage(ctx, importer.editor, targetIdx); err != nil {
						return err
					}
				}
			}
		}
	} else {
		if err := p.finishPagesParallel(ctx, pending, leaders, duplicateOf, duplicateGroups, workers); err != nil {
			return err
		}
	}
	if applyTemplates && !p.transferred && len(duplicateOrder) != 0 {
		if err := p.applyDuplicatePageTemplates(ctx, duplicateOrder, duplicateGroups); err != nil {
			return err
		}
	}
	if p.streamSink != nil {
		return nil
	}
	return importer.flushPendingAnnotations(ctx)
}

// finishPagesParallel 启动有界工作Goroutine池并发执行代表页主体转换，主Goroutine按页序确定性归并资源与注释
// 入参: ctx 取消Context, pending 待转换页序, leaders 唯一内容代表页, duplicateOf 重复页到代表页映射, duplicateGroups 代表页重复组, workers 工作Goroutine数
// 返回: error 转换或取消错误
func (p *pdfImport) finishPagesParallel(ctx context.Context, pending, leaders []int, duplicateOf map[int]int, duplicateGroups map[int][]int, workers int) error {
	importer := p.importer
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if importer.sharedImages == nil {
		importer.sharedImages = newPDFSharedImageCacheWithRuntime(importer.runtime)
	}
	if importer.sharedFonts == nil {
		importer.sharedFonts = newPDFSharedFontCache()
	}
	if importer.sharedThreeD == nil {
		importer.sharedThreeD = newPDFSharedThreeDCache()
	}
	sharedImages := importer.sharedImages
	sharedFonts := importer.sharedFonts
	sharedThreeD := importer.sharedThreeD
	structurePrepared := false
	var lazyTree *pdfgo.StructureTree
	var pageMarked map[pdfgo.Reference][]pdfStructureContent
	if importer.structureBindings != nil {
		if !importer.structureBindings.prepared[importer.reader] {
			if err := importer.prepareSourceStructure(ctx, importer.reader); err != nil {
				return err
			}
		}
		structurePrepared = importer.structureBindings.prepared[importer.reader]
		if structurePrepared {
			if len(importer.structureBindings.marked) != 0 {
				pageMarked = make(map[pdfgo.Reference][]pdfStructureContent)
				for key := range importer.structureBindings.marked {
					if key.reader == importer.reader {
						pageMarked[key.page] = append(pageMarked[key.page], key)
					}
				}
			}
		} else {
			lazyTree = importer.structureBindings.lazyTrees[importer.reader]
		}
	}
	if p.workerPool == nil {
		p.workerPool = &pdfPageWorkerPool{}
	}
	var sharedHub *pdfSharedResHub
	if importer.editor != nil && importer.editor.source == nil && len(importer.editor.origins) == 0 {
		sharedHub = newPDFSharedResHub(importer.editor)
		importer.sharedHub = sharedHub
		importer.editor.sharedIDAlloc = &sharedHub.nextID
		defer func() {
			importer.editor.sharedIDAlloc = nil
			if hi := sharedHub.nextID.Load(); hi > importer.editor.maxID {
				importer.editor.maxID = hi
			}
			importer.sharedHub = nil
		}()
	}
	imgWorkers := max(1, conversionWorkers(workCtx)/max(1, workers))
	poolWorkers := p.workerPool.acquire(p, workCtx, workers, imgWorkers, sharedImages, sharedFonts, sharedThreeD)
	var activePages atomic.Int32
	for _, w := range poolWorkers {
		w.importer.activePageWorkers = &activePages
		w.importer.sharedHub = sharedHub
	}
	defer func() {
		for _, w := range poolWorkers {
			w.importer.activePageWorkers = nil
			w.importer.sharedHub = nil
		}
	}()
	window := min(len(leaders), workers*2)
	jobs := make(chan int, window)
	results := make(chan pdfPageWorkResult, window)
	var wg sync.WaitGroup
	for slot := range workers {
		worker := poolWorkers[slot]
		wg.Add(1)
		go func(w *pdfPageWorker) {
			defer wg.Done()
			p.runPageWorker(workCtx, w, jobs, results, &activePages, structurePrepared, lazyTree, pageMarked)
		}(worker)
	}
	readyResults := make(map[int]pdfPageWorkResult)
	dispatched := 0
	committedLeaders := 0
	received := 0
	nextPos := 0
	jobsClosed := false
	closeJobs := func() {
		if !jobsClosed {
			close(jobs)
			jobsClosed = true
		}
	}
	var firstErr error
	var rootErr error
	recordWorkerErr := func(err error) {
		if err != nil && rootErr == nil && (!errors.Is(err, context.Canceled) || ctx.Err() != nil) {
			rootErr = err
		}
	}
	drainWorkers := func() {
		cancel()
		closeJobs()
		for received < dispatched {
			drained := <-results
			received++
			if len(drained.addedResources) > 0 && drained.workerSlot >= 0 && drained.workerSlot < len(poolWorkers) {
				poolWorkers[drained.workerSlot].dirty.Store(true)
			}
			recordWorkerErr(drained.err)
		}
		for _, pendingRes := range readyResults {
			if len(pendingRes.addedResources) > 0 && pendingRes.workerSlot >= 0 && pendingRes.workerSlot < len(poolWorkers) {
				poolWorkers[pendingRes.workerSlot].dirty.Store(true)
			}
		}
		wg.Wait()
	}
	for nextPos < len(pending) {
		for !jobsClosed && rootErr == nil && dispatched < len(leaders) && dispatched-committedLeaders < window {
			jobs <- leaders[dispatched]
			dispatched++
		}
		if dispatched == len(leaders) {
			closeJobs()
		}
		index := pending[nextPos]
		if leader, dup := duplicateOf[index]; dup && p.ready[leader] {
			if err := p.convertDuplicatePage(ctx, index, leader); err != nil {
				firstErr = err
				break
			}
			nextPos++
			continue
		}
		if res, ok := readyResults[index]; ok {
			delete(readyResults, index)
			if res.err != nil {
				if len(res.addedResources) > 0 && res.workerSlot >= 0 && res.workerSlot < len(poolWorkers) {
					poolWorkers[res.workerSlot].dirty.Store(true)
				}
				firstErr = res.err
				break
			}
			if res.needsSerial {
				if err := p.ConvertPage(ctx, index); err != nil {
					firstErr = err
					break
				}
			} else if err := p.commitParallelPageResult(ctx, index, res, poolWorkers[res.workerSlot].idMap); err != nil {
				if len(res.addedResources) > 0 && res.workerSlot >= 0 && res.workerSlot < len(poolWorkers) {
					poolWorkers[res.workerSlot].dirty.Store(true)
				}
				firstErr = err
				break
			}
			if p.streamSink != nil && len(duplicateGroups[index]) == 0 {
				if targetIdx := importer.targetEditorPage(); targetIdx >= 0 {
					if err := p.streamSink.offerPage(ctx, importer.editor, targetIdx); err != nil {
						firstErr = err
						break
					}
				}
			}
			committedLeaders++
			nextPos++
			continue
		}
		res := <-results
		received++
		if res.err != nil {
			recordWorkerErr(res.err)
			cancel()
			closeJobs()
		}
		readyResults[res.pageIndex] = res
	}
	if firstErr != nil {
		drainWorkers()
		if ctx.Err() == nil && errors.Is(firstErr, context.Canceled) && rootErr != nil {
			return rootErr
		}
		return firstErr
	}
	closeJobs()
	wg.Wait()
	return ctx.Err()
}

// runPageWorker 在可复用的独立阅读器与编辑器上下文中并发执行单页PDF正文图元与独立外观注解转换
// 入参: ctx 工作上下文, worker 复用的工作协程状态, jobs 页码任务Channel, results 结果Channel, activePages 在途并发页计数, structurePrepared 结构树是否已完成全树预检, lazyTree 惰性结构树根, pageMarked 结构树标记索引
func (p *pdfImport) runPageWorker(ctx context.Context, worker *pdfPageWorker, jobs <-chan int, results chan<- pdfPageWorkResult, activePages *atomic.Int32, structurePrepared bool, lazyTree *pdfgo.StructureTree, pageMarked map[pdfgo.Reference][]pdfStructureContent) {
	workerReader := worker.reader
	workerEditor := worker.editor
	workerImporter := worker.importer
	slot := worker.slot
	for pageIndex := range jobs {
		activePages.Add(1)
		res := p.runSinglePageWorkerJob(ctx, worker, workerReader, workerEditor, workerImporter, slot, pageIndex, structurePrepared, lazyTree, pageMarked)
		activePages.Add(-1)
		results <- res
	}
}

// runSinglePageWorkerJob 在独立工作上下文执行单页PDF正文与注解预处理并返回结果
// 入参: ctx 工作上下文, worker 工作槽, workerReader 独立PDF阅读器, workerEditor 独立编辑器, workerImporter 独立导入器, slot 槽位号, pageIndex 页索引, structurePrepared 结构树是否全树预检, lazyTree 惰性结构树根, pageMarked 结构树标记索引
// 返回: pdfPageWorkResult 单页转换产出
func (p *pdfImport) runSinglePageWorkerJob(ctx context.Context, worker *pdfPageWorker, workerReader *pdfgo.Reader, workerEditor *Editor, workerImporter *pdfImporter, slot, pageIndex int, structurePrepared bool, lazyTree *pdfgo.StructureTree, pageMarked map[pdfgo.Reference][]pdfStructureContent) pdfPageWorkResult {
	mainImporter := p.importer
	res := pdfPageWorkResult{pageIndex: pageIndex, workerSlot: slot}
	if err := ctx.Err(); err != nil {
		res.err = err
		return res
	}
	if workerEditor.source != nil || worker.serialOnly {
		res.needsSerial = true
		return res
	}
	mainPage := mainImporter.pageOrder[pageIndex]
	page := workerReader.BindPage(mainPage)
	workerImporter.beginPage(ctx, pageIndex, page)
	workerImporter.hubAddedIDs = workerImporter.hubAddedIDs[:0]
	workerImporter.report = ImportReport{}
	workerImporter.resetWarnings()
	workerImporter.halftoneWarnings = make(map[*pdfgo.Halftone]bool)
	workerImporter.halftoneWarningMessages = make(map[string]bool)
	if mainImporter.structureBindings != nil {
		var wb *pdfStructureBindings
		if structurePrepared {
			wb = &pdfStructureBindings{prepared: map[*pdfgo.Reader]bool{workerReader: true}}
			if list := pageMarked[mainPage.Reference]; len(list) != 0 {
				wb.marked = make(map[pdfStructureContent]bool, len(list))
				for _, key := range list {
					key.reader = workerReader
					wb.marked[key] = true
				}
			}
		} else {
			wb = &pdfStructureBindings{
				lazyChecked: map[*pdfgo.Reader]bool{workerReader: true},
				lazyTrees:   map[*pdfgo.Reader]*pdfgo.StructureTree{workerReader: lazyTree},
			}
		}
		workerImporter.structureBindings = wb
	} else {
		workerImporter.structureBindings = nil
	}
	resStart := len(workerEditor.resources)
	pageBuf := &pdfObjectBuffer{}
	workerImporter.objects = pageBuf
	workerImporter.deferObjects = pageBuf
	if err := workerImporter.compositePage(nil, func(visitor pdfgo.Visitor) error {
		return workerReader.WalkPage(ctx, page, visitor)
	}); err != nil {
		if len(workerEditor.resources) > resStart || workerEditor.source != nil {
			worker.dirty.Store(true)
		}
		workerImporter.clearPageState()
		res.err = fmt.Errorf("import PDF page %d: %w", pageIndex+1, err)
		return res
	}
	if workerEditor.source != nil || workerImporter.references != nil || workerImporter.usedReferences {
		if workerImporter.references != nil {
			workerImporter.references.Close()
			workerImporter.references = nil
		}
		workerImporter.usedReferences = false
		if workerEditor.source != nil || len(workerEditor.resources) > resStart {
			worker.serialOnly = true
			worker.dirty.Store(true)
		}
		workerImporter.clearPageState()
		res.needsSerial = true
		return res
	}
	var objects []GraphicObject
	var bindings []pdfStructureBinding
	if workerImporter.objects.len() != 0 {
		var err error
		objects, err = workerImporter.objects.data(ctx)
		if err != nil {
			if len(workerEditor.resources) > resStart {
				worker.dirty.Store(true)
			}
			workerImporter.clearPageState()
			res.err = fmt.Errorf("import PDF page %d: %w", pageIndex+1, err)
			return res
		}
		var mergedText int
		objects, mergedText, err = workerImporter.finalizeTextObjects(objects)
		workerImporter.deferObjects = nil
		if err != nil {
			if len(workerEditor.resources) > resStart {
				worker.dirty.Store(true)
			}
			workerImporter.clearPageState()
			res.err = fmt.Errorf("import PDF page %d: %w", pageIndex+1, err)
			return res
		}
		workerImporter.report.TextObjects -= mergedText
		objects, err = workerImporter.sharedClipObjects(objects)
		if err != nil {
			if len(workerEditor.resources) > resStart {
				worker.dirty.Store(true)
			}
			workerImporter.clearPageState()
			res.err = fmt.Errorf("import PDF page %d: %w", pageIndex+1, err)
			return res
		}
		if workerImporter.structureBindings != nil {
			bindings, err = workerImporter.objects.structureBindings(ctx)
			if err != nil {
				if len(workerEditor.resources) > resStart {
					worker.dirty.Store(true)
				}
				workerImporter.clearPageState()
				res.err = fmt.Errorf("import PDF page %d: %w", pageIndex+1, err)
				return res
			}
		}
	}
	bodyReport := workerImporter.report
	bodyTransferBackdrop := workerImporter.transferBackdrop
	annotationsHandled := false
	var preparedAnnots []pdfPreparedAnnotation
	var preRenderedWidgets map[int]pdfPreRenderedWidget
	annots, annotListErr := workerImporter.pageAnnotations(ctx, page)
	if annotListErr == nil && workerEditor.source == nil {
		if len(annots) == 0 {
			annotationsHandled = true
		} else if workerImporter.canParallelAnnotations(ctx, annots, p.options.Strict) {
			workerImporter.compositeBackdropLoaded = true
			workerImporter.collectAnnotations = true
			workerImporter.preparedAnnotations = nil
			annotErr := workerImporter.annotations(ctx, page, p.options.Strict)
			workerImporter.collectAnnotations = false
			if annotErr != nil || workerEditor.source != nil || workerImporter.references != nil || workerImporter.usedReferences {
				if workerImporter.references != nil {
					workerImporter.references.Close()
					workerImporter.references = nil
				}
				workerImporter.usedReferences = false
				workerImporter.preparedAnnotations = nil
				if workerEditor.source != nil || len(workerEditor.resources) > resStart {
					worker.serialOnly = true
					worker.dirty.Store(true)
				}
				workerImporter.clearPageState()
				if annotErr != nil && ctx.Err() != nil {
					res.err = annotErr
					return res
				}
				res.needsSerial = true
				return res
			}
			annotationsHandled = true
			preparedAnnots = workerImporter.preparedAnnotations
			workerImporter.preparedAnnotations = nil
		} else if !p.options.Strict {
			var tainted bool
			preRenderedWidgets, tainted = workerImporter.preRenderPageWidgets(ctx, page, annots)
			if tainted || workerEditor.source != nil || workerImporter.references != nil || workerImporter.usedReferences {
				if workerImporter.references != nil {
					workerImporter.references.Close()
					workerImporter.references = nil
				}
				workerImporter.usedReferences = false
				if workerEditor.source != nil || len(workerEditor.resources) > resStart {
					worker.serialOnly = true
					worker.dirty.Store(true)
				}
				workerImporter.clearPageState()
				res.needsSerial = true
				return res
			}
		}
	} else if workerEditor.source != nil {
		worker.serialOnly = true
		worker.dirty.Store(true)
		workerImporter.clearPageState()
		res.needsSerial = true
		return res
	}
	var observed []*pdfgo.ContentSequence
	if workerImporter.structureBindings != nil {
		observed = workerImporter.structureBindings.contents
		rebindSequences(observed, workerReader, mainImporter.reader, page, mainPage)
		for _, binding := range bindings {
			rebindSequence(binding.sequence, workerReader, mainImporter.reader, page, mainPage)
		}
		for i := range preparedAnnots {
			for _, binding := range preparedAnnots[i].contentBindings {
				rebindSequence(binding.sequence, workerReader, mainImporter.reader, page, mainPage)
			}
		}
		for _, pw := range preRenderedWidgets {
			for _, binding := range pw.contentBindings {
				rebindSequence(binding.sequence, workerReader, mainImporter.reader, page, mainPage)
			}
		}
	}
	if len(workerImporter.hubAddedIDs) > 0 {
		res.hubAddedIDs = slices.Clone(workerImporter.hubAddedIDs)
		workerImporter.hubAddedIDs = workerImporter.hubAddedIDs[:0]
	}
	if len(workerEditor.resources) > resStart {
		var added []editorResource
		for i := resStart; i < len(workerEditor.resources); i++ {
			item := workerEditor.resources[i]
			if item.font != nil && workerImporter.hubShellIDs[item.font.ID] {
				continue
			}
			if item.image != nil && workerImporter.hubShellIDs[item.image.ID] {
				continue
			}
			added = append(added, item)
		}
		res.addedResources = added
		for i := range added {
			item := added[i]
			if item.font != nil {
				if parsed := workerEditor.fonts[item.font.ID]; parsed != nil {
					if res.addedFonts == nil {
						res.addedFonts = make(map[string]*FontResource)
					}
					res.addedFonts[item.font.ID] = parsed
				}
				if metrics, ok := workerEditor.fontMetrics[item.font.ID]; ok {
					if res.addedMetrics == nil {
						res.addedMetrics = make(map[string]FontMetrics)
					}
					res.addedMetrics[item.font.ID] = metrics
				}
				if item.font.FontFile != "" && len(item.data) != 0 {
					checksum, ok := workerImporter.workerFontChecksums[item.font.ID]
					if !ok {
						checksum = pdfFastDigest32(item.data)
					}
					if res.addedFontHashes == nil {
						res.addedFontHashes = make(map[string][32]byte)
					}
					res.addedFontHashes[item.font.ID] = checksum
				}
			}
			if item.image != nil {
				checksum, ok := workerImporter.workerImageChecksums[item.image.ID]
				if !ok {
					checksum = sha256.Sum256(item.data)
				}
				if res.addedImages == nil {
					res.addedImages = make(map[string]pdfPreparedImageMeta)
				}
				res.addedImages[item.image.ID] = pdfPreparedImageMeta{
					size:     workerEditor.images[item.image.ID],
					format:   strings.ToLower(item.image.Format),
					checksum: checksum,
				}
				if len(workerEditor.optimizedImages) != 0 {
					if opt, ok := workerEditor.optimizedImages[checksum]; ok {
						if res.optimizedImages == nil {
							res.optimizedImages = make(map[[32]byte]CompressionOptions)
						}
						res.optimizedImages[checksum] = opt
					}
				}
			}
			if item.composite != "" && workerImporter.formRecords != nil {
				if rec, ok := workerImporter.formRecords[item.composite]; ok {
					if res.addedForms == nil {
						res.addedForms = make(map[string]pdfFormRecord)
					}
					res.addedForms[item.composite] = rec
				}
			}
			if item.space != nil && item.space.Profile != "" && len(item.data) == 0 {
				if data := colorSpaceProfileData(item, workerEditor.source, workerEditor.resources); len(data) != 0 {
					added[i].data = data
				}
			}
		}
		var clearedIDs map[string]bool
		clearedImage := false
		clearedSpace := false
		clearedForm := false
		writeIdx := resStart
		for i := resStart; i < len(workerEditor.resources); i++ {
			resItem := workerEditor.resources[i]
			drop := false
			if resItem.image != nil {
				if workerImporter.hubShellIDs[resItem.image.ID] {
					drop = false
				} else {
					id := resItem.image.ID
					if clearedIDs == nil {
						clearedIDs = make(map[string]bool)
					}
					clearedIDs[id] = true
					clearedImage = true
					delete(workerEditor.images, id)
					delete(workerImporter.workerImageChecksums, id)
					drop = true
				}
			} else if resItem.font != nil {
				if workerImporter.hubShellIDs[resItem.font.ID] {
					drop = false
				} else if len(resItem.data) != 0 || resItem.font.FontFile != "" {
					id := resItem.font.ID
					if clearedIDs == nil {
						clearedIDs = make(map[string]bool)
					}
					clearedIDs[id] = true
					delete(workerEditor.fonts, id)
					delete(workerEditor.fontMetrics, id)
					delete(workerImporter.workerFontChecksums, id)
					drop = true
				}
			} else if resItem.space != nil {
				if len(resItem.data) != 0 || resItem.space.Profile != "" {
					id := resItem.space.ID
					if clearedIDs == nil {
						clearedIDs = make(map[string]bool)
					}
					clearedIDs[id] = true
					clearedSpace = true
					drop = true
				}
			} else if resItem.composite != "" {
				id := resItem.composite
				if clearedIDs == nil {
					clearedIDs = make(map[string]bool)
				}
				clearedIDs[id] = true
				clearedForm = true
				delete(workerImporter.formRecords, id)
				drop = true
			} else if resItem.draw == nil && len(resItem.data) != 0 {
				drop = true
			}
			if !drop {
				workerEditor.resources[writeIdx] = resItem
				writeIdx++
			}
		}
		if writeIdx < len(workerEditor.resources) {
			clear(workerEditor.resources[writeIdx:])
			workerEditor.resources = workerEditor.resources[:writeIdx]
			workerEditor.nameCache = nil
			workerEditor.fontByID = nil
			workerEditor.fontByIDBase = nil
			workerEditor.fontByIDLen = 0
			workerEditor.fontByIDFirstID = ""
			workerEditor.fontByIDLastID = ""
			clear(workerEditor.pendingFonts)
		}
		if len(clearedIDs) != 0 {
			for k, id := range workerEditor.resourceID {
				if clearedIDs[id] {
					delete(workerEditor.resourceID, k)
				}
			}
			for f, id := range workerImporter.fontIDs {
				if clearedIDs[id] {
					delete(workerImporter.fontIDs, f)
				}
			}
			if clearedImage {
				clear(workerImporter.imageIDs)
				workerImporter.imageContents = nil
				clear(workerImporter.isolatedGroupImages)
				clear(workerEditor.optimizedImages)
			}
			if clearedSpace {
				for k, id := range workerImporter.iccSpaces {
					if clearedIDs[id] {
						delete(workerImporter.iccSpaces, k)
					}
				}
			}
			if clearedForm {
				workerImporter.formResources = nil
			}
		}
	}
	res.objects = objects
	res.bindings = bindings
	res.observed = observed
	res.compositeSpace = workerImporter.compositeSpace
	res.transferModel = workerImporter.transferModel
	res.transferBackdrop = bodyTransferBackdrop
	res.bodyReport = bodyReport
	res.report = workerImporter.report
	res.annotationsHandled = annotationsHandled
	res.preparedAnnotations = preparedAnnots
	res.preRenderedWidgets = preRenderedWidgets
	res.warnings = workerImporter.warningEntries()
	workerImporter.clearPageState()
	return res
}

// commitParallelPageResult 在主Goroutine按页序确定性注册增量资源、重映射对象标识并提交页面与注解
// 入参: ctx 取消Context, index 页面索引, res 工作Goroutine产出, idMap 该工作Goroutine的资源标识映射表
// 返回: error 合并或注解转换错误
func (p *pdfImport) commitParallelPageResult(ctx context.Context, index int, res pdfPageWorkResult, idMap map[string]string) (err error) {
	importer := p.importer
	tx := p.beginPageCommit(index, true)
	defer func() {
		p.finishPageCommit(ctx, index, tx, true, false, &err)
	}()
	ctx = importer.runtime.context(ctx)
	page := importer.pageOrder[index]
	importer.beginPage(ctx, index, page)
	importer.compositeSpace = res.compositeSpace
	importer.transferModel = res.transferModel
	importer.transferBackdrop = res.transferBackdrop
	importer.compositeBackdropPage = page
	if hub := importer.sharedHub; hub != nil && len(res.hubAddedIDs) > 0 {
		var syncedNow []string
		for _, hubID := range res.hubAddedIDs {
			if hub.synced[hubID] {
				continue
			}
			entry := hub.get(hubID)
			if entry == nil {
				continue
			}
			if entry.isFont {
				if entry.isExtFont && entry.extFont != nil {
					importer.editor.attachPreallocatedExternalFont(entry.id, entry.extFont)
				} else if entry.parsedFont != nil {
					importer.editor.attachPreallocatedFont(entry.id, entry.parsedFont, entry.fontMetrics, entry.fontChecksum)
				}
			} else if entry.isImage {
				importer.editor.attachPreallocatedImage(entry.id, entry.imgData, entry.imgSize, entry.imgFormat, entry.imgChecksum, entry.optimized, entry.hasOptimized)
			}
			hub.synced[hubID] = true
			syncedNow = append(syncedNow, hubID)
		}
		if len(syncedNow) > 0 {
			defer func() {
				if err != nil {
					for _, hubID := range syncedNow {
						delete(hub.synced, hubID)
					}
				}
			}()
		}
	}
	for _, resource := range res.addedResources {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch {
		case resource.font != nil:
			var mainID string
			var err error
			if resource.font.FontFile != "" && len(resource.data) != 0 {
				parsed := res.addedFonts[resource.font.ID]
				if parsed == nil {
					parsed, err = openFontResourceWithDigest(importer.editor.backends.FontResources, FontFile{Data: resource.data}, 0, [32]byte{}, true)
					if err != nil {
						return err
					}
				}
				fontHash, ok := res.addedFontHashes[resource.font.ID]
				if !ok {
					fontHash = pdfFastDigest32(resource.data)
				}
				mainID, err = importer.editor.addFontResource(parsed, fontHash)
				if err == nil {
					if metrics, ok := res.addedMetrics[resource.font.ID]; ok {
						importer.editor.fontMetrics[mainID] = metrics
					}
				}
			} else {
				mainID, err = importer.editor.addExternalFont(resource.font.FontName, resource.font.FamilyName, resource.font.Charset, resource.font.Bold, resource.font.Italic)
			}
			if err != nil {
				return err
			}
			idMap[resource.font.ID] = mainID
		case resource.image != nil:
			var mainID string
			var err error
			if meta, ok := res.addedImages[resource.image.ID]; ok && meta.size.X > 0 && meta.size.Y > 0 && meta.format != "" {
				mainID, err = importer.editor.addOwnedPreparedImageContext(ctx, resource.data, meta.size, meta.format, meta.checksum)
				if err != nil {
					return err
				}
				if len(res.optimizedImages) != 0 {
					if opt, ok := res.optimizedImages[meta.checksum]; ok {
						importer.editor.markOptimizedImageHash(meta.checksum, opt)
					}
				}
			} else {
				mainID, err = importer.editor.addDecodedImageContext(ctx, resource.data, nil)
				if err != nil {
					return err
				}
				if len(res.optimizedImages) != 0 {
					checksum := meta.checksum
					if !ok || checksum == ([32]byte{}) {
						checksum = sha256.Sum256(resource.data)
					}
					if opt, ok := res.optimizedImages[checksum]; ok {
						importer.editor.markOptimizedImageHash(checksum, opt)
					}
				}
			}
			idMap[resource.image.ID] = mainID
		case resource.space != nil:
			mainID, err := importer.mergeColorSpaceResource(resource, res.addedResources)
			if err != nil {
				return err
			}
			idMap[resource.space.ID] = mainID
		case resource.composite != "":
			rec, ok := res.addedForms[resource.composite]
			if !ok {
				return fmt.Errorf("missing parallel composite form %s", resource.composite)
			}
			remapped := cloneEditorData(rec.objects)
			if len(idMap) != 0 {
				remapGraphicObjects(remapped, idMap)
			}
			mainID, err := importer.registerMergedForm(ctx, remapped, rec.width, rec.height)
			if err != nil {
				return err
			}
			idMap[resource.composite] = mainID
		}
	}
	if err := importer.pageOpenActions(ctx, page); err != nil {
		return fmt.Errorf("import PDF page %d actions: %w", index+1, err)
	}
	targetIdx := importer.targetEditorPage()
	if targetIdx < 0 {
		p.setReady(index, true)
		return nil
	}
	if len(res.objects) != 0 {
		if len(idMap) != 0 {
			remapGraphicObjects(res.objects, idMap)
		}
		if err := importer.objectValidation().appendOwnedObjects(ctx, targetIdx, res.objects); err != nil {
			return fmt.Errorf("import PDF page %d: %w", index+1, err)
		}
		if importer.structureBindings != nil {
			for _, seq := range res.observed {
				importer.structureBindings.observe(ctx, seq)
			}
			importer.structureBindings.append(importer.editor.pages[targetIdx].ID, res.objects, res.bindings)
		}
	} else if importer.structureBindings != nil {
		for _, seq := range res.observed {
			importer.structureBindings.observe(ctx, seq)
		}
	}
	if res.annotationsHandled {
		for i := range res.preparedAnnotations {
			prep := res.preparedAnnotations[i]
			if len(idMap) != 0 && prep.annotation.Appearance != nil && len(prep.annotation.Appearance.Objects) != 0 {
				remapGraphicObjects(prep.annotation.Appearance.Objects, idMap)
			}
			_, objectIDs, data, err := importer.editor.prepareAnnotationWithIDs(targetIdx, prep.annotation)
			if err != nil {
				return fmt.Errorf("import PDF page %d: PDF annotation: %w", index+1, err)
			}
			if importer.structureBindings != nil && (prep.hasStructParent || len(prep.contentBindings) != 0) {
				var binding pdfStructureObjectBinding
				binding.ids = objectIDs
				binding.content = prep.contentBindings
				if prep.hasStructParent {
					binding.source = pdfStructureObject{reader: importer.reader, page: page.Reference, object: prep.annotRef}
				}
				importer.annotationBindings = append(importer.annotationBindings, binding)
			}
			importer.annotationData = append(importer.annotationData, bytes.TrimPrefix(data, []byte(xml.Header))...)
		}
	} else {
		if len(res.preRenderedWidgets) != 0 {
			if len(idMap) != 0 {
				for idx, pw := range res.preRenderedWidgets {
					if len(pw.objects) != 0 {
						remapGraphicObjects(pw.objects, idMap)
						res.preRenderedWidgets[idx] = pw
					}
				}
			}
			importer.preRenderedWidgets = res.preRenderedWidgets
			importer.preRenderChainValid = true
			importer.currentAnnotIndex = -1
		}
		err := importer.annotations(ctx, page, p.options.Strict)
		importer.preRenderedWidgets = nil
		importer.preRenderChainValid = false
		importer.currentAnnotIndex = -1
		if err != nil {
			return fmt.Errorf("import PDF page %d: %w", index+1, err)
		}
	}
	if err := importer.stageOrCommitAnnotations(); err != nil {
		return fmt.Errorf("import PDF page %d: %w", index+1, err)
	}
	if importer.pageBodyCounts == nil {
		importer.pageBodyCounts = make(map[int][3]int)
	}
	importer.pageBodyCounts[index] = [3]int{res.bodyReport.TextObjects, res.bodyReport.PathObjects, res.bodyReport.ImageObjects}
	importer.report.TextObjects += res.report.TextObjects
	importer.report.PathObjects += res.report.PathObjects
	importer.report.ImageObjects += res.report.ImageObjects
	importer.report.Links += res.report.Links
	for _, entry := range res.warnings {
		w := entry.diagnostic
		if isPDFFontDedupWarning(w.Message) {
			if importer.fontWarnings == nil {
				importer.fontWarnings = make(map[string]bool)
			}
			if importer.fontWarnings[w.Message] {
				continue
			}
			importer.recordUndoFontWarning(w.Message)
			importer.fontWarnings[w.Message] = true
		}
		if isPDFHalftoneDedupWarning(w.Message) {
			if importer.halftoneWarningMessages == nil {
				importer.halftoneWarningMessages = make(map[string]bool)
			}
			if importer.halftoneWarningMessages[w.Message] {
				continue
			}
			importer.recordUndoHalftoneMessage(w.Message)
			importer.halftoneWarningMessages[w.Message] = true
		}
		importer.addWarningCount(w, entry.count)
	}
	importer.report.Pages++
	if err := editorProgress(p.options.OnProgress).withContext(ctx).report("convert", importer.report.Pages, len(p.ready)); err != nil {
		return err
	}
	if p.pageCompositeMeta == nil {
		p.pageCompositeMeta = make(map[int]pdfPageCompositeMeta)
	}
	p.pageCompositeMeta[index] = pdfPageCompositeMeta{space: res.compositeSpace, transferModel: res.transferModel, transferBackdrop: res.transferBackdrop}
	p.setReady(index, true)
	return nil
}

// ensureDuplicatePageTemplate 确保代表页正文已抽离为共享OFD模板页并返回其标识
// 入参: ctx 取消Context, leader 代表页索引
// 返回: string 模板页标识，空表示无正文对象, error 创建或取消错误
func (p *pdfImport) ensureDuplicatePageTemplate(ctx context.Context, leader int) (string, error) {
	if p.dupTemplates != nil {
		if tplID, ok := p.dupTemplates[leader]; ok {
			return tplID, nil
		}
	}
	importer := p.importer
	editorIdx := importer.resolveEditorPageIndex(leader)
	if editorIdx < 0 || editorIdx >= len(importer.editor.pages) {
		return "", nil
	}
	page := &importer.editor.pages[editorIdx]
	if len(page.Content.Layer) == 0 || len(page.Content.Layer[0].Objects) == 0 {
		if p.dupTemplates == nil {
			p.dupTemplates = make(map[int]string)
		}
		p.dupTemplates[leader] = ""
		return "", nil
	}
	objs := cloneEditorData(page.Content.Layer[0].Objects)
	for i := range objs {
		clearGraphicObjectID(&objs[i])
	}
	tplID, err := importer.editor.addOwnedTemplatePage(ctx, page.Area, objs, "Background", "")
	if err != nil {
		return "", err
	}
	page.Content.Layer[0].Objects = nil
	page.Template = append(page.Template, Template{TemplateID: tplID, ZOrder: "Background"})
	if p.dupTemplates == nil {
		p.dupTemplates = make(map[int]string)
	}
	p.dupTemplates[leader] = tplID
	p.invalidateLivePages(leader)
	return tplID, nil
}

// convertDuplicatePage 跳过重复内容流页面的图元解释，复用代表页共享模板并独立导入动作与注解
// 入参: ctx 取消Context, index 当前页面索引, leader 共享内容代表页索引
// 返回: error 动作、注解或取消错误
func (p *pdfImport) convertDuplicatePage(ctx context.Context, index, leader int) (err error) {
	importer := p.importer
	editorIdx := importer.resolveEditorPageIndex(index)
	if editorIdx < 0 || editorIdx >= len(importer.editor.pages) {
		p.setReady(index, true)
		return nil
	}
	tplID, err := p.ensureDuplicatePageTemplate(ctx, leader)
	if err != nil {
		return err
	}
	tx := p.beginPageCommit(index, false)
	defer func() {
		p.finishPageCommit(ctx, index, tx, false, false, &err)
	}()
	if tplID != "" {
		target := &importer.editor.pages[editorIdx]
		target.Template = append(target.Template, Template{TemplateID: tplID, ZOrder: "Background"})
	}
	ctx = importer.runtime.context(ctx)
	page := importer.pageOrder[index]
	importer.beginPage(ctx, index, page)
	if meta, ok := p.pageCompositeMeta[leader]; ok {
		importer.compositeSpace = meta.space
		importer.transferModel = meta.transferModel
		importer.transferBackdrop = meta.transferBackdrop
	}
	importer.compositeBackdropPage = page
	if err := importer.pageOpenActions(ctx, page); err != nil {
		return fmt.Errorf("import PDF page %d actions: %w", index+1, err)
	}
	if err := importer.annotations(ctx, page, p.options.Strict); err != nil {
		return fmt.Errorf("import PDF page %d: %w", index+1, err)
	}
	if err := importer.stageOrCommitAnnotations(); err != nil {
		return fmt.Errorf("import PDF page %d: %w", index+1, err)
	}
	if counts, ok := importer.pageBodyCounts[leader]; ok {
		importer.report.TextObjects += counts[0]
		importer.report.PathObjects += counts[1]
		importer.report.ImageObjects += counts[2]
	}
	importer.report.Pages++
	if err := editorProgress(p.options.OnProgress).withContext(ctx).report("convert", importer.report.Pages, len(p.ready)); err != nil {
		return err
	}
	p.setReady(index, true)
	p.invalidateLivePages(index)
	return nil
}

// applyDuplicatePageTemplates 确保全部重复内容流分组均已绑定共享模板页并失效受影响的实时阅读页
// 入参: ctx 取消Context, leaders 代表页顺序, groups 代表页到重复页切片映射
// 返回: error 模板页创建错误
func (p *pdfImport) applyDuplicatePageTemplates(ctx context.Context, leaders []int, groups map[int][]int) error {
	for _, leader := range leaders {
		followers := groups[leader]
		if len(followers) == 0 {
			continue
		}
		tplID, err := p.ensureDuplicatePageTemplate(ctx, leader)
		if err != nil {
			return err
		}
		if tplID == "" {
			continue
		}
		for _, follower := range followers {
			editorIdx := p.importer.resolveEditorPageIndex(follower)
			if editorIdx < 0 || editorIdx >= len(p.importer.editor.pages) {
				continue
			}
			target := &p.importer.editor.pages[editorIdx]
			if !slices.ContainsFunc(target.Template, func(item Template) bool { return item.TemplateID == tplID }) {
				target.Template = append(target.Template, Template{TemplateID: tplID, ZOrder: "Background"})
				p.invalidateLivePages(follower)
			}
		}
	}
	return nil
}

// invalidateLivePages 使常驻增量阅读器中受模板抽离影响的页面重新同步
// 入参: pages 受影响的页面索引列表
func (p *pdfImport) invalidateLivePages(pages ...int) {
	p.syncMu.RLock()
	live, targetSync := p.live, p.targetSync
	p.syncMu.RUnlock()
	live.invalidatePages(pages...)
	targetSync.invalidatePages(pages...)
}

// beginPageCommit 记录单页转换或提交前的轻量基线并激活增量回滚日志，避免全书映射克隆
// 入参: index 目标页面索引, trackBodyCounts 是否记录正文对象计数状态
// 返回: *pdfPageCommitTx 单页提交事务句柄
func (p *pdfImport) beginPageCommit(index int, trackBodyCounts bool) *pdfPageCommitTx {
	importer := p.importer
	editorIdx := importer.resolveEditorPageIndex(index)
	var savedPage PageContent
	if editorIdx >= 0 && editorIdx < len(importer.editor.pages) {
		savedPage = cloneEditorData(importer.editor.pages[editorIdx])
	}
	tx := &pdfPageCommitTx{
		savedPage:          savedPage,
		savedSource:        importer.editor.source,
		savedOwnedReader:   importer.editor.ownedReader,
		savedOwnedOwner:    importer.editor.ownedOwner,
		savedOwnedTx:       importer.editor.ownedTx,
		savedUsedRefs:      importer.usedReferences,
		savedReport:        importer.report,
		savedWarnings:      importer.saveWarningState(),
		savedStructure:     importer.structureBindings.snapshot(),
		savedPendingAnnots: len(importer.pendingAnnotations),
		savedPendingAux:    importer.pendingAuxiliaryLen(),
		undo: pdfPageUndoLog{
			destHad:       importer.editor.pdfDestinations != nil,
			renditionsHad: importer.renditions != nil,
		},
	}
	if len(importer.editor.origins) != 0 {
		tx.savedOrigins = maps.Clone(importer.editor.origins)
	}
	if trackBodyCounts {
		_, tx.hadBodyCounts = importer.pageBodyCounts[index]
	}
	if tx.savedSource != nil {
		importer.editor.ownedOwner = nil
	}
	importer.undoLog = &tx.undo
	return tx
}

// finishPageCommit 结束单页提交事务，正常时清退日志，取消时按增量日志逆向精准回滚
// 入参: ctx 取消Context, index 目标页面索引, tx 事务句柄, trackBodyCounts 是否回滚正文对象计数, markFatalOnErr 非取消错误是否写入会话错误, errPtr 返回错误指针
func (p *pdfImport) finishPageCommit(ctx context.Context, index int, tx *pdfPageCommitTx, trackBodyCounts, markFatalOnErr bool, errPtr *error) {
	importer := p.importer
	importer.undoLog = nil
	err := *errPtr
	if err == nil {
		if importer.editor.source == tx.savedSource {
			importer.editor.ownedOwner = tx.savedOwnedOwner
		}
		return
	}
	if isPDFImportCanceled(ctx, err) {
		if importer.editor.ownedReader != nil && importer.editor.ownedReader != tx.savedOwnedReader {
			_ = importer.editor.ownedReader.Close()
		}
		editorIdx := importer.resolveEditorPageIndex(index)
		if editorIdx >= 0 && editorIdx < len(importer.editor.pages) {
			importer.editor.pages[editorIdx] = tx.savedPage
		}
		importer.editor.source = tx.savedSource
		importer.editor.origins = tx.savedOrigins
		importer.editor.ownedReader = tx.savedOwnedReader
		importer.editor.ownedOwner = tx.savedOwnedOwner
		importer.editor.ownedTx = tx.savedOwnedTx
		importer.editor.previewPages = nil
		importer.editor.precollectedFontValid = false
		importer.rollbackPageUndo(&tx.undo)
		if tx.savedPendingAnnots <= len(importer.pendingAnnotations) {
			clear(importer.pendingAnnotations[tx.savedPendingAnnots:])
			importer.pendingAnnotations = importer.pendingAnnotations[:tx.savedPendingAnnots]
		}
		if importer.pendingAuxiliary != nil && tx.savedPendingAux <= len(*importer.pendingAuxiliary) {
			clear((*importer.pendingAuxiliary)[tx.savedPendingAux:])
			*importer.pendingAuxiliary = (*importer.pendingAuxiliary)[:tx.savedPendingAux]
		}
		importer.usedReferences = tx.savedUsedRefs
		importer.clearPageState()
		importer.report = tx.savedReport
		importer.restoreWarningState(tx.savedWarnings)
		if trackBodyCounts && !tx.hadBodyCounts {
			delete(importer.pageBodyCounts, index)
		}
		if importer.structureBindings != nil {
			importer.structureBindings.rollbackPage(tx.savedPage.ID, importer.pageOrder[index].Reference, tx.savedStructure)
		}
		p.setReady(index, false)
		return
	}
	if importer.editor.source == tx.savedSource {
		importer.editor.ownedOwner = tx.savedOwnedOwner
	}
	if markFatalOnErr {
		p.err = err
	}
}

// takeEditor 转换指定就绪页面并将底层PDF导入会话移交为编辑器的按需懒加载后备源
// 入参: ctx 取消Context, readyPages 立即转换的零基页码列表
// 返回: *Editor 可编辑文档, error 转换或会话错误
func (p *pdfImport) takeEditor(ctx context.Context, readyPages []int) (*Editor, error) {
	if p.importer == nil {
		return nil, fmt.Errorf("PDF import is closed")
	}
	if p.finished || p.transferred || p.importer.editor == nil {
		return nil, fmt.Errorf("PDF import is finished")
	}
	if p.err != nil {
		return nil, p.err
	}
	if len(readyPages) > 0 {
		if err := p.convertPages(ctx, readyPages); err != nil {
			return nil, err
		}
	}
	if err := p.importer.flushPendingAnnotations(ctx); err != nil {
		return nil, err
	}
	editor := p.importer.editor
	sourceByID := make(map[string]int, len(p.importer.pageOrder))
	for i, page := range p.importer.pageOrder {
		if id := p.importer.pageIDs[page.Reference]; id != "" {
			sourceByID[id] = i
		}
	}
	p.transferred = true
	if !p.hasPendingWork() {
		if err := p.completePending(ctx, false); err != nil {
			p.transferred = false
			return nil, err
		}
		_ = p.Close()
		return editor, nil
	}
	editor.attachPendingImport(&editorPendingImport{
		session:        p,
		lazy:           p,
		sourcePageByID: sourceByID,
		baseRevision:   editor.revision,
	})
	editor.syncPendingReadySeq()
	return editor, nil
}

// hasPendingWork 判断已移交的PDF导入会话是否仍存在未转换页面、未加载导航或未收尾结构
// 返回: bool 是否仍有待处理导入工作
func (p *pdfImport) hasPendingWork() bool {
	if p == nil || p.importer == nil || p.finished {
		return false
	}
	if p.navigationPending {
		return true
	}
	for i := range p.ready {
		if !p.ready[i] {
			if !p.transferred || p.importer.resolveEditorPageIndex(i) >= 0 {
				return true
			}
		}
	}
	return false
}

// materializePage 按需物化单个尚未转换的PDF源页面并合入当前编辑器
// 入参: ctx 取消Context, sourceIndex PDF源页零基索引
// 返回: error 转换或取消错误
func (p *pdfImport) materializePage(ctx context.Context, sourceIndex int) error {
	if p == nil || p.importer == nil || p.finished {
		return nil
	}
	if sourceIndex < 0 || sourceIndex >= len(p.ready) || p.Ready(sourceIndex) {
		return nil
	}
	return p.ConvertPage(ctx, sourceIndex)
}

// materializePages 批量按需物化多个尚未转换的PDF源页面
// 入参: ctx 取消Context, sourceIndices PDF源页零基索引列表
// 返回: error 转换或取消错误
func (p *pdfImport) materializePages(ctx context.Context, sourceIndices []int) error {
	if p == nil || p.importer == nil || p.finished {
		return nil
	}
	pending := make([]int, 0, len(sourceIndices))
	for _, idx := range sourceIndices {
		if idx >= 0 && idx < len(p.ready) && !p.Ready(idx) {
			if p.importer.resolveEditorPageIndex(idx) < 0 {
				p.setReady(idx, true)
				continue
			}
			pending = append(pending, idx)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	return p.convertPages(ctx, pending)
}

// ensurePendingNavigation 补齐延后解析的PDF大纲、附件与文档动作，保留用户已显式修改的大纲
// 入参: ctx 取消Context
// 返回: error 解析或取消错误
func (p *pdfImport) ensurePendingNavigation(ctx context.Context) error {
	if p == nil || p.importer == nil || p.finished || !p.navigationPending {
		return nil
	}
	editor := p.importer.editor
	savedOutlines := editor.outlines
	if err := p.ensureNavigation(ctx); err != nil {
		return err
	}
	if len(savedOutlines) != 0 {
		editor.outlines = savedOutlines
	}
	return nil
}

// stepPending 按单页或延后导航粒度推进懒加载编辑态的后台导入任务
// 入参: ctx 取消Context
// 返回: bool 是否已全部完成, error 转换或取消错误
func (p *pdfImport) stepPending(ctx context.Context) (bool, error) {
	if p == nil || p.importer == nil || p.finished {
		return true, nil
	}
	for i := range p.ready {
		if !p.ready[i] {
			if p.importer.resolveEditorPageIndex(i) < 0 {
				p.setReady(i, true)
				continue
			}
			if err := p.ConvertPage(ctx, i); err != nil {
				return false, err
			}
			return !p.hasPendingWork(), nil
		}
	}
	if p.navigationPending {
		if err := p.ensurePendingNavigation(ctx); err != nil {
			return false, err
		}
	}
	return !p.hasPendingWork(), nil
}

// completePending 补齐全部剩余未删除PDF页面、延后导航与逻辑结构，已编辑文档跳过破坏对象标识的模板提升
// 入参: ctx 取消Context, mutated 编辑态是否已产生用户修改
// 返回: error 转换或结构收尾错误
func (p *pdfImport) completePending(ctx context.Context, mutated bool) error {
	if p == nil || p.importer == nil || p.finished {
		return nil
	}
	if p.err != nil {
		return p.err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.navigationPending {
		if err := p.ensurePendingNavigation(ctx); err != nil {
			return err
		}
	}
	if !mutated {
		p.importer.ctx = p.importer.runtime.context(ctx)
		if err := p.importer.prepareStructure(p.importer.ctx); err != nil {
			return fmt.Errorf("import PDF structure: %w", err)
		}
	}
	var pending []int
	for i := range p.ready {
		if !p.ready[i] {
			if p.importer.resolveEditorPageIndex(i) < 0 {
				p.setReady(i, true)
				continue
			}
			pending = append(pending, i)
		}
	}
	if len(pending) > 0 {
		if err := p.finishPagesList(ctx, pending, !mutated); err != nil {
			return err
		}
	}
	if err := p.importer.flushPendingAnnotations(ctx); err != nil {
		return err
	}
	if !mutated {
		p.importer.ctx = p.importer.runtime.context(ctx)
		if err := p.importer.documentStructures(p.importer.ctx); err != nil {
			return fmt.Errorf("import PDF structure: %w", err)
		}
	}
	p.finished = true
	return nil
}

// bind 为常驻阅读器初始化增量同步状态
// 入参: reader 常驻阅读器
func (l *pdfLiveReader) bind(reader *Reader) {
	reader.ensureLiveStore()
	pageLocs := make(map[string]bool, len(reader.doc.Pages.Page))
	for _, page := range reader.doc.Pages.Page {
		pageLocs[cleanPackagePath(reader.ResPath(page.BaseLoc))] = true
	}
	l.mu.Lock()
	l.reader = reader
	l.syncedPages = make(map[int]bool)
	l.readyPages = maps.Clone(reader.currentPageReady())
	l.sourceFiles = make(map[string][]byte)
	l.pageLocs = pageLocs
	l.docResPath = reader.ResPath("DocumentRes.xml")
	l.mu.Unlock()
}

// isSynced 线程安全地检查指定页面是否已在常驻阅读器中完成同步
// 入参: index 零基页面索引
// 返回: bool 是否已同步
func (l *pdfLiveReader) isSynced(index int) bool {
	if l == nil {
		return false
	}
	l.mu.RLock()
	synced := l.syncedPages[index]
	l.mu.RUnlock()
	return synced
}

// pageSynced 线程安全地校验目标阅读器匹配关系及页面同步状态
// 入参: target 常驻阅读器, index 零基页面索引
// 返回: bool 目标阅读器是否匹配, bool 页面是否已同步或就绪
func (l *pdfLiveReader) pageSynced(target *Reader, index int) (bool, bool) {
	if l == nil {
		return false, false
	}
	l.mu.RLock()
	if l.reader != target {
		l.mu.RUnlock()
		return false, false
	}
	synced := l.syncedPages[index] || (l.readyPages != nil && l.readyPages[target.doc.Pages.Page[index].ID])
	l.mu.RUnlock()
	return true, synced
}

// invalidatePages 线程安全地移除受模板变更影响的页面同步标记
// 入参: pages 受影响的零基页面索引列表
func (l *pdfLiveReader) invalidatePages(pages ...int) {
	if l == nil {
		return
	}
	l.mu.Lock()
	for _, idx := range pages {
		delete(l.syncedPages, idx)
	}
	l.mu.Unlock()
}

// sync 将新增页面、资源、注解、标引、大纲及目标映射以准备和原子COW发布两阶段同步到常驻阅读器
// 入参: ctx 取消Context, editor 导入编辑器, index 目标页面索引，-1仅同步资源与元信息
// 返回: error 编码、加载或取消错误
func (l *pdfLiveReader) sync(ctx context.Context, editor *Editor, index int) error {
	if index < 0 {
		return l.syncPages(ctx, editor, nil)
	}
	return l.syncPages(ctx, editor, []int{index})
}

// syncPages 批量在锁外克隆多页与准备增量资源，随后执行单次写时复制与单次原子快照发布
// 入参: ctx 取消Context, editor 导入编辑器, pages 目标零基页索引列表，空切片仅同步资源与元信息
// 返回: error 编码、加载或取消错误
func (l *pdfLiveReader) syncPages(ctx context.Context, editor *Editor, pages []int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	target := l.reader
	if l.syncedOutlines == nil && len(editor.outlines) > 0 && len(target.doc.Outlines.OutlineElem) > 0 {
		l.syncedOutlines = editor.outlines
	}
	var needPages []int
	if len(pages) > 0 {
		seen := make(map[int]bool, len(pages))
		for _, idx := range pages {
			if idx < 0 || idx >= len(target.doc.Pages.Page) || seen[idx] || l.isSynced(idx) {
				continue
			}
			seen[idx] = true
			needPages = append(needPages, idx)
		}
	}
	needRes := len(editor.resources) > l.syncedResCount
	needSource := editor.source != nil && editor.source.reader != nil && (len(editor.source.reader.currentFiles()) > 0 || editor.source.document != nil && len(editor.source.document.CommonData.TemplatePage) != len(target.doc.CommonData.TemplatePage))
	needDest := editor.pdfDestinations != nil && len(editor.pdfDestinations.targets) != l.syncedDestLen
	needOutlines := len(editor.outlines) > 0 && !sameByteSlice(l.syncedOutlines, editor.outlines)
	if len(needPages) == 0 && !needRes && !needSource && !needDest && !needOutlines && target.encryption == editor.encryption {
		return nil
	}
	var baseSnap readerLiveSnapshot
	if prev := target.activeLiveSnapshot(); prev != nil {
		baseSnap = *prev
	} else {
		baseSnap = target.captureLiveSnapshot()
	}
	var nextFiles map[string][]byte
	var nextDeleted map[string]bool
	var nextReady map[string]bool
	ensureMaps := func() {
		if nextFiles == nil {
			nextFiles = maps.Clone(baseSnap.files)
			if nextFiles == nil {
				nextFiles = make(map[string][]byte)
			}
			nextDeleted = maps.Clone(baseSnap.deleted)
		}
		if nextReady == nil {
			nextReady = maps.Clone(baseSnap.pageReady)
			if nextReady == nil {
				nextReady = make(map[string]bool)
			}
		}
	}
	var pendingFonts []*Font
	var pendingMedias []MultiMedia
	var pendingSpaces []*ColorSpace
	var pendingTemplates []TemplatePage
	var defPaths []string
	var writtenFiles []string
	overwrote := false
	nextResCount := l.syncedResCount
	if needRes {
		ensureMaps()
		nextResCount = len(editor.resources)
		for _, res := range editor.resources[l.syncedResCount:nextResCount] {
			if err := ctx.Err(); err != nil {
				return err
			}
			clean := ""
			if res.name != "" {
				clean = cleanPackagePath(res.name)
				if res.data != nil {
					if prev, exists := baseSnap.files[clean]; !exists || (!sameByteSlice(prev, res.data) && !bytes.Equal(prev, res.data)) {
						if exists {
							overwrote = true
						}
						nextFiles[clean] = res.data
						delete(nextDeleted, clean)
						writtenFiles = append(writtenFiles, clean)
					}
				}
			}
			if tpl, ok := parseOwnedTemplateResource(res); ok {
				pendingTemplates = append(pendingTemplates, tpl)
			}
			if res.font != nil {
				f := *res.font
				if f.FontFile != "" {
					f.FontFile = target.resourceLocation(l.docResPath, "Res", f.FontFile)
				}
				pendingFonts = append(pendingFonts, &f)
			}
			if res.image != nil {
				mm := *res.image
				if mm.MediaFile != "" {
					if finalPath := target.resourceLocation(l.docResPath, "Res", mm.MediaFile); finalPath != "" {
						mm.MediaFile = finalPath
						pendingMedias = append(pendingMedias, mm)
					}
				}
			}
			if res.space != nil {
				cs := *res.space
				if cs.Profile != "" {
					cs.Profile = target.resourceLocation(l.docResPath, "Res", cs.Profile)
				}
				pendingSpaces = append(pendingSpaces, &cs)
			}
			if res.definition() != "" && clean != "" {
				defPaths = append(defPaths, "/"+clean)
			}
		}
	}
	var pendingSourceFiles map[string][]byte
	updateAnnotations := false
	var pendingAnnotations string
	updateAttachments := false
	var pendingAttachments string
	updateCustomTags := false
	var pendingCustomTags string
	updateActions := false
	var pendingActions []Action
	if needSource {
		srcChanged := false
		for name, data := range editor.source.reader.currentFiles() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if l.pageLocs[name] || name == "OFD.xml" || name == "Doc_0/Document.xml" || name == target.documentRoot {
				continue
			}
			if prev, ok := l.sourceFiles[name]; ok && (sameByteSlice(prev, data) || bytes.Equal(prev, data)) {
				continue
			}
			if prev, exists := baseSnap.files[name]; exists && (sameByteSlice(prev, data) || bytes.Equal(prev, data)) {
				if pendingSourceFiles == nil {
					pendingSourceFiles = make(map[string][]byte)
				}
				pendingSourceFiles[name] = prev
				continue
			}
			ensureMaps()
			if _, exists := baseSnap.files[name]; exists {
				overwrote = true
			}
			nextFiles[name] = data
			delete(nextDeleted, name)
			writtenFiles = append(writtenFiles, name)
			if pendingSourceFiles == nil {
				pendingSourceFiles = make(map[string][]byte)
			}
			pendingSourceFiles[name] = data
			srcChanged = true
		}
		if srcDoc := editor.source.document; srcDoc != nil {
			if len(srcDoc.CommonData.TemplatePage) != len(target.doc.CommonData.TemplatePage) {
				pendingTemplates = append(pendingTemplates, srcDoc.CommonData.TemplatePage...)
			}
			if srcDoc.Annotations != "" && (target.doc.Annotations != srcDoc.Annotations || srcChanged) {
				updateAnnotations = true
				pendingAnnotations = srcDoc.Annotations
			}
			if srcDoc.Attachments.Path != "" && (target.doc.Attachments.Path != srcDoc.Attachments.Path || srcChanged) {
				updateAttachments = true
				pendingAttachments = srcDoc.Attachments.Path
			}
			if srcDoc.CustomTags.Path != "" && (target.doc.CustomTags.Path != srcDoc.CustomTags.Path || srcChanged) {
				updateCustomTags = true
				pendingCustomTags = srcDoc.CustomTags.Path
			}
			if len(srcDoc.Actions) != len(target.doc.Actions) {
				updateActions = true
				pendingActions = cloneEditorData(srcDoc.Actions)
			}
		}
	}
	type preparedLivePage struct {
		index  int
		path   string
		page   *PageContent
		header PageContent
	}
	var pendingMemPages []preparedLivePage
	if len(needPages) > 0 {
		pendingMemPages = make([]preparedLivePage, 0, len(needPages))
		ensureMaps()
		for _, idx := range needPages {
			page := target.doc.Pages.Page[idx]
			pagePath := cleanPackagePath(target.ResPath(page.BaseLoc))
			memPage, err := cloneMemoryPageContent(ctx, editor.pages[idx])
			if err != nil {
				return err
			}
			if baseSnap.memPages[pagePath] != nil || baseSnap.pageReady[page.ID] {
				overwrote = true
			}
			delete(nextFiles, pagePath)
			delete(nextDeleted, pagePath)
			nextReady[page.ID] = true
			pendingMemPages = append(pendingMemPages, preparedLivePage{
				index:  idx,
				path:   pagePath,
				page:   memPage,
				header: PageContent{Area: memPage.Area, Template: slices.Clone(memPage.Template), PageRes: slices.Clone(memPage.PageRes)},
			})
		}
	}
	var pendingOutlines Outlines
	if needOutlines {
		if err := xml.Unmarshal(editor.outlines, &pendingOutlines); err != nil {
			return err
		}
	}
	var pendingDest *pdfDestinations
	pendingDestLen := l.syncedDestLen
	if needDest {
		pendingDest = editor.pdfDestinations.clone()
		pendingDestLen = len(editor.pdfDestinations.targets)
	}
	var pendingParsed []*parsedRes
	if len(defPaths) > 0 {
		parseView := Reader{
			ofd:           target.ofd,
			zip:           target.zip,
			fastZip:       target.fastZip,
			rootDir:       target.rootDir,
			documentIndex: target.documentIndex,
			documentRoot:  target.documentRoot,
			files:         nextFiles,
			fileIndex:     target.fileIndex,
			encrypted:     target.encryptedSource(),
			runtime:       target.runtime,
			compatibility: target.compatibility,
			archiveLower:  target.archiveLower,
			resFileCache:  make(map[string]*parsedRes, len(defPaths)),
		}
		defer parseView.releaseZipScratch()
		for _, defPath := range defPaths {
			fullPath := target.ResPath(defPath)
			if baseSnap.resourcesRead[fullPath] {
				continue
			}
			parsed, err := parseView.parseResFileContext(ctx, fullPath)
			if err != nil {
				return err
			}
			if parsed != nil {
				pendingParsed = append(pendingParsed, parsed)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	nextSnap := baseSnap
	snapChanged := false
	if len(pendingFonts) != 0 || len(pendingMedias) != 0 || len(pendingSpaces) != 0 || len(pendingParsed) != 0 {
		snapChanged = true
		nextByKind := cloneResourceFilesByKind(baseSnap.resourceFilesByKind)
		recordKind := func(kind, id string) {
			bucket := nextByKind[kind]
			if bucket == nil {
				bucket = make(map[string]string)
				nextByKind[kind] = bucket
			}
			bucket[id] = l.docResPath
		}
		if len(pendingFonts) != 0 || len(pendingParsed) != 0 {
			nextDocFonts := baseSnap.docFonts.clone()
			if nextDocFonts == nil {
				nextDocFonts = &resourceIndex[*Font]{}
			}
			nextFontCache := maps.Clone(baseSnap.fontCache)
			if nextFontCache == nil {
				nextFontCache = make(map[string]*Font, len(pendingFonts))
			}
			for _, f := range pendingFonts {
				nextDocFonts.put(f.ID, f)
				nextFontCache[f.ID] = f
				recordKind("Font", f.ID)
			}
			nextSnap.docFonts = nextDocFonts
			nextSnap.fontCache = nextFontCache
		}
		if len(pendingMedias) != 0 || len(pendingParsed) != 0 {
			nextDocMedias := baseSnap.docMedias.clone()
			if nextDocMedias == nil {
				nextDocMedias = &resourceIndex[MultiMedia]{}
			}
			nextMediaCache := maps.Clone(baseSnap.mediaCache)
			if nextMediaCache == nil {
				nextMediaCache = make(map[string]MultiMedia, len(pendingMedias))
			}
			nextDocResPaths := baseSnap.docResPaths.clone()
			if nextDocResPaths == nil {
				nextDocResPaths = &resourceIndex[string]{}
			}
			nextResMap := maps.Clone(baseSnap.resMap)
			if nextResMap == nil {
				nextResMap = make(map[string]string, len(pendingMedias))
			}
			for _, mm := range pendingMedias {
				nextDocMedias.put(mm.ID, mm)
				nextMediaCache[mm.ID] = mm
				nextDocResPaths.put(mm.ID, mm.MediaFile)
				nextResMap[mm.ID] = mm.MediaFile
				recordKind("MultiMedia", mm.ID)
			}
			nextSnap.docMedias = nextDocMedias
			nextSnap.mediaCache = nextMediaCache
			nextSnap.docResPaths = nextDocResPaths
			nextSnap.resMap = nextResMap
		}
		if len(pendingSpaces) != 0 || len(pendingParsed) != 0 {
			nextDocSpaces := baseSnap.docColorSpaces.clone()
			if nextDocSpaces == nil {
				nextDocSpaces = &resourceIndex[*ColorSpace]{}
			}
			nextSpaceCache := maps.Clone(baseSnap.colorSpaceCache)
			if nextSpaceCache == nil {
				nextSpaceCache = make(map[string]*ColorSpace, len(pendingSpaces))
			}
			for _, cs := range pendingSpaces {
				nextDocSpaces.put(cs.ID, cs)
				nextSpaceCache[cs.ID] = cs
				recordKind("ColorSpace", cs.ID)
			}
			nextSnap.docColorSpaces = nextDocSpaces
			nextSnap.colorSpaceCache = nextSpaceCache
		}
		nextSnap.resourceFilesByKind = nextByKind
		if len(pendingParsed) != 0 {
			nextDocDrawParams := baseSnap.docDrawParams.clone()
			if nextDocDrawParams == nil {
				nextDocDrawParams = &resourceIndex[*DrawParam]{}
			}
			nextDrawParamCache := maps.Clone(baseSnap.drawParamCache)
			nextDocComposites := baseSnap.docComposites.clone()
			if nextDocComposites == nil {
				nextDocComposites = &resourceIndex[*CompositeGraphicUnit]{}
			}
			nextCompositeCache := maps.Clone(baseSnap.compositeUnitCache)
			nextResourcesRead := maps.Clone(baseSnap.resourcesRead)
			nextResFileCache := maps.Clone(target.resFileCache)
			resView := Reader{
				resFileCache:              nextResFileCache,
				resourcesRead:             nextResourcesRead,
				resourceFilesByKind:       nextByKind,
				docColorSpaces:            nextSnap.docColorSpaces,
				colorSpaceCache:           nextSnap.colorSpaceCache,
				docMedias:                 nextSnap.docMedias,
				mediaCache:                nextSnap.mediaCache,
				docResPaths:               nextSnap.docResPaths,
				resMap:                    nextSnap.resMap,
				docFonts:                  nextSnap.docFonts,
				fontCache:                 nextSnap.fontCache,
				docDrawParams:             nextDocDrawParams,
				drawParamCache:            nextDrawParamCache,
				docComposites:             nextDocComposites,
				compositeGraphicUnitCache: nextCompositeCache,
			}
			loadState := &resLoadState{}
			for _, parsed := range pendingParsed {
				resView.applyParsedRes(parsed, loadState)
			}
			target.resFileCache = resView.resFileCache
			nextSnap.resourcesRead = resView.resourcesRead
			nextSnap.resourceFilesByKind = resView.resourceFilesByKind
			nextSnap.docColorSpaces = resView.docColorSpaces
			nextSnap.colorSpaceCache = resView.colorSpaceCache
			nextSnap.docMedias = resView.docMedias
			nextSnap.mediaCache = resView.mediaCache
			nextSnap.docResPaths = resView.docResPaths
			nextSnap.resMap = resView.resMap
			nextSnap.docFonts = resView.docFonts
			nextSnap.fontCache = resView.fontCache
			nextSnap.docDrawParams = resView.docDrawParams
			nextSnap.drawParamCache = resView.drawParamCache
			nextSnap.docComposites = resView.docComposites
			nextSnap.compositeUnitCache = resView.compositeGraphicUnitCache
		}
	}
	if len(pendingSourceFiles) != 0 {
		maps.Copy(l.sourceFiles, pendingSourceFiles)
	}
	if len(pendingTemplates) != 0 {
		existingTpl := make(map[string]bool, len(baseSnap.templates))
		for _, tpl := range baseSnap.templates {
			existingTpl[tpl.ID] = true
		}
		var addedTpl []TemplatePage
		for _, tpl := range pendingTemplates {
			if !existingTpl[tpl.ID] {
				addedTpl = append(addedTpl, tpl)
				existingTpl[tpl.ID] = true
			}
		}
		if len(addedTpl) != 0 {
			nextTemplates := make([]TemplatePage, len(baseSnap.templates)+len(addedTpl))
			copy(nextTemplates, baseSnap.templates)
			copy(nextTemplates[len(baseSnap.templates):], addedTpl)
			target.doc.CommonData.TemplatePage = nextTemplates
			nextSnap.templates = nextTemplates
			snapChanged = true
		}
	}
	if updateAnnotations {
		target.doc.Annotations = pendingAnnotations
		target.relatedPending = true
		target.annotIndexLoaded = false
		target.annots = nil
		target.pageAnnotsLoaded = nil
		target.annotationFiles = nil
		target.pageAnnotFiles = nil
		target.pageAnnotCanon = nil
		target.annotCanon = nil
		target.annotCanonLen = 0
	}
	if updateAttachments {
		target.doc.Attachments = Attachments{Path: pendingAttachments}
	}
	if updateCustomTags {
		target.doc.CustomTags = CustomTags{Path: pendingCustomTags}
	}
	if updateActions {
		target.doc.Actions = pendingActions
	}
	if needOutlines {
		target.doc.Outlines = pendingOutlines
		l.syncedOutlines = editor.outlines
	}
	if needDest {
		nextSnap.pdfDestinations = pendingDest
		l.syncedDestLen = pendingDestLen
		snapChanged = true
	}
	target.encryption = editor.encryption
	target.bindEncryptionHold()
	if len(pendingMemPages) > 0 {
		nextMemPages := maps.Clone(baseSnap.memPages)
		if nextMemPages == nil {
			nextMemPages = make(map[string]*PageContent, len(pendingMemPages))
		}
		if target.pageHeaders == nil {
			target.pageHeaders = newPageHeaderStore(defaultPageHeaderCacheLimit)
		}
		for _, item := range pendingMemPages {
			nextMemPages[item.path] = item.page
			delete(target.pageHeaderCache, item.path)
			target.pageHeaders.put(item.path, item.header, nil)
		}
		nextSnap.memPages = nextMemPages
		snapChanged = true
	}
	if nextFiles != nil {
		nextSnap.files = nextFiles
		nextSnap.deleted = nextDeleted
		nextSnap.fileNames = nil
		nextSnap.pageReady = nextReady
		snapChanged = true
		target.imageCatalog = nil
		target.resourceInfoCache = nil
		target.sharedResourceList = nil
		target.declaredFonts = nil
		target.resFiles = nil
		target.fontResourcesRead = false
		parsedPaths := make(map[string]bool, len(pendingParsed))
		for _, parsed := range pendingParsed {
			if parsed != nil {
				parsedPaths[cleanPackagePath(parsed.path)] = true
			}
		}
		for _, name := range writtenFiles {
			target.deleteCachedFontFaces(name)
			if target.resFileCache != nil && !parsedPaths[name] {
				delete(target.resFileCache, name)
			}
		}
	} else if len(pendingFonts) != 0 || len(pendingParsed) != 0 {
		target.declaredFonts = nil
		target.resFiles = nil
		target.fontResourcesRead = false
	}
	if snapChanged {
		if overwrote {
			target.publishLiveSnapshot(&nextSnap)
		} else {
			target.publishAppendOnlyLiveSnapshot(&nextSnap)
		}
	}
	if len(pendingMemPages) > 0 || nextFiles != nil {
		l.mu.Lock()
		for _, item := range pendingMemPages {
			l.syncedPages[item.index] = true
		}
		if nextFiles != nil {
			l.readyPages = nextReady
		}
		l.mu.Unlock()
	}
	if needRes {
		l.syncedResCount = nextResCount
	}
	return nil
}

// snapshot 从常驻阅读器派生单页就绪的独立只读视图
// 入参: index 就绪页面索引，-1表示无就绪页面
// 返回: *Reader 独立阅读快照
func (l *pdfLiveReader) snapshot(index int) *Reader {
	base := l.reader
	next := *base
	doc := *base.doc
	next.doc = &doc
	next.closer = nil
	next.encHold = nil
	next.liveState = nil
	next.liveSelf = nil
	base.cloneMutableState(&next)
	next.files = maps.Clone(base.currentFiles())
	next.deleted = maps.Clone(base.currentDeleted())
	next.memPages = maps.Clone(base.currentMemPages())
	next.fileNames = nil
	next.pageReady = make(map[string]bool)
	if index >= 0 {
		next.pageReady[next.doc.Pages.Page[index].ID] = true
	}
	next.bindEncryptionHold()
	return &next
}

// ReadAt 读取当前操作需要的数据，不取得输入所有权
// 入参: data 目标缓冲, offset 文件偏移
// 返回: int 读取字节数, error 读取或取消错误
func (r *pdfImportInput) ReadAt(data []byte, offset int64) (int, error) {
	if err := r.importer.ctx.Err(); err != nil {
		return 0, err
	}
	if r.cache != nil {
		return r.cache.readAt(r.importer.ctx, data, offset)
	}
	return r.input.ReadAt(data, offset)
}

// reserve 预留初始连续对象存储容量，降低大页面分块扩容与整理拷贝
// 入参: additional 预计新增对象数
func (b *pdfObjectBuffer) reserve(additional int) {
	if additional <= 0 || b.size != 0 || len(b.parts) != 0 {
		return
	}
	b.parts = [][]GraphicObject{make([]GraphicObject, 0, min(additional, 65536))}
}

// appendOrigin 按来源连续存储对象，混合区域保留多个区段
// 入参: object 独立对象, origin 来源区段
func (b *pdfObjectBuffer) appendOrigin(object GraphicObject, origin pdfObjectOrigin) {
	b.recordOrigin(b.size, origin)
	index := len(b.parts) - 1
	if index == 0 && len(b.parts[0]) == cap(b.parts[0]) && cap(b.parts[0]) < pdfObjectChunkLimit {
		part := b.parts[0]
		next := make([]GraphicObject, len(part), min(pdfObjectChunkLimit, max(8, cap(part)*2)))
		copy(next, part)
		b.parts[0] = next
	}
	if index < 0 || len(b.parts[index]) == cap(b.parts[index]) {
		capacity := pdfObjectChunkLimit
		if index < 0 {
			capacity = 8
		}
		b.parts = append(b.parts, make([]GraphicObject, 0, capacity))
		index++
	}
	b.parts[index] = append(b.parts[index], object)
	b.size++
}

// recordOrigin 按递增对象位置记录完整来源变化
// 入参: index 对象位置, origin 来源区段
func (b *pdfObjectBuffer) recordOrigin(index int, origin pdfObjectOrigin) {
	var previous pdfObjectOrigin
	if len(b.sequences) != 0 {
		previous = b.sequences[len(b.sequences)-1].pdfObjectOrigin
	}
	if !previous.equal(origin) {
		b.sequences = append(b.sequences, pdfObjectSequence{start: index, pdfObjectOrigin: origin})
	}
}

// origin 获取暂存对象的全部来源，未标记对象或空缓冲返回空来源
// 入参: index 对象位置
// 返回: pdfObjectOrigin 来源区段
func (b *pdfObjectBuffer) origin(index int) pdfObjectOrigin {
	if b == nil {
		return pdfObjectOrigin{}
	}
	next := sort.Search(len(b.sequences), func(i int) bool { return b.sequences[i].start > index })
	if next == 0 {
		return pdfObjectOrigin{}
	}
	return b.sequences[next-1].pdfObjectOrigin
}

// combinedOrigin 收集局部合成的来源区段，按首次出现顺序去重
// 入参: ctx 取消Context
// 返回: pdfObjectOrigin 合并来源, error 取消错误
func (b *pdfObjectBuffer) combinedOrigin(ctx context.Context) (pdfObjectOrigin, error) {
	if err := ctx.Err(); err != nil {
		return pdfObjectOrigin{}, err
	}
	if b.len() == 0 {
		return pdfObjectOrigin{}, nil
	}
	origin := b.origin(0)
	if len(b.sequences) <= 1 && (len(b.sequences) == 0 || b.sequences[0].start == 0) {
		return origin, nil
	}
	var result pdfOriginSet
	result.add(origin.sequence)
	for _, sequence := range origin.related {
		result.add(sequence)
	}
	for _, run := range b.sequences {
		if err := ctx.Err(); err != nil {
			return pdfObjectOrigin{}, err
		}
		result.add(run.sequence)
		for _, sequence := range run.related {
			if err := ctx.Err(); err != nil {
				return pdfObjectOrigin{}, err
			}
			result.add(sequence)
		}
	}
	return result.origin, nil
}

// len 获取暂存对象数量，空缓冲返回零
// 返回: int 对象数量
func (b *pdfObjectBuffer) len() int {
	if b == nil {
		return 0
	}
	return b.size
}

// truncate 回滚到已有对象位置，清理丢弃对象及片段引用
// 入参: size 保留对象数量
func (b *pdfObjectBuffer) truncate(size int) {
	if size < 0 || size > b.len() {
		panic("invalid PDF object buffer size")
	}
	if size == b.len() {
		return
	}
	for len(b.sequences) > 0 && b.sequences[len(b.sequences)-1].start >= size {
		last := len(b.sequences) - 1
		b.sequences[last] = pdfObjectSequence{}
		b.sequences = b.sequences[:last]
	}
	for len(b.pendingTexts) > 0 && b.pendingTexts[len(b.pendingTexts)-1].objIdx >= size {
		last := len(b.pendingTexts) - 1
		b.pendingTexts[last] = pdfPendingText{}
		b.pendingTexts = b.pendingTexts[:last]
	}
	remaining := size
	for index, part := range b.parts {
		if remaining <= len(part) {
			clear(part[remaining:])
			b.parts[index] = part[:remaining]
			clear(b.parts[index+1:])
			b.parts = b.parts[:index+1]
			b.size = size
			return
		}
		remaining -= len(part)
	}
}

// data 按绘制顺序整理独立对象数组，取消时保留原片段供重试
// 入参: ctx 取消Context
// 返回: []GraphicObject 暂存数据, error 取消错误
func (b *pdfObjectBuffer) data(ctx context.Context) ([]GraphicObject, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.len() == 0 {
		return nil, nil
	}
	if len(b.parts) == 1 {
		return b.parts[0][:b.size:b.size], nil
	}
	objects := make([]GraphicObject, b.size)
	offset := 0
	for _, part := range b.parts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		offset += copy(objects[offset:], part)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.parts[0] = objects
	clear(b.parts[1:])
	b.parts = b.parts[:1]
	return objects, nil
}

// equal 比较来源及其顺序，不合并不同来源的图元
// 入参: other 待比较来源
// 返回: bool 是否相同
func (o pdfObjectOrigin) equal(other pdfObjectOrigin) bool {
	return o.sequence == other.sequence && o.replacement == other.replacement && slices.Equal(o.related, other.related)
}

// merge 合并参与混色的来源，不修改已有区段切片
// 入参: other 另一来源
// 返回: pdfObjectOrigin 去重后的来源
func (o pdfObjectOrigin) merge(other pdfObjectOrigin) pdfObjectOrigin {
	if o.equal(other) {
		return o
	}
	result := o
	result.replacement = result.replacement || other.replacement
	copied := false
	appendSequence := func(sequence *pdfgo.ContentSequence) {
		if sequence != result.sequence && !slices.Contains(result.related, sequence) {
			if !copied {
				result.related = slices.Clone(result.related)
				copied = true
			}
			result.related = append(result.related, sequence)
		}
	}
	appendSequence(other.sequence)
	for _, sequence := range other.related {
		appendSequence(sequence)
	}
	return result
}

// add 记录参与绘制的区段，空区段表示未标记内容
// 入参: sequence 来源区段
func (s *pdfOriginSet) add(sequence *pdfgo.ContentSequence) {
	if !s.started {
		s.origin.sequence, s.started = sequence, true
		return
	}
	if sequence == s.origin.sequence || s.seen[sequence] {
		return
	}
	if s.seen == nil {
		s.seen = make(map[*pdfgo.ContentSequence]bool)
	}
	s.seen[sequence] = true
	s.origin.related = append(s.origin.related, sequence)
}

// setContext 更新并发工作视图当前批次使用的取消Context
// 入参: ctx 新取消Context
func (w *pdfWorkerInput) setContext(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	w.mu.Lock()
	w.ctx = ctx
	w.mu.Unlock()
}

// ReadAt 并发安全地读取PDF原始字节，响应当前工作Context取消
// 入参: data 目标缓冲, offset 文件偏移
// 返回: int 读取字节数, error 读取或取消错误
func (w *pdfWorkerInput) ReadAt(data []byte, offset int64) (int, error) {
	w.mu.RLock()
	ctx := w.ctx
	w.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if w.cache != nil {
		return w.cache.readAt(ctx, data, offset)
	}
	return w.input.ReadAt(data, offset)
}

// close 释放单个工作槽持有的编辑器、阅读器与引用缓存资源
func (w *pdfPageWorker) close() {
	if w == nil {
		return
	}
	if w.importer != nil {
		if w.importer.references != nil {
			w.importer.references.Close()
			w.importer.references = nil
		}
		w.importer.compositePool = nil
		w.importer.localBuf.release()
		w.importer.localBuf = nil
		releasePDFNodeArena(w.importer.nodeArena)
		w.importer.nodeArena = nil
		w.importer.inParallelTiles = nil
		w.importer.activePageWorkers = nil
		w.importer.textItemsScratch = nil
	}
	if w.reader != nil {
		_ = w.reader.Close()
		w.reader = nil
	}
	if w.editor != nil {
		_ = w.editor.Close()
		w.editor = nil
	}
	w.renderer = nil
	w.importer = nil
	w.idMap = nil
}

// newWorker 初始化单个常驻可复用的PDF并行页面转换工作槽
// 入参: p PDF导入会话, ctx 当前取消Context, slot 槽位编号, imgWorkers 单页图像编码并发度, sharedImages 共享图像缓存, sharedFonts 共享字体缓存, sharedThreeD 共享三维模型缓存
// 返回: *pdfPageWorker 初始化完成的工作槽
func (pool *pdfPageWorkerPool) newWorker(p *pdfImport, ctx context.Context, slot, imgWorkers int, sharedImages *pdfSharedImageCache, sharedFonts *pdfSharedFontCache, sharedThreeD *pdfSharedThreeDCache) *pdfPageWorker {
	mainImporter := p.importer
	var workerRenderer *Renderer
	if mainImporter.renderer != nil {
		workerRenderer = newDerivedRenderer(mainImporter.renderer, &Reader{runtime: mainImporter.runtime}, true, true)
	} else {
		workerRenderer = NewRenderer(&Reader{runtime: mainImporter.runtime}, p.options.RendererOptions...)
	}
	workerEditor := NewEditor()
	workerEditor.tempIDPrefix = "w"
	workerEditor.runtime = mainImporter.runtime
	workerEditor.SetRenderBackends(workerRenderer.Backends())
	workerEditor.fontDirs, workerEditor.fontFS = workerRenderer.FontSources()
	workerEditor.fontSourcesCache = workerRenderer.fontSourcesCache
	workerEditor.sharedFontMetrics = workerRenderer.fontMetrics
	workerEditor.sharedGlyphOutlines = workerRenderer.glyphOutlines
	workerEditor.sharedFontPreparations = workerRenderer.fontPreparations
	_, _ = workerEditor.AddPage(1, 1)
	workerImporter := &pdfImporter{
		runtime:              mainImporter.runtime,
		ctx:                  ctx,
		editor:               workerEditor,
		renderer:             workerRenderer,
		rasterDPI:            mainImporter.rasterDPI,
		fastPreview:          mainImporter.fastPreview,
		page:                 -1,
		fontIDs:              map[*pdfgo.Font]string{},
		fonts:                map[*pdfgo.Font]*pdfImportedFont{},
		pages:                mainImporter.pages,
		pageOrder:            mainImporter.pageOrder,
		pageIDs:              mainImporter.pageIDs,
		pageIndexes:          mainImporter.pageIndexes,
		selectedOnly:         mainImporter.selectedOnly,
		sourcePages:          mainImporter.sourcePages,
		workerImageChecksums: make(map[string][32]byte),
		workerFontChecksums:  make(map[string][32]byte),
		compression:          mainImporter.compression,
		imageWorkers:         max(1, imgWorkers),
		sharedImages:         sharedImages,
		sharedFonts:          sharedFonts,
		sharedThreeD:         sharedThreeD,
		compositePool:        mainImporter.ensureCompositePool(),
		localBuf:             &pdfCompositeLocalBuf{},
		nodeArena:            acquirePDFNodeArena(),
		inParallelTiles:      &atomic.Int32{},
		formRefCounts:        mainImporter.formRefCounts,
		recordForms:          true,
		formRecords:          make(map[string]pdfFormRecord),
	}
	var workerWarning func(pdfgo.Diagnostic)
	if !p.options.Strict {
		workerWarning = func(warning pdfgo.Diagnostic) {
			warning.Page = workerImporter.page + 1
			workerImporter.addWarning(warning)
		}
		workerImporter.warning = workerWarning
	}
	workerInput := &pdfWorkerInput{input: p.input, cache: p.inputCache, ctx: ctx}
	workerReader := mainImporter.reader.Fork(pdfgo.ForkOptions{Source: workerInput, Warning: workerWarning, ShapeText: workerImporter.shapePDFText})
	workerImporter.reader = workerReader
	return &pdfPageWorker{
		slot:     slot,
		input:    workerInput,
		reader:   workerReader,
		renderer: workerRenderer,
		editor:   workerEditor,
		importer: workerImporter,
		idMap:    make(map[string]string),
	}
}

// acquire 获取或按需扩展可复用的并发转换工作槽切片，自动重建标脏槽位并刷新Context与资源引用频次
// 入参: p PDF导入会话, ctx 当前取消Context, count 所需槽位数, imgWorkers 单页图像编码并发度, sharedImages 共享图像缓存, sharedFonts 共享字体缓存, sharedThreeD 共享三维模型缓存
// 返回: []*pdfPageWorker 可用的工作槽切片
func (pool *pdfPageWorkerPool) acquire(p *pdfImport, ctx context.Context, count, imgWorkers int, sharedImages *pdfSharedImageCache, sharedFonts *pdfSharedFontCache, sharedThreeD *pdfSharedThreeDCache) []*pdfPageWorker {
	for len(pool.workers) < count {
		slot := len(pool.workers)
		pool.workers = append(pool.workers, pool.newWorker(p, ctx, slot, imgWorkers, sharedImages, sharedFonts, sharedThreeD))
	}
	for i := range count {
		w := pool.workers[i]
		if w == nil || w.dirty.Load() || w.serialOnly || w.editor == nil || w.editor.source != nil {
			if w != nil {
				w.close()
			}
			w = pool.newWorker(p, ctx, i, imgWorkers, sharedImages, sharedFonts, sharedThreeD)
			pool.workers[i] = w
			continue
		}
		w.input.setContext(ctx)
		w.importer.ctx = ctx
		w.importer.imageWorkers = max(1, imgWorkers)
		w.importer.sharedImages = sharedImages
		w.importer.sharedFonts = sharedFonts
		w.importer.sharedThreeD = sharedThreeD
		w.importer.formRefCounts = p.importer.formRefCounts
		w.importer.fastPreview = p.importer.fastPreview
	}
	return pool.workers[:count]
}

// close 关闭并清理池内全部常驻工作槽持有的阅读器、编辑器与缓存资源
func (pool *pdfPageWorkerPool) close() {
	if pool == nil {
		return
	}
	for i, w := range pool.workers {
		w.close()
		pool.workers[i] = nil
	}
	pool.workers = nil
}
