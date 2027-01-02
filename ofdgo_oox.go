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
	"cmp"
	"container/list"
	"context"
	"crypto"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"io"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/gfxgo/svg"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	"github.com/xiaoqidun/ooxgo"
	"github.com/xiaoqidun/pdfgo"
)

// OOXML与OFD物理度量换算基准、光栅分辨率、DOCX块类型、竖排标点模式与共享图像缓存预算常量
const (
	ooxMMPerPt                  = 25.4 / 72.0
	ooxPtPerMM                  = 72.0 / 25.4
	ooxDefaultWidthPt           = 595.28
	ooxDefaultHeightPt          = 841.89
	ooxSVGFallbackDPI           = 300.0
	ooxStampRasterDPI           = 300.0
	ooxDocxBlockLine            = uint8(0)
	ooxDocxBlockTable           = uint8(1)
	ooxDocxBlockImage           = uint8(2)
	ooxDocxBlockShape           = uint8(3)
	ooxDocxBlockMath            = uint8(4)
	ooxDocxBlockChart           = uint8(5)
	ooxVertPunctNormal          = uint8(0)
	ooxVertPunctRotate90        = uint8(1)
	ooxVertPunctTopRight        = uint8(2)
	ooxSharedImageCacheMaxBytes = 64 << 20
	ooxExportImageCacheMaxBytes = 64 << 20
	ooxExportStampCacheMaxBytes = 32 << 20
	ooxMaxColumnBins            = 8192
	ooxXLSXPageLinkPrefix       = "__OFDGO_PAGE_LINK_"
)

// ErrOOXPassword 表示受加密保护的Office文档需要正确的解密口令
var ErrOOXPassword = errors.New("Office password required")

// OOXML复合文档魔数、SVG光栅回退标识、共享无边框常量、默认字体缓存与gfx录制器对象池
var (
	ooxCFBMagic         = [8]byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}
	errOOXSVGFallback   = errors.New("oox svg raster fallback")
	ooxTableBorderNone  = &TableBorder{Style: TableBorderNone}
	defaultOOXFontOnce  sync.Once
	defaultOOXFontCache *ooxgo.FontCache
	ooxGfxRecorderPool  sync.Pool
)

// ooxImportConfig 配置OOXML按需选页下推参数
type ooxImportConfig struct {
	pages     []int
	pageRange string
}

// ooxImportInput 为OOXML随机读取提供支持取消上下文动态切换的封装
type ooxImportInput struct {
	mu    sync.RWMutex
	ctx   context.Context
	input *Input
}

// ooxWarningKey 按部件路径、元素分类与消息文本去重ooxgo非致命诊断条目
type ooxWarningKey struct {
	part    string
	element string
	message string
}

// ooxWarningCollector 线程安全收集并去重ooxgo打开、解析与渲染阶段的非致命诊断信息
type ooxWarningCollector struct {
	mu      sync.Mutex
	seen    map[ooxWarningKey]struct{}
	pending []Diagnostic
}

// ooxFontKey 按字体内容摘要与集合字面索引去重内嵌SFNT字体
type ooxFontKey struct {
	hash  [32]byte
	index int
}

// ooxFontPtrKey 按字体字节首地址、长度与集合字面索引提供O(1)快路径去重键
type ooxFontPtrKey struct {
	ptr   *byte
	size  int
	index int
}

// ooxExtFontKey 按字体族、字重档位与粗斜体样式去重命名外部字体
type ooxExtFontKey struct {
	family string
	weight int
	bold   bool
	italic bool
}

// ooxImportedFont 保存注册至OFD编辑器的字体标识与度量信息
type ooxImportedFont struct {
	id      string
	metrics FontMetrics
}

// ooxCachedImage 缓存已注册OFD图像资源的标识与原始像素尺寸
type ooxCachedImage struct {
	id string
	w  int
	h  int
}

// ooxGroupFrame 保存场景遍历过程中的累计仿射矩阵、累计不透明度与组级视觉效果
type ooxGroupFrame struct {
	matrix  gfxgo.Matrix
	opacity float64
	effects *ooxgo.SceneEffects
}

// ooxClipEntry 保存已变换至页面毫米坐标系的矢量裁剪路径、填充规则与惰性缓存边界和指令串
type ooxClipEntry struct {
	path    gfxgo.Path
	bounds  gfxgo.Rect
	cBox    Box
	abbr    string
	evenOdd bool
	cached  bool
	empty   bool
}

// ooxSingleClipBlock 将单层裁剪的Clips、Clip、ClipArea与PathObject合并为单次连续内存分配
type ooxSingleClipBlock struct {
	clips Clips
	clip  [1]Clip
	area  [1]ClipArea
	path  [1]PathObject
}

// ooxTextObjectBlock 将单TextCode的TextObject与Fill/Stroke布尔标志合并为单次连续内存分配
type ooxTextObjectBlock struct {
	to     TextObject
	tc     [1]TextCode
	fill   bool
	stroke bool
}

// ooxPendingLink 保存页面中待写入标准OFD链接注解的超链接区域与目标
type ooxPendingLink struct {
	box          Box
	uri          string
	targetPage   int
	targetLeftMM float64
	targetTopMM  float64
	hasTargetPos bool
}

// ooxInternalDest 保存内部书签、大纲或命名区域的精确局部页索引与毫米坐标
type ooxInternalDest struct {
	localPage int
	leftMM    float64
	topMM     float64
	hasPos    bool
}

// ooxVertSlot 保存竖排模式下单个字形的纵坐标槽位用于竖排装饰线与着重号对齐
type ooxVertSlot struct {
	r       rune
	topY    float64
	botY    float64
	centerY float64
}

// ooxFontVORGEntry 保存SFNT VORG表中单个字形的垂直原点纵坐标条目
type ooxFontVORGEntry struct {
	gid uint16
	y   int16
}

// ooxFontOTMeta 缓存单套SFNT字体的GSUB竖排替换、GDEF附标类、VORG原点与vmtx顶部边距元数据
type ooxFontOTMeta struct {
	upem           float64
	vertDefault    map[uint16]uint16
	vertByLang     map[string]map[uint16]uint16
	markGlyphs     map[uint16]bool
	hasVORG        bool
	defaultVOrigin int16
	vorgEntries    []ooxFontVORGEntry
	vmtx           []byte
	numVMetrics    int
}

// ooxPlannedGlyph 保存SceneText单个字形预计算后的定位坐标、旋转方向、字体摘要键与彩色图层变换矩阵
type ooxPlannedGlyph struct {
	glyph        *ooxgo.SceneGlyph
	posPt        gfxgo.Point
	advPt        float64
	colorMat     gfxgo.Matrix
	bmpRect      gfxgo.Rect
	fontTag      uint64
	charDir      int
	gid          uint16
	fontIsItalic bool
	hasColor     bool
	hasBitmap    bool
}

// ooxTextGFXColorLayer 保存预变换完成的彩色字形矢量路径及着色画刷
type ooxTextGFXColorLayer struct {
	path  gfxgo.Path
	paint gfxgo.Paint
}

// ooxTextGFXBitmap 保存预解码完成的位图字形表面与目标绘制矩形
type ooxTextGFXBitmap struct {
	surf *gfxgo.Surface
	rect gfxgo.Rect
}

// ooxTextGFXPlan 保存SceneText离屏特效录制所需的预计算字形轮廓、画刷、浮雕阴文标志、彩色层、位图与世界包围盒
type ooxTextGFXPlan struct {
	matPt       gfxgo.Matrix
	worldBounds gfxgo.Rect
	monoPaths   []gfxgo.Path
	fillPaint   gfxgo.Paint
	hasFill     bool
	stroke      *ooxgo.SceneStroke
	strokePaint gfxgo.Paint
	hasStroke   bool
	emboss      bool
	imprint     bool
	fontSize    float64
	colorLayers []ooxTextGFXColorLayer
	bitmaps     []ooxTextGFXBitmap
}

// ooxSVGTarget 实现gfxgo.Target将嵌入式SVG矢量场景直接转换为原生OFD路径与图像对象
type ooxSVGTarget struct {
	ctx       context.Context
	session   *ooxImportSession
	baseMatMM gfxgo.Matrix
	matStack  []gfxgo.Matrix
	opStack   []float64
	clipStack []ooxClipEntry
	clipDepth []int
	objects   []GraphicObject
}

// ooxSVGFontCall 记录SVG文本轮廓字体并发加载时的单飞去重状态
type ooxSVGFontCall struct {
	done     chan struct{}
	outliner FontOutlines
	canceled bool
}

// ooxImportSession 实现DOCX/XLSX/PPTX按页渐进导入与懒加载编辑会话
type ooxImportSession struct {
	input             *Input
	inputReader       *ooxImportInput
	ooxReader         *ooxgo.Reader
	ooxRenderer       *ooxgo.Renderer
	ooxFontCache      *ooxgo.FontCache
	closeFontCache    func()
	metaFontOpts      *ooxgo.FontOptions
	editor            *Editor
	renderer          *Renderer
	runtime           *Runtime
	options           ImportOptions
	cfg               ooxImportConfig
	format            string
	docID             string
	encryptionOptions *EncryptionOptions
	sourcePages       []int
	globalToLocal     map[int]int
	totalPages        int
	selectedOnly      bool
	pageIDs           []string
	bookmarkDests     map[string]ooxInternalDest
	pageFirstDest     map[int]ooxInternalDest
	ready             []bool
	fontsByTag        map[uint64]*ooxImportedFont
	fontTagByPtr      map[ooxFontPtrKey]uint64
	fontTagByHash     map[ooxFontKey]uint64
	fontHashByTag     map[uint64][32]byte
	fontItalicByTag   map[uint64]bool
	fontOTByTag       map[uint64]*ooxFontOTMeta
	fontDigests       *ooxFontDigestCache
	nextFontTag       uint64
	fontKeepMu        *sync.Mutex
	fontKeepOwner     *ooxImportSession
	fontKeepSeen      map[ooxFontPtrKey]struct{}
	fontDataKeep      [][]byte
	fontsByExt        map[ooxExtFontKey]*ooxImportedFont
	imagesByHash      map[[32]byte]ooxCachedImage
	svgFontMu         *sync.Mutex
	svgFontOutlines   map[ooxExtFontKey]FontOutlines
	svgFontFlight     map[ooxExtFontKey]*ooxSVGFontCall
	svgTextResolver   func(context.Context, svg.TextSpan) (gfxgo.Path, error)
	shared            *ooxSharedImportCache
	stage             *ooxPageStage
	curSceneBg        gfxgo.Color
	pendingTables     []tableMetadataItem
	deferTableCommit  bool
	plannedBuf        []ooxPlannedGlyph
	vertSlotsBuf      []ooxVertSlot
	synthGlyphsBuf    []ooxgo.SceneGlyph
	runesBuf          []rune
	dxBuf             []float64
	dyBuf             []float64
	ooxWarnings       *ooxWarningCollector
	report            ImportReport
	syncMu            *sync.RWMutex
	live              *pdfLiveReader
	targetSync        *pdfLiveReader
	err               error
	finished          bool
	transferred       bool
}

// ooxTableRunEmbedKey 记录表格单元格单条Run归属的嵌入字体程序哈希与重定位前原字族
type ooxTableRunEmbedKey struct {
	key      [32]byte
	has      bool
	origFont string
}

// ooxExportTable 保存从OFDGo.Table标引或几何网格识别提取出的页面结构化表格及占用区域
type ooxExportTable struct {
	table              Table
	framePt            gfxgo.Rect
	objectIDs          map[string]bool
	fontNames          map[string]string
	runEmbedKeys       map[[2]int][]ooxTableRunEmbedKey
	runLinkURIs        map[[2]int][]string
	anchors            [][]int
	cellImages         map[[2]int][]ooxExtractedImage
	order              int
	continuedFromPrev  bool
	repeatedHeaderRows int
	semantic           bool
}

// ooxExtractedText 保存从OFD或PDF页面提取出的可编辑文本图元与排版属性（坐标单位pt）
type ooxExtractedText struct {
	embedFontKey    [32]byte
	bounds          gfxgo.Rect
	unrotBounds     gfxgo.Rect
	text            string
	fontFamily      string
	fontAscii       string
	fontEastAsia    string
	linkURI         string
	linkAttachment  string
	artifactRole    string
	origEmbedFam    string
	baselineY       float64
	fontSize        float64
	rotation        float64
	hScale          float64
	linkDest        *Dest
	inlineMath      *ooxExtractedMath
	readDirection   int
	semHeading      int
	semListLevel    int
	order           int
	color           gfxgo.Color
	bold            bool
	italic          bool
	underline       bool
	strikeout       bool
	semList         bool
	isMathFont      bool
	hasEmbedFont    bool
	embedRetargeted bool
}

// ooxExtractedPath 保存从OFD页面提取出的矢量形状、自定义路径或线段图元（坐标单位pt）
type ooxExtractedPath struct {
	bounds      gfxgo.Rect
	preset      string
	path        gfxgo.Path
	custom      bool
	isLine      bool
	p0          gfxgo.Point
	p1          gfxgo.Point
	rotation    float64
	cornerRatio float64
	fill        *ooxgo.ScenePaint
	fillRule    gfxgo.FillRule
	stroke      *ooxgo.SceneStroke
	order       int
}

// ooxExtractedImage 保存从OFD或PDF页面提取出的位图数据、裁剪翻转旋转属性与布局位置（坐标单位pt）
type ooxExtractedImage struct {
	bounds         gfxgo.Rect
	rotation       float64
	flipH          bool
	flipV          bool
	crop           gfxgo.Rect
	presetGeom     string
	adjustValues   map[string]float64
	data           []byte
	format         string
	linkURI        string
	linkDest       *Dest
	linkAttachment string
	isStamp        bool
	order          int
}

// ooxExtractedPage 汇总单页提取出的尺寸、原点偏移、表格、文字、路径、图像、外链与可选原页渲染引用
type ooxExtractedPage struct {
	originX      float64
	originY      float64
	width        float64
	height       float64
	tables       []ooxExportTable
	texts        []ooxExtractedText
	ocrTexts     []ooxExtractedText
	paths        []ooxExtractedPath
	images       []ooxExtractedImage
	comments     []ooxExtractedComment
	links        []PageLink
	renderer     *Renderer
	page         *PageContent
	pageBox      Box
	visualLines  []ooxVisualLine
	linesReady   bool
	clusterCache *ooxPageClusterCache
	compression  CompressionOptions
	fallbackDPI  float64
	ooxExport    OOXExportOptions
	darkPageBg   *gfxgo.Color
}

// ooxLinkPt 保存预转换至页面pt坐标系的页面外链、页内跳转与附件链接热区
type ooxLinkPt struct {
	uri        string
	dest       *Dest
	attachment string
	rect       gfxgo.Rect
}

// ooxPageCollector 实现PageVisitor以单遍遍历OFD页面并提取可编辑结构化图元
type ooxPageCollector struct {
	ctx            context.Context
	renderer       *Renderer
	pageBox        Box
	linksPt        []ooxLinkPt
	links          []PageLink
	preloadedLinks bool
	needExactLinks bool
	tables         []ooxExportTable
	texts          []ooxExtractedText
	invisTexts     []ooxExtractedText
	paths          []ooxExtractedPath
	images         []ooxExtractedImage
	exportCache    *ooxExportSessionCache
	order          int
}

// ooxVisualLine 表示按阅读顺序聚合完成的单行视觉文本片段集合
type ooxVisualLine struct {
	bounds    gfxgo.Rect
	baselineY float64
	items     []ooxExtractedText
	text      string
	fontSize  float64
	boldRatio float64
	minOrder  int
	maxOrder  int
}

// ooxTOCLineResult 缓存目录行解析结果供页面判定与段落生成阶段复用
type ooxTOCLineResult struct {
	parsed     bool
	left       string
	page       string
	isPureDots bool
	isEntry    bool
}

// ooxDocxBlockItem 表示DOCX页面按纵坐标排序的统一流式块（文本行、表格、图片或矢量图形）
type ooxDocxBlockItem struct {
	kind  uint8
	y     float64
	line  *ooxVisualLine
	toc   ooxTOCLineResult
	table *ooxExportTable
	image *ooxExtractedImage
	shape *ooxExtractedPath
	math  *ooxExtractedMath
	chart *ooxExtractedChart
}

// ooxSceneTablePageData 保存单页预提取的按表格标识分组的场景文本与按方向排序的水平和垂直边段
type ooxSceneTablePageData struct {
	textsByTable map[string][]*ooxgo.SceneText
	hSegs        []ooxGridSeg
	vSegs        []ooxGridSeg
}

// ooxPageClusterTextEntry 保存页内可见文字对象及其预计算的页面pt矩阵与包围盒
type ooxPageClusterTextEntry struct {
	to        TextObject
	pagePtMat Matrix
	rectPt    gfxgo.Rect
}

// ooxPageClusterGlyphKey 区分流程图框内文字光栅化缓存中的字体标识、字形编号与毫米字号
type ooxPageClusterGlyphKey struct {
	fontID string
	gid    uint16
	size   uint64
}

// ooxPageClusterFontCache 缓存流程图框内文字光栅化所需的单套字体度量与轮廓接口
type ooxPageClusterFontCache struct {
	metrics  FontMetrics
	outliner FontOutlines
}

// ooxPageClusterCache 缓存同页多流程图集群复用的页内文字索引、字体度量与字形路径
type ooxPageClusterCache struct {
	scanned bool
	entries []ooxPageClusterTextEntry
	fonts   map[string]ooxPageClusterFontCache
	glyphs  map[ooxPageClusterGlyphKey]gfxgo.Path
}

// ooxGridSeg 表示用于几何表格重建的水平或垂直基准线段（坐标单位pt）
type ooxGridSeg struct {
	horiz  bool
	pos    float64
	start  float64
	end    float64
	pathID int
	stroke *ooxgo.SceneStroke
}

// ooxSheetSpan 表示XLSX散落文本行分列与全局X坐标对齐用的逻辑单元格片段
type ooxSheetSpan struct {
	minX     float64
	maxX     float64
	centerX  float64
	fontSize float64
	text     string
	items    []ooxExtractedText
}

// ooxPPTXZItem 表示PPTX页面按原始Z-Order统一归并排序的单个图元引用
type ooxPPTXZItem struct {
	kind  uint8
	order int
	index int
}

// ooxDocxHFLine 保存页眉或页脚单行模板文本、原稿排版样式、制表位及可选分隔线
type ooxDocxHFLine struct {
	text       string
	align      string
	fontFamily string
	fontSize   float64
	bold       bool
	italic     bool
	color      gfxgo.Color
	leftText   string
	midText    string
	rightText  string
	rule       *ooxgo.SceneStroke
	ruleOnTop  bool
}

// ooxDocxHFResult 保存检测出的奇偶页与首页页眉页脚模板、罗马/阿拉伯页码节信息与各页剔除索引
type ooxDocxHFResult struct {
	headerLines      []ooxDocxHFLine
	evenHeaderLines  []ooxDocxHFLine
	footerLines      []ooxDocxHFLine
	evenFooterLines  []ooxDocxHFLine
	differentOddEven bool
	differentFirst   bool
	headerDist       float64
	footerDist       float64
	romanFooterPages map[int]string
	decimalStartPage int
	skipByPage       map[int]map[int]bool
	skipPathsByPage  map[int]map[int]bool
}

// ooxXLSXBlock 表示XLSX单页按Y坐标交错排布的表格或非表格文本段块
type ooxXLSXBlock struct {
	isTable bool
	y       float64
	table   ooxExportTable
	lines   []ooxVisualLine
}

// ooxXLSXRowAnchor 记录XLSX工作表各输出行对应的OFD页面Y坐标区间用于精准图像锚定
type ooxXLSXRowAnchor struct {
	row  int
	minY float64
	maxY float64
}

// ooxSharedFontMetaCall 跨工作Goroutine单飞缓存单套SFNT字体的斜体标志与OpenType元数据
type ooxSharedFontMetaCall struct {
	done     chan struct{}
	isItalic bool
	otMeta   *ooxFontOTMeta
}

// ooxSharedFontParseCall 跨工作Goroutine单飞缓存内嵌SFNT字体的修复、解析与度量结果
type ooxSharedFontParseCall struct {
	done      chan struct{}
	parsed    *FontResource
	parsedSum [32]byte
	metrics   FontMetrics
	err       error
}

// ooxSharedImageCall 跨工作Goroutine单飞缓存无特效非SVG图像的直嵌或紧凑编码结果
type ooxSharedImageCall struct {
	done      chan struct{}
	rawDirect bool
	data      []byte
	format    string
	pngSum    [32]byte
	w         int
	h         int
	err       error
}

// ooxSharedRenderedImgKey 唯一标识跨工作Goroutine单飞复用的SVG或带颜色特效渲染图像
type ooxSharedRenderedImgKey struct {
	origSum [32]byte
	isSVG   bool
	wQ      int
	hQ      int
	dpiQ    int
	effSum  [16]byte
}

// ooxSharedImportCache 跨页面与跨工作Goroutine复用只读字体解析、OpenType元数据与有界图像预处理结果
type ooxSharedImportCache struct {
	mu             sync.Mutex
	fontsMeta      map[ooxFontKey]*ooxSharedFontMetaCall
	fontsParsed    map[ooxFontKey]*ooxSharedFontParseCall
	imagesDirect   map[[32]byte]*ooxSharedImageCall
	imageOrder     [][32]byte
	imagesBytes    int64
	imagesRendered map[ooxSharedRenderedImgKey]*ooxSharedImageCall
	renderedOrder  []ooxSharedRenderedImgKey
	renderedBytes  int64
}

// ooxStagedFont 保存并行导入工作Goroutine暂存的待提交字体资源记录
type ooxStagedFont struct {
	placeholderID string
	embedded      bool
	fontKey       ooxFontKey
	parsed        *FontResource
	parsedSum     [32]byte
	metrics       FontMetrics
	extKey        ooxExtFontKey
}

// ooxStagedImage 保存并行导入工作Goroutine暂存的待提交图像资源记录
type ooxStagedImage struct {
	placeholderID string
	origSum       [32]byte
	pngSum        [32]byte
	data          []byte
	decoded       image.Image
	outFormat     string
	rawDirect     bool
	hasEffects    bool
	w             int
	h             int
}

// ooxPageStage 保存单个并行导入页面的临时字体与图像占位映射表
type ooxPageStage struct {
	fonts  []ooxStagedFont
	images []ooxStagedImage
}

// ooxStagedTable 保存零拷贝ViewPageScene回调内预构建完成的独立语义表格与外接框
type ooxStagedTable struct {
	id    string
	table Table
	frame Box
	valid bool
}

// ooxPageTask 保存并行导入单页生成的OFD图元、预构建表格、外链、资源暂存与诊断增量
type ooxPageTask struct {
	localPage    int
	sceneWidth   float64
	sceneHeight  float64
	objects      []GraphicObject
	objTableIdx  []int
	pendingLinks []ooxPendingLink
	stagedTables []ooxStagedTable
	stage        *ooxPageStage
	report       ImportReport
	err          error
}

// ooxCollectorFontInfo 缓存OFD导出Office期间单套OFD字体的规范化族名、拆分字体名、样式与度量信息
type ooxCollectorFontInfo struct {
	family      string
	asciiF      string
	eaF         string
	bold        bool
	italic      bool
	isMathFont  bool
	metrics     FontMetrics
	glyphBounds FontGlyphBounds
	upem        float64
	ascRatio    float64
	descRatio   float64
}

// ooxExportImageKey 区分OFD导出Office时的图像资源路径、蒙版、透明度、显示像素需求与压缩配置
type ooxExportImageKey struct {
	resPath          string
	maskPath         string
	alpha            uint8
	transparentStamp bool
	targetW          int
	targetH          int
	compMode         CompressionMode
	compLevel        CompressionLevel
	compQuality      int
	compDPI          int
}

// ooxExportImageEntry 缓存OFD导出Office时提取或编码完成的图像字节与格式
type ooxExportImageEntry struct {
	data   []byte
	format string
	ok     bool
}

// ooxExportStampKey 区分OFD导出Office时普通位图、矢量或裁剪签章与压缩精度
type ooxExportStampKey struct {
	digest      [32]byte
	wBits       uint64
	hBits       uint64
	hasClip     bool
	cxBits      uint64
	cyBits      uint64
	cwBits      uint64
	chBits      uint64
	dpi         int
	compMode    CompressionMode
	compLevel   CompressionLevel
	compQuality int
	compDPI     int
	direct      bool
	compat      CompatibilityOptions
}

// ooxExportImageCall 跨工作Goroutine单飞共享单张导出图像的编码结果
type ooxExportImageCall struct {
	done  chan struct{}
	entry ooxExportImageEntry
	err   error
}

// ooxExportStampCall 跨工作Goroutine单飞共享单个签章的编码或光栅化结果
type ooxExportStampCall struct {
	done   chan struct{}
	data   []byte
	format string
	err    error
}

// ooxDocxSizeKey 按取整页面尺寸分组汇总版心边距分位数
type ooxDocxSizeKey struct {
	w int
	h int
}

// ooxDocxPendingTOC 记录内存模式下待后置回填目标标题书签的目录条目定位信息
type ooxDocxPendingTOC struct {
	seq            int
	placeholderURI string
	tocLeft        string
	tocPage        string
}

// ooxDocxEmitter 统一驱动内存WordDocument与流式WordStreamWriter的逐页高保真DOCX版面重建
type ooxDocxEmitter struct {
	sink               ooxDocxSink
	doc                *ooxgo.WordDocument
	bodySize           float64
	outlineLevels      map[string]int
	ooxExport          OOXExportOptions
	totalPages         int
	hasCoverPage       bool
	hf                 ooxDocxHFResult
	runningHeaders     map[int]ooxDocxHFLine
	marginsBySize      map[ooxDocxSizeKey][4]float64
	listMgr            *ooxDocxListManager
	bmIndex            *ooxDocxBookmarkIndex
	pendingTOCs        []ooxDocxPendingTOC
	tocEntrySeq        int
	prevTail           *ooxTableTailSnap
	curSecW            float64
	curSecH            float64
	mLeft              float64
	mRight             float64
	mTop               float64
	mBot               float64
	contentW           float64
	prevPageBottomY    float64
	prevPageContentBot float64
	lastBlockWasTable  bool
	prevPageKind       ooxPageKind
	curRunningHeader   string
	emittedAnySec      bool
	curSecHasBlocks    bool
	headerTextSet      map[string]bool
	footerTextSet      map[string]bool
	headerPatSet       map[string]bool
	footerPatSet       map[string]bool
}

// ooxExportSessionCache 在单次OFD导出Office会话内并发安全跨页缓存字体度量、无改写图像与光栅化印章，并对图像和签章实行字节预算有界淘汰
type ooxExportSessionCache struct {
	fontsMu        sync.RWMutex
	fonts          map[string]ooxCollectorFontInfo
	imagesMu       sync.Mutex
	images         map[ooxExportImageKey]ooxExportImageEntry
	imageOrder     []ooxExportImageKey
	imagesBytes    int64
	imageMaxBytes  int64
	imagesInflight map[ooxExportImageKey]*ooxExportImageCall
	stampsMu       sync.Mutex
	stamps         map[ooxExportStampKey]ooxExportImageEntry
	stampOrder     []ooxExportStampKey
	stampsBytes    int64
	stampMaxBytes  int64
	stampsInflight map[ooxExportStampKey]*ooxExportStampCall
}

// wrapOOXOpenError 将底层OOXML加密或口令错误联合包装为ErrOOXPassword与通用凭据错误
// 入参: err 打开Office文档返回的错误, hasPassword 是否提供了非空口令
// 返回: error 包装后的错误
func wrapOOXOpenError(err error, hasPassword bool) error {
	if errors.Is(err, ooxgo.ErrEncrypted) {
		credErr := ErrCredentialsRequired
		if hasPassword {
			credErr = ErrInvalidCredentials
		}
		return fmt.Errorf("%w: %w: %v", ErrOOXPassword, credErr, err)
	}
	if errors.Is(err, ooxgo.ErrInvalidPassword) {
		return fmt.Errorf("%w: %w: %v", ErrOOXPassword, ErrInvalidCredentials, err)
	}
	return err
}

// ooxFormatString 将ooxgo格式标识映射为ofdgo标准格式常量
// 入参: format ooxgo格式标识
// 返回: string ofdgo标准格式常量
func ooxFormatString(format string) string {
	switch format {
	case ooxgo.FormatDOCX:
		return FormatDOCX
	case ooxgo.FormatXLSX:
		return FormatXLSX
	case ooxgo.FormatPPTX:
		return FormatPPTX
	default:
		return ""
	}
}

// newOOXWarningCollector 创建线程安全的ooxgo非致命诊断收集器
// 返回: *ooxWarningCollector 诊断收集器实例
func newOOXWarningCollector() *ooxWarningCollector {
	return &ooxWarningCollector{
		seen: make(map[ooxWarningKey]struct{}),
	}
}

// ooxDiagnosticToOFD 将ooxgo.Diagnostic转换为标准OFD导入Diagnostic条目
// 入参: diag ooxgo非致命诊断信息
// 返回: Diagnostic 标准OFD诊断条目
func ooxDiagnosticToOFD(diag ooxgo.Diagnostic) Diagnostic {
	stage := strings.TrimSpace(diag.Stage)
	code := strings.TrimSpace(diag.Code)
	element := stage
	if stage != "" && code != "" {
		element = stage + ":" + code
	} else if code != "" {
		element = code
	}
	msg := strings.TrimSpace(diag.Message)
	if msg == "" {
		msg = element
	}
	return Diagnostic{
		Document: 1,
		Part:     strings.TrimSpace(diag.Part),
		Element:  element,
		Message:  msg,
	}
}

// newOOXSharedImportCache 创建跨工作Goroutine复用的只读字体与图像预处理共享缓存
// 返回: *ooxSharedImportCache 共享缓存实例
func newOOXSharedImportCache() *ooxSharedImportCache {
	return &ooxSharedImportCache{
		fontsMeta:      make(map[ooxFontKey]*ooxSharedFontMetaCall),
		fontsParsed:    make(map[ooxFontKey]*ooxSharedFontParseCall),
		imagesDirect:   make(map[[32]byte]*ooxSharedImageCall),
		imagesRendered: make(map[ooxSharedRenderedImgKey]*ooxSharedImageCall),
	}
}

// acquireOOXGfxRecorder 从池中借用或按需创建已重置的gfxgo.Recorder
// 返回: *gfxgo.Recorder 可用录制器
func acquireOOXGfxRecorder() *gfxgo.Recorder {
	if rec, ok := ooxGfxRecorderPool.Get().(*gfxgo.Recorder); ok {
		rec.Reset()
		return rec
	}
	return gfxgo.NewRecorder()
}

// releaseOOXGfxRecorder 重置并归还gfxgo.Recorder至对象池
// 入参: rec 待归还录制器
func releaseOOXGfxRecorder(rec *gfxgo.Recorder) {
	if rec == nil {
		return
	}
	rec.Reset()
	ooxGfxRecorderPool.Put(rec)
}

// ooxImageEffectsFingerprint 计算图像颜色特效参数的128位指纹供共享单飞去重使用
// 入参: eff 图像颜色特效配置
// 返回: [16]byte 特效参数指纹
func ooxImageEffectsFingerprint(eff *ooxgo.SceneImageEffects) [16]byte {
	if eff == nil {
		return [16]byte{}
	}
	raw, err := json.Marshal(eff)
	if err != nil || len(raw) == 0 {
		return [16]byte{}
	}
	return pdfFastHash128(raw)
}

// newOOXExportSessionCache 创建单次OFD导出Office的跨页并发安全字体、图像与签章缓存
// 返回: *ooxExportSessionCache 导出缓存实例
func newOOXExportSessionCache() *ooxExportSessionCache {
	return &ooxExportSessionCache{
		fonts:          make(map[string]ooxCollectorFontInfo),
		images:         make(map[ooxExportImageKey]ooxExportImageEntry),
		imageMaxBytes:  ooxExportImageCacheMaxBytes,
		imagesInflight: make(map[ooxExportImageKey]*ooxExportImageCall),
		stamps:         make(map[ooxExportStampKey]ooxExportImageEntry),
		stampMaxBytes:  ooxExportStampCacheMaxBytes,
		stampsInflight: make(map[ooxExportStampKey]*ooxExportStampCall),
	}
}

// ooxFontTablesCached 提取SFNT或TTC指定字面的表映射，单字面优先命中全局SFNT解析缓存
// 入参: data 字体原始字节, index 集合字面索引, sum 预计算的SHA-256摘要
// 返回: map[string][]byte 字体表映射, error 解析错误
func ooxFontTablesCached(data []byte, index int, sum [32]byte) (map[string][]byte, error) {
	isTTC := len(data) >= 4 && string(data[:4]) == "ttcf"
	if !isTTC && index == 0 {
		if sfnt, err := basefont.ParseSFNTCachedByDigest(sum, data); err == nil && sfnt != nil && len(sfnt.Tables) > 0 {
			return sfnt.Tables, nil
		}
	}
	return basefont.FileTables(data, index)
}

// ooxRemapObjectsResources 原地将并行工作Goroutine生成的占位字体与图像资源ID重映射为编辑器真实资源ID
// 入参: objects 待重映射图元列表, fontMap 字体占位到真实ID映射, imgMap 图像占位到真实ID映射
func ooxRemapObjectsResources(objects []GraphicObject, fontMap, imgMap map[string]string) {
	if len(objects) == 0 || (len(fontMap) == 0 && len(imgMap) == 0) {
		return
	}
	var remapPattern func(pat *Pattern)
	remapPattern = func(pat *Pattern) {
		if pat == nil || len(pat.CellContent.Objects) == 0 {
			return
		}
		ooxRemapObjectsResources(pat.CellContent.Objects, fontMap, imgMap)
	}
	remapFill := func(fc *FillColor) {
		if fc != nil && fc.Pattern != nil {
			remapPattern(fc.Pattern)
		}
	}
	remapStroke := func(sc *StrokeColor) {
		if sc != nil && sc.Pattern != nil {
			remapPattern(sc.Pattern)
		}
	}
	var remapClips func(clips *Clips)
	remapClips = func(clips *Clips) {
		if clips == nil {
			return
		}
		for ci := range clips.Clip {
			for ai := range clips.Clip[ci].Area {
				area := &clips.Clip[ci].Area[ai]
				for pi := range area.Path {
					remapFill(area.Path[pi].FillColor)
					remapStroke(area.Path[pi].StrokeColor)
					remapClips(area.Path[pi].Clips)
				}
				for ti := range area.Text {
					if mapped, ok := fontMap[area.Text[ti].Font]; ok {
						area.Text[ti].Font = mapped
					}
					remapFill(area.Text[ti].FillColor)
					remapStroke(area.Text[ti].StrokeColor)
					remapClips(area.Text[ti].Clips)
				}
			}
		}
	}
	for i := range objects {
		obj := &objects[i]
		if obj.TextObject != nil {
			if mapped, ok := fontMap[obj.TextObject.Font]; ok {
				obj.TextObject.Font = mapped
			}
			remapFill(obj.TextObject.FillColor)
			remapStroke(obj.TextObject.StrokeColor)
			remapClips(obj.TextObject.Clips)
		}
		if obj.ImageObject != nil {
			if mapped, ok := imgMap[obj.ImageObject.ResourceID]; ok {
				obj.ImageObject.ResourceID = mapped
			}
			remapClips(obj.ImageObject.Clips)
		}
		if obj.PathObject != nil {
			remapFill(obj.PathObject.FillColor)
			remapStroke(obj.PathObject.StrokeColor)
			remapClips(obj.PathObject.Clips)
		}
		if obj.CompositeObject != nil {
			remapClips(obj.CompositeObject.Clips)
		}
	}
}

// ooxResolveFontCache 在无自定义字体源时复用Runtime跨文档共享默认字体缓存，存在自定义字体源时构造隔离缓存并返回关闭闭包
// 入参: rt 运行时策略, r 渲染器
// 返回: *ooxgo.FontCache 生效字体缓存, ooxgo.FontOptions 自定义字体选项, bool 是否含自定义字体源, func() 归属调用方的缓存关闭回调（复用共享缓存时为nil）
func ooxResolveFontCache(rt *Runtime, r *Renderer) (*ooxgo.FontCache, ooxgo.FontOptions, bool, func()) {
	if r != nil && (len(r.fontDirs) > 0 || len(r.fontFS) > 0) {
		opts := ooxgo.FontOptions{Lookup: ooxBuildFontLookup(r)}
		fc := ooxgo.NewFontCache(opts)
		var once sync.Once
		return fc, opts, true, func() {
			once.Do(func() {
				_ = fc.Close()
			})
		}
	}
	return rt.ooxDefaultFontCache(), ooxgo.FontOptions{}, false, nil
}

// ooxBuildOpenOptions 组装打开ooxgo.Reader的统一选项切片（含凭据、严格模式、幻灯片/备注/表格选项与字体缓存）
// 入参: rt 运行时策略（可为nil）, input 输入源（用于回退源文件名）, password 解密口令, decrypter 证书私钥解密器, strict 是否严格模式, skipHidden 是否跳过隐藏幻灯片, includeNotes 是否包含备注页, ooxImport Office导入选项, fontCache 共享字体缓存, fontOpts 自定义字体配置, hasCustomFonts 是否启用自定义字体查找, warnings 诊断收集器
// 返回: []ooxgo.ReaderOption 阅读器选项切片
func ooxBuildOpenOptions(rt *Runtime, input *Input, password []byte, decrypter crypto.Decrypter, strict, skipHidden, includeNotes bool, ooxImport OOXImportOptions, fontCache *ooxgo.FontCache, fontOpts ooxgo.FontOptions, hasCustomFonts bool, warnings *ooxWarningCollector) []ooxgo.ReaderOption {
	openOpts := make([]ooxgo.ReaderOption, 0, 18)
	if warnings != nil {
		openOpts = append(openOpts, ooxgo.WithWarning(warnings.add))
	}
	openOpts = append(openOpts, ooxgo.WithSceneOutlineMode(ooxgo.SceneOutlineSkip))
	if len(password) > 0 {
		openOpts = append(openOpts, ooxgo.WithPassword(password))
	}
	if decrypter != nil {
		openOpts = append(openOpts, ooxgo.WithDecryptionKey(decrypter))
	}
	if strict {
		openOpts = append(openOpts, ooxgo.WithStrictValidation(true))
	}
	if skipHidden {
		openOpts = append(openOpts, ooxgo.WithSkipHiddenSlides(true))
	}
	if includeNotes {
		openOpts = append(openOpts, ooxgo.WithIncludeNotesPages(true))
	}
	if ooxImport.ExcelFitToWidth > 0 {
		openOpts = append(openOpts, ooxgo.WithSheetFitToWidth(ooxImport.ExcelFitToWidth))
	}
	if ooxImport.ExcelAutoLandscape {
		openOpts = append(openOpts, ooxgo.WithSheetAutoLandscape(true))
	}
	if ooxImport.ExcelShowGridLines != nil {
		openOpts = append(openOpts, ooxgo.WithSheetShowGridLines(*ooxImport.ExcelShowGridLines))
	}
	if ooxImport.ExcelEvaluateAutoFilter {
		openOpts = append(openOpts, ooxgo.WithSheetEvaluateAutoFilter(true))
	}
	if ooxImport.ExcelEvaluateFormulasOnOpen {
		openOpts = append(openOpts, ooxgo.WithSheetEvaluateFormulasOnOpen(true))
	}
	switch ooxImport.ExcelSheetLayout {
	case OOXSheetLayoutPaged:
		openOpts = append(openOpts, ooxgo.WithSheetLayoutMode(ooxgo.SheetLayoutPaged))
	case OOXSheetLayoutSheet:
		openOpts = append(openOpts, ooxgo.WithSheetLayoutMode(ooxgo.SheetLayoutSheet))
	}
	sourceName := strings.TrimSpace(ooxImport.SourceFileName)
	if sourceName == "" && input != nil {
		sourceName = strings.TrimSpace(input.path)
	}
	if sourceName != "" {
		openOpts = append(openOpts, ooxgo.WithSourceFileName(sourceName))
	}
	if len(ooxImport.SheetFilter) > 0 {
		openOpts = append(openOpts, ooxgo.WithSheetFilter(ooxImport.SheetFilter...))
	}
	if mode := strings.TrimSpace(ooxImport.RevisionMode); mode != "" {
		openOpts = append(openOpts, ooxgo.WithRevisionMode(mode))
	}
	if ooxImport.ShowComments != nil {
		openOpts = append(openOpts, ooxgo.WithShowComments(*ooxImport.ShowComments))
	}
	if hasCustomFonts {
		openOpts = append(openOpts, ooxgo.WithFonts(fontOpts))
	}
	if fontCache != nil {
		openOpts = append(openOpts, ooxgo.WithFontCache(fontCache))
	}
	return openOpts
}

// ooxLayoutWorkers 结合当前转换池与运行时并发策略计算透传给ooxgo的布局工作协程数
// 入参: ctx 转换上下文, rt 运行时策略（可为nil）
// 返回: int 布局并发数
func ooxLayoutWorkers(ctx context.Context, rt *Runtime) int {
	if runtime.GOOS == "js" || runtime.GOARCH == "wasm" {
		return 1
	}
	workers := conversionWorkers(ctx)
	if rt != nil {
		if rp := rt.parallelism(); rp > 0 && rp < workers {
			workers = rp
		}
	}
	return max(1, workers)
}

// ooxOpenTuningOptions 生成透传给ooxgo.OpenContext的只读零拷贝与布局并发度性能选项（不透传WithMaxPages截断整份文档）
// 入参: ctx 取消上下文, rt 运行时策略, readOnly 是否保证不修改返回模型与场景
// 返回: []ooxgo.ReaderOption 性能调优选项切片
func ooxOpenTuningOptions(ctx context.Context, rt *Runtime, readOnly bool) []ooxgo.ReaderOption {
	opts := make([]ooxgo.ReaderOption, 0, 2)
	if readOnly {
		opts = append(opts, ooxgo.WithZeroCopyReadOnly(true))
	}
	if workers := ooxLayoutWorkers(ctx, rt); workers > 0 {
		opts = append(opts, ooxgo.WithLayoutWorkers(workers))
	}
	return opts
}

// ooxWarnMacros 在Office文档包含VBA宏时记录安全跳过诊断警告
// 入参: rd ooxgo阅读器, warnings 诊断收集器
func ooxWarnMacros(rd *ooxgo.Reader, warnings *ooxWarningCollector) {
	if rd != nil && warnings != nil && rd.HasMacros() {
		warnings.add(ooxgo.Diagnostic{
			Part:    "vbaProject",
			Message: "文档包含VBA宏，已按安全原则跳过宏执行",
		})
	}
}

// ooxCollectSignatures 提取并按需校验OOXML数字签名、证书链与吊销状态摘要列表
// 入参: ctx 取消上下文, rd 已打开的ooxgo阅读器, verifyOpts 可选X.509证书链校验选项, revocationVerifier 可选证书吊销校验回调
// 返回: []ImportedSignature 导入签名摘要切片
func ooxCollectSignatures(ctx context.Context, rd *ooxgo.Reader, verifyOpts *x509.VerifyOptions, revocationVerifier OOXRevocationCheckFunc) []ImportedSignature {
	if rd == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var sigs []ooxgo.DigitalSignatureInfo
	var err error
	certChainVerified := verifyOpts != nil
	if certChainVerified || revocationVerifier != nil {
		var ooxRev ooxgo.RevocationCheckFunc
		if revocationVerifier != nil {
			ooxRev = func(rCtx context.Context, req ooxgo.RevocationCheckRequest) error {
				err := revocationVerifier(rCtx, OOXRevocationRequest{
					Cert:          req.Cert,
					Chain:         req.Chain,
					EmbeddedCRLs:  req.EmbeddedCRLs,
					EmbeddedOCSPs: req.EmbeddedOCSPs,
					SigningTime:   req.SigningTime,
					TimestampTime: req.TimestampTime,
					XAdESLevel:    req.XAdESLevel,
				})
				if err == nil {
					return nil
				}
				if errors.Is(err, ErrOOXCertRevoked) && !errors.Is(err, ooxgo.ErrCertRevoked) {
					return fmt.Errorf("%w: %w", ooxgo.ErrCertRevoked, err)
				}
				if errors.Is(err, ErrOOXRevocationUnknown) && !errors.Is(err, ooxgo.ErrRevocationUnknown) {
					return fmt.Errorf("%w: %w", ooxgo.ErrRevocationUnknown, err)
				}
				return err
			}
		}
		sigs, err = rd.VerifyDigitalSignaturesWithOptionsContext(ctx, ooxgo.DigitalSignatureVerifyOptions{
			X509:             verifyOpts,
			VerifyRevocation: ooxRev,
		})
	} else {
		sigs, err = rd.DigitalSignatures()
	}
	if err != nil || len(sigs) == 0 {
		return nil
	}
	out := make([]ImportedSignature, 0, len(sigs))
	for _, ds := range sigs {
		signer := strings.TrimSpace(ds.Signer)
		if signer == "" {
			signer = strings.TrimSpace(ds.Subject)
		}
		revErrStr := ""
		if ds.RevocationErr != nil && !errors.Is(ds.RevocationErr, ooxgo.ErrRevocationNotChecked) {
			revErrStr = ds.RevocationErr.Error()
		}
		out = append(out, ImportedSignature{
			PartPath:          ds.PartPath,
			Valid:             ds.Valid,
			Signer:            signer,
			SignTime:          ds.SignedAt,
			XAdESLevel:        ds.XAdESLevel,
			SetupID:           ds.SetupID,
			CertChainVerified: certChainVerified,
			CertChainValid:    certChainVerified && ds.CertChainValid,
			CertVerifyError:   ds.CertVerifyError,
			RevocationChecked: ds.RevocationChecked,
			RevocationError:   revErrStr,
			TimestampValid:    ds.TimestampValid,
			TimestampTime:     ds.TimestampTime,
			Comments:          ds.SignatureComments,
			Purpose:           ds.SignaturePurpose,
			Error:             ds.Error,
		})
	}
	return out
}

// newOOXImport 建立Office文档页面索引、元数据与书签大纲，不提前转换页面图元
// 入参: ctx 取消上下文, input 调用方持有的随机输入源, options 导入选项
// 返回: *ooxImportSession 渐进导入会话, error 读取、解密或校验错误
func newOOXImport(ctx context.Context, input *Input, options ImportOptions) (*ooxImportSession, error) {
	return newOOXImportWithConfig(ctx, input, options, ooxImportConfig{})
}

// importOOXForConvert 在Convert路径下前置校验页码并按需下推至OOXML导入，跳过未选页转换
// 入参: ctx 取消上下文, input 随机输入源, options 导入选项, pages 零基页索引, pageRange 一基页码表达式
// 返回: *Editor 编辑文档, ImportReport 导入报告, bool 是否已下推完成选页, error 导入或页码校验错误
func importOOXForConvert(ctx context.Context, input *Input, options ImportOptions, pages []int, pageRange string) (*Editor, ImportReport, bool, error) {
	hasSelection := len(pages) > 0 || strings.TrimSpace(pageRange) != ""
	session, err := newOOXImportWithConfig(ctx, input, options, ooxImportConfig{
		pages:     pages,
		pageRange: pageRange,
	})
	if err != nil {
		return nil, ImportReport{}, hasSelection, err
	}
	defer session.Close()
	editor, report, err := session.Finish(ctx)
	return editor, report, hasSelection, err
}

// newOOXImportWithConfig 建立Office文档导入会话并支持按需选页下推
// 入参: ctx 取消上下文, input 调用方持有的随机输入源, options 导入选项, cfg 选页配置
// 返回: *ooxImportSession 渐进导入会话, error 读取、解密或初始化错误
func newOOXImportWithConfig(ctx context.Context, input *Input, options ImportOptions, cfg ooxImportConfig) (*ooxImportSession, error) {
	if options.Runtime == nil {
		options.Runtime, _ = NewRuntime(RuntimeOptions{})
	}
	ctx = options.Runtime.context(ctx)
	if input == nil || input.Size() <= 0 {
		return nil, fmt.Errorf("missing Office source")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := options.Compression.Validate(); err != nil {
		return nil, err
	}
	if !finite(options.FallbackRasterDPI) || options.FallbackRasterDPI < 0 {
		return nil, fmt.Errorf("invalid Office fallback raster DPI")
	}
	if options.DocumentIndex != 0 {
		return nil, fmt.Errorf("Office input does not support document index")
	}
	keep := false
	renderer := NewRenderer(&Reader{runtime: options.Runtime}, options.RendererOptions...)
	defer func() {
		if !keep {
			_ = renderer.Close()
		}
	}()
	if err := renderer.compatibility.Validate(); err != nil {
		return nil, err
	}
	options.OOXImport = cloneOOXImportOptions(options.OOXImport)
	options.Password = slices.Clone(options.Password)
	var decrypter crypto.Decrypter
	if options.Credentials != nil {
		if len(options.Password) == 0 && len(options.Credentials.Password) > 0 {
			options.Password = slices.Clone(options.Credentials.Password)
		}
		if options.Credentials.Decrypter != nil {
			decrypter = options.Credentials.Decrypter
		}
	}
	defer func() {
		if !keep {
			clear(options.Password)
		}
	}()
	progress := editorProgress(options.OnProgress).withContext(ctx)
	if err := progress.report("open", 0, 0); err != nil {
		return nil, err
	}
	inputReader := &ooxImportInput{ctx: ctx, input: input}
	warnings := newOOXWarningCollector()
	fontCache, fontOpts, hasCustomFonts, closeFontCache := ooxResolveFontCache(options.Runtime, renderer)
	defer func() {
		if !keep && closeFontCache != nil {
			closeFontCache()
		}
	}()
	openOpts := ooxBuildOpenOptions(options.Runtime, input, options.Password, decrypter, options.Strict, options.SkipHiddenSlides, options.OOXImport.IncludeNotesSlides, options.OOXImport, fontCache, fontOpts, hasCustomFonts, warnings)
	openOpts = append(openOpts, ooxOpenTuningOptions(ctx, options.Runtime, true)...)
	ooxReader, err := ooxgo.OpenContext(ctx, inputReader, input.Size(), openOpts...)
	if err != nil {
		return nil, wrapOOXOpenError(err, len(options.Password) > 0 || decrypter != nil)
	}
	defer func() {
		if !keep {
			_ = ooxReader.Close()
		}
	}()
	ooxRenderer, err := ooxgo.NewRenderer(ooxReader, ooxgo.RenderOptions{
		SceneOutlineMode: ooxgo.SceneOutlineSkip,
	})
	if err != nil {
		return nil, err
	}
	defer func() {
		if !keep {
			_ = ooxRenderer.Close()
		}
	}()
	totalPages, err := ooxReader.PageCount(ctx)
	if err != nil {
		return nil, fmt.Errorf("read Office page count: %w", err)
	}
	if totalPages <= 0 {
		return nil, fmt.Errorf("Office document contains no pages")
	}
	hasSelection := len(cfg.pages) > 0 || strings.TrimSpace(cfg.pageRange) != ""
	indices, err := resolveConvertPageIndices(totalPages, cfg.pages, cfg.pageRange)
	if err != nil {
		return nil, err
	}
	editor := NewEditor()
	defer func() {
		if !keep {
			_ = editor.Close()
		}
	}()
	editor.runtime = options.Runtime
	editor.SetCompatibility(renderer.Compatibility())
	editor.setBackendState(renderer.backendState)
	editor.fontDirs, editor.fontFS = renderer.FontSources()
	editor.fontSourcesCache = renderer.fontSourcesCache
	actualFormat := ooxFormatString(ooxReader.Format())
	if actualFormat == "" {
		actualFormat = FormatDOCX
	}
	sourcePages := slices.Clone(indices)
	if err := progress.report("pages", 0, len(sourcePages)); err != nil {
		return nil, err
	}
	globalToLocal := make(map[int]int, len(sourcePages))
	pageIDs := make([]string, len(sourcePages))
	for i, srcIdx := range sourcePages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		wPt, hPt, sErr := ooxRenderer.PageSize(ctx, srcIdx)
		if sErr != nil || !finite(wPt) || !finite(hPt) || wPt <= 0 || hPt <= 0 {
			wPt, hPt = ooxDefaultWidthPt, ooxDefaultHeightPt
		}
		if _, err := editor.AddPage(wPt*ooxMMPerPt, hPt*ooxMMPerPt); err != nil {
			return nil, err
		}
		pageIDs[i] = editor.pages[i].ID
		globalToLocal[srcIdx] = i
		if err := progress.report("pages", i+1, len(sourcePages)); err != nil {
			return nil, err
		}
	}
	ooxWarnMacros(ooxReader, warnings)
	if props, err := ooxReader.Properties(); err == nil {
		applyOOXProperties(&editor.Info, props)
	}
	fontDigests := options.Runtime.ooxFontDigestCache()
	if hasCustomFonts {
		fontDigests = newOOXFontDigestCache()
	}
	importedSigs := ooxCollectSignatures(ctx, ooxReader, options.OOXImport.SignatureVerifyOptions, options.OOXImport.SignatureRevocationVerifier)
	session := &ooxImportSession{
		input:           input,
		inputReader:     inputReader,
		ooxReader:       ooxReader,
		ooxRenderer:     ooxRenderer,
		ooxFontCache:    fontCache,
		closeFontCache:  closeFontCache,
		metaFontOpts:    &fontOpts,
		editor:          editor,
		renderer:        renderer,
		runtime:         options.Runtime,
		options:         options,
		cfg:             cfg,
		format:          actualFormat,
		docID:           editor.Info.DocID,
		sourcePages:     sourcePages,
		globalToLocal:   globalToLocal,
		totalPages:      totalPages,
		selectedOnly:    hasSelection && len(indices) < totalPages,
		pageIDs:         pageIDs,
		bookmarkDests:   make(map[string]ooxInternalDest),
		pageFirstDest:   make(map[int]ooxInternalDest),
		ready:           make([]bool, len(sourcePages)),
		fontsByTag:      make(map[uint64]*ooxImportedFont),
		fontTagByPtr:    make(map[ooxFontPtrKey]uint64),
		fontTagByHash:   make(map[ooxFontKey]uint64),
		fontHashByTag:   make(map[uint64][32]byte),
		fontItalicByTag: make(map[uint64]bool),
		fontOTByTag:     make(map[uint64]*ooxFontOTMeta),
		fontDigests:     fontDigests,
		fontKeepMu:      &sync.Mutex{},
		fontKeepSeen:    make(map[ooxFontPtrKey]struct{}),
		fontsByExt:      make(map[ooxExtFontKey]*ooxImportedFont),
		imagesByHash:    make(map[[32]byte]ooxCachedImage),
		svgFontMu:       &sync.Mutex{},
		svgFontOutlines: make(map[ooxExtFontKey]FontOutlines),
		svgFontFlight:   make(map[ooxExtFontKey]*ooxSVGFontCall),
		shared:          newOOXSharedImportCache(),
		ooxWarnings:     warnings,
		report:          ImportReport{InputFormat: actualFormat, Documents: 1, Signatures: importedSigs},
		syncMu:          &sync.RWMutex{},
	}
	session.fontKeepOwner = session
	if err := session.importOutlines(ctx); err != nil {
		return nil, err
	}
	if err := session.importAnnotationsAndBookmarks(ctx); err != nil {
		return nil, err
	}
	if err := session.importEmbeddedObjects(ctx); err != nil {
		return nil, err
	}
	session.drainOOXWarnings()
	if err := progress.report("convert", 0, len(sourcePages)); err != nil {
		return nil, err
	}
	keep = true
	return session, nil
}

// ooxSFNTWeightAndItalicFromTables 从已拆解的SFNT表映射解析OS/2字重与斜体标记
// 入参: tables 字体表映射
// 返回: int 字重值（默认400）, bool 是否为斜体
func ooxSFNTWeightAndItalicFromTables(tables map[string][]byte) (int, bool) {
	bold, italic := sfntTableStyleFlags(tables)
	weight := 400
	if os2 := tables["OS/2"]; len(os2) >= 6 {
		if w := int(binary.BigEndian.Uint16(os2[4:6])); w >= 100 && w <= 1000 {
			weight = w
		}
	} else if bold {
		weight = 700
	}
	return weight, italic
}

// ooxBuildFontLookup 将Renderer配置的自定义字体目录与字体文件系统桥接为ooxgo.FontLookupFunc，带singleflight、目录排序缓存、有界LRU及磁盘懒读cmap
// 入参: r 配置了自定义字体源的渲染器
// 返回: ooxgo.FontLookupFunc 字体查找回调
func ooxBuildFontLookup(r *Renderer) ooxgo.FontLookupFunc {
	type loadedFont struct {
		key      fontSourceKey
		data     []byte
		sfnt     *basefont.SFNT
		weight   int
		italic   bool
		isTTC    bool
		lazyOnly bool
		cost     int64
	}
	type loadedFontCall struct {
		done  chan struct{}
		entry *loadedFont
	}
	type customMatchKey struct {
		name   string
		bold   bool
		italic bool
	}
	const (
		maxLookupEntries = 64
		maxLookupBytes   = 64 << 20
		maxMatchEntries  = 256
	)
	var mu sync.Mutex
	cache := make(map[fontSourceKey]*list.Element, 32)
	order := list.New()
	var usedBytes int64
	inflight := make(map[fontSourceKey]*loadedFontCall)
	var matchMu sync.RWMutex
	matchCache := make(map[customMatchKey][]fontSource, 32)
	evictLocked := func() {
		for order.Len() > maxLookupEntries || usedBytes > maxLookupBytes {
			back := order.Back()
			if back == nil {
				break
			}
			ent := back.Value.(*loadedFont)
			order.Remove(back)
			delete(cache, ent.key)
			usedBytes -= ent.cost
		}
	}
	loadKey := func(key fontSourceKey) *loadedFont {
		mu.Lock()
		if elem, ok := cache[key]; ok {
			order.MoveToFront(elem)
			ent := elem.Value.(*loadedFont)
			mu.Unlock()
			return ent
		}
		if call, ok := inflight[key]; ok {
			mu.Unlock()
			<-call.done
			return call.entry
		}
		call := &loadedFontCall{done: make(chan struct{})}
		inflight[key] = call
		mu.Unlock()
		var entry *loadedFont
		if key.kind == fontSourceFile {
			if lazySFNT, _, lErr := basefont.OpenSFNTFileLazy(context.Background(), key.name, key.face); lErr == nil && lazySFNT != nil {
				w, it := 400, false
				tbls := make(map[string][]byte, 2)
				if os2, err := lazySFNT.ReadTable("OS/2"); err == nil && len(os2) > 0 {
					tbls["OS/2"] = os2
				}
				if head, err := lazySFNT.ReadTable("head"); err == nil && len(head) > 0 {
					tbls["head"] = head
				}
				if len(tbls) > 0 {
					w, it = ooxSFNTWeightAndItalicFromTables(tbls)
				}
				entry = &loadedFont{
					key:      key,
					sfnt:     lazySFNT,
					weight:   w,
					italic:   it,
					isTTC:    strings.EqualFold(filepath.Ext(key.name), ".ttc") || strings.EqualFold(filepath.Ext(key.name), ".otc"),
					lazyOnly: true,
					cost:     64 << 10,
				}
			}
		}
		if entry == nil {
			data, err := r.readFontSourceKey(key)
			if err == nil && len(data) > 0 {
				isTTC := len(data) >= 4 && string(data[:4]) == "ttcf"
				var sfnt *basefont.SFNT
				w, it := 400, false
				if !isTTC {
					if parsed, pErr := basefont.ParseSFNTCached(data); pErr == nil && parsed != nil {
						sfnt = parsed
						if len(parsed.Tables) > 0 {
							w, it = ooxSFNTWeightAndItalicFromTables(parsed.Tables)
						}
					}
				} else if tables, tErr := basefont.FileTables(data, key.face); tErr == nil {
					sfnt, _ = basefont.ParseSFNTTables(tables)
					w, it = ooxSFNTWeightAndItalicFromTables(tables)
				}
				entry = &loadedFont{key: key, data: data, sfnt: sfnt, weight: w, italic: it, isTTC: isTTC, cost: int64(len(data)) + 4096}
			} else {
				entry = &loadedFont{key: key, weight: 400, cost: 256}
			}
		}
		call.entry = entry
		mu.Lock()
		if _, exists := cache[key]; !exists {
			elem := order.PushFront(entry)
			cache[key] = elem
			usedBytes += entry.cost
			evictLocked()
		}
		if inflight[key] == call {
			delete(inflight, key)
		}
		mu.Unlock()
		close(call.done)
		return entry
	}
	loadEntryData := func(entry *loadedFont) ([]byte, int) {
		if entry == nil {
			return nil, 0
		}
		if len(entry.data) > 0 {
			faceIdx := 0
			if entry.isTTC {
				faceIdx = entry.key.face
			}
			return entry.data, faceIdx
		}
		if !entry.lazyOnly {
			return nil, 0
		}
		data, err := r.readFontSourceKey(entry.key)
		if err != nil || len(data) == 0 {
			return nil, 0
		}
		isTTC := len(data) >= 4 && string(data[:4]) == "ttcf"
		faceIdx := 0
		if isTTC {
			faceIdx = entry.key.face
		}
		if int64(len(data)) <= maxLookupBytes/2 {
			mu.Lock()
			if elem, ok := cache[entry.key]; ok {
				ent := elem.Value.(*loadedFont)
				if len(ent.data) == 0 {
					ent.data = data
					ent.isTTC = isTTC
					ent.lazyOnly = false
					delta := int64(len(data))
					ent.cost += delta
					usedBytes += delta
					order.MoveToFront(elem)
					evictLocked()
				}
			}
			mu.Unlock()
		}
		return data, faceIdx
	}
	collectCustom := func(names []string, bold, italic bool) []fontSource {
		singleName := ""
		if len(names) == 1 {
			singleName = names[0]
		}
		if len(names) <= 1 {
			mk := customMatchKey{name: singleName, bold: bold, italic: italic}
			matchMu.RLock()
			if cached, hit := matchCache[mk]; hit {
				matchMu.RUnlock()
				return cached
			}
			matchMu.RUnlock()
		}
		var sources []fontSource
		seen := make(map[fontSourceKey]bool)
		for _, dir := range r.fontDirs {
			for _, match := range r.matchFontFiles(dir, names, bold, italic) {
				sources = appendFontSource(sources, seen, fontSource{kind: fontSourceFile, name: match.Name, face: match.Face, exact: match.Rank == basefont.MatchExact, priority: min(match.Priority, 0)})
			}
		}
		for idx := range r.fontFS {
			for _, match := range r.matchFontFS(idx, names, bold, italic) {
				sources = appendFontSource(sources, seen, fontSource{kind: fontSourceFS, index: idx, name: match.Name, face: match.Face, exact: match.Rank == basefont.MatchExact, priority: min(match.Priority, 0)})
			}
		}
		sortFontSources(sources)
		if len(names) <= 1 {
			mk := customMatchKey{name: singleName, bold: bold, italic: italic}
			matchMu.Lock()
			if len(matchCache) >= maxMatchEntries {
				clear(matchCache)
			}
			matchCache[mk] = sources
			matchMu.Unlock()
		}
		return sources
	}
	return func(q ooxgo.FontQuery) ([]byte, int, error) {
		var names []string
		if fam := strings.TrimSpace(q.Family); fam != "" {
			names = []string{fam}
		}
		wantWeight := q.Weight
		if wantWeight <= 0 {
			if q.Bold {
				wantWeight = 700
			} else {
				wantWeight = 400
			}
		}
		wantBold := q.Bold || wantWeight >= 600
		tryList := func(sources []fontSource, requireRune bool) ([]byte, int, bool) {
			var bestEntry *loadedFont
			bestScore := 1 << 30
			for _, src := range sources {
				key := fontSourceKey{kind: src.kind, index: src.index, face: src.face, name: src.name}
				entry := loadKey(key)
				if len(entry.data) == 0 && !entry.lazyOnly {
					continue
				}
				if requireRune && q.Rune != 0 && entry.sfnt != nil && entry.sfnt.GlyphIndex(q.Rune) == 0 {
					continue
				}
				if q.Weight <= 0 {
					if data, faceIdx := loadEntryData(entry); len(data) > 0 {
						return data, faceIdx, true
					}
					continue
				}
				diff := entry.weight - wantWeight
				if diff < 0 {
					diff = -diff
				}
				score := diff
				if !src.exact {
					score += 2000
				}
				if entry.italic != q.Italic {
					score += 500
				}
				if score < bestScore {
					bestScore = score
					bestEntry = entry
					if score == 0 {
						break
					}
				}
			}
			if bestEntry != nil {
				if data, faceIdx := loadEntryData(bestEntry); len(data) > 0 {
					return data, faceIdx, true
				}
			}
			return nil, 0, false
		}
		if len(names) > 0 {
			matched := collectCustom(names, wantBold, q.Italic)
			if q.Weight > 0 {
				alt := collectCustom(names, !wantBold, q.Italic)
				seen := make(map[fontSourceKey]bool, len(matched))
				for _, s := range matched {
					seen[fontSourceKey{kind: s.kind, index: s.index, face: s.face, name: s.name}] = true
				}
				combined := make([]fontSource, 0, len(matched)+len(alt))
				combined = append(combined, matched...)
				for _, s := range alt {
					k := fontSourceKey{kind: s.kind, index: s.index, face: s.face, name: s.name}
					if !seen[k] {
						seen[k] = true
						combined = append(combined, s)
					}
				}
				matched = combined
			}
			if data, idx, ok := tryList(matched, q.Rune != 0); ok {
				return data, idx, nil
			}
		}
		if q.Rune != 0 {
			allCustom := collectCustom(nil, wantBold, q.Italic)
			if data, idx, ok := tryList(allCustom, true); ok {
				return data, idx, nil
			}
		}
		return nil, 0, nil
	}
}

// ooxCustomPropValueString 将OOXML自定义属性值格式化为OFD CustomData字符串文本
// 入参: v 自定义属性原始值
// 返回: string 格式化后的文本值
func ooxCustomPropValueString(v any) string {
	switch val := v.(type) {
	case nil:
		return ""
	case string:
		return val
	case bool:
		return strconv.FormatBool(val)
	case int:
		return strconv.Itoa(val)
	case int32:
		return strconv.FormatInt(int64(val), 10)
	case int64:
		return strconv.FormatInt(val, 10)
	case uint32:
		return strconv.FormatUint(uint64(val), 10)
	case uint64:
		return strconv.FormatUint(val, 10)
	case float32:
		return strconv.FormatFloat(float64(val), 'g', -1, 32)
	case float64:
		return strconv.FormatFloat(val, 'g', -1, 64)
	case time.Time:
		return val.Format(time.RFC3339)
	default:
		return fmt.Sprint(val)
	}
}

// applyOOXProperties 将ooxgo.DocumentProperties元数据映射写入OFD DocInfo
// 入参: info 目标OFD文档信息, props 源OOXML属性
func applyOOXProperties(info *DocInfo, props ooxgo.DocumentProperties) {
	if info == nil {
		return
	}
	if v := strings.TrimSpace(props.Title); v != "" {
		info.Title = v
	}
	if v := strings.TrimSpace(props.Creator); v != "" {
		info.Author = v
	}
	if v := strings.TrimSpace(props.Subject); v != "" {
		info.Subject = v
	}
	if v := strings.TrimSpace(props.Description); v != "" {
		info.Abstract = v
	}
	if v := strings.TrimSpace(props.Application); v != "" {
		info.Creator = v
		info.CreatorVersion = strings.TrimSpace(props.AppVersion)
	}
	if v := strings.TrimSpace(props.Category); v != "" {
		info.DocUsage = v
	}
	if v := xpsCoreDate(props.Created); v != "" {
		info.CreationDate = v
	}
	if v := xpsCoreDate(props.Modified); v != "" {
		info.ModDate = v
	}
	if raw := strings.TrimSpace(props.Keywords); raw != "" {
		var keywords []string
		for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ';' || r == '，' || r == '；' }) {
			if kw := strings.TrimSpace(part); kw != "" {
				keywords = append(keywords, kw)
			}
		}
		if len(keywords) > 0 {
			info.Keywords = keywords
		}
	}
	if len(props.Custom) > 0 {
		var custom []CustomData
		indexByName := make(map[string]int, len(props.Custom))
		if info.CustomDatas != nil && len(info.CustomDatas.CustomData) > 0 {
			for _, existing := range info.CustomDatas.CustomData {
				name := strings.TrimSpace(existing.Name)
				if name == "" {
					continue
				}
				if idx, ok := indexByName[name]; ok {
					custom[idx].Value = existing.Value
				} else {
					indexByName[name] = len(custom)
					custom = append(custom, CustomData{Name: name, Value: existing.Value})
				}
			}
		}
		for _, cp := range props.Custom {
			name := strings.TrimSpace(cp.Name)
			if name == "" {
				continue
			}
			val := ooxCustomPropValueString(cp.Value)
			if idx, ok := indexByName[name]; ok {
				custom[idx].Value = val
			} else {
				indexByName[name] = len(custom)
				custom = append(custom, CustomData{Name: name, Value: val})
			}
		}
		if len(custom) > 0 {
			info.CustomDatas = &CustomDatas{CustomData: custom}
		}
	}
}

// ooxWordBlocksPlainText 提取WordBlock切片的纯文本内容供批注导入汇总
// 入参: blocks 段落或表格块切片
// 返回: string 拼接后的纯文本
func ooxWordBlocksPlainText(blocks []ooxgo.WordBlock) string {
	var sb strings.Builder
	for _, blk := range blocks {
		if blk.Paragraph == nil {
			continue
		}
		if sb.Len() > 0 {
			sb.WriteByte('\n')
		}
		for _, r := range blk.Paragraph.Runs {
			sb.WriteString(r.Text)
		}
	}
	return strings.TrimSpace(sb.String())
}

// ooxNormalizeAnnotDate 将ISO或Office批注时间戳裁剪为标准OFD日期串YYYY-MM-DD
// 入参: raw 原始时间字符串
// 返回: string OFD规范日期串，解析失败返回空串
func ooxNormalizeAnnotDate(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' {
		return s[:10]
	}
	return ""
}

// ooxNormalizeISODateTime 将PDF日期、OFD纯日期与常见时间串统一规范化为合法ISO8601(xsd:dateTime)字符串
// 入参: raw 原始日期时间字符串
// 返回: string 合法ISO8601时间串，无法解析时返回空串
func ooxNormalizeISODateTime(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "D:") {
		if t, err := pdfgo.ParseDate(s); err == nil && t.Year() >= 1 && t.Year() <= 9999 {
			return t.Format(time.RFC3339)
		}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05 -0700"} {
		if t, err := time.Parse(layout, s); err == nil && t.Year() >= 1 && t.Year() <= 9999 {
			return t.Format(time.RFC3339)
		}
	}
	for _, layout := range []string{
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006/01/02 15:04:05",
		"2006/01/02 15:04",
	} {
		if t, err := time.Parse(layout, s); err == nil && t.Year() >= 1 && t.Year() <= 9999 {
			return t.UTC().Format(time.RFC3339)
		}
	}
	for _, layout := range []string{"2006-01-02", "2006/01/02", "2006.01.02", "20060102"} {
		if t, err := time.Parse(layout, s); err == nil && t.Year() >= 1 && t.Year() <= 9999 {
			return t.UTC().Format("2006-01-02T00:00:00Z")
		}
	}
	if t, err := pdfgo.ParseDate(s); err == nil && t.Year() >= 1 && t.Year() <= 9999 {
		return t.Format(time.RFC3339)
	}
	return ""
}

// ooxCollectOFDPageComments 提取OFD单页文本、批注与高亮类注释转换为导出批注结构
// 入参: ctx 取消上下文, reader OFD阅读器, pageID 页面标识, pageBox 页面物理毫米框
// 返回: []ooxExtractedComment 页面批注切片
func ooxCollectOFDPageComments(ctx context.Context, reader *Reader, pageID string, pageBox Box) []ooxExtractedComment {
	if reader == nil || pageID == "" {
		return nil
	}
	annots, err := reader.PageAnnotationsContext(ctx, pageID)
	if err != nil || len(annots) == 0 {
		return nil
	}
	var out []ooxExtractedComment
	for _, an := range annots {
		if an.Visible != nil && !*an.Visible {
			continue
		}
		typ := strings.ToLower(strings.TrimSpace(an.Type))
		sub := strings.ToLower(strings.TrimSpace(an.Subtype))
		if typ == "link" || typ == "watermark" || typ == "stamp" {
			continue
		}
		text := strings.TrimSpace(an.Remark)
		if text == "" && an.Parameters != nil {
			for _, pm := range an.Parameters.Parameter {
				if strings.EqualFold(pm.Name, "Text") || strings.EqualFold(pm.Name, "Contents") || strings.EqualFold(pm.Name, "Remark") {
					if v := strings.TrimSpace(pm.Value); v != "" {
						text = v
						break
					}
				}
			}
		}
		if text == "" {
			continue
		}
		isCommentType := typ == "text" || typ == "highlight" || typ == "path" || sub == "comment" || sub == "text" || sub == "highlight" || sub == "note" || sub == "freetext"
		if !isCommentType {
			continue
		}
		bounds := gfxgo.RectXYWH(36, 36, 16, 16)
		if an.Appearance != nil && an.Appearance.Boundary != "" {
			if box, bErr := ParseBox(an.Appearance.Boundary); bErr == nil && (box.W > 0 || box.H > 0) {
				bounds = gfxgo.RectXYWH(
					(box.X-pageBox.X)*ooxPtPerMM,
					(box.Y-pageBox.Y)*ooxPtPerMM,
					max(box.W*ooxPtPerMM, 4.0),
					max(box.H*ooxPtPerMM, 4.0),
				)
			}
		}
		author := strings.TrimSpace(an.Creator)
		if author == "" {
			author = "Author"
		}
		out = append(out, ooxExtractedComment{
			author:  author,
			date:    ooxNormalizeISODateTime(an.LastModDate),
			text:    text,
			bounds:  bounds,
			subtype: an.Subtype,
		})
	}
	return out
}

// ooxCollectOFDBookmarks 将OFD文档书签与目标页列表映射为DOCX可绑定书签目标切片
// 入参: reader OFD阅读器, pages 导出页列表
// 返回: []ooxDocxBookmarkTarget 书签目标切片
func ooxCollectOFDBookmarks(reader *Reader, pages []RenderDocumentPage) []ooxDocxBookmarkTarget {
	if reader == nil || len(pages) == 0 {
		return nil
	}
	bms, err := reader.Bookmarks()
	if err != nil || len(bms) == 0 {
		return nil
	}
	pageIndexByID := make(map[string]int, len(pages))
	for i, pg := range pages {
		id := editorResourceID(pg.Source.ID)
		if id == "" && pg.Content != nil {
			id = editorResourceID(pg.Content.ID)
		}
		if id != "" {
			pageIndexByID[id] = i
		}
	}
	out := make([]ooxDocxBookmarkTarget, 0, len(bms))
	for _, bm := range bms {
		name := strings.TrimSpace(bm.Name)
		if name == "" {
			continue
		}
		pIdx, ok := pageIndexByID[editorResourceID(bm.Dest.PageID)]
		if !ok {
			continue
		}
		topPt := 0.0
		if bm.Dest.Top != nil && finite(*bm.Dest.Top) && *bm.Dest.Top > 0 {
			topPt = *bm.Dest.Top * ooxPtPerMM
		}
		out = append(out, ooxDocxBookmarkTarget{
			name:       name,
			pageIdx:    pIdx,
			topPt:      topPt,
			headingKey: ooxNormalizeHeadingKey(name),
		})
	}
	return out
}

// ooxCombineMatrix 合并外层与局部gfxgo仿射矩阵，自动忽略零矩阵与单位矩阵
// 入参: parent 外层矩阵, local 局部矩阵
// 返回: gfxgo.Matrix 合成后的仿射矩阵
func ooxCombineMatrix(parent, local gfxgo.Matrix) gfxgo.Matrix {
	if parent.IsZero() {
		parent = gfxgo.Identity()
	}
	if local.IsZero() || local.IsIdentity() {
		return parent
	}
	if parent.IsIdentity() {
		return local
	}
	return parent.Mul(local)
}

// ooxClampOpacity 将不透明度规范化至(0,1]区间，非正数视为默认不透明1.0
// 入参: v 原始不透明度
// 返回: float64 规范化不透明度
func ooxClampOpacity(v float64) float64 {
	if math.IsNaN(v) || v <= 0 {
		return 1.0
	}
	if v >= 1.0 {
		return 1.0
	}
	return v
}

// ooxFormatRGB 将非预乘颜色RGB通道无反射格式化为OFD空格分隔三元组字符串
// 入参: c 源颜色
// 返回: string OFD RGB颜色字符串
func ooxFormatRGB(c gfxgo.Color) string {
	r := clampUnitByte(float64(c.R))
	g := clampUnitByte(float64(c.G))
	b := clampUnitByte(float64(c.B))
	if r == 0 && g == 0 && b == 0 {
		return "0 0 0"
	}
	if r == 255 && g == 255 && b == 255 {
		return "255 255 255"
	}
	var buf [16]byte
	out := strconv.AppendInt(buf[:0], int64(r), 10)
	out = append(out, ' ')
	out = strconv.AppendInt(out, int64(g), 10)
	out = append(out, ' ')
	out = strconv.AppendInt(out, int64(b), 10)
	return string(out)
}

// ooxColorToFill 将非预乘gfxgo.Color及附加不透明度转换为OFD FillColor
// 入参: c 源颜色, opacity 附加不透明度
// 返回: *FillColor OFD填充颜色，全透明时返回nil
func ooxColorToFill(c gfxgo.Color, opacity float64) *FillColor {
	alpha := clampUnitByte(float64(c.A) * ooxClampOpacity(opacity))
	if alpha <= 0 {
		return nil
	}
	var alphaPtr *int
	if alpha < 255 {
		a := alpha
		alphaPtr = &a
	}
	return &FillColor{
		Value: ooxFormatRGB(c),
		Alpha: alphaPtr,
	}
}

// ooxBuildShdSegments 将场景渐变色标排序并转换为OFD ShdSegment切片
// 入参: stops 原始色标, opacity 附加不透明度
// 返回: []ShdSegment 有序渐变分段
func ooxBuildShdSegments(stops []ooxgo.SceneGradientStop, opacity float64) []ShdSegment {
	if len(stops) == 0 {
		return nil
	}
	sorted := slices.Clone(stops)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].Offset < sorted[j].Offset
	})
	segs := make([]ShdSegment, 0, len(sorted))
	prev := 0.0
	for i, st := range sorted {
		a := clampUnitByte(float64(st.Color.A) * ooxClampOpacity(opacity))
		var alphaPtr *int
		if a < 255 {
			av := a
			alphaPtr = &av
		}
		pos := min(max(st.Offset, 0.0), 1.0)
		if i > 0 && pos < prev {
			pos = prev
		}
		prev = pos
		segs = append(segs, ShdSegment{
			Position: pos,
			Color: ShdColor{
				Value: ooxFormatRGB(st.Color),
				Alpha: alphaPtr,
			},
		})
	}
	return segs
}

// ooxSpreadToMapType 将场景渐变延展模式映射为OFD梯度MapType与正周期MapUnit
// 入参: spread 延展模式, unit 基准周期毫米长度
// 返回: string OFD映射类型, float64 OFD周期长度
func ooxSpreadToMapType(spread gfxgo.SpreadMode, unit float64) (string, float64) {
	switch spread {
	case gfxgo.SpreadRepeat:
		return "Repeat", max(unit, 1e-4)
	case gfxgo.SpreadReflect:
		return "Reflect", max(unit, 1e-4)
	default:
		return "Direct", 0
	}
}

// ooxTransformGlyphPaint 将1-EM空间COLR v1字形画刷经字形矩阵变换至文本局部pt空间并解析前景色标
// 入参: src 原始字形画刷, stopUseFg 各色标是否取前景色, fg 文本前景色, gm 1-EM到文本局部pt矩阵
// 返回: ooxgo.ScenePaint 变换后的场景画刷
func ooxTransformGlyphPaint(src *ooxgo.ScenePaint, stopUseFg []bool, fg gfxgo.Color, gm gfxgo.Matrix) ooxgo.ScenePaint {
	if src == nil {
		return ooxgo.ScenePaint{}
	}
	cp := *src
	if src.Extra == nil {
		return cp
	}
	ex := *src.Extra
	cp.Extra = &ex
	if len(ex.Stops) > 0 {
		stops := make([]ooxgo.SceneGradientStop, len(ex.Stops))
		for i, st := range ex.Stops {
			col := st.Color
			if i < len(stopUseFg) && stopUseFg[i] {
				col = gfxgo.Color{R: fg.R, G: fg.G, B: fg.B, A: fg.A * st.Color.A}
			}
			stops[i] = ooxgo.SceneGradientStop{Offset: st.Offset, Color: col}
		}
		ex.Stops = stops
	}
	switch cp.Kind {
	case ooxgo.ScenePaintLinear:
		ex.Start = gm.TransformPoint(src.Extra.Start)
		ex.End = gm.TransformPoint(src.Extra.End)
	case ooxgo.ScenePaintRadial:
		ex.Start = gm.TransformPoint(src.Extra.Start)
		ex.End = gm.TransformPoint(src.Extra.End)
		p := gm.AffineParams()
		sc := 0.5 * (math.Hypot(p[0], p[1]) + math.Hypot(p[2], p[3]))
		ex.StartRadius = src.Extra.StartRadius * sc
		ex.Radius = src.Extra.Radius * sc
	case ooxgo.ScenePaintSweep:
		ex.Start = gm.TransformPoint(src.Extra.Start)
		p := gm.AffineParams()
		rot := math.Atan2(p[1], p[0])
		ex.StartAngle = src.Extra.StartAngle + rot
		ex.EndAngle = src.Extra.EndAngle + rot
	}
	return cp
}

// ooxBuildRadialShd 按奇异值分解构造精确支持双圆、椭圆、非等比变换与延展模式的OFD径向渐变填充
// 入参: startPt 起始焦点或内圆心pt, endPt 终止圆心pt, startRadiusPt 起始半径pt, radiusPt 终止半径pt, spread 延展模式, stops 色标, matMM 局部pt到页面mm矩阵, box 宿主外接框mm, opacity 附加不透明度
// 返回: *FillColor OFD径向渐变或退化纯色填充
func ooxBuildRadialShd(startPt, endPt gfxgo.Point, startRadiusPt, radiusPt float64, spread gfxgo.SpreadMode, stops []ooxgo.SceneGradientStop, matMM gfxgo.Matrix, box Box, opacity float64) *FillColor {
	if len(stops) == 0 {
		return nil
	}
	if len(stops) == 1 || (radiusPt <= 1e-6 && startRadiusPt <= 1e-6) {
		return ooxColorToFill(stops[len(stops)-1].Color, opacity)
	}
	params := matMM.AffineParams()
	a, b, c, d := params[0], params[1], params[2], params[3]
	xx := a*a + c*c
	yy := b*b + d*d
	xy := a*b + c*d
	major := (xx + yy + math.Hypot(xx-yy, 2*xy)) / 2
	det := a*d - b*c
	if !finite(major) || !finite(det) || major <= 1e-12 || math.Abs(det) <= 1e-12 {
		return ooxColorToFill(stops[len(stops)-1].Color, opacity)
	}
	scale := math.Sqrt(major)
	ecc := math.Sqrt(max(0.0, 1.0-det*det/(major*major)))
	angle := math.Atan2(2*xy, xx-yy) * 90.0 / math.Pi
	if !finite(ecc) || ecc >= 1.0-1e-6 {
		ecc = 0
		angle = 0
		scale = 0.5 * (math.Hypot(a, b) + math.Hypot(c, d))
	} else if ecc <= 1e-6 {
		ecc = 0
		angle = 0
	}
	startR := max(startRadiusPt, 0.0) * scale
	endR := max(radiusPt, 0.0) * scale
	if !finite(startR) || !finite(endR) || (startR <= 1e-6 && endR <= 1e-6) {
		return ooxColorToFill(stops[len(stops)-1].Color, opacity)
	}
	focus := startPt
	if startRadiusPt <= 1e-6 && radiusPt > 1e-6 {
		dx, dy := focus.X-endPt.X, focus.Y-endPt.Y
		if dist := math.Hypot(dx, dy); dist >= radiusPt*(1-1e-4) && dist > 1e-12 {
			s := radiusPt * (1 - 1e-3) / dist
			focus = gfxgo.Pt(endPt.X+dx*s, endPt.Y+dy*s)
		}
	}
	p0 := matMM.TransformPoint(focus)
	p1 := matMM.TransformPoint(endPt)
	segs := ooxBuildShdSegments(stops, opacity)
	mapType, mapUnit := ooxSpreadToMapType(spread, max(math.Abs(endR-startR), max(endR, startR)))
	return &FillColor{
		RadialShd: &RadialShd{
			MapType:      mapType,
			MapUnit:      mapUnit,
			Eccentricity: ecc,
			Angle:        angle,
			Extend:       "3",
			StartPoint:   ofdCompactNumber(p0.X-box.X) + " " + ofdCompactNumber(p0.Y-box.Y),
			StartRadius:  startR,
			EndPoint:     ofdCompactNumber(p1.X-box.X) + " " + ofdCompactNumber(p1.Y-box.Y),
			EndRadius:    endR,
			Segment:      segs,
		},
	}
}

// ooxBuildPatternFill 将DrawingML预置图案转换为OFD原生矢量Pattern填充
// 入参: pattern 图案名称, fg 前景色, bg 背景色, opacity 附加不透明度
// 返回: *FillColor OFD图案填充
func ooxBuildPatternFill(pattern string, fg, bg gfxgo.Color, opacity float64) *FillColor {
	bits, ok := ooxgo.PatternBits(pattern)
	if !ok {
		bits, _ = ooxgo.PatternBits("pct50")
	}
	pixMM := 0.75 * ooxMMPerPt
	cellMM := 8.0 * pixMM
	var cellObjs []GraphicObject
	fillTrue := true
	strokeFalse := false
	if bgFill := ooxColorToFill(bg, opacity); bgFill != nil {
		cellObjs = append(cellObjs, GraphicObject{
			Type: "PathObject",
			PathObject: &PathObject{
				Boundary:        formatCompactBox(Box{W: cellMM, H: cellMM}),
				Fill:            &fillTrue,
				Stroke:          &strokeFalse,
				FillColor:       bgFill,
				AbbreviatedData: fmt.Sprintf("M 0 0 L %s 0 L %s %s L 0 %s C", ofdCompactNumber(cellMM), ofdCompactNumber(cellMM), ofdCompactNumber(cellMM), ofdCompactNumber(cellMM)),
			},
		})
	}
	if fgFill := ooxColorToFill(fg, opacity); fgFill != nil {
		var pb []byte
		for y := 0; y < 8; y++ {
			mask := bits[y]
			if mask == 0 {
				continue
			}
			y0 := float64(y) * pixMM
			y1 := float64(y+1) * pixMM
			x := 0
			for x < 8 {
				if (mask>>(7-uint(x)))&1 == 0 {
					x++
					continue
				}
				xStart := x
				for x < 8 && (mask>>(7-uint(x)))&1 != 0 {
					x++
				}
				x0 := float64(xStart) * pixMM
				x1 := float64(x) * pixMM
				if len(pb) > 0 {
					pb = append(pb, ' ')
				}
				pb = append(pb, 'M', ' ')
				pb = appendCompactNumber(pb, x0)
				pb = append(pb, ' ')
				pb = appendCompactNumber(pb, y0)
				pb = append(pb, ' ', 'L', ' ')
				pb = appendCompactNumber(pb, x1)
				pb = append(pb, ' ')
				pb = appendCompactNumber(pb, y0)
				pb = append(pb, ' ', 'L', ' ')
				pb = appendCompactNumber(pb, x1)
				pb = append(pb, ' ')
				pb = appendCompactNumber(pb, y1)
				pb = append(pb, ' ', 'L', ' ')
				pb = appendCompactNumber(pb, x0)
				pb = append(pb, ' ')
				pb = appendCompactNumber(pb, y1)
				pb = append(pb, ' ', 'C')
			}
		}
		if len(pb) > 0 {
			cellObjs = append(cellObjs, GraphicObject{
				Type: "PathObject",
				PathObject: &PathObject{
					Boundary:        formatCompactBox(Box{W: cellMM, H: cellMM}),
					Fill:            &fillTrue,
					Stroke:          &strokeFalse,
					FillColor:       fgFill,
					AbbreviatedData: string(pb),
				},
			})
		}
	}
	if len(cellObjs) == 0 {
		return nil
	}
	return &FillColor{
		Pattern: &Pattern{
			Width:         cellMM,
			Height:        cellMM,
			XStep:         cellMM,
			YStep:         cellMM,
			ReflectMethod: "Normal",
			RelativeTo:    "Object",
			CellContent:   PatternContent{Objects: cellObjs},
		},
	}
}

// ooxPathGradientCenterRadius 根据矩形边界与FillToRect比例计算路径渐变中心点与最大角点半径
// 入参: b 边界矩形pt, ft 归一化FillToRect边距
// 返回: gfxgo.Point 渐变中心点pt, float64 最大角点距离pt
func ooxPathGradientCenterRadius(b gfxgo.Rect, ft [4]float64) (gfxgo.Point, float64) {
	c := b.Center()
	if ft[0] != 0 || ft[1] != 0 || ft[2] != 0 || ft[3] != 0 {
		fx := min(max(0.5*(ft[0]+(1.0-ft[2])), 0.0), 1.0)
		fy := min(max(0.5*(ft[1]+(1.0-ft[3])), 0.0), 1.0)
		c = gfxgo.Pt(b.Min.X+b.Width()*fx, b.Min.Y+b.Height()*fy)
	}
	r := max(
		max(c.Dist(b.Min), c.Dist(b.Max)),
		max(c.Dist(gfxgo.Pt(b.Max.X, b.Min.Y)), c.Dist(gfxgo.Pt(b.Min.X, b.Max.Y))),
	)
	return c, r
}

// ooxTileOriginPt 根据目标边界、瓦片尺寸、偏移量与对齐锚点计算平铺起始坐标pt
// 入参: bounds 目标区域pt, tw 瓦片宽pt, th 瓦片高pt, tx 水平偏移pt, ty 垂直偏移pt, align 对齐锚点名
// 返回: float64 起始X坐标pt, float64 起始Y坐标pt
func ooxTileOriginPt(bounds gfxgo.Rect, tw, th, tx, ty float64, align string) (float64, float64) {
	ox := bounds.Min.X + tx
	oy := bounds.Min.Y + ty
	al := strings.ToLower(strings.TrimSpace(align))
	switch al {
	case "t", "ctr", "b":
		ox = bounds.Center().X - tw*0.5 + tx
	case "tr", "r", "br":
		ox = bounds.Max.X - tw + tx
	}
	switch al {
	case "l", "ctr", "r":
		oy = bounds.Center().Y - th*0.5 + ty
	case "bl", "b", "br":
		oy = bounds.Max.Y - th + ty
	}
	return ox, oy
}

// ooxResolveNoRotatePaint 当画刷声明RotWithShape=false且变换矩阵含旋转或翻转时将填充参数展开至未旋转页面坐标空间
// 入参: paint 场景画刷, matPt 局部pt到页面pt变换矩阵, worldBoundsPt 路径变换至页面pt空间后的轴对齐包围框
// 返回: ooxgo.ScenePaint 转换后画刷, gfxgo.Matrix 对应局部pt到页面mm矩阵, bool 是否执行了抵消旋转转换
func ooxResolveNoRotatePaint(paint ooxgo.ScenePaint, matPt gfxgo.Matrix, worldBoundsPt gfxgo.Rect) (ooxgo.ScenePaint, gfxgo.Matrix, bool) {
	scaleMM := gfxgo.Scale(ooxMMPerPt, ooxMMPerPt)
	matMM := scaleMM.Mul(matPt)
	if paint.Extra == nil || paint.Extra.RotateWithShape == nil || *paint.Extra.RotateWithShape {
		return paint, matMM, false
	}
	if paint.Kind == ooxgo.ScenePaintNone || paint.Kind == ooxgo.ScenePaintSolid || matPt.IsZero() || matPt.IsIdentity() {
		return paint, matMM, false
	}
	a := matPt.AffineParams()
	if math.Abs(a[1]) <= 1e-6 && math.Abs(a[2]) <= 1e-6 && a[0] > 0 && a[3] > 0 {
		return paint, matMM, false
	}
	if worldBoundsPt.Empty() {
		return paint, matMM, false
	}
	wp := paint
	ex := *paint.Extra
	ex.RotateWithShape = nil
	wp.Extra = &ex
	switch paint.Kind {
	case ooxgo.ScenePaintLinear:
		dir := ex.End.Sub(ex.Start)
		u := gfxgo.Pt(1, 0)
		if dir.LenSq() > 1e-12 {
			u = dir.Norm()
		}
		wc := worldBoundsPt.Center()
		halfLen := 0.5 * (math.Abs(worldBoundsPt.Width()*u.X) + math.Abs(worldBoundsPt.Height()*u.Y))
		if halfLen <= 1e-6 {
			halfLen = 0.5
		}
		ex.Start = gfxgo.Pt(wc.X-u.X*halfLen, wc.Y-u.Y*halfLen)
		ex.End = gfxgo.Pt(wc.X+u.X*halfLen, wc.Y+u.Y*halfLen)
		ex.Bounds = worldBoundsPt
	case ooxgo.ScenePaintRadial:
		wc, r := ooxPathGradientCenterRadius(worldBoundsPt, ex.FillToRect)
		if r <= 1e-6 {
			r = 1
		}
		ex.Start = wc
		ex.End = wc
		ex.Radius = r
		ex.Bounds = worldBoundsPt
	case ooxgo.ScenePaintPathGradient, ooxgo.ScenePaintImage:
		ex.Bounds = worldBoundsPt
	}
	return wp, scaleMM, true
}

// ooxBuildTileImagePattern 构造完整支持缩放、偏移、镜像与锚点对齐的OFD原生平铺图像Pattern填充
// 入参: resID 媒体资源ID, wPx 原图像素宽, hPx 原图像素高, boundsPt 局部目标边界pt, matMM 局部pt到页面mm矩阵, box 宿主对象毫米外接框, sx 水平缩放, sy 垂直缩放, tx 水平偏移pt, ty 垂直偏移pt, flip 镜像模式, align 对齐锚点, opacity 累计不透明度
// 返回: *FillColor OFD平铺图案填充
func ooxBuildTileImagePattern(resID string, wPx, hPx int, boundsPt gfxgo.Rect, matMM gfxgo.Matrix, box Box, sx, sy, tx, ty float64, flip, align string, opacity float64) *FillColor {
	if resID == "" {
		return nil
	}
	if sx <= 0 {
		sx = 1.0
	}
	if sy <= 0 {
		sy = 1.0
	}
	if wPx <= 0 {
		wPx = 64
	}
	if hPx <= 0 {
		hPx = 64
	}
	twPt := max(float64(wPx)*0.75*sx, 1.0)
	thPt := max(float64(hPx)*0.75*sy, 1.0)
	tileW := max(twPt*ooxMMPerPt, 0.5)
	tileH := max(thPt*ooxMMPerPt, 0.5)
	reflectMethod := "Normal"
	switch strings.ToLower(strings.TrimSpace(flip)) {
	case "x":
		reflectMethod = "Column"
	case "y":
		reflectMethod = "Row"
	case "xy":
		reflectMethod = "RowAndColumn"
	}
	cellImg := ImageObject{
		Boundary:   formatCompactBox(Box{W: tileW, H: tileH}),
		CTM:        ooxFormatMatrix(tileW, 0, 0, tileH, 0, 0),
		ResourceID: resID,
	}
	if alpha := clampUnitByte(opacity); alpha < 255 {
		a := alpha
		cellImg.Alpha = &a
	}
	pat := &Pattern{
		Width:         tileW,
		Height:        tileH,
		XStep:         tileW,
		YStep:         tileH,
		ReflectMethod: reflectMethod,
		RelativeTo:    "Object",
		CellContent:   PatternContent{Objects: []GraphicObject{{Type: "ImageObject", ImageObject: &cellImg}}},
	}
	refBounds := boundsPt
	if refBounds.Empty() && box.W > 0 && box.H > 0 {
		refBounds = gfxgo.RectXYWH(box.X*ooxPtPerMM, box.Y*ooxPtPerMM, box.W*ooxPtPerMM, box.H*ooxPtPerMM)
	}
	oxPt, oyPt := ooxTileOriginPt(refBounds, twPt, thPt, tx, ty, align)
	if matMM.IsZero() {
		matMM = gfxgo.Scale(ooxMMPerPt, ooxMMPerPt)
	}
	origMM := matMM.TransformPoint(gfxgo.Pt(oxPt, oyPt))
	uxMM := matMM.TransformPoint(gfxgo.Pt(oxPt+ooxPtPerMM, oyPt)).Sub(origMM)
	uyMM := matMM.TransformPoint(gfxgo.Pt(oxPt, oyPt+ooxPtPerMM)).Sub(origMM)
	eMM := origMM.X - box.X
	fMM := origMM.Y - box.Y
	if math.Abs(uxMM.X-1) > 1e-5 || math.Abs(uxMM.Y) > 1e-5 || math.Abs(uyMM.X) > 1e-5 || math.Abs(uyMM.Y-1) > 1e-5 || math.Abs(eMM) > 1e-5 || math.Abs(fMM) > 1e-5 {
		pat.CTM = ooxFormatMatrix(uxMM.X, uxMM.Y, uyMM.X, uyMM.Y, eMM, fMM)
	}
	return &FillColor{Pattern: pat}
}

// ooxPaintToFillColor 将ScenePaint纯色、线性渐变、径向渐变、扫描渐变、路径渐变或预置图案转换为OFD FillColor，RotWithShape=false时优先使用未扩描边原框
// 入参: paint 场景画刷, matMM 局部pt到页面mm的仿射矩阵, box 宿主对象毫米外接框, origWorldPt 未扩描边的原始页面pt包围盒, opacity 附加不透明度
// 返回: *FillColor OFD填充节点
func ooxPaintToFillColor(paint ooxgo.ScenePaint, matMM gfxgo.Matrix, box Box, origWorldPt gfxgo.Rect, opacity float64) *FillColor {
	if paint.Extra != nil && paint.Extra.RotateWithShape != nil && !*paint.Extra.RotateWithShape {
		matPt := gfxgo.Scale(ooxPtPerMM, ooxPtPerMM).Mul(matMM)
		wbPt := origWorldPt
		if wbPt.Empty() && box.W > 0 && box.H > 0 {
			wbPt = gfxgo.RectXYWH(box.X*ooxPtPerMM, box.Y*ooxPtPerMM, box.W*ooxPtPerMM, box.H*ooxPtPerMM)
		}
		if !wbPt.Empty() {
			paint, matMM, _ = ooxResolveNoRotatePaint(paint, matPt, wbPt)
		}
	}
	switch paint.Kind {
	case ooxgo.ScenePaintSolid:
		return ooxColorToFill(paint.Color, opacity)
	case ooxgo.ScenePaintLinear:
		ex := paint.Extra
		if ex == nil || len(ex.Stops) == 0 {
			return nil
		}
		if len(ex.Stops) == 1 {
			return ooxColorToFill(ex.Stops[0].Color, opacity)
		}
		p0 := matMM.TransformPoint(ex.Start)
		p1 := matMM.TransformPoint(ex.End)
		sx, sy := p0.X-box.X, p0.Y-box.Y
		exX, exY := p1.X-box.X, p1.Y-box.Y
		dist := math.Hypot(exX-sx, exY-sy)
		if dist <= 1e-6 {
			return ooxColorToFill(ex.Stops[len(ex.Stops)-1].Color, opacity)
		}
		segs := ooxBuildShdSegments(ex.Stops, opacity)
		mapType, mapUnit := ooxSpreadToMapType(ex.Spread, dist)
		return &FillColor{
			AxialShd: &AxialShd{
				MapType:    mapType,
				MapUnit:    mapUnit,
				Extend:     "3",
				StartPoint: ofdCompactNumber(sx) + " " + ofdCompactNumber(sy),
				EndPoint:   ofdCompactNumber(exX) + " " + ofdCompactNumber(exY),
				Segment:    segs,
			},
		}
	case ooxgo.ScenePaintRadial:
		ex := paint.Extra
		if ex == nil {
			return nil
		}
		return ooxBuildRadialShd(ex.Start, ex.End, ex.StartRadius, ex.Radius, ex.Spread, ex.Stops, matMM, box, opacity)
	case ooxgo.ScenePaintSweep:
		ex := paint.Extra
		if ex == nil || len(ex.Stops) == 0 {
			return nil
		}
		if len(ex.Stops) == 1 {
			return ooxColorToFill(ex.Stops[0].Color, opacity)
		}
		r := 10.0
		if !ex.Bounds.Empty() {
			if br := max(ex.Bounds.Width(), ex.Bounds.Height()) * 0.5; br > 1e-6 {
				r = br
			}
		}
		sp0 := gfxgo.Pt(ex.Start.X+math.Cos(ex.StartAngle)*r, ex.Start.Y+math.Sin(ex.StartAngle)*r)
		sp1 := gfxgo.Pt(ex.Start.X+math.Cos(ex.EndAngle)*r, ex.Start.Y+math.Sin(ex.EndAngle)*r)
		if sp0.Dist(sp1) <= 1e-4*r {
			sp0 = gfxgo.Pt(ex.Start.X-math.Cos(ex.StartAngle)*r, ex.Start.Y-math.Sin(ex.StartAngle)*r)
			sp1 = gfxgo.Pt(ex.Start.X+math.Cos(ex.StartAngle)*r, ex.Start.Y+math.Sin(ex.StartAngle)*r)
		}
		p0 := matMM.TransformPoint(sp0)
		p1 := matMM.TransformPoint(sp1)
		sx, sy := p0.X-box.X, p0.Y-box.Y
		exX, exY := p1.X-box.X, p1.Y-box.Y
		dist := math.Hypot(exX-sx, exY-sy)
		if dist <= 1e-6 {
			return ooxColorToFill(ex.Stops[len(ex.Stops)-1].Color, opacity)
		}
		segs := ooxBuildShdSegments(ex.Stops, opacity)
		mapType, mapUnit := ooxSpreadToMapType(ex.Spread, dist)
		return &FillColor{
			AxialShd: &AxialShd{
				MapType:    mapType,
				MapUnit:    mapUnit,
				Extend:     "3",
				StartPoint: ofdCompactNumber(sx) + " " + ofdCompactNumber(sy),
				EndPoint:   ofdCompactNumber(exX) + " " + ofdCompactNumber(exY),
				Segment:    segs,
			},
		}
	case ooxgo.ScenePaintPathGradient:
		ex := paint.Extra
		if ex == nil || len(ex.Stops) == 0 {
			return nil
		}
		if len(ex.Stops) == 1 {
			return ooxColorToFill(ex.Stops[0].Color, opacity)
		}
		b := ex.Bounds
		if b.Empty() {
			return ooxColorToFill(ex.Stops[len(ex.Stops)-1].Color, opacity)
		}
		center, maxDist := ooxPathGradientCenterRadius(b, ex.FillToRect)
		if maxDist <= 1e-6 {
			return ooxColorToFill(ex.Stops[len(ex.Stops)-1].Color, opacity)
		}
		return ooxBuildRadialShd(center, center, 0, maxDist, ex.Spread, ex.Stops, matMM, box, opacity)
	case ooxgo.ScenePaintPattern:
		var patName string
		var bgColor gfxgo.Color
		if ex := paint.Extra; ex != nil {
			patName = ex.Pattern
			bgColor = ex.BackgroundColor
		}
		return ooxBuildPatternFill(patName, paint.Color, bgColor, opacity)
	default:
		return nil
	}
}

// ooxIsMetafileData 按字节魔数探测原始数据是否为EMF、EMF+或WMF矢量图元文件
// 入参: data 原始字节
// 返回: bool 是否为EMF/WMF格式
func ooxIsMetafileData(data []byte) bool {
	if len(data) >= 44 && binary.LittleEndian.Uint32(data[0:4]) == 1 && bytes.Equal(data[40:44], []byte(" EMF")) {
		return true
	}
	if len(data) >= 22 && binary.LittleEndian.Uint32(data[0:4]) == 0x9AC6CDD7 {
		return true
	}
	if len(data) >= 18 {
		wType := binary.LittleEndian.Uint16(data[0:2])
		hdrSize := binary.LittleEndian.Uint16(data[2:4])
		ver := binary.LittleEndian.Uint16(data[4:6])
		if (wType == 1 || wType == 2) && hdrSize == 9 && (ver == 0x0100 || ver == 0x0300) {
			return true
		}
	}
	return false
}

// ooxIsSVGData 按头部字节探测原始数据是否为内嵌SVG矢量文档
// 入参: data 原始字节
// 返回: bool 是否为SVG格式
func ooxIsSVGData(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	head := bytes.ToLower(data[:min(len(data), 512)])
	return bytes.Contains(head, []byte("<svg"))
}

// ooxCropFullRect 根据可见区域与归一化Crop矩形计算完整底图矩形pt
// 入参: visRect 逻辑可见区域pt, crop 归一化裁剪区
// 返回: gfxgo.Rect 完整底图区pt, bool 是否存在有效裁剪
func ooxCropFullRect(visRect, crop gfxgo.Rect) (gfxgo.Rect, bool) {
	if crop.Empty() || (crop.Min.X == 0 && crop.Min.Y == 0 && crop.Max.X == 1 && crop.Max.Y == 1) {
		return visRect, false
	}
	cw, ch := crop.Max.X-crop.Min.X, crop.Max.Y-crop.Min.Y
	if cw <= 1e-6 || ch <= 1e-6 {
		return visRect, false
	}
	fullW := visRect.Width() / cw
	fullH := visRect.Height() / ch
	return gfxgo.RectXYWH(visRect.Min.X-crop.Min.X*fullW, visRect.Min.Y-crop.Min.Y*fullH, fullW, fullH), true
}

// ooxImageCropGeometry 根据图像显示区域与归一化Crop矩形计算完整底图矩形及毫米裁剪项
// 入参: visRect 逻辑可见区域pt, crop 归一化裁剪区, matMM 局部pt到页面mm矩阵
// 返回: gfxgo.Rect 完整底图区pt, *ooxClipEntry 附加裁剪项
func ooxImageCropGeometry(visRect, crop gfxgo.Rect, matMM gfxgo.Matrix) (gfxgo.Rect, *ooxClipEntry) {
	fullRect, hasCrop := ooxCropFullRect(visRect, crop)
	if !hasCrop {
		return fullRect, nil
	}
	var pb gfxgo.PathBuilder
	pb.AddRect(visRect)
	return fullRect, &ooxClipEntry{path: pb.Build().Transform(matMM)}
}

// ooxClampRasterSize 校验目标光栅尺寸有限性与整型安全范围并计算像素宽高与缩放倍率
// 入参: wPt 目标宽pt, hPt 目标高pt, dpi 目标分辨率DPI
// 返回: int 像素宽, int 像素高, float64 实际生效缩放倍率, bool 尺寸是否有效
func ooxClampRasterSize(wPt, hPt, dpi float64) (int, int, float64, bool) {
	if !finite(wPt) || !finite(hPt) || !finite(dpi) || wPt <= 1e-4 || hPt <= 1e-4 || dpi <= 0 {
		return 0, 0, 0, false
	}
	scale := dpi / 72.0
	if !finite(scale) || scale <= 0 {
		return 0, 0, 0, false
	}
	sw := wPt * scale
	sh := hPt * scale
	if !finite(sw) || !finite(sh) || sw <= 0 || sh <= 0 || sw > float64(math.MaxInt32) || sh > float64(math.MaxInt32) {
		return 0, 0, 0, false
	}
	pxW := max(1, int(math.Ceil(sw)))
	pxH := max(1, int(math.Ceil(sh)))
	if int64(pxW) > int64(math.MaxInt)/4/int64(pxH) {
		return 0, 0, 0, false
	}
	effScale := min(float64(pxW)/wPt, float64(pxH)/hPt)
	if !finite(effScale) || effScale <= 0 {
		effScale = scale
	}
	return pxW, pxH, effScale, true
}

// ooxHasImageColorEffects 判断图像颜色特效配置是否包含需光栅化处理的有效滤镜
// 入参: eff 可选图像颜色特效
// 返回: bool 是否含有效颜色特效
func ooxHasImageColorEffects(eff *ooxgo.SceneImageEffects) bool {
	if eff == nil {
		return false
	}
	return len(eff.Ops) > 0 || eff.Grayscale || eff.HasBiLevel || eff.HasDuotone || eff.HasAlphaModulate || eff.AlphaModulateFixed > 0 || math.Abs(eff.Luminance) > 1e-4 || math.Abs(eff.Contrast) > 1e-4 || (eff.ColorFrom != nil && eff.ColorTo != nil) || eff.ColorReplace != nil || eff.ColorMatrix != nil || eff.HasTint || eff.HasHSL || eff.BlurRadius > 0 || eff.FillOverlayColor != nil || eff.HasAlphaBiLevel || eff.AlphaInvert || eff.HasAlphaReplace || eff.AlphaCeiling || eff.AlphaFloor || eff.HasBrightnessContrast || eff.HasSaturation || eff.HasColorTemperature || eff.HasSharpenSoften || eff.HasBackgroundRemoval || eff.ArtisticEffect != ""
}

// ooxApplyImageColorEffectsContext 复用ooxgo.ApplyImageEffects对解码位图执行支持上下文取消的完整OOXML色彩与艺术特效管道
// 入参: ctx 取消上下文, src 源位图, eff 图像颜色特效参数
// 返回: image.Image 特效处理后位图, error 取消错误
func ooxApplyImageColorEffectsContext(ctx context.Context, src image.Image, eff *ooxgo.SceneImageEffects) (image.Image, error) {
	if src == nil || !ooxHasImageColorEffects(eff) {
		return src, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	rgba, ok := src.(*image.RGBA)
	if !ok {
		b := src.Bounds()
		rgba = image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
		draw.Draw(rgba, rgba.Bounds(), src, b.Min, draw.Src)
	}
	out, err := ooxgo.ApplyImageEffects(ctx, rgba, eff)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return src, nil
	}
	if out == nil {
		return src, nil
	}
	return out, nil
}

// ooxPathHasClosedSubpath 判断矢量路径是否包含至少一条显式闭合子路径
// 入参: p 目标矢量路径
// 返回: bool 是否含闭合子路径
func ooxPathHasClosedSubpath(p gfxgo.Path) bool {
	for seg := range p.Segments() {
		if seg.Verb == gfxgo.VerbClose {
			return true
		}
	}
	return false
}

// ooxOffsetSubpath 将离散顶点子路径沿局部法向平移指定偏移距离
// 入参: pts 顶点列表, closed 是否闭合, offset 法向偏移毫米
// 返回: gfxgo.Path 偏移后的矢量路径
func ooxOffsetSubpath(pts []gfxgo.Point, closed bool, offset float64) gfxgo.Path {
	n := len(pts)
	if n < 2 {
		return gfxgo.Path{}
	}
	normals := make([]gfxgo.Point, n)
	for i := 0; i < n; i++ {
		var dx, dy float64
		count := 0
		if i > 0 {
			vx, vy := pts[i].X-pts[i-1].X, pts[i].Y-pts[i-1].Y
			if l := math.Hypot(vx, vy); l > 1e-6 {
				dx += -vy / l
				dy += vx / l
				count++
			}
		} else if closed {
			vx, vy := pts[0].X-pts[n-1].X, pts[0].Y-pts[n-1].Y
			if l := math.Hypot(vx, vy); l > 1e-6 {
				dx += -vy / l
				dy += vx / l
				count++
			}
		}
		if i+1 < n {
			vx, vy := pts[i+1].X-pts[i].X, pts[i+1].Y-pts[i].Y
			if l := math.Hypot(vx, vy); l > 1e-6 {
				dx += -vy / l
				dy += vx / l
				count++
			}
		} else if closed {
			vx, vy := pts[0].X-pts[n-1].X, pts[0].Y-pts[n-1].Y
			if l := math.Hypot(vx, vy); l > 1e-6 {
				dx += -vy / l
				dy += vx / l
				count++
			}
		}
		if count > 0 {
			if l := math.Hypot(dx, dy); l > 1e-6 {
				normals[i] = gfxgo.Pt(dx/l, dy/l)
			}
		}
	}
	var pb gfxgo.PathBuilder
	pb.MoveTo(gfxgo.Pt(pts[0].X+normals[0].X*offset, pts[0].Y+normals[0].Y*offset))
	for i := 1; i < n; i++ {
		pb.LineTo(gfxgo.Pt(pts[i].X+normals[i].X*offset, pts[i].Y+normals[i].Y*offset))
	}
	if closed {
		pb.Close()
	}
	return pb.Build()
}

// ooxCompoundBands 返回DrawingML复合线型对应的法向中心偏移比与子线宽比配置
// 入参: compound 复合线型名
// 返回: [][2]float64 每条平行子线的[偏移比,线宽比]
func ooxCompoundBands(compound string) [][2]float64 {
	switch compound {
	case "dbl":
		return [][2]float64{{-0.33, 0.34}, {0.33, 0.34}}
	case "thickThin":
		return [][2]float64{{-0.22, 0.56}, {0.39, 0.22}}
	case "thinThick":
		return [][2]float64{{-0.39, 0.22}, {0.22, 0.56}}
	case "tri":
		return [][2]float64{{-0.40, 0.20}, {0.0, 0.24}, {0.40, 0.20}}
	default:
		return nil
	}
}

// ooxOffsetPath 将页面毫米坐标gfxgo.Path离散并沿法向量平移指定距离，用于展开复合多重描边
// 入参: p 毫米坐标源路径, offset 法向偏移毫米
// 返回: gfxgo.Path 偏移后的路径
func ooxOffsetPath(p gfxgo.Path, offset float64) gfxgo.Path {
	if math.Abs(offset) <= 1e-6 {
		return p
	}
	flat := p.Flatten(0.08)
	var out gfxgo.PathBuilder
	var cur []gfxgo.Point
	flush := func(closed bool) {
		if len(cur) >= 2 {
			sub := ooxOffsetSubpath(cur, closed, offset)
			for seg := range sub.Segments() {
				switch seg.Verb {
				case gfxgo.VerbMove:
					out.MoveTo(seg.P0)
				case gfxgo.VerbLine:
					out.LineTo(seg.P0)
				case gfxgo.VerbClose:
					out.Close()
				}
			}
		}
		cur = cur[:0]
	}
	for seg := range flat.Segments() {
		switch seg.Verb {
		case gfxgo.VerbMove:
			flush(false)
			cur = append(cur, seg.P0)
		case gfxgo.VerbLine:
			if len(cur) == 0 || math.Hypot(seg.P0.X-cur[len(cur)-1].X, seg.P0.Y-cur[len(cur)-1].Y) > 1e-5 {
				cur = append(cur, seg.P0)
			}
		case gfxgo.VerbClose:
			flush(true)
		}
	}
	flush(false)
	return out.Build()
}

// ooxPathEndpoints 提取路径首段起点切向与末段终点切向，供箭头端点几何构造使用
// 入参: p 毫米坐标路径
// 返回: gfxgo.Point 起点, gfxgo.Point 起点外指方向, gfxgo.Point 终点, gfxgo.Point 终点外指方向, bool 是否有效
func ooxPathEndpoints(p gfxgo.Path) (gfxgo.Point, gfxgo.Point, gfxgo.Point, gfxgo.Point, bool) {
	flat := p.Flatten(0.1)
	var pts []gfxgo.Point
	for seg := range flat.Segments() {
		switch seg.Verb {
		case gfxgo.VerbMove, gfxgo.VerbLine:
			if len(pts) == 0 || math.Hypot(seg.P0.X-pts[len(pts)-1].X, seg.P0.Y-pts[len(pts)-1].Y) > 1e-5 {
				pts = append(pts, seg.P0)
			}
		}
	}
	if len(pts) < 2 {
		return gfxgo.Point{}, gfxgo.Point{}, gfxgo.Point{}, gfxgo.Point{}, false
	}
	hdx, hdy := pts[0].X-pts[1].X, pts[0].Y-pts[1].Y
	hl := math.Hypot(hdx, hdy)
	tdx, tdy := pts[len(pts)-1].X-pts[len(pts)-2].X, pts[len(pts)-1].Y-pts[len(pts)-2].Y
	tl := math.Hypot(tdx, tdy)
	if hl <= 1e-6 || tl <= 1e-6 {
		return gfxgo.Point{}, gfxgo.Point{}, gfxgo.Point{}, gfxgo.Point{}, false
	}
	return pts[0], gfxgo.Pt(hdx/hl, hdy/hl), pts[len(pts)-1], gfxgo.Pt(tdx/tl, tdy/tl), true
}

// ooxBuildArrowHeadPath 构造起止线端箭头在毫米坐标系下的矢量轮廓与开放描边标志
// 入参: tip 端点坐标mm, dir 沿端点向外单位方向, end 箭头规格, lineW 描边线宽mm
// 返回: gfxgo.Path 箭头路径, bool 是否为开放描边箭头
func ooxBuildArrowHeadPath(tip, dir gfxgo.Point, end *ooxgo.SceneLineEnd, lineW float64) (gfxgo.Path, bool) {
	if end == nil || end.Type == "" || end.Type == "none" {
		return gfxgo.Path{}, false
	}
	wMul, lMul := 3.0, 3.0
	switch end.Width {
	case "sm":
		wMul = 2.0
	case "lg":
		wMul = 5.0
	}
	switch end.Length {
	case "sm":
		lMul = 2.0
	case "lg":
		lMul = 5.0
	}
	baseW := max(lineW, 0.25)
	aw := baseW * wMul * 0.5
	al := baseW * lMul
	nx, ny := -dir.Y, dir.X
	bx, by := tip.X-dir.X*al, tip.Y-dir.Y*al
	var pb gfxgo.PathBuilder
	switch end.Type {
	case "oval":
		r := max(aw, al*0.5)
		pb.AddCircle(tip, r)
		return pb.Build(), false
	case "diamond":
		mx, my := tip.X-dir.X*(al*0.5), tip.Y-dir.Y*(al*0.5)
		pb.MoveTo(tip)
		pb.LineTo(gfxgo.Pt(mx+nx*aw, my+ny*aw))
		pb.LineTo(gfxgo.Pt(bx, by))
		pb.LineTo(gfxgo.Pt(mx-nx*aw, my-ny*aw))
		pb.Close()
		return pb.Build(), false
	case "stealth":
		ix, iy := tip.X-dir.X*(al*0.68), tip.Y-dir.Y*(al*0.68)
		pb.MoveTo(tip)
		pb.LineTo(gfxgo.Pt(bx+nx*aw, by+ny*aw))
		pb.LineTo(gfxgo.Pt(ix, iy))
		pb.LineTo(gfxgo.Pt(bx-nx*aw, by-ny*aw))
		pb.Close()
		return pb.Build(), false
	case "arrow":
		pb.MoveTo(gfxgo.Pt(bx+nx*aw, by+ny*aw))
		pb.LineTo(tip)
		pb.LineTo(gfxgo.Pt(bx-nx*aw, by-ny*aw))
		return pb.Build(), true
	default:
		pb.MoveTo(tip)
		pb.LineTo(gfxgo.Pt(bx+nx*aw, by+ny*aw))
		pb.LineTo(gfxgo.Pt(bx-nx*aw, by-ny*aw))
		pb.Close()
		return pb.Build(), false
	}
}

// ooxPrepareSceneTablePageData 单遍扫描页面场景元素，按表格标识预分组文本并提取排序后的水平与垂直边框线段
// 入参: tables 本页场景表格列表, elems 所在页的场景元素列表
// 返回: ooxSceneTablePageData 预提取的表格文本与有序边段数据
func ooxPrepareSceneTablePageData(tables []ooxgo.SceneTable, elems []ooxgo.SceneElement) ooxSceneTablePageData {
	data := ooxSceneTablePageData{textsByTable: make(map[string][]*ooxgo.SceneText)}
	var unionBounds gfxgo.Rect
	hasBounds := false
	for _, st := range tables {
		if st.Rows <= 0 || st.Cols <= 0 || st.Bounds.Width() <= 0 || st.Bounds.Height() <= 0 {
			continue
		}
		exp := gfxgo.Rect{Min: gfxgo.Pt(st.Bounds.Min.X-4.0, st.Bounds.Min.Y-4.0), Max: gfxgo.Pt(st.Bounds.Max.X+4.0, st.Bounds.Max.Y+4.0)}
		if !hasBounds {
			unionBounds = exp
			hasBounds = true
		} else {
			unionBounds = unionBounds.Union(exp)
		}
	}
	if !hasBounds {
		return data
	}
	matStack := []gfxgo.Matrix{gfxgo.Identity()}
	for _, el := range elems {
		switch el.Kind {
		case ooxgo.SceneElementGroupPush:
			cur := matStack[len(matStack)-1]
			if el.Group != nil {
				cur = ooxCombineMatrix(cur, el.Group.Matrix)
			}
			matStack = append(matStack, cur)
		case ooxgo.SceneElementGroupPop:
			if len(matStack) > 1 {
				matStack = matStack[:len(matStack)-1]
			}
		case ooxgo.SceneElementText:
			if el.Text != nil && el.Text.TableID != "" {
				data.textsByTable[el.Text.TableID] = append(data.textsByTable[el.Text.TableID], el.Text)
			}
		case ooxgo.SceneElementPath:
			if el.Path == nil || el.Path.Path.Empty() {
				continue
			}
			curMat := ooxCombineMatrix(matStack[len(matStack)-1], el.Path.Matrix)
			tp := el.Path.Path.Transform(curMat)
			tb := tp.Bounds()
			if tb.Max.X < tb.Min.X || tb.Max.Y < tb.Min.Y {
				continue
			}
			tbExp := gfxgo.Rect{Min: gfxgo.Pt(tb.Min.X-0.5, tb.Min.Y-0.5), Max: gfxgo.Pt(tb.Max.X+0.5, tb.Max.Y+0.5)}
			if tbExp.Intersect(unionBounds).Empty() {
				continue
			}
			var stroke *ooxgo.SceneStroke
			if el.Path.Stroke != nil && el.Path.Stroke.Width > 0 {
				stroke = el.Path.Stroke
			} else if el.Path.Fill.Kind == ooxgo.ScenePaintSolid && el.Path.Fill.Color.A > 0 {
				if tb.Height() <= 3.0 && tb.Width() >= 4.0 {
					stroke = &ooxgo.SceneStroke{Paint: el.Path.Fill, Width: max(tb.Height(), 0.5)}
				} else if tb.Width() <= 3.0 && tb.Height() >= 4.0 {
					stroke = &ooxgo.SceneStroke{Paint: el.Path.Fill, Width: max(tb.Width(), 0.5)}
				}
			}
			if stroke == nil {
				continue
			}
			if tb.Height() <= 3.0 && tb.Width() >= 4.0 {
				data.hSegs = append(data.hSegs, ooxGridSeg{horiz: true, pos: tb.Center().Y, start: tb.Min.X, end: tb.Max.X, stroke: stroke})
			} else if tb.Width() <= 3.0 && tb.Height() >= 4.0 {
				data.vSegs = append(data.vSegs, ooxGridSeg{horiz: false, pos: tb.Center().X, start: tb.Min.Y, end: tb.Max.Y, stroke: stroke})
			} else if el.Path.Stroke != nil {
				var lastPt gfxgo.Point
				hasLast := false
				var firstPt gfxgo.Point
				for seg := range tp.Segments() {
					switch seg.Verb {
					case gfxgo.VerbMove:
						lastPt = seg.P0
						firstPt = seg.P0
						hasLast = true
					case gfxgo.VerbLine:
						if hasLast {
							dx := math.Abs(seg.P0.X - lastPt.X)
							dy := math.Abs(seg.P0.Y - lastPt.Y)
							if dy <= 1.5 && dx >= 4.0 {
								data.hSegs = append(data.hSegs, ooxGridSeg{horiz: true, pos: 0.5 * (lastPt.Y + seg.P0.Y), start: min(lastPt.X, seg.P0.X), end: max(lastPt.X, seg.P0.X), stroke: stroke})
							} else if dx <= 1.5 && dy >= 4.0 {
								data.vSegs = append(data.vSegs, ooxGridSeg{horiz: false, pos: 0.5 * (lastPt.X + seg.P0.X), start: min(lastPt.Y, seg.P0.Y), end: max(lastPt.Y, seg.P0.Y), stroke: stroke})
							}
						}
						lastPt = seg.P0
						hasLast = true
					case gfxgo.VerbClose:
						if hasLast {
							dx := math.Abs(firstPt.X - lastPt.X)
							dy := math.Abs(firstPt.Y - lastPt.Y)
							if dy <= 1.5 && dx >= 4.0 {
								data.hSegs = append(data.hSegs, ooxGridSeg{horiz: true, pos: 0.5 * (lastPt.Y + firstPt.Y), start: min(lastPt.X, firstPt.X), end: max(lastPt.X, firstPt.X), stroke: stroke})
							} else if dx <= 1.5 && dy >= 4.0 {
								data.vSegs = append(data.vSegs, ooxGridSeg{horiz: false, pos: 0.5 * (lastPt.X + firstPt.X), start: min(lastPt.Y, firstPt.Y), end: max(lastPt.Y, firstPt.Y), stroke: stroke})
							}
						}
						hasLast = false
					default:
						hasLast = false
					}
				}
			}
		}
	}
	slices.SortFunc(data.hSegs, func(a, b ooxGridSeg) int { return cmp.Compare(a.pos, b.pos) })
	slices.SortFunc(data.vSegs, func(a, b ooxGridSeg) int { return cmp.Compare(a.pos, b.pos) })
	return data
}

// ooxBuildTableFromPreparedScene 基于单页预提取的文本分组与有序边框边段还原OFDGo.Table
// 入参: st 源场景表格, pageData 预提取的页面表格文本与有序边段数据
// 返回: Table 标准化OFD表格, Box 毫米外接尺寸, bool 是否有效
func ooxBuildTableFromPreparedScene(st ooxgo.SceneTable, pageData ooxSceneTablePageData) (Table, Box, bool) {
	if st.Rows <= 0 || st.Cols <= 0 || st.Bounds.Width() <= 0 || st.Bounds.Height() <= 0 {
		return Table{}, Box{}, false
	}
	cols := make([]TableColumn, st.Cols)
	colX := make([]float64, st.Cols+1)
	colX[0] = st.Bounds.Min.X
	defaultColW := st.Bounds.Width() / float64(st.Cols)
	totalW := 0.0
	for c := 0; c < st.Cols; c++ {
		wPt := defaultColW
		if c < len(st.ColWidths) && st.ColWidths[c] > 0 {
			wPt = st.ColWidths[c]
		}
		colX[c+1] = colX[c] + wPt
		wMM := max(wPt*ooxMMPerPt, 1.0)
		cols[c] = TableColumn{Width: wMM}
		totalW += wMM
	}
	firstRowShaded := false
	bodyShaded := false
	hasExplicitHeaders := false
	hasExplicitCellBorders := false
	headerRows := make([]bool, st.Rows)
	for _, sc := range st.Cells {
		if sc.IsHeader && sc.Row >= 0 && sc.Row < st.Rows {
			hasExplicitHeaders = true
			headerRows[sc.Row] = true
		}
		if sc.Borders[0] != nil || sc.Borders[1] != nil || sc.Borders[2] != nil || sc.Borders[3] != nil {
			hasExplicitCellBorders = true
		}
		if sc.Background != nil && sc.Background.A > 0 && !(sc.Background.R > 0.96 && sc.Background.G > 0.96 && sc.Background.B > 0.96) {
			if sc.Row == 0 {
				firstRowShaded = true
			} else {
				bodyShaded = true
			}
		}
	}
	rows := make([]TableRow, st.Rows)
	rowY := make([]float64, st.Rows+1)
	rowY[0] = st.Bounds.Min.Y
	defaultRowH := st.Bounds.Height() / float64(st.Rows)
	totalH := 0.0
	for r := 0; r < st.Rows; r++ {
		hPt := defaultRowH
		if r < len(st.RowHeights) && st.RowHeights[r] > 0 {
			hPt = st.RowHeights[r]
		}
		rowY[r+1] = rowY[r] + hPt
		hMM := max(hPt*ooxMMPerPt, 1.0)
		isHdr := headerRows[r]
		if !hasExplicitHeaders {
			isHdr = r == 0 && firstRowShaded && !bodyShaded
		}
		rows[r] = TableRow{Height: hMM, Header: isHdr}
		totalH += hMM
	}
	type cellCoord struct {
		r, c int
	}
	useFlatCells := st.Rows*st.Cols <= 65536
	var flatCellTexts [][]*ooxgo.SceneText
	var mapCellTexts map[cellCoord][]*ooxgo.SceneText
	if st.ID != "" {
		if texts := pageData.textsByTable[st.ID]; len(texts) > 0 {
			if useFlatCells {
				flatCellTexts = make([][]*ooxgo.SceneText, st.Rows*st.Cols)
				for _, tx := range texts {
					if tx.TableRow >= 0 && tx.TableRow < st.Rows && tx.TableCol >= 0 && tx.TableCol < st.Cols {
						slot := tx.TableRow*st.Cols + tx.TableCol
						flatCellTexts[slot] = append(flatCellTexts[slot], tx)
					}
				}
			} else {
				mapCellTexts = make(map[cellCoord][]*ooxgo.SceneText, len(texts))
				for _, tx := range texts {
					if tx.TableRow >= 0 && tx.TableRow < st.Rows && tx.TableCol >= 0 && tx.TableCol < st.Cols {
						mapCellTexts[cellCoord{r: tx.TableRow, c: tx.TableCol}] = append(mapCellTexts[cellCoord{r: tx.TableRow, c: tx.TableCol}], tx)
					}
				}
			}
		}
	}
	sliceRange := func(segs []ooxGridSeg, loPos, hiPos float64) []ooxGridSeg {
		lo := sort.Search(len(segs), func(i int) bool { return segs[i].pos >= loPos })
		hi := sort.Search(len(segs), func(i int) bool { return segs[i].pos > hiPos })
		if lo >= hi {
			return nil
		}
		return segs[lo:hi]
	}
	tableHSegs := sliceRange(pageData.hSegs, st.Bounds.Min.Y-4.5, st.Bounds.Max.Y+4.5)
	tableVSegs := sliceRange(pageData.vSegs, st.Bounds.Min.X-4.5, st.Bounds.Max.X+4.5)
	hasDetectedBorders := false
	for _, sg := range tableHSegs {
		if sg.end >= st.Bounds.Min.X-4.5 && sg.start <= st.Bounds.Max.X+4.5 {
			hasDetectedBorders = true
			break
		}
	}
	if !hasDetectedBorders {
		for _, sg := range tableVSegs {
			if sg.end >= st.Bounds.Min.Y-4.5 && sg.start <= st.Bounds.Max.Y+4.5 {
				hasDetectedBorders = true
				break
			}
		}
	}
	matchEdgeBorder := func(horiz bool, fixedPos, spanStart, spanEnd float64) *TableBorder {
		span := spanEnd - spanStart
		if span <= 1.0 {
			return nil
		}
		segs := tableVSegs
		if horiz {
			segs = tableHSegs
		}
		if len(segs) == 0 {
			return ooxTableBorderNone
		}
		lo := sort.Search(len(segs), func(i int) bool { return segs[i].pos >= fixedPos-2.5 })
		covered := 0.0
		var best *ooxgo.SceneStroke
		bestOv := 0.0
		for i := lo; i < len(segs); i++ {
			sg := segs[i]
			if sg.pos > fixedPos+2.5 {
				break
			}
			ov := min(sg.end, spanEnd) - max(sg.start, spanStart)
			if ov > 0 {
				covered += ov
				if ov > bestOv+1e-3 || (math.Abs(ov-bestOv) <= 1e-3 && (best == nil || sg.stroke.Width >= best.Width)) {
					bestOv = ov
					best = sg.stroke
				}
			}
		}
		if covered >= span*0.55 && best != nil {
			return ooxStrokeToTableBorder(best)
		}
		return ooxTableBorderNone
	}
	cells := make([][]TableCell, st.Rows)
	for r := 0; r < st.Rows; r++ {
		cells[r] = make([]TableCell, st.Cols)
		for c := 0; c < st.Cols; c++ {
			cells[r][c] = TableCell{RowSpan: 1, ColSpan: 1}
		}
	}
	for _, sc := range st.Cells {
		if sc.Row < 0 || sc.Row >= st.Rows || sc.Col < 0 || sc.Col >= st.Cols {
			continue
		}
		if cells[sc.Row][sc.Col].Covered {
			continue
		}
		rs := max(sc.RowSpan, 1)
		cs := max(sc.ColSpan, 1)
		if sc.Row+rs > st.Rows {
			rs = st.Rows - sc.Row
		}
		if sc.Col+cs > st.Cols {
			cs = st.Cols - sc.Col
		}
		conflict := false
		for dr := 0; dr < rs && !conflict; dr++ {
			for dc := 0; dc < cs; dc++ {
				if (dr != 0 || dc != 0) && cells[sc.Row+dr][sc.Col+dc].Covered {
					conflict = true
					break
				}
			}
		}
		if conflict {
			rs, cs = 1, 1
		}
		cell := TableCell{RowSpan: rs, ColSpan: cs}
		if sc.Background != nil && sc.Background.A > 0 {
			cell.Background = ooxFormatRGB(*sc.Background)
		}
		switch strings.ToLower(strings.TrimSpace(sc.VerticalAlign)) {
		case "top":
			cell.VAlign = TableVAlignTop
		case "bottom":
			cell.VAlign = TableVAlignBottom
		case "center", "middle":
			cell.VAlign = TableVAlignMiddle
		}
		if hasExplicitCellBorders {
			resolveBorder := func(s *ooxgo.SceneStroke, horiz bool, fixedPos, spanStart, spanEnd float64) *TableBorder {
				if s != nil {
					if tb := ooxStrokeToTableBorder(s); tb != nil {
						return tb
					}
				}
				if hasDetectedBorders {
					return matchEdgeBorder(horiz, fixedPos, spanStart, spanEnd)
				}
				return ooxTableBorderNone
			}
			cb := sc.Bounds
			if cb.Empty() {
				cb = gfxgo.Rect{Min: gfxgo.Pt(colX[sc.Col], rowY[sc.Row]), Max: gfxgo.Pt(colX[sc.Col+cs], rowY[sc.Row+rs])}
			}
			cell.Borders = TableBorders{
				Top:    resolveBorder(sc.Borders[0], true, cb.Min.Y, cb.Min.X, cb.Max.X),
				Right:  resolveBorder(sc.Borders[1], false, cb.Max.X, cb.Min.Y, cb.Max.Y),
				Bottom: resolveBorder(sc.Borders[2], true, cb.Max.Y, cb.Min.X, cb.Max.X),
				Left:   resolveBorder(sc.Borders[3], false, cb.Min.X, cb.Min.Y, cb.Max.Y),
			}
		} else if hasDetectedBorders {
			cb := sc.Bounds
			if cb.Empty() {
				cb = gfxgo.Rect{Min: gfxgo.Pt(colX[sc.Col], rowY[sc.Row]), Max: gfxgo.Pt(colX[sc.Col+cs], rowY[sc.Row+rs])}
			}
			cell.Borders = TableBorders{
				Top:    matchEdgeBorder(true, cb.Min.Y, cb.Min.X, cb.Max.X),
				Bottom: matchEdgeBorder(true, cb.Max.Y, cb.Min.X, cb.Max.X),
				Left:   matchEdgeBorder(false, cb.Min.X, cb.Min.Y, cb.Max.Y),
				Right:  matchEdgeBorder(false, cb.Max.X, cb.Min.Y, cb.Max.Y),
			}
		}
		align := strings.ToLower(strings.TrimSpace(sc.Align))
		if align != "left" && align != "center" && align != "right" && align != "justify" {
			align = "left"
		}
		var tList []*ooxgo.SceneText
		if flatCellTexts != nil {
			tList = flatCellTexts[sc.Row*st.Cols+sc.Col]
		} else if mapCellTexts != nil {
			tList = mapCellTexts[cellCoord{r: sc.Row, c: sc.Col}]
		}
		if len(tList) > 0 {
			sort.SliceStable(tList, func(i, j int) bool {
				yi := tList[i].Y
				yj := tList[j].Y
				tol := max(min(tList[i].FontSize, tList[j].FontSize)*0.45, 3.0)
				if math.Abs(yi-yj) > tol {
					return yi < yj
				}
				return tList[i].X < tList[j].X
			})
			var runs []RichTextRun
			prevY := tList[0].Y
			prevFS := max(tList[0].FontSize, 8.0)
			for _, stx := range tList {
				txt := sanitizeTableText(stx.Text)
				if txt == "" {
					continue
				}
				fs := stx.FontSize
				if !finite(fs) || fs <= 0 {
					fs = 10.5
				}
				if len(runs) > 0 && math.Abs(stx.Y-prevY) > max(min(fs, prevFS)*0.55, 3.5) {
					runs = append(runs, RichTextRun{Text: "\n", Format: TextFormat{Size: fs * ooxMMPerPt}})
				}
				clr := stx.Color
				if stx.Fill != nil && stx.Fill.Kind == ooxgo.ScenePaintSolid && stx.Fill.Color.A > 0 {
					clr = stx.Fill.Color
				}
				fam := strings.TrimSpace(stx.FontFamily)
				runs = append(runs, RichTextRun{
					Text: txt,
					Format: TextFormat{
						Font:      fam,
						Size:      fs * ooxMMPerPt,
						Bold:      stx.Bold || stx.Weight >= 600,
						Italic:    stx.Italic,
						Underline: stx.Underline || (stx.UnderlineStyle != "" && stx.UnderlineStyle != "none"),
						Strikeout: stx.Strikeout || stx.DoubleStrike,
						Color:     ooxFormatRGB(clr),
					},
				})
				prevY = stx.Y
				prevFS = fs
			}
			if len(runs) > 0 {
				cell.Content = RichText{Layout: TextLayout{Align: align, Wrap: true}, Runs: runs}
			}
		}
		if len(cell.Content.Runs) == 0 {
			if txt := sanitizeTableText(sc.Text); txt != "" {
				cell.Content = RichText{
					Layout: TextLayout{Align: align, Wrap: true},
					Runs:   []RichTextRun{{Text: txt, Format: TextFormat{Size: 10.5 * ooxMMPerPt}}},
				}
			}
		}
		cells[sc.Row][sc.Col] = cell
		for dr := 0; dr < rs; dr++ {
			for dc := 0; dc < cs; dc++ {
				if dr != 0 || dc != 0 {
					cells[sc.Row+dr][sc.Col+dc] = TableCell{Covered: true}
				}
			}
		}
	}
	defStyle := TableBorder{Style: TableBorderSolid, Width: 0.25, Color: "128 128 128"}
	if hasDetectedBorders || hasExplicitCellBorders {
		defStyle = TableBorder{Style: TableBorderNone}
	}
	tbl := Table{
		Columns: cols,
		Rows:    rows,
		Cells:   cells,
		Style:   TableStyle{Border: defStyle},
	}
	if !tableGridValid(tbl) {
		return Table{}, Box{}, false
	}
	return tbl, Box{W: totalW, H: totalH}, true
}

// ooxPathToOFDAbbreviated 将页面毫米坐标gfxgo.Path转换为相对原点ox与oy的OFD AbbreviatedData指令串
// 入参: p 页面毫米坐标路径, ox 局部原点X, oy 局部原点Y
// 返回: string OFD路径指令串, bool 是否含有效绘制指令
func ooxPathToOFDAbbreviated(p gfxgo.Path, ox, oy float64) (string, bool) {
	if p.Empty() {
		return "", false
	}
	curves := p.ToCurves(0.01)
	var stackBuf [128]byte
	b := stackBuf[:0]
	hasOp := false
	sep := func() {
		if len(b) > 0 {
			b = append(b, ' ')
		}
	}
	appendPt := func(pt gfxgo.Point) bool {
		x, y := pt.X-ox, pt.Y-oy
		if !finite(x) || !finite(y) {
			return false
		}
		b = append(b, ' ')
		b = appendCompactNumber(b, x)
		b = append(b, ' ')
		b = appendCompactNumber(b, y)
		return true
	}
	for seg := range curves.Segments() {
		switch seg.Verb {
		case gfxgo.VerbMove:
			sep()
			b = append(b, 'M')
			if !appendPt(seg.P0) {
				return "", false
			}
		case gfxgo.VerbLine:
			sep()
			b = append(b, 'L')
			if !appendPt(seg.P0) {
				return "", false
			}
			hasOp = true
		case gfxgo.VerbQuad:
			sep()
			b = append(b, 'Q')
			if !appendPt(seg.P0) || !appendPt(seg.P1) {
				return "", false
			}
			hasOp = true
		case gfxgo.VerbCubic:
			sep()
			b = append(b, 'B')
			if !appendPt(seg.P0) || !appendPt(seg.P1) || !appendPt(seg.P2) {
				return "", false
			}
			hasOp = true
		case gfxgo.VerbClose:
			sep()
			b = append(b, 'C')
			hasOp = true
		}
	}
	return string(b), hasOp
}

// ooxMapLineCap 将gfxgo线帽枚举映射为OFD Cap属性名
// 入参: c gfxgo线帽类型
// 返回: string OFD Cap值
func ooxMapLineCap(c gfxgo.LineCap) string {
	switch c {
	case gfxgo.CapRound:
		return "Round"
	case gfxgo.CapSquare:
		return "Square"
	default:
		return "Butt"
	}
}

// ooxApplyDashPattern 将缩放后的虚线数组与偏移写入OFD PathObject属性
// 入参: po 目标路径对象, dashes 虚线长度数组, offset 虚线偏移, scale 单位缩放倍率
func ooxApplyDashPattern(po *PathObject, dashes []float64, offset, scale float64) {
	if len(dashes) == 0 {
		return
	}
	var dashBuf []byte
	for i, d := range dashes {
		if i > 0 {
			dashBuf = append(dashBuf, ' ')
		}
		dashBuf = appendCompactNumber(dashBuf, d*scale)
	}
	if len(dashes) == 1 {
		dashBuf = append(dashBuf, ' ')
		dashBuf = appendCompactNumber(dashBuf, dashes[0]*scale)
	}
	po.DashPattern = string(dashBuf)
	po.DashPatternSet = true
	if offset != 0 {
		off := offset * scale
		po.DashOffset = &off
	}
}

// ooxMapLineJoin 将gfxgo连接枚举映射为OFD Join属性名
// 入参: j gfxgo连接类型
// 返回: string OFD Join值
func ooxMapLineJoin(j gfxgo.LineJoin) string {
	switch j {
	case gfxgo.JoinRound:
		return "Round"
	case gfxgo.JoinBevel:
		return "Bevel"
	default:
		return "Miter"
	}
}

// ooxFormatMatrix 紧凑格式化OFD六参数CTM变换矩阵字符串
// 入参: a, b, c, d, e, f 仿射矩阵六参数
// 返回: string OFD CTM字符串
func ooxFormatMatrix(a, b, c, d, e, f float64) string {
	var buf [128]byte
	out := appendCompactNumber(buf[:0], a)
	out = append(out, ' ')
	out = appendCompactNumber(out, b)
	out = append(out, ' ')
	out = appendCompactNumber(out, c)
	out = append(out, ' ')
	out = appendCompactNumber(out, d)
	out = append(out, ' ')
	out = appendCompactNumber(out, e)
	out = append(out, ' ')
	out = appendCompactNumber(out, f)
	return string(out)
}

// ooxRectToBox 将毫米坐标gfxgo.Rect规范化为正尺寸OFD Box
// 入参: r 毫米矩形
// 返回: Box 标准化外接框
func ooxRectToBox(r gfxgo.Rect) Box {
	w := r.Width()
	h := r.Height()
	if w < 1e-6 {
		w = 1e-6
	}
	if h < 1e-6 {
		h = 1e-6
	}
	return Box{X: r.Min.X, Y: r.Min.Y, W: w, H: h}
}

// ooxBuildClips 将页面毫米坐标裁剪栈及可选附加裁剪转换为相对宿主objBox的OFD Clips节点
// 入参: stack 裁剪栈, extra 附加裁剪, objBox 宿主对象毫米外接框
// 返回: *Clips OFD裁剪节点, bool 是否完全裁剪为空
func ooxBuildClips(stack []ooxClipEntry, extra *ooxClipEntry, objBox Box) (*Clips, bool) {
	total := len(stack)
	if extra != nil {
		total++
	}
	if total == 0 {
		return nil, false
	}
	const tol = 1e-4
	prepareEntry := func(entry *ooxClipEntry) bool {
		if !entry.cached {
			entry.cached = true
			if entry.path.Empty() {
				entry.empty = true
			} else {
				cb := entry.path.Bounds()
				cBox := ooxRectToBox(cb)
				if cb.Empty() || !xpsBoxFinite(cBox) {
					entry.empty = true
				} else if abbr, ok := ooxPathToOFDAbbreviated(entry.path, cBox.X, cBox.Y); !ok {
					entry.empty = true
				} else {
					entry.bounds = cb
					entry.cBox = cBox
					entry.abbr = abbr
				}
			}
		}
		if entry.empty {
			return false
		}
		cb := entry.bounds
		return cb.Max.X > objBox.X-tol && cb.Max.Y > objBox.Y-tol && cb.Min.X < objBox.X+objBox.W+tol && cb.Min.Y < objBox.Y+objBox.H+tol
	}
	if total == 1 {
		var entry *ooxClipEntry
		if len(stack) == 1 {
			entry = &stack[0]
		} else {
			entry = extra
		}
		if !prepareEntry(entry) {
			return nil, true
		}
		cBox := entry.cBox
		blk := &ooxSingleClipBlock{}
		blk.path[0] = PathObject{
			Boundary:        formatCompactBox(Box{X: cBox.X - objBox.X, Y: cBox.Y - objBox.Y, W: cBox.W, H: cBox.H}),
			AbbreviatedData: entry.abbr,
		}
		if entry.evenOdd {
			blk.path[0].Rule = "Even-Odd"
		}
		blk.area[0].Path = blk.path[:]
		blk.clip[0].Area = blk.area[:]
		blk.clips.Clip = blk.clip[:]
		return &blk.clips, false
	}
	clips := make([]Clip, 0, total)
	for i := range total {
		var entry *ooxClipEntry
		if i < len(stack) {
			entry = &stack[i]
		} else {
			entry = extra
		}
		if !prepareEntry(entry) {
			return nil, true
		}
		cBox := entry.cBox
		po := PathObject{
			Boundary:        formatCompactBox(Box{X: cBox.X - objBox.X, Y: cBox.Y - objBox.Y, W: cBox.W, H: cBox.H}),
			AbbreviatedData: entry.abbr,
		}
		if entry.evenOdd {
			po.Rule = "Even-Odd"
		}
		clips = append(clips, Clip{Area: []ClipArea{{Path: []PathObject{po}}}})
	}
	return &Clips{Clip: clips}, false
}

// ooxParseBoxFast 零切片分配解析OFD四浮点数Boundary字符串
// 入参: s Boundary字符串
// 返回: Box 解析结果, bool 是否合法
func ooxParseBoxFast(s string) (Box, bool) {
	var vals [4]float64
	idx := 0
	for k := range 4 {
		field, next := nextField(s, idx, false)
		if field == "" {
			return Box{}, false
		}
		v, ok := parseOFDFastFloat(field)
		if !ok || !finite(v) {
			return Box{}, false
		}
		vals[k] = v
		idx = next
	}
	if field, _ := nextField(s, idx, false); field != "" {
		return Box{}, false
	}
	if vals[2] <= 0 || vals[3] <= 0 {
		return Box{}, false
	}
	return Box{X: vals[0], Y: vals[1], W: vals[2], H: vals[3]}, true
}

// ooxTextNeedsEscape 判断原始字符串是否包含OFD TextCode需转义的控制符、反斜杠或非字符码点
// 入参: s 原始文本字符串
// 返回: bool 是否需要转义
func ooxTextNeedsEscape(s string) bool {
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b < ' ' || b == '\\' {
				return true
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == '\ufffe' || r == '\uffff' {
			return true
		}
		i += size
	}
	return false
}

// ooxIsCJKRune 判断Unicode码点是否属于中日韩表意文字、假名、谚文或全角标点区间
// 入参: r Unicode码点
// 返回: bool 是否为东亚字符
func ooxIsCJKRune(r rune) bool {
	if (r >= 0x4E00 && r <= 0x9FFF) || (r >= 0x3400 && r <= 0x4DBF) || (r >= 0x3000 && r <= 0x30FF) || (r >= 0xFF00 && r <= 0xFFEF) || (r >= 0xAC00 && r <= 0xD7AF) || (r >= 0x20000 && r <= 0x2FA1F) {
		return true
	}
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r)
}

// ooxVerticalPunctStyle 返回东亚竖排标点的顺时针旋转90度或右上象限偏移模式
// 入参: r Unicode码点
// 返回: uint8 竖排标点模式常量
func ooxVerticalPunctStyle(r rune) uint8 {
	switch r {
	case '（', '）', '《', '》', '【', '】', '「', '」', '『', '』', '〈', '〉', '〔', '〕', '｛', '｝', '［', '］', '〖', '〗',
		'“', '”', '‘', '’', '·', '‧',
		'—', '–', '―', '…', '‥', '～', '〜', '＝', '：', '；', '－':
		return ooxVertPunctRotate90
	case '。', '，', '、', '．':
		return ooxVertPunctTopRight
	}
	return ooxVertPunctNormal
}

// ooxNormalizeOTLangTag 将BCP47语言码或OpenType语言标签归一化为4字节OpenType语言系统标签
// 入参: lang 语言字符串
// 返回: string 归一化OpenType语言标签（无法识别返回空串）
func ooxNormalizeOTLangTag(lang string) string {
	s := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(lang, "_", "-")))
	if s == "" {
		return ""
	}
	switch {
	case strings.HasPrefix(s, "zh-hk"), strings.HasPrefix(s, "zh-mo"):
		return "ZHH "
	case strings.HasPrefix(s, "zh-tw"), strings.HasPrefix(s, "zh-hant"):
		return "ZHT "
	case strings.HasPrefix(s, "zh"):
		return "ZHS "
	case strings.HasPrefix(s, "ja"):
		return "JAN "
	case strings.HasPrefix(s, "ko"):
		return "KOR "
	}
	if len(s) <= 4 {
		up := strings.ToUpper(s)
		for len(up) < 4 {
			up += " "
		}
		return up
	}
	return ""
}

// ooxParseFontOTMeta 从SFNT表映射解析GSUB竖排替换、GDEF附标类、VORG垂直原点与vmtx顶部边距元数据
// 入参: tables SFNT字体表映射
// 返回: *ooxFontOTMeta OpenType排版元数据缓存
func ooxParseFontOTMeta(tables map[string][]byte) *ooxFontOTMeta {
	if len(tables) == 0 {
		return nil
	}
	meta := &ooxFontOTMeta{upem: 1000.0}
	if head := tables["head"]; len(head) >= 20 {
		if u := binary.BigEndian.Uint16(head[18:20]); u > 0 {
			meta.upem = float64(u)
		}
	}
	if vhea := tables["vhea"]; len(vhea) >= 36 {
		meta.numVMetrics = int(binary.BigEndian.Uint16(vhea[34:36]))
	}
	if vmtx := tables["vmtx"]; len(vmtx) >= 4 && meta.numVMetrics > 0 {
		meta.vmtx = vmtx
	}
	if vorg := tables["VORG"]; len(vorg) >= 8 {
		meta.hasVORG = true
		meta.defaultVOrigin = int16(binary.BigEndian.Uint16(vorg[4:6]))
		cnt := int(binary.BigEndian.Uint16(vorg[6:8]))
		if 8+cnt*4 <= len(vorg) && cnt > 0 {
			meta.vorgEntries = make([]ooxFontVORGEntry, cnt)
			for i := 0; i < cnt; i++ {
				off := 8 + i*4
				meta.vorgEntries[i] = ooxFontVORGEntry{
					gid: binary.BigEndian.Uint16(vorg[off : off+2]),
					y:   int16(binary.BigEndian.Uint16(vorg[off+2 : off+4])),
				}
			}
		}
	}
	if gdef := tables["GDEF"]; len(gdef) >= 12 {
		clsOff := int(binary.BigEndian.Uint16(gdef[4:6]))
		if clsOff > 0 && clsOff+4 <= len(gdef) {
			fmtVal := binary.BigEndian.Uint16(gdef[clsOff : clsOff+2])
			switch fmtVal {
			case 1:
				if clsOff+6 <= len(gdef) {
					startGID := binary.BigEndian.Uint16(gdef[clsOff+2 : clsOff+4])
					cnt := int(binary.BigEndian.Uint16(gdef[clsOff+4 : clsOff+6]))
					if clsOff+6+cnt*2 <= len(gdef) {
						for i := 0; i < cnt; i++ {
							if binary.BigEndian.Uint16(gdef[clsOff+6+i*2:clsOff+8+i*2]) == 3 {
								if meta.markGlyphs == nil {
									meta.markGlyphs = make(map[uint16]bool)
								}
								meta.markGlyphs[startGID+uint16(i)] = true
							}
						}
					}
				}
			case 2:
				cnt := int(binary.BigEndian.Uint16(gdef[clsOff+2 : clsOff+4]))
				if clsOff+4+cnt*6 <= len(gdef) {
					for i := 0; i < cnt; i++ {
						off := clsOff + 4 + i*6
						if binary.BigEndian.Uint16(gdef[off+4:off+6]) == 3 {
							g0 := binary.BigEndian.Uint16(gdef[off : off+2])
							g1 := binary.BigEndian.Uint16(gdef[off+2 : off+4])
							if meta.markGlyphs == nil {
								meta.markGlyphs = make(map[uint16]bool)
							}
							for g := uint32(g0); g <= uint32(g1); g++ {
								meta.markGlyphs[uint16(g)] = true
							}
						}
					}
				}
			}
		}
	}
	if gsub := tables["GSUB"]; len(gsub) >= 10 {
		scriptOff := int(binary.BigEndian.Uint16(gsub[4:6]))
		featOff := int(binary.BigEndian.Uint16(gsub[6:8]))
		lookupOff := int(binary.BigEndian.Uint16(gsub[8:10]))
		parseCoverage := func(covOff int) []uint16 {
			if covOff <= 0 || covOff+4 > len(gsub) {
				return nil
			}
			cf := binary.BigEndian.Uint16(gsub[covOff : covOff+2])
			cnt := int(binary.BigEndian.Uint16(gsub[covOff+2 : covOff+4]))
			if cf == 1 && covOff+4+cnt*2 <= len(gsub) {
				out := make([]uint16, cnt)
				for i := 0; i < cnt; i++ {
					out[i] = binary.BigEndian.Uint16(gsub[covOff+4+i*2 : covOff+6+i*2])
				}
				return out
			}
			if cf == 2 && covOff+4+cnt*6 <= len(gsub) {
				var out []uint16
				for i := 0; i < cnt; i++ {
					off := covOff + 4 + i*6
					sG := binary.BigEndian.Uint16(gsub[off : off+2])
					eG := binary.BigEndian.Uint16(gsub[off+2 : off+4])
					for g := uint32(sG); g <= uint32(eG); g++ {
						out = append(out, uint16(g))
					}
				}
				return out
			}
			return nil
		}
		applyLookup := func(lIdx int, dst map[uint16]uint16) {
			if lookupOff <= 0 || lookupOff+2 > len(gsub) {
				return
			}
			lCnt := int(binary.BigEndian.Uint16(gsub[lookupOff : lookupOff+2]))
			if lIdx < 0 || lIdx >= lCnt || lookupOff+2+lCnt*2 > len(gsub) {
				return
			}
			lPos := lookupOff + int(binary.BigEndian.Uint16(gsub[lookupOff+2+lIdx*2:lookupOff+4+lIdx*2]))
			if lPos+6 > len(gsub) {
				return
			}
			lType := binary.BigEndian.Uint16(gsub[lPos : lPos+2])
			stCnt := int(binary.BigEndian.Uint16(gsub[lPos+4 : lPos+6]))
			if lPos+6+stCnt*2 > len(gsub) {
				return
			}
			for si := 0; si < stCnt; si++ {
				stPos := lPos + int(binary.BigEndian.Uint16(gsub[lPos+6+si*2:lPos+8+si*2]))
				effType := lType
				if effType == 7 {
					if stPos < 0 || stPos > len(gsub)-8 {
						continue
					}
					effType = binary.BigEndian.Uint16(gsub[stPos+2 : stPos+4])
					extOff := binary.BigEndian.Uint32(gsub[stPos+4 : stPos+8])
					if uint64(extOff) > uint64(len(gsub)-stPos) {
						continue
					}
					stPos += int(extOff)
				}
				if effType != 1 || stPos < 0 || stPos > len(gsub)-6 {
					continue
				}
				sf := binary.BigEndian.Uint16(gsub[stPos : stPos+2])
				cov := parseCoverage(stPos + int(binary.BigEndian.Uint16(gsub[stPos+2:stPos+4])))
				if sf == 1 {
					delta := int32(int16(binary.BigEndian.Uint16(gsub[stPos+4 : stPos+6])))
					for _, g := range cov {
						dst[g] = uint16((int32(g) + delta) & 0xFFFF)
					}
				} else if sf == 2 {
					gCnt := int(binary.BigEndian.Uint16(gsub[stPos+4 : stPos+6]))
					if stPos+6+gCnt*2 <= len(gsub) {
						for ci := 0; ci < len(cov) && ci < gCnt; ci++ {
							dst[cov[ci]] = binary.BigEndian.Uint16(gsub[stPos+6+ci*2 : stPos+8+ci*2])
						}
					}
				}
			}
		}
		type featEntry struct {
			tag     string
			lookups []int
		}
		var feats []featEntry
		if featOff > 0 && featOff+2 <= len(gsub) {
			fCnt := int(binary.BigEndian.Uint16(gsub[featOff : featOff+2]))
			if featOff+2+fCnt*6 <= len(gsub) {
				feats = make([]featEntry, fCnt)
				for fi := 0; fi < fCnt; fi++ {
					rec := featOff + 2 + fi*6
					tag := string(gsub[rec : rec+4])
					fPos := featOff + int(binary.BigEndian.Uint16(gsub[rec+4:rec+6]))
					var lks []int
					if (tag == "vert" || tag == "vrt2") && fPos+4 <= len(gsub) {
						lc := int(binary.BigEndian.Uint16(gsub[fPos+2 : fPos+4]))
						if fPos+4+lc*2 <= len(gsub) {
							lks = make([]int, lc)
							for li := 0; li < lc; li++ {
								lks[li] = int(binary.BigEndian.Uint16(gsub[fPos+4+li*2 : fPos+6+li*2]))
							}
						}
					}
					feats[fi] = featEntry{tag: tag, lookups: lks}
				}
			}
		}
		collectLangSys := func(lsPos int, dst map[uint16]uint16) {
			if lsPos <= 0 || lsPos+6 > len(gsub) {
				return
			}
			fCnt := int(binary.BigEndian.Uint16(gsub[lsPos+4 : lsPos+6]))
			if lsPos+6+fCnt*2 > len(gsub) {
				return
			}
			for _, wantTag := range [2]string{"vert", "vrt2"} {
				for i := 0; i < fCnt; i++ {
					fIdx := int(binary.BigEndian.Uint16(gsub[lsPos+6+i*2 : lsPos+8+i*2]))
					if fIdx >= 0 && fIdx < len(feats) && feats[fIdx].tag == wantTag {
						for _, lk := range feats[fIdx].lookups {
							applyLookup(lk, dst)
						}
					}
				}
			}
		}
		if scriptOff > 0 && scriptOff+2 <= len(gsub) {
			sCnt := int(binary.BigEndian.Uint16(gsub[scriptOff : scriptOff+2]))
			if scriptOff+2+sCnt*6 <= len(gsub) {
				for si := 0; si < sCnt; si++ {
					rec := scriptOff + 2 + si*6
					sPos := scriptOff + int(binary.BigEndian.Uint16(gsub[rec+4:rec+6]))
					if sPos+4 > len(gsub) {
						continue
					}
					defOff := int(binary.BigEndian.Uint16(gsub[sPos : sPos+2]))
					if defOff > 0 {
						if meta.vertDefault == nil {
							meta.vertDefault = make(map[uint16]uint16)
						}
						collectLangSys(sPos+defOff, meta.vertDefault)
					}
					lsCnt := int(binary.BigEndian.Uint16(gsub[sPos+2 : sPos+4]))
					if sPos+4+lsCnt*6 <= len(gsub) {
						for lsi := 0; lsi < lsCnt; lsi++ {
							lRec := sPos + 4 + lsi*6
							lTag := string(gsub[lRec : lRec+4])
							lOff := int(binary.BigEndian.Uint16(gsub[lRec+4 : lRec+6]))
							if lOff > 0 {
								if meta.vertByLang == nil {
									meta.vertByLang = make(map[string]map[uint16]uint16)
								}
								m := meta.vertByLang[lTag]
								if m == nil {
									m = make(map[uint16]uint16)
									meta.vertByLang[lTag] = m
								}
								collectLangSys(sPos+lOff, m)
							}
						}
					}
				}
			}
		}
		if len(meta.vertDefault) == 0 {
			for _, wantTag := range [2]string{"vert", "vrt2"} {
				for _, f := range feats {
					if f.tag == wantTag && len(f.lookups) > 0 {
						if meta.vertDefault == nil {
							meta.vertDefault = make(map[uint16]uint16)
						}
						for _, lk := range f.lookups {
							applyLookup(lk, meta.vertDefault)
						}
					}
				}
			}
		}
	}
	return meta
}

// ooxFontVertGlyphForLang 按语言系统查询字体GSUB vert/vrt2竖排替换字形编号
// 入参: meta 字体OpenType元数据, gid 原始字形编号, lang 语言标识
// 返回: uint16 替换字形编号, bool 是否命中替换
func ooxFontVertGlyphForLang(meta *ooxFontOTMeta, gid uint16, lang string) (uint16, bool) {
	if meta == nil || gid == 0 {
		return 0, false
	}
	if tag := ooxNormalizeOTLangTag(lang); tag != "" {
		if m, ok := meta.vertByLang[tag]; ok {
			if vg, hit := m[gid]; hit && vg != 0 && vg != gid {
				return vg, true
			}
		}
	}
	if vg, hit := meta.vertDefault[gid]; hit && vg != 0 && vg != gid {
		return vg, true
	}
	return 0, false
}

// ooxFontIsMarkGlyph 结合Unicode组合附标类别与GDEF GlyphClassDef判断字形是否为附标
// 入参: meta 字体OpenType元数据, gid 字形编号, r Unicode码点
// 返回: bool 是否为附标字形
func ooxFontIsMarkGlyph(meta *ooxFontOTMeta, gid uint16, r rune) bool {
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) {
		return true
	}
	return meta != nil && gid != 0 && meta.markGlyphs[gid]
}

// ooxFontVerticalOriginY 查询字体VORG表的字形垂直原点纵坐标（单位FUnits）
// 入参: meta 字体OpenType元数据, gid 字形编号
// 返回: float64 垂直原点Y, bool 是否存在VORG表
func ooxFontVerticalOriginY(meta *ooxFontOTMeta, gid uint16) (float64, bool) {
	if meta == nil || !meta.hasVORG {
		return 0, false
	}
	lo, hi := 0, len(meta.vorgEntries)-1
	for lo <= hi {
		mid := (lo + hi) >> 1
		e := meta.vorgEntries[mid]
		if gid < e.gid {
			hi = mid - 1
		} else if gid > e.gid {
			lo = mid + 1
		} else {
			return float64(e.y), true
		}
	}
	return float64(meta.defaultVOrigin), true
}

// ooxFontVerticalTSB 查询字体vmtx表的字形顶部边距（单位FUnits）
// 入参: meta 字体OpenType元数据, gid 字形编号
// 返回: float64 顶部边距TSB, bool 是否存在有效vmtx条目
func ooxFontVerticalTSB(meta *ooxFontOTMeta, gid uint16) (float64, bool) {
	if meta == nil || len(meta.vmtx) < 4 || meta.numVMetrics <= 0 {
		return 0, false
	}
	idx := int(gid)
	if idx < meta.numVMetrics {
		off := idx*4 + 2
		if off+2 <= len(meta.vmtx) {
			return float64(int16(binary.BigEndian.Uint16(meta.vmtx[off : off+2]))), true
		}
		return 0, false
	}
	off := meta.numVMetrics*4 + (idx-meta.numVMetrics)*2
	if off+2 <= len(meta.vmtx) {
		return float64(int16(binary.BigEndian.Uint16(meta.vmtx[off : off+2]))), true
	}
	return 0, false
}

// ooxNormalizeFontWeightBucket 将字体字重规整到标准百位档位并同步粗体标记
// 入参: weight 原始字重, bold 原始粗体标记
// 返回: int 规整字重档位, bool 是否达到粗体阈值
func ooxNormalizeFontWeightBucket(weight int, bold bool) (int, bool) {
	if weight <= 0 {
		if bold {
			return 700, true
		}
		return 400, false
	}
	w := ((weight + 50) / 100) * 100
	if w < 100 {
		w = 100
	}
	if w > 900 {
		w = 900
	}
	if bold && w < 700 {
		w = 700
	}
	return w, w >= 600 || bold
}

// ooxNormalizeFontFamily 剥离6位子集前缀并规范化现代中英文、方正、思源、汉仪与通用印刷字族名称，同时推导字体名隐含的粗斜体标记
// 入参: raw 原始字体族或PostScript字体名
// 返回: string 规范化字体族名, bool 字体名隐含粗体, bool 字体名隐含斜体
func ooxNormalizeFontFamily(raw string) (string, bool, bool) {
	s := codecpdf.EmbeddedFontName(strings.TrimSpace(raw))
	if s == "" {
		return "Microsoft YaHei", false, false
	}
	low := strings.ToLower(s)
	inferredBold := strings.Contains(low, "bold") || strings.Contains(low, "semibold") || strings.Contains(low, "demibold") || strings.Contains(low, "extrabold") || strings.Contains(low, "black") || strings.Contains(low, "heavy") || strings.Contains(low, "medium") && strings.Contains(low, "hei") || strings.Contains(s, "粗") || strings.Contains(s, "特黑")
	inferredItalic := strings.Contains(low, "italic") || strings.Contains(low, "oblique") || strings.HasSuffix(low, "-it")
	base := s
	if idx := strings.Index(base, "--"); idx > 0 {
		base = base[:idx]
	}
	for _, suf := range []string{"-GBK-EUC-H", "-GBK-EUC-V", "-GBpc-EUC-H", "-GBpc-EUC-V", "-UniGB-UTF16-H", "-UniGB-UTF16-V", "-UTF8", "-H", "-V"} {
		if strings.HasSuffix(base, suf) && len(base) > len(suf) {
			base = base[:len(base)-len(suf)]
			break
		}
	}
	if idx := strings.IndexByte(base, ','); idx > 0 {
		base = strings.TrimSpace(base[:idx])
	}
	up := strings.ToUpper(strings.TrimSpace(base))
	var keyBuf [96]byte
	keyBytes := keyBuf[:0]
	for i := 0; i < len(base) && len(keyBytes) < len(keyBuf); i++ {
		c := base[i]
		if c == '-' || c == '_' || c == ' ' {
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		keyBytes = append(keyBytes, c)
	}
	cleanKey := string(keyBytes)
	switch {
	case strings.HasPrefix(up, "E-HZ") || strings.HasPrefix(up, "E-BKB"):
		return "Times New Roman", true, inferredItalic
	case strings.HasPrefix(up, "E-BX"):
		return "Times New Roman", inferredBold, true
	case strings.HasPrefix(up, "E-BZ") || strings.HasPrefix(up, "E-B3") || strings.HasPrefix(up, "E-FZ"):
		return "Times New Roman", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "fzxbsk") || strings.HasPrefix(cleanKey, "fzxiaobiaosong"):
		return "方正小标宋简体", inferredBold, inferredItalic
	case strings.Contains(cleanKey, "fzlan") || strings.Contains(cleanKey, "fzlth") || strings.Contains(cleanKey, "fzzhenghei") || strings.Contains(s, "方正兰亭") || strings.Contains(s, "方正正黑"):
		return "Microsoft YaHei", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "fzhtk") || strings.HasPrefix(cleanKey, "fzht") || strings.HasPrefix(cleanKey, "fzhei"):
		return "黑体", true, inferredItalic
	case strings.HasPrefix(cleanKey, "fzssk") || strings.HasPrefix(cleanKey, "fzshusong") || strings.HasPrefix(cleanKey, "stsong") || strings.HasPrefix(cleanKey, "adobesongstd"):
		return "宋体", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "fzktk") || strings.HasPrefix(cleanKey, "fzkai") || strings.HasPrefix(cleanKey, "stkaiti"):
		return "楷体", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "fzfsk") || strings.HasPrefix(cleanKey, "fzfangsong") || strings.HasPrefix(cleanKey, "stfangsong"):
		return "仿宋", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "fzzdxk") || strings.HasPrefix(cleanKey, "fzdengxian"):
		return "等线", inferredBold, inferredItalic
	case strings.Contains(cleanKey, "sourcehansans") || strings.Contains(cleanKey, "notosanscjk") || strings.Contains(cleanKey, "notosanssc") || strings.Contains(s, "思源黑体"):
		return "思源黑体", inferredBold, inferredItalic
	case strings.Contains(cleanKey, "sourcehanserif") || strings.Contains(cleanKey, "notoserifcjk") || strings.Contains(cleanKey, "notoserifsc") || strings.Contains(s, "思源宋体"):
		return "思源宋体", inferredBold, inferredItalic
	case strings.Contains(cleanKey, "pingfang") || strings.Contains(s, "苹方"):
		return "苹方", inferredBold, inferredItalic
	case strings.Contains(cleanKey, "hiraginosans") || strings.Contains(s, "冬青黑体"):
		return "冬青黑体简体中文", inferredBold, inferredItalic
	case strings.Contains(cleanKey, "microsoftyahei") || strings.Contains(cleanKey, "msyh") || strings.Contains(s, "微软雅黑"):
		return "Microsoft YaHei", inferredBold, inferredItalic
	case strings.Contains(cleanKey, "dengxian") || strings.Contains(s, "等线"):
		return "等线", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "hyqihei") || strings.HasPrefix(cleanKey, "hyzh") || strings.Contains(s, "汉仪旗黑") || strings.Contains(s, "汉仪中黑"):
		return "黑体", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "hyshusong") || strings.HasPrefix(cleanKey, "hybsong") || strings.Contains(s, "汉仪书宋"):
		return "宋体", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "hykaiti") || strings.Contains(s, "汉仪楷体"):
		return "楷体", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "hyfangsong") || strings.Contains(s, "汉仪仿宋"):
		return "仿宋", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "stzhongsong") || strings.Contains(s, "华文中宋"):
		return "华文中宋", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "stxihei") || strings.Contains(s, "华文细黑"):
		return "华文细黑", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "stheiti") || strings.HasPrefix(cleanKey, "heiti") || strings.HasPrefix(cleanKey, "adobeheitistd") || strings.Contains(cleanKey, "simhei") || strings.Contains(s, "黑体"):
		return "黑体", inferredBold, inferredItalic
	case strings.Contains(cleanKey, "simsun") || strings.Contains(cleanKey, "nsimsun") || strings.Contains(cleanKey, "songti") || strings.Contains(s, "宋体"):
		return "宋体", inferredBold, inferredItalic
	case strings.Contains(cleanKey, "kaiti") || strings.Contains(s, "楷体"):
		return "楷体", inferredBold, inferredItalic
	case strings.Contains(cleanKey, "fangsong") || strings.Contains(s, "仿宋"):
		return "仿宋", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "timesnewroman") || cleanKey == "times" || strings.HasPrefix(cleanKey, "timesroman") || strings.HasPrefix(cleanKey, "timesbold") || strings.HasPrefix(cleanKey, "timesitalic"):
		return "Times New Roman", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "couriernew") || cleanKey == "courier" || strings.HasPrefix(cleanKey, "courierbold"):
		return "Courier New", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "arial") || strings.HasPrefix(cleanKey, "helvetica") || strings.HasPrefix(cleanKey, "nimbus"):
		return "Arial", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "calibri"):
		return "Calibri", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "cambria"):
		return "Cambria", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "georgia"):
		return "Georgia", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "segoeui"):
		return "Segoe UI", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "roboto"):
		return "Roboto", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "inter"):
		return "Inter", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "consolas"):
		return "Consolas", inferredBold, inferredItalic
	case strings.HasPrefix(cleanKey, "jetbrainsmono"):
		return "JetBrains Mono", inferredBold, inferredItalic
	}
	return base, inferredBold, inferredItalic
}

// ooxFontCategory 将字族归类为衬线、无衬线黑体、楷体或等宽大类用于段落合并隔离
// 入参: fam 规范化字体族名
// 返回: string 字族大类标识
func ooxFontCategory(fam string) string {
	low := strings.ToLower(strings.TrimSpace(fam))
	switch {
	case strings.Contains(low, "黑") || strings.Contains(low, "hei") || strings.Contains(low, "yahei") || strings.Contains(low, "雅黑") || strings.Contains(low, "等线") || strings.Contains(low, "dengxian") || strings.Contains(low, "arial") || strings.Contains(low, "helvetica") || strings.Contains(low, "calibri") || strings.Contains(low, "sans"):
		return "sans"
	case strings.Contains(low, "楷") || strings.Contains(low, "kai"):
		return "kai"
	case strings.Contains(low, "courier") || strings.Contains(low, "consolas") || strings.Contains(low, "mono"):
		return "mono"
	default:
		return "serif"
	}
}

// ooxEstimateLatinWidthRatio 估算非东亚字符的视觉字宽与字号比值用于修正方正全角宽hmtx与文本拆分
// 入参: r Unicode码点
// 返回: float64 字符宽占字号的比例
func ooxEstimateLatinWidthRatio(r rune) float64 {
	if ooxIsCJKRune(r) {
		return 1.0
	}
	switch r {
	case ' ', '\t':
		return 0.28
	case 'i', 'l', 'I', '!', '|', '.', ',', ':', ';', '\'', '`':
		return 0.27
	case 'f', 'j', 'r', 't', '(', ')', '[', ']', '{', '}', '/', '\\', '-', '"':
		return 0.36
	case 'm', 'w', 'M', 'W', '@', '%', '&', '—', '–':
		return 0.74
	}
	if r >= 'A' && r <= 'Z' {
		return 0.62
	}
	if r >= '0' && r <= '9' {
		return 0.50
	}
	if r >= 'a' && r <= 'z' {
		return 0.48
	}
	return 0.52
}

// ooxShouldSuppressAutoSpace 判断前后字符是否为全角标点附带白边、紧邻汉字或单字母孤立大写首字母kerning场景以避免误插空格
// 入参: prevR 前一个码点, nextR 后一个码点, gapRatio 视觉间隙与字号比值, prevText 前片段文本, nextText 后片段文本
// 返回: bool 是否应抑制自动补空格
func ooxShouldSuppressAutoSpace(prevR, nextR rune, gapRatio float64, prevText, nextText string) bool {
	if prevR == ' ' || nextR == ' ' || prevR == '\t' || nextR == '\t' {
		return true
	}
	switch prevR {
	case '，', '。', '、', '：', '；', '！', '？', '）', '》', '」', '』', '】', '”', '’', '（', '《', '「', '『', '【', '“', '‘', '—', '…':
		return gapRatio < 0.75
	}
	switch nextR {
	case '，', '。', '、', '：', '；', '！', '？', '）', '》', '」', '』', '】', '”', '’', '（', '《', '「', '『', '【', '“', '‘', '—', '…':
		return gapRatio < 0.75
	}
	if prevR == '.' && nextR >= '0' && nextR <= '9' {
		return gapRatio < 0.85
	}
	if prevR >= '0' && prevR <= '9' && nextR == '.' {
		return gapRatio < 0.65
	}
	if ooxIsCJKRune(prevR) && ooxIsCJKRune(nextR) {
		return gapRatio < 0.48
	}
	switch nextR {
	case ',', '.', ';', ':', '!', '?', ')', ']', '}', '%', '\'', '’', '”':
		if gapRatio < 0.52 {
			return true
		}
	}
	switch prevR {
	case '(', '[', '{', '‘', '“', '$', '¥', '￥':
		if gapRatio < 0.52 {
			return true
		}
	}
	isUpperLatin := prevR >= 'A' && prevR <= 'Z'
	isLowerLatin := nextR >= 'a' && nextR <= 'z'
	if isUpperLatin && isLowerLatin {
		prevTrim := strings.TrimSpace(prevText)
		if idx := strings.LastIndexAny(prevTrim, " \t"); idx >= 0 {
			prevTrim = prevTrim[idx+1:]
		}
		if len(prevTrim) == 1 && prevTrim != "A" && prevTrim != "I" {
			if prevR == 'W' || prevR == 'T' || prevR == 'V' || prevR == 'Y' || prevR == 'F' || prevR == 'P' || prevR == 'K' {
				if gapRatio < 0.30 {
					return true
				}
			} else if gapRatio < 0.24 {
				return true
			}
		}
	}
	if ((prevR >= 'a' && prevR <= 'z') || isUpperLatin) && (isLowerLatin || (nextR >= 'A' && nextR <= 'Z')) {
		if gapRatio < 0.13 {
			return true
		}
	}
	if (prevR == '-' || prevR == '/' || prevR == '—') && gapRatio < 0.45 {
		return true
	}
	return false
}

// ooxParseRomanNumeral 解析ASCII罗马数字（1..199）或全角Unicode罗马数字（Ⅰ..Ⅻ、ⅰ..ⅻ）并返回整数值与大小写标记
// 入参: s 原始文本
// 返回: int 对应正整数, bool 是否小写, bool 是否合法罗马数字
func ooxParseRomanNumeral(s string) (int, bool, bool) {
	tr := strings.TrimSpace(s)
	if tr == "" || utf8.RuneCountInString(tr) > 10 {
		return 0, false, false
	}
	runes := []rune(tr)
	if len(runes) == 1 {
		r := runes[0]
		if r >= 0x2160 && r <= 0x216B {
			return int(r-0x2160) + 1, false, true
		}
		if r >= 0x2170 && r <= 0x217B {
			return int(r-0x2170) + 1, true, true
		}
	}
	allUpper := true
	allLower := true
	valOf := func(r rune) int {
		switch r {
		case 'I', 'i':
			return 1
		case 'V', 'v':
			return 5
		case 'X', 'x':
			return 10
		case 'L', 'l':
			return 50
		case 'C', 'c':
			return 100
		default:
			return 0
		}
	}
	total := 0
	for i, r := range runes {
		v := valOf(r)
		if v == 0 {
			return 0, false, false
		}
		if r >= 'a' && r <= 'z' {
			allUpper = false
		} else {
			allLower = false
		}
		if i+1 < len(runes) {
			nv := valOf(runes[i+1])
			if nv > v {
				total -= v
				continue
			}
		}
		total += v
	}
	if (!allUpper && !allLower) || total <= 0 || total > 199 {
		return 0, false, false
	}
	return total, allLower, true
}

// ooxIsContinuedTableCaption 判断文本行是否为中英文跨页续表标题（如表2(续)、续表、Table 2 (continued)）
// 入参: s 视觉行文本
// 返回: bool 是否为续表标题
func ooxIsContinuedTableCaption(s string) bool {
	tr := strings.TrimSpace(s)
	if tr == "" || utf8.RuneCountInString(tr) > 40 {
		return false
	}
	compact := strings.ReplaceAll(strings.ReplaceAll(tr, " ", ""), "\t", "")
	if strings.HasPrefix(compact, "续表") {
		return true
	}
	if strings.HasPrefix(compact, "表") && (strings.Contains(compact, "(续)") || strings.Contains(compact, "（续）") || strings.Contains(compact, "(续表)") || strings.Contains(compact, "（续表）")) {
		return true
	}
	low := strings.ToLower(tr)
	if strings.HasPrefix(low, "table") && (strings.Contains(low, "continued") || strings.Contains(low, "cont.")) {
		return true
	}
	return false
}

// ooxIsFigureOrTableCaption 判断文本行是否为图注或表注并返回类别标识
// 入参: s 视觉行文本
// 返回: string 类别（"table"、"figure"或空串）
func ooxIsFigureOrTableCaption(s string) string {
	tr := strings.TrimSpace(s)
	if tr == "" || utf8.RuneCountInString(tr) > 64 {
		return ""
	}
	runes := []rune(tr)
	if len(runes) >= 2 && (runes[0] == '表' || runes[0] == '图') {
		j := 1
		for j < len(runes) && runes[j] == ' ' {
			j++
		}
		if j < len(runes) && ((runes[j] >= '0' && runes[j] <= '9') || (runes[j] >= 'A' && runes[j] <= 'Z')) {
			k := j + 1
			for k < len(runes) && ((runes[k] >= '0' && runes[k] <= '9') || runes[k] == '.' || runes[k] == '-' || runes[k] == '—') {
				k++
			}
			if k == len(runes) || runes[k] == ' ' || runes[k] == '　' || runes[k] == '(' || runes[k] == '（' || runes[k] == ':' || runes[k] == '：' {
				if runes[0] == '表' {
					return "table"
				}
				return "figure"
			}
		}
	}
	low := strings.ToLower(tr)
	if strings.HasPrefix(low, "table ") {
		return "table"
	}
	if strings.HasPrefix(low, "figure ") || strings.HasPrefix(low, "fig.") || strings.HasPrefix(low, "fig ") {
		return "figure"
	}
	return ""
}

// ooxParseTOCLine 解析包含连续点线前导符与末尾页码的目录条目行
// 入参: s 视觉行文本
// 返回: string 剥离点线后的左标题, string 右侧页码, bool 是否为纯点线装饰行, bool 是否命中目录行
func ooxParseTOCLine(s string) (string, string, bool, bool) {
	tr := strings.TrimSpace(s)
	if tr == "" {
		return "", "", false, false
	}
	isDot := func(r rune) bool {
		return r == '…' || r == '.' || r == '·' || r == '．' || r == '⋯'
	}
	runes := []rune(tr)
	dotCount := 0
	nonSpace := 0
	for _, r := range runes {
		if unicode.IsSpace(r) {
			continue
		}
		nonSpace++
		if isDot(r) {
			dotCount++
		}
	}
	if nonSpace >= 3 && dotCount == nonSpace {
		return "", "", true, false
	}
	runStart, runEnd := -1, -1
	bestLen := 0
	i := 0
	for i < len(runes) {
		if !isDot(runes[i]) {
			i++
			continue
		}
		s0 := i
		dCnt := 0
		for i < len(runes) && (isDot(runes[i]) || runes[i] == ' ' || runes[i] == '\t') {
			if isDot(runes[i]) {
				dCnt++
			}
			i++
		}
		e0 := i
		for e0 > s0 && (runes[e0-1] == ' ' || runes[e0-1] == '\t') {
			e0--
		}
		if dCnt >= 3 && dCnt > bestLen {
			bestLen = dCnt
			runStart = s0
			runEnd = e0
		}
	}
	if runStart < 0 || bestLen < 3 {
		return "", "", false, false
	}
	left := strings.TrimSpace(string(runes[:runStart]))
	right := strings.TrimSpace(string(runes[runEnd:]))
	if left == "" || right == "" || utf8.RuneCountInString(right) > 12 {
		return "", "", false, false
	}
	isDigits := true
	for _, r := range right {
		if r < '0' || r > '9' {
			isDigits = false
			break
		}
	}
	if !isDigits {
		if _, _, okR := ooxParseRomanNumeral(right); !okR {
			return "", "", false, false
		}
	}
	return left, right, false, true
}

// ooxIsCodeLine 判断单行视觉文本是否属于XML或Schema代码行
// 入参: s 视觉行文本
// 返回: bool 是否为代码行
func ooxIsCodeLine(s string) bool {
	tr := strings.TrimSpace(s)
	if tr == "" {
		return false
	}
	if strings.HasPrefix(tr, "<") && (strings.Contains(tr, ">") || strings.HasPrefix(tr, "</") || strings.HasPrefix(tr, "<?") || strings.HasPrefix(tr, "<!")) {
		return true
	}
	if strings.HasPrefix(tr, "xmlns:") || strings.HasPrefix(tr, "targetNamespace=") || strings.HasSuffix(tr, "/>") {
		return true
	}
	return false
}

// ooxIsStandardClauseLine 判断行文本是否为国标或技术文档编号标题并返回建议大纲级别
// 入参: s 视觉行文本
// 返回: int 标题级别（1..4，非标题返回0）
func ooxIsStandardClauseLine(s string) int {
	tr := strings.TrimSpace(s)
	runes := []rune(tr)
	if len(runes) == 0 || len(runes) > 54 {
		return 0
	}
	last := runes[len(runes)-1]
	if last == '。' || last == '，' || last == ',' || last == '；' || last == ';' || last == '：' || last == ':' {
		return 0
	}
	compact := strings.ReplaceAll(strings.ReplaceAll(tr, " ", ""), "　", "")
	switch compact {
	case "前言", "目次", "目录", "引言", "参考文献", "索引":
		return 1
	}
	if strings.HasPrefix(compact, "附录") && len([]rune(compact)) >= 3 {
		r2 := []rune(compact)[2]
		if r2 >= 'A' && r2 <= 'Z' {
			return 1
		}
	}
	if runes[0] >= '0' && runes[0] <= '9' {
		i := 0
		dots := 0
		for i < len(runes) {
			if runes[i] >= '0' && runes[i] <= '9' {
				i++
			} else if runes[i] == '.' && i > 0 && i+1 < len(runes) && runes[i+1] >= '0' && runes[i+1] <= '9' {
				dots++
				i++
			} else {
				break
			}
		}
		if i > 0 && i < len(runes) && (runes[i] == ' ' || runes[i] == '\t' || runes[i] == '　') {
			rest := strings.TrimSpace(string(runes[i:]))
			if rest != "" && utf8.RuneCountInString(rest) <= 40 && dots <= 3 {
				return dots + 1
			}
		}
	}
	if runes[0] >= 'A' && runes[0] <= 'Z' && len(runes) >= 4 && runes[1] == '.' && runes[2] >= '0' && runes[2] <= '9' {
		i := 2
		dots := 1
		for i < len(runes) {
			if runes[i] >= '0' && runes[i] <= '9' {
				i++
			} else if runes[i] == '.' && i+1 < len(runes) && runes[i+1] >= '0' && runes[i+1] <= '9' {
				dots++
				i++
			} else {
				break
			}
		}
		if i < len(runes) && (runes[i] == ' ' || runes[i] == '\t' || runes[i] == '　') {
			rest := strings.TrimSpace(string(runes[i:]))
			if rest != "" && utf8.RuneCountInString(rest) <= 40 && dots <= 3 {
				return min(dots+1, 4)
			}
		}
	}
	return 0
}

// ooxSplitTextAtX 在网格内部竖线xCut处按字符视觉宽比例将跨列文本精准拆分为左右两段
// 入参: txt 原始提取文本, xCut 网格竖线横坐标pt
// 返回: ooxExtractedText 左侧片段, ooxExtractedText 右侧片段, bool 是否成功拆分
func ooxSplitTextAtX(txt ooxExtractedText, xCut float64) (ooxExtractedText, ooxExtractedText, bool) {
	runes := []rune(txt.text)
	if len(runes) < 2 || xCut <= txt.bounds.Min.X+1.0 || xCut >= txt.bounds.Max.X-1.0 {
		return ooxExtractedText{}, ooxExtractedText{}, false
	}
	cum := make([]float64, len(runes)+1)
	for i, r := range runes {
		cum[i+1] = cum[i] + ooxEstimateLatinWidthRatio(r)
	}
	total := cum[len(runes)]
	if total <= 0 {
		return ooxExtractedText{}, ooxExtractedText{}, false
	}
	ratio := (xCut - txt.bounds.Min.X) / txt.bounds.Width()
	target := ratio * total
	bestIdx := 1
	bestScore := math.Inf(1)
	for i := 1; i < len(runes); i++ {
		dist := math.Abs(cum[i] - target)
		score := dist
		prevR, nextR := runes[i-1], runes[i]
		if prevR == ' ' || nextR == ' ' {
			score -= 0.45
		} else if (prevR >= 'a' && prevR <= 'z') && ((nextR >= 'A' && nextR <= 'Z') || nextR == 'x') {
			score -= 0.25
		} else if (prevR >= 'a' && prevR <= 'z') && nextR == ':' {
			score += 0.35
		} else if ooxIsCJKRune(prevR) != ooxIsCJKRune(nextR) {
			score -= 0.20
		}
		if score < bestScore {
			bestScore = score
			bestIdx = i
		}
	}
	leftStr := strings.TrimSpace(string(runes[:bestIdx]))
	rightStr := strings.TrimSpace(string(runes[bestIdx:]))
	if leftStr == "" || rightStr == "" {
		return ooxExtractedText{}, ooxExtractedText{}, false
	}
	left := txt
	left.text = leftStr
	left.bounds = gfxgo.Rect{Min: txt.bounds.Min, Max: gfxgo.Pt(xCut-0.5, txt.bounds.Max.Y)}
	left.unrotBounds = left.bounds
	right := txt
	right.text = rightStr
	right.bounds = gfxgo.Rect{Min: gfxgo.Pt(xCut+0.5, txt.bounds.Min.Y), Max: txt.bounds.Max}
	right.unrotBounds = right.bounds
	return left, right, true
}

// ooxHasActiveEffects 判断SceneEffects是否包含任意有效视觉效果
// 入参: eff 视觉效果集合
// 返回: bool 是否含激活效果
func ooxHasActiveEffects(eff *ooxgo.SceneEffects) bool {
	return ooxHasBodyFilterEffects(eff) || ooxHasBackEffects(eff)
}

// ooxHasBodyFilterEffects 判断SceneEffects是否包含改变本体像素的滤镜（模糊、柔边、内阴影与effectDag滤镜）
// 入参: eff 视觉效果集合
// 返回: bool 是否含本体滤镜
func ooxHasBodyFilterEffects(eff *ooxgo.SceneEffects) bool {
	if eff == nil {
		return false
	}
	return (eff.Blur != nil && eff.Blur.Radius > 0) || (eff.SoftEdge != nil && eff.SoftEdge.Radius > 0) || eff.InnerShadow != nil || len(eff.DAGOps) > 0
}

// ooxHasBackEffects 判断SceneEffects是否包含外阴影、发光或倒影等背景特效
// 入参: eff 视觉效果集合
// 返回: bool 是否含背景特效
func ooxHasBackEffects(eff *ooxgo.SceneEffects) bool {
	if eff == nil {
		return false
	}
	return eff.OuterShadow != nil || (eff.Glow != nil && eff.Glow.Radius > 0) || eff.Reflection != nil
}

// ooxEstimateEffectBoundsPt 调用ooxgo统一高精度特效管线估算包含外阴影、透视阴影、发光、模糊、倒影与effectDag的完整离屏渲染框（单位pt）
// 入参: base 本体世界包围盒pt, eff 视觉效果集合, localMat 对象局部变换矩阵
// 返回: gfxgo.Rect 扩展后的离屏渲染框pt
func ooxEstimateEffectBoundsPt(base gfxgo.Rect, eff *ooxgo.SceneEffects, localMat gfxgo.Matrix) gfxgo.Rect {
	if eff == nil || base.Empty() {
		return base
	}
	if localMat.IsZero() {
		localMat = gfxgo.Identity()
	}
	out := ooxgo.EstimateSceneEffectsBounds(base, eff, localMat)
	return gfxgo.Rect{Min: gfxgo.Pt(out.Min.X-2.0, out.Min.Y-2.0), Max: gfxgo.Pt(out.Max.X+2.0, out.Max.Y+2.0)}
}

// ooxRecordWithEffects 携带对象局部变换矩阵委托ooxgo.RecordSceneEffects按OOXML标准顺序录制外阴影、透视阴影、发光、本体滤镜、倒影与effectDag滤镜
// 入参: rec 录制器, eff 视觉效果集合, worldBounds 世界包围盒pt, localMat 对象局部变换矩阵, filterScale 像素缩放倍率, includeBody 是否绘制本体, draw 本体绘制闭包
func ooxRecordWithEffects(rec *gfxgo.Recorder, eff *ooxgo.SceneEffects, worldBounds gfxgo.Rect, localMat gfxgo.Matrix, filterScale float64, includeBody bool, draw func(r *gfxgo.Recorder)) {
	if !ooxHasActiveEffects(eff) {
		if includeBody {
			draw(rec)
		}
		return
	}
	if filterScale <= 0 {
		filterScale = 1.0
	}
	if localMat.IsZero() {
		localMat = gfxgo.Identity()
	}
	p := localMat.AffineParams()
	distScale := 0.5 * (math.Hypot(p[0], p[1]) + math.Hypot(p[2], p[3]))
	if !finite(distScale) || distScale <= 0 {
		distScale = 1.0
	}
	ooxgo.RecordSceneEffects(rec, eff, worldBounds, localMat, distScale, filterScale, includeBody, draw)
}

// ooxScaleSceneGradientStops 按附加不透明度缩放场景渐变停靠点颜色
// 入参: src 原始场景停靠点, op 附加不透明度(0至1)
// 返回: []gfxgo.ColorStop 缩放后的gfxgo停靠点列表
func ooxScaleSceneGradientStops(src []ooxgo.SceneGradientStop, op float32) []gfxgo.ColorStop {
	out := make([]gfxgo.ColorStop, len(src))
	for i, st := range src {
		c := st.Color
		c.A *= op
		out[i] = gfxgo.ColorStop{Offset: st.Offset, Color: c}
	}
	return out
}

// ooxBasicScenePaintToGFX 将纯色、线性渐变或径向渐变ScenePaint转换为gfxgo.Paint
// 入参: paint 场景画刷, opacity 附加不透明度
// 返回: gfxgo.Paint gfxgo着色画刷, bool 是否为基础原生矢量画刷且有效
func ooxBasicScenePaintToGFX(paint ooxgo.ScenePaint, opacity float64) (gfxgo.Paint, bool) {
	op := float32(ooxClampOpacity(opacity))
	switch paint.Kind {
	case ooxgo.ScenePaintSolid:
		c := paint.Color
		c.A *= op
		if c.A <= 1e-6 {
			return gfxgo.Paint{}, false
		}
		return gfxgo.Solid(c), true
	case ooxgo.ScenePaintLinear:
		ex := paint.Extra
		if ex == nil || len(ex.Stops) == 0 {
			return gfxgo.Paint{}, false
		}
		return gfxgo.LinearGradient(ex.Start, ex.End, ooxScaleSceneGradientStops(ex.Stops, op), ex.Spread), true
	case ooxgo.ScenePaintRadial:
		ex := paint.Extra
		if ex == nil || len(ex.Stops) == 0 {
			return gfxgo.Paint{}, false
		}
		r := ex.Radius
		if r <= 0 && ex.StartRadius <= 0 {
			r = 1.0
		}
		return gfxgo.RadialGradient(ex.Start, ex.StartRadius, ex.End, r, ooxScaleSceneGradientStops(ex.Stops, op), ex.Spread), true
	default:
		return gfxgo.Paint{}, false
	}
}

// ooxNativePDFScenePaint 判定OOX场景画刷是否可见及是否可直接映射为原生PDF矢量画刷（含半透明渐变或Repeat/Reflect时走离屏合成）
// 入参: paint 场景画刷, opacity 附加不透明度
// 返回: gfxgo.Paint 原生PDF可用画刷, bool 画刷是否有可见输出, bool 是否支持原生PDF矢量输出
func ooxNativePDFScenePaint(paint ooxgo.ScenePaint, opacity float64) (gfxgo.Paint, bool, bool) {
	op := float32(ooxClampOpacity(opacity))
	if op <= 1e-6 {
		return gfxgo.Paint{}, false, true
	}
	switch paint.Kind {
	case ooxgo.ScenePaintNone:
		return gfxgo.Paint{}, false, true
	case ooxgo.ScenePaintSolid:
		c := paint.Color
		c.A *= op
		if c.A <= 1e-6 {
			return gfxgo.Paint{}, false, true
		}
		return gfxgo.Solid(c), true, true
	case ooxgo.ScenePaintLinear, ooxgo.ScenePaintRadial:
		ex := paint.Extra
		if ex == nil || len(ex.Stops) == 0 {
			return gfxgo.Paint{}, false, true
		}
		anyVisible := false
		anyTranslucent := false
		for _, st := range ex.Stops {
			a := float64(st.Color.A) * float64(op)
			if a > 1e-6 {
				anyVisible = true
			}
			if a < 1-1e-4 {
				anyTranslucent = true
			}
		}
		if !anyVisible {
			return gfxgo.Paint{}, false, true
		}
		if anyTranslucent || ex.Spread == gfxgo.SpreadRepeat || ex.Spread == gfxgo.SpreadReflect || strings.TrimSpace(ex.GradientFlip) != "" || !ex.TileRect.Empty() || (ex.RotateWithShape != nil && !*ex.RotateWithShape) {
			return gfxgo.Paint{}, true, false
		}
		gp, ok := ooxBasicScenePaintToGFX(paint, opacity)
		if !ok {
			return gfxgo.Paint{}, true, false
		}
		if alpha, native := codecpdf.ShadingPaintUniformAlpha(gp); native && alpha == 255 {
			return gp, true, true
		}
		return gfxgo.Paint{}, true, false
	case ooxgo.ScenePaintSweep, ooxgo.ScenePaintPathGradient:
		if paint.Extra != nil {
			for _, st := range paint.Extra.Stops {
				if float64(st.Color.A)*float64(op) > 1e-6 {
					return gfxgo.Paint{}, true, false
				}
			}
		}
		return gfxgo.Paint{}, false, true
	case ooxgo.ScenePaintPattern:
		var bgA float32
		if paint.Extra != nil {
			bgA = paint.Extra.BackgroundColor.A
		}
		if float64(paint.Color.A)*float64(op) <= 1e-6 && float64(bgA)*float64(op) <= 1e-6 {
			return gfxgo.Paint{}, false, true
		}
		return gfxgo.Paint{}, true, false
	case ooxgo.ScenePaintImage:
		if paint.Extra == nil || len(paint.Extra.ImageData) == 0 {
			return gfxgo.Paint{}, false, true
		}
		return gfxgo.Paint{}, true, false
	default:
		return gfxgo.Paint{}, false, true
	}
}

// ooxJPEGNormalizeInfo 检测JPEG是否携带需校正的EXIF方向(2..8)、Adobe CMYK四通道或非sRGB色彩配置
// 入参: ctx 取消上下文, data 原始图像字节
// 返回: bool 是否必须解码校正并转标准sRGB, int 解析出的EXIF方向值(1..8)
func ooxJPEGNormalizeInfo(ctx context.Context, data []byte) (bool, int) {
	if !baseimage.IsJPEG(data) {
		return false, 1
	}
	orientation, hasICC, rawSafe := ooxDirectInspectJPEG(data)
	if orientation != 1 || !rawSafe {
		return true, orientation
	}
	if hasICC {
		enc, imgFmt, err := baseimage.DecodeContext(ctx, data)
		if err != nil || imgFmt != "jpeg" {
			return true, orientation
		}
		if eImg, ok := enc.(*baseimage.EncodedImage); ok && eImg != nil && (eImg.NeedsColorTransform() || eImg.ColorModel() == color.CMYKModel) {
			return true, orientation
		}
		return false, 1
	}
	cfg, imgFmt, err := baseimage.DecodeConfigDataContext(ctx, data)
	if err != nil || imgFmt != "jpeg" {
		return true, orientation
	}
	if cfg.ColorModel == color.CMYKModel {
		return true, orientation
	}
	return false, 1
}

// ooxImage3DBoundsPt 根据SceneImage的Scene3D与Shape3D属性计算外扩后的页面pt渲染包围盒
// 入参: img 场景图像, matPt 局部到页面pt矩阵, eff 生效特效
// 返回: gfxgo.Rect 外扩后的世界pt包围盒
func ooxImage3DBoundsPt(img *ooxgo.SceneImage, matPt gfxgo.Matrix, eff *ooxgo.SceneEffects) gfxgo.Rect {
	wb := img.Bounds.Transform(matPt)
	rb := ooxEstimateEffectBoundsPt(wb, eff, matPt)
	pad := 0.0
	if img.Shape3D != nil {
		pad += max(img.Shape3D.ExtrusionHeight, 0) + max(img.Shape3D.ContourWidth, 0) + max(img.Shape3D.BevelTopWidth, 0) + max(img.Shape3D.BevelBottomWidth, 0)
	}
	if img.Scene3D != nil {
		pad = max(pad, max(wb.Width(), wb.Height())*0.20)
	}
	if pad > 0 {
		rb = gfxgo.Rect{
			Min: gfxgo.Pt(rb.Min.X-pad, rb.Min.Y-pad),
			Max: gfxgo.Pt(rb.Max.X+pad, rb.Max.Y+pad),
		}
	}
	return rb
}

// ooxIsNonNormalBlend 判断图形混合模式是否为非Normal的有效混合模式
// 入参: mode 图形混合模式
// 返回: bool 是否为非Normal混合模式
func ooxIsNonNormalBlend(mode gfxgo.BlendMode) bool {
	return mode != gfxgo.BlendNormal && mode != 0
}

// ooxCloseScenePrefix 截取elems[:endIdx+1]并按未闭合栈深度补齐GroupPop与ClipPop以形成合法子场景前缀
// 入参: elems 完整场景元素切片, endIdx 截止索引（含）
// 返回: []ooxgo.SceneElement 完整闭合的前缀元素切片
func ooxCloseScenePrefix(elems []ooxgo.SceneElement, endIdx int) []ooxgo.SceneElement {
	if endIdx < 0 || endIdx >= len(elems) {
		return nil
	}
	var openStack []ooxgo.SceneElementKind
	for i := 0; i <= endIdx; i++ {
		switch elems[i].Kind {
		case ooxgo.SceneElementGroupPush:
			openStack = append(openStack, ooxgo.SceneElementGroupPop)
		case ooxgo.SceneElementGroupPop:
			if len(openStack) > 0 && openStack[len(openStack)-1] == ooxgo.SceneElementGroupPop {
				openStack = openStack[:len(openStack)-1]
			}
		case ooxgo.SceneElementClipPush:
			openStack = append(openStack, ooxgo.SceneElementClipPop)
		case ooxgo.SceneElementClipPop:
			if len(openStack) > 0 && openStack[len(openStack)-1] == ooxgo.SceneElementClipPop {
				openStack = openStack[:len(openStack)-1]
			}
		}
	}
	out := make([]ooxgo.SceneElement, 0, endIdx+1+len(openStack))
	out = append(out, elems[:endIdx+1]...)
	for i := len(openStack) - 1; i >= 0; i-- {
		out = append(out, ooxgo.SceneElement{Kind: openStack[i]})
	}
	return out
}

// ooxScenePaintToGFX 将ooxgo.ScenePaint转换为离屏gfxgo.Paint（支持渐变、预置图案与平铺位图）
// 入参: ctx 取消上下文, paint 场景画刷, opacity 附加不透明度
// 返回: gfxgo.Paint gfxgo着色画刷, bool 是否有效
func ooxScenePaintToGFX(ctx context.Context, paint ooxgo.ScenePaint, opacity float64) (gfxgo.Paint, bool) {
	if gp, ok := ooxBasicScenePaintToGFX(paint, opacity); ok {
		return gp, true
	}
	ex := paint.Extra
	if ex == nil {
		return gfxgo.Paint{}, false
	}
	op := float32(ooxClampOpacity(opacity))
	switch paint.Kind {
	case ooxgo.ScenePaintSweep:
		if len(ex.Stops) == 0 {
			return gfxgo.Paint{}, false
		}
		return gfxgo.SweepGradient(ex.Start, ex.StartAngle, ex.EndAngle, ooxScaleSceneGradientStops(ex.Stops, op), ex.Spread), true
	case ooxgo.ScenePaintPathGradient:
		if len(ex.Stops) == 0 {
			return gfxgo.Paint{}, false
		}
		b := ex.Bounds
		if b.Empty() {
			c := ex.Stops[len(ex.Stops)-1].Color
			c.A *= op
			return gfxgo.Solid(c), true
		}
		center, r := ooxPathGradientCenterRadius(b, ex.FillToRect)
		return gfxgo.RadialGradient(center, 0, center, max(r, 1.0), ooxScaleSceneGradientStops(ex.Stops, op), gfxgo.SpreadPad), true
	case ooxgo.ScenePaintPattern:
		bits, ok := ooxgo.PatternBits(ex.Pattern)
		if !ok {
			bits, _ = ooxgo.PatternBits("pct50")
		}
		img := image.NewNRGBA(image.Rect(0, 0, 8, 8))
		fg := color.NRGBA{R: uint8(clampUnitByte(float64(paint.Color.R))), G: uint8(clampUnitByte(float64(paint.Color.G))), B: uint8(clampUnitByte(float64(paint.Color.B))), A: uint8(clampUnitByte(float64(paint.Color.A) * float64(op)))}
		bg := color.NRGBA{R: uint8(clampUnitByte(float64(ex.BackgroundColor.R))), G: uint8(clampUnitByte(float64(ex.BackgroundColor.G))), B: uint8(clampUnitByte(float64(ex.BackgroundColor.B))), A: uint8(clampUnitByte(float64(ex.BackgroundColor.A) * float64(op)))}
		for y := 0; y < 8; y++ {
			for x := 0; x < 8; x++ {
				if (bits[y]>>(7-uint(x)))&1 != 0 {
					img.SetNRGBA(x, y, fg)
				} else {
					img.SetNRGBA(x, y, bg)
				}
			}
		}
		surf, err := gfxgo.SurfaceFromImage(img, gfxgo.SRGB())
		if err != nil {
			return gfxgo.Solid(paint.Color), true
		}
		return gfxgo.PatternPaint(gfxgo.PatternSpec{Surface: surf, Bounds: gfxgo.RectXYWH(0, 0, 8, 8), XStep: 8, YStep: 8, Matrix: gfxgo.Scale(0.75, 0.75), Filter: gfxgo.FilterNearest}), true
	case ooxgo.ScenePaintImage:
		if len(ex.ImageData) == 0 {
			return gfxgo.Paint{}, false
		}
		dec, _, err := baseimage.DecodePixelsContext(ctx, ex.ImageData)
		if err != nil || dec == nil {
			return gfxgo.Paint{}, false
		}
		if ooxHasImageColorEffects(ex.ImageEffects) {
			var effErr error
			dec, effErr = ooxApplyImageColorEffectsContext(ctx, dec, ex.ImageEffects)
			if effErr != nil || dec == nil {
				return gfxgo.Paint{}, false
			}
		}
		surf, err := gfxgo.SurfaceFromImage(dec, gfxgo.SRGB())
		if err != nil {
			return gfxgo.Paint{}, false
		}
		b := dec.Bounds()
		sx, sy := ex.TileScaleX, ex.TileScaleY
		if sx <= 0 {
			sx = 1.0
		}
		if sy <= 0 {
			sy = 1.0
		}
		tw := float64(b.Dx()) * 0.75 * sx
		th := float64(b.Dy()) * 0.75 * sy
		ox, oy := ooxTileOriginPt(ex.Bounds, tw, th, ex.TileOffsetX, ex.TileOffsetY, ex.TileAlign)
		return gfxgo.PatternPaint(gfxgo.PatternSpec{
			Surface: surf,
			Bounds:  gfxgo.RectXYWH(0, 0, float64(b.Dx()), float64(b.Dy())),
			XStep:   float64(b.Dx()),
			YStep:   float64(b.Dy()),
			Matrix:  gfxgo.Translate(ox, oy).Mul(gfxgo.Scale(0.75*sx, 0.75*sy)),
			Filter:  gfxgo.FilterBilinear,
		}), true
	default:
		return gfxgo.Paint{}, false
	}
}

// ooxRecordSceneStrokeGFX 将场景描边（含内描边、复合线型与虚线）录制到gfxgo.Recorder
// 入参: rec 录制器, path 目标矢量路径, st 描边配置, paint 描边画刷
func ooxRecordSceneStrokeGFX(rec *gfxgo.Recorder, path gfxgo.Path, st *ooxgo.SceneStroke, paint gfxgo.Paint) {
	if path.Empty() || st == nil || st.Width <= 0 {
		return
	}
	align := gfxgo.AlignCenter
	var dashes []float64
	var dashOffset float64
	var compound string
	if st.Extra != nil {
		if strings.EqualFold(strings.TrimSpace(st.Extra.Align), "in") && ooxPathHasClosedSubpath(path) {
			align = gfxgo.AlignInside
		}
		dashes = st.Extra.Dash
		dashOffset = st.Extra.DashOffset
		compound = st.Extra.Compound
	}
	miter := st.MiterLimit
	var miterPtr *float64
	if miter > 0 {
		miterPtr = &miter
	}
	style := gfxgo.StrokeStyle{
		Width:      st.Width,
		Cap:        st.Cap,
		Join:       st.Join,
		MiterLimit: miterPtr,
		Dashes:     dashes,
		DashOffset: dashOffset,
		Align:      align,
	}
	bands := ooxCompoundBands(compound)
	if len(bands) == 0 {
		rec.Stroke(path, style, paint)
		return
	}
	for _, band := range bands {
		subStyle := style
		subStyle.Width = max(band[1]*st.Width, 0.05)
		subStyle.Align = gfxgo.AlignCenter
		rec.Stroke(ooxOffsetPath(path, band[0]*st.Width), subStyle, paint)
	}
}

// ooxRecordSceneTextPlanToGFX 将预构建的SceneText离屏绘制计划、浮雕阴文与视觉效果录制到gfxgo.Recorder
// 入参: rec 录制器, plan 预构建字形绘制计划, opacity 不透明度, filterScale 像素倍率, eff 视觉效果, includeBody 是否绘制文本本体
func ooxRecordSceneTextPlanToGFX(rec *gfxgo.Recorder, plan *ooxTextGFXPlan, opacity, filterScale float64, eff *ooxgo.SceneEffects, includeBody bool) {
	if rec == nil || plan == nil || plan.worldBounds.Empty() {
		return
	}
	drawBody := func(r *gfxgo.Recorder) {
		r.Save()
		r.Concat(plan.matPt)
		if (plan.emboss || plan.imprint) && len(plan.monoPaths) > 0 {
			off := max(plan.fontSize*0.045, 0.45)
			tlClr := gfxgo.Color{R: 1, G: 1, B: 1, A: 0.78}
			brClr := gfxgo.Color{R: 0.25, G: 0.25, B: 0.25, A: 0.65}
			if plan.imprint && !plan.emboss {
				tlClr, brClr = brClr, tlClr
			}
			r.Save()
			r.Concat(gfxgo.Translate(-off, -off))
			for _, mp := range plan.monoPaths {
				r.Fill(mp, gfxgo.FillNonZero, gfxgo.Solid(tlClr))
			}
			r.Restore()
			r.Save()
			r.Concat(gfxgo.Translate(off, off))
			for _, mp := range plan.monoPaths {
				r.Fill(mp, gfxgo.FillNonZero, gfxgo.Solid(brClr))
			}
			r.Restore()
		}
		for _, mp := range plan.monoPaths {
			if plan.hasFill {
				r.Fill(mp, gfxgo.FillNonZero, plan.fillPaint)
			}
			if plan.hasStroke {
				ooxRecordSceneStrokeGFX(r, mp, plan.stroke, plan.strokePaint)
			}
		}
		for _, cl := range plan.colorLayers {
			r.Fill(cl.path, gfxgo.FillNonZero, cl.paint)
		}
		for _, bm := range plan.bitmaps {
			r.DrawImage(bm.surf, bm.rect, gfxgo.FilterBilinear, 1.0)
		}
		r.Restore()
	}
	useOp := opacity > 0 && opacity < 1-1e-4
	if useOp {
		op := float32(opacity)
		rec.PushLayer(gfxgo.LayerSpec{Opacity: &op, Isolated: true})
	}
	ooxRecordWithEffects(rec, eff, plan.worldBounds, plan.matPt, filterScale, includeBody, drawBody)
	if useOp {
		rec.PopLayer()
	}
}

// ooxFindMatchingGroupPop 查找与指定SceneElementGroupPush配对的SceneElementGroupPop索引
// 入参: elems 场景元素列表, pushIdx GroupPush索引
// 返回: int 配对的GroupPop索引，未匹配返回-1
func ooxFindMatchingGroupPop(elems []ooxgo.SceneElement, pushIdx int) int {
	depth := 0
	for i := pushIdx; i < len(elems); i++ {
		if elems[i].Kind == ooxgo.SceneElementGroupPush {
			depth++
		} else if elems[i].Kind == ooxgo.SceneElementGroupPop {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// ooxAnalyzeGroupContents 统计合成组内可视绘制元素总数以及是否仅包含单个纯文本元素
// 入参: elems 组内子元素切片
// 返回: int 可视元素数, bool 是否仅含单个文本元素
func ooxAnalyzeGroupContents(elems []ooxgo.SceneElement) (int, bool) {
	visual := 0
	textCount := 0
	for _, el := range elems {
		switch el.Kind {
		case ooxgo.SceneElementPath:
			if el.Path != nil && !el.Path.Path.Empty() {
				visual++
			}
		case ooxgo.SceneElementImage:
			if el.Image != nil && len(el.Image.Data) > 0 && !el.Image.Bounds.Empty() {
				visual++
			}
		case ooxgo.SceneElementText:
			if el.Text != nil && (el.Text.Text != "" || len(el.Text.Glyphs) > 0) {
				visual++
				textCount++
			}
		}
	}
	return visual, visual == 1 && textCount == 1
}

// ooxEncodeTextValue 将Unicode字符序列按OFD TextCode转义规范编码为文本内容
// 入参: runes 字符切片
// 返回: string OFD TextCode文本
func ooxEncodeTextValue(runes []rune) string {
	needsEscape := false
	for _, r := range runes {
		if r < ' ' || r == '\\' || r == '\ufffe' || r == '\uffff' {
			needsEscape = true
			break
		}
	}
	if !needsEscape {
		return string(runes)
	}
	var sb strings.Builder
	sb.Grow(len(runes) * 2)
	for _, r := range runes {
		if r < ' ' || r == '\\' || r == '\ufffe' || r == '\uffff' {
			fmt.Fprintf(&sb, "\\%04X", r)
		} else {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// ooxDocProperties 将当前OFD阅读器的DocInfo元数据映射为ooxgo.DocumentProperties
// 入参: r 渲染器
// 返回: ooxgo.DocumentProperties OOXML文档属性
func ooxDocProperties(r *Renderer) ooxgo.DocumentProperties {
	props := ooxgo.DocumentProperties{Application: ofdCreator}
	if r == nil || r.reader == nil {
		return props
	}
	info, err := r.reader.DocInfo()
	if err != nil || info == nil {
		return props
	}
	props.Title = strings.TrimSpace(sanitizeXMLString(info.Title))
	props.Subject = strings.TrimSpace(sanitizeXMLString(info.Subject))
	props.Creator = strings.TrimSpace(sanitizeXMLString(info.Author))
	props.Description = strings.TrimSpace(sanitizeXMLString(info.Abstract))
	props.Created = strings.TrimSpace(sanitizeXMLString(info.CreationDate))
	props.Modified = strings.TrimSpace(sanitizeXMLString(info.ModDate))
	if creator := strings.TrimSpace(sanitizeXMLString(info.Creator)); creator != "" {
		props.Application = creator
		if v := strings.TrimSpace(sanitizeXMLString(info.CreatorVersion)); v != "" {
			props.AppVersion = v
		}
	}
	if v := strings.TrimSpace(sanitizeXMLString(info.DocUsage)); v != "" {
		props.Category = v
	}
	if v := strings.TrimSpace(sanitizeXMLString(info.DocID)); v != "" {
		props.Identifier = v
	}
	if len(info.Keywords) > 0 {
		var parts []string
		for _, kw := range info.Keywords {
			if s := strings.TrimSpace(sanitizeXMLString(kw)); s != "" {
				parts = append(parts, s)
			}
		}
		props.Keywords = strings.Join(parts, ", ")
	}
	if info.CustomDatas != nil && len(info.CustomDatas.CustomData) > 0 {
		custom := make([]ooxgo.DocumentCustomProperty, 0, len(info.CustomDatas.CustomData))
		indexByLower := make(map[string]int, len(info.CustomDatas.CustomData))
		for _, cd := range info.CustomDatas.CustomData {
			name := strings.TrimSpace(sanitizeXMLString(cd.Name))
			if name == "" {
				continue
			}
			val := sanitizeXMLString(cd.Value)
			lower := strings.ToLower(name)
			if idx, ok := indexByLower[lower]; ok {
				custom[idx] = ooxgo.DocumentCustomProperty{Name: name, Type: "lpwstr", Value: val}
			} else {
				indexByLower[lower] = len(custom)
				custom = append(custom, ooxgo.DocumentCustomProperty{Name: name, Type: "lpwstr", Value: val})
			}
		}
		if len(custom) > 0 {
			props.Custom = custom
		}
	}
	return props
}

// ooxRGBAtoGFX 将OFD预乘color.RGBA转换为非预乘gfxgo.Color
// 入参: c 预乘RGBA颜色
// 返回: gfxgo.Color 非预乘颜色
func ooxRGBAtoGFX(c color.RGBA) gfxgo.Color {
	n := unpremultiplyRGBA(c)
	return gfxgo.Color{
		R: float32(n.R) / 255.0,
		G: float32(n.G) / 255.0,
		B: float32(n.B) / 255.0,
		A: float32(n.A) / 255.0,
	}
}

// ooxParseRGBString 解析OFD空格分隔的RGB三元组颜色字符串为gfxgo.Color
// 入参: raw OFD颜色字符串
// 返回: gfxgo.Color 非预乘颜色, bool 是否解析成功
func ooxParseRGBString(raw string) (gfxgo.Color, bool) {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) < 3 {
		return gfxgo.Color{}, false
	}
	r, err1 := parseColorComponent(fields[0])
	g, err2 := parseColorComponent(fields[1])
	b, err3 := parseColorComponent(fields[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return gfxgo.Color{}, false
	}
	return gfxgo.Color{
		R: float32(clampColor(r)) / 255.0,
		G: float32(clampColor(g)) / 255.0,
		B: float32(clampColor(b)) / 255.0,
		A: 1.0,
	}, true
}

// ooxResolvePaintToScene 将OFD Paint画刷转换为单位为pt的ooxgo.ScenePaint
// 入参: paint OFD画刷, shading 局部毫米到页面毫米的渐变矩阵
// 返回: *ooxgo.ScenePaint 场景画刷，不可见时返回nil
func ooxResolvePaintToScene(paint Paint, shading Matrix) *ooxgo.ScenePaint {
	switch paint.Kind {
	case PaintSolid:
		if paint.Color.A == 0 {
			return nil
		}
		sp := ooxgo.SolidScenePaint(ooxRGBAtoGFX(paint.Color))
		return &sp
	case PaintLinear:
		if paint.Gradient == nil || len(paint.Gradient.Stops) == 0 {
			return nil
		}
		sx, sy := shading.Transform(paint.Gradient.Start.X, paint.Gradient.Start.Y)
		ex, ey := shading.Transform(paint.Gradient.End.X, paint.Gradient.End.Y)
		stops := make([]ooxgo.SceneGradientStop, len(paint.Gradient.Stops))
		for i, st := range paint.Gradient.Stops {
			stops[i] = ooxgo.SceneGradientStop{Offset: st.Offset, Color: ooxRGBAtoGFX(st.Color)}
		}
		sp := ooxgo.LinearScenePaint(gfxgo.Pt(sx*ooxPtPerMM, sy*ooxPtPerMM), gfxgo.Pt(ex*ooxPtPerMM, ey*ooxPtPerMM), stops)
		return &sp
	case PaintRadial:
		if paint.Gradient == nil || len(paint.Gradient.Stops) == 0 {
			return nil
		}
		cx, cy := shading.Transform(paint.Gradient.End.X, paint.Gradient.End.Y)
		scale := math.Sqrt(math.Abs(shading.a*shading.d - shading.b*shading.c))
		if scale <= 0 {
			scale = 1
		}
		stops := make([]ooxgo.SceneGradientStop, len(paint.Gradient.Stops))
		for i, st := range paint.Gradient.Stops {
			stops[i] = ooxgo.SceneGradientStop{Offset: st.Offset, Color: ooxRGBAtoGFX(st.Color)}
		}
		sp := ooxgo.RadialScenePaint(gfxgo.Pt(cx*ooxPtPerMM, cy*ooxPtPerMM), paint.Gradient.EndRadius*scale*ooxPtPerMM, stops)
		return &sp
	default:
		return nil
	}
}

// ooxMapOFDCap 将OFD线帽名称映射为gfxgo.LineCap
// 入参: capStr OFD Cap名称
// 返回: gfxgo.LineCap gfxgo线帽
func ooxMapOFDCap(capStr string) gfxgo.LineCap {
	switch strings.ToLower(strings.TrimSpace(capStr)) {
	case "round":
		return gfxgo.CapRound
	case "square":
		return gfxgo.CapSquare
	default:
		return gfxgo.CapButt
	}
}

// ooxMapOFDJoin 将OFD连接名称映射为gfxgo.LineJoin
// 入参: joinStr OFD Join名称
// 返回: gfxgo.LineJoin gfxgo连接
func ooxMapOFDJoin(joinStr string) gfxgo.LineJoin {
	switch strings.ToLower(strings.TrimSpace(joinStr)) {
	case "round":
		return gfxgo.JoinRound
	case "bevel":
		return gfxgo.JoinBevel
	default:
		return gfxgo.JoinMiter
	}
}

// ooxGeometryPathToGFX 将页面pt坐标GeometryPath无损转换为gfxgo.Path（圆弧自动转为三次贝塞尔）
// 入参: gp 页面pt坐标路径
// 返回: gfxgo.Path 转换后的路径, gfxgo.Rect 外接矩形, bool 是否有效
func ooxGeometryPathToGFX(gp GeometryPath) (gfxgo.Path, gfxgo.Rect, bool) {
	if len(gp) == 0 {
		return gfxgo.Path{}, gfxgo.Rect{}, false
	}
	var pb gfxgo.PathBuilder
	var cur Point
	hasStart := false
	for _, seg := range gp {
		switch seg.Verb {
		case GeometryMove:
			if !finite(seg.End.X) || !finite(seg.End.Y) {
				continue
			}
			pb.MoveTo(gfxgo.Pt(seg.End.X, seg.End.Y))
			cur = seg.End
			hasStart = true
		case GeometryLine:
			if !hasStart || !finite(seg.End.X) || !finite(seg.End.Y) {
				continue
			}
			pb.LineTo(gfxgo.Pt(seg.End.X, seg.End.Y))
			cur = seg.End
		case GeometryQuad:
			if !hasStart || !finite(seg.Control1.X) || !finite(seg.Control1.Y) || !finite(seg.End.X) || !finite(seg.End.Y) {
				continue
			}
			pb.QuadTo(gfxgo.Pt(seg.Control1.X, seg.Control1.Y), gfxgo.Pt(seg.End.X, seg.End.Y))
			cur = seg.End
		case GeometryCubic:
			if !hasStart || !finite(seg.Control1.X) || !finite(seg.Control1.Y) || !finite(seg.Control2.X) || !finite(seg.Control2.Y) || !finite(seg.End.X) || !finite(seg.End.Y) {
				continue
			}
			pb.CubicTo(gfxgo.Pt(seg.Control1.X, seg.Control1.Y), gfxgo.Pt(seg.Control2.X, seg.Control2.Y), gfxgo.Pt(seg.End.X, seg.End.Y))
			cur = seg.End
		case GeometryArc:
			if !hasStart {
				continue
			}
			curves, err := arcCurves(cur, seg, 0.05)
			if err != nil {
				if finite(seg.End.X) && finite(seg.End.Y) {
					pb.LineTo(gfxgo.Pt(seg.End.X, seg.End.Y))
					cur = seg.End
				}
				continue
			}
			for _, cv := range curves {
				if cv.Verb == GeometryCubic {
					pb.CubicTo(gfxgo.Pt(cv.Control1.X, cv.Control1.Y), gfxgo.Pt(cv.Control2.X, cv.Control2.Y), gfxgo.Pt(cv.End.X, cv.End.Y))
					cur = cv.End
				} else if cv.Verb == GeometryLine {
					pb.LineTo(gfxgo.Pt(cv.End.X, cv.End.Y))
					cur = cv.End
				}
			}
		case GeometryClose:
			if hasStart {
				pb.Close()
			}
		}
	}
	path := pb.Build()
	if path.Empty() {
		return gfxgo.Path{}, gfxgo.Rect{}, false
	}
	bounds := path.Bounds()
	if !finite(bounds.Min.X) || !finite(bounds.Min.Y) || !finite(bounds.Max.X) || !finite(bounds.Max.Y) {
		return gfxgo.Path{}, gfxgo.Rect{}, false
	}
	return path, bounds, true
}

// ooxClassifyPath 精确分析页面pt坐标路径：规则直线/矩形/圆角矩形/椭圆输出原生预设，复杂矢量标记custom并保留完整gfxgo.Path
// 入参: gp 页面pt坐标路径
// 返回: string 预设名, bool 是否自定义路径, bool 是否直线, gfxgo.Point 起点, gfxgo.Point 终点, float64 旋转角度, float64 圆角比, gfxgo.Path 完整路径, gfxgo.Rect 外接框, bool 是否有效
func ooxClassifyPath(gp GeometryPath) (string, bool, bool, gfxgo.Point, gfxgo.Point, float64, float64, gfxgo.Path, gfxgo.Rect, bool) {
	path, bounds, ok := ooxGeometryPathToGFX(gp)
	if !ok {
		return "", false, false, gfxgo.Point{}, gfxgo.Point{}, 0, 0, gfxgo.Path{}, gfxgo.Rect{}, false
	}
	moves, lines, curves, closes := 0, 0, 0, 0
	var linePts []gfxgo.Point
	var firstPt, lastPt gfxgo.Point
	for seg := range path.Segments() {
		switch seg.Verb {
		case gfxgo.VerbMove:
			moves++
			if moves == 1 {
				firstPt = seg.P0
				linePts = append(linePts, seg.P0)
			}
			lastPt = seg.P0
		case gfxgo.VerbLine:
			lines++
			if math.Hypot(seg.P0.X-lastPt.X, seg.P0.Y-lastPt.Y) > 1e-3 {
				linePts = append(linePts, seg.P0)
			}
			lastPt = seg.P0
		case gfxgo.VerbQuad:
			curves++
			lastPt = seg.P1
		case gfxgo.VerbCubic:
			curves++
			lastPt = seg.P2
		case gfxgo.VerbClose:
			closes++
		}
	}
	if moves == 1 && lines == 1 && curves == 0 && closes == 0 {
		return "line", false, true, firstPt, lastPt, 0, 0, path, bounds, true
	}
	w, h := bounds.Width(), bounds.Height()
	tol := max(min(w, h)*0.015, 0.35)
	if moves == 1 && curves == 0 && w > 1e-3 && h > 1e-3 {
		pts := linePts
		if len(pts) >= 2 && math.Hypot(pts[0].X-pts[len(pts)-1].X, pts[0].Y-pts[len(pts)-1].Y) <= tol {
			pts = pts[:len(pts)-1]
		}
		if len(pts) == 4 && (closes > 0 || math.Hypot(firstPt.X-lastPt.X, firstPt.Y-lastPt.Y) <= tol) {
			axisAligned := true
			for _, pt := range pts {
				onX := math.Abs(pt.X-bounds.Min.X) <= tol || math.Abs(pt.X-bounds.Max.X) <= tol
				onY := math.Abs(pt.Y-bounds.Min.Y) <= tol || math.Abs(pt.Y-bounds.Max.Y) <= tol
				if !onX || !onY {
					axisAligned = false
					break
				}
			}
			if axisAligned {
				return "rect", false, false, firstPt, lastPt, 0, 0, path, bounds, true
			}
			v0 := gfxgo.Pt(pts[1].X-pts[0].X, pts[1].Y-pts[0].Y)
			v1 := gfxgo.Pt(pts[2].X-pts[1].X, pts[2].Y-pts[1].Y)
			v2 := gfxgo.Pt(pts[3].X-pts[2].X, pts[3].Y-pts[2].Y)
			v3 := gfxgo.Pt(pts[0].X-pts[3].X, pts[0].Y-pts[3].Y)
			l0, l1, l2, l3 := math.Hypot(v0.X, v0.Y), math.Hypot(v1.X, v1.Y), math.Hypot(v2.X, v2.Y), math.Hypot(v3.X, v3.Y)
			if l0 > 1e-3 && l1 > 1e-3 && math.Abs(l0-l2) <= tol && math.Abs(l1-l3) <= tol {
				dot01 := (v0.X*v1.X + v0.Y*v1.Y) / (l0 * l1)
				dot12 := (v1.X*v2.X + v1.Y*v2.Y) / (l1 * l2)
				if math.Abs(dot01) <= 0.02 && math.Abs(dot12) <= 0.02 {
					cx := 0.25 * (pts[0].X + pts[1].X + pts[2].X + pts[3].X)
					cy := 0.25 * (pts[0].Y + pts[1].Y + pts[2].Y + pts[3].Y)
					rot := math.Atan2(v0.Y, v0.X) * 180.0 / math.Pi
					unrot := gfxgo.RectXYWH(cx-l0*0.5, cy-l1*0.5, l0, l1)
					return "rect", false, false, firstPt, lastPt, rot, 0, path, unrot, true
				}
			}
		}
	}
	if moves == 1 && lines == 0 && curves == 4 && closes > 0 && w > 1e-3 && h > 1e-3 {
		cx, cy := bounds.Center().X, bounds.Center().Y
		rx, ry := w*0.5, h*0.5
		isEllipse := true
		for seg := range path.Segments() {
			if seg.Verb == gfxgo.VerbMove || seg.Verb == gfxgo.VerbCubic {
				ep := seg.P0
				if seg.Verb == gfxgo.VerbCubic {
					ep = seg.P2
				}
				nx := (ep.X - cx) / rx
				ny := (ep.Y - cy) / ry
				if math.Abs(nx*nx+ny*ny-1.0) > 0.06 || (math.Abs(nx) > 0.08 && math.Abs(ny) > 0.08) {
					isEllipse = false
					break
				}
			}
		}
		if isEllipse {
			return "ellipse", false, false, firstPt, lastPt, 0, 0, path, bounds, true
		}
	}
	if moves == 1 && lines == 4 && curves == 4 && closes > 0 && w > 1e-3 && h > 1e-3 {
		horizLen, vertLen := 0.0, 0.0
		hCnt, vCnt := 0, 0
		validRR := true
		prev := firstPt
		for seg := range path.Segments() {
			switch seg.Verb {
			case gfxgo.VerbMove:
				prev = seg.P0
			case gfxgo.VerbLine:
				dx, dy := math.Abs(seg.P0.X-prev.X), math.Abs(seg.P0.Y-prev.Y)
				if dy <= tol && dx > tol {
					hCnt++
					horizLen += dx
				} else if dx <= tol && dy > tol {
					vCnt++
					vertLen += dy
				} else {
					validRR = false
				}
				prev = seg.P0
			case gfxgo.VerbQuad:
				prev = seg.P1
			case gfxgo.VerbCubic:
				prev = seg.P2
			}
		}
		if validRR && hCnt == 2 && vCnt == 2 {
			rx := max(0.0, (w-horizLen*0.5)*0.5)
			ry := max(0.0, (h-vertLen*0.5)*0.5)
			r := 0.5 * (rx + ry)
			shortSide := min(w, h)
			if r > tol && math.Abs(rx-ry) <= max(r*0.25, tol) && shortSide > 1e-3 {
				ratio := min(max(r/shortSide, 0.0), 0.5)
				return "roundRect", false, false, firstPt, lastPt, 0, ratio, path, bounds, true
			}
		}
	}
	return "rect", true, false, firstPt, lastPt, 0, 0, path, bounds, true
}

// ooxDecomposeImageMatrix 从单位图像映射到页面毫米空间的仿射矩阵精确分解未旋转pt边界、旋转角与翻转标志
// 入参: mat 图像到页面毫米矩阵, pageBox 页面物理毫米框
// 返回: gfxgo.Rect 未旋转居中包围框pt, float64 顺时针旋转角度, bool 水平翻转, bool 垂直翻转
func ooxDecomposeImageMatrix(mat Matrix, pageBox Box) (gfxgo.Rect, float64, bool, bool) {
	cxMM, cyMM := mat.Transform(0.5, 0.5)
	wPt := math.Hypot(mat.a, mat.b) * ooxPtPerMM
	hPt := math.Hypot(mat.c, mat.d) * ooxPtPerMM
	cxPt := (cxMM - pageBox.X) * ooxPtPerMM
	cyPt := (cyMM - pageBox.Y) * ooxPtPerMM
	bounds := gfxgo.RectXYWH(cxPt-wPt*0.5, cyPt-hPt*0.5, wPt, hPt)
	det := mat.a*mat.d - mat.b*mat.c
	var rot float64
	var flipH, flipV bool
	if det < 0 {
		if mat.a < 0 && math.Abs(mat.b) < 1e-4 && mat.d > 0 {
			flipH = true
		} else {
			flipV = true
			rot = math.Atan2(mat.b, mat.a) * 180.0 / math.Pi
		}
	} else {
		rot = math.Atan2(mat.b, mat.a) * 180.0 / math.Pi
	}
	if math.Abs(rot) < 0.05 {
		rot = 0
	}
	return bounds, rot, flipH, flipV
}

// ooxTableCellPlainText 提取OFD TableCell富文本中的完整纯文本内容
// 入参: cell 表格单元格
// 返回: string 纯文本
func ooxTableCellPlainText(cell TableCell) string {
	var sb strings.Builder
	for _, run := range cell.Content.Runs {
		sb.WriteString(run.Text)
	}
	return strings.TrimSpace(sb.String())
}

// ooxParseNumericString 识别数值、货币（¥/￥/$/€/£）、会计括号负数、百分比、千分号（‰）与千分位格式串，跳过前导零编码与超长证号税号
// 入参: s 单元格原始文本
// 返回: float64 浮点数值, string Excel数字格式码, bool 是否应作为数值写入
func ooxParseNumericString(s string) (float64, string, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || len(trimmed) > 28 {
		return 0, "", false
	}
	neg := false
	accountingParen := false
	work := trimmed
	if (strings.HasPrefix(work, "(") && strings.HasSuffix(work, ")")) || (strings.HasPrefix(work, "（") && strings.HasSuffix(work, "）")) {
		inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSuffix(strings.TrimPrefix(work, "("), ")"), "（"), "）"))
		if inner != "" {
			neg = true
			accountingParen = true
			work = inner
		}
	}
	if !neg && strings.HasPrefix(work, "-") {
		neg = true
		work = strings.TrimSpace(work[1:])
	} else if !neg && strings.HasPrefix(work, "+") {
		work = strings.TrimSpace(work[1:])
	}
	currency := ""
	switch {
	case strings.HasPrefix(work, "¥"):
		currency = "¥"
		work = strings.TrimSpace(strings.TrimPrefix(work, "¥"))
	case strings.HasPrefix(work, "￥"):
		currency = "¥"
		work = strings.TrimSpace(strings.TrimPrefix(work, "￥"))
	case strings.HasPrefix(work, "$"):
		currency = "$"
		work = strings.TrimSpace(strings.TrimPrefix(work, "$"))
	case strings.HasPrefix(work, "€"):
		currency = "€"
		work = strings.TrimSpace(strings.TrimPrefix(work, "€"))
	case strings.HasPrefix(work, "£"):
		currency = "£"
		work = strings.TrimSpace(strings.TrimPrefix(work, "£"))
	}
	if !neg && strings.HasPrefix(work, "-") {
		neg = true
		work = strings.TrimSpace(work[1:])
	}
	isPct := false
	isPermille := false
	unitSuffix := ""
	if currency == "" && strings.HasSuffix(work, "%") {
		isPct = true
		work = strings.TrimSpace(strings.TrimSuffix(work, "%"))
	} else if currency == "" && strings.HasSuffix(work, "‰") {
		isPermille = true
		work = strings.TrimSpace(strings.TrimSuffix(work, "‰"))
	} else if currency == "" {
		for _, suf := range []string{"万元", "亿元", "元", "kg", "KG", "km", "KM", "cm", "mm", "m²", "㎡", "吨", "件", "个", "人", "天", "台", "套", "次", "小时", "g", "m", "L"} {
			if strings.HasSuffix(work, suf) && len(work) > len(suf) {
				cand := strings.TrimSpace(strings.TrimSuffix(work, suf))
				if cand != "" && cand[len(cand)-1] >= '0' && cand[len(cand)-1] <= '9' {
					unitSuffix = suf
					work = cand
					break
				}
			}
		}
	}
	if work == "" || strings.ContainsAny(work, "eE ") {
		return 0, "", false
	}
	hasComma := strings.Contains(work, ",")
	clean := strings.ReplaceAll(work, ",", "")
	if clean == "" {
		return 0, "", false
	}
	digits := 0
	dotIdx := -1
	for i := 0; i < len(clean); i++ {
		ch := clean[i]
		if ch >= '0' && ch <= '9' {
			digits++
		} else if ch == '.' && dotIdx < 0 {
			dotIdx = i
		} else {
			return 0, "", false
		}
	}
	if digits == 0 || digits > 15 {
		return 0, "", false
	}
	if clean[0] == '0' && len(clean) > 1 && clean[1] != '.' && currency == "" && !isPct && !isPermille {
		return 0, "", false
	}
	if !neg && !accountingParen && currency == "" && !hasComma && !isPct && !isPermille && dotIdx > 0 {
		intStr := clean[:dotIdx]
		fracStr := clean[dotIdx+1:]
		if len(intStr) <= 2 && len(fracStr) == 2 && (fracStr == "10" || fracStr == "20" || fracStr == "30" || fracStr == "40") {
			if iv, iErr := strconv.Atoi(intStr); iErr == nil && iv >= 1 && iv <= 30 {
				return 0, "", false
			}
		}
	}
	v, err := strconv.ParseFloat(clean, 64)
	if err != nil || !finite(v) {
		return 0, "", false
	}
	if neg {
		v = -v
	}
	decPlaces := 0
	if dotIdx >= 0 {
		decPlaces = len(clean) - dotIdx - 1
	}
	if isPct {
		v /= 100.0
		switch {
		case decPlaces <= 0:
			return v, "0%", true
		case decPlaces == 1:
			return v, "0.0%", true
		default:
			return v, "0.00%", true
		}
	}
	if isPermille {
		v /= 1000.0
		if decPlaces <= 0 {
			return v, "0.000", true
		}
		return v, "0." + strings.Repeat("0", min(decPlaces+3, 6)), true
	}
	if accountingParen {
		decPart := ""
		if decPlaces > 0 {
			decPart = "." + strings.Repeat("0", min(decPlaces, 4))
		}
		posFmt := currency + "#,##0" + decPart
		return v, posFmt + ";(" + posFmt + ")", true
	}
	if currency != "" {
		if decPlaces > 0 {
			return v, currency + "#,##0." + strings.Repeat("0", max(min(decPlaces, 4), 2)), true
		}
		return v, currency + "#,##0", true
	}
	if hasComma {
		if decPlaces > 0 {
			return v, "#,##0." + strings.Repeat("0", min(decPlaces, 4)), true
		}
		return v, "#,##0", true
	}
	if unitSuffix != "" {
		decPart := ""
		if decPlaces > 0 {
			decPart = "." + strings.Repeat("0", min(decPlaces, 4))
		}
		baseFmt := "0" + decPart
		if hasComma {
			baseFmt = "#,##0" + decPart
		}
		return v, baseFmt + `"` + unitSuffix + `"`, true
	}
	if decPlaces >= 2 && decPlaces <= 4 && strings.HasSuffix(clean, "0") {
		return v, "0." + strings.Repeat("0", decPlaces), true
	}
	return v, "", true
}

// ooxIsClauseToken 判断短字符串是否为三级及以上条款号、章节号或版本号（如1.2.3、6.2.1.4）以避免XLSX误转浮点且不误杀常规小数
// 入参: s 单元格原始文本
// 返回: bool 是否为多级条款或章节编号
func ooxIsClauseToken(s string) bool {
	tr := strings.TrimSpace(s)
	if len(tr) < 5 || len(tr) > 18 {
		return false
	}
	parts := strings.Split(tr, ".")
	if len(parts) < 3 || len(parts) > 5 {
		return false
	}
	for idx, p := range parts {
		if len(p) == 0 || len(p) > 3 {
			return false
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return false
			}
		}
		if idx == 0 {
			iv, err := strconv.Atoi(p)
			if err != nil || iv < 1 || iv > 99 {
				return false
			}
		}
	}
	return true
}

// ooxIsTextOnlyTableHeader 判断表格列头语义是否属于编号、条款、章节、版本或名称等非数值统计列
// 入参: header 列头纯文本
// 返回: bool 是否应保留原字符串不转为浮点数值
func ooxIsTextOnlyTableHeader(header string) bool {
	tr := strings.TrimSpace(header)
	if tr == "" {
		return false
	}
	low := strings.ToLower(tr)
	for _, numKw := range []string{"金额", "价格", "单价", "总价", "费用", "税额", "数量", "占比", "比率", "税率", "合计", "总计", "小计", "收入", "支出", "预算", "amount", "price", "qty", "rate", "total"} {
		if strings.Contains(low, numKw) {
			return false
		}
	}
	for _, kw := range []string{"编号", "序号", "条款", "章节", "条文", "版本", "代号", "标准号", "代码", "名称", "属性", "类型", "元素", "节点", "备注", "说明", "约束", "clause", "section", "version", "code", "name", "type"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return low == "no" || low == "no." || low == "id" || low == "ver"
}

// ooxEstimateExcelWrappedHeightPt 基于真实可用列宽与显式换行估算Excel自动换行单元格所需行高pt
// 入参: text 单元格纯文本, fontSize 字号pt, colWidthPt 单元格实际可用列宽pt
// 返回: float64 估算行高pt
func ooxEstimateExcelWrappedHeightPt(text string, fontSize, colWidthPt float64) float64 {
	if fontSize <= 0 {
		fontSize = 10.0
	}
	lineH := max(fontSize*1.42, 14.5)
	if strings.TrimSpace(text) == "" {
		return max(lineH+4.0, 18.0)
	}
	availW := max(colWidthPt-8.0, fontSize*2.0)
	totalLines := 0
	for _, seg := range strings.Split(text, "\n") {
		if seg == "" {
			totalLines++
			continue
		}
		segW := 0.0
		for _, r := range seg {
			if r > 0x7F {
				segW += fontSize * 1.06
			} else if r == ' ' || r == 'i' || r == 'l' || r == 'I' || r == '.' || r == ',' || r == ':' {
				segW += fontSize * 0.38
			} else if r >= 'A' && r <= 'Z' {
				segW += fontSize * 0.72
			} else {
				segW += fontSize * 0.58
			}
		}
		lines := max(1, int(math.Ceil(segW/availW)))
		totalLines += lines
	}
	if totalLines < 1 {
		totalLines = 1
	}
	return max(float64(totalLines)*lineH+4.0, 18.0)
}

// ooxParseDateString 识别常见ISO、斜杠、美式月日年、年月与中文日期时间串并返回time.Time及对应Excel日期格式码
// 入参: s 单元格原始文本
// 返回: time.Time 解析日期时间, string Excel日期格式码, bool 是否命中有效日期
func ooxParseDateString(s string) (time.Time, string, bool) {
	tr := strings.TrimSpace(s)
	if len(tr) < 6 || len(tr) > 26 {
		return time.Time{}, "", false
	}
	layouts := [][2]string{
		{"2006-01-02 15:04:05", "yyyy-mm-dd hh:mm:ss"},
		{"2006-01-02 15:04", "yyyy-mm-dd hh:mm"},
		{"2006/01/02 15:04:05", "yyyy/mm/dd hh:mm:ss"},
		{"2006/01/02 15:04", "yyyy/mm/dd hh:mm"},
		{"2006-01-02", "yyyy-mm-dd"},
		{"2006-1-2", "yyyy-mm-dd"},
		{"2006/01/02", "yyyy/mm/dd"},
		{"2006/1/2", "yyyy/mm/dd"},
		{"2006.01.02", "yyyy.mm.dd"},
		{"01/02/2006", "mm/dd/yyyy"},
		{"1/2/2006", "m/d/yyyy"},
		{"2006-01", "yyyy-mm"},
		{"2006/01", "yyyy/mm"},
		{"2006年01月02日", `yyyy"年"mm"月"dd"日"`},
		{"2006年1月2日", `yyyy"年"m"月"d"日"`},
		{"2006年01月", `yyyy"年"mm"月"`},
		{"2006年1月", `yyyy"年"m"月"`},
		{"2006年01月02日 15:04:05", `yyyy"年"mm"月"dd"日" hh:mm:ss`},
	}
	for _, pair := range layouts {
		if tm, err := time.Parse(pair[0], tr); err == nil {
			if y := tm.Year(); y >= 1900 && y <= 2199 {
				return tm, pair[1], true
			}
		}
	}
	return time.Time{}, "", false
}

// ooxEstimateExcelColWidthPt 按字符全半角视觉宽与真实字号计算XLSX列宽（单位pt，上限380pt）
// 入参: text 单元格文本, fontSizePt 字号pt
// 返回: float64 估算列宽pt
func ooxEstimateExcelColWidthPt(text string, fontSizePt float64) float64 {
	if fontSizePt <= 0 {
		fontSizePt = 10.0
	}
	maxW := 0.0
	for _, line := range strings.Split(text, "\n") {
		w := 0.0
		for _, r := range line {
			if ooxIsCJKRune(r) || (r >= 0xFF01 && r <= 0xFF60) {
				w += fontSizePt * 1.08
			} else if r == ' ' || r == '\t' {
				w += fontSizePt * 0.35
			} else {
				w += fontSizePt * 0.60
			}
		}
		if w > maxW {
			maxW = w
		}
	}
	return min(max(maxW+18.0, 42.0), 380.0)
}

// ooxUniformColumnDecimalFormats 扫描指定行区间内各列同类数值格式并统一小数位数对齐小数点
// 入参: sh 目标工作表, r0 起始行（含）, r1 结束行（不含）, maxCols 最大列数
func ooxUniformColumnDecimalFormats(sh *ooxgo.Sheet, r0, r1, maxCols int) {
	if sh == nil || r1-r0 < 2 || maxCols <= 0 {
		return
	}
	type colFmtStat struct {
		count    int
		maxDec   int
		hasComma bool
		currency string
		mixed    bool
		rows     []int
	}
	parseDec := func(nf string) (curr string, comma bool, dec int, ok bool) {
		if nf == "" || strings.EqualFold(nf, "General") {
			return "", false, 0, true
		}
		if strings.Contains(nf, "%") || strings.Contains(nf, "y") || strings.Contains(nf, "m") || strings.Contains(nf, "d") || strings.Contains(nf, ";") {
			return "", false, 0, false
		}
		for _, sym := range []string{"¥", "$", "€", "£"} {
			if strings.HasPrefix(nf, sym) {
				curr = sym
				nf = strings.TrimPrefix(nf, sym)
				break
			}
		}
		comma = strings.Contains(nf, ",")
		if idx := strings.IndexByte(nf, '.'); idx >= 0 {
			for i := idx + 1; i < len(nf); i++ {
				if nf[i] == '0' {
					dec++
				}
			}
		}
		return curr, comma, dec, true
	}
	for c := 0; c < maxCols; c++ {
		var stat colFmtStat
		for r := r0; r < r1; r++ {
			cell := sh.Cell(r, c)
			if cell.Type != ooxgo.CellNumber {
				continue
			}
			nf := ""
			if cell.Style != nil {
				nf = cell.Style.NumberFormat
			}
			curr, comma, dec, ok := parseDec(nf)
			if !ok {
				stat.mixed = true
				break
			}
			if dec == 0 && cell.Raw != "" {
				if idx := strings.IndexByte(cell.Raw, '.'); idx >= 0 {
					frac := strings.TrimRight(cell.Raw[idx+1:], "0")
					if len(frac) > dec {
						dec = min(len(frac), 4)
					}
				}
			}
			if stat.count == 0 {
				stat.currency = curr
			} else if curr != "" && stat.currency != "" && curr != stat.currency {
				stat.mixed = true
				break
			} else if curr != "" {
				stat.currency = curr
			}
			if comma {
				stat.hasComma = true
			}
			if dec > stat.maxDec {
				stat.maxDec = dec
			}
			stat.count++
			stat.rows = append(stat.rows, r)
		}
		if stat.mixed || stat.count < 2 || stat.maxDec == 0 {
			continue
		}
		var targetFmt string
		if stat.hasComma || stat.currency != "" {
			targetFmt = stat.currency + "#,##0." + strings.Repeat("0", min(stat.maxDec, 4))
		} else {
			targetFmt = "0." + strings.Repeat("0", min(stat.maxDec, 4))
		}
		for _, r := range stat.rows {
			cell := sh.Cell(r, c)
			var st ooxgo.CellStyle
			if cell.Style != nil {
				st = *cell.Style
			}
			if st.NumberFormat != targetFmt {
				st.NumberFormat = targetFmt
				sh.SetCellStyle(r, c, &st)
			}
		}
	}
}

// ooxScaleSceneStroke 按缩放比深拷贝并同步缩放SceneStroke线宽、虚线数组与偏移量
// 入参: st 原始描边, scale 缩放比
// 返回: *ooxgo.SceneStroke 缩放后的独立描边副本
func ooxScaleSceneStroke(st *ooxgo.SceneStroke, scale float64) *ooxgo.SceneStroke {
	if st == nil {
		return nil
	}
	cp := *st
	if st.Extra != nil {
		ex := *st.Extra
		cp.Extra = &ex
	}
	if scale > 0 && math.Abs(scale-1.0) > 1e-4 {
		cp.Width = max(st.Width*scale, 0.2)
		if cp.Extra != nil {
			if len(st.Extra.Dash) > 0 {
				cp.Extra.Dash = make([]float64, len(st.Extra.Dash))
				for i, d := range st.Extra.Dash {
					cp.Extra.Dash[i] = d * scale
				}
			}
			cp.Extra.DashOffset = st.Extra.DashOffset * scale
		}
	}
	return &cp
}

// ooxDetectVisualLineHeading 结合语义标记、文档大纲、字号比例与编号特征判定视觉行的标题级别(1至6，0表示正文)
// 入参: ln 视觉行指针, bodySize 正文字号pt, outlineLevels 大纲标题映射, extraClauseOK 可选条文编号放行回调
// 返回: int 标题级别(0至6)
func ooxDetectVisualLineHeading(ln *ooxVisualLine, bodySize float64, outlineLevels map[string]int, extraClauseOK func(*ooxVisualLine) bool) int {
	if ln == nil {
		return 0
	}
	for _, it := range ln.items {
		if it.semHeading >= 1 && it.semHeading <= 6 {
			return it.semHeading
		}
	}
	txt := strings.TrimSpace(ln.text)
	if len(outlineLevels) > 0 {
		if lvl, ok := outlineLevels[ooxNormalizeHeadingKey(txt)]; ok && lvl >= 1 && lvl <= 6 {
			return lvl
		}
	}
	if ooxIsFigureOrTableCaption(txt) != "" || ooxIsCodeLine(txt) {
		return 0
	}
	runes := []rune(txt)
	if len(runes) == 0 || len(runes) > 60 {
		return 0
	}
	last := runes[len(runes)-1]
	if last == '，' || last == ',' || last == ';' || last == '；' || last == '。' {
		return 0
	}
	if bodySize <= 0 {
		bodySize = 11.0
	}
	if ln.fontSize >= bodySize*1.45 {
		return 1
	}
	if ln.fontSize >= bodySize*1.22 {
		return 2
	}
	if cLvl := ooxIsStandardClauseLine(txt); cLvl > 0 {
		if ln.boldRatio >= 0.5 || ln.fontSize >= bodySize*1.05 || (extraClauseOK != nil && extraClauseOK(ln)) {
			return cLvl
		}
	}
	if ln.fontSize >= bodySize*1.08 && ln.boldRatio >= 0.7 {
		return 3
	}
	return 0
}

// ooxNormalizeHeadingKey 规范化标题文本用于OFD大纲与页内视觉行精确匹配
// 入参: s 原始标题文本
// 返回: string 去空白折叠后的小写匹配键
func ooxNormalizeHeadingKey(s string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if !unicode.IsSpace(r) {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// ooxIsSummaryRowLabel 判断表格行首标签文本是否为财报或统计表的合计、总计或小计汇总行
// 入参: s 单元格文本
// 返回: bool 是否为汇总行标签, bool 是否为总计级汇总行
func ooxIsSummaryRowLabel(s string) (bool, bool) {
	clean := strings.ToLower(strings.TrimSpace(s))
	clean = strings.TrimRight(clean, ":：")
	clean = strings.ReplaceAll(clean, " ", "")
	clean = strings.ReplaceAll(clean, "\u3000", "")
	if clean == "" || utf8.RuneCountInString(clean) > 16 {
		return false, false
	}
	switch clean {
	case "总计", "总合计", "合计金额", "金额合计", "grandtotal", "total":
		return true, true
	case "合计", "小计", "本页小计", "分项小计", "累计", "subtotal", "sum":
		return true, false
	}
	if strings.HasSuffix(clean, "合计") || strings.HasSuffix(clean, "总计") || strings.HasSuffix(clean, "小计") || strings.HasPrefix(clean, "total") || strings.HasSuffix(clean, "total") {
		return true, strings.Contains(clean, "总计") || strings.Contains(clean, "grand")
	}
	return false, false
}

// ooxApplySheetSummaryFormulas 识别工作表指定行区间的合计、总计或小计行数值列并自动写出原生SUM公式与会计千分位格式
// 入参: sh 目标工作表, startRow 起始零基行号, endRow 结束零基行号(不含), nCols 最大列数
func ooxApplySheetSummaryFormulas(sh *ooxgo.Sheet, startRow, endRow, nCols int) {
	if sh == nil || endRow-startRow < 3 || nCols <= 0 {
		return
	}
	parseCellNum := func(r, c int) (float64, ooxgo.Cell, bool) {
		rowMap := sh.Rows[r]
		if len(rowMap) == 0 {
			return 0, ooxgo.Cell{}, false
		}
		cell, ok := rowMap[c]
		if !ok || cell.Type != ooxgo.CellNumber {
			return 0, ooxgo.Cell{}, false
		}
		fv, err := strconv.ParseFloat(strings.TrimSpace(cell.Raw), 64)
		if err != nil || !finite(fv) {
			return 0, ooxgo.Cell{}, false
		}
		return fv, cell, true
	}
	rowIsSummary := make([]bool, endRow-startRow)
	rowIsGrand := make([]bool, endRow-startRow)
	for r := startRow; r < endRow; r++ {
		rowMap := sh.Rows[r]
		if len(rowMap) == 0 {
			continue
		}
		checked := 0
		for c := 0; c < nCols && checked < 2; c++ {
			cell, ok := rowMap[c]
			if !ok {
				continue
			}
			txt := strings.TrimSpace(cell.Text)
			if txt == "" {
				txt = strings.TrimSpace(cell.Raw)
			}
			if txt == "" {
				continue
			}
			checked++
			if isSum, isGrand := ooxIsSummaryRowLabel(txt); isSum {
				rowIsSummary[r-startRow] = true
				rowIsGrand[r-startRow] = isGrand
				break
			}
		}
	}
	colHasAccounting := make([]bool, nCols)
	colCurrency := make([]string, nCols)
	for c := 0; c < nCols; c++ {
		for r := startRow; r < endRow; r++ {
			rowMap := sh.Rows[r]
			if len(rowMap) == 0 {
				continue
			}
			cell, ok := rowMap[c]
			if !ok || cell.Style == nil {
				continue
			}
			nf := cell.Style.NumberFormat
			if strings.Contains(nf, ";(") {
				colHasAccounting[c] = true
			}
			if colCurrency[c] == "" {
				for _, sym := range []string{"¥", "$", "€", "£"} {
					if strings.HasPrefix(nf, sym) {
						colCurrency[c] = sym
						break
					}
				}
			}
		}
	}
	for r := startRow + 2; r < endRow; r++ {
		if !rowIsSummary[r-startRow] {
			continue
		}
		for c := 0; c < nCols; c++ {
			targetVal, cell, ok := parseCellNum(r, c)
			if !ok || (cell.Extra != nil && cell.Extra.Formula != "") {
				continue
			}
			sumCont := 0.0
			contStart := r
			contCount := 0
			for up := r - 1; up >= startRow; up-- {
				if rowIsSummary[up-startRow] {
					break
				}
				v, _, okN := parseCellNum(up, c)
				if !okN {
					break
				}
				sumCont += v
				contStart = up
				contCount++
			}
			colName := ooxExcelColName(c)
			formula := ""
			if contCount >= 2 && math.Abs(sumCont-targetVal) < 1e-4 {
				formula = fmt.Sprintf("SUM(%s%d:%s%d)", colName, contStart+1, colName, r)
			} else if rowIsGrand[r-startRow] {
				subSum := 0.0
				var subRefs []string
				for up := startRow; up < r; up++ {
					if !rowIsSummary[up-startRow] || rowIsGrand[up-startRow] {
						continue
					}
					if v, _, okN := parseCellNum(up, c); okN {
						subSum += v
						subRefs = append(subRefs, fmt.Sprintf("%s%d", colName, up+1))
					}
				}
				if len(subRefs) >= 2 && math.Abs(subSum-targetVal) < 1e-4 {
					formula = "SUM(" + strings.Join(subRefs, ",") + ")"
				}
			}
			if formula == "" {
				continue
			}
			if cell.Extra == nil {
				cell.Extra = &ooxgo.CellExtra{Formula: formula}
			} else {
				extra := *cell.Extra
				extra.Formula = formula
				cell.Extra = &extra
			}
			if cell.Style == nil {
				cell.Style = &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 10, VerticalAlign: "center", Align: "right"}
			} else {
				st := *cell.Style
				cell.Style = &st
			}
			if colHasAccounting[c] {
				prefix := colCurrency[c]
				cell.Style.NumberFormat = prefix + "#,##0.00;(" + prefix + "#,##0.00)"
			} else if cell.Style.NumberFormat == "" || cell.Style.NumberFormat == "#,##0.00" || cell.Style.NumberFormat == "0.00" {
				if colCurrency[c] != "" {
					cell.Style.NumberFormat = colCurrency[c] + "#,##0.00;(" + colCurrency[c] + "#,##0.00)"
				} else if math.Abs(targetVal) >= 1000.0 || math.Abs(targetVal-math.Round(targetVal)) > 1e-6 || targetVal < 0 {
					cell.Style.NumberFormat = "#,##0.00;(#,##0.00)"
				}
			}
			sh.SetCell(r, c, cell)
		}
	}
}

// ooxCollectOFDPageOutlineTitles 按OFD书签与大纲提取各导出页对应的首个章节标题供XLSX智能工作表命名
// 入参: reader OFD阅读器, pages 导出页列表
// 返回: map[int]string 零基页索引到首大纲标题映射
func ooxCollectOFDPageOutlineTitles(reader *Reader, pages []RenderDocumentPage) map[int]string {
	if reader == nil || len(pages) == 0 {
		return nil
	}
	pageIndexByID := make(map[string]int, len(pages))
	for i, pg := range pages {
		id := editorResourceID(pg.Source.ID)
		if id == "" && pg.Content != nil {
			id = editorResourceID(pg.Content.ID)
		}
		if id != "" {
			pageIndexByID[id] = i
		}
	}
	out := make(map[int]string)
	var walk func(elems []OutlineElem)
	walk = func(elems []OutlineElem) {
		for _, item := range elems {
			title := strings.TrimSpace(item.Title)
			if title != "" && len(item.Actions) > 0 {
				for _, act := range item.Actions {
					if act.Goto != nil && act.Goto.Dest != nil {
						if pIdx, ok := pageIndexByID[editorResourceID(act.Goto.Dest.PageID)]; ok {
							if _, exists := out[pIdx]; !exists {
								out[pIdx] = title
							}
							break
						}
					}
				}
			}
			if len(item.OutlineElem) > 0 {
				walk(item.OutlineElem)
			}
		}
	}
	if outlines, err := reader.Outlines(); err == nil && len(outlines) > 0 {
		walk(outlines)
	}
	if bms, err := reader.Bookmarks(); err == nil {
		for _, bm := range bms {
			title := strings.TrimSpace(bm.Name)
			if title == "" {
				continue
			}
			if pIdx, ok := pageIndexByID[editorResourceID(bm.Dest.PageID)]; ok {
				if _, exists := out[pIdx]; !exists {
					out[pIdx] = title
				}
			}
		}
	}
	return out
}

// ooxCollectOutlineLevels 递归采集OFD多级书签大纲标题及其1至9级完整标题层级映射
// 入参: elems 大纲节点列表, level 当前层级, out 标题到层级输出表
func ooxCollectOutlineLevels(elems []OutlineElem, level int, out map[string]int) {
	clamped := min(max(level, 1), 9)
	for _, item := range elems {
		if key := ooxNormalizeHeadingKey(item.Title); key != "" {
			if _, exists := out[key]; !exists {
				out[key] = clamped
			}
		}
		if len(item.OutlineElem) > 0 {
			ooxCollectOutlineLevels(item.OutlineElem, level+1, out)
		}
	}
}

// ooxCollectPageTables 从Reader读取全部OFDGo.Table内部标引并按页面规范ID分组返回
// 入参: ctx 取消上下文, reader OFD阅读器
// 返回: map[string][]ooxExportTable 页ID到表格列表映射
func ooxCollectPageTables(ctx context.Context, reader *Reader) map[string][]ooxExportTable {
	if reader == nil {
		return nil
	}
	tags, err := reader.CustomTagsContext(ctx)
	if err != nil || len(tags) == 0 {
		return nil
	}
	var result map[string][]ooxExportTable
	for _, tag := range tags {
		if tag.TypeID != tableTagType || tag.NameSpace != tableNamespace {
			continue
		}
		structure, sErr := reader.readStructureContext(ctx, tag)
		if sErr != nil || structure.Root == nil || structure.Root.Name != "Table" {
			continue
		}
		for _, item := range structure.Root.Children {
			if item.Name != "Entry" {
				continue
			}
			var meta tableMetadata
			if parseTableMetadata(item.Text, &meta) != nil || len(meta.Value.Rows) == 0 || len(meta.Value.Columns) == 0 {
				continue
			}
			frameBox := meta.Frame
			if frameBox.W <= 0 || frameBox.H <= 0 {
				frameBox = meta.Extent
			}
			framePt := gfxgo.RectXYWH(frameBox.X*ooxPtPerMM, frameBox.Y*ooxPtPerMM, frameBox.W*ooxPtPerMM, frameBox.H*ooxPtPerMM)
			pageObjs := make(map[string]map[string]bool)
			for _, child := range item.Children {
				for _, ref := range child.References {
					pageKey := editorResourceID(ref.PageID)
					if pageKey == "" {
						continue
					}
					ids := pageObjs[pageKey]
					if ids == nil {
						ids = make(map[string]bool)
						pageObjs[pageKey] = ids
					}
					for _, oid := range ref.ObjectIDs {
						if k := editorResourceID(oid); k != "" {
							ids[k] = true
						}
					}
				}
			}
			for pageKey, ids := range pageObjs {
				if result == nil {
					result = make(map[string][]ooxExportTable)
				}
				result[pageKey] = append(result[pageKey], ooxExportTable{
					table:     meta.Value,
					framePt:   framePt,
					objectIDs: ids,
					anchors:   meta.Anchors,
					order:     -1,
				})
			}
		}
	}
	return result
}

// ooxHydrateTableFrames 结合页面对象真实Boundary与字体定义补齐OFDGo.Table的页面pt位置框和单元格字体族映射
// 入参: r 渲染器, page 页面内容, pageBox 页面物理毫米框, tables 待补齐的页面表格切片
// 返回: []ooxExportTable 独立补齐后的表格副本
func ooxHydrateTableFrames(r *Renderer, page *PageContent, pageBox Box, tables []ooxExportTable) []ooxExportTable {
	if len(tables) == 0 || page == nil {
		return tables
	}
	out := make([]ooxExportTable, len(tables))
	copy(out, tables)
	objBounds := make(map[string]gfxgo.Rect)
	compResByObj := make(map[string]string)
	var collectBlock func(objs []GraphicObject, texts []TextObject, paths []PathObject, imgs []ImageObject, comps []CompositeObject, blocks []PageBlock)
	recordBound := func(id, bStr string) {
		k := editorResourceID(id)
		if k == "" || bStr == "" {
			return
		}
		if b, err := ParseBox(bStr); err == nil && b.W > 0 && b.H > 0 {
			objBounds[k] = gfxgo.RectXYWH((b.X-pageBox.X)*ooxPtPerMM, (b.Y-pageBox.Y)*ooxPtPerMM, b.W*ooxPtPerMM, b.H*ooxPtPerMM)
		}
	}
	collectBlock = func(objs []GraphicObject, texts []TextObject, paths []PathObject, imgs []ImageObject, comps []CompositeObject, blocks []PageBlock) {
		if len(objs) > 0 {
			for _, o := range objs {
				switch o.Type {
				case "TextObject":
					if o.TextObject != nil {
						recordBound(o.TextObject.ID, o.TextObject.Boundary)
					}
				case "PathObject":
					if o.PathObject != nil {
						recordBound(o.PathObject.ID, o.PathObject.Boundary)
					}
				case "ImageObject":
					if o.ImageObject != nil {
						recordBound(o.ImageObject.ID, o.ImageObject.Boundary)
					}
				case "CompositeObject":
					if o.CompositeObject != nil {
						recordBound(o.CompositeObject.ID, o.CompositeObject.Boundary)
						if k := editorResourceID(o.CompositeObject.ID); k != "" && o.CompositeObject.ResourceID != "" {
							compResByObj[k] = o.CompositeObject.ResourceID
						}
					}
				}
			}
		} else {
			for _, t := range texts {
				recordBound(t.ID, t.Boundary)
			}
			for _, p := range paths {
				recordBound(p.ID, p.Boundary)
			}
			for _, im := range imgs {
				recordBound(im.ID, im.Boundary)
			}
			for _, cp := range comps {
				recordBound(cp.ID, cp.Boundary)
				if k := editorResourceID(cp.ID); k != "" && cp.ResourceID != "" {
					compResByObj[k] = cp.ResourceID
				}
			}
		}
		for _, pb := range blocks {
			collectBlock(pb.Objects, pb.TextObject, pb.PathObject, pb.ImageObject, pb.CompositeObject, pb.PageBlock)
		}
	}
	for _, layer := range page.Content.Layer {
		collectBlock(layer.Objects, layer.TextObject, layer.PathObject, layer.ImageObject, layer.CompositeObject, layer.PageBlock)
	}
	for i := range out {
		var union gfxgo.Rect
		hasUnion := false
		var compResID string
		for oid := range out[i].objectIDs {
			if rb, ok := objBounds[oid]; ok {
				if !hasUnion {
					union = rb
					hasUnion = true
				} else {
					union = union.Union(rb)
				}
			}
			if compResID == "" && compResByObj[oid] != "" {
				compResID = compResByObj[oid]
			}
		}
		if hasUnion && union.Width() > 0 && union.Height() > 0 {
			out[i].framePt = union
		}
		if r != nil && compResID != "" && len(out[i].anchors) > 0 {
			if unit := r.compositeDefinition(compResID); unit != nil {
				unitObjs := unit.Objects
				masters := tableMasterCoords(out[i].table)
				if len(masters) == len(out[i].anchors) && len(unitObjs) > 0 {
					cloned := out[i].table.Clone()
					for mi, coord := range masters {
						runs := cloned.Cells[coord.row][coord.col].Content.Runs
						ancs := out[i].anchors[mi]
						for ri := 0; ri < len(runs) && ri < len(ancs); ri++ {
							idx := ancs[ri]
							if runs[ri].Format.Font == "" && idx >= 0 && idx < len(unitObjs) && unitObjs[idx].Type == "TextObject" && unitObjs[idx].TextObject != nil {
								runs[ri].Format.Font = unitObjs[idx].TextObject.Font
							}
						}
					}
					out[i].table = cloned
				}
			}
		}
		if r != nil {
			fnames := make(map[string]string)
			for _, row := range out[i].table.Cells {
				for _, cell := range row {
					for _, run := range cell.Content.Runs {
						fid := run.Format.Font
						if fid == "" {
							continue
						}
						if _, exists := fnames[fid]; exists {
							continue
						}
						if fd := r.fontDefinition(fid); fd != nil {
							rawFam := fd.FamilyName
							if rawFam == "" {
								rawFam = fd.FontName
							}
							if rawFam != "" {
								normFam, _, _ := ooxNormalizeFontFamily(rawFam)
								if normFam != "" {
									fnames[fid] = normFam
								} else {
									fnames[fid] = rawFam
								}
							}
						}
					}
				}
			}
			out[i].fontNames = fnames
		}
	}
	return out
}

// ooxObjectsHaveCompositeActions 递归检查页块、图层、批注外观与复合图元资源内是否存在带动作的复合图元或隐藏带动作对象
// 入参: r 渲染器, objs 图形对象切片, texts 文字切片, paths 路径切片, images 图像切片, composites 复合图元切片, blocks 页块切片, seen 已访问复合资源防环集合
// 返回: bool 是否需要走完整精确链接提取
func ooxObjectsHaveCompositeActions(r *Renderer, objs []GraphicObject, texts []TextObject, paths []PathObject, images []ImageObject, composites []CompositeObject, blocks []PageBlock, seen map[*CompositeGraphicUnit]bool) bool {
	checkComposite := func(co *CompositeObject) bool {
		if co == nil {
			return false
		}
		if len(co.Actions) > 0 {
			return true
		}
		if r == nil || co.ResourceID == "" {
			return false
		}
		unit := r.compositeDefinition(co.ResourceID)
		if unit == nil || seen[unit] {
			return false
		}
		seen[unit] = true
		found := ooxObjectsHaveCompositeActions(r, unit.Objects, unit.TextObject, unit.PathObject, unit.ImageObject, unit.CompositeObject, unit.PageBlock, seen)
		delete(seen, unit)
		return found
	}
	for i := range objs {
		switch objs[i].Type {
		case "CompositeObject":
			if checkComposite(objs[i].CompositeObject) {
				return true
			}
		case "TextObject":
			if objs[i].TextObject != nil && objs[i].TextObject.Visible != nil && !*objs[i].TextObject.Visible && len(objs[i].TextObject.Actions) > 0 {
				return true
			}
		case "PathObject":
			if objs[i].PathObject != nil && objs[i].PathObject.Visible != nil && !*objs[i].PathObject.Visible && len(objs[i].PathObject.Actions) > 0 {
				return true
			}
		case "ImageObject":
			if objs[i].ImageObject != nil && objs[i].ImageObject.Visible != nil && !*objs[i].ImageObject.Visible && len(objs[i].ImageObject.Actions) > 0 {
				return true
			}
		}
	}
	for i := range texts {
		if texts[i].Visible != nil && !*texts[i].Visible && len(texts[i].Actions) > 0 {
			return true
		}
	}
	for i := range paths {
		if paths[i].Visible != nil && !*paths[i].Visible && len(paths[i].Actions) > 0 {
			return true
		}
	}
	for i := range images {
		if images[i].Visible != nil && !*images[i].Visible && len(images[i].Actions) > 0 {
			return true
		}
	}
	for i := range composites {
		if checkComposite(&composites[i]) {
			return true
		}
	}
	for i := range blocks {
		if ooxObjectsHaveCompositeActions(r, blocks[i].Objects, blocks[i].TextObject, blocks[i].PathObject, blocks[i].ImageObject, blocks[i].CompositeObject, blocks[i].PageBlock, seen) {
			return true
		}
	}
	return false
}

// ooxPageHasCompositeActions 检测页面自身动作、Link注释、批注外观、模板及嵌套复合图元资源内是否存在需精确提取的超链接来源
// 入参: ctx 取消上下文, r 渲染器, page 页面内容
// 返回: bool 是否需预先调用PageLinksContext并合并页面级动作
func ooxPageHasCompositeActions(ctx context.Context, r *Renderer, page *PageContent) bool {
	if page == nil {
		return false
	}
	if len(page.Actions) > 0 {
		return true
	}
	if r != nil {
		if r.reader != nil && r.reader.doc == nil && r.reader.ofd != nil {
			if _, err := r.reader.docStructureContext(ctx); err != nil {
				return true
			}
		}
		defer r.bindPageResources(page)()
	}
	seenUnit := make(map[*CompositeGraphicUnit]bool)
	checkLayers := func(layers []Layer) bool {
		for i := range layers {
			if ooxObjectsHaveCompositeActions(r, layers[i].Objects, layers[i].TextObject, layers[i].PathObject, layers[i].ImageObject, layers[i].CompositeObject, layers[i].PageBlock, seenUnit) {
				return true
			}
		}
		return false
	}
	if checkLayers(page.Content.Layer) {
		return true
	}
	if r != nil && r.reader != nil && r.reader.doc != nil && len(page.Template) > 0 {
		seenTpl := make(map[string]bool)
		var checkTemplates func(refs []Template) bool
		checkTemplates = func(refs []Template) bool {
			for _, ref := range refs {
				key := templateStateKey(ref.TemplateID)
				if key == "" || seenTpl[key] {
					continue
				}
				tpl := r.loadTemplate(ref.TemplateID)
				if tpl == nil {
					continue
				}
				if len(tpl.Actions) > 0 {
					return true
				}
				seenTpl[key] = true
				restoreTpl := r.bindParsedResources(tpl.pageResources)
				found := checkLayers(tpl.Content.Layer) || checkTemplates(tpl.Template)
				restoreTpl()
				delete(seenTpl, key)
				if found {
					return true
				}
			}
			return false
		}
		if checkTemplates(page.Template) {
			return true
		}
	}
	if r != nil && r.renderAnnotations && r.reader != nil {
		if r.reader.doc != nil || r.reader.ofd != nil {
			if err := r.reader.ensureAnnotationIndexContext(ctx); err != nil {
				return true
			}
		}
		if readerMayHavePageAnnotations(r.reader, page.ID) {
			annots, err := r.reader.pageAnnotationsContext(ctx, page.ID)
			if err != nil {
				return true
			}
			for i := range annots {
				annot := &annots[i]
				if r.printing && annot.Print != nil && !*annot.Print {
					continue
				}
				if annot.Visible != nil && !*annot.Visible {
					continue
				}
				if strings.EqualFold(annot.Type, "Link") || strings.EqualFold(annot.Subtype, "Link") {
					return true
				}
				if annot.Appearance != nil && ooxObjectsHaveCompositeActions(r, annot.Appearance.Objects, annot.Appearance.TextObject, annot.Appearance.PathObject, annot.Appearance.ImageObject, annot.Appearance.CompositeObject, annot.Appearance.PageBlock, seenUnit) {
					return true
				}
			}
		}
	}
	return false
}

// ooxPageOwnClickLinks 提取页面及关联模板自身Actions中的CLICK动作链接并转换为页面视口坐标
// 入参: ctx 取消上下文, r 渲染器, page 页面内容, pageBox 页面物理毫米框
// 返回: []PageLink 页面及模板自身点击链接切片
func ooxPageOwnClickLinks(ctx context.Context, r *Renderer, page *PageContent, pageBox Box) []PageLink {
	if r == nil || page == nil {
		return nil
	}
	var sources []actionSource
	if len(page.Actions) > 0 {
		sources = append(sources, actionSource{Box: pageBox, Actions: page.Actions, Matrix: IdentityMatrix()})
	}
	if r.reader != nil && r.reader.doc != nil && len(page.Template) > 0 {
		seenTpl := make(map[string]bool)
		var collectTpl func(refs []Template)
		collectTpl = func(refs []Template) {
			for _, ref := range refs {
				key := templateStateKey(ref.TemplateID)
				if key == "" || seenTpl[key] {
					continue
				}
				tpl := r.loadTemplate(ref.TemplateID)
				if tpl == nil {
					continue
				}
				if len(tpl.Actions) > 0 {
					sources = append(sources, actionSource{Box: pageBox, Actions: tpl.Actions, Matrix: IdentityMatrix()})
				}
				seenTpl[key] = true
				collectTpl(tpl.Template)
				delete(seenTpl, key)
			}
		}
		collectTpl(page.Template)
	}
	if len(sources) == 0 {
		return nil
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	defer r.bindPageResources(page)()
	sources = r.translateActionSources(page, sources)
	links, err := r.sourceLinks(sources, "CLICK")
	if err != nil {
		return nil
	}
	return links
}

// ooxBuildLinksPt 将页面毫米链接切片转换为页面相对pt热区切片，同时保留外链URI、页内跳转与附件链接
// 入参: links 页面链接列表, pageBox 页面物理毫米框
// 返回: []ooxLinkPt pt坐标链接热区切片
func ooxBuildLinksPt(links []PageLink, pageBox Box) []ooxLinkPt {
	if len(links) == 0 {
		return nil
	}
	linksPt := make([]ooxLinkPt, 0, len(links))
	for _, lk := range links {
		if lk.Box.W <= 0 || lk.Box.H <= 0 {
			continue
		}
		uri := strings.TrimSpace(lk.URI)
		att := strings.TrimSpace(lk.Attachment)
		var dest *Dest
		if lk.Dest != nil && strings.TrimSpace(lk.Dest.PageID) != "" {
			cp := *lk.Dest
			dest = &cp
		}
		if uri == "" && dest == nil && att == "" {
			continue
		}
		linksPt = append(linksPt, ooxLinkPt{
			uri:        uri,
			dest:       dest,
			attachment: att,
			rect:       gfxgo.RectXYWH((lk.Box.X-pageBox.X)*ooxPtPerMM, (lk.Box.Y-pageBox.Y)*ooxPtPerMM, lk.Box.W*ooxPtPerMM, lk.Box.H*ooxPtPerMM),
		})
	}
	return linksPt
}

// ooxExtractPageWithCache 单遍遍历OFD页面同步收集点击超链接并复用导出会话级字体、图像与签章缓存
// 入参: ctx 取消上下文, r 渲染器, page 页面内容, pageBox 页面物理毫米框, tables 本页OFDGo.Table列表, cache 可选跨页导出缓存
// 返回: *ooxExtractedPage 提取结果, error 遍历错误
func ooxExtractPageWithCache(ctx context.Context, r *Renderer, page *PageContent, pageBox Box, tables []ooxExportTable, cache *ooxExportSessionCache) (*ooxExtractedPage, error) {
	if page == nil {
		return nil, fmt.Errorf("page is nil")
	}
	if cache == nil {
		cache = newOOXExportSessionCache()
	}
	hydrated := ooxHydrateTableFrames(r, page, pageBox, tables)
	var links []PageLink
	var linksPt []ooxLinkPt
	preloaded := ooxPageHasCompositeActions(ctx, r, page)
	if preloaded {
		links, _ = r.PageLinksContext(ctx, page)
		if ownLinks := ooxPageOwnClickLinks(ctx, r, page, pageBox); len(ownLinks) > 0 {
			links = append(links, ownLinks...)
		}
		linksPt = ooxBuildLinksPt(links, pageBox)
	}
	estTexts := 0
	for li := range page.Content.Layer {
		for oi := range page.Content.Layer[li].Objects {
			if page.Content.Layer[li].Objects[oi].TextObject != nil {
				estTexts++
			}
		}
	}
	collector := &ooxPageCollector{
		ctx:            ctx,
		renderer:       r,
		pageBox:        pageBox,
		linksPt:        linksPt,
		links:          links,
		preloadedLinks: preloaded,
		tables:         hydrated,
		texts:          make([]ooxExtractedText, 0, estTexts),
		exportCache:    cache,
	}
	if err := r.WalkPageContext(ctx, page, collector); err != nil {
		return nil, err
	}
	if r != nil && r.OnPageText != nil {
		if pt, tErr := r.PageTextContext(ctx, page); tErr == nil && pt != nil {
			r.OnPageText(page, pt)
		}
	}
	if collector.needExactLinks && !preloaded {
		links, _ = r.PageLinksContext(ctx, page)
		if ownLinks := ooxPageOwnClickLinks(ctx, r, page, pageBox); len(ownLinks) > 0 {
			links = append(links, ownLinks...)
		}
		linksPt = ooxBuildLinksPt(links, pageBox)
	} else if !preloaded {
		links = collector.links
		linksPt = collector.linksPt
	}
	if !preloaded && len(linksPt) > 0 {
		matchCollectedLink := func(b gfxgo.Rect) (string, *Dest, string) {
			var uri, att string
			var dest *Dest
			for _, lk := range linksPt {
				if !ooxBoxCenterInRect(b, lk.rect) {
					continue
				}
				if uri == "" && lk.uri != "" {
					uri = lk.uri
				}
				if dest == nil && lk.dest != nil {
					cp := *lk.dest
					dest = &cp
				}
				if att == "" && lk.attachment != "" {
					att = lk.attachment
				}
				if uri != "" && dest != nil && att != "" {
					break
				}
			}
			return uri, dest, att
		}
		for i := range collector.texts {
			if collector.texts[i].linkURI == "" || (collector.texts[i].linkDest == nil && collector.texts[i].linkAttachment == "") {
				u, d, a := matchCollectedLink(collector.texts[i].bounds)
				if collector.texts[i].linkURI == "" {
					collector.texts[i].linkURI = u
				}
				if collector.texts[i].linkDest == nil {
					collector.texts[i].linkDest = d
				}
				if collector.texts[i].linkAttachment == "" {
					collector.texts[i].linkAttachment = a
				}
			}
		}
		for i := range collector.invisTexts {
			if collector.invisTexts[i].linkURI == "" || (collector.invisTexts[i].linkDest == nil && collector.invisTexts[i].linkAttachment == "") {
				u, d, a := matchCollectedLink(collector.invisTexts[i].bounds)
				if collector.invisTexts[i].linkURI == "" {
					collector.invisTexts[i].linkURI = u
				}
				if collector.invisTexts[i].linkDest == nil {
					collector.invisTexts[i].linkDest = d
				}
				if collector.invisTexts[i].linkAttachment == "" {
					collector.invisTexts[i].linkAttachment = a
				}
			}
		}
		for i := range collector.images {
			if collector.images[i].linkURI == "" || (collector.images[i].linkDest == nil && collector.images[i].linkAttachment == "") {
				u, d, a := matchCollectedLink(collector.images[i].bounds)
				if collector.images[i].linkURI == "" {
					collector.images[i].linkURI = u
				}
				if collector.images[i].linkDest == nil {
					collector.images[i].linkDest = d
				}
				if collector.images[i].linkAttachment == "" {
					collector.images[i].linkAttachment = a
				}
			}
		}
	}
	if len(linksPt) > 0 {
		for ti := range collector.tables {
			ooxPopulateTableLinksFromPage(&collector.tables[ti], linksPt)
		}
	}
	ep := &ooxExtractedPage{
		originX:     pageBox.X,
		originY:     pageBox.Y,
		width:       pageBox.W * ooxPtPerMM,
		height:      pageBox.H * ooxPtPerMM,
		tables:      collector.tables,
		texts:       ooxDeduplicateShadowTextsInPlace(collector.texts),
		paths:       collector.paths,
		images:      collector.images,
		comments:    ooxCollectOFDPageComments(ctx, r.reader, page.ID, pageBox),
		links:       links,
		renderer:    r,
		page:        page,
		pageBox:     pageBox,
		compression: r.Compression(),
		ooxExport:   r.OOXExport(),
	}
	ep.darkPageBg = ooxDetectDarkPageBackground(ep)
	if len(collector.invisTexts) > 0 {
		hasScanBg := false
		for _, im := range ep.images {
			if im.bounds.Width()*im.bounds.Height() >= ep.width*ep.height*0.55 {
				hasScanBg = true
				break
			}
		}
		if hasScanBg {
			ep.ocrTexts = ooxDeduplicateShadowTextsInPlace(collector.invisTexts)
		} else {
			origVisible := len(ep.texts)
			type visYEntry struct {
				idx        int
				minY       float64
				maxY       float64
				prefixMaxY float64
				area       float64
			}
			var visY []visYEntry
			if origVisible > 0 {
				visY = make([]visYEntry, origVisible)
				for i := 0; i < origVisible; i++ {
					vb := ep.texts[i].bounds
					visY[i] = visYEntry{
						idx:  i,
						minY: vb.Min.Y,
						maxY: vb.Max.Y,
						area: max(vb.Width()*vb.Height(), 1.0),
					}
				}
				slices.SortFunc(visY, func(a, b visYEntry) int { return cmp.Compare(a.minY, b.minY) })
				curMax := math.Inf(-1)
				for i := range visY {
					if visY[i].maxY > curMax {
						curMax = visY[i].maxY
					}
					visY[i].prefixMaxY = curMax
				}
			}
			type pathYEntry struct {
				idx  int
				minY float64
			}
			var candPaths []pathYEntry
			if len(ep.paths) > 0 {
				candPaths = make([]pathYEntry, 0, len(ep.paths))
				for pi, p := range ep.paths {
					if p.isLine || ooxIsHorizontalRule(p, 16.0) {
						continue
					}
					candPaths = append(candPaths, pathYEntry{idx: pi, minY: p.bounds.Min.Y})
				}
				slices.SortFunc(candPaths, func(a, b pathYEntry) int { return cmp.Compare(a.minY, b.minY) })
			}
			dropPaths := make([]bool, len(ep.paths))
			hasDrop := false
			for _, inv := range collector.invisTexts {
				if strings.TrimSpace(inv.text) == "" {
					continue
				}
				dupVisible := false
				if len(visY) > 0 {
					invArea := max(inv.bounds.Width()*inv.bounds.Height(), 1.0)
					invMinY := inv.bounds.Min.Y
					invMaxY := inv.bounds.Max.Y
					lo := sort.Search(len(visY), func(i int) bool { return visY[i].prefixMaxY > invMinY })
					for i := lo; i < len(visY); i++ {
						if visY[i].minY >= invMaxY {
							break
						}
						if visY[i].maxY <= invMinY {
							continue
						}
						vis := ep.texts[visY[i].idx]
						inter := inv.bounds.Intersect(vis.bounds)
						if !inter.Empty() {
							ovArea := inter.Width() * inter.Height()
							minArea := min(invArea, visY[i].area)
							if ovArea >= minArea*0.45 || ooxBoxCenterInRect(inv.bounds, vis.bounds) {
								dupVisible = true
								break
							}
						}
					}
				}
				if dupVisible {
					continue
				}
				ep.texts = append(ep.texts, inv)
				if len(candPaths) == 0 {
					continue
				}
				expBox := gfxgo.Rect{
					Min: gfxgo.Pt(inv.bounds.Min.X-2.0, inv.bounds.Min.Y-2.0),
					Max: gfxgo.Pt(inv.bounds.Max.X+2.0, inv.bounds.Max.Y+2.0),
				}
				minYLimit := expBox.Min.Y - 1.5
				maxYLimit := expBox.Max.Y + 1.5
				maxW := inv.bounds.Width() + 4.0
				maxH := max(inv.fontSize*1.8, inv.bounds.Height()+4.0)
				lo := sort.Search(len(candPaths), func(i int) bool { return candPaths[i].minY >= minYLimit })
				for i := lo; i < len(candPaths); i++ {
					if candPaths[i].minY > maxYLimit {
						break
					}
					pi := candPaths[i].idx
					if dropPaths[pi] {
						continue
					}
					pb := ep.paths[pi].bounds
					if pb.Width() <= maxW && pb.Height() <= maxH && ooxRectContainsRect(expBox, pb, 1.5) {
						dropPaths[pi] = true
						hasDrop = true
					}
				}
			}
			if hasDrop {
				kept := ep.paths[:0]
				for pi, p := range ep.paths {
					if !dropPaths[pi] {
						kept = append(kept, p)
					}
				}
				ep.paths = kept
			}
		}
	}
	return ep, nil
}

// ooxAbsorbTextDecorations 识别紧贴非表格正文文本底部或中部的水平细线并将其合并为文本的下划线或删除线属性
// 入参: ep 单页提取结果
// 返回: bool 是否修改了任意文本的装饰属性
func ooxAbsorbTextDecorations(ep *ooxExtractedPage) bool {
	if ep == nil || len(ep.texts) == 0 || len(ep.paths) == 0 {
		return false
	}
	type textYEntry struct {
		idx        int
		yLo        float64
		yHi        float64
		prefixMaxY float64
		fs         float64
	}
	textY := make([]textYEntry, 0, len(ep.texts))
	for ti := range ep.texts {
		tb := ep.texts[ti].bounds
		if tb.Width() < 2.0 || math.Abs(ep.texts[ti].rotation) > 2.0 {
			continue
		}
		fs := max(ep.texts[ti].fontSize, 6.0)
		yLo := min(tb.Min.Y+tb.Height()*0.30, tb.Max.Y-fs*0.25)
		yHi := max(tb.Min.Y+tb.Height()*0.70, tb.Max.Y+fs*0.35)
		textY = append(textY, textYEntry{idx: ti, yLo: yLo, yHi: yHi, fs: fs})
	}
	if len(textY) == 0 {
		return false
	}
	slices.SortFunc(textY, func(a, b textYEntry) int { return cmp.Compare(a.yLo, b.yLo) })
	curMax := math.Inf(-1)
	for i := range textY {
		if textY[i].yHi > curMax {
			curMax = textY[i].yHi
		}
		textY[i].prefixMaxY = curMax
	}
	consumed := make([]bool, len(ep.paths))
	anyChanged := false
	for pi, p := range ep.paths {
		if p.custom {
			continue
		}
		var x0, x1, yMid, thick float64
		if p.isLine {
			if math.Abs(p.p0.Y-p.p1.Y) > 1.0 {
				continue
			}
			x0, x1 = min(p.p0.X, p.p1.X), max(p.p0.X, p.p1.X)
			yMid = 0.5 * (p.p0.Y + p.p1.Y)
			if p.stroke != nil {
				thick = p.stroke.Width
			}
		} else if p.preset == "rect" && p.bounds.Height() <= 2.2 && p.bounds.Width() >= 6.0 {
			x0, x1 = p.bounds.Min.X, p.bounds.Max.X
			yMid = p.bounds.Center().Y
			thick = p.bounds.Height()
		} else {
			continue
		}
		segW := x1 - x0
		if segW < 6.0 || thick > 2.5 || (ep.width > 0 && segW >= ep.width*0.42) {
			continue
		}
		matched := false
		lo := sort.Search(len(textY), func(i int) bool { return textY[i].prefixMaxY >= yMid })
		for i := lo; i < len(textY); i++ {
			if textY[i].yLo > yMid {
				break
			}
			if textY[i].yHi < yMid {
				continue
			}
			ti := textY[i].idx
			tb := ep.texts[ti].bounds
			ovL := max(x0, tb.Min.X)
			ovR := min(x1, tb.Max.X)
			if ovR-ovL < min(segW, tb.Width())*0.65 || segW > tb.Width()*1.35 {
				continue
			}
			fs := textY[i].fs
			if yMid >= tb.Max.Y-fs*0.25 && yMid <= tb.Max.Y+fs*0.35 {
				ep.texts[ti].underline = true
				matched = true
			} else if yMid >= tb.Min.Y+tb.Height()*0.30 && yMid <= tb.Min.Y+tb.Height()*0.70 {
				ep.texts[ti].strikeout = true
				matched = true
			}
		}
		if matched {
			consumed[pi] = true
			anyChanged = true
		}
	}
	if !anyChanged {
		return false
	}
	kept := ep.paths[:0]
	for pi, p := range ep.paths {
		if !consumed[pi] {
			kept = append(kept, p)
		}
	}
	ep.paths = kept
	return true
}

// ooxStrokeToTableBorder 将提取到的场景描边转换为独立OFD TableBorder
// 入参: st 源场景描边
// 返回: *TableBorder 对应单元格边框，无描边时返回显式无边框
func ooxStrokeToTableBorder(st *ooxgo.SceneStroke) *TableBorder {
	if st == nil || st.Width <= 0 {
		return ooxTableBorderNone
	}
	b := &TableBorder{
		Style: TableBorderSolid,
		Width: max(st.Width*ooxMMPerPt, 0.088),
		Color: "0 0 0",
	}
	if st.Paint.Kind == ooxgo.ScenePaintSolid {
		b.Color = ooxFormatRGB(st.Paint.Color)
	}
	if st.Extra != nil && len(st.Extra.Dash) > 0 {
		dashOn := st.Extra.Dash[0]
		if dashOn <= max(st.Width*1.45, 1.35) {
			b.Style = TableBorderDotted
		} else {
			b.Style = TableBorderDashed
		}
	}
	return b
}

// ooxExtractPathGridPrimitives 拆分常规矩形、直线及复合PathObject所有子路径，提取横竖网格线段与填充矩形
// 入参: ep 单页提取结果
// 返回: []ooxGridSeg 提取出的横竖基准线段, []gfxgo.Rect 填充矩形框, []gfxgo.Color 填充颜色, []int 填充对应路径索引, map[int]int 各路径总子线段数
func ooxExtractPathGridPrimitives(ep *ooxExtractedPage) ([]ooxGridSeg, []gfxgo.Rect, []gfxgo.Color, []int, map[int]int) {
	var segs []ooxGridSeg
	var fillRects []gfxgo.Rect
	var fillColors []gfxgo.Color
	var fillPathIDs []int
	pathSubTotal := make(map[int]int)
	addRectPrim := func(pi int, r gfxgo.Rect, fill *ooxgo.ScenePaint, stroke *ooxgo.SceneStroke) {
		bw, bh := r.Width(), r.Height()
		if bw >= ep.width*0.92 && bh >= ep.height*0.92 {
			return
		}
		if bh <= 3.5 && bw >= 8.0 {
			var st *ooxgo.SceneStroke
			if stroke != nil {
				st = stroke
			} else if fill != nil && fill.Kind == ooxgo.ScenePaintSolid {
				st = &ooxgo.SceneStroke{Paint: *fill, Width: max(bh, 0.5)}
			}
			if st != nil {
				segs = append(segs, ooxGridSeg{horiz: true, pos: r.Center().Y, start: r.Min.X, end: r.Max.X, pathID: pi, stroke: st})
				pathSubTotal[pi]++
			}
			return
		}
		if bw <= 3.5 && bh >= 6.0 {
			var st *ooxgo.SceneStroke
			if stroke != nil {
				st = stroke
			} else if fill != nil && fill.Kind == ooxgo.ScenePaintSolid {
				st = &ooxgo.SceneStroke{Paint: *fill, Width: max(bw, 0.5)}
			}
			if st != nil {
				segs = append(segs, ooxGridSeg{horiz: false, pos: r.Center().X, start: r.Min.Y, end: r.Max.Y, pathID: pi, stroke: st})
				pathSubTotal[pi]++
			}
			return
		}
		if bw >= 10.0 && bh >= 8.0 {
			if fill != nil && fill.Kind == ooxgo.ScenePaintSolid && fill.Color.A > 0 {
				fillRects = append(fillRects, r)
				fillColors = append(fillColors, fill.Color)
				fillPathIDs = append(fillPathIDs, pi)
			}
			if stroke != nil {
				segs = append(segs,
					ooxGridSeg{horiz: true, pos: r.Min.Y, start: r.Min.X, end: r.Max.X, pathID: pi, stroke: stroke},
					ooxGridSeg{horiz: true, pos: r.Max.Y, start: r.Min.X, end: r.Max.X, pathID: pi, stroke: stroke},
					ooxGridSeg{horiz: false, pos: r.Min.X, start: r.Min.Y, end: r.Max.Y, pathID: pi, stroke: stroke},
					ooxGridSeg{horiz: false, pos: r.Max.X, start: r.Min.Y, end: r.Max.Y, pathID: pi, stroke: stroke},
				)
				pathSubTotal[pi] += 4
			}
		}
	}
	for pi, p := range ep.paths {
		if p.isLine {
			if p.stroke == nil {
				continue
			}
			dx := math.Abs(p.p1.X - p.p0.X)
			dy := math.Abs(p.p1.Y - p.p0.Y)
			if dy <= 1.5 && dx >= 8.0 {
				segs = append(segs, ooxGridSeg{horiz: true, pos: 0.5 * (p.p0.Y + p.p1.Y), start: min(p.p0.X, p.p1.X), end: max(p.p0.X, p.p1.X), pathID: pi, stroke: p.stroke})
				pathSubTotal[pi]++
			} else if dx <= 1.5 && dy >= 6.0 {
				segs = append(segs, ooxGridSeg{horiz: false, pos: 0.5 * (p.p0.X + p.p1.X), start: min(p.p0.Y, p.p1.Y), end: max(p.p0.Y, p.p1.Y), pathID: pi, stroke: p.stroke})
				pathSubTotal[pi]++
			}
			continue
		}
		if !p.custom && (p.preset == "rect" || p.preset == "roundRect") && math.Abs(p.rotation) <= 1.0 {
			addRectPrim(pi, p.bounds, p.fill, p.stroke)
			continue
		}
		if p.path.Empty() {
			continue
		}
		var subPts []gfxgo.Point
		hasCurve := false
		flushSub := func(closed bool) {
			if len(subPts) < 2 {
				subPts = subPts[:0]
				hasCurve = false
				return
			}
			if !hasCurve {
				minX, minY := subPts[0].X, subPts[0].Y
				maxX, maxY := subPts[0].X, subPts[0].Y
				for _, pt := range subPts[1:] {
					minX, maxX = min(minX, pt.X), max(maxX, pt.X)
					minY, maxY = min(minY, pt.Y), max(maxY, pt.Y)
				}
				isClosedRect := closed || (len(subPts) >= 4 && math.Hypot(subPts[0].X-subPts[len(subPts)-1].X, subPts[0].Y-subPts[len(subPts)-1].Y) <= 1.5)
				if isClosedRect && len(subPts) <= 8 {
					bw, bh := maxX-minX, maxY-minY
					if (bh <= 3.5 && bw >= 10.0) || (bw <= 3.5 && bh >= 6.0) {
						addRectPrim(pi, gfxgo.Rect{Min: gfxgo.Pt(minX, minY), Max: gfxgo.Pt(maxX, maxY)}, p.fill, p.stroke)
						subPts = subPts[:0]
						hasCurve = false
						return
					}
					allAxis := true
					nEdge := len(subPts) - 1
					if closed {
						nEdge = len(subPts)
					}
					for ei := 0; ei < nEdge; ei++ {
						a := subPts[ei]
						b := subPts[(ei+1)%len(subPts)]
						if math.Abs(a.X-b.X) > 1.5 && math.Abs(a.Y-b.Y) > 1.5 {
							allAxis = false
							break
						}
					}
					if allAxis && (bw > 0.2 || bh > 0.2) {
						addRectPrim(pi, gfxgo.Rect{Min: gfxgo.Pt(minX, minY), Max: gfxgo.Pt(maxX, maxY)}, p.fill, p.stroke)
						subPts = subPts[:0]
						hasCurve = false
						return
					}
				}
				if p.stroke != nil {
					nEdge := len(subPts) - 1
					if closed {
						nEdge = len(subPts)
					}
					for ei := 0; ei < nEdge; ei++ {
						a := subPts[ei]
						b := subPts[(ei+1)%len(subPts)]
						dx := math.Abs(b.X - a.X)
						dy := math.Abs(b.Y - a.Y)
						if dy <= 1.5 && dx >= 8.0 {
							segs = append(segs, ooxGridSeg{horiz: true, pos: 0.5 * (a.Y + b.Y), start: min(a.X, b.X), end: max(a.X, b.X), pathID: pi, stroke: p.stroke})
							pathSubTotal[pi]++
						} else if dx <= 1.5 && dy >= 6.0 {
							segs = append(segs, ooxGridSeg{horiz: false, pos: 0.5 * (a.X + b.X), start: min(a.Y, b.Y), end: max(a.Y, b.Y), pathID: pi, stroke: p.stroke})
							pathSubTotal[pi]++
						} else if dx > 1.5 || dy > 1.5 {
							pathSubTotal[pi]++
						}
					}
				} else {
					pathSubTotal[pi]++
				}
			} else {
				pathSubTotal[pi]++
			}
			subPts = subPts[:0]
			hasCurve = false
		}
		for seg := range p.path.Segments() {
			switch seg.Verb {
			case gfxgo.VerbMove:
				flushSub(false)
				subPts = append(subPts, seg.P0)
			case gfxgo.VerbLine:
				subPts = append(subPts, seg.P0)
			case gfxgo.VerbQuad, gfxgo.VerbCubic:
				hasCurve = true
				subPts = append(subPts, seg.P0)
			case gfxgo.VerbClose:
				flushSub(true)
			}
		}
		flushSub(false)
	}
	return segs, fillRects, fillColors, fillPathIDs, pathSubTotal
}

// ooxReadFontSourceKeyContext 按显式取消上下文并发安全读取字体源字节与内容摘要，避免无锁读取Renderer.pageContext
// 入参: ctx 取消上下文, r 渲染器, key 规范字体缓存键
// 返回: []byte 字体字节, [32]byte 内容摘要, error 读取或取消错误
func ooxReadFontSourceKeyContext(ctx context.Context, r *Renderer, key fontSourceKey) ([]byte, [32]byte, error) {
	if cached, ok := r.fontSourcesCache.data.get(key); ok {
		return cached.data, cached.digest, cached.err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	loaded, err := r.fontSourcesCache.data.load(ctx, key, func() (fontSourceData, int, error) {
		var procKey processFontKey
		var dirDigest [32]byte
		useProcCache := false
		hasDirDigest := false
		if key.kind == fontSourceFile {
			if fp, fileSize, modTime, fpErr := basefont.FileFaceFingerprint(key.name, key.face); fpErr == nil {
				procKey = processFontKey{path: filepath.Clean(key.name), size: fileSize, modTime: modTime, face: key.face}
				dirDigest = fp
				useProcCache = true
				hasDirDigest = true
				if cached, digest, ok := getProcessFontCache(procKey); ok {
					return fontSourceData{data: cached, digest: digest}, len(cached) + 256, nil
				}
			} else if info, statErr := os.Stat(key.name); statErr == nil && info.Mode().IsRegular() {
				procKey = processFontKey{path: filepath.Clean(key.name), size: info.Size(), modTime: info.ModTime().UnixNano(), face: key.face}
				useProcCache = true
				if cached, digest, ok := getProcessFontCache(procKey); ok {
					return fontSourceData{data: cached, digest: digest}, len(cached) + 256, nil
				}
			}
		}
		var data []byte
		var readErr error
		if key.face > 0 || isFontCollectionPath(key.name) {
			if key.kind == fontSourceFile {
				data, readErr = basefont.ExtractFaceFile(key.name, key.face)
			} else if key.kind == fontSourceFS {
				extracted := false
				if file, openErr := r.fontFS[key.index].Open(key.name); openErr == nil {
					if ra, ok := file.(io.ReaderAt); ok {
						if info, statErr := file.Stat(); statErr == nil && info.Size() >= 12 {
							data, readErr = basefont.ExtractFaceAt(ra, info.Size(), key.face)
							extracted = true
						}
					}
					_ = file.Close()
				}
				if !extracted {
					fileKey := key
					fileKey.face = 0
					data, readErr = r.fontSourcesCache.collections.load(ctx, fileKey, func() ([]byte, int, error) {
						raw, rawErr := r.readRawFontSource(key)
						if rawErr != nil {
							return nil, 0, rawErr
						}
						return raw, len(raw) + 256, nil
					})
				}
			}
		} else {
			data, readErr = r.readRawFontSource(key)
			if readErr == nil && bytes.HasPrefix(data, []byte("ttcf")) {
				fileKey := key
				fileKey.face = 0
				r.fontSourcesCache.collections.put(fileKey, data, len(data)+256)
			}
		}
		if readErr == nil && bytes.HasPrefix(data, []byte("ttcf")) {
			data, readErr = extractCollectionFontCached(data, key.face)
		}
		symbolChanged := false
		if readErr == nil {
			orig := data
			data, _, readErr = basefont.SymbolProgram(ctx, data, "")
			if readErr == nil && (len(data) != len(orig) || (len(orig) > 0 && &data[0] != &orig[0])) {
				symbolChanged = true
			}
		}
		if errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
			return fontSourceData{}, 0, readErr
		}
		var digest [32]byte
		if readErr == nil && len(data) > 0 {
			if hasDirDigest && !symbolChanged {
				digest = dirDigest
			} else {
				digest = sha256.Sum256(data)
			}
			if useProcCache {
				putProcessFontCache(procKey, data, digest)
			}
		}
		return fontSourceData{data: data, digest: digest, err: readErr}, len(data) + 256, nil
	})
	if err != nil {
		return nil, [32]byte{}, err
	}
	return loaded.data, loaded.digest, loaded.err
}

// ooxPopulateTableLinksFromPage 按页面链接热区坐标为原生结构化表格的各单元格补齐超链接映射
// 入参: et 目标导出表格指针, links 本页提取的链接热区切片
func ooxPopulateTableLinksFromPage(et *ooxExportTable, links []ooxLinkPt) {
	if et == nil || len(links) == 0 || et.framePt.Empty() || len(et.table.Rows) == 0 || len(et.table.Columns) == 0 {
		return
	}
	nRows := len(et.table.Rows)
	nCols := len(et.table.Columns)
	xs := make([]float64, nCols+1)
	xs[0] = et.framePt.Min.X
	totalColW := 0.0
	for _, col := range et.table.Columns {
		totalColW += max(col.Width*ooxPtPerMM, 0.5)
	}
	colScale := 1.0
	if totalColW > 0 && et.framePt.Width() > 0 {
		colScale = et.framePt.Width() / totalColW
	}
	for c, col := range et.table.Columns {
		xs[c+1] = xs[c] + max(col.Width*ooxPtPerMM, 0.5)*colScale
	}
	ys := make([]float64, nRows+1)
	ys[0] = et.framePt.Min.Y
	totalRowH := 0.0
	for _, row := range et.table.Rows {
		totalRowH += max(row.Height*ooxPtPerMM, 0.5)
	}
	rowScale := 1.0
	if totalRowH > 0 && et.framePt.Height() > 0 {
		rowScale = et.framePt.Height() / totalRowH
	}
	for r, row := range et.table.Rows {
		ys[r+1] = ys[r] + max(row.Height*ooxPtPerMM, 0.5)*rowScale
	}
	for r := 0; r < nRows && r < len(et.table.Cells); r++ {
		for c := 0; c < nCols && c < len(et.table.Cells[r]); c++ {
			cell := et.table.Cells[r][c]
			if cell.Covered || len(cell.Content.Runs) == 0 {
				continue
			}
			rs := min(max(cell.RowSpan, 1), nRows-r)
			cs := min(max(cell.ColSpan, 1), nCols-c)
			cb := gfxgo.Rect{Min: gfxgo.Pt(xs[c], ys[r]), Max: gfxgo.Pt(xs[c+cs], ys[r+rs])}
			matchedURI := ""
			bestArea := 0.0
			for _, lk := range links {
				if lk.uri == "" || lk.rect.Empty() {
					continue
				}
				inter := cb.Intersect(lk.rect)
				if inter.Empty() {
					continue
				}
				area := inter.Width() * inter.Height()
				lkArea := lk.rect.Width() * lk.rect.Height()
				if area >= lkArea*0.5 || ooxBoxCenterInRect(cb, lk.rect) || ooxBoxCenterInRect(lk.rect, cb) {
					if area > bestArea {
						bestArea = area
						matchedURI = lk.uri
					}
				}
			}
			if matchedURI == "" {
				continue
			}
			if et.runLinkURIs == nil {
				et.runLinkURIs = make(map[[2]int][]string)
			}
			existing := et.runLinkURIs[[2]int{r, c}]
			if len(existing) < len(cell.Content.Runs) {
				grown := make([]string, len(cell.Content.Runs))
				copy(grown, existing)
				existing = grown
			}
			for ri, run := range cell.Content.Runs {
				if existing[ri] == "" && strings.TrimSpace(run.Text) != "" {
					existing[ri] = matchedURI
				}
			}
			et.runLinkURIs[[2]int{r, c}] = existing
		}
	}
}

// ooxPopulateTableCellsContent 根据网格行列坐标把单元格文本与底纹填充写入TableCell并推导水平与垂直对齐、真实表头特征、Run级嵌入字体键与超链接映射
// 入参: cells 目标二维单元格切片, cellTexts 每格提取文本, xs 列边界pt, ys 行边界pt, fnames 输出字体族映射
// 返回: bool 首行是否具备真实表头特征（底纹差异或原稿显著加粗）, map[[2]int][]ooxTableRunEmbedKey 单元格Run嵌入字体归属映射, map[[2]int][]string 单元格Run超链接URI映射
func ooxPopulateTableCellsContent(cells [][]TableCell, cellTexts [][][]ooxExtractedText, xs, ys []float64, fnames map[string]string) (bool, map[[2]int][]ooxTableRunEmbedKey, map[[2]int][]string) {
	nRows := len(cells)
	if nRows == 0 {
		return false, nil, nil
	}
	nCols := len(cells[0])
	firstShaded, bodyShaded := false, false
	firstBoldChars, firstTotalChars := 0, 0
	bodyBoldChars, bodyTotalChars := 0, 0
	var runEmbedKeys map[[2]int][]ooxTableRunEmbedKey
	var runLinkURIs map[[2]int][]string
	for r := 0; r < nRows; r++ {
		for c := 0; c < nCols; c++ {
			if cells[r][c].Covered {
				continue
			}
			if bg := cells[r][c].Background; bg != "" && bg != "255 255 255" && bg != "254 254 254" {
				if r == 0 {
					firstShaded = true
				} else {
					bodyShaded = true
				}
			}
			items := cellTexts[r][c]
			if len(items) == 0 {
				continue
			}
			rs := max(cells[r][c].RowSpan, 1)
			cs := max(cells[r][c].ColSpan, 1)
			cb := gfxgo.Rect{Min: gfxgo.Pt(xs[c], ys[r]), Max: gfxgo.Pt(xs[c+cs], ys[r+rs])}
			vLines := ooxClusterTextLinesSorted(items)
			var runs []RichTextRun
			var cellKeys []ooxTableRunEmbedKey
			var cellLinks []string
			cellHasEmbed := false
			cellHasLink := false
			align := "left"
			if len(vLines) > 0 {
				lGap := vLines[0].bounds.Min.X - cb.Min.X
				rGap := cb.Max.X - vLines[0].bounds.Max.X
				if vLines[0].bounds.Width() < cb.Width()*0.82 && lGap > 3 && rGap > 3 && math.Abs(lGap-rGap) <= max(cb.Width()*0.12, 6.0) {
					align = "center"
				} else if vLines[0].bounds.Width() < cb.Width()*0.78 && lGap > cb.Width()*0.18 && rGap <= 10 {
					align = "right"
				}
				tTop := vLines[0].bounds.Min.Y
				tBot := vLines[len(vLines)-1].bounds.Max.Y
				topGap := tTop - cb.Min.Y
				botGap := cb.Max.Y - tBot
				if cb.Height()-(tBot-tTop) >= 5.0 {
					if topGap <= max(cb.Height()*0.18, 4.0) && botGap > topGap*2.0+2.0 {
						cells[r][c].VAlign = TableVAlignTop
					} else if botGap <= max(cb.Height()*0.18, 4.0) && topGap > botGap*2.0+2.0 {
						cells[r][c].VAlign = TableVAlignBottom
					} else {
						cells[r][c].VAlign = TableVAlignMiddle
					}
				} else {
					cells[r][c].VAlign = TableVAlignMiddle
				}
			}
			for li, ln := range vLines {
				if li > 0 {
					prevLn := vLines[li-1]
					prevTrim := strings.TrimSpace(prevLn.text)
					curTrim := strings.TrimSpace(ln.text)
					prevFilled := cb.Max.X-prevLn.bounds.Max.X <= max(prevLn.fontSize*2.4, 18.0)
					_, _, curIsList := ooxDetectListPrefix(curTrim)
					curSpecialStart := curIsList || strings.HasPrefix(curTrim, "[") || strings.HasPrefix(curTrim, "【") || strings.HasPrefix(curTrim, "注") || strings.HasPrefix(curTrim, "——") || strings.Contains(curTrim, "———")
					prevExplicitBreak := strings.HasSuffix(prevTrim, ":") || strings.HasSuffix(prevTrim, "：") || strings.HasSuffix(prevTrim, ";") || strings.HasSuffix(prevTrim, "；") || strings.Contains(prevTrim, "———")
					curIndented := ln.bounds.Min.X-prevLn.bounds.Min.X > max(prevLn.fontSize*0.8, 6.0)
					naturalWrap := prevFilled && !curSpecialStart && !prevExplicitBreak && !curIndented
					if !naturalWrap {
						runs = append(runs, RichTextRun{Text: "\n", Format: TextFormat{Size: ln.fontSize * ooxMMPerPt}})
						cellKeys = append(cellKeys, ooxTableRunEmbedKey{})
						cellLinks = append(cellLinks, "")
					} else if len(runs) > 0 && len(ln.items) > 0 {
						lastRunText := runs[len(runs)-1].Text
						nextFirstText := ln.items[0].text
						if lastRunText != "" && nextFirstText != "" {
							lr, _ := utf8.DecodeLastRuneInString(lastRunText)
							fr, _ := utf8.DecodeRuneInString(nextFirstText)
							if lr < 128 && fr < 128 && !unicode.IsSpace(lr) && !unicode.IsSpace(fr) && lr != '-' && lr != '/' && lr != '_' {
								runs = append(runs, RichTextRun{Text: " ", Format: TextFormat{Size: ln.fontSize * ooxMMPerPt}})
								cellKeys = append(cellKeys, ooxTableRunEmbedKey{})
								cellLinks = append(cellLinks, "")
							}
						}
					}
				}
				for k, it := range ln.items {
					txt := it.text
					if k > 0 {
						gap := it.bounds.Min.X - ln.items[k-1].bounds.Max.X
						minFS := max(min(it.fontSize, ln.items[k-1].fontSize), 4.0)
						if gap > max(minFS*0.20, 1.4) && !strings.HasPrefix(txt, " ") {
							lr, _ := utf8.DecodeLastRuneInString(ln.items[k-1].text)
							fr, _ := utf8.DecodeRuneInString(txt)
							if !ooxShouldSuppressAutoSpace(lr, fr, gap/minFS, ln.items[k-1].text, txt) {
								txt = " " + txt
							}
						}
					}
					nRunes := utf8.RuneCountInString(strings.TrimSpace(txt))
					if nRunes > 0 {
						if r == 0 {
							firstTotalChars += nRunes
							if it.bold {
								firstBoldChars += nRunes
							}
						} else {
							bodyTotalChars += nRunes
							if it.bold {
								bodyBoldChars += nRunes
							}
						}
					}
					clrStr := ooxFormatRGB(it.color)
					if it.fontFamily != "" {
						fnames[it.fontFamily] = it.fontFamily
					}
					if it.fontEastAsia != "" {
						fnames[it.fontEastAsia] = it.fontEastAsia
					}
					if it.fontAscii != "" {
						fnames[it.fontAscii] = it.fontAscii
					}
					runs = append(runs, RichTextRun{
						Text: txt,
						Format: TextFormat{
							Font:      it.fontFamily,
							Size:      it.fontSize * ooxMMPerPt,
							Bold:      it.bold,
							Italic:    it.italic,
							Underline: it.underline,
							Strikeout: it.strikeout,
							Color:     clrStr,
						},
					})
					cellKeys = append(cellKeys, ooxTableRunEmbedKey{key: it.embedFontKey, has: it.hasEmbedFont})
					if it.hasEmbedFont {
						cellHasEmbed = true
					}
					cellLinks = append(cellLinks, it.linkURI)
					if it.linkURI != "" {
						cellHasLink = true
					}
				}
			}
			cells[r][c].Content = RichText{Layout: TextLayout{Align: align, Wrap: true}, Runs: runs}
			if cellHasEmbed {
				if runEmbedKeys == nil {
					runEmbedKeys = make(map[[2]int][]ooxTableRunEmbedKey)
				}
				runEmbedKeys[[2]int{r, c}] = cellKeys
			}
			if cellHasLink {
				if runLinkURIs == nil {
					runLinkURIs = make(map[[2]int][]string)
				}
				runLinkURIs[[2]int{r, c}] = cellLinks
			}
		}
	}
	if firstShaded && !bodyShaded {
		return true, runEmbedKeys, runLinkURIs
	}
	if firstTotalChars > 0 && float64(firstBoldChars)/float64(firstTotalChars) >= 0.7 {
		if bodyTotalChars == 0 || float64(bodyBoldChars)/float64(bodyTotalChars) < 0.5 {
			return true, runEmbedKeys, runLinkURIs
		}
	}
	return false, runEmbedKeys, runLinkURIs
}

// ooxClusterSpanColumns 将一组视觉行拆分为列片段并通过X区间投影聚类出稳定的列边界
// 入参: lines 视觉行切片, minCols 最小列数
// 返回: []float64 列边界pt（长度=列数+1）, [][]ooxSheetSpan 各行拆分后的列片段, [][]int 各片段所属列索引, bool 是否形成稳定多列
func ooxClusterSpanColumns(lines []ooxVisualLine, minCols int) ([]float64, [][]ooxSheetSpan, [][]int, bool) {
	if len(lines) < 2 {
		return nil, nil, nil, false
	}
	needMultiLines := max(2, len(lines)/2)
	estMultiLines := 0
	estIvs := 0
	for _, ln := range lines {
		if len(ln.items) == 0 {
			continue
		}
		lineSpans := 0
		hasNonSpace := false
		for k := range ln.items {
			it := &ln.items[k]
			if k > 0 {
				gap := it.bounds.Min.X - ln.items[k-1].bounds.Max.X
				if gap >= max(it.fontSize*1.25, 12.0) {
					if hasNonSpace {
						lineSpans++
						hasNonSpace = false
					}
				}
			}
			if !hasNonSpace && strings.TrimSpace(it.text) != "" {
				hasNonSpace = true
			}
		}
		if hasNonSpace {
			lineSpans++
		}
		estIvs += lineSpans
		if lineSpans >= minCols {
			estMultiLines++
		}
	}
	if estIvs < minCols*2 || estMultiLines < needMultiLines {
		return nil, nil, nil, false
	}
	rowSpans := make([][]ooxSheetSpan, len(lines))
	type xInterval struct {
		x0, x1 float64
	}
	ivs := make([]xInterval, 0, estIvs)
	multiLineCount := 0
	var buf strings.Builder
	for li, ln := range lines {
		if len(ln.items) == 0 {
			continue
		}
		spans := make([]ooxSheetSpan, 0, min(len(ln.items), 8))
		var cur ooxSheetSpan
		startIdx := 0
		hasCur := false
		buf.Reset()
		flush := func(endIdx int) {
			if hasCur {
				if txt := strings.TrimSpace(buf.String()); txt != "" {
					cur.text = txt
					cur.centerX = 0.5 * (cur.minX + cur.maxX)
					cur.items = ln.items[startIdx:endIdx:endIdx]
					spans = append(spans, cur)
					ivs = append(ivs, xInterval{x0: cur.minX, x1: cur.maxX})
				}
			}
			cur = ooxSheetSpan{}
			hasCur = false
			buf.Reset()
		}
		for k := range ln.items {
			it := &ln.items[k]
			if k > 0 {
				gap := it.bounds.Min.X - ln.items[k-1].bounds.Max.X
				if gap >= max(it.fontSize*1.25, 12.0) {
					flush(k)
				} else if gap > max(it.fontSize*0.28, 2.0) && !strings.HasSuffix(buf.String(), " ") && !strings.HasPrefix(it.text, " ") {
					buf.WriteByte(' ')
				}
			}
			if !hasCur {
				startIdx = k
				hasCur = true
				cur.minX = it.bounds.Min.X
				cur.maxX = it.bounds.Max.X
				cur.fontSize = it.fontSize
			} else {
				cur.minX = min(cur.minX, it.bounds.Min.X)
				cur.maxX = max(cur.maxX, it.bounds.Max.X)
			}
			buf.WriteString(it.text)
		}
		flush(len(ln.items))
		rowSpans[li] = spans
		if len(spans) >= minCols {
			multiLineCount++
		}
	}
	if len(ivs) < minCols*2 || multiLineCount < needMultiLines {
		return nil, nil, nil, false
	}
	slices.SortFunc(ivs, func(a, b xInterval) int {
		if a.x0 != b.x0 {
			return cmp.Compare(a.x0, b.x0)
		}
		return cmp.Compare(a.x1, b.x1)
	})
	var cols []xInterval
	for _, iv := range ivs {
		if len(cols) == 0 {
			cols = append(cols, iv)
			continue
		}
		last := &cols[len(cols)-1]
		if iv.x0 <= last.x1+4.0 {
			if iv.x1 > last.x1 {
				last.x1 = iv.x1
			}
		} else {
			cols = append(cols, iv)
		}
	}
	if len(cols) < minCols {
		return nil, nil, nil, false
	}
	xs := make([]float64, len(cols)+1)
	xs[0] = max(cols[0].x0-4.0, 0)
	for i := 0; i < len(cols)-1; i++ {
		xs[i+1] = 0.5 * (cols[i].x1 + cols[i+1].x0)
	}
	xs[len(cols)] = cols[len(cols)-1].x1 + 4.0
	colAssign := make([][]int, len(lines))
	for li, spans := range rowSpans {
		assign := make([]int, len(spans))
		lastC := -1
		for si, sp := range spans {
			bestC := 0
			bestOv := -1.0
			for ci := 0; ci < len(cols); ci++ {
				ov := min(sp.maxX, xs[ci+1]) - max(sp.minX, xs[ci])
				if ov > bestOv {
					bestOv = ov
					bestC = ci
				}
			}
			if bestC <= lastC {
				if lastC+1 < len(cols) {
					bestC = lastC + 1
				} else {
					bestC = len(cols) - 1
				}
			}
			assign[si] = bestC
			lastC = bestC
		}
		colAssign[li] = assign
	}
	return xs, rowSpans, colAssign, true
}

// ooxDetectGridTables 从未归属OFDGo.Table的复合网格线、三线表与规整对齐无线表自动几何重建结构化表格并合并入ep.tables
// 入参: ep 单页提取结果
func ooxDetectGridTables(ep *ooxExtractedPage) {
	if ep == nil {
		return
	}
	segs, fillRects, fillColors, fillPathIDs, pathSubTotal := ooxExtractPathGridPrimitives(ep)
	usedPaths := make([]bool, len(ep.paths))
	usedTexts := make([]bool, len(ep.texts))
	usedSegIdx := make([]bool, len(segs))
	usedImages := make([]bool, len(ep.images))
	hasUsedPaths := false
	hasUsedTexts := false
	hasUsedImages := false
	pathHitCount := make(map[int]int)
	type gridYIdx struct {
		idx int
		cy  float64
	}
	textsByCY := make([]gridYIdx, len(ep.texts))
	for ti, txt := range ep.texts {
		textsByCY[ti] = gridYIdx{idx: ti, cy: txt.bounds.Center().Y}
	}
	slices.SortFunc(textsByCY, func(a, b gridYIdx) int {
		if a.cy != b.cy {
			return cmp.Compare(a.cy, b.cy)
		}
		return cmp.Compare(a.idx, b.idx)
	})
	var fillsByCY []gridYIdx
	if len(fillRects) > 0 {
		fillsByCY = make([]gridYIdx, len(fillRects))
		for fi, fr := range fillRects {
			fillsByCY[fi] = gridYIdx{idx: fi, cy: fr.Center().Y}
		}
		slices.SortFunc(fillsByCY, func(a, b gridYIdx) int {
			if a.cy != b.cy {
				return cmp.Compare(a.cy, b.cy)
			}
			return cmp.Compare(a.idx, b.idx)
		})
	}
	var imgsByCY []gridYIdx
	if len(ep.images) > 0 {
		imgsByCY = make([]gridYIdx, 0, len(ep.images))
		for ii, im := range ep.images {
			if im.isStamp {
				continue
			}
			imgsByCY = append(imgsByCY, gridYIdx{idx: ii, cy: im.bounds.Center().Y})
		}
		slices.SortFunc(imgsByCY, func(a, b gridYIdx) int {
			if a.cy != b.cy {
				return cmp.Compare(a.cy, b.cy)
			}
			return cmp.Compare(a.idx, b.idx)
		})
	}
	collectTextsInRect := func(rect gfxgo.Rect, dst []int) []int {
		dst = dst[:0]
		lo := sort.Search(len(textsByCY), func(i int) bool { return textsByCY[i].cy >= rect.Min.Y })
		for i := lo; i < len(textsByCY); i++ {
			if textsByCY[i].cy > rect.Max.Y {
				break
			}
			ti := textsByCY[i].idx
			if usedTexts[ti] {
				continue
			}
			if ooxBoxCenterInRect(ep.texts[ti].bounds, rect) {
				dst = append(dst, ti)
			}
		}
		if len(dst) > 1 {
			slices.Sort(dst)
		}
		return dst
	}
	var queryBuf []int
	var fillQueryBuf []int
	var imgQueryBuf []int
	clusterCoords := func(vals []float64, tol float64) []float64 {
		if len(vals) == 0 {
			return nil
		}
		sort.Float64s(vals)
		var out []float64
		sum, cnt := vals[0], 1
		for i := 1; i < len(vals); i++ {
			if vals[i]-sum/float64(cnt) <= tol {
				sum += vals[i]
				cnt++
			} else {
				out = append(out, sum/float64(cnt))
				sum, cnt = vals[i], 1
			}
		}
		out = append(out, sum/float64(cnt))
		return out
	}
	if len(segs) >= 4 && len(segs) <= 12000 {
		parent := make([]int, len(segs))
		for i := range parent {
			parent[i] = i
		}
		var find func(int) int
		find = func(x int) int {
			for parent[x] != x {
				parent[x] = parent[parent[x]]
				x = parent[x]
			}
			return x
		}
		union := func(a, b int) {
			ra, rb := find(a), find(b)
			if ra != rb {
				parent[ra] = rb
			}
		}
		const connTol = 3.0
		var hIndices, vIndices []int
		for i, sg := range segs {
			if sg.horiz {
				hIndices = append(hIndices, i)
			} else {
				vIndices = append(vIndices, i)
			}
		}
		if len(hIndices) >= 2 && len(vIndices) >= 1 {
			sort.Slice(hIndices, func(i, j int) bool {
				a, b := segs[hIndices[i]], segs[hIndices[j]]
				if a.pos != b.pos {
					return a.pos < b.pos
				}
				return a.start < b.start
			})
			for i := 0; i < len(hIndices); i++ {
				ai := hIndices[i]
				a := segs[ai]
				for j := i + 1; j < len(hIndices); j++ {
					bi := hIndices[j]
					b := segs[bi]
					if b.pos-a.pos > connTol {
						break
					}
					if a.end >= b.start-connTol && b.end >= a.start-connTol {
						union(ai, bi)
					}
				}
			}
			sort.Slice(vIndices, func(i, j int) bool {
				a, b := segs[vIndices[i]], segs[vIndices[j]]
				if a.pos != b.pos {
					return a.pos < b.pos
				}
				return a.start < b.start
			})
			for i := 0; i < len(vIndices); i++ {
				ai := vIndices[i]
				a := segs[ai]
				for j := i + 1; j < len(vIndices); j++ {
					bi := vIndices[j]
					b := segs[bi]
					if b.pos-a.pos > connTol {
						break
					}
					if a.end >= b.start-connTol && b.end >= a.start-connTol {
						union(ai, bi)
					}
				}
			}
			hByStart := slices.Clone(hIndices)
			sort.Slice(hByStart, func(i, j int) bool {
				return segs[hByStart[i]].start < segs[hByStart[j]].start
			})
			activeH := make([]int, 0, 32)
			hp := 0
			for _, vi := range vIndices {
				v := segs[vi]
				for hp < len(hByStart) && segs[hByStart[hp]].start-connTol <= v.pos {
					activeH = append(activeH, hByStart[hp])
					hp++
				}
				keptH := activeH[:0]
				for _, hi := range activeH {
					h := segs[hi]
					if h.end+connTol < v.pos {
						continue
					}
					keptH = append(keptH, hi)
					if h.pos >= v.start-connTol && h.pos <= v.end+connTol {
						union(hi, vi)
					}
				}
				activeH = keptH
			}
			compsMap := make(map[int][]int)
			for i := range segs {
				r := find(i)
				compsMap[r] = append(compsMap[r], i)
			}
			type gridComp struct {
				root     int
				minOrder int
				idxs     []int
			}
			compList := make([]gridComp, 0, len(compsMap))
			for root, idxs := range compsMap {
				minOrd := 1 << 30
				for _, idx := range idxs {
					if ord := ep.paths[segs[idx].pathID].order; ord < minOrd {
						minOrd = ord
					}
				}
				compList = append(compList, gridComp{root: root, minOrder: minOrd, idxs: idxs})
			}
			sort.Slice(compList, func(i, j int) bool {
				if compList[i].minOrder != compList[j].minOrder {
					return compList[i].minOrder < compList[j].minOrder
				}
				return compList[i].root < compList[j].root
			})
			for _, comp := range compList {
				idxs := comp.idxs
				var hSegs, vSegs []ooxGridSeg
				var yRaw, xRaw []float64
				var sampleStroke *ooxgo.SceneStroke
				hMinX, hMaxX := math.Inf(1), math.Inf(-1)
				for _, idx := range idxs {
					sg := segs[idx]
					if sampleStroke == nil && sg.stroke != nil {
						sampleStroke = sg.stroke
					}
					if sg.horiz {
						hSegs = append(hSegs, sg)
						yRaw = append(yRaw, sg.pos)
						hMinX = min(hMinX, sg.start)
						hMaxX = max(hMaxX, sg.end)
					} else {
						vSegs = append(vSegs, sg)
						xRaw = append(xRaw, sg.pos)
					}
				}
				if len(hSegs) < 2 || len(vSegs) < 1 {
					continue
				}
				ys := clusterCoords(yRaw, 2.5)
				xs := clusterCoords(xRaw, 2.5)
				if len(xs) > 0 && finite(hMinX) && hMinX < xs[0]-8.0 {
					xs = append([]float64{hMinX}, xs...)
				}
				if len(xs) > 0 && finite(hMaxX) && hMaxX > xs[len(xs)-1]+8.0 {
					xs = append(xs, hMaxX)
				}
				nRows := len(ys) - 1
				nCols := len(xs) - 1
				if nRows < 1 || nCols < 1 || (nRows == 1 && nCols == 1) {
					continue
				}
				framePt := gfxgo.Rect{Min: gfxgo.Pt(xs[0], ys[0]), Max: gfxgo.Pt(xs[nCols], ys[nRows])}
				if framePt.Width() < 24.0 || framePt.Height() < 12.0 {
					continue
				}
				hBuckets := make([][]ooxGridSeg, len(ys))
				for _, h := range hSegs {
					idx := sort.SearchFloat64s(ys, h.pos-3.0)
					for idx < len(ys) && ys[idx] <= h.pos+3.0 {
						hBuckets[idx] = append(hBuckets[idx], h)
						idx++
					}
				}
				vBuckets := make([][]ooxGridSeg, len(xs))
				for _, v := range vSegs {
					idx := sort.SearchFloat64s(xs, v.pos-3.0)
					for idx < len(xs) && xs[idx] <= v.pos+3.0 {
						vBuckets[idx] = append(vBuckets[idx], v)
						idx++
					}
				}
				hWallOK := make([]bool, (nRows+1)*nCols)
				hWallSt := make([]*ooxgo.SceneStroke, (nRows+1)*nCols)
				for rEdge := 0; rEdge <= nRows; rEdge++ {
					rowOff := rEdge * nCols
					segs := hBuckets[rEdge]
					for c := 0; c < nCols; c++ {
						x0, x1 := xs[c], xs[c+1]
						span := x1 - x0
						if span <= 1e-3 {
							hWallOK[rowOff+c] = true
							hWallSt[rowOff+c] = sampleStroke
							continue
						}
						covered := 0.0
						var best *ooxgo.SceneStroke
						bestOv := 0.0
						for _, h := range segs {
							ov := min(h.end, x1) - max(h.start, x0)
							if ov > 0 {
								covered += ov
								if h.stroke != nil && (ov > bestOv+1e-3 || (math.Abs(ov-bestOv) <= 1e-3 && (best == nil || h.stroke.Width >= best.Width))) {
									bestOv = ov
									best = h.stroke
								}
							}
						}
						if covered >= span*0.65 {
							hWallOK[rowOff+c] = true
							hWallSt[rowOff+c] = best
						}
					}
				}
				vWallOK := make([]bool, nRows*(nCols+1))
				vWallSt := make([]*ooxgo.SceneStroke, nRows*(nCols+1))
				for cEdge := 0; cEdge <= nCols; cEdge++ {
					segs := vBuckets[cEdge]
					for r := 0; r < nRows; r++ {
						idx := r*(nCols+1) + cEdge
						y0, y1 := ys[r], ys[r+1]
						span := y1 - y0
						if span <= 1e-3 {
							vWallOK[idx] = true
							vWallSt[idx] = sampleStroke
							continue
						}
						covered := 0.0
						var best *ooxgo.SceneStroke
						bestOv := 0.0
						for _, v := range segs {
							ov := min(v.end, y1) - max(v.start, y0)
							if ov > 0 {
								covered += ov
								if v.stroke != nil && (ov > bestOv+1e-3 || (math.Abs(ov-bestOv) <= 1e-3 && (best == nil || v.stroke.Width >= best.Width))) {
									bestOv = ov
									best = v.stroke
								}
							}
						}
						if covered >= span*0.65 {
							vWallOK[idx] = true
							vWallSt[idx] = best
						}
					}
				}
				findHWallStroke := func(rEdge, cStart, cEnd int) (*ooxgo.SceneStroke, bool) {
					if cEnd == cStart+1 {
						idx := rEdge*nCols + cStart
						return hWallSt[idx], hWallOK[idx]
					}
					x0, x1 := xs[cStart], xs[cEnd]
					span := x1 - x0
					if span <= 1e-3 {
						return sampleStroke, true
					}
					covered := 0.0
					var best *ooxgo.SceneStroke
					bestOv := 0.0
					for _, h := range hBuckets[rEdge] {
						ov := min(h.end, x1) - max(h.start, x0)
						if ov > 0 {
							covered += ov
							if h.stroke != nil && (ov > bestOv+1e-3 || (math.Abs(ov-bestOv) <= 1e-3 && (best == nil || h.stroke.Width >= best.Width))) {
								bestOv = ov
								best = h.stroke
							}
						}
					}
					return best, covered >= span*0.65
				}
				findVWallStroke := func(rStart, rEnd, cEdge int) (*ooxgo.SceneStroke, bool) {
					if rEnd == rStart+1 {
						idx := rStart*(nCols+1) + cEdge
						return vWallSt[idx], vWallOK[idx]
					}
					y0, y1 := ys[rStart], ys[rEnd]
					span := y1 - y0
					if span <= 1e-3 {
						return sampleStroke, true
					}
					covered := 0.0
					var best *ooxgo.SceneStroke
					bestOv := 0.0
					for _, v := range vBuckets[cEdge] {
						ov := min(v.end, y1) - max(v.start, y0)
						if ov > 0 {
							covered += ov
							if v.stroke != nil && (ov > bestOv+1e-3 || (math.Abs(ov-bestOv) <= 1e-3 && (best == nil || v.stroke.Width >= best.Width))) {
								bestOv = ov
								best = v.stroke
							}
						}
					}
					return best, covered >= span*0.65
				}
				hasHWall := func(rEdge, c int) bool {
					return hWallOK[rEdge*nCols+c]
				}
				hasVWall := func(r, cEdge int) bool {
					return vWallOK[r*(nCols+1)+cEdge]
				}
				topHits, botHits, leftHits, rightHits, innerVHits := 0, 0, 0, 0, 0
				hasBrokenColGap := false
				for c := 0; c < nCols; c++ {
					tHit := hasHWall(0, c)
					bHit := hasHWall(nRows, c)
					if tHit {
						topHits++
					}
					if bHit {
						botHits++
					}
					if !tHit && !bHit {
						hasBrokenColGap = true
					}
				}
				for r := 0; r < nRows; r++ {
					if hasVWall(r, 0) {
						leftHits++
					}
					if hasVWall(r, nCols) {
						rightHits++
					}
					for c := 1; c < nCols; c++ {
						if hasVWall(r, c) {
							innerVHits++
						}
					}
				}
				isOpenSideTable := topHits >= max(1, nCols/2) && botHits >= max(1, nCols/2) && innerVHits >= max(1, nRows/2) && nCols >= 2
				if hasBrokenColGap || (topHits == 0 && botHits == 0) || (leftHits == 0 && rightHits == 0 && !isOpenSideTable) {
					continue
				}
				inTexts := collectTextsInRect(gfxgo.Rect{Min: gfxgo.Pt(framePt.Min.X-2, framePt.Min.Y-2), Max: gfxgo.Pt(framePt.Max.X+2, framePt.Max.Y+2)}, queryBuf)
				queryBuf = inTexts
				if len(inTexts) == 0 && nRows*nCols <= 4 {
					continue
				}
				cells := make([][]TableCell, nRows)
				covered := make([][]bool, nRows)
				ownerRow := make([][]int, nRows)
				ownerCol := make([][]int, nRows)
				for r := 0; r < nRows; r++ {
					cells[r] = make([]TableCell, nCols)
					covered[r] = make([]bool, nCols)
					ownerRow[r] = make([]int, nCols)
					ownerCol[r] = make([]int, nCols)
				}
				for r := 0; r < nRows; r++ {
					for c := 0; c < nCols; c++ {
						if covered[r][c] {
							cells[r][c] = TableCell{Covered: true}
							continue
						}
						cs := 1
						for c+cs < nCols && !covered[r][c+cs] && !hasVWall(r, c+cs) {
							cs++
						}
						rs := 1
						for r+rs < nRows {
							canExtend := true
							for dc := 0; dc < cs; dc++ {
								if covered[r+rs][c+dc] || hasHWall(r+rs, c+dc) {
									canExtend = false
									break
								}
							}
							if canExtend && cs > 1 {
								for dc := 1; dc < cs; dc++ {
									if hasVWall(r+rs, c+dc) {
										canExtend = false
										break
									}
								}
							}
							if canExtend && c+cs < nCols && !hasVWall(r+rs, c+cs) {
								if !hasHWall(r+rs, c+cs) {
									canExtend = false
								}
							}
							if !canExtend {
								break
							}
							rs++
						}
						for dr := 0; dr < rs; dr++ {
							for dc := 0; dc < cs; dc++ {
								ownerRow[r+dr][c+dc] = r
								ownerCol[r+dr][c+dc] = c
								if dr != 0 || dc != 0 {
									covered[r+dr][c+dc] = true
								}
							}
						}
						var borders TableBorders
						if st, ok := findHWallStroke(r, c, c+cs); ok {
							borders.Top = ooxStrokeToTableBorder(st)
						} else {
							borders.Top = ooxTableBorderNone
						}
						if st, ok := findHWallStroke(r+rs, c, c+cs); ok {
							borders.Bottom = ooxStrokeToTableBorder(st)
						} else {
							borders.Bottom = ooxTableBorderNone
						}
						if st, ok := findVWallStroke(r, r+rs, c); ok {
							borders.Left = ooxStrokeToTableBorder(st)
						} else {
							borders.Left = ooxTableBorderNone
						}
						if st, ok := findVWallStroke(r, r+rs, c+cs); ok {
							borders.Right = ooxStrokeToTableBorder(st)
						} else {
							borders.Right = ooxTableBorderNone
						}
						cells[r][c] = TableCell{RowSpan: rs, ColSpan: cs, Borders: borders}
					}
				}
				cols := make([]TableColumn, nCols)
				for c := 0; c < nCols; c++ {
					cols[c] = TableColumn{Width: max((xs[c+1]-xs[c])*ooxMMPerPt, 1.0)}
				}
				rows := make([]TableRow, nRows)
				for r := 0; r < nRows; r++ {
					rows[r] = TableRow{Height: max((ys[r+1]-ys[r])*ooxMMPerPt, 1.0)}
				}
				cellTexts := make([][][]ooxExtractedText, nRows)
				for r := 0; r < nRows; r++ {
					cellTexts[r] = make([][]ooxExtractedText, nCols)
				}
				locateCell := func(cx, cy, tol float64) (int, int) {
					rHit := -1
					for r := max(0, sort.SearchFloat64s(ys, cy-tol)-1); r < nRows; r++ {
						if cy < ys[r]-tol {
							break
						}
						if cy <= ys[r+1]+tol {
							rHit = r
							break
						}
					}
					if rHit < 0 {
						return -1, -1
					}
					cHit := -1
					for c := max(0, sort.SearchFloat64s(xs, cx-tol)-1); c < nCols; c++ {
						if cx < xs[c]-tol {
							break
						}
						if cx <= xs[c+1]+tol {
							cHit = c
							break
						}
					}
					return rHit, cHit
				}
				var assignTextPiece func(piece ooxExtractedText, depth int) bool
				assignTextPiece = func(piece ooxExtractedText, depth int) bool {
					center := piece.bounds.Center()
					rHit, cHit := locateCell(center.X, center.Y, 2.0)
					if rHit < 0 || cHit < 0 {
						return false
					}
					if depth < 4 && math.Abs(piece.rotation) <= 2.0 {
						cStart := max(1, sort.SearchFloat64s(xs, piece.bounds.Min.X+1.5))
						for cEdge := cStart; cEdge < nCols; cEdge++ {
							xWall := xs[cEdge]
							if piece.bounds.Max.X <= xWall+1.5 {
								break
							}
							if !hasVWall(rHit, cEdge) {
								continue
							}
							if piece.bounds.Min.X < xWall-1.5 {
								if ownerCol[rHit][cEdge-1] != ownerCol[rHit][cEdge] {
									if leftP, rightP, okS := ooxSplitTextAtX(piece, xWall); okS {
										okL := assignTextPiece(leftP, depth+1)
										okR := assignTextPiece(rightP, depth+1)
										return okL || okR
									}
								}
							}
						}
					}
					mr, mc := ownerRow[rHit][cHit], ownerCol[rHit][cHit]
					cellTexts[mr][mc] = append(cellTexts[mr][mc], piece)
					return true
				}
				compUsedTexts := make([]int, 0, len(inTexts))
				for _, ti := range inTexts {
					if assignTextPiece(ep.texts[ti], 0) {
						compUsedTexts = append(compUsedTexts, ti)
					}
				}
				var compUsedPaths []int
				if len(fillsByCY) > 0 {
					fillQueryBuf = fillQueryBuf[:0]
					fLo := sort.Search(len(fillsByCY), func(i int) bool { return fillsByCY[i].cy >= framePt.Min.Y })
					for i := fLo; i < len(fillsByCY); i++ {
						if fillsByCY[i].cy > framePt.Max.Y {
							break
						}
						fi := fillsByCY[i].idx
						pid := fillPathIDs[fi]
						if usedPaths[pid] || !ooxBoxCenterInRect(fillRects[fi], framePt) {
							continue
						}
						fillQueryBuf = append(fillQueryBuf, fi)
					}
					if len(fillQueryBuf) > 1 {
						slices.Sort(fillQueryBuf)
					}
					var compUsedPathSeen map[int]bool
					for _, fi := range fillQueryBuf {
						pid := fillPathIDs[fi]
						if compUsedPathSeen[pid] {
							continue
						}
						fr := fillRects[fi]
						center := fr.Center()
						rHit, cHit := locateCell(center.X, center.Y, 0)
						if rHit < 0 || cHit < 0 {
							continue
						}
						mr, mc := ownerRow[rHit][cHit], ownerCol[rHit][cHit]
						if cells[mr][mc].Background != "" {
							continue
						}
						rs := max(cells[mr][mc].RowSpan, 1)
						cs := max(cells[mr][mc].ColSpan, 1)
						cb := gfxgo.Rect{Min: gfxgo.Pt(xs[mc], ys[mr]), Max: gfxgo.Pt(xs[mc+cs], ys[mr+rs])}
						if ooxBoxCenterInRect(fr, cb) && fr.Width() >= cb.Width()*0.7 && fr.Height() >= cb.Height()*0.7 {
							cells[mr][mc].Background = ooxFormatRGB(fillColors[fi])
							if compUsedPathSeen == nil {
								compUsedPathSeen = make(map[int]bool)
							}
							compUsedPathSeen[pid] = true
							compUsedPaths = append(compUsedPaths, pid)
						}
					}
				}
				fnames := make(map[string]string)
				isHeader, runEmbedKeys, runLinkURIs := ooxPopulateTableCellsContent(cells, cellTexts, xs, ys, fnames)
				if !isHeader && nRows >= 2 {
					headerSepW, bodySepW := 0.0, 0.0
					bodyCnt := 0
					if st, ok := findHWallStroke(1, 0, nCols); ok && st != nil {
						headerSepW = st.Width
					}
					for r := 2; r < nRows; r++ {
						if st, ok := findHWallStroke(r, 0, nCols); ok && st != nil {
							bodySepW += st.Width
							bodyCnt++
						}
					}
					if bodyCnt > 0 && headerSepW >= (bodySepW/float64(bodyCnt))*1.35 && headerSepW >= 1.0 {
						isHeader = true
					}
				}
				if !isHeader && nRows >= 2 && nCols >= 2 {
					allShortHdr := true
					nonEmptyHdr := 0
					hdrKeywordHit := false
					for c := 0; c < nCols; c++ {
						if cells[0][c].Covered {
							continue
						}
						txt := strings.TrimSpace(ooxTableCellPlainText(cells[0][c]))
						if txt == "" {
							continue
						}
						nonEmptyHdr++
						rc := utf8.RuneCountInString(txt)
						if rc > 10 || strings.ContainsAny(txt, "。；！？;!?") {
							allShortHdr = false
							break
						}
						if ooxIsTextOnlyTableHeader(txt) {
							hdrKeywordHit = true
						}
					}
					if allShortHdr && nonEmptyHdr >= 2 && hdrKeywordHit {
						isHeader = true
					}
				}
				if isHeader {
					rows[0].Header = true
				}
				bdrClr := "120 130 150"
				bdrW := 0.25
				if sampleStroke != nil {
					bdrW = max(sampleStroke.Width*ooxMMPerPt, 0.15)
					if sampleStroke.Paint.Kind == ooxgo.ScenePaintSolid {
						bdrClr = ooxFormatRGB(sampleStroke.Paint.Color)
					}
				}
				tbl := Table{
					Columns: cols,
					Rows:    rows,
					Cells:   cells,
					Style:   TableStyle{Border: TableBorder{Style: TableBorderSolid, Width: bdrW, Color: bdrClr}},
				}
				if !tableGridValid(tbl) {
					continue
				}
				if nRows == 1 && nCols <= 2 {
					maxCellChars := 0
					for c := 0; c < nCols; c++ {
						if cnt := utf8.RuneCountInString(ooxTableCellPlainText(cells[0][c])); cnt > maxCellChars {
							maxCellChars = cnt
						}
					}
					if maxCellChars > 80 {
						continue
					}
				}
				var cellImgs map[[2]int][]ooxExtractedImage
				if len(imgsByCY) > 0 {
					imgQueryBuf = imgQueryBuf[:0]
					iLo := sort.Search(len(imgsByCY), func(i int) bool { return imgsByCY[i].cy >= framePt.Min.Y })
					for i := iLo; i < len(imgsByCY); i++ {
						if imgsByCY[i].cy > framePt.Max.Y {
							break
						}
						ii := imgsByCY[i].idx
						if usedImages[ii] {
							continue
						}
						im := ep.images[ii]
						if im.bounds.Width() > framePt.Width()*0.95 || im.bounds.Height() > framePt.Height()*0.95 {
							continue
						}
						if ooxBoxCenterInRect(im.bounds, framePt) {
							imgQueryBuf = append(imgQueryBuf, ii)
						}
					}
					if len(imgQueryBuf) > 1 {
						slices.Sort(imgQueryBuf)
					}
					for _, ii := range imgQueryBuf {
						im := ep.images[ii]
						rHit, cHit := locateCell(im.bounds.Center().X, im.bounds.Center().Y, 1.5)
						if rHit >= 0 && cHit >= 0 {
							mr, mc := ownerRow[rHit][cHit], ownerCol[rHit][cHit]
							rs := max(tbl.Cells[mr][mc].RowSpan, 1)
							cs := max(tbl.Cells[mr][mc].ColSpan, 1)
							if mr+rs < len(ys) && mc+cs < len(xs) {
								cellRect := gfxgo.Rect{Min: gfxgo.Pt(xs[mc], ys[mr]), Max: gfxgo.Pt(xs[mc+cs], ys[mr+rs])}
								if !ooxRectContainsRect(cellRect, im.bounds, 2.5) {
									continue
								}
							}
							if cellImgs == nil {
								cellImgs = make(map[[2]int][]ooxExtractedImage)
							}
							cellImgs[[2]int{mr, mc}] = append(cellImgs[[2]int{mr, mc}], im)
							usedImages[ii] = true
							hasUsedImages = true
						}
					}
				}
				for _, ti := range compUsedTexts {
					usedTexts[ti] = true
					hasUsedTexts = true
				}
				for _, pid := range compUsedPaths {
					usedPaths[pid] = true
					hasUsedPaths = true
				}
				for _, idx := range idxs {
					usedSegIdx[idx] = true
					pathHitCount[segs[idx].pathID]++
				}
				ep.tables = append(ep.tables, ooxExportTable{
					table:        tbl,
					framePt:      framePt,
					fontNames:    fnames,
					runEmbedKeys: runEmbedKeys,
					runLinkURIs:  runLinkURIs,
					cellImages:   cellImgs,
					order:        comp.minOrder,
				})
			}
		}
	}
	var remH []int
	for i, sg := range segs {
		if sg.horiz && !usedSegIdx[i] && sg.end-sg.start >= 80.0 {
			remH = append(remH, i)
		}
	}
	sort.Slice(remH, func(i, j int) bool {
		return segs[remH[i]].pos < segs[remH[j]].pos
	})
	hUsed := make([]bool, len(remH))
	for i := 0; i < len(remH); i++ {
		if hUsed[i] {
			continue
		}
		base := segs[remH[i]]
		grp := []int{i}
		for j := i + 1; j < len(remH); j++ {
			if hUsed[j] {
				continue
			}
			cand := segs[remH[j]]
			if cand.pos-segs[remH[grp[len(grp)-1]]].pos > ep.height*0.65 {
				break
			}
			if math.Abs(cand.start-base.start) <= 14.0 && math.Abs(cand.end-base.end) <= 14.0 && cand.pos-segs[remH[grp[len(grp)-1]]].pos >= 8.0 {
				grp = append(grp, j)
			}
		}
		if len(grp) < 2 {
			continue
		}
		topSeg := segs[remH[grp[0]]]
		botSeg := segs[remH[grp[len(grp)-1]]]
		if botSeg.pos-topSeg.pos < 22.0 {
			continue
		}
		xMin := min(topSeg.start, botSeg.start)
		xMax := max(topSeg.end, botSeg.end)
		framePt := gfxgo.Rect{Min: gfxgo.Pt(xMin, topSeg.pos), Max: gfxgo.Pt(xMax, botSeg.pos)}
		inTexts := collectTextsInRect(gfxgo.Rect{Min: gfxgo.Pt(xMin-4, topSeg.pos-2), Max: gfxgo.Pt(xMax+4, botSeg.pos+2)}, queryBuf)
		queryBuf = inTexts
		inItems := make([]ooxExtractedText, len(inTexts))
		for k, ti := range inTexts {
			inItems[k] = ep.texts[ti]
		}
		vLines := ooxClusterTextLinesSorted(inItems)
		if len(vLines) < 2 {
			continue
		}
		xs, rowSpans, colAssign, okCols := ooxClusterSpanColumns(vLines, 2)
		if !okCols {
			continue
		}
		xs[0] = min(xs[0], xMin)
		xs[len(xs)-1] = max(xs[len(xs)-1], xMax)
		nCols := len(xs) - 1
		useBandRows := len(grp) >= 4
		if useBandRows {
			nonEmptyBands := 0
			for bi := 0; bi < len(grp)-1; bi++ {
				y0, y1 := segs[remH[grp[bi]]].pos, segs[remH[grp[bi+1]]].pos
				for _, ln := range vLines {
					cy := ln.bounds.Center().Y
					if cy >= y0-1.0 && cy <= y1+1.0 {
						nonEmptyBands++
						break
					}
				}
			}
			if nonEmptyBands < len(grp)-2 {
				useBandRows = false
			}
		}
		var ys []float64
		var nRows int
		if useBandRows {
			nRows = len(grp) - 1
			ys = make([]float64, len(grp))
			for bi, gi := range grp {
				ys[bi] = segs[remH[gi]].pos
			}
		} else {
			nRows = len(vLines)
			ys = make([]float64, nRows+1)
			ys[0] = topSeg.pos
			for r := 0; r < nRows-1; r++ {
				mid := 0.5 * (vLines[r].bounds.Max.Y + vLines[r+1].bounds.Min.Y)
				for _, gi := range grp[1 : len(grp)-1] {
					gy := segs[remH[gi]].pos
					if gy >= vLines[r].bounds.Min.Y && gy <= vLines[r+1].bounds.Max.Y {
						mid = gy
						break
					}
				}
				ys[r+1] = mid
			}
			ys[nRows] = botSeg.pos
		}
		cells := make([][]TableCell, nRows)
		cellTexts := make([][][]ooxExtractedText, nRows)
		for r := 0; r < nRows; r++ {
			cells[r] = make([]TableCell, nCols)
			cellTexts[r] = make([][]ooxExtractedText, nCols)
			for c := 0; c < nCols; c++ {
				cells[r][c] = TableCell{
					RowSpan: 1,
					ColSpan: 1,
					Borders: TableBorders{
						Top:    ooxTableBorderNone,
						Right:  ooxTableBorderNone,
						Bottom: ooxTableBorderNone,
						Left:   ooxTableBorderNone,
					},
				}
			}
		}
		topBdr := ooxStrokeToTableBorder(topSeg.stroke)
		botBdr := ooxStrokeToTableBorder(botSeg.stroke)
		for c := 0; c < nCols; c++ {
			cells[0][c].Borders.Top = topBdr
			cells[nRows-1][c].Borders.Bottom = botBdr
		}
		headerRowIdx := -1
		if useBandRows {
			for bi := 1; bi < len(grp)-1; bi++ {
				midBdr := ooxStrokeToTableBorder(segs[remH[grp[bi]]].stroke)
				for c := 0; c < nCols; c++ {
					cells[bi-1][c].Borders.Bottom = midBdr
					cells[bi][c].Borders.Top = midBdr
				}
				if bi == 1 {
					headerRowIdx = 0
				}
			}
			for li, ln := range vLines {
				cy := ln.bounds.Center().Y
				rBand := 0
				for r := 0; r < nRows; r++ {
					if cy >= ys[r]-1.5 && cy <= ys[r+1]+1.5 {
						rBand = r
						break
					}
				}
				for si, sp := range rowSpans[li] {
					c := colAssign[li][si]
					cellTexts[rBand][c] = append(cellTexts[rBand][c], sp.items...)
				}
			}
		} else {
			for _, gi := range grp[1 : len(grp)-1] {
				midSeg := segs[remH[gi]]
				midBdr := ooxStrokeToTableBorder(midSeg.stroke)
				bestEdge := -1
				bestDist := 12.0
				for r := 1; r < nRows; r++ {
					if d := math.Abs(ys[r] - midSeg.pos); d < bestDist {
						bestDist = d
						bestEdge = r
					}
				}
				if bestEdge > 0 {
					for c := 0; c < nCols; c++ {
						cells[bestEdge-1][c].Borders.Bottom = midBdr
						cells[bestEdge][c].Borders.Top = midBdr
					}
					if bestEdge == 1 {
						headerRowIdx = 0
					}
				}
			}
			for r := 0; r < nRows; r++ {
				for si, sp := range rowSpans[r] {
					c := colAssign[r][si]
					cellTexts[r][c] = append(cellTexts[r][c], sp.items...)
				}
			}
		}
		fnames := make(map[string]string)
		hasHeaderFeat, runEmbedKeys, runLinkURIs := ooxPopulateTableCellsContent(cells, cellTexts, xs, ys, fnames)
		for r := 0; r < nRows; r++ {
			for c := 0; c < nCols; c++ {
				if cells[r][c].Covered || len(cellTexts[r][c]) == 0 {
					continue
				}
				txMaxX := math.Inf(-1)
				for _, tx := range cellTexts[r][c] {
					txMaxX = max(txMaxX, tx.bounds.Max.X)
				}
				cs := 1
				for c+cs < nCols && len(cellTexts[r][c+cs]) == 0 && !cells[r][c+cs].Covered && txMaxX > xs[c+cs]+4.0 {
					cs++
				}
				if cs > 1 {
					cells[r][c].ColSpan = cs
					for dc := 1; dc < cs; dc++ {
						cells[r][c+dc] = TableCell{Covered: true}
					}
					c += cs - 1
				}
			}
		}
		cols := make([]TableColumn, nCols)
		for c := 0; c < nCols; c++ {
			cols[c] = TableColumn{Width: max((xs[c+1]-xs[c])*ooxMMPerPt, 1.0)}
		}
		rows := make([]TableRow, nRows)
		for r := 0; r < nRows; r++ {
			rows[r] = TableRow{Height: max((ys[r+1]-ys[r])*ooxMMPerPt, 1.0), Header: r == 0 && (headerRowIdx == 0 || hasHeaderFeat)}
		}
		tbl := Table{
			Columns: cols,
			Rows:    rows,
			Cells:   cells,
			Style:   TableStyle{Border: TableBorder{Style: TableBorderNone}},
		}
		if !tableGridValid(tbl) {
			continue
		}
		minOrd := ep.paths[topSeg.pathID].order
		for _, gi := range grp {
			hUsed[gi] = true
			sgIdx := remH[gi]
			usedSegIdx[sgIdx] = true
			pathHitCount[segs[sgIdx].pathID]++
			if ord := ep.paths[segs[sgIdx].pathID].order; ord < minOrd {
				minOrd = ord
			}
		}
		for _, ti := range inTexts {
			usedTexts[ti] = true
			hasUsedTexts = true
		}
		ep.tables = append(ep.tables, ooxExportTable{
			table:        tbl,
			framePt:      framePt,
			fontNames:    fnames,
			runEmbedKeys: runEmbedKeys,
			runLinkURIs:  runLinkURIs,
			order:        minOrd,
		})
	}
	if len(fillRects) >= 3 {
		type zebraBand struct {
			idx   int
			rect  gfxgo.Rect
			color gfxgo.Color
			pid   int
		}
		var bands []zebraBand
		for fi, fr := range fillRects {
			pid := fillPathIDs[fi]
			if usedPaths[pid] {
				continue
			}
			if fr.Width() >= 100.0 && fr.Height() >= 8.0 && fr.Height() <= 48.0 {
				bands = append(bands, zebraBand{idx: fi, rect: fr, color: fillColors[fi], pid: pid})
			}
		}
		sort.SliceStable(bands, func(i, j int) bool { return bands[i].rect.Min.Y < bands[j].rect.Min.Y })
		zUsed := make([]bool, len(bands))
		for i := 0; i < len(bands); i++ {
			if zUsed[i] {
				continue
			}
			base := bands[i]
			grp := []int{i}
			for j := i + 1; j < len(bands); j++ {
				if zUsed[j] {
					continue
				}
				cand := bands[j]
				prev := bands[grp[len(grp)-1]]
				if math.Abs(cand.rect.Min.X-base.rect.Min.X) <= 10.0 && math.Abs(cand.rect.Max.X-base.rect.Max.X) <= 10.0 && cand.rect.Min.Y-prev.rect.Max.Y <= max(base.rect.Height()*2.2, 32.0) && cand.rect.Min.Y >= prev.rect.Min.Y+4.0 {
					grp = append(grp, j)
				}
			}
			if len(grp) < 3 {
				continue
			}
			frameZ := bands[grp[0]].rect
			for _, gi := range grp[1:] {
				frameZ = frameZ.Union(bands[gi].rect)
			}
			inIdx := collectTextsInRect(gfxgo.Rect{Min: gfxgo.Pt(frameZ.Min.X-4, frameZ.Min.Y-2), Max: gfxgo.Pt(frameZ.Max.X+4, frameZ.Max.Y+2)}, queryBuf)
			queryBuf = inIdx
			inItems := make([]ooxExtractedText, len(inIdx))
			for k, ti := range inIdx {
				inItems[k] = ep.texts[ti]
			}
			vLines := ooxClusterTextLinesSorted(inItems)
			if len(vLines) < 3 {
				continue
			}
			xs, rowSpans, colAssign, okCols := ooxClusterSpanColumns(vLines, 2)
			if !okCols {
				continue
			}
			xs[0] = min(xs[0], frameZ.Min.X)
			xs[len(xs)-1] = max(xs[len(xs)-1], frameZ.Max.X)
			nCols := len(xs) - 1
			nRows := len(vLines)
			ys := make([]float64, nRows+1)
			ys[0] = min(frameZ.Min.Y, vLines[0].bounds.Min.Y)
			for r := 0; r < nRows-1; r++ {
				ys[r+1] = 0.5 * (vLines[r].bounds.Max.Y + vLines[r+1].bounds.Min.Y)
			}
			ys[nRows] = max(frameZ.Max.Y, vLines[nRows-1].bounds.Max.Y)
			cells := make([][]TableCell, nRows)
			cellTexts := make([][][]ooxExtractedText, nRows)
			for r := range nRows {
				cells[r] = make([]TableCell, nCols)
				cellTexts[r] = make([][]ooxExtractedText, nCols)
				rowBg := ""
				midY := 0.5 * (ys[r] + ys[r+1])
				for _, gi := range grp {
					b := bands[gi]
					if midY >= b.rect.Min.Y-1.5 && midY <= b.rect.Max.Y+1.5 {
						rowBg = ooxFormatRGB(b.color)
						break
					}
				}
				for c := range nCols {
					cells[r][c] = TableCell{RowSpan: 1, ColSpan: 1, Background: rowBg, Borders: TableBorders{Top: ooxTableBorderNone, Right: ooxTableBorderNone, Bottom: ooxTableBorderNone, Left: ooxTableBorderNone}}
				}
				for si, sp := range rowSpans[r] {
					c := colAssign[r][si]
					cellTexts[r][c] = append(cellTexts[r][c], sp.items...)
				}
			}
			fnames := make(map[string]string)
			hasHeaderFeat, runEmbedKeys, runLinkURIs := ooxPopulateTableCellsContent(cells, cellTexts, xs, ys, fnames)
			cols := make([]TableColumn, nCols)
			for c := range nCols {
				cols[c] = TableColumn{Width: max((xs[c+1]-xs[c])*ooxMMPerPt, 1.0)}
			}
			rows := make([]TableRow, nRows)
			for r := range nRows {
				rows[r] = TableRow{Height: max((ys[r+1]-ys[r])*ooxMMPerPt, 1.0), Header: r == 0 && hasHeaderFeat}
			}
			tbl := Table{Columns: cols, Rows: rows, Cells: cells, Style: TableStyle{Border: TableBorder{Style: TableBorderNone}}}
			if !tableGridValid(tbl) {
				continue
			}
			minOrd := ep.paths[bands[grp[0]].pid].order
			for _, gi := range grp {
				zUsed[gi] = true
				usedPaths[bands[gi].pid] = true
				hasUsedPaths = true
			}
			for _, ti := range inIdx {
				usedTexts[ti] = true
				hasUsedTexts = true
			}
			ep.tables = append(ep.tables, ooxExportTable{table: tbl, framePt: frameZ, fontNames: fnames, runEmbedKeys: runEmbedKeys, runLinkURIs: runLinkURIs, order: minOrd})
		}
	}
	var remTexts []ooxExtractedText
	if !hasUsedTexts {
		remTexts = ep.texts
	} else {
		remCount := 0
		for ti := range ep.texts {
			if !usedTexts[ti] {
				remCount++
			}
		}
		if remCount > 0 {
			remTexts = make([]ooxExtractedText, 0, remCount)
			for ti, txt := range ep.texts {
				if !usedTexts[ti] {
					remTexts = append(remTexts, txt)
				}
			}
		}
	}
	var remTextIdx map[int]int
	var remLines []ooxVisualLine
	if !hasUsedTexts {
		remLines = ooxPageVisualLines(ep)
	} else {
		kept := remTexts[:0]
		for i := range remTexts {
			if strings.TrimSpace(remTexts[i].text) != "" {
				kept = append(kept, remTexts[i])
			}
		}
		remLines = ooxClusterTextLinesInPlace(kept)
	}
	wirelessConsumed := false
	for sIdx := 0; sIdx < len(remLines); {
		eIdx := sIdx + 1
		for eIdx < len(remLines) {
			prev := remLines[eIdx-1]
			cur := remLines[eIdx]
			lineH := max(prev.bounds.Height(), prev.fontSize)
			if cur.bounds.Min.Y-prev.bounds.Max.Y > max(lineH*2.2, 24.0) {
				break
			}
			eIdx++
		}
		segLines := remLines[sIdx:eIdx]
		sIdx = eIdx
		if len(segLines) < 3 {
			continue
		}
		xs, rowSpans, colAssign, okCols := ooxClusterSpanColumns(segLines, 3)
		if !okCols {
			continue
		}
		nCols := len(xs) - 1
		nRows := len(segLines)
		longTextCols := 0
		numCells := 0
		filledCells := 0
		colChars := make([]int, nCols)
		colCnt := make([]int, nCols)
		for r := 0; r < nRows; r++ {
			for si, sp := range rowSpans[r] {
				c := colAssign[r][si]
				colChars[c] += utf8.RuneCountInString(sp.text)
				colCnt[c]++
				filledCells++
				if _, _, okN := ooxParseNumericString(sp.text); okN {
					numCells++
				}
			}
		}
		for c := 0; c < nCols; c++ {
			if colCnt[c] > 0 && colChars[c]/colCnt[c] >= 18 {
				longTextCols++
			}
		}
		if longTextCols >= 2 && numCells == 0 {
			continue
		}
		if float64(filledCells) < float64(nRows*nCols)*0.55 {
			continue
		}
		ys := make([]float64, nRows+1)
		ys[0] = segLines[0].bounds.Min.Y
		for r := 0; r < nRows-1; r++ {
			ys[r+1] = 0.5 * (segLines[r].bounds.Max.Y + segLines[r+1].bounds.Min.Y)
		}
		ys[nRows] = segLines[nRows-1].bounds.Max.Y
		cells := make([][]TableCell, nRows)
		cellTexts := make([][][]ooxExtractedText, nRows)
		for r := 0; r < nRows; r++ {
			cells[r] = make([]TableCell, nCols)
			cellTexts[r] = make([][]ooxExtractedText, nCols)
			for c := 0; c < nCols; c++ {
				cells[r][c] = TableCell{
					RowSpan: 1,
					ColSpan: 1,
					Borders: TableBorders{
						Top:    ooxTableBorderNone,
						Right:  ooxTableBorderNone,
						Bottom: ooxTableBorderNone,
						Left:   ooxTableBorderNone,
					},
				}
			}
			for si, sp := range rowSpans[r] {
				c := colAssign[r][si]
				cellTexts[r][c] = append(cellTexts[r][c], sp.items...)
			}
		}
		fnames := make(map[string]string)
		hasHeaderFeat, runEmbedKeys, runLinkURIs := ooxPopulateTableCellsContent(cells, cellTexts, xs, ys, fnames)
		for r := 0; r < nRows; r++ {
			for c := 0; c < nCols; c++ {
				if cells[r][c].Covered || len(cellTexts[r][c]) == 0 {
					continue
				}
				txMaxX := math.Inf(-1)
				for _, tx := range cellTexts[r][c] {
					txMaxX = max(txMaxX, tx.bounds.Max.X)
				}
				cs := 1
				for c+cs < nCols && len(cellTexts[r][c+cs]) == 0 && !cells[r][c+cs].Covered && txMaxX > xs[c+cs]+4.0 {
					cs++
				}
				if cs > 1 {
					cells[r][c].ColSpan = cs
					for dc := 1; dc < cs; dc++ {
						cells[r][c+dc] = TableCell{Covered: true}
					}
					c += cs - 1
				}
			}
		}
		cols := make([]TableColumn, nCols)
		for c := 0; c < nCols; c++ {
			cols[c] = TableColumn{Width: max((xs[c+1]-xs[c])*ooxMMPerPt, 1.0)}
		}
		rows := make([]TableRow, nRows)
		for r := 0; r < nRows; r++ {
			rows[r] = TableRow{Height: max((ys[r+1]-ys[r])*ooxMMPerPt, 1.0), Header: r == 0 && hasHeaderFeat}
		}
		tbl := Table{
			Columns: cols,
			Rows:    rows,
			Cells:   cells,
			Style:   TableStyle{Border: TableBorder{Style: TableBorderNone}},
		}
		if !tableGridValid(tbl) {
			continue
		}
		if remTextIdx == nil {
			remTextIdx = make(map[int]int, len(remTexts))
			for ti, txt := range ep.texts {
				if !usedTexts[ti] {
					remTextIdx[txt.order] = ti
				}
			}
		}
		minOrd := segLines[0].minOrder
		for _, ln := range segLines {
			if ln.minOrder < minOrd {
				minOrd = ln.minOrder
			}
			for _, it := range ln.items {
				if ti, ok := remTextIdx[it.order]; ok {
					usedTexts[ti] = true
					hasUsedTexts = true
					wirelessConsumed = true
				}
			}
		}
		ep.tables = append(ep.tables, ooxExportTable{
			table:        tbl,
			framePt:      gfxgo.Rect{Min: gfxgo.Pt(xs[0], ys[0]), Max: gfxgo.Pt(xs[nCols], ys[nRows])},
			fontNames:    fnames,
			runEmbedKeys: runEmbedKeys,
			runLinkURIs:  runLinkURIs,
			order:        minOrd,
		})
	}
	for pid, hits := range pathHitCount {
		total := pathSubTotal[pid]
		if total <= 0 || float64(hits) >= float64(total)*0.8 {
			usedPaths[pid] = true
			hasUsedPaths = true
		}
	}
	if hasUsedPaths {
		kept := ep.paths[:0]
		for i, p := range ep.paths {
			if !usedPaths[i] {
				kept = append(kept, p)
			}
		}
		ep.paths = kept
	}
	if hasUsedTexts {
		kept := ep.texts[:0]
		for i, t := range ep.texts {
			if !usedTexts[i] {
				kept = append(kept, t)
			}
		}
		ep.texts = kept
	}
	if hasUsedImages {
		kept := ep.images[:0]
		for i, im := range ep.images {
			if !usedImages[i] {
				kept = append(kept, im)
			}
		}
		ep.images = kept
	}
	sort.SliceStable(ep.tables, func(i, j int) bool {
		if math.Abs(ep.tables[i].framePt.Min.Y-ep.tables[j].framePt.Min.Y) > 1.0 {
			return ep.tables[i].framePt.Min.Y < ep.tables[j].framePt.Min.Y
		}
		return ep.tables[i].order < ep.tables[j].order
	})
	decorChanged := ooxAbsorbTextDecorations(ep)
	if !wirelessConsumed && !decorChanged {
		ep.visualLines = remLines
		ep.linesReady = true
	} else {
		ep.visualLines = nil
		ep.linesReady = false
	}
}

// ooxPageVisualLines 返回并缓存单页已聚类的视觉文本行，避免多阶段重复执行行聚类
// 入参: ep 页面提取结果
// 返回: []ooxVisualLine 页面视觉行切片
func ooxPageVisualLines(ep *ooxExtractedPage) []ooxVisualLine {
	if ep == nil {
		return nil
	}
	if !ep.linesReady {
		ep.visualLines = ooxClusterTextLinesSorted(ep.texts)
		ep.linesReady = true
	}
	return ep.visualLines
}

// ooxDetectContinuedTables 识别相邻及跨3页以上连续同构表格，剥离续表标题行并完成多行重复表头比对去重
// 入参: pages 已完成单页表格提取的全部页面切片
func ooxDetectContinuedTables(pages []*ooxExtractedPage) {
	if len(pages) < 2 {
		return
	}
	tableRowTextKey := func(tbl Table, r int) string {
		if r < 0 || r >= len(tbl.Cells) {
			return ""
		}
		var sb strings.Builder
		for _, cell := range tbl.Cells[r] {
			if cell.Covered {
				continue
			}
			sb.WriteString(ooxNormalizeHeadingKey(ooxTableCellPlainText(cell)))
			sb.WriteByte('|')
		}
		return sb.String()
	}
	rootTable := make([]*ooxExportTable, len(pages))
	for pi := 0; pi < len(pages); pi++ {
		if pages[pi] != nil && len(pages[pi].tables) > 0 {
			rootTable[pi] = &pages[pi].tables[len(pages[pi].tables)-1]
		}
	}
	for pi := 1; pi < len(pages); pi++ {
		prev := pages[pi-1]
		cur := pages[pi]
		if prev == nil || cur == nil || len(prev.tables) == 0 || len(cur.tables) == 0 {
			continue
		}
		prevT := &prev.tables[len(prev.tables)-1]
		curT := &cur.tables[0]
		nCols := len(prevT.table.Columns)
		if nCols < 2 || nCols != len(curT.table.Columns) {
			continue
		}
		if prevT.framePt.Max.Y < prev.height*0.42 || curT.framePt.Min.Y > cur.height*0.42 {
			continue
		}
		prevLines := ooxPageVisualLines(prev)
		blockedPrevLines := 0
		for _, ln := range prevLines {
			if ln.bounds.Min.Y > prevT.framePt.Max.Y+4.0 && ln.bounds.Max.Y < prev.height*0.88 {
				blockedPrevLines++
			}
		}
		curLines := ooxPageVisualLines(cur)
		blockedCurLines := 0
		var contCapLineIdx []int
		for li, ln := range curLines {
			if ln.bounds.Max.Y < curT.framePt.Min.Y-2.0 {
				if ooxIsContinuedTableCaption(ln.text) {
					contCapLineIdx = append(contCapLineIdx, li)
					continue
				}
				if ln.bounds.Min.Y > cur.height*0.085 {
					blockedCurLines++
				}
			}
		}
		if blockedPrevLines > 0 || blockedCurLines > 1 || (blockedCurLines > 0 && len(contCapLineIdx) == 0) {
			continue
		}
		if math.Abs(prevT.framePt.Min.X-curT.framePt.Min.X) > 18.0 || math.Abs(prevT.framePt.Width()-curT.framePt.Width()) > 22.0 {
			continue
		}
		colsMatch := true
		for c := 0; c < nCols; c++ {
			w1 := prevT.table.Columns[c].Width * ooxPtPerMM
			w2 := curT.table.Columns[c].Width * ooxPtPerMM
			if math.Abs(w1-w2) > max(max(w1, w2)*0.18, 12.0) {
				colsMatch = false
				break
			}
		}
		if !colsMatch {
			continue
		}
		curT.continuedFromPrev = true
		srcRoot := prevT
		if len(prev.tables) == 1 && prevT.continuedFromPrev && rootTable[pi-1] != nil {
			srcRoot = rootTable[pi-1]
		}
		if len(cur.tables) == 1 {
			rootTable[pi] = srcRoot
		}
		if len(contCapLineIdx) > 0 {
			dropOrd := make(map[int]bool)
			dropLine := make([]bool, len(curLines))
			for _, li := range contCapLineIdx {
				dropLine[li] = true
				for _, it := range curLines[li].items {
					dropOrd[it.order] = true
				}
			}
			kept := cur.texts[:0]
			for _, tx := range cur.texts {
				if !dropOrd[tx.order] {
					kept = append(kept, tx)
				}
			}
			cur.texts = kept
			keptLines := curLines[:0]
			for li, ln := range curLines {
				if !dropLine[li] {
					keptLines = append(keptLines, ln)
				}
			}
			cur.visualLines = keptLines
		}
		maxCheck := min(4, min(len(srcRoot.table.Rows), len(curT.table.Rows)-1))
		repRows := 0
		for r := 0; r < maxCheck; r++ {
			kPrev := tableRowTextKey(srcRoot.table, r)
			kCur := tableRowTextKey(curT.table, r)
			if kPrev != "" && kPrev == kCur {
				repRows++
			} else {
				break
			}
		}
		curT.repeatedHeaderRows = repRows
		if repRows > 0 {
			for hr := 0; hr < repRows && hr < len(srcRoot.table.Rows); hr++ {
				srcRoot.table.Rows[hr].Header = true
			}
		} else if len(curT.table.Rows) > 0 {
			curT.table.Rows[0].Header = false
		}
	}
}

// ooxBoxCenterInRect 判断矩形中心点是否落在目标矩形内
// 入参: box 待检矩形, target 目标区域
// 返回: bool 是否命中
func ooxBoxCenterInRect(box, target gfxgo.Rect) bool {
	c := box.Center()
	return c.X >= target.Min.X && c.X <= target.Max.X && c.Y >= target.Min.Y && c.Y <= target.Max.Y
}

// ooxRectContainsRect 判断外矩形在容差内是否包含内矩形
// 入参: outer 外矩形, inner 内矩形, tol 容差pt
// 返回: bool 是否包含
func ooxRectContainsRect(outer, inner gfxgo.Rect, tol float64) bool {
	if outer.Empty() || inner.Empty() {
		return false
	}
	return inner.Min.X >= outer.Min.X-tol && inner.Min.Y >= outer.Min.Y-tol && inner.Max.X <= outer.Max.X+tol && inner.Max.Y <= outer.Max.Y+tol
}

// ooxSplitTextColumns 严格检测真实双栏或多栏正文布局，排除封面、目次、短居中标题与跨缝长行穿插
// 入参: items 页面文本对象切片, pageW 页面宽pt
// 返回: [][]ooxExtractedText 按阅读顺序排好的分组（跨栏顶部、各栏由左到右、跨栏底部）, int 栏数, float64 栏间距pt
func ooxSplitTextColumns(items []ooxExtractedText, pageW float64) ([][]ooxExtractedText, int, float64) {
	if len(items) < 6 || !finite(pageW) || pageW <= 120 {
		return [][]ooxExtractedText{items}, 1, 0
	}
	padLim := max(pageW*0.1, 36.0)
	loLim := -padLim
	hiLim := pageW + padLim
	minX, maxX := hiLim, loLim
	hasValid := false
	for _, it := range items {
		if strings.TrimSpace(it.text) == "" {
			continue
		}
		if !finite(it.bounds.Min.X) || !finite(it.bounds.Max.X) || !finite(it.bounds.Min.Y) || !finite(it.bounds.Max.Y) || it.bounds.Max.X < it.bounds.Min.X {
			continue
		}
		if it.bounds.Max.X <= loLim || it.bounds.Min.X >= hiLim {
			continue
		}
		x0 := max(it.bounds.Min.X, loLim)
		x1 := min(it.bounds.Max.X, hiLim)
		if x0 < minX {
			minX = x0
		}
		if x1 > maxX {
			maxX = x1
		}
		hasValid = true
	}
	if !hasValid {
		return [][]ooxExtractedText{items}, 1, 0
	}
	spanW := maxX - minX
	if !finite(spanW) || spanW < 150 {
		return [][]ooxExtractedText{items}, 1, 0
	}
	narrowItems := make([]ooxExtractedText, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.text) == "" {
			continue
		}
		if !finite(it.bounds.Min.X) || !finite(it.bounds.Max.X) || !finite(it.bounds.Min.Y) || !finite(it.bounds.Max.Y) || it.bounds.Max.X < it.bounds.Min.X {
			continue
		}
		if it.bounds.Max.X <= minX || it.bounds.Min.X >= maxX {
			continue
		}
		w := min(it.bounds.Max.X, maxX) - max(it.bounds.Min.X, minX)
		if w >= 0 && w < spanW*0.72 {
			narrowItems = append(narrowItems, it)
		}
	}
	if len(narrowItems) < 6 {
		return [][]ooxExtractedText{items}, 1, 0
	}
	step := max(2.0, spanW/float64(ooxMaxColumnBins))
	bins := min(int(math.Ceil(spanW/step)), ooxMaxColumnBins)
	if bins < 20 {
		return [][]ooxExtractedText{items}, 1, 0
	}
	occ := make([]int, bins)
	for _, it := range narrowItems {
		cx0 := min(max(it.bounds.Min.X, minX), maxX)
		cx1 := min(max(it.bounds.Max.X, minX), maxX)
		b0 := min(max(0, int(math.Floor((cx0-minX)/step))), bins-1)
		b1 := min(max(0, int(math.Ceil((cx1-minX)/step))), bins-1)
		for b := b0; b <= b1; b++ {
			occ[b]++
		}
	}
	type gapSpan struct {
		x0, x1 float64
	}
	var gaps []gapSpan
	start := -1
	for b := 0; b < bins; b++ {
		if occ[b] == 0 {
			if start < 0 {
				start = b
			}
		} else if start >= 0 {
			gx0 := minX + float64(start)*step
			gx1 := minX + float64(b)*step
			minSide := max(spanW*0.12, 36.0)
			if gx1-gx0 >= 14.0 && gx0 > minX+minSide && gx1 < maxX-minSide {
				gaps = append(gaps, gapSpan{x0: gx0, x1: gx1})
			}
			start = -1
		}
	}
	if len(gaps) == 0 || len(gaps) > 2 {
		return [][]ooxExtractedText{items}, 1, 0
	}
	cuts := make([]float64, len(gaps))
	avgGutter := 0.0
	for i, g := range gaps {
		cuts[i] = 0.5 * (g.x0 + g.x1)
		avgGutter += g.x1 - g.x0
	}
	avgGutter /= float64(len(gaps))
	nCols := len(cuts) + 1
	cols := make([][]ooxExtractedText, nCols)
	var spanning []ooxExtractedText
	colMinY := math.Inf(1)
	colMaxY := math.Inf(-1)
	for _, it := range items {
		if strings.TrimSpace(it.text) == "" {
			continue
		}
		crosses := false
		for _, cut := range cuts {
			if it.bounds.Min.X < cut-2.0 && it.bounds.Max.X > cut+2.0 {
				crosses = true
				break
			}
		}
		if crosses {
			spanning = append(spanning, it)
			continue
		}
		cx := it.bounds.Center().X
		colIdx := 0
		for colIdx < len(cuts) && cx > cuts[colIdx] {
			colIdx++
		}
		cols[colIdx] = append(cols[colIdx], it)
		if it.bounds.Min.Y < colMinY {
			colMinY = it.bounds.Min.Y
		}
		if it.bounds.Max.Y > colMaxY {
			colMaxY = it.bounds.Max.Y
		}
	}
	colYRange := make([][2]float64, nCols)
	validCols := 0
	for ci, col := range cols {
		lines := ooxClusterTextLinesSorted(col)
		if len(lines) < 3 {
			continue
		}
		longLines := 0
		cMinY, cMaxY := math.Inf(1), math.Inf(-1)
		for _, ln := range lines {
			cMinY = min(cMinY, ln.bounds.Min.Y)
			cMaxY = max(cMaxY, ln.bounds.Max.Y)
			if utf8.RuneCountInString(strings.TrimSpace(ln.text)) >= 4 {
				longLines++
			}
		}
		if longLines*2 >= len(lines) && cMaxY-cMinY >= 24.0 {
			colYRange[ci] = [2]float64{cMinY, cMaxY}
			validCols++
		}
	}
	if validCols < 2 {
		return [][]ooxExtractedText{items}, 1, 0
	}
	ovMinY := math.Inf(-1)
	ovMaxY := math.Inf(1)
	unionMinY := math.Inf(1)
	unionMaxY := math.Inf(-1)
	for ci := 0; ci < nCols; ci++ {
		if colYRange[ci][1] <= colYRange[ci][0] {
			continue
		}
		ovMinY = max(ovMinY, colYRange[ci][0])
		ovMaxY = min(ovMaxY, colYRange[ci][1])
		unionMinY = min(unionMinY, colYRange[ci][0])
		unionMaxY = max(unionMaxY, colYRange[ci][1])
	}
	if ovMaxY <= ovMinY || unionMaxY <= unionMinY || (ovMaxY-ovMinY)/(unionMaxY-unionMinY) < 0.45 {
		return [][]ooxExtractedText{items}, 1, 0
	}
	var topSpan, botSpan []ooxExtractedText
	for _, it := range spanning {
		cy := it.bounds.Center().Y
		if cy <= colMinY+12.0 {
			topSpan = append(topSpan, it)
		} else if cy >= colMaxY-12.0 {
			botSpan = append(botSpan, it)
		} else {
			return [][]ooxExtractedText{items}, 1, 0
		}
	}
	var groups [][]ooxExtractedText
	if len(topSpan) > 0 {
		groups = append(groups, topSpan)
	}
	for _, col := range cols {
		if len(col) > 0 {
			groups = append(groups, col)
		}
	}
	if len(botSpan) > 0 {
		groups = append(groups, botSpan)
	}
	return groups, nCols, avgGutter
}

// ooxClusterTextLinesSorted 对已完成阴影去重的文本对象执行单切片视觉行聚类，避免逐行切片扩容与重复去重
// 入参: items 已去重的页面文本对象切片
// 返回: []ooxVisualLine 有序视觉行列表
func ooxClusterTextLinesSorted(items []ooxExtractedText) []ooxVisualLine {
	if len(items) == 0 {
		return nil
	}
	sorted := make([]ooxExtractedText, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.text) == "" {
			continue
		}
		sorted = append(sorted, it)
	}
	return ooxClusterTextLinesInPlace(sorted)
}

// ooxClusterTextLinesInPlace 对调用方独占且已过滤空白的文本切片原地排序切分为视觉行，零二次大结构体拷贝
// 入参: sorted 已过滤空白且调用方独占的文本切片
// 返回: []ooxVisualLine 有序视觉行列表
func ooxClusterTextLinesInPlace(sorted []ooxExtractedText) []ooxVisualLine {
	if len(sorted) == 0 {
		return nil
	}
	slices.SortStableFunc(sorted, func(a, b ooxExtractedText) int {
		yi := a.bounds.Center().Y
		yj := b.bounds.Center().Y
		if yi != yj {
			return cmp.Compare(yi, yj)
		}
		return cmp.Compare(a.bounds.Min.X, b.bounds.Min.X)
	})
	type lineSpan struct {
		start    int
		end      int
		bounds   gfxgo.Rect
		fontSize float64
		rot      float64
	}
	spans := make([]lineSpan, 0, min(len(sorted), 64))
	for i := range sorted {
		it := &sorted[i]
		cy := it.bounds.Center().Y
		if len(spans) > 0 {
			last := &spans[len(spans)-1]
			tol := max(min(last.fontSize, it.fontSize)*0.55, 4.0)
			if math.Abs(cy-last.bounds.Center().Y) <= tol && math.Abs(it.rotation-last.rot) <= 2.0 {
				last.end = i + 1
				last.bounds = last.bounds.Union(it.bounds)
				continue
			}
		}
		spans = append(spans, lineSpan{
			start:    i,
			end:      i + 1,
			bounds:   it.bounds,
			fontSize: it.fontSize,
			rot:      it.rotation,
		})
	}
	lines := make([]ooxVisualLine, len(spans))
	var sb strings.Builder
	for i, sp := range spans {
		row := sorted[sp.start:sp.end:sp.end]
		if len(row) > 1 {
			slices.SortStableFunc(row, func(a, b ooxExtractedText) int {
				return cmp.Compare(a.bounds.Min.X, b.bounds.Min.X)
			})
		}
		sb.Reset()
		totalChars := 0
		weightedSize := 0.0
		weightedBaseY := 0.0
		boldChars := 0
		minOrd := row[0].order
		maxOrd := row[0].order
		for k := range row {
			it := &row[k]
			if it.order < minOrd {
				minOrd = it.order
			}
			if it.order > maxOrd {
				maxOrd = it.order
			}
			if k > 0 {
				gap := it.bounds.Min.X - row[k-1].bounds.Max.X
				minFS := max(min(it.fontSize, row[k-1].fontSize), 4.0)
				if gap > max(minFS*0.20, 1.4) && !strings.HasSuffix(sb.String(), " ") && !strings.HasPrefix(it.text, " ") {
					lr, _ := utf8.DecodeLastRuneInString(sb.String())
					fr, _ := utf8.DecodeRuneInString(it.text)
					if !ooxShouldSuppressAutoSpace(lr, fr, gap/minFS, row[k-1].text, it.text) {
						sb.WriteByte(' ')
					}
				}
			}
			sb.WriteString(it.text)
			n := utf8.RuneCountInString(strings.TrimSpace(it.text))
			if n <= 0 {
				n = 1
			}
			totalChars += n
			weightedSize += it.fontSize * float64(n)
			by := it.baselineY
			if by == 0 {
				by = it.bounds.Min.Y + it.bounds.Height()*0.80
			}
			weightedBaseY += by * float64(n)
			if it.bold {
				boldChars += n
			}
		}
		ln := &lines[i]
		ln.bounds = sp.bounds
		ln.items = row
		ln.text = strings.TrimSpace(sb.String())
		ln.minOrder = minOrd
		ln.maxOrder = maxOrd
		ln.fontSize = sp.fontSize
		if totalChars > 0 {
			ln.fontSize = weightedSize / float64(totalChars)
			ln.baselineY = weightedBaseY / float64(totalChars)
			ln.boldRatio = float64(boldChars) / float64(totalChars)
		}
	}
	return lines
}

// ooxNormalizeHFPattern 将页眉页脚文本中的阿拉伯数字或独立罗马数字折叠为占位符用于多页重复识别
// 入参: s 原始视觉行文本
// 返回: string 规范化模式串, bool 是否包含页码候选数字
func ooxNormalizeHFPattern(s string) (string, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", false
	}
	if _, _, okR := ooxParseRomanNumeral(trimmed); okR {
		return "{R}", true
	}
	var sb strings.Builder
	hasNum := false
	inNum := false
	for _, r := range trimmed {
		if r >= '0' && r <= '9' {
			if !inNum {
				sb.WriteString("{N}")
				inNum = true
				hasNum = true
			}
			continue
		}
		inNum = false
		if !unicode.IsSpace(r) {
			sb.WriteRune(r)
		}
	}
	return sb.String(), hasNum
}

// ooxIsPageNumberText 判断文本是否属于典型独立页码格式（含阿拉伯及罗马数字，供单页或页脚识别）
// 入参: s 原始文本
// 返回: bool 是否为独立页码文本
func ooxIsPageNumberText(s string) bool {
	tr := strings.TrimSpace(s)
	if tr == "" || utf8.RuneCountInString(tr) > 24 {
		return false
	}
	if _, _, okR := ooxParseRomanNumeral(tr); okR {
		return true
	}
	pat, hasN := ooxNormalizeHFPattern(tr)
	if !hasN {
		return false
	}
	switch pat {
	case "{N}", "-{N}-", "—{N}—", "–{N}–", "{N}/{N}", "第{N}页", "第{N}页共{N}页", "第{N}页/共{N}页", "Page{N}", "Page{N}of{N}", "P.{N}":
		return true
	}
	return (strings.Contains(pat, "第{N}页") || strings.Contains(pat, "Page{N}")) && utf8.RuneCountInString(pat) <= 16
}

// ooxBuildHFLineFromVisual 从视觉行提取页眉页脚模板行（保留原稿字体、字号、颜色、对齐及含{PAGE}的左中右制表位）
// 入参: ln 视觉行, displayText 格式化后文本, pageW 页面宽pt, mLeft 左边距pt, mRight 右边距pt
// 返回: ooxDocxHFLine 模板行结构
func ooxBuildHFLineFromVisual(ln ooxVisualLine, displayText string, pageW, mLeft, mRight float64) ooxDocxHFLine {
	fam := "Microsoft YaHei"
	sz := 9.0
	clr := gfxgo.Color{R: 0.35, G: 0.35, B: 0.35, A: 1}
	bold, italic := false, false
	if len(ln.items) > 0 {
		first := ln.items[0]
		if first.fontFamily != "" {
			fam = first.fontFamily
		}
		if first.fontSize > 0 {
			sz = first.fontSize
		}
		clr = first.color
		bold = first.bold
		italic = first.italic
	}
	leftEdge := mLeft
	rightEdge := pageW - mRight
	avail := max(rightEdge-leftEdge, 120.0)
	align := "left"
	lGap := ln.bounds.Min.X - leftEdge
	rGap := rightEdge - ln.bounds.Max.X
	if ln.bounds.Width() < avail*0.75 && lGap > 12 && rGap > 12 && math.Abs(lGap-rGap) <= max(avail*0.09, 14.0) {
		align = "center"
	} else if ln.bounds.Width() < avail*0.65 && lGap > avail*0.25 && rGap <= 30 {
		align = "right"
	}
	res := ooxDocxHFLine{
		text:       displayText,
		align:      align,
		fontFamily: fam,
		fontSize:   sz,
		bold:       bold,
		italic:     italic,
		color:      clr,
	}
	if len(ln.items) >= 2 {
		type fld struct {
			minX, maxX float64
			text       string
		}
		var fields []fld
		var cur fld
		var buf strings.Builder
		flush := func() {
			if t := strings.TrimSpace(buf.String()); t != "" {
				cur.text = t
				fields = append(fields, cur)
			}
			buf.Reset()
		}
		for k, it := range ln.items {
			if k > 0 && it.bounds.Min.X-ln.items[k-1].bounds.Max.X >= max(it.fontSize*2.6, 28.0) {
				flush()
				cur = fld{minX: it.bounds.Min.X, maxX: it.bounds.Max.X}
			} else if k == 0 {
				cur = fld{minX: it.bounds.Min.X, maxX: it.bounds.Max.X}
			} else {
				cur.maxX = max(cur.maxX, it.bounds.Max.X)
				gap := it.bounds.Min.X - ln.items[k-1].bounds.Max.X
				minFS := max(min(it.fontSize, ln.items[k-1].fontSize), 4.0)
				if gap > max(minFS*0.20, 1.4) && !strings.HasSuffix(buf.String(), " ") && !strings.HasPrefix(it.text, " ") {
					lr, _ := utf8.DecodeLastRuneInString(buf.String())
					fr, _ := utf8.DecodeRuneInString(it.text)
					if !ooxShouldSuppressAutoSpace(lr, fr, gap/minFS, ln.items[k-1].text, it.text) {
						buf.WriteByte(' ')
					}
				}
			}
			buf.WriteString(it.text)
		}
		flush()
		if len(fields) == 2 || len(fields) == 3 {
			mapField := func(rawFld string) string {
				if !strings.Contains(displayText, "{PAGE}") {
					return rawFld
				}
				if ooxIsPageNumberText(rawFld) {
					pat, _ := ooxNormalizeHFPattern(rawFld)
					if pat == "{R}" || pat == "{N}" {
						return "{PAGE}"
					}
					if strings.Count(pat, "{N}") == 2 {
						out := strings.Replace(pat, "{N}", "{PAGE}", 1)
						return strings.Replace(out, "{N}", "{NUMPAGES}", 1)
					}
					return strings.ReplaceAll(pat, "{N}", "{PAGE}")
				}
				return rawFld
			}
			if len(fields) == 2 {
				res.leftText = mapField(fields[0].text)
				res.rightText = mapField(fields[1].text)
			} else {
				res.leftText = mapField(fields[0].text)
				res.midText = mapField(fields[1].text)
				res.rightText = mapField(fields[2].text)
			}
		}
	}
	return res
}

// ooxDetectDocxHeadersFooters 识别单页与多页文档的奇偶页镜像页眉页脚、罗马/阿拉伯页码序列、首页无页眉与分隔线
// 入参: pages 已提取页面列表, pageLines 各页视觉行列表
// 返回: ooxDocxHFResult 检测出的奇偶页眉页脚模板、页码节信息与剔除索引表
func ooxDetectDocxHeadersFooters(pages []*ooxExtractedPage, pageLines [][]ooxVisualLine) ooxDocxHFResult {
	res := ooxDocxHFResult{
		romanFooterPages: make(map[int]string),
		decimalStartPage: -1,
		skipByPage:       make(map[int]map[int]bool),
		skipPathsByPage:  make(map[int]map[int]bool),
	}
	if len(pages) == 0 {
		return res
	}
	markSkipLine := func(pi, li int) {
		if res.skipByPage[pi] == nil {
			res.skipByPage[pi] = make(map[int]bool)
		}
		res.skipByPage[pi][li] = true
	}
	markSkipPath := func(pi, pid int) {
		if res.skipPathsByPage[pi] == nil {
			res.skipPathsByPage[pi] = make(map[int]bool)
		}
		res.skipPathsByPage[pi][pid] = true
	}
	findRuleNearY := func(ep *ooxExtractedPage, targetY, tolAbove, tolBelow float64) (int, *ooxgo.SceneStroke) {
		bestID := -1
		var bestStroke *ooxgo.SceneStroke
		bestDist := 1e9
		for pid, p := range ep.paths {
			var yMid, spanW float64
			var st *ooxgo.SceneStroke
			if p.isLine && p.stroke != nil && math.Abs(p.p0.Y-p.p1.Y) <= 1.5 {
				yMid = 0.5 * (p.p0.Y + p.p1.Y)
				spanW = math.Abs(p.p1.X - p.p0.X)
				cp := *p.stroke
				st = &cp
			} else if !p.isLine && !p.custom && p.preset == "rect" && p.bounds.Height() <= 2.5 {
				yMid = p.bounds.Center().Y
				spanW = p.bounds.Width()
				if p.stroke != nil {
					cp := *p.stroke
					st = &cp
				} else if p.fill != nil && p.fill.Kind == ooxgo.ScenePaintSolid {
					st = &ooxgo.SceneStroke{Paint: *p.fill, Width: max(p.bounds.Height(), 0.5)}
				}
			}
			if st == nil || spanW < ep.width*0.45 || st.Width > 3.0 {
				continue
			}
			dy := yMid - targetY
			if dy >= -tolAbove && dy <= tolBelow && math.Abs(dy) < bestDist {
				bestDist = math.Abs(dy)
				bestID = pid
				bestStroke = st
			}
		}
		return bestID, bestStroke
	}
	type numTok struct {
		start int
		end   int
		val   int
	}
	extractNumTokens := func(s string) []numTok {
		var toks []numTok
		i := 0
		for i < len(s) {
			if s[i] >= '0' && s[i] <= '9' {
				j := i
				v := 0
				for j < len(s) && s[j] >= '0' && s[j] <= '9' {
					v = v*10 + int(s[j]-'0')
					j++
				}
				toks = append(toks, numTok{start: i, end: j, val: v})
				i = j
				continue
			}
			i++
		}
		return toks
	}
	formatHFBySamples := func(pat string, samples map[int]ooxVisualLine) string {
		if len(samples) == 0 {
			return ""
		}
		pIdxs := make([]int, 0, len(samples))
		for pi := range samples {
			pIdxs = append(pIdxs, pi)
		}
		sort.Ints(pIdxs)
		rep := samples[pIdxs[0]].text
		if pat == "{R}" {
			return "{PAGE}"
		}
		repToks := extractNumTokens(rep)
		if len(repToks) == 0 {
			return rep
		}
		if len(pIdxs) == 1 {
			if ooxIsPageNumberText(rep) {
				if len(repToks) == 2 {
					return rep[:repToks[0].start] + "{PAGE}" + rep[repToks[0].end:repToks[1].start] + "{NUMPAGES}" + rep[repToks[1].end:]
				}
				if len(repToks) == 1 {
					return rep[:repToks[0].start] + "{PAGE}" + rep[repToks[0].end:]
				}
			}
			return rep
		}
		tokMatrix := make([][]numTok, 0, len(pIdxs))
		validPages := make([]int, 0, len(pIdxs))
		for _, pi := range pIdxs {
			tk := extractNumTokens(samples[pi].text)
			if len(tk) == len(repToks) {
				tokMatrix = append(tokMatrix, tk)
				validPages = append(validPages, pi)
			}
		}
		if len(tokMatrix) < 2 {
			return rep
		}
		slotRole := make([]string, len(repToks))
		hasPageSlot := false
		for sIdx := range repToks {
			allSame := true
			incCnt := 0
			decCnt := 0
			for r := 1; r < len(tokMatrix); r++ {
				v0 := tokMatrix[r-1][sIdx].val
				v1 := tokMatrix[r][sIdx].val
				dp := validPages[r] - validPages[r-1]
				if v1 != v0 {
					allSame = false
				}
				if v1 > v0 && v1-v0 <= max(dp*3, 3) {
					incCnt++
				} else if v1 < v0 {
					decCnt++
				}
			}
			if !allSame && incCnt >= len(tokMatrix)-1 && decCnt == 0 {
				slotRole[sIdx] = "{PAGE}"
				hasPageSlot = true
			}
		}
		if hasPageSlot {
			for sIdx := range repToks {
				if slotRole[sIdx] != "" {
					continue
				}
				v0 := tokMatrix[0][sIdx].val
				allSame := true
				for r := 1; r < len(tokMatrix); r++ {
					if tokMatrix[r][sIdx].val != v0 {
						allSame = false
						break
					}
				}
				prefix := ""
				if repToks[sIdx].start > 0 {
					prefix = strings.ToLower(strings.TrimSpace(rep[:repToks[sIdx].start]))
				}
				if allSame && (v0 == len(pages) || strings.HasSuffix(prefix, "/") || strings.HasSuffix(prefix, "共") || strings.HasSuffix(prefix, "of")) {
					slotRole[sIdx] = "{NUMPAGES}"
				}
			}
		}
		var out strings.Builder
		cursor := 0
		for sIdx, tk := range repToks {
			out.WriteString(rep[cursor:tk.start])
			if slotRole[sIdx] != "" {
				out.WriteString(slotRole[sIdx])
			} else {
				out.WriteString(rep[tk.start:tk.end])
			}
			cursor = tk.end
		}
		out.WriteString(rep[cursor:])
		return out.String()
	}
	if len(pages) == 1 {
		ep := pages[0]
		lines := pageLines[0]
		topLim := ep.height * 0.11
		botLim := ep.height * 0.89
		var topLines []int
		for li, ln := range lines {
			if ln.text != "" && utf8.RuneCountInString(ln.text) <= 80 && ln.bounds.Max.Y <= topLim && ln.fontSize <= 11.5 {
				topLines = append(topLines, li)
			}
		}
		if len(topLines) > 0 && len(topLines) <= 2 {
			lastTop := lines[topLines[len(topLines)-1]]
			if pid, st := findRuleNearY(ep, lastTop.bounds.Max.Y, 2.0, 12.0); pid >= 0 {
				res.headerDist = max(lines[topLines[0]].bounds.Min.Y*0.8, 18.0)
				for idx, li := range topLines {
					ln := lines[li]
					hfl := ooxBuildHFLineFromVisual(ln, ln.text, ep.width, 54.0, 54.0)
					if idx == len(topLines)-1 {
						hfl.rule = st
					}
					res.headerLines = append(res.headerLines, hfl)
					markSkipLine(0, li)
				}
				markSkipPath(0, pid)
			}
		}
		for li, ln := range lines {
			if ln.bounds.Min.Y >= botLim && ooxIsPageNumberText(ln.text) {
				pat, _ := ooxNormalizeHFPattern(ln.text)
				disp := formatHFBySamples(pat, map[int]ooxVisualLine{0: ln})
				hfl := ooxBuildHFLineFromVisual(ln, disp, ep.width, 54.0, 54.0)
				res.footerDist = max((ep.height-ln.bounds.Max.Y)*0.8, 18.0)
				if pid, st := findRuleNearY(ep, ln.bounds.Min.Y, 12.0, 2.0); pid >= 0 {
					hfl.rule = st
					hfl.ruleOnTop = true
					markSkipPath(0, pid)
				}
				res.footerLines = append(res.footerLines, hfl)
				markSkipLine(0, li)
			}
		}
		return res
	}
	type cand struct {
		pages   map[int]int
		samples map[int]ooxVisualLine
		sampleW float64
		avgY    float64
		avgMaxY float64
	}
	hdrCands := make(map[string]*cand)
	ftrCands := make(map[string]*cand)
	pageNumVal := make(map[int]int)
	for pi, ep := range pages {
		lines := pageLines[pi]
		topLim := ep.height * 0.13
		botLim := ep.height * 0.87
		for li, ln := range lines {
			if ln.text == "" || utf8.RuneCountInString(ln.text) > 80 {
				continue
			}
			pat, _ := ooxNormalizeHFPattern(ln.text)
			if pat == "" {
				continue
			}
			if ln.bounds.Max.Y <= topLim {
				c := hdrCands[pat]
				if c == nil {
					c = &cand{pages: make(map[int]int), samples: make(map[int]ooxVisualLine), sampleW: ep.width}
					hdrCands[pat] = c
				}
				if _, exists := c.pages[pi]; !exists {
					c.pages[pi] = li
					c.samples[pi] = ln
					c.avgY += ln.bounds.Min.Y
					c.avgMaxY += ln.bounds.Max.Y
				}
			} else if ln.bounds.Min.Y >= botLim {
				c := ftrCands[pat]
				if c == nil {
					c = &cand{pages: make(map[int]int), samples: make(map[int]ooxVisualLine), sampleW: ep.width}
					ftrCands[pat] = c
				}
				if _, exists := c.pages[pi]; !exists {
					c.pages[pi] = li
					c.samples[pi] = ln
					c.avgY += ln.bounds.Min.Y
					c.avgMaxY += ln.bounds.Max.Y
					if rv, isLower, okR := ooxParseRomanNumeral(ln.text); okR {
						if isLower {
							res.romanFooterPages[pi] = "lowerRoman"
						} else {
							res.romanFooterPages[pi] = "upperRoman"
						}
						pageNumVal[pi] = rv
					} else if ooxIsPageNumberText(ln.text) {
						if tks := extractNumTokens(ln.text); len(tks) > 0 {
							pageNumVal[pi] = tks[0].val
						}
					}
				}
			}
		}
	}
	for pi := 0; pi < len(pages); pi++ {
		if _, isRoman := res.romanFooterPages[pi]; !isRoman {
			if v, ok := pageNumVal[pi]; ok && v == 1 && len(res.romanFooterPages) > 0 {
				res.decimalStartPage = pi
				break
			}
		}
	}
	minHits := max(2, (len(pages)+1)/2)
	type matchedCand struct {
		pat string
		c   *cand
	}
	collectMatched := func(m map[string]*cand, allowRoman bool) []matchedCand {
		var list []matchedCand
		for pat, c := range m {
			need := minHits
			if allowRoman && pat == "{R}" {
				need = 2
			} else if allowRoman && pat == "{N}" && len(pages) >= 4 {
				need = max(2, len(pages)/4)
			}
			if len(c.pages) >= need {
				c.avgY /= float64(len(c.pages))
				c.avgMaxY /= float64(len(c.pages))
				list = append(list, matchedCand{pat: pat, c: c})
			}
		}
		sort.SliceStable(list, func(i, j int) bool {
			if math.Abs(list[i].c.avgY-list[j].c.avgY) > 1.0 {
				return list[i].c.avgY < list[j].c.avgY
			}
			return list[i].pat < list[j].pat
		})
		if len(list) > 3 {
			list = list[:3]
		}
		return list
	}
	pageIsOdd := func(pi, firstPage int) bool {
		if v, ok := pageNumVal[pi]; ok && v > 0 {
			return v%2 == 1
		}
		return (pi-firstPage)%2 == 0
	}
	firstHFPage := len(pages)
	hdrList := collectMatched(hdrCands, false)
	ftrList := collectMatched(ftrCands, true)
	for _, mc := range hdrList {
		for pi := range mc.c.pages {
			if pi < firstHFPage {
				firstHFPage = pi
			}
		}
	}
	for _, mc := range ftrList {
		for pi := range mc.c.pages {
			if pi < firstHFPage {
				firstHFPage = pi
			}
		}
	}
	if firstHFPage > 0 && firstHFPage < len(pages) {
		res.differentFirst = true
	}
	if firstHFPage >= len(pages) {
		firstHFPage = 0
	}
	splitOddEvenVisual := func(mc matchedCand) (oddLine, evenLine ooxDocxHFLine, hasMirror bool) {
		disp := formatHFBySamples(mc.pat, mc.c.samples)
		var oddSample, evenSample ooxVisualLine
		hasOdd, hasEven := false, false
		oddAligns, evenAligns := make(map[string]int), make(map[string]int)
		pIdxs := make([]int, 0, len(mc.c.samples))
		for pi := range mc.c.samples {
			pIdxs = append(pIdxs, pi)
		}
		sort.Ints(pIdxs)
		for _, pi := range pIdxs {
			ln := mc.c.samples[pi]
			hfl := ooxBuildHFLineFromVisual(ln, disp, pages[pi].width, 54.0, 54.0)
			if pageIsOdd(pi, firstHFPage) {
				if !hasOdd {
					oddSample = ln
					hasOdd = true
				}
				oddAligns[hfl.align]++
			} else {
				if !hasEven {
					evenSample = ln
					hasEven = true
				}
				evenAligns[hfl.align]++
			}
		}
		bestAlign := func(m map[string]int) string {
			best, cnt := "", 0
			for k, v := range m {
				if v > cnt {
					best, cnt = k, v
				}
			}
			return best
		}
		oA := bestAlign(oddAligns)
		eA := bestAlign(evenAligns)
		if !hasOdd && hasEven {
			oddSample = evenSample
		}
		if !hasEven && hasOdd {
			evenSample = oddSample
		}
		oddLine = ooxBuildHFLineFromVisual(oddSample, disp, mc.c.sampleW, 54.0, 54.0)
		evenLine = ooxBuildHFLineFromVisual(evenSample, disp, mc.c.sampleW, 54.0, 54.0)
		if hasOdd && hasEven && oA != "" && eA != "" && oA != eA {
			oddLine.align = oA
			evenLine.align = eA
			hasMirror = true
		}
		return oddLine, evenLine, hasMirror
	}
	if len(hdrList) > 0 {
		res.headerDist = max(hdrList[0].c.avgY*0.80, 18.0)
	}
	for idx, mc := range hdrList {
		oddHFL, evenHFL, mirrored := splitOddEvenVisual(mc)
		if mirrored {
			res.differentOddEven = true
		}
		for pi, li := range mc.c.pages {
			markSkipLine(pi, li)
		}
		if idx == len(hdrList)-1 {
			var ruleStroke *ooxgo.SceneStroke
			for pi, li := range mc.c.pages {
				ln := pageLines[pi][li]
				if pid, st := findRuleNearY(pages[pi], ln.bounds.Max.Y, 2.0, 12.0); pid >= 0 {
					markSkipPath(pi, pid)
					if ruleStroke == nil {
						ruleStroke = st
					}
				}
			}
			oddHFL.rule = ruleStroke
			evenHFL.rule = ruleStroke
		}
		res.headerLines = append(res.headerLines, oddHFL)
		res.evenHeaderLines = append(res.evenHeaderLines, evenHFL)
	}
	if len(ftrList) > 0 {
		lastF := ftrList[len(ftrList)-1]
		sampleH := pages[0].height
		if sampleH <= 0 {
			sampleH = ooxDefaultHeightPt
		}
		res.footerDist = max((sampleH-lastF.c.avgMaxY)*0.75, 18.0)
	}
	hasMergedFooter := false
	for idx, mc := range ftrList {
		oddHFL, evenHFL, mirrored := splitOddEvenVisual(mc)
		if mirrored {
			res.differentOddEven = true
		}
		for pi, li := range mc.c.pages {
			markSkipLine(pi, li)
		}
		if idx == 0 {
			var ruleStroke *ooxgo.SceneStroke
			for pi, li := range mc.c.pages {
				ln := pageLines[pi][li]
				if pid, st := findRuleNearY(pages[pi], ln.bounds.Min.Y, 12.0, 2.0); pid >= 0 {
					markSkipPath(pi, pid)
					if ruleStroke == nil {
						ruleStroke = st
					}
				}
			}
			if ruleStroke != nil {
				oddHFL.rule = ruleStroke
				oddHFL.ruleOnTop = true
				evenHFL.rule = ruleStroke
				evenHFL.ruleOnTop = true
			}
		}
		if (mc.pat == "{R}" || mc.pat == "{N}") && hasMergedFooter {
			continue
		}
		if mc.pat == "{R}" || mc.pat == "{N}" {
			hasMergedFooter = true
		}
		res.footerLines = append(res.footerLines, oddHFL)
		res.evenFooterLines = append(res.evenFooterLines, evenHFL)
	}
	if !res.differentOddEven {
		res.evenHeaderLines = nil
		res.evenFooterLines = nil
	}
	return res
}

// ooxDetectListPrefix 识别视觉行首的项目符号、国标字母项（a)/b)）、破折号项、注记及有序列表编号前缀并返回拆分结果
// 入参: text 视觉行文本
// 返回: string 列表标签, string 剥离前缀后的正文, bool 是否命中列表
func ooxDetectListPrefix(text string) (string, string, bool) {
	trimmed := strings.TrimSpace(text)
	runes := []rune(trimmed)
	if len(runes) < 2 {
		return "", trimmed, false
	}
	switch runes[0] {
	case '•', '▪', '◦', '◆', '❖', '●', '○', '■', '□', '-', '·':
		if len(runes) >= 3 && (runes[1] == ' ' || runes[1] == '\t') {
			rest := strings.TrimSpace(string(runes[2:]))
			if rest != "" {
				return string(runes[0]) + " ", rest, true
			}
		}
	}
	if strings.HasPrefix(trimmed, "——") {
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "——"))
		if rest != "" {
			return "—— ", rest, true
		}
	}
	if len(runes) >= 3 && runes[0] >= 'a' && runes[0] <= 'z' && (runes[1] == ')' || runes[1] == '）') {
		rest := strings.TrimSpace(string(runes[2:]))
		if rest != "" && (runes[1] == '）' || runes[2] == ' ' || runes[2] == '\t') {
			return string(runes[:2]) + " ", rest, true
		}
	}
	if runes[0] == '注' && len(runes) >= 3 {
		j := 1
		for j < len(runes) && (runes[j] == ' ' || (runes[j] >= '0' && runes[j] <= '9')) {
			j++
		}
		if j < len(runes) && (runes[j] == '：' || runes[j] == ':') {
			rest := strings.TrimSpace(string(runes[j+1:]))
			if rest != "" {
				return string(runes[:j+1]) + " ", rest, true
			}
		}
	}
	i := 0
	for i < len(runes) && i < 4 && runes[i] >= '0' && runes[i] <= '9' {
		i++
	}
	if i > 0 && i+1 < len(runes) && (runes[i] == '.' || runes[i] == '、' || runes[i] == ')') {
		rest := strings.TrimSpace(string(runes[i+1:]))
		if rest != "" && (runes[i] == '、' || runes[i+1] == ' ' || runes[i+1] == '\t') {
			if runes[i] == '.' && rest[0] >= '0' && rest[0] <= '9' {
				return "", trimmed, false
			}
			return string(runes[:i+1]) + " ", rest, true
		}
	}
	if (runes[0] == '(' || runes[0] == '（') && len(runes) >= 4 {
		j := 1
		for j < len(runes) && j < 4 && runes[j] >= '0' && runes[j] <= '9' {
			j++
		}
		if j > 1 && j < len(runes) && (runes[j] == ')' || runes[j] == '）') {
			rest := strings.TrimSpace(string(runes[j+1:]))
			if rest != "" {
				return string(runes[:j+1]) + " ", rest, true
			}
		}
	}
	return "", trimmed, false
}

// ooxTableBorderToSceneStroke 将OFD TableBorder转换为ooxgo.SceneStroke
// 入参: b 单元格边, fallback 默认边框
// 返回: *ooxgo.SceneStroke 描边对象，隐藏边返回nil
func ooxTableBorderToSceneStroke(b *TableBorder, fallback TableBorder) *ooxgo.SceneStroke {
	if b == nil || b.Style == TableBorderNone {
		return nil
	}
	eff := mergeTableBorder(fallback, *b)
	clr := gfxgo.Color{R: 0.55, G: 0.60, B: 0.64, A: 1}
	if parsed, ok := ooxParseRGBString(eff.Color); ok {
		clr = parsed
	}
	w := eff.Width * ooxPtPerMM
	if w <= 0 {
		w = 0.5
	} else {
		w = max(math.Round(w*8.0)/8.0, 0.25)
	}
	st := &ooxgo.SceneStroke{Paint: ooxgo.SolidScenePaint(clr), Width: w}
	switch eff.Style {
	case TableBorderDashed:
		st.Extra = &ooxgo.SceneStrokeExtra{Dash: []float64{3.5 * w, 2.0 * w}}
	case TableBorderDotted:
		st.Extra = &ooxgo.SceneStrokeExtra{Dash: []float64{1.0 * w, 1.5 * w}}
	}
	return st
}

// ooxResolveTableFontFamily 从表格字体映射或字体标识解析导出用字体族名
// 入参: fontNames 字体ID到族名映射, fid 字体ID或族名
// 返回: string 导出用字体族名
func ooxResolveTableFontFamily(fontNames map[string]string, fid string) string {
	if fam := fontNames[fid]; fam != "" {
		return fam
	}
	if fid != "" && !strings.HasPrefix(fid, "font") {
		if _, err := strconv.Atoi(fid); err != nil {
			return fid
		}
	}
	return "Microsoft YaHei"
}

// ooxIsHorizontalRule 判断提取路径是否为满足最小宽度的水平分隔线
// 入参: sp 提取路径, minW 最小宽度阈值pt
// 返回: bool 是否为水平分隔线
func ooxIsHorizontalRule(sp ooxExtractedPath, minW float64) bool {
	return (sp.isLine && math.Abs(sp.p0.Y-sp.p1.Y) <= 1.5 && math.Abs(sp.p1.X-sp.p0.X) >= minW) ||
		(!sp.isLine && !sp.custom && sp.preset == "rect" && sp.bounds.Height() <= 3.5 && sp.bounds.Width() >= minW)
}

// ooxTableBorderToExcel 将OFD TableBorder转换为XLSX CellBorder
// 入参: b 单元格边, fallback 默认边框
// 返回: *ooxgo.CellBorder Excel边框对象，隐藏边返回nil
func ooxTableBorderToExcel(b *TableBorder, fallback TableBorder) *ooxgo.CellBorder {
	eff := fallback
	if b != nil {
		if b.Style == TableBorderNone {
			return nil
		}
		eff = mergeTableBorder(fallback, *b)
	}
	if eff.Style == TableBorderNone {
		return nil
	}
	clr := gfxgo.Color{R: 0.65, G: 0.68, B: 0.72, A: 1}
	if parsed, ok := ooxParseRGBString(eff.Color); ok {
		clr = parsed
	}
	wPt := eff.Width * ooxPtPerMM
	style := "thin"
	switch eff.Style {
	case TableBorderDashed:
		if wPt >= 1.15 {
			style = "mediumDashed"
		} else {
			style = "dashed"
		}
	case TableBorderDotted:
		style = "dotted"
	default:
		if wPt >= 1.85 {
			style = "thick"
		} else if wPt >= 1.1 {
			style = "medium"
		} else if wPt > 0 && wPt <= 0.35 {
			style = "hair"
		}
	}
	return &ooxgo.CellBorder{Style: style, Color: &clr}
}

// ooxBuildPPTXSlideContext 将单页提取结果按异形页居中缩放、大间隙分框、分散字距、原生无样式表格、矢量流程图成组与防重叠策略映射为高保真PPTX幻灯片
// 入参: ctx 取消上下文, slide 目标幻灯片, ep 单页提取结果, slideW 幻灯片宽pt, slideH 幻灯片高pt
func ooxBuildPPTXSlideContext(ctx context.Context, slide *ooxgo.Slide, ep *ooxExtractedPage, slideW, slideH float64) {
	if slide == nil || ep == nil {
		return
	}
	scale := 1.0
	offX, offY := 0.0, 0.0
	if ep.width > 0 && ep.height > 0 && (math.Abs(ep.width-slideW) > 1.0 || math.Abs(ep.height-slideH) > 1.0) {
		scale = min(slideW/ep.width, slideH/ep.height)
		offX = (slideW - ep.width*scale) * 0.5
		offY = (slideH - ep.height*scale) * 0.5
	}
	scaleRect := func(r gfxgo.Rect) gfxgo.Rect {
		return gfxgo.Rect{
			Min: gfxgo.Pt(offX+r.Min.X*scale, offY+r.Min.Y*scale),
			Max: gfxgo.Pt(offX+r.Max.X*scale, offY+r.Max.Y*scale),
		}
	}
	sameSlideAspect := math.Abs(ep.width-slideW) <= 1.0 && math.Abs(ep.height-slideH) <= 1.0
	allMathFormulas, mathTextUsed, mathPathUsed := ooxDetectMathFormulas(ep.texts, ep.paths, ep.width)
	var mathFormulas []ooxExtractedMath
	var inlineMathTexts []ooxExtractedText
	for i := range allMathFormulas {
		mf := allMathFormulas[i]
		if mf.display {
			mathFormulas = append(mathFormulas, mf)
		} else {
			cp := mf
			fs := min(max(mf.bounds.Height()*0.82, 8.0), 18.0)
			inlineMathTexts = append(inlineMathTexts, ooxExtractedText{
				text:        mf.expr,
				bounds:      mf.bounds,
				unrotBounds: mf.bounds,
				baselineY:   mf.bounds.Min.Y + mf.bounds.Height()*0.78,
				fontFamily:  "Cambria Math",
				fontSize:    fs,
				color:       gfxgo.Black,
				inlineMath:  &cp,
				order:       mf.order,
			})
		}
	}
	slideTexts := ep.texts
	if len(mathTextUsed) > 0 || len(inlineMathTexts) > 0 {
		slideTexts = make([]ooxExtractedText, 0, len(ep.texts)+len(inlineMathTexts))
		for _, tx := range ep.texts {
			if !mathTextUsed[tx.order] {
				slideTexts = append(slideTexts, tx)
			}
		}
		slideTexts = append(slideTexts, inlineMathTexts...)
	}
	chartItems, chartPathUsed, chartTextUsed := ooxExtractPageChartsContext(ctx, ep, slideTexts)
	if len(chartTextUsed) > 0 {
		kept := make([]ooxExtractedText, 0, len(slideTexts))
		for _, tx := range slideTexts {
			if !chartTextUsed[tx.order] {
				kept = append(kept, tx)
			}
		}
		slideTexts = kept
	}
	isSpacedTitleLine := func(ln ooxVisualLine) (bool, float64, string) {
		if len(ln.items) == 0 || ln.fontSize < 13.0 {
			return false, 0, ""
		}
		if len(ln.items) >= 3 {
			minG, maxG, sumG := math.Inf(1), 0.0, 0.0
			allShort := true
			var buf strings.Builder
			for k, it := range ln.items {
				tr := strings.TrimSpace(it.text)
				rc := utf8.RuneCountInString(tr)
				if rc == 0 || rc > 2 {
					allShort = false
					break
				}
				buf.WriteString(tr)
				if k > 0 {
					g := it.bounds.Min.X - ln.items[k-1].bounds.Max.X
					if g < ln.fontSize*0.35 {
						allShort = false
						break
					}
					minG = min(minG, g)
					maxG = max(maxG, g)
					sumG += g
				}
			}
			full := buf.String()
			totalRunes := utf8.RuneCountInString(full)
			if allShort && totalRunes >= 4 && maxG <= minG*1.85+4.0 && ln.bounds.Width() >= ep.width*0.42 {
				return true, min(sumG/float64(len(ln.items)-1), ln.fontSize*2.5), full
			}
		}
		if len(ln.items) == 1 {
			tr := strings.TrimSpace(ln.items[0].text)
			rc := utf8.RuneCountInString(tr)
			if rc >= 4 && !strings.Contains(tr, " ") {
				natW := 0.0
				for _, r := range tr {
					if r > 0x7F {
						natW += ln.fontSize
					} else {
						natW += ln.fontSize * ooxEstimateLatinWidthRatio(r)
					}
				}
				if natW > 0 && ln.bounds.Width() > natW*1.38 && ln.bounds.Width() >= ep.width*0.42 {
					extra := (ln.bounds.Width() - natW) / float64(rc-1)
					if extra >= ln.fontSize*0.30 {
						return true, min(extra, ln.fontSize*2.5), tr
					}
				}
			}
		}
		return false, 0, ""
	}
	var rawLines []ooxVisualLine
	if len(mathTextUsed) == 0 && len(inlineMathTexts) == 0 && len(chartTextUsed) == 0 {
		rawLines = ooxPageVisualLines(ep)
	} else {
		rawLines = ooxClusterTextLinesSorted(slideTexts)
	}
	type pptxLineEntry struct {
		ln          ooxVisualLine
		spacedTitle bool
		charSpacing float64
		spacedText  string
	}
	lines := make([]pptxLineEntry, 0, len(rawLines))
	for _, ln := range rawLines {
		if ln.text == "" || len(ln.items) == 0 {
			continue
		}
		if okSp, spGap, spTxt := isSpacedTitleLine(ln); okSp {
			lines = append(lines, pptxLineEntry{ln: ln, spacedTitle: true, charSpacing: spGap, spacedText: spTxt})
			continue
		}
		segStart := 0
		flushSeg := func(end int) {
			if end <= segStart {
				return
			}
			if segStart == 0 && end == len(ln.items) {
				if ln.text != "" {
					lines = append(lines, pptxLineEntry{ln: ln})
				}
				return
			}
			sub := ln.items[segStart:end]
			subLines := ooxClusterTextLinesSorted(sub)
			for _, sl := range subLines {
				if sl.text != "" {
					lines = append(lines, pptxLineEntry{ln: sl})
				}
			}
		}
		for k := 1; k < len(ln.items); k++ {
			prevIt := ln.items[k-1]
			curIt := ln.items[k]
			gap := curIt.bounds.Min.X - prevIt.bounds.Max.X
			splitThresh := max(max(prevIt.fontSize, curIt.fontSize)*2.0, 20.0)
			if gap > splitThresh {
				flushSeg(k)
				segStart = k
			}
		}
		flushSeg(len(ln.items))
	}
	pathInGroup := make([]bool, len(ep.paths))
	lineInGroup := make([]bool, len(lines))
	type pptxDiagramGroup struct {
		bounds   gfxgo.Rect
		minOrder int
		pathIdxs []int
		lineIdxs []int
	}
	var diagGroups []pptxDiagramGroup
	var candPaths []int
	for i, p := range ep.paths {
		if mathPathUsed[i] || chartPathUsed[i] {
			continue
		}
		if !p.custom && !p.isLine && p.fill != nil && p.stroke == nil && p.bounds.Width() >= ep.width*0.92 && p.bounds.Height() >= ep.height*0.92 {
			continue
		}
		if ooxIsHorizontalRule(p, ep.width*0.48) {
			continue
		}
		if p.bounds.Width() < 0.25 && p.bounds.Height() < 0.25 {
			continue
		}
		candPaths = append(candPaths, i)
	}
	if len(candPaths) >= 4 {
		pad := max(12.0, ep.width*0.022)
		sort.SliceStable(candPaths, func(i, j int) bool {
			return ep.paths[candPaths[i]].bounds.Min.X < ep.paths[candPaths[j]].bounds.Min.X
		})
		parent := make([]int, len(candPaths))
		for i := range parent {
			parent[i] = i
		}
		find := func(x int) int {
			for parent[x] != x {
				parent[x] = parent[parent[x]]
				x = parent[x]
			}
			return x
		}
		for a := 0; a < len(candPaths); a++ {
			ba := ep.paths[candPaths[a]].bounds
			expA := gfxgo.Rect{Min: gfxgo.Pt(ba.Min.X-pad, ba.Min.Y-pad), Max: gfxgo.Pt(ba.Max.X+pad, ba.Max.Y+pad)}
			for b := a + 1; b < len(candPaths); b++ {
				bb := ep.paths[candPaths[b]].bounds
				if bb.Min.X > expA.Max.X {
					break
				}
				if !expA.Intersect(bb).Empty() {
					ra, rb := find(a), find(b)
					if ra != rb {
						parent[ra] = rb
					}
				}
			}
		}
		groups := make(map[int][]int)
		var groupOrder []int
		for i := range candPaths {
			r := find(i)
			if _, ok := groups[r]; !ok {
				groupOrder = append(groupOrder, r)
			}
			groups[r] = append(groups[r], candPaths[i])
		}
		for _, root := range groupOrder {
			comp := groups[root]
			ub := ep.paths[comp[0]].bounds
			minOrd := ep.paths[comp[0]].order
			lineCnt, customCnt, boxCnt := 0, 0, 0
			for _, pi := range comp {
				p := ep.paths[pi]
				ub = ub.Union(p.bounds)
				if p.order < minOrd {
					minOrd = p.order
				}
				if p.isLine {
					lineCnt++
				} else if p.custom {
					customCnt++
				} else {
					boxCnt++
				}
			}
			if len(comp) < 4 || (lineCnt < 2 && customCnt < 2) || (lineCnt == 0 && customCnt == 0 && boxCnt >= 4) || ub.Width() < 40.0 || ub.Height() < 30.0 || (ub.Width() >= ep.width*0.95 && ub.Height() >= ep.height*0.88) {
				continue
			}
			var innerLines []int
			for li, le := range lines {
				if lineInGroup[li] || le.spacedTitle {
					continue
				}
				insideAnyBox := false
				for _, pi := range comp {
					p := ep.paths[pi]
					if p.isLine {
						continue
					}
					expP := gfxgo.Rect{Min: gfxgo.Pt(p.bounds.Min.X-2.0, p.bounds.Min.Y-2.0), Max: gfxgo.Pt(p.bounds.Max.X+2.0, p.bounds.Max.Y+2.0)}
					if ooxRectContainsRect(expP, le.ln.bounds, 2.0) {
						insideAnyBox = true
						break
					}
				}
				if insideAnyBox {
					innerLines = append(innerLines, li)
					if le.ln.minOrder < minOrd {
						minOrd = le.ln.minOrder
					}
				}
			}
			if len(innerLines) == 0 && len(comp) < 6 {
				continue
			}
			if lineCnt == 0 && len(innerLines) > 0 {
				continue
			}
			for _, pi := range comp {
				pathInGroup[pi] = true
			}
			for _, li := range innerLines {
				lineInGroup[li] = true
				ub = ub.Union(lines[li].ln.bounds)
			}
			diagGroups = append(diagGroups, pptxDiagramGroup{bounds: ub, minOrder: minOrd, pathIdxs: comp, lineIdxs: innerLines})
		}
	}
	type orderBox struct {
		order  int
		bounds gfxgo.Rect
	}
	pathsByOrder := make([]orderBox, len(ep.paths))
	for i, p := range ep.paths {
		pathsByOrder[i] = orderBox{order: p.order, bounds: p.bounds}
	}
	slices.SortFunc(pathsByOrder, func(a, b orderBox) int { return cmp.Compare(a.order, b.order) })
	imgsByOrder := make([]orderBox, len(ep.images))
	for i, im := range ep.images {
		imgsByOrder[i] = orderBox{order: im.order, bounds: im.bounds}
	}
	slices.SortFunc(imgsByOrder, func(a, b orderBox) int { return cmp.Compare(a.order, b.order) })
	type textGroup struct {
		lines    []pptxLineEntry
		bounds   gfxgo.Rect
		minOrder int
		maxOrder int
		rotation float64
		align    string
	}
	var tGroups []textGroup
	for li, le := range lines {
		if lineInGroup[li] {
			continue
		}
		ln := le.ln
		rot := 0.0
		if len(ln.items) > 0 {
			rot = ln.items[0].rotation
		}
		align := "left"
		if ep.width > 0 && math.Abs(rot) <= 1.0 {
			lGap := ln.bounds.Min.X
			rGap := ep.width - ln.bounds.Max.X
			if le.spacedTitle {
				align = "center"
			} else if ln.bounds.Width() < ep.width*0.72 && lGap > 24 && rGap > 24 && math.Abs(lGap-rGap) <= max(ep.width*0.06, 10.0) {
				align = "center"
			} else if ln.bounds.Width() < ep.width*0.60 && lGap > ep.width*0.30 && rGap <= 36 {
				align = "right"
			}
		}
		merged := false
		if len(tGroups) > 0 && math.Abs(rot) <= 1.0 && !le.spacedTitle {
			prev := &tGroups[len(tGroups)-1]
			lastEnt := prev.lines[len(prev.lines)-1]
			lastLn := lastEnt.ln
			vGap := ln.bounds.Min.Y - lastLn.bounds.Max.Y
			lineH := max(lastLn.bounds.Height(), lastLn.fontSize)
			sameLeft := math.Abs(ln.bounds.Min.X-lastLn.bounds.Min.X) <= max(lastLn.fontSize*0.65, 6.0)
			sameCenter := align == "center" && prev.align == "center" && math.Abs(ln.bounds.Center().X-lastLn.bounds.Center().X) <= max(lastLn.fontSize*0.8, 10.0)
			sameRight := align == "right" && prev.align == "right" && math.Abs(ln.bounds.Max.X-lastLn.bounds.Max.X) <= max(lastLn.fontSize*0.65, 8.0)
			sameStyle := true
			if len(ln.items) > 0 && len(lastLn.items) > 0 {
				a, b := ln.items[0], lastLn.items[0]
				if a.readDirection != b.readDirection {
					sameStyle = false
				}
				if (ln.boldRatio >= 0.5) != (lastLn.boldRatio >= 0.5) {
					sameStyle = false
				}
				if math.Abs(float64(a.color.R-b.color.R)) > 0.14 || math.Abs(float64(a.color.G-b.color.G)) > 0.14 || math.Abs(float64(a.color.B-b.color.B)) > 0.14 {
					sameStyle = false
				}
				if ooxFontCategory(a.fontFamily) != ooxFontCategory(b.fontFamily) && (vGap > lineH*0.35 || math.Abs(ln.fontSize-lastLn.fontSize) > 0.4) {
					sameStyle = false
				}
			}
			if !lastEnt.spacedTitle && sameStyle && math.Abs(prev.rotation) <= 1.0 && prev.align == align && (sameLeft || sameCenter || sameRight) && vGap >= -1.5 && vGap <= lineH*1.35 && math.Abs(ln.fontSize-lastLn.fontSize) <= 0.8 && ln.minOrder >= prev.maxOrder {
				blocked := false
				uBox := prev.bounds.Union(ln.bounds)
				if prev.maxOrder+1 < ln.minOrder && len(pathsByOrder) > 0 {
					start := sort.Search(len(pathsByOrder), func(i int) bool { return pathsByOrder[i].order > prev.maxOrder })
					for i := start; i < len(pathsByOrder) && pathsByOrder[i].order < ln.minOrder; i++ {
						if !pathsByOrder[i].bounds.Intersect(uBox).Empty() {
							blocked = true
							break
						}
					}
				}
				if !blocked && prev.maxOrder+1 < ln.minOrder && len(imgsByOrder) > 0 {
					start := sort.Search(len(imgsByOrder), func(i int) bool { return imgsByOrder[i].order > prev.maxOrder })
					for i := start; i < len(imgsByOrder) && imgsByOrder[i].order < ln.minOrder; i++ {
						if !imgsByOrder[i].bounds.Intersect(uBox).Empty() {
							blocked = true
							break
						}
					}
				}
				if !blocked {
					for _, et := range ep.tables {
						if !et.framePt.Intersect(uBox).Empty() {
							blocked = true
							break
						}
					}
				}
				if !blocked {
					prev.lines = append(prev.lines, le)
					prev.bounds = uBox
					if ln.maxOrder > prev.maxOrder {
						prev.maxOrder = ln.maxOrder
					}
					merged = true
				}
			}
		}
		if !merged {
			tGroups = append(tGroups, textGroup{
				lines:    []pptxLineEntry{le},
				bounds:   ln.bounds,
				minOrder: ln.minOrder,
				maxOrder: ln.maxOrder,
				rotation: rot,
				align:    align,
			})
		}
	}
	usedLinks := make(map[string]bool)
	eaBreakTrue := true
	buildPathElement := func(p ooxExtractedPath, name string) (ooxgo.SlideElement, bool) {
		sb := scaleRect(p.bounds)
		scaledStroke := ooxScaleSceneStroke(p.stroke, scale)
		if p.custom && !p.path.Empty() {
			if sb.Width() < 0.25 && sb.Height() < 0.25 {
				return ooxgo.SlideElement{}, false
			}
			localMat := gfxgo.Translate(-sb.Min.X, -sb.Min.Y).Mul(gfxgo.Translate(offX, offY)).Mul(gfxgo.Scale(scale, scale))
			localPath := p.path.Transform(localMat)
			return ooxgo.SlideElement{
				Kind:       "shape",
				Name:       name,
				Bounds:     sb,
				CustomPath: &localPath,
				Fill:       p.fill,
				Stroke:     scaledStroke,
			}, true
		}
		if p.isLine {
			if scaledStroke == nil {
				return ooxgo.SlideElement{}, false
			}
			x0, y0 := offX+p.p0.X*scale, offY+p.p0.Y*scale
			x1, y1 := offX+p.p1.X*scale, offY+p.p1.Y*scale
			lb := gfxgo.Rect{
				Min: gfxgo.Pt(min(x0, x1), min(y0, y1)),
				Max: gfxgo.Pt(max(x0, x1), max(y0, y1)),
			}
			return ooxgo.SlideElement{
				Kind:           "shape",
				Name:           name,
				Bounds:         lb,
				PresetGeometry: "line",
				Stroke:         scaledStroke,
				IsConnector:    true,
				FlipH:          x1 < x0,
				FlipV:          y1 < y0,
			}, true
		}
		if sb.Width() < 0.25 && sb.Height() < 0.25 {
			return ooxgo.SlideElement{}, false
		}
		el := ooxgo.SlideElement{
			Kind:           "shape",
			Name:           name,
			Bounds:         sb,
			PresetGeometry: p.preset,
			Fill:           p.fill,
			Stroke:         scaledStroke,
		}
		if math.Abs(p.rotation) > 0.05 {
			el.Rotation = p.rotation
		}
		if p.preset == "roundRect" && p.cornerRatio > 0 {
			el.AdjustValues = map[string]float64{"adj": p.cornerRatio}
		}
		return el, true
	}
	buildTextBoxElement := func(tg textGroup, name string) ooxgo.SlideElement {
		rawBox := tg.bounds
		if math.Abs(tg.rotation) > 0.5 && len(tg.lines) == 1 && len(tg.lines[0].ln.items) > 0 {
			var ub gfxgo.Rect
			hasUnrot := false
			for _, it := range tg.lines[0].ln.items {
				if !it.unrotBounds.Empty() {
					if !hasUnrot {
						ub = it.unrotBounds
						hasUnrot = true
					} else {
						ub = ub.Union(it.unrotBounds)
					}
				}
			}
			if hasUnrot {
				rawBox = ub
			}
		}
		tb := scaleRect(rawBox)
		maxFS := 10.0
		for _, le := range tg.lines {
			if le.ln.fontSize > maxFS {
				maxFS = le.ln.fontSize
			}
		}
		padW := max(maxFS*0.95*scale, 8.0)
		padH := max(maxFS*0.28*scale, 3.0)
		var xMin, xMax float64
		switch tg.align {
		case "center":
			xMin = max(0, tb.Min.X-padW*0.5)
			xMax = min(slideW, tb.Max.X+padW*0.5)
		case "right":
			xMin = max(0, tb.Min.X-padW)
			xMax = min(slideW, tb.Max.X+1.5)
		default:
			xMin = max(0, tb.Min.X-1.5)
			xMax = min(slideW, tb.Max.X+padW)
		}
		yMin := max(0, tb.Min.Y-padH*0.30)
		yMax := min(slideH, tb.Max.Y+padH*0.55)
		tb = gfxgo.Rect{Min: gfxgo.Pt(xMin, yMin), Max: gfxgo.Pt(max(xMax, xMin+8.0), max(yMax, yMin+8.0))}
		paras := make([]ooxgo.SlideParagraph, 0, len(tg.lines))
		for li, le := range tg.lines {
			ln := le.ln
			runs := make([]ooxgo.SlideRun, 0, len(ln.items))
			endFS := max(ln.fontSize*scale, 6.0)
			endFam := "Microsoft YaHei"
			if le.spacedTitle && len(ln.items) > 0 {
				first := ln.items[0]
				fam := first.fontFamily
				if fam == "" {
					fam = "Microsoft YaHei"
				}
				endFam = fam
				sz := max(first.fontSize*scale, 6.0)
				endFS = sz
				if first.linkURI != "" {
					usedLinks[first.linkURI] = true
				}
				sr := ooxgo.SlideRun{
					Text:           le.spacedText,
					FontSize:       sz,
					Bold:           first.bold,
					ExplicitBold:   true,
					Italic:         first.italic,
					ExplicitItalic: true,
					Underline:      first.underline,
					Strikeout:      first.strikeout,
					CharSpacing:    le.charSpacing * scale,
					Color:          first.color,
					LinkURI:        first.linkURI,
				}
				ooxApplySlideRunFonts(&sr, fam, first.fontAscii, first.fontEastAsia)
				runs = append(runs, sr)
			} else {
				for k, it := range ln.items {
					txt := it.text
					if k > 0 {
						gap := it.bounds.Min.X - ln.items[k-1].bounds.Max.X
						if gap > max(it.fontSize*0.22, 1.4) && !strings.HasPrefix(txt, " ") {
							prevR, _ := utf8.DecodeLastRuneInString(ln.items[k-1].text)
							nextR, _ := utf8.DecodeRuneInString(txt)
							if !ooxShouldSuppressAutoSpace(prevR, nextR, gap/max(it.fontSize, 1.0), ln.items[k-1].text, txt) {
								txt = " " + txt
							}
						}
					}
					fam := it.fontFamily
					if fam == "" {
						fam = "Microsoft YaHei"
					}
					endFam = fam
					sz := max(it.fontSize*scale, 6.0)
					endFS = sz
					if it.inlineMath != nil && it.inlineMath.formula != nil {
						runs = append(runs, ooxgo.SlideRun{
							FontSize: sz,
							Math:     it.inlineMath.formula,
						})
						continue
					}
					if it.linkURI != "" {
						usedLinks[it.linkURI] = true
					}
					sr := ooxgo.SlideRun{
						Text:           txt,
						FontSize:       sz,
						Bold:           it.bold,
						ExplicitBold:   true,
						Italic:         it.italic,
						ExplicitItalic: true,
						Underline:      it.underline,
						Strikeout:      it.strikeout,
						Color:          it.color,
						LinkURI:        it.linkURI,
					}
					ooxApplySlideRunFonts(&sr, fam, it.fontAscii, it.fontEastAsia)
					runs = append(runs, sr)
				}
			}
			sp := ooxgo.SlideParagraph{
				Align:              tg.align,
				EastAsianLineBreak: &eaBreakTrue,
				HangingPunct:       true,
				EndParaFontSize:    endFS,
				EndParaFontFamily:  endFam,
				Runs:               runs,
			}
			if li > 0 {
				prevLn := tg.lines[li-1].ln
				pitch := (ln.baselineY - prevLn.baselineY) * scale
				if pitch <= 0 {
					pitch = (ln.bounds.Center().Y - prevLn.bounds.Center().Y) * scale
				}
				minPitch := max(ln.fontSize*scale*0.95, 6.0)
				if pitch >= minPitch && pitch <= max(ln.fontSize*scale*2.8, 60.0) {
					sp.LineSpacingPt = pitch
				}
				if gap := (ln.bounds.Min.Y - prevLn.bounds.Max.Y) * scale; gap > prevLn.fontSize*scale*0.40 {
					extra := min(gap-prevLn.fontSize*scale*0.25, 16.0)
					sp.SpaceBefore = extra * 0.5
					paras[len(paras)-1].SpaceAfter = extra * 0.5
				}
			} else if len(tg.lines) > 1 {
				nextLn := tg.lines[1].ln
				pitch := (nextLn.baselineY - ln.baselineY) * scale
				if pitch <= 0 {
					pitch = (nextLn.bounds.Center().Y - ln.bounds.Center().Y) * scale
				}
				minPitch := max(ln.fontSize*scale*0.95, 6.0)
				if pitch >= minPitch && pitch <= max(ln.fontSize*scale*2.8, 60.0) {
					sp.LineSpacingPt = pitch
				}
			}
			paras = append(paras, sp)
		}
		textVert := ""
		if len(tg.lines) > 0 && len(tg.lines[0].ln.items) > 0 {
			if rd := tg.lines[0].ln.items[0].readDirection; rd == 90 || rd == 270 {
				textVert = "eaVert"
			}
		}
		wrapTrue := true
		return ooxgo.SlideElement{
			Kind:              "textbox",
			Name:              name,
			Bounds:            tb,
			Rotation:          tg.rotation,
			PresetGeometry:    "rect",
			Paragraphs:        paras,
			TextPadding:       [4]float64{0, 0, 0, 0},
			TextVerticalAlign: "top",
			TextDirection:     textVert,
			TextAutoFit:       "norm",
			TextWrap:          &wrapTrue,
		}
	}
	zItems := make([]ooxPPTXZItem, 0, len(ep.paths)+len(ep.images)+len(ep.tables)+len(tGroups)+len(diagGroups)+len(mathFormulas)+len(chartItems))
	for i, p := range ep.paths {
		if pathInGroup[i] || mathPathUsed[i] || chartPathUsed[i] {
			continue
		}
		zItems = append(zItems, ooxPPTXZItem{kind: 0, order: p.order, index: i})
	}
	for i, im := range ep.images {
		zItems = append(zItems, ooxPPTXZItem{kind: 1, order: im.order, index: i})
	}
	for i, et := range ep.tables {
		ord := et.order
		if ord < 0 {
			ord = 0
		}
		zItems = append(zItems, ooxPPTXZItem{kind: 2, order: ord, index: i})
	}
	for i, tg := range tGroups {
		zItems = append(zItems, ooxPPTXZItem{kind: 3, order: tg.minOrder, index: i})
	}
	for i, dg := range diagGroups {
		zItems = append(zItems, ooxPPTXZItem{kind: 4, order: dg.minOrder, index: i})
	}
	for i, mf := range mathFormulas {
		zItems = append(zItems, ooxPPTXZItem{kind: 5, order: mf.order, index: i})
	}
	for i, ch := range chartItems {
		zItems = append(zItems, ooxPPTXZItem{kind: 6, order: ch.order, index: i})
	}
	sort.SliceStable(zItems, func(i, j int) bool {
		if zItems[i].order != zItems[j].order {
			return zItems[i].order < zItems[j].order
		}
		return zItems[i].kind < zItems[j].kind
	})
	for _, zi := range zItems {
		switch zi.kind {
		case 0:
			p := ep.paths[zi.index]
			sb := scaleRect(p.bounds)
			if sameSlideAspect && !p.custom && !p.isLine && p.fill != nil && p.stroke == nil && sb.Width() >= slideW*0.95 && sb.Height() >= slideH*0.95 && slide.Background == nil && len(slide.Elements) == 0 {
				cp := *p.fill
				slide.Background = &cp
				continue
			}
			if p.fill != nil && p.fillRule == gfxgo.FillEvenOdd && p.custom && !p.path.Empty() {
				if imgData, imgFmt, okR := ooxRasterizePathCluster(ctx, ep, []ooxExtractedPath{p}, nil, p.bounds); okR {
					el := slide.AddImage(sb, imgData, imgFmt)
					if strings.EqualFold(imgFmt, "svg") {
						el.SVGData = imgData
					}
					continue
				}
			}
			if el, ok := buildPathElement(p, fmt.Sprintf("Shape %d", len(slide.Elements)+1)); ok {
				cp := el
				slide.Elements = append(slide.Elements, &cp)
			}
		case 1:
			img := ep.images[zi.index]
			ib := scaleRect(img.bounds)
			if ib.Width() < 0.5 || ib.Height() < 0.5 || len(img.data) == 0 {
				continue
			}
			el := slide.AddImage(ib, img.data, img.format)
			if strings.EqualFold(img.format, "svg") {
				el.SVGData = img.data
			}
			el.Rotation = img.rotation
			el.FlipH = img.flipH
			el.FlipV = img.flipV
			if !img.crop.Empty() {
				el.Crop = img.crop
			}
			if img.presetGeom != "" {
				el.PresetGeometry = img.presetGeom
				el.AdjustValues = img.adjustValues
			}
			if img.linkURI != "" {
				el.LinkURI = img.linkURI
				usedLinks[img.linkURI] = true
			}
		case 2:
			et := ep.tables[zi.index]
			nRows := len(et.table.Rows)
			nCols := len(et.table.Columns)
			if nRows == 0 || nCols == 0 {
				continue
			}
			colW := make([]float64, nCols)
			totalW := 0.0
			for c, col := range et.table.Columns {
				w := max(col.Width*ooxPtPerMM*scale, 10.0)
				colW[c] = w
				totalW += w
			}
			rowH := make([]float64, nRows)
			totalH := 0.0
			minRH := math.Inf(1)
			for rIdx, row := range et.table.Rows {
				h := max(row.Height*ooxPtPerMM*scale, 6.0)
				rowH[rIdx] = h
				totalH += h
				if h < minRH {
					minRH = h
				}
			}
			tb := scaleRect(et.framePt)
			if tb.Width() <= 0 || tb.Height() <= 0 {
				tb = gfxgo.RectXYWH(offX+36*scale, offY+36*scale, totalW, totalH)
			}
			if totalH > tb.Height()+1.0 && tb.Height() > 0 && tb.Min.Y+totalH > slideH {
				availH := max(slideH-tb.Min.Y-2.0, 24.0)
				if totalH > availH {
					ratio := availH / totalH
					totalH = 0
					for rIdx := range rowH {
						rowH[rIdx] = max(rowH[rIdx]*ratio, 5.0)
						totalH += rowH[rIdx]
					}
				}
			}
			tb.Max.Y = min(slideH, tb.Min.Y+totalH)
			el := slide.AddTable(tb, colW, rowH)
			el.Table.StyleID = "{2D5ABB26-0587-4C30-8999-92F81FD0307C}"
			el.Table.BandRow = false
			if et.table.Rows[0].Header {
				el.Table.FirstRow = true
			}
			vPad := min(max(1.2*scale, 0.5), max(minRH*0.10, 0.5))
			hPad := min(max(3.0*scale, 1.5), 4.0)
			cellPad := [4]float64{vPad, hPad, vPad, hPad}
			defBorder := et.table.Style.Border
			for rIdx := 0; rIdx < nRows && rIdx < len(et.table.Cells); rIdx++ {
				for cIdx := 0; cIdx < nCols && cIdx < len(et.table.Cells[rIdx]); cIdx++ {
					src := et.table.Cells[rIdx][cIdx]
					dst := &el.Table.Rows[rIdx][cIdx]
					if src.Covered {
						dst.Merged = true
						continue
					}
					dst.RowSpan = max(src.RowSpan, 1)
					dst.ColSpan = max(src.ColSpan, 1)
					dst.Padding = cellPad
					dst.Text = ooxTableCellPlainText(src)
					if bg, ok := ooxParseRGBString(src.Background); ok {
						dst.Fill = &bg
					}
					sides := [4]*TableBorder{src.Borders.Top, src.Borders.Right, src.Borders.Bottom, src.Borders.Left}
					for sIdx, sb := range sides {
						if sb != nil {
							dst.Borders[sIdx] = ooxScaleSceneStroke(ooxTableBorderToSceneStroke(sb, defBorder), scale)
						} else if defBorder.Style != TableBorderNone {
							dst.Borders[sIdx] = ooxScaleSceneStroke(ooxTableBorderToSceneStroke(&defBorder, defBorder), scale)
						}
					}
					switch src.VAlign {
					case TableVAlignTop:
						dst.TextVerticalAlign = "top"
					case TableVAlignBottom:
						dst.TextVerticalAlign = "bottom"
					default:
						dst.TextVerticalAlign = "middle"
					}
					align := src.Content.Layout.Align
					if align == "" {
						align = "left"
					}
					var paras []ooxgo.SlideParagraph
					var curRuns []ooxgo.SlideRun
					cellKeys := et.runEmbedKeys[[2]int{rIdx, cIdx}]
					cellLinks := et.runLinkURIs[[2]int{rIdx, cIdx}]
					for runIdx, run := range src.Content.Runs {
						if run.Text == "" {
							continue
						}
						clr := gfxgo.Black
						if parsed, ok := ooxParseRGBString(run.Format.Color); ok {
							clr = parsed
						}
						sz := run.Format.Size * ooxPtPerMM * scale
						if sz <= 0 {
							sz = max(9.0*scale, 5.5)
						}
						fam := ooxResolveTableFontFamily(et.fontNames, run.Format.Font)
						runEmbed := runIdx < len(cellKeys) && cellKeys[runIdx].has
						runLink := ""
						if runIdx < len(cellLinks) {
							runLink = cellLinks[runIdx]
						}
						if runLink != "" {
							usedLinks[runLink] = true
						}
						parts := strings.Split(run.Text, "\n")
						for pi, part := range parts {
							if pi > 0 {
								paras = append(paras, ooxgo.SlideParagraph{Align: align, EastAsianLineBreak: &eaBreakTrue, HangingPunct: true, LineSpacing: 1.0, Runs: curRuns})
								curRuns = nil
							}
							if part == "" {
								continue
							}
							sr := ooxgo.SlideRun{
								Text:           part,
								FontSize:       sz,
								Bold:           run.Format.Bold,
								ExplicitBold:   true,
								Italic:         run.Format.Italic,
								ExplicitItalic: true,
								Underline:      run.Format.Underline,
								Strikeout:      run.Format.Strikeout,
								Color:          clr,
								LinkURI:        runLink,
							}
							if runEmbed {
								ooxApplySlideRunFonts(&sr, fam, fam, fam)
							} else {
								ooxApplySlideRunFonts(&sr, fam, "", "")
							}
							curRuns = append(curRuns, sr)
						}
					}
					if len(curRuns) > 0 {
						paras = append(paras, ooxgo.SlideParagraph{Align: align, EastAsianLineBreak: &eaBreakTrue, HangingPunct: true, LineSpacing: 1.0, Runs: curRuns})
					}
					if len(paras) > 0 {
						dst.Paragraphs = paras
					}
				}
			}
		case 3:
			tg := tGroups[zi.index]
			el := buildTextBoxElement(tg, fmt.Sprintf("TextBox %d", len(slide.Elements)+1))
			slide.Elements = append(slide.Elements, &el)
		case 4:
			dg := diagGroups[zi.index]
			children := make([]ooxgo.SlideElement, 0, len(dg.pathIdxs)+len(dg.lineIdxs))
			sort.Slice(dg.pathIdxs, func(a, b int) bool {
				return ep.paths[dg.pathIdxs[a]].order < ep.paths[dg.pathIdxs[b]].order
			})
			for idx, pi := range dg.pathIdxs {
				if ch, ok := buildPathElement(ep.paths[pi], fmt.Sprintf("DiagramShape %d", idx+1)); ok {
					children = append(children, ch)
				}
			}
			for idx, li := range dg.lineIdxs {
				le := lines[li]
				rot := 0.0
				if len(le.ln.items) > 0 {
					rot = le.ln.items[0].rotation
				}
				lblAlign := "left"
				for _, pi := range dg.pathIdxs {
					pb := ep.paths[pi].bounds
					if !ep.paths[pi].isLine && ooxRectContainsRect(gfxgo.Rect{Min: gfxgo.Pt(pb.Min.X-2, pb.Min.Y-2), Max: gfxgo.Pt(pb.Max.X+2, pb.Max.Y+2)}, le.ln.bounds, 2.0) {
						lG := le.ln.bounds.Min.X - pb.Min.X
						rG := pb.Max.X - le.ln.bounds.Max.X
						if lG > 2.0 && rG > 2.0 && math.Abs(lG-rG) <= max(pb.Width()*0.15, 6.0) {
							lblAlign = "center"
						} else if lG > pb.Width()*0.30 && rG <= max(pb.Width()*0.18, 8.0) {
							lblAlign = "right"
						}
						break
					}
				}
				tg := textGroup{
					lines:    []pptxLineEntry{le},
					bounds:   le.ln.bounds,
					minOrder: le.ln.minOrder,
					maxOrder: le.ln.maxOrder,
					rotation: rot,
					align:    lblAlign,
				}
				children = append(children, buildTextBoxElement(tg, fmt.Sprintf("DiagramLabel %d", idx+1)))
			}
			if len(children) > 0 {
				slide.AddGroup(scaleRect(dg.bounds), children)
			}
		case 5:
			mf := mathFormulas[zi.index]
			if mf.formula != nil {
				mb := scaleRect(mf.bounds)
				padX := max(4.0*scale, 2.0)
				padY := max(2.0*scale, 1.5)
				mb = gfxgo.Rect{
					Min: gfxgo.Pt(max(0, mb.Min.X-padX), max(0, mb.Min.Y-padY)),
					Max: gfxgo.Pt(min(slideW, mb.Max.X+padX), min(slideH, mb.Max.Y+padY)),
				}
				slide.AddMath(mb, mf.formula)
			}
		case 6:
			ch := chartItems[zi.index]
			if ch.chart != nil {
				cb := scaleRect(ch.bounds)
				if cb.Width() >= 36.0 && cb.Height() >= 24.0 {
					slide.AddChart(cb, ch.chart)
				}
			}
		}
	}
	ocrStartIdx := len(slide.Elements)
	if len(ep.ocrTexts) > 0 {
		ocrLines := ooxClusterTextLinesSorted(ep.ocrTexts)
		for oi, ln := range ocrLines {
			if strings.TrimSpace(ln.text) == "" {
				continue
			}
			ob := scaleRect(ln.bounds)
			if ob.Width() < 4.0 || ob.Height() < 4.0 {
				continue
			}
			sz := max(ln.fontSize*scale, 6.0)
			fam := "Microsoft YaHei"
			if len(ln.items) > 0 && ln.items[0].fontFamily != "" {
				fam = ln.items[0].fontFamily
			}
			sr := ooxgo.SlideRun{
				Text:     ln.text,
				FontSize: sz,
				NoFill:   true,
			}
			ooxApplySlideRunFonts(&sr, fam, "", "")
			wrapFalse := false
			el := ooxgo.SlideElement{
				Kind:              "textbox",
				Name:              fmt.Sprintf("OCRText %d", oi+1),
				Bounds:            ob,
				PresetGeometry:    "rect",
				TextPadding:       [4]float64{0, 0, 0, 0},
				TextVerticalAlign: "top",
				TextWrap:          &wrapFalse,
				Paragraphs: []ooxgo.SlideParagraph{{
					Align:             "left",
					EndParaFontSize:   sz,
					EndParaFontFamily: fam,
					Runs:              []ooxgo.SlideRun{sr},
				}},
			}
			slide.Elements = append(slide.Elements, &el)
		}
	}
	var layoutIdxs []int
	for i := 0; i < ocrStartIdx; i++ {
		el := slide.Elements[i]
		if math.Abs(el.Rotation) > 0.5 || el.Bounds.Empty() {
			continue
		}
		if el.Bounds.Width() >= slideW*0.85 && el.Bounds.Height() >= slideH*0.85 {
			continue
		}
		if el.Kind == "textbox" || el.Kind == "table" || el.Kind == "image" || (el.Kind == "shape" && el.Stroke != nil && !el.IsConnector) {
			layoutIdxs = append(layoutIdxs, i)
		}
	}
	sort.SliceStable(layoutIdxs, func(a, b int) bool {
		return slide.Elements[layoutIdxs[a]].Bounds.Min.Y < slide.Elements[layoutIdxs[b]].Bounds.Min.Y
	})
	shifted := make([]bool, len(slide.Elements))
	for i := 0; i+1 < len(layoutIdxs); i++ {
		elA := slide.Elements[layoutIdxs[i]]
		for j := i + 1; j < len(layoutIdxs); j++ {
			elB := slide.Elements[layoutIdxs[j]]
			if elB.Bounds.Min.Y >= elA.Bounds.Max.Y {
				break
			}
			if elA.Kind == "shape" && elB.Kind == "textbox" && ooxRectContainsRect(elA.Bounds, elB.Bounds, 4.0) {
				continue
			}
			if elA.Kind == "image" && elB.Kind == "textbox" && ooxRectContainsRect(elA.Bounds, elB.Bounds, 4.0) {
				continue
			}
			hOv := min(elA.Bounds.Max.X, elB.Bounds.Max.X) - max(elA.Bounds.Min.X, elB.Bounds.Min.X)
			if hOv <= min(elA.Bounds.Width(), elB.Bounds.Width())*0.30 {
				continue
			}
			vOv := elA.Bounds.Max.Y - elB.Bounds.Min.Y
			if vOv <= 0.5 {
				continue
			}
			if elA.Kind == "textbox" && !shifted[layoutIdxs[i]] && vOv <= 8.0 && elA.Bounds.Height()-vOv >= 8.0 {
				elA.Bounds.Max.Y = elB.Bounds.Min.Y - 0.5
			} else if (elA.Kind == "table" || elA.Kind == "image" || shifted[layoutIdxs[i]]) && elB.Kind == "textbox" && vOv <= 18.0 && elB.Bounds.Max.Y+vOv+2.0 <= slideH {
				shift := vOv + 2.0
				elB.Bounds.Min.Y += shift
				elB.Bounds.Max.Y += shift
				shifted[layoutIdxs[j]] = true
			}
		}
	}
	for _, lk := range ep.links {
		uri := strings.TrimSpace(lk.URI)
		if uri == "" || usedLinks[uri] || lk.Box.W <= 0 || lk.Box.H <= 0 {
			continue
		}
		lb := scaleRect(gfxgo.RectXYWH((lk.Box.X-ep.originX)*ooxPtPerMM, (lk.Box.Y-ep.originY)*ooxPtPerMM, lk.Box.W*ooxPtPerMM, lk.Box.H*ooxPtPerMM))
		el := slide.AddShape("rect", lb, nil, nil)
		el.LinkURI = uri
	}
	for _, cm := range ep.comments {
		if strings.TrimSpace(cm.text) == "" {
			continue
		}
		pos := gfxgo.Pt(offX+cm.bounds.Min.X*scale, offY+cm.bounds.Min.Y*scale)
		sc := slide.AddComment(cm.author, cm.text, pos)
		if sc != nil {
			if normDate := ooxNormalizeISODateTime(cm.date); normDate != "" {
				sc.Date = normDate
			}
		}
	}
}

// ooxApplyMergeBorders 为合并单元格区域内全部从属格补齐外围边框与背景填充，防止Excel导出断线
// 入参: sh 目标工作表, r0 起始行, c0 起始列, r1 结束行, c1 结束列, base 主单元格样式
func ooxApplyMergeBorders(sh *ooxgo.Sheet, r0, c0, r1, c1 int, base *ooxgo.CellStyle) {
	if sh == nil || base == nil || (r0 == r1 && c0 == c1) {
		return
	}
	for r := r0; r <= r1; r++ {
		for c := c0; c <= c1; c++ {
			if r == r0 && c == c0 {
				continue
			}
			sub := *base
			sub.Borders = [4]*ooxgo.CellBorder{}
			if r == r0 {
				sub.Borders[0] = base.Borders[0]
			}
			if c == c1 {
				sub.Borders[1] = base.Borders[1]
			}
			if r == r1 {
				sub.Borders[2] = base.Borders[2]
			}
			if c == c0 {
				sub.Borders[3] = base.Borders[3]
			}
			sh.SetCellStyle(r, c, &sub)
		}
	}
}

// ooxWriteInvoiceSheet 将OFD电子发票结构化字段与货物明细写入“发票明细”工作表（带边框补全、货币百分比格式、SUM汇总公式与横向适应页宽打印）
// 入参: wb 目标工作簿, invoices 发票列表
// 返回: error 列宽设置错误
func ooxWriteInvoiceSheet(wb *ooxgo.Workbook, invoices []Invoice) error {
	sh := wb.AddSheet("发票明细")
	sh.PageSetup.Landscape = true
	sh.PageSetup.FitToPage = true
	sh.PageSetup.FitToWidth = 1
	sh.PageSetup.FitToHeight = 0
	sh.PageSetup.PrintGridLines = true
	sh.PageSetup.HorizontalCentered = true
	headerBg := gfxgo.Color{R: 0.89, G: 0.93, B: 0.98, A: 1}
	titleBg := gfxgo.Color{R: 0.22, G: 0.36, B: 0.58, A: 1}
	sumBg := gfxgo.Color{R: 0.94, G: 0.96, B: 0.99, A: 1}
	white := gfxgo.White
	borderClr := gfxgo.Color{R: 0.72, G: 0.76, B: 0.82, A: 1}
	thin := &ooxgo.CellBorder{Style: "thin", Color: &borderClr}
	allBorders := [4]*ooxgo.CellBorder{thin, thin, thin, thin}
	titleStyle := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 12, Bold: true, FontColor: &white, FillColor: &titleBg, Align: "center", VerticalAlign: "center", Borders: allBorders}
	headerStyle := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 10, Bold: true, FillColor: &headerBg, Align: "center", VerticalAlign: "center", Borders: allBorders}
	labelStyle := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 10, Bold: true, FillColor: &headerBg, Align: "left", VerticalAlign: "center", Borders: allBorders}
	cellStyle := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 10, VerticalAlign: "center", WrapText: true, Borders: allBorders}
	numStyle := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 10, Align: "right", VerticalAlign: "center", Borders: allBorders}
	moneyStyle := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 10, Align: "right", VerticalAlign: "center", NumberFormat: "¥#,##0.00", Borders: allBorders}
	sumLabelStyle := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 10, Bold: true, FillColor: &sumBg, Align: "center", VerticalAlign: "center", Borders: allBorders}
	sumMoneyStyle := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 10, Bold: true, FillColor: &sumBg, Align: "right", VerticalAlign: "center", NumberFormat: "¥#,##0.00", Borders: allBorders}
	row := 0
	setText := func(r, c int, val string, st *ooxgo.CellStyle) {
		sh.SetCellValue(r, c, val)
		sh.SetCellStyle(r, c, st)
	}
	setNumOrText := func(r, c int, val string, asMoney bool) *ooxgo.CellStyle {
		if fv, numFmt, ok := ooxParseNumericString(val); ok {
			sh.SetCellValue(r, c, fv)
			if asMoney {
				st := *moneyStyle
				if numFmt != "" && (strings.HasPrefix(numFmt, "¥") || strings.HasPrefix(numFmt, "$") || strings.HasPrefix(numFmt, "€") || strings.HasPrefix(numFmt, "£")) {
					st.NumberFormat = numFmt
				}
				sh.SetCellStyle(r, c, &st)
				return &st
			}
			st := *numStyle
			if numFmt != "" {
				st.NumberFormat = numFmt
			}
			sh.SetCellStyle(r, c, &st)
			return &st
		}
		sh.SetCellValue(r, c, val)
		sh.SetCellStyle(r, c, cellStyle)
		return cellStyle
	}
	for idx, inv := range invoices {
		if idx > 0 {
			row++
		}
		title := "电子发票明细"
		if inv.Kind != "" {
			title = title + "（" + inv.Kind + "）"
		}
		setText(row, 0, title, titleStyle)
		_ = sh.MergeCells(row, 0, row, 7)
		ooxApplyMergeBorders(sh, row, 0, row, 7, titleStyle)
		sh.SetRowHeight(row, 24)
		row++
		kvPairs := [][4]string{
			{"发票代码", inv.Code, "发票号码", inv.Number},
			{"开票日期", inv.Date, "价税合计", inv.TotalAmount},
			{"合计金额", inv.Amount, "合计税额", inv.TaxAmount},
			{"购买方名称", inv.Buyer.Name, "购买方税号", inv.Buyer.TaxID},
			{"购买方地址电话", strings.TrimSpace(inv.Buyer.Address + " " + inv.Buyer.Phone), "购买方开户行账号", strings.TrimSpace(inv.Buyer.Bank + " " + inv.Buyer.Account)},
			{"销售方名称", inv.Seller.Name, "销售方税号", inv.Seller.TaxID},
			{"销售方地址电话", strings.TrimSpace(inv.Seller.Address + " " + inv.Seller.Phone), "销售方开户行账号", strings.TrimSpace(inv.Seller.Bank + " " + inv.Seller.Account)},
		}
		for _, kv := range kvPairs {
			setText(row, 0, kv[0], labelStyle)
			var leftSt *ooxgo.CellStyle
			if kv[0] == "合计金额" {
				leftSt = setNumOrText(row, 1, kv[1], true)
			} else {
				setText(row, 1, kv[1], cellStyle)
				leftSt = cellStyle
			}
			_ = sh.MergeCells(row, 1, row, 3)
			ooxApplyMergeBorders(sh, row, 1, row, 3, leftSt)
			setText(row, 4, kv[2], labelStyle)
			var rightSt *ooxgo.CellStyle
			if kv[2] == "价税合计" || kv[2] == "合计税额" {
				rightSt = setNumOrText(row, 5, kv[3], true)
			} else {
				setText(row, 5, kv[3], cellStyle)
				rightSt = cellStyle
			}
			_ = sh.MergeCells(row, 5, row, 7)
			ooxApplyMergeBorders(sh, row, 5, row, 7, rightSt)
			sh.SetRowHeight(row, 20)
			row++
		}
		if inv.Remarks != "" {
			setText(row, 0, "备注", labelStyle)
			setText(row, 1, inv.Remarks, cellStyle)
			_ = sh.MergeCells(row, 1, row, 7)
			ooxApplyMergeBorders(sh, row, 1, row, 7, cellStyle)
			sh.SetRowHeight(row, 20)
			row++
		}
		if len(inv.Items) > 0 {
			headers := []string{"项目名称", "规格型号", "单位", "数量", "单价", "金额", "税率", "税额"}
			for c, h := range headers {
				setText(row, c, h, headerStyle)
			}
			sh.SetRowHeight(row, 20)
			row++
			itemStart := row + 1
			for _, item := range inv.Items {
				setText(row, 0, item.Name, cellStyle)
				setText(row, 1, item.Specification, cellStyle)
				setText(row, 2, item.Unit, cellStyle)
				setNumOrText(row, 3, item.Quantity, false)
				setNumOrText(row, 4, item.UnitPrice, true)
				setNumOrText(row, 5, item.Amount, true)
				setNumOrText(row, 6, item.TaxRate, false)
				setNumOrText(row, 7, item.TaxAmount, true)
				sh.SetRowHeight(row, 19)
				row++
			}
			itemEnd := row
			setText(row, 0, "明细合计", sumLabelStyle)
			_ = sh.MergeCells(row, 0, row, 4)
			ooxApplyMergeBorders(sh, row, 0, row, 4, sumLabelStyle)
			sh.SetCellFormula(row, 5, fmt.Sprintf("SUM(F%d:F%d)", itemStart, itemEnd))
			sh.SetCellStyle(row, 5, sumMoneyStyle)
			setText(row, 6, "", sumLabelStyle)
			sh.SetCellFormula(row, 7, fmt.Sprintf("SUM(H%d:H%d)", itemStart, itemEnd))
			sh.SetCellStyle(row, 7, sumMoneyStyle)
			sh.SetRowHeight(row, 20)
			row++
		}
	}
	colWidths := []float64{130, 90, 50, 65, 95, 95, 60, 95}
	for c, w := range colWidths {
		if err := sh.SetColWidthPt(c, w); err != nil {
			return err
		}
	}
	return nil
}

// ooxWriteTableToSheet 将结构化表格精确写入XLSX工作表，保留合并格完整边框、显式换行行高、编号列保护、富文本、真实字族与日期会计格式
// 入参: sh 目标工作表, et 提取表格结构, startRow 起始零基行号, skipHeaderRows 需跳过的续表重复表头行数, anchors 累计行坐标锚点切片指针
// 返回: int 写入后的下一行号, error 列宽设置错误
func ooxWriteTableToSheet(sh *ooxgo.Sheet, et ooxExportTable, startRow int, skipHeaderRows int, anchors *[]ooxXLSXRowAnchor) (int, error) {
	tbl := et.table
	nCols := len(tbl.Columns)
	colWidths := make([]float64, nCols)
	for c, col := range tbl.Columns {
		wPt := min(max(col.Width*ooxPtPerMM, 42.0), 380.0)
		colWidths[c] = wPt
		if prev, ok := sh.ColWidths[c]; !ok || wPt > prev {
			if err := sh.SetColWidthPt(c, wPt); err != nil {
				return 0, err
			}
		}
	}
	textOnlyCols := make([]bool, nCols)
	hdrCheckRows := min(2, len(tbl.Cells))
	for rIdx := 0; rIdx < hdrCheckRows; rIdx++ {
		if rIdx > 0 && rIdx < len(tbl.Rows) && !tbl.Rows[rIdx].Header {
			break
		}
		for cIdx, cell := range tbl.Cells[rIdx] {
			if cIdx >= nCols || cell.Covered {
				continue
			}
			if ooxIsTextOnlyTableHeader(ooxTableCellPlainText(cell)) {
				cs := max(cell.ColSpan, 1)
				for k := 0; k < cs && cIdx+k < nCols; k++ {
					textOnlyCols[cIdx+k] = true
				}
			}
		}
	}
	defBorder := tbl.Style.Border
	rowStart := 0
	if skipHeaderRows > 0 && skipHeaderRows < len(tbl.Rows) {
		rowStart = skipHeaderRows
	}
	var relocatedCells map[int]TableCell
	var relocatedOrigRow map[int]int
	if rowStart > 0 {
		for origR := 0; origR < rowStart && origR < len(tbl.Cells); origR++ {
			for cIdx, cell := range tbl.Cells[origR] {
				if cell.Covered {
					continue
				}
				origRS := max(cell.RowSpan, 1)
				if origR+origRS <= rowStart {
					continue
				}
				newRS := min(origR+origRS, len(tbl.Rows)) - rowStart
				if newRS <= 0 {
					continue
				}
				rc := cell
				rc.Covered = false
				rc.RowSpan = newRS
				if relocatedCells == nil {
					relocatedCells = make(map[int]TableCell)
					relocatedOrigRow = make(map[int]int)
				}
				relocatedCells[cIdx] = rc
				relocatedOrigRow[cIdx] = origR
			}
		}
	}
	minRowH := make([]float64, len(tbl.Rows))
	for rIdx := rowStart; rIdx < len(tbl.Rows); rIdx++ {
		minRowH[rIdx] = max(tbl.Rows[rIdx].Height*ooxPtPerMM, 16.0)
	}
	outR := startRow
	curY := et.framePt.Min.Y
	for rIdx := 0; rIdx < rowStart && rIdx < len(tbl.Rows); rIdx++ {
		curY += tbl.Rows[rIdx].Height * ooxPtPerMM
	}
	for rIdx := rowStart; rIdx < len(tbl.Rows); rIdx++ {
		rowH := minRowH[rIdx]
		if rIdx < len(tbl.Cells) {
			for cIdx, cell := range tbl.Cells[rIdx] {
				srcRow := rIdx
				if rIdx == rowStart && len(relocatedCells) > 0 {
					if rc, ok := relocatedCells[cIdx]; ok {
						cell = rc
						srcRow = relocatedOrigRow[cIdx]
					}
				}
				if cell.Covered {
					continue
				}
				rs := min(max(cell.RowSpan, 1), len(tbl.Rows)-rIdx)
				cs := max(cell.ColSpan, 1)
				borders := [4]*ooxgo.CellBorder{
					ooxTableBorderToExcel(cell.Borders.Top, defBorder),
					ooxTableBorderToExcel(cell.Borders.Right, defBorder),
					ooxTableBorderToExcel(cell.Borders.Bottom, defBorder),
					ooxTableBorderToExcel(cell.Borders.Left, defBorder),
				}
				st := &ooxgo.CellStyle{
					FontFamily:    "Microsoft YaHei",
					FontSize:      10,
					VerticalAlign: "center",
					WrapText:      true,
					Borders:       borders,
				}
				switch cell.VAlign {
				case TableVAlignTop:
					st.VerticalAlign = "top"
				case TableVAlignBottom:
					st.VerticalAlign = "bottom"
				}
				if bg, ok := ooxParseRGBString(cell.Background); ok {
					st.FillColor = &bg
				}
				var richRuns []ooxgo.CellRichRun
				var firstRun ooxgo.CellRichRun
				hasFirstRun := false
				multiStyle := false
				for _, run := range cell.Content.Runs {
					if run.Text == "" {
						continue
					}
					fam := ooxResolveTableFontFamily(et.fontNames, run.Format.Font)
					sz := run.Format.Size * ooxPtPerMM
					if sz <= 0 {
						sz = 10
					}
					var fc *gfxgo.Color
					if parsed, ok := ooxParseRGBString(run.Format.Color); ok {
						cp := parsed
						fc = &cp
					}
					rr := ooxgo.CellRichRun{
						Text:       run.Text,
						FontFamily: fam,
						FontSize:   sz,
						Bold:       run.Format.Bold,
						Italic:     run.Format.Italic,
						Underline:  run.Format.Underline,
						Strikeout:  run.Format.Strikeout,
						Color:      fc,
					}
					if !hasFirstRun {
						firstRun = rr
						hasFirstRun = true
						st.FontFamily = firstRun.FontFamily
						st.FontSize = firstRun.FontSize
						st.Bold = firstRun.Bold
						st.Italic = firstRun.Italic
						st.Underline = firstRun.Underline
						st.Strikeout = firstRun.Strikeout
						st.FontColor = firstRun.Color
						continue
					}
					if !multiStyle {
						sameColor := (firstRun.Color == nil && rr.Color == nil) || (firstRun.Color != nil && rr.Color != nil && *firstRun.Color == *rr.Color)
						if firstRun.FontFamily != rr.FontFamily || math.Abs(firstRun.FontSize-rr.FontSize) > 0.2 || firstRun.Bold != rr.Bold || firstRun.Italic != rr.Italic || firstRun.Underline != rr.Underline || firstRun.Strikeout != rr.Strikeout || !sameColor {
							multiStyle = true
						}
					}
				}
				if multiStyle {
					richRuns = make([]ooxgo.CellRichRun, 0, len(cell.Content.Runs))
					for _, run := range cell.Content.Runs {
						if run.Text == "" {
							continue
						}
						fam := ooxResolveTableFontFamily(et.fontNames, run.Format.Font)
						sz := run.Format.Size * ooxPtPerMM
						if sz <= 0 {
							sz = 10
						}
						var fc *gfxgo.Color
						if parsed, ok := ooxParseRGBString(run.Format.Color); ok {
							cp := parsed
							fc = &cp
						}
						richRuns = append(richRuns, ooxgo.CellRichRun{
							Text:       run.Text,
							FontFamily: fam,
							FontSize:   sz,
							Bold:       run.Format.Bold,
							Italic:     run.Format.Italic,
							Underline:  run.Format.Underline,
							Strikeout:  run.Format.Strikeout,
							Color:      fc,
						})
					}
				}
				if cell.Content.Layout.Align != "" {
					st.Align = cell.Content.Layout.Align
				}
				text := ooxTableCellPlainText(cell)
				if !multiStyle && text == "" && st.FillColor == nil && rs == 1 && cs == 1 && borders[0] == nil && borders[1] == nil && borders[2] == nil && borders[3] == nil {
					continue
				}
				skipNum := cIdx < nCols && textOnlyCols[cIdx] && !strings.ContainsAny(text, "¥￥$€£%‰")
				if !skipNum && ooxIsClauseToken(text) {
					skipNum = true
				}
				if multiStyle {
					sh.SetCellRichText(outR, cIdx, richRuns)
				} else if tm, dateFmt, ok := ooxParseDateString(text); ok {
					sh.SetCellValue(outR, cIdx, tm)
					st.NumberFormat = dateFmt
				} else if !skipNum {
					if fv, numFmt, ok := ooxParseNumericString(text); ok {
						sh.SetCellValue(outR, cIdx, fv)
						if numFmt != "" {
							st.NumberFormat = numFmt
						}
						if st.Align == "" {
							st.Align = "right"
						}
					} else {
						sh.SetCellValue(outR, cIdx, text)
					}
				} else {
					sh.SetCellValue(outR, cIdx, text)
				}
				sh.SetCellStyle(outR, cIdx, st)
				if cellLinks := et.runLinkURIs[[2]int{srcRow, cIdx}]; len(cellLinks) > 0 {
					cellLinkURI := ""
					for _, u := range cellLinks {
						if u != "" {
							cellLinkURI = u
							break
						}
					}
					if cellLinkURI != "" {
						if strings.HasPrefix(cellLinkURI, "#") {
							sh.SetInternalLink(outR, cIdx, strings.TrimPrefix(cellLinkURI, "#"), "")
						} else {
							sh.SetHyperlink(outR, cIdx, cellLinkURI, "")
						}
					}
				}
				if rs > 1 || cs > 1 {
					_ = sh.MergeCells(outR, cIdx, outR+rs-1, cIdx+cs-1)
					ooxApplyMergeBorders(sh, outR, cIdx, outR+rs-1, cIdx+cs-1, st)
				}
				if len(et.cellImages) > 0 {
					for _, ci := range et.cellImages[[2]int{srcRow, cIdx}] {
						if len(ci.data) == 0 {
							continue
						}
						sh.AddImage(ooxgo.SheetImage{
							Data:           ci.data,
							Format:         ci.format,
							FromCol:        cIdx,
							FromRow:        outR,
							FromColOff:     2.0,
							FromRowOff:     2.0,
							Width:          max(ci.bounds.Width(), 4.0),
							Height:         max(ci.bounds.Height(), 4.0),
							OneCell:        true,
							Rotation:       ci.rotation,
							FlipH:          ci.flipH,
							FlipV:          ci.flipV,
							Crop:           ci.crop,
							PresetGeometry: ci.presetGeom,
						})
					}
				}
				estW := ooxEstimateExcelColWidthPt(text, st.FontSize)
				if cs == 1 && cIdx < len(colWidths) && estW > colWidths[cIdx] && estW <= 260.0 {
					colWidths[cIdx] = estW
					if prev, ok := sh.ColWidths[cIdx]; !ok || estW > prev {
						if err := sh.SetColWidthPt(cIdx, estW); err != nil {
							return 0, err
						}
					}
				}
				spanW := 0.0
				for k := 0; k < cs && cIdx+k < nCols; k++ {
					spanW += max(colWidths[cIdx+k], sh.ColWidths[cIdx+k])
				}
				needH := ooxEstimateExcelWrappedHeightPt(text, st.FontSize, spanW)
				if rs == 1 {
					if needH > rowH {
						rowH = needH
					}
				} else {
					curSpanH := rowH
					for dr := 1; dr < rs && rIdx+dr < len(minRowH); dr++ {
						curSpanH += minRowH[rIdx+dr]
					}
					if needH > curSpanH {
						extra := (needH - curSpanH) / float64(rs)
						rowH += extra
						for dr := 1; dr < rs && rIdx+dr < len(minRowH); dr++ {
							minRowH[rIdx+dr] += extra
						}
					}
				}
			}
		}
		sh.SetRowHeight(outR, rowH)
		if anchors != nil {
			*anchors = append(*anchors, ooxXLSXRowAnchor{row: outR, minY: curY, maxY: curY + rowH})
		}
		curY += rowH
		outR++
	}
	return outR, nil
}

// ooxWriteLinesToSheet 采用区间投影与左中右多锚点列聚类将非表格视觉行高保真写入XLSX工作表，自动合并跨列大标题并统一列格式
// 入参: sh 目标工作表, lines 页面视觉行切片, startRow 起始零基行号, pageW 页面宽pt, hintCols 已知参考列数, anchors 累计行坐标锚点切片指针
// 返回: int 写入后的下一行号, error 列宽设置错误
func ooxWriteLinesToSheet(sh *ooxgo.Sheet, lines []ooxVisualLine, startRow int, pageW float64, hintCols int, anchors *[]ooxXLSXRowAnchor) (int, error) {
	if len(lines) == 0 {
		return startRow, nil
	}
	rowSpans := make([][]ooxSheetSpan, len(lines))
	avgFS := 0.0
	fsCnt := 0
	for li, ln := range lines {
		if len(ln.items) == 0 {
			continue
		}
		if ln.fontSize > 0 {
			avgFS += ln.fontSize
			fsCnt++
		}
		var spans []ooxSheetSpan
		var cur ooxSheetSpan
		var curBuf strings.Builder
		flushSpan := func() {
			if txt := strings.TrimSpace(curBuf.String()); txt != "" {
				cur.text = txt
				cur.centerX = 0.5 * (cur.minX + cur.maxX)
				spans = append(spans, cur)
			}
			cur = ooxSheetSpan{}
			curBuf.Reset()
		}
		for k, it := range ln.items {
			if k > 0 {
				gap := it.bounds.Min.X - ln.items[k-1].bounds.Max.X
				colThreshold := max(it.fontSize*1.35, 14.0)
				if gap >= colThreshold {
					flushSpan()
				} else if gap > max(it.fontSize*0.28, 2.0) && !strings.HasSuffix(curBuf.String(), " ") && !strings.HasPrefix(it.text, " ") {
					curBuf.WriteByte(' ')
				}
			}
			if len(cur.items) == 0 {
				cur.minX = it.bounds.Min.X
				cur.maxX = it.bounds.Max.X
				cur.fontSize = it.fontSize
			} else {
				cur.minX = min(cur.minX, it.bounds.Min.X)
				cur.maxX = max(cur.maxX, it.bounds.Max.X)
			}
			cur.items = append(cur.items, it)
			curBuf.WriteString(it.text)
		}
		flushSpan()
		rowSpans[li] = spans
	}
	if fsCnt > 0 {
		avgFS /= float64(fsCnt)
	} else {
		avgFS = 10.0
	}
	isTitleRow := make([]bool, len(lines))
	multiSpanRows := 0
	dataMinX, dataMaxX := math.Inf(1), math.Inf(-1)
	for _, spans := range rowSpans {
		if len(spans) >= 2 {
			multiSpanRows++
			for _, sp := range spans {
				dataMinX = min(dataMinX, sp.minX)
				dataMaxX = max(dataMaxX, sp.maxX)
			}
		}
	}
	if !finite(dataMinX) {
		dataMinX = 0
		dataMaxX = pageW
	}
	for li, spans := range rowSpans {
		if len(spans) != 1 {
			continue
		}
		sp := spans[0]
		bigFont := sp.fontSize >= avgFS*1.25
		centeredPage := pageW > 0 && math.Abs(sp.centerX-pageW*0.5) <= max(pageW*0.08, 20.0) && sp.minX > pageW*0.10
		centeredData := dataMaxX > dataMinX+60 && math.Abs(sp.centerX-0.5*(dataMinX+dataMaxX)) <= max((dataMaxX-dataMinX)*0.10, 20.0)
		if (multiSpanRows > 0 || hintCols >= 2) && (bigFont || centeredPage || centeredData) {
			isTitleRow[li] = true
		}
	}
	type colCluster struct {
		minX, maxX            float64
		leftSum, midSum       float64
		rightSum              float64
		leftAnchor, midAnchor float64
		rightAnchor           float64
		count                 int
	}
	type ivEntry struct {
		minX, maxX, midX float64
	}
	var allIVs []ivEntry
	for li, spans := range rowSpans {
		if isTitleRow[li] {
			continue
		}
		for _, sp := range spans {
			allIVs = append(allIVs, ivEntry{minX: sp.minX, maxX: sp.maxX, midX: sp.centerX})
		}
	}
	sort.Slice(allIVs, func(i, j int) bool {
		if allIVs[i].minX != allIVs[j].minX {
			return allIVs[i].minX < allIVs[j].minX
		}
		return allIVs[i].maxX < allIVs[j].maxX
	})
	var clusters []colCluster
	projTol := max(avgFS*0.35, 3.0)
	for _, iv := range allIVs {
		placed := false
		if len(clusters) > 0 {
			last := &clusters[len(clusters)-1]
			if iv.minX <= last.maxX+projTol {
				last.minX = min(last.minX, iv.minX)
				last.maxX = max(last.maxX, iv.maxX)
				last.leftSum += iv.minX
				last.midSum += iv.midX
				last.rightSum += iv.maxX
				last.count++
				placed = true
			}
		}
		if !placed {
			clusters = append(clusters, colCluster{
				minX:     iv.minX,
				maxX:     iv.maxX,
				leftSum:  iv.minX,
				midSum:   iv.midX,
				rightSum: iv.maxX,
				count:    1,
			})
		}
	}
	for i := range clusters {
		inv := 1.0 / float64(clusters[i].count)
		clusters[i].leftAnchor = clusters[i].leftSum * inv
		clusters[i].midAnchor = clusters[i].midSum * inv
		clusters[i].rightAnchor = clusters[i].rightSum * inv
	}
	nCols := max(len(clusters), max(hintCols, 1))
	row := startRow
	colMaxW := make(map[int]float64)
	type writtenRowText struct {
		rowIdx   int
		colIdx   int
		colSpan  int
		text     string
		fontSize float64
		baseH    float64
	}
	var writtenRows []writtenRowText
	for li, spans := range rowSpans {
		if len(spans) == 0 {
			continue
		}
		if isTitleRow[li] && nCols > 1 {
			sp := spans[0]
			first := sp.items[0]
			fam := first.fontFamily
			if fam == "" {
				fam = "Microsoft YaHei"
			}
			clr := first.color
			st := &ooxgo.CellStyle{
				FontFamily:    fam,
				FontSize:      max(first.fontSize, 8.0),
				Bold:          first.bold,
				Italic:        first.italic,
				Underline:     first.underline,
				Strikeout:     first.strikeout,
				FontColor:     &clr,
				Align:         "center",
				VerticalAlign: "center",
				WrapText:      true,
			}
			sh.SetCellValue(row, 0, sp.text)
			sh.SetCellStyle(row, 0, st)
			_ = sh.MergeCells(row, 0, row, nCols-1)
			baseH := max(lines[li].fontSize*1.55, 20.0)
			sh.SetRowHeight(row, baseH)
			writtenRows = append(writtenRows, writtenRowText{rowIdx: row, colIdx: 0, colSpan: nCols, text: sp.text, fontSize: st.FontSize, baseH: baseH})
			if anchors != nil {
				*anchors = append(*anchors, ooxXLSXRowAnchor{row: row, minY: lines[li].bounds.Min.Y, maxY: lines[li].bounds.Max.Y})
			}
			row++
			continue
		}
		lastCol := -1
		baseRowH := max(lines[li].fontSize*1.5, 18.0)
		for _, sp := range spans {
			bestCol := 0
			if len(clusters) > 0 {
				bestScore := math.Inf(1)
				for ci, cl := range clusters {
					ov := min(sp.maxX, cl.maxX) - max(sp.minX, cl.minX)
					spanW := max(sp.maxX-sp.minX, 1.0)
					anchorDist := min(math.Abs(sp.minX-cl.leftAnchor), min(math.Abs(sp.centerX-cl.midAnchor), math.Abs(sp.maxX-cl.rightAnchor)))
					var score float64
					if ov > 0 {
						score = anchorDist - (ov/spanW)*100.0
					} else {
						gap := max(cl.minX-sp.maxX, sp.minX-cl.maxX)
						score = 1000.0 + gap + anchorDist
					}
					if score < bestScore {
						bestScore = score
						bestCol = ci
					}
				}
			}
			if bestCol <= lastCol {
				bestCol = lastCol + 1
			}
			lastCol = bestCol
			first := sp.items[0]
			fam := first.fontFamily
			if fam == "" {
				fam = "Microsoft YaHei"
			}
			clr := first.color
			firstSize := max(first.fontSize, 8.0)
			st := &ooxgo.CellStyle{
				FontFamily:    fam,
				FontSize:      firstSize,
				Bold:          first.bold,
				Italic:        first.italic,
				Underline:     first.underline,
				Strikeout:     first.strikeout,
				FontColor:     &clr,
				VerticalAlign: "center",
				WrapText:      true,
			}
			var richRuns []ooxgo.CellRichRun
			multiStyle := false
			linkURI := first.linkURI
			if len(sp.items) > 1 {
				for k := 1; k < len(sp.items); k++ {
					it := sp.items[k]
					if linkURI == "" && it.linkURI != "" {
						linkURI = it.linkURI
					}
					if !multiStyle {
						ifam := it.fontFamily
						if ifam == "" {
							ifam = "Microsoft YaHei"
						}
						if fam != ifam || math.Abs(firstSize-max(it.fontSize, 8.0)) > 0.2 || first.bold != it.bold || first.italic != it.italic || first.underline != it.underline || first.strikeout != it.strikeout || clr != it.color {
							multiStyle = true
						}
					}
				}
				if multiStyle {
					richRuns = make([]ooxgo.CellRichRun, 0, len(sp.items))
					for k, it := range sp.items {
						txt := it.text
						if k > 0 && it.bounds.Min.X-sp.items[k-1].bounds.Max.X > max(it.fontSize*0.22, 1.4) && !strings.HasPrefix(txt, " ") {
							prevR, _ := utf8.DecodeLastRuneInString(sp.items[k-1].text)
							nextR, _ := utf8.DecodeRuneInString(txt)
							if !ooxShouldSuppressAutoSpace(prevR, nextR, (it.bounds.Min.X-sp.items[k-1].bounds.Max.X)/max(it.fontSize, 1.0), sp.items[k-1].text, txt) {
								txt = " " + txt
							}
						}
						ic := it.color
						ifam := it.fontFamily
						if ifam == "" {
							ifam = "Microsoft YaHei"
						}
						richRuns = append(richRuns, ooxgo.CellRichRun{
							Text:       txt,
							FontFamily: ifam,
							FontSize:   max(it.fontSize, 8.0),
							Bold:       it.bold,
							Italic:     it.italic,
							Underline:  it.underline,
							Strikeout:  it.strikeout,
							Color:      &ic,
						})
					}
				}
			}
			skipClause := ooxIsClauseToken(sp.text)
			isNumericCell := false
			if multiStyle {
				sh.SetCellRichText(row, bestCol, richRuns)
			} else if tm, dateFmt, ok := ooxParseDateString(sp.text); ok {
				sh.SetCellValue(row, bestCol, tm)
				st.NumberFormat = dateFmt
			} else if !skipClause {
				if fv, numFmt, ok := ooxParseNumericString(sp.text); ok {
					sh.SetCellValue(row, bestCol, fv)
					if numFmt != "" {
						st.NumberFormat = numFmt
					}
					st.Align = "right"
					isNumericCell = true
				} else {
					sh.SetCellValue(row, bestCol, sp.text)
				}
			} else {
				sh.SetCellValue(row, bestCol, sp.text)
			}
			if !isNumericCell && st.Align == "" {
				spW := sp.maxX - sp.minX
				if len(spans) == 1 && pageW > 0 {
					if spW < pageW*0.75 && math.Abs(sp.centerX-pageW*0.5) <= max(pageW*0.06, 12.0) && sp.minX > pageW*0.10 {
						st.Align = "center"
					} else if spW < pageW*0.55 && sp.minX > pageW*0.42 && pageW-sp.maxX <= max(pageW*0.14, 48.0) {
						st.Align = "right"
					}
				} else if bestCol < len(clusters) {
					cl := clusters[bestCol]
					clW := cl.maxX - cl.minX
					if clW > 18.0 && spW < clW*0.80 {
						if math.Abs(sp.centerX-0.5*(cl.minX+cl.maxX)) <= 4.0 && sp.minX-cl.minX >= 6.0 && cl.maxX-sp.maxX >= 6.0 {
							st.Align = "center"
						} else if cl.maxX-sp.maxX <= 4.0 && sp.minX-cl.minX >= max(firstSize*1.2, 8.0) {
							st.Align = "right"
						}
					}
				}
			}
			sh.SetCellStyle(row, bestCol, st)
			if linkURI != "" {
				if strings.HasPrefix(linkURI, "#") {
					sh.SetInternalLink(row, bestCol, strings.TrimPrefix(linkURI, "#"), "")
				} else {
					sh.SetHyperlink(row, bestCol, linkURI, "")
				}
			}
			estW := ooxEstimateExcelColWidthPt(sp.text, st.FontSize)
			mergedLongLine := false
			if len(spans) == 1 && nCols >= 2 && bestCol == 0 && !isNumericCell && hintCols >= 2 {
				c0W := sh.ColWidths[0]
				if c0W > 0 && estW > c0W*1.35 {
					_ = sh.MergeCells(row, 0, row, nCols-1)
					writtenRows = append(writtenRows, writtenRowText{rowIdx: row, colIdx: 0, colSpan: nCols, text: sp.text, fontSize: st.FontSize, baseH: baseRowH})
					mergedLongLine = true
				}
			}
			if !mergedLongLine {
				if hintCols >= 2 && sh.ColWidths[bestCol] > 0 {
					estW = min(estW, max(sh.ColWidths[bestCol]*1.45, 160.0))
				}
				if estW > colMaxW[bestCol] {
					colMaxW[bestCol] = estW
				}
				writtenRows = append(writtenRows, writtenRowText{rowIdx: row, colIdx: bestCol, colSpan: 1, text: sp.text, fontSize: st.FontSize, baseH: baseRowH})
			}
		}
		sh.SetRowHeight(row, baseRowH)
		if anchors != nil {
			*anchors = append(*anchors, ooxXLSXRowAnchor{row: row, minY: lines[li].bounds.Min.Y, maxY: lines[li].bounds.Max.Y})
		}
		row++
	}
	for c, w := range colMaxW {
		if prev, ok := sh.ColWidths[c]; !ok || w > prev {
			if err := sh.SetColWidthPt(c, w); err != nil {
				return 0, err
			}
		}
	}
	rowFinalH := make(map[int]float64)
	for _, wr := range writtenRows {
		spanW := 0.0
		for k := 0; k < wr.colSpan; k++ {
			cw := sh.ColWidths[wr.colIdx+k]
			if cw <= 0 {
				cw = 64.0
			}
			spanW += cw
		}
		needH := max(wr.baseH, ooxEstimateExcelWrappedHeightPt(wr.text, wr.fontSize, spanW))
		if needH > rowFinalH[wr.rowIdx] {
			rowFinalH[wr.rowIdx] = needH
		}
	}
	for rIdx, h := range rowFinalH {
		sh.SetRowHeight(rIdx, h)
	}
	ooxUniformColumnDecimalFormats(sh, startRow, row, nCols)
	ooxApplySheetSummaryFormulas(sh, startRow, row, nCols)
	return row, nil
}

// ooxWriteImagesToSheet 按工作表真实累加ColWidths与RowHeights及行Y映射精算图像锚点与偏移量，避免图片印章漂移
// 入参: sh 目标工作表, ep 单页提取结果, usedRows 已占用内容行数, contentMinX 内容区左基准pt, anchors 输出行Y锚点切片
func ooxWriteImagesToSheet(sh *ooxgo.Sheet, ep *ooxExtractedPage, usedRows int, contentMinX float64, anchors []ooxXLSXRowAnchor) {
	if sh == nil || ep == nil || len(ep.images) == 0 {
		return
	}
	maxCol := 0
	for c := range sh.ColWidths {
		if c+1 > maxCol {
			maxCol = c + 1
		}
	}
	if maxCol <= 0 {
		maxCol = 8
	}
	colW := func(c int) float64 {
		if w, ok := sh.ColWidths[c]; ok && w > 0 {
			return w
		}
		return 64.0
	}
	rowH := func(r int) float64 {
		if h, ok := sh.RowHeights[r]; ok && h > 0 {
			return h
		}
		return 18.0
	}
	totalSheetW := 0.0
	for c := 0; c < maxCol; c++ {
		totalSheetW += colW(c)
	}
	pageContentW := max(ep.width-contentMinX*2.0, ep.width*0.65)
	xScale := 1.0
	if pageContentW > 0 && totalSheetW > 0 && math.Abs(totalSheetW-pageContentW) > pageContentW*0.25 {
		xScale = min(max(totalSheetW/pageContentW, 0.5), 1.5)
	}
	resolveColAnchor := func(xPt float64) (int, float64) {
		relX := max(xPt-contentMinX, 0.0) * xScale
		acc := 0.0
		for c := 0; c < maxCol+16; c++ {
			w := colW(c)
			if acc+w > relX {
				return c, max(relX-acc, 0.0)
			}
			acc += w
		}
		return maxCol, 0
	}
	resolveRowAnchor := func(yPt float64) (int, float64) {
		if len(anchors) > 0 {
			for i, a := range anchors {
				if yPt <= a.maxY {
					h := rowH(a.row)
					span := max(a.maxY-a.minY, 1.0)
					frac := min(max((yPt-a.minY)/span, 0.0), 1.0)
					return a.row, frac * h
				}
				if i+1 < len(anchors) && yPt < anchors[i+1].minY {
					return a.row, rowH(a.row) * 0.85
				}
			}
			last := anchors[len(anchors)-1]
			extra := max(yPt-last.maxY, 0.0)
			r := last.row + 1
			for extra >= rowH(r) && r < usedRows+24 {
				extra -= rowH(r)
				r++
			}
			return r, extra
		}
		acc := 0.0
		target := max(yPt, 0.0)
		for r := 0; r < max(usedRows, 1)+24; r++ {
			h := rowH(r)
			if acc+h > target {
				return r, max(target-acc, 0.0)
			}
			acc += h
		}
		return usedRows, 0
	}
	for i, img := range ep.images {
		if len(img.data) == 0 || img.bounds.Width() < 2 || img.bounds.Height() < 2 {
			continue
		}
		fromCol, colOff := resolveColAnchor(img.bounds.Min.X)
		fromRow, rowOff := resolveRowAnchor(img.bounds.Min.Y)
		sh.AddImage(ooxgo.SheetImage{
			Data:       img.data,
			Format:     img.format,
			Name:       fmt.Sprintf("Image %d", i+1),
			FromCol:    fromCol,
			FromColOff: colOff,
			FromRow:    fromRow,
			FromRowOff: rowOff,
			Width:      img.bounds.Width(),
			Height:     img.bounds.Height(),
			OneCell:    true,
			Rotation:   img.rotation,
			FlipH:      img.flipH,
			FlipV:      img.flipV,
			Crop:       img.crop,
		})
	}
}

// ooxWriteCommentsToSheet 将OFD或PDF单页批注按锚点行与列宽映射到XLSX原生SheetComment
// 入参: sh 目标工作表, ep 单页提取结果, contentMinX 内容区左基准pt, anchors 输出行Y锚点切片
func ooxWriteCommentsToSheet(sh *ooxgo.Sheet, ep *ooxExtractedPage, contentMinX float64, anchors []ooxXLSXRowAnchor) {
	if sh == nil || ep == nil || len(ep.comments) == 0 {
		return
	}
	maxCol := 0
	for c := range sh.ColWidths {
		if c+1 > maxCol {
			maxCol = c + 1
		}
	}
	if maxCol <= 0 {
		maxCol = 4
	}
	colW := func(c int) float64 {
		if w, ok := sh.ColWidths[c]; ok && w > 0 {
			return w
		}
		return 64.0
	}
	used := make(map[[2]int]bool, len(ep.comments))
	for _, cm := range ep.comments {
		txt := strings.TrimSpace(cm.text)
		if txt == "" {
			continue
		}
		relX := max(cm.bounds.Min.X-contentMinX, 0.0)
		col := 0
		acc := 0.0
		for c := 0; c < maxCol; c++ {
			w := colW(c)
			if acc+w > relX {
				col = c
				break
			}
			acc += w
			col = c
		}
		row := 0
		if len(anchors) > 0 {
			row = anchors[len(anchors)-1].row
			for _, a := range anchors {
				if cm.bounds.Min.Y <= a.maxY {
					row = a.row
					break
				}
			}
		}
		for used[[2]int{row, col}] {
			row++
		}
		used[[2]int{row, col}] = true
		sh.AddComment(ooxgo.SheetComment{
			Row:    row,
			Col:    col,
			Author: cm.author,
			Text:   txt,
		})
	}
}

// ooxBuildWordTable 将结构化表格转换为固定列宽原生可编辑ooxgo.WordTable（含对齐缩进、防跨页截断、禁用网格与独立边框）
// 入参: et 提取表格结构, maxW 页面版心最大可用宽度pt, colLeftEdge 当前栏左缘pt, colRightEdge 当前栏右缘pt
// 返回: ooxgo.WordTable Word表格模型
func ooxBuildWordTable(et ooxExportTable, maxW, colLeftEdge, colRightEdge float64) ooxgo.WordTable {
	tbl := et.table
	nRows := len(tbl.Rows)
	nCols := len(tbl.Columns)
	colWidths := make([]float64, nCols)
	totalW := 0.0
	for c, col := range tbl.Columns {
		colWidths[c] = max(col.Width*ooxPtPerMM, 18.0)
		totalW += colWidths[c]
	}
	if maxW > 0 && totalW > maxW {
		scale := maxW / totalW
		totalW = 0
		for c := range colWidths {
			colWidths[c] *= scale
			totalW += colWidths[c]
		}
	}
	defBorder := tbl.Style.Border
	defaultStroke := ooxTableBorderToSceneStroke(&defBorder, defBorder)
	wtAlign := "left"
	wtIndent := 0.0
	if !et.framePt.Empty() && colRightEdge > colLeftEdge {
		lGap := et.framePt.Min.X - colLeftEdge
		rGap := colRightEdge - et.framePt.Max.X
		avail := colRightEdge - colLeftEdge
		if totalW < avail*0.92 && lGap > 8.0 && rGap > 8.0 && math.Abs(lGap-rGap) <= max(avail*0.08, 12.0) {
			wtAlign = "center"
		} else if lGap > 4.0 && lGap < avail*0.45 {
			wtIndent = lGap
		}
	}
	wt := ooxgo.WordTable{
		ColWidths:   colWidths,
		Align:       wtAlign,
		Indent:      wtIndent,
		Width:       totalW,
		WidthType:   "dxa",
		HasLayout:   true,
		LayoutFixed: true,
		Borders:     [6]*ooxgo.SceneStroke{defaultStroke, defaultStroke, defaultStroke, defaultStroke, defaultStroke, defaultStroke},
		Rows:        make([]ooxgo.WordTableRow, 0, nRows),
	}
	if nRows > 0 && tbl.Rows[0].Header {
		wt.Look = &ooxgo.WordTableLook{FirstRow: true, NoVBand: true}
	}
	type ownerInfo struct {
		mr, mc, rs, cs int
		valid          bool
	}
	owners := make([][]ownerInfo, nRows)
	for r := 0; r < nRows; r++ {
		owners[r] = make([]ownerInfo, nCols)
	}
	for r := 0; r < nRows && r < len(tbl.Cells); r++ {
		for c := 0; c < nCols && c < len(tbl.Cells[r]); c++ {
			cell := tbl.Cells[r][c]
			if cell.Covered || owners[r][c].valid {
				continue
			}
			rs := min(max(cell.RowSpan, 1), nRows-r)
			cs := min(max(cell.ColSpan, 1), nCols-c)
			for dr := 0; dr < rs; dr++ {
				for dc := 0; dc < cs; dc++ {
					owners[r+dr][c+dc] = ownerInfo{mr: r, mc: c, rs: rs, cs: cs, valid: true}
				}
			}
		}
	}
	spanWidth := func(cStart, cs int) float64 {
		cw := 0.0
		for k := 0; k < cs && cStart+k < nCols; k++ {
			cw += colWidths[cStart+k]
		}
		return cw
	}
	falseVal := false
	for rIdx, row := range tbl.Rows {
		wRow := ooxgo.WordTableRow{
			Height:    row.Height * ooxPtPerMM,
			CantSplit: true,
			IsHeader:  row.Header,
		}
		if rIdx < len(tbl.Cells) {
			for cIdx := 0; cIdx < nCols; {
				own := owners[rIdx][cIdx]
				if !own.valid {
					wRow.Cells = append(wRow.Cells, ooxgo.WordTableCell{Width: spanWidth(cIdx, 1), ColSpan: 1, RowSpan: 1})
					cIdx++
					continue
				}
				if own.mr < rIdx {
					if own.mc == cIdx {
						wRow.Cells = append(wRow.Cells, ooxgo.WordTableCell{
							Width:          spanWidth(cIdx, own.cs),
							ColSpan:        own.cs,
							RowSpan:        1,
							VMergeContinue: true,
						})
					}
					cIdx += max(own.cs, 1)
					continue
				}
				if own.mc < cIdx {
					cIdx++
					continue
				}
				src := tbl.Cells[rIdx][cIdx]
				cs := own.cs
				rs := own.rs
				vPad := 2.5
				hPad := 4.5
				if nRows >= 15 && row.Height*ooxPtPerMM > 0 && row.Height*ooxPtPerMM <= 17.5 {
					vPad = 0.8
					hPad = 3.5
				}
				wCell := ooxgo.WordTableCell{
					Width:         spanWidth(cIdx, cs),
					ColSpan:       cs,
					RowSpan:       rs,
					VerticalAlign: "center",
					Padding:       [4]float64{vPad, hPad, vPad, hPad},
					HasPadding:    [4]bool{true, true, true, true},
				}
				switch src.VAlign {
				case TableVAlignTop:
					wCell.VerticalAlign = "top"
				case TableVAlignBottom:
					wCell.VerticalAlign = "bottom"
				}
				if bg, ok := ooxParseRGBString(src.Background); ok {
					wCell.Shading = &bg
				}
				sides := [4]*TableBorder{src.Borders.Top, src.Borders.Right, src.Borders.Bottom, src.Borders.Left}
				for sIdx, sb := range sides {
					if sb != nil {
						wCell.Borders[sIdx] = ooxTableBorderToSceneStroke(sb, defBorder)
						wCell.ExplicitBorders[sIdx] = true
					}
				}
				align := src.Content.Layout.Align
				if align == "" {
					align = "left"
				}
				makeCellPara := func(runs []ooxgo.WordRun) ooxgo.WordBlock {
					return ooxgo.WordBlock{
						Kind: "paragraph",
						Paragraph: &ooxgo.WordParagraph{
							Align:               align,
							ExplicitAlign:       true,
							SpaceBefore:         0,
							SpaceAfter:          0,
							ExplicitSpaceBefore: true,
							ExplicitSpaceAfter:  true,
							LineSpacing:         1.05,
							SnapToGrid:          &falseVal,
							WidowControl:        &falseVal,
							Runs:                runs,
						},
					}
				}
				var blocks []ooxgo.WordBlock
				var curRuns []ooxgo.WordRun
				cellKeys := et.runEmbedKeys[[2]int{rIdx, cIdx}]
				cellLinks := et.runLinkURIs[[2]int{rIdx, cIdx}]
				for runIdx, run := range src.Content.Runs {
					if run.Text == "" {
						continue
					}
					clr := gfxgo.Black
					if parsed, ok := ooxParseRGBString(run.Format.Color); ok {
						clr = parsed
					}
					sz := run.Format.Size * ooxPtPerMM
					if sz <= 0 {
						sz = 10.5
					}
					fam := ooxResolveTableFontFamily(et.fontNames, run.Format.Font)
					runEmbed := runIdx < len(cellKeys) && cellKeys[runIdx].has
					runLink := ""
					if runIdx < len(cellLinks) {
						runLink = cellLinks[runIdx]
					}
					parts := strings.Split(run.Text, "\n")
					for pi, part := range parts {
						if pi > 0 {
							blocks = append(blocks, makeCellPara(curRuns))
							curRuns = nil
						}
						if part == "" {
							continue
						}
						wr := ooxgo.WordRun{
							Text:           part,
							FontSize:       sz,
							Bold:           run.Format.Bold,
							ExplicitBold:   true,
							Italic:         run.Format.Italic,
							ExplicitItalic: run.Format.Italic,
							Underline:      run.Format.Underline,
							Strikeout:      run.Format.Strikeout,
							Color:          clr,
							LinkURI:        runLink,
						}
						if runEmbed {
							ooxApplyWordRunFonts(&wr, fam, fam, fam)
						} else {
							ooxApplyWordRunFonts(&wr, fam, "", "")
						}
						curRuns = append(curRuns, wr)
					}
				}
				if len(curRuns) > 0 || len(blocks) == 0 {
					blocks = append(blocks, makeCellPara(curRuns))
				}
				if len(et.cellImages) > 0 {
					if cImgs := et.cellImages[[2]int{rIdx, cIdx}]; len(cImgs) > 0 {
						cellAvailW := max(wCell.Width-9.0, 12.0)
						for _, ci := range cImgs {
							iw, ih := ci.bounds.Width(), ci.bounds.Height()
							if iw > cellAvailW && iw > 0 {
								sc := cellAvailW / iw
								iw *= sc
								ih *= sc
							}
							wi := ooxgo.WordImage{
								Data:           ci.data,
								Format:         ci.format,
								Width:          max(iw, 4.0),
								Height:         max(ih, 4.0),
								Inline:         true,
								Crop:           ci.crop,
								PresetGeometry: ci.presetGeom,
								AdjustValues:   ci.adjustValues,
							}
							blocks = append(blocks, ooxgo.WordBlock{
								Kind: "paragraph",
								Paragraph: &ooxgo.WordParagraph{
									Align:               align,
									ExplicitAlign:       true,
									SpaceBefore:         0,
									SpaceAfter:          0,
									ExplicitSpaceBefore: true,
									ExplicitSpaceAfter:  true,
									SnapToGrid:          &falseVal,
									Runs:                []ooxgo.WordRun{{Image: &wi, LinkURI: ci.linkURI}},
								},
							})
						}
					}
				}
				wCell.Blocks = blocks
				wRow.Cells = append(wRow.Cells, wCell)
				cIdx += cs
			}
		}
		wt.Rows = append(wt.Rows, wRow)
	}
	return wt
}

// ooxInferBodyFontSize 按字符数加权统计全部页面的正文众数字号（单位pt）
// 入参: pages 已提取的页面列表
// 返回: float64 正文众数字号pt
func ooxInferBodyFontSize(pages []*ooxExtractedPage) float64 {
	hist := make(map[int]int)
	for _, ep := range pages {
		for _, it := range ep.texts {
			n := utf8.RuneCountInString(strings.TrimSpace(it.text))
			if n <= 0 || it.fontSize <= 0 {
				continue
			}
			bucket := int(math.Round(it.fontSize * 2.0))
			hist[bucket] += n
		}
	}
	bestBucket := 21
	bestCount := 0
	for bucket, cnt := range hist {
		if cnt > bestCount || (cnt == bestCount && bucket < bestBucket) {
			bestBucket = bucket
			bestCount = cnt
		}
	}
	if bestCount == 0 {
		return 10.5
	}
	return float64(bestBucket) / 2.0
}

// ooxPathHasComplexPaint 判断矢量路径填充或描边是否包含非纯色渐变、图案或图像等复杂画刷
// 入参: p 矢量路径
// 返回: bool 是否含非纯色复杂画刷
func ooxPathHasComplexPaint(p ooxExtractedPath) bool {
	isComplex := func(paint *ooxgo.ScenePaint) bool {
		if paint == nil {
			return false
		}
		switch paint.Kind {
		case ooxgo.ScenePaintLinear, ooxgo.ScenePaintRadial, ooxgo.ScenePaintPattern, ooxgo.ScenePaintImage, ooxgo.ScenePaintPathGradient, ooxgo.ScenePaintSweep:
			return true
		}
		return false
	}
	if isComplex(p.fill) {
		return true
	}
	if p.stroke != nil && isComplex(&p.stroke.Paint) {
		return true
	}
	return false
}

// ooxRasterizePathCluster 将复杂矢量图形或复合流程图连同框内真实文字合成为SVG或编码位图并返回真实格式名
// 入参: ctx 取消上下文, ep 所属页面提取结果（用于还原框内文字真实字形轮廓）, paths 集群矢量路径切片, innerTexts 集群包覆的框内文本切片, boundsPt 集群联合包围盒pt
// 返回: []byte 编码图像或SVG字节, string 图像格式名("svg"/"png"/"jpeg"), bool 是否成功合成
func ooxRasterizePathCluster(ctx context.Context, ep *ooxExtractedPage, paths []ooxExtractedPath, innerTexts []ooxExtractedText, boundsPt gfxgo.Rect) ([]byte, string, bool) {
	data, imgFmt, ok, _ := ooxRasterizePathClusterWithInfo(ctx, ep, paths, innerTexts, boundsPt)
	return data, imgFmt, ok
}

// ooxRasterizePathClusterWithInfo 将复杂矢量图形或复合流程图合成为SVG或位图并返回实际已绘入图像的框内文本序号集合
// 入参: ctx 取消上下文, ep 所属页面提取结果, paths 集群矢量路径切片, innerTexts 集群包覆的框内文本切片, boundsPt 集群联合包围盒pt
// 返回: []byte 编码图像或SVG字节, string 图像格式名("svg"/"png"/"jpeg"), bool 是否成功合成, map[int]bool 已成功绘入图像的框内文本order集合
func ooxRasterizePathClusterWithInfo(ctx context.Context, ep *ooxExtractedPage, paths []ooxExtractedPath, innerTexts []ooxExtractedText, boundsPt gfxgo.Rect) ([]byte, string, bool, map[int]bool) {
	if len(paths) == 0 || boundsPt.Empty() || boundsPt.Width() < 2 || boundsPt.Height() < 2 {
		return nil, "", false, nil
	}
	pad := 2.0
	for _, p := range paths {
		if p.stroke != nil && p.stroke.Width > 0 {
			pad = max(pad, p.stroke.Width*1.5)
		}
	}
	rBounds := gfxgo.Rect{Min: gfxgo.Pt(boundsPt.Min.X-pad, boundsPt.Min.Y-pad), Max: gfxgo.Pt(boundsPt.Max.X+pad, boundsPt.Max.Y+pad)}
	var comp CompressionOptions
	var fallbackDPI float64
	if ep != nil {
		comp = ep.compression
		fallbackDPI = ep.fallbackDPI
		if ep.renderer != nil && comp == (CompressionOptions{}) {
			comp = ep.renderer.Compression()
		}
	}
	dpi := ooxRasterDPIForCompression(comp, fallbackDPI)
	pxW, pxH, _, okSize := ooxClampRasterSize(rBounds.Width(), rBounds.Height(), dpi)
	if !okSize {
		return nil, "", false, nil
	}
	rec := acquireOOXGfxRecorder()
	defer releaseOOXGfxRecorder(rec)
	for _, p := range paths {
		path := p.path
		if path.Empty() {
			var pb gfxgo.PathBuilder
			if p.isLine {
				pb.MoveTo(p.p0)
				pb.LineTo(p.p1)
			} else if p.preset == "ellipse" {
				pb.AddEllipse(p.bounds.Center(), p.bounds.Width()*0.5, p.bounds.Height()*0.5)
			} else {
				pb.AddRect(p.bounds)
			}
			path = pb.Build()
		}
		if path.Empty() {
			continue
		}
		if p.fill != nil {
			if gp, ok := ooxScenePaintToGFX(ctx, *p.fill, 1.0); ok {
				rec.Fill(path, p.fillRule, gp)
			}
		}
		if p.stroke != nil {
			if gp, ok := ooxScenePaintToGFX(ctx, p.stroke.Paint, 1.0); ok {
				ooxRecordSceneStrokeGFX(rec, path, p.stroke, gp)
			}
		}
	}
	outlineDrawn := make(map[int]bool, len(innerTexts))
	if len(innerTexts) > 0 && ep != nil && ep.renderer != nil && ep.page != nil {
		cache := ep.clusterCache
		if cache == nil {
			cache = &ooxPageClusterCache{
				fonts:  make(map[string]ooxPageClusterFontCache),
				glyphs: make(map[ooxPageClusterGlyphKey]gfxgo.Path),
			}
			ep.clusterCache = cache
		}
		if !cache.scanned {
			toPtMat := Matrix{a: ooxPtPerMM, d: ooxPtPerMM, e: -ep.pageBox.X * ooxPtPerMM, f: -ep.pageBox.Y * ooxPtPerMM}
			collectText := func(to TextObject, state RenderState) {
				if to.Visible != nil && !*to.Visible || to.Alpha != nil && *to.Alpha == 0 {
					return
				}
				box, bErr := ParseBox(to.Boundary)
				if bErr != nil || box.W <= 0 || box.H <= 0 {
					return
				}
				local := NewMatrix(to.CTM)
				matrix, _ := renderObjectMatrix(to.Boundary, local, state)
				pagePtMat := toPtMat.Multiply(matrix)
				p0x, p0y := pagePtMat.Transform(0, 0)
				p1x, p1y := pagePtMat.Transform(box.W, box.H)
				tRect := gfxgo.Rect{Min: gfxgo.Pt(min(p0x, p1x), min(p0y, p1y)), Max: gfxgo.Pt(max(p0x, p1x), max(p0y, p1y))}
				cache.entries = append(cache.entries, ooxPageClusterTextEntry{to: to, pagePtMat: pagePtMat, rectPt: tRect})
			}
			type textVisitKey struct {
				id       string
				boundary string
				font     string
				size     uint64
				first    string
			}
			seenText := make(map[textVisitKey]bool)
			recordText := func(to TextObject, st RenderState) {
				firstVal := ""
				if len(to.TextCode) > 0 {
					firstVal = to.TextCode[0].Value
				}
				k := textVisitKey{id: to.ID, boundary: to.Boundary, font: to.Font, size: math.Float64bits(to.Size), first: firstVal}
				if seenText[k] {
					return
				}
				seenText[k] = true
				collectText(to, st)
			}
			var walkObjs func(objs []GraphicObject, texts []TextObject, blocks []PageBlock, st RenderState)
			walkObjs = func(objs []GraphicObject, texts []TextObject, blocks []PageBlock, st RenderState) {
				if len(objs) > 0 {
					for _, o := range objs {
						if o.Type == "TextObject" && o.TextObject != nil {
							recordText(*o.TextObject, st)
						}
					}
				} else {
					for _, t := range texts {
						recordText(t, st)
					}
				}
				for _, pb := range blocks {
					walkObjs(pb.Objects, pb.TextObject, pb.PageBlock, st)
				}
			}
			for _, layer := range ep.page.Content.Layer {
				walkObjs(layer.Objects, layer.TextObject, layer.PageBlock, RenderState{})
			}
			cache.scanned = true
		}
		for _, entry := range cache.entries {
			if entry.rectPt.Intersect(rBounds).Empty() {
				continue
			}
			var matchedOrds []int
			for _, it := range innerTexts {
				if !it.bounds.Intersect(entry.rectPt).Empty() {
					matchedOrds = append(matchedOrds, it.order)
				}
			}
			if len(matchedOrds) == 0 {
				continue
			}
			to := entry.to
			fc, okFont := cache.fonts[to.Font]
			if !okFont {
				if prepared, pErr := ep.renderer.prepareFontNative(to.Font); pErr == nil && prepared != nil {
					if metrics, _ := ep.renderer.preparedMetricsLazy(prepared); metrics != nil {
						if outliner, okOut := metrics.(FontOutlines); okOut && outliner != nil {
							fc = ooxPageClusterFontCache{metrics: metrics, outliner: outliner}
						}
					}
				}
				cache.fonts[to.Font] = fc
			}
			if fc.outliner == nil {
				continue
			}
			metrics := fc.metrics
			outliner := fc.outliner
			sizeMM := to.Size
			if !finite(sizeMM) || sizeMM <= 0 {
				sizeMM = 3.5
			}
			hScale := to.HScale
			if !finite(hScale) || hScale <= 0 {
				hScale = 1.0
			}
			clr := gfxgo.Black
			if to.FillColor != nil {
				if parsed, okC := ooxParseRGBString(to.FillColor.Value); okC {
					clr = parsed
				}
			}
			var cgGID map[int]uint16
			if len(to.CGTransform) > 0 {
				cgGID = make(map[int]uint16)
				for _, cg := range to.CGTransform {
					var gids []uint16
					for idx := 0; idx < len(cg.Glyphs); {
						f, nx := nextField(cg.Glyphs, idx, false)
						idx = nx
						if f == "" {
							break
						}
						if id, e := strconv.Atoi(f); e == nil && id >= 0 && id <= 65535 {
							gids = append(gids, uint16(id))
						}
					}
					cc := max(cg.CodeCount, 1)
					for ci := 0; ci < cc && len(gids) > 0; ci++ {
						cgGID[cg.CodePosition+ci] = gids[min(ci, len(gids)-1)]
					}
				}
			}
			pagePtMat := entry.pagePtMat
			gMat := gfxgo.Affine(pagePtMat.a, pagePtMat.b, pagePtMat.c, pagePtMat.d, pagePtMat.e, pagePtMat.f)
			sizeBits := math.Float64bits(sizeMM)
			codePos := 0
			codes := textCodeOrigins(to.TextCode, sizeMM*0.85)
			entryDrawn := false
			for _, code := range codes {
				runes := textCodeRunes(code.Value)
				pos := NewTextPositioner(code, to.ReadDirection)
				for _, r := range runes {
					pt := pos.Next()
					gid := cgGID[codePos]
					codePos++
					if gid == 0 {
						gid = metrics.GlyphIndex(r)
					}
					if gid == 0 || unicode.IsSpace(r) {
						continue
					}
					gKey := ooxPageClusterGlyphKey{fontID: to.Font, gid: gid, size: sizeBits}
					gPath, cached := cache.glyphs[gKey]
					if !cached {
						if gp, gErr := outliner.GlyphOutline(gid, sizeMM); gErr == nil && len(gp) > 0 {
							if built, _, okP := ooxGeometryPathToGFX(gp); okP && !built.Empty() {
								gPath = built
							}
						}
						cache.glyphs[gKey] = gPath
					}
					if !gPath.Empty() {
						gm := gMat.Mul(gfxgo.Translate(pt.X, pt.Y))
						if math.Abs(hScale-1.0) > 1e-4 {
							gm = gm.Mul(gfxgo.Scale(hScale, 1.0))
						}
						rec.Save()
						rec.SetMatrix(gm)
						rec.Fill(gPath, gfxgo.FillNonZero, gfxgo.Solid(clr))
						rec.Restore()
						entryDrawn = true
					}
				}
			}
			if entryDrawn {
				for _, ord := range matchedOrds {
					outlineDrawn[ord] = true
				}
			}
		}
	}
	scene := rec.Finish()
	if ctx == nil {
		ctx = context.Background()
	}
	explicitPreserve := ep != nil && ep.ooxExport.PreserveVectors != nil && *ep.ooxExport.PreserveVectors
	preferSVG := (ep == nil || ep.ooxExport.PreserveVectors == nil || *ep.ooxExport.PreserveVectors) && !ooxPathHasUnsupportedSVG(paths)
	var svgBytes []byte
	var okSVG bool
	allInnerOrds := func() map[int]bool {
		if len(innerTexts) == 0 {
			return nil
		}
		res := make(map[int]bool, len(innerTexts))
		for _, it := range innerTexts {
			res[it.order] = true
		}
		return res
	}
	if preferSVG {
		var fallbackTexts []ooxExtractedText
		for _, it := range innerTexts {
			if !outlineDrawn[it.order] {
				fallbackTexts = append(fallbackTexts, it)
			}
		}
		svgBytes, okSVG = ooxSceneToSVG(ctx, scene, rBounds, fallbackTexts)
		maxSVGBytes := max(128*1024, pxW*pxH/4)
		if explicitPreserve {
			maxSVGBytes = max(512*1024, pxW*pxH)
		}
		if okSVG && len(svgBytes) > 0 && len(svgBytes) <= maxSVGBytes {
			return svgBytes, "svg", true, allInnerOrds()
		}
	}
	rgba, err := gfxgo.RenderImage(ctx, scene, pxW, pxH, gfxgo.RenderOptions{
		Transform: gfxgo.Scale(float64(pxW)/rBounds.Width(), float64(pxH)/rBounds.Height()).Mul(gfxgo.Translate(-rBounds.Min.X, -rBounds.Min.Y)),
	})
	if err != nil || rgba == nil {
		if okSVG && len(svgBytes) > 0 {
			return svgBytes, "svg", true, allInnerOrds()
		}
		return nil, "", false, nil
	}
	out, imgFmt, ok := ooxEncodeExportImage(ctx, rgba, nil, "", rBounds, comp, false)
	if !ok || len(out) == 0 {
		if okSVG && len(svgBytes) > 0 {
			return svgBytes, "svg", true, allInnerOrds()
		}
		return nil, "", false, nil
	}
	if okSVG && len(svgBytes) > 0 && (explicitPreserve || len(svgBytes) <= len(out)) {
		return svgBytes, "svg", true, allInnerOrds()
	}
	return out, imgFmt, true, outlineDrawn
}

// ooxCalcDocxPageRawMargins 根据页面文本视觉行与表格边界估算单页物理尺寸与基础页边距
// 入参: ep 页面提取结果, skipLines 需跳过的页眉页脚行索引集, lines 页面视觉行切片
// 返回: float64 页宽pt, float64 页高pt, float64 左边距pt, float64 右边距pt, float64 上边距pt, float64 下边距pt, bool 是否存在有效版心
func ooxCalcDocxPageRawMargins(ep *ooxExtractedPage, skipLines map[int]bool, lines []ooxVisualLine) (pageW, pageH, mLeft, mRight, mTop, mBot float64, hasBox bool) {
	pageW, pageH = ep.width, ep.height
	if pageW <= 0 {
		pageW = ooxDefaultWidthPt
	}
	if pageH <= 0 {
		pageH = ooxDefaultHeightPt
	}
	minX, maxX := pageW, 0.0
	minY, maxY := pageH, 0.0
	for li, ln := range lines {
		if skipLines[li] {
			continue
		}
		if len(ln.items) > 0 && math.Abs(ln.items[0].rotation) > 3.0 {
			continue
		}
		minX = min(minX, ln.bounds.Min.X)
		maxX = max(maxX, ln.bounds.Max.X)
		minY = min(minY, ln.bounds.Min.Y)
		maxY = max(maxY, ln.bounds.Max.Y)
	}
	for _, et := range ep.tables {
		if !et.framePt.Empty() {
			minX = min(minX, et.framePt.Min.X)
			maxX = max(maxX, et.framePt.Max.X)
			minY = min(minY, et.framePt.Min.Y)
			maxY = max(maxY, et.framePt.Max.Y)
		}
	}
	mLeft, mRight, mTop, mBot = 72.0, 72.0, 64.0, 64.0
	if minX < maxX {
		mLeft = min(max(minX*0.95, 18.0), pageW*0.28)
		mRight = min(max((pageW-maxX)*0.95, 18.0), pageW*0.28)
		hasBox = true
	}
	if minY < maxY {
		mTop = min(max(minY*0.95, 18.0), pageH*0.25)
		mBot = min(max((pageH-maxY)*0.95, 18.0), pageH*0.25)
	}
	return pageW, pageH, mLeft, mRight, mTop, mBot, hasBox
}

// newOOXDocxEmitter 基于采样页面集合初始化DOCX高保真重建器，支持内存WordDocument与流式WordStreamWriter双通道
// 入参: sink 块接收器, doc 内存模式目标WordDocument（流式模式为nil）, samplePages 预采样或全量页面列表, totalPages 文档总页数, bodySize 正文字号pt, outlineLevels 大纲标题层级, bookmarks 显式书签目标, ooxExport Office导出选项
// 返回: *ooxDocxEmitter 初始化完成的DOCX构建器
func newOOXDocxEmitter(sink ooxDocxSink, doc *ooxgo.WordDocument, samplePages []*ooxExtractedPage, totalPages int, bodySize float64, outlineLevels map[string]int, bookmarks []ooxDocxBookmarkTarget, ooxExport OOXExportOptions) *ooxDocxEmitter {
	rawSampleLines := make([][]ooxVisualLine, len(samplePages))
	for i, ep := range samplePages {
		if ep != nil {
			rawSampleLines[i] = ooxPageVisualLines(ep)
		}
	}
	var hf ooxDocxHFResult
	var runningHeaders map[int]ooxDocxHFLine
	if len(samplePages) > 0 && ooxExport.LayoutMode != OOXLayoutExact {
		hf = ooxDetectDocxHeadersFooters(samplePages, rawSampleLines)
		hf, runningHeaders = ooxPostProcessHeadersFooters(samplePages, rawSampleLines, bodySize, hf)
	}
	if hf.skipByPage == nil {
		hf.skipByPage = make(map[int]map[int]bool)
	}
	if hf.skipPathsByPage == nil {
		hf.skipPathsByPage = make(map[int]map[int]bool)
	}
	if runningHeaders == nil {
		runningHeaders = make(map[int]ooxDocxHFLine)
	}
	hasCoverPage := false
	if totalPages >= 3 && len(samplePages) > 0 && samplePages[0] != nil && hf.differentFirst && len(samplePages[0].tables) == 0 && len(rawSampleLines[0]) > 0 && len(rawSampleLines[0]) <= 22 {
		maxFS0 := 0.0
		maxGap0 := 0.0
		for li, ln := range rawSampleLines[0] {
			if ln.fontSize > maxFS0 {
				maxFS0 = ln.fontSize
			}
			if li > 0 {
				maxGap0 = max(maxGap0, ln.bounds.Min.Y-rawSampleLines[0][li-1].bounds.Max.Y)
			}
		}
		if maxFS0 >= bodySize*1.45 || maxGap0 >= 40.0 {
			hasCoverPage = true
		}
	}
	type marginPool struct {
		ls, rs, ts, bs []float64
	}
	poolsBySize := make(map[ooxDocxSizeKey]*marginPool)
	for pi, ep := range samplePages {
		if ep == nil || (hasCoverPage && pi == 0) {
			continue
		}
		pw, ph, ml, mr, mt, mb, ok := ooxCalcDocxPageRawMargins(ep, hf.skipByPage[pi], rawSampleLines[pi])
		if !ok {
			continue
		}
		sk := ooxDocxSizeKey{w: int(math.Round(pw)), h: int(math.Round(ph))}
		pool := poolsBySize[sk]
		if pool == nil {
			pool = &marginPool{}
			poolsBySize[sk] = pool
		}
		pool.ls = append(pool.ls, ml)
		pool.rs = append(pool.rs, mr)
		pool.ts = append(pool.ts, mt)
		pool.bs = append(pool.bs, mb)
	}
	quantileInPlace := func(vals []float64, q float64) float64 {
		sort.Float64s(vals)
		idx := min(max(int(math.Floor(float64(len(vals)-1)*q)), 0), len(vals)-1)
		return vals[idx]
	}
	marginsBySize := make(map[ooxDocxSizeKey][4]float64, len(poolsBySize))
	for sk, pool := range poolsBySize {
		marginsBySize[sk] = [4]float64{
			quantileInPlace(pool.ls, 0.20),
			quantileInPlace(pool.rs, 0.20),
			quantileInPlace(pool.ts, 0.20),
			quantileInPlace(pool.bs, 0.20),
		}
	}
	headerTextSet := make(map[string]bool)
	for _, hl := range hf.headerLines {
		if t := strings.TrimSpace(hl.text); t != "" && !strings.Contains(t, "{PAGE}") {
			headerTextSet[t] = true
		}
	}
	for _, hl := range hf.evenHeaderLines {
		if t := strings.TrimSpace(hl.text); t != "" && !strings.Contains(t, "{PAGE}") {
			headerTextSet[t] = true
		}
	}
	footerTextSet := make(map[string]bool)
	for _, fl := range hf.footerLines {
		if t := strings.TrimSpace(fl.text); t != "" && !strings.Contains(t, "{PAGE}") {
			footerTextSet[t] = true
		}
	}
	for _, fl := range hf.evenFooterLines {
		if t := strings.TrimSpace(fl.text); t != "" && !strings.Contains(t, "{PAGE}") {
			footerTextSet[t] = true
		}
	}
	headerPatSet := make(map[string]bool)
	footerPatSet := make(map[string]bool)
	for pi, ep := range samplePages {
		if ep == nil {
			continue
		}
		sk := hf.skipByPage[pi]
		if len(sk) == 0 {
			continue
		}
		topLim := ep.height * 0.13
		botLim := ep.height * 0.87
		for li := range sk {
			if li < 0 || li >= len(rawSampleLines[pi]) {
				continue
			}
			ln := rawSampleLines[pi][li]
			pat, _ := ooxNormalizeHFPattern(ln.text)
			if len(pat) < 2 {
				continue
			}
			if ln.bounds.Max.Y <= topLim {
				headerPatSet[pat] = true
			} else if ln.bounds.Min.Y >= botLim {
				footerPatSet[pat] = true
			}
		}
	}
	em := &ooxDocxEmitter{
		sink:           sink,
		doc:            doc,
		bodySize:       bodySize,
		outlineLevels:  outlineLevels,
		ooxExport:      ooxExport,
		totalPages:     totalPages,
		hasCoverPage:   hasCoverPage,
		hf:             hf,
		runningHeaders: runningHeaders,
		marginsBySize:  marginsBySize,
		listMgr:        newOOXDocxListManager(sink.RegisterList),
		bmIndex:        newOOXDocxBookmarkIndex(outlineLevels, bookmarks),
		headerTextSet:  headerTextSet,
		footerTextSet:  footerTextSet,
		headerPatSet:   headerPatSet,
		footerPatSet:   footerPatSet,
	}
	if em.bmIndex != nil && hf.decimalStartPage > 0 {
		em.bmIndex.SetDecimalStartPage(hf.decimalStartPage)
	}
	if len(samplePages) > 0 && sink != nil {
		defaults, styles := ooxInferDocStyleProfile(samplePages, bodySize, outlineLevels)
		_ = sink.ApplyDocumentStyles(defaults, styles)
	}
	return em
}

// ooxBuildDOCXSectionWithBookmarks 在内存WordDocument中构建带显式书签、可跳转目录与原生批注的高保真DOCX文档
// 入参: ctx 取消上下文, doc 目标Word文档, pages 已提取页面列表, bodySize 正文众数字号pt, outlineLevels 大纲标题层级, bookmarks 显式书签目标
// 返回: error 构建或取消错误
func ooxBuildDOCXSectionWithBookmarks(ctx context.Context, doc *ooxgo.WordDocument, pages []*ooxExtractedPage, bodySize float64, outlineLevels map[string]int, bookmarks []ooxDocxBookmarkTarget) error {
	if len(pages) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	doc.Sections = nil
	var ooxExport OOXExportOptions
	if pages[0] != nil {
		ooxExport = pages[0].ooxExport
	}
	sink := &ooxDocxMemSink{doc: doc}
	em := newOOXDocxEmitter(sink, doc, pages, len(pages), bodySize, outlineLevels, bookmarks, ooxExport)
	for i, ep := range pages {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ep == nil {
			continue
		}
		if err := em.PushPage(ctx, i, ep, false); err != nil {
			return err
		}
		pages[i] = nil
	}
	em.ResolvePendingTOCs()
	return ctx.Err()
}

// ooxWriteExtractedDOCXWithBookmarks 将页面提取结果连同大纲与书签写出为DOCX，Exact模式与大页数自动启用WordStreamWriter流式引擎
// 入参: ctx 取消上下文, writer 输出流, extracted 页面提取结果切片, props 文档属性, outlineLevels 大纲标题层级, bookmarks 显式书签目标, embedFonts 可选嵌入字体, ooxExport Office导出选项, writeOpts ooxgo写出选项
// 返回: error 写出错误
func ooxWriteExtractedDOCXWithBookmarks(ctx context.Context, writer io.Writer, extracted []*ooxExtractedPage, props ooxgo.DocumentProperties, outlineLevels map[string]int, bookmarks []ooxDocxBookmarkTarget, embedFonts []ooxExportEmbeddedFont, ooxExport OOXExportOptions, writeOpts []ooxgo.WriteOption) error {
	if len(extracted) == 0 {
		return fmt.Errorf("no pages found")
	}
	effectiveEmbedFonts := embedFonts
	if !ooxExport.EmbedFonts {
		effectiveEmbedFonts = nil
	}
	ooxPruneUnembeddedPageFontFlags(extracted, effectiveEmbedFonts)
	for _, ep := range extracted {
		if ep != nil {
			ep.ooxExport = ooxExport
		}
	}
	useStream := ooxExport.LayoutMode == OOXLayoutExact || len(extracted) >= ooxStreamPageThreshold
	if useStream {
		streamOpts := writeOpts
		if props.Title != "" || props.Creator != "" || props.Subject != "" || props.Description != "" || props.Keywords != "" || props.Application != "" || len(props.Custom) > 0 {
			streamOpts = append([]ooxgo.WriteOption{ooxgo.WithProperties(props)}, writeOpts...)
		}
		sw, err := ooxgo.NewWordStreamWriter(writer, streamOpts...)
		if err != nil {
			return err
		}
		sampleCount := min(len(extracted), 8)
		if ooxExport.LayoutMode == OOXLayoutExact {
			sampleCount = min(len(extracted), 2)
		}
		bodySize := ooxInferBodyFontSize(extracted[:sampleCount])
		sink := newOOXDocxStreamSink(sw)
		em := newOOXDocxEmitter(sink, nil, extracted[:sampleCount], len(extracted), bodySize, outlineLevels, bookmarks, ooxExport)
		for i, ep := range extracted {
			if err := em.PushPage(ctx, i, ep, true); err != nil {
				sw.Abort()
				return err
			}
			extracted[i] = nil
		}
		if err := sink.Flush(); err != nil {
			sw.Abort()
			return err
		}
		if ooxExport.EmbedFonts && len(embedFonts) > 0 {
			for _, ef := range embedFonts {
				if err := sw.AddEmbeddedFont(ooxgo.WordEmbeddedFont{
					Family: ef.family,
					Style:  ef.style,
					Data:   ef.data,
					Subset: true,
				}); err != nil {
					sw.Abort()
					return err
				}
			}
		}
		return sw.CloseContext(ctx)
	}
	ooxDetectContinuedTables(extracted)
	bodySize := ooxInferBodyFontSize(extracted)
	doc := ooxgo.NewWordDocument()
	doc.Properties = props
	if err := ooxBuildDOCXSectionWithBookmarks(ctx, doc, extracted, bodySize, outlineLevels, bookmarks); err != nil {
		return err
	}
	if ooxExport.EmbedFonts && len(embedFonts) > 0 {
		doc.EmbeddedFonts = make([]ooxgo.WordEmbeddedFont, 0, len(embedFonts))
		for _, ef := range embedFonts {
			doc.EmbeddedFonts = append(doc.EmbeddedFonts, ooxgo.WordEmbeddedFont{
				Family: ef.family,
				Style:  ef.style,
				Data:   ef.data,
				Subset: true,
			})
		}
	}
	_, err := doc.WriteToContext(ctx, writer, writeOpts...)
	return err
}

// ooxWriteExtractedPPTX 将统一页面提取结果构建为高保真PPTX（按多数页选定基准尺寸，大页数接入PresentationStreamWriter）并写出
// 入参: ctx 取消上下文, writer 输出流, extracted 页面提取结果切片, props 文档属性, embedFonts 可选嵌入字体, writeOpts ooxgo写出选项
// 返回: error 写出错误
func ooxWriteExtractedPPTX(ctx context.Context, writer io.Writer, extracted []*ooxExtractedPage, props ooxgo.DocumentProperties, embedFonts []ooxExportEmbeddedFont, writeOpts []ooxgo.WriteOption) error {
	if len(extracted) == 0 {
		return fmt.Errorf("no pages found")
	}
	ooxPruneUnembeddedPageFontFlags(extracted, embedFonts)
	sizes := make([][2]float64, len(extracted))
	for i, ep := range extracted {
		if ep != nil {
			sizes[i] = [2]float64{ep.width, ep.height}
		}
	}
	slideW, slideH := ooxSelectMajoritySlideSize(sizes)
	if len(extracted) >= ooxStreamPageThreshold {
		streamOpts := writeOpts
		if props.Title != "" || props.Creator != "" || props.Subject != "" || props.Description != "" || props.Keywords != "" || props.Application != "" || len(props.Custom) > 0 {
			streamOpts = append([]ooxgo.WriteOption{ooxgo.WithProperties(props)}, writeOpts...)
		}
		ps, err := newOOXPPTXStreamSession(writer, slideW, slideH, streamOpts)
		if err != nil {
			return err
		}
		for i, ep := range extracted {
			if err := ps.PushPage(ctx, i, ep); err != nil {
				ps.Abort()
				return err
			}
			extracted[i] = nil
		}
		return ps.Close(ctx, embedFonts)
	}
	pres := ooxgo.NewPresentation()
	pres.Properties = props
	pres.SetSize(slideW, slideH)
	for i, ep := range extracted {
		if err := ctx.Err(); err != nil {
			return err
		}
		slide := pres.AddSlide()
		slide.Name = fmt.Sprintf("Slide %d", i+1)
		ooxBuildPPTXSlideContext(ctx, slide, ep, slideW, slideH)
		extracted[i] = nil
	}
	ooxBuildPPTXSharedLayout(pres)
	if len(embedFonts) > 0 {
		pres.EmbeddedFonts = make([]ooxgo.PresentationEmbeddedFont, 0, len(embedFonts))
		for _, ef := range embedFonts {
			pres.EmbeddedFonts = append(pres.EmbeddedFonts, ooxgo.PresentationEmbeddedFont{
				Family: ef.family,
				Style:  ef.style,
				Data:   ef.data,
				Subset: true,
			})
		}
	}
	_, err := pres.WriteToContext(ctx, writer, writeOpts...)
	return err
}

// ooxWriteExtractedXLSXWithOutlines 按可选页大纲标题构建带原生图表、汇总公式与语义表名的结构化XLSX工作簿并写出
// 入参: ctx 取消上下文, writer 输出流, extracted 页面提取结果切片, invoices 可选电子发票列表, props 文档属性, pageOutlineTitles 零基页索引到首大纲标题映射, writeOpts ooxgo写出选项
// 返回: error 写出错误
func ooxWriteExtractedXLSXWithOutlines(ctx context.Context, writer io.Writer, extracted []*ooxExtractedPage, invoices []Invoice, props ooxgo.DocumentProperties, pageOutlineTitles map[int]string, writeOpts []ooxgo.WriteOption) error {
	if len(invoices) == 0 && len(extracted) >= ooxStreamPageThreshold {
		streamOpts := writeOpts
		if props.Title != "" || props.Creator != "" || props.Subject != "" || props.Description != "" || props.Keywords != "" || props.Application != "" || len(props.Custom) > 0 {
			streamOpts = append([]ooxgo.WriteOption{ooxgo.WithProperties(props)}, writeOpts...)
		}
		xs, err := newOOXXLSXStreamSession(writer, streamOpts)
		if err != nil {
			return err
		}
		xs.SetPageOutlineTitles(pageOutlineTitles)
		sampleCount := min(len(extracted), 8)
		xs.InitHeaderFooter(extracted[:sampleCount])
		for i, ep := range extracted {
			if err := xs.PushPage(ctx, i+1, ep, nil); err != nil {
				xs.Abort()
				return err
			}
			extracted[i] = nil
		}
		return xs.Close(ctx)
	}
	wb := ooxgo.NewWorkbook()
	wb.Properties = props
	usedSheetNames := make(map[string]bool, len(extracted)+2)
	hasInvoiceSheet := false
	if len(invoices) > 0 {
		if err := ooxWriteInvoiceSheet(wb, invoices); err != nil {
			return err
		}
		for _, sh := range wb.Sheets {
			if sh != nil {
				usedSheetNames[strings.ToLower(strings.TrimSpace(sh.Name))] = true
			}
		}
		hasInvoiceSheet = true
		if len(extracted) == 0 {
			_, err := wb.WriteToContext(ctx, writer, writeOpts...)
			return err
		}
	}
	var subExtracted []*ooxExtractedPage
	var subPageNums []int
	if hasInvoiceSheet {
		invTokens := make([]string, 0, len(invoices)*3)
		for _, inv := range invoices {
			if n := strings.TrimSpace(inv.Number); len(n) >= 6 {
				invTokens = append(invTokens, n)
			}
			if c := strings.TrimSpace(inv.Code); len(c) >= 8 {
				invTokens = append(invTokens, c)
			}
		}
		isInvoicePage := func(ep *ooxExtractedPage) bool {
			if ep == nil {
				return true
			}
			var sb strings.Builder
			for _, tx := range ep.texts {
				sb.WriteString(tx.text)
			}
			for _, et := range ep.tables {
				for _, row := range et.table.Cells {
					for _, cell := range row {
						for _, run := range cell.Content.Runs {
							sb.WriteString(run.Text)
						}
					}
				}
			}
			all := sb.String()
			for _, tok := range invTokens {
				if strings.Contains(all, tok) {
					return true
				}
			}
			return strings.Contains(all, "电子发票") || strings.Contains(all, "增值税") || strings.Contains(all, "销货清单") || strings.Contains(all, "国家税务总局") || strings.Contains(all, "发票号码") || strings.Contains(all, "发票代码")
		}
		for idx := 0; idx < len(extracted); idx++ {
			if !isInvoicePage(extracted[idx]) {
				subExtracted = append(subExtracted, extracted[idx])
				subPageNums = append(subPageNums, idx+1)
			}
		}
		if len(subExtracted) == 0 {
			_, err := wb.WriteToContext(ctx, writer, writeOpts...)
			return err
		}
	} else {
		subExtracted = extracted
		subPageNums = make([]int, len(extracted))
		for idx := range extracted {
			subPageNums[idx] = idx + 1
		}
	}
	ooxDetectContinuedTables(subExtracted)
	pageChartsList := make([][]ooxExtractedChart, len(subExtracted))
	for i, ep := range subExtracted {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ep == nil {
			continue
		}
		pageCharts, chartPaths, chartTextOrds := ooxExtractPageChartsContext(ctx, ep, ep.texts)
		pageChartsList[i] = pageCharts
		if len(chartPaths) > 0 {
			keptPaths := make([]ooxExtractedPath, 0, len(ep.paths))
			for pi, p := range ep.paths {
				if !chartPaths[pi] {
					keptPaths = append(keptPaths, p)
				}
			}
			ep.paths = keptPaths
		}
		if len(chartTextOrds) > 0 {
			keptTexts := make([]ooxExtractedText, 0, len(ep.texts))
			for _, tx := range ep.texts {
				if !chartTextOrds[tx.order] {
					keptTexts = append(keptTexts, tx)
				}
			}
			ep.texts = keptTexts
			ep.linesReady = false
		}
	}
	rawPageLines := make([][]ooxVisualLine, len(subExtracted))
	for i, ep := range subExtracted {
		rawPageLines[i] = ooxPageVisualLines(ep)
	}
	var hf ooxDocxHFResult
	if len(subExtracted) >= 2 {
		bodySize := ooxInferBodyFontSize(subExtracted)
		hf = ooxDetectDocxHeadersFooters(subExtracted, rawPageLines)
		hf, _ = ooxPostProcessHeadersFooters(subExtracted, rawPageLines, bodySize, hf)
	}
	pageSheetName := make(map[int]string, len(extracted))
	pageSheetRow := make(map[int]int, len(extracted))
	if hasInvoiceSheet && len(wb.Sheets) > 0 {
		for idx := range extracted {
			pageSheetName[idx] = wb.Sheets[0].Name
			pageSheetRow[idx] = 0
		}
	}
	var activeSheet *ooxgo.Sheet
	activeRow := 0
	var activeAnchors []ooxXLSXRowAnchor
	activeMinX := 0.0
	activeHeaderRow := -1
	activeHeaderCount := 1
	activeMaxCols := 0
	activeTableStart := -1
	activeTableEnd := 0
	activeTableCols := 0
	finalizeActiveTable := func() {
		if activeSheet == nil || activeTableStart < 0 || activeTableEnd <= activeTableStart {
			activeTableStart = -1
			activeTableEnd = 0
			activeTableCols = 0
			return
		}
		ooxUniformColumnDecimalFormats(activeSheet, activeTableStart, activeTableEnd, activeTableCols)
		ooxApplySheetSummaryFormulas(activeSheet, activeTableStart, activeTableEnd, activeTableCols)
		activeTableStart = -1
		activeTableEnd = 0
		activeTableCols = 0
	}
	finalizeSheetSetup := func(sh *ooxgo.Sheet, ep *ooxExtractedPage, headerRow, headerCount, lastRow, maxCols int) {
		if sh == nil || ep == nil {
			return
		}
		totalW := 0.0
		for _, w := range sh.ColWidths {
			totalW += w
		}
		wide := ep.width > ep.height || totalW > 520.0
		sh.PageSetup.Landscape = wide
		sh.PageSetup.PaperWidth = ep.width
		sh.PageSetup.PaperHeight = ep.height
		sh.PageSetup.MarginTop = 36.0
		sh.PageSetup.MarginBottom = 36.0
		sh.PageSetup.MarginLeft = 28.8
		sh.PageSetup.MarginRight = 28.8
		sh.PageSetup.MarginHeader = 18.0
		sh.PageSetup.MarginFooter = 18.0
		sh.PageSetup.PrintGridLines = true
		printableW := 535.0
		if wide {
			printableW = 760.0
		}
		if ep.width > ep.height || totalW > printableW {
			sh.PageSetup.FitToPage = true
			sh.PageSetup.FitToWidth = 1
			sh.PageSetup.FitToHeight = 0
		}
		if headerRow >= 0 && sh.PageSetup.RepeatRows == "" {
			endHdr := headerRow + max(headerCount, 1)
			sh.PageSetup.RepeatRows = fmt.Sprintf("%d:%d", headerRow+1, endHdr)
		}
		ooxApplySheetFreezeAndFilter(sh, headerRow, headerCount, lastRow-1, maxCols)
	}
	for i, ep := range subExtracted {
		if err := ctx.Err(); err != nil {
			return err
		}
		pageNum := subPageNums[i]
		pageCharts := pageChartsList[i]
		pageChartsList[i] = nil
		var lines []ooxVisualLine
		for li, ln := range rawPageLines[i] {
			if hf.skipByPage[i][li] {
				continue
			}
			if ooxIsContinuedTableCaption(ln.text) {
				continue
			}
			lines = append(lines, ln)
		}
		if len(ep.tables) == 0 && len(lines) == 0 && len(ep.images) == 0 && len(ep.paths) == 0 && len(pageCharts) == 0 && len(wb.Sheets) > 0 {
			subExtracted[i] = nil
			rawPageLines[i] = nil
			continue
		}
		var blocks []ooxXLSXBlock
		for _, et := range ep.tables {
			blocks = append(blocks, ooxXLSXBlock{isTable: true, y: et.framePt.Min.Y, table: et})
		}
		if len(lines) > 0 {
			if len(ep.tables) == 0 {
				blocks = append(blocks, ooxXLSXBlock{isTable: false, y: lines[0].bounds.Min.Y, lines: lines})
			} else {
				var curSeg []ooxVisualLine
				flushLines := func() {
					if len(curSeg) > 0 {
						blocks = append(blocks, ooxXLSXBlock{isTable: false, y: curSeg[0].bounds.Min.Y, lines: curSeg})
						curSeg = nil
					}
				}
				tIdx := 0
				for _, ln := range lines {
					for tIdx < len(ep.tables) && ln.bounds.Min.Y >= ep.tables[tIdx].framePt.Max.Y-2.0 {
						flushLines()
						tIdx++
					}
					curSeg = append(curSeg, ln)
				}
				flushLines()
			}
		}
		sort.SliceStable(blocks, func(a, b int) bool { return blocks[a].y < blocks[b].y })
		canMergePrevSheet := i > 0 && activeSheet != nil && activeTableStart >= 0 && activeTableEnd == activeRow && len(ep.tables) > 0 && ep.tables[0].continuedFromPrev && len(blocks) > 0 && blocks[0].isTable
		if canMergePrevSheet {
			pageSheetName[pageNum-1] = activeSheet.Name
			pageSheetRow[pageNum-1] = activeRow
			prevAnchorLen := len(activeAnchors)
			for bi, blk := range blocks {
				if blk.isTable {
					if bi > 0 {
						finalizeActiveTable()
						activeRow++
						activeTableStart = activeRow
						activeTableCols = len(blk.table.table.Columns)
					} else if activeTableStart < 0 {
						activeTableStart = activeRow
						activeTableCols = len(blk.table.table.Columns)
					}
					skipHdr := 0
					if bi == 0 {
						skipHdr = blk.table.repeatedHeaderRows
					}
					var writeErr error
					activeRow, writeErr = ooxWriteTableToSheet(activeSheet, blk.table, activeRow, skipHdr, &activeAnchors)
					if writeErr != nil {
						return writeErr
					}
					activeTableEnd = activeRow
					if len(blk.table.table.Columns) > activeTableCols {
						activeTableCols = len(blk.table.table.Columns)
					}
					activeMaxCols = max(activeMaxCols, len(blk.table.table.Columns), activeSheet.MaxCol+1)
				} else {
					finalizeActiveTable()
					if activeRow > 0 {
						activeRow++
					}
					var writeErr error
					activeRow, writeErr = ooxWriteLinesToSheet(activeSheet, blk.lines, activeRow, ep.width, len(activeSheet.ColWidths), &activeAnchors)
					if writeErr != nil {
						return writeErr
					}
				}
			}
			ooxWriteImagesToSheet(activeSheet, ep, activeRow, activeMinX, activeAnchors[prevAnchorLen:])
			ooxWriteChartsToSheet(activeSheet, pageCharts, ep, activeRow, activeMinX, activeAnchors[prevAnchorLen:])
			ooxWriteCommentsToSheet(activeSheet, ep, activeMinX, activeAnchors[prevAnchorLen:])
			finalizeSheetSetup(activeSheet, ep, activeHeaderRow, activeHeaderCount, activeRow, activeMaxCols)
			subExtracted[i] = nil
			rawPageLines[i] = nil
			continue
		}
		finalizeActiveTable()
		sheetName := ooxInferXLSXSheetName(ep, lines, pageNum, pageOutlineTitles[pageNum-1], usedSheetNames)
		sh := wb.AddSheet(sheetName)
		pageSheetName[pageNum-1] = sh.Name
		pageSheetRow[pageNum-1] = 0
		row := 0
		var anchors []ooxXLSXRowAnchor
		headerRow := -1
		headerCount := 1
		hintCols := 0
		tblStart := -1
		tblEnd := 0
		tblCols := 0
		minX := math.Inf(1)
		for _, et := range ep.tables {
			if len(et.table.Columns) > hintCols {
				hintCols = len(et.table.Columns)
			}
			if !et.framePt.Empty() {
				minX = min(minX, et.framePt.Min.X)
			}
		}
		for _, ln := range lines {
			minX = min(minX, ln.bounds.Min.X)
		}
		if !finite(minX) {
			minX = 0
		}
		for bi, blk := range blocks {
			if bi > 0 && row > 0 {
				row++
			}
			if blk.isTable {
				if tblStart >= 0 && tblEnd > tblStart {
					ooxUniformColumnDecimalFormats(sh, tblStart, tblEnd, tblCols)
					ooxApplySheetSummaryFormulas(sh, tblStart, tblEnd, tblCols)
				}
				if headerRow < 0 && len(blk.table.table.Rows) > 0 && blk.table.table.Rows[0].Header {
					headerRow = row
					headerCount = 0
					for _, tr := range blk.table.table.Rows {
						if tr.Header {
							headerCount++
						} else {
							break
						}
					}
					if headerCount < 1 {
						headerCount = 1
					}
				}
				tblStart = row
				tblCols = len(blk.table.table.Columns)
				var writeErr error
				row, writeErr = ooxWriteTableToSheet(sh, blk.table, row, 0, &anchors)
				if writeErr != nil {
					return writeErr
				}
				tblEnd = row
			} else {
				if tblStart >= 0 && tblEnd > tblStart {
					ooxUniformColumnDecimalFormats(sh, tblStart, tblEnd, tblCols)
					ooxApplySheetSummaryFormulas(sh, tblStart, tblEnd, tblCols)
					tblStart = -1
					tblEnd = 0
					tblCols = 0
				}
				var writeErr error
				row, writeErr = ooxWriteLinesToSheet(sh, blk.lines, row, ep.width, hintCols, &anchors)
				if writeErr != nil {
					return writeErr
				}
			}
		}
		if len(sh.Rows) == 0 && (len(ep.paths) > 0 || len(ep.images) > 0) && len(pageCharts) == 0 {
			st := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 10, VerticalAlign: "center"}
			sh.SetCellValue(0, 0, fmt.Sprintf("第%d页矢量内容（无文本图层）", pageNum))
			sh.SetCellStyle(0, 0, st)
			sh.SetRowHeight(0, 20)
			_ = sh.SetColWidthPt(0, 180)
			row = max(row, 1)
			if len(ep.paths) > 0 {
				var ub gfxgo.Rect
				for pi, p := range ep.paths {
					if pi == 0 {
						ub = p.bounds
					} else {
						ub = ub.Union(p.bounds)
					}
				}
				if imgData, imgFmt, okR := ooxRasterizePathCluster(ctx, ep, ep.paths, nil, ub); okR {
					ep.images = append(ep.images, ooxExtractedImage{bounds: ub, data: imgData, format: imgFmt})
				}
			}
		}
		ooxWriteImagesToSheet(sh, ep, row, minX, anchors)
		ooxWriteChartsToSheet(sh, pageCharts, ep, row, minX, anchors)
		ooxWriteCommentsToSheet(sh, ep, minX, anchors)
		finalizeSheetSetup(sh, ep, headerRow, headerCount, row, max(hintCols, sh.MaxCol+1))
		activeSheet = sh
		activeRow = row
		activeAnchors = anchors
		activeMinX = minX
		activeHeaderRow = headerRow
		activeHeaderCount = headerCount
		activeMaxCols = max(hintCols, sh.MaxCol+1)
		activeTableStart = tblStart
		activeTableEnd = tblEnd
		activeTableCols = tblCols
		subExtracted[i] = nil
		rawPageLines[i] = nil
	}
	finalizeActiveTable()
	if len(wb.Sheets) > 0 {
		resolvePageTarget := func(targetIdx int) (string, int) {
			if name, ok := pageSheetName[targetIdx]; ok && name != "" {
				return name, pageSheetRow[targetIdx] + 1
			}
			for d := 1; d < len(extracted); d++ {
				if name, ok := pageSheetName[targetIdx-d]; ok && name != "" {
					return name, pageSheetRow[targetIdx-d] + 1
				}
				if name, ok := pageSheetName[targetIdx+d]; ok && name != "" {
					return name, pageSheetRow[targetIdx+d] + 1
				}
			}
			return wb.Sheets[0].Name, 1
		}
		for _, sh := range wb.Sheets {
			for rIdx, rowMap := range sh.Rows {
				for cIdx, cell := range rowMap {
					if cell.Extra != nil && strings.HasPrefix(cell.Extra.LinkLocation, ooxXLSXPageLinkPrefix) && strings.HasSuffix(cell.Extra.LinkLocation, "__") {
						rawNum := strings.TrimSuffix(strings.TrimPrefix(cell.Extra.LinkLocation, ooxXLSXPageLinkPrefix), "__")
						if pIdx, pErr := strconv.Atoi(rawNum); pErr == nil && pIdx >= 0 {
							targetSheet, targetRow := resolvePageTarget(pIdx)
							sh.SetInternalLink(rIdx, cIdx, fmt.Sprintf("'%s'!A%d", strings.ReplaceAll(targetSheet, "'", "''"), targetRow), cell.Extra.LinkTooltip)
						}
					}
				}
				sh.Rows[rIdx] = rowMap
			}
		}
	}
	_, err := wb.WriteToContext(ctx, writer, writeOpts...)
	return err
}

// ooxParseXLSXDefinedNameRef 解析Excel命名区域引用串为工作表名与起始零基行列坐标
// 入参: formula 命名定义公式串（如'Sheet 1'!$B$10:$D$20或Sheet2!C5）
// 返回: string 工作表名, int 零基行号, int 零基列号, bool 是否为有效单元格或区域引用
func ooxParseXLSXDefinedNameRef(formula string) (string, int, int, bool) {
	s := strings.TrimSpace(formula)
	s = strings.TrimPrefix(s, "=")
	if s == "" {
		return "", 0, 0, false
	}
	if comma := strings.IndexByte(s, ','); comma >= 0 {
		s = strings.TrimSpace(s[:comma])
	}
	bang := strings.LastIndexByte(s, '!')
	if bang <= 0 || bang >= len(s)-1 {
		return "", 0, 0, false
	}
	sheetPart := strings.TrimSpace(s[:bang])
	cellPart := strings.TrimSpace(s[bang+1:])
	if len(sheetPart) >= 2 && sheetPart[0] == '\'' && sheetPart[len(sheetPart)-1] == '\'' {
		sheetPart = strings.ReplaceAll(sheetPart[1:len(sheetPart)-1], "''", "'")
	}
	if sheetPart == "" || cellPart == "" || strings.HasPrefix(cellPart, "#") {
		return "", 0, 0, false
	}
	if colon := strings.IndexByte(cellPart, ':'); colon >= 0 {
		cellPart = strings.TrimSpace(cellPart[:colon])
	}
	cellPart = strings.ReplaceAll(cellPart, "$", "")
	if cellPart == "" {
		return "", 0, 0, false
	}
	col := 0
	i := 0
	for i < len(cellPart) {
		ch := cellPart[i]
		if ch >= 'A' && ch <= 'Z' {
			col = col*26 + int(ch-'A'+1)
			i++
		} else if ch >= 'a' && ch <= 'z' {
			col = col*26 + int(ch-'a'+1)
			i++
		} else {
			break
		}
	}
	if i == 0 || i >= len(cellPart) {
		return "", 0, 0, false
	}
	rowNum, err := strconv.Atoi(cellPart[i:])
	if err != nil || rowNum <= 0 {
		return "", 0, 0, false
	}
	return sheetPart, rowNum - 1, col - 1, true
}

// resolveDynamicSkipLines 为超出初始采样窗口的大文档页面实时识别页眉、页脚、纯页码与Artifact行
// 入参: pageIdx 零基页索引, ep 当前页面, lines 本页视觉行切片
// 返回: map[int]bool 需跳过的行索引集, ooxDocxHFLine 可选动态活页眉, bool 是否检测到动态活页眉
func (em *ooxDocxEmitter) resolveDynamicSkipLines(pageIdx int, ep *ooxExtractedPage, lines []ooxVisualLine) (map[int]bool, ooxDocxHFLine, bool) {
	skip := em.hf.skipByPage[pageIdx]
	runHdr, hasRunHdr := em.runningHeaders[pageIdx]
	if em.ooxExport.LayoutMode == OOXLayoutExact || len(lines) == 0 || skip != nil {
		return skip, runHdr, hasRunHdr
	}
	topLim := ep.height * 0.13
	botLim := ep.height * 0.87
	for li, ln := range lines {
		allArtHeader, allArtFooter := len(ln.items) > 0, len(ln.items) > 0
		for _, it := range ln.items {
			if it.artifactRole != "header" {
				allArtHeader = false
			}
			if it.artifactRole != "footer" && it.artifactRole != "pagination" {
				allArtFooter = false
			}
		}
		markSkip := func() {
			if skip == nil {
				skip = make(map[int]bool)
			}
			skip[li] = true
		}
		if allArtHeader || allArtFooter {
			markSkip()
			continue
		}
		tr := strings.TrimSpace(ln.text)
		pat, _ := ooxNormalizeHFPattern(tr)
		if ln.bounds.Max.Y <= topLim {
			if em.headerTextSet[tr] || (pat != "" && em.headerPatSet[pat]) {
				markSkip()
				continue
			}
			if ln.fontSize <= max(em.bodySize*1.2, 13.0) {
				if _, isPN := ooxIsPurePageNumberLine(tr); isPN {
					markSkip()
					continue
				}
				if len(em.runningHeaders) > 0 && ln.bounds.Max.Y <= ep.height*0.115 && ln.fontSize <= max(em.bodySize*1.05, 11.5) && utf8.RuneCountInString(tr) <= 50 {
					markSkip()
					runHdr = ooxBuildHFLineFromVisual(ln, tr, ep.width, 54.0, 54.0)
					hasRunHdr = true
					continue
				}
			}
		}
		if ln.bounds.Min.Y >= botLim {
			if em.footerTextSet[tr] || (pat != "" && em.footerPatSet[pat]) {
				markSkip()
				continue
			}
			if ln.fontSize <= max(em.bodySize*1.2, 13.0) {
				if _, isPN := ooxIsPurePageNumberLine(tr); isPN {
					markSkip()
				}
			}
		}
	}
	return skip, runHdr, hasRunHdr
}

// PushPage 处理单页提取结果（含续表判定、OMML公式、SVG矢量、多栏配图、浮动环绕、多级列表、段落底纹、书签、可跳转TOC与批注）并立即写入接收器
// 入参: ctx 取消上下文, pageIdx 零基页索引, ep 当前页面提取结果, stepContinuedTable 是否需单步执行跨页续表检测
// 返回: error 写出或取消错误
func (em *ooxDocxEmitter) PushPage(ctx context.Context, pageIdx int, ep *ooxExtractedPage, stepContinuedTable bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ep == nil {
		return nil
	}
	ep.ooxExport = em.ooxExport
	if stepContinuedTable {
		em.prevTail = ooxCheckContinuedTableStep(em.prevTail, ep)
	}
	falseVal := false
	layoutMode := em.ooxExport.LayoutMode
	rawLines := ooxPageVisualLines(ep)
	skipLines, pageRunHdr, hasPageRunHdr := em.resolveDynamicSkipLines(pageIdx, ep, rawLines)
	skipPaths := em.hf.skipPathsByPage[pageIdx]
	isCover := em.hasCoverPage && pageIdx == 0
	pageHasTOC := false
	if isCover && em.bmIndex != nil {
		em.bmIndex.MarkFrontMatterPage(pageIdx)
	}
	resolveDocMargins := func() (pw, ph, ml, mr, mt, mb float64) {
		pw, ph, ml, mr, mt, mb, _ = ooxCalcDocxPageRawMargins(ep, skipLines, rawLines)
		if isCover {
			return pw, ph, ml, mr, min(mt, 54.0), min(mb, 54.0)
		}
		if layoutMode != OOXLayoutExact {
			sk := ooxDocxSizeKey{w: int(math.Round(pw)), h: int(math.Round(ph))}
			if qm, ok := em.marginsBySize[sk]; ok {
				ml, mr, mt, mb = qm[0], qm[1], qm[2], qm[3]
			}
		}
		if em.hf.headerDist > 0 && mt < em.hf.headerDist+14.0 {
			mt = em.hf.headerDist + 14.0
		}
		if em.hf.footerDist > 0 && mb < em.hf.footerDist+14.0 {
			mb = em.hf.footerDist + 14.0
		}
		return pw, ph, ml, mr, mt, mb
	}
	makeHFBlock := func(hfLines []ooxDocxHFLine, cWidth float64) *ooxgo.WordHeaderFooter {
		if len(hfLines) == 0 {
			return nil
		}
		blocks := make([]ooxgo.WordBlock, 0, len(hfLines))
		for _, hl := range hfLines {
			p := ooxgo.WordParagraph{
				Align:               hl.align,
				ExplicitAlign:       true,
				SpaceBefore:         0,
				SpaceAfter:          0,
				ExplicitSpaceBefore: true,
				ExplicitSpaceAfter:  true,
				SnapToGrid:          &falseVal,
			}
			mkRun := func(txt string) ooxgo.WordRun {
				wr := ooxgo.WordRun{
					Text:           txt,
					FontSize:       hl.fontSize,
					Bold:           hl.bold,
					ExplicitBold:   true,
					Italic:         hl.italic,
					ExplicitItalic: hl.italic,
					Color:          hl.color,
				}
				ooxApplyWordRunFonts(&wr, hl.fontFamily, "", "")
				return wr
			}
			if hl.leftText != "" && hl.rightText != "" {
				p.Align = "left"
				if hl.midText != "" {
					p.TabStops = []ooxgo.WordTabStop{
						{Pos: cWidth * 0.5, Align: "center"},
						{Pos: cWidth, Align: "right"},
					}
					p.Runs = []ooxgo.WordRun{mkRun(hl.leftText), {Tab: true}, mkRun(hl.midText), {Tab: true}, mkRun(hl.rightText)}
				} else {
					p.TabStops = []ooxgo.WordTabStop{{Pos: cWidth, Align: "right"}}
					p.Runs = []ooxgo.WordRun{mkRun(hl.leftText), {Tab: true}, mkRun(hl.rightText)}
				}
			} else {
				p.Runs = []ooxgo.WordRun{mkRun(hl.text)}
			}
			if hl.rule != nil {
				if hl.ruleOnTop {
					p.Borders[0] = hl.rule
					p.ExplicitBorders[0] = true
					p.BorderSpace[0] = 2.0
				} else {
					p.Borders[2] = hl.rule
					p.ExplicitBorders[2] = true
					p.BorderSpace[2] = 2.0
				}
			}
			blocks = append(blocks, ooxgo.WordBlock{Kind: "paragraph", Paragraph: &p})
		}
		return &ooxgo.WordHeaderFooter{Blocks: blocks}
	}
	attachSecHF := func(sec *ooxgo.WordSection, cw float64, cover bool) {
		if cover {
			return
		}
		if em.hf.headerDist > 0 {
			sec.HeaderDist = math.Round(min(em.hf.headerDist, max(sec.MarginTop-8.0, 14.0))*2.0) / 2.0
			sec.HasHeaderDist = true
		}
		if em.hf.footerDist > 0 {
			sec.FooterDist = math.Round(min(em.hf.footerDist, max(sec.MarginBottom-8.0, 14.0))*2.0) / 2.0
			sec.HasFooterDist = true
		}
		sec.Header = makeHFBlock(em.hf.headerLines, cw)
		sec.Footer = makeHFBlock(em.hf.footerLines, cw)
		if em.hf.differentOddEven {
			sec.DifferentOddEven = true
			sec.EvenHeader = makeHFBlock(em.hf.evenHeaderLines, cw)
			sec.EvenFooter = makeHFBlock(em.hf.evenFooterLines, cw)
		}
	}
	bodySize := em.bodySize
	lineToRuns := func(ln *ooxVisualLine, stripPrefix string, forceExplicitBold bool) []ooxgo.WordRun {
		runs := make([]ooxgo.WordRun, 0, len(ln.items))
		remStrip := stripPrefix
		mainFS := ln.fontSize
		mainBaseY := ln.baselineY
		for k, it := range ln.items {
			if it.inlineMath != nil && len(it.inlineMath.rawXML) > 0 {
				if k > 0 && len(runs) > 0 && runs[len(runs)-1].Math == nil {
					gap := it.bounds.Min.X - ln.items[k-1].bounds.Max.X
					minFS := max(min(it.fontSize, ln.items[k-1].fontSize), 4.0)
					if gap > max(minFS*0.25, 1.8) && !strings.HasSuffix(runs[len(runs)-1].Text, " ") {
						runs[len(runs)-1].Text += " "
					}
				}
				runs = append(runs, ooxgo.WordRun{
					Math: &ooxgo.MathFormula{
						RawXML:  it.inlineMath.rawXML,
						Display: false,
					},
				})
				continue
			}
			txt := it.text
			if k > 0 {
				gap := it.bounds.Min.X - ln.items[k-1].bounds.Max.X
				minFS := max(min(it.fontSize, ln.items[k-1].fontSize), 4.0)
				if gap > max(minFS*0.20, 1.4) && !strings.HasPrefix(txt, " ") {
					lr, _ := utf8.DecodeLastRuneInString(ln.items[k-1].text)
					fr, _ := utf8.DecodeRuneInString(txt)
					if !ooxShouldSuppressAutoSpace(lr, fr, gap/minFS, ln.items[k-1].text, txt) {
						txt = " " + txt
					}
				}
			}
			if remStrip != "" {
				tr := strings.TrimLeft(txt, " \t")
				want := strings.TrimSpace(remStrip)
				if strings.HasPrefix(tr, want) {
					txt = strings.TrimLeft(strings.TrimPrefix(tr, want), " \t")
					remStrip = ""
				} else if want != "" && strings.HasPrefix(want, tr) {
					remStrip = strings.TrimSpace(strings.TrimPrefix(want, tr))
					continue
				} else {
					remStrip = ""
				}
				if txt == "" {
					continue
				}
			}
			fam := it.fontFamily
			if fam == "" {
				fam = "Microsoft YaHei"
			}
			isSup, isSub := false, false
			if mainFS > 0 && mainBaseY > 0 && it.baselineY > 0 && it.fontSize <= mainFS*0.85 && utf8.RuneCountInString(strings.TrimSpace(txt)) <= 12 {
				if it.baselineY < mainBaseY-mainFS*0.18 {
					isSup = true
				} else if it.baselineY > mainBaseY+mainFS*0.12 {
					isSub = true
				}
			}
			run := ooxgo.WordRun{
				Text:           txt,
				FontSize:       it.fontSize,
				Bold:           it.bold,
				ExplicitBold:   it.bold || forceExplicitBold,
				Italic:         it.italic,
				ExplicitItalic: it.italic,
				Underline:      it.underline,
				Strikeout:      it.strikeout,
				Superscript:    isSup,
				Subscript:      isSub,
				Color:          it.color,
				LinkURI:        it.linkURI,
			}
			ooxApplyWordRunFonts(&run, fam, it.fontAscii, it.fontEastAsia)
			if it.hScale > 0 && math.Abs(it.hScale-1.0) > 0.05 {
				run.CharScaleX = min(max(it.hScale*100.0, 50.0), 200.0)
			}
			if it.readDirection == 90 || it.readDirection == 270 {
				run.EastAsianVert = true
			}
			if len(runs) > 0 {
				prev := &runs[len(runs)-1]
				if prev.Math == nil && prev.FontFamily == run.FontFamily && prev.FontEastAsia == run.FontEastAsia && math.Abs(prev.FontSize-run.FontSize) < 0.2 && prev.Bold == run.Bold && prev.ExplicitBold == run.ExplicitBold && prev.Italic == run.Italic && prev.Underline == run.Underline && prev.Strikeout == run.Strikeout && prev.Superscript == run.Superscript && prev.Subscript == run.Subscript && prev.Color == run.Color && prev.LinkURI == run.LinkURI && math.Abs(prev.CharScaleX-run.CharScaleX) < 1.0 && prev.EastAsianVert == run.EastAsianVert {
					prev.Text += run.Text
					continue
				}
			}
			runs = append(runs, run)
		}
		return runs
	}
	lineMainCategory := func(ln *ooxVisualLine) string {
		var serifC, sansC, kaiC, monoC int
		for _, it := range ln.items {
			n := max(utf8.RuneCountInString(strings.TrimSpace(it.text)), 1)
			switch ooxFontCategory(it.fontFamily) {
			case "sans":
				sansC += n
			case "kai":
				kaiC += n
			case "mono":
				monoC += n
			default:
				serifC += n
			}
		}
		best, maxC := "serif", serifC
		if sansC > maxC {
			best, maxC = "sans", sansC
		}
		if kaiC > maxC {
			best, maxC = "kai", kaiC
		}
		if monoC > maxC {
			best = "mono"
		}
		return best
	}
	buildTabbedLine := func(ln *ooxVisualLine, leftEdge, rightEdge float64, cover bool) ([]ooxgo.WordRun, []ooxgo.WordTabStop, bool) {
		if len(ln.items) < 2 {
			return nil, nil, false
		}
		for _, it := range ln.items {
			if it.inlineMath != nil {
				return nil, nil, false
			}
		}
		type fieldGroup struct {
			minX, maxX float64
			items      []ooxExtractedText
		}
		var fields []fieldGroup
		cur := fieldGroup{minX: ln.items[0].bounds.Min.X, maxX: ln.items[0].bounds.Max.X, items: []ooxExtractedText{ln.items[0]}}
		bigGap := max(ln.fontSize*2.6, 28.0)
		if cover {
			bigGap = max(ln.fontSize*2.0, 22.0)
		}
		for k := 1; k < len(ln.items); k++ {
			it := ln.items[k]
			if it.bounds.Min.X-cur.maxX >= bigGap {
				fields = append(fields, cur)
				cur = fieldGroup{minX: it.bounds.Min.X, maxX: it.bounds.Max.X, items: []ooxExtractedText{it}}
			} else {
				cur.maxX = max(cur.maxX, it.bounds.Max.X)
				cur.items = append(cur.items, it)
			}
		}
		fields = append(fields, cur)
		if len(fields) < 2 || len(fields) > 4 {
			return nil, nil, false
		}
		singleRuneCount := 0
		for _, f := range fields {
			var sb strings.Builder
			for _, it := range f.items {
				sb.WriteString(it.text)
			}
			if utf8.RuneCountInString(strings.TrimSpace(sb.String())) <= 1 {
				singleRuneCount++
			}
		}
		if singleRuneCount == len(fields) {
			return nil, nil, false
		}
		var runs []ooxgo.WordRun
		var tabs []ooxgo.WordTabStop
		availW := max(rightEdge-leftEdge, 100.0)
		for fi, f := range fields {
			if fi > 0 {
				runs = append(runs, ooxgo.WordRun{Tab: true})
				align := "left"
				pos := min(max(f.minX-leftEdge, 12.0), availW)
				if fi == len(fields)-1 && rightEdge-f.maxX <= max(ln.fontSize*3.0, 36.0) {
					align = "right"
					pos = min(max(f.maxX-leftEdge, pos), availW)
				}
				tabs = append(tabs, ooxgo.WordTabStop{Pos: pos, Align: align})
			}
			subLn := ooxVisualLine{items: f.items, fontSize: ln.fontSize, baselineY: ln.baselineY}
			runs = append(runs, lineToRuns(&subLn, "", false)...)
		}
		return runs, tabs, len(tabs) > 0
	}
	detectHeading := func(ln *ooxVisualLine, cover bool) int {
		if cover {
			return 0
		}
		return ooxDetectVisualLineHeading(ln, bodySize, em.outlineLevels, func(line *ooxVisualLine) bool {
			return lineMainCategory(line) == "sans"
		})
	}
	detectAlign := func(ln *ooxVisualLine, leftEdge, rightEdge float64) string {
		if rightEdge <= leftEdge {
			return "left"
		}
		lGap := ln.bounds.Min.X - leftEdge
		rGap := rightEdge - ln.bounds.Max.X
		w := ln.bounds.Width()
		avail := rightEdge - leftEdge
		if w >= avail*0.85 && lGap <= max(bodySize*2.6, 32.0) && rGap <= max(bodySize*1.0, 12.0) {
			return "justify"
		}
		if w < avail*0.78 && lGap > 18 && rGap > 18 && math.Abs(lGap-rGap) <= max(avail*0.08, 12.0) {
			return "center"
		}
		if w < avail*0.68 && lGap > avail*0.22 && rGap <= max(avail*0.18, 36.0) {
			return "right"
		}
		return "left"
	}
	endsSentence := func(s string) bool {
		runes := []rune(strings.TrimSpace(s))
		if len(runes) == 0 {
			return true
		}
		switch runes[len(runes)-1] {
		case '。', '！', '？', '：', '.', '!', '?', ':':
			return true
		}
		return false
	}
	estimateLabelWidth := func(lbl string, fs float64) float64 {
		w := 0.0
		for _, r := range lbl {
			w += ooxEstimateLatinWidthRatio(r) * fs
		}
		return max(w+fs*0.35, fs*1.1)
	}
	var pendingPageComments []ooxExtractedComment
	if len(ep.comments) > 0 {
		pendingPageComments = slices.Clone(ep.comments)
	}
	var pendingPageBMs []ooxDocxBookmarkTarget
	if em.bmIndex != nil && len(em.bmIndex.pageTargets[pageIdx]) > 0 {
		pendingPageBMs = slices.Clone(em.bmIndex.pageTargets[pageIdx])
	}
	pw, ph, ml, mr, mt, mb := resolveDocMargins()
	isAfterCover := em.hasCoverPage && pageIdx == 1
	isDecimalSwitch := em.hf.decimalStartPage > 0 && pageIdx == em.hf.decimalStartPage
	runHdrChanged := hasPageRunHdr && pageRunHdr.text != em.curRunningHeader && pageIdx > 0
	newSection := !em.emittedAnySec || layoutMode == OOXLayoutExact || isAfterCover || isDecimalSwitch || runHdrChanged || math.Abs(pw-em.curSecW) > 2.0 || math.Abs(ph-em.curSecH) > 2.0 || (pw > ph) != (em.curSecW > em.curSecH)
	if layoutMode == OOXLayoutFlow && em.emittedAnySec {
		newSection = math.Abs(pw-em.curSecW) > 2.0 || math.Abs(ph-em.curSecH) > 2.0 || (pw > ph) != (em.curSecW > em.curSecH)
	}
	if newSection {
		cw := max(pw-ml-mr, 120.0)
		gridPitch := math.Round(max(bodySize*1.45, 15.6)*2.0) / 2.0
		sec := ooxgo.WordSection{
			PageWidth:    pw,
			PageHeight:   ph,
			Landscape:    pw > ph,
			MarginTop:    math.Round(mt*2.0) / 2.0,
			MarginBottom: math.Round(mb*2.0) / 2.0,
			MarginLeft:   math.Round(ml*2.0) / 2.0,
			MarginRight:  math.Round(mr*2.0) / 2.0,
			HasMargins:   true,
			DocGrid:      &ooxgo.WordDocGrid{Type: "lines", LinePitch: gridPitch},
		}
		attachSecHF(&sec, cw, isCover)
		if !isCover && hasPageRunHdr {
			sec.Header = makeHFBlock([]ooxDocxHFLine{pageRunHdr}, cw)
			em.curRunningHeader = pageRunHdr.text
		}
		if !isCover && !em.hasCoverPage && pageIdx == 0 && em.hf.differentFirst {
			sec.DifferentFirst = true
		}
		if !isCover {
			if romanFmt, okR := em.hf.romanFooterPages[pageIdx]; okR {
				sec.PageNumFormat = romanFmt
				sec.HasPageNumStart = true
				sec.PageNumStart = 1
			} else if isDecimalSwitch {
				sec.PageNumFormat = "decimal"
				sec.HasPageNumStart = true
				sec.PageNumStart = 1
			}
		}
		if em.emittedAnySec {
			sec.SectionType = "nextPage"
			if err := em.sink.AddSection(sec); err != nil {
				return err
			}
		} else {
			if err := em.sink.SetInitialSection(sec); err != nil {
				return err
			}
			em.emittedAnySec = true
		}
		em.curSecW, em.curSecH = pw, ph
		em.mLeft, em.mRight, em.mTop, em.mBot = ml, mr, mt, mb
		em.contentW = cw
		em.lastBlockWasTable = false
		em.curSecHasBlocks = false
	}
	mLeft, mRight, mTop, mBot, contentW := em.mLeft, em.mRight, em.mTop, em.mBot, em.contentW
	bodyTexts := ep.texts
	bodyTextsModified := false
	bodyTextsAlteredBeyondSkip := false
	if len(skipLines) > 0 {
		bodyTextsModified = true
		skipCap := 0
		for li := range skipLines {
			if li >= 0 && li < len(rawLines) {
				skipCap += len(rawLines[li].items)
			}
		}
		skipIDs := make(map[int]bool, skipCap)
		for li := range skipLines {
			if li >= 0 && li < len(rawLines) {
				for _, it := range rawLines[li].items {
					skipIDs[it.order] = true
				}
			}
		}
		bodyTexts = make([]ooxExtractedText, 0, max(len(ep.texts)-len(skipIDs), 0))
		for _, it := range ep.texts {
			if !skipIDs[it.order] {
				bodyTexts = append(bodyTexts, it)
			}
		}
	}
	var shapes []ooxExtractedPath
	for pid, p := range ep.paths {
		if skipPaths[pid] {
			continue
		}
		bw, bh := p.bounds.Width(), p.bounds.Height()
		if bw >= pw*0.92 && bh >= ph*0.92 && p.stroke == nil {
			continue
		}
		if p.isLine {
			if p.stroke == nil || math.Hypot(p.p1.X-p.p0.X, p.p1.Y-p.p0.Y) < 4.0 {
				continue
			}
			shapes = append(shapes, p)
			continue
		}
		if bw < 2.5 && bh < 2.5 {
			continue
		}
		if p.fill == nil && p.stroke == nil {
			continue
		}
		shapes = append(shapes, p)
	}
	allMathFormulas, mathTextUsed, mathShapeUsed := ooxDetectMathFormulas(bodyTexts, shapes, contentW)
	var mathFormulas []ooxExtractedMath
	var inlineMathTexts []ooxExtractedText
	for i := range allMathFormulas {
		mf := allMathFormulas[i]
		if mf.display {
			mathFormulas = append(mathFormulas, mf)
		} else {
			cp := mf
			fs := min(max(mf.bounds.Height()*0.82, bodySize*0.85), max(bodySize*1.5, 16.0))
			inlineMathTexts = append(inlineMathTexts, ooxExtractedText{
				text:        mf.expr,
				bounds:      mf.bounds,
				unrotBounds: mf.bounds,
				baselineY:   mf.bounds.Min.Y + mf.bounds.Height()*0.78,
				fontFamily:  "Cambria Math",
				fontSize:    fs,
				color:       gfxgo.Black,
				inlineMath:  &cp,
				order:       mf.order,
			})
		}
	}
	if len(mathTextUsed) > 0 || len(inlineMathTexts) > 0 {
		var kept []ooxExtractedText
		if bodyTextsModified {
			kept = bodyTexts[:0]
		} else {
			kept = make([]ooxExtractedText, 0, len(bodyTexts)+len(inlineMathTexts))
		}
		for _, tx := range bodyTexts {
			if !mathTextUsed[tx.order] {
				kept = append(kept, tx)
			}
		}
		kept = append(kept, inlineMathTexts...)
		bodyTexts = kept
		bodyTextsModified = true
		bodyTextsAlteredBeyondSkip = true
	}
	if len(mathShapeUsed) > 0 {
		keptShapes := shapes[:0]
		for si, sp := range shapes {
			if !mathShapeUsed[si] {
				keptShapes = append(keptShapes, sp)
			}
		}
		shapes = keptShapes
	}
	pageFootnotes, fnTextOrds, fnSepIdx := ooxExtractPageFootnotes(bodyTexts, shapes, mLeft, mBot, contentW, ph)
	if len(fnTextOrds) > 0 {
		var kept []ooxExtractedText
		if bodyTextsModified {
			kept = bodyTexts[:0]
		} else {
			kept = make([]ooxExtractedText, 0, len(bodyTexts))
		}
		for _, tx := range bodyTexts {
			if !fnTextOrds[tx.order] {
				kept = append(kept, tx)
			}
		}
		bodyTexts = kept
		bodyTextsModified = true
		bodyTextsAlteredBeyondSkip = true
	}
	if fnSepIdx >= 0 && fnSepIdx < len(shapes) {
		shapes = append(shapes[:fnSepIdx], shapes[fnSepIdx+1:]...)
	}
	footnoteLineY := 0.0
	for _, sp := range shapes {
		if ooxIsHorizontalRule(sp, contentW*0.15) && sp.bounds.Width() <= contentW*0.48 && sp.bounds.Min.X <= mLeft+24.0 && sp.bounds.Min.Y >= ph*0.70 && sp.bounds.Max.Y <= ph-mBot {
			footnoteLineY = sp.bounds.Max.Y
			break
		}
	}
	preserveVec := ep.ooxExport.PreserveVectors
	aggressiveRasterVec := preserveVec != nil && !*preserveVec
	minClusterCount := 3
	if aggressiveRasterVec {
		minClusterCount = 2
	}
	var extraImages []ooxExtractedImage
	var charts []ooxExtractedChart
	if len(shapes) >= 2 {
		var candIdx []int
		for si, sp := range shapes {
			if sp.bounds.Width() < pw*0.94 && sp.bounds.Height() < ph*0.80 {
				candIdx = append(candIdx, si)
			}
		}
		if len(candIdx) >= 2 {
			sort.SliceStable(candIdx, func(i, j int) bool {
				return shapes[candIdx[i]].bounds.Min.X < shapes[candIdx[j]].bounds.Min.X
			})
			parent := make([]int, len(candIdx))
			for i := range parent {
				parent[i] = i
			}
			find := func(x int) int {
				for parent[x] != x {
					parent[x] = parent[parent[x]]
					x = parent[x]
				}
				return x
			}
			for a := 0; a < len(candIdx); a++ {
				ba := shapes[candIdx[a]].bounds
				expA := gfxgo.Rect{Min: gfxgo.Pt(ba.Min.X-8, ba.Min.Y-8), Max: gfxgo.Pt(ba.Max.X+8, ba.Max.Y+8)}
				for b := a + 1; b < len(candIdx); b++ {
					bb := shapes[candIdx[b]].bounds
					if bb.Min.X > expA.Max.X {
						break
					}
					if !expA.Intersect(bb).Empty() {
						ra, rb := find(a), find(b)
						if ra != rb {
							parent[ra] = rb
						}
					}
				}
			}
			groups := make(map[int][]int)
			var groupRoots []int
			for i := range candIdx {
				r := find(i)
				if _, exists := groups[r]; !exists {
					groupRoots = append(groupRoots, r)
				}
				groups[r] = append(groups[r], candIdx[i])
			}
			rasterized := make(map[int]bool)
			consumedTextOrd := make(map[int]bool)
			for _, root := range groupRoots {
				gIdxs := groups[root]
				if len(gIdxs) < 2 {
					continue
				}
				hasCustom := false
				hasComplexPaint := false
				lineCnt, boxCnt := 0, 0
				colors := make(map[uint32]bool)
				var ub gfxgo.Rect
				sub := make([]ooxExtractedPath, 0, len(gIdxs))
				minOrd := shapes[gIdxs[0]].order
				for idxPos, si := range gIdxs {
					sp := shapes[si]
					if sp.order < minOrd {
						minOrd = sp.order
					}
					if sp.custom {
						hasCustom = true
					}
					if ooxPathHasComplexPaint(sp) {
						hasComplexPaint = true
					}
					if sp.isLine {
						lineCnt++
					} else {
						boxCnt++
					}
					if sp.fill != nil && sp.fill.Kind == ooxgo.ScenePaintSolid {
						c := sp.fill.Color
						colors[uint32(clampUnitByte(float64(c.R)))|uint32(clampUnitByte(float64(c.G)))<<8|uint32(clampUnitByte(float64(c.B)))<<16] = true
					}
					if sp.stroke != nil && sp.stroke.Paint.Kind == ooxgo.ScenePaintSolid {
						c := sp.stroke.Paint.Color
						colors[uint32(clampUnitByte(float64(c.R)))|uint32(clampUnitByte(float64(c.G)))<<8|uint32(clampUnitByte(float64(c.B)))<<16] = true
					}
					if idxPos == 0 {
						ub = sp.bounds
					} else {
						ub = ub.Union(sp.bounds)
					}
					sub = append(sub, sp)
				}
				remChartTexts := bodyTexts
				if len(consumedTextOrd) > 0 {
					remChartTexts = make([]ooxExtractedText, 0, len(bodyTexts))
					for _, tx := range bodyTexts {
						if !consumedTextOrd[tx.order] {
							remChartTexts = append(remChartTexts, tx)
						}
					}
				}
				if ch, chBox, chTextOrds, okChart := ooxDetectStructuredChartCluster(sub, remChartTexts, ub); okChart && ch != nil {
					charts = append(charts, ooxExtractedChart{bounds: chBox, chart: ch, order: minOrd})
					for _, si := range gIdxs {
						rasterized[si] = true
					}
					for ord := range chTextOrds {
						consumedTextOrd[ord] = true
					}
					continue
				}
				if len(gIdxs) < minClusterCount {
					continue
				}
				hasWideRule := false
				for _, sp := range sub {
					if ooxIsHorizontalRule(sp, contentW*0.45) {
						hasWideRule = true
						break
					}
				}
				if hasWideRule && !hasCustom && !hasComplexPaint && len(gIdxs) < 5 {
					continue
				}
				isMultiColorLogo := hasCustom && len(colors) >= 2 && ub.Width() <= contentW*0.85 && ub.Height() <= ph*0.60
				isDiagram := len(gIdxs) >= 5 && (lineCnt >= 2 || hasCustom) && (boxCnt >= 2 || hasCustom) && ub.Width() >= 40.0 && ub.Height() >= 30.0 && ub.Width() <= pw*0.92 && ub.Height() <= ph*0.72
				isComplexGraphic := hasComplexPaint && ub.Width() >= 16.0 && ub.Height() >= 16.0 && ub.Width() <= pw*0.95 && ub.Height() <= ph*0.80
				isAggressiveGraphic := aggressiveRasterVec && (hasCustom || hasComplexPaint || len(gIdxs) >= 3) && ub.Width() >= 16.0 && ub.Height() >= 16.0 && ub.Width() <= pw*0.95 && ub.Height() <= ph*0.80
				if !isMultiColorLogo && !isDiagram && !isComplexGraphic && !isAggressiveGraphic {
					continue
				}
				var innerTexts []ooxExtractedText
				innerChars := 0
				if isDiagram || isAggressiveGraphic {
					expUB := gfxgo.Rect{Min: gfxgo.Pt(ub.Min.X-2, ub.Min.Y-2), Max: gfxgo.Pt(ub.Max.X+2, ub.Max.Y+2)}
					for _, tx := range bodyTexts {
						if !consumedTextOrd[tx.order] && ooxBoxCenterInRect(tx.bounds, expUB) && ooxIsFigureOrTableCaption(tx.text) == "" {
							innerTexts = append(innerTexts, tx)
							innerChars += utf8.RuneCountInString(strings.TrimSpace(tx.text))
						}
					}
					if innerChars > 140 && lineCnt < 2 {
						continue
					}
				}
				if imgData, imgFmt, ok, drawnOrds := ooxRasterizePathClusterWithInfo(ctx, ep, sub, innerTexts, ub); ok {
					allInnerDrawn := len(innerTexts) == 0
					if len(innerTexts) > 0 && len(drawnOrds) > 0 {
						allInnerDrawn = true
						for _, tx := range innerTexts {
							if strings.TrimSpace(tx.text) != "" && !drawnOrds[tx.order] {
								allInnerDrawn = false
								break
							}
						}
					}
					extraImages = append(extraImages, ooxExtractedImage{
						bounds:  ub,
						data:    imgData,
						format:  imgFmt,
						isStamp: (isMultiColorLogo && !isDiagram) || (len(innerTexts) > 0 && !allInnerDrawn),
						order:   minOrd,
					})
					for _, si := range gIdxs {
						rasterized[si] = true
					}
					for _, tx := range innerTexts {
						if drawnOrds[tx.order] {
							consumedTextOrd[tx.order] = true
						}
					}
				}
			}
			if len(rasterized) > 0 {
				kept := shapes[:0]
				for si, sp := range shapes {
					if !rasterized[si] {
						kept = append(kept, sp)
					}
				}
				shapes = kept
			}
			if len(consumedTextOrd) > 0 {
				var kept []ooxExtractedText
				if bodyTextsModified {
					kept = bodyTexts[:0]
				} else {
					kept = make([]ooxExtractedText, 0, len(bodyTexts))
				}
				for _, tx := range bodyTexts {
					if !consumedTextOrd[tx.order] {
						kept = append(kept, tx)
					}
				}
				bodyTexts = kept
				bodyTextsModified = true
				bodyTextsAlteredBeyondSkip = true
			}
		}
	}
	allImages := make([]ooxExtractedImage, 0, len(ep.images)+len(extraImages))
	for _, im := range ep.images {
		if len(im.data) > 0 && im.bounds.Width() >= 4.0 && im.bounds.Height() >= 4.0 {
			allImages = append(allImages, im)
		}
	}
	for _, im := range extraImages {
		if len(im.data) > 0 && im.bounds.Width() >= 4.0 && im.bounds.Height() >= 4.0 {
			allImages = append(allImages, im)
		}
	}
	var cards []ooxLayoutCard
	remTexts, remShapes, remImages := bodyTexts, shapes, allImages
	if layoutMode != OOXLayoutFlow {
		cards, remTexts, remShapes, remImages = ooxDetectCardRegions(ep, bodyTexts, shapes, allImages)
		if len(cards) > 0 {
			bodyTextsModified = true
			bodyTextsAlteredBeyondSkip = true
		}
	}
	allBodyLines := rawLines
	if bodyTextsAlteredBeyondSkip {
		allBodyLines = ooxClusterTextLinesSorted(remTexts)
	} else if bodyTextsModified && len(skipLines) > 0 {
		allBodyLines = make([]ooxVisualLine, 0, max(len(rawLines)-len(skipLines), 0))
		for i, ln := range rawLines {
			if !skipLines[i] {
				allBodyLines = append(allBodyLines, ln)
			}
		}
	}
	tocByLine := make(map[string]ooxTOCLineResult, len(allBodyLines))
	tocCount := 0
	for _, ln := range allBodyLines {
		if _, exists := tocByLine[ln.text]; !exists {
			left, page, isPureDots, okT := ooxParseTOCLine(ln.text)
			tocByLine[ln.text] = ooxTOCLineResult{parsed: true, left: left, page: page, isPureDots: isPureDots, isEntry: okT}
		}
		if tocByLine[ln.text].isEntry {
			tocCount++
		}
	}
	isTOCPage := tocCount >= 4
	atoms := make([]ooxLayoutAtom, 0, len(remTexts)+len(ep.tables)+len(remImages)+len(cards)+len(remShapes)+len(mathFormulas)+len(charts))
	for i := range remTexts {
		atoms = append(atoms, ooxLayoutAtom{kind: ooxAtomText, bounds: remTexts[i].bounds, order: remTexts[i].order, text: &remTexts[i]})
	}
	for i := range ep.tables {
		atoms = append(atoms, ooxLayoutAtom{kind: ooxAtomTable, bounds: ep.tables[i].framePt, order: ep.tables[i].order, table: &ep.tables[i]})
	}
	for i := range remImages {
		atoms = append(atoms, ooxLayoutAtom{kind: ooxAtomImage, bounds: remImages[i].bounds, order: remImages[i].order, image: &remImages[i]})
	}
	for i := range cards {
		atoms = append(atoms, ooxLayoutAtom{kind: ooxAtomCard, bounds: cards[i].bounds, order: cards[i].order, card: &cards[i]})
	}
	for i := range mathFormulas {
		atoms = append(atoms, ooxLayoutAtom{kind: ooxAtomMath, bounds: mathFormulas[i].bounds, order: mathFormulas[i].order, math: &mathFormulas[i]})
	}
	for i := range charts {
		atoms = append(atoms, ooxLayoutAtom{kind: ooxAtomChart, bounds: charts[i].bounds, order: charts[i].order, chart: &charts[i]})
	}
	var looseShapes []ooxExtractedPath
	for i := range remShapes {
		if ooxIsHorizontalRule(remShapes[i], contentW*0.20) {
			atoms = append(atoms, ooxLayoutAtom{kind: ooxAtomShape, bounds: remShapes[i].bounds, order: remShapes[i].order, shape: &remShapes[i]})
		} else {
			looseShapes = append(looseShapes, remShapes[i])
		}
	}
	contentRect := gfxgo.RectXYWH(mLeft, mTop, contentW, max(ph-mTop-mBot, 72.0))
	var rootRegion *ooxLayoutRegion
	if isTOCPage || layoutMode == OOXLayoutFlow {
		rootRegion = &ooxLayoutRegion{kind: ooxRegionLeaf, bounds: contentRect, atoms: atoms}
	} else {
		rootRegion = ooxBuildXYCutLayout(atoms, contentRect, bodySize, 0)
	}
	hasXYHStack := ooxRegionHasHStack(rootRegion)
	curPageKind := ooxClassifyPageStructure(pageIdx, em.totalPages, ep, allBodyLines, bodySize, hasXYHStack, len(cards), isTOCPage)
	tableAreaH := 0.0
	for _, et := range ep.tables {
		tableAreaH += et.framePt.Height()
	}
	forbidMultiCol := layoutMode == OOXLayoutExact || layoutMode == OOXLayoutFlow || isCover || isTOCPage || len(cards) > 0 || tableAreaH >= (ph-mTop-mBot)*0.40
	colGroups := [][]ooxExtractedText{remTexts}
	colCount := 1
	colGutter := 0.0
	if !forbidMultiCol {
		colGroups, colCount, colGutter = ooxSplitTextColumns(remTexts, pw)
	}
	leftEdge := mLeft
	rightEdge := pw - mRight
	prevEndedWithTOC := false
	if last := em.sink.LastBlock(); last != nil && last.Kind == "sdt" && last.SDT != nil && last.SDT.Tag == "TOC" {
		prevEndedWithTOC = true
	}
	isBgImage := func(im ooxExtractedImage) bool {
		if im.isStamp || im.bounds.Empty() || len(im.data) == 0 {
			return false
		}
		if im.bounds.Width()*im.bounds.Height() < pw*ph*0.45 {
			return false
		}
		if im.bounds.Width() >= pw*0.85 && im.bounds.Height() >= ph*0.85 {
			return true
		}
		for _, ln := range allBodyLines {
			if !im.bounds.Intersect(ln.bounds).Empty() {
				return true
			}
		}
		for _, et := range ep.tables {
			if !et.framePt.Empty() && !im.bounds.Intersect(et.framePt).Empty() {
				return true
			}
		}
		return false
	}
	minTableY := math.Inf(1)
	for _, et := range ep.tables {
		if len(et.table.Rows) == 0 || et.framePt.Empty() {
			continue
		}
		if et.framePt.Min.Y < minTableY {
			minTableY = et.framePt.Min.Y
		}
	}
	minImageY := math.Inf(1)
	for _, im := range remImages {
		if im.isStamp || im.bounds.Empty() || len(im.data) == 0 || isBgImage(im) {
			continue
		}
		if im.bounds.Min.Y < minImageY {
			minImageY = im.bounds.Min.Y
		}
	}
	minOtherY := math.Inf(1)
	for _, card := range cards {
		if !card.bounds.Empty() && card.bounds.Min.Y < minOtherY {
			minOtherY = card.bounds.Min.Y
		}
	}
	for _, ch := range charts {
		if ch.chart != nil && !ch.bounds.Empty() && ch.bounds.Min.Y < minOtherY {
			minOtherY = ch.bounds.Min.Y
		}
	}
	for _, mf := range mathFormulas {
		if len(mf.rawXML) > 0 && !mf.bounds.Empty() && mf.bounds.Min.Y < minOtherY {
			minOtherY = mf.bounds.Min.Y
		}
	}
	firstLineIsTOC := false
	for _, ln := range allBodyLines {
		if tocByLine[ln.text].isPureDots {
			continue
		}
		if tocByLine[ln.text].isEntry && ln.bounds.Min.Y <= minTableY && ln.bounds.Min.Y <= minImageY && ln.bounds.Min.Y <= minOtherY {
			firstLineIsTOC = true
		}
		break
	}
	hasContTOCFirst := prevEndedWithTOC && firstLineIsTOC
	needPageBreak := false
	if pageIdx > 0 && !newSection {
		hasContFirst := (len(ep.tables) > 0 && ep.tables[0].continuedFromPrev && em.lastBlockWasTable) || hasContTOCFirst
		if !hasContFirst {
			if layoutMode == OOXLayoutFlow {
				if curPageKind == ooxPageKindCover || curPageKind == ooxPageKindTOC || curPageKind == ooxPageKindFullTable || em.prevPageKind == ooxPageKindCover || em.prevPageKind == ooxPageKindTOC {
					needPageBreak = true
				}
			} else {
				hasTable := finite(minTableY)
				firstIsTable := hasTable && (len(allBodyLines) == 0 || minTableY <= allBodyLines[0].bounds.Min.Y)
				firstIsH1 := len(allBodyLines) > 0 && detectHeading(&allBodyLines[0], isCover) == 1 && (!hasTable || allBodyLines[0].bounds.Min.Y <= minTableY)
				largeGap := em.prevPageContentBot > 0 && em.prevPageContentBot-em.prevPageBottomY > max((ph-mTop-mBot)*0.30, 80.0)
				structuralBreak := curPageKind == ooxPageKindCover || curPageKind == ooxPageKindCopyright || curPageKind == ooxPageKindTOC || curPageKind == ooxPageKindFullTable || em.prevPageKind == ooxPageKindCover || em.prevPageKind == ooxPageKindCopyright || em.prevPageKind == ooxPageKindTOC || em.prevPageKind == ooxPageKindFullTable || (curPageKind == ooxPageKindComplex && em.prevPageKind == ooxPageKindComplex)
				if structuralBreak || firstIsH1 || (firstIsTable && em.prevPageContentBot > 0 && em.prevPageContentBot-em.prevPageBottomY > 40.0) || (largeGap && curPageKind != ooxPageKindProse) {
					needPageBreak = true
				}
			}
		}
	}
	type paraGeom struct {
		minX float64
		maxX float64
		y    float64
	}
	paraGeomMap := make(map[*ooxgo.WordParagraph]paraGeom)
	tableGeomMap := make(map[*ooxgo.WordTable]gfxgo.Rect)
	emitSinkBlock := func(blk ooxgo.WordBlock) error {
		if blk.Kind == "sdt" && blk.SDT != nil && blk.SDT.Tag == "TOC" {
			if last := em.sink.LastBlock(); last != nil && last.Kind == "sdt" && last.SDT != nil && last.SDT.Tag == "TOC" {
				merged := *last
				sdtCopy := *merged.SDT
				prevCount := len(sdtCopy.Blocks)
				mergedBlocks := make([]ooxgo.WordBlock, 0, prevCount+len(blk.SDT.Blocks))
				mergedBlocks = append(mergedBlocks, sdtCopy.Blocks...)
				mergedBlocks = append(mergedBlocks, blk.SDT.Blocks...)
				if len(blk.SDT.Blocks) > 0 {
					firstAdded := &mergedBlocks[prevCount]
					if firstAdded.Kind == "paragraph" && firstAdded.Paragraph != nil && firstAdded.Paragraph.PageBreakBefore {
						pCopy := *firstAdded.Paragraph
						pCopy.PageBreakBefore = false
						firstAdded.Paragraph = &pCopy
					}
				}
				sdtCopy.Blocks = mergedBlocks
				if sdtCopy.TOCInstr == "" {
					sdtCopy.TOCInstr = blk.SDT.TOCInstr
				}
				merged.SDT = &sdtCopy
				em.sink.ReplaceLastBlock(merged)
				em.curSecHasBlocks = true
				em.lastBlockWasTable = false
				return nil
			}
		}
		if err := em.sink.EmitBlock(blk); err != nil {
			return err
		}
		em.curSecHasBlocks = true
		em.lastBlockWasTable = blk.Kind == "table" && blk.Table != nil
		return nil
	}
	emitFlowBlocksTo := func(target *[]ooxgo.WordBlock, blocks []ooxDocxBlockItem, colLeftEdge, colRightEdge float64, npb bool, allowContMerge bool) (float64, bool, error) {
		colW := max(colRightEdge-colLeftEdge, 60.0)
		var outErr error
		emitPara := func(p ooxgo.WordParagraph, yPos float64) *ooxgo.WordParagraph {
			cp := p
			if target != nil {
				*target = append(*target, ooxgo.WordBlock{Kind: "paragraph", Paragraph: &cp})
				ptr := (*target)[len(*target)-1].Paragraph
				paraGeomMap[ptr] = paraGeom{minX: colLeftEdge, maxX: colRightEdge, y: yPos}
				return ptr
			}
			if outErr == nil {
				outErr = em.sink.EmitBlock(ooxgo.WordBlock{Kind: "paragraph", Paragraph: &cp})
			}
			em.curSecHasBlocks = true
			em.lastBlockWasTable = false
			if last := em.sink.LastBlock(); last != nil && last.Paragraph != nil {
				paraGeomMap[last.Paragraph] = paraGeom{minX: colLeftEdge, maxX: colRightEdge, y: yPos}
				return last.Paragraph
			}
			return &cp
		}
		emitTable := func(wt ooxgo.WordTable, framePt gfxgo.Rect) {
			cp := wt
			if target != nil {
				*target = append(*target, ooxgo.WordBlock{Kind: "table", Table: &cp})
				ptr := (*target)[len(*target)-1].Table
				if !framePt.Empty() {
					tableGeomMap[ptr] = framePt
				}
				return
			}
			if outErr == nil {
				outErr = em.sink.EmitBlock(ooxgo.WordBlock{Kind: "table", Table: &cp})
			}
			em.curSecHasBlocks = true
			em.lastBlockWasTable = true
			if last := em.sink.LastBlock(); last != nil && last.Table != nil && !framePt.Empty() {
				tableGeomMap[last.Table] = framePt
			}
		}
		emitSDT := func(sdt ooxgo.WordSDT) {
			cp := sdt
			if target != nil {
				if cp.Tag == "TOC" && len(*target) > 0 {
					if prev := &(*target)[len(*target)-1]; prev.Kind == "sdt" && prev.SDT != nil && prev.SDT.Tag == "TOC" {
						prevCount := len(prev.SDT.Blocks)
						prev.SDT.Blocks = append(prev.SDT.Blocks, cp.Blocks...)
						if len(cp.Blocks) > 0 {
							firstAdded := &prev.SDT.Blocks[prevCount]
							if firstAdded.Kind == "paragraph" && firstAdded.Paragraph != nil && firstAdded.Paragraph.PageBreakBefore {
								pCopy := *firstAdded.Paragraph
								pCopy.PageBreakBefore = false
								firstAdded.Paragraph = &pCopy
							}
						}
						if prev.SDT.TOCInstr == "" {
							prev.SDT.TOCInstr = cp.TOCInstr
						}
						return
					}
				}
				*target = append(*target, ooxgo.WordBlock{Kind: "sdt", SDT: &cp})
				return
			}
			if outErr == nil {
				outErr = emitSinkBlock(ooxgo.WordBlock{Kind: "sdt", SDT: &cp})
			}
		}
		var activePara *ooxgo.WordParagraph
		var activeParaY float64
		var prevLine *ooxVisualLine
		var activeHeadLevel int
		var activeHeadText string
		var activePitches []float64
		var lastBlockBottom float64
		var pendingFloatRuns []ooxgo.WordRun
		var pendingWrapRuns []ooxgo.WordRun
		var pendingTOCBlocks []ooxgo.WordBlock
		var pendingTOCMetas []ooxDocxPendingTOC
		maxContentY := 0.0
		flushTOC := func() {
			if len(pendingTOCBlocks) == 0 {
				return
			}
			if len(pendingFloatRuns) > 0 {
				lastBlk := &pendingTOCBlocks[len(pendingTOCBlocks)-1]
				if lastBlk.Kind == "paragraph" && lastBlk.Paragraph != nil {
					lastBlk.Paragraph.Runs = append(lastBlk.Paragraph.Runs, pendingFloatRuns...)
					pendingFloatRuns = nil
				}
			}
			em.sink.EnableUpdateFieldsOnOpen()
			sdt := ooxgo.WordSDT{
				Type:     "docPartObj",
				Alias:    "Table of Contents",
				Tag:      "TOC",
				TOCInstr: `TOC \o "1-3" \h \z \u`,
				Blocks:   pendingTOCBlocks,
			}
			emitSDT(sdt)
			if em.doc != nil && len(pendingTOCMetas) > 0 {
				em.pendingTOCs = append(em.pendingTOCs, pendingTOCMetas...)
			}
			pendingTOCBlocks = nil
			pendingTOCMetas = nil
		}
		flushPara := func() {
			if activePara != nil {
				if len(pendingWrapRuns) > 0 {
					activePara.Runs = append(pendingWrapRuns, activePara.Runs...)
					pendingWrapRuns = nil
				}
				if len(activePitches) > 0 {
					sort.Float64s(activePitches)
					medPitch := math.Round(activePitches[len(activePitches)/2]*2.0) / 2.0
					if medPitch >= max(bodySize*0.95, 8.0) && medPitch <= max(bodySize*2.6, 36.0) {
						activePara.LineSpacing = medPitch
						activePara.LineRule = "atLeast"
					}
				}
				if em.bmIndex != nil {
					if activeHeadLevel > 0 {
						if bmName := em.bmIndex.EnsureHeadingBookmark(activeHeadText, pageIdx); bmName != "" {
							em.sink.BindBookmark(bmName, activePara)
						}
					} else {
						var pTxt strings.Builder
						for _, r := range activePara.Runs {
							pTxt.WriteString(r.Text)
						}
						if bmName := em.bmIndex.MatchReservedHeadingAt(pTxt.String(), pageIdx); bmName != "" {
							em.sink.BindBookmark(bmName, activePara)
						}
					}
				}
				emitPara(*activePara, activeParaY)
				if prevLine != nil {
					lastBlockBottom = prevLine.bounds.Max.Y
					if lastBlockBottom > maxContentY {
						maxContentY = lastBlockBottom
					}
				}
				activePara = nil
				prevLine = nil
				activeHeadLevel = 0
				activeHeadText = ""
				activePitches = activePitches[:0]
			}
		}
		for bi := 0; bi < len(blocks); bi++ {
			blk := blocks[bi]
			if blk.kind != ooxDocxBlockLine {
				flushTOC()
			}
			switch blk.kind {
			case ooxDocxBlockChart:
				flushPara()
				ch := blk.chart
				if ch == nil || ch.chart == nil {
					continue
				}
				w := max(ch.bounds.Width(), 180.0)
				h := max(ch.bounds.Height(), 120.0)
				if w > colW && w > 0 {
					scale := colW / w
					w *= scale
					h *= scale
				}
				sb := 4.0
				if lastBlockBottom > 0 && ch.bounds.Min.Y > lastBlockBottom+2.0 {
					sb = min(ch.bounds.Min.Y-lastBlockBottom, 24.0)
				}
				emitPara(ooxgo.WordParagraph{
					Align:               "center",
					ExplicitAlign:       true,
					SpaceBefore:         sb,
					SpaceAfter:          4.0,
					ExplicitSpaceBefore: true,
					ExplicitSpaceAfter:  true,
					SnapToGrid:          &falseVal,
					PageBreakBefore:     npb,
					Runs: []ooxgo.WordRun{{
						Chart: &ooxgo.WordChart{
							Chart:  ch.chart,
							Width:  w,
							Height: h,
							Inline: true,
							Alt:    ch.chart.Title,
						},
					}},
				}, ch.bounds.Min.Y)
				lastBlockBottom = ch.bounds.Max.Y
				if lastBlockBottom > maxContentY {
					maxContentY = lastBlockBottom
				}
				npb = false
			case ooxDocxBlockTable:
				flushPara()
				if allowContMerge && blk.table.continuedFromPrev && em.lastBlockWasTable && (target == nil || len(*target) == 0) {
					if last := em.sink.LastBlock(); last != nil && last.Table != nil && len(last.Table.ColWidths) == len(blk.table.table.Columns) {
						contWT := ooxBuildWordTable(*blk.table, colW, colLeftEdge, colRightEdge)
						startRow := min(blk.table.repeatedHeaderRows, max(len(contWT.Rows)-1, 0))
						last.Table.Rows = append(last.Table.Rows, contWT.Rows[startRow:]...)
						lastBlockBottom = blk.table.framePt.Max.Y
						if lastBlockBottom > maxContentY {
							maxContentY = lastBlockBottom
						}
						allowContMerge = false
						npb = false
						continue
					}
				}
				if npb {
					emitPara(ooxgo.WordParagraph{
						PageBreakBefore:     true,
						SpaceBefore:         0,
						SpaceAfter:          0,
						ExplicitSpaceBefore: true,
						ExplicitSpaceAfter:  true,
						LineSpacing:         1,
						LineRule:            "exact",
						SnapToGrid:          &falseVal,
						Runs:                []ooxgo.WordRun{{FontSize: 1}},
					}, blk.y)
					npb = false
				}
				wt := ooxBuildWordTable(*blk.table, colW, colLeftEdge, colRightEdge)
				emitTable(wt, blk.table.framePt)
				lastBlockBottom = blk.table.framePt.Max.Y
				if lastBlockBottom > maxContentY {
					maxContentY = lastBlockBottom
				}
			case ooxDocxBlockMath:
				flushPara()
				mf := blk.math
				if mf == nil || len(mf.rawXML) == 0 {
					continue
				}
				mAlign := "center"
				lG := mf.bounds.Min.X - colLeftEdge
				rG := colRightEdge - mf.bounds.Max.X
				if lG < 18.0 && rG > 48.0 {
					mAlign = "left"
				}
				sb := 4.0
				if lastBlockBottom > 0 && mf.bounds.Min.Y > lastBlockBottom+2.0 {
					sb = min(mf.bounds.Min.Y-lastBlockBottom, 24.0)
				}
				emitPara(ooxgo.WordParagraph{
					Align:               mAlign,
					ExplicitAlign:       true,
					SpaceBefore:         sb,
					SpaceAfter:          4.0,
					ExplicitSpaceBefore: true,
					ExplicitSpaceAfter:  true,
					SnapToGrid:          &falseVal,
					PageBreakBefore:     npb,
					MathPara: &ooxgo.MathFormula{
						RawXML:  mf.rawXML,
						Display: true,
						Align:   mAlign,
					},
				}, mf.bounds.Min.Y)
				lastBlockBottom = mf.bounds.Max.Y
				if lastBlockBottom > maxContentY {
					maxContentY = lastBlockBottom
				}
				npb = false
			case ooxDocxBlockImage:
				w := blk.image.bounds.Width()
				h := blk.image.bounds.Height()
				if w > colW && w > 0 {
					scale := colW / w
					w *= scale
					h *= scale
				}
				if blk.image.isStamp {
					flushPara()
					wImg := ooxgo.WordImage{
						Data:           blk.image.data,
						Format:         blk.image.format,
						Width:          min(blk.image.bounds.Width(), colW),
						Height:         blk.image.bounds.Height(),
						Inline:         false,
						X:              blk.image.bounds.Min.X,
						Y:              0,
						Wrap:           "none",
						Rotation:       blk.image.rotation,
						FlipH:          blk.image.flipH,
						FlipV:          blk.image.flipV,
						Crop:           blk.image.crop,
						PresetGeometry: blk.image.presetGeom,
						AdjustValues:   blk.image.adjustValues,
						Anchor: &ooxgo.WordAnchor{
							RelFromH:     "page",
							RelFromV:     "paragraph",
							PosX:         blk.image.bounds.Min.X,
							PosY:         0,
							HasPosX:      true,
							HasPosY:      true,
							AllowOverlap: true,
						},
					}
					if strings.EqualFold(blk.image.format, "svg") {
						wImg.SVGData = blk.image.data
					}
					pendingFloatRuns = append(pendingFloatRuns, ooxgo.WordRun{Image: &wImg, LinkURI: blk.image.linkURI, FontSize: 1})
					continue
				}
				if isBgImage(*blk.image) && (len(allBodyLines) > 0 || len(ep.tables) > 0) {
					wImg := ooxgo.WordImage{
						Data:           blk.image.data,
						Format:         blk.image.format,
						Width:          max(blk.image.bounds.Width(), 4.0),
						Height:         max(blk.image.bounds.Height(), 4.0),
						Inline:         false,
						X:              blk.image.bounds.Min.X,
						Y:              blk.image.bounds.Min.Y,
						BehindDoc:      true,
						Wrap:           "none",
						Rotation:       blk.image.rotation,
						FlipH:          blk.image.flipH,
						FlipV:          blk.image.flipV,
						Crop:           blk.image.crop,
						PresetGeometry: blk.image.presetGeom,
						AdjustValues:   blk.image.adjustValues,
						Anchor: &ooxgo.WordAnchor{
							RelFromH:     "page",
							RelFromV:     "page",
							PosX:         blk.image.bounds.Min.X,
							PosY:         blk.image.bounds.Min.Y,
							HasPosX:      true,
							HasPosY:      true,
							BehindDoc:    true,
							AllowOverlap: true,
						},
					}
					if strings.EqualFold(blk.image.format, "svg") {
						wImg.SVGData = blk.image.data
					}
					pendingFloatRuns = append(pendingFloatRuns, ooxgo.WordRun{Image: &wImg, LinkURI: blk.image.linkURI, FontSize: 1})
					continue
				}
				sideBySide := false
				if !isCover && !isTOCPage && blk.image.bounds.Width() < colW*0.65 && blk.image.bounds.Width() >= 16.0 && blk.image.bounds.Height() >= 16.0 {
					checkOverlap := func(ln *ooxVisualLine) bool {
						if ln == nil || ooxIsFigureOrTableCaption(ln.text) != "" {
							return false
						}
						vOv := min(ln.bounds.Max.Y, blk.image.bounds.Max.Y) - max(ln.bounds.Min.Y, blk.image.bounds.Min.Y)
						if vOv < min(ln.bounds.Height(), blk.image.bounds.Height())*0.30 {
							return false
						}
						return ln.bounds.Min.X >= blk.image.bounds.Max.X-4.0 || blk.image.bounds.Min.X >= ln.bounds.Max.X-4.0
					}
					for look := bi + 1; look < len(blocks) && look <= bi+3; look++ {
						if blocks[look].kind == ooxDocxBlockLine && checkOverlap(blocks[look].line) {
							sideBySide = true
							break
						}
					}
					if !sideBySide && prevLine != nil && checkOverlap(prevLine) {
						sideBySide = true
					}
				}
				if sideBySide {
					wImg := ooxBuildFloatingWrapImage(*blk.image, colW, colLeftEdge, colRightEdge)
					if activePara != nil {
						activePara.Runs = append([]ooxgo.WordRun{{Image: &wImg, LinkURI: blk.image.linkURI}}, activePara.Runs...)
					} else {
						pendingWrapRuns = append(pendingWrapRuns, ooxgo.WordRun{Image: &wImg, LinkURI: blk.image.linkURI})
					}
					if blk.image.bounds.Max.Y > maxContentY {
						maxContentY = blk.image.bounds.Max.Y
					}
					continue
				}
				flushPara()
				wImg := ooxgo.WordImage{
					Data:           blk.image.data,
					Format:         blk.image.format,
					Width:          max(w, 4.0),
					Height:         max(h, 4.0),
					Inline:         true,
					Rotation:       blk.image.rotation,
					FlipH:          blk.image.flipH,
					FlipV:          blk.image.flipV,
					Crop:           blk.image.crop,
					PresetGeometry: blk.image.presetGeom,
					AdjustValues:   blk.image.adjustValues,
				}
				if strings.EqualFold(blk.image.format, "svg") {
					wImg.SVGData = blk.image.data
				}
				pAlign := "left"
				lG := blk.image.bounds.Min.X - colLeftEdge
				rG := colRightEdge - blk.image.bounds.Max.X
				if lG > 12 && rG > 12 && math.Abs(lG-rG) <= max(colW*0.12, 14.0) {
					pAlign = "center"
				} else if lG > colW*0.25 && rG <= 20 {
					pAlign = "right"
				}
				keepNextFig := bi+1 < len(blocks) && blocks[bi+1].kind == ooxDocxBlockLine && ooxIsFigureOrTableCaption(blocks[bi+1].line.text) == "figure"
				imgSB := 0.0
				if lastBlockBottom > 0 && blk.image.bounds.Min.Y > lastBlockBottom+2.0 {
					capLim := 24.0
					if isCover {
						capLim = 160.0
					}
					imgSB = min(blk.image.bounds.Min.Y-lastBlockBottom, capLim)
				}
				emitPara(ooxgo.WordParagraph{
					Align:               pAlign,
					ExplicitAlign:       pAlign != "left",
					SpaceBefore:         imgSB,
					SpaceAfter:          2,
					ExplicitSpaceBefore: true,
					ExplicitSpaceAfter:  true,
					KeepNext:            keepNextFig,
					SnapToGrid:          &falseVal,
					PageBreakBefore:     npb,
					Runs:                []ooxgo.WordRun{{Image: &wImg, LinkURI: blk.image.linkURI}},
				}, blk.image.bounds.Min.Y)
				lastBlockBottom = blk.image.bounds.Max.Y
				if lastBlockBottom > maxContentY {
					maxContentY = lastBlockBottom
				}
				npb = false
			case ooxDocxBlockShape:
				sp := blk.shape
				if ooxIsHorizontalRule(*sp, colW*0.20) {
					flushPara()
					extractRuleStroke := func(s *ooxExtractedPath) *ooxgo.SceneStroke {
						if s.stroke != nil {
							cp := *s.stroke
							return &cp
						}
						if s.fill != nil && s.fill.Kind == ooxgo.ScenePaintSolid {
							return &ooxgo.SceneStroke{Paint: *s.fill, Width: max(s.bounds.Height(), 0.75)}
						}
						return nil
					}
					stroke := extractRuleStroke(sp)
					if stroke != nil {
						indL := max(sp.bounds.Min.X-colLeftEdge, 0.0)
						indR := max(colRightEdge-sp.bounds.Max.X, 0.0)
						if target == nil {
							indL = max(sp.bounds.Min.X-mLeft, 0.0)
							indR = max((pw-mRight)-sp.bounds.Max.X, 0.0)
						}
						isDouble := false
						var gapPt float64
						var stroke2 *ooxgo.SceneStroke
						if bi+1 < len(blocks) && blocks[bi+1].kind == ooxDocxBlockShape {
							sp2 := blocks[bi+1].shape
							if ooxIsHorizontalRule(*sp2, colW*0.20) && math.Abs(sp2.bounds.Min.X-sp.bounds.Min.X) <= 10.0 && math.Abs(sp2.bounds.Max.X-sp.bounds.Max.X) <= 10.0 {
								dy := sp2.bounds.Center().Y - sp.bounds.Center().Y
								if dy > 0.3 && dy <= 7.5 {
									if s2 := extractRuleStroke(sp2); s2 != nil {
										isDouble = true
										gapPt = dy
										stroke2 = s2
										bi++
									}
								}
							}
						}
						sb := 0.0
						if lastBlockBottom > 0 && sp.bounds.Min.Y > lastBlockBottom {
							capLim := 36.0
							if isCover {
								capLim = 200.0
							}
							sb = min(max(sp.bounds.Min.Y-lastBlockBottom, 0.0), capLim)
						}
						if isDouble && math.Abs(stroke.Width-stroke2.Width) <= 0.6 && gapPt <= 2.5 && stroke.Paint.Color == stroke2.Paint.Color {
							emitPara(ooxgo.WordParagraph{
								PageBreakBefore:     npb,
								SpaceBefore:         sb,
								SpaceAfter:          2,
								ExplicitSpaceBefore: true,
								ExplicitSpaceAfter:  true,
								LineSpacing:         2,
								LineRule:            "exact",
								SnapToGrid:          &falseVal,
								IndentLeft:          indL,
								IndentRight:         indR,
								ExplicitIndentLeft:  indL > 0.5,
								ExplicitIndentRight: indR > 0.5,
								Borders:             [4]*ooxgo.SceneStroke{nil, nil, stroke, nil},
								ExplicitBorders:     [4]bool{false, false, true, false},
								BorderStyles:        [4]string{"", "", "double", ""},
								Runs:                []ooxgo.WordRun{{FontSize: 2}},
							}, sp.bounds.Min.Y)
							lastBlockBottom = blocks[bi].shape.bounds.Max.Y
						} else {
							emitPara(ooxgo.WordParagraph{
								PageBreakBefore:     npb,
								SpaceBefore:         sb,
								SpaceAfter:          0,
								ExplicitSpaceBefore: true,
								ExplicitSpaceAfter:  true,
								LineSpacing:         2,
								LineRule:            "exact",
								SnapToGrid:          &falseVal,
								IndentLeft:          indL,
								IndentRight:         indR,
								ExplicitIndentLeft:  indL > 0.5,
								ExplicitIndentRight: indR > 0.5,
								Borders:             [4]*ooxgo.SceneStroke{nil, nil, stroke, nil},
								ExplicitBorders:     [4]bool{false, false, true, false},
								Runs:                []ooxgo.WordRun{{FontSize: 2}},
							}, sp.bounds.Min.Y)
							if isDouble {
								emitPara(ooxgo.WordParagraph{
									SpaceBefore:         0,
									SpaceAfter:          2,
									ExplicitSpaceBefore: true,
									ExplicitSpaceAfter:  true,
									LineSpacing:         max(gapPt, 1.5),
									LineRule:            "exact",
									SnapToGrid:          &falseVal,
									IndentLeft:          indL,
									IndentRight:         indR,
									ExplicitIndentLeft:  indL > 0.5,
									ExplicitIndentRight: indR > 0.5,
									Borders:             [4]*ooxgo.SceneStroke{nil, nil, stroke2, nil},
									ExplicitBorders:     [4]bool{false, false, true, false},
									Runs:                []ooxgo.WordRun{{FontSize: 1}},
								}, sp.bounds.Max.Y)
								lastBlockBottom = blocks[bi].shape.bounds.Max.Y
							} else {
								lastBlockBottom = sp.bounds.Max.Y
							}
						}
						if lastBlockBottom > maxContentY {
							maxContentY = lastBlockBottom
						}
						npb = false
						continue
					}
				}
				w := max(sp.bounds.Width(), 1.0)
				h := max(sp.bounds.Height(), 1.0)
				preset := sp.preset
				if sp.isLine {
					preset = "line"
				}
				if preset == "" {
					preset = "rect"
				}
				if sp.fill != nil && sp.fillRule == gfxgo.FillEvenOdd && sp.custom && !sp.path.Empty() {
					if imgData, imgFmt, okR := ooxRasterizePathCluster(ctx, ep, []ooxExtractedPath{*sp}, nil, sp.bounds); okR {
						wImg := ooxgo.WordImage{
							Data:   imgData,
							Format: imgFmt,
							Width:  w,
							Height: h,
							Inline: false,
							Anchor: &ooxgo.WordAnchor{
								RelFromH:     "page",
								RelFromV:     "page",
								PosX:         sp.bounds.Min.X,
								PosY:         sp.bounds.Min.Y,
								HasPosX:      true,
								HasPosY:      true,
								BehindDoc:    true,
								AllowOverlap: true,
							},
						}
						if strings.EqualFold(imgFmt, "svg") {
							wImg.SVGData = imgData
						}
						pendingFloatRuns = append(pendingFloatRuns, ooxgo.WordRun{Image: &wImg, FontSize: 1})
						continue
					}
				}
				ws := ooxgo.WordShape{
					PresetGeometry: preset,
					Width:          w,
					Height:         h,
					Inline:         false,
					IsConnector:    sp.isLine,
					X:              sp.bounds.Min.X,
					Y:              sp.bounds.Min.Y,
					Rotation:       sp.rotation,
					Fill:           sp.fill,
					Stroke:         sp.stroke,
					BehindDoc:      true,
					Wrap:           "none",
					Anchor: &ooxgo.WordAnchor{
						RelFromH:     "page",
						RelFromV:     "page",
						PosX:         sp.bounds.Min.X,
						PosY:         sp.bounds.Min.Y,
						HasPosX:      true,
						HasPosY:      true,
						BehindDoc:    true,
						AllowOverlap: true,
					},
				}
				if sp.custom && !sp.path.Empty() {
					localPath := sp.path.Transform(gfxgo.Translate(-sp.bounds.Min.X, -sp.bounds.Min.Y))
					ws.CustomPath = &localPath
				}
				if sp.isLine {
					if sp.p1.X < sp.p0.X {
						ws.FlipH = true
					}
					if sp.p1.Y < sp.p0.Y {
						ws.FlipV = true
					}
				}
				pendingFloatRuns = append(pendingFloatRuns, ooxgo.WordRun{Shape: &ws, FontSize: 1})
			case ooxDocxBlockLine:
				ln := blk.line
				if ln.text == "" {
					continue
				}
				rot := 0.0
				if len(ln.items) > 0 {
					rot = ln.items[0].rotation
				}
				if math.Abs(rot) > 3.0 {
					tb := ln.bounds
					if len(ln.items) == 1 && !ln.items[0].unrotBounds.Empty() {
						tb = ln.items[0].unrotBounds
					}
					boxW := max(tb.Width()+max(ln.fontSize*0.8, 8.0), 16.0)
					boxH := max(tb.Height()+max(ln.fontSize*0.4, 4.0), 12.0)
					cx, cy := tb.Center().X, tb.Center().Y
					ws := ooxgo.WordShape{
						PresetGeometry: "rect",
						Width:          boxW,
						Height:         boxH,
						Inline:         false,
						X:              cx - boxW*0.5,
						Y:              cy - boxH*0.5,
						Rotation:       rot,
						Wrap:           "none",
						TextPadding:    [4]float64{0, 0, 0, 0},
						HasTextPadding: [4]bool{true, true, true, true},
						Blocks: []ooxgo.WordBlock{{
							Kind: "paragraph",
							Paragraph: &ooxgo.WordParagraph{
								Align:               "center",
								ExplicitAlign:       true,
								SpaceBefore:         0,
								SpaceAfter:          0,
								ExplicitSpaceBefore: true,
								ExplicitSpaceAfter:  true,
								SnapToGrid:          &falseVal,
								Runs:                lineToRuns(ln, "", false),
							},
						}},
						Anchor: &ooxgo.WordAnchor{
							RelFromH:     "page",
							RelFromV:     "page",
							PosX:         cx - boxW*0.5,
							PosY:         cy - boxH*0.5,
							HasPosX:      true,
							HasPosY:      true,
							AllowOverlap: true,
						},
					}
					pendingFloatRuns = append(pendingFloatRuns, ooxgo.WordRun{Shape: &ws, FontSize: 1})
					continue
				}
				var tocLeft, tocPage string
				var isPureDots, isTOCEntry bool
				if blk.toc.parsed {
					tocLeft, tocPage, isPureDots, isTOCEntry = blk.toc.left, blk.toc.page, blk.toc.isPureDots, blk.toc.isEntry
				} else {
					tocLeft, tocPage, isPureDots, isTOCEntry = ooxParseTOCLine(ln.text)
				}
				if isPureDots {
					continue
				}
				if isTOCEntry {
					flushPara()
					sb := 0.0
					if lastBlockBottom > 0 && ln.bounds.Min.Y > lastBlockBottom+2.0 {
						sb = min(ln.bounds.Min.Y-lastBlockBottom, 24.0)
					}
					indL := min(max(ln.bounds.Min.X-colLeftEdge, 0.0), colW*0.35)
					fam := "宋体"
					clr := gfxgo.Black
					bold := false
					if len(ln.items) > 0 {
						if ln.items[0].fontFamily != "" {
							fam = ln.items[0].fontFamily
						}
						clr = ln.items[0].color
						bold = ln.items[0].bold
					}
					pageHasTOC = true
					var tocURI string
					if em.bmIndex != nil {
						em.bmIndex.MarkFrontMatterPage(pageIdx)
						if key := ooxNormalizeHeadingKey(tocLeft); key != "" {
							if bm, ok := em.bmIndex.byHeading[key]; ok {
								tocURI = "#" + bm
							}
						}
					}
					wasUnresolved := tocURI == "" || (em.bmIndex != nil && !em.bmIndex.boundNames[strings.TrimPrefix(tocURI, "#")])
					if tocURI == "" && em.bmIndex != nil {
						tocURI = em.bmIndex.ReserveTOCTargetAt(tocLeft, tocPage, pageIdx)
					} else if em.bmIndex != nil {
						_ = em.bmIndex.ReserveTOCTargetAt(tocLeft, tocPage, pageIdx)
					}
					leftRun := ooxgo.WordRun{Text: tocLeft, FontSize: ln.fontSize, Bold: bold, ExplicitBold: true, Color: clr, LinkURI: tocURI}
					ooxApplyWordRunFonts(&leftRun, fam, "", "")
					pageRun := ooxgo.WordRun{Text: tocPage, FontSize: ln.fontSize, Bold: bold, ExplicitBold: true, Color: clr, LinkURI: tocURI}
					ooxApplyWordRunFonts(&pageRun, "Times New Roman", "Times New Roman", fam)
					tocPageBreak := false
					if len(pendingTOCBlocks) == 0 && npb {
						tocPageBreak = true
						npb = false
					}
					tocLvl := 1
					if indL >= 18.0 {
						tocLvl = 2
					}
					if indL >= 36.0 {
						tocLvl = 3
					}
					tocP := ooxgo.WordParagraph{
						StyleID:             "TOC" + strconv.Itoa(tocLvl),
						PageBreakBefore:     tocPageBreak,
						Align:               "left",
						ExplicitAlign:       true,
						SpaceBefore:         sb,
						SpaceAfter:          0,
						ExplicitSpaceBefore: true,
						ExplicitSpaceAfter:  true,
						LineSpacing:         max(ln.fontSize*1.35, 13.0),
						LineRule:            "atLeast",
						SnapToGrid:          &falseVal,
						IndentLeft:          indL,
						ExplicitIndentLeft:  indL > 1.5,
						TabStops:            []ooxgo.WordTabStop{{Pos: colW, Align: "right", Leader: "dot"}},
						Runs:                []ooxgo.WordRun{leftRun, {Tab: true}, pageRun},
					}
					pendingTOCBlocks = append(pendingTOCBlocks, ooxgo.WordBlock{Kind: "paragraph", Paragraph: &tocP})
					tocSeq := em.tocEntrySeq
					em.tocEntrySeq++
					if wasUnresolved && em.doc != nil {
						pendingTOCMetas = append(pendingTOCMetas, ooxDocxPendingTOC{
							seq:            tocSeq,
							placeholderURI: tocURI,
							tocLeft:        tocLeft,
							tocPage:        tocPage,
						})
					}
					lastBlockBottom = ln.bounds.Max.Y
					if lastBlockBottom > maxContentY {
						maxContentY = lastBlockBottom
					}
					continue
				}
				flushTOC()
				calcSpaceBefore := func() float64 {
					if lastBlockBottom > 0 {
						gap := ln.bounds.Min.Y - lastBlockBottom
						if gap > 2.0 {
							if isCover {
								return math.Round(min(gap, 220.0)*2.0) / 2.0
							}
							return math.Round(min(gap*0.75, 48.0)*2.0) / 2.0
						}
						return 0
					}
					if isCover && ln.bounds.Min.Y > mTop+12.0 {
						return math.Round(min(ln.bounds.Min.Y-mTop, 180.0)*2.0) / 2.0
					}
					return 0
				}
				if lvl := detectHeading(ln, isCover); lvl > 0 {
					align := detectAlign(ln, colLeftEdge, colRightEdge)
					if activePara != nil && activeHeadLevel == lvl && align == "center" && activePara.Align == "center" && prevLine != nil {
						vGap := ln.bounds.Min.Y - prevLine.bounds.Max.Y
						lineH := max(prevLine.bounds.Height(), prevLine.fontSize)
						if vGap >= -2.0 && vGap <= lineH*1.25 && math.Abs(ln.fontSize-prevLine.fontSize) <= 2.0 {
							activePara.Runs = append(activePara.Runs, ooxgo.WordRun{Break: true})
							activePara.Runs = append(activePara.Runs, lineToRuns(ln, "", true)...)
							activeHeadText += " " + ln.text
							prevLine = ln
							continue
						}
					}
					flushPara()
					sb := calcSpaceBefore()
					if sb == 0 && lastBlockBottom > 0 {
						sb = 4.0
					}
					p := ooxgo.WordParagraph{
						StyleID:             "Heading" + strconv.Itoa(lvl),
						OutlineLevel:        lvl,
						Align:               align,
						ExplicitAlign:       true,
						SpaceBefore:         sb,
						SpaceAfter:          0,
						ExplicitSpaceBefore: true,
						ExplicitSpaceAfter:  true,
						LineSpacing:         1.1,
						SnapToGrid:          &falseVal,
						KeepNext:            true,
						KeepLines:           true,
						PageBreakBefore:     npb,
						Runs:                lineToRuns(ln, "", true),
					}
					activePara = &p
					activeParaY = ln.bounds.Min.Y
					prevLine = ln
					activeHeadLevel = lvl
					activeHeadText = ln.text
					npb = false
					continue
				}
				if activeHeadLevel > 0 {
					flushPara()
				}
				if ooxIsCodeLine(ln.text) {
					flushPara()
					sb := 0.0
					if lastBlockBottom > 0 && ln.bounds.Min.Y > lastBlockBottom+max(ln.fontSize*0.8, 8.0) {
						sb = min((ln.bounds.Min.Y-lastBlockBottom)*0.65, 24.0)
					}
					indL := min(max(ln.bounds.Min.X-colLeftEdge, 0.0), colW*0.65)
					emitPara(ooxgo.WordParagraph{
						Align:               "left",
						ExplicitAlign:       true,
						SpaceBefore:         sb,
						SpaceAfter:          0,
						ExplicitSpaceBefore: true,
						ExplicitSpaceAfter:  true,
						LineSpacing:         max(ln.fontSize*1.22, 10.0),
						LineRule:            "atLeast",
						SnapToGrid:          &falseVal,
						IndentLeft:          indL,
						ExplicitIndentLeft:  indL > 1.0,
						PageBreakBefore:     npb,
						Runs:                lineToRuns(ln, "", false),
					}, ln.bounds.Min.Y)
					lastBlockBottom = ln.bounds.Max.Y
					if lastBlockBottom > maxContentY {
						maxContentY = lastBlockBottom
					}
					npb = false
					continue
				}
				if tabRuns, tabStops, isTabbed := buildTabbedLine(ln, colLeftEdge, colRightEdge, isCover); isTabbed {
					flushPara()
					sb := calcSpaceBefore()
					indL := max(ln.bounds.Min.X-colLeftEdge, 0.0)
					emitPara(ooxgo.WordParagraph{
						Align:                "left",
						ExplicitAlign:        true,
						ExplicitOutlineLevel: isCover,
						SpaceBefore:          sb,
						SpaceAfter:           0,
						ExplicitSpaceBefore:  true,
						ExplicitSpaceAfter:   true,
						LineSpacing:          1.08,
						SnapToGrid:           &falseVal,
						IndentLeft:           indL,
						ExplicitIndentLeft:   indL > 2.0,
						TabStops:             tabStops,
						PageBreakBefore:      npb,
						Runs:                 tabRuns,
					}, ln.bounds.Min.Y)
					lastBlockBottom = ln.bounds.Max.Y
					if lastBlockBottom > maxContentY {
						maxContentY = lastBlockBottom
					}
					npb = false
					continue
				}
				capKind := ooxIsFigureOrTableCaption(ln.text)
				isInFootnote := footnoteLineY > 0 && ln.bounds.Min.Y > footnoteLineY
				listSpec, isList := ooxDetectListSpec(ln.text)
				semListLvl := 0
				for _, it := range ln.items {
					if it.semListLevel > semListLvl {
						semListLvl = it.semListLevel
					}
				}
				if capKind != "" || isCover || isTOCPage || (target != nil && ln.fontSize < bodySize*0.88) {
					isList = false
					listSpec = ooxListSpec{}
				}
				listLbl := listSpec.label
				align := detectAlign(ln, colLeftEdge, colRightEdge)
				if isCover && ln.fontSize >= 18.0 && ln.bounds.Width() >= colW*0.75 {
					charCnt := utf8.RuneCountInString(strings.ReplaceAll(ln.text, " ", ""))
					if charCnt >= 4 && ln.bounds.Width()/float64(charCnt) >= ln.fontSize*1.45 {
						align = "distribute"
					}
				}
				runs := lineToRuns(ln, listLbl, false)
				canMerge := false
				if !isCover && !isTOCPage && !isList && !isInFootnote && capKind == "" && activePara != nil && prevLine != nil {
					prevCapKind := ooxIsFigureOrTableCaption(prevLine.text)
					vGap := ln.bounds.Min.Y - prevLine.bounds.Max.Y
					lineH := max(prevLine.bounds.Height(), prevLine.fontSize)
					sameSize := math.Abs(ln.fontSize-prevLine.fontSize) <= 1.2
					sameCat := lineMainCategory(ln) == lineMainCategory(prevLine)
					sameBold := (ln.boldRatio >= 0.6) == (prevLine.boldRatio >= 0.6)
					prevFilled := colRightEdge-prevLine.bounds.Max.X <= max(bodySize*2.4, 24.0)
					prevShortLine := prevLine.bounds.Width() < colW*0.65
					curIsNewClause := ooxIsStandardClauseLine(ln.text) > 0
					if prevCapKind == "" && !curIsNewClause && vGap >= -2.0 && vGap <= max(lineH*0.95, bodySize*1.15) && sameSize && sameCat && sameBold {
						if activePara.ListLabel != "" || activePara.ListID > 0 {
							if (align == "left" || align == "justify") && ln.bounds.Min.X >= colLeftEdge+bodySize*0.5 && (prevFilled || (!prevShortLine && !endsSentence(prevLine.text))) {
								canMerge = true
							}
						} else if (align == "left" || align == "justify") && (activePara.Align == "left" || activePara.Align == "justify") {
							newFirstIndent := ln.bounds.Min.X-colLeftEdge > max(bodySize*1.3, 14.0) && math.Abs(ln.bounds.Min.X-prevLine.bounds.Min.X) > max(bodySize*0.8, 8.0)
							curFlushLeft := ln.bounds.Min.X-colLeftEdge <= max(bodySize*0.9, 10.0)
							if !newFirstIndent && (prevFilled || (!prevShortLine && curFlushLeft && !endsSentence(prevLine.text))) {
								canMerge = true
							}
						}
					}
				}
				if canMerge {
					if align == "justify" && activePara.Align == "left" {
						activePara.Align = "justify"
					}
					if activePara.ListLabel == "" && activePara.ListID == 0 && activePara.FirstLine > 0 && math.Abs(ln.bounds.Min.X-prevLine.bounds.Min.X) <= 4.0 && ln.bounds.Min.X-colLeftEdge > max(bodySize*1.0, 10.0) {
						activePara.IndentLeft = min(ln.bounds.Min.X-colLeftEdge, colW*0.35)
						activePara.ExplicitIndentLeft = true
						activePara.FirstLine = 0
						activePara.ExplicitFirstLine = false
					}
					if len(activePara.Runs) > 0 && len(runs) > 0 {
						prevTxt := activePara.Runs[len(activePara.Runs)-1].Text
						nextTxt := runs[0].Text
						if prevTxt != "" && nextTxt != "" {
							lastR, _ := utf8.DecodeLastRuneInString(prevTxt)
							firstR, _ := utf8.DecodeRuneInString(nextTxt)
							if lastR < 128 && firstR < 128 && !unicode.IsSpace(lastR) && !unicode.IsSpace(firstR) && lastR != '-' && lastR != '/' {
								runs[0].Text = " " + runs[0].Text
							}
						}
					}
					pitch := 0.0
					if ln.baselineY > 0 && prevLine.baselineY > 0 && ln.baselineY > prevLine.baselineY {
						pitch = ln.baselineY - prevLine.baselineY
					} else {
						pitch = ln.bounds.Center().Y - prevLine.bounds.Center().Y
					}
					if pitch >= max(prevLine.fontSize*0.95, 8.0) && pitch <= max(prevLine.fontSize*2.6, 36.0) {
						activePitches = append(activePitches, pitch)
					}
					activePara.Runs = append(activePara.Runs, runs...)
					prevLine = ln
				} else {
					flushPara()
					sb := calcSpaceBefore()
					keepNext := false
					keepLines := false
					if capKind == "table" && bi+1 < len(blocks) && blocks[bi+1].kind == ooxDocxBlockTable {
						keepNext = true
						keepLines = true
					} else if capKind == "figure" {
						keepLines = true
					}
					p := ooxgo.WordParagraph{
						Align:                align,
						ExplicitAlign:        true,
						ExplicitOutlineLevel: isCover,
						SpaceBefore:          sb,
						SpaceAfter:           0,
						ExplicitSpaceBefore:  true,
						ExplicitSpaceAfter:   true,
						LineSpacing:          1.08,
						SnapToGrid:           &falseVal,
						KeepNext:             keepNext,
						KeepLines:            keepLines,
						PageBreakBefore:      npb,
						Runs:                 runs,
					}
					if isList {
						ind := min(max(ln.bounds.Min.X-colLeftEdge, 0.0), colW*0.45)
						listID, listLvl, lErr := em.listMgr.Resolve(listSpec, ind, semListLvl, ln.fontSize)
						if lErr != nil && outErr == nil {
							outErr = lErr
						}
						p.ListID = listID
						p.ListLevel = listLvl
						p.ListLabel = listLbl
						lblW := estimateLabelWidth(listLbl, ln.fontSize)
						p.IndentLeft = max(ind+lblW, float64(listLvl+1)*18.0)
						p.FirstLine = -lblW
						p.ExplicitIndentLeft = true
						p.ExplicitFirstLine = true
					} else if align == "left" || align == "justify" {
						if ind := ln.bounds.Min.X - colLeftEdge; ind > max(bodySize*1.1, 10.0) && ind < colW*0.42 {
							p.FirstLine = ind
							p.ExplicitFirstLine = true
						}
						if rInd := colRightEdge - ln.bounds.Max.X; align == "justify" && rInd > max(bodySize*1.2, 12.0) && rInd < colW*0.35 {
							p.IndentRight = rInd
							p.ExplicitIndentRight = true
						}
					} else if align == "right" {
						if rInd := colRightEdge - ln.bounds.Max.X; rInd > 4.0 && rInd < colW*0.45 {
							p.IndentRight = rInd
							p.ExplicitIndentRight = true
						}
					}
					activePara = &p
					activeParaY = ln.bounds.Min.Y
					prevLine = ln
					npb = false
				}
			}
		}
		flushTOC()
		flushPara()
		if len(pendingWrapRuns) > 0 {
			emitPara(ooxgo.WordParagraph{
				PageBreakBefore:     npb,
				SpaceBefore:         0,
				SpaceAfter:          2,
				ExplicitSpaceBefore: true,
				ExplicitSpaceAfter:  true,
				SnapToGrid:          &falseVal,
				Runs:                pendingWrapRuns,
			}, 0)
			npb = false
		}
		if len(pendingFloatRuns) > 0 {
			emitPara(ooxgo.WordParagraph{
				PageBreakBefore:     npb,
				SpaceBefore:         0,
				SpaceAfter:          0,
				ExplicitSpaceBefore: true,
				ExplicitSpaceAfter:  true,
				LineSpacing:         1,
				LineRule:            "exact",
				SnapToGrid:          &falseVal,
				Runs:                pendingFloatRuns,
			}, 0)
			npb = false
		}
		return maxContentY, npb, outErr
	}
	pageMaxY := 0.0
	emitAtomSlice := func(target *[]ooxgo.WordBlock, list []ooxLayoutAtom, lEdge, rEdge float64, npb bool, reuseLines []ooxVisualLine, allowCont bool) (float64, bool, error) {
		textCount := 0
		nonTextCount := 0
		for _, a := range list {
			if a.kind == ooxAtomText {
				if a.text != nil {
					textCount++
				}
			} else {
				nonTextCount++
			}
		}
		var subLines []ooxVisualLine
		if reuseLines != nil && textCount == len(remTexts) {
			subLines = reuseLines
		} else if textCount > 0 {
			subTexts := make([]ooxExtractedText, 0, textCount)
			for _, a := range list {
				if a.kind == ooxAtomText && a.text != nil && strings.TrimSpace(a.text.text) != "" {
					subTexts = append(subTexts, *a.text)
				}
			}
			subLines = ooxClusterTextLinesInPlace(subTexts)
		}
		blocks := make([]ooxDocxBlockItem, 0, nonTextCount+len(subLines))
		for _, a := range list {
			switch a.kind {
			case ooxAtomTable:
				if a.table != nil {
					blocks = append(blocks, ooxDocxBlockItem{kind: ooxDocxBlockTable, y: a.table.framePt.Min.Y, table: a.table})
				}
			case ooxAtomImage:
				if a.image != nil {
					blocks = append(blocks, ooxDocxBlockItem{kind: ooxDocxBlockImage, y: a.image.bounds.Min.Y, image: a.image})
				}
			case ooxAtomShape:
				if a.shape != nil {
					blocks = append(blocks, ooxDocxBlockItem{kind: ooxDocxBlockShape, y: a.shape.bounds.Min.Y, shape: a.shape})
				}
			case ooxAtomMath:
				if a.math != nil {
					blocks = append(blocks, ooxDocxBlockItem{kind: ooxDocxBlockMath, y: a.math.bounds.Min.Y, math: a.math})
				}
			case ooxAtomChart:
				if a.chart != nil {
					blocks = append(blocks, ooxDocxBlockItem{kind: ooxDocxBlockChart, y: a.chart.bounds.Min.Y, chart: a.chart})
				}
			}
		}
		for i := range subLines {
			blocks = append(blocks, ooxDocxBlockItem{kind: ooxDocxBlockLine, y: subLines[i].bounds.Min.Y, line: &subLines[i], toc: tocByLine[subLines[i].text]})
		}
		sort.SliceStable(blocks, func(i, j int) bool { return blocks[i].y < blocks[j].y })
		return emitFlowBlocksTo(target, blocks, lEdge, rEdge, npb, allowCont)
	}
	var emitRegion func(node *ooxLayoutRegion, target *[]ooxgo.WordBlock, lEdge, rEdge float64, depth int, npb bool, allowCont bool) (float64, bool, error)
	emitRegion = func(node *ooxLayoutRegion, target *[]ooxgo.WordBlock, lEdge, rEdge float64, depth int, npb bool, allowCont bool) (float64, bool, error) {
		if node == nil {
			return 0, npb, nil
		}
		availW := max(rEdge-lEdge, 60.0)
		switch node.kind {
		case ooxRegionCard:
			if node.card == nil {
				return 0, npb, nil
			}
			card := *node.card
			var cardBlocks []ooxgo.WordBlock
			var cardItems []ooxDocxBlockItem
			cardLines := ooxClusterTextLinesSorted(card.texts)
			for i := range cardLines {
				cardItems = append(cardItems, ooxDocxBlockItem{kind: ooxDocxBlockLine, y: cardLines[i].bounds.Min.Y, line: &cardLines[i]})
			}
			for i := range card.images {
				cardItems = append(cardItems, ooxDocxBlockItem{kind: ooxDocxBlockImage, y: card.images[i].bounds.Min.Y, image: &card.images[i]})
			}
			sort.SliceStable(cardItems, func(i, j int) bool { return cardItems[i].y < cardItems[j].y })
			cPadL := min(card.bounds.Min.X+4.0, card.bounds.Max.X-12.0)
			cPadR := max(card.bounds.Max.X-4.0, cPadL+24.0)
			_, _, cErr := emitFlowBlocksTo(&cardBlocks, cardItems, cPadL, cPadR, false, false)
			if cErr != nil {
				return 0, npb, cErr
			}
			if ooxCardCanUseParagraphShading(card, cardBlocks, availW) {
				ooxApplyCardParagraphShading(card, cardBlocks, availW, lEdge, npb)
				appliedPB := false
				if npb && len(cardBlocks) > 0 && cardBlocks[0].Paragraph != nil && cardBlocks[0].Paragraph.PageBreakBefore {
					appliedPB = true
				}
				if target != nil {
					*target = append(*target, cardBlocks...)
				} else {
					for _, cb := range cardBlocks {
						if err := emitSinkBlock(cb); err != nil {
							return 0, npb, err
						}
					}
				}
				if appliedPB {
					npb = false
				}
				return card.bounds.Max.Y, npb, nil
			}
			if npb {
				pbBlk := ooxgo.WordBlock{Kind: "paragraph", Paragraph: &ooxgo.WordParagraph{
					PageBreakBefore:     true,
					SpaceBefore:         0,
					SpaceAfter:          0,
					ExplicitSpaceBefore: true,
					ExplicitSpaceAfter:  true,
					LineSpacing:         1,
					LineRule:            "exact",
					SnapToGrid:          &falseVal,
					Runs:                []ooxgo.WordRun{{FontSize: 1}},
				}}
				if target != nil {
					*target = append(*target, pbBlk)
				} else {
					if err := emitSinkBlock(pbBlk); err != nil {
						return 0, npb, err
					}
				}
				npb = false
			}
			cardTbl := ooxNewCardContainerTable(card, availW, lEdge, cardBlocks)
			if target != nil {
				*target = append(*target, ooxgo.WordBlock{Kind: "table", Table: &cardTbl})
			} else {
				if err := emitSinkBlock(ooxgo.WordBlock{Kind: "table", Table: &cardTbl}); err != nil {
					return 0, npb, err
				}
				em.lastBlockWasTable = false
			}
			return card.bounds.Max.Y, npb, nil
		case ooxRegionVStack:
			maxY := 0.0
			for _, ch := range node.children {
				y, rem, err := emitRegion(ch, target, lEdge, rEdge, depth, npb, allowCont)
				if err != nil {
					return maxY, rem, err
				}
				if y > maxY {
					maxY = y
				}
				npb = rem
				allowCont = false
			}
			return maxY, npb, nil
		case ooxRegionHStack:
			if layoutMode != OOXLayoutExact && !isCover && !isTOCPage {
				if floatImg, textNode, okFloat := ooxRegionExtractFloatSideImage(node, availW); okFloat {
					var textBlocks []ooxgo.WordBlock
					yT, _, err := emitRegion(textNode, &textBlocks, lEdge, rEdge, depth+1, false, false)
					if err != nil {
						return yT, npb, err
					}
					wImg := ooxBuildFloatingWrapImage(*floatImg, availW, lEdge, rEdge)
					attached := false
					for idx := range textBlocks {
						if textBlocks[idx].Kind == "paragraph" && textBlocks[idx].Paragraph != nil {
							if npb {
								textBlocks[idx].Paragraph.PageBreakBefore = true
								npb = false
							}
							textBlocks[idx].Paragraph.Runs = append([]ooxgo.WordRun{{Image: &wImg, LinkURI: floatImg.linkURI}}, textBlocks[idx].Paragraph.Runs...)
							attached = true
							break
						}
					}
					if !attached {
						textBlocks = append([]ooxgo.WordBlock{{
							Kind: "paragraph",
							Paragraph: &ooxgo.WordParagraph{
								PageBreakBefore:     npb,
								SpaceBefore:         0,
								SpaceAfter:          2,
								ExplicitSpaceBefore: true,
								ExplicitSpaceAfter:  true,
								SnapToGrid:          &falseVal,
								Runs:                []ooxgo.WordRun{{Image: &wImg, LinkURI: floatImg.linkURI}},
							},
						}}, textBlocks...)
						npb = false
					}
					if target != nil {
						*target = append(*target, textBlocks...)
					} else {
						for _, tb := range textBlocks {
							if err := em.sink.EmitBlock(tb); err != nil {
								return max(yT, floatImg.bounds.Max.Y), npb, err
							}
							em.curSecHasBlocks = true
						}
						em.lastBlockWasTable = false
					}
					return max(yT, floatImg.bounds.Max.Y), npb, nil
				}
			}
			useLayoutTable := false
			if layoutMode == OOXLayoutAuto {
				useLayoutTable = !isCover && !isTOCPage && depth <= 1 && availW >= 140.0 && len(node.children) >= 2 && len(node.children) <= 4
			}
			if layoutMode == OOXLayoutExact && !isCover && !isTOCPage {
				var floatRuns []ooxgo.WordRun
				maxY := node.bounds.Max.Y
				for ci, ch := range node.children {
					var cellBlocks []ooxgo.WordBlock
					y, _, err := emitRegion(ch, &cellBlocks, ch.bounds.Min.X, ch.bounds.Max.X, depth+1, false, false)
					if err != nil {
						return maxY, npb, err
					}
					if y > maxY {
						maxY = y
					}
					if len(cellBlocks) == 0 {
						continue
					}
					boxW := max(ch.bounds.Width()+8.0, 24.0)
					boxH := max(ch.bounds.Height()+6.0, 16.0)
					ws := ooxgo.WordShape{
						PresetGeometry: "rect",
						Width:          min(boxW, pw-ch.bounds.Min.X),
						Height:         min(boxH, ph-ch.bounds.Min.Y),
						Inline:         false,
						X:              ch.bounds.Min.X,
						Y:              ch.bounds.Min.Y,
						Wrap:           "none",
						TextPadding:    [4]float64{0, 0, 0, 0},
						HasTextPadding: [4]bool{true, true, true, true},
						Blocks:         cellBlocks,
						Anchor: &ooxgo.WordAnchor{
							RelFromH:       "page",
							RelFromV:       "page",
							PosX:           ch.bounds.Min.X,
							PosY:           ch.bounds.Min.Y,
							HasPosX:        true,
							HasPosY:        true,
							AllowOverlap:   true,
							RelativeHeight: 251658240 + ci*16,
						},
					}
					floatRuns = append(floatRuns, ooxgo.WordRun{Shape: &ws, FontSize: 1})
				}
				if len(floatRuns) > 0 {
					hostBlk := ooxgo.WordBlock{
						Kind: "paragraph",
						Paragraph: &ooxgo.WordParagraph{
							PageBreakBefore:     npb,
							SpaceBefore:         0,
							SpaceAfter:          0,
							ExplicitSpaceBefore: true,
							ExplicitSpaceAfter:  true,
							LineSpacing:         1,
							LineRule:            "exact",
							SnapToGrid:          &falseVal,
							Runs:                floatRuns,
						},
					}
					if target != nil {
						*target = append(*target, hostBlk)
					} else {
						if err := em.sink.EmitBlock(hostBlk); err != nil {
							return maxY, npb, err
						}
						em.curSecHasBlocks = true
						em.lastBlockWasTable = false
					}
					npb = false
				}
				return maxY, npb, nil
			}
			if useLayoutTable {
				nCols := len(node.children)
				colWidths := make([]float64, nCols)
				spanX := max(node.bounds.Width(), 1.0)
				rawSum := 0.0
				for ci, ch := range node.children {
					w := max(ch.bounds.Width(), 36.0)
					colWidths[ci] = w
					rawSum += w
				}
				if rawSum <= 0 {
					rawSum = spanX
				}
				for ci := range colWidths {
					colWidths[ci] = max(availW*colWidths[ci]/rawSum, 36.0)
				}
				cells := make([]ooxgo.WordTableCell, nCols)
				maxY := 0.0
				for ci, ch := range node.children {
					var cellBlocks []ooxgo.WordBlock
					cPadL, cPadR := 4.0, 4.0
					if ci == 0 {
						cPadL = 0
					}
					if ci == nCols-1 {
						cPadR = 0
					}
					y, _, err := emitRegion(ch, &cellBlocks, ch.bounds.Min.X, ch.bounds.Max.X, depth+1, false, false)
					if err != nil {
						return maxY, npb, err
					}
					if y > maxY {
						maxY = y
					}
					cells[ci] = ooxgo.WordTableCell{
						Width:         colWidths[ci],
						VerticalAlign: "top",
						Padding:       [4]float64{2.0, cPadR, 2.0, cPadL},
						HasPadding:    [4]bool{true, true, true, true},
						Blocks:        cellBlocks,
					}
				}
				if npb {
					pbBlk := ooxgo.WordBlock{Kind: "paragraph", Paragraph: &ooxgo.WordParagraph{
						PageBreakBefore:     true,
						SpaceBefore:         0,
						SpaceAfter:          0,
						ExplicitSpaceBefore: true,
						ExplicitSpaceAfter:  true,
						LineSpacing:         1,
						LineRule:            "exact",
						SnapToGrid:          &falseVal,
						Runs:                []ooxgo.WordRun{{FontSize: 1}},
					}}
					if target != nil {
						*target = append(*target, pbBlk)
					} else {
						if err := em.sink.EmitBlock(pbBlk); err != nil {
							return maxY, npb, err
						}
						em.curSecHasBlocks = true
					}
					npb = false
				}
				lt := ooxNewBorderlessLayoutTable(colWidths, cells)
				if target != nil {
					*target = append(*target, ooxgo.WordBlock{Kind: "table", Table: &lt})
				} else {
					if err := em.sink.EmitBlock(ooxgo.WordBlock{Kind: "table", Table: &lt}); err != nil {
						return maxY, npb, err
					}
					em.curSecHasBlocks = true
					em.lastBlockWasTable = false
				}
				return maxY, npb, nil
			}
			maxY := 0.0
			for _, ch := range node.children {
				y, rem, err := emitRegion(ch, target, lEdge, rEdge, depth+1, npb, allowCont)
				if err != nil {
					return maxY, rem, err
				}
				if y > maxY {
					maxY = y
				}
				npb = rem
				allowCont = false
			}
			return maxY, npb, nil
		default:
			var reuse []ooxVisualLine
			if node == rootRegion {
				reuse = allBodyLines
			}
			return emitAtomSlice(target, node.atoms, lEdge, rEdge, npb, reuse, allowCont)
		}
	}
	attachPageAnnotations := func(blockSlices ...*[]ooxgo.WordBlock) {
		var pendingPageReserved []string
		if em.bmIndex != nil && !isCover && !pageHasTOC {
			pendingPageReserved = em.bmIndex.TakePendingPageBookmarks(pageIdx)
		}
		if len(pendingPageComments) == 0 && len(pendingPageBMs) == 0 && len(pageFootnotes) == 0 && len(pendingPageReserved) == 0 && len(ep.ocrTexts) == 0 {
			return
		}
		type paraTarget struct {
			p           *ooxgo.WordParagraph
			hostPara    *ooxgo.WordParagraph
			hostShape   *ooxgo.WordShape
			minX        float64
			maxX        float64
			y           float64
			inShapeTxbx bool
		}
		var paraTargets []paraTarget
		var floatHostParas []*ooxgo.WordParagraph
		var hostSlice *[]ooxgo.WordBlock
		isPureFloatHost := func(p *ooxgo.WordParagraph) bool {
			if p == nil || p.MathPara != nil {
				return false
			}
			hasShapeContent := false
			for i := range p.Runs {
				r := &p.Runs[i]
				if strings.TrimSpace(r.Text) != "" || r.Math != nil {
					return false
				}
				if r.Shape != nil && len(r.Shape.Blocks) > 0 {
					hasShapeContent = true
				}
			}
			return hasShapeContent
		}
		var collectBlocks func(blks *[]ooxgo.WordBlock, hostPara *ooxgo.WordParagraph, hostShape *ooxgo.WordShape, inTxbx bool, defMinX, defMaxX, defY float64)
		var collectPara func(p *ooxgo.WordParagraph, hostPara *ooxgo.WordParagraph, hostShape *ooxgo.WordShape, inTxbx bool, defMinX, defMaxX, defY float64)
		collectPara = func(p *ooxgo.WordParagraph, hostPara *ooxgo.WordParagraph, hostShape *ooxgo.WordShape, inTxbx bool, defMinX, defMaxX, defY float64) {
			if p == nil {
				return
			}
			for ri := range p.Runs {
				sh := p.Runs[ri].Shape
				if sh == nil || len(sh.Blocks) == 0 {
					continue
				}
				sx, sy := sh.X, sh.Y
				if sh.Anchor != nil {
					if sh.Anchor.HasPosX {
						sx = sh.Anchor.PosX
					}
					if sh.Anchor.HasPosY {
						sy = sh.Anchor.PosY
					}
				}
				sMaxX := sx + max(sh.Width, 1.0)
				outerHost := hostPara
				outerShape := hostShape
				if !inTxbx {
					outerHost = p
					outerShape = sh
				}
				collectBlocks(&sh.Blocks, outerHost, outerShape, true, sx, sMaxX, sy)
			}
			if !inTxbx && isPureFloatHost(p) {
				floatHostParas = append(floatHostParas, p)
				return
			}
			gm, okG := paraGeomMap[p]
			if !okG {
				gm = paraGeom{minX: defMinX, maxX: defMaxX, y: defY}
			}
			paraTargets = append(paraTargets, paraTarget{
				p:           p,
				hostPara:    hostPara,
				hostShape:   hostShape,
				minX:        gm.minX,
				maxX:        gm.maxX,
				y:           gm.y,
				inShapeTxbx: inTxbx,
			})
		}
		collectBlocks = func(blks *[]ooxgo.WordBlock, hostPara *ooxgo.WordParagraph, hostShape *ooxgo.WordShape, inTxbx bool, defMinX, defMaxX, defY float64) {
			if blks == nil {
				return
			}
			for i := range *blks {
				blk := &(*blks)[i]
				switch blk.Kind {
				case "paragraph":
					if blk.Paragraph != nil {
						collectPara(blk.Paragraph, hostPara, hostShape, inTxbx, defMinX, defMaxX, defY+float64(i)*14.0)
					}
				case "table":
					if blk.Table != nil {
						tMinX, tMaxX, tY, rowStep := defMinX, defMaxX, defY+float64(i)*14.0, 16.0
						if fr, okF := tableGeomMap[blk.Table]; okF && !fr.Empty() {
							tMinX, tMaxX, tY = fr.Min.X, fr.Max.X, fr.Min.Y
							if len(blk.Table.Rows) > 0 {
								rowStep = fr.Height() / float64(len(blk.Table.Rows))
							}
						}
						for rIdx := range blk.Table.Rows {
							rowY := tY + float64(rIdx)*rowStep
							cells := blk.Table.Rows[rIdx].Cells
							colStep := (tMaxX - tMinX) / float64(max(len(cells), 1))
							for cIdx := range cells {
								cMinX := tMinX + float64(cIdx)*colStep
								cMaxX := cMinX + colStep
								collectBlocks(&cells[cIdx].Blocks, hostPara, hostShape, inTxbx, cMinX, cMaxX, rowY)
							}
						}
					}
				case "sdt":
					if blk.SDT != nil {
						collectBlocks(&blk.SDT.Blocks, hostPara, hostShape, inTxbx, defMinX, defMaxX, defY+float64(i)*14.0)
					}
				}
			}
		}
		for _, bs := range blockSlices {
			if bs == nil {
				continue
			}
			hostSlice = bs
			collectBlocks(bs, nil, nil, false, mLeft, pw-mRight, 0)
		}
		ensureHost := func() *ooxgo.WordParagraph {
			if len(paraTargets) > 0 {
				return paraTargets[0].p
			}
			if len(floatHostParas) > 0 {
				return floatHostParas[0]
			}
			if hostSlice == nil {
				return nil
			}
			host := ooxgo.WordParagraph{
				SpaceBefore:         0,
				SpaceAfter:          0,
				ExplicitSpaceBefore: true,
				ExplicitSpaceAfter:  true,
				LineSpacing:         1,
				LineRule:            "exact",
				SnapToGrid:          &falseVal,
				Runs:                []ooxgo.WordRun{{Text: " ", FontSize: 1}},
			}
			*hostSlice = append(*hostSlice, ooxgo.WordBlock{Kind: "paragraph", Paragraph: &host})
			ptr := (*hostSlice)[len(*hostSlice)-1].Paragraph
			paraTargets = append(paraTargets, paraTarget{p: ptr, minX: mLeft, maxX: pw - mRight, y: 0})
			return ptr
		}
		ensureMainFlowHost := func() *ooxgo.WordParagraph {
			for i := len(paraTargets) - 1; i >= 0; i-- {
				if !paraTargets[i].inShapeTxbx {
					return paraTargets[i].p
				}
			}
			if len(floatHostParas) > 0 {
				return floatHostParas[len(floatHostParas)-1]
			}
			for i := len(paraTargets) - 1; i >= 0; i-- {
				if paraTargets[i].hostPara != nil {
					return paraTargets[i].hostPara
				}
			}
			return ensureHost()
		}
		findNearestByY := func(yPt float64) *ooxgo.WordParagraph {
			if len(paraTargets) == 0 {
				return ensureHost()
			}
			best := paraTargets[0]
			bestDist := math.Abs(best.y - yPt)
			for _, cand := range paraTargets[1:] {
				d := math.Abs(cand.y - yPt)
				if d < bestDist || (math.Abs(d-bestDist) < 0.5 && cand.minX < best.minX) {
					bestDist = d
					best = cand
				}
			}
			return best.p
		}
		findNearestByRect := func(r gfxgo.Rect) *ooxgo.WordParagraph {
			if len(paraTargets) == 0 {
				return ensureHost()
			}
			cx := r.Center().X
			cy := r.Min.Y
			scoreOf := func(t paraTarget) float64 {
				hPen := 0.0
				if cx < t.minX {
					hPen = t.minX - cx
				} else if cx > t.maxX {
					hPen = cx - t.maxX
				}
				return math.Abs(t.y-cy) + hPen*2.0
			}
			best := paraTargets[0]
			bestScore := scoreOf(best)
			for _, cand := range paraTargets[1:] {
				if sc := scoreOf(cand); sc < bestScore {
					bestScore = sc
					best = cand
				}
			}
			return best.p
		}
		for _, bm := range pendingPageBMs {
			if em.bmIndex != nil && em.bmIndex.boundNames[bm.name] {
				continue
			}
			if targetP := findNearestByY(bm.topPt); targetP != nil {
				em.sink.BindBookmark(bm.name, targetP)
				if em.bmIndex != nil {
					em.bmIndex.boundNames[bm.name] = true
				}
			}
		}
		if len(pendingPageReserved) > 0 {
			if targetP := ensureHost(); targetP != nil {
				for _, bmName := range pendingPageReserved {
					em.sink.BindBookmark(bmName, targetP)
				}
			}
		}
		for _, cm := range pendingPageComments {
			if targetP := findNearestByRect(cm.bounds); targetP != nil {
				em.sink.AddComment(cm.author, cm.text, targetP)
			}
		}
		if len(pageFootnotes) > 0 {
			insertFnAfterShape := func(host *ooxgo.WordParagraph, sh *ooxgo.WordShape, fnID int) {
				if host == nil {
					return
				}
				fnRun := ooxgo.WordRun{FootnoteID: fnID, Superscript: true}
				if sh != nil {
					for idx := range host.Runs {
						if host.Runs[idx].Shape == sh {
							newRuns := make([]ooxgo.WordRun, 0, len(host.Runs)+1)
							newRuns = append(newRuns, host.Runs[:idx+1]...)
							newRuns = append(newRuns, fnRun)
							newRuns = append(newRuns, host.Runs[idx+1:]...)
							host.Runs = newRuns
							return
						}
					}
				}
				host.Runs = append(host.Runs, fnRun)
			}
			matchFnRun := func(fn ooxExtractedFootnote) bool {
				numStr := strconv.Itoa(fn.number)
				var circleRune rune
				if fn.number >= 1 && fn.number <= 20 {
					circleRune = rune('①' + fn.number - 1)
				}
				for _, pt := range paraTargets {
					if pt.inShapeTxbx {
						continue
					}
					p := pt.p
					for ri := 0; ri < len(p.Runs); ri++ {
						r := p.Runs[ri]
						if r.FootnoteID > 0 || r.Image != nil || r.Shape != nil || r.Math != nil || r.Chart != nil {
							continue
						}
						tr := strings.TrimSpace(r.Text)
						if r.Superscript && (tr == numStr || tr == "["+numStr+"]" || tr == "("+numStr+")" || tr == fn.mark || (circleRune != 0 && tr == string(circleRune))) {
							if fnID, err := em.sink.AddFootnote(fn.text, nil); err == nil && fnID > 0 {
								p.Runs[ri] = ooxgo.WordRun{FootnoteID: fnID, Superscript: true}
								return true
							}
						}
						if circleRune != 0 && strings.ContainsRune(r.Text, circleRune) {
							if fnID, err := em.sink.AddFootnote(fn.text, nil); err == nil && fnID > 0 {
								idx := strings.IndexRune(r.Text, circleRune)
								_, sz := utf8.DecodeRuneInString(r.Text[idx:])
								before := r.Text[:idx]
								after := r.Text[idx+sz:]
								repl := make([]ooxgo.WordRun, 0, 3)
								if before != "" {
									rb := r
									rb.Text = before
									repl = append(repl, rb)
								}
								repl = append(repl, ooxgo.WordRun{FootnoteID: fnID, Superscript: true})
								if after != "" {
									ra := r
									ra.Text = after
									repl = append(repl, ra)
								}
								newRuns := make([]ooxgo.WordRun, 0, len(p.Runs)-1+len(repl))
								newRuns = append(newRuns, p.Runs[:ri]...)
								newRuns = append(newRuns, repl...)
								newRuns = append(newRuns, p.Runs[ri+1:]...)
								p.Runs = newRuns
								return true
							}
						}
					}
				}
				for _, pt := range paraTargets {
					if !pt.inShapeTxbx {
						continue
					}
					p := pt.p
					for ri := 0; ri < len(p.Runs); ri++ {
						r := p.Runs[ri]
						if r.FootnoteID > 0 || r.Image != nil || r.Shape != nil || r.Math != nil || r.Chart != nil {
							continue
						}
						tr := strings.TrimSpace(r.Text)
						matched := r.Superscript && (tr == numStr || tr == "["+numStr+"]" || tr == "("+numStr+")" || tr == fn.mark || (circleRune != 0 && tr == string(circleRune)))
						if !matched && circleRune != 0 && strings.ContainsRune(r.Text, circleRune) {
							matched = true
						}
						if matched {
							if fnID, err := em.sink.AddFootnote(fn.text, nil); err == nil && fnID > 0 {
								host := pt.hostPara
								if host == nil {
									host = ensureMainFlowHost()
								}
								insertFnAfterShape(host, pt.hostShape, fnID)
								return true
							}
						}
					}
				}
				return false
			}
			for _, fn := range pageFootnotes {
				if matchFnRun(fn) {
					continue
				}
				if fallbackPara := ensureMainFlowHost(); fallbackPara != nil {
					_, _ = em.sink.AddFootnote(fn.text, fallbackPara)
				}
			}
			pageFootnotes = nil
		}
		if len(ep.ocrTexts) > 0 && hostSlice != nil {
			ocrLines := ooxClusterTextLinesSorted(ep.ocrTexts)
			var ocrRuns []ooxgo.WordRun
			noFillPaint := ooxgo.ScenePaint{Kind: ooxgo.ScenePaintNone}
			for oi, ln := range ocrLines {
				if strings.TrimSpace(ln.text) == "" {
					continue
				}
				w := max(ln.bounds.Width()+8.0, 16.0)
				h := max(ln.bounds.Height()+4.0, 10.0)
				fam := "Microsoft YaHei"
				if len(ln.items) > 0 && ln.items[0].fontFamily != "" {
					fam = ln.items[0].fontFamily
				}
				fp := noFillPaint
				wr := ooxgo.WordRun{
					Text:     ln.text,
					FontSize: max(ln.fontSize, 6.0),
					Fill:     &fp,
				}
				ooxApplyWordRunFonts(&wr, fam, "", "")
				ws := ooxgo.WordShape{
					PresetGeometry: "rect",
					Width:          min(w, pw),
					Height:         min(h, ph),
					Inline:         false,
					X:              ln.bounds.Min.X,
					Y:              ln.bounds.Min.Y,
					Wrap:           "none",
					TextPadding:    [4]float64{0, 0, 0, 0},
					HasTextPadding: [4]bool{true, true, true, true},
					Blocks: []ooxgo.WordBlock{{
						Kind: "paragraph",
						Paragraph: &ooxgo.WordParagraph{
							Align:               "left",
							ExplicitAlign:       true,
							SpaceBefore:         0,
							SpaceAfter:          0,
							ExplicitSpaceBefore: true,
							ExplicitSpaceAfter:  true,
							SnapToGrid:          &falseVal,
							Runs:                []ooxgo.WordRun{wr},
						},
					}},
					Anchor: &ooxgo.WordAnchor{
						RelFromH:       "page",
						RelFromV:       "page",
						PosX:           ln.bounds.Min.X,
						PosY:           ln.bounds.Min.Y,
						HasPosX:        true,
						HasPosY:        true,
						AllowOverlap:   true,
						RelativeHeight: 251660000 + oi,
					},
				}
				ocrRuns = append(ocrRuns, ooxgo.WordRun{Shape: &ws, FontSize: 1})
			}
			if len(ocrRuns) > 0 {
				*hostSlice = append(*hostSlice, ooxgo.WordBlock{
					Kind: "paragraph",
					Paragraph: &ooxgo.WordParagraph{
						SpaceBefore:         0,
						SpaceAfter:          0,
						ExplicitSpaceBefore: true,
						ExplicitSpaceAfter:  true,
						LineSpacing:         1,
						LineRule:            "exact",
						SnapToGrid:          &falseVal,
						Runs:                ocrRuns,
					},
				})
			}
		}
		pendingPageComments = nil
		pendingPageBMs = nil
	}
	if colCount >= 2 {
		colMinY, colMaxY := math.Inf(1), math.Inf(-1)
		var colOnlyGroups [][]ooxExtractedText
		var topSpanItems, botSpanItems []ooxExtractedText
		type grpBox struct {
			minX, maxX, minY, maxY float64
		}
		calcGrpBox := func(grp []ooxExtractedText) grpBox {
			gb := grpBox{minX: pw, maxX: 0, minY: math.Inf(1), maxY: math.Inf(-1)}
			for _, it := range grp {
				gb.minX = min(gb.minX, it.bounds.Min.X)
				gb.maxX = max(gb.maxX, it.bounds.Max.X)
				gb.minY = min(gb.minY, it.bounds.Min.Y)
				gb.maxY = max(gb.maxY, it.bounds.Max.Y)
			}
			return gb
		}
		remGrps := make([][]ooxExtractedText, 0, len(colGroups))
		for _, grp := range colGroups {
			if len(grp) > 0 {
				remGrps = append(remGrps, grp)
			}
		}
		if len(remGrps) > colCount {
			g0 := calcGrpBox(remGrps[0])
			restMinY := math.Inf(1)
			for _, grp := range remGrps[1:] {
				restMinY = min(restMinY, calcGrpBox(grp).minY)
			}
			if g0.maxY <= restMinY+14.0 || g0.maxX-g0.minX > contentW*0.62 {
				topSpanItems = append(topSpanItems, remGrps[0]...)
				remGrps = remGrps[1:]
			}
		}
		if len(remGrps) > colCount {
			lastIdx := len(remGrps) - 1
			gL := calcGrpBox(remGrps[lastIdx])
			prevMaxY := math.Inf(-1)
			for _, grp := range remGrps[:lastIdx] {
				prevMaxY = max(prevMaxY, calcGrpBox(grp).maxY)
			}
			if gL.minY >= prevMaxY-14.0 || gL.maxX-gL.minX > contentW*0.62 {
				botSpanItems = append(botSpanItems, remGrps[lastIdx]...)
				remGrps = remGrps[:lastIdx]
			}
		}
		for _, grp := range remGrps {
			colOnlyGroups = append(colOnlyGroups, grp)
			for _, it := range grp {
				colMinY = min(colMinY, it.bounds.Min.Y)
				colMaxY = max(colMaxY, it.bounds.Max.Y)
			}
		}
		colBoundsX := make([][2]float64, len(colOnlyGroups))
		for ci, grp := range colOnlyGroups {
			c0, c1 := pw, 0.0
			for _, it := range grp {
				c0 = min(c0, it.bounds.Min.X)
				c1 = max(c1, it.bounds.Max.X)
			}
			colBoundsX[ci] = [2]float64{c0, c1}
		}
		topLines := ooxClusterTextLinesSorted(topSpanItems)
		botLines := ooxClusterTextLinesSorted(botSpanItems)
		var topBlocks, botBlocks, midSpanBlocks []ooxDocxBlockItem
		colBlocks := make([][]ooxDocxBlockItem, len(colOnlyGroups))
		for i := range topLines {
			topBlocks = append(topBlocks, ooxDocxBlockItem{kind: ooxDocxBlockLine, y: topLines[i].bounds.Min.Y, line: &topLines[i]})
		}
		for i := range botLines {
			botBlocks = append(botBlocks, ooxDocxBlockItem{kind: ooxDocxBlockLine, y: botLines[i].bounds.Min.Y, line: &botLines[i]})
		}
		colLinesStore := make([][]ooxVisualLine, len(colOnlyGroups))
		for ci, grp := range colOnlyGroups {
			colLinesStore[ci] = ooxClusterTextLinesSorted(grp)
			for i := range colLinesStore[ci] {
				colBlocks[ci] = append(colBlocks[ci], ooxDocxBlockItem{kind: ooxDocxBlockLine, y: colLinesStore[ci][i].bounds.Min.Y, line: &colLinesStore[ci][i]})
			}
		}
		crossesColGap := func(b gfxgo.Rect) bool {
			if len(colBoundsX) < 2 {
				return false
			}
			for ci := 0; ci+1 < len(colBoundsX); ci++ {
				cut := 0.5 * (colBoundsX[ci][1] + colBoundsX[ci+1][0])
				if b.Min.X < cut-4.0 && b.Max.X > cut+4.0 {
					return true
				}
			}
			return b.Width() > contentW*0.58
		}
		assignBox := func(b gfxgo.Rect, item ooxDocxBlockItem) {
			if b.Max.Y <= colMinY+6.0 {
				topBlocks = append(topBlocks, item)
				return
			}
			if b.Min.Y >= colMaxY-6.0 {
				botBlocks = append(botBlocks, item)
				return
			}
			if crossesColGap(b) {
				midSpanBlocks = append(midSpanBlocks, item)
				return
			}
			bestC := 0
			bestDist := math.Inf(1)
			cx := b.Center().X
			for ci, cb := range colBoundsX {
				if d := math.Abs(cx - 0.5*(cb[0]+cb[1])); d < bestDist {
					bestDist = d
					bestC = ci
				}
			}
			colBlocks[bestC] = append(colBlocks[bestC], item)
		}
		for i := range ep.tables {
			assignBox(ep.tables[i].framePt, ooxDocxBlockItem{kind: ooxDocxBlockTable, y: ep.tables[i].framePt.Min.Y, table: &ep.tables[i]})
		}
		for i := range remImages {
			assignBox(remImages[i].bounds, ooxDocxBlockItem{kind: ooxDocxBlockImage, y: remImages[i].bounds.Min.Y, image: &remImages[i]})
		}
		hasColSep := false
		for i := range remShapes {
			sp := remShapes[i]
			isColSep := false
			if sp.bounds.Width() <= 3.0 && sp.bounds.Height() >= (colMaxY-colMinY)*0.32 && sp.bounds.Max.Y >= colMinY && sp.bounds.Min.Y <= colMaxY {
				cx := sp.bounds.Center().X
				for ci := 0; ci+1 < len(colBoundsX); ci++ {
					if cx >= colBoundsX[ci][1]-5.0 && cx <= colBoundsX[ci+1][0]+5.0 {
						isColSep = true
						hasColSep = true
						break
					}
				}
			}
			if isColSep {
				continue
			}
			assignBox(sp.bounds, ooxDocxBlockItem{kind: ooxDocxBlockShape, y: sp.bounds.Min.Y, shape: &remShapes[i]})
		}
		for i := range mathFormulas {
			assignBox(mathFormulas[i].bounds, ooxDocxBlockItem{kind: ooxDocxBlockMath, y: mathFormulas[i].bounds.Min.Y, math: &mathFormulas[i]})
		}
		for i := range charts {
			assignBox(charts[i].bounds, ooxDocxBlockItem{kind: ooxDocxBlockChart, y: charts[i].bounds.Min.Y, chart: &charts[i]})
		}
		addMultiColSec := func(secType string, cols *ooxgo.WordColumns) error {
			if secType == "" {
				secType = "continuous"
			}
			cSec := ooxgo.WordSection{
				PageWidth:    pw,
				PageHeight:   ph,
				Landscape:    pw > ph,
				MarginTop:    mTop,
				MarginBottom: mBot,
				MarginLeft:   mLeft,
				MarginRight:  mRight,
				SectionType:  secType,
				Columns:      cols,
			}
			attachSecHF(&cSec, contentW, false)
			em.lastBlockWasTable = false
			em.curSecHasBlocks = false
			return em.sink.AddSection(cSec)
		}
		type colPageSeg struct {
			addSec  bool
			secType string
			cols    *ooxgo.WordColumns
			setCols *ooxgo.WordColumns
			blocks  []ooxgo.WordBlock
		}
		var segs []colPageSeg
		colCfg := &ooxgo.WordColumns{Count: colCount, Space: max(colGutter, 18.0), EqualWidth: true, Separator: hasColSep}
		if len(colBoundsX) == colCount && colCount >= 2 {
			rawW := make([]float64, len(colBoundsX))
			rawSp := make([]float64, len(colBoundsX))
			minW, maxW, sumW, sumSp := math.Inf(1), 0.0, 0.0, 0.0
			for ci, cb := range colBoundsX {
				w := max(cb[1]-cb[0], 36.0)
				rawW[ci] = w
				minW = min(minW, w)
				maxW = max(maxW, w)
				sumW += w
				if ci+1 < len(colBoundsX) {
					sp := max(colBoundsX[ci+1][0]-cb[1], 10.0)
					rawSp[ci] = sp
					sumSp += sp
				}
			}
			if maxW-minW > max(contentW*0.04, 12.0) && sumW > 0 {
				availColsW := max(contentW-sumSp, float64(len(colBoundsX))*36.0)
				specs := make([]ooxgo.WordColumn, len(colBoundsX))
				for ci := range colBoundsX {
					specs[ci] = ooxgo.WordColumn{
						Width: math.Round(availColsW*rawW[ci]/sumW*10.0) / 10.0,
						Space: math.Round(rawSp[ci]*10.0) / 10.0,
					}
				}
				colCfg = &ooxgo.WordColumns{
					Count:      len(colBoundsX),
					EqualWidth: false,
					Separator:  hasColSep,
					Cols:       specs,
				}
			}
		}
		if len(topBlocks) > 0 {
			sort.SliceStable(topBlocks, func(i, j int) bool { return topBlocks[i].y < topBlocks[j].y })
			var topBuf []ooxgo.WordBlock
			yTop, remPB, err := emitFlowBlocksTo(&topBuf, topBlocks, leftEdge, rightEdge, needPageBreak, false)
			if err != nil {
				return err
			}
			pageMaxY = max(pageMaxY, yTop)
			needPageBreak = remPB
			segs = append(segs, colPageSeg{blocks: topBuf})
			segs = append(segs, colPageSeg{addSec: true, secType: "continuous", cols: colCfg})
		} else if !newSection || em.curSecHasBlocks {
			secType := "continuous"
			if needPageBreak {
				secType = "nextPage"
				needPageBreak = false
			}
			segs = append(segs, colPageSeg{addSec: true, secType: secType, cols: colCfg})
		} else {
			segs = append(segs, colPageSeg{setCols: colCfg})
		}
		curSegIdx := len(segs) - 1
		if len(midSpanBlocks) > 0 {
			sort.SliceStable(midSpanBlocks, func(i, j int) bool { return midSpanBlocks[i].y < midSpanBlocks[j].y })
			cutY := midSpanBlocks[0].y
			upperCols := make([][]ooxDocxBlockItem, len(colBlocks))
			lowerCols := make([][]ooxDocxBlockItem, len(colBlocks))
			for ci := range colBlocks {
				for _, item := range colBlocks[ci] {
					if item.y < cutY {
						upperCols[ci] = append(upperCols[ci], item)
					} else {
						lowerCols[ci] = append(lowerCols[ci], item)
					}
				}
			}
			for ci := range upperCols {
				if len(upperCols[ci]) == 0 {
					continue
				}
				sort.SliceStable(upperCols[ci], func(i, j int) bool { return upperCols[ci][i].y < upperCols[ci][j].y })
				yC, remPB, err := emitFlowBlocksTo(&segs[curSegIdx].blocks, upperCols[ci], colBoundsX[ci][0], colBoundsX[ci][1], needPageBreak, false)
				if err != nil {
					return err
				}
				pageMaxY = max(pageMaxY, yC)
				needPageBreak = remPB
			}
			var midBuf []ooxgo.WordBlock
			yM, remPB, err := emitFlowBlocksTo(&midBuf, midSpanBlocks, leftEdge, rightEdge, needPageBreak, false)
			if err != nil {
				return err
			}
			pageMaxY = max(pageMaxY, yM)
			needPageBreak = remPB
			segs = append(segs, colPageSeg{addSec: true, secType: "continuous", cols: nil, blocks: midBuf})
			hasLower := false
			for ci := range lowerCols {
				if len(lowerCols[ci]) > 0 {
					hasLower = true
					break
				}
			}
			if hasLower {
				segs = append(segs, colPageSeg{addSec: true, secType: "continuous", cols: colCfg})
				lowIdx := len(segs) - 1
				for ci := range lowerCols {
					if len(lowerCols[ci]) == 0 {
						continue
					}
					sort.SliceStable(lowerCols[ci], func(i, j int) bool { return lowerCols[ci][i].y < lowerCols[ci][j].y })
					yC, remPB, err := emitFlowBlocksTo(&segs[lowIdx].blocks, lowerCols[ci], colBoundsX[ci][0], colBoundsX[ci][1], needPageBreak, false)
					if err != nil {
						return err
					}
					pageMaxY = max(pageMaxY, yC)
					needPageBreak = remPB
				}
			}
		} else {
			for ci := range colBlocks {
				sort.SliceStable(colBlocks[ci], func(i, j int) bool { return colBlocks[ci][i].y < colBlocks[ci][j].y })
				yC, remPB, err := emitFlowBlocksTo(&segs[curSegIdx].blocks, colBlocks[ci], colBoundsX[ci][0], colBoundsX[ci][1], needPageBreak, false)
				if err != nil {
					return err
				}
				pageMaxY = max(pageMaxY, yC)
				needPageBreak = remPB
			}
		}
		if len(botBlocks) > 0 {
			sort.SliceStable(botBlocks, func(i, j int) bool { return botBlocks[i].y < botBlocks[j].y })
			var botBuf []ooxgo.WordBlock
			yBot, remPB, err := emitFlowBlocksTo(&botBuf, botBlocks, leftEdge, rightEdge, needPageBreak, false)
			if err != nil {
				return err
			}
			pageMaxY = max(pageMaxY, yBot)
			needPageBreak = remPB
			segs = append(segs, colPageSeg{addSec: true, secType: "continuous", cols: nil, blocks: botBuf})
		}
		segPtrs := make([]*[]ooxgo.WordBlock, 0, len(segs))
		for i := range segs {
			segPtrs = append(segPtrs, &segs[i].blocks)
		}
		attachPageAnnotations(segPtrs...)
		if len(botBlocks) == 0 && pageIdx+1 < em.totalPages {
			segs = append(segs, colPageSeg{addSec: true, secType: "continuous", cols: nil})
		}
		for i := range segs {
			seg := &segs[i]
			if seg.addSec {
				if err := addMultiColSec(seg.secType, seg.cols); err != nil {
					return err
				}
			} else if seg.setCols != nil {
				if err := em.sink.SetCurrentSectionColumns(seg.setCols); err != nil {
					return err
				}
			}
			for _, b := range seg.blocks {
				if err := emitSinkBlock(b); err != nil {
					return err
				}
			}
		}
	} else {
		var pageBlocks []ooxgo.WordBlock
		isExactOverlayPage := false
		if layoutMode == OOXLayoutExact && !isTOCPage && len(ep.tables) == 0 {
			hasRedHeader := false
			hasRedRule := false
			for _, ln := range allBodyLines {
				if ln.bounds.Min.Y <= ph*0.32 && ln.fontSize >= bodySize*1.25 && len(ln.items) > 0 {
					c := ln.items[0].color
					if c.R > 0.65 && c.G < 0.30 && c.B < 0.30 {
						hasRedHeader = true
						break
					}
				}
			}
			for _, sp := range remShapes {
				if ooxIsHorizontalRule(sp, contentW*0.30) && sp.bounds.Min.Y <= ph*0.38 {
					if c := ooxPaintPrimaryColor(sp.fill); c != nil && c.R > 0.65 && c.G < 0.30 && c.B < 0.30 {
						hasRedRule = true
					} else if sp.stroke != nil {
						if sc := ooxPaintPrimaryColor(&sp.stroke.Paint); sc != nil && sc.R > 0.65 && sc.G < 0.30 && sc.B < 0.30 {
							hasRedRule = true
						}
					}
				}
			}
			hasStampOrOverlap := false
			for _, im := range remImages {
				if im.isStamp {
					hasStampOrOverlap = true
					break
				}
				for _, ln := range allBodyLines {
					if !im.bounds.Intersect(ln.bounds).Empty() {
						hasStampOrOverlap = true
						break
					}
				}
				if hasStampOrOverlap {
					break
				}
			}
			if hasRedHeader || hasRedRule || hasStampOrOverlap || hasXYHStack || len(cards) > 0 || len(looseShapes) > 0 {
				isExactOverlayPage = true
			}
		}
		if isExactOverlayPage {
			type exactCanvasItem struct {
				order int
				run   ooxgo.WordRun
			}
			var canvasItems []exactCanvasItem
			for _, sp := range remShapes {
				w := max(sp.bounds.Width(), 1.0)
				h := max(sp.bounds.Height(), 1.0)
				preset := sp.preset
				if sp.isLine {
					preset = "line"
				}
				if preset == "" {
					preset = "rect"
				}
				if sp.fill != nil && sp.fillRule == gfxgo.FillEvenOdd && sp.custom && !sp.path.Empty() {
					if imgData, imgFmt, okR := ooxRasterizePathCluster(ctx, ep, []ooxExtractedPath{sp}, nil, sp.bounds); okR {
						wImg := ooxgo.WordImage{
							Data:   imgData,
							Format: imgFmt,
							Width:  w,
							Height: h,
							Inline: false,
							Anchor: &ooxgo.WordAnchor{
								RelFromH:       "page",
								RelFromV:       "page",
								PosX:           sp.bounds.Min.X,
								PosY:           sp.bounds.Min.Y,
								HasPosX:        true,
								HasPosY:        true,
								BehindDoc:      true,
								AllowOverlap:   true,
								RelativeHeight: 251658240 + sp.order,
							},
						}
						if strings.EqualFold(imgFmt, "svg") {
							wImg.SVGData = imgData
						}
						canvasItems = append(canvasItems, exactCanvasItem{order: sp.order, run: ooxgo.WordRun{Image: &wImg, FontSize: 1}})
						continue
					}
				}
				ws := ooxgo.WordShape{
					PresetGeometry: preset,
					Width:          w,
					Height:         h,
					Inline:         false,
					IsConnector:    sp.isLine,
					X:              sp.bounds.Min.X,
					Y:              sp.bounds.Min.Y,
					Rotation:       sp.rotation,
					Fill:           sp.fill,
					Stroke:         sp.stroke,
					BehindDoc:      true,
					Wrap:           "none",
					Anchor: &ooxgo.WordAnchor{
						RelFromH:       "page",
						RelFromV:       "page",
						PosX:           sp.bounds.Min.X,
						PosY:           sp.bounds.Min.Y,
						HasPosX:        true,
						HasPosY:        true,
						BehindDoc:      true,
						AllowOverlap:   true,
						RelativeHeight: 251658240 + sp.order,
					},
				}
				if sp.custom && !sp.path.Empty() {
					localPath := sp.path.Transform(gfxgo.Translate(-sp.bounds.Min.X, -sp.bounds.Min.Y))
					ws.CustomPath = &localPath
				}
				if sp.preset == "roundRect" && sp.cornerRatio > 0 {
					ws.AdjustValues = map[string]float64{"adj": sp.cornerRatio}
				}
				if sp.isLine {
					if sp.p1.X < sp.p0.X {
						ws.FlipH = true
					}
					if sp.p1.Y < sp.p0.Y {
						ws.FlipV = true
					}
				}
				canvasItems = append(canvasItems, exactCanvasItem{order: sp.order, run: ooxgo.WordRun{Shape: &ws, FontSize: 1}})
			}
			for _, card := range cards {
				cLines := ooxClusterTextLinesSorted(card.texts)
				cBlocks := make([]ooxgo.WordBlock, 0, len(cLines))
				for _, ln := range cLines {
					al := detectAlign(&ln, card.bounds.Min.X, card.bounds.Max.X)
					p := &ooxgo.WordParagraph{
						Align:               al,
						ExplicitAlign:       true,
						SpaceBefore:         0,
						SpaceAfter:          0,
						ExplicitSpaceBefore: true,
						ExplicitSpaceAfter:  true,
						SnapToGrid:          &falseVal,
						Runs:                lineToRuns(&ln, "", false),
					}
					if em.bmIndex != nil {
						if bm := em.bmIndex.MatchReservedHeadingAt(ln.text, pageIdx); bm != "" {
							em.sink.BindBookmark(bm, p)
						}
					}
					cBlocks = append(cBlocks, ooxgo.WordBlock{Kind: "paragraph", Paragraph: p})
				}
				preset := "rect"
				var adj map[string]float64
				if card.cornerRatio > 0 {
					preset = "roundRect"
					adj = map[string]float64{"adj": card.cornerRatio}
				}
				ws := ooxgo.WordShape{
					PresetGeometry: preset,
					AdjustValues:   adj,
					Width:          max(card.bounds.Width(), 16.0),
					Height:         max(card.bounds.Height(), 12.0),
					Inline:         false,
					X:              card.bounds.Min.X,
					Y:              card.bounds.Min.Y,
					Fill:           card.fill,
					Stroke:         card.stroke,
					Wrap:           "none",
					TextPadding:    [4]float64{2, 4, 2, 4},
					HasTextPadding: [4]bool{true, true, true, true},
					Blocks:         cBlocks,
					Anchor: &ooxgo.WordAnchor{
						RelFromH:       "page",
						RelFromV:       "page",
						PosX:           card.bounds.Min.X,
						PosY:           card.bounds.Min.Y,
						HasPosX:        true,
						HasPosY:        true,
						AllowOverlap:   true,
						RelativeHeight: 251658240 + card.order,
					},
				}
				canvasItems = append(canvasItems, exactCanvasItem{order: card.order, run: ooxgo.WordRun{Shape: &ws, FontSize: 1}})
			}
			for _, im := range remImages {
				isBg := !im.isStamp && im.bounds.Width()*im.bounds.Height() >= pw*ph*0.45
				wImg := ooxgo.WordImage{
					Data:           im.data,
					Format:         im.format,
					Width:          max(im.bounds.Width(), 4.0),
					Height:         max(im.bounds.Height(), 4.0),
					Inline:         false,
					X:              im.bounds.Min.X,
					Y:              im.bounds.Min.Y,
					BehindDoc:      isBg,
					Wrap:           "none",
					Rotation:       im.rotation,
					FlipH:          im.flipH,
					FlipV:          im.flipV,
					Crop:           im.crop,
					PresetGeometry: im.presetGeom,
					AdjustValues:   im.adjustValues,
					Anchor: &ooxgo.WordAnchor{
						RelFromH:       "page",
						RelFromV:       "page",
						PosX:           im.bounds.Min.X,
						PosY:           im.bounds.Min.Y,
						HasPosX:        true,
						HasPosY:        true,
						BehindDoc:      isBg,
						AllowOverlap:   true,
						RelativeHeight: 251658240 + im.order,
					},
				}
				if strings.EqualFold(im.format, "svg") {
					wImg.SVGData = im.data
				}
				canvasItems = append(canvasItems, exactCanvasItem{order: im.order, run: ooxgo.WordRun{Image: &wImg, LinkURI: im.linkURI, FontSize: 1}})
			}
			for _, ch := range charts {
				if ch.chart == nil {
					continue
				}
				wc := ooxgo.WordChart{
					Chart:  ch.chart,
					Width:  max(ch.bounds.Width(), 120.0),
					Height: max(ch.bounds.Height(), 80.0),
					Inline: false,
					X:      ch.bounds.Min.X,
					Y:      ch.bounds.Min.Y,
					Wrap:   "none",
					Alt:    ch.chart.Title,
					Anchor: &ooxgo.WordAnchor{
						RelFromH:       "page",
						RelFromV:       "page",
						PosX:           ch.bounds.Min.X,
						PosY:           ch.bounds.Min.Y,
						HasPosX:        true,
						HasPosY:        true,
						AllowOverlap:   true,
						RelativeHeight: 251658240 + ch.order,
					},
				}
				canvasItems = append(canvasItems, exactCanvasItem{order: ch.order, run: ooxgo.WordRun{Chart: &wc, FontSize: 1}})
			}
			for _, mf := range mathFormulas {
				if len(mf.rawXML) == 0 {
					continue
				}
				ws := ooxgo.WordShape{
					PresetGeometry: "rect",
					Width:          max(mf.bounds.Width()+12.0, 24.0),
					Height:         max(mf.bounds.Height()+8.0, 16.0),
					Inline:         false,
					X:              mf.bounds.Min.X,
					Y:              mf.bounds.Min.Y,
					Wrap:           "none",
					TextPadding:    [4]float64{0, 0, 0, 0},
					HasTextPadding: [4]bool{true, true, true, true},
					Blocks: []ooxgo.WordBlock{{
						Kind: "paragraph",
						Paragraph: &ooxgo.WordParagraph{
							Align:               "center",
							ExplicitAlign:       true,
							SpaceBefore:         0,
							SpaceAfter:          0,
							ExplicitSpaceBefore: true,
							ExplicitSpaceAfter:  true,
							SnapToGrid:          &falseVal,
							MathPara: &ooxgo.MathFormula{
								RawXML:  mf.rawXML,
								Display: true,
								Align:   "center",
							},
						},
					}},
					Anchor: &ooxgo.WordAnchor{
						RelFromH:       "page",
						RelFromV:       "page",
						PosX:           mf.bounds.Min.X,
						PosY:           mf.bounds.Min.Y,
						HasPosX:        true,
						HasPosY:        true,
						AllowOverlap:   true,
						RelativeHeight: 251658240 + mf.order,
					},
				}
				canvasItems = append(canvasItems, exactCanvasItem{order: mf.order, run: ooxgo.WordRun{Shape: &ws, FontSize: 1}})
			}
			for _, ln := range allBodyLines {
				if strings.TrimSpace(ln.text) == "" {
					continue
				}
				rot := 0.0
				if len(ln.items) > 0 {
					rot = ln.items[0].rotation
				}
				tb := ln.bounds
				if math.Abs(rot) > 3.0 && len(ln.items) == 1 && !ln.items[0].unrotBounds.Empty() {
					tb = ln.items[0].unrotBounds
				}
				padW := max(ln.fontSize*0.8, 8.0)
				padH := max(ln.fontSize*0.4, 4.0)
				boxW := max(tb.Width()+padW, 18.0)
				boxH := max(tb.Height()+padH, 12.0)
				posX := max(tb.Min.X-1.0, 0.0)
				posY := max(tb.Min.Y-padH*0.25, 0.0)
				al := detectAlign(&ln, leftEdge, rightEdge)
				if al == "center" {
					posX = max(tb.Center().X-boxW*0.5, 0.0)
				}
				lvl := detectHeading(&ln, isCover)
				p := &ooxgo.WordParagraph{
					Align:               al,
					ExplicitAlign:       true,
					SpaceBefore:         0,
					SpaceAfter:          0,
					ExplicitSpaceBefore: true,
					ExplicitSpaceAfter:  true,
					SnapToGrid:          &falseVal,
					Runs:                lineToRuns(&ln, "", lvl > 0),
				}
				if lvl > 0 {
					p.StyleID = "Heading" + strconv.Itoa(lvl)
					p.OutlineLevel = lvl
					if em.bmIndex != nil {
						if bm := em.bmIndex.EnsureHeadingBookmark(ln.text, pageIdx); bm != "" {
							em.sink.BindBookmark(bm, p)
						}
					}
				} else if em.bmIndex != nil {
					if bm := em.bmIndex.MatchReservedHeadingAt(ln.text, pageIdx); bm != "" {
						em.sink.BindBookmark(bm, p)
					}
				}
				ws := ooxgo.WordShape{
					PresetGeometry: "rect",
					Width:          min(boxW, pw-posX),
					Height:         min(boxH, ph-posY),
					Inline:         false,
					X:              posX,
					Y:              posY,
					Rotation:       rot,
					Wrap:           "none",
					TextPadding:    [4]float64{0, 0, 0, 0},
					HasTextPadding: [4]bool{true, true, true, true},
					Blocks:         []ooxgo.WordBlock{{Kind: "paragraph", Paragraph: p}},
					Anchor: &ooxgo.WordAnchor{
						RelFromH:       "page",
						RelFromV:       "page",
						PosX:           posX,
						PosY:           posY,
						HasPosX:        true,
						HasPosY:        true,
						AllowOverlap:   true,
						RelativeHeight: 251658240 + ln.minOrder,
					},
				}
				canvasItems = append(canvasItems, exactCanvasItem{order: ln.minOrder, run: ooxgo.WordRun{Shape: &ws, FontSize: 1}})
				pageMaxY = max(pageMaxY, tb.Max.Y)
			}
			sort.SliceStable(canvasItems, func(i, j int) bool { return canvasItems[i].order < canvasItems[j].order })
			hostRuns := make([]ooxgo.WordRun, 0, len(canvasItems))
			for _, ci := range canvasItems {
				hostRuns = append(hostRuns, ci.run)
			}
			pageBlocks = append(pageBlocks, ooxgo.WordBlock{
				Kind: "paragraph",
				Paragraph: &ooxgo.WordParagraph{
					PageBreakBefore:     needPageBreak,
					SpaceBefore:         0,
					SpaceAfter:          0,
					ExplicitSpaceBefore: true,
					ExplicitSpaceAfter:  true,
					LineSpacing:         1,
					LineRule:            "exact",
					SnapToGrid:          &falseVal,
					Runs:                hostRuns,
				},
			})
			attachPageAnnotations(&pageBlocks)
			for _, pb := range pageBlocks {
				if err := emitSinkBlock(pb); err != nil {
					return err
				}
			}
		} else {
			if len(looseShapes) > 0 {
				looseRasterThreshold := 24
				if aggressiveRasterVec {
					looseRasterThreshold = 2
				}
				shouldRasterLoose := len(remTexts) == 0 && len(cards) == 0 && len(looseShapes) >= looseRasterThreshold
				if shouldRasterLoose {
					var ub gfxgo.Rect
					for idx, ls := range looseShapes {
						if idx == 0 {
							ub = ls.bounds
						} else {
							ub = ub.Union(ls.bounds)
						}
					}
					if imgData, imgFmt, okR := ooxRasterizePathCluster(ctx, ep, looseShapes, nil, ub); okR {
						wImg := ooxgo.WordImage{
							Data:   imgData,
							Format: imgFmt,
							Width:  min(ub.Width(), pw),
							Height: min(ub.Height(), ph),
							Inline: false,
							X:      ub.Min.X,
							Y:      ub.Min.Y,
							Wrap:   "none",
							Anchor: &ooxgo.WordAnchor{
								RelFromH:     "page",
								RelFromV:     "page",
								PosX:         ub.Min.X,
								PosY:         ub.Min.Y,
								HasPosX:      true,
								HasPosY:      true,
								BehindDoc:    true,
								AllowOverlap: true,
							},
						}
						if strings.EqualFold(imgFmt, "svg") {
							wImg.SVGData = imgData
						}
						pageBlocks = append(pageBlocks, ooxgo.WordBlock{
							Kind: "paragraph",
							Paragraph: &ooxgo.WordParagraph{
								PageBreakBefore:     needPageBreak,
								SpaceBefore:         0,
								SpaceAfter:          0,
								ExplicitSpaceBefore: true,
								ExplicitSpaceAfter:  true,
								LineSpacing:         1,
								LineRule:            "exact",
								SnapToGrid:          &falseVal,
								Runs:                []ooxgo.WordRun{{Image: &wImg, FontSize: 1}},
							},
						})
						needPageBreak = false
					}
				} else {
					var looseItems []ooxDocxBlockItem
					for i := range looseShapes {
						looseItems = append(looseItems, ooxDocxBlockItem{kind: ooxDocxBlockShape, y: looseShapes[i].bounds.Min.Y, shape: &looseShapes[i]})
					}
					_, remPB, err := emitFlowBlocksTo(&pageBlocks, looseItems, leftEdge, rightEdge, needPageBreak, false)
					if err != nil {
						return err
					}
					needPageBreak = remPB
				}
			}
			allowCrossPageMerge := layoutMode != OOXLayoutExact && (layoutMode == OOXLayoutFlow || (curPageKind == ooxPageKindProse && em.prevPageKind == ooxPageKindProse))
			if ep.darkPageBg != nil && len(atoms) > 0 {
				var darkBlocks []ooxgo.WordBlock
				yD, _, err := emitRegion(rootRegion, &darkBlocks, leftEdge, rightEdge, 0, false, false)
				if err != nil {
					return err
				}
				pageMaxY = max(pageMaxY, yD)
				attachPageAnnotations(&darkBlocks)
				if needPageBreak {
					pageBlocks = append(pageBlocks, ooxgo.WordBlock{
						Kind: "paragraph",
						Paragraph: &ooxgo.WordParagraph{
							PageBreakBefore:     true,
							SpaceBefore:         0,
							SpaceAfter:          0,
							ExplicitSpaceBefore: true,
							ExplicitSpaceAfter:  true,
							LineSpacing:         1,
							LineRule:            "exact",
							SnapToGrid:          &falseVal,
							Runs:                []ooxgo.WordRun{{FontSize: 1}},
						},
					})
					needPageBreak = false
				}
				darkFill := ooxgo.SolidScenePaint(*ep.darkPageBg)
				darkCard := ooxLayoutCard{bounds: contentRect, fill: &darkFill}
				dt := ooxNewCardContainerTable(darkCard, contentW, leftEdge, darkBlocks)
				pageBlocks = append(pageBlocks, ooxgo.WordBlock{Kind: "table", Table: &dt})
				for _, pb := range pageBlocks {
					if err := emitSinkBlock(pb); err != nil {
						return err
					}
				}
				em.lastBlockWasTable = false
			} else {
				if rootRegion != nil {
					allowCont := !newSection && pageIdx > 0 && len(ep.tables) > 0 && ep.tables[0].continuedFromPrev && em.lastBlockWasTable
					yR, remPB, err := emitRegion(rootRegion, &pageBlocks, leftEdge, rightEdge, 0, needPageBreak, allowCont && len(pageBlocks) == 0)
					if err != nil {
						return err
					}
					pageMaxY = max(pageMaxY, yR)
					needPageBreak = remPB
					attachPageAnnotations(&pageBlocks)
					if allowCrossPageMerge && !needPageBreak && !em.lastBlockWasTable && pageIdx > 0 && !newSection {
						if last := em.sink.LastBlock(); last != nil && last.Kind == "paragraph" && last.Paragraph != nil {
							pair := []ooxgo.WordBlock{*last}
							mergedRem := ooxTryMergeCrossPageParagraph(&pair, pageBlocks, bodySize)
							if len(mergedRem) < len(pageBlocks) {
								em.sink.ReplaceLastBlock(pair[0])
								pageBlocks = mergedRem
							}
						}
					}
					if needPageBreak && len(pageBlocks) > 0 {
						isContTOCSDT := prevEndedWithTOC && !newSection && pageBlocks[0].Kind == "sdt" && pageBlocks[0].SDT != nil && pageBlocks[0].SDT.Tag == "TOC"
						if !isContTOCSDT {
							if pageBlocks[0].Kind == "paragraph" && pageBlocks[0].Paragraph != nil {
								pageBlocks[0].Paragraph.PageBreakBefore = true
							} else {
								pageBlocks = append([]ooxgo.WordBlock{{
									Kind: "paragraph",
									Paragraph: &ooxgo.WordParagraph{
										PageBreakBefore:     true,
										SpaceBefore:         0,
										SpaceAfter:          0,
										ExplicitSpaceBefore: true,
										ExplicitSpaceAfter:  true,
										LineSpacing:         1,
										LineRule:            "exact",
										SnapToGrid:          &falseVal,
										Runs:                []ooxgo.WordRun{{FontSize: 1}},
									},
								}}, pageBlocks...)
							}
						}
					}
					for _, pb := range pageBlocks {
						if err := emitSinkBlock(pb); err != nil {
							return err
						}
					}
				} else if len(pageBlocks) > 0 || len(pendingPageComments) > 0 || len(pendingPageBMs) > 0 || len(pageFootnotes) > 0 || len(ep.ocrTexts) > 0 {
					attachPageAnnotations(&pageBlocks)
					for _, pb := range pageBlocks {
						if err := emitSinkBlock(pb); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	em.prevPageKind = curPageKind
	em.prevPageBottomY = pageMaxY
	em.prevPageContentBot = ph - mBot
	ep.page = nil
	ep.clusterCache = nil
	ep.paths = nil
	ep.images = nil
	ep.texts = nil
	ep.ocrTexts = nil
	ep.tables = nil
	ep.comments = nil
	ep.visualLines = nil
	return nil
}

// ResolvePendingTOCs 在内存WordDocument所有页构建完成后定位文档内真实目录段落并刷新内部跳转超链接
func (em *ooxDocxEmitter) ResolvePendingTOCs() {
	if em == nil || em.doc == nil || em.bmIndex == nil || len(em.pendingTOCs) == 0 {
		return
	}
	var docTOCParas []*ooxgo.WordParagraph
	var walkBlocks func(blks []ooxgo.WordBlock, insideTOC bool)
	walkBlocks = func(blks []ooxgo.WordBlock, insideTOC bool) {
		for i := range blks {
			blk := &blks[i]
			switch blk.Kind {
			case "paragraph":
				if blk.Paragraph == nil {
					continue
				}
				if insideTOC && !strings.EqualFold(strings.TrimSpace(blk.Paragraph.StyleID), "TOCHeading") {
					docTOCParas = append(docTOCParas, blk.Paragraph)
				}
				for ri := range blk.Paragraph.Runs {
					sh := blk.Paragraph.Runs[ri].Shape
					if sh != nil && len(sh.Blocks) > 0 {
						walkBlocks(sh.Blocks, insideTOC)
					}
				}
			case "table":
				if blk.Table == nil {
					continue
				}
				for rIdx := range blk.Table.Rows {
					for cIdx := range blk.Table.Rows[rIdx].Cells {
						walkBlocks(blk.Table.Rows[rIdx].Cells[cIdx].Blocks, insideTOC)
					}
				}
			case "sdt":
				if blk.SDT == nil {
					continue
				}
				isTOC := insideTOC || strings.EqualFold(strings.TrimSpace(blk.SDT.Tag), "TOC") || strings.TrimSpace(blk.SDT.TOCInstr) != ""
				walkBlocks(blk.SDT.Blocks, isTOC)
			}
		}
	}
	for _, sec := range em.doc.Sections {
		if sec != nil {
			walkBlocks(sec.Blocks, false)
		}
	}
	if len(docTOCParas) == 0 {
		em.pendingTOCs = nil
		return
	}
	paraHasLeft := func(p *ooxgo.WordParagraph, left string) bool {
		if p == nil {
			return false
		}
		for _, r := range p.Runs {
			if !r.Tab && r.Text == left {
				return true
			}
		}
		return false
	}
	paraHasPlaceholder := func(p *ooxgo.WordParagraph, ph string) bool {
		if p == nil || ph == "" {
			return true
		}
		for _, r := range p.Runs {
			if !r.Tab && r.LinkURI == ph {
				return true
			}
		}
		return false
	}
	usedIdx := make([]bool, len(docTOCParas))
	for _, pt := range em.pendingTOCs {
		uri := em.bmIndex.ResolveTOCTarget(pt.tocLeft, pt.tocPage)
		if uri == "" {
			continue
		}
		targetIdx := -1
		if pt.seq >= 0 && pt.seq < len(docTOCParas) && !usedIdx[pt.seq] && paraHasLeft(docTOCParas[pt.seq], pt.tocLeft) {
			targetIdx = pt.seq
		} else {
			for idx, cand := range docTOCParas {
				if usedIdx[idx] {
					continue
				}
				if paraHasLeft(cand, pt.tocLeft) && paraHasPlaceholder(cand, pt.placeholderURI) {
					targetIdx = idx
					break
				}
			}
		}
		if targetIdx < 0 {
			continue
		}
		usedIdx[targetIdx] = true
		targetP := docTOCParas[targetIdx]
		for ri := range targetP.Runs {
			if targetP.Runs[ri].Tab {
				continue
			}
			curURI := targetP.Runs[ri].LinkURI
			if curURI == "" || curURI == pt.placeholderURI {
				targetP.Runs[ri].LinkURI = uri
			}
		}
	}
	em.pendingTOCs = nil
}

// setContext 更新OOXML输入包装器的当前取消上下文
// 入参: ctx 新取消上下文
func (r *ooxImportInput) setContext(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	r.ctx = ctx
	r.mu.Unlock()
}

// ReadAt 使用当前活动上下文从底层Input随机读取指定偏移字节
// 入参: p 目标缓冲区, off 字节偏移
// 返回: int 实际读取字节数, error 读取或取消错误
func (r *ooxImportInput) ReadAt(p []byte, off int64) (int, error) {
	r.mu.RLock()
	ctx := r.ctx
	r.mu.RUnlock()
	return convertReader{ctx: ctx, input: r.input}.ReadAt(p, off)
}

// add 线程安全登记一条ooxgo非致命诊断并按部件、分类与消息自动去重
// 入参: diag ooxgo诊断信息
func (c *ooxWarningCollector) add(diag ooxgo.Diagnostic) {
	if c == nil {
		return
	}
	entry := ooxDiagnosticToOFD(diag)
	if entry.Message == "" {
		return
	}
	key := ooxWarningKey{part: entry.Part, element: entry.Element, message: entry.Message}
	c.mu.Lock()
	if _, dup := c.seen[key]; !dup {
		c.seen[key] = struct{}{}
		c.pending = append(c.pending, entry)
	}
	c.mu.Unlock()
}

// drain 线程安全取出自上次排空以来新增的非致命诊断条目并保留去重记录
// 返回: []Diagnostic 新增诊断切片
func (c *ooxWarningCollector) drain() []Diagnostic {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if len(c.pending) == 0 {
		c.mu.Unlock()
		return nil
	}
	out := c.pending
	c.pending = nil
	c.mu.Unlock()
	return out
}

// currentMatrix 返回当前SVG矢量转换栈顶的页面毫米变换矩阵
// 返回: gfxgo.Matrix 当前累计矩阵
func (t *ooxSVGTarget) currentMatrix() gfxgo.Matrix {
	if len(t.matStack) == 0 {
		return t.baseMatMM
	}
	return t.matStack[len(t.matStack)-1]
}

// currentOpacity 返回当前SVG矢量转换栈顶的累计不透明度
// 返回: float64 累计不透明度
func (t *ooxSVGTarget) currentOpacity() float64 {
	if len(t.opStack) == 0 {
		return 1.0
	}
	return t.opStack[len(t.opStack)-1]
}

// convertPaint 将gfxgo.Paint转换为OFD FillColor，遇复杂网格/扫描渐变等回退为高分辨率光栅图
// 入参: paint gfxgo着色器, matMM 局部到页面毫米矩阵, box 宿主毫米外接框, opacity 累计不透明度
// 返回: *FillColor OFD填充颜色, error 降级信号或错误
func (t *ooxSVGTarget) convertPaint(paint gfxgo.Paint, matMM gfxgo.Matrix, box Box, opacity float64) (*FillColor, error) {
	switch paint.Kind {
	case gfxgo.PaintSolid:
		return ooxColorToFill(paint.Color, opacity), nil
	case gfxgo.PaintLinear:
		if paint.Gradient == nil || len(paint.Gradient.Stops) == 0 {
			return nil, nil
		}
		if paint.Gradient.Spread == gfxgo.SpreadNone || paint.Gradient.Sample != nil {
			return nil, errOOXSVGFallback
		}
		gMat := ooxCombineMatrix(matMM, paint.Gradient.Matrix)
		stops := make([]ooxgo.SceneGradientStop, len(paint.Gradient.Stops))
		for i, st := range paint.Gradient.Stops {
			stops[i] = ooxgo.SceneGradientStop{Offset: st.Offset, Color: st.Color}
		}
		if len(stops) == 1 {
			return ooxColorToFill(stops[0].Color, opacity), nil
		}
		p0 := gMat.TransformPoint(paint.Gradient.Start)
		p1 := gMat.TransformPoint(paint.Gradient.End)
		sx, sy := p0.X-box.X, p0.Y-box.Y
		ex, ey := p1.X-box.X, p1.Y-box.Y
		dist := math.Hypot(ex-sx, ey-sy)
		if dist <= 1e-6 {
			return ooxColorToFill(stops[len(stops)-1].Color, opacity), nil
		}
		mapType := "Direct"
		mapUnit := 0.0
		if paint.Gradient.Spread == gfxgo.SpreadRepeat {
			mapType = "Repeat"
			mapUnit = dist
		} else if paint.Gradient.Spread == gfxgo.SpreadReflect {
			mapType = "Reflect"
			mapUnit = dist
		}
		segs := ooxBuildShdSegments(stops, opacity)
		return &FillColor{
			AxialShd: &AxialShd{
				MapType:    mapType,
				MapUnit:    mapUnit,
				Extend:     "3",
				StartPoint: ofdCompactNumber(sx) + " " + ofdCompactNumber(sy),
				EndPoint:   ofdCompactNumber(ex) + " " + ofdCompactNumber(ey),
				Segment:    segs,
			},
		}, nil
	case gfxgo.PaintRadial:
		if paint.Gradient == nil || len(paint.Gradient.Stops) == 0 {
			return nil, nil
		}
		if paint.Gradient.Spread == gfxgo.SpreadNone || paint.Gradient.Sample != nil {
			return nil, errOOXSVGFallback
		}
		gMat := ooxCombineMatrix(matMM, paint.Gradient.Matrix)
		stops := make([]ooxgo.SceneGradientStop, len(paint.Gradient.Stops))
		for i, st := range paint.Gradient.Stops {
			stops[i] = ooxgo.SceneGradientStop{Offset: st.Offset, Color: st.Color}
		}
		return ooxBuildRadialShd(paint.Gradient.Start, paint.Gradient.End, paint.Gradient.R0, paint.Gradient.R1, paint.Gradient.Spread, stops, gMat, box, opacity), nil
	default:
		return nil, errOOXSVGFallback
	}
}

// Fill 将SVG矢量填充命令直接转换为原生OFD PathObject
// 入参: path 路径, rule 填充规则, matrix 局部变换矩阵, paint 着色器
// 返回: error 转换或降级错误
func (t *ooxSVGTarget) Fill(path gfxgo.Path, rule gfxgo.FillRule, matrix gfxgo.Matrix, paint gfxgo.Paint) error {
	if err := t.ctx.Err(); err != nil {
		return err
	}
	if path.Empty() {
		return nil
	}
	effOp := t.currentOpacity()
	if effOp <= 1e-6 {
		return nil
	}
	matMM := ooxCombineMatrix(t.currentMatrix(), matrix)
	mmPath := path.Transform(matMM)
	if mmPath.Empty() {
		return nil
	}
	box := ooxRectToBox(mmPath.Bounds())
	if !xpsBoxFinite(box) {
		return nil
	}
	abbr, ok := ooxPathToOFDAbbreviated(mmPath, box.X, box.Y)
	if !ok {
		return nil
	}
	fc, err := t.convertPaint(paint, matMM, box, effOp)
	if err != nil || fc == nil {
		return err
	}
	clipNode, emptyClip := ooxBuildClips(t.clipStack, nil, box)
	if emptyClip {
		return nil
	}
	fillTrue, strokeFalse := true, false
	po := &PathObject{
		Boundary:        formatCompactBox(box),
		Fill:            &fillTrue,
		Stroke:          &strokeFalse,
		FillColor:       fc,
		AbbreviatedData: abbr,
		Clips:           clipNode,
	}
	if rule == gfxgo.FillEvenOdd {
		po.Rule = "Even-Odd"
	}
	t.objects = append(t.objects, GraphicObject{Type: "PathObject", PathObject: po})
	return nil
}

// Stroke 将SVG矢量描边命令直接转换为原生OFD PathObject（复杂端点或对齐自动展开为填充轮廓）
// 入参: path 路径, style 描边样式, matrix 局部变换矩阵, paint 着色器
// 返回: error 转换或降级错误
func (t *ooxSVGTarget) Stroke(path gfxgo.Path, style gfxgo.StrokeStyle, matrix gfxgo.Matrix, paint gfxgo.Paint) error {
	if err := t.ctx.Err(); err != nil {
		return err
	}
	if path.Empty() || style.Width <= 0 {
		return nil
	}
	if style.Align != gfxgo.AlignCenter || style.StartCap != nil || style.EndCap != nil || style.DashCap != nil || style.Hairline || (!style.PenMatrix.IsZero() && !style.PenMatrix.IsIdentity()) {
		outlined, err := gfxgo.StrokePath(path, style)
		if err != nil {
			return errOOXSVGFallback
		}
		return t.Fill(outlined, gfxgo.FillNonZero, matrix, paint)
	}
	effOp := t.currentOpacity()
	if effOp <= 1e-6 {
		return nil
	}
	matMM := ooxCombineMatrix(t.currentMatrix(), matrix)
	mmPath := path.Transform(matMM)
	if mmPath.Empty() {
		return nil
	}
	params := matMM.AffineParams()
	strokeScale := 0.5 * (math.Hypot(params[0], params[1]) + math.Hypot(params[2], params[3]))
	if strokeScale <= 0 {
		strokeScale = ooxMMPerPt
	}
	lineWidthMM := style.Width * strokeScale
	miter := 4.0
	if style.MiterLimit != nil && *style.MiterLimit > 0 {
		miter = *style.MiterLimit
	}
	bounds := mmPath.Bounds()
	pad := lineWidthMM * min(max(miter, 1.0), 10.0)
	bounds.Min.X -= pad
	bounds.Min.Y -= pad
	bounds.Max.X += pad
	bounds.Max.Y += pad
	box := ooxRectToBox(bounds)
	if !xpsBoxFinite(box) {
		return nil
	}
	abbr, ok := ooxPathToOFDAbbreviated(mmPath, box.X, box.Y)
	if !ok {
		return nil
	}
	fc, err := t.convertPaint(paint, matMM, box, effOp)
	if err != nil || fc == nil {
		return err
	}
	clipNode, emptyClip := ooxBuildClips(t.clipStack, nil, box)
	if emptyClip {
		return nil
	}
	fillFalse, strokeTrue := false, true
	po := &PathObject{
		Boundary:        formatCompactBox(box),
		Fill:            &fillFalse,
		Stroke:          &strokeTrue,
		StrokeColor:     (*StrokeColor)(fc),
		LineWidth:       lineWidthMM,
		LineWidthSet:    true,
		Cap:             ooxMapLineCap(style.Cap),
		Join:            ooxMapLineJoin(style.Join),
		MiterLimit:      miter,
		MiterLimitSet:   true,
		AbbreviatedData: abbr,
		Clips:           clipNode,
	}
	ooxApplyDashPattern(po, style.Dashes, style.DashOffset, strokeScale)
	t.objects = append(t.objects, GraphicObject{Type: "PathObject", PathObject: po})
	return nil
}

// DrawImage 将SVG内嵌位图表面无损编码注册并转换为原生OFD ImageObject
// 入参: surface 图像表面, dst 目标矩形, matrix 局部变换矩阵, _ 忽略采样模式, opacity 不透明度
// 返回: error 注册或降级错误
func (t *ooxSVGTarget) DrawImage(surface *gfxgo.Surface, dst gfxgo.Rect, matrix gfxgo.Matrix, _ gfxgo.FilterMode, opacity float32) error {
	if err := t.ctx.Err(); err != nil {
		return err
	}
	if surface == nil || dst.Empty() || opacity <= 0 {
		return nil
	}
	effOp := t.currentOpacity() * ooxClampOpacity(float64(opacity))
	if effOp <= 1e-6 {
		return nil
	}
	img := surface.ToImage()
	if img == nil {
		return nil
	}
	var pngBuf bytes.Buffer
	if err := encodePDFPNGInspectContext(t.ctx, &pngBuf, img, pdfInspectImage(img), 1, 3, false); err != nil {
		return err
	}
	resID, err := t.session.registerEncodedPNG(t.ctx, pngBuf.Bytes(), img)
	if err != nil || resID == "" {
		return err
	}
	matMM := ooxCombineMatrix(t.currentMatrix(), matrix)
	visMM := dst.Transform(matMM)
	box := ooxRectToBox(visMM)
	if !xpsBoxFinite(box) {
		return nil
	}
	clipNode, emptyClip := ooxBuildClips(t.clipStack, nil, box)
	if emptyClip {
		return nil
	}
	unitToDst := gfxgo.Translate(dst.Min.X, dst.Min.Y).Mul(gfxgo.Scale(dst.Width(), dst.Height()))
	p := matMM.Mul(unitToDst).AffineParams()
	if !finite(p[0]) || !finite(p[1]) || !finite(p[2]) || !finite(p[3]) || !finite(p[4]) || !finite(p[5]) {
		return nil
	}
	imgObj := &ImageObject{
		Boundary:   formatCompactBox(box),
		CTM:        ooxFormatMatrix(p[0], p[1], p[2], p[3], p[4]-box.X, p[5]-box.Y),
		ResourceID: resID,
		Clips:      clipNode,
	}
	if alpha := clampUnitByte(effOp); alpha < 255 {
		a := alpha
		imgObj.Alpha = &a
	}
	t.objects = append(t.objects, GraphicObject{Type: "ImageObject", ImageObject: imgObj})
	return nil
}

// DrawMask 遇到SVG软蒙版绘制时回退为高分辨率光栅图以保持视觉准确
// 入参: _ 忽略蒙版表面, _ 忽略目标矩形, _ 忽略变换矩阵, _ 忽略采样模式, _ 忽略画刷
// 返回: error 回退标识错误
func (t *ooxSVGTarget) DrawMask(_ *gfxgo.Surface, _ gfxgo.Rect, _ gfxgo.Matrix, _ gfxgo.FilterMode, _ gfxgo.Paint) error {
	return errOOXSVGFallback
}

// DrawScene 递归重放SVG嵌套子场景并累乘变换矩阵与不透明度
// 入参: sub 子场景, matrix 局部变换矩阵, opacity 不透明度
// 返回: error 播放或降级错误
func (t *ooxSVGTarget) DrawScene(sub *gfxgo.Scene, matrix gfxgo.Matrix, opacity float32) error {
	if sub == nil || opacity <= 0 {
		return nil
	}
	t.matStack = append(t.matStack, ooxCombineMatrix(t.currentMatrix(), matrix))
	t.opStack = append(t.opStack, t.currentOpacity()*ooxClampOpacity(float64(opacity)))
	err := sub.Play(t.ctx, t)
	t.matStack = t.matStack[:len(t.matStack)-1]
	t.opStack = t.opStack[:len(t.opStack)-1]
	return err
}

// PushLayer 处理SVG图层裁剪与透明度，遇滤镜、软蒙版或非SrcOver混合模式时回退为高分辨率无损PNG
// 入参: spec 图层规格, matrix 局部变换矩阵
// 返回: error 降级错误或nil
func (t *ooxSVGTarget) PushLayer(spec gfxgo.LayerSpec, matrix gfxgo.Matrix) error {
	if spec.Filter != nil || spec.BackdropFilter != nil || spec.Mask != nil || spec.Knockout || spec.Blend != gfxgo.BlendNormal {
		return errOOXSVGFallback
	}
	nextMat := ooxCombineMatrix(t.currentMatrix(), matrix)
	nextOp := t.currentOpacity()
	if spec.Opacity != nil {
		op := float64(*spec.Opacity)
		if math.IsNaN(op) {
			op = 1.0
		} else {
			op = math.Max(0, math.Min(1, op))
		}
		nextOp *= op
	}
	t.matStack = append(t.matStack, nextMat)
	t.opStack = append(t.opStack, nextOp)
	t.clipDepth = append(t.clipDepth, len(t.clipStack))
	if !spec.Clip.Empty() {
		t.clipStack = append(t.clipStack, ooxClipEntry{
			path:    spec.Clip.Transform(nextMat),
			evenOdd: spec.ClipRule == gfxgo.FillEvenOdd,
		})
	}
	return nil
}

// PopLayer 弹出SVG图层矩阵、透明度与裁剪状态栈
// 返回: error 恒为nil
func (t *ooxSVGTarget) PopLayer() error {
	if len(t.matStack) > 1 {
		t.matStack = t.matStack[:len(t.matStack)-1]
	}
	if len(t.opStack) > 1 {
		t.opStack = t.opStack[:len(t.opStack)-1]
	}
	if len(t.clipDepth) > 0 {
		prevDepth := t.clipDepth[len(t.clipDepth)-1]
		t.clipDepth = t.clipDepth[:len(t.clipDepth)-1]
		if prevDepth <= len(t.clipStack) {
			t.clipStack = t.clipStack[:prevDepth]
		}
	}
	return nil
}

// PushTag 忽略SVG导出器语义标签
// 入参: _ 语义标签
// 返回: error 恒为nil
func (t *ooxSVGTarget) PushTag(_ gfxgo.Tag) error {
	return nil
}

// PopTag 忽略SVG导出器语义标签闭合
// 返回: error 恒为nil
func (t *ooxSVGTarget) PopTag() error {
	return nil
}

// resolveFontMeta 单飞缓存SFNT或TTC字面的斜体标志与OpenType竖排附标元数据
// 入参: data 字体原始字节, index 集合字面索引, sum 预计算的SHA-256摘要
// 返回: bool 是否为原生斜体, *ooxFontOTMeta OpenType排版元数据
func (c *ooxSharedImportCache) resolveFontMeta(data []byte, index int, sum [32]byte) (bool, *ooxFontOTMeta) {
	key := ooxFontKey{hash: sum, index: index}
	c.mu.Lock()
	if call, ok := c.fontsMeta[key]; ok {
		c.mu.Unlock()
		<-call.done
		return call.isItalic, call.otMeta
	}
	call := &ooxSharedFontMetaCall{done: make(chan struct{})}
	c.fontsMeta[key] = call
	c.mu.Unlock()
	completed := false
	defer func() {
		if !completed {
			call.isItalic = false
			call.otMeta = nil
			c.mu.Lock()
			if c.fontsMeta[key] == call {
				delete(c.fontsMeta, key)
			}
			c.mu.Unlock()
		}
		close(call.done)
	}()
	if tables, err := ooxFontTablesCached(data, index, sum); err == nil {
		_, call.isItalic = sfntTableStyleFlags(tables)
		call.otMeta = ooxParseFontOTMeta(tables)
	}
	completed = true
	return call.isItalic, call.otMeta
}

// loadEmbeddedFont 单飞修复、解析并打开内嵌SFNT或TTC字体资源供多个并行页共享
// 入参: data 字体原始字节, index 集合字面索引, sum 原字节SHA-256摘要, family 字体族名, state 渲染后端状态
// 返回: *FontResource 解析后的字体资源, [32]byte 规范化后摘要, FontMetrics 字体度量接口, error 解析错误
func (c *ooxSharedImportCache) loadEmbeddedFont(data []byte, index int, sum [32]byte, family string, state renderBackendState) (*FontResource, [32]byte, FontMetrics, error) {
	key := ooxFontKey{hash: sum, index: index}
	c.mu.Lock()
	if call, ok := c.fontsParsed[key]; ok {
		c.mu.Unlock()
		<-call.done
		return call.parsed, call.parsedSum, call.metrics, call.err
	}
	call := &ooxSharedFontParseCall{done: make(chan struct{})}
	c.fontsParsed[key] = call
	c.mu.Unlock()
	completed := false
	defer func() {
		if !completed {
			call.parsed = nil
			call.parsedSum = [32]byte{}
			call.metrics = nil
			call.err = fmt.Errorf("shared font load aborted")
			c.mu.Lock()
			if c.fontsParsed[key] == call {
				delete(c.fontsParsed, key)
			}
			c.mu.Unlock()
		}
		close(call.done)
	}()
	ext := ".ttf"
	if len(data) >= 4 {
		switch string(data[:4]) {
		case "ttcf":
			ext = ".ttc"
		case "OTTO":
			ext = ".otf"
		}
	}
	name := strings.TrimSpace(family)
	if name == "" {
		name = "Font"
	}
	sfnt := data
	sfntSum := sum
	if fixed, repaired, _, fixErr := basefont.FixDataForNative(sfnt, false); fixErr == nil && fixed && len(repaired) > 0 {
		sfnt = repaired
		sfntSum = [32]byte{}
	}
	parsed, err := openFontResourceWithDigest(state.fontResource(), FontFile{Name: name + ext, Data: sfnt}, index, sfntSum, true)
	if err != nil || parsed == nil {
		if err != nil {
			call.err = err
		} else {
			call.err = fmt.Errorf("empty font resource")
		}
	} else {
		parsedSum := sum
		if len(parsed.Data) != len(data) || unsafe.SliceData(parsed.Data) != unsafe.SliceData(data) {
			parsedSum = sha256.Sum256(parsed.Data)
		}
		metrics, mErr := openFontMetricsFromResource(state.font(), parsed, parsedSum, true)
		if mErr != nil {
			call.err = mErr
		} else if metrics == nil {
			call.err = fmt.Errorf("empty font metrics")
		} else {
			call.parsed = parsed
			call.parsedSum = parsedSum
			call.metrics = metrics
		}
	}
	completed = true
	return call.parsed, call.parsedSum, call.metrics, call.err
}

// putImageLocked 在持锁状态下写入有界图像导出缓存并按字节预算FIFO淘汰最旧条目
// 入参: key 导出图像缓存键, entry 编码后的图像条目
func (c *ooxExportSessionCache) putImageLocked(key ooxExportImageKey, entry ooxExportImageEntry) {
	if !entry.ok || len(entry.data) == 0 {
		return
	}
	maxBytes := c.imageMaxBytes
	if maxBytes <= 0 {
		maxBytes = ooxExportImageCacheMaxBytes
	}
	entryBytes := int64(len(entry.data))
	if entryBytes > maxBytes {
		return
	}
	if c.images == nil {
		c.images = make(map[ooxExportImageKey]ooxExportImageEntry)
	}
	if prev, exists := c.images[key]; exists {
		c.imagesBytes -= int64(len(prev.data))
		c.images[key] = entry
		c.imagesBytes += entryBytes
	} else {
		c.images[key] = entry
		c.imageOrder = append(c.imageOrder, key)
		c.imagesBytes += entryBytes
	}
	for c.imagesBytes > maxBytes && len(c.imageOrder) > 0 {
		oldest := c.imageOrder[0]
		c.imageOrder = c.imageOrder[1:]
		if oldest == key {
			c.imageOrder = append(c.imageOrder, oldest)
			break
		}
		if prev, ok := c.images[oldest]; ok {
			delete(c.images, oldest)
			c.imagesBytes -= int64(len(prev.data))
		}
	}
	if len(c.imageOrder) == 0 {
		c.imageOrder = nil
	} else if cap(c.imageOrder) > 64 && len(c.imageOrder)*2 < cap(c.imageOrder) {
		c.imageOrder = slices.Clone(c.imageOrder)
	}
}

// putStampLocked 在持锁状态下写入有界签章缓存并按字节预算FIFO淘汰最旧条目
// 入参: key 签章缓存键, entry 签章编码数据与格式
func (c *ooxExportSessionCache) putStampLocked(key ooxExportStampKey, entry ooxExportImageEntry) {
	if len(entry.data) == 0 {
		return
	}
	maxBytes := c.stampMaxBytes
	if maxBytes <= 0 {
		maxBytes = ooxExportStampCacheMaxBytes
	}
	entryBytes := int64(len(entry.data))
	if entryBytes > maxBytes {
		return
	}
	if c.stamps == nil {
		c.stamps = make(map[ooxExportStampKey]ooxExportImageEntry)
	}
	if prev, exists := c.stamps[key]; exists {
		c.stampsBytes -= int64(len(prev.data))
		c.stamps[key] = entry
		c.stampsBytes += entryBytes
	} else {
		c.stamps[key] = entry
		c.stampOrder = append(c.stampOrder, key)
		c.stampsBytes += entryBytes
	}
	for c.stampsBytes > maxBytes && len(c.stampOrder) > 0 {
		oldest := c.stampOrder[0]
		c.stampOrder = c.stampOrder[1:]
		if oldest == key {
			c.stampOrder = append(c.stampOrder, oldest)
			break
		}
		if prev, ok := c.stamps[oldest]; ok {
			delete(c.stamps, oldest)
			c.stampsBytes -= int64(len(prev.data))
		}
	}
	if len(c.stampOrder) == 0 {
		c.stampOrder = nil
	} else if cap(c.stampOrder) > 64 && len(c.stampOrder)*2 < cap(c.stampOrder) {
		c.stampOrder = slices.Clone(c.stampOrder)
	}
}

// trackRenderedImage 按共享渲染图像缓存字节预算登记SVG或特效图像条目并淘汰超限最旧条目
// 入参: key 渲染图像去重键, call 已完成渲染图像条目
func (c *ooxSharedImportCache) trackRenderedImage(key ooxSharedRenderedImgKey, call *ooxSharedImageCall) {
	entryBytes := int64(len(call.data))
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.imagesRendered[key] != call {
		return
	}
	if entryBytes > ooxSharedImageCacheMaxBytes {
		delete(c.imagesRendered, key)
		return
	}
	c.renderedOrder = append(c.renderedOrder, key)
	c.renderedBytes += entryBytes
	for c.renderedBytes > ooxSharedImageCacheMaxBytes && len(c.renderedOrder) > 0 {
		oldest := c.renderedOrder[0]
		c.renderedOrder = c.renderedOrder[1:]
		if oldest == key {
			break
		}
		if prev, ok := c.imagesRendered[oldest]; ok && prev != call {
			delete(c.imagesRendered, oldest)
			c.renderedBytes -= int64(len(prev.data))
		}
	}
	if len(c.renderedOrder) == 0 {
		c.renderedOrder = nil
	} else if cap(c.renderedOrder) > 64 && len(c.renderedOrder)*2 < cap(c.renderedOrder) {
		c.renderedOrder = slices.Clone(c.renderedOrder)
	}
}

// prepareRenderedImage 跨工作Goroutine单飞缓存SVG或带颜色特效图像的PNG编码结果，避免重复光栅化与编码
// 入参: ctx 取消上下文, key 渲染图像去重键, build 首次渲染编码回调
// 返回: []byte PNG字节, [32]byte 内容摘要, int 像素宽, int 像素高, error 渲染或取消错误
func (c *ooxSharedImportCache) prepareRenderedImage(ctx context.Context, key ooxSharedRenderedImgKey, build func() ([]byte, [32]byte, int, int, error)) ([]byte, [32]byte, int, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, [32]byte{}, 0, 0, err
		}
		c.mu.Lock()
		if c.imagesRendered == nil {
			c.imagesRendered = make(map[ooxSharedRenderedImgKey]*ooxSharedImageCall)
		}
		if call, ok := c.imagesRendered[key]; ok {
			c.mu.Unlock()
			select {
			case <-call.done:
				if call.err != nil && (errors.Is(call.err, context.Canceled) || errors.Is(call.err, context.DeadlineExceeded)) && ctx.Err() == nil {
					continue
				}
				return call.data, call.pngSum, call.w, call.h, call.err
			case <-ctx.Done():
				return nil, [32]byte{}, 0, 0, ctx.Err()
			}
		}
		call := &ooxSharedImageCall{done: make(chan struct{})}
		c.imagesRendered[key] = call
		c.mu.Unlock()
		completed := false
		defer func() {
			if !completed {
				call.err = fmt.Errorf("shared rendered image aborted")
				c.mu.Lock()
				if c.imagesRendered[key] == call {
					delete(c.imagesRendered, key)
				}
				c.mu.Unlock()
			}
			close(call.done)
		}()
		pngBytes, pngSum, w, h, err := build()
		if err != nil {
			call.err = err
			if xpsContextError(ctx, err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				c.mu.Lock()
				if c.imagesRendered[key] == call {
					delete(c.imagesRendered, key)
				}
				c.mu.Unlock()
			}
		} else {
			call.data = pngBytes
			call.format = "png"
			call.pngSum = pngSum
			call.w = w
			call.h = h
			c.trackRenderedImage(key, call)
		}
		completed = true
		return call.data, call.pngSum, call.w, call.h, call.err
	}
}

// trackDirectImage 按共享图像缓存字节预算登记已完成条目并淘汰超限最旧条目
// 入参: key 原始图像摘要, call 已完成图像预处理条目
func (c *ooxSharedImportCache) trackDirectImage(key [32]byte, call *ooxSharedImageCall) {
	entryBytes := int64(len(call.data))
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.imagesDirect[key] != call {
		return
	}
	if entryBytes > ooxSharedImageCacheMaxBytes {
		delete(c.imagesDirect, key)
		return
	}
	c.imageOrder = append(c.imageOrder, key)
	c.imagesBytes += entryBytes
	for c.imagesBytes > ooxSharedImageCacheMaxBytes && len(c.imageOrder) > 0 {
		oldest := c.imageOrder[0]
		c.imageOrder = c.imageOrder[1:]
		if oldest == key {
			break
		}
		if prev, ok := c.imagesDirect[oldest]; ok && prev != call {
			delete(c.imagesDirect, oldest)
			c.imagesBytes -= int64(len(prev.data))
		}
	}
	if len(c.imageOrder) == 0 {
		c.imageOrder = nil
	} else if cap(c.imageOrder) > 64 && len(c.imageOrder)*2 < cap(c.imageOrder) {
		c.imageOrder = slices.Clone(c.imageOrder)
	}
}

// prepareDirectImage 单飞校验无特效非SVG图像，支持PNG与JPEG零损直嵌，其余格式解码并紧凑编码为PNG或JBIG2且不驻留未压缩像素
// 入参: ctx 取消上下文, data 原始图像字节, sum 原始字节SHA-256摘要
// 返回: bool 是否零损直嵌, []byte 输出字节, string 输出格式（直嵌时为空）, [32]byte 输出摘要, int 像素宽, int 像素高, error 解码或取消错误
func (c *ooxSharedImportCache) prepareDirectImage(ctx context.Context, data []byte, sum [32]byte) (bool, []byte, string, [32]byte, int, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return false, nil, "", [32]byte{}, 0, 0, err
		}
		c.mu.Lock()
		if call, ok := c.imagesDirect[sum]; ok {
			c.mu.Unlock()
			select {
			case <-call.done:
				if call.err != nil && (errors.Is(call.err, context.Canceled) || errors.Is(call.err, context.DeadlineExceeded)) && ctx.Err() == nil {
					continue
				}
				return call.rawDirect, call.data, call.format, call.pngSum, call.w, call.h, call.err
			case <-ctx.Done():
				return false, nil, "", [32]byte{}, 0, 0, ctx.Err()
			}
		}
		call := &ooxSharedImageCall{done: make(chan struct{})}
		c.imagesDirect[sum] = call
		c.mu.Unlock()
		completed := false
		defer func() {
			if !completed {
				call.rawDirect = false
				call.data = nil
				call.format = ""
				call.pngSum = [32]byte{}
				call.w = 0
				call.h = 0
				call.err = fmt.Errorf("shared image prepare aborted")
				c.mu.Lock()
				if c.imagesDirect[sum] == call {
					delete(c.imagesDirect, sum)
				}
				c.mu.Unlock()
			}
			close(call.done)
		}()
		jpegNeedNorm, jpegOri := ooxJPEGNormalizeInfo(ctx, data)
		if (baseimage.IsPNG(data) && !pngHasCICP(data)) || (baseimage.IsJPEG(data) && !jpegNeedNorm) {
			if cfg, imgFmt, err := baseimage.DecodeConfigDataContext(ctx, data); err == nil && (imgFmt == "png" || imgFmt == "jpeg") && cfg.Width > 0 && cfg.Height > 0 && validateImageStructure(ctx, data, imgFmt) == nil {
				call.rawDirect = true
				call.data = data
				call.pngSum = sum
				call.w = cfg.Width
				call.h = cfg.Height
				c.trackDirectImage(sum, call)
				completed = true
				return call.rawDirect, call.data, call.format, call.pngSum, call.w, call.h, nil
			}
		}
		img, _, err := baseimage.DecodePixelsContext(ctx, data)
		if err == nil && jpegOri >= 2 && jpegOri <= 8 {
			img = ooxApplyExifOrientation(img, jpegOri)
		}
		if err == nil {
			var pngBuf bytes.Buffer
			if encErr := encodePDFPNGInspectContext(ctx, &pngBuf, img, pdfInspectImage(img), 1, 3, false); encErr != nil {
				err = encErr
			} else {
				outBytes := pngBuf.Bytes()
				outFormat := "png"
				b := img.Bounds()
				w, h := b.Dx(), b.Dy()
				if w > 0 && h > 0 && uint64(w)*uint64(h) <= 64<<20 {
					compact, binErr := editorBinaryImage(ctx, outBytes, img)
					if binErr != nil {
						err = binErr
					} else if compact != nil {
						outBytes = compact
						outFormat = "jbig2"
					}
				}
				if err == nil {
					call.data = outBytes
					call.format = outFormat
					call.pngSum = sha256.Sum256(outBytes)
					call.w = w
					call.h = h
				}
			}
		}
		if err != nil {
			call.err = err
			if xpsContextError(ctx, err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				c.mu.Lock()
				if c.imagesDirect[sum] == call {
					delete(c.imagesDirect, sum)
				}
				c.mu.Unlock()
			}
		} else {
			c.trackDirectImage(sum, call)
		}
		completed = true
		return call.rawDirect, call.data, call.format, call.pngSum, call.w, call.h, call.err
	}
}

// Format 返回解密后的真实Office格式标识（docx、xlsx或pptx）
// 返回: string 格式标识
func (s *ooxImportSession) Format() string {
	if s == nil {
		return ""
	}
	return s.format
}

// DocumentCount 返回Office文档包内的逻辑文档数（恒为1）
// 返回: int 文档数量
func (s *ooxImportSession) DocumentCount() int {
	if s == nil || s.ooxReader == nil {
		return 0
	}
	return 1
}

// PageCount 返回当前会话文档总页数
// 返回: int 总页数
func (s *ooxImportSession) PageCount() int {
	return len(s.ready)
}

// Ready 返回指定零基页码是否已完成向OFD图元的转换
// 入参: index 零基页索引
// 返回: bool 是否已就绪
func (s *ooxImportSession) Ready(index int) bool {
	return index >= 0 && index < len(s.ready) && s.ready[index]
}

// SetEncryption 设置Finish输出OFD文档的加密选项，传nil清除加密策略
// 入参: options 加密选项
// 返回: error 配置错误
func (s *ooxImportSession) SetEncryption(options *EncryptionOptions) error {
	if s.ooxReader == nil {
		return fmt.Errorf("Office import is closed")
	}
	if s.finished || s.editor == nil {
		return fmt.Errorf("Office import is finished")
	}
	if !s.transferred {
		if err := s.editor.SetEncryption(options); err != nil {
			return err
		}
	}
	if s.encryptionOptions != nil {
		clear(s.encryptionOptions.Password)
	}
	s.encryptionOptions = cloneEncryptionOptions(options)
	return nil
}

// ConvertPage 按需将单个Office页面场景无损转换为原生可编辑OFD图元与链接注解
// 入参: ctx 取消上下文, index 零基页索引
// 返回: error 转换或取消错误
func (s *ooxImportSession) ConvertPage(ctx context.Context, index int) (err error) {
	if s.ooxReader == nil || s.ooxRenderer == nil {
		return fmt.Errorf("Office import is closed")
	}
	if s.finished || s.editor == nil {
		return fmt.Errorf("Office import is finished")
	}
	if s.err != nil {
		return s.err
	}
	if index < 0 || index >= len(s.ready) {
		return fmt.Errorf("invalid page index: %d", index)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.ready[index] {
		return nil
	}
	targetIdx := s.editorPageIndex(index)
	if s.transferred && targetIdx < 0 {
		s.ready[index] = true
		return nil
	}
	savedPage := cloneEditorData(s.editor.pages[targetIdx])
	savedReport := s.report
	savedWarnLen := len(s.report.Warnings)
	savedPendingTables := len(s.pendingTables)
	defer func() {
		if err == nil {
			return
		}
		if xpsContextError(ctx, err) {
			if curIdx := s.editorPageIndex(index); curIdx >= 0 {
				s.editor.pages[curIdx] = savedPage
			}
			s.editor.previewPages = nil
			if savedWarnLen < len(s.report.Warnings) {
				clear(s.report.Warnings[savedWarnLen:])
				savedReport.Warnings = s.report.Warnings[:savedWarnLen]
			} else {
				savedReport.Warnings = s.report.Warnings
			}
			if savedPendingTables < len(s.pendingTables) {
				clear(s.pendingTables[savedPendingTables:])
				s.pendingTables = s.pendingTables[:savedPendingTables]
			}
			s.report = savedReport
			s.ready[index] = false
			return
		}
		s.drainOOXWarnings()
		s.err = err
	}()
	ctx = s.runtime.context(ctx)
	s.inputReader.setContext(ctx)
	if err := s.convertScenePage(ctx, index, targetIdx); err != nil {
		return fmt.Errorf("import Office page %d: %w", index+1, err)
	}
	s.report.Pages++
	if err := editorProgress(s.options.OnProgress).withContext(ctx).report("convert", s.report.Pages, len(s.ready)); err != nil {
		return err
	}
	s.drainOOXWarnings()
	s.ready[index] = true
	return nil
}

// Reader 准备指定页面并返回独立可读的OFD增量快照，index小于0时仅返回文档骨架
// 入参: ctx 取消上下文, index 零基页索引或负值
// 返回: *Reader 增量阅读器快照, error 转换或构造错误
func (s *ooxImportSession) Reader(ctx context.Context, index int) (*Reader, error) {
	if s.ooxReader == nil {
		return nil, fmt.Errorf("Office import is closed")
	}
	if s.finished || s.editor == nil {
		return nil, fmt.Errorf("Office import is finished")
	}
	if s.err != nil {
		return nil, s.err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if index >= 0 {
		if err := s.ConvertPage(ctx, index); err != nil {
			return nil, err
		}
	}
	if err := s.flushPendingTables(ctx); err != nil {
		return nil, err
	}
	if s.live == nil {
		skeleton, err := s.editor.skeletonReader(ctx)
		if err != nil {
			return nil, err
		}
		next := &pdfLiveReader{}
		next.bind(skeleton)
		s.syncMu.Lock()
		s.live = next
		s.syncMu.Unlock()
	}
	if err := s.live.sync(ctx, s.editor, index); err != nil {
		return nil, err
	}
	return s.live.snapshot(index), nil
}

// SyncReader 按需转换指定页面并将新增资源与内容原地同步至目标阅读器
// 入参: ctx 取消上下文, target 目标阅读器, index 零基页索引或负值
// 返回: error 转换或同步错误
func (s *ooxImportSession) SyncReader(ctx context.Context, target *Reader, index int) error {
	if s.ooxReader == nil {
		return fmt.Errorf("Office import is closed")
	}
	if s.finished || s.editor == nil {
		return fmt.Errorf("Office import is finished")
	}
	if s.err != nil {
		return s.err
	}
	if target == nil || target.doc == nil {
		return fmt.Errorf("target reader is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if index >= 0 {
		if index >= len(target.doc.Pages.Page) {
			return fmt.Errorf("invalid page index: %d", index)
		}
		if err := s.ConvertPage(ctx, index); err != nil {
			return err
		}
	}
	if err := s.flushPendingTables(ctx); err != nil {
		return err
	}
	if s.targetSync == nil || s.targetSync.reader != target {
		next := &pdfLiveReader{}
		next.bind(target)
		s.syncMu.Lock()
		s.targetSync = next
		s.syncMu.Unlock()
	}
	return s.targetSync.sync(ctx, s.editor, index)
}

// SyncReaderPages 批量按需转换指定页面并单次原子同步至目标阅读器
// 入参: ctx 取消上下文, target 目标阅读器, pages 目标零基页索引列表
// 返回: error 转换或同步错误
func (s *ooxImportSession) SyncReaderPages(ctx context.Context, target *Reader, pages []int) error {
	if s.ooxReader == nil {
		return fmt.Errorf("Office import is closed")
	}
	if s.finished || s.editor == nil {
		return fmt.Errorf("Office import is finished")
	}
	if s.err != nil {
		return s.err
	}
	if target == nil || target.doc == nil {
		return fmt.Errorf("target reader is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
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
		if err := s.convertPages(ctx, valid); err != nil {
			return err
		}
	}
	if err := s.flushPendingTables(ctx); err != nil {
		return err
	}
	if s.targetSync == nil || s.targetSync.reader != target {
		next := &pdfLiveReader{}
		next.bind(target)
		s.syncMu.Lock()
		s.targetSync = next
		s.syncMu.Unlock()
	}
	return s.targetSync.syncPages(ctx, s.editor, valid)
}

// PageSynced 判断指定页面是否已同步至目标阅读器
// 入参: target 目标阅读器, index 零基页索引
// 返回: bool 是否已同步
func (s *ooxImportSession) PageSynced(target *Reader, index int) bool {
	if target == nil || target.doc == nil || index < 0 || index >= len(target.doc.Pages.Page) {
		return false
	}
	s.syncMu.RLock()
	targetSync := s.targetSync
	s.syncMu.RUnlock()
	if targetSync != nil {
		if matched, synced := targetSync.pageSynced(target, index); matched {
			return synced
		}
	}
	ready := target.currentPageReady()
	return ready != nil && ready[target.doc.Pages.Page[index].ID]
}

// PageText 直接基于ooxgo.Renderer.PageText提取可搜索可复制的OFD毫米坐标文本层
// 入参: ctx 取消上下文, index 零基页索引, _ 忽略渲染器
// 返回: *PageText 页面文本层, error 提取错误
func (s *ooxImportSession) PageText(ctx context.Context, index int, _ *Renderer) (*PageText, error) {
	if s.ooxRenderer == nil {
		return nil, fmt.Errorf("Office import is closed")
	}
	if index < 0 || index >= len(s.sourcePages) {
		return nil, fmt.Errorf("invalid page index: %d", index)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.inputReader.setContext(ctx)
	pt, err := s.ooxRenderer.PageText(ctx, s.sourcePages[index])
	if err != nil {
		return nil, err
	}
	out := &PageText{}
	if pt == nil {
		return out, nil
	}
	out.Runs = make([]TextRun, 0, len(pt.Runs))
	for i, run := range pt.Runs {
		if run.Text == "" {
			continue
		}
		runes := []rune(run.Text)
		box := Box{
			X: run.Bounds.Min.X * ooxMMPerPt,
			Y: run.Bounds.Min.Y * ooxMMPerPt,
			W: max(run.Bounds.Width()*ooxMMPerPt, 1e-4),
			H: max(run.Bounds.Height()*ooxMMPerPt, 1e-4),
		}
		boxes := make([]Box, len(runes))
		step := box.W / float64(len(runes))
		for k := range runes {
			boxes[k] = Box{X: box.X + float64(k)*step, Y: box.Y, W: step, H: box.H}
		}
		out.Runs = append(out.Runs, TextRun{
			ID:    strconv.Itoa(i + 1),
			Text:  run.Text,
			Boxes: boxes,
			Spans: []TextSpan{{
				Start:  0,
				End:    len(runes),
				Matrix: [6]float64{box.W, 0, 0, box.H, box.X, box.Y},
			}},
		})
	}
	return out, nil
}

// Reset 放弃已转换内容并重建OOXML导入会话，保留原文档标识与输出加密策略
// 入参: ctx 取消上下文
// 返回: error 重建错误
func (s *ooxImportSession) Reset(ctx context.Context) error {
	if s.ooxReader == nil {
		return fmt.Errorf("Office import is closed")
	}
	next, err := newOOXImportWithConfig(ctx, s.input, s.options, s.cfg)
	if err != nil {
		return err
	}
	next.docID = s.docID
	next.editor.Info.DocID = s.docID
	if s.encryptionOptions != nil {
		if err := next.SetEncryption(s.encryptionOptions); err != nil {
			_ = next.Close()
			return err
		}
	}
	_ = s.Close()
	*s = *next
	s.fontKeepOwner = s
	return nil
}

// Finish 转换全部剩余页面并交付独立可编辑的*Editor与导入报告
// 入参: ctx 取消上下文
// 返回: *Editor 独立编辑文档, ImportReport 导入报告, error 转换错误
func (s *ooxImportSession) Finish(ctx context.Context) (*Editor, ImportReport, error) {
	if s.ooxReader == nil {
		return nil, ImportReport{}, fmt.Errorf("Office import is closed")
	}
	if s.finished || s.editor == nil {
		return nil, ImportReport{}, fmt.Errorf("Office import is finished")
	}
	if s.err != nil {
		return nil, ImportReport{}, s.err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pending := make([]int, 0, len(s.ready))
	for i := range s.ready {
		if !s.ready[i] {
			pending = append(pending, i)
		}
	}
	if len(pending) > 0 {
		if err := s.convertPagesBatch(ctx, pending); err != nil {
			return nil, ImportReport{}, err
		}
	}
	if err := s.flushPendingTables(ctx); err != nil {
		return nil, ImportReport{}, err
	}
	s.drainOOXWarnings()
	editor := s.editor
	s.docID = editor.Info.DocID
	s.finished = true
	s.editor = nil
	return editor, s.report, nil
}

// IsEncrypted 返回当前OOXML源文档是否受加密保护
// 返回: bool 是否加密
func (s *ooxImportSession) IsEncrypted() bool {
	return s != nil && s.ooxReader != nil && s.ooxReader.IsEncrypted()
}

// Close 释放OOXML阅读器、渲染器、增量快照、字体图像缓存、口令内存及未交付编辑器，不关闭调用方输入源
// 返回: error 关闭错误
func (s *ooxImportSession) Close() error {
	if s == nil {
		return nil
	}
	if s.syncMu != nil {
		s.syncMu.Lock()
		live := s.live
		s.live = nil
		s.targetSync = nil
		s.syncMu.Unlock()
		if live != nil && live.reader != nil {
			_ = live.reader.Close()
		}
	}
	if !s.finished && !s.transferred && s.editor != nil {
		_ = s.editor.Close()
	}
	var err error
	if s.ooxRenderer != nil {
		if rErr := s.ooxRenderer.Close(); rErr != nil && err == nil {
			err = rErr
		}
		s.ooxRenderer = nil
	}
	if s.ooxReader != nil {
		if rErr := s.ooxReader.Close(); rErr != nil && err == nil {
			err = rErr
		}
		s.ooxReader = nil
	}
	if s.closeFontCache != nil {
		s.closeFontCache()
		s.closeFontCache = nil
	}
	s.ooxFontCache = nil
	if s.renderer != nil {
		if rErr := s.renderer.Close(); rErr != nil && err == nil {
			err = rErr
		}
		s.renderer = nil
	}
	s.metaFontOpts = nil
	s.editor = nil
	s.input = nil
	s.fontsByTag = nil
	s.fontTagByPtr = nil
	s.fontTagByHash = nil
	s.fontHashByTag = nil
	s.fontItalicByTag = nil
	s.fontOTByTag = nil
	s.fontDigests = nil
	s.fontDataKeep = nil
	s.fontKeepSeen = nil
	s.fontKeepOwner = nil
	s.fontKeepMu = nil
	s.fontsByExt = nil
	s.imagesByHash = nil
	s.svgFontOutlines = nil
	s.svgTextResolver = nil
	s.shared = nil
	s.stage = nil
	s.pendingTables = nil
	s.plannedBuf = nil
	s.vertSlotsBuf = nil
	s.synthGlyphsBuf = nil
	s.runesBuf = nil
	s.dxBuf = nil
	s.dyBuf = nil
	s.ooxWarnings = nil
	if s.encryptionOptions != nil {
		clear(s.encryptionOptions.Password)
		s.encryptionOptions = nil
	}
	clear(s.options.Password)
	s.options = ImportOptions{}
	s.ready = nil
	return err
}

// needsReset 判断导入会话是否因不可恢复错误而需要Reset重建
// 返回: bool 是否需要重置
func (s *ooxImportSession) needsReset() bool {
	return s != nil && s.err != nil
}

// drainOOXWarnings 将底层ooxgo诊断收集器中新增的去重警告汇总写入导入报告
func (s *ooxImportSession) drainOOXWarnings() {
	if s == nil || s.ooxWarnings == nil {
		return
	}
	if list := s.ooxWarnings.drain(); len(list) > 0 {
		s.report.Warnings = append(s.report.Warnings, list...)
	}
}

// fallbackRasterDPI 返回有效的离屏与SVG光栅化分辨率，优先采用ImportOptions.FallbackRasterDPI
// 返回: float64 分辨率DPI
func (s *ooxImportSession) fallbackRasterDPI() float64 {
	if s != nil && finite(s.options.FallbackRasterDPI) && s.options.FallbackRasterDPI > 0 {
		return s.options.FallbackRasterDPI
	}
	return ooxSVGFallbackDPI
}

// editorPageIndex 返回源局部页序在当前编辑器页面切片中的实时下标，已删除页返回-1
// 入参: localPage 零基局部页码
// 返回: int 编辑器页下标
func (s *ooxImportSession) editorPageIndex(localPage int) int {
	if s == nil || s.editor == nil || localPage < 0 {
		return -1
	}
	if localPage < len(s.pageIDs) {
		targetID := s.pageIDs[localPage]
		if targetID != "" {
			if localPage < len(s.editor.pages) && s.editor.pages[localPage].ID == targetID {
				return localPage
			}
			for i := range s.editor.pages {
				if s.editor.pages[i].ID == targetID {
					return i
				}
			}
			return -1
		}
	}
	if localPage < len(s.editor.pages) {
		return localPage
	}
	return -1
}

// importOutlines 将ooxgo文档大纲目录树同步写入OFD多级书签
// 入参: ctx 取消上下文
// 返回: error 读取或写入错误
func (s *ooxImportSession) importOutlines(ctx context.Context) error {
	items, err := s.ooxReader.Outlines(ctx)
	if err != nil {
		if xpsContextError(ctx, err) {
			return err
		}
		return nil
	}
	if len(items) == 0 {
		return nil
	}
	var walk func(parent []int, list []ooxgo.OutlineItem) error
	walk = func(parent []int, list []ooxgo.OutlineItem) error {
		type levelFrame struct {
			level int
			path  []int
		}
		var stack []levelFrame
		for _, item := range list {
			if err := ctx.Err(); err != nil {
				return err
			}
			title := strings.TrimSpace(item.Title)
			if title == "" {
				continue
			}
			lvl := max(item.Level, 0)
			for len(stack) > 0 && stack[len(stack)-1].level >= lvl {
				stack = stack[:len(stack)-1]
			}
			curParent := parent
			if len(stack) > 0 {
				curParent = stack[len(stack)-1].path
			}
			targetPage := -1
			if item.Page >= 0 {
				if mapped, ok := s.globalToLocal[item.Page]; ok {
					targetPage = mapped
				}
			}
			if s.selectedOnly && targetPage < 0 && len(item.Children) == 0 {
				continue
			}
			nodePath, err := s.editor.AddOutline(curParent, title, targetPage)
			if err != nil {
				if s.options.Strict {
					return err
				}
				continue
			}
			stack = append(stack, levelFrame{level: lvl, path: nodePath})
			if targetPage >= 0 && targetPage < len(s.pageIDs) && item.Top > 0 {
				topMM := item.Top * ooxMMPerPt
				dest := &Dest{Type: "XYZ", PageID: s.pageIDs[targetPage], Top: &topMM}
				_ = s.editor.SetOutlineActions(nodePath, []Action{{Event: "CLICK", Goto: &Goto{Dest: dest}}})
				if _, exists := s.pageFirstDest[targetPage]; !exists {
					s.pageFirstDest[targetPage] = ooxInternalDest{localPage: targetPage, leftMM: 0, topMM: topMM, hasPos: true}
				}
				if key := strings.ToLower(title); key != "" {
					if _, exists := s.bookmarkDests[key]; !exists {
						s.bookmarkDests[key] = ooxInternalDest{localPage: targetPage, leftMM: 0, topMM: topMM, hasPos: true}
					}
				}
			}
			if len(item.Children) > 0 {
				if err := walk(nodePath, item.Children); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(nil, items)
}

// importAnnotationsAndBookmarks 将DOCX/XLSX/PPTX原生批注与书签同步导入为标准OFD注释与书签
// 入参: ctx 取消上下文
// 返回: error 取消或严格模式下的写入错误
func (s *ooxImportSession) importAnnotationsAndBookmarks(ctx context.Context) error {
	if s == nil || s.ooxReader == nil || s.editor == nil || len(s.pageIDs) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	pageBoxOf := func(localPage int) (Box, bool) {
		if localPage < 0 || localPage >= len(s.editor.pages) {
			return Box{}, false
		}
		area := s.editor.pages[localPage].Area
		if area.PhysicalBox != "" {
			if pg, err := ParseBox(area.PhysicalBox); err == nil && pg.W > 0 && pg.H > 0 {
				return pg, true
			}
		}
		return Box{}, false
	}
	clampBoxToPage := func(localPage int, box Box) Box {
		if box.W <= 0 {
			box.W = 8
		}
		if box.H <= 0 {
			box.H = 8
		}
		pg, ok := pageBoxOf(localPage)
		if !ok {
			return box
		}
		box.W = min(box.W, max(pg.W-2.0, 1.0))
		box.H = min(box.H, max(pg.H-2.0, 1.0))
		box.X = min(max(box.X, 2.0), max(pg.W-box.W-2.0, 0.0))
		box.Y = min(max(box.Y, 2.0), max(pg.H-box.H-2.0, 0.0))
		return box
	}
	addTextAnnot := func(localPage int, creator, date, remark string, box Box) error {
		if localPage < 0 || localPage >= len(s.editor.pages) {
			return nil
		}
		text := strings.TrimSpace(remark)
		if text == "" {
			return nil
		}
		box = clampBoxToPage(localPage, box)
		visible := true
		printFlag := false
		ann := Annotation{
			Type:        "Highlight",
			Subtype:     "Comment",
			Creator:     strings.TrimSpace(creator),
			LastModDate: ooxNormalizeAnnotDate(date),
			Visible:     &visible,
			Print:       &printFlag,
			Remark:      text,
			Appearance:  &Appearance{Boundary: formatCompactBox(box)},
		}
		if _, err := s.editor.AddAnnotation(localPage, ann); err != nil && s.options.Strict {
			return err
		}
		return nil
	}
	switch s.format {
	case FormatDOCX:
		hasComments := s.ooxReader.HasPart("word/comments.xml")
		hasBookmarks := false
		if !hasComments {
			if wbr, bErr := s.ooxReader.OpenWordBlocks(); bErr == nil && wbr != nil {
				hasBookmarks = len(wbr.Bookmarks()) > 0
				_ = wbr.Close()
			}
		}
		if !hasComments && !hasBookmarks {
			return nil
		}
		wdoc, err := s.ooxReader.WordContext(ctx)
		if err != nil {
			if xpsContextError(ctx, err) {
				return err
			}
			return nil
		}
		bmAnchorText := make(map[string]string, len(wdoc.Bookmarks))
		if len(wdoc.Bookmarks) > 0 {
			var collectBMText func(blocks []ooxgo.WordBlock)
			collectBMText = func(blocks []ooxgo.WordBlock) {
				for _, blk := range blocks {
					if blk.Paragraph != nil {
						p := blk.Paragraph
						var pb strings.Builder
						for _, r := range p.Runs {
							if r.Text != "" {
								pb.WriteString(r.Text)
							}
						}
						txt := strings.TrimSpace(pb.String())
						if txt != "" {
							for _, bn := range p.Bookmarks {
								if k := strings.TrimSpace(bn); k != "" && bmAnchorText[k] == "" {
									bmAnchorText[k] = txt
								}
							}
							for _, r := range p.Runs {
								rt := strings.TrimSpace(r.Text)
								if rt == "" {
									rt = txt
								}
								for _, bn := range r.BookmarkNames {
									if k := strings.TrimSpace(bn); k != "" && bmAnchorText[k] == "" {
										bmAnchorText[k] = rt
									}
								}
							}
						}
					}
					if blk.Table != nil {
						for _, row := range blk.Table.Rows {
							for _, cell := range row.Cells {
								collectBMText(cell.Blocks)
							}
						}
					}
				}
			}
			for _, sec := range wdoc.Sections {
				if sec != nil {
					collectBMText(sec.Blocks)
				}
			}
		}
		bmPageByName := make(map[string]int, len(wdoc.Bookmarks))
		seenBM := make(map[string]bool, len(wdoc.Bookmarks))
		for _, bm := range wdoc.Bookmarks {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := strings.TrimSpace(bm.Name)
			if name == "" || strings.EqualFold(name, "_GoBack") {
				continue
			}
			if seenBM[name] {
				continue
			}
			targetGlobal := bm.Page
			topMM := 0.0
			leftMM := 0.0
			if bm.Top > 0 {
				topMM = bm.Top * ooxMMPerPt
			}
			if bm.Top <= 0 {
				if q := strings.TrimSpace(bmAnchorText[name]); q != "" {
					if runes := []rune(q); len(runes) > 36 {
						q = strings.TrimSpace(string(runes[:36]))
					}
					if q != "" {
						if matches, sErr := s.ooxReader.Search(ctx, q, ooxgo.SearchOptions{MaxMatches: 4}); sErr == nil && len(matches) > 0 && len(matches[0].Rects) > 0 {
							targetGlobal = matches[0].Page
							leftMM = matches[0].Rects[0].Min.X * ooxMMPerPt
							topMM = matches[0].Rects[0].Min.Y * ooxMMPerPt
						}
					}
				}
			}
			if targetGlobal >= 0 {
				bmPageByName[name] = targetGlobal
			}
			targetLocal := 0
			if targetGlobal >= 0 {
				if mapped, ok := s.globalToLocal[targetGlobal]; ok {
					targetLocal = mapped
				} else if s.selectedOnly {
					continue
				}
			}
			if targetLocal < 0 || targetLocal >= len(s.pageIDs) {
				continue
			}
			seenBM[name] = true
			if pg, okPG := pageBoxOf(targetLocal); okPG {
				leftMM = min(max(leftMM, 0.0), pg.W)
				topMM = min(max(topMM, 0.0), pg.H)
			}
			dest := Dest{Type: "XYZ", PageID: s.pageIDs[targetLocal], Left: &leftMM, Top: &topMM}
			s.bookmarkDests[strings.ToLower(name)] = ooxInternalDest{localPage: targetLocal, leftMM: leftMM, topMM: topMM, hasPos: true}
			if err := s.editor.AddBookmark(name, dest); err != nil && s.options.Strict {
				return err
			}
		}
		if len(wdoc.Comments) > 0 {
			totalDocPages := s.totalPages
			if totalDocPages <= 0 {
				totalDocPages = len(s.sourcePages)
			}
			totalDocPages = max(totalDocPages, 1)
			type paraAnchor struct {
				paraIdx int
				page    int
			}
			var anchors []paraAnchor
			var paraExplicitPage []int
			paraIdxByComment := make(map[int]int, len(wdoc.Comments))
			commentAnchorText := make(map[int]string, len(wdoc.Comments))
			curExpPage := 0
			var walkBlocks func(blocks []ooxgo.WordBlock)
			walkBlocks = func(blocks []ooxgo.WordBlock) {
				for _, blk := range blocks {
					if blk.Paragraph != nil {
						p := blk.Paragraph
						if p.PageBreakBefore && len(paraExplicitPage) > 0 {
							curExpPage++
						}
						pIdx := len(paraExplicitPage)
						paraExplicitPage = append(paraExplicitPage, curExpPage)
						var paraBuf strings.Builder
						runBufByCID := make(map[int]*strings.Builder)
						for _, bName := range p.Bookmarks {
							if bp, ok := bmPageByName[strings.TrimSpace(bName)]; ok {
								anchors = append(anchors, paraAnchor{paraIdx: pIdx, page: bp})
								break
							}
						}
						for _, cid := range p.CommentIDs {
							if _, ok := paraIdxByComment[cid]; !ok {
								paraIdxByComment[cid] = pIdx
							}
						}
						hasRunPB := false
						for _, r := range p.Runs {
							if r.Text != "" {
								paraBuf.WriteString(r.Text)
							}
							for _, cid := range r.CommentIDs {
								if _, ok := paraIdxByComment[cid]; !ok {
									paraIdxByComment[cid] = pIdx
								}
								if r.Text != "" {
									sb := runBufByCID[cid]
									if sb == nil {
										sb = &strings.Builder{}
										runBufByCID[cid] = sb
									}
									sb.WriteString(r.Text)
								}
							}
							if r.PageBreak {
								hasRunPB = true
							}
						}
						fullParaTxt := strings.TrimSpace(paraBuf.String())
						for cid, sb := range runBufByCID {
							if commentAnchorText[cid] == "" {
								if rt := strings.TrimSpace(sb.String()); rt != "" {
									commentAnchorText[cid] = rt
								}
							}
						}
						for _, cid := range p.CommentIDs {
							if commentAnchorText[cid] == "" && fullParaTxt != "" {
								commentAnchorText[cid] = fullParaTxt
							}
						}
						if hasRunPB {
							curExpPage++
						}
					}
					if blk.Table != nil {
						for _, row := range blk.Table.Rows {
							for _, cell := range row.Cells {
								walkBlocks(cell.Blocks)
							}
						}
					}
				}
			}
			for si, sec := range wdoc.Sections {
				if sec == nil {
					continue
				}
				if si > 0 && !strings.EqualFold(sec.SectionType, "continuous") && len(paraExplicitPage) > 0 {
					curExpPage++
				}
				walkBlocks(sec.Blocks)
			}
			totalParas := len(paraExplicitPage)
			maxExplicitPage := 0
			if totalParas > 0 {
				maxExplicitPage = paraExplicitPage[totalParas-1]
			}
			resolveCommentGlobalPage := func(cid int) int {
				pIdx, found := paraIdxByComment[cid]
				if !found || totalParas <= 1 || totalDocPages <= 1 {
					return 0
				}
				var prevA, nextA *paraAnchor
				for i := range anchors {
					a := &anchors[i]
					if a.paraIdx == pIdx {
						return min(max(a.page, 0), totalDocPages-1)
					}
					if a.paraIdx < pIdx {
						prevA = a
					} else if nextA == nil {
						nextA = a
						break
					}
				}
				if prevA != nil && nextA != nil && nextA.paraIdx > prevA.paraIdx {
					est := prevA.page + (pIdx-prevA.paraIdx)*(nextA.page-prevA.page)/(nextA.paraIdx-prevA.paraIdx)
					return min(max(est, 0), totalDocPages-1)
				}
				if maxExplicitPage > 0 && maxExplicitPage == totalDocPages-1 {
					return min(max(paraExplicitPage[pIdx], 0), totalDocPages-1)
				}
				est := pIdx * totalDocPages / totalParas
				return min(max(est, 0), totalDocPages-1)
			}
			byParaID := make(map[string]*ooxgo.WordComment, len(wdoc.Comments))
			for i := range wdoc.Comments {
				if pid := strings.ToUpper(strings.TrimSpace(wdoc.Comments[i].ParaID)); pid != "" {
					byParaID[pid] = &wdoc.Comments[i]
				}
			}
			type docxCommentThread struct {
				root    *ooxgo.WordComment
				replies []*ooxgo.WordComment
			}
			threadByKey := make(map[string]*docxCommentThread, len(wdoc.Comments))
			var threads []*docxCommentThread
			findRootParaID := func(cm *ooxgo.WordComment) string {
				cur := cm
				for depth := 0; depth < 32 && cur != nil; depth++ {
					pp := strings.ToUpper(strings.TrimSpace(cur.ParentParaID))
					if pp == "" {
						break
					}
					parent, ok := byParaID[pp]
					if !ok || parent == cur {
						break
					}
					cur = parent
				}
				if cur != nil {
					if pid := strings.ToUpper(strings.TrimSpace(cur.ParaID)); pid != "" {
						return pid
					}
				}
				return ""
			}
			for i := range wdoc.Comments {
				cm := &wdoc.Comments[i]
				pp := strings.ToUpper(strings.TrimSpace(cm.ParentParaID))
				if pp != "" {
					if _, hasParent := byParaID[pp]; hasParent {
						continue
					}
				}
				th := &docxCommentThread{root: cm}
				threads = append(threads, th)
				if pid := strings.ToUpper(strings.TrimSpace(cm.ParaID)); pid != "" {
					threadByKey[pid] = th
				}
			}
			for i := range wdoc.Comments {
				cm := &wdoc.Comments[i]
				pp := strings.ToUpper(strings.TrimSpace(cm.ParentParaID))
				if pp == "" {
					continue
				}
				if _, hasParent := byParaID[pp]; !hasParent {
					continue
				}
				rootKey := findRootParaID(cm)
				if th := threadByKey[rootKey]; th != nil {
					th.replies = append(th.replies, cm)
				} else {
					threads = append(threads, &docxCommentThread{root: cm})
				}
			}
			findAnchorBoxInScene := func(globalPage int, needle string) (Box, bool) {
				var found Box
				okFound := false
				_ = s.ooxRenderer.ViewPageScene(ctx, globalPage, func(sc *ooxgo.PageScene) error {
					if sc == nil {
						return nil
					}
					for _, el := range sc.Elements {
						if el.Kind != ooxgo.SceneElementText || el.Text == nil {
							continue
						}
						if strings.Contains(strings.ToLower(el.Text.Text), needle) {
							found = Box{
								X: el.Text.X * ooxMMPerPt,
								Y: el.Text.Y * ooxMMPerPt,
								W: max(el.Text.Width*ooxMMPerPt, 8.0),
								H: max(el.Text.Height*ooxMMPerPt, 6.0),
							}
							okFound = true
							break
						}
					}
					return nil
				})
				return found, okFound
			}
			commentTimeKey := func(cm *ooxgo.WordComment) string {
				if t := ooxNormalizeISODateTime(cm.DateUTC); t != "" {
					return t
				}
				return ooxNormalizeISODateTime(cm.Date)
			}
			for ci, th := range threads {
				if err := ctx.Err(); err != nil {
					return err
				}
				cm := th.root
				txt := ooxWordBlocksPlainText(cm.Blocks)
				if len(th.replies) > 0 {
					sort.SliceStable(th.replies, func(i, j int) bool {
						ti, tj := commentTimeKey(th.replies[i]), commentTimeKey(th.replies[j])
						if ti != tj {
							return ti < tj
						}
						return th.replies[i].ID < th.replies[j].ID
					})
					var sb strings.Builder
					sb.WriteString(txt)
					for _, rep := range th.replies {
						rt := ooxWordBlocksPlainText(rep.Blocks)
						if rt == "" {
							continue
						}
						if sb.Len() > 0 {
							sb.WriteByte('\n')
						}
						author := strings.TrimSpace(rep.Author)
						if author == "" {
							author = "回复"
						}
						repDate := ooxNormalizeAnnotDate(rep.Date)
						if repDate == "" {
							repDate = ooxNormalizeAnnotDate(rep.DateUTC)
						}
						if repDate != "" {
							sb.WriteString("[回复] ")
							sb.WriteString(author)
							sb.WriteString(" (")
							sb.WriteString(repDate)
							sb.WriteString("): ")
						} else {
							sb.WriteString("[回复] ")
							sb.WriteString(author)
							sb.WriteString(": ")
						}
						sb.WriteString(rt)
					}
					txt = strings.TrimSpace(sb.String())
				}
				if txt == "" {
					continue
				}
				estGlobalPage := resolveCommentGlobalPage(cm.ID)
				globalPage := estGlobalPage
				var exactBox Box
				hasExactBox := false
				anchorTxt := strings.TrimSpace(commentAnchorText[cm.ID])
				if anchorTxt != "" {
					query := anchorTxt
					if runes := []rune(query); len(runes) > 40 {
						query = strings.TrimSpace(string(runes[:40]))
					}
					if query != "" {
						if matches, sErr := s.ooxReader.Search(ctx, query, ooxgo.SearchOptions{MaxMatches: 16}); sErr == nil && len(matches) > 0 {
							bestIdx := -1
							bestDist := math.MaxInt
							for mi, m := range matches {
								if len(m.Rects) == 0 {
									continue
								}
								d := m.Page - estGlobalPage
								if d < 0 {
									d = -d
								}
								if d < bestDist {
									bestDist = d
									bestIdx = mi
								}
							}
							if bestIdx >= 0 {
								globalPage = matches[bestIdx].Page
								r := matches[bestIdx].Rects[0]
								for _, extraR := range matches[bestIdx].Rects[1:] {
									r = r.Union(extraR)
								}
								exactBox = Box{
									X: r.Min.X * ooxMMPerPt,
									Y: r.Min.Y * ooxMMPerPt,
									W: max(r.Width()*ooxMMPerPt, 8.0),
									H: max(r.Height()*ooxMMPerPt, 6.0),
								}
								hasExactBox = true
							}
						}
					}
					if !hasExactBox {
						needle := strings.ToLower(anchorTxt)
						if runes := []rune(needle); len(runes) > 24 {
							needle = string(runes[:24])
						}
						if box, ok := findAnchorBoxInScene(estGlobalPage, needle); ok {
							exactBox = box
							hasExactBox = true
						}
					}
				}
				localPage, ok := s.globalToLocal[globalPage]
				if !ok {
					if s.selectedOnly {
						continue
					}
					localPage = min(max(globalPage, 0), len(s.pageIDs)-1)
				}
				box := Box{X: 12, Y: 12 + float64(ci%12)*10.0, W: 8, H: 8}
				if hasExactBox {
					box = exactBox
				}
				cmDate := cm.Date
				if strings.TrimSpace(cmDate) == "" {
					cmDate = cm.DateUTC
				}
				if err := addTextAnnot(localPage, cm.Author, cmDate, txt, box); err != nil {
					return err
				}
			}
		}
	case FormatXLSX:
		parts, pErr := s.ooxReader.ListParts()
		if pErr != nil {
			return nil
		}
		hasComments := false
		for _, pt := range parts {
			low := strings.ToLower(pt)
			if strings.Contains(low, "comments") {
				hasComments = true
				break
			}
		}
		hasDefinedNames := false
		if !hasComments {
			if wbXML, rErr := s.ooxReader.ReadPart("xl/workbook.xml"); rErr == nil && bytes.Contains(wbXML, []byte("definedNames")) {
				hasDefinedNames = true
			}
		}
		if !hasComments && !hasDefinedNames {
			return nil
		}
		wb, err := s.ooxReader.WorkbookContext(ctx)
		if err != nil {
			if xpsContextError(ctx, err) {
				return err
			}
			return nil
		}
		needXLSXMeta := false
		for _, sh := range wb.Sheets {
			if sh != nil && len(sh.Comments) > 0 {
				needXLSXMeta = true
				break
			}
		}
		if !needXLSXMeta {
			for _, dn := range wb.DefinedNames {
				name := strings.TrimSpace(dn.Name)
				if name != "" && !dn.Hidden && !strings.HasPrefix(strings.ToLower(name), "_xlnm.") {
					if _, _, _, okRef := ooxParseXLSXDefinedNameRef(dn.Formula); okRef {
						needXLSXMeta = true
						break
					}
				}
			}
		}
		if !needXLSXMeta {
			return nil
		}
		totalDocPages := s.totalPages
		if totalDocPages <= 0 {
			totalDocPages = len(s.sourcePages)
		}
		totalDocPages = max(totalDocPages, 1)
		type xlsxSheetPageRange struct {
			sheet     *ooxgo.Sheet
			startPage int
			endPage   int
		}
		ranges := make([]xlsxSheetPageRange, 0, len(wb.Sheets))
		rangeBySheet := make(map[string]xlsxSheetPageRange, len(wb.Sheets))
		sheetRanges, srErr := s.ooxReader.SheetPageRanges(ctx)
		if srErr != nil && xpsContextError(ctx, srErr) {
			return srErr
		}
		if srErr == nil && len(sheetRanges) > 0 {
			for _, rg := range sheetRanges {
				if rg.StartPage < 0 || rg.PageCount <= 0 {
					continue
				}
				var sh *ooxgo.Sheet
				if rg.SheetIndex >= 0 && rg.SheetIndex < len(wb.Sheets) {
					sh = wb.Sheets[rg.SheetIndex]
				}
				if sh == nil {
					for _, cand := range wb.Sheets {
						if cand != nil && ooxgo.MatchSheetName(cand.Name, rg.SheetName) {
							sh = cand
							break
						}
					}
				}
				if sh == nil {
					continue
				}
				startP := rg.StartPage
				if startP >= totalDocPages {
					continue
				}
				endP := min(startP+rg.PageCount, totalDocPages)
				if endP <= startP {
					endP = min(startP+1, totalDocPages)
				}
				item := xlsxSheetPageRange{sheet: sh, startPage: startP, endPage: endP}
				ranges = append(ranges, item)
				rangeBySheet[strings.ToLower(strings.TrimSpace(sh.Name))] = item
			}
		} else {
			outlines, _ := s.ooxReader.Outlines(ctx)
			var visSheets []*ooxgo.Sheet
			for _, sh := range wb.Sheets {
				if sh == nil || sh.Hidden || sh.VeryHidden {
					continue
				}
				if len(s.options.OOXImport.SheetFilter) > 0 {
					matchedFilter := false
					for _, want := range s.options.OOXImport.SheetFilter {
						if ooxgo.MatchSheetName(sh.Name, want) {
							matchedFilter = true
							break
						}
					}
					if !matchedFilter {
						continue
					}
				}
				visSheets = append(visSheets, sh)
			}
			outlineUsed := make([]bool, len(outlines))
			for idx, sh := range visSheets {
				oi := -1
				if idx < len(outlines) && !outlineUsed[idx] && ooxgo.MatchSheetName(sh.Name, outlines[idx].Title) {
					oi = idx
				} else {
					for cand := range outlines {
						if !outlineUsed[cand] && ooxgo.MatchSheetName(sh.Name, outlines[cand].Title) {
							oi = cand
							break
						}
					}
				}
				startP := -1
				endP := -1
				if oi >= 0 {
					outlineUsed[oi] = true
					startP = outlines[oi].Page
					endP = totalDocPages
					for next := oi + 1; next < len(outlines); next++ {
						if outlines[next].Page > startP {
							endP = outlines[next].Page
							break
						}
					}
				} else if len(outlines) == 0 {
					startP = min(idx, totalDocPages-1)
					endP = min(startP+1, totalDocPages)
				}
				if startP < 0 || startP >= totalDocPages {
					continue
				}
				if endP <= startP {
					endP = min(startP+1, totalDocPages)
				}
				rg := xlsxSheetPageRange{sheet: sh, startPage: startP, endPage: endP}
				ranges = append(ranges, rg)
				rangeBySheet[strings.ToLower(strings.TrimSpace(sh.Name))] = rg
			}
		}
		type xlsxCellSceneHit struct {
			globalPage int
			boundsPt   gfxgo.Rect
		}
		type xlsxSheetSceneIndex struct {
			loaded bool
			byCell map[[2]int]xlsxCellSceneHit
			maxRow int
			maxCol int
		}
		sheetSceneIdx := make(map[string]*xlsxSheetSceneIndex, len(ranges))
		cellPlainText := func(sh *ooxgo.Sheet, r, c int) string {
			if sh == nil {
				return ""
			}
			rowMap := sh.Rows[r]
			if len(rowMap) == 0 {
				return ""
			}
			cell, ok := rowMap[c]
			if !ok {
				return ""
			}
			if t := strings.TrimSpace(cell.Text); t != "" {
				return t
			}
			if cell.Extra != nil && len(cell.Extra.RichText) > 0 {
				var sb strings.Builder
				for _, rr := range cell.Extra.RichText {
					sb.WriteString(rr.Text)
				}
				if t := strings.TrimSpace(sb.String()); t != "" {
					return t
				}
			}
			return strings.TrimSpace(cell.Raw)
		}
		ensureSheetSceneIndex := func(rg xlsxSheetPageRange) *xlsxSheetSceneIndex {
			key := strings.ToLower(strings.TrimSpace(rg.sheet.Name))
			if idx, ok := sheetSceneIdx[key]; ok && idx.loaded {
				return idx
			}
			idx := &xlsxSheetSceneIndex{
				byCell: make(map[[2]int]xlsxCellSceneHit),
			}
			sheetSceneIdx[key] = idx
			sh := rg.sheet
			if sh == nil {
				idx.loaded = true
				return idx
			}
			idx.maxRow = sh.MaxRow
			idx.maxCol = sh.MaxCol
			type cellPos struct {
				r, c int
			}
			const maxPosPerText = 64
			textToPos := make(map[string][]cellPos)
			textFreq := make(map[string]int)
			scanned := 0
			for r, rowMap := range sh.Rows {
				if err := ctx.Err(); err != nil {
					return idx
				}
				if r > idx.maxRow {
					idx.maxRow = r
				}
				for c := range rowMap {
					scanned++
					if scanned&255 == 0 {
						if err := ctx.Err(); err != nil {
							return idx
						}
					}
					if c > idx.maxCol {
						idx.maxCol = c
					}
					txt := cellPlainText(sh, r, c)
					if txt == "" {
						continue
					}
					cnt := textFreq[txt] + 1
					textFreq[txt] = cnt
					if cnt <= maxPosPerText {
						textToPos[txt] = append(textToPos[txt], cellPos{r: r, c: c})
					} else if cnt == maxPosPerText+1 {
						delete(textToPos, txt)
					}
				}
			}
			for gp := rg.startPage; gp < rg.endPage; gp++ {
				if err := ctx.Err(); err != nil {
					return idx
				}
				_ = s.ooxRenderer.ViewPageScene(ctx, gp, func(sc *ooxgo.PageScene) error {
					if sc == nil {
						return nil
					}
					for _, tbl := range sc.Tables {
						if err := ctx.Err(); err != nil {
							return err
						}
						if len(tbl.Cells) == 0 {
							continue
						}
						rowOff, colOff := 0, 0
						bestMatch := 0
						type offsetVote struct {
							dr, dc int
						}
						votes := make(map[offsetVote]int)
						for ci, cell := range tbl.Cells {
							if ci&255 == 0 {
								if err := ctx.Err(); err != nil {
									return err
								}
							}
							ct := strings.TrimSpace(cell.Text)
							if ct == "" {
								continue
							}
							if cellPlainText(sh, cell.Row, cell.Col) == ct {
								votes[offsetVote{0, 0}] += 3
							}
							for _, pos := range textToPos[ct] {
								votes[offsetVote{pos.r - cell.Row, pos.c - cell.Col}]++
							}
						}
						for ov, cnt := range votes {
							if cnt > bestMatch || (cnt == bestMatch && ov.dr == 0 && ov.dc == 0) {
								bestMatch = cnt
								rowOff, colOff = ov.dr, ov.dc
							}
						}
						for _, cell := range tbl.Cells {
							absR := cell.Row + rowOff
							absC := cell.Col + colOff
							if absR < 0 || absC < 0 || cell.Bounds.Empty() {
								continue
							}
							k := [2]int{absR, absC}
							if _, exists := idx.byCell[k]; !exists {
								idx.byCell[k] = xlsxCellSceneHit{globalPage: gp, boundsPt: cell.Bounds}
							}
						}
					}
					return nil
				})
			}
			idx.loaded = true
			return idx
		}
		locateXLSXCell := func(rg xlsxSheetPageRange, row, col int) (int, Box, bool) {
			sh := rg.sheet
			if sh == nil {
				return -1, Box{}, false
			}
			row = max(row, 0)
			col = max(col, 0)
			toLocalBox := func(gp int, rPt gfxgo.Rect) (int, Box, bool) {
				localPage, ok := s.globalToLocal[gp]
				if !ok {
					if s.selectedOnly {
						return -1, Box{}, false
					}
					localPage = min(max(gp, 0), len(s.pageIDs)-1)
				}
				box := clampBoxToPage(localPage, Box{
					X: rPt.Min.X * ooxMMPerPt,
					Y: rPt.Min.Y * ooxMMPerPt,
					W: max(rPt.Width()*ooxMMPerPt, 8.0),
					H: max(rPt.Height()*ooxMMPerPt, 6.0),
				})
				return localPage, box, true
			}
			sIdx := ensureSheetSceneIndex(rg)
			if hit, ok := sIdx.byCell[[2]int{row, col}]; ok {
				return toLocalBox(hit.globalPage, hit.boundsPt)
			}
			if txt := cellPlainText(sh, row, col); txt != "" {
				q := txt
				if runes := []rune(q); len(runes) > 36 {
					q = strings.TrimSpace(string(runes[:36]))
				}
				if matches, sErr := s.ooxReader.Search(ctx, q, ooxgo.SearchOptions{StartPage: rg.startPage, EndPage: rg.endPage, MaxMatches: 8}); sErr == nil && len(matches) > 0 {
					for _, m := range matches {
						if m.Page >= rg.startPage && m.Page < rg.endPage && len(m.Rects) > 0 {
							return toLocalBox(m.Page, m.Rects[0])
						}
					}
				}
			}
			if ctx.Err() != nil {
				return 0, Box{}, false
			}
			var sameRowHit, sameColHit *xlsxCellSceneHit
			bestRowD, bestColD := math.MaxInt, math.MaxInt
			scanSteps := 0
			for k, h := range sIdx.byCell {
				scanSteps++
				if scanSteps&1023 == 0 && ctx.Err() != nil {
					return 0, Box{}, false
				}
				if k[0] == row {
					d := k[1] - col
					if d < 0 {
						d = -d
					}
					if d < bestRowD {
						bestRowD = d
						cp := h
						sameRowHit = &cp
					}
				}
				if k[1] == col {
					d := k[0] - row
					if d < 0 {
						d = -d
					}
					if d < bestColD {
						bestColD = d
						cp := h
						sameColHit = &cp
					}
				}
			}
			if sameRowHit != nil && sameColHit != nil && sameRowHit.globalPage == sameColHit.globalPage {
				interBox := gfxgo.Rect{
					Min: gfxgo.Pt(sameColHit.boundsPt.Min.X, sameRowHit.boundsPt.Min.Y),
					Max: gfxgo.Pt(sameColHit.boundsPt.Max.X, sameRowHit.boundsPt.Max.Y),
				}
				return toLocalBox(sameRowHit.globalPage, interBox)
			}
			pageCount := max(rg.endPage-rg.startPage, 1)
			maxRow := max(max(sh.MaxRow, sIdx.maxRow), row)
			maxCol := max(max(sh.MaxCol, sIdx.maxCol), col)
			defColW := sh.DefaultColWidth
			if !finite(defColW) || defColW <= 0 {
				defColW = 54.0
			}
			defRowH := sh.DefaultRowHeight
			if !finite(defRowH) || defRowH <= 0 {
				defRowH = 15.0
			}
			cellX := float64(max(col, 0)) * defColW
			totalW := float64(maxCol+1) * defColW
			for c, hidden := range sh.HiddenCols {
				if !hidden || c < 0 || c > maxCol {
					continue
				}
				if c < col {
					cellX -= defColW
				}
				totalW -= defColW
			}
			for c, cw := range sh.ColWidths {
				if c < 0 || c > maxCol || sh.HiddenCols[c] || !finite(cw) || cw <= 0 {
					continue
				}
				delta := cw - defColW
				if c < col {
					cellX += delta
				}
				totalW += delta
			}
			cellY := float64(max(row, 0)) * defRowH
			totalH := float64(maxRow+1) * defRowH
			for r, hidden := range sh.HiddenRows {
				if !hidden || r < 0 || r > maxRow {
					continue
				}
				if r < row {
					cellY -= defRowH
				}
				totalH -= defRowH
			}
			for r, rh := range sh.RowHeights {
				if r < 0 || r > maxRow || sh.HiddenRows[r] || !finite(rh) || rh <= 0 {
					continue
				}
				delta := rh - defRowH
				if r < row {
					cellY += delta
				}
				totalH += delta
			}
			pageWPt, pageHPt, sErr := s.ooxRenderer.PageSize(ctx, rg.startPage)
			if sErr != nil || !finite(pageWPt) || !finite(pageHPt) || pageWPt <= 0 || pageHPt <= 0 {
				pageWPt, pageHPt = ooxDefaultWidthPt, ooxDefaultHeightPt
			}
			ps := sh.PageSetup
			mL := ps.MarginLeft
			if !finite(mL) || mL <= 0 {
				mL = 50.4
			}
			mR := ps.MarginRight
			if !finite(mR) || mR <= 0 {
				mR = 50.4
			}
			mT := ps.MarginTop
			if !finite(mT) || mT <= 0 {
				mT = 54.0
			}
			mB := ps.MarginBottom
			if !finite(mB) || mB <= 0 {
				mB = 54.0
			}
			availW := max(pageWPt-mL-mR, 72.0)
			availH := max(pageHPt-mT-mB, 72.0)
			scale := 1.0
			fitW := ps.FitToWidth
			if s.options.OOXImport.ExcelFitToWidth > 0 {
				fitW = s.options.OOXImport.ExcelFitToWidth
			}
			if fitW > 0 && (ps.FitToPage || s.options.OOXImport.ExcelFitToWidth > 0) && totalW > 0 {
				scale = min(1.0, float64(fitW)*availW/totalW)
			} else if ps.Scale > 0 {
				scale = min(max(float64(ps.Scale)/100.0, 0.1), 4.0)
			}
			sx := cellX * scale
			sy := cellY * scale
			sw := max(totalW*scale, 1.0)
			shH := max(totalH*scale, 1.0)
			hSlices := max(1, int(math.Ceil(sw/availW)))
			vSlices := max(1, int(math.Ceil(shH/availH)))
			if pageCount == 1 {
				hSlices, vSlices = 1, 1
			} else if hSlices == 1 && vSlices > pageCount {
				vSlices = pageCount
			}
			colSlice := min(max(int(sx/availW), 0), hSlices-1)
			rowSlice := min(max(int(sy/availH), 0), vSlices-1)
			var pageOff int
			if strings.EqualFold(ps.PageOrder, "overThenDown") {
				pageOff = rowSlice*hSlices + colSlice
			} else {
				pageOff = colSlice*vSlices + rowSlice
			}
			globalPage := rg.startPage + min(max(pageOff, 0), pageCount-1)
			localPage, ok := s.globalToLocal[globalPage]
			if !ok {
				if s.selectedOnly {
					return -1, Box{}, false
				}
				if fallbackLocal, okStart := s.globalToLocal[rg.startPage]; okStart {
					localPage = fallbackLocal
				} else {
					localPage = min(max(globalPage, 0), len(s.pageIDs)-1)
				}
			}
			relXPt := mL + max(sx-float64(colSlice)*availW, 0.0)
			relYPt := mT + max(sy-float64(rowSlice)*availH, 0.0)
			box := clampBoxToPage(localPage, Box{X: relXPt * ooxMMPerPt, Y: relYPt * ooxMMPerPt, W: 8, H: 8})
			return localPage, box, true
		}
		for _, rg := range ranges {
			sh := rg.sheet
			type cellKey struct {
				r, c int
			}
			var cellOrder []cellKey
			grouped := make(map[cellKey][]ooxgo.SheetComment)
			for _, cm := range sh.Comments {
				k := cellKey{r: max(cm.Row, 0), c: max(cm.Col, 0)}
				if _, exists := grouped[k]; !exists {
					cellOrder = append(cellOrder, k)
				}
				grouped[k] = append(grouped[k], cm)
			}
			for _, ck := range cellOrder {
				if err := ctx.Err(); err != nil {
					return err
				}
				list := grouped[ck]
				sort.SliceStable(list, func(i, j int) bool {
					pi := strings.TrimSpace(list[i].ParentID) != ""
					pj := strings.TrimSpace(list[j].ParentID) != ""
					if pi != pj {
						return !pi
					}
					return ooxNormalizeISODateTime(list[i].Date) < ooxNormalizeISODateTime(list[j].Date)
				})
				var sb strings.Builder
				rootAuthor := ""
				rootDate := ""
				for idx, cm := range list {
					txt := strings.TrimSpace(cm.Text)
					if txt == "" && len(cm.RichText) > 0 {
						var rb strings.Builder
						for _, rr := range cm.RichText {
							rb.WriteString(rr.Text)
						}
						txt = strings.TrimSpace(rb.String())
					}
					if txt == "" {
						continue
					}
					if sb.Len() == 0 {
						rootAuthor = cm.Author
						rootDate = cm.Date
						sb.WriteString(txt)
					} else {
						sb.WriteByte('\n')
						author := strings.TrimSpace(cm.Author)
						if author == "" {
							author = fmt.Sprintf("回复%d", idx)
						}
						sb.WriteString("[回复] ")
						sb.WriteString(author)
						sb.WriteString(": ")
						sb.WriteString(txt)
					}
				}
				mergedTxt := strings.TrimSpace(sb.String())
				if mergedTxt == "" {
					continue
				}
				localPage, box, ok := locateXLSXCell(rg, ck.r, ck.c)
				if !ok {
					continue
				}
				cellRef := ooxExcelColName(ck.c) + strconv.Itoa(ck.r+1)
				remark := fmt.Sprintf("[%s!%s] %s", sh.Name, cellRef, mergedTxt)
				if err := addTextAnnot(localPage, rootAuthor, rootDate, remark, box); err != nil {
					return err
				}
			}
		}
		seenXLSXBM := make(map[string]bool, len(wb.DefinedNames))
		for _, dn := range wb.DefinedNames {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := strings.TrimSpace(dn.Name)
			if name == "" || dn.Hidden || strings.HasPrefix(strings.ToLower(name), "_xlnm.") || seenXLSXBM[name] {
				continue
			}
			sheetName, row, col, okRef := ooxParseXLSXDefinedNameRef(dn.Formula)
			if !okRef {
				continue
			}
			rg, okSheet := rangeBySheet[strings.ToLower(strings.TrimSpace(sheetName))]
			if !okSheet {
				continue
			}
			localPage, box, okLoc := locateXLSXCell(rg, row, col)
			if !okLoc || localPage < 0 || localPage >= len(s.pageIDs) {
				continue
			}
			seenXLSXBM[name] = true
			leftMM := box.X
			topMM := box.Y
			dest := Dest{Type: "XYZ", PageID: s.pageIDs[localPage], Left: &leftMM, Top: &topMM}
			s.bookmarkDests[strings.ToLower(name)] = ooxInternalDest{localPage: localPage, leftMM: leftMM, topMM: topMM, hasPos: true}
			cellKeyRef := strings.ToLower(strings.TrimSpace(rg.sheet.Name)) + "!" + strings.ToLower(ooxExcelColName(col)+strconv.Itoa(row+1))
			s.bookmarkDests[cellKeyRef] = ooxInternalDest{localPage: localPage, leftMM: leftMM, topMM: topMM, hasPos: true}
			if err := s.editor.AddBookmark(name, dest); err != nil && s.options.Strict {
				return err
			}
		}
	case FormatPPTX:
		parts, pErr := s.ooxReader.ListParts()
		if pErr != nil {
			return nil
		}
		hasComments := false
		for _, pt := range parts {
			low := strings.ToLower(pt)
			if strings.Contains(low, "comment") {
				hasComments = true
				break
			}
		}
		if !hasComments {
			return nil
		}
		pres, err := s.ooxReader.PresentationContext(ctx)
		if err != nil {
			if xpsContextError(ctx, err) {
				return err
			}
			return nil
		}
		slideToLogic := make(map[int]int, len(pres.Slides))
		pageInfos, piErr := s.ooxReader.PagesInfo(ctx)
		if piErr != nil && xpsContextError(ctx, piErr) {
			return piErr
		}
		if piErr == nil && len(pageInfos) > 0 {
			loadedMap := ooxDirectMapPPTXLoadedSlideIndices(pageInfos)
			maxLoadedIdx := -1
			maxPhysIdx := -1
			for i, info := range pageInfos {
				if info.IsNotes {
					continue
				}
				if li := loadedMap[i]; li > maxLoadedIdx {
					maxLoadedIdx = li
				}
				if info.SlideIndex > maxPhysIdx {
					maxPhysIdx = info.SlideIndex
				}
			}
			usePhysIdx := maxPhysIdx >= 0 && len(pres.Slides) > maxLoadedIdx+1 && maxPhysIdx < len(pres.Slides)
			for i, info := range pageInfos {
				if info.IsNotes {
					continue
				}
				slideSlot := loadedMap[i]
				if usePhysIdx {
					slideSlot = info.SlideIndex
				}
				if slideSlot >= 0 && slideSlot < len(pres.Slides) {
					if _, exists := slideToLogic[slideSlot]; !exists {
						slideToLogic[slideSlot] = info.PageIndex
					}
				}
			}
		} else {
			logicPage := 0
			for si, sl := range pres.Slides {
				if s.options.SkipHiddenSlides && sl != nil && sl.Hidden {
					continue
				}
				slideToLogic[si] = logicPage
				logicPage++
				if s.options.OOXImport.IncludeNotesSlides && sl != nil && sl.HasNotes() {
					logicPage++
				}
			}
		}
		for si, sl := range pres.Slides {
			curLogic, ok := slideToLogic[si]
			if !ok || sl == nil {
				continue
			}
			localIdx, ok := s.globalToLocal[curLogic]
			if !ok {
				continue
			}
			for ci, cm := range sl.Comments {
				if err := ctx.Err(); err != nil {
					return err
				}
				var sb strings.Builder
				if t := strings.TrimSpace(cm.Text); t != "" {
					sb.WriteString(t)
				} else {
					for _, p := range cm.Paragraphs {
						for _, r := range p.Runs {
							sb.WriteString(r.Text)
						}
					}
				}
				for _, rep := range cm.Replies {
					rt := strings.TrimSpace(rep.Text)
					if rt == "" {
						continue
					}
					if sb.Len() > 0 {
						sb.WriteByte('\n')
					}
					if strings.TrimSpace(rep.Author) != "" {
						sb.WriteString(strings.TrimSpace(rep.Author))
						sb.WriteString(": ")
					}
					sb.WriteString(rt)
				}
				bx := cm.Position.X * ooxMMPerPt
				by := cm.Position.Y * ooxMMPerPt
				if bx <= 0 && by <= 0 {
					bx, by = 12, 12+float64(ci%10)*10.0
				}
				if err := addTextAnnot(localIdx, cm.Author, cm.Date, sb.String(), Box{X: bx, Y: by, W: 8, H: 8}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// importEmbeddedObjects 扫描OPC包内word/embeddings/、xl/embeddings/与ppt/embeddings/下的内嵌对象并提取为标准OFD附件
// 入参: ctx 取消上下文
// 返回: error 取消或严格模式下的写入错误
func (s *ooxImportSession) importEmbeddedObjects(ctx context.Context) error {
	if s == nil || s.ooxReader == nil || s.editor == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	parts, err := s.ooxReader.ListParts()
	if err != nil || len(parts) == 0 {
		return nil
	}
	sort.Strings(parts)
	usedNames := make(map[string]bool)
	for _, pt := range parts {
		if err := ctx.Err(); err != nil {
			return err
		}
		clean := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(pt), "\\", "/"), "/")
		low := strings.ToLower(clean)
		if strings.HasSuffix(low, "/") || strings.HasSuffix(low, ".rels") {
			continue
		}
		if !strings.HasPrefix(low, "word/embeddings/") && !strings.HasPrefix(low, "xl/embeddings/") && !strings.HasPrefix(low, "ppt/embeddings/") {
			continue
		}
		data, rErr := s.ooxReader.ReadPart(pt)
		if rErr != nil {
			if xpsContextError(ctx, rErr) {
				return rErr
			}
			if s.options.Strict {
				return rErr
			}
			if s.ooxWarnings != nil {
				s.ooxWarnings.add(ooxgo.Diagnostic{Part: clean, Message: fmt.Sprintf("读取内嵌附件失败: %v", rErr)})
			}
			continue
		}
		if len(data) == 0 {
			continue
		}
		baseName := strings.TrimSpace(path.Base(clean))
		if baseName == "" || baseName == "." || baseName == "/" {
			baseName = "embedded.bin"
		}
		cand := baseName
		ext := path.Ext(baseName)
		stem := strings.TrimSuffix(baseName, ext)
		for seq := 2; usedNames[strings.ToLower(cand)]; seq++ {
			cand = fmt.Sprintf("%s_%d%s", stem, seq, ext)
		}
		usedNames[strings.ToLower(cand)] = true
		if _, aErr := s.editor.AddAttachmentContext(ctx, cand, data); aErr != nil {
			if xpsContextError(ctx, aErr) || s.options.Strict {
				return aErr
			}
			if s.ooxWarnings != nil {
				s.ooxWarnings.add(ooxgo.Diagnostic{Part: clean, Message: fmt.Sprintf("写入OFD附件失败: %v", aErr)})
			}
		}
	}
	return nil
}

// convertPages 批量转换多个零基页面索引
// 入参: ctx 取消上下文, pages 目标零基页索引列表
// 返回: error 转换或取消错误
func (s *ooxImportSession) convertPages(ctx context.Context, pages []int) error {
	if s.ooxReader == nil {
		return fmt.Errorf("Office import is closed")
	}
	if s.finished || s.editor == nil {
		return fmt.Errorf("Office import is finished")
	}
	if s.err != nil {
		return s.err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return s.convertPagesBatch(ctx, pages)
}

// forkWorkerSession 基于独立ooxgo.Renderer分支构造无锁隔离的工作Goroutine导入视图，仅写私有暂存区不修改主编辑器
// 入参: forked 分支后的ooxgo渲染器
// 返回: *ooxImportSession 工作Goroutine隔离会话
func (s *ooxImportSession) forkWorkerSession(forked *ooxgo.Renderer) *ooxImportSession {
	keepOwner := s.fontKeepOwner
	if keepOwner == nil {
		keepOwner = s
	}
	return &ooxImportSession{
		ooxReader:       s.ooxReader,
		ooxRenderer:     forked,
		ooxFontCache:    s.ooxFontCache,
		metaFontOpts:    s.metaFontOpts,
		editor:          s.editor,
		renderer:        s.renderer,
		runtime:         s.runtime,
		options:         s.options,
		format:          s.format,
		sourcePages:     s.sourcePages,
		globalToLocal:   s.globalToLocal,
		selectedOnly:    s.selectedOnly,
		pageIDs:         s.pageIDs,
		bookmarkDests:   s.bookmarkDests,
		pageFirstDest:   s.pageFirstDest,
		fontsByTag:      make(map[uint64]*ooxImportedFont),
		fontTagByPtr:    make(map[ooxFontPtrKey]uint64),
		fontTagByHash:   make(map[ooxFontKey]uint64),
		fontHashByTag:   make(map[uint64][32]byte),
		fontItalicByTag: make(map[uint64]bool),
		fontOTByTag:     make(map[uint64]*ooxFontOTMeta),
		fontDigests:     s.fontDigests,
		fontKeepMu:      s.fontKeepMu,
		fontKeepOwner:   keepOwner,
		fontsByExt:      make(map[ooxExtFontKey]*ooxImportedFont),
		imagesByHash:    make(map[[32]byte]ooxCachedImage),
		svgFontMu:       s.svgFontMu,
		svgFontOutlines: s.svgFontOutlines,
		svgFontFlight:   s.svgFontFlight,
		shared:          s.shared,
		ooxWarnings:     s.ooxWarnings,
		stage:           &ooxPageStage{},
	}
}

// convertPagesBatch 在多核环境使用ooxgo.Renderer.Fork有界滑窗并行生成页面场景并按源序确定性提交资源与图元
// 入参: ctx 取消上下文, pages 待转换零基页索引列表
// 返回: error 转换或取消错误
func (s *ooxImportSession) convertPagesBatch(ctx context.Context, pages []int) error {
	if len(pages) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	pending := make([]int, 0, len(pages))
	seen := make(map[int]bool, len(pages))
	for _, index := range pages {
		if index < 0 || index >= len(s.ready) {
			return fmt.Errorf("invalid page index: %d", index)
		}
		if s.ready[index] || seen[index] {
			continue
		}
		seen[index] = true
		if s.transferred && s.editorPageIndex(index) < 0 {
			s.ready[index] = true
			continue
		}
		pending = append(pending, index)
	}
	if len(pending) == 0 {
		return nil
	}
	prevDefer := s.deferTableCommit
	s.deferTableCommit = true
	defer func() {
		s.deferTableCommit = prevDefer
	}()
	workers := 1
	if len(pending) > 1 && runtime.GOOS != "js" && runtime.GOARCH != "wasm" && s.ooxRenderer != nil && s.editor != nil && s.editor.backendState.usesDefaultFonts() {
		workers = min(len(pending), conversionWorkers(ctx))
	}
	if workers <= 1 {
		for _, index := range pending {
			if err := s.ConvertPage(ctx, index); err != nil {
				return err
			}
		}
		return s.flushPendingTables(ctx)
	}
	ctx = s.runtime.context(ctx)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.inputReader.setContext(runCtx)
	defer s.inputReader.setContext(ctx)
	if s.shared == nil {
		s.shared = newOOXSharedImportCache()
	}
	forkedRenderers := make([]*ooxgo.Renderer, 0, workers)
	for i := 0; i < workers; i++ {
		fr, err := s.ooxRenderer.Fork(runCtx)
		if err != nil {
			for _, opened := range forkedRenderers {
				_ = opened.Close()
			}
			if xpsContextError(ctx, err) {
				return err
			}
			s.inputReader.setContext(ctx)
			for _, index := range pending {
				if err := s.ConvertPage(ctx, index); err != nil {
					return err
				}
			}
			return s.flushPendingTables(ctx)
		}
		forkedRenderers = append(forkedRenderers, fr)
	}
	defer func() {
		for _, opened := range forkedRenderers {
			_ = opened.Close()
		}
	}()
	type jobItem struct {
		slot      int
		localPage int
	}
	type taskResult struct {
		slot int
		task ooxPageTask
	}
	window := min(len(pending), workers*2)
	jobs := make(chan jobItem, window)
	results := make(chan taskResult, window)
	panicCh := make(chan error, 1)
	var wg sync.WaitGroup
	for _, fr := range forkedRenderers {
		wg.Add(1)
		go func(renderer *ooxgo.Renderer) {
			defer wg.Done()
			var curJob jobItem
			hasJob := false
			defer func() {
				if r := recover(); r != nil {
					var panicErr error
					if hasJob {
						panicErr = fmt.Errorf("import Office page %d: panic: %v", curJob.localPage+1, r)
					} else {
						panicErr = fmt.Errorf("import Office worker panic: %v", r)
					}
					select {
					case panicCh <- panicErr:
					default:
					}
					cancel()
				}
			}()
			ws := s.forkWorkerSession(renderer)
			for job := range jobs {
				if runCtx.Err() != nil {
					return
				}
				curJob = job
				hasJob = true
				ws.stage = &ooxPageStage{}
				ws.report = ImportReport{}
				clear(ws.fontsByTag)
				clear(ws.fontsByExt)
				clear(ws.imagesByHash)
				task := ws.buildScenePageTask(runCtx, job.localPage)
				hasJob = false
				select {
				case results <- taskResult{slot: job.slot, task: task}:
				case <-runCtx.Done():
					return
				}
			}
		}(fr)
	}
	nextSend := 0
	sendNext := func() {
		if nextSend < len(pending) {
			jobs <- jobItem{slot: nextSend, localPage: pending[nextSend]}
			nextSend++
		}
	}
	for i := 0; i < window; i++ {
		sendNext()
	}
	readyBuf := make(map[int]ooxPageTask, window)
	var retErr error
	for nextCommit := 0; nextCommit < len(pending); nextCommit++ {
		select {
		case err := <-panicCh:
			retErr = err
			s.err = retErr
		default:
		}
		if retErr != nil {
			break
		}
		for {
			if _, ok := readyBuf[nextCommit]; ok {
				break
			}
			select {
			case err := <-panicCh:
				retErr = err
				s.err = retErr
			case res := <-results:
				readyBuf[res.slot] = res.task
			case <-ctx.Done():
				retErr = ctx.Err()
			}
			if retErr != nil {
				break
			}
		}
		if retErr != nil {
			break
		}
		task := readyBuf[nextCommit]
		delete(readyBuf, nextCommit)
		sendNext()
		if task.err != nil {
			if xpsContextError(ctx, task.err) {
				retErr = task.err
			} else {
				retErr = fmt.Errorf("import Office page %d: %w", task.localPage+1, task.err)
				s.err = retErr
			}
			break
		}
		if err := s.commitConvertedPage(ctx, task); err != nil {
			retErr = err
			break
		}
	}
	cancel()
	close(jobs)
	wg.Wait()
	s.drainOOXWarnings()
	if retErr == nil {
		retErr = s.flushPendingTables(ctx)
	}
	return retErr
}

// buildScenePageTask 零拷贝消费ooxgo.Renderer.ViewPageScene生成单页OFD图元、背景路径、外链与预构建表格元数据
// 入参: ctx 取消上下文, localPage 零基局部页码
// 返回: ooxPageTask 单页转换产物
func (s *ooxImportSession) buildScenePageTask(ctx context.Context, localPage int) ooxPageTask {
	task := ooxPageTask{localPage: localPage, stage: s.stage}
	srcIdx := s.sourcePages[localPage]
	err := s.ooxRenderer.ViewPageScene(ctx, srcIdx, func(scene *ooxgo.PageScene) error {
		if scene == nil {
			return nil
		}
		task.sceneWidth = scene.Width
		task.sceneHeight = scene.Height
		objects := make([]GraphicObject, 0, len(scene.Elements)+4)
		var objTableIdx []int
		var pendingLinks []ooxPendingLink
		if scene.Background.A > 0 && !(scene.Background.R > 0.999 && scene.Background.G > 0.999 && scene.Background.B > 0.999 && scene.Background.A > 0.999) {
			if fc := ooxColorToFill(scene.Background, 1.0); fc != nil && scene.Width > 0 && scene.Height > 0 {
				wMM := scene.Width * ooxMMPerPt
				hMM := scene.Height * ooxMMPerPt
				fillTrue := true
				strokeFalse := false
				objects = append(objects, GraphicObject{
					Type: "PathObject",
					PathObject: &PathObject{
						Boundary:        formatCompactBox(Box{W: wMM, H: hMM}),
						Fill:            &fillTrue,
						Stroke:          &strokeFalse,
						FillColor:       fc,
						AbbreviatedData: fmt.Sprintf("M 0 0 L %s 0 L %s %s L 0 %s C", ofdCompactNumber(wMM), ofdCompactNumber(wMM), ofdCompactNumber(hMM), ofdCompactNumber(hMM)),
					},
				})
				objTableIdx = append(objTableIdx, -1)
				s.report.PathObjects++
			}
		}
		prevBg := s.curSceneBg
		s.curSceneBg = scene.Background
		elObjs, elTableIdx, elLinks, emitErr := s.emitSceneElements(ctx, scene.Elements, ooxGroupFrame{matrix: gfxgo.Identity(), opacity: 1.0}, nil, scene.Tables)
		s.curSceneBg = prevBg
		if emitErr != nil {
			return emitErr
		}
		objects = append(objects, elObjs...)
		objTableIdx = append(objTableIdx, elTableIdx...)
		pendingLinks = append(pendingLinks, elLinks...)
		for _, lk := range scene.Links {
			if lk.Bounds.Empty() {
				continue
			}
			box := ooxRectToBox(gfxgo.Rect{
				Min: gfxgo.Pt(lk.Bounds.Min.X*ooxMMPerPt, lk.Bounds.Min.Y*ooxMMPerPt),
				Max: gfxgo.Pt(lk.Bounds.Max.X*ooxMMPerPt, lk.Bounds.Max.Y*ooxMMPerPt),
			})
			if pl, okLink := s.resolvePendingLink(box, lk.URI, lk.TargetPage, lk.TargetY); okLink {
				pendingLinks = append(pendingLinks, pl)
			}
		}
		if len(scene.Tables) > 0 && len(objects) > 0 {
			pageData := ooxPrepareSceneTablePageData(scene.Tables, scene.Elements)
			stagedTables := make([]ooxStagedTable, len(scene.Tables))
			for ti, st := range scene.Tables {
				tbl, frame, ok := ooxBuildTableFromPreparedScene(st, pageData)
				stagedTables[ti] = ooxStagedTable{
					id:    st.ID,
					table: tbl,
					frame: frame,
					valid: ok,
				}
			}
			task.stagedTables = stagedTables
		}
		task.objects = objects
		task.objTableIdx = objTableIdx
		task.pendingLinks = pendingLinks
		return nil
	})
	if err != nil {
		task.err = err
		return task
	}
	if s.stage != nil {
		task.report = s.report
	}
	return task
}

// commitPageTask 将单页转换产物中的暂存资源提交至主编辑器并重映射图元、写入页面内容、外链与表格标引
// 入参: ctx 取消上下文, targetIdx 编辑器目标页下标, task 单页转换产物
// 返回: error 资源注册或提交错误
func (s *ooxImportSession) commitPageTask(ctx context.Context, targetIdx int, task ooxPageTask) error {
	if task.stage != nil {
		var fontMap map[string]string
		if len(task.stage.fonts) > 0 {
			fontMap = make(map[string]string, len(task.stage.fonts))
			for _, sf := range task.stage.fonts {
				if sf.embedded {
					tag, ok := s.fontTagByHash[sf.fontKey]
					if !ok {
						s.nextFontTag++
						tag = s.nextFontTag
						s.fontTagByHash[sf.fontKey] = tag
						s.fontHashByTag[tag] = sf.fontKey.hash
					}
					if cached, exists := s.fontsByTag[tag]; exists {
						fontMap[sf.placeholderID] = cached.id
						continue
					}
					id, addErr := s.editor.addFontResource(sf.parsed, sf.parsedSum)
					if addErr != nil {
						return addErr
					}
					s.editor.fontMetrics[id] = sf.metrics
					s.fontsByTag[tag] = &ooxImportedFont{id: id, metrics: sf.metrics}
					fontMap[sf.placeholderID] = id
				} else {
					if cached, exists := s.fontsByExt[sf.extKey]; exists {
						fontMap[sf.placeholderID] = cached.id
						continue
					}
					id, addErr := s.editor.addExternalFont(sf.extKey.family, sf.extKey.family, "", sf.extKey.bold, sf.extKey.italic)
					if addErr != nil {
						return addErr
					}
					s.fontsByExt[sf.extKey] = &ooxImportedFont{id: id}
					fontMap[sf.placeholderID] = id
				}
			}
		}
		var imgMap map[string]string
		if len(task.stage.images) > 0 {
			imgMap = make(map[string]string, len(task.stage.images))
			for _, si := range task.stage.images {
				if !si.hasEffects && si.origSum != ([32]byte{}) {
					if cached, exists := s.imagesByHash[si.origSum]; exists {
						imgMap[si.placeholderID] = cached.id
						continue
					}
				}
				if si.pngSum != ([32]byte{}) {
					if cached, exists := s.imagesByHash[si.pngSum]; exists {
						if !si.hasEffects && si.origSum != ([32]byte{}) {
							s.imagesByHash[si.origSum] = cached
						}
						imgMap[si.placeholderID] = cached.id
						continue
					}
				}
				var id string
				var addErr error
				if si.rawDirect {
					id, addErr = s.editor.AddImageContext(ctx, si.data)
				} else if si.outFormat != "" {
					id, addErr = s.editor.addImage(ctx, si.data, image.Pt(si.w, si.h), si.outFormat, nil, si.pngSum, true)
				} else {
					id, addErr = s.editor.addDecodedImageContext(ctx, si.data, si.decoded)
				}
				if addErr != nil {
					return addErr
				}
				rec := ooxCachedImage{id: id, w: si.w, h: si.h}
				if si.pngSum != ([32]byte{}) {
					s.imagesByHash[si.pngSum] = rec
				}
				if !si.hasEffects && si.origSum != ([32]byte{}) {
					s.imagesByHash[si.origSum] = rec
				}
				imgMap[si.placeholderID] = id
			}
		}
		ooxRemapObjectsResources(task.objects, fontMap, imgMap)
		s.report.PathObjects += task.report.PathObjects
		s.report.TextObjects += task.report.TextObjects
		s.report.ImageObjects += task.report.ImageObjects
		if len(task.report.Warnings) > 0 {
			s.report.Warnings = append(s.report.Warnings, task.report.Warnings...)
		}
	}
	if task.sceneWidth > 0 && task.sceneHeight > 0 {
		wMM := task.sceneWidth * ooxMMPerPt
		hMM := task.sceneHeight * ooxMMPerPt
		s.editor.pages[targetIdx].Area.PhysicalBox = fmt.Sprintf("0 0 %s %s", ofdNumber(wMM), ofdNumber(hMM))
	}
	prevCount := 0
	if len(s.editor.pages[targetIdx].Content.Layer) > 0 {
		prevCount = len(s.editor.pages[targetIdx].Content.Layer[0].Objects)
	}
	if len(task.objects) > 0 {
		val := &editorValidation{Editor: s.editor}
		if err := val.appendValidatedObjects(ctx, targetIdx, task.objects, false, nil); err != nil {
			return err
		}
	}
	if len(task.pendingLinks) > 0 {
		if err := s.commitPageLinks(ctx, targetIdx, task.pendingLinks); err != nil {
			return err
		}
	}
	if len(task.stagedTables) > 0 && len(task.objects) > 0 {
		if err := s.commitPageTables(ctx, targetIdx, task.stagedTables, prevCount, task.objTableIdx); err != nil {
			return err
		}
	}
	return nil
}

// commitConvertedPage 按与ConvertPage一致的事务回滚与进度语义提交并行生成的单页产物
// 入参: ctx 取消上下文, task 单页转换产物
// 返回: error 提交或取消错误
func (s *ooxImportSession) commitConvertedPage(ctx context.Context, task ooxPageTask) (err error) {
	index := task.localPage
	targetIdx := s.editorPageIndex(index)
	if s.transferred && targetIdx < 0 {
		s.ready[index] = true
		return nil
	}
	savedPage := cloneEditorData(s.editor.pages[targetIdx])
	savedReport := s.report
	savedWarnLen := len(s.report.Warnings)
	savedPendingTables := len(s.pendingTables)
	defer func() {
		if err == nil {
			return
		}
		if xpsContextError(ctx, err) {
			if curIdx := s.editorPageIndex(index); curIdx >= 0 {
				s.editor.pages[curIdx] = savedPage
			}
			s.editor.previewPages = nil
			if savedWarnLen < len(s.report.Warnings) {
				clear(s.report.Warnings[savedWarnLen:])
				savedReport.Warnings = s.report.Warnings[:savedWarnLen]
			} else {
				savedReport.Warnings = s.report.Warnings
			}
			if savedPendingTables < len(s.pendingTables) {
				clear(s.pendingTables[savedPendingTables:])
				s.pendingTables = s.pendingTables[:savedPendingTables]
			}
			s.report = savedReport
			s.ready[index] = false
			return
		}
		s.err = err
	}()
	if err := s.commitPageTask(ctx, targetIdx, task); err != nil {
		return fmt.Errorf("import Office page %d: %w", index+1, err)
	}
	s.report.Pages++
	if err := editorProgress(s.options.OnProgress).withContext(ctx).report("convert", s.report.Pages, len(s.ready)); err != nil {
		return err
	}
	s.ready[index] = true
	return nil
}

// convertScenePage 消费ooxgo.Renderer.ViewPageScene并输出OFD路径、文字、图像、链接注解与OFDGo.Table语义标引
// 入参: ctx 取消上下文, localPage 局部页码, targetIdx 编辑器目标页下标
// 返回: error 转换或提交错误
func (s *ooxImportSession) convertScenePage(ctx context.Context, localPage, targetIdx int) error {
	task := s.buildScenePageTask(ctx, localPage)
	if task.err != nil {
		return task.err
	}
	return s.commitPageTask(ctx, targetIdx, task)
}

// keepFontData 并发安全并按切片首地址去重保留原始字体字节，防止字体指针缓存因垃圾回收发生地址复用冲突
// 入参: data 原始字体字节切片
func (s *ooxImportSession) keepFontData(data []byte) {
	if len(data) == 0 {
		return
	}
	owner := s.fontKeepOwner
	if owner == nil {
		owner = s
	}
	key := ooxFontPtrKey{ptr: unsafe.SliceData(data), size: len(data)}
	mu := s.fontKeepMu
	if mu == nil {
		mu = owner.fontKeepMu
	}
	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	if owner.fontKeepSeen == nil {
		owner.fontKeepSeen = make(map[ooxFontPtrKey]struct{})
	}
	if _, exists := owner.fontKeepSeen[key]; exists {
		return
	}
	owner.fontKeepSeen[key] = struct{}{}
	owner.fontDataKeep = append(owner.fontDataKeep, data)
}

// resolveFontTag 为字体字节切片与字面索引分配轻量摘要键并缓存SHA-256摘要、原生斜体标记与OpenType排版元数据
// 入参: data SFNT或TTC原始字节, index 集合字面索引
// 返回: uint64 轻量字体标识键, [32]byte 内容摘要, bool 字体本身是否为斜体
func (s *ooxImportSession) resolveFontTag(data []byte, index int) (uint64, [32]byte, bool) {
	if len(data) == 0 {
		return 0, [32]byte{}, false
	}
	ptrKey := ooxFontPtrKey{ptr: unsafe.SliceData(data), size: len(data), index: index}
	if tag, ok := s.fontTagByPtr[ptrKey]; ok {
		return tag, s.fontHashByTag[tag], s.fontItalicByTag[tag]
	}
	sum := s.fontDigests.sum(data)
	hashKey := ooxFontKey{hash: sum, index: index}
	if tag, ok := s.fontTagByHash[hashKey]; ok {
		s.fontTagByPtr[ptrKey] = tag
		s.keepFontData(data)
		return tag, sum, s.fontItalicByTag[tag]
	}
	s.nextFontTag++
	tag := s.nextFontTag
	isItalic := false
	var otMeta *ooxFontOTMeta
	if s.shared != nil {
		isItalic, otMeta = s.shared.resolveFontMeta(data, index, sum)
	} else if tables, err := ooxFontTablesCached(data, index, sum); err == nil {
		_, isItalic = sfntTableStyleFlags(tables)
		otMeta = ooxParseFontOTMeta(tables)
	}
	s.fontTagByHash[hashKey] = tag
	s.fontTagByPtr[ptrKey] = tag
	s.fontHashByTag[tag] = sum
	s.fontItalicByTag[tag] = isItalic
	if otMeta != nil {
		s.fontOTByTag[tag] = otMeta
	}
	s.keepFontData(data)
	return tag, sum, isItalic
}

// renderSubSceneToImageObject 调用ooxgo.RenderSubScene将局部或混合子场景高分辨率光栅化为OFD图像图元
// 入参: ctx 取消上下文, boundsPt 页面pt坐标离屏框, opacity 附加不透明度, clips 裁剪栈, bg 可选背景色（nil按透明底渲染）, elems 待渲染场景元素切片
// 返回: []GraphicObject 生成的OFD图像图元切片, error 渲染或注册错误
func (s *ooxImportSession) renderSubSceneToImageObject(ctx context.Context, boundsPt gfxgo.Rect, opacity float64, clips []ooxClipEntry, bg *gfxgo.Color, elems []ooxgo.SceneElement) ([]GraphicObject, error) {
	if len(elems) == 0 || !finite(boundsPt.Min.X) || !finite(boundsPt.Min.Y) || !finite(boundsPt.Max.X) || !finite(boundsPt.Max.Y) || boundsPt.Empty() || boundsPt.Width() <= 1e-4 || boundsPt.Height() <= 1e-4 {
		return nil, nil
	}
	_, _, effScale, okSize := ooxClampRasterSize(boundsPt.Width(), boundsPt.Height(), s.fallbackRasterDPI())
	if !okSize {
		return nil, nil
	}
	opts := ooxgo.RenderOptions{
		DPI:        effScale * 72.0,
		Background: bg,
		FontCache:  s.ooxFontCache,
	}
	if opts.Background == nil {
		tr := gfxgo.Transparent
		opts.Background = &tr
	}
	if s.ooxWarnings != nil {
		opts.Warning = s.ooxWarnings.add
	}
	rgba, err := ooxgo.RenderSubScene(ctx, elems, boundsPt, opts)
	if err != nil || rgba == nil {
		return nil, err
	}
	var pngBuf bytes.Buffer
	if err := encodePDFPNGInspectContext(ctx, &pngBuf, rgba, pdfInspectImage(rgba), 1, 3, false); err != nil {
		return nil, err
	}
	resID, err := s.registerEncodedPNG(ctx, pngBuf.Bytes(), rgba)
	if err != nil || resID == "" {
		return nil, err
	}
	box := ooxRectToBox(gfxgo.RectXYWH(boundsPt.Min.X*ooxMMPerPt, boundsPt.Min.Y*ooxMMPerPt, boundsPt.Width()*ooxMMPerPt, boundsPt.Height()*ooxMMPerPt))
	if !xpsBoxFinite(box) {
		return nil, nil
	}
	clipNode, emptyClip := ooxBuildClips(clips, nil, box)
	if emptyClip {
		return nil, nil
	}
	imgObj := &ImageObject{
		Boundary:   formatCompactBox(box),
		CTM:        ooxFormatMatrix(box.W, 0, 0, box.H, 0, 0),
		ResourceID: resID,
		Clips:      clipNode,
	}
	if alpha := clampUnitByte(opacity); alpha < 255 {
		a := alpha
		imgObj.Alpha = &a
	}
	s.report.ImageObjects++
	return []GraphicObject{{Type: "ImageObject", ImageObject: imgObj}}, nil
}

// renderOffscreenToImageObject 使用高分辨率gfxgo离屏光栅化渲染特效或透明合成组并输出精准透明OFD ImageObject
// 入参: ctx 取消上下文, boundsPt 页面pt坐标离屏框, opacity 附加不透明度, clips 裁剪栈, record 录制回调
// 返回: []GraphicObject 生成的OFD图像图元切片, error 渲染或注册错误
func (s *ooxImportSession) renderOffscreenToImageObject(ctx context.Context, boundsPt gfxgo.Rect, opacity float64, clips []ooxClipEntry, record func(rec *gfxgo.Recorder, filterScale float64)) ([]GraphicObject, error) {
	if !finite(boundsPt.Min.X) || !finite(boundsPt.Min.Y) || !finite(boundsPt.Max.X) || !finite(boundsPt.Max.Y) || boundsPt.Empty() || boundsPt.Width() <= 1e-4 || boundsPt.Height() <= 1e-4 {
		return nil, nil
	}
	dpi := s.fallbackRasterDPI()
	pxW, pxH, effScale, okSize := ooxClampRasterSize(boundsPt.Width(), boundsPt.Height(), dpi)
	if !okSize {
		return nil, nil
	}
	rec := gfxgo.NewRecorder()
	record(rec, effScale)
	scene := rec.Finish()
	transform := gfxgo.Scale(float64(pxW)/boundsPt.Width(), float64(pxH)/boundsPt.Height()).Mul(gfxgo.Translate(-boundsPt.Min.X, -boundsPt.Min.Y))
	rgba, err := gfxgo.RenderImage(ctx, scene, pxW, pxH, gfxgo.RenderOptions{
		Transform: transform,
	})
	if err != nil {
		return nil, err
	}
	if rgba == nil {
		return nil, nil
	}
	var pngBuf bytes.Buffer
	if err := encodePDFPNGInspectContext(ctx, &pngBuf, rgba, pdfInspectImage(rgba), 1, 3, false); err != nil {
		return nil, err
	}
	resID, err := s.registerEncodedPNG(ctx, pngBuf.Bytes(), rgba)
	if err != nil || resID == "" {
		return nil, err
	}
	box := ooxRectToBox(gfxgo.RectXYWH(boundsPt.Min.X*ooxMMPerPt, boundsPt.Min.Y*ooxMMPerPt, boundsPt.Width()*ooxMMPerPt, boundsPt.Height()*ooxMMPerPt))
	if !xpsBoxFinite(box) {
		return nil, nil
	}
	clipNode, emptyClip := ooxBuildClips(clips, nil, box)
	if emptyClip {
		return nil, nil
	}
	imgObj := &ImageObject{
		Boundary:   formatCompactBox(box),
		CTM:        ooxFormatMatrix(box.W, 0, 0, box.H, 0, 0),
		ResourceID: resID,
		Clips:      clipNode,
	}
	if alpha := clampUnitByte(opacity); alpha < 255 {
		a := alpha
		imgObj.Alpha = &a
	}
	s.report.ImageObjects++
	return []GraphicObject{{Type: "ImageObject", ImageObject: imgObj}}, nil
}

// recordScenePathToGFX 将单个ScenePath及其内描边、箭头与视觉效果录制到世界pt空间的gfxgo.Recorder
// 入参: ctx 取消上下文, rec 录制器, p 场景路径, matPt 局部到页面pt矩阵, opacity 元素不透明度, filterScale 滤镜像素倍率, eff 生效特效, includeBody 是否绘制路径本体
func (s *ooxImportSession) recordScenePathToGFX(ctx context.Context, rec *gfxgo.Recorder, p *ooxgo.ScenePath, matPt gfxgo.Matrix, opacity, filterScale float64, eff *ooxgo.SceneEffects, includeBody bool) {
	if p == nil || p.Path.Empty() {
		return
	}
	hasFill := p.Fill.Kind != ooxgo.ScenePaintNone
	hasStroke := p.Stroke != nil && p.Stroke.Paint.Kind != ooxgo.ScenePaintNone && p.Stroke.Width > 0
	if !hasFill && !hasStroke {
		return
	}
	worldPath := p.Path.Transform(matPt)
	worldBounds := worldPath.Bounds()
	var fillPaint gfxgo.Paint
	var fillValid, fillNoRot bool
	if hasFill {
		fp, _, noRot := ooxResolveNoRotatePaint(p.Fill, matPt, worldBounds)
		fillNoRot = noRot
		if noRot {
			fillPaint, fillValid = ooxScenePaintToGFX(ctx, fp, 1.0)
		} else {
			fillPaint, fillValid = ooxScenePaintToGFX(ctx, p.Fill, 1.0)
		}
	}
	type arrowGeom struct {
		path       gfxgo.Path
		openStroke bool
	}
	var strokePaint gfxgo.Paint
	var strokeValid, strokeNoRot bool
	var worldStroke ooxgo.SceneStroke
	var arrows []arrowGeom
	var arrowLW float64
	if hasStroke {
		sp, _, noRot := ooxResolveNoRotatePaint(p.Stroke.Paint, matPt, worldBounds)
		strokeNoRot = noRot
		if noRot {
			strokePaint, strokeValid = ooxScenePaintToGFX(ctx, sp, 1.0)
		} else {
			strokePaint, strokeValid = ooxScenePaintToGFX(ctx, p.Stroke.Paint, 1.0)
		}
		if strokeValid {
			params := matPt.AffineParams()
			sc := 0.5 * (math.Hypot(params[0], params[1]) + math.Hypot(params[2], params[3]))
			if strokeNoRot {
				worldStroke = *p.Stroke
				if sc > 0 {
					worldStroke.Width *= sc
				}
			}
			if p.Stroke.Extra != nil && (p.Stroke.Extra.HeadEnd != nil || p.Stroke.Extra.TailEnd != nil) {
				if hTip, hDir, tTip, tDir, okEnd := ooxPathEndpoints(worldPath); okEnd {
					if sc <= 0 {
						sc = 1.0
					}
					arrowLW = p.Stroke.Width * sc
					if ap, open := ooxBuildArrowHeadPath(hTip, hDir, p.Stroke.Extra.HeadEnd, arrowLW); !ap.Empty() {
						arrows = append(arrows, arrowGeom{path: ap, openStroke: open})
					}
					if ap, open := ooxBuildArrowHeadPath(tTip, tDir, p.Stroke.Extra.TailEnd, arrowLW); !ap.Empty() {
						arrows = append(arrows, arrowGeom{path: ap, openStroke: open})
					}
				}
			}
		}
	}
	drawBody := func(r *gfxgo.Recorder) {
		if fillValid {
			if fillNoRot {
				r.Fill(worldPath, p.FillRule, fillPaint)
			} else {
				r.Save()
				r.Concat(matPt)
				r.Fill(p.Path, p.FillRule, fillPaint)
				r.Restore()
			}
		}
		if strokeValid {
			r.Save()
			if !strokeNoRot {
				r.Concat(matPt)
				ooxRecordSceneStrokeGFX(r, p.Path, p.Stroke, strokePaint)
			} else {
				ooxRecordSceneStrokeGFX(r, worldPath, &worldStroke, strokePaint)
			}
			r.Restore()
			for _, ag := range arrows {
				if ag.openStroke {
					r.Stroke(ag.path, gfxgo.StrokeStyle{Width: arrowLW, Cap: gfxgo.CapRound, Join: gfxgo.JoinRound}, strokePaint)
				} else {
					r.Fill(ag.path, gfxgo.FillNonZero, strokePaint)
				}
			}
		}
	}
	useOp := opacity > 0 && opacity < 1-1e-4
	if useOp {
		op := float32(opacity)
		rec.PushLayer(gfxgo.LayerSpec{Opacity: &op, Isolated: true})
	}
	ooxRecordWithEffects(rec, eff, worldBounds, matPt, filterScale, includeBody, drawBody)
	if useOp {
		rec.PopLayer()
	}
}

// recordSceneImageToGFX 将单个SceneImage（含裁剪、颜色特效、平铺与视觉效果）录制到世界pt空间的gfxgo.Recorder
// 入参: ctx 取消上下文, rec 录制器, img 场景图像, matPt 局部到页面pt矩阵, opacity 元素不透明度, filterScale 滤镜像素倍率, eff 生效特效, includeBody 是否绘制图像本体
// 返回: error 取消、解码或渲染错误
func (s *ooxImportSession) recordSceneImageToGFX(ctx context.Context, rec *gfxgo.Recorder, img *ooxgo.SceneImage, matPt gfxgo.Matrix, opacity, filterScale float64, eff *ooxgo.SceneEffects, includeBody bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if img == nil || len(img.Data) == 0 || img.Bounds.Empty() {
		return nil
	}
	if img.Scene3D != nil || img.Shape3D != nil {
		rb := ooxImage3DBoundsPt(img, matPt, eff)
		if _, _, effScale, okSize := ooxClampRasterSize(rb.Width(), rb.Height(), s.fallbackRasterDPI()); okSize {
			icopy := *img
			icopy.Matrix = matPt
			icopy.Effects = eff
			icopy.Opacity = opacity
			tr := gfxgo.Transparent
			opts := ooxgo.RenderOptions{DPI: effScale * 72.0, Background: &tr, FontCache: s.ooxFontCache}
			if s.ooxWarnings != nil {
				opts.Warning = s.ooxWarnings.add
			}
			rgba, rErr := ooxgo.RenderSubScene(ctx, []ooxgo.SceneElement{{Kind: ooxgo.SceneElementImage, Image: &icopy}}, rb, opts)
			if rErr != nil {
				return rErr
			}
			if rgba != nil {
				surf, sErr := gfxgo.SurfaceFromImage(rgba, gfxgo.SRGB())
				if sErr != nil {
					return sErr
				}
				if surf != nil {
					rec.DrawImage(surf, rb, gfxgo.FilterBilinear, 1.0)
				}
			}
		}
		return nil
	}
	dec, _, err := baseimage.DecodePixelsContext(ctx, img.Data)
	if err != nil {
		return err
	}
	if dec == nil {
		return nil
	}
	if baseimage.IsJPEG(img.Data) {
		if ori, _, _ := ooxDirectInspectJPEG(img.Data); ori >= 2 && ori <= 8 {
			dec = ooxApplyExifOrientation(dec, ori)
		}
	}
	if ooxHasImageColorEffects(img.ImageEffects) {
		var effErr error
		dec, effErr = ooxApplyImageColorEffectsContext(ctx, dec, img.ImageEffects)
		if effErr != nil {
			return effErr
		}
		if dec == nil {
			return nil
		}
	}
	surf, err := gfxgo.SurfaceFromImage(dec, gfxgo.SRGB())
	if err != nil {
		return err
	}
	if surf == nil {
		return nil
	}
	visRect := img.Bounds
	fullRect, hasCrop := ooxCropFullRect(visRect, img.Crop)
	worldBounds := visRect.Transform(matPt)
	isTile := img.ImageEffects != nil && img.ImageEffects.Tile
	var tilePath, clipPath gfxgo.Path
	var tilePaint gfxgo.Paint
	if isTile {
		b := dec.Bounds()
		sx, sy := img.ImageEffects.TileScaleX, img.ImageEffects.TileScaleY
		if sx <= 0 {
			sx = 1.0
		}
		if sy <= 0 {
			sy = 1.0
		}
		tw, th := float64(b.Dx())*0.75*sx, float64(b.Dy())*0.75*sy
		ox, oy := ooxTileOriginPt(visRect, tw, th, img.ImageEffects.TileOffsetX, img.ImageEffects.TileOffsetY, img.ImageEffects.TileAlign)
		var pb gfxgo.PathBuilder
		pb.AddRect(visRect)
		tilePath = pb.Build()
		tilePaint = gfxgo.PatternPaint(gfxgo.PatternSpec{
			Surface: surf,
			Bounds:  gfxgo.RectXYWH(0, 0, float64(b.Dx()), float64(b.Dy())),
			XStep:   float64(b.Dx()),
			YStep:   float64(b.Dy()),
			Matrix:  gfxgo.Translate(ox, oy).Mul(gfxgo.Scale(0.75*sx, 0.75*sy)),
			Filter:  gfxgo.FilterBilinear,
		})
	} else if hasCrop {
		var cp gfxgo.PathBuilder
		cp.AddRect(visRect)
		clipPath = cp.Build()
	}
	drawBody := func(r *gfxgo.Recorder) {
		r.Save()
		r.Concat(matPt)
		if isTile {
			r.Fill(tilePath, gfxgo.FillNonZero, tilePaint)
		} else {
			if hasCrop {
				r.PushClip(clipPath, gfxgo.FillNonZero)
			}
			r.DrawImage(surf, fullRect, gfxgo.FilterBilinear, 1.0)
			if hasCrop {
				r.PopClip()
			}
		}
		r.Restore()
	}
	useOp := opacity > 0 && opacity < 1-1e-4
	if useOp {
		op := float32(opacity)
		rec.PushLayer(gfxgo.LayerSpec{Opacity: &op, Isolated: true})
	}
	ooxRecordWithEffects(rec, eff, worldBounds, matPt, filterScale, includeBody, drawBody)
	if useOp {
		rec.PopLayer()
	}
	return nil
}

// buildSceneTextGFXPlan 预构建SceneText离屏特效所需的字形矢量轮廓、彩色层、位图表面与世界包围盒
// 入参: ctx 取消上下文, t 场景文本, planned 预计算字形切片, matPt 局部到页面pt矩阵
// 返回: ooxTextGFXPlan 可重复录制的字形绘制计划
func (s *ooxImportSession) buildSceneTextGFXPlan(ctx context.Context, t *ooxgo.SceneText, planned []ooxPlannedGlyph, matPt gfxgo.Matrix) ooxTextGFXPlan {
	plan := ooxTextGFXPlan{matPt: matPt, stroke: t.Stroke}
	if t == nil || len(planned) == 0 {
		return plan
	}
	sizePt := t.FontSize
	if !finite(sizePt) || sizePt <= 0 {
		sizePt = 11.0
	}
	plan.emboss = t.Emboss
	plan.imprint = t.Imprint
	plan.fontSize = sizePt
	scaleX := t.CharScaleX
	if !finite(scaleX) || scaleX <= 0 {
		scaleX = 1.0
	}
	var monoPB gfxgo.PathBuilder
	for _, pg := range planned {
		if pg.hasColor || pg.hasBitmap {
			continue
		}
		if outline, ok := pg.glyph.GlyphOutline(); ok && !outline.Empty() {
			plan.monoPaths = append(plan.monoPaths, outline.Transform(pg.colorMat))
			continue
		}
		family := t.FontFamily
		wVal := t.Weight
		var fontData []byte
		var fontIndex int
		if pg.glyph.Font != nil {
			if pg.glyph.Font.Family != "" {
				family = pg.glyph.Font.Family
			}
			if pg.glyph.Font.Weight != 0 {
				wVal = pg.glyph.Font.Weight
			}
			fontData = pg.glyph.Font.Data
			fontIndex = pg.glyph.Font.Index
		}
		if font, err := s.registerFont(fontData, fontIndex, family, wVal, t.Bold || pg.glyph.Bold, t.Italic || pg.glyph.Italic); err == nil && font != nil && font.metrics != nil {
			if outliner, ok := font.metrics.(FontOutlines); ok {
				gid := pg.gid
				if gid == 0 && pg.glyph.Rune != 0 {
					gid = font.metrics.GlyphIndex(pg.glyph.Rune)
				}
				if gid != 0 {
					if gp, oErr := outliner.GlyphOutline(gid, sizePt); oErr == nil && len(gp) > 0 {
						if gPath, _, valid := ooxGeometryPathToGFX(gp); valid && !gPath.Empty() {
							gm := gfxgo.Translate(pg.posPt.X, pg.posPt.Y)
							if pg.charDir == 90 {
								gm = gm.Mul(gfxgo.Rotate(math.Pi * 0.5))
							}
							if math.Abs(scaleX-1.0) > 1e-4 {
								gm = gm.Mul(gfxgo.Scale(scaleX, 1.0))
							}
							if (t.Italic || pg.glyph.Italic) && !pg.fontIsItalic {
								gm = gm.Mul(gfxgo.Affine(1, 0, -0.22, 1, 0, 0))
							}
							plan.monoPaths = append(plan.monoPaths, gPath.Transform(gm))
							continue
						}
					}
				}
			}
		}
		if !unicode.IsSpace(pg.glyph.Rune) && pg.glyph.Rune != 0 {
			w := max(pg.advPt, sizePt*0.55)
			h := sizePt * 0.8
			monoPB.AddRect(gfxgo.RectXYWH(pg.posPt.X, pg.posPt.Y-h*0.85, w*0.85, h))
		}
	}
	if fallbackPath := monoPB.Build(); !fallbackPath.Empty() {
		plan.monoPaths = append(plan.monoPaths, fallbackPath)
	}
	if t.Fill != nil && t.Fill.Kind != ooxgo.ScenePaintNone {
		plan.fillPaint, plan.hasFill = ooxScenePaintToGFX(ctx, *t.Fill, 1.0)
	} else {
		plan.fillPaint, plan.hasFill = ooxScenePaintToGFX(ctx, ooxgo.SolidScenePaint(t.Color), 1.0)
	}
	if t.Stroke != nil && t.Stroke.Paint.Kind != ooxgo.ScenePaintNone && t.Stroke.Width > 0 {
		plan.strokePaint, plan.hasStroke = ooxScenePaintToGFX(ctx, t.Stroke.Paint, 1.0)
	}
	for _, mp := range plan.monoPaths {
		plan.worldBounds = plan.worldBounds.Union(mp.Transform(matPt).Bounds())
	}
	for _, pg := range planned {
		if pg.hasColor && pg.glyph.Extra != nil {
			for _, cl := range pg.glyph.Extra.ColorLayers {
				if cl.Outline.Empty() {
					continue
				}
				lp := cl.Outline.Transform(pg.colorMat)
				plan.worldBounds = plan.worldBounds.Union(lp.Transform(matPt).Bounds())
				var lPaint gfxgo.Paint
				var lOK bool
				if cl.Paint != nil && cl.Paint.Kind != ooxgo.ScenePaintNone {
					tp := ooxTransformGlyphPaint(cl.Paint, cl.StopUseForeground, t.Color, pg.colorMat)
					lPaint, lOK = ooxScenePaintToGFX(ctx, tp, 1.0)
				} else if cl.UseForeground {
					lPaint, lOK = plan.fillPaint, plan.hasFill
				} else {
					lPaint, lOK = ooxScenePaintToGFX(ctx, ooxgo.SolidScenePaint(cl.Color), 1.0)
				}
				if lOK {
					plan.colorLayers = append(plan.colorLayers, ooxTextGFXColorLayer{path: lp, paint: lPaint})
				}
			}
		} else if pg.hasBitmap && !pg.bmpRect.Empty() && pg.glyph.Extra != nil {
			plan.worldBounds = plan.worldBounds.Union(pg.bmpRect.Transform(matPt))
			if len(pg.glyph.Extra.BitmapData) > 0 {
				if dec, _, err := baseimage.DecodePixelsContext(ctx, pg.glyph.Extra.BitmapData); err == nil && dec != nil {
					if surf, sErr := gfxgo.SurfaceFromImage(dec, gfxgo.SRGB()); sErr == nil && surf != nil {
						plan.bitmaps = append(plan.bitmaps, ooxTextGFXBitmap{surf: surf, rect: pg.bmpRect})
					}
				}
			}
		}
	}
	if plan.worldBounds.Empty() && t.Width > 0 && t.Height > 0 {
		plan.worldBounds = gfxgo.RectXYWH(t.X, t.Y, t.Width, t.Height).Transform(matPt)
	}
	return plan
}

// emitGroupOffscreen 将含组级半透明或组级特效的多对象合成组离屏隔离渲染为精准透明OFD图像
// 入参: ctx 取消上下文, elems 组内子元素切片, grp 合成组定义, parentState 外层状态, clips 外层裁剪栈
// 返回: []GraphicObject 生成图元列表, []ooxPendingLink 组内链接列表, error 渲染错误
func (s *ooxImportSession) emitGroupOffscreen(ctx context.Context, elems []ooxgo.SceneElement, grp *ooxgo.SceneGroup, parentState ooxGroupFrame, clips []ooxClipEntry) ([]GraphicObject, []ooxPendingLink, error) {
	if grp == nil || len(elems) == 0 {
		return nil, nil, nil
	}
	grpMat := ooxCombineMatrix(parentState.matrix, grp.Matrix)
	grpOp := parentState.opacity * ooxClampOpacity(grp.Opacity)
	if grpOp <= 1e-6 {
		return nil, nil, nil
	}
	grpEff := grp.Effects
	if grpEff == nil {
		grpEff = parentState.effects
	}
	var links []ooxPendingLink
	var unionBounds gfxgo.Rect
	var textPlans map[int]ooxTextGFXPlan
	matStack := []gfxgo.Matrix{grpMat}
	for idx, el := range elems {
		curMat := matStack[len(matStack)-1]
		switch el.Kind {
		case ooxgo.SceneElementGroupPush:
			nextMat := curMat
			if el.Group != nil {
				nextMat = ooxCombineMatrix(curMat, el.Group.Matrix)
			}
			matStack = append(matStack, nextMat)
		case ooxgo.SceneElementGroupPop:
			if len(matStack) > 1 {
				matStack = matStack[:len(matStack)-1]
			}
		case ooxgo.SceneElementPath:
			if el.Path != nil && !el.Path.Path.Empty() {
				mp := ooxCombineMatrix(curMat, el.Path.Matrix)
				b := el.Path.Path.Transform(mp).Bounds()
				if el.Path.Stroke != nil && el.Path.Stroke.Width > 0 {
					a := mp.AffineParams()
					pad := el.Path.Stroke.Width * max(0.5*(math.Hypot(a[0], a[1])+math.Hypot(a[2], a[3])), 1.0) * 2.0
					b = gfxgo.Rect{Min: gfxgo.Pt(b.Min.X-pad, b.Min.Y-pad), Max: gfxgo.Pt(b.Max.X+pad, b.Max.Y+pad)}
				}
				unionBounds = unionBounds.Union(ooxEstimateEffectBoundsPt(b, el.Path.Effects, mp))
			}
		case ooxgo.SceneElementImage:
			if el.Image != nil && !el.Image.Bounds.Empty() {
				mp := ooxCombineMatrix(curMat, el.Image.Matrix)
				if el.Image.Scene3D != nil || el.Image.Shape3D != nil {
					unionBounds = unionBounds.Union(ooxImage3DBoundsPt(el.Image, mp, el.Image.Effects))
				} else {
					unionBounds = unionBounds.Union(ooxEstimateEffectBoundsPt(el.Image.Bounds.Transform(mp), el.Image.Effects, mp))
				}
			}
		case ooxgo.SceneElementText:
			if el.Text != nil && (el.Text.Text != "" || len(el.Text.Glyphs) > 0) {
				planned, _, textLocalMat, _, _, _, _, _, _, _, _ := s.planSceneTextGlyphs(el.Text)
				mp := ooxCombineMatrix(curMat, textLocalMat)
				plan := s.buildSceneTextGFXPlan(ctx, el.Text, planned, mp)
				if textPlans == nil {
					textPlans = make(map[int]ooxTextGFXPlan)
				}
				textPlans[idx] = plan
				unionBounds = unionBounds.Union(ooxEstimateEffectBoundsPt(plan.worldBounds, el.Text.Effects, mp))
				if uri := strings.TrimSpace(el.Text.LinkURI); uri != "" && !plan.worldBounds.Empty() {
					mmBox := ooxRectToBox(plan.worldBounds.Transform(gfxgo.Scale(ooxMMPerPt, ooxMMPerPt)))
					if pl, okLink := s.resolvePendingLink(mmBox, uri, -1, 0); okLink {
						links = append(links, pl)
					}
				}
			}
		}
	}
	if unionBounds.Empty() {
		return nil, links, nil
	}
	renderBounds := ooxEstimateEffectBoundsPt(unionBounds, grpEff, grpMat)
	var recErr error
	objs, err := s.renderOffscreenToImageObject(ctx, renderBounds, grpOp, clips, func(rec *gfxgo.Recorder, filterScale float64) {
		drawGroup := func(r *gfxgo.Recorder) {
			gStack := []ooxGroupFrame{{matrix: grpMat, opacity: 1.0}}
			var layerDepth []bool
			var cDepth []int
			for idx, el := range elems {
				if recErr != nil {
					break
				}
				cur := gStack[len(gStack)-1]
				switch el.Kind {
				case ooxgo.SceneElementGroupPush:
					next := cur
					subBlend := el.BlendMode
					pushedLayer := false
					if el.Group != nil {
						next.matrix = ooxCombineMatrix(cur.matrix, el.Group.Matrix)
						next.opacity = cur.opacity * ooxClampOpacity(el.Group.Opacity)
						next.effects = el.Group.Effects
						if ooxIsNonNormalBlend(el.Group.BlendMode) {
							subBlend = el.Group.BlendMode
						}
					}
					if ooxIsNonNormalBlend(subBlend) {
						r.PushLayer(gfxgo.LayerSpec{Blend: subBlend, Isolated: true})
						pushedLayer = true
					}
					gStack = append(gStack, next)
					layerDepth = append(layerDepth, pushedLayer)
				case ooxgo.SceneElementGroupPop:
					if len(layerDepth) > 0 {
						if layerDepth[len(layerDepth)-1] {
							r.PopLayer()
						}
						layerDepth = layerDepth[:len(layerDepth)-1]
					}
					if len(gStack) > 1 {
						gStack = gStack[:len(gStack)-1]
					}
				case ooxgo.SceneElementClipPush:
					pushed := 0
					if el.Clip != nil && !el.Clip.Path.Empty() {
						cm := ooxCombineMatrix(cur.matrix, el.Clip.Matrix)
						r.PushClip(el.Clip.Path.Transform(cm), el.Clip.Rule)
						pushed = 1
					}
					cDepth = append(cDepth, pushed)
				case ooxgo.SceneElementClipPop:
					if len(cDepth) > 0 {
						p := cDepth[len(cDepth)-1]
						cDepth = cDepth[:len(cDepth)-1]
						if p > 0 {
							r.PopClip()
						}
					}
				case ooxgo.SceneElementPath:
					if el.Path != nil {
						mp := ooxCombineMatrix(cur.matrix, el.Path.Matrix)
						op := cur.opacity * ooxClampOpacity(el.Path.Opacity)
						eff := el.Path.Effects
						if eff == nil {
							eff = cur.effects
						}
						useBlend := ooxIsNonNormalBlend(el.BlendMode)
						if useBlend {
							r.PushLayer(gfxgo.LayerSpec{Blend: el.BlendMode})
						}
						s.recordScenePathToGFX(ctx, r, el.Path, mp, op, filterScale, eff, true)
						if useBlend {
							r.PopLayer()
						}
					}
				case ooxgo.SceneElementImage:
					if el.Image != nil {
						mp := ooxCombineMatrix(cur.matrix, el.Image.Matrix)
						op := cur.opacity * ooxClampOpacity(el.Image.Opacity)
						eff := el.Image.Effects
						if eff == nil {
							eff = cur.effects
						}
						useBlend := ooxIsNonNormalBlend(el.BlendMode)
						if useBlend {
							r.PushLayer(gfxgo.LayerSpec{Blend: el.BlendMode})
						}
						if errImg := s.recordSceneImageToGFX(ctx, r, el.Image, mp, op, filterScale, eff, true); errImg != nil {
							if xpsContextError(ctx, errImg) || s.options.Strict {
								recErr = errImg
							} else {
								s.report.Warnings = append(s.report.Warnings, Diagnostic{Element: "Image", Message: errImg.Error()})
							}
						}
						if useBlend {
							r.PopLayer()
						}
					}
				case ooxgo.SceneElementText:
					if el.Text != nil {
						if plan, ok := textPlans[idx]; ok {
							eff := el.Text.Effects
							if eff == nil {
								eff = cur.effects
							}
							useBlend := ooxIsNonNormalBlend(el.BlendMode)
							if useBlend {
								r.PushLayer(gfxgo.LayerSpec{Blend: el.BlendMode})
							}
							ooxRecordSceneTextPlanToGFX(r, &plan, cur.opacity, filterScale, eff, true)
							if useBlend {
								r.PopLayer()
							}
						}
					}
				}
			}
			for len(layerDepth) > 0 {
				if layerDepth[len(layerDepth)-1] {
					r.PopLayer()
				}
				layerDepth = layerDepth[:len(layerDepth)-1]
			}
			for _, p := range cDepth {
				if p > 0 {
					r.PopClip()
				}
			}
		}
		ooxRecordWithEffects(rec, grpEff, unionBounds, grpMat, filterScale, true, drawGroup)
	})
	if recErr != nil {
		return nil, nil, recErr
	}
	return objs, links, err
}

// emitSceneElements 递归遍历SceneElement显示列表并输出OFD图元、表格归属索引与链接热区
// 入参: ctx 取消上下文, elems 场景元素列表, initState 初始状态, initClips 初始裁剪栈, tables 本页语义表格列表
// 返回: []GraphicObject 图元列表, []int 各图元所属表格索引（-1表示无归属）, []ooxPendingLink 链接热区, error 转换错误
func (s *ooxImportSession) emitSceneElements(ctx context.Context, elems []ooxgo.SceneElement, initState ooxGroupFrame, initClips []ooxClipEntry, tables []ooxgo.SceneTable) ([]GraphicObject, []int, []ooxPendingLink, error) {
	objects := make([]GraphicObject, 0, len(elems))
	objTables := make([]int, 0, len(elems))
	var pendingLinks []ooxPendingLink
	groupStack := []ooxGroupFrame{initState}
	clipStack := append([]ooxClipEntry(nil), initClips...)
	var clipDepth []int
	toMM := gfxgo.Scale(ooxMMPerPt, ooxMMPerPt)
	tableByID := make(map[string]int, len(tables))
	tableMM := make([]gfxgo.Rect, len(tables))
	for i, st := range tables {
		if st.ID != "" {
			tableByID[st.ID] = i
		}
		tableMM[i] = gfxgo.Rect{
			Min: gfxgo.Pt(st.Bounds.Min.X*ooxMMPerPt, st.Bounds.Min.Y*ooxMMPerPt),
			Max: gfxgo.Pt(st.Bounds.Max.X*ooxMMPerPt, st.Bounds.Max.Y*ooxMMPerPt),
		}
	}
	matchTable := func(tid string, obj GraphicObject) int {
		if len(tables) == 0 {
			return -1
		}
		if tid != "" {
			if idx, ok := tableByID[tid]; ok {
				return idx
			}
		}
		var bStr string
		switch obj.Type {
		case "PathObject":
			if obj.PathObject != nil {
				bStr = obj.PathObject.Boundary
			}
		case "TextObject":
			if obj.TextObject != nil {
				bStr = obj.TextObject.Boundary
			}
		case "ImageObject":
			if obj.ImageObject != nil {
				bStr = obj.ImageObject.Boundary
			}
		}
		if bStr == "" {
			return -1
		}
		b, okBox := ooxParseBoxFast(bStr)
		if !okBox {
			return -1
		}
		ob := gfxgo.RectXYWH(b.X, b.Y, b.W, b.H)
		tol := 2.0
		if obj.Type == "PathObject" && obj.PathObject != nil && obj.PathObject.LineWidth > 0 {
			tol = max(tol, obj.PathObject.LineWidth*5.0)
		}
		for i, tb := range tableMM {
			if ob.Width() > tb.Width()+tol*2.5 || ob.Height() > tb.Height()+tol*2.5 {
				continue
			}
			if ooxRectContainsRect(tb, ob, tol) {
				return i
			}
		}
		return -1
	}
	compositeBlendRegion := func(endIdx int, targetBoundsPt gfxgo.Rect, curClips []ooxClipEntry) ([]GraphicObject, error) {
		if targetBoundsPt.Empty() {
			return nil, nil
		}
		prefix := ooxCloseScenePrefix(elems, endIdx)
		if len(prefix) == 0 {
			return nil, nil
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
			toPt := gfxgo.Scale(ooxPtPerMM, ooxPtPerMM)
			wrapped := make([]ooxgo.SceneElement, 0, len(prefix)+len(initClips)*2)
			pushed := 0
			for _, ic := range initClips {
				if ic.path.Empty() {
					continue
				}
				rule := gfxgo.FillNonZero
				if ic.evenOdd {
					rule = gfxgo.FillEvenOdd
				}
				wrapped = append(wrapped, ooxgo.SceneElement{
					Kind: ooxgo.SceneElementClipPush,
					Clip: &ooxgo.SceneClip{
						Path: ic.path.Transform(toPt),
						Rule: rule,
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
		var bgPtr *gfxgo.Color
		if s.curSceneBg.A > 1e-6 {
			bg := s.curSceneBg
			bgPtr = &bg
		}
		return s.renderSubSceneToImageObject(ctx, targetBoundsPt, 1.0, curClips, bgPtr, prefix)
	}
	collectSubTextLinks := func(sub []ooxgo.SceneElement, baseMat gfxgo.Matrix) {
		mStack := []gfxgo.Matrix{baseMat}
		for _, sel := range sub {
			cm := mStack[len(mStack)-1]
			switch sel.Kind {
			case ooxgo.SceneElementGroupPush:
				nm := cm
				if sel.Group != nil {
					nm = ooxCombineMatrix(cm, sel.Group.Matrix)
				}
				mStack = append(mStack, nm)
			case ooxgo.SceneElementGroupPop:
				if len(mStack) > 1 {
					mStack = mStack[:len(mStack)-1]
				}
			case ooxgo.SceneElementText:
				if sel.Text != nil {
					if uri := strings.TrimSpace(sel.Text.LinkURI); uri != "" {
						tb := ooxDirectTextBoundsPt(sel.Text, ooxCombineMatrix(cm, sel.Text.Matrix))
						if !tb.Empty() {
							if pl, okL := s.resolvePendingLink(ooxRectToBox(tb.Transform(toMM)), uri, -1, 0); okL {
								pendingLinks = append(pendingLinks, pl)
							}
						}
					}
				}
			}
		}
	}
	for i := 0; i < len(elems); i++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		el := elems[i]
		cur := groupStack[len(groupStack)-1]
		switch el.Kind {
		case ooxgo.SceneElementGroupPush:
			grpBlend := el.BlendMode
			if el.Group != nil && ooxIsNonNormalBlend(el.Group.BlendMode) {
				grpBlend = el.Group.BlendMode
			}
			hasGroupBlend := ooxIsNonNormalBlend(grpBlend)
			hasGroupOp := el.Group != nil && el.Group.Opacity > 0 && el.Group.Opacity < 1-1e-4
			hasGroupEff := el.Group != nil && ooxHasActiveEffects(el.Group.Effects)
			if hasGroupBlend {
				if popIdx := ooxFindMatchingGroupPop(elems, i); popIdx > i+1 {
					sub := elems[i+1 : popIdx]
					grpMat := cur.matrix
					var grpEff *ooxgo.SceneEffects
					if el.Group != nil {
						grpMat = ooxCombineMatrix(cur.matrix, el.Group.Matrix)
						grpEff = el.Group.Effects
					}
					if grpEff == nil {
						grpEff = cur.effects
					}
					ub := ooxDirectEstimateSubBoundsPt(sub, grpMat)
					if !ub.Empty() {
						rb := ooxEstimateEffectBoundsPt(ub, grpEff, grpMat)
						gObjs, gErr := compositeBlendRegion(popIdx, rb, clipStack)
						if gErr != nil {
							return nil, nil, nil, gErr
						}
						for _, o := range gObjs {
							objects = append(objects, o)
							objTables = append(objTables, matchTable("", o))
						}
						collectSubTextLinks(sub, grpMat)
						i = popIdx
						continue
					}
				}
			}
			if el.Group != nil {
				if hasGroupOp || hasGroupEff {
					if popIdx := ooxFindMatchingGroupPop(elems, i); popIdx > i+1 {
						sub := elems[i+1 : popIdx]
						visCount, singleText := ooxAnalyzeGroupContents(sub)
						needOffscreen := (hasGroupOp && visCount > 1) || (hasGroupEff && visCount > 0 && (!singleText || ooxHasBodyFilterEffects(el.Group.Effects)))
						if needOffscreen {
							gObjs, gLinks, gErr := s.emitGroupOffscreen(ctx, sub, el.Group, cur, clipStack)
							if gErr != nil {
								return nil, nil, nil, gErr
							}
							for _, o := range gObjs {
								objects = append(objects, o)
								objTables = append(objTables, matchTable("", o))
							}
							pendingLinks = append(pendingLinks, gLinks...)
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
				clipMat := toMM.Mul(ooxCombineMatrix(cur.matrix, el.Clip.Matrix))
				clipStack = append(clipStack, ooxClipEntry{
					path:    el.Clip.Path.Transform(clipMat),
					evenOdd: el.Clip.Rule == gfxgo.FillEvenOdd,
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
			if ooxIsNonNormalBlend(el.BlendMode) && el.Path != nil && !el.Path.Path.Empty() {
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
				pObjs, pErr := compositeBlendRegion(i, rb, clipStack)
				if pErr != nil {
					return nil, nil, nil, pErr
				}
				for _, o := range pObjs {
					objects = append(objects, o)
					objTables = append(objTables, matchTable("", o))
				}
				continue
			}
			pObjs, pErr := s.emitScenePath(ctx, el.Path, cur, clipStack)
			if pErr != nil {
				return nil, nil, nil, pErr
			}
			for _, o := range pObjs {
				objects = append(objects, o)
				objTables = append(objTables, matchTable("", o))
			}
		case ooxgo.SceneElementText:
			if ooxIsNonNormalBlend(el.BlendMode) && el.Text != nil && (el.Text.Text != "" || len(el.Text.Glyphs) > 0) {
				mp := ooxCombineMatrix(cur.matrix, el.Text.Matrix)
				tb := ooxDirectTextBoundsPt(el.Text, mp)
				eff := el.Text.Effects
				if eff == nil {
					eff = cur.effects
				}
				rb := ooxEstimateEffectBoundsPt(tb, eff, mp)
				tObjs, tErr := compositeBlendRegion(i, rb, clipStack)
				if tErr != nil {
					return nil, nil, nil, tErr
				}
				tid := el.Text.TableID
				for _, o := range tObjs {
					objects = append(objects, o)
					objTables = append(objTables, matchTable(tid, o))
				}
				if uri := strings.TrimSpace(el.Text.LinkURI); uri != "" && !tb.Empty() {
					if pl, okL := s.resolvePendingLink(ooxRectToBox(tb.Transform(toMM)), uri, -1, 0); okL {
						pendingLinks = append(pendingLinks, pl)
					}
				}
				continue
			}
			textObjs, textLinks, tErr := s.emitSceneText(ctx, el.Text, cur, clipStack)
			if tErr != nil {
				return nil, nil, nil, tErr
			}
			tid := ""
			if el.Text != nil {
				tid = el.Text.TableID
			}
			for _, o := range textObjs {
				objects = append(objects, o)
				objTables = append(objTables, matchTable(tid, o))
			}
			pendingLinks = append(pendingLinks, textLinks...)
		case ooxgo.SceneElementImage:
			if ooxIsNonNormalBlend(el.BlendMode) && el.Image != nil && !el.Image.Bounds.Empty() {
				mp := ooxCombineMatrix(cur.matrix, el.Image.Matrix)
				eff := el.Image.Effects
				if eff == nil {
					eff = cur.effects
				}
				var rb gfxgo.Rect
				if el.Image.Scene3D != nil || el.Image.Shape3D != nil {
					rb = ooxImage3DBoundsPt(el.Image, mp, eff)
				} else {
					rb = ooxEstimateEffectBoundsPt(el.Image.Bounds.Transform(mp), eff, mp)
				}
				iObjs, iErr := compositeBlendRegion(i, rb, clipStack)
				if iErr != nil {
					return nil, nil, nil, iErr
				}
				for _, o := range iObjs {
					objects = append(objects, o)
					objTables = append(objTables, matchTable("", o))
				}
				continue
			}
			imgObjs, imgLinks, iErr := s.emitSceneImage(ctx, el.Image, cur, clipStack)
			if iErr != nil {
				return nil, nil, nil, iErr
			}
			for _, o := range imgObjs {
				objects = append(objects, o)
				objTables = append(objTables, matchTable("", o))
			}
			pendingLinks = append(pendingLinks, imgLinks...)
		}
	}
	return objects, objTables, pendingLinks, nil
}

// scenePaintToFillColor 将ScenePaint转换为OFD FillColor，支持平铺图像Pattern纹理填充与未扩描边原始边界
// 入参: ctx 取消上下文, paint 场景画刷, matMM 局部pt到页面mm矩阵, box 宿主毫米外接框, origWorldPt 未扩描边原始页面pt包围盒, opacity 累计不透明度
// 返回: *FillColor OFD填充颜色, error 注册错误
func (s *ooxImportSession) scenePaintToFillColor(ctx context.Context, paint ooxgo.ScenePaint, matMM gfxgo.Matrix, box Box, origWorldPt gfxgo.Rect, opacity float64) (*FillColor, error) {
	if paint.Kind != ooxgo.ScenePaintImage {
		return ooxPaintToFillColor(paint, matMM, box, origWorldPt, opacity), nil
	}
	ex := paint.Extra
	if ex == nil || len(ex.ImageData) == 0 {
		return nil, nil
	}
	resID, wPx, hPx, err := s.registerImageWithSize(ctx, ex.ImageData, ex.ImageFormat, ex.Bounds, ex.ImageEffects)
	if err != nil {
		if xpsContextError(ctx, err) || s.options.Strict {
			return nil, err
		}
		return nil, nil
	}
	if resID == "" {
		return nil, nil
	}
	return ooxBuildTileImagePattern(resID, wPx, hPx, ex.Bounds, matMM, box, ex.TileScaleX, ex.TileScaleY, ex.TileOffsetX, ex.TileOffsetY, ex.TileFlip, ex.TileAlign, opacity), nil
}

// emitPureHardShadow 在满足纯矢量硬阴影安全防护条件时以纯矢量路径输出外阴影，否则返回handled=false交由离屏特效管线处理
// 入参: ctx 取消上下文, p 场景路径, matPt 世界pt变换矩阵, effOp 累计不透明度, eff 视觉效果集合, hasFill 是否存在填充, hasStroke 是否存在描边, clips 当前裁剪栈, calcRawBounds 原始世界包围盒回调
// 返回: []GraphicObject 生成阴影图元, bool 是否已按矢量硬阴影处理, error 生成或取消错误
func (s *ooxImportSession) emitPureHardShadow(ctx context.Context, p *ooxgo.ScenePath, matPt gfxgo.Matrix, effOp float64, eff *ooxgo.SceneEffects, hasFill, hasStroke bool, clips []ooxClipEntry, calcRawBounds func() gfxgo.Rect) ([]GraphicObject, bool, error) {
	sh := eff.OuterShadow
	if sh == nil || sh.Blur > 1e-4 || sh.SkewX != 0 || sh.SkewY != 0 || strings.TrimSpace(sh.Preset) != "" || (eff.Glow != nil && eff.Glow.Radius > 0) || eff.Reflection != nil || len(eff.DAGOps) > 0 {
		return nil, false, nil
	}
	if hasFill && p.Fill.Kind == ooxgo.ScenePaintImage {
		return nil, false, nil
	}
	shClr := sh.Color
	if shClr.A <= 0 {
		shClr = gfxgo.Color{R: 0, G: 0, B: 0, A: 0.35}
	}
	if hasFill && hasStroke && shClr.A < 1-1e-4 {
		return nil, false, nil
	}
	rawWB := calcRawBounds()
	rad := sh.Direction * math.Pi / 180.0
	dx := sh.Distance * math.Cos(rad)
	dy := sh.Distance * math.Sin(rad)
	sx := sh.ScaleX
	if sx == 0 {
		sx = 1.0
	}
	sy := sh.ScaleY
	if sy == 0 {
		sy = 1.0
	}
	ax := 0.5 * (rawWB.Min.X + rawWB.Max.X)
	ay := 0.5 * (rawWB.Min.Y + rawWB.Max.Y)
	switch strings.ToLower(strings.TrimSpace(sh.Align)) {
	case "tl":
		ax, ay = rawWB.Min.X, rawWB.Min.Y
	case "t":
		ay = rawWB.Min.Y
	case "tr":
		ax, ay = rawWB.Max.X, rawWB.Min.Y
	case "l":
		ax = rawWB.Min.X
	case "r":
		ax = rawWB.Max.X
	case "bl":
		ax, ay = rawWB.Min.X, rawWB.Max.Y
	case "b":
		ay = rawWB.Max.Y
	case "br":
		ax, ay = rawWB.Max.X, rawWB.Max.Y
	}
	shMat := gfxgo.Translate(dx+ax, dy+ay).Mul(gfxgo.Scale(sx, sy)).Mul(gfxgo.Translate(-ax, -ay)).Mul(matPt)
	shPath := &ooxgo.ScenePath{
		Path:     p.Path,
		FillRule: p.FillRule,
		Matrix:   shMat,
		Opacity:  1.0,
	}
	if hasFill {
		shPath.Fill = ooxgo.SolidScenePaint(shClr)
	}
	if hasStroke {
		stCopy := *p.Stroke
		stCopy.Paint = ooxgo.SolidScenePaint(shClr)
		shPath.Stroke = &stCopy
	}
	shObjs, shErr := s.emitScenePath(ctx, shPath, ooxGroupFrame{matrix: gfxgo.Identity(), opacity: effOp}, clips)
	return shObjs, true, shErr
}

// emitScenePath 将ooxgo.ScenePath转换为OFD路径与图像对象，完整支持图案/图像填充、内描边裁剪、复合线型、线端箭头与高精度特效合成
// 入参: ctx 取消上下文, p 场景路径, state 累计状态, clips 当前裁剪栈
// 返回: []GraphicObject 生成图元列表, error 注册或取消错误
func (s *ooxImportSession) emitScenePath(ctx context.Context, p *ooxgo.ScenePath, state ooxGroupFrame, clips []ooxClipEntry) ([]GraphicObject, error) {
	if p == nil || p.Path.Empty() {
		return nil, nil
	}
	hasFill := p.Fill.Kind != ooxgo.ScenePaintNone
	hasStroke := p.Stroke != nil && p.Stroke.Paint.Kind != ooxgo.ScenePaintNone && p.Stroke.Width > 0
	if !hasFill && !hasStroke {
		return nil, nil
	}
	effOp := state.opacity * ooxClampOpacity(p.Opacity)
	if effOp <= 1e-6 {
		return nil, nil
	}
	matPt := ooxCombineMatrix(state.matrix, p.Matrix)
	eff := p.Effects
	if eff == nil {
		eff = state.effects
	}
	calcEffectBounds := func() (gfxgo.Rect, gfxgo.Rect) {
		rawWB := p.Path.Transform(matPt).Bounds()
		wb := rawWB
		if hasStroke {
			a := matPt.AffineParams()
			ptSc := max(0.5*(math.Hypot(a[0], a[1])+math.Hypot(a[2], a[3])), 1.0)
			pad := p.Stroke.Width * ptSc * min(max(p.Stroke.MiterLimit, 1.0), 10.0)
			wb = gfxgo.Rect{Min: gfxgo.Pt(wb.Min.X-pad, wb.Min.Y-pad), Max: gfxgo.Pt(wb.Max.X+pad, wb.Max.Y+pad)}
		}
		return rawWB, ooxEstimateEffectBoundsPt(wb, eff, matPt)
	}
	if ooxHasBodyFilterEffects(eff) {
		_, renderBounds := calcEffectBounds()
		return s.renderOffscreenToImageObject(ctx, renderBounds, effOp, clips, func(rec *gfxgo.Recorder, filterScale float64) {
			s.recordScenePathToGFX(ctx, rec, p, matPt, 1.0, filterScale, eff, true)
		})
	}
	var out []GraphicObject
	if ooxHasBackEffects(eff) {
		shObjs, handled, shErr := s.emitPureHardShadow(ctx, p, matPt, effOp, eff, hasFill, hasStroke, clips, func() gfxgo.Rect {
			rawWB, _ := calcEffectBounds()
			return rawWB
		})
		if shErr != nil {
			return nil, shErr
		}
		if handled {
			out = append(out, shObjs...)
		} else {
			_, renderBounds := calcEffectBounds()
			fxObjs, fxErr := s.renderOffscreenToImageObject(ctx, renderBounds, effOp, clips, func(rec *gfxgo.Recorder, filterScale float64) {
				s.recordScenePathToGFX(ctx, rec, p, matPt, 1.0, filterScale, eff, false)
			})
			if fxErr != nil {
				return nil, fxErr
			}
			out = append(out, fxObjs...)
		}
	}
	matMM := gfxgo.Scale(ooxMMPerPt, ooxMMPerPt).Mul(matPt)
	mmPath := p.Path.Transform(matMM)
	if mmPath.Empty() {
		return out, nil
	}
	params := matMM.AffineParams()
	strokeScale := 0.5 * (math.Hypot(params[0], params[1]) + math.Hypot(params[2], params[3]))
	if strokeScale <= 0 {
		strokeScale = ooxMMPerPt
	}
	mmBounds := mmPath.Bounds()
	worldBoundsPt := gfxgo.Rect{
		Min: gfxgo.Pt(mmBounds.Min.X*ooxPtPerMM, mmBounds.Min.Y*ooxPtPerMM),
		Max: gfxgo.Pt(mmBounds.Max.X*ooxPtPerMM, mmBounds.Max.Y*ooxPtPerMM),
	}
	fillPaint, fillMatMM, noRotFill := ooxResolveNoRotatePaint(p.Fill, matPt, worldBoundsPt)
	if hasFill && fillPaint.Kind == ooxgo.ScenePaintImage && fillPaint.Extra != nil && !fillPaint.Extra.Tile && len(fillPaint.Extra.ImageData) > 0 {
		ex := fillPaint.Extra
		imgBounds := ex.Bounds
		if imgBounds.Empty() {
			imgBounds = p.Path.Bounds()
		}
		if !imgBounds.Empty() {
			pathClip := ooxClipEntry{path: mmPath, evenOdd: p.FillRule == gfxgo.FillEvenOdd}
			subClips := make([]ooxClipEntry, len(clips)+1)
			copy(subClips, clips)
			subClips[len(clips)] = pathClip
			imgMat := p.Matrix
			imgState := state
			if noRotFill {
				imgMat = gfxgo.Identity()
				imgState = ooxGroupFrame{matrix: gfxgo.Identity(), opacity: state.opacity}
			}
			fillImg := &ooxgo.SceneImage{
				Data:         ex.ImageData,
				Format:       ex.ImageFormat,
				Bounds:       imgBounds,
				Crop:         ex.Crop,
				Matrix:       imgMat,
				Opacity:      p.Opacity,
				ImageEffects: ex.ImageEffects,
			}
			imgObjs, _, iErr := s.emitSceneImage(ctx, fillImg, imgState, subClips)
			if iErr != nil {
				return nil, iErr
			}
			out = append(out, imgObjs...)
			hasFill = false
		}
	}
	if !hasFill && !hasStroke {
		return out, nil
	}
	bounds := mmBounds
	lineWidthMM := 0.0
	alignIn := false
	var bands [][2]float64
	if hasStroke {
		lineWidthMM = p.Stroke.Width * strokeScale
		if p.Stroke.Extra != nil {
			alignIn = strings.EqualFold(strings.TrimSpace(p.Stroke.Extra.Align), "in") && ooxPathHasClosedSubpath(mmPath)
			bands = ooxCompoundBands(p.Stroke.Extra.Compound)
		}
		miter := max(p.Stroke.MiterLimit, 1.0)
		pad := lineWidthMM * min(miter, 10.0)
		if alignIn {
			pad *= 2.0
		}
		bounds.Min.X -= pad
		bounds.Min.Y -= pad
		bounds.Max.X += pad
		bounds.Max.Y += pad
	}
	box := ooxRectToBox(bounds)
	if !xpsBoxFinite(box) {
		return out, nil
	}
	var strokePaint ooxgo.ScenePaint
	strokeMatMM := matMM
	if hasStroke {
		strokePaint, strokeMatMM, _ = ooxResolveNoRotatePaint(p.Stroke.Paint, matPt, worldBoundsPt)
	}
	applyStrokeProps := func(po *PathObject, widthMM float64) {
		po.LineWidth = widthMM
		po.LineWidthSet = true
		po.Cap = ooxMapLineCap(p.Stroke.Cap)
		po.Join = ooxMapLineJoin(p.Stroke.Join)
		if p.Stroke.MiterLimit > 0 {
			po.MiterLimit = p.Stroke.MiterLimit
			po.MiterLimitSet = true
		}
		if p.Stroke.Extra != nil {
			ooxApplyDashPattern(po, p.Stroke.Extra.Dash, p.Stroke.Extra.DashOffset, strokeScale)
		}
	}
	emitFillOnly := func() error {
		if !hasFill {
			return nil
		}
		fillBox := ooxRectToBox(mmBounds)
		fc, bfErr := s.scenePaintToFillColor(ctx, fillPaint, fillMatMM, fillBox, worldBoundsPt, effOp)
		if bfErr != nil {
			return bfErr
		}
		if fc == nil {
			return nil
		}
		if abbr, ok := ooxPathToOFDAbbreviated(mmPath, fillBox.X, fillBox.Y); ok {
			if clipNode, emptyClip := ooxBuildClips(clips, nil, fillBox); !emptyClip {
				doF, doS := true, false
				po := &PathObject{
					Boundary:        formatCompactBox(fillBox),
					Fill:            &doF,
					Stroke:          &doS,
					FillColor:       fc,
					AbbreviatedData: abbr,
					Clips:           clipNode,
				}
				if p.FillRule == gfxgo.FillEvenOdd {
					po.Rule = "Even-Odd"
				}
				out = append(out, GraphicObject{Type: "PathObject", PathObject: po})
				s.report.PathObjects++
			}
		}
		return nil
	}
	var inClip *ooxClipEntry
	if alignIn {
		inClip = &ooxClipEntry{path: mmPath, evenOdd: p.FillRule == gfxgo.FillEvenOdd}
	}
	hasVisibleStroke := false
	if len(bands) > 0 {
		if err := emitFillOnly(); err != nil {
			return nil, err
		}
		for _, band := range bands {
			subPath := ooxOffsetPath(p.Path, band[0]*p.Stroke.Width).Transform(matMM)
			subW := max(band[1]*lineWidthMM, 0.05)
			sb := subPath.Bounds()
			pad := subW * 2.0
			sb.Min.X -= pad
			sb.Min.Y -= pad
			sb.Max.X += pad
			sb.Max.Y += pad
			sBox := ooxRectToBox(sb)
			if !xpsBoxFinite(sBox) {
				continue
			}
			abbr, ok := ooxPathToOFDAbbreviated(subPath, sBox.X, sBox.Y)
			if !ok {
				continue
			}
			clipNode, emptyClip := ooxBuildClips(clips, inClip, sBox)
			if emptyClip {
				continue
			}
			sc, sErr := s.scenePaintToFillColor(ctx, strokePaint, strokeMatMM, sBox, worldBoundsPt, effOp)
			if sErr != nil {
				return nil, sErr
			}
			if sc == nil {
				continue
			}
			hasVisibleStroke = true
			doF, doS := false, true
			po := &PathObject{
				Boundary:        formatCompactBox(sBox),
				Fill:            &doF,
				Stroke:          &doS,
				StrokeColor:     (*StrokeColor)(sc),
				AbbreviatedData: abbr,
				Clips:           clipNode,
			}
			applyStrokeProps(po, subW)
			out = append(out, GraphicObject{Type: "PathObject", PathObject: po})
			s.report.PathObjects++
		}
	} else {
		var strokeColor *StrokeColor
		if hasStroke {
			fc, sErr := s.scenePaintToFillColor(ctx, strokePaint, strokeMatMM, box, worldBoundsPt, effOp)
			if sErr != nil {
				return nil, sErr
			}
			if fc != nil {
				strokeColor = (*StrokeColor)(fc)
				hasVisibleStroke = true
			}
		}
		if alignIn && strokeColor != nil {
			if err := emitFillOnly(); err != nil {
				return nil, err
			}
			if abbr, ok := ooxPathToOFDAbbreviated(mmPath, box.X, box.Y); ok {
				if clipNode, emptyClip := ooxBuildClips(clips, inClip, box); !emptyClip {
					doF, doS := false, true
					po := &PathObject{
						Boundary:        formatCompactBox(box),
						Fill:            &doF,
						Stroke:          &doS,
						StrokeColor:     strokeColor,
						AbbreviatedData: abbr,
						Clips:           clipNode,
					}
					applyStrokeProps(po, lineWidthMM*2.0)
					out = append(out, GraphicObject{Type: "PathObject", PathObject: po})
					s.report.PathObjects++
				}
			}
		} else {
			var fillColor *FillColor
			if hasFill {
				var fErr error
				fillColor, fErr = s.scenePaintToFillColor(ctx, fillPaint, fillMatMM, box, worldBoundsPt, effOp)
				if fErr != nil {
					return nil, fErr
				}
			}
			if fillColor != nil || strokeColor != nil {
				if abbr, ok := ooxPathToOFDAbbreviated(mmPath, box.X, box.Y); ok {
					if clipNode, emptyClip := ooxBuildClips(clips, nil, box); !emptyClip {
						doFill := fillColor != nil
						doStroke := strokeColor != nil
						po := &PathObject{
							Boundary:        formatCompactBox(box),
							Fill:            &doFill,
							Stroke:          &doStroke,
							FillColor:       fillColor,
							StrokeColor:     strokeColor,
							AbbreviatedData: abbr,
							Clips:           clipNode,
						}
						if doFill && p.FillRule == gfxgo.FillEvenOdd {
							po.Rule = "Even-Odd"
						}
						if doStroke {
							applyStrokeProps(po, lineWidthMM)
						}
						out = append(out, GraphicObject{Type: "PathObject", PathObject: po})
						s.report.PathObjects++
					}
				}
			}
		}
	}
	if hasVisibleStroke && p.Stroke.Extra != nil && (p.Stroke.Extra.HeadEnd != nil || p.Stroke.Extra.TailEnd != nil) {
		if hTip, hDir, tTip, tDir, ok := ooxPathEndpoints(mmPath); ok {
			emitEnd := func(tip, dir gfxgo.Point, end *ooxgo.SceneLineEnd) {
				ap, openStroke := ooxBuildArrowHeadPath(tip, dir, end, lineWidthMM)
				if ap.Empty() {
					return
				}
				ab := ap.Bounds()
				if openStroke {
					ab.Min.X -= lineWidthMM
					ab.Min.Y -= lineWidthMM
					ab.Max.X += lineWidthMM
					ab.Max.Y += lineWidthMM
				}
				aBox := ooxRectToBox(ab)
				if !xpsBoxFinite(aBox) {
					return
				}
				abbr, valid := ooxPathToOFDAbbreviated(ap, aBox.X, aBox.Y)
				if !valid {
					return
				}
				clipNode, emptyClip := ooxBuildClips(clips, nil, aBox)
				if emptyClip {
					return
				}
				ac, _ := s.scenePaintToFillColor(ctx, strokePaint, strokeMatMM, aBox, worldBoundsPt, effOp)
				if ac == nil {
					return
				}
				doF, doS := !openStroke, openStroke
				po := &PathObject{
					Boundary:        formatCompactBox(aBox),
					Fill:            &doF,
					Stroke:          &doS,
					AbbreviatedData: abbr,
					Clips:           clipNode,
				}
				if doF {
					po.FillColor = ac
				} else {
					po.StrokeColor = (*StrokeColor)(ac)
					po.LineWidth = lineWidthMM
					po.LineWidthSet = true
					po.Cap = "Round"
					po.Join = "Round"
				}
				out = append(out, GraphicObject{Type: "PathObject", PathObject: po})
				s.report.PathObjects++
			}
			emitEnd(hTip, hDir, p.Stroke.Extra.HeadEnd)
			emitEnd(tTip, tDir, p.Stroke.Extra.TailEnd)
		}
	}
	return out, nil
}

// planSceneTextGlyphs 预计算SceneText字形的真实横竖排位置、组合附标跳过字距、字体摘要键、彩色合成斜体与装饰线槽位
// 入参: t 场景文本图元
// 返回: []ooxPlannedGlyph 预计算字形, []ooxVertSlot 竖排槽位, gfxgo.Matrix 文本局部矩阵, float64 行宽pt, float64 列顶pt, float64 列底pt, float64 基线Y, float64 上升部pt, float64 默认竖步进pt, bool 是否堆叠竖排, bool 是否含显式字形
func (s *ooxImportSession) planSceneTextGlyphs(t *ooxgo.SceneText) ([]ooxPlannedGlyph, []ooxVertSlot, gfxgo.Matrix, float64, float64, float64, float64, float64, float64, bool, bool) {
	sizePt := t.FontSize
	if !finite(sizePt) || sizePt <= 0 {
		sizePt = 11.0
	}
	ascPt := sizePt * 0.85
	baseY := t.Baseline
	if baseY == 0 {
		baseY = t.Y + ascPt
	}
	scaleX := t.CharScaleX
	if !finite(scaleX) || scaleX <= 0 {
		scaleX = 1.0
	}
	vMode := strings.ToLower(strings.TrimSpace(t.VerticalMode))
	if t.Vertical && vMode == "" {
		vMode = "eavert"
	}
	isStackVert := t.Vertical && !t.Kumimoji && (vMode == "eavert" || vMode == "wordartvert" || vMode == "mongolianvert")
	isRotVert := t.Vertical && !t.Kumimoji && (vMode == "vert" || vMode == "vert270")
	hasExplicitGlyphs := len(t.Glyphs) > 0
	srcGlyphs := t.Glyphs
	defaultVertStep := sizePt * 1.12
	if !hasExplicitGlyphs && t.Text != "" {
		runeCount := utf8.RuneCountInString(t.Text)
		if isStackVert && t.Height > 0 {
			defaultVertStep = max(t.Height/float64(runeCount), sizePt)
		}
		stepPt := sizePt * 0.55 * scaleX
		if !isStackVert && t.Width > 0 {
			stepPt = max(t.Width/float64(runeCount), sizePt*0.5*scaleX)
		}
		if cap(s.synthGlyphsBuf) < runeCount {
			s.synthGlyphsBuf = make([]ooxgo.SceneGlyph, runeCount)
		}
		srcGlyphs = s.synthGlyphsBuf[:runeCount]
		idx := 0
		for _, r := range t.Text {
			srcGlyphs[idx] = ooxgo.SceneGlyph{
				Rune:    r,
				X:       float64(idx) * stepPt / scaleX,
				Advance: stepPt / scaleX,
			}
			idx++
		}
	}
	hasExplicitVertX := false
	if isStackVert && hasExplicitGlyphs && len(srcGlyphs) > 1 {
		for i := 1; i < len(srcGlyphs); i++ {
			if srcGlyphs[i].X > 1e-4 {
				hasExplicitVertX = true
				break
			}
		}
	}
	type vertFontKey struct {
		tag    uint64
		family string
		weight int
		bold   bool
		italic bool
	}
	var lastVertFontKey vertFontKey
	var lastVertFont *ooxImportedFont
	hasLastVertFont := false
	resolveVertFont := func(g *ooxgo.SceneGlyph, fontTag uint64) *ooxImportedFont {
		if g.Font == nil || len(g.Font.Data) == 0 {
			return nil
		}
		family := t.FontFamily
		if g.Font.Family != "" {
			family = g.Font.Family
		}
		wVal := g.Font.Weight
		if wVal == 0 {
			wVal = t.Weight
		}
		key := vertFontKey{tag: fontTag, family: family, weight: wVal, bold: t.Bold || g.Bold, italic: t.Italic || g.Italic}
		if hasLastVertFont && key == lastVertFontKey {
			return lastVertFont
		}
		font, err := s.registerFont(g.Font.Data, g.Font.Index, family, wVal, key.bold, key.italic)
		if err != nil {
			font = nil
		}
		lastVertFontKey = key
		lastVertFont = font
		hasLastVertFont = true
		return font
	}
	resolveVertStep := func(g *ooxgo.SceneGlyph, gid uint16, fontTag uint64, adv float64, idx int, isRotLatin bool) float64 {
		if hasExplicitVertX && idx+1 < len(srcGlyphs) {
			if dx := (srcGlyphs[idx+1].X - g.X) * scaleX; dx > sizePt*0.2 {
				return dx
			}
		}
		if isRotLatin {
			return max(adv, sizePt*0.6)
		}
		if font := resolveVertFont(g, fontTag); font != nil && font.metrics != nil {
			if sf, ok := asSFNTFontMetrics(font.metrics); ok && sf.SFNT != nil && sf.SFNT.Tables["vmtx"] != nil {
				if gid == 0 && g.Rune != 0 {
					gid = font.metrics.GlyphIndex(g.Rune)
				}
				if gid != 0 {
					if vAdv := sf.SFNT.GlyphVerticalAdvance(gid); vAdv > 0 {
						if upem := font.metrics.UnitsPerEm(); upem > 0 {
							return float64(vAdv) * sizePt / float64(upem)
						}
					}
				}
			}
			if upem := float64(font.metrics.UnitsPerEm()); upem > 0 {
				mAsc, mDesc, mGap := font.metrics.VerticalMetrics()
				if lh := float64(mAsc+mDesc+mGap) / upem * sizePt; lh >= sizePt*1.02 && lh <= sizePt*1.45 {
					return lh
				}
			}
		}
		if g.Advance > sizePt*0.5 {
			return g.Advance
		}
		return defaultVertStep
	}
	if cap(s.plannedBuf) < len(srcGlyphs) {
		s.plannedBuf = make([]ooxPlannedGlyph, 0, len(srcGlyphs))
	}
	planned := s.plannedBuf[:0]
	var vertSlots []ooxVertSlot
	if isStackVert {
		if cap(s.vertSlotsBuf) < len(srcGlyphs) {
			s.vertSlotsBuf = make([]ooxVertSlot, 0, len(srcGlyphs))
		}
		vertSlots = s.vertSlotsBuf[:0]
	}
	measuredEnd := 0.0
	curY := baseY
	colTop := baseY - ascPt
	colBot := colTop
	spacingAcc := 0.0
	seenBase := false
	lastVertBaseY := curY
	lastVertSlotTop := colTop
	lastVertStep := defaultVertStep
	var lastFontPtr *byte
	lastFontSize := -1
	lastFontIdx := -1
	var lastFontTag uint64
	var lastFontIsItalic bool
	var lastOTMeta *ooxFontOTMeta
	for origIdx := range srcGlyphs {
		g := &srcGlyphs[origIdx]
		var fontTag uint64
		var fontIsItalic bool
		var otMeta *ooxFontOTMeta
		if g.Font != nil && len(g.Font.Data) > 0 {
			p := unsafe.SliceData(g.Font.Data)
			if p == lastFontPtr && len(g.Font.Data) == lastFontSize && g.Font.Index == lastFontIdx {
				fontTag = lastFontTag
				fontIsItalic = lastFontIsItalic
				otMeta = lastOTMeta
			} else {
				fontTag, _, fontIsItalic = s.resolveFontTag(g.Font.Data, g.Font.Index)
				otMeta = s.fontOTByTag[fontTag]
				lastFontPtr = p
				lastFontSize = len(g.Font.Data)
				lastFontIdx = g.Font.Index
				lastFontTag = fontTag
				lastFontIsItalic = fontIsItalic
				lastOTMeta = otMeta
			}
		}
		effGID := g.GID
		isMark := ooxFontIsMarkGlyph(otMeta, effGID, g.Rune)
		if !isMark {
			if seenBase {
				spacingAcc += t.CharSpacing
			}
			seenBase = true
		}
		gx := g.X*scaleX + spacingAcc
		effXOff := g.XOffset * scaleX
		adv := g.Advance * scaleX
		if !isMark {
			if endX := gx + adv; endX > measuredEnd {
				measuredEnd = endX
			}
		}
		hasColor := g.Extra != nil && len(g.Extra.ColorLayers) > 0
		hasBitmap := !hasColor && g.Extra != nil && len(g.Extra.BitmapData) > 0
		wantItalic := t.Italic || g.Italic
		skew := 0.0
		if wantItalic && !fontIsItalic {
			skew = 0.22 * sizePt
		}
		var pos gfxgo.Point
		var charDir int
		var colorMat gfxgo.Matrix
		var bmpRect gfxgo.Rect
		vertBaseY := curY
		if isStackVert {
			if isMark {
				pos = gfxgo.Pt(t.X+effXOff, lastVertBaseY-g.YOffset)
				colorMat = gfxgo.Affine(sizePt*scaleX, 0, skew, -sizePt, t.X+effXOff, lastVertBaseY-g.YOffset)
				bmpRect = gfxgo.RectXYWH(t.X+effXOff, lastVertSlotTop-g.YOffset, sizePt*scaleX, sizePt)
				vertBaseY = lastVertBaseY
			} else {
				if hasExplicitVertX {
					curY = baseY + g.X*scaleX + spacingAcc
				}
				vertBaseY = curY
				slotTop := curY - ascPt
				hasVertSubst := false
				if !hasColor && !hasBitmap && otMeta != nil {
					gid := effGID
					if gid == 0 && g.Rune != 0 {
						if font := resolveVertFont(g, fontTag); font != nil && font.metrics != nil {
							gid = font.metrics.GlyphIndex(g.Rune)
						}
					}
					if vertGID, okV := ooxFontVertGlyphForLang(otMeta, gid, t.Lang); okV && vertGID != 0 {
						effGID = vertGID
						hasVertSubst = true
					}
				}
				vpStyle := ooxVerticalPunctStyle(g.Rune)
				if hasVertSubst {
					vpStyle = ooxVertPunctNormal
				}
				isRotLatin := !hasVertSubst && vpStyle == ooxVertPunctNormal && !g.RotatedVertical && vMode == "eavert" && !hasColor && !hasBitmap && !ooxIsCJKRune(g.Rune)
				step := resolveVertStep(g, effGID, fontTag, adv, origIdx, isRotLatin)
				vertDeltaY := 0.0
				if !isRotLatin && otMeta != nil && otMeta.upem > 0 && effGID != 0 {
					if vorgY, okV := ooxFontVerticalOriginY(otMeta, effGID); okV {
						dy := (otMeta.upem*0.88 - vorgY) / otMeta.upem * sizePt
						vertDeltaY = min(max(dy, -sizePt*0.35), sizePt*0.35)
					} else if tsb, okT := ooxFontVerticalTSB(otMeta, effGID); okT && hasVertSubst {
						tsbPt := tsb / otMeta.upem * sizePt
						dy := min(max(tsbPt-sizePt*0.12, -sizePt*0.25), sizePt*0.25)
						vertDeltaY = dy
					}
				}
				var slotBot, slotCenter float64
				switch {
				case !hasVertSubst && (vpStyle == ooxVertPunctRotate90 || g.RotatedVertical):
					ocx, ocy := 0.5, 0.38
					if outline, okO := g.GlyphOutline(); okO && !outline.Empty() {
						oc := outline.Bounds().Center()
						ocx, ocy = oc.X, oc.Y
					}
					dstX := t.X + sizePt*scaleX*0.5 + effXOff
					dstY := slotTop + step*0.5 - g.YOffset
					pos = gfxgo.Pt(dstX-ocy*sizePt, dstY-ocx*sizePt*scaleX)
					charDir = 90
					colorMat = gfxgo.Translate(dstX, dstY).Mul(gfxgo.Rotate(math.Pi * 0.5)).Mul(gfxgo.Affine(sizePt*scaleX, 0, skew, -sizePt, 0, 0)).Mul(gfxgo.Translate(-ocx, -ocy))
					bmpRect = gfxgo.RectXYWH(t.X+effXOff, slotTop-g.YOffset, sizePt*scaleX, sizePt)
					slotBot = slotTop + step
					slotCenter = dstY
				case !hasVertSubst && vpStyle == ooxVertPunctTopRight:
					shiftX, shiftY := 0.52, 0.52
					if outline, okO := g.GlyphOutline(); okO && !outline.Empty() {
						oc := outline.Bounds().Center()
						shiftX = 0.76 - oc.X
						shiftY = 0.72 - oc.Y
					}
					pos = gfxgo.Pt(t.X+shiftX*sizePt*scaleX+effXOff, curY-shiftY*sizePt-g.YOffset)
					colorMat = gfxgo.Affine(sizePt*scaleX, 0, skew, -sizePt, t.X+effXOff, curY-g.YOffset).Mul(gfxgo.Translate(shiftX, shiftY))
					bmpRect = gfxgo.RectXYWH(t.X+effXOff, slotTop-g.YOffset, sizePt*scaleX, sizePt)
					slotBot = slotTop + step
					slotCenter = slotTop + step*0.5
				case isRotLatin:
					pos = gfxgo.Pt(t.X+sizePt*0.2+effXOff, curY-sizePt*0.75-g.YOffset)
					charDir = 90
					colorMat = gfxgo.Translate(t.X+sizePt*0.2+effXOff, curY-sizePt*0.75-g.YOffset).Mul(gfxgo.Rotate(math.Pi * 0.5)).Mul(gfxgo.Affine(sizePt*scaleX, 0, skew, -sizePt, 0, 0))
					slotBot = slotTop + step
					slotCenter = 0.5 * (slotTop + slotBot)
				default:
					pos = gfxgo.Pt(t.X+effXOff, curY+vertDeltaY-g.YOffset)
					colorMat = gfxgo.Affine(sizePt*scaleX, 0, skew, -sizePt, t.X+effXOff, curY+vertDeltaY-g.YOffset)
					bmpRect = gfxgo.RectXYWH(t.X+effXOff, slotTop-g.YOffset, sizePt*scaleX, sizePt)
					slotBot = slotTop + step
					slotCenter = slotTop + step*0.5
				}
				lastVertBaseY = curY
				lastVertSlotTop = slotTop
				lastVertStep = step
				if !hasExplicitVertX {
					curY += step + t.CharSpacing
				}
				if slotBot > colBot {
					colBot = slotBot
				}
				vertSlots = append(vertSlots, ooxVertSlot{r: g.Rune, topY: slotTop, botY: slotBot, centerY: slotCenter})
			}
		} else {
			pos = gfxgo.Pt(t.X+gx+effXOff, baseY-g.YOffset)
			colorMat = gfxgo.Affine(sizePt*scaleX, 0, skew, -sizePt, t.X+gx+effXOff, baseY-g.YOffset)
			if hasBitmap {
				bmpRect = gfxgo.RectXYWH(t.X+gx+effXOff, baseY-ascPt-g.YOffset, sizePt*scaleX, sizePt)
			}
		}
		if hasBitmap && g.Extra != nil && g.Extra.BitmapMetrics.HasMetrics && g.Extra.BitmapMetrics.PPEM > 0 {
			bm := g.Extra.BitmapMetrics
			pxScale := sizePt / float64(bm.PPEM)
			bw := bm.Width * pxScale * scaleX
			bh := bm.Height * pxScale
			originX := t.X + gx + effXOff
			originBaseY := baseY - g.YOffset
			if isStackVert {
				originX = t.X + effXOff
				originBaseY = vertBaseY - g.YOffset
			}
			if bm.IsOriginOnly {
				bmpRect = gfxgo.RectXYWH(originX+bm.OriginX*pxScale*scaleX, originBaseY-bm.OriginY*pxScale-bh, bw, bh)
			} else {
				bmpRect = gfxgo.RectXYWH(originX+bm.BearingX*pxScale*scaleX, originBaseY-bm.BearingY*pxScale, bw, bh)
			}
		}
		planned = append(planned, ooxPlannedGlyph{
			glyph:        g,
			posPt:        pos,
			advPt:        adv,
			colorMat:     colorMat,
			bmpRect:      bmpRect,
			fontTag:      fontTag,
			charDir:      charDir,
			gid:          effGID,
			fontIsItalic: fontIsItalic,
			hasColor:     hasColor,
			hasBitmap:    hasBitmap,
		})
	}
	s.plannedBuf = planned
	if isStackVert {
		s.vertSlotsBuf = vertSlots
	}
	lineW := t.Width
	if lineW <= 0 {
		lineW = measuredEnd
	}
	textLocalMat := t.Matrix
	if isRotVert {
		rw := lineW
		if rw <= 0 {
			rw = sizePt * float64(max(len(srcGlyphs), 1))
		}
		rh := t.Height
		if rh <= 0 {
			rh = sizePt * 1.2
		}
		var rotMat gfxgo.Matrix
		if vMode == "vert" {
			rotMat = gfxgo.Translate(t.X+rh, t.Y).Mul(gfxgo.Rotate(math.Pi * 0.5)).Mul(gfxgo.Translate(-t.X, -t.Y))
		} else {
			rotMat = gfxgo.Translate(t.X, t.Y+rw).Mul(gfxgo.Rotate(-math.Pi * 0.5)).Mul(gfxgo.Translate(-t.X, -t.Y))
		}
		textLocalMat = ooxCombineMatrix(textLocalMat, rotMat)
	}
	return planned, vertSlots, textLocalMat, lineW, colTop, colBot, baseY, ascPt, lastVertStep, isStackVert, hasExplicitGlyphs
}

// emitSceneText 将ooxgo.SceneText转换为原生可编辑OFD TextObject，支持真实字体度量边界、组合附标跳过字距、精准竖排与高精度特效合成
// 入参: ctx 取消上下文, t 场景文本, state 累计状态, clips 当前裁剪栈
// 返回: []GraphicObject 生成图元列表, []ooxPendingLink 链接热区列表, error 字体或图像注册错误
func (s *ooxImportSession) emitSceneText(ctx context.Context, t *ooxgo.SceneText, state ooxGroupFrame, clips []ooxClipEntry) ([]GraphicObject, []ooxPendingLink, error) {
	if t == nil || (t.Text == "" && len(t.Glyphs) == 0) {
		return nil, nil, nil
	}
	sizePt := t.FontSize
	if !finite(sizePt) || sizePt <= 0 {
		sizePt = 11.0
	}
	sizeMM := sizePt * ooxMMPerPt
	scaleX := t.CharScaleX
	if !finite(scaleX) || scaleX <= 0 {
		scaleX = 1.0
	}
	planned, vertSlots, textLocalMat, lineW, colTop, colBot, baseY, ascPt, vertStep, isStackVert, hasExplicitGlyphs := s.planSceneTextGlyphs(t)
	matPt := ooxCombineMatrix(state.matrix, textLocalMat)
	matMM := gfxgo.Scale(ooxMMPerPt, ooxMMPerPt).Mul(matPt)
	var objs []GraphicObject
	var links []ooxPendingLink
	if t.Background != nil && t.Background.A > 0 && t.Width > 0 && t.Height > 0 {
		var pb gfxgo.PathBuilder
		pb.AddRect(gfxgo.RectXYWH(t.X, t.Y, t.Width, t.Height))
		bgPath := &ooxgo.ScenePath{
			Path:     pb.Build(),
			Fill:     ooxgo.SolidScenePaint(*t.Background),
			FillRule: gfxgo.FillNonZero,
			Matrix:   textLocalMat,
			Opacity:  1.0,
		}
		bgObjs, bErr := s.emitScenePath(ctx, bgPath, state, clips)
		if bErr != nil {
			return nil, nil, bErr
		}
		objs = append(objs, bgObjs...)
	}
	eff := t.Effects
	if eff == nil {
		eff = state.effects
	}
	appendTextLink := func() {
		colW := sizePt * scaleX
		if isStackVert && colBot <= colTop {
			colBot = colTop + max(t.Height, sizePt)
		}
		colH := colBot - colTop
		if uri := strings.TrimSpace(t.LinkURI); uri != "" {
			var linkRect gfxgo.Rect
			if isStackVert {
				if colW > 0 && colH > 0 {
					linkRect = gfxgo.RectXYWH(t.X, colTop, colW, colH)
				}
			} else {
				h := t.Height
				if h <= 0 {
					h = sizePt * 1.2
				}
				if lineW > 0 && h > 0 {
					linkRect = gfxgo.RectXYWH(t.X, t.Y, lineW, h)
				}
			}
			if !linkRect.Empty() {
				if pl, okLink := s.resolvePendingLink(ooxRectToBox(linkRect.Transform(matMM)), uri, -1, 0); okLink {
					links = append(links, pl)
				}
			}
		}
	}
	if ooxHasBodyFilterEffects(eff) {
		plan := s.buildSceneTextGFXPlan(ctx, t, planned, matPt)
		renderBounds := ooxEstimateEffectBoundsPt(plan.worldBounds, eff, matPt)
		fxObjs, fxErr := s.renderOffscreenToImageObject(ctx, renderBounds, state.opacity, clips, func(rec *gfxgo.Recorder, filterScale float64) {
			ooxRecordSceneTextPlanToGFX(rec, &plan, 1.0, filterScale, eff, true)
		})
		if fxErr != nil {
			return nil, nil, fxErr
		}
		objs = append(objs, fxObjs...)
		appendTextLink()
		return objs, links, nil
	}
	if ooxHasBackEffects(eff) {
		plan := s.buildSceneTextGFXPlan(ctx, t, planned, matPt)
		renderBounds := ooxEstimateEffectBoundsPt(plan.worldBounds, eff, matPt)
		fxObjs, fxErr := s.renderOffscreenToImageObject(ctx, renderBounds, state.opacity, clips, func(rec *gfxgo.Recorder, filterScale float64) {
			ooxRecordSceneTextPlanToGFX(rec, &plan, 1.0, filterScale, eff, false)
		})
		if fxErr != nil {
			return nil, nil, fxErr
		}
		objs = append(objs, fxObjs...)
	}
	params := matPt.AffineParams()
	linMat := Matrix{a: params[0], b: params[1], c: params[2], d: params[3]}
	useCTM := math.Abs(linMat.a-1) > 1e-5 || math.Abs(linMat.b) > 1e-5 || math.Abs(linMat.c) > 1e-5 || math.Abs(linMat.d-1) > 1e-5
	invLin := IdentityMatrix()
	if useCTM {
		var invOK bool
		invLin, invOK = linMat.Invert()
		if !invOK {
			useCTM = false
			invLin = IdentityMatrix()
		}
	}
	strokeScale := 0.5 * (math.Hypot(params[0], params[1]) + math.Hypot(params[2], params[3])) * ooxMMPerPt
	if strokeScale <= 0 {
		strokeScale = ooxMMPerPt
	}
	emitColorGlyph := func(pg ooxPlannedGlyph) error {
		if pg.glyph.Extra == nil {
			return nil
		}
		glyphMM := matMM.Mul(pg.colorMat)
		for _, cl := range pg.glyph.Extra.ColorLayers {
			if cl.Outline.Empty() {
				continue
			}
			layerPath := cl.Outline.Transform(pg.colorMat)
			if layerPath.Empty() {
				continue
			}
			var layerFill ooxgo.ScenePaint
			layerOp := 1.0
			if cl.Paint != nil && cl.Paint.Kind != ooxgo.ScenePaintNone {
				layerFill = ooxTransformGlyphPaint(cl.Paint, cl.StopUseForeground, t.Color, pg.colorMat)
				if layerFill.Extra != nil && layerFill.Extra.Bounds.Empty() {
					layerFill.Extra.Bounds = layerPath.Bounds()
				}
			} else if cl.UseForeground {
				if t.Fill != nil && t.Fill.Kind != ooxgo.ScenePaintNone {
					layerFill = *t.Fill
				} else {
					layerFill = ooxgo.SolidScenePaint(t.Color)
				}
				if cl.Alpha > 0 && cl.Alpha < 1-1e-4 {
					layerOp = cl.Alpha
				}
			} else {
				layerFill = ooxgo.SolidScenePaint(cl.Color)
			}
			layerClips := clips
			if (cl.HasClipBox && !cl.ClipBox.Empty()) || !cl.ClipOutline.Empty() {
				layerClips = make([]ooxClipEntry, len(clips), len(clips)+2)
				copy(layerClips, clips)
				if cl.HasClipBox && !cl.ClipBox.Empty() {
					var cbPB gfxgo.PathBuilder
					cbPB.AddRect(cl.ClipBox)
					if cp := cbPB.Build().Transform(glyphMM); !cp.Empty() {
						layerClips = append(layerClips, ooxClipEntry{path: cp})
					}
				}
				if !cl.ClipOutline.Empty() {
					if cp := cl.ClipOutline.Transform(glyphMM); !cp.Empty() {
						layerClips = append(layerClips, ooxClipEntry{path: cp})
					}
				}
			}
			sp := &ooxgo.ScenePath{
				Path:     layerPath,
				Fill:     layerFill,
				FillRule: gfxgo.FillNonZero,
				Matrix:   textLocalMat,
				Opacity:  layerOp,
			}
			cObjs, cErr := s.emitScenePath(ctx, sp, ooxGroupFrame{matrix: state.matrix, opacity: state.opacity}, layerClips)
			if cErr != nil {
				return cErr
			}
			objs = append(objs, cObjs...)
		}
		return nil
	}
	emitBitmapGlyph := func(pg ooxPlannedGlyph) error {
		if pg.glyph.Extra == nil || len(pg.glyph.Extra.BitmapData) == 0 || pg.bmpRect.Empty() {
			return nil
		}
		imgObjs, _, iErr := s.emitSceneImage(ctx, &ooxgo.SceneImage{
			Data:    pg.glyph.Extra.BitmapData,
			Format:  pg.glyph.Extra.BitmapFormat,
			Bounds:  pg.bmpRect,
			Matrix:  textLocalMat,
			Opacity: 1.0,
		}, ooxGroupFrame{matrix: state.matrix, opacity: state.opacity}, clips)
		if iErr != nil {
			return iErr
		}
		objs = append(objs, imgObjs...)
		return nil
	}
	emitRun := func(items []ooxPlannedGlyph, isFullRun bool) error {
		if len(items) == 0 {
			return nil
		}
		first := items[0].glyph
		family := t.FontFamily
		wVal := t.Weight
		var fontData []byte
		var fontIndex int
		if first.Font != nil {
			if first.Font.Family != "" {
				family = first.Font.Family
			}
			if first.Font.Weight != 0 {
				wVal = first.Font.Weight
			}
			fontData = first.Font.Data
			fontIndex = first.Font.Index
		}
		bold := t.Bold || first.Bold || wVal >= 600
		italic := t.Italic || first.Italic
		font, err := s.registerFont(fontData, fontIndex, family, wVal, bold, italic)
		if err != nil {
			return err
		}
		ascMM := sizeMM * 0.92
		descMM := sizeMM * 0.30
		leftOverMM := 0.0
		rightOverMM := 0.0
		if font.metrics != nil {
			if upem := float64(font.metrics.UnitsPerEm()); upem > 0 {
				mAsc, mDesc, _ := font.metrics.VerticalMetrics()
				if mAsc > 0 {
					ascMM = max(ascMM, sizeMM*min(max(float64(mAsc)/upem, 0.75), 1.65))
				}
				if mDesc > 0 {
					descMM = max(descMM, sizeMM*min(max(float64(mDesc)/upem, 0.20), 0.70))
				}
				if sf, ok := asSFNTFontMetrics(font.metrics); ok && sf.SFNT != nil {
					if xMin, yMin, xMax, yMax, okB := sf.SFNT.FontBBox(); okB {
						if yMax > 0 {
							ascMM = max(ascMM, sizeMM*min(float64(yMax)/upem, 1.75))
						}
						if yMin < 0 {
							descMM = max(descMM, sizeMM*min(float64(-yMin)/upem, 0.75))
						}
						if xMin < 0 {
							leftOverMM = max(leftOverMM, sizeMM*min(float64(-xMin)/upem, 0.4)*scaleX)
						}
						if float64(xMax) > upem {
							rightOverMM = max(rightOverMM, sizeMM*min((float64(xMax)-upem)/upem, 0.4)*scaleX)
						}
					}
				}
			}
		}
		if t.Baseline > t.Y && t.Baseline > 0 {
			ascMM = max(ascMM, (t.Baseline-t.Y)*ooxMMPerPt)
		}
		if t.Height > 0 && t.Baseline > 0 && t.Y+t.Height > t.Baseline {
			descMM = max(descMM, (t.Y+t.Height-t.Baseline)*ooxMMPerPt)
		}
		if italic {
			rightOverMM = max(rightOverMM, sizeMM*0.24*scaleX)
			leftOverMM = max(leftOverMM, sizeMM*0.08*scaleX)
		}
		if bold {
			leftOverMM += sizeMM * 0.04
			rightOverMM += sizeMM * 0.06
		}
		sfMetrics, isSFNTMetrics := asSFNTFontMetrics(font.metrics)
		var glyphBoundsProvider FontGlyphBounds
		if !isSFNTMetrics {
			glyphBoundsProvider, _ = font.metrics.(FontGlyphBounds)
		}
		charDir := items[0].charDir
		numGlyphs := uint32(0)
		if font.metrics != nil {
			numGlyphs = uint32(font.metrics.NumGlyphs())
		}
		fastOneToOne := true
		for gi := range items {
			if items[gi].glyph.Rune == 0 {
				fastOneToOne = false
				break
			}
		}
		if fastOneToOne && isFullRun && hasExplicitGlyphs && t.Text != "" {
			idx := 0
			for _, r := range t.Text {
				if idx >= len(items) || items[idx].glyph.Rune != r {
					fastOneToOne = false
					break
				}
				idx++
			}
			if idx != len(items) {
				fastOneToOne = false
			}
		}
		if cap(s.runesBuf) < len(items) {
			s.runesBuf = make([]rune, 0, len(items))
		}
		runes := s.runesBuf[:0]
		var cgs []CGTransform
		if fastOneToOne {
			for k := range items {
				r := items[k].glyph.Rune
				runes = append(runes, r)
				if hasExplicitGlyphs && font.metrics != nil {
					gid := items[k].gid
					if gid != 0 && uint32(gid) < numGlyphs && font.metrics.GlyphIndex(r) != gid {
						cgs = append(cgs, CGTransform{
							CodePosition: k,
							CodeCount:    1,
							GlyphCount:   1,
							Glyphs:       strconv.FormatUint(uint64(gid), 10),
						})
					}
				}
			}
		} else {
			type cgCluster struct {
				codes []rune
				gids  []uint16
			}
			clusters := make([]cgCluster, 0, len(items))
			textRunes := []rune(t.Text)
			canAlignFull := isFullRun && hasExplicitGlyphs && len(textRunes) > 0
			ti := 0
			for gi := 0; gi < len(items); {
				r := items[gi].glyph.Rune
				gEnd := gi + 1
				for gEnd < len(items) && items[gEnd].glyph.Rune == 0 {
					gEnd++
				}
				clGids := make([]uint16, 0, gEnd-gi)
				for k := gi; k < gEnd; k++ {
					clGids = append(clGids, items[k].gid)
				}
				var clCodes []rune
				if canAlignFull && r != 0 && ti < len(textRunes) && textRunes[ti] == r {
					if gEnd == len(items) {
						clCodes = append(clCodes, textRunes[ti:]...)
						ti = len(textRunes)
					} else {
						nextR := items[gEnd].glyph.Rune
						nextTi := ti + 1
						if nextR != 0 {
							found := -1
							for k := ti + 1; k < len(textRunes) && k <= ti+6; k++ {
								if textRunes[k] == nextR {
									found = k
									break
								}
							}
							if found > ti {
								nextTi = found
							}
						}
						clCodes = append(clCodes, textRunes[ti:nextTi]...)
						ti = nextTi
					}
				} else if r != 0 {
					clCodes = []rune{r}
				} else {
					clCodes = []rune{' '}
				}
				clusters = append(clusters, cgCluster{codes: clCodes, gids: clGids})
				gi = gEnd
			}
			for _, cl := range clusters {
				codePos := len(runes)
				runes = append(runes, cl.codes...)
				m := len(cl.codes)
				n := len(cl.gids)
				if !hasExplicitGlyphs || font.metrics == nil {
					continue
				}
				needCG := m != 1 || n != 1
				if !needCG {
					gid := cl.gids[0]
					if gid != 0 && uint32(gid) < numGlyphs && font.metrics.GlyphIndex(cl.codes[0]) != gid {
						needCG = true
					}
				}
				if needCG {
					parts := make([]string, 0, n)
					allValid := true
					for idx, gid := range cl.gids {
						if gid == 0 && idx < len(cl.codes) {
							gid = font.metrics.GlyphIndex(cl.codes[idx])
						}
						if gid == 0 || (numGlyphs > 0 && uint32(gid) >= numGlyphs) {
							allValid = false
							break
						}
						parts = append(parts, strconv.FormatUint(uint64(gid), 10))
					}
					if allValid && len(parts) == n {
						cgs = append(cgs, CGTransform{
							CodePosition: codePos,
							CodeCount:    m,
							GlyphCount:   n,
							Glyphs:       strings.Join(parts, " "),
						})
					}
				}
			}
		}
		baseMinX, baseMinY := math.Inf(1), math.Inf(1)
		baseMaxX, baseMaxY := math.Inf(-1), math.Inf(-1)
		for i := range items {
			pg := &items[i]
			r := pg.glyph.Rune
			if r == 0 {
				r = ' '
			}
			advMM := max(pg.advPt*ooxMMPerPt, sizeMM*0.35)
			gLeft, gRight, gAsc, gDesc := -leftOverMM, advMM+rightOverMM, ascMM, descMM
			if isSFNTMetrics || glyphBoundsProvider != nil {
				gid := pg.gid
				if gid == 0 && font.metrics != nil {
					gid = font.metrics.GlyphIndex(r)
				}
				if gid != 0 {
					var gb Box
					var okB bool
					if isSFNTMetrics {
						gb, okB = sfMetrics.fastGlyphBounds(gid, sizeMM)
					} else if bVal, gbErr := glyphBoundsProvider.GlyphBounds(gid, sizeMM); gbErr == nil {
						gb, okB = bVal, true
					}
					if okB && gb.W > 0 && gb.H > 0 {
						gLeft = min(gLeft, gb.X*scaleX)
						gRight = max(gRight, (gb.X+gb.W)*scaleX)
						gAsc = max(gAsc, -gb.Y)
						gDesc = max(gDesc, gb.Y+gb.H)
					}
				}
			}
			gp := matMM.TransformPoint(pg.posPt)
			var corners [4]Point
			if charDir == 90 {
				spanY := max(gRight, sizeMM*1.1)
				corners = [4]Point{{-gDesc, gLeft}, {gAsc, gLeft}, {gAsc, spanY}, {-gDesc, spanY}}
			} else if isStackVert {
				vSpan := max(vertStep*ooxMMPerPt, gDesc)
				corners = [4]Point{{gLeft - sizeMM*0.15, -gAsc}, {max(gRight, sizeMM*1.15), -gAsc}, {max(gRight, sizeMM*1.15), vSpan}, {gLeft - sizeMM*0.15, vSpan}}
			} else {
				corners = [4]Point{{gLeft, -gAsc}, {gRight, -gAsc}, {gRight, gDesc}, {gLeft, gDesc}}
			}
			for _, corner := range corners {
				cx, cy := linMat.Transform(corner.X, corner.Y)
				px, py := gp.X+cx, gp.Y+cy
				baseMinX, baseMaxX = min(baseMinX, px), max(baseMaxX, px)
				baseMinY, baseMaxY = min(baseMinY, py), max(baseMaxY, py)
			}
		}
		if !finite(baseMinX) || !finite(baseMinY) || !finite(baseMaxX) || !finite(baseMaxY) {
			return nil
		}
		baseP0MM := matMM.TransformPoint(items[0].posPt)
		dxStr, dyStr := "", ""
		if len(items) > 1 {
			need := len(items) - 1
			if cap(s.dxBuf) < need {
				s.dxBuf = make([]float64, need)
			}
			if cap(s.dyBuf) < need {
				s.dyBuf = make([]float64, need)
			}
			dxVals := s.dxBuf[:need]
			dyVals := s.dyBuf[:need]
			hasDX, hasDY := false, false
			prevX, prevY := 0.0, 0.0
			for i := 1; i < len(items); i++ {
				pm := matMM.TransformPoint(items[i].posPt)
				rx, ry := pm.X-baseP0MM.X, pm.Y-baseP0MM.Y
				if useCTM {
					rx, ry = invLin.Transform(rx, ry)
				}
				dx, dy := rx-prevX, ry-prevY
				if math.Abs(dx) >= 5e-7 {
					hasDX = true
				}
				if math.Abs(dy) >= 5e-7 {
					hasDY = true
				}
				dxVals[i-1] = dx
				dyVals[i-1] = dy
				prevX, prevY = rx, ry
			}
			if hasDX {
				dxStr, _ = formatCompactDeltas(dxVals, nil)
			}
			if hasDY {
				dyStr, _ = formatCompactDeltas(dyVals, nil)
			}
			if dxStr == "" && dyStr == "" {
				dxStr = formatRepeatedZeroDelta(need)
			}
		}
		var encodedText string
		if fastOneToOne && isFullRun && hasExplicitGlyphs && t.Text != "" && !ooxTextNeedsEscape(t.Text) {
			encodedText = t.Text
		} else {
			encodedText = ooxEncodeTextValue(runes)
		}
		s.runesBuf = runes[:0]
		matOriginMM := matMM.TransformPoint(gfxgo.Point{})
		emitLayer := func(offXPt, offYPt float64, overrideClr *gfxgo.Color) error {
			shiftX, shiftY := 0.0, 0.0
			if offXPt != 0 || offYPt != 0 {
				shift := matMM.TransformPoint(gfxgo.Pt(offXPt, offYPt)).Sub(matOriginMM)
				shiftX, shiftY = shift.X, shift.Y
			}
			minX, maxX := baseMinX+shiftX, baseMaxX+shiftX
			minY, maxY := baseMinY+shiftY, baseMaxY+shiftY
			origWorldPt := gfxgo.Rect{
				Min: gfxgo.Pt(minX*ooxPtPerMM, minY*ooxPtPerMM),
				Max: gfxgo.Pt(maxX*ooxPtPerMM, maxY*ooxPtPerMM),
			}
			margin := max(0.12, sizeMM*0.06)
			if overrideClr == nil && t.Stroke != nil && t.Stroke.Width > 0 {
				margin += t.Stroke.Width * strokeScale
			}
			if eff != nil && eff.Glow != nil && eff.Glow.Radius > 0 {
				margin += eff.Glow.Radius * 2.0 * strokeScale
			}
			box := ooxRectToBox(gfxgo.Rect{Min: gfxgo.Pt(minX-margin, minY-margin), Max: gfxgo.Pt(maxX+margin, maxY+margin)})
			if !xpsBoxFinite(box) {
				return nil
			}
			clipNode, emptyClip := ooxBuildClips(clips, nil, box)
			if emptyClip {
				return nil
			}
			startX, startY := baseP0MM.X+shiftX-box.X, baseP0MM.Y+shiftY-box.Y
			if useCTM {
				startX, startY = invLin.Transform(startX, startY)
			}
			var fillColor *FillColor
			var strokeColor *StrokeColor
			if overrideClr != nil {
				fillColor = ooxColorToFill(*overrideClr, state.opacity)
			} else {
				if t.Fill != nil && t.Fill.Kind != ooxgo.ScenePaintNone {
					fc, fErr := s.scenePaintToFillColor(ctx, *t.Fill, matMM, box, origWorldPt, state.opacity)
					if fErr != nil {
						return fErr
					}
					fillColor = fc
				} else {
					fillColor = ooxColorToFill(t.Color, state.opacity)
				}
				if t.Stroke != nil && t.Stroke.Paint.Kind != ooxgo.ScenePaintNone && t.Stroke.Width > 0 {
					sc, sErr := s.scenePaintToFillColor(ctx, t.Stroke.Paint, matMM, box, origWorldPt, state.opacity)
					if sErr != nil {
						return sErr
					}
					if sc != nil {
						strokeColor = (*StrokeColor)(sc)
					}
				}
			}
			if fillColor == nil && strokeColor == nil {
				return nil
			}
			readDir := 0
			if isStackVert {
				readDir = 90
			}
			blk := &ooxTextObjectBlock{
				fill:   fillColor != nil,
				stroke: strokeColor != nil,
			}
			swMM := 0.0
			if blk.stroke {
				swMM = t.Stroke.Width * strokeScale
			}
			blk.tc[0] = TextCode{
				X:      ofdCompactNumber(startX),
				Y:      ofdCompactNumber(startY),
				DeltaX: dxStr,
				DeltaY: dyStr,
				Value:  encodedText,
			}
			to := &blk.to
			to.Boundary = formatCompactBox(box)
			to.Font = font.id
			to.Size = sizeMM
			to.ReadDirection = readDir
			to.CharDirection = charDir
			to.Fill = &blk.fill
			to.Stroke = &blk.stroke
			to.FillColor = fillColor
			to.StrokeColor = strokeColor
			to.TextCode = blk.tc[:]
			to.CGTransform = cgs
			to.Clips = clipNode
			if t.CharScaleX > 0 && math.Abs(t.CharScaleX-1.0) > 1e-4 {
				to.HScale = t.CharScaleX
			}
			if useCTM {
				to.CTM = ooxFormatMatrix(linMat.a, linMat.b, linMat.c, linMat.d, 0, 0)
			}
			if bold {
				effW := 700
				if wVal >= 600 {
					effW = wVal
				}
				to.Weight = effW
				to.WeightSet = true
			}
			if italic {
				to.Italic = true
				to.ItalicSet = true
			}
			if blk.stroke && swMM > 0 {
				to.LineWidth = swMM
				to.LineWidthSet = true
				to.Cap = ooxMapLineCap(t.Stroke.Cap)
				to.Join = ooxMapLineJoin(t.Stroke.Join)
				if t.Stroke.MiterLimit > 0 {
					to.MiterLimit = t.Stroke.MiterLimit
					to.MiterLimitSet = true
				}
			}
			objs = append(objs, GraphicObject{Type: "TextObject", TextObject: to})
			s.report.TextObjects++
			return nil
		}
		if t.Emboss || t.Imprint {
			offPt := max(sizePt*0.045, 0.45)
			tlClr := gfxgo.Color{R: 1, G: 1, B: 1, A: 0.78}
			brClr := gfxgo.Color{R: 0.25, G: 0.25, B: 0.25, A: 0.65}
			if t.Imprint && !t.Emboss {
				tlClr, brClr = brClr, tlClr
			}
			if err := emitLayer(-offPt, -offPt, &tlClr); err != nil {
				return err
			}
			if err := emitLayer(offPt, offPt, &brClr); err != nil {
				return err
			}
		}
		return emitLayer(0, 0, nil)
	}
	skipPlainText := strings.TrimSpace(t.Text) == ""
	if skipPlainText {
		for i := range planned {
			pg := &planned[i]
			if pg.hasColor || pg.hasBitmap || (t.Text == "" && ((pg.glyph.Rune != 0 && !unicode.IsSpace(pg.glyph.Rune)) || (pg.glyph.Rune == 0 && pg.gid != 0))) {
				skipPlainText = false
				break
			}
		}
	}
	if !skipPlainText {
		runStart := -1
		flushRun := func(end int, isFull bool) error {
			if runStart < 0 || end <= runStart {
				runStart = -1
				return nil
			}
			err := emitRun(planned[runStart:end], isFull)
			runStart = -1
			return err
		}
		for i := range planned {
			pg := &planned[i]
			if pg.hasColor {
				if err := flushRun(i, false); err != nil {
					return nil, nil, err
				}
				if err := emitColorGlyph(*pg); err != nil {
					return nil, nil, err
				}
				continue
			}
			if pg.hasBitmap {
				if err := flushRun(i, false); err != nil {
					return nil, nil, err
				}
				if err := emitBitmapGlyph(*pg); err != nil {
					return nil, nil, err
				}
				continue
			}
			if runStart >= 0 {
				prev := &planned[runStart]
				var pgFam, prevFam string
				var pgWeight, prevWeight int
				if pg.glyph.Font != nil {
					pgFam, pgWeight = pg.glyph.Font.Family, pg.glyph.Font.Weight
				}
				if prev.glyph.Font != nil {
					prevFam, prevWeight = prev.glyph.Font.Family, prev.glyph.Font.Weight
				}
				same := pg.charDir == prev.charDir && pg.fontTag == prev.fontTag && pgFam == prevFam && pg.glyph.Bold == prev.glyph.Bold && pg.glyph.Italic == prev.glyph.Italic && pgWeight == prevWeight
				if !same {
					if err := flushRun(i, false); err != nil {
						return nil, nil, err
					}
					runStart = i
				}
			} else {
				runStart = i
			}
		}
		if err := flushRun(len(planned), runStart == 0); err != nil {
			return nil, nil, err
		}
	}
	hasUnderline := t.Underline || (t.UnderlineStyle != "" && t.UnderlineStyle != "none")
	thick := max(sizePt*0.065, 0.5)
	baseDecorColor := t.Color
	if t.Fill != nil && t.Fill.Kind == ooxgo.ScenePaintSolid && t.Fill.Color.A > 1e-6 {
		baseDecorColor = t.Fill.Color
	}
	uClr := baseDecorColor
	if t.UnderlineColor != nil && t.UnderlineColor.A > 0 {
		uClr = *t.UnderlineColor
	}
	uStyle := strings.ToLower(strings.TrimSpace(t.UnderlineStyle))
	em := strings.ToLower(strings.TrimSpace(t.EmphasisMark))
	colW := sizePt * scaleX
	if isStackVert && colBot <= colTop {
		colBot = colTop + max(t.Height, sizePt)
	}
	colH := colBot - colTop
	plainState := ooxGroupFrame{matrix: state.matrix, opacity: state.opacity}
	if isStackVert {
		if (hasUnderline || t.Strikeout || t.DoubleStrike) && colH > 0 {
			if hasUnderline {
				ux := t.X + colW + max(sizePt*0.10, 0.8)
				var wordSegs [][2]float64
				if uStyle == "words" {
					for _, sl := range vertSlots {
						if !unicode.IsSpace(sl.r) && sl.r != 0 {
							wordSegs = append(wordSegs, [2]float64{sl.topY, sl.botY})
						}
					}
				}
				uObjs, uErr := s.emitTextUnderline(ctx, true, uStyle, ux, colTop, colBot, sizePt, thick, uClr, wordSegs, textLocalMat, plainState, clips)
				if uErr != nil {
					return nil, nil, uErr
				}
				objs = append(objs, uObjs...)
			}
			if t.DoubleStrike {
				sx := t.X + colW*0.5
				for _, dx := range [2]float64{-thick * 1.3, thick * 0.45} {
					var pb gfxgo.PathBuilder
					pb.AddRect(gfxgo.RectXYWH(sx+dx, colTop, thick*0.85, colH))
					stObjs, sErr := s.emitScenePath(ctx, &ooxgo.ScenePath{Path: pb.Build(), Fill: ooxgo.SolidScenePaint(baseDecorColor), FillRule: gfxgo.FillNonZero, Matrix: textLocalMat, Opacity: 1.0}, plainState, clips)
					if sErr != nil {
						return nil, nil, sErr
					}
					objs = append(objs, stObjs...)
				}
			} else if t.Strikeout {
				sx := t.X + colW*0.5 - thick*0.5
				var pb gfxgo.PathBuilder
				pb.AddRect(gfxgo.RectXYWH(sx, colTop, thick, colH))
				stObjs, sErr := s.emitScenePath(ctx, &ooxgo.ScenePath{Path: pb.Build(), Fill: ooxgo.SolidScenePaint(baseDecorColor), FillRule: gfxgo.FillNonZero, Matrix: textLocalMat, Opacity: 1.0}, plainState, clips)
				if sErr != nil {
					return nil, nil, sErr
				}
				objs = append(objs, stObjs...)
			}
		}
		if em != "" && em != "none" {
			ex := t.X + colW + max(sizePt*0.20, 1.6)
			if em == "underdot" {
				ex = t.X - max(sizePt*0.20, 1.6)
			} else if hasUnderline {
				ex = max(ex, t.X+colW+max(sizePt*0.10, 0.8)+thick+max(sizePt*0.075, 0.7)+0.6)
			}
			centers := make([]gfxgo.Point, 0, len(vertSlots))
			for _, sl := range vertSlots {
				if !unicode.IsSpace(sl.r) && sl.r != 0 {
					centers = append(centers, gfxgo.Pt(ex, sl.centerY))
				}
			}
			emObjs, emErr := s.emitTextEmphasisMarks(ctx, em, centers, sizePt, baseDecorColor, textLocalMat, plainState, clips)
			if emErr != nil {
				return nil, nil, emErr
			}
			objs = append(objs, emObjs...)
		}
	} else {
		if (hasUnderline || t.Strikeout || t.DoubleStrike) && lineW > 0 {
			if hasUnderline {
				uy := baseY + max(sizePt*0.12, 0.8)
				var wordSegs [][2]float64
				if uStyle == "words" {
					inWord := false
					wStart, wEnd := 0.0, 0.0
					for i := range planned {
						pg := &planned[i]
						if ooxFontIsMarkGlyph(s.fontOTByTag[pg.fontTag], pg.gid, pg.glyph.Rune) {
							continue
						}
						gx := pg.posPt.X - pg.glyph.XOffset*scaleX
						if pg.glyph.Rune == ' ' || pg.glyph.Rune == '\t' {
							if inWord && wEnd > wStart {
								wordSegs = append(wordSegs, [2]float64{wStart, wEnd})
							}
							inWord = false
						} else {
							if !inWord {
								wStart = gx
								inWord = true
							}
							wEnd = gx + pg.advPt
						}
					}
					if inWord && wEnd > wStart {
						wordSegs = append(wordSegs, [2]float64{wStart, wEnd})
					}
				}
				uObjs, uErr := s.emitTextUnderline(ctx, false, uStyle, uy, t.X, t.X+lineW, sizePt, thick, uClr, wordSegs, textLocalMat, plainState, clips)
				if uErr != nil {
					return nil, nil, uErr
				}
				objs = append(objs, uObjs...)
			}
			if t.DoubleStrike {
				for _, sy := range [2]float64{baseY - sizePt*0.36, baseY - sizePt*0.21} {
					var pb gfxgo.PathBuilder
					pb.AddRect(gfxgo.RectXYWH(t.X, sy, lineW, thick*0.85))
					stObjs, sErr := s.emitScenePath(ctx, &ooxgo.ScenePath{Path: pb.Build(), Fill: ooxgo.SolidScenePaint(baseDecorColor), FillRule: gfxgo.FillNonZero, Matrix: textLocalMat, Opacity: 1.0}, plainState, clips)
					if sErr != nil {
						return nil, nil, sErr
					}
					objs = append(objs, stObjs...)
				}
			} else if t.Strikeout {
				var pb gfxgo.PathBuilder
				pb.AddRect(gfxgo.RectXYWH(t.X, baseY-sizePt*0.30, lineW, thick))
				stObjs, sErr := s.emitScenePath(ctx, &ooxgo.ScenePath{Path: pb.Build(), Fill: ooxgo.SolidScenePaint(baseDecorColor), FillRule: gfxgo.FillNonZero, Matrix: textLocalMat, Opacity: 1.0}, plainState, clips)
				if sErr != nil {
					return nil, nil, sErr
				}
				objs = append(objs, stObjs...)
			}
		}
		if em != "" && em != "none" {
			ey := baseY - ascPt - max(sizePt*0.14, 1.2)
			if em == "underdot" {
				ey = baseY + max(sizePt*0.24, 1.8)
			}
			centers := make([]gfxgo.Point, 0, len(planned))
			for i := range planned {
				pg := &planned[i]
				if !unicode.IsSpace(pg.glyph.Rune) && pg.glyph.Rune != 0 && !ooxFontIsMarkGlyph(s.fontOTByTag[pg.fontTag], pg.gid, pg.glyph.Rune) {
					cx := pg.posPt.X - pg.glyph.XOffset*scaleX + max(pg.advPt, sizePt*0.5)*0.5
					centers = append(centers, gfxgo.Pt(cx, ey))
				}
			}
			emObjs, emErr := s.emitTextEmphasisMarks(ctx, em, centers, sizePt, baseDecorColor, textLocalMat, plainState, clips)
			if emErr != nil {
				return nil, nil, emErr
			}
			objs = append(objs, emObjs...)
		}
	}
	appendTextLink()
	return objs, links, nil
}

// emitTextUnderline 按横排或竖排方向生成指定线型的文本下划线图元
// 入参: ctx 取消上下文, vertical 是否竖排, uStyle 线型名称, fixed 固定轴坐标pt, start 起点坐标pt, end 终点坐标pt, sizePt 字号pt, thick 线宽pt, uClr 下划线颜色, wordSegs 按词下划线区间列表, localMat 局部矩阵, state 累计状态, clips 当前裁剪栈
// 返回: []GraphicObject 生成图元列表, error 路径转换或取消错误
func (s *ooxImportSession) emitTextUnderline(ctx context.Context, vertical bool, uStyle string, fixed, start, end, sizePt, thick float64, uClr gfxgo.Color, wordSegs [][2]float64, localMat gfxgo.Matrix, state ooxGroupFrame, clips []ooxClipEntry) ([]GraphicObject, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var objs []GraphicObject
	makePt := func(along, across float64) gfxgo.Point {
		if vertical {
			return gfxgo.Pt(across, along)
		}
		return gfxgo.Pt(along, across)
	}
	emitLine := func(across, w float64, dash []float64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var pb gfxgo.PathBuilder
		pb.MoveTo(makePt(start, across))
		pb.LineTo(makePt(end, across))
		st := &ooxgo.SceneStroke{Paint: ooxgo.SolidScenePaint(uClr), Width: w, Cap: gfxgo.CapButt, Join: gfxgo.JoinMiter}
		if len(dash) > 0 {
			st.Extra = &ooxgo.SceneStrokeExtra{Dash: dash}
		}
		uObjs, uErr := s.emitScenePath(ctx, &ooxgo.ScenePath{Path: pb.Build(), Stroke: st, Matrix: localMat, Opacity: 1.0}, state, clips)
		if uErr != nil {
			return uErr
		}
		objs = append(objs, uObjs...)
		return nil
	}
	heavy := thick * 2.0
	switch uStyle {
	case "dbl", "double":
		if err := emitLine(fixed, thick*0.85, nil); err != nil {
			return nil, err
		}
		if err := emitLine(fixed+thick*2.2, thick*0.85, nil); err != nil {
			return nil, err
		}
	case "heavy", "thick":
		if err := emitLine(fixed+thick, heavy, nil); err != nil {
			return nil, err
		}
	case "dotted":
		if err := emitLine(fixed+thick*0.5, thick, []float64{thick, thick * 1.5}); err != nil {
			return nil, err
		}
	case "dottedheavy":
		if err := emitLine(fixed+thick, heavy, []float64{heavy, heavy * 1.2}); err != nil {
			return nil, err
		}
	case "dash", "dashed":
		if err := emitLine(fixed+thick*0.5, thick, []float64{thick * 4.0, thick * 2.5}); err != nil {
			return nil, err
		}
	case "dashheavy", "dashedheavy":
		if err := emitLine(fixed+thick, heavy, []float64{heavy * 3.5, heavy * 2.0}); err != nil {
			return nil, err
		}
	case "dashlong":
		if err := emitLine(fixed+thick*0.5, thick, []float64{thick * 8.0, thick * 3.0}); err != nil {
			return nil, err
		}
	case "dashlongheavy":
		if err := emitLine(fixed+thick, heavy, []float64{heavy * 6.0, heavy * 2.5}); err != nil {
			return nil, err
		}
	case "dotdash", "dashdot":
		if err := emitLine(fixed+thick*0.5, thick, []float64{thick * 4.0, thick * 2.0, thick, thick * 2.0}); err != nil {
			return nil, err
		}
	case "dotdashheavy", "dashdotheavy":
		if err := emitLine(fixed+thick, heavy, []float64{heavy * 3.5, heavy * 1.8, heavy, heavy * 1.8}); err != nil {
			return nil, err
		}
	case "dotdotdash", "dashdotdot":
		if err := emitLine(fixed+thick*0.5, thick, []float64{thick * 4.0, thick * 2.0, thick, thick * 2.0, thick, thick * 2.0}); err != nil {
			return nil, err
		}
	case "dotdotdashheavy", "dashdotdotheavy":
		if err := emitLine(fixed+thick, heavy, []float64{heavy * 3.5, heavy * 1.6, heavy, heavy * 1.6, heavy, heavy * 1.6}); err != nil {
			return nil, err
		}
	case "wave", "wavy", "wavyheavy", "wavydbl", "wavydouble":
		w := max(thick*0.9, 0.5)
		if uStyle == "wavyheavy" {
			w = max(thick*1.8, 1.0)
		} else if uStyle == "wavydbl" || uStyle == "wavydouble" {
			w = max(thick*0.8, 0.45)
		}
		amp := max(sizePt*0.09, 0.9)
		step := max(sizePt*0.24, 2.5)
		emitWave := func(wAcross float64) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var pb gfxgo.PathBuilder
			pb.MoveTo(makePt(start, wAcross))
			sign := 1.0
			for pos := start; pos < end; pos += step {
				nextPos := min(pos+step, end)
				mid := 0.5 * (pos + nextPos)
				pb.QuadTo(makePt(mid, wAcross+sign*amp), makePt(nextPos, wAcross))
				sign = -sign
			}
			st := &ooxgo.SceneStroke{Paint: ooxgo.SolidScenePaint(uClr), Width: w, Cap: gfxgo.CapRound, Join: gfxgo.JoinRound}
			uObjs, uErr := s.emitScenePath(ctx, &ooxgo.ScenePath{Path: pb.Build(), Stroke: st, Matrix: localMat, Opacity: 1.0}, state, clips)
			if uErr != nil {
				return uErr
			}
			objs = append(objs, uObjs...)
			return nil
		}
		if err := emitWave(fixed + amp); err != nil {
			return nil, err
		}
		if uStyle == "wavydbl" || uStyle == "wavydouble" {
			if err := emitWave(fixed + amp + max(sizePt*0.18, thick*2.2)); err != nil {
				return nil, err
			}
		}
	case "words":
		var pb gfxgo.PathBuilder
		for _, seg := range wordSegs {
			pb.MoveTo(makePt(seg[0], fixed+thick*0.5))
			pb.LineTo(makePt(seg[1], fixed+thick*0.5))
		}
		if wp := pb.Build(); !wp.Empty() {
			st := &ooxgo.SceneStroke{Paint: ooxgo.SolidScenePaint(uClr), Width: thick, Cap: gfxgo.CapButt, Join: gfxgo.JoinMiter}
			uObjs, uErr := s.emitScenePath(ctx, &ooxgo.ScenePath{Path: wp, Stroke: st, Matrix: localMat, Opacity: 1.0}, state, clips)
			if uErr != nil {
				return nil, uErr
			}
			objs = append(objs, uObjs...)
		}
	default:
		var pb gfxgo.PathBuilder
		if vertical {
			pb.AddRect(gfxgo.RectXYWH(fixed, start, thick, end-start))
		} else {
			pb.AddRect(gfxgo.RectXYWH(start, fixed, end-start, thick))
		}
		uObjs, uErr := s.emitScenePath(ctx, &ooxgo.ScenePath{Path: pb.Build(), Fill: ooxgo.SolidScenePaint(uClr), FillRule: gfxgo.FillNonZero, Matrix: localMat, Opacity: 1.0}, state, clips)
		if uErr != nil {
			return nil, uErr
		}
		objs = append(objs, uObjs...)
	}
	return objs, nil
}

// emitTextEmphasisMarks 在指定字形中心点批量生成着重号装饰图元
// 入参: ctx 取消上下文, em 着重号样式名, centers 中心点坐标列表pt, sizePt 字号pt, clr 颜色, localMat 局部矩阵, state 累计状态, clips 当前裁剪栈
// 返回: []GraphicObject 生成图元列表, error 路径转换或取消错误
func (s *ooxImportSession) emitTextEmphasisMarks(ctx context.Context, em string, centers []gfxgo.Point, sizePt float64, clr gfxgo.Color, localMat gfxgo.Matrix, state ooxGroupFrame, clips []ooxClipEntry) ([]GraphicObject, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(centers) == 0 {
		return nil, nil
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
		return nil, nil
	}
	sp := &ooxgo.ScenePath{Path: mp, Matrix: localMat, Opacity: 1.0}
	if em == "circle" {
		sp.Stroke = &ooxgo.SceneStroke{Paint: ooxgo.SolidScenePaint(clr), Width: max(sizePt*0.04, 0.45)}
	} else {
		sp.Fill = ooxgo.SolidScenePaint(clr)
		sp.FillRule = gfxgo.FillNonZero
	}
	return s.emitScenePath(ctx, sp, state, clips)
}

// emitMetafileImage 将EMF/EMF+/WMF图元文件零损展开为标准SceneElement并递归转为原生OFD矢量、文字与位图
// 入参: ctx 取消上下文, img 场景图像, state 累计状态, clips 当前裁剪栈, effOp 累计不透明度
// 返回: []GraphicObject 生成图元列表, []ooxPendingLink 链接热区, bool 是否成功展开, error 转换错误
func (s *ooxImportSession) emitMetafileImage(ctx context.Context, img *ooxgo.SceneImage, state ooxGroupFrame, clips []ooxClipEntry, effOp float64) ([]GraphicObject, []ooxPendingLink, bool, error) {
	w, h := img.Bounds.Width(), img.Bounds.Height()
	if w <= 0 || h <= 0 {
		return nil, nil, false, nil
	}
	var metaOpts []ooxgo.FontOptions
	if s.metaFontOpts != nil {
		metaOpts = []ooxgo.FontOptions{*s.metaFontOpts}
	}
	elems, err := ooxgo.ExpandMetafile(img.Data, w, h, metaOpts...)
	if err != nil || len(elems) == 0 {
		return nil, nil, false, nil
	}
	matPt := ooxCombineMatrix(state.matrix, img.Matrix)
	matMM := gfxgo.Scale(ooxMMPerPt, ooxMMPerPt).Mul(matPt)
	fullRect, extraClip := ooxImageCropGeometry(img.Bounds, img.Crop, matMM)
	localMat := gfxgo.Translate(fullRect.Min.X, fullRect.Min.Y)
	if math.Abs(fullRect.Width()-w) > 1e-4 || math.Abs(fullRect.Height()-h) > 1e-4 {
		localMat = localMat.Mul(gfxgo.Scale(fullRect.Width()/w, fullRect.Height()/h))
	}
	subClips := clips
	if extraClip != nil {
		subClips = make([]ooxClipEntry, len(clips)+1)
		copy(subClips, clips)
		subClips[len(clips)] = *extraClip
	}
	subState := ooxGroupFrame{matrix: ooxCombineMatrix(matPt, localMat), opacity: effOp, effects: img.Effects}
	objs, _, links, err := s.emitSceneElements(ctx, elems, subState, subClips, nil)
	return objs, links, true, err
}

// makeSVGTextResolver 构造并复用会话级SVG文本转矢量轮廓桥接回调，跨多张SVG共享已加载字体轮廓缓存
// 返回: func(context.Context, svg.TextSpan) (gfxgo.Path, error) 文本轮廓解析回调
func (s *ooxImportSession) makeSVGTextResolver() func(context.Context, svg.TextSpan) (gfxgo.Path, error) {
	if s.svgTextResolver != nil {
		return s.svgTextResolver
	}
	s.svgTextResolver = func(ctx context.Context, span svg.TextSpan) (gfxgo.Path, error) {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return gfxgo.Path{}, err
			}
		}
		if span.Text == "" || s.renderer == nil || s.editor == nil || !s.editor.backendState.hasFont() {
			return gfxgo.Path{}, nil
		}
		fs := span.FontSize
		if !finite(fs) || fs <= 0 {
			fs = 12.0
		}
		bold := strings.Contains(strings.ToLower(span.FontWeight), "bold")
		weightVal := 0
		if w, err := strconv.Atoi(strings.TrimSpace(span.FontWeight)); err == nil && w > 0 {
			weightVal = w
			if w >= 600 {
				bold = true
			}
		}
		wBucket, effBold := ooxNormalizeFontWeightBucket(weightVal, bold)
		lowStyle := strings.ToLower(span.FontStyle)
		italic := strings.Contains(lowStyle, "italic") || strings.Contains(lowStyle, "oblique")
		fam := strings.TrimSpace(span.FontFamily)
		if idx := strings.IndexByte(fam, ','); idx >= 0 {
			fam = strings.Trim(strings.TrimSpace(fam[:idx]), `"'`)
		}
		if fam == "" {
			fam = "SimSun"
		}
		cacheKey := ooxExtFontKey{family: fam, weight: wBucket, bold: effBold, italic: italic}
		var outliner FontOutlines
		for {
			s.svgFontMu.Lock()
			cachedOutliner, cached := s.svgFontOutlines[cacheKey]
			var flightCall *ooxSVGFontCall
			isFlightOwner := false
			if !cached {
				if existing, ok := s.svgFontFlight[cacheKey]; ok {
					flightCall = existing
				} else {
					if s.svgFontFlight == nil {
						s.svgFontFlight = make(map[ooxExtFontKey]*ooxSVGFontCall)
					}
					flightCall = &ooxSVGFontCall{done: make(chan struct{})}
					s.svgFontFlight[cacheKey] = flightCall
					isFlightOwner = true
				}
			}
			s.svgFontMu.Unlock()
			if cached {
				outliner = cachedOutliner
				break
			}
			if !isFlightOwner {
				if ctx != nil {
					select {
					case <-flightCall.done:
						if flightCall.canceled && ctx.Err() == nil {
							continue
						}
						outliner = flightCall.outliner
					case <-ctx.Done():
						return gfxgo.Path{}, ctx.Err()
					}
				} else {
					<-flightCall.done
					if flightCall.canceled {
						continue
					}
					outliner = flightCall.outliner
				}
				break
			}
			resolveCtx := ctx
			if resolveCtx == nil {
				resolveCtx = context.Background()
			}
			cancelled := false
			completed := false
			func() {
				defer func() {
					flightCall.outliner = outliner
					flightCall.canceled = cancelled || !completed
					s.svgFontMu.Lock()
					delete(s.svgFontFlight, cacheKey)
					if completed && !cancelled {
						s.svgFontOutlines[cacheKey] = outliner
					}
					s.svgFontMu.Unlock()
					close(flightCall.done)
				}()
				def := &Font{FontName: fam, FamilyName: fam, Bold: effBold, Italic: italic}
				for _, src := range s.renderer.fontSources("", def) {
					if resolveCtx.Err() != nil {
						cancelled = true
						return
					}
					key, ok := fontSourceCacheKey(src, def)
					if !ok {
						continue
					}
					data, digest, err := ooxReadFontSourceKeyContext(resolveCtx, s.renderer, key)
					if err != nil {
						if resolveCtx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
							cancelled = true
							return
						}
						continue
					}
					if len(data) == 0 {
						continue
					}
					m, mErr := openFontWithDigest(s.editor.backendState.font(), data, digest, true)
					if mErr != nil {
						continue
					}
					if fo, ok := m.(FontOutlines); ok {
						outliner = fo
						break
					}
				}
				completed = true
			}()
			if cancelled && ctx != nil && ctx.Err() != nil {
				return gfxgo.Path{}, ctx.Err()
			}
			break
		}
		if outliner == nil {
			return gfxgo.Path{}, nil
		}
		upem := float64(outliner.UnitsPerEm())
		if upem <= 0 {
			upem = 1000.0
		}
		runes := []rune(span.Text)
		advs := make([]float64, len(runes))
		gids := make([]uint16, len(runes))
		totalAdv := 0.0
		for i, r := range runes {
			gid := outliner.GlyphIndex(r)
			gids[i] = gid
			adv := float64(outliner.GlyphAdvance(gid)) * fs / upem
			if adv <= 0 {
				adv = fs * 0.5
			}
			advs[i] = adv
			totalAdv += adv
		}
		x := span.X
		switch strings.ToLower(strings.TrimSpace(span.TextAnchor)) {
		case "middle":
			x -= totalAdv * 0.5
		case "end":
			x -= totalAdv
		}
		var pb gfxgo.PathBuilder
		sizeMM := fs * ooxMMPerPt
		for i, gid := range gids {
			if gid != 0 {
				if gp, gErr := outliner.GlyphOutline(gid, sizeMM); gErr == nil && len(gp) > 0 {
					for _, seg := range gp {
						switch seg.Verb {
						case GeometryMove:
							pb.MoveTo(gfxgo.Pt(x+seg.End.X*ooxPtPerMM, span.Y+seg.End.Y*ooxPtPerMM))
						case GeometryLine:
							pb.LineTo(gfxgo.Pt(x+seg.End.X*ooxPtPerMM, span.Y+seg.End.Y*ooxPtPerMM))
						case GeometryQuad:
							pb.QuadTo(gfxgo.Pt(x+seg.Control1.X*ooxPtPerMM, span.Y+seg.Control1.Y*ooxPtPerMM), gfxgo.Pt(x+seg.End.X*ooxPtPerMM, span.Y+seg.End.Y*ooxPtPerMM))
						case GeometryCubic:
							pb.CubicTo(gfxgo.Pt(x+seg.Control1.X*ooxPtPerMM, span.Y+seg.Control1.Y*ooxPtPerMM), gfxgo.Pt(x+seg.Control2.X*ooxPtPerMM, span.Y+seg.Control2.Y*ooxPtPerMM), gfxgo.Pt(x+seg.End.X*ooxPtPerMM, span.Y+seg.End.Y*ooxPtPerMM))
						case GeometryClose:
							pb.Close()
						}
					}
				}
			}
			x += advs[i]
		}
		return pb.Build(), nil
	}
	return s.svgTextResolver
}

// parseSVGScene 解析内嵌SVG文档并构建gfxgo矢量场景及其有效视口矩形
// 入参: ctx 取消上下文, data SVG原始字节
// 返回: *gfxgo.Scene 矢量场景, gfxgo.Rect 视口矩形, bool 视口是否非空, error 解析或构建错误
func (s *ooxImportSession) parseSVGScene(ctx context.Context, data []byte) (*gfxgo.Scene, gfxgo.Rect, bool, error) {
	decOpts := svg.DecodeOptions{ResolveText: s.makeSVGTextResolver()}
	doc, err := svg.Parse(ctx, bytes.NewReader(data), decOpts)
	if err != nil {
		return nil, gfxgo.Rect{}, false, err
	}
	svgScene, err := doc.BuildScene(ctx, decOpts)
	if err != nil {
		return nil, gfxgo.Rect{}, false, err
	}
	vbX, vbY, vbW, vbH := 0.0, 0.0, doc.Width(), doc.Height()
	if vb, ok := doc.ViewBox(); ok && vb.Width() > 0 && vb.Height() > 0 {
		vbX, vbY, vbW, vbH = vb.Min.X, vb.Min.Y, vb.Width(), vb.Height()
	}
	if vbW <= 0 || vbH <= 0 {
		sb := svgScene.Bounds()
		if sb.Width() <= 0 || sb.Height() <= 0 {
			return nil, gfxgo.Rect{}, false, nil
		}
		vbX, vbY, vbW, vbH = sb.Min.X, sb.Min.Y, sb.Width(), sb.Height()
	}
	return svgScene, gfxgo.RectXYWH(vbX, vbY, vbW, vbH), true, nil
}

// rasterizeSVGScene 按会话配置光栅化分辨率将SVG场景渲染为无损RGBA位图
// 入参: ctx 取消上下文, scene SVG场景, vb 视口矩形, wPt 目标宽pt, hPt 目标高pt
// 返回: *image.RGBA 渲染位图, error 渲染错误
func (s *ooxImportSession) rasterizeSVGScene(ctx context.Context, scene *gfxgo.Scene, vb gfxgo.Rect, wPt, hPt float64) (*image.RGBA, error) {
	if scene == nil || !finite(vb.Min.X) || !finite(vb.Min.Y) || !finite(vb.Max.X) || !finite(vb.Max.Y) || vb.Width() <= 1e-6 || vb.Height() <= 1e-6 {
		return nil, nil
	}
	dpi := s.fallbackRasterDPI()
	pxW, pxH, _, okSize := ooxClampRasterSize(wPt, hPt, dpi)
	if !okSize {
		return nil, nil
	}
	return gfxgo.RenderImage(ctx, scene, pxW, pxH, gfxgo.RenderOptions{
		Transform: gfxgo.Scale(float64(pxW)/vb.Width(), float64(pxH)/vb.Height()).Mul(gfxgo.Translate(-vb.Min.X, -vb.Min.Y)),
	})
}

// emitSVGImage 将内嵌SVG图像优先通过gfxgo.Target直转为原生OFD矢量路径，遇滤镜或软蒙版回退为高分辨率无损PNG
// 入参: ctx 取消上下文, img 场景图像, state 累计状态, clips 当前裁剪栈, effOp 累计不透明度
// 返回: []GraphicObject 生成图元列表, error 转换错误
func (s *ooxImportSession) emitSVGImage(ctx context.Context, img *ooxgo.SceneImage, state ooxGroupFrame, clips []ooxClipEntry, effOp float64) ([]GraphicObject, error) {
	svgScene, vb, ok, err := s.parseSVGScene(ctx, img.Data)
	if err != nil || !ok {
		return nil, err
	}
	matPt := ooxCombineMatrix(state.matrix, img.Matrix)
	matMM := gfxgo.Scale(ooxMMPerPt, ooxMMPerPt).Mul(matPt)
	visRect := img.Bounds
	fullRect, extraClip := ooxImageCropGeometry(visRect, img.Crop, matMM)
	subClips := clips
	if extraClip != nil {
		subClips = make([]ooxClipEntry, len(clips)+1)
		copy(subClips, clips)
		subClips[len(clips)] = *extraClip
	}
	if !ooxHasImageColorEffects(img.ImageEffects) {
		svgToPt := gfxgo.Translate(fullRect.Min.X, fullRect.Min.Y).Mul(gfxgo.Scale(fullRect.Width()/vb.Width(), fullRect.Height()/vb.Height())).Mul(gfxgo.Translate(-vb.Min.X, -vb.Min.Y))
		svgToMM := matMM.Mul(svgToPt)
		target := &ooxSVGTarget{
			ctx:       ctx,
			session:   s,
			baseMatMM: svgToMM,
			matStack:  []gfxgo.Matrix{svgToMM},
			opStack:   []float64{effOp},
			clipStack: append([]ooxClipEntry(nil), subClips...),
		}
		playErr := svgScene.Play(ctx, target)
		if playErr == nil {
			for _, o := range target.objects {
				if o.Type == "PathObject" {
					s.report.PathObjects++
				} else if o.Type == "ImageObject" {
					s.report.ImageObjects++
				}
			}
			return target.objects, nil
		}
		if !errors.Is(playErr, errOOXSVGFallback) {
			return nil, playErr
		}
	}
	rgba, rErr := s.rasterizeSVGScene(ctx, svgScene, vb, fullRect.Width(), fullRect.Height())
	if rErr != nil || rgba == nil {
		return nil, rErr
	}
	var decoded image.Image = rgba
	if img.ImageEffects != nil {
		var effErr error
		decoded, effErr = ooxApplyImageColorEffectsContext(ctx, decoded, img.ImageEffects)
		if effErr != nil {
			return nil, effErr
		}
	}
	var pngBuf bytes.Buffer
	if err := encodePDFPNGInspectContext(ctx, &pngBuf, decoded, pdfInspectImage(decoded), 1, 3, false); err != nil {
		return nil, err
	}
	resID, err := s.registerEncodedPNG(ctx, pngBuf.Bytes(), decoded)
	if err != nil || resID == "" {
		return nil, err
	}
	visMM := visRect.Transform(matMM)
	box := ooxRectToBox(visMM)
	if !xpsBoxFinite(box) {
		return nil, nil
	}
	clipNode, emptyClip := ooxBuildClips(clips, extraClip, box)
	if emptyClip {
		return nil, nil
	}
	unitToFull := gfxgo.Translate(fullRect.Min.X, fullRect.Min.Y).Mul(gfxgo.Scale(fullRect.Width(), fullRect.Height()))
	p := matMM.Mul(unitToFull).AffineParams()
	if !finite(p[0]) || !finite(p[1]) || !finite(p[2]) || !finite(p[3]) || !finite(p[4]) || !finite(p[5]) {
		return nil, nil
	}
	imgObj := &ImageObject{
		Boundary:   formatCompactBox(box),
		CTM:        ooxFormatMatrix(p[0], p[1], p[2], p[3], p[4]-box.X, p[5]-box.Y),
		ResourceID: resID,
		Clips:      clipNode,
	}
	if alpha := clampUnitByte(effOp); alpha < 255 {
		a := alpha
		imgObj.Alpha = &a
	}
	s.report.ImageObjects++
	return []GraphicObject{{Type: "ImageObject", ImageObject: imgObj}}, nil
}

// emitSceneImage 将ooxgo.SceneImage转换为OFD原生矢量（EMF/WMF/SVG）、平铺图案填充或精准特效合成ImageObject
// 入参: ctx 取消上下文, img 场景图像, state 累计状态, clips 当前裁剪栈
// 返回: []GraphicObject 生成图元列表, []ooxPendingLink 链接热区, error 注册或转换错误
func (s *ooxImportSession) emitSceneImage(ctx context.Context, img *ooxgo.SceneImage, state ooxGroupFrame, clips []ooxClipEntry) ([]GraphicObject, []ooxPendingLink, error) {
	if img == nil || len(img.Data) == 0 || img.Bounds.Empty() {
		return nil, nil, nil
	}
	effOp := state.opacity * ooxClampOpacity(img.Opacity)
	if effOp <= 1e-6 {
		return nil, nil, nil
	}
	lowFmt := strings.ToLower(strings.TrimSpace(img.Format))
	if lowFmt == "emf" || lowFmt == "wmf" || ooxIsMetafileData(img.Data) {
		objs, links, ok, err := s.emitMetafileImage(ctx, img, state, clips, effOp)
		if err != nil {
			if xpsContextError(ctx, err) || s.options.Strict {
				return nil, nil, err
			}
			s.report.Warnings = append(s.report.Warnings, Diagnostic{Element: "Metafile", Message: err.Error()})
			return nil, nil, nil
		}
		if ok {
			return objs, links, nil
		}
		s.report.Warnings = append(s.report.Warnings, Diagnostic{Element: "Metafile", Message: "unsupported metafile stream"})
		return nil, nil, nil
	}
	if lowFmt == "svg" || (lowFmt == "" && ooxIsSVGData(img.Data)) {
		objs, err := s.emitSVGImage(ctx, img, state, clips, effOp)
		if err != nil {
			if xpsContextError(ctx, err) || s.options.Strict {
				return nil, nil, err
			}
			s.report.Warnings = append(s.report.Warnings, Diagnostic{Element: "SVG", Message: err.Error()})
			return nil, nil, nil
		}
		return objs, nil, nil
	}
	matPt := ooxCombineMatrix(state.matrix, img.Matrix)
	eff := img.Effects
	if eff == nil {
		eff = state.effects
	}
	if img.Scene3D != nil || img.Shape3D != nil {
		renderBounds := ooxImage3DBoundsPt(img, matPt, eff)
		icopy := *img
		icopy.Matrix = matPt
		icopy.Effects = eff
		icopy.Opacity = effOp
		objs, err := s.renderSubSceneToImageObject(ctx, renderBounds, 1.0, clips, nil, []ooxgo.SceneElement{{Kind: ooxgo.SceneElementImage, Image: &icopy}})
		if err != nil {
			if xpsContextError(ctx, err) || s.options.Strict {
				return nil, nil, err
			}
			s.report.Warnings = append(s.report.Warnings, Diagnostic{Element: "Image", Message: err.Error()})
			return nil, nil, nil
		}
		return objs, nil, nil
	}
	if ooxHasBodyFilterEffects(eff) {
		wb := img.Bounds.Transform(matPt)
		renderBounds := ooxEstimateEffectBoundsPt(wb, eff, matPt)
		var recErr error
		objs, err := s.renderOffscreenToImageObject(ctx, renderBounds, effOp, clips, func(rec *gfxgo.Recorder, filterScale float64) {
			recErr = s.recordSceneImageToGFX(ctx, rec, img, matPt, 1.0, filterScale, eff, true)
		})
		if err == nil && recErr != nil {
			err = recErr
		}
		if err != nil {
			if xpsContextError(ctx, err) || s.options.Strict {
				return nil, nil, err
			}
			s.report.Warnings = append(s.report.Warnings, Diagnostic{Element: "Image", Message: err.Error()})
			return nil, nil, nil
		}
		return objs, nil, nil
	}
	var out []GraphicObject
	if ooxHasBackEffects(eff) {
		wb := img.Bounds.Transform(matPt)
		renderBounds := ooxEstimateEffectBoundsPt(wb, eff, matPt)
		var recErr error
		backObjs, err := s.renderOffscreenToImageObject(ctx, renderBounds, effOp, clips, func(rec *gfxgo.Recorder, filterScale float64) {
			recErr = s.recordSceneImageToGFX(ctx, rec, img, matPt, 1.0, filterScale, eff, false)
		})
		if err == nil && recErr != nil {
			err = recErr
		}
		if err != nil {
			if xpsContextError(ctx, err) || s.options.Strict {
				return nil, nil, err
			}
			s.report.Warnings = append(s.report.Warnings, Diagnostic{Element: "Image", Message: err.Error()})
		} else {
			out = append(out, backObjs...)
		}
	}
	matMM := gfxgo.Scale(ooxMMPerPt, ooxMMPerPt).Mul(matPt)
	if img.ImageEffects != nil && img.ImageEffects.Tile {
		resID, wPx, hPx, err := s.registerImageWithSize(ctx, img.Data, img.Format, img.Bounds, img.ImageEffects)
		if err != nil {
			if xpsContextError(ctx, err) || s.options.Strict {
				return nil, nil, err
			}
			s.report.Warnings = append(s.report.Warnings, Diagnostic{Element: "Image", Message: err.Error()})
			return out, nil, nil
		}
		if resID == "" {
			return out, nil, nil
		}
		var pb gfxgo.PathBuilder
		pb.AddRect(img.Bounds)
		mmPath := pb.Build().Transform(matMM)
		box := ooxRectToBox(mmPath.Bounds())
		if !xpsBoxFinite(box) {
			return out, nil, nil
		}
		abbr, ok := ooxPathToOFDAbbreviated(mmPath, box.X, box.Y)
		if !ok {
			return out, nil, nil
		}
		clipNode, emptyClip := ooxBuildClips(clips, nil, box)
		if emptyClip {
			return out, nil, nil
		}
		ie := img.ImageEffects
		patFill := ooxBuildTileImagePattern(resID, wPx, hPx, img.Bounds, matMM, box, ie.TileScaleX, ie.TileScaleY, ie.TileOffsetX, ie.TileOffsetY, ie.TileFlip, ie.TileAlign, effOp)
		if patFill == nil {
			return out, nil, nil
		}
		doF, doS := true, false
		s.report.PathObjects++
		out = append(out, GraphicObject{
			Type: "PathObject",
			PathObject: &PathObject{
				Boundary:        formatCompactBox(box),
				Fill:            &doF,
				Stroke:          &doS,
				FillColor:       patFill,
				AbbreviatedData: abbr,
				Clips:           clipNode,
			},
		})
		return out, nil, nil
	}
	resID, _, _, err := s.registerImageWithSize(ctx, img.Data, img.Format, img.Bounds, img.ImageEffects)
	if err != nil {
		if xpsContextError(ctx, err) || s.options.Strict {
			return nil, nil, err
		}
		s.report.Warnings = append(s.report.Warnings, Diagnostic{Element: "Image", Message: err.Error()})
		return out, nil, nil
	}
	if resID == "" {
		return out, nil, nil
	}
	visRect := img.Bounds
	fullRect, extraClip := ooxImageCropGeometry(visRect, img.Crop, matMM)
	visMM := visRect.Transform(matMM)
	box := ooxRectToBox(visMM)
	if !xpsBoxFinite(box) {
		return out, nil, nil
	}
	clipNode, emptyClip := ooxBuildClips(clips, extraClip, box)
	if emptyClip {
		return out, nil, nil
	}
	unitToFull := gfxgo.Translate(fullRect.Min.X, fullRect.Min.Y).Mul(gfxgo.Scale(fullRect.Width(), fullRect.Height()))
	imgToPageMM := matMM.Mul(unitToFull)
	p := imgToPageMM.AffineParams()
	if !finite(p[0]) || !finite(p[1]) || !finite(p[2]) || !finite(p[3]) || !finite(p[4]) || !finite(p[5]) {
		return out, nil, nil
	}
	imgObj := &ImageObject{
		Boundary:   formatCompactBox(box),
		CTM:        ooxFormatMatrix(p[0], p[1], p[2], p[3], p[4]-box.X, p[5]-box.Y),
		ResourceID: resID,
		Clips:      clipNode,
	}
	if alpha := clampUnitByte(effOp); alpha < 255 {
		a := alpha
		imgObj.Alpha = &a
	}
	s.report.ImageObjects++
	out = append(out, GraphicObject{Type: "ImageObject", ImageObject: imgObj})
	return out, nil, nil
}

// registerFont 按轻量字体键去重注册内嵌SFNT字体，无字节或解析失败时按字重档位回退为命名外部字体并记录诊断警告
// 入参: data SFNT或TTC字体原始字节, index 集合内字体字面索引, family 字体族名, weight 数值字重, bold 是否粗体, italic 是否斜体
// 返回: *ooxImportedFont 已注册字体记录, error 注册错误
func (s *ooxImportSession) registerFont(data []byte, index int, family string, weight int, bold, italic bool) (*ooxImportedFont, error) {
	var embedErr error
	if len(data) > 0 && s.editor.backendState.hasFontResource() && s.editor.backendState.hasFont() {
		tag, sum, _ := s.resolveFontTag(data, index)
		if cached, ok := s.fontsByTag[tag]; ok {
			return cached, nil
		}
		var parsed *FontResource
		var parsedSum [32]byte
		var metrics FontMetrics
		if s.shared != nil {
			parsed, parsedSum, metrics, embedErr = s.shared.loadEmbeddedFont(data, index, sum, family, s.editor.backendState)
		} else {
			ext := ".ttf"
			if len(data) >= 4 {
				switch string(data[:4]) {
				case "ttcf":
					ext = ".ttc"
				case "OTTO":
					ext = ".otf"
				}
			}
			name := strings.TrimSpace(family)
			if name == "" {
				name = "Font"
			}
			sfnt := data
			sfntSum := sum
			if fixed, repaired, _, fixErr := basefont.FixDataForNative(sfnt, false); fixErr == nil && fixed && len(repaired) > 0 {
				sfnt = repaired
				sfntSum = [32]byte{}
			}
			var err error
			parsed, err = openFontResourceWithDigest(s.editor.backendState.fontResource(), FontFile{Name: name + ext, Data: sfnt}, index, sfntSum, true)
			if err != nil || parsed == nil {
				if err != nil {
					embedErr = err
				} else {
					embedErr = fmt.Errorf("empty font resource")
				}
			} else {
				parsedSum = sum
				if len(parsed.Data) != len(data) || unsafe.SliceData(parsed.Data) != unsafe.SliceData(data) {
					parsedSum = sha256.Sum256(parsed.Data)
				}
				metrics, embedErr = openFontMetricsFromResource(s.editor.backendState.font(), parsed, parsedSum, true)
			}
		}
		if embedErr == nil && parsed != nil && metrics != nil {
			if s.stage != nil {
				placeholder := fmt.Sprintf("__oox_font_%d", len(s.stage.fonts)+1)
				s.stage.fonts = append(s.stage.fonts, ooxStagedFont{
					placeholderID: placeholder,
					embedded:      true,
					fontKey:       ooxFontKey{hash: sum, index: index},
					parsed:        parsed,
					parsedSum:     parsedSum,
					metrics:       metrics,
				})
				imported := &ooxImportedFont{id: placeholder, metrics: metrics}
				s.fontsByTag[tag] = imported
				return imported, nil
			}
			id, addErr := s.editor.addFontResource(parsed, parsedSum)
			if addErr != nil {
				embedErr = addErr
			} else {
				s.editor.fontMetrics[id] = metrics
				imported := &ooxImportedFont{id: id, metrics: metrics}
				s.fontsByTag[tag] = imported
				return imported, nil
			}
		}
	}
	fam := strings.TrimSpace(family)
	if fam == "" {
		fam = "SimSun"
	}
	if embedErr != nil {
		s.report.Warnings = append(s.report.Warnings, Diagnostic{Element: "Font", Message: fmt.Sprintf("embed font %q failed, falling back to external font: %v", fam, embedErr)})
	}
	wBucket, effBold := ooxNormalizeFontWeightBucket(weight, bold)
	extKey := ooxExtFontKey{family: fam, weight: wBucket, bold: effBold, italic: italic}
	if cached, ok := s.fontsByExt[extKey]; ok {
		return cached, nil
	}
	if s.stage != nil {
		placeholder := fmt.Sprintf("__oox_font_%d", len(s.stage.fonts)+1)
		s.stage.fonts = append(s.stage.fonts, ooxStagedFont{
			placeholderID: placeholder,
			embedded:      false,
			extKey:        extKey,
		})
		imported := &ooxImportedFont{id: placeholder}
		s.fontsByExt[extKey] = imported
		return imported, nil
	}
	id, err := s.editor.addExternalFont(fam, fam, "", effBold, italic)
	if err != nil {
		return nil, err
	}
	imported := &ooxImportedFont{id: id}
	s.fontsByExt[extKey] = imported
	return imported, nil
}

// registerEncodedPNG 按内容摘要去重注册已编码PNG图像资源，工作协程侧完成结构验证后即刻释放decoded像素并走prepared快路
// 入参: ctx 取消上下文, pngBytes PNG字节, decoded 对应像素图
// 返回: string OFD媒体资源ID, error 注册错误
func (s *ooxImportSession) registerEncodedPNG(ctx context.Context, pngBytes []byte, decoded image.Image) (string, error) {
	pngSum := sha256.Sum256(pngBytes)
	if cached, ok := s.imagesByHash[pngSum]; ok {
		return cached.id, nil
	}
	w, h := 0, 0
	if decoded != nil {
		b := decoded.Bounds()
		w, h = b.Dx(), b.Dy()
	}
	if s.stage != nil {
		outFmt := ""
		stageDecoded := decoded
		if w > 0 && h > 0 && validateImageStructure(ctx, pngBytes, "png") == nil {
			outFmt = "png"
			stageDecoded = nil
		}
		placeholder := fmt.Sprintf("__oox_img_%d", len(s.stage.images)+1)
		s.stage.images = append(s.stage.images, ooxStagedImage{
			placeholderID: placeholder,
			pngSum:        pngSum,
			data:          pngBytes,
			decoded:       stageDecoded,
			outFormat:     outFmt,
			hasEffects:    true,
			w:             w,
			h:             h,
		})
		s.imagesByHash[pngSum] = ooxCachedImage{id: placeholder, w: w, h: h}
		return placeholder, nil
	}
	if w > 0 && h > 0 && validateImageStructure(ctx, pngBytes, "png") == nil {
		id, err := s.editor.addImage(ctx, pngBytes, image.Pt(w, h), "png", nil, pngSum, true)
		if err != nil {
			return "", err
		}
		s.imagesByHash[pngSum] = ooxCachedImage{id: id, w: w, h: h}
		return id, nil
	}
	id, err := s.editor.addDecodedImageContext(ctx, pngBytes, decoded)
	if err != nil {
		return "", err
	}
	s.imagesByHash[pngSum] = ooxCachedImage{id: id, w: w, h: h}
	return id, nil
}

// registerImageWithSize 按内容摘要去重注册图像资源并返回媒体资源ID与原始像素宽高，支持颜色特效、PNG/JPEG零损直嵌及SVG高分辨率无损PNG嵌入
// 入参: ctx 取消上下文, data 原始图像字节, format 格式标识, bounds 目标pt边界, eff 可选颜色特效
// 返回: string OFD媒体资源ID, int 像素宽, int 像素高, error 解码或注册错误
func (s *ooxImportSession) registerImageWithSize(ctx context.Context, data []byte, format string, bounds gfxgo.Rect, eff *ooxgo.SceneImageEffects) (string, int, int, error) {
	hasEffects := ooxHasImageColorEffects(eff)
	sum := sha256.Sum256(data)
	lowFmt := strings.ToLower(strings.TrimSpace(format))
	isSVG := lowFmt == "svg" || (lowFmt == "" && ooxIsSVGData(data))
	if !hasEffects {
		if cached, ok := s.imagesByHash[sum]; ok {
			if cached.w > 0 && cached.h > 0 {
				return cached.id, cached.w, cached.h, nil
			}
			return cached.id, 64, 64, nil
		}
		if !isSVG && s.shared != nil {
			rawDirect, outBytes, outFormat, pngSum, w, h, err := s.shared.prepareDirectImage(ctx, data, sum)
			if err != nil {
				return "", 0, 0, err
			}
			if s.stage != nil {
				placeholder := fmt.Sprintf("__oox_img_%d", len(s.stage.images)+1)
				s.stage.images = append(s.stage.images, ooxStagedImage{
					placeholderID: placeholder,
					origSum:       sum,
					pngSum:        pngSum,
					data:          outBytes,
					outFormat:     outFormat,
					rawDirect:     rawDirect,
					w:             w,
					h:             h,
				})
				s.imagesByHash[sum] = ooxCachedImage{id: placeholder, w: w, h: h}
				if pngSum != ([32]byte{}) {
					s.imagesByHash[pngSum] = ooxCachedImage{id: placeholder, w: w, h: h}
				}
				return placeholder, w, h, nil
			}
			var id string
			if rawDirect {
				id, err = s.editor.AddImageContext(ctx, outBytes)
			} else {
				id, err = s.editor.addImage(ctx, outBytes, image.Pt(w, h), outFormat, nil, pngSum, true)
			}
			if err != nil {
				return "", 0, 0, err
			}
			rec := ooxCachedImage{id: id, w: w, h: h}
			s.imagesByHash[sum] = rec
			if pngSum != ([32]byte{}) {
				s.imagesByHash[pngSum] = rec
			}
			return id, w, h, nil
		}
		jpegNeedNorm, _ := ooxJPEGNormalizeInfo(ctx, data)
		if !isSVG && ((baseimage.IsPNG(data) && !pngHasCICP(data)) || (baseimage.IsJPEG(data) && !jpegNeedNorm)) {
			if cfg, imgFmt, err := baseimage.DecodeConfigDataContext(ctx, data); err == nil && (imgFmt == "png" || imgFmt == "jpeg") && cfg.Width > 0 && cfg.Height > 0 && validateImageStructure(ctx, data, imgFmt) == nil {
				id, addErr := s.editor.AddImageContext(ctx, data)
				if addErr == nil {
					s.imagesByHash[sum] = ooxCachedImage{id: id, w: cfg.Width, h: cfg.Height}
					return id, cfg.Width, cfg.Height, nil
				}
			}
		}
	}
	if (isSVG || hasEffects) && s.shared != nil {
		rKey := ooxSharedRenderedImgKey{
			origSum: sum,
			isSVG:   isSVG,
			dpiQ:    int(math.Round(s.fallbackRasterDPI() * 10)),
			effSum:  ooxImageEffectsFingerprint(eff),
		}
		if isSVG {
			rKey.wQ = int(math.Round(bounds.Width() * 10))
			rKey.hQ = int(math.Round(bounds.Height() * 10))
		}
		pngBytes, pngSum, w, h, sErr := s.shared.prepareRenderedImage(ctx, rKey, func() ([]byte, [32]byte, int, int, error) {
			var dec image.Image
			if isSVG {
				scene, vb, ok, err := s.parseSVGScene(ctx, data)
				if err != nil || !ok {
					return nil, [32]byte{}, 0, 0, err
				}
				wPt, hPt := bounds.Width(), bounds.Height()
				if wPt <= 0 || hPt <= 0 {
					wPt, hPt = vb.Width(), vb.Height()
				}
				rgba, err := s.rasterizeSVGScene(ctx, scene, vb, wPt, hPt)
				if err != nil || rgba == nil {
					return nil, [32]byte{}, 0, 0, err
				}
				dec = rgba
			} else {
				img, _, err := baseimage.DecodePixelsContext(ctx, data)
				if err != nil {
					return nil, [32]byte{}, 0, 0, err
				}
				if baseimage.IsJPEG(data) {
					if ori, _, _ := ooxDirectInspectJPEG(data); ori >= 2 && ori <= 8 {
						img = ooxApplyExifOrientation(img, ori)
					}
				}
				dec = img
			}
			if hasEffects {
				var effErr error
				dec, effErr = ooxApplyImageColorEffectsContext(ctx, dec, eff)
				if effErr != nil {
					return nil, [32]byte{}, 0, 0, effErr
				}
			}
			var pngBuf bytes.Buffer
			if err := encodePDFPNGInspectContext(ctx, &pngBuf, dec, pdfInspectImage(dec), 1, 3, false); err != nil {
				return nil, [32]byte{}, 0, 0, err
			}
			out := pngBuf.Bytes()
			b := dec.Bounds()
			if err := validateImageStructure(ctx, out, "png"); err != nil {
				return nil, [32]byte{}, 0, 0, err
			}
			return out, sha256.Sum256(out), b.Dx(), b.Dy(), nil
		})
		if sErr != nil {
			return "", 0, 0, sErr
		}
		if len(pngBytes) == 0 || w <= 0 || h <= 0 {
			return "", 0, 0, nil
		}
		if cached, ok := s.imagesByHash[pngSum]; ok {
			return cached.id, w, h, nil
		}
		if s.stage != nil {
			placeholder := fmt.Sprintf("__oox_img_%d", len(s.stage.images)+1)
			s.stage.images = append(s.stage.images, ooxStagedImage{
				placeholderID: placeholder,
				pngSum:        pngSum,
				data:          pngBytes,
				outFormat:     "png",
				hasEffects:    true,
				w:             w,
				h:             h,
			})
			s.imagesByHash[pngSum] = ooxCachedImage{id: placeholder, w: w, h: h}
			return placeholder, w, h, nil
		}
		id, err := s.editor.addImage(ctx, pngBytes, image.Pt(w, h), "png", nil, pngSum, true)
		if err != nil {
			return "", 0, 0, err
		}
		s.imagesByHash[pngSum] = ooxCachedImage{id: id, w: w, h: h}
		return id, w, h, nil
	}
	var decoded image.Image
	if isSVG {
		scene, vb, ok, err := s.parseSVGScene(ctx, data)
		if err != nil || !ok {
			return "", 0, 0, err
		}
		wPt, hPt := bounds.Width(), bounds.Height()
		if wPt <= 0 || hPt <= 0 {
			wPt, hPt = vb.Width(), vb.Height()
		}
		rgba, err := s.rasterizeSVGScene(ctx, scene, vb, wPt, hPt)
		if err != nil || rgba == nil {
			return "", 0, 0, err
		}
		decoded = rgba
	} else {
		img, _, err := baseimage.DecodePixelsContext(ctx, data)
		if err != nil {
			return "", 0, 0, err
		}
		if baseimage.IsJPEG(data) {
			if ori, _, _ := ooxDirectInspectJPEG(data); ori >= 2 && ori <= 8 {
				img = ooxApplyExifOrientation(img, ori)
			}
		}
		decoded = img
	}
	if hasEffects {
		var effErr error
		decoded, effErr = ooxApplyImageColorEffectsContext(ctx, decoded, eff)
		if effErr != nil {
			return "", 0, 0, effErr
		}
	}
	var pngBuf bytes.Buffer
	if err := encodePDFPNGInspectContext(ctx, &pngBuf, decoded, pdfInspectImage(decoded), 1, 3, false); err != nil {
		return "", 0, 0, err
	}
	pngBytes := pngBuf.Bytes()
	id, err := s.registerEncodedPNG(ctx, pngBytes, decoded)
	if err != nil {
		return "", 0, 0, err
	}
	b := decoded.Bounds()
	if !hasEffects {
		s.imagesByHash[sum] = ooxCachedImage{id: id, w: b.Dx(), h: b.Dy()}
	}
	return id, b.Dx(), b.Dy(), nil
}

// resolvePendingLink 将内部锚点、单元格引用、零基页内跳转或外部URI统一解析为带精确坐标的OFD待写链接项
// 入参: box 链接热区(mm), rawURI 原始URI或锚点, targetPage 场景给定的零基全局页索引(<0表示外部链接或无目标页), targetYPt 可选目标页纵坐标pt
// 返回: ooxPendingLink 解析结果, bool 是否为有效链接
func (s *ooxImportSession) resolvePendingLink(box Box, rawURI string, targetPage int, targetYPt float64) (ooxPendingLink, bool) {
	if !xpsBoxFinite(box) {
		return ooxPendingLink{}, false
	}
	uri := strings.TrimSpace(rawURI)
	if strings.HasPrefix(uri, "#") {
		anchor := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(uri, "#")))
		if dest, ok := s.bookmarkDests[anchor]; ok && dest.localPage >= 0 && dest.localPage < len(s.pageIDs) {
			return ooxPendingLink{
				box:          box,
				targetPage:   dest.localPage,
				targetLeftMM: dest.leftMM,
				targetTopMM:  dest.topMM,
				hasTargetPos: dest.hasPos,
			}, true
		}
		if shName, row, col, okRef := ooxParseXLSXDefinedNameRef(strings.TrimPrefix(uri, "#")); okRef {
			cellKey := strings.ToLower(strings.TrimSpace(shName)) + "!" + strings.ToLower(ooxExcelColName(col)+strconv.Itoa(row+1))
			if dest, ok := s.bookmarkDests[cellKey]; ok && dest.localPage >= 0 && dest.localPage < len(s.pageIDs) {
				return ooxPendingLink{
					box:          box,
					targetPage:   dest.localPage,
					targetLeftMM: dest.leftMM,
					targetTopMM:  dest.topMM,
					hasTargetPos: dest.hasPos,
				}, true
			}
		}
	}
	isExternalWebURI := false
	if uri != "" && !strings.HasPrefix(uri, "#") {
		if u, uErr := url.Parse(uri); uErr == nil {
			switch strings.ToLower(u.Scheme) {
			case "http", "https", "mailto", "ftp", "ftps", "tel", "file":
				isExternalWebURI = true
			}
		}
	}
	if targetPage >= 0 && !isExternalWebURI {
		if mapped, ok := s.globalToLocal[targetPage]; ok {
			pl := ooxPendingLink{box: box, targetPage: mapped, hasTargetPos: true}
			if finite(targetYPt) && targetYPt > 0 {
				pl.targetTopMM = targetYPt * ooxMMPerPt
			} else if dest, okFirst := s.pageFirstDest[mapped]; okFirst {
				pl.targetLeftMM = dest.leftMM
				pl.targetTopMM = dest.topMM
			}
			return pl, true
		}
		return ooxPendingLink{}, false
	}
	if uri != "" && !strings.HasPrefix(uri, "#") {
		return ooxPendingLink{box: box, uri: uri, targetPage: -1}, true
	}
	return ooxPendingLink{}, false
}

// commitPageLinks 去重并将当前页收集的超链接及内部书签跳转批量写入标准OFD LinkAnnotation注解
// 入参: ctx 取消上下文, targetIdx 编辑器目标页下标, rawLinks 原始链接列表
// 返回: error 注解写入错误
func (s *ooxImportSession) commitPageLinks(ctx context.Context, targetIdx int, rawLinks []ooxPendingLink) error {
	type linkKey struct {
		uri        string
		targetPage int
		x, y, w, h int
	}
	seen := make(map[linkKey]bool, len(rawLinks))
	var grouped []byte
	count := 0
	if err := s.editor.prepareSourceIDsContext(ctx); err != nil {
		return err
	}
	for _, item := range rawLinks {
		if !xpsBoxFinite(item.box) {
			continue
		}
		key := linkKey{
			uri:        item.uri,
			targetPage: item.targetPage,
			x:          int(math.Round(item.box.X * 10)),
			y:          int(math.Round(item.box.Y * 10)),
			w:          int(math.Round(item.box.W * 10)),
			h:          int(math.Round(item.box.H * 10)),
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		var target AnnotationLink
		if item.targetPage >= 0 && item.targetPage < len(s.pageIDs) {
			leftMM := max(item.targetLeftMM, 0.0)
			topMM := max(item.targetTopMM, 0.0)
			if item.targetPage < len(s.editor.pages) {
				if pg, pErr := ParseBox(s.editor.pages[item.targetPage].Area.PhysicalBox); pErr == nil && pg.W > 0 && pg.H > 0 {
					leftMM = min(leftMM, pg.W)
					topMM = min(topMM, pg.H)
				}
			}
			target.Dest = &Dest{Type: "XYZ", PageID: s.pageIDs[item.targetPage], Left: &leftMM, Top: &topMM}
		} else if item.uri != "" {
			if u, uErr := url.Parse(item.uri); uErr != nil || (u.Scheme == "" && !strings.HasPrefix(item.uri, "//")) {
				continue
			}
			target.URI = &URI{URI: item.uri}
		} else {
			continue
		}
		annot, err := buildLinkAnnotation(LinkAnnotation{Box: item.box, Target: target, Creator: ofdCreator})
		if err != nil {
			continue
		}
		_, data, err := s.editor.prepareAnnotation(targetIdx, annot)
		if err != nil {
			return err
		}
		grouped = append(grouped, bytes.TrimPrefix(data, []byte(xml.Header))...)
		count++
	}
	if count == 0 {
		return nil
	}
	if err := s.editor.appendPageAnnotations(ctx, []int{targetIdx}, [][]byte{grouped}, true); err != nil {
		return err
	}
	s.report.Links += count
	return nil
}

// filterValidPendingTables 按当前编辑器有效页面ID过滤并重定位暂存表格元数据，跳过已删除页面并更新移动后的页下标
// 入参: items 待提交表格标引列表
// 返回: []tableMetadataItem 校验过滤后的有效表格标引列表
func (s *ooxImportSession) filterValidPendingTables(items []tableMetadataItem) []tableMetadataItem {
	if s == nil || s.editor == nil || len(items) == 0 {
		return nil
	}
	pageIndexByID := make(map[string]int, len(s.editor.pages))
	for i := range s.editor.pages {
		if id := s.editor.pages[i].ID; id != "" {
			pageIndexByID[id] = i
		}
	}
	valid := make([]tableMetadataItem, 0, len(items))
	for _, it := range items {
		if it.scopeID != "" {
			curIdx, ok := pageIndexByID[it.scopeID]
			if !ok {
				continue
			}
			it.page = curIdx
			valid = append(valid, it)
			continue
		}
		if it.page < 0 || it.page >= len(s.editor.pages) {
			continue
		}
		it.scopeID = s.editor.pages[it.page].ID
		valid = append(valid, it)
	}
	return valid
}

// commitPageTables 将ViewPageScene内预构建完成的表格元数据批量写入标准OFDGo.Table语义标引
// 入参: ctx 取消上下文, targetIdx 编辑器目标页下标, staged 预构建表格列表, prevCount 本页原有对象数, objTableIdx 新增对象对应的表格索引
// 返回: error 标引编码或提交错误
func (s *ooxImportSession) commitPageTables(ctx context.Context, targetIdx int, staged []ooxStagedTable, prevCount int, objTableIdx []int) error {
	if len(staged) == 0 || targetIdx < 0 || targetIdx >= len(s.editor.pages) {
		return nil
	}
	pageID := s.editor.pages[targetIdx].ID
	layers := s.editor.pages[targetIdx].Content.Layer
	if len(layers) == 0 {
		return nil
	}
	pageObjs := layers[0].Objects
	idsByTable := make([][]string, len(staged))
	seenObj := make(map[string]bool)
	for i, tidx := range objTableIdx {
		if tidx < 0 || tidx >= len(staged) {
			continue
		}
		pos := prevCount + i
		if pos < 0 || pos >= len(pageObjs) {
			continue
		}
		oid := editorObjectID(pageObjs[pos])
		if oid == "" || seenObj[oid] {
			continue
		}
		seenObj[oid] = true
		idsByTable[tidx] = append(idsByTable[tidx], oid)
	}
	var items []tableMetadataItem
	for ti, st := range staged {
		if !st.valid || len(idsByTable[ti]) == 0 {
			continue
		}
		masters := tableMasterCoords(st.table)
		if len(masters) == 0 {
			continue
		}
		anchors := make([][]int, len(masters))
		for mi, coord := range masters {
			nRuns := len(st.table.Cells[coord.row][coord.col].Content.Runs)
			if nRuns > 0 {
				anchors[mi] = make([]int, nRuns)
			}
		}
		joinedIDs := strings.Join(idsByTable[ti], ",")
		h := sha256.New()
		_, _ = io.WriteString(h, "oox-table:")
		if pageID != "" {
			_, _ = io.WriteString(h, pageID)
		} else {
			var numBuf [24]byte
			_, _ = h.Write(strconv.AppendInt(numBuf[:0], int64(targetIdx), 10))
		}
		_, _ = h.Write([]byte{':'})
		_, _ = io.WriteString(h, st.id)
		_, _ = h.Write([]byte{':'})
		_, _ = io.WriteString(h, joinedIDs)
		var digestSum [32]byte
		h.Sum(digestSum[:0])
		meta := tableMetadata{
			Version: 1,
			Value:   st.table,
			Frame:   st.frame,
			Extent:  st.frame,
			Offset:  [2]float64{0, 0},
			Anchors: anchors,
			Digest:  hex.EncodeToString(digestSum[:]),
		}
		payload, err := json.Marshal(meta)
		if err != nil {
			continue
		}
		items = append(items, tableMetadataItem{
			page:    targetIdx,
			scopeID: pageID,
			id:      joinedIDs,
			payload: payload,
		})
	}
	if len(items) == 0 {
		return nil
	}
	if s.deferTableCommit {
		s.pendingTables = append(s.pendingTables, items...)
		return nil
	}
	if len(s.pendingTables) > 0 {
		all := make([]tableMetadataItem, 0, len(s.pendingTables)+len(items))
		all = append(all, s.pendingTables...)
		all = append(all, items...)
		valid := s.filterValidPendingTables(all)
		if len(valid) > 0 {
			if err := s.editor.appendTableAggregateMetadataBatch(ctx, -1, valid); err != nil {
				return err
			}
		}
		s.pendingTables = nil
		return nil
	}
	return s.editor.appendTableAggregateMetadataBatch(ctx, targetIdx, items)
}

// flushPendingTables 将批量导入期间暂存的跨页表格标引按稳定scopeID校验后单次聚合提交至Tags/Table.xml，消除逐页重复拼接开销与增删页错位风险
// 入参: ctx 取消上下文
// 返回: error 聚合写入或取消错误
func (s *ooxImportSession) flushPendingTables(ctx context.Context) error {
	if s == nil || s.editor == nil || len(s.pendingTables) == 0 {
		return nil
	}
	items := s.pendingTables
	valid := s.filterValidPendingTables(items)
	s.pendingTables = nil
	if len(valid) == 0 {
		return nil
	}
	if err := s.editor.appendTableAggregateMetadataBatch(ctx, -1, valid); err != nil {
		s.pendingTables = valid
		return err
	}
	return nil
}

// takeEditor 转换指定就绪页并将OOXML导入会话挂接为编辑器的按需懒加载后备源
// 入参: ctx 取消上下文, readyPages 立即转换的零基页码列表
// 返回: *Editor 可编辑文档, error 转换或会话错误
func (s *ooxImportSession) takeEditor(ctx context.Context, readyPages []int) (*Editor, error) {
	if s.ooxReader == nil {
		return nil, fmt.Errorf("Office import is closed")
	}
	if s.finished || s.transferred || s.editor == nil {
		return nil, fmt.Errorf("Office import is finished")
	}
	if s.err != nil {
		return nil, s.err
	}
	if len(readyPages) > 0 {
		if err := s.convertPages(ctx, readyPages); err != nil {
			return nil, err
		}
	}
	if err := s.flushPendingTables(ctx); err != nil {
		return nil, err
	}
	editor := s.editor
	sourceByID := make(map[string]int, len(s.pageIDs))
	for i, id := range s.pageIDs {
		if id != "" {
			sourceByID[id] = i
		}
	}
	s.transferred = true
	if !s.hasPendingWork() {
		s.finished = true
		_ = s.Close()
		return editor, nil
	}
	editor.attachPendingImport(&editorPendingImport{
		session:        s,
		lazy:           s,
		sourcePageByID: sourceByID,
		baseRevision:   editor.revision,
	})
	editor.syncPendingReadySeq()
	return editor, nil
}

// hasPendingWork 判断已移交的OOXML导入会话是否仍有未转换页面
// 返回: bool 是否仍有待转换页面
func (s *ooxImportSession) hasPendingWork() bool {
	if s == nil || s.ooxReader == nil || s.finished {
		return false
	}
	for i := range s.ready {
		if !s.ready[i] && (!s.transferred || s.editorPageIndex(i) >= 0) {
			return true
		}
	}
	return false
}

// materializePage 按需转换单个尚未转换的Office源页面
// 入参: ctx 取消上下文, sourceIndex 零基源页索引
// 返回: error 转换错误
func (s *ooxImportSession) materializePage(ctx context.Context, sourceIndex int) error {
	if s == nil || s.ooxReader == nil || s.finished || sourceIndex < 0 || sourceIndex >= len(s.ready) || s.ready[sourceIndex] {
		return nil
	}
	return s.ConvertPage(ctx, sourceIndex)
}

// materializePages 批量按需转换多个尚未转换的Office源页面
// 入参: ctx 取消上下文, sourceIndices 零基源页索引列表
// 返回: error 转换错误
func (s *ooxImportSession) materializePages(ctx context.Context, sourceIndices []int) error {
	if s == nil || s.ooxReader == nil || s.finished {
		return nil
	}
	pending := make([]int, 0, len(sourceIndices))
	for _, idx := range sourceIndices {
		if idx >= 0 && idx < len(s.ready) && !s.ready[idx] {
			if s.editorPageIndex(idx) < 0 {
				s.ready[idx] = true
				continue
			}
			pending = append(pending, idx)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	return s.convertPagesBatch(ctx, pending)
}

// ensurePendingNavigation OOXML大纲与元数据在打开阶段已完成解析，直接检查取消状态
// 入参: ctx 取消上下文
// 返回: error 取消错误
func (s *ooxImportSession) ensurePendingNavigation(ctx context.Context) error {
	return ctx.Err()
}

// stepPending 按单页粒度推进懒加载编辑态的OOXML转换
// 入参: ctx 取消上下文
// 返回: bool 是否全部完成, error 转换错误
func (s *ooxImportSession) stepPending(ctx context.Context) (bool, error) {
	if s == nil || s.ooxReader == nil || s.finished {
		return true, nil
	}
	for i := range s.ready {
		if !s.ready[i] {
			if s.editorPageIndex(i) < 0 {
				s.ready[i] = true
				continue
			}
			if err := s.ConvertPage(ctx, i); err != nil {
				return false, err
			}
			return !s.hasPendingWork(), nil
		}
	}
	return true, nil
}

// completePending 补齐全部剩余未删除Office页面并标记会话完成
// 入参: ctx 取消上下文, _ 忽略保留标志
// 返回: error 转换错误
func (s *ooxImportSession) completePending(ctx context.Context, _ bool) error {
	if s == nil || s.ooxReader == nil || s.finished {
		return nil
	}
	if s.err != nil {
		return s.err
	}
	pending := make([]int, 0, len(s.ready))
	for i := range s.ready {
		if !s.ready[i] {
			if s.editorPageIndex(i) < 0 {
				s.ready[i] = true
				continue
			}
			pending = append(pending, i)
		}
	}
	if len(pending) > 0 {
		if err := s.convertPagesBatch(ctx, pending); err != nil {
			return err
		}
	}
	s.finished = true
	return nil
}

// collectObjectURILinks 单遍提取叶图元上的CLICK+URI动作热区，遇自定义区域或相对基址时标记回退精确链接提取
// 入参: actions 对象动作切片, boundary 对象边界串, state 继承渲染状态
func (c *ooxPageCollector) collectObjectURILinks(actions []Action, boundary string, state RenderState) {
	if c.preloadedLinks || c.needExactLinks || len(actions) == 0 {
		return
	}
	hasClickURI := false
	for _, act := range actions {
		if act.Event == "CLICK" {
			if act.Goto != nil || act.GotoA != nil {
				c.needExactLinks = true
				return
			}
			if act.URI != nil {
				if act.Region != nil {
					c.needExactLinks = true
					return
				}
				if strings.TrimSpace(resolveActionURI(URI{URI: strings.TrimSpace(act.URI.URI), Base: strings.TrimSpace(act.URI.Base)})) != "" {
					hasClickURI = true
				}
			}
		}
	}
	if !hasClickURI {
		return
	}
	if c.pageBox.X != 0 || c.pageBox.Y != 0 {
		c.needExactLinks = true
		return
	}
	box, err := ParseBox(boundary)
	if err != nil || box.W <= 0 || box.H <= 0 {
		return
	}
	placement, _ := renderObjectMatrix(boundary, IdentityMatrix(), state)
	linkBox := placement.TransformBox(Box{W: box.W, H: box.H})
	if linkBox.W <= 0 || linkBox.H <= 0 {
		return
	}
	rectPt := gfxgo.RectXYWH((linkBox.X-c.pageBox.X)*ooxPtPerMM, (linkBox.Y-c.pageBox.Y)*ooxPtPerMM, linkBox.W*ooxPtPerMM, linkBox.H*ooxPtPerMM)
	for _, act := range actions {
		if act.Event == "CLICK" && act.URI != nil {
			if uri := strings.TrimSpace(resolveActionURI(URI{URI: strings.TrimSpace(act.URI.URI), Base: strings.TrimSpace(act.URI.Base)})); uri != "" {
				c.links = append(c.links, PageLink{URI: uri, Target: act.URI.Target, Box: linkBox})
				c.linksPt = append(c.linksPt, ooxLinkPt{uri: uri, rect: rectPt})
			}
		}
	}
}

// DrawObject 按绘制顺序消费OFD叶图元并提取文字、矢量路径、图像与点击超链接热区
// 入参: object OFD图形对象, state 继承的渲染状态
// 返回: error 提取错误
func (c *ooxPageCollector) DrawObject(object *GraphicObject, state RenderState) error {
	if state.Hidden || object == nil {
		return nil
	}
	switch object.Type {
	case "TextObject":
		if object.TextObject != nil {
			c.collectObjectURILinks(object.TextObject.Actions, object.TextObject.Boundary, state)
			c.collectTextObject(*object.TextObject, state)
		}
	case "PathObject":
		if object.PathObject != nil {
			c.collectObjectURILinks(object.PathObject.Actions, object.PathObject.Boundary, state)
			c.collectPathObject(*object.PathObject, state)
		}
	case "ImageObject":
		if object.ImageObject != nil {
			c.collectObjectURILinks(object.ImageObject.Actions, object.ImageObject.Boundary, state)
			return c.collectImageObject(*object.ImageObject, state)
		}
	}
	return nil
}

// DrawStamp 提取签章外观图像并将普通位图、国标OFD矢量与带裁剪签章统一接入有界单飞签章缓存
// 入参: stamp 印章描述
// 返回: error 取消或单飞错误
func (c *ooxPageCollector) DrawStamp(stamp Stamp) error {
	if len(stamp.Data) == 0 || stamp.Box.W <= 0 || stamp.Box.H <= 0 {
		return nil
	}
	visible := stamp.Bounds()
	if !finite(visible.W) || !finite(visible.H) || visible.W <= 0 || visible.H <= 0 {
		return nil
	}
	var data []byte
	var format string
	compat := c.renderer.compatibility.Normalize()
	isDirectBitmap := stamp.Clip == nil && !compat.transparentStampBackground() && compat.stampAlphaByte() == 255 && (baseimage.IsPNG(stamp.Data) || baseimage.IsJPEG(stamp.Data))
	comp := c.renderer.Compression()
	var stampKey ooxExportStampKey
	var stampCall *ooxExportStampCall
	stampOwner := false
	effDPI := int(math.Round(ooxRasterDPIForCompression(comp, ooxStampRasterDPI)))
	if c.exportCache != nil {
		stampKey = ooxExportStampKey{
			digest:      pdfFastDigest32(stamp.Data),
			wBits:       math.Float64bits(visible.W),
			hBits:       math.Float64bits(visible.H),
			dpi:         effDPI,
			compMode:    comp.Mode,
			compLevel:   comp.Level,
			compQuality: comp.ImageQuality(),
			compDPI:     comp.ImageDPI(),
			direct:      isDirectBitmap,
			compat:      compat,
		}
		if stamp.Clip != nil {
			stampKey.hasClip = true
			stampKey.cxBits = math.Float64bits(stamp.Clip.X)
			stampKey.cyBits = math.Float64bits(stamp.Clip.Y)
			stampKey.cwBits = math.Float64bits(stamp.Clip.W)
			stampKey.chBits = math.Float64bits(stamp.Clip.H)
		}
		c.exportCache.stampsMu.Lock()
		if cached, hit := c.exportCache.stamps[stampKey]; hit && len(cached.data) > 0 {
			data = cached.data
			format = cached.format
		} else if existing, ok := c.exportCache.stampsInflight[stampKey]; ok {
			stampCall = existing
		} else {
			if c.exportCache.stampsInflight == nil {
				c.exportCache.stampsInflight = make(map[ooxExportStampKey]*ooxExportStampCall)
			}
			stampCall = &ooxExportStampCall{done: make(chan struct{})}
			c.exportCache.stampsInflight[stampKey] = stampCall
			stampOwner = true
		}
		c.exportCache.stampsMu.Unlock()
		if stampCall != nil && !stampOwner {
			ctx := c.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			select {
			case <-stampCall.done:
				if stampCall.err != nil {
					return stampCall.err
				}
				if len(stampCall.data) > 0 {
					data = stampCall.data
					format = stampCall.format
				}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	stampDone := false
	if stampOwner {
		defer func() {
			if !stampDone {
				if rv := recover(); rv != nil {
					stampCall.err = fmt.Errorf("stamp rasterize panic: %v", rv)
					c.exportCache.stampsMu.Lock()
					delete(c.exportCache.stampsInflight, stampKey)
					c.exportCache.stampsMu.Unlock()
					close(stampCall.done)
					panic(rv)
				}
				c.exportCache.stampsMu.Lock()
				delete(c.exportCache.stampsInflight, stampKey)
				c.exportCache.stampsMu.Unlock()
				close(stampCall.done)
			}
		}()
	}
	if len(data) == 0 && (c.exportCache == nil || stampOwner) {
		var builtData []byte
		var builtFmt string
		var buildErr error
		if isDirectBitmap {
			boundsPt := gfxgo.RectXYWH((visible.X-c.pageBox.X)*ooxPtPerMM, (visible.Y-c.pageBox.Y)*ooxPtPerMM, visible.W*ooxPtPerMM, visible.H*ooxPtPerMM)
			rawFmt := "png"
			if baseimage.IsJPEG(stamp.Data) {
				rawFmt = "jpeg"
			}
			if enc, outFmt, ok := ooxEncodeExportImage(c.ctx, nil, stamp.Data, rawFmt, boundsPt, comp, rawFmt == "jpeg"); ok && len(enc) > 0 {
				builtData, builtFmt = enc, outFmt
			} else {
				builtData, builtFmt = stamp.Data, rawFmt
			}
		} else {
			builtData, buildErr = c.rasterizeStamp(stamp, visible)
			builtFmt = "png"
		}
		if stampOwner {
			c.exportCache.stampsMu.Lock()
			if buildErr == nil && len(builtData) > 0 {
				stampCall.data = builtData
				stampCall.format = builtFmt
				c.exportCache.putStampLocked(stampKey, ooxExportImageEntry{data: builtData, format: builtFmt, ok: true})
			} else if c.ctx != nil && c.ctx.Err() != nil {
				stampCall.err = c.ctx.Err()
			}
			delete(c.exportCache.stampsInflight, stampKey)
			c.exportCache.stampsMu.Unlock()
			stampDone = true
			close(stampCall.done)
		}
		if buildErr != nil {
			if c.ctx != nil && c.ctx.Err() != nil {
				return c.ctx.Err()
			}
			return nil
		}
		if len(builtData) == 0 {
			return nil
		}
		data, format = builtData, builtFmt
	}
	if len(data) == 0 {
		return nil
	}
	bounds := gfxgo.RectXYWH((visible.X-c.pageBox.X)*ooxPtPerMM, (visible.Y-c.pageBox.Y)*ooxPtPerMM, visible.W*ooxPtPerMM, visible.H*ooxPtPerMM)
	c.order++
	c.images = append(c.images, ooxExtractedImage{
		bounds:  bounds,
		data:    data,
		format:  format,
		isStamp: true,
		order:   c.order,
	})
	return nil
}

// rasterizeStamp 构造透明背景单页子渲染器，将国标OFD矢量签章或带裁剪印章按高分辨率渲染为透明PNG
// 入参: stamp 印章描述, visible 可见区域毫米框
// 返回: []byte 透明PNG字节, error 渲染错误
func (c *ooxPageCollector) rasterizeStamp(stamp Stamp, visible Box) ([]byte, error) {
	if c.renderer == nil {
		return nil, fmt.Errorf("renderer is nil")
	}
	ctx := c.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dpi := ooxRasterDPIForCompression(c.renderer.Compression(), ooxStampRasterDPI)
	wPx, hPx := math.Ceil(visible.W*dpi/25.4), math.Ceil(visible.H*dpi/25.4)
	if !finite(wPx) || !finite(hPx) || wPx <= 0 || hPx <= 0 {
		return nil, fmt.Errorf("invalid stamp dimensions")
	}
	preview := stamp
	preview.Type = strings.ToLower(strings.TrimSpace(stamp.Type))
	if preview.Type == "" {
		if mediaType, mediaData := probeSealMedia(stamp.Data); mediaType != "" {
			preview.Type = mediaType
			if len(mediaData) > 0 {
				preview.Data = mediaData
			}
		}
	}
	preview.Box = Box{X: stamp.Box.X - visible.X, Y: stamp.Box.Y - visible.Y, W: stamp.Box.W, H: stamp.Box.H}
	if stamp.Clip != nil {
		clip := *stamp.Clip
		preview.Clip = &clip
	}
	var rt *Runtime
	if c.renderer.reader != nil {
		rt = c.renderer.reader.runtime
	}
	subReader := &Reader{
		stamps:           map[string][]Stamp{"1": {preview}},
		sigIndexLoaded:   true,
		pageStampsLoaded: map[string]bool{"1": true},
		runtime:          rt,
		compatibility:    c.renderer.Compatibility(),
	}
	page := &PageContent{
		ID:   "1",
		Area: PageArea{PhysicalBox: fmt.Sprintf("0 0 %s %s", ofdNumber(visible.W), ofdNumber(visible.H))},
	}
	fontDirs, fontFS := c.renderer.FontSources()
	subOpts := []RendererOption{
		WithDPI(dpi),
		WithTransparentBackground(true),
		WithRenderCompatibility(c.renderer.Compatibility()),
		withBackendState(c.renderer.backendState),
	}
	if len(fontDirs) > 0 {
		subOpts = append(subOpts, WithFontDirs(fontDirs...))
	}
	if len(fontFS) > 0 {
		subOpts = append(subOpts, WithFontFS(fontFS...))
	}
	subRenderer := NewRenderer(subReader, subOpts...)
	defer subRenderer.Close()
	var buf bytes.Buffer
	if err := subRenderer.RenderToPNGContext(WithPNGCompressionLevel(ctx, c.renderer.Compression().pngLevel()), page, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// supportsClipRect 启用WalkPageContext的轴对齐矩形裁剪快路径
// 返回: bool 恒为true
func (c *ooxPageCollector) supportsClipRect() bool {
	return true
}

// effectiveClipRectPt 合并RenderState与对象自身Clips裁剪区并转换为页面pt轴对齐包围框
// 入参: state 继承渲染状态, objClips 对象自身裁剪, boundary 对象Boundary字符串, local 对象CTM矩阵
// 返回: gfxgo.Rect 有效裁剪矩形pt, bool 是否存在裁剪, bool 是否被完全裁剪为空
func (c *ooxPageCollector) effectiveClipRectPt(state RenderState, objClips *Clips, boundary string, local Matrix) (gfxgo.Rect, bool, bool) {
	rect, hasClip, empty, _ := c.effectiveClipRectPtWithPath(state, objClips, boundary, local)
	return rect, hasClip, empty
}

// effectiveClipRectPtWithPath 单次执行geom.Clip同时返回页面pt裁剪包围盒与已解析的对象裁剪路径
// 入参: state 继承渲染状态, objClips 对象自身裁剪, boundary 对象Boundary字符串, local 对象CTM矩阵
// 返回: gfxgo.Rect 有效裁剪矩形pt, bool 是否存在裁剪, bool 是否被完全裁剪为空, *GeometryPath 对象自身裁剪路径
func (c *ooxPageCollector) effectiveClipRectPtWithPath(state RenderState, objClips *Clips, boundary string, local Matrix) (gfxgo.Rect, bool, bool, *GeometryPath) {
	if state.clipEmpty() {
		return gfxgo.Rect{}, true, true, nil
	}
	hasClip := false
	var clipMM Box
	intersectMM := func(b Box) bool {
		if b.W <= 0 || b.H <= 0 {
			return false
		}
		if !hasClip {
			clipMM = b
			hasClip = true
			return true
		}
		x0 := max(clipMM.X, b.X)
		y0 := max(clipMM.Y, b.Y)
		x1 := min(clipMM.X+clipMM.W, b.X+b.W)
		y1 := min(clipMM.Y+clipMM.H, b.Y+b.H)
		if x1 <= x0 || y1 <= y0 {
			return false
		}
		clipMM = Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
		return true
	}
	if state.HasClipRect {
		if !intersectMM(state.ClipRect) {
			return gfxgo.Rect{}, true, true, nil
		}
	} else if state.Clip != nil {
		if len(*state.Clip) == 0 {
			return gfxgo.Rect{}, true, true, nil
		}
		if geom, err := c.renderer.Geometry(); err == nil {
			if b, bErr := geom.Bounds(*state.Clip); bErr == nil {
				if !intersectMM(b) {
					return gfxgo.Rect{}, true, true, nil
				}
			}
		}
	}
	var objClipPath *GeometryPath
	if objClips != nil && len(objClips.Clip) > 0 {
		useObjMat := objClips.usesObjectMatrix()
		if !useObjMat && local.a > 2.0 && local.d > 2.0 && math.Abs(local.b) < 1e-4 && math.Abs(local.c) < 1e-4 {
			for _, cl := range objClips.Clip {
				for _, ar := range cl.Area {
					if ar.CTM == "" {
						continue
					}
					am := NewMatrix(ar.CTM)
					if math.Abs(am.a*local.a-1.0) <= 0.05 && math.Abs(am.d*local.d-1.0) <= 0.05 && math.Abs(am.b) < 1e-4 && math.Abs(am.c) < 1e-4 {
						useObjMat = true
						break
					}
				}
				if useObjMat {
					break
				}
			}
		}
		clipMat, _ := renderObjectMatrix(boundary, IdentityMatrix(), state)
		if useObjMat {
			clipMat, _ = renderObjectMatrix(boundary, local, state)
		}
		if geom, err := c.renderer.Geometry(); err == nil {
			if gp, cErr := geom.Clip(c.renderer, objClips, clipMat, nil); cErr == nil && gp != nil {
				if len(*gp) == 0 {
					return gfxgo.Rect{}, true, true, nil
				}
				objClipPath = gp
				if b, bErr := geom.Bounds(*gp); bErr == nil {
					if !intersectMM(b) {
						return gfxgo.Rect{}, true, true, nil
					}
				}
			}
		}
	}
	if !hasClip {
		return gfxgo.Rect{}, false, false, objClipPath
	}
	return gfxgo.RectXYWH((clipMM.X-c.pageBox.X)*ooxPtPerMM, (clipMM.Y-c.pageBox.Y)*ooxPtPerMM, clipMM.W*ooxPtPerMM, clipMM.H*ooxPtPerMM), true, false, objClipPath
}

// resolveStyle 结合OFD DrawParam继承链解析对象有效填充、描边与线宽样式
// 入参: object 路径样式载体, defaults 继承默认参数, linear 线性矩阵
// 返回: semanticStyle 解析后的样式
func (c *ooxPageCollector) resolveStyle(object PathObject, defaults *DrawParam, linear Matrix) semanticStyle {
	defaults = c.renderer.drawParamDefaults(object.DrawParam, defaults)
	style := semanticStyle{options: StrokeOptions{Width: defaultPathLineWidth, Cap: "Butt", Join: "Miter", MiterLimit: defaultMiterLimit}}
	if defaults != nil {
		style.fill = defaults.FillColor
		style.stroke = (*FillColor)(defaults.StrokeColor)
		if defaults.LineWidth > 0 || defaults.LineWidthSet {
			style.options.Width = defaults.LineWidth
		}
		if defaults.Cap != "" {
			style.options.Cap = defaults.Cap
		}
		if defaults.Join != "" {
			style.options.Join = defaults.Join
		}
		if defaults.MiterLimit > 0 || defaults.MiterLimitSet {
			style.options.MiterLimit = defaults.MiterLimit
			style.options.MiterLimitSet = defaults.MiterLimitSet
		}
		style.options.Dashes = parseFloats(defaults.DashPattern)
		if defaults.DashOffset != nil {
			style.options.DashOffset = *defaults.DashOffset
		}
	}
	if object.FillColor != nil {
		style.fill = object.FillColor
	}
	if object.StrokeColor != nil {
		style.stroke = (*FillColor)(object.StrokeColor)
	}
	if object.LineWidth > 0 || object.LineWidthSet {
		style.options.Width = object.LineWidth
	}
	if object.Cap != "" {
		style.options.Cap = object.Cap
	}
	if object.Join != "" {
		style.options.Join = object.Join
	}
	if object.MiterLimit > 0 || object.MiterLimitSet {
		style.options.MiterLimit = object.MiterLimit
		style.options.MiterLimitSet = object.MiterLimitSet
	}
	if object.DashPattern != "" || object.DashPatternSet {
		style.options.Dashes = parseFloats(object.DashPattern)
	}
	if object.DashOffset != nil {
		style.options.DashOffset = *object.DashOffset
	}
	style.fill = withFillAlpha(style.fill, object.Alpha)
	style.stroke = withFillAlpha(style.stroke, object.Alpha)
	if scale := math.Sqrt(math.Abs(linear.a*linear.d - linear.b*linear.c)); scale > 0 {
		style.options.Width *= scale
		style.options.DashOffset, style.options.Dashes = scaleDashPattern(style.options.DashOffset, style.options.Dashes, scale)
	}
	return style
}

// matchLinkTarget 查询对象自身动作或页面链接热区对应的外链URI、页内跳转目标与附件链接
// 入参: actions 对象动作切片, boundsPt 对象pt包围盒
// 返回: string 外部URI, *Dest 页内跳转目标, string 附件标识
func (c *ooxPageCollector) matchLinkTarget(actions []Action, boundsPt gfxgo.Rect) (string, *Dest, string) {
	var uri, att string
	var dest *Dest
	for _, act := range actions {
		if act.Event != "CLICK" {
			continue
		}
		if uri == "" && act.URI != nil {
			if u := strings.TrimSpace(resolveActionURI(URI{URI: strings.TrimSpace(act.URI.URI), Base: strings.TrimSpace(act.URI.Base)})); u != "" {
				uri = u
			}
		}
		if dest == nil && act.Goto != nil && act.Goto.Dest != nil && strings.TrimSpace(act.Goto.Dest.PageID) != "" {
			cp := *act.Goto.Dest
			dest = &cp
		}
		if att == "" && act.GotoA != nil {
			if a := strings.TrimSpace(act.GotoA.AttachID); a != "" {
				att = a
			}
		}
	}
	for _, lk := range c.linksPt {
		if !ooxBoxCenterInRect(boundsPt, lk.rect) {
			continue
		}
		if uri == "" && lk.uri != "" {
			uri = lk.uri
		}
		if dest == nil && lk.dest != nil {
			cp := *lk.dest
			dest = &cp
		}
		if att == "" && lk.attachment != "" {
			att = lk.attachment
		}
		if uri != "" && dest != nil && att != "" {
			break
		}
	}
	return uri, dest, att
}

// inTableBounds 判断图元是否属于或落在本页已识别OFDGo.Table内部，同时记录表格首现Z-Order
// 入参: objID 对象标识, boundsPt 对象pt包围盒
// 返回: bool 是否已被原生表格覆盖
func (c *ooxPageCollector) inTableBounds(objID string, boundsPt gfxgo.Rect) bool {
	if len(c.tables) == 0 {
		return false
	}
	key := editorResourceID(objID)
	for i := range c.tables {
		if (key != "" && c.tables[i].objectIDs[key]) || ooxRectContainsRect(c.tables[i].framePt, boundsPt, 2.0) {
			if c.tables[i].order < 0 {
				c.order++
				c.tables[i].order = c.order
			}
			return true
		}
	}
	return false
}

// collectTextObject 逐TextCode并按真实CGTransform字形宽、词间间隙补空格、字族映射与粗斜体识别拆分OFD TextObject
// 入参: obj 文本对象, state 继承状态
func (c *ooxPageCollector) collectTextObject(obj TextObject, state RenderState) {
	if obj.Visible != nil && !*obj.Visible || obj.Alpha != nil && *obj.Alpha == 0 {
		return
	}
	box, err := ParseBox(obj.Boundary)
	if err != nil || box.W <= 0 || box.H <= 0 {
		return
	}
	shouldFill := obj.Fill == nil || *obj.Fill
	shouldStroke := obj.Stroke != nil && *obj.Stroke
	isInvisible := !shouldFill && !shouldStroke
	local := NewMatrix(obj.CTM)
	matrix, linear := renderObjectMatrix(obj.Boundary, local, state)
	clipPt, hasClip, emptyClip := c.effectiveClipRectPt(state, obj.Clips, obj.Boundary, local)
	if emptyClip {
		return
	}
	sizeMM := obj.Size
	if !finite(sizeMM) || sizeMM <= 0 {
		sizeMM = 3.5
	}
	hScale := obj.HScale
	if !finite(hScale) || hScale <= 0 {
		hScale = 1.0
	}
	scaleX := math.Hypot(linear.a, linear.b)
	if !finite(scaleX) || scaleX <= 0 {
		scaleX = 1.0
	}
	scaleY := linear.YScale()
	if !finite(scaleY) || scaleY <= 0 {
		scaleY = 1.0
	}
	fontSizePt := sizeMM * scaleY * ooxPtPerMM
	rotDeg := math.Atan2(linear.b, linear.a) * 180.0 / math.Pi
	if math.Abs(rotDeg) < 0.05 {
		rotDeg = 0
	}
	fontInfo := c.resolveCollectorFont(obj.Font)
	family := fontInfo.family
	bold := obj.Weight >= 600 || fontInfo.bold
	italic := obj.Italic || fontInfo.italic
	style := c.resolveStyle(obj.pathStyle(), state.Defaults, linear)
	clr := gfxgo.Black
	hasFillClr := false
	if style.fill != nil {
		if paint, pErr := c.renderer.ResolvePaint(style.fill); pErr == nil && paint.Kind == PaintSolid && paint.Color.A > 0 {
			clr = ooxRGBAtoGFX(paint.Color)
			hasFillClr = true
		}
	}
	if shouldFill && shouldStroke && style.stroke != nil {
		if sp, sErr := c.renderer.ResolvePaint(style.stroke); sErr == nil && sp.Kind == PaintSolid && sp.Color.A > 0 {
			sClr := ooxRGBAtoGFX(sp.Color)
			if !hasFillClr {
				clr = sClr
			} else if math.Abs(float64(clr.R-sClr.R)) <= 0.10 && math.Abs(float64(clr.G-sClr.G)) <= 0.10 && math.Abs(float64(clr.B-sClr.B)) <= 0.10 {
				bold = true
			}
		}
	}
	metrics := fontInfo.metrics
	glyphBoundsProvider := fontInfo.glyphBounds
	upem := fontInfo.upem
	ascMM := sizeMM * fontInfo.ascRatio
	descMM := sizeMM * fontInfo.descRatio
	var cgGIDByPos map[int]uint16
	if len(obj.CGTransform) > 0 {
		cgGIDByPos = make(map[int]uint16, len(obj.CGTransform)*2)
		for _, cg := range obj.CGTransform {
			var gids []uint16
			for i := 0; i < len(cg.Glyphs); {
				field, next := nextField(cg.Glyphs, i, false)
				i = next
				if field == "" {
					break
				}
				if id, pErr := strconv.Atoi(field); pErr == nil && id >= 0 && id <= 65535 {
					gids = append(gids, uint16(id))
				}
			}
			if len(gids) == 0 {
				continue
			}
			cc := max(cg.CodeCount, 1)
			for ci := 0; ci < cc; ci++ {
				gi := min(ci, len(gids)-1)
				cgGIDByPos[cg.CodePosition+ci] = gids[gi]
			}
		}
	}
	glyphMetricsMM := func(codePos int, r rune) (float64, float64, float64, bool) {
		gid := cgGIDByPos[codePos]
		if gid == 0 && metrics != nil {
			gid = metrics.GlyphIndex(r)
		}
		isCJK := ooxIsCJKRune(r)
		if metrics != nil && upem > 0 && gid != 0 {
			if adv := metrics.GlyphAdvance(gid); adv > 0 {
				hmtxAdv := float64(adv) / upem * sizeMM * hScale
				if !isCJK && r != ' ' && r != '\t' && hmtxAdv >= sizeMM*hScale*0.80 {
					if glyphBoundsProvider != nil {
						if gb, gbErr := glyphBoundsProvider.GlyphBounds(gid, sizeMM); gbErr == nil && gb.W > 0 && gb.W < sizeMM*0.82 {
							inkL := gb.X * hScale
							inkR := (gb.X + gb.W) * hScale
							return inkL, inkR, gb.W*hScale + sizeMM*0.06*hScale, true
						}
					}
					est := ooxEstimateLatinWidthRatio(r) * sizeMM * hScale
					return 0, est, est, true
				}
				return 0, hmtxAdv, hmtxAdv, false
			}
		}
		if isCJK {
			w := sizeMM * hScale
			return 0, w, w, false
		}
		est := ooxEstimateLatinWidthRatio(r) * sizeMM * hScale
		return 0, est, est, true
	}
	toPtRect := func(lMinX, lMinY, lMaxX, lMaxY, baseYMM float64) (gfxgo.Rect, gfxgo.Rect, float64) {
		corners := [4]Point{
			{X: lMinX, Y: lMinY},
			{X: lMaxX, Y: lMinY},
			{X: lMaxX, Y: lMaxY},
			{X: lMinX, Y: lMaxY},
		}
		minX, minY := math.Inf(1), math.Inf(1)
		maxX, maxY := math.Inf(-1), math.Inf(-1)
		for _, pt := range corners {
			tx, ty := matrix.Transform(pt.X, pt.Y)
			px := (tx - c.pageBox.X) * ooxPtPerMM
			py := (ty - c.pageBox.Y) * ooxPtPerMM
			minX, maxX = min(minX, px), max(maxX, px)
			minY, maxY = min(minY, py), max(maxY, py)
		}
		aabb := gfxgo.Rect{Min: gfxgo.Pt(minX, minY), Max: gfxgo.Pt(maxX, maxY)}
		cxMM, cyMM := 0.5*(lMinX+lMaxX), 0.5*(lMinY+lMaxY)
		cX, cY := matrix.Transform(cxMM, cyMM)
		_, bY := matrix.Transform(cxMM, baseYMM)
		baseYPt := (bY - c.pageBox.Y) * ooxPtPerMM
		uw := max((lMaxX-lMinX)*scaleX*ooxPtPerMM, 1.0)
		uh := max((lMaxY-lMinY)*scaleY*ooxPtPerMM, 1.0)
		unrot := gfxgo.RectXYWH((cX-c.pageBox.X)*ooxPtPerMM-uw*0.5, (cY-c.pageBox.Y)*ooxPtPerMM-uh*0.5, uw, uh)
		return aabb, unrot, baseYPt
	}
	emitSegment := func(segText string, lMinX, lMinY, lMaxX, lMaxY, baseYMM float64) {
		segText = strings.ReplaceAll(segText, "\uFFFC", "")
		segText = strings.ReplaceAll(segText, "\x00", "")
		if strings.TrimSpace(segText) == "" {
			return
		}
		boundsPt, unrotPt, baseYPt := toPtRect(lMinX, lMinY, lMaxX, lMaxY, baseYMM)
		if boundsPt.Empty() || !finite(boundsPt.Min.X) || !finite(boundsPt.Max.X) {
			return
		}
		if hasClip {
			inter := boundsPt.Intersect(clipPt)
			if inter.Empty() || inter.Width()*inter.Height() < boundsPt.Width()*boundsPt.Height()*0.05 {
				return
			}
			boundsPt = inter
		}
		if c.inTableBounds(obj.ID, boundsPt) {
			return
		}
		c.order++
		linkURI, linkDest, linkAtt := c.matchLinkTarget(obj.Actions, boundsPt)
		rec := ooxExtractedText{
			text:           segText,
			bounds:         boundsPt,
			unrotBounds:    unrotPt,
			baselineY:      baseYPt,
			fontFamily:     family,
			fontAscii:      fontInfo.asciiF,
			fontEastAsia:   fontInfo.eaF,
			fontSize:       fontSizePt,
			bold:           bold,
			italic:         italic,
			rotation:       rotDeg,
			readDirection:  obj.ReadDirection,
			hScale:         hScale,
			color:          clr,
			linkURI:        linkURI,
			linkDest:       linkDest,
			linkAttachment: linkAtt,
			isMathFont:     fontInfo.isMathFont,
			order:          c.order,
		}
		if isInvisible {
			c.invisTexts = append(c.invisTexts, rec)
		} else {
			c.texts = append(c.texts, rec)
		}
	}
	codes := textCodeOrigins(obj.TextCode, ascMM)
	isVert := obj.ReadDirection == 90 || obj.ReadDirection == 270
	emittedAny := false
	globalCodePos := 0
	for _, code := range codes {
		runes := textCodeRunes(code.Value)
		if len(runes) == 0 {
			continue
		}
		pos := NewTextPositioner(code, obj.ReadDirection)
		pts := make([]Point, len(runes))
		ptMinX, ptMaxX := math.Inf(1), math.Inf(-1)
		ptMinY, ptMaxY := math.Inf(1), math.Inf(-1)
		validCount := 0
		hasNonMarkAfterFirst := false
		for ri, r := range runes {
			pt := pos.Next()
			pts[ri] = pt
			if r == '\uFFFC' || r == 0 {
				continue
			}
			if validCount > 0 && !unicode.Is(unicode.Mn, r) {
				hasNonMarkAfterFirst = true
			}
			validCount++
			ptMinX, ptMaxX = min(ptMinX, pt.X), max(ptMaxX, pt.X)
			ptMinY, ptMaxY = min(ptMinY, pt.Y), max(ptMaxY, pt.Y)
		}
		syntheticStep := validCount > 1 && hasNonMarkAfterFirst && ptMaxX-ptMinX < 1e-4 && ptMaxY-ptMinY < 1e-4
		hasExplicitDX := !syntheticStep && (strings.TrimSpace(code.DeltaX) != "" || strings.Contains(strings.TrimSpace(code.X), " "))
		hasExplicitDY := !syntheticStep && (strings.TrimSpace(code.DeltaY) != "" || strings.Contains(strings.TrimSpace(code.Y), " "))
		var segBuf strings.Builder
		segMinX, segMinY := math.Inf(1), math.Inf(1)
		segMaxX, segMaxY := math.Inf(-1), math.Inf(-1)
		segBaseY := 0.0
		hasPrev := false
		var prevPt Point
		var prevRune rune
		prevEnd := 0.0
		prevInkRight := 0.0
		prevFullEmLatin := false
		flushSeg := func() {
			if segBuf.Len() > 0 && finite(segMinX) {
				emitSegment(segBuf.String(), segMinX, segMinY, segMaxX, segMaxY, segBaseY)
				emittedAny = true
			}
			segBuf.Reset()
			segMinX, segMinY = math.Inf(1), math.Inf(1)
			segMaxX, segMaxY = math.Inf(-1), math.Inf(-1)
			segBaseY = 0
			hasPrev = false
			prevRune = 0
			prevInkRight = 0
			prevFullEmLatin = false
		}
		splitThreshold := max(sizeMM*1.4*hScale, 3.0)
		spaceThreshold := sizeMM * 0.20 * hScale
		for ri, r := range runes {
			curCodePos := globalCodePos + ri
			pt := pts[ri]
			if r == '\uFFFC' || r == 0 {
				continue
			}
			if hasPrev {
				if !isVert && !hasExplicitDX {
					pt.X = prevEnd
				} else if isVert && !hasExplicitDY {
					pt.Y = prevEnd
				}
			}
			inkL, inkR, adv, fullEmLatin := glyphMetricsMM(curCodePos, r)
			if unicode.Is(unicode.Mn, r) {
				adv = 0
				inkR = inkL
			}
			var cMinX, cMinY, cMaxX, cMaxY float64
			if isVert {
				cMinX, cMaxX = pt.X, pt.X+sizeMM*hScale
				cMinY, cMaxY = pt.Y-ascMM, pt.Y+descMM
			} else {
				if fullEmLatin {
					cMinX, cMaxX = pt.X+inkL, pt.X+max(inkR, adv)
				} else {
					cMinX, cMaxX = pt.X, pt.X+adv
				}
				cMinY, cMaxY = pt.Y-ascMM, pt.Y+descMM
			}
			if hasPrev {
				split := false
				if isVert {
					if math.Abs(pt.X-prevPt.X) > max(sizeMM*0.45, 0.8) || (hasExplicitDY && math.Abs(pt.Y-prevEnd) > max(sizeMM*1.5, 3.0)) {
						split = true
					}
				} else {
					if math.Abs(pt.Y-prevPt.Y) > max(sizeMM*0.45, 0.8) {
						split = true
					} else if hasExplicitDX && obj.ReadDirection == 0 {
						gap := pt.X - prevEnd
						if prevFullEmLatin && fullEmLatin {
							gap = (pt.X + inkL) - (prevPt.X + prevInkRight) - sizeMM*0.10*hScale
						}
						if gap > splitThreshold || pt.X < prevPt.X-sizeMM*0.5 {
							split = true
						} else if gap >= spaceThreshold && !ooxShouldSuppressAutoSpace(prevRune, r, gap/max(sizeMM*hScale, 1e-4), segBuf.String(), string(r)) && !strings.HasSuffix(segBuf.String(), " ") {
							segBuf.WriteByte(' ')
						}
					}
				}
				if split {
					flushSeg()
				}
			}
			if !hasPrev {
				segBaseY = pt.Y
			}
			segBuf.WriteRune(r)
			segMinX, segMaxX = min(segMinX, cMinX), max(segMaxX, cMaxX)
			segMinY, segMaxY = min(segMinY, cMinY), max(segMaxY, cMaxY)
			prevPt = pt
			prevRune = r
			prevInkRight = inkR
			prevFullEmLatin = fullEmLatin
			if isVert {
				if obj.ReadDirection == 270 {
					prevEnd = pt.Y - sizeMM
				} else {
					prevEnd = pt.Y + sizeMM
				}
			} else {
				if obj.ReadDirection == 180 {
					prevEnd = pt.X - adv
				} else {
					prevEnd = pt.X + adv
				}
			}
			hasPrev = true
		}
		flushSeg()
		globalCodePos += len(runes)
	}
	if !emittedAny {
		raw := strings.ReplaceAll(obj.Text(), "\uFFFC", "")
		if strings.TrimSpace(raw) != "" {
			emitSegment(raw, 0, 0, box.W, box.H, ascMM)
		}
	}
}

// collectPathObject 提取OFD PathObject的完整矢量路径或预设几何、裁剪、填充画刷与描边样式
// 入参: obj 路径对象, state 继承状态
func (c *ooxPageCollector) collectPathObject(obj PathObject, state RenderState) {
	if obj.Visible != nil && !*obj.Visible || obj.Alpha != nil && *obj.Alpha == 0 {
		return
	}
	shouldFill := obj.Fill != nil && *obj.Fill
	shouldStroke := obj.Stroke == nil || *obj.Stroke
	if !shouldFill && !shouldStroke {
		return
	}
	gp, err := ParseGeometryPath(obj.AbbreviatedData)
	if err != nil || len(gp) == 0 {
		return
	}
	local := NewMatrix(obj.CTM)
	matrix, linear := renderObjectMatrix(obj.Boundary, local, state)
	toPt := Matrix{a: ooxPtPerMM, d: ooxPtPerMM, e: -c.pageBox.X * ooxPtPerMM, f: -c.pageBox.Y * ooxPtPerMM}
	pagePtMat := toPt.Multiply(matrix)
	geom, gErr := c.renderer.Geometry()
	if gErr != nil {
		return
	}
	ptPath, tErr := geom.Transform(gp, pagePtMat)
	if tErr != nil || len(ptPath) == 0 {
		return
	}
	preset, custom, isLine, p0, p1, rotDeg, cornerRatio, fullPath, boundsPt, ok := ooxClassifyPath(ptPath)
	if !ok {
		return
	}
	clipPt, hasClip, emptyClip := c.effectiveClipRectPt(state, obj.Clips, obj.Boundary, local)
	if emptyClip {
		return
	}
	if hasClip {
		if boundsPt.Max.X < clipPt.Min.X-0.5 || boundsPt.Min.X > clipPt.Max.X+0.5 || boundsPt.Max.Y < clipPt.Min.Y-0.5 || boundsPt.Min.Y > clipPt.Max.Y+0.5 {
			return
		}
		if !custom && !isLine && preset == "rect" && math.Abs(rotDeg) < 0.05 {
			inter := boundsPt.Intersect(clipPt)
			if inter.Empty() {
				return
			}
			boundsPt = inter
		}
	}
	if c.inTableBounds(obj.ID, boundsPt) {
		return
	}
	style := c.resolveStyle(obj, state.Defaults, linear)
	shading, _ := renderObjectMatrix(obj.Boundary, IdentityMatrix(), state)
	shading = TranslationMatrix(-c.pageBox.X, -c.pageBox.Y).Multiply(shading)
	var fillPaint *ooxgo.ScenePaint
	needsRasterPaint := false
	if shouldFill && style.fill != nil {
		if fp, fErr := c.renderer.ResolvePaint(style.fill); fErr == nil {
			fillPaint = ooxResolvePaintToScene(fp, shading)
			if fillPaint == nil && (fp.Kind == PaintPattern || fp.Kind == PaintMesh) {
				needsRasterPaint = true
			}
		}
	}
	var stroke *ooxgo.SceneStroke
	if shouldStroke {
		sp := Paint{Kind: PaintSolid, Color: color.RGBA{A: fillAlphaByte(obj.Alpha)}}
		if style.stroke != nil {
			if resolved, sErr := c.renderer.ResolvePaint(style.stroke); sErr == nil {
				sp = resolved
			}
		}
		if scPaint := ooxResolvePaintToScene(sp, shading); scPaint != nil {
			var dashes []float64
			for _, d := range style.options.Dashes {
				dashes = append(dashes, d*ooxPtPerMM)
			}
			stroke = &ooxgo.SceneStroke{
				Paint:      *scPaint,
				Width:      max(style.options.Width*ooxPtPerMM, 0.25),
				Cap:        ooxMapOFDCap(style.options.Cap),
				Join:       ooxMapOFDJoin(style.options.Join),
				MiterLimit: style.options.MiterLimit,
			}
			if len(dashes) > 0 || style.options.DashOffset != 0 {
				stroke.Extra = &ooxgo.SceneStrokeExtra{
					Dash:       dashes,
					DashOffset: style.options.DashOffset * ooxPtPerMM,
				}
			}
		} else if sp.Kind == PaintPattern || sp.Kind == PaintMesh {
			needsRasterPaint = true
		}
	}
	if needsRasterPaint && c.renderer != nil {
		rasterBoundsPt := boundsPt
		if shouldStroke {
			halfStrokePt := max(style.options.Width*ooxPtPerMM*0.5, 0.5)
			rasterBoundsPt = gfxgo.Rect{
				Min: gfxgo.Pt(rasterBoundsPt.Min.X-halfStrokePt, rasterBoundsPt.Min.Y-halfStrokePt),
				Max: gfxgo.Pt(rasterBoundsPt.Max.X+halfStrokePt, rasterBoundsPt.Max.Y+halfStrokePt),
			}
			if hasClip {
				rasterBoundsPt = rasterBoundsPt.Intersect(clipPt)
			}
		}
		if rasterBoundsPt.Width() >= 1.0 && rasterBoundsPt.Height() >= 1.0 {
			if imgData, imgFmt, okR := c.rasterizeComplexPathObject(obj, state, rasterBoundsPt); okR {
				c.order++
				c.images = append(c.images, ooxExtractedImage{
					bounds: rasterBoundsPt,
					data:   imgData,
					format: imgFmt,
					order:  c.order,
				})
				return
			}
		}
	}
	if fillPaint == nil && stroke == nil {
		return
	}
	fillRule := gfxgo.FillNonZero
	if strings.EqualFold(strings.TrimSpace(obj.Rule), "Even-Odd") {
		fillRule = gfxgo.FillEvenOdd
	}
	c.order++
	c.paths = append(c.paths, ooxExtractedPath{
		bounds:      boundsPt,
		preset:      preset,
		path:        fullPath,
		custom:      custom,
		isLine:      isLine,
		p0:          p0,
		p1:          p1,
		rotation:    rotDeg,
		cornerRatio: cornerRatio,
		fill:        fillPaint,
		fillRule:    fillRule,
		stroke:      stroke,
		order:       c.order,
	})
}

// rasterizeComplexPathObject 将Pattern底纹或网格渐变路径对象结合当前渲染状态矩阵与裁剪栈按自适应等比DPI局部光栅化
// 入参: obj 路径对象, state 继承渲染状态, boundsPt 路径外接框pt
// 返回: []byte 编码图像字节, string 图像格式, bool 是否渲染成功
func (c *ooxPageCollector) rasterizeComplexPathObject(obj PathObject, state RenderState, boundsPt gfxgo.Rect) ([]byte, string, bool) {
	if c.renderer == nil || boundsPt.Width() < 1.0 || boundsPt.Height() < 1.0 {
		return nil, "", false
	}
	ctx := c.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil, "", false
	}
	comp := c.renderer.Compression()
	dpi := ooxRasterDPIForCompression(comp, 150.0)
	bMM := Box{
		X: c.pageBox.X + boundsPt.Min.X*ooxMMPerPt,
		Y: c.pageBox.Y + boundsPt.Min.Y*ooxMMPerPt,
		W: boundsPt.Width() * ooxMMPerPt,
		H: boundsPt.Height() * ooxMMPerPt,
	}
	if bMM.W <= 0 || bMM.H <= 0 || !finite(bMM.W) || !finite(bMM.H) {
		return nil, "", false
	}
	rawW := bMM.W * dpi / 25.4
	rawH := bMM.H * dpi / 25.4
	const maxComplexDim = 2400.0
	if maxSide := max(rawW, rawH); maxSide > maxComplexDim {
		dpi *= maxComplexDim / maxSide
	}
	if !finite(dpi) || dpi <= 0 {
		return nil, "", false
	}
	pxW := max(1, int(math.Round(bMM.W*dpi/25.4)))
	pxH := max(1, int(math.Round(bMM.H*dpi/25.4)))
	sub := c.renderer.syncChildRenderer(c.renderer.reader)
	sub.SetDPI(dpi)
	sub.SetTransparentBackground(true)
	sub.pageContext = ctx
	defer sub.Close()
	if c.renderer.hasBaseScope {
		sub.drawParams = c.renderer.scopedDrawParams
		sub.compositeGraphicUnits = c.renderer.scopedComposites
	} else {
		sub.drawParams = c.renderer.drawParams
		sub.compositeGraphicUnits = c.renderer.compositeGraphicUnits
	}
	unbind := sub.bindParsedResources(c.renderer.pageResources)
	defer unbind()
	sc, scErr := newSemanticCompiler(sub)
	if scErr != nil {
		return nil, "", false
	}
	shift := TranslationMatrix(-bMM.X, -bMM.Y)
	cpObj := obj
	shiftedState := state
	if state.Parent == nil {
		p := shift
		shiftedState.Parent = &p
		shiftedState.BoundaryInCTM = true
	} else if state.BoundaryInCTM {
		p := shift.Multiply(*state.Parent)
		shiftedState.Parent = &p
	} else {
		box, _ := ParseBox(cpObj.Boundary)
		cpObj.Boundary = formatCompactBox(Box{X: box.X - bMM.X, Y: box.Y - bMM.Y, W: box.W, H: box.H})
	}
	if state.HasClipRect {
		shiftedState.ClipRect = Box{X: state.ClipRect.X - bMM.X, Y: state.ClipRect.Y - bMM.Y, W: state.ClipRect.W, H: state.ClipRect.H}
	}
	if state.Clip != nil {
		if geom, gErr := sub.Geometry(); gErr == nil {
			if gp, tErr := geom.Transform(*state.Clip, shift); tErr == nil {
				shiftedState.Clip = &gp
			}
		}
	}
	scale := dpi / 25.4
	rec := gfxgo.NewRecorder()
	gfxState := &gfxRecordState{}
	defer func() {
		for _, surf := range gfxState.pooledSurfaces {
			if surf != nil {
				surf.Release()
			}
		}
	}()
	sc.gfxRec = rec
	sc.gfxScale = scale
	sc.gfxPxScale = gfxgo.Scale(scale, scale)
	sc.gfxPageW = bMM.W
	sc.gfxPageH = bMM.H
	sc.gfxPixelH = pxH
	sc.gfxState = gfxState
	pageShift := TranslationMatrix(-bMM.X, -bMM.Y)
	sc.patternPage = &pageShift
	if err := sc.DrawObject(&GraphicObject{Type: "PathObject", PathObject: &cpObj}, shiftedState); err != nil {
		return nil, "", false
	}
	img, err := gfxgo.RenderImage(ctx, rec.Finish(), pxW, pxH, gfxgo.RenderOptions{})
	if err != nil || img == nil {
		return nil, "", false
	}
	data, format, ok := ooxEncodeExportImage(ctx, img, nil, "", boundsPt, comp, false)
	return data, format, ok && len(data) > 0
}

// collectImageObject 提取OFD ImageObject的位图字节、精确分解旋转翻转与裁剪区及外链
// 入参: obj 图像对象, state 继承状态
// 返回: error 取消或单飞错误
func (c *ooxPageCollector) collectImageObject(obj ImageObject, state RenderState) error {
	if obj.Visible != nil && !*obj.Visible || obj.Alpha != nil && *obj.Alpha == 0 {
		return nil
	}
	box, err := ParseBox(obj.Boundary)
	if err != nil || box.W <= 0 || box.H <= 0 {
		return nil
	}
	local := NewMatrix(obj.CTM)
	if obj.CTM == "" {
		local = Matrix{a: box.W, d: box.H}
	}
	matrix, _ := renderObjectMatrix(obj.Boundary, local, state)
	boundsPt, rotDeg, flipH, flipV := ooxDecomposeImageMatrix(matrix, c.pageBox)
	if boundsPt.Width() < 0.5 || boundsPt.Height() < 0.5 {
		return nil
	}
	toPt := Matrix{a: ooxPtPerMM, d: ooxPtPerMM, e: -c.pageBox.X * ooxPtPerMM, f: -c.pageBox.Y * ooxPtPerMM}
	unitPtMat := toPt.Multiply(matrix)
	unitToPagePt := gfxgo.Affine(unitPtMat.a, unitPtMat.b, unitPtMat.c, unitPtMat.d, unitPtMat.e, unitPtMat.f)
	worldBounds := gfxgo.RectXYWH(0, 0, 1, 1).Transform(unitToPagePt)
	origBounds := boundsPt
	pageRect := gfxgo.RectXYWH(0, 0, c.pageBox.W*ooxPtPerMM, c.pageBox.H*ooxPtPerMM)
	var crop gfxgo.Rect
	var presetGeom string
	var adjVals map[string]float64
	var nonRectClip gfxgo.Path
	nonRectRule := gfxgo.FillNonZero
	visRect := worldBounds.Intersect(pageRect)
	if clipPt, hasClip, emptyClip, objClipGP := c.effectiveClipRectPtWithPath(state, obj.Clips, obj.Boundary, local); emptyClip {
		return nil
	} else if hasClip {
		visRect = visRect.Intersect(clipPt)
		if objClipGP != nil && len(*objClipGP) > 0 && c.renderer != nil {
			clipEvenOdd := false
			if obj.Clips != nil {
				for _, cl := range obj.Clips.Clip {
					for _, ar := range cl.Area {
						for _, p := range ar.Path {
							if strings.EqualFold(strings.TrimSpace(p.Rule), "Even-Odd") {
								clipEvenOdd = true
								break
							}
						}
						if clipEvenOdd {
							break
						}
					}
					if clipEvenOdd {
						break
					}
				}
			}
			if geom, gErr := c.renderer.Geometry(); gErr == nil {
				if ptGP, tErr := geom.Transform(*objClipGP, toPt); tErr == nil && len(ptGP) > 0 {
					prName, isCust, isLn, _, _, _, cornerR, fullP, _, okC := ooxClassifyPath(ptGP)
					if okC && !isLn {
						if !isCust && !clipEvenOdd && (prName == "roundRect" || prName == "ellipse") {
							presetGeom = prName
							if prName == "roundRect" && cornerR > 0 {
								adjVals = map[string]float64{"adj": cornerR}
							}
						} else if (isCust || clipEvenOdd) && !fullP.Empty() {
							nonRectClip = fullP
							if clipEvenOdd {
								nonRectRule = gfxgo.FillEvenOdd
							}
						}
					}
				}
			}
		}
	}
	if visRect.Empty() || visRect.Width() < 0.5 || visRect.Height() < 0.5 {
		return nil
	}
	rectClipped := visRect.Min.X > worldBounds.Min.X+0.25 || visRect.Min.Y > worldBounds.Min.Y+0.25 || visRect.Max.X < worldBounds.Max.X-0.25 || visRect.Max.Y < worldBounds.Max.Y-0.25
	hasTransform := math.Abs(rotDeg) >= 0.05 || flipH || flipV
	needClipRaster := !nonRectClip.Empty() || (hasTransform && rectClipped)
	if !hasTransform && nonRectClip.Empty() && rectClipped {
		crop = gfxgo.Rect{
			Min: gfxgo.Pt((visRect.Min.X-boundsPt.Min.X)/boundsPt.Width(), (visRect.Min.Y-boundsPt.Min.Y)/boundsPt.Height()),
			Max: gfxgo.Pt((visRect.Max.X-boundsPt.Min.X)/boundsPt.Width(), (visRect.Max.Y-boundsPt.Min.Y)/boundsPt.Height()),
		}
		boundsPt = visRect
	}
	if c.inTableBounds(obj.ID, boundsPt) {
		return nil
	}
	var data []byte
	var format string
	var ok bool
	if needClipRaster && c.renderer != nil {
		if img, _, _, iErr := c.renderer.imageObjectWithEffects(obj, obj.Alpha); iErr == nil && img != nil {
			clipPath := nonRectClip
			clipRule := nonRectRule
			if clipPath.Empty() {
				var rpb gfxgo.PathBuilder
				rpb.AddRect(visRect)
				clipPath = rpb.Build()
				clipRule = gfxgo.FillNonZero
			}
			if clippedBytes, clippedFmt, clippedRect, okC := ooxApplyClipMaskToTransformedImage(c.ctx, img, unitToPagePt, clipPath, clipRule, visRect, c.renderer.Compression()); okC {
				data, format, ok = clippedBytes, clippedFmt, true
				boundsPt = clippedRect
				rotDeg = 0
				flipH = false
				flipV = false
				crop = gfxgo.Rect{}
				presetGeom = ""
				adjVals = nil
			}
		}
	}
	if !ok {
		var extErr error
		data, format, ok, extErr = c.extractImageBytes(obj, origBounds)
		if extErr != nil {
			return extErr
		}
	}
	if !ok || len(data) == 0 {
		return nil
	}
	linkURI, linkDest, linkAtt := c.matchLinkTarget(obj.Actions, boundsPt)
	c.order++
	c.images = append(c.images, ooxExtractedImage{
		bounds:         boundsPt,
		rotation:       rotDeg,
		flipH:          flipH,
		flipV:          flipV,
		crop:           crop,
		presetGeom:     presetGeom,
		adjustValues:   adjVals,
		data:           data,
		format:         format,
		linkURI:        linkURI,
		linkDest:       linkDest,
		linkAttachment: linkAtt,
		order:          c.order,
	})
	return nil
}

// resolveCollectorFont 解析并跨页缓存OFD字体的规范化族名、粗斜体样式、度量接口与垂直度量比例
// 入参: fontID OFD字体资源标识
// 返回: ooxCollectorFontInfo 缓存的字体元信息
func (c *ooxPageCollector) resolveCollectorFont(fontID string) ooxCollectorFontInfo {
	if c.exportCache != nil {
		c.exportCache.fontsMu.RLock()
		cached, ok := c.exportCache.fonts[fontID]
		c.exportCache.fontsMu.RUnlock()
		if ok {
			return cached
		}
	}
	rawFam := "Microsoft YaHei"
	bold := false
	italic := false
	if c.renderer != nil {
		if fd := c.renderer.fontDefinition(fontID); fd != nil {
			if fd.FamilyName != "" {
				rawFam = fd.FamilyName
			} else if fd.FontName != "" {
				rawFam = fd.FontName
			}
			bold = fd.Bold
			italic = fd.Italic
		}
	}
	family, famBold, famItalic := ooxNormalizeFontFamily(rawFam)
	asciiF, eaF := ooxSplitRunFonts(family)
	info := ooxCollectorFontInfo{
		family:     family,
		asciiF:     asciiF,
		eaF:        eaF,
		bold:       bold || famBold,
		italic:     italic || famItalic,
		isMathFont: ooxIsMathFontName(rawFam),
		ascRatio:   0.85,
		descRatio:  0.22,
	}
	if c.renderer != nil {
		if prepared, pErr := c.renderer.prepareFontNative(fontID); pErr == nil && prepared != nil {
			metrics, _ := c.renderer.preparedMetricsLazy(prepared)
			info.metrics = metrics
			info.glyphBounds, _ = metrics.(FontGlyphBounds)
			if metrics != nil {
				upem := float64(metrics.UnitsPerEm())
				info.upem = upem
				if upem > 0 {
					mAsc, mDesc, _ := metrics.VerticalMetrics()
					if mAsc > 0 {
						info.ascRatio = min(max(float64(mAsc)/upem, 0.70), 1.25)
					}
					if mDesc > 0 {
						info.descRatio = min(max(float64(mDesc)/upem, 0.15), 0.45)
					}
				}
			}
		}
	}
	if c.exportCache != nil {
		c.exportCache.fontsMu.Lock()
		c.exportCache.fonts[fontID] = info
		c.exportCache.fontsMu.Unlock()
	}
	return info
}

// resolveDirectImagePath 按主资源与高分辨率替换图优先级解析规范化包路径
// 入参: obj 图像对象
// 返回: string 主图像包路径, string 备选图像包路径
func (c *ooxPageCollector) resolveDirectImagePath(obj ImageObject) (string, string) {
	if c.renderer == nil || c.renderer.reader == nil {
		return "", ""
	}
	primary, fallback := obj.ResourceID, obj.Substitution
	if obj.Substitution != "" && !sameResourceID(obj.Substitution, obj.ResourceID) && (c.renderer.printing || c.renderer.dpi >= 300) {
		primary, fallback = obj.Substitution, obj.ResourceID
	}
	var primaryPath, fallbackPath string
	if resolved, ok := c.renderer.reader.resolveResPathScoped(c.renderer.pageResources, primary); ok {
		primaryPath = cleanPackagePath(c.renderer.reader.ResPath(resolved))
	}
	if fallback != "" && !sameResourceID(fallback, primary) {
		if resolved, ok := c.renderer.reader.resolveResPathScoped(c.renderer.pageResources, fallback); ok {
			fallbackPath = cleanPackagePath(c.renderer.reader.ResPath(resolved))
		}
	}
	return primaryPath, fallbackPath
}

// extractImageBytes 按渲染器压缩档位与显示尺寸对OFD图像执行零解码直透或降采样及JPEG/PNG择小编码
// 入参: obj 图像对象, boundsPt 页面显示物理框pt
// 返回: []byte 图像字节, string 格式名, bool 是否成功, error 取消或单飞错误
func (c *ooxPageCollector) extractImageBytes(obj ImageObject, boundsPt gfxgo.Rect) ([]byte, string, bool, error) {
	ctx := c.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	effAlpha := uint8(255)
	if obj.Alpha != nil {
		effAlpha = uint8(clampColor(*obj.Alpha))
	}
	transparentStamp := c.renderer != nil && c.renderer.renderingStamp && c.renderer.compatibility.transparentStampBackground()
	var comp CompressionOptions
	if c.renderer != nil {
		comp = c.renderer.Compression()
	}
	maxDPI := 0
	if comp.Mode == CompressionLossy {
		maxDPI = comp.ImageDPI()
	}
	tw, th := ooxTargetPixelsForBounds(boundsPt, maxDPI)
	primaryPath, fallbackPath := c.resolveDirectImagePath(obj)
	var maskPath string
	if obj.ImageMask != "" && c.renderer != nil && c.renderer.reader != nil {
		if resolved, ok := c.renderer.reader.resolveResPathScoped(c.renderer.pageResources, obj.ImageMask); ok {
			maskPath = cleanPackagePath(c.renderer.reader.ResPath(resolved))
		}
	}
	cacheKey := ooxExportImageKey{
		resPath:          primaryPath,
		maskPath:         maskPath,
		alpha:            effAlpha,
		transparentStamp: transparentStamp,
		targetW:          tw,
		targetH:          th,
		compMode:         comp.Mode,
		compLevel:        comp.Level,
		compQuality:      comp.ImageQuality(),
		compDPI:          maxDPI,
	}
	useCache := c.exportCache != nil && primaryPath != ""
	var imgCall *ooxExportImageCall
	imgOwner := false
	if useCache {
		c.exportCache.imagesMu.Lock()
		if cached, hit := c.exportCache.images[cacheKey]; hit {
			c.exportCache.imagesMu.Unlock()
			return cached.data, cached.format, cached.ok, nil
		}
		if existing, ok := c.exportCache.imagesInflight[cacheKey]; ok {
			imgCall = existing
		} else {
			if c.exportCache.imagesInflight == nil {
				c.exportCache.imagesInflight = make(map[ooxExportImageKey]*ooxExportImageCall)
			}
			imgCall = &ooxExportImageCall{done: make(chan struct{})}
			c.exportCache.imagesInflight[cacheKey] = imgCall
			imgOwner = true
		}
		c.exportCache.imagesMu.Unlock()
		if imgCall != nil && !imgOwner {
			select {
			case <-imgCall.done:
				if imgCall.err != nil {
					return nil, "", false, imgCall.err
				}
				return imgCall.entry.data, imgCall.entry.format, imgCall.entry.ok, nil
			case <-ctx.Done():
				return nil, "", false, ctx.Err()
			}
		}
	}
	imgDone := false
	if imgOwner {
		defer func() {
			if !imgDone {
				if rv := recover(); rv != nil {
					imgCall.err = fmt.Errorf("image extract panic: %v", rv)
					c.exportCache.imagesMu.Lock()
					delete(c.exportCache.imagesInflight, cacheKey)
					c.exportCache.imagesMu.Unlock()
					close(imgCall.done)
					panic(rv)
				}
				c.exportCache.imagesMu.Lock()
				delete(c.exportCache.imagesInflight, cacheKey)
				c.exportCache.imagesMu.Unlock()
				close(imgCall.done)
			}
		}()
	}
	finishCache := func(data []byte, format string, ok bool) ([]byte, string, bool, error) {
		ctxErr := ctx.Err()
		if imgOwner && !imgDone {
			c.exportCache.imagesMu.Lock()
			if ok && len(data) > 0 && ctxErr == nil {
				entry := ooxExportImageEntry{data: data, format: format, ok: true}
				imgCall.entry = entry
				c.exportCache.putImageLocked(cacheKey, entry)
			} else if ctxErr != nil {
				imgCall.err = ctxErr
			}
			delete(c.exportCache.imagesInflight, cacheKey)
			c.exportCache.imagesMu.Unlock()
			imgDone = true
			close(imgCall.done)
		}
		if ctxErr != nil {
			return nil, "", false, ctxErr
		}
		return data, format, ok, nil
	}
	var rawDirect []byte
	var rawFmt string
	preferJPEG := false
	if effAlpha == 255 && obj.ImageMask == "" && !transparentStamp && c.renderer != nil && c.renderer.reader != nil {
		tryDirect := func(resPath string) ([]byte, string, bool) {
			if resPath == "" {
				return nil, "", false
			}
			raw, rErr := c.renderer.reader.readFileViewContext(ctx, resPath)
			if rErr != nil || len(raw) == 0 {
				return nil, "", false
			}
			if baseimage.IsJPEG(raw) {
				preferJPEG = true
			}
			if !baseimage.IsPNG(raw) && !baseimage.IsJPEG(raw) {
				return nil, "", false
			}
			img, imgFmt, dErr := baseimage.DecodeContext(ctx, raw)
			if dErr != nil || img == nil {
				return nil, "", false
			}
			enc, ok := img.(*baseimage.EncodedImage)
			if !ok || enc == nil || enc.NeedsColorTransform() {
				return nil, "", false
			}
			if imgFmt != "png" && imgFmt != "jpeg" {
				return nil, "", false
			}
			return enc.Bytes(), imgFmt, true
		}
		if raw, format, ok := tryDirect(primaryPath); ok {
			rawDirect, rawFmt = raw, format
		} else if fallbackPath != "" {
			if raw, format, ok := tryDirect(fallbackPath); ok {
				rawDirect, rawFmt = raw, format
			}
		}
	}
	if len(rawDirect) > 0 && comp.Mode != CompressionLossy {
		out, fmtOut, ok := ooxEncodeExportImage(ctx, nil, rawDirect, rawFmt, boundsPt, comp, rawFmt == "jpeg")
		if ok && len(out) > 0 {
			return finishCache(out, fmtOut, true)
		}
	}
	img, _, _, err := c.renderer.imageObjectWithEffects(obj, obj.Alpha)
	if err != nil || img == nil {
		return finishCache(nil, "", false)
	}
	if encoded, ok := img.(*EncodedImage); ok && encoded.inner != nil {
		raw := encoded.Bytes()
		if baseimage.IsJPEG(raw) {
			preferJPEG = true
		}
		if !encoded.inner.NeedsColorTransform() && effAlpha == 255 && obj.ImageMask == "" && !transparentStamp && len(rawDirect) == 0 {
			if baseimage.IsPNG(raw) {
				rawDirect, rawFmt = raw, "png"
			} else if baseimage.IsJPEG(raw) {
				rawDirect, rawFmt = raw, "jpeg"
			}
		}
	}
	out, fmtOut, ok := ooxEncodeExportImage(ctx, img, rawDirect, rawFmt, boundsPt, comp, preferJPEG)
	if !ok || len(out) == 0 {
		return finishCache(nil, "", false)
	}
	return finishCache(out, fmtOut, true)
}

// ooxWriteOptions 组装OOXML写出选项，自动附带文档属性、压缩等级与可选Agile AES-256加密配置
// 入参: props 文档元数据属性
// 返回: []ooxgo.WriteOption 写出选项切片
func (r *Renderer) ooxWriteOptions(props ooxgo.DocumentProperties) []ooxgo.WriteOption {
	opts := []ooxgo.WriteOption{ooxgo.WithProperties(props)}
	if r != nil {
		if level, ok := r.compression.zipFlateLevel(); ok {
			opts = append(opts, ooxgo.WithCompressionLevel(level))
		}
	}
	if r != nil && len(r.outputPassword) > 0 {
		opts = append(opts, ooxgo.WithEncryption(ooxgo.EncryptionOptions{Password: r.outputPassword}))
	}
	return opts
}

// prepareOOXExport 校验OOXML导出渲染器、输出流与取消上下文状态
// 入参: ctx 取消上下文, writer 输出流
// 返回: context.Context 规范化后的上下文, error 入口校验或取消错误
func (r *Renderer) prepareOOXExport(ctx context.Context, writer io.Writer) (context.Context, error) {
	if r == nil {
		return nil, fmt.Errorf("renderer is nil")
	}
	if writer == nil {
		return nil, fmt.Errorf("missing output writer")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return ctx, nil
}

// collectOOXExportPages 校验导出入口并按零基页码收集待导出OFD页面列表
// 入参: ctx 取消上下文, writer 输出流, indices 零基页索引
// 返回: []RenderDocumentPage 有序页面列表, context.Context 规范化后的上下文, error 校验或读取错误
func (r *Renderer) collectOOXExportPages(ctx context.Context, writer io.Writer, indices []int) ([]RenderDocumentPage, context.Context, error) {
	ctx, err := r.prepareOOXExport(ctx, writer)
	if err != nil {
		return nil, nil, err
	}
	pages, err := r.collectExportPages(ctx, indices)
	if err != nil {
		return nil, nil, err
	}
	return pages, ctx, nil
}

// renderMultiPagePPTXContext 将当前OFD文档所选页面导出为可编辑多页PPTX演示文稿
// 入参: ctx 取消上下文, writer 输出流, indices 零基页索引
// 返回: error 导出或取消错误
func (r *Renderer) renderMultiPagePPTXContext(ctx context.Context, writer io.Writer, indices ...int) error {
	pages, ctx, err := r.collectOOXExportPages(ctx, writer, indices)
	if err != nil {
		return err
	}
	return r.writePPTXPagesContext(ctx, pages, writer)
}

// renderMultiPagePPTXPagesContext 将已按目标顺序收集的OFD页面导出为可编辑多页PPTX演示文稿
// 入参: ctx 取消上下文, pages 有序页面描述列表, writer 输出流, options 可选附加写出选项
// 返回: error 导出或取消错误
func (r *Renderer) renderMultiPagePPTXPagesContext(ctx context.Context, pages []RenderDocumentPage, writer io.Writer, options ...ooxgo.WriteOption) error {
	ctx, err := r.prepareOOXExport(ctx, writer)
	if err != nil {
		return err
	}
	if len(pages) == 0 {
		return fmt.Errorf("no pages found")
	}
	return r.writePPTXPagesContext(ctx, pages, writer, options...)
}

// streamOOXPagesContext 使用多核有界滑窗并发提取OFD页面并按确定性页序即时回调消费，避免百页文档全量驻留内存
// 入参: ctx 取消上下文, pages 有序待导出页面列表, tablesByPage 预收集OFDGo.Table映射, keepPage 是否保留ep.page供矢量回退, onPage 按页序调用的消费回调
// 返回: error 读取、提取、写出或取消错误
func (r *Renderer) streamOOXPagesContext(ctx context.Context, pages []RenderDocumentPage, tablesByPage map[string][]ooxExportTable, keepPage func(*ooxExtractedPage) bool, onPage func(idx int, ep *ooxExtractedPage) error) error {
	exportCache := newOOXExportSessionCache()
	workers := 1
	if len(pages) > 1 && r.OnPageText == nil && runtime.GOOS != "js" && runtime.GOARCH != "wasm" {
		workers = min(len(pages), conversionWorkers(ctx))
	}
	if workers <= 1 {
		for i, page := range pages {
			if err := ctx.Err(); err != nil {
				return err
			}
			content, rErr := page.ReadContent(ctx, r.reader)
			if rErr != nil {
				return fmt.Errorf("failed to read page %d: %w", i+1, rErr)
			}
			ep, eErr := ooxExtractPageWithCache(ctx, r, content, page.Box, tablesByPage[editorResourceID(content.ID)], exportCache)
			if eErr != nil {
				return fmt.Errorf("failed to extract page %d: %w", i+1, eErr)
			}
			ooxDetectGridTables(ep)
			if keepPage == nil || !keepPage(ep) {
				ep.page = nil
			}
			if err := onPage(i, ep); err != nil {
				return err
			}
			if err := r.exportProgress(i+1, len(pages)); err != nil {
				return err
			}
		}
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if r.reader != nil && (r.reader.doc != nil || r.reader.ofd != nil) {
		if r.renderAnnotations {
			if err := r.reader.ensureAnnotationIndexContext(runCtx); err != nil {
				return err
			}
		}
		doc, docErr := r.reader.docStructureContext(runCtx)
		if docErr != nil {
			return docErr
		}
		if doc != nil && doc.Signatures != "" {
			if err := r.reader.ensureSignatureIndexContext(runCtx); err != nil {
				return err
			}
		}
	}
	forkedWorkers := make([]*Renderer, 0, workers)
	for range workers {
		forked, fErr := r.Fork(runCtx)
		if fErr != nil {
			for _, fw := range forkedWorkers {
				_ = fw.Close()
			}
			forkedWorkers = nil
			break
		}
		forkedWorkers = append(forkedWorkers, forked)
	}
	if len(forkedWorkers) == 0 {
		cancel()
		for i, page := range pages {
			if err := ctx.Err(); err != nil {
				return err
			}
			content, rErr := page.ReadContent(ctx, r.reader)
			if rErr != nil {
				return fmt.Errorf("failed to read page %d: %w", i+1, rErr)
			}
			ep, eErr := ooxExtractPageWithCache(ctx, r, content, page.Box, tablesByPage[editorResourceID(content.ID)], exportCache)
			if eErr != nil {
				return fmt.Errorf("failed to extract page %d: %w", i+1, eErr)
			}
			ooxDetectGridTables(ep)
			if keepPage == nil || !keepPage(ep) {
				ep.page = nil
			}
			if err := onPage(i, ep); err != nil {
				return err
			}
			if err := r.exportProgress(i+1, len(pages)); err != nil {
				return err
			}
		}
		return nil
	}
	type ofdOOXRes struct {
		idx int
		ep  *ooxExtractedPage
		err error
	}
	window := min(len(pages), len(forkedWorkers)*2)
	jobs := make(chan int, window)
	results := make(chan ofdOOXRes, window)
	var wg sync.WaitGroup
	for _, child := range forkedWorkers {
		wg.Add(1)
		go func(localR *Renderer) {
			defer wg.Done()
			defer localR.Close()
			curIdx := -1
			defer func() {
				if rv := recover(); rv != nil {
					var pErr error
					if curIdx >= 0 {
						pErr = fmt.Errorf("failed to extract page %d: panic: %v", curIdx+1, rv)
					} else {
						pErr = fmt.Errorf("failed to extract page: panic: %v", rv)
					}
					select {
					case results <- ofdOOXRes{idx: curIdx, err: pErr}:
					case <-runCtx.Done():
						select {
						case results <- ofdOOXRes{idx: curIdx, err: pErr}:
						default:
						}
					}
					cancel()
				}
			}()
			for i := range jobs {
				if runCtx.Err() != nil {
					select {
					case results <- ofdOOXRes{idx: i, err: runCtx.Err()}:
					case <-runCtx.Done():
					}
					continue
				}
				curIdx = i
				page := pages[i]
				content, rErr := page.ReadContent(runCtx, localR.reader)
				if rErr != nil {
					curIdx = -1
					select {
					case results <- ofdOOXRes{idx: i, err: fmt.Errorf("failed to read page %d: %w", i+1, rErr)}:
					case <-runCtx.Done():
					}
					cancel()
					continue
				}
				ep, eErr := ooxExtractPageWithCache(runCtx, localR, content, page.Box, tablesByPage[editorResourceID(content.ID)], exportCache)
				if eErr != nil {
					curIdx = -1
					select {
					case results <- ofdOOXRes{idx: i, err: fmt.Errorf("failed to extract page %d: %w", i+1, eErr)}:
					case <-runCtx.Done():
					}
					cancel()
					continue
				}
				ooxDetectGridTables(ep)
				ep.renderer = r
				if keepPage == nil || !keepPage(ep) {
					ep.page = nil
				}
				curIdx = -1
				select {
				case results <- ofdOOXRes{idx: i, ep: ep}:
				case <-runCtx.Done():
				}
			}
		}(child)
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
	ready := make(map[int]ofdOOXRes, window)
	var pipeErr error
	for nextCommit := 0; nextCommit < len(pages); nextCommit++ {
		for !jobsClosed && dispatched < len(pages) && dispatched-nextCommit < window {
			select {
			case jobs <- dispatched:
				dispatched++
			case res, ok := <-results:
				if !ok {
					if pipeErr == nil {
						pipeErr = fmt.Errorf("failed to extract pages: workers exited unexpectedly")
					}
					closeJobs()
					break
				}
				if res.err != nil && pipeErr == nil {
					pipeErr = res.err
					cancel()
					closeJobs()
				}
				ready[res.idx] = res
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
		if dispatched == len(pages) {
			closeJobs()
		}
		for {
			if _, ok := ready[nextCommit]; ok {
				break
			}
			select {
			case res, ok := <-results:
				if !ok {
					if pipeErr == nil {
						pipeErr = fmt.Errorf("failed to extract pages: workers exited unexpectedly")
					}
					closeJobs()
					break
				}
				if res.err != nil && pipeErr == nil {
					pipeErr = res.err
					cancel()
					closeJobs()
				}
				ready[res.idx] = res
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
		res := ready[nextCommit]
		delete(ready, nextCommit)
		if res.err != nil {
			pipeErr = res.err
			break
		}
		if err := onPage(nextCommit, res.ep); err != nil {
			pipeErr = err
			break
		}
		if err := r.exportProgress(nextCommit+1, len(pages)); err != nil {
			pipeErr = err
			break
		}
	}
	cancel()
	closeJobs()
	for res := range results {
		if res.err != nil && pipeErr == nil {
			pipeErr = res.err
		}
	}
	if pipeErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return pipeErr
	}
	return nil
}

// extractOOXPagesContext 使用多核有界滑窗并发提取OFD页面图元与几何网格表并按确定性页序归集与汇报进度
// 入参: ctx 取消上下文, pages 有序待导出页面列表, tablesByPage 预收集OFDGo.Table映射, keepPage 是否保留ep.page供矢量光栅回退
// 返回: []*ooxExtractedPage 按源页序排列的提取结果切片, error 读取、提取或取消错误
func (r *Renderer) extractOOXPagesContext(ctx context.Context, pages []RenderDocumentPage, tablesByPage map[string][]ooxExportTable, keepPage func(*ooxExtractedPage) bool) ([]*ooxExtractedPage, error) {
	extracted := make([]*ooxExtractedPage, 0, len(pages))
	err := r.streamOOXPagesContext(ctx, pages, tablesByPage, keepPage, func(_ int, ep *ooxExtractedPage) error {
		extracted = append(extracted, ep)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return extracted, nil
}

// writePPTXPagesContext 执行已校验页面切片的PPTX多核并发提取与写出，大页数启用PresentationStreamWriter边提边写
// 入参: ctx 取消上下文, pages 非空页面列表, writer 输出流, options 可选附加写出选项
// 返回: error 导出或取消错误
func (r *Renderer) writePPTXPagesContext(ctx context.Context, pages []RenderDocumentPage, writer io.Writer, options ...ooxgo.WriteOption) error {
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	tablesByPage := ooxCollectPageTables(ctx, r.reader)
	props := ooxDocProperties(r)
	writeOpts := append(r.ooxWriteOptions(props), options...)
	if len(pages) >= ooxStreamPageThreshold {
		sizes := make([][2]float64, len(pages))
		for i, pg := range pages {
			sizes[i] = [2]float64{pg.Box.W * ooxPtPerMM, pg.Box.H * ooxPtPerMM}
		}
		slideW, slideH := ooxSelectMajoritySlideSize(sizes)
		ps, err := newOOXPPTXStreamSession(writer, slideW, slideH, writeOpts)
		if err != nil {
			return err
		}
		var usedFams map[string]bool
		if r.ooxExport.EmbedFonts {
			usedFams = make(map[string]bool)
		}
		err = r.streamOOXPagesContext(ctx, pages, tablesByPage, nil, func(idx int, ep *ooxExtractedPage) error {
			if usedFams != nil {
				ooxRecordUsedFontFamilies(ep, usedFams)
			}
			return ps.PushPage(ctx, idx, ep)
		})
		if err != nil {
			ps.Abort()
			return err
		}
		var embedFonts []ooxExportEmbeddedFont
		if usedFams != nil {
			embedFonts = ooxCollectOFDEmbeddedFontsByFamilies(ctx, r, usedFams)
		}
		return ps.Close(ctx, embedFonts)
	}
	extracted, err := r.extractOOXPagesContext(ctx, pages, tablesByPage, nil)
	if err != nil {
		return err
	}
	var embedFonts []ooxExportEmbeddedFont
	if r.ooxExport.EmbedFonts {
		embedFonts = ooxCollectOFDEmbeddedFonts(ctx, r, extracted)
	}
	return ooxWriteExtractedPPTX(ctx, writer, extracted, props, embedFonts, writeOpts)
}

// renderMultiPageXLSXContext 将当前OFD文档所选页面导出为结构化XLSX工作簿（优先电子发票明细，其次OFDGo.Table与文本网格）
// 入参: ctx 取消上下文, writer 输出流, indices 零基页索引
// 返回: error 导出或取消错误
func (r *Renderer) renderMultiPageXLSXContext(ctx context.Context, writer io.Writer, indices ...int) error {
	pages, ctx, err := r.collectOOXExportPages(ctx, writer, indices)
	if err != nil {
		return err
	}
	return r.writeXLSXPagesContext(ctx, pages, writer)
}

// renderMultiPageXLSXPagesContext 将已按目标顺序收集的OFD页面导出为结构化XLSX工作簿
// 入参: ctx 取消上下文, pages 有序页面描述列表, writer 输出流, options 可选附加写出选项
// 返回: error 导出或取消错误
func (r *Renderer) renderMultiPageXLSXPagesContext(ctx context.Context, pages []RenderDocumentPage, writer io.Writer, options ...ooxgo.WriteOption) error {
	ctx, err := r.prepareOOXExport(ctx, writer)
	if err != nil {
		return err
	}
	if len(pages) == 0 {
		return fmt.Errorf("no pages found")
	}
	return r.writeXLSXPagesContext(ctx, pages, writer, options...)
}

// writeXLSXPagesContext 执行已校验页面切片的XLSX多核并发提取、续表合并与写出，大页数普通文档启用WorkbookStreamWriter边提边写
// 入参: ctx 取消上下文, pages 非空页面列表, writer 输出流, options 可选附加写出选项
// 返回: error 导出或取消错误
func (r *Renderer) writeXLSXPagesContext(ctx context.Context, pages []RenderDocumentPage, writer io.Writer, options ...ooxgo.WriteOption) error {
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	var invoices []Invoice
	if r.reader != nil && r.reader.HasInvoiceCandidates() {
		if invReport, invErr := r.reader.InvoicesContext(ctx); invErr == nil && len(invReport.Invoices) > 0 {
			invoices = invReport.Invoices
		} else if xpsContextError(ctx, invErr) {
			return invErr
		}
	}
	props := ooxDocProperties(r)
	writeOpts := append(r.ooxWriteOptions(props), options...)
	tablesByPage := ooxCollectPageTables(ctx, r.reader)
	pageOutlineTitles := ooxCollectOFDPageOutlineTitles(r.reader, pages)
	if len(invoices) == 0 && len(pages) >= ooxStreamPageThreshold {
		xs, err := newOOXXLSXStreamSession(writer, writeOpts)
		if err != nil {
			return err
		}
		xs.SetPageOutlineTitles(pageOutlineTitles)
		sampleLimit := min(len(pages), 8)
		sampleBuf := make([]*ooxExtractedPage, 0, sampleLimit)
		flushedSamples := false
		flushSamples := func() error {
			if flushedSamples {
				return nil
			}
			flushedSamples = true
			xs.InitHeaderFooter(sampleBuf)
			for i, sep := range sampleBuf {
				if err := xs.PushPage(ctx, i+1, sep, nil); err != nil {
					return err
				}
				sampleBuf[i] = nil
			}
			sampleBuf = nil
			return nil
		}
		err = r.streamOOXPagesContext(ctx, pages, tablesByPage, nil, func(idx int, ep *ooxExtractedPage) error {
			if !flushedSamples {
				sampleBuf = append(sampleBuf, ep)
				if len(sampleBuf) < sampleLimit {
					return nil
				}
				return flushSamples()
			}
			return xs.PushPage(ctx, idx+1, ep, nil)
		})
		if err == nil && !flushedSamples {
			err = flushSamples()
		}
		if err != nil {
			xs.Abort()
			return err
		}
		return xs.Close(ctx)
	}
	extracted, err := r.extractOOXPagesContext(ctx, pages, tablesByPage, nil)
	if err != nil {
		return err
	}
	return ooxWriteExtractedXLSXWithOutlines(ctx, writer, extracted, invoices, props, pageOutlineTitles, writeOpts)
}

// renderMultiPageDOCXContext 将当前OFD文档所选页面流式重组为原生可编辑DOCX文档
// 入参: ctx 取消上下文, writer 输出流, indices 零基页索引
// 返回: error 导出或取消错误
func (r *Renderer) renderMultiPageDOCXContext(ctx context.Context, writer io.Writer, indices ...int) error {
	pages, ctx, err := r.collectOOXExportPages(ctx, writer, indices)
	if err != nil {
		return err
	}
	return r.writeDOCXPagesContext(ctx, pages, writer)
}

// renderMultiPageDOCXPagesContext 将已按目标顺序收集的OFD页面流式重组为原生可编辑DOCX文档
// 入参: ctx 取消上下文, pages 有序页面描述列表, writer 输出流, options 可选附加写出选项
// 返回: error 导出或取消错误
func (r *Renderer) renderMultiPageDOCXPagesContext(ctx context.Context, pages []RenderDocumentPage, writer io.Writer, options ...ooxgo.WriteOption) error {
	ctx, err := r.prepareOOXExport(ctx, writer)
	if err != nil {
		return err
	}
	if len(pages) == 0 {
		return fmt.Errorf("no pages found")
	}
	return r.writeDOCXPagesContext(ctx, pages, writer, options...)
}

// writeDOCXPagesContext 执行已校验页面切片的DOCX多核并发提取、流式重组与写出，Exact模式与大页数启用WordStreamWriter边提边写
// 入参: ctx 取消上下文, pages 非空页面列表, writer 输出流, options 可选附加写出选项
// 返回: error 导出或取消错误
func (r *Renderer) writeDOCXPagesContext(ctx context.Context, pages []RenderDocumentPage, writer io.Writer, options ...ooxgo.WriteOption) error {
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	tablesByPage := ooxCollectPageTables(ctx, r.reader)
	minKeepPaths := 3
	if r.ooxExport.PreserveVectors != nil && !*r.ooxExport.PreserveVectors {
		minKeepPaths = 2
	}
	keepPage := func(ep *ooxExtractedPage) bool {
		return len(ep.paths) >= minKeepPaths && len(ep.texts) > 0
	}
	outlineLevels := make(map[string]int)
	if r.reader != nil {
		if outlines, oErr := r.reader.Outlines(); oErr == nil && len(outlines) > 0 {
			ooxCollectOutlineLevels(outlines, 1, outlineLevels)
		}
	}
	bookmarks := ooxCollectOFDBookmarks(r.reader, pages)
	props := ooxDocProperties(r)
	writeOpts := append(r.ooxWriteOptions(props), options...)
	useStream := r.ooxExport.LayoutMode == OOXLayoutExact || len(pages) >= ooxStreamPageThreshold
	if useStream {
		sw, err := ooxgo.NewWordStreamWriter(writer, writeOpts...)
		if err != nil {
			return err
		}
		sink := newOOXDocxStreamSink(sw)
		sampleLimit := min(len(pages), 8)
		if r.ooxExport.LayoutMode == OOXLayoutExact {
			sampleLimit = 1
		}
		sampleBuf := make([]*ooxExtractedPage, 0, sampleLimit)
		var usedFams map[string]bool
		if r.ooxExport.EmbedFonts {
			usedFams = make(map[string]bool)
		}
		var em *ooxDocxEmitter
		initAndFlushSamples := func() error {
			if em != nil {
				return nil
			}
			bodySize := ooxInferBodyFontSize(sampleBuf)
			em = newOOXDocxEmitter(sink, nil, sampleBuf, len(pages), bodySize, outlineLevels, bookmarks, r.ooxExport)
			for i, sep := range sampleBuf {
				if err := em.PushPage(ctx, i, sep, true); err != nil {
					return err
				}
				sampleBuf[i] = nil
			}
			sampleBuf = nil
			return nil
		}
		err = r.streamOOXPagesContext(ctx, pages, tablesByPage, keepPage, func(idx int, ep *ooxExtractedPage) error {
			ep.ooxExport = r.ooxExport
			if usedFams != nil {
				ooxRecordUsedFontFamilies(ep, usedFams)
			}
			if em == nil {
				sampleBuf = append(sampleBuf, ep)
				if len(sampleBuf) < sampleLimit {
					return nil
				}
				return initAndFlushSamples()
			}
			return em.PushPage(ctx, idx, ep, true)
		})
		if err == nil && em == nil && len(sampleBuf) > 0 {
			err = initAndFlushSamples()
		}
		if err == nil {
			err = sink.Flush()
		}
		if err != nil {
			sw.Abort()
			return err
		}
		if usedFams != nil {
			for _, ef := range ooxCollectOFDEmbeddedFontsByFamilies(ctx, r, usedFams) {
				if err := sw.AddEmbeddedFont(ooxgo.WordEmbeddedFont{
					Family: ef.family,
					Style:  ef.style,
					Data:   ef.data,
					Subset: true,
				}); err != nil {
					sw.Abort()
					return err
				}
			}
		}
		return sw.CloseContext(ctx)
	}
	extracted, err := r.extractOOXPagesContext(ctx, pages, tablesByPage, keepPage)
	if err != nil {
		return err
	}
	var embedFonts []ooxExportEmbeddedFont
	if r.ooxExport.EmbedFonts {
		embedFonts = ooxCollectOFDEmbeddedFonts(ctx, r, extracted)
	}
	return ooxWriteExtractedDOCXWithBookmarks(ctx, writer, extracted, props, outlineLevels, bookmarks, embedFonts, r.ooxExport, writeOpts)
}

// ooxDefaultFontCache 返回跨文档并发共享的默认ooxgo系统字体缓存，按需仅初始化一次
// 返回: *ooxgo.FontCache 共享字体缓存
func (r *Runtime) ooxDefaultFontCache() *ooxgo.FontCache {
	if r == nil {
		defaultOOXFontOnce.Do(func() {
			defaultOOXFontCache = ooxgo.NewFontCache(ooxgo.FontOptions{})
		})
		return defaultOOXFontCache
	}
	if slot := r.ooxFontCache.Load(); slot != nil {
		return slot.cache.(*ooxgo.FontCache)
	}
	r.ooxFontOnce.Do(func() {
		r.ooxFontCache.Store(&runtimeCacheSlot{cache: ooxgo.NewFontCache(ooxgo.FontOptions{})})
	})
	return r.ooxFontCache.Load().cache.(*ooxgo.FontCache)
}
