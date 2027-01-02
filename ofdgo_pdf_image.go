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
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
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

// PDF原生有损照片防膨胀JPEG编码、软遮罩快速探测上限与共享图像缓存预算参数
const (
	pdfPhotoJPEGQuality       = 92
	pdfPhotoMinPixels         = 65536
	pdfJPEGMinPixels          = 1024
	pdfSoftMaskProbeMaxPixels = 32 << 20
	pdfSharedImageMaxBudget   = 32 << 20
	pdfSharedRefHubIDLimit    = 4096
)

// pdfSharedPNGEncoderOnce与pdfSharedPNGEncoderVal按需复用并发安全的紧凑PNG编码器
var (
	pdfSharedPNGEncoderOnce sync.Once
	pdfSharedPNGEncoderVal  *gfxgo.PNGEncoder
)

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
	refHubIDs   map[pdfImageKey][]pdfImageResource
	refHubCount int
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

// detachPDFEncodeBuf 零拷贝移交合适容量的编码字节切片所有权，避免大图像重复bytes.Clone
// 入参: buf 刚完成编码的字节缓冲
// 返回: []byte 归调用方独立所有的字节切片
func detachPDFEncodeBuf(buf *bytes.Buffer) []byte {
	if buf == nil || buf.Len() == 0 {
		releasePDFEncodeBuf(buf)
		return nil
	}
	b := buf.Bytes()
	if len(b) >= 16<<10 || cap(b) <= len(b)*2+4096 {
		return b
	}
	cloned := bytes.Clone(b)
	releasePDFEncodeBuf(buf)
	return cloned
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

// pdfSoftMaskPaeth 按RFC 2083定义计算单通道PNG Paeth预测值
// 入参: a 左像素, b 上像素, c 左上像素
// 返回: byte Paeth预测字节
func pdfSoftMaskPaeth(a, b, c byte) byte {
	ia, ib, ic := int(a), int(b), int(c)
	p := ia + ib - ic
	pa := p - ia
	if pa < 0 {
		pa = -pa
	}
	pb := p - ib
	if pb < 0 {
		pb = -pb
	}
	pc := p - ic
	if pc < 0 {
		pc = -pc
	}
	if pa <= pb && pa <= pc {
		return a
	}
	if pb <= pc {
		return b
	}
	return c
}

// pdfSoftMaskStreamAllOpaque 对原始或单Flate编码的8位灰度软遮罩流式扫描检测全不透明，遇首字节非255立即早停
// 入参: ctx 取消Context, smask 分离提取的软遮罩图像
// 返回: bool 是否全不透明, bool 是否由流式快路得出确定结论, error 取消错误
func pdfSoftMaskStreamAllOpaque(ctx context.Context, smask *pdfgo.Image) (bool, bool, error) {
	if smask == nil || smask.Stream == nil || smask.ImageMask || smask.BitsPerComponent != 8 || smask.Width <= 0 || smask.Height <= 0 {
		return false, false, ctx.Err()
	}
	expected := int64(smask.Width) * int64(smask.Height)
	if expected <= 0 || uint64(expected) > pdfSoftMaskProbeMaxPixels {
		return false, false, ctx.Err()
	}
	info, err := smask.RawEncodingInfo(ctx)
	if err != nil {
		return false, false, ctx.Err()
	}
	if !info.DefaultDecode || (info.Colors != 0 && info.Colors != 1) || (info.ColorSpaceName != "" && info.ColorSpaceName != "DeviceGray") {
		return false, false, ctx.Err()
	}
	data := smask.Stream.Data
	if len(data) == 0 {
		return false, false, ctx.Err()
	}
	if len(info.Filters) == 0 {
		if int64(len(data)) < expected {
			return false, false, ctx.Err()
		}
		for i := int64(0); i < expected; i++ {
			if i&16383 == 0 {
				if err := ctx.Err(); err != nil {
					return false, false, err
				}
			}
			if data[i] != 255 {
				return false, true, nil
			}
		}
		return true, true, nil
	}
	if !info.IsSingleFlate {
		return false, false, ctx.Err()
	}
	if info.Predictor <= 1 {
		zr, zErr := gfxgo.AcquireZlibReader(bytes.NewReader(data))
		if zErr != nil {
			return false, false, ctx.Err()
		}
		defer gfxgo.ReleaseZlibReader(zr)
		var buf [4096]byte
		var total int64
		for total < expected {
			if err := ctx.Err(); err != nil {
				return false, false, err
			}
			n, rErr := zr.Read(buf[:])
			if n > 0 {
				check := int(min(int64(n), expected-total))
				for i := range check {
					if buf[i] != 255 {
						return false, true, nil
					}
				}
				total += int64(check)
			}
			if rErr == io.EOF {
				break
			}
			if rErr != nil {
				return false, false, ctx.Err()
			}
		}
		if total >= expected {
			return true, true, nil
		}
		return false, false, ctx.Err()
	}
	if info.Predictor >= 10 && info.Predictor <= 15 {
		var dp pdfgo.Dictionary
		switch raw := smask.Stream.Dictionary["DecodeParms"].(type) {
		case pdfgo.Dictionary:
			dp = raw
		case pdfgo.Array:
			if len(raw) == 0 {
				return false, false, ctx.Err()
			}
			d, ok := raw[len(raw)-1].(pdfgo.Dictionary)
			if !ok {
				return false, false, ctx.Err()
			}
			dp = d
		default:
			return false, false, ctx.Err()
		}
		if v, exists := dp["Colors"]; exists {
			n, ok := v.(pdfgo.Integer)
			if !ok || n != 1 {
				return false, false, ctx.Err()
			}
		}
		if v, exists := dp["BitsPerComponent"]; exists {
			n, ok := v.(pdfgo.Integer)
			if !ok || n != 8 {
				return false, false, ctx.Err()
			}
		}
		cols := 1
		if v, exists := dp["Columns"]; exists {
			n, ok := v.(pdfgo.Integer)
			if !ok {
				return false, false, ctx.Err()
			}
			cols = int(n)
		}
		if cols != smask.Width {
			return false, false, ctx.Err()
		}
		zr, zErr := gfxgo.AcquireZlibReader(bytes.NewReader(data))
		if zErr != nil {
			return false, false, ctx.Err()
		}
		defer gfxgo.ReleaseZlibReader(zr)
		w := smask.Width
		rawRow := make([]byte, w+1)
		prevRow := make([]byte, w)
		curRow := make([]byte, w)
		for y := range smask.Height {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return false, false, err
				}
			}
			if _, rErr := io.ReadFull(zr, rawRow); rErr != nil {
				return false, false, ctx.Err()
			}
			src := rawRow[1:]
			switch rawRow[0] {
			case 0:
				copy(curRow, src)
			case 1:
				var left byte
				for x := range w {
					left += src[x]
					curRow[x] = left
				}
			case 2:
				for x := range w {
					curRow[x] = src[x] + prevRow[x]
				}
			case 3:
				var left byte
				for x := range w {
					curRow[x] = src[x] + byte((int(left)+int(prevRow[x]))>>1)
					left = curRow[x]
				}
			case 4:
				var left, upLeft byte
				for x := range w {
					up := prevRow[x]
					curRow[x] = src[x] + pdfSoftMaskPaeth(left, up, upLeft)
					left = curRow[x]
					upLeft = up
				}
			default:
				return false, false, ctx.Err()
			}
			for x := range w {
				if curRow[x] != 255 {
					return false, true, nil
				}
			}
			prevRow, curRow = curRow, prevRow
		}
		return true, true, nil
	}
	return false, false, ctx.Err()
}

// pdfSoftMaskImageOpaque 检查已解码灰度软遮罩图像是否全不透明，遇首非255像素即早停
// 入参: ctx 取消Context, decoded 已解码软遮罩图像
// 返回: bool 是否全不透明, error 取消错误
func pdfSoftMaskImageOpaque(ctx context.Context, decoded image.Image) (bool, error) {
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

// pdfSoftMaskAllOpaque 快速检测8位及以下灰度软遮罩是否所有像素均为完全不透明，优先流式早停并在回退解码时透传已解码像素
// 入参: ctx 取消Context, smask 分离提取的软遮罩图像, allowDecode 非流式可判时是否允许解码整张软遮罩
// 返回: bool 是否全不透明, image.Image 回退解码得到的软遮罩像素（未解码或全不透明时为nil）, error 取消错误
func pdfSoftMaskAllOpaque(ctx context.Context, smask *pdfgo.Image, allowDecode bool) (bool, image.Image, error) {
	if smask == nil || smask.ImageMask || smask.BitsPerComponent > 8 || smask.Width <= 0 || smask.Height <= 0 {
		return false, nil, ctx.Err()
	}
	if uint64(smask.Width)*uint64(smask.Height) > pdfSoftMaskProbeMaxPixels {
		return false, nil, ctx.Err()
	}
	opaque, decided, err := pdfSoftMaskStreamAllOpaque(ctx, smask)
	if err != nil {
		return false, nil, err
	}
	if decided {
		return opaque, nil, nil
	}
	if !allowDecode {
		return false, nil, ctx.Err()
	}
	decoded, decErr := smask.DecodeImageContext(ctx)
	if decErr != nil {
		if ctx.Err() != nil {
			return false, nil, ctx.Err()
		}
		return false, nil, nil
	}
	opaque, err = pdfSoftMaskImageOpaque(ctx, decoded)
	if err != nil {
		return false, nil, err
	}
	if opaque {
		return true, nil, nil
	}
	return false, decoded, nil
}

// pdfApplyDecodedSoftMask 将已解码的同尺寸灰度软遮罩单遍批处理融合至主图像Alpha通道，切片快路与大图分核并行避免装箱与二次遍历
// 入参: ctx 取消Context, base 主图像像素, smask 已解码灰度软遮罩像素
// 返回: image.Image 合成后的NRGBA图像, bool 是否适用原地复用合成, error 取消错误
func pdfApplyDecodedSoftMask(ctx context.Context, base, smask image.Image) (image.Image, bool, error) {
	if base == nil || smask == nil {
		return base, false, ctx.Err()
	}
	bb := base.Bounds()
	sb := smask.Bounds()
	w, h := bb.Dx(), bb.Dy()
	if w <= 0 || h <= 0 || sb.Dx() != w || sb.Dy() != h {
		return base, false, ctx.Err()
	}
	if _, is16 := base.(*image.NRGBA64); is16 {
		return base, false, ctx.Err()
	}
	if _, isG16 := base.(*image.Gray16); isG16 {
		return base, false, ctx.Err()
	}
	if _, isRGBA64 := base.(*image.RGBA64); isRGBA64 {
		return base, false, ctx.Err()
	}
	var dst *image.NRGBA
	inPlace := false
	if nrgba, ok := base.(*image.NRGBA); ok {
		dst = nrgba
		inPlace = true
	} else {
		dst = image.NewNRGBA(image.Rect(0, 0, w, h))
	}
	smGray, isGray := smask.(*image.Gray)
	smAlpha, isAlpha := smask.(*image.Alpha)
	smNRGBA, isSMNRGBA := smask.(*image.NRGBA)
	smRGBA, isSMRGBA := smask.(*image.RGBA)
	baseRGBA, isBaseRGBA := base.(*image.RGBA)
	baseGray, isBaseGray := base.(*image.Gray)
	mulRowAlpha := func(dRow []byte, y int) {
		if isGray {
			gOff := smGray.PixOffset(sb.Min.X, sb.Min.Y+y)
			gRow := smGray.Pix[gOff : gOff+w]
			x := 0
			for ; x+4 <= w; x += 4 {
				d4 := dRow[x*4 : x*4+16]
				m0, m1, m2, m3 := gRow[x], gRow[x+1], gRow[x+2], gRow[x+3]
				if a0 := d4[3]; a0 == 255 {
					d4[3] = m0
				} else if m0 != 255 {
					d4[3] = uint8((uint32(a0)*uint32(m0) + 127) / 255)
				}
				if a1 := d4[7]; a1 == 255 {
					d4[7] = m1
				} else if m1 != 255 {
					d4[7] = uint8((uint32(a1)*uint32(m1) + 127) / 255)
				}
				if a2 := d4[11]; a2 == 255 {
					d4[11] = m2
				} else if m2 != 255 {
					d4[11] = uint8((uint32(a2)*uint32(m2) + 127) / 255)
				}
				if a3 := d4[15]; a3 == 255 {
					d4[15] = m3
				} else if m3 != 255 {
					d4[15] = uint8((uint32(a3)*uint32(m3) + 127) / 255)
				}
			}
			for ; x < w; x++ {
				m := gRow[x]
				dp := x*4 + 3
				a := dRow[dp]
				if a == 255 {
					dRow[dp] = m
				} else if m != 255 {
					dRow[dp] = uint8((uint32(a)*uint32(m) + 127) / 255)
				}
			}
			return
		}
		if isAlpha {
			aOff := smAlpha.PixOffset(sb.Min.X, sb.Min.Y+y)
			aRow := smAlpha.Pix[aOff : aOff+w]
			for x := range w {
				m := aRow[x]
				dp := x*4 + 3
				a := dRow[dp]
				if a == 255 {
					dRow[dp] = m
				} else if m != 255 {
					dRow[dp] = uint8((uint32(a)*uint32(m) + 127) / 255)
				}
			}
			return
		}
		if isSMNRGBA {
			sRow := smNRGBA.Pix[smNRGBA.PixOffset(sb.Min.X, sb.Min.Y+y):]
			for x := range w {
				m := sRow[x*4]
				dp := x*4 + 3
				a := dRow[dp]
				if a == 255 {
					dRow[dp] = m
				} else if m != 255 {
					dRow[dp] = uint8((uint32(a)*uint32(m) + 127) / 255)
				}
			}
			return
		}
		if isSMRGBA {
			sRow := smRGBA.Pix[smRGBA.PixOffset(sb.Min.X, sb.Min.Y+y):]
			for x := range w {
				m := sRow[x*4]
				dp := x*4 + 3
				a := dRow[dp]
				if a == 255 {
					dRow[dp] = m
				} else if m != 255 {
					dRow[dp] = uint8((uint32(a)*uint32(m) + 127) / 255)
				}
			}
			return
		}
		for x := range w {
			r, _, _, _ := smask.At(sb.Min.X+x, sb.Min.Y+y).RGBA()
			m := uint8(r >> 8)
			dp := x*4 + 3
			a := dRow[dp]
			if a == 255 {
				dRow[dp] = m
			} else if m != 255 {
				dRow[dp] = uint8((uint32(a)*uint32(m) + 127) / 255)
			}
		}
	}
	processBand := func(y0, y1 int) error {
		hasCancel := ctx != nil && ctx.Done() != nil
		for y := y0; y < y1; y++ {
			if hasCancel && (y&63) == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			dOff := dst.PixOffset(dst.Rect.Min.X, dst.Rect.Min.Y+y)
			dRow := dst.Pix[dOff : dOff+w*4]
			if !inPlace {
				if isBaseGray && isGray {
					sOff := baseGray.PixOffset(bb.Min.X, bb.Min.Y+y)
					sRow := baseGray.Pix[sOff : sOff+w]
					gOff := smGray.PixOffset(sb.Min.X, sb.Min.Y+y)
					gRow := smGray.Pix[gOff : gOff+w]
					for x := range w {
						g := sRow[x]
						dp := x * 4
						dRow[dp], dRow[dp+1], dRow[dp+2], dRow[dp+3] = g, g, g, gRow[x]
					}
					continue
				}
				if isBaseRGBA && isGray {
					sOff := baseRGBA.PixOffset(bb.Min.X, bb.Min.Y+y)
					sRow := baseRGBA.Pix[sOff : sOff+w*4]
					gOff := smGray.PixOffset(sb.Min.X, sb.Min.Y+y)
					gRow := smGray.Pix[gOff : gOff+w]
					for x := range w {
						sp := x * 4
						a := sRow[sp+3]
						m := gRow[x]
						switch a {
						case 0:
							dRow[sp], dRow[sp+1], dRow[sp+2], dRow[sp+3] = 0, 0, 0, 0
						case 255:
							dRow[sp], dRow[sp+1], dRow[sp+2], dRow[sp+3] = sRow[sp], sRow[sp+1], sRow[sp+2], m
						default:
							ai := int(a)
							half := ai >> 1
							dRow[sp] = uint8(min(255, (int(sRow[sp])*255+half)/ai))
							dRow[sp+1] = uint8(min(255, (int(sRow[sp+1])*255+half)/ai))
							dRow[sp+2] = uint8(min(255, (int(sRow[sp+2])*255+half)/ai))
							if m == 255 {
								dRow[sp+3] = a
							} else {
								dRow[sp+3] = uint8((uint32(a)*uint32(m) + 127) / 255)
							}
						}
					}
					continue
				}
				if isBaseGray {
					sOff := baseGray.PixOffset(bb.Min.X, bb.Min.Y+y)
					sRow := baseGray.Pix[sOff : sOff+w]
					for x := range w {
						g := sRow[x]
						dp := x * 4
						dRow[dp], dRow[dp+1], dRow[dp+2], dRow[dp+3] = g, g, g, 255
					}
				} else {
					baseimage.CopyRowToNRGBA(dRow, base, bb.Min.Y+y)
				}
			}
			mulRowAlpha(dRow, y)
		}
		return nil
	}
	workers := conversionWorkers(ctx)
	if workers > 1 && int64(w)*int64(h) >= 65536 && h >= 16 {
		if workers > h/8 {
			workers = max(1, h/8)
		}
		var wg sync.WaitGroup
		var firstErr error
		var errOnce sync.Once
		for wi := range workers {
			y0 := wi * h / workers
			y1 := (wi + 1) * h / workers
			if y0 >= y1 {
				continue
			}
			wg.Add(1)
			go func(start, end int) {
				defer wg.Done()
				if err := processBand(start, end); err != nil {
					errOnce.Do(func() { firstErr = err })
				}
			}(y0, y1)
		}
		wg.Wait()
		if firstErr != nil {
			return nil, false, firstErr
		}
		return dst, true, nil
	}
	if err := processBand(0, h); err != nil {
		return nil, false, err
	}
	return dst, true, nil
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
		level = 3
	}
	maxProbe := int64(0)
	if fastPreview || level <= 1 || !stats.gray && stats.manyColors {
		maxProbe = -1
	}
	return gfxgo.EncodePNGContext(ctx, dst, img, gfxgo.PNGEncodeOptions{
		CompressionLevel: level,
		Workers:          workers,
		Encoder:          getPDFSharedPNGEncoder(),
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

// pdfEncodeCMYKTIFF 对直接四色图像编码无损TIFF，单级Flate走零重压缩封壳，其余路径走跨页共享分量与统一无损压缩
// 入参: ctx 取消上下文, reader PDF阅读器, source PDF源图像, sharedImages 跨Goroutine共享图像缓存, allowRefKey 是否允许主文档引用去重, fastPreview 是否快速预览档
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
	if direct, ok, err := codecpdf.TryEncodeDirectCMYKFlateTIFF(ctx, reader, source); err != nil {
		return nil, err
	} else if ok {
		return direct, nil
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
	flateLevel := 1
	if !fastPreview {
		flateLevel = 3
	}
	return codecpdf.EncodeCMYKTIFFComponents(ctx, reader, source, components, flateLevel)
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

// getPDFSharedPNGEncoder 按需返回跨调用复用的紧凑PNG编码器
// 返回: *gfxgo.PNGEncoder PNG编码器
func getPDFSharedPNGEncoder() *gfxgo.PNGEncoder {
	pdfSharedPNGEncoderOnce.Do(func() {
		pdfSharedPNGEncoderVal = gfxgo.NewPNGEncoder()
	})
	return pdfSharedPNGEncoderVal
}

// encodePDFPNGContext 使用gfxgo紧凑无损PNG编码器输出图像并复用全局压缩状态
// 入参: ctx 取消Context, dst 输出流, img 源图像, knownOpaque 是否确认全不透明, workers 并发工作数
// 返回: error 编码或取消错误
func encodePDFPNGContext(ctx context.Context, dst io.Writer, img image.Image, knownOpaque bool, workers int) error {
	return encodePDFPNGLevelContext(ctx, dst, img, knownOpaque, workers, 3)
}

// encodePDFPNGLevelContext 按指定无损压缩等级输出PNG图像并复用全局压缩状态
// 入参: ctx 取消Context, dst 输出流, img 源图像, knownOpaque 是否确认全不透明, workers 并发工作数, level 无损压缩等级
// 返回: error 编码或取消错误
func encodePDFPNGLevelContext(ctx context.Context, dst io.Writer, img image.Image, knownOpaque bool, workers, level int) error {
	if workers <= 0 {
		workers = 1
	}
	if level < 1 || level > 9 {
		level = 3
	}
	return gfxgo.EncodePNGContext(ctx, dst, img, gfxgo.PNGEncodeOptions{
		CompressionLevel: level,
		Workers:          workers,
		Encoder:          getPDFSharedPNGEncoder(),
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
	if err := encodePDFJPEGModeContext(ctx, jpgBuf, decoded, pdfPhotoJPEGQuality, workers, !fastPreview); err != nil {
		releasePDFEncodeBuf(jpgBuf)
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		releasePDFEncodeBuf(jpgBuf)
		return nil, false, err
	}
	if fastPreview {
		return detachPDFEncodeBuf(jpgBuf), true, nil
	}
	b := decoded.Bounds()
	pixels := int64(b.Dx()) * int64(b.Dy())
	if pixels < pdfPhotoMinPixels || pdfImageMostlyFlat(decoded) || int64(jpgBuf.Len())*4 >= pixels*3 {
		pngBuf := acquirePDFEncodeBuf()
		if err := encodePDFPNGContext(ctx, pngBuf, decoded, true, workers); err == nil && pngBuf.Len() <= jpgBuf.Len() {
			releasePDFEncodeBuf(jpgBuf)
			return detachPDFEncodeBuf(pngBuf), false, nil
		}
		releasePDFEncodeBuf(pngBuf)
		if err := ctx.Err(); err != nil {
			releasePDFEncodeBuf(jpgBuf)
			return nil, false, err
		}
	}
	return detachPDFEncodeBuf(jpgBuf), true, nil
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
	if err := jbig2.EncodeContext(ctx, jb2Buf, decoded, nil); err != nil {
		releasePDFEncodeBuf(jb2Buf)
		if ctx.Err() != nil {
			return nil, "", image.Point{}, nil, false, ctx.Err()
		}
		return nil, "", image.Point{}, decoded, false, nil
	}
	size := decoded.Bounds().Size()
	if uint64(size.X)*uint64(size.Y) < 4096 {
		pngBuf := acquirePDFEncodeBuf()
		if err := encodePDFPNGLevelContext(ctx, pngBuf, decoded, true, workers, pngLevel); err == nil && pngBuf.Len() <= jb2Buf.Len() {
			releasePDFEncodeBuf(jb2Buf)
			return detachPDFEncodeBuf(pngBuf), "png", size, nil, true, nil
		}
		releasePDFEncodeBuf(pngBuf)
		if ctx.Err() != nil {
			releasePDFEncodeBuf(jb2Buf)
			return nil, "", image.Point{}, nil, false, ctx.Err()
		}
	}
	return detachPDFEncodeBuf(jb2Buf), "jbig2", size, nil, true, nil
}

// lookupHubID 按PDF间接引用与参数在跨工作协程共享表中查询已分配的最终文档级图像ID，命中免解码编码与SHA-256
// 入参: key 图像流及参数键, space 有效颜色空间
// 返回: string 最终文档级图像ID, bool 是否命中
func (c *pdfSharedImageCache) lookupHubID(key pdfImageKey, space pdfgo.Object) (string, bool) {
	if c == nil || key.ref == (pdfgo.Reference{}) {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, item := range c.refHubIDs[key] {
		if pdfgo.EqualObject(item.space, space) {
			return item.id, true
		}
	}
	return "", false
}

// recordHubID 在有界容量内登记PDF间接引用对应的最终文档级图像ID供跨工作协程零拷贝复用
// 入参: key 图像流及参数键, space 有效颜色空间, id 最终文档级图像ID
func (c *pdfSharedImageCache) recordHubID(key pdfImageKey, space pdfgo.Object, id string) {
	if c == nil || key.ref == (pdfgo.Reference{}) || id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, item := range c.refHubIDs[key] {
		if pdfgo.EqualObject(item.space, space) {
			return
		}
	}
	if c.refHubCount >= pdfSharedRefHubIDLimit {
		clear(c.refHubIDs)
		c.refHubCount = 0
	}
	if c.refHubIDs == nil {
		c.refHubIDs = make(map[pdfImageKey][]pdfImageResource)
	}
	c.refHubIDs[key] = append(c.refHubIDs[key], pdfImageResource{space: space, id: id})
	c.refHubCount++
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
	clear(c.refHubIDs)
	c.refHubCount = 0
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
	if ctx == nil {
		ctx = context.Background()
	}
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
	var entry *pdfSharedCompEntry
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		var existing *pdfSharedCompEntry
		for _, item := range c.compEntries[key] {
			if pdfgo.EqualObject(item.colorSpace, img.ColorSpace) && pdfgo.EqualObject(item.decode, img.Decode) && pdfgo.EqualObject(item.mask, img.Mask) && pdfgo.EqualObject(item.softMask, img.SoftMask) {
				if item.elem != nil {
					c.compOrder.MoveToFront(item.elem)
				}
				existing = item
				break
			}
		}
		if existing != nil {
			c.mu.Unlock()
			select {
			case <-existing.done:
				if existing.err != nil && (errors.Is(existing.err, context.Canceled) || errors.Is(existing.err, context.DeadlineExceeded)) && ctx.Err() == nil {
					continue
				}
				return existing.comp, existing.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		entry = &pdfSharedCompEntry{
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
		break
	}
	completed := false
	defer func() {
		if !completed {
			c.mu.Lock()
			entry.err = fmt.Errorf("PDF image components decode aborted")
			c.removeCompEntryLocked(entry)
			close(entry.done)
			c.mu.Unlock()
		}
	}()
	comp, err := img.DecodeComponentsViewContext(ctx)
	c.mu.Lock()
	entry.comp, entry.err = comp, err
	limit := c.effectiveLimitLocked()
	if err != nil || comp == nil || limit <= 0 {
		c.removeCompEntryLocked(entry)
	} else {
		var cost64 uint64 = 4096
		if img.Width > 0 && img.Height > 0 {
			w64, h64 := uint64(img.Width), uint64(img.Height)
			if w64 > math.MaxUint64/4 || h64 > (math.MaxUint64/4)/w64 {
				cost64 = math.MaxUint64
			} else if pxCost := w64 * h64 * 4; pxCost > cost64 {
				cost64 = pxCost
			}
		}
		if len(comp.Pix) > 0 {
			pixCost := uint64(len(comp.Pix)) * 2
			if pixCost > cost64 {
				cost64 = pixCost
			}
		}
		if cost64 > uint64(limit) {
			c.removeCompEntryLocked(entry)
		} else {
			cost := int(cost64)
			c.evictCompLocked(limit - cost)
			entry.cost = cost
			entry.elem = c.compOrder.PushFront(entry)
			c.compUsed += cost
		}
	}
	completed = true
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
	return 3
}

// image 转换图像样本，不将整页或其他对象光栅化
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
	if id == "" && p.sharedHub != nil && allowRefKey && key.ref != (pdfgo.Reference{}) {
		if hubID, hit := p.sharedImages.lookupHubID(key, source.ColorSpace); hit {
			id = hubID
			p.recordHubImageShell(hubID)
			if p.imageIDs == nil {
				p.imageIDs = make(map[pdfImageKey][]pdfImageResource)
			}
			p.imageIDs[key] = append(p.imageIDs[key], pdfImageResource{space: source.ColorSpace, id: id})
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
			for {
				if err := p.ctx.Err(); err != nil {
					return err
				}
				sharedEntry, sharedOwner = p.sharedImages.acquire(key, source.ColorSpace)
				if sharedOwner {
					break
				}
				select {
				case <-sharedEntry.done:
					if sharedEntry.err != nil {
						if (errors.Is(sharedEntry.err, context.Canceled) || errors.Is(sharedEntry.err, context.DeadlineExceeded)) && p.ctx.Err() == nil {
							sharedEntry = nil
							continue
						}
						return sharedEntry.err
					}
					if len(sharedEntry.data) == 0 {
						sharedEntry = nil
						continue
					}
					data, size, format, checksum, prepared, optimized = sharedEntry.data, sharedEntry.size, sharedEntry.format, sharedEntry.checksum, sharedEntry.prepared, sharedEntry.optimized
				case <-p.ctx.Done():
					return p.ctx.Err()
				}
				break
			}
		}
		if sharedOwner {
			defer func() {
				if sharedOwner && sharedEntry != nil {
					p.sharedImages.finish(key, sharedEntry, nil, image.Point{}, "", [32]byte{}, false, false, fmt.Errorf("PDF image encoding aborted"))
				}
			}()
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
			var decodedSMask image.Image
			var smaskMatte []float64
			isCMYKOrICC4 := rawInfo.ColorSpaceName == "DeviceCMYK" || rawInfo.ColorSpaceName == "ICCBased" && rawInfo.Colors == 4
			if encodeErr == nil && !source.ImageMask && source.SoftMask != nil && source.Mask == nil {
				smask, matte, smErr := source.SoftMaskImageContext(p.ctx)
				if smErr != nil {
					if p.ctx.Err() != nil {
						encodeErr = p.ctx.Err()
					}
				} else if smask != nil {
					smaskMatte = matte
					directGain := !guarded && (rawInfo.IsJPEG || rawInfo.IsJBIG2 || (source.BitsPerComponent == 1 && p.compression.Mode != CompressionLossy) || (!rawInfo.IsJPEG && isCMYKOrICC4 && p.compression.Mode != CompressionLossy))
					opaqueSM, smImg, opErr := pdfSoftMaskAllOpaque(p.ctx, smask, directGain)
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
						decodedSMask = smImg
					}
				}
			}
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
				reuseSMask := decodedSMask != nil && len(smaskMatte) == 0 && effectiveSource.BitsPerComponent <= 8 && smaskMaxBits <= 8 && effectiveSize == (image.Point{}) && decodedSMask.Bounds().Size() == image.Pt(effectiveSource.Width, effectiveSource.Height)
				if encodeErr == nil && len(data) == 0 && (effectiveSource.ImageMask || effectiveSize != (image.Point{}) || p.compression.Mode == CompressionLossy || preferJPEG || need8BitCMYKSMask || reuseSMask) {
					if decoded != nil {
						if effectiveSize != (image.Point{}) && decoded.Bounds().Size() != effectiveSize {
							decoded, encodeErr = pdfgo.ResizeImage(p.ctx, decoded, effectiveSize)
						}
					} else if reuseSMask {
						stripped := *effectiveSource
						stripped.SoftMask = nil
						baseImg, baseErr := stripped.DecodeImageContext(p.ctx)
						if baseErr != nil {
							encodeErr = baseErr
						} else {
							merged, applied, applyErr := pdfApplyDecodedSoftMask(p.ctx, baseImg, decodedSMask)
							if applyErr != nil {
								encodeErr = applyErr
							} else if applied {
								decoded = merged
							} else {
								decoded, encodeErr = effectiveSource.DecodeImageSizeContext(p.ctx, effectiveSize)
							}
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
						data, format, size = detachPDFEncodeBuf(encoded), "png", decoded.Bounds().Size()
						prepared = !stats.binary
					} else {
						releasePDFEncodeBuf(encoded)
					}
				} else {
					preserveICC := p.warning != nil || effectiveSource.Intent == "" || effectiveSource.Intent == "RelativeColorimetric"
					encodeErr = effectiveSource.EncodePNGWithOptions(p.ctx, encoded, pdfgo.PNGEncodeOptions{
						CompressionLevel: pngLevel,
						AllowTRNS:        true,
						PreserveICC:      preserveICC,
					})
					if encodeErr == nil {
						data = detachPDFEncodeBuf(encoded)
						if pngSize, bitDepth, colorType, ok := pdfInspectPNGHeader(data); ok {
							size, format = pngSize, "png"
							if colorType == 2 || colorType == 4 || colorType == 6 || bitDepth == 16 {
								prepared = true
							}
						}
					} else {
						releasePDFEncodeBuf(encoded)
					}
				}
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
				sharedOwner = false
			}
			if encodeErr != nil {
				return encodeErr
			}
		}
		prevResLen := len(p.editor.resources)
		markedOptimized := false
		if p.sharedHub != nil && prepared {
			id, err = p.registerHubPreparedImage(data, size, format, checksum, optimized)
			if err == nil {
				markedOptimized = true
				if allowRefKey && key.ref != (pdfgo.Reference{}) {
					p.sharedImages.recordHubID(key, source.ColorSpace, id)
				}
			}
		} else if prepared {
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

// guardImageSize 仅在触及平台整型溢出或显式Runtime内存上限时计算安全降采样尺寸，默认保留高清原图画质
// 入参: effW 有效宽度, effH 有效高度, markMatrix 图像页面变换矩阵
// 返回: image.Point 降采样目标尺寸，无需护栏时返回零值
func (p *pdfImporter) guardImageSize(effW, effH int, markMatrix pdfgo.Matrix) image.Point {
	if effW <= 0 || effH <= 0 {
		return image.Point{}
	}
	maxPixels := uint64(math.MaxInt) / 8
	if p.runtime != nil && p.runtime.options.MemoryLimit > 0 {
		memPixels := max(uint64(1), uint64(p.runtime.options.MemoryLimit)/4)
		if memPixels < maxPixels {
			maxPixels = memPixels
		}
	}
	wU, hU := uint64(effW), uint64(effH)
	if wU <= maxPixels && hU <= maxPixels/wU {
		return image.Point{}
	}
	scale := math.Sqrt(float64(maxPixels) / (float64(effW) * float64(effH)))
	if !finite(scale) || scale <= 0 || scale >= 1 {
		return image.Point{}
	}
	gw := max(1, int(math.Floor(float64(effW)*scale)))
	gh := max(1, int(math.Floor(float64(effH)*scale)))
	for uint64(gw) > maxPixels || uint64(gh) > maxPixels/uint64(gw) {
		if gw >= gh && gw > 1 {
			gw--
		} else if gh > 1 {
			gh--
		} else {
			break
		}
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
