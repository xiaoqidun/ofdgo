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

package image

import (
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/xiaoqidun/pdfgo"
)

// maxTIFFFaxBlockPrealloc 限制传真块切片初始预分配上限，防止畸形大块数一次申请巨额内存
const maxTIFFFaxBlockPrealloc uint64 = 4096

// tiffFaxImage 组合独立解码的传真条带或瓦片，保留紧凑的一位像素存储
type tiffFaxImage struct {
	blocks []image.Image
	bounds image.Rectangle
	width  int
	height int
	across int
}

// decodeTIFFFax 按TIFF传真选项解码各图像块，复用PDFGo的T.4与T.6解码器
// 入参: ctx 取消上下文，可为nil, data TIFF编码, layout 已校验的主图布局
// 返回: image.Image 图像, error 字段、解码或取消错误
func decodeTIFFFax(ctx context.Context, data []byte, layout TIFFLayout) (image.Image, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if layout.Samples != 1 || layout.compression == 3 && layout.t4 & ^uint32(7) != 0 || layout.compression == 4 && layout.t6 & ^uint32(2) != 0 {
		return nil, fmt.Errorf("invalid TIFF fax options")
	}
	if layout.compression == 3 && layout.t4&2 != 0 || layout.compression == 4 && layout.t6&2 != 0 {
		return nil, fmt.Errorf("unsupported TIFF fax uncompressed mode")
	}
	var order binary.ByteOrder = binary.LittleEndian
	if data[0] == 'M' {
		order = binary.BigEndian
	}
	offset := int(layout.Offset)
	count := int(order.Uint16(data[offset:]))
	entries := make(map[uint16][]byte, count)
	for i := range count {
		entry := data[offset+2+i*12 : offset+14+i*12]
		entries[order.Uint16(entry)] = entry
	}
	value := func(tag uint16, fallback uint32) (uint32, error) {
		entry := entries[tag]
		if entry == nil {
			return fallback, nil
		}
		if order.Uint32(entry[4:]) != 1 {
			return 0, fmt.Errorf("invalid TIFF scalar field %d", tag)
		}
		return tiffPlaneValue(data, order, entry, 0)
	}
	for _, tag := range []uint16{258, 317, 339} {
		v, err := value(tag, 1)
		if err != nil || v != 1 || entries[tag] != nil && order.Uint16(entries[tag][2:]) != 3 {
			return nil, fmt.Errorf("invalid TIFF fax sample field %d", tag)
		}
	}
	photo, err := value(262, 2)
	if err != nil || photo > 1 && photo != 4 || entries[338] != nil {
		return nil, fmt.Errorf("invalid TIFF fax color model")
	}
	width := uint32(layout.Width)
	height, err := value(278, ^uint32(0))
	if err != nil || height == 0 {
		return nil, fmt.Errorf("invalid TIFF rows per strip")
	}
	height = min(height, uint32(layout.Height))
	locations, lengths := entries[273], entries[279]
	tiled := entries[322] != nil
	if tiled {
		width, err = value(322, 0)
		if err != nil || width == 0 || width%16 != 0 {
			return nil, fmt.Errorf("invalid TIFF tile width")
		}
		height, err = value(323, 0)
		if err != nil || height == 0 || height%16 != 0 {
			return nil, fmt.Errorf("invalid TIFF tile height")
		}
		locations, lengths = entries[324], entries[325]
		if locations != nil && order.Uint16(locations[2:]) != 4 {
			return nil, fmt.Errorf("invalid TIFF tile offsets")
		}
	}
	maxInt := uint64(int(^uint(0) >> 1))
	if layout.Width <= 0 || layout.Height <= 0 || uint64(width) > maxInt || uint64(height) > maxInt || locations == nil || lengths == nil {
		return nil, fmt.Errorf("invalid TIFF fax blocks")
	}
	across := (uint64(layout.Width)-1)/uint64(width) + 1
	down := (uint64(layout.Height)-1)/uint64(height) + 1
	if across > maxInt || across > uint64(^uint32(0))/down {
		return nil, fmt.Errorf("invalid TIFF fax block count")
	}
	blocks := across * down
	if blocks > maxInt || blocks != uint64(order.Uint32(locations[4:])) || blocks != uint64(order.Uint32(lengths[4:])) {
		return nil, fmt.Errorf("invalid TIFF fax block count")
	}
	if _, err := tiffPlaneValue(data, order, locations, uint32(blocks-1)); err != nil {
		return nil, fmt.Errorf("invalid TIFF fax block offsets: %w", err)
	}
	if _, err := tiffPlaneValue(data, order, lengths, uint32(blocks-1)); err != nil {
		return nil, fmt.Errorf("invalid TIFF fax block lengths: %w", err)
	}
	if blocks > 2 {
		locElem, lenElem := uint64(2), uint64(2)
		if order.Uint16(locations[2:]) == 4 {
			locElem = 4
		}
		if order.Uint16(lengths[2:]) == 4 {
			lenElem = 4
		}
		minNeed := blocks*locElem + blocks*lenElem
		if minNeed > uint64(len(data)) {
			return nil, fmt.Errorf("truncated TIFF fax block table")
		}
	}
	if blocks > maxTIFFFaxBlockPrealloc {
		for i := uint64(0); i < blocks; i++ {
			at, err := tiffPlaneValue(data, order, locations, uint32(i))
			if err != nil {
				return nil, err
			}
			size, err := tiffPlaneValue(data, order, lengths, uint32(i))
			if err != nil || size == 0 || uint64(at)+uint64(size) > uint64(len(data)) {
				return nil, fmt.Errorf("truncated TIFF fax block")
			}
		}
	}
	result := &tiffFaxImage{bounds: image.Rect(0, 0, layout.Width, layout.Height), width: int(width), height: int(height), across: int(across), blocks: make([]image.Image, blocks)}
	k := pdfgo.Integer(0)
	if layout.compression == 4 {
		k = -1
	} else if layout.compression == 3 && layout.t4&1 != 0 {
		k = 1
	}
	endOfLine := pdfgo.Boolean(layout.compression == 3)
	byteAlign := pdfgo.Boolean(layout.compression == 2)
	blackIs1 := pdfgo.Boolean(photo == 1 || photo == 4)
	checkFillPrefix := layout.compression == 3 && layout.t4&4 != 0
	decodeBlock := func(i uint64, reverseBuf *[]byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		at, err := tiffPlaneValue(data, order, locations, uint32(i))
		if err != nil {
			return err
		}
		size, err := tiffPlaneValue(data, order, lengths, uint32(i))
		if err != nil || size == 0 || uint64(at)+uint64(size) > uint64(len(data)) {
			return fmt.Errorf("truncated TIFF fax block")
		}
		encoded := data[uint64(at) : uint64(at)+uint64(size)]
		if layout.fillOrder == 2 {
			if cap(*reverseBuf) < len(encoded) {
				*reverseBuf = make([]byte, len(encoded))
			}
			reversed := (*reverseBuf)[:len(encoded)]
			for start := 0; start < len(encoded); {
				if err := ctx.Err(); err != nil {
					return err
				}
				end := start + min(32768, len(encoded)-start)
				for j := start; j < end; j++ {
					reversed[j] = bitReverseTable[encoded[j]]
				}
				start = end
			}
			encoded = reversed
		}
		if checkFillPrefix && !validTIFFFaxFillBitsPrefix(encoded) {
			return fmt.Errorf("TIFF fax block %d: invalid T.4 fill bits alignment", i)
		}
		rows := height
		if !tiled {
			rows = min(height, uint32(uint64(layout.Height)-i*uint64(height)))
		}
		params := pdfgo.Dictionary{
			"K": k, "Columns": pdfgo.Integer(width), "Rows": pdfgo.Integer(rows),
			"EndOfBlock": pdfgo.Boolean(false), "EndOfLine": endOfLine,
			"EncodedByteAlign": byteAlign, "BlackIs1": blackIs1,
		}
		object := &pdfgo.Image{Width: int(width), Height: int(rows), BitsPerComponent: 1, ColorSpace: pdfgo.Name("DeviceGray"), Stream: &pdfgo.Stream{Dictionary: pdfgo.Dictionary{"Filter": pdfgo.Name("CCITTFaxDecode"), "DecodeParms": params}, Data: encoded}}
		pixels, err := object.DecodeSamplesContext(ctx)
		if err != nil {
			return fmt.Errorf("TIFF fax block %d: %w", i, err)
		}
		result.blocks[i] = pixels
		return nil
	}
	workers := min(runtime.GOMAXPROCS(0), int(blocks))
	if workers <= 1 {
		var reverseBuf []byte
		for i := uint64(0); i < blocks; i++ {
			if err := decodeBlock(i, &reverseBuf); err != nil {
				return nil, err
			}
		}
		return result, ctx.Err()
	}
	var nextIdx atomic.Uint64
	var failed atomic.Bool
	var errMu sync.Mutex
	var firstErr error
	firstErrIdx := ^uint64(0)
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			var reverseBuf []byte
			for {
				if failed.Load() || ctx.Err() != nil {
					return
				}
				i := nextIdx.Add(1) - 1
				if i >= blocks {
					return
				}
				if err := decodeBlock(i, &reverseBuf); err != nil {
					failed.Store(true)
					errMu.Lock()
					if i < firstErrIdx {
						firstErrIdx = i
						firstErr = err
					}
					errMu.Unlock()
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// validTIFFFaxFillBitsPrefix 校验T.4 Fill bits模式块首EOL以至少4个前导零位并对齐到字节边界结束
// 入参: encoded 传真块编码数据
// 返回: bool 块首填充对齐是否合法
func validTIFFFaxFillBitsPrefix(encoded []byte) bool {
	for i, b := range encoded {
		if b == 0 {
			continue
		}
		return i >= 1 && b == 1
	}
	return false
}

// Bounds 返回主图显示区域，不包含边缘瓦片的填充像素
// 返回: image.Rectangle 图像区域
func (s *tiffFaxImage) Bounds() image.Rectangle { return s.bounds }

// ColorModel 返回二值图像使用的灰度颜色模型
// 返回: color.Model 灰度模型
func (s *tiffFaxImage) ColorModel() color.Model { return color.GrayModel }

// At 读取所属条带或瓦片中的像素，区域外返回黑色
// 入参: x 横向像素坐标, y 纵向像素坐标
// 返回: color.Color 像素颜色
func (s *tiffFaxImage) At(x, y int) color.Color {
	return s.GrayAt(x, y)
}

// GrayAt 直接读取所属条带或瓦片中的灰度像素，避免逐像素接口装箱
// 入参: x 横向像素坐标, y 纵向像素坐标
// 返回: color.Gray 灰度像素
func (s *tiffFaxImage) GrayAt(x, y int) color.Gray {
	if !image.Pt(x, y).In(s.bounds) {
		return color.Gray{}
	}
	block := s.blocks[(y/s.height)*s.across+x/s.width]
	bx, by := x%s.width, y%s.height
	switch b := block.(type) {
	case *image.Gray:
		return b.GrayAt(bx, by)
	case interface{ GrayAt(int, int) color.Gray }:
		return b.GrayAt(bx, by)
	case image.RGBA64Image:
		r, g, bl, _ := b.RGBA64At(bx, by).RGBA()
		return color.Gray{Y: uint8((19595*r + 38470*g + 7471*bl + 1<<15) >> 24)}
	default:
		return color.GrayModel.Convert(block.At(bx, by)).(color.Gray)
	}
}

// copyRowToNRGBA 按水平块跨度将传真图像单行批量展开到NRGBA行缓冲
// 入参: dst 目标行缓冲(长度至少w*4), minX 起始X坐标, sy 源纵坐标, w 宽度
func (s *tiffFaxImage) copyRowToNRGBA(dst []byte, minX, sy, w int) {
	if sy < s.bounds.Min.Y || sy >= s.bounds.Max.Y {
		for x := range w {
			di := x * 4
			dst[di], dst[di+1], dst[di+2], dst[di+3] = 0, 0, 0, 255
		}
		return
	}
	blockRow := (sy / s.height) * s.across
	by := sy % s.height
	x := 0
	for x < w {
		sx := minX + x
		if sx < s.bounds.Min.X || sx >= s.bounds.Max.X {
			di := x * 4
			dst[di], dst[di+1], dst[di+2], dst[di+3] = 0, 0, 0, 255
			x++
			continue
		}
		col := sx / s.width
		bx := sx % s.width
		span := min(w-x, min(s.width-bx, s.bounds.Max.X-sx))
		block := s.blocks[blockRow+col]
		if g, ok := block.(*image.Gray); ok {
			off := g.PixOffset(bx, by)
			sRow := g.Pix[off : off+span]
			for i := range span {
				v := sRow[i]
				di := (x + i) * 4
				dst[di], dst[di+1], dst[di+2], dst[di+3] = v, v, v, 255
			}
		} else {
			for i := range span {
				v := s.GrayAt(sx+i, sy).Y
				di := (x + i) * 4
				dst[di], dst[di+1], dst[di+2], dst[di+3] = v, v, v, 255
			}
		}
		x += span
	}
}
