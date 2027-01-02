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
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"hash"
	"hash/maphash"
	"html"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"math/bits"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"github.com/xiaoqidun/gfxgo"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	"github.com/xiaoqidun/pdfgo"
)

// svgCreatorMetadata 记录SVG制作软件，不参与页面绘制
const svgCreatorMetadata = `<metadata>` + creatorXMP + `</metadata>`

// svgDefaultPrecision 指定纯矢量SVG路径默认毫米小数位数
const svgDefaultPrecision = 3

// svgHexDigits 提供十六进制颜色编码字符表
const svgHexDigits = "0123456789abcdef"

// svgNamespace 表示SVG预览文档命名空间
const svgNamespace = "http://www.w3.org/2000/svg"

// SVG路径合并模式枚举
const (
	// SVGPathMergeAuto 仅同行紧邻合并并在安全小窗口内封顶
	SVGPathMergeAuto SVGPathMergeMode = iota
	// SVGPathMergeOff 完全禁用路径合并
	SVGPathMergeOff
	// SVGPathMergeFull 无窗口上限全量跨行合并
	SVGPathMergeFull
)

// svgBodySpillLimit 限制单页SVG顶部defs聚合的最大内存缓冲，超过后自动切换流式直写
const svgBodySpillLimit = 2 << 20

// svgEmbeddedImageDefLimit 限制单张内嵌图像进入顶部defs聚合的原始字节上限，超限时直接流式内联写出
const svgEmbeddedImageDefLimit = 256 << 10

// svgBase62Chars 定义SVG紧凑字形ID使用的62进制合法字符表
const svgBase62Chars = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

// svgPixelHashSeed1与svgPixelHashSeed2提供进程内高速128位非加密哈希双种子
var (
	svgPixelHashSeed1 = maphash.MakeSeed()
	svgPixelHashSeed2 = maphash.MakeSeed()
)

// svgFracTable1/2/3为L1常驻去尾零小数查表，总占用不足5KB
var (
	svgFracTablesOnce  sync.Once
	svgFracTablesReady atomic.Bool
	svgFracTable1      [10][2]byte
	svgFracTable2      [100][3]byte
	svgFracLen2        [100]uint8
	svgFracTable3      [1000][4]byte
	svgFracLen3        [1000]uint8
)

// svgFragPrefixSeq 为模板与签章共享片段分配进程内唯一的极短局部定义命名空间前缀
var svgFragPrefixSeq atomic.Uint64

// svgBufioWriterPool、svgBase64BufPool、svgBytesBufPool与svgVisitorPool复用SVG输出与遍历对象
var (
	svgBufioWriterPool = sync.Pool{
		New: func() any {
			return bufio.NewWriterSize(io.Discard, 32<<10)
		},
	}
	svgBase64BufPool = sync.Pool{
		New: func() any {
			buf := make([]byte, 64<<10)
			return &buf
		},
	}
	svgBytesBufPool = sync.Pool{
		New: func() any {
			return bytes.NewBuffer(make([]byte, 0, 64<<10))
		},
	}
	svgVisitorPool = sync.Pool{
		New: func() any {
			return &svgPageVisitor{}
		},
	}
	svgGlyphOutlinePool = sync.Pool{
		New: func() any {
			return &svgGlyphOutlineBuilder{path: make(GeometryPath, 0, 128)}
		},
	}
)

// svgCompactGlyphCacheKey 区分跨渲染器共享的紧凑预序列化毫米级SVG字形缓存
type svgCompactGlyphCacheKey struct{}

// svgCompactGlyphKey 按字体内容摘要、字形编号、精度与缩放矩阵索引预序列化毫米级字形路径
type svgCompactGlyphKey struct {
	digest     [32]byte
	glyph      uint16
	prec       uint8
	a, b, c, d uint64
}

// svgCompactGlyphEntry 保存局部单位坐标系下的预序列化相对字形路径与包围盒
type svgCompactGlyphEntry struct {
	d     string
	fbox  Box
	valid bool
}

// svgGlyphFragmentDef 保存模板或签章SVG片段中可被主页面去重复用的字形路径定义
type svgGlyphFragmentDef struct {
	id string
	d  string
}

// svgClipHashKey 使用双种子128位非加密哈希及长度区分页内SVG裁剪路径定义
type svgClipHashKey struct {
	h1      uint64
	h2      uint64
	length  int
	evenOdd bool
}

// svgDirectGlyphBuilder 直接将Outliner.Path输出的字形坐标线性缩放并量化为毫米级定点指令，跳过GeometrySegment构造
type svgDirectGlyphBuilder struct {
	ops       []svgQuantOp
	rawXY     []float64
	m         Matrix
	fscale    float64
	minX      float64
	minY      float64
	maxX      float64
	maxY      float64
	minQX     int64
	minQY     int64
	maxQX     int64
	maxQY     int64
	recordRaw bool
	hasPoint  bool
	open      bool
	invalid   bool
}

// svgGlyphOutlineBuilder 提供可池化复用的字形轮廓构建缓冲，消除频繁扩容导致的堆分配
type svgGlyphOutlineBuilder struct {
	path GeometryPath
}

// svgPrescanTextKey 按原始TextCode切片指针、数量与页内字体序号定位预扫字形编号序列
type svgPrescanTextKey struct {
	ptr    *TextCode
	count  int
	fontID uint32
}

// svgPrescanTextEntry 记录预扫字形编号序列在复用缓冲中的区间与分片长度起始偏移
type svgPrescanTextEntry struct {
	idStart   int
	idLen     int
	lensStart int
}

// packed1BitImage 为支持1-bit打包位图零展开直读的隐式接口
type packed1BitImage interface {
	Bounds() image.Rectangle
	Packed1Bit() ([]byte, int, bool)
}

// svgDeferredInlineImage 保存内嵌大图在聚合主缓冲中的延迟Base64流式插入点
type svgDeferredInlineImage struct {
	offset int
	data   []byte
}

// svgQuantOp 保存单遍量化后的路径指令与定点坐标，消除二次math.Round遍历
type svgQuantOp struct {
	verb               GeometryVerb
	x, y               int64
	c1x, c1y, c2x, c2y int64
}

// svgEmbeddedImageDefKey 按规范图像内容名与像素尺寸去重内嵌Base64图像定义
type svgEmbeddedImageDefKey struct {
	name   string
	width  int
	height int
}

// svgEMGlyphKey 按页内字体序号、字形编号与伪粗体标志索引预扫字形频次
type svgEMGlyphKey struct {
	fontID  uint32
	glyphID uint16
	flags   uint8
}

// svgDirectGlyphDef 记录已定义进defs的毫米级直出字形标识、基准变换与包围盒
type svgDirectGlyphDef struct {
	defID      string
	baseLinear Matrix
	baseInv    Matrix
	fbox       Box
	valid      bool
}

// svgEMGlyphDef 记录已定义进defs的单位EM字形标识与页面基准变换
type svgEMGlyphDef struct {
	defID      string
	baseLinear Matrix
	baseInv    Matrix
}

// svgGlyphBodyKey 按页内字体序号、字形编号、字号、伪粗斜标志及线性矩阵(a,b,c,d)索引内联合并与回退毫米字形
type svgGlyphBodyKey struct {
	fontID     uint32
	glyphID    uint16
	flags      uint8
	size       uint64
	a, b, c, d uint64
}

// svgCachedGlyphBody 缓存页内同线性变换字形的局部紧凑相对路径片段与量化度量
type svgCachedGlyphBody struct {
	off    int
	length int
	box    svgIntBox
	fbox   Box
	startX int64
	startY int64
	endX   int64
	endY   int64
	ops    int
	valid  bool
}

// svgResourceCacheKey 区分共享的图片编码缓存
type svgResourceCacheKey struct{}

// svgImageIndexCacheKey 区分跨渲染器共享的SVG图像资源名轻量索引
type svgImageIndexCacheKey struct{}

// svgTemplateCacheKey 区分跨渲染器共享的模板页SVG片段缓存
type svgTemplateCacheKey struct{}

// svgStampCacheKey 区分跨渲染器共享的签章SVG片段缓存
type svgStampCacheKey struct{}

// svgPreviewConfigKey 标识RenderPreviewContext传递的SVG无损瘦身与零拷贝选项
type svgPreviewConfigKey struct{}

// svgPreviewConfig 保存单次SVG预览渲染的扩展控制选项
type svgPreviewConfig struct {
	knownResource             func(name string) bool
	readOnlyResources         bool
	imageURLPrefix            string
	mergeGlyphPaths           bool
	omitMetadata              bool
	omitImageOrientationStyle bool
	onPageLinks               func([]PageLink)
}

// svgPendingUseItem 保存同行同Y待归组输出的单条复用字形信息
type svgPendingUseItem struct {
	qx    int64
	defID string
}

// renderCtxWriter 在流式编码写入路径按分块与字节步长检查上下文取消
type renderCtxWriter struct {
	ctx     context.Context
	w       io.Writer
	pending int
	writes  int
}

// svgIntBox 保存量化后的二维整数包围盒
type svgIntBox struct {
	minX int64
	minY int64
	maxX int64
	maxY int64
}

// svgPathCursor 跟踪紧凑相对路径序列化的定点坐标与平滑曲线控制点状态
type svgPathCursor struct {
	curX         int64
	curY         int64
	startX       int64
	startY       int64
	prevCtrlX    int64
	prevCtrlY    int64
	hasPath      bool
	hasQuadCtrl  bool
	hasCubicCtrl bool
	lastCmd      byte
}

// svgImageKey 按原图及输出精度复用图片编码，避免不同显示尺寸共用低清结果
type svgImageKey struct {
	image image.Image
	size  image.Point
}

// svgImageResourceKey 按像素、压缩策略、目标尺寸与无损PNG等级区分编码结果
type svgImageResourceKey struct {
	digest   [32]byte
	options  CompressionOptions
	target   image.Point
	pngLevel int
}

// svgImageIndexKey 按归档标识、资源路径、只读内存切片指纹、合成效果、压缩策略、PNG等级、目标尺寸与补边模式定位已知SVG图像资源
type svgImageIndexKey struct {
	archiveID        uint64
	resPath          string
	maskPath         string
	resMem           bool
	resLen           int
	resDigest        [2]uint64
	maskMem          bool
	maskLen          int
	maskDigest       [2]uint64
	alpha            uint8
	ignorePathCase   bool
	relaxMask        bool
	transparentStamp bool
	compression      CompressionOptions
	pngLevel         int
	target           image.Point
	axisAligned      bool
}

// svgImageIndexEntry 保存已知SVG图像资源的稳定名称、MIME类型、原始像素尺寸与透明补边宽度
type svgImageIndexEntry struct {
	name   string
	mime   string
	width  int
	height int
	pad    int
}

// svgStampKey 按印章128位内容哈希、长度、类型、物理尺寸、裁剪、分辨率、精度、合并模式、压缩、兼容选项、资源模式与打印过滤区分共享SVG片段
type svgStampKey struct {
	dataHash        [2]uint64
	dataLen         int
	kind            string
	width, height   float64
	clip            Box
	clipped         bool
	dpi             float64
	precision       int
	pathMerge       SVGPathMergeOptions
	mergeGlyphPaths bool
	imageURLPrefix  string
	printing        bool
	printContents   string
	annotations     bool
	externalImages  bool
	compression     CompressionOptions
	pngLevel        int
	compat          CompatibilityOptions
}

// svgStampFragment 保存局部原点渲染的可复用签章SVG片段及关联外部图片、裁剪定义、字形定义与命名空间化局部定义
type svgStampFragment struct {
	markup      []byte
	rawDefs     []byte
	idPrefix    string
	defPrefixes []string
	images      []SVGImage
	clipDefs    []svgClipDef
	glyphDefs   []svgGlyphFragmentDef
}

// svgBytesDefEntry 保存页内maphash桶中的原始字节内容与去重定义标识，保证零哈希碰撞风险
type svgBytesDefEntry struct {
	data []byte
	id   string
}

// svgStrokeMergeKey 标识可安全合并为单条原生SVG路径的连续纯色实线描边样式
type svgStrokeMergeKey struct {
	color      color.RGBA
	width      float64
	cap        string
	join       string
	miterLimit float64
	clipID     string
}

// svgClipDef 保存原生SVG裁剪路径标识、路径数据与奇偶裁剪规则标志
type svgClipDef struct {
	id      string
	path    string
	evenOdd bool
}

// svgTemplateKey 按模板页、视口、精度、合并模式、分辨率、压缩、PNG等级、兼容选项与资源模式区分共享SVG片段
type svgTemplateKey struct {
	template        *PageContent
	width           float64
	height          float64
	offsetX         float64
	offsetY         float64
	dpi             float64
	precision       int
	pathMerge       SVGPathMergeOptions
	mergeGlyphPaths bool
	imageURLPrefix  string
	printing        bool
	printContents   string
	externalImages  bool
	compression     CompressionOptions
	pngLevel        int
	compat          CompatibilityOptions
	renderingStamp  bool
}

// svgTemplateFragment 保存可复用的模板页SVG片段、关联外部资源、裁剪定义、字形定义、命名空间化局部定义与本地TextRun
type svgTemplateFragment struct {
	markup        []byte
	rawDefs       []byte
	idPrefix      string
	defPrefixes   []string
	images        []SVGImage
	clipDefs      []svgClipDef
	glyphDefs     []svgGlyphFragmentDef
	actionSources []actionSource
	textRuns      []TextRun
}

// svgObjectGroup 记录编辑分组的稳定路径，不把底纹内部绘制当作成员
type svgObjectGroup struct {
	path      string
	next      int
	composite bool
	template  bool
	silent    bool
}

// svgExportObject 保存导出图元切片或页块中待匹配的页面顶层对象及标识
type svgExportObject struct {
	object GraphicObject
	id     string
}

// svgPageVisitor 原生遍历OFD页面并直接流式写出紧凑SVG及分离资源
type svgPageVisitor struct {
	ctx                   context.Context
	renderer              *Renderer
	geometry              GeometryBackend
	writer                io.Writer
	defsWriter            io.Writer
	defsAgg               *bytes.Buffer
	bodyAgg               *bytes.Buffer
	deferredInlineImages  []svgDeferredInlineImage
	spill                 func() error
	width, height         float64
	images                []SVGImage
	imageNames            map[svgImageKey]string
	externalImages        bool
	hasObjects            bool
	transparentEdges      map[image.Image]transparentEdgeResult
	seen                  map[string]bool
	glyphFragSeen         map[string]string
	clipRects             map[Box]string
	clipDefsByKey         map[svgClipHashKey]string
	hashSeed              maphash.Seed
	gradDefs              map[uint64][]svgBytesDefEntry
	embeddedImgDefs       map[svgEmbeddedImageDefKey]string
	embeddedImgPtrs       map[svgImageKey]string
	largeImgSeen          map[svgEmbeddedImageDefKey]struct{}
	glyphFontIDs          map[[32]byte]uint32
	glyphFontPtrIDs       map[*PreparedFont]uint32
	glyphFontSeq          uint32
	glyphPrescan          map[svgEMGlyphKey]uint16
	prescanGlyphDefID     map[svgEMGlyphKey]string
	prescanText           map[svgPrescanTextKey]svgPrescanTextEntry
	prescanGlyphIDs       []uint16
	prescanCodeLens       []int
	directGlyphDefs       map[svgEMGlyphKey]svgDirectGlyphDef
	glyphSeen             map[svgEMGlyphKey]uint8
	glyphDefs             map[svgEMGlyphKey]svgEMGlyphDef
	fallbackGlyphSeen     map[svgGlyphBodyKey]uint8
	fallbackGlyphDefs     map[svgGlyphBodyKey]string
	glyphBodies           map[svgGlyphBodyKey]svgCachedGlyphBody
	glyphBodyArena        []byte
	shapeSeen             map[[2]uint64]struct{}
	shapeDefs             map[[2]uint64]string
	objects               map[*GraphicObject]string
	exportObjects         []svgExportObject
	exportCursor          int
	objectStack           []svgObjectGroup
	seenTemplates         map[string]bool
	suppressObjects       int
	clipDefs              []svgClipDef
	glyphFragDefs         []svgGlyphFragmentDef
	nestedDefPrefixes     []string
	tplIDMap              map[string]string
	collectClips          bool
	collectText           bool
	collectLinks          bool
	actionSources         []actionSource
	ignoreKnownResources  bool
	knownResource         func(name string) bool
	readOnlyResources     bool
	imageURLPrefix        string
	escapedImageURLPrefix string
	mergeGlyphPaths       bool
	hasSVGDefs            bool
	buildingPatternDef    bool
	patternPageRelative   bool
	defSeq                *int
	glyphDefSeq           *int
	pathMerge             SVGPathMergeOptions
	idPrefix              string
	escapedIDPrefix       string
	precision             int
	pathCount             int
	scratch               []byte
	scopeScratch          []byte
	defBuf                []byte
	pathData              []byte
	qOps                  []svgQuantOp
	emPaths               []GeometryPath
	glyphScratch          []GeometrySegment
	glyphOutlineBuf       svgGlyphOutlineBuilder
	directGlyphBuilder    svgDirectGlyphBuilder
	trEntryBuf            []textGlyphTransformEntry
	trGlyphBuf            []textGlyph
	textDepth             int
	b64Buf                *[]byte
	pendingPath           []byte
	pendingFill           color.RGBA
	pendingClipID         string
	pendingCursor         svgPathCursor
	pendingRowBox         svgIntBox
	pendingUnionBox       svgIntBox
	pendingOps            int
	pendingHasUnion       bool
	pendingHasPath        bool
	pendingMicroGrid      bool
	pendingUses           []byte
	pendingUseMat         Matrix
	pendingUseHasMat      bool
	pendingUseIsIdentity  bool
	useRowActive          bool
	useRowY               int64
	useRowPrec            int
	useRowScale           int64
	useRowItems           []svgPendingUseItem
	pendingStrokePath     []byte
	pendingStrokeKey      svgStrokeMergeKey
	pendingStrokeCursor   svgPathCursor
	pendingStrokeOps      int
	pendingHasStroke      bool
	styleGroupDepth       uint8
	styleGroupClip        string
	styleGroupFill        color.RGBA
	styleGroupHasFill     bool
	glyphMatGroupOpen     bool
	glyphMatGroup         Matrix
	pattern               bool
	patternReferences     map[*Pattern]bool
	patternPage           *Matrix
	stampStack            map[svgStampKey]bool
	text                  PageText
	err                   error
}

// SVGPathMergeMode 定义SVG纯色填充路径合并策略
type SVGPathMergeMode uint8

// SVGPathMergeOptions 配置SVG纯色填充路径合并策略及安全窗口上限
// Mode默认为SVGPathMergeAuto，MaxExtent(默认16毫米)、MaxOps(默认160)、MaxBytes(默认2048)仅在自动模式下生效
type SVGPathMergeOptions struct {
	Mode      SVGPathMergeMode
	MaxExtent float64
	MaxOps    int
	MaxBytes  int
}

// SVGFont SVG引用的字体资源，Name为CSS字体族标识，Data为只读字体数据
type SVGFont struct {
	Name   string
	Weight int
	Style  string
	Data   []byte
}

// SVGImage SVG引用的图片资源，Name为图片地址，Data为只读图片数据
type SVGImage struct {
	Name string
	MIME string
	Data []byte
}

// SVGResources SVG引用的字体和图片资源，TrustedSVG表示输出由受控内置后端经安全转义生成
type SVGResources struct {
	Fonts      []SVGFont
	Images     []SVGImage
	TrustedSVG bool
}

// PreviewOptions 指定页面显示方式，光栅预览不提供SVG对象分组
// RasterFormat指定光栅预览编码格式，空或"png"为PNG，"jpeg"/"jpg"(不区分大小写)为JPEG；JPEGQuality非正数默认85
// PNGCompressionLevel指定光栅预览及矢量预览需重编图像的无损PNG压缩等级(PNGNoCompression或1至9，0默认3，1为最快压缩无损)
// RasterResourceKey指定可选光栅预览稳定资源名，非空时复用该键并跳过整页图像SHA-256计算
// KnownResources与KnownResource标识调用方已持有的资源以避免重复返回数据，ReadOnlyResources为true时返回只读共享字节切片
// IDPrefix指定SVG内部局部ID前缀，ImageURLPrefix非空时为外链图片href追加转义前缀
// Precision指定纯矢量路径毫米坐标小数位数(非正数默认3位)，PathMerge覆盖单次渲染的路径合并策略
// MergeGlyphPaths禁用字形与形状<use>复用，内联路径仍遵循当前PathMerge合并策略与安全窗口上限
// OmitMetadata省略预览SVG头部<metadata>块，OmitImageOrientationStyle省略外层image-orientation内联样式分组
type PreviewOptions struct {
	Raster                    bool
	RasterFormat              string
	JPEGQuality               int
	PNGCompressionLevel       int
	RasterResourceKey         string
	Objects                   bool
	KnownResources            map[string]bool
	KnownResource             func(name string) bool
	ReadOnlyResources         bool
	IDPrefix                  string
	ImageURLPrefix            string
	Precision                 int
	PathMerge                 *SVGPathMergeOptions
	MergeGlyphPaths           bool
	OmitMetadata              bool
	OmitImageOrientationStyle bool
}

// appendSVGBase62 将非负整数追加为最短Base62编码字节
// 入参: dst 目标切片, n 非负整数
// 返回: []byte 追加后的切片
func appendSVGBase62(dst []byte, n int) []byte {
	if n == 0 {
		return append(dst, '0')
	}
	var tmp [12]byte
	i := len(tmp)
	for n > 0 {
		i--
		tmp[i] = svgBase62Chars[n%62]
		n /= 62
	}
	return append(dst, tmp[i:]...)
}

// ensureSVGFracTables 按需预构建1至3位去尾零小数查表供appendSVGCoord无除法直出
func ensureSVGFracTables() {
	svgFracTablesOnce.Do(func() {
		for i := 1; i < 10; i++ {
			svgFracTable1[i] = [2]byte{'.', byte('0' + i)}
		}
		for i := 1; i < 100; i++ {
			d1, d2 := byte('0'+i/10), byte('0'+i%10)
			svgFracTable2[i][0] = '.'
			svgFracTable2[i][1] = d1
			if d2 != '0' {
				svgFracTable2[i][2] = d2
				svgFracLen2[i] = 3
			} else {
				svgFracLen2[i] = 2
			}
		}
		for i := 1; i < 1000; i++ {
			d1, d2, d3 := byte('0'+i/100), byte('0'+(i/10)%10), byte('0'+i%10)
			svgFracTable3[i][0] = '.'
			svgFracTable3[i][1] = d1
			if d3 != '0' {
				svgFracTable3[i][2] = d2
				svgFracTable3[i][3] = d3
				svgFracLen3[i] = 4
			} else if d2 != '0' {
				svgFracTable3[i][2] = d2
				svgFracLen3[i] = 3
			} else {
				svgFracLen3[i] = 2
			}
		}
		svgFracTablesReady.Store(true)
	})
}

// memSliceFingerprint 计算只读内存切片长度与128位双种子高速内容哈希，避免复用缓冲碰撞串图
// 入参: data 只读字节切片
// 返回: int 字节长度, [2]uint64 128位内容哈希
func memSliceFingerprint(data []byte) (int, [2]uint64) {
	if len(data) == 0 {
		return 0, [2]uint64{}
	}
	h1, h2 := svgHash128Bytes(data)
	return len(data), [2]uint64{h1, h2}
}

// acquireSVGBytesBuf 从对象池借用字节缓冲区
// 返回: *bytes.Buffer 已重置的缓冲区
func acquireSVGBytesBuf() *bytes.Buffer {
	buf := svgBytesBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

// releaseSVGBytesBuf 归还字节缓冲区至对象池，超过2MiB的大缓冲不滞留内存
// 入参: buf 待归还缓冲区
func releaseSVGBytesBuf(buf *bytes.Buffer) {
	if buf == nil {
		return
	}
	if buf.Cap() > 2<<20 {
		return
	}
	buf.Reset()
	svgBytesBufPool.Put(buf)
}

// acquireSVGVisitor 从对象池借用SVG页面访问器
// 返回: *svgPageVisitor 访问器实例
func acquireSVGVisitor() *svgPageVisitor {
	return svgVisitorPool.Get().(*svgPageVisitor)
}

// releaseSVGVisitor 清理指针与超限容器并将SVG页面访问器归还对象池
// 入参: v 待归还访问器
func releaseSVGVisitor(v *svgPageVisitor) {
	if v == nil {
		return
	}
	if v.b64Buf != nil {
		svgBase64BufPool.Put(v.b64Buf)
		v.b64Buf = nil
	}
	clearSVGMap := func(n int) bool { return n <= 4096 }
	if v.seen != nil {
		if clearSVGMap(len(v.seen)) {
			clear(v.seen)
		} else {
			v.seen = nil
		}
	}
	if v.glyphFragSeen != nil {
		if clearSVGMap(len(v.glyphFragSeen)) {
			clear(v.glyphFragSeen)
		} else {
			v.glyphFragSeen = nil
		}
	}
	if v.transparentEdges != nil {
		if clearSVGMap(len(v.transparentEdges)) {
			clear(v.transparentEdges)
		} else {
			v.transparentEdges = nil
		}
	}
	if v.imageNames != nil {
		if clearSVGMap(len(v.imageNames)) {
			clear(v.imageNames)
		} else {
			v.imageNames = nil
		}
	}
	if v.clipRects != nil {
		if clearSVGMap(len(v.clipRects)) {
			clear(v.clipRects)
		} else {
			v.clipRects = nil
		}
	}
	if v.clipDefsByKey != nil {
		if clearSVGMap(len(v.clipDefsByKey)) {
			clear(v.clipDefsByKey)
		} else {
			v.clipDefsByKey = nil
		}
	}
	if v.gradDefs != nil {
		if clearSVGMap(len(v.gradDefs)) {
			clear(v.gradDefs)
		} else {
			v.gradDefs = nil
		}
	}
	if v.embeddedImgDefs != nil {
		if clearSVGMap(len(v.embeddedImgDefs)) {
			clear(v.embeddedImgDefs)
		} else {
			v.embeddedImgDefs = nil
		}
	}
	if v.embeddedImgPtrs != nil {
		if clearSVGMap(len(v.embeddedImgPtrs)) {
			clear(v.embeddedImgPtrs)
		} else {
			v.embeddedImgPtrs = nil
		}
	}
	if v.largeImgSeen != nil {
		if clearSVGMap(len(v.largeImgSeen)) {
			clear(v.largeImgSeen)
		} else {
			v.largeImgSeen = nil
		}
	}
	if v.glyphFontIDs != nil {
		if clearSVGMap(len(v.glyphFontIDs)) {
			clear(v.glyphFontIDs)
		} else {
			v.glyphFontIDs = nil
		}
	}
	if v.glyphFontPtrIDs != nil {
		if clearSVGMap(len(v.glyphFontPtrIDs)) {
			clear(v.glyphFontPtrIDs)
		} else {
			v.glyphFontPtrIDs = nil
		}
	}
	if v.glyphPrescan != nil {
		if clearSVGMap(len(v.glyphPrescan)) {
			clear(v.glyphPrescan)
		} else {
			v.glyphPrescan = nil
		}
	}
	if v.prescanText != nil {
		if clearSVGMap(len(v.prescanText)) {
			clear(v.prescanText)
		} else {
			v.prescanText = nil
		}
	}
	if cap(v.prescanGlyphIDs) > 16384 {
		v.prescanGlyphIDs = nil
	} else {
		v.prescanGlyphIDs = v.prescanGlyphIDs[:0]
	}
	if cap(v.prescanCodeLens) > 4096 {
		v.prescanCodeLens = nil
	} else {
		v.prescanCodeLens = v.prescanCodeLens[:0]
	}
	if v.directGlyphDefs != nil {
		if clearSVGMap(len(v.directGlyphDefs)) {
			clear(v.directGlyphDefs)
		} else {
			v.directGlyphDefs = nil
		}
	}
	if v.glyphSeen != nil {
		if clearSVGMap(len(v.glyphSeen)) {
			clear(v.glyphSeen)
		} else {
			v.glyphSeen = nil
		}
	}
	if v.glyphDefs != nil {
		if clearSVGMap(len(v.glyphDefs)) {
			clear(v.glyphDefs)
		} else {
			v.glyphDefs = nil
		}
	}
	if v.fallbackGlyphSeen != nil {
		if clearSVGMap(len(v.fallbackGlyphSeen)) {
			clear(v.fallbackGlyphSeen)
		} else {
			v.fallbackGlyphSeen = nil
		}
	}
	if v.fallbackGlyphDefs != nil {
		if clearSVGMap(len(v.fallbackGlyphDefs)) {
			clear(v.fallbackGlyphDefs)
		} else {
			v.fallbackGlyphDefs = nil
		}
	}
	if v.glyphBodies != nil {
		if clearSVGMap(len(v.glyphBodies)) {
			clear(v.glyphBodies)
		} else {
			v.glyphBodies = nil
		}
	}
	if v.prescanGlyphDefID != nil {
		if clearSVGMap(len(v.prescanGlyphDefID)) {
			clear(v.prescanGlyphDefID)
		} else {
			v.prescanGlyphDefID = nil
		}
	}
	if v.shapeSeen != nil {
		if clearSVGMap(len(v.shapeSeen)) {
			clear(v.shapeSeen)
		} else {
			v.shapeSeen = nil
		}
	}
	if v.shapeDefs != nil {
		if clearSVGMap(len(v.shapeDefs)) {
			clear(v.shapeDefs)
		} else {
			v.shapeDefs = nil
		}
	}
	if v.objects != nil {
		if clearSVGMap(len(v.objects)) {
			clear(v.objects)
		} else {
			v.objects = nil
		}
	}
	if v.patternReferences != nil {
		clear(v.patternReferences)
	}
	if v.seenTemplates != nil {
		clear(v.seenTemplates)
	}
	if v.stampStack != nil {
		clear(v.stampStack)
	}
	clear(v.deferredInlineImages)
	v.deferredInlineImages = v.deferredInlineImages[:0]
	resetBytes := func(b []byte) []byte {
		if cap(b) > 256<<10 {
			return nil
		}
		return b[:0]
	}
	v.scratch = resetBytes(v.scratch)
	v.scopeScratch = resetBytes(v.scopeScratch)
	v.defBuf = resetBytes(v.defBuf)
	v.pathData = resetBytes(v.pathData)
	v.pendingPath = resetBytes(v.pendingPath)
	v.pendingUses = resetBytes(v.pendingUses)
	v.useRowActive = false
	v.useRowY = 0
	v.useRowPrec = 0
	v.useRowScale = 0
	clear(v.useRowItems)
	if cap(v.useRowItems) > 512 {
		v.useRowItems = nil
	} else {
		v.useRowItems = v.useRowItems[:0]
	}
	v.collectLinks = false
	clear(v.actionSources)
	v.actionSources = v.actionSources[:0]
	v.glyphDefSeq = nil
	v.glyphBodyArena = resetBytes(v.glyphBodyArena)
	if cap(v.qOps) > 4096 {
		v.qOps = nil
	} else {
		v.qOps = v.qOps[:0]
	}
	clear(v.emPaths)
	if cap(v.emPaths) > 1024 {
		v.emPaths = nil
	} else {
		v.emPaths = v.emPaths[:0]
	}
	if cap(v.glyphScratch) > 4096 {
		v.glyphScratch = nil
	} else {
		v.glyphScratch = v.glyphScratch[:0]
	}
	if cap(v.glyphOutlineBuf.path) > 4096 {
		v.glyphOutlineBuf.path = nil
	} else {
		v.glyphOutlineBuf.path = v.glyphOutlineBuf.path[:0]
	}
	if cap(v.directGlyphBuilder.ops) > 4096 {
		v.directGlyphBuilder.ops = nil
	} else {
		v.directGlyphBuilder.ops = v.directGlyphBuilder.ops[:0]
	}
	clear(v.trEntryBuf)
	if cap(v.trEntryBuf) > 1024 {
		v.trEntryBuf = nil
	} else {
		v.trEntryBuf = v.trEntryBuf[:0]
	}
	clear(v.trGlyphBuf)
	if cap(v.trGlyphBuf) > 2048 {
		v.trGlyphBuf = nil
	} else {
		v.trGlyphBuf = v.trGlyphBuf[:0]
	}
	clear(v.images)
	v.images = nil
	clear(v.exportObjects)
	v.exportObjects = nil
	clear(v.objectStack)
	v.objectStack = v.objectStack[:0]
	clear(v.clipDefs)
	v.clipDefs = nil
	clear(v.glyphFragDefs)
	v.glyphFragDefs = nil
	clear(v.nestedDefPrefixes)
	v.nestedDefPrefixes = nil
	if v.tplIDMap != nil {
		clear(v.tplIDMap)
	}
	v.text = PageText{}
	v.ctx = nil
	v.renderer = nil
	v.geometry = nil
	v.writer = nil
	v.defsWriter = nil
	v.defsAgg = nil
	v.bodyAgg = nil
	v.spill = nil
	v.defSeq = nil
	v.patternPage = nil
	v.err = nil
	v.width, v.height = 0, 0
	v.glyphFontSeq = 0
	v.exportCursor = 0
	v.suppressObjects = 0
	v.collectClips = false
	v.collectText = false
	v.ignoreKnownResources = false
	v.knownResource = nil
	v.readOnlyResources = false
	v.imageURLPrefix = ""
	v.escapedImageURLPrefix = ""
	v.mergeGlyphPaths = false
	v.hasSVGDefs = false
	v.buildingPatternDef = false
	v.pendingMicroGrid = false
	v.styleGroupDepth = 0
	v.styleGroupClip = ""
	v.styleGroupFill = color.RGBA{}
	v.styleGroupHasFill = false
	v.glyphMatGroupOpen = false
	v.glyphMatGroup = Matrix{}
	v.pendingUseMat = Matrix{}
	v.pendingUseHasMat = false
	v.pendingUseIsIdentity = false
	v.patternPageRelative = false
	v.externalImages = false
	v.hasObjects = false
	v.pathMerge = SVGPathMergeOptions{}
	v.idPrefix = ""
	v.escapedIDPrefix = ""
	v.precision = 0
	v.pathCount = 0
	v.pendingFill = color.RGBA{}
	v.pendingClipID = ""
	v.pendingCursor = svgPathCursor{}
	v.pendingRowBox = svgIntBox{}
	v.pendingUnionBox = svgIntBox{}
	v.pendingOps = 0
	v.pendingHasUnion = false
	v.pendingHasPath = false
	v.pendingStrokePath = resetBytes(v.pendingStrokePath)
	v.pendingStrokeKey = svgStrokeMergeKey{}
	v.pendingStrokeCursor = svgPathCursor{}
	v.pendingStrokeOps = 0
	v.pendingHasStroke = false
	v.pattern = false
	svgVisitorPool.Put(v)
}

// forEachTextCodeRune 零分配流式解码OFD文本编码中的Unicode字符与十六进制转义序列
// 入参: value 文本编码内容, fn 逐字符回调
func forEachTextCodeRune(value string, fn func(rune)) {
	if strings.ContainsAny(value, "\r\n") {
		value = strings.TrimSpace(value)
	}
	if !strings.Contains(value, "\\") {
		for _, ch := range value {
			fn(ch)
		}
		return
	}
	for i := 0; i < len(value); {
		if value[i] == '\\' && i+5 <= len(value) {
			if code, ok := parseHex4Code(value[i+1 : i+5]); ok {
				decoded := rune(code)
				if !utf16.IsSurrogate(decoded) {
					fn(decoded)
					i += 5
					continue
				}
				if decoded >= 0xd800 && decoded <= 0xdbff && i+10 <= len(value) && value[i+5] == '\\' {
					if low, ok := parseHex4Code(value[i+6 : i+10]); ok && low >= 0xdc00 && low <= 0xdfff {
						fn(utf16.DecodeRune(decoded, rune(low)))
						i += 10
						continue
					}
				}
			}
		}
		ch, width := utf8.DecodeRuneInString(value[i:])
		fn(ch)
		i += width
	}
}

// hashSVGQuantOps128 对归零后的定点量化路径指令流式计算128位结构哈希，零字符串格式化与零堆分配
// 入参: ops 量化路径指令, ox 水平归零偏移, oy 垂直归零偏移, prec 坐标小数位数
// 返回: [2]uint64 128位结构哈希
func hashSVGQuantOps128(ops []svgQuantOp, ox, oy int64, prec int) [2]uint64 {
	mix := func(h1, h2, v uint64) (uint64, uint64) {
		hi1, lo1 := bits.Mul64(h1^v, 0x9e3779b97f4a7c15)
		hi2, lo2 := bits.Mul64(h2^bits.RotateLeft64(v, 27), 0xbf58476d1ce4e5b9)
		return lo1 ^ hi1, lo2 ^ hi2
	}
	h1 := uint64(len(ops)) ^ (uint64(prec) << 32) ^ 0x243f6a8885a308d3
	h2 := uint64(len(ops))*0x94d049bb133111eb ^ uint64(prec) ^ 0x13198a2e03707344
	for _, op := range ops {
		h1, h2 = mix(h1, h2, uint64(op.verb)+0x517cc1b727220a95)
		switch op.verb {
		case GeometryMove, GeometryLine:
			h1, h2 = mix(h1, h2, uint64(op.x-ox))
			h1, h2 = mix(h1, h2, uint64(op.y-oy))
		case GeometryQuad:
			h1, h2 = mix(h1, h2, uint64(op.c1x-ox))
			h1, h2 = mix(h1, h2, uint64(op.c1y-oy))
			h1, h2 = mix(h1, h2, uint64(op.x-ox))
			h1, h2 = mix(h1, h2, uint64(op.y-oy))
		case GeometryCubic:
			h1, h2 = mix(h1, h2, uint64(op.c1x-ox))
			h1, h2 = mix(h1, h2, uint64(op.c1y-oy))
			h1, h2 = mix(h1, h2, uint64(op.c2x-ox))
			h1, h2 = mix(h1, h2, uint64(op.c2y-oy))
			h1, h2 = mix(h1, h2, uint64(op.x-ox))
			h1, h2 = mix(h1, h2, uint64(op.y-oy))
		}
	}
	h1, h2 = mix(h1, h2, h2^uint64(len(ops)))
	h2, h1 = mix(h2, h1, h1^0xd6e8feb86659fd93)
	return [2]uint64{h1, h2}
}

// RenderStampToSVG 构造独立透明背景单页视图并将印章渲染为SVG
// 入参: ctx 取消上下文，nil使用后台上下文, stamp 印章内容与尺寸, writer 输出流, options 可选渲染配置
// 返回: error 渲染、写入或取消错误
func RenderStampToSVG(ctx context.Context, stamp Stamp, writer io.Writer, options ...RendererOption) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if writer == nil {
		return fmt.Errorf("missing output writer")
	}
	if !finite(stamp.Box.W) || !finite(stamp.Box.H) || stamp.Box.W <= 0 || stamp.Box.H <= 0 {
		return fmt.Errorf("invalid stamp box dimensions")
	}
	if len(stamp.Data) == 0 {
		return fmt.Errorf("empty stamp data")
	}
	preview := stamp
	preview.Type = strings.ToLower(strings.TrimSpace(stamp.Type))
	preview.Box = Box{W: stamp.Box.W, H: stamp.Box.H}
	reader := &Reader{
		stamps:           map[string][]Stamp{"1": {preview}},
		sigIndexLoaded:   true,
		pageStampsLoaded: map[string]bool{"1": true},
	}
	page := &PageContent{
		ID:   "1",
		Area: PageArea{PhysicalBox: fmt.Sprintf("0 0 %s %s", ofdNumber(preview.Box.W), ofdNumber(preview.Box.H))},
	}
	opts := append(slices.Clone(options), WithTransparentBackground(true))
	renderer := NewRenderer(reader, opts...)
	return renderer.RenderToSVGContext(ctx, page, writer)
}

// cloneTextRuns 复制TextRun切片，隔离共享模板缓存与调用方回调修改
// 入参: runs 原始TextRun切片
// 返回: []TextRun 独立TextRun切片
func cloneTextRuns(runs []TextRun) []TextRun {
	if len(runs) == 0 {
		return nil
	}
	out := make([]TextRun, len(runs))
	for i, run := range runs {
		out[i] = TextRun{
			ID:    run.ID,
			Text:  run.Text,
			Boxes: slices.Clone(run.Boxes),
			Spans: slices.Clone(run.Spans),
		}
	}
	return out
}

// normFloatBits 将浮点值归一化为无负零差异的64位比特表示
// 入参: f 浮点数
// 返回: uint64 规范位表示
func normFloatBits(f float64) uint64 {
	if f == 0 {
		return 0
	}
	return math.Float64bits(f)
}

// hasPointSubpath 判断路径中是否存在零长度或单点闭合子路径
// 入参: path 几何路径
// 返回: bool 是否包含单点子路径
func hasPointSubpath(path GeometryPath) bool {
	var start Point
	point, drawn, active := false, false, false
	for _, segment := range path {
		switch segment.Verb {
		case GeometryMove:
			if point && drawn {
				return true
			}
			start = segment.End
			point, drawn, active = true, false, true
		case GeometryClose:
			if point && active {
				return true
			}
			point, drawn, active = true, false, false
		case GeometryLine:
			point = point && segment.End == start
			drawn, active = true, true
		case GeometryQuad:
			point = point && segment.End == start && segment.Control1 == start
			drawn, active = true, true
		case GeometryCubic:
			point = point && segment.End == start && segment.Control1 == start && segment.Control2 == start
			drawn, active = true, true
		default:
			point, drawn, active = false, true, true
		}
	}
	return point && drawn
}

// svgGradientCanStraightInterp 判断渐变色标在SVG非预乘sRGB插值下是否与预乘插值等价
// 入参: stops 渐变色标列表
// 返回: bool 是否可精确直出原生SVG渐变
func svgGradientCanStraightInterp(stops []ColorStop) bool {
	if len(stops) == 0 {
		return false
	}
	for i := 1; i < len(stops); i++ {
		a, b := stops[i-1].Color, stops[i].Color
		if a.A == b.A {
			continue
		}
		if a.A == 0 || b.A == 0 {
			return false
		}
		ua, ub := unpremultiplyRGBA(a), unpremultiplyRGBA(b)
		if ua.R != ub.R || ua.G != ub.G || ua.B != ub.B {
			return false
		}
	}
	return true
}

// svgCircleCurvePath 将正圆路径转换为三次贝塞尔曲线并应用仿射变换，确保旋转椭圆弧在全部SVG实现中精确一致
// 入参: geometry 几何后端, center 圆心, radius 半径, m 局部到页面变换矩阵
// 返回: GeometryPath 页面坐标曲线路径, error 展开或变换错误
func svgCircleCurvePath(geometry GeometryBackend, center Point, radius float64, m Matrix) (GeometryPath, error) {
	circle := geometryCircle(RasterPoint{X: center.X, Y: center.Y}, radius)
	if curves, ok := geometry.(GeometryCurves); ok {
		var err error
		circle, err = curves.Curves(circle)
		if err != nil {
			return nil, err
		}
	}
	return geometry.Transform(circle, m)
}

// patternCellCanUseDefs 检查底纹单元内容是否与瓷砖坐标和外部缩放无关，可安全以<defs><g>和<use>复用
// 入参: r 渲染器, pattern 底纹画刷, compressImageDPI 有损降采样目标DPI
// 返回: bool 是否可走<defs><g>+<use>复用
func patternCellCanUseDefs(r *Renderer, pattern *PatternPaint, compressImageDPI int) bool {
	seenComp := make(map[string]bool)
	var check func(seq func(func(GraphicObject) bool)) bool
	check = func(seq func(func(GraphicObject) bool)) bool {
		for obj := range seq {
			switch obj.Type {
			case "PathObject":
				p := obj.PathObject
				if (p.Stroke == nil || *p.Stroke) && p.LineWidth == 0 && p.LineWidthSet {
					return false
				}
			case "TextObject":
				t := obj.TextObject
				if t.Stroke != nil && *t.Stroke && t.LineWidth == 0 && t.LineWidthSet {
					return false
				}
			case "ImageObject":
				if compressImageDPI > 0 {
					return false
				}
			case "CompositeObject":
				id := obj.CompositeObject.ResourceID
				if id != "" && !seenComp[id] && r != nil {
					seenComp[id] = true
					if unit := r.compositeDefinition(id); unit != nil {
						if !check(unit.objects()) {
							return false
						}
					}
					delete(seenComp, id)
				}
			}
		}
		return true
	}
	return check(pattern.CellContent.objects())
}

// isAxisAlignedMatrix 判断仿射矩阵是否保持水平与垂直轴对齐且不含旋转或切变，对非均匀像素缩放保持不变性
// 入参: m 仿射变换矩阵
// 返回: bool 是否轴对齐
func isAxisAlignedMatrix(m Matrix) bool {
	return m.a != 0 && m.d != 0 && math.Abs(m.b) <= 1e-9*math.Abs(m.a) && math.Abs(m.c) <= 1e-9*math.Abs(m.d)
}

// appendXMLEscaped 零分配追加XML属性值并仅在含特殊字符时执行实体转义
// 入参: buf 目标缓冲, s 原始属性文本
// 返回: []byte 追加后的字节切片
func appendXMLEscaped(buf []byte, s string) []byte {
	start := 0
	for i := 0; i < len(s); i++ {
		var esc string
		switch s[i] {
		case '&':
			esc = "&amp;"
		case '<':
			esc = "&lt;"
		case '>':
			esc = "&gt;"
		case '"':
			esc = "&#34;"
		case '\'':
			esc = "&#39;"
		default:
			continue
		}
		buf = append(buf, s[start:i]...)
		buf = append(buf, esc...)
		start = i + 1
	}
	return append(buf, s[start:]...)
}

// sha256Context 按分块响应上下文取消计算字节切片的SHA-256摘要
// 入参: ctx 取消上下文, data 输入字节
// 返回: [32]byte 摘要结果, error 取消错误
func sha256Context(ctx context.Context, data []byte) ([32]byte, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return [32]byte{}, err
		}
	}
	if len(data) <= 32<<10 || ctx == nil {
		return sha256.Sum256(data), nil
	}
	h := sha256.New()
	if !writeDigestBytes(ctx, h, data) {
		return [32]byte{}, ctx.Err()
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, nil
}

// isOpaqueEncodedImage 判断惰性编码图像是否不含透明通道与额外色彩转换
// 入参: img 图像对象
// 返回: bool 是否为不透明编码图像
func isOpaqueEncodedImage(img image.Image) bool {
	encoded, ok := img.(*EncodedImage)
	if !ok {
		return false
	}
	switch encoded.ColorModel() {
	case color.YCbCrModel, color.GrayModel, color.Gray16Model, color.RGBAModel, color.RGBA64Model:
		return true
	default:
		return false
	}
}

// isDirectSVGEncodedImage 判断惰性编码图像是否无需色彩空间转换即可直出至SVG
// 入参: img 图像对象
// 返回: bool 是否可零解码直出
func isDirectSVGEncodedImage(img image.Image) bool {
	encoded, ok := img.(*EncodedImage)
	if !ok {
		return false
	}
	switch encoded.ColorModel().(type) {
	case color.Palette:
		return true
	}
	switch encoded.ColorModel() {
	case color.YCbCrModel, color.GrayModel, color.Gray16Model, color.RGBAModel, color.RGBA64Model, color.NRGBAModel:
		return true
	default:
		return false
	}
}

// sameSVGSliceHeader 比较两个切片是否引用相同底层数组及长度
// 入参: a 切片一, b 切片二
// 返回: bool 是否一致
func sameSVGSliceHeader[T any](a, b []T) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

// sameSVGFloat64 按位比较浮点数以兼容NaN字段匹配
// 入参: a 数值一, b 数值二
// 返回: bool 是否按位一致
func sameSVGFloat64(a, b float64) bool {
	return math.Float64bits(a) == math.Float64bits(b)
}

// sameSVGExportObject 判断遍历传入的对象是否与页面导出图元或页块对象一致
// 入参: a 待匹配对象, b 预期页面对象
// 返回: bool 是否一致
func sameSVGExportObject(a, b *GraphicObject) bool {
	if a == nil || b == nil || a.Type != b.Type || !slices.Equal(a.pageBlocks, b.pageBlocks) {
		return false
	}
	switch a.Type {
	case "TextObject":
		x, y := a.TextObject, b.TextObject
		if x == y {
			return true
		}
		if x == nil || y == nil {
			return false
		}
		return x.ID == y.ID && x.Name == y.Name && x.Boundary == y.Boundary && x.DrawParam == y.DrawParam &&
			sameSVGFloat64(x.LineWidth, y.LineWidth) && x.Cap == y.Cap && x.DashPattern == y.DashPattern && x.DashOffset == y.DashOffset &&
			x.Join == y.Join && sameSVGFloat64(x.MiterLimit, y.MiterLimit) && x.Font == y.Font && sameSVGFloat64(x.Size, y.Size) &&
			x.Weight == y.Weight && x.Italic == y.Italic && sameSVGFloat64(x.HScale, y.HScale) && x.ReadDirection == y.ReadDirection &&
			x.CharDirection == y.CharDirection && x.CTM == y.CTM && x.Alpha == y.Alpha && x.Visible == y.Visible &&
			x.Fill == y.Fill && x.Stroke == y.Stroke && x.StrokeColor == y.StrokeColor && x.FillColor == y.FillColor &&
			sameSVGSliceHeader(x.CGTransform, y.CGTransform) && sameSVGSliceHeader(x.TextCode, y.TextCode) && x.Clips == y.Clips &&
			sameSVGSliceHeader(x.Actions, y.Actions) && x.LineWidthSet == y.LineWidthSet && x.MiterLimitSet == y.MiterLimitSet &&
			x.WeightSet == y.WeightSet && x.ItalicSet == y.ItalicSet && x.DashPatternSet == y.DashPatternSet && x.layout == y.layout
	case "PathObject":
		x, y := a.PathObject, b.PathObject
		if x == y {
			return true
		}
		if x == nil || y == nil {
			return false
		}
		return x.ID == y.ID && x.Name == y.Name && x.Boundary == y.Boundary && x.DrawParam == y.DrawParam &&
			sameSVGFloat64(x.LineWidth, y.LineWidth) && x.Join == y.Join && x.Cap == y.Cap && x.DashOffset == y.DashOffset &&
			x.DashPattern == y.DashPattern && sameSVGFloat64(x.MiterLimit, y.MiterLimit) && x.CTM == y.CTM && x.Alpha == y.Alpha &&
			x.Visible == y.Visible && x.Stroke == y.Stroke && x.Fill == y.Fill && x.Rule == y.Rule &&
			x.StrokeColor == y.StrokeColor && x.FillColor == y.FillColor && x.AbbreviatedData == y.AbbreviatedData && x.Clips == y.Clips &&
			sameSVGSliceHeader(x.Actions, y.Actions) && x.LineWidthSet == y.LineWidthSet && x.MiterLimitSet == y.MiterLimitSet &&
			x.DashPatternSet == y.DashPatternSet
	case "ImageObject":
		x, y := a.ImageObject, b.ImageObject
		if x == y {
			return true
		}
		if x == nil || y == nil {
			return false
		}
		return x.ID == y.ID && x.Name == y.Name && x.Boundary == y.Boundary && x.DrawParam == y.DrawParam &&
			sameSVGFloat64(x.LineWidth, y.LineWidth) && x.Cap == y.Cap && x.Join == y.Join && sameSVGFloat64(x.MiterLimit, y.MiterLimit) &&
			x.DashOffset == y.DashOffset && x.DashPattern == y.DashPattern && x.ResourceID == y.ResourceID && x.Substitution == y.Substitution &&
			x.ImageMask == y.ImageMask && x.CTM == y.CTM && x.Alpha == y.Alpha && x.Visible == y.Visible &&
			x.Border == y.Border && x.Clips == y.Clips && sameSVGSliceHeader(x.Actions, y.Actions) &&
			x.LineWidthSet == y.LineWidthSet && x.MiterLimitSet == y.MiterLimitSet && x.DashPatternSet == y.DashPatternSet && x.interpolate == y.interpolate
	case "CompositeObject":
		x, y := a.CompositeObject, b.CompositeObject
		if x == y {
			return true
		}
		if x == nil || y == nil {
			return false
		}
		return x.ID == y.ID && x.Name == y.Name && x.Boundary == y.Boundary && x.CTM == y.CTM &&
			x.ResourceID == y.ResourceID && x.DrawParam == y.DrawParam && sameSVGFloat64(x.LineWidth, y.LineWidth) &&
			x.Cap == y.Cap && x.Join == y.Join && sameSVGFloat64(x.MiterLimit, y.MiterLimit) && x.DashOffset == y.DashOffset &&
			x.DashPattern == y.DashPattern && x.Alpha == y.Alpha && x.Visible == y.Visible && x.Clips == y.Clips &&
			sameSVGSliceHeader(x.Actions, y.Actions) && x.LineWidthSet == y.LineWidthSet && x.MiterLimitSet == y.MiterLimitSet &&
			x.DashPatternSet == y.DashPatternSet && len(x.states) == len(y.states)
	default:
		return false
	}
}

// svgPrecisionScale 返回指定小数位数对应的定点缩放倍率
// 入参: precision 毫米小数位数
// 返回: int 规范化小数位数, int64 整数缩放倍率
func svgPrecisionScale(precision int) (int, int64) {
	if precision <= 0 {
		precision = svgDefaultPrecision
	} else if precision > 6 {
		precision = 6
	}
	scale := int64(1)
	for range precision {
		scale *= 10
	}
	return precision, scale
}

// svgQuantizeXY 将页面坐标量化为安全范围内的定点整数坐标
// 入参: x 横坐标, y 纵坐标, scale 定点缩放倍率
// 返回: int64 量化横坐标, int64 量化纵坐标, bool 是否有限且安全
func svgQuantizeXY(x, y, scale float64) (int64, int64, bool) {
	if !finite(x) || !finite(y) || math.Abs(x) > 1e9 || math.Abs(y) > 1e9 {
		return 0, 0, false
	}
	return int64(math.Round(x * scale)), int64(math.Round(y * scale)), true
}

// svgInspectTransformedGeomPath 单遍完成开放子路径闭合、仿射变换、定点量化与包围盒计算，零中间切片分配
// 入参: path 单位EM空间字形路径, m 仿射变换矩阵, scale 定点缩放倍率, dst 可复用量化指令缓冲
// 返回: []svgQuantOp 量化指令切片, svgIntBox 量化包围盒, Box 浮点控制点包络框, int 指令数, bool 是否支持紧凑序列化
func svgInspectTransformedGeomPath(path GeometryPath, m Matrix, scale float64, dst []svgQuantOp) ([]svgQuantOp, svgIntBox, Box, int, bool) {
	dst = dst[:0]
	if cap(dst) < len(path)+1 {
		dst = make([]svgQuantOp, 0, len(path)+1)
	}
	var box svgIntBox
	var fMinX, fMinY, fMaxX, fMaxY float64
	hasPoint := false
	include := func(fx, fy float64, qx, qy int64) {
		if !hasPoint {
			box = svgIntBox{minX: qx, minY: qy, maxX: qx, maxY: qy}
			fMinX, fMinY, fMaxX, fMaxY = fx, fy, fx, fy
			hasPoint = true
		} else {
			box.minX = min(box.minX, qx)
			box.minY = min(box.minY, qy)
			box.maxX = max(box.maxX, qx)
			box.maxY = max(box.maxY, qy)
			if fx < fMinX {
				fMinX = fx
			}
			if fx > fMaxX {
				fMaxX = fx
			}
			if fy < fMinY {
				fMinY = fy
			}
			if fy > fMaxY {
				fMaxY = fy
			}
		}
	}
	open := false
	for _, seg := range path {
		if seg.Verb == GeometryMove && open {
			dst = append(dst, svgQuantOp{verb: GeometryClose})
		}
		switch seg.Verb {
		case GeometryMove, GeometryLine:
			ex, ey := m.Transform(seg.End.X, seg.End.Y)
			qx, qy, ok := svgQuantizeXY(ex, ey, scale)
			if !ok {
				return dst[:0], svgIntBox{}, Box{}, 0, false
			}
			include(ex, ey, qx, qy)
			dst = append(dst, svgQuantOp{verb: seg.Verb, x: qx, y: qy})
			open = true
		case GeometryQuad:
			c1x, c1y := m.Transform(seg.Control1.X, seg.Control1.Y)
			ex, ey := m.Transform(seg.End.X, seg.End.Y)
			qc1x, qc1y, ok1 := svgQuantizeXY(c1x, c1y, scale)
			qx, qy, ok2 := svgQuantizeXY(ex, ey, scale)
			if !ok1 || !ok2 {
				return dst[:0], svgIntBox{}, Box{}, 0, false
			}
			include(c1x, c1y, qc1x, qc1y)
			include(ex, ey, qx, qy)
			dst = append(dst, svgQuantOp{verb: GeometryQuad, c1x: qc1x, c1y: qc1y, x: qx, y: qy})
			open = true
		case GeometryCubic:
			c1x, c1y := m.Transform(seg.Control1.X, seg.Control1.Y)
			c2x, c2y := m.Transform(seg.Control2.X, seg.Control2.Y)
			ex, ey := m.Transform(seg.End.X, seg.End.Y)
			qc1x, qc1y, ok1 := svgQuantizeXY(c1x, c1y, scale)
			qc2x, qc2y, ok2 := svgQuantizeXY(c2x, c2y, scale)
			qx, qy, ok3 := svgQuantizeXY(ex, ey, scale)
			if !ok1 || !ok2 || !ok3 {
				return dst[:0], svgIntBox{}, Box{}, 0, false
			}
			include(c1x, c1y, qc1x, qc1y)
			include(c2x, c2y, qc2x, qc2y)
			include(ex, ey, qx, qy)
			dst = append(dst, svgQuantOp{verb: GeometryCubic, c1x: qc1x, c1y: qc1y, c2x: qc2x, c2y: qc2y, x: qx, y: qy})
			open = true
		case GeometryClose:
			dst = append(dst, svgQuantOp{verb: GeometryClose})
			open = false
		default:
			return dst[:0], svgIntBox{}, Box{}, 0, false
		}
	}
	if open {
		dst = append(dst, svgQuantOp{verb: GeometryClose})
	}
	fbox := Box{X: fMinX, Y: fMinY, W: fMaxX - fMinX, H: fMaxY - fMinY}
	return dst, box, fbox, len(dst), hasPoint
}

// svgPathTransformedInsideRect 无分配检查变换后的无弧路径控制点包络是否完全位于裁剪矩形内部
// 入参: path 局部路径, m 仿射变换矩阵, rect 裁剪矩形
// 返回: bool 是否完全包含于矩形内部
func svgPathTransformedInsideRect(path GeometryPath, m Matrix, rect Box) bool {
	minX, minY, maxX, maxY := rect.X-1e-6, rect.Y-1e-6, rect.X+rect.W+1e-6, rect.Y+rect.H+1e-6
	check := func(px, py float64) bool {
		x, y := m.Transform(px, py)
		return x >= minX && y >= minY && x <= maxX && y <= maxY
	}
	for _, seg := range path {
		switch seg.Verb {
		case GeometryMove, GeometryLine:
			if !check(seg.End.X, seg.End.Y) {
				return false
			}
		case GeometryQuad:
			if !check(seg.Control1.X, seg.Control1.Y) || !check(seg.End.X, seg.End.Y) {
				return false
			}
		case GeometryCubic:
			if !check(seg.Control1.X, seg.Control1.Y) || !check(seg.Control2.X, seg.Control2.Y) || !check(seg.End.X, seg.End.Y) {
				return false
			}
		case GeometryClose:
		default:
			return false
		}
	}
	return true
}

// svgScanAbbreviatedToQuant 零分配单遍直扫OFD AbbreviatedData，同步应用仿射矩阵、统计控制框与描边保守外接框并量化输出至qOps
// 入参: data OFD路径简写指令串, m 目标仿射矩阵, fscale 量化缩放倍率, strokeOpts 可选描边选项，非空时同步计算精确描边外接框, dst 可复用量化指令缓冲
// 返回: []svgQuantOp 量化指令切片, svgIntBox 量化包围盒, Box 浮点控制点包围盒, Box 描边保守外接框, bool 是否算得描边外接框, int 指令数, bool 是否含零长点子路径, bool 是否满足紧凑量化, error 路径语法错误
func svgScanAbbreviatedToQuant(data string, m Matrix, fscale float64, strokeOpts *StrokeOptions, dst []svgQuantOp) ([]svgQuantOp, svgIntBox, Box, Box, bool, int, bool, bool, error) {
	dst = dst[:0]
	var qBox svgIntBox
	var fMinX, fMinY, fMaxX, fMaxY float64
	hasQPoint := false
	hasFPoint := false
	compactOK := true
	hasPointSub := false
	subActive := false
	subHasLen := false
	var subStartX, subStartY float64
	trackStroke := strokeOpts != nil && finite(strokeOpts.Width) && strokeOpts.Width >= 0
	segOnly := trackStroke
	segHas := false
	segExpectLine := false
	var segStartX, segStartY float64
	var sMinX, sMinY, sMaxX, sMaxY float64
	half := 0.0
	endPad := 0.0
	if trackStroke {
		half = strokeOpts.Width / 2
		if strokeOpts.Cap == "Round" || strokeOpts.Cap == "Square" {
			endPad = half
		}
	}
	var rectPts [5]Point
	rectCount := 0
	rectOK := trackStroke
	rectClosed := false
	includeF := func(x, y float64) {
		if !hasFPoint {
			fMinX, fMinY, fMaxX, fMaxY = x, y, x, y
			hasFPoint = true
		} else {
			if x < fMinX {
				fMinX = x
			} else if x > fMaxX {
				fMaxX = x
			}
			if y < fMinY {
				fMinY = y
			} else if y > fMaxY {
				fMaxY = y
			}
		}
	}
	includeQ := func(qx, qy int64) {
		if !hasQPoint {
			qBox = svgIntBox{minX: qx, minY: qy, maxX: qx, maxY: qy}
			hasQPoint = true
		} else {
			qBox.minX = min(qBox.minX, qx)
			qBox.minY = min(qBox.minY, qy)
			qBox.maxX = max(qBox.maxX, qx)
			qBox.maxY = max(qBox.maxY, qy)
		}
	}
	count, err := walkGeometryPath(data, func(seg GeometrySegment) {
		switch seg.Verb {
		case GeometryMove:
			if subActive && !subHasLen {
				hasPointSub = true
			}
			x, y := m.Transform(seg.End.X, seg.End.Y)
			subActive = true
			subHasLen = false
			subStartX, subStartY = x, y
			if segOnly {
				if segExpectLine || !finite(x) || !finite(y) {
					segOnly = false
				} else {
					segStartX, segStartY = x, y
					segExpectLine = true
				}
			}
			if rectOK {
				if rectCount != 0 || rectClosed || !finite(x) || !finite(y) {
					rectOK = false
				} else {
					rectPts[0] = Point{X: x, Y: y}
					rectCount = 1
				}
			}
			includeF(x, y)
			if compactOK {
				qx, qy, ok := svgQuantizeXY(x, y, fscale)
				if !ok {
					compactOK = false
					return
				}
				includeQ(qx, qy)
				dst = append(dst, svgQuantOp{verb: GeometryMove, x: qx, y: qy})
			}
		case GeometryLine:
			x, y := m.Transform(seg.End.X, seg.End.Y)
			if subActive && (x != subStartX || y != subStartY) {
				subHasLen = true
			}
			if segOnly {
				if !segExpectLine || !finite(x) || !finite(y) {
					segOnly = false
				} else {
					segExpectLine = false
					dx, dy := x-segStartX, y-segStartY
					var sx0, sy0, sx1, sy1 float64
					switch {
					case dx == 0 && dy == 0:
						sx0, sy0, sx1, sy1 = segStartX-endPad, segStartY-endPad, segStartX+endPad, segStartY+endPad
					case dy == 0:
						sx0, sx1 = min(segStartX, x)-endPad, max(segStartX, x)+endPad
						sy0, sy1 = segStartY-half, segStartY+half
					case dx == 0:
						sx0, sx1 = segStartX-half, segStartX+half
						sy0, sy1 = min(segStartY, y)-endPad, max(segStartY, y)+endPad
					default:
						length := math.Hypot(dx, dy)
						if !finite(length) || length == 0 {
							segOnly = false
						} else {
							tx, ty := dx/length, dy/length
							radX, radY := math.Abs(ty)*half, math.Abs(tx)*half
							switch strokeOpts.Cap {
							case "Round":
								radX, radY = half, half
							case "Square":
								radX += math.Abs(tx) * half
								radY += math.Abs(ty) * half
							}
							sx0, sx1 = min(segStartX, x)-radX, max(segStartX, x)+radX
							sy0, sy1 = min(segStartY, y)-radY, max(segStartY, y)+radY
						}
					}
					if segOnly {
						if !segHas {
							sMinX, sMinY, sMaxX, sMaxY = sx0, sy0, sx1, sy1
							segHas = true
						} else {
							sMinX, sMinY = min(sMinX, sx0), min(sMinY, sy0)
							sMaxX, sMaxY = max(sMaxX, sx1), max(sMaxY, sy1)
						}
					}
				}
			}
			if rectOK {
				if rectClosed || rectCount < 1 || rectCount >= len(rectPts) || !finite(x) || !finite(y) {
					rectOK = false
				} else {
					rectPts[rectCount] = Point{X: x, Y: y}
					rectCount++
				}
			}
			includeF(x, y)
			if compactOK {
				qx, qy, ok := svgQuantizeXY(x, y, fscale)
				if !ok {
					compactOK = false
					return
				}
				includeQ(qx, qy)
				dst = append(dst, svgQuantOp{verb: GeometryLine, x: qx, y: qy})
			}
		case GeometryQuad:
			segOnly = false
			rectOK = false
			c1x, c1y := m.Transform(seg.Control1.X, seg.Control1.Y)
			x, y := m.Transform(seg.End.X, seg.End.Y)
			if subActive && (c1x != subStartX || c1y != subStartY || x != subStartX || y != subStartY) {
				subHasLen = true
			}
			includeF(c1x, c1y)
			includeF(x, y)
			if compactOK {
				qc1x, qc1y, ok1 := svgQuantizeXY(c1x, c1y, fscale)
				qx, qy, ok2 := svgQuantizeXY(x, y, fscale)
				if !ok1 || !ok2 {
					compactOK = false
					return
				}
				includeQ(qc1x, qc1y)
				includeQ(qx, qy)
				dst = append(dst, svgQuantOp{verb: GeometryQuad, c1x: qc1x, c1y: qc1y, x: qx, y: qy})
			}
		case GeometryCubic:
			segOnly = false
			rectOK = false
			c1x, c1y := m.Transform(seg.Control1.X, seg.Control1.Y)
			c2x, c2y := m.Transform(seg.Control2.X, seg.Control2.Y)
			x, y := m.Transform(seg.End.X, seg.End.Y)
			if subActive && (c1x != subStartX || c1y != subStartY || c2x != subStartX || c2y != subStartY || x != subStartX || y != subStartY) {
				subHasLen = true
			}
			includeF(c1x, c1y)
			includeF(c2x, c2y)
			includeF(x, y)
			if compactOK {
				qc1x, qc1y, ok1 := svgQuantizeXY(c1x, c1y, fscale)
				qc2x, qc2y, ok2 := svgQuantizeXY(c2x, c2y, fscale)
				qx, qy, ok3 := svgQuantizeXY(x, y, fscale)
				if !ok1 || !ok2 || !ok3 {
					compactOK = false
					return
				}
				includeQ(qc1x, qc1y)
				includeQ(qc2x, qc2y)
				includeQ(qx, qy)
				dst = append(dst, svgQuantOp{verb: GeometryCubic, c1x: qc1x, c1y: qc1y, c2x: qc2x, c2y: qc2y, x: qx, y: qy})
			}
		case GeometryClose:
			segOnly = false
			if rectOK {
				if rectClosed {
					rectOK = false
				} else {
					rectClosed = true
				}
			}
			if subActive && !subHasLen {
				hasPointSub = true
			}
			subActive = false
			if compactOK {
				dst = append(dst, svgQuantOp{verb: GeometryClose})
			}
		default:
			segOnly = false
			rectOK = false
			compactOK = false
		}
	})
	if err != nil || count == 0 {
		return dst[:0], svgIntBox{}, Box{}, Box{}, false, 0, false, false, err
	}
	if subActive && !subHasLen {
		hasPointSub = true
	}
	if !compactOK || !hasQPoint {
		return dst[:0], svgIntBox{}, Box{}, Box{}, false, 0, hasPointSub, false, nil
	}
	fbox := Box{X: fMinX, Y: fMinY, W: fMaxX - fMinX, H: fMaxY - fMinY}
	var strokeBox Box
	hasStrokeBox := false
	if trackStroke {
		if strokeOpts.Width == 0 {
			strokeBox, hasStrokeBox = fbox, true
		} else if segOnly && segHas && !segExpectLine {
			w, h := sMaxX-sMinX, sMaxY-sMinY
			if finite(sMinX) && finite(sMinY) && finite(w) && finite(h) {
				strokeBox, hasStrokeBox = Box{X: sMinX, Y: sMinY, W: w, H: h}, true
			}
		} else if rectOK && (rectCount == 4 || rectCount == 5 && rectPts[4] == rectPts[0]) {
			a, b, c, d := rectPts[0], rectPts[1], rectPts[2], rectPts[3]
			if a.X != c.X && a.Y != c.Y && (a.X == b.X && b.Y == c.Y && c.X == d.X && d.Y == a.Y || a.Y == b.Y && b.X == c.X && c.Y == d.Y && d.X == a.X) {
				rx, ry := min(a.X, c.X)-half, min(a.Y, c.Y)-half
				rw, rh := math.Abs(c.X-a.X)+strokeOpts.Width, math.Abs(c.Y-a.Y)+strokeOpts.Width
				if finite(rx) && finite(ry) && finite(rw) && finite(rh) {
					strokeBox, hasStrokeBox = Box{X: rx, Y: ry, W: rw, H: rh}, true
				}
			}
		}
		if !hasStrokeBox {
			factor := 1.0
			if strokeOpts.Cap == "Square" {
				factor = math.Sqrt2
			}
			if strokeOpts.Join != "Round" && strokeOpts.Join != "Bevel" {
				ml := strokeOpts.MiterLimit
				if ml <= 0 && !strokeOpts.MiterLimitSet {
					ml = defaultMiterLimit
				} else if !finite(ml) {
					ml = -1
				} else if ml < 1 {
					ml = max(defaultMiterLimit, 10.0)
				}
				if ml > factor {
					factor = ml
				}
			}
			if factor > 0 {
				margin := half * factor
				if finite(margin) {
					sb := Box{X: fbox.X - margin, Y: fbox.Y - margin, W: fbox.W + 2*margin, H: fbox.H + 2*margin}
					if finite(sb.X) && finite(sb.Y) && finite(sb.W) && finite(sb.H) {
						strokeBox, hasStrokeBox = sb, true
					}
				}
			}
		}
	}
	return dst, qBox, fbox, strokeBox, hasStrokeBox, len(dst), hasPointSub, true, nil
}

// svgInspectGeomPath 单遍校验无弧路径并同步计算量化包围盒与量化指令切片
// 入参: path 页面几何路径, scale 定点缩放倍率, dst 可复用量化指令缓冲
// 返回: []svgQuantOp 量化指令切片, svgIntBox 量化包围盒, int 命令数, bool 是否支持紧凑序列化
func svgInspectGeomPath(path GeometryPath, scale float64, dst []svgQuantOp) ([]svgQuantOp, svgIntBox, int, bool) {
	dst = dst[:0]
	if cap(dst) < len(path) {
		dst = make([]svgQuantOp, 0, len(path))
	}
	var box svgIntBox
	hasPoint := false
	include := func(qx, qy int64) {
		if !hasPoint {
			box = svgIntBox{minX: qx, minY: qy, maxX: qx, maxY: qy}
			hasPoint = true
		} else {
			box.minX = min(box.minX, qx)
			box.minY = min(box.minY, qy)
			box.maxX = max(box.maxX, qx)
			box.maxY = max(box.maxY, qy)
		}
	}
	for _, seg := range path {
		switch seg.Verb {
		case GeometryMove, GeometryLine:
			qx, qy, ok := svgQuantizeXY(seg.End.X, seg.End.Y, scale)
			if !ok {
				return dst[:0], svgIntBox{}, 0, false
			}
			include(qx, qy)
			dst = append(dst, svgQuantOp{verb: seg.Verb, x: qx, y: qy})
		case GeometryQuad:
			qc1x, qc1y, ok1 := svgQuantizeXY(seg.Control1.X, seg.Control1.Y, scale)
			qx, qy, ok2 := svgQuantizeXY(seg.End.X, seg.End.Y, scale)
			if !ok1 || !ok2 {
				return dst[:0], svgIntBox{}, 0, false
			}
			include(qc1x, qc1y)
			include(qx, qy)
			dst = append(dst, svgQuantOp{verb: GeometryQuad, c1x: qc1x, c1y: qc1y, x: qx, y: qy})
		case GeometryCubic:
			qc1x, qc1y, ok1 := svgQuantizeXY(seg.Control1.X, seg.Control1.Y, scale)
			qc2x, qc2y, ok2 := svgQuantizeXY(seg.Control2.X, seg.Control2.Y, scale)
			qx, qy, ok3 := svgQuantizeXY(seg.End.X, seg.End.Y, scale)
			if !ok1 || !ok2 || !ok3 {
				return dst[:0], svgIntBox{}, 0, false
			}
			include(qc1x, qc1y)
			include(qc2x, qc2y)
			include(qx, qy)
			dst = append(dst, svgQuantOp{verb: GeometryCubic, c1x: qc1x, c1y: qc1y, c2x: qc2x, c2y: qc2y, x: qx, y: qy})
		case GeometryClose:
			dst = append(dst, svgQuantOp{verb: GeometryClose})
		default:
			return dst[:0], svgIntBox{}, 0, false
		}
	}
	return dst, box, len(dst), hasPoint
}

// svgInspectShiftedGeomPath 单遍将页面字形路径平移至局部原点并量化为指令切片
// 入参: path 页面几何路径, ox 原点X, oy 原点Y, scale 定点缩放倍率, dst 可复用量化指令缓冲
// 返回: []svgQuantOp 量化指令切片, bool 是否支持紧凑序列化
func svgInspectShiftedGeomPath(path GeometryPath, ox, oy, scale float64, dst []svgQuantOp) ([]svgQuantOp, bool) {
	dst = dst[:0]
	if cap(dst) < len(path) {
		dst = make([]svgQuantOp, 0, len(path))
	}
	hasPoint := false
	for _, seg := range path {
		switch seg.Verb {
		case GeometryMove, GeometryLine:
			qx, qy, ok := svgQuantizeXY(seg.End.X-ox, seg.End.Y-oy, scale)
			if !ok {
				return dst[:0], false
			}
			hasPoint = true
			dst = append(dst, svgQuantOp{verb: seg.Verb, x: qx, y: qy})
		case GeometryQuad:
			qc1x, qc1y, ok1 := svgQuantizeXY(seg.Control1.X-ox, seg.Control1.Y-oy, scale)
			qx, qy, ok2 := svgQuantizeXY(seg.End.X-ox, seg.End.Y-oy, scale)
			if !ok1 || !ok2 {
				return dst[:0], false
			}
			hasPoint = true
			dst = append(dst, svgQuantOp{verb: GeometryQuad, c1x: qc1x, c1y: qc1y, x: qx, y: qy})
		case GeometryCubic:
			qc1x, qc1y, ok1 := svgQuantizeXY(seg.Control1.X-ox, seg.Control1.Y-oy, scale)
			qc2x, qc2y, ok2 := svgQuantizeXY(seg.Control2.X-ox, seg.Control2.Y-oy, scale)
			qx, qy, ok3 := svgQuantizeXY(seg.End.X-ox, seg.End.Y-oy, scale)
			if !ok1 || !ok2 || !ok3 {
				return dst[:0], false
			}
			hasPoint = true
			dst = append(dst, svgQuantOp{verb: GeometryCubic, c1x: qc1x, c1y: qc1y, c2x: qc2x, c2y: qc2y, x: qx, y: qy})
		case GeometryClose:
			dst = append(dst, svgQuantOp{verb: GeometryClose})
		default:
			return dst[:0], false
		}
	}
	return dst, hasPoint
}

// appendSVGCoord 按常量小数位特化无除法路径并结合L1去尾零查表格式化紧凑SVG数字
// 入参: buf 输出缓冲, q 定点整数坐标, prec 小数位数, scale 定点缩放倍率, needSep 非负数前是否需分隔空格
// 返回: []byte 追加后的字节切片
func appendSVGCoord(buf []byte, q int64, prec int, scale int64, needSep bool) []byte {
	var u uint64
	if q < 0 {
		buf = append(buf, '-')
		u = uint64(-q)
	} else {
		if needSep {
			buf = append(buf, ' ')
		}
		u = uint64(q)
	}
	if prec > 0 && prec <= 4 && !svgFracTablesReady.Load() {
		ensureSVGFracTables()
	}
	switch prec {
	case 0:
		return strconv.AppendUint(buf, u, 10)
	case 1:
		intPart := u / 10
		fracPart := u - intPart*10
		if fracPart == 0 {
			return strconv.AppendUint(buf, intPart, 10)
		}
		if intPart > 0 {
			buf = strconv.AppendUint(buf, intPart, 10)
		}
		t := svgFracTable1[fracPart]
		return append(buf, t[0], t[1])
	case 2:
		intPart := u / 100
		fracPart := u - intPart*100
		if fracPart == 0 {
			return strconv.AppendUint(buf, intPart, 10)
		}
		if intPart > 0 {
			buf = strconv.AppendUint(buf, intPart, 10)
		}
		return append(buf, svgFracTable2[fracPart][:svgFracLen2[fracPart]]...)
	case 3:
		intPart := u / 1000
		fracPart := u - intPart*1000
		if fracPart == 0 {
			return strconv.AppendUint(buf, intPart, 10)
		}
		if intPart > 0 {
			buf = strconv.AppendUint(buf, intPart, 10)
		}
		return append(buf, svgFracTable3[fracPart][:svgFracLen3[fracPart]]...)
	case 4:
		intPart := u / 10000
		fracPart := u - intPart*10000
		if fracPart == 0 {
			return strconv.AppendUint(buf, intPart, 10)
		}
		if intPart > 0 {
			buf = strconv.AppendUint(buf, intPart, 10)
		}
		if fracPart%10 == 0 {
			f3 := fracPart / 10
			return append(buf, svgFracTable3[f3][:svgFracLen3[f3]]...)
		}
		d1 := byte('0' + fracPart/1000)
		d2 := byte('0' + (fracPart/100)%10)
		d3 := byte('0' + (fracPart/10)%10)
		d4 := byte('0' + fracPart%10)
		return append(buf, '.', d1, d2, d3, d4)
	default:
		div := uint64(scale)
		intPart := u / div
		fracPart := u % div
		if fracPart == 0 {
			return strconv.AppendUint(buf, intPart, 10)
		}
		if intPart > 0 {
			buf = strconv.AppendUint(buf, intPart, 10)
		}
		buf = append(buf, '.')
		digits := prec
		for fracPart%10 == 0 {
			fracPart /= 10
			digits--
		}
		var tmp [8]byte
		pos := len(tmp)
		for range digits {
			pos--
			tmp[pos] = byte('0' + fracPart%10)
			fracPart /= 10
		}
		return append(buf, tmp[pos:]...)
	}
}

// appendCompactSVGGeomOps 直接消费单遍量化指令按紧凑相对坐标及平滑t/s贝塞尔语法追加到输出缓冲并更新游标
// 入参: buf 输出缓冲, ops 已量化路径指令切片, prec 小数位数, scale 定点缩放倍率, cursor 坐标游标
// 返回: []byte 追加后的字节切片
func appendCompactSVGGeomOps(buf []byte, ops []svgQuantOp, prec int, scale int64, cursor *svgPathCursor) []byte {
	for i, op := range ops {
		switch op.verb {
		case GeometryMove:
			qx, qy := op.x, op.y
			if !cursor.hasPath {
				buf = append(buf, 'M')
				buf = appendSVGCoord(buf, qx, prec, scale, false)
				buf = appendSVGCoord(buf, qy, prec, scale, true)
				cursor.hasPath = true
			} else {
				buf = append(buf, 'm')
				buf = appendSVGCoord(buf, qx-cursor.curX, prec, scale, false)
				buf = appendSVGCoord(buf, qy-cursor.curY, prec, scale, true)
			}
			cursor.curX, cursor.curY = qx, qy
			cursor.startX, cursor.startY = qx, qy
			cursor.hasQuadCtrl = false
			cursor.hasCubicCtrl = false
			cursor.lastCmd = 0
		case GeometryLine:
			qx, qy := op.x, op.y
			if i+1 < len(ops) && ops[i+1].verb == GeometryClose && qx == cursor.startX && qy == cursor.startY {
				cursor.hasQuadCtrl = false
				cursor.hasCubicCtrl = false
				continue
			}
			dx, dy := qx-cursor.curX, qy-cursor.curY
			if dx != 0 || dy != 0 {
				if dy == 0 {
					if cursor.lastCmd != 'h' {
						buf = append(buf, 'h')
						buf = appendSVGCoord(buf, dx, prec, scale, false)
						cursor.lastCmd = 'h'
					} else {
						buf = appendSVGCoord(buf, dx, prec, scale, true)
					}
					cursor.curX = qx
				} else if dx == 0 {
					if cursor.lastCmd != 'v' {
						buf = append(buf, 'v')
						buf = appendSVGCoord(buf, dy, prec, scale, false)
						cursor.lastCmd = 'v'
					} else {
						buf = appendSVGCoord(buf, dy, prec, scale, true)
					}
					cursor.curY = qy
				} else {
					if cursor.lastCmd != 'l' {
						buf = append(buf, 'l')
						buf = appendSVGCoord(buf, dx, prec, scale, false)
						cursor.lastCmd = 'l'
					} else {
						buf = appendSVGCoord(buf, dx, prec, scale, true)
					}
					buf = appendSVGCoord(buf, dy, prec, scale, true)
					cursor.curX, cursor.curY = qx, qy
				}
				cursor.hasQuadCtrl = false
				cursor.hasCubicCtrl = false
			}
		case GeometryQuad:
			qcx, qcy, qx, qy := op.c1x, op.c1y, op.x, op.y
			refX, refY := cursor.curX, cursor.curY
			if cursor.hasQuadCtrl {
				refX = 2*cursor.curX - cursor.prevCtrlX
				refY = 2*cursor.curY - cursor.prevCtrlY
			}
			if qcx == refX && qcy == refY {
				if cursor.lastCmd != 't' {
					buf = append(buf, 't')
					buf = appendSVGCoord(buf, qx-cursor.curX, prec, scale, false)
					cursor.lastCmd = 't'
				} else {
					buf = appendSVGCoord(buf, qx-cursor.curX, prec, scale, true)
				}
				buf = appendSVGCoord(buf, qy-cursor.curY, prec, scale, true)
				cursor.prevCtrlX, cursor.prevCtrlY = refX, refY
			} else {
				if cursor.lastCmd != 'q' {
					buf = append(buf, 'q')
					buf = appendSVGCoord(buf, qcx-cursor.curX, prec, scale, false)
					cursor.lastCmd = 'q'
				} else {
					buf = appendSVGCoord(buf, qcx-cursor.curX, prec, scale, true)
				}
				buf = appendSVGCoord(buf, qcy-cursor.curY, prec, scale, true)
				buf = appendSVGCoord(buf, qx-cursor.curX, prec, scale, true)
				buf = appendSVGCoord(buf, qy-cursor.curY, prec, scale, true)
				cursor.prevCtrlX, cursor.prevCtrlY = qcx, qcy
			}
			cursor.curX, cursor.curY = qx, qy
			cursor.hasQuadCtrl = true
			cursor.hasCubicCtrl = false
		case GeometryCubic:
			qc1x, qc1y, qc2x, qc2y, qx, qy := op.c1x, op.c1y, op.c2x, op.c2y, op.x, op.y
			refX, refY := cursor.curX, cursor.curY
			if cursor.hasCubicCtrl {
				refX = 2*cursor.curX - cursor.prevCtrlX
				refY = 2*cursor.curY - cursor.prevCtrlY
			}
			if qc1x == refX && qc1y == refY {
				if cursor.lastCmd != 's' {
					buf = append(buf, 's')
					buf = appendSVGCoord(buf, qc2x-cursor.curX, prec, scale, false)
					cursor.lastCmd = 's'
				} else {
					buf = appendSVGCoord(buf, qc2x-cursor.curX, prec, scale, true)
				}
				buf = appendSVGCoord(buf, qc2y-cursor.curY, prec, scale, true)
				buf = appendSVGCoord(buf, qx-cursor.curX, prec, scale, true)
				buf = appendSVGCoord(buf, qy-cursor.curY, prec, scale, true)
			} else {
				if cursor.lastCmd != 'c' {
					buf = append(buf, 'c')
					buf = appendSVGCoord(buf, qc1x-cursor.curX, prec, scale, false)
					cursor.lastCmd = 'c'
				} else {
					buf = appendSVGCoord(buf, qc1x-cursor.curX, prec, scale, true)
				}
				buf = appendSVGCoord(buf, qc1y-cursor.curY, prec, scale, true)
				buf = appendSVGCoord(buf, qc2x-cursor.curX, prec, scale, true)
				buf = appendSVGCoord(buf, qc2y-cursor.curY, prec, scale, true)
				buf = appendSVGCoord(buf, qx-cursor.curX, prec, scale, true)
				buf = appendSVGCoord(buf, qy-cursor.curY, prec, scale, true)
			}
			cursor.prevCtrlX, cursor.prevCtrlY = qc2x, qc2y
			cursor.curX, cursor.curY = qx, qy
			cursor.hasQuadCtrl = false
			cursor.hasCubicCtrl = true
		case GeometryClose:
			buf = append(buf, 'z')
			cursor.curX, cursor.curY = cursor.startX, cursor.startY
			cursor.hasQuadCtrl = false
			cursor.hasCubicCtrl = false
			cursor.lastCmd = 'z'
		}
	}
	return buf
}

// appendSVGColorHex 零分配将预乘color.RGBA转为十六进制颜色追加到缓冲并返回归一化不透明度
// 入参: buf 目标缓冲, c 预乘颜色
// 返回: []byte 追加后的字节切片, float64 不透明度
func appendSVGColorHex(buf []byte, c color.RGBA) ([]byte, float64) {
	if c.A == 0 {
		return append(buf, '#', '0', '0', '0'), 0
	}
	r, g, b := c.R, c.G, c.B
	if c.A < 255 {
		a := uint32(c.A)
		r = uint8(min(255, (uint32(c.R)*255+a/2)/a))
		g = uint8(min(255, (uint32(c.G)*255+a/2)/a))
		b = uint8(min(255, (uint32(c.B)*255+a/2)/a))
	}
	if r>>4 == r&0xf && g>>4 == g&0xf && b>>4 == b&0xf {
		return append(buf, '#', svgHexDigits[r&0xf], svgHexDigits[g&0xf], svgHexDigits[b&0xf]), float64(c.A) / 255.0
	}
	return append(buf, '#', svgHexDigits[r>>4], svgHexDigits[r&0xf], svgHexDigits[g>>4], svgHexDigits[g&0xf], svgHexDigits[b>>4], svgHexDigits[b&0xf]), float64(c.A) / 255.0
}

// appendSVGOpacity 零分配将去尾零的不透明度数值追加到缓冲
// 入参: buf 目标缓冲, op 归一化不透明度
// 返回: []byte 追加后的字节切片
func appendSVGOpacity(buf []byte, op float64) []byte {
	var tmp [32]byte
	s := strconv.AppendFloat(tmp[:0], op, 'f', 5, 64)
	for len(s) > 0 && s[len(s)-1] == '0' {
		s = s[:len(s)-1]
	}
	if len(s) > 0 && s[len(s)-1] == '.' {
		s = s[:len(s)-1]
	}
	return append(buf, s...)
}

// appendSVGFillAttr 按SVG规范追加纯色填充属性，黑色不透明省略默认fill属性
// 入参: buf 输出缓冲, c 预乘填充颜色
// 返回: []byte 追加后的字节切片
func appendSVGFillAttr(buf []byte, c color.RGBA) []byte {
	if c.A == 255 {
		if c.R == 0 && c.G == 0 && c.B == 0 {
			return buf
		}
		buf = append(buf, ` fill="`...)
		buf, _ = appendSVGColorHex(buf, c)
		return append(buf, '"')
	}
	if c.A == 0 {
		return append(buf, ` fill="none"`...)
	}
	buf = append(buf, ` fill="`...)
	var op float64
	buf, op = appendSVGColorHex(buf, c)
	buf = append(buf, `" fill-opacity="`...)
	buf = appendSVGOpacity(buf, op)
	return append(buf, '"')
}

// appendSVGStrokeAttr 按SVG规范追加纯色描边属性
// 入参: buf 输出缓冲, c 预乘描边颜色
// 返回: []byte 追加后的字节切片
func appendSVGStrokeAttr(buf []byte, c color.RGBA) []byte {
	if c.A == 0 {
		return append(buf, ` stroke="none"`...)
	}
	buf = append(buf, ` stroke="`...)
	var op float64
	buf, op = appendSVGColorHex(buf, c)
	buf = append(buf, '"')
	if c.A < 255 {
		buf = append(buf, ` stroke-opacity="`...)
		buf = appendSVGOpacity(buf, op)
		buf = append(buf, '"')
	}
	return buf
}

// writeRemappedSVGFragment 在SVG标签属性内将模板长哈希clip与字形ID归约为本页短序号，并按需附加前缀作用域
// 入参: w 输出流, scratch 复用字节缓冲, scopeScratch 作用域二次改写复用字节缓冲, raw 原始模板片段字节, idMap 长哈希到短序号映射表, idPrefix 原始ID前缀, escapedIDPrefix 转义ID前缀, defPrefixes 局部定义前缀列表
// 返回: error 写入错误
func writeRemappedSVGFragment(w io.Writer, scratch, scopeScratch *[]byte, raw []byte, idMap map[string]string, idPrefix, escapedIDPrefix string, defPrefixes []string) error {
	if len(raw) == 0 {
		return nil
	}
	buf := (*scratch)[:0]
	if cap(buf) < len(raw) {
		buf = make([]byte, 0, len(raw))
	}
	pos := 0
	for pos < len(raw) {
		relOpen := bytes.IndexByte(raw[pos:], '<')
		if relOpen < 0 {
			buf = append(buf, raw[pos:]...)
			break
		}
		tagStart := pos + relOpen
		buf = append(buf, raw[pos:tagStart]...)
		relClose := bytes.IndexByte(raw[tagStart:], '>')
		if relClose < 0 {
			buf = append(buf, raw[tagStart:]...)
			break
		}
		tagEnd := tagStart + relClose + 1
		tag := raw[tagStart:tagEnd]
		hasClip := bytes.Contains(tag, []byte("url(#ofdgo-clip-"))
		hasGlyph := bytes.Contains(tag, []byte(`href="#gt`))
		if !hasClip && !hasGlyph {
			buf = append(buf, tag...)
			pos = tagEnd
			continue
		}
		tpos := 0
		for tpos < len(tag) {
			nextClip := -1
			if hasClip {
				nextClip = bytes.Index(tag[tpos:], []byte("url(#ofdgo-clip-"))
			}
			nextGlyph := -1
			if hasGlyph {
				nextGlyph = bytes.Index(tag[tpos:], []byte(`href="#gt`))
			}
			if nextClip < 0 && nextGlyph < 0 {
				buf = append(buf, tag[tpos:]...)
				break
			}
			if nextClip >= 0 && (nextGlyph < 0 || nextClip < nextGlyph) {
				abs := tpos + nextClip
				idStart := abs + len("url(#")
				endRel := bytes.IndexByte(tag[idStart:], ')')
				if endRel < 0 {
					buf = append(buf, tag[tpos:]...)
					break
				}
				rawID := string(tag[idStart : idStart+endRel])
				if shortID, ok := idMap[rawID]; ok {
					buf = append(buf, tag[tpos:idStart]...)
					buf = append(buf, shortID...)
					tpos = idStart + endRel
					continue
				}
				buf = append(buf, tag[tpos:idStart+endRel]...)
				tpos = idStart + endRel
				continue
			}
			abs := tpos + nextGlyph
			idStart := abs + len(`href="#`)
			endRel := bytes.IndexByte(tag[idStart:], '"')
			if endRel < 0 {
				buf = append(buf, tag[tpos:]...)
				break
			}
			rawID := string(tag[idStart : idStart+endRel])
			if shortID, ok := idMap[rawID]; ok {
				buf = append(buf, tag[tpos:idStart]...)
				buf = append(buf, shortID...)
				tpos = idStart + endRel
				continue
			}
			buf = append(buf, tag[tpos:idStart+endRel]...)
			tpos = idStart + endRel
		}
		pos = tagEnd
	}
	*scratch = buf
	if escapedIDPrefix != "" && len(defPrefixes) > 0 {
		if scopeScratch == nil || scopeScratch == scratch {
			var tmp []byte
			scopeScratch = &tmp
		}
		return writeScopedSVGFragment(w, scopeScratch, buf, idPrefix, escapedIDPrefix, false, false, defPrefixes)
	}
	_, err := w.Write(buf)
	return err
}

// svgShouldPrescanPage 按页内对象规模快速判断是否值得执行双遍字形频次预扫描，小页直接跳过以提速
// 入参: page 页面或模板内容
// 返回: bool 是否应执行prescanPageGlyphCounts
func svgShouldPrescanPage(page *PageContent) bool {
	if page == nil {
		return false
	}
	if len(page.Template) > 0 {
		return true
	}
	textObjs := 0
	textBytes := 0
	for i := range page.Content.Layer {
		objs := page.Content.Layer[i].Objects
		for j := range objs {
			switch objs[j].Type {
			case "CompositeObject":
				return true
			case "TextObject":
				t := objs[j].TextObject
				if t == nil {
					continue
				}
				textObjs++
				for k := range t.TextCode {
					textBytes += len(t.TextCode[k].Value)
					if t.TextCode[k].Index != "" {
						textBytes += 16
					}
				}
				if textObjs >= 2 || textBytes >= 8 {
					return true
				}
			}
		}
	}
	return false
}

// svgScopeClipURLs 仅在SVG标签属性内为clip-path的ofdgo-clip引用添加作用域前缀，不触碰正文文本
// 入参: raw 原始SVG字节, prefix 作用域前缀
// 返回: []byte 作用域化后的SVG字节
func svgScopeClipURLs(raw []byte, prefix string) []byte {
	if prefix == "" || len(raw) == 0 {
		return raw
	}
	marker := []byte(`clip-path="url(#ofdgo-clip-`)
	if !bytes.Contains(raw, marker) {
		return raw
	}
	escaped := []byte(html.EscapeString(prefix))
	out := make([]byte, 0, len(raw)+64)
	pos := 0
	for pos < len(raw) {
		relOpen := bytes.IndexByte(raw[pos:], '<')
		if relOpen < 0 {
			out = append(out, raw[pos:]...)
			break
		}
		tagStart := pos + relOpen
		out = append(out, raw[pos:tagStart]...)
		relClose := bytes.IndexByte(raw[tagStart:], '>')
		if relClose < 0 {
			out = append(out, raw[tagStart:]...)
			break
		}
		tagEnd := tagStart + relClose + 1
		tag := raw[tagStart:tagEnd]
		if !bytes.Contains(tag, marker) {
			out = append(out, tag...)
			pos = tagEnd
			continue
		}
		tpos := 0
		for tpos < len(tag) {
			idx := bytes.Index(tag[tpos:], marker)
			if idx < 0 {
				out = append(out, tag[tpos:]...)
				break
			}
			abs := tpos + idx
			validBoundary := abs > 0 && (tag[abs-1] == ' ' || tag[abs-1] == '\t' || tag[abs-1] == '\n')
			insertAt := abs + len(`clip-path="url(#`)
			if validBoundary {
				out = append(out, tag[tpos:insertAt]...)
				out = append(out, escaped...)
				out = append(out, tag[insertAt:abs+len(marker)]...)
			} else {
				out = append(out, tag[tpos:abs+len(marker)]...)
			}
			tpos = abs + len(marker)
		}
		pos = tagEnd
	}
	return out
}

// svgScopeGlyphURLs 仅在SVG标签属性内为模板或签章共享字形引用href="#gt添加作用域前缀
// 入参: raw 原始SVG字节, prefix 作用域前缀
// 返回: []byte 作用域化后的SVG字节
func svgScopeGlyphURLs(raw []byte, prefix string) []byte {
	if prefix == "" || len(raw) == 0 {
		return raw
	}
	if !bytes.Contains(raw, []byte(`href="#gt`)) {
		return raw
	}
	escaped := []byte(html.EscapeString(prefix))
	out := make([]byte, 0, len(raw)+64)
	pos := 0
	for pos < len(raw) {
		relOpen := bytes.IndexByte(raw[pos:], '<')
		if relOpen < 0 {
			out = append(out, raw[pos:]...)
			break
		}
		tagStart := pos + relOpen
		out = append(out, raw[pos:tagStart]...)
		relClose := bytes.IndexByte(raw[tagStart:], '>')
		if relClose < 0 {
			out = append(out, raw[tagStart:]...)
			break
		}
		tagEnd := tagStart + relClose + 1
		tag := raw[tagStart:tagEnd]
		if !bytes.Contains(tag, []byte(`href="#gt`)) {
			out = append(out, tag...)
			pos = tagEnd
			continue
		}
		tpos := 0
		for tpos < len(tag) {
			idx := bytes.Index(tag[tpos:], []byte(`href="#gt`))
			if idx < 0 {
				out = append(out, tag[tpos:]...)
				break
			}
			abs := tpos + idx
			validBoundary := abs > 0 && (tag[abs-1] == ' ' || tag[abs-1] == ':' || tag[abs-1] == '\t' || tag[abs-1] == '\n')
			insertAt := abs + len(`href="#`)
			if validBoundary {
				out = append(out, tag[tpos:insertAt]...)
				out = append(out, escaped...)
				out = append(out, tag[insertAt:abs+len(`href="#gt`)]...)
			} else {
				out = append(out, tag[tpos:abs+len(`href="#gt`)]...)
			}
			tpos = abs + len(`href="#gt`)
		}
		pos = tagEnd
	}
	return out
}

// writeScopedSVGFragment 单遍扫描SVG片段并同步完成clip、glyph及多嵌套前缀的作用域化，分块流式写入目标流
// 入参: w 目标输出流, scratch 可复用写缓冲, raw 原始SVG字节, outerPrefix 外层未转义前缀, outerEscaped 外层已转义前缀, scopeClip 是否改写clip引用, scopeGlyph 是否改写glyph引用, defPrefixes 嵌套定义前缀列表
// 返回: error 写入错误
func writeScopedSVGFragment(w io.Writer, scratch *[]byte, raw []byte, outerPrefix, outerEscaped string, scopeClip, scopeGlyph bool, defPrefixes []string) error {
	if len(raw) == 0 {
		return nil
	}
	needClip := scopeClip && outerPrefix != ""
	needGlyph := scopeGlyph && outerPrefix != ""
	needDefs := outerEscaped != "" && len(defPrefixes) > 0
	if !needClip && !needGlyph && !needDefs {
		_, err := w.Write(raw)
		return err
	}
	buf := (*scratch)[:0]
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		_, err := w.Write(buf)
		buf = buf[:0]
		return err
	}
	outerClip := []byte(outerPrefix)
	outerEsc := []byte(outerEscaped)
	pos := 0
	for pos < len(raw) {
		relOpen := bytes.IndexByte(raw[pos:], '<')
		if relOpen < 0 {
			buf = append(buf, raw[pos:]...)
			break
		}
		tagStart := pos + relOpen
		buf = append(buf, raw[pos:tagStart]...)
		relClose := bytes.IndexByte(raw[tagStart:], '>')
		if relClose < 0 {
			buf = append(buf, raw[tagStart:]...)
			break
		}
		tagEnd := tagStart + relClose + 1
		tag := raw[tagStart:tagEnd]
		tpos := 0
		for tpos < len(tag) {
			if needClip && tpos+6 <= len(tag) && bytes.Equal(tag[tpos:tpos+6], []byte(`url(#c`)) && (tpos == 0 || tag[tpos-1] == '"' || tag[tpos-1] == '\'' || tag[tpos-1] == ' ') {
				if tpos+6 < len(tag) && tag[tpos+6] >= '0' && tag[tpos+6] <= '9' {
					buf = append(buf, `url(#`...)
					buf = append(buf, outerClip...)
					buf = append(buf, 'c')
					tpos += 6
					continue
				}
			}
			if needGlyph && tpos+9 <= len(tag) && bytes.Equal(tag[tpos:tpos+9], []byte(`href="#gt`)) && (tpos == 0 || tag[tpos-1] == ' ' || tag[tpos-1] == ':' || tag[tpos-1] == '\t' || tag[tpos-1] == '\n') {
				buf = append(buf, `href="#`...)
				buf = append(buf, outerClip...)
				buf = append(buf, `gt`...)
				tpos += 9
				continue
			}
			if needDefs {
				matched := false
				if tpos+4 < len(tag) && bytes.Equal(tag[tpos:tpos+4], []byte(`id="`)) && (tpos == 0 || tag[tpos-1] == ' ' || tag[tpos-1] == '\t' || tag[tpos-1] == '\n') {
					rest := tag[tpos+4:]
					for _, fp := range defPrefixes {
						if fp != "" && len(rest) >= len(fp) && string(rest[:len(fp)]) == fp {
							buf = append(buf, `id="`...)
							buf = append(buf, outerEsc...)
							buf = append(buf, fp...)
							tpos += 4 + len(fp)
							matched = true
							break
						}
					}
				} else if tpos+5 < len(tag) && bytes.Equal(tag[tpos:tpos+5], []byte(`url(#`)) && (tpos == 0 || tag[tpos-1] == '"' || tag[tpos-1] == '\'' || tag[tpos-1] == ' ') {
					rest := tag[tpos+5:]
					for _, fp := range defPrefixes {
						if fp != "" && len(rest) >= len(fp) && string(rest[:len(fp)]) == fp {
							buf = append(buf, `url(#`...)
							buf = append(buf, outerEsc...)
							buf = append(buf, fp...)
							tpos += 5 + len(fp)
							matched = true
							break
						}
					}
				} else if tpos+7 < len(tag) && bytes.Equal(tag[tpos:tpos+7], []byte(`href="#`)) && (tpos == 0 || tag[tpos-1] == ' ' || tag[tpos-1] == ':' || tag[tpos-1] == '\t' || tag[tpos-1] == '\n') {
					rest := tag[tpos+7:]
					for _, fp := range defPrefixes {
						if fp != "" && len(rest) >= len(fp) && string(rest[:len(fp)]) == fp {
							buf = append(buf, `href="#`...)
							buf = append(buf, outerEsc...)
							buf = append(buf, fp...)
							tpos += 7 + len(fp)
							matched = true
							break
						}
					}
				}
				if matched {
					continue
				}
			}
			buf = append(buf, tag[tpos])
			tpos++
		}
		pos = tagEnd
		if len(buf) >= 4096 {
			if err := flush(); err != nil {
				*scratch = buf[:0]
				return err
			}
		}
	}
	err := flush()
	*scratch = buf[:0]
	return err
}

// svgScopePrefixIDs 仅在SVG标签属性内为带指定命名空间前缀的id、url(#与href="#引用追加外层作用域前缀
// 入参: raw 原始SVG或defs字节, fragPrefix 片段内部命名空间前缀, outerEscapedPrefix 已HTML转义的外层作用域前缀
// 返回: []byte 作用域化后的字节
func svgScopePrefixIDs(raw []byte, fragPrefix, outerEscapedPrefix string) []byte {
	if outerEscapedPrefix == "" || fragPrefix == "" || len(raw) == 0 {
		return raw
	}
	fp := []byte(fragPrefix)
	if !bytes.Contains(raw, fp) {
		return raw
	}
	outer := []byte(outerEscapedPrefix)
	out := make([]byte, 0, len(raw)+64)
	pos := 0
	for pos < len(raw) {
		relOpen := bytes.IndexByte(raw[pos:], '<')
		if relOpen < 0 {
			out = append(out, raw[pos:]...)
			break
		}
		tagStart := pos + relOpen
		out = append(out, raw[pos:tagStart]...)
		relClose := bytes.IndexByte(raw[tagStart:], '>')
		if relClose < 0 {
			out = append(out, raw[tagStart:]...)
			break
		}
		tagEnd := tagStart + relClose + 1
		tag := raw[tagStart:tagEnd]
		if !bytes.Contains(tag, fp) {
			out = append(out, tag...)
			pos = tagEnd
			continue
		}
		tpos := 0
		for tpos < len(tag) {
			idx := bytes.Index(tag[tpos:], fp)
			if idx < 0 {
				out = append(out, tag[tpos:]...)
				break
			}
			abs := tpos + idx
			matched := false
			if abs >= 4 && bytes.Equal(tag[abs-4:abs], []byte(`id="`)) && (abs == 4 || tag[abs-5] == ' ' || tag[abs-5] == '\t' || tag[abs-5] == '\n') {
				matched = true
			} else if abs >= 5 && bytes.Equal(tag[abs-5:abs], []byte(`url(#`)) && (abs == 5 || tag[abs-6] == '"' || tag[abs-6] == '\'' || tag[abs-6] == ' ') {
				matched = true
			} else if abs >= 7 && bytes.Equal(tag[abs-7:abs], []byte(`href="#`)) && (abs == 7 || tag[abs-8] == ' ' || tag[abs-8] == ':' || tag[abs-8] == '\t' || tag[abs-8] == '\n') {
				matched = true
			}
			if matched {
				out = append(out, tag[tpos:abs]...)
				out = append(out, outer...)
				out = append(out, fp...)
			} else {
				out = append(out, tag[tpos:abs+len(fp)]...)
			}
			tpos = abs + len(fp)
		}
		pos = tagEnd
	}
	return out
}

// svgRoundLinear6 将线性变换矩阵按6位小数规整并计算其逆矩阵，排除奇异或极端尺度矩阵
// 入参: m 原始2x2线性变换矩阵
// 返回: Matrix 规整后的基准线性矩阵, Matrix 基准逆矩阵, bool 是否有效可逆
func svgRoundLinear6(m Matrix) (Matrix, Matrix, bool) {
	round6 := func(v float64) float64 {
		if !finite(v) {
			return v
		}
		r := math.Round(v*1e6) / 1e6
		if r == 0 {
			return 0
		}
		return r
	}
	base := Matrix{
		a: round6(m.a),
		b: round6(m.b),
		c: round6(m.c),
		d: round6(m.d),
	}
	if !finite(base.a) || !finite(base.b) || !finite(base.c) || !finite(base.d) {
		return Matrix{}, Matrix{}, false
	}
	det := math.Abs(base.a*base.d - base.b*base.c)
	if !finite(det) || det < 1e-6 || det > 1e6 {
		return Matrix{}, Matrix{}, false
	}
	inv, ok := base.Invert()
	if !ok {
		return Matrix{}, Matrix{}, false
	}
	return base, inv, true
}

// svgPrepareRelativeGlyphTransform 计算当前字形相对基准定义的规范变换矩阵与量化局部原点坐标
// 入参: emLinear 当前字形线性矩阵, baseLinear 定义基准线性矩阵, baseInv 基准逆矩阵, x/y 基线页面坐标, fscale 坐标定点倍率
// 返回: Matrix 规范相对变换矩阵, int64 局部量化X, int64 局部量化Y, bool 是否单位矩阵, bool 是否有效可复用
func svgPrepareRelativeGlyphTransform(emLinear, baseLinear, baseInv Matrix, x, y, fscale float64) (Matrix, int64, int64, bool, bool) {
	round6 := func(v float64) float64 {
		if !finite(v) {
			return v
		}
		r := math.Round(v*1e6) / 1e6
		if r == 0 {
			return 0
		}
		return r
	}
	if emLinear.a == baseLinear.a && emLinear.b == baseLinear.b && emLinear.c == baseLinear.c && emLinear.d == baseLinear.d {
		qux, quy, okXY := svgQuantizeXY(x, y, fscale)
		if !okXY {
			return Matrix{}, 0, 0, false, false
		}
		return IdentityMatrix(), qux, quy, true, true
	}
	rel := Matrix{a: emLinear.a, b: emLinear.b, c: emLinear.c, d: emLinear.d}.Multiply(baseInv)
	useMat := Matrix{
		a: round6(rel.a),
		b: round6(rel.b),
		c: round6(rel.c),
		d: round6(rel.d),
	}
	if !finite(useMat.a) || !finite(useMat.b) || !finite(useMat.c) || !finite(useMat.d) {
		return Matrix{}, 0, 0, false, false
	}
	det := math.Abs(useMat.a*useMat.d - useMat.b*useMat.c)
	if !finite(det) || det < 1e-4 || det > 256 || math.Hypot(useMat.a, useMat.b) > 16 || math.Hypot(useMat.c, useMat.d) > 16 {
		return Matrix{}, 0, 0, false, false
	}
	isIdentity := math.Abs(useMat.a-1) < 1e-6 && math.Abs(useMat.d-1) < 1e-6 && math.Abs(useMat.b) < 1e-6 && math.Abs(useMat.c) < 1e-6
	var ux, uy float64
	if isIdentity {
		useMat = IdentityMatrix()
		ux, uy = x, y
	} else {
		inv, ok := useMat.Invert()
		if !ok {
			return Matrix{}, 0, 0, false, false
		}
		ux, uy = inv.Transform(x, y)
	}
	if !finite(ux) || !finite(uy) || math.Abs(ux) > 1e6 || math.Abs(uy) > 1e6 {
		return Matrix{}, 0, 0, false, false
	}
	qux, quy, okXY := svgQuantizeXY(ux, uy, fscale)
	if !okXY {
		return Matrix{}, 0, 0, false, false
	}
	return useMat, qux, quy, isIdentity, true
}

// svgBoxTransformedInsideRect 判断局部包围盒经仿射变换和平移后是否完全位于目标矩形内
// 入参: local 局部包围盒, m 线性变换矩阵, tx/ty 页面平移偏移, rect 裁剪矩形
// 返回: bool 是否完全位于裁剪矩形内
func svgBoxTransformedInsideRect(local Box, m Matrix, tx, ty float64, rect Box) bool {
	minX, minY, maxX, maxY := rect.X-1e-6, rect.Y-1e-6, rect.X+rect.W+1e-6, rect.Y+rect.H+1e-6
	corners := [4][2]float64{
		{local.X, local.Y},
		{local.X + local.W, local.Y},
		{local.X + local.W, local.Y + local.H},
		{local.X, local.Y + local.H},
	}
	for _, pt := range corners {
		px := m.a*pt[0] + m.c*pt[1] + tx
		py := m.b*pt[0] + m.d*pt[1] + ty
		if px < minX || py < minY || px > maxX || py > maxY {
			return false
		}
	}
	return true
}

// svgHash128Bytes 使用进程内双种子maphash计算字节切片的128位高速非加密哈希
// 入参: data 输入字节切片
// 返回: uint64 哈希低64位, uint64 哈希高64位
func svgHash128Bytes(data []byte) (uint64, uint64) {
	return maphash.Bytes(svgPixelHashSeed1, data), maphash.Bytes(svgPixelHashSeed2, data)
}

// writeMaphashPairBytes 按分块响应取消将字节切片同时写入双种子maphash状态器
// 入参: ctx 取消上下文, h1 哈希器1, h2 哈希器2, data 输入字节
// 返回: bool 是否未取消且完成写入
func writeMaphashPairBytes(ctx context.Context, h1, h2 *maphash.Hash, data []byte) bool {
	const chunkSize = 256 << 10
	for off := 0; off < len(data); off += chunkSize {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		end := min(off+chunkSize, len(data))
		_, _ = h1.Write(data[off:end])
		_, _ = h2.Write(data[off:end])
	}
	return ctx == nil || ctx.Err() == nil
}

// finishMaphashDigest 将双种子128位哈希值与长度元信息打包为32字节摘要键
// 入参: h1 哈希器1, h2 哈希器2, tag 分类标签, length 总字节长度
// 返回: [32]byte 进程内高速去重摘要
func finishMaphashDigest(h1, h2 *maphash.Hash, tag, length uint64) [32]byte {
	var digest [32]byte
	binary.LittleEndian.PutUint64(digest[0:8], h1.Sum64())
	binary.LittleEndian.PutUint64(digest[8:16], h2.Sum64())
	binary.LittleEndian.PutUint64(digest[16:24], tag)
	binary.LittleEndian.PutUint64(digest[24:32], length)
	return digest
}

// writeDigestBytes 按分块响应取消并将像素或编码字节写入哈希计算器
// 入参: ctx 取消上下文, h 哈希实例, data 输入字节
// 返回: bool 是否未取消并完成写入
func writeDigestBytes(ctx context.Context, h hash.Hash, data []byte) bool {
	for len(data) > 0 {
		if ctx.Err() != nil {
			return false
		}
		count := min(len(data), 32<<10)
		h.Write(data[:count])
		data = data[count:]
	}
	return ctx.Err() == nil
}

// materializeSVGImage 将延迟或包装像素图像转为标准缓冲，透传常见内存布局与1-bit打包位图以控制体积与内存
// 入参: ctx 取消上下文, img 原始图像, limit 允许物化的像素字节上限
// 返回: image.Image 标准内存图像或原图, error 取消错误
func materializeSVGImage(ctx context.Context, img image.Image, limit int) (image.Image, error) {
	switch img.(type) {
	case *EncodedImage, *image.NRGBA, *image.NRGBA64, *image.RGBA, *image.RGBA64, *image.Gray, *image.Gray16, *image.Paletted, *image.YCbCr, *image.CMYK, packed1BitImage:
		return img, nil
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 || limit <= 0 {
		return img, nil
	}
	high := baseimage.HighPrecision(img)
	bpp := 4
	if high {
		bpp = 8
	}
	if int64(w)*int64(h)*int64(bpp) > int64(limit) {
		return img, nil
	}
	if high {
		out := image.NewNRGBA64(image.Rect(0, 0, w, h))
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			row := out.Pix[y*out.Stride : y*out.Stride+w*8]
			for x := range w {
				c := baseimage.NRGBA64At(img, bounds.Min.X+x, bounds.Min.Y+y)
				off := x * 8
				row[off], row[off+1] = byte(c.R>>8), byte(c.R)
				row[off+2], row[off+3] = byte(c.G>>8), byte(c.G)
				row[off+4], row[off+5] = byte(c.B>>8), byte(c.B)
				row[off+6], row[off+7] = byte(c.A>>8), byte(c.A)
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return out, nil
	}
	return baseimage.ToNRGBA(ctx, img)
}

// svgPixelDigest 对编码图像或标准像素缓冲使用高速128位双种子maphash计算进程内去重摘要，不展开延迟图像
// 入参: ctx 取消上下文, img 原始图像, limit 可参与缓存的像素字节上限
// 返回: [32]byte 内容摘要, bool 是否为支持的图像布局
func svgPixelDigest(ctx context.Context, img image.Image, limit int) ([32]byte, bool) {
	if limit <= 0 {
		return [32]byte{}, false
	}
	var h1, h2 maphash.Hash
	h1.SetSeed(svgPixelHashSeed1)
	h2.SetSeed(svgPixelHashSeed2)
	if encoded, ok := img.(*EncodedImage); ok {
		raw := encoded.Bytes()
		if len(raw) == 0 {
			return [32]byte{}, false
		}
		sum, mime := encoded.ContentMeta()
		_, _ = h1.WriteString("encoded:")
		_, _ = h1.WriteString(mime)
		_ = h1.WriteByte(0)
		_, _ = h1.Write(sum[:])
		_, _ = h2.WriteString("encoded:")
		_, _ = h2.WriteString(mime)
		_ = h2.WriteByte(0)
		_, _ = h2.Write(sum[:])
		return finishMaphashDigest(&h1, &h2, 100, uint64(len(raw))), true
	}
	if ycbcr, ok := img.(*image.YCbCr); ok {
		totalLen := int64(len(ycbcr.Y)) + int64(len(ycbcr.Cb)) + int64(len(ycbcr.Cr))
		if totalLen > int64(limit) {
			return [32]byte{}, false
		}
		bounds := ycbcr.Bounds()
		var header [88]byte
		for i, value := range [...]int{9, ycbcr.YStride, ycbcr.CStride, int(ycbcr.SubsampleRatio), bounds.Min.X, bounds.Min.Y, bounds.Max.X, bounds.Max.Y, len(ycbcr.Y), len(ycbcr.Cb), len(ycbcr.Cr)} {
			binary.LittleEndian.PutUint64(header[i*8:], uint64(value))
		}
		_, _ = h1.Write(header[:])
		_, _ = h2.Write(header[:])
		if !writeMaphashPairBytes(ctx, &h1, &h2, ycbcr.Y) || !writeMaphashPairBytes(ctx, &h1, &h2, ycbcr.Cb) || !writeMaphashPairBytes(ctx, &h1, &h2, ycbcr.Cr) {
			return [32]byte{}, false
		}
		return finishMaphashDigest(&h1, &h2, 9, uint64(totalLen)), true
	}
	if packed, ok := img.(packed1BitImage); ok {
		pix, stride, inverted := packed.Packed1Bit()
		bounds := packed.Bounds()
		w, h := bounds.Dx(), bounds.Dy()
		rowBytes := (w + 7) / 8
		if pix == nil || w <= 0 || h <= 0 || stride < rowBytes || int64(stride)*int64(h) > int64(len(pix)) || int64(stride)*int64(h) > int64(limit) {
			return [32]byte{}, false
		}
		invFlag := 0
		if inverted {
			invFlag = 1
		}
		var header [64]byte
		for i, value := range [...]int{10, stride, invFlag, bounds.Min.X, bounds.Min.Y, bounds.Max.X, bounds.Max.Y, rowBytes} {
			binary.LittleEndian.PutUint64(header[i*8:], uint64(value))
		}
		_, _ = h1.Write(header[:])
		_, _ = h2.Write(header[:])
		if stride == rowBytes {
			if !writeMaphashPairBytes(ctx, &h1, &h2, pix[:stride*h]) {
				return [32]byte{}, false
			}
		} else {
			for y := range h {
				if y&63 == 0 && ctx.Err() != nil {
					return [32]byte{}, false
				}
				row := pix[y*stride : y*stride+rowBytes]
				_, _ = h1.Write(row)
				_, _ = h2.Write(row)
			}
			if ctx.Err() != nil {
				return [32]byte{}, false
			}
		}
		return finishMaphashDigest(&h1, &h2, 10, uint64(rowBytes*h)), true
	}
	var pixels []byte
	var stride, kind int
	var palette color.Palette
	switch source := img.(type) {
	case *image.NRGBA:
		pixels, stride, kind = source.Pix, source.Stride, 1
	case *image.NRGBA64:
		pixels, stride, kind = source.Pix, source.Stride, 2
	case *image.RGBA:
		pixels, stride, kind = source.Pix, source.Stride, 3
	case *image.RGBA64:
		pixels, stride, kind = source.Pix, source.Stride, 4
	case *image.Gray:
		pixels, stride, kind = source.Pix, source.Stride, 5
	case *image.Gray16:
		pixels, stride, kind = source.Pix, source.Stride, 6
	case *image.CMYK:
		pixels, stride, kind = source.Pix, source.Stride, 7
	case *image.Paletted:
		pixels, stride, kind, palette = source.Pix, source.Stride, 8, source.Palette
	default:
		return [32]byte{}, false
	}
	if len(pixels) > limit {
		return [32]byte{}, false
	}
	bounds := img.Bounds()
	var header [56]byte
	for i, value := range [...]int{kind, stride, bounds.Min.X, bounds.Min.Y, bounds.Max.X, bounds.Max.Y, len(palette)} {
		binary.LittleEndian.PutUint64(header[i*8:], uint64(value))
	}
	_, _ = h1.Write(header[:])
	_, _ = h2.Write(header[:])
	if len(palette) > 0 {
		var entry [8]byte
		for _, c := range palette {
			r, g, b, a := c.RGBA()
			binary.LittleEndian.PutUint16(entry[0:2], uint16(r))
			binary.LittleEndian.PutUint16(entry[2:4], uint16(g))
			binary.LittleEndian.PutUint16(entry[4:6], uint16(b))
			binary.LittleEndian.PutUint16(entry[6:8], uint16(a))
			_, _ = h1.Write(entry[:])
			_, _ = h2.Write(entry[:])
		}
	}
	if !writeMaphashPairBytes(ctx, &h1, &h2, pixels) {
		return [32]byte{}, false
	}
	return finishMaphashDigest(&h1, &h2, uint64(kind), uint64(len(pixels))), true
}

// svgImageNeedsTransparentEdge 仅当图像边缘存在非零与透明混合像素或需色域规范化时才启用透明补边，避免全不透明或纯白底图像重复解码重编
// 入参: img 图像对象, m 像素到页面毫米变换矩阵, axisAligned 变换是否轴对齐
// 返回: bool 是否需要执行透明补边
func svgImageNeedsTransparentEdge(img image.Image, m Matrix, axisAligned bool) bool {
	if img == nil {
		return false
	}
	if _, is1Bit := img.(packed1BitImage); is1Bit {
		return false
	}
	if isOpaqueEncodedImage(img) || (axisAligned && isDirectSVGEncodedImage(img)) {
		return false
	}
	switch src := img.(type) {
	case *image.Gray, *image.Gray16, *image.YCbCr, *image.CMYK:
		return false
	case *image.RGBA:
		return svgBorderHasMixedAlpha(src.Pix, src.Stride, src.Rect.Dx(), src.Rect.Dy())
	case *image.NRGBA:
		return svgBorderHasMixedAlpha(src.Pix, src.Stride, src.Rect.Dx(), src.Rect.Dy())
	}
	return true
}

// svgBorderHasMixedAlpha 在O(W+H)时间内检查图像最外圈四条边是否存在非零Alpha与透明混合像素
// 入参: pix RGBA/NRGBA像素字节, stride 行字节步长, w 宽, h 高
// 返回: bool 外圈是否存在非零Alpha与透明混合像素
func svgBorderHasMixedAlpha(pix []byte, stride, w, h int) bool {
	if w <= 0 || h <= 0 || stride < w*4 || len(pix) < (h-1)*stride+w*4 {
		return false
	}
	hasOpaque := false
	hasZero := false
	check := func(a byte) bool {
		if a == 0 {
			hasZero = true
		} else {
			hasOpaque = true
			if a < 255 {
				return true
			}
		}
		return hasOpaque && hasZero
	}
	topOff := 0
	botOff := (h - 1) * stride
	for x := range w {
		if check(pix[topOff+x*4+3]) || check(pix[botOff+x*4+3]) {
			return true
		}
	}
	for y := 1; y < h-1; y++ {
		off := y * stride
		if check(pix[off+3]) || check(pix[off+(w-1)*4+3]) {
			return true
		}
	}
	return false
}

// appendWalkActionSource 在单遍页面遍历中同步提取单个图形对象的点击动作来源，与PageLinksContext逐字段等价
// 入参: sources 动作来源列表, object 图形对象, state 继承渲染状态
// 返回: []actionSource 追加后的动作来源列表
func appendWalkActionSource(sources []actionSource, object *GraphicObject, state RenderState) []actionSource {
	if object == nil {
		return sources
	}
	var boundary, ctm string
	var actions []Action
	composite := false
	switch object.Type {
	case "TextObject":
		if object.TextObject != nil {
			boundary, ctm, actions = object.TextObject.Boundary, object.TextObject.CTM, object.TextObject.Actions
		}
	case "PathObject":
		if object.PathObject != nil {
			boundary, ctm, actions = object.PathObject.Boundary, object.PathObject.CTM, object.PathObject.Actions
		}
	case "ImageObject":
		if object.ImageObject != nil {
			boundary, ctm, actions = object.ImageObject.Boundary, object.ImageObject.CTM, object.ImageObject.Actions
		}
	case "CompositeObject":
		if object.CompositeObject != nil {
			boundary, ctm, actions = object.CompositeObject.Boundary, object.CompositeObject.CTM, object.CompositeObject.Actions
			composite = true
		}
	}
	if len(actions) == 0 {
		return sources
	}
	parent := IdentityMatrix()
	if state.Parent != nil {
		parent = *state.Parent
	}
	box, _ := ParseBox(boundary)
	placement := TranslationMatrix(box.X, box.Y).Multiply(parent)
	if state.BoundaryInCTM || composite {
		placement = parent.Multiply(TranslationMatrix(box.X, box.Y))
	}
	matrix := placement.Multiply(NewMatrix(ctm))
	source := actionSource{Box: placement.TransformBox(Box{W: box.W, H: box.H}), Actions: actions, Matrix: matrix, Graphic: true}
	if placement.a == 1 && placement.b == 0 && placement.c == 0 && placement.d == 1 {
		source.Box.W, source.Box.H = box.W, box.H
	}
	if box.W > 0 && box.H > 0 && !matrixAxisAligned(placement) {
		path := geometryRectangle(Box{W: box.W, H: box.H})
		for i := range path {
			path[i].End.X, path[i].End.Y = placement.Transform(path[i].End.X, path[i].End.Y)
		}
		source.Geo = path
		source.Path, _ = path.SVG()
	}
	return append(sources, source)
}

// reset 重置直出字形路径收集器并配置线性缩放矩阵与定点倍率
// 入参: m 字体EM至页面毫米的仿射矩阵, fscale 毫米坐标定点缩放倍率
func (b *svgDirectGlyphBuilder) reset(m Matrix, fscale float64) {
	b.ops = b.ops[:0]
	b.rawXY = b.rawXY[:0]
	b.m = m
	b.fscale = fscale
	b.minX, b.minY, b.maxX, b.maxY = 0, 0, 0, 0
	b.minQX, b.minQY, b.maxQX, b.maxQY = 0, 0, 0, 0
	b.recordRaw = false
	b.hasPoint = false
	b.open = false
	b.invalid = false
}

// transform 将字体坐标系点翻转Y轴后线性映射为页面毫米定点坐标并更新包围盒
// 入参: x 字体横坐标, y 字体纵坐标
// 返回: int64 量化横坐标, int64 量化纵坐标, bool 是否有效
func (b *svgDirectGlyphBuilder) transform(x, y float64) (int64, int64, bool) {
	px := b.m.a*x - b.m.c*y + b.m.e
	py := b.m.b*x - b.m.d*y + b.m.f
	sx, sy := px*b.fscale, py*b.fscale
	if !finite(sx) || !finite(sy) || math.Abs(sx) > 1e14 || math.Abs(sy) > 1e14 {
		b.invalid = true
		return 0, 0, false
	}
	if b.recordRaw {
		b.rawXY = append(b.rawXY, px, py)
	}
	qx, qy := int64(math.Round(sx)), int64(math.Round(sy))
	if !b.hasPoint {
		b.minX, b.maxX = px, px
		b.minY, b.maxY = py, py
		b.minQX, b.maxQX = qx, qx
		b.minQY, b.maxQY = qy, qy
		b.hasPoint = true
	} else {
		if px < b.minX {
			b.minX = px
		}
		if px > b.maxX {
			b.maxX = px
		}
		if py < b.minY {
			b.minY = py
		}
		if py > b.maxY {
			b.maxY = py
		}
		if qx < b.minQX {
			b.minQX = qx
		}
		if qx > b.maxQX {
			b.maxQX = qx
		}
		if qy < b.minQY {
			b.minQY = qy
		}
		if qy > b.maxQY {
			b.maxQY = qy
		}
	}
	return qx, qy, true
}

// MoveTo 记录毫米级字形移动命令
// 入参: x 字体横坐标, y 字体纵坐标
func (b *svgDirectGlyphBuilder) MoveTo(x, y float64) {
	if b.invalid {
		return
	}
	if b.open {
		b.ops = append(b.ops, svgQuantOp{verb: GeometryClose})
	}
	qx, qy, ok := b.transform(x, y)
	if !ok {
		return
	}
	b.ops = append(b.ops, svgQuantOp{verb: GeometryMove, x: qx, y: qy})
	b.open = true
}

// LineTo 记录毫米级字形直线命令
// 入参: x 字体横坐标, y 字体纵坐标
func (b *svgDirectGlyphBuilder) LineTo(x, y float64) {
	if b.invalid {
		return
	}
	qx, qy, ok := b.transform(x, y)
	if !ok {
		return
	}
	b.ops = append(b.ops, svgQuantOp{verb: GeometryLine, x: qx, y: qy})
	b.open = true
}

// QuadTo 记录毫米级字形二次贝塞尔曲线命令
// 入参: cx 控制点横坐标, cy 控制点纵坐标, x 终点横坐标, y 终点纵坐标
func (b *svgDirectGlyphBuilder) QuadTo(cx, cy, x, y float64) {
	if b.invalid {
		return
	}
	c1x, c1y, ok1 := b.transform(cx, cy)
	qx, qy, ok2 := b.transform(x, y)
	if !ok1 || !ok2 {
		return
	}
	b.ops = append(b.ops, svgQuantOp{verb: GeometryQuad, c1x: c1x, c1y: c1y, x: qx, y: qy})
	b.open = true
}

// CubeTo 记录毫米级字形三次贝塞尔曲线命令
// 入参: ax 第一控制点X, ay 第一控制点Y, bx 第二控制点X, by 第二控制点Y, x 终点X, y 终点Y
func (b *svgDirectGlyphBuilder) CubeTo(ax, ay, bx, by, x, y float64) {
	if b.invalid {
		return
	}
	c1x, c1y, ok1 := b.transform(ax, ay)
	c2x, c2y, ok2 := b.transform(bx, by)
	qx, qy, ok3 := b.transform(x, y)
	if !ok1 || !ok2 || !ok3 {
		return
	}
	b.ops = append(b.ops, svgQuantOp{verb: GeometryCubic, c1x: c1x, c1y: c1y, c2x: c2x, c2y: c2y, x: qx, y: qy})
	b.open = true
}

// Close 闭合当前毫米级字形子路径
func (b *svgDirectGlyphBuilder) Close() {
	if b.invalid {
		return
	}
	b.ops = append(b.ops, svgQuantOp{verb: GeometryClose})
	b.open = false
}

// svgCompactGlyphs 获取派生渲染器共享的64分片无全局锁紧凑预序列化毫米级SVG字形缓存
// 返回: *shardedSVGCompactGlyphCache 共享分片字形缓存
func (r *Renderer) svgCompactGlyphs() *shardedSVGCompactGlyphCache {
	if r == nil {
		return nil
	}
	r.sharedBackendMu.RLock()
	state, ok := r.sharedBackendStates[svgCompactGlyphCacheKey{}]
	r.sharedBackendMu.RUnlock()
	if ok {
		return state.(*shardedSVGCompactGlyphCache)
	}
	r.sharedBackendMu.Lock()
	if state, ok = r.sharedBackendStates[svgCompactGlyphCacheKey{}]; ok {
		r.sharedBackendMu.Unlock()
		return state.(*shardedSVGCompactGlyphCache)
	}
	if r.sharedBackendStates == nil {
		r.sharedBackendStates = make(map[any]any)
	}
	cache := newShardedSVGCompactGlyphCache(r.runtime(), 8<<20)
	r.sharedBackendStates[svgCompactGlyphCacheKey{}] = cache
	r.sharedBackendMu.Unlock()
	return cache
}

// RenderPageToSVGContext 按零起始页索引以零拷贝只读路径渲染单页为SVG，避免可编辑页面深拷贝
// 入参: ctx 取消上下文，nil使用后台上下文, pageIndex 零起始页面索引, writer 输出流
// 返回: error 索引、渲染、写入或取消错误
func (r *Renderer) RenderPageToSVGContext(ctx context.Context, pageIndex int, writer io.Writer) error {
	if r == nil || r.reader == nil {
		return fmt.Errorf("renderer is nil")
	}
	if writer == nil {
		return fmt.Errorf("missing output writer")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var page *PageContent
	var err error
	if r.OnPageText != nil {
		page, err = r.reader.PageContentByIndexContext(ctx, pageIndex)
	} else {
		page, err = r.reader.readPageContentByIndexReadOnly(ctx, pageIndex, false)
	}
	if err != nil {
		return err
	}
	return r.RenderToSVGContext(ctx, page, writer)
}

// RenderPageToSVGWithResourcesContext 按零起始页索引以零拷贝只读路径渲染单页为SVG并分离外部资源
// 入参: ctx 取消上下文，nil使用后台上下文, pageIndex 零起始页面索引, writer 输出流
// 返回: *SVGResources 可跨页面复用的资源, error 索引、渲染、写入或取消错误
func (r *Renderer) RenderPageToSVGWithResourcesContext(ctx context.Context, pageIndex int, writer io.Writer) (*SVGResources, error) {
	if r == nil || r.reader == nil {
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
	var page *PageContent
	var err error
	if r.OnPageText != nil {
		page, err = r.reader.PageContentByIndexContext(ctx, pageIndex)
	} else {
		page, err = r.reader.readPageContentByIndexReadOnly(ctx, pageIndex, false)
	}
	if err != nil {
		return nil, err
	}
	resources, err := r.RenderToSVGWithResourcesContext(ctx, page, writer)
	if err != nil {
		return nil, err
	}
	return &resources, nil
}

// RenderPagePreviewContext 按零起始页索引以零拷贝只读路径生成统一SVG预览容器及分离资源
// 入参: ctx 取消上下文，nil使用后台上下文, pageIndex 零起始页面索引, writer 输出流, options 显示方式
// 返回: SVGResources 需由调用方映射地址的资源, error 索引、渲染、写入或取消错误
func (r *Renderer) RenderPagePreviewContext(ctx context.Context, pageIndex int, writer io.Writer, options PreviewOptions) (SVGResources, error) {
	if r == nil || r.reader == nil {
		return SVGResources{}, fmt.Errorf("renderer is nil")
	}
	if writer == nil {
		return SVGResources{}, fmt.Errorf("missing output writer")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SVGResources{}, err
	}
	var page *PageContent
	var err error
	if r.OnPageText != nil {
		page, err = r.reader.PageContentByIndexContext(ctx, pageIndex)
	} else {
		page, err = r.reader.readPageContentByIndexReadOnly(ctx, pageIndex, false)
	}
	if err != nil {
		return SVGResources{}, err
	}
	return r.RenderPreviewContext(ctx, page, writer, options)
}

// RenderToSVGWithFonts 渲染为SVG并返回页面引用的字体资源，不在SVG中嵌入字体
// 入参: page 页面内容, writer 输出流
// 返回: []SVGFont 字体资源，可按Name复用并按Weight、Style注册, error 错误信息
func (r *Renderer) RenderToSVGWithFonts(page *PageContent, writer io.Writer) ([]SVGFont, error) {
	return r.RenderToSVGWithFontsContext(context.Background(), page, writer)
}

// RenderToSVGWithFontsContext 按取消上下文渲染为SVG并返回页面引用的字体资源
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容, writer 输出流
// 返回: []SVGFont 字体资源, error 渲染、写入或取消错误
func (r *Renderer) RenderToSVGWithFontsContext(ctx context.Context, page *PageContent, writer io.Writer) ([]SVGFont, error) {
	resources, err := r.renderSVGContext(ctx, page, writer, SVGExternalFonts)
	return resources.Fonts, err
}

// RenderToSVGWithResources 渲染为SVG并分离字体和图片，调用方需注册字体并将图片Name映射为可访问地址
// 入参: page 页面内容, writer 输出流
// 返回: SVGResources 可跨页面复用的资源, error 错误信息
func (r *Renderer) RenderToSVGWithResources(page *PageContent, writer io.Writer) (SVGResources, error) {
	return r.RenderToSVGWithResourcesContext(context.Background(), page, writer)
}

// RenderToSVGWithResourcesContext 按取消上下文渲染为SVG并分离字体和图片
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容, writer 输出流
// 返回: SVGResources 可跨页面复用的资源, error 渲染、写入或取消错误
func (r *Renderer) RenderToSVGWithResourcesContext(ctx context.Context, page *PageContent, writer io.Writer) (SVGResources, error) {
	return r.renderSVGContext(ctx, page, writer, SVGExternalResources)
}

// RenderToSVGWithObjects 渲染SVG并为页面对象和注解添加data-ofd-object分组，注解标识使用annotation:前缀
// 入参: page 页面内容, writer 输出流
// 返回: SVGResources 字体和图片资源, error 错误信息
func (r *Renderer) RenderToSVGWithObjects(page *PageContent, writer io.Writer) (SVGResources, error) {
	return r.RenderToSVGWithObjectsContext(context.Background(), page, writer)
}

// RenderToSVGWithObjectsContext 按取消上下文渲染SVG并保留页面对象与注解分组
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容, writer 输出流
// 返回: SVGResources 字体和图片资源, error 渲染、写入或取消错误
func (r *Renderer) RenderToSVGWithObjectsContext(ctx context.Context, page *PageContent, writer io.Writer) (SVGResources, error) {
	return r.renderSVGContext(ctx, page, writer, SVGObjects)
}

// RenderPreview 生成统一SVG容器及独立资源，原生程序与WebUI使用相同绘制入口
// 入参: page 页面内容, writer 输出流, options 显示方式
// 返回: SVGResources 需由调用方映射地址的资源, error 错误信息
func (r *Renderer) RenderPreview(page *PageContent, writer io.Writer, options PreviewOptions) (SVGResources, error) {
	return r.RenderPreviewContext(context.Background(), page, writer, options)
}

// RenderPreviewContext 按取消上下文生成统一SVG容器及独立资源
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容, writer 输出流, options 显示方式
// 返回: SVGResources 需由调用方映射地址的资源, error 错误信息
func (r *Renderer) RenderPreviewContext(ctx context.Context, page *PageContent, writer io.Writer, options PreviewOptions) (resources SVGResources, err error) {
	if r == nil {
		return SVGResources{}, fmt.Errorf("renderer is nil")
	}
	if writer == nil {
		return SVGResources{}, fmt.Errorf("missing output writer")
	}
	if page == nil {
		return SVGResources{}, fmt.Errorf("page is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SVGResources{}, err
	}
	prevCtx, prevKnown, prevPrefix, prevPrecision, prevPathMerge := r.pageContext, r.knownSVGResources, r.svgIDPrefix, r.svgPrecision, r.svgPathMerge
	r.pageContext, r.knownSVGResources, r.svgIDPrefix, r.svgPrecision = ctx, options.KnownResources, options.IDPrefix, options.Precision
	if options.PathMerge != nil {
		r.svgPathMerge = options.PathMerge.normalize()
	}
	if options.KnownResource != nil || options.ReadOnlyResources || options.ImageURLPrefix != "" || options.MergeGlyphPaths || options.OmitMetadata || options.OmitImageOrientationStyle {
		prevPreviewCfg, _ := ctx.Value(svgPreviewConfigKey{}).(svgPreviewConfig)
		ctx = context.WithValue(ctx, svgPreviewConfigKey{}, svgPreviewConfig{
			knownResource:             options.KnownResource,
			readOnlyResources:         options.ReadOnlyResources,
			imageURLPrefix:            options.ImageURLPrefix,
			mergeGlyphPaths:           options.MergeGlyphPaths,
			omitMetadata:              options.OmitMetadata,
			omitImageOrientationStyle: options.OmitImageOrientationStyle,
			onPageLinks:               prevPreviewCfg.onPageLinks,
		})
	}
	defer func() {
		r.pageContext, r.knownSVGResources, r.svgIDPrefix, r.svgPrecision, r.svgPathMerge = prevCtx, prevKnown, prevPrefix, prevPrecision, prevPathMerge
		for i := range resources.Fonts {
			if options.KnownResources[resources.Fonts[i].Name] || (options.KnownResource != nil && options.KnownResource(resources.Fonts[i].Name)) {
				resources.Fonts[i].Data = nil
			}
		}
		for i := range resources.Images {
			if options.KnownResources[resources.Images[i].Name] || (options.KnownResource != nil && options.KnownResource(resources.Images[i].Name)) {
				resources.Images[i].Data = nil
			}
		}
	}()
	if !options.Raster {
		renderCtx := ctx
		if options.PNGCompressionLevel == PNGNoCompression || (options.PNGCompressionLevel >= 1 && options.PNGCompressionLevel <= 9) {
			renderCtx = WithPNGCompressionLevel(ctx, options.PNGCompressionLevel)
		}
		if options.Objects {
			return r.RenderToSVGWithObjectsContext(renderCtx, page, writer)
		}
		return r.RenderToSVGWithResourcesContext(renderCtx, page, writer)
	}
	if options.Objects {
		return SVGResources{}, fmt.Errorf("raster preview does not provide SVG object groups")
	}
	mime := "image/png"
	switch strings.ToLower(strings.TrimSpace(options.RasterFormat)) {
	case "", "png":
	case "jpeg", "jpg":
		mime = "image/jpeg"
	default:
		return SVGResources{}, fmt.Errorf("unsupported raster preview format: %q", options.RasterFormat)
	}
	box, err := r.PageBoxContext(ctx, page)
	if err != nil {
		return SVGResources{}, err
	}
	var pixels bytes.Buffer
	pixelWriter := &renderCtxWriter{ctx: ctx, w: &pixels}
	if mime == "image/jpeg" {
		quality := options.JPEGQuality
		if quality <= 0 {
			quality = 85
		}
		if err := r.RenderToJPEGContext(ctx, page, pixelWriter, &jpeg.Options{Quality: quality}); err != nil {
			return SVGResources{}, err
		}
	} else {
		renderCtx := ctx
		if options.PNGCompressionLevel == PNGNoCompression || (options.PNGCompressionLevel >= 1 && options.PNGCompressionLevel <= 9) {
			renderCtx = WithPNGCompressionLevel(ctx, options.PNGCompressionLevel)
		}
		if err := r.RenderToPNGContext(renderCtx, page, pixelWriter); err != nil {
			return SVGResources{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return SVGResources{}, err
	}
	name := options.RasterResourceKey
	if name == "" {
		sum, sumErr := sha256Context(ctx, pixels.Bytes())
		if sumErr != nil {
			return SVGResources{}, sumErr
		}
		name = fmt.Sprintf("ofdgo-image-%x", sum)
	}
	href := name
	if options.ImageURLPrefix != "" {
		href = options.ImageURLPrefix + name
	}
	_, err = fmt.Fprintf(writer, `<svg xmlns="`+svgNamespace+`" width="%gmm" height="%gmm" viewBox="0 0 %g %g"><image width="%g" height="%g" preserveAspectRatio="none" href="%s"/></svg>`, box.W, box.H, box.W, box.H, box.W, box.H, html.EscapeString(href))
	if err != nil {
		return SVGResources{}, err
	}
	return SVGResources{Images: []SVGImage{{Name: name, MIME: mime, Data: pixels.Bytes()}}, TrustedSVG: true}, nil
}

// RenderFontPreview 将指定字体的前32个可见字形绘制为独立SVG，不依赖字符映射或浏览器字体
// 排除缺字字形，外部字体须精确匹配，不修改原始资源或使用无关回退字体
// 入参: ctx 取消上下文, id 字体资源标识, writer 输出流
// 返回: error 字体、轮廓、取消或写入错误
func (r *Renderer) RenderFontPreview(ctx context.Context, id string, writer io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	var resolved ResolvedFont
	var err error
	if r.backendState.isBuiltinSFNT() {
		resolved, err = r.resolveFontSourceMode(r.backendState.font(), id, true, true)
	} else {
		resolved, err = r.ResolveFont(id, true)
	}
	if err != nil {
		return err
	}
	font := &PreparedFont{ResolvedFont: resolved}
	if definition := r.fontDefinition(id); definition != nil && definition.FontFile != "" {
		font, err = r.prepareFontNative(id)
		if err != nil {
			return err
		}
	}
	metrics, err := r.preparedMetricsLazy(font)
	if err != nil {
		return err
	}
	outlines, ok := metrics.(FontOutlines)
	if !ok {
		return fmt.Errorf("font outlines: %w", ErrBackendUnavailable)
	}
	var sfntMetrics sfntFontMetrics
	var hasSFNT bool
	var previewOutline *svgGlyphOutlineBuilder
	if sfnt, ok := asSFNTFontMetrics(metrics); ok {
		sfntMetrics = sfnt
		hasSFNT = true
		previewOutline = svgGlyphOutlinePool.Get().(*svgGlyphOutlineBuilder)
		defer func() {
			if cap(previewOutline.path) <= 4096 {
				previewOutline.path = previewOutline.path[:0]
				svgGlyphOutlinePool.Put(previewOutline)
			}
		}()
	}
	paths := acquireSVGBytesBuf()
	defer releaseSVGBytesBuf(paths)
	count := 0
	for glyph := uint16(1); glyph < metrics.NumGlyphs() && count < 32; glyph++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		var outline GeometryPath
		if hasSFNT {
			previewOutline.path = previewOutline.path[:0]
			if err := sfntMetrics.outlines.Path(previewOutline, glyph, 24.0/float64(sfntMetrics.UnitsPerEm())); err != nil {
				return err
			}
			outline = previewOutline.path
		} else {
			outline, err = outlines.GlyphOutline(glyph, 24)
			if err != nil {
				return err
			}
		}
		box, err := outline.Bounds()
		if err != nil {
			return err
		}
		if box.W <= 0 || box.H <= 0 {
			continue
		}
		path, err := outline.SVG()
		if err != nil {
			return err
		}
		scale := min(1.0, 28/box.W, 32/box.H)
		x := float64(count%8)*36 + (36-box.W*scale)/2 - box.X*scale
		y := float64(count/8)*40 + (40-box.H*scale)/2 - box.Y*scale
		fmt.Fprintf(paths, `<path transform="translate(%g %g) scale(%g)" d="%s"/>`, x, y, scale, path)
		count++
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if count == 0 {
		return fmt.Errorf("font has no visible glyphs")
	}
	width, height := min(count, 8)*36, (count+7)/8*40
	_, err = fmt.Fprintf(writer, `<svg xmlns="`+svgNamespace+`" width="%d" height="%d" viewBox="0 0 %d %d">%s</svg>`, width, height, width, height, paths.Bytes())
	return err
}

// renderSVGContext 按取消上下文将SVG输出及对象分组交给指定后端
// 入参: ctx 取消上下文, page 页面内容, writer 输出流, mode 资源封装方式
// 返回: SVGResources 字体和图片资源, error 渲染、写入或取消错误
func (r *Renderer) renderSVGContext(ctx context.Context, page *PageContent, writer io.Writer, mode SVGMode) (SVGResources, error) {
	if r == nil {
		return SVGResources{}, fmt.Errorf("renderer is nil")
	}
	if writer == nil {
		return SVGResources{}, fmt.Errorf("missing output writer")
	}
	if page == nil {
		return SVGResources{}, fmt.Errorf("page is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SVGResources{}, err
	}
	if err := r.compression.Validate(); err != nil {
		return SVGResources{}, err
	}
	if err := r.compatibility.Validate(); err != nil {
		return SVGResources{}, err
	}
	svgBackend := r.backendState.svg()
	if svgBackend == nil {
		return SVGResources{}, fmt.Errorf("svg: %w", ErrBackendUnavailable)
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	var written int64
	writer = convertWriter{ctx: ctx, writer: writer, count: &written}
	return svgBackend.RenderSVG(ctx, r, page, writer, mode)
}

// renderSVGPage 基于原生页面遍历流式输出SVG与分离资源，常规页面聚合顶部defs并池化访问器与缓冲
// 入参: ctx 取消上下文, page 页面内容, writer 输出流, externalImages 是否分离图片, objects 是否输出对象分组
// 返回: SVGResources 外部资源, error 渲染或写入错误
func (r *Renderer) renderSVGPage(ctx context.Context, page *PageContent, writer io.Writer, externalImages, objects bool) (SVGResources, error) {
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	geometry, err := r.Geometry()
	if err != nil {
		return SVGResources{}, err
	}
	box, err := r.PageBoxContext(ctx, page)
	if err != nil {
		return SVGResources{}, err
	}
	buffered := svgBufioWriterPool.Get().(*bufio.Writer)
	outWriter := writer
	if ctx != nil {
		if _, ok := writer.(convertWriter); !ok {
			outWriter = &renderCtxWriter{ctx: ctx, w: writer}
		}
	}
	buffered.Reset(outWriter)
	defer func() {
		buffered.Reset(io.Discard)
		svgBufioWriterPool.Put(buffered)
	}()
	defsBuf := acquireSVGBytesBuf()
	bodyBuf := acquireSVGBytesBuf()
	defer func() {
		releaseSVGBytesBuf(defsBuf)
		releaseSVGBytesBuf(bodyBuf)
	}()
	cfg, _ := ctx.Value(svgPreviewConfigKey{}).(svgPreviewConfig)
	v := acquireSVGVisitor()
	defer releaseSVGVisitor(v)
	v.ctx = ctx
	v.renderer = r
	v.geometry = geometry
	v.writer = bodyBuf
	v.defsWriter = defsBuf
	v.defsAgg = defsBuf
	v.bodyAgg = bodyBuf
	v.width = box.W
	v.height = box.H
	if v.seen == nil {
		v.seen = make(map[string]bool)
	}
	if v.transparentEdges == nil {
		v.transparentEdges = make(map[image.Image]transparentEdgeResult)
	}
	seq := 0
	glyphSeq := 0
	v.defSeq = &seq
	v.glyphDefSeq = &glyphSeq
	v.pathMerge = r.SVGPathMerge()
	v.idPrefix = r.svgIDPrefix
	v.escapedIDPrefix = html.EscapeString(r.svgIDPrefix)
	v.precision = r.svgPrecision
	v.externalImages = externalImages
	v.hasObjects = objects
	v.collectLinks = cfg.onPageLinks != nil
	v.knownResource = cfg.knownResource
	v.readOnlyResources = cfg.readOnlyResources
	v.mergeGlyphPaths = cfg.mergeGlyphPaths
	if externalImages && cfg.imageURLPrefix != "" {
		v.imageURLPrefix = cfg.imageURLPrefix
		v.escapedImageURLPrefix = html.EscapeString(cfg.imageURLPrefix)
	}
	if box.X != 0 || box.Y != 0 {
		shift := TranslationMatrix(-box.X, -box.Y)
		v.patternPage = &shift
	}
	if externalImages && v.imageNames == nil {
		v.imageNames = make(map[svgImageKey]string)
	}
	if objects {
		v.initObjectIndex(page)
	}
	var hdrStack [512]byte
	hdr := append(hdrStack[:0], `<svg xmlns="`+svgNamespace+`" width="`...)
	hdr = appendOFDNumber(hdr, box.W)
	hdr = append(hdr, `mm" height="`...)
	hdr = appendOFDNumber(hdr, box.H)
	hdr = append(hdr, `mm" viewBox="0 0 `...)
	hdr = appendOFDNumber(hdr, box.W)
	hdr = append(hdr, ' ')
	hdr = appendOFDNumber(hdr, box.H)
	if r.transparentBackground && r.compatibility.multiplyStampBlend() {
		hdr = append(hdr, `" style="isolation:isolate">`...)
	} else {
		hdr = append(hdr, `">`...)
	}
	if !cfg.omitMetadata {
		hdr = append(hdr, svgCreatorMetadata...)
	}
	spilled := false
	growTarget := func(total int) {
		target := writer
		if cw, ok := target.(convertWriter); ok {
			target = cw.writer
		}
		if rw, ok := target.(*renderCtxWriter); ok {
			target = rw.w
		}
		if dst, ok := target.(*bytes.Buffer); ok && total > 0 {
			dst.Grow(total)
		}
	}
	flushHeaderAndBody := func(final bool) error {
		if spilled {
			return nil
		}
		spilled = true
		if final {
			tailLen := len(`<g style="image-orientation:none"></g></svg>`)
			if cfg.omitImageOrientationStyle {
				tailLen = len(`</svg>`)
			}
			total := len(hdr) + bodyBuf.Len() + tailLen
			if defsBuf.Len() > 0 {
				total += defsBuf.Len() + len(`<defs></defs>`)
			}
			for _, item := range v.deferredInlineImages {
				total += base64.StdEncoding.EncodedLen(len(item.data))
			}
			growTarget(total)
		}
		if _, err := buffered.Write(hdr); err != nil {
			return err
		}
		if defsBuf.Len() > 0 {
			if _, err := buffered.WriteString(`<defs>`); err != nil {
				return err
			}
			if _, err := buffered.Write(defsBuf.Bytes()); err != nil {
				return err
			}
			if _, err := buffered.WriteString(`</defs>`); err != nil {
				return err
			}
			defsBuf.Reset()
		}
		if !cfg.omitImageOrientationStyle {
			if _, err := buffered.WriteString(`<g style="image-orientation:none">`); err != nil {
				return err
			}
		}
		if bodyBuf.Len() > 0 {
			body := bodyBuf.Bytes()
			if len(v.deferredInlineImages) == 0 {
				if _, err := buffered.Write(body); err != nil {
					return err
				}
			} else {
				pos := 0
				for _, item := range v.deferredInlineImages {
					if item.offset > pos {
						if _, err := buffered.Write(body[pos:item.offset]); err != nil {
							return err
						}
					}
					if err := v.writeBase64(buffered, item.data); err != nil {
						return err
					}
					pos = item.offset
				}
				if pos < len(body) {
					if _, err := buffered.Write(body[pos:]); err != nil {
						return err
					}
				}
				clear(v.deferredInlineImages)
				v.deferredInlineImages = v.deferredInlineImages[:0]
			}
			bodyBuf.Reset()
		}
		v.writer = buffered
		v.defsWriter = buffered
		v.defsAgg = nil
		v.bodyAgg = nil
		v.spill = nil
		return nil
	}
	v.spill = func() error {
		if bodyBuf.Len()+defsBuf.Len() > svgBodySpillLimit {
			return flushHeaderAndBody(false)
		}
		return nil
	}
	if !v.mergeGlyphPaths && !v.collectClips && r.isDefaultGeometry() && svgShouldPrescanPage(page) {
		v.prescanPageGlyphCounts(page)
	}
	if !r.transparentBackground {
		if err := v.writeSolidPath(geometryRectangle(Box{W: box.W, H: box.H}), color.RGBA{R: 255, G: 255, B: 255, A: 255}, false, nil); err != nil {
			return SVGResources{}, err
		}
	}
	if err := r.WalkPageContext(ctx, page, v); err != nil {
		return SVGResources{}, err
	}
	v.flushPendingPath()
	if v.err != nil {
		return SVGResources{}, v.err
	}
	if err := ctx.Err(); err != nil {
		return SVGResources{}, err
	}
	if err := flushHeaderAndBody(true); err != nil {
		return SVGResources{}, err
	}
	if r.OnPageText != nil {
		text := &PageText{Runs: v.text.Runs}
		v.text = PageText{}
		r.OnPageText(page, text)
	}
	if cfg.onPageLinks != nil {
		if links, lErr := r.sourceLinks(v.actionSources, "CLICK"); lErr == nil {
			cfg.onPageLinks(links)
		}
		v.actionSources = v.actionSources[:0]
	}
	tail := `</g></svg>`
	if cfg.omitImageOrientationStyle {
		tail = `</svg>`
	}
	if _, err := buffered.WriteString(tail); err != nil {
		return SVGResources{}, err
	}
	if err := buffered.Flush(); err != nil {
		return SVGResources{}, err
	}
	images := v.images
	v.images = nil
	return SVGResources{Images: images, TrustedSVG: true}, ctx.Err()
}

// svgImageResources 获取派生渲染器共享的图片编码缓存，纳入统一图像内存水位
// 返回: *renderCache 图片编码缓存
func (r *Renderer) svgImageResources() *renderCache[svgImageResourceKey, SVGImage] {
	cache := sharedBackendCache[svgImageResourceKey, SVGImage](r, svgResourceCacheKey{}, 64<<20)
	if budget := r.imageBudget(); budget != nil {
		cache.attachBudget(budget)
	}
	return cache
}

// svgImageIndex 获取派生渲染器共享的SVG图像资源名轻量索引缓存
// 返回: *renderCache 轻量图像资源名索引缓存
func (r *Renderer) svgImageIndex() *renderCache[svgImageIndexKey, svgImageIndexEntry] {
	return sharedBackendCache[svgImageIndexKey, svgImageIndexEntry](r, svgImageIndexCacheKey{}, 4<<20)
}

// svgTemplateFragments 获取派生渲染器共享的模板页SVG片段缓存
// 返回: *renderCache 模板页SVG片段缓存
func (r *Renderer) svgTemplateFragments() *renderCache[svgTemplateKey, *svgTemplateFragment] {
	return sharedBackendCache[svgTemplateKey, *svgTemplateFragment](r, svgTemplateCacheKey{}, 32<<20)
}

// svgStampFragments 获取派生渲染器共享的签章SVG片段缓存
// 返回: *renderCache 签章SVG片段缓存
func (r *Renderer) svgStampFragments() *renderCache[svgStampKey, *svgStampFragment] {
	return sharedBackendCache[svgStampKey, *svgStampFragment](r, svgStampCacheKey{}, 16<<20)
}

// MoveTo 开始子路径
// 入参: x 横坐标, y 纵坐标
func (p *svgGlyphOutlineBuilder) MoveTo(x, y float64) {
	p.path = append(p.path, GeometrySegment{Verb: GeometryMove, End: Point{X: x, Y: -y}})
}

// LineTo 添加直线
// 入参: x 横坐标, y 纵坐标
func (p *svgGlyphOutlineBuilder) LineTo(x, y float64) {
	p.path = append(p.path, GeometrySegment{Verb: GeometryLine, End: Point{X: x, Y: -y}})
}

// QuadTo 添加二次贝塞尔曲线
// 入参: cx 控制点横坐标, cy 控制点纵坐标, x 终点横坐标, y 终点纵坐标
func (p *svgGlyphOutlineBuilder) QuadTo(cx, cy, x, y float64) {
	p.path = append(p.path, GeometrySegment{Verb: GeometryQuad, Control1: Point{X: cx, Y: -cy}, End: Point{X: x, Y: -y}})
}

// CubeTo 添加三次贝塞尔曲线
// 入参: ax 第一控制点横坐标, ay 第一控制点纵坐标, bx 第二控制点横坐标, by 第二控制点纵坐标, x 终点横坐标, y 终点纵坐标
func (p *svgGlyphOutlineBuilder) CubeTo(ax, ay, bx, by, x, y float64) {
	p.path = append(p.path, GeometrySegment{Verb: GeometryCubic, Control1: Point{X: ax, Y: -ay}, Control2: Point{X: bx, Y: -by}, End: Point{X: x, Y: -y}})
}

// Close 闭合当前子路径
func (p *svgGlyphOutlineBuilder) Close() {
	p.path = append(p.path, GeometrySegment{Verb: GeometryClose})
}

// clearOnPathCaseChange 标记模板SVG片段缓存受包路径大小写兼容模式影响
func (svgTemplateCacheKey) clearOnPathCaseChange() {}

// clearOnPathCaseChange 标记SVG图像资源名轻量索引受包路径大小写兼容模式影响
func (svgImageIndexCacheKey) clearOnPathCaseChange() {}

// clearOnPathCaseChange 标记签章SVG片段缓存受包路径大小写兼容模式影响
func (svgStampCacheKey) clearOnPathCaseChange() {}

// normalize 规范化路径合并参数并保证同模式缓存键唯一
// 返回: SVGPathMergeOptions 归一化后的合并选项
func (o SVGPathMergeOptions) normalize() SVGPathMergeOptions {
	switch o.Mode {
	case SVGPathMergeOff, SVGPathMergeFull:
		return SVGPathMergeOptions{Mode: o.Mode}
	default:
		out := SVGPathMergeOptions{
			Mode:      SVGPathMergeAuto,
			MaxExtent: o.MaxExtent,
			MaxOps:    o.MaxOps,
			MaxBytes:  o.MaxBytes,
		}
		if !finite(out.MaxExtent) || out.MaxExtent <= 0 {
			out.MaxExtent = 16
		}
		if out.MaxOps <= 0 {
			out.MaxOps = 160
		}
		if out.MaxBytes <= 0 {
			out.MaxBytes = 2048
		}
		return out
	}
}

// RenderSVG 使用默认后端输出SVG，按模式保留资源、路径合并与对象分组
// 入参: ctx 取消上下文, r 渲染器, page 页面内容, writer 输出流, mode 资源模式
// 返回: SVGResources 外部资源, error 错误信息
func (DefaultBackend) RenderSVG(ctx context.Context, r *Renderer, page *PageContent, writer io.Writer, mode SVGMode) (SVGResources, error) {
	if r == nil {
		return SVGResources{}, fmt.Errorf("renderer is nil")
	}
	if writer == nil {
		return SVGResources{}, fmt.Errorf("missing output writer")
	}
	if page == nil {
		return SVGResources{}, fmt.Errorf("page is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SVGResources{}, err
	}
	switch mode {
	case SVGEmbedded:
		return r.renderSVGPage(ctx, page, writer, false, false)
	case SVGExternalFonts:
		return r.renderSVGPage(ctx, page, writer, false, false)
	case SVGExternalResources:
		return r.renderSVGPage(ctx, page, writer, true, false)
	case SVGObjects:
		return r.renderSVGPage(ctx, page, writer, true, true)
	default:
		return SVGResources{}, fmt.Errorf("unsupported SVG mode %d", mode)
	}
}

// initObjectIndex 构建页面顶层可编辑对象的精确指针与导出切片匹配索引
// 入参: page 页面内容
func (v *svgPageVisitor) initObjectIndex(page *PageContent) {
	if v.objects == nil {
		v.objects = make(map[*GraphicObject]string)
	} else {
		clear(v.objects)
	}
	v.exportObjects = v.exportObjects[:0]
	v.exportCursor = 0
	skipPageLayers := v.renderer.printing && (v.renderer.printContents == "annotations" || v.renderer.printContents == "forms")
	for order := range 3 {
		for i := range page.Content.Layer {
			layer := &page.Content.Layer[i]
			if layerOrder(layer.Type) != order {
				continue
			}
			if len(layer.Objects) != 0 {
				for j := range layer.Objects {
					object := &layer.Objects[j]
					v.objects[object] = editorObjectID(*object)
				}
				continue
			}
			if skipPageLayers {
				continue
			}
			appendExport := func(object GraphicObject) {
				if id := editorObjectID(object); id != "" {
					v.exportObjects = append(v.exportObjects, svgExportObject{object: object, id: id})
				}
			}
			for j := range layer.TextObject {
				appendExport(GraphicObject{Type: "TextObject", TextObject: &layer.TextObject[j]})
			}
			for j := range layer.PathObject {
				appendExport(GraphicObject{Type: "PathObject", PathObject: &layer.PathObject[j]})
			}
			for j := range layer.ImageObject {
				appendExport(GraphicObject{Type: "ImageObject", ImageObject: &layer.ImageObject[j]})
			}
			for j := range layer.CompositeObject {
				appendExport(GraphicObject{Type: "CompositeObject", CompositeObject: &layer.CompositeObject[j]})
			}
			for j := range layer.PageBlock {
				yieldPageBlockPtrs(&layer.PageBlock[j], nil, func(object *GraphicObject) bool {
					appendExport(*object)
					return true
				})
			}
		}
	}
}

// defsOut 返回写出SVG定义的输出流，默认复用主输出流
// 返回: io.Writer 定义输出流
func (v *svgPageVisitor) defsOut() io.Writer {
	if v.defsWriter != nil {
		return v.defsWriter
	}
	return v.writer
}

// writeDefElement 将单个SVG定义元素写入聚合顶部defs缓冲或直写带defs包装的输出流
// 入参: item 定义元素标签字节
// 返回: error 写入错误
func (v *svgPageVisitor) writeDefElement(item []byte) error {
	if v.defsAgg != nil {
		_, v.err = v.defsAgg.Write(item)
		if v.err == nil && v.spill != nil {
			v.err = v.spill()
		}
		return v.err
	}
	dst := v.defsOut()
	if dst == v.writer {
		v.flushPendingPath()
		if v.err != nil {
			return v.err
		}
	}
	if _, v.err = io.WriteString(dst, `<defs>`); v.err != nil {
		return v.err
	}
	if _, v.err = dst.Write(item); v.err != nil {
		return v.err
	}
	_, v.err = io.WriteString(dst, `</defs>`)
	return v.err
}

// checkSpill 在聚合模式下检查缓冲区尺寸并在超限时切换为流式直写
func (v *svgPageVisitor) checkSpill() {
	if v.err == nil && v.spill != nil {
		v.err = v.spill()
	}
}

// nextGlyphDefID 按最短Base62编码生成页内唯一字形定义标识
// 返回: string 唯一字形定义标识
func (v *svgPageVisitor) nextGlyphDefID() string {
	if v.glyphDefSeq == nil {
		seq := 0
		v.glyphDefSeq = &seq
	}
	idx := *v.glyphDefSeq
	*v.glyphDefSeq = idx + 1
	var buf [64]byte
	out := append(buf[:0], v.escapedIDPrefix...)
	out = append(out, 'g')
	out = appendSVGBase62(out, idx)
	return string(out)
}

// nextDefID 生成带转义作用域前缀与共享递增序号的唯一SVG定义标识
// 入参: prefix 类型前缀字母
// 返回: string 唯一定义标识
func (v *svgPageVisitor) nextDefID(prefix byte) string {
	if v.defSeq == nil {
		seq := 0
		v.defSeq = &seq
	}
	*v.defSeq++
	var buf [64]byte
	out := append(buf[:0], v.escapedIDPrefix...)
	out = append(out, prefix)
	out = strconv.AppendInt(out, int64(*v.defSeq), 10)
	return string(out)
}

// BeginObject 标记页面直接对象及复合图元成员分组
// 入参: object 图形对象
// 返回: bool 是否写入分组或抑制占位
func (v *svgPageVisitor) BeginObject(object *GraphicObject) bool {
	if v.err != nil || v.suppressObjects > 0 {
		return false
	}
	id := ""
	attribute := "data-ofd-object"
	if len(v.objectStack) == 0 {
		if v.hasObjects {
			id = v.objects[object]
		}
		if id == "" && v.exportCursor < len(v.exportObjects) && sameSVGExportObject(object, &v.exportObjects[v.exportCursor].object) {
			id = v.exportObjects[v.exportCursor].id
			v.exportCursor++
		}
	}
	if id == "" {
		if len(v.objectStack) == 0 {
			if v.hasObjects && object != nil && object.Type == "CompositeObject" {
				v.suppressObjects++
				v.objectStack = append(v.objectStack, svgObjectGroup{silent: true})
				return true
			}
			return false
		}
		parent := &v.objectStack[len(v.objectStack)-1]
		if parent.template {
			id = parent.path + "/" + strconv.Itoa(parent.next)
			parent.next++
		} else {
			if !parent.composite {
				return false
			}
			id = parent.path + "/" + strconv.Itoa(parent.next)
			parent.next++
			attribute = "data-ofd-child"
		}
	}
	v.flushPendingPath()
	if v.err != nil {
		return false
	}
	buf := append(v.scratch[:0], `<g `...)
	buf = append(buf, attribute...)
	buf = append(buf, `="`...)
	buf = append(buf, html.EscapeString(id)...)
	buf = append(buf, `">`...)
	v.scratch = buf
	if _, v.err = v.writer.Write(buf); v.err != nil {
		return false
	}
	v.objectStack = append(v.objectStack, svgObjectGroup{path: id, composite: object.Type == "CompositeObject"})
	return true
}

// BeginAnnotation 标记注解外观分组
// 入参: id 注解标识
// 返回: bool 是否写入分组
func (v *svgPageVisitor) BeginAnnotation(id string) bool {
	if !v.hasObjects || v.suppressObjects > 0 || v.err != nil {
		return false
	}
	v.flushPendingPath()
	if v.err != nil {
		return false
	}
	buf := append(v.scratch[:0], `<g data-ofd-object="annotation:`...)
	buf = append(buf, html.EscapeString(id)...)
	buf = append(buf, `">`...)
	v.scratch = buf
	if _, v.err = v.writer.Write(buf); v.err != nil {
		return false
	}
	v.objectStack = append(v.objectStack, svgObjectGroup{path: "annotation:" + id, composite: true})
	return true
}

// EndObject 结束当前对象或注解分组
func (v *svgPageVisitor) EndObject() {
	if len(v.objectStack) == 0 {
		return
	}
	top := v.objectStack[len(v.objectStack)-1]
	v.objectStack = v.objectStack[:len(v.objectStack)-1]
	if top.silent {
		v.endSuppressObjects()
		return
	}
	v.flushPendingPath()
	if v.err == nil {
		_, v.err = io.WriteString(v.writer, `</g>`)
	}
}

// SkipObjects 为不可见复合图元成员保留稳定子序号
// 入参: count 跳过成员数量
func (v *svgPageVisitor) SkipObjects(count int) {
	if len(v.objectStack) > 0 && !v.objectStack[len(v.objectStack)-1].silent {
		v.objectStack[len(v.objectStack)-1].next += count
	}
}

// beginSuppressObjects 递增对象分组抑制深度
func (v *svgPageVisitor) beginSuppressObjects() {
	v.suppressObjects++
}

// endSuppressObjects 递减对象分组抑制深度
func (v *svgPageVisitor) endSuppressObjects() {
	if v.suppressObjects > 0 {
		v.suppressObjects--
	}
}

// beginTemplateObjects 为页面首次引用的模板页开启可编辑顶层对象分组
// 入参: id 模板标识
// 返回: bool 是否开启模板对象分组
func (v *svgPageVisitor) beginTemplateObjects(id string) bool {
	if !v.hasObjects || v.suppressObjects > 0 || v.err != nil || id == "" {
		return false
	}
	key := editorResourceID(id)
	if key == "" {
		key = id
	}
	if v.seenTemplates[key] {
		return false
	}
	if v.seenTemplates == nil {
		v.seenTemplates = make(map[string]bool)
	}
	v.seenTemplates[key] = true
	v.objectStack = append(v.objectStack, svgObjectGroup{path: "template:" + url.QueryEscape(id), template: true})
	return true
}

// endTemplateObjects 结束当前模板页的可编辑顶层对象分组
func (v *svgPageVisitor) endTemplateObjects() {
	if len(v.objectStack) > 0 && v.objectStack[len(v.objectStack)-1].template {
		v.objectStack = v.objectStack[:len(v.objectStack)-1]
	}
}

// BeginTransparencyGroup 开启SVG标准透明组隔离
// 入参: alpha 透明组不透明度
// 返回: bool 是否成功开启
func (v *svgPageVisitor) BeginTransparencyGroup(alpha uint8) bool {
	if v.err != nil {
		return false
	}
	v.flushPendingPath()
	if v.err != nil {
		return false
	}
	opacity := math.Round(float64(alpha)/255*10000) / 10000
	buf := append(v.scratch[:0], `<g opacity="`...)
	buf = appendOFDNumber(buf, opacity)
	buf = append(buf, `">`...)
	v.scratch = buf
	_, v.err = v.writer.Write(buf)
	return v.err == nil
}

// EndTransparencyGroup 结束SVG透明组隔离
func (v *svgPageVisitor) EndTransparencyGroup() {
	v.flushPendingPath()
	if v.err == nil {
		_, v.err = io.WriteString(v.writer, `</g>`)
	}
}

// renderTemplatePage 按模板页、精度与合并模式缓存并复用模板SVG片段及关联文本片段
// 入参: template 模板页内容, offsetX 水平偏移, offsetY 垂直偏移, pageOrigin 页面原点变换
// 返回: bool 是否已由缓存处理, error 渲染或写入错误
func (v *svgPageVisitor) renderTemplatePage(template *PageContent, offsetX, offsetY float64, pageOrigin *Matrix) (bool, error) {
	if v.renderer == nil || v.hasObjects || template == nil || v.renderer.stampBgPending {
		return false, nil
	}
	key := svgTemplateKey{
		template:        template,
		width:           v.width,
		height:          v.height,
		offsetX:         offsetX,
		offsetY:         offsetY,
		dpi:             v.renderer.dpi,
		precision:       v.precision,
		pathMerge:       v.pathMerge,
		mergeGlyphPaths: v.mergeGlyphPaths,
		imageURLPrefix:  v.imageURLPrefix,
		printing:        v.renderer.printing,
		printContents:   v.renderer.printContents,
		externalImages:  v.externalImages,
		compression:     v.renderer.compression,
		pngLevel:        pngCompressionLevel(v.ctx),
		compat:          v.renderer.compatibility.Normalize(),
		renderingStamp:  v.renderer.renderingStamp,
	}
	frag, err := v.renderer.svgTemplateFragments().load(v.ctx, key, func() (*svgTemplateFragment, int, error) {
		buf := acquireSVGBytesBuf()
		defer releaseSVGBytesBuf(buf)
		defsBuf := acquireSVGBytesBuf()
		defer releaseSVGBytesBuf(defsBuf)
		fragPrefix := "t" + strconv.FormatUint(svgFragPrefixSeq.Add(1), 36) + "_"
		tplSeq := 0
		tplGlyphSeq := 0
		sub := acquireSVGVisitor()
		defer releaseSVGVisitor(sub)
		sub.ctx = v.ctx
		sub.renderer = v.renderer
		sub.geometry = v.geometry
		sub.writer = buf
		sub.defsWriter = defsBuf
		sub.defsAgg = defsBuf
		sub.width = v.width
		sub.height = v.height
		if sub.seen == nil {
			sub.seen = make(map[string]bool)
		}
		if sub.transparentEdges == nil {
			sub.transparentEdges = make(map[image.Image]transparentEdgeResult)
		}
		sub.collectClips = true
		sub.collectText = !v.renderer.renderingStamp
		sub.collectLinks = !v.renderer.renderingStamp
		sub.ignoreKnownResources = true
		sub.defSeq = &tplSeq
		sub.glyphDefSeq = &tplGlyphSeq
		sub.idPrefix = fragPrefix
		sub.escapedIDPrefix = fragPrefix
		sub.pathMerge = v.pathMerge
		sub.mergeGlyphPaths = v.mergeGlyphPaths
		sub.imageURLPrefix = v.imageURLPrefix
		sub.escapedImageURLPrefix = v.escapedImageURLPrefix
		sub.precision = v.precision
		sub.suppressObjects = 1
		sub.patternPage = v.patternPage
		sub.externalImages = v.externalImages
		if v.externalImages && sub.imageNames == nil {
			sub.imageNames = make(map[svgImageKey]string)
		}
		unbind := v.renderer.bindPageResources(template)
		defer unbind()
		if !sub.mergeGlyphPaths && svgShouldPrescanPage(template) {
			sub.prescanPageGlyphCounts(template)
		}
		for order := range 3 {
			if err := v.renderer.walkLayers(template.Content.Layer, order, pageOrigin, sub); err != nil {
				return nil, 0, err
			}
		}
		sub.flushPendingPath()
		if sub.err != nil {
			return nil, 0, sub.err
		}
		var prefixes []string
		if defsBuf.Len() > 0 {
			prefixes = make([]string, 0, 1+len(sub.nestedDefPrefixes))
			prefixes = append(prefixes, fragPrefix)
			prefixes = append(prefixes, sub.nestedDefPrefixes...)
		}
		built := &svgTemplateFragment{
			markup:        bytes.Clone(buf.Bytes()),
			rawDefs:       bytes.Clone(defsBuf.Bytes()),
			idPrefix:      fragPrefix,
			defPrefixes:   prefixes,
			images:        slices.Clone(sub.images),
			clipDefs:      slices.Clone(sub.clipDefs),
			glyphDefs:     slices.Clone(sub.glyphFragDefs),
			textRuns:      cloneTextRuns(sub.text.Runs),
			actionSources: slices.Clone(sub.actionSources),
		}
		cost := len(built.markup) + len(built.rawDefs) + len(built.clipDefs)*128 + len(built.glyphDefs)*160 + len(built.actionSources)*128 + 256
		for _, gd := range built.glyphDefs {
			cost += len(gd.d)
		}
		for _, img := range built.images {
			cost += len(img.Data) + 64
		}
		for _, run := range built.textRuns {
			cost += len(run.Text) + len(run.Boxes)*32 + len(run.Spans)*64 + 64
		}
		return built, cost, nil
	})
	if err != nil {
		return true, err
	}
	if frag == nil {
		return false, nil
	}
	return true, v.appendTemplateFragment(frag)
}

// appendTemplateFragment 将缓存的模板SVG片段及图片、裁剪定义、命名空间化局部定义与本地TextRun合并到当前输出流
// 入参: frag 模板片段
// 返回: error 写入错误
func (v *svgPageVisitor) appendTemplateFragment(frag *svgTemplateFragment) error {
	if v.err != nil {
		return v.err
	}
	v.flushPendingPath()
	if v.err != nil {
		return v.err
	}
	needRemap := !v.collectClips && (len(frag.clipDefs) > 0 || len(frag.glyphDefs) > 0)
	if needRemap && v.tplIDMap == nil {
		v.tplIDMap = make(map[string]string, len(frag.clipDefs)+len(frag.glyphDefs))
	}
	for _, def := range frag.clipDefs {
		if v.collectClips {
			clipID := def.id
			if v.seen[clipID] {
				continue
			}
			v.seen[clipID] = true
			v.clipDefs = append(v.clipDefs, svgClipDef{id: clipID, path: def.path, evenOdd: def.evenOdd})
			continue
		}
		if _, mapped := v.tplIDMap[def.id]; mapped {
			continue
		}
		shortID := v.nextDefID('c')
		v.tplIDMap[def.id] = shortID
		v.seen[shortID] = true
		dbuf := append(v.defBuf[:0], `<clipPath id="`...)
		dbuf = append(dbuf, shortID...)
		if def.evenOdd {
			dbuf = append(dbuf, `"><path clip-rule="evenodd" d="`...)
		} else {
			dbuf = append(dbuf, `"><path d="`...)
		}
		dbuf = append(dbuf, def.path...)
		dbuf = append(dbuf, `"/></clipPath>`...)
		v.defBuf = dbuf
		if err := v.writeDefElement(dbuf); err != nil {
			return err
		}
	}
	for _, def := range frag.glyphDefs {
		if v.collectClips {
			glyphID := def.id
			if v.seen[glyphID] {
				continue
			}
			v.seen[glyphID] = true
			if v.glyphFragSeen == nil {
				v.glyphFragSeen = make(map[string]string)
			}
			v.glyphFragSeen[glyphID] = def.d
			v.glyphFragDefs = append(v.glyphFragDefs, svgGlyphFragmentDef{id: glyphID, d: def.d})
			continue
		}
		if _, mapped := v.tplIDMap[def.id]; mapped {
			continue
		}
		shortID := v.nextGlyphDefID()
		v.tplIDMap[def.id] = shortID
		v.seen[shortID] = true
		dbuf := append(v.defBuf[:0], `<path id="`...)
		dbuf = append(dbuf, shortID...)
		dbuf = append(dbuf, `" d="`...)
		dbuf = append(dbuf, def.d...)
		dbuf = append(dbuf, `"/>`...)
		v.defBuf = dbuf
		if err := v.writeDefElement(dbuf); err != nil {
			return err
		}
	}
	if len(frag.rawDefs) > 0 {
		rawKey := "rawdef:" + frag.idPrefix
		if !v.seen[rawKey] {
			v.seen[rawKey] = true
			v.hasSVGDefs = true
			if needRemap {
				var remapped bytes.Buffer
				remapped.Grow(len(frag.rawDefs) + 32)
				if err := writeRemappedSVGFragment(&remapped, &v.scratch, &v.scopeScratch, frag.rawDefs, v.tplIDMap, v.idPrefix, v.escapedIDPrefix, frag.defPrefixes); err != nil {
					v.err = err
					return err
				}
				if err := v.writeDefElement(remapped.Bytes()); err != nil {
					return err
				}
			} else if !v.collectClips && v.escapedIDPrefix != "" && len(frag.defPrefixes) > 0 {
				var scoped bytes.Buffer
				scoped.Grow(len(frag.rawDefs) + 64)
				if err := writeScopedSVGFragment(&scoped, &v.scratch, frag.rawDefs, "", v.escapedIDPrefix, false, false, frag.defPrefixes); err != nil {
					v.err = err
					return err
				}
				if err := v.writeDefElement(scoped.Bytes()); err != nil {
					return err
				}
			} else {
				if v.collectClips {
					v.nestedDefPrefixes = append(v.nestedDefPrefixes, frag.defPrefixes...)
				}
				if err := v.writeDefElement(frag.rawDefs); err != nil {
					return err
				}
			}
		}
	}
	if v.externalImages {
		for _, img := range frag.images {
			if v.seen[img.Name] {
				continue
			}
			v.seen[img.Name] = true
			if v.isKnownResource(img.Name) {
				img.Data = nil
			} else if !v.readOnlyResources {
				img.Data = bytes.Clone(img.Data)
			}
			v.images = append(v.images, img)
		}
	}
	if !v.pattern && (v.collectText || (v.renderer != nil && v.renderer.OnPageText != nil)) && len(frag.textRuns) > 0 {
		v.text.Runs = append(v.text.Runs, cloneTextRuns(frag.textRuns)...)
	}
	if !v.pattern && v.collectLinks && len(frag.actionSources) > 0 {
		v.actionSources = append(v.actionSources, frag.actionSources...)
	}
	if len(frag.markup) != 0 {
		if needRemap {
			if err := writeRemappedSVGFragment(v.writer, &v.scratch, &v.scopeScratch, frag.markup, v.tplIDMap, v.idPrefix, v.escapedIDPrefix, frag.defPrefixes); err != nil {
				v.err = err
				return err
			}
		} else if !v.collectClips && (v.idPrefix != "" || v.escapedIDPrefix != "") && len(frag.defPrefixes) > 0 {
			if err := writeScopedSVGFragment(v.writer, &v.scratch, frag.markup, v.idPrefix, v.escapedIDPrefix, false, false, frag.defPrefixes); err != nil {
				v.err = err
				return err
			}
		} else {
			if _, err := v.writer.Write(frag.markup); err != nil {
				v.err = err
				return err
			}
		}
		v.checkSpill()
	}
	return v.err
}

// observeCompositeAction 在单遍遍历中同步记录复合图元自身的点击动作来源
// 入参: object 复合图元对象, state 继承状态
func (v *svgPageVisitor) observeCompositeAction(object *CompositeObject, state RenderState) {
	if v.err != nil || v.pattern || !v.collectLinks || object == nil || len(object.Actions) == 0 {
		return
	}
	goObj := GraphicObject{Type: "CompositeObject", CompositeObject: object}
	v.actionSources = appendWalkActionSource(v.actionSources, &goObj, state)
}

// DrawObject 将单个叶子图形对象渲染为SVG元素
// 入参: object 图形对象, state 继承状态
// 返回: error 渲染或写入错误
func (v *svgPageVisitor) DrawObject(object *GraphicObject, state RenderState) error {
	if v.err != nil {
		return v.err
	}
	if !v.pattern && v.collectLinks {
		v.actionSources = appendWalkActionSource(v.actionSources, object, state)
	}
	if state.Hidden {
		return nil
	}
	switch object.Type {
	case "PathObject":
		return v.drawPathObject(*object.PathObject, state)
	case "TextObject":
		return v.drawTextObject(*object.TextObject, state)
	case "ImageObject":
		return v.drawImageObject(*object.ImageObject, state)
	default:
		return fmt.Errorf("unsupported graphic object %q", object.Type)
	}
}

// DrawStamp 将签章外观渲染为SVG矢量或图像元素，跨页复用有界共享签章片段缓存
// 入参: stamp 签章定义
// 返回: error 渲染或写入错误
func (v *svgPageVisitor) DrawStamp(stamp Stamp) error {
	if v.err != nil || len(stamp.Data) == 0 {
		return v.err
	}
	if err := v.ctx.Err(); err != nil {
		return err
	}
	multiply := v.renderer != nil && v.renderer.compatibility.multiplyStampBlend()
	alpha := uint8(255)
	if v.renderer != nil {
		alpha = v.renderer.compatibility.stampAlphaByte()
	}
	grouped := false
	if v.hasObjects && v.suppressObjects == 0 && stamp.ID != "" && stamp.SignatureID != "" {
		v.flushPendingPath()
		if v.err != nil {
			return v.err
		}
		id := stamp.ObjectID()
		sbuf := append(v.scratch[:0], `<g data-ofd-object="`...)
		sbuf = append(sbuf, html.EscapeString(id)...)
		sbuf = append(sbuf, '"')
		if multiply {
			sbuf = append(sbuf, ` style="mix-blend-mode:multiply"`...)
			if alpha < 255 {
				sbuf = append(sbuf, ` opacity="`...)
				sbuf = appendOFDNumber(sbuf, float64(alpha)/255.0)
				sbuf = append(sbuf, '"')
			}
		}
		sbuf = append(sbuf, '>')
		v.scratch = sbuf
		if _, v.err = v.writer.Write(sbuf); v.err != nil {
			return v.err
		}
		v.objectStack = append(v.objectStack, svgObjectGroup{path: id})
		v.beginSuppressObjects()
		grouped = true
		defer func() {
			v.endSuppressObjects()
			v.EndObject()
		}()
	}
	if !rasterPositive(stamp.Box.W) || !rasterPositive(stamp.Box.H) || (stamp.Clip != nil && (!rasterPositive(stamp.Clip.W) || !rasterPositive(stamp.Clip.H))) {
		return nil
	}
	if !grouped && multiply {
		v.flushPendingPath()
		if v.err != nil {
			return v.err
		}
		sbuf := append(v.scratch[:0], `<g style="mix-blend-mode:multiply"`...)
		if alpha < 255 {
			sbuf = append(sbuf, ` opacity="`...)
			sbuf = appendOFDNumber(sbuf, float64(alpha)/255.0)
			sbuf = append(sbuf, '"')
		}
		sbuf = append(sbuf, '>')
		v.scratch = sbuf
		if _, v.err = v.writer.Write(sbuf); v.err != nil {
			return v.err
		}
		defer func() {
			v.flushPendingPath()
			if v.err == nil {
				_, v.err = io.WriteString(v.writer, `</g>`)
			}
		}()
	}
	if v.renderer != nil && v.renderer.backendState.usesDefaultStamp() {
		dh1, dh2 := svgHash128Bytes(stamp.Data)
		key := svgStampKey{
			dataHash:        [2]uint64{dh1, dh2},
			dataLen:         len(stamp.Data),
			kind:            stamp.Type,
			width:           stamp.Box.W,
			height:          stamp.Box.H,
			clipped:         stamp.Clip != nil,
			dpi:             v.renderer.dpi,
			precision:       v.precision,
			pathMerge:       v.pathMerge,
			mergeGlyphPaths: v.mergeGlyphPaths,
			imageURLPrefix:  v.imageURLPrefix,
			printing:        v.renderer.printing,
			printContents:   v.renderer.printContents,
			annotations:     v.renderer.renderAnnotations,
			externalImages:  v.externalImages,
			compression:     v.renderer.compression,
			pngLevel:        pngCompressionLevel(v.ctx),
			compat:          v.renderer.compatibility.Normalize(),
		}
		if stamp.Clip != nil {
			key.clip = *stamp.Clip
		}
		if !v.stampStack[key] {
			frag, err := v.renderer.svgStampFragments().load(v.ctx, key, func() (*svgStampFragment, int, error) {
				buf := acquireSVGBytesBuf()
				defer releaseSVGBytesBuf(buf)
				defsBuf := acquireSVGBytesBuf()
				defer releaseSVGBytesBuf(defsBuf)
				fragPrefix := "k" + strconv.FormatUint(svgFragPrefixSeq.Add(1), 36) + "_"
				subSeq := 0
				subGlyphSeq := 0
				sub := acquireSVGVisitor()
				defer releaseSVGVisitor(sub)
				sub.ctx = v.ctx
				sub.renderer = v.renderer
				sub.geometry = v.geometry
				sub.writer = buf
				sub.defsWriter = defsBuf
				sub.defsAgg = defsBuf
				sub.width = stamp.Box.W
				sub.height = stamp.Box.H
				if sub.seen == nil {
					sub.seen = make(map[string]bool)
				}
				if sub.transparentEdges == nil {
					sub.transparentEdges = make(map[image.Image]transparentEdgeResult)
				}
				sub.collectClips = true
				sub.ignoreKnownResources = true
				sub.defSeq = &subSeq
				sub.glyphDefSeq = &subGlyphSeq
				sub.idPrefix = fragPrefix
				sub.escapedIDPrefix = fragPrefix
				sub.pathMerge = v.pathMerge
				sub.mergeGlyphPaths = v.mergeGlyphPaths
				sub.imageURLPrefix = v.imageURLPrefix
				sub.escapedImageURLPrefix = v.escapedImageURLPrefix
				sub.precision = v.precision
				sub.suppressObjects = 1
				sub.externalImages = v.externalImages
				if v.externalImages && sub.imageNames == nil {
					sub.imageNames = make(map[svgImageKey]string)
				}
				nextStack := make(map[svgStampKey]bool, len(v.stampStack)+1)
				for k, val := range v.stampStack {
					nextStack[k] = val
				}
				nextStack[key] = true
				sub.stampStack = nextStack
				localStamp := stamp
				localStamp.Box.X, localStamp.Box.Y = 0, 0
				if err := sub.renderStampDirect(localStamp, true); err != nil {
					return nil, 0, err
				}
				sub.flushPendingPath()
				if sub.err != nil {
					return nil, 0, sub.err
				}
				var prefixes []string
				if defsBuf.Len() > 0 {
					prefixes = make([]string, 0, 1+len(sub.nestedDefPrefixes))
					prefixes = append(prefixes, fragPrefix)
					prefixes = append(prefixes, sub.nestedDefPrefixes...)
				}
				built := &svgStampFragment{
					markup:      bytes.Clone(buf.Bytes()),
					rawDefs:     bytes.Clone(defsBuf.Bytes()),
					idPrefix:    fragPrefix,
					defPrefixes: prefixes,
					images:      slices.Clone(sub.images),
					clipDefs:    slices.Clone(sub.clipDefs),
					glyphDefs:   slices.Clone(sub.glyphFragDefs),
				}
				cost := len(built.markup) + len(built.rawDefs) + len(built.clipDefs)*128 + len(built.glyphDefs)*160 + 256
				for _, gd := range built.glyphDefs {
					cost += len(gd.d)
				}
				for _, img := range built.images {
					cost += len(img.Data) + 64
				}
				return built, cost, nil
			})
			if err != nil {
				return err
			}
			if frag != nil {
				return v.appendStampFragment(frag, stamp.Box.X, stamp.Box.Y)
			}
		}
	}
	return v.renderStampDirect(stamp, grouped)
}

// appendStampFragment 将缓存的签章SVG片段及关联图片、裁剪定义与命名空间化局部定义按放置偏移写入当前输出流
// 入参: frag 签章片段, x 横向放置偏移, y 纵向放置偏移
// 返回: error 写入错误
func (v *svgPageVisitor) appendStampFragment(frag *svgStampFragment, x, y float64) error {
	if v.err != nil {
		return v.err
	}
	v.flushPendingPath()
	if v.err != nil {
		return v.err
	}
	for _, def := range frag.clipDefs {
		clipID := def.id
		if !v.collectClips && v.escapedIDPrefix != "" {
			clipID = v.escapedIDPrefix + clipID
		}
		if v.seen[clipID] {
			continue
		}
		v.seen[clipID] = true
		if v.collectClips {
			v.clipDefs = append(v.clipDefs, svgClipDef{id: clipID, path: def.path, evenOdd: def.evenOdd})
		} else {
			dbuf := append(v.defBuf[:0], `<clipPath id="`...)
			dbuf = append(dbuf, clipID...)
			if def.evenOdd {
				dbuf = append(dbuf, `"><path clip-rule="evenodd" d="`...)
			} else {
				dbuf = append(dbuf, `"><path d="`...)
			}
			dbuf = append(dbuf, def.path...)
			dbuf = append(dbuf, `"/></clipPath>`...)
			v.defBuf = dbuf
			if err := v.writeDefElement(dbuf); err != nil {
				return err
			}
		}
	}
	for _, def := range frag.glyphDefs {
		glyphID := def.id
		if !v.collectClips && v.escapedIDPrefix != "" {
			glyphID = v.escapedIDPrefix + glyphID
		}
		if v.seen[glyphID] {
			continue
		}
		v.seen[glyphID] = true
		if v.collectClips {
			if v.glyphFragSeen == nil {
				v.glyphFragSeen = make(map[string]string)
			}
			v.glyphFragSeen[glyphID] = def.d
			v.glyphFragDefs = append(v.glyphFragDefs, svgGlyphFragmentDef{id: glyphID, d: def.d})
		} else {
			dbuf := append(v.defBuf[:0], `<path id="`...)
			dbuf = append(dbuf, glyphID...)
			dbuf = append(dbuf, `" d="`...)
			dbuf = append(dbuf, def.d...)
			dbuf = append(dbuf, `"/>`...)
			v.defBuf = dbuf
			if err := v.writeDefElement(dbuf); err != nil {
				return err
			}
		}
	}
	if len(frag.rawDefs) > 0 {
		rawKey := "rawdef:" + frag.idPrefix
		if !v.seen[rawKey] {
			v.seen[rawKey] = true
			v.hasSVGDefs = true
			rawDefs := frag.rawDefs
			if !v.collectClips && v.escapedIDPrefix != "" {
				for _, fp := range frag.defPrefixes {
					rawDefs = svgScopePrefixIDs(rawDefs, fp, v.escapedIDPrefix)
				}
			} else if v.collectClips {
				v.nestedDefPrefixes = append(v.nestedDefPrefixes, frag.defPrefixes...)
			}
			if err := v.writeDefElement(rawDefs); err != nil {
				return err
			}
		}
	}
	if v.externalImages {
		for _, img := range frag.images {
			if v.seen[img.Name] {
				continue
			}
			v.seen[img.Name] = true
			if v.isKnownResource(img.Name) {
				img.Data = nil
			} else if !v.readOnlyResources {
				img.Data = bytes.Clone(img.Data)
			}
			v.images = append(v.images, img)
		}
	}
	if len(frag.markup) == 0 {
		return nil
	}
	markup := frag.markup
	if !v.collectClips && v.idPrefix != "" && len(frag.clipDefs) > 0 {
		markup = svgScopeClipURLs(markup, v.idPrefix)
	}
	if !v.collectClips && v.idPrefix != "" && len(frag.glyphDefs) > 0 {
		markup = svgScopeGlyphURLs(markup, v.idPrefix)
	}
	if !v.collectClips && v.escapedIDPrefix != "" && len(frag.defPrefixes) > 0 {
		for _, fp := range frag.defPrefixes {
			markup = svgScopePrefixIDs(markup, fp, v.escapedIDPrefix)
		}
	}
	translated := x != 0 || y != 0
	if translated {
		sbuf := append(v.scratch[:0], `<g transform="translate(`...)
		sbuf = appendOFDNumber(sbuf, x)
		sbuf = append(sbuf, ',')
		sbuf = appendOFDNumber(sbuf, y)
		sbuf = append(sbuf, `)">`...)
		v.scratch = sbuf
		if _, v.err = v.writer.Write(sbuf); v.err != nil {
			return v.err
		}
	}
	if _, v.err = v.writer.Write(markup); v.err != nil {
		return v.err
	}
	if translated {
		if _, v.err = io.WriteString(v.writer, `</g>`); v.err != nil {
			return v.err
		}
	}
	v.checkSpill()
	return v.err
}

// renderStampDirect 直接将签章内容渲染为SVG元素，不经过共享片段缓存
// 入参: stamp 签章定义, grouped 外层是否已抑制对象分组
// 返回: error 渲染或写入错误
func (v *svgPageVisitor) renderStampDirect(stamp Stamp, grouped bool) error {
	if stamp.Type == "ofd" {
		var opts []ReaderOption
		if runtime := v.renderer.runtime(); runtime != nil {
			opts = append(opts, WithRuntime(runtime))
		}
		if v.renderer.compatibility.ignorePathCase() {
			opts = append(opts, WithCompatibility(CompatibilityOptions{PathCase: PathCaseIgnore}))
		}
		reader, err := NewReader(&Input{reader: bytes.NewReader(stamp.Data), size: int64(len(stamp.Data))}, opts...)
		if err != nil {
			return err
		}
		defer reader.Close()
		document, err := reader.docContext(v.ctx)
		if err != nil {
			return err
		}
		clipBox := stamp.Box
		if stamp.Clip != nil {
			x0 := max(clipBox.X, stamp.Box.X+stamp.Clip.X)
			y0 := max(clipBox.Y, stamp.Box.Y+stamp.Clip.Y)
			x1 := min(clipBox.X+clipBox.W, stamp.Box.X+stamp.Clip.X+stamp.Clip.W)
			y1 := min(clipBox.Y+clipBox.H, stamp.Box.Y+stamp.Clip.Y+stamp.Clip.H)
			clipBox = Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
		}
		if !rasterPositive(clipBox.W) || !rasterPositive(clipBox.H) {
			return nil
		}
		clipGeom := geometryRectangle(clipBox)
		child := v.renderer.syncChildRenderer(reader)
		child.transparentBackground = true
		child.compatibility = CompatibilityOptions{
			PathCase:        v.renderer.compatibility.PathCase,
			ImageMask:       v.renderer.compatibility.ImageMask,
			StampBackground: v.renderer.compatibility.StampBackground,
		}
		child.renderingStamp = true
		if !v.renderer.compatibility.multiplyStampBlend() {
			if alpha := v.renderer.compatibility.stampAlphaByte(); alpha < 255 {
				if v.BeginTransparencyGroup(alpha) {
					defer v.EndTransparencyGroup()
				}
			}
		}
		if !grouped {
			v.beginSuppressObjects()
			defer v.endSuppressObjects()
		}
		for _, reference := range document.Pages.Page {
			content, err := reader.readPageContentReadOnly(v.ctx, reference, false, false)
			if err != nil {
				return err
			}
			sbox, err := child.PageBoxContext(v.ctx, content)
			if err != nil || !rasterPositive(sbox.W) || !rasterPositive(sbox.H) {
				if err != nil {
					return err
				}
				continue
			}
			m := TranslationMatrix(stamp.Box.X, stamp.Box.Y).Multiply(Matrix{a: stamp.Box.W / sbox.W, d: stamp.Box.H / sbox.H})
			clipID, err := v.ensureClipDef(&clipGeom)
			if err != nil {
				return err
			}
			v.flushPendingPath()
			if v.err != nil {
				return v.err
			}
			sbuf := append(v.scratch[:0], `<g clip-path="url(#`...)
			sbuf = append(sbuf, clipID...)
			sbuf = append(sbuf, `)"><g transform="matrix(`...)
			sbuf = appendMatrix(sbuf, m)
			sbuf = append(sbuf, `)">`...)
			v.scratch = sbuf
			if _, v.err = v.writer.Write(sbuf); v.err != nil {
				return v.err
			}
			prevRen := v.renderer
			prevPat := v.patternPage
			v.renderer = child
			v.patternPage = nil
			walkErr := child.WalkPageContext(v.ctx, content, v)
			v.flushPendingPath()
			v.renderer = prevRen
			v.patternPage = prevPat
			if walkErr != nil {
				return walkErr
			}
			if v.err != nil {
				return v.err
			}
			if _, v.err = io.WriteString(v.writer, `</g></g>`); v.err != nil {
				return v.err
			}
		}
		return nil
	}
	transparentWhite := v.renderer.compatibility.transparentStampBackground()
	alpha := v.renderer.compatibility.stampAlphaByte()
	if v.renderer.compatibility.multiplyStampBlend() {
		alpha = 255
	}
	var img image.Image
	var err error
	if !transparentWhite && alpha == 255 {
		if enc, encErr := baseimage.NewEncodedImage(stamp.Data); encErr == nil && !enc.NeedsColorTransform() {
			img = enc
		}
	}
	if img == nil {
		img, _, err = baseimage.DecodeContext(v.ctx, stamp.Data)
		if err != nil {
			return err
		}
		if transparentWhite || alpha < 255 {
			img, err = baseimage.ApplyStampCompatibility(v.ctx, img, transparentWhite, alpha)
			if err != nil {
				return err
			}
		}
	}
	img = wrapEncodedImage(img)
	bounds := img.Bounds()
	if bounds.Empty() {
		return nil
	}
	var clip *GeometryPath
	if stamp.Clip != nil {
		x0 := max(stamp.Box.X, stamp.Box.X+stamp.Clip.X)
		y0 := max(stamp.Box.Y, stamp.Box.Y+stamp.Clip.Y)
		x1 := min(stamp.Box.X+stamp.Box.W, stamp.Box.X+stamp.Clip.X+stamp.Clip.W)
		y1 := min(stamp.Box.Y+stamp.Box.H, stamp.Box.Y+stamp.Clip.Y+stamp.Clip.H)
		if x1 <= x0 || y1 <= y0 {
			return nil
		}
		rect := geometryRectangle(Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0})
		clip = &rect
	}
	m := TranslationMatrix(stamp.Box.X, stamp.Box.Y).Multiply(Matrix{a: stamp.Box.W / float64(bounds.Dx()), d: stamp.Box.H / float64(bounds.Dy())})
	return v.writeImage(img, m, clip)
}

// drawPathObject 将OFD路径对象输出为SVG矢量或渐变/底纹元素
// 入参: object 路径对象, state 继承状态
// 返回: error 渲染或写入错误
func (v *svgPageVisitor) drawPathObject(object PathObject, state RenderState) error {
	if object.Visible != nil && !*object.Visible {
		return nil
	}
	shouldFill := object.Fill != nil && *object.Fill
	shouldStroke := object.Stroke == nil || *object.Stroke
	if !shouldFill && !shouldStroke {
		return nil
	}
	objAlpha := fillAlphaByte(object.Alpha)
	if objAlpha == 0 {
		return nil
	}
	matrix, linear := renderObjectMatrix(object.Boundary, NewMatrix(object.CTM), state)
	rc, err := v.renderer.resolveObjectClip(object.Clips, object.Boundary, NewMatrix(object.CTM), state)
	if err != nil {
		return err
	}
	if rc.empty {
		return nil
	}
	useGroup := shouldFill && shouldStroke && objAlpha < 255
	styleObj := object
	if useGroup {
		styleObj.Alpha = nil
	}
	compiler := semanticCompiler{renderer: v.renderer, geometry: v.geometry}
	style := compiler.objectStyle(styleObj, state.Defaults, linear)
	shading, _ := renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
	var fillPaint Paint
	if shouldFill {
		fillPaint, err = v.renderer.ResolvePaint(style.fill)
		if err != nil {
			return err
		}
	}
	var strokePaint Paint
	if shouldStroke {
		strokePaint = Paint{Kind: PaintSolid, Color: color.RGBA{A: fillAlphaByte(styleObj.Alpha)}}
		if style.stroke != nil {
			strokePaint, err = v.renderer.ResolvePaint(style.stroke)
			if err != nil {
				return err
			}
		}
	}
	if useGroup && (!paintVisible(fillPaint) || !paintVisible(strokePaint)) {
		useGroup = false
		style = compiler.objectStyle(object, state.Defaults, linear)
		if shouldFill {
			fillPaint, err = v.renderer.ResolvePaint(style.fill)
			if err != nil {
				return err
			}
		}
		if shouldStroke {
			strokePaint = Paint{Kind: PaintSolid, Color: color.RGBA{A: objAlpha}}
			if style.stroke != nil {
				strokePaint, err = v.renderer.ResolvePaint(style.stroke)
				if err != nil {
					return err
				}
			}
		}
	}
	visFill := shouldFill && paintVisible(fillPaint)
	visStroke := shouldStroke && paintVisible(strokePaint)
	if !visFill && !visStroke {
		return nil
	}
	if useGroup {
		if v.BeginTransparencyGroup(objAlpha) {
			defer v.EndTransparencyGroup()
		}
	}
	canDirectScan := v.renderer.isDefaultGeometry() && object.AbbreviatedData != "" &&
		(!visFill || fillPaint.Kind == PaintSolid) &&
		(!visStroke || (strokePaint.Kind == PaintSolid && matrixIsSimilarity(linear) && !slices.Contains(style.options.Dashes, 0)))
	if canDirectScan {
		_, scale := svgPrecisionScale(v.precision)
		var strokeOptsPtr *StrokeOptions
		if visStroke && !rc.none() && rc.hasRect {
			strokeOptsPtr = &style.options
		}
		qOps, qBox, fbox, strokeBox, hasStrokeBox, ops, hasPointSub, compactOK, scanErr := svgScanAbbreviatedToQuant(object.AbbreviatedData, matrix, float64(scale), strokeOptsPtr, v.qOps)
		v.qOps = qOps
		if scanErr != nil {
			return scanErr
		}
		if compactOK && (!visStroke || style.options.Cap != "Round" || !hasPointSub) {
			if visStroke {
				if err := validateStrokeOptions(style.options); err != nil {
					return err
				}
			}
			if visFill {
				var fillClip *GeometryPath
				if !rc.none() && !(rc.hasRect && boxContainsBoxTol(rc.rect, fbox, 1e-6)) {
					fillClip = rc.materialize()
				}
				if err := v.writeSolidQuantPath(nil, Matrix{}, false, qOps, qBox, ops, true, fillPaint.Color, object.Rule == "Even-Odd", fillClip, true); err != nil {
					return err
				}
			}
			if visStroke {
				var strokeClip *GeometryPath
				if !rc.none() {
					skipStrokeClip := rc.hasRect && hasStrokeBox && boxContainsBoxTol(rc.rect, strokeBox, 1e-6)
					if !skipStrokeClip {
						strokeClip = rc.materialize()
					}
				}
				return v.writeNativeStrokeQuantPath(qOps, strokePaint.Color, style.options, strokeClip)
			}
			return nil
		}
	}
	local := object
	local.Boundary = "0 0 1 1"
	local.CTM = ""
	localPath, err := v.geometry.Path(local)
	if err != nil {
		return err
	}
	path, err := v.geometry.Transform(localPath, matrix)
	if err != nil {
		return err
	}
	var pathBox Box
	hasPathBox := false
	if rc.hasRect {
		pathBox, hasPathBox = pathControlBoundsFast(path)
	}
	if visFill {
		var fillClip *GeometryPath
		if !rc.none() && !(rc.hasRect && hasPathBox && boxContainsBoxTol(rc.rect, pathBox, 1e-6)) {
			fillClip = rc.materialize()
		}
		if err := v.fillGeometry(path, fillPaint, object.Rule == "Even-Odd", fillClip, shading, shading); err != nil {
			return err
		}
	}
	if visStroke && len(localPath) > 0 {
		if !matrixIsSimilarity(linear) {
			outline, err := v.geometry.Stroke(localPath, style.localOptions)
			if err != nil {
				return err
			}
			outline, err = v.geometry.Transform(outline, matrix)
			if err != nil {
				return err
			}
			var outlineClip *GeometryPath
			if !rc.none() {
				if outBox, ok := pathControlBoundsFast(outline); !(rc.hasRect && ok && boxContainsBoxTol(rc.rect, outBox, 1e-6)) {
					outlineClip = rc.materialize()
				}
			}
			return v.fillGeometry(outline, strokePaint, false, outlineClip, shading, shading)
		}
		var strokeClip *GeometryPath
		if !rc.none() {
			skipStrokeClip := false
			if rc.hasRect && hasPathBox {
				miter := max(style.options.MiterLimit, 2.0)
				pad := style.options.Width*miter*0.5 + 1e-4
				expanded := Box{X: pathBox.X - pad, Y: pathBox.Y - pad, W: pathBox.W + 2*pad, H: pathBox.H + 2*pad}
				skipStrokeClip = boxContainsBoxTol(rc.rect, expanded, 0)
			}
			if !skipStrokeClip {
				strokeClip = rc.materialize()
			}
		}
		return v.strokeGeometry(path, strokePaint, style.options, strokeClip, shading, shading)
	}
	return nil
}

// drawTextObject 将文字对象的字形轮廓输出为SVG矢量路径并同步回报页面文本
// 入参: object 文字对象, state 继承状态
// 返回: error 渲染或写入错误
func (v *svgPageVisitor) drawTextObject(object TextObject, state RenderState) error {
	if state.Hidden || object.Visible != nil && !*object.Visible {
		return nil
	}
	shouldFill := object.Fill == nil || *object.Fill
	shouldStroke := object.Stroke != nil && *object.Stroke
	needText := !v.pattern && (v.collectText || v.renderer.OnPageText != nil)
	if !shouldFill && !shouldStroke && !needText {
		return nil
	}
	switch v.geometry.(type) {
	case DefaultBackend, *DefaultBackend:
		handled, err := v.drawTextObjectDirect(object, state, shouldFill, shouldStroke, needText)
		if err != nil || handled {
			return err
		}
	}
	mode := textPosGlyphsOnly
	if needText {
		mode = textPosFull
	}
	positioned, err := v.renderer.positionText(object, state, mode)
	if err != nil {
		return err
	}
	if needText && positioned.Run.Text != "" {
		v.text.Runs = append(v.text.Runs, positioned.Run)
	}
	if !shouldFill && !shouldStroke {
		return nil
	}
	objAlpha := fillAlphaByte(object.Alpha)
	if objAlpha == 0 || (positioned.Clip != nil && len(*positioned.Clip) == 0) {
		return nil
	}
	_, linear := renderObjectMatrix(object.Boundary, NewMatrix(object.CTM), state)
	useGroup := shouldFill && shouldStroke && objAlpha < 255 && len(positioned.Glyphs) > 0
	styleObj := object.pathStyle()
	if useGroup {
		styleObj.Alpha = nil
	}
	compiler := semanticCompiler{renderer: v.renderer, geometry: v.geometry}
	style := compiler.objectStyle(styleObj, state.Defaults, linear)
	shading, _ := renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
	fill := Paint{Kind: PaintSolid, Color: color.RGBA{A: fillAlphaByte(styleObj.Alpha)}}
	if style.fill != nil {
		fill, err = v.renderer.ResolvePaint(style.fill)
		if err != nil {
			return err
		}
	}
	var stroke Paint
	if shouldStroke {
		stroke, err = v.renderer.ResolvePaint(style.stroke)
		if err != nil {
			return err
		}
	}
	if useGroup && (!paintVisible(fill) || !paintVisible(stroke)) {
		useGroup = false
		style = compiler.objectStyle(object.pathStyle(), state.Defaults, linear)
		fill = Paint{Kind: PaintSolid, Color: color.RGBA{A: objAlpha}}
		if style.fill != nil {
			fill, err = v.renderer.ResolvePaint(style.fill)
			if err != nil {
				return err
			}
		}
		if shouldStroke {
			stroke, err = v.renderer.ResolvePaint(style.stroke)
			if err != nil {
				return err
			}
		}
	}
	if useGroup {
		if v.BeginTransparencyGroup(objAlpha) {
			defer v.EndTransparencyGroup()
		}
	}
	nonUniform := shouldStroke && !matrixIsSimilarity(linear)
	var invLinear Matrix
	if nonUniform {
		var ok bool
		invLinear, ok = linear.Invert()
		if !ok {
			nonUniform = false
		}
	}
	useGlyphReuse := !v.mergeGlyphPaths && !v.collectClips && shouldFill && !shouldStroke && paintVisible(fill) && fill.Kind == PaintSolid
	var baseGlyphKey svgGlyphBodyKey
	if useGlyphReuse && len(positioned.Glyphs) > 0 {
		first := positioned.Glyphs[0]
		baseGlyphKey = svgGlyphBodyKey{
			fontID: v.glyphFontKeyID(first.fontDigest, first.fontPtr),
			flags:  first.flags,
			size:   normFloatBits(first.size),
			a:      normFloatBits(first.linear[0]),
			b:      normFloatBits(first.linear[1]),
			c:      normFloatBits(first.linear[2]),
			d:      normFloatBits(first.linear[3]),
		}
	}
	for _, g := range positioned.Glyphs {
		if len(g.Path) == 0 {
			continue
		}
		if useGlyphReuse && g.glyphID != 0 && len(g.Path) >= 10 {
			key := baseGlyphKey
			key.glyphID = g.glyphID
			handled, err := v.writeReusableGlyph(key, g, fill.Color, positioned.Clip)
			if err != nil {
				return err
			}
			if handled {
				continue
			}
		}
		if shouldFill && paintVisible(fill) {
			if err := v.fillGeometryOpts(g.Path, fill, false, positioned.Clip, shading, shading, false); err != nil {
				return err
			}
		}
		if shouldStroke && paintVisible(stroke) {
			if nonUniform {
				localGlyph, err := v.geometry.Transform(g.Path, invLinear)
				if err != nil {
					return err
				}
				outline, err := v.geometry.Stroke(localGlyph, style.localOptions)
				if err != nil {
					return err
				}
				outline, err = v.geometry.Transform(outline, linear)
				if err != nil {
					return err
				}
				if err := v.fillGeometry(outline, stroke, false, positioned.Clip, shading, shading); err != nil {
					return err
				}
				continue
			}
			if err := v.strokeGeometry(g.Path, stroke, style.options, positioned.Clip, shading, shading); err != nil {
				return err
			}
		}
	}
	return nil
}

// preparedOutlinesEM 使用池化轮廓构建缓冲批量提取并缓存单位EM空间字形轮廓，消除反复扩容分配
// 入参: prepared 字体, metrics 度量, glyphs 字形编号, dst 可选复用结果切片, reentrant 是否处于重入渲染
// 返回: []GeometryPath 同序只读EM轮廓, error 能力或解析错误
func (v *svgPageVisitor) preparedOutlinesEM(prepared *PreparedFont, metrics FontMetrics, glyphs []uint16, dst []GeometryPath, reentrant bool) ([]GeometryPath, error) {
	sfnt, isSFNT := asSFNTFontMetrics(metrics)
	if !isSFNT {
		return v.renderer.preparedOutlinesEM(prepared, metrics, glyphs, dst)
	}
	if len(glyphs) == 0 {
		return dst[:0], nil
	}
	key := glyphOutlineKey{digest: prepared.digest}
	if key.digest == ([32]byte{}) {
		key.font = prepared
	}
	var result []GeometryPath
	if cap(dst) >= len(glyphs) {
		result = dst[:len(glyphs)]
		clear(result)
	} else {
		result = make([]GeometryPath, len(glyphs))
	}
	var idxArr [64]int
	var missArr [64]uint16
	var indices []int
	missing := missArr[:0]
	var unique map[uint16]int
	for i, glyph := range glyphs {
		if i&63 == 0 && v.ctx != nil {
			if err := v.ctx.Err(); err != nil {
				return nil, err
			}
		}
		key.glyph = glyph
		if path, ok := v.renderer.glyphOutlines.get(key); ok {
			result[i] = path
			continue
		}
		if indices == nil {
			if len(glyphs) <= len(idxArr) {
				indices = idxArr[:len(glyphs)]
			} else {
				indices = make([]int, len(glyphs))
			}
			for j := range indices {
				indices[j] = -1
			}
		}
		index := -1
		if unique != nil {
			if existing, ok := unique[glyph]; ok {
				index = existing
			}
		} else {
			for k, m := range missing {
				if m == glyph {
					index = k
					break
				}
			}
		}
		if index < 0 {
			if len(missing) == 16 && unique == nil {
				unique = make(map[uint16]int, len(glyphs))
				for k, m := range missing {
					unique[m] = k
				}
			}
			index = len(missing)
			missing = append(missing, glyph)
			if unique != nil {
				unique[glyph] = index
			}
		}
		indices[i] = index
	}
	if len(missing) == 0 {
		return result, nil
	}
	var builder *svgGlyphOutlineBuilder
	if reentrant {
		builder = svgGlyphOutlinePool.Get().(*svgGlyphOutlineBuilder)
		defer func() {
			if cap(builder.path) <= 4096 {
				builder.path = builder.path[:0]
				svgGlyphOutlinePool.Put(builder)
			}
		}()
	} else {
		if cap(v.glyphOutlineBuf.path) < 128 {
			v.glyphOutlineBuf.path = make(GeometryPath, 0, 128)
		}
		builder = &v.glyphOutlineBuf
	}
	scale := 1.0 / float64(sfnt.UnitsPerEm())
	numGlyphs := sfnt.NumGlyphs()
	var pathArr [16]GeometryPath
	var paths []GeometryPath
	if len(missing) <= len(pathArr) {
		paths = pathArr[:len(missing)]
	} else {
		paths = make([]GeometryPath, len(missing))
	}
	var batchBuf [16]glyphOutlineBatchItem
	batchItems := batchBuf[:0]
	if len(missing) > len(batchBuf) {
		batchItems = make([]glyphOutlineBatchItem, 0, len(missing))
	}
	for i, glyph := range missing {
		if i&15 == 0 && v.ctx != nil {
			if err := v.ctx.Err(); err != nil {
				return nil, err
			}
		}
		if glyph >= numGlyphs {
			return nil, fmt.Errorf("invalid glyph or size")
		}
		builder.path = builder.path[:0]
		if err := sfnt.outlines.Path(builder, glyph, scale); err != nil {
			return nil, err
		}
		var path GeometryPath
		if len(builder.path) > 0 {
			path = make(GeometryPath, len(builder.path))
			copy(path, builder.path)
		}
		paths[i] = path
		key.glyph = glyph
		batchItems = append(batchItems, glyphOutlineBatchItem{key: key, path: path, cost: len(path)*96 + 128})
	}
	if v.ctx != nil {
		if err := v.ctx.Err(); err != nil {
			return nil, err
		}
	}
	v.renderer.glyphOutlines.putBatch(batchItems)
	for i, index := range indices {
		if index >= 0 {
			result[i] = paths[index]
		}
	}
	return result, nil
}

// drawTextObjectDirect 在默认几何后端下读取EM空间共享字形轮廓并就地变换量化写入SVG，免除segArena整段堆分配
// 入参: object 文字对象, state 继承状态, shouldFill 是否填充, shouldStroke 是否描边, needText 是否同步采集页面文本
// 返回: bool 是否已由直写路径处理, error 渲染或写入错误
func (v *svgPageVisitor) drawTextObjectDirect(object TextObject, state RenderState, shouldFill, shouldStroke, needText bool) (bool, error) {
	if state.clipEmpty() {
		return true, nil
	}
	size := object.Size
	if !finite(size) || size <= 0 {
		size = 3.5
	}
	local := NewMatrix(object.CTM)
	matrix, linear := renderObjectMatrix(object.Boundary, local, state)
	rc, err := v.renderer.resolveObjectClip(object.Clips, object.Boundary, local, state)
	if err != nil {
		return true, err
	}
	if rc.empty {
		return true, nil
	}
	horizontal := object.HScale
	if !finite(horizontal) || horizontal <= 0 {
		horizontal = 1
	}
	id := object.Font
	prepared, err := v.renderer.prepareFontNative(id)
	if err != nil {
		return true, err
	}
	if !prepared.available() {
		if needText {
			return false, nil
		}
		return true, nil
	}
	metrics, err := v.renderer.preparedMetricsLazy(prepared)
	if err != nil {
		return true, err
	}
	weight := object.Weight
	italic := object.Italic
	bold := weight >= 600 && !textObjectSameColorStroke(v.renderer, object)
	if definition := v.renderer.fontDefinition(id); definition != nil {
		if bold && basefont.NoSyntheticBold(definition.FontName, definition.FamilyName) {
			bold = false
		}
		if definition.Bold {
			bold = true
		}
		if definition.Italic {
			italic = true
		}
	}
	if bold && preparedFontBold(prepared, metrics) {
		bold = false
	}
	if italic && preparedFontItalic(prepared, metrics) {
		italic = false
	}
	if needText && (bold || italic) {
		return false, nil
	}
	ascent, descent, _ := metrics.VerticalMetrics()
	unit := size / float64(metrics.UnitsPerEm())
	origTextCodes := object.TextCode
	object.TextCode = textCodeOrigins(object.TextCode, float64(ascent)*unit)
	effectiveObj := object
	effectiveObj.Size = size
	var trCursor textGlyphTransformCursor
	if len(object.CGTransform) > 0 {
		if v.textDepth == 0 {
			var entries []textGlyphTransformEntry
			var pool []textGlyph
			trCursor, entries, pool = v.renderer.textObjectGlyphTransformCursorInto(id, object, v.trEntryBuf[:0], v.trGlyphBuf[:0])
			v.trEntryBuf, v.trGlyphBuf = entries, pool
		} else {
			var trEntryBuf [8]textGlyphTransformEntry
			var trGlyphBuf [16]textGlyph
			trCursor, _, _ = v.renderer.textObjectGlyphTransformCursorInto(id, object, trEntryBuf[:0], trGlyphBuf[:0])
		}
	}
	var textRun TextRun
	var runeRemap []int
	var lines textLineScanner
	if needText {
		rawText := effectiveObj.Text()
		filteredText, remap, _ := filterPlaceholderRunes(rawText, effectiveObj, trCursor, metrics)
		runeRemap = remap
		if filteredText != "" {
			textRun = TextRun{ID: object.ID, Text: filteredText, Boxes: make([]Box, utf8.RuneCountInString(filteredText))}
		}
		lines = newTextLineScanner(effectiveObj)
	}
	objAlpha := fillAlphaByte(object.Alpha)
	drawVisible := (shouldFill || shouldStroke) && objAlpha > 0
	var style semanticStyle
	var shading Matrix
	var fill, stroke Paint
	useGroup := false
	nonUniform := false
	var invLinear Matrix
	if drawVisible {
		useGroup = shouldFill && shouldStroke && objAlpha < 255
		styleObj := object.pathStyle()
		if useGroup {
			styleObj.Alpha = nil
		}
		compiler := semanticCompiler{renderer: v.renderer, geometry: v.geometry}
		style = compiler.objectStyle(styleObj, state.Defaults, linear)
		shading, _ = renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
		fill = Paint{Kind: PaintSolid, Color: color.RGBA{A: fillAlphaByte(styleObj.Alpha)}}
		if style.fill != nil {
			fill, err = v.renderer.ResolvePaint(style.fill)
			if err != nil {
				return true, err
			}
		}
		if shouldStroke {
			stroke, err = v.renderer.ResolvePaint(style.stroke)
			if err != nil {
				return true, err
			}
		}
		if useGroup && (!paintVisible(fill) || !paintVisible(stroke)) {
			useGroup = false
			style = compiler.objectStyle(object.pathStyle(), state.Defaults, linear)
			fill = Paint{Kind: PaintSolid, Color: color.RGBA{A: objAlpha}}
			if style.fill != nil {
				fill, err = v.renderer.ResolvePaint(style.fill)
				if err != nil {
					return true, err
				}
			}
			if shouldStroke {
				stroke, err = v.renderer.ResolvePaint(style.stroke)
				if err != nil {
					return true, err
				}
			}
		}
		nonUniform = shouldStroke && !matrixIsSimilarity(linear)
		if nonUniform {
			var ok bool
			invLinear, ok = linear.Invert()
			if !ok {
				nonUniform = false
			}
		}
		if (!shouldFill || !paintVisible(fill)) && (!shouldStroke || !paintVisible(stroke)) {
			drawVisible = false
		}
	}
	angle := float64(object.CharDirection) * math.Pi / 180
	rotate := Matrix{a: math.Cos(angle), b: math.Sin(angle), c: -math.Sin(angle), d: math.Cos(angle)}
	glyphMat := Matrix{a: linear.a, b: linear.b, c: linear.c, d: linear.d}.Multiply(rotate).Multiply(Matrix{a: horizontal, d: 1})
	if italic {
		glyphMat = glyphMat.Multiply(Matrix{a: 1, c: -0.3, d: 1})
	}
	emLinear := glyphMat.Multiply(Matrix{a: size, d: size})
	clipRect := rc.rect
	clipIsRect := rc.hasRect
	var glyphBoundsProvider FontGlyphBounds
	var sfntBounds sfntFontMetrics
	hasSFNTBounds := false
	if needText {
		if sfnt, ok := asSFNTFontMetrics(metrics); ok {
			sfntBounds = sfnt
			hasSFNTBounds = true
		} else {
			glyphBoundsProvider, _ = metrics.(FontGlyphBounds)
		}
	}
	fastSolidFill := drawVisible && shouldFill && !shouldStroke && paintVisible(fill) && fill.Kind == PaintSolid
	useGlyphReuse := fastSolidFill && !v.mergeGlyphPaths
	useGlyphBodyCache := fastSolidFill && v.mergeGlyphPaths
	sfntDirect, hasSFNTDirect := asSFNTFontMetrics(metrics)
	upem := metrics.UnitsPerEm()
	reentrant := v.textDepth > 0 || (shouldFill && fill.Kind == PaintPattern) || (shouldStroke && stroke.Kind == PaintPattern)
	canDirectGlyph := useGlyphReuse && !bold && !reentrant && hasSFNTDirect && prepared.digest != ([32]byte{}) && upem >= 64 && upem <= 16384
	skipBatchEM := canDirectGlyph
	var baseGlyphKey svgGlyphBodyKey
	var emGlyphFontID uint32
	var emGlyphFlags uint8
	if useGlyphReuse || useGlyphBodyCache || (len(v.prescanText) > 0 && len(object.CGTransform) == 0 && len(origTextCodes) > 0) {
		var fontPtr *PreparedFont
		if prepared.digest == ([32]byte{}) {
			fontPtr = prepared
		}
		if bold {
			emGlyphFlags |= 1
		}
		emGlyphFontID = v.glyphFontKeyID(prepared.digest, fontPtr)
		if useGlyphBodyCache {
			baseGlyphKey = svgGlyphBodyKey{
				fontID: emGlyphFontID,
				flags:  emGlyphFlags,
				size:   normFloatBits(size),
				a:      normFloatBits(glyphMat.a),
				b:      normFloatBits(glyphMat.b),
				c:      normFloatBits(glyphMat.c),
				d:      normFloatBits(glyphMat.d),
			}
		}
	}
	var prescanEntry svgPrescanTextEntry
	hasPrescanIDs := false
	prescanPos := 0
	if len(v.prescanText) > 0 && len(object.CGTransform) == 0 && len(origTextCodes) > 0 && len(origTextCodes) == len(object.TextCode) {
		prescanEntry, hasPrescanIDs = v.prescanText[svgPrescanTextKey{ptr: unsafe.SliceData(origTextCodes), count: len(origTextCodes), fontID: emGlyphFontID}]
		prescanPos = prescanEntry.idStart
	}
	prec, scale := svgPrecisionScale(v.precision)
	fscale := float64(scale)
	var localGlyphScratch []GeometrySegment
	v.textDepth++
	groupOpen := false
	defer func() {
		v.textDepth--
		if groupOpen {
			v.EndTransparencyGroup()
		}
	}()
	codeOffset, textOffset := 0, 0
	var glyphBuf [32]textGlyph
	for ci, code := range object.TextCode {
		if needText && lines.next(code) {
			textOffset++
		}
		var idBuf [64]uint16
		var ids []uint16
		var spans [][2]int
		runeCount := 0
		if code.Index == "" && len(trCursor.entries) == 0 {
			if hasPrescanIDs {
				if prescanEntry.lensStart < 0 {
					ids = v.prescanGlyphIDs[prescanEntry.idStart : prescanEntry.idStart+prescanEntry.idLen]
				} else {
					n := v.prescanCodeLens[prescanEntry.lensStart+ci]
					ids = v.prescanGlyphIDs[prescanPos : prescanPos+n]
					prescanPos += n
				}
				runeCount = len(ids)
			} else {
				ids = idBuf[:0]
				forEachTextCodeRune(code.Value, func(r rune) {
					ids = append(ids, metrics.GlyphIndex(r))
				})
				runeCount = len(ids)
			}
		} else {
			runes := textCodeRunes(code.Value)
			runeCount = len(runes)
			var glyphs []textGlyph
			if code.Index != "" {
				glyphs = v.renderer.parseIndexGlyphs(code.Index, id)
				if needText {
					spans = indexGlyphSpans(len(glyphs))
				}
			} else {
				glyphs = trCursor.glyphsInto(glyphBuf[:0], runes, codeOffset)
				if needText {
					spans = trCursor.spans(runes, codeOffset)
				}
			}
			if len(glyphs) <= len(idBuf) {
				ids = idBuf[:len(glyphs)]
			} else {
				ids = make([]uint16, len(glyphs))
			}
			for i, glyph := range glyphs {
				if glyph.GlyphID > math.MaxUint16 || glyph.GlyphID < 0 && glyph.Text == "" {
					return true, fmt.Errorf("invalid glyph index %d", glyph.GlyphID)
				}
				gid := uint16(glyph.GlyphID)
				if glyph.GlyphID < 0 {
					ch, _ := utf8.DecodeRuneInString(glyph.Text)
					gid = metrics.GlyphIndex(ch)
				}
				ids[i] = gid
			}
		}
		var emPaths []GeometryPath
		if !skipBatchEM && (drawVisible || (needText && glyphBoundsProvider == nil)) {
			if reentrant {
				emPaths, err = v.preparedOutlinesEM(prepared, metrics, ids, nil, true)
			} else {
				emPaths, err = v.preparedOutlinesEM(prepared, metrics, ids, v.emPaths, false)
				if err == nil {
					v.emPaths = emPaths
				}
			}
			if err != nil {
				return true, err
			}
		}
		positioner := NewTextPositioner(code, object.ReadDirection)
		for i, gid := range ids {
			if i&63 == 0 && v.ctx != nil {
				if err := v.ctx.Err(); err != nil {
					return true, err
				}
			}
			origin := positioner.Next()
			x, y := matrix.Transform(origin.X, origin.Y)
			if skipBatchEM {
				if needText {
					transform := Matrix{a: glyphMat.a, b: glyphMat.b, c: glyphMat.c, d: glyphMat.d, e: x, f: y}
					width := float64(metrics.GlyphAdvance(gid)) * unit
					bounds := Box{Y: -float64(ascent) * unit, W: width, H: (float64(ascent) + float64(descent)) * unit}
					shape, hasShape := sfntDirect.cachedGlyphBounds(gid, size)
					if !hasShape {
						if fb, ok := sfntDirect.fastGlyphBounds(gid, size); ok {
							shape = fb
							hasShape = shape != (Box{})
						} else if gb, gErr := sfntDirect.GlyphBounds(gid, size); gErr == nil {
							shape = gb
							hasShape = shape != (Box{})
						}
					} else {
						hasShape = shape != (Box{})
					}
					if hasShape {
						bounds = unionTextBox(bounds, shape)
					}
					var box Box
					if hasShape {
						gbox := transform.TransformBox(bounds)
						if rc.none() || (clipIsRect && gbox.X >= clipRect.X-1e-6 && gbox.Y >= clipRect.Y-1e-6 && gbox.X+gbox.W <= clipRect.X+clipRect.W+1e-6 && gbox.Y+gbox.H <= clipRect.Y+clipRect.H+1e-6) {
							box = gbox
						} else if clipIsRect {
							x0 := max(gbox.X, clipRect.X)
							y0 := max(gbox.Y, clipRect.Y)
							x1 := min(gbox.X+gbox.W, clipRect.X+clipRect.W)
							y1 := min(gbox.Y+gbox.H, clipRect.Y+clipRect.H)
							if x1 > x0 && y1 > y0 {
								box = Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
							}
						} else if emPath, eErr := v.preparedOutlineEMSingle(prepared, sfntDirect, gid); eErr == nil {
							box, err = v.renderer.resolveClippedGlyphBoxResolved(v.geometry, prepared, metrics, gid, size, emPath, shape, transform, &rc, &v.glyphScratch)
							if err != nil {
								return true, err
							}
						}
					}
					var startIdx, endIdx int
					if spans != nil {
						span := spans[i]
						startIdx, endIdx = textOffset+span[0], textOffset+span[1]
					} else {
						startIdx, endIdx = textOffset+i, textOffset+i+1
					}
					if runeRemap != nil {
						maxPos := len(runeRemap) - 1
						startIdx = runeRemap[min(startIdx, maxPos)]
						endIdx = runeRemap[min(endIdx, maxPos)]
					}
					if startIdx < endIdx {
						for j := startIdx; j < endIdx && j < len(textRun.Boxes); j++ {
							textRun.Boxes[j] = unionTextBox(textRun.Boxes[j], box)
						}
					}
				}
				if gid != 0 {
					emKey := svgEMGlyphKey{fontID: emGlyphFontID, glyphID: gid, flags: emGlyphFlags}
					handled, directErr := v.writeReusableGlyphDirect(emKey, prepared.digest, sfntDirect, gid, emLinear, x, y, fill.Color, &rc)
					if directErr != nil {
						return true, directErr
					}
					if handled {
						continue
					}
				}
				if directErr := v.writeDirectQuantGlyph(prepared, sfntDirect, gid, emLinear, x, y, fscale, fill.Color, &rc); directErr != nil {
					return true, directErr
				}
				continue
			}
			var emPath GeometryPath
			if len(emPaths) > i {
				emPath = emPaths[i]
			}
			if bold && len(emPath) > 0 {
				emPath, err = v.renderer.preparedBoldOutlineEM(prepared, gid, emPath)
				if err != nil {
					return true, err
				}
			}
			if needText {
				transform := Matrix{a: glyphMat.a, b: glyphMat.b, c: glyphMat.c, d: glyphMat.d, e: x, f: y}
				width := float64(metrics.GlyphAdvance(gid)) * unit
				bounds := Box{Y: -float64(ascent) * unit, W: width, H: (float64(ascent) + float64(descent)) * unit}
				var shape Box
				hasShape := false
				if hasSFNTBounds {
					if cached, hit := sfntBounds.cachedGlyphBounds(gid, size); hit {
						shape = cached
						hasShape = shape != (Box{})
					} else if len(emPath) > 0 {
						shape, err = emPath.Bounds()
						if err != nil {
							return true, err
						}
						shape = Box{X: shape.X * size, Y: shape.Y * size, W: shape.W * size, H: shape.H * size}
						hasShape = shape != (Box{})
					}
				} else if glyphBoundsProvider != nil {
					shape, err = glyphBoundsProvider.GlyphBounds(gid, size)
					if err != nil {
						return true, err
					}
					hasShape = shape != (Box{})
				} else if len(emPath) > 0 {
					shape, err = v.geometry.Bounds(emPath)
					if err != nil {
						return true, err
					}
					shape = Box{X: shape.X * size, Y: shape.Y * size, W: shape.W * size, H: shape.H * size}
					hasShape = shape != (Box{})
				}
				if hasShape {
					bounds = unionTextBox(bounds, shape)
				}
				var box Box
				if hasShape {
					scratchPtr := &v.glyphScratch
					if reentrant {
						scratchPtr = &localGlyphScratch
					}
					box, err = v.renderer.resolveClippedGlyphBoxResolved(v.geometry, prepared, metrics, gid, size, emPath, shape, transform, &rc, scratchPtr)
					if err != nil {
						return true, err
					}
				}
				var startIdx, endIdx int
				if spans != nil {
					span := spans[i]
					startIdx, endIdx = textOffset+span[0], textOffset+span[1]
				} else {
					startIdx, endIdx = textOffset+i, textOffset+i+1
				}
				if runeRemap != nil {
					maxPos := len(runeRemap) - 1
					startIdx = runeRemap[min(startIdx, maxPos)]
					endIdx = runeRemap[min(endIdx, maxPos)]
				}
				if startIdx < endIdx {
					for j := startIdx; j < endIdx && j < len(textRun.Boxes); j++ {
						textRun.Boxes[j] = unionTextBox(textRun.Boxes[j], box)
					}
					if err := textRun.addGeometrySpanResolved(v.geometry, startIdx, endIdx, bounds, transform, &rc); err != nil {
						return true, err
					}
				}
			}
			if !drawVisible || len(emPath) == 0 {
				continue
			}
			if useGroup && !groupOpen {
				if v.BeginTransparencyGroup(objAlpha) {
					groupOpen = true
				}
			}
			emTransform := Matrix{a: emLinear.a, b: emLinear.b, c: emLinear.c, d: emLinear.d, e: x, f: y}
			if fastSolidFill {
				if useGlyphBodyCache && gid != 0 {
					if qx, qy, okXY := svgQuantizeXY(x, y, fscale); okXY {
						key := baseGlyphKey
						key.glyphID = gid
						entry, cached := v.glyphBodies[key]
						if !cached {
							var qOpsBuf []svgQuantOp
							if !reentrant {
								qOpsBuf = v.qOps
							}
							qOps, localBox, localFBox, ops, compactOK := svgInspectTransformedGeomPath(emPath, Matrix{a: emLinear.a, b: emLinear.b, c: emLinear.c, d: emLinear.d}, fscale, qOpsBuf)
							if !reentrant {
								v.qOps = qOps
							}
							if compactOK && len(qOps) > 0 && qOps[0].verb == GeometryMove {
								startX, startY := qOps[0].x, qOps[0].y
								cursor := svgPathCursor{curX: startX, curY: startY, startX: startX, startY: startY, hasPath: true}
								off := len(v.glyphBodyArena)
								v.glyphBodyArena = appendCompactSVGGeomOps(v.glyphBodyArena, qOps[1:], prec, scale, &cursor)
								entry = svgCachedGlyphBody{
									off:    off,
									length: len(v.glyphBodyArena) - off,
									box:    localBox,
									fbox:   localFBox,
									startX: startX,
									startY: startY,
									endX:   cursor.curX,
									endY:   cursor.curY,
									ops:    ops,
									valid:  true,
								}
							}
							if v.glyphBodies == nil {
								v.glyphBodies = make(map[svgGlyphBodyKey]svgCachedGlyphBody)
							}
							v.glyphBodies[key] = entry
						}
						if entry.valid {
							var effClip *GeometryPath
							if !rc.none() && !(clipIsRect &&
								x+entry.fbox.X >= clipRect.X-1e-6 &&
								y+entry.fbox.Y >= clipRect.Y-1e-6 &&
								x+entry.fbox.X+entry.fbox.W <= clipRect.X+clipRect.W+1e-6 &&
								y+entry.fbox.Y+entry.fbox.H <= clipRect.Y+clipRect.H+1e-6) {
								effClip = rc.materialize()
							}
							if err := v.writeSolidCachedGlyph(entry, qx, qy, prec, scale, fill.Color, effClip); err != nil {
								return true, err
							}
							continue
						}
					}
				}
				if canDirectGlyph && gid != 0 {
					emKey := svgEMGlyphKey{fontID: emGlyphFontID, glyphID: gid, flags: emGlyphFlags}
					handled, err := v.writeReusableGlyphDirect(emKey, prepared.digest, sfntDirect, gid, emLinear, x, y, fill.Color, &rc)
					if err != nil {
						return true, err
					}
					if handled {
						continue
					}
				} else if useGlyphReuse && gid != 0 && len(emPath) >= 4 {
					emKey := svgEMGlyphKey{fontID: emGlyphFontID, glyphID: gid, flags: emGlyphFlags}
					handled, err := v.writeReusableGlyphEMResolved(emKey, emPath, emLinear, x, y, fill.Color, &rc)
					if err != nil {
						return true, err
					}
					if handled {
						continue
					}
				}
				var qOpsBuf []svgQuantOp
				if !reentrant {
					qOpsBuf = v.qOps
				}
				qOps, box, fbox, ops, compactOK := svgInspectTransformedGeomPath(emPath, emTransform, fscale, qOpsBuf)
				if !reentrant {
					v.qOps = qOps
				}
				var effClip *GeometryPath
				if !rc.none() && !(compactOK && clipIsRect && fbox.X >= clipRect.X-1e-6 && fbox.Y >= clipRect.Y-1e-6 && fbox.X+fbox.W <= clipRect.X+clipRect.W+1e-6 && fbox.Y+fbox.H <= clipRect.Y+clipRect.H+1e-6) {
					effClip = rc.materialize()
				}
				if err := v.writeSolidQuantPath(emPath, emTransform, true, qOps, box, ops, compactOK, fill.Color, false, effClip, false); err != nil {
					return true, err
				}
				continue
			}
			var placed GeometryPath
			var ok bool
			if reentrant {
				placed, ok = transformGlyphInto(make([]GeometrySegment, len(emPath)), emPath, emTransform)
			} else {
				if cap(v.glyphScratch) < len(emPath) {
					v.glyphScratch = make([]GeometrySegment, len(emPath))
				}
				placed, ok = transformGlyphInto(v.glyphScratch[:len(emPath)], emPath, emTransform)
			}
			if !ok {
				placed, err = v.geometry.Transform(emPath, emTransform)
				if err != nil {
					return true, err
				}
			}
			clip := rc.materialize()
			if shouldFill && paintVisible(fill) {
				if err := v.fillGeometryOpts(placed, fill, false, clip, shading, shading, false); err != nil {
					return true, err
				}
			}
			if shouldStroke && paintVisible(stroke) {
				if nonUniform {
					localGlyph, err := v.geometry.Transform(placed, invLinear)
					if err != nil {
						return true, err
					}
					outline, err := v.geometry.Stroke(localGlyph, style.localOptions)
					if err != nil {
						return true, err
					}
					outline, err = v.geometry.Transform(outline, linear)
					if err != nil {
						return true, err
					}
					if err := v.fillGeometry(outline, stroke, false, clip, shading, shading); err != nil {
						return true, err
					}
					continue
				}
				if err := v.strokeGeometry(placed, stroke, style.options, clip, shading, shading); err != nil {
					return true, err
				}
			}
		}
		codeOffset += runeCount
		if needText {
			if code.Index == "" {
				textOffset += runeCount
			} else {
				textOffset++
			}
		}
	}
	if needText && textRun.Text != "" {
		v.text.Runs = append(v.text.Runs, textRun)
	}
	return true, nil
}

// prescanPageGlyphCounts 在单页渲染前单遍轻扫全部TextObject与引用模板页统计(font,gid)频次
// 入参: page 页面内容
func (v *svgPageVisitor) prescanPageGlyphCounts(page *PageContent) {
	if page == nil || v.renderer == nil {
		return
	}
	type prescanFont struct {
		metrics     FontMetrics
		fontKeyID   uint32
		baseBold    bool
		defBold     bool
		noSynthBold bool
		valid       bool
	}
	fonts := make(map[string]prescanFont, 8)
	var glyphArr [32]textGlyph
	trEntryBuf := v.trEntryBuf[:0]
	trGlyphBuf := v.trGlyphBuf[:0]
	glyphBuf := glyphArr[:0]
	defer func() {
		v.trEntryBuf = trEntryBuf[:0]
		v.trGlyphBuf = trGlyphBuf[:0]
	}()
	scanText := func(obj *TextObject) {
		if obj == nil || len(obj.TextCode) == 0 {
			return
		}
		if obj.Visible != nil && !*obj.Visible {
			return
		}
		if obj.Fill != nil && !*obj.Fill {
			return
		}
		if obj.Stroke != nil && *obj.Stroke {
			return
		}
		if obj.Alpha != nil && *obj.Alpha == 0 {
			return
		}
		fontID := obj.Font
		pf, ok := fonts[fontID]
		if !ok {
			prepared, err := v.renderer.prepareFontNative(fontID)
			if err == nil && prepared.available() {
				metrics, mErr := v.renderer.preparedMetricsLazy(prepared)
				if mErr == nil && metrics != nil {
					var fontPtr *PreparedFont
					if prepared.digest == ([32]byte{}) {
						fontPtr = prepared
					}
					pf = prescanFont{
						metrics:   metrics,
						fontKeyID: v.glyphFontKeyID(prepared.digest, fontPtr),
						baseBold:  preparedFontBold(prepared, metrics),
						valid:     true,
					}
					if def := v.renderer.fontDefinition(fontID); def != nil {
						pf.defBold = def.Bold
						pf.noSynthBold = basefont.NoSyntheticBold(def.FontName, def.FamilyName)
					}
				}
			}
			fonts[fontID] = pf
		}
		if !pf.valid {
			return
		}
		bold := obj.Weight >= 600 && !textObjectSameColorStroke(v.renderer, *obj)
		if bold && pf.noSynthBold {
			bold = false
		}
		if pf.defBold {
			bold = true
		}
		if bold && pf.baseBold {
			bold = false
		}
		var flags uint8
		if bold {
			flags = 1
		}
		if v.glyphPrescan == nil {
			v.glyphPrescan = make(map[svgEMGlyphKey]uint16, 128)
		}
		key := svgEMGlyphKey{fontID: pf.fontKeyID, flags: flags}
		if len(obj.CGTransform) == 0 {
			allDirect := true
			for _, code := range obj.TextCode {
				if code.Index != "" {
					allDirect = false
					break
				}
			}
			if allDirect {
				tKey := svgPrescanTextKey{ptr: unsafe.SliceData(obj.TextCode), count: len(obj.TextCode), fontID: pf.fontKeyID}
				if existing, ok := v.prescanText[tKey]; ok {
					for _, gid := range v.prescanGlyphIDs[existing.idStart : existing.idStart+existing.idLen] {
						if gid != 0 {
							key.glyphID = gid
							if v.glyphPrescan[key] < math.MaxUint16 {
								v.glyphPrescan[key]++
							}
						}
					}
					return
				}
				idStart := len(v.prescanGlyphIDs)
				lensStart := -1
				if len(obj.TextCode) > 1 {
					lensStart = len(v.prescanCodeLens)
				}
				for _, code := range obj.TextCode {
					cStart := len(v.prescanGlyphIDs)
					forEachTextCodeRune(code.Value, func(ch rune) {
						gid := pf.metrics.GlyphIndex(ch)
						v.prescanGlyphIDs = append(v.prescanGlyphIDs, gid)
						if gid != 0 {
							key.glyphID = gid
							if v.glyphPrescan[key] < math.MaxUint16 {
								v.glyphPrescan[key]++
							}
						}
					})
					if lensStart >= 0 {
						v.prescanCodeLens = append(v.prescanCodeLens, len(v.prescanGlyphIDs)-cStart)
					}
				}
				if v.prescanText == nil {
					v.prescanText = make(map[svgPrescanTextKey]svgPrescanTextEntry, 64)
				}
				v.prescanText[tKey] = svgPrescanTextEntry{idStart: idStart, idLen: len(v.prescanGlyphIDs) - idStart, lensStart: lensStart}
				return
			}
			for _, code := range obj.TextCode {
				if code.Index != "" {
					glyphs := v.renderer.parseIndexGlyphs(code.Index, fontID)
					for _, g := range glyphs {
						if g.GlyphID > 0 && g.GlyphID <= math.MaxUint16 {
							key.glyphID = uint16(g.GlyphID)
							if v.glyphPrescan[key] < math.MaxUint16 {
								v.glyphPrescan[key]++
							}
						}
					}
					continue
				}
				forEachTextCodeRune(code.Value, func(ch rune) {
					if gid := pf.metrics.GlyphIndex(ch); gid != 0 {
						key.glyphID = gid
						if v.glyphPrescan[key] < math.MaxUint16 {
							v.glyphPrescan[key]++
						}
					}
				})
			}
			return
		}
		trCursor, entries, pool := v.renderer.textObjectGlyphTransformCursorInto(fontID, *obj, trEntryBuf[:0], trGlyphBuf[:0])
		trEntryBuf, trGlyphBuf = entries, pool
		codeOffset := 0
		for _, code := range obj.TextCode {
			runes := textCodeRunes(code.Value)
			var glyphs []textGlyph
			if code.Index != "" {
				glyphs = v.renderer.parseIndexGlyphs(code.Index, fontID)
			} else {
				glyphs = trCursor.glyphsInto(glyphBuf[:0], runes, codeOffset)
				glyphBuf = glyphs
			}
			for _, g := range glyphs {
				var gid uint16
				if g.GlyphID >= 0 && g.GlyphID <= math.MaxUint16 {
					gid = uint16(g.GlyphID)
				} else if g.GlyphID < 0 && g.Text != "" {
					ch, _ := utf8.DecodeRuneInString(g.Text)
					gid = pf.metrics.GlyphIndex(ch)
				}
				if gid != 0 {
					key.glyphID = gid
					if v.glyphPrescan[key] < math.MaxUint16 {
						v.glyphPrescan[key]++
					}
				}
			}
			codeOffset += len(runes)
		}
	}
	var scanBlock func(block *PageBlock, depth int)
	var scanUnit func(unit *CompositeGraphicUnit, seen map[*CompositeGraphicUnit]bool)
	scanObject := func(obj *GraphicObject, seen map[*CompositeGraphicUnit]bool) {
		switch obj.Type {
		case "TextObject":
			scanText(obj.TextObject)
		case "CompositeObject":
			if obj.CompositeObject == nil || obj.CompositeObject.ResourceID == "" {
				return
			}
			if obj.CompositeObject.Visible != nil && !*obj.CompositeObject.Visible {
				return
			}
			if unit := v.renderer.compositeDefinition(obj.CompositeObject.ResourceID); unit != nil {
				scanUnit(unit, seen)
			}
		}
	}
	scanBlock = func(block *PageBlock, depth int) {
		if block == nil {
			return
		}
		if len(block.Objects) != 0 {
			hasSub := false
			for i := range block.Objects {
				if len(block.Objects[i].pageBlocks) > depth {
					hasSub = true
				}
				scanObject(&block.Objects[i], nil)
			}
			if !hasSub {
				for i := range block.PageBlock {
					scanBlock(&block.PageBlock[i], depth+1)
				}
			}
			return
		}
		for i := range block.TextObject {
			scanText(&block.TextObject[i])
		}
		for i := range block.CompositeObject {
			co := &block.CompositeObject[i]
			scanObject(&GraphicObject{Type: "CompositeObject", CompositeObject: co}, nil)
		}
		for i := range block.PageBlock {
			scanBlock(&block.PageBlock[i], depth+1)
		}
	}
	scanUnit = func(unit *CompositeGraphicUnit, seen map[*CompositeGraphicUnit]bool) {
		if unit == nil {
			return
		}
		if seen != nil && seen[unit] {
			return
		}
		if seen == nil {
			seen = make(map[*CompositeGraphicUnit]bool, 4)
		}
		seen[unit] = true
		defer delete(seen, unit)
		if len(unit.Objects) != 0 {
			hasBlock := false
			for i := range unit.Objects {
				if len(unit.Objects[i].pageBlocks) > 0 {
					hasBlock = true
				}
				scanObject(&unit.Objects[i], seen)
			}
			if !hasBlock {
				for i := range unit.PageBlock {
					scanBlock(&unit.PageBlock[i], 1)
				}
			}
			return
		}
		for i := range unit.TextObject {
			scanText(&unit.TextObject[i])
		}
		for i := range unit.CompositeObject {
			co := &unit.CompositeObject[i]
			scanObject(&GraphicObject{Type: "CompositeObject", CompositeObject: co}, seen)
		}
		for i := range unit.PageBlock {
			scanBlock(&unit.PageBlock[i], 1)
		}
	}
	scanLayers := func(layers []Layer) {
		for i := range layers {
			layer := &layers[i]
			if len(layer.Objects) != 0 {
				hasBlock := false
				for j := range layer.Objects {
					if len(layer.Objects[j].pageBlocks) > 0 {
						hasBlock = true
					}
					scanObject(&layer.Objects[j], nil)
				}
				if !hasBlock {
					for j := range layer.PageBlock {
						scanBlock(&layer.PageBlock[j], 1)
					}
				}
				continue
			}
			for j := range layer.TextObject {
				scanText(&layer.TextObject[j])
			}
			for j := range layer.CompositeObject {
				co := &layer.CompositeObject[j]
				scanObject(&GraphicObject{Type: "CompositeObject", CompositeObject: co}, nil)
			}
			for j := range layer.PageBlock {
				scanBlock(&layer.PageBlock[j], 1)
			}
		}
	}
	scanLayers(page.Content.Layer)
	if (v.hasObjects || v.renderer.stampBgPending) && v.renderer.reader != nil && v.renderer.reader.doc != nil && len(page.Template) > 0 {
		for _, ref := range page.Template {
			tpl := v.renderer.loadTemplate(ref.TemplateID)
			if tpl == nil {
				continue
			}
			unbind := v.renderer.bindPageResources(tpl)
			clear(fonts)
			scanLayers(tpl.Content.Layer)
			unbind()
		}
	}
	if len(v.glyphPrescan) > 0 {
		type freqEntry struct {
			key   svgEMGlyphKey
			count uint16
		}
		ranked := make([]freqEntry, 0, len(v.glyphPrescan))
		for k, cnt := range v.glyphPrescan {
			if cnt >= 2 {
				ranked = append(ranked, freqEntry{key: k, count: cnt})
			}
		}
		if len(ranked) > 0 {
			slices.SortFunc(ranked, func(a, b freqEntry) int {
				if a.count != b.count {
					return cmp.Compare(b.count, a.count)
				}
				if a.key.fontID != b.key.fontID {
					return cmp.Compare(a.key.fontID, b.key.fontID)
				}
				if a.key.glyphID != b.key.glyphID {
					return cmp.Compare(a.key.glyphID, b.key.glyphID)
				}
				return cmp.Compare(a.key.flags, b.key.flags)
			})
			if v.prescanGlyphDefID == nil {
				v.prescanGlyphDefID = make(map[svgEMGlyphKey]string, len(ranked))
			}
			for _, item := range ranked {
				v.prescanGlyphDefID[item.key] = v.nextGlyphDefID()
			}
		}
	}
}

// ensureStyleGroup 复用或切换外层样式分组以消除连续同色同裁剪元素的重复属性
// 入参: clipID 裁剪定义标识, fill 预乘填充颜色, hasFill 是否输出填充色
func (v *svgPageVisitor) ensureStyleGroup(clipID string, fill color.RGBA, hasFill bool) {
	isDefaultBlack := !hasFill || (fill.A == 255 && fill.R == 0 && fill.G == 0 && fill.B == 0)
	if clipID == "" && isDefaultBlack && v.styleGroupDepth == 0 {
		return
	}
	if v.styleGroupDepth > 0 && v.styleGroupClip == clipID && v.styleGroupHasFill == hasFill && (!hasFill || v.styleGroupFill == fill) {
		return
	}
	v.closeStyleGroup()
	if clipID == "" && isDefaultBlack {
		return
	}
	buf := append(v.scratch[:0], `<g`...)
	if clipID != "" {
		buf = append(buf, ` clip-path="url(#`...)
		buf = append(buf, clipID...)
		buf = append(buf, `)"`...)
	}
	if hasFill {
		buf = appendSVGFillAttr(buf, fill)
	}
	buf = append(buf, '>')
	v.scratch = buf
	if v.err == nil {
		_, v.err = v.writer.Write(buf)
		v.checkSpill()
	}
	v.styleGroupDepth = 1
	v.styleGroupClip = clipID
	v.styleGroupFill = fill
	v.styleGroupHasFill = hasFill
}

// ensureGlyphMatGroup 在外层样式分组内复用或切换局部单位坐标系字形变换组，绝不与clip-path合并在同一标签
// 入参: mat 局部单位坐标系到页面毫米的规范变换矩阵, isIdentity 是否为单位矩阵
func (v *svgPageVisitor) ensureGlyphMatGroup(mat Matrix, isIdentity bool) {
	if isIdentity {
		v.closeGlyphMatGroup()
		return
	}
	if v.glyphMatGroupOpen && v.glyphMatGroup == mat {
		return
	}
	v.closeGlyphMatGroup()
	buf := append(v.scratch[:0], `<g transform="`...)
	if math.Abs(mat.b) < 1e-9 && math.Abs(mat.c) < 1e-9 {
		buf = append(buf, `scale(`...)
		buf = appendOFDNumber(buf, mat.a)
		if math.Abs(mat.a-mat.d) >= 1e-9 {
			buf = append(buf, ' ')
			buf = appendOFDNumber(buf, mat.d)
		}
		buf = append(buf, `)">`...)
	} else {
		buf = append(buf, `matrix(`...)
		buf = appendOFDNumber(buf, mat.a)
		buf = append(buf, ' ')
		buf = appendOFDNumber(buf, mat.b)
		buf = append(buf, ' ')
		buf = appendOFDNumber(buf, mat.c)
		buf = append(buf, ' ')
		buf = appendOFDNumber(buf, mat.d)
		buf = append(buf, ` 0 0)">`...)
	}
	v.scratch = buf
	if v.err == nil {
		_, v.err = v.writer.Write(buf)
		v.checkSpill()
	}
	v.glyphMatGroupOpen = true
	v.glyphMatGroup = mat
}

// flushPendingUseRow 刷新当前同行同Y的<use>队列，连续数量达到盈亏阈值时归组<g transform="translate(0,Y)">省去逐字y=属性
func (v *svgPageVisitor) flushPendingUseRow() {
	if !v.useRowActive {
		return
	}
	v.useRowActive = false
	items := v.useRowItems
	v.useRowItems = items[:0]
	if len(items) == 0 || v.err != nil {
		return
	}
	prec, scale, qy := v.useRowPrec, v.useRowScale, v.useRowY
	buf := v.scratch[:0]
	if len(items) >= 4 {
		buf = append(buf, `<g transform="translate(0,`...)
		buf = appendSVGCoord(buf, qy, prec, scale, false)
		buf = append(buf, `)">`...)
		for _, it := range items {
			buf = append(buf, `<use`...)
			if it.qx != 0 {
				buf = append(buf, ` x="`...)
				buf = appendSVGCoord(buf, it.qx, prec, scale, false)
				buf = append(buf, '"')
			}
			buf = append(buf, ` href="#`...)
			buf = append(buf, it.defID...)
			buf = append(buf, `"/>`...)
			if len(buf) >= 4096 {
				_, v.err = v.writer.Write(buf)
				buf = buf[:0]
				if v.err != nil {
					v.scratch = buf
					return
				}
			}
		}
		buf = append(buf, `</g>`...)
	} else {
		for _, it := range items {
			buf = append(buf, `<use`...)
			if it.qx != 0 {
				buf = append(buf, ` x="`...)
				buf = appendSVGCoord(buf, it.qx, prec, scale, false)
				buf = append(buf, '"')
			}
			buf = append(buf, ` y="`...)
			buf = appendSVGCoord(buf, qy, prec, scale, false)
			buf = append(buf, `" href="#`...)
			buf = append(buf, it.defID...)
			buf = append(buf, `"/>`...)
		}
	}
	v.scratch = buf
	if len(buf) > 0 && v.err == nil {
		_, v.err = v.writer.Write(buf)
		v.checkSpill()
	}
}

// closeGlyphMatGroup 闭合当前打开的内层字形变换分组
func (v *svgPageVisitor) closeGlyphMatGroup() {
	v.flushPendingUseRow()
	if !v.glyphMatGroupOpen {
		return
	}
	if v.err == nil {
		_, v.err = io.WriteString(v.writer, `</g>`)
		v.checkSpill()
	}
	v.glyphMatGroupOpen = false
	v.glyphMatGroup = Matrix{}
}

// closeStyleGroup 闭合当前打开的内层变换分组与外层样式分组
func (v *svgPageVisitor) closeStyleGroup() {
	v.closeGlyphMatGroup()
	if v.styleGroupDepth == 0 {
		return
	}
	if v.err == nil {
		_, v.err = io.WriteString(v.writer, `</g>`)
		v.checkSpill()
	}
	v.styleGroupDepth = 0
	v.styleGroupClip = ""
	v.styleGroupFill = color.RGBA{}
	v.styleGroupHasFill = false
}

// registerReusableGlyphDefForKey 按预扫频次降序分配的最短Base62 ID或递增Base62 ID注册复用字形路径
// 入参: emKey 可选页内字形键, hasKey 是否查找预分配ID, d 路径数据字节, dStr 可选已分配路径字符串
// 返回: string 字形定义标识, error 写入错误
func (v *svgPageVisitor) registerReusableGlyphDefForKey(emKey svgEMGlyphKey, hasKey bool, d []byte, dStr string) (string, error) {
	if !v.collectClips {
		v.hasSVGDefs = true
		var defID string
		if hasKey && len(v.prescanGlyphDefID) > 0 {
			if preID, ok := v.prescanGlyphDefID[emKey]; ok {
				defID = preID
				delete(v.prescanGlyphDefID, emKey)
			}
		}
		if defID == "" {
			defID = v.nextGlyphDefID()
		}
		dbuf := append(v.defBuf[:0], `<path id="`...)
		dbuf = append(dbuf, defID...)
		dbuf = append(dbuf, `" d="`...)
		if dStr != "" {
			dbuf = append(dbuf, dStr...)
		} else {
			dbuf = append(dbuf, d...)
		}
		dbuf = append(dbuf, `"/>`...)
		v.defBuf = dbuf
		if err := v.writeDefElement(dbuf); err != nil {
			return "", err
		}
		return defID, nil
	}
	return v.registerReusableGlyphDef(d, dStr)
}

// registerReusableGlyphDef 在主页面defs或模板签章片段定义列表中注册复用字形路径
// 入参: d 路径数据字节, dStr 可选已分配路径字符串
// 返回: string 字形定义标识, error 写入错误
func (v *svgPageVisitor) registerReusableGlyphDef(d []byte, dStr string) (string, error) {
	if !v.collectClips {
		v.hasSVGDefs = true
		defID := v.nextGlyphDefID()
		dbuf := append(v.defBuf[:0], `<path id="`...)
		dbuf = append(dbuf, defID...)
		dbuf = append(dbuf, `" d="`...)
		if dStr != "" {
			dbuf = append(dbuf, dStr...)
		} else {
			dbuf = append(dbuf, d...)
		}
		dbuf = append(dbuf, `"/>`...)
		v.defBuf = dbuf
		if err := v.writeDefElement(dbuf); err != nil {
			return "", err
		}
		return defID, nil
	}
	var h1 uint64
	if dStr != "" {
		h1 = maphash.String(svgPixelHashSeed1, dStr)
	} else {
		h1 = maphash.Bytes(svgPixelHashSeed1, d)
	}
	var idBuf [24]byte
	idSlice := append(idBuf[:0], 'g', 't')
	for shift := 60; shift >= 0; shift -= 4 {
		idSlice = append(idSlice, svgHexDigits[(h1>>uint(shift))&0xf])
	}
	baseID := string(idSlice)
	defID := baseID
	if v.glyphFragSeen == nil {
		v.glyphFragSeen = make(map[string]string)
	}
	if dStr == "" {
		dStr = string(d)
	}
	for suffix := 1; ; suffix++ {
		prev, exists := v.glyphFragSeen[defID]
		if !exists {
			v.glyphFragSeen[defID] = dStr
			v.seen[defID] = true
			v.glyphFragDefs = append(v.glyphFragDefs, svgGlyphFragmentDef{id: defID, d: dStr})
			break
		}
		if prev == dStr {
			break
		}
		defID = baseID + "_" + strconv.Itoa(suffix)
	}
	return defID, nil
}

// preparedOutlineEMSingle 零拷贝查询或就地构建单个SFNT字形的单位EM轮廓，避免为单次出现字形批量分配GeometrySegment切片
// 入参: prepared 预准备字体, sfnt SFNT度量, gid 字形编号
// 返回: GeometryPath 单位EM轮廓, error 错误信息
func (v *svgPageVisitor) preparedOutlineEMSingle(prepared *PreparedFont, sfnt sfntFontMetrics, gid uint16) (GeometryPath, error) {
	key := glyphOutlineKey{digest: prepared.digest, glyph: gid}
	if path, ok := v.renderer.glyphOutlines.get(key); ok {
		return path, nil
	}
	if gid >= sfnt.NumGlyphs() {
		return nil, fmt.Errorf("invalid glyph or size")
	}
	if cap(v.glyphOutlineBuf.path) < 128 {
		v.glyphOutlineBuf.path = make(GeometryPath, 0, 128)
	}
	v.glyphOutlineBuf.path = v.glyphOutlineBuf.path[:0]
	if err := sfnt.outlines.Path(&v.glyphOutlineBuf, gid, 1.0/float64(sfnt.UnitsPerEm())); err != nil {
		return nil, err
	}
	return v.glyphOutlineBuf.path, nil
}

// writeReusableGlyphDirect 绕过GeometrySegment膨胀，按首次出现基准坐标系输出同字号零变换且跨字号复用的相对字形定义与use引用
// 入参: emKey 页内字形去重键, fontDigest 字体摘要, sfnt SFNT度量, gid 字形编号, emLinear 含字号线性矩阵, x/y 页面坐标, c 填充色, rc 已解析裁剪
// 返回: bool 是否已处理(含空字形跳过), error 写入或字形错误
func (v *svgPageVisitor) writeReusableGlyphDirect(emKey svgEMGlyphKey, fontDigest [32]byte, sfnt sfntFontMetrics, gid uint16, emLinear Matrix, x, y float64, c color.RGBA, rc *resolvedClip) (bool, error) {
	prec, scale := svgPrecisionScale(v.precision)
	fscale := float64(scale)
	emitUse := func(def svgDirectGlyphDef) (bool, error) {
		useMat, qux, quy, isIdentity, okMat := svgPrepareRelativeGlyphTransform(emLinear, def.baseLinear, def.baseInv, x, y, fscale)
		if !okMat {
			return false, nil
		}
		var effClip *GeometryPath
		if rc != nil && !rc.none() {
			if !rc.hasRect || !svgBoxTransformedInsideRect(def.fbox, useMat, x, y, rc.rect) {
				effClip = rc.materialize()
			}
		}
		return true, v.writeGlyphUseMatrix(def.defID, qux, quy, prec, scale, useMat, isIdentity, c, effClip)
	}
	if def, cached := v.directGlyphDefs[emKey]; cached {
		if !def.valid {
			return false, nil
		}
		if def.defID == "" {
			return true, nil
		}
		return emitUse(def)
	}
	freq := int(v.glyphPrescan[emKey])
	if freq < 2 {
		seen := v.glyphSeen[emKey]
		if seen < 1 {
			if v.glyphSeen == nil {
				v.glyphSeen = make(map[svgEMGlyphKey]uint8)
			}
			v.glyphSeen[emKey] = seen + 1
			return false, nil
		}
		freq = 2
	}
	baseLinear, baseInv, okBase := svgRoundLinear6(emLinear)
	if !okBase {
		return false, nil
	}
	invUpem := 1 / float64(sfnt.UnitsPerEm())
	scaleMat := Matrix{a: baseLinear.a * invUpem, b: baseLinear.b * invUpem, c: baseLinear.c * invUpem, d: baseLinear.d * invUpem}
	cKey := svgCompactGlyphKey{
		digest: fontDigest,
		glyph:  gid,
		prec:   uint8(prec),
		a:      normFloatBits(scaleMat.a),
		b:      normFloatBits(scaleMat.b),
		c:      normFloatBits(scaleMat.c),
		d:      normFloatBits(scaleMat.d),
	}
	glyphCache := v.renderer.svgCompactGlyphs()
	entry, hit := glyphCache.get(cKey)
	decodedLocal := false
	if !hit {
		if gid >= sfnt.NumGlyphs() {
			return true, fmt.Errorf("invalid glyph or size")
		}
		b := &v.directGlyphBuilder
		b.reset(scaleMat, fscale)
		b.recordRaw = true
		if err := sfnt.outlines.Path(b, gid, 1.0); err != nil {
			return true, err
		}
		if b.open {
			b.ops = append(b.ops, svgQuantOp{verb: GeometryClose})
			b.open = false
		}
		decodedLocal = true
		var cost int
		if !b.invalid && len(b.ops) == 0 {
			entry, cost = svgCompactGlyphEntry{valid: true}, 64
		} else if b.invalid || !b.hasPoint || len(b.ops) < 4 {
			entry, cost = svgCompactGlyphEntry{valid: false}, 64
		} else {
			var cursor svgPathCursor
			dBuf := appendCompactSVGGeomOps(v.pathData[:0], b.ops, prec, scale, &cursor)
			v.pathData = dBuf
			if len(dBuf) < 32 {
				entry, cost = svgCompactGlyphEntry{valid: false}, 64
			} else {
				fbox := Box{X: b.minX, Y: b.minY, W: b.maxX - b.minX, H: b.maxY - b.minY}
				dStr := string(dBuf)
				entry, cost = svgCompactGlyphEntry{d: dStr, fbox: fbox, valid: true}, len(dStr)+96
			}
		}
		glyphCache.put(cKey, entry, cost)
	}
	emitDecodedInline := func() (bool, error) {
		if !decodedLocal || emLinear != baseLinear {
			return false, nil
		}
		b := &v.directGlyphBuilder
		if b.invalid || !b.hasPoint || len(b.ops) == 0 {
			return false, nil
		}
		rawIdx := 0
		var ibox svgIntBox
		hasIBox := false
		quantPoint := func() (int64, int64, bool) {
			if rawIdx+1 >= len(b.rawXY) {
				return 0, 0, false
			}
			px := b.rawXY[rawIdx] + x
			py := b.rawXY[rawIdx+1] + y
			rawIdx += 2
			qx, qy, ok := svgQuantizeXY(px, py, fscale)
			if !ok {
				return 0, 0, false
			}
			if !hasIBox {
				ibox = svgIntBox{minX: qx, minY: qy, maxX: qx, maxY: qy}
				hasIBox = true
			} else {
				if qx < ibox.minX {
					ibox.minX = qx
				}
				if qx > ibox.maxX {
					ibox.maxX = qx
				}
				if qy < ibox.minY {
					ibox.minY = qy
				}
				if qy > ibox.maxY {
					ibox.maxY = qy
				}
			}
			return qx, qy, true
		}
		for i := range b.ops {
			switch b.ops[i].verb {
			case GeometryMove, GeometryLine:
				qx, qy, ok := quantPoint()
				if !ok {
					return false, nil
				}
				b.ops[i].x, b.ops[i].y = qx, qy
			case GeometryQuad:
				c1x, c1y, ok1 := quantPoint()
				qx, qy, ok2 := quantPoint()
				if !ok1 || !ok2 {
					return false, nil
				}
				b.ops[i].c1x, b.ops[i].c1y = c1x, c1y
				b.ops[i].x, b.ops[i].y = qx, qy
			case GeometryCubic:
				c1x, c1y, ok1 := quantPoint()
				c2x, c2y, ok2 := quantPoint()
				qx, qy, ok3 := quantPoint()
				if !ok1 || !ok2 || !ok3 {
					return false, nil
				}
				b.ops[i].c1x, b.ops[i].c1y = c1x, c1y
				b.ops[i].c2x, b.ops[i].c2y = c2x, c2y
				b.ops[i].x, b.ops[i].y = qx, qy
			}
		}
		if !hasIBox || rawIdx != len(b.rawXY) {
			return false, nil
		}
		fbox := Box{X: b.minX + x, Y: b.minY + y, W: b.maxX - b.minX, H: b.maxY - b.minY}
		var effClip *GeometryPath
		if rc != nil && !rc.none() && !(rc.hasRect && fbox.X >= rc.rect.X-1e-6 && fbox.Y >= rc.rect.Y-1e-6 && fbox.X+fbox.W <= rc.rect.X+rc.rect.W+1e-6 && fbox.Y+fbox.H <= rc.rect.Y+rc.rect.H+1e-6) {
			effClip = rc.materialize()
		}
		return true, v.writeSolidQuantPath(nil, Matrix{}, false, b.ops, ibox, len(b.ops), true, c, false, effClip, false)
	}
	if !entry.valid {
		if v.directGlyphDefs == nil {
			v.directGlyphDefs = make(map[svgEMGlyphKey]svgDirectGlyphDef)
		}
		v.directGlyphDefs[emKey] = svgDirectGlyphDef{valid: false}
		return emitDecodedInline()
	}
	if entry.d == "" {
		if v.directGlyphDefs == nil {
			v.directGlyphDefs = make(map[svgEMGlyphKey]svgDirectGlyphDef)
		}
		v.directGlyphDefs[emKey] = svgDirectGlyphDef{valid: true}
		return true, nil
	}
	if (freq-1)*len(entry.d) < freq*24+16 {
		if v.directGlyphDefs == nil {
			v.directGlyphDefs = make(map[svgEMGlyphKey]svgDirectGlyphDef)
		}
		v.directGlyphDefs[emKey] = svgDirectGlyphDef{valid: false}
		return emitDecodedInline()
	}
	defID, err := v.registerReusableGlyphDefForKey(emKey, true, nil, entry.d)
	if err != nil {
		return true, err
	}
	def := svgDirectGlyphDef{defID: defID, baseLinear: baseLinear, baseInv: baseInv, fbox: entry.fbox, valid: true}
	if v.directGlyphDefs == nil {
		v.directGlyphDefs = make(map[svgEMGlyphKey]svgDirectGlyphDef)
	}
	v.directGlyphDefs[emKey] = def
	return emitUse(def)
}

// writeDirectQuantGlyph 通过svgDirectGlyphBuilder单遍缩放量化输出低频字形，避免先建GeometryPath再二次遍历
// 入参: prepared 已准备字体, sfnt SFNT度量, gid 字形编号, emLinear 含字号线性矩阵, x/y 页面基线坐标, fscale 定点缩放倍率, c 填充色, rc 已解析裁剪
// 返回: error 字形解析或写入错误
func (v *svgPageVisitor) writeDirectQuantGlyph(prepared *PreparedFont, sfnt sfntFontMetrics, gid uint16, emLinear Matrix, x, y, fscale float64, c color.RGBA, rc *resolvedClip) error {
	if gid >= sfnt.NumGlyphs() {
		return fmt.Errorf("invalid glyph or size")
	}
	invUpem := 1 / float64(sfnt.UnitsPerEm())
	mat := Matrix{a: emLinear.a * invUpem, b: emLinear.b * invUpem, c: emLinear.c * invUpem, d: emLinear.d * invUpem, e: x, f: y}
	b := &v.directGlyphBuilder
	b.reset(mat, fscale)
	if err := sfnt.outlines.Path(b, gid, 1.0); err != nil {
		return err
	}
	if b.open {
		b.ops = append(b.ops, svgQuantOp{verb: GeometryClose})
		b.open = false
	}
	if !b.invalid && len(b.ops) == 0 {
		return nil
	}
	if !b.invalid && b.hasPoint {
		ibox := svgIntBox{minX: b.minQX, minY: b.minQY, maxX: b.maxQX, maxY: b.maxQY}
		fbox := Box{X: b.minX, Y: b.minY, W: b.maxX - b.minX, H: b.maxY - b.minY}
		var effClip *GeometryPath
		if rc != nil && !rc.none() && !(rc.hasRect && fbox.X >= rc.rect.X-1e-6 && fbox.Y >= rc.rect.Y-1e-6 && fbox.X+fbox.W <= rc.rect.X+rc.rect.W+1e-6 && fbox.Y+fbox.H <= rc.rect.Y+rc.rect.H+1e-6) {
			effClip = rc.materialize()
		}
		return v.writeSolidQuantPath(nil, Matrix{}, false, b.ops, ibox, len(b.ops), true, c, false, effClip, false)
	}
	emPath, err := v.preparedOutlineEMSingle(prepared, sfnt, gid)
	if err != nil || len(emPath) == 0 {
		return err
	}
	emTransform := Matrix{a: emLinear.a, b: emLinear.b, c: emLinear.c, d: emLinear.d, e: x, f: y}
	var effClip *GeometryPath
	if rc != nil && !rc.none() {
		effClip = rc.materialize()
	}
	return v.writeSolidQuantPath(emPath, emTransform, true, nil, svgIntBox{}, 0, false, c, false, effClip, false)
}

// writeReusableGlyphEMResolved 基于单位EM空间轮廓免segArena输出同字号零变换且跨字号复用的<defs><path>与<use>，完全在矩形裁剪内时零裁剪物化
// 入参: emKey 页内字形去重键, emPath 单位EM字形轮廓, emLinear 含字号线性变换矩阵, x/y 基线页面坐标, c 填充颜色, rc 已解析裁剪
// 返回: bool 是否已由去重路径输出, error 渲染或写入错误
func (v *svgPageVisitor) writeReusableGlyphEMResolved(emKey svgEMGlyphKey, emPath GeometryPath, emLinear Matrix, x, y float64, c color.RGBA, rc *resolvedClip) (bool, error) {
	prec, scale := svgPrecisionScale(v.precision)
	fscale := float64(scale)
	simplifyEMClip := func() *GeometryPath {
		if rc == nil || rc.none() {
			return nil
		}
		if rc.hasRect {
			m := Matrix{a: emLinear.a, b: emLinear.b, c: emLinear.c, d: emLinear.d, e: x, f: y}
			if svgPathTransformedInsideRect(emPath, m, rc.rect) {
				return nil
			}
		}
		return rc.materialize()
	}
	if def, ok := v.glyphDefs[emKey]; ok {
		useMat, qux, quy, isIdentity, okMat := svgPrepareRelativeGlyphTransform(emLinear, def.baseLinear, def.baseInv, x, y, fscale)
		if !okMat {
			return false, nil
		}
		return true, v.writeGlyphUseMatrix(def.defID, qux, quy, prec, scale, useMat, isIdentity, c, simplifyEMClip())
	}
	if v.glyphPrescan[emKey] < 2 {
		count := v.glyphSeen[emKey]
		if count < 1 {
			if v.glyphSeen == nil {
				v.glyphSeen = make(map[svgEMGlyphKey]uint8)
			}
			v.glyphSeen[emKey] = count + 1
			return false, nil
		}
	}
	baseLinear, baseInv, okBase := svgRoundLinear6(emLinear)
	if !okBase {
		return false, nil
	}
	useMat, qux, quy, isIdentity, okMat := svgPrepareRelativeGlyphTransform(emLinear, baseLinear, baseInv, x, y, fscale)
	if !okMat {
		return false, nil
	}
	qOps, _, _, _, compactOK := svgInspectTransformedGeomPath(emPath, baseLinear, fscale, v.qOps)
	v.qOps = qOps
	if !compactOK {
		return false, nil
	}
	var cursor svgPathCursor
	dBuf := appendCompactSVGGeomOps(v.pathData[:0], qOps, prec, scale, &cursor)
	v.pathData = dBuf
	if len(dBuf) < 56 {
		return false, nil
	}
	defID, err := v.registerReusableGlyphDefForKey(emKey, true, dBuf, "")
	if err != nil {
		return true, err
	}
	if v.glyphDefs == nil {
		v.glyphDefs = make(map[svgEMGlyphKey]svgEMGlyphDef)
	}
	v.glyphDefs[emKey] = svgEMGlyphDef{defID: defID, baseLinear: baseLinear, baseInv: baseInv}
	return true, v.writeGlyphUseMatrix(defID, qux, quy, prec, scale, useMat, isIdentity, c, simplifyEMClip())
}

// glyphFontKeyID 将字体摘要或指针映射为紧凑页内字体序号以缩小字形去重键体积
// 入参: digest 字体SHA-256摘要, ptr 无摘要时的字体指针
// 返回: uint32 页内唯一字体序号
func (v *svgPageVisitor) glyphFontKeyID(digest [32]byte, ptr *PreparedFont) uint32 {
	if digest != ([32]byte{}) {
		if v.glyphFontIDs == nil {
			v.glyphFontIDs = make(map[[32]byte]uint32)
		}
		if id, ok := v.glyphFontIDs[digest]; ok {
			return id
		}
		v.glyphFontSeq++
		v.glyphFontIDs[digest] = v.glyphFontSeq
		return v.glyphFontSeq
	}
	if v.glyphFontPtrIDs == nil {
		v.glyphFontPtrIDs = make(map[*PreparedFont]uint32)
	}
	if id, ok := v.glyphFontPtrIDs[ptr]; ok {
		return id
	}
	v.glyphFontSeq++
	v.glyphFontPtrIDs[ptr] = v.glyphFontSeq
	return v.glyphFontSeq
}

// writeReusableGlyph 对回退路径中同线性矩阵且页内复现的高频长轮廓字形复用<defs><path>与<use>
// 入参: key 预构字形去重键, g 定位字形, c 填充颜色, clip 可选裁剪路径
// 返回: bool 是否已由去重路径输出, error 渲染或写入错误
func (v *svgPageVisitor) writeReusableGlyph(key svgGlyphBodyKey, g PositionedGlyph, c color.RGBA, clip *GeometryPath) (bool, error) {
	prec, scale := svgPrecisionScale(v.precision)
	fscale := float64(scale)
	if defID, ok := v.fallbackGlyphDefs[key]; ok {
		qx, qy, okXY := svgQuantizeXY(g.x, g.y, fscale)
		if !okXY {
			return false, nil
		}
		effClip := v.simplifyClip(g.Path, clip)
		return true, v.writeGlyphUse(defID, qx, qy, prec, scale, c, effClip)
	}
	emKey := svgEMGlyphKey{fontID: key.fontID, glyphID: key.glyphID, flags: key.flags}
	if v.glyphPrescan[emKey] < 2 {
		count := v.fallbackGlyphSeen[key]
		if count < 1 {
			if v.fallbackGlyphSeen == nil {
				v.fallbackGlyphSeen = make(map[svgGlyphBodyKey]uint8)
			}
			v.fallbackGlyphSeen[key] = count + 1
			return false, nil
		}
	}
	qx, qy, okXY := svgQuantizeXY(g.x, g.y, fscale)
	if !okXY {
		return false, nil
	}
	closed := geometryClose(g.Path)
	qOps, compactOK := svgInspectShiftedGeomPath(closed, g.x, g.y, fscale, v.qOps)
	v.qOps = qOps
	if !compactOK {
		return false, nil
	}
	var cursor svgPathCursor
	dBuf := appendCompactSVGGeomOps(v.pathData[:0], qOps, prec, scale, &cursor)
	v.pathData = dBuf
	if len(dBuf) < 56 {
		return false, nil
	}
	defID, err := v.registerReusableGlyphDefForKey(emKey, true, dBuf, "")
	if err != nil {
		return true, err
	}
	if v.fallbackGlyphDefs == nil {
		v.fallbackGlyphDefs = make(map[svgGlyphBodyKey]string)
	}
	v.fallbackGlyphDefs[key] = defID
	effClip := v.simplifyClip(g.Path, clip)
	return true, v.writeGlyphUse(defID, qx, qy, prec, scale, c, effClip)
}

// writeGlyphUse 零分配写出页面单位矩阵复用字形的<use>元素及可选裁剪与填充属性
// 入参: defID 字形定义标识, qx 量化横坐标, qy 量化纵坐标, prec 小数位数, scale 定点缩放倍率, c 填充颜色, clip 可选裁剪
// 返回: error 写入错误
func (v *svgPageVisitor) writeGlyphUse(defID string, qx, qy int64, prec int, scale int64, c color.RGBA, clip *GeometryPath) error {
	return v.writeGlyphUseMatrix(defID, qx, qy, prec, scale, IdentityMatrix(), true, c, clip)
}

// writeGlyphUseMatrix 零分配写出复用字形的<use>元素，同色同裁剪不透明场景与pendingPath合流而不打断合并流
// 入参: defID 字形定义标识, qx 量化横坐标, qy 量化纵坐标, prec 小数位数, scale 定点缩放倍率, useMat 局部单位变换矩阵, isIdentity 是否单位矩阵, c 填充颜色, clip 可选裁剪
// 返回: error 写入错误
func (v *svgPageVisitor) writeGlyphUseMatrix(defID string, qx, qy int64, prec int, scale int64, useMat Matrix, isIdentity bool, c color.RGBA, clip *GeometryPath) error {
	v.pathCount++
	if v.pathCount&127 == 0 && v.ctx != nil {
		if err := v.ctx.Err(); err != nil {
			v.err = err
			return err
		}
	}
	if v.err != nil {
		return v.err
	}
	var clipID string
	if clip != nil {
		var err error
		clipID, err = v.ensureClipDef(clip)
		if err != nil {
			return err
		}
	}
	appendUseTag := func(buf []byte) []byte {
		buf = append(buf, `<use`...)
		if qx != 0 {
			buf = append(buf, ` x="`...)
			buf = appendSVGCoord(buf, qx, prec, scale, false)
			buf = append(buf, '"')
		}
		if qy != 0 {
			buf = append(buf, ` y="`...)
			buf = appendSVGCoord(buf, qy, prec, scale, false)
			buf = append(buf, '"')
		}
		buf = append(buf, ` href="`...)
		buf = append(buf, '#')
		buf = append(buf, defID...)
		return append(buf, `"/>`...)
	}
	if v.pendingHasPath && v.pendingFill == c && v.pendingClipID == clipID && c.A == 255 && len(v.pendingUses) < 8192 && (!v.pendingUseHasMat || (v.pendingUseIsIdentity == isIdentity && (isIdentity || v.pendingUseMat == useMat))) {
		v.pendingUses = appendUseTag(v.pendingUses)
		v.pendingUseHasMat = true
		v.pendingUseIsIdentity = isIdentity
		v.pendingUseMat = useMat
		return v.err
	}
	v.flushPendingPathOnly()
	if v.err != nil {
		return v.err
	}
	if v.styleGroupDepth > 0 && (v.styleGroupClip != clipID || !v.styleGroupHasFill || v.styleGroupFill != c) {
		v.flushPendingUseRow()
	}
	v.ensureStyleGroup(clipID, c, true)
	if v.err != nil {
		return v.err
	}
	if !isIdentity && (!v.glyphMatGroupOpen || v.glyphMatGroup != useMat) {
		v.flushPendingUseRow()
	}
	v.ensureGlyphMatGroup(useMat, isIdentity)
	if v.err != nil {
		return v.err
	}
	if qy != 0 {
		if v.useRowActive && v.useRowY == qy && v.useRowPrec == prec && v.useRowScale == scale && len(v.useRowItems) < 512 {
			v.useRowItems = append(v.useRowItems, svgPendingUseItem{qx: qx, defID: defID})
			return v.err
		}
		v.flushPendingUseRow()
		if v.err != nil {
			return v.err
		}
		v.useRowActive = true
		v.useRowY = qy
		v.useRowPrec = prec
		v.useRowScale = scale
		v.useRowItems = append(v.useRowItems[:0], svgPendingUseItem{qx: qx, defID: defID})
		return v.err
	}
	v.flushPendingUseRow()
	if v.err != nil {
		return v.err
	}
	buf := appendUseTag(v.scratch[:0])
	v.scratch = buf
	_, v.err = v.writer.Write(buf)
	v.checkSpill()
	return v.err
}

// drawImageObject 将图像对象与可选边框输出为SVG元素
// 入参: object 图像对象, state 继承状态
// 返回: error 渲染或写入错误
func (v *svgPageVisitor) drawImageObject(object ImageObject, state RenderState) error {
	if v.ctx != nil {
		if err := v.ctx.Err(); err != nil {
			return err
		}
	}
	if object.Visible != nil && !*object.Visible || object.Alpha != nil && *object.Alpha == 0 {
		return nil
	}
	box, _ := ParseBox(object.Boundary)
	local := NewMatrix(object.CTM)
	if object.CTM == "" {
		local = Matrix{a: box.W, d: box.H}
	}
	matrix, _ := renderObjectMatrix(object.Boundary, local, state)
	rc, err := v.renderer.resolveObjectClip(object.Clips, object.Boundary, local, state)
	if err != nil {
		return err
	}
	var border PathObject
	hasBorder := object.Border != nil
	if hasBorder {
		border = imageBorderObject(object, box)
		if border.LineWidth == 0 {
			hasBorder = false
		}
	}
	useGroup := hasBorder && object.Alpha != nil && clampColor(*object.Alpha) < 255
	imgAlpha := object.Alpha
	if useGroup {
		if v.BeginTransparencyGroup(uint8(clampColor(*object.Alpha))) {
			defer v.EndTransparencyGroup()
			imgAlpha = nil
			border.Alpha = nil
		}
	}
	if !rc.empty {
		var clip *GeometryPath
		if !rc.none() {
			imgBox := matrix.TransformBox(Box{W: 1, H: 1})
			if !(rc.hasRect && boxContainsBoxTol(rc.rect, imgBox, 1e-4)) {
				clip = rc.materialize()
			}
		}
		idxKey, hasIdxKey := v.buildImageIndexKey(object, imgAlpha, matrix)
		handledImage := false
		if hasIdxKey && v.externalImages && v.hasKnownResources() && v.renderer != nil && v.renderer.compression.ImageDPI() == 0 {
			if entry, hit := v.renderer.svgImageIndex().get(idxKey); hit && entry.width > 0 && entry.height > 0 && v.isKnownResource(entry.name) {
				placed := matrix.Multiply(Matrix{a: 1 / float64(entry.width), d: 1 / float64(entry.height)})
				if err := v.writeKnownExternalImage(entry, placed, clip); err != nil {
					return err
				}
				handledImage = true
			}
		}
		if !handledImage {
			img, _, _, err := v.renderer.imageObjectWithEffects(object, imgAlpha)
			if err != nil {
				return err
			}
			if v.ctx != nil {
				if err := v.ctx.Err(); err != nil {
					return err
				}
			}
			bounds := img.Bounds()
			if !bounds.Empty() {
				placed := matrix.Multiply(Matrix{a: 1 / float64(bounds.Dx()), d: 1 / float64(bounds.Dy())})
				if err := v.writeImageWithIndex(img, placed, clip, idxKey, hasIdxKey); err != nil {
					return err
				}
			}
		}
	}
	if hasBorder {
		borderClip, err := v.renderer.imageBorderClip(object.Clips, object.Boundary, local, state)
		if err != nil {
			return err
		}
		origin, _ := renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
		border.Boundary = ""
		return v.drawPathObject(border, RenderState{Parent: &origin, BoundaryInCTM: true, Clip: borderClip})
	}
	return nil
}

// fillGeometry 输出单条填充路径，根据画刷类型选择合并纯色、原生渐变、网格采样或底纹平铺
// 入参: path 页面路径, paint 画刷, evenOdd 是否奇偶填充, clip 可选裁剪, patMatrix 底纹矩阵, shdMatrix 渐变矩阵
// 返回: error 渲染或写入错误
func (v *svgPageVisitor) fillGeometry(path GeometryPath, paint Paint, evenOdd bool, clip *GeometryPath, patMatrix, shdMatrix Matrix) error {
	return v.fillGeometryOpts(path, paint, evenOdd, clip, patMatrix, shdMatrix, true)
}

// fillGeometryOpts 输出单条填充路径并按参数决定纯色路径是否启用通用形状去重
// 入参: path 页面路径, paint 画刷, evenOdd 是否奇偶填充, clip 可选裁剪, patMatrix 底纹矩阵, shdMatrix 渐变矩阵, allowShapeReuse 是否允许通用形状去重
// 返回: error 渲染或写入错误
func (v *svgPageVisitor) fillGeometryOpts(path GeometryPath, paint Paint, evenOdd bool, clip *GeometryPath, patMatrix, shdMatrix Matrix, allowShapeReuse bool) error {
	if len(path) == 0 || !paintVisible(paint) {
		return nil
	}
	if clip != nil && len(*clip) == 0 {
		return nil
	}
	path = geometryClose(path)
	effClip := v.simplifyClip(path, clip)
	switch paint.Kind {
	case PaintSolid:
		return v.writeSolidPathOpts(path, paint.Color, evenOdd, effClip, allowShapeReuse)
	case PaintPattern:
		return v.fillPattern(path, evenOdd, effClip, paint.Pattern, patMatrix)
	case PaintLinear, PaintRadial:
		return v.fillGradient(path, paint, evenOdd, effClip, shdMatrix)
	case PaintMesh:
		return v.fillRasterizedShading(path, paint, evenOdd, effClip, shdMatrix)
	default:
		return nil
	}
}

// strokeGeometry 输出描边路径，纯色常规描边优先使用原生SVG stroke属性，复杂样式展开为填充轮廓
// 入参: path 页面路径, paint 描边画刷, options 描边样式, clip 可选裁剪, patMatrix 底纹矩阵, shdMatrix 渐变矩阵
// 返回: error 渲染或写入错误
func (v *svgPageVisitor) strokeGeometry(path GeometryPath, paint Paint, options StrokeOptions, clip *GeometryPath, patMatrix, shdMatrix Matrix) error {
	if len(path) == 0 || !paintVisible(paint) {
		return nil
	}
	if clip != nil && len(*clip) == 0 {
		return nil
	}
	if err := validateStrokeOptions(options); err != nil {
		return err
	}
	if paint.Kind == PaintSolid && !slices.Contains(options.Dashes, 0) {
		if options.Cap != "Round" || !hasPointSubpath(path) {
			return v.writeNativeStrokePath(path, paint.Color, options, simplifyStrokeGeometryClip(path, options, clip, 1e-6))
		}
	}
	outline, err := v.geometry.Stroke(path, options)
	if err != nil {
		return err
	}
	return v.fillGeometry(outline, paint, false, clip, patMatrix, shdMatrix)
}

// simplifyClip 检测裁剪路径是否完整包含目标路径，包含时返回nil以省略冗余clipPath
// 入参: path 目标路径, clip 可选裁剪路径
// 返回: *GeometryPath 化简后的裁剪路径
func (v *svgPageVisitor) simplifyClip(path GeometryPath, clip *GeometryPath) *GeometryPath {
	if clip == nil || len(*clip) == 0 {
		return clip
	}
	if rect, ok := geometryRectangleBounds(*clip); ok {
		if pb, err := path.Bounds(); err == nil {
			if pb.X >= rect.X-1e-6 && pb.Y >= rect.Y-1e-6 && pb.X+pb.W <= rect.X+rect.W+1e-6 && pb.Y+pb.H <= rect.Y+rect.H+1e-6 {
				return nil
			}
		}
	}
	return clip
}

// ensureClipDef 去重注册原生SVG非零规则裁剪路径定义并返回有效ID，矩形裁剪走零SHA-256快查
// 入参: clip 页面裁剪路径
// 返回: string 裁剪路径标识, error 编码或写入错误
func (v *svgPageVisitor) ensureClipDef(clip *GeometryPath) (string, error) {
	return v.ensureClipDefWithRule(clip, false)
}

// ensureClipDefWithRule 按指定填充规则去重注册原生SVG裁剪路径定义并返回有效ID
// 入参: clip 页面裁剪路径, evenOdd 是否使用奇偶裁剪规则
// 返回: string 裁剪路径标识, error 编码或写入错误
func (v *svgPageVisitor) ensureClipDefWithRule(clip *GeometryPath, evenOdd bool) (string, error) {
	rect, isRect := Box{}, false
	if !evenOdd {
		rect, isRect = geometryRectangleBounds(*clip)
		if isRect && v.clipRects != nil {
			if id, ok := v.clipRects[rect]; ok {
				return id, nil
			}
		}
	}
	var clipBytes []byte
	var err error
	prec, scale := svgPrecisionScale(v.precision)
	var clipOpsBuf [32]svgQuantOp
	qOps, _, _, compactOK := svgInspectGeomPath(*clip, float64(scale), clipOpsBuf[:0])
	if compactOK {
		var cursor svgPathCursor
		clipBytes = appendCompactSVGGeomOps(v.defBuf[:0], qOps, prec, scale, &cursor)
	}
	if len(clipBytes) == 0 {
		clipBytes, err = appendGeometryPathSVG(v.defBuf[:0], *clip)
	}
	v.defBuf = clipBytes
	if err != nil || len(clipBytes) == 0 {
		return "", err
	}
	h1, h2 := svgHash128Bytes(clipBytes)
	cKey := svgClipHashKey{h1: h1, h2: h2, length: len(clipBytes), evenOdd: evenOdd}
	if v.clipDefsByKey != nil {
		if existing, ok := v.clipDefsByKey[cKey]; ok {
			if isRect {
				if v.clipRects == nil {
					v.clipRects = make(map[Box]string)
				}
				v.clipRects[rect] = existing
			}
			return existing, nil
		}
	}
	var clipID string
	if !v.collectClips {
		clipID = v.nextDefID('c')
	} else {
		var sum [16]byte
		binary.LittleEndian.PutUint64(sum[0:8], h1)
		binary.LittleEndian.PutUint64(sum[8:16], h2)
		if evenOdd {
			sum[0] ^= 0xa5
		}
		var idBuf [48]byte
		idSlice := append(idBuf[:0], "ofdgo-clip-"...)
		for _, b := range sum[:8] {
			idSlice = append(idSlice, svgHexDigits[b>>4], svgHexDigits[b&0xf])
		}
		clipID = string(idSlice)
	}
	if v.clipDefsByKey == nil {
		v.clipDefsByKey = make(map[svgClipHashKey]string, 8)
	}
	v.clipDefsByKey[cKey] = clipID
	if !v.seen[clipID] {
		v.seen[clipID] = true
		if v.collectClips {
			v.clipDefs = append(v.clipDefs, svgClipDef{id: clipID, path: string(clipBytes), evenOdd: evenOdd})
		} else {
			out := append(v.scratch[:0], `<clipPath id="`...)
			out = append(out, clipID...)
			if evenOdd {
				out = append(out, `"><path clip-rule="evenodd" d="`...)
			} else {
				out = append(out, `"><path d="`...)
			}
			out = append(out, clipBytes...)
			out = append(out, `"/></clipPath>`...)
			v.scratch = out
			if err := v.writeDefElement(out); err != nil {
				return "", err
			}
		}
	}
	if isRect {
		if v.clipRects == nil {
			v.clipRects = make(map[Box]string)
		}
		v.clipRects[rect] = clipID
	}
	return clipID, nil
}

// writeSolidPath 输出纯色填充路径并按合并策略合并相邻无裁剪或同裁剪的同色路径
// 入参: path 页面路径, c 预乘颜色, evenOdd 是否奇偶填充, clip 可选裁剪
// 返回: error 写入错误
func (v *svgPageVisitor) writeSolidPath(path GeometryPath, c color.RGBA, evenOdd bool, clip *GeometryPath) error {
	return v.writeSolidPathOpts(path, c, evenOdd, clip, true)
}

// writeSolidPathOpts 输出纯色填充路径并按参数控制是否尝试通用矢量形状去重
// 入参: path 页面路径, c 预乘颜色, evenOdd 是否奇偶填充, clip 可选裁剪, allowShapeReuse 是否允许通用形状去重
// 返回: error 写入错误
func (v *svgPageVisitor) writeSolidPathOpts(path GeometryPath, c color.RGBA, evenOdd bool, clip *GeometryPath, allowShapeReuse bool) error {
	if v.err != nil || len(path) == 0 || c.A == 0 {
		return v.err
	}
	_, scale := svgPrecisionScale(v.precision)
	qOps, box, ops, compactOK := svgInspectGeomPath(path, float64(scale), v.qOps)
	v.qOps = qOps
	return v.writeSolidQuantPath(path, Matrix{}, false, qOps, box, ops, compactOK, c, evenOdd, clip, allowShapeReuse)
}

// preparePendingSolidPath 按当前合并策略准备待合并纯色路径缓冲，必要时刷新已有批次并写入新路径头
// 入参: box 量化包围盒, ops 指令数, scale 定点缩放倍率, c 预乘颜色, clip 可选裁剪
// 返回: error 裁剪注册错误
func (v *svgPageVisitor) preparePendingSolidPath(box svgIntBox, ops int, scale int64, c color.RGBA, clip *GeometryPath) error {
	var clipID string
	if clip != nil {
		var err error
		clipID, err = v.ensureClipDef(clip)
		if err != nil {
			return err
		}
	}
	if v.pendingHasStroke {
		v.flushPendingStrokePath()
		if v.err != nil {
			return v.err
		}
	}
	opt := v.pathMerge
	isMicro := ops <= 6 && box.maxX-box.minX <= 2*scale && box.maxY-box.minY <= 2*scale
	if opt.Mode == SVGPathMergeFull {
		if v.pendingHasPath {
			canMerge := v.pendingFill == c && v.pendingClipID == clipID && v.pendingRowBox.disjoint(box) && (!v.pendingHasUnion || v.pendingUnionBox.disjoint(box))
			if !canMerge {
				v.flushPendingPath()
			}
		}
		if v.pendingHasPath {
			if box.minY >= v.pendingRowBox.maxY || box.maxY <= v.pendingRowBox.minY {
				if v.pendingHasUnion {
					v.pendingUnionBox = v.pendingUnionBox.union(v.pendingRowBox)
				} else {
					v.pendingUnionBox = v.pendingRowBox
					v.pendingHasUnion = true
				}
				v.pendingRowBox = box
			} else {
				v.pendingRowBox = v.pendingRowBox.union(box)
			}
			return nil
		}
	} else {
		maxExtentQ := int64(math.MaxInt64 / 2)
		if scaledExtent := opt.MaxExtent * float64(scale); scaledExtent < float64(maxExtentQ) {
			maxExtentQ = int64(math.Round(scaledExtent))
		}
		if v.pendingHasPath {
			sameRow := !(box.minY >= v.pendingRowBox.maxY || box.maxY <= v.pendingRowBox.minY)
			nearNeighbor := false
			if !sameRow {
				gapY := int64(0)
				if box.minY >= v.pendingRowBox.maxY {
					gapY = box.minY - v.pendingRowBox.maxY
				} else if v.pendingRowBox.minY >= box.maxY {
					gapY = v.pendingRowBox.minY - box.maxY
				}
				gapX := int64(0)
				if box.minX >= v.pendingRowBox.maxX {
					gapX = box.minX - v.pendingRowBox.maxX
				} else if v.pendingRowBox.minX >= box.maxX {
					gapX = v.pendingRowBox.minX - box.maxX
				}
				if isMicro && v.pendingMicroGrid {
					nearNeighbor = gapY <= scale+scale/2 && gapX <= scale+scale/2
				} else if ops <= 12 {
					nearNeighbor = gapY <= 2*scale && gapX <= maxExtentQ
				}
			}
			joined := v.pendingRowBox.union(box)
			if v.pendingHasUnion {
				joined = joined.union(v.pendingUnionBox)
			}
			disjointOK := v.pendingRowBox.disjoint(box) && (!v.pendingHasUnion || v.pendingUnionBox.disjoint(box))
			canMerge := v.pendingFill == c && v.pendingClipID == clipID && (sameRow || nearNeighbor) && disjointOK && joined.maxX-joined.minX <= maxExtentQ && joined.maxY-joined.minY <= maxExtentQ && v.pendingOps+ops <= opt.MaxOps && len(v.pendingPath) < opt.MaxBytes
			if !canMerge {
				if v.pendingFill == c && v.pendingClipID == clipID && (clipID != "" || !(c.A == 255 && c.R == 0 && c.G == 0 && c.B == 0)) {
					v.ensureStyleGroup(clipID, c, true)
					v.flushPendingPathOnly()
				} else {
					v.flushPendingPath()
				}
			} else {
				if !sameRow {
					if v.pendingHasUnion {
						v.pendingUnionBox = v.pendingUnionBox.union(v.pendingRowBox)
					} else {
						v.pendingUnionBox = v.pendingRowBox
						v.pendingHasUnion = true
					}
					v.pendingRowBox = box
				} else {
					v.pendingRowBox = v.pendingRowBox.union(box)
				}
				v.pendingOps += ops
				v.pendingMicroGrid = v.pendingMicroGrid && isMicro
				return nil
			}
		}
	}
	if v.styleGroupDepth > 0 && (v.styleGroupClip != clipID || !v.styleGroupHasFill || v.styleGroupFill != c) {
		v.closeStyleGroup()
	}
	v.pendingPath = append(v.pendingPath[:0], `<path d="`...)
	v.pendingFill = c
	v.pendingClipID = clipID
	v.pendingRowBox = box
	v.pendingHasUnion = false
	v.pendingHasPath = true
	v.pendingMicroGrid = isMicro
	v.pendingOps = 0
	if opt.Mode != SVGPathMergeFull {
		v.pendingOps = ops
	}
	v.pendingCursor = svgPathCursor{}
	return nil
}

// writeSolidCachedGlyph 复用预编码的字形相对路径片段并按合并策略快速写出纯色填充路径
// 入参: entry 预编码字形片段, qx 量化基线X, qy 量化基线Y, prec 小数位数, scale 定点缩放倍率, c 预乘颜色, clip 可选裁剪
// 返回: error 写入错误
func (v *svgPageVisitor) writeSolidCachedGlyph(entry svgCachedGlyphBody, qx, qy int64, prec int, scale int64, c color.RGBA, clip *GeometryPath) error {
	if v.err != nil || c.A == 0 {
		return v.err
	}
	v.pathCount++
	if v.pathCount&127 == 0 && v.ctx != nil {
		if err := v.ctx.Err(); err != nil {
			v.err = err
			return err
		}
	}
	relBody := v.glyphBodyArena[entry.off : entry.off+entry.length]
	sx, sy := qx+entry.startX, qy+entry.startY
	if v.pathMerge.Mode != SVGPathMergeOff && c.A == 255 {
		box := svgIntBox{minX: entry.box.minX + qx, minY: entry.box.minY + qy, maxX: entry.box.maxX + qx, maxY: entry.box.maxY + qy}
		if err := v.preparePendingSolidPath(box, entry.ops, scale, c, clip); err != nil {
			return err
		}
		if !v.pendingCursor.hasPath {
			v.pendingPath = append(v.pendingPath, 'M')
			v.pendingPath = appendSVGCoord(v.pendingPath, sx, prec, scale, false)
			v.pendingPath = appendSVGCoord(v.pendingPath, sy, prec, scale, true)
		} else {
			v.pendingPath = append(v.pendingPath, 'm')
			v.pendingPath = appendSVGCoord(v.pendingPath, sx-v.pendingCursor.curX, prec, scale, false)
			v.pendingPath = appendSVGCoord(v.pendingPath, sy-v.pendingCursor.curY, prec, scale, true)
		}
		v.pendingPath = append(v.pendingPath, relBody...)
		ex, ey := qx+entry.endX, qy+entry.endY
		v.pendingCursor = svgPathCursor{curX: ex, curY: ey, startX: ex, startY: ey, hasPath: true}
		return v.err
	}
	v.flushPendingPath()
	if v.err != nil {
		return v.err
	}
	var clipID string
	if clip != nil {
		var err error
		clipID, err = v.ensureClipDef(clip)
		if err != nil {
			return err
		}
	}
	output := v.pathData[:0]
	if clipID != "" {
		output = append(output, `<g clip-path="url(#`...)
		output = append(output, clipID...)
		output = append(output, `)">`...)
	}
	output = append(output, `<path d="M`...)
	output = appendSVGCoord(output, sx, prec, scale, false)
	output = appendSVGCoord(output, sy, prec, scale, true)
	output = append(output, relBody...)
	output = append(output, '"')
	output = appendSVGFillAttr(output, c)
	output = append(output, '/', '>')
	if clipID != "" {
		output = append(output, `</g>`...)
	}
	_, v.err = v.writer.Write(output)
	v.pathData = output
	v.checkSpill()
	return v.err
}

// writeSolidQuantPath 消费已量化路径指令并按合并策略输出纯色SVG填充路径，仅在非紧凑坐标回退时按需物化变换路径
// 入参: srcPath 原始路径, srcMatrix 可选仿射矩阵, hasMatrix 是否需在回退路径应用srcMatrix, qOps 量化指令切片, box 量化包围盒, ops 指令数, compactOK 是否支持紧凑序列化, c 预乘颜色, evenOdd 是否奇偶填充, clip 可选裁剪, allowShapeReuse 是否允许通用形状去重
// 返回: error 写入错误
func (v *svgPageVisitor) writeSolidQuantPath(srcPath GeometryPath, srcMatrix Matrix, hasMatrix bool, qOps []svgQuantOp, box svgIntBox, ops int, compactOK bool, c color.RGBA, evenOdd bool, clip *GeometryPath, allowShapeReuse bool) error {
	if v.err != nil || (len(srcPath) == 0 && (!compactOK || len(qOps) == 0)) || c.A == 0 {
		return v.err
	}
	v.pathCount++
	if v.pathCount&127 == 0 && v.ctx != nil {
		if err := v.ctx.Err(); err != nil {
			v.err = err
			return err
		}
	}
	prec, scale := svgPrecisionScale(v.precision)
	if !v.mergeGlyphPaths && allowShapeReuse && !v.collectClips && compactOK && ops >= 20 {
		if handled, err := v.tryWriteReusableShape(qOps, box, prec, scale, c, evenOdd, clip); handled || err != nil {
			return err
		}
	}
	if compactOK && v.pathMerge.Mode != SVGPathMergeOff && c.A == 255 && !evenOdd {
		if err := v.preparePendingSolidPath(box, ops, scale, c, clip); err != nil {
			return err
		}
		v.pendingPath = appendCompactSVGGeomOps(v.pendingPath, qOps, prec, scale, &v.pendingCursor)
		return v.err
	}
	v.flushPendingPath()
	if v.err != nil {
		return v.err
	}
	if !v.mergeGlyphPaths && allowShapeReuse && !v.collectClips && compactOK && ops >= 10 && ops < 20 {
		if handled, err := v.tryWriteReusableShape(qOps, box, prec, scale, c, evenOdd, clip); handled || err != nil {
			return err
		}
	}
	var clipID string
	if clip != nil {
		var err error
		clipID, err = v.ensureClipDef(clip)
		if err != nil {
			return err
		}
	}
	output := v.pathData[:0]
	if clipID != "" {
		output = append(output, `<g clip-path="url(#`...)
		output = append(output, clipID...)
		output = append(output, `)">`...)
	}
	output = append(output, `<path d="`...)
	if compactOK {
		var cursor svgPathCursor
		output = appendCompactSVGGeomOps(output, qOps, prec, scale, &cursor)
	} else {
		path := srcPath
		if hasMatrix {
			var err error
			path, err = v.geometry.Transform(geometryClose(srcPath), srcMatrix)
			if err != nil {
				v.err = err
				return err
			}
		}
		var err error
		output, err = appendGeometryPathSVG(output, path)
		if err != nil {
			v.err = err
			return err
		}
	}
	output = append(output, '"')
	output = appendSVGFillAttr(output, c)
	if evenOdd {
		output = append(output, ` fill-rule="evenodd"`...)
	}
	output = append(output, '/', '>')
	if clipID != "" {
		output = append(output, `</g>`...)
	}
	_, v.err = v.writer.Write(output)
	v.pathData = output
	v.checkSpill()
	return v.err
}

// tryWriteReusableShape 将页内重复出现的局部矢量轮廓归零去重并聚合进defs以use复用
// 入参: qOps 量化路径指令, box 量化包围盒, prec 小数位数, scale 定点缩放倍率, c 填充颜色, evenOdd 是否奇偶填充, clip 可选裁剪
// 返回: bool 是否已由use复用写出, error 写入错误
func (v *svgPageVisitor) tryWriteReusableShape(qOps []svgQuantOp, box svgIntBox, prec int, scale int64, c color.RGBA, evenOdd bool, clip *GeometryPath) (bool, error) {
	ox, oy := box.minX, box.minY
	hash := hashSVGQuantOps128(qOps, ox, oy, prec)
	defID, defined := v.shapeDefs[hash]
	if defined {
		if defID == "" {
			return false, nil
		}
	} else {
		if _, seen := v.shapeSeen[hash]; !seen {
			if v.shapeSeen == nil {
				v.shapeSeen = make(map[[2]uint64]struct{})
			}
			v.shapeSeen[hash] = struct{}{}
			return false, nil
		}
		dBuf := v.pathData[:0]
		var cursor svgPathCursor
		for i, op := range qOps {
			switch op.verb {
			case GeometryMove, GeometryLine:
				qOps[i].x -= ox
				qOps[i].y -= oy
			case GeometryQuad:
				qOps[i].c1x -= ox
				qOps[i].c1y -= oy
				qOps[i].x -= ox
				qOps[i].y -= oy
			case GeometryCubic:
				qOps[i].c1x -= ox
				qOps[i].c1y -= oy
				qOps[i].c2x -= ox
				qOps[i].c2y -= oy
				qOps[i].x -= ox
				qOps[i].y -= oy
			}
		}
		dBuf = appendCompactSVGGeomOps(dBuf, qOps, prec, scale, &cursor)
		for i, op := range qOps {
			switch op.verb {
			case GeometryMove, GeometryLine:
				qOps[i].x += ox
				qOps[i].y += oy
			case GeometryQuad:
				qOps[i].c1x += ox
				qOps[i].c1y += oy
				qOps[i].x += ox
				qOps[i].y += oy
			case GeometryCubic:
				qOps[i].c1x += ox
				qOps[i].c1y += oy
				qOps[i].c2x += ox
				qOps[i].c2y += oy
				qOps[i].x += ox
				qOps[i].y += oy
			}
		}
		v.pathData = dBuf
		if len(dBuf) < 88 {
			if v.shapeDefs == nil {
				v.shapeDefs = make(map[[2]uint64]string)
			}
			v.shapeDefs[hash] = ""
			return false, nil
		}
		v.hasSVGDefs = true
		defID = v.nextDefID('s')
		dbuf := append(v.defBuf[:0], `<path id="`...)
		dbuf = append(dbuf, defID...)
		dbuf = append(dbuf, `" d="`...)
		dbuf = append(dbuf, dBuf...)
		dbuf = append(dbuf, `"/>`...)
		v.defBuf = dbuf
		if err := v.writeDefElement(dbuf); err != nil {
			return true, err
		}
		if v.shapeDefs == nil {
			v.shapeDefs = make(map[[2]uint64]string)
		}
		v.shapeDefs[hash] = defID
	}
	v.flushPendingPath()
	if v.err != nil {
		return true, v.err
	}
	var clipID string
	if clip != nil {
		var err error
		clipID, err = v.ensureClipDef(clip)
		if err != nil {
			return true, err
		}
	}
	buf := v.scratch[:0]
	if clipID != "" {
		buf = append(buf, `<g clip-path="url(#`...)
		buf = append(buf, clipID...)
		buf = append(buf, `)">`...)
	}
	buf = append(buf, `<use`...)
	if ox != 0 {
		buf = append(buf, ` x="`...)
		buf = appendSVGCoord(buf, ox, prec, scale, false)
		buf = append(buf, '"')
	}
	if oy != 0 {
		buf = append(buf, ` y="`...)
		buf = appendSVGCoord(buf, oy, prec, scale, false)
		buf = append(buf, '"')
	}
	buf = append(buf, ` href="`...)
	buf = append(buf, '#')
	buf = append(buf, defID...)
	buf = append(buf, '"')
	buf = appendSVGFillAttr(buf, c)
	if evenOdd {
		buf = append(buf, ` fill-rule="evenodd"`...)
	}
	buf = append(buf, '/', '>')
	if clipID != "" {
		buf = append(buf, `</g>`...)
	}
	v.scratch = buf
	_, v.err = v.writer.Write(buf)
	v.checkSpill()
	return true, v.err
}

// writeNativeStrokeQuantPath 直接消费已量化路径指令输出纯色原生SVG描边元素，零GeometryPath分配
// 入参: qOps 量化路径指令, c 描边颜色, options 描边选项, clip 可选裁剪
// 返回: error 写入错误
func (v *svgPageVisitor) writeNativeStrokeQuantPath(qOps []svgQuantOp, c color.RGBA, options StrokeOptions, clip *GeometryPath) error {
	return v.writeNativeStrokePathCore(nil, qOps, true, c, options, clip)
}

// writeNativeStrokePath 输出纯色原生SVG描边元素，省略默认属性以保持输出紧凑
// 入参: path 页面路径, c 描边颜色, options 描边选项, clip 可选裁剪
// 返回: error 写入错误
func (v *svgPageVisitor) writeNativeStrokePath(path GeometryPath, c color.RGBA, options StrokeOptions, clip *GeometryPath) error {
	_, scale := svgPrecisionScale(v.precision)
	qOps, _, _, compactOK := svgInspectGeomPath(path, float64(scale), v.qOps)
	v.qOps = qOps
	return v.writeNativeStrokePathCore(path, qOps, compactOK, c, options, clip)
}

// writeNativeStrokePathCore 按紧凑量化路径或原始几何路径写出纯色原生SVG描边并复用合并状态
// 入参: path 可选回退原始路径, qOps 量化路径指令, compactOK 是否支持紧凑输出, c 描边颜色, options 描边选项, clip 可选裁剪
// 返回: error 写入错误
func (v *svgPageVisitor) writeNativeStrokePathCore(path GeometryPath, qOps []svgQuantOp, compactOK bool, c color.RGBA, options StrokeOptions, clip *GeometryPath) error {
	var clipID string
	if clip != nil {
		var err error
		clipID, err = v.ensureClipDef(clip)
		if err != nil {
			return err
		}
	}
	prec, scale := svgPrecisionScale(v.precision)
	canMergeStroke := (!v.hasObjects || v.suppressObjects > 0) && v.pathMerge.Mode != SVGPathMergeOff && c.A == 255 && len(options.Dashes) == 0 && compactOK && len(qOps) > 0 && len(qOps) <= 16 && qOps[0].verb == GeometryMove
	if canMergeStroke {
		ml := options.MiterLimit
		if !finite(ml) || ml < 1 {
			ml = defaultMiterLimit
		}
		key := svgStrokeMergeKey{color: c, width: options.Width, cap: options.Cap, join: options.Join, miterLimit: ml, clipID: clipID}
		if v.pendingHasPath {
			v.flushPendingPathOnly()
		}
		if v.styleGroupDepth > 0 {
			v.closeStyleGroup()
		}
		if v.err != nil {
			return v.err
		}
		exceedsBudget := false
		if v.pathMerge.Mode == SVGPathMergeAuto {
			strokeMaxOps := 128
			strokeMaxBytes := 4096
			if v.pathMerge.MaxOps > 0 {
				strokeMaxOps = v.pathMerge.MaxOps
			}
			if v.pathMerge.MaxBytes > 0 {
				strokeMaxBytes = v.pathMerge.MaxBytes
			}
			exceedsBudget = v.pendingStrokeOps+len(qOps) > strokeMaxOps || len(v.pendingStrokePath) >= strokeMaxBytes
		}
		if v.pendingHasStroke && (v.pendingStrokeKey != key || exceedsBudget) {
			v.flushPendingStrokePath()
			if v.err != nil {
				return v.err
			}
		}
		if !v.pendingHasStroke {
			out := v.pendingStrokePath[:0]
			if clipID != "" {
				out = append(out, `<g clip-path="url(#`...)
				out = append(out, clipID...)
				out = append(out, `)">`...)
			}
			out = append(out, `<path d="`...)
			v.pendingStrokeCursor = svgPathCursor{}
			out = appendCompactSVGGeomOps(out, qOps, prec, scale, &v.pendingStrokeCursor)
			v.pendingStrokePath = out
			v.pendingStrokeKey = key
			v.pendingStrokeOps = len(qOps)
			v.pendingHasStroke = true
			return nil
		}
		v.pendingStrokePath = appendCompactSVGGeomOps(v.pendingStrokePath, qOps, prec, scale, &v.pendingStrokeCursor)
		v.pendingStrokeOps += len(qOps)
		return nil
	}
	v.flushPendingPath()
	if v.err != nil {
		return v.err
	}
	output := v.pathData[:0]
	if clipID != "" {
		output = append(output, `<g clip-path="url(#`...)
		output = append(output, clipID...)
		output = append(output, `)">`...)
	}
	output = append(output, `<path d="`...)
	if compactOK {
		var cursor svgPathCursor
		output = appendCompactSVGGeomOps(output, qOps, prec, scale, &cursor)
	} else {
		var err error
		output, err = appendGeometryPathSVG(output, path)
		if err != nil {
			v.err = err
			return err
		}
	}
	output = append(output, `" fill="none"`...)
	output = appendSVGStrokeAttr(output, c)
	output = append(output, ` stroke-width="`...)
	output = appendOFDNumber(output, options.Width)
	output = append(output, '"')
	switch options.Cap {
	case "Round":
		output = append(output, ` stroke-linecap="round"`...)
	case "Square":
		output = append(output, ` stroke-linecap="square"`...)
	}
	switch options.Join {
	case "Round":
		output = append(output, ` stroke-linejoin="round"`...)
	case "Bevel":
		output = append(output, ` stroke-linejoin="bevel"`...)
	default:
		ml := options.MiterLimit
		if !finite(ml) || ml < 1 {
			ml = defaultMiterLimit
		}
		if ml != 4 {
			output = append(output, ` stroke-miterlimit="`...)
			output = appendOFDNumber(output, ml)
			output = append(output, '"')
		}
	}
	if len(options.Dashes) > 0 {
		off, dashes := normalizeDashPattern(options.DashOffset, options.Dashes)
		if len(dashes) > 0 {
			output = append(output, ` stroke-dasharray="`...)
			for i, d := range dashes {
				if i > 0 {
					output = append(output, ' ')
				}
				output = appendOFDNumber(output, d)
			}
			output = append(output, '"')
			if off != 0 {
				output = append(output, ` stroke-dashoffset="`...)
				output = appendOFDNumber(output, off)
				output = append(output, '"')
			}
		}
	}
	output = append(output, '/', '>')
	if clipID != "" {
		output = append(output, `</g>`...)
	}
	_, v.err = v.writer.Write(output)
	v.pathData = output
	v.checkSpill()
	return v.err
}

// fillGradient 输出SVG原生线性或径向渐变并按完整参数哈希去重，支持周期、椭圆变换与截断裁剪，仅将SVG规范不可表达的渐变回退光栅化
// 入参: path 填充路径, paint 渐变画刷, evenOdd 是否奇偶填充, clip 可选裁剪, shdMatrix 渐变变换矩阵
// 返回: error 渲染或写入错误
func (v *svgPageVisitor) fillGradient(path GeometryPath, paint Paint, evenOdd bool, clip *GeometryPath, shdMatrix Matrix) error {
	s := paint.Gradient
	if s == nil || len(s.Stops) == 0 {
		return nil
	}
	extend, _ := strconv.Atoi(s.Extend)
	if s.Extend == "" {
		extend = 3
	}
	if s.Sample != nil || extend < 0 || extend > 3 || !svgGradientCanStraightInterp(s.Stops) {
		return v.fillRasterizedShading(path, paint, evenOdd, clip, shdMatrix)
	}
	if s.MapType != "" && s.MapType != "Direct" && s.MapType != "Repeat" && s.MapType != "Reflect" {
		return v.fillRasterizedShading(path, paint, evenOdd, clip, shdMatrix)
	}
	isCyclic := s.MapType == "Repeat" || s.MapType == "Reflect"
	origLen := math.Hypot(s.End.X-s.Start.X, s.End.Y-s.Start.Y)
	period := 1.0
	if isCyclic && s.MapUnit > 0 && origLen > 1e-9 {
		period = s.MapUnit / origLen
		if !finite(period) || period <= 1e-6 {
			return v.fillRasterizedShading(path, paint, evenOdd, clip, shdMatrix)
		}
	}
	effStart, effEnd := s.Start, s.End
	effR0, effR1 := s.StartRadius, s.EndRadius
	effMat := shdMatrix
	var extClip *GeometryPath
	extClipEvenOdd := false
	if paint.Kind == PaintLinear {
		dx, dy := s.End.X-s.Start.X, s.End.Y-s.Start.Y
		if math.Hypot(dx, dy) <= 1e-9 {
			return v.fillRasterizedShading(path, paint, evenOdd, clip, shdMatrix)
		}
		if extend != 3 {
			invShd, ok := shdMatrix.Invert()
			if !ok {
				return v.fillRasterizedShading(path, paint, evenOdd, clip, shdMatrix)
			}
			axis := Matrix{a: dx, b: dy, c: -dy, d: dx, e: s.Start.X, f: s.Start.Y}
			invAxis, ok := axis.Invert()
			if !ok {
				return v.fillRasterizedShading(path, paint, evenOdd, clip, shdMatrix)
			}
			pb, err := v.geometry.Bounds(path)
			if err != nil {
				return err
			}
			ab := invAxis.TransformBox(invShd.TransformBox(pb))
			tMin, tMax := ab.X, ab.X+ab.W
			clipped := false
			if extend&1 == 0 && tMin < 0 {
				tMin = 0
				clipped = true
			}
			if extend&2 == 0 && tMax > 1 {
				tMax = 1
				clipped = true
			}
			if tMax <= tMin {
				return nil
			}
			if clipped {
				padY := max(ab.H*0.05, 1.0)
				band := geometryRectangle(Box{X: tMin, Y: ab.Y - padY, W: tMax - tMin, H: ab.H + padY*2})
				bandPage, err := v.geometry.Transform(band, shdMatrix.Multiply(axis))
				if err != nil {
					return err
				}
				extClip = &bandPage
			}
		}
		if isCyclic && math.Abs(period-1) > 1e-6 {
			effEnd = Point{X: s.Start.X + dx*period, Y: s.Start.Y + dy*period}
		}
	} else {
		if s.Eccentricity > 0 && s.Eccentricity < 1 {
			angle := s.Angle * math.Pi / 180
			view := TranslationMatrix(s.Start.X, s.Start.Y).
				Multiply(Matrix{a: math.Cos(angle), b: math.Sin(angle), c: -math.Sin(angle), d: math.Cos(angle)}).
				Multiply(Matrix{a: 1, d: math.Sqrt(1 - s.Eccentricity*s.Eccentricity)}).
				Multiply(TranslationMatrix(-s.Start.X, -s.Start.Y))
			invView, ok := view.Invert()
			if !ok {
				return v.fillRasterizedShading(path, paint, evenOdd, clip, shdMatrix)
			}
			effEnd.X, effEnd.Y = invView.Transform(effEnd.X, effEnd.Y)
			effMat = effMat.Multiply(view)
		} else if s.Eccentricity != 0 {
			return v.fillRasterizedShading(path, paint, evenOdd, clip, shdMatrix)
		}
		if math.Hypot(effEnd.X-effStart.X, effEnd.Y-effStart.Y) >= math.Abs(effR1-effR0)-1e-9 {
			return v.fillRasterizedShading(path, paint, evenOdd, clip, shdMatrix)
		}
		origEnd, origR0, origR1 := effEnd, effR0, effR1
		if isCyclic && math.Abs(period-1) > 1e-6 {
			scaledR1 := effR0 + (effR1-effR0)*period
			if !finite(scaledR1) || scaledR1 < 0 || (effR0 > 0 && scaledR1 <= effR0) {
				return v.fillRasterizedShading(path, paint, evenOdd, clip, shdMatrix)
			}
			effEnd = Point{X: effStart.X + (effEnd.X-effStart.X)*period, Y: effStart.Y + (effEnd.Y-effStart.Y)*period}
			effR1 = scaledR1
		}
		if extend != 3 {
			inner, outer, rInner, rOuter, normExt := effStart, origEnd, origR0, origR1, extend
			if rOuter < rInner {
				inner, outer, rInner, rOuter = outer, inner, rOuter, rInner
				normExt = (normExt&1)<<1 | (normExt&2)>>1
			}
			needOuter := normExt&2 == 0
			needInner := normExt&1 == 0 && rInner > 0
			if needOuter || needInner {
				var clipGeom GeometryPath
				if needOuter {
					outerPath, err := svgCircleCurvePath(v.geometry, outer, rOuter, effMat)
					if err != nil {
						return err
					}
					clipGeom = append(clipGeom, outerPath...)
				} else {
					pb, err := v.geometry.Bounds(path)
					if err != nil {
						return err
					}
					clipGeom = append(clipGeom, geometryRectangle(Box{X: pb.X - 1, Y: pb.Y - 1, W: pb.W + 2, H: pb.H + 2})...)
				}
				if needInner {
					innerPath, err := svgCircleCurvePath(v.geometry, inner, rInner, effMat)
					if err != nil {
						return err
					}
					clipGeom = append(clipGeom, innerPath...)
					extClipEvenOdd = true
				}
				extClip = &clipGeom
			}
		}
	}
	v.flushPendingPath()
	if v.err != nil {
		return v.err
	}
	stops := s.Stops
	body := v.defBuf[:0]
	var tagOpen string
	if paint.Kind == PaintLinear {
		tagOpen = `<linearGradient`
		body = append(body, tagOpen...)
		body = append(body, ` gradientUnits="userSpaceOnUse" x1="`...)
		body = appendOFDNumber(body, effStart.X)
		body = append(body, `" y1="`...)
		body = appendOFDNumber(body, effStart.Y)
		body = append(body, `" x2="`...)
		body = appendOFDNumber(body, effEnd.X)
		body = append(body, `" y2="`...)
		body = appendOFDNumber(body, effEnd.Y)
		body = append(body, '"')
	} else {
		tagOpen = `<radialGradient`
		fx, fy, fr := effStart.X, effStart.Y, effR0
		cx, cy, r := effEnd.X, effEnd.Y, effR1
		if fr > r {
			fx, fy, fr, cx, cy, r = cx, cy, r, fx, fy, fr
			rev := make([]ColorStop, len(stops))
			for i, st := range stops {
				rev[len(stops)-1-i] = ColorStop{Offset: clampUnit(1 - st.Offset), Color: st.Color}
			}
			stops = rev
		}
		body = append(body, tagOpen...)
		body = append(body, ` gradientUnits="userSpaceOnUse" cx="`...)
		body = appendOFDNumber(body, cx)
		body = append(body, `" cy="`...)
		body = appendOFDNumber(body, cy)
		body = append(body, `" r="`...)
		body = appendOFDNumber(body, r)
		body = append(body, `" fx="`...)
		body = appendOFDNumber(body, fx)
		body = append(body, `" fy="`...)
		body = appendOFDNumber(body, fy)
		body = append(body, '"')
		if fr > 0 {
			body = append(body, ` fr="`...)
			body = appendOFDNumber(body, fr)
			body = append(body, '"')
		}
	}
	if effMat != IdentityMatrix() {
		body = append(body, ` gradientTransform="matrix(`...)
		body = appendMatrix(body, effMat)
		body = append(body, `)"`...)
	}
	switch s.MapType {
	case "Repeat":
		body = append(body, ` spreadMethod="repeat"`...)
	case "Reflect":
		body = append(body, ` spreadMethod="reflect"`...)
	}
	body = append(body, '>')
	for _, stop := range stops {
		body = append(body, `<stop offset="`...)
		body = appendOFDNumber(body, stop.Offset)
		body = append(body, `" stop-color="`...)
		var op float64
		body, op = appendSVGColorHex(body, stop.Color)
		body = append(body, '"')
		if op < 1 {
			body = append(body, ` stop-opacity="`...)
			body = appendSVGOpacity(body, op)
			body = append(body, '"')
		}
		body = append(body, '/', '>')
	}
	if paint.Kind == PaintLinear {
		body = append(body, `</linearGradient>`...)
	} else {
		body = append(body, `</radialGradient>`...)
	}
	v.defBuf = body
	if v.hashSeed == (maphash.Seed{}) {
		v.hashSeed = maphash.MakeSeed()
	}
	sum := maphash.Bytes(v.hashSeed, body)
	v.hasSVGDefs = true
	gradID := ""
	exists := false
	for _, item := range v.gradDefs[sum] {
		if bytes.Equal(item.data, body) {
			gradID = item.id
			exists = true
			break
		}
	}
	if !exists {
		gradID = v.nextDefID('d')
		out := append(v.scratch[:0], tagOpen...)
		out = append(out, ` id="`...)
		out = append(out, gradID...)
		out = append(out, '"')
		out = append(out, body[len(tagOpen):]...)
		v.scratch = out
		if err := v.writeDefElement(out); err != nil {
			return err
		}
		if v.gradDefs == nil {
			v.gradDefs = make(map[uint64][]svgBytesDefEntry)
		}
		v.gradDefs[sum] = append(v.gradDefs[sum], svgBytesDefEntry{data: bytes.Clone(body), id: gradID})
	}
	var clipID string
	if clip != nil {
		var err error
		clipID, err = v.ensureClipDef(clip)
		if err != nil {
			return err
		}
	}
	var extClipID string
	if extClip != nil {
		var err error
		extClipID, err = v.ensureClipDefWithRule(extClip, extClipEvenOdd)
		if err != nil {
			return err
		}
	}
	output := v.pathData[:0]
	if clipID != "" {
		output = append(output, `<g clip-path="url(#`...)
		output = append(output, clipID...)
		output = append(output, `)">`...)
	}
	if extClipID != "" {
		output = append(output, `<g clip-path="url(#`...)
		output = append(output, extClipID...)
		output = append(output, `)">`...)
	}
	output = append(output, `<path d="`...)
	var err error
	output, err = appendGeometryPathSVG(output, path)
	if err != nil {
		v.err = err
		return err
	}
	output = append(output, `" fill="url(#`...)
	output = append(output, gradID...)
	output = append(output, `)"`...)
	if evenOdd {
		output = append(output, ` fill-rule="evenodd"`...)
	}
	output = append(output, '/', '>')
	if extClipID != "" {
		output = append(output, `</g>`...)
	}
	if clipID != "" {
		output = append(output, `</g>`...)
	}
	v.pathData = output
	_, v.err = v.writer.Write(output)
	return v.err
}

// fillRasterizedShading 使用光栅后端将复杂渐变或网格局部采样为紧致图像并附带原生矢量裁剪输出
// 入参: path 填充路径, paint 渐变或网格画刷, evenOdd 是否奇偶填充, clip 可选裁剪, shdMatrix 渐变矩阵
// 返回: error 渲染或写入错误
func (v *svgPageVisitor) fillRasterizedShading(path GeometryPath, paint Paint, evenOdd bool, clip *GeometryPath, shdMatrix Matrix) error {
	if v.ctx != nil {
		if err := v.ctx.Err(); err != nil {
			return err
		}
	}
	backend := v.renderer.internalRasterBackend()
	if backend == nil {
		return fmt.Errorf("svg shading raster: %w", ErrBackendUnavailable)
	}
	workPath := path
	if clip != nil {
		var err error
		if evenOdd {
			workPath, err = v.geometry.Normalize(workPath, true)
			if err != nil {
				return err
			}
			evenOdd = false
		}
		workPath, err = clipGeometry(v.geometry, workPath, clip)
		if err != nil || len(workPath) == 0 {
			return err
		}
	}
	box, err := v.geometry.Bounds(workPath)
	if err != nil || !rasterPositive(box.W) || !rasterPositive(box.H) {
		return err
	}
	dpi := max(v.renderer.dpi, 96.0)
	maxSide := 2048.0
	if wPx, hPx := box.W*dpi/25.4, box.H*dpi/25.4; wPx > maxSide || hPx > maxSide {
		dpi *= maxSide / max(wPx, hPx)
	}
	shift := TranslationMatrix(-box.X, -box.Y)
	localPath, err := v.geometry.Transform(workPath, shift)
	if err != nil {
		return err
	}
	compiler := &semanticCompiler{renderer: v.renderer, geometry: v.geometry, page: &RasterPage{Width: box.W, Height: box.H, DPI: dpi}}
	if err := compiler.command(localPath, paint, evenOdd, nil, shift.Multiply(shdMatrix), nil); err != nil {
		return err
	}
	img, err := backend.Render(v.ctx, compiler.page)
	if err != nil {
		return err
	}
	bounds := img.Bounds()
	if bounds.Empty() {
		return nil
	}
	m := TranslationMatrix(box.X, box.Y).Multiply(Matrix{a: box.W / float64(bounds.Dx()), d: box.H / float64(bounds.Dy())})
	return v.writeImage(img, m, nil)
}

// fillPattern 在裁剪路径内展开OFD底纹单元并输出为SVG分组，常规多瓷砖底纹通过<defs><g>与<use>复用
// 入参: path 填充区域, evenOdd 是否奇偶规则, clip 可选外层裁剪, pattern 底纹定义, object 对象原点矩阵
// 返回: error 渲染或写入错误
func (v *svgPageVisitor) fillPattern(path GeometryPath, evenOdd bool, clip *GeometryPath, pattern *PatternPaint, object Matrix) error {
	if pattern == nil || pattern.Width <= 0 || pattern.Height <= 0 || pattern.CellContent.empty() {
		return nil
	}
	if v.pattern && pattern.RelativeTo == "Page" && v.buildingPatternDef {
		v.patternPageRelative = true
		return nil
	}
	if v.patternReferences[pattern.Pattern] {
		return nil
	}
	xstep, ystep := pattern.XStep, pattern.YStep
	if xstep <= 0 {
		xstep = pattern.Width
	}
	if ystep <= 0 {
		ystep = pattern.Height
	}
	if xstep <= 0 || ystep <= 0 {
		return fmt.Errorf("invalid pattern cell size")
	}
	area := path
	var err error
	if evenOdd {
		area, err = v.geometry.Normalize(area, true)
		if err != nil {
			return err
		}
	}
	if clip != nil {
		area, err = clipGeometry(v.geometry, area, clip)
		if err != nil || len(area) == 0 {
			return err
		}
	}
	matrix := NewMatrix(pattern.CTM)
	if pattern.RelativeTo != "Page" {
		matrix = object.Multiply(matrix)
	} else if v.patternPage != nil {
		matrix = v.patternPage.Multiply(matrix)
	}
	inverse, ok := matrix.Invert()
	if !ok {
		return fmt.Errorf("invalid pattern transform")
	}
	box, err := v.geometry.Bounds(area)
	if err != nil {
		return err
	}
	box = inverse.TransformBox(box)
	startXF := math.Floor((box.X-pattern.Width)/xstep) - 1
	endXF := math.Ceil((box.X+box.W)/xstep) + 1
	startYF := math.Floor((box.Y-pattern.Height)/ystep) - 1
	endYF := math.Ceil((box.Y+box.H)/ystep) + 1
	if !patternTileBoundsValid(startXF, endXF, startYF, endYF) {
		return fmt.Errorf("invalid pattern bounds")
	}
	countX, countY := endXF-startXF+1, endYF-startYF+1
	if countX <= 0 || countY <= 0 {
		return nil
	}
	if !finite(countX * countY) {
		return fmt.Errorf("invalid pattern bounds")
	}
	patternAlpha := fillAlphaByte(pattern.Alpha)
	if patternAlpha == 0 {
		return nil
	}
	var clipID string
	ensurePatternClip := func() (string, error) {
		if clipID != "" {
			return clipID, nil
		}
		var cErr error
		clipID, cErr = v.ensureClipDef(&area)
		return clipID, cErr
	}
	v.flushPendingPath()
	if v.err != nil {
		return v.err
	}
	if v.patternReferences == nil {
		v.patternReferences = make(map[*Pattern]bool)
	}
	v.patternReferences[pattern.Pattern] = true
	prevPattern := v.pattern
	v.pattern = true
	v.beginSuppressObjects()
	defer func() {
		v.endSuppressObjects()
		v.pattern = prevPattern
		delete(v.patternReferences, pattern.Pattern)
	}()
	cellClip := geometryRectangle(Box{W: pattern.Width, H: pattern.Height})
	colScale0, colScale1 := math.Hypot(matrix.a, matrix.b), math.Hypot(matrix.c, matrix.d)
	matScale := max(colScale0, colScale1)
	minScale := min(colScale0, colScale1)
	compressDPI := 0
	if v.renderer != nil {
		compressDPI = v.renderer.compression.ImageDPI()
	}
	if countX*countY >= 2 && !v.collectClips && minScale >= 0.05 && matScale <= 1000 && patternCellCanUseDefs(v.renderer, pattern, compressDPI) {
		vPrec, _ := svgPrecisionScale(v.precision)
		cellPrec := vPrec
		if matScale > 1 {
			cellPrec = min(6, cellPrec+int(math.Ceil(math.Log10(matScale))))
		}
		var subDirectDefs map[svgEMGlyphKey]svgDirectGlyphDef
		var subGlyphDefs map[svgEMGlyphKey]svgEMGlyphDef
		if cellPrec == vPrec {
			subDirectDefs = v.directGlyphDefs
			subGlyphDefs = v.glyphDefs
		}
		cellBuf := acquireSVGBytesBuf()
		defer releaseSVGBytesBuf(cellBuf)
		sub := acquireSVGVisitor()
		sub.ctx = v.ctx
		sub.renderer = v.renderer
		sub.geometry = v.geometry
		sub.writer = cellBuf
		sub.defsWriter = v.defsOut()
		sub.defsAgg = v.defsAgg
		sub.width = pattern.Width
		sub.height = pattern.Height
		sub.images = v.images
		sub.imageNames = v.imageNames
		sub.externalImages = v.externalImages
		sub.transparentEdges = v.transparentEdges
		sub.seen = v.seen
		sub.glyphFragSeen = v.glyphFragSeen
		sub.clipRects = v.clipRects
		sub.clipDefsByKey = v.clipDefsByKey
		sub.hashSeed = v.hashSeed
		sub.gradDefs = v.gradDefs
		sub.embeddedImgDefs = v.embeddedImgDefs
		sub.embeddedImgPtrs = v.embeddedImgPtrs
		sub.largeImgSeen = v.largeImgSeen
		sub.glyphFontIDs = v.glyphFontIDs
		sub.glyphFontPtrIDs = v.glyphFontPtrIDs
		sub.glyphFontSeq = v.glyphFontSeq
		sub.glyphPrescan = v.glyphPrescan
		if cellPrec == vPrec {
			sub.prescanGlyphDefID = v.prescanGlyphDefID
		}
		sub.directGlyphDefs = subDirectDefs
		sub.glyphSeen = v.glyphSeen
		sub.glyphDefs = subGlyphDefs
		sub.shapeSeen = v.shapeSeen
		sub.shapeDefs = v.shapeDefs
		sub.suppressObjects = 1
		sub.buildingPatternDef = true
		sub.defSeq = v.defSeq
		if v.glyphDefSeq == nil {
			glyphSeq := 0
			v.glyphDefSeq = &glyphSeq
		}
		sub.glyphDefSeq = v.glyphDefSeq
		sub.pathMerge = v.pathMerge
		sub.knownResource = v.knownResource
		sub.readOnlyResources = v.readOnlyResources
		sub.imageURLPrefix = v.imageURLPrefix
		sub.escapedImageURLPrefix = v.escapedImageURLPrefix
		sub.mergeGlyphPaths = v.mergeGlyphPaths
		sub.idPrefix = v.idPrefix
		sub.escapedIDPrefix = v.escapedIDPrefix
		sub.precision = cellPrec
		sub.pattern = true
		sub.patternReferences = v.patternReferences
		sub.patternPage = v.patternPage
		defer func() {
			v.images = sub.images
			v.imageNames = sub.imageNames
			v.transparentEdges = sub.transparentEdges
			v.seen = sub.seen
			v.glyphFragSeen = sub.glyphFragSeen
			v.clipRects = sub.clipRects
			v.clipDefsByKey = sub.clipDefsByKey
			v.hashSeed = sub.hashSeed
			v.gradDefs = sub.gradDefs
			v.embeddedImgDefs = sub.embeddedImgDefs
			v.embeddedImgPtrs = sub.embeddedImgPtrs
			v.largeImgSeen = sub.largeImgSeen
			v.glyphFontIDs = sub.glyphFontIDs
			v.glyphFontPtrIDs = sub.glyphFontPtrIDs
			v.glyphFontSeq = sub.glyphFontSeq
			if cellPrec == vPrec {
				v.directGlyphDefs = sub.directGlyphDefs
				v.glyphDefs = sub.glyphDefs
			}
			v.glyphSeen = sub.glyphSeen
			v.shapeSeen = sub.shapeSeen
			v.shapeDefs = sub.shapeDefs
			v.hasSVGDefs = v.hasSVGDefs || sub.hasSVGDefs
			sub.images = nil
			sub.imageNames = nil
			sub.transparentEdges = nil
			sub.seen = nil
			sub.glyphFragSeen = nil
			sub.clipRects = nil
			sub.clipDefsByKey = nil
			sub.gradDefs = nil
			sub.embeddedImgDefs = nil
			sub.embeddedImgPtrs = nil
			sub.largeImgSeen = nil
			sub.glyphFontIDs = nil
			sub.glyphFontPtrIDs = nil
			sub.glyphPrescan = nil
			sub.prescanGlyphDefID = nil
			sub.glyphDefSeq = nil
			if cellPrec == vPrec {
				sub.directGlyphDefs = nil
				sub.glyphDefs = nil
			}
			sub.glyphSeen = nil
			sub.shapeSeen = nil
			sub.shapeDefs = nil
			sub.patternReferences = nil
			releaseSVGVisitor(sub)
		}()
		identity := IdentityMatrix()
		var subErr error
		for obj := range pattern.CellContent.objects() {
			copyObj := obj
			if err := v.renderer.WalkObjectContext(v.ctx, &copyObj, RenderState{Parent: &identity, BoundaryInCTM: true, Clip: &cellClip}, sub); err != nil {
				subErr = err
				break
			}
			if sub.patternPageRelative {
				break
			}
		}
		if subErr == nil && !sub.patternPageRelative {
			sub.flushPendingPath()
			subErr = sub.err
		}
		if subErr != nil {
			return subErr
		}
		if !sub.patternPageRelative {
			if cellBuf.Len() == 0 {
				return nil
			}
			v.hasSVGDefs = true
			v.flushPendingPath()
			if pattern.Width <= xstep+1e-6 && pattern.Height <= ystep+1e-6 {
				cols, rows := 1, 1
				switch pattern.ReflectMethod {
				case "Column":
					cols = 2
				case "Row":
					rows = 2
				case "RowAndColumn":
					cols, rows = 2, 2
				}
				superW, superH := float64(cols)*xstep, float64(rows)*ystep
				var tileGroupID string
				if cols > 1 || rows > 1 {
					tileGroupID = v.nextDefID('p')
					gbuf := append(v.defBuf[:0], `<g id="`...)
					gbuf = append(gbuf, tileGroupID...)
					gbuf = append(gbuf, `">`...)
					gbuf = append(gbuf, cellBuf.Bytes()...)
					gbuf = append(gbuf, `</g>`...)
					v.defBuf = gbuf
					if err := v.writeDefElement(gbuf); err != nil {
						return err
					}
				}
				patID := v.nextDefID('p')
				dbuf := append(v.defBuf[:0], `<pattern id="`...)
				dbuf = append(dbuf, patID...)
				dbuf = append(dbuf, `" patternUnits="userSpaceOnUse" width="`...)
				dbuf = appendOFDNumber(dbuf, superW)
				dbuf = append(dbuf, `" height="`...)
				dbuf = appendOFDNumber(dbuf, superH)
				dbuf = append(dbuf, '"')
				if matrix != IdentityMatrix() {
					dbuf = append(dbuf, ` patternTransform="matrix(`...)
					dbuf = appendMatrix(dbuf, matrix)
					dbuf = append(dbuf, `)"`...)
				}
				dbuf = append(dbuf, '>')
				if cols == 1 && rows == 1 {
					dbuf = append(dbuf, cellBuf.Bytes()...)
				} else {
					for ry := range rows {
						for rx := range cols {
							tx := float64(rx) * xstep
							ty := float64(ry) * ystep
							if rx == 0 && ry == 0 {
								dbuf = append(dbuf, `<use href="#`...)
								dbuf = append(dbuf, tileGroupID...)
								dbuf = append(dbuf, `"/>`...)
								continue
							}
							sx, sy := 1.0, 1.0
							if rx == 1 {
								sx = -1
								tx += pattern.Width
							}
							if ry == 1 {
								sy = -1
								ty += pattern.Height
							}
							dbuf = append(dbuf, `<use transform="matrix(`...)
							dbuf = appendOFDNumber(dbuf, sx)
							dbuf = append(dbuf, ` 0 0 `...)
							dbuf = appendOFDNumber(dbuf, sy)
							dbuf = append(dbuf, ' ')
							dbuf = appendOFDNumber(dbuf, tx)
							dbuf = append(dbuf, ' ')
							dbuf = appendOFDNumber(dbuf, ty)
							dbuf = append(dbuf, `)" href="#`...)
							dbuf = append(dbuf, tileGroupID...)
							dbuf = append(dbuf, `"/>`...)
						}
					}
				}
				dbuf = append(dbuf, `</pattern>`...)
				v.defBuf = dbuf
				if err := v.writeDefElement(dbuf); err != nil {
					return err
				}
				pbuf := append(v.pathData[:0], `<path d="`...)
				var pErr error
				pbuf, pErr = appendGeometryPathSVG(pbuf, area)
				if pErr != nil {
					v.err = pErr
					return pErr
				}
				pbuf = append(pbuf, `" fill="url(#`...)
				pbuf = append(pbuf, patID...)
				pbuf = append(pbuf, `)"`...)
				if patternAlpha < 255 {
					opacity := math.Round(float64(patternAlpha)/255*10000) / 10000
					pbuf = append(pbuf, ` fill-opacity="`...)
					pbuf = appendOFDNumber(pbuf, opacity)
					pbuf = append(pbuf, '"')
				}
				pbuf = append(pbuf, `/>`...)
				v.pathData = pbuf
				_, v.err = v.writer.Write(pbuf)
				v.checkSpill()
				return v.err
			}
			patID := v.nextDefID('p')
			dbuf := append(v.defBuf[:0], `<g id="`...)
			dbuf = append(dbuf, patID...)
			dbuf = append(dbuf, `">`...)
			dbuf = append(dbuf, cellBuf.Bytes()...)
			dbuf = append(dbuf, `</g>`...)
			v.defBuf = dbuf
			if err := v.writeDefElement(dbuf); err != nil {
				return err
			}
			cid, err := ensurePatternClip()
			if err != nil {
				return err
			}
			buf := append(v.scratch[:0], `<g clip-path="url(#`...)
			buf = append(buf, cid...)
			buf = append(buf, `)">`...)
			if patternAlpha < 255 {
				opacity := math.Round(float64(patternAlpha)/255*10000) / 10000
				buf = append(buf, `<g opacity="`...)
				buf = appendOFDNumber(buf, opacity)
				buf = append(buf, `">`...)
			}
			hasMat := matrix != IdentityMatrix()
			if hasMat {
				buf = append(buf, `<g transform="matrix(`...)
				buf = appendMatrix(buf, matrix)
				buf = append(buf, `)">`...)
			}
			for x, endX := int(startXF), int(endXF); x <= endX; x++ {
				flipX := x%2 != 0 && (pattern.ReflectMethod == "Column" || pattern.ReflectMethod == "RowAndColumn")
				baseTx := float64(x) * xstep
				for y, endY := int(startYF), int(endYF); y <= endY; y++ {
					if y&63 == 0 {
						if err := v.ctx.Err(); err != nil {
							return err
						}
					}
					flipY := y%2 != 0 && (pattern.ReflectMethod == "Row" || pattern.ReflectMethod == "RowAndColumn")
					baseTy := float64(y) * ystep
					if !flipX && !flipY {
						buf = append(buf, `<use`...)
						if baseTx != 0 {
							buf = append(buf, ` x="`...)
							buf = appendOFDNumber(buf, baseTx)
							buf = append(buf, '"')
						}
						if baseTy != 0 {
							buf = append(buf, ` y="`...)
							buf = appendOFDNumber(buf, baseTy)
							buf = append(buf, '"')
						}
						buf = append(buf, ` href="`...)
						buf = append(buf, '#')
						buf = append(buf, patID...)
						buf = append(buf, `"/>`...)
					} else {
						sx, sy := 1.0, 1.0
						tx, ty := baseTx, baseTy
						if flipX {
							sx = -1
							tx += pattern.Width
						}
						if flipY {
							sy = -1
							ty += pattern.Height
						}
						buf = append(buf, `<use transform="matrix(`...)
						buf = appendOFDNumber(buf, sx)
						buf = append(buf, ` 0 0 `...)
						buf = appendOFDNumber(buf, sy)
						buf = append(buf, ' ')
						buf = appendOFDNumber(buf, tx)
						buf = append(buf, ' ')
						buf = appendOFDNumber(buf, ty)
						buf = append(buf, `)"`...)
						buf = append(buf, ` href="`...)
						buf = append(buf, '#')
						buf = append(buf, patID...)
						buf = append(buf, `"/>`...)
					}
					if len(buf) >= 4096 {
						if _, v.err = v.writer.Write(buf); v.err != nil {
							v.scratch = buf[:0]
							return v.err
						}
						buf = buf[:0]
					}
				}
			}
			if hasMat {
				buf = append(buf, `</g>`...)
			}
			if patternAlpha < 255 {
				buf = append(buf, `</g>`...)
			}
			buf = append(buf, `</g>`...)
			v.scratch = buf
			_, v.err = v.writer.Write(buf)
			return v.err
		}
	}
	cid, err := ensurePatternClip()
	if err != nil {
		return err
	}
	sbuf := append(v.scratch[:0], `<g clip-path="url(#`...)
	sbuf = append(sbuf, cid...)
	sbuf = append(sbuf, `)">`...)
	v.scratch = sbuf
	if _, v.err = v.writer.Write(sbuf); v.err != nil {
		return v.err
	}
	defer func() {
		v.flushPendingPath()
		if v.err == nil {
			_, v.err = io.WriteString(v.writer, `</g>`)
		}
	}()
	if patternAlpha < 255 {
		if v.BeginTransparencyGroup(patternAlpha) {
			defer v.EndTransparencyGroup()
		}
	}
	for x, endX := int(startXF), int(endXF); x <= endX; x++ {
		for y, endY := int(startYF), int(endYF); y <= endY; y++ {
			if err := v.ctx.Err(); err != nil {
				return err
			}
			tile := matrix.Multiply(TranslationMatrix(float64(x)*xstep, float64(y)*ystep))
			if x%2 != 0 && (pattern.ReflectMethod == "Column" || pattern.ReflectMethod == "RowAndColumn") {
				tile = tile.Multiply(Matrix{a: -1, d: 1, e: pattern.Width})
			}
			if y%2 != 0 && (pattern.ReflectMethod == "Row" || pattern.ReflectMethod == "RowAndColumn") {
				tile = tile.Multiply(Matrix{a: 1, d: -1, f: pattern.Height})
			}
			tileClip, err := v.geometry.Transform(cellClip, tile)
			if err != nil {
				return err
			}
			for obj := range pattern.CellContent.objects() {
				copyObj := obj
				if err := v.renderer.WalkObjectContext(v.ctx, &copyObj, RenderState{Parent: &tile, BoundaryInCTM: true, Clip: &tileClip}, v); err != nil {
					return err
				}
			}
		}
	}
	return v.err
}

// writeBase64 使用64KB复用缓冲分块编码并流式写出Base64文本，响应上下文取消
// 入参: dst 输出流, data 原始二进制字节
// 返回: error 写入或取消错误
func (v *svgPageVisitor) writeBase64(dst io.Writer, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	if v.b64Buf == nil {
		v.b64Buf = svgBase64BufPool.Get().(*[]byte)
	}
	buf := *v.b64Buf
	const rawChunk = 48 << 10
	for len(data) > 0 {
		if v.ctx != nil {
			if err := v.ctx.Err(); err != nil {
				return err
			}
		}
		n := min(len(data), rawChunk)
		encLen := base64.StdEncoding.EncodedLen(n)
		base64.StdEncoding.Encode(buf[:encLen], data[:n])
		if _, err := dst.Write(buf[:encLen]); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// buildImageIndexKey 按图像对象路径、只读内存切片指纹、蒙版、透明度、压缩选项与矩阵构造免解码轻量索引键
// 入参: object 图像对象, alpha 可选对象透明度, matrix 对象变换矩阵
// 返回: svgImageIndexKey 索引键, bool 是否具备稳定只读索引键
func (v *svgPageVisitor) buildImageIndexKey(object ImageObject, alpha *int, matrix Matrix) (svgImageIndexKey, bool) {
	if v.renderer == nil || v.renderer.reader == nil {
		return svgImageIndexKey{}, false
	}
	if object.Substitution != "" && !sameResourceID(object.Substitution, object.ResourceID) {
		return svgImageIndexKey{}, false
	}
	resPath := v.renderer.resolveImageObjectPath(object)
	if resPath == "" {
		return svgImageIndexKey{}, false
	}
	rd := v.renderer.reader
	files := rd.currentFiles()
	actualRes := rd.resolvePackagePath(resPath)
	resData, resOver := files[actualRes]
	var actualMask string
	var maskData []byte
	var maskOver bool
	if object.ImageMask != "" {
		resolved, ok := rd.resolveResPathScoped(v.renderer.pageResources, object.ImageMask)
		if !ok {
			return svgImageIndexKey{}, false
		}
		maskPath := cleanPackagePath(rd.ResPath(resolved))
		if maskPath == "" {
			return svgImageIndexKey{}, false
		}
		actualMask = rd.resolvePackagePath(maskPath)
		maskData, maskOver = files[actualMask]
	}
	archiveID := rd.effectiveArchiveID()
	if archiveID == 0 && !rd.forked && rd.encryptedSource() != nil {
		archiveID = rd.ensureEncArchiveID()
	}
	hasArchive := rd.hasArchive() || rd.encryptedSource() != nil
	if hasArchive {
		if resOver || maskOver || archiveID == 0 {
			return svgImageIndexKey{}, false
		}
	} else {
		if !resOver || (actualMask != "" && !maskOver) {
			return svgImageIndexKey{}, false
		}
		if archiveID == 0 {
			archiveID = rd.memoryID
			if archiveID == 0 && !rd.forked {
				archiveID = rd.ensureMemoryID()
			}
			if archiveID == 0 {
				return svgImageIndexKey{}, false
			}
		}
	}
	effAlpha := uint8(255)
	if alpha != nil {
		effAlpha = uint8(clampColor(*alpha))
	}
	key := svgImageIndexKey{
		archiveID:        archiveID,
		resPath:          actualRes,
		maskPath:         actualMask,
		alpha:            effAlpha,
		ignorePathCase:   v.renderer.compatibility.ignorePathCase(),
		relaxMask:        v.renderer.compatibility.relaxImageMask() && object.ImageMask != "",
		transparentStamp: v.renderer.renderingStamp && v.renderer.compatibility.transparentStampBackground(),
		compression:      v.renderer.compression,
		pngLevel:         pngCompressionLevel(v.ctx),
		axisAligned:      isAxisAlignedMatrix(matrix),
	}
	if resOver {
		key.resMem = true
		key.resLen, key.resDigest = memSliceFingerprint(resData)
	}
	if maskOver {
		key.maskMem = true
		key.maskLen, key.maskDigest = memSliceFingerprint(maskData)
	}
	return key, true
}

// writeKnownExternalImage 命中轻量图像索引且调用方已缓存该资源时直接写出外链SVG图像元素，免解码与像素哈希
// 入参: entry 轻量图像索引条目, m 原始像素到页面毫米矩阵, clip 可选裁剪路径
// 返回: error 写入或取消错误
func (v *svgPageVisitor) writeKnownExternalImage(entry svgImageIndexEntry, m Matrix, clip *GeometryPath) error {
	if v.err != nil {
		return v.err
	}
	v.flushPendingPath()
	if v.err != nil {
		return v.err
	}
	if err := v.ctx.Err(); err != nil {
		return err
	}
	if clip != nil {
		if len(*clip) == 0 {
			return nil
		}
		outline, err := geometryRectangle(Box{W: float64(entry.width), H: float64(entry.height)}).Transform(m)
		if err == nil {
			if rect, ok := geometryRectangleBounds(*clip); ok {
				if ob, berr := outline.Bounds(); berr == nil {
					if ob.X >= rect.X-1e-6 && ob.Y >= rect.Y-1e-6 && ob.X+ob.W <= rect.X+rect.W+1e-6 && ob.Y+ob.H <= rect.Y+rect.H+1e-6 {
						clip = nil
					}
				}
			} else if geometryConvexContains(*clip, outline) {
				clip = nil
			}
		}
	}
	wPx, hPx := entry.width, entry.height
	if entry.pad > 0 {
		m = m.Multiply(TranslationMatrix(-float64(entry.pad), -float64(entry.pad)))
		wPx += entry.pad * 2
		hPx += entry.pad * 2
	}
	var clipID string
	if clip != nil {
		var err error
		clipID, err = v.ensureClipDef(clip)
		if err != nil {
			return err
		}
	}
	if !v.seen[entry.name] {
		v.seen[entry.name] = true
		v.images = append(v.images, SVGImage{Name: entry.name, MIME: entry.mime})
	}
	buf := v.scratch[:0]
	if clipID != "" {
		buf = append(buf, `<g clip-path="url(#`...)
		buf = append(buf, clipID...)
		buf = append(buf, `)">`...)
	}
	buf = append(buf, `<image transform="matrix(`...)
	buf = appendMatrix(buf, m)
	buf = append(buf, `)" width="`...)
	buf = strconv.AppendInt(buf, int64(wPx), 10)
	buf = append(buf, `" height="`...)
	buf = strconv.AppendInt(buf, int64(hPx), 10)
	buf = append(buf, `"`...)
	buf = append(buf, ` href="`...)
	if v.escapedImageURLPrefix != "" {
		buf = append(buf, v.escapedImageURLPrefix...)
	}
	buf = appendXMLEscaped(buf, entry.name)
	buf = append(buf, `"/>`...)
	if clipID != "" {
		buf = append(buf, `</g>`...)
	}
	v.scratch = buf
	if _, v.err = v.writer.Write(buf); v.err != nil {
		return v.err
	}
	v.checkSpill()
	if v.err == nil {
		v.err = v.ctx.Err()
	}
	return v.err
}

// writeImage 按资源模式编码图像并写出带变换矩阵和可选裁剪的SVG image或<defs>+<use>元素
// 入参: img 图像对象, m 像素到页面毫米变换矩阵, clip 可选裁剪路径
// 返回: error 编码或写入错误
func (v *svgPageVisitor) writeImage(img image.Image, m Matrix, clip *GeometryPath) error {
	return v.writeImageWithIndex(img, m, clip, svgImageIndexKey{}, false)
}

// writeImageWithIndex 按资源模式编码图像并维护轻量资源名索引，单张大内嵌图直接流式写出不击穿defs聚合上限
// 入参: img 图像对象, m 像素到页面毫米变换矩阵, clip 可选裁剪路径, idxKey 可选轻量索引键, hasIdxKey 是否启用轻量索引
// 返回: error 编码或写入错误
func (v *svgPageVisitor) writeImageWithIndex(img image.Image, m Matrix, clip *GeometryPath, idxKey svgImageIndexKey, hasIdxKey bool) error {
	if v.err != nil {
		return v.err
	}
	v.flushPendingPath()
	if v.err != nil {
		return v.err
	}
	if err := v.ctx.Err(); err != nil {
		return err
	}
	bounds := img.Bounds()
	if bounds.Empty() {
		return nil
	}
	origW, origH := bounds.Dx(), bounds.Dy()
	if clip != nil {
		if len(*clip) == 0 {
			return nil
		}
		outline, err := geometryRectangle(Box{W: float64(origW), H: float64(origH)}).Transform(m)
		if err == nil {
			if rect, ok := geometryRectangleBounds(*clip); ok {
				if ob, berr := outline.Bounds(); berr == nil {
					if ob.X >= rect.X-1e-6 && ob.Y >= rect.Y-1e-6 && ob.X+ob.W <= rect.X+rect.W+1e-6 && ob.Y+ob.H <= rect.Y+rect.H+1e-6 {
						clip = nil
					}
				}
			} else if geometryConvexContains(*clip, outline) {
				clip = nil
			}
		}
	}
	axisAligned := isAxisAlignedMatrix(m)
	pad := 0
	if svgImageNeedsTransparentEdge(img, m, axisAligned) {
		padded, padPx, err := cachedTransparentEdge(v.ctx, &v.transparentEdges, img)
		if err != nil {
			return err
		}
		img = padded
		pad = padPx
		if pad > 0 {
			m = m.Multiply(TranslationMatrix(-float64(pad), -float64(pad)))
			bounds = img.Bounds()
		}
	}
	var clipID string
	if clip != nil {
		var err error
		clipID, err = v.ensureClipDef(clip)
		if err != nil {
			return err
		}
	}
	var target image.Point
	if v.renderer != nil && v.renderer.compression.ImageDPI() > 0 {
		target = compressionImageSize(math.Hypot(m.a, m.b)*float64(bounds.Dx()), math.Hypot(m.c, m.d)*float64(bounds.Dy()), v.renderer.compression.ImageDPI())
	}
	if hasIdxKey {
		idxKey.axisAligned = axisAligned
		idxKey.target = target
	}
	wPx, hPx := bounds.Dx(), bounds.Dy()
	var inlineResource SVGImage
	hasInlineResource := false
	if !v.externalImages && !v.collectClips {
		ptrKey := isPointerImage(img)
		var pKey svgImageKey
		var imgID string
		var hit bool
		if ptrKey {
			pKey = svgImageKey{image: img, size: target}
			if v.embeddedImgPtrs != nil {
				imgID, hit = v.embeddedImgPtrs[pKey]
			}
		}
		useInlineLarge := false
		if !hit {
			resource, err := v.imageResource(img, target)
			if err != nil {
				v.err = err
				return err
			}
			eKey := svgEmbeddedImageDefKey{name: resource.Name, width: wPx, height: hPx}
			imgID, hit = v.embeddedImgDefs[eKey]
			if !hit && len(resource.Data) > svgEmbeddedImageDefLimit {
				if _, seenLarge := v.largeImgSeen[eKey]; !seenLarge {
					if v.largeImgSeen == nil {
						v.largeImgSeen = make(map[svgEmbeddedImageDefKey]struct{})
					}
					v.largeImgSeen[eKey] = struct{}{}
					useInlineLarge = true
					inlineResource = resource
					hasInlineResource = true
				}
			}
			if !hit && !useInlineLarge {
				v.hasSVGDefs = true
				imgID = v.nextDefID('i')
				var defsDst io.Writer
				wrapDefs := false
				if v.defsAgg != nil {
					defsDst = v.defsAgg
				} else {
					defsDst = v.defsOut()
					wrapDefs = true
				}
				dbuf := v.defBuf[:0]
				if wrapDefs {
					dbuf = append(dbuf, `<defs>`...)
				}
				dbuf = append(dbuf, `<image id="`...)
				dbuf = append(dbuf, imgID...)
				dbuf = append(dbuf, `" width="`...)
				dbuf = strconv.AppendInt(dbuf, int64(wPx), 10)
				dbuf = append(dbuf, `" height="`...)
				dbuf = strconv.AppendInt(dbuf, int64(hPx), 10)
				dbuf = append(dbuf, `"`...)
				dbuf = append(dbuf, ` href="`...)
				dbuf = append(dbuf, `data:`...)
				dbuf = append(dbuf, resource.MIME...)
				dbuf = append(dbuf, `;base64,`...)
				v.defBuf = dbuf
				if _, v.err = defsDst.Write(dbuf); v.err != nil {
					return v.err
				}
				if v.err = v.writeBase64(defsDst, resource.Data); v.err != nil {
					return v.err
				}
				tail := `"/>`
				if wrapDefs {
					tail = `"/></defs>`
				}
				if _, v.err = io.WriteString(defsDst, tail); v.err != nil {
					return v.err
				}
				v.checkSpill()
				if v.err != nil {
					return v.err
				}
				if v.embeddedImgDefs == nil {
					v.embeddedImgDefs = make(map[svgEmbeddedImageDefKey]string)
				}
				v.embeddedImgDefs[eKey] = imgID
			}
			if !useInlineLarge && ptrKey {
				if v.embeddedImgPtrs == nil {
					v.embeddedImgPtrs = make(map[svgImageKey]string)
				}
				v.embeddedImgPtrs[pKey] = imgID
			}
		}
		if !useInlineLarge {
			buf := v.scratch[:0]
			if clipID != "" {
				buf = append(buf, `<g clip-path="url(#`...)
				buf = append(buf, clipID...)
				buf = append(buf, `)">`...)
			}
			buf = append(buf, `<use transform="matrix(`...)
			buf = appendMatrix(buf, m)
			buf = append(buf, `)"`...)
			buf = append(buf, ` href="`...)
			buf = append(buf, '#')
			buf = append(buf, imgID...)
			buf = append(buf, `"/>`...)
			if clipID != "" {
				buf = append(buf, `</g>`...)
			}
			v.scratch = buf
			if _, v.err = v.writer.Write(buf); v.err != nil {
				return v.err
			}
			v.checkSpill()
			if v.err == nil {
				v.err = v.ctx.Err()
			}
			return v.err
		}
	}
	cacheKey := v.externalImages && isPointerImage(img)
	var key svgImageKey
	var name string
	var ok bool
	if cacheKey {
		key = svgImageKey{image: img, size: target}
		name, ok = v.imageNames[key]
	}
	if !ok && v.externalImages && hasIdxKey && v.hasKnownResources() && v.renderer != nil {
		if entry, hit := v.renderer.svgImageIndex().get(idxKey); hit && v.isKnownResource(entry.name) {
			name = entry.name
			ok = true
			if cacheKey {
				v.imageNames[key] = name
			}
			if !v.seen[name] {
				v.seen[name] = true
				v.images = append(v.images, SVGImage{Name: entry.name, MIME: entry.mime})
			}
		}
	}
	var resource SVGImage
	if hasInlineResource {
		resource = inlineResource
		ok = true
	}
	if !ok {
		var err error
		resource, err = v.imageResource(img, target)
		if err != nil {
			v.err = err
			return err
		}
		if v.externalImages {
			name = resource.Name
			if hasIdxKey && name != "" && v.renderer != nil {
				v.renderer.svgImageIndex().put(idxKey, svgImageIndexEntry{name: name, mime: resource.MIME, width: origW, height: origH, pad: pad}, 256)
			}
			if cacheKey {
				v.imageNames[key] = name
			}
			if !v.seen[name] {
				v.seen[name] = true
				v.images = append(v.images, resource)
			}
		}
	}
	buf := v.scratch[:0]
	if clipID != "" {
		buf = append(buf, `<g clip-path="url(#`...)
		buf = append(buf, clipID...)
		buf = append(buf, `)">`...)
	}
	buf = append(buf, `<image transform="matrix(`...)
	buf = appendMatrix(buf, m)
	buf = append(buf, `)" width="`...)
	buf = strconv.AppendInt(buf, int64(wPx), 10)
	buf = append(buf, `" height="`...)
	buf = strconv.AppendInt(buf, int64(hPx), 10)
	buf = append(buf, `"`...)
	buf = append(buf, ` href="`...)
	if v.externalImages {
		if v.escapedImageURLPrefix != "" {
			buf = append(buf, v.escapedImageURLPrefix...)
		}
		buf = appendXMLEscaped(buf, name)
		buf = append(buf, `"/>`...)
		if clipID != "" {
			buf = append(buf, `</g>`...)
		}
		v.scratch = buf
		if _, v.err = v.writer.Write(buf); v.err != nil {
			return v.err
		}
		v.checkSpill()
		if v.err == nil {
			v.err = v.ctx.Err()
		}
		return v.err
	}
	buf = append(buf, `data:`...)
	buf = append(buf, resource.MIME...)
	buf = append(buf, `;base64,`...)
	v.scratch = buf
	if _, v.err = v.writer.Write(buf); v.err != nil {
		return v.err
	}
	if v.bodyAgg != nil && v.writer == v.bodyAgg && len(resource.Data) > svgEmbeddedImageDefLimit {
		v.deferredInlineImages = append(v.deferredInlineImages, svgDeferredInlineImage{offset: v.bodyAgg.Len(), data: resource.Data})
	} else if v.err = v.writeBase64(v.writer, resource.Data); v.err != nil {
		return v.err
	}
	if clipID != "" {
		_, v.err = io.WriteString(v.writer, `"/></g>`)
	} else {
		_, v.err = io.WriteString(v.writer, `"/>`)
	}
	if v.err == nil {
		v.err = v.ctx.Err()
	}
	return v.err
}

// imageResource 复用相同编码或像素的输出结果，内嵌只读模式零克隆直出并物化包装像素图参与缓存
// 入参: img 原图, target 压缩像素需求
// 返回: SVGImage 图片资源, error 编码或取消错误
func (v *svgPageVisitor) imageResource(img image.Image, target image.Point) (SVGImage, error) {
	if err := v.ctx.Err(); err != nil {
		return SVGImage{}, err
	}
	if v.renderer != nil {
		if encoded, ok := img.(*EncodedImage); ok && !encoded.inner.NeedsColorTransform() && v.renderer.compression.Mode == CompressionUnchanged {
			if !v.externalImages {
				raw := encoded.Bytes()
				h1, h2 := svgHash128Bytes(raw)
				var nameBuf [48]byte
				nb := append(nameBuf[:0], "i-"...)
				nb = strconv.AppendUint(nb, h1, 16)
				nb = append(nb, '-')
				nb = strconv.AppendUint(nb, h2, 16)
				nb = append(nb, '-')
				nb = strconv.AppendInt(nb, int64(len(raw)), 10)
				return SVGImage{Name: string(nb), MIME: encoded.MIME(), Data: raw}, nil
			}
			sum, mime := encoded.ContentMeta()
			result := SVGImage{Name: fmt.Sprintf("ofdgo-image-%x", sum), MIME: mime}
			if !v.isKnownResource(result.Name) {
				if v.readOnlyResources {
					result.Data = encoded.Bytes()
				} else {
					result.Data = bytes.Clone(encoded.Bytes())
				}
			}
			return result, nil
		}
		cache := v.renderer.svgImageResources()
		limit := min(cache.limit, 64<<20)
		var err error
		img, err = materializeSVGImage(v.ctx, img, limit)
		if err != nil {
			return SVGImage{}, err
		}
		if digest, ok := svgPixelDigest(v.ctx, img, limit); ok {
			key := svgImageResourceKey{digest: digest, options: v.renderer.compression, target: target, pngLevel: pngCompressionLevel(v.ctx)}
			var result SVGImage
			if batchVectorExportFromContext(v.ctx) && !v.renderer.renderingTemplate {
				if cached, hit := cache.get(key); hit {
					result = cached
				} else if !v.renderer.gfxSurfaceCache().markAndCheckSharedSVGKey(key) {
					result, err = v.encodeImageResource(img, target)
					if err != nil {
						return SVGImage{}, err
					}
					if v.externalImages && v.isKnownResource(result.Name) {
						result.Data = nil
					}
					return result, nil
				} else {
					result, err = cache.load(v.ctx, key, func() (SVGImage, int, error) {
						encoded, encErr := v.encodeImageResource(img, target)
						return encoded, cap(encoded.Data) + 256, encErr
					})
					if err != nil {
						return SVGImage{}, err
					}
				}
			} else {
				result, err = cache.load(v.ctx, key, func() (SVGImage, int, error) {
					encoded, encErr := v.encodeImageResource(img, target)
					return encoded, cap(encoded.Data) + 256, encErr
				})
				if err != nil {
					return SVGImage{}, err
				}
			}
			if v.externalImages {
				if v.isKnownResource(result.Name) {
					result.Data = nil
				} else if !v.readOnlyResources {
					result.Data = bytes.Clone(result.Data)
				}
			}
			return result, nil
		}
		if err := v.ctx.Err(); err != nil {
			return SVGImage{}, err
		}
	}
	result, err := v.encodeImageResource(img, target)
	if v.externalImages && v.isKnownResource(result.Name) {
		result.Data = nil
	}
	return result, err
}

// encodeImageResource 保留原编码或压缩已解码像素并响应取消，1-bit打包位图与无损PNG直通gfxgo高速编码
// 入参: img 原图, target 压缩像素需求
// 返回: SVGImage 图片资源, error 编码或取消错误
func (v *svgPageVisitor) encodeImageResource(img image.Image, target image.Point) (SVGImage, error) {
	if v.ctx != nil {
		if err := v.ctx.Err(); err != nil {
			return SVGImage{}, err
		}
	}
	options := CompressionOptions{}
	if v.renderer != nil {
		options = v.renderer.compression
	}
	resource := SVGImage{MIME: "image/png"}
	var knownSum [32]byte
	hasKnownSum := false
	if encoded, ok := img.(*EncodedImage); ok && !encoded.inner.NeedsColorTransform() {
		knownSum, resource.MIME = encoded.ContentMeta()
		resource.Data = encoded.Bytes()
		hasKnownSum = true
		if options.Mode != CompressionUnchanged {
			data, err := pdfgo.OptimizeImageResource(v.ctx, resource.Data, options.pdfOptions(), target)
			if v.ctx.Err() != nil {
				return SVGImage{}, v.ctx.Err()
			}
			if err == nil {
				resource.Data = data
				hasKnownSum = false
			}
		}
	} else {
		_, is1Bit := img.(packed1BitImage)
		if (!is1Bit && options.Mode != CompressionUnchanged) || (is1Bit && options.Mode == CompressionLossy) {
			pixels := img
			var err error
			if options.Mode == CompressionLossy {
				pixels, err = pdfgo.ResizeImage(v.ctx, img, target)
				if err != nil {
					return SVGImage{}, err
				}
			}
			resource.Data, err = pdfgo.EncodeImageResource(v.ctx, pixels, options.pdfOptions())
			if err != nil {
				if v.ctx.Err() != nil {
					return SVGImage{}, v.ctx.Err()
				}
				resource.Data = nil
			}
		}
		if resource.Data == nil {
			var enc *gfxgo.PNGEncoder
			pngWorkers := renderPNGWorkers(v.ctx)
			if v.renderer != nil {
				enc = v.renderer.sharedPNGEncoder()
				if pngWorkers <= 0 {
					if rt := v.renderer.runtime(); rt != nil {
						pngWorkers = rt.renderWorkers(0)
					}
				}
			}
			pngLevel := pngCompressionLevel(v.ctx)
			if options.Mode == CompressionLossless {
				pngLevel = 9
			}
			var buffer bytes.Buffer
			if err := gfxgo.EncodePNGContext(v.ctx, &renderCtxWriter{ctx: v.ctx, w: &buffer}, img, gfxgo.PNGEncodeOptions{
				CompressionLevel: gfxPNGCompressionLevel(pngLevel),
				Workers:          pngWorkers,
				Encoder:          enc,
			}); err != nil {
				return SVGImage{}, err
			}
			resource.Data = buffer.Bytes()
		}
	}
	if bytes.HasPrefix(resource.Data, []byte{255, 216}) {
		resource.MIME = "image/jpeg"
	}
	sum := knownSum
	if !hasKnownSum {
		var err error
		sum, err = sha256Context(v.ctx, resource.Data)
		if err != nil {
			return SVGImage{}, err
		}
	}
	resource.Name = fmt.Sprintf("ofdgo-image-%x", sum)
	return resource, nil
}

// flushPendingStrokePath 输出并清空已合并缓冲的纯色实线描边路径
func (v *svgPageVisitor) flushPendingStrokePath() {
	if !v.pendingHasStroke {
		return
	}
	key := v.pendingStrokeKey
	output := append(v.pendingStrokePath, `" fill="none"`...)
	output = appendSVGStrokeAttr(output, key.color)
	output = append(output, ` stroke-width="`...)
	output = appendOFDNumber(output, key.width)
	output = append(output, '"')
	switch key.cap {
	case "Round":
		output = append(output, ` stroke-linecap="round"`...)
	case "Square":
		output = append(output, ` stroke-linecap="square"`...)
	}
	switch key.join {
	case "Round":
		output = append(output, ` stroke-linejoin="round"`...)
	case "Bevel":
		output = append(output, ` stroke-linejoin="bevel"`...)
	default:
		ml := key.miterLimit
		if !finite(ml) || ml < 1 {
			ml = defaultMiterLimit
		}
		if ml != 4 {
			output = append(output, ` stroke-miterlimit="`...)
			output = appendOFDNumber(output, ml)
			output = append(output, '"')
		}
	}
	output = append(output, '/', '>')
	if key.clipID != "" {
		output = append(output, `</g>`...)
	}
	if v.err == nil {
		_, v.err = v.writer.Write(output)
		v.checkSpill()
	}
	v.pendingStrokePath = output[:0]
	v.pendingStrokeKey = svgStrokeMergeKey{}
	v.pendingStrokeCursor = svgPathCursor{}
	v.pendingStrokeOps = 0
	v.pendingHasStroke = false
}

// flushPendingPathOnly 输出并清空已合并缓冲的纯色矢量路径及合流字形use，不主动关闭兼容的外层样式分组
func (v *svgPageVisitor) flushPendingPathOnly() {
	v.flushPendingUseRow()
	if v.pendingHasStroke {
		v.flushPendingStrokePath()
	}
	if !v.pendingHasPath {
		return
	}
	hasUses := len(v.pendingUses) > 0
	clipID := v.pendingClipID
	fill := v.pendingFill
	if hasUses && (clipID != "" || !(fill.A == 255 && fill.R == 0 && fill.G == 0 && fill.B == 0)) {
		v.ensureStyleGroup(clipID, fill, true)
	}
	if v.glyphMatGroupOpen {
		v.closeGlyphMatGroup()
	}
	inheritFill := v.styleGroupDepth > 0 && v.styleGroupClip == clipID && v.styleGroupHasFill && v.styleGroupFill == fill
	if v.styleGroupDepth > 0 && !inheritFill {
		v.closeStyleGroup()
	}
	output := append(v.pendingPath, '"')
	if !inheritFill {
		output = appendSVGFillAttr(output, fill)
	}
	output = append(output, '/', '>')
	if v.err == nil {
		if !inheritFill && clipID != "" {
			head := append(v.scratch[:0], `<g clip-path="url(#`...)
			head = append(head, clipID...)
			head = append(head, `)">`...)
			v.scratch = head
			_, v.err = v.writer.Write(head)
		}
		if v.err == nil {
			_, v.err = v.writer.Write(output)
		}
		if v.err == nil && !inheritFill && clipID != "" {
			_, v.err = io.WriteString(v.writer, `</g>`)
		}
		v.checkSpill()
	}
	v.pendingPath = output[:0]
	v.pendingClipID = ""
	v.pendingHasPath = false
	v.pendingHasUnion = false
	v.pendingMicroGrid = false
	v.pendingOps = 0
	v.pendingCursor = svgPathCursor{}
	if hasUses {
		useMat := v.pendingUseMat
		useIdentity := v.pendingUseIsIdentity
		v.pendingUseHasMat = false
		v.pendingUseMat = Matrix{}
		v.pendingUseIsIdentity = false
		if v.err == nil {
			v.ensureGlyphMatGroup(useMat, useIdentity)
			if v.err == nil {
				_, v.err = v.writer.Write(v.pendingUses)
				v.checkSpill()
			}
		}
		v.pendingUses = v.pendingUses[:0]
	}
}

// flushPendingPath 输出并清空已合并缓冲的纯色矢量路径并闭合当前外层样式分组
func (v *svgPageVisitor) flushPendingPath() {
	v.flushPendingPathOnly()
	v.closeStyleGroup()
}

// hasKnownResources 判断当前渲染是否配置了已知资源表或查询回调
// 返回: bool 是否配置已知资源检查
func (v *svgPageVisitor) hasKnownResources() bool {
	if v.ignoreKnownResources {
		return false
	}
	if v.knownResource != nil {
		return true
	}
	return v.renderer != nil && len(v.renderer.knownSVGResources) > 0
}

// isKnownResource 判断指定资源名是否已由调用方持有
// 入参: name 资源名称
// 返回: bool 是否已持有
func (v *svgPageVisitor) isKnownResource(name string) bool {
	if v.ignoreKnownResources {
		return false
	}
	if v.renderer != nil && v.renderer.knownSVGResources[name] {
		return true
	}
	return v.knownResource != nil && v.knownResource(name)
}

// Write 按32KB分块与写次数步长检查上下文取消并将数据写入底层流
// 入参: p 待写入字节切片
// 返回: int 实际写入字节数, error 取消或写入错误
func (w *renderCtxWriter) Write(p []byte) (int, error) {
	if w.ctx == nil {
		return w.w.Write(p)
	}
	const chunk = 32 << 10
	if len(p) <= chunk {
		if w.writes == 0 || w.pending+len(p) >= chunk || w.writes >= 64 {
			if err := w.ctx.Err(); err != nil {
				return 0, err
			}
			w.pending = 0
			w.writes = 0
		}
		n, err := w.w.Write(p)
		w.pending += n
		w.writes++
		return n, err
	}
	total := 0
	for len(p) > 0 {
		if err := w.ctx.Err(); err != nil {
			return total, err
		}
		step := min(len(p), chunk)
		n, err := w.w.Write(p[:step])
		total += n
		if err != nil {
			return total, err
		}
		p = p[n:]
	}
	w.pending = 0
	w.writes = 0
	return total, nil
}

// disjoint 判断两个量化整数包围盒是否严格不相交
// 入参: other 另一包围盒
// 返回: bool 是否无面积重叠
func (b svgIntBox) disjoint(other svgIntBox) bool {
	return b.maxX <= other.minX || other.maxX <= b.minX || b.maxY <= other.minY || other.maxY <= b.minY
}

// union 返回包含两个量化整数包围盒的最小外接包围盒
// 入参: other 另一包围盒
// 返回: svgIntBox 联合包围盒
func (b svgIntBox) union(other svgIntBox) svgIntBox {
	return svgIntBox{minX: min(b.minX, other.minX), minY: min(b.minY, other.minY), maxX: max(b.maxX, other.maxX), maxY: max(b.maxY, other.maxY)}
}
