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
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"io"
	"maps"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/jbig2"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/pdfgo"
	"github.com/xiaoqidun/xpsgo"
)

// PNG无损压缩等级常量，支持无压缩Stored块及Deflate 1至9等级，独立于底层编码库类型
const (
	// PNGNoCompression 表示RFC2083标准无损无压缩PNG等级，适用于本地高DPI实时光栅预览
	PNGNoCompression = -2
	// PNGDefaultCompression 表示默认无损PNG压缩等级
	PNGDefaultCompression = 0
	// PNGBestSpeed 表示最快无损PNG压缩等级
	PNGBestSpeed = 1
	// PNGBestCompression 表示最高压缩率无损PNG压缩等级
	PNGBestCompression = 9
)

// xmpNamespace 表示XMP元数据命名空间
const xmpNamespace = "http://ns.adobe.com/xap/1.0/"

// creatorXMP 记录独立导出文件的制作软件
const creatorXMP = `<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#"><rdf:Description rdf:about="" xmlns:xmp="` + xmpNamespace + `"><xmp:CreatorTool>` + ofdCreator + `</xmp:CreatorTool></rdf:Description></rdf:RDF>`

// convertPageTaskBufLimit 限制池化复用的单页输出缓冲最大容量，超限时直接丢弃由GC回收
const convertPageTaskBufLimit = 1 << 20

// defaultRasterParallelBudget 定义光栅多页并发默认内存工作集预算上限
const defaultRasterParallelBudget = 96 << 20

// exportPageHeaderChunk 定义多页导出预读页面头部的分块大小，防止超过4096项LRU上限引发雪崩淘汰
const exportPageHeaderChunk = 2048

// ofdPNGTextChunks、ofdPNGSoftwareTextChunk、ofdJPEGXMPSegment与ofdJPEGExtraSegments为包级只读预计算元数据切片
var (
	ofdPNGTextChunks        = []gfxgo.PNGTextChunk{{Keyword: "Software", Text: ofdCreator}}
	ofdPNGSoftwareTextChunk = buildPNGSoftwareTextChunk()
	ofdJPEGXMPSegment       = buildJPEGXMPSegment()
	ofdJPEGExtraSegments    = [][]byte{ofdJPEGXMPSegment}
	exportBufioWriterPool   = sync.Pool{
		New: func() any {
			return bufio.NewWriterSize(nil, 64<<10)
		},
	}
)

// RenderedImage 保存单页光栅渲染结果图像及全画布不透明标志，便于调用方按需跳过白底清屏
// 自定义光栅后端场景下Opaque保守为false
type RenderedImage struct {
	Image  image.Image
	Opaque bool
}

// batchRasterExportKey 标记多页批量光栅导出上下文以区分单页独享图与跨页复用图
type batchRasterExportKey struct{}

// batchVectorExportKey 标记多页批量SVG/HTML矢量导出上下文以启用单页独享图二次命中缓存策略
type batchVectorExportKey struct{}

// renderWorkerQuotaKey 标识传递瓦片光栅化与图像编码并发核数配额的上下文键
type renderWorkerQuotaKey struct{}

// pngCompressionLevelKey 标识传递无损PNG压缩等级的上下文键
type pngCompressionLevelKey struct{}

// allowDecryptedRasterKey 标识允许加密OFD在纯图重封输出时脱密的包内上下文键
type allowDecryptedRasterKey struct{}

// renderWorkerQuota 定义单页渲染内部瓦片光栅化、PNG与JPEG条带编码的并发核数配额
type renderWorkerQuota struct {
	tileWorkers int
	pngWorkers  int
	jpegWorkers int
}

// imageMetadataWriter 在图像固定头之后插入元数据，不缓存图像主体
type imageMetadataWriter struct {
	writer io.Writer
	skip   int
	data   []byte
}

// pdfPageBaseLocKey 按页内容包路径与物理尺寸复用相同静态页面
type pdfPageBaseLocKey struct {
	baseLoc string
	box     Box
}

// pdfSharedPageRef 记录可跨页直接复用的PDF内容流、资源字典引用、透明标记与真实页框
type pdfSharedPageRef struct {
	contentRef       pdfgo.Reference
	resourcesRef     pdfgo.Reference
	usesTransparency bool
	box              Box
}

// pdfContentHashKey 使用128位高速非加密哈希与字节长度去重压缩后的PDF页面内容流
type pdfContentHashKey struct {
	hash   [16]byte
	length int
}

// pdfCompiledPage 保存单页并发渲染与预压缩后的轻量输出结果
type pdfCompiledPage struct {
	digest           pdfContentHashKey
	compressed       []byte
	box              Box
	resRef           pdfgo.Reference
	resKey           []byte
	resources        *codecpdf.ContentResources
	usesTransparency bool
	contentForNav    *PageContent
	err              error
}

// pdfExportWorker 封装单个PDF导出编译工作Goroutine跨页独占复用的渲染器、压缩器与资源签名缓存
type pdfExportWorker struct {
	session      *pdfStreamSession
	pdfOut       *pdfRenderer
	zw           *gfxgo.ZlibWriter
	zbuf         []byte
	resKeyBuf    []byte
	resKeySort   []pdfgo.Name
	localResRefs map[string]pdfgo.Reference
}

// pdfDeferredPage 保存因含跨页视频或延迟音频需在文档末尾写出的页面字典骨架
type pdfDeferredPage struct {
	index int
	dict  pdfgo.Dictionary
}

// rasterStreamPage 保存有界滑窗流式纯图导出单页编码后的轻量输出
type rasterStreamPage struct {
	widthMM  float64
	heightMM float64
	pixelW   int
	pixelH   int
	format   string
	data     []byte
	err      error
}

// isDefaultPDFBackend 判断PDF后端是否为内置默认实现
// 入参: backend PDF后端
// 返回: bool 是否为内置默认后端
func isDefaultPDFBackend(backend PDFBackend) bool {
	switch backend.(type) {
	case DefaultBackend, *DefaultBackend:
		return true
	default:
		return false
	}
}

// encodeRasterPDFImageStream 将滑窗生成的单页JPEG/PNG/JBIG2字节零重编码直通或编码为PDF图像流
// 入参: ctx 取消上下文, slot 单页光栅结果, comp 压缩配置, compressLevel zlib等级
// 返回: codecpdf.EncodedImageStream 已编码PDF图像流, error 编码或取消错误
func encodeRasterPDFImageStream(ctx context.Context, slot rasterStreamPage, comp CompressionOptions, compressLevel int) (codecpdf.EncodedImageStream, error) {
	pdfOpts := comp.pdfOptions()
	switch slot.format {
	case "jpg":
		raw := codecpdf.RawImage{
			Data:             slot.data,
			Width:            slot.pixelW,
			Height:           slot.pixelH,
			Filter:           "DCTDecode",
			ColorSpace:       "DeviceRGB",
			BitsPerComponent: 8,
		}
		if info, err := jpeg.DecodeConfig(bytes.NewReader(slot.data)); err == nil && info.ColorModel == color.GrayModel {
			raw.ColorSpace = "DeviceGray"
		}
		return codecpdf.EncodeRawImageStream(ctx, &raw, pdfOpts, image.Point{})
	case "jb2":
		raw := codecpdf.RawImage{
			Data:             slot.data,
			Width:            slot.pixelW,
			Height:           slot.pixelH,
			Filter:           "JBIG2Decode",
			ColorSpace:       "DeviceGray",
			BitsPerComponent: 1,
		}
		return codecpdf.EncodeRawImageStream(ctx, &raw, pdfOpts, image.Point{})
	case "png":
		if probed := probePDFRawPNG(ctx, slot.data, false); probed != nil {
			if enc, err := codecpdf.EncodeRawImageStream(ctx, probed, pdfOpts, image.Point{}); err == nil {
				return enc, nil
			}
		}
	}
	decoded, _, err := baseimage.DecodeContext(ctx, slot.data)
	if err != nil {
		return codecpdf.EncodedImageStream{}, err
	}
	return codecpdf.EncodePDFImageStreamInterpolate(ctx, decoded, pdfOpts, image.Point{}, compressLevel, nil)
}

// writeStreamOFDZipEntry 向流式OFD ZIP写出单个条目
// 入参: zw ZIP写出器, name 规范化包路径, method 压缩方法, data 条目字节
// 返回: error 写入错误
func writeStreamOFDZipEntry(zw *zip.Writer, name string, method uint16, data []byte) error {
	hdr := &zip.FileHeader{Name: name, Method: method}
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

// withBatchRasterExport 附加多页批量光栅导出上下文标记
// 入参: ctx 基础上下文
// 返回: context.Context 携带批导出标记的上下文
func withBatchRasterExport(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, batchRasterExportKey{}, true)
}

// batchRasterExportFromContext 判断当前渲染是否处于多页批量光栅导出模式
// 入参: ctx 当前上下文
// 返回: bool 是否为多页批量光栅导出
func batchRasterExportFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(batchRasterExportKey{}).(bool)
	return v
}

// withBatchVectorExport 附加多页批量SVG/HTML矢量导出上下文标记
// 入参: ctx 基础上下文
// 返回: context.Context 携带矢量批导出标记的上下文
func withBatchVectorExport(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, batchVectorExportKey{}, true)
}

// batchVectorExportFromContext 判断当前渲染是否处于多页批量SVG/HTML矢量导出模式
// 入参: ctx 当前上下文
// 返回: bool 是否为多页批量矢量导出
func batchVectorExportFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(batchVectorExportKey{}).(bool)
	return v
}

// withAllowDecryptedRaster 附加允许加密OFD纯图导出脱密的包内上下文标记
// 入参: ctx 基础上下文
// 返回: context.Context 携带脱密标记的上下文
func withAllowDecryptedRaster(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, allowDecryptedRasterKey{}, true)
}

// allowDecryptedRasterFromContext 判断当前纯图OFD导出上下文是否显式允许脱密写出
// 入参: ctx 当前上下文
// 返回: bool 是否允许脱密写出
func allowDecryptedRasterFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(allowDecryptedRasterKey{}).(bool)
	return v
}

// remapOFDOutlinesByPageID 按目标页标识映射表将源OFD目录树重映射为导出文档目录树
// 入参: elems 源目录节点列表, dstPageByID 归一化源页标识到目标1基页码映射
// 返回: []OutlineInfo 重映射后的有效目录树
func remapOFDOutlinesByPageID(elems []OutlineElem, dstPageByID map[string]int) []OutlineInfo {
	if len(elems) == 0 {
		return nil
	}
	var out []OutlineInfo
	for _, el := range elems {
		children := remapOFDOutlinesByPageID(el.OutlineElem, dstPageByID)
		title := strings.TrimSpace(el.Title)
		if title == "" {
			if len(children) > 0 {
				out = append(out, children...)
			}
			continue
		}
		hasTarget := false
		dstPage := 0
		for _, act := range el.Actions {
			if act.Goto != nil && act.Goto.Dest != nil {
				hasTarget = true
				if p, ok := dstPageByID[editorResourceID(act.Goto.Dest.PageID)]; ok {
					dstPage = p
					break
				}
			}
		}
		if hasTarget {
			if dstPage > 0 {
				out = append(out, OutlineInfo{Title: title, Expanded: el.Expanded, Page: dstPage, Children: children})
			} else if len(children) > 0 {
				out = append(out, OutlineInfo{Title: title, Expanded: el.Expanded, Page: 0, Children: children})
			}
			continue
		}
		if len(el.OutlineElem) == 0 || len(children) > 0 {
			out = append(out, OutlineInfo{Title: title, Expanded: el.Expanded, Page: 0, Children: children})
		}
	}
	return out
}

// WithRenderWorkerQuota 将瓦片光栅化与图像条带编码并发核数配额绑定至上下文
// 入参: ctx 基础上下文，nil使用后台上下文, tileWorkers 瓦片光栅化核数，非正数表示自适应, encodeWorkers 图像编码核数，非正数表示自适应
// 返回: context.Context 携带并发配额的子上下文
func WithRenderWorkerQuota(ctx context.Context, tileWorkers, encodeWorkers int) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return withRenderWorkerQuota(ctx, renderWorkerQuota{
		tileWorkers: tileWorkers,
		pngWorkers:  encodeWorkers,
		jpegWorkers: encodeWorkers,
	})
}

// WithPNGCompressionLevel 将无损PNG压缩等级(PNGNoCompression或1至9)绑定至上下文，未设置或越界时默认3
// 入参: ctx 基础上下文，nil使用后台上下文, level 无损压缩等级
// 返回: context.Context 携带PNG压缩等级的子上下文
func WithPNGCompressionLevel(ctx context.Context, level int) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, pngCompressionLevelKey{}, level)
}

// fillWhiteBackground 填充白色背景，复用当前导出图片的RGBA像素
// 入参: img 图片对象
// 返回: image.Image 图片对象
func fillWhiteBackground(img image.Image) image.Image {
	bounds := img.Bounds()
	if rgba, ok := img.(*image.RGBA); ok {
		width := bounds.Dx() * 4
		for y := 0; y < bounds.Dy(); y++ {
			start := rgba.PixOffset(bounds.Min.X, bounds.Min.Y+y)
			row := rgba.Pix[start : start+width]
			for i := 0; i < len(row); i += 4 {
				if alpha := 255 - row[i+3]; alpha != 0 {
					row[i] = uint8(min(255, int(row[i])+int(alpha)))
					row[i+1] = uint8(min(255, int(row[i+1])+int(alpha)))
					row[i+2] = uint8(min(255, int(row[i+2])+int(alpha)))
					row[i+3] = 255
				}
			}
		}
		return rgba
	}
	dst := image.NewRGBA(bounds)
	draw.Draw(dst, bounds, image.White, image.Point{}, draw.Src)
	draw.Draw(dst, bounds, img, bounds.Min, draw.Over)
	return dst
}

// rendererUsesDefaultBackends 判断渲染器全部非空后端是否均为内置线程安全默认实现
// 入参: b 后端组合
// 返回: bool 是否可安全用于Fork多核并行渲染
func rendererUsesDefaultBackends(b RenderBackends) bool {
	def := defaultRenderBackends()
	return (b.FontResources == nil || sameBackend(b.FontResources, def.FontResources)) &&
		(b.Fonts == nil || sameBackend(b.Fonts, def.Fonts)) &&
		(b.Geometry == nil || sameBackend(b.Geometry, def.Geometry)) &&
		(b.Compiler == nil || sameBackend(b.Compiler, def.Compiler)) &&
		(b.Raster == nil || sameBackend(b.Raster, def.Raster)) &&
		(b.SVG == nil || sameBackend(b.SVG, def.SVG)) &&
		(b.PDF == nil || sameBackend(b.PDF, def.PDF)) &&
		(b.XPS == nil || sameBackend(b.XPS, def.XPS))
}

// planAdaptiveRasterWorkers 按单页真实像素工作集、内存预算、页内条带并行收益与总可用CPU核数均衡分配页间与页内并行核数
// 始终尽量满足pageWorkers*innerWorkers≈totalWorkers，高清大图与常规页兼顾低堆峰与抗长尾，小页全核页间并行且无固定硬上限
// 入参: totalWorkers 可用总核数, pageCount 导出页数, canvasBytes 单页光栅画布字节数估算, memBudget 可用内存预算(<=0采用默认值), streamingPNG 是否走无整页画布条带流式PNG编码
// 返回: int 页面并发数, int 单页内部并发核数
func planAdaptiveRasterWorkers(totalWorkers, pageCount int, canvasBytes, memBudget int64, streamingPNG bool) (int, int) {
	total := max(1, totalWorkers)
	maxPages := min(max(1, pageCount), total)
	if memBudget <= 0 {
		memBudget = int64(defaultRasterParallelBudget)
	}
	var pageEst int64
	if streamingPNG {
		pageEst = max(canvasBytes/2+int64(4<<20), int64(10<<20))
	} else if canvasBytes > math.MaxInt64-int64(4<<20) {
		pageEst = math.MaxInt64
	} else {
		pageEst = max(canvasBytes+int64(4<<20), int64(16<<20))
	}
	memPages := max(1, int(memBudget/pageEst))
	desiredInner := 1
	if total > 1 && canvasBytes > 0 {
		innerStrideBytes := int64(16 << 20)
		if streamingPNG {
			innerStrideBytes = int64(8 << 20)
		}
		if canvasBytes >= int64(total)*innerStrideBytes {
			desiredInner = total
		} else {
			desiredInner = max(1, int((canvasBytes+innerStrideBytes-1)/innerStrideBytes))
		}
	}
	pageWorkers := max(1, min(maxPages, min(memPages, max(1, total/desiredInner))))
	innerWorkers := max(1, total/pageWorkers)
	return pageWorkers, innerWorkers
}

// planRasterParallelWorkersMode 根据单页真实像素工作集、内存预算与是否条带流式PNG规划多页光栅并发数与单页内部编码核数
// 入参: ctx 取消上下文, r 渲染器, doc 文档定义, indices 导出页索引, totalWorkers 可用总核数, pool 共享转换调度器, streamingPNG 是否走无整页画布条带流式PNG编码
// 返回: int 页面并发数, int 单页内部并发核数
func planRasterParallelWorkersMode(ctx context.Context, r *Renderer, doc *Document, indices []int, totalWorkers int, pool *ConversionPool, streamingPNG bool) (int, int) {
	memBudget := int64(defaultRasterParallelBudget)
	if pool != nil {
		if lim := pool.memoryLimit(); lim > 0 {
			memBudget = lim
		}
	} else if rt := r.runtime(); rt != nil && rt.pool != nil {
		if lim := rt.pool.memoryLimit(); lim > 0 {
			memBudget = lim
		}
	}
	var canvasBytes int64
	if len(indices) > 0 && doc != nil && indices[0] >= 0 && indices[0] < len(doc.Pages.Page) {
		if hdr, err := r.reader.readPageHeaderContext(ctx, doc.Pages.Page[indices[0]]); err == nil {
			canvasBytes = estimateRasterPageBytes(r, &hdr)
		}
	}
	return planAdaptiveRasterWorkers(totalWorkers, len(indices), canvasBytes, memBudget, streamingPNG)
}

// formatPDFDate 将OFD或ISO日期文本规范化为PDF标准日期字符串
// 入参: raw 原始日期文本
// 返回: string PDF日期字符串, bool 是否解析成功
func formatPDFDate(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if strings.HasPrefix(s, "D:") {
		if _, err := pdfgo.ParseDate(s); err == nil {
			return s, true
		}
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return "D:" + t.Format("20060102"), true
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05Z07:00", "2006-01-02 15:04:05Z07:00"} {
		if t, err := time.Parse(layout, s); err == nil {
			return pdfgo.FormatDate(t), true
		}
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05", "20060102150405"} {
		if t, err := time.Parse(layout, s); err == nil {
			return "D:" + t.Format("20060102150405"), true
		}
	}
	if t, err := time.Parse("20060102", s); err == nil {
		return "D:" + t.Format("20060102"), true
	}
	if t, err := pdfgo.ParseDate(s); err == nil && t.Year() > 0 && t.Year() <= 9999 {
		return pdfgo.FormatDate(t), true
	}
	return "", false
}

// buildPDFInfoDict 构造符合PDF标准的文档信息字典
// 入参: r 渲染器
// 返回: pdfgo.Dictionary 文档信息字典, error 文本编码错误
func buildPDFInfoDict(r *Renderer) (pdfgo.Dictionary, error) {
	var info DocInfo
	if r.reader != nil {
		if docInfo, err := r.reader.DocInfo(); err == nil && docInfo != nil {
			info = *docInfo
		}
	}
	creator := info.Creator
	if creator == "" {
		creator = ofdCreator
	}
	var kwParts []string
	for _, kw := range info.Keywords {
		if trimmed := strings.TrimSpace(kw); trimmed != "" {
			kwParts = append(kwParts, trimmed)
		}
	}
	keywords := strings.Join(kwParts, ", ")
	dict := make(pdfgo.Dictionary)
	for _, field := range []struct {
		key   pdfgo.Name
		value string
	}{{"Title", info.Title}, {"Subject", info.Subject}, {"Author", info.Author}, {"Keywords", keywords}, {"Creator", creator}} {
		if field.value == "" {
			continue
		}
		encoded, err := pdfgo.EncodeTextString(field.value)
		if err != nil {
			return nil, err
		}
		dict[field.key] = encoded
	}
	dict["Producer"] = pdfgo.String(ofdCreator)
	if created, ok := formatPDFDate(info.CreationDate); ok {
		dict["CreationDate"] = pdfgo.String(created)
	} else {
		dict["CreationDate"] = pdfgo.String(pdfgo.FormatDate(time.Now().UTC()))
	}
	if modified, ok := formatPDFDate(info.ModDate); ok {
		dict["ModDate"] = pdfgo.String(modified)
	}
	return dict, nil
}

// newPDFExportWorker 创建独占复用压缩器、内容流构建器与局部缓存的PDF单页编译工作器
// 入参: session 共享PDF会话
// 返回: *pdfExportWorker 工作器实例
func newPDFExportWorker(session *pdfStreamSession) *pdfExportWorker {
	lvl := 6
	if session.compressLevel == zlib.BestCompression {
		lvl = 9
	} else if session.compressLevel >= 0 && session.compressLevel <= 9 {
		lvl = session.compressLevel
	}
	return &pdfExportWorker{
		session:      session,
		zw:           gfxgo.AcquireZlibWriter(nil, lvl),
		resKeyBuf:    make([]byte, 0, 256),
		localResRefs: make(map[string]pdfgo.Reference, 8),
	}
}

// compilePDFPage 在独立Goroutine或主Goroutine中复用pdfExportWorker完成单页内容读取、渲染、压缩、压缩后SHA-256摘要与零分配资源键查询
// 入参: ctx 取消上下文, r 当前工作渲染器, w 工作Goroutine独占复用状态, page 页面描述, checkNav 是否检查页面导航
// 返回: pdfCompiledPage 编译结果, int 原始未压缩字节数
func compilePDFPage(ctx context.Context, r *Renderer, w *pdfExportWorker, page RenderDocumentPage, checkNav bool) (pdfCompiledPage, int) {
	content, err := page.ReadContent(ctx, r.reader)
	if err != nil {
		return pdfCompiledPage{err: fmt.Errorf("failed to read page: %w", err)}, 0
	}
	box := page.Box
	if !rasterPositive(box.W) || !rasterPositive(box.H) {
		box, err = r.PageBoxContext(ctx, content)
		if err != nil {
			return pdfCompiledPage{err: fmt.Errorf("failed to read page area: %w", err)}, 0
		}
		if !rasterPositive(box.W) || !rasterPositive(box.H) {
			return pdfCompiledPage{err: fmt.Errorf("invalid PDF page size: %g x %g", box.W, box.H)}, 0
		}
	}
	if w.pdfOut == nil {
		w.pdfOut = w.session.acquirePageRenderer(ctx, r, box.W, box.H)
		w.pdfOut.zw = w.zw
	} else {
		w.pdfOut.resetForPage(ctx, r, box.W, box.H)
		w.pdfOut.zw = w.zw
	}
	renderErr := w.pdfOut.renderPage(content, false)
	if renderErr != nil {
		return pdfCompiledPage{err: renderErr}, 0
	}
	if w.pdfOut.imageError != nil {
		return pdfCompiledPage{err: w.pdfOut.imageError}, 0
	}
	raw := w.pdfOut.content.Bytes()
	scratch := w.zw.CompressAppend(w.zbuf[:0], raw)
	w.zbuf = scratch
	digest := pdfContentHashKey{hash: pdfFastHash128(scratch), length: len(scratch)}
	compressed := make([]byte, len(scratch))
	copy(compressed, scratch)
	if cap(scratch) > 1<<20 {
		w.zbuf = nil
	}
	var navContent *PageContent
	if checkNav && pageNeedsPDFNavigation(r, content) {
		navContent = content
	}
	res := w.pdfOut.content.Resources()
	usesTransparency := res != nil && (len(res.ExtGStates) > 0 || len(res.XObjects) > 0 || len(res.Patterns) > 0)
	var resRef pdfgo.Reference
	var resKey []byte
	var clonedRes *codecpdf.ContentResources
	if res != nil {
		w.resKeyBuf = res.AppendKey(w.resKeyBuf[:0], &w.resKeySort)
		if cachedRef, ok := w.localResRefs[string(w.resKeyBuf)]; ok {
			resRef = cachedRef
		} else if sharedRef, ok := w.session.graphics.LookupResourceDictRef(w.resKeyBuf); ok {
			w.localResRefs[string(w.resKeyBuf)] = sharedRef
			resRef = sharedRef
		} else {
			resKey = slices.Clone(w.resKeyBuf)
			clonedRes = res.Clone()
		}
	}
	return pdfCompiledPage{
		digest:           digest,
		compressed:       compressed,
		box:              box,
		resRef:           resRef,
		resKey:           resKey,
		resources:        clonedRes,
		usesTransparency: usesTransparency,
		contentForNav:    navContent,
	}, len(raw)
}

// commitCompiledPDFPage 按压缩流摘要与预查资源引用去重并流式写出单页内容流与资源字典
// 入参: sw 流式PDF写出器, session 共享PDF会话, res 已编译页面数据
// 返回: pdfgo.Reference 内容流引用, pdfgo.Reference 资源字典引用, error 写入错误
func commitCompiledPDFPage(sw *pdfgo.StreamWriter, session *pdfStreamSession, res pdfCompiledPage) (pdfgo.Reference, pdfgo.Reference, error) {
	session.writeMu.Lock()
	defer session.writeMu.Unlock()
	if session.writeErr != nil {
		return pdfgo.Reference{}, pdfgo.Reference{}, session.writeErr
	}
	contentRef, exists := session.contentRefs[res.digest]
	if !exists {
		contentRef = sw.AllocRef()
		if err := sw.WritePreencodedStream(contentRef, pdfgo.Dictionary{"Filter": pdfgo.Name("FlateDecode")}, res.compressed); err != nil {
			session.writeErr = err
			return pdfgo.Reference{}, pdfgo.Reference{}, err
		}
		session.contentRefs[res.digest] = contentRef
	}
	if res.resRef.Number != 0 {
		return contentRef, res.resRef, nil
	}
	var resRef pdfgo.Reference
	var err error
	if len(res.resKey) > 0 {
		resRef, err = session.graphics.ResourceDictRefWithKey(sw, res.resources, res.resKey)
	} else {
		resRef, err = session.graphics.ResourceDictRef(sw, res.resources)
	}
	if err != nil {
		session.writeErr = err
		return pdfgo.Reference{}, pdfgo.Reference{}, err
	}
	return contentRef, resRef, nil
}

// pageNeedsPDFNavigation 快速判断页面是否存在动作、带动作模板或页面注释，避免无导航页滞留内存
// 入参: r 渲染器, page 页面内容
// 返回: bool 是否需要执行导航收集
func pageNeedsPDFNavigation(r *Renderer, page *PageContent) bool {
	if page == nil {
		return false
	}
	if len(page.Actions) > 0 {
		return true
	}
	if len(r.pageActionSources(page)) > 0 {
		return true
	}
	if len(r.pageOpenActionSources(page)) > 0 {
		return true
	}
	if r.renderAnnotations && r.reader != nil {
		ctx := r.pageContext
		if ctx == nil {
			ctx = r.outputContext()
		}
		if r.reader.doc != nil || r.reader.ofd != nil {
			if err := r.reader.ensureAnnotationIndexContext(ctx); err != nil {
				return true
			}
		}
		if readerMayHavePageAnnotations(r.reader, page.ID) {
			if annots, err := r.reader.pageAnnotationsContext(ctx, page.ID); err == nil && len(annots) > 0 {
				return true
			}
		}
	}
	return false
}

// canReusePDFBaseLoc 判断页面是否不含专属注解与签章，允许按BaseLoc直接跳过读取与渲染
// 入参: r 渲染器, page 页面描述
// 返回: bool 是否允许BaseLoc快速复用
func canReusePDFBaseLoc(r *Renderer, page RenderDocumentPage) bool {
	if r.OnPageText != nil || page.Source.BaseLoc == "" || page.Content != nil || r.reader == nil {
		return false
	}
	ctx := r.pageContext
	if ctx == nil {
		ctx = r.outputContext()
	}
	pageID := page.Source.ID
	if r.renderAnnotations {
		if r.reader.doc != nil || r.reader.ofd != nil {
			if err := r.reader.ensureAnnotationIndexContext(ctx); err != nil {
				return false
			}
		}
		if readerMayHavePageAnnotations(r.reader, pageID) {
			if annots, err := r.reader.pageAnnotationsContext(ctx, pageID); err != nil || len(annots) > 0 {
				return false
			}
		}
	}
	if err := r.reader.ensureSignatureIndexContext(ctx); err != nil {
		return false
	}
	if readerMayHavePageStamps(r.reader, pageID) {
		if err := r.reader.ensurePageStampsContext(ctx, pageID); err != nil {
			return false
		}
		return len(r.reader.stamps[r.reader.resolveStampPageID(pageID)]) == 0
	}
	return true
}

// acquireBufferedWriter 为裸io.Writer包裹64KB池化缓冲写入器，已有缓冲或内存缓冲时零开销直通
// 回调入参true先刷盘再归还，false丢弃未刷数据直接归还，直通时回调为nil
// 入参: w 目标输出流
// 返回: io.Writer 输出写入器, func(bool) error
func acquireBufferedWriter(w io.Writer) (io.Writer, func(bool) error) {
	switch w.(type) {
	case *bytes.Buffer, *bufio.Writer:
		return w, nil
	}
	bw := exportBufioWriterPool.Get().(*bufio.Writer)
	bw.Reset(w)
	return bw, func(flush bool) error {
		var err error
		if flush {
			err = bw.Flush()
		}
		bw.Reset(nil)
		exportBufioWriterPool.Put(bw)
		return err
	}
}

// buildPNGSoftwareTextChunk 预计算包含软件标识的只读PNG tEXt元数据块
// 返回: []byte 完整tEXt数据块字节
func buildPNGSoftwareTextChunk() []byte {
	text := []byte("Software\x00" + ofdCreator)
	chunk := make([]byte, len(text)+12)
	binary.BigEndian.PutUint32(chunk, uint32(len(text)))
	copy(chunk[4:], "tEXt")
	copy(chunk[8:], text)
	binary.BigEndian.PutUint32(chunk[len(chunk)-4:], crc32.ChecksumIEEE(chunk[4:len(chunk)-4]))
	return chunk
}

// buildJPEGXMPSegment 预计算包含软件标识的只读JPEG APP1 XMP元数据段
// 返回: []byte 完整APP1段字节
func buildJPEGXMPSegment() []byte {
	metadata := []byte(xmpNamespace + "\x00" + creatorXMP)
	segment := make([]byte, len(metadata)+4)
	segment[0], segment[1] = 0xff, 0xe1
	binary.BigEndian.PutUint16(segment[2:], uint16(len(metadata)+2))
	copy(segment[4:], metadata)
	return segment
}

// resolveEncodeWorkers 按显式配额与运行时活跃渲染数解析PNG或JPEG条带编码核数
// 入参: rt 运行时策略, explicit 显式核数配额
// 返回: int 编码工作核数
func resolveEncodeWorkers(rt *Runtime, explicit int) int {
	if explicit > 0 {
		return explicit
	}
	if rt != nil {
		return rt.renderWorkers(0)
	}
	return min(8, runtime.GOMAXPROCS(0))
}

// pngCompressionLevel 读取当前上下文的无损PNG压缩等级，有效值为PNGNoCompression或1至9，默认3
// 入参: ctx 当前上下文
// 返回: int 无损PNG压缩等级
func pngCompressionLevel(ctx context.Context) int {
	if ctx != nil {
		if level, ok := ctx.Value(pngCompressionLevelKey{}).(int); ok && (level == PNGNoCompression || (level >= 1 && level <= 9)) {
			return level
		}
	}
	return 3
}

// gfxPNGCompressionLevel 将公开PNG压缩等级常量映射到底层gfxgo编码等级
// 入参: level 公开无损PNG压缩等级
// 返回: int gfxgo压缩等级
func gfxPNGCompressionLevel(level int) int {
	if level == PNGNoCompression {
		return gfxgo.PNGNoCompression
	}
	return level
}

// withRenderWorkerQuota 将内部光栅与图像编码核数配额绑定至上下文
// 入参: ctx 基础上下文, quota 并发核数配额
// 返回: context.Context 携带配额的子上下文
func withRenderWorkerQuota(ctx context.Context, quota renderWorkerQuota) context.Context {
	return context.WithValue(ctx, renderWorkerQuotaKey{}, quota)
}

// renderTileWorkers 读取当前上下文的瓦片光栅化核数配额，未设置时返回0允许单页满核并行
// 入参: ctx 当前上下文
// 返回: int 瓦片工作核数
func renderTileWorkers(ctx context.Context) int {
	if ctx != nil {
		if q, ok := ctx.Value(renderWorkerQuotaKey{}).(renderWorkerQuota); ok && q.tileWorkers > 0 {
			return q.tileWorkers
		}
	}
	return 0
}

// renderPNGWorkers 读取当前上下文的PNG条带编码核数配额，未设置时返回0允许单页满核并行
// 入参: ctx 当前上下文
// 返回: int PNG编码工作核数
func renderPNGWorkers(ctx context.Context) int {
	if ctx != nil {
		if q, ok := ctx.Value(renderWorkerQuotaKey{}).(renderWorkerQuota); ok && q.pngWorkers > 0 {
			return q.pngWorkers
		}
	}
	return 0
}

// renderJPEGWorkers 读取当前上下文的JPEG条带编码核数配额，未设置时返回0允许单页满核并行
// 入参: ctx 当前上下文
// 返回: int JPEG编码工作核数
func renderJPEGWorkers(ctx context.Context) int {
	if ctx != nil {
		if q, ok := ctx.Value(renderWorkerQuotaKey{}).(renderWorkerQuota); ok && q.jpegWorkers > 0 {
			return q.jpegWorkers
		}
	}
	return 0
}

// encodeRasterPageImageWithFormat 按内容形态与压缩档位将光栅页图像编码为JPEG、PNG或JBIG2字节，并返回图像格式与像素尺寸
// 入参: ctx 取消上下文, img 页面像素图, format 目标文档格式, mode 内容形态, comp 压缩配置, dpi 物理DPI
// 返回: []byte 编码后图像字节, string 图像格式("jpg"、"png"或"jb2"), int 像素宽度, int 像素高度, error 编码或取消错误
func encodeRasterPageImageWithFormat(ctx context.Context, img image.Image, format string, mode ContentMode, comp CompressionOptions, dpi float64) ([]byte, string, int, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", 0, 0, err
	}
	if img == nil {
		return nil, "", 0, 0, fmt.Errorf("nil rendered page image")
	}
	bounds := img.Bounds()
	pw, ph := bounds.Dx(), bounds.Dy()
	white := color.RGBA{R: 255, G: 255, B: 255, A: 255}
	pngLevel := PNGDefaultCompression
	if comp.Mode == CompressionLossless {
		pngLevel = PNGBestCompression
	}
	pngWorkers := max(1, renderPNGWorkers(ctx))
	jpegWorkers := max(1, renderJPEGWorkers(ctx))
	encodePNG := func(target image.Image) ([]byte, error) {
		var buf bytes.Buffer
		opts := gfxgo.PNGEncodeOptions{
			CompressionLevel: gfxPNGCompressionLevel(pngLevel),
			Workers:          pngWorkers,
			KnownOpaque:      true,
		}
		if err := gfxgo.EncodePNGContext(ctx, &buf, target, opts); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	switch mode {
	case ContentModeMono:
		mono, err := applyImageColorMode(ctx, img, ImageColorMono)
		if err != nil {
			return nil, "", 0, 0, err
		}
		pngBytes, err := encodePNG(mono)
		if err != nil {
			return nil, "", 0, 0, err
		}
		if format == FormatOFD || format == FormatPDF {
			jbOpts := jbig2EncodeOptionsForTool(dpi)
			var jbBuf bytes.Buffer
			if jbErr := jbig2.EncodeContext(ctx, &jbBuf, mono, jbOpts); jbErr == nil && jbBuf.Len() > 0 && jbBuf.Len() < len(pngBytes) {
				return jbBuf.Bytes(), "jb2", pw, ph, nil
			}
			if err := ctx.Err(); err != nil {
				return nil, "", 0, 0, err
			}
		}
		return pngBytes, "png", pw, ph, nil
	case ContentModeGray:
		gray, err := applyImageColorMode(ctx, img, ImageColorGray)
		if err != nil {
			return nil, "", 0, 0, err
		}
		if comp.Mode == CompressionLossy {
			var buf bytes.Buffer
			if err := gfxgo.EncodeJPEGContext(ctx, &buf, gray, gfxgo.JPEGEncodeOptions{Quality: comp.ImageQuality(), Workers: jpegWorkers}); err != nil {
				return nil, "", 0, 0, err
			}
			return buf.Bytes(), "jpg", pw, ph, nil
		}
		data, err := encodePNG(gray)
		return data, "png", pw, ph, err
	default:
		if imageHasAlpha(img) {
			img = flattenImageOpaque(img, white)
		}
		if comp.Mode == CompressionLossy {
			var buf bytes.Buffer
			if err := gfxgo.EncodeJPEGContext(ctx, &buf, img, gfxgo.JPEGEncodeOptions{Quality: comp.ImageQuality(), Workers: jpegWorkers}); err != nil {
				return nil, "", 0, 0, err
			}
			return buf.Bytes(), "jpg", pw, ph, nil
		}
		data, err := encodePNG(img)
		return data, "png", pw, ph, err
	}
}

// encodeRasterPageImage 按内容形态与压缩档位将光栅页图像编码为JPEG、PNG或JBIG2字节
// 入参: ctx 取消上下文, img 页面像素图, format 目标文档格式, mode 内容形态, comp 压缩配置, dpi 物理DPI
// 返回: []byte 编码后图像字节, error 编码或取消错误
func encodeRasterPageImage(ctx context.Context, img image.Image, format string, mode ContentMode, comp CompressionOptions, dpi float64) ([]byte, error) {
	data, _, _, _, err := encodeRasterPageImageWithFormat(ctx, img, format, mode, comp, dpi)
	return data, err
}

// RenderTo 按格式渲染单页，JPEG使用95画质
// 入参: page 页面内容, writer 输出流, format svg、pdf、xps、oxps、openxps、html、htm、png、jpg、jpeg或txt
// 返回: error 错误信息
func (r *Renderer) RenderTo(page *PageContent, writer io.Writer, format string) error {
	return r.RenderToContext(context.Background(), page, writer, format)
}

// RenderToContext 按取消上下文与格式渲染单页，JPEG使用95画质
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容, writer 输出流, format svg、pdf、xps、oxps、openxps、html、htm、png、jpg、jpeg或txt
// 返回: error 渲染、写入或取消错误
func (r *Renderer) RenderToContext(ctx context.Context, page *PageContent, writer io.Writer, format string) error {
	if r == nil {
		return fmt.Errorf("renderer is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, render, err := r.outputRenderer(format)
	if err != nil {
		return err
	}
	return render(ctx, page, writer)
}

// RenderToZIP 逐页渲染并写入ZIP，文件编号按总页数补零，出错时调用方应丢弃输出
// TXT只解析文字提取所需的图元
// 入参: writer 输出流, format svg、pdf、xps、oxps、openxps、html、htm、png、jpg、jpeg或txt, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 错误信息
func (r *Renderer) RenderToZIP(writer io.Writer, format string, indices ...int) error {
	return r.RenderToZIPContext(context.Background(), writer, format, indices...)
}

// RenderToZIPContext 按取消上下文逐页渲染并写入ZIP，文件编号按总页数补零
// 入参: ctx 取消上下文，nil使用后台上下文, writer 输出流, format svg、pdf、xps、oxps、openxps、html、htm、png、jpg、jpeg或txt, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 渲染、写入或取消错误
func (r *Renderer) RenderToZIPContext(ctx context.Context, writer io.Writer, format string, indices ...int) error {
	if r == nil {
		return fmt.Errorf("renderer is nil")
	}
	if writer == nil {
		return fmt.Errorf("missing output writer")
	}
	ctx = r.runtime().context(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() {
		r.pageContext = prevCtx
		if r.reader != nil {
			r.reader.exportTemplates = nil
		}
	}()
	extension, render, err := r.outputRenderer(format)
	if err != nil {
		return err
	}
	if err := r.compression.Validate(); err != nil {
		return err
	}
	if err := r.compatibility.Validate(); err != nil {
		return err
	}
	doc, err := r.reader.docStructureContext(ctx)
	if err != nil {
		return err
	}
	count := len(doc.Pages.Page)
	indices, err = exportPageIndices(count, indices)
	if err != nil {
		return err
	}
	method := zip.Deflate
	if extension == "png" || extension == "jpg" || extension == "xps" || extension == "oxps" {
		method = zip.Store
	}
	width := len(strconv.Itoa(count))
	if err := r.exportProgress(0, len(indices)); err != nil {
		return err
	}
	var countWritten int64
	archive := zip.NewWriter(convertWriter{ctx: ctx, writer: writer, count: &countWritten})
	configureArchive(archive, r.compression)
	totalWorkers := conversionWorkers(ctx)
	if len(indices) > 1 && totalWorkers > 1 && r.OnPageText == nil && rendererUsesDefaultBackends(r.backends) {
		raster := extension == "png" || extension == "jpg"
		precompressLevel := -1
		if method == zip.Deflate {
			precompressLevel = 6
			if r.compression.Mode != CompressionUnchanged {
				precompressLevel = 9
			}
		}
		if err := r.renderPagesParallelCore(ctx, indices, format, extension == "txt", raster, totalWorkers, precompressLevel, func(i int, task *convertPageTask) error {
			name := fmt.Sprintf("%0*d.%s", width, task.index+1, extension)
			if precompressLevel >= 0 {
				compData := task.compBuf.Bytes()
				header := zip.FileHeader{Name: name}
				prepareOutputHeader(&header, zip.Deflate, task.rawSize, uint64(len(compData)), task.crc)
				entry, err := archive.CreateRaw(&header)
				if err != nil {
					return err
				}
				if _, err := entry.Write(compData); err != nil {
					return err
				}
			} else {
				entry, err := archive.CreateHeader(&zip.FileHeader{
					Name:   name,
					Method: method,
				})
				if err != nil {
					return err
				}
				if _, err := entry.Write(task.buf.Bytes()); err != nil {
					return err
				}
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			return r.exportProgress(i+1, len(indices))
		}); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := archive.Close(); err != nil {
			return err
		}
		return ctx.Err()
	}
	isBatchRaster := extension == "png" || extension == "jpg"
	isBatchVector := len(indices) > 1 && (extension == "svg" || extension == "html")
	renderCtx := ctx
	if isBatchRaster {
		renderCtx = withBatchRasterExport(ctx)
	} else if isBatchVector {
		renderCtx = withBatchVectorExport(ctx)
	}
	for i, index := range indices {
		var page *PageContent
		var pageRelease func()
		var err error
		if r.OnPageText == nil {
			page, pageRelease, err = r.reader.readPageContentUncachedPooled(ctx, doc.Pages.Page[index], extension == "txt")
		} else {
			page, err = r.reader.readPageContentUncached(ctx, doc.Pages.Page[index], extension == "txt")
			pageRelease = nopZipRelease
		}
		if err != nil {
			return fmt.Errorf("failed to read page %d: %w", index+1, err)
		}
		entry, err := archive.CreateHeader(&zip.FileHeader{
			Name:   fmt.Sprintf("%0*d.%s", width, index+1, extension),
			Method: method,
		})
		if err != nil {
			pageRelease()
			return err
		}
		err = render(renderCtx, page, entry)
		pageRelease()
		if err != nil {
			return fmt.Errorf("failed to export page %d: %w", index+1, err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.exportProgress(i+1, len(indices)); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := archive.Close(); err != nil {
		return err
	}
	return ctx.Err()
}

// RenderToText 导出页面原文为UTF-8文本，以换行分隔非空文本对象
// 入参: page 页面内容, writer 输出流
// 返回: error 错误信息
func (r *Renderer) RenderToText(page *PageContent, writer io.Writer) error {
	return r.RenderToTextContext(context.Background(), page, writer)
}

// RenderToTextContext 按取消上下文导出页面原文为UTF-8文本
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容, writer 输出流
// 返回: error 提取、写入或取消错误
func (r *Renderer) RenderToTextContext(ctx context.Context, page *PageContent, writer io.Writer) error {
	if r == nil {
		return fmt.Errorf("renderer is nil")
	}
	if writer == nil {
		return fmt.Errorf("missing output writer")
	}
	if page == nil {
		return fmt.Errorf("page is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	text, err := r.PageTextContext(ctx, page)
	if err != nil {
		return err
	}
	var written int64
	writer = convertWriter{ctx: ctx, writer: writer, count: &written}
	_, err = text.WriteTo(writer)
	if err != nil {
		return err
	}
	return ctx.Err()
}

// RenderToMultiPageText 逐页导出UTF-8原文，以换行分隔非空页面，出错时调用方应丢弃输出
// 入参: writer 输出流, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 错误信息
func (r *Renderer) RenderToMultiPageText(writer io.Writer, indices ...int) error {
	return r.RenderToMultiPageTextContext(context.Background(), writer, indices...)
}

// RenderToMultiPageTextContext 按取消上下文逐页导出UTF-8原文
// 入参: ctx 取消上下文，nil使用后台上下文, writer 输出流, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 提取、写入或取消错误
func (r *Renderer) RenderToMultiPageTextContext(ctx context.Context, writer io.Writer, indices ...int) error {
	if r == nil {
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
	var pageCompiler bool
	switch r.backends.Compiler.(type) {
	case DefaultBackend, *DefaultBackend:
		pageCompiler = true
	}
	prevCtx, prevContentOnly := r.pageContext, r.textContentOnly
	r.pageContext, r.textContentOnly = ctx, pageCompiler
	defer func() {
		r.pageContext, r.textContentOnly = prevCtx, prevContentOnly
		if !prevContentOnly && r.fontSourcesCache != nil {
			r.fontSourcesCache.preparedLight = nil
		}
	}()
	doc, err := r.reader.docStructureContext(ctx)
	if err != nil {
		return err
	}
	indices, err = exportPageIndices(len(doc.Pages.Page), indices)
	if err != nil {
		return err
	}
	if err := r.exportProgress(0, len(indices)); err != nil {
		return err
	}
	var count int64
	bw := bufio.NewWriterSize(convertWriter{ctx: ctx, writer: writer, count: &count}, 64<<10)
	if pageCompiler && len(indices) >= 4 {
		workers := min(runtime.GOMAXPROCS(0), len(indices)/2)
		if workers < 2 && runtime.GOMAXPROCS(0) >= 2 {
			workers = 2
		}
		if shared := r.runtime(); shared != nil && shared.options.Parallelism > 0 && shared.options.Parallelism < workers {
			workers = shared.options.Parallelism
		}
		if pool, _ := ctx.Value(conversionPoolKey{}).(*ConversionPool); pool != nil {
			if limit := conversionWorkers(ctx); limit > 0 && limit < workers {
				workers = limit
			}
		}
		if workers > 1 {
			if err := r.renderMultiPageTextParallel(ctx, doc.Pages.Page, indices, workers, bw); err != nil {
				return err
			}
			if err := bw.Flush(); err != nil {
				return err
			}
			return ctx.Err()
		}
	}
	if err := r.renderMultiPageTextSerial(ctx, doc.Pages.Page, indices, bw); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	return ctx.Err()
}

// renderMultiPageTextSerial 串行逐页零DOM流式提取并写出UTF-8文本至缓冲输出流，遇复杂页无缝回退标准DOM路径
// 入参: ctx 取消上下文, pages 页面列表, indices 待导出页码索引, bw 缓冲写入器
// 返回: error 提取、写入或取消错误
func (r *Renderer) renderMultiPageTextSerial(ctx context.Context, pages []Page, indices []int, bw *bufio.Writer) error {
	written := false
	var pageBuf bytes.Buffer
	canStream := r.textContentOnly && r.OnPageText == nil && !r.printing && r.reader != nil
	var tplCache map[string][]byte
	if canStream && len(r.reader.currentTemplates()) > 0 {
		tplCache = make(map[string][]byte, 4)
	}
	for i, index := range indices {
		if canStream && index >= 0 && index < len(pages) {
			pageBuf.Reset()
			ok, streamErr := r.streamExtractPageText(ctx, pages[index], &pageBuf, tplCache)
			if streamErr != nil {
				return fmt.Errorf("failed to extract page %d text: %w", index+1, streamErr)
			}
			if ok {
				if pageBuf.Len() > 0 {
					if written {
						if err := bw.WriteByte('\n'); err != nil {
							return err
						}
					}
					if _, err := bw.Write(pageBuf.Bytes()); err != nil {
						return err
					}
					written = true
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := r.exportProgress(i+1, len(indices)); err != nil {
					return err
				}
				continue
			}
		}
		var text *PageText
		var err error
		if r.textContentOnly && r.reader != nil && index >= 0 && index < len(pages) {
			if r.OnPageText == nil {
				page, pageRelease, readErr := r.reader.readPageContentUncachedPooled(ctx, pages[index], true)
				if readErr != nil {
					return fmt.Errorf("failed to extract page %d text: %w", index+1, readErr)
				}
				text, err = r.PageTextContext(ctx, page)
				pageRelease()
			} else {
				page, readErr := r.reader.readPageContentUncached(ctx, pages[index], true)
				if readErr != nil {
					return fmt.Errorf("failed to extract page %d text: %w", index+1, readErr)
				}
				text, err = r.PageTextContext(ctx, page)
			}
		} else {
			text, err = r.PageTextByIndexContext(ctx, index)
		}
		if err != nil {
			return fmt.Errorf("failed to extract page %d text: %w", index+1, err)
		}
		n, err := text.writeTo(bw, written)
		if err != nil {
			return err
		}
		written = written || n > 0
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.exportProgress(i+1, len(indices)); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// renderMultiPageTextParallel 使用Fork子渲染器、零DOM流式纯文本提取与按批步进环形槽并发提取多页文本
// 入参: ctx 取消上下文, pages 页面列表, indices 待导出页码索引, workers 工作Goroutine数, bw 缓冲写入器
// 返回: error 提取、写入或取消错误
func (r *Renderer) renderMultiPageTextParallel(ctx context.Context, pages []Page, indices []int, workers int, bw *bufio.Writer) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if r.renderAnnotations && r.reader != nil && (r.reader.doc != nil || r.reader.ofd != nil) {
		if err := r.reader.ensureAnnotationIndexContext(runCtx); err != nil {
			return err
		}
	}
	clones := make([]*Renderer, 0, workers)
	defer func() {
		for _, clone := range clones {
			if clone != nil && clone.reader != nil {
				_ = clone.reader.Close()
			}
		}
	}()
	for range workers {
		forked, err := r.forkTextReadOnly(runCtx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return r.renderMultiPageTextSerial(ctx, pages, indices, bw)
		}
		forked.textContentOnly = true
		clones = append(clones, forked)
	}
	batchSize := 1
	if len(indices) >= workers*4 {
		batchSize = min(8, max(2, len(indices)/(workers*4)))
	}
	totalBatches := (len(indices) + batchSize - 1) / batchSize
	window := min(totalBatches, workers*2)
	type textBatchJob struct {
		batchPos int
		start    int
		end      int
		buf      bytes.Buffer
		errPage  int
		err      error
	}
	jobs := make(chan *textBatchJob, window)
	slots := make([]chan *textBatchJob, window)
	poolJobs := make([]textBatchJob, window)
	for k := range window {
		slots[k] = make(chan *textBatchJob, 1)
		poolJobs[k].buf.Grow(512)
	}
	canStream := r.OnPageText == nil && !r.printing
	hasTemplates := r.reader != nil && len(r.reader.currentTemplates()) > 0
	var sharedTplCache *sharedStreamTemplateCache
	if canStream && hasTemplates {
		sharedTplCache = &sharedStreamTemplateCache{}
	}
	var wg sync.WaitGroup
	for _, worker := range clones {
		wg.Add(1)
		go func(renderer *Renderer) {
			defer wg.Done()
			var pageBuf bytes.Buffer
			for job := range jobs {
				job.buf.Reset()
				job.err = nil
				job.errPage = 0
				for idxPos := job.start; idxPos < job.end; idxPos++ {
					if err := runCtx.Err(); err != nil {
						job.err = err
						job.errPage = indices[idxPos]
						break
					}
					pageIdx := indices[idxPos]
					if canStream {
						pageBuf.Reset()
						ok, streamErr := renderer.streamExtractPageTextShared(runCtx, pages[pageIdx], &pageBuf, sharedTplCache)
						if streamErr != nil {
							job.err = streamErr
							job.errPage = pageIdx
							break
						}
						if ok {
							if pageBuf.Len() > 0 {
								if job.buf.Len() > 0 {
									job.buf.WriteByte('\n')
								}
								job.buf.Write(pageBuf.Bytes())
							}
							continue
						}
					}
					if renderer.OnPageText == nil {
						page, pageRelease, err := renderer.reader.readPageContentUncachedPooled(runCtx, pages[pageIdx], true)
						if err != nil {
							job.err = err
							job.errPage = pageIdx
							break
						}
						text, err := renderer.PageTextContext(runCtx, page)
						pageRelease()
						if err != nil {
							job.err = err
							job.errPage = pageIdx
							break
						}
						_, err = text.writeTo(&job.buf, job.buf.Len() > 0)
						if err != nil {
							job.err = err
							job.errPage = pageIdx
							break
						}
					} else {
						page, err := renderer.reader.readPageContentUncached(runCtx, pages[pageIdx], true)
						if err != nil {
							job.err = err
							job.errPage = pageIdx
							break
						}
						text, err := renderer.PageTextContext(runCtx, page)
						if err != nil {
							job.err = err
							job.errPage = pageIdx
							break
						}
						_, err = text.writeTo(&job.buf, job.buf.Len() > 0)
						if err != nil {
							job.err = err
							job.errPage = pageIdx
							break
						}
					}
				}
				slots[job.batchPos%window] <- job
			}
		}(worker)
	}
	nextBatch := 0
	for nextBatch < window {
		start := nextBatch * batchSize
		end := min(start+batchSize, len(indices))
		job := &poolJobs[nextBatch]
		job.batchPos = nextBatch
		job.start = start
		job.end = end
		jobs <- job
		nextBatch++
	}
	var closeJobsOnce sync.Once
	closeJobs := func() {
		closeJobsOnce.Do(func() {
			close(jobs)
		})
	}
	var firstErr error
	written := false
	completed := 0
	for bPos := range totalBatches {
		var job *textBatchJob
		select {
		case <-runCtx.Done():
			firstErr = runCtx.Err()
		case job = <-slots[bPos%window]:
			if job.err != nil {
				if ctx.Err() != nil {
					firstErr = ctx.Err()
				} else {
					firstErr = fmt.Errorf("failed to extract page %d text: %w", job.errPage+1, job.err)
				}
			} else {
				if job.buf.Len() > 0 {
					if written {
						if err := bw.WriteByte('\n'); err != nil {
							firstErr = err
						}
					}
					if firstErr == nil {
						if _, err := bw.Write(job.buf.Bytes()); err != nil {
							firstErr = err
						} else {
							written = true
						}
					}
				}
				if firstErr == nil {
					batchCount := job.end - job.start
					if r.OnExportProgress != nil {
						for step := 1; step <= batchCount; step++ {
							completed++
							if err := ctx.Err(); err != nil {
								firstErr = err
								break
							}
							if err := r.exportProgress(completed, len(indices)); err != nil {
								firstErr = err
								break
							}
						}
					} else {
						completed += batchCount
						if err := ctx.Err(); err != nil {
							firstErr = err
						}
					}
				}
			}
		}
		if firstErr != nil {
			cancel()
			closeJobs()
			break
		}
		if nextBatch < totalBatches {
			if job.buf.Cap() > 256<<10 {
				job.buf = bytes.Buffer{}
			} else {
				job.buf.Reset()
			}
			start := nextBatch * batchSize
			end := min(start+batchSize, len(indices))
			job.batchPos = nextBatch
			job.start = start
			job.end = end
			jobs <- job
			nextBatch++
		}
	}
	cancel()
	closeJobs()
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

// RenderToImage 渲染为光栅图
// 入参: page 页面内容
// 返回: image.Image 图像对象, error 错误信息
func (r *Renderer) RenderToImage(page *PageContent) (image.Image, error) {
	return r.RenderToImageContext(context.Background(), page)
}

// RenderPageToImageContext 按零起始页索引以零拷贝只读路径渲染单页为光栅图，避免可编辑页面深拷贝
// 入参: ctx 取消上下文，nil使用后台上下文, pageIndex 零起始页面索引
// 返回: image.Image 图像对象, error 索引、渲染或取消错误
func (r *Renderer) RenderPageToImageContext(ctx context.Context, pageIndex int) (image.Image, error) {
	res, err := r.RenderPageToImageWithInfoContext(ctx, pageIndex)
	return res.Image, err
}

// RenderPageToImageWithInfoContext 按零起始页索引渲染单页为光栅图并返回全画布不透明标志
// 自定义光栅后端场景下Opaque保守为false
// 入参: ctx 取消上下文，nil使用后台上下文, pageIndex 零起始页面索引
// 返回: RenderedImage 图像结果及不透明标志, error 索引、渲染或取消错误
func (r *Renderer) RenderPageToImageWithInfoContext(ctx context.Context, pageIndex int) (RenderedImage, error) {
	if r == nil || r.reader == nil {
		return RenderedImage{}, fmt.Errorf("renderer is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return RenderedImage{}, err
	}
	var page *PageContent
	var err error
	if r.OnPageText != nil {
		page, err = r.reader.PageContentByIndexContext(ctx, pageIndex)
	} else {
		page, err = r.reader.readPageContentByIndexReadOnly(ctx, pageIndex, false)
	}
	if err != nil {
		return RenderedImage{}, err
	}
	return r.RenderToImageWithInfoContext(ctx, page)
}

// RenderPageToImagePooledContext 按零起始页索引借用共享画布池渲染单页并返回图像、全画布不透明标志及归还回调
// 自定义光栅后端场景下Opaque保守为false，调用归还回调后不可再读写图像像素，出错时归还回调恒为nil
// 入参: ctx 取消上下文，nil使用后台上下文, pageIndex 零起始页面索引
// 返回: RenderedImage 临时画布图像及不透明标志, func() 归还回调, error 索引、渲染或取消错误
func (r *Renderer) RenderPageToImagePooledContext(ctx context.Context, pageIndex int) (RenderedImage, func(), error) {
	if r == nil || r.reader == nil {
		return RenderedImage{}, nil, fmt.Errorf("renderer is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return RenderedImage{}, nil, err
	}
	var page *PageContent
	var err error
	if r.OnPageText != nil {
		page, err = r.reader.PageContentByIndexContext(ctx, pageIndex)
	} else {
		page, err = r.reader.readPageContentByIndexReadOnly(ctx, pageIndex, false)
	}
	if err != nil {
		return RenderedImage{}, nil, err
	}
	return r.renderToImagePooled(ctx, page)
}

// RenderToImageContext 按取消上下文渲染为光栅图
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容
// 返回: image.Image 图像对象, error 渲染或取消错误
func (r *Renderer) RenderToImageContext(ctx context.Context, page *PageContent) (image.Image, error) {
	res, err := r.RenderToImageWithInfoContext(ctx, page)
	return res.Image, err
}

// RenderToImageWithInfoContext 按取消上下文渲染单页为独立光栅图并返回全画布不透明标志
// 自定义光栅后端场景下Opaque保守为false
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容
// 返回: RenderedImage 图像结果及不透明标志, error 渲染或取消错误
func (r *Renderer) RenderToImageWithInfoContext(ctx context.Context, page *PageContent) (RenderedImage, error) {
	if r == nil {
		return RenderedImage{}, fmt.Errorf("renderer is nil")
	}
	if page == nil {
		return RenderedImage{}, fmt.Errorf("page is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return RenderedImage{}, err
	}
	if err := r.compatibility.Validate(); err != nil {
		return RenderedImage{}, err
	}
	if r.backends.Raster == nil {
		return RenderedImage{}, fmt.Errorf("raster scene: %w", ErrBackendUnavailable)
	}
	if b, ok := defaultRasterBackend(r.backends.Raster); ok {
		compiled, err := r.compilePageGfxScene(ctx, page, b, r.gfxSurfaceCache(), true)
		if err != nil {
			return RenderedImage{}, err
		}
		img, opaque, err := b.renderCompiledImage(ctx, r.runtime(), compiled)
		if cancelErr := ctx.Err(); cancelErr != nil {
			return RenderedImage{}, cancelErr
		}
		if err != nil {
			return RenderedImage{}, err
		}
		return RenderedImage{Image: img, Opaque: opaque}, nil
	}
	_, hasReuse := r.backends.Raster.(RasterSceneReuseBackend)
	_, hasScene := r.backends.Raster.(RasterSceneBackend)
	if !hasReuse && !hasScene {
		compiled, err := r.CompilePageContext(ctx, page)
		if err != nil {
			return RenderedImage{}, err
		}
		if _, _, err := compiled.PixelSize(); err != nil {
			return RenderedImage{}, err
		}
		img, err := r.backends.Raster.Render(ctx, compiled)
		if cancelErr := ctx.Err(); cancelErr != nil {
			return RenderedImage{}, cancelErr
		}
		if err != nil {
			return RenderedImage{}, err
		}
		return RenderedImage{Image: img}, nil
	}
	scene, err := r.PreparePageContext(ctx, page)
	if err != nil {
		return RenderedImage{}, err
	}
	var img image.Image
	if cs, ok := scene.(rasterContextScene); ok {
		img, err = cs.renderContext(ctx)
	} else {
		img, err = scene.Render()
	}
	if cancelErr := ctx.Err(); cancelErr != nil {
		return RenderedImage{}, cancelErr
	}
	if err != nil {
		return RenderedImage{}, err
	}
	return RenderedImage{Image: img}, nil
}

// RenderToImagePooledContext 借用共享画布池渲染单页并返回图像、全画布不透明标志及归还回调
// 自定义光栅后端场景下Opaque保守为false，调用归还回调后不可再读写图像像素，出错时归还回调恒为nil
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容
// 返回: RenderedImage 临时画布图像及不透明标志, func() 归还回调, error 渲染或取消错误
func (r *Renderer) RenderToImagePooledContext(ctx context.Context, page *PageContent) (RenderedImage, func(), error) {
	return r.renderToImagePooled(ctx, page)
}

// renderToImagePooled 内部渲染单页为光栅图并在支持时借用共享Surface池（超大画布直交GC），即时释放中间页面与大Surface并返回不透明标记
// 入参: ctx 取消上下文, page 页面内容
// 返回: RenderedImage 图像结果及不透明标志, func() 归还回调, error 渲染或取消错误
func (r *Renderer) renderToImagePooled(ctx context.Context, page *PageContent) (RenderedImage, func(), error) {
	if r == nil {
		return RenderedImage{}, nil, fmt.Errorf("renderer is nil")
	}
	if page == nil {
		return RenderedImage{}, nil, fmt.Errorf("page is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return RenderedImage{}, nil, err
	}
	if err := r.compatibility.Validate(); err != nil {
		return RenderedImage{}, nil, err
	}
	if r.backends.Raster == nil {
		return RenderedImage{}, nil, fmt.Errorf("raster scene: %w", ErrBackendUnavailable)
	}
	if b, ok := defaultRasterBackend(r.backends.Raster); ok {
		compiled, err := r.compilePageGfxScene(ctx, page, b, r.gfxSurfaceCache(), true)
		if err != nil {
			return RenderedImage{}, nil, err
		}
		img, opaque, release, err := b.renderCompiledPooled(ctx, r.runtime(), compiled)
		if cancelErr := ctx.Err(); cancelErr != nil {
			if release != nil {
				release()
			}
			return RenderedImage{}, nil, cancelErr
		}
		if err != nil {
			if release != nil {
				release()
			}
			return RenderedImage{}, nil, err
		}
		return RenderedImage{Image: img, Opaque: opaque}, release, nil
	}
	_, hasReuse := r.backends.Raster.(RasterSceneReuseBackend)
	_, hasScene := r.backends.Raster.(RasterSceneBackend)
	if !hasReuse && !hasScene {
		res, err := r.RenderToImageWithInfoContext(ctx, page)
		if err != nil {
			return RenderedImage{}, nil, err
		}
		return res, func() {}, nil
	}
	scene, err := r.PreparePageContext(ctx, page)
	if err != nil {
		return RenderedImage{}, nil, err
	}
	if ps, ok := scene.(rasterPooledScene); ok {
		img, opaque, release, err := ps.renderPooledContext(ctx)
		if cancelErr := ctx.Err(); cancelErr != nil {
			if release != nil {
				release()
			}
			return RenderedImage{}, nil, cancelErr
		}
		if err != nil {
			if release != nil {
				release()
			}
			return RenderedImage{}, nil, err
		}
		return RenderedImage{Image: img, Opaque: opaque}, release, nil
	}
	var img image.Image
	if cs, ok := scene.(rasterContextScene); ok {
		img, err = cs.renderContext(ctx)
	} else {
		img, err = scene.Render()
	}
	if cancelErr := ctx.Err(); cancelErr != nil {
		return RenderedImage{}, nil, cancelErr
	}
	if err != nil {
		return RenderedImage{}, nil, err
	}
	return RenderedImage{Image: img}, func() {}, nil
}

// RenderToPNG 渲染为PNG，像素尺寸由DPI决定
// 入参: page 页面内容, writer 输出流
// 返回: error 渲染、写入或取消错误
func (r *Renderer) RenderToPNG(page *PageContent, writer io.Writer) error {
	return r.RenderToPNGContext(context.Background(), page, writer)
}

// RenderToPNGContext 按取消上下文渲染为PNG，像素尺寸由DPI决定
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容, writer 输出流
// 返回: error 渲染、写入或取消错误
func (r *Renderer) RenderToPNGContext(ctx context.Context, page *PageContent, writer io.Writer) error {
	if r == nil {
		return fmt.Errorf("renderer is nil")
	}
	if writer == nil {
		return fmt.Errorf("missing output writer")
	}
	if page == nil {
		return fmt.Errorf("page is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.compression.Validate(); err != nil {
		return err
	}
	if err := r.compatibility.Validate(); err != nil {
		return err
	}
	outWriter, closeWriter := acquireBufferedWriter(writer)
	var written int64
	cw := convertWriter{ctx: ctx, writer: outWriter, count: &written}
	if r.compression.Mode == CompressionUnchanged {
		if b, ok := defaultRasterBackend(r.backends.Raster); ok {
			rt := r.runtime()
			if rt != nil {
				defer rt.beginRender()()
			}
			compiled, err := r.compilePageGfxScene(ctx, page, b, r.gfxSurfaceCache(), true)
			if err != nil {
				if closeWriter != nil {
					_ = closeWriter(false)
				}
				return err
			}
			defer compiled.release()
			if err := ctx.Err(); err != nil {
				if closeWriter != nil {
					_ = closeWriter(false)
				}
				return err
			}
			pngEnc := r.sharedPNGEncoder()
			bg := compiled.background
			if bg == nil {
				bg = &gfxgo.Transparent
			}
			tileWorkers := renderTileWorkers(ctx)
			if tileWorkers <= 0 && rt != nil {
				tileWorkers = rt.renderWorkers(0)
			}
			pngWorkers := resolveEncodeWorkers(rt, renderPNGWorkers(ctx))
			renderOpts := gfxgo.RenderOptions{
				ColorSpace: b.ColorSpace.gfxSpace(),
				Background: bg,
				Workers:    tileWorkers,
				GlyphCache: gfxgo.DefaultGlyphCache(),
			}
			pngOpts := gfxgo.PNGEncodeOptions{
				CompressionLevel: gfxPNGCompressionLevel(pngCompressionLevel(ctx)),
				Workers:          pngWorkers,
				TextChunks:       ofdPNGTextChunks,
				Encoder:          pngEnc,
				KnownOpaque:      compiled.background != nil && compiled.background.A >= 1,
			}
			err = gfxgo.RenderPNGContext(ctx, cw, compiled.scene, compiled.w, compiled.h, renderOpts, pngOpts)
			if closeWriter != nil {
				if ferr := closeWriter(err == nil && ctx.Err() == nil); err == nil {
					err = ferr
				}
			}
			if cancelErr := ctx.Err(); cancelErr != nil {
				return cancelErr
			}
			return err
		}
	}
	rendered, release, err := r.renderToImagePooled(ctx, page)
	if err != nil {
		if closeWriter != nil {
			_ = closeWriter(false)
		}
		return err
	}
	defer release()
	img, knownOpaque := rendered.Image, rendered.Opaque
	if err := ctx.Err(); err != nil {
		if closeWriter != nil {
			_ = closeWriter(false)
		}
		return err
	}
	pngEnc := r.sharedPNGEncoder()
	rt := r.runtime()
	if rt != nil {
		defer rt.beginRender()()
	}
	pngLevel := pngCompressionLevel(ctx)
	if r.compression.Mode == CompressionLossless {
		pngLevel = 9
	}
	pngWorkers := resolveEncodeWorkers(rt, renderPNGWorkers(ctx))
	pngOpts := gfxgo.PNGEncodeOptions{
		CompressionLevel: gfxPNGCompressionLevel(pngLevel),
		Workers:          pngWorkers,
		TextChunks:       ofdPNGTextChunks,
		Encoder:          pngEnc,
		KnownOpaque:      knownOpaque,
	}
	if r.compression.Mode == CompressionUnchanged {
		err = gfxgo.EncodePNGContext(ctx, cw, img, pngOpts)
	} else {
		var optimized []byte
		optimized, err = pdfgo.OptimizeImageFromPixels(ctx, img, r.compression.pdfOptions())
		if errors.Is(err, io.ErrShortBuffer) {
			err = gfxgo.EncodePNGContext(ctx, cw, img, pngOpts)
		} else if err == nil {
			_, err = io.Copy(&imageMetadataWriter{writer: cw, skip: 33, data: ofdPNGSoftwareTextChunk}, bytes.NewReader(optimized))
		}
	}
	if closeWriter != nil {
		if ferr := closeWriter(err == nil && ctx.Err() == nil); err == nil {
			err = ferr
		}
	}
	return err
}

// RenderToJPEG 渲染为白底JPEG，像素尺寸由DPI决定
// 入参: page 页面内容, writer 输出流, options 编码选项，nil使用标准库默认值
// 返回: error 渲染、写入或取消错误
func (r *Renderer) RenderToJPEG(page *PageContent, writer io.Writer, options *jpeg.Options) error {
	return r.RenderToJPEGContext(context.Background(), page, writer, options)
}

// RenderToJPEGContext 按取消上下文渲染为白底JPEG，像素尺寸由DPI决定
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容, writer 输出流, options 编码选项，nil使用标准库默认值
// 返回: error 渲染、写入或取消错误
func (r *Renderer) RenderToJPEGContext(ctx context.Context, page *PageContent, writer io.Writer, options *jpeg.Options) error {
	if r == nil {
		return fmt.Errorf("renderer is nil")
	}
	if writer == nil {
		return fmt.Errorf("missing output writer")
	}
	if page == nil {
		return fmt.Errorf("page is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.compression.Validate(); err != nil {
		return err
	}
	if err := r.compatibility.Validate(); err != nil {
		return err
	}
	quality := jpeg.DefaultQuality
	if options != nil && options.Quality > 0 {
		quality = min(100, options.Quality)
	}
	if r.compression.Mode == CompressionLossy {
		quality = min(quality, r.compression.ImageQuality())
	}
	outWriter, closeWriter := acquireBufferedWriter(writer)
	var written int64
	cw := convertWriter{ctx: ctx, writer: outWriter, count: &written}
	if b, ok := defaultRasterBackend(r.backends.Raster); ok {
		rt := r.runtime()
		if rt != nil {
			defer rt.beginRender()()
		}
		compiled, err := r.compilePageGfxScene(ctx, page, b, r.gfxSurfaceCache(), true)
		if err != nil {
			if closeWriter != nil {
				_ = closeWriter(false)
			}
			return err
		}
		defer compiled.release()
		if err := ctx.Err(); err != nil {
			if closeWriter != nil {
				_ = closeWriter(false)
			}
			return err
		}
		space := b.ColorSpace.gfxSpace()
		bg := compiled.background
		var jpegBg *gfxgo.Color
		if bg == nil {
			white := gfxgo.White
			if space.IsSRGB() {
				bg = &white
			} else {
				bg = &gfxgo.Transparent
				jpegBg = &white
			}
		}
		tileWorkers := renderTileWorkers(ctx)
		if tileWorkers <= 0 && rt != nil {
			tileWorkers = rt.renderWorkers(0)
		}
		jpegWorkers := resolveEncodeWorkers(rt, renderJPEGWorkers(ctx))
		renderOpts := gfxgo.RenderOptions{
			ColorSpace: space,
			Background: bg,
			Workers:    tileWorkers,
			GlyphCache: gfxgo.DefaultGlyphCache(),
		}
		jpegOpts := gfxgo.JPEGEncodeOptions{
			Quality:        quality,
			Workers:        jpegWorkers,
			OptimizeCoding: r.compression.Mode != CompressionUnchanged,
			ExtraSegments:  ofdJPEGExtraSegments,
			Background:     jpegBg,
		}
		err = gfxgo.RenderJPEGContext(ctx, cw, compiled.scene, compiled.w, compiled.h, renderOpts, jpegOpts)
		if closeWriter != nil {
			if ferr := closeWriter(err == nil && ctx.Err() == nil); err == nil {
				err = ferr
			}
		}
		if cancelErr := ctx.Err(); cancelErr != nil {
			return cancelErr
		}
		return err
	}
	rendered, release, err := r.renderToImagePooled(ctx, page)
	if err != nil {
		if closeWriter != nil {
			_ = closeWriter(false)
		}
		return err
	}
	defer release()
	img, knownOpaque := rendered.Image, rendered.Opaque
	if err := ctx.Err(); err != nil {
		if closeWriter != nil {
			_ = closeWriter(false)
		}
		return err
	}
	src := img
	if !knownOpaque {
		src = fillWhiteBackground(img)
	}
	rt := r.runtime()
	if rt != nil {
		defer rt.beginRender()()
	}
	jpegWorkers := resolveEncodeWorkers(rt, renderJPEGWorkers(ctx))
	err = gfxgo.EncodeJPEGContext(ctx, cw, src, gfxgo.JPEGEncodeOptions{
		Quality:        quality,
		Workers:        jpegWorkers,
		OptimizeCoding: r.compression.Mode != CompressionUnchanged,
		ExtraSegments:  ofdJPEGExtraSegments,
	})
	if closeWriter != nil {
		if ferr := closeWriter(err == nil && ctx.Err() == nil); err == nil {
			err = ferr
		}
	}
	return err
}

// RenderToSVG 渲染为SVG
// 入参: page 页面内容, writer 输出流
// 返回: error 错误信息
func (r *Renderer) RenderToSVG(page *PageContent, writer io.Writer) error {
	return r.RenderToSVGContext(context.Background(), page, writer)
}

// RenderToSVGContext 按取消上下文渲染为SVG
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容, writer 输出流
// 返回: error 渲染、写入或取消错误
func (r *Renderer) RenderToSVGContext(ctx context.Context, page *PageContent, writer io.Writer) error {
	_, err := r.renderSVGContext(ctx, page, writer, SVGEmbedded)
	return err
}

// RenderToPDF 渲染为PDF
// 入参: page 页面内容, writer 输出流
// 返回: error 错误信息
func (r *Renderer) RenderToPDF(page *PageContent, writer io.Writer) error {
	return r.RenderToPDFContext(context.Background(), page, writer)
}

// RenderToPDFContext 按取消上下文渲染为PDF
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容, writer 输出流
// 返回: error 渲染、写入或取消错误
func (r *Renderer) RenderToPDFContext(ctx context.Context, page *PageContent, writer io.Writer) error {
	if r == nil {
		return fmt.Errorf("renderer is nil")
	}
	if writer == nil {
		return fmt.Errorf("missing output writer")
	}
	if page == nil {
		return fmt.Errorf("page is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	box, err := r.PageBoxContext(ctx, page)
	if err != nil {
		return err
	}
	pages := []RenderDocumentPage{{Content: page, Box: box}}
	return r.renderPDFPagesContext(ctx, pages, writer, nil)
}

// RenderToMultiPagePDF 将文档页面导出为多页PDF，仅预读页面区域和资源索引
// 入参: writer 输出流, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 错误信息
func (r *Renderer) RenderToMultiPagePDF(writer io.Writer, indices ...int) error {
	return r.RenderToMultiPagePDFContext(context.Background(), writer, indices...)
}

// RenderToMultiPagePDFContext 按取消上下文将文档页面导出为多页PDF
// 入参: ctx 取消上下文，nil使用后台上下文, writer 输出流, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 导出或取消错误
func (r *Renderer) RenderToMultiPagePDFContext(ctx context.Context, writer io.Writer, indices ...int) error {
	if r == nil {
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
	if r.contentMode == ContentModeVector && isDefaultPDFBackend(r.backends.PDF) {
		pages, err := r.collectPDFExportPages(ctx, indices)
		if err != nil {
			return err
		}
		return r.renderPDFPagesContext(ctx, pages, writer, r.OnExportProgress)
	}
	pages, err := r.collectExportPages(ctx, indices)
	if err != nil {
		return err
	}
	return r.renderPDFPagesContext(ctx, pages, writer, r.OnExportProgress)
}

// RenderPagesToPDF 按指定顺序导出已解析的页面，复用调用方的页面缓存
// 入参: contents 页面内容列表, writer 输出流
// 返回: error 错误信息
func (r *Renderer) RenderPagesToPDF(contents []*PageContent, writer io.Writer) error {
	return r.RenderPagesToPDFContext(context.Background(), contents, writer)
}

// RenderPagesToPDFContext 按取消上下文导出已解析的页面列表
// 入参: ctx 取消上下文，nil使用后台上下文, contents 页面内容列表, writer 输出流
// 返回: error 导出或取消错误
func (r *Renderer) RenderPagesToPDFContext(ctx context.Context, contents []*PageContent, writer io.Writer) error {
	if r == nil {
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
	if len(contents) == 0 {
		return fmt.Errorf("no pages found")
	}
	if err := r.exportProgress(0, len(contents)); err != nil {
		return err
	}
	pages := make([]RenderDocumentPage, len(contents))
	for i, page := range contents {
		if err := ctx.Err(); err != nil {
			return err
		}
		box, err := r.PageBoxContext(ctx, page)
		if err != nil {
			return fmt.Errorf("failed to read page %d area: %w", i+1, err)
		}
		pages[i] = RenderDocumentPage{Content: page, Box: box}
	}
	return r.renderPDFPagesContext(ctx, pages, writer, r.OnExportProgress)
}

// renderPagesParallel 使用有界多核Renderer.Fork流水线并行渲染页面并按页序交由回调消费
// 入参: ctx 取消上下文, indices 零基页索引, format 输出格式, textOnly 是否仅读文本图元, raster 是否参与图像内存调度, workers 总可用并发核数, onPage 按页序结果回调
// 返回: error 渲染、消费或取消错误
func (r *Renderer) renderPagesParallel(ctx context.Context, indices []int, format string, textOnly, raster bool, workers int, onPage func(i, index int, data []byte) error) error {
	return r.renderPagesParallelCore(ctx, indices, format, textOnly, raster, workers, -1, func(i int, task *convertPageTask) error {
		return onPage(i, task.index, task.buf.Bytes())
	})
}

// renderPagesParallelCore 使用定长环形槽流水线并行渲染页面，支持在工作Goroutine内并行完成CRC32与Deflate预压缩
// 入参: ctx 取消上下文, indices 零基页索引, format 输出格式, textOnly 是否仅读文本图元, raster 是否参与图像内存调度, workers 总可用并发核数, precompressLevel 预压缩等级(-1关闭, 0..9启用), onTask 按页序任务结果回调
// 返回: error 渲染、消费或取消错误
func (r *Renderer) renderPagesParallelCore(ctx context.Context, indices []int, format string, textOnly, raster bool, workers, precompressLevel int, onTask func(i int, task *convertPageTask) error) error {
	doc, err := r.reader.docStructureContext(ctx)
	if err != nil {
		return err
	}
	pool, _ := ctx.Value(conversionPoolKey{}).(*ConversionPool)
	if pool == nil {
		if rt := r.runtime(); rt != nil && rt.options.Parallelism > 0 && rt.options.Parallelism < workers {
			workers = rt.options.Parallelism
		}
	}
	pageWorkers := min(len(indices), max(1, workers))
	innerWorkers := 1
	trimmedFormat := strings.TrimSpace(format)
	streamingPNG := raster && strings.EqualFold(trimmedFormat, "png") && r.compression.Mode == CompressionUnchanged && rendererUsesDefaultBackends(r.backends)
	if raster {
		pageWorkers, innerWorkers = planRasterParallelWorkersMode(ctx, r, doc, indices, workers, pool, streamingPNG)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if r.renderAnnotations && r.reader != nil && (r.reader.doc != nil || r.reader.ofd != nil) {
		if err := r.reader.ensureAnnotationIndexContext(runCtx); err != nil {
			return err
		}
	}
	if doc.Signatures != "" && r.reader != nil {
		if err := r.reader.ensureSignatureIndexContext(runCtx); err != nil {
			return err
		}
	}
	type pageWorker struct {
		renderer *Renderer
		render   func(context.Context, *PageContent, io.Writer) error
	}
	poolWorkers := make([]pageWorker, 0, pageWorkers)
	defer func() {
		for _, w := range poolWorkers {
			_ = w.renderer.Close()
		}
	}()
	for range pageWorkers {
		clone, err := r.Fork(runCtx)
		if err != nil {
			return err
		}
		_, fn, err := clone.outputRenderer(format)
		if err != nil {
			_ = clone.Close()
			return err
		}
		poolWorkers = append(poolWorkers, pageWorker{renderer: clone, render: fn})
	}
	window := min(len(indices), pageWorkers*2)
	jobs := make(chan *convertPageTask, window)
	slots := make([]chan *convertPageTask, window)
	tasks := make([]convertPageTask, window)
	initialHint := 0
	if raster {
		initialHint = 256 << 10
	} else if strings.EqualFold(trimmedFormat, "svg") {
		initialHint = 64 << 10
	}
	for k := range window {
		slots[k] = make(chan *convertPageTask, 1)
		if initialHint > 0 {
			tasks[k].buf.Grow(initialHint)
		}
	}
	tileWorkers := innerWorkers
	encodeWorkers := innerWorkers
	if pageWorkers >= 2 && workers > pageWorkers {
		encodeWorkers = max(1, workers/pageWorkers)
	}
	pngWorkers := encodeWorkers
	jpegWorkers := encodeWorkers
	renderCtx := withRenderWorkerQuota(runCtx, renderWorkerQuota{
		tileWorkers: tileWorkers,
		pngWorkers:  pngWorkers,
		jpegWorkers: jpegWorkers,
	})
	if raster {
		renderCtx = withBatchRasterExport(renderCtx)
	} else if strings.EqualFold(trimmedFormat, "svg") || strings.EqualFold(trimmedFormat, "html") {
		renderCtx = withBatchVectorExport(renderCtx)
	}
	var avgPageBytes atomic.Int64
	streamTXT := textOnly && strings.EqualFold(trimmedFormat, "txt") && r.OnPageText == nil && !r.printing && rendererUsesDefaultBackends(r.backends)
	var sharedTplCache *sharedStreamTemplateCache
	if streamTXT && r.reader != nil && len(r.reader.currentTemplates()) > 0 {
		sharedTplCache = &sharedStreamTemplateCache{}
	}
	var wg sync.WaitGroup
	for _, worker := range poolWorkers {
		wg.Add(1)
		go func(w pageWorker) {
			defer wg.Done()
			var fw *gfxgo.FlateWriter
			defer func() {
				if fw != nil {
					gfxgo.ReleaseFlateWriter(fw)
				}
			}()
			for task := range jobs {
				if err := runCtx.Err(); err != nil {
					task.err = err
					slots[task.pos%window] <- task
					continue
				}
				var renderErr error
				streamed := false
				if streamTXT {
					ok, sErr := w.renderer.streamExtractPageTextShared(runCtx, doc.Pages.Page[task.index], &task.buf, sharedTplCache)
					if sErr != nil {
						task.err = fmt.Errorf("failed to export page %d: %w", task.index+1, sErr)
						slots[task.pos%window] <- task
						continue
					}
					streamed = ok
				}
				var estimated int64
				acquired := false
				if !streamed {
					var page *PageContent
					var pageRelease func()
					var readErr error
					if w.renderer.OnPageText == nil {
						page, pageRelease, readErr = w.renderer.reader.readPageContentUncachedPooled(runCtx, doc.Pages.Page[task.index], textOnly)
					} else {
						page, readErr = w.renderer.reader.readPageContentUncached(runCtx, doc.Pages.Page[task.index], textOnly)
						pageRelease = nopZipRelease
					}
					if readErr != nil {
						task.err = fmt.Errorf("failed to read page %d: %w", task.index+1, readErr)
						slots[task.pos%window] <- task
						continue
					}
					if pool != nil && raster {
						estimated = estimateRasterPageBytes(w.renderer, page)
						if streamingPNG {
							estimated = max(estimated/4+int64(6<<20), int64(10<<20))
						}
						if err := pool.acquire(runCtx, true, estimated); err != nil {
							pageRelease()
							task.err = err
							slots[task.pos%window] <- task
							continue
						}
						acquired = true
					}
					renderErr = w.render(renderCtx, page, &task.buf)
					pageRelease()
				}
				if renderErr != nil {
					task.err = fmt.Errorf("failed to export page %d: %w", task.index+1, renderErr)
				} else if precompressLevel >= 0 {
					if fw == nil {
						fw = gfxgo.AcquireFlateWriter(io.Discard, precompressLevel)
					}
					raw := task.buf.Bytes()
					task.rawSize = uint64(len(raw))
					task.crc = crc32.ChecksumIEEE(raw)
					task.compBuf.Reset()
					fw.Reset(&task.compBuf)
					if _, werr := fw.Write(raw); werr != nil {
						task.err = werr
					} else if cerr := fw.Close(); cerr != nil {
						task.err = cerr
					}
					if task.buf.Cap() > convertPageTaskBufLimit {
						task.buf = bytes.Buffer{}
					} else {
						task.buf.Reset()
					}
				}
				if acquired {
					pool.release(true, estimated)
				}
				slots[task.pos%window] <- task
			}
		}(worker)
	}
	nextSend := 0
	for nextSend < window {
		task := &tasks[nextSend]
		task.pos = nextSend
		task.index = indices[nextSend]
		task.err = nil
		jobs <- task
		nextSend++
	}
	var closeJobsOnce sync.Once
	closeJobs := func() {
		closeJobsOnce.Do(func() {
			close(jobs)
		})
	}
	var firstErr error
	for i := range indices {
		var task *convertPageTask
		select {
		case <-ctx.Done():
			firstErr = ctx.Err()
		case task = <-slots[i%window]:
			if task.err != nil {
				firstErr = task.err
			} else {
				n := int64(task.buf.Len())
				if n == 0 && task.rawSize > 0 {
					n = int64(task.rawSize)
				}
				if n > 0 {
					old := avgPageBytes.Load()
					if old == 0 {
						avgPageBytes.Store(n)
					} else {
						avgPageBytes.Store((old*3 + n) / 4)
					}
				}
				if err := onTask(i, task); err != nil {
					firstErr = err
				}
			}
		}
		if firstErr != nil {
			cancel()
			closeJobs()
			break
		}
		if nextSend < len(indices) {
			task.pos = nextSend
			task.index = indices[nextSend]
			task.err = nil
			task.rawSize = 0
			task.crc = 0
			if task.buf.Cap() > convertPageTaskBufLimit {
				task.buf = bytes.Buffer{}
			} else {
				task.buf.Reset()
			}
			if task.compBuf.Cap() > convertPageTaskBufLimit {
				task.compBuf = bytes.Buffer{}
			} else {
				task.compBuf.Reset()
			}
			avg := avgPageBytes.Load()
			if hint := int(min(avg+avg/8, int64(convertPageTaskBufLimit))); hint > task.buf.Cap() {
				task.buf.Grow(hint)
			}
			jobs <- task
			nextSend++
		} else {
			task.buf = bytes.Buffer{}
			task.compBuf = bytes.Buffer{}
		}
	}
	cancel()
	closeJobs()
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

// outputRenderer 获取格式扩展名和渲染方法
// 入参: format 输出格式
// 返回: string 扩展名, func 渲染方法, error 错误信息
func (r *Renderer) outputRenderer(format string) (string, func(context.Context, *PageContent, io.Writer) error, error) {
	switch normalizeOutputFormatAlias(format) {
	case FormatSVG:
		return FormatSVG, r.RenderToSVGContext, nil
	case FormatPDF:
		return FormatPDF, r.RenderToPDFContext, nil
	case FormatTXT:
		return FormatTXT, r.RenderToTextContext, nil
	case FormatPNG:
		return FormatPNG, r.RenderToPNGContext, nil
	case FormatJPG:
		return FormatJPG, func(ctx context.Context, page *PageContent, writer io.Writer) error {
			return r.RenderToJPEGContext(ctx, page, writer, &jpeg.Options{Quality: 95})
		}, nil
	case FormatXPS:
		return FormatXPS, r.RenderToXPSContext, nil
	case FormatOXPS:
		return FormatOXPS, r.RenderToOpenXPSContext, nil
	case FormatHTML:
		return FormatHTML, r.RenderToHTMLContext, nil
	default:
		return "", nil, fmt.Errorf("unsupported output format %s", format)
	}
}

// exportProgress 回报导出进度并传递调用方的停止原因
// 入参: completed 已处理页数, total 总页数
// 返回: error 停止原因
func (r *Renderer) exportProgress(completed, total int) error {
	if r.OnExportProgress != nil {
		return r.OnExportProgress(completed, total)
	}
	return nil
}

// renderPDFPagesContext 按取消上下文将已解析页面交给指定PDF后端
// 入参: ctx 取消上下文, pages 页面列表, writer 输出流, progress 页面处理进度
// 返回: error 错误信息
func (r *Renderer) renderPDFPagesContext(ctx context.Context, pages []RenderDocumentPage, writer io.Writer, progress func(int, int) error) error {
	if r == nil {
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
	if err := r.compression.Validate(); err != nil {
		return err
	}
	if err := r.compatibility.Validate(); err != nil {
		return err
	}
	if r.backends.PDF == nil {
		return fmt.Errorf("pdf: %w", ErrBackendUnavailable)
	}
	defer func() {
		if r.reader != nil {
			r.reader.exportTemplates = nil
		}
	}()
	if r.contentMode != ContentModeVector {
		return r.renderRasterDocumentPagesContext(ctx, FormatPDF, pages, writer, progress)
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() {
		r.pageContext = prevCtx
	}()
	if err := r.backends.PDF.RenderPDF(ctx, r, pages, writer, progress); err != nil {
		return err
	}
	return ctx.Err()
}

// RenderToXPS 渲染单页为XPS 1.0文档
// 入参: page 页面内容, writer 输出流
// 返回: error 错误信息
func (r *Renderer) RenderToXPS(page *PageContent, writer io.Writer) error {
	return r.RenderToXPSContext(context.Background(), page, writer)
}

// RenderToXPSContext 按取消上下文渲染单页为XPS 1.0文档
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容, writer 输出流
// 返回: error 渲染、写入或取消错误
func (r *Renderer) RenderToXPSContext(ctx context.Context, page *PageContent, writer io.Writer) error {
	return r.renderSingleXPSContext(ctx, "xps", page, writer)
}

// RenderToOpenXPS 渲染单页为OpenXPS文档
// 入参: page 页面内容, writer 输出流
// 返回: error 错误信息
func (r *Renderer) RenderToOpenXPS(page *PageContent, writer io.Writer) error {
	return r.RenderToOpenXPSContext(context.Background(), page, writer)
}

// RenderToOpenXPSContext 按取消上下文渲染单页为OpenXPS文档
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容, writer 输出流
// 返回: error 渲染、写入或取消错误
func (r *Renderer) RenderToOpenXPSContext(ctx context.Context, page *PageContent, writer io.Writer) error {
	return r.renderSingleXPSContext(ctx, "oxps", page, writer)
}

// renderSingleXPSContext 渲染单页为指定方言的XPS或OpenXPS文档
// 入参: ctx 取消上下文, format 格式标识, page 页面内容, writer 输出流
// 返回: error 导出或取消错误
func (r *Renderer) renderSingleXPSContext(ctx context.Context, format string, page *PageContent, writer io.Writer) error {
	if r == nil {
		return fmt.Errorf("renderer is nil")
	}
	if writer == nil {
		return fmt.Errorf("missing output writer")
	}
	if page == nil {
		return fmt.Errorf("page is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	box, err := r.PageBoxContext(ctx, page)
	if err != nil {
		return err
	}
	pages := []RenderDocumentPage{{Content: page, Box: box}}
	return r.renderXPSPagesContext(ctx, format, pages, writer, nil)
}

// RenderToMultiPageXPS 将文档页面导出为多页XPS 1.0文档
// 入参: writer 输出流, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 错误信息
func (r *Renderer) RenderToMultiPageXPS(writer io.Writer, indices ...int) error {
	return r.RenderToMultiPageXPSContext(context.Background(), writer, indices...)
}

// RenderToMultiPageXPSContext 按取消上下文将文档页面导出为多页XPS 1.0文档
// 入参: ctx 取消上下文，nil使用后台上下文, writer 输出流, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 导出或取消错误
func (r *Renderer) RenderToMultiPageXPSContext(ctx context.Context, writer io.Writer, indices ...int) error {
	return r.renderMultiPageXPSContext(ctx, "xps", writer, indices...)
}

// RenderToMultiPageOpenXPS 将文档页面导出为多页OpenXPS文档
// 入参: writer 输出流, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 错误信息
func (r *Renderer) RenderToMultiPageOpenXPS(writer io.Writer, indices ...int) error {
	return r.RenderToMultiPageOpenXPSContext(context.Background(), writer, indices...)
}

// RenderToMultiPageOpenXPSContext 按取消上下文将文档页面导出为多页OpenXPS文档
// 入参: ctx 取消上下文，nil使用后台上下文, writer 输出流, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 导出或取消错误
func (r *Renderer) RenderToMultiPageOpenXPSContext(ctx context.Context, writer io.Writer, indices ...int) error {
	return r.renderMultiPageXPSContext(ctx, "oxps", writer, indices...)
}

// RenderToMultiPagePPTX 将文档页面导出为多页可编辑PPTX演示文稿
// 入参: writer 输出流, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 错误信息
func (r *Renderer) RenderToMultiPagePPTX(writer io.Writer, indices ...int) error {
	return r.RenderToMultiPagePPTXContext(context.Background(), writer, indices...)
}

// RenderToMultiPagePPTXContext 按取消上下文将文档页面导出为多页可编辑PPTX演示文稿
// 入参: ctx 取消上下文，nil使用后台上下文, writer 输出流, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 导出或取消错误
func (r *Renderer) RenderToMultiPagePPTXContext(ctx context.Context, writer io.Writer, indices ...int) error {
	return r.renderMultiPagePPTXContext(ctx, writer, indices...)
}

// RenderToMultiPageXLSX 将文档页面导出为结构化XLSX工作簿
// 入参: writer 输出流, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 错误信息
func (r *Renderer) RenderToMultiPageXLSX(writer io.Writer, indices ...int) error {
	return r.RenderToMultiPageXLSXContext(context.Background(), writer, indices...)
}

// RenderToMultiPageXLSXContext 按取消上下文将文档页面导出为结构化XLSX工作簿
// 入参: ctx 取消上下文，nil使用后台上下文, writer 输出流, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 导出或取消错误
func (r *Renderer) RenderToMultiPageXLSXContext(ctx context.Context, writer io.Writer, indices ...int) error {
	return r.renderMultiPageXLSXContext(ctx, writer, indices...)
}

// RenderToMultiPageDOCX 将文档页面导出为自然流式可编辑DOCX文档
// 入参: writer 输出流, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 错误信息
func (r *Renderer) RenderToMultiPageDOCX(writer io.Writer, indices ...int) error {
	return r.RenderToMultiPageDOCXContext(context.Background(), writer, indices...)
}

// RenderToMultiPageDOCXContext 按取消上下文将文档页面导出为自然流式可编辑DOCX文档
// 入参: ctx 取消上下文，nil使用后台上下文, writer 输出流, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 导出或取消错误
func (r *Renderer) RenderToMultiPageDOCXContext(ctx context.Context, writer io.Writer, indices ...int) error {
	return r.renderMultiPageDOCXContext(ctx, writer, indices...)
}

// RenderPagesToXPS 按指定顺序将已解析页面列表导出为XPS 1.0文档
// 入参: contents 页面内容列表, writer 输出流
// 返回: error 错误信息
func (r *Renderer) RenderPagesToXPS(contents []*PageContent, writer io.Writer) error {
	return r.RenderPagesToXPSContext(context.Background(), contents, writer)
}

// RenderPagesToXPSContext 按取消上下文将已解析页面列表导出为XPS 1.0文档
// 入参: ctx 取消上下文，nil使用后台上下文, contents 页面内容列表, writer 输出流
// 返回: error 导出或取消错误
func (r *Renderer) RenderPagesToXPSContext(ctx context.Context, contents []*PageContent, writer io.Writer) error {
	return r.renderPagesListXPSContext(ctx, "xps", contents, writer)
}

// RenderPagesToOpenXPS 按指定顺序将已解析页面列表导出为OpenXPS文档
// 入参: contents 页面内容列表, writer 输出流
// 返回: error 错误信息
func (r *Renderer) RenderPagesToOpenXPS(contents []*PageContent, writer io.Writer) error {
	return r.RenderPagesToOpenXPSContext(context.Background(), contents, writer)
}

// RenderPagesToOpenXPSContext 按取消上下文将已解析页面列表导出为OpenXPS文档
// 入参: ctx 取消上下文，nil使用后台上下文, contents 页面内容列表, writer 输出流
// 返回: error 导出或取消错误
func (r *Renderer) RenderPagesToOpenXPSContext(ctx context.Context, contents []*PageContent, writer io.Writer) error {
	return r.renderPagesListXPSContext(ctx, "oxps", contents, writer)
}

// RenderPagesToHTML 按指定顺序将已解析页面列表导出为单文件HTML5文档
// 入参: contents 页面内容列表, writer 输出流
// 返回: error 导出错误
func (r *Renderer) RenderPagesToHTML(contents []*PageContent, writer io.Writer) error {
	return r.RenderPagesToHTMLContext(context.Background(), contents, writer)
}

// RenderPagesToHTMLContext 按取消上下文将已解析页面列表导出为单文件HTML5文档
// 入参: ctx 取消上下文，nil使用后台上下文, contents 页面内容列表, writer 输出流
// 返回: error 导出或取消错误
func (r *Renderer) RenderPagesToHTMLContext(ctx context.Context, contents []*PageContent, writer io.Writer) error {
	pages, err := r.collectRenderPagesFromContents(ctx, contents, writer)
	if err != nil {
		return err
	}
	return r.renderHTMLPagesContext(ctx, pages, writer)
}

// RenderPagesToDOCX 按指定顺序将已解析页面列表导出为自然流式可编辑DOCX文档
// 入参: contents 页面内容列表, writer 输出流
// 返回: error 导出错误
func (r *Renderer) RenderPagesToDOCX(contents []*PageContent, writer io.Writer) error {
	return r.RenderPagesToDOCXContext(context.Background(), contents, writer)
}

// RenderPagesToDOCXContext 按取消上下文将已解析页面列表导出为自然流式可编辑DOCX文档
// 入参: ctx 取消上下文，nil使用后台上下文, contents 页面内容列表, writer 输出流
// 返回: error 导出或取消错误
func (r *Renderer) RenderPagesToDOCXContext(ctx context.Context, contents []*PageContent, writer io.Writer) error {
	pages, err := r.collectRenderPagesFromContents(ctx, contents, writer)
	if err != nil {
		return err
	}
	return r.renderMultiPageDOCXPagesContext(ctx, pages, writer)
}

// RenderPagesToXLSX 按指定顺序将已解析页面列表导出为可编辑XLSX工作簿
// 入参: contents 页面内容列表, writer 输出流
// 返回: error 导出错误
func (r *Renderer) RenderPagesToXLSX(contents []*PageContent, writer io.Writer) error {
	return r.RenderPagesToXLSXContext(context.Background(), contents, writer)
}

// RenderPagesToXLSXContext 按取消上下文将已解析页面列表导出为可编辑XLSX工作簿
// 入参: ctx 取消上下文，nil使用后台上下文, contents 页面内容列表, writer 输出流
// 返回: error 导出或取消错误
func (r *Renderer) RenderPagesToXLSXContext(ctx context.Context, contents []*PageContent, writer io.Writer) error {
	pages, err := r.collectRenderPagesFromContents(ctx, contents, writer)
	if err != nil {
		return err
	}
	return r.renderMultiPageXLSXPagesContext(ctx, pages, writer)
}

// RenderPagesToPPTX 按指定顺序将已解析页面列表导出为可编辑PPTX演示文稿
// 入参: contents 页面内容列表, writer 输出流
// 返回: error 导出错误
func (r *Renderer) RenderPagesToPPTX(contents []*PageContent, writer io.Writer) error {
	return r.RenderPagesToPPTXContext(context.Background(), contents, writer)
}

// RenderPagesToPPTXContext 按取消上下文将已解析页面列表导出为可编辑PPTX演示文稿
// 入参: ctx 取消上下文，nil使用后台上下文, contents 页面内容列表, writer 输出流
// 返回: error 导出或取消错误
func (r *Renderer) RenderPagesToPPTXContext(ctx context.Context, contents []*PageContent, writer io.Writer) error {
	pages, err := r.collectRenderPagesFromContents(ctx, contents, writer)
	if err != nil {
		return err
	}
	return r.renderMultiPagePPTXPagesContext(ctx, pages, writer)
}

// collectRenderPagesFromContents 校验已解析页面切片并按序构建RenderDocumentPage导出列表
// 入参: ctx 取消上下文, contents 页面内容列表, writer 目标输出流
// 返回: []RenderDocumentPage 页面描述列表, error 校验或读取错误
func (r *Renderer) collectRenderPagesFromContents(ctx context.Context, contents []*PageContent, writer io.Writer) ([]RenderDocumentPage, error) {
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
	if len(contents) == 0 {
		return nil, fmt.Errorf("no pages found")
	}
	pages := make([]RenderDocumentPage, len(contents))
	for i, page := range contents {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if page == nil {
			return nil, fmt.Errorf("page %d is nil", i+1)
		}
		box, err := r.PageBoxContext(ctx, page)
		if err != nil {
			return nil, fmt.Errorf("failed to read page %d area: %w", i+1, err)
		}
		pages[i] = RenderDocumentPage{Content: page, Box: box}
	}
	return pages, nil
}

// collectPDFExportPages 零预扫构建PDF导出页面描述列表，文档具备默认页框时跳过千页页头预读并延后至单页渲染阶段确定实际页框
// 入参: ctx 取消上下文, indices 可选零基页码索引
// 返回: []RenderDocumentPage 页面描述列表, error 索引或文档错误
func (r *Renderer) collectPDFExportPages(ctx context.Context, indices []int) ([]RenderDocumentPage, error) {
	doc, err := r.reader.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	indices, err = exportPageIndices(len(doc.Pages.Page), indices)
	if err != nil {
		return nil, err
	}
	if err := r.exportProgress(0, len(indices)); err != nil {
		return nil, err
	}
	pages := make([]RenderDocumentPage, len(indices))
	for i, index := range indices {
		pages[i] = RenderDocumentPage{Source: doc.Pages.Page[index]}
	}
	r.reader.exportTemplates = nil
	return pages, nil
}

// collectExportPages 收集多页导出所需的页面引用与物理区域，大文档并行流式扫头并复用默认页框
// 入参: ctx 取消上下文, indices 可选页面索引
// 返回: []RenderDocumentPage 页面描述列表, error 读取错误
func (r *Renderer) collectExportPages(ctx context.Context, indices []int) ([]RenderDocumentPage, error) {
	return r.collectExportPagesMode(ctx, indices, false)
}

// collectExportPagesOrdered 保留调用方指定的零基页码顺序收集多页导出页面引用与物理区域
// 入参: ctx 取消上下文, indices 可选零基页码列表，空切片导出全部页面
// 返回: []RenderDocumentPage 页面描述列表, error 读取错误
func (r *Renderer) collectExportPagesOrdered(ctx context.Context, indices []int) ([]RenderDocumentPage, error) {
	return r.collectExportPagesMode(ctx, indices, true)
}

// collectExportPagesMode 按是否保持传入页序收集多页导出所需的页面引用与物理区域
// 入参: ctx 取消上下文, indices 可选零基页码列表, preserveOrder 是否保持调用方页码顺序
// 返回: []RenderDocumentPage 页面描述列表, error 读取错误
func (r *Renderer) collectExportPagesMode(ctx context.Context, indices []int, preserveOrder bool) ([]RenderDocumentPage, error) {
	doc, err := r.reader.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	if preserveOrder {
		count := len(doc.Pages.Page)
		if count == 0 {
			return nil, fmt.Errorf("no pages found")
		}
		if len(indices) == 0 {
			indices = make([]int, count)
			for i := range indices {
				indices[i] = i
			}
		} else {
			seen := make(map[int]bool, len(indices))
			for _, index := range indices {
				if index < 0 || index >= count {
					return nil, fmt.Errorf("page index %d out of range", index)
				}
				if seen[index] {
					return nil, fmt.Errorf("duplicate page index %d", index)
				}
				seen[index] = true
			}
		}
	} else {
		indices, err = exportPageIndices(len(doc.Pages.Page), indices)
		if err != nil {
			return nil, err
		}
	}
	if err := r.exportProgress(0, len(indices)); err != nil {
		return nil, err
	}
	defaultBox, defaultBoxErr := parsePageAreaBox(doc.CommonData.PageArea)
	hasDefaultBox := defaultBoxErr == nil
	docTemplates := r.reader.currentTemplates()
	hasDocTemplates := len(docTemplates) > 0
	type exportPageMeta struct {
		box       Box
		templates []Template
	}
	var metaByLoc map[string]exportPageMeta
	if len(indices) > 1 {
		metaByLoc = make(map[string]exportPageMeta, min(len(indices), 1024))
	}
	var tplCounts map[string]int
	collectTpl := hasDocTemplates && len(r.reader.currentFiles()) == 0
	if collectTpl {
		tplCounts = make(map[string]int, len(docTemplates))
	}
	pages := make([]RenderDocumentPage, len(indices))
	hasArchive := r.reader.hasArchive()
	cacheRaw := len(indices) <= exportPageHeaderChunk
	var chunkRefs []Page
	for chunkStart := 0; chunkStart < len(indices); chunkStart += exportPageHeaderChunk {
		chunkEnd := min(chunkStart+exportPageHeaderChunk, len(indices))
		if hasArchive && chunkEnd-chunkStart >= 2 {
			chunkRefs = chunkRefs[:0]
			for i := chunkStart; i < chunkEnd; i++ {
				ref := doc.Pages.Page[indices[i]]
				if metaByLoc != nil && ref.BaseLoc != "" {
					if _, ok := metaByLoc[ref.BaseLoc]; ok {
						continue
					}
				}
				chunkRefs = append(chunkRefs, ref)
			}
			if len(chunkRefs) >= 2 {
				if err := r.reader.preloadPageHeadersModeContext(ctx, chunkRefs, cacheRaw); err != nil {
					return nil, err
				}
			}
		}
		for i := chunkStart; i < chunkEnd; i++ {
			index := indices[i]
			ref := doc.Pages.Page[index]
			if metaByLoc != nil && ref.BaseLoc != "" {
				if cached, ok := metaByLoc[ref.BaseLoc]; ok {
					if collectTpl {
						for _, tpl := range cached.templates {
							key := editorResourceID(tpl.TemplateID)
							if key == "" {
								key = tpl.TemplateID
							}
							tplCounts[key]++
						}
					}
					pages[i] = RenderDocumentPage{Source: ref, Box: cached.box}
					continue
				}
			}
			page, err := r.reader.readPageHeaderContext(ctx, ref)
			if err != nil {
				return nil, fmt.Errorf("failed to read page %d: %w", index+1, err)
			}
			var box Box
			if page.Area == (PageArea{}) && (!hasDocTemplates || len(page.Template) == 0) && hasDefaultBox {
				box = defaultBox
			} else {
				box, err = r.PageBoxContext(ctx, &page)
				if err != nil {
					return nil, fmt.Errorf("failed to read page %d area: %w", index+1, err)
				}
			}
			if collectTpl {
				for _, tpl := range page.Template {
					key := editorResourceID(tpl.TemplateID)
					if key == "" {
						key = tpl.TemplateID
					}
					tplCounts[key]++
				}
			}
			if metaByLoc != nil && ref.BaseLoc != "" {
				metaByLoc[ref.BaseLoc] = exportPageMeta{box: box, templates: page.Template}
			}
			pages[i] = RenderDocumentPage{Source: ref, Box: box}
		}
	}
	if collectTpl && len(pages) > 0 {
		allPages := len(indices) == len(doc.Pages.Page)
		if allPages {
			for i, idx := range indices {
				if idx != i {
					allPages = false
					break
				}
			}
		}
		hint := &exportTemplateCountCache{doc: doc, length: len(pages), allPages: allPages, counts: tplCounts}
		if !allPages {
			hint.indices = slices.Clone(indices)
		}
		r.reader.exportTemplates = hint
	} else {
		r.reader.exportTemplates = nil
	}
	return pages, nil
}

// renderMultiPageXPSContext 将当前文档所选页面导出为指定方言的多页XPS或OpenXPS
// 入参: ctx 取消上下文, format 格式标识, writer 输出流, indices 零基页索引
// 返回: error 导出或取消错误
func (r *Renderer) renderMultiPageXPSContext(ctx context.Context, format string, writer io.Writer, indices ...int) error {
	if r == nil {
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
	pages, err := r.collectExportPages(ctx, indices)
	if err != nil {
		return err
	}
	return r.renderXPSPagesContext(ctx, format, pages, writer, r.OnExportProgress)
}

// renderPagesListXPSContext 将已解析页面切片导出为指定方言的XPS或OpenXPS
// 入参: ctx 取消上下文, format 格式标识, contents 页面内容列表, writer 输出流
// 返回: error 导出或取消错误
func (r *Renderer) renderPagesListXPSContext(ctx context.Context, format string, contents []*PageContent, writer io.Writer) error {
	if r == nil {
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
	if len(contents) == 0 {
		return fmt.Errorf("no pages found")
	}
	if err := r.exportProgress(0, len(contents)); err != nil {
		return err
	}
	pages := make([]RenderDocumentPage, len(contents))
	for i, page := range contents {
		if err := ctx.Err(); err != nil {
			return err
		}
		box, err := r.PageBoxContext(ctx, page)
		if err != nil {
			return fmt.Errorf("failed to read page %d area: %w", i+1, err)
		}
		pages[i] = RenderDocumentPage{Content: page, Box: box}
	}
	return r.renderXPSPagesContext(ctx, format, pages, writer, r.OnExportProgress)
}

// renderXPSPagesContext 按取消上下文将页面列表交给配置的XPS后端输出
// 入参: ctx 取消上下文, format 格式标识, pages 页面列表, writer 输出流, progress 进度回调
// 返回: error 导出或取消错误
func (r *Renderer) renderXPSPagesContext(ctx context.Context, format string, pages []RenderDocumentPage, writer io.Writer, progress func(int, int) error) error {
	if r == nil {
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
	if err := r.compression.Validate(); err != nil {
		return err
	}
	if err := r.compatibility.Validate(); err != nil {
		return err
	}
	if r.backends.XPS == nil {
		return fmt.Errorf("xps: %w", ErrBackendUnavailable)
	}
	defer func() {
		if r.reader != nil {
			r.reader.exportTemplates = nil
		}
	}()
	if r.contentMode != ContentModeVector {
		return r.renderRasterDocumentPagesContext(ctx, normalizeOutputFormatAlias(format), pages, writer, progress)
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() {
		r.pageContext = prevCtx
	}()
	if err := r.backends.XPS.RenderXPS(ctx, r, format, pages, writer, progress); err != nil {
		return err
	}
	return ctx.Err()
}

// Write 交付图像数据并在头部边界写入元数据
// 入参: data 编码后的图像片段
// 返回: int 已处理字节数, error 写入错误
func (w *imageMetadataWriter) Write(data []byte) (int, error) {
	n := 0
	if w.skip > 0 {
		size := min(w.skip, len(data))
		written, err := w.writer.Write(data[:size])
		n, w.skip = written, w.skip-written
		data = data[written:]
		if err != nil {
			return n, err
		}
		if written != size {
			return n, io.ErrShortWrite
		}
	}
	if w.skip == 0 && w.data != nil {
		written, err := w.writer.Write(w.data)
		if err != nil {
			return n, err
		}
		if written != len(w.data) {
			return n, io.ErrShortWrite
		}
		w.data = nil
	}
	if len(data) == 0 {
		return n, nil
	}
	written, err := w.writer.Write(data)
	if err == nil && written != len(data) {
		err = io.ErrShortWrite
	}
	return n + written, err
}

// RenderPDF 使用原生流式PDF写出器单遍多核并发导出PDF，支持Form复用、内容流去重与恒定内存写出
// 入参: ctx 取消上下文, r 渲染器, pages 页面列表, writer 输出流, progress 页面处理进度
// 返回: error 错误信息
func (DefaultBackend) RenderPDF(ctx context.Context, r *Renderer, pages []RenderDocumentPage, writer io.Writer, progress func(int, int) error) error {
	if r == nil {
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
	if len(pages) == 0 {
		return fmt.Errorf("no pages found")
	}
	var defaultBox Box
	hasDefaultBox := false
	if r.reader != nil && r.reader.doc != nil {
		if b, bErr := parsePageAreaBox(r.reader.doc.CommonData.PageArea); bErr == nil && rasterPositive(b.W) && rasterPositive(b.H) {
			defaultBox = b
			hasDefaultBox = true
		}
	}
	allExplicitBoxes := true
	for i, page := range pages {
		if page.Box == (Box{}) && page.Source.BaseLoc != "" {
			allExplicitBoxes = false
			continue
		}
		if !rasterPositive(page.Box.W) || !rasterPositive(page.Box.H) {
			return fmt.Errorf("invalid PDF page %d size: %g x %g", i+1, page.Box.W, page.Box.H)
		}
	}
	prevCtx, prevCompact := r.pageContext, r.compactStrokes
	r.pageContext, r.compactStrokes = ctx, true
	defer func() {
		r.pageContext, r.compactStrokes = prevCtx, prevCompact
	}()
	doc := r.reader.doc
	navigation := &pdfNavigation{}
	if !r.printing {
		var err error
		navigation, err = newPDFNavigation(r, doc, pages)
		if err != nil {
			return err
		}
	}
	compressLevel := zlib.DefaultCompression
	if r.compression.Mode != CompressionUnchanged {
		compressLevel = zlib.BestCompression
	}
	var commonMediaBox pdfgo.Array
	var commonBoxW, commonBoxH float64
	if allExplicitBoxes && len(pages) > 0 {
		w0, h0 := pages[0].Box.W, pages[0].Box.H
		sameBox := true
		for i := 1; i < len(pages); i++ {
			if pages[i].Box.W != w0 || pages[i].Box.H != h0 {
				sameBox = false
				break
			}
		}
		if sameBox {
			commonBoxW, commonBoxH = w0, h0
			commonMediaBox = pdfgo.Array{pdfgo.Integer(0), pdfgo.Integer(0), pdfgo.Real(w0 * codecpdf.PtPerMM), pdfgo.Real(h0 * codecpdf.PtPerMM)}
		}
	} else if hasDefaultBox {
		commonBoxW, commonBoxH = defaultBox.W, defaultBox.H
		commonMediaBox = pdfgo.Array{pdfgo.Integer(0), pdfgo.Integer(0), pdfgo.Real(defaultBox.W * codecpdf.PtPerMM), pdfgo.Real(defaultBox.H * codecpdf.PtPerMM)}
	}
	var enc *pdfgo.EncryptionOptions
	if len(r.outputPassword) > 0 {
		pw := bytes.Clone(r.outputPassword)
		defer clear(pw)
		enc = &pdfgo.EncryptionOptions{UserPassword: pw, OwnerPassword: pw}
	}
	sw, err := pdfgo.NewStreamWriter(ctx, writer, pdfgo.StreamWriterOptions{PageCount: len(pages), PagesMediaBox: commonMediaBox, CompressionLevel: compressLevel, Encryption: enc})
	if err != nil {
		return err
	}
	session := newPDFStreamSession(sw, r.compression)
	defer session.close()
	navWriter := codecpdf.NewNavWriter(sw)
	if !r.printing && len(navigation.attachments) > 0 {
		navWriter.ReserveAttachments(slices.Sorted(maps.Keys(navigation.attachments)))
	}
	var pageGroupRef pdfgo.Reference
	ensurePageGroup := func() (pdfgo.Reference, error) {
		if pageGroupRef.Number != 0 {
			return pageGroupRef, nil
		}
		pageGroupRef = sw.AllocRef()
		session.writeMu.Lock()
		err := sw.WriteObject(pageGroupRef, pdfgo.Dictionary{
			"Type": pdfgo.Name("Group"),
			"S":    pdfgo.Name("Transparency"),
			"I":    pdfgo.Boolean(true),
			"CS":   pdfgo.Name("DeviceRGB"),
		})
		if err != nil && session.writeErr == nil {
			session.writeErr = err
		}
		session.writeMu.Unlock()
		if err != nil {
			return pdfgo.Reference{}, err
		}
		return pageGroupRef, nil
	}
	info, err := buildPDFInfoDict(r)
	if err != nil {
		return err
	}
	workers := 1
	if len(pages) > 2 && r.OnPageText == nil && r.reader != nil && rendererUsesDefaultBackends(r.backends) {
		w := conversionWorkers(r.runtime().context(ctx))
		if w > 1 {
			workers = min(len(pages)-1, w)
		}
	}
	baseLocCache := make(map[pdfPageBaseLocKey]pdfSharedPageRef)
	var deferredPages []pdfDeferredPage
	pageRefs := sw.PageRefs()
	var commonResRef pdfgo.Reference
	var firstPageResRef pdfgo.Reference
	var firstPageDict pdfgo.Dictionary
	firstPagePending := false
	commonResResolved := len(pages) < 2
	writeSinglePage := func(i int, pageBox Box, contentRef, resRef pdfgo.Reference, usesTransparency bool, contentForNav *PageContent) error {
		if err := session.flushPending(); err != nil {
			return err
		}
		if rasterPositive(pageBox.W) && rasterPositive(pageBox.H) {
			pages[i].Box = pageBox
		}
		if !r.printing && contentForNav != nil {
			if err := navigation.addPage(r, i, contentForNav, pages); err != nil {
				return fmt.Errorf("failed to read page %d navigation: %w", i+1, err)
			}
		}
		if i == 0 {
			firstPageResRef = resRef
		} else if !commonResResolved {
			commonResResolved = true
			if resRef == firstPageResRef {
				commonResRef = firstPageResRef
				sw.SetPagesResources(commonResRef)
				delete(firstPageDict, "Resources")
			} else if len(pages) >= 3 {
				commonResRef = resRef
				sw.SetPagesResources(commonResRef)
			}
			if firstPagePending {
				session.writeMu.Lock()
				wErr := sw.WriteObject(pageRefs[0], firstPageDict)
				if wErr != nil && session.writeErr == nil {
					session.writeErr = wErr
				}
				session.writeMu.Unlock()
				if wErr != nil {
					return wErr
				}
				firstPagePending = false
				firstPageDict = nil
			}
		}
		pageDict := pdfgo.Dictionary{
			"Type":     pdfgo.Name("Page"),
			"Parent":   sw.PageParent(i),
			"Contents": contentRef,
		}
		if i == 0 || commonResRef == (pdfgo.Reference{}) || resRef != commonResRef {
			pageDict["Resources"] = resRef
		}
		if len(commonMediaBox) == 0 || pages[i].Box.W != commonBoxW || pages[i].Box.H != commonBoxH {
			pageDict["MediaBox"] = pdfgo.Array{pdfgo.Integer(0), pdfgo.Integer(0), pdfgo.Real(pages[i].Box.W * codecpdf.PtPerMM), pdfgo.Real(pages[i].Box.H * codecpdf.PtPerMM)}
		}
		if usesTransparency {
			groupRef, err := ensurePageGroup()
			if err != nil {
				return err
			}
			pageDict["Group"] = groupRef
		}
		deferThis := !r.printing && (i == 0 || navigation.hasDeferredMedia())
		if deferThis {
			if i == 0 {
				firstPageDict = pageDict
			}
			deferredPages = append(deferredPages, pdfDeferredPage{index: i, dict: pageDict})
		} else if i == 0 && !commonResResolved {
			firstPageDict = pageDict
			firstPagePending = true
		} else {
			if !r.printing {
				if links := navigation.pageNavLinks(i, pageRefs); len(links) > 0 {
					session.writeMu.Lock()
					annots, err := navWriter.WritePageLinks(ctx, links)
					if err != nil && session.writeErr == nil {
						session.writeErr = err
					}
					session.writeMu.Unlock()
					if err != nil {
						return err
					}
					if len(annots) > 0 {
						pageDict["Annots"] = annots
					}
					delete(navigation.Link, i)
				}
				if actions := navigation.PageOpen[i]; len(actions) > 0 {
					session.writeMu.Lock()
					act, err := navWriter.BuildActionChain(ctx, pdfNavigationValues(actions, pageRefs))
					if err != nil && session.writeErr == nil {
						session.writeErr = err
					}
					session.writeMu.Unlock()
					if err != nil {
						return err
					}
					if act != nil {
						pageDict["AA"] = pdfgo.Dictionary{"O": act}
					}
					delete(navigation.PageOpen, i)
				}
			}
			session.writeMu.Lock()
			wErr := sw.WriteObject(pageRefs[i], pageDict)
			if wErr != nil && session.writeErr == nil {
				session.writeErr = wErr
			}
			session.writeMu.Unlock()
			if wErr != nil {
				return wErr
			}
		}
		pages[i].Content = nil
		if err := ctx.Err(); err != nil {
			return err
		}
		if progress != nil {
			if err := progress(i+1, len(pages)); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	mainWorker := newPDFExportWorker(session)
	defer mainWorker.close()
	firstRes, _ := compilePDFPage(ctx, r, mainWorker, pages[0], !r.printing)
	if firstRes.err != nil {
		return fmt.Errorf("failed to render page 1: %w", firstRes.err)
	}
	firstContentRef, firstResRef, err := commitCompiledPDFPage(sw, session, firstRes)
	if err != nil {
		return err
	}
	if firstRes.contentForNav == nil && pages[0].Source.BaseLoc != "" && canReusePDFBaseLoc(r, pages[0]) {
		baseLocCache[pdfPageBaseLocKey{baseLoc: pages[0].Source.BaseLoc, box: pages[0].Box}] = pdfSharedPageRef{contentRef: firstContentRef, resourcesRef: firstResRef, usesTransparency: firstRes.usesTransparency, box: firstRes.box}
	}
	if err := writeSinglePage(0, firstRes.box, firstContentRef, firstResRef, firstRes.usesTransparency, firstRes.contentForNav); err != nil {
		return err
	}
	var forkedRenderers []*Renderer
	var cleanupForks []*Renderer
	defer func() {
		session.close()
		for _, forked := range cleanupForks {
			_ = forked.Close()
		}
	}()
	if workers > 1 && len(pages) > 1 {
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
			forked.compactStrokes = true
			forkedRenderers = append(forkedRenderers, forked)
			cleanupForks = append(cleanupForks, forked)
		}
		if len(forkedRenderers) == 0 {
			workers = 1
		}
	}
	if len(pages) > 1 && workers == 1 {
		for i := 1; i < len(pages); i++ {
			page := pages[i]
			locKey := pdfPageBaseLocKey{baseLoc: page.Source.BaseLoc, box: page.Box}
			if canReusePDFBaseLoc(r, page) {
				if shared, ok := baseLocCache[locKey]; ok {
					if err := writeSinglePage(i, shared.box, shared.contentRef, shared.resourcesRef, shared.usesTransparency, nil); err != nil {
						return err
					}
					continue
				}
			}
			res, _ := compilePDFPage(ctx, r, mainWorker, page, !r.printing)
			if res.err != nil {
				return fmt.Errorf("failed to render page %d: %w", i+1, res.err)
			}
			contentRef, resRef, err := commitCompiledPDFPage(sw, session, res)
			if err != nil {
				return err
			}
			if res.contentForNav == nil && page.Source.BaseLoc != "" && canReusePDFBaseLoc(r, page) {
				baseLocCache[locKey] = pdfSharedPageRef{contentRef: contentRef, resourcesRef: resRef, usesTransparency: res.usesTransparency, box: res.box}
			}
			if err := writeSinglePage(i, res.box, contentRef, resRef, res.usesTransparency, res.contentForNav); err != nil {
				return err
			}
		}
	} else if len(pages) > 1 {
		canReuse := make([]bool, len(pages))
		reuseLeader := make([]int, len(pages))
		for i := range reuseLeader {
			reuseLeader[i] = -1
		}
		seenBaseLoc := make(map[pdfPageBaseLocKey]int, len(baseLocCache))
		for locKey := range baseLocCache {
			seenBaseLoc[locKey] = 0
		}
		leaders := make([]int, 0, len(pages)-1)
		for i := 1; i < len(pages); i++ {
			if pages[i].Source.BaseLoc != "" && canReusePDFBaseLoc(r, pages[i]) {
				canReuse[i] = true
				locKey := pdfPageBaseLocKey{baseLoc: pages[i].Source.BaseLoc, box: pages[i].Box}
				if leader, ok := seenBaseLoc[locKey]; ok {
					reuseLeader[i] = leader
					continue
				}
				seenBaseLoc[locKey] = i
			}
			leaders = append(leaders, i)
		}
		if len(leaders) <= 1 {
			for i := 1; i < len(pages); i++ {
				page := pages[i]
				locKey := pdfPageBaseLocKey{baseLoc: page.Source.BaseLoc, box: page.Box}
				if reuseLeader[i] >= 0 {
					if shared, ok := baseLocCache[locKey]; ok {
						if err := writeSinglePage(i, shared.box, shared.contentRef, shared.resourcesRef, shared.usesTransparency, nil); err != nil {
							return err
						}
						continue
					}
				}
				res, _ := compilePDFPage(ctx, r, mainWorker, page, !r.printing)
				if res.err != nil {
					return fmt.Errorf("failed to render page %d: %w", i+1, res.err)
				}
				contentRef, resRef, err := commitCompiledPDFPage(sw, session, res)
				if err != nil {
					return err
				}
				if res.contentForNav == nil && canReuse[i] {
					baseLocCache[locKey] = pdfSharedPageRef{contentRef: contentRef, resourcesRef: resRef, usesTransparency: res.usesTransparency, box: res.box}
				}
				if err := writeSinglePage(i, res.box, contentRef, resRef, res.usesTransparency, res.contentForNav); err != nil {
					return err
				}
			}
		} else {
			workerCtx, cancelWorkers := context.WithCancel(ctx)
			window := min(len(leaders), len(forkedRenderers)*2)
			type pdfLeaderJob struct {
				pos  int
				page int
			}
			jobs := make(chan pdfLeaderJob, window)
			slots := make([]chan pdfCompiledPage, window)
			for k := range window {
				slots[k] = make(chan pdfCompiledPage, 1)
			}
			var wg sync.WaitGroup
			for _, forked := range forkedRenderers {
				wg.Add(1)
				go func(workerRenderer *Renderer) {
					defer wg.Done()
					worker := newPDFExportWorker(session)
					defer worker.close()
					for job := range jobs {
						if workerCtx.Err() != nil {
							slots[job.pos%window] <- pdfCompiledPage{err: workerCtx.Err()}
							continue
						}
						res, _ := compilePDFPage(workerCtx, workerRenderer, worker, pages[job.page], !r.printing)
						slots[job.pos%window] <- res
					}
				}(forked)
			}
			nextSend := 0
			for nextSend < window {
				jobs <- pdfLeaderJob{pos: nextSend, page: leaders[nextSend]}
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
			leaderPos := 0
			for i := 1; i < len(pages); i++ {
				locKey := pdfPageBaseLocKey{baseLoc: pages[i].Source.BaseLoc, box: pages[i].Box}
				if reuseLeader[i] >= 0 {
					if shared, ok := baseLocCache[locKey]; ok {
						if err := writeSinglePage(i, shared.box, shared.contentRef, shared.resourcesRef, shared.usesTransparency, nil); err != nil {
							loopErr = err
							break
						}
						continue
					}
					res, _ := compilePDFPage(ctx, r, mainWorker, pages[i], !r.printing)
					if res.err != nil {
						loopErr = fmt.Errorf("failed to render page %d: %w", i+1, res.err)
						break
					}
					contentRef, resRef, err := commitCompiledPDFPage(sw, session, res)
					if err != nil {
						loopErr = err
						break
					}
					if err := writeSinglePage(i, res.box, contentRef, resRef, res.usesTransparency, res.contentForNav); err != nil {
						loopErr = err
						break
					}
					continue
				}
				res := <-slots[leaderPos%window]
				leaderPos++
				if res.err != nil {
					loopErr = fmt.Errorf("failed to render page %d: %w", i+1, res.err)
				} else {
					if nextSend < len(leaders) {
						jobs <- pdfLeaderJob{pos: nextSend, page: leaders[nextSend]}
						nextSend++
					}
					contentRef, resRef, err := commitCompiledPDFPage(sw, session, res)
					if err != nil {
						loopErr = err
					} else {
						if res.contentForNav == nil && canReuse[i] {
							baseLocCache[locKey] = pdfSharedPageRef{contentRef: contentRef, resourcesRef: resRef, usesTransparency: res.usesTransparency, box: res.box}
						}
						if err := writeSinglePage(i, res.box, contentRef, resRef, res.usesTransparency, res.contentForNav); err != nil {
							loopErr = err
						}
					}
				}
				if loopErr != nil {
					break
				}
			}
			if loopErr != nil {
				cancelWorkers()
				closeJobs()
				for k := leaderPos; k < nextSend; k++ {
					<-slots[k%window]
				}
			}
			stopWorkers()
			if loopErr != nil {
				return loopErr
			}
		}
	}
	if err := session.flushPending(); err != nil {
		return err
	}
	fontWorkers := 1
	if r.reader != nil {
		fontWorkers = max(1, conversionWorkers(r.runtime().context(ctx)))
	}
	if err := session.fonts.WriteAll(ctx, sw, fontWorkers); err != nil {
		return err
	}
	catalog := make(pdfgo.Dictionary)
	if !r.printing {
		if doc != nil {
			if err := navigation.addOutlines(doc.Outlines.OutlineElem, 0, navigation.bookmarks, navigation.pageIndex, pages); err != nil {
				return err
			}
		}
		var navOpts pdfgo.RewriteOptions
		if err := navigation.writeAttachments(ctx, &navOpts); err != nil {
			return err
		}
		if err := navigation.loadAudio(ctx); err != nil {
			return err
		}
		if err := navigation.writeVideo(ctx, pageRefs, &navOpts); err != nil {
			return err
		}
		if len(navOpts.Attachments) > 0 {
			efTree, err := navWriter.WriteAttachments(ctx, navOpts.Attachments)
			if err != nil {
				return err
			}
			if len(efTree) > 0 {
				catalog["Names"] = pdfgo.Dictionary{"EmbeddedFiles": efTree}
			}
		}
		screensByPage := make(map[int][]*pdfgo.ScreenAnnotation)
		if len(navOpts.ScreenAnnotations) > 0 {
			refToIdx := make(map[pdfgo.Reference]int, len(pageRefs))
			for idx, ref := range pageRefs {
				refToIdx[ref] = idx
			}
			for ref, list := range navOpts.ScreenAnnotations {
				if idx, ok := refToIdx[ref]; ok {
					screensByPage[idx] = list
				}
			}
			navWriter.ReserveScreenAnnotations(screensByPage)
		}
		for _, dp := range deferredPages {
			var annots pdfgo.Array
			if links := navigation.pageNavLinks(dp.index, pageRefs); len(links) > 0 {
				linkRefs, err := navWriter.WritePageLinks(ctx, links)
				if err != nil {
					return err
				}
				annots = append(annots, linkRefs...)
			}
			if screens := screensByPage[dp.index]; len(screens) > 0 {
				screenRefs, err := navWriter.WriteScreenAnnotations(ctx, pageRefs[dp.index], screens)
				if err != nil {
					return err
				}
				annots = append(annots, screenRefs...)
			}
			if len(annots) > 0 {
				dp.dict["Annots"] = annots
			}
			if actions := navigation.PageOpen[dp.index]; len(actions) > 0 {
				act, err := navWriter.BuildActionChain(ctx, pdfNavigationValues(actions, pageRefs))
				if err != nil {
					return err
				}
				if act != nil {
					dp.dict["AA"] = pdfgo.Dictionary{"O": act}
				}
			}
			if err := sw.WriteObject(pageRefs[dp.index], dp.dict); err != nil {
				return err
			}
		}
		if len(navigation.Outline) > 0 {
			outlines := make([]codecpdf.NavOutline, len(navigation.Outline))
			for i, item := range navigation.Outline {
				outlines[i] = codecpdf.NavOutline{
					Title:     item.Name,
					Level:     item.Level,
					Collapsed: !item.Expanded,
					Actions:   pdfNavigationValues(item.Actions, pageRefs),
				}
			}
			outlineRef, ok, err := navWriter.WriteOutlines(ctx, outlines)
			if err != nil {
				return err
			}
			if ok {
				catalog["Outlines"] = outlineRef
			}
		}
		if len(navigation.Open) > 0 {
			act, err := navWriter.BuildActionChain(ctx, pdfNavigationValues(navigation.Open, pageRefs))
			if err != nil {
				return err
			}
			if act != nil {
				catalog["OpenAction"] = act
			}
		}
	}
	return sw.Finish(catalog, info)
}

// RenderToMultiPageOFD 将文档页面导出为OFD，支持内容形态（矢量、纯图、灰度或黑白）与输出口令
// 入参: writer 输出流, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 错误信息
func (r *Renderer) RenderToMultiPageOFD(writer io.Writer, indices ...int) error {
	return r.RenderToMultiPageOFDContext(context.Background(), writer, indices...)
}

// RenderToMultiPageOFDContext 按取消上下文将文档页面导出为OFD，非矢量模式按渲染DPI逐页光栅化重封
// 入参: ctx 取消上下文，nil使用后台上下文, writer 输出流, indices 零基页面索引，省略则全部，按原页序去重
// 返回: error 导出或取消错误
func (r *Renderer) RenderToMultiPageOFDContext(ctx context.Context, writer io.Writer, indices ...int) error {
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
	if err := r.compression.Validate(); err != nil {
		return err
	}
	if err := r.compatibility.Validate(); err != nil {
		return err
	}
	if r.contentMode != ContentModeVector {
		defer func() {
			r.reader.exportTemplates = nil
		}()
		pages, err := r.collectExportPages(ctx, indices)
		if err != nil {
			return err
		}
		return r.renderRasterDocumentPagesContext(ctx, FormatOFD, pages, writer, r.OnExportProgress)
	}
	ed, err := r.reader.EditorContext(ctx)
	if err != nil {
		return err
	}
	defer ed.Close()
	if err := r.configureOFDExportEditor(ctx, ed, false); err != nil {
		return err
	}
	writeOpts := WriteOptions{Compression: r.compression}
	if len(indices) == 0 {
		_, err = ed.WriteToWithOptions(ctx, writer, writeOpts)
		return err
	}
	doc, err := r.reader.docStructureContext(ctx)
	if err != nil {
		return err
	}
	selected, err := exportPageIndices(len(doc.Pages.Page), indices)
	if err != nil {
		return err
	}
	_, err = ed.WritePagesTo(ctx, writer, selected, writeOpts)
	return err
}

// RenderPagesToOFD 按指定顺序将已解析页面列表导出为OFD文档，支持矢量与非矢量内容形态
// 入参: contents 页面内容列表, writer 输出流
// 返回: error 导出错误
func (r *Renderer) RenderPagesToOFD(contents []*PageContent, writer io.Writer) error {
	return r.RenderPagesToOFDContext(context.Background(), contents, writer)
}

// RenderPagesToOFDContext 按取消上下文将已解析页面列表导出为OFD文档，支持矢量与非矢量内容形态
// 入参: ctx 取消上下文，nil使用后台上下文, contents 页面内容列表, writer 输出流
// 返回: error 导出或取消错误
func (r *Renderer) RenderPagesToOFDContext(ctx context.Context, contents []*PageContent, writer io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	pages, err := r.collectRenderPagesFromContents(ctx, contents, writer)
	if err != nil {
		return err
	}
	if err := r.compression.Validate(); err != nil {
		return err
	}
	if err := r.compatibility.Validate(); err != nil {
		return err
	}
	if r.reader == nil {
		return fmt.Errorf("reader is nil")
	}
	if r.contentMode != ContentModeVector {
		defer func() {
			r.reader.exportTemplates = nil
		}()
		return r.renderRasterDocumentPagesContext(ctx, FormatOFD, pages, writer, r.OnExportProgress)
	}
	doc, err := r.reader.docStructureContext(ctx)
	if err != nil {
		return err
	}
	pageIdxByID := make(map[string]int, len(doc.Pages.Page))
	for i, ref := range doc.Pages.Page {
		if key := editorResourceID(ref.ID); key != "" {
			pageIdxByID[key] = i
		}
	}
	selected := make([]int, len(contents))
	seen := make(map[int]bool, len(contents))
	allMatched := true
	hasDup := false
	for i, page := range contents {
		idx, ok := pageIdxByID[editorResourceID(page.ID)]
		if !ok {
			allMatched = false
			break
		}
		if seen[idx] {
			hasDup = true
		}
		seen[idx] = true
		selected[i] = idx
	}
	if allMatched && !hasDup {
		ed, err := r.reader.EditorContext(ctx)
		if err != nil {
			return err
		}
		defer ed.Close()
		if err := r.configureOFDExportEditor(ctx, ed, false); err != nil {
			return err
		}
		_, err = ed.WritePagesTo(ctx, writer, selected, WriteOptions{Compression: r.compression})
		return err
	}
	outPwd, pwdErr := r.resolveOFDOutputPassword(ctx)
	if pwdErr != nil {
		return pwdErr
	}
	defer clear(outPwd)
	ed := NewEditor()
	defer ed.Close()
	if r.reader.runtime != nil {
		ed.SetRuntime(r.reader.runtime)
	}
	if info, infoErr := r.reader.DocInfoContext(ctx); infoErr == nil && info != nil {
		ed.SetInfo(*info)
	}
	if err := r.configureOFDExportEditor(ctx, ed, true); err != nil {
		return err
	}
	if len(outPwd) > 0 {
		if err := ed.SetEncryption(&EncryptionOptions{Password: outPwd}); err != nil {
			return err
		}
	}
	dstPageByID := make(map[string]int, len(contents))
	for i, page := range contents {
		if err := ctx.Err(); err != nil {
			return err
		}
		if idx, ok := pageIdxByID[editorResourceID(page.ID)]; ok {
			if _, impErr := ed.ImportPagesContext(ctx, r.reader, []int{idx}, ed.PageCount(), PageImportOptions{AllowDecrypted: true}); impErr != nil {
				return impErr
			}
		} else {
			box := pages[i].Box
			if !finite(box.W) || !finite(box.H) || box.W <= 0 || box.H <= 0 {
				box.W, box.H = 210, 297
			}
			pIdx, addErr := ed.AddPage(box.W, box.H)
			if addErr != nil {
				return addErr
			}
			for _, layer := range page.Content.Layer {
				for _, obj := range layer.Objects {
					if _, oErr := ed.AddObject(pIdx, obj); oErr != nil {
						return oErr
					}
				}
			}
		}
		if key := editorResourceID(page.ID); key != "" {
			if _, exists := dstPageByID[key]; !exists {
				dstPageByID[key] = i + 1
			}
		}
	}
	if srcOutlines, oErr := r.reader.OutlinesContext(ctx); oErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
	} else if len(srcOutlines) > 0 {
		if mapped := remapOFDOutlinesByPageID(srcOutlines, dstPageByID); len(mapped) > 0 {
			if err := ed.SetOutlines(mapped); err != nil {
				return err
			}
		}
	}
	_, err = ed.WriteToWithOptions(ctx, writer, WriteOptions{Compression: r.compression, AllowDecrypted: true})
	return err
}

// configureOFDExportEditor 将渲染器的兼容性、后端、字体源、输出口令与导出进度回调透传至目标OFD编辑器
// 入参: ctx 取消上下文, ed 目标编辑器, skipPassword 是否跳过输出口令设置
// 返回: error 加密配置错误
func (r *Renderer) configureOFDExportEditor(ctx context.Context, ed *Editor, skipPassword bool) error {
	ed.SetCompatibility(r.compatibility)
	ed.SetRenderBackends(r.Backends())
	if len(r.fontDirs) > 0 {
		ed.SetFontDirs(r.fontDirs...)
	}
	if len(r.fontFS) > 0 {
		ed.SetFontFS(r.fontFS...)
	}
	if !skipPassword && len(r.outputPassword) > 0 {
		if err := ed.SetEncryption(&EncryptionOptions{Password: r.outputPassword}); err != nil {
			return err
		}
	}
	if r.OnExportProgress != nil {
		cb := r.OnExportProgress
		ed.OnWriteProgress = func(phase string, completed, total int) error {
			if total > 0 {
				return cb(completed, total)
			}
			return ctx.Err()
		}
	}
	return nil
}

// resolveOFDOutputPassword 解析纯图或重组OFD导出应使用的输出口令，防止加密源文档直调Renderer时静默脱密
// 入参: ctx 当前导出上下文
// 返回: []byte 需施加的输出口令副本, error 加密策略拒绝错误
func (r *Renderer) resolveOFDOutputPassword(ctx context.Context) ([]byte, error) {
	if len(r.outputPassword) > 0 {
		return slices.Clone(r.outputPassword), nil
	}
	if r.reader == nil || r.reader.encryption == nil || allowDecryptedRasterFromContext(ctx) {
		return nil, nil
	}
	if r.reader.encryption.options != nil && len(r.reader.encryption.options.Password) > 0 {
		return slices.Clone(r.reader.encryption.options.Password), nil
	}
	return nil, fmt.Errorf("cannot export encrypted OFD without output password: %w", ErrEncryptionPolicyRequired)
}

// runRasterPageSlidingWindow 使用有界滑窗并发光栅化并编码页面，按页序交付给流式写出回调后即时释放单页字节缓冲
// 入参: ctx 取消上下文, format 目标文档格式, pages 待导出页面列表, progress 页面进度回调, onPage 按页序消费回调
// 返回: error 渲染、消费或取消错误
func (r *Renderer) runRasterPageSlidingWindow(ctx context.Context, format string, pages []RenderDocumentPage, progress func(int, int) error, onPage func(index int, page rasterStreamPage) error) error {
	if r == nil || r.reader == nil {
		return fmt.Errorf("reader is nil")
	}
	if len(pages) == 0 {
		return fmt.Errorf("no pages found")
	}
	if progress != nil {
		if err := progress(0, len(pages)); err != nil {
			return err
		}
	}
	dpi := r.dpi
	if !finite(dpi) || dpi <= 0 {
		dpi = 300
	}
	mode := r.contentMode
	comp := r.compression
	if comp.Mode == CompressionLossy {
		if maxDPI := float64(comp.ImageDPI()); maxDPI > 0 && dpi > maxDPI {
			dpi = maxDPI
		}
	}
	pool, _ := ctx.Value(conversionPoolKey{}).(*ConversionPool)
	renderOne := func(runCtx context.Context, worker *Renderer, item RenderDocumentPage) rasterStreamPage {
		if err := runCtx.Err(); err != nil {
			return rasterStreamPage{err: err}
		}
		page, err := item.ReadContent(runCtx, worker.reader)
		if err != nil {
			return rasterStreamPage{err: err}
		}
		box := item.Box
		if !finite(box.W) || !finite(box.H) || box.W <= 0 || box.H <= 0 {
			box, err = worker.PageBoxContext(runCtx, page)
			if err != nil {
				return rasterStreamPage{err: err}
			}
		}
		if !finite(box.W) || !finite(box.H) || box.W <= 0 || box.H <= 0 {
			box.W, box.H = 210, 297
		}
		var mem int64
		if pool != nil {
			mem = estimateRasterPageBytes(worker, page)
			if err := pool.acquire(runCtx, true, mem); err != nil {
				return rasterStreamPage{err: err}
			}
			defer pool.release(true, mem)
		}
		img, err := worker.RenderToImageContext(runCtx, page)
		if err != nil {
			return rasterStreamPage{err: err}
		}
		data, imgFmt, pw, ph, err := encodeRasterPageImageWithFormat(runCtx, img, format, mode, comp, dpi)
		img = nil
		if err != nil {
			return rasterStreamPage{err: err}
		}
		return rasterStreamPage{widthMM: box.W, heightMM: box.H, pixelW: pw, pixelH: ph, format: imgFmt, data: data}
	}
	totalWorkers := max(1, conversionWorkers(ctx))
	canParallel := len(pages) > 1 && totalWorkers > 1 && r.OnPageText == nil && rendererUsesDefaultBackends(r.backends)
	pageWorkers := 1
	innerWorkers := totalWorkers
	if canParallel {
		pageWorkers = min(len(pages), totalWorkers)
		if r.reader.doc != nil {
			indices := make([]int, len(pages))
			for i := range pages {
				indices[i] = i
			}
			pageWorkers, innerWorkers = planRasterParallelWorkersMode(ctx, r, r.reader.doc, indices, totalWorkers, pool, false)
		} else {
			innerWorkers = max(1, totalWorkers/pageWorkers)
		}
	}
	var forked []*Renderer
	if canParallel && pageWorkers > 1 {
		forked = make([]*Renderer, 0, pageWorkers)
		defer func() {
			for _, w := range forked {
				_ = w.Close()
			}
		}()
		for range pageWorkers {
			w, fErr := r.Fork(ctx)
			if fErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				break
			}
			w.transparentBackground = false
			w.contentMode = ContentModeVector
			w.dpi = dpi
			forked = append(forked, w)
		}
	}
	if len(forked) <= 1 {
		seqWorker := newDerivedRenderer(r, r.reader, true, true)
		defer seqWorker.Close()
		seqWorker.transparentBackground = false
		seqWorker.contentMode = ContentModeVector
		seqWorker.dpi = dpi
		seqCtx := withBatchRasterExport(ctx)
		for i, item := range pages {
			slot := renderOne(seqCtx, seqWorker, item)
			if slot.err != nil {
				return slot.err
			}
			if err := onPage(i, slot); err != nil {
				return err
			}
			slot.data = nil
			if progress != nil {
				if err := progress(i+1, len(pages)); err != nil {
					return err
				}
			}
		}
		return ctx.Err()
	}
	window := min(len(pages), len(forked)*2)
	tileWorkers := max(1, innerWorkers)
	pngWorkers := tileWorkers
	jpegWorkers := tileWorkers
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	workerCtx := withBatchRasterExport(withRenderWorkerQuota(runCtx, renderWorkerQuota{
		tileWorkers: tileWorkers,
		pngWorkers:  pngWorkers,
		jpegWorkers: jpegWorkers,
	}))
	jobs := make(chan int, window)
	slots := make([]chan rasterStreamPage, window)
	for k := range window {
		slots[k] = make(chan rasterStreamPage, 1)
	}
	var wg sync.WaitGroup
	activeWorkers := min(len(forked), window)
	for wi := range activeWorkers {
		worker := forked[wi]
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if runCtx.Err() != nil {
					slots[idx%window] <- rasterStreamPage{err: runCtx.Err()}
					continue
				}
				slots[idx%window] <- renderOne(workerCtx, worker, pages[idx])
			}
		}()
	}
	nextSend := 0
	for nextSend < window {
		jobs <- nextSend
		nextSend++
	}
	var closeJobsOnce sync.Once
	closeJobs := func() {
		closeJobsOnce.Do(func() { close(jobs) })
	}
	var loopErr error
	for i := range len(pages) {
		slot := <-slots[i%window]
		if slot.err != nil {
			loopErr = slot.err
			cancelRun()
			closeJobs()
			for k := i + 1; k < nextSend; k++ {
				<-slots[k%window]
			}
			break
		}
		if nextSend < len(pages) {
			jobs <- nextSend
			nextSend++
		}
		if err := onPage(i, slot); err != nil {
			slot.data = nil
			loopErr = err
			cancelRun()
			closeJobs()
			for k := i + 1; k < nextSend; k++ {
				<-slots[k%window]
			}
			break
		}
		slot.data = nil
		if progress != nil {
			if err := progress(i+1, len(pages)); err != nil {
				loopErr = err
				cancelRun()
				closeJobs()
				for k := i + 1; k < nextSend; k++ {
					<-slots[k%window]
				}
				break
			}
		}
	}
	closeJobs()
	wg.Wait()
	if loopErr != nil {
		return loopErr
	}
	return ctx.Err()
}

// collectRasterMappedOutlines 读取源OFD大纲树并映射到导出页列表的1基页码
// 入参: ctx 取消上下文, pages 待导出页面列表
// 返回: []OutlineInfo 重映射大纲, error 取消错误
func (r *Renderer) collectRasterMappedOutlines(ctx context.Context, pages []RenderDocumentPage) ([]OutlineInfo, error) {
	if r == nil || r.reader == nil {
		return nil, nil
	}
	srcOutlines, oErr := r.reader.OutlinesContext(ctx)
	if oErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	if len(srcOutlines) == 0 {
		return nil, nil
	}
	dstPageByID := make(map[string]int, len(pages))
	for i, item := range pages {
		pageID := item.Source.ID
		if pageID == "" && item.Content != nil {
			pageID = item.Content.ID
		}
		if key := editorResourceID(pageID); key != "" {
			if _, exists := dstPageByID[key]; !exists {
				dstPageByID[key] = i + 1
			}
		}
	}
	return remapOFDOutlinesByPageID(srcOutlines, dstPageByID), nil
}

// streamRasterPagesPDF 通过有界滑窗并发光栅化并逐页流式直出纯图PDF，保留DocInfo、Outlines、加密与压缩级别
// 入参: ctx 取消上下文, pages 页面列表, writer 输出流, progress 进度回调
// 返回: error 导出或取消错误
func (r *Renderer) streamRasterPagesPDF(ctx context.Context, pages []RenderDocumentPage, writer io.Writer, progress func(int, int) error) error {
	compressLevel := zlib.DefaultCompression
	if r.compression.Mode != CompressionUnchanged {
		compressLevel = zlib.BestCompression
	}
	var enc *pdfgo.EncryptionOptions
	if len(r.outputPassword) > 0 {
		pw := bytes.Clone(r.outputPassword)
		defer clear(pw)
		enc = &pdfgo.EncryptionOptions{UserPassword: pw, OwnerPassword: pw}
	}
	sw, err := pdfgo.NewStreamWriter(ctx, writer, pdfgo.StreamWriterOptions{PageCount: len(pages), CompressionLevel: compressLevel, Encryption: enc})
	if err != nil {
		return err
	}
	defer sw.Close()
	info, err := buildPDFInfoDict(r)
	if err != nil {
		return err
	}
	pageRefs := sw.PageRefs()
	streamComp := CompressionOptions{Mode: CompressionUnchanged}
	if r.compression.Mode == CompressionLossless {
		streamComp = CompressionOptions{Mode: CompressionLossless}
	}
	contentBuf := make([]byte, 0, 128)
	err = r.runRasterPageSlidingWindow(ctx, FormatPDF, pages, progress, func(i int, slot rasterStreamPage) error {
		encoded, eErr := encodeRasterPDFImageStream(ctx, slot, streamComp, compressLevel)
		if eErr != nil {
			return eErr
		}
		imgRef := sw.AllocRef()
		if len(encoded.SMaskData) > 0 {
			smaskRef := sw.AllocRef()
			encoded.Dict["SMask"] = smaskRef
			if wErr := sw.WritePreencodedStream(smaskRef, encoded.SMaskDict, encoded.SMaskData); wErr != nil {
				return wErr
			}
		}
		if wErr := sw.WritePreencodedStream(imgRef, encoded.Dict, encoded.Data); wErr != nil {
			return wErr
		}
		wPt := slot.widthMM * codecpdf.PtPerMM
		hPt := slot.heightMM * codecpdf.PtPerMM
		contentBuf = contentBuf[:0]
		contentBuf = append(contentBuf, "q "...)
		contentBuf = pdfgo.AppendNumber(contentBuf, wPt, 4)
		contentBuf = append(contentBuf, " 0 0 "...)
		contentBuf = pdfgo.AppendNumber(contentBuf, hPt, 4)
		contentBuf = append(contentBuf, " 0 0 cm /Im0 Do Q"...)
		contentRef := sw.AllocRef()
		if wErr := sw.WriteStream(contentRef, pdfgo.Dictionary{}, contentBuf, true); wErr != nil {
			return wErr
		}
		resRef := sw.AllocRef()
		if wErr := sw.WriteObject(resRef, pdfgo.Dictionary{
			"XObject": pdfgo.Dictionary{"Im0": imgRef},
		}); wErr != nil {
			return wErr
		}
		pageDict := pdfgo.Dictionary{
			"Type":      pdfgo.Name("Page"),
			"Parent":    sw.PageParent(i),
			"MediaBox":  pdfgo.Array{pdfgo.Integer(0), pdfgo.Integer(0), pdfgo.Real(wPt), pdfgo.Real(hPt)},
			"Resources": resRef,
			"Contents":  contentRef,
		}
		return sw.WriteObject(pageRefs[i], pageDict)
	})
	if err != nil {
		return err
	}
	catalog := make(pdfgo.Dictionary)
	if !r.printing {
		mappedOutlines, oErr := r.collectRasterMappedOutlines(ctx, pages)
		if oErr != nil {
			return oErr
		}
		if len(mappedOutlines) > 0 {
			var navItems []codecpdf.NavOutline
			var walk func(items []OutlineInfo, level int)
			walk = func(items []OutlineInfo, level int) {
				for _, item := range items {
					var actions []pdfgo.NavigationAction
					if item.Page >= 1 && item.Page <= len(pageRefs) {
						actions = []pdfgo.NavigationAction{{
							Destination: &pdfgo.Destination{
								Page: pageRefs[item.Page-1],
								Mode: pdfgo.Name("Fit"),
							},
						}}
					}
					navItems = append(navItems, codecpdf.NavOutline{
						Title:     item.Title,
						Level:     level,
						Collapsed: !item.Expanded,
						Actions:   actions,
					})
					if len(item.Children) > 0 {
						walk(item.Children, level+1)
					}
				}
			}
			walk(mappedOutlines, 0)
			if len(navItems) > 0 {
				navWriter := codecpdf.NewNavWriter(sw)
				outlineRef, ok, wErr := navWriter.WriteOutlines(ctx, navItems)
				if wErr != nil {
					return wErr
				}
				if ok {
					catalog["Outlines"] = outlineRef
				}
			}
		}
	}
	return sw.Finish(catalog, info)
}

// streamRasterPagesXPS 通过有界滑窗并发光栅化并逐页流式直出纯图XPS或OpenXPS，保留DocInfo、Outlines与压缩级别
// 入参: ctx 取消上下文, format 目标格式(xps或oxps), pages 页面列表, writer 输出流, progress 进度回调
// 返回: error 导出或取消错误
func (r *Renderer) streamRasterPagesXPS(ctx context.Context, format string, pages []RenderDocumentPage, writer io.Writer, progress func(int, int) error) error {
	xpsFormat, err := codecxps.OutputFormat(format)
	if err != nil {
		return err
	}
	swOpts := xpsStreamWriteOptions(r.compression, false)
	sw, err := xpsgo.NewStreamWriter(ctx, writer, xpsFormat, &swOpts)
	if err != nil {
		return err
	}
	swClosed := false
	defer func() {
		if !swClosed {
			abortedCtx, cancelAbort := context.WithCancel(context.Background())
			cancelAbort()
			_ = sw.Close(abortedCtx)
		}
	}()
	session := newXPSStreamSession(ctx, sw, r, r.compression)
	defer session.close()
	docIdx, err := sw.BeginDocument(ctx)
	if err != nil {
		return err
	}
	docPart, _ := sw.DocumentPart(docIdx)
	var mappedOutlines []OutlineInfo
	anchorByPage := make(map[int]string)
	if !r.printing {
		mappedOutlines, err = r.collectRasterMappedOutlines(ctx, pages)
		if err != nil {
			return err
		}
		var collectAnchors func(items []OutlineInfo)
		collectAnchors = func(items []OutlineInfo) {
			for _, item := range items {
				if item.Page >= 1 && item.Page <= len(pages) {
					idx := item.Page - 1
					if _, exists := anchorByPage[idx]; !exists {
						anchorByPage[idx] = fmt.Sprintf("OFD_P%d", item.Page)
					}
				}
				if len(item.Children) > 0 {
					collectAnchors(item.Children)
				}
			}
		}
		collectAnchors(mappedOutlines)
	}
	docBase := ""
	if slash := strings.LastIndexByte(docPart, '/'); slash >= 0 {
		docBase = docPart[:slash+1]
	}
	pathGB := xpsgo.NewGeometryBuilder(xpsgo.GeometryNonZero)
	err = r.runRasterPageSlidingWindow(ctx, format, pages, progress, func(i int, slot rasterStreamPage) error {
		uri, addErr := sw.AddImageWithOptions(ctx, slot.data, &xpsgo.AddImageOptions{Deduplicate: false})
		if addErr != nil {
			return addErr
		}
		vbW, vbH, ok := xpsRawImageViewbox(slot.data, slot.pixelW, slot.pixelH)
		if !ok {
			vbW, vbH = float64(slot.pixelW), float64(slot.pixelH)
		}
		w96 := slot.widthMM * codecxps.UnitPerMM
		h96 := slot.heightMM * codecxps.UnitPerMM
		pagePart := fmt.Sprintf("/Documents/%d/Pages/%d.fpage", docIdx+1, i+1)
		if docBase != "" {
			pagePart = fmt.Sprintf("%sPages/%d.fpage", docBase, i+1)
		}
		var pageOpts *xpsgo.DirectPageOptions
		if anchor := anchorByPage[i]; anchor != "" {
			pageOpts = &xpsgo.DirectPageOptions{Name: anchor, LinkTargets: []string{anchor}}
		}
		builder, bErr := sw.NewDirectPageBuilder(pagePart, w96, h96, "zh-CN", pageOpts)
		if bErr != nil {
			return bErr
		}
		defer builder.Close()
		geo, gErr := pathGB.Reset(xpsgo.GeometryNonZero).Rect(xpsgo.Rect{Width: w96, Height: h96}).View()
		if gErr != nil {
			return gErr
		}
		opts := &xpsgo.DirectPathOptions{
			Fill: xpsgo.ImageDirectBrush(uri, xpsgo.Rect{Width: vbW, Height: vbH}, xpsgo.Rect{Width: w96, Height: h96}),
		}
		if wErr := builder.WritePathDirect(geo, opts); wErr != nil {
			return wErr
		}
		prepared, pErr := builder.FinishPreparedPage(ctx)
		if pErr != nil {
			return pErr
		}
		_, addPageErr := sw.AddPreparedPage(ctx, prepared)
		return addPageErr
	})
	if err != nil {
		return err
	}
	if !r.printing {
		if len(mappedOutlines) > 0 && docPart != "" {
			var entries []xpsgo.OutlineEntry
			var walk func(items []OutlineInfo, level int32)
			walk = func(items []OutlineInfo, level int32) {
				for _, item := range items {
					if item.Page >= 1 && item.Page <= len(pages) {
						idx := item.Page - 1
						anchor := anchorByPage[idx]
						desc := strings.TrimSpace(sanitizeXMLString(item.Title))
						if desc == "" {
							desc = fmt.Sprintf("Page %d", item.Page)
						}
						entries = append(entries, xpsgo.OutlineEntry{
							Level:       level,
							Target:      fmt.Sprintf("%s#%s", docPart, anchor),
							Description: desc,
						})
					}
					if len(item.Children) > 0 {
						walk(item.Children, level+1)
					}
				}
			}
			walk(mappedOutlines, 1)
			if len(entries) > 0 {
				if err := sw.SetDocumentStructure(ctx, docIdx, &xpsgo.DocumentStructure{
					Outline: &xpsgo.DocumentOutline{Language: "zh-CN", Entries: entries},
				}); err != nil {
					return err
				}
			}
		}
		if err := session.writeMetadata(ctx, r); err != nil {
			return err
		}
	}
	swClosed = true
	return sw.Close(ctx)
}

// streamRasterPagesOFDPlain 通过有界滑窗并发光栅化并逐页流式写出明文纯图OFD ZIP，单页写完即释放像素与编码缓冲
// 入参: ctx 取消上下文, pages 页面列表, writer 目标输出流, storeOnly 是否仅存储不压缩, progress 进度回调
// 返回: error 导出或取消错误
func (r *Renderer) streamRasterPagesOFDPlain(ctx context.Context, pages []RenderDocumentPage, writer io.Writer, storeOnly bool, progress func(int, int) error) error {
	zw := zip.NewWriter(writer)
	xmlMethod := zip.Deflate
	if storeOnly {
		xmlMethod = zip.Store
	}
	nextID := uint64(1)
	allocID := func() string {
		id := strconv.FormatUint(nextID, 10)
		nextID++
		return id
	}
	var docPages []Page
	var multiMedias []MultiMedia
	var firstW, firstH float64
	xmlBuf := make([]byte, 0, 512)
	err := r.runRasterPageSlidingWindow(ctx, FormatOFD, pages, progress, func(i int, slot rasterStreamPage) error {
		if i == 0 {
			firstW, firstH = slot.widthMM, slot.heightMM
		}
		ext, mediaFmt := ".png", "PNG"
		switch slot.format {
		case "jpg":
			ext, mediaFmt = ".jpg", "JPG"
		case "jb2":
			ext, mediaFmt = ".jb2", "JBIG2"
		}
		resID := allocID()
		pageID := allocID()
		layerID := allocID()
		imgObjID := allocID()
		mediaFile := fmt.Sprintf("image_%d%s", i+1, ext)
		if wErr := writeStreamOFDZipEntry(zw, "Doc_0/Res/"+mediaFile, zip.Store, slot.data); wErr != nil {
			return wErr
		}
		wStr := ofdNumber(slot.widthMM)
		hStr := ofdNumber(slot.heightMM)
		xmlBuf = xmlBuf[:0]
		xmlBuf = append(xmlBuf, xml.Header...)
		xmlBuf = append(xmlBuf, `<ofd:Page xmlns:ofd="http://www.ofdspec.org/2016">`...)
		if slot.widthMM != firstW || slot.heightMM != firstH {
			xmlBuf = append(xmlBuf, `<ofd:Area><ofd:PhysicalBox>0 0 `...)
			xmlBuf = append(xmlBuf, wStr...)
			xmlBuf = append(xmlBuf, ' ')
			xmlBuf = append(xmlBuf, hStr...)
			xmlBuf = append(xmlBuf, `</ofd:PhysicalBox></ofd:Area>`...)
		}
		xmlBuf = append(xmlBuf, `<ofd:Content><ofd:Layer ID="`...)
		xmlBuf = append(xmlBuf, layerID...)
		xmlBuf = append(xmlBuf, `"><ofd:ImageObject ID="`...)
		xmlBuf = append(xmlBuf, imgObjID...)
		xmlBuf = append(xmlBuf, `" Boundary="0 0 `...)
		xmlBuf = append(xmlBuf, wStr...)
		xmlBuf = append(xmlBuf, ' ')
		xmlBuf = append(xmlBuf, hStr...)
		xmlBuf = append(xmlBuf, `" CTM="`...)
		xmlBuf = append(xmlBuf, wStr...)
		xmlBuf = append(xmlBuf, ` 0 0 `...)
		xmlBuf = append(xmlBuf, hStr...)
		xmlBuf = append(xmlBuf, ` 0 0" ResourceID="`...)
		xmlBuf = append(xmlBuf, resID...)
		xmlBuf = append(xmlBuf, `"/></ofd:Layer></ofd:Content></ofd:Page>`...)
		pageLoc := fmt.Sprintf("Pages/Page_%d/Content.xml", i)
		if wErr := writeStreamOFDZipEntry(zw, "Doc_0/"+pageLoc, xmlMethod, xmlBuf); wErr != nil {
			return wErr
		}
		docPages = append(docPages, Page{ID: pageID, BaseLoc: pageLoc})
		multiMedias = append(multiMedias, MultiMedia{ID: resID, Type: "Image", Format: mediaFmt, MediaFile: mediaFile})
		return nil
	})
	if err != nil {
		_ = zw.Close()
		return err
	}
	if firstW <= 0 || firstH <= 0 {
		firstW, firstH = 210, 297
	}
	var docInfo DocInfo
	if r.reader != nil {
		if info, infoErr := r.reader.DocInfo(); infoErr == nil && info != nil {
			docInfo = *info
		}
	}
	if docInfo.DocID == "" {
		var rawID [16]byte
		_, _ = rand.Read(rawID[:])
		rawID[6] = rawID[6]&0x0f | 0x40
		rawID[8] = rawID[8]&0x3f | 0x80
		docInfo.DocID = hex.EncodeToString(rawID[:])
	}
	if docInfo.CreationDate == "" {
		docInfo.CreationDate = time.Now().Format("2006-01-02")
	}
	docInfo.Creator = ofdCreator
	mappedOutlines, oErr := r.collectRasterMappedOutlines(ctx, pages)
	if oErr != nil {
		_ = zw.Close()
		return oErr
	}
	resImages := make([]editorResource, len(multiMedias))
	for i := range multiMedias {
		resImages[i] = editorResource{image: &multiMedias[i]}
	}
	docResXML, err := encodeOFDXMLContext(ctx, func(x *ofdXML) {
		x.resources(nil, resImages, nil)
	})
	if err != nil {
		_ = zw.Close()
		return err
	}
	if err := writeStreamOFDZipEntry(zw, "Doc_0/DocumentRes.xml", xmlMethod, docResXML); err != nil {
		_ = zw.Close()
		return err
	}
	var writeOutlineItems func(x *ofdXML, items []OutlineInfo)
	writeOutlineItems = func(x *ofdXML, items []OutlineInfo) {
		for _, item := range items {
			var attrs ofdAttrs
			attrs.add("Title", item.Title)
			if !item.Expanded {
				attrs.add("Expanded", "false")
			}
			x.start("OutlineElem", attrs)
			if item.Page >= 1 && item.Page <= len(docPages) {
				x.start("Actions", nil)
				x.start("Action", ofdAttrs{{Name: xml.Name{Local: "Event"}, Value: "CLICK"}})
				x.start("Goto", nil)
				x.start("Dest", ofdAttrs{{Name: xml.Name{Local: "Type"}, Value: "Fit"}, {Name: xml.Name{Local: "PageID"}, Value: docPages[item.Page-1].ID}})
				x.end("Dest")
				x.end("Goto")
				x.end("Action")
				x.end("Actions")
			}
			if len(item.Children) > 0 {
				writeOutlineItems(x, item.Children)
			}
			x.end("OutlineElem")
		}
	}
	docXML, err := encodeOFDXMLContext(ctx, func(x *ofdXML) {
		x.root("Document", nil)
		x.start("CommonData", nil)
		x.text("MaxUnitID", formatUnitID(nextID))
		x.pageArea("PageArea", PageArea{PhysicalBox: fmt.Sprintf("0 0 %s %s", ofdNumber(firstW), ofdNumber(firstH))})
		if len(resImages) != 0 {
			x.text("DocumentRes", "DocumentRes.xml")
		}
		x.end("CommonData")
		x.start("Pages", nil)
		for _, pg := range docPages {
			var attrs ofdAttrs
			attrs.add("ID", pg.ID)
			attrs.add("BaseLoc", pg.BaseLoc)
			x.start("Page", attrs)
			x.end("Page")
		}
		x.end("Pages")
		if len(mappedOutlines) > 0 {
			x.start("Outlines", nil)
			writeOutlineItems(x, mappedOutlines)
			x.end("Outlines")
		}
		x.end("Document")
	})
	if err != nil {
		_ = zw.Close()
		return err
	}
	if err := writeStreamOFDZipEntry(zw, "Doc_0/Document.xml", xmlMethod, docXML); err != nil {
		_ = zw.Close()
		return err
	}
	ofdXML, err := encodeOFDXMLContext(ctx, func(x *ofdXML) {
		x.root("OFD", ofdAttrs{{Name: xml.Name{Local: "Version"}, Value: "1.0"}, {Name: xml.Name{Local: "DocType"}, Value: "OFD"}})
		x.start("DocBody", nil)
		x.start("DocInfo", nil)
		for _, field := range [][2]string{
			{"DocID", docInfo.DocID}, {"Title", docInfo.Title}, {"Author", docInfo.Author},
			{"Subject", docInfo.Subject}, {"Abstract", docInfo.Abstract},
			{"CreationDate", docInfo.CreationDate}, {"ModDate", docInfo.ModDate},
			{"DocUsage", docInfo.DocUsage}, {"Cover", docInfo.Cover},
		} {
			if field[1] != "" {
				x.text(field[0], field[1])
			}
		}
		if len(docInfo.Keywords) != 0 {
			x.start("Keywords", nil)
			for _, kw := range docInfo.Keywords {
				x.text("Keyword", kw)
			}
			x.end("Keywords")
		}
		for _, field := range [][2]string{{"Creator", docInfo.Creator}, {"CreatorVersion", docInfo.CreatorVersion}} {
			if field[1] != "" {
				x.text(field[0], field[1])
			}
		}
		if docInfo.CustomDatas != nil && len(docInfo.CustomDatas.CustomData) != 0 {
			x.start("CustomDatas", nil)
			for _, item := range docInfo.CustomDatas.CustomData {
				x.start("CustomData", ofdAttrs{{Name: xml.Name{Local: "Name"}, Value: item.Name}})
				x.token(xml.CharData(item.Value))
				x.end("CustomData")
			}
			x.end("CustomDatas")
		}
		x.end("DocInfo")
		x.text("DocRoot", "Doc_0/Document.xml")
		x.end("DocBody")
		x.end("OFD")
	})
	if err != nil {
		_ = zw.Close()
		return err
	}
	if err := writeStreamOFDZipEntry(zw, "OFD.xml", xmlMethod, ofdXML); err != nil {
		_ = zw.Close()
		return err
	}
	return zw.Close()
}

// streamRasterPagesOFD 通过有界滑窗并发光栅化并流式写出纯图OFD，支持口令加密与溢盘低内存保护
// 入参: ctx 取消上下文, pages 页面列表, writer 目标输出流, password 可选输出口令, progress 进度回调
// 返回: error 导出或取消错误
func (r *Renderer) streamRasterPagesOFD(ctx context.Context, pages []RenderDocumentPage, writer io.Writer, password []byte, progress func(int, int) error) error {
	if len(password) == 0 {
		return r.streamRasterPagesOFDPlain(ctx, pages, writer, false, progress)
	}
	encOpts := EncryptionOptions{Password: password, Runtime: r.runtime()}
	if err := validateEncryptionOptions(encOpts); err != nil {
		return err
	}
	limit := r.runtime().snapshotSpillLimit()
	plain := editorSnapshotBuffer{spillLimit: limit, encryptSpill: true}
	defer func() { _ = plain.Close() }()
	if err := r.streamRasterPagesOFDPlain(ctx, pages, &plain, true, progress); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var readerOpts []ReaderOption
	if rt := r.runtime(); rt != nil {
		readerOpts = append(readerOpts, WithRuntime(rt))
	}
	plainReader, err := NewReaderContext(ctx, &Input{reader: &plain, size: plain.size}, readerOpts...)
	if err != nil {
		return err
	}
	defer plainReader.Close()
	_, err = encryptPackageToWriter(ctx, writer, plainReader, encOpts, nil)
	return err
}

// renderRasterDocumentPagesContext 将页面集合按内容形态通过有界滑窗并发光栅化并直接流式写出为OFD、PDF、XPS或OpenXPS
// 入参: ctx 取消上下文, format 目标文档格式, pages 待导出页面列表, writer 输出流, progress 页面进度回调
// 返回: error 渲染、封装或取消错误
func (r *Renderer) renderRasterDocumentPagesContext(ctx context.Context, format string, pages []RenderDocumentPage, writer io.Writer, progress func(int, int) error) error {
	if r.contentMode == ContentModeVector || r.contentMode > ContentModeMono {
		return fmt.Errorf("invalid content mode %d", r.contentMode)
	}
	if !formatSupportsContentMode(format) {
		return fmt.Errorf("content mode requires OFD, PDF, XPS or OXPS output")
	}
	switch format {
	case FormatOFD:
		ofdOutPwd, pwdErr := r.resolveOFDOutputPassword(ctx)
		if pwdErr != nil {
			return pwdErr
		}
		defer clear(ofdOutPwd)
		return r.streamRasterPagesOFD(ctx, pages, writer, ofdOutPwd, progress)
	case FormatPDF:
		return r.streamRasterPagesPDF(ctx, pages, writer, progress)
	case FormatXPS, FormatOXPS:
		return r.streamRasterPagesXPS(ctx, format, pages, writer, progress)
	default:
		return fmt.Errorf("unsupported output format %s", format)
	}
}

// buildRasterDocumentEditorContext 逐页并发光栅化并按原物理尺寸组装为纯图OFD编辑器，批处理回收像素缓冲控制峰值内存
// 入参: ctx 取消上下文, format 目标文档格式, pages 待导出页面列表, progress 页面进度回调
// 返回: *Editor 仅含整页位图的文档编辑器, error 渲染或取消错误
func (r *Renderer) buildRasterDocumentEditorContext(ctx context.Context, format string, pages []RenderDocumentPage, progress func(int, int) error) (*Editor, error) {
	if r == nil || r.reader == nil {
		return nil, fmt.Errorf("reader is nil")
	}
	if len(pages) == 0 {
		return nil, fmt.Errorf("no pages found")
	}
	if progress != nil {
		if err := progress(0, len(pages)); err != nil {
			return nil, err
		}
	}
	dpi := r.dpi
	if !finite(dpi) || dpi <= 0 {
		dpi = 300
	}
	mode := r.contentMode
	comp := r.compression
	if comp.Mode == CompressionLossy {
		if maxDPI := float64(comp.ImageDPI()); maxDPI > 0 && dpi > maxDPI {
			dpi = maxDPI
		}
	}
	pool, _ := ctx.Value(conversionPoolKey{}).(*ConversionPool)
	ed := NewEditor()
	ok := false
	defer func() {
		if !ok {
			_ = ed.Close()
		}
	}()
	if r.reader.runtime != nil {
		ed.SetRuntime(r.reader.runtime)
	}
	if info, infoErr := r.reader.DocInfo(); infoErr == nil && info != nil {
		ed.SetInfo(*info)
	}
	ed.SetCompatibility(r.compatibility)
	ed.SetRenderBackends(r.Backends())
	type rasterDocPage struct {
		widthMM  float64
		heightMM float64
		data     []byte
	}
	renderOne := func(runCtx context.Context, worker *Renderer, item RenderDocumentPage) (rasterDocPage, error) {
		if err := runCtx.Err(); err != nil {
			return rasterDocPage{}, err
		}
		page, err := item.ReadContent(runCtx, worker.reader)
		if err != nil {
			return rasterDocPage{}, err
		}
		box := item.Box
		if !finite(box.W) || !finite(box.H) || box.W <= 0 || box.H <= 0 {
			var err error
			box, err = worker.PageBoxContext(runCtx, page)
			if err != nil {
				return rasterDocPage{}, err
			}
		}
		if !finite(box.W) || !finite(box.H) || box.W <= 0 || box.H <= 0 {
			box.W, box.H = 210, 297
		}
		var mem int64
		if pool != nil {
			mem = estimateRasterPageBytes(worker, page)
			if err := pool.acquire(runCtx, true, mem); err != nil {
				return rasterDocPage{}, err
			}
			defer pool.release(true, mem)
		}
		img, err := worker.RenderToImageContext(runCtx, page)
		if err != nil {
			return rasterDocPage{}, err
		}
		data, err := encodeRasterPageImage(runCtx, img, format, mode, comp, dpi)
		if err != nil {
			return rasterDocPage{}, err
		}
		return rasterDocPage{widthMM: box.W, heightMM: box.H, data: data}, nil
	}
	appendPage := func(slot rasterDocPage, done int) error {
		resID, err := ed.AddImageContext(ctx, slot.data)
		if err != nil {
			return err
		}
		pageIdx, err := ed.AddPage(slot.widthMM, slot.heightMM)
		if err != nil {
			return err
		}
		ctm := MatrixFromValues([6]float64{slot.widthMM, 0, 0, slot.heightMM, 0, 0})
		if _, err := ed.AddObject(pageIdx, GraphicObject{
			Type: "ImageObject",
			ImageObject: &ImageObject{
				ResourceID: resID,
				Boundary:   fmt.Sprintf("0 0 %s %s", ofdNumber(slot.widthMM), ofdNumber(slot.heightMM)),
				CTM:        ctm.String(),
			},
		}); err != nil {
			return err
		}
		if progress != nil {
			return progress(done, len(pages))
		}
		return ctx.Err()
	}
	totalWorkers := max(1, conversionWorkers(ctx))
	canParallel := len(pages) > 1 && totalWorkers > 1 && r.OnPageText == nil && rendererUsesDefaultBackends(r.backends)
	pageWorkers := 1
	innerWorkers := totalWorkers
	if canParallel {
		pageWorkers = min(len(pages), totalWorkers)
		if r.reader.doc != nil {
			indices := make([]int, len(pages))
			for i := range pages {
				indices[i] = i
			}
			pageWorkers, innerWorkers = planRasterParallelWorkersMode(ctx, r, r.reader.doc, indices, totalWorkers, pool, false)
		} else {
			innerWorkers = max(1, totalWorkers/pageWorkers)
		}
	}
	var forked []*Renderer
	if canParallel && pageWorkers > 1 {
		forked = make([]*Renderer, 0, pageWorkers)
		defer func() {
			for _, w := range forked {
				_ = w.Close()
			}
		}()
		for range pageWorkers {
			w, fErr := r.Fork(ctx)
			if fErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, ctxErr
				}
				break
			}
			w.transparentBackground = false
			w.contentMode = ContentModeVector
			w.dpi = dpi
			forked = append(forked, w)
		}
	}
	applySourceOutlines := func() error {
		srcOutlines, oErr := r.reader.OutlinesContext(ctx)
		if oErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return nil
		}
		if len(srcOutlines) == 0 {
			return nil
		}
		dstPageByID := make(map[string]int, len(pages))
		for i, item := range pages {
			pageID := item.Source.ID
			if pageID == "" && item.Content != nil {
				pageID = item.Content.ID
			}
			if key := editorResourceID(pageID); key != "" {
				if _, exists := dstPageByID[key]; !exists {
					dstPageByID[key] = i + 1
				}
			}
		}
		if mapped := remapOFDOutlinesByPageID(srcOutlines, dstPageByID); len(mapped) > 0 {
			return ed.SetOutlines(mapped)
		}
		return nil
	}
	if len(forked) <= 1 {
		seqWorker := newDerivedRenderer(r, r.reader, true, true)
		defer seqWorker.Close()
		seqWorker.transparentBackground = false
		seqWorker.contentMode = ContentModeVector
		seqWorker.dpi = dpi
		seqCtx := withBatchRasterExport(ctx)
		for i, item := range pages {
			slot, err := renderOne(seqCtx, seqWorker, item)
			if err != nil {
				return nil, err
			}
			if err := appendPage(slot, i+1); err != nil {
				return nil, err
			}
		}
		if err := applySourceOutlines(); err != nil {
			return nil, err
		}
		ok = true
		return ed, nil
	}
	tileWorkers := max(1, innerWorkers)
	encodeWorkers := tileWorkers
	batchSize := len(forked) + 1
	for start := 0; start < len(pages); start += batchSize {
		end := min(start+batchSize, len(pages))
		batch := pages[start:end]
		slots := make([]rasterDocPage, len(batch))
		batchCtx, cancelBatch := context.WithCancel(ctx)
		workerCtx := withBatchRasterExport(withRenderWorkerQuota(batchCtx, renderWorkerQuota{
			tileWorkers: tileWorkers,
			pngWorkers:  encodeWorkers,
			jpegWorkers: encodeWorkers,
		}))
		var nextIdx atomic.Int64
		var errMu sync.Mutex
		var firstErr error
		var wg sync.WaitGroup
		activeWorkers := min(len(forked), len(batch))
		for wi := range activeWorkers {
			worker := forked[wi]
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					idx := int(nextIdx.Add(1) - 1)
					if idx >= len(batch) || batchCtx.Err() != nil {
						return
					}
					slot, err := renderOne(workerCtx, worker, batch[idx])
					if err != nil {
						errMu.Lock()
						if firstErr == nil {
							firstErr = err
							cancelBatch()
						}
						errMu.Unlock()
						return
					}
					slots[idx] = slot
				}
			}()
		}
		wg.Wait()
		cancelBatch()
		if firstErr != nil {
			return nil, firstErr
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for k := range slots {
			if err := appendPage(slots[k], start+k+1); err != nil {
				return nil, err
			}
			slots[k].data = nil
		}
	}
	if err := applySourceOutlines(); err != nil {
		return nil, err
	}
	ok = true
	return ed, nil
}

// close 归还工作Goroutine独占复用的页面渲染器与zlib压缩器至对应对象池
func (w *pdfExportWorker) close() {
	if w == nil {
		return
	}
	if w.pdfOut != nil && w.session != nil {
		w.session.releasePageRenderer(w.pdfOut)
		w.pdfOut = nil
	}
	if w.zw != nil {
		gfxgo.ReleaseZlibWriter(w.zw)
		w.zw = nil
	}
}
