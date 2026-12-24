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
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"image"
	"io"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/gfxgo/svg"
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

	ooxStreamPageThreshold = 24
)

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

// ooxDocxBookmarkIndex 维护DOCX导出期间大纲标题、书签与可跳转TOC锚点的双向映射
type ooxDocxBookmarkIndex struct {
	usedNames   map[string]bool
	byHeading   map[string]string
	byPage      map[int]string
	pageTargets map[int][]ooxDocxBookmarkTarget
	boundNames  map[string]bool
	nextSeq     int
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
	writtenSheets     int
}

// ooxDocxSink 抽象DOCX内存构建与WordStreamWriter流式写出统一接收目标
type ooxDocxSink interface {
	SetInitialSection(sec ooxgo.WordSection) error
	AddSection(sec ooxgo.WordSection) error
	SetCurrentSectionColumns(cols *ooxgo.WordColumns) error
	EmitBlock(blk ooxgo.WordBlock) error
	LastBlock() *ooxgo.WordBlock
	ReplaceLastBlock(blk ooxgo.WordBlock)
	RegisterList(def ooxgo.WordListDef) (int, error)
	AddComment(author, text string, target *ooxgo.WordParagraph) int
	BindBookmark(name string, target *ooxgo.WordParagraph)
	Flush() error
}

// ooxDocxMemSink 将DOCX块流直接写入内存中的*ooxgo.WordDocument
type ooxDocxMemSink struct {
	doc *ooxgo.WordDocument
}

// ooxDocxStreamSink 将DOCX块流通过单块滑窗缓存直连*ooxgo.WordStreamWriter实现O(1)常数内存写出
type ooxDocxStreamSink struct {
	sw         *ooxgo.WordStreamWriter
	curSec     ooxgo.WordSection
	hasSec     bool
	pending    *ooxgo.WordBlock
	nextListID int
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
// 入参: ctx 取消Context, src 源图像, maxW 目标最大宽像素, maxH 目标最大高像素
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

// ooxPNGLevelForExport 返回Office导出PNG编码所使用的DEFLATE压缩级别
// 入参: comp 压缩选项
// 返回: int PNG压缩级别(6至9)
func ooxPNGLevelForExport(comp CompressionOptions) int {
	switch comp.Mode {
	case CompressionLossless:
		return 9
	case CompressionLossy:
		switch comp.Level {
		case CompressionStrong:
			return 9
		case CompressionMedium:
			return 8
		default:
			return 7
		}
	default:
		return 6
	}
}

// ooxEncodeExportImage 按压缩模式与显示尺寸对导出图像执行降采样、JPEG/PNG择小与高压缩编码
// 入参: ctx 取消Context, img 已解码图像（直通时可为nil）, rawBytes 可直接复用的原始标准sRGB字节, rawFmt 原始格式名, boundsPt 显示物理框pt, comp 压缩选项, preferJPEG 原图是否属于摄影或JPEG流
// 返回: []byte 最终图像字节, string 最终格式名("jpeg"/"png"), bool 是否编码成功
func ooxEncodeExportImage(ctx context.Context, img image.Image, rawBytes []byte, rawFmt string, boundsPt gfxgo.Rect, comp CompressionOptions, preferJPEG bool) ([]byte, string, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil, "", false
	}
	pngLevel := ooxPNGLevelForExport(comp)
	workers := gfxImageWorkers(ctx)
	encodePNG := func(pix image.Image, opaque bool) ([]byte, bool) {
		buf := acquirePDFEncodeBuf()
		defer releasePDFEncodeBuf(buf)
		if err := gfxgo.EncodePNGContext(ctx, buf, pix, gfxgo.PNGEncodeOptions{
			CompressionLevel: pngLevel,
			Workers:          workers,
			Encoder:          compressionPNGEncoder,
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
			if pixels > 160000 && int64(len(jpgBytes))*5 <= rawRGB*2 {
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
			if pixels > 160000 && int64(len(jpgBytes))*5 <= rawRGB*2 {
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

// ooxApplyClipMaskToImage 使用矢量裁剪路径在目标像素分辨率下离屏预裁剪图像并按压缩档位编码
// 入参: ctx 取消Context, src 源图像, imgBoundsPt 图像在页面中的位置框pt, clipPathPt 页面坐标系裁剪路径pt, limitRect 可选可见区域限制框pt, comp 压缩选项
// 返回: []byte 裁剪后编码图像字节, string 最终格式名("png"/"jpeg"), gfxgo.Rect 裁剪后页面可见边界pt, bool 是否成功裁剪
func ooxApplyClipMaskToImage(ctx context.Context, src image.Image, imgBoundsPt gfxgo.Rect, clipPathPt gfxgo.Path, limitRect gfxgo.Rect, comp CompressionOptions) ([]byte, string, gfxgo.Rect, bool) {
	if src == nil || imgBoundsPt.Empty() || clipPathPt.Empty() {
		return nil, "", gfxgo.Rect{}, false
	}
	clipB := clipPathPt.Bounds()
	vis := imgBoundsPt.Intersect(clipB)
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
	natDPI := max(float64(srcSz.X)*72.0/max(imgBoundsPt.Width(), 1.0), float64(srcSz.Y)*72.0/max(imgBoundsPt.Height(), 1.0))
	if natDPI < dpi {
		dpi = max(natDPI, 72.0)
	}
	pxW := min(max(1, int(math.Ceil(vis.Width()*dpi/72.0))), 2400)
	pxH := min(max(1, int(math.Ceil(vis.Height()*dpi/72.0))), 2400)
	if ctx == nil {
		ctx = context.Background()
	}
	surf, sErr := gfxgo.SurfaceFromImageContext(ctx, src, gfxgo.SRGB())
	if sErr != nil || surf == nil {
		return nil, "", gfxgo.Rect{}, false
	}
	rec := gfxgo.NewRecorder()
	rec.PushClip(clipPathPt, gfxgo.FillNonZero)
	rec.DrawImage(surf, imgBoundsPt, gfxgo.FilterAuto, 1.0)
	rec.PopClip()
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
	run.FontAscii = asciiF
	run.FontHAnsi = asciiF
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

// ooxDeduplicateShadowTexts 剔除微偏移重叠的底层阴影复制文字，防止双层阴影字交错拼成HHOOWW乱码
// 入参: items 页面提取文本切片
// 返回: []ooxExtractedText 去重后的文本切片
func ooxDeduplicateShadowTexts(items []ooxExtractedText) []ooxExtractedText {
	if len(items) < 2 {
		return items
	}
	type indexedText struct {
		idx  int
		trim string
		y    float64
	}
	entries := make([]indexedText, 0, len(items))
	for i, it := range items {
		tr := strings.TrimSpace(it.text)
		if tr == "" {
			continue
		}
		entries = append(entries, indexedText{idx: i, trim: tr, y: it.bounds.Min.Y})
	}
	slices.SortFunc(entries, func(a, b indexedText) int {
		if a.y != b.y {
			return cmp.Compare(a.y, b.y)
		}
		return cmp.Compare(items[a.idx].bounds.Min.X, items[b.idx].bounds.Min.X)
	})
	dropped := make([]bool, len(items))
	dropCount := 0
	for i := 0; i < len(entries); i++ {
		idxA := entries[i].idx
		if dropped[idxA] {
			continue
		}
		a := items[idxA]
		maxShift := max(3.5, min(a.fontSize*0.28, 8.0))
		for j := i + 1; j < len(entries); j++ {
			if entries[j].y-entries[i].y > maxShift {
				break
			}
			idxB := entries[j].idx
			if dropped[idxB] {
				continue
			}
			if entries[i].trim != entries[j].trim {
				continue
			}
			b := items[idxB]
			if math.Abs(a.fontSize-b.fontSize) > max(a.fontSize*0.15, 1.2) || math.Abs(a.rotation-b.rotation) > 2.0 {
				continue
			}
			dx := math.Abs(a.bounds.Min.X - b.bounds.Min.X)
			dy := math.Abs(a.bounds.Min.Y - b.bounds.Min.Y)
			if dx > maxShift || dy > maxShift {
				continue
			}
			keepB := b.order > a.order
			if b.order == a.order {
				keepB = ooxColorLuminance(b.color) > ooxColorLuminance(a.color)
			}
			if keepB {
				dropped[idxA] = true
				dropCount++
				break
			}
			dropped[idxB] = true
			dropCount++
		}
	}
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

// ooxRegionHasNonTextAtom 判断版面原子集合中是否包含图片、卡片或表格
// 入参: atoms 版面原子切片
// 返回: bool 是否含非文本块
func ooxRegionHasNonTextAtom(atoms []ooxLayoutAtom) bool {
	for _, a := range atoms {
		if a.kind == ooxAtomImage || a.kind == ooxAtomCard || a.kind == ooxAtomTable {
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
			bm := a.kind == ooxAtomCard || a.kind == ooxAtomTable || (a.kind == ooxAtomImage && a.bounds.Width() >= 28.0 && a.bounds.Height() >= 24.0)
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
// 入参: ctx 取消Context, r 渲染器, pages 已提取页面列表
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

// ooxCollectOFDEmbeddedFontsByFamilies 按累计字族名集合从OFD阅读器提取匹配的TTF/OTF字体原始字节
// 入参: ctx 取消Context, r 渲染器, usedFams 累计字族名集合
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
		tag := string(fontBytes[:4])
		if tag != "\x00\x01\x00\x00" && tag != "OTTO" && tag != "true" {
			continue
		}
		sum := sha256.Sum256(fontBytes)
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
		out = append(out, ooxExportEmbeddedFont{family: fam, style: style, data: fontBytes})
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
			_, _ = h.Write([]byte{1, byte(p.Kind), p.Spread})
			writeColor(p.Color)
			writeColor(p.BgColor)
			writeF(p.Start.X)
			writeF(p.Start.Y)
			writeF(p.End.X)
			writeF(p.End.Y)
			writeF(p.StartRadius)
			writeF(p.Radius)
			writeF(p.StartAngle)
			writeF(p.EndAngle)
			writeStr(p.Pattern)
			writeStr(p.PathType)
			writeB(p.Tile)
			writeF(p.Bounds.Min.X)
			writeF(p.Bounds.Min.Y)
			writeF(p.Bounds.Max.X)
			writeF(p.Bounds.Max.Y)
			binary.LittleEndian.PutUint64(buf[:], uint64(len(p.Stops)))
			_, _ = h.Write(buf[:])
			for _, st := range p.Stops {
				writeF(st.Offset * 1000)
				writeColor(st.Color)
			}
			if len(p.ImageData) > 0 {
				sum := sha256.Sum256(p.ImageData)
				_, _ = h.Write(sum[:])
				writeStr(p.ImageFormat)
			}
		}
		writeStr(el.Kind)
		writeStr(el.PresetGeom)
		writeStr(el.LinkURI)
		writeStr(el.ImageFormat)
		writeStr(el.TextVAlign)
		writeStr(el.TextVert)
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
		writeF(el.TextRot)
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
			writeF(el.Stroke.DashOffset)
			writePaint(&el.Stroke.Paint)
			binary.LittleEndian.PutUint64(buf[:], uint64(len(el.Stroke.Dash)))
			_, _ = h.Write(buf[:])
			for _, d := range el.Stroke.Dash {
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

// ooxApplySheetFreezeAndFilter 为带表头的数据工作表自动设置冻结首行表头与自动筛选器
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
	if sh.AutoFilter == nil {
		filterStart := headerRow + max(headerCount, 1)
		ref := fmt.Sprintf("A%d:%s%d", filterStart, ooxExcelColName(nCols-1), lastRow+1)
		sh.AutoFilter = &ooxgo.SheetAutoFilter{Ref: ref}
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
	if len(p.Stops) > 0 {
		mid := p.Stops[len(p.Stops)/2].Color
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
		if cells[i].VAlign == "" {
			cells[i].VAlign = "top"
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
		Width:      w,
		ColSpan:    1,
		RowSpan:    1,
		VAlign:     "top",
		Padding:    [4]float64{5.0, 7.0, 5.0, 7.0},
		HasPadding: [4]bool{true, true, true, true},
		Blocks:     blocks,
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
	r := int(math.Round(min(max(float64(c.R), 0.0), 1.0) * 255.0))
	g := int(math.Round(min(max(float64(c.G), 0.0), 1.0) * 255.0))
	b := int(math.Round(min(max(float64(c.B), 0.0), 1.0) * 255.0))
	return fmt.Sprintf("#%02x%02x%02x", r, g, b), min(max(float64(c.A), 0.0), 1.0)
}

// ooxSceneToSVG 将录制完成的矢量gfxgo.Scene平移至局部原点并序列化为轻量化标准SVG字节，必要时附带框内文字元素
// 入参: ctx 取消Context, scene 已录制矢量场景, rBounds 局部裁剪包围盒pt, fallbackTexts 可选未转轮廓的框内文本切片
// 返回: []byte SVG文档字节, bool 是否成功序列化
func ooxSceneToSVG(ctx context.Context, scene *gfxgo.Scene, rBounds gfxgo.Rect, fallbackTexts []ooxExtractedText) ([]byte, bool) {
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

// ooxWrapMathAtom 当数学子表达式含二元运算符且未包裹括号时添加圆括号以保持OMML结构准确
// 入参: s 子表达式文本
// 返回: string 规范化子表达式
func ooxWrapMathAtom(s string) string {
	tr := strings.TrimSpace(s)
	if tr == "" {
		return ""
	}
	if strings.HasPrefix(tr, "(") && strings.HasSuffix(tr, ")") {
		return tr
	}
	if strings.ContainsAny(tr, "+-*/= ") {
		return "(" + tr + ")"
	}
	return tr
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
	allowedFuncs := map[string]bool{
		"sin": true, "cos": true, "tan": true, "cot": true, "sec": true, "csc": true,
		"arcsin": true, "arccos": true, "arctan": true, "sinh": true, "cosh": true, "tanh": true,
		"log": true, "ln": true, "exp": true, "lim": true, "max": true, "min": true,
		"sup": true, "inf": true, "det": true, "gcd": true, "lcm": true, "mod": true,
		"arg": true, "deg": true, "dim": true, "ker": true, "hom": true, "sqrt": true,
		"dx": true, "dy": true, "dz": true, "dt": true,
	}
	var word strings.Builder
	flushWord := func() bool {
		if word.Len() == 0 {
			return true
		}
		w := word.String()
		word.Reset()
		if len(w) <= 2 {
			return true
		}
		return allowedFuncs[strings.ToLower(w)]
	}
	for _, r := range tr {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			word.WriteRune(r)
		} else if !flushWord() {
			return false
		}
	}
	return flushWord()
}

// ooxDetectMathFormulas 从页面正文与矢量路径中保守识别确定性高的分数、根号与上下标短数学公式集群
// 入参: bodyTexts 页面正文文本, shapes 页面候选矢量路径, contentW 页面版心宽度pt
// 返回: []ooxExtractedMath 识别出的原生公式列表, map[int]bool 被公式吸收的文本order集, map[int]bool 被公式吸收的路径下标集
func ooxDetectMathFormulas(bodyTexts []ooxExtractedText, shapes []ooxExtractedPath, contentW float64) ([]ooxExtractedMath, map[int]bool, map[int]bool) {
	if len(bodyTexts) == 0 {
		return nil, nil, nil
	}
	usedText := make(map[int]bool)
	usedShape := make(map[int]bool)
	var formulas []ooxExtractedMath
	maxFracW := max(min(contentW*0.48, 220.0), 80.0)
	textInsideBox := func(b gfxgo.Rect) bool {
		for _, sp := range shapes {
			if sp.isLine || sp.bounds.Width() < 12.0 || sp.bounds.Height() < 10.0 {
				continue
			}
			if sp.stroke == nil && sp.fill == nil {
				continue
			}
			exp := gfxgo.Rect{Min: gfxgo.Pt(sp.bounds.Min.X-2.0, sp.bounds.Min.Y-2.0), Max: gfxgo.Pt(sp.bounds.Max.X+2.0, sp.bounds.Max.Y+2.0)}
			if ooxBoxCenterInRect(b, exp) {
				return true
			}
		}
		return false
	}
	barConnectedToDiagram := func(idx int, bar gfxgo.Rect) bool {
		exp := gfxgo.Rect{Min: gfxgo.Pt(bar.Min.X-4.0, bar.Min.Y-4.0), Max: gfxgo.Pt(bar.Max.X+4.0, bar.Max.Y+4.0)}
		for j, other := range shapes {
			if j == idx {
				continue
			}
			if !exp.Intersect(other.bounds).Empty() {
				return true
			}
		}
		return false
	}
	for si, sp := range shapes {
		if usedShape[si] {
			continue
		}
		if !ooxIsHorizontalRule(sp, 8.0) {
			continue
		}
		bw := sp.bounds.Width()
		if bw < 8.0 || bw > maxFracW || sp.bounds.Height() > 3.5 {
			continue
		}
		if barConnectedToDiagram(si, sp.bounds) {
			continue
		}
		barY := sp.bounds.Center().Y
		var numItems, denItems []ooxExtractedText
		for _, tx := range bodyTexts {
			if usedText[tx.order] || math.Abs(tx.rotation) > 2.0 || !ooxIsMathTokenText(tx.text) || textInsideBox(tx.bounds) {
				continue
			}
			hOv := min(tx.bounds.Max.X, sp.bounds.Max.X+3.0) - max(tx.bounds.Min.X, sp.bounds.Min.X-3.0)
			if hOv < min(tx.bounds.Width(), bw)*0.40 {
				continue
			}
			if tx.bounds.Max.Y <= barY+2.5 && barY-tx.bounds.Max.Y <= 18.0 && tx.bounds.Height() <= 26.0 {
				numItems = append(numItems, tx)
			} else if tx.bounds.Min.Y >= barY-2.5 && tx.bounds.Min.Y-barY <= 18.0 && tx.bounds.Height() <= 26.0 {
				denItems = append(denItems, tx)
			}
		}
		if len(numItems) == 0 || len(denItems) == 0 {
			continue
		}
		numExpr, _ := ooxComposeLinearMathExpr(numItems)
		denExpr, _ := ooxComposeLinearMathExpr(denItems)
		if !ooxIsMathTokenText(numExpr) || !ooxIsMathTokenText(denExpr) || !ooxIsMathWordValid(numExpr) || !ooxIsMathWordValid(denExpr) {
			continue
		}
		var numBox, denBox gfxgo.Rect
		for idx, it := range numItems {
			if idx == 0 {
				numBox = it.bounds
			} else {
				numBox = numBox.Union(it.bounds)
			}
		}
		for idx, it := range denItems {
			if idx == 0 {
				denBox = it.bounds
			} else {
				denBox = denBox.Union(it.bounds)
			}
		}
		if bw > max(numBox.Width(), denBox.Width())*2.4+20.0 {
			continue
		}
		fracBounds := sp.bounds
		minOrd := sp.order
		fracPartUsed := make(map[int]bool, len(numItems)+len(denItems))
		for _, it := range numItems {
			fracBounds = fracBounds.Union(it.bounds)
			minOrd = min(minOrd, it.order)
			fracPartUsed[it.order] = true
		}
		for _, it := range denItems {
			fracBounds = fracBounds.Union(it.bounds)
			minOrd = min(minOrd, it.order)
			fracPartUsed[it.order] = true
		}
		leftLimit := min(sp.bounds.Min.X, min(numBox.Min.X, denBox.Min.X))
		rightLimit := max(sp.bounds.Max.X, max(numBox.Max.X, denBox.Max.X))
		var leftItems, rightItems []ooxExtractedText
		for _, tx := range bodyTexts {
			if usedText[tx.order] || fracPartUsed[tx.order] || math.Abs(tx.rotation) > 2.0 || !ooxIsMathTokenText(tx.text) {
				continue
			}
			cy := tx.bounds.Center().Y
			if math.Abs(cy-barY) > max(tx.fontSize*0.65, 8.0) {
				continue
			}
			if tx.bounds.Max.X <= leftLimit && sp.bounds.Min.X-tx.bounds.Max.X <= max(tx.fontSize*3.5, 48.0) {
				if ooxContainsMathSignal(tx.text) || utf8.RuneCountInString(strings.TrimSpace(tx.text)) <= 8 {
					leftItems = append(leftItems, tx)
				}
			} else if tx.bounds.Min.X >= rightLimit && tx.bounds.Min.X-sp.bounds.Max.X <= max(tx.fontSize*3.5, 48.0) {
				if ooxContainsMathSignal(tx.text) || utf8.RuneCountInString(strings.TrimSpace(tx.text)) <= 8 {
					rightItems = append(rightItems, tx)
				}
			}
		}
		expr := ooxWrapMathAtom(numExpr) + "/" + ooxWrapMathAtom(denExpr)
		if len(leftItems) > 0 {
			if lExpr, _ := ooxComposeLinearMathExpr(leftItems); lExpr != "" {
				expr = lExpr + " " + expr
				for _, it := range leftItems {
					fracBounds = fracBounds.Union(it.bounds)
					minOrd = min(minOrd, it.order)
				}
			}
		}
		if len(rightItems) > 0 {
			if rExpr, _ := ooxComposeLinearMathExpr(rightItems); rExpr != "" {
				expr = expr + " " + rExpr
				for _, it := range rightItems {
					fracBounds = fracBounds.Union(it.bounds)
					minOrd = min(minOrd, it.order)
				}
			}
		}
		if mf, ok := ooxBuildValidatedMath(expr, fracBounds, true, minOrd); ok {
			usedShape[si] = true
			for _, it := range numItems {
				usedText[it.order] = true
			}
			for _, it := range denItems {
				usedText[it.order] = true
			}
			for _, it := range leftItems {
				usedText[it.order] = true
			}
			for _, it := range rightItems {
				usedText[it.order] = true
			}
			formulas = append(formulas, mf)
		}
	}
	for si, sp := range shapes {
		if usedShape[si] {
			continue
		}
		radRect, isRad := ooxIsRadicalBarPath(sp)
		if !isRad {
			continue
		}
		var inner []ooxExtractedText
		for _, tx := range bodyTexts {
			if usedText[tx.order] || math.Abs(tx.rotation) > 2.0 || !ooxIsMathTokenText(tx.text) {
				continue
			}
			if ooxBoxCenterInRect(tx.bounds, radRect) {
				inner = append(inner, tx)
			}
		}
		if len(inner) == 0 {
			continue
		}
		radExpr, _ := ooxComposeLinearMathExpr(inner)
		if !ooxIsMathTokenText(radExpr) || !ooxIsMathWordValid(radExpr) {
			continue
		}
		rb := sp.bounds
		minOrd := sp.order
		for _, it := range inner {
			rb = rb.Union(it.bounds)
			minOrd = min(minOrd, it.order)
		}
		if mf, ok := ooxBuildValidatedMath(`\sqrt{`+radExpr+`}`, rb, true, minOrd); ok {
			usedShape[si] = true
			for _, it := range inner {
				usedText[it.order] = true
			}
			formulas = append(formulas, mf)
		}
	}
	remTexts := make([]ooxExtractedText, 0, len(bodyTexts))
	for _, tx := range bodyTexts {
		if !usedText[tx.order] && math.Abs(tx.rotation) <= 2.0 && !textInsideBox(tx.bounds) {
			remTexts = append(remTexts, tx)
		}
	}
	remLines := ooxClusterTextLinesSorted(remTexts)
	for _, ln := range remLines {
		if len(ln.items) == 0 {
			continue
		}
		allUsed := true
		for _, it := range ln.items {
			if !usedText[it.order] {
				allUsed = false
				break
			}
		}
		if allUsed {
			continue
		}
		tr := strings.TrimSpace(ln.text)
		if tr == "" || utf8.RuneCountInString(tr) > 48 {
			continue
		}
		if !ooxIsMathTokenText(tr) || !ooxContainsMathSignal(tr) || !ooxIsMathWordValid(tr) {
			continue
		}
		inLine := make(map[int]bool, len(ln.items))
		lineItems := make([]ooxExtractedText, 0, len(ln.items)+2)
		lineBounds := ln.bounds
		minOrd := ln.minOrder
		mainFS := 0.0
		for _, it := range ln.items {
			if usedText[it.order] {
				continue
			}
			inLine[it.order] = true
			lineItems = append(lineItems, it)
			if it.fontSize > mainFS {
				mainFS = it.fontSize
			}
		}
		for _, cand := range remTexts {
			if usedText[cand.order] || inLine[cand.order] {
				continue
			}
			ct := strings.TrimSpace(cand.text)
			if ct == "" || utf8.RuneCountInString(ct) > 8 || cand.fontSize > mainFS*0.85 {
				continue
			}
			if !ooxIsMathTokenText(ct) || !ooxIsMathWordValid(ct) {
				continue
			}
			if cand.bounds.Max.Y < lineBounds.Min.Y-mainFS*0.35 || cand.bounds.Min.Y > lineBounds.Max.Y+mainFS*0.35 {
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
		}
		hasRadRune := strings.ContainsRune(tr, '√')
		expr, hasScript := ooxComposeLinearMathExpr(lineItems)
		if !hasScript && !hasRadRune {
			continue
		}
		if hasRadRune {
			expr = ooxRewriteRadicalExpr(expr)
		}
		if mf, ok := ooxBuildValidatedMath(expr, lineBounds, true, minOrd); ok {
			for _, it := range lineItems {
				usedText[it.order] = true
			}
			formulas = append(formulas, mf)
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
		anchor.AlignH = "right"
	} else if lGap <= max(colW*0.18, 36.0) {
		anchor.AlignH = "left"
	} else {
		anchor.PosX = max(lGap, 0.0)
		anchor.HasPosX = true
	}
	wImg := ooxgo.WordImage{
		Data:         im.data,
		Format:       im.format,
		Width:        max(w, 4.0),
		Height:       max(h, 4.0),
		Inline:       false,
		Wrap:         wrap,
		Rotation:     im.rotation,
		FlipH:        im.flipH,
		FlipV:        im.flipV,
		Crop:         im.crop,
		PresetGeom:   im.presetGeom,
		AdjustValues: im.adjustValues,
		Anchor:       anchor,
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
	seq := 2
	for used[cand] {
		cand = fmt.Sprintf("%s_%d", name, seq)
		seq++
	}
	used[cand] = true
	return cand
}

// newOOXDocxBookmarkIndex 根据文档大纲与书签目标预分配确定性书签锚点索引（支持流式与内存双通道）
// 入参: outlineLevels 规范化标题键到级别映射, bookmarks 文档书签目标切片
// 返回: *ooxDocxBookmarkIndex 书签索引
func newOOXDocxBookmarkIndex(outlineLevels map[string]int, bookmarks []ooxDocxBookmarkTarget) *ooxDocxBookmarkIndex {
	idx := &ooxDocxBookmarkIndex{
		usedNames:   make(map[string]bool),
		byHeading:   make(map[string]string),
		byPage:      make(map[int]string),
		pageTargets: make(map[int][]ooxDocxBookmarkTarget),
		boundNames:  make(map[string]bool),
		nextSeq:     1,
	}
	for _, bm := range bookmarks {
		name := ooxSanitizeBookmarkName(bm.name, idx.usedNames)
		bm.name = name
		if bm.pageIdx >= 0 {
			idx.pageTargets[bm.pageIdx] = append(idx.pageTargets[bm.pageIdx], bm)
			if _, ok := idx.byPage[bm.pageIdx]; !ok {
				idx.byPage[bm.pageIdx] = name
			}
		}
		if bm.headingKey != "" {
			if _, ok := idx.byHeading[bm.headingKey]; !ok {
				idx.byHeading[bm.headingKey] = name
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
		}
	}
	return idx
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
	sb.WriteString(st.HAlign)
	sb.WriteByte('|')
	sb.WriteString(st.VAlign)
	sb.WriteByte('|')
	sb.WriteString(st.NumFmt)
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
			sc := ooxgo.SheetStreamCell{
				Formula:     cell.Formula,
				StyleID:     resolveStyle(cell.Style),
				RichText:    cell.RichText,
				LinkURI:     cell.LinkURI,
				LinkTooltip: cell.LinkTooltip,
			}
			switch cell.Type {
			case ooxgo.CellNumber:
				if cell.Formula == "" {
					if fv, pErr := strconv.ParseFloat(cell.Raw, 64); pErr == nil {
						sc.Value = fv
					} else if cell.Text != "" {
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
				if len(cell.RichText) == 0 {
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
				if prev.blockedTailLines <= 1 && blockedCur <= 1 && (blockedCur == 0 || len(contCapLineIdx) > 0) {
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

// EnsureHeadingBookmark 为实际出现的标题段落获取或分配唯一书签名并记录映射
// 入参: headingText 标题原文, pageIdx 零基页索引
// 返回: string 绑定书签名
func (bi *ooxDocxBookmarkIndex) EnsureHeadingBookmark(headingText string, pageIdx int) string {
	if bi == nil {
		return ""
	}
	key := ooxNormalizeHeadingKey(headingText)
	if key != "" {
		if existing, ok := bi.byHeading[key]; ok {
			return existing
		}
		name := ooxSanitizeBookmarkName("h_"+strconv.Itoa(bi.nextSeq), bi.usedNames)
		bi.nextSeq++
		bi.byHeading[key] = name
		if pageIdx >= 0 {
			if _, ok := bi.byPage[pageIdx]; !ok {
				bi.byPage[pageIdx] = name
			}
		}
		return name
	}
	return ""
}

// ResolveTOCTarget 为目录项查找对应的内部书签跳转目标（优先精确标题匹配，其次页码映射）
// 入参: tocLeft 目录条目左侧标题文本, tocPage 目录条目右侧页码文本
// 返回: string 内部锚点URI("#bookmark")，未命中返回空
func (bi *ooxDocxBookmarkIndex) ResolveTOCTarget(tocLeft, tocPage string) string {
	if bi == nil {
		return ""
	}
	key := ooxNormalizeHeadingKey(tocLeft)
	if key != "" {
		if bm, ok := bi.byHeading[key]; ok {
			return "#" + bm
		}
		for hk, bm := range bi.byHeading {
			if len(hk) >= 3 && (strings.Contains(hk, key) || strings.Contains(key, hk)) {
				return "#" + bm
			}
		}
	}
	if pNum, err := strconv.Atoi(strings.TrimSpace(tocPage)); err == nil && pNum >= 1 {
		if bm, ok := bi.byPage[pNum-1]; ok {
			return "#" + bm
		}
	}
	return ""
}

// PushPage 将单页提取结果即时构建为Slide并流式压缩落盘
// 入参: ctx 取消Context, idx 零基页序, ep 单页提取结果
// 返回: error 写出或取消错误
func (ps *ooxPPTXStreamSession) PushPage(ctx context.Context, idx int, ep *ooxExtractedPage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	slide := ooxgo.Slide{Name: fmt.Sprintf("Slide %d", idx+1)}
	ooxBuildPPTXSlide(&slide, ep, ps.slideW, ps.slideH)
	return ps.sw.WriteSlide(slide)
}

// Close 注册可选嵌入字体并完成PPTX流式写出封装
// 入参: ctx 取消Context, embedFonts 可选嵌入字体切片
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

// flushActive 将当前已完成续表拼接的单张Sheet刷写至WorkbookStreamWriter并立即释放内存
// 返回: error 刷写错误
func (xs *ooxXLSXStreamSession) flushActive() error {
	if xs.activeSheet == nil {
		return nil
	}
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
// 入参: ctx 取消Context, pageNum 一基页码, ep 单页提取结果, skipLines 可选页眉页脚跳过行集
// 返回: error 写入或刷盘错误
func (xs *ooxXLSXStreamSession) PushPage(ctx context.Context, pageNum int, ep *ooxExtractedPage, skipLines map[int]bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ep == nil {
		return nil
	}
	xs.prevTail = ooxCheckContinuedTableStep(xs.prevTail, ep)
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
	if len(ep.tables) == 0 && len(lines) == 0 && len(ep.images) == 0 && len(ep.paths) == 0 && len(ep.comments) == 0 && (xs.activeSheet != nil || xs.writtenSheets > 0) {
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
	canMergePrev := xs.activeSheet != nil && len(ep.tables) > 0 && ep.tables[0].continuedFromPrev && len(blocks) > 0 && blocks[0].isTable
	if canMergePrev {
		prevAnchorLen := len(xs.activeAnchors)
		for bi, blk := range blocks {
			if blk.isTable {
				if bi > 0 {
					xs.activeRow++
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
				if len(blk.table.table.Columns) > xs.activeMaxCols {
					xs.activeMaxCols = len(blk.table.table.Columns)
				}
			} else {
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
		ooxWriteCommentsToSheet(xs.activeSheet, ep, xs.activeMinX, xs.activeAnchors[prevAnchorLen:])
		finalizeSetup(xs.activeSheet, xs.activeHeaderRow, xs.activeHeaderCount, xs.activeRow, xs.activeMaxCols)
		return nil
	}
	if err := xs.flushActive(); err != nil {
		return err
	}
	tmpWB := ooxgo.NewWorkbook()
	sheetName := fmt.Sprintf("第%d页", pageNum)
	sh := tmpWB.AddSheet(sheetName)
	row := 0
	var anchors []ooxXLSXRowAnchor
	headerRow := -1
	headerCount := 1
	hintCols := 0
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
			var writeErr error
			row, writeErr = ooxWriteTableToSheet(sh, blk.table, row, 0, &anchors)
			if writeErr != nil {
				return writeErr
			}
		} else {
			var writeErr error
			row, writeErr = ooxWriteLinesToSheet(sh, blk.lines, row, ep.width, hintCols, &anchors)
			if writeErr != nil {
				return writeErr
			}
		}
	}
	if len(sh.Rows) == 0 && (len(ep.paths) > 0 || len(ep.images) > 0) {
		st := &ooxgo.CellStyle{FontFamily: "Microsoft YaHei", FontSize: 10, VAlign: "center"}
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
	return nil
}

// Close 刷出最后一张工作表并关闭XLSX流式工作簿写出器
// 入参: ctx 取消Context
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
func (m *ooxDocxMemSink) SetInitialSection(sec ooxgo.WordSection) error {
	m.doc.AddSection(sec)
	return nil
}

// AddSection 追加新分节配置
func (m *ooxDocxMemSink) AddSection(sec ooxgo.WordSection) error {
	m.doc.AddSection(sec)
	return nil
}

// SetCurrentSectionColumns 为当前活跃节设置多栏配置
func (m *ooxDocxMemSink) SetCurrentSectionColumns(cols *ooxgo.WordColumns) error {
	if len(m.doc.Sections) > 0 && m.doc.Sections[len(m.doc.Sections)-1] != nil {
		m.doc.Sections[len(m.doc.Sections)-1].Columns = cols
	}
	return nil
}

// EmitBlock 向当前节追加一个正文块
func (m *ooxDocxMemSink) EmitBlock(blk ooxgo.WordBlock) error {
	if blk.Kind == "paragraph" && blk.Paragraph != nil {
		m.doc.AddParagraph(*blk.Paragraph)
	} else if blk.Kind == "table" && blk.Table != nil {
		m.doc.AddTable(*blk.Table)
	}
	return nil
}

// LastBlock 返回当前节末尾块指针以支持跨页续表与跨页段落拼接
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
func (m *ooxDocxMemSink) ReplaceLastBlock(blk ooxgo.WordBlock) {
	if last := m.LastBlock(); last != nil {
		*last = blk
	}
}

// RegisterList 向WordDocument注册多级列表定义并返回分配ID
func (m *ooxDocxMemSink) RegisterList(def ooxgo.WordListDef) (int, error) {
	return m.doc.AddList(def), nil
}

// AddComment 向WordDocument添加批注并绑定至目标段落，缺失合法宿主段落时不写出孤儿批注
func (m *ooxDocxMemSink) AddComment(author, text string, target *ooxgo.WordParagraph) int {
	if target == nil {
		return 0
	}
	return m.doc.AddComment(author, text, target)
}

// BindBookmark 将具名书签绑定到目标段落并登记至文档书签表
func (m *ooxDocxMemSink) BindBookmark(name string, target *ooxgo.WordParagraph) {
	if name == "" || target == nil {
		return
	}
	if !slices.Contains(target.Bookmarks, name) {
		target.Bookmarks = append(target.Bookmarks, name)
	}
	for _, ex := range m.doc.Bookmarks {
		if ex.Name == name {
			return
		}
	}
	m.doc.Bookmarks = append(m.doc.Bookmarks, ooxgo.WordBookmark{Name: name})
}

// Flush 内存模式无挂起缓冲需刷写
func (m *ooxDocxMemSink) Flush() error { return nil }

// SetInitialSection 配置流式DOCX首节页面属性
func (s *ooxDocxStreamSink) SetInitialSection(sec ooxgo.WordSection) error {
	s.curSec = sec
	s.hasSec = true
	return s.sw.SetPageSetup(sec)
}

// AddSection 先刷出挂起末块再向WordStreamWriter写出分节符并切换至下一节配置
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
func (s *ooxDocxStreamSink) SetCurrentSectionColumns(cols *ooxgo.WordColumns) error {
	s.curSec.Columns = cols
	if s.hasSec {
		return s.sw.SetPageSetup(s.curSec)
	}
	return nil
}

// EmitBlock 刷出前一挂起块并将新块暂存为单块滑窗，兼顾跨页衔接与O(1)内存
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
func (s *ooxDocxStreamSink) LastBlock() *ooxgo.WordBlock {
	return s.pending
}

// ReplaceLastBlock 更新挂起的末尾块
func (s *ooxDocxStreamSink) ReplaceLastBlock(blk ooxgo.WordBlock) {
	cp := blk
	s.pending = &cp
}

// RegisterList 向WordStreamWriter注册多级列表定义并返回稳定ListID与写出错误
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

// BindBookmark 将具名书签绑定到尚未刷盘的目标段落
func (s *ooxDocxStreamSink) BindBookmark(name string, target *ooxgo.WordParagraph) {
	if name == "" || target == nil {
		return
	}
	if !slices.Contains(target.Bookmarks, name) {
		target.Bookmarks = append(target.Bookmarks, name)
	}
}

// Flush 将单块滑窗中残留的末尾块刷写进WordStreamWriter
func (s *ooxDocxStreamSink) Flush() error {
	if s.pending == nil {
		return nil
	}
	err := s.sw.WriteBlock(*s.pending)
	s.pending = nil
	return err
}
