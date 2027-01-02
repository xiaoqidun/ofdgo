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
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"image"
	"io"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/gfxgo/svg"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	"github.com/xiaoqidun/ooxgo"
)

// 页面版面结构分类与XY-Cut区域节点类型常量
const (
	ooxPageKindProse ooxPageKind = iota
	ooxPageKindCover
	ooxPageKindCopyright
	ooxPageKindTOC
	ooxPageKindFullTable
	ooxPageKindComplex

	ooxRegionLeaf ooxRegionKind = iota
	ooxRegionVStack
	ooxRegionHStack
	ooxRegionCard

	ooxAtomText ooxAtomKind = iota
	ooxAtomTable
	ooxAtomImage
	ooxAtomCard
	ooxAtomShape
	ooxAtomMath
	ooxAtomChart

	ooxStreamPageThreshold = 24
)

// ooxMathAllowedFuncs 保存数学公式合法英文字母函数名只读查表
var ooxMathAllowedFuncs = map[string]bool{
	"sin": true, "cos": true, "tan": true, "cot": true, "sec": true, "csc": true,
	"arcsin": true, "arccos": true, "arctan": true, "sinh": true, "cosh": true, "tanh": true,
	"log": true, "ln": true, "exp": true, "lim": true, "max": true, "min": true,
	"sup": true, "inf": true, "det": true, "gcd": true, "lcm": true, "mod": true,
	"arg": true, "deg": true, "dim": true, "ker": true, "hom": true, "sqrt": true,
	"dx": true, "dy": true, "dz": true, "dt": true,
}

// ooxPageKind 描述单页文档的结构角色以指导智能分页与分节策略
type ooxPageKind uint8

// ooxRegionKind 标识递归XY-Cut版面树节点的容器或叶子类型
type ooxRegionKind uint8

// ooxAtomKind 标识参与XY-Cut区域划分的页面基本版面原子类型
type ooxAtomKind uint8

// ooxExportEmbeddedFont 保存待写入DOCX或PPTX的嵌入TTF/OTF字体原始字节与样式信息
type ooxExportEmbeddedFont struct {
	family string
	style  string
	data   []byte
}

// ooxLayoutCard 表示带独立背景色或边框且包覆文字与小图的色块卡片区域
type ooxLayoutCard struct {
	bounds      gfxgo.Rect
	fill        *ooxgo.ScenePaint
	stroke      *ooxgo.SceneStroke
	cornerRatio float64
	texts       []ooxExtractedText
	images      []ooxExtractedImage
	shapes      []ooxExtractedPath
	order       int
}

// ooxLayoutAtom 表示参与XY-Cut空间划分的单个页面元素包装
type ooxLayoutAtom struct {
	kind   ooxAtomKind
	bounds gfxgo.Rect
	order  int
	text   *ooxExtractedText
	table  *ooxExportTable
	image  *ooxExtractedImage
	card   *ooxLayoutCard
	shape  *ooxExtractedPath
	math   *ooxExtractedMath
	chart  *ooxExtractedChart
}

// ooxExtractedChart 保存从页面矢量簇识别出的原生可编辑结构化图表及外接包围盒
type ooxExtractedChart struct {
	bounds gfxgo.Rect
	chart  *ooxgo.Chart
	order  int
}

// ooxExtractedFootnote 保存从页底分隔线下方识别出的单条真实脚注编号与正文
type ooxExtractedFootnote struct {
	mark   string
	number int
	text   string
	bounds gfxgo.Rect
}

// ooxExtractedComment 保存从OFD或PDF页面提取的文本或高亮批注元数据与位置
type ooxExtractedComment struct {
	author  string
	date    string
	text    string
	bounds  gfxgo.Rect
	subtype string
}

// ooxExtractedMath 保存从页面矢量与文本集群识别出的原生OMML数学公式
type ooxExtractedMath struct {
	bounds  gfxgo.Rect
	expr    string
	formula *ooxgo.MathFormula
	rawXML  []byte
	display bool
	order   int
}

// ooxDocxBookmarkTarget 描述从OFD或PDF提取的待还原文档书签目标
type ooxDocxBookmarkTarget struct {
	name       string
	pageIdx    int
	topPt      float64
	headingKey string
}

// ooxListSpec 描述视觉行首解析出的结构化列表编号特征
type ooxListSpec struct {
	label        string
	rest         string
	format       string
	textTpl      string
	start        int
	levelHint    int
	bullet       bool
	multiSegment bool
}

// ooxDocxListManager 维护DOCX导出期间多级嵌套列表定义与缩进层级状态
type ooxDocxListManager struct {
	register     func(ooxgo.WordListDef) (int, error)
	bulletID     int
	orderedID    int
	bulletDef    ooxgo.WordListDef
	orderedDef   ooxgo.WordListDef
	indentLevels []float64
	lastBullet   bool
	hasIndent    bool
}

// ooxDocxReservedPageTarget 记录流式目录条目预约的书签名与其原始一基印刷页码
type ooxDocxReservedPageTarget struct {
	name        string
	printedPage int
}

// ooxDocxBookmarkIndex 维护DOCX导出期间大纲标题、书签与可跳转TOC锚点的双向映射
type ooxDocxBookmarkIndex struct {
	usedNames           map[string]bool
	byHeading           map[string]string
	byHeadingOrder      []string
	byPage              map[int]string
	bookmarkPage        map[string]int
	pageTargets         map[int][]ooxDocxBookmarkTarget
	boundNames          map[string]bool
	fallbackBound       map[string]bool
	boundHeadingByKey   map[string]string
	boundHeadingOrder   []string
	boundHeadingByPage  map[int]string
	reservedHeadings    map[string]string
	reservedOrder       []string
	reservedPageTargets map[int][]string
	reservedPending     []ooxDocxReservedPageTarget
	reservedPrintedPage map[string]int
	tocPages            map[int]bool
	minBodyPage         int
	decimalStartPage    int
	printedRelative     bool
	hasCalibratedOffset bool
	calibratedOffset    int
	nextSeq             int
}

// ooxLayoutRegion 表示递归XY-Cut切分出的层次化页面版面区域树节点
type ooxLayoutRegion struct {
	kind     ooxRegionKind
	bounds   gfxgo.Rect
	atoms    []ooxLayoutAtom
	children []*ooxLayoutRegion
	card     *ooxLayoutCard
}

// ooxTableTailSnap 保存上一页末尾表格的轻量快照以支持流式单页O(1)跨页续表判定与多行表头去重
type ooxTableTailSnap struct {
	pageHeight       float64
	framePt          gfxgo.Rect
	colWidthsPt      []float64
	headerKeys       []string
	blockedTailLines int
}

// ooxPPTXStreamSession 封装大页数PPTX边提取边落盘的流式写出状态
type ooxPPTXStreamSession struct {
	sw     *ooxgo.PresentationStreamWriter
	slideW float64
	slideH float64
}

// ooxStreamHFFilter 基于前序采样页提取的页眉页脚模板与区域规则持续过滤后续全部流式页面
type ooxStreamHFFilter struct {
	sampleCount      int
	sampleLineCounts []int
	bodySize         float64
	hf               ooxDocxHFResult
	hasRunningHeader bool
	headerTextSet    map[string]bool
	footerTextSet    map[string]bool
	headerPatSet     map[string]bool
	footerPatSet     map[string]bool
	headerBandRatio  float64
	footerBandRatio  float64
}

// ooxXLSXStreamSession 封装大页数XLSX边提取边流式刷写状态并保留相邻续表合并与全量页眉页脚过滤能力
type ooxXLSXStreamSession struct {
	wb                *ooxgo.WorkbookStreamWriter
	styleCache        map[string]int
	hfFilter          *ooxStreamHFFilter
	prevTail          *ooxTableTailSnap
	activeSheet       *ooxgo.Sheet
	activeName        string
	activeRow         int
	activeAnchors     []ooxXLSXRowAnchor
	activeMinX        float64
	activeHeaderRow   int
	activeHeaderCount int
	activeMaxCols     int
	activeTableStart  int
	activeTableEnd    int
	activeTableCols   int
	writtenSheets     int
	usedSheetNames    map[string]bool
	pageOutlineTitle  map[int]string
	fixedSheetNames   map[int]string
}

// ooxClipPathRule 保存单层离屏矢量裁剪路径及其填充绕数规则
type ooxClipPathRule struct {
	path gfxgo.Path
	rule gfxgo.FillRule
}

// ooxDocxSink 抽象DOCX内存构建与WordStreamWriter流式写出统一接收目标
type ooxDocxSink interface {
	SetInitialSection(sec ooxgo.WordSection) error
	AddSection(sec ooxgo.WordSection) error
	SetCurrentSectionColumns(cols *ooxgo.WordColumns) error
	ApplyDocumentStyles(defaults *ooxgo.WordDocDefaults, styles []ooxgo.WordStyleDef) error
	EnableUpdateFieldsOnOpen()
	EmitBlock(blk ooxgo.WordBlock) error
	LastBlock() *ooxgo.WordBlock
	ReplaceLastBlock(blk ooxgo.WordBlock)
	RegisterList(def ooxgo.WordListDef) (int, error)
	AddComment(author, text string, target *ooxgo.WordParagraph) int
	AddFootnote(text string, target *ooxgo.WordParagraph) (int, error)
	BindBookmark(name string, target *ooxgo.WordParagraph)
	Flush() error
}

// ooxDocxMemSink 将DOCX块流直接写入内存中的*ooxgo.WordDocument
type ooxDocxMemSink struct {
	doc *ooxgo.WordDocument
}

// ooxDocxStreamSink 将DOCX块流通过单块滑窗缓存直连*ooxgo.WordStreamWriter实现O(1)常数内存写出
type ooxDocxStreamSink struct {
	sw             *ooxgo.WordStreamWriter
	curSec         ooxgo.WordSection
	hasSec         bool
	pending        *ooxgo.WordBlock
	nextListID     int
	boundBookmarks map[string]bool
}

// ooxColorLuminance 计算sRGB颜色的感知亮度值（0黑至1白）
// 入参: c 颜色值
// 返回: float64 感知亮度
func ooxColorLuminance(c gfxgo.Color) float64 {
	return 0.2126*float64(c.R) + 0.7152*float64(c.G) + 0.0722*float64(c.B)
}

// ooxRasterDPIForCompression 结合压缩模式与回退DPI计算Office导出局部光栅化分辨率
// 入参: comp 压缩选项, fallbackDPI 调用方指定的回退DPI
// 返回: float64 有效光栅化DPI
func ooxRasterDPIForCompression(comp CompressionOptions, fallbackDPI float64) float64 {
	dpi := ooxSVGFallbackDPI
	if finite(fallbackDPI) && fallbackDPI > 0 {
		dpi = min(max(fallbackDPI, 72.0), 300.0)
	}
	if comp.Mode == CompressionLossy {
		if maxDPI := comp.ImageDPI(); maxDPI > 0 && float64(maxDPI) < dpi {
			dpi = float64(maxDPI)
		}
	}
	return max(dpi, 72.0)
}

// ooxTargetPixelsForBounds 根据物理pt尺寸与目标DPI计算带防锯齿余量的最大像素边界
// 入参: boundsPt 页面显示尺寸pt, maxDPI 最大目标DPI
// 返回: int 目标最大宽度像素, int 目标最大高度像素
func ooxTargetPixelsForBounds(boundsPt gfxgo.Rect, maxDPI int) (int, int) {
	if maxDPI <= 0 || boundsPt.Width() <= 0 || boundsPt.Height() <= 0 {
		return 0, 0
	}
	tw := int(math.Ceil(boundsPt.Width() / 72.0 * float64(maxDPI) * 1.05))
	th := int(math.Ceil(boundsPt.Height() / 72.0 * float64(maxDPI) * 1.05))
	if tw < 16 {
		tw = 16
	}
	if th < 16 {
		th = 16
	}
	return tw, th
}

// ooxResizeImageToFit 将超出目标像素上限的图像按等比高质量降采样
// 入参: ctx 取消上下文, src 源图像, maxW 目标最大宽像素, maxH 目标最大高像素
// 返回: image.Image 缩放后或原始图像, bool 是否执行了降采样
func ooxResizeImageToFit(ctx context.Context, src image.Image, maxW, maxH int) (image.Image, bool) {
	if src == nil || maxW <= 0 || maxH <= 0 {
		return src, false
	}
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= 0 || sh <= 0 || (sw <= maxW && sh <= maxH) {
		return src, false
	}
	scale := min(float64(maxW)/float64(sw), float64(maxH)/float64(sh))
	if scale >= 0.98 {
		return src, false
	}
	dw := max(1, int(math.Round(float64(sw)*scale)))
	dh := max(1, int(math.Round(float64(sh)*scale)))
	if dw >= sw && dh >= sh {
		return src, false
	}
	resized, err := gfxgo.ResizeImageContext(ctx, src, dw, dh, gfxgo.FilterAuto)
	if err != nil || resized == nil {
		return src, false
	}
	return resized, true
}

// ooxEncodeExportImage 按压缩模式与显示尺寸对导出图像执行降采样、JPEG/PNG择小与高压缩编码
// 入参: ctx 取消上下文, img 已解码图像（直通时可为nil）, rawBytes 可直接复用的原始标准sRGB字节, rawFmt 原始格式名, boundsPt 显示物理框pt, comp 压缩选项, preferJPEG 原图是否属于摄影或JPEG流
// 返回: []byte 最终图像字节, string 最终格式名("jpeg"/"png"), bool 是否编码成功
func ooxEncodeExportImage(ctx context.Context, img image.Image, rawBytes []byte, rawFmt string, boundsPt gfxgo.Rect, comp CompressionOptions, preferJPEG bool) ([]byte, string, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil, "", false
	}
	pngLevel := comp.pngLevel()
	workers := gfxImageWorkers(ctx)
	encodePNG := func(pix image.Image, opaque bool) ([]byte, bool) {
		buf := acquirePDFEncodeBuf()
		defer releasePDFEncodeBuf(buf)
		if err := gfxgo.EncodePNGContext(ctx, buf, pix, gfxgo.PNGEncodeOptions{
			CompressionLevel: pngLevel,
			Workers:          workers,
			Encoder:          getCompressionPNGEncoder(),
			KnownOpaque:      opaque,
		}); err != nil {
			return nil, false
		}
		return bytes.Clone(buf.Bytes()), true
	}
	encodeJPEG := func(pix image.Image, quality int) ([]byte, bool) {
		buf := acquirePDFEncodeBuf()
		defer releasePDFEncodeBuf(buf)
		if err := gfxgo.EncodeJPEGContext(ctx, buf, pix, gfxgo.JPEGEncodeOptions{
			Quality:        quality,
			Workers:        workers,
			OptimizeCoding: true,
		}); err != nil {
			return nil, false
		}
		return bytes.Clone(buf.Bytes()), true
	}
	if len(rawBytes) > 0 && (rawFmt == "jpeg" || rawFmt == "png") {
		if comp.Mode == CompressionUnchanged {
			return rawBytes, rawFmt, true
		}
		if comp.Mode == CompressionLossless {
			if rawFmt == "jpeg" {
				return rawBytes, "jpeg", true
			}
			if img == nil {
				if decoded, _, err := baseimage.DecodeContext(ctx, rawBytes); err == nil && decoded != nil {
					img = decoded
				}
			}
			if img == nil {
				return rawBytes, rawFmt, true
			}
			if cand, ok := encodePNG(img, imageIsOpaque(img)); ok && len(cand) < len(rawBytes) {
				return cand, "png", true
			}
			return rawBytes, rawFmt, true
		}
	}
	if img == nil && len(rawBytes) > 0 {
		if decoded, _, err := baseimage.DecodeContext(ctx, rawBytes); err == nil && decoded != nil {
			img = decoded
		}
	}
	if img == nil {
		if len(rawBytes) > 0 && (rawFmt == "jpeg" || rawFmt == "png") {
			return rawBytes, rawFmt, true
		}
		return nil, "", false
	}
	resized := false
	if comp.Mode == CompressionLossy {
		if maxDPI := comp.ImageDPI(); maxDPI > 0 {
			tw, th := ooxTargetPixelsForBounds(boundsPt, maxDPI)
			if tw > 0 && th > 0 {
				img, resized = ooxResizeImageToFit(ctx, img, tw, th)
			}
		}
	}
	opaque := imageIsOpaque(img)
	sz := img.Bounds().Size()
	pixels := sz.X * sz.Y
	if comp.Mode == CompressionLossy && opaque {
		jpgBytes, okJ := encodeJPEG(img, comp.ImageQuality())
		if !resized && len(rawBytes) > 0 && rawFmt == "jpeg" && (!okJ || len(rawBytes) <= len(jpgBytes)) {
			jpgBytes, okJ = rawBytes, true
		}
		if okJ {
			rawRGB := int64(pixels) * 3
			if (preferJPEG && pixels > 65536 && !pdfImageMostlyFlat(img)) || (pixels > 160000 && int64(len(jpgBytes))*5 <= rawRGB*2) {
				return jpgBytes, "jpeg", true
			}
			if pngBytes, okP := encodePNG(img, true); okP && len(pngBytes) < len(jpgBytes) {
				if !resized && len(rawBytes) > 0 && rawFmt == "png" && len(rawBytes) < len(pngBytes) {
					return rawBytes, "png", true
				}
				return pngBytes, "png", true
			}
			return jpgBytes, "jpeg", true
		}
	}
	if comp.Mode == CompressionUnchanged && preferJPEG && opaque && pixels >= 4096 {
		if jpgBytes, okJ := encodeJPEG(img, 90); okJ {
			rawRGB := int64(pixels) * 3
			if (pixels > 65536 && !pdfImageMostlyFlat(img)) || (pixels > 160000 && int64(len(jpgBytes))*5 <= rawRGB*2) {
				return jpgBytes, "jpeg", true
			}
			if pngBytes, okP := encodePNG(img, true); okP && len(pngBytes) < len(jpgBytes) {
				return pngBytes, "png", true
			}
			return jpgBytes, "jpeg", true
		}
	}
	if pngBytes, okP := encodePNG(img, opaque); okP {
		if !resized && len(rawBytes) > 0 && (rawFmt == "png" || rawFmt == "jpeg") && len(rawBytes) < len(pngBytes) {
			return rawBytes, rawFmt, true
		}
		return pngBytes, "png", true
	}
	if len(rawBytes) > 0 && (rawFmt == "png" || rawFmt == "jpeg") {
		return rawBytes, rawFmt, true
	}
	return nil, "", false
}

// ooxApplyClipMaskToTransformedImage 使用仿射变换与矢量裁剪路径离屏预裁剪图像并按等比缩放编码
// 入参: ctx 取消上下文, src 源图像, unitToPagePt 单位图像空间[0,1]x[0,1]到页面pt空间的仿射变换, clipPathPt 页面坐标系裁剪路径pt（可为空）, clipRule 裁剪填充规则, limitRect 可选可见区域限制框pt, comp 压缩选项
// 返回: []byte 裁剪后编码图像字节, string 最终格式名("png"/"jpeg"), gfxgo.Rect 裁剪后页面可见边界pt, bool 是否成功裁剪
func ooxApplyClipMaskToTransformedImage(ctx context.Context, src image.Image, unitToPagePt gfxgo.Matrix, clipPathPt gfxgo.Path, clipRule gfxgo.FillRule, limitRect gfxgo.Rect, comp CompressionOptions) ([]byte, string, gfxgo.Rect, bool) {
	if src == nil || unitToPagePt.IsZero() {
		return nil, "", gfxgo.Rect{}, false
	}
	imgWorld := gfxgo.RectXYWH(0, 0, 1, 1).Transform(unitToPagePt)
	if imgWorld.Empty() {
		return nil, "", gfxgo.Rect{}, false
	}
	vis := imgWorld
	if !clipPathPt.Empty() {
		vis = vis.Intersect(clipPathPt.Bounds())
	}
	if !limitRect.Empty() {
		vis = vis.Intersect(limitRect)
	}
	if vis.Empty() || vis.Width() < 1.0 || vis.Height() < 1.0 {
		return nil, "", gfxgo.Rect{}, false
	}
	dpi := ooxRasterDPIForCompression(comp, 150.0)
	srcSz := src.Bounds().Size()
	if srcSz.X <= 0 || srcSz.Y <= 0 {
		return nil, "", gfxgo.Rect{}, false
	}
	p := unitToPagePt.AffineParams()
	imgW := max(math.Hypot(p[0], p[1]), 1.0)
	imgH := max(math.Hypot(p[2], p[3]), 1.0)
	natDPI := max(float64(srcSz.X)*72.0/imgW, float64(srcSz.Y)*72.0/imgH)
	if natDPI < dpi {
		dpi = max(natDPI, 72.0)
	}
	rawW := vis.Width() * dpi / 72.0
	rawH := vis.Height() * dpi / 72.0
	const maxClipDim = 2400.0
	if maxSide := max(rawW, rawH); maxSide > maxClipDim {
		s := maxClipDim / maxSide
		rawW *= s
		rawH *= s
	}
	pxW := max(1, int(math.Round(rawW)))
	pxH := max(1, int(math.Round(rawH)))
	if ctx == nil {
		ctx = context.Background()
	}
	surf, sErr := gfxgo.SurfaceFromImageContext(ctx, src, gfxgo.SRGB())
	if sErr != nil || surf == nil {
		return nil, "", gfxgo.Rect{}, false
	}
	rec := acquireOOXGfxRecorder()
	defer releaseOOXGfxRecorder(rec)
	if !clipPathPt.Empty() {
		rec.PushClip(clipPathPt, clipRule)
	}
	rec.Save()
	rec.Concat(unitToPagePt)
	rec.DrawImage(surf, gfxgo.RectXYWH(0, 0, 1, 1), gfxgo.FilterAuto, 1.0)
	rec.Restore()
	if !clipPathPt.Empty() {
		rec.PopClip()
	}
	scene := rec.Finish()
	rgba, err := gfxgo.RenderImage(ctx, scene, pxW, pxH, gfxgo.RenderOptions{
		Transform: gfxgo.Scale(float64(pxW)/vis.Width(), float64(pxH)/vis.Height()).Mul(gfxgo.Translate(-vis.Min.X, -vis.Min.Y)),
	})
	if err != nil || rgba == nil {
		return nil, "", gfxgo.Rect{}, false
	}
	data, format, ok := ooxEncodeExportImage(ctx, rgba, nil, "", vis, comp, true)
	if !ok || len(data) == 0 {
		return nil, "", gfxgo.Rect{}, false
	}
	return data, format, vis, true
}

// ooxApplyClipMasksToTransformedImage 对带旋转或翻转的图像依次叠加完整矢量裁剪链并离屏合成导出
// 入参: ctx 取消上下文, src 源图像, unitToPagePt 单位正方形到页面pt矩阵, clips 完整裁剪路径链, limitRect 矩形交集边界, comp 压缩选项
// 返回: []byte 裁剪后图像字节, string 图像格式, gfxgo.Rect 最终裁剪可见边界pt, bool 是否合成成功
func ooxApplyClipMasksToTransformedImage(ctx context.Context, src image.Image, unitToPagePt gfxgo.Matrix, clips []ooxClipPathRule, limitRect gfxgo.Rect, comp CompressionOptions) ([]byte, string, gfxgo.Rect, bool) {
	if src == nil || unitToPagePt.IsZero() {
		return nil, "", gfxgo.Rect{}, false
	}
	imgWorld := gfxgo.RectXYWH(0, 0, 1, 1).Transform(unitToPagePt)
	if imgWorld.Empty() {
		return nil, "", gfxgo.Rect{}, false
	}
	vis := imgWorld
	for _, cl := range clips {
		if !cl.path.Empty() {
			vis = vis.Intersect(cl.path.Bounds())
		}
	}
	if !limitRect.Empty() {
		vis = vis.Intersect(limitRect)
	}
	if vis.Empty() || vis.Width() < 1.0 || vis.Height() < 1.0 {
		return nil, "", gfxgo.Rect{}, false
	}
	dpi := ooxRasterDPIForCompression(comp, 150.0)
	srcSz := src.Bounds().Size()
	if srcSz.X <= 0 || srcSz.Y <= 0 {
		return nil, "", gfxgo.Rect{}, false
	}
	p := unitToPagePt.AffineParams()
	imgW := max(math.Hypot(p[0], p[1]), 1.0)
	imgH := max(math.Hypot(p[2], p[3]), 1.0)
	natDPI := max(float64(srcSz.X)*72.0/imgW, float64(srcSz.Y)*72.0/imgH)
	if natDPI < dpi {
		dpi = max(natDPI, 72.0)
	}
	rawW := vis.Width() * dpi / 72.0
	rawH := vis.Height() * dpi / 72.0
	const maxClipDim = 2400.0
	if maxSide := max(rawW, rawH); maxSide > maxClipDim {
		s := maxClipDim / maxSide
		rawW *= s
		rawH *= s
	}
	pxW := max(1, int(math.Round(rawW)))
	pxH := max(1, int(math.Round(rawH)))
	if ctx == nil {
		ctx = context.Background()
	}
	surf, sErr := gfxgo.SurfaceFromImageContext(ctx, src, gfxgo.SRGB())
	if sErr != nil || surf == nil {
		return nil, "", gfxgo.Rect{}, false
	}
	rec := acquireOOXGfxRecorder()
	defer releaseOOXGfxRecorder(rec)
	pushed := 0
	for _, cl := range clips {
		if !cl.path.Empty() {
			rec.PushClip(cl.path, cl.rule)
			pushed++
		}
	}
	if !limitRect.Empty() {
		var rpb gfxgo.PathBuilder
		rpb.AddRect(limitRect)
		rec.PushClip(rpb.Build(), gfxgo.FillNonZero)
		pushed++
	}
	rec.Save()
	rec.Concat(unitToPagePt)
	rec.DrawImage(surf, gfxgo.RectXYWH(0, 0, 1, 1), gfxgo.FilterAuto, 1.0)
	rec.Restore()
	for range pushed {
		rec.PopClip()
	}
	scene := rec.Finish()
	rgba, err := gfxgo.RenderImage(ctx, scene, pxW, pxH, gfxgo.RenderOptions{
		Transform: gfxgo.Scale(float64(pxW)/vis.Width(), float64(pxH)/vis.Height()).Mul(gfxgo.Translate(-vis.Min.X, -vis.Min.Y)),
	})
	if err != nil || rgba == nil {
		return nil, "", gfxgo.Rect{}, false
	}
	data, format, ok := ooxEncodeExportImage(ctx, rgba, nil, "", vis, comp, true)
	if !ok || len(data) == 0 {
		return nil, "", gfxgo.Rect{}, false
	}
	return data, format, vis, true
}

// ooxApplyClipMaskToImage 使用矢量裁剪路径在目标像素分辨率下离屏预裁剪图像并按压缩档位编码
// 入参: ctx 取消上下文, src 源图像, imgBoundsPt 图像在页面中的位置框pt, clipPathPt 页面坐标系裁剪路径pt, clipRule 裁剪填充规则, limitRect 可选可见区域限制框pt, comp 压缩选项
// 返回: []byte 裁剪后编码图像字节, string 最终格式名("png"/"jpeg"), gfxgo.Rect 裁剪后页面可见边界pt, bool 是否成功裁剪
func ooxApplyClipMaskToImage(ctx context.Context, src image.Image, imgBoundsPt gfxgo.Rect, clipPathPt gfxgo.Path, clipRule gfxgo.FillRule, limitRect gfxgo.Rect, comp CompressionOptions) ([]byte, string, gfxgo.Rect, bool) {
	if src == nil || imgBoundsPt.Empty() || clipPathPt.Empty() {
		return nil, "", gfxgo.Rect{}, false
	}
	unitToPagePt := gfxgo.Translate(imgBoundsPt.Min.X, imgBoundsPt.Min.Y).Mul(gfxgo.Scale(imgBoundsPt.Width(), imgBoundsPt.Height()))
	return ooxApplyClipMaskToTransformedImage(ctx, src, unitToPagePt, clipPathPt, clipRule, limitRect, comp)
}

// ooxIsEastAsiaFontFamily 判断规范化字族名是否属于东亚中文字族
// 入参: fam 字族名
// 返回: bool 是否为东亚字族
func ooxIsEastAsiaFontFamily(fam string) bool {
	if fam == "" {
		return false
	}
	for _, r := range fam {
		if ooxIsCJKRune(r) {
			return true
		}
	}
	low := strings.ToLower(fam)
	for _, kw := range []string{"yahei", "simsun", "simhei", "kaiti", "fangsong", "dengxian", "pingfang", "source han", "noto sans cjk", "noto serif cjk", "stsong", "stheiti", "stkaiti", "stfangsong", "hiragino", "fz", "hy"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

// ooxSplitRunFonts 将单一字族名分离为西文Ascii/HAnsi字族与东亚EastAsia字族
// 入参: family 规范化字族名
// 返回: string 西文字族名, string 东亚字族名
func ooxSplitRunFonts(family string) (string, string) {
	if family == "" {
		return "Calibri", "Microsoft YaHei"
	}
	if ooxIsEastAsiaFontFamily(family) {
		switch ooxFontCategory(family) {
		case "sans":
			return "Arial", family
		case "mono":
			return "Courier New", family
		default:
			return "Times New Roman", family
		}
	}
	switch ooxFontCategory(family) {
	case "sans":
		return family, "Microsoft YaHei"
	case "mono":
		return family, "宋体"
	default:
		return family, "宋体"
	}
}

// ooxApplyWordRunFonts 为WordRun设置分离的Ascii、HAnsi与EastAsia字族属性
// 入参: run 目标WordRun指针, family 主字族名, explicitAscii 可选显式西文字族, explicitEA 可选显式东亚字族
func ooxApplyWordRunFonts(run *ooxgo.WordRun, family, explicitAscii, explicitEA string) {
	if run == nil {
		return
	}
	asciiF, eaF := ooxSplitRunFonts(family)
	if explicitAscii != "" {
		asciiF = explicitAscii
	}
	if explicitEA != "" {
		eaF = explicitEA
	}
	run.FontFamily = asciiF
	run.FontASCII = asciiF
	run.FontHighANSI = asciiF
	run.FontEastAsia = eaF
}

// ooxApplySlideRunFonts 为SlideRun设置分离的西文与东亚字族属性
// 入参: run 目标SlideRun指针, family 主字族名, explicitAscii 可选显式西文字族, explicitEA 可选显式东亚字族
func ooxApplySlideRunFonts(run *ooxgo.SlideRun, family, explicitAscii, explicitEA string) {
	if run == nil {
		return
	}
	asciiF, eaF := ooxSplitRunFonts(family)
	if explicitAscii != "" {
		asciiF = explicitAscii
	}
	if explicitEA != "" {
		eaF = explicitEA
	}
	run.FontFamily = asciiF
	run.FontEastAsia = eaF
}

// ooxFindShadowTextDrops 按规范化文本分组与空间网格裁剪识别微偏移重叠的底层阴影复制文字索引
// 入参: items 页面提取文本切片
// 返回: []bool 各下标是否应剔除, int 剔除总数
func ooxFindShadowTextDrops(items []ooxExtractedText) ([]bool, int) {
	if len(items) < 2 {
		return nil, 0
	}
	firstByTrim := make(map[string]int, len(items))
	var dupGroups [][]int
	for i := range items {
		tr := strings.TrimSpace(items[i].text)
		if tr == "" {
			continue
		}
		if prev, ok := firstByTrim[tr]; !ok {
			firstByTrim[tr] = i
		} else if prev >= 0 {
			gid := len(dupGroups)
			dupGroups = append(dupGroups, []int{prev, i})
			firstByTrim[tr] = -(gid + 1)
		} else {
			gid := -prev - 1
			dupGroups[gid] = append(dupGroups[gid], i)
		}
	}
	if len(dupGroups) == 0 {
		return nil, 0
	}
	dropped := make([]bool, len(items))
	dropCount := 0
	const gridSize = 8.0
	checkPair := func(idxA, idxB int, maxShift float64) bool {
		a := items[idxA]
		b := items[idxB]
		if math.Abs(a.fontSize-b.fontSize) > max(a.fontSize*0.15, 1.2) || math.Abs(a.rotation-b.rotation) > 2.0 {
			return false
		}
		dx := math.Abs(a.bounds.Min.X - b.bounds.Min.X)
		dy := math.Abs(a.bounds.Min.Y - b.bounds.Min.Y)
		if dx > maxShift || dy > maxShift {
			return false
		}
		keepB := b.order > a.order
		if b.order == a.order {
			keepB = ooxColorLuminance(b.color) > ooxColorLuminance(a.color)
		}
		if keepB {
			dropped[idxA] = true
			dropCount++
			return true
		}
		dropped[idxB] = true
		dropCount++
		return false
	}
	var cands []int
	for _, grp := range dupGroups {
		slices.SortFunc(grp, func(i, j int) int {
			yi, yj := items[i].bounds.Min.Y, items[j].bounds.Min.Y
			if yi != yj {
				return cmp.Compare(yi, yj)
			}
			return cmp.Compare(items[i].bounds.Min.X, items[j].bounds.Min.X)
		})
		useGrid := false
		if len(grp) > 64 {
			winEnd := 0
			for i := 0; i < len(grp); i++ {
				yLim := items[grp[i]].bounds.Min.Y + gridSize
				for winEnd < len(grp) && items[grp[winEnd]].bounds.Min.Y <= yLim {
					winEnd++
				}
				if winEnd-i > 48 {
					useGrid = true
					break
				}
			}
		}
		if !useGrid {
			for i := 0; i < len(grp); i++ {
				idxA := grp[i]
				if dropped[idxA] {
					continue
				}
				a := items[idxA]
				maxShift := max(3.5, min(a.fontSize*0.28, 8.0))
				for j := i + 1; j < len(grp); j++ {
					idxB := grp[j]
					if items[idxB].bounds.Min.Y-a.bounds.Min.Y > maxShift {
						break
					}
					if dropped[idxB] {
						continue
					}
					if checkPair(idxA, idxB, maxShift) {
						break
					}
				}
			}
			continue
		}
		type gridCell struct {
			gx int
			gy int
		}
		buckets := make(map[gridCell][]int, len(grp))
		for pos, idx := range grp {
			b := items[idx].bounds
			cell := gridCell{gx: int(math.Floor(b.Min.X / gridSize)), gy: int(math.Floor(b.Min.Y / gridSize))}
			buckets[cell] = append(buckets[cell], pos)
		}
		for pos, idxA := range grp {
			if dropped[idxA] {
				continue
			}
			a := items[idxA]
			maxShift := max(3.5, min(a.fontSize*0.28, 8.0))
			gx := int(math.Floor(a.bounds.Min.X / gridSize))
			gy := int(math.Floor(a.bounds.Min.Y / gridSize))
			cands = cands[:0]
			for dyCell := 0; dyCell <= 1; dyCell++ {
				for dxCell := -1; dxCell <= 1; dxCell++ {
					list := buckets[gridCell{gx: gx + dxCell, gy: gy + dyCell}]
					for _, cp := range list {
						if cp > pos && !dropped[grp[cp]] {
							cands = append(cands, cp)
						}
					}
				}
			}
			if len(cands) > 1 {
				slices.Sort(cands)
			}
			for _, cp := range cands {
				idxB := grp[cp]
				if dropped[idxB] {
					continue
				}
				if checkPair(idxA, idxB, maxShift) {
					break
				}
			}
		}
	}
	return dropped, dropCount
}

// ooxDeduplicateShadowTexts 剔除微偏移重叠的底层阴影复制文字，防止双层阴影字交错拼成HHOOWW乱码
// 入参: items 页面提取文本切片
// 返回: []ooxExtractedText 去重后的文本切片
func ooxDeduplicateShadowTexts(items []ooxExtractedText) []ooxExtractedText {
	dropped, dropCount := ooxFindShadowTextDrops(items)
	if dropCount == 0 {
		return items
	}
	out := make([]ooxExtractedText, 0, len(items)-dropCount)
	for i, it := range items {
		if !dropped[i] {
			out = append(out, it)
		}
	}
	return out
}

// ooxDeduplicateShadowTextsInPlace 原地剔除微偏移重叠的底层阴影复制文字，零额外大结构体切片分配
// 入参: items 调用方独占的页面提取文本切片
// 返回: []ooxExtractedText 原地压缩后的文本切片
func ooxDeduplicateShadowTextsInPlace(items []ooxExtractedText) []ooxExtractedText {
	dropped, dropCount := ooxFindShadowTextDrops(items)
	if dropCount == 0 {
		return items
	}
	out := items[:0]
	for i := range items {
		if !dropped[i] {
			out = append(out, items[i])
		}
	}
	clear(items[len(out):])
	return out
}

// ooxDetectDarkPageBackground 检测页面是否存在覆盖整页的深色填充背景且伴随浅色反白正文
// 入参: ep 页面提取结果
// 返回: *gfxgo.Color 整页深色底色指针，无则返回nil
func ooxDetectDarkPageBackground(ep *ooxExtractedPage) *gfxgo.Color {
	if ep == nil || ep.width <= 0 || ep.height <= 0 {
		return nil
	}
	var bgColor *gfxgo.Color
	for _, p := range ep.paths {
		if p.fill == nil || p.fill.Kind != ooxgo.ScenePaintSolid || p.fill.Color.A < 0.85 {
			continue
		}
		if p.bounds.Width() >= ep.width*0.88 && p.bounds.Height() >= ep.height*0.88 {
			if ooxColorLuminance(p.fill.Color) < 0.45 {
				c := p.fill.Color
				bgColor = &c
			}
		}
	}
	if bgColor == nil {
		return nil
	}
	lightChars, totalChars := 0, 0
	for _, tx := range ep.texts {
		n := utf8.RuneCountInString(strings.TrimSpace(tx.text))
		if n <= 0 {
			continue
		}
		totalChars += n
		if ooxColorLuminance(tx.color) >= 0.72 {
			lightChars += n
		}
	}
	if totalChars > 0 && lightChars*4 >= totalChars {
		return bgColor
	}
	return nil
}

// ooxDetectCardRegions 从非表格矩形色块或带框容器中识别独立信息卡片并吸收其内部文字与小图
// 入参: ep 页面提取结果, bodyTexts 页面正文文本, shapes 候选矢量形状, images 页面图像
// 返回: []ooxLayoutCard 识别出的独立卡片列表, []ooxExtractedText 剩余文本, []ooxExtractedPath 剩余形状, []ooxExtractedImage 剩余图像
func ooxDetectCardRegions(ep *ooxExtractedPage, bodyTexts []ooxExtractedText, shapes []ooxExtractedPath, images []ooxExtractedImage) ([]ooxLayoutCard, []ooxExtractedText, []ooxExtractedPath, []ooxExtractedImage) {
	if ep == nil || len(shapes) == 0 || len(bodyTexts) == 0 {
		return nil, bodyTexts, shapes, images
	}
	pw, ph := ep.width, ep.height
	type tableYEntry struct {
		idx        int
		minY       float64
		maxY       float64
		prefixMaxY float64
		area       float64
	}
	var tableY []tableYEntry
	if len(ep.tables) > 0 {
		tableY = make([]tableYEntry, len(ep.tables))
		for ti, et := range ep.tables {
			tableY[ti] = tableYEntry{
				idx:  ti,
				minY: et.framePt.Min.Y,
				maxY: et.framePt.Max.Y,
				area: et.framePt.Width() * et.framePt.Height(),
			}
		}
		slices.SortFunc(tableY, func(a, b tableYEntry) int {
			if a.minY != b.minY {
				return cmp.Compare(a.minY, b.minY)
			}
			return cmp.Compare(a.idx, b.idx)
		})
		curMax := math.Inf(-1)
		for i := range tableY {
			if tableY[i].maxY > curMax {
				curMax = tableY[i].maxY
			}
			tableY[i].prefixMaxY = curMax
		}
	}
	type cardCand struct {
		shapeIdx int
		area     float64
	}
	var cands []cardCand
	for si, sp := range shapes {
		if sp.isLine || math.Abs(sp.rotation) > 2.0 {
			continue
		}
		if sp.preset != "rect" && sp.preset != "roundRect" {
			continue
		}
		bw, bh := sp.bounds.Width(), sp.bounds.Height()
		if bw < 36.0 || bh < 16.0 {
			continue
		}
		if bw >= pw*0.92 && bh >= ph*0.88 {
			continue
		}
		hasVisibleFill := sp.fill != nil && (sp.fill.Kind != ooxgo.ScenePaintSolid || (sp.fill.Color.A > 0.08 && !(sp.fill.Color.R > 0.98 && sp.fill.Color.G > 0.98 && sp.fill.Color.B > 0.98)))
		hasVisibleStroke := sp.stroke != nil && sp.stroke.Width >= 0.35
		if !hasVisibleFill && !hasVisibleStroke {
			continue
		}
		overlapsTable := false
		if len(tableY) > 0 {
			spArea := bw * bh
			lo := sort.Search(len(tableY), func(i int) bool { return tableY[i].prefixMaxY >= sp.bounds.Min.Y })
			for i := lo; i < len(tableY); i++ {
				if tableY[i].minY > sp.bounds.Max.Y {
					break
				}
				if tableY[i].maxY < sp.bounds.Min.Y {
					continue
				}
				et := ep.tables[tableY[i].idx]
				inter := sp.bounds.Intersect(et.framePt)
				if !inter.Empty() && inter.Width()*inter.Height() >= min(spArea, tableY[i].area)*0.35 {
					overlapsTable = true
					break
				}
			}
		}
		if overlapsTable {
			continue
		}
		cands = append(cands, cardCand{shapeIdx: si, area: bw * bh})
	}
	if len(cands) == 0 {
		return nil, bodyTexts, shapes, images
	}
	slices.SortFunc(cands, func(a, b cardCand) int {
		if a.area != b.area {
			return cmp.Compare(b.area, a.area)
		}
		return cmp.Compare(shapes[a.shapeIdx].order, shapes[b.shapeIdx].order)
	})
	type yIndexEntry struct {
		idx int
		y   float64
	}
	textCY := make([]yIndexEntry, len(bodyTexts))
	for ti, tx := range bodyTexts {
		textCY[ti] = yIndexEntry{idx: ti, y: tx.bounds.Center().Y}
	}
	slices.SortFunc(textCY, func(a, b yIndexEntry) int {
		if a.y != b.y {
			return cmp.Compare(a.y, b.y)
		}
		return cmp.Compare(a.idx, b.idx)
	})
	shapeMinY := make([]yIndexEntry, len(shapes))
	for sj, sp := range shapes {
		shapeMinY[sj] = yIndexEntry{idx: sj, y: sp.bounds.Min.Y}
	}
	slices.SortFunc(shapeMinY, func(a, b yIndexEntry) int {
		if a.y != b.y {
			return cmp.Compare(a.y, b.y)
		}
		return cmp.Compare(a.idx, b.idx)
	})
	var imgMinY []yIndexEntry
	if len(images) > 0 {
		imgMinY = make([]yIndexEntry, 0, len(images))
		for ii, im := range images {
			if im.isStamp {
				continue
			}
			imgMinY = append(imgMinY, yIndexEntry{idx: ii, y: im.bounds.Min.Y})
		}
		slices.SortFunc(imgMinY, func(a, b yIndexEntry) int {
			if a.y != b.y {
				return cmp.Compare(a.y, b.y)
			}
			return cmp.Compare(a.idx, b.idx)
		})
	}
	usedShape := make([]bool, len(shapes))
	usedText := make([]bool, len(bodyTexts))
	usedImage := make([]bool, len(images))
	var cards []ooxLayoutCard
	var inTextIdxs []int
	var inShapeIdxs []int
	var inImgIdxs []int
	for _, cc := range cands {
		si := cc.shapeIdx
		if usedShape[si] {
			continue
		}
		sp := shapes[si]
		expB := gfxgo.Rect{Min: gfxgo.Pt(sp.bounds.Min.X-3.0, sp.bounds.Min.Y-3.0), Max: gfxgo.Pt(sp.bounds.Max.X+3.0, sp.bounds.Max.Y+3.0)}
		inTextIdxs = inTextIdxs[:0]
		textChars := 0
		tLo := sort.Search(len(textCY), func(i int) bool { return textCY[i].y >= expB.Min.Y })
		for i := tLo; i < len(textCY); i++ {
			if textCY[i].y > expB.Max.Y {
				break
			}
			ti := textCY[i].idx
			if usedText[ti] {
				continue
			}
			tx := bodyTexts[ti]
			if ooxBoxCenterInRect(tx.bounds, expB) && tx.bounds.Min.X >= sp.bounds.Min.X-8.0 && tx.bounds.Max.X <= sp.bounds.Max.X+8.0 {
				inTextIdxs = append(inTextIdxs, ti)
				textChars += utf8.RuneCountInString(strings.TrimSpace(tx.text))
			}
		}
		if len(inTextIdxs) == 0 || textChars == 0 {
			continue
		}
		hasColorFill := sp.fill != nil && (sp.fill.Kind != ooxgo.ScenePaintSolid || !(sp.fill.Color.R > 0.96 && sp.fill.Color.G > 0.96 && sp.fill.Color.B > 0.96))
		if !hasColorFill && sp.bounds.Width() >= pw*0.78 && sp.bounds.Height() >= ph*0.65 {
			continue
		}
		slices.Sort(inTextIdxs)
		card := ooxLayoutCard{
			bounds:      sp.bounds,
			fill:        sp.fill,
			stroke:      sp.stroke,
			cornerRatio: sp.cornerRatio,
			order:       sp.order,
			texts:       make([]ooxExtractedText, 0, len(inTextIdxs)),
		}
		usedShape[si] = true
		for _, ti := range inTextIdxs {
			usedText[ti] = true
			card.texts = append(card.texts, bodyTexts[ti])
		}
		inShapeIdxs = inShapeIdxs[:0]
		sMinLimit := expB.Min.Y - 2.0
		sMaxLimit := expB.Max.Y + 2.0
		sLo := sort.Search(len(shapeMinY), func(i int) bool { return shapeMinY[i].y >= sMinLimit })
		for i := sLo; i < len(shapeMinY); i++ {
			if shapeMinY[i].y > sMaxLimit {
				break
			}
			sj := shapeMinY[i].idx
			if usedShape[sj] {
				continue
			}
			if ooxRectContainsRect(expB, shapes[sj].bounds, 2.0) {
				inShapeIdxs = append(inShapeIdxs, sj)
			}
		}
		if len(inShapeIdxs) > 0 {
			slices.Sort(inShapeIdxs)
			card.shapes = make([]ooxExtractedPath, 0, len(inShapeIdxs))
			for _, sj := range inShapeIdxs {
				usedShape[sj] = true
				card.shapes = append(card.shapes, shapes[sj])
			}
		}
		if len(imgMinY) > 0 {
			inImgIdxs = inImgIdxs[:0]
			iLo := sort.Search(len(imgMinY), func(i int) bool { return imgMinY[i].y >= sMinLimit })
			for i := iLo; i < len(imgMinY); i++ {
				if imgMinY[i].y > sMaxLimit {
					break
				}
				ii := imgMinY[i].idx
				if usedImage[ii] {
					continue
				}
				im := images[ii]
				if ooxRectContainsRect(expB, im.bounds, 2.0) && im.bounds.Width() <= sp.bounds.Width()+4.0 {
					inImgIdxs = append(inImgIdxs, ii)
				}
			}
			if len(inImgIdxs) > 0 {
				slices.Sort(inImgIdxs)
				card.images = make([]ooxExtractedImage, 0, len(inImgIdxs))
				for _, ii := range inImgIdxs {
					usedImage[ii] = true
					card.images = append(card.images, images[ii])
				}
			}
		}
		cards = append(cards, card)
	}
	if len(cards) == 0 {
		return nil, bodyTexts, shapes, images
	}
	sort.SliceStable(cards, func(i, j int) bool {
		if math.Abs(cards[i].bounds.Min.Y-cards[j].bounds.Min.Y) > 4.0 {
			return cards[i].bounds.Min.Y < cards[j].bounds.Min.Y
		}
		return cards[i].bounds.Min.X < cards[j].bounds.Min.X
	})
	remTexts := make([]ooxExtractedText, 0, len(bodyTexts))
	for i, tx := range bodyTexts {
		if !usedText[i] {
			remTexts = append(remTexts, tx)
		}
	}
	remShapes := make([]ooxExtractedPath, 0, len(shapes))
	for i, sp := range shapes {
		if !usedShape[i] {
			remShapes = append(remShapes, sp)
		}
	}
	remImages := make([]ooxExtractedImage, 0, len(images))
	for i, im := range images {
		if !usedImage[i] {
			remImages = append(remImages, im)
		}
	}
	return cards, remTexts, remShapes, remImages
}

// ooxUnionAtomBounds 计算一组版面原子的联合外接包围盒
// 入参: atoms 版面原子切片
// 返回: gfxgo.Rect 联合包围盒
func ooxUnionAtomBounds(atoms []ooxLayoutAtom) gfxgo.Rect {
	if len(atoms) == 0 {
		return gfxgo.Rect{}
	}
	u := atoms[0].bounds
	for _, a := range atoms[1:] {
		u = u.Union(a.bounds)
	}
	return u
}

// ooxRegionHasNonTextAtom 判断版面原子集合中是否包含图片、卡片、表格或图表
// 入参: atoms 版面原子切片
// 返回: bool 是否含非文本块
func ooxRegionHasNonTextAtom(atoms []ooxLayoutAtom) bool {
	for _, a := range atoms {
		if a.kind == ooxAtomImage || a.kind == ooxAtomCard || a.kind == ooxAtomTable || a.kind == ooxAtomChart {
			return true
		}
	}
	return false
}

// ooxRegionTextLineCount 快速统计一组原子中的文本视觉行数，避免递归重复触发阴影去重
// 入参: atoms 版面原子切片
// 返回: int 视觉行数
func ooxRegionTextLineCount(atoms []ooxLayoutAtom) int {
	type lineSpan struct {
		minY     float64
		maxY     float64
		fontSize float64
		rotation float64
	}
	spans := make([]lineSpan, 0, len(atoms))
	for _, a := range atoms {
		if a.kind == ooxAtomText && a.text != nil && strings.TrimSpace(a.text.text) != "" {
			spans = append(spans, lineSpan{
				minY:     a.text.bounds.Min.Y,
				maxY:     a.text.bounds.Max.Y,
				fontSize: a.text.fontSize,
				rotation: a.text.rotation,
			})
		}
	}
	if len(spans) <= 1 {
		return len(spans)
	}
	sort.Slice(spans, func(i, j int) bool {
		return (spans[i].minY + spans[i].maxY) < (spans[j].minY + spans[j].maxY)
	})
	count := 1
	curMinY, curMaxY := spans[0].minY, spans[0].maxY
	curFS, curRot := spans[0].fontSize, spans[0].rotation
	for i := 1; i < len(spans); i++ {
		sp := spans[i]
		cy := 0.5 * (sp.minY + sp.maxY)
		curCY := 0.5 * (curMinY + curMaxY)
		tol := max(min(curFS, sp.fontSize)*0.55, 4.0)
		if math.Abs(cy-curCY) <= tol && math.Abs(sp.rotation-curRot) <= 2.0 {
			if sp.minY < curMinY {
				curMinY = sp.minY
			}
			if sp.maxY > curMaxY {
				curMaxY = sp.maxY
			}
			continue
		}
		count++
		curMinY, curMaxY = sp.minY, sp.maxY
		curFS, curRot = sp.fontSize, sp.rotation
	}
	return count
}

// ooxBuildXYCutLayout 对单页全部内容原子执行递归XY-Cut空间划分，生成不串行、不压图的层次版面树
// 入参: atoms 页面内容原子集合, regionBox 当前区域包围盒pt, bodySize 正文字号pt, depth 递归深度
// 返回: *ooxLayoutRegion 层次化版面树根节点
func ooxBuildXYCutLayout(atoms []ooxLayoutAtom, regionBox gfxgo.Rect, bodySize float64, depth int) *ooxLayoutRegion {
	if len(atoms) == 0 {
		return nil
	}
	if len(atoms) == 1 && atoms[0].kind == ooxAtomCard && atoms[0].card != nil {
		return &ooxLayoutRegion{kind: ooxRegionCard, bounds: atoms[0].bounds, atoms: atoms, card: atoms[0].card}
	}
	if len(atoms) <= 1 || depth >= 6 {
		return &ooxLayoutRegion{kind: ooxRegionLeaf, bounds: ooxUnionAtomBounds(atoms), atoms: atoms}
	}
	tryXCut := func() []*ooxLayoutRegion {
		type iv struct {
			minX, maxX float64
			idx        int
			blockMedia bool
		}
		ivs := make([]iv, len(atoms))
		for i, a := range atoms {
			bm := a.kind == ooxAtomCard || a.kind == ooxAtomTable || a.kind == ooxAtomChart || (a.kind == ooxAtomImage && a.bounds.Width() >= 28.0 && a.bounds.Height() >= 24.0)
			ivs[i] = iv{minX: a.bounds.Min.X, maxX: a.bounds.Max.X, idx: i, blockMedia: bm}
		}
		slices.SortFunc(ivs, func(a, b iv) int {
			if a.minX != b.minX {
				return cmp.Compare(a.minX, b.minX)
			}
			return cmp.Compare(a.maxX, b.maxX)
		})
		textMinGap := max(bodySize*0.95, 10.0)
		mediaMinGap := 4.5
		var cutEnds [5]int
		nCols := 0
		curMaxX := ivs[0].maxX
		curHasMedia := ivs[0].blockMedia
		for i := 1; i < len(ivs); i++ {
			gap := ivs[i].minX - curMaxX
			needGap := textMinGap
			if curHasMedia || ivs[i].blockMedia {
				needGap = mediaMinGap
			}
			if gap > needGap {
				if nCols >= 4 {
					return nil
				}
				cutEnds[nCols] = i
				nCols++
				curMaxX = ivs[i].maxX
				curHasMedia = ivs[i].blockMedia
			} else {
				if ivs[i].maxX > curMaxX {
					curMaxX = ivs[i].maxX
				}
				if ivs[i].blockMedia {
					curHasMedia = true
				}
			}
		}
		cutEnds[nCols] = len(ivs)
		nCols++
		if nCols < 2 || nCols > 4 {
			return nil
		}
		cols := make([][]ooxLayoutAtom, nCols)
		start := 0
		for ci := range nCols {
			end := cutEnds[ci]
			col := make([]ooxLayoutAtom, end-start)
			for k := start; k < end; k++ {
				col[k-start] = atoms[ivs[k].idx]
			}
			cols[ci] = col
			start = end
		}
		anyNonText := false
		maxLines := 0
		multiLineCols := 0
		minColY, maxColY := math.Inf(1), math.Inf(-1)
		colBoxes := make([]gfxgo.Rect, len(cols))
		for ci, col := range cols {
			cb := ooxUnionAtomBounds(col)
			colBoxes[ci] = cb
			if cb.Min.Y < minColY {
				minColY = cb.Min.Y
			}
			if cb.Max.Y > maxColY {
				maxColY = cb.Max.Y
			}
			if ooxRegionHasNonTextAtom(col) {
				anyNonText = true
			}
			lc := ooxRegionTextLineCount(col)
			if lc > maxLines {
				maxLines = lc
			}
			if lc >= 2 {
				multiLineCols++
			}
		}
		if !anyNonText && multiLineCols < 2 {
			if maxLines <= 1 || maxColY-minColY < bodySize*2.0 {
				return nil
			}
		}
		if !anyNonText {
			ovY0, ovY1 := math.Inf(-1), math.Inf(1)
			for _, cb := range colBoxes {
				if cb.Min.Y > ovY0 {
					ovY0 = cb.Min.Y
				}
				if cb.Max.Y < ovY1 {
					ovY1 = cb.Max.Y
				}
			}
			if maxColY <= minColY || ovY1 <= ovY0 || (ovY1-ovY0)/(maxColY-minColY) < 0.25 {
				return nil
			}
		}
		children := make([]*ooxLayoutRegion, 0, len(cols))
		for ci, col := range cols {
			children = append(children, ooxBuildXYCutLayout(col, colBoxes[ci], bodySize, depth+1))
		}
		return children
	}
	tryYCut := func() []*ooxLayoutRegion {
		type iv struct {
			minY, maxY float64
			idx        int
		}
		ivs := make([]iv, len(atoms))
		for i, a := range atoms {
			ivs[i] = iv{minY: a.bounds.Min.Y, maxY: a.bounds.Max.Y, idx: i}
		}
		slices.SortFunc(ivs, func(a, b iv) int {
			if a.minY != b.minY {
				return cmp.Compare(a.minY, b.minY)
			}
			return cmp.Compare(a.maxY, b.maxY)
		})
		minYGap := max(bodySize*0.35, 3.0)
		bestSplit := -1
		bestGap := minYGap
		curMaxY := ivs[0].maxY
		for i := 1; i < len(ivs); i++ {
			gap := ivs[i].minY - curMaxY
			if gap > bestGap {
				bestGap = gap
				bestSplit = i
			}
			if ivs[i].maxY > curMaxY {
				curMaxY = ivs[i].maxY
			}
		}
		if bestSplit <= 0 {
			return nil
		}
		topBand := make([]ooxLayoutAtom, 0, bestSplit)
		for i := range bestSplit {
			topBand = append(topBand, atoms[ivs[i].idx])
		}
		botBand := make([]ooxLayoutAtom, 0, len(ivs)-bestSplit)
		for i := bestSplit; i < len(ivs); i++ {
			botBand = append(botBand, atoms[ivs[i].idx])
		}
		topNode := ooxBuildXYCutLayout(topBand, ooxUnionAtomBounds(topBand), bodySize, depth+1)
		botNode := ooxBuildXYCutLayout(botBand, ooxUnionAtomBounds(botBand), bodySize, depth+1)
		var flat []*ooxLayoutRegion
		for _, nd := range []*ooxLayoutRegion{topNode, botNode} {
			if nd == nil {
				continue
			}
			if nd.kind == ooxRegionVStack {
				flat = append(flat, nd.children...)
			} else {
				flat = append(flat, nd)
			}
		}
		if len(flat) < 2 {
			return nil
		}
		return flat
	}
	if xKids := tryXCut(); len(xKids) >= 2 {
		return &ooxLayoutRegion{kind: ooxRegionHStack, bounds: ooxUnionAtomBounds(atoms), children: xKids}
	}
	if yKids := tryYCut(); len(yKids) >= 2 {
		return &ooxLayoutRegion{kind: ooxRegionVStack, bounds: ooxUnionAtomBounds(atoms), children: yKids}
	}
	return &ooxLayoutRegion{kind: ooxRegionLeaf, bounds: ooxUnionAtomBounds(atoms), atoms: atoms}
}

// ooxRegionHasHStack 判断版面树中是否存在左右非对称图文或卡片并排分区
// 入参: node 版面树节点
// 返回: bool 是否包含左右分区
func ooxRegionHasHStack(node *ooxLayoutRegion) bool {
	if node == nil {
		return false
	}
	if node.kind == ooxRegionHStack {
		return true
	}
	for _, ch := range node.children {
		if ooxRegionHasHStack(ch) {
			return true
		}
	}
	return false
}

// ooxClassifyPageStructure 依据页面特征将每页分类为封面、版权页、目录页、整页大表、复杂图文或普通连续正文
// 入参: pageIdx 页索引, totalPages 总页数, ep 页面提取结果, lines 过滤页眉页脚后的正文视觉行, bodySize 正文字号pt, hasHStack 是否含XY-Cut左右分区, cardCount 独立卡片数, isTOC 是否目录页
// 返回: ooxPageKind 页面结构分类
func ooxClassifyPageStructure(pageIdx, totalPages int, ep *ooxExtractedPage, lines []ooxVisualLine, bodySize float64, hasHStack bool, cardCount int, isTOC bool) ooxPageKind {
	if ep == nil {
		return ooxPageKindProse
	}
	if isTOC {
		return ooxPageKindTOC
	}
	tableAreaH := 0.0
	maxTableRows := 0
	for _, et := range ep.tables {
		tableAreaH += et.framePt.Height()
		if len(et.table.Rows) > maxTableRows {
			maxTableRows = len(et.table.Rows)
		}
	}
	if len(ep.tables) > 0 && (tableAreaH >= ep.height*0.48 || maxTableRows >= 12) {
		return ooxPageKindFullTable
	}
	if pageIdx == 0 && totalPages >= 2 && len(ep.tables) == 0 && len(lines) <= 24 {
		maxFS := 0.0
		maxGap := 0.0
		for li, ln := range lines {
			if ln.fontSize > maxFS {
				maxFS = ln.fontSize
			}
			if li > 0 {
				maxGap = max(maxGap, ln.bounds.Min.Y-lines[li-1].bounds.Max.Y)
			}
		}
		hasFullImg := false
		for _, im := range ep.images {
			if im.bounds.Width() >= ep.width*0.60 && im.bounds.Height() >= ep.height*0.45 {
				hasFullImg = true
				break
			}
		}
		if maxFS >= bodySize*1.40 || maxGap >= 40.0 || hasFullImg || ep.darkPageBg != nil {
			return ooxPageKindCover
		}
	}
	if pageIdx < min(5, totalPages) && len(ep.tables) == 0 && len(lines) > 0 && len(lines) <= 45 {
		kwHits := 0
		for _, ln := range lines {
			low := strings.ToLower(ln.text)
			for _, kw := range []string{"图书在版编目", "cip", "isbn", "责任编辑", "出版发行", "版权所有", "all rights reserved", "copyright", "版次", "印次", "开本", "印张", "定价"} {
				if strings.Contains(low, kw) {
					kwHits++
					break
				}
			}
		}
		if kwHits >= 2 {
			return ooxPageKindCopyright
		}
	}
	if hasHStack || cardCount >= 2 || (len(ep.images) >= 2 && len(lines) > 0) || ep.darkPageBg != nil {
		return ooxPageKindComplex
	}
	return ooxPageKindProse
}

// ooxIsPurePageNumberLine 判断视觉行是否为纯页码（支持前导零如003、007、罗马数字、· 1 ·、- 2 -与第X页）
// 入参: s 文本串
// 返回: int 页码数值（未知时0）, bool 是否为纯页码
func ooxIsPurePageNumberLine(s string) (int, bool) {
	tr := strings.TrimSpace(s)
	if tr == "" || utf8.RuneCountInString(tr) > 24 {
		return 0, false
	}
	if rv, _, okR := ooxParseRomanNumeral(tr); okR {
		return rv, true
	}
	cleaned := strings.Trim(tr, " \t-—–·•|[]()（）")
	if cleaned != "" && len(cleaned) <= 5 {
		allDig := true
		val := 0
		for i := 0; i < len(cleaned); i++ {
			if cleaned[i] < '0' || cleaned[i] > '9' {
				allDig = false
				break
			}
			val = val*10 + int(cleaned[i]-'0')
		}
		if allDig && val > 0 && val <= 9999 {
			return val, true
		}
	}
	if ooxIsPageNumberText(tr) {
		val := 0
		for i := 0; i < len(tr); i++ {
			if tr[i] >= '0' && tr[i] <= '9' {
				for i < len(tr) && tr[i] >= '0' && tr[i] <= '9' {
					val = val*10 + int(tr[i]-'0')
					i++
				}
				break
			}
		}
		return val, true
	}
	return 0, false
}

// ooxPostProcessHeadersFooters 修复页码003误复制到全书的问题，并补充识别分章活页眉与PDF语义Artifact页眉页脚
// 入参: pages 已提取页面列表, pageLines 各页视觉行列表, bodySize 正文字号pt, base 基础页眉页脚检测结果
// 返回: ooxDocxHFResult 修正后的页眉页脚检测结果, map[int]ooxDocxHFLine 按页覆盖的活页眉表
func ooxPostProcessHeadersFooters(pages []*ooxExtractedPage, pageLines [][]ooxVisualLine, bodySize float64, base ooxDocxHFResult) (ooxDocxHFResult, map[int]ooxDocxHFLine) {
	if base.skipByPage == nil {
		base.skipByPage = make(map[int]map[int]bool)
	}
	if base.skipPathsByPage == nil {
		base.skipPathsByPage = make(map[int]map[int]bool)
	}
	markSkip := func(pi, li int) {
		if base.skipByPage[pi] == nil {
			base.skipByPage[pi] = make(map[int]bool)
		}
		base.skipByPage[pi][li] = true
	}
	sanitizeFooterLines := func(hfls []ooxDocxHFLine) []ooxDocxHFLine {
		out := make([]ooxDocxHFLine, 0, len(hfls))
		for _, hl := range hfls {
			if !strings.Contains(hl.text, "{PAGE}") {
				if _, isPN := ooxIsPurePageNumberLine(hl.text); isPN {
					hl.text = "{PAGE}"
					hl.leftText = ""
					hl.midText = ""
					hl.rightText = ""
				}
			}
			out = append(out, hl)
		}
		return out
	}
	base.footerLines = sanitizeFooterLines(base.footerLines)
	base.evenFooterLines = sanitizeFooterLines(base.evenFooterLines)
	base.headerLines = sanitizeFooterLines(base.headerLines)
	base.evenHeaderLines = sanitizeFooterLines(base.evenHeaderLines)
	for pi, ep := range pages {
		lines := pageLines[pi]
		topLim := ep.height * 0.13
		botLim := ep.height * 0.87
		for li, ln := range lines {
			if base.skipByPage[pi][li] {
				continue
			}
			allArtHeader, allArtFooter := len(ln.items) > 0, len(ln.items) > 0
			for _, it := range ln.items {
				if it.artifactRole != "header" {
					allArtHeader = false
				}
				if it.artifactRole != "footer" && it.artifactRole != "pagination" {
					allArtFooter = false
				}
			}
			if allArtHeader || allArtFooter {
				markSkip(pi, li)
				continue
			}
			if ln.bounds.Min.Y >= botLim || ln.bounds.Max.Y <= topLim {
				if _, isPN := ooxIsPurePageNumberLine(ln.text); isPN && ln.fontSize <= max(bodySize*1.2, 13.0) {
					markSkip(pi, li)
					if len(base.footerLines) == 0 && ln.bounds.Min.Y >= botLim {
						hfl := ooxBuildHFLineFromVisual(ln, "{PAGE}", ep.width, 54.0, 54.0)
						base.footerLines = append(base.footerLines, hfl)
						if base.footerDist <= 0 {
							base.footerDist = max((ep.height-ln.bounds.Max.Y)*0.75, 18.0)
						}
					}
				}
			}
		}
	}
	runningHeaders := make(map[int]ooxDocxHFLine)
	if len(pages) >= 3 && len(base.evenHeaderLines) == 0 {
		type topCand struct {
			pageIdx int
			lineIdx int
			ln      ooxVisualLine
		}
		var cands []topCand
		for pi, ep := range pages {
			topLim := ep.height * 0.115
			for li, ln := range pageLines[pi] {
				if ln.bounds.Max.Y <= topLim && ln.fontSize <= max(bodySize*1.05, 11.5) && utf8.RuneCountInString(ln.text) <= 50 {
					if _, isPN := ooxIsPurePageNumberLine(ln.text); !isPN {
						cands = append(cands, topCand{pageIdx: pi, lineIdx: li, ln: ln})
					}
					break
				}
			}
		}
		if len(cands) >= max(2, len(pages)/2) {
			ys := make([]float64, len(cands))
			for i, c := range cands {
				ys[i] = c.ln.bounds.Center().Y
			}
			sort.Float64s(ys)
			medY := ys[len(ys)/2]
			consistent := 0
			uniqTexts := make(map[string]bool)
			for _, c := range cands {
				if math.Abs(c.ln.bounds.Center().Y-medY) <= 8.0 {
					consistent++
					uniqTexts[strings.TrimSpace(c.ln.text)] = true
				}
			}
			if consistent >= max(2, len(pages)/2) && (len(base.headerLines) == 0 || len(uniqTexts) >= 2) {
				if len(uniqTexts) >= 2 {
					base.headerLines = nil
				}
				if base.headerDist <= 0 {
					base.headerDist = max(medY*0.75, 18.0)
				}
				for _, c := range cands {
					if math.Abs(c.ln.bounds.Center().Y-medY) <= 8.0 {
						markSkip(c.pageIdx, c.lineIdx)
						runningHeaders[c.pageIdx] = ooxBuildHFLineFromVisual(c.ln, c.ln.text, pages[c.pageIdx].width, 54.0, 54.0)
					}
				}
			}
		}
	}
	return base, runningHeaders
}

// ooxCollectOFDEmbeddedFonts 从OFD阅读器提取内嵌的TTF/OTF字体原始字节供DOCX或PPTX子集嵌入
// 入参: ctx 取消上下文, r 渲染器, pages 已提取页面列表
// 返回: []ooxExportEmbeddedFont 去重后的嵌入字体列表
func ooxCollectOFDEmbeddedFonts(ctx context.Context, r *Renderer, pages []*ooxExtractedPage) []ooxExportEmbeddedFont {
	usedFams := make(map[string]bool)
	for _, ep := range pages {
		ooxRecordUsedFontFamilies(ep, usedFams)
	}
	return ooxCollectOFDEmbeddedFontsByFamilies(ctx, r, usedFams)
}

// ooxRecordUsedFontFamilies 记录单页正文与表格单元格中出现过的全部字族名称供导出按需提取嵌入字体
// 入参: ep 单页提取结果, usedFams 累计字族名集合
func ooxRecordUsedFontFamilies(ep *ooxExtractedPage, usedFams map[string]bool) {
	if ep == nil || usedFams == nil {
		return
	}
	recordFamily := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		usedFams[raw] = true
		norm, _, _ := ooxNormalizeFontFamily(raw)
		if norm != "" {
			usedFams[norm] = true
		}
	}
	for _, tx := range ep.texts {
		recordFamily(tx.fontFamily)
		recordFamily(tx.fontEastAsia)
		recordFamily(tx.fontAscii)
	}
	for _, et := range ep.tables {
		for _, fam := range et.fontNames {
			recordFamily(fam)
		}
		for _, row := range et.table.Cells {
			for _, cell := range row {
				if cell.Covered {
					continue
				}
				for _, run := range cell.Content.Runs {
					fid := strings.TrimSpace(run.Format.Font)
					if fid == "" {
						continue
					}
					if mapped, ok := et.fontNames[fid]; ok && mapped != "" {
						recordFamily(mapped)
						continue
					}
					if ep.renderer != nil {
						if fd := ep.renderer.fontDefinition(fid); fd != nil {
							recordFamily(fd.FamilyName)
							recordFamily(fd.FontName)
							continue
						}
					}
					recordFamily(fid)
				}
			}
		}
	}
}

// ooxExtractSingleFaceSFNT 将原始TTF/OTF或TTC字体合集按家族名与粗斜体匹配提取为独立单字面SFNT字节
// 入参: fontBytes 原始字体字节, names 候选家族名列表, bold 是否粗体, italic 是否斜体
// 返回: []byte 完整单字面SFNT字节, bool 是否合法可嵌入
func ooxExtractSingleFaceSFNT(fontBytes []byte, names []string, bold, italic bool) ([]byte, bool) {
	if len(fontBytes) < 12 {
		return nil, false
	}
	tag := string(fontBytes[:4])
	if tag == "\x00\x01\x00\x00" || tag == "OTTO" || tag == "true" {
		return fontBytes, true
	}
	if tag != "ttcf" {
		return nil, false
	}
	candNames := make([]string, 0, len(names)*2)
	seenName := make(map[string]bool, len(names)*2)
	addName := func(s string) {
		tr := strings.TrimSpace(s)
		if tr == "" || seenName[tr] {
			return
		}
		seenName[tr] = true
		candNames = append(candNames, tr)
	}
	for _, n := range names {
		addName(n)
		norm, _, _ := ooxNormalizeFontFamily(n)
		addName(norm)
	}
	faceIdx := basefont.CollectionIndex(fontBytes, candNames, bold, italic)
	single, err := basefont.ExtractCollectionFont(fontBytes, faceIdx)
	if (err != nil || len(single) < 12) && faceIdx != 0 {
		single, err = basefont.ExtractCollectionFont(fontBytes, 0)
	}
	if err != nil || len(single) < 12 {
		return nil, false
	}
	sTag := string(single[:4])
	if sTag != "\x00\x01\x00\x00" && sTag != "OTTO" && sTag != "true" {
		return nil, false
	}
	return single, true
}

// ooxCollectOFDEmbeddedFontsByFamilies 按累计字族名集合从OFD阅读器提取匹配的TTF/OTF/TTC单字面字体原始字节
// 入参: ctx 取消上下文, r 渲染器, usedFams 累计字族名集合
// 返回: []ooxExportEmbeddedFont 去重后的嵌入字体列表
func ooxCollectOFDEmbeddedFontsByFamilies(ctx context.Context, r *Renderer, usedFams map[string]bool) []ooxExportEmbeddedFont {
	if r == nil || r.reader == nil || len(usedFams) == 0 {
		return nil
	}
	entries, err := r.reader.declaredFontsContext(ctx)
	if err != nil || len(entries) == 0 {
		return nil
	}
	seen := make(map[[32]byte]bool)
	var out []ooxExportEmbeddedFont
	for _, entry := range entries {
		fd := entry.font
		if entry.fontPath == "" {
			continue
		}
		rawFam := fd.FamilyName
		if rawFam == "" {
			rawFam = fd.FontName
		}
		fam, _, _ := ooxNormalizeFontFamily(rawFam)
		if !usedFams[fam] && !usedFams[rawFam] {
			continue
		}
		fontBytes, err := r.reader.readFileViewContext(ctx, entry.fontPath)
		if err != nil || len(fontBytes) < 12 {
			continue
		}
		singleBytes, ok := ooxExtractSingleFaceSFNT(fontBytes, []string{rawFam, fd.FontName, fam}, fd.Bold, fd.Italic)
		if !ok {
			continue
		}
		sum := sha256.Sum256(singleBytes)
		if seen[sum] {
			continue
		}
		seen[sum] = true
		style := "regular"
		if fd.Bold && fd.Italic {
			style = "boldItalic"
		} else if fd.Bold {
			style = "bold"
		} else if fd.Italic {
			style = "italic"
		}
		out = append(out, ooxExportEmbeddedFont{family: fam, style: style, data: singleBytes})
	}
	return out
}

// ooxBuildPPTXSharedLayout 检测多页PPTX中位于底层且跨页完全一致的静态装饰元素并安全抽取至共享SlideLayout
// 入参: pres 目标演示文稿
func ooxBuildPPTXSharedLayout(pres *ooxgo.Presentation) {
	if pres == nil || len(pres.Slides) < 3 {
		return
	}
	elemFingerprint := func(el *ooxgo.SlideElement) (string, bool) {
		if el == nil || el.Kind == "table" || el.Kind == "group" {
			return "", false
		}
		if el.Bounds.Min.Y > pres.Height*0.16 && el.Bounds.Max.Y < pres.Height*0.84 {
			if !(el.Bounds.Width() >= pres.Width*0.90 && el.Bounds.Height() >= pres.Height*0.90) {
				return "", false
			}
		}
		h := sha256.New()
		var buf [8]byte
		writeF := func(v float64) {
			binary.LittleEndian.PutUint64(buf[:], uint64(math.Round(v*100.0)))
			_, _ = h.Write(buf[:])
		}
		writeB := func(b bool) {
			if b {
				_, _ = h.Write([]byte{1})
			} else {
				_, _ = h.Write([]byte{0})
			}
		}
		writeStr := func(s string) {
			binary.LittleEndian.PutUint64(buf[:], uint64(len(s)))
			_, _ = h.Write(buf[:])
			_, _ = h.Write([]byte(s))
		}
		writeColor := func(c gfxgo.Color) {
			writeF(float64(c.R) * 255)
			writeF(float64(c.G) * 255)
			writeF(float64(c.B) * 255)
			writeF(float64(c.A) * 255)
		}
		writePaint := func(p *ooxgo.ScenePaint) {
			if p == nil {
				_, _ = h.Write([]byte{0})
				return
			}
			ex := p.Extra
			var spread byte
			if ex != nil {
				spread = byte(ex.Spread)
			}
			_, _ = h.Write([]byte{1, byte(p.Kind), spread})
			writeColor(p.Color)
			if ex == nil {
				_, _ = h.Write([]byte{0})
				return
			}
			_, _ = h.Write([]byte{1})
			writeColor(ex.BackgroundColor)
			writeF(ex.Start.X)
			writeF(ex.Start.Y)
			writeF(ex.End.X)
			writeF(ex.End.Y)
			writeF(ex.StartRadius)
			writeF(ex.Radius)
			writeF(ex.StartAngle)
			writeF(ex.EndAngle)
			writeStr(ex.Pattern)
			writeStr(ex.PathType)
			writeB(ex.Tile)
			writeF(ex.Bounds.Min.X)
			writeF(ex.Bounds.Min.Y)
			writeF(ex.Bounds.Max.X)
			writeF(ex.Bounds.Max.Y)
			binary.LittleEndian.PutUint64(buf[:], uint64(len(ex.Stops)))
			_, _ = h.Write(buf[:])
			for _, st := range ex.Stops {
				writeF(st.Offset * 1000)
				writeColor(st.Color)
			}
			if len(ex.ImageData) > 0 {
				sum := sha256.Sum256(ex.ImageData)
				_, _ = h.Write(sum[:])
				writeStr(ex.ImageFormat)
			}
		}
		writeStr(el.Kind)
		writeStr(el.PresetGeometry)
		writeStr(el.LinkURI)
		writeStr(el.ImageFormat)
		writeStr(el.TextVerticalAlign)
		writeStr(el.TextDirection)
		writeF(el.Bounds.Min.X)
		writeF(el.Bounds.Min.Y)
		writeF(el.Bounds.Max.X)
		writeF(el.Bounds.Max.Y)
		writeF(el.Rotation)
		writeB(el.FlipH)
		writeB(el.FlipV)
		writeB(el.IsConnector)
		writeF(el.Crop.Min.X * 1000)
		writeF(el.Crop.Min.Y * 1000)
		writeF(el.Crop.Max.X * 1000)
		writeF(el.Crop.Max.Y * 1000)
		writeF(el.TextRotation)
		for _, pad := range el.TextPadding {
			writeF(pad)
		}
		if len(el.AdjustValues) > 0 {
			keys := make([]string, 0, len(el.AdjustValues))
			for k := range el.AdjustValues {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				writeStr(k)
				writeF(el.AdjustValues[k] * 1000)
			}
		}
		if el.CustomPath != nil {
			_, _ = h.Write([]byte{1})
			for seg := range el.CustomPath.Segments() {
				_, _ = h.Write([]byte{byte(seg.Verb)})
				writeF(seg.P0.X)
				writeF(seg.P0.Y)
				writeF(seg.P1.X)
				writeF(seg.P1.Y)
				writeF(seg.P2.X)
				writeF(seg.P2.Y)
			}
		} else {
			_, _ = h.Write([]byte{0})
		}
		writePaint(el.Fill)
		if el.Stroke != nil {
			_, _ = h.Write([]byte{1, byte(el.Stroke.Cap), byte(el.Stroke.Join)})
			writeF(el.Stroke.Width)
			writeF(el.Stroke.MiterLimit)
			var dashOffset float64
			var dash []float64
			if el.Stroke.Extra != nil {
				dashOffset = el.Stroke.Extra.DashOffset
				dash = el.Stroke.Extra.Dash
			}
			writeF(dashOffset)
			writePaint(&el.Stroke.Paint)
			binary.LittleEndian.PutUint64(buf[:], uint64(len(dash)))
			_, _ = h.Write(buf[:])
			for _, d := range dash {
				writeF(d)
			}
		} else {
			_, _ = h.Write([]byte{0})
		}
		if len(el.ImageData) > 0 {
			imgSum := sha256.Sum256(el.ImageData)
			_, _ = h.Write(imgSum[:])
		}
		binary.LittleEndian.PutUint64(buf[:], uint64(len(el.Paragraphs)))
		_, _ = h.Write(buf[:])
		for _, p := range el.Paragraphs {
			writeStr(p.Align)
			writeF(float64(p.Level))
			writeF(p.SpaceBefore)
			writeF(p.SpaceAfter)
			writeF(p.LineSpacing)
			writeF(p.IndentLeft)
			writeF(p.FirstLine)
			writeStr(p.Bullet)
			binary.LittleEndian.PutUint64(buf[:], uint64(len(p.Runs)))
			_, _ = h.Write(buf[:])
			for _, r := range p.Runs {
				if _, isPN := ooxIsPurePageNumberLine(r.Text); isPN {
					return "", false
				}
				writeStr(r.Text)
				writeStr(r.FontFamily)
				writeStr(r.FontEastAsia)
				writeStr(r.LinkURI)
				writeF(r.FontSize)
				writeF(r.CharSpacing)
				writeB(r.Bold)
				writeB(r.Italic)
				writeB(r.Underline)
				writeB(r.Strikeout)
				writeColor(r.Color)
			}
		}
		return fmt.Sprintf("%x", h.Sum(nil)), true
	}
	counts := make(map[string]int)
	sample := make(map[string]*ooxgo.SlideElement)
	sampleOrder := make(map[string]int)
	perSlideElemFPs := make([][]string, len(pres.Slides))
	perSlideFPs := make([]map[string]bool, len(pres.Slides))
	for si, sl := range pres.Slides {
		seen := make(map[string]bool)
		elemFPs := make([]string, len(sl.Elements))
		perSlideFPs[si] = seen
		perSlideElemFPs[si] = elemFPs
		for ei, el := range sl.Elements {
			fp, ok := elemFingerprint(el)
			if !ok {
				continue
			}
			elemFPs[ei] = fp
			if seen[fp] {
				continue
			}
			seen[fp] = true
			counts[fp]++
			if sample[fp] == nil {
				sample[fp] = el
				sampleOrder[fp] = ei
			}
		}
	}
	threshold := max(3, (len(pres.Slides)*6+9)/10)
	sharedSet := make(map[string]bool)
	for fp, cnt := range counts {
		if cnt >= threshold {
			sharedSet[fp] = true
		}
	}
	if len(sharedSet) == 0 {
		return
	}
	for {
		removedAny := false
		for si, sl := range pres.Slides {
			matchesAll := true
			for fp := range sharedSet {
				if !perSlideFPs[si][fp] {
					matchesAll = false
					break
				}
			}
			if !matchesAll {
				continue
			}
			seenOnSlide := make(map[string]bool, len(sharedSet))
			for ei, el := range sl.Elements {
				fp := perSlideElemFPs[si][ei]
				if fp == "" || !sharedSet[fp] || seenOnSlide[fp] {
					continue
				}
				seenOnSlide[fp] = true
				for prevIdx := 0; prevIdx < ei; prevIdx++ {
					prevEl := sl.Elements[prevIdx]
					if prevEl == nil {
						continue
					}
					prevFP := perSlideElemFPs[si][prevIdx]
					if prevFP != "" && sharedSet[prevFP] {
						continue
					}
					if !prevEl.Bounds.Intersect(el.Bounds).Empty() {
						delete(sharedSet, fp)
						removedAny = true
						break
					}
				}
			}
		}
		if !removedAny || len(sharedSet) == 0 {
			break
		}
	}
	if len(sharedSet) == 0 {
		return
	}
	sharedFPs := make([]string, 0, len(sharedSet))
	for fp := range sharedSet {
		sharedFPs = append(sharedFPs, fp)
	}
	sort.Slice(sharedFPs, func(i, j int) bool {
		if sampleOrder[sharedFPs[i]] != sampleOrder[sharedFPs[j]] {
			return sampleOrder[sharedFPs[i]] < sampleOrder[sharedFPs[j]]
		}
		return sharedFPs[i] < sharedFPs[j]
	})
	layoutElems := make([]ooxgo.SlideElement, 0, len(sharedFPs))
	for _, fp := range sharedFPs {
		cp := *sample[fp]
		layoutElems = append(layoutElems, cp)
	}
	blankLayout := &ooxgo.SlideLayout{Name: "Blank", Type: "blank"}
	sharedLayout := &ooxgo.SlideLayout{Name: "SharedDecor", Type: "cust", Elements: layoutElems}
	for si, sl := range pres.Slides {
		matchesAll := true
		for _, fp := range sharedFPs {
			if !perSlideFPs[si][fp] {
				matchesAll = false
				break
			}
		}
		if !matchesAll {
			sl.LayoutName = blankLayout.Name
			continue
		}
		sl.LayoutName = sharedLayout.Name
		kept := make([]*ooxgo.SlideElement, 0, len(sl.Elements))
		removed := make(map[string]bool, len(sharedFPs))
		for ei, el := range sl.Elements {
			fp := perSlideElemFPs[si][ei]
			if fp != "" && sharedSet[fp] && !removed[fp] {
				removed[fp] = true
				continue
			}
			kept = append(kept, el)
		}
		sl.Elements = kept
	}
	pres.Masters = []*ooxgo.SlideMaster{{
		Name:    "Default",
		Layouts: []*ooxgo.SlideLayout{blankLayout, sharedLayout},
	}}
}

// ooxExcelColName 将零基列索引转换为Excel列字母（如0->A、25->Z、26->AA）
// 入参: col 零基列索引
// 返回: string Excel列字母
func ooxExcelColName(col int) string {
	if col < 0 {
		return "A"
	}
	var buf [8]byte
	i := len(buf)
	for c := col + 1; c > 0; c = (c - 1) / 26 {
		i--
		buf[i] = byte('A' + (c-1)%26)
	}
	return string(buf[i:])
}

// ooxApplySheetFreezeAndFilter 为带表头的数据工作表自动设置冻结首行表头并随续表扩展更新自动筛选器范围
// 入参: sh 目标工作表, headerRow 表头起始零基行号, headerCount 表头行数, lastRow 数据末行零基行号, nCols 列数
func ooxApplySheetFreezeAndFilter(sh *ooxgo.Sheet, headerRow, headerCount, lastRow, nCols int) {
	if sh == nil || headerRow < 0 || nCols < 2 || lastRow <= headerRow+max(headerCount, 1) {
		return
	}
	freezeRows := headerRow + max(headerCount, 1)
	if sh.Pane == nil && freezeRows > 0 && freezeRows <= 4 {
		sh.Pane = &ooxgo.SheetPane{
			YSplit:      float64(freezeRows),
			TopLeftCell: "A" + strconv.Itoa(freezeRows+1),
			ActivePane:  "bottomLeft",
			State:       "frozen",
		}
	}
	filterStart := headerRow + max(headerCount, 1)
	ref := fmt.Sprintf("A%d:%s%d", filterStart, ooxExcelColName(nCols-1), lastRow+1)
	if sh.AutoFilter == nil {
		sh.AutoFilter = &ooxgo.SheetAutoFilter{Ref: ref}
	} else {
		sh.AutoFilter.Ref = ref
	}
}

// ooxPaintPrimaryColor 提取场景画刷的代表色（纯色直取，渐变取首中停靠点色）用于DOCX单元格底纹着色
// 入参: p 场景画刷指针
// 返回: *gfxgo.Color 代表颜色指针，无效时返回nil
func ooxPaintPrimaryColor(p *ooxgo.ScenePaint) *gfxgo.Color {
	if p == nil {
		return nil
	}
	if p.Kind == ooxgo.ScenePaintSolid {
		if p.Color.A <= 0.02 {
			return nil
		}
		c := p.Color
		return &c
	}
	if p.Extra != nil && len(p.Extra.Stops) > 0 {
		mid := p.Extra.Stops[len(p.Extra.Stops)/2].Color
		if mid.A > 0.02 {
			return &mid
		}
	}
	return nil
}

// ooxNewBorderlessLayoutTable 创建用于非对称图文混排或左右侧栏定位的无框固定列宽WordTable
// 入参: colWidths 各栏列宽pt, cells 各栏填充好的单元格列表
// 返回: ooxgo.WordTable 无框定位布局表
func ooxNewBorderlessLayoutTable(colWidths []float64, cells []ooxgo.WordTableCell) ooxgo.WordTable {
	totalW := 0.0
	for _, w := range colWidths {
		totalW += w
	}
	for i := range cells {
		cells[i].Width = colWidths[i]
		cells[i].ColSpan = 1
		cells[i].RowSpan = 1
		if cells[i].VerticalAlign == "" {
			cells[i].VerticalAlign = "top"
		}
		cells[i].ExplicitBorders = [4]bool{true, true, true, true}
		cells[i].BorderStyles = [4]string{"none", "none", "none", "none"}
		if len(cells[i].Blocks) == 0 {
			falseVal := false
			cells[i].Blocks = []ooxgo.WordBlock{{
				Kind: "paragraph",
				Paragraph: &ooxgo.WordParagraph{
					SpaceBefore:         0,
					SpaceAfter:          0,
					ExplicitSpaceBefore: true,
					ExplicitSpaceAfter:  true,
					SnapToGrid:          &falseVal,
				},
			}}
		}
	}
	return ooxgo.WordTable{
		ColWidths:       colWidths,
		Align:           "left",
		Width:           totalW,
		WidthType:       "dxa",
		HasLayout:       true,
		LayoutFixed:     true,
		ExplicitBorders: [6]bool{true, true, true, true, true, true},
		BorderStyles:    [6]string{"none", "none", "none", "none", "none", "none"},
		Rows: []ooxgo.WordTableRow{{
			CantSplit: false,
			Cells:     cells,
		}},
	}
}

// ooxNewCardContainerTable 为带底色或边框的独立信息卡片构造单格固定宽WordTable以保留反白文字与视觉边界
// 入参: card 卡片信息, availW 当前可用栏宽pt, colLeftEdge 当前栏左缘pt, blocks 卡片内部已排好的WordBlock切片
// 返回: ooxgo.WordTable 单格卡片容器表
func ooxNewCardContainerTable(card ooxLayoutCard, availW, colLeftEdge float64, blocks []ooxgo.WordBlock) ooxgo.WordTable {
	w := min(max(card.bounds.Width(), 48.0), availW)
	if availW > 0 && w >= availW*0.86 {
		w = availW
	}
	indent := 0.0
	align := "left"
	if availW > w+12.0 {
		lGap := card.bounds.Min.X - colLeftEdge
		rGap := (colLeftEdge + availW) - card.bounds.Max.X
		if lGap > 8.0 && rGap > 8.0 && math.Abs(lGap-rGap) <= max(availW*0.10, 12.0) {
			align = "center"
		} else if lGap > 4.0 && lGap < availW-w {
			indent = lGap
		}
	}
	cell := ooxgo.WordTableCell{
		Width:         w,
		ColSpan:       1,
		RowSpan:       1,
		VerticalAlign: "top",
		Padding:       [4]float64{5.0, 7.0, 5.0, 7.0},
		HasPadding:    [4]bool{true, true, true, true},
		Blocks:        blocks,
	}
	if len(cell.Blocks) == 0 {
		falseVal := false
		cell.Blocks = []ooxgo.WordBlock{{
			Kind:      "paragraph",
			Paragraph: &ooxgo.WordParagraph{SpaceBefore: 0, SpaceAfter: 0, ExplicitSpaceBefore: true, ExplicitSpaceAfter: true, SnapToGrid: &falseVal},
		}}
	}
	if bg := ooxPaintPrimaryColor(card.fill); bg != nil {
		cell.Shading = bg
		if card.fill != nil && card.fill.Kind != ooxgo.ScenePaintSolid {
			cp := *card.fill
			cell.ShadingPaint = &cp
		}
	}
	var borders [6]*ooxgo.SceneStroke
	var expB [6]bool
	var bStyles [6]string
	if card.stroke != nil {
		cp := *card.stroke
		cell.Borders = [4]*ooxgo.SceneStroke{&cp, &cp, &cp, &cp}
		cell.ExplicitBorders = [4]bool{true, true, true, true}
		borders = [6]*ooxgo.SceneStroke{&cp, &cp, &cp, &cp, nil, nil}
		expB = [6]bool{true, true, true, true, true, true}
		bStyles = [6]string{"", "", "", "", "none", "none"}
	} else {
		cell.ExplicitBorders = [4]bool{true, true, true, true}
		cell.BorderStyles = [4]string{"none", "none", "none", "none"}
		expB = [6]bool{true, true, true, true, true, true}
		bStyles = [6]string{"none", "none", "none", "none", "none", "none"}
	}
	return ooxgo.WordTable{
		ColWidths:       []float64{w},
		Align:           align,
		Indent:          indent,
		Width:           w,
		WidthType:       "dxa",
		HasLayout:       true,
		LayoutFixed:     true,
		Borders:         borders,
		ExplicitBorders: expB,
		BorderStyles:    bStyles,
		Rows: []ooxgo.WordTableRow{{
			CantSplit: true,
			Cells:     []ooxgo.WordTableCell{cell},
		}},
	}
}

// ooxTryMergeCrossPageParagraph 在连续正文页之间检测未完结末段与下一页顶格首段并执行自然拼接
// 入参: prevBlocks 上一页所在节的块列表, nextBlocks 本页新生成的块列表, bodySize 正文字号pt
// 返回: []ooxgo.WordBlock 拼接后的剩余本页块列表
func ooxTryMergeCrossPageParagraph(prevBlocks *[]ooxgo.WordBlock, nextBlocks []ooxgo.WordBlock, bodySize float64) []ooxgo.WordBlock {
	if prevBlocks == nil || len(*prevBlocks) == 0 || len(nextBlocks) == 0 {
		return nextBlocks
	}
	lastBlk := &(*prevBlocks)[len(*prevBlocks)-1]
	firstBlk := &nextBlocks[0]
	if lastBlk.Kind != "paragraph" || lastBlk.Paragraph == nil || firstBlk.Kind != "paragraph" || firstBlk.Paragraph == nil {
		return nextBlocks
	}
	pPrev := lastBlk.Paragraph
	pNext := firstBlk.Paragraph
	if pPrev.OutlineLevel > 0 || pNext.OutlineLevel > 0 || pNext.PageBreakBefore || pNext.ListLabel != "" || pNext.FirstLine > max(bodySize*0.8, 8.0) {
		return nextBlocks
	}
	if (pPrev.Align != "left" && pPrev.Align != "justify") || (pNext.Align != "left" && pNext.Align != "justify") {
		return nextBlocks
	}
	if len(pPrev.Runs) == 0 || len(pNext.Runs) == 0 {
		return nextBlocks
	}
	var prevLastRun, nextFirstRun *ooxgo.WordRun
	for i := len(pPrev.Runs) - 1; i >= 0; i-- {
		if pPrev.Runs[i].Image != nil || pPrev.Runs[i].Shape != nil {
			return nextBlocks
		}
		if strings.TrimSpace(pPrev.Runs[i].Text) != "" {
			prevLastRun = &pPrev.Runs[i]
			break
		}
	}
	for i := range pNext.Runs {
		if pNext.Runs[i].Image != nil || pNext.Runs[i].Shape != nil {
			return nextBlocks
		}
		if strings.TrimSpace(pNext.Runs[i].Text) != "" {
			nextFirstRun = &pNext.Runs[i]
			break
		}
	}
	if prevLastRun == nil || nextFirstRun == nil {
		return nextBlocks
	}
	if math.Abs(prevLastRun.FontSize-nextFirstRun.FontSize) > 1.0 || prevLastRun.Bold != nextFirstRun.Bold {
		return nextBlocks
	}
	prevTrim := strings.TrimSpace(prevLastRun.Text)
	lastR, _ := utf8.DecodeLastRuneInString(prevTrim)
	switch lastR {
	case '。', '！', '？', '：', '；', '.', '!', '?', ':', ';':
		return nextBlocks
	}
	firstR, _ := utf8.DecodeRuneInString(strings.TrimSpace(nextFirstRun.Text))
	if lastR < 128 && firstR < 128 && lastR != '-' && lastR != '/' && !strings.HasSuffix(prevLastRun.Text, " ") && !strings.HasPrefix(nextFirstRun.Text, " ") {
		nextFirstRun.Text = " " + nextFirstRun.Text
	}
	pPrev.Runs = append(pPrev.Runs, pNext.Runs...)
	for _, bm := range pNext.Bookmarks {
		if !slices.Contains(pPrev.Bookmarks, bm) {
			pPrev.Bookmarks = append(pPrev.Bookmarks, bm)
		}
	}
	for _, cid := range pNext.CommentIDs {
		if !slices.Contains(pPrev.CommentIDs, cid) {
			pPrev.CommentIDs = append(pPrev.CommentIDs, cid)
		}
	}
	return nextBlocks[1:]
}

// ooxSelectMajoritySlideSize 按多数页面尺寸量化桶选定异形页演示文稿基准宽高
// 入参: sizes 各页物理尺寸[宽,高]pt切片
// 返回: float64 基准宽度pt, float64 基准高度pt
func ooxSelectMajoritySlideSize(sizes [][2]float64) (float64, float64) {
	if len(sizes) == 0 {
		return ooxDefaultWidthPt, ooxDefaultHeightPt
	}
	type sizeBucket struct {
		w, h int
	}
	type bucketStat struct {
		count   int
		first   int
		sampleW float64
		sampleH float64
	}
	stats := make(map[sizeBucket]*bucketStat, len(sizes))
	var order []sizeBucket
	for idx, sz := range sizes {
		w, h := sz[0], sz[1]
		if !finite(w) || !finite(h) || w <= 0 || h <= 0 {
			w, h = ooxDefaultWidthPt, ooxDefaultHeightPt
		}
		key := sizeBucket{w: int(math.Round(w / 2.0)), h: int(math.Round(h / 2.0))}
		st := stats[key]
		if st == nil {
			st = &bucketStat{first: idx, sampleW: w, sampleH: h}
			stats[key] = st
			order = append(order, key)
		}
		st.count++
	}
	var best *bucketStat
	for _, key := range order {
		st := stats[key]
		if best == nil || st.count > best.count {
			best = st
		}
	}
	if best == nil {
		return ooxDefaultWidthPt, ooxDefaultHeightPt
	}
	return max(best.sampleW, 72.0), max(best.sampleH, 72.0)
}

// ooxPathHasUnsupportedSVG 判断路径集合是否包含无法直接通过标准矢量SVG无损表达的画刷类型
// 入参: paths 路径集合
// 返回: bool 是否含不可SVG矢量表达画刷
func ooxPathHasUnsupportedSVG(paths []ooxExtractedPath) bool {
	isUnsupported := func(paint *ooxgo.ScenePaint) bool {
		if paint == nil {
			return false
		}
		switch paint.Kind {
		case ooxgo.ScenePaintPattern, ooxgo.ScenePaintImage, ooxgo.ScenePaintPathGradient, ooxgo.ScenePaintSweep:
			return true
		}
		return false
	}
	for _, p := range paths {
		if isUnsupported(p.fill) {
			return true
		}
		if p.stroke != nil && isUnsupported(&p.stroke.Paint) {
			return true
		}
	}
	return false
}

// ooxFormatSVGColor 将非预乘颜色转换为SVG十六进制RGB字符串与不透明度
// 入参: c 颜色值
// 返回: string 十六进制颜色串, float64 不透明度(0至1)
func ooxFormatSVGColor(c gfxgo.Color) (string, float64) {
	r := clampUnitByte(float64(c.R))
	g := clampUnitByte(float64(c.G))
	b := clampUnitByte(float64(c.B))
	return fmt.Sprintf("#%02x%02x%02x", r, g, b), min(max(float64(c.A), 0.0), 1.0)
}

// ooxPrefixSVGDefsIDs 为SVG片段内所有id属性及url(#...)/href="#..."/xlink:href="#..."引用添加唯一前缀，避免HTML5多内联SVG全局ID串扰
// 入参: raw 原始SVG字节, prefix 唯一ID前缀
// 返回: []byte 重写ID后的SVG字节
func ooxPrefixSVGDefsIDs(raw []byte, prefix string) []byte {
	if len(raw) == 0 || prefix == "" {
		return raw
	}
	s := string(raw)
	seen := make(map[string]bool)
	var ids []string
	pos := 0
	for {
		idx := strings.Index(s[pos:], `id="`)
		if idx < 0 {
			break
		}
		start := pos + idx + 4
		if start > 4 {
			prev := s[start-5]
			if prev != ' ' && prev != '\t' && prev != '\n' && prev != '\r' {
				pos = start
				continue
			}
		}
		endRel := strings.IndexByte(s[start:], '"')
		if endRel < 0 {
			break
		}
		id := s[start : start+endRel]
		pos = start + endRel + 1
		if id == "" || strings.HasPrefix(id, prefix) || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return raw
	}
	pairs := make([]string, 0, len(ids)*8)
	for _, id := range ids {
		nid := prefix + id
		pairs = append(pairs,
			`id="`+id+`"`, `id="`+nid+`"`,
			`url(#`+id+`)`, `url(#`+nid+`)`,
			`href="#`+id+`"`, `href="#`+nid+`"`,
			`xlink:href="#`+id+`"`, `xlink:href="#`+nid+`"`,
		)
	}
	return []byte(strings.NewReplacer(pairs...).Replace(s))
}

// ooxSceneToSVG 将录制完成的矢量gfxgo.Scene平移至局部原点并序列化为轻量化标准SVG字节，必要时附带框内文字元素
// 入参: ctx 取消上下文, scene 已录制矢量场景, rBounds 局部裁剪包围盒pt, fallbackTexts 可选未转轮廓的框内文本切片
// 返回: []byte SVG文档字节, bool 是否成功序列化
func ooxSceneToSVG(ctx context.Context, scene *gfxgo.Scene, rBounds gfxgo.Rect, fallbackTexts []ooxExtractedText) ([]byte, bool) {
	return ooxSceneToSVGWithIDPrefix(ctx, scene, rBounds, fallbackTexts, "")
}

// ooxSceneToSVGWithIDPrefix 将矢量gfxgo.Scene序列化为标准SVG并按需为内部定义ID添加唯一前缀
// 入参: ctx 取消上下文, scene 已录制矢量场景, rBounds 局部裁剪包围盒pt, fallbackTexts 可选框内文本切片, idPrefix 可选ID前缀
// 返回: []byte SVG文档字节, bool 是否成功序列化
func ooxSceneToSVGWithIDPrefix(ctx context.Context, scene *gfxgo.Scene, rBounds gfxgo.Rect, fallbackTexts []ooxExtractedText, idPrefix string) ([]byte, bool) {
	if scene == nil || rBounds.Empty() || rBounds.Width() < 1.0 || rBounds.Height() < 1.0 {
		return nil, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rec := gfxgo.NewRecorder()
	rec.DrawScene(scene, gfxgo.Translate(-rBounds.Min.X, -rBounds.Min.Y), 1.0)
	shifted := rec.Finish()
	var buf bytes.Buffer
	if err := svg.Encode(ctx, shifted, &buf, svg.EncodeOptions{
		Width:     rBounds.Width(),
		Height:    rBounds.Height(),
		Unit:      "pt",
		Precision: 2,
	}); err != nil || buf.Len() == 0 {
		return nil, false
	}
	out := buf.Bytes()
	if idPrefix != "" {
		out = ooxPrefixSVGDefsIDs(out, idPrefix)
	}
	if len(fallbackTexts) > 0 {
		idx := bytes.LastIndex(out, []byte("</svg>"))
		if idx > 0 {
			var tb bytes.Buffer
			tb.Write(out[:idx])
			for _, tx := range fallbackTexts {
				txt := strings.TrimSpace(tx.text)
				if txt == "" {
					continue
				}
				x := tx.bounds.Min.X - rBounds.Min.X
				y := tx.baselineY - rBounds.Min.Y
				if tx.baselineY <= 0 {
					y = tx.bounds.Max.Y - rBounds.Min.Y - max(tx.fontSize*0.18, 1.0)
				}
				fs := max(tx.fontSize, 5.0)
				fam := tx.fontFamily
				if fam == "" {
					fam = "sans-serif"
				}
				hexClr, op := ooxFormatSVGColor(tx.color)
				tb.WriteString(`<text x="`)
				tb.WriteString(strconv.FormatFloat(x, 'f', 2, 64))
				tb.WriteString(`" y="`)
				tb.WriteString(strconv.FormatFloat(y, 'f', 2, 64))
				tb.WriteString(`" font-family="`)
				_ = xml.EscapeText(&tb, []byte(fam))
				tb.WriteString(`" font-size="`)
				tb.WriteString(strconv.FormatFloat(fs, 'f', 2, 64))
				tb.WriteString(`" fill="`)
				tb.WriteString(hexClr)
				tb.WriteByte('"')
				if op < 0.995 {
					tb.WriteString(` fill-opacity="`)
					tb.WriteString(strconv.FormatFloat(op, 'f', 2, 64))
					tb.WriteByte('"')
				}
				if tx.bold {
					tb.WriteString(` font-weight="bold"`)
				}
				if tx.italic {
					tb.WriteString(` font-style="italic"`)
				}
				tb.WriteByte('>')
				_ = xml.EscapeText(&tb, []byte(txt))
				tb.WriteString(`</text>`)
			}
			tb.Write(out[idx:])
			out = tb.Bytes()
		}
	}
	return out, true
}

// ooxIsMathTokenText 判断短文本是否适合作为结构化数学公式的分子、分母、被开方数或运算符片段
// 入参: s 文本内容
// 返回: bool 是否为合法数学短项
func ooxIsMathTokenText(s string) bool {
	tr := strings.TrimSpace(s)
	if tr == "" {
		return false
	}
	rc := utf8.RuneCountInString(tr)
	if rc > 32 {
		return false
	}
	cjk := 0
	for _, r := range tr {
		if ooxIsCJKRune(r) {
			cjk++
		}
		if r == '。' || r == '，' || r == '；' || r == '？' || r == '！' {
			return false
		}
	}
	return cjk == 0 || (cjk <= 2 && rc <= 8)
}

// ooxContainsMathSignal 判断文本是否包含明确数学运算符、希腊字母或专用数学符号
// 入参: s 文本内容
// 返回: bool 是否含数学符号特征
func ooxContainsMathSignal(s string) bool {
	for _, r := range s {
		switch {
		case strings.ContainsRune("=±×÷∑∫∏∞≤≥≠≈√∂∇∝∈∉⊂⊃∪∩→←⇒⇔^_", r):
			return true
		case r >= 'α' && r <= 'ω', r >= 'Α' && r <= 'Ω':
			return true
		}
	}
	return false
}

// ooxComposeLinearMathExpr 将同一公式行内带上下标偏移的文本片段重组为标准线性数学表达式
// 入参: items 按X坐标有序排列的同公式行文本片段
// 返回: string 线性数学表达式, bool 是否包含有效上下标结构
func ooxComposeLinearMathExpr(items []ooxExtractedText) (string, bool) {
	if len(items) == 0 {
		return "", false
	}
	sorted := slices.Clone(items)
	slices.SortFunc(sorted, func(a, b ooxExtractedText) int {
		if a.bounds.Min.X != b.bounds.Min.X {
			return cmp.Compare(a.bounds.Min.X, b.bounds.Min.X)
		}
		return cmp.Compare(a.bounds.Min.Y, b.bounds.Min.Y)
	})
	mainFS := 0.0
	baseYSum := 0.0
	baseCnt := 0
	for _, it := range sorted {
		if it.fontSize > mainFS {
			mainFS = it.fontSize
		}
	}
	for _, it := range sorted {
		if it.fontSize >= mainFS*0.85 {
			by := it.baselineY
			if by <= 0 {
				by = it.bounds.Min.Y + it.bounds.Height()*0.80
			}
			baseYSum += by
			baseCnt++
		}
	}
	if mainFS <= 0 || baseCnt == 0 {
		return "", false
	}
	mainBaseY := baseYSum / float64(baseCnt)
	var sb strings.Builder
	hasScript := false
	for _, it := range sorted {
		tr := strings.TrimSpace(it.text)
		if tr == "" {
			continue
		}
		by := it.baselineY
		if by <= 0 {
			by = it.bounds.Min.Y + it.bounds.Height()*0.80
		}
		isSmall := it.fontSize <= mainFS*0.82 && utf8.RuneCountInString(tr) <= 8
		if isSmall && by < mainBaseY-mainFS*0.18 && sb.Len() > 0 {
			sb.WriteString("^{")
			sb.WriteString(tr)
			sb.WriteByte('}')
			hasScript = true
			continue
		}
		if isSmall && by > mainBaseY+mainFS*0.12 && sb.Len() > 0 {
			sb.WriteString("_{")
			sb.WriteString(tr)
			sb.WriteByte('}')
			hasScript = true
			continue
		}
		if sb.Len() > 0 && !strings.HasSuffix(sb.String(), " ") && !strings.HasPrefix(tr, " ") {
			lr, _ := utf8.DecodeLastRuneInString(sb.String())
			fr, _ := utf8.DecodeRuneInString(tr)
			if lr == '=' || fr == '=' || lr == '+' || fr == '+' || lr == '-' || fr == '-' {
				sb.WriteByte(' ')
			}
		}
		sb.WriteString(tr)
	}
	return strings.TrimSpace(sb.String()), hasScript
}

// ooxIsRadicalBarPath 判断矢量路径是否为开放的根号折线（含斜钩与顶部横杠，严格排除闭合矩形框）并返回上方横杠区间
// 入参: sp 候选矢量路径
// 返回: gfxgo.Rect 被开方区域预期包围盒, bool 是否为根号路径
func ooxIsRadicalBarPath(sp ooxExtractedPath) (gfxgo.Rect, bool) {
	if sp.isLine || (!sp.custom && (sp.preset == "rect" || sp.preset == "roundRect" || sp.preset == "ellipse")) || sp.bounds.Width() < 12.0 || sp.bounds.Height() < 8.0 || sp.bounds.Width() > 260.0 || sp.bounds.Height() > 80.0 || sp.path.Empty() {
		return gfxgo.Rect{}, false
	}
	var pts []gfxgo.Point
	for seg := range sp.path.Segments() {
		switch seg.Verb {
		case gfxgo.VerbMove, gfxgo.VerbLine:
			pts = append(pts, seg.P0)
		case gfxgo.VerbQuad, gfxgo.VerbCubic, gfxgo.VerbClose:
			return gfxgo.Rect{}, false
		}
	}
	if len(pts) < 4 || len(pts) > 8 {
		return gfxgo.Rect{}, false
	}
	if math.Hypot(pts[0].X-pts[len(pts)-1].X, pts[0].Y-pts[len(pts)-1].Y) <= 2.0 {
		return gfxgo.Rect{}, false
	}
	topY := sp.bounds.Min.Y
	barMinX, barMaxX := math.Inf(1), math.Inf(-1)
	hasTopBar := false
	hasHookDip := false
	hasDiagonal := false
	for i := 1; i < len(pts); i++ {
		p0, p1 := pts[i-1], pts[i]
		dx, dy := math.Abs(p1.X-p0.X), math.Abs(p1.Y-p0.Y)
		if math.Abs(p0.Y-topY) <= 2.5 && math.Abs(p1.Y-topY) <= 2.5 && dx >= sp.bounds.Width()*0.40 {
			barMinX = min(barMinX, min(p0.X, p1.X))
			barMaxX = max(barMaxX, max(p0.X, p1.X))
			hasTopBar = true
		}
		if dx >= 2.0 && dy >= 4.0 {
			hasDiagonal = true
		}
		if p0.Y >= sp.bounds.Max.Y-2.5 || p1.Y >= sp.bounds.Max.Y-2.5 {
			if min(p0.X, p1.X) <= sp.bounds.Min.X+sp.bounds.Width()*0.45 {
				hasHookDip = true
			}
		}
	}
	if !hasTopBar || !hasHookDip || !hasDiagonal || barMaxX <= barMinX+4.0 {
		return gfxgo.Rect{}, false
	}
	return gfxgo.Rect{Min: gfxgo.Pt(barMinX-2.0, topY), Max: gfxgo.Pt(barMaxX+2.0, sp.bounds.Max.Y+3.0)}, true
}

// ooxBuildValidatedMath 依据线性表达式生成经OMML序列化校验的ooxExtractedMath，失败返回false
// 入参: expr 线性数学表达式, bounds 公式包围盒pt, display 是否块级居中显示, order 图元顺序
// 返回: ooxExtractedMath 已校验公式对象, bool 是否有效
func ooxBuildValidatedMath(expr string, bounds gfxgo.Rect, display bool, order int) (ooxExtractedMath, bool) {
	tr := strings.TrimSpace(expr)
	if tr == "" || utf8.RuneCountInString(tr) > 96 {
		return ooxExtractedMath{}, false
	}
	mf := ooxgo.NewMathFormulaFromText(tr)
	if mf == nil {
		return ooxExtractedMath{}, false
	}
	raw, err := mf.MarshalXMLBytes()
	if err != nil || len(raw) == 0 {
		return ooxExtractedMath{}, false
	}
	return ooxExtractedMath{
		bounds:  bounds,
		expr:    tr,
		formula: mf,
		rawXML:  raw,
		display: display,
		order:   order,
	}, true
}

// ooxIsMathWordValid 检查数学片段中连续英文字母词是否符合变量或常见数学函数，避免误吞流程图节点标签
// 入参: s 候选数学片段
// 返回: bool 是否符合数学词法特征
func ooxIsMathWordValid(s string) bool {
	tr := strings.TrimSpace(s)
	if tr == "" {
		return false
	}
	var wordBuf [8]byte
	wordLen := 0
	flushWord := func() bool {
		if wordLen == 0 {
			return true
		}
		n := wordLen
		wordLen = 0
		if n <= 2 {
			return true
		}
		if n > 6 {
			return false
		}
		return ooxMathAllowedFuncs[string(wordBuf[:n])]
	}
	for i := 0; i < len(tr); i++ {
		c := tr[i]
		if c >= 'a' && c <= 'z' {
			if wordLen < len(wordBuf) {
				wordBuf[wordLen] = c
			}
			wordLen++
		} else if c >= 'A' && c <= 'Z' {
			if wordLen < len(wordBuf) {
				wordBuf[wordLen] = c + ('a' - 'A')
			}
			wordLen++
		} else if !flushWord() {
			return false
		}
	}
	return flushWord()
}

// ooxIsMathFontName 判断原始PDF或OFD字体名称是否属于典型数学专用字体家族
// 入参: raw 原始字体名称
// 返回: bool 是否具备数学字体语义特征
func ooxIsMathFontName(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if plus := strings.IndexByte(s, '+'); plus > 0 && plus <= 8 {
		allUpper := true
		for i := 0; i < plus; i++ {
			if s[i] < 'A' || s[i] > 'Z' {
				allUpper = false
				break
			}
		}
		if allUpper {
			s = s[plus+1:]
		}
	}
	up := strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(s, "-", " "), "_", " "))
	for _, pref := range []string{"CMMI", "CMSY", "CMEX", "MSAM", "MSBM", "EUFM", "EUSM", "LMMATH", "MT EXTRA", "MTEXTRA", "MATHTYPE", "STIX", "CAMBRIA MATH", "CAMBRIAMATH", "LATIN MODERN MATH", "XITS MATH", "ASANA MATH", "LIBERTINUS MATH", "DEJAVU MATH", "NOTO SANS MATH", "FIRA MATH", "TEX GYRE", "EUCLID MATH", "EUCLID SYMBOL", "SYMBOL"} {
		if strings.HasPrefix(up, pref) || strings.Contains(up, pref) {
			return true
		}
	}
	return strings.Contains(up, " MATH") || strings.HasSuffix(up, "MATH")
}

// ooxEscapeOMMLText 按XML规则转义OMML文本节点内容
// 入参: s 原始文本
// 返回: string XML转义后文本
func ooxEscapeOMMLText(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

// ooxWrapOMMLRun 将纯文本包装为标准OMML文本Run节点
// 入参: s 文本内容
// 返回: string OMML文本Run的XML片段
func ooxWrapOMMLRun(s string) string {
	tr := strings.TrimSpace(s)
	if tr == "" {
		return ""
	}
	return `<m:r><m:t>` + ooxEscapeOMMLText(tr) + `</m:t></m:r>`
}

// ooxStripOMMLWrapper 剥离oMath外层标签返回可嵌套子表达式XML
// 入参: raw 完整oMath XML字节
// 返回: string 内部OMML元素XML片段
func ooxStripOMMLWrapper(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	start := strings.IndexByte(s, '>')
	end := strings.LastIndex(s, "</m:oMath>")
	if start >= 0 && end > start {
		return strings.TrimSpace(s[start+1 : end])
	}
	return ""
}

// ooxExprToOMMLInner 将线性或LaTeX数学表达式转为可嵌套的OMML内部XML片段
// 入参: expr 数学表达式
// 返回: string 可嵌套OMML内部XML片段
func ooxExprToOMMLInner(expr string) string {
	tr := strings.TrimSpace(expr)
	if tr == "" {
		return ""
	}
	if strings.ContainsRune(tr, '√') {
		tr = ooxRewriteRadicalExpr(tr)
	}
	if mf := ooxgo.NewMathFormulaFromText(tr); mf != nil {
		if raw, err := mf.MarshalXMLBytes(); err == nil && len(raw) > 0 {
			if inner := ooxStripOMMLWrapper(raw); inner != "" {
				return inner
			}
		}
	}
	return ooxWrapOMMLRun(tr)
}

// ooxBuildValidatedOMML 依据内部OMML元素XML构造经ParseOMML校验的ooxExtractedMath
// 入参: innerXML 内部OMML元素XML, bounds 公式包围盒pt, display 是否块级显示, order 图元顺序
// 返回: ooxExtractedMath 已校验公式对象, bool 是否有效
func ooxBuildValidatedOMML(innerXML string, bounds gfxgo.Rect, display bool, order int) (ooxExtractedMath, bool) {
	inner := strings.TrimSpace(innerXML)
	if inner == "" {
		return ooxExtractedMath{}, false
	}
	full := []byte(`<m:oMath xmlns:m="http://schemas.openxmlformats.org/officeDocument/2006/math">` + inner + `</m:oMath>`)
	mf, err := ooxgo.ParseOMML(full)
	if err != nil || mf == nil {
		return ooxExtractedMath{}, false
	}
	raw, err := mf.MarshalXMLBytes()
	if err != nil || len(raw) == 0 {
		return ooxExtractedMath{}, false
	}
	return ooxExtractedMath{
		bounds:  bounds,
		expr:    mf.PlainText(),
		formula: mf,
		rawXML:  raw,
		display: display,
		order:   order,
	}, true
}

// ooxIsLargeMathDelimiterPath 检测窄高矢量路径是否为矩阵或分段函数定界括号并返回括号字符
// 入参: sp 候选矢量路径
// 返回: string 定界符字符("{"/"["/"]"/"("/")"), bool 是否为大型定界括号
func ooxIsLargeMathDelimiterPath(sp ooxExtractedPath) (string, bool) {
	bw, bh := sp.bounds.Width(), sp.bounds.Height()
	if bh < 22.0 || bh > 220.0 || bw < 2.0 || bw > 22.0 || bh < bw*1.8 || sp.path.Empty() {
		return "", false
	}
	var pts []gfxgo.Point
	hasCurve := false
	for seg := range sp.path.Segments() {
		switch seg.Verb {
		case gfxgo.VerbMove, gfxgo.VerbLine:
			pts = append(pts, seg.P0)
		case gfxgo.VerbQuad:
			hasCurve = true
			pts = append(pts, seg.P1)
		case gfxgo.VerbCubic:
			hasCurve = true
			pts = append(pts, seg.P2)
		}
	}
	if len(pts) < 4 {
		return "", false
	}
	midY := sp.bounds.Center().Y
	topMinX, topMaxX := math.Inf(1), math.Inf(-1)
	midMinX, midMaxX := math.Inf(1), math.Inf(-1)
	botMinX, botMaxX := math.Inf(1), math.Inf(-1)
	for _, pt := range pts {
		if pt.Y <= sp.bounds.Min.Y+bh*0.20 {
			topMinX = min(topMinX, pt.X)
			topMaxX = max(topMaxX, pt.X)
		} else if math.Abs(pt.Y-midY) <= bh*0.22 {
			midMinX = min(midMinX, pt.X)
			midMaxX = max(midMaxX, pt.X)
		} else if pt.Y >= sp.bounds.Max.Y-bh*0.20 {
			botMinX = min(botMinX, pt.X)
			botMaxX = max(botMaxX, pt.X)
		}
	}
	if !finite(topMinX) || !finite(botMinX) {
		return "", false
	}
	if hasCurve && finite(midMinX) {
		if midMinX <= sp.bounds.Min.X+bw*0.25 && topMaxX >= sp.bounds.Max.X-bw*0.30 && botMaxX >= sp.bounds.Max.X-bw*0.30 {
			return "{", true
		}
		if midMaxX >= sp.bounds.Max.X-bw*0.25 && topMinX <= sp.bounds.Min.X+bw*0.30 && botMinX <= sp.bounds.Min.X+bw*0.30 {
			return "}", true
		}
	}
	if !hasCurve && len(pts) <= 6 {
		leftSpine := 0
		rightSpine := 0
		for _, pt := range pts {
			if pt.X <= sp.bounds.Min.X+bw*0.25 {
				leftSpine++
			}
			if pt.X >= sp.bounds.Max.X-bw*0.25 {
				rightSpine++
			}
		}
		if leftSpine >= 2 && topMaxX >= sp.bounds.Max.X-bw*0.25 && botMaxX >= sp.bounds.Max.X-bw*0.25 {
			return "[", true
		}
		if rightSpine >= 2 && topMinX <= sp.bounds.Min.X+bw*0.25 && botMinX <= sp.bounds.Min.X+bw*0.25 {
			return "]", true
		}
	}
	return "", false
}

// ooxDetectMathFormulas 从页面正文与矢量路径识别块级与行内OMML公式（支持嵌套分式与根号、大型算子上下限、矩阵、大括号分段函数及数学字体提示）
// 入参: bodyTexts 页面正文文本, shapes 页面候选矢量路径, contentW 页面版心宽度pt
// 返回: []ooxExtractedMath 识别出的原生公式列表, map[int]bool 被公式吸收的文本order集, map[int]bool 被公式吸收的路径下标集
func ooxDetectMathFormulas(bodyTexts []ooxExtractedText, shapes []ooxExtractedPath, contentW float64) ([]ooxExtractedMath, map[int]bool, map[int]bool) {
	return ooxDetectMathFormulasWithValidator(bodyTexts, shapes, contentW, ooxBuildValidatedOMML)
}

// ooxDetectMathFormulasWithValidator 使用可注入的OMML校验器识别页面公式并确保校验失败时零副作用回滚占用集
// 入参: bodyTexts 页面正文文本, shapes 页面候选矢量路径, contentW 页面版心宽度pt, validateOMML OMML构建校验函数
// 返回: []ooxExtractedMath 识别出的原生公式列表, map[int]bool 被公式吸收的文本order集, map[int]bool 被公式吸收的路径下标集
func ooxDetectMathFormulasWithValidator(bodyTexts []ooxExtractedText, shapes []ooxExtractedPath, contentW float64, validateOMML func(string, gfxgo.Rect, bool, int) (ooxExtractedMath, bool)) ([]ooxExtractedMath, map[int]bool, map[int]bool) {
	if validateOMML == nil {
		validateOMML = ooxBuildValidatedOMML
	}
	if len(bodyTexts) == 0 {
		return nil, nil, nil
	}
	usedText := make(map[int]bool)
	usedShape := make(map[int]bool)
	candText := make(map[int]bool)
	candShape := make(map[int]bool)
	var formulas []ooxExtractedMath
	maxFracW := max(min(contentW*0.52, 240.0), 80.0)
	isDelimShape := make([]bool, len(shapes))
	delimShapeChr := make([]string, len(shapes))
	isRadShape := make([]bool, len(shapes))
	radShapeRect := make([]gfxgo.Rect, len(shapes))
	isHorizRuleShape := make([]bool, len(shapes))
	var boxRects []gfxgo.Rect
	type diagEntry struct {
		idx    int
		bounds gfxgo.Rect
	}
	var diagShapes []diagEntry
	for si, sp := range shapes {
		if chr, ok := ooxIsLargeMathDelimiterPath(sp); ok {
			isDelimShape[si] = true
			delimShapeChr[si] = chr
		}
		if rRect, ok := ooxIsRadicalBarPath(sp); ok {
			isRadShape[si] = true
			radShapeRect[si] = rRect
		}
		if ooxIsHorizontalRule(sp, 6.0) {
			isHorizRuleShape[si] = true
		}
		if !isHorizRuleShape[si] && !isRadShape[si] && !isDelimShape[si] {
			diagShapes = append(diagShapes, diagEntry{idx: si, bounds: sp.bounds})
		}
		if !sp.isLine && sp.bounds.Width() >= 12.0 && sp.bounds.Height() >= 10.0 && (sp.stroke != nil || sp.fill != nil) && !isDelimShape[si] && !isRadShape[si] {
			boxRects = append(boxRects, gfxgo.Rect{Min: gfxgo.Pt(sp.bounds.Min.X-2.0, sp.bounds.Min.Y-2.0), Max: gfxgo.Pt(sp.bounds.Max.X+2.0, sp.bounds.Max.Y+2.0)})
		}
	}
	slices.SortFunc(boxRects, func(a, b gfxgo.Rect) int { return cmp.Compare(a.Min.X, b.Min.X) })
	slices.SortFunc(diagShapes, func(a, b diagEntry) int { return cmp.Compare(a.bounds.Min.X, b.bounds.Min.X) })
	textInsideBox := func(b gfxgo.Rect) bool {
		if len(boxRects) == 0 {
			return false
		}
		cx, cy := b.Center().X, b.Center().Y
		for _, exp := range boxRects {
			if exp.Min.X > cx {
				break
			}
			if cx <= exp.Max.X && cy >= exp.Min.Y && cy <= exp.Max.Y {
				return true
			}
		}
		return false
	}
	barConnectedToDiagram := func(idx int, bar gfxgo.Rect) bool {
		if len(diagShapes) == 0 {
			return false
		}
		exp := gfxgo.Rect{Min: gfxgo.Pt(bar.Min.X-3.0, bar.Min.Y-3.0), Max: gfxgo.Pt(bar.Max.X+3.0, bar.Max.Y+3.0)}
		for _, other := range diagShapes {
			if other.bounds.Min.X > exp.Max.X {
				break
			}
			if other.idx == idx || other.bounds.Max.X < exp.Min.X || other.bounds.Max.Y < exp.Min.Y || other.bounds.Min.Y > exp.Max.Y {
				continue
			}
			if !exp.Intersect(other.bounds).Empty() {
				return true
			}
		}
		return false
	}
	type mathUnit struct {
		bounds   gfxgo.Rect
		innerXML string
		order    int
		textOrds []int
		shapes   []int
		absorbed bool
		isBlock  bool
	}
	var units []*mathUnit
	type structCand struct {
		isFrac   bool
		shapeIdx int
		area     float64
		rect     gfxgo.Rect
	}
	var structCands []structCand
	for si, sp := range shapes {
		if isHorizRuleShape[si] && sp.bounds.Width() >= 8.0 && sp.bounds.Width() <= maxFracW && sp.bounds.Height() <= 3.5 && !barConnectedToDiagram(si, sp.bounds) {
			structCands = append(structCands, structCand{
				isFrac:   true,
				shapeIdx: si,
				area:     sp.bounds.Width() * max(sp.bounds.Height(), 1.0),
				rect:     sp.bounds,
			})
			continue
		}
		if isRadShape[si] {
			radRect := radShapeRect[si]
			structCands = append(structCands, structCand{
				isFrac:   false,
				shapeIdx: si,
				area:     radRect.Width() * radRect.Height(),
				rect:     radRect,
			})
		}
	}
	slices.SortFunc(structCands, func(a, b structCand) int {
		if a.area != b.area {
			return cmp.Compare(a.area, b.area)
		}
		return cmp.Compare(a.shapeIdx, b.shapeIdx)
	})
	composeMixInner := func(texts []ooxExtractedText, subUnits []*mathUnit) string {
		if len(subUnits) == 0 {
			expr, _ := ooxComposeLinearMathExpr(texts)
			return ooxExprToOMMLInner(expr)
		}
		type piece struct {
			minX     float64
			innerXML string
			text     *ooxExtractedText
		}
		pieces := make([]piece, 0, len(texts)+len(subUnits))
		for i := range texts {
			cp := texts[i]
			pieces = append(pieces, piece{minX: cp.bounds.Min.X, text: &cp})
		}
		for _, u := range subUnits {
			pieces = append(pieces, piece{minX: u.bounds.Min.X, innerXML: u.innerXML})
		}
		slices.SortFunc(pieces, func(a, b piece) int { return cmp.Compare(a.minX, b.minX) })
		var sb strings.Builder
		var runTexts []ooxExtractedText
		flushTexts := func() {
			if len(runTexts) > 0 {
				expr, _ := ooxComposeLinearMathExpr(runTexts)
				sb.WriteString(ooxExprToOMMLInner(expr))
				runTexts = runTexts[:0]
			}
		}
		for _, pc := range pieces {
			if pc.text != nil {
				runTexts = append(runTexts, *pc.text)
			} else {
				flushTexts()
				sb.WriteString(pc.innerXML)
			}
		}
		flushTexts()
		return sb.String()
	}
	for _, sc := range structCands {
		si := sc.shapeIdx
		if candShape[si] {
			continue
		}
		sp := shapes[si]
		if sc.isFrac {
			bw := sp.bounds.Width()
			barY := sp.bounds.Center().Y
			var numTexts, denTexts []ooxExtractedText
			var numUnits, denUnits []*mathUnit
			for _, u := range units {
				if u.absorbed {
					continue
				}
				hOv := min(u.bounds.Max.X, sp.bounds.Max.X+4.0) - max(u.bounds.Min.X, sp.bounds.Min.X-4.0)
				if hOv < min(u.bounds.Width(), bw)*0.40 {
					continue
				}
				if u.bounds.Max.Y <= barY+3.0 && barY-u.bounds.Max.Y <= 26.0 {
					numUnits = append(numUnits, u)
				} else if u.bounds.Min.Y >= barY-3.0 && u.bounds.Min.Y-barY <= 26.0 {
					denUnits = append(denUnits, u)
				}
			}
			for _, tx := range bodyTexts {
				if tx.bounds.Height() > 26.0 || tx.bounds.Max.X < sp.bounds.Min.X-3.0 || tx.bounds.Min.X > sp.bounds.Max.X+3.0 {
					continue
				}
				isAbove := tx.bounds.Max.Y <= barY+2.5 && barY-tx.bounds.Max.Y <= 20.0
				isBelow := !isAbove && tx.bounds.Min.Y >= barY-2.5 && tx.bounds.Min.Y-barY <= 20.0
				if !isAbove && !isBelow {
					continue
				}
				hOv := min(tx.bounds.Max.X, sp.bounds.Max.X+3.0) - max(tx.bounds.Min.X, sp.bounds.Min.X-3.0)
				if hOv < min(tx.bounds.Width(), bw)*0.40 {
					continue
				}
				if candText[tx.order] || math.Abs(tx.rotation) > 2.0 || !ooxIsMathTokenText(tx.text) || textInsideBox(tx.bounds) {
					continue
				}
				if isAbove {
					numTexts = append(numTexts, tx)
				} else {
					denTexts = append(denTexts, tx)
				}
			}
			if (len(numTexts) == 0 && len(numUnits) == 0) || (len(denTexts) == 0 && len(denUnits) == 0) {
				continue
			}
			if len(numTexts) > 0 {
				numExpr, _ := ooxComposeLinearMathExpr(numTexts)
				if !ooxIsMathTokenText(numExpr) || !ooxIsMathWordValid(numExpr) {
					continue
				}
			}
			if len(denTexts) > 0 {
				denExpr, _ := ooxComposeLinearMathExpr(denTexts)
				if !ooxIsMathTokenText(denExpr) || !ooxIsMathWordValid(denExpr) {
					continue
				}
			}
			var numBox, denBox gfxgo.Rect
			hasNum, hasDen := false, false
			for _, it := range numTexts {
				if !hasNum {
					numBox, hasNum = it.bounds, true
				} else {
					numBox = numBox.Union(it.bounds)
				}
			}
			for _, u := range numUnits {
				if !hasNum {
					numBox, hasNum = u.bounds, true
				} else {
					numBox = numBox.Union(u.bounds)
				}
			}
			for _, it := range denTexts {
				if !hasDen {
					denBox, hasDen = it.bounds, true
				} else {
					denBox = denBox.Union(it.bounds)
				}
			}
			for _, u := range denUnits {
				if !hasDen {
					denBox, hasDen = u.bounds, true
				} else {
					denBox = denBox.Union(u.bounds)
				}
			}
			if bw > max(numBox.Width(), denBox.Width())*2.6+24.0 {
				continue
			}
			numInner := composeMixInner(numTexts, numUnits)
			denInner := composeMixInner(denTexts, denUnits)
			if numInner == "" || denInner == "" {
				continue
			}
			fb := sp.bounds.Union(numBox).Union(denBox)
			minOrd := sp.order
			var ords []int
			shIdxs := []int{si}
			for _, it := range numTexts {
				candText[it.order] = true
				ords = append(ords, it.order)
				minOrd = min(minOrd, it.order)
			}
			for _, it := range denTexts {
				candText[it.order] = true
				ords = append(ords, it.order)
				minOrd = min(minOrd, it.order)
			}
			for _, u := range numUnits {
				u.absorbed = true
				ords = append(ords, u.textOrds...)
				shIdxs = append(shIdxs, u.shapes...)
				minOrd = min(minOrd, u.order)
			}
			for _, u := range denUnits {
				u.absorbed = true
				ords = append(ords, u.textOrds...)
				shIdxs = append(shIdxs, u.shapes...)
				minOrd = min(minOrd, u.order)
			}
			candShape[si] = true
			units = append(units, &mathUnit{
				bounds:   fb,
				innerXML: `<m:f><m:num>` + numInner + `</m:num><m:den>` + denInner + `</m:den></m:f>`,
				order:    minOrd,
				textOrds: ords,
				shapes:   shIdxs,
			})
		} else {
			radRect := sc.rect
			var innerTexts []ooxExtractedText
			var innerUnits []*mathUnit
			for _, u := range units {
				if u.absorbed {
					continue
				}
				if ooxBoxCenterInRect(u.bounds, radRect) {
					innerUnits = append(innerUnits, u)
				}
			}
			var degText *ooxExtractedText
			for i := range bodyTexts {
				tx := bodyTexts[i]
				if candText[tx.order] || math.Abs(tx.rotation) > 2.0 || !ooxIsMathTokenText(tx.text) {
					continue
				}
				if ooxBoxCenterInRect(tx.bounds, radRect) {
					innerTexts = append(innerTexts, tx)
					continue
				}
				tr := strings.TrimSpace(tx.text)
				if degText == nil && utf8.RuneCountInString(tr) <= 3 && tx.bounds.Max.X <= sp.bounds.Min.X+sp.bounds.Width()*0.38 && tx.bounds.Min.X >= sp.bounds.Min.X-12.0 && tx.bounds.Min.Y >= sp.bounds.Min.Y-8.0 && tx.bounds.Max.Y <= sp.bounds.Center().Y+2.0 {
					cp := tx
					degText = &cp
				}
			}
			if len(innerTexts) == 0 && len(innerUnits) == 0 {
				continue
			}
			if len(innerTexts) > 0 {
				radExpr, _ := ooxComposeLinearMathExpr(innerTexts)
				if !ooxIsMathTokenText(radExpr) || !ooxIsMathWordValid(radExpr) {
					continue
				}
			}
			bodyInner := composeMixInner(innerTexts, innerUnits)
			if bodyInner == "" {
				continue
			}
			rb := sp.bounds
			minOrd := sp.order
			var ords []int
			shIdxs := []int{si}
			for _, it := range innerTexts {
				candText[it.order] = true
				ords = append(ords, it.order)
				rb = rb.Union(it.bounds)
				minOrd = min(minOrd, it.order)
			}
			for _, u := range innerUnits {
				u.absorbed = true
				ords = append(ords, u.textOrds...)
				shIdxs = append(shIdxs, u.shapes...)
				rb = rb.Union(u.bounds)
				minOrd = min(minOrd, u.order)
			}
			radXML := `<m:rad><m:radPr><m:degHide m:val="1"/></m:radPr><m:deg/><m:e>` + bodyInner + `</m:e></m:rad>`
			if degText != nil {
				candText[degText.order] = true
				ords = append(ords, degText.order)
				rb = rb.Union(degText.bounds)
				minOrd = min(minOrd, degText.order)
				radXML = `<m:rad><m:deg>` + ooxExprToOMMLInner(degText.text) + `</m:deg><m:e>` + bodyInner + `</m:e></m:rad>`
			}
			candShape[si] = true
			units = append(units, &mathUnit{
				bounds:   rb,
				innerXML: radXML,
				order:    minOrd,
				textOrds: ords,
				shapes:   shIdxs,
			})
		}
	}
	isNaryToken := func(s string) (string, bool) {
		tr := strings.TrimSpace(s)
		switch tr {
		case "∑", "∫", "∏", "∮":
			return tr, true
		case "lim":
			return "lim", true
		}
		return "", false
	}
	for _, tx := range bodyTexts {
		if candText[tx.order] || math.Abs(tx.rotation) > 2.0 {
			continue
		}
		opChr, okOp := isNaryToken(tx.text)
		if !okOp {
			continue
		}
		opBox := tx.bounds
		var subTexts, supTexts []ooxExtractedText
		for _, cand := range bodyTexts {
			if candText[cand.order] || cand.order == tx.order || math.Abs(cand.rotation) > 2.0 || !ooxIsMathTokenText(cand.text) || !ooxIsMathWordValid(cand.text) {
				continue
			}
			if cand.bounds.Max.X < opBox.Min.X-14.0 || cand.bounds.Min.X > opBox.Max.X+18.0 {
				continue
			}
			if cand.bounds.Min.Y >= opBox.Max.Y-4.0 && cand.bounds.Min.Y <= opBox.Max.Y+max(tx.fontSize*1.2, 16.0) {
				subTexts = append(subTexts, cand)
			} else if opChr != "lim" && cand.bounds.Max.Y <= opBox.Min.Y+4.0 && opBox.Min.Y-cand.bounds.Max.Y <= max(tx.fontSize*1.2, 16.0) {
				supTexts = append(supTexts, cand)
			}
		}
		if len(subTexts) == 0 && len(supTexts) == 0 {
			continue
		}
		nb := opBox
		minOrd := tx.order
		ords := []int{tx.order}
		candText[tx.order] = true
		for _, it := range subTexts {
			candText[it.order] = true
			ords = append(ords, it.order)
			nb = nb.Union(it.bounds)
			minOrd = min(minOrd, it.order)
		}
		for _, it := range supTexts {
			candText[it.order] = true
			ords = append(ords, it.order)
			nb = nb.Union(it.bounds)
			minOrd = min(minOrd, it.order)
		}
		subExpr, _ := ooxComposeLinearMathExpr(subTexts)
		supExpr, _ := ooxComposeLinearMathExpr(supTexts)
		var rightTexts []ooxExtractedText
		var rightUnits []*mathUnit
		var shIdxs []int
		opCY := opBox.Center().Y
		rightEdge := nb.Max.X
		for _, u := range units {
			if u.absorbed {
				continue
			}
			if u.bounds.Min.X >= opBox.Max.X-2.0 && u.bounds.Min.X <= rightEdge+max(tx.fontSize*2.4, 32.0) && math.Abs(u.bounds.Center().Y-opCY) <= max(u.bounds.Height()*0.65, 18.0) {
				rightUnits = append(rightUnits, u)
				rightEdge = max(rightEdge, u.bounds.Max.X)
			}
		}
		for _, cand := range bodyTexts {
			if candText[cand.order] || math.Abs(cand.rotation) > 2.0 || !ooxIsMathTokenText(cand.text) || !ooxIsMathWordValid(cand.text) {
				continue
			}
			if cand.bounds.Min.X >= opBox.Max.X-1.0 && cand.bounds.Min.X <= rightEdge+max(tx.fontSize*2.6, 36.0) && math.Abs(cand.bounds.Center().Y-opCY) <= max(tx.fontSize*0.85, 12.0) {
				if cand.isMathFont || ooxContainsMathSignal(cand.text) || utf8.RuneCountInString(strings.TrimSpace(cand.text)) <= 12 {
					rightTexts = append(rightTexts, cand)
					rightEdge = max(rightEdge, cand.bounds.Max.X)
				}
			}
		}
		for _, it := range rightTexts {
			candText[it.order] = true
			ords = append(ords, it.order)
			nb = nb.Union(it.bounds)
			minOrd = min(minOrd, it.order)
		}
		for _, u := range rightUnits {
			u.absorbed = true
			ords = append(ords, u.textOrds...)
			shIdxs = append(shIdxs, u.shapes...)
			nb = nb.Union(u.bounds)
			minOrd = min(minOrd, u.order)
		}
		bodyXML := composeMixInner(rightTexts, rightUnits)
		var innerXML string
		if opChr == "lim" {
			limXML := `<m:limLow><m:e><m:r><m:t>lim</m:t></m:r></m:e><m:lim>` + ooxExprToOMMLInner(subExpr) + `</m:lim></m:limLow>`
			innerXML = limXML + bodyXML
		} else {
			subHide := ""
			supHide := ""
			subTag := `<m:sub/>`
			supTag := `<m:sup/>`
			if subExpr == "" {
				subHide = `<m:subHide m:val="1"/>`
			} else {
				subTag = `<m:sub>` + ooxExprToOMMLInner(subExpr) + `</m:sub>`
			}
			if supExpr == "" {
				supHide = `<m:supHide m:val="1"/>`
			} else {
				supTag = `<m:sup>` + ooxExprToOMMLInner(supExpr) + `</m:sup>`
			}
			innerXML = `<m:nary><m:naryPr><m:chr m:val="` + ooxEscapeOMMLText(opChr) + `"/><m:limLoc m:val="undOvr"/>` + subHide + supHide + `</m:naryPr>` + subTag + supTag + `<m:e>` + bodyXML + `</m:e></m:nary>`
		}
		units = append(units, &mathUnit{
			bounds:   nb,
			innerXML: innerXML,
			order:    minOrd,
			textOrds: ords,
			shapes:   shIdxs,
		})
	}
	type delimCand struct {
		chr      string
		bounds   gfxgo.Rect
		shapeIdx int
		textOrd  int
		order    int
	}
	var leftDelims, rightDelims []delimCand
	for si, sp := range shapes {
		if candShape[si] || !isDelimShape[si] {
			continue
		}
		chr := delimShapeChr[si]
		dc := delimCand{chr: chr, bounds: sp.bounds, shapeIdx: si, textOrd: -1, order: sp.order}
		if chr == "{" || chr == "[" || chr == "(" {
			leftDelims = append(leftDelims, dc)
		} else {
			rightDelims = append(rightDelims, dc)
		}
	}
	for _, tx := range bodyTexts {
		if candText[tx.order] || math.Abs(tx.rotation) > 2.0 {
			continue
		}
		tr := strings.TrimSpace(tx.text)
		if (tr == "{" || tr == "[" || tr == "(" || tr == "]" || tr == ")" || tr == "}") && tx.bounds.Height() >= 22.0 {
			dc := delimCand{chr: tr, bounds: tx.bounds, shapeIdx: -1, textOrd: tx.order, order: tx.order}
			if tr == "{" || tr == "[" || tr == "(" {
				leftDelims = append(leftDelims, dc)
			} else {
				rightDelims = append(rightDelims, dc)
			}
		}
	}
	for _, ld := range leftDelims {
		if (ld.shapeIdx >= 0 && candShape[ld.shapeIdx]) || (ld.textOrd >= 0 && candText[ld.textOrd]) {
			continue
		}
		wantRight := ""
		switch ld.chr {
		case "[":
			wantRight = "]"
		case "(":
			wantRight = ")"
		}
		var matchedR *delimCand
		if wantRight != "" {
			bestDX := math.Inf(1)
			for ri := range rightDelims {
				rd := &rightDelims[ri]
				if rd.chr != wantRight || (rd.shapeIdx >= 0 && candShape[rd.shapeIdx]) || (rd.textOrd >= 0 && candText[rd.textOrd]) {
					continue
				}
				if rd.bounds.Min.X <= ld.bounds.Max.X+6.0 || rd.bounds.Min.X-ld.bounds.Max.X > contentW*0.75 {
					continue
				}
				vOv := min(ld.bounds.Max.Y, rd.bounds.Max.Y) - max(ld.bounds.Min.Y, rd.bounds.Min.Y)
				if vOv < min(ld.bounds.Height(), rd.bounds.Height())*0.65 {
					continue
				}
				if dx := rd.bounds.Min.X - ld.bounds.Max.X; dx < bestDX {
					bestDX = dx
					matchedR = rd
				}
			}
		}
		if ld.chr != "{" && matchedR == nil {
			continue
		}
		regMinX := ld.bounds.Max.X - 2.0
		regMaxX := ld.bounds.Max.X + min(contentW*0.68, 300.0)
		if matchedR != nil {
			regMaxX = matchedR.bounds.Min.X + 2.0
		}
		regMinY := ld.bounds.Min.Y - 6.0
		regMaxY := ld.bounds.Max.Y + 6.0
		var inTexts []ooxExtractedText
		var inUnits []*mathUnit
		for _, tx := range bodyTexts {
			if candText[tx.order] || tx.order == ld.textOrd || (matchedR != nil && tx.order == matchedR.textOrd) || math.Abs(tx.rotation) > 2.0 {
				continue
			}
			cx, cy := tx.bounds.Center().X, tx.bounds.Center().Y
			if cx >= regMinX && cx <= regMaxX && cy >= regMinY && cy <= regMaxY {
				if ooxIsMathTokenText(tx.text) {
					inTexts = append(inTexts, tx)
				}
			}
		}
		for _, u := range units {
			if u.absorbed {
				continue
			}
			cx, cy := u.bounds.Center().X, u.bounds.Center().Y
			if cx >= regMinX && cx <= regMaxX && cy >= regMinY && cy <= regMaxY {
				inUnits = append(inUnits, u)
			}
		}
		if len(inTexts)+len(inUnits) < 2 {
			continue
		}
		type matAtom struct {
			bounds   gfxgo.Rect
			text     *ooxExtractedText
			unit     *mathUnit
			minX     float64
			maxX     float64
			cy       float64
			fontSize float64
		}
		matAtoms := make([]matAtom, 0, len(inTexts)+len(inUnits))
		for i := range inTexts {
			cp := inTexts[i]
			matAtoms = append(matAtoms, matAtom{bounds: cp.bounds, text: &cp, minX: cp.bounds.Min.X, maxX: cp.bounds.Max.X, cy: cp.bounds.Center().Y, fontSize: cp.fontSize})
		}
		for _, u := range inUnits {
			matAtoms = append(matAtoms, matAtom{bounds: u.bounds, unit: u, minX: u.bounds.Min.X, maxX: u.bounds.Max.X, cy: u.bounds.Center().Y, fontSize: max(u.bounds.Height()*0.6, 10.0)})
		}
		slices.SortFunc(matAtoms, func(a, b matAtom) int {
			if a.cy != b.cy {
				return cmp.Compare(a.cy, b.cy)
			}
			return cmp.Compare(a.minX, b.minX)
		})
		var rows [][]matAtom
		for _, ma := range matAtoms {
			placed := false
			if len(rows) > 0 {
				lastRow := rows[len(rows)-1]
				rowCY := 0.0
				rowH := 10.0
				for _, it := range lastRow {
					rowCY += it.cy
					rowH = max(rowH, it.bounds.Height())
				}
				rowCY /= float64(len(lastRow))
				if math.Abs(ma.cy-rowCY) <= max(rowH*0.55, 7.0) {
					rows[len(rows)-1] = append(rows[len(rows)-1], ma)
					placed = true
				}
			}
			if !placed {
				rows = append(rows, []matAtom{ma})
			}
		}
		if len(rows) < 2 {
			continue
		}
		var matSB strings.Builder
		matSB.WriteString(`<m:m>`)
		maxCols := 0
		for _, row := range rows {
			slices.SortFunc(row, func(a, b matAtom) int { return cmp.Compare(a.minX, b.minX) })
			if matchedR != nil {
				var cells [][]matAtom
				cur := []matAtom{row[0]}
				curMaxX := row[0].maxX
				for k := 1; k < len(row); k++ {
					if row[k].minX-curMaxX >= max(row[k].fontSize*0.75, 8.0) {
						cells = append(cells, cur)
						cur = []matAtom{row[k]}
						curMaxX = row[k].maxX
					} else {
						cur = append(cur, row[k])
						curMaxX = max(curMaxX, row[k].maxX)
					}
				}
				cells = append(cells, cur)
				maxCols = max(maxCols, len(cells))
				matSB.WriteString(`<m:mr>`)
				for _, cell := range cells {
					var cTexts []ooxExtractedText
					var cUnits []*mathUnit
					for _, a := range cell {
						if a.text != nil {
							cTexts = append(cTexts, *a.text)
						} else if a.unit != nil {
							cUnits = append(cUnits, a.unit)
						}
					}
					matSB.WriteString(`<m:e>`)
					matSB.WriteString(composeMixInner(cTexts, cUnits))
					matSB.WriteString(`</m:e>`)
				}
				matSB.WriteString(`</m:mr>`)
			} else {
				var rTexts []ooxExtractedText
				var rUnits []*mathUnit
				for _, a := range row {
					if a.text != nil {
						rTexts = append(rTexts, *a.text)
					} else if a.unit != nil {
						rUnits = append(rUnits, a.unit)
					}
				}
				maxCols = max(maxCols, 1)
				matSB.WriteString(`<m:mr><m:e>`)
				matSB.WriteString(composeMixInner(rTexts, rUnits))
				matSB.WriteString(`</m:e></m:mr>`)
			}
		}
		matSB.WriteString(`</m:m>`)
		if matchedR != nil && maxCols < 2 {
			continue
		}
		mb := ld.bounds
		minOrd := ld.order
		var ords []int
		var shIdxs []int
		if ld.shapeIdx >= 0 {
			candShape[ld.shapeIdx] = true
			shIdxs = append(shIdxs, ld.shapeIdx)
		}
		if ld.textOrd >= 0 {
			candText[ld.textOrd] = true
			ords = append(ords, ld.textOrd)
		}
		endChr := ""
		if matchedR != nil {
			endChr = matchedR.chr
			mb = mb.Union(matchedR.bounds)
			minOrd = min(minOrd, matchedR.order)
			if matchedR.shapeIdx >= 0 {
				candShape[matchedR.shapeIdx] = true
				shIdxs = append(shIdxs, matchedR.shapeIdx)
			}
			if matchedR.textOrd >= 0 {
				candText[matchedR.textOrd] = true
				ords = append(ords, matchedR.textOrd)
			}
		}
		for _, it := range inTexts {
			candText[it.order] = true
			ords = append(ords, it.order)
			mb = mb.Union(it.bounds)
			minOrd = min(minOrd, it.order)
		}
		for _, u := range inUnits {
			u.absorbed = true
			ords = append(ords, u.textOrds...)
			shIdxs = append(shIdxs, u.shapes...)
			mb = mb.Union(u.bounds)
			minOrd = min(minOrd, u.order)
		}
		innerXML := `<m:d><m:dPr><m:begChr m:val="` + ooxEscapeOMMLText(ld.chr) + `"/><m:endChr m:val="` + ooxEscapeOMMLText(endChr) + `"/></m:dPr><m:e>` + matSB.String() + `</m:e></m:d>`
		units = append(units, &mathUnit{
			bounds:   mb,
			innerXML: innerXML,
			order:    minOrd,
			textOrds: ords,
			shapes:   shIdxs,
			isBlock:  true,
		})
	}
	isProseBodyText := func(tx ooxExtractedText) bool {
		tr := strings.TrimSpace(tx.text)
		if tr == "" {
			return false
		}
		cjk := 0
		for _, r := range tr {
			if ooxIsCJKRune(r) || r == '。' || r == '，' || r == '；' || r == '：' {
				cjk++
			}
		}
		if cjk >= 2 {
			return true
		}
		return !tx.isMathFont && !ooxIsMathWordValid(tr) && utf8.RuneCountInString(tr) >= 4
	}
	for _, u := range units {
		if u.absorbed {
			continue
		}
		ucy := u.bounds.Center().Y
		var leftItems, rightItems []ooxExtractedText
		for _, tx := range bodyTexts {
			if usedText[tx.order] || candText[tx.order] || math.Abs(tx.rotation) > 2.0 || !ooxIsMathTokenText(tx.text) || !ooxIsMathWordValid(tx.text) || isProseBodyText(tx) {
				continue
			}
			if math.Abs(tx.bounds.Center().Y-ucy) > max(tx.fontSize*0.75, 10.0) {
				continue
			}
			if tx.bounds.Max.X <= u.bounds.Min.X+2.0 && u.bounds.Min.X-tx.bounds.Max.X <= max(tx.fontSize*3.5, 48.0) {
				if tx.isMathFont || ooxContainsMathSignal(tx.text) || utf8.RuneCountInString(strings.TrimSpace(tx.text)) <= 8 {
					leftItems = append(leftItems, tx)
				}
			} else if tx.bounds.Min.X >= u.bounds.Max.X-2.0 && tx.bounds.Min.X-u.bounds.Max.X <= max(tx.fontSize*3.5, 48.0) {
				if tx.isMathFont || ooxContainsMathSignal(tx.text) || utf8.RuneCountInString(strings.TrimSpace(tx.text)) <= 8 {
					rightItems = append(rightItems, tx)
				}
			}
		}
		fullXML := u.innerXML
		fb := u.bounds
		minOrd := u.order
		var extraTextOrds []int
		if len(leftItems) > 0 {
			if lExpr, _ := ooxComposeLinearMathExpr(leftItems); lExpr != "" {
				fullXML = ooxExprToOMMLInner(lExpr) + fullXML
				for _, it := range leftItems {
					extraTextOrds = append(extraTextOrds, it.order)
					fb = fb.Union(it.bounds)
					minOrd = min(minOrd, it.order)
				}
			}
		}
		if len(rightItems) > 0 {
			if rExpr, _ := ooxComposeLinearMathExpr(rightItems); rExpr != "" {
				fullXML = fullXML + ooxExprToOMMLInner(rExpr)
				for _, it := range rightItems {
					extraTextOrds = append(extraTextOrds, it.order)
					fb = fb.Union(it.bounds)
					minOrd = min(minOrd, it.order)
				}
			}
		}
		selfOrds := make(map[int]bool, len(u.textOrds)+len(extraTextOrds))
		for _, ord := range u.textOrds {
			selfOrds[ord] = true
		}
		for _, ord := range extraTextOrds {
			selfOrds[ord] = true
		}
		hasInlineProseNeighbor := false
		if !u.isBlock && fb.Height() <= 40.0 {
			for _, tx := range bodyTexts {
				if usedText[tx.order] || selfOrds[tx.order] || math.Abs(tx.rotation) > 2.0 {
					continue
				}
				if math.Abs(tx.bounds.Center().Y-fb.Center().Y) <= max(fb.Height()*0.65, 12.0) {
					if (tx.bounds.Max.X <= fb.Min.X+4.0 && fb.Min.X-tx.bounds.Max.X <= 64.0) || (tx.bounds.Min.X >= fb.Max.X-4.0 && tx.bounds.Min.X-fb.Max.X <= 64.0) {
						if isProseBodyText(tx) {
							hasInlineProseNeighbor = true
							break
						}
					}
				}
			}
		}
		if mf, ok := validateOMML(fullXML, fb, !hasInlineProseNeighbor, minOrd); ok {
			for _, ord := range u.textOrds {
				usedText[ord] = true
			}
			for _, ord := range extraTextOrds {
				usedText[ord] = true
			}
			for _, si := range u.shapes {
				usedShape[si] = true
			}
			formulas = append(formulas, mf)
		} else {
			for _, ord := range u.textOrds {
				delete(candText, ord)
			}
			for _, si := range u.shapes {
				delete(candShape, si)
			}
		}
	}
	remIdxs := make([]int, 0, len(bodyTexts))
	hasLinearMathHint := false
	var nonCJKIdxs []int
	for bi := range bodyTexts {
		tx := &bodyTexts[bi]
		if !usedText[tx.order] && math.Abs(tx.rotation) <= 2.0 && !textInsideBox(tx.bounds) {
			remIdxs = append(remIdxs, bi)
			hasCJK := false
			for _, r := range tx.text {
				if ooxIsCJKRune(r) {
					hasCJK = true
					break
				}
			}
			if !hasCJK {
				if !hasLinearMathHint && (tx.isMathFont || ooxContainsMathSignal(tx.text)) {
					hasLinearMathHint = true
				}
				if len(tx.text) <= 48 && ooxIsMathTokenText(tx.text) {
					nonCJKIdxs = append(nonCJKIdxs, bi)
				}
			} else if !hasLinearMathHint && (tx.isMathFont || ooxContainsMathSignal(tx.text)) {
				hasLinearMathHint = true
			}
		}
	}
	if !hasLinearMathHint && len(nonCJKIdxs) >= 2 {
		slices.SortFunc(nonCJKIdxs, func(i, j int) int {
			a, b := bodyTexts[i].bounds, bodyTexts[j].bounds
			if a.Min.Y != b.Min.Y {
				return cmp.Compare(a.Min.Y, b.Min.Y)
			}
			return cmp.Compare(a.Min.X, b.Min.X)
		})
		for i := 0; i < len(nonCJKIdxs) && !hasLinearMathHint; i++ {
			a := &bodyTexts[nonCJKIdxs[i]]
			for j := i + 1; j < len(nonCJKIdxs); j++ {
				b := &bodyTexts[nonCJKIdxs[j]]
				if b.bounds.Min.Y-a.bounds.Max.Y > 14.0 {
					break
				}
				if b.bounds.Min.X > a.bounds.Max.X+24.0 || a.bounds.Min.X > b.bounds.Max.X+24.0 {
					continue
				}
				bigFS, smallFS := max(a.fontSize, b.fontSize), min(a.fontSize, b.fontSize)
				if bigFS > 0 && smallFS > 0 && smallFS <= bigFS*0.85 {
					hasLinearMathHint = true
					break
				}
			}
		}
	}
	if !hasLinearMathHint {
		return formulas, usedText, usedShape
	}
	remTexts := make([]ooxExtractedText, len(remIdxs))
	for i, bi := range remIdxs {
		remTexts[i] = bodyTexts[bi]
	}
	remLines := ooxClusterTextLinesSorted(remTexts)
	var subCandIdxs []int
	maxSubCandH := 0.0
	for i := range remTexts {
		tx := remTexts[i]
		tr := strings.TrimSpace(tx.text)
		if tr == "" || utf8.RuneCountInString(tr) > 8 {
			continue
		}
		if ooxIsMathTokenText(tr) && ooxIsMathWordValid(tr) {
			subCandIdxs = append(subCandIdxs, i)
			if h := tx.bounds.Height(); h > maxSubCandH {
				maxSubCandH = h
			}
		}
	}
	slices.SortFunc(subCandIdxs, func(i, j int) int {
		a, b := remTexts[i].bounds, remTexts[j].bounds
		if a.Min.Y != b.Min.Y {
			return cmp.Compare(a.Min.Y, b.Min.Y)
		}
		return cmp.Compare(a.Min.X, b.Min.X)
	})
	isMathInlineAtom := func(it ooxExtractedText, mainFS, mainBaseY float64) bool {
		tr := strings.TrimSpace(it.text)
		if tr == "" {
			return false
		}
		for _, r := range tr {
			if ooxIsCJKRune(r) {
				return false
			}
		}
		if !ooxIsMathTokenText(tr) || !ooxIsMathWordValid(tr) {
			return false
		}
		if it.isMathFont || ooxContainsMathSignal(tr) {
			return true
		}
		by := it.baselineY
		if by <= 0 {
			by = it.bounds.Min.Y + it.bounds.Height()*0.80
		}
		if mainFS > 0 && it.fontSize <= mainFS*0.84 && (by < mainBaseY-mainFS*0.16 || by > mainBaseY+mainFS*0.11) && utf8.RuneCountInString(tr) <= 8 {
			return true
		}
		if it.italic && utf8.RuneCountInString(tr) <= 4 {
			return true
		}
		return false
	}
	for _, ln := range remLines {
		if len(ln.items) == 0 {
			continue
		}
		inLine := make(map[int]bool, len(ln.items))
		lineItems := make([]ooxExtractedText, 0, len(ln.items)+4)
		lineBounds := ln.bounds
		minOrd := ln.minOrder
		mainFS := 0.0
		hasMathFontInLine := false
		for _, it := range ln.items {
			if usedText[it.order] {
				continue
			}
			inLine[it.order] = true
			lineItems = append(lineItems, it)
			if it.fontSize > mainFS {
				mainFS = it.fontSize
			}
			if it.isMathFont {
				hasMathFontInLine = true
			}
		}
		if len(lineItems) == 0 {
			continue
		}
		yLo := lineBounds.Min.Y - mainFS*0.35
		yHi := lineBounds.Max.Y + mainFS*0.35
		startIdx := sort.Search(len(subCandIdxs), func(idx int) bool {
			return remTexts[subCandIdxs[idx]].bounds.Min.Y >= yLo-maxSubCandH
		})
		for idx := startIdx; idx < len(subCandIdxs); idx++ {
			cand := remTexts[subCandIdxs[idx]]
			if cand.bounds.Min.Y > yHi {
				break
			}
			if cand.bounds.Max.Y < yLo || cand.fontSize > mainFS*0.85 || usedText[cand.order] || inLine[cand.order] {
				continue
			}
			nearHost := false
			for _, host := range ln.items {
				if cand.bounds.Min.X >= host.bounds.Min.X-2.0 && cand.bounds.Min.X <= host.bounds.Max.X+max(mainFS*0.8, 8.0) {
					nearHost = true
					break
				}
			}
			if !nearHost {
				continue
			}
			inLine[cand.order] = true
			lineItems = append(lineItems, cand)
			lineBounds = lineBounds.Union(cand.bounds)
			minOrd = min(minOrd, cand.order)
			if cand.isMathFont {
				hasMathFontInLine = true
			}
		}
		tr := strings.TrimSpace(ln.text)
		wholeLineMath := tr != "" && utf8.RuneCountInString(tr) <= 48 && ooxIsMathTokenText(tr) && ooxContainsMathSignal(tr) && ooxIsMathWordValid(tr)
		if wholeLineMath {
			hasRadRune := strings.ContainsRune(tr, '√')
			expr, hasScript := ooxComposeLinearMathExpr(lineItems)
			if hasScript || hasRadRune || (hasMathFontInLine && ooxContainsMathSignal(expr)) {
				if hasRadRune {
					expr = ooxRewriteRadicalExpr(expr)
				}
				if mf, ok := ooxBuildValidatedMath(expr, lineBounds, true, minOrd); ok {
					for _, it := range lineItems {
						usedText[it.order] = true
					}
					formulas = append(formulas, mf)
					continue
				}
			}
		}
		if len(lineItems) < 2 {
			continue
		}
		slices.SortFunc(lineItems, func(a, b ooxExtractedText) int {
			if a.bounds.Min.X != b.bounds.Min.X {
				return cmp.Compare(a.bounds.Min.X, b.bounds.Min.X)
			}
			return cmp.Compare(a.bounds.Min.Y, b.bounds.Min.Y)
		})
		mainBaseY := ln.baselineY
		if mainBaseY <= 0 {
			mainBaseY = ln.bounds.Min.Y + ln.bounds.Height()*0.80
		}
		for i := 0; i < len(lineItems); {
			if usedText[lineItems[i].order] || !isMathInlineAtom(lineItems[i], mainFS, mainBaseY) {
				i++
				continue
			}
			j := i + 1
			spanMaxX := lineItems[i].bounds.Max.X
			for j < len(lineItems) {
				if usedText[lineItems[j].order] {
					break
				}
				if lineItems[j].bounds.Min.X-spanMaxX > max(mainFS*1.5, 16.0) {
					break
				}
				if !isMathInlineAtom(lineItems[j], mainFS, mainBaseY) {
					trJ := strings.TrimSpace(lineItems[j].text)
					if !(len(trJ) <= 3 && ooxIsMathTokenText(trJ) && ooxIsMathWordValid(trJ) && j+1 < len(lineItems) && isMathInlineAtom(lineItems[j+1], mainFS, mainBaseY)) {
						break
					}
				}
				spanMaxX = max(spanMaxX, lineItems[j].bounds.Max.X)
				j++
			}
			seg := lineItems[i:j]
			i = j
			hasSegMathFont := false
			for _, it := range seg {
				if it.isMathFont {
					hasSegMathFont = true
					break
				}
			}
			expr, hasScript := ooxComposeLinearMathExpr(seg)
			hasRadRune := strings.ContainsRune(expr, '√')
			hasSig := ooxContainsMathSignal(expr)
			if !hasSig && !hasScript {
				continue
			}
			if !hasScript && !hasRadRune && !(hasSegMathFont && hasSig) {
				continue
			}
			if !ooxIsMathTokenText(expr) || !ooxIsMathWordValid(expr) || ooxIsClauseToken(expr) {
				continue
			}
			if hasRadRune {
				expr = ooxRewriteRadicalExpr(expr)
			}
			sb := seg[0].bounds
			sMinOrd := seg[0].order
			for _, it := range seg[1:] {
				sb = sb.Union(it.bounds)
				sMinOrd = min(sMinOrd, it.order)
			}
			if mf, ok := ooxBuildValidatedMath(expr, sb, false, sMinOrd); ok {
				for _, it := range seg {
					usedText[it.order] = true
				}
				formulas = append(formulas, mf)
			}
		}
	}
	return formulas, usedText, usedShape
}

// ooxRewriteRadicalExpr 按括号配对深度将表达式中的√(...)精准转换为\sqrt{...}，保留同行其余圆括号不变
// 入参: expr 原始数学表达式字符串
// 返回: string 转换后的LaTeX风格根号表达式
func ooxRewriteRadicalExpr(expr string) string {
	if !strings.ContainsRune(expr, '√') {
		return expr
	}
	const radLen = len("√")
	var sb strings.Builder
	sb.Grow(len(expr) + 16)
	for i := 0; i < len(expr); {
		if !strings.HasPrefix(expr[i:], "√") {
			r, sz := utf8.DecodeRuneInString(expr[i:])
			sb.WriteRune(r)
			i += sz
			continue
		}
		after := i + radLen
		if after < len(expr) && expr[after] == '(' {
			depth := 1
			closeIdx := -1
			for j := after + 1; j < len(expr); j++ {
				if expr[j] == '(' {
					depth++
				} else if expr[j] == ')' {
					depth--
					if depth == 0 {
						closeIdx = j
						break
					}
				}
			}
			if closeIdx > after {
				sb.WriteString(`\sqrt{`)
				sb.WriteString(ooxRewriteRadicalExpr(expr[after+1 : closeIdx]))
				sb.WriteByte('}')
				i = closeIdx + 1
				continue
			}
		}
		k := after
		for k < len(expr) && expr[k] == ' ' {
			k++
		}
		start := k
		braceDepth := 0
		for k < len(expr) {
			ch := expr[k]
			if ch == '{' {
				braceDepth++
				k++
				continue
			}
			if ch == '}' {
				if braceDepth > 0 {
					braceDepth--
					k++
					continue
				}
				break
			}
			if braceDepth == 0 {
				if ch == ' ' || ch == '\t' || ch == '+' || ch == '-' || ch == '=' || ch == ',' || ch == ';' || ch == ')' {
					break
				}
			}
			_, sz := utf8.DecodeRuneInString(expr[k:])
			k += sz
		}
		if k > start {
			sb.WriteString(`\sqrt{`)
			sb.WriteString(ooxRewriteRadicalExpr(expr[start:k]))
			sb.WriteByte('}')
			i = k
		} else {
			sb.WriteString("√")
			i = after
		}
	}
	return sb.String()
}

// ooxBuildListLevelText 按目标列表层级动态构造与该级匹配的Word编号占位符模板，避免跨级错引用
// 入参: spec 列表前缀规格, lvl 零基目标层级(0至8)
// 返回: string 适配目标层级的Word列表模板串
func ooxBuildListLevelText(spec ooxListSpec, lvl int) string {
	lvl = min(max(lvl, 0), 8)
	if spec.bullet {
		return spec.textTpl
	}
	if spec.multiSegment {
		if lvl == 0 {
			return "%1."
		}
		var sb strings.Builder
		for k := 1; k <= lvl+1; k++ {
			if k > 1 {
				sb.WriteByte('.')
			}
			sb.WriteByte('%')
			sb.WriteString(strconv.Itoa(k))
		}
		return sb.String()
	}
	placeholder := "%" + strconv.Itoa(lvl+1)
	if spec.textTpl == "" {
		return placeholder + "."
	}
	if strings.Contains(spec.textTpl, "%L") {
		return strings.ReplaceAll(spec.textTpl, "%L", placeholder)
	}
	return spec.textTpl
}

// ooxDetectListSpec 解析视觉行首的多级有序或无序列表编号特征（支持1./1.1/(1)/a)/i)/项目符号）
// 入参: text 视觉行文本
// 返回: ooxListSpec 解析出的列表规格, bool 是否命中列表
func ooxDetectListSpec(text string) (ooxListSpec, bool) {
	trimmed := strings.TrimSpace(text)
	runes := []rune(trimmed)
	if len(runes) < 2 {
		return ooxListSpec{}, false
	}
	switch runes[0] {
	case '•', '▪', '◦', '◆', '❖', '●', '○', '■', '□', '-', '·':
		if len(runes) >= 3 && (runes[1] == ' ' || runes[1] == '\t') {
			rest := strings.TrimSpace(string(runes[2:]))
			if rest != "" {
				hint := 0
				if runes[0] == '◦' || runes[0] == '○' || runes[0] == '-' {
					hint = 1
				} else if runes[0] == '▪' || runes[0] == '■' || runes[0] == '□' {
					hint = 2
				}
				return ooxListSpec{label: string(runes[0]) + " ", rest: rest, format: "bullet", textTpl: string(runes[0]), start: 1, levelHint: hint, bullet: true}, true
			}
		}
	}
	if strings.HasPrefix(trimmed, "——") {
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "——"))
		if rest != "" {
			return ooxListSpec{label: "—— ", rest: rest, format: "bullet", textTpl: "——", start: 1, levelHint: 1, bullet: true}, true
		}
	}
	if len(runes) >= 3 && ((runes[0] >= 'a' && runes[0] <= 'z') || (runes[0] >= 'A' && runes[0] <= 'Z')) && (runes[1] == ')' || runes[1] == '）') {
		rest := strings.TrimSpace(string(runes[2:]))
		if rest != "" && (runes[1] == '）' || runes[2] == ' ' || runes[2] == '\t') {
			fmtName := "lowerLetter"
			start := int(runes[0]-'a') + 1
			if runes[0] >= 'A' && runes[0] <= 'Z' {
				fmtName = "upperLetter"
				start = int(runes[0]-'A') + 1
			}
			return ooxListSpec{label: string(runes[:2]) + " ", rest: rest, format: fmtName, textTpl: "%L" + string(runes[1]), start: max(start, 1), levelHint: 2}, true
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
				start, _ := strconv.Atoi(string(runes[1:j]))
				tpl := "(%L)"
				if runes[0] == '（' {
					tpl = "（%L）"
				}
				return ooxListSpec{label: string(runes[:j+1]) + " ", rest: rest, format: "decimal", textTpl: tpl, start: max(start, 1), levelHint: 1}, true
			}
		}
	}
	if runes[0] >= '0' && runes[0] <= '9' {
		j := 0
		dots := 0
		segLen := 0
		for j < len(runes) && j < 12 {
			if runes[j] >= '0' && runes[j] <= '9' {
				segLen++
				j++
				continue
			}
			if runes[j] == '.' && segLen > 0 {
				dots++
				segLen = 0
				j++
				continue
			}
			break
		}
		if dots >= 1 && segLen > 0 && j < len(runes) && (runes[j] == ' ' || runes[j] == '\t') {
			rest := strings.TrimSpace(string(runes[j+1:]))
			if rest != "" && dots <= 4 {
				lvl := min(dots, 8)
				return ooxListSpec{label: string(runes[:j]) + " ", rest: rest, format: "decimal", start: 1, levelHint: lvl, multiSegment: true}, true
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
					return ooxListSpec{}, false
				}
				start, _ := strconv.Atoi(string(runes[:i]))
				return ooxListSpec{label: string(runes[:i+1]) + " ", rest: rest, format: "decimal", textTpl: "%L" + string(runes[i]), start: max(start, 1), levelHint: 0}, true
			}
		}
	}
	if lbl, rest, ok := ooxDetectListPrefix(text); ok {
		return ooxListSpec{label: lbl, rest: rest, format: "bullet", textTpl: strings.TrimSpace(lbl), start: 1, levelHint: 0, bullet: true}, true
	}
	return ooxListSpec{}, false
}

// newOOXDocxListManager 创建支持WordDocument与WordStreamWriter的多级列表管理器
// 入参: register 列表注册回调（返回分配的ListID与潜在流式写出错误）
// 返回: *ooxDocxListManager 多级列表管理器
func newOOXDocxListManager(register func(ooxgo.WordListDef) (int, error)) *ooxDocxListManager {
	makeDefaultLevels := func(bullet bool) []ooxgo.WordListLevel {
		levels := make([]ooxgo.WordListLevel, 9)
		bulletChars := []string{"•", "◦", "▪", "•", "◦", "▪", "•", "◦", "▪"}
		ordFmts := []string{"decimal", "decimal", "lowerLetter", "lowerRoman", "decimal", "lowerLetter", "lowerRoman", "decimal", "lowerLetter"}
		ordTpls := []string{"%1.", "(%2)", "%3)", "%4.", "%5.", "%6)", "%7.", "%8.", "%9."}
		for lvl := range 9 {
			ind := float64(lvl+1) * 21.0
			if bullet {
				levels[lvl] = ooxgo.WordListLevel{
					Level:      lvl,
					Start:      1,
					Format:     "bullet",
					Text:       bulletChars[lvl],
					Suffix:     "tab",
					IndentLeft: ind,
					FirstLine:  -14.0,
				}
			} else {
				levels[lvl] = ooxgo.WordListLevel{
					Level:      lvl,
					Start:      1,
					Format:     ordFmts[lvl],
					Text:       ordTpls[lvl],
					Suffix:     "tab",
					IndentLeft: ind,
					FirstLine:  -18.0,
				}
			}
		}
		return levels
	}
	return &ooxDocxListManager{
		register:   register,
		bulletDef:  ooxgo.WordListDef{ID: 1, MultiLevel: true, Levels: makeDefaultLevels(true)},
		orderedDef: ooxgo.WordListDef{ID: 2, MultiLevel: true, Levels: makeDefaultLevels(false)},
	}
}

// ooxCardCanUseParagraphShading 判断背景卡片是否适合改用原生段落底纹与边框替代单格表格
// 入参: card 识别出的卡片, cardBlocks 卡片内部已排好的WordBlock切片, availW 可用栏宽pt
// 返回: bool 是否使用段落底纹与边框
func ooxCardCanUseParagraphShading(card ooxLayoutCard, cardBlocks []ooxgo.WordBlock, availW float64) bool {
	if len(card.images) > 0 || len(cardBlocks) == 0 || len(cardBlocks) > 6 {
		return false
	}
	for _, blk := range cardBlocks {
		if blk.Kind != "paragraph" || blk.Paragraph == nil {
			return false
		}
		for _, r := range blk.Paragraph.Runs {
			if r.Image != nil || r.Shape != nil {
				return false
			}
		}
	}
	if len(cardBlocks) == 1 {
		return true
	}
	if availW > 0 && card.bounds.Width() >= availW*0.45 {
		return true
	}
	return false
}

// ooxApplyCardParagraphShading 将卡片底色与边框直接应用到段落切片以保持流式可续编能力
// 入参: card 源卡片信息, cardBlocks 卡片段落块切片, availW 可用栏宽pt, lEdge 当前栏左缘pt, npb 是否首段换页
func ooxApplyCardParagraphShading(card ooxLayoutCard, cardBlocks []ooxgo.WordBlock, availW, lEdge float64, npb bool) {
	bg := ooxPaintPrimaryColor(card.fill)
	var bgPaint *ooxgo.ScenePaint
	if card.fill != nil && card.fill.Kind != ooxgo.ScenePaintSolid {
		cp := *card.fill
		bgPaint = &cp
	}
	indL := max(card.bounds.Min.X-lEdge, 0.0)
	indR := max((lEdge+availW)-card.bounds.Max.X, 0.0)
	if indL < 4.0 {
		indL = 0
	}
	if indR < 4.0 {
		indR = 0
	}
	for i := range cardBlocks {
		p := cardBlocks[i].Paragraph
		if p == nil {
			continue
		}
		if i == 0 && npb {
			p.PageBreakBefore = true
		}
		if bg != nil {
			c := *bg
			p.Shading = &c
		}
		if bgPaint != nil {
			cp := *bgPaint
			p.ShadingPaint = &cp
		}
		if indL > 0 {
			p.IndentLeft += indL
			p.ExplicitIndentLeft = true
		}
		if indR > 0 {
			p.IndentRight += indR
			p.ExplicitIndentRight = true
		}
		if card.stroke != nil {
			st := *card.stroke
			p.Borders[1] = &st
			p.Borders[3] = &st
			p.ExplicitBorders[1] = true
			p.ExplicitBorders[3] = true
			p.BorderSpace[1] = 6.0
			p.BorderSpace[3] = 6.0
			if i == 0 {
				p.Borders[0] = &st
				p.ExplicitBorders[0] = true
				p.BorderSpace[0] = 4.0
			}
			if i == len(cardBlocks)-1 {
				p.Borders[2] = &st
				p.ExplicitBorders[2] = true
				p.BorderSpace[2] = 4.0
			}
		}
	}
}

// ooxBuildFloatingWrapImage 为与正文水平并排的窄插图构造带WordAnchor的浮动文字环绕WordImage
// 入参: im 源图像, colW 可用栏宽pt, colLeftEdge 栏左缘pt, colRightEdge 栏右缘pt
// 返回: ooxgo.WordImage 浮动文字环绕图像
func ooxBuildFloatingWrapImage(im ooxExtractedImage, colW, colLeftEdge, colRightEdge float64) ooxgo.WordImage {
	w := im.bounds.Width()
	h := im.bounds.Height()
	maxW := colW * 0.65
	if w > maxW && w > 0 {
		scale := maxW / w
		w *= scale
		h *= scale
	}
	wrap := "square"
	if im.presetGeom == "ellipse" || im.presetGeom == "roundRect" {
		wrap = "tight"
	}
	lGap := im.bounds.Min.X - colLeftEdge
	rGap := colRightEdge - im.bounds.Max.X
	anchor := &ooxgo.WordAnchor{
		RelFromH:     "column",
		RelFromV:     "paragraph",
		PosY:         0,
		HasPosY:      true,
		DistTop:      3.0,
		DistBottom:   3.0,
		DistLeft:     6.0,
		DistRight:    6.0,
		WrapText:     "bothSides",
		AllowOverlap: false,
	}
	if rGap < lGap && rGap <= max(colW*0.18, 36.0) {
		anchor.HorizontalAlign = "right"
	} else if lGap <= max(colW*0.18, 36.0) {
		anchor.HorizontalAlign = "left"
	} else {
		anchor.PosX = max(lGap, 0.0)
		anchor.HasPosX = true
	}
	wImg := ooxgo.WordImage{
		Data:           im.data,
		Format:         im.format,
		Width:          max(w, 4.0),
		Height:         max(h, 4.0),
		Inline:         false,
		Wrap:           wrap,
		Rotation:       im.rotation,
		FlipH:          im.flipH,
		FlipV:          im.flipV,
		Crop:           im.crop,
		PresetGeometry: im.presetGeom,
		AdjustValues:   im.adjustValues,
		Anchor:         anchor,
	}
	if strings.EqualFold(im.format, "svg") {
		wImg.SVGData = im.data
	}
	return wImg
}

// ooxRegionExtractFloatSideImage 检测2列HStack是否由一张窄非印章配图与并排纯文本构成，若是则返回浮动图与纯文本分支
// 入参: node HStack区域节点, availW 当前可用栏宽pt
// 返回: *ooxExtractedImage 浮动配图, *ooxLayoutRegion 纯文本侧分支, bool 是否可转浮动文字环绕
func ooxRegionExtractFloatSideImage(node *ooxLayoutRegion, availW float64) (*ooxExtractedImage, *ooxLayoutRegion, bool) {
	if node == nil || node.kind != ooxRegionHStack || len(node.children) != 2 || availW <= 0 {
		return nil, nil, false
	}
	extractSingleImg := func(nd *ooxLayoutRegion) *ooxExtractedImage {
		if nd == nil || nd.kind != ooxRegionLeaf || len(nd.atoms) != 1 || nd.atoms[0].kind != ooxAtomImage || nd.atoms[0].image == nil {
			return nil
		}
		im := nd.atoms[0].image
		if im.isStamp || im.bounds.Width() >= availW*0.65 || im.bounds.Width() < 16.0 || im.bounds.Height() < 16.0 {
			return nil
		}
		return im
	}
	isPureTextRegion := func(nd *ooxLayoutRegion) bool {
		if nd == nil {
			return false
		}
		textCount := 0
		var walk func(*ooxLayoutRegion) bool
		walk = func(cur *ooxLayoutRegion) bool {
			if cur == nil {
				return true
			}
			if cur.kind == ooxRegionCard || cur.kind == ooxRegionHStack {
				return false
			}
			for _, a := range cur.atoms {
				if a.kind != ooxAtomText {
					return false
				}
				textCount++
			}
			for _, ch := range cur.children {
				if !walk(ch) {
					return false
				}
			}
			return true
		}
		return walk(nd) && textCount >= 2
	}
	if im := extractSingleImg(node.children[0]); im != nil && isPureTextRegion(node.children[1]) {
		return im, node.children[1], true
	}
	if im := extractSingleImg(node.children[1]); im != nil && isPureTextRegion(node.children[0]) {
		return im, node.children[0], true
	}
	return nil, nil, false
}

// ooxSanitizeBookmarkName 将原始书签或标题名清洗为符合OOXML规范的唯一合法书签标识符
// 入参: raw 原始名称, used 已占用的书签名集合
// 返回: string 唯一合法书签名
func ooxSanitizeBookmarkName(raw string, used map[string]bool) string {
	var sb strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_':
			sb.WriteRune(r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			sb.WriteRune(r)
		case r == ' ' || r == '-' || r == '.' || r == '/' || r == '：' || r == ':':
			if sb.Len() > 0 && sb.String()[sb.Len()-1] != '_' {
				sb.WriteByte('_')
			}
		}
		if utf8.RuneCountInString(sb.String()) >= 34 {
			break
		}
	}
	name := strings.Trim(sb.String(), "_")
	if name == "" {
		name = "bm"
	}
	firstR, _ := utf8.DecodeRuneInString(name)
	if !unicode.IsLetter(firstR) && firstR != '_' {
		name = "bm_" + name
	}
	cand := name
	low := strings.ToLower(cand)
	seq := 2
	for used[low] {
		cand = fmt.Sprintf("%s_%d", name, seq)
		low = strings.ToLower(cand)
		seq++
	}
	used[low] = true
	return cand
}

// newOOXDocxBookmarkIndex 根据文档大纲与书签目标预分配确定性书签锚点索引（支持流式与内存双通道）
// 入参: outlineLevels 规范化标题键到级别映射, bookmarks 文档书签目标切片
// 返回: *ooxDocxBookmarkIndex 书签索引
func newOOXDocxBookmarkIndex(outlineLevels map[string]int, bookmarks []ooxDocxBookmarkTarget) *ooxDocxBookmarkIndex {
	idx := &ooxDocxBookmarkIndex{
		usedNames:           make(map[string]bool),
		byHeading:           make(map[string]string),
		byPage:              make(map[int]string),
		bookmarkPage:        make(map[string]int),
		pageTargets:         make(map[int][]ooxDocxBookmarkTarget),
		boundNames:          make(map[string]bool),
		fallbackBound:       make(map[string]bool),
		boundHeadingByKey:   make(map[string]string),
		boundHeadingByPage:  make(map[int]string),
		reservedHeadings:    make(map[string]string),
		reservedPageTargets: make(map[int][]string),
		reservedPrintedPage: make(map[string]int),
		tocPages:            make(map[int]bool),
		nextSeq:             1,
	}
	for _, bm := range bookmarks {
		name := ooxSanitizeBookmarkName(bm.name, idx.usedNames)
		bm.name = name
		if bm.pageIdx >= 0 {
			idx.bookmarkPage[name] = bm.pageIdx
			idx.pageTargets[bm.pageIdx] = append(idx.pageTargets[bm.pageIdx], bm)
			if _, ok := idx.byPage[bm.pageIdx]; !ok {
				idx.byPage[bm.pageIdx] = name
			}
		}
		if bm.headingKey != "" {
			if _, ok := idx.byHeading[bm.headingKey]; !ok {
				idx.byHeading[bm.headingKey] = name
				idx.byHeadingOrder = append(idx.byHeadingOrder, bm.headingKey)
			}
		}
	}
	if len(outlineLevels) > 0 {
		keys := make([]string, 0, len(outlineLevels))
		for k := range outlineLevels {
			if k != "" {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			if _, ok := idx.byHeading[k]; ok {
				continue
			}
			name := ooxSanitizeBookmarkName("sec_"+strconv.Itoa(idx.nextSeq), idx.usedNames)
			idx.nextSeq++
			idx.byHeading[k] = name
			idx.byHeadingOrder = append(idx.byHeadingOrder, k)
		}
	}
	return idx
}

// ooxTextLooksLikeProseSentence 判断文本是否带有明显正文句读特征，避免普通段落误抢标题预约书签
// 入参: s 原始段落文本
// 返回: bool 是否为正文句子
func ooxTextLooksLikeProseSentence(s string) bool {
	tr := strings.TrimSpace(s)
	if tr == "" {
		return false
	}
	commas := 0
	for _, r := range tr {
		switch r {
		case '。', '；', '？', '！', '?', '!':
			return true
		case '，', ',':
			commas++
			if commas >= 2 {
				return true
			}
		}
	}
	return strings.HasSuffix(tr, ".") && utf8.RuneCountInString(tr) >= 16
}

// ooxHeadingKeyFuzzyMatch 判定两个明确标题或目录规范化键是否满足近似包含匹配及长度差
// 入参: a 规范化标题键A, b 规范化标题键B
// 返回: int 长度差绝对值, bool 是否匹配
func ooxHeadingKeyFuzzyMatch(a, b string) (int, bool) {
	if a == "" || b == "" {
		return 0, false
	}
	la := utf8.RuneCountInString(a)
	lb := utf8.RuneCountInString(b)
	shortLen := min(la, lb)
	longLen := max(la, lb)
	if shortLen < 3 || shortLen*2 < longLen {
		return 0, false
	}
	if !strings.Contains(a, b) && !strings.Contains(b, a) {
		return 0, false
	}
	return longLen - shortLen, true
}

// ooxHeadingKeyStrictReservedMatch 对非标题短段落执行严格高占比前后缀匹配，防止普通正文子串误抢预约书签
// 入参: reservedKey 预约标题规范化键, paraKey 段落规范化键
// 返回: int 长度差绝对值, bool 是否严格匹配
func ooxHeadingKeyStrictReservedMatch(reservedKey, paraKey string) (int, bool) {
	if reservedKey == "" || paraKey == "" {
		return 0, false
	}
	lr := utf8.RuneCountInString(reservedKey)
	lp := utf8.RuneCountInString(paraKey)
	shortLen := min(lr, lp)
	longLen := max(lr, lp)
	if shortLen < 4 || shortLen*10 < longLen*8 {
		return 0, false
	}
	longStr, shortStr := reservedKey, paraKey
	if lp > lr {
		longStr, shortStr = paraKey, reservedKey
	}
	if !strings.HasPrefix(longStr, shortStr) && !strings.HasSuffix(longStr, shortStr) {
		return 0, false
	}
	return longLen - shortLen, true
}

// ooxCellStyleKey 将CellStyle序列化为确定性去重键供流式XLSX工作簿复用StyleID
// 入参: st 单元格样式指针
// 返回: string 样式去重键
func ooxCellStyleKey(st *ooxgo.CellStyle) string {
	if st == nil {
		return ""
	}
	var sb strings.Builder
	sb.WriteString(st.FontFamily)
	sb.WriteByte('|')
	sb.WriteString(strconv.FormatFloat(st.FontSize, 'f', 2, 64))
	sb.WriteByte('|')
	if st.Bold {
		sb.WriteByte('B')
	}
	if st.Italic {
		sb.WriteByte('I')
	}
	if st.Underline {
		sb.WriteByte('U')
	}
	if st.Strikeout {
		sb.WriteByte('S')
	}
	if st.WrapText {
		sb.WriteByte('W')
	}
	sb.WriteByte('|')
	sb.WriteString(st.Align)
	sb.WriteByte('|')
	sb.WriteString(st.VerticalAlign)
	sb.WriteByte('|')
	sb.WriteString(st.NumberFormat)
	if st.FontColor != nil {
		sb.WriteString(fmt.Sprintf("|fc:%0.3f,%0.3f,%0.3f,%0.3f", st.FontColor.R, st.FontColor.G, st.FontColor.B, st.FontColor.A))
	}
	if st.FillColor != nil {
		sb.WriteString(fmt.Sprintf("|bg:%0.3f,%0.3f,%0.3f,%0.3f", st.FillColor.R, st.FillColor.G, st.FillColor.B, st.FillColor.A))
	}
	for idx, b := range st.Borders {
		if b != nil {
			sb.WriteString(fmt.Sprintf("|b%d:%s", idx, b.Style))
			if b.Color != nil {
				sb.WriteString(fmt.Sprintf(",%0.3f,%0.3f,%0.3f", b.Color.R, b.Color.G, b.Color.B))
			}
		}
	}
	return sb.String()
}

// ooxWriteSheetToStream 将单张已排好的Sheet通过WorkbookStreamWriter逐行流式落盘并立即释放
// 入参: wb 流式工作簿写出器, sheetName 工作表名, sh 单张工作表模型, styleCache 跨表样式ID去重表
// 返回: error 流式写出错误
func ooxWriteSheetToStream(wb *ooxgo.WorkbookStreamWriter, sheetName string, sh *ooxgo.Sheet, styleCache map[string]int) error {
	if wb == nil || sh == nil {
		return nil
	}
	var opts []ooxgo.SheetStreamOption
	opts = append(opts, ooxgo.WithSheetStreamPageSetup(sh.PageSetup))
	if sh.Pane != nil {
		opts = append(opts, ooxgo.WithSheetStreamSplitPane(*sh.Pane))
	}
	if sh.AutoFilter != nil && sh.AutoFilter.Ref != "" {
		opts = append(opts, ooxgo.WithSheetStreamAutoFilterSpec(*sh.AutoFilter))
	}
	sw, err := wb.NewSheet(sheetName, opts...)
	if err != nil {
		return err
	}
	if len(sh.ColWidths) > 0 {
		cols := make([]int, 0, len(sh.ColWidths))
		for c := range sh.ColWidths {
			cols = append(cols, c)
		}
		sort.Ints(cols)
		for _, c := range cols {
			if w := sh.ColWidths[c]; w > 0 {
				if err := sw.SetColWidthPt(c, c, w); err != nil {
					return err
				}
			}
		}
	}
	rowIdxs := make([]int, 0, len(sh.Rows))
	for r := range sh.Rows {
		rowIdxs = append(rowIdxs, r)
	}
	sort.Ints(rowIdxs)
	resolveStyle := func(st *ooxgo.CellStyle) int {
		if st == nil {
			return 0
		}
		key := ooxCellStyleKey(st)
		if id, ok := styleCache[key]; ok {
			return id
		}
		id := wb.NewStyle(st)
		styleCache[key] = id
		return id
	}
	for _, rIdx := range rowIdxs {
		colMap := sh.Rows[rIdx]
		if len(colMap) == 0 {
			continue
		}
		sparse := make(map[int]ooxgo.SheetStreamCell, len(colMap))
		for cIdx, cell := range colMap {
			var formula, linkURI, linkTooltip string
			var richText []ooxgo.CellRichRun
			if cell.Extra != nil {
				formula = cell.Extra.Formula
				richText = cell.Extra.RichText
				linkURI = cell.Extra.LinkURI
				linkTooltip = cell.Extra.LinkTooltip
			}
			sc := ooxgo.SheetStreamCell{
				Formula:     formula,
				StyleID:     resolveStyle(cell.Style),
				RichText:    richText,
				LinkURI:     linkURI,
				LinkTooltip: linkTooltip,
			}
			switch cell.Type {
			case ooxgo.CellNumber:
				if fv, pErr := strconv.ParseFloat(cell.Raw, 64); pErr == nil {
					sc.Value = fv
				} else if formula == "" {
					if cell.Text != "" {
						sc.Value = cell.Text
					} else {
						sc.Value = cell.Raw
					}
				}
			case ooxgo.CellBool:
				sc.Value = cell.Raw == "1" || strings.EqualFold(cell.Raw, "true")
			case ooxgo.CellEmpty:
				sc.Value = nil
			default:
				if len(richText) == 0 {
					if cell.Text != "" {
						sc.Value = cell.Text
					} else if cell.Raw != "" {
						sc.Value = cell.Raw
					}
				}
			}
			sparse[cIdx] = sc
		}
		var rOpts []ooxgo.SheetStreamRowOptions
		if h, ok := sh.RowHeights[rIdx]; ok && h > 0 {
			rOpts = append(rOpts, ooxgo.SheetStreamRowOptions{HeightPt: h, CustomHeight: true})
		}
		if err := sw.WriteSparseRow(rIdx, sparse, rOpts...); err != nil {
			return err
		}
	}
	for _, mg := range sh.Merges {
		if err := sw.MergeCells(mg.StartRow, mg.StartCol, mg.EndRow, mg.EndCol); err != nil {
			return err
		}
	}
	for _, im := range sh.Images {
		if err := sw.AddImage(im); err != nil {
			return err
		}
	}
	for _, ch := range sh.Charts {
		if err := sw.AddChart(ch); err != nil {
			return err
		}
	}
	for _, cm := range sh.Comments {
		if err := sw.AddComment(cm); err != nil {
			return err
		}
	}
	return sw.Flush()
}

// ooxTableRowTextKey 生成表格单行规范化文本拼接键供跨页重复表头比对
// 入参: tbl 表格定义, r 行索引
// 返回: string 行文本规范化键
func ooxTableRowTextKey(tbl Table, r int) string {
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

// ooxCaptureTableTailSnap 从页面末尾表格提取轻量跨页续表快照，单表延续时继承根表表头键
// 入参: ep 当前页面提取结果, prevRoot 上一页延续来的根表表头键（可为nil）
// 返回: *ooxTableTailSnap 末尾表格轻量快照
func ooxCaptureTableTailSnap(ep *ooxExtractedPage, prevRoot []string) *ooxTableTailSnap {
	if ep == nil || len(ep.tables) == 0 {
		return nil
	}
	tail := &ep.tables[len(ep.tables)-1]
	nCols := len(tail.table.Columns)
	if nCols < 2 {
		return nil
	}
	colW := make([]float64, nCols)
	for c, col := range tail.table.Columns {
		colW[c] = col.Width * ooxPtPerMM
	}
	var hdrKeys []string
	if len(ep.tables) == 1 && tail.continuedFromPrev && len(prevRoot) > 0 {
		hdrKeys = prevRoot
	} else {
		maxHdr := min(4, len(tail.table.Rows))
		hdrKeys = make([]string, maxHdr)
		for r := range maxHdr {
			hdrKeys[r] = ooxTableRowTextKey(tail.table, r)
		}
	}
	lines := ooxPageVisualLines(ep)
	blocked := 0
	for _, ln := range lines {
		if ln.bounds.Min.Y > tail.framePt.Max.Y+4.0 && ln.bounds.Max.Y < ep.height*0.88 {
			blocked++
		}
	}
	return &ooxTableTailSnap{
		pageHeight:       ep.height,
		framePt:          tail.framePt,
		colWidthsPt:      colW,
		headerKeys:       hdrKeys,
		blockedTailLines: blocked,
	}
}

// ooxCheckContinuedTableStep 对相邻两页执行单步O(1)跨页续表判定、续表标题剥离与重复表头去重
// 入参: prev 上一页末尾表格快照, cur 当前页提取结果
// 返回: *ooxTableTailSnap 当前页末尾表格快照（供下一页继续判定）
func ooxCheckContinuedTableStep(prev *ooxTableTailSnap, cur *ooxExtractedPage) *ooxTableTailSnap {
	if cur == nil || len(cur.tables) == 0 {
		return nil
	}
	var rootHdr []string
	if prev != nil {
		curT := &cur.tables[0]
		nCols := len(prev.colWidthsPt)
		if nCols >= 2 && nCols == len(curT.table.Columns) && prev.framePt.Max.Y >= prev.pageHeight*0.42 && curT.framePt.Min.Y <= cur.height*0.42 && math.Abs(prev.framePt.Min.X-curT.framePt.Min.X) <= 18.0 && math.Abs(prev.framePt.Width()-curT.framePt.Width()) <= 22.0 {
			colsMatch := true
			for c := 0; c < nCols; c++ {
				w1 := prev.colWidthsPt[c]
				w2 := curT.table.Columns[c].Width * ooxPtPerMM
				if math.Abs(w1-w2) > max(max(w1, w2)*0.18, 12.0) {
					colsMatch = false
					break
				}
			}
			if colsMatch {
				curLines := ooxPageVisualLines(cur)
				blockedCur := 0
				var contCapLineIdx []int
				for li, ln := range curLines {
					if ln.bounds.Max.Y < curT.framePt.Min.Y-2.0 {
						if ooxIsContinuedTableCaption(ln.text) {
							contCapLineIdx = append(contCapLineIdx, li)
							continue
						}
						if ln.bounds.Min.Y > cur.height*0.085 {
							blockedCur++
						}
					}
				}
				if prev.blockedTailLines == 0 && blockedCur <= 1 && (blockedCur == 0 || len(contCapLineIdx) > 0) {
					curT.continuedFromPrev = true
					rootHdr = prev.headerKeys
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
					maxCheck := min(len(prev.headerKeys), len(curT.table.Rows)-1)
					rep := 0
					for r := 0; r < maxCheck; r++ {
						k1 := prev.headerKeys[r]
						k2 := ooxTableRowTextKey(curT.table, r)
						if k1 != "" && k1 == k2 {
							rep++
						} else {
							break
						}
					}
					curT.repeatedHeaderRows = rep
				}
			}
		}
	}
	return ooxCaptureTableTailSnap(cur, rootHdr)
}

// newOOXPPTXStreamSession 创建并初始化PPTX流式写出器与基准幻灯片尺寸
// 入参: writer 目标输出流, slideW 基准宽pt, slideH 基准高pt, writeOpts ooxgo写出选项
// 返回: *ooxPPTXStreamSession 流式会话, error 创建或配置错误
func newOOXPPTXStreamSession(writer io.Writer, slideW, slideH float64, writeOpts []ooxgo.WriteOption) (*ooxPPTXStreamSession, error) {
	sw, err := ooxgo.NewPresentationStreamWriter(writer, writeOpts...)
	if err != nil {
		return nil, err
	}
	if err := sw.SetSize(max(slideW, 72.0), max(slideH, 72.0)); err != nil {
		sw.Abort()
		return nil, err
	}
	return &ooxPPTXStreamSession{sw: sw, slideW: max(slideW, 72.0), slideH: max(slideH, 72.0)}, nil
}

// ooxChartColorKey 将实心或渐变画刷主色编码为可比较的24位RGB键
// 入参: p 场景画刷指针
// 返回: uint32 RGB颜色键, bool 是否具有有效可见非白颜色
func ooxChartColorKey(p *ooxgo.ScenePaint) (uint32, bool) {
	c := ooxPaintPrimaryColor(p)
	if c == nil || c.A <= 0.08 {
		return 0, false
	}
	if c.R > 0.96 && c.G > 0.96 && c.B > 0.96 {
		return 0, false
	}
	r := uint32(min(max(math.Round(float64(c.R)*255.0), 0), 255))
	g := uint32(min(max(math.Round(float64(c.G)*255.0), 0), 255))
	b := uint32(min(max(math.Round(float64(c.B)*255.0), 0), 255))
	return (r << 16) | (g << 8) | b, true
}

// ooxChartSamplePathPoints 采样矢量路径顶点与曲线离散点供饼图扇形与折线系列分析使用
// 入参: p 矢量路径
// 返回: []gfxgo.Point 采样点切片, bool 是否闭合
func ooxChartSamplePathPoints(p gfxgo.Path) ([]gfxgo.Point, bool) {
	var pts []gfxgo.Point
	var cur, start gfxgo.Point
	hasCur := false
	closed := false
	for seg := range p.Segments() {
		switch seg.Verb {
		case gfxgo.VerbMove:
			cur = seg.P0
			start = seg.P0
			hasCur = true
			pts = append(pts, cur)
		case gfxgo.VerbLine:
			cur = seg.P0
			pts = append(pts, cur)
		case gfxgo.VerbQuad:
			if hasCur {
				for k := 1; k <= 4; k++ {
					t := float64(k) / 4.0
					mt := 1.0 - t
					x := mt*mt*cur.X + 2*mt*t*seg.P0.X + t*t*seg.P1.X
					y := mt*mt*cur.Y + 2*mt*t*seg.P0.Y + t*t*seg.P1.Y
					pts = append(pts, gfxgo.Pt(x, y))
				}
			}
			cur = seg.P1
		case gfxgo.VerbCubic:
			if hasCur {
				for k := 1; k <= 6; k++ {
					t := float64(k) / 6.0
					mt := 1.0 - t
					x := mt*mt*mt*cur.X + 3*mt*mt*t*seg.P0.X + 3*mt*t*t*seg.P1.X + t*t*t*seg.P2.X
					y := mt*mt*mt*cur.Y + 3*mt*mt*t*seg.P0.Y + 3*mt*t*t*seg.P1.Y + t*t*t*seg.P2.Y
					pts = append(pts, gfxgo.Pt(x, y))
				}
			}
			cur = seg.P2
		case gfxgo.VerbClose:
			closed = true
			if hasCur {
				cur = start
			}
		}
	}
	if !closed && len(pts) >= 3 && math.Hypot(pts[0].X-pts[len(pts)-1].X, pts[0].Y-pts[len(pts)-1].Y) <= 2.5 {
		closed = true
	}
	return pts, closed
}

// ooxChartParseLabelNumber 解析图表刻度或数据标签中的纯数字或百分比数值
// 入参: s 标签文本
// 返回: float64 数值, bool 是否为纯数字标签
func ooxChartParseLabelNumber(s string) (float64, bool) {
	tr := strings.TrimSpace(s)
	if tr == "" || len(tr) > 20 {
		return 0, false
	}
	tr = strings.TrimSuffix(tr, "%")
	tr = strings.TrimPrefix(tr, "¥")
	tr = strings.TrimPrefix(tr, "￥")
	tr = strings.TrimPrefix(tr, "$")
	tr = strings.ReplaceAll(tr, ",", "")
	tr = strings.TrimSpace(tr)
	if tr == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(tr, 64)
	if err != nil || !finite(v) {
		return 0, false
	}
	return v, true
}

// ooxDetectStructuredChartCluster 检测矢量簇是否构成规范的柱形图、条形图、折线图或同心多扇形饼图并重建为原生可编辑ooxgo.Chart
// 入参: paths 矢量簇内路径切片, allTexts 页面待选正文文本, bounds 矢量簇包围盒pt
// 返回: *ooxgo.Chart 原生图表对象, gfxgo.Rect 含标签合并后的包围盒, map[int]bool 已消费图内文本order集, bool 是否高置信命中
func ooxDetectStructuredChartCluster(paths []ooxExtractedPath, allTexts []ooxExtractedText, bounds gfxgo.Rect) (*ooxgo.Chart, gfxgo.Rect, map[int]bool, bool) {
	if len(paths) < 2 || bounds.Width() < 56.0 || bounds.Height() < 42.0 {
		return nil, gfxgo.Rect{}, nil, false
	}
	searchBox := gfxgo.Rect{
		Min: gfxgo.Pt(bounds.Min.X-68.0, bounds.Min.Y-42.0),
		Max: gfxgo.Pt(bounds.Max.X+78.0, bounds.Max.Y+48.0),
	}
	var nearTexts []ooxExtractedText
	for _, tx := range allTexts {
		tr := strings.TrimSpace(tx.text)
		if tr == "" || math.Abs(tx.rotation) > 45.0 {
			continue
		}
		if !ooxBoxCenterInRect(tx.bounds, searchBox) {
			continue
		}
		if ooxIsFigureOrTableCaption(tr) != "" || strings.ContainsRune(tr, '。') || utf8.RuneCountInString(tr) > 36 {
			continue
		}
		nearTexts = append(nearTexts, tx)
	}
	nearLines := ooxClusterTextLinesSorted(nearTexts)
	type chartTextSpan struct {
		text     string
		bounds   gfxgo.Rect
		fontSize float64
		bold     bool
		orders   []int
	}
	spans := make([]chartTextSpan, 0, len(nearLines)*2)
	for _, ln := range nearLines {
		if len(ln.items) == 0 {
			continue
		}
		cur := []ooxExtractedText{ln.items[0]}
		flushSpan := func() {
			if len(cur) == 0 {
				return
			}
			var sb strings.Builder
			b := cur[0].bounds
			ords := make([]int, 0, len(cur))
			maxFS := cur[0].fontSize
			isBold := cur[0].bold
			for idx, it := range cur {
				if idx > 0 && it.bounds.Min.X-cur[idx-1].bounds.Max.X > max(it.fontSize*0.22, 1.5) && !strings.HasPrefix(it.text, " ") {
					sb.WriteByte(' ')
				}
				sb.WriteString(it.text)
				b = b.Union(it.bounds)
				ords = append(ords, it.order)
				if it.fontSize > maxFS {
					maxFS = it.fontSize
				}
			}
			tr := strings.TrimSpace(sb.String())
			if tr != "" {
				spans = append(spans, chartTextSpan{text: tr, bounds: b, fontSize: maxFS, bold: isBold, orders: ords})
			}
			cur = cur[:0]
		}
		for k := 1; k < len(ln.items); k++ {
			gap := ln.items[k].bounds.Min.X - ln.items[k-1].bounds.Max.X
			if gap > max(ln.fontSize*1.2, 10.0) {
				flushSpan()
			}
			cur = append(cur, ln.items[k])
		}
		flushSpan()
	}
	consumed := make(map[int]bool)
	usedSpan := make([]bool, len(spans))
	consumeSpan := func(si int, outBox *gfxgo.Rect) {
		if si < 0 || si >= len(spans) || usedSpan[si] {
			return
		}
		usedSpan[si] = true
		for _, ord := range spans[si].orders {
			consumed[ord] = true
		}
		*outBox = outBox.Union(spans[si].bounds)
	}
	extractTitle := func(refBox gfxgo.Rect, outBox *gfxgo.Rect) string {
		bestIdx := -1
		bestY := -math.Inf(1)
		for si, sp := range spans {
			if usedSpan[si] {
				continue
			}
			if _, isNum := ooxChartParseLabelNumber(sp.text); isNum {
				continue
			}
			if sp.bounds.Max.Y <= refBox.Min.Y+4.0 && refBox.Min.Y-sp.bounds.Max.Y <= 36.0 {
				if math.Abs(sp.bounds.Center().X-refBox.Center().X) <= max(refBox.Width()*0.32, 48.0) {
					if sp.bounds.Min.Y > bestY {
						bestY = sp.bounds.Min.Y
						bestIdx = si
					}
				}
			}
		}
		if bestIdx >= 0 {
			consumeSpan(bestIdx, outBox)
			return spans[bestIdx].text
		}
		return ""
	}
	type legendSwatch struct {
		colorKey uint32
		bounds   gfxgo.Rect
	}
	var swatches []legendSwatch
	for _, p := range paths {
		if !p.isLine && p.fill != nil && p.bounds.Width() >= 3.0 && p.bounds.Width() <= 16.0 && p.bounds.Height() >= 3.0 && p.bounds.Height() <= 14.0 {
			if ck, ok := ooxChartColorKey(p.fill); ok {
				swatches = append(swatches, legendSwatch{colorKey: ck, bounds: p.bounds})
			}
		}
	}
	matchLegendNames := func(refBox gfxgo.Rect, outBox *gfxgo.Rect) map[uint32]string {
		res := make(map[uint32]string)
		for _, sw := range swatches {
			if ooxBoxCenterInRect(sw.bounds, refBox) {
				continue
			}
			bestIdx := -1
			bestDX := math.Inf(1)
			for si, sp := range spans {
				if usedSpan[si] {
					continue
				}
				if _, isNum := ooxChartParseLabelNumber(sp.text); isNum {
					continue
				}
				if math.Abs(sp.bounds.Center().Y-sw.bounds.Center().Y) <= max(sw.bounds.Height(), 10.0) && sp.bounds.Min.X >= sw.bounds.Max.X-2.0 && sp.bounds.Min.X-sw.bounds.Max.X <= 22.0 {
					if dx := sp.bounds.Min.X - sw.bounds.Max.X; dx < bestDX {
						bestDX = dx
						bestIdx = si
					}
				}
			}
			if bestIdx >= 0 {
				consumeSpan(bestIdx, outBox)
				if _, exists := res[sw.colorKey]; !exists {
					res[sw.colorKey] = spans[bestIdx].text
				}
			}
		}
		return res
	}
	type pieCand struct {
		pathIdx  int
		pts      []gfxgo.Point
		colorKey uint32
		fill     *ooxgo.ScenePaint
	}
	var pieCands []pieCand
	for pi, p := range paths {
		if p.isLine || p.fill == nil || p.path.Empty() || p.bounds.Width() < 10.0 || p.bounds.Height() < 10.0 {
			continue
		}
		if !p.custom && (p.preset == "rect" || p.preset == "roundRect") {
			continue
		}
		pts, closed := ooxChartSamplePathPoints(p.path)
		if !closed || len(pts) < 5 {
			continue
		}
		ck, ok := ooxChartColorKey(p.fill)
		if !ok {
			continue
		}
		pieCands = append(pieCands, pieCand{pathIdx: pi, pts: pts, colorKey: ck, fill: p.fill})
	}
	if len(pieCands) >= 2 {
		type centerVote struct {
			pt       gfxgo.Point
			count    int
			lastPath int
		}
		type voteCell struct {
			gx, gy int
		}
		var votes []centerVote
		grid := make(map[voteCell][]int, len(pieCands)*4)
		for pi, pc := range pieCands {
			for _, pt := range pc.pts {
				gx := int(math.Floor(pt.X * 0.25))
				gy := int(math.Floor(pt.Y * 0.25))
				matched := -1
				for oy := -1; oy <= 1; oy++ {
					for ox := -1; ox <= 1; ox++ {
						for _, vi := range grid[voteCell{gx: gx + ox, gy: gy + oy}] {
							if matched >= 0 && vi >= matched {
								continue
							}
							dx := pt.X - votes[vi].pt.X
							dy := pt.Y - votes[vi].pt.Y
							if dx*dx+dy*dy <= 16.0 {
								matched = vi
							}
						}
					}
				}
				if matched >= 0 {
					if votes[matched].lastPath != pi {
						votes[matched].count++
						votes[matched].lastPath = pi
					}
				} else {
					vi := len(votes)
					votes = append(votes, centerVote{pt: pt, count: 1, lastPath: pi})
					cell := voteCell{gx: gx, gy: gy}
					grid[cell] = append(grid[cell], vi)
				}
			}
		}
		bestCenter := gfxgo.Point{}
		bestVotes := 0
		for _, v := range votes {
			if v.count > bestVotes {
				bestVotes = v.count
				bestCenter = v.pt
			}
		}
		if bestVotes >= 2 {
			type pieWedge struct {
				startDeg float64
				midRad   float64
				sweepDeg float64
				radius   float64
				colorKey uint32
				fill     *ooxgo.ScenePaint
				bounds   gfxgo.Rect
			}
			var wedges []pieWedge
			radii := make([]float64, 0, len(pieCands))
			for _, pc := range pieCands {
				hasCenter := false
				var arcPts []gfxgo.Point
				var arcDists []float64
				for _, pt := range pc.pts {
					dx, dy := pt.X-bestCenter.X, pt.Y-bestCenter.Y
					d2 := dx*dx + dy*dy
					if d2 <= 20.25 {
						hasCenter = true
					} else if d2 >= 196.0 {
						arcPts = append(arcPts, pt)
						arcDists = append(arcDists, math.Sqrt(d2))
					}
				}
				if !hasCenter || len(arcPts) < 3 {
					continue
				}
				dists := slices.Clone(arcDists)
				sort.Float64s(dists)
				medR := dists[len(dists)/2]
				if medR < 16.0 {
					continue
				}
				tolR := max(medR*0.14, 3.0)
				onArc := 0
				for _, d := range dists {
					if math.Abs(d-medR) <= tolR {
						onArc++
					}
				}
				if onArc*5 < len(dists)*3 {
					continue
				}
				var filtered []gfxgo.Point
				for i, pt := range arcPts {
					if math.Abs(arcDists[i]-medR) <= tolR {
						filtered = append(filtered, pt)
					}
				}
				if len(filtered) < 2 {
					continue
				}
				totalAng := 0.0
				a0 := math.Atan2(filtered[0].Y-bestCenter.Y, filtered[0].X-bestCenter.X)
				prevA := a0
				for _, pt := range filtered[1:] {
					a := math.Atan2(pt.Y-bestCenter.Y, pt.X-bestCenter.X)
					da := a - prevA
					for da > math.Pi {
						da -= 2 * math.Pi
					}
					for da < -math.Pi {
						da += 2 * math.Pi
					}
					totalAng += da
					prevA = a
				}
				sweepDeg := math.Abs(totalAng) * 180.0 / math.Pi
				if sweepDeg < 3.0 || sweepDeg > 358.0 {
					continue
				}
				midRad := a0 + totalAng*0.5
				startDeg := a0 * 180.0 / math.Pi
				if startDeg < 0 {
					startDeg += 360.0
				}
				wedges = append(wedges, pieWedge{
					startDeg: startDeg,
					midRad:   midRad,
					sweepDeg: sweepDeg,
					radius:   medR,
					colorKey: pc.colorKey,
					fill:     pc.fill,
					bounds:   paths[pc.pathIdx].bounds,
				})
				radii = append(radii, medR)
			}
			if len(wedges) >= 2 {
				sort.Float64s(radii)
				pieR := radii[len(radii)/2]
				totalSweep := 0.0
				distinctClr := make(map[uint32]bool)
				validR := true
				var pieBox gfxgo.Rect
				for i, w := range wedges {
					if math.Abs(w.radius-pieR) > max(pieR*0.18, 5.0) {
						validR = false
						break
					}
					totalSweep += w.sweepDeg
					distinctClr[w.colorKey] = true
					if i == 0 {
						pieBox = w.bounds
					} else {
						pieBox = pieBox.Union(w.bounds)
					}
				}
				if validR && totalSweep >= 338.0 && totalSweep <= 378.0 && (len(distinctClr) >= 2 || len(wedges) >= 3) {
					slices.SortFunc(wedges, func(a, b pieWedge) int { return cmp.Compare(a.startDeg, b.startDeg) })
					outBox := bounds
					title := extractTitle(pieBox, &outBox)
					legendMap := matchLegendNames(pieBox, &outBox)
					cats := make([]string, len(wedges))
					vals := make([]float64, len(wedges))
					dps := make([]ooxgo.ChartDataPoint, len(wedges))
					hasAnyLabel := len(legendMap) > 0
					for wi, w := range wedges {
						vals[wi] = math.Round((w.sweepDeg/totalSweep)*1000.0) / 10.0
						if nm, ok := legendMap[w.colorKey]; ok {
							cats[wi] = nm
						}
						if w.fill != nil {
							cp := *w.fill
							dps[wi] = ooxgo.ChartDataPoint{Index: wi, Fill: &cp}
						}
						bestSI := -1
						bestScore := math.Inf(1)
						for si, sp := range spans {
							if usedSpan[si] {
								continue
							}
							dx := sp.bounds.Center().X - bestCenter.X
							dy := sp.bounds.Center().Y - bestCenter.Y
							dist := math.Hypot(dx, dy)
							if dist < pieR*0.15 || dist > pieR*2.0+42.0 {
								continue
							}
							ang := math.Atan2(dy, dx)
							da := math.Abs(ang - w.midRad)
							for da > math.Pi {
								da = math.Abs(da - 2*math.Pi)
							}
							if da > max((w.sweepDeg*0.5+14.0)*math.Pi/180.0, 0.35) {
								continue
							}
							score := da*120.0 + math.Abs(dist-pieR*0.85)
							if score < bestScore {
								bestScore = score
								bestSI = si
							}
						}
						if bestSI >= 0 {
							consumeSpan(bestSI, &outBox)
							hasAnyLabel = true
							lbl := spans[bestSI].text
							if fv, okN := ooxChartParseLabelNumber(lbl); okN {
								if !strings.ContainsRune(lbl, '%') || math.Abs(fv-vals[wi]) <= 3.0 {
									vals[wi] = fv
								}
							} else {
								fields := strings.Fields(lbl)
								if len(fields) >= 2 {
									if fv, okN := ooxChartParseLabelNumber(fields[len(fields)-1]); okN {
										if cats[wi] == "" {
											cats[wi] = strings.Join(fields[:len(fields)-1], " ")
										}
										if !strings.ContainsRune(fields[len(fields)-1], '%') || math.Abs(fv-vals[wi]) <= 3.0 {
											vals[wi] = fv
										}
									} else if cats[wi] == "" {
										cats[wi] = lbl
									}
								} else if cats[wi] == "" {
									cats[wi] = lbl
								}
							}
						}
						if cats[wi] == "" {
							cats[wi] = fmt.Sprintf("类别%d", wi+1)
						}
					}
					vary := true
					ch := &ooxgo.Chart{
						Type:       ooxgo.ChartPie,
						Title:      title,
						VaryColors: &vary,
						Legend:     ooxgo.ChartLegend{Position: "b"},
						DataLabels: &ooxgo.ChartDataLabels{ShowPercent: hasAnyLabel, ShowCategory: false},
						Series: []ooxgo.ChartSeries{{
							Name:       title,
							Categories: cats,
							Values:     vals,
							DataPoints: dps,
						}},
					}
					if ch.Series[0].Name == "" {
						ch.Series[0].Name = "占比"
					}
					return ch, outBox, consumed, true
				}
			}
		}
	}
	type axisSeg struct {
		x0, y0, x1, y1 float64
		pathIdx        int
	}
	var hLines, vLines []axisSeg
	for pi, p := range paths {
		if p.isLine {
			dx, dy := math.Abs(p.p1.X-p.p0.X), math.Abs(p.p1.Y-p.p0.Y)
			if dy <= 2.0 && dx >= 24.0 {
				hLines = append(hLines, axisSeg{x0: min(p.p0.X, p.p1.X), y0: 0.5 * (p.p0.Y + p.p1.Y), x1: max(p.p0.X, p.p1.X), y1: 0.5 * (p.p0.Y + p.p1.Y), pathIdx: pi})
			} else if dx <= 2.0 && dy >= 24.0 {
				vLines = append(vLines, axisSeg{x0: 0.5 * (p.p0.X + p.p1.X), y0: min(p.p0.Y, p.p1.Y), x1: 0.5 * (p.p0.X + p.p1.X), y1: max(p.p0.Y, p.p1.Y), pathIdx: pi})
			}
			continue
		}
		if !p.custom && (p.preset == "rect" || p.preset == "roundRect") {
			if p.bounds.Height() <= 2.2 && p.bounds.Width() >= 24.0 {
				cy := p.bounds.Center().Y
				hLines = append(hLines, axisSeg{x0: p.bounds.Min.X, y0: cy, x1: p.bounds.Max.X, y1: cy, pathIdx: pi})
			} else if p.bounds.Width() <= 2.2 && p.bounds.Height() >= 24.0 {
				cx := p.bounds.Center().X
				vLines = append(vLines, axisSeg{x0: cx, y0: p.bounds.Min.Y, x1: cx, y1: p.bounds.Max.Y, pathIdx: pi})
			}
			continue
		}
		if p.custom && !p.path.Empty() && p.fill == nil {
			pts, closed := ooxChartSamplePathPoints(p.path)
			if !closed && len(pts) == 3 {
				for k := 1; k < len(pts); k++ {
					dx, dy := math.Abs(pts[k].X-pts[k-1].X), math.Abs(pts[k].Y-pts[k-1].Y)
					if dy <= 2.0 && dx >= 24.0 {
						hLines = append(hLines, axisSeg{x0: min(pts[k-1].X, pts[k].X), y0: 0.5 * (pts[k-1].Y + pts[k].Y), x1: max(pts[k-1].X, pts[k].X), y1: 0.5 * (pts[k-1].Y + pts[k].Y), pathIdx: pi})
					} else if dx <= 2.0 && dy >= 24.0 {
						vLines = append(vLines, axisSeg{x0: 0.5 * (pts[k-1].X + pts[k].X), y0: min(pts[k-1].Y, pts[k].Y), x1: 0.5 * (pts[k-1].X + pts[k].X), y1: max(pts[k-1].Y, pts[k].Y), pathIdx: pi})
					}
				}
			}
		}
	}
	calibrateYScale := func(plotRect gfxgo.Rect, outBox *gfxgo.Rect) (float64, float64, int, bool) {
		type tickPt struct {
			spanIdx int
			y       float64
			val     float64
		}
		var ticks []tickPt
		for si, sp := range spans {
			if usedSpan[si] {
				continue
			}
			if sp.bounds.Max.X <= plotRect.Min.X+4.0 && plotRect.Min.X-sp.bounds.Max.X <= 48.0 && sp.bounds.Center().Y >= plotRect.Min.Y-12.0 && sp.bounds.Center().Y <= plotRect.Max.Y+12.0 {
				if v, ok := ooxChartParseLabelNumber(sp.text); ok {
					ticks = append(ticks, tickPt{spanIdx: si, y: sp.bounds.Center().Y, val: v})
				}
			}
		}
		if len(ticks) < 2 {
			return 0, 0, len(ticks), false
		}
		slices.SortFunc(ticks, func(a, b tickPt) int { return cmp.Compare(b.y, a.y) })
		sumX, sumY, sumXX, sumXY := 0.0, 0.0, 0.0, 0.0
		n := float64(len(ticks))
		for _, t := range ticks {
			h := plotRect.Max.Y - t.y
			sumX += h
			sumY += t.val
			sumXX += h * h
			sumXY += h * t.val
		}
		denom := n*sumXX - sumX*sumX
		if math.Abs(denom) < 1e-6 {
			return 0, 0, len(ticks), false
		}
		slope := (n*sumXY - sumX*sumY) / denom
		intercept := (sumY - slope*sumX) / n
		if slope <= 1e-6 {
			return 0, 0, len(ticks), false
		}
		meanY := sumY / n
		ssTot, ssRes := 0.0, 0.0
		for _, t := range ticks {
			pred := intercept + slope*(plotRect.Max.Y-t.y)
			ssTot += (t.val - meanY) * (t.val - meanY)
			ssRes += (t.val - pred) * (t.val - pred)
		}
		if ssTot > 1e-6 && ssRes/ssTot > 0.04 {
			return 0, 0, len(ticks), false
		}
		for _, t := range ticks {
			consumeSpan(t.spanIdx, outBox)
		}
		return slope, intercept, len(ticks), true
	}
	calibrateXScale := func(plotRect gfxgo.Rect, outBox *gfxgo.Rect) (float64, float64, int, bool) {
		type tickPt struct {
			spanIdx int
			x       float64
			val     float64
		}
		var ticks []tickPt
		for si, sp := range spans {
			if usedSpan[si] {
				continue
			}
			if sp.bounds.Min.Y >= plotRect.Max.Y-4.0 && sp.bounds.Min.Y-plotRect.Max.Y <= 30.0 && sp.bounds.Center().X >= plotRect.Min.X-14.0 && sp.bounds.Center().X <= plotRect.Max.X+14.0 {
				if v, ok := ooxChartParseLabelNumber(sp.text); ok {
					ticks = append(ticks, tickPt{spanIdx: si, x: sp.bounds.Center().X, val: v})
				}
			}
		}
		if len(ticks) < 2 {
			return 0, 0, len(ticks), false
		}
		sumX, sumY, sumXX, sumXY := 0.0, 0.0, 0.0, 0.0
		n := float64(len(ticks))
		for _, t := range ticks {
			w := t.x - plotRect.Min.X
			sumX += w
			sumY += t.val
			sumXX += w * w
			sumXY += w * t.val
		}
		denom := n*sumXX - sumX*sumX
		if math.Abs(denom) < 1e-6 {
			return 0, 0, len(ticks), false
		}
		slope := (n*sumXY - sumX*sumY) / denom
		intercept := (sumY - slope*sumX) / n
		if slope <= 1e-6 {
			return 0, 0, len(ticks), false
		}
		meanY := sumY / n
		ssTot, ssRes := 0.0, 0.0
		for _, t := range ticks {
			pred := intercept + slope*(t.x-plotRect.Min.X)
			ssTot += (t.val - meanY) * (t.val - meanY)
			ssRes += (t.val - pred) * (t.val - pred)
		}
		if ssTot > 1e-6 && ssRes/ssTot > 0.04 {
			return 0, 0, len(ticks), false
		}
		for _, t := range ticks {
			consumeSpan(t.spanIdx, outBox)
		}
		return slope, intercept, len(ticks), true
	}
	type barRect struct {
		bounds   gfxgo.Rect
		colorKey uint32
		fill     *ooxgo.ScenePaint
	}
	var candBars []barRect
	for _, p := range paths {
		if p.isLine || p.custom || (p.preset != "rect" && p.preset != "roundRect") || p.fill == nil {
			continue
		}
		bw, bh := p.bounds.Width(), p.bounds.Height()
		if bw < 3.0 || bh < 2.5 || (bw >= bounds.Width()*0.82 && bh >= bounds.Height()*0.82) {
			continue
		}
		ck, ok := ooxChartColorKey(p.fill)
		if !ok {
			continue
		}
		hasLongInsideText := false
		for _, sp := range spans {
			if ooxBoxCenterInRect(sp.bounds, p.bounds) {
				if _, isNum := ooxChartParseLabelNumber(sp.text); !isNum && utf8.RuneCountInString(sp.text) > 3 {
					hasLongInsideText = true
					break
				}
			}
		}
		if hasLongInsideText {
			continue
		}
		candBars = append(candBars, barRect{bounds: p.bounds, colorKey: ck, fill: p.fill})
	}
	if len(candBars) >= 2 && len(hLines) >= 1 {
		bestBaseY := 0.0
		var vBars []barRect
		for _, hl := range hLines {
			if hl.x1-hl.x0 < bounds.Width()*0.40 {
				continue
			}
			var matched []barRect
			for _, b := range candBars {
				if b.bounds.Width() > bounds.Width()*0.38 || b.bounds.Min.X < hl.x0-6.0 || b.bounds.Max.X > hl.x1+6.0 {
					continue
				}
				if math.Abs(b.bounds.Max.Y-hl.y0) <= 4.0 && b.bounds.Height() >= 3.0 {
					matched = append(matched, b)
				}
			}
			if len(matched) > len(vBars) {
				vBars = matched
				bestBaseY = hl.y0
			}
		}
		if len(vBars) >= 2 {
			minW, maxW, sumW := math.Inf(1), 0.0, 0.0
			minBX, maxBX, minBY := math.Inf(1), math.Inf(-1), math.Inf(1)
			for _, b := range vBars {
				w := b.bounds.Width()
				minW = min(minW, w)
				maxW = max(maxW, w)
				sumW += w
				minBX = min(minBX, b.bounds.Min.X)
				maxBX = max(maxBX, b.bounds.Max.X)
				minBY = min(minBY, b.bounds.Min.Y)
			}
			avgW := sumW / float64(len(vBars))
			plotMinX, plotMaxX, plotMinY := minBX, maxBX, minBY
			hasAxisSupport := false
			for _, hl := range hLines {
				if math.Abs(hl.y0-bestBaseY) <= 4.0 && hl.x1-hl.x0 >= (maxBX-minBX)*0.80 {
					plotMinX = min(plotMinX, hl.x0)
					plotMaxX = max(plotMaxX, hl.x1)
				}
			}
			for _, vl := range vLines {
				if vl.x0 <= minBX+10.0 && vl.y1 >= bestBaseY-6.0 && vl.y1-vl.y0 >= (bestBaseY-minBY)*0.60 {
					hasAxisSupport = true
					plotMinX = min(plotMinX, vl.x0)
					plotMinY = min(plotMinY, vl.y0)
				}
			}
			gridCount := 0
			for _, hl := range hLines {
				if hl.y0 < bestBaseY-8.0 && hl.x1-hl.x0 >= (plotMaxX-plotMinX)*0.75 {
					gridCount++
					plotMinY = min(plotMinY, hl.y0)
				}
			}
			if gridCount >= 2 {
				hasAxisSupport = true
			}
			plotRect := gfxgo.Rect{Min: gfxgo.Pt(plotMinX, plotMinY), Max: gfxgo.Pt(plotMaxX, bestBaseY)}
			if maxW <= minW*2.2+4.0 {
				slices.SortFunc(vBars, func(a, b barRect) int { return cmp.Compare(a.bounds.Min.X, b.bounds.Min.X) })
				type barGroup struct {
					bars    []barRect
					centerX float64
				}
				var groups []barGroup
				for _, b := range vBars {
					if len(groups) > 0 {
						last := &groups[len(groups)-1]
						prevB := last.bars[len(last.bars)-1]
						if b.bounds.Min.X-prevB.bounds.Max.X <= max(avgW*0.55, 5.0) && b.colorKey != prevB.colorKey {
							last.bars = append(last.bars, b)
							continue
						}
					}
					groups = append(groups, barGroup{bars: []barRect{b}})
				}
				for gi := range groups {
					gMinX, gMaxX := groups[gi].bars[0].bounds.Min.X, groups[gi].bars[0].bounds.Max.X
					for _, b := range groups[gi].bars[1:] {
						gMinX = min(gMinX, b.bounds.Min.X)
						gMaxX = max(gMaxX, b.bounds.Max.X)
					}
					groups[gi].centerX = 0.5 * (gMinX + gMaxX)
				}
				spacingOK := len(groups) >= 2
				if len(groups) >= 3 {
					minStep, maxStep := math.Inf(1), 0.0
					for gi := 1; gi < len(groups); gi++ {
						st := groups[gi].centerX - groups[gi-1].centerX
						minStep = min(minStep, st)
						maxStep = max(maxStep, st)
					}
					if minStep <= 0 || maxStep > minStep*1.75+10.0 {
						spacingOK = false
					}
				}
				if spacingOK {
					outBox := bounds
					ySlope, yIntercept, yTickCnt, hasYScale := calibrateYScale(plotRect, &outBox)
					if yTickCnt >= 2 {
						hasAxisSupport = true
					}
					if hasAxisSupport {
						var seriesKeys []uint32
						seriesFills := make(map[uint32]*ooxgo.ScenePaint)
						for _, g := range groups {
							for _, b := range g.bars {
								if _, exists := seriesFills[b.colorKey]; !exists {
									seriesKeys = append(seriesKeys, b.colorKey)
									seriesFills[b.colorKey] = b.fill
								}
							}
						}
						if len(seriesKeys) > 0 && len(seriesKeys) <= 8 {
							title := extractTitle(plotRect, &outBox)
							legendNames := matchLegendNames(plotRect, &outBox)
							cats := make([]string, len(groups))
							catHits := 0
							for gi, g := range groups {
								bestSI := -1
								bestDX := math.Inf(1)
								for si, sp := range spans {
									if usedSpan[si] {
										continue
									}
									if sp.bounds.Min.Y >= bestBaseY-2.0 && sp.bounds.Min.Y-bestBaseY <= 30.0 {
										dx := math.Abs(sp.bounds.Center().X - g.centerX)
										if dx <= max(avgW*float64(len(g.bars))*1.5, 28.0) && dx < bestDX {
											bestDX = dx
											bestSI = si
										}
									}
								}
								if bestSI >= 0 {
									consumeSpan(bestSI, &outBox)
									cats[gi] = spans[bestSI].text
									catHits++
								} else {
									cats[gi] = fmt.Sprintf("类别%d", gi+1)
								}
							}
							seriesList := make([]ooxgo.ChartSeries, len(seriesKeys))
							valLabelHits := 0
							for siKey, ck := range seriesKeys {
								vals := make([]float64, len(groups))
								for gi, g := range groups {
									var matched *barRect
									for bi := range g.bars {
										if g.bars[bi].colorKey == ck {
											matched = &g.bars[bi]
											break
										}
									}
									if matched == nil {
										continue
									}
									val := math.Round(matched.bounds.Height()*10.0) / 10.0
									if hasYScale {
										val = math.Round((yIntercept+ySlope*matched.bounds.Height())*100.0) / 100.0
									}
									bestLbl := -1
									bestDist := math.Inf(1)
									for sIdx, sp := range spans {
										if usedSpan[sIdx] {
											continue
										}
										if sp.bounds.Max.Y <= matched.bounds.Min.Y+4.0 && matched.bounds.Min.Y-sp.bounds.Max.Y <= 20.0 && math.Abs(sp.bounds.Center().X-matched.bounds.Center().X) <= max(matched.bounds.Width()*0.9, 14.0) {
											if _, okN := ooxChartParseLabelNumber(sp.text); okN {
												d := matched.bounds.Min.Y - sp.bounds.Max.Y
												if d < bestDist {
													bestDist = d
													bestLbl = sIdx
												}
											}
										}
									}
									if bestLbl >= 0 {
										if fv, okN := ooxChartParseLabelNumber(spans[bestLbl].text); okN {
											val = fv
											consumeSpan(bestLbl, &outBox)
											valLabelHits++
										}
									}
									vals[gi] = val
								}
								sName := legendNames[ck]
								if sName == "" {
									if len(seriesKeys) == 1 && title != "" {
										sName = title
									} else {
										sName = fmt.Sprintf("系列%d", siKey+1)
									}
								}
								var fillCopy *ooxgo.ScenePaint
								if f := seriesFills[ck]; f != nil {
									cp := *f
									fillCopy = &cp
								}
								seriesList[siKey] = ooxgo.ChartSeries{
									Name:       sName,
									Categories: cats,
									Values:     vals,
									Fill:       fillCopy,
								}
							}
							if hasYScale || valLabelHits*2 >= len(vBars) || catHits*2 >= len(groups) {
								legendPos := "b"
								if len(seriesList) == 1 && len(legendNames) == 0 {
									legendPos = "none"
								}
								ch := &ooxgo.Chart{
									Type:       ooxgo.ChartBar,
									Grouping:   "clustered",
									Title:      title,
									Legend:     ooxgo.ChartLegend{Position: legendPos},
									Series:     seriesList,
									DataLabels: &ooxgo.ChartDataLabels{ShowValue: valLabelHits > 0},
								}
								return ch, outBox, consumed, true
							}
						}
					}
				}
			}
		}
	}
	if len(candBars) >= 2 && len(vLines) >= 1 {
		bestBaseX := 0.0
		var hBars []barRect
		for _, vl := range vLines {
			if vl.y1-vl.y0 < bounds.Height()*0.40 {
				continue
			}
			var matched []barRect
			for _, b := range candBars {
				if b.bounds.Height() > bounds.Height()*0.38 || b.bounds.Min.Y < vl.y0-6.0 || b.bounds.Max.Y > vl.y1+6.0 {
					continue
				}
				if math.Abs(b.bounds.Min.X-vl.x0) <= 4.0 && b.bounds.Width() >= 4.0 {
					matched = append(matched, b)
				}
			}
			if len(matched) > len(hBars) {
				hBars = matched
				bestBaseX = vl.x0
			}
		}
		if len(hBars) >= 2 {
			minH, maxH, sumH := math.Inf(1), 0.0, 0.0
			minBY, maxBY, maxBX := math.Inf(1), math.Inf(-1), math.Inf(-1)
			for _, b := range hBars {
				h := b.bounds.Height()
				minH = min(minH, h)
				maxH = max(maxH, h)
				sumH += h
				minBY = min(minBY, b.bounds.Min.Y)
				maxBY = max(maxBY, b.bounds.Max.Y)
				maxBX = max(maxBX, b.bounds.Max.X)
			}
			avgH := sumH / float64(len(hBars))
			plotMinY, plotMaxY, plotMaxX := minBY, maxBY, maxBX
			hasAxisSupport := false
			for _, vl := range vLines {
				if math.Abs(vl.x0-bestBaseX) <= 4.0 && vl.y1-vl.y0 >= (maxBY-minBY)*0.80 {
					plotMinY = min(plotMinY, vl.y0)
					plotMaxY = max(plotMaxY, vl.y1)
				}
			}
			for _, hl := range hLines {
				if hl.y0 >= maxBY-10.0 && hl.x0 <= bestBaseX+6.0 && hl.x1-hl.x0 >= (maxBX-bestBaseX)*0.60 {
					hasAxisSupport = true
					plotMaxY = max(plotMaxY, hl.y0)
					plotMaxX = max(plotMaxX, hl.x1)
				}
			}
			plotRect := gfxgo.Rect{Min: gfxgo.Pt(bestBaseX, plotMinY), Max: gfxgo.Pt(plotMaxX, plotMaxY)}
			if maxH <= minH*2.2+4.0 {
				slices.SortFunc(hBars, func(a, b barRect) int { return cmp.Compare(a.bounds.Min.Y, b.bounds.Min.Y) })
				outBox := bounds
				xSlope, xIntercept, xTickCnt, hasXScale := calibrateXScale(plotRect, &outBox)
				if xTickCnt >= 2 {
					hasAxisSupport = true
				}
				if hasAxisSupport {
					title := extractTitle(plotRect, &outBox)
					cats := make([]string, len(hBars))
					vals := make([]float64, len(hBars))
					catHits, valHits := 0, 0
					for i, b := range hBars {
						bestCat := -1
						bestDY := math.Inf(1)
						for si, sp := range spans {
							if usedSpan[si] {
								continue
							}
							if sp.bounds.Max.X <= bestBaseX+2.0 && bestBaseX-sp.bounds.Max.X <= 64.0 {
								dy := math.Abs(sp.bounds.Center().Y - b.bounds.Center().Y)
								if dy <= max(avgH*0.9, 14.0) && dy < bestDY {
									bestDY = dy
									bestCat = si
								}
							}
						}
						if bestCat >= 0 {
							consumeSpan(bestCat, &outBox)
							cats[i] = spans[bestCat].text
							catHits++
						} else {
							cats[i] = fmt.Sprintf("类别%d", i+1)
						}
						val := math.Round(b.bounds.Width()*10.0) / 10.0
						if hasXScale {
							val = math.Round((xIntercept+xSlope*b.bounds.Width())*100.0) / 100.0
						}
						for si, sp := range spans {
							if usedSpan[si] {
								continue
							}
							if sp.bounds.Min.X >= b.bounds.Max.X-2.0 && sp.bounds.Min.X-b.bounds.Max.X <= 24.0 && math.Abs(sp.bounds.Center().Y-b.bounds.Center().Y) <= max(avgH*0.8, 12.0) {
								if fv, okN := ooxChartParseLabelNumber(sp.text); okN {
									val = fv
									consumeSpan(si, &outBox)
									valHits++
									break
								}
							}
						}
						vals[i] = val
					}
					if hasXScale || valHits*2 >= len(hBars) || catHits*2 >= len(hBars) {
						var fillCopy *ooxgo.ScenePaint
						if hBars[0].fill != nil {
							cp := *hBars[0].fill
							fillCopy = &cp
						}
						sName := title
						if sName == "" {
							sName = "系列1"
						}
						ch := &ooxgo.Chart{
							Type:       ooxgo.ChartBarHorizontal,
							Grouping:   "clustered",
							Title:      title,
							Legend:     ooxgo.ChartLegend{Position: "none"},
							DataLabels: &ooxgo.ChartDataLabels{ShowValue: valHits > 0},
							Series: []ooxgo.ChartSeries{{
								Name:       sName,
								Categories: cats,
								Values:     vals,
								Fill:       fillCopy,
							}},
						}
						return ch, outBox, consumed, true
					}
				}
			}
		}
	}
	if len(hLines) >= 1 {
		var mainXAxis axisSeg
		hasXAxis := false
		for _, hl := range hLines {
			if hl.x1-hl.x0 >= bounds.Width()*0.45 && (!hasXAxis || hl.y0 > mainXAxis.y0) {
				mainXAxis = hl
				hasXAxis = true
			}
		}
		if hasXAxis {
			plotMinX, plotMaxX, plotMaxY := mainXAxis.x0, mainXAxis.x1, mainXAxis.y0
			plotMinY := bounds.Min.Y
			hasYAxis := false
			for _, vl := range vLines {
				if vl.x0 <= mainXAxis.x0+12.0 && vl.y1 >= mainXAxis.y0-8.0 && vl.y1-vl.y0 >= bounds.Height()*0.35 {
					hasYAxis = true
					plotMinX = min(plotMinX, vl.x0)
					plotMinY = vl.y0
				}
			}
			gridCnt := 0
			for _, hl := range hLines {
				if hl.y0 < mainXAxis.y0-8.0 && hl.x1-hl.x0 >= (mainXAxis.x1-mainXAxis.x0)*0.80 {
					gridCnt++
					plotMinY = min(plotMinY, hl.y0)
				}
			}
			if hasYAxis || gridCnt >= 2 {
				plotRect := gfxgo.Rect{Min: gfxgo.Pt(plotMinX, plotMinY), Max: gfxgo.Pt(plotMaxX, plotMaxY)}
				expPlot := gfxgo.Rect{Min: gfxgo.Pt(plotRect.Min.X-6.0, plotRect.Min.Y-6.0), Max: gfxgo.Pt(plotRect.Max.X+6.0, plotRect.Max.Y+6.0)}
				type lineSeriesCand struct {
					pts      []gfxgo.Point
					colorKey uint32
					stroke   *ooxgo.SceneStroke
				}
				var lineSeries []lineSeriesCand
				type rawSeg struct {
					p0, p1   gfxgo.Point
					colorKey uint32
					stroke   *ooxgo.SceneStroke
				}
				var looseSegs []rawSeg
				for _, p := range paths {
					if p.stroke == nil || p.fill != nil {
						continue
					}
					if p.isLine {
						if !ooxBoxCenterInRect(p.bounds, expPlot) {
							continue
						}
						if math.Abs(p.p1.Y-p.p0.Y) <= 1.5 && math.Abs(p.p1.X-p.p0.X) >= plotRect.Width()*0.75 {
							continue
						}
						if math.Abs(p.p1.X-p.p0.X) <= 1.5 && math.Abs(p.p1.Y-p.p0.Y) >= plotRect.Height()*0.55 {
							continue
						}
						a, b := p.p0, p.p1
						if b.X < a.X {
							a, b = b, a
						}
						if b.X-a.X <= 1.0 {
							continue
						}
						ck, ok := ooxChartColorKey(&p.stroke.Paint)
						if !ok {
							ck = 0
						}
						looseSegs = append(looseSegs, rawSeg{p0: a, p1: b, colorKey: ck, stroke: p.stroke})
						continue
					}
					if p.custom && !p.path.Empty() && ooxRectContainsRect(expPlot, p.bounds, 4.0) {
						pts, closed := ooxChartSamplePathPoints(p.path)
						if closed || len(pts) < 3 {
							continue
						}
						mono := true
						for k := 1; k < len(pts); k++ {
							if pts[k].X <= pts[k-1].X+0.5 {
								mono = false
								break
							}
						}
						if !mono {
							continue
						}
						ck, _ := ooxChartColorKey(&p.stroke.Paint)
						lineSeries = append(lineSeries, lineSeriesCand{pts: pts, colorKey: ck, stroke: p.stroke})
					}
				}
				if len(looseSegs) >= 2 {
					byClr := make(map[uint32][]rawSeg)
					var clrOrder []uint32
					for _, sg := range looseSegs {
						if _, exists := byClr[sg.colorKey]; !exists {
							clrOrder = append(clrOrder, sg.colorKey)
						}
						byClr[sg.colorKey] = append(byClr[sg.colorKey], sg)
					}
					for _, ck := range clrOrder {
						segs := byClr[ck]
						slices.SortFunc(segs, func(a, b rawSeg) int { return cmp.Compare(a.p0.X, b.p0.X) })
						chain := []gfxgo.Point{segs[0].p0, segs[0].p1}
						for _, sg := range segs[1:] {
							tail := chain[len(chain)-1]
							if math.Hypot(sg.p0.X-tail.X, sg.p0.Y-tail.Y) <= 4.0 && sg.p1.X > tail.X+0.5 {
								chain = append(chain, sg.p1)
							}
						}
						if len(chain) >= 3 {
							lineSeries = append(lineSeries, lineSeriesCand{pts: chain, colorKey: ck, stroke: segs[0].stroke})
						}
					}
				}
				if len(lineSeries) >= 1 && len(lineSeries) <= 6 {
					refPts := lineSeries[0].pts
					outBox := bounds
					ySlope, yIntercept, _, hasYScale := calibrateYScale(plotRect, &outBox)
					title := extractTitle(plotRect, &outBox)
					legendNames := matchLegendNames(plotRect, &outBox)
					cats := make([]string, len(refPts))
					catHits := 0
					for pi, pt := range refPts {
						bestSI := -1
						bestDX := math.Inf(1)
						for si, sp := range spans {
							if usedSpan[si] {
								continue
							}
							if sp.bounds.Min.Y >= plotMaxY-2.0 && sp.bounds.Min.Y-plotMaxY <= 30.0 {
								dx := math.Abs(sp.bounds.Center().X - pt.X)
								if dx <= 28.0 && dx < bestDX {
									bestDX = dx
									bestSI = si
								}
							}
						}
						if bestSI >= 0 {
							consumeSpan(bestSI, &outBox)
							cats[pi] = spans[bestSI].text
							catHits++
						} else {
							cats[pi] = fmt.Sprintf("点%d", pi+1)
						}
					}
					seriesList := make([]ooxgo.ChartSeries, 0, len(lineSeries))
					valHits := 0
					for si, ls := range lineSeries {
						if len(ls.pts) != len(refPts) {
							continue
						}
						vals := make([]float64, len(ls.pts))
						for pi, pt := range ls.pts {
							h := plotMaxY - pt.Y
							val := math.Round(h*10.0) / 10.0
							if hasYScale {
								val = math.Round((yIntercept+ySlope*h)*100.0) / 100.0
							}
							for sIdx, sp := range spans {
								if usedSpan[sIdx] {
									continue
								}
								if math.Abs(sp.bounds.Center().X-pt.X) <= 16.0 && sp.bounds.Max.Y <= pt.Y+6.0 && pt.Y-sp.bounds.Max.Y <= 20.0 {
									if fv, okN := ooxChartParseLabelNumber(sp.text); okN {
										val = fv
										consumeSpan(sIdx, &outBox)
										valHits++
										break
									}
								}
							}
							vals[pi] = val
						}
						sName := legendNames[ls.colorKey]
						if sName == "" {
							if len(lineSeries) == 1 && title != "" {
								sName = title
							} else {
								sName = fmt.Sprintf("系列%d", si+1)
							}
						}
						var stCopy *ooxgo.SceneStroke
						if ls.stroke != nil {
							cp := *ls.stroke
							stCopy = &cp
						}
						seriesList = append(seriesList, ooxgo.ChartSeries{
							Name:       sName,
							Categories: cats,
							Values:     vals,
							Stroke:     stCopy,
							Marker:     "circle",
						})
					}
					if len(seriesList) > 0 && (hasYScale || valHits >= 2 || catHits >= 2) {
						legendPos := "b"
						if len(seriesList) == 1 && len(legendNames) == 0 {
							legendPos = "none"
						}
						ch := &ooxgo.Chart{
							Type:       ooxgo.ChartLine,
							Grouping:   "standard",
							Title:      title,
							Legend:     ooxgo.ChartLegend{Position: legendPos},
							Series:     seriesList,
							DataLabels: &ooxgo.ChartDataLabels{ShowValue: valHits > 0},
						}
						return ch, outBox, consumed, true
					}
				}
			}
		}
	}
	return nil, gfxgo.Rect{}, nil, false
}

// ooxExtractPageChartsContext 支持上下文取消与空间网格剪枝的页面矢量聚类原生图表识别
// 入参: ctx 取消上下文, ep 页面提取结果, texts 待匹配正文文本
// 返回: []ooxExtractedChart 原生图表切片, map[int]bool 已消费路径下标集, map[int]bool 已消费文本order集
func ooxExtractPageChartsContext(ctx context.Context, ep *ooxExtractedPage, texts []ooxExtractedText) ([]ooxExtractedChart, map[int]bool, map[int]bool) {
	if ep == nil || len(ep.paths) < 2 {
		return nil, nil, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, nil, nil
	}
	var candIdx []int
	for si, sp := range ep.paths {
		if si&1023 == 0 && ctx != nil && ctx.Err() != nil {
			return nil, nil, nil
		}
		if !finite(sp.bounds.Min.X) || !finite(sp.bounds.Min.Y) || !finite(sp.bounds.Max.X) || !finite(sp.bounds.Max.Y) {
			continue
		}
		if sp.bounds.Width() >= ep.width*0.94 && sp.bounds.Height() >= ep.height*0.88 && sp.stroke == nil {
			continue
		}
		if sp.bounds.Width() < 0.25 && sp.bounds.Height() < 0.25 {
			continue
		}
		candIdx = append(candIdx, si)
	}
	if len(candIdx) < 2 {
		return nil, nil, nil
	}
	sort.SliceStable(candIdx, func(i, j int) bool {
		return ep.paths[candIdx[i]].bounds.Min.X < ep.paths[candIdx[j]].bounds.Min.X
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
	union := func(a, b int) {
		ra := find(a)
		rb := find(b)
		if ra != rb {
			parent[ra] = rb
		}
	}
	pad := max(10.0, ep.width*0.018)
	cell := pad
	type gridKey struct{ x, y int }
	type gridBucket struct {
		rep     int
		bounds  gfxgo.Rect
		members []int
	}
	buckets := make(map[gridKey]*gridBucket, len(candIdx))
	var bucketKeys []gridKey
	var largeIdxs []int
	for i, si := range candIdx {
		if i&1023 == 0 && ctx != nil && ctx.Err() != nil {
			return nil, nil, nil
		}
		b := ep.paths[si].bounds
		fMinX := math.Floor(b.Min.X / cell)
		fMaxX := math.Floor(b.Max.X / cell)
		fMinY := math.Floor(b.Min.Y / cell)
		fMaxY := math.Floor(b.Max.Y / cell)
		spanX := fMaxX - fMinX + 1
		spanY := fMaxY - fMinY + 1
		if !finite(spanX) || !finite(spanY) || spanX <= 0 || spanY <= 0 || spanX > 64 || spanY > 64 || spanX*spanY > 64 || math.Abs(fMinX) > 1e8 || math.Abs(fMaxX) > 1e8 || math.Abs(fMinY) > 1e8 || math.Abs(fMaxY) > 1e8 {
			largeIdxs = append(largeIdxs, i)
			continue
		}
		minCX, maxCX := int(fMinX), int(fMaxX)
		minCY, maxCY := int(fMinY), int(fMaxY)
		for cx := minCX; cx <= maxCX; cx++ {
			for cy := minCY; cy <= maxCY; cy++ {
				gk := gridKey{x: cx, y: cy}
				bk := buckets[gk]
				if bk == nil {
					bk = &gridBucket{rep: i, bounds: b, members: []int{i}}
					buckets[gk] = bk
					bucketKeys = append(bucketKeys, gk)
				} else {
					union(i, bk.rep)
					bk.bounds = bk.bounds.Union(b)
					bk.members = append(bk.members, i)
				}
			}
		}
	}
	neighborOffsets := [4]gridKey{{1, 0}, {0, 1}, {1, 1}, {-1, 1}}
	steps := 0
	for _, gk := range bucketKeys {
		steps++
		if steps&1023 == 0 && ctx != nil && ctx.Err() != nil {
			return nil, nil, nil
		}
		bk1 := buckets[gk]
		exp1 := gfxgo.Rect{Min: gfxgo.Pt(bk1.bounds.Min.X-pad, bk1.bounds.Min.Y-pad), Max: gfxgo.Pt(bk1.bounds.Max.X+pad, bk1.bounds.Max.Y+pad)}
		for oi, off := range neighborOffsets {
			bk2 := buckets[gridKey{x: gk.x + off.x, y: gk.y + off.y}]
			if bk2 == nil || find(bk1.rep) == find(bk2.rep) {
				continue
			}
			if exp1.Intersect(bk2.bounds).Empty() {
				continue
			}
			if oi < 2 {
				union(bk1.rep, bk2.rep)
				continue
			}
			exp2 := gfxgo.Rect{Min: gfxgo.Pt(bk2.bounds.Min.X-pad, bk2.bounds.Min.Y-pad), Max: gfxgo.Pt(bk2.bounds.Max.X+pad, bk2.bounds.Max.Y+pad)}
			var near1, near2 []int
			for _, a := range bk1.members {
				if !ep.paths[candIdx[a]].bounds.Intersect(exp2).Empty() {
					near1 = append(near1, a)
				}
			}
			if len(near1) == 0 {
				continue
			}
			for _, b := range bk2.members {
				if !ep.paths[candIdx[b]].bounds.Intersect(exp1).Empty() {
					near2 = append(near2, b)
				}
			}
			if len(near2) == 0 {
				continue
			}
			merged := false
			for _, a := range near1 {
				ba := ep.paths[candIdx[a]].bounds
				expA := gfxgo.Rect{Min: gfxgo.Pt(ba.Min.X-pad, ba.Min.Y-pad), Max: gfxgo.Pt(ba.Max.X+pad, ba.Max.Y+pad)}
				for _, b := range near2 {
					steps++
					if steps&1023 == 0 && ctx != nil && ctx.Err() != nil {
						return nil, nil, nil
					}
					if !expA.Intersect(ep.paths[candIdx[b]].bounds).Empty() {
						union(bk1.rep, bk2.rep)
						merged = true
						break
					}
				}
				if merged {
					break
				}
			}
		}
	}
	if len(largeIdxs) > 0 {
		compBounds := make(map[int]gfxgo.Rect)
		compMembers := make(map[int][]int)
		for i, si := range candIdx {
			r := find(i)
			b := ep.paths[si].bounds
			if _, ok := compBounds[r]; !ok {
				compBounds[r] = b
			} else {
				compBounds[r] = compBounds[r].Union(b)
			}
			compMembers[r] = append(compMembers[r], i)
		}
		for _, li := range largeIdxs {
			if ctx != nil && ctx.Err() != nil {
				return nil, nil, nil
			}
			ba := ep.paths[candIdx[li]].bounds
			expA := gfxgo.Rect{Min: gfxgo.Pt(ba.Min.X-pad, ba.Min.Y-pad), Max: gfxgo.Pt(ba.Max.X+pad, ba.Max.Y+pad)}
			for root, cb := range compBounds {
				if find(li) == find(root) || expA.Intersect(cb).Empty() {
					continue
				}
				for _, m := range compMembers[root] {
					steps++
					if steps&1023 == 0 && ctx != nil && ctx.Err() != nil {
						return nil, nil, nil
					}
					if !expA.Intersect(ep.paths[candIdx[m]].bounds).Empty() {
						union(li, root)
						break
					}
				}
			}
		}
	}
	groups := make(map[int][]int)
	var groupOrder []int
	for i := range candIdx {
		r := find(i)
		if _, ok := groups[r]; !ok {
			groupOrder = append(groupOrder, r)
		}
		groups[r] = append(groups[r], candIdx[i])
	}
	var charts []ooxExtractedChart
	usedPaths := make(map[int]bool)
	usedTexts := make(map[int]bool)
	for _, root := range groupOrder {
		if ctx != nil && ctx.Err() != nil {
			return nil, nil, nil
		}
		gIdxs := groups[root]
		if len(gIdxs) < 2 {
			continue
		}
		sub := make([]ooxExtractedPath, 0, len(gIdxs))
		ub := ep.paths[gIdxs[0]].bounds
		minOrd := ep.paths[gIdxs[0]].order
		for _, si := range gIdxs {
			sp := ep.paths[si]
			sub = append(sub, sp)
			ub = ub.Union(sp.bounds)
			if sp.order < minOrd {
				minOrd = sp.order
			}
		}
		padX := max(ub.Width()*0.45, 72.0)
		padY := max(ub.Height()*0.45, 72.0)
		textZone := gfxgo.Rect{
			Min: gfxgo.Pt(ub.Min.X-padX, ub.Min.Y-padY),
			Max: gfxgo.Pt(ub.Max.X+padX, ub.Max.Y+padY),
		}
		var remTexts []ooxExtractedText
		for _, tx := range texts {
			if !usedTexts[tx.order] && !tx.bounds.Intersect(textZone).Empty() {
				remTexts = append(remTexts, tx)
			}
		}
		if ch, chBox, chTextOrds, ok := ooxDetectStructuredChartCluster(sub, remTexts, ub); ok && ch != nil {
			charts = append(charts, ooxExtractedChart{bounds: chBox, chart: ch, order: minOrd})
			for _, si := range gIdxs {
				usedPaths[si] = true
			}
			maps.Copy(usedTexts, chTextOrds)
		}
	}
	return charts, usedPaths, usedTexts
}

// ooxWriteChartsToSheet 将单页识别出的原生结构化图表按锚点行列精确定位写入XLSX工作表
// 入参: sh 目标工作表, charts 原生图表切片, ep 单页提取结果, usedRows 已占用行数, contentMinX 内容区左基准pt, anchors 行Y锚点切片
func ooxWriteChartsToSheet(sh *ooxgo.Sheet, charts []ooxExtractedChart, ep *ooxExtractedPage, usedRows int, contentMinX float64, anchors []ooxXLSXRowAnchor) {
	if sh == nil || len(charts) == 0 {
		return
	}
	maxCol := 0
	for c := range sh.ColWidths {
		if c+1 > maxCol {
			maxCol = c + 1
		}
	}
	if maxCol <= 0 {
		maxCol = 6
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
	resolveCol := func(xPt float64) (int, float64) {
		relX := max(xPt-contentMinX, 0.0)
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
	resolveRow := func(yPt float64) (int, float64) {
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
			return anchors[len(anchors)-1].row + 1, 0
		}
		return max(usedRows, 0), 0
	}
	for i, ch := range charts {
		if ch.chart == nil {
			continue
		}
		fc, fco := resolveCol(ch.bounds.Min.X)
		fr, fro := resolveRow(ch.bounds.Min.Y)
		w := max(ch.bounds.Width(), 180.0)
		h := max(ch.bounds.Height(), 120.0)
		if ep != nil && ep.width > 0 {
			w = min(w, ep.width)
		}
		name := ch.chart.Title
		if name == "" {
			name = fmt.Sprintf("Chart %d", i+1)
		}
		sh.AddChart(ooxgo.SheetChart{
			Name:       name,
			FromCol:    fc,
			FromColOff: fco,
			FromRow:    fr,
			FromRowOff: fro,
			Width:      w,
			Height:     h,
			OneCell:    true,
			Chart:      ch.chart,
		})
	}
}

// ooxInferDocStyleProfile 按采样页正文众数字体、字号、行距及1至6级标题实测样式构建定制WordDocDefaults与WordStyleDef集合
// 入参: pages 采样页面列表, bodySize 正文众数字号pt, outlineLevels 大纲标题层级映射
// 返回: *ooxgo.WordDocDefaults 全局文档默认样式, []ooxgo.WordStyleDef 定制Normal与Heading1至6样式列表
func ooxInferDocStyleProfile(pages []*ooxExtractedPage, bodySize float64, outlineLevels map[string]int) (*ooxgo.WordDocDefaults, []ooxgo.WordStyleDef) {
	if !finite(bodySize) || bodySize < 6.0 || bodySize > 24.0 {
		bodySize = 10.5
	}
	eaCounts := make(map[string]int)
	asciiCounts := make(map[string]int)
	colorCounts := make(map[gfxgo.Color]int)
	var bodyPitches []float64
	type headSample struct {
		eaCounts    map[string]int
		asciiCounts map[string]int
		sizes       []float64
		boldCount   int
		totalCount  int
		colors      map[gfxgo.Color]int
		alignCounts map[string]int
	}
	var headSamples [7]headSample
	for lvl := 1; lvl <= 6; lvl++ {
		headSamples[lvl] = headSample{
			eaCounts:    make(map[string]int),
			asciiCounts: make(map[string]int),
			colors:      make(map[gfxgo.Color]int),
			alignCounts: make(map[string]int),
		}
	}
	for _, ep := range pages {
		if ep == nil {
			continue
		}
		lines := ooxPageVisualLines(ep)
		var prevBody *ooxVisualLine
		for i := range lines {
			ln := &lines[i]
			tr := strings.TrimSpace(ln.text)
			if tr == "" || len(ln.items) == 0 {
				continue
			}
			if ep.height > 0 && (ln.bounds.Max.Y <= ep.height*0.08 || ln.bounds.Min.Y >= ep.height*0.92) {
				continue
			}
			lvl := 0
			if ln.items[0].semHeading >= 1 && ln.items[0].semHeading <= 6 {
				lvl = ln.items[0].semHeading
			} else if len(outlineLevels) > 0 {
				if ol, ok := outlineLevels[ooxNormalizeHeadingKey(tr)]; ok {
					lvl = ol
				}
			}
			if lvl == 0 && utf8.RuneCountInString(tr) <= 48 && ooxIsFigureOrTableCaption(tr) == "" {
				if ln.fontSize >= bodySize*1.45 {
					lvl = 1
				} else if ln.fontSize >= bodySize*1.22 {
					lvl = 2
				} else if ln.fontSize >= bodySize*1.08 && ln.boldRatio >= 0.7 {
					lvl = 3
				}
			}
			if lvl >= 1 && lvl <= 6 {
				hs := &headSamples[lvl]
				hs.totalCount++
				if ln.boldRatio >= 0.5 {
					hs.boldCount++
				}
				hs.sizes = append(hs.sizes, ln.fontSize)
				align := "left"
				if ep.width > 0 {
					lGap := ln.bounds.Min.X
					rGap := ep.width - ln.bounds.Max.X
					if ln.bounds.Width() < ep.width*0.72 && lGap > 24 && rGap > 24 && math.Abs(lGap-rGap) <= max(ep.width*0.08, 14.0) {
						align = "center"
					}
				}
				hs.alignCounts[align]++
				for _, it := range ln.items {
					w := max(utf8.RuneCountInString(strings.TrimSpace(it.text)), 1)
					aF, eF := it.fontAscii, it.fontEastAsia
					if aF == "" && eF == "" {
						aF, eF = ooxSplitRunFonts(it.fontFamily)
					}
					if eF != "" {
						hs.eaCounts[eF] += w
					}
					if aF != "" {
						hs.asciiCounts[aF] += w
					}
					hs.colors[it.color] += w
				}
				prevBody = nil
				continue
			}
			if math.Abs(ln.fontSize-bodySize) <= 1.5 {
				for _, it := range ln.items {
					w := max(utf8.RuneCountInString(strings.TrimSpace(it.text)), 1)
					aF, eF := it.fontAscii, it.fontEastAsia
					if aF == "" && eF == "" {
						aF, eF = ooxSplitRunFonts(it.fontFamily)
					}
					if eF != "" {
						eaCounts[eF] += w
					}
					if aF != "" {
						asciiCounts[aF] += w
					}
					colorCounts[it.color] += w
				}
				if prevBody != nil && ln.bounds.Min.Y > prevBody.bounds.Min.Y && math.Abs(ln.bounds.Min.X-prevBody.bounds.Min.X) <= max(bodySize*3.0, 36.0) {
					pitch := ln.baselineY - prevBody.baselineY
					if pitch <= 0 {
						pitch = ln.bounds.Center().Y - prevBody.bounds.Center().Y
					}
					if pitch >= bodySize*1.0 && pitch <= bodySize*2.4 {
						bodyPitches = append(bodyPitches, pitch)
					}
				}
				prevBody = ln
			} else {
				prevBody = nil
			}
		}
	}
	pickTopStr := func(m map[string]int, fallback string) string {
		best, bestC := fallback, 0
		for k, c := range m {
			if c > bestC || (c == bestC && k < best) {
				best, bestC = k, c
			}
		}
		return best
	}
	pickTopColor := func(m map[gfxgo.Color]int, fallback gfxgo.Color) gfxgo.Color {
		best, bestC := fallback, 0
		lessColor := func(a, b gfxgo.Color) bool {
			if a.R != b.R {
				return a.R < b.R
			}
			if a.G != b.G {
				return a.G < b.G
			}
			if a.B != b.B {
				return a.B < b.B
			}
			return a.A < b.A
		}
		for k, c := range m {
			if c > bestC || (c == bestC && bestC > 0 && lessColor(k, best)) {
				best, bestC = k, c
			}
		}
		return best
	}
	bodyEA := pickTopStr(eaCounts, "宋体")
	bodyAscii := pickTopStr(asciiCounts, "Times New Roman")
	bodyClr := pickTopColor(colorCounts, gfxgo.Black)
	lineMult := 1.15
	if len(bodyPitches) > 0 {
		sort.Float64s(bodyPitches)
		medPitch := bodyPitches[len(bodyPitches)/2]
		lineMult = min(max(medPitch/bodySize, 1.05), 1.85)
	}
	bodyRun := &ooxgo.WordRun{
		FontFamily:   bodyEA,
		FontASCII:    bodyAscii,
		FontHighANSI: bodyAscii,
		FontEastAsia: bodyEA,
		FontCS:       bodyAscii,
		FontSize:     math.Round(bodySize*2.0) / 2.0,
		Color:        bodyClr,
	}
	bodyPara := &ooxgo.WordParagraph{
		LineSpacing:         math.Round(lineMult*100.0) / 100.0,
		SpaceBefore:         0,
		SpaceAfter:          0,
		ExplicitSpaceBefore: true,
		ExplicitSpaceAfter:  true,
	}
	defaults := &ooxgo.WordDocDefaults{
		Run:       bodyRun,
		Paragraph: bodyPara,
	}
	styles := make([]ooxgo.WordStyleDef, 0, 7)
	styles = append(styles, ooxgo.WordStyleDef{
		ID:             "Normal",
		Type:           "paragraph",
		Name:           "Normal",
		IsDefault:      true,
		QuickFormat:    true,
		HasQuickFormat: true,
		UIPriority:     0,
		HasUIPriority:  true,
		Run:            bodyRun,
		Paragraph:      bodyPara,
	})
	defaultScales := [7]float64{1.0, 1.60, 1.35, 1.18, 1.08, 1.04, 1.00}
	for lvl := 1; lvl <= 6; lvl++ {
		hs := headSamples[lvl]
		hSize := math.Round(bodySize*defaultScales[lvl]*2.0) / 2.0
		hEA := bodyEA
		hAscii := bodyAscii
		hBold := true
		hClr := bodyClr
		hAlign := "left"
		if hs.totalCount > 0 {
			sort.Float64s(hs.sizes)
			hSize = math.Round(hs.sizes[len(hs.sizes)/2]*2.0) / 2.0
			hEA = pickTopStr(hs.eaCounts, bodyEA)
			hAscii = pickTopStr(hs.asciiCounts, bodyAscii)
			hBold = hs.boldCount*2 >= hs.totalCount
			hClr = pickTopColor(hs.colors, bodyClr)
			hAlign = pickTopStr(hs.alignCounts, "left")
		}
		sb := max(math.Round(hSize*0.65), 6.0)
		sa := max(math.Round(hSize*0.25), 2.0)
		styles = append(styles, ooxgo.WordStyleDef{
			ID:             "Heading" + strconv.Itoa(lvl),
			Type:           "paragraph",
			Name:           fmt.Sprintf("heading %d", lvl),
			BasedOn:        "Normal",
			Next:           "Normal",
			QuickFormat:    true,
			HasQuickFormat: true,
			UIPriority:     9,
			HasUIPriority:  true,
			Run: &ooxgo.WordRun{
				FontFamily:   hEA,
				FontASCII:    hAscii,
				FontHighANSI: hAscii,
				FontEastAsia: hEA,
				FontCS:       hAscii,
				FontSize:     hSize,
				Bold:         hBold,
				ExplicitBold: true,
				Color:        hClr,
			},
			Paragraph: &ooxgo.WordParagraph{
				OutlineLevel:        lvl,
				Align:               hAlign,
				ExplicitAlign:       hAlign != "left",
				KeepNext:            true,
				KeepLines:           true,
				SpaceBefore:         sb,
				SpaceAfter:          sa,
				ExplicitSpaceBefore: true,
				ExplicitSpaceAfter:  true,
				LineSpacing:         1.15,
			},
		})
	}
	return defaults, styles
}

// ooxParseFootnoteLinePrefix 解析脚注行首编号标记与正文剩余文本
// 入参: lineText 脚注行原文
// 返回: string 原始标记文本, int 编号序号, string 去除标记后的脚注正文, bool 是否命中脚注编号前缀
func ooxParseFootnoteLinePrefix(lineText string) (string, int, string, bool) {
	tr := strings.TrimSpace(lineText)
	if tr == "" {
		return "", 0, "", false
	}
	firstR, sz := utf8.DecodeRuneInString(tr)
	if firstR >= '①' && firstR <= '⑳' {
		rest := strings.TrimSpace(tr[sz:])
		if rest != "" {
			return string(firstR), int(firstR-'①') + 1, rest, true
		}
	}
	if firstR == '[' || firstR == '【' || firstR == '(' || firstR == '（' {
		var endIdx int
		switch firstR {
		case '[':
			endIdx = strings.IndexByte(tr[sz:], ']')
		case '(':
			endIdx = strings.IndexByte(tr[sz:], ')')
		case '【':
			endIdx = strings.Index(tr[sz:], "】")
		case '（':
			endIdx = strings.Index(tr[sz:], "）")
		}
		if endIdx > 0 {
			endIdx += sz
			if endIdx-sz <= 3 {
				if n, err := strconv.Atoi(tr[sz:endIdx]); err == nil && n >= 1 && n <= 99 {
					_, csz := utf8.DecodeRuneInString(tr[endIdx:])
					rest := strings.TrimSpace(tr[endIdx+csz:])
					if rest != "" {
						return tr[:endIdx+csz], n, rest, true
					}
				}
			}
		}
	}
	i := 0
	for i < len(tr) && i < 2 && tr[i] >= '0' && tr[i] <= '9' {
		i++
	}
	if i > 0 && i < len(tr) {
		n, err := strconv.Atoi(tr[:i])
		if err == nil && n >= 1 && n <= 99 {
			ch := tr[i]
			if ch == '.' || ch == ')' || ch == ' ' || ch == '\t' {
				rest := strings.TrimSpace(tr[i+1:])
				if rest != "" && utf8.RuneCountInString(rest) >= 2 {
					return tr[:i], n, rest, true
				}
			} else if strings.HasPrefix(tr[i:], "、") || strings.HasPrefix(tr[i:], "）") {
				_, csz := utf8.DecodeRuneInString(tr[i:])
				rest := strings.TrimSpace(tr[i+csz:])
				if rest != "" && utf8.RuneCountInString(rest) >= 2 {
					return tr[:i], n, rest, true
				}
			}
		}
	}
	return "", 0, "", false
}

// ooxExtractPageFootnotes 识别页底分隔线下方真脚注区并提取脚注编号、文本、已消费文本order集与分隔线路径下标
// 入参: bodyTexts 页面正文文本, shapes 页面候选矢量路径, mLeft 左边距pt, mBot 下边距pt, contentW 版心宽pt, pageH 页高pt
// 返回: []ooxExtractedFootnote 提取出的真脚注切片, map[int]bool 脚注区文本order集合, int 脚注分隔线路径下标（未找到为-1）
func ooxExtractPageFootnotes(bodyTexts []ooxExtractedText, shapes []ooxExtractedPath, mLeft, mBot, contentW, pageH float64) ([]ooxExtractedFootnote, map[int]bool, int) {
	sepIdx := -1
	sepY := 0.0
	for si, sp := range shapes {
		if ooxIsHorizontalRule(sp, contentW*0.10) && sp.bounds.Width() <= contentW*0.55 && sp.bounds.Min.X <= mLeft+36.0 && sp.bounds.Min.Y >= pageH*0.58 && sp.bounds.Max.Y <= pageH-mBot+14.0 {
			if sepIdx < 0 || sp.bounds.Min.Y > sepY {
				sepIdx = si
				sepY = sp.bounds.Max.Y
			}
		}
	}
	if sepIdx < 0 {
		return nil, nil, -1
	}
	var fnTexts []ooxExtractedText
	for _, tx := range bodyTexts {
		if tx.bounds.Min.Y >= sepY-2.0 && tx.bounds.Max.Y <= pageH-mBot*0.20 {
			fnTexts = append(fnTexts, tx)
		}
	}
	if len(fnTexts) == 0 {
		return nil, nil, -1
	}
	fnLines := ooxClusterTextLinesSorted(fnTexts)
	var notes []ooxExtractedFootnote
	for _, ln := range fnLines {
		if mark, num, rest, ok := ooxParseFootnoteLinePrefix(ln.text); ok {
			notes = append(notes, ooxExtractedFootnote{
				mark:   mark,
				number: num,
				text:   rest,
				bounds: ln.bounds,
			})
			continue
		}
		if len(ln.items) >= 2 {
			firstTxt := strings.TrimSpace(ln.items[0].text)
			if n, err := strconv.Atoi(firstTxt); err == nil && n >= 1 && n <= 99 && ln.items[0].fontSize <= ln.fontSize*0.92 {
				var sb strings.Builder
				for k := 1; k < len(ln.items); k++ {
					if k > 1 && ln.items[k].bounds.Min.X-ln.items[k-1].bounds.Max.X > max(ln.fontSize*0.22, 1.5) && !strings.HasPrefix(ln.items[k].text, " ") {
						sb.WriteByte(' ')
					}
					sb.WriteString(ln.items[k].text)
				}
				if rest := strings.TrimSpace(sb.String()); rest != "" {
					notes = append(notes, ooxExtractedFootnote{
						mark:   firstTxt,
						number: n,
						text:   rest,
						bounds: ln.bounds,
					})
					continue
				}
			}
		}
		if len(notes) > 0 {
			tr := strings.TrimSpace(ln.text)
			if tr != "" {
				last := &notes[len(notes)-1]
				last.text += " " + tr
				last.bounds = last.bounds.Union(ln.bounds)
			}
		}
	}
	if len(notes) == 0 {
		return nil, nil, -1
	}
	consumed := make(map[int]bool, len(fnTexts))
	for _, tx := range fnTexts {
		consumed[tx.order] = true
	}
	return notes, consumed, sepIdx
}

// ooxSanitizeXLSXSheetName 将候选标题清洗为符合Excel规范且在工作簿内唯一（大小写不敏感）的工作表名
// 入参: raw 原始候选标题, pageNum 一基回退页码, used 已用工作表名小写集合
// 返回: string 合法唯一的工作表名称
func ooxSanitizeXLSXSheetName(raw string, pageNum int, used map[string]bool) string {
	var sb strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		switch r {
		case '\\', '/', '?', '*', '[', ']', ':', '\r', '\n', '\t':
			sb.WriteByte(' ')
		default:
			if r >= 0x20 {
				sb.WriteRune(r)
			}
		}
	}
	clean := strings.Join(strings.Fields(sb.String()), " ")
	clean = strings.Trim(clean, "' ")
	runes := []rune(clean)
	if len(runes) > 31 {
		clean = strings.Trim(string(runes[:31]), "' ")
	}
	if utf8.RuneCountInString(clean) < 2 || strings.EqualFold(clean, "history") {
		clean = fmt.Sprintf("第%d页", pageNum)
	}
	if _, err := strconv.ParseFloat(strings.ReplaceAll(clean, ",", ""), 64); err == nil {
		clean = fmt.Sprintf("第%d页", pageNum)
	}
	if used == nil {
		return clean
	}
	cand := clean
	low := strings.ToLower(cand)
	for seq := 2; used[low]; seq++ {
		suf := fmt.Sprintf("_%d", seq)
		baseRunes := []rune(clean)
		maxBase := max(31-utf8.RuneCountInString(suf), 1)
		if len(baseRunes) > maxBase {
			baseRunes = baseRunes[:maxBase]
		}
		cand = strings.TrimRight(string(baseRunes), " '") + suf
		low = strings.ToLower(cand)
	}
	used[low] = true
	return cand
}

// ooxInferXLSXSheetName 按大纲标题、章节标题或页面首行主标题语义生成唯一规范Excel工作表名
// 入参: ep 单页提取结果, lines 过滤页眉页脚后的页面视觉行, pageNum 一基页码, outlineTitle 可选大纲对应标题, used 已用工作表名小写集合
// 返回: string 语义化唯一工作表名
func ooxInferXLSXSheetName(ep *ooxExtractedPage, lines []ooxVisualLine, pageNum int, outlineTitle string, used map[string]bool) string {
	if tr := strings.TrimSpace(outlineTitle); tr != "" {
		return ooxSanitizeXLSXSheetName(tr, pageNum, used)
	}
	pickFromLines := func(candLines []ooxVisualLine) string {
		var picked string
		bestScore := -1.0
		avgFS := 10.0
		if len(candLines) > 0 {
			sumFS := 0.0
			for _, ln := range candLines {
				sumFS += ln.fontSize
			}
			avgFS = max(sumFS/float64(len(candLines)), 8.0)
		}
		topLimit := 0.0
		if ep != nil && ep.height > 0 {
			topLimit = ep.height * 0.42
		}
		for li, ln := range candLines {
			if li >= 6 {
				break
			}
			if topLimit > 0 && ln.bounds.Min.Y > topLimit {
				break
			}
			tr := strings.TrimSpace(ln.text)
			rc := utf8.RuneCountInString(tr)
			if rc < 2 || rc > 42 || ooxIsPageNumberText(tr) {
				continue
			}
			if _, isNum := ooxChartParseLabelNumber(tr); isNum {
				continue
			}
			if strings.Contains(tr, "单位：") || strings.Contains(tr, "单位:") || strings.HasPrefix(tr, "制表") || strings.HasPrefix(tr, "日期") {
				continue
			}
			score := float64(6 - li)
			if len(ln.items) > 0 && ln.items[0].semHeading >= 1 && ln.items[0].semHeading <= 3 {
				score += 20.0
			}
			if ln.fontSize >= avgFS*1.18 {
				score += 12.0
			}
			if ln.boldRatio >= 0.5 {
				score += 6.0
			}
			if ep != nil && ep.width > 0 && math.Abs(ln.bounds.Center().X-ep.width*0.5) <= max(ep.width*0.14, 32.0) {
				score += 8.0
			}
			if len(ep.tables) > 0 && ln.bounds.Max.Y <= ep.tables[0].framePt.Min.Y+4.0 {
				score += 10.0
			}
			if score > bestScore {
				bestScore = score
				picked = tr
			}
		}
		return picked
	}
	bestCand := pickFromLines(lines)
	if bestCand == "" && ep != nil && len(ep.texts) > 0 {
		bestCand = pickFromLines(ooxPageVisualLines(ep))
	}
	if bestCand == "" && ep != nil && len(ep.tables) > 0 && len(ep.tables[0].table.Cells) > 0 {
		row0 := ep.tables[0].table.Cells[0]
		if len(row0) > 0 && row0[0].ColSpan >= len(row0) {
			bestCand = strings.TrimSpace(ooxTableCellPlainText(row0[0]))
		}
	}
	return ooxSanitizeXLSXSheetName(bestCand, pageNum, used)
}

// newOOXXLSXStreamSession 创建XLSX流式写出工作簿会话
// 入参: writer 输出流, writeOpts ooxgo写出选项
// 返回: *ooxXLSXStreamSession 流式会话, error 创建错误
func newOOXXLSXStreamSession(writer io.Writer, writeOpts []ooxgo.WriteOption) (*ooxXLSXStreamSession, error) {
	wb, err := ooxgo.NewWorkbookStreamWriter(writer, writeOpts...)
	if err != nil {
		return nil, err
	}
	return &ooxXLSXStreamSession{
		wb:                wb,
		styleCache:        make(map[string]int, 64),
		activeHeaderRow:   -1,
		activeHeaderCount: 1,
		activeTableStart:  -1,
		usedSheetNames:    make(map[string]bool, 32),
	}, nil
}

// newOOXDocxStreamSink 构造基于WordStreamWriter的流式DOCX块接收器
// 入参: sw 已初始化的WordStreamWriter
// 返回: *ooxDocxStreamSink 流式接收器
func newOOXDocxStreamSink(sw *ooxgo.WordStreamWriter) *ooxDocxStreamSink {
	return &ooxDocxStreamSink{sw: sw, nextListID: 1}
}

// newOOXStreamHFFilter 基于前序采样页构建跨页持久页眉页脚过滤器供大文档流式导出使用
// 入参: samplePages 初始采样页面切片
// 返回: *ooxStreamHFFilter 流式页眉页脚过滤器
func newOOXStreamHFFilter(samplePages []*ooxExtractedPage) *ooxStreamHFFilter {
	sampleLines := make([][]ooxVisualLine, len(samplePages))
	lineCounts := make([]int, len(samplePages))
	for i, ep := range samplePages {
		if ep != nil {
			sampleLines[i] = ooxPageVisualLines(ep)
			lineCounts[i] = len(sampleLines[i])
		}
	}
	bodySize := ooxInferBodyFontSize(samplePages)
	hf := ooxDetectDocxHeadersFooters(samplePages, sampleLines)
	hf, runningHeaders := ooxPostProcessHeadersFooters(samplePages, sampleLines, bodySize, hf)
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
	for _, hl := range runningHeaders {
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
	headerBandRatio := 0.13
	footerBandRatio := 0.87
	for pi, ep := range samplePages {
		if ep == nil || ep.height <= 0 {
			continue
		}
		sk := hf.skipByPage[pi]
		if len(sk) == 0 {
			continue
		}
		topLim := ep.height * 0.16
		botLim := ep.height * 0.84
		for li := range sk {
			if li < 0 || li >= len(sampleLines[pi]) {
				continue
			}
			ln := sampleLines[pi][li]
			tr := strings.TrimSpace(ln.text)
			pat, _ := ooxNormalizeHFPattern(tr)
			if ln.bounds.Max.Y <= topLim {
				if tr != "" {
					headerTextSet[tr] = true
				}
				if len(pat) >= 2 {
					headerPatSet[pat] = true
				}
				if r := ln.bounds.Max.Y / ep.height; r+0.01 > headerBandRatio {
					headerBandRatio = min(r+0.01, 0.18)
				}
			} else if ln.bounds.Min.Y >= botLim {
				if tr != "" {
					footerTextSet[tr] = true
				}
				if len(pat) >= 2 {
					footerPatSet[pat] = true
				}
				if r := ln.bounds.Min.Y / ep.height; r-0.01 < footerBandRatio {
					footerBandRatio = max(r-0.01, 0.82)
				}
			}
		}
	}
	return &ooxStreamHFFilter{
		sampleCount:      len(samplePages),
		sampleLineCounts: lineCounts,
		bodySize:         bodySize,
		hf:               hf,
		hasRunningHeader: len(runningHeaders) > 0,
		headerTextSet:    headerTextSet,
		footerTextSet:    footerTextSet,
		headerPatSet:     headerPatSet,
		footerPatSet:     footerPatSet,
		headerBandRatio:  headerBandRatio,
		footerBandRatio:  footerBandRatio,
	}
}

// SkipLines 为流式导出中的任意一页（含采样窗口及第9页至末页）计算需剔除的页眉、页脚、纯页码与Artifact行索引集
// 入参: pageIdx 零基页索引, ep 当前页面提取结果, lines 本页视觉行切片
// 返回: map[int]bool 需跳过的行索引集
func (f *ooxStreamHFFilter) SkipLines(pageIdx int, ep *ooxExtractedPage, lines []ooxVisualLine) map[int]bool {
	if f == nil || ep == nil || len(lines) == 0 {
		return nil
	}
	if pageIdx >= 0 && pageIdx < f.sampleCount && len(lines) == f.sampleLineCounts[pageIdx] {
		return f.hf.skipByPage[pageIdx]
	}
	topLim := ep.height * f.headerBandRatio
	botLim := ep.height * f.footerBandRatio
	var skip map[int]bool
	markSkip := func(li int) {
		if skip == nil {
			skip = make(map[int]bool)
		}
		skip[li] = true
	}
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
		if allArtHeader || allArtFooter {
			markSkip(li)
			continue
		}
		tr := strings.TrimSpace(ln.text)
		pat, _ := ooxNormalizeHFPattern(tr)
		if ln.bounds.Max.Y <= topLim {
			if f.headerTextSet[tr] || (len(pat) >= 2 && f.headerPatSet[pat]) {
				markSkip(li)
				continue
			}
			if ln.fontSize <= max(f.bodySize*1.2, 13.0) {
				if _, isPN := ooxIsPurePageNumberLine(tr); isPN {
					markSkip(li)
					continue
				}
				if f.hasRunningHeader && ln.bounds.Max.Y <= ep.height*0.115 && ln.fontSize <= max(f.bodySize*1.05, 11.5) && utf8.RuneCountInString(tr) <= 50 {
					markSkip(li)
					continue
				}
			}
		}
		if ln.bounds.Min.Y >= botLim {
			if f.footerTextSet[tr] || (len(pat) >= 2 && f.footerPatSet[pat]) {
				markSkip(li)
				continue
			}
			if ln.fontSize <= max(f.bodySize*1.2, 13.0) {
				if _, isPN := ooxIsPurePageNumberLine(tr); isPN {
					markSkip(li)
				}
			}
		}
	}
	return skip
}

// InitHeaderFooter 基于前序采样页面初始化流式XLSX会话的持久页眉页脚过滤器
// 入参: samplePages 初始采样页面切片
func (xs *ooxXLSXStreamSession) InitHeaderFooter(samplePages []*ooxExtractedPage) {
	if xs == nil || len(samplePages) == 0 {
		return
	}
	xs.hfFilter = newOOXStreamHFFilter(samplePages)
}

// SetPageOutlineTitles 注册各零基页码对应的大纲首标题以生成语义化工作表名称
// 入参: titles 零基页索引到大纲标题的映射
func (xs *ooxXLSXStreamSession) SetPageOutlineTitles(titles map[int]string) {
	if xs != nil {
		xs.pageOutlineTitle = titles
	}
}

// SetFixedSheetNames 注册各零基页码对应的先决固定工作表名以确保流式跨页链接与实际建表名一致
// 入参: names 零基页码到规范唯一工作表名映射
func (xs *ooxXLSXStreamSession) SetFixedSheetNames(names map[int]string) {
	if xs != nil {
		xs.fixedSheetNames = names
	}
}

// Resolve 综合PDF语义嵌套深度、左缩进阶梯与编号前缀形态计算多级列表ListID与ListLevel并按需注册WordListDef
// 入参: spec 列表前缀规格, indentPt 相对栏左缘缩进pt, semListLevel PDF语义树L嵌套深度（1起，0未知）, fontSize 字号pt
// 返回: int 注册的ListID, int 零基嵌套级别(0至8), error 列表注册错误
func (m *ooxDocxListManager) Resolve(spec ooxListSpec, indentPt float64, semListLevel int, fontSize float64) (int, int, error) {
	if m == nil || m.register == nil {
		return 0, 0, nil
	}
	lvl := 0
	if semListLevel >= 1 {
		lvl = min(semListLevel-1, 8)
	} else {
		stepTol := max(fontSize*0.85, 8.0)
		if !m.hasIndent || m.lastBullet != spec.bullet && indentPt <= stepTol {
			m.indentLevels = []float64{indentPt}
			m.hasIndent = true
		} else {
			matched := -1
			for idx, base := range m.indentLevels {
				if math.Abs(indentPt-base) <= stepTol {
					matched = idx
					break
				}
			}
			if matched >= 0 {
				lvl = matched
				m.indentLevels = m.indentLevels[:matched+1]
			} else if indentPt > m.indentLevels[len(m.indentLevels)-1]+stepTol {
				m.indentLevels = append(m.indentLevels, indentPt)
				lvl = min(len(m.indentLevels)-1, 8)
			} else {
				for len(m.indentLevels) > 1 && indentPt < m.indentLevels[len(m.indentLevels)-1]-stepTol {
					m.indentLevels = m.indentLevels[:len(m.indentLevels)-1]
				}
				lvl = min(len(m.indentLevels)-1, 8)
			}
		}
		if spec.levelHint > lvl && (indentPt > stepTol || spec.multiSegment || (!spec.bullet && m.orderedID != 0)) {
			lvl = min(spec.levelHint, 8)
		}
	}
	m.lastBullet = spec.bullet
	lvlText := ooxBuildListLevelText(spec, lvl)
	if spec.bullet {
		if m.bulletID == 0 {
			if lvl < len(m.bulletDef.Levels) && lvlText != "" {
				m.bulletDef.Levels[lvl].Text = lvlText
			}
			id, err := m.register(m.bulletDef)
			if err != nil {
				return 0, 0, err
			}
			m.bulletID = id
			m.bulletDef.ID = id
			return m.bulletID, lvl, nil
		}
		if lvl < len(m.bulletDef.Levels) && lvlText != "" && m.bulletDef.Levels[lvl].Text != lvlText {
			m.bulletDef.Levels[lvl].Text = lvlText
			id, err := m.register(m.bulletDef)
			if err != nil {
				return 0, 0, err
			}
			m.bulletID = id
		}
		return m.bulletID, lvl, nil
	}
	if m.orderedID == 0 {
		if lvl < len(m.orderedDef.Levels) && spec.format != "" {
			m.orderedDef.Levels[lvl].Format = spec.format
			if lvlText != "" {
				m.orderedDef.Levels[lvl].Text = lvlText
			}
		}
		id, err := m.register(m.orderedDef)
		if err != nil {
			return 0, 0, err
		}
		m.orderedID = id
		m.orderedDef.ID = id
		return m.orderedID, lvl, nil
	}
	if lvl < len(m.orderedDef.Levels) && spec.format != "" && (m.orderedDef.Levels[lvl].Format != spec.format || (lvlText != "" && m.orderedDef.Levels[lvl].Text != lvlText)) {
		m.orderedDef.Levels[lvl].Format = spec.format
		if lvlText != "" {
			m.orderedDef.Levels[lvl].Text = lvlText
		}
		id, err := m.register(m.orderedDef)
		if err != nil {
			return 0, 0, err
		}
		m.orderedID = id
	}
	return m.orderedID, lvl, nil
}

// SetDecimalStartPage 记录页眉页脚检测出的正文十进制起始零基物理页码以校准流式目录偏移
// 入参: startPage 零基起始页索引
func (bi *ooxDocxBookmarkIndex) SetDecimalStartPage(startPage int) {
	if bi != nil && startPage > bi.decimalStartPage {
		bi.decimalStartPage = startPage
	}
}

// MarkFrontMatterPage 标记封面或目录前置页索引以避免流式TOC预约书签在到达正文前被过早消费
// 入参: pageIdx 零基前置页索引
func (bi *ooxDocxBookmarkIndex) MarkFrontMatterPage(pageIdx int) {
	if bi == nil || pageIdx < 0 {
		return
	}
	if bi.tocPages == nil {
		bi.tocPages = make(map[int]bool)
	}
	bi.tocPages[pageIdx] = true
	if pageIdx+1 > bi.minBodyPage {
		bi.minBodyPage = pageIdx + 1
	}
}

// calibratePageOffset 在预约目录书签命中真实正文标题页时按实测页码校准印刷页偏移量
// 入参: name 已绑定书签名, pageIdx 零基物理页索引
func (bi *ooxDocxBookmarkIndex) calibratePageOffset(name string, pageIdx int) {
	if bi == nil || pageIdx < 0 || bi.hasCalibratedOffset {
		return
	}
	if pNum, ok := bi.reservedPrintedPage[name]; ok && pNum >= 1 {
		if off := pageIdx - (pNum - 1); off >= 0 {
			bi.calibratedOffset = off
			bi.hasCalibratedOffset = true
		}
	}
}

// effectivePageOffset 计算当前流式目录印刷页码到零基物理页索引的生效偏移量
// 返回: int 零基页偏移量
func (bi *ooxDocxBookmarkIndex) effectivePageOffset() int {
	if bi == nil {
		return 0
	}
	if bi.hasCalibratedOffset {
		return bi.calibratedOffset
	}
	if bi.printedRelative {
		return max(bi.decimalStartPage, bi.minBodyPage)
	}
	return 0
}

// EnsureHeadingBookmark 为实际出现的标题段落获取或分配全局唯一书签名并记录映射（按页码优先精确匹配防跨页重名错绑）
// 入参: headingText 标题原文, pageIdx 零基页索引
// 返回: string 绑定书签名
func (bi *ooxDocxBookmarkIndex) EnsureHeadingBookmark(headingText string, pageIdx int) string {
	if bi == nil {
		return ""
	}
	key := ooxNormalizeHeadingKey(headingText)
	if key == "" {
		return ""
	}
	pageCompatible := func(name string) bool {
		if pageIdx < 0 {
			return true
		}
		if targetPage, hasPage := bi.bookmarkPage[name]; hasPage && targetPage != pageIdx {
			return false
		}
		if bi.hasCalibratedOffset {
			if pNum, hasP := bi.reservedPrintedPage[name]; hasP && pNum >= 1 && pNum-1+bi.effectivePageOffset() != pageIdx {
				return false
			}
		}
		return true
	}
	bindHeading := func(name string) string {
		bi.boundNames[name] = true
		bi.calibratePageOffset(name, pageIdx)
		if _, ok := bi.boundHeadingByKey[key]; !ok {
			bi.boundHeadingByKey[key] = name
			bi.boundHeadingOrder = append(bi.boundHeadingOrder, key)
		}
		if pageIdx >= 0 {
			if _, ok := bi.boundHeadingByPage[pageIdx]; !ok {
				bi.boundHeadingByPage[pageIdx] = name
			}
			if _, ok := bi.byPage[pageIdx]; !ok {
				bi.byPage[pageIdx] = name
			}
		}
		return name
	}
	if pageIdx >= 0 {
		if targets := bi.pageTargets[pageIdx]; len(targets) > 0 {
			for _, bm := range targets {
				if bm.name != "" && bm.headingKey == key && !bi.boundNames[bm.name] {
					return bindHeading(bm.name)
				}
			}
			bestPageBM := ""
			bestPageDiff := math.MaxInt
			for _, bm := range targets {
				if bm.name == "" || bm.headingKey == "" || bi.boundNames[bm.name] {
					continue
				}
				if diff, ok := ooxHeadingKeyFuzzyMatch(bm.headingKey, key); ok && diff < bestPageDiff {
					bestPageDiff = diff
					bestPageBM = bm.name
				}
			}
			if bestPageBM != "" {
				return bindHeading(bestPageBM)
			}
		}
	}
	if existing, ok := bi.byHeading[key]; ok && !bi.boundNames[existing] && pageCompatible(existing) {
		return bindHeading(existing)
	}
	bestBM := ""
	bestDiff := math.MaxInt
	for _, rk := range bi.reservedOrder {
		bm := bi.reservedHeadings[rk]
		if bm == "" || bi.boundNames[bm] || !pageCompatible(bm) {
			continue
		}
		if diff, ok := ooxHeadingKeyFuzzyMatch(rk, key); ok && diff < bestDiff {
			bestDiff = diff
			bestBM = bm
		}
	}
	if bestBM != "" {
		if _, exists := bi.byHeading[key]; !exists {
			bi.byHeading[key] = bestBM
			bi.byHeadingOrder = append(bi.byHeadingOrder, key)
		}
		return bindHeading(bestBM)
	}
	name := ooxSanitizeBookmarkName("h_"+strconv.Itoa(bi.nextSeq), bi.usedNames)
	bi.nextSeq++
	if _, exists := bi.byHeading[key]; !exists {
		bi.byHeading[key] = name
		bi.byHeadingOrder = append(bi.byHeadingOrder, key)
	}
	return bindHeading(name)
}

// ResolveTOCTarget 为目录项按确定性优先级查找真实已绑定标题书签或页码映射目标
// 入参: tocLeft 目录条目左侧标题文本, tocPage 目录条目右侧页码文本
// 返回: string 内部锚点URI("#bookmark")，未命中返回空
func (bi *ooxDocxBookmarkIndex) ResolveTOCTarget(tocLeft, tocPage string) string {
	if bi == nil {
		return ""
	}
	key := ooxNormalizeHeadingKey(tocLeft)
	if key != "" {
		if bm, ok := bi.boundHeadingByKey[key]; ok && bm != "" {
			return "#" + bm
		}
		bestBM := ""
		bestDiff := math.MaxInt
		for _, hk := range bi.boundHeadingOrder {
			bm := bi.boundHeadingByKey[hk]
			if bm == "" {
				continue
			}
			if diff, ok := ooxHeadingKeyFuzzyMatch(hk, key); ok && diff < bestDiff {
				bestDiff = diff
				bestBM = bm
			}
		}
		if bestBM != "" {
			return "#" + bestBM
		}
		if bm, ok := bi.byHeading[key]; ok && bm != "" && bi.boundNames[bm] && !bi.fallbackBound[bm] {
			return "#" + bm
		}
		bestBoundBM := ""
		bestBoundDiff := math.MaxInt
		for _, hk := range bi.byHeadingOrder {
			bm := bi.byHeading[hk]
			if bm == "" || !bi.boundNames[bm] || bi.fallbackBound[bm] {
				continue
			}
			if diff, ok := ooxHeadingKeyFuzzyMatch(hk, key); ok && diff < bestBoundDiff {
				bestBoundDiff = diff
				bestBoundBM = bm
			}
		}
		if bestBoundBM != "" {
			return "#" + bestBoundBM
		}
	}
	if pNum, err := strconv.Atoi(strings.TrimSpace(tocPage)); err == nil && pNum >= 1 {
		off := bi.effectivePageOffset()
		if off > 0 {
			if bm, ok := bi.boundHeadingByPage[pNum-1+off]; ok && bm != "" {
				return "#" + bm
			}
			if bm, ok := bi.byPage[pNum-1+off]; ok && bm != "" {
				return "#" + bm
			}
		}
		if bm, ok := bi.boundHeadingByPage[pNum-1]; ok && bm != "" {
			return "#" + bm
		}
		if bm, ok := bi.byPage[pNum-1]; ok && bm != "" {
			return "#" + bm
		}
	}
	if key != "" {
		if bm, ok := bi.byHeading[key]; ok && bm != "" {
			return "#" + bm
		}
	}
	return ""
}

// ReserveTOCTarget 为流式模式前向目录条目预先分配确定性书签锚点并按标题指纹与目标页码双路登记
// 入参: tocLeft 目录条目左侧标题文本, tocPage 目录条目右侧页码文本
// 返回: string 内部锚点URI("#bookmark")
func (bi *ooxDocxBookmarkIndex) ReserveTOCTarget(tocLeft, tocPage string) string {
	return bi.ReserveTOCTargetAt(tocLeft, tocPage, -1)
}

// ReserveTOCTargetAt 在指定目录页索引处为前向目录条目预约书签并记录前置目录页边界以防错位绑定
// 入参: tocLeft 目录条目左侧标题文本, tocPage 目录条目右侧页码文本, tocPageIdx 当前目录零基页索引(-1表示未知)
// 返回: string 内部锚点URI("#bookmark")
func (bi *ooxDocxBookmarkIndex) ReserveTOCTargetAt(tocLeft, tocPage string, tocPageIdx int) string {
	if bi == nil {
		return ""
	}
	if tocPageIdx >= 0 {
		bi.MarkFrontMatterPage(tocPageIdx)
	}
	pNum, pErr := strconv.Atoi(strings.TrimSpace(tocPage))
	if pErr == nil && pNum >= 1 && tocPageIdx >= 0 && pNum-1 <= tocPageIdx {
		bi.printedRelative = true
	}
	key := ooxNormalizeHeadingKey(tocLeft)
	if key != "" {
		if bm, ok := bi.byHeading[key]; ok {
			if pErr == nil && pNum >= 1 {
				if bi.reservedPrintedPage == nil {
					bi.reservedPrintedPage = make(map[string]int)
				}
				if _, hasP := bi.reservedPrintedPage[bm]; !hasP {
					bi.reservedPrintedPage[bm] = pNum
				}
			}
			return "#" + bm
		}
	} else if pErr == nil && pNum >= 1 && !bi.printedRelative {
		if bm, ok := bi.byPage[pNum-1]; ok {
			return "#" + bm
		}
	}
	name := ooxSanitizeBookmarkName("toc_"+strconv.Itoa(bi.nextSeq), bi.usedNames)
	bi.nextSeq++
	if key != "" {
		bi.byHeading[key] = name
		bi.byHeadingOrder = append(bi.byHeadingOrder, key)
		if _, exists := bi.reservedHeadings[key]; !exists {
			bi.reservedOrder = append(bi.reservedOrder, key)
		}
		bi.reservedHeadings[key] = name
	}
	if pErr == nil && pNum >= 1 {
		if bi.reservedPrintedPage == nil {
			bi.reservedPrintedPage = make(map[string]int)
		}
		bi.reservedPrintedPage[name] = pNum
		bi.reservedPending = append(bi.reservedPending, ooxDocxReservedPageTarget{name: name, printedPage: pNum})
		targetIdx := pNum - 1
		if !bi.printedRelative {
			if _, ok := bi.byPage[targetIdx]; !ok {
				bi.byPage[targetIdx] = name
			}
		}
		bi.reservedPageTargets[targetIdx] = append(bi.reservedPageTargets[targetIdx], name)
	}
	return "#" + name
}

// MatchReservedHeading 按确定性顺序与严格匹配策略检查短段落是否命中流式目录预约标题指纹并返回唯一待绑定书签名
// 入参: text 段落原文
// 返回: string 待绑定书签名，未命中返回空
func (bi *ooxDocxBookmarkIndex) MatchReservedHeading(text string) string {
	return bi.MatchReservedHeadingAt(text, -1)
}

// MatchReservedHeadingAt 在指定零基页码处按严格匹配策略绑定流式目录预约标题书签并校准页码偏移
// 入参: text 段落原文, pageIdx 零基页索引(-1表示未知)
// 返回: string 待绑定书签名，未命中返回空
func (bi *ooxDocxBookmarkIndex) MatchReservedHeadingAt(text string, pageIdx int) string {
	if bi == nil || len(bi.reservedHeadings) == 0 || ooxTextLooksLikeProseSentence(text) {
		return ""
	}
	key := ooxNormalizeHeadingKey(text)
	if key == "" || utf8.RuneCountInString(key) > 64 {
		return ""
	}
	if bm, ok := bi.reservedHeadings[key]; ok && !bi.boundNames[bm] {
		bi.boundNames[bm] = true
		bi.calibratePageOffset(bm, pageIdx)
		return bm
	}
	bestBM := ""
	bestDiff := math.MaxInt
	for _, rk := range bi.reservedOrder {
		bm := bi.reservedHeadings[rk]
		if bm == "" || bi.boundNames[bm] {
			continue
		}
		if diff, ok := ooxHeadingKeyStrictReservedMatch(rk, key); ok && diff < bestDiff {
			bestDiff = diff
			bestBM = bm
		}
	}
	if bestBM != "" {
		bi.boundNames[bestBM] = true
		bi.calibratePageOffset(bestBM, pageIdx)
		return bestBM
	}
	return ""
}

// TakePendingPageBookmarks 取出指向指定零基页码且尚未绑定到标题段落的流式目录预约书签名列表
// 入参: pageIdx 零基页索引
// 返回: []string 待回退绑定至本页首段的书签名列表
func (bi *ooxDocxBookmarkIndex) TakePendingPageBookmarks(pageIdx int) []string {
	if bi == nil || pageIdx < 0 || bi.tocPages[pageIdx] || pageIdx < bi.minBodyPage {
		return nil
	}
	if len(bi.reservedPending) == 0 {
		return nil
	}
	off := bi.effectivePageOffset()
	var out []string
	kept := bi.reservedPending[:0]
	for _, it := range bi.reservedPending {
		if bi.boundNames[it.name] {
			continue
		}
		targetIdx := it.printedPage - 1 + off
		if targetIdx == pageIdx {
			bi.boundNames[it.name] = true
			if bi.fallbackBound == nil {
				bi.fallbackBound = make(map[string]bool)
			}
			bi.fallbackBound[it.name] = true
			out = append(out, it.name)
			continue
		}
		if targetIdx > pageIdx {
			kept = append(kept, it)
		}
	}
	bi.reservedPending = kept
	delete(bi.reservedPageTargets, pageIdx)
	return out
}

// PushPage 将单页提取结果即时构建为Slide并流式压缩落盘
// 入参: ctx 取消上下文, idx 零基页序, ep 单页提取结果
// 返回: error 写出或取消错误
func (ps *ooxPPTXStreamSession) PushPage(ctx context.Context, idx int, ep *ooxExtractedPage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	slide := ooxgo.Slide{Name: fmt.Sprintf("Slide %d", idx+1)}
	ooxBuildPPTXSlideContext(ctx, &slide, ep, ps.slideW, ps.slideH)
	return ps.sw.WriteSlide(slide)
}

// Close 注册可选嵌入字体并完成PPTX流式写出封装
// 入参: ctx 取消上下文, embedFonts 可选嵌入字体切片
// 返回: error 关闭或写出错误
func (ps *ooxPPTXStreamSession) Close(ctx context.Context, embedFonts []ooxExportEmbeddedFont) error {
	if ps == nil || ps.sw == nil {
		return nil
	}
	for _, ef := range embedFonts {
		if err := ps.sw.AddEmbeddedFont(ooxgo.PresentationEmbeddedFont{
			Family: ef.family,
			Style:  ef.style,
			Data:   ef.data,
			Subset: true,
		}); err != nil {
			ps.sw.Abort()
			return err
		}
	}
	return ps.sw.CloseContext(ctx)
}

// Abort 异常中止PPTX流式写出并释放临时状态
func (ps *ooxPPTXStreamSession) Abort() {
	if ps != nil && ps.sw != nil {
		ps.sw.Abort()
	}
}

// finalizeActiveTable 对当前已完成跨页拼接的活跃表格整段统一小数位并生成跨页原生SUM公式
func (xs *ooxXLSXStreamSession) finalizeActiveTable() {
	if xs.activeSheet == nil || xs.activeTableStart < 0 || xs.activeTableEnd <= xs.activeTableStart {
		xs.activeTableStart = -1
		xs.activeTableEnd = 0
		xs.activeTableCols = 0
		return
	}
	ooxUniformColumnDecimalFormats(xs.activeSheet, xs.activeTableStart, xs.activeTableEnd, xs.activeTableCols)
	ooxApplySheetSummaryFormulas(xs.activeSheet, xs.activeTableStart, xs.activeTableEnd, xs.activeTableCols)
	xs.activeTableStart = -1
	xs.activeTableEnd = 0
	xs.activeTableCols = 0
}

// flushActive 将当前已完成续表拼接的单张Sheet刷写至WorkbookStreamWriter并立即释放内存
// 返回: error 刷写错误
func (xs *ooxXLSXStreamSession) flushActive() error {
	if xs.activeSheet == nil {
		return nil
	}
	xs.finalizeActiveTable()
	err := ooxWriteSheetToStream(xs.wb, xs.activeName, xs.activeSheet, xs.styleCache)
	xs.activeSheet = nil
	xs.activeName = ""
	xs.activeAnchors = nil
	xs.activeRow = 0
	xs.activeHeaderRow = -1
	xs.activeHeaderCount = 1
	xs.activeMaxCols = 0
	if err == nil {
		xs.writtenSheets++
	}
	return err
}

// PushPage 逐页接收提取结果，执行续表判定、表格/文本/图片/批注填充并在非续表页切换时即时流式刷盘
// 入参: ctx 取消上下文, pageNum 一基页码, ep 单页提取结果, skipLines 可选页眉页脚跳过行集
// 返回: error 写入或刷盘错误
func (xs *ooxXLSXStreamSession) PushPage(ctx context.Context, pageNum int, ep *ooxExtractedPage, skipLines map[int]bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ep == nil {
		return nil
	}
	xs.prevTail = ooxCheckContinuedTableStep(xs.prevTail, ep)
	pageCharts, chartPaths, chartTextOrds := ooxExtractPageChartsContext(ctx, ep, ep.texts)
	if len(chartPaths) > 0 {
		keptPaths := ep.paths[:0]
		for pi, p := range ep.paths {
			if !chartPaths[pi] {
				keptPaths = append(keptPaths, p)
			}
		}
		ep.paths = keptPaths
	}
	if len(chartTextOrds) > 0 {
		keptTexts := ep.texts[:0]
		for _, tx := range ep.texts {
			if !chartTextOrds[tx.order] {
				keptTexts = append(keptTexts, tx)
			}
		}
		ep.texts = keptTexts
		ep.linesReady = false
	}
	rawLines := ooxPageVisualLines(ep)
	if skipLines == nil && xs.hfFilter != nil {
		skipLines = xs.hfFilter.SkipLines(pageNum-1, ep, rawLines)
	}
	var lines []ooxVisualLine
	for li, ln := range rawLines {
		if skipLines[li] || ooxIsContinuedTableCaption(ln.text) {
			continue
		}
		lines = append(lines, ln)
	}
	fixedName := xs.fixedSheetNames[pageNum-1]
	if fixedName == "" && len(ep.tables) == 0 && len(lines) == 0 && len(ep.images) == 0 && len(ep.paths) == 0 && len(ep.comments) == 0 && len(pageCharts) == 0 && (xs.activeSheet != nil || xs.writtenSheets > 0) {
		return nil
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
	finalizeSetup := func(sh *ooxgo.Sheet, headerRow, headerCount, lastRow, maxCols int) {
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
	canMergePrev := fixedName == "" && xs.activeSheet != nil && xs.activeTableStart >= 0 && xs.activeTableEnd == xs.activeRow && len(ep.tables) > 0 && ep.tables[0].continuedFromPrev && len(blocks) > 0 && blocks[0].isTable
	if canMergePrev {
		prevAnchorLen := len(xs.activeAnchors)
		for bi, blk := range blocks {
			if blk.isTable {
				if bi > 0 {
					xs.finalizeActiveTable()
					xs.activeRow++
					xs.activeTableStart = xs.activeRow
					xs.activeTableCols = len(blk.table.table.Columns)
				} else if xs.activeTableStart < 0 {
					xs.activeTableStart = xs.activeRow
					xs.activeTableCols = len(blk.table.table.Columns)
				}
				skipHdr := 0
				if bi == 0 {
					skipHdr = blk.table.repeatedHeaderRows
				}
				var writeErr error
				xs.activeRow, writeErr = ooxWriteTableToSheet(xs.activeSheet, blk.table, xs.activeRow, skipHdr, &xs.activeAnchors)
				if writeErr != nil {
					return writeErr
				}
				xs.activeTableEnd = xs.activeRow
				if len(blk.table.table.Columns) > xs.activeTableCols {
					xs.activeTableCols = len(blk.table.table.Columns)
				}
				xs.activeMaxCols = max(xs.activeMaxCols, len(blk.table.table.Columns), xs.activeSheet.MaxCol+1)
			} else {
				xs.finalizeActiveTable()
				if xs.activeRow > 0 {
					xs.activeRow++
				}
				var writeErr error
				xs.activeRow, writeErr = ooxWriteLinesToSheet(xs.activeSheet, blk.lines, xs.activeRow, ep.width, len(xs.activeSheet.ColWidths), &xs.activeAnchors)
				if writeErr != nil {
					return writeErr
				}
			}
		}
		ooxWriteImagesToSheet(xs.activeSheet, ep, xs.activeRow, xs.activeMinX, xs.activeAnchors[prevAnchorLen:])
		ooxWriteChartsToSheet(xs.activeSheet, pageCharts, ep, xs.activeRow, xs.activeMinX, xs.activeAnchors[prevAnchorLen:])
		ooxWriteCommentsToSheet(xs.activeSheet, ep, xs.activeMinX, xs.activeAnchors[prevAnchorLen:])
		finalizeSetup(xs.activeSheet, xs.activeHeaderRow, xs.activeHeaderCount, xs.activeRow, xs.activeMaxCols)
		return nil
	}
	if err := xs.flushActive(); err != nil {
		return err
	}
	tmpWB := ooxgo.NewWorkbook()
	sheetName := fixedName
	if sheetName == "" {
		sheetName = ooxInferXLSXSheetName(ep, lines, pageNum, xs.pageOutlineTitle[pageNum-1], xs.usedSheetNames)
	} else {
		xs.usedSheetNames[strings.ToLower(sheetName)] = true
	}
	sh := tmpWB.AddSheet(sheetName)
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
	finalizeSetup(sh, headerRow, headerCount, row, max(hintCols, sh.MaxCol+1))
	xs.activeSheet = sh
	xs.activeName = sheetName
	xs.activeRow = row
	xs.activeAnchors = anchors
	xs.activeMinX = minX
	xs.activeHeaderRow = headerRow
	xs.activeHeaderCount = headerCount
	xs.activeMaxCols = max(hintCols, sh.MaxCol+1)
	xs.activeTableStart = tblStart
	xs.activeTableEnd = tblEnd
	xs.activeTableCols = tblCols
	return nil
}

// Close 刷出最后一张工作表并关闭XLSX流式工作簿写出器
// 入参: ctx 取消上下文
// 返回: error 关闭或写出错误
func (xs *ooxXLSXStreamSession) Close(ctx context.Context) error {
	if xs == nil || xs.wb == nil {
		return nil
	}
	if err := xs.flushActive(); err != nil {
		xs.wb.Abort()
		return err
	}
	return xs.wb.CloseContext(ctx)
}

// Abort 异常中止XLSX流式写出
func (xs *ooxXLSXStreamSession) Abort() {
	if xs != nil && xs.wb != nil {
		xs.wb.Abort()
	}
}

// SetInitialSection 添加DOCX首节配置
// 入参: sec 首节配置
// 返回: error 写入错误
func (m *ooxDocxMemSink) SetInitialSection(sec ooxgo.WordSection) error {
	m.doc.AddSection(sec)
	return nil
}

// AddSection 追加新分节配置
// 入参: sec 新增节配置
// 返回: error 写入错误
func (m *ooxDocxMemSink) AddSection(sec ooxgo.WordSection) error {
	m.doc.AddSection(sec)
	return nil
}

// SetCurrentSectionColumns 为当前活跃节设置多栏配置
// 入参: cols 多栏配置
// 返回: error 写入错误
func (m *ooxDocxMemSink) SetCurrentSectionColumns(cols *ooxgo.WordColumns) error {
	if len(m.doc.Sections) > 0 && m.doc.Sections[len(m.doc.Sections)-1] != nil {
		m.doc.Sections[len(m.doc.Sections)-1].Columns = cols
	}
	return nil
}

// ApplyDocumentStyles 将按原稿提取的全局默认样式与标题样式写入WordDocument
// 入参: defaults 文档全局默认样式, styles 标题及段落样式定义列表
// 返回: error 写入错误
func (m *ooxDocxMemSink) ApplyDocumentStyles(defaults *ooxgo.WordDocDefaults, styles []ooxgo.WordStyleDef) error {
	if defaults != nil {
		m.doc.DocDefaults = defaults
	}
	if len(styles) > 0 {
		m.doc.Styles = styles
	}
	return nil
}

// EnableUpdateFieldsOnOpen 开启DOCX打开时自动刷新TOC等动态域
func (m *ooxDocxMemSink) EnableUpdateFieldsOnOpen() {
	m.doc.UpdateFieldsOnOpen = true
}

// EmitBlock 向当前节追加一个正文块
// 入参: blk 正文块
// 返回: error 写入错误
func (m *ooxDocxMemSink) EmitBlock(blk ooxgo.WordBlock) error {
	if blk.Kind == "paragraph" && blk.Paragraph != nil {
		m.doc.AddParagraph(*blk.Paragraph)
	} else if blk.Kind == "table" && blk.Table != nil {
		m.doc.AddTable(*blk.Table)
	} else if blk.Kind == "sdt" && blk.SDT != nil {
		m.doc.AddSDT(*blk.SDT)
	}
	return nil
}

// LastBlock 返回当前节末尾块指针以支持跨页续表与跨页段落拼接
// 返回: *ooxgo.WordBlock 末尾块指针
func (m *ooxDocxMemSink) LastBlock() *ooxgo.WordBlock {
	if len(m.doc.Sections) == 0 {
		return nil
	}
	sec := m.doc.Sections[len(m.doc.Sections)-1]
	if sec == nil || len(sec.Blocks) == 0 {
		return nil
	}
	return &sec.Blocks[len(sec.Blocks)-1]
}

// ReplaceLastBlock 原地更新当前节末尾块
// 入参: blk 替换后的正文块
func (m *ooxDocxMemSink) ReplaceLastBlock(blk ooxgo.WordBlock) {
	if last := m.LastBlock(); last != nil {
		*last = blk
	}
}

// RegisterList 向WordDocument注册多级列表定义并返回分配ID
// 入参: def 多级列表定义
// 返回: int 分配列表标识, error 写入错误
func (m *ooxDocxMemSink) RegisterList(def ooxgo.WordListDef) (int, error) {
	return m.doc.AddList(def), nil
}

// AddComment 向WordDocument添加批注并绑定至目标段落，缺失合法宿主段落时不写出孤儿批注
// 入参: author 批注作者, text 批注正文, target 宿主段落指针
// 返回: int 分配批注标识
func (m *ooxDocxMemSink) AddComment(author, text string, target *ooxgo.WordParagraph) int {
	if target == nil {
		return 0
	}
	return m.doc.AddComment(author, text, target)
}

// AddFootnote 向WordDocument注册原生页底脚注并返回新分配脚注ID
// 入参: text 脚注文本, target 目标段落指针
// 返回: int 分配脚注标识, error 注册错误
func (m *ooxDocxMemSink) AddFootnote(text string, target *ooxgo.WordParagraph) (int, error) {
	return m.doc.AddFootnote(text, target)
}

// BindBookmark 将具名书签按大小写不敏感去重绑定到目标段落并登记至文档书签表
// 入参: name 书签名称, target 目标段落指针
func (m *ooxDocxMemSink) BindBookmark(name string, target *ooxgo.WordParagraph) {
	if name == "" || target == nil {
		return
	}
	low := strings.ToLower(name)
	for _, ex := range m.doc.Bookmarks {
		if strings.ToLower(ex.Name) == low {
			return
		}
	}
	if !slices.ContainsFunc(target.Bookmarks, func(ex string) bool { return strings.ToLower(ex) == low }) {
		target.Bookmarks = append(target.Bookmarks, name)
	}
	m.doc.Bookmarks = append(m.doc.Bookmarks, ooxgo.WordBookmark{Name: name})
}

// Flush 内存模式无挂起缓冲需刷写
// 返回: error 刷盘错误
func (m *ooxDocxMemSink) Flush() error { return nil }

// SetInitialSection 配置流式DOCX首节页面属性
// 入参: sec 首节配置
// 返回: error 写入错误
func (s *ooxDocxStreamSink) SetInitialSection(sec ooxgo.WordSection) error {
	s.curSec = sec
	s.hasSec = true
	return s.sw.SetPageSetup(sec)
}

// AddSection 先刷出挂起末块再向WordStreamWriter写出分节符并切换至下一节配置
// 入参: sec 下一节配置
// 返回: error 刷盘或写入错误
func (s *ooxDocxStreamSink) AddSection(sec ooxgo.WordSection) error {
	if err := s.Flush(); err != nil {
		return err
	}
	if !s.hasSec {
		return s.SetInitialSection(sec)
	}
	s.curSec = sec
	return s.sw.WriteSectionBreak(sec)
}

// SetCurrentSectionColumns 更新当前活跃节的多栏配置并同步至WordStreamWriter
// 入参: cols 多栏配置
// 返回: error 同步写入错误
func (s *ooxDocxStreamSink) SetCurrentSectionColumns(cols *ooxgo.WordColumns) error {
	s.curSec.Columns = cols
	if s.hasSec {
		return s.sw.SetPageSetup(s.curSec)
	}
	return nil
}

// ApplyDocumentStyles 将定制全局默认属性与标题样式写入流式DOCX
// 入参: defaults 文档全局默认样式, styles 标题及段落样式定义列表
// 返回: error 写入错误
func (s *ooxDocxStreamSink) ApplyDocumentStyles(defaults *ooxgo.WordDocDefaults, styles []ooxgo.WordStyleDef) error {
	if defaults != nil {
		if err := s.sw.SetDocDefaults(defaults); err != nil {
			return err
		}
	}
	if len(styles) > 0 {
		if err := s.sw.SetStyles(styles); err != nil {
			return err
		}
	}
	return nil
}

// EnableUpdateFieldsOnOpen 开启流式DOCX打开时自动刷新TOC等动态域
func (s *ooxDocxStreamSink) EnableUpdateFieldsOnOpen() {
	if s != nil && s.sw != nil {
		_ = s.sw.SetUpdateFieldsOnOpen(true)
	}
}

// EmitBlock 刷出前一挂起块并将新块暂存为单块滑窗，兼顾跨页衔接与O(1)内存
// 入参: blk 待写出正文块
// 返回: error 刷盘错误
func (s *ooxDocxStreamSink) EmitBlock(blk ooxgo.WordBlock) error {
	if s.pending != nil {
		if err := s.sw.WriteBlock(*s.pending); err != nil {
			return err
		}
	}
	cp := blk
	s.pending = &cp
	return nil
}

// LastBlock 返回单块滑窗中挂起的末尾块指针
// 返回: *ooxgo.WordBlock 挂起末尾块指针
func (s *ooxDocxStreamSink) LastBlock() *ooxgo.WordBlock {
	return s.pending
}

// ReplaceLastBlock 更新挂起的末尾块
// 入参: blk 替换后的正文块
func (s *ooxDocxStreamSink) ReplaceLastBlock(blk ooxgo.WordBlock) {
	cp := blk
	s.pending = &cp
}

// RegisterList 向WordStreamWriter注册多级列表定义并返回稳定ListID与写出错误
// 入参: def 多级列表定义
// 返回: int 列表标识, error 写入错误
func (s *ooxDocxStreamSink) RegisterList(def ooxgo.WordListDef) (int, error) {
	if def.ID <= 0 {
		def.ID = s.nextListID
		s.nextListID++
	} else if def.ID >= s.nextListID {
		s.nextListID = def.ID + 1
	}
	if err := s.sw.AddList(def); err != nil {
		return 0, err
	}
	return def.ID, nil
}

// AddComment 注册流式批注并将批注ID绑定至尚未刷盘的目标段落，缺失合法宿主段落时不写出孤儿批注
// 入参: author 批注作者, text 批注正文, target 宿主段落指针
// 返回: int 分配批注标识
func (s *ooxDocxStreamSink) AddComment(author, text string, target *ooxgo.WordParagraph) int {
	if target == nil {
		return 0
	}
	cid := s.sw.AddComment(author, text)
	if cid > 0 && !slices.Contains(target.CommentIDs, cid) {
		target.CommentIDs = append(target.CommentIDs, cid)
	}
	return cid
}

// AddFootnote 注册流式页底脚注并在可选目标段落末尾追加原生脚注引用，返回脚注ID
// 入参: text 脚注文本, target 可选目标段落指针
// 返回: int 分配脚注标识, error 注册错误
func (s *ooxDocxStreamSink) AddFootnote(text string, target *ooxgo.WordParagraph) (int, error) {
	id := s.sw.AddFootnote(text)
	if id <= 0 {
		return 0, fmt.Errorf("register stream footnote failed")
	}
	if target != nil {
		target.Runs = append(target.Runs, ooxgo.WordRun{FootnoteID: id, Superscript: true})
	}
	return id, nil
}

// BindBookmark 将具名书签按大小写不敏感去重绑定到尚未刷盘的目标段落
// 入参: name 书签名称, target 目标段落指针
func (s *ooxDocxStreamSink) BindBookmark(name string, target *ooxgo.WordParagraph) {
	if name == "" || target == nil {
		return
	}
	low := strings.ToLower(name)
	if s.boundBookmarks == nil {
		s.boundBookmarks = make(map[string]bool)
	}
	if s.boundBookmarks[low] {
		return
	}
	if !slices.ContainsFunc(target.Bookmarks, func(ex string) bool { return strings.ToLower(ex) == low }) {
		target.Bookmarks = append(target.Bookmarks, name)
	}
	s.boundBookmarks[low] = true
}

// Flush 将单块滑窗中残留的末尾块刷写进WordStreamWriter
// 返回: error 刷盘错误
func (s *ooxDocxStreamSink) Flush() error {
	if s.pending == nil {
		return nil
	}
	err := s.sw.WriteBlock(*s.pending)
	s.pending = nil
	return err
}
