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
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"hash/maphash"
	"image"
	"image/color"
	"io"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/j2kgo"
	"github.com/xiaoqidun/jbig2"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	"github.com/xiaoqidun/pdfgo"
)

// pdfPendingImageBytesLimit与pdfPendingImageCountLimit控制待刷盘PDF图像流内存与数量上限，防止多图长文档内存滞留
const (
	pdfPendingImageBytesLimit = 16 << 20
	pdfPendingImageCountLimit = 64
)

// pdfBitmapStampCacheMaxEntries 限制单会话跨页位图印章XObject缓存的最大条目数
const pdfBitmapStampCacheMaxEntries = 128

// pdfFastHashSeed1与pdfFastHashSeed2为进程级高速128位非加密去重哈希种子
var (
	pdfFastHashSeed1 = maphash.MakeSeed()
	pdfFastHashSeed2 = maphash.MakeSeed()
)

// pdfRendererCtxKey 用于在页面渲染Context中传递当前PDF渲染器
type pdfRendererCtxKey struct{}

// pdfRawCacheKey 按只读底层源与规范化包路径跨派生阅读器复用原始图像流缓存
type pdfRawCacheKey struct {
	archiveID uint64
	zip       *zip.Reader
	fastZip   *fastZipReader
	encrypted *encryptedPackageSource
	memPtr    *byte
	memLen    int
	reader    *Reader
	path      string
}

// pdfImageCacheKey 按图像来源键、降采样目标尺寸与插值模式复用PDF图像XObject
type pdfImageCacheKey struct {
	key         any
	target      image.Point
	interpolate int8
}

// pdfTemplateFormKey 按模板页、页面尺寸、视口偏移、打印模式与高清替代策略复用PDF模板Form
type pdfTemplateFormKey struct {
	template      *PageContent
	width         float64
	height        float64
	offsetX       float64
	offsetY       float64
	printing      bool
	printContents string
	highRes       bool
}

// pdfStampFormKey 按印章OFD内容摘要、打印配置、注释开关、分辨率档位、页面缩放与非标准兼容选项复用PDF印章Form集合
type pdfStampFormKey struct {
	digest           [16]byte
	printing         bool
	printContents    string
	annotations      bool
	highRes          bool
	scaleStep        int
	ignorePathCase   bool
	relaxMask        bool
	transparentWhite bool
	group            bool
}

// pdfCompositeFormKey 按复合图元定义、页面资源作用域、图案页变换、打印模式、分辨率、缩放档位与透明组隔离复用PDF Form
type pdfCompositeFormKey struct {
	unit           *CompositeGraphicUnit
	pageScope      *pdfPageScopeNode
	hasPatternPage bool
	patternPage    [6]float64
	printing       bool
	printContents  string
	highRes        bool
	scaleStep      int
	group          bool
}

// pdfEncodedImageEntry 保存并发去重编码后的PDF图像XObject待写出状态
type pdfEncodedImageEntry struct {
	done       chan struct{}
	canceled   bool
	name       pdfgo.Name
	ref        pdfgo.Reference
	smaskRef   pdfgo.Reference
	encoded    codecpdf.EncodedImageStream
	rawSource  *pdfRawImage
	releaseRaw func()
	err        error
}

// pdfFormEntry 保存并发去重编译后的PDF Form XObject待写出状态
type pdfFormEntry struct {
	done              chan struct{}
	waitingOn         *pdfFormEntry
	finished          bool
	canceled          bool
	empty             bool
	name              pdfgo.Name
	ref               pdfgo.Reference
	width             float64
	height            float64
	transparencyGroup bool
	resources         *codecpdf.ContentResources
	data              []byte
	compressed        bool
	err               error
}

// pdfTilingPatternKey 按底纹定义、页面资源作用域、PDF变换矩阵、步距、反射方式与渲染配置去重原生PDF Tiling Pattern
type pdfTilingPatternKey struct {
	pattern          *Pattern
	pageScope        *pdfPageScopeNode
	matrix           [6]float64
	width            float64
	height           float64
	xstep            float64
	ystep            float64
	reflect          string
	printing         bool
	printContents    string
	highRes          bool
	scaleStep        int
	ignorePathCase   bool
	relaxMask        bool
	transparentWhite bool
}

// pdfTilingPatternEntry 保存并发去重编译后的原生PDF彩色Tiling Pattern流待写出状态
type pdfTilingPatternEntry struct {
	done       chan struct{}
	canceled   bool
	empty      bool
	name       pdfgo.Name
	ref        pdfgo.Reference
	width      float64
	height     float64
	xstep      float64
	ystep      float64
	matrix     [6]float64
	resources  *codecpdf.ContentResources
	data       []byte
	compressed bool
	err        error
}

// pdfStampPageForm 保存单页OFD印章编译后的Form引用及原始物理尺寸
type pdfStampPageForm struct {
	name   pdfgo.Name
	ref    pdfgo.Reference
	width  float64
	height float64
}

// pdfStampFormGroup 保存整枚OFD印章的多页Form缓存项
type pdfStampFormGroup struct {
	done     chan struct{}
	canceled bool
	forms    []pdfStampPageForm
	err      error
}

// pdfBitmapStampKey 按位图印章指纹、长度及兼容透明度标志标识跨页复用的PDF位图印章XObject
type pdfBitmapStampKey struct {
	hash             [16]byte
	length           int
	transparentWhite bool
	alpha            uint8
}

// pdfBitmapStampEntry 保存并发去重编码后的位图印章PDF图像XObject引用与像素尺寸
type pdfBitmapStampEntry struct {
	done     chan struct{}
	canceled bool
	name     pdfgo.Name
	ref      pdfgo.Reference
	w        int
	h        int
	err      error
}

// pdfFontSourceKey 按字体字节摘要与声明样式去重缓存PDF输出字体来源
type pdfFontSourceKey struct {
	digest [32]byte
	bold   bool
	italic bool
}

// pdfGlyphItem 保存同基线批量输出的单个字形及局部横坐标
type pdfGlyphItem struct {
	glyph textGlyph
	id    uint16
	x     float64
}

// pdfStreamSession 管理整份PDF输出期间并发安全的共享字体、图像、Form、底纹及图形资源表
type pdfStreamSession struct {
	writer                *pdfgo.StreamWriter
	writeMu               sync.Mutex
	writeErr              error
	compression           CompressionOptions
	compress              bool
	compressLevel         int
	fonts                 *codecpdf.FontRegistry
	graphics              *codecpdf.GraphicResourceRegistry
	fontMu                sync.RWMutex
	fontSources           map[pdfFontSourceKey]*codecpdf.FontSource
	rawMu                 sync.Mutex
	rawCache              map[pdfRawCacheKey]*pdfRawImage
	rawDigest             map[[16]byte]*pdfRawImage
	imgMu                 sync.Mutex
	imgEntries            map[pdfImageCacheKey]*pdfEncodedImageEntry
	imgSeq                int
	imgUniqueSeq          atomic.Uint64
	pendingImages         []*pdfEncodedImageEntry
	pendingImageBytes     int
	bitmapStampMu         sync.Mutex
	bitmapStamps          map[pdfBitmapStampKey]*pdfBitmapStampEntry
	pageRendererPool      sync.Pool
	formScratchPool       sync.Pool
	formMu                sync.Mutex
	formSeq               int
	tilingSeq             int
	sharedTemplates       map[*PageContent]bool
	templateForms         map[pdfTemplateFormKey]*pdfFormEntry
	stampSizes            map[[16]byte][2]float64
	stampForms            map[pdfStampFormKey]*pdfStampFormGroup
	compForms             map[pdfCompositeFormKey]*pdfFormEntry
	tilingPatterns        map[pdfTilingPatternKey]*pdfTilingPatternEntry
	pageScopes            map[pdfPageScopeNode]*pdfPageScopeNode
	pendingForms          []*pdfFormEntry
	pendingTilingPatterns []*pdfTilingPatternEntry
	contentRefs           map[pdfContentHashKey]pdfgo.Reference
}

// pdfRenderer PDF单遍流式页面与Form渲染器，直接实现原生PageVisitor与Form复用协议
type pdfRenderer struct {
	session           *pdfStreamSession
	ctx               context.Context
	renderer          *Renderer
	geometry          GeometryBackend
	zw                *gfxgo.ZlibWriter
	zbuf              []byte
	activeComp        *pdfFormEntry
	width             float64
	height            float64
	content           *codecpdf.ContentBuilder
	contentStack      []*codecpdf.ContentBuilder
	sizeStack         [][2]float64
	groupAlphas       []uint8
	glyphUnicode      map[*codecpdf.FontSource]map[uint16]rune
	localFontSources  map[pdfFontSourceKey]*codecpdf.FontSource
	localFontEntries  map[*codecpdf.FontSource]*codecpdf.FontEntry
	localBoundUnicode map[*codecpdf.FontEntry]map[uint16]rune
	lastFontID        string
	lastFontDef       *Font
	lastFontPrepared  *PreparedFont
	lastFontMetrics   FontMetrics
	lastFontSrc       *codecpdf.FontSource
	lastFontEntry     *codecpdf.FontEntry
	lastFontBold      bool
	lastFontItalic    bool
	lastFontAscent    uint16
	lastFontUPEM      uint16
	textGlyphBuf      []pdfTextPreparedGlyph
	textBatchBuf      []pdfGlyphItem
	textCodeGlyphBuf  []codecpdf.TextGlyph
	textBatchIDs      map[uint16]bool
	trEntryBuf        []textGlyphTransformEntry
	trGlyphBuf        []textGlyph
	tcGlyphScratch    []textGlyph
	pathSegBuf        []codecpdf.SimplePathSeg
	imageScale        float64
	imageError        error
	pattern           bool
	patternReferences map[*Pattern]bool
	patternPage       *Matrix
	text              PageText
}

// pdfTextPreparedGlyph 保存单遍解析完成的原生PDF字形定位、缺失回退标记与原文绑定信息
type pdfTextPreparedGlyph struct {
	id            uint16
	text          string
	rawText       string
	bindRune      rune
	posX          float64
	posY          float64
	px            float64
	py            float64
	breakBatch    bool
	lineBreak     bool
	fromTransform bool
	missing       bool
}

// pdfRawSource 记录直通原始图像所属的阅读器、包路径及RGBA分流开关，供按需重载与像素回退解码复用
type pdfRawSource struct {
	reader       *Reader
	path         string
	allowRGBAPNG bool
}

// pdfRawImage 封装可直通写入PDF的JPEG、PNG、JPX或JBIG2原始图像流，支持池化句柄托管、引用计数与按需重载
type pdfRawImage struct {
	mu        sync.Mutex
	raw       *codecpdf.RawImage
	release   func()
	refCount  int
	released  bool
	sources   []pdfRawSource
	reloadRaw func(context.Context, *Reader) (codecpdf.RawImage, func(), error)
	decode    func(context.Context, *Reader) (image.Image, error)
}

// pdfTextFallbackCtx 封装原生PDF文本逐字缺失回退所需的描边样式与渲染状态
type pdfTextFallbackCtx struct {
	state         RenderState
	style         semanticStyle
	linear        Matrix
	shading       Matrix
	nonUniform    bool
	invisibleText bool
	objAlpha      uint8
}

// pdfFastHash128 使用双种子硬件加速maphash计算进程内128位高速非加密指纹
// 入参: data 输入字节
// 返回: [16]byte 128位指纹
func pdfFastHash128(data []byte) [16]byte {
	var sum [16]byte
	binary.LittleEndian.PutUint64(sum[:8], maphash.Bytes(pdfFastHashSeed1, data))
	binary.LittleEndian.PutUint64(sum[8:], maphash.Bytes(pdfFastHashSeed2, data))
	return sum
}

// pdfFastDigest32 将进程内128位非加密指纹及长度填充为32字节摘要键
// 入参: data 输入字节
// 返回: [32]byte 32字节去重键
func pdfFastDigest32(data []byte) [32]byte {
	h := pdfFastHash128(data)
	var out [32]byte
	copy(out[:16], h[:])
	binary.LittleEndian.PutUint64(out[16:24], uint64(len(data)))
	out[24] = 0x5A
	return out
}

// sliceSharesBacking 判断子切片是否共享父切片底层数组，用于安全托管池化ZIP只读视图生命周期
// 入参: sub 子切片, base 父切片
// 返回: bool 是否共享同一底层内存区间
func sliceSharesBacking(sub, base []byte) bool {
	if len(sub) == 0 || len(base) == 0 {
		return false
	}
	baseStart := uintptr(unsafe.Pointer(unsafe.SliceData(base)))
	baseEnd := baseStart + uintptr(len(base))
	subPtr := uintptr(unsafe.Pointer(unsafe.SliceData(sub)))
	return subPtr >= baseStart && subPtr < baseEnd
}

// pdfFlipY 返回将OFD左上角原点页面坐标映射到PDF左下角原点毫米坐标的反射矩阵
// 入参: height 页面或表单高度(毫米)
// 返回: gfxgo.Matrix 反射变换矩阵
func pdfFlipY(height float64) gfxgo.Matrix {
	return gfxgo.Affine(1, 0, 0, -1, 0, height)
}

// pdfGeometryClipPath 将OFD页面坐标裁剪路径转换为PDF左下角原点毫米坐标路径
// 入参: clip 页面坐标裁剪路径, height 页面高度(毫米)
// 返回: gfxgo.Path PDF坐标裁剪路径, error 路径校验错误
func pdfGeometryClipPath(clip *GeometryPath, height float64) (gfxgo.Path, error) {
	if clip == nil || len(*clip) == 0 {
		return gfxgo.Path{}, nil
	}
	gp, err := geometryToGfxPath(*clip)
	if err != nil {
		return gfxgo.Path{}, err
	}
	return gp.Transform(pdfFlipY(height)), nil
}

// newPDFStreamSession 创建支持多核并发资源登记的PDF流式写出共享会话
// 入参: writer 流式PDF写出器, compression 压缩选项
// 返回: *pdfStreamSession 共享会话实例
func newPDFStreamSession(writer *pdfgo.StreamWriter, compression CompressionOptions) *pdfStreamSession {
	level := zlib.DefaultCompression
	if compression.Mode != CompressionUnchanged {
		level = zlib.BestCompression
	}
	s := &pdfStreamSession{
		writer:         writer,
		compression:    compression,
		compress:       true,
		compressLevel:  level,
		fontSources:    make(map[pdfFontSourceKey]*codecpdf.FontSource),
		rawCache:       make(map[pdfRawCacheKey]*pdfRawImage),
		rawDigest:      make(map[[16]byte]*pdfRawImage),
		imgEntries:     make(map[pdfImageCacheKey]*pdfEncodedImageEntry),
		bitmapStamps:   make(map[pdfBitmapStampKey]*pdfBitmapStampEntry),
		templateForms:  make(map[pdfTemplateFormKey]*pdfFormEntry),
		stampSizes:     make(map[[16]byte][2]float64),
		stampForms:     make(map[pdfStampFormKey]*pdfStampFormGroup),
		compForms:      make(map[pdfCompositeFormKey]*pdfFormEntry),
		tilingPatterns: make(map[pdfTilingPatternKey]*pdfTilingPatternEntry),
		pageScopes:     make(map[pdfPageScopeNode]*pdfPageScopeNode),
		contentRefs:    make(map[pdfContentHashKey]pdfgo.Reference),
	}
	s.fonts = codecpdf.NewFontRegistry(writer.AllocRef, true, true, level)
	s.graphics = codecpdf.NewGraphicResourceRegistry(writer.AllocRef)
	return s
}

// newPDFPageRenderer 为单页创建独占的流式PDF渲染器
// 入参: session 共享PDF会话, ctx 取消Context, r 渲染器, width 页面宽度(毫米), height 页面高度(毫米)
// 返回: *pdfRenderer 页面渲染器
func newPDFPageRenderer(session *pdfStreamSession, ctx context.Context, r *Renderer, width, height float64) *pdfRenderer {
	geom, _ := r.Geometry()
	return &pdfRenderer{
		session:  session,
		ctx:      ctx,
		renderer: r,
		geometry: geom,
		width:    width,
		height:   height,
		content:  codecpdf.NewContentBuilder(session),
	}
}

// newPDFFormRenderer 为PDF Form XObject或Tiling Pattern创建独占流式渲染器，复用所属工作Goroutine的ZlibWriter
// 入参: session 共享PDF会话, ctx 取消Context, r 渲染器, width 表单宽度(毫米), height 表单高度(毫米), zw 可选复用的ZlibWriter
// 返回: *pdfRenderer 表单渲染器
func newPDFFormRenderer(session *pdfStreamSession, ctx context.Context, r *Renderer, width, height float64, zw *gfxgo.ZlibWriter) *pdfRenderer {
	geom, _ := r.Geometry()
	return &pdfRenderer{
		session:  session,
		ctx:      ctx,
		renderer: r,
		geometry: geom,
		zw:       zw,
		width:    width,
		height:   height,
		content:  codecpdf.NewFormContentBuilder(session),
	}
}

// pdfCanJoinTextBatch 判断下一字形是否满足紧邻同基线且在合理步进窗口内的TJ批合并条件
// 入参: fontSrc 字体来源, batch 当前批字形, batchY 批基线纵坐标, posX/posY 候选字形局部坐标, sizeMM 毫米字号, hScale 水平缩放, mmPerEm 单位EM毫米数, gid 候选字形号, isCFF 是否CFF字体, batchIDs CFF批内字形去重表
// 返回: bool 是否允许并入当前TJ批
func pdfCanJoinTextBatch(fontSrc *codecpdf.FontSource, batch []pdfGlyphItem, batchY, posX, posY, sizeMM, hScale, mmPerEm float64, gid uint16, isCFF bool, batchIDs map[uint16]bool) bool {
	if len(batch) == 0 {
		return true
	}
	if math.Abs(posY-batchY) > 1e-4*math.Max(1, sizeMM) {
		return false
	}
	if isCFF && !batchIDs[gid] && len(batchIDs) >= 228 {
		return false
	}
	unitScale := hScale * mmPerEm
	if unitScale <= 0 {
		return false
	}
	prev := batch[len(batch)-1]
	stepMM := posX - prev.x
	emMM := sizeMM * hScale
	if stepMM < -0.25*emMM {
		return false
	}
	prevAdvMM := float64(fontSrc.SFNT.GlyphAdvance(prev.id)) * unitScale
	extraGapMM := stepMM - prevAdvMM
	if extraGapMM > 2.0*emMM || extraGapMM < -0.5*emMM {
		return false
	}
	delta := posX - batch[0].x
	target := math.Round(delta / unitScale)
	return math.Abs(target) < 1e7 && math.Abs(target*unitScale-delta) <= 1e-3
}

// pdfIsWhitespaceText 判断字符片段是否全为无需绘制轮廓的纯空白字符
// 入参: s 字符片段
// 返回: bool 是否非空且全部为空白符
func pdfIsWhitespaceText(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// pdfIsBaselineJump 判断单TextCode内相邻两字形在垂直于阅读方向上是否发生超半字号折行跃变
// 入参: readDir 阅读方向角度, prevX/prevY 前一字形局部坐标, posX/posY 当前字形局部坐标, sizeMM 毫米字号
// 返回: bool 是否发生基线折行跃变
func pdfIsBaselineJump(readDir int, prevX, prevY, posX, posY, sizeMM float64) bool {
	if sizeMM <= 0 {
		return false
	}
	if readDir == 90 || readDir == 270 {
		return math.Abs(posX-prevX) > 0.5*sizeMM
	}
	return math.Abs(posY-prevY) > 0.5*sizeMM
}

// pdfSingleGlyphID 解析可直接合并为批量PDF字形输出的唯一GID
// 入参: fontSrc 字体来源, glyph 绘制字形
// 返回: uint16 字形编号, bool 是否可作为单字形批量输出
func pdfSingleGlyphID(fontSrc *codecpdf.FontSource, glyph textGlyph) (uint16, bool) {
	if fontSrc == nil || fontSrc.SFNT == nil {
		return 0, false
	}
	if glyph.GlyphID > 0 && glyph.GlyphID <= 0xFFFF {
		return uint16(glyph.GlyphID), true
	}
	if glyph.GlyphID < 0 {
		if ch, sz := utf8.DecodeRuneInString(glyph.Text); sz > 0 && sz == len(glyph.Text) {
			if id := fontSrc.SFNT.GlyphIndex(ch); id != 0 {
				return id, true
			}
		}
	}
	return 0, false
}

// pdfTextCodeMayBreak 快速判断TextCode是否携带垂直于阅读方向的增量偏移字段
// 入参: code 文本编码段, readDir 阅读方向
// 返回: bool 是否可能存在内部折行跃变
func pdfTextCodeMayBreak(code TextCode, readDir int) bool {
	if readDir == 90 || readDir == 270 {
		return code.DeltaX != ""
	}
	return code.DeltaY != ""
}

// pdfTextCodeHasBaselineJump 检测单个TextCode内部是否出现超过0.5倍字号的基线跃变
// 入参: code 文本编码段, readDir 阅读方向, sizeMM 毫米字号
// 返回: bool 是否发生内部折行
func pdfTextCodeHasBaselineJump(code TextCode, readDir int, sizeMM float64) bool {
	if sizeMM <= 0 || !pdfTextCodeMayBreak(code, readDir) {
		return false
	}
	count := textCodeRuneCount(code.Value)
	if count <= 1 {
		return false
	}
	positioner := NewTextPositioner(code, readDir)
	prev := positioner.Next()
	for i := 1; i < count; i++ {
		cur := positioner.Next()
		if pdfIsBaselineJump(readDir, prev.X, prev.Y, cur.X, cur.Y, sizeMM) {
			return true
		}
		prev = cur
	}
	return false
}

// probePDFRawJPEG 单遍扫描JPEG标记结构并校验8位灰度或YCbCr直通前置条件
// 入参: ctx 取消Context, data JPEG原始字节, checkColor 是否对携带ICC的配置校验非sRGB变换
// 返回: int 宽度, int 高度, string PDF颜色空间名, bool 是否允许零重编码直通
func probePDFRawJPEG(ctx context.Context, data []byte, checkColor bool) (int, int, string, bool) {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 0, 0, "", false
	}
	hasSOF := false
	hasSOS := false
	hasICC := false
	hasAdobe := false
	var adobeTransform byte
	var width, height, numComp int
	var compIDs [3]byte
	i := 2
	for i < len(data) {
		if data[i] != 0xFF {
			return 0, 0, "", false
		}
		for i < len(data) && data[i] == 0xFF {
			i++
		}
		if i >= len(data) {
			return 0, 0, "", false
		}
		marker := data[i]
		i++
		if marker == 0x00 || marker == 0xD8 {
			return 0, 0, "", false
		}
		if marker == 0xD9 {
			if !hasSOF || !hasSOS || width <= 0 || height <= 0 {
				return 0, 0, "", false
			}
			if uint64(width) > (128<<20)/uint64(height) {
				return 0, 0, "", false
			}
			colorSpace := ""
			switch numComp {
			case 1:
				colorSpace = "DeviceGray"
			case 3:
				if (compIDs[0] == 'R' && compIDs[1] == 'G' && compIDs[2] == 'B') || (hasAdobe && adobeTransform == 0) {
					return 0, 0, "", false
				}
				colorSpace = "DeviceRGB"
			default:
				return 0, 0, "", false
			}
			if hasICC && checkColor {
				enc, _, err := baseimage.DecodeContext(ctx, data)
				if err != nil {
					return 0, 0, "", false
				}
				encoded, ok := wrapEncodedImage(enc).(*EncodedImage)
				if !ok || encoded.inner == nil || encoded.inner.NeedsColorTransform() {
					return 0, 0, "", false
				}
			}
			return width, height, colorSpace, true
		}
		if marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			continue
		}
		if i+2 > len(data) {
			return 0, 0, "", false
		}
		segLen := int(data[i])<<8 | int(data[i+1])
		if segLen < 2 || i+segLen > len(data) {
			return 0, 0, "", false
		}
		payload := data[i+2 : i+segLen]
		if marker >= 0xC0 && marker <= 0xCF && marker != 0xC4 && marker != 0xC8 && marker != 0xCC {
			if marker != 0xC0 && marker != 0xC1 && marker != 0xC2 {
				return 0, 0, "", false
			}
			if hasSOF || len(payload) < 6 {
				return 0, 0, "", false
			}
			precision := payload[0]
			h := int(payload[1])<<8 | int(payload[2])
			w := int(payload[3])<<8 | int(payload[4])
			nc := int(payload[5])
			if precision != 8 || w <= 0 || h <= 0 || (nc != 1 && nc != 3) || len(payload) != 6+nc*3 {
				return 0, 0, "", false
			}
			for c := range nc {
				compIDs[c] = payload[6+c*3]
				hv := payload[6+c*3+1]
				if (hv>>4) == 0 || (hv&0x0F) == 0 {
					return 0, 0, "", false
				}
			}
			width, height, numComp = w, h, nc
			hasSOF = true
		} else if marker == 0xE2 {
			if len(payload) >= 14 && bytes.HasPrefix(payload, []byte("ICC_PROFILE\x00")) {
				hasICC = true
			}
		} else if marker == 0xEE {
			if len(payload) >= 12 && bytes.HasPrefix(payload, []byte("Adobe")) {
				hasAdobe = true
				adobeTransform = payload[11]
			}
		} else if marker == 0xDA {
			if !hasSOF || segLen < 6 {
				return 0, 0, "", false
			}
			hasSOS = true
			i += segLen
			for i < len(data) {
				idx := bytes.IndexByte(data[i:], 0xFF)
				if idx < 0 {
					return 0, 0, "", false
				}
				i += idx
				if i+1 >= len(data) {
					return 0, 0, "", false
				}
				if data[i+1] == 0x00 {
					i += 2
					continue
				}
				j := i + 1
				for j < len(data) && data[j] == 0xFF {
					j++
				}
				if j >= len(data) {
					return 0, 0, "", false
				}
				next := data[j]
				if next >= 0xD0 && next <= 0xD7 {
					i = j + 1
					continue
				}
				if next == 0x00 {
					return 0, 0, "", false
				}
				i = j - 1
				break
			}
			continue
		}
		i += segLen
	}
	return 0, 0, "", false
}

// probePDFRawPNG 按ISO 32000-1第7.4.4.3节严格白名单校验非交错8位PNG并返回IDAT直通流描述
// 入参: ctx 取消Context, data PNG原始字节, checkColor 是否对色彩辅助块校验非sRGB变换
// 返回: *codecpdf.RawImage 直通图像流，不满足白名单时返回nil
func probePDFRawPNG(ctx context.Context, data []byte, checkColor bool) *codecpdf.RawImage {
	if len(data) < 33 || !baseimage.IsPNG(data) {
		return nil
	}
	if binary.BigEndian.Uint32(data[8:12]) != 13 || string(data[12:16]) != "IHDR" {
		return nil
	}
	if crc32.ChecksumIEEE(data[12:29]) != binary.BigEndian.Uint32(data[29:33]) {
		return nil
	}
	ihdr := data[16:29]
	wU32 := binary.BigEndian.Uint32(ihdr[0:4])
	hU32 := binary.BigEndian.Uint32(ihdr[4:8])
	if wU32 == 0 || hU32 == 0 || wU32 > 0x7FFFFFFF || hU32 > 0x7FFFFFFF {
		return nil
	}
	w, h := int(wU32), int(hU32)
	if uint64(w) > (128<<20)/uint64(h) {
		return nil
	}
	bitDepth, colorType, compression, filter, interlace := ihdr[8], ihdr[9], ihdr[10], ihdr[11], ihdr[12]
	if bitDepth != 8 || compression != 0 || filter != 0 || interlace != 0 || (colorType != 0 && colorType != 2 && colorType != 3) {
		return nil
	}
	var plte []byte
	seenPLTE := false
	seenIDAT := false
	idatClosed := false
	seenIEND := false
	hasColorChunk := false
	idatCount := 0
	var firstIDAT []byte
	var idatBuf []byte
	offset := 33
	for offset < len(data) {
		if ctx.Err() != nil {
			return nil
		}
		if offset+12 > len(data) {
			return nil
		}
		chunkLen := binary.BigEndian.Uint32(data[offset : offset+4])
		if chunkLen > 0x7FFFFFFF || uint64(offset)+12+uint64(chunkLen) > uint64(len(data)) {
			return nil
		}
		n := int(chunkLen)
		typeBytes := data[offset+4 : offset+8]
		payload := data[offset+8 : offset+8+n]
		crc := binary.BigEndian.Uint32(data[offset+8+n : offset+12+n])
		if crc32.ChecksumIEEE(data[offset+4:offset+8+n]) != crc {
			return nil
		}
		offset += 12 + n
		kind := string(typeBytes)
		switch kind {
		case "IHDR", "tRNS", "cICP", "mDCV", "cLLI", "sBIT", "acTL", "fcTL", "fdAT":
			return nil
		case "PLTE":
			if seenPLTE || seenIDAT || colorType == 0 || n < 3 || n > 768 || n%3 != 0 {
				return nil
			}
			seenPLTE = true
			plte = payload
		case "IDAT":
			if idatClosed || (colorType == 3 && !seenPLTE) {
				return nil
			}
			seenIDAT = true
			if n > 0 {
				if idatCount == 0 {
					firstIDAT = payload
				} else if idatCount == 1 {
					idatBuf = make([]byte, 0, max(len(firstIDAT)+n, len(data)-offset+len(firstIDAT)+n))
					idatBuf = append(idatBuf, firstIDAT...)
					idatBuf = append(idatBuf, payload...)
				} else {
					idatBuf = append(idatBuf, payload...)
				}
				idatCount++
			}
		case "IEND":
			if n != 0 || offset != len(data) {
				return nil
			}
			seenIEND = true
		default:
			if seenIDAT {
				idatClosed = true
			}
			if typeBytes[0]&0x20 == 0 {
				return nil
			}
			if kind == "iCCP" || kind == "gAMA" || kind == "cHRM" {
				hasColorChunk = true
			}
		}
		if seenIEND {
			break
		}
	}
	if !seenIEND || !seenIDAT || (colorType == 3 && !seenPLTE) {
		return nil
	}
	idat := firstIDAT
	if idatCount > 1 {
		idat = idatBuf
	}
	if len(idat) < 6 {
		return nil
	}
	cmf, flg := idat[0], idat[1]
	if cmf&0x0F != 8 || (cmf>>4) > 7 || (uint16(cmf)<<8|uint16(flg))%31 != 0 || flg&0x20 != 0 {
		return nil
	}
	if hasColorChunk && checkColor {
		enc, _, err := baseimage.DecodeContext(ctx, data)
		if err != nil {
			return nil
		}
		encoded, ok := wrapEncodedImage(enc).(*EncodedImage)
		if !ok || encoded.inner == nil || encoded.inner.NeedsColorTransform() {
			return nil
		}
	}
	colors := 1
	plteCount := 0
	switch colorType {
	case 0:
		colors = 1
	case 2:
		colors = 3
	case 3:
		colors = 1
		plteCount = len(plte) / 3
	}
	if !verifyPNGIDATStream(ctx, idat, w, h, colors, plteCount) {
		return nil
	}
	raw := &codecpdf.RawImage{
		Filter:           "FlateDecode",
		Width:            w,
		Height:           h,
		BitsPerComponent: 8,
		Data:             idat,
	}
	switch colorType {
	case 0:
		raw.ColorSpace = "DeviceGray"
	case 2:
		raw.ColorSpace = "DeviceRGB"
	case 3:
		raw.ColorSpaceObj = pdfgo.Array{pdfgo.Name("Indexed"), pdfgo.Name("DeviceRGB"), pdfgo.Integer(plteCount - 1), pdfgo.String(plte)}
	}
	raw.DecodeParms = pdfgo.Dictionary{
		"Predictor":        pdfgo.Integer(15),
		"Colors":           pdfgo.Integer(colors),
		"BitsPerComponent": pdfgo.Integer(8),
		"Columns":          pdfgo.Integer(w),
	}
	return raw
}

// probePDFRawRGBAPNG 校验非交错8位RGBA PNG结构与zlib头并返回流式RGB+SMask分流描述，免整图NRGBA分配
// 入参: ctx 取消Context, data PNG原始字节, checkColor 是否对色彩辅助块校验非sRGB变换
// 返回: *codecpdf.RawImage 流式RGBA描述，不满足条件时返回nil
func probePDFRawRGBAPNG(ctx context.Context, data []byte, checkColor bool) *codecpdf.RawImage {
	if len(data) < 33 || !baseimage.IsPNG(data) {
		return nil
	}
	if binary.BigEndian.Uint32(data[8:12]) != 13 || string(data[12:16]) != "IHDR" {
		return nil
	}
	if crc32.ChecksumIEEE(data[12:29]) != binary.BigEndian.Uint32(data[29:33]) {
		return nil
	}
	ihdr := data[16:29]
	wU32 := binary.BigEndian.Uint32(ihdr[0:4])
	hU32 := binary.BigEndian.Uint32(ihdr[4:8])
	if wU32 == 0 || hU32 == 0 || wU32 > 0x7FFFFFFF || hU32 > 0x7FFFFFFF {
		return nil
	}
	w, h := int(wU32), int(hU32)
	if uint64(w) > (128<<20)/uint64(h) {
		return nil
	}
	bitDepth, colorType, compression, filter, interlace := ihdr[8], ihdr[9], ihdr[10], ihdr[11], ihdr[12]
	if bitDepth != 8 || colorType != 6 || compression != 0 || filter != 0 || interlace != 0 {
		return nil
	}
	seenIDAT := false
	idatClosed := false
	seenIEND := false
	hasColorChunk := false
	idatCount := 0
	var firstIDAT []byte
	var idatBuf []byte
	offset := 33
	for offset < len(data) {
		if ctx.Err() != nil {
			return nil
		}
		if offset+12 > len(data) {
			return nil
		}
		chunkLen := binary.BigEndian.Uint32(data[offset : offset+4])
		if chunkLen > 0x7FFFFFFF || uint64(offset)+12+uint64(chunkLen) > uint64(len(data)) {
			return nil
		}
		n := int(chunkLen)
		typeBytes := data[offset+4 : offset+8]
		payload := data[offset+8 : offset+8+n]
		crc := binary.BigEndian.Uint32(data[offset+8+n : offset+12+n])
		if crc32.ChecksumIEEE(data[offset+4:offset+8+n]) != crc {
			return nil
		}
		offset += 12 + n
		kind := string(typeBytes)
		switch kind {
		case "IHDR", "tRNS", "cICP", "mDCV", "cLLI", "sBIT", "acTL", "fcTL", "fdAT":
			return nil
		case "IDAT":
			if idatClosed {
				return nil
			}
			seenIDAT = true
			if n > 0 {
				if idatCount == 0 {
					firstIDAT = payload
				} else if idatCount == 1 {
					idatBuf = make([]byte, 0, max(len(firstIDAT)+n, len(data)-offset+len(firstIDAT)+n))
					idatBuf = append(idatBuf, firstIDAT...)
					idatBuf = append(idatBuf, payload...)
				} else {
					idatBuf = append(idatBuf, payload...)
				}
				idatCount++
			}
		case "IEND":
			if n != 0 || offset != len(data) {
				return nil
			}
			seenIEND = true
		default:
			if seenIDAT {
				idatClosed = true
			}
			if typeBytes[0]&0x20 == 0 {
				return nil
			}
			if kind == "iCCP" || kind == "gAMA" || kind == "cHRM" {
				hasColorChunk = true
			}
		}
		if seenIEND {
			break
		}
	}
	if !seenIEND || !seenIDAT {
		return nil
	}
	idat := firstIDAT
	if idatCount > 1 {
		idat = idatBuf
	}
	if len(idat) < 6 {
		return nil
	}
	cmf, flg := idat[0], idat[1]
	if cmf&0x0F != 8 || (cmf>>4) > 7 || (uint16(cmf)<<8|uint16(flg))%31 != 0 || flg&0x20 != 0 {
		return nil
	}
	if hasColorChunk && checkColor {
		enc, _, err := baseimage.DecodeContext(ctx, data)
		if err != nil {
			return nil
		}
		encoded, ok := wrapEncodedImage(enc).(*EncodedImage)
		if !ok || encoded.inner == nil || encoded.inner.NeedsColorTransform() {
			return nil
		}
	}
	return &codecpdf.RawImage{
		Filter:           "PNGRGBA",
		Width:            w,
		Height:           h,
		BitsPerComponent: 8,
		ColorSpace:       "DeviceRGB",
		Data:             idat,
	}
}

// acquirePNGIDATZlibReader 从gfxgo全局强热池借用并重置zlib解压器
// 入参: src 源字节读取器
// 返回: io.ReadCloser zlib解压器, error 流头错误
func acquirePNGIDATZlibReader(src io.Reader) (io.ReadCloser, error) {
	return gfxgo.AcquireZlibReader(src)
}

// releasePNGIDATZlibReader 将zlib解压器归还gfxgo全局强热池
// 入参: zr zlib解压器
func releasePNGIDATZlibReader(zr io.ReadCloser) {
	if z, ok := zr.(*gfxgo.ZlibReader); ok {
		gfxgo.ReleaseZlibReader(z)
	}
}

// verifyPNGIDATStream 流式校验PNG的IDAT压缩流长度、每行滤波类型、SIMD反滤波调色板索引及Adler-32完整性
// 入参: ctx 取消Context, idat 合并后的IDAT载荷, w/h 图像宽高, colors 每像素字节数, plteCount 索引色调色板条目数(非索引为0)
// 返回: bool 流结构与校验和是否完好
func verifyPNGIDATStream(ctx context.Context, idat []byte, w, h, colors, plteCount int) bool {
	if w <= 0 || h <= 0 || colors <= 0 || uint64(w) > uint64(math.MaxInt-1)/uint64(colors) {
		return false
	}
	payloadLen := w * colors
	if payloadLen+1 > 64<<20 {
		return false
	}
	zr, err := acquirePNGIDATZlibReader(bytes.NewReader(idat))
	if err != nil {
		return false
	}
	defer releasePNGIDATZlibReader(zr)
	if plteCount > 0 && plteCount < 256 {
		curBuf := make([]byte, 1+payloadLen)
		prevBuf := make([]byte, 1+payloadLen)
		for y := range h {
			if y&63 == 0 && ctx.Err() != nil {
				return false
			}
			if _, err := io.ReadFull(zr, curBuf); err != nil {
				return false
			}
			filter := curBuf[0]
			if filter > 4 {
				return false
			}
			curRow := curBuf[1:]
			var prevRow []byte
			if y > 0 {
				prevRow = prevBuf[1:]
			}
			gfxgo.UnfilterPNGRow(filter, curRow, prevRow, colors)
			for _, idx := range curRow {
				if int(idx) >= plteCount {
					return false
				}
			}
			prevBuf, curBuf = curBuf, prevBuf
		}
	} else {
		var filterByte [1]byte
		var scratch [32 << 10]byte
		for y := range h {
			if y&63 == 0 && ctx.Err() != nil {
				return false
			}
			if _, err := io.ReadFull(zr, filterByte[:]); err != nil {
				return false
			}
			if filterByte[0] > 4 {
				return false
			}
			rem := payloadLen
			for rem > 0 {
				chunk := min(rem, len(scratch))
				if _, err := io.ReadFull(zr, scratch[:chunk]); err != nil {
					return false
				}
				rem -= chunk
			}
		}
	}
	var extra [1]byte
	if n, err := zr.Read(extra[:]); n != 0 || err != io.EOF {
		return false
	}
	return zr.Close() == nil
}

// tryPDFRawImageMode 检测JPEG、非交错8位PNG、JP2/JPX与JBIG2原始流并按需启用8位RGBA PNG流式分流
// 入参: ctx 取消Context, data 原始图像字节, allowRGBAPNG 是否允许8位RGBA PNG走单遍流式分流
// 返回: *pdfRawImage 可直通图像，不满足条件时为nil
func tryPDFRawImageMode(ctx context.Context, data []byte, allowRGBAPNG bool) *pdfRawImage {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || len(data) == 0 {
		return nil
	}
	if baseimage.IsJPEG(data) {
		if w, h, cs, ok := probePDFRawJPEG(ctx, data, true); ok {
			return &pdfRawImage{raw: &codecpdf.RawImage{Filter: "DCTDecode", Width: w, Height: h, BitsPerComponent: 8, ColorSpace: cs, Data: data}}
		}
		return nil
	}
	if baseimage.IsPNG(data) {
		if len(data) >= 26 && data[25] == 6 {
			if allowRGBAPNG {
				if raw := probePDFRawRGBAPNG(ctx, data, true); raw != nil {
					return &pdfRawImage{raw: raw}
				}
			}
			return nil
		}
		if raw := probePDFRawPNG(ctx, data, true); raw != nil {
			return &pdfRawImage{raw: raw}
		}
		return nil
	}
	if isJP2Container(data) || isJ2KCodestream(data) {
		info, err := baseimage.DecodeJ2KInfoContext(ctx, data, nil)
		if err != nil {
			return nil
		}
		w, h := info.Bounds.Dx(), info.Bounds.Dy()
		if w <= 0 || h <= 0 || len(info.Components) == 0 {
			return nil
		}
		for _, ch := range info.Channels {
			if ch.Type == j2kgo.ChannelOpacity || ch.Type == j2kgo.ChannelPremultiplied {
				return nil
			}
		}
		bpc := info.Components[0].Precision
		if bpc == 0 || bpc > 16 || info.Components[0].Signed {
			return nil
		}
		for _, comp := range info.Components[1:] {
			if comp.Precision != bpc || comp.Signed {
				return nil
			}
		}
		raw := &codecpdf.RawImage{Filter: "JPXDecode", Width: w, Height: h, Data: data}
		if !isJP2Container(data) {
			switch bpc {
			case 1, 2, 4, 8, 16:
			default:
				return nil
			}
			switch len(info.Components) {
			case 1:
				raw.ColorSpace = "DeviceGray"
			case 3:
				raw.ColorSpace = "DeviceRGB"
			default:
				return nil
			}
			raw.BitsPerComponent = int(bpc)
		}
		return &pdfRawImage{raw: raw}
	}
	if isJBIG2File(data) {
		cfg, err := baseimage.DecodeJBIG2ConfigContext(ctx, data)
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.ColorModel != color.GrayModel {
			return nil
		}
		embedded, ok := extractEmbeddedJBIG2(data)
		if !ok {
			decoded, decErr := baseimage.DecodeJBIG2Context(ctx, data)
			if decErr != nil {
				return nil
			}
			var out bytes.Buffer
			if encErr := jbig2.EncodeEmbeddedContext(ctx, &out, decoded, nil); encErr != nil {
				return nil
			}
			embedded = out.Bytes()
		}
		return &pdfRawImage{raw: &codecpdf.RawImage{Filter: "JBIG2Decode", Width: cfg.Width, Height: cfg.Height, BitsPerComponent: 1, ColorSpace: "DeviceGray", Data: embedded}}
	}
	return nil
}

// extractEmbeddedJBIG2 从单页顺序组织JBIG2文件剥离文件头与结束段得到PDF嵌入式流
// 入参: data 独立JBIG2文件字节
// 返回: []byte PDF嵌入式JBIG2流, bool 是否成功剥离
func extractEmbeddedJBIG2(data []byte) ([]byte, bool) {
	dataLen := uint64(len(data))
	if dataLen < 9 || !isJBIG2File(data) {
		return nil, false
	}
	flags := data[8]
	if flags&1 == 0 {
		return nil, false
	}
	pos := uint64(9)
	if flags&2 == 0 {
		if dataLen < 13 {
			return nil, false
		}
		if binary.BigEndian.Uint32(data[9:13]) != 1 {
			return nil, false
		}
		pos = 13
	}
	var out bytes.Buffer
	out.Grow(len(data) - int(pos))
	pageInfos := 0
	for pos < dataLen {
		segStart := pos
		if dataLen-pos < 6 {
			return nil, false
		}
		segNum := binary.BigEndian.Uint32(data[pos : pos+4])
		segFlags := data[pos+4]
		segType := segFlags & 0x3F
		pageAssocLong := segFlags&0x40 != 0
		pos += 5
		refByte := data[pos]
		refCount := uint64(refByte >> 5)
		if refCount <= 4 {
			pos++
		} else if refCount == 7 {
			if dataLen-pos < 4 {
				return nil, false
			}
			refCount = uint64(binary.BigEndian.Uint32(data[pos:pos+4]) & 0x1FFFFFFF)
			retBytes := (refCount + 8) / 8
			if dataLen-pos < 4+retBytes {
				return nil, false
			}
			pos += 4 + retBytes
		} else {
			return nil, false
		}
		refSize := uint64(4)
		if segNum <= 256 {
			refSize = 1
		} else if segNum <= 65536 {
			refSize = 2
		}
		pageAssocSize := uint64(1)
		if pageAssocLong {
			pageAssocSize = 4
		}
		refBytes := refCount * refSize
		if dataLen-pos < refBytes+pageAssocSize+4 {
			return nil, false
		}
		pos += refBytes + pageAssocSize
		segDataLen := binary.BigEndian.Uint32(data[pos : pos+4])
		pos += 4
		if segDataLen == 0xFFFFFFFF || dataLen-pos < uint64(segDataLen) {
			return nil, false
		}
		pos += uint64(segDataLen)
		if segType == 48 {
			pageInfos++
			if pageInfos > 1 {
				return nil, false
			}
		}
		if segType == 49 || segType == 51 {
			continue
		}
		out.Write(data[segStart:pos])
	}
	if out.Len() == 0 {
		return nil, false
	}
	return out.Bytes(), true
}

// pdfContextDone 返回Context取消Channel，空Context返回nil
// 入参: ctx 取消Context
// 返回: <-chan struct{} 取消Channel
func pdfContextDone(ctx context.Context) <-chan struct{} {
	if ctx == nil {
		return nil
	}
	return ctx.Done()
}

// pdfContextErr 返回Context取消错误，空Context返回nil
// 入参: ctx 取消Context
// 返回: error 取消错误
func pdfContextErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

// isPDFCancelError 判断错误是否属于取消或超时导致的失败，避免将其缓存到共享单飞表
// 入参: ctx 取消Context, err 错误信息
// 返回: bool 是否为取消或超时错误
func isPDFCancelError(ctx context.Context, err error) bool {
	return err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (ctx != nil && ctx.Err() != nil))
}

// acquirePageRenderer 从当前PDF会话池借出或创建页面渲染器，跨页复用ContentBuilder与局部暂存切片
// 入参: ctx 取消Context, r 渲染器, width 页面宽度(毫米), height 页面高度(毫米)
// 返回: *pdfRenderer 页面渲染器
func (s *pdfStreamSession) acquirePageRenderer(ctx context.Context, r *Renderer, width, height float64) *pdfRenderer {
	if cached, ok := s.pageRendererPool.Get().(*pdfRenderer); ok && cached != nil {
		cached.resetForPage(ctx, r, width, height)
		return cached
	}
	p := newPDFPageRenderer(s, ctx, r, width, height)
	p.localFontSources = make(map[pdfFontSourceKey]*codecpdf.FontSource, 8)
	return p
}

// releasePageRenderer 清空页面引用并将页面渲染器归还至当前会话池复用
// 入参: p 页面渲染器
func (s *pdfStreamSession) releasePageRenderer(p *pdfRenderer) {
	if s == nil || p == nil {
		return
	}
	p.ctx = nil
	p.renderer = nil
	p.zw = nil
	p.activeComp = nil
	p.clearLastFontCache()
	if cap(p.zbuf) > 1<<20 {
		p.zbuf = nil
	} else {
		p.zbuf = p.zbuf[:0]
	}
	s.pageRendererPool.Put(p)
}

// acquireFormRenderer 从当前PDF会话池借出复用切片缓冲的表单渲染器并绑定全新Form内容构建器
// 入参: ctx 取消Context, r 渲染器, width 表单宽度(毫米), height 表单高度(毫米), zw 可选复用的ZlibWriter
// 返回: *pdfRenderer 表单渲染器
func (s *pdfStreamSession) acquireFormRenderer(ctx context.Context, r *Renderer, width, height float64, zw *gfxgo.ZlibWriter) *pdfRenderer {
	if cached, ok := s.formScratchPool.Get().(*pdfRenderer); ok && cached != nil {
		cached.ctx = ctx
		cached.renderer = r
		if cached.geometry == nil {
			cached.geometry, _ = r.Geometry()
		}
		cached.zw = zw
		cached.activeComp = nil
		cached.width = width
		cached.height = height
		cached.content = codecpdf.NewFormContentBuilder(s)
		cached.contentStack = cached.contentStack[:0]
		cached.sizeStack = cached.sizeStack[:0]
		cached.groupAlphas = cached.groupAlphas[:0]
		cached.clearLastFontCache()
		cached.imageScale = 0
		cached.imageError = nil
		cached.pattern = false
		clear(cached.patternReferences)
		cached.patternPage = nil
		cached.text = PageText{}
		return cached
	}
	return newPDFFormRenderer(s, ctx, r, width, height, zw)
}

// releaseFormRenderer 截断超大暂存切片并归还表单渲染器至当前会话池复用
// 入参: p 表单渲染器
func (s *pdfStreamSession) releaseFormRenderer(p *pdfRenderer) {
	if s == nil || p == nil {
		return
	}
	p.ctx = nil
	p.renderer = nil
	p.zw = nil
	p.activeComp = nil
	p.content = nil
	p.clearLastFontCache()
	if cap(p.zbuf) > 1<<20 {
		p.zbuf = nil
	} else {
		p.zbuf = p.zbuf[:0]
	}
	if cap(p.textGlyphBuf) > 4096 {
		p.textGlyphBuf = nil
	} else {
		p.textGlyphBuf = p.textGlyphBuf[:0]
	}
	if cap(p.textBatchBuf) > 4096 {
		p.textBatchBuf = nil
	} else {
		p.textBatchBuf = p.textBatchBuf[:0]
	}
	if cap(p.textCodeGlyphBuf) > 4096 {
		p.textCodeGlyphBuf = nil
	} else {
		p.textCodeGlyphBuf = p.textCodeGlyphBuf[:0]
	}
	clear(p.textBatchIDs)
	if cap(p.trEntryBuf) > 1024 {
		p.trEntryBuf = nil
	} else {
		p.trEntryBuf = p.trEntryBuf[:0]
	}
	if cap(p.trGlyphBuf) > 4096 {
		p.trGlyphBuf = nil
	} else {
		p.trGlyphBuf = p.trGlyphBuf[:0]
	}
	if cap(p.tcGlyphScratch) > 4096 {
		p.tcGlyphScratch = nil
	} else {
		p.tcGlyphScratch = p.tcGlyphScratch[:0]
	}
	if cap(p.pathSegBuf) > 4096 {
		p.pathSegBuf = nil
	} else {
		p.pathSegBuf = p.pathSegBuf[:0]
	}
	s.formScratchPool.Put(p)
}

// clearLastFontCache 清空页内单槽热字体缓存，防止跨页资源作用域串联
func (p *pdfRenderer) clearLastFontCache() {
	p.lastFontID = ""
	p.lastFontDef = nil
	p.lastFontPrepared = nil
	p.lastFontMetrics = nil
	p.lastFontSrc = nil
	p.lastFontEntry = nil
	p.lastFontBold = false
	p.lastFontItalic = false
	p.lastFontAscent = 0
	p.lastFontUPEM = 0
}

// attachSource 登记直通图像对应的包内来源路径并绑定按需重载与回退像素解码回调
// 入参: reader 所属阅读器, srcPath 规范化包内路径, allowRGBAPNG 是否启用RGBA PNG流式分流
func (p *pdfRawImage) attachSource(reader *Reader, srcPath string, allowRGBAPNG bool) {
	if p == nil || reader == nil || srcPath == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	found := false
	for i := range p.sources {
		if p.sources[i].reader == reader && p.sources[i].path == srcPath {
			if allowRGBAPNG {
				p.sources[i].allowRGBAPNG = true
			}
			found = true
			break
		}
	}
	if !found {
		p.sources = append(p.sources, pdfRawSource{reader: reader, path: srcPath, allowRGBAPNG: allowRGBAPNG})
	}
	if p.reloadRaw == nil {
		p.reloadRaw = func(rctx context.Context, src *Reader) (codecpdf.RawImage, func(), error) {
			if src == nil {
				return codecpdf.RawImage{}, nil, nil
			}
			p.mu.Lock()
			list := slices.Clone(p.sources)
			p.mu.Unlock()
			var lastErr error
			tryOne := func(r *Reader, item pdfRawSource) (codecpdf.RawImage, func(), bool) {
				if r == nil || item.path == "" {
					return codecpdf.RawImage{}, nil, false
				}
				reloaded, rrel, rerr := r.readFileViewPooledDetachedContext(rctx, item.path)
				if rerr != nil {
					rrel()
					lastErr = rerr
					return codecpdf.RawImage{}, nil, false
				}
				next := tryPDFRawImageMode(rctx, reloaded, item.allowRGBAPNG)
				if next == nil || next.raw == nil || len(next.raw.Data) == 0 {
					rrel()
					return codecpdf.RawImage{}, nil, false
				}
				out := *next.raw
				out.Key = p
				if !sliceSharesBacking(out.Data, reloaded) {
					rrel()
					return out, nil, true
				}
				return out, rrel, true
			}
			for _, item := range list {
				if item.reader == src {
					if out, rel, ok := tryOne(src, item); ok {
						return out, rel, nil
					}
				}
			}
			return codecpdf.RawImage{}, nil, lastErr
		}
	}
	if p.decode == nil {
		p.decode = func(rctx context.Context, src *Reader) (image.Image, error) {
			if src == nil {
				return nil, fmt.Errorf("PDF raw image source unavailable for pixel fallback")
			}
			p.mu.Lock()
			list := slices.Clone(p.sources)
			p.mu.Unlock()
			var lastErr error
			tryOne := func(r *Reader, item pdfRawSource) (image.Image, bool) {
				if r == nil || item.path == "" {
					return nil, false
				}
				reloaded, rrel, rerr := r.readFileViewPooledDetachedContext(rctx, item.path)
				if rerr != nil {
					rrel()
					lastErr = rerr
					return nil, false
				}
				pixels, _, derr := baseimage.DecodePixelsContext(rctx, reloaded)
				rrel()
				if derr != nil {
					lastErr = derr
					return nil, false
				}
				return pixels, true
			}
			for _, item := range list {
				if item.reader == src {
					if pixels, ok := tryOne(src, item); ok {
						return pixels, nil
					}
				}
			}
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, fmt.Errorf("PDF raw image source unavailable for pixel fallback")
		}
	}
}

// canAcquire 判断直通图像当前是否持有有效原始流或可按需重载
// 返回: bool 是否可获取原始图像流
func (p *pdfRawImage) canAcquire() bool {
	if p == nil || p.raw == nil {
		return false
	}
	p.mu.Lock()
	ok := (!p.released && len(p.raw.Data) > 0) || p.reloadRaw != nil
	p.mu.Unlock()
	return ok
}

// decodeFallback 在直通编码不可用或回退时解码真实像素，绝不返回透明占位图
// 入参: ctx 取消Context, src 调用方私有Reader
// 返回: image.Image 真实解码像素, error 无法获取像素时的错误
func (p *pdfRawImage) decodeFallback(ctx context.Context, src *Reader) (image.Image, error) {
	if p == nil {
		return nil, fmt.Errorf("PDF raw image fallback unavailable")
	}
	p.mu.Lock()
	decFn := p.decode
	var heldData []byte
	var heldFilter string
	var releaseHeld func()
	if !p.released && p.raw != nil && len(p.raw.Data) > 0 && (p.raw.Filter == "DCTDecode" || p.raw.Filter == "JPXDecode" || p.raw.Filter == "JBIG2Decode") {
		heldData = p.raw.Data
		heldFilter = p.raw.Filter
		p.refCount++
		var once sync.Once
		releaseHeld = func() {
			once.Do(func() {
				p.mu.Lock()
				p.refCount--
				var rel func()
				if p.released && p.refCount == 0 {
					p.raw.Data = nil
					rel = p.release
					p.release = nil
				}
				p.mu.Unlock()
				if rel != nil {
					rel()
				}
			})
		}
	}
	p.mu.Unlock()
	if releaseHeld != nil {
		defer releaseHeld()
	}
	if decFn != nil {
		img, err := decFn(ctx, src)
		if err == nil && img != nil {
			if _, isPlaceholder := img.(*pdfRawImage); !isPlaceholder {
				return img, nil
			}
		}
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if len(heldData) == 0 {
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("PDF raw image fallback decoded empty image")
		}
	}
	if len(heldData) > 0 {
		if heldFilter == "JBIG2Decode" {
			dec, err := jbig2.NewDecoderBytesWithGlobalsAndOptions(heldData, nil, baseimage.JBIG2DecodeOptions(ctx))
			if err != nil {
				return nil, err
			}
			img, err := dec.Decode()
			if err != nil {
				return nil, err
			}
			if _, isPlaceholder := img.(*pdfRawImage); !isPlaceholder && img != nil {
				return img, nil
			}
			return nil, fmt.Errorf("PDF raw image fallback pixels unavailable")
		}
		img, _, err := baseimage.DecodePixelsContext(ctx, heldData)
		if err != nil {
			return nil, err
		}
		if _, isPlaceholder := img.(*pdfRawImage); !isPlaceholder && img != nil {
			return img, nil
		}
	}
	return nil, fmt.Errorf("PDF raw image fallback pixels unavailable")
}

// acquireData 线程安全获取完整RawImage值副本与归还回调，若已释放则按需经调用方Reader重载
// 入参: ctx 取消Context, src 调用方私有Reader
// 返回: codecpdf.RawImage 原始图像值副本, func() 归还回调, bool 是否可用
func (p *pdfRawImage) acquireData(ctx context.Context, src *Reader) (codecpdf.RawImage, func(), bool) {
	if p == nil || p.raw == nil {
		return codecpdf.RawImage{}, nil, false
	}
	p.mu.Lock()
	if len(p.raw.Data) > 0 && !p.released {
		rawCopy := *p.raw
		p.refCount++
		p.mu.Unlock()
		var once sync.Once
		done := func() {
			once.Do(func() {
				p.mu.Lock()
				p.refCount--
				var rel func()
				if p.released && p.refCount == 0 {
					p.raw.Data = nil
					rel = p.release
					p.release = nil
				}
				p.mu.Unlock()
				if rel != nil {
					rel()
				}
			})
		}
		return rawCopy, done, true
	}
	reloadRaw := p.reloadRaw
	p.mu.Unlock()
	if reloadRaw != nil {
		reloaded, rel, err := reloadRaw(ctx, src)
		if err == nil && len(reloaded.Data) > 0 {
			return reloaded, rel, true
		}
		if rel != nil {
			rel()
		}
	}
	return codecpdf.RawImage{}, nil, false
}

// releaseData 在直通图像完成流式写出后释放原始字节引用并归还池化句柄
func (p *pdfRawImage) releaseData() {
	if p == nil || p.raw == nil {
		return
	}
	p.mu.Lock()
	p.released = true
	var rel func()
	if p.refCount == 0 {
		p.raw.Data = nil
		rel = p.release
		p.release = nil
	}
	p.mu.Unlock()
	if rel != nil {
		rel()
	}
}

// ColorModel 返回直通图像的占位颜色模型
// 返回: color.Model 颜色模型
func (p *pdfRawImage) ColorModel() color.Model {
	if p.raw.ColorSpace == "DeviceGray" {
		return color.GrayModel
	}
	return color.RGBAModel
}

// Bounds 返回直通图像的真实像素尺寸
// 返回: image.Rectangle 图像边界
func (p *pdfRawImage) Bounds() image.Rectangle {
	return image.Rect(0, 0, p.raw.Width, p.raw.Height)
}

// At 返回直通图像占位像素
// 入参: x 横坐标, y 纵坐标
// 返回: color.Color 透明占位色
func (p *pdfRawImage) At(x, y int) color.Color {
	return color.Transparent
}

// close 回退释放会话中全部在途或尚未排空的直通原始图像池化句柄
func (s *pdfStreamSession) close() {
	if s == nil {
		return
	}
	s.imgMu.Lock()
	pending := s.pendingImages
	s.pendingImages = nil
	s.pendingImageBytes = 0
	s.imgMu.Unlock()
	for _, entry := range pending {
		if entry == nil {
			continue
		}
		if entry.releaseRaw != nil {
			entry.releaseRaw()
			entry.releaseRaw = nil
		}
		if entry.rawSource != nil {
			entry.rawSource.releaseData()
			entry.rawSource = nil
		}
	}
	s.rawMu.Lock()
	for _, raw := range s.rawDigest {
		if raw != nil {
			raw.releaseData()
		}
	}
	s.rawMu.Unlock()
}

// FontResource 实现ContentResourceSink，登记或复用PDF输出字体
// 入参: font 字体来源, vertical 是否竖排
// 返回: pdfgo.Name 资源名, pdfgo.Reference 对象引用, *codecpdf.FontEntry 字体项
func (s *pdfStreamSession) FontResource(font *codecpdf.FontSource, vertical bool) (pdfgo.Name, pdfgo.Reference, *codecpdf.FontEntry) {
	return s.fonts.Register(font, vertical)
}

// OpacityGS 实现ContentResourceSink，登记或复用透明度ExtGState资源
// 入参: alpha 八位透明度
// 返回: pdfgo.Name 状态名, pdfgo.Reference 对象引用
func (s *pdfStreamSession) OpacityGS(alpha uint8) (pdfgo.Name, pdfgo.Reference) {
	return s.graphics.OpacityGS(alpha)
}

// OpacityPairGS 实现ContentResourceSink，登记或复用独立填充与描边透明度ExtGState资源
// 入参: fillAlpha 填充透明度, strokeAlpha 描边透明度
// 返回: pdfgo.Name 状态名, pdfgo.Reference 对象引用
func (s *pdfStreamSession) OpacityPairGS(fillAlpha, strokeAlpha uint8) (pdfgo.Name, pdfgo.Reference) {
	return s.graphics.OpacityPairGS(fillAlpha, strokeAlpha)
}

// OpacityBlendGS 实现ContentResourceSink，登记或复用带混合模式的透明度ExtGState资源
// 入参: alpha 八位透明度, blend 混合模式
// 返回: pdfgo.Name 状态名, pdfgo.Reference 对象引用
func (s *pdfStreamSession) OpacityBlendGS(alpha uint8, blend gfxgo.BlendMode) (pdfgo.Name, pdfgo.Reference) {
	return s.graphics.OpacityBlendGS(alpha, blend)
}

// StandardType1Font 实现ContentResourceSink，登记或复用标准Type1字体资源
// 入参: baseFont 标准字体名
// 返回: pdfgo.Name 字体资源名, pdfgo.Reference 对象引用
func (s *pdfStreamSession) StandardType1Font(baseFont string) (pdfgo.Name, pdfgo.Reference) {
	return s.graphics.StandardType1Font(baseFont)
}

// ShadingPattern 实现ContentResourceSink，登记或复用渐变Pattern资源
// 入参: paint 渐变着色器, m 变换矩阵
// 返回: pdfgo.Name Pattern名, pdfgo.Reference 对象引用
func (s *pdfStreamSession) ShadingPattern(paint gfxgo.Paint, m gfxgo.Matrix) (pdfgo.Name, pdfgo.Reference) {
	return s.graphics.ShadingPattern(paint, m)
}

// fontSource 按字节摘要与声明样式并发安全地解析并缓存PDF输出字体来源，复用已有只读SFNT与摘要，懒字体零整文件物化
// 入参: prepared 已准备字体, metrics 可选字体度量, def 可选字体定义
// 返回: *codecpdf.FontSource 字体来源, error 解析错误
func (s *pdfStreamSession) fontSource(prepared *PreparedFont, metrics FontMetrics, def *Font) (*codecpdf.FontSource, error) {
	if !prepared.available() {
		return nil, fmt.Errorf("empty font data")
	}
	bold, italic := false, false
	name := ""
	if def != nil {
		bold, italic = def.Bold, def.Italic
		name = def.FontName
		if name == "" {
			name = def.FamilyName
		}
	}
	digest := prepared.digest
	if digest == ([32]byte{}) && len(prepared.Data) > 0 {
		digest = pdfFastDigest32(prepared.Data)
	}
	key := pdfFontSourceKey{digest: digest, bold: bold, italic: italic}
	s.fontMu.RLock()
	if cached, ok := s.fontSources[key]; ok {
		s.fontMu.RUnlock()
		return cached, nil
	}
	s.fontMu.RUnlock()
	var src *codecpdf.FontSource
	var err error
	if typed, ok := metrics.(*sfntFontMetrics); ok && typed != nil && typed.SFNT != nil {
		src, err = codecpdf.NewFontSourceFromSFNT(name, prepared.Data, typed.SFNT, digest, bold, italic)
	} else {
		rawData, matErr := prepared.materializeData()
		if matErr != nil {
			return nil, matErr
		}
		if digest == ([32]byte{}) {
			digest = pdfFastDigest32(rawData)
			key.digest = digest
		}
		src, err = codecpdf.NewFontSource(name, rawData, bold, italic)
		if err == nil {
			src.Digest = digest
		}
	}
	if err != nil {
		return nil, err
	}
	s.fontMu.Lock()
	defer s.fontMu.Unlock()
	if existing, ok := s.fontSources[key]; ok {
		return existing, nil
	}
	s.fontSources[key] = src
	return src, nil
}

// registerImage 线程安全地按去重键并发编码单张PDF图像，首次编码完成后进入待写出队列
// 入参: ctx 取消Context, src 调用方私有Reader, img 图像, rawPass 可选直通原始流, imageKey 可选外部去重键, target 目标降采样尺寸, interpolate 可选插值开关
// 返回: pdfgo.Name XObject资源名, pdfgo.Reference 对象引用, error 编码错误
func (s *pdfStreamSession) registerImage(ctx context.Context, src *Reader, img image.Image, rawPass *codecpdf.RawImage, imageKey any, target image.Point, interpolate *bool) (pdfgo.Name, pdfgo.Reference, error) {
	unwrapped := unwrapEncodedImage(img)
	var dedupKey any
	if rawPass != nil && rawPass.Key != nil {
		dedupKey = rawPass.Key
	} else if imageKey != nil {
		dedupKey = imageKey
	} else if unwrapped != nil && reflect.TypeOf(unwrapped).Comparable() {
		dedupKey = unwrapped
	} else {
		dedupKey = s.imgUniqueSeq.Add(1)
	}
	var interpKey int8
	if interpolate != nil {
		if *interpolate {
			interpKey = 1
		} else {
			interpKey = -1
		}
	}
	cacheKey := pdfImageCacheKey{key: dedupKey, target: target, interpolate: interpKey}
	var entry *pdfEncodedImageEntry
	for {
		if err := pdfContextErr(ctx); err != nil {
			return "", pdfgo.Reference{}, err
		}
		s.imgMu.Lock()
		if existing, ok := s.imgEntries[cacheKey]; ok {
			s.imgMu.Unlock()
			select {
			case <-pdfContextDone(ctx):
				return "", pdfgo.Reference{}, pdfContextErr(ctx)
			case <-existing.done:
				if existing.canceled && pdfContextErr(ctx) == nil {
					continue
				}
				return existing.name, existing.ref, existing.err
			}
		}
		entry = &pdfEncodedImageEntry{
			done: make(chan struct{}),
			name: pdfgo.Name("Im" + strconv.Itoa(s.imgSeq)),
			ref:  s.writer.AllocRef(),
		}
		s.imgSeq++
		s.imgEntries[cacheKey] = entry
		s.imgMu.Unlock()
		break
	}
	completed := false
	var err error
	defer func() {
		canceled := isPDFCancelError(ctx, err)
		if !completed {
			entry.err = fmt.Errorf("PDF image encoding aborted")
		}
		if canceled {
			entry.canceled = true
		}
		if !completed || canceled {
			s.imgMu.Lock()
			if s.imgEntries[cacheKey] == entry {
				delete(s.imgEntries, cacheKey)
			}
			s.imgMu.Unlock()
		}
		close(entry.done)
	}()
	var encoded codecpdf.EncodedImageStream
	var acquiredRelease func()
	defer func() {
		if acquiredRelease != nil {
			acquiredRelease()
		}
	}()
	encodeFallback := func(rawImg *pdfRawImage) (codecpdf.EncodedImageStream, error) {
		fallbackImg := unwrapped
		if placeholder, isPlaceholder := fallbackImg.(*pdfRawImage); isPlaceholder {
			if rawImg == nil {
				rawImg = placeholder
			}
			decoded, derr := rawImg.decodeFallback(ctx, src)
			if derr != nil {
				return codecpdf.EncodedImageStream{}, derr
			}
			fallbackImg = decoded
		}
		return codecpdf.EncodePDFImageStreamInterpolate(ctx, fallbackImg, s.compression.pdfOptions(), target, s.compressLevel, interpolate)
	}
	if rawPass != nil {
		var rawCopy codecpdf.RawImage
		var rawImg *pdfRawImage
		if candidate, ok := rawPass.Key.(*pdfRawImage); ok && candidate != nil {
			rawImg = candidate
			entry.rawSource = rawImg
			if acquired, rel, ok := rawImg.acquireData(ctx, src); ok {
				rawCopy = acquired
				acquiredRelease = rel
			}
		} else {
			rawCopy = *rawPass
		}
		if len(rawCopy.Data) > 0 {
			rawCopy.Interpolate = interpolate
			encoded, err = codecpdf.EncodeRawImageStream(ctx, &rawCopy, s.compression.pdfOptions(), target)
			if err != nil && rawCopy.Filter == "PNGRGBA" && (ctx == nil || ctx.Err() == nil) {
				if acquiredRelease != nil {
					acquiredRelease()
					acquiredRelease = nil
				}
				encoded, err = encodeFallback(rawImg)
				if entry.rawSource != nil {
					entry.rawSource.releaseData()
					entry.rawSource = nil
				}
			} else if err == nil && !sliceSharesBacking(encoded.Data, rawCopy.Data) {
				if acquiredRelease != nil {
					acquiredRelease()
					acquiredRelease = nil
				}
			}
		} else {
			encoded, err = encodeFallback(rawImg)
			if entry.rawSource != nil {
				entry.rawSource.releaseData()
				entry.rawSource = nil
			}
		}
	} else {
		encoded, err = encodeFallback(nil)
	}
	if err == nil && len(encoded.SMaskData) > 0 {
		entry.smaskRef = s.writer.AllocRef()
		encoded.Dict["SMask"] = entry.smaskRef
	}
	entry.encoded = encoded
	entry.err = err
	if err == nil {
		entry.releaseRaw = acquiredRelease
		acquiredRelease = nil
		entryBytes := len(encoded.Data) + len(encoded.SMaskData)
		s.imgMu.Lock()
		s.pendingImages = append(s.pendingImages, entry)
		s.pendingImageBytes += entryBytes
		shouldFlush := s.pendingImageBytes >= pdfPendingImageBytesLimit || len(s.pendingImages) >= pdfPendingImageCountLimit
		s.imgMu.Unlock()
		if shouldFlush {
			if flushErr := s.flushPendingImages(); flushErr != nil {
				entry.err = flushErr
				err = flushErr
			}
		}
	} else if entry.rawSource != nil {
		entry.rawSource.releaseData()
		entry.rawSource = nil
	}
	completed = true
	return entry.name, entry.ref, err
}

// allocFormNameRef 线程安全地分配新的Form XObject资源名与间接引用
// 返回: pdfgo.Name Form名称, pdfgo.Reference 对象引用
func (s *pdfStreamSession) allocFormNameRef() (pdfgo.Name, pdfgo.Reference) {
	s.formMu.Lock()
	name := pdfgo.Name("Fm" + strconv.Itoa(s.formSeq))
	s.formSeq++
	s.formMu.Unlock()
	return name, s.writer.AllocRef()
}

// allocFormNameRefUnlocked 在已持有formMu时分配Form资源名与间接对象引用
// 返回: pdfgo.Name Form名称, pdfgo.Reference 对象引用
func (s *pdfStreamSession) allocFormNameRefUnlocked() (pdfgo.Name, pdfgo.Reference) {
	name := pdfgo.Name("Fm" + strconv.Itoa(s.formSeq))
	s.formSeq++
	return name, s.writer.AllocRef()
}

// allocTilingPatternNameRefUnlocked 在已持有formMu时分配原生Tiling Pattern资源名与间接对象引用
// 返回: pdfgo.Name Pattern资源名, pdfgo.Reference 对象引用
func (s *pdfStreamSession) allocTilingPatternNameRefUnlocked() (pdfgo.Name, pdfgo.Reference) {
	name := pdfgo.Name("PT" + strconv.Itoa(s.tilingSeq))
	s.tilingSeq++
	return name, s.writer.AllocRef()
}

// enqueueForm 将已完成编译压缩的Form XObject加入待写出队列
// 入参: entry Form缓存项
func (s *pdfStreamSession) enqueueForm(entry *pdfFormEntry) {
	s.formMu.Lock()
	s.pendingForms = append(s.pendingForms, entry)
	s.formMu.Unlock()
}

// enqueueTilingPattern 将已完成编译压缩的原生Tiling Pattern流加入待写出队列
// 入参: entry Tiling Pattern缓存项
func (s *pdfStreamSession) enqueueTilingPattern(entry *pdfTilingPatternEntry) {
	s.formMu.Lock()
	s.pendingTilingPatterns = append(s.pendingTilingPatterns, entry)
	s.formMu.Unlock()
}

// internPageScopeUnlocked 在formMu持锁期间驻留页面局部资源序列，返回唯一作用域节点
// 入参: res 页面局部资源列表
// 返回: *pdfPageScopeNode 唯一作用域节点
func (s *pdfStreamSession) internPageScopeUnlocked(res []*parsedRes) *pdfPageScopeNode {
	var cur *pdfPageScopeNode
	for _, item := range res {
		if item == nil {
			continue
		}
		k := pdfPageScopeNode{res: item, prev: cur}
		if existing, ok := s.pageScopes[k]; ok {
			cur = existing
			continue
		}
		node := &pdfPageScopeNode{res: item, prev: cur}
		s.pageScopes[k] = node
		cur = node
	}
	return cur
}

// flushPendingImages 并发安全地流式写出全部待写PDF图像及其SMask并立即释放编码字节与池化句柄
// 返回: error 写入错误
func (s *pdfStreamSession) flushPendingImages() error {
	s.imgMu.Lock()
	imgs := s.pendingImages
	s.pendingImages = nil
	s.pendingImageBytes = 0
	s.imgMu.Unlock()
	if len(imgs) == 0 {
		s.writeMu.Lock()
		err := s.writeErr
		s.writeMu.Unlock()
		return err
	}
	releaseAll := func() {
		for _, entry := range imgs {
			if entry == nil {
				continue
			}
			entry.encoded.Data = nil
			entry.encoded.Dict = nil
			entry.encoded.SMaskData = nil
			entry.encoded.SMaskDict = nil
			if entry.releaseRaw != nil {
				entry.releaseRaw()
				entry.releaseRaw = nil
			}
			if entry.rawSource != nil {
				entry.rawSource.releaseData()
				entry.rawSource = nil
			}
		}
	}
	defer releaseAll()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.writeErr != nil {
		return s.writeErr
	}
	for _, entry := range imgs {
		if entry == nil {
			continue
		}
		if len(entry.encoded.SMaskData) > 0 {
			if err := s.writer.WritePreencodedStream(entry.smaskRef, entry.encoded.SMaskDict, entry.encoded.SMaskData); err != nil {
				s.writeErr = err
				return err
			}
			entry.encoded.SMaskData = nil
			entry.encoded.SMaskDict = nil
		}
		if err := s.writer.WritePreencodedStream(entry.ref, entry.encoded.Dict, entry.encoded.Data); err != nil {
			s.writeErr = err
			return err
		}
		entry.encoded.Data = nil
		entry.encoded.Dict = nil
		if entry.releaseRaw != nil {
			entry.releaseRaw()
			entry.releaseRaw = nil
		}
		if entry.rawSource != nil {
			entry.rawSource.releaseData()
			entry.rawSource = nil
		}
	}
	return nil
}

// flushPending 流式写出所有新增图形字典、图像流、Form流与原生Tiling Pattern流并立即释放其内存缓冲
// 返回: error 写入错误
func (s *pdfStreamSession) flushPending() error {
	if err := s.flushPendingImages(); err != nil {
		return err
	}
	s.formMu.Lock()
	forms := s.pendingForms
	s.pendingForms = nil
	patterns := s.pendingTilingPatterns
	s.pendingTilingPatterns = nil
	s.formMu.Unlock()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.writeErr != nil {
		return s.writeErr
	}
	if err := s.graphics.FlushPending(s.writer); err != nil {
		s.writeErr = err
		return err
	}
	for _, form := range forms {
		resRef, err := s.graphics.ResourceDictRef(s.writer, form.resources)
		if err != nil {
			s.writeErr = err
			return err
		}
		dict := codecpdf.FormXObjectDict(form.width, form.height, resRef, form.transparencyGroup)
		if form.compressed {
			dict["Filter"] = pdfgo.Name("FlateDecode")
			if err := s.writer.WritePreencodedStream(form.ref, dict, form.data); err != nil {
				s.writeErr = err
				return err
			}
		} else {
			if err := s.writer.WriteStream(form.ref, dict, form.data, true); err != nil {
				s.writeErr = err
				return err
			}
		}
		form.data = nil
		form.resources = nil
	}
	for _, pat := range patterns {
		resRef, err := s.graphics.ResourceDictRef(s.writer, pat.resources)
		if err != nil {
			s.writeErr = err
			return err
		}
		dict := codecpdf.TilingPatternDict(pat.width, pat.height, pat.xstep, pat.ystep, pat.matrix, resRef)
		if pat.compressed {
			dict["Filter"] = pdfgo.Name("FlateDecode")
			if err := s.writer.WritePreencodedStream(pat.ref, dict, pat.data); err != nil {
				s.writeErr = err
				return err
			}
		} else {
			if err := s.writer.WriteStream(pat.ref, dict, pat.data, true); err != nil {
				s.writeErr = err
				return err
			}
		}
		pat.data = nil
		pat.resources = nil
	}
	return nil
}

// resetForPage 重置单页渲染器状态以供工作Goroutine跨页复用ContentBuilder与全部局部缓存
// 入参: ctx 取消Context, r 渲染器, width 页面宽度(毫米), height 页面高度(毫米)
func (p *pdfRenderer) resetForPage(ctx context.Context, r *Renderer, width, height float64) {
	p.ctx = ctx
	p.renderer = r
	if p.geometry == nil {
		p.geometry, _ = r.Geometry()
	}
	p.activeComp = nil
	p.width = width
	p.height = height
	p.content.Reset()
	p.contentStack = p.contentStack[:0]
	p.sizeStack = p.sizeStack[:0]
	p.groupAlphas = p.groupAlphas[:0]
	p.clearLastFontCache()
	if cap(p.textGlyphBuf) > 4096 {
		p.textGlyphBuf = nil
	} else {
		p.textGlyphBuf = p.textGlyphBuf[:0]
	}
	if cap(p.textBatchBuf) > 4096 {
		p.textBatchBuf = nil
	} else {
		p.textBatchBuf = p.textBatchBuf[:0]
	}
	if cap(p.textCodeGlyphBuf) > 4096 {
		p.textCodeGlyphBuf = nil
	} else {
		p.textCodeGlyphBuf = p.textCodeGlyphBuf[:0]
	}
	clear(p.textBatchIDs)
	if cap(p.trEntryBuf) > 1024 {
		p.trEntryBuf = nil
	} else {
		p.trEntryBuf = p.trEntryBuf[:0]
	}
	if cap(p.trGlyphBuf) > 4096 {
		p.trGlyphBuf = nil
	} else {
		p.trGlyphBuf = p.trGlyphBuf[:0]
	}
	if cap(p.tcGlyphScratch) > 4096 {
		p.tcGlyphScratch = nil
	} else {
		p.tcGlyphScratch = p.tcGlyphScratch[:0]
	}
	if cap(p.pathSegBuf) > 4096 {
		p.pathSegBuf = nil
	} else {
		p.pathSegBuf = p.pathSegBuf[:0]
	}
	p.imageScale = 0
	p.imageError = nil
	p.pattern = false
	clear(p.patternReferences)
	p.patternPage = nil
	p.text = PageText{}
}

// compressStream 复用工作Goroutine独占gfxgo.ZlibWriter零重分配压缩PDF内容流并返回独立紧凑字节切片
// 入参: raw 原始未压缩流字节
// 返回: []byte Flate压缩后字节切片
func (p *pdfRenderer) compressStream(raw []byte) []byte {
	zw := p.zw
	if zw == nil {
		lvl := 6
		if p.session != nil {
			if p.session.compressLevel == zlib.BestCompression {
				lvl = 9
			} else if p.session.compressLevel >= 0 && p.session.compressLevel <= 9 {
				lvl = p.session.compressLevel
			}
		}
		zw = gfxgo.AcquireZlibWriter(nil, lvl)
		defer gfxgo.ReleaseZlibWriter(zw)
	}
	scratch := zw.CompressAppend(p.zbuf[:0], raw)
	out := make([]byte, len(scratch))
	copy(out, scratch)
	if cap(scratch) > 1<<20 {
		p.zbuf = nil
	} else {
		p.zbuf = scratch
	}
	return out
}

// renderPage 渲染整页内容至当前PDF内容流构建器
// 入参: page 页面内容, fillWhite 是否填充白底
// 返回: error 渲染错误
func (p *pdfRenderer) renderPage(page *PageContent, fillWhite bool) error {
	if p.geometry == nil {
		geom, err := p.renderer.Geometry()
		if err != nil {
			return err
		}
		p.geometry = geom
	}
	if box, err := p.renderer.PageBoxContext(p.ctx, page); err == nil && (box.X != 0 || box.Y != 0) {
		shift := TranslationMatrix(-box.X, -box.Y)
		p.patternPage = &shift
	}
	if fillWhite {
		var b gfxgo.PathBuilder
		b.AddRect(gfxgo.RectXYWH(0, 0, p.width, p.height))
		p.content.RenderPath(b.Build(), codecpdf.PathStyle{
			Fill:     gfxgo.Solid(gfxgo.White),
			HasFill:  true,
			FillRule: gfxgo.FillNonZero,
		}, pdfFlipY(p.height))
	}
	prevCtx := p.renderer.pageContext
	p.renderer.pageContext = context.WithValue(p.ctx, pdfRendererCtxKey{}, p)
	defer func() { p.renderer.pageContext = prevCtx }()
	if err := p.renderer.WalkPageContext(p.ctx, page, p); err != nil {
		return err
	}
	if p.imageError != nil {
		return p.imageError
	}
	if p.renderer.OnPageText != nil {
		p.renderer.OnPageText(page, &p.text)
	}
	return nil
}

// fontSourceCached 优先命中工作Goroutine私有无锁字体来源缓存，未命中再查询会话级共享表
// 入参: prepared 已准备字体, metrics 字体度量, def 字体声明
// 返回: *codecpdf.FontSource 字体来源, error 解析错误
func (p *pdfRenderer) fontSourceCached(prepared *PreparedFont, metrics FontMetrics, def *Font) (*codecpdf.FontSource, error) {
	if prepared != nil && prepared.digest != ([32]byte{}) {
		bold, italic := false, false
		if def != nil {
			bold, italic = def.Bold, def.Italic
		}
		key := pdfFontSourceKey{digest: prepared.digest, bold: bold, italic: italic}
		if p.localFontSources != nil {
			if cached, ok := p.localFontSources[key]; ok {
				return cached, nil
			}
		} else {
			p.localFontSources = make(map[pdfFontSourceKey]*codecpdf.FontSource, 8)
		}
		src, err := p.session.fontSource(prepared, metrics, def)
		if err == nil && src != nil {
			p.localFontSources[key] = src
		}
		return src, err
	}
	return p.session.fontSource(prepared, metrics, def)
}

// pushForm 压栈切换到一个独立Form XObject内容流构建状态
// 入参: width 表单宽度(毫米), height 表单高度(毫米)
func (p *pdfRenderer) pushForm(width, height float64) {
	p.contentStack = append(p.contentStack, p.content)
	p.sizeStack = append(p.sizeStack, [2]float64{p.width, p.height})
	p.content = codecpdf.NewFormContentBuilder(p.session)
	p.width, p.height = width, height
}

// popForm 弹出当前Form构建状态，压缩其内容流并恢复父级内容流构建状态
// 入参: transparencyGroup 是否作为隔离透明组Form
// 返回: *pdfFormEntry 编译后的Form对象, error 压缩错误
func (p *pdfRenderer) popForm(transparencyGroup bool) (*pdfFormEntry, error) {
	builder := p.content
	w, h := p.width, p.height
	top := len(p.contentStack) - 1
	p.content = p.contentStack[top]
	p.contentStack = p.contentStack[:top]
	p.width, p.height = p.sizeStack[top][0], p.sizeStack[top][1]
	p.sizeStack = p.sizeStack[:top]
	raw := builder.Bytes()
	data := raw
	compressed := false
	if p.session.compress {
		data = p.compressStream(raw)
		compressed = true
	}
	name, ref := p.session.allocFormNameRef()
	return &pdfFormEntry{
		name:              name,
		ref:               ref,
		width:             w,
		height:            h,
		transparencyGroup: transparencyGroup,
		resources:         builder.Resources(),
		data:              data,
		compressed:        compressed,
	}, nil
}

// BeginTransparencyGroup 开启PDF原生隔离透明组Form构建状态
// 入参: alpha 透明组整体不透明度
// 返回: bool 是否开启成功
func (p *pdfRenderer) BeginTransparencyGroup(alpha uint8) bool {
	if p.imageError != nil {
		return false
	}
	p.groupAlphas = append(p.groupAlphas, alpha)
	p.pushForm(p.width, p.height)
	return true
}

// EndTransparencyGroup 闭合当前透明组Form并在父级内容流中按整体透明度合成调用
func (p *pdfRenderer) EndTransparencyGroup() {
	if len(p.groupAlphas) == 0 {
		return
	}
	alpha := p.groupAlphas[len(p.groupAlphas)-1]
	p.groupAlphas = p.groupAlphas[:len(p.groupAlphas)-1]
	entry, err := p.popForm(true)
	if err != nil {
		if p.imageError == nil {
			p.imageError = err
		}
		return
	}
	p.session.enqueueForm(entry)
	inv := 1.0 / codecpdf.PtPerMM
	p.content.DrawForm(entry.name, entry.ref, gfxgo.Scale(inv, inv), gfxgo.Path{}, alpha, gfxgo.BlendNormal)
}

// renderTemplatePage 将OFD模板页编译为全局复用的PDF Form XObject并在当前页调用
// 入参: template 模板页内容, offsetX 视口横偏移, offsetY 视口纵偏移, pageOrigin 页面原点变换
// 返回: bool 是否已由Form处理, error 渲染或压缩错误
func (p *pdfRenderer) renderTemplatePage(template *PageContent, offsetX, offsetY float64, pageOrigin *Matrix) (bool, error) {
	if p.renderer == nil || p.renderer.OnPageText != nil || template == nil {
		return false, nil
	}
	if p.session.sharedTemplates != nil && !p.session.sharedTemplates[template] {
		return false, nil
	}
	key := pdfTemplateFormKey{
		template:      template,
		width:         p.width,
		height:        p.height,
		offsetX:       offsetX,
		offsetY:       offsetY,
		printing:      p.renderer.printing,
		printContents: p.renderer.printContents,
		highRes:       p.renderer.dpi >= 300,
	}
	var entry *pdfFormEntry
	for {
		if err := pdfContextErr(p.ctx); err != nil {
			return true, err
		}
		p.session.formMu.Lock()
		if existing, ok := p.session.templateForms[key]; ok {
			p.session.formMu.Unlock()
			select {
			case <-pdfContextDone(p.ctx):
				return true, pdfContextErr(p.ctx)
			case <-existing.done:
			}
			if existing.canceled && pdfContextErr(p.ctx) == nil {
				continue
			}
			if existing.err != nil {
				return true, existing.err
			}
			if existing.empty {
				return true, nil
			}
			inv := 1.0 / codecpdf.PtPerMM
			p.content.DrawForm(existing.name, existing.ref, gfxgo.Scale(inv, inv), gfxgo.Path{}, 255, gfxgo.BlendNormal)
			return true, nil
		}
		name, ref := p.session.allocFormNameRefUnlocked()
		entry = &pdfFormEntry{
			done:   make(chan struct{}),
			name:   name,
			ref:    ref,
			width:  p.width,
			height: p.height,
		}
		p.session.templateForms[key] = entry
		p.session.formMu.Unlock()
		break
	}
	var walkErr error
	completed := false
	defer func() {
		canceled := isPDFCancelError(p.ctx, walkErr)
		if !completed {
			entry.err = fmt.Errorf("PDF template form aborted")
		}
		if canceled {
			entry.canceled = true
		}
		if !completed || canceled {
			p.session.formMu.Lock()
			if p.session.templateForms[key] == entry {
				delete(p.session.templateForms, key)
			}
			p.session.formMu.Unlock()
		}
		close(entry.done)
	}()
	subPDF := p.session.acquireFormRenderer(p.ctx, p.renderer, p.width, p.height, p.zw)
	defer p.session.releaseFormRenderer(subPDF)
	initLen := len(subPDF.content.Bytes())
	subPDF.activeComp = p.activeComp
	subPDF.patternPage = p.patternPage
	func() {
		prevCtx, prevRes, prevTpl := p.renderer.pageContext, p.renderer.pageResources, p.renderer.renderingTemplate
		p.renderer.pageContext, p.renderer.pageResources, p.renderer.renderingTemplate = context.WithValue(p.ctx, pdfRendererCtxKey{}, subPDF), nil, true
		defer func() {
			p.renderer.pageContext, p.renderer.pageResources, p.renderer.renderingTemplate = prevCtx, prevRes, prevTpl
		}()
		restoreTpl := p.renderer.bindParsedResources(template.pageResources)
		defer restoreTpl()
		for order := range 3 {
			if walkErr = p.renderer.walkLayers(template.Content.Layer, order, pageOrigin, subPDF); walkErr != nil {
				break
			}
		}
	}()
	if walkErr == nil && subPDF.imageError != nil {
		walkErr = subPDF.imageError
	}
	if walkErr == nil {
		raw := subPDF.content.Bytes()
		if len(raw) <= initLen {
			entry.empty = true
			completed = true
			return true, nil
		}
		data := raw
		compressed := false
		if p.session.compress {
			data = subPDF.compressStream(raw)
			compressed = true
		}
		entry.resources = subPDF.content.Resources()
		entry.data = data
		entry.compressed = compressed
		p.session.enqueueForm(entry)
	}
	entry.err = walkErr
	completed = true
	if walkErr != nil {
		return true, walkErr
	}
	inv := 1.0 / codecpdf.PtPerMM
	p.content.DrawForm(entry.name, entry.ref, gfxgo.Scale(inv, inv), gfxgo.Path{}, 255, gfxgo.BlendNormal)
	return true, nil
}

// renderCompositeForm 将文档级复用复合图元编译为全局共享PDF Form XObject并按实例变换调用
// 入参: ref 复合图元定义, object 复合对象实例, matrix 实例到页面矩阵, clip 页面几何裁剪, references 当前引用链
// 返回: bool 是否已由Form处理, error 渲染或压缩错误
func (p *pdfRenderer) renderCompositeForm(ref *CompositeGraphicUnit, object CompositeObject, matrix Matrix, clip *GeometryPath, references map[*CompositeGraphicUnit]bool) (bool, error) {
	if p.renderer == nil || p.renderer.OnPageText != nil || ref == nil || !rasterPositive(ref.Width) || !rasterPositive(ref.Height) {
		return false, nil
	}
	if object.DrawParam != "" || p.renderer.compositeUsesPagePattern(ref, references) {
		return false, nil
	}
	alpha := fillAlphaByte(object.Alpha)
	if alpha == 0 {
		return true, nil
	}
	if clip != nil && len(*clip) == 0 {
		return true, nil
	}
	needGroup := alpha < 255 && p.renderer.compositeUnitObjectCount(*ref, references) > 1
	pdfClip, err := pdfGeometryClipPath(clip, p.height)
	if err != nil {
		return true, err
	}
	if err := pdfContextErr(p.ctx); err != nil {
		return true, err
	}
	scaleStep := 0
	var subScale float64
	if p.session.compression.ImageDPI() > 0 {
		scale := max(math.Hypot(matrix.a, matrix.b), math.Hypot(matrix.c, matrix.d))
		if p.imageScale > 1 {
			scale *= p.imageScale
		}
		if scale > 1 {
			scaleStep = int(math.Ceil(scale * 4))
			subScale = float64(scaleStep) / 4
		}
	}
	key := pdfCompositeFormKey{unit: ref, printing: p.renderer.printing, printContents: p.renderer.printContents, highRes: p.renderer.dpi >= 300, scaleStep: scaleStep, group: needGroup}
	if p.renderer.patternPage != nil {
		key.hasPatternPage = true
		key.patternPage = p.renderer.patternPage.Values()
	}
	var entry *pdfFormEntry
	var prevWaiting *pdfFormEntry
	pageScopeSet := false
	for {
		if err := pdfContextErr(p.ctx); err != nil {
			return true, err
		}
		p.session.formMu.Lock()
		if !pageScopeSet {
			key.pageScope = p.session.internPageScopeUnlocked(p.renderer.pageResources)
			pageScopeSet = true
		}
		if existing, ok := p.session.compForms[key]; ok {
			waitingSet := false
			var savedWaiting *pdfFormEntry
			if !existing.finished && p.activeComp != nil {
				for cur := existing; cur != nil; cur = cur.waitingOn {
					if cur == p.activeComp {
						p.session.formMu.Unlock()
						return true, fmt.Errorf("cyclic composite resource %q", ref.ID)
					}
				}
				savedWaiting = p.activeComp.waitingOn
				p.activeComp.waitingOn = existing
				waitingSet = true
			}
			p.session.formMu.Unlock()
			var waitErr error
			select {
			case <-pdfContextDone(p.ctx):
				waitErr = pdfContextErr(p.ctx)
			case <-existing.done:
			}
			if waitingSet {
				p.session.formMu.Lock()
				if p.activeComp.waitingOn == existing {
					p.activeComp.waitingOn = savedWaiting
				}
				p.session.formMu.Unlock()
			}
			if waitErr != nil {
				return true, waitErr
			}
			if existing.canceled && pdfContextErr(p.ctx) == nil {
				continue
			}
			if existing.err != nil {
				return true, existing.err
			}
			inv := 1.0 / codecpdf.PtPerMM
			m := gfxgo.Affine(matrix.a*inv, -matrix.b*inv, -matrix.c*inv, matrix.d*inv, matrix.e+matrix.c*ref.Height, p.height-matrix.f-matrix.d*ref.Height)
			p.content.DrawForm(existing.name, existing.ref, m, pdfClip, alpha, gfxgo.BlendNormal)
			return true, nil
		}
		name, formRef := p.session.allocFormNameRefUnlocked()
		entry = &pdfFormEntry{
			done:              make(chan struct{}),
			name:              name,
			ref:               formRef,
			width:             ref.Width,
			height:            ref.Height,
			transparencyGroup: needGroup,
		}
		p.session.compForms[key] = entry
		if p.activeComp != nil {
			prevWaiting = p.activeComp.waitingOn
			p.activeComp.waitingOn = entry
		}
		p.session.formMu.Unlock()
		break
	}
	var walkErr error
	completed := false
	defer func() {
		canceled := isPDFCancelError(p.ctx, walkErr)
		if !completed {
			entry.err = fmt.Errorf("PDF composite form aborted")
		}
		if canceled {
			entry.canceled = true
		}
		p.session.formMu.Lock()
		entry.finished = true
		if p.activeComp != nil && p.activeComp.waitingOn == entry {
			p.activeComp.waitingOn = prevWaiting
		}
		if (!completed || canceled) && p.session.compForms[key] == entry {
			delete(p.session.compForms, key)
		}
		p.session.formMu.Unlock()
		close(entry.done)
	}()
	subPDF := p.session.acquireFormRenderer(p.ctx, p.renderer, ref.Width, ref.Height, p.zw)
	defer p.session.releaseFormRenderer(subPDF)
	subPDF.activeComp = entry
	subPDF.imageScale = subScale
	func() {
		prevCtx, prevPattern := p.renderer.pageContext, p.renderer.patternPage
		p.renderer.pageContext = context.WithValue(p.ctx, pdfRendererCtxKey{}, subPDF)
		defer func() {
			p.renderer.pageContext, p.renderer.patternPage = prevCtx, prevPattern
		}()
		nextRefs := make(map[*CompositeGraphicUnit]bool, len(references)+1)
		for k, v := range references {
			nextRefs[k] = v
		}
		nextRefs[ref] = true
		identity := IdentityMatrix()
		var formClip *GeometryPath
		formClip, walkErr = p.renderer.compositeExtentClip(*ref, identity, nil)
		if walkErr == nil {
			formState := RenderState{Parent: &identity, BoundaryInCTM: true, Clip: formClip}
			for member := range ref.objects() {
				if err := p.renderer.walkObject(&member, formState, subPDF, nextRefs); err != nil {
					walkErr = err
					break
				}
			}
		}
	}()
	if walkErr == nil && subPDF.imageError != nil {
		walkErr = subPDF.imageError
	}
	if walkErr == nil {
		raw := subPDF.content.Bytes()
		data := raw
		compressed := false
		if p.session.compress {
			data = subPDF.compressStream(raw)
			compressed = true
		}
		entry.resources = subPDF.content.Resources()
		entry.data = data
		entry.compressed = compressed
		p.session.enqueueForm(entry)
	}
	entry.err = walkErr
	completed = true
	if walkErr != nil {
		return true, walkErr
	}
	inv := 1.0 / codecpdf.PtPerMM
	m := gfxgo.Affine(matrix.a*inv, -matrix.b*inv, -matrix.c*inv, matrix.d*inv, matrix.e+matrix.c*ref.Height, p.height-matrix.f-matrix.d*ref.Height)
	p.content.DrawForm(entry.name, entry.ref, m, pdfClip, alpha, gfxgo.BlendNormal)
	return true, nil
}

// DrawObject 将单个叶子图形对象直接写入PDF内容流
// 入参: object 图形对象, state 继承状态
// 返回: error 渲染或编码错误
func (p *pdfRenderer) DrawObject(object *GraphicObject, state RenderState) error {
	if p.imageError != nil {
		return p.imageError
	}
	if state.Hidden {
		return nil
	}
	switch object.Type {
	case "PathObject":
		return p.drawPathObject(*object.PathObject, state)
	case "TextObject":
		return p.drawTextObject(*object.TextObject, state)
	case "ImageObject":
		return p.drawImageObject(*object.ImageObject, state)
	default:
		return fmt.Errorf("unsupported graphic object %q", object.Type)
	}
}

// registerBitmapStamp 按内容指纹、长度及兼容透明度标志有界并发去重解码并缓存PDF位图印章XObject
// 入参: ctx 取消上下文, src 调用方阅读器, data 原始印章图像字节, transparentWhite 是否透明化白底, alpha 印章透明度
// 返回: pdfgo.Name 图像资源名, pdfgo.Reference 对象引用, int 像素宽度, int 像素高度, error 解码或编码错误
func (s *pdfStreamSession) registerBitmapStamp(ctx context.Context, src *Reader, data []byte, transparentWhite bool, alpha uint8) (pdfgo.Name, pdfgo.Reference, int, int, error) {
	key := pdfBitmapStampKey{
		hash:             pdfFastHash128(data),
		length:           len(data),
		transparentWhite: transparentWhite,
		alpha:            alpha,
	}
	var entry *pdfBitmapStampEntry
	for {
		if err := pdfContextErr(ctx); err != nil {
			return "", pdfgo.Reference{}, 0, 0, err
		}
		s.bitmapStampMu.Lock()
		if existing, ok := s.bitmapStamps[key]; ok {
			s.bitmapStampMu.Unlock()
			select {
			case <-pdfContextDone(ctx):
				return "", pdfgo.Reference{}, 0, 0, pdfContextErr(ctx)
			case <-existing.done:
				if existing.canceled && pdfContextErr(ctx) == nil {
					continue
				}
				return existing.name, existing.ref, existing.w, existing.h, existing.err
			}
		}
		if len(s.bitmapStamps) >= pdfBitmapStampCacheMaxEntries {
			clear(s.bitmapStamps)
		}
		entry = &pdfBitmapStampEntry{done: make(chan struct{})}
		s.bitmapStamps[key] = entry
		s.bitmapStampMu.Unlock()
		break
	}
	completed := false
	var err error
	defer func() {
		canceled := isPDFCancelError(ctx, err)
		if !completed {
			entry.err = fmt.Errorf("PDF bitmap stamp aborted")
		}
		if canceled {
			entry.canceled = true
		}
		if !completed || canceled {
			s.bitmapStampMu.Lock()
			if s.bitmapStamps[key] == entry {
				delete(s.bitmapStamps, key)
			}
			s.bitmapStampMu.Unlock()
		}
		close(entry.done)
	}()
	var img image.Image
	img, _, err = baseimage.DecodeContext(ctx, data)
	if err != nil {
		entry.err = err
		completed = true
		return "", pdfgo.Reference{}, 0, 0, err
	}
	if transparentWhite || alpha < 255 {
		img, err = baseimage.ApplyStampCompatibility(ctx, img, transparentWhite, alpha)
		if err != nil {
			entry.err = err
			completed = true
			return "", pdfgo.Reference{}, 0, 0, err
		}
	}
	img = wrapEncodedImage(img)
	bounds := img.Bounds()
	if bounds.Empty() {
		completed = true
		return "", pdfgo.Reference{}, 0, 0, nil
	}
	w, h := bounds.Dx(), bounds.Dy()
	var name pdfgo.Name
	var ref pdfgo.Reference
	name, ref, err = s.registerImage(ctx, src, img, nil, key, image.Point{}, nil)
	entry.name, entry.ref, entry.w, entry.h, entry.err = name, ref, w, h, err
	completed = true
	return name, ref, w, h, err
}

// DrawStamp 将签章外观写入PDF内容流，OFD印章复用共享Form XObject，位图印章按指纹有界跨页复用XObject
// 入参: stamp 印章定义
// 返回: error 渲染或编码错误
func (p *pdfRenderer) DrawStamp(stamp Stamp) error {
	if p.imageError != nil || len(stamp.Data) == 0 {
		return p.imageError
	}
	if err := p.ctx.Err(); err != nil {
		return err
	}
	if !rasterPositive(stamp.Box.W) || !rasterPositive(stamp.Box.H) || (stamp.Clip != nil && (!rasterPositive(stamp.Clip.W) || !rasterPositive(stamp.Clip.H))) {
		return nil
	}
	if stamp.Type == "ofd" {
		return p.drawOFDStamp(stamp)
	}
	transparentWhite := p.renderer.compatibility.transparentStampBackground()
	multiply := p.renderer.compatibility.multiplyStampBlend()
	alpha := p.renderer.compatibility.stampAlphaByte()
	imgAlpha := alpha
	if multiply {
		imgAlpha = 255
	}
	var src *Reader
	if p.renderer != nil {
		src = p.renderer.reader
	}
	name, ref, w, h, err := p.session.registerBitmapStamp(p.ctx, src, stamp.Data, transparentWhite, imgAlpha)
	if err != nil {
		return err
	}
	if w <= 0 || h <= 0 || name == "" {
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
	placed := TranslationMatrix(stamp.Box.X, stamp.Box.Y).Multiply(Matrix{a: stamp.Box.W / float64(w), d: stamp.Box.H / float64(h)})
	fh := float64(h)
	pdfMat := gfxgo.Affine(placed.a, -placed.b, -placed.c, placed.d, placed.e+placed.c*fh, p.height-placed.f-placed.d*fh)
	var pdfClip gfxgo.Path
	if clip != nil {
		outline, oErr := geometryRectangle(Box{W: float64(w), H: float64(h)}).Transform(placed)
		contained := false
		if oErr == nil {
			if rect, ok := geometryRectangleBounds(*clip); ok {
				if ob, bErr := outline.Bounds(); bErr == nil {
					contained = ob.X >= rect.X-1e-6 && ob.Y >= rect.Y-1e-6 && ob.X+ob.W <= rect.X+rect.W+1e-6 && ob.Y+ob.H <= rect.Y+rect.H+1e-6
				}
			}
		}
		if !contained {
			pdfClip, err = pdfGeometryClipPath(clip, p.height)
			if err != nil {
				return err
			}
		}
	}
	blend := gfxgo.BlendNormal
	drawAlpha := uint8(255)
	if multiply {
		blend = gfxgo.BlendMultiply
		drawAlpha = alpha
	}
	p.content.DrawImageAlpha(name, ref, w, h, pdfMat, pdfClip, drawAlpha, blend)
	return nil
}

// drawOFDStamp 将OFD矢量印章编译为全局复用的PDF Form XObject并应用页面定位与骑缝裁剪
// 入参: s 印章定义
// 返回: error 渲染或压缩错误
func (p *pdfRenderer) drawOFDStamp(s Stamp) error {
	ctx := p.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	var readerOpts []ReaderOption
	if rt := p.renderer.runtime(); rt != nil {
		readerOpts = append(readerOpts, WithRuntime(rt))
	}
	if p.renderer.compatibility.ignorePathCase() {
		readerOpts = append(readerOpts, WithCompatibility(CompatibilityOptions{PathCase: PathCaseIgnore}))
	}
	alpha := p.renderer.compatibility.stampAlphaByte()
	multiply := p.renderer.compatibility.multiplyStampBlend()
	needGroup := alpha < 255 || multiply
	digest := pdfFastHash128(s.Data)
	type loadedStampPage struct {
		content *PageContent
		box     Box
	}
	var preReader *Reader
	var preChild *Renderer
	var prePages []loadedStampPage
	p.session.formMu.Lock()
	refSize, hasRefSize := p.session.stampSizes[digest]
	p.session.formMu.Unlock()
	if !hasRefSize {
		reader, err := NewReader(&Input{reader: bytes.NewReader(s.Data), size: int64(len(s.Data))}, readerOpts...)
		if err != nil {
			return err
		}
		defer reader.Close()
		doc, err := reader.docContext(ctx)
		if err != nil {
			return err
		}
		child := p.renderer.syncChildRenderer(reader)
		defer child.Close()
		child.transparentBackground = true
		child.compactStrokes = true
		child.compatibility = CompatibilityOptions{
			PathCase:        p.renderer.compatibility.PathCase,
			ImageMask:       p.renderer.compatibility.ImageMask,
			StampBackground: p.renderer.compatibility.StampBackground,
		}
		child.renderingStamp = true
		prePages = make([]loadedStampPage, 0, len(doc.Pages.Page))
		for _, ref := range doc.Pages.Page {
			content, err := reader.readPageContentReadOnly(ctx, ref, false, false)
			if err != nil {
				return err
			}
			sealBox, err := child.PageBoxContext(ctx, content)
			if err != nil {
				return err
			}
			if !rasterPositive(sealBox.W) || !rasterPositive(sealBox.H) {
				continue
			}
			prePages = append(prePages, loadedStampPage{content: content, box: sealBox})
			if !hasRefSize {
				refSize = [2]float64{sealBox.W, sealBox.H}
				hasRefSize = true
			} else {
				refSize[0] = min(refSize[0], sealBox.W)
				refSize[1] = min(refSize[1], sealBox.H)
			}
		}
		preReader = reader
		preChild = child
		if hasRefSize {
			p.session.formMu.Lock()
			p.session.stampSizes[digest] = refSize
			p.session.formMu.Unlock()
		}
	}
	scale := 1.0
	if hasRefSize && refSize[0] > 0 && refSize[1] > 0 {
		scale = max(s.Box.W/refSize[0], s.Box.H/refSize[1])
	}
	if p.imageScale > 1 {
		scale *= p.imageScale
	}
	scaleStep := 0
	var subScale float64
	if scale > 1+1e-6 {
		scaleStep = int(math.Ceil(scale * 4))
		subScale = float64(scaleStep) / 4
	}
	key := pdfStampFormKey{
		digest:           digest,
		printing:         p.renderer.printing,
		printContents:    p.renderer.printContents,
		annotations:      p.renderer.renderAnnotations,
		highRes:          p.renderer.dpi >= 300,
		scaleStep:        scaleStep,
		ignorePathCase:   p.renderer.compatibility.ignorePathCase(),
		relaxMask:        p.renderer.compatibility.relaxImageMask(),
		transparentWhite: p.renderer.compatibility.transparentStampBackground(),
		group:            needGroup,
	}
	var group *pdfStampFormGroup
	for {
		if err := pdfContextErr(ctx); err != nil {
			return err
		}
		p.session.formMu.Lock()
		existing, exists := p.session.stampForms[key]
		if exists {
			p.session.formMu.Unlock()
			select {
			case <-pdfContextDone(ctx):
				return pdfContextErr(ctx)
			case <-existing.done:
			}
			if existing.canceled && pdfContextErr(ctx) == nil {
				continue
			}
			group = existing
			break
		}
		group = &pdfStampFormGroup{done: make(chan struct{})}
		p.session.stampForms[key] = group
		p.session.formMu.Unlock()
		func() {
			var compileErr error
			completed := false
			defer func() {
				canceled := isPDFCancelError(ctx, compileErr)
				if !completed {
					if compileErr != nil {
						group.err = compileErr
					} else {
						group.err = fmt.Errorf("PDF stamp form aborted")
					}
				}
				if canceled {
					group.canceled = true
				}
				if !completed || canceled {
					p.session.formMu.Lock()
					if p.session.stampForms[key] == group {
						delete(p.session.stampForms, key)
					}
					p.session.formMu.Unlock()
				}
				close(group.done)
			}()
			child := preChild
			pages := prePages
			if preReader == nil {
				reader, err := NewReader(&Input{reader: bytes.NewReader(s.Data), size: int64(len(s.Data))}, readerOpts...)
				if err != nil {
					compileErr = err
					return
				}
				defer reader.Close()
				doc, err := reader.docContext(ctx)
				if err != nil {
					compileErr = err
					return
				}
				child = p.renderer.syncChildRenderer(reader)
				defer child.Close()
				child.transparentBackground = true
				child.compactStrokes = true
				child.compatibility = CompatibilityOptions{
					PathCase:        p.renderer.compatibility.PathCase,
					ImageMask:       p.renderer.compatibility.ImageMask,
					StampBackground: p.renderer.compatibility.StampBackground,
				}
				child.renderingStamp = true
				pages = make([]loadedStampPage, 0, len(doc.Pages.Page))
				for _, ref := range doc.Pages.Page {
					content, err := reader.readPageContentReadOnly(ctx, ref, false, false)
					if err != nil {
						compileErr = err
						return
					}
					sealBox, err := child.PageBoxContext(ctx, content)
					if err != nil {
						compileErr = err
						return
					}
					if !rasterPositive(sealBox.W) || !rasterPositive(sealBox.H) {
						continue
					}
					pages = append(pages, loadedStampPage{content: content, box: sealBox})
				}
			}
			forms := make([]pdfStampPageForm, 0, len(pages))
			for _, item := range pages {
				sealBox := item.box
				subPDF := p.session.acquireFormRenderer(ctx, child, sealBox.W, sealBox.H, p.zw)
				subPDF.activeComp = p.activeComp
				subPDF.imageScale = subScale
				if err := subPDF.renderPage(item.content, false); err != nil {
					p.session.releaseFormRenderer(subPDF)
					compileErr = err
					break
				}
				raw := subPDF.content.Bytes()
				data := raw
				compressed := false
				if p.session.compress {
					data = subPDF.compressStream(raw)
					compressed = true
				}
				res := subPDF.content.Resources().Clone()
				p.session.releaseFormRenderer(subPDF)
				name, formRef := p.session.allocFormNameRef()
				p.session.enqueueForm(&pdfFormEntry{
					name:              name,
					ref:               formRef,
					width:             sealBox.W,
					height:            sealBox.H,
					transparencyGroup: needGroup,
					resources:         res,
					data:              data,
					compressed:        compressed,
				})
				forms = append(forms, pdfStampPageForm{name: name, ref: formRef, width: sealBox.W, height: sealBox.H})
			}
			group.forms = forms
			group.err = compileErr
			completed = true
		}()
		break
	}
	if group.err != nil {
		return group.err
	}
	var clip gfxgo.Path
	if s.Clip != nil {
		x0 := max(s.Box.X, s.Box.X+s.Clip.X)
		y0 := max(s.Box.Y, s.Box.Y+s.Clip.Y)
		x1 := min(s.Box.X+s.Box.W, s.Box.X+s.Clip.X+s.Clip.W)
		y1 := min(s.Box.Y+s.Box.H, s.Box.Y+s.Clip.Y+s.Clip.H)
		if x1 <= x0 || y1 <= y0 {
			return nil
		}
		var b gfxgo.PathBuilder
		b.AddRect(gfxgo.RectXYWH(x0, p.height-y1, x1-x0, y1-y0))
		clip = b.Build()
	}
	blend := gfxgo.BlendNormal
	if multiply {
		blend = gfxgo.BlendMultiply
	}
	for _, pf := range group.forms {
		m := gfxgo.Translate(s.Box.X, p.height-s.Box.Y-s.Box.H).Mul(gfxgo.Scale((s.Box.W/pf.width)/codecpdf.PtPerMM, (s.Box.H/pf.height)/codecpdf.PtPerMM))
		p.content.DrawForm(pf.name, pf.ref, m, clip, alpha, blend)
	}
	return nil
}

// tryEmitDirectSimplePath 对默认几何后端的无弧纯色路径走零中间分配直出快路，严格保持坐标变换、裁剪消元与点子路径语义等价
// 入参: object 路径对象, matrix 页面变换矩阵, linear 线性矩阵, rc 已解析裁剪, fillPaint 填充画刷, strokePaint 描边画刷, shouldFill 是否填充, shouldStroke 是否描边, options 描边样式
// 返回: bool 是否已由直出快路处理, error 解析或非有限坐标错误
func (p *pdfRenderer) tryEmitDirectSimplePath(object PathObject, matrix, linear Matrix, rc *resolvedClip, fillPaint, strokePaint Paint, shouldFill, shouldStroke bool, options StrokeOptions) (bool, error) {
	if _, ok := p.geometry.(DefaultBackend); !ok || object.AbbreviatedData == "" {
		return false, nil
	}
	doFill := shouldFill && paintVisible(fillPaint)
	doStroke := shouldStroke && paintVisible(strokePaint)
	if !doFill && !doStroke {
		if _, err := walkGeometryPath(object.AbbreviatedData, nil); err != nil {
			return true, err
		}
		return true, nil
	}
	if doFill && fillPaint.Kind != PaintSolid {
		return false, nil
	}
	if doStroke {
		if strokePaint.Kind != PaintSolid || !matrixIsSimilarity(linear) || len(options.Dashes) > 0 || validateStrokeOptions(options) != nil {
			return false, nil
		}
		if doFill && fillPaint.Color.A != strokePaint.Color.A {
			return false, nil
		}
	}
	segs := p.pathSegBuf[:0]
	hasArc := false
	hasNonFinite := false
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	var startX, startY float64
	point, drawn, active, pointSubpath := false, false, false, false
	h := p.height
	updateBounds := func(x, y float64) {
		if x < minX {
			minX = x
		}
		if x > maxX {
			maxX = x
		}
		if y < minY {
			minY = y
		}
		if y > maxY {
			maxY = y
		}
	}
	_, err := walkGeometryPath(object.AbbreviatedData, func(s GeometrySegment) {
		if hasArc || hasNonFinite {
			return
		}
		switch s.Verb {
		case GeometryMove:
			if point && drawn {
				pointSubpath = true
			}
			px, py := matrix.Transform(s.End.X, s.End.Y)
			if !finite(px) || !finite(py) {
				hasNonFinite = true
				return
			}
			updateBounds(px, py)
			startX, startY = px, py
			point, drawn, active = true, false, true
			segs = append(segs, codecpdf.SimplePathSeg{Verb: codecpdf.SimplePathMove, X0: px, Y0: h - py})
		case GeometryLine:
			px, py := matrix.Transform(s.End.X, s.End.Y)
			if !finite(px) || !finite(py) {
				hasNonFinite = true
				return
			}
			updateBounds(px, py)
			point = point && px == startX && py == startY
			drawn, active = true, true
			segs = append(segs, codecpdf.SimplePathSeg{Verb: codecpdf.SimplePathLine, X0: px, Y0: h - py})
		case GeometryQuad:
			cx, cy := matrix.Transform(s.Control1.X, s.Control1.Y)
			px, py := matrix.Transform(s.End.X, s.End.Y)
			if !finite(cx) || !finite(cy) || !finite(px) || !finite(py) {
				hasNonFinite = true
				return
			}
			updateBounds(cx, cy)
			updateBounds(px, py)
			point = point && px == startX && py == startY && cx == startX && cy == startY
			drawn, active = true, true
			segs = append(segs, codecpdf.SimplePathSeg{Verb: codecpdf.SimplePathQuad, X0: cx, Y0: h - cy, X1: px, Y1: h - py})
		case GeometryCubic:
			c1x, c1y := matrix.Transform(s.Control1.X, s.Control1.Y)
			c2x, c2y := matrix.Transform(s.Control2.X, s.Control2.Y)
			px, py := matrix.Transform(s.End.X, s.End.Y)
			if !finite(c1x) || !finite(c1y) || !finite(c2x) || !finite(c2y) || !finite(px) || !finite(py) {
				hasNonFinite = true
				return
			}
			updateBounds(c1x, c1y)
			updateBounds(c2x, c2y)
			point = point && px == startX && py == startY && c1x == startX && c1y == startY && c2x == startX && c2y == startY
			drawn, active = true, true
			segs = append(segs, codecpdf.SimplePathSeg{Verb: codecpdf.SimplePathCubic, X0: c1x, Y0: h - c1y, X1: c2x, Y1: h - c2y, X2: px, Y2: h - py})
		case GeometryClose:
			if point && active {
				pointSubpath = true
			}
			point, drawn, active = true, false, false
			segs = append(segs, codecpdf.SimplePathSeg{Verb: codecpdf.SimplePathClose})
		case GeometryArc:
			hasArc = true
		}
	})
	p.pathSegBuf = segs
	if err != nil {
		return true, err
	}
	if len(segs) == 0 {
		return true, nil
	}
	if point && drawn {
		pointSubpath = true
	}
	if hasArc || hasNonFinite || (doStroke && options.Cap == "Round" && pointSubpath) {
		return false, nil
	}
	hasClipRect := false
	var clipRect gfxgo.Rect
	var pdfClip gfxgo.Path
	if rc != nil && !rc.none() {
		if rc.hasRect {
			eliminated := false
			const eps = 1e-6
			if !doStroke {
				if minX >= rc.rect.X-eps && minY >= rc.rect.Y-eps && maxX <= rc.rect.X+rc.rect.W+eps && maxY <= rc.rect.Y+rc.rect.H+eps {
					eliminated = true
				}
			} else if options.Width == 0 {
				if minX >= rc.rect.X-eps && minY >= rc.rect.Y-eps && maxX <= rc.rect.X+rc.rect.W+eps && maxY <= rc.rect.Y+rc.rect.H+eps {
					eliminated = true
				}
			} else {
				half := options.Width / 2
				var padX, padY float64
				if len(segs) == 2 && segs[0].Verb == codecpdf.SimplePathMove && segs[1].Verb == codecpdf.SimplePathLine {
					endPad := 0.0
					if options.Cap == "Round" || options.Cap == "Square" {
						endPad = half
					}
					dx := segs[1].X0 - segs[0].X0
					dy := segs[1].Y0 - segs[0].Y0
					switch {
					case dx == 0 && dy == 0:
						padX, padY = endPad, endPad
					case dy == 0:
						padX, padY = endPad, half
					case dx == 0:
						padX, padY = half, endPad
					default:
						length := math.Hypot(dx, dy)
						if finite(length) && length > 0 {
							tx, ty := dx/length, dy/length
							padX, padY = math.Abs(ty)*half, math.Abs(tx)*half
							switch options.Cap {
							case "Round":
								padX, padY = half, half
							case "Square":
								padX += math.Abs(tx) * half
								padY += math.Abs(ty) * half
							}
						} else {
							padX, padY = math.Inf(1), math.Inf(1)
						}
					}
				} else {
					factor := 1.0
					if options.Cap == "Square" {
						factor = math.Sqrt2
					}
					if options.Join != "Round" && options.Join != "Bevel" {
						ml := options.MiterLimit
						if ml <= 0 {
							ml = defaultMiterLimit
						} else if ml < 1 {
							ml = max(defaultMiterLimit, 10.0)
						}
						if ml > factor {
							factor = ml
						}
					}
					padX = half * factor
					padY = padX
				}
				if minX-padX >= rc.rect.X-eps && minY-padY >= rc.rect.Y-eps && maxX+padX <= rc.rect.X+rc.rect.W+eps && maxY+padY <= rc.rect.Y+rc.rect.H+eps {
					eliminated = true
				}
			}
			if !eliminated {
				hasClipRect = true
				clipRect = gfxgo.RectXYWH(rc.rect.X, h-(rc.rect.Y+rc.rect.H), rc.rect.W, rc.rect.H)
			}
		} else {
			clip := rc.materialize()
			if clip != nil && len(*clip) == 0 {
				return true, nil
			}
			if clip != nil {
				var clipErr error
				pdfClip, clipErr = pdfGeometryClipPath(clip, h)
				if clipErr != nil || pdfClip.Empty() {
					return true, clipErr
				}
			}
		}
	}
	rule := gfxgo.FillNonZero
	if object.Rule == "Even-Odd" {
		rule = gfxgo.FillEvenOdd
	}
	pathStyle := codecpdf.PathStyle{
		HasFill:   doFill,
		HasStroke: doStroke,
		FillRule:  rule,
	}
	if doFill {
		pathStyle.Fill = gfxgo.Solid(gfxgo.FromPremulRGBA(fillPaint.Color))
	}
	if doStroke {
		pathStyle.Stroke = gfxgo.Solid(gfxgo.FromPremulRGBA(strokePaint.Color))
		pathStyle.Style = gfxStrokeStyleFromOptions(options)
	}
	p.content.RenderSimplePath(segs, pathStyle, doFill && !doStroke, hasClipRect, clipRect, pdfClip)
	return true, nil
}

// drawPathObject 将OFD路径对象写入PDF内容流，保留纯色原生描边、矢量渐变与底纹平铺
// 入参: object 路径对象, state 继承状态
// 返回: error 渲染或编码错误
func (p *pdfRenderer) drawPathObject(object PathObject, state RenderState) error {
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
	rc, err := p.renderer.resolveObjectClip(object.Clips, object.Boundary, NewMatrix(object.CTM), state)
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
	compiler := semanticCompiler{renderer: p.renderer, geometry: p.geometry}
	style := compiler.objectStyle(styleObj, state.Defaults, linear)
	var fillPaint Paint
	if shouldFill {
		fillPaint, err = p.renderer.ResolvePaint(style.fill)
		if err != nil {
			return err
		}
	}
	var strokePaint Paint
	if shouldStroke {
		strokePaint = Paint{Kind: PaintSolid, Color: color.RGBA{A: fillAlphaByte(styleObj.Alpha)}}
		if style.stroke != nil {
			strokePaint, err = p.renderer.ResolvePaint(style.stroke)
			if err != nil {
				return err
			}
		}
	}
	if useGroup && (!paintVisible(fillPaint) || !paintVisible(strokePaint)) {
		useGroup = false
		style = compiler.objectStyle(object, state.Defaults, linear)
		if shouldFill {
			fillPaint, err = p.renderer.ResolvePaint(style.fill)
			if err != nil {
				return err
			}
		}
		if shouldStroke {
			strokePaint = Paint{Kind: PaintSolid, Color: color.RGBA{A: objAlpha}}
			if style.stroke != nil {
				strokePaint, err = p.renderer.ResolvePaint(style.stroke)
				if err != nil {
					return err
				}
			}
		}
	}
	if useGroup {
		if p.BeginTransparencyGroup(objAlpha) {
			defer p.EndTransparencyGroup()
		}
	}
	if handled, fastErr := p.tryEmitDirectSimplePath(object, matrix, linear, &rc, fillPaint, strokePaint, shouldFill, shouldStroke, style.options); handled {
		return fastErr
	}
	local := object
	local.Boundary = "0 0 1 1"
	local.CTM = ""
	localPath, err := p.geometry.Path(local)
	if err != nil {
		return err
	}
	path, err := p.geometry.Transform(localPath, matrix)
	if err != nil {
		return err
	}
	clip := rc.materialize()
	if clip != nil && len(*clip) == 0 {
		return nil
	}
	shading, _ := renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
	if shouldFill && paintVisible(fillPaint) && shouldStroke && paintVisible(strokePaint) && len(localPath) > 0 &&
		fillPaint.Kind == PaintSolid && strokePaint.Kind == PaintSolid && fillPaint.Color.A == strokePaint.Color.A &&
		matrixIsSimilarity(linear) && len(style.options.Dashes) == 0 && (style.options.Cap != "Round" || !hasPointSubpath(path)) &&
		validateStrokeOptions(style.options) == nil {
		gp, err := geometryToGfxPath(path)
		if err != nil || gp.Empty() {
			return err
		}
		rule := gfxgo.FillNonZero
		if object.Rule == "Even-Odd" {
			rule = gfxgo.FillEvenOdd
		}
		return p.emitPathWithClip(gp, codecpdf.PathStyle{
			Fill:      gfxgo.Solid(gfxgo.FromPremulRGBA(fillPaint.Color)),
			Stroke:    gfxgo.Solid(gfxgo.FromPremulRGBA(strokePaint.Color)),
			HasFill:   true,
			HasStroke: true,
			FillRule:  rule,
			Style:     gfxStrokeStyleFromOptions(style.options),
		}, pdfFlipY(p.height), simplifyStrokeGeometryClip(path, style.options, clip, 1e-6))
	}
	if shouldFill && paintVisible(fillPaint) {
		if err := p.fillGeometry(path, fillPaint, object.Rule == "Even-Odd", clip, shading, shading); err != nil {
			return err
		}
	}
	if shouldStroke && paintVisible(strokePaint) && len(localPath) > 0 {
		if !matrixIsSimilarity(linear) {
			outline, err := p.geometry.Stroke(localPath, style.localOptions)
			if err != nil {
				return err
			}
			outline, err = p.geometry.Transform(outline, matrix)
			if err != nil {
				return err
			}
			return p.fillGeometry(outline, strokePaint, false, clip, shading, shading)
		}
		return p.strokeGeometry(path, strokePaint, style.options, clip, shading, shading)
	}
	return nil
}

// fillGeometry 向PDF内容流写入填充路径，按画刷类型处理纯色、原生渐变、网格光栅或底纹平铺
// 入参: path 页面路径, paint 画刷, evenOdd 是否奇偶规则, clip 可选裁剪, patMatrix 底纹矩阵, shdMatrix 渐变矩阵
// 返回: error 渲染或编码错误
func (p *pdfRenderer) fillGeometry(path GeometryPath, paint Paint, evenOdd bool, clip *GeometryPath, patMatrix, shdMatrix Matrix) error {
	if len(path) == 0 || !paintVisible(paint) {
		return nil
	}
	if clip != nil && len(*clip) == 0 {
		return nil
	}
	path = geometryClose(path)
	if paint.Kind == PaintPattern {
		return p.fillPattern(path, evenOdd, clip, paint.Pattern, patMatrix)
	}
	if paint.Kind == PaintLinear || paint.Kind == PaintRadial {
		return p.fillGradient(path, paint, evenOdd, clip, shdMatrix)
	}
	if paint.Kind == PaintMesh {
		return p.fillRasterizedShading(path, paint, evenOdd, clip, shdMatrix)
	}
	gp, err := geometryToGfxPath(path)
	if err != nil || gp.Empty() {
		return err
	}
	rule := gfxgo.FillNonZero
	if evenOdd {
		rule = gfxgo.FillEvenOdd
	}
	return p.emitPathWithClip(gp, codecpdf.PathStyle{
		Fill:     gfxgo.Solid(gfxgo.FromPremulRGBA(paint.Color)),
		HasFill:  true,
		FillRule: rule,
	}, pdfFlipY(p.height), clip)
}

// strokeGeometry 向PDF内容流写入描边路径，纯色常规描边直出PDF描边操作符，其余展开为填充轮廓
// 入参: path 页面路径, paint 描边画刷, options 描边选项, clip 可选裁剪, patMatrix 底纹矩阵, shdMatrix 渐变矩阵
// 返回: error 渲染或编码错误
func (p *pdfRenderer) strokeGeometry(path GeometryPath, paint Paint, options StrokeOptions, clip *GeometryPath, patMatrix, shdMatrix Matrix) error {
	if len(path) == 0 || !paintVisible(paint) {
		return nil
	}
	if clip != nil && len(*clip) == 0 {
		return nil
	}
	if err := validateStrokeOptions(options); err != nil {
		return err
	}
	if paint.Kind == PaintSolid && !slices.Contains(options.Dashes, 0) && (options.Cap != "Round" || !hasPointSubpath(path)) {
		gp, err := geometryToGfxPath(path)
		if err != nil || gp.Empty() {
			return err
		}
		style := gfxStrokeStyleFromOptions(options)
		if len(style.Dashes) > 0 {
			offset, dashes := normalizeDashPattern(style.DashOffset, style.Dashes)
			if len(dashes) > 0 {
				gp = gfxgo.DashPath(gp, offset, dashes, 0.01)
				if gp.Empty() {
					return nil
				}
			}
			style.DashOffset = 0
			style.Dashes = nil
		}
		return p.emitPathWithClip(gp, codecpdf.PathStyle{
			Stroke:    gfxgo.Solid(gfxgo.FromPremulRGBA(paint.Color)),
			HasStroke: true,
			Style:     style,
		}, pdfFlipY(p.height), simplifyStrokeGeometryClip(path, options, clip, 1e-6))
	}
	outline, err := p.geometry.Stroke(path, options)
	if err != nil {
		return err
	}
	return p.fillGeometry(outline, paint, false, clip, patMatrix, shdMatrix)
}

// emitPathWithClip 在可选矢量裁剪下输出单条PDF路径指令
// 入参: path 局部或页面路径, style 路径样式, m 到PDF毫米坐标的变换矩阵, clip 可选页面裁剪路径
// 返回: error 裁剪路径转换错误
func (p *pdfRenderer) emitPathWithClip(path gfxgo.Path, style codecpdf.PathStyle, m gfxgo.Matrix, clip *GeometryPath) error {
	if clip == nil {
		p.content.RenderPath(path, style, m)
		return nil
	}
	if len(*clip) == 0 {
		return nil
	}
	if !style.HasStroke {
		if rect, ok := geometryRectangleBounds(*clip); ok {
			if b := path.Transform(m).Bounds(); !b.Empty() {
				pdfMinX, pdfMinY := rect.X, p.height-(rect.Y+rect.H)
				pdfMaxX, pdfMaxY := rect.X+rect.W, p.height-rect.Y
				if b.Min.X >= pdfMinX-1e-6 && b.Min.Y >= pdfMinY-1e-6 && b.Max.X <= pdfMaxX+1e-6 && b.Max.Y <= pdfMaxY+1e-6 {
					p.content.RenderPath(path, style, m)
					return nil
				}
			}
		}
	}
	pdfClip, err := pdfGeometryClipPath(clip, p.height)
	if err != nil || pdfClip.Empty() {
		return err
	}
	p.content.RenderPathWithClip(path, style, m, pdfClip)
	return nil
}

// fillGradient 将轴向或径向渐变写入PDF原生Shading Pattern，含透明度或复杂周期时回退紧致光栅采样
// 入参: path 页面路径, paint 渐变画刷, evenOdd 是否奇偶填充, clip 可选裁剪, shdMatrix 渐变矩阵
// 返回: error 渲染或编码错误
func (p *pdfRenderer) fillGradient(path GeometryPath, paint Paint, evenOdd bool, clip *GeometryPath, shdMatrix Matrix) error {
	s := paint.Gradient
	if s == nil {
		return nil
	}
	hasAlpha := false
	for _, st := range s.Stops {
		if st.Color.A != 255 {
			hasAlpha = true
			break
		}
	}
	extend, _ := strconv.Atoi(s.Extend)
	if s.Extend == "" {
		extend = 3
	}
	canNative := !hasAlpha && s.Sample == nil && (s.MapType == "" || s.MapType == "Direct")
	if canNative && paint.Kind == PaintRadial {
		if s.Eccentricity > 0 && s.Eccentricity < 1 {
			canNative = false
		}
	}
	if !canNative {
		return p.fillRasterizedShading(path, paint, evenOdd, clip, shdMatrix)
	}
	invShd, ok := shdMatrix.Invert()
	if !ok {
		return nil
	}
	localPath, err := p.geometry.Transform(path, invShd)
	if err != nil {
		return err
	}
	gp, err := geometryToGfxPath(localPath)
	if err != nil || gp.Empty() {
		return err
	}
	stops := make([]gfxgo.ColorStop, len(s.Stops))
	for i, st := range s.Stops {
		stops[i] = gfxgo.ColorStop{Offset: st.Offset, Color: gfxgo.FromPremulRGBA(st.Color)}
	}
	var gfxPaint gfxgo.Paint
	if paint.Kind == PaintLinear {
		gfxPaint = gfxgo.LinearGradient(gfxgo.Pt(s.Start.X, s.Start.Y), gfxgo.Pt(s.End.X, s.End.Y), stops, gfxgo.SpreadPad)
	} else {
		gfxPaint = gfxgo.RadialGradient(gfxgo.Pt(s.Start.X, s.Start.Y), s.StartRadius, gfxgo.Pt(s.End.X, s.End.Y), s.EndRadius, stops, gfxgo.SpreadPad)
	}
	gfxPaint.Gradient.ExtendStart = extend&1 != 0
	gfxPaint.Gradient.ExtendEnd = extend&2 != 0
	m := pdfFlipY(p.height).Mul(gfxgo.Affine(shdMatrix.a, shdMatrix.b, shdMatrix.c, shdMatrix.d, shdMatrix.e, shdMatrix.f))
	rule := gfxgo.FillNonZero
	if evenOdd {
		rule = gfxgo.FillEvenOdd
	}
	return p.emitPathWithClip(gp, codecpdf.PathStyle{
		Fill:     gfxPaint,
		HasFill:  true,
		FillRule: rule,
	}, m, clip)
}

// fillRasterizedShading 使用光栅后端局部采样复杂渐变或网格为PDF图像XObject
// 入参: path 填充路径, paint 渐变或网格画刷, evenOdd 是否奇偶填充, clip 可选裁剪, shdMatrix 渐变矩阵
// 返回: error 渲染或编码错误
func (p *pdfRenderer) fillRasterizedShading(path GeometryPath, paint Paint, evenOdd bool, clip *GeometryPath, shdMatrix Matrix) error {
	backend := p.renderer.internalRasterBackend()
	if backend == nil {
		return fmt.Errorf("pdf shading raster: %w", ErrBackendUnavailable)
	}
	workPath := path
	if clip != nil {
		var err error
		if evenOdd {
			workPath, err = p.geometry.Normalize(workPath, true)
			if err != nil {
				return err
			}
			evenOdd = false
		}
		workPath, err = clipGeometry(p.geometry, workPath, clip)
		if err != nil || len(workPath) == 0 {
			return err
		}
	}
	box, err := p.geometry.Bounds(workPath)
	if err != nil || !rasterPositive(box.W) || !rasterPositive(box.H) {
		return err
	}
	dpi := max(p.renderer.dpi, 150.0)
	if p.imageScale > 1 {
		dpi *= p.imageScale
	}
	maxSide := 2048.0
	if wPx, hPx := box.W*dpi/25.4, box.H*dpi/25.4; wPx > maxSide || hPx > maxSide {
		dpi *= maxSide / max(wPx, hPx)
	}
	shift := TranslationMatrix(-box.X, -box.Y)
	localPath, err := p.geometry.Transform(workPath, shift)
	if err != nil {
		return err
	}
	compiler := &semanticCompiler{renderer: p.renderer, geometry: p.geometry, page: &RasterPage{Width: box.W, Height: box.H, DPI: dpi}}
	if err := compiler.command(localPath, paint, evenOdd, nil, shift.Multiply(shdMatrix), nil); err != nil {
		return err
	}
	img, err := backend.Render(p.ctx, compiler.page)
	if err != nil {
		return err
	}
	bounds := img.Bounds()
	if bounds.Empty() {
		return nil
	}
	placed := TranslationMatrix(box.X, box.Y).Multiply(Matrix{a: box.W / float64(bounds.Dx()), d: box.H / float64(bounds.Dy())})
	return p.emitImage(img, placed, nil, nil, nil)
}

// fillPattern 在裁剪路径内展开OFD底纹单元并输出至PDF内容流
// 入参: path 填充区域, evenOdd 是否奇偶规则, clip 可选裁剪, pattern 底纹定义, object 对象原点矩阵
// 返回: error 渲染或编码错误
func (p *pdfRenderer) fillPattern(path GeometryPath, evenOdd bool, clip *GeometryPath, pattern *PatternPaint, object Matrix) error {
	if pattern == nil || pattern.Width <= 0 || pattern.Height <= 0 || pattern.CellContent.empty() {
		return nil
	}
	if p.patternReferences[pattern.Pattern] {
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
		area, err = p.geometry.Normalize(area, true)
		if err != nil {
			return err
		}
	}
	if clip != nil {
		area, err = clipGeometry(p.geometry, area, clip)
		if err != nil || len(area) == 0 {
			return err
		}
	}
	matrix := NewMatrix(pattern.CTM)
	if pattern.RelativeTo != "Page" {
		matrix = object.Multiply(matrix)
	} else if p.patternPage != nil {
		matrix = p.patternPage.Multiply(matrix)
	}
	inverse, ok := matrix.Invert()
	if !ok {
		return fmt.Errorf("invalid pattern transform")
	}
	box, err := p.geometry.Bounds(area)
	if err != nil {
		return err
	}
	box = inverse.TransformBox(box)
	startXF := math.Floor((box.X-pattern.Width)/xstep) - 1
	endXF := math.Ceil((box.X+box.W)/xstep) + 1
	startYF := math.Floor((box.Y-pattern.Height)/ystep) - 1
	endYF := math.Ceil((box.Y+box.H)/ystep) + 1
	if !finite(startXF) || !finite(endXF) || !finite(startYF) || !finite(endYF) {
		return fmt.Errorf("invalid pattern bounds")
	}
	countX, countY := endXF-startXF+1, endYF-startYF+1
	if countX <= 0 || countY <= 0 {
		return nil
	}
	patternAlpha := fillAlphaByte(pattern.Alpha)
	if patternAlpha == 0 {
		return nil
	}
	if !p.pattern && len(p.contentStack) == 0 && p.renderer != nil && p.renderer.OnPageText == nil && xstep >= pattern.Width-1e-6 && ystep >= pattern.Height-1e-6 && countX*countY >= 2 {
		handled, patErr := p.tryFillTilingPattern(path, evenOdd, clip, pattern, matrix, xstep, ystep, patternAlpha)
		if patErr != nil || handled {
			return patErr
		}
	}
	if !patternTileBoundsValid(startXF, endXF, startYF, endYF) || !finite(countX*countY) {
		return fmt.Errorf("invalid pattern bounds")
	}
	if patternAlpha < 255 {
		if p.BeginTransparencyGroup(patternAlpha) {
			defer p.EndTransparencyGroup()
		}
	}
	if p.patternReferences == nil {
		p.patternReferences = make(map[*Pattern]bool)
	}
	p.patternReferences[pattern.Pattern] = true
	prevPattern := p.pattern
	p.pattern = true
	defer func() {
		p.pattern = prevPattern
		delete(p.patternReferences, pattern.Pattern)
	}()
	cellClip := geometryRectangle(Box{W: pattern.Width, H: pattern.Height})
	for x, endX := int(startXF), int(endXF); x <= endX; x++ {
		for y, endY := int(startYF), int(endYF); y <= endY; y++ {
			if err := p.ctx.Err(); err != nil {
				return err
			}
			tile := matrix.Multiply(TranslationMatrix(float64(x)*xstep, float64(y)*ystep))
			if x%2 != 0 && (pattern.ReflectMethod == "Column" || pattern.ReflectMethod == "RowAndColumn") {
				tile = tile.Multiply(Matrix{a: -1, d: 1, e: pattern.Width})
			}
			if y%2 != 0 && (pattern.ReflectMethod == "Row" || pattern.ReflectMethod == "RowAndColumn") {
				tile = tile.Multiply(Matrix{a: 1, d: -1, f: pattern.Height})
			}
			tileClip, err := p.geometry.Transform(cellClip, tile)
			if err != nil {
				return err
			}
			combinedClip, err := clipGeometry(p.geometry, tileClip, &area)
			if err != nil || len(combinedClip) == 0 {
				if err != nil {
					return err
				}
				continue
			}
			for obj := range pattern.CellContent.objects() {
				copyObj := obj
				if err := p.renderer.WalkObjectContext(p.ctx, &copyObj, RenderState{Parent: &tile, BoundaryInCTM: true, Clip: &combinedClip}, p); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// tryFillTilingPattern 将无重叠OFD底纹编译为ISO 32000-1原生彩色Tiling Pattern以消除巨量平铺单元展开
// 入参: path 填充区域, evenOdd 是否奇偶规则, clip 可选页面裁剪, pattern 底纹定义, matrix 底纹到页面变换矩阵, xstep 水平步距, ystep 垂直步距, patternAlpha 底纹透明度
// 返回: bool 是否已由原生Tiling Pattern完成输出, error 编译或编码错误
func (p *pdfRenderer) tryFillTilingPattern(path GeometryPath, evenOdd bool, clip *GeometryPath, pattern *PatternPaint, matrix Matrix, xstep, ystep float64, patternAlpha uint8) (bool, error) {
	if pattern == nil || pattern.Pattern == nil || p.renderer.objectsUsePagePattern(pattern.CellContent.objects(), nil, nil) {
		return false, nil
	}
	var superW, superH, superXStep, superYStep float64
	switch pattern.ReflectMethod {
	case "", "Normal":
		superW, superH = pattern.Width, pattern.Height
		superXStep, superYStep = xstep, ystep
	case "Column":
		superW, superH = xstep+pattern.Width, pattern.Height
		superXStep, superYStep = 2*xstep, ystep
	case "Row":
		superW, superH = pattern.Width, ystep+pattern.Height
		superXStep, superYStep = xstep, 2*ystep
	case "RowAndColumn":
		superW, superH = xstep+pattern.Width, ystep+pattern.Height
		superXStep, superYStep = 2*xstep, 2*ystep
	default:
		return false, nil
	}
	if !rasterPositive(superW) || !rasterPositive(superH) || !rasterPositive(superXStep) || !rasterPositive(superYStep) {
		return false, nil
	}
	patMat := [6]float64{
		matrix.a,
		-matrix.b,
		-matrix.c,
		matrix.d,
		(matrix.e + matrix.c*superH) * codecpdf.PtPerMM,
		(p.height - matrix.f - matrix.d*superH) * codecpdf.PtPerMM,
	}
	for _, v := range patMat {
		if !finite(v) {
			return false, nil
		}
	}
	gfxPath, err := geometryToGfxPath(path)
	if err != nil {
		return true, err
	}
	if gfxPath.Empty() {
		return true, nil
	}
	gfxPath = gfxPath.Transform(pdfFlipY(p.height))
	pdfClip, err := pdfGeometryClipPath(clip, p.height)
	if err != nil {
		return true, err
	}
	scaleStep := 0
	var subScale float64
	if p.session.compression.ImageDPI() > 0 {
		scale := max(math.Hypot(matrix.a, matrix.b), math.Hypot(matrix.c, matrix.d))
		if p.imageScale > 1 {
			scale *= p.imageScale
		}
		if scale > 1 {
			scaleStep = int(math.Ceil(scale * 4))
			subScale = float64(scaleStep) / 4
		}
	}
	key := pdfTilingPatternKey{
		pattern:          pattern.Pattern,
		matrix:           patMat,
		width:            superW,
		height:           superH,
		xstep:            superXStep,
		ystep:            superYStep,
		reflect:          pattern.ReflectMethod,
		printing:         p.renderer.printing,
		printContents:    p.renderer.printContents,
		highRes:          p.renderer.dpi >= 300,
		scaleStep:        scaleStep,
		ignorePathCase:   p.renderer.compatibility.ignorePathCase(),
		relaxMask:        p.renderer.compatibility.relaxImageMask(),
		transparentWhite: p.renderer.compatibility.transparentStampBackground(),
	}
	var entry *pdfTilingPatternEntry
	pageScopeSet := false
	for {
		if err := pdfContextErr(p.ctx); err != nil {
			return true, err
		}
		p.session.formMu.Lock()
		if !pageScopeSet {
			key.pageScope = p.session.internPageScopeUnlocked(p.renderer.pageResources)
			pageScopeSet = true
		}
		if existing, ok := p.session.tilingPatterns[key]; ok {
			p.session.formMu.Unlock()
			select {
			case <-pdfContextDone(p.ctx):
				return true, pdfContextErr(p.ctx)
			case <-existing.done:
			}
			if existing.canceled && pdfContextErr(p.ctx) == nil {
				continue
			}
			if existing.err != nil {
				return true, existing.err
			}
			if existing.empty {
				return true, nil
			}
			return p.emitTilingPatternFill(existing, gfxPath, evenOdd, pdfClip, pattern, patternAlpha)
		}
		name, patRef := p.session.allocTilingPatternNameRefUnlocked()
		entry = &pdfTilingPatternEntry{
			done:   make(chan struct{}),
			name:   name,
			ref:    patRef,
			width:  superW,
			height: superH,
			xstep:  superXStep,
			ystep:  superYStep,
			matrix: patMat,
		}
		p.session.tilingPatterns[key] = entry
		p.session.formMu.Unlock()
		break
	}
	var walkErr error
	completed := false
	defer func() {
		canceled := isPDFCancelError(p.ctx, walkErr)
		if !completed {
			entry.err = fmt.Errorf("PDF tiling pattern aborted")
		}
		if canceled {
			entry.canceled = true
		}
		if !completed || canceled {
			p.session.formMu.Lock()
			if p.session.tilingPatterns[key] == entry {
				delete(p.session.tilingPatterns, key)
			}
			p.session.formMu.Unlock()
		}
		close(entry.done)
	}()
	subPDF := p.session.acquireFormRenderer(p.ctx, p.renderer, superW, superH, p.zw)
	defer p.session.releaseFormRenderer(subPDF)
	initLen := len(subPDF.content.Bytes())
	subPDF.activeComp = p.activeComp
	subPDF.imageScale = subScale
	subPDF.pattern = true
	subPDF.patternReferences = make(map[*Pattern]bool, len(p.patternReferences)+1)
	for k, v := range p.patternReferences {
		subPDF.patternReferences[k] = v
	}
	subPDF.patternReferences[pattern.Pattern] = true
	type tileCopy struct {
		mat  Matrix
		clip Box
	}
	var copies [4]tileCopy
	nCopies := 1
	copies[0] = tileCopy{mat: IdentityMatrix(), clip: Box{W: pattern.Width, H: pattern.Height}}
	switch pattern.ReflectMethod {
	case "Column":
		nCopies = 2
		copies[1] = tileCopy{mat: TranslationMatrix(xstep, 0).Multiply(Matrix{a: -1, d: 1, e: pattern.Width}), clip: Box{X: xstep, W: pattern.Width, H: pattern.Height}}
	case "Row":
		nCopies = 2
		copies[1] = tileCopy{mat: TranslationMatrix(0, ystep).Multiply(Matrix{a: 1, d: -1, f: pattern.Height}), clip: Box{Y: ystep, W: pattern.Width, H: pattern.Height}}
	case "RowAndColumn":
		nCopies = 4
		copies[1] = tileCopy{mat: TranslationMatrix(xstep, 0).Multiply(Matrix{a: -1, d: 1, e: pattern.Width}), clip: Box{X: xstep, W: pattern.Width, H: pattern.Height}}
		copies[2] = tileCopy{mat: TranslationMatrix(0, ystep).Multiply(Matrix{a: 1, d: -1, f: pattern.Height}), clip: Box{Y: ystep, W: pattern.Width, H: pattern.Height}}
		copies[3] = tileCopy{mat: TranslationMatrix(xstep, ystep).Multiply(Matrix{a: -1, d: -1, e: pattern.Width, f: pattern.Height}), clip: Box{X: xstep, Y: ystep, W: pattern.Width, H: pattern.Height}}
	}
	func() {
		prevCtx := p.renderer.pageContext
		p.renderer.pageContext = context.WithValue(p.ctx, pdfRendererCtxKey{}, subPDF)
		defer func() { p.renderer.pageContext = prevCtx }()
		for i := range nCopies {
			tc := copies[i]
			tcClip := geometryRectangle(tc.clip)
			for obj := range pattern.CellContent.objects() {
				copyObj := obj
				if err := p.renderer.WalkObjectContext(p.ctx, &copyObj, RenderState{Parent: &tc.mat, BoundaryInCTM: true, Clip: &tcClip}, subPDF); err != nil {
					walkErr = err
					return
				}
			}
		}
	}()
	if walkErr == nil && subPDF.imageError != nil {
		walkErr = subPDF.imageError
	}
	if walkErr == nil {
		raw := subPDF.content.Bytes()
		if len(raw) <= initLen {
			entry.empty = true
			completed = true
			return true, nil
		}
		data := raw
		compressed := false
		if p.session.compress {
			data = subPDF.compressStream(raw)
			compressed = true
		}
		entry.resources = subPDF.content.Resources()
		entry.data = data
		entry.compressed = compressed
		p.session.enqueueTilingPattern(entry)
	}
	entry.err = walkErr
	completed = true
	if walkErr != nil {
		return true, walkErr
	}
	return p.emitTilingPatternFill(entry, gfxPath, evenOdd, pdfClip, pattern, patternAlpha)
}

// emitTilingPatternFill 将已编译原生Tiling Pattern按不透明度规则写入当前PDF内容流
// 入参: entry 底纹缓存项, gfxPath PDF坐标填充路径, evenOdd 是否奇偶规则, pdfClip PDF坐标裁剪路径, pattern 底纹画刷, patternAlpha 透明度
// 返回: bool 是否完成输出, error 写入错误
func (p *pdfRenderer) emitTilingPatternFill(entry *pdfTilingPatternEntry, gfxPath gfxgo.Path, evenOdd bool, pdfClip gfxgo.Path, pattern *PatternPaint, patternAlpha uint8) (bool, error) {
	fillAlpha := patternAlpha
	useGroup := false
	if patternAlpha < 255 {
		objectCount := 0
		for range pattern.CellContent.objects() {
			objectCount++
			if objectCount > 1 {
				useGroup = true
				break
			}
		}
	}
	if useGroup {
		if p.BeginTransparencyGroup(patternAlpha) {
			defer p.EndTransparencyGroup()
			fillAlpha = 255
		}
	}
	p.content.FillTilingPattern(entry.name, entry.ref, gfxPath, evenOdd, pdfClip, fillAlpha)
	return true, nil
}

// drawImageObject 将OFD图像对象与可选边框写入PDF内容流，保留原始JPEG/JP2/JBIG2零重编码直通
// 入参: object 图像对象, state 继承状态
// 返回: error 渲染或编码错误
func (p *pdfRenderer) drawImageObject(object ImageObject, state RenderState) error {
	if object.Visible != nil && !*object.Visible || object.Alpha != nil && *object.Alpha == 0 {
		return nil
	}
	box, _ := ParseBox(object.Boundary)
	local := NewMatrix(object.CTM)
	if object.CTM == "" {
		local = Matrix{a: box.W, d: box.H}
	}
	matrix, _ := renderObjectMatrix(object.Boundary, local, state)
	clip, err := p.renderer.objectGeometryClip(object.Clips, object.Boundary, local, state)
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
		if p.BeginTransparencyGroup(uint8(clampColor(*object.Alpha))) {
			defer p.EndTransparencyGroup()
			imgAlpha = nil
			border.Alpha = nil
		}
	}
	if clip == nil || len(*clip) > 0 {
		var img image.Image
		var effectKey any
		drawAlpha := uint8(255)
		transparentStamp := p.renderer.renderingStamp && p.renderer.compatibility.transparentStampBackground()
		if !transparentStamp {
			if raw := p.rawImageResource(p.renderer, object); raw != nil {
				img = raw
				if imgAlpha != nil {
					drawAlpha = uint8(clampColor(*imgAlpha))
				}
			}
		}
		if img == nil {
			var ek imageEffectKey
			var hasEK bool
			img, ek, hasEK, err = p.renderer.imageObjectWithEffects(object, imgAlpha)
			if err != nil {
				return err
			}
			if hasEK {
				effectKey = ek
			}
		}
		bounds := img.Bounds()
		if !bounds.Empty() {
			placed := matrix.Multiply(Matrix{a: 1 / float64(bounds.Dx()), d: 1 / float64(bounds.Dy())})
			if err := p.emitImageAlpha(img, placed, clip, object.interpolate, effectKey, drawAlpha); err != nil {
				return err
			}
		}
	}
	if hasBorder {
		borderClip, err := p.renderer.imageBorderClip(object.Clips, object.Boundary, local, state)
		if err != nil {
			return err
		}
		origin, _ := renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
		border.Boundary = ""
		return p.drawPathObject(border, RenderState{Parent: &origin, BoundaryInCTM: true, Clip: borderClip})
	}
	return nil
}

// emitImage 登记去重PDF图像XObject并在PDF内容流中绘制不透明图像与独立裁剪
// 入参: img 图像, placed 像素到OFD页面毫米矩阵, clip 可选裁剪路径, interpolate 可选插值开关, imageKey 去重键
// 返回: error 编码错误
func (p *pdfRenderer) emitImage(img image.Image, placed Matrix, clip *GeometryPath, interpolate *bool, imageKey any) error {
	return p.emitImageAlpha(img, placed, clip, interpolate, imageKey, 255)
}

// emitImageAlpha 登记去重PDF图像XObject并在PDF内容流中按常量透明度与独立裁剪绘制图像
// 入参: img 图像, placed 像素到OFD页面毫米矩阵, clip 可选裁剪路径, interpolate 可选插值开关, imageKey 去重键, alpha 常量不透明度
// 返回: error 编码错误
func (p *pdfRenderer) emitImageAlpha(img image.Image, placed Matrix, clip *GeometryPath, interpolate *bool, imageKey any, alpha uint8) error {
	var rawPass *codecpdf.RawImage
	if rawImg, ok := img.(*pdfRawImage); ok && rawImg != nil && rawImg.raw != nil {
		rawPass = rawImg.raw
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return fmt.Errorf("PDF output image pixel bounds differ")
	}
	if rawPass == nil {
		if encoded, ok := img.(*EncodedImage); ok {
			switch encoded.MIME() {
			case "image/jpeg":
				if rawImg := p.rawJPEGFromEncoded(encoded); rawImg != nil {
					rawPass = rawImg.raw
				}
			case "image/png":
				transparentStamp := p.renderer != nil && p.renderer.renderingStamp && p.renderer.compatibility.transparentStampBackground()
				if !transparentStamp && p.session.compression.Mode != CompressionLossy {
					if rawImg := p.rawPNGFromEncoded(encoded); rawImg != nil {
						rawPass = rawImg.raw
					}
				}
			}
		}
	}
	fh := float64(h)
	pdfMat := gfxgo.Affine(
		placed.a, -placed.b,
		-placed.c, placed.d,
		placed.e+placed.c*fh, p.height-placed.f-placed.d*fh,
	)
	var target image.Point
	if dpi := p.session.compression.ImageDPI(); dpi > 0 {
		widthMM := math.Hypot(placed.a, placed.b) * float64(w)
		heightMM := math.Hypot(placed.c, placed.d) * fh
		if p.imageScale > 1 {
			widthMM *= p.imageScale
			heightMM *= p.imageScale
		}
		target = codecpdf.TargetImageSize(widthMM, heightMM, dpi)
		if target.X >= w && target.Y >= h {
			target = image.Point{}
		}
	}
	if interpolate == nil && w <= 8 && h <= 8 {
		sx := math.Hypot(placed.a, placed.b) * codecpdf.PtPerMM
		sy := math.Hypot(placed.c, placed.d) * codecpdf.PtPerMM
		if sx >= 4 && sy >= 4 {
			disabled := false
			interpolate = &disabled
		}
	}
	var pdfClip gfxgo.Path
	if clip != nil {
		if len(*clip) == 0 {
			return nil
		}
		outline, err := geometryRectangle(Box{W: float64(w), H: fh}).Transform(placed)
		contained := false
		if err == nil {
			if rect, ok := geometryRectangleBounds(*clip); ok {
				if ob, berr := outline.Bounds(); berr == nil {
					contained = ob.X >= rect.X-1e-6 && ob.Y >= rect.Y-1e-6 && ob.X+ob.W <= rect.X+rect.W+1e-6 && ob.Y+ob.H <= rect.Y+rect.H+1e-6
				}
			} else {
				contained = geometryConvexContains(*clip, outline)
			}
		}
		if !contained {
			pdfClip, err = pdfGeometryClipPath(clip, p.height)
			if err != nil {
				return err
			}
		}
	}
	var src *Reader
	if p.renderer != nil {
		src = p.renderer.reader
	}
	name, ref, err := p.session.registerImage(p.ctx, src, img, rawPass, imageKey, target, interpolate)
	if err != nil {
		p.imageError = err
		return err
	}
	p.content.DrawImageAlpha(name, ref, w, h, pdfMat, pdfClip, alpha, gfxgo.BlendNormal)
	return nil
}

// drawTextObject 将OFD文字对象优先输出为原生可搜索PDF文字，不支持或渐变时回退矢量路径并叠加3 Tr不可见文字层
// 入参: object 文字对象, state 继承状态
// 返回: error 渲染或编码错误
func (p *pdfRenderer) drawTextObject(object TextObject, state RenderState) error {
	if object.Visible != nil && !*object.Visible {
		return nil
	}
	shouldFill := object.Fill == nil || *object.Fill
	shouldStroke := object.Stroke != nil && *object.Stroke
	invisibleText := !shouldFill && !shouldStroke
	sizeMM := object.Size
	if !finite(sizeMM) || sizeMM <= 0 {
		sizeMM = 3.5
	}
	effectiveObj := object
	effectiveObj.Size = sizeMM
	hScale := object.HScale
	if !finite(hScale) || hScale <= 0 {
		hScale = 1
	}
	effectiveObj.HScale = hScale
	localCTM := NewMatrix(object.CTM)
	matrix, linear := renderObjectMatrix(object.Boundary, localCTM, state)
	rc, err := p.renderer.resolveObjectClip(object.Clips, object.Boundary, localCTM, state)
	if err != nil {
		return err
	}
	if rc.empty {
		return nil
	}
	objAlpha := fillAlphaByte(object.Alpha)
	useGroup := shouldFill && shouldStroke && objAlpha < 255
	styleObj := object.pathStyle()
	if useGroup {
		styleObj.Alpha = nil
	}
	compiler := semanticCompiler{renderer: p.renderer, geometry: p.geometry}
	style := compiler.objectStyle(styleObj, state.Defaults, linear)
	shading, _ := renderObjectMatrix(object.Boundary, IdentityMatrix(), state)
	fillPaint := Paint{Kind: PaintSolid, Color: color.RGBA{A: fillAlphaByte(styleObj.Alpha)}}
	if style.fill != nil {
		fillPaint, err = p.renderer.ResolvePaint(style.fill)
		if err != nil {
			return err
		}
	}
	var strokePaint Paint
	if shouldStroke {
		strokePaint, err = p.renderer.ResolvePaint(style.stroke)
		if err != nil {
			return err
		}
	}
	if useGroup && (!paintVisible(fillPaint) || !paintVisible(strokePaint)) {
		useGroup = false
		style = compiler.objectStyle(object.pathStyle(), state.Defaults, linear)
		fillPaint = Paint{Kind: PaintSolid, Color: color.RGBA{A: objAlpha}}
		if style.fill != nil {
			fillPaint, err = p.renderer.ResolvePaint(style.fill)
			if err != nil {
				return err
			}
		}
		if shouldStroke {
			strokePaint, err = p.renderer.ResolvePaint(style.stroke)
			if err != nil {
				return err
			}
		}
	}
	var prepared *PreparedFont
	var fontSrc *codecpdf.FontSource
	var fontEntry *codecpdf.FontEntry
	var metrics FontMetrics
	var def *Font
	var fauxBold, fauxItalic float64
	if p.lastFontID == object.Font && p.lastFontPrepared != nil && p.lastFontDef == p.renderer.fontDefinition(object.Font) {
		prepared = p.lastFontPrepared
		def = p.lastFontDef
		metrics = p.lastFontMetrics
		fontSrc = p.lastFontSrc
		fontEntry = p.lastFontEntry
	} else {
		prepared, err = p.renderer.prepareFontLazy(object.Font)
		if err != nil {
			return err
		}
		if prepared.available() {
			metrics, err = p.renderer.preparedMetricsLazy(prepared)
			if err != nil {
				return err
			}
			def = p.renderer.fontDefinition(object.Font)
			fontSrc, _ = p.fontSourceCached(prepared, metrics, def)
			if fontSrc != nil {
				fontEntry = p.fontEntryCached(fontSrc)
			}
			ascent, _, _ := metrics.VerticalMetrics()
			p.lastFontID = object.Font
			p.lastFontDef = def
			p.lastFontPrepared = prepared
			p.lastFontMetrics = metrics
			p.lastFontSrc = fontSrc
			p.lastFontEntry = fontEntry
			p.lastFontBold = preparedFontBold(prepared, metrics)
			p.lastFontItalic = preparedFontItalic(prepared, metrics)
			p.lastFontAscent = ascent
			p.lastFontUPEM = metrics.UnitsPerEm()
		}
	}
	if prepared.available() {
		bold := object.Weight >= 600 && !textObjectSameColorStroke(p.renderer, object)
		italic := object.Italic
		if def != nil {
			if bold && basefont.NoSyntheticBold(def.FontName, def.FamilyName) {
				bold = false
			}
			if def.Bold {
				bold = true
			}
			if def.Italic {
				italic = true
			}
		}
		if bold && !p.lastFontBold {
			fauxBold = 0.02
		}
		if italic && !p.lastFontItalic {
			fauxItalic = 0.3
		}
		unit := sizeMM / float64(p.lastFontUPEM)
		effectiveObj.TextCode = textCodeOrigins(object.TextCode, float64(p.lastFontAscent)*unit)
	}
	isStamp := p.renderer != nil && p.renderer.renderingStamp
	if !isStamp && !p.pattern && p.renderer.OnPageText != nil {
		if positioned, posErr := p.renderer.positionText(effectiveObj, state, textPosFull); posErr == nil && positioned.Run.Text != "" {
			p.text.Runs = append(p.text.Runs, positioned.Run)
		}
	}
	var transforms textGlyphTransformCursor
	if len(effectiveObj.CGTransform) > 0 {
		transforms, p.trEntryBuf, p.trGlyphBuf = p.renderer.textObjectGlyphTransformCursorInto(object.Font, effectiveObj, p.trEntryBuf, p.trGlyphBuf)
	}
	angle := float64(object.CharDirection) * math.Pi / 180
	rotate := Matrix{a: math.Cos(angle), b: math.Sin(angle), c: -math.Sin(angle), d: math.Cos(angle)}
	glyphLinear := Matrix{a: linear.a, b: linear.b, c: linear.c, d: linear.d}.Multiply(rotate)
	nonUniform := shouldStroke && !matrixIsSimilarity(linear)
	solidFill := fillPaint.Kind == PaintSolid
	solidStroke := strokePaint.Kind == PaintSolid
	hasVisibleStroke := shouldStroke && style.options.Width > 0 && solidStroke && strokePaint.Color.A > 0
	var textStyle *codecpdf.TextStrokeStyle
	pdfFauxBold := false
	styleEligible := false
	if !isStamp && fontSrc != nil && fontSrc.SFNT != nil {
		if invisibleText {
			styleEligible = true
			textStyle = &codecpdf.TextStrokeStyle{RenderMode: 3}
		} else if shouldFill && !shouldStroke {
			if solidFill && (fauxBold == 0 || (fillPaint.Color.A == 255 && matrixIsSimilarity(glyphLinear) && hScale == 1)) {
				styleEligible = true
				pdfFauxBold = fauxBold > 0
			}
		} else if shouldStroke && !nonUniform && solidStroke && fauxBold == 0 {
			if shouldFill {
				if solidFill {
					styleEligible = true
					if hasVisibleStroke {
						st := gfxStrokeStyleFromOptions(style.options)
						miterLimit := 0.0
						if st.MiterLimit != nil {
							miterLimit = *st.MiterLimit
						}
						textStyle = &codecpdf.TextStrokeStyle{
							RenderMode:  2,
							FillAlpha:   fillPaint.Color.A,
							HasFill:     true,
							StrokeColor: strokePaint.Color,
							LineWidth:   st.Width,
							LineCap:     st.Cap,
							LineJoin:    st.Join,
							MiterLimit:  miterLimit,
							DashOffset:  st.DashOffset,
							Dashes:      st.Dashes,
						}
					}
				}
			} else {
				styleEligible = true
				if hasVisibleStroke {
					st := gfxStrokeStyleFromOptions(style.options)
					miterLimit := 0.0
					if st.MiterLimit != nil {
						miterLimit = *st.MiterLimit
					}
					textStyle = &codecpdf.TextStrokeStyle{
						RenderMode:  1,
						StrokeColor: strokePaint.Color,
						LineWidth:   st.Width,
						LineCap:     st.Cap,
						LineJoin:    st.Join,
						MiterLimit:  miterLimit,
						DashOffset:  st.DashOffset,
						Dashes:      st.Dashes,
					}
				} else {
					textStyle = &codecpdf.TextStrokeStyle{RenderMode: 3}
				}
			}
		}
	}
	if useGroup {
		if p.BeginTransparencyGroup(objAlpha) {
			defer p.EndTransparencyGroup()
		}
	}
	if styleEligible {
		var sfntMetrics sfntFontMetrics
		var hasSFNT bool
		if sfnt, ok := asSFNTFontMetrics(metrics); ok {
			sfntMetrics, hasSFNT = sfnt, true
		}
		fbCtx := pdfTextFallbackCtx{
			state:         state,
			style:         style,
			linear:        linear,
			shading:       shading,
			nonUniform:    nonUniform,
			invisibleText: invisibleText,
			objAlpha:      objAlpha,
		}
		handled, emitErr := p.emitNativePDFTextSinglePass(effectiveObj, object.Font, fontSrc, fontEntry, sfntMetrics, hasSFNT, transforms, sizeMM, hScale, matrix, glyphLinear, fauxBold, fauxItalic, fillPaint, strokePaint, shouldFill, shouldStroke, pdfFauxBold, textStyle, &rc, fbCtx)
		if emitErr != nil || handled {
			return emitErr
		}
	}
	clip := rc.materialize()
	if !invisibleText && objAlpha > 0 {
		positioned, err := p.renderer.positionText(effectiveObj, state, textPosGlyphsOnly)
		if err != nil {
			return err
		}
		var invLinear Matrix
		if nonUniform {
			var ok bool
			invLinear, ok = linear.Invert()
			if !ok {
				nonUniform = false
			}
		}
		for _, g := range positioned.Glyphs {
			if len(g.Path) == 0 {
				continue
			}
			if shouldFill && paintVisible(fillPaint) {
				if err := p.fillGeometry(g.Path, fillPaint, false, positioned.Clip, shading, shading); err != nil {
					return err
				}
			}
			if shouldStroke && paintVisible(strokePaint) {
				if nonUniform {
					localGlyph, err := p.geometry.Transform(g.Path, invLinear)
					if err != nil {
						return err
					}
					outline, err := p.geometry.Stroke(localGlyph, style.localOptions)
					if err != nil {
						return err
					}
					outline, err = p.geometry.Transform(outline, linear)
					if err != nil {
						return err
					}
					if err := p.fillGeometry(outline, strokePaint, false, positioned.Clip, shading, shading); err != nil {
						return err
					}
					continue
				}
				if err := p.strokeGeometry(g.Path, strokePaint, style.options, positioned.Clip, shading, shading); err != nil {
					return err
				}
			}
		}
	}
	if isStamp {
		return nil
	}
	return p.emitPDFInvisibleText(effectiveObj, state, object.Font, fontSrc, transforms, sizeMM, hScale, matrix, glyphLinear, fauxItalic, clip)
}

// emitFallbackGlyphInvisible 为单个缺失字形优先使用回退SFNT写出3 Tr真实ToUnicode字形序列，无可用字体时回退精确位置ActualText
// 入参: item 缺失字形信息, posGlyph 可选回退定位字形, sizeMM 毫米字号, makeTextMat 文本矩阵构造器, fauxItalic 伪斜体, pdfClip 页面裁剪路径
func (p *pdfRenderer) emitFallbackGlyphInvisible(item pdfTextPreparedGlyph, posGlyph *PositionedGlyph, sizeMM float64, makeTextMat func(float64, float64) gfxgo.Matrix, fauxItalic float64, pdfClip gfxgo.Path) {
	if item.rawText == "" {
		return
	}
	if posGlyph != nil && posGlyph.fontPtr != nil && posGlyph.glyphID != 0 {
		if fbMetrics, err := p.renderer.preparedMetricsLazy(posGlyph.fontPtr); err == nil && fbMetrics != nil {
			if fbSrc, err := p.fontSourceCached(posGlyph.fontPtr, fbMetrics, nil); err == nil && fbSrc != nil && fbSrc.SFNT != nil && int(posGlyph.glyphID) < int(fbSrc.SFNT.NumGlyphs()) {
				fbEntry := p.fontEntryCached(fbSrc)
				needsActual := false
				if ch, sz := utf8.DecodeRuneInString(item.rawText); sz == len(item.rawText) && ch != utf8.RuneError && ch != '\uFFFD' && ch <= 0xFFFF {
					if fbEntry != nil {
						if p.bindGlyphUnicode(fbEntry, posGlyph.glyphID, ch) != ch {
							needsActual = true
						}
					} else if mapped, has := p.lookupSingleGlyphUnicode(fbSrc, posGlyph.glyphID); !has || mapped != ch {
						needsActual = true
					}
				} else {
					needsActual = true
				}
				actual := ""
				if needsActual {
					actual = item.rawText
				}
				var gText string
				if fbEntry != nil && fbEntry.StandardName != "" {
					gText = item.rawText
				}
				mark := p.content.BeginNativeTextScope(pdfClip, actual, &codecpdf.TextStrokeStyle{RenderMode: 3})
				firstBT := p.content.SpanCount()
				adv := int32(fbSrc.SFNT.GlyphAdvance(posGlyph.glyphID))
				glyph := [1]codecpdf.TextGlyph{{ID: posGlyph.glyphID, Text: gText, XAdvance: adv}}
				p.content.RenderGlyphs(fbSrc, sizeMM, false, gfxgo.Solid(gfxgo.Black), makeTextMat(item.px, item.py), 0, fauxItalic, glyph[:])
				p.content.EndNativeTextScope(mark, p.content.SpanCount() > firstBT)
				return
			}
		}
	}
	m := makeTextMat(item.px, item.py)
	if fauxItalic != 0 {
		m = m.Mul(gfxgo.Skew(fauxItalic, 0))
	}
	p.content.WriteInvisibleActualText(m, sizeMM, item.rawText, pdfClip)
}

// emitFallbackGlyphItem 为单个缺失字形执行局部轮廓绘制并叠加3 Tr真实ToUnicode不可见文本
// 入参: obj 原始文字对象, item 缺失字形信息, sizeMM 毫米字号, makeTextMat 文本矩阵构造器, fauxItalic 伪斜体, fillPaint 填充画刷, strokePaint 描边画刷, shouldFill 是否填充, shouldStroke 是否描边, pdfClip PDF裁剪路径, fb 回退绘制上下文
// 返回: error 轮廓绘制或定位错误
func (p *pdfRenderer) emitFallbackGlyphItem(obj TextObject, item pdfTextPreparedGlyph, sizeMM float64, makeTextMat func(float64, float64) gfxgo.Matrix, fauxItalic float64, fillPaint, strokePaint Paint, shouldFill, shouldStroke bool, pdfClip gfxgo.Path, fb pdfTextFallbackCtx) error {
	if item.rawText == "" {
		return nil
	}
	subObj := obj
	subObj.CGTransform = nil
	subObj.TextCode = []TextCode{{
		X:     strconv.FormatFloat(item.posX, 'g', -1, 64),
		Y:     strconv.FormatFloat(item.posY, 'g', -1, 64),
		Value: item.rawText,
	}}
	positioned, err := p.renderer.positionText(subObj, fb.state, textPosGlyphsOnly)
	if err != nil {
		return err
	}
	var firstGlyph *PositionedGlyph
	if len(positioned.Glyphs) > 0 {
		firstGlyph = &positioned.Glyphs[0]
	}
	if !fb.invisibleText && fb.objAlpha > 0 {
		nonUniform := fb.nonUniform
		var invLinear Matrix
		if nonUniform {
			var ok bool
			invLinear, ok = fb.linear.Invert()
			if !ok {
				nonUniform = false
			}
		}
		for _, g := range positioned.Glyphs {
			if len(g.Path) == 0 {
				continue
			}
			if shouldFill && paintVisible(fillPaint) {
				if err := p.fillGeometry(g.Path, fillPaint, false, positioned.Clip, fb.shading, fb.shading); err != nil {
					return err
				}
			}
			if shouldStroke && paintVisible(strokePaint) {
				if nonUniform {
					localGlyph, err := p.geometry.Transform(g.Path, invLinear)
					if err != nil {
						return err
					}
					outline, err := p.geometry.Stroke(localGlyph, fb.style.localOptions)
					if err != nil {
						return err
					}
					outline, err = p.geometry.Transform(outline, fb.linear)
					if err != nil {
						return err
					}
					if err := p.fillGeometry(outline, strokePaint, false, positioned.Clip, fb.shading, fb.shading); err != nil {
						return err
					}
					continue
				}
				if err := p.strokeGeometry(g.Path, strokePaint, fb.style.options, positioned.Clip, fb.shading, fb.shading); err != nil {
					return err
				}
			}
		}
	}
	p.emitFallbackGlyphInvisible(item, firstGlyph, sizeMM, makeTextMat, fauxItalic, pdfClip)
	return nil
}

// emitNativePDFTextSinglePass 单遍完成字形支持校验、逐字缺字回退、Unicode绑定、Boundary裁剪消元与批量TJ写出
// 入参: obj 文字对象, fontID 字体标识, fontSrc PDF字体来源, entry 预查字体登记项, sfntMetrics 字体边界快轨度量, hasSFNT 是否含内置SFNT度量, transforms 字形变换游标, sizeMM 毫米字号, hScale 水平缩放, matrix 页面矩阵, glyphLinear 字形线性矩阵, fauxBold 伪粗体, fauxItalic 伪斜体, fillPaint 填充画刷, strokePaint 描边画刷, shouldFill 是否填充, shouldStroke 是否描边, pdfFauxBold 是否伪粗体描边, textStyle 文本渲染模式样式, rc 已解析裁剪, fb 缺字回退上下文
// 返回: bool 是否已由原生文字路径处理, error 裁剪或编码错误
func (p *pdfRenderer) emitNativePDFTextSinglePass(obj TextObject, fontID string, fontSrc *codecpdf.FontSource, entry *codecpdf.FontEntry, sfntMetrics sfntFontMetrics, hasSFNT bool, transforms textGlyphTransformCursor, sizeMM, hScale float64, matrix, glyphLinear Matrix, fauxBold, fauxItalic float64, fillPaint, strokePaint Paint, shouldFill, shouldStroke, pdfFauxBold bool, textStyle *codecpdf.TextStrokeStyle, rc *resolvedClip, fb pdfTextFallbackCtx) (bool, error) {
	transforms.index = 0
	numGlyphs := int(fontSrc.SFNT.NumGlyphs())
	if entry == nil {
		entry = p.fontEntryCached(fontSrc)
	}
	needGlyphText := entry != nil && entry.StandardName != ""
	needsActual := obj.ReadDirection != 0 || obj.CharDirection != 0
	lines := newTextLineScanner(obj)
	allInsideBoundary := rc != nil && rc.hasRect && hasSFNT
	var clipRect Box
	var boundMat Matrix
	var boundPad float64
	var strokePad float64
	if allInsideBoundary {
		clipRect = rc.rect
		boundMat = glyphLinear.Multiply(Matrix{a: hScale, d: 1})
		if fauxItalic != 0 {
			boundMat = boundMat.Multiply(Matrix{a: 1, c: -fauxItalic, d: 1})
		}
		if fauxBold > 0 {
			boundPad += sizeMM * 0.04
		}
		if shouldStroke && textStyle != nil && textStyle.LineWidth > 0 {
			factor := 1.0
			if textStyle.LineCap == gfxgo.CapSquare {
				factor = math.Sqrt2
			}
			if textStyle.LineJoin != gfxgo.JoinRound && textStyle.LineJoin != gfxgo.JoinBevel {
				ml := textStyle.MiterLimit
				if ml <= 0 {
					ml = defaultMiterLimit
				} else if ml < 1 {
					ml = max(defaultMiterLimit, 10.0)
				}
				if ml > factor {
					factor = ml
				}
			}
			strokePad = 0.5 * textStyle.LineWidth * factor
		}
	}
	prepared := p.textGlyphBuf[:0]
	codePos := 0
	hasContent := false
	hasMissing := false
	validCount := 0
	minPX, minPY := math.Inf(1), math.Inf(1)
	maxPX, maxPY := math.Inf(-1), math.Inf(-1)
	for _, tc := range obj.TextCode {
		if tc.Value != "" || tc.Index != "" {
			hasContent = true
		}
		tcLineBreak := lines.next(tc)
		if tcLineBreak {
			needsActual = true
		}
		positioner := NewTextPositioner(tc, obj.ReadDirection)
		if tc.Index == "" && len(transforms.entries) == 0 {
			val := tc.Value
			if strings.ContainsAny(val, "\r\n") {
				val = strings.TrimSpace(val)
			}
			hasEscape := strings.Contains(val, "\\")
			var prevPosX, prevPosY float64
			idx := 0
			for bi := 0; bi < len(val); {
				var ch rune
				if hasEscape && val[bi] == '\\' && bi+5 <= len(val) {
					if code, ok := parseHex4Code(val[bi+1 : bi+5]); ok {
						decoded := rune(code)
						if !utf16.IsSurrogate(decoded) {
							ch = decoded
							bi += 5
						} else if decoded >= 0xd800 && decoded <= 0xdbff && bi+10 <= len(val) && val[bi+5] == '\\' {
							if low, ok := parseHex4Code(val[bi+6 : bi+10]); ok && low >= 0xdc00 && low <= 0xdfff {
								ch = utf16.DecodeRune(decoded, rune(low))
								bi += 10
							} else {
								r, sz := utf8.DecodeRuneInString(val[bi:])
								ch = r
								bi += sz
							}
						} else {
							r, sz := utf8.DecodeRuneInString(val[bi:])
							ch = r
							bi += sz
						}
					} else {
						r, sz := utf8.DecodeRuneInString(val[bi:])
						ch = r
						bi += sz
					}
				} else if val[bi] < utf8.RuneSelf {
					ch = rune(val[bi])
					bi++
				} else {
					r, sz := utf8.DecodeRuneInString(val[bi:])
					ch = r
					bi += sz
				}
				pos := positioner.Next()
				px := matrix.a*pos.X + matrix.c*pos.Y + matrix.e
				py := matrix.b*pos.X + matrix.d*pos.Y + matrix.f
				lineJump := idx > 0 && pdfIsBaselineJump(obj.ReadDirection, prevPosX, prevPosY, pos.X, pos.Y, sizeMM)
				if lineJump {
					needsActual = true
				}
				prevPosX, prevPosY = pos.X, pos.Y
				gid := fontSrc.SFNT.GlyphIndex(ch)
				if gid == 0 || int(gid) >= numGlyphs {
					if unicode.IsSpace(ch) {
						needsActual = true
						prepared = append(prepared, pdfTextPreparedGlyph{
							rawText:    string(ch),
							bindRune:   ch,
							posX:       pos.X,
							posY:       pos.Y,
							px:         px,
							py:         py,
							breakBatch: false,
							lineBreak:  (idx == 0 && tcLineBreak) || lineJump,
						})
						idx++
						continue
					}
					hasMissing = true
					prepared = append(prepared, pdfTextPreparedGlyph{
						rawText:    string(ch),
						bindRune:   ch,
						posX:       pos.X,
						posY:       pos.Y,
						px:         px,
						py:         py,
						breakBatch: true,
						lineBreak:  (idx == 0 && tcLineBreak) || lineJump,
						missing:    true,
					})
					idx++
					continue
				}
				validCount++
				if allInsideBoundary {
					if px < minPX {
						minPX = px
					}
					if px > maxPX {
						maxPX = px
					}
					if py < minPY {
						minPY = py
					}
					if py > maxPY {
						maxPY = py
					}
				}
				if ch > 0xFFFF {
					needsActual = true
				}
				var glyphText string
				if needGlyphText {
					glyphText = string(ch)
				}
				prepared = append(prepared, pdfTextPreparedGlyph{
					id:         gid,
					text:       glyphText,
					bindRune:   ch,
					posX:       pos.X,
					posY:       pos.Y,
					px:         px,
					py:         py,
					breakBatch: idx == 0 || lineJump,
					lineBreak:  (idx == 0 && tcLineBreak) || lineJump,
				})
				idx++
			}
			codePos += idx
			continue
		}
		runes := textCodeRunes(tc.Value)
		var glyphs []textGlyph
		if tc.Index != "" {
			glyphs = p.renderer.parseIndexGlyphs(tc.Index, fontID)
			if len(runes) > 0 && len(runes) != len(glyphs) {
				needsActual = true
			}
		} else {
			glyphs = transforms.glyphsInto(p.tcGlyphScratch[:0], runes, codePos)
			p.tcGlyphScratch = glyphs
			if len(glyphs) != len(runes) {
				needsActual = true
			}
		}
		var prevPosX, prevPosY float64
		for idx, glyph := range glyphs {
			if needGlyphText && tc.Index != "" && glyph.Text == "" && len(runes) == len(glyphs) {
				glyph.Text = string(runes[idx])
			}
			pos := positioner.Next()
			px, py := matrix.Transform(pos.X, pos.Y)
			lineJump := idx > 0 && pdfIsBaselineJump(obj.ReadDirection, prevPosX, prevPosY, pos.X, pos.Y, sizeMM)
			if lineJump {
				needsActual = true
			}
			prevPosX, prevPosY = pos.X, pos.Y
			glyphMissing := glyph.GlyphID == 0 || glyph.GlyphID >= numGlyphs
			if !glyphMissing && glyph.GlyphID < 0 {
				for _, ch := range glyph.Text {
					if fontSrc.SFNT.GlyphIndex(ch) == 0 {
						glyphMissing = true
						break
					}
				}
			}
			if glyphMissing {
				rawText := glyph.Text
				if rawText == "" && len(runes) == len(glyphs) {
					rawText = string(runes[idx])
				}
				if pdfIsWhitespaceText(rawText) {
					needsActual = true
					prepared = append(prepared, pdfTextPreparedGlyph{
						rawText:       rawText,
						posX:          pos.X,
						posY:          pos.Y,
						px:            px,
						py:            py,
						breakBatch:    false,
						lineBreak:     (idx == 0 && tcLineBreak) || lineJump,
						fromTransform: tc.Index == "",
					})
					continue
				}
				hasMissing = true
				prepared = append(prepared, pdfTextPreparedGlyph{
					rawText:       rawText,
					posX:          pos.X,
					posY:          pos.Y,
					px:            px,
					py:            py,
					breakBatch:    true,
					lineBreak:     (idx == 0 && tcLineBreak) || lineJump,
					fromTransform: tc.Index == "",
					missing:       true,
				})
				continue
			}
			gid, ok := pdfSingleGlyphID(fontSrc, glyph)
			if !ok {
				needsActual = true
				prepared = append(prepared, pdfTextPreparedGlyph{
					rawText:       glyph.Text,
					breakBatch:    true,
					lineBreak:     (idx == 0 && tcLineBreak) || lineJump,
					fromTransform: tc.Index == "",
				})
				continue
			}
			validCount++
			if allInsideBoundary {
				if px < minPX {
					minPX = px
				}
				if px > maxPX {
					maxPX = px
				}
				if py < minPY {
					minPY = py
				}
				if py > maxPY {
					maxPY = py
				}
			}
			bindCh := rune(-1)
			if tc.Index != "" {
				if len(runes) == len(glyphs) {
					bindCh = runes[idx]
					if bindCh > 0xFFFF {
						needsActual = true
					}
				} else if glyph.Text != "" {
					if ch, sz := utf8.DecodeRuneInString(glyph.Text); sz == len(glyph.Text) && ch != utf8.RuneError && ch <= 0xFFFF {
						bindCh = ch
					} else {
						needsActual = true
					}
				} else if mapped, has := p.lookupSingleGlyphUnicode(fontSrc, gid); has && mapped <= 0xFFFF {
					bindCh = mapped
				} else {
					needsActual = true
				}
			} else if len(glyphs) == len(runes) {
				bindCh = runes[idx]
				if bindCh > 0xFFFF {
					needsActual = true
				}
			} else if glyph.Text != "" {
				if ch, sz := utf8.DecodeRuneInString(glyph.Text); sz == len(glyph.Text) && ch != utf8.RuneError && ch != '\uFFFD' {
					bindCh = ch
				}
			}
			var glyphText string
			if needGlyphText {
				glyphText = glyph.Text
			}
			prepared = append(prepared, pdfTextPreparedGlyph{
				id:            gid,
				text:          glyphText,
				rawText:       glyph.Text,
				bindRune:      bindCh,
				posX:          pos.X,
				posY:          pos.Y,
				px:            px,
				py:            py,
				breakBatch:    idx == 0 || lineJump,
				lineBreak:     (idx == 0 && tcLineBreak) || lineJump,
				fromTransform: tc.Index == "",
			})
		}
		codePos += len(runes)
	}
	p.textGlyphBuf = prepared
	if !hasContent {
		return true, nil
	}
	if validCount == 0 {
		p.textGlyphBuf = prepared[:0]
		return false, nil
	}
	if allInsideBoundary && len(prepared) > 0 && !math.IsInf(minPX, 1) {
		globalShape, hasGlobal := sfntMetrics.fontGlobalBounds(sizeMM)
		var globalBase Box
		needRefine := true
		if hasGlobal {
			if boundPad > 0 {
				globalShape = Box{X: globalShape.X - boundPad, Y: globalShape.Y - boundPad, W: globalShape.W + 2*boundPad, H: globalShape.H + 2*boundPad}
			}
			globalBase = boundMat.TransformBox(globalShape)
			if globalBase.X+minPX-strokePad >= clipRect.X && globalBase.Y+minPY-strokePad >= clipRect.Y && globalBase.X+globalBase.W+maxPX+strokePad <= clipRect.X+clipRect.W && globalBase.Y+globalBase.H+maxPY+strokePad <= clipRect.Y+clipRect.H {
				needRefine = false
			}
		}
		if needRefine {
			var releaseBatch func()
			for i := range prepared {
				item := prepared[i]
				if item.id == 0 {
					continue
				}
				if hasGlobal && globalBase.X+item.px-strokePad >= clipRect.X && globalBase.Y+item.py-strokePad >= clipRect.Y && globalBase.X+globalBase.W+item.px+strokePad <= clipRect.X+clipRect.W && globalBase.Y+globalBase.H+item.py+strokePad <= clipRect.Y+clipRect.H {
					continue
				}
				shape, okBound, hit := sfntMetrics.cachedFastGlyphBounds(item.id, sizeMM)
				if !hit {
					if releaseBatch == nil {
						releaseBatch = sfntMetrics.BeginGlyphBatch()
					}
					shape, okBound = sfntMetrics.fastGlyphBounds(item.id, sizeMM)
				}
				if !okBound {
					allInsideBoundary = false
					break
				}
				if shape == (Box{}) {
					continue
				}
				if boundPad > 0 {
					shape = Box{X: shape.X - boundPad, Y: shape.Y - boundPad, W: shape.W + 2*boundPad, H: shape.H + 2*boundPad}
				}
				gbox := Matrix{a: boundMat.a, b: boundMat.b, c: boundMat.c, d: boundMat.d, e: item.px, f: item.py}.TransformBox(shape)
				if gbox.X-strokePad < clipRect.X || gbox.Y-strokePad < clipRect.Y || gbox.X+gbox.W+strokePad > clipRect.X+clipRect.W || gbox.Y+gbox.H+strokePad > clipRect.Y+clipRect.H {
					allInsideBoundary = false
					break
				}
			}
			if releaseBatch != nil {
				releaseBatch()
			}
		}
	}
	for i := range prepared {
		item := &prepared[i]
		if item.id == 0 {
			continue
		}
		if item.bindRune >= 0 && item.bindRune != utf8.RuneError && item.bindRune != '\uFFFD' {
			if entry != nil {
				if p.bindGlyphUnicode(entry, item.id, item.bindRune) != item.bindRune {
					needsActual = true
				}
			} else if !needsActual {
				if mapped, has := p.lookupSingleGlyphUnicode(fontSrc, item.id); !has || mapped != item.bindRune {
					needsActual = true
				}
			}
		} else if !needsActual {
			needsActual = true
		}
	}
	var actualText string
	if needsActual && !hasMissing {
		actualText = p.pdfActualText(obj, fontID, fontSrc)
	}
	segmentActualText := func(start int) string {
		if !needsActual {
			return ""
		}
		if !hasMissing {
			return actualText
		}
		var sb strings.Builder
		for j := start; j < len(prepared) && !prepared[j].missing; j++ {
			seg := prepared[j]
			if seg.lineBreak && sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			if seg.rawText != "" {
				sb.WriteString(seg.rawText)
			} else if seg.fromTransform {
				continue
			} else if seg.bindRune >= 0 && seg.bindRune != utf8.RuneError && seg.bindRune != '\uFFFD' {
				sb.WriteRune(seg.bindRune)
			} else if seg.id != 0 {
				if ch, ok := p.lookupSingleGlyphUnicode(fontSrc, seg.id); ok {
					sb.WriteRune(ch)
				}
			}
		}
		return sb.String()
	}
	var pdfClip gfxgo.Path
	if (!allInsideBoundary || hasMissing) && rc != nil {
		if rc.hasRect {
			pdfClip = rectGfxPath(gfxgo.RectXYWH(rc.rect.X, p.height-(rc.rect.Y+rc.rect.H), rc.rect.W, rc.rect.H))
		} else if clip := rc.materialize(); clip != nil && len(*clip) > 0 {
			var clipErr error
			pdfClip, clipErr = pdfGeometryClipPath(clip, p.height)
			if clipErr != nil {
				return true, clipErr
			}
		}
	}
	upem := float64(fontSrc.SFNT.UnitsPerEm())
	if upem <= 0 {
		upem = 1000
	}
	mmPerEm := sizeMM / upem
	inlineFauxBold := 0.0
	if pdfFauxBold && textStyle == nil {
		boldScale := math.Sqrt(math.Abs(glyphLinear.a*glyphLinear.d - glyphLinear.b*glyphLinear.c))
		if boldScale <= 0 {
			boldScale = 1
		}
		inlineFauxBold = fauxBold * boldScale
	}
	fillColor := fillPaint.Color
	if !shouldFill && shouldStroke {
		fillColor = strokePaint.Color
	}
	if !shouldFill && !shouldStroke {
		fillColor = color.RGBA{A: 255}
	}
	gfxFill := gfxgo.Solid(gfxgo.FromPremulRGBA(fillColor))
	isCFF := fontSrc.SFNT.IsCFF
	batch := p.textBatchBuf[:0]
	var batchIDs map[uint16]bool
	if isCFF {
		if p.textBatchIDs == nil {
			p.textBatchIDs = make(map[uint16]bool, 64)
		} else {
			clear(p.textBatchIDs)
		}
		batchIDs = p.textBatchIDs
	}
	var batchY, batchPX, batchPY float64
	gMat := glyphLinear.Multiply(Matrix{a: hScale, d: 1})
	var textGlyphsBuf [64]codecpdf.TextGlyph
	flushBatch := func() {
		if len(batch) == 0 {
			return
		}
		var glyphs []codecpdf.TextGlyph
		if len(batch) <= len(textGlyphsBuf) {
			glyphs = textGlyphsBuf[:len(batch)]
		} else {
			if cap(p.textCodeGlyphBuf) < len(batch) {
				p.textCodeGlyphBuf = make([]codecpdf.TextGlyph, len(batch))
			}
			glyphs = p.textCodeGlyphBuf[:len(batch)]
		}
		unitScale := hScale * mmPerEm
		x0 := batch[0].x
		var cursor int64
		for i, item := range batch {
			adv := int32(fontSrc.SFNT.GlyphAdvance(item.id))
			if i+1 < len(batch) && unitScale > 0 {
				target := int64(math.Round((batch[i+1].x - x0) / unitScale))
				adv = int32(target - cursor)
				cursor = target
			}
			glyphs[i] = codecpdf.TextGlyph{ID: item.id, Text: item.glyph.Text, XAdvance: adv}
		}
		p.content.RenderGlyphs(fontSrc, sizeMM, false, gfxFill, gfxgo.Affine(gMat.a, -gMat.b, -gMat.c, gMat.d, batchPX, p.height-batchPY), inlineFauxBold, fauxItalic, glyphs)
		batch = batch[:0]
		clear(batchIDs)
	}
	var scopeOpen bool
	var scopeMark codecpdf.TextScopeMark
	var firstBT int
	nativeClip := pdfClip
	if allInsideBoundary {
		nativeClip = gfxgo.Path{}
	}
	openScope := func(start int) {
		if scopeOpen {
			return
		}
		scopeMark = p.content.BeginNativeTextScope(nativeClip, segmentActualText(start), textStyle)
		firstBT = p.content.SpanCount()
		scopeOpen = true
	}
	closeScope := func() {
		if !scopeOpen {
			return
		}
		flushBatch()
		p.content.EndNativeTextScope(scopeMark, p.content.SpanCount() > firstBT)
		scopeOpen = false
	}
	makeTextMat := func(px, py float64) gfxgo.Matrix {
		return gfxgo.Affine(gMat.a, -gMat.b, -gMat.c, gMat.d, px, p.height-py)
	}
	segStart := 0
	flushPendingUnmapped := func(end int) {
		if !hasMissing || scopeOpen || segStart >= end {
			return
		}
		text := segmentActualText(segStart)
		if text == "" {
			return
		}
		first := prepared[segStart]
		m := makeTextMat(first.px, first.py)
		if fauxItalic != 0 {
			m = m.Mul(gfxgo.Skew(fauxItalic, 0))
		}
		p.content.WriteInvisibleActualText(m, sizeMM, text, pdfClip)
	}
	if !hasMissing {
		openScope(0)
	}
	for i := range prepared {
		item := prepared[i]
		if item.missing {
			flushPendingUnmapped(i)
			closeScope()
			if err := p.emitFallbackGlyphItem(obj, item, sizeMM, makeTextMat, fauxItalic, fillPaint, strokePaint, shouldFill, shouldStroke, pdfClip, fb); err != nil {
				p.textBatchBuf = batch[:0]
				return true, err
			}
			segStart = i + 1
			continue
		}
		if item.breakBatch {
			flushBatch()
		}
		if item.id == 0 {
			continue
		}
		openScope(segStart)
		if obj.CharDirection == 0 && mmPerEm > 0 && hScale != 0 {
			if !pdfCanJoinTextBatch(fontSrc, batch, batchY, item.posX, item.posY, sizeMM, hScale, mmPerEm, item.id, isCFF, batchIDs) {
				flushBatch()
			}
			if len(batch) == 0 {
				batchY, batchPX, batchPY = item.posY, item.px, item.py
			}
			if isCFF {
				batchIDs[item.id] = true
			}
			batch = append(batch, pdfGlyphItem{glyph: textGlyph{Text: item.text}, id: item.id, x: item.posX})
			continue
		}
		flushBatch()
		adv := int32(fontSrc.SFNT.GlyphAdvance(item.id))
		textGlyphsBuf[0] = codecpdf.TextGlyph{ID: item.id, Text: item.text, XAdvance: adv}
		p.content.RenderGlyphs(fontSrc, sizeMM, false, gfxFill, makeTextMat(item.px, item.py), inlineFauxBold, fauxItalic, textGlyphsBuf[:1])
	}
	flushPendingUnmapped(len(prepared))
	closeScope()
	p.textBatchBuf = batch[:0]
	return true, nil
}

// emitNativePDFText 将OFD文字直接以原生PDF字体与批量TJ字形顺序写入内容流，消除insertBytes内存搬移
// 入参: obj 文字对象, fontID 字体标识, fontSrc PDF字体来源, transforms 字形变换游标, sizeMM 毫米字号, hScale 水平缩放, matrix 页面矩阵, glyphLinear 字形线性矩阵, fauxBold 伪粗体, fauxItalic 伪斜体, fillPaint 填充画刷, strokePaint 描边画刷, shouldFill 是否填充, shouldStroke 是否描边, pdfFauxBold 是否伪粗体描边, textStyle 文本渲染模式样式, clip 可选页面裁剪
// 返回: error 裁剪或编码错误
func (p *pdfRenderer) emitNativePDFText(obj TextObject, fontID string, fontSrc *codecpdf.FontSource, transforms textGlyphTransformCursor, sizeMM, hScale float64, matrix, glyphLinear Matrix, fauxBold, fauxItalic float64, fillPaint, strokePaint Paint, shouldFill, shouldStroke, pdfFauxBold bool, textStyle *codecpdf.TextStrokeStyle, clip *GeometryPath) error {
	transforms.index = 0
	hasContent := false
	for _, tc := range obj.TextCode {
		if tc.Value != "" || tc.Index != "" {
			hasContent = true
			break
		}
	}
	if !hasContent {
		return nil
	}
	upem := float64(fontSrc.SFNT.UnitsPerEm())
	if upem <= 0 {
		upem = 1000
	}
	mmPerEm := sizeMM / upem
	entry := p.fontEntryCached(fontSrc)
	needsActual := p.checkPDFTextNeedsActualText(obj, fontID, fontSrc, entry, transforms, sizeMM)
	var actualText string
	if needsActual {
		actualText = p.pdfActualText(obj, fontID, fontSrc)
	}
	var pdfClip gfxgo.Path
	if clip != nil && len(*clip) > 0 {
		var clipErr error
		pdfClip, clipErr = pdfGeometryClipPath(clip, p.height)
		if clipErr != nil {
			return clipErr
		}
	}
	scopeMark := p.content.BeginNativeTextScope(pdfClip, actualText, textStyle)
	inlineFauxBold := 0.0
	if pdfFauxBold && textStyle == nil {
		boldScale := math.Sqrt(math.Abs(glyphLinear.a*glyphLinear.d - glyphLinear.b*glyphLinear.c))
		if boldScale <= 0 {
			boldScale = 1
		}
		inlineFauxBold = fauxBold * boldScale
	}
	firstBT := p.content.SpanCount()
	fillColor := fillPaint.Color
	if !shouldFill && shouldStroke {
		fillColor = strokePaint.Color
	}
	if !shouldFill && !shouldStroke {
		fillColor = color.RGBA{A: 255}
	}
	gfxFill := gfxgo.Solid(gfxgo.FromPremulRGBA(fillColor))
	isCFF := fontSrc.SFNT.IsCFF
	batch := p.textBatchBuf[:0]
	var batchIDs map[uint16]bool
	if isCFF {
		if p.textBatchIDs == nil {
			p.textBatchIDs = make(map[uint16]bool, 64)
		} else {
			clear(p.textBatchIDs)
		}
		batchIDs = p.textBatchIDs
	}
	var batchY, batchPX, batchPY float64
	gMat := glyphLinear.Multiply(Matrix{a: hScale, d: 1})
	makeTextMat := func(px, py float64) gfxgo.Matrix {
		return gfxgo.Affine(gMat.a, -gMat.b, -gMat.c, gMat.d, px, p.height-py)
	}
	var textGlyphsBuf [64]codecpdf.TextGlyph
	flushBatch := func() {
		if len(batch) == 0 {
			return
		}
		var glyphs []codecpdf.TextGlyph
		if len(batch) <= len(textGlyphsBuf) {
			glyphs = textGlyphsBuf[:len(batch)]
		} else {
			if cap(p.textCodeGlyphBuf) < len(batch) {
				p.textCodeGlyphBuf = make([]codecpdf.TextGlyph, len(batch))
			}
			glyphs = p.textCodeGlyphBuf[:len(batch)]
		}
		unitScale := hScale * mmPerEm
		x0 := batch[0].x
		var cursor int64
		for i, item := range batch {
			adv := int32(fontSrc.SFNT.GlyphAdvance(item.id))
			if i+1 < len(batch) && unitScale > 0 {
				target := int64(math.Round((batch[i+1].x - x0) / unitScale))
				adv = int32(target - cursor)
				cursor = target
			}
			glyphs[i] = codecpdf.TextGlyph{ID: item.id, Text: item.glyph.Text, XAdvance: adv}
		}
		p.content.RenderGlyphs(fontSrc, sizeMM, false, gfxFill, makeTextMat(batchPX, batchPY), inlineFauxBold, fauxItalic, glyphs)
		batch = batch[:0]
		clear(batchIDs)
	}
	transforms.index = 0
	codePos := 0
	for _, tc := range obj.TextCode {
		positioner := NewTextPositioner(tc, obj.ReadDirection)
		if tc.Index == "" && len(transforms.entries) == 0 {
			var prevPosX, prevPosY float64
			idx := 0
			forEachTextCodeRune(tc.Value, func(ch rune) {
				pos := positioner.Next()
				px, py := matrix.Transform(pos.X, pos.Y)
				if idx > 0 && pdfIsBaselineJump(obj.ReadDirection, prevPosX, prevPosY, pos.X, pos.Y, sizeMM) {
					flushBatch()
				}
				prevPosX, prevPosY = pos.X, pos.Y
				idx++
				gid := fontSrc.SFNT.GlyphIndex(ch)
				if gid == 0 {
					flushBatch()
					return
				}
				if needsActual && entry != nil && ch != utf8.RuneError && ch != '\uFFFD' {
					p.bindGlyphUnicode(entry, gid, ch)
				}
				var glyphText string
				if !needsActual {
					glyphText = string(ch)
				}
				if obj.CharDirection == 0 && mmPerEm > 0 && hScale != 0 {
					if !pdfCanJoinTextBatch(fontSrc, batch, batchY, pos.X, pos.Y, sizeMM, hScale, mmPerEm, gid, isCFF, batchIDs) {
						flushBatch()
					}
					if len(batch) == 0 {
						batchY, batchPX, batchPY = pos.Y, px, py
					}
					if isCFF {
						batchIDs[gid] = true
					}
					batch = append(batch, pdfGlyphItem{glyph: textGlyph{GlyphID: -1, Text: glyphText}, id: gid, x: pos.X})
					return
				}
				flushBatch()
				adv := int32(fontSrc.SFNT.GlyphAdvance(gid))
				textGlyphsBuf[0] = codecpdf.TextGlyph{ID: gid, Text: glyphText, XAdvance: adv}
				p.content.RenderGlyphs(fontSrc, sizeMM, false, gfxFill, makeTextMat(px, py), inlineFauxBold, fauxItalic, textGlyphsBuf[:1])
			})
			flushBatch()
			codePos += idx
			continue
		}
		runes := textCodeRunes(tc.Value)
		var glyphs []textGlyph
		if tc.Index != "" {
			glyphs = p.renderer.parseIndexGlyphs(tc.Index, fontID)
		} else {
			glyphs = transforms.glyphsInto(p.tcGlyphScratch[:0], runes, codePos)
			p.tcGlyphScratch = glyphs
		}
		var prevPosX, prevPosY float64
		for i, glyph := range glyphs {
			if tc.Index != "" && glyph.Text == "" && len(runes) == len(glyphs) {
				glyph.Text = string(runes[i])
			}
			pos := positioner.Next()
			px, py := matrix.Transform(pos.X, pos.Y)
			if i > 0 && pdfIsBaselineJump(obj.ReadDirection, prevPosX, prevPosY, pos.X, pos.Y, sizeMM) {
				flushBatch()
			}
			prevPosX, prevPosY = pos.X, pos.Y
			gid, ok := pdfSingleGlyphID(fontSrc, glyph)
			if !ok {
				flushBatch()
				continue
			}
			if needsActual && entry != nil && glyph.Text != "" {
				if ch, sz := utf8.DecodeRuneInString(glyph.Text); sz == len(glyph.Text) && ch != utf8.RuneError && ch != '\uFFFD' {
					p.bindGlyphUnicode(entry, gid, ch)
				}
			}
			if obj.CharDirection == 0 && mmPerEm > 0 && hScale != 0 {
				if !pdfCanJoinTextBatch(fontSrc, batch, batchY, pos.X, pos.Y, sizeMM, hScale, mmPerEm, gid, isCFF, batchIDs) {
					flushBatch()
				}
				if len(batch) == 0 {
					batchY, batchPX, batchPY = pos.Y, px, py
				}
				if isCFF {
					batchIDs[gid] = true
				}
				batch = append(batch, pdfGlyphItem{glyph: glyph, id: gid, x: pos.X})
				continue
			}
			flushBatch()
			adv := int32(fontSrc.SFNT.GlyphAdvance(gid))
			textGlyphsBuf[0] = codecpdf.TextGlyph{ID: gid, Text: glyph.Text, XAdvance: adv}
			p.content.RenderGlyphs(fontSrc, sizeMM, false, gfxFill, makeTextMat(px, py), inlineFauxBold, fauxItalic, textGlyphsBuf[:1])
		}
		flushBatch()
		codePos += len(runes)
	}
	p.textBatchBuf = batch[:0]
	p.content.EndNativeTextScope(scopeMark, p.content.SpanCount() > firstBT)
	return nil
}

// emitPDFInvisibleText 为已转矢量路径绘制的文字叠加3 Tr不可见文字层，优先逐字使用原生或回退字体写出真实ToUnicode字形序列
// 入参: obj 文字对象, state 渲染状态, fontID 字体标识, fontSrc 可选字体来源, transforms 字形变换游标, sizeMM 字号(毫米), hScale 水平缩放, matrix 页面矩阵, glyphLinear 字形线性矩阵, fauxItalic 伪斜体, clip 可选裁剪
// 返回: error 裁剪或编码错误
func (p *pdfRenderer) emitPDFInvisibleText(obj TextObject, state RenderState, fontID string, fontSrc *codecpdf.FontSource, transforms textGlyphTransformCursor, sizeMM, hScale float64, matrix, glyphLinear Matrix, fauxItalic float64, clip *GeometryPath) error {
	actualText := p.pdfActualText(obj, fontID, fontSrc)
	if actualText == "" {
		return nil
	}
	if fontSrc != nil && fontSrc.SFNT != nil && p.pdfFontGlyphsSupported(obj, fontID, fontSrc, transforms) {
		return p.emitNativePDFText(obj, fontID, fontSrc, transforms, sizeMM, hScale, matrix, glyphLinear, 0, fauxItalic, Paint{Kind: PaintSolid, Color: color.RGBA{A: 255}}, Paint{}, false, false, false, &codecpdf.TextStrokeStyle{RenderMode: 3}, clip)
	}
	if clip != nil && !p.invisibleTextIntersectsClip(obj, sizeMM, hScale, matrix, glyphLinear, clip) {
		return nil
	}
	pdfClip, err := pdfGeometryClipPath(clip, p.height)
	if err != nil {
		return err
	}
	gMat := glyphLinear.Multiply(Matrix{a: hScale, d: 1})
	makeTextMat := func(px, py float64) gfxgo.Matrix {
		return gfxgo.Affine(gMat.a, -gMat.b, -gMat.c, gMat.d, px, p.height-py)
	}
	var prePositioned []PositionedGlyph
	if fontSrc == nil || fontSrc.SFNT == nil {
		hasFallbackFont := false
		if positioned, posErr := p.renderer.positionText(obj, state, textPosGlyphsOnly); posErr == nil {
			prePositioned = positioned.Glyphs
			for i := range prePositioned {
				if prePositioned[i].fontPtr != nil && prePositioned[i].glyphID != 0 {
					hasFallbackFont = true
					break
				}
			}
		}
		if !hasFallbackFont {
			cx, cy := 0.0, 0.0
			if len(obj.TextCode) > 0 {
				positioner := NewTextPositioner(obj.TextCode[0], obj.ReadDirection)
				pos := positioner.Next()
				cx, cy = pos.X, pos.Y
			}
			px, py := matrix.Transform(cx, cy)
			m := makeTextMat(px, py)
			if fauxItalic != 0 {
				m = m.Mul(gfxgo.Skew(fauxItalic, 0))
			}
			p.content.WriteInvisibleActualText(m, sizeMM, actualText, pdfClip)
			return nil
		}
	}
	var entry *codecpdf.FontEntry
	var numGlyphs int
	var upem, mmPerEm float64
	var isCFF bool
	if fontSrc != nil && fontSrc.SFNT != nil {
		entry = p.fontEntryCached(fontSrc)
		numGlyphs = int(fontSrc.SFNT.NumGlyphs())
		upem = float64(fontSrc.SFNT.UnitsPerEm())
		if upem <= 0 {
			upem = 1000
		}
		mmPerEm = sizeMM / upem
		isCFF = fontSrc.SFNT.IsCFF
	}
	batch := p.textBatchBuf[:0]
	var batchIDs map[uint16]bool
	if isCFF {
		if p.textBatchIDs == nil {
			p.textBatchIDs = make(map[uint16]bool, 64)
		} else {
			clear(p.textBatchIDs)
		}
		batchIDs = p.textBatchIDs
	}
	var batchY, batchPX, batchPY float64
	var scopeOpen bool
	var scopeMark codecpdf.TextScopeMark
	var firstBT int
	var textGlyphsBuf [64]codecpdf.TextGlyph
	invisStyle := &codecpdf.TextStrokeStyle{RenderMode: 3}
	invisFill := gfxgo.Solid(gfxgo.Black)
	openNative := func() {
		if scopeOpen {
			return
		}
		scopeMark = p.content.BeginNativeTextScope(pdfClip, "", invisStyle)
		firstBT = p.content.SpanCount()
		scopeOpen = true
	}
	flushNative := func() {
		if len(batch) == 0 {
			return
		}
		var glyphs []codecpdf.TextGlyph
		if len(batch) <= len(textGlyphsBuf) {
			glyphs = textGlyphsBuf[:len(batch)]
		} else {
			if cap(p.textCodeGlyphBuf) < len(batch) {
				p.textCodeGlyphBuf = make([]codecpdf.TextGlyph, len(batch))
			}
			glyphs = p.textCodeGlyphBuf[:len(batch)]
		}
		unitScale := hScale * mmPerEm
		x0 := batch[0].x
		var cursor int64
		for i, item := range batch {
			adv := int32(fontSrc.SFNT.GlyphAdvance(item.id))
			if i+1 < len(batch) && unitScale > 0 {
				target := int64(math.Round((batch[i+1].x - x0) / unitScale))
				adv = int32(target - cursor)
				cursor = target
			}
			glyphs[i] = codecpdf.TextGlyph{ID: item.id, Text: item.glyph.Text, XAdvance: adv}
		}
		p.content.RenderGlyphs(fontSrc, sizeMM, false, invisFill, makeTextMat(batchPX, batchPY), 0, fauxItalic, glyphs)
		batch = batch[:0]
		clear(batchIDs)
	}
	closeNative := func() {
		if !scopeOpen {
			return
		}
		flushNative()
		p.content.EndNativeTextScope(scopeMark, p.content.SpanCount() > firstBT)
		scopeOpen = false
	}
	transforms.index = 0
	codePos := 0
	glyphIdx := 0
	emittedAny := false
	for _, tc := range obj.TextCode {
		positioner := NewTextPositioner(tc, obj.ReadDirection)
		if tc.Index == "" && len(transforms.entries) == 0 {
			var prevPosX, prevPosY float64
			idx := 0
			forEachTextCodeRune(tc.Value, func(ch rune) {
				curIdx := glyphIdx
				glyphIdx++
				pos := positioner.Next()
				px, py := matrix.Transform(pos.X, pos.Y)
				if idx > 0 && pdfIsBaselineJump(obj.ReadDirection, prevPosX, prevPosY, pos.X, pos.Y, sizeMM) {
					flushNative()
				}
				prevPosX, prevPosY = pos.X, pos.Y
				idx++
				var gid uint16
				var supported bool
				if fontSrc != nil && fontSrc.SFNT != nil {
					if g := fontSrc.SFNT.GlyphIndex(ch); g != 0 && int(g) < numGlyphs {
						gid, supported = g, true
					}
				}
				if supported {
					emittedAny = true
					needsActual := false
					if ch != utf8.RuneError && ch != '\uFFFD' && ch <= 0xFFFF {
						if entry != nil {
							if p.bindGlyphUnicode(entry, gid, ch) != ch {
								needsActual = true
							}
						} else if mapped, has := p.lookupSingleGlyphUnicode(fontSrc, gid); !has || mapped != ch {
							needsActual = true
						}
					} else {
						needsActual = true
					}
					chStr := string(ch)
					if needsActual {
						closeNative()
						mark := p.content.BeginNativeTextScope(pdfClip, chStr, invisStyle)
						spanStart := p.content.SpanCount()
						adv := int32(fontSrc.SFNT.GlyphAdvance(gid))
						textGlyphsBuf[0] = codecpdf.TextGlyph{ID: gid, Text: chStr, XAdvance: adv}
						p.content.RenderGlyphs(fontSrc, sizeMM, false, invisFill, makeTextMat(px, py), 0, fauxItalic, textGlyphsBuf[:1])
						p.content.EndNativeTextScope(mark, p.content.SpanCount() > spanStart)
						return
					}
					openNative()
					if obj.CharDirection == 0 && mmPerEm > 0 && hScale != 0 {
						if !pdfCanJoinTextBatch(fontSrc, batch, batchY, pos.X, pos.Y, sizeMM, hScale, mmPerEm, gid, isCFF, batchIDs) {
							flushNative()
						}
						if len(batch) == 0 {
							batchY, batchPX, batchPY = pos.Y, px, py
						}
						if isCFF {
							batchIDs[gid] = true
						}
						batch = append(batch, pdfGlyphItem{glyph: textGlyph{GlyphID: -1, Text: chStr}, id: gid, x: pos.X})
						return
					}
					flushNative()
					adv := int32(fontSrc.SFNT.GlyphAdvance(gid))
					textGlyphsBuf[0] = codecpdf.TextGlyph{ID: gid, Text: chStr, XAdvance: adv}
					p.content.RenderGlyphs(fontSrc, sizeMM, false, invisFill, makeTextMat(px, py), 0, fauxItalic, textGlyphsBuf[:1])
					return
				}
				closeNative()
				rawText := string(ch)
				emittedAny = true
				var posGlyph *PositionedGlyph
				if prePositioned != nil {
					if curIdx < len(prePositioned) {
						posGlyph = &prePositioned[curIdx]
					}
				} else {
					subObj := obj
					subObj.CGTransform = nil
					subObj.TextCode = []TextCode{{
						X:     strconv.FormatFloat(pos.X, 'g', -1, 64),
						Y:     strconv.FormatFloat(pos.Y, 'g', -1, 64),
						Value: rawText,
					}}
					if positioned, posErr := p.renderer.positionText(subObj, state, textPosGlyphsOnly); posErr == nil && len(positioned.Glyphs) > 0 {
						posGlyph = &positioned.Glyphs[0]
					}
				}
				p.emitFallbackGlyphInvisible(pdfTextPreparedGlyph{rawText: rawText, posX: pos.X, posY: pos.Y, px: px, py: py}, posGlyph, sizeMM, makeTextMat, fauxItalic, pdfClip)
			})
			flushNative()
			codePos += idx
			continue
		}
		runes := textCodeRunes(tc.Value)
		var glyphs []textGlyph
		if tc.Index != "" {
			glyphs = p.renderer.parseIndexGlyphs(tc.Index, fontID)
		} else {
			glyphs = transforms.glyphsInto(p.tcGlyphScratch[:0], runes, codePos)
			p.tcGlyphScratch = glyphs
		}
		var prevPosX, prevPosY float64
		for idx, glyph := range glyphs {
			curIdx := glyphIdx
			glyphIdx++
			if tc.Index != "" && glyph.Text == "" && len(runes) == len(glyphs) {
				glyph.Text = string(runes[idx])
			}
			pos := positioner.Next()
			px, py := matrix.Transform(pos.X, pos.Y)
			if idx > 0 && pdfIsBaselineJump(obj.ReadDirection, prevPosX, prevPosY, pos.X, pos.Y, sizeMM) {
				flushNative()
			}
			prevPosX, prevPosY = pos.X, pos.Y
			var gid uint16
			var supported bool
			if fontSrc != nil && fontSrc.SFNT != nil {
				if g, ok := pdfSingleGlyphID(fontSrc, glyph); ok && int(g) < numGlyphs {
					gid, supported = g, true
				}
			}
			if supported {
				emittedAny = true
				needsActual := false
				if glyph.Text != "" {
					if ch, sz := utf8.DecodeRuneInString(glyph.Text); sz == len(glyph.Text) && ch != utf8.RuneError && ch != '\uFFFD' && ch <= 0xFFFF {
						if entry != nil {
							if p.bindGlyphUnicode(entry, gid, ch) != ch {
								needsActual = true
							}
						} else if mapped, has := p.lookupSingleGlyphUnicode(fontSrc, gid); !has || mapped != ch {
							needsActual = true
						}
					} else {
						needsActual = true
					}
				}
				if needsActual {
					closeNative()
					mark := p.content.BeginNativeTextScope(pdfClip, glyph.Text, invisStyle)
					spanStart := p.content.SpanCount()
					adv := int32(fontSrc.SFNT.GlyphAdvance(gid))
					textGlyphsBuf[0] = codecpdf.TextGlyph{ID: gid, Text: glyph.Text, XAdvance: adv}
					p.content.RenderGlyphs(fontSrc, sizeMM, false, invisFill, makeTextMat(px, py), 0, fauxItalic, textGlyphsBuf[:1])
					p.content.EndNativeTextScope(mark, p.content.SpanCount() > spanStart)
					continue
				}
				openNative()
				if obj.CharDirection == 0 && mmPerEm > 0 && hScale != 0 {
					if !pdfCanJoinTextBatch(fontSrc, batch, batchY, pos.X, pos.Y, sizeMM, hScale, mmPerEm, gid, isCFF, batchIDs) {
						flushNative()
					}
					if len(batch) == 0 {
						batchY, batchPX, batchPY = pos.Y, px, py
					}
					if isCFF {
						batchIDs[gid] = true
					}
					batch = append(batch, pdfGlyphItem{glyph: glyph, id: gid, x: pos.X})
					continue
				}
				flushNative()
				adv := int32(fontSrc.SFNT.GlyphAdvance(gid))
				textGlyphsBuf[0] = codecpdf.TextGlyph{ID: gid, Text: glyph.Text, XAdvance: adv}
				p.content.RenderGlyphs(fontSrc, sizeMM, false, invisFill, makeTextMat(px, py), 0, fauxItalic, textGlyphsBuf[:1])
				continue
			}
			closeNative()
			rawText := glyph.Text
			if rawText == "" && len(runes) == len(glyphs) {
				rawText = string(runes[idx])
			}
			if rawText == "" {
				continue
			}
			emittedAny = true
			var posGlyph *PositionedGlyph
			if prePositioned != nil {
				if curIdx < len(prePositioned) {
					posGlyph = &prePositioned[curIdx]
				}
			} else {
				subObj := obj
				subObj.CGTransform = nil
				subObj.TextCode = []TextCode{{
					X:     strconv.FormatFloat(pos.X, 'g', -1, 64),
					Y:     strconv.FormatFloat(pos.Y, 'g', -1, 64),
					Value: rawText,
				}}
				if positioned, posErr := p.renderer.positionText(subObj, state, textPosGlyphsOnly); posErr == nil && len(positioned.Glyphs) > 0 {
					posGlyph = &positioned.Glyphs[0]
				}
			}
			p.emitFallbackGlyphInvisible(pdfTextPreparedGlyph{rawText: rawText, posX: pos.X, posY: pos.Y, px: px, py: py}, posGlyph, sizeMM, makeTextMat, fauxItalic, pdfClip)
		}
		flushNative()
		codePos += len(runes)
	}
	closeNative()
	p.textBatchBuf = batch[:0]
	if !emittedAny {
		cx, cy := 0.0, 0.0
		if len(obj.TextCode) > 0 {
			positioner := NewTextPositioner(obj.TextCode[0], obj.ReadDirection)
			pos := positioner.Next()
			cx, cy = pos.X, pos.Y
		}
		px, py := matrix.Transform(cx, cy)
		m := makeTextMat(px, py)
		if fauxItalic != 0 {
			m = m.Mul(gfxgo.Skew(fauxItalic, 0))
		}
		p.content.WriteInvisibleActualText(m, sizeMM, actualText, pdfClip)
	}
	return nil
}

// invisibleTextIntersectsClip 判断无字体或零宽字形回退的不可见文本估算字框是否与裁剪区域相交
// 入参: obj 文字对象, sizeMM 毫米字号, hScale 水平缩放, matrix 页面矩阵, glyphLinear 字形线性矩阵, clip 页面裁剪路径
// 返回: bool 估算文本范围是否与裁剪区域存在交集
func (p *pdfRenderer) invisibleTextIntersectsClip(obj TextObject, sizeMM, hScale float64, matrix, glyphLinear Matrix, clip *GeometryPath) bool {
	if clip == nil {
		return true
	}
	if len(*clip) == 0 {
		return false
	}
	cellW := sizeMM * hScale
	if !finite(cellW) || cellW <= 0 {
		cellW = 3.5
	}
	cellH := sizeMM
	if !finite(cellH) || cellH <= 0 {
		cellH = 3.5
	}
	ascent := cellH * 0.85
	descent := cellH * 0.2
	localBox := Box{X: 0, Y: -ascent, W: cellW, H: ascent + descent}
	localRect := geometryRectangle(localBox)
	for _, tc := range obj.TextCode {
		count := textCodeRuneCount(tc.Value)
		if count == 0 {
			continue
		}
		positioner := NewTextPositioner(tc, obj.ReadDirection)
		for range count {
			pos := positioner.Next()
			px, py := matrix.Transform(pos.X, pos.Y)
			gm := TranslationMatrix(px, py).Multiply(glyphLinear)
			glyphRect, err := p.geometry.Transform(localRect, gm)
			if err != nil {
				return true
			}
			clipped, err := clipGeometry(p.geometry, glyphRect, clip)
			if err != nil || len(clipped) > 0 {
				return true
			}
		}
	}
	return false
}

// pdfFontGlyphsSupported 检查文本对象的全部字形是否均可使用原字体作为PDF子集字形写出
// 入参: object 文字对象, fontID 字体标识, fontSrc 字体来源, transforms 字形变换游标
// 返回: bool 原字体是否支持全部字形原生PDF输出
func (p *pdfRenderer) pdfFontGlyphsSupported(object TextObject, fontID string, fontSrc *codecpdf.FontSource, transforms textGlyphTransformCursor) bool {
	if fontSrc == nil || fontSrc.SFNT == nil {
		return false
	}
	transforms.index = 0
	numGlyphs := int(fontSrc.SFNT.NumGlyphs())
	position := 0
	for _, code := range object.TextCode {
		if code.Index == "" && len(transforms.entries) == 0 {
			supported := true
			count := 0
			forEachTextCodeRune(code.Value, func(ch rune) {
				count++
				if supported && fontSrc.SFNT.GlyphIndex(ch) == 0 {
					supported = false
				}
			})
			if !supported {
				return false
			}
			position += count
			continue
		}
		runes := textCodeRunes(code.Value)
		var glyphs []textGlyph
		if code.Index != "" {
			glyphs = p.renderer.parseIndexGlyphs(code.Index, fontID)
		} else {
			glyphs = transforms.glyphsInto(p.tcGlyphScratch[:0], runes, position)
			p.tcGlyphScratch = glyphs
		}
		for _, glyph := range glyphs {
			if glyph.GlyphID == 0 || glyph.GlyphID >= numGlyphs {
				return false
			}
			if glyph.GlyphID < 0 {
				for _, ch := range glyph.Text {
					if fontSrc.SFNT.GlyphIndex(ch) == 0 {
						return false
					}
				}
			}
		}
		position += len(runes)
	}
	return true
}

// fontEntryCached 优先从工作Goroutine本地无锁缓存获取PDF字体登记项
// 入参: fontSrc PDF字体来源
// 返回: *codecpdf.FontEntry 字体登记项
func (p *pdfRenderer) fontEntryCached(fontSrc *codecpdf.FontSource) *codecpdf.FontEntry {
	if fontSrc == nil || p.session == nil {
		return nil
	}
	if p.localFontEntries != nil {
		if cached, ok := p.localFontEntries[fontSrc]; ok {
			return cached
		}
	} else {
		p.localFontEntries = make(map[*codecpdf.FontSource]*codecpdf.FontEntry, 8)
	}
	_, _, entry := p.session.FontResource(fontSrc, false)
	p.localFontEntries[fontSrc] = entry
	return entry
}

// bindGlyphUnicode 优先通过工作Goroutine本地无锁缓存查询或无锁原子绑定源GID对应的Unicode码点
// 入参: entry PDF字体登记项, gid 源字形编号, ch 待绑定Unicode码点
// 返回: rune 最终生效的Unicode码点
func (p *pdfRenderer) bindGlyphUnicode(entry *codecpdf.FontEntry, gid uint16, ch rune) rune {
	if entry == nil || gid == 0 || ch < 0 || ch > 0x10FFFF {
		return -1
	}
	table := p.localBoundUnicode[entry]
	if table != nil {
		if mapped, ok := table[gid]; ok {
			return mapped
		}
	} else {
		if p.localBoundUnicode == nil {
			p.localBoundUnicode = make(map[*codecpdf.FontEntry]map[uint16]rune, 8)
		}
		table = make(map[uint16]rune, 64)
		p.localBoundUnicode[entry] = table
	}
	mapped := entry.BindUnicode(gid, ch)
	table[gid] = mapped
	return mapped
}

// lookupSingleGlyphUnicode 按需单字形反查并缓存字体cmap中的首Unicode码点，不构建整张reverseCmap
// 入参: fontSrc 字体来源, gid 字形编号
// 返回: rune 映射码点, bool 是否存在有效映射
func (p *pdfRenderer) lookupSingleGlyphUnicode(fontSrc *codecpdf.FontSource, gid uint16) (rune, bool) {
	if fontSrc == nil || fontSrc.SFNT == nil {
		return 0, false
	}
	table := p.glyphUnicode[fontSrc]
	if table != nil {
		if ch, ok := table[gid]; ok {
			return ch, ch >= 0
		}
	} else {
		if p.glyphUnicode == nil {
			p.glyphUnicode = make(map[*codecpdf.FontSource]map[uint16]rune)
		}
		table = make(map[uint16]rune)
		p.glyphUnicode[fontSrc] = table
	}
	if ch, ok := fontSrc.SFNT.LookupGlyphUnicode(gid); ok {
		table[gid] = ch
		return ch, true
	}
	table[gid] = -1
	return 0, false
}

// checkPDFTextNeedsActualText 逐字绑定原始Unicode到FontEntry并检查ToUnicode能否无损还原OFD原文
// 入参: object 文字对象, fontID 字体标识, fontSrc 字体来源, entry PDF字体登记项, transforms 字形变换游标, sizeMM 毫米字号
// 返回: bool 是否需要注入ActualText
func (p *pdfRenderer) checkPDFTextNeedsActualText(object TextObject, fontID string, fontSrc *codecpdf.FontSource, entry *codecpdf.FontEntry, transforms textGlyphTransformCursor, sizeMM float64) bool {
	if object.ReadDirection != 0 || object.CharDirection != 0 {
		return true
	}
	transforms.index = 0
	lines := newTextLineScanner(object)
	codePos := 0
	for _, tc := range object.TextCode {
		if lines.next(tc) {
			return true
		}
		if pdfTextCodeMayBreak(tc, object.ReadDirection) && pdfTextCodeHasBaselineJump(tc, object.ReadDirection, sizeMM) {
			return true
		}
		if tc.Index == "" && len(transforms.entries) == 0 {
			needs := false
			count := 0
			forEachTextCodeRune(tc.Value, func(ch rune) {
				count++
				if needs {
					return
				}
				if ch > 0xFFFF {
					needs = true
					return
				}
				gid := fontSrc.SFNT.GlyphIndex(ch)
				if gid == 0 {
					needs = true
					return
				}
				if entry != nil {
					if p.bindGlyphUnicode(entry, gid, ch) != ch {
						needs = true
					}
				} else if mapped, has := p.lookupSingleGlyphUnicode(fontSrc, gid); !has || mapped != ch {
					needs = true
				}
			})
			if needs {
				return true
			}
			codePos += count
			continue
		}
		runes := textCodeRunes(tc.Value)
		if tc.Index != "" {
			glyphs := p.renderer.parseIndexGlyphs(tc.Index, fontID)
			if len(runes) > 0 && len(runes) != len(glyphs) {
				return true
			}
			for i, glyph := range glyphs {
				gid, ok := pdfSingleGlyphID(fontSrc, glyph)
				if !ok {
					return true
				}
				if len(runes) == len(glyphs) {
					if runes[i] > 0xFFFF {
						return true
					}
					if entry != nil {
						if p.bindGlyphUnicode(entry, gid, runes[i]) != runes[i] {
							return true
						}
					} else if mapped, has := p.lookupSingleGlyphUnicode(fontSrc, gid); !has || mapped != runes[i] {
						return true
					}
					continue
				}
				if glyph.Text != "" {
					ch, size := utf8.DecodeRuneInString(glyph.Text)
					if size != len(glyph.Text) || ch > 0xFFFF || ch == utf8.RuneError {
						return true
					}
					if entry != nil {
						if p.bindGlyphUnicode(entry, gid, ch) != ch {
							return true
						}
					} else if mapped, has := p.lookupSingleGlyphUnicode(fontSrc, gid); !has || mapped != ch {
						return true
					}
					continue
				}
				mapped, has := p.lookupSingleGlyphUnicode(fontSrc, gid)
				if !has || mapped > 0xFFFF {
					return true
				}
				if entry != nil && p.bindGlyphUnicode(entry, gid, mapped) != mapped {
					return true
				}
			}
			codePos += len(runes)
			continue
		}
		glyphs := transforms.glyphsInto(p.tcGlyphScratch[:0], runes, codePos)
		p.tcGlyphScratch = glyphs
		if len(glyphs) != len(runes) {
			return true
		}
		for i, glyph := range glyphs {
			if runes[i] > 0xFFFF {
				return true
			}
			gid, ok := pdfSingleGlyphID(fontSrc, glyph)
			if !ok {
				return true
			}
			if entry != nil {
				if p.bindGlyphUnicode(entry, gid, runes[i]) != runes[i] {
					return true
				}
			} else if mapped, has := p.lookupSingleGlyphUnicode(fontSrc, gid); !has || mapped != runes[i] {
				return true
			}
		}
		codePos += len(runes)
	}
	return false
}

// pdfActualText 提取PDF可复制原文，支持单TextCode内部基线跃变补齐换行及TextCode.Index反查Unicode
// 入参: object 文字对象, fontID 字体标识, fontSrc 字体来源
// 返回: string PDF ActualText原文
func (p *pdfRenderer) pdfActualText(object TextObject, fontID string, fontSrc *codecpdf.FontSource) string {
	sizeMM := object.Size
	if !finite(sizeMM) || sizeMM <= 0 {
		sizeMM = 3.5
	}
	hasIndex := false
	hasInternalBreak := false
	for _, code := range object.TextCode {
		if code.Index != "" {
			hasIndex = true
		}
		if !hasInternalBreak && pdfTextCodeHasBaselineJump(code, object.ReadDirection, sizeMM) {
			hasInternalBreak = true
		}
	}
	if !hasIndex && !hasInternalBreak {
		return object.Text()
	}
	lines := newTextLineScanner(object)
	var text strings.Builder
	for _, code := range object.TextCode {
		if lines.next(code) {
			text.WriteByte('\n')
		}
		if code.Index == "" || textCodeRuneCount(code.Value) > 0 {
			if !pdfTextCodeMayBreak(code, object.ReadDirection) || textCodeRuneCount(code.Value) <= 1 {
				forEachTextCodeRune(code.Value, func(ch rune) {
					text.WriteRune(ch)
				})
				continue
			}
			positioner := NewTextPositioner(code, object.ReadDirection)
			var prev Point
			i := 0
			forEachTextCodeRune(code.Value, func(ch rune) {
				cur := positioner.Next()
				if i > 0 && pdfIsBaselineJump(object.ReadDirection, prev.X, prev.Y, cur.X, cur.Y, sizeMM) {
					text.WriteByte('\n')
				}
				text.WriteRune(ch)
				prev = cur
				i++
			})
			continue
		}
		glyphs := p.renderer.parseIndexGlyphs(code.Index, fontID)
		mapped := false
		var segment strings.Builder
		positioner := NewTextPositioner(code, object.ReadDirection)
		var prev Point
		for i, glyph := range glyphs {
			cur := positioner.Next()
			if i > 0 && pdfIsBaselineJump(object.ReadDirection, prev.X, prev.Y, cur.X, cur.Y, sizeMM) {
				segment.WriteByte('\n')
			}
			prev = cur
			if glyph.Text != "" {
				segment.WriteString(glyph.Text)
				mapped = true
			} else if glyph.GlyphID > 0 && glyph.GlyphID <= 0xFFFF {
				if ch, ok := p.lookupSingleGlyphUnicode(fontSrc, uint16(glyph.GlyphID)); ok {
					segment.WriteRune(ch)
					mapped = true
				}
			}
		}
		if mapped {
			text.WriteString(segment.String())
		} else {
			text.WriteRune('\uFFFC')
		}
	}
	return text.String()
}

// rawImageResource 在无蒙版时读取并按路径与内容摘要去重缓存JPEG、PNG、JPX或JBIG2原始流直通对象
// 入参: renderer 渲染器, obj 图像对象
// 返回: *pdfRawImage 可直通图像，不满足条件时为nil
func (p *pdfRenderer) rawImageResource(renderer *Renderer, obj ImageObject) *pdfRawImage {
	if renderer == nil || renderer.reader == nil || obj.ImageMask != "" {
		return nil
	}
	primary := obj.ResourceID
	if obj.Substitution != "" && !sameResourceID(obj.Substitution, obj.ResourceID) && (renderer.printing || renderer.dpi >= 300) {
		primary = obj.Substitution
	}
	resPath, ok := renderer.reader.resolveResPathScoped(renderer.pageResources, primary)
	if !ok {
		return nil
	}
	clean := renderer.reader.resolvePackagePath(renderer.reader.ResPath(resPath))
	allowRGBAPNG := p.session.compression.Mode != CompressionLossy && p.session.compression.ImageDPI() == 0
	if renderer.renderingStamp {
		ctx := renderer.pageContext
		if ctx == nil {
			ctx = renderer.outputContext()
		}
		data, release, err := renderer.reader.readFileViewPooledDetachedContext(ctx, clean)
		if err != nil {
			release()
			return nil
		}
		if p.session.compression.Mode == CompressionLossy && baseimage.IsPNG(data) {
			release()
			return nil
		}
		owned := bytes.Clone(data)
		release()
		raw := tryPDFRawImageMode(ctx, owned, allowRGBAPNG)
		if raw == nil {
			return nil
		}
		raw.raw.Key = raw
		raw.release = func() {
			raw.mu.Lock()
			owned = nil
			raw.mu.Unlock()
		}
		raw.decode = func(rctx context.Context, _ *Reader) (image.Image, error) {
			raw.mu.Lock()
			buf := owned
			if raw.released || len(buf) == 0 {
				raw.mu.Unlock()
				return nil, fmt.Errorf("PDF stamp raw image pixels unavailable")
			}
			raw.refCount++
			raw.mu.Unlock()
			defer func() {
				raw.mu.Lock()
				raw.refCount--
				var rel func()
				if raw.released && raw.refCount == 0 {
					raw.raw.Data = nil
					rel = raw.release
					raw.release = nil
				}
				raw.mu.Unlock()
				if rel != nil {
					rel()
				}
			}()
			pixels, _, err := baseimage.DecodePixelsContext(rctx, buf)
			return pixels, err
		}
		return raw
	}
	var cacheKey pdfRawCacheKey
	if memData, inMem := renderer.reader.files[clean]; inMem {
		if len(memData) == 0 {
			return nil
		}
		cacheKey = pdfRawCacheKey{memPtr: &memData[0], memLen: len(memData), path: clean}
	} else if renderer.reader.archiveID != 0 {
		cacheKey = pdfRawCacheKey{archiveID: renderer.reader.archiveID, path: clean}
	} else if renderer.reader.zip != nil {
		cacheKey = pdfRawCacheKey{zip: renderer.reader.zip, path: clean}
	} else if renderer.reader.fastZip != nil {
		cacheKey = pdfRawCacheKey{fastZip: renderer.reader.fastZip, path: clean}
	} else if src := renderer.reader.encryptedSource(); src != nil {
		cacheKey = pdfRawCacheKey{encrypted: src, path: clean}
	} else {
		cacheKey = pdfRawCacheKey{reader: renderer.reader, path: clean}
	}
	p.session.rawMu.Lock()
	if cached, found := p.session.rawCache[cacheKey]; found {
		p.session.rawMu.Unlock()
		if cached != nil {
			cached.attachSource(renderer.reader, clean, allowRGBAPNG)
		}
		return cached
	}
	p.session.rawMu.Unlock()
	ctx := renderer.pageContext
	if ctx == nil {
		ctx = renderer.outputContext()
	}
	data, release, err := renderer.reader.readFileViewPooledDetachedContext(ctx, clean)
	if err != nil {
		release()
		return nil
	}
	if p.session.compression.Mode == CompressionLossy && baseimage.IsPNG(data) {
		release()
		return nil
	}
	digest := pdfFastHash128(data)
	p.session.rawMu.Lock()
	if cached, found := p.session.rawDigest[digest]; found {
		p.session.rawCache[cacheKey] = cached
		p.session.rawMu.Unlock()
		release()
		if cached != nil {
			cached.attachSource(renderer.reader, clean, allowRGBAPNG)
		}
		return cached
	}
	p.session.rawMu.Unlock()
	raw := tryPDFRawImageMode(ctx, data, allowRGBAPNG)
	if raw == nil && ctx.Err() != nil {
		release()
		return nil
	}
	if raw != nil {
		raw.raw.Key = raw
		if sliceSharesBacking(raw.raw.Data, data) {
			raw.release = release
			release = nil
		}
		raw.attachSource(renderer.reader, clean, allowRGBAPNG)
	}
	if release != nil {
		release()
	}
	p.session.rawMu.Lock()
	if existing, found := p.session.rawDigest[digest]; found {
		p.session.rawCache[cacheKey] = existing
		p.session.rawMu.Unlock()
		if raw != nil {
			raw.releaseData()
		}
		if existing != nil {
			existing.attachSource(renderer.reader, clean, allowRGBAPNG)
		}
		return existing
	}
	p.session.rawDigest[digest] = raw
	p.session.rawCache[cacheKey] = raw
	p.session.rawMu.Unlock()
	return raw
}

// rawJPEGFromEncoded 将不透明且无额外色彩转换的惰性JPEG图像转入内容去重的DCTDecode直通对象
// 入参: encoded 惰性编码JPEG图像
// 返回: *pdfRawImage 可直通JPEG对象，不满足条件时为nil
func (p *pdfRenderer) rawJPEGFromEncoded(encoded *EncodedImage) *pdfRawImage {
	if encoded == nil || encoded.inner == nil || encoded.inner.NeedsColorTransform() {
		return nil
	}
	data := encoded.Bytes()
	digest := pdfFastHash128(data)
	p.session.rawMu.Lock()
	if cached, found := p.session.rawDigest[digest]; found {
		p.session.rawMu.Unlock()
		if cached == nil || cached.canAcquire() {
			return cached
		}
	} else {
		p.session.rawMu.Unlock()
	}
	w, h, colorSpace, ok := probePDFRawJPEG(p.ctx, data, false)
	if !ok || encoded.Bounds() != image.Rect(0, 0, w, h) {
		return nil
	}
	model := encoded.ColorModel()
	if colorSpace == "DeviceRGB" && model != color.YCbCrModel || colorSpace == "DeviceGray" && model != color.GrayModel {
		return nil
	}
	raw := &pdfRawImage{raw: &codecpdf.RawImage{Filter: "DCTDecode", Width: w, Height: h, BitsPerComponent: 8, ColorSpace: colorSpace, Data: data}}
	raw.raw.Key = raw
	p.session.rawMu.Lock()
	if existing, found := p.session.rawDigest[digest]; found && (existing == nil || existing.canAcquire()) {
		p.session.rawMu.Unlock()
		return existing
	}
	p.session.rawDigest[digest] = raw
	p.session.rawMu.Unlock()
	return raw
}

// rawPNGFromEncoded 将符合严格白名单的惰性PNG图像转入内容去重的FlateDecode Predictor 15直通对象
// 入参: encoded 惰性编码PNG图像
// 返回: *pdfRawImage 可直通PNG对象，不满足条件时为nil
func (p *pdfRenderer) rawPNGFromEncoded(encoded *EncodedImage) *pdfRawImage {
	if encoded == nil || encoded.inner == nil || encoded.inner.NeedsColorTransform() {
		return nil
	}
	data := encoded.Bytes()
	digest := pdfFastHash128(data)
	p.session.rawMu.Lock()
	if cached, found := p.session.rawDigest[digest]; found {
		p.session.rawMu.Unlock()
		if cached == nil || cached.canAcquire() {
			return cached
		}
	} else {
		p.session.rawMu.Unlock()
	}
	rawInfo := probePDFRawPNG(p.ctx, data, false)
	if rawInfo == nil && p.session.compression.Mode != CompressionLossy && p.session.compression.ImageDPI() == 0 {
		rawInfo = probePDFRawRGBAPNG(p.ctx, data, false)
	}
	if rawInfo == nil || encoded.Bounds() != image.Rect(0, 0, rawInfo.Width, rawInfo.Height) {
		return nil
	}
	raw := &pdfRawImage{raw: rawInfo}
	raw.raw.Key = raw
	p.session.rawMu.Lock()
	if existing, found := p.session.rawDigest[digest]; found && (existing == nil || existing.canAcquire()) {
		p.session.rawMu.Unlock()
		return existing
	}
	p.session.rawDigest[digest] = raw
	p.session.rawMu.Unlock()
	return raw
}

// compositeUsesPagePattern 检查复合图元或其嵌套成员是否包含相对页面定位的底纹
// 入参: unit 复合图元定义, outer 外层已访问复合图元集合
// 返回: bool 是否包含页面相对底纹
func (r *Renderer) compositeUsesPagePattern(unit *CompositeGraphicUnit, outer map[*CompositeGraphicUnit]bool) bool {
	if unit == nil {
		return false
	}
	return r.objectsUsePagePattern(unit.objects(), outer, unit)
}

// objectsUsePagePattern 递归扫描对象序列是否包含RelativeTo="Page"的底纹画刷
// 入参: seq 对象迭代器, outer 外层已访问复合图元集合, current 当前复合图元
// 返回: bool 是否包含页面相对底纹
func (r *Renderer) objectsUsePagePattern(seq func(func(GraphicObject) bool), outer map[*CompositeGraphicUnit]bool, current *CompositeGraphicUnit) bool {
	seen := make(map[*CompositeGraphicUnit]bool, len(outer)+1)
	for k, v := range outer {
		seen[k] = v
	}
	if current != nil {
		seen[current] = true
	}
	colorUsesPagePattern := func(fc *FillColor) bool {
		return fc != nil && fc.Pattern != nil && fc.Pattern.RelativeTo == "Page"
	}
	dpUsesPagePattern := func(id string) bool {
		if id == "" {
			return false
		}
		dp := r.drawParamDefaults(id, nil)
		return dp != nil && (colorUsesPagePattern(dp.FillColor) || colorUsesPagePattern((*FillColor)(dp.StrokeColor)))
	}
	found := false
	var walk func(s func(func(GraphicObject) bool))
	walk = func(s func(func(GraphicObject) bool)) {
		for obj := range s {
			if found {
				return
			}
			switch obj.Type {
			case "PathObject":
				po := obj.PathObject
				if colorUsesPagePattern(po.FillColor) || colorUsesPagePattern((*FillColor)(po.StrokeColor)) || dpUsesPagePattern(po.DrawParam) {
					found = true
					return
				}
			case "TextObject":
				to := obj.TextObject
				if colorUsesPagePattern(to.FillColor) || colorUsesPagePattern((*FillColor)(to.StrokeColor)) || dpUsesPagePattern(to.DrawParam) {
					found = true
					return
				}
			case "CompositeObject":
				co := obj.CompositeObject
				if dpUsesPagePattern(co.DrawParam) {
					found = true
					return
				}
				if co.ResourceID != "" {
					if ref := r.compositeDefinition(co.ResourceID); ref != nil && !seen[ref] {
						seen[ref] = true
						walk(ref.objects())
						delete(seen, ref)
					}
				}
			}
		}
	}
	walk(seq)
	return found
}
