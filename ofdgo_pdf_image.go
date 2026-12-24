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
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/adler32"
	"image"
	"image/color"
	"io"
	"math"
	"strings"
	"sync"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/jbig2"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	"github.com/xiaoqidun/pdfgo"
)

// PDF原生有损照片防膨胀JPEG编码与超大图像降采样护栏参数
const (
	pdfPhotoJPEGQuality     = 92
	pdfPhotoMinPixels       = 65536
	pdfJPEGMinPixels        = 1024
	pdfMaxSafeImagePixels   = 32 << 20
	pdfGuardTargetPixels    = 16 << 20
	pdfExtremeDPIPixels     = 16 << 20
	pdfExtremeDPIThreshold  = 1200.0
	pdfGuardMinDPI          = 600.0
	pdfSharedImageMaxBudget = 32 << 20
)

// pdfSharedPNGEncoder 复用并发安全的紧凑PNG编码器，避免重复分配DEFLATE与条带缓冲
var pdfSharedPNGEncoder = gfxgo.NewPNGEncoder()

// pdfCMYKRowPool 复用CMYK快速无损TIFF的行差分缓冲，降低大图峰值分配
var pdfCMYKRowPool sync.Pool

// pdfEncodeBufPool 跨图像编码复用4MB以内的临时字节缓冲以消除反复扩容分配
var pdfEncodeBufPool = sync.Pool{
	New: func() any { return new(bytes.Buffer) },
}

// pdfImageStats 保存单遍像素扫描提取的不透明度、二值性、灰度与色彩数特性
type pdfImageStats struct {
	opaque     bool
	binary     bool
	gray       bool
	manyColors bool
}

// pdfImageValueBudget 限制无间接依赖小图像元数据检查的节点与字节预算
type pdfImageValueBudget struct {
	nodes int
	bytes int
}

// pdfCMYKTIFFLayout 保存快速CMYK无损TIFF的IFD骨架与数据段偏移
type pdfCMYKTIFFLayout struct {
	entries         [][4]uint32
	bitsOffset      uint64
	stripOffsetsPos uint64
	stripCountsPos  uint64
	profileOffset   uint64
	dataOffset      uint64
	bitsIdx         int
	offsetsIdx      int
	countsIdx       int
	profileIdx      int
}

// pdfImageKey 区分图像引用或流、渲染意图、原生输出空间、模板填充色及采样尺寸
type pdfImageKey struct {
	ref     pdfgo.Reference
	stream  *pdfgo.Stream
	intent  pdfgo.Name
	process pdfgo.Name
	tint    color.NRGBA64
	size    image.Point
}

// pdfImageResource 保存图像的有效颜色空间及对应资源，避免跨资源重映射复用
type pdfImageResource struct {
	space pdfgo.Object
	id    string
}

// pdfImageContentKey 区分资源指纹、128位编码指纹、字节长度、渲染意图、原生输出空间、模板填充色及有损采样尺寸
type pdfImageContentKey struct {
	resourceKey string
	data        [16]byte
	dataLen     int
	intent      pdfgo.Name
	process     pdfgo.Name
	tint        color.NRGBA64
	size        image.Point
}

// pdfImageContent 保存图像资源指纹或无间接依赖源图像及已注册编号
type pdfImageContent struct {
	resourceKey string
	source      *pdfgo.Image
	id          string
}

// pdfSharedImageEntry 保存跨工作协程去重编码的单张图像结果及有界LRU状态
type pdfSharedImageEntry struct {
	key       pdfImageKey
	space     pdfgo.Object
	done      chan struct{}
	data      []byte
	size      image.Point
	format    string
	checksum  [32]byte
	prepared  bool
	optimized bool
	err       error
	cost      int
	elem      *list.Element
}

// pdfSharedCompKey 按间接引用与解码基础参数定位跨工作协程共享的已解码图像分量
type pdfSharedCompKey struct {
	ref     pdfgo.Reference
	w, h    int
	bpc     int
	imgMask bool
	intent  pdfgo.Name
	strict  bool
}

// pdfSharedCompEntry 保存跨工作协程去重解码的单张只读ImageComponents结果及有界LRU状态
type pdfSharedCompEntry struct {
	key        pdfSharedCompKey
	colorSpace pdfgo.Object
	decode     pdfgo.Array
	mask       pdfgo.Object
	softMask   pdfgo.Object
	done       chan struct{}
	comp       *pdfgo.ImageComponents
	err        error
	cost       int
	elem       *list.Element
}

// pdfSharedImageCache 在多核并发转换期间按流与参数去重编解码图像，并受Runtime内存预算有界LRU控制
type pdfSharedImageCache struct {
	mu          sync.Mutex
	runtime     *Runtime
	limit       int
	used        int
	refCounts   map[pdfgo.Reference]int
	entries     map[pdfImageKey][]*pdfSharedImageEntry
	order       list.List
	compEntries map[pdfSharedCompKey][]*pdfSharedCompEntry
	compOrder   list.List
	compUsed    int
}

// acquirePDFEncodeBuf 从有界缓冲池借用已清空的图像编码字节缓冲
// 返回: *bytes.Buffer 可复用字节缓冲
func acquirePDFEncodeBuf() *bytes.Buffer {
	buf := pdfEncodeBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

// releasePDFEncodeBuf 归还图像编码字节缓冲至池中，超过4MB上限的缓冲直接丢弃以防滞留峰值内存
// 入参: buf 待归还字节缓冲
func releasePDFEncodeBuf(buf *bytes.Buffer) {
	if buf == nil || buf.Cap() > 4<<20 {
		return
	}
	buf.Reset()
	pdfEncodeBufPool.Put(buf)
}

// newPDFSharedImageCacheWithRuntime 创建接入Runtime内存预算的跨工作协程有界LRU图像编码缓存
// 入参: rt 共享运行时策略，可为nil
// 返回: *pdfSharedImageCache 并发安全的图像编码缓存
func newPDFSharedImageCacheWithRuntime(rt *Runtime) *pdfSharedImageCache {
	limit := pdfSharedImageMaxBudget
	if rt != nil {
		budget := min(rt.options.CacheBytes, int64(int(^uint(0)>>1)-1))
		if budget <= 0 {
			limit = 0
		} else if budget < int64(limit) {
			limit = int(budget)
		} else if budget > defaultCacheBytes {
			scaled := float64(limit) * (float64(budget) / defaultCacheBytes)
			if scaled < float64(budget) {
				limit = int(scaled)
			} else {
				limit = int(budget)
			}
		}
	}
	return &pdfSharedImageCache{runtime: rt, limit: limit, entries: make(map[pdfImageKey][]*pdfSharedImageEntry)}
}

// pdfSoftMaskAllOpaque 快速检测8位及以下灰度软遮罩是否所有像素均为完全不透明，遇任意非不透明像素立即早停
// 入参: ctx 取消Context, smask 分离提取的软遮罩图像
// 返回: bool 是否全不透明, error 取消错误
func pdfSoftMaskAllOpaque(ctx context.Context, smask *pdfgo.Image) (bool, error) {
	if smask == nil || smask.ImageMask || smask.BitsPerComponent > 8 || smask.Width <= 0 || smask.Height <= 0 {
		return false, ctx.Err()
	}
	if uint64(smask.Width)*uint64(smask.Height) > pdfMaxSafeImagePixels {
		return false, ctx.Err()
	}
	decoded, err := smask.DecodeImageContext(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, nil
	}
	b := decoded.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return false, ctx.Err()
	}
	switch src := decoded.(type) {
	case *image.Gray:
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			off := src.PixOffset(b.Min.X, b.Min.Y+y)
			for _, v := range src.Pix[off : off+w] {
				if v != 255 {
					return false, nil
				}
			}
		}
		return true, nil
	case *image.NRGBA:
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			off := src.PixOffset(b.Min.X, b.Min.Y+y)
			row := src.Pix[off : off+w*4]
			for x := 0; x < len(row); x += 4 {
				if row[x] != 255 {
					return false, nil
				}
			}
		}
		return true, nil
	case *image.RGBA:
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			off := src.PixOffset(b.Min.X, b.Min.Y+y)
			row := src.Pix[off : off+w*4]
			for x := 0; x < len(row); x += 4 {
				if row[x] != 255 {
					return false, nil
				}
			}
		}
		return true, nil
	default:
		for y := b.Min.Y; y < b.Max.Y; y++ {
			if (y-b.Min.Y)&63 == 0 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			for x := b.Min.X; x < b.Max.X; x++ {
				r, _, _, _ := decoded.At(x, y).RGBA()
				if r != 0xffff {
					return false, nil
				}
			}
		}
		return true, nil
	}
}

// pdfDowncastNRGBA8 将16位非预乘图像精确四舍五入降为8位NRGBA，避免8位源图经色彩转换后膨胀为64bpp PNG或拖慢JPEG编码
// 入参: ctx 取消Context, img 已解码图像
// 返回: image.Image 8位图像或原图像, error 取消错误
func pdfDowncastNRGBA8(ctx context.Context, img image.Image) (image.Image, error) {
	src, ok := img.(*image.NRGBA64)
	if !ok {
		return img, ctx.Err()
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return img, ctx.Err()
	}
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		sRow := src.Pix[src.PixOffset(b.Min.X, b.Min.Y+y):]
		dRow := dst.Pix[y*dst.Stride:]
		for x := range w {
			si, di := x*8, x*4
			r := uint32(sRow[si])<<8 | uint32(sRow[si+1])
			g := uint32(sRow[si+2])<<8 | uint32(sRow[si+3])
			bl := uint32(sRow[si+4])<<8 | uint32(sRow[si+5])
			a := uint32(sRow[si+6])<<8 | uint32(sRow[si+7])
			dRow[di] = uint8((r*255 + 32767) / 65535)
			dRow[di+1] = uint8((g*255 + 32767) / 65535)
			dRow[di+2] = uint8((bl*255 + 32767) / 65535)
			dRow[di+3] = uint8((a*255 + 32767) / 65535)
		}
	}
	return dst, nil
}

// pdfJPEGICCSpaceMatches 校验直通ICCBased JPEG的ICC配置头与源通道数匹配，防止畸形ICC触发OFD渲染失败
// 入参: rawInfo 源图像原始编码信息
// 返回: bool ICC配置是否可安全嵌入APP2并由OFD渲染器解析
func pdfJPEGICCSpaceMatches(rawInfo pdfgo.ImageRawEncodingInfo) bool {
	if rawInfo.ColorSpaceName != "ICCBased" {
		return true
	}
	if len(rawInfo.ICCProfile) < 132 {
		return false
	}
	tag := string(rawInfo.ICCProfile[16:20])
	switch rawInfo.Colors {
	case 1:
		return tag == "GRAY"
	case 3:
		return tag == "RGB "
	case 4:
		return tag == "CMYK"
	}
	return false
}

// pdfJPXLosslessInfo 优先通过JPXFileContext无解码提取原生码流解析无损标记与最大位深，失败时回退pdfgo接口
// 入参: ctx 取消Context, source 源图像
// 返回: bool 是否无损, int 最大位深, error 取消或解析错误
func pdfJPXLosslessInfo(ctx context.Context, source *pdfgo.Image) (bool, int, error) {
	if rawJPX, err := source.JPXFileContext(ctx); err == nil && len(rawJPX) > 0 {
		if info, ierr := baseimage.DecodeJ2KInfoContext(ctx, rawJPX, nil); ierr == nil && len(info.Components) > 0 {
			maxDepth := 0
			for _, comp := range info.Components {
				if int(comp.Precision) > maxDepth {
					maxDepth = int(comp.Precision)
				}
			}
			return info.Reversible, maxDepth, ctx.Err()
		}
		if ctx.Err() != nil {
			return false, 0, ctx.Err()
		}
	} else if ctx.Err() != nil {
		return false, 0, ctx.Err()
	}
	return source.JPXLosslessContext(ctx)
}

// pdfImageLossyFilter 检查图像底层流末级滤镜是否为JPXDecode、JXLDecode或DCTDecode
// 入参: reader 来源阅读器, source 源图像
// 返回: bool 是否为JPXDecode, bool 是否为JXLDecode, bool 是否为DCTDecode
func pdfImageLossyFilter(reader *pdfgo.Reader, source *pdfgo.Image) (bool, bool, bool) {
	if source == nil || source.Stream == nil || source.Stream.Dictionary == nil {
		return false, false, false
	}
	filterObj := source.Stream.Dictionary["Filter"]
	if filterObj == nil {
		return false, false, false
	}
	if reader != nil {
		if resolved, err := reader.Resolve(filterObj); err == nil {
			filterObj = resolved
		}
	}
	var last pdfgo.Name
	switch value := filterObj.(type) {
	case pdfgo.Name:
		last = value
	case pdfgo.Array:
		if len(value) == 0 {
			return false, false, false
		}
		item := value[len(value)-1]
		if reader != nil {
			if resolved, err := reader.Resolve(item); err == nil {
				item = resolved
			}
		}
		last, _ = item.(pdfgo.Name)
	}
	return last == "JPXDecode", last == "JXLDecode", last == "DCTDecode" || last == "DCT"
}

// pdfImageOpaque 检查已解码图像是否所有像素完全不透明
// 入参: img 已解码图像
// 返回: bool 是否完全不透明
func pdfImageOpaque(img image.Image) bool {
	if img == nil {
		return false
	}
	if op, ok := img.(interface{ Opaque() bool }); ok {
		return op.Opaque()
	}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if _, _, _, a := img.At(x, y).RGBA(); a != 0xffff {
				return false
			}
		}
	}
	return true
}

// pdfInspectImage 单遍统计图像的不透明度、纯黑白二值性、灰度特性及是否超过256种颜色，全判定确定后早停
// 入参: img 已解码图像
// 返回: pdfImageStats 图像像素特性统计
func pdfInspectImage(img image.Image) pdfImageStats {
	if img == nil {
		return pdfImageStats{}
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return pdfImageStats{}
	}
	switch src := img.(type) {
	case *image.YCbCr:
		return pdfImageStats{opaque: true, binary: false, gray: false, manyColors: true}
	case *codecpdf.NativeImage:
		return pdfImageStats{opaque: src.Opaque(), binary: false, gray: false, manyColors: true}
	case *codecpdf.StencilImage:
		gray := src.Fill.R == src.Fill.G && src.Fill.G == src.Fill.B
		binaryFill := gray && (src.Fill.R == 0 || src.Fill.R == 0xffff)
		opaque := true
		binary := binaryFill
		switch maskSrc := src.Source.(type) {
		case *image.Gray:
			mb := maskSrc.Bounds()
			for y := range mb.Dy() {
				off := maskSrc.PixOffset(mb.Min.X, mb.Min.Y+y)
				row := maskSrc.Pix[off : off+mb.Dx()]
				for _, v := range row {
					if v != 0 {
						return pdfImageStats{opaque: false, binary: false, gray: gray, manyColors: false}
					}
				}
			}
		case *image.NRGBA:
			mb := maskSrc.Bounds()
			for y := range mb.Dy() {
				off := maskSrc.PixOffset(mb.Min.X, mb.Min.Y+y)
				row := maskSrc.Pix[off : off+mb.Dx()*4]
				for x := 0; x < len(row); x += 4 {
					if row[x] != 0 {
						return pdfImageStats{opaque: false, binary: false, gray: gray, manyColors: false}
					}
				}
			}
		case *image.RGBA:
			mb := maskSrc.Bounds()
			for y := range mb.Dy() {
				off := maskSrc.PixOffset(mb.Min.X, mb.Min.Y+y)
				row := maskSrc.Pix[off : off+mb.Dx()*4]
				for x := 0; x < len(row); x += 4 {
					if row[x] != 0 {
						return pdfImageStats{opaque: false, binary: false, gray: gray, manyColors: false}
					}
				}
			}
		default:
			for y := b.Min.Y; y < b.Max.Y; y++ {
				for x := b.Min.X; x < b.Max.X; x++ {
					if src.NRGBA64At(x, y).A != 0xffff {
						return pdfImageStats{opaque: false, binary: false, gray: gray, manyColors: false}
					}
				}
			}
		}
		return pdfImageStats{opaque: opaque, binary: binary, gray: gray, manyColors: false}
	case *image.Gray:
		stats := pdfImageStats{opaque: true, binary: true, gray: true}
		for y := range h {
			off := src.PixOffset(b.Min.X, b.Min.Y+y)
			row := src.Pix[off : off+w]
			for _, v := range row {
				if v != 0 && v != 255 {
					stats.binary = false
					return stats
				}
			}
		}
		return stats
	case *image.Paletted:
		if len(src.Palette) == 0 {
			return pdfImageStats{}
		}
		stats := pdfImageStats{opaque: true, binary: true, gray: true}
		for _, c := range src.Palette {
			r, g, bl, a := c.RGBA()
			if a != 0xffff {
				stats.opaque = false
				stats.binary = false
			}
			if r != g || g != bl {
				stats.gray = false
				stats.binary = false
			} else if r != 0 && r != 0xffff {
				stats.binary = false
			}
		}
		return stats
	case *image.NRGBA:
		return pdfInspectRGBA32(src.Pix, src.PixOffset(b.Min.X, b.Min.Y), src.Stride, w, h)
	case *image.RGBA:
		return pdfInspectRGBA32(src.Pix, src.PixOffset(b.Min.X, b.Min.Y), src.Stride, w, h)
	case *image.NRGBA64:
		stats := pdfImageStats{opaque: true, binary: true, gray: true, manyColors: true}
		for y := range h {
			off := src.PixOffset(b.Min.X, b.Min.Y+y)
			row := src.Pix[off : off+w*8]
			for x := 0; x < len(row); x += 8 {
				r := uint16(row[x])<<8 | uint16(row[x+1])
				g := uint16(row[x+2])<<8 | uint16(row[x+3])
				bl := uint16(row[x+4])<<8 | uint16(row[x+5])
				a := uint16(row[x+6])<<8 | uint16(row[x+7])
				if a != 0xffff {
					stats.opaque = false
					stats.binary = false
				}
				if r != g || g != bl {
					stats.gray = false
					stats.binary = false
				} else if stats.binary && r != 0 && r != 0xffff {
					stats.binary = false
				}
				if !stats.opaque && !stats.gray {
					return stats
				}
			}
		}
		return stats
	default:
		stats := pdfImageStats{opaque: true, binary: true, gray: true, manyColors: true}
		for y := b.Min.Y; y < b.Max.Y; y++ {
			for x := b.Min.X; x < b.Max.X; x++ {
				r, g, bl, a := img.At(x, y).RGBA()
				if a != 0xffff {
					stats.opaque = false
					stats.binary = false
				}
				if r != g || g != bl {
					stats.gray = false
					stats.binary = false
				} else if stats.binary && r != 0 && r != 0xffff {
					stats.binary = false
				}
				if !stats.opaque && !stats.gray {
					return stats
				}
			}
		}
		return stats
	}
}

// pdfInspectRGBA32 单遍扫描32位RGBA/NRGBA像素缓冲，同步完成不透明、二值、灰度及256色上限探测并在全定型时早停
// 入参: pix 像素切片, base 起始偏移, stride 行步长, w 宽, h 高
// 返回: pdfImageStats 图像像素特性统计
func pdfInspectRGBA32(pix []byte, base, stride, w, h int) pdfImageStats {
	stats := pdfImageStats{opaque: true, binary: true, gray: true}
	var seen [512]uint32
	var used [512]bool
	unique := 0
	lastKey := uint32(0)
	hasLast := false
	for y := range h {
		off := base + y*stride
		row := pix[off : off+w*4]
		if !stats.gray && stats.manyColors && !stats.binary {
			for x := 3; x < len(row); x += 4 {
				if row[x] != 255 {
					stats.opaque = false
					return stats
				}
			}
			continue
		}
		for x := 0; x < len(row); x += 4 {
			r, g, bl, a := row[x], row[x+1], row[x+2], row[x+3]
			if a != 255 {
				stats.opaque = false
				stats.binary = false
			}
			if r != g || g != bl {
				stats.gray = false
				stats.binary = false
			} else if stats.binary && r != 0 && r != 255 {
				stats.binary = false
			}
			if !stats.manyColors {
				key := uint32(r) | uint32(g)<<8 | uint32(bl)<<16 | uint32(a)<<24
				if !hasLast || key != lastKey {
					lastKey = key
					hasLast = true
					slot := ((key * 2654435761) >> 23) & 511
					for {
						if !used[slot] {
							used[slot] = true
							seen[slot] = key
							unique++
							if unique > 256 {
								stats.manyColors = true
							}
							break
						}
						if seen[slot] == key {
							break
						}
						slot = (slot + 1) & 511
					}
				}
			}
			if !stats.opaque && !stats.gray && stats.manyColors {
				return stats
			}
		}
	}
	return stats
}

// pdfInspectPNGHeader 从PNG流头O(1)读取尺寸、位深与色彩类型，避免二次图像解码配置探测
// 入参: data PNG编码字节
// 返回: image.Point 像素尺寸, byte 位深, byte 色彩类型, bool 是否为合法PNG头
func pdfInspectPNGHeader(data []byte) (image.Point, byte, byte, bool) {
	if len(data) < 26 || string(data[:8]) != "\x89PNG\r\n\x1a\n" || binary.BigEndian.Uint32(data[8:12]) != 13 || string(data[12:16]) != "IHDR" {
		return image.Point{}, 0, 0, false
	}
	w := int(binary.BigEndian.Uint32(data[16:20]))
	h := int(binary.BigEndian.Uint32(data[20:24]))
	if w <= 0 || h <= 0 {
		return image.Point{}, 0, 0, false
	}
	return image.Pt(w, h), data[24], data[25], true
}

// encodePDFPNGInspectContext 利用单遍像素特性统计驱动gfxgo高速无损PNG编码，真彩图直接跳过冗余调色板探测
// 入参: ctx 取消Context, dst 输出流, img 源图像, stats 单遍像素特性, workers 并发工作数, level 无损压缩等级, fastPreview 是否快速预览档
// 返回: error 编码或取消错误
func encodePDFPNGInspectContext(ctx context.Context, dst io.Writer, img image.Image, stats pdfImageStats, workers, level int, fastPreview bool) error {
	if workers <= 0 {
		workers = 1
	}
	if level < 1 || level > 9 {
		level = 5
	}
	maxProbe := int64(0)
	if fastPreview || level <= 1 || !stats.gray && stats.manyColors {
		maxProbe = -1
	}
	return gfxgo.EncodePNGContext(ctx, dst, img, gfxgo.PNGEncodeOptions{
		CompressionLevel: level,
		Workers:          workers,
		Encoder:          pdfSharedPNGEncoder,
		KnownOpaque:      stats.opaque,
		MaxProbeBytes:    maxProbe,
	})
}

// pdfImageDirectValue 零分配检查小图像元数据字典是否完全独立，拒绝间接引用和嵌套流
// 入参: value PDF对象, budget 检查预算
// 返回: bool 是否完全无间接依赖
func pdfImageDirectValue(value pdfgo.Object, budget *pdfImageValueBudget) bool {
	if budget.nodes <= 0 || budget.bytes < 64 {
		return false
	}
	budget.nodes--
	budget.bytes -= 64
	switch v := value.(type) {
	case nil, pdfgo.Boolean, pdfgo.Integer, pdfgo.Real:
		return true
	case pdfgo.Name:
		budget.bytes -= len(v)
		return budget.bytes >= 0
	case pdfgo.String:
		budget.bytes -= len(v)
		return budget.bytes >= 0
	case pdfgo.Array:
		for _, child := range v {
			if !pdfImageDirectValue(child, budget) {
				return false
			}
		}
		return true
	case pdfgo.Dictionary:
		for key, child := range v {
			budget.bytes -= len(key)
			if !pdfImageDirectValue(child, budget) {
				return false
			}
		}
		return true
	}
	return false
}

// pdfSameImage 零反射精确比对两个PDF源图像流及全部有效属性，确保128位指纹命中零误撞
// 入参: left 已缓存源图像, right 待复用源图像
// 返回: bool 是否完全一致
func pdfSameImage(left, right *pdfgo.Image) bool {
	return left.Width == right.Width && left.Height == right.Height && left.BitsPerComponent == right.BitsPerComponent &&
		left.ImageMask == right.ImageMask && left.Interpolate == right.Interpolate &&
		bytes.Equal(left.Stream.Data, right.Stream.Data) &&
		pdfgo.EqualObject(left.Stream.Dictionary, right.Stream.Dictionary) &&
		pdfgo.EqualObject(left.ColorSpace, right.ColorSpace) &&
		pdfgo.EqualObject(left.Decode, right.Decode) &&
		pdfgo.EqualObject(left.Mask, right.Mask) &&
		pdfgo.EqualObject(left.SoftMask, right.SoftMask)
}

// pdfIsDirectCMYKFlateCandidate 快速判断CMYK源图像是否满足单级Flate零重压缩封壳前提
// 入参: reader PDF阅读器, source PDF源图像
// 返回: bool 是否应交由单级Flate直通封壳处理
func pdfIsDirectCMYKFlateCandidate(reader *pdfgo.Reader, source *pdfgo.Image) bool {
	if source == nil || source.BitsPerComponent != 8 || source.ImageMask || source.Mask != nil || source.SoftMask != nil || source.Stream == nil || source.Stream.Dictionary == nil {
		return false
	}
	dict := source.Stream.Dictionary
	if dict["Mask"] != nil || dict["SMask"] != nil || dict["Matte"] != nil || dict["F"] != nil || dict["FFilter"] != nil {
		return false
	}
	filterObj := dict["Filter"]
	if filterObj == nil {
		return false
	}
	if reader != nil {
		if resolved, err := reader.Resolve(filterObj); err == nil {
			filterObj = resolved
		}
	}
	var name pdfgo.Name
	switch v := filterObj.(type) {
	case pdfgo.Name:
		name = v
	case pdfgo.Array:
		if len(v) != 1 {
			return false
		}
		item := v[0]
		if reader != nil {
			if resolved, err := reader.Resolve(item); err == nil {
				item = resolved
			}
		}
		name, _ = item.(pdfgo.Name)
	}
	return name == "FlateDecode" || name == "Fl"
}

// pdfIsDefaultCMYKDecode 判断Decode数组是否为空或严格等于CMYK默认区间[0 1 0 1 0 1 0 1]
// 入参: reader 可选PDF阅读器, decode PDF Decode数组
// 返回: bool 是否为默认四色区间
func pdfIsDefaultCMYKDecode(reader *pdfgo.Reader, decode pdfgo.Array) bool {
	if len(decode) == 0 {
		return true
	}
	if len(decode) != 8 {
		return false
	}
	for i := range 8 {
		obj := decode[i]
		if reader != nil {
			resolved, err := reader.Resolve(obj)
			if err != nil {
				return false
			}
			obj = resolved
		}
		var val float64
		switch v := obj.(type) {
		case pdfgo.Integer:
			val = float64(v)
		case pdfgo.Real:
			val = float64(v)
			if !finite(val) {
				return false
			}
		default:
			return false
		}
		want := 0.0
		if i&1 == 1 {
			want = 1.0
		}
		if val != want {
			return false
		}
	}
	return true
}

// pdfBuildCMYKTIFFLayout 计算多Strip CMYK无损TIFF的IFD骨架与数据偏移
// 入参: width 宽, height 高, samples 通道数, rowsPerStrip 每Strip行数, stripCount Strip数, profileLen ICC字节长度
// 返回: pdfCMYKTIFFLayout 头部布局, error 超限错误
func pdfBuildCMYKTIFFLayout(width, height, samples, rowsPerStrip, stripCount, profileLen int) (pdfCMYKTIFFLayout, error) {
	entries := make([][4]uint32, 0, 14)
	entries = append(entries,
		[4]uint32{256, 4, 1, uint32(width)},
		[4]uint32{257, 4, 1, uint32(height)},
		[4]uint32{258, 3, uint32(samples), 0},
		[4]uint32{259, 3, 1, 8},
		[4]uint32{262, 3, 1, 5},
		[4]uint32{273, 4, uint32(stripCount), 0},
		[4]uint32{277, 3, 1, uint32(samples)},
		[4]uint32{278, 4, 1, uint32(rowsPerStrip)},
		[4]uint32{279, 4, uint32(stripCount), 0},
		[4]uint32{284, 3, 1, 1},
		[4]uint32{317, 3, 1, 2},
		[4]uint32{332, 3, 1, 1},
	)
	if samples == 5 {
		entries = append(entries, [4]uint32{338, 3, 1, 2})
	}
	if profileLen != 0 {
		entries = append(entries, [4]uint32{34675, 7, uint32(profileLen), 0})
	}
	layout := pdfCMYKTIFFLayout{entries: entries, bitsIdx: 2, offsetsIdx: 5, countsIdx: 8, profileIdx: -1}
	if profileLen != 0 {
		layout.profileIdx = len(entries) - 1
	}
	cursor := uint64(8 + 2 + len(entries)*12 + 4)
	layout.bitsOffset = cursor
	cursor += uint64(samples * 2)
	if stripCount > 1 {
		cursor = (cursor + 3) &^ uint64(3)
		layout.stripOffsetsPos = cursor
		cursor += uint64(stripCount) * 4
		layout.stripCountsPos = cursor
		cursor += uint64(stripCount) * 4
	}
	layout.profileOffset = cursor
	cursor += uint64(profileLen)
	layout.dataOffset = (cursor + 1) &^ uint64(1)
	if layout.dataOffset > uint64(^uint32(0)) {
		return layout, fmt.Errorf("CMYK TIFF profile exceeds size limit")
	}
	return layout, nil
}

// pdfWriteCMYKTIFFHeader 将CMYK TIFF头部、IFD、Strip索引表与ICC配置原地写入缓冲前缀
// 入参: dst 完整TIFF缓冲, layout 头部布局, samples 通道数, depth 位深, profile ICC配置, stripOffsets Strip偏移表, stripCounts Strip长度表
func pdfWriteCMYKTIFFHeader(dst []byte, layout pdfCMYKTIFFLayout, samples, depth int, profile []byte, stripOffsets, stripCounts []uint32) {
	entries := layout.entries
	entries[layout.bitsIdx][3] = uint32(layout.bitsOffset)
	if len(stripOffsets) == 1 {
		entries[layout.offsetsIdx][3] = stripOffsets[0]
		entries[layout.countsIdx][3] = stripCounts[0]
	} else {
		entries[layout.offsetsIdx][3] = uint32(layout.stripOffsetsPos)
		entries[layout.countsIdx][3] = uint32(layout.stripCountsPos)
	}
	if layout.profileIdx >= 0 {
		entries[layout.profileIdx][3] = uint32(layout.profileOffset)
	}
	copy(dst, "II")
	binary.LittleEndian.PutUint16(dst[2:], 42)
	binary.LittleEndian.PutUint32(dst[4:], 8)
	binary.LittleEndian.PutUint16(dst[8:], uint16(len(entries)))
	for i, entry := range entries {
		off := dst[10+i*12:]
		binary.LittleEndian.PutUint16(off, uint16(entry[0]))
		binary.LittleEndian.PutUint16(off[2:], uint16(entry[1]))
		binary.LittleEndian.PutUint32(off[4:], entry[2])
		binary.LittleEndian.PutUint32(off[8:], entry[3])
	}
	for i := range samples {
		binary.LittleEndian.PutUint16(dst[int(layout.bitsOffset)+2*i:], uint16(depth))
	}
	if len(stripOffsets) > 1 {
		for i, off := range stripOffsets {
			binary.LittleEndian.PutUint32(dst[int(layout.stripOffsetsPos)+i*4:], off)
		}
		for i, cnt := range stripCounts {
			binary.LittleEndian.PutUint32(dst[int(layout.stripCountsPos)+i*4:], cnt)
		}
	}
	copy(dst[int(layout.profileOffset):], profile)
}

// pdfEncodeCMYKTIFFFastPixels 使用gfxgo高速Deflate与Tag 317=2水平差分无损压缩8位CMYK/CMYKA或16位CMYKA TIFF像素
// 入参: ctx 取消Context, components 已解码四色分量, width 宽, height 高, profile ICC配置, eightBit 是否尝试8位编码, flateLevel Deflate压缩等级
// 返回: []byte 无损TIFF字节, bool 是否完成编码, error 错误信息
func pdfEncodeCMYKTIFFFastPixels(ctx context.Context, components *pdfgo.ImageComponents, width, height int, profile []byte, eightBit bool, flateLevel int) ([]byte, bool, error) {
	samples, depth, pixelBytes := 5, 16, 10
	if eightBit {
		samples, depth, pixelBytes = 4, 8, 4
	}
	cmyk8Pix, cmyk8Stride, hasCMYK8 := []byte(nil), 0, false
	if eightBit {
		cmyk8Pix, cmyk8Stride, hasCMYK8 = components.CMYK8Bytes()
		if hasCMYK8 && (cmyk8Stride < width*4 || len(cmyk8Pix) < (height-1)*cmyk8Stride+width*4) {
			hasCMYK8 = false
		}
	}
	hasPix16 := !hasCMYK8 && len(components.Pix) >= width*height*5
	bounds := components.Rect
	if eightBit && hasPix16 {
		total := width * height
		hasAlpha := false
		for i := range total {
			if i&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
			}
			off := i * 5
			if components.Pix[off]%257 != 0 || components.Pix[off+1]%257 != 0 || components.Pix[off+2]%257 != 0 || components.Pix[off+3]%257 != 0 || components.Pix[off+4]%257 != 0 {
				return nil, false, nil
			}
			if components.Pix[off+4] != 65535 {
				hasAlpha = true
			}
		}
		if hasAlpha {
			samples, depth, pixelBytes = 5, 8, 5
		}
	} else if eightBit && !hasCMYK8 {
		hasAlpha := false
		for y := range height {
			for x := range width {
				if x&1023 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, false, err
					}
				}
				values, alpha := components.ValuesAt(bounds.Min.X+x, bounds.Min.Y+y)
				if !finite(alpha) || alpha < 0 || alpha > 1 {
					return nil, false, fmt.Errorf("invalid CMYK TIFF component")
				}
				aw := uint16(alpha*65535 + 0.5)
				if aw%257 != 0 {
					return nil, false, nil
				}
				if aw != 65535 {
					hasAlpha = true
				}
				for ch := range 4 {
					v := values[ch]
					if !finite(v) || v < 0 || v > 1 {
						return nil, false, fmt.Errorf("invalid CMYK TIFF component")
					}
					if uint16(v*65535+0.5)%257 != 0 {
						return nil, false, nil
					}
				}
			}
		}
		if hasAlpha {
			samples, depth, pixelBytes = 5, 8, 5
		}
	}
	rowBytes := width * pixelBytes
	rowsPerStrip := max(1, (128<<10)/max(1, rowBytes))
	if rowsPerStrip > height {
		rowsPerStrip = height
	}
	stripCount := (height + rowsPerStrip - 1) / rowsPerStrip
	layout, err := pdfBuildCMYKTIFFLayout(width, height, samples, rowsPerStrip, stripCount, len(profile))
	if err != nil {
		return nil, false, err
	}
	headerLen := int(layout.dataOffset)
	estSize := headerLen + min(width*height*pixelBytes/2+stripCount*64, 32<<20)
	buf := bytes.NewBuffer(make([]byte, headerLen, estSize))
	stripOffsets := make([]uint32, stripCount)
	stripCounts := make([]uint32, stripCount)
	var row []byte
	var rowPtr *[]byte
	if rowBytes <= 1<<20 {
		if pooled, ok := pdfCMYKRowPool.Get().(*[]byte); ok && cap(*pooled) >= rowBytes {
			rowPtr = pooled
			row = (*pooled)[:rowBytes]
		}
	}
	if row == nil {
		row = make([]byte, rowBytes)
		if rowBytes <= 1<<20 {
			tmp := row
			rowPtr = &tmp
		}
	}
	if rowPtr != nil {
		defer pdfCMYKRowPool.Put(rowPtr)
	}
	var rowRaw8 []byte
	var rowRaw16 []uint16
	if !hasCMYK8 && eightBit {
		rowRaw8 = make([]byte, width*samples)
	}
	if !eightBit && !hasPix16 {
		rowRaw16 = make([]uint16, width*5)
	}
	fw := gfxgo.AcquireFlateWriter(buf, flateLevel)
	defer gfxgo.ReleaseFlateWriter(fw)
	adler := adler32.New()
	zlibHdr := [2]byte{0x78, 0x01}
	if flateLevel >= 5 {
		zlibHdr[1] = 0x9c
	} else if flateLevel >= 2 {
		zlibHdr[1] = 0x5e
	}
	for s := range stripCount {
		yStart := s * rowsPerStrip
		yEnd := min(height, yStart+rowsPerStrip)
		stripStart := uint64(buf.Len())
		if stripStart > uint64(^uint32(0)) {
			return nil, false, fmt.Errorf("CMYK TIFF exceeds size limit")
		}
		stripOffsets[s] = uint32(stripStart)
		_, _ = buf.Write(zlibHdr[:])
		fw.Reset(buf)
		adler.Reset()
		for y := yStart; y < yEnd; y++ {
			if err := ctx.Err(); err != nil {
				_ = fw.Close()
				return nil, false, err
			}
			if hasCMYK8 {
				srcRow := cmyk8Pix[y*cmyk8Stride : y*cmyk8Stride+rowBytes]
				copy(row[:4], srcRow[:4])
				for i := 4; i < rowBytes; i++ {
					row[i] = srcRow[i] - srcRow[i-4]
				}
			} else if eightBit && hasPix16 {
				pixRow := components.Pix[y*width*5 : (y+1)*width*5]
				if samples == 5 {
					for x := range width {
						srcOff, dstOff := x*5, x*5
						rowRaw8[dstOff] = byte(pixRow[srcOff] >> 8)
						rowRaw8[dstOff+1] = byte(pixRow[srcOff+1] >> 8)
						rowRaw8[dstOff+2] = byte(pixRow[srcOff+2] >> 8)
						rowRaw8[dstOff+3] = byte(pixRow[srcOff+3] >> 8)
						rowRaw8[dstOff+4] = byte(pixRow[srcOff+4] >> 8)
					}
				} else {
					for x := range width {
						srcOff, dstOff := x*5, x*4
						rowRaw8[dstOff] = byte(pixRow[srcOff] >> 8)
						rowRaw8[dstOff+1] = byte(pixRow[srcOff+1] >> 8)
						rowRaw8[dstOff+2] = byte(pixRow[srcOff+2] >> 8)
						rowRaw8[dstOff+3] = byte(pixRow[srcOff+3] >> 8)
					}
				}
				copy(row[:samples], rowRaw8[:samples])
				for i := samples; i < rowBytes; i++ {
					row[i] = rowRaw8[i] - rowRaw8[i-samples]
				}
			} else if !eightBit && hasPix16 {
				pixRow := components.Pix[y*width*5 : (y+1)*width*5]
				for i := range 5 {
					binary.LittleEndian.PutUint16(row[i*2:], pixRow[i])
				}
				for i := 5; i < len(pixRow); i++ {
					binary.LittleEndian.PutUint16(row[i*2:], pixRow[i]-pixRow[i-5])
				}
			} else if eightBit {
				for x := range width {
					if x&1023 == 0 {
						if err := ctx.Err(); err != nil {
							_ = fw.Close()
							return nil, false, err
						}
					}
					values, alpha := components.ValuesAt(bounds.Min.X+x, bounds.Min.Y+y)
					dstOff := x * samples
					for ch := range 4 {
						rowRaw8[dstOff+ch] = byte(uint16(values[ch]*65535+0.5) >> 8)
					}
					if samples == 5 {
						rowRaw8[dstOff+4] = byte(uint16(alpha*65535+0.5) >> 8)
					}
				}
				copy(row[:samples], rowRaw8[:samples])
				for i := samples; i < rowBytes; i++ {
					row[i] = rowRaw8[i] - rowRaw8[i-samples]
				}
			} else {
				for x := range width {
					if x&1023 == 0 {
						if err := ctx.Err(); err != nil {
							_ = fw.Close()
							return nil, false, err
						}
					}
					values, alpha := components.ValuesAt(bounds.Min.X+x, bounds.Min.Y+y)
					dstOff := x * 5
					for ch, v := range [5]float64{values[0], values[1], values[2], values[3], alpha} {
						if !finite(v) || v < 0 || v > 1 {
							_ = fw.Close()
							return nil, false, fmt.Errorf("invalid CMYK TIFF component")
						}
						rowRaw16[dstOff+ch] = uint16(v*65535 + 0.5)
					}
				}
				for i := range 5 {
					binary.LittleEndian.PutUint16(row[i*2:], rowRaw16[i])
				}
				for i := 5; i < len(rowRaw16); i++ {
					binary.LittleEndian.PutUint16(row[i*2:], rowRaw16[i]-rowRaw16[i-5])
				}
			}
			_, _ = adler.Write(row)
			if _, err := fw.Write(row); err != nil {
				_ = fw.Close()
				return nil, false, err
			}
		}
		if err := fw.Close(); err != nil {
			return nil, false, err
		}
		var tail [4]byte
		binary.BigEndian.PutUint32(tail[:], adler.Sum32())
		_, _ = buf.Write(tail[:])
		endPos := uint64(buf.Len())
		if endPos > uint64(^uint32(0)) || endPos > uint64(int(^uint(0)>>1)) {
			return nil, false, fmt.Errorf("CMYK TIFF exceeds size limit")
		}
		stripCounts[s] = uint32(endPos - stripStart)
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	out := buf.Bytes()
	pdfWriteCMYKTIFFHeader(out, layout, samples, depth, profile, stripOffsets, stripCounts)
	return out, true, nil
}

// pdfEncodeCMYKTIFF 对直接四色图像编码无损TIFF，单级Flate走零重压缩封壳，其余路径走跨页共享分量与高速Deflate压缩
// 入参: ctx 取消Context, reader PDF阅读器, source PDF源图像, sharedImages 跨Goroutine共享图像缓存, allowRefKey 是否允许主文档引用去重, fastPreview 是否快速预览档
// 返回: []byte 无损CMYK TIFF字节，非四色图像返回nil, error 错误信息
func pdfEncodeCMYKTIFF(ctx context.Context, reader *pdfgo.Reader, source *pdfgo.Image, sharedImages *pdfSharedImageCache, allowRefKey, fastPreview bool) ([]byte, error) {
	if ctx == nil || source == nil || source.ImageMask {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	family, err := source.ColorSpaceFamily()
	if err != nil || family != "DeviceCMYK" && family != "ICCBased" {
		return nil, err
	}
	if family == "ICCBased" {
		count, err := source.ColorSpaceComponents()
		if err != nil || count != 4 {
			return nil, err
		}
	}
	if pdfIsDirectCMYKFlateCandidate(reader, source) {
		return codecpdf.EncodeCMYKTIFFWithReader(ctx, reader, source)
	}
	var components *pdfgo.ImageComponents
	if sharedImages != nil {
		components, err = sharedImages.decodeComponents(ctx, source, allowRefKey)
	} else {
		components, err = source.DecodeComponentsViewContext(ctx)
	}
	if err != nil {
		return nil, err
	}
	if components.Space == nil || components.Space.Model != "DeviceCMYK" || components.Space.Components() != 4 || components.ColorantSpace != nil {
		return nil, nil
	}
	bounds := components.Rect
	width, height := bounds.Dx(), bounds.Dy()
	if width <= 0 || height <= 0 || width > int(^uint(0)>>1)/10 || uint64(width) > uint64(^uint32(0))/10 || uint64(height) > uint64(^uint32(0)) {
		return nil, fmt.Errorf("invalid CMYK TIFF dimensions")
	}
	profile := components.Space.ICCProfile(source.Intent)
	flateLevel := 1
	if !fastPreview {
		flateLevel = 5
	}
	if source.BitsPerComponent <= 8 && pdfIsDefaultCMYKDecode(reader, source.Decode) {
		data, ok, err := pdfEncodeCMYKTIFFFastPixels(ctx, components, width, height, profile, true, flateLevel)
		if err != nil {
			return nil, err
		}
		if ok {
			return data, nil
		}
	}
	data, _, err := pdfEncodeCMYKTIFFFastPixels(ctx, components, width, height, profile, false, flateLevel)
	return data, err
}

// pdfImageMostlyFlat 均匀抽样判断图像是否大面积平涂，用于决定大图是否对比PNG体积
// 入参: img 已解码图像
// 返回: bool 是否高度平涂
func pdfImageMostlyFlat(img image.Image) bool {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 2 || h < 2 {
		return true
	}
	stepX := max(1, w/32)
	stepY := max(1, h/32)
	total, same := 0, 0
	switch src := img.(type) {
	case *image.NRGBA64:
		for y := b.Min.Y; y+1 < b.Max.Y; y += stepY {
			row := (y - b.Min.Y) * src.Stride
			for x := b.Min.X; x+1 < b.Max.X; x += stepX {
				off := row + (x-b.Min.X)*8
				if src.Pix[off] == src.Pix[off+8] && src.Pix[off+1] == src.Pix[off+9] &&
					src.Pix[off+2] == src.Pix[off+10] && src.Pix[off+3] == src.Pix[off+11] &&
					src.Pix[off+4] == src.Pix[off+12] && src.Pix[off+5] == src.Pix[off+13] {
					same++
				}
				total++
			}
		}
		return total > 0 && same*100 >= total*85
	case *image.NRGBA:
		for y := b.Min.Y; y+1 < b.Max.Y; y += stepY {
			row := (y - b.Min.Y) * src.Stride
			for x := b.Min.X; x+1 < b.Max.X; x += stepX {
				off := row + (x-b.Min.X)*4
				if src.Pix[off] == src.Pix[off+4] && src.Pix[off+1] == src.Pix[off+5] && src.Pix[off+2] == src.Pix[off+6] {
					same++
				}
				total++
			}
		}
		return total > 0 && same*100 >= total*85
	case *image.RGBA:
		for y := b.Min.Y; y+1 < b.Max.Y; y += stepY {
			row := (y - b.Min.Y) * src.Stride
			for x := b.Min.X; x+1 < b.Max.X; x += stepX {
				off := row + (x-b.Min.X)*4
				if src.Pix[off] == src.Pix[off+4] && src.Pix[off+1] == src.Pix[off+5] && src.Pix[off+2] == src.Pix[off+6] {
					same++
				}
				total++
			}
		}
		return total > 0 && same*100 >= total*85
	}
	for y := b.Min.Y; y+1 < b.Max.Y; y += stepY {
		for x := b.Min.X; x+1 < b.Max.X; x += stepX {
			r0, g0, b0, _ := img.At(x, y).RGBA()
			r1, g1, b1, _ := img.At(x+1, y).RGBA()
			if r0 == r1 && g0 == g1 && b0 == b1 {
				same++
			}
			total++
		}
	}
	return total > 0 && same*100 >= total*85
}

// encodePDFPNGContext 使用gfxgo紧凑无损PNG编码器输出图像并复用全局压缩状态
// 入参: ctx 取消Context, dst 输出流, img 源图像, knownOpaque 是否确认全不透明, workers 并发工作数
// 返回: error 编码或取消错误
func encodePDFPNGContext(ctx context.Context, dst io.Writer, img image.Image, knownOpaque bool, workers int) error {
	return encodePDFPNGLevelContext(ctx, dst, img, knownOpaque, workers, 5)
}

// encodePDFPNGLevelContext 按指定无损压缩等级输出PNG图像并复用全局压缩状态
// 入参: ctx 取消Context, dst 输出流, img 源图像, knownOpaque 是否确认全不透明, workers 并发工作数, level 无损压缩等级
// 返回: error 编码或取消错误
func encodePDFPNGLevelContext(ctx context.Context, dst io.Writer, img image.Image, knownOpaque bool, workers, level int) error {
	if workers <= 0 {
		workers = 1
	}
	if level < 1 || level > 9 {
		level = 5
	}
	return gfxgo.EncodePNGContext(ctx, dst, img, gfxgo.PNGEncodeOptions{
		CompressionLevel: level,
		Workers:          workers,
		Encoder:          pdfSharedPNGEncoder,
		KnownOpaque:      knownOpaque,
	})
}

// encodePDFJPEGContext 使用gfxgo标准最优Huffman表编码基线JPEG图像
// 入参: ctx 取消Context, dst 输出流, img 源图像, quality 编码质量, workers 并发工作数
// 返回: error 编码或取消错误
func encodePDFJPEGContext(ctx context.Context, dst io.Writer, img image.Image, quality, workers int) error {
	return encodePDFJPEGModeContext(ctx, dst, img, quality, workers, true)
}

// encodePDFJPEGModeContext 按指定Huffman优化模式使用gfxgo编码基线JPEG图像
// 入参: ctx 取消Context, dst 输出流, img 源图像, quality 编码质量, workers 并发工作数, optimizeCoding 是否启用两遍最优Huffman表
// 返回: error 编码或取消错误
func encodePDFJPEGModeContext(ctx context.Context, dst io.Writer, img image.Image, quality, workers int, optimizeCoding bool) error {
	if workers <= 0 {
		workers = 1
	}
	return gfxgo.EncodeJPEGContext(ctx, dst, img, gfxgo.JPEGEncodeOptions{
		Quality:        quality,
		Workers:        workers,
		OptimizeCoding: optimizeCoding,
	})
}

// encodeLossyPhotoCandidate 将不透明有损照片编码为高质量JPEG，快速预览跳过二次Huffman与PNG对比
// 入参: ctx 取消Context, decoded 已解码图像, workers 并发工作数, fastPreview 是否启用快速预览档
// 返回: []byte 编码字节, bool 是否输出为JPEG, error 编码或取消错误
func encodeLossyPhotoCandidate(ctx context.Context, decoded image.Image, workers int, fastPreview bool) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	jpgBuf := acquirePDFEncodeBuf()
	defer releasePDFEncodeBuf(jpgBuf)
	if err := encodePDFJPEGModeContext(ctx, jpgBuf, decoded, pdfPhotoJPEGQuality, workers, !fastPreview); err != nil {
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if fastPreview {
		return bytes.Clone(jpgBuf.Bytes()), true, nil
	}
	b := decoded.Bounds()
	pixels := int64(b.Dx()) * int64(b.Dy())
	if pixels < pdfPhotoMinPixels || pdfImageMostlyFlat(decoded) || int64(jpgBuf.Len())*4 >= pixels*3 {
		pngBuf := acquirePDFEncodeBuf()
		defer releasePDFEncodeBuf(pngBuf)
		if err := encodePDFPNGContext(ctx, pngBuf, decoded, true, workers); err == nil && pngBuf.Len() <= jpgBuf.Len() {
			return bytes.Clone(pngBuf.Bytes()), false, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
	}
	return bytes.Clone(jpgBuf.Bytes()), true, nil
}

// pdfImageIsBinary 检查已解码图像是否仅包含纯黑纯白不透明像素
// 入参: img 已解码图像
// 返回: bool 是否为纯黑白不透明图像
func pdfImageIsBinary(img image.Image) bool {
	if img == nil {
		return false
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return false
	}
	switch src := img.(type) {
	case *image.Gray:
		for y := range h {
			off := src.PixOffset(b.Min.X, b.Min.Y+y)
			row := src.Pix[off : off+w]
			for _, v := range row {
				if v != 0 && v != 255 {
					return false
				}
			}
		}
		return true
	case *image.Paletted:
		if len(src.Palette) == 0 {
			return false
		}
		for _, c := range src.Palette {
			r, g, bl, a := c.RGBA()
			if a != 0xffff || r != g || g != bl || (r != 0 && r != 0xffff) {
				return false
			}
		}
		return true
	case *image.RGBA:
		for y := range h {
			off := src.PixOffset(b.Min.X, b.Min.Y+y)
			row := src.Pix[off : off+w*4]
			for x := 0; x < len(row); x += 4 {
				v := row[x]
				if row[x+3] != 255 || (v != 0 && v != 255) || row[x+1] != v || row[x+2] != v {
					return false
				}
			}
		}
		return true
	case *image.NRGBA:
		for y := range h {
			off := src.PixOffset(b.Min.X, b.Min.Y+y)
			row := src.Pix[off : off+w*4]
			for x := 0; x < len(row); x += 4 {
				v := row[x]
				if row[x+3] != 255 || (v != 0 && v != 255) || row[x+1] != v || row[x+2] != v {
					return false
				}
			}
		}
		return true
	default:
		for y := b.Min.Y; y < b.Max.Y; y++ {
			for x := b.Min.X; x < b.Max.X; x++ {
				r, g, bl, a := img.At(x, y).RGBA()
				if a != 0xffff || r != g || g != bl || (r != 0 && r != 0xffff) {
					return false
				}
			}
		}
		return true
	}
}

// tryDirectBinaryJBIG2 将无遮罩1-bit二值黑白图直接编码为JBIG2，非黑白回退时返回已解码图像供下游复用
// 入参: ctx 取消Context, source PDF源图像, workers 并发工作数, pngLevel 小图回退PNG无损压缩等级
// 返回: []byte 编码字节, string 输出格式, image.Point 图像尺寸, image.Image 回退复用图像, bool 是否命中直编, error 编码或取消错误
func tryDirectBinaryJBIG2(ctx context.Context, source *pdfgo.Image, workers, pngLevel int) ([]byte, string, image.Point, image.Image, bool, error) {
	if source == nil || source.ImageMask || source.BitsPerComponent != 1 || source.Mask != nil || source.SoftMask != nil {
		return nil, "", image.Point{}, nil, false, nil
	}
	if source.Width <= 0 || source.Height <= 0 || uint64(source.Width)*uint64(source.Height) > 64<<20 {
		return nil, "", image.Point{}, nil, false, nil
	}
	family, err := source.ColorSpaceFamily()
	if err != nil || (family != "DeviceGray" && family != "Indexed") {
		return nil, "", image.Point{}, nil, false, err
	}
	masked, err := source.HasMask()
	if err != nil || masked {
		return nil, "", image.Point{}, nil, false, err
	}
	decoded, err := source.DecodeImageContext(ctx)
	if err != nil {
		return nil, "", image.Point{}, nil, false, err
	}
	if !pdfImageIsBinary(decoded) {
		return nil, "", image.Point{}, decoded, false, nil
	}
	jb2Buf := acquirePDFEncodeBuf()
	defer releasePDFEncodeBuf(jb2Buf)
	if err := jbig2.EncodeContext(ctx, jb2Buf, decoded, nil); err != nil {
		if ctx.Err() != nil {
			return nil, "", image.Point{}, nil, false, ctx.Err()
		}
		return nil, "", image.Point{}, decoded, false, nil
	}
	size := decoded.Bounds().Size()
	if uint64(size.X)*uint64(size.Y) < 4096 {
		pngBuf := acquirePDFEncodeBuf()
		defer releasePDFEncodeBuf(pngBuf)
		if err := encodePDFPNGLevelContext(ctx, pngBuf, decoded, true, workers, pngLevel); err == nil && pngBuf.Len() <= jb2Buf.Len() {
			return bytes.Clone(pngBuf.Bytes()), "png", size, nil, true, nil
		}
		if ctx.Err() != nil {
			return nil, "", image.Point{}, nil, false, ctx.Err()
		}
	}
	return bytes.Clone(jb2Buf.Bytes()), "jbig2", size, nil, true, nil
}

// setRefCounts 注入预扫描得到的PDF图像间接引用频次，仅对多处引用图像启用跨Goroutine缓存
// 入参: counts 图像引用频次映射
func (c *pdfSharedImageCache) setRefCounts(counts map[pdfgo.Reference]int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.refCounts = counts
	c.mu.Unlock()
}

// shouldCache 判断指定图像引用是否值得进入跨Goroutine共享缓存
// 入参: ref PDF图像间接引用
// 返回: bool 是否允许缓存
func (c *pdfSharedImageCache) shouldCache(ref pdfgo.Reference) bool {
	if c == nil || ref == (pdfgo.Reference{}) {
		return false
	}
	c.mu.Lock()
	limit := c.effectiveLimitLocked()
	counts := c.refCounts
	c.mu.Unlock()
	if limit <= 0 {
		return false
	}
	if counts == nil {
		return true
	}
	return counts[ref] >= 2
}

// effectiveLimitLocked 返回受Runtime动态上限约束的当前有效缓存预算
// 返回: int 有效预算字节数
func (c *pdfSharedImageCache) effectiveLimitLocked() int {
	limit := c.limit
	if limit <= 0 {
		return 0
	}
	if c.runtime != nil {
		if dyn := c.runtime.limit.Load(); dyn <= 0 {
			return 0
		} else if dyn < int64(limit) {
			limit = int(dyn)
		}
	}
	return limit
}

// removeEntryLocked 从哈希桶和LRU链表中移除指定缓存条目并回收配额记账
// 入参: entry 待移除条目
func (c *pdfSharedImageCache) removeEntryLocked(entry *pdfSharedImageEntry) {
	if entry.elem != nil {
		c.order.Remove(entry.elem)
		entry.elem = nil
		c.used -= entry.cost
		entry.cost = 0
	}
	list := c.entries[entry.key]
	for i, item := range list {
		if item == entry {
			list = append(list[:i], list[i+1:]...)
			if len(list) == 0 {
				delete(c.entries, entry.key)
			} else {
				c.entries[entry.key] = list
			}
			return
		}
	}
}

// evictLocked 按LRU顺序淘汰超出当前预算的已完成图像条目
// 入参: limit 目标预算上限
func (c *pdfSharedImageCache) evictLocked(limit int) {
	for c.used > limit {
		back := c.order.Back()
		if back == nil {
			c.used = 0
			return
		}
		c.removeEntryLocked(back.Value.(*pdfSharedImageEntry))
	}
}

// clear 释放缓存内全部已完成条目引用，在导入会话关闭时回收内存
func (c *pdfSharedImageCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	clear(c.entries)
	c.order.Init()
	c.used = 0
	clear(c.compEntries)
	c.compOrder.Init()
	c.compUsed = 0
	c.mu.Unlock()
}

// removeCompEntryLocked 从分量哈希桶与LRU链表移除指定条目并回收配额
// 入参: entry 待移除分量条目
func (c *pdfSharedImageCache) removeCompEntryLocked(entry *pdfSharedCompEntry) {
	if entry.elem != nil {
		c.compOrder.Remove(entry.elem)
		entry.elem = nil
		c.compUsed -= entry.cost
		entry.cost = 0
	}
	items := c.compEntries[entry.key]
	for i, item := range items {
		if item == entry {
			items = append(items[:i], items[i+1:]...)
			if len(items) == 0 {
				delete(c.compEntries, entry.key)
			} else {
				c.compEntries[entry.key] = items
			}
			return
		}
	}
}

// evictCompLocked 按LRU顺序淘汰超出当前预算的已解码图像分量条目
// 入参: limit 目标预算上限
func (c *pdfSharedImageCache) evictCompLocked(limit int) {
	for c.compUsed > limit {
		back := c.compOrder.Back()
		if back == nil {
			c.compUsed = 0
			return
		}
		c.removeCompEntryLocked(back.Value.(*pdfSharedCompEntry))
	}
}

// decodeComponents 跨工作Goroutine单飞去重解码并返回只读PDF图像分量，避免多页共享背景图重复解码
// 入参: ctx 取消Context, img PDF源图像, allowRefKey 是否允许按主文档对象引用去重
// 返回: *pdfgo.ImageComponents 只读颜色分量视图, error 解码或取消错误
func (c *pdfSharedImageCache) decodeComponents(ctx context.Context, img *pdfgo.Image, allowRefKey bool) (*pdfgo.ImageComponents, error) {
	if c == nil || !allowRefKey || img == nil || img.Stream == nil || img.Stream.Reference == (pdfgo.Reference{}) || !c.shouldCache(img.Stream.Reference) {
		return img.DecodeComponentsViewContext(ctx)
	}
	key := pdfSharedCompKey{
		ref:     img.Stream.Reference,
		w:       img.Width,
		h:       img.Height,
		bpc:     img.BitsPerComponent,
		imgMask: img.ImageMask,
		intent:  img.Intent,
		strict:  img.Warning == nil,
	}
	c.mu.Lock()
	for _, item := range c.compEntries[key] {
		if pdfgo.EqualObject(item.colorSpace, img.ColorSpace) && pdfgo.EqualObject(item.decode, img.Decode) && pdfgo.EqualObject(item.mask, img.Mask) && pdfgo.EqualObject(item.softMask, img.SoftMask) {
			if item.elem != nil {
				c.compOrder.MoveToFront(item.elem)
			}
			c.mu.Unlock()
			select {
			case <-item.done:
				if item.err != nil && (errors.Is(item.err, context.Canceled) || errors.Is(item.err, context.DeadlineExceeded)) && ctx.Err() == nil {
					return img.DecodeComponentsViewContext(ctx)
				}
				return item.comp, item.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	entry := &pdfSharedCompEntry{
		key:        key,
		colorSpace: img.ColorSpace,
		decode:     img.Decode,
		mask:       img.Mask,
		softMask:   img.SoftMask,
		done:       make(chan struct{}),
	}
	if c.compEntries == nil {
		c.compEntries = make(map[pdfSharedCompKey][]*pdfSharedCompEntry)
	}
	c.compEntries[key] = append(c.compEntries[key], entry)
	c.mu.Unlock()
	comp, err := img.DecodeComponentsViewContext(ctx)
	c.mu.Lock()
	entry.comp, entry.err = comp, err
	limit := c.effectiveLimitLocked()
	if err != nil || comp == nil || limit <= 0 {
		c.removeCompEntryLocked(entry)
	} else {
		cost := max(4096, img.Width*img.Height*4)
		if len(comp.Pix) > 0 {
			cost = max(cost, len(comp.Pix)*2)
		}
		if cost > limit {
			c.removeCompEntryLocked(entry)
		} else {
			entry.cost = cost
			entry.elem = c.compOrder.PushFront(entry)
			c.compUsed += cost
			c.evictCompLocked(limit)
		}
	}
	close(entry.done)
	c.mu.Unlock()
	return comp, err
}

// acquire 获取或占位指定图像编码任务，由首位调用方执行实际编解码
// 入参: key 图像流及采样键, space 有效颜色空间
// 返回: *pdfSharedImageEntry 任务条目, bool 是否由当前Goroutine执行编码
func (c *pdfSharedImageCache) acquire(key pdfImageKey, space pdfgo.Object) (*pdfSharedImageEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, entry := range c.entries[key] {
		if pdfgo.EqualObject(entry.space, space) {
			if entry.elem != nil {
				c.order.MoveToFront(entry.elem)
			}
			return entry, false
		}
	}
	entry := &pdfSharedImageEntry{key: key, space: space, done: make(chan struct{})}
	c.entries[key] = append(c.entries[key], entry)
	return entry, true
}

// finish 写入图像编码结果并唤醒等待者，按有界LRU预算淘汰超限条目，失败时移除占位以便后续重试
// 入参: key 图像流及采样键, entry 占位条目, data 编码数据, size 像素尺寸, format 格式, checksum 摘要, prepared 是否已完成校验与二值化, optimized 是否已执行有损优化, err 编码错误
func (c *pdfSharedImageCache) finish(key pdfImageKey, entry *pdfSharedImageEntry, data []byte, size image.Point, format string, checksum [32]byte, prepared, optimized bool, err error) {
	entry.data, entry.size, entry.format, entry.checksum, entry.prepared, entry.optimized, entry.err = data, size, format, checksum, prepared, optimized, err
	c.mu.Lock()
	limit := c.effectiveLimitLocked()
	cost := len(data) + 256
	if err != nil || limit <= 0 || cost > limit {
		c.removeEntryLocked(entry)
	} else {
		entry.cost = cost
		entry.elem = c.order.PushFront(entry)
		c.used += cost
		c.evictLocked(limit)
	}
	c.mu.Unlock()
	close(entry.done)
}

// addOwnedPreparedImageContext 注册已完成校验与编码的图像并转移切片所有权，零克隆零二次哈希
// 入参: ctx 取消Context, data 归调用方所有的新编码字节, size 像素尺寸, format 图片格式, checksum 预计算摘要
// 返回: string 资源标识, error 格式或资源错误
func (e *Editor) addOwnedPreparedImageContext(ctx context.Context, data []byte, size image.Point, format string, checksum [32]byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if (format != "png" && format != "jpeg" && format != "bmp" && format != "tiff" && format != "jbig2") || size.X <= 0 || size.Y <= 0 {
		return "", fmt.Errorf("only PNG, JPEG, BMP, single-page TIFF and JBIG2 images are supported")
	}
	key := editorResourceKey{checksum: checksum, index: -1}
	if id, ok := e.resourceID[key]; ok {
		return id, nil
	}
	if err := e.prepareSourceIDsContext(ctx); err != nil {
		return "", err
	}
	id, err := e.nextID()
	if err != nil {
		return "", err
	}
	extension := format
	if extension == "jpeg" {
		extension = "jpg"
	} else if extension == "jbig2" {
		extension = "jb2"
	}
	name := e.packageName("Res/Images/Image_" + id + "." + extension)
	e.resources = append(e.resources, editorResource{
		name:  name,
		data:  data,
		image: &MultiMedia{ID: id, Type: "Image", Format: strings.ToUpper(format), MediaFile: "/" + name},
	})
	e.images[id] = size
	e.resourceID[key] = id
	return id, nil
}

// markOptimizedImageHash 直接记录已知哈希的已优化图像策略，避免再次扫描与计算SHA-256
// 入参: checksum 图像摘要, options 压缩配置
func (e *Editor) markOptimizedImageHash(checksum [32]byte, options CompressionOptions) {
	if options.Mode != CompressionLossy {
		return
	}
	if e.optimizedImages == nil {
		e.optimizedImages = make(map[[32]byte]CompressionOptions)
	}
	e.optimizedImages[checksum] = options
}

// matches 优先比对完整资源指纹，否则核对完整编码与有效图像属性，确保去重零误撞
// 入参: source 待复用图像, resourceKey 当前源图像资源指纹
// 返回: bool 是否可使用同一图像资源
func (c pdfImageContent) matches(source *pdfgo.Image, resourceKey string) bool {
	if c.resourceKey != "" && resourceKey != "" {
		return c.resourceKey == resourceKey
	}
	return c.source != nil && pdfSameImage(c.source, source)
}

// pngCompressionLevel 返回当前PDF导入档位使用的无损PNG压缩等级
// 返回: int 无损压缩等级
func (p *pdfImporter) pngCompressionLevel() int {
	if p != nil && p.fastPreview {
		return 1
	}
	return 5
}

// image 转换图像样本，不将整页或其他对象栅格化
// 有损编码复用已解码像素，候选容量超限时沿用原编码路径
// 入参: mark PDF图像绘制信息
// 返回: error 错误信息
func (p *pdfImporter) image(mark pdfgo.ImageMark) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	if mark.Style.BlendMode != "" && mark.Style.BlendMode != "Normal" && mark.Style.BlendMode != "Compatible" {
		return &pdfgo.UnsupportedError{Feature: "image blend mode " + string(mark.Style.BlendMode)}
	}
	if mark.Image.ImageMask && (mark.Style.Fill.Axial != nil || mark.Style.Fill.Radial != nil || mark.Style.Fill.Function != nil || mark.Style.Fill.Mesh != nil || mark.Style.Fill.Shading != nil || mark.Style.Fill.Tiling != nil) {
		if p.warning != nil {
			return p.compositeRegion(nil, pdfCompositeNode{image: &mark}, &pdfgo.ColorSpace{Model: "DeviceRGB"}, false)
		}
		if mark.Style.Fill.Tiling != nil {
			return &pdfgo.UnsupportedError{Feature: "tiling pattern stencil image"}
		}
		return &pdfgo.UnsupportedError{Feature: "gradient stencil image"}
	}
	var err error
	mark.Style, err = p.maskStyle(mark.Style)
	if err != nil {
		if p.rasterMaskAllowed(err) {
			mask := mark.Style.SoftMask
			mark.Style.SoftMask = nil
			return p.rasterGroup(pdfgo.GroupMark{Alpha: 1, SoftMask: mask}, func(v pdfgo.Visitor) error { return v.Image(mark) })
		}
		return err
	}
	if mark.Style.FillOverprint {
		return &pdfgo.UnsupportedError{Feature: "image color separation overprint"}
	}
	source := mark.Image
	if p.imageWorkers > 0 && source.Workers == 0 {
		source.Workers = p.imageWorkers
	}
	allowRefKey := !p.hasReferenceDocuments()
	key := pdfImageKey{stream: source.Stream, intent: source.Intent}
	if allowRefKey && source.Stream != nil && source.Stream.Reference != (pdfgo.Reference{}) {
		key.ref = source.Stream.Reference
		key.stream = nil
	}
	key.process, err = p.imageProcessModel(source)
	if err != nil {
		return err
	}
	effW, effH := p.imageEffectiveDimensions(source)
	guarded := false
	if !source.ImageMask && p.compression.Mode == CompressionLossy {
		m := p.matrix.Mul(mark.Matrix)
		scaleBoost := max(1.0, p.imageScaleBoost)
		key.size = compressionImageSize(math.Hypot(m[0], m[1])*scaleBoost, math.Hypot(m[2], m[3])*scaleBoost, p.compression.ImageDPI())
		if key.size.X >= effW || key.size.Y >= effH {
			key.size = image.Point{}
		}
	}
	if p.warning != nil {
		if guardSize := p.guardImageSize(effW, effH, mark.Matrix); guardSize != (image.Point{}) {
			if key.size == (image.Point{}) || int64(guardSize.X)*int64(guardSize.Y) < int64(key.size.X)*int64(key.size.Y) {
				key.size = guardSize
			}
			guarded = true
			p.addWarning(pdfgo.Diagnostic{Page: p.page + 1, Message: fmt.Sprintf("oversized PDF image %dx%d downsampled to %dx%d", effW, effH, key.size.X, key.size.Y)})
		}
	}
	if source.ImageMask {
		fill := mark.Style.Fill.RGB
		if space := mark.Style.Fill.Space; space != nil {
			fill, err = space.SRGB(mark.Style.Fill.Values[:space.Components()], mark.Style.RenderingIntent)
		} else if mark.Style.Fill.HasCMYK {
			values := mark.Style.Fill.CMYK
			space := &pdfgo.ColorSpace{Model: "DeviceCMYK"}
			fill, err = space.SRGB(values[:], mark.Style.RenderingIntent)
		}
		if err != nil {
			return err
		}
		key.tint = color.NRGBA64{
			R: uint16(math.Round(fill[0] * 65535)),
			G: uint16(math.Round(fill[1] * 65535)),
			B: uint16(math.Round(fill[2] * 65535)),
			A: 65535,
		}
	}
	id := ""
	for _, resource := range p.imageIDs[key] {
		if pdfgo.EqualObject(resource.space, source.ColorSpace) {
			id = resource.id
			break
		}
	}
	streamCached := id != ""
	var contentKey pdfImageContentKey
	cacheable := false
	if id == "" {
		contentKey, cacheable, err = p.imageContentKey(source, key)
		if err != nil {
			return err
		}
		if cacheable {
			if p.imageContents == nil {
				p.imageContents = newRenderCache[pdfImageContentKey, pdfImageContent](p.runtime, 8<<20)
			}
			if cached, found := p.imageContents.get(contentKey); found && cached.matches(source, contentKey.resourceKey) {
				id = cached.id
			}
		}
	}
	if id == "" {
		var data []byte
		var decoded image.Image
		var size image.Point
		var format string
		var checksum [32]byte
		prepared := false
		optimized := false
		var sharedEntry *pdfSharedImageEntry
		sharedOwner := false
		if allowRefKey && p.sharedImages != nil && key.process == "" && p.sharedImages.shouldCache(key.ref) {
			sharedEntry, sharedOwner = p.sharedImages.acquire(key, source.ColorSpace)
			if !sharedOwner {
				select {
				case <-sharedEntry.done:
					if sharedEntry.err != nil {
						return sharedEntry.err
					}
					data, size, format, checksum, prepared, optimized = sharedEntry.data, sharedEntry.size, sharedEntry.format, sharedEntry.checksum, sharedEntry.prepared, sharedEntry.optimized
				case <-p.ctx.Done():
					return p.ctx.Err()
				}
			}
		}
		if len(data) == 0 {
			var encodeErr error
			preferJPEG := false
			workers := max(1, p.imageWorkers)
			pngLevel := p.pngCompressionLevel()
			effectiveSource := source
			effectiveSize := key.size
			rawInfo, rawErr := source.RawEncodingInfo(p.ctx)
			if rawErr != nil {
				if p.ctx.Err() != nil {
					encodeErr = p.ctx.Err()
				}
				rawInfo = pdfgo.ImageRawEncodingInfo{}
			}
			hasRealSMask := false
			smaskMaxBits := 0
			if encodeErr == nil && !source.ImageMask && source.SoftMask != nil && source.Mask == nil {
				smask, _, smErr := source.SoftMaskImageContext(p.ctx)
				if smErr != nil {
					if p.ctx.Err() != nil {
						encodeErr = p.ctx.Err()
					}
				} else if smask != nil {
					opaqueSM, opErr := pdfSoftMaskAllOpaque(p.ctx, smask)
					if opErr != nil {
						encodeErr = opErr
					} else if opaqueSM {
						stripped := *source
						stripped.SoftMask = nil
						effectiveSource = &stripped
						if effectiveSize != (image.Point{}) && effectiveSize.X >= effectiveSource.Width && effectiveSize.Y >= effectiveSource.Height {
							effectiveSize = image.Point{}
						}
					} else {
						hasRealSMask = true
						smaskMaxBits = smask.BitsPerComponent
					}
				}
			}
			isCMYKOrICC4 := rawInfo.ColorSpaceName == "DeviceCMYK" || rawInfo.ColorSpaceName == "ICCBased" && rawInfo.Colors == 4
			pdfOpts := p.compression.pdfOptions()
			pdfOpts.SourceJPEG = rawInfo.IsJPEG
			if encodeErr == nil && key.process != "" {
				decoded, encodeErr = p.imageProcess(effectiveSource, key.process)
				if encodeErr == nil && effectiveSize != (image.Point{}) {
					decoded, encodeErr = pdfgo.ResizeImage(p.ctx, decoded, effectiveSize)
				}
			} else if encodeErr == nil {
				if !guarded {
					data, encodeErr = effectiveSource.JBIG2FileContext(p.ctx)
					if encodeErr == nil && len(data) == 0 {
						allowICCJPEG := rawErr == nil && pdfJPEGICCSpaceMatches(rawInfo)
						data, encodeErr = effectiveSource.JPEGFileWithOptions(p.ctx, pdfgo.JPEGFileOptions{
							AllowICCBased: allowICCJPEG,
							EmbedICC:      true,
						})
					}
					if encodeErr == nil && len(data) == 0 && !effectiveSource.ImageMask && p.compression.Mode != CompressionLossy {
						var hit bool
						data, format, size, decoded, hit, encodeErr = tryDirectBinaryJBIG2(p.ctx, effectiveSource, workers, pngLevel)
						if encodeErr == nil && hit {
							prepared = true
						}
					}
					allowCMYKTIFF := !rawInfo.IsJPEG
					if encodeErr == nil && len(data) == 0 && !effectiveSource.ImageMask && p.compression.Mode != CompressionLossy && allowCMYKTIFF {
						data, encodeErr = pdfEncodeCMYKTIFF(p.ctx, p.reader, effectiveSource, p.sharedImages, allowRefKey, p.fastPreview)
						if encodeErr == nil && len(data) != 0 {
							format, size, prepared, decoded = "tiff", image.Pt(effectiveSource.Width, effectiveSource.Height), true, nil
						}
					}
				}
				if encodeErr == nil && len(data) == 0 {
					preferJPEG, encodeErr = p.preferLossyPhotoJPEG(effectiveSource, rawInfo, key.process, hasRealSMask)
				}
				need8BitCMYKSMask := hasRealSMask && rawInfo.IsJPEG && isCMYKOrICC4 && effectiveSource.BitsPerComponent <= 8 && smaskMaxBits <= 8
				if encodeErr == nil && len(data) == 0 && (effectiveSource.ImageMask || effectiveSize != (image.Point{}) || p.compression.Mode == CompressionLossy || preferJPEG || need8BitCMYKSMask) {
					if decoded != nil {
						if effectiveSize != (image.Point{}) && decoded.Bounds().Size() != effectiveSize {
							decoded, encodeErr = pdfgo.ResizeImage(p.ctx, decoded, effectiveSize)
						}
					} else {
						decoded, encodeErr = effectiveSource.DecodeImageSizeContext(p.ctx, effectiveSize)
					}
					if encodeErr == nil && decoded != nil && !effectiveSource.ImageMask && effectiveSource.BitsPerComponent <= 8 && (!hasRealSMask || smaskMaxBits <= 8) && (preferJPEG || need8BitCMYKSMask || p.compression.Mode == CompressionLossy) {
						decoded, encodeErr = pdfDowncastNRGBA8(p.ctx, decoded)
					}
				}
			}
			if encodeErr == nil && effectiveSource.ImageMask {
				decoded = &codecpdf.StencilImage{Source: decoded, Fill: key.tint}
			}
			if encodeErr == nil && len(data) == 0 && decoded != nil && !effectiveSource.ImageMask && p.compression.Mode == CompressionLossy {
				data, encodeErr = pdfgo.EncodeImageResource(p.ctx, decoded, pdfOpts)
				if encodeErr == nil {
					optimized = true
				} else if errors.Is(encodeErr, io.ErrShortBuffer) {
					encodeErr = nil
				}
			}
			var stats pdfImageStats
			hasStats := false
			if encodeErr == nil && len(data) == 0 && decoded != nil {
				stats = pdfInspectImage(decoded)
				hasStats = true
			}
			if encodeErr == nil && len(data) == 0 && decoded != nil && preferJPEG && stats.opaque {
				var isJPEG bool
				data, isJPEG, encodeErr = encodeLossyPhotoCandidate(p.ctx, decoded, workers, p.fastPreview)
				if encodeErr == nil {
					size = decoded.Bounds().Size()
					if isJPEG {
						format, prepared, decoded = "jpeg", true, nil
					} else {
						format, prepared = "png", !stats.binary
					}
				}
			}
			if encodeErr == nil && len(data) == 0 {
				encoded := acquirePDFEncodeBuf()
				if decoded != nil {
					if !hasStats {
						stats = pdfInspectImage(decoded)
					}
					encodeErr = encodePDFPNGInspectContext(p.ctx, encoded, decoded, stats, workers, pngLevel, p.fastPreview)
					if encodeErr == nil {
						data, format, size = bytes.Clone(encoded.Bytes()), "png", decoded.Bounds().Size()
						prepared = !stats.binary
					}
				} else {
					preserveICC := p.warning != nil || effectiveSource.Intent == "" || effectiveSource.Intent == "RelativeColorimetric"
					encodeErr = effectiveSource.EncodePNGWithOptions(p.ctx, encoded, pdfgo.PNGEncodeOptions{
						CompressionLevel: pngLevel,
						AllowTRNS:        true,
						PreserveICC:      preserveICC,
					})
					if encodeErr == nil {
						data = bytes.Clone(encoded.Bytes())
						if pngSize, bitDepth, colorType, ok := pdfInspectPNGHeader(data); ok {
							size, format = pngSize, "png"
							if colorType == 2 || colorType == 4 || colorType == 6 || bitDepth == 16 {
								prepared = true
							}
						}
					}
				}
				releasePDFEncodeBuf(encoded)
			}
			if encodeErr == nil && !effectiveSource.ImageMask && p.compression.Mode == CompressionLossy {
				if !optimized {
					data, encodeErr = pdfgo.OptimizeImageResource(p.ctx, data, pdfOpts, effectiveSize)
					if encodeErr == nil {
						optimized, prepared, format = true, false, ""
					}
				} else {
					prepared, format = false, ""
				}
				decoded = nil
			}
			if encodeErr == nil && prepared {
				checksum = sha256.Sum256(data)
			}
			if sharedOwner {
				p.sharedImages.finish(key, sharedEntry, data, size, format, checksum, prepared, optimized, encodeErr)
			}
			if encodeErr != nil {
				return encodeErr
			}
		}
		prevResLen := len(p.editor.resources)
		markedOptimized := false
		if prepared {
			id, err = p.editor.addOwnedPreparedImageContext(p.ctx, data, size, format, checksum)
			if err == nil && p.workerImageChecksums != nil {
				p.workerImageChecksums[id] = checksum
			}
		} else {
			id, err = p.editor.addDecodedImageContext(p.ctx, data, decoded)
			if err == nil && len(p.editor.resources) > prevResLen {
				stored := p.editor.resources[len(p.editor.resources)-1]
				if stored.image != nil && stored.image.ID == id && (p.workerImageChecksums != nil || optimized) {
					sum := sha256.Sum256(stored.data)
					if p.workerImageChecksums != nil {
						p.workerImageChecksums[id] = sum
					}
					if optimized {
						p.editor.markOptimizedImageHash(sum, p.compression)
						markedOptimized = true
					}
				}
			}
		}
		if err != nil {
			return err
		}
		if optimized && !markedOptimized && len(p.editor.resources) > prevResLen {
			p.editor.markOptimizedImage(id, p.compression)
		}
		if cacheable && !p.ephemeral {
			if contentKey.resourceKey != "" {
				p.imageContents.put(contentKey, pdfImageContent{resourceKey: contentKey.resourceKey, id: id}, 512)
			} else {
				p.imageContents.put(contentKey, pdfImageContent{source: source, id: id}, len(source.Stream.Data)+65536)
			}
		}
	}
	if !streamCached {
		if p.imageIDs == nil {
			p.imageIDs = map[pdfImageKey][]pdfImageResource{}
		}
		p.imageIDs[key] = append(p.imageIDs[key], pdfImageResource{space: source.ColorSpace, id: id})
	}
	return p.appendImage(mark, id)
}

// appendImage 定位已注册的图像资源，保留透明度与裁剪
// 入参: mark 图像绘制信息, id 资源编号
// 返回: error 裁剪错误
func (p *pdfImporter) appendImage(mark pdfgo.ImageMark, id string) error {
	m := p.matrix.Mul(mark.Matrix).Mul(pdfgo.Matrix{1, 0, 0, -1, 0, 1})
	box := pdfBounds([]pdfgo.Point{m.Apply(pdfgo.Point{}), m.Apply(pdfgo.Point{X: 1}), m.Apply(pdfgo.Point{Y: 1}), m.Apply(pdfgo.Point{X: 1, Y: 1})})
	alpha := int(math.Round(mark.Style.Fill.Alpha * 255))
	clips, err := p.clips(mark.Style.Clips, box)
	if err != nil {
		return err
	}
	var interpolate *bool
	if mark.Image.Interpolate {
		enabled := true
		interpolate = &enabled
	}
	object := ImageObject{Boundary: pdfBoundary(box), ResourceID: id, CTM: pdfMatrixNumbers(m[0], m[1], m[2], m[3], m[4]-box.X, m[5]-box.Y), Alpha: &alpha, Clips: clips, interpolate: interpolate}
	p.appendSequenceObject(GraphicObject{Type: "ImageObject", ImageObject: &object}, mark.Sequence)
	p.report.ImageObjects++
	return nil
}

// imageEffectiveDimensions 计算图像及其外部遮罩流合并后的有效像素尺寸
// 入参: source PDF源图像
// 返回: int 有效宽度, int 有效高度
func (p *pdfImporter) imageEffectiveDimensions(source *pdfgo.Image) (int, int) {
	if source == nil {
		return 0, 0
	}
	w, h := source.Width, source.Height
	for _, maskObj := range [2]pdfgo.Object{source.SoftMask, source.Mask} {
		if maskObj == nil || p.reader == nil {
			continue
		}
		resolved, err := p.reader.Resolve(maskObj)
		if err != nil {
			continue
		}
		stream, ok := resolved.(*pdfgo.Stream)
		if !ok || stream == nil || stream.Dictionary == nil {
			continue
		}
		mwObj, _ := p.reader.Resolve(stream.Dictionary["Width"])
		mhObj, _ := p.reader.Resolve(stream.Dictionary["Height"])
		if mw, ok := mwObj.(pdfgo.Integer); ok && int(mw) > w {
			w = int(mw)
		}
		if mh, ok := mhObj.(pdfgo.Integer); ok && int(mh) > h {
			h = int(mh)
		}
	}
	return w, h
}

// guardImageSize 对像素总量超限或等效DPI极高的巨图计算安全降采样尺寸
// 入参: effW 有效宽度, effH 有效高度, markMatrix 图像页面变换矩阵
// 返回: image.Point 降采样目标尺寸，无需护栏时返回零值
func (p *pdfImporter) guardImageSize(effW, effH int, markMatrix pdfgo.Matrix) image.Point {
	if effW <= 0 || effH <= 0 {
		return image.Point{}
	}
	effPixels := uint64(effW) * uint64(effH)
	m := p.matrix.Mul(markMatrix)
	scaleBoost := max(1.0, p.imageScaleBoost)
	drawWMM := math.Hypot(m[0], m[1]) * scaleBoost
	drawHMM := math.Hypot(m[2], m[3]) * scaleBoost
	effDPI := 0.0
	if drawWMM > 0 && drawHMM > 0 {
		effDPI = math.Max(float64(effW)/(drawWMM/25.4), float64(effH)/(drawHMM/25.4))
	}
	if effPixels <= pdfMaxSafeImagePixels && (effPixels <= pdfExtremeDPIPixels || effDPI <= pdfExtremeDPIThreshold) {
		return image.Point{}
	}
	gw, gh := effW, effH
	if drawWMM > 0 && drawHMM > 0 {
		targetDPI := math.Max(p.rasterDPI, pdfGuardMinDPI)
		tw := math.Ceil(drawWMM * targetDPI / 25.4)
		th := math.Ceil(drawHMM * targetDPI / 25.4)
		if finite(tw) && finite(th) && tw > 0 && th > 0 {
			scale := math.Max(tw/float64(effW), th/float64(effH))
			if scale < 1 {
				gw = max(1, int(math.Ceil(float64(effW)*scale)))
				gh = max(1, int(math.Ceil(float64(effH)*scale)))
			}
		}
	}
	if uint64(gw)*uint64(gh) > pdfGuardTargetPixels {
		scale := math.Sqrt(float64(pdfGuardTargetPixels) / float64(uint64(gw)*uint64(gh)))
		gw = max(1, int(math.Floor(float64(gw)*scale)))
		gh = max(1, int(math.Floor(float64(gh)*scale)))
	}
	if gw >= effW && gh >= effH {
		return image.Point{}
	}
	return image.Point{X: gw, Y: gh}
}

// preferLossyPhotoJPEG 判断默认导入模式下是否将原生不透明8位有损照片编码为高质量JPEG
// 入参: source 源图像, rawInfo 原始编码信息, process 原生过程色输出空间, hasRealSMask 是否携带真实半透明软遮罩
// 返回: bool 是否优先编码为高质量JPEG, error 取消错误
func (p *pdfImporter) preferLossyPhotoJPEG(source *pdfgo.Image, rawInfo pdfgo.ImageRawEncodingInfo, process pdfgo.Name, hasRealSMask bool) (bool, error) {
	if p.compression.Mode != CompressionUnchanged || process != "" || source == nil || source.ImageMask || source.Mask != nil || hasRealSMask || source.SoftMask != nil || source.BitsPerComponent != 8 {
		return false, nil
	}
	jpx, jxl, dct := rawInfo.IsJPX, false, rawInfo.IsJPEG
	if !jpx && !dct {
		jpx, jxl, dct = pdfImageLossyFilter(p.reader, source)
	}
	if !jpx && !jxl && !dct {
		return false, nil
	}
	pixels := int64(source.Width) * int64(source.Height)
	minPixels := int64(pdfPhotoMinPixels)
	if dct {
		minPixels = pdfJPEGMinPixels
	}
	if pixels < minPixels {
		return false, nil
	}
	if family, err := source.ColorSpaceFamily(); err != nil || family == "Indexed" {
		return false, nil
	}
	if masked, err := source.HasMask(); err != nil || masked {
		return false, nil
	}
	if jpx {
		lossless, maxBitDepth, err := pdfJPXLosslessInfo(p.ctx, source)
		if err != nil {
			if p.ctx.Err() != nil {
				return false, p.ctx.Err()
			}
			return false, nil
		}
		if lossless || maxBitDepth != 8 {
			return false, nil
		}
	}
	if jxl {
		lossless, maxBitDepth, err := source.JXLLosslessContext(p.ctx)
		if err != nil {
			if p.ctx.Err() != nil {
				return false, p.ctx.Err()
			}
			return false, nil
		}
		if lossless || maxBitDepth != 8 {
			return false, nil
		}
	}
	return true, nil
}

// imageContentKey 优先复用pdfgo稳定资源指纹，缺失时对无间接依赖小图像回退128位内容指纹
// 入参: source 图像描述, key 流缓存键
// 返回: pdfImageContentKey 内容键, bool 是否可复用, error 取消错误
func (p *pdfImporter) imageContentKey(source *pdfgo.Image, key pdfImageKey) (pdfImageContentKey, bool, error) {
	if source == nil || source.Stream == nil {
		return pdfImageContentKey{}, false, nil
	}
	if err := p.ctx.Err(); err != nil {
		return pdfImageContentKey{}, false, err
	}
	if rk := source.ResourceKey(); rk != "" {
		return pdfImageContentKey{
			resourceKey: rk,
			intent:      key.intent,
			process:     key.process,
			tint:        key.tint,
			size:        key.size,
		}, true, nil
	}
	if len(source.Stream.Data) > 1<<20 {
		return pdfImageContentKey{}, false, nil
	}
	budget := pdfImageValueBudget{nodes: 256, bytes: 65536}
	if !pdfImageDirectValue(source.Stream.Dictionary, &budget) ||
		!pdfImageDirectValue(source.ColorSpace, &budget) ||
		!pdfImageDirectValue(source.Decode, &budget) ||
		!pdfImageDirectValue(source.Mask, &budget) ||
		!pdfImageDirectValue(source.SoftMask, &budget) {
		return pdfImageContentKey{}, false, p.ctx.Err()
	}
	if err := p.ctx.Err(); err != nil {
		return pdfImageContentKey{}, false, err
	}
	return pdfImageContentKey{
		data:    pdfFastHash128(source.Stream.Data),
		dataLen: len(source.Stream.Data),
		intent:  key.intent,
		process: key.process,
		tint:    key.tint,
		size:    key.size,
	}, true, nil
}

// imageProcessModel 选择与页面原生过程色一致的图像输出，已等价的备用色沿用现有编码路径
// 入参: source 源图像
// 返回: pdfgo.Name 原生输出空间，无需重映射时为空, error 色料解析错误
func (p *pdfImporter) imageProcessModel(source *pdfgo.Image) (pdfgo.Name, error) {
	space := p.compositeSpace
	if source.ImageMask || !space.Device() {
		return "", nil
	}
	colorants, err := source.ColorantSpace()
	if err != nil {
		return "", err
	}
	device, err := pdfgo.NewColorantDevice(space, nil)
	if err != nil {
		return "", err
	}
	process := colorants.PrepareProcess(device, space, false)
	if process == nil || process.Mask() == ([4]bool{}) || process.AlternateEquivalent() {
		return "", nil
	}
	return space.Model, nil
}

// imageProcess 复用源分量并保留原始分辨率，颜色变换随编码逐像素执行
// 入参: source 源图像, model 原生设备空间
// 返回: image.Image 只读图像, error 解码或分量映射错误
func (p *pdfImporter) imageProcess(source *pdfgo.Image, model pdfgo.Name) (image.Image, error) {
	cache := p.compositingCache()
	space, err := pdfgo.NewDeviceColorSpace(model)
	if err != nil {
		return nil, err
	}
	process, err := cache.imageProcess(p, source, space, false)
	if err != nil {
		return nil, err
	}
	if process == nil {
		return nil, fmt.Errorf("invalid native PDF image process space %s", model)
	}
	return &codecpdf.NativeImage{Source: process, Space: space}, nil
}

// imageProcess 复用同组原生采样，仅在需要备用颜色时保留完整分量
// 入参: importer 导入器, source 源图像, space 组混合空间, softMask 是否用于软蒙版
// 返回: *pdfgo.ImageProcess 原生采样，需要备用色时为nil, error 解码或布局错误
func (c *pdfCompositeCache) imageProcess(importer *pdfImporter, source *pdfgo.Image, space *pdfgo.ColorSpace, softMask bool) (*pdfgo.ImageProcess, error) {
	key := pdfImageProcessKey{image: source, space: space, softMask: softMask}
	if process, found := c.imageProcesses[key]; found {
		return process, nil
	}
	var device *pdfgo.ColorantDevice
	if space != nil && space.Device() {
		var err error
		device, err = pdfgo.NewColorantDevice(space, nil)
		if err != nil {
			return nil, err
		}
	}
	var process *pdfgo.ImageProcess
	var err error
	if components := c.images[source]; components != nil {
		process, err = components.PrepareProcess(device, space, softMask)
	} else {
		process, err = source.DecodeProcessContext(importer.ctx, device, space, softMask)
	}
	if err != nil {
		return nil, err
	}
	if c.imageProcesses == nil {
		c.imageProcesses = make(map[pdfImageProcessKey]*pdfgo.ImageProcess)
	}
	c.imageProcesses[key] = process
	return process, nil
}
