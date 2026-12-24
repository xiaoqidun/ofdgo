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
	"fmt"
	"image"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/xiaoqidun/gfxgo"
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
}

// ooxLayoutRegion 表示递归XY-Cut切分出的层次化页面版面区域树节点
type ooxLayoutRegion struct {
	kind     ooxRegionKind
	bounds   gfxgo.Rect
	atoms    []ooxLayoutAtom
	children []*ooxLayoutRegion
	card     *ooxLayoutCard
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
	if r == nil || r.reader == nil {
		return nil
	}
	usedFams := make(map[string]bool)
	for _, ep := range pages {
		if ep == nil {
			continue
		}
		for _, tx := range ep.texts {
			if tx.fontFamily != "" {
				usedFams[tx.fontFamily] = true
			}
			if tx.fontEastAsia != "" {
				usedFams[tx.fontEastAsia] = true
			}
			if tx.fontAscii != "" {
				usedFams[tx.fontAscii] = true
			}
		}
	}
	if len(usedFams) == 0 {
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
	return nextBlocks[1:]
}
