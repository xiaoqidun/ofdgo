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

package image

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"math"

	"golang.org/x/image/tiff"
)

// ErrTIFFRandomAccess 表示目录链需要回读，仅流式输入需重新打开资源
var ErrTIFFRandomAccess = errors.New("TIFF directory requires random access")

// TIFFLayout 保存TIFF目录的图像布局及关联透明蒙版
type TIFFLayout struct {
	Width, Height int
	TileWidth     int
	TileHeight    int
	Orientation   int
	Offset, Next  uint32
	Reduced, mask bool
	Planar        bool
	auxiliary     bool
	Samples       uint32
	depth         uint32
	lowDepth      bool
	fillOrder     uint32
	compression   uint32
	predictor     uint32
	photometric   uint32
	profileOffset uint32
	profileSize   uint32
	t4, t6        uint32
	Transparency  *TIFFLayout
}

// tiffDirectoryInput 只替换解码视图中的首目录偏移，不复制或改写原始资源
type tiffDirectoryInput struct {
	reader    *bytes.Reader
	directory [4]byte
	ctx       context.Context
}

// orientedTIFFImage 按方向映射像素坐标，复用原图数据与颜色精度
type orientedTIFFImage struct {
	source image.Image
	TIFFLayout
}

// ReadTIFFLayoutContext 扫描目录链并选择主图，读取期间响应取消
// 入参: ctx 取消上下文, input 从文件头开始的输入流
// 返回: TIFFLayout 存储尺寸与方向, error 结构、读取或取消错误
func ReadTIFFLayoutContext(ctx context.Context, input io.Reader) (TIFFLayout, error) {
	var result TIFFLayout
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if input == nil {
		return result, fmt.Errorf("nil TIFF input")
	}
	var header [8]byte
	if _, err := io.ReadFull(input, header[:]); err != nil {
		return result, err
	}
	if !IsTIFF(header[:]) {
		return result, fmt.Errorf("invalid TIFF header")
	}
	var order binary.ByteOrder = binary.LittleEndian
	if header[0] == 'M' {
		order = binary.BigEndian
	}
	offset := int64(order.Uint32(header[4:]))
	position := int64(8)
	var seen map[uint32]bool
	var transparency *TIFFLayout
	for offset != 0 {
		if seen != nil && seen[uint32(offset)] {
			return result, fmt.Errorf("cyclic TIFF directory chain")
		}
		layout, end, err := readTIFFDirectory(ctx, input, order, offset, position)
		if err != nil {
			return result, err
		}
		if layout.mask {
			if !layout.Reduced {
				if transparency != nil {
					return result, fmt.Errorf("multiple TIFF transparency masks")
				}
				transparency = &layout
			}
		} else if !layout.Reduced || layout.Next == 0 && seen == nil {
			if result.Offset != 0 {
				return result, fmt.Errorf("multiple TIFF pages are not supported in OFD resources")
			}
			result = layout
		}
		if layout.Next != 0 {
			if seen == nil {
				seen = make(map[uint32]bool)
			}
			seen[uint32(offset)] = true
		}
		offset, position = int64(layout.Next), end
	}
	if err := ctx.Err(); err != nil {
		return TIFFLayout{}, err
	}
	if result.Offset == 0 {
		return result, fmt.Errorf("missing TIFF main image")
	}
	result.Transparency = transparency
	if transparency != nil {
		size := result.DisplaySize()
		if size.X > int(^uint(0)>>1)/8/size.Y {
			return TIFFLayout{}, fmt.Errorf("TIFF mask image dimensions exceed capacity")
		}
	}
	return result, nil
}

// IsTIFF 识别标准TIFF字节序与版本标识
// 入参: data 文件头或完整编码
// 返回: bool 是否为TIFF 6.0编码
func IsTIFF(data []byte) bool {
	return len(data) >= 4 && (string(data[:4]) == "II\x2a\x00" || string(data[:4]) == "MM\x00\x2a")
}

// newTIFFDirectoryInput 创建以指定目录作为主图的只读解码视图
// 入参: data 已校验的TIFF编码, offset 主图目录偏移
// 返回: *tiffDirectoryInput 随机访问输入
func newTIFFDirectoryInput(data []byte, offset uint32) *tiffDirectoryInput {
	input := &tiffDirectoryInput{reader: bytes.NewReader(data)}
	var order binary.ByteOrder = binary.LittleEndian
	if data[0] == 'M' {
		order = binary.BigEndian
	}
	order.PutUint32(input.directory[:], offset)
	return input
}

// readTIFFLayout 选择主图及其蒙版，允许缩略图并拒绝循环和多个主图
// 入参: input 从文件头开始的输入流
// 返回: TIFFLayout 存储尺寸与方向, error 文件结构或方向错误
func readTIFFLayout(input io.Reader) (TIFFLayout, error) {
	return ReadTIFFLayoutContext(context.Background(), input)
}

// readTIFFDirectory 读取目录中的图像布局和子文件类型，不读取像素
// 入参: ctx 取消上下文, input 输入流, order 字节序, offset 目录偏移, position 当前流位置
// 返回: TIFFLayout 目录布局, int64 读取后的流位置, error 结构、读取或取消错误
func readTIFFDirectory(ctx context.Context, input io.Reader, order binary.ByteOrder, offset, position int64) (TIFFLayout, int64, error) {
	var result TIFFLayout
	if err := ctx.Err(); err != nil {
		return result, position, err
	}
	var header [4]byte
	if offset < 8 {
		return result, position, fmt.Errorf("invalid TIFF directory offset")
	}
	if seeker, ok := input.(io.Seeker); ok {
		if _, err := seeker.Seek(offset, io.SeekStart); err != nil {
			return result, position, err
		}
	} else {
		if offset < position {
			return result, position, ErrTIFFRandomAccess
		}
		reader := contextInput{ReadCloser: io.NopCloser(input), ctx: ctx}
		if _, err := io.CopyN(io.Discard, reader, offset-position); err != nil {
			return result, position, err
		}
	}
	if _, err := io.ReadFull(input, header[:2]); err != nil {
		return result, position, err
	}
	count := int(order.Uint16(header[:2]))
	result.Orientation, result.Offset, result.Samples, result.fillOrder = 1, uint32(offset), 1, 1
	result.depth, result.lowDepth = 1, true
	result.compression = 1
	result.predictor = 1
	var entry [12]byte
	var previous uint16
	var subfile, legacy uint32
	var hasSubfile bool
	var invalidMaskDepth bool
	var bitsOffset int64
	var bitsCount uint32
	var hasMultiBits bool
	for i := range count {
		if err := ctx.Err(); err != nil {
			return result, position, err
		}
		if _, err := io.ReadFull(input, entry[:]); err != nil {
			return result, position, err
		}
		tag, kind, number := order.Uint16(entry[:2]), order.Uint16(entry[2:4]), order.Uint32(entry[4:8])
		if i > 0 && tag <= previous {
			return result, position, fmt.Errorf("invalid TIFF directory order")
		}
		previous = tag
		if tag == 338 {
			result.auxiliary = kind != 3 || number != 1 || order.Uint16(entry[8:]) == 0
		}
		if tag == 34675 {
			if kind != 7 || number < 132 {
				return result, position, fmt.Errorf("invalid TIFF color profile")
			}
			result.profileOffset, result.profileSize = order.Uint32(entry[8:]), number
			continue
		}
		if tag == 258 {
			invalidMaskDepth = kind != 3 || number != 1
			if kind == 3 {
				if number == 1 {
					result.depth = uint32(order.Uint16(entry[8:10]))
					result.lowDepth = result.depth < 8
				} else if number == 2 {
					d0, d1 := uint32(order.Uint16(entry[8:10])), uint32(order.Uint16(entry[10:12]))
					result.depth, result.lowDepth = max(d0, d1), min(d0, d1) < 8
				} else if number > 2 {
					bitsOffset, bitsCount, hasMultiBits = int64(order.Uint32(entry[8:12])), number, true
				}
			}
		}
		if tag != 254 && tag != 255 && tag != 256 && tag != 257 && tag != 259 && tag != 262 && tag != 266 && tag != 274 && tag != 277 && tag != 284 && tag != 292 && tag != 293 && tag != 317 && tag != 322 && tag != 323 {
			continue
		}
		if number != 1 || kind != 3 && kind != 4 || (tag == 255 || tag == 259 || tag == 262 || tag == 266 || tag == 274 || tag == 277 || tag == 284 || tag == 317) && kind != 3 || (tag == 254 || tag == 292 || tag == 293) && kind != 4 {
			return result, position, fmt.Errorf("invalid TIFF image layout")
		}
		value := uint64(order.Uint32(entry[8:12]))
		if kind == 3 {
			value = uint64(order.Uint16(entry[8:10]))
		}
		if (tag == 256 || tag == 257 || tag == 322 || tag == 323) && (value == 0 || value > uint64(int(^uint(0)>>1))) {
			return result, position, fmt.Errorf("invalid TIFF dimensions")
		}
		switch tag {
		case 254:
			subfile, hasSubfile = uint32(value), true
		case 255:
			legacy = uint32(value)
		case 256:
			result.Width = int(value)
		case 257:
			result.Height = int(value)
		case 259:
			result.compression = uint32(value)
		case 262:
			result.photometric = uint32(value)
			result.mask = value == 4
		case 266:
			if value != 1 && value != 2 {
				return result, position, fmt.Errorf("invalid TIFF fill order")
			}
			result.fillOrder = uint32(value)
		case 274:
			if value < 1 || value > 8 {
				return result, position, fmt.Errorf("invalid TIFF orientation")
			}
			result.Orientation = int(value)
		case 277:
			if value == 0 {
				return result, position, fmt.Errorf("invalid TIFF sample count")
			}
			result.Samples = uint32(value)
		case 284:
			if value != 1 && value != 2 {
				return result, position, fmt.Errorf("invalid TIFF planar configuration")
			}
			result.Planar = value == 2
		case 292:
			result.t4 = uint32(value)
		case 293:
			result.t6 = uint32(value)
		case 317:
			result.predictor = uint32(value)
		case 322:
			result.TileWidth = int(value)
		case 323:
			result.TileHeight = int(value)
		}
	}
	if _, err := io.ReadFull(input, header[:4]); err != nil {
		return result, position, err
	}
	result.Next = order.Uint32(header[:4])
	if hasSubfile {
		result.Reduced, result.mask = subfile&1 != 0, result.mask || subfile&4 != 0
	} else {
		result.Reduced = legacy == 2
	}
	if result.Width == 0 || result.Height == 0 {
		return result, position, fmt.Errorf("missing TIFF dimensions")
	}
	if (result.TileWidth == 0) != (result.TileHeight == 0) || result.TileWidth%16 != 0 || result.TileHeight%16 != 0 {
		return result, position, fmt.Errorf("invalid TIFF tile dimensions")
	}
	end := offset + 6 + int64(count)*12
	if hasMultiBits {
		if bitsCount > 65535 || bitsOffset < 8 {
			return result, end, fmt.Errorf("invalid TIFF bits per sample")
		}
		maxDepth, minDepth, ok, err := readTIFFBitsPerSample(ctx, input, order, bitsOffset, bitsCount, end)
		if err != nil {
			return result, end, err
		}
		if ok {
			result.depth, result.lowDepth = maxDepth, minDepth < 8
		} else {
			result.depth, result.lowDepth = 16, false
		}
	}
	if result.mask && (invalidMaskDepth || result.photometric != 4 || result.Samples != 1 || result.depth != 1) {
		return result, position, fmt.Errorf("invalid TIFF transparency mask")
	}
	return result, end, nil
}

// readTIFFBitsPerSample 读取多通道BitsPerSample数组的最大和最小位深，非随机流返回false保留流位置
// 入参: ctx 取消上下文, input 输入流, order 字节序, offset 数组偏移, count 通道数, restore 恢复的流位置
// 返回: uint32 最大位深, uint32 最小位深, bool 是否完成读取, error 读取或取消错误
func readTIFFBitsPerSample(ctx context.Context, input io.Reader, order binary.ByteOrder, offset int64, count uint32, restore int64) (uint32, uint32, bool, error) {
	var buf [512]byte
	var maxDepth, minDepth uint32
	if ra, ok := input.(io.ReaderAt); ok {
		var read uint32
		for read < count {
			if err := ctx.Err(); err != nil {
				return 0, 0, false, err
			}
			chunk := min(count-read, uint32(len(buf)/2))
			slice := buf[:chunk*2]
			var done int
			for done < len(slice) {
				n, err := ra.ReadAt(slice[done:], offset+int64(read)*2+int64(done))
				done += n
				if err != nil && (err != io.EOF || done < len(slice)) {
					return 0, 0, false, err
				}
			}
			for i := uint32(0); i < chunk; i++ {
				d := uint32(order.Uint16(slice[i*2:]))
				if read == 0 && i == 0 || d < minDepth {
					minDepth = d
				}
				if d > maxDepth {
					maxDepth = d
				}
			}
			read += chunk
		}
		return maxDepth, minDepth, true, nil
	}
	seeker, ok := input.(io.Seeker)
	if !ok {
		return 0, 0, false, nil
	}
	if _, err := seeker.Seek(offset, io.SeekStart); err != nil {
		return 0, 0, false, err
	}
	var read uint32
	for read < count {
		if err := ctx.Err(); err != nil {
			return 0, 0, false, err
		}
		chunk := min(count-read, uint32(len(buf)/2))
		slice := buf[:chunk*2]
		if _, err := io.ReadFull(input, slice); err != nil {
			return 0, 0, false, err
		}
		for i := uint32(0); i < chunk; i++ {
			d := uint32(order.Uint16(slice[i*2:]))
			if read == 0 && i == 0 || d < minDepth {
				minDepth = d
			}
			if d > maxDepth {
				maxDepth = d
			}
		}
		read += chunk
	}
	if _, err := seeker.Seek(restore, io.SeekStart); err != nil {
		return 0, 0, false, nil
	}
	return maxDepth, minDepth, true, nil
}

// ReadTIFFLayoutsContext 扫描TIFF目录链并按顺序返回全部主图页面布局，支持多页TIFF
// 入参: ctx 取消上下文, input 从文件头开始的输入流
// 返回: []TIFFLayout 全部页面布局切片, error 结构、读取或取消错误
func ReadTIFFLayoutsContext(ctx context.Context, input io.Reader) ([]TIFFLayout, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if input == nil {
		return nil, fmt.Errorf("nil TIFF input")
	}
	var header [8]byte
	if _, err := io.ReadFull(input, header[:]); err != nil {
		return nil, err
	}
	if !IsTIFF(header[:]) {
		return nil, fmt.Errorf("invalid TIFF header")
	}
	var order binary.ByteOrder = binary.LittleEndian
	if header[0] == 'M' {
		order = binary.BigEndian
	}
	offset := int64(order.Uint32(header[4:]))
	position := int64(8)
	var seen map[uint32]bool
	var pages []TIFFLayout
	var fallback []TIFFLayout
	var pendingMask *TIFFLayout
	for offset != 0 {
		if seen != nil && seen[uint32(offset)] {
			return nil, fmt.Errorf("cyclic TIFF directory chain")
		}
		layout, end, err := readTIFFDirectory(ctx, input, order, offset, position)
		if err != nil {
			return nil, err
		}
		if layout.mask {
			if !layout.Reduced {
				maskCopy := layout
				if len(pages) > 0 && pages[len(pages)-1].Transparency == nil {
					pages[len(pages)-1].Transparency = &maskCopy
				} else if pendingMask == nil {
					pendingMask = &maskCopy
				}
			}
		} else if !layout.Reduced {
			if pendingMask != nil {
				layout.Transparency = pendingMask
				pendingMask = nil
			}
			pages = append(pages, layout)
		} else {
			fallback = append(fallback, layout)
		}
		if layout.Next != 0 {
			if seen == nil {
				seen = make(map[uint32]bool)
			}
			seen[uint32(offset)] = true
		}
		offset, position = int64(layout.Next), end
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(pages) == 0 && len(fallback) > 0 {
		pages = fallback
		if pendingMask != nil && pages[0].Transparency == nil {
			pages[0].Transparency = pendingMask
		}
	}
	if len(pages) == 0 {
		return nil, fmt.Errorf("missing TIFF main image")
	}
	for i := range pages {
		if pages[i].Transparency != nil {
			size := pages[i].DisplaySize()
			if size.X > int(^uint(0)>>1)/8/size.Y {
				return nil, fmt.Errorf("TIFF mask image dimensions exceed capacity")
			}
		}
	}
	return pages, nil
}

// EncodeMultiPageTIFFContext 将一张或多张图像编码为标准单页或多页TIFF文件
// 入参: ctx 取消上下文, w 输出目标流, pages 有序图像切片, opt 可选TIFF编码参数
// 返回: error 编码、写入或取消错误
func EncodeMultiPageTIFFContext(ctx context.Context, w io.Writer, pages []image.Image, opt *tiff.Options) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w == nil || len(pages) == 0 {
		return fmt.Errorf("missing TIFF output or pages")
	}
	for _, img := range pages {
		if img == nil {
			return fmt.Errorf("nil TIFF page image")
		}
	}
	if len(pages) == 1 {
		return tiff.Encode(w, pages[0], opt)
	}
	type pagePayload struct {
		body       []byte
		origIFDOff uint32
		order      binary.ByteOrder
		baseOffset uint32
	}
	items := make([]pagePayload, len(pages))
	var cursor uint64 = 8
	for i, img := range pages {
		if err := ctx.Err(); err != nil {
			return err
		}
		var buf bytes.Buffer
		if err := tiff.Encode(&buf, img, opt); err != nil {
			return err
		}
		raw := buf.Bytes()
		if len(raw) < 12 || !IsTIFF(raw) {
			return fmt.Errorf("invalid encoded TIFF page")
		}
		var order binary.ByteOrder = binary.LittleEndian
		if raw[0] == 'M' {
			order = binary.BigEndian
		}
		if i > 0 && (order == binary.BigEndian) != (items[0].order == binary.BigEndian) {
			return fmt.Errorf("inconsistent TIFF byte order")
		}
		if cursor%2 == 1 {
			cursor++
		}
		body := bytes.Clone(raw[8:])
		if cursor+uint64(len(body)) > uint64(^uint32(0)) {
			return fmt.Errorf("multi-page TIFF size exceeds 4GiB limit")
		}
		origIFDOff := order.Uint32(raw[4:8])
		if origIFDOff < 8 {
			return fmt.Errorf("invalid TIFF IFD offset")
		}
		items[i] = pagePayload{
			body:       body,
			origIFDOff: origIFDOff,
			order:      order,
			baseOffset: uint32(cursor),
		}
		cursor += uint64(len(body))
	}
	for i := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		var nextIFD uint32
		if i+1 < len(items) {
			nextIFD = items[i+1].baseOffset + (items[i+1].origIFDOff - 8)
		}
		if err := relocateSingleTIFFPage(items[i].body, items[i].order, items[i].origIFDOff, items[i].baseOffset, nextIFD); err != nil {
			return err
		}
	}
	var header [8]byte
	if items[0].order == binary.BigEndian {
		copy(header[:4], "MM\x00\x2a")
	} else {
		copy(header[:4], "II\x2a\x00")
	}
	firstIFD := items[0].baseOffset + (items[0].origIFDOff - 8)
	items[0].order.PutUint32(header[4:8], firstIFD)
	if _, err := w.Write(header[:]); err != nil {
		return err
	}
	var written uint64 = 8
	for i := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if written < uint64(items[i].baseOffset) {
			if _, err := w.Write([]byte{0}); err != nil {
				return err
			}
			written++
		}
		if _, err := w.Write(items[i].body); err != nil {
			return err
		}
		written += uint64(len(items[i].body))
	}
	return ctx.Err()
}

// tiffTypeByteSize 返回标准TIFF字段类型对应的单个元素字节长度
// 入参: fieldType TIFF类型编号
// 返回: uint32 单元素字节数
func tiffTypeByteSize(fieldType uint16) uint32 {
	switch fieldType {
	case 1, 2, 6, 7:
		return 1
	case 3, 8:
		return 2
	case 4, 9, 11, 13:
		return 4
	case 5, 10, 12:
		return 8
	default:
		return 0
	}
}

// relocateSingleTIFFPage 重定位单页TIFF主体中的IFD外部偏移、条带偏移及下一页指针
// 入参: body 去除8字节头后的单页主体, order 字节序, origIFDOff 原始IFD绝对偏移, baseOffset 目标主体起始绝对偏移, nextIFD 下一页IFD绝对偏移
// 返回: error 结构校验错误
func relocateSingleTIFFPage(body []byte, order binary.ByteOrder, origIFDOff, baseOffset, nextIFD uint32) error {
	if baseOffset < 8 || origIFDOff < 8 || uint64(origIFDOff-8)+2 > uint64(len(body)) {
		return fmt.Errorf("invalid TIFF IFD offset")
	}
	delta := baseOffset - 8
	ifdPos := int(origIFDOff - 8)
	count := int(order.Uint16(body[ifdPos : ifdPos+2]))
	endPos := ifdPos + 2 + count*12
	if uint64(endPos)+4 > uint64(len(body)) {
		return fmt.Errorf("truncated TIFF IFD")
	}
	for i := range count {
		entry := body[ifdPos+2+i*12 : ifdPos+14+i*12]
		tag := order.Uint16(entry[0:2])
		fieldType := order.Uint16(entry[2:4])
		num := order.Uint32(entry[4:8])
		elemSize := tiffTypeByteSize(fieldType)
		if elemSize == 0 {
			return fmt.Errorf("invalid TIFF field type %d", fieldType)
		}
		totalBytes := uint64(num) * uint64(elemSize)
		isOffsetTag := tag == 273 || tag == 324 || tag == 330
		if totalBytes > 4 {
			oldValOff := order.Uint32(entry[8:12])
			if oldValOff < 8 || uint64(oldValOff-8)+totalBytes > uint64(len(body)) {
				return fmt.Errorf("invalid TIFF value offset for tag %d", tag)
			}
			if uint64(oldValOff)+uint64(delta) > math.MaxUint32 {
				return fmt.Errorf("TIFF value offset overflow for tag %d", tag)
			}
			order.PutUint32(entry[8:12], oldValOff+delta)
			if isOffsetTag {
				arrPos := int(oldValOff - 8)
				switch fieldType {
				case 4, 13:
					for j := uint32(0); j < num; j++ {
						p := arrPos + int(j)*4
						val := order.Uint32(body[p : p+4])
						if uint64(val)+uint64(delta) > math.MaxUint32 {
							return fmt.Errorf("TIFF offset overflow for tag %d", tag)
						}
						order.PutUint32(body[p:p+4], val+delta)
					}
				case 3:
					for j := uint32(0); j < num; j++ {
						p := arrPos + int(j)*2
						val := order.Uint16(body[p : p+2])
						if uint64(val)+uint64(delta) > math.MaxUint16 {
							return fmt.Errorf("TIFF SHORT offset overflow for tag %d", tag)
						}
						order.PutUint16(body[p:p+2], uint16(uint32(val)+delta))
					}
				default:
					return fmt.Errorf("unsupported TIFF offset field type %d for tag %d", fieldType, tag)
				}
			}
		} else if isOffsetTag && num > 0 {
			switch fieldType {
			case 4, 13:
				val := order.Uint32(entry[8:12])
				if uint64(val)+uint64(delta) > math.MaxUint32 {
					return fmt.Errorf("TIFF offset overflow for tag %d", tag)
				}
				order.PutUint32(entry[8:12], val+delta)
			case 3:
				for j := uint32(0); j < num; j++ {
					p := 8 + int(j)*2
					val := order.Uint16(entry[p : p+2])
					if uint64(val)+uint64(delta) > math.MaxUint16 {
						return fmt.Errorf("TIFF SHORT offset overflow for tag %d", tag)
					}
					order.PutUint16(entry[p:p+2], uint16(uint32(val)+delta))
				}
			default:
				return fmt.Errorf("unsupported TIFF offset field type %d for tag %d", fieldType, tag)
			}
		}
	}
	order.PutUint32(body[endPos:endPos+4], nextIFD)
	return nil
}

// DisplaySize 返回同时保留主图和透明蒙版分辨率的显示尺寸
// 返回: image.Point 保留高分辨率蒙版边缘的像素宽高
func (l TIFFLayout) DisplaySize() image.Point {
	size := l.size()
	if l.Transparency != nil {
		mask := l.Transparency.size()
		size.X, size.Y = max(size.X, mask.X), max(size.Y, mask.Y)
	}
	return size
}

// Read 读取图像编码并覆盖首目录指针
// 入参: data 接收缓冲
// 返回: int 读取字节数, error 读取错误
func (r *tiffDirectoryInput) Read(data []byte) (int, error) {
	if r.ctx != nil {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
	}
	offset := r.reader.Size() - int64(r.reader.Len())
	n, err := r.reader.Read(data)
	r.patch(data[:n], offset)
	return n, err
}

// ReadAt 随机读取图像编码并覆盖首目录指针
// 入参: data 接收缓冲, offset 文件偏移
// 返回: int 读取字节数, error 读取错误
func (r *tiffDirectoryInput) ReadAt(data []byte, offset int64) (int, error) {
	if r.ctx != nil {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
	}
	n, err := r.reader.ReadAt(data, offset)
	r.patch(data[:n], offset)
	return n, err
}

// patch 替换读取片段中与首目录指针重叠的部分
// 入参: data 读取结果, offset 文件偏移
func (r *tiffDirectoryInput) patch(data []byte, offset int64) {
	for i := range r.directory {
		at := int64(4+i) - offset
		if at >= 0 && at < int64(len(data)) {
			data[at] = r.directory[i]
		}
	}
}

// Bounds 返回从零开始的显示区域
// 返回: image.Rectangle 显示区域
func (s *orientedTIFFImage) Bounds() image.Rectangle {
	return image.Rectangle{Max: s.size()}
}

// ColorModel 返回原始颜色模型
// 返回: color.Model 颜色模型
func (s *orientedTIFFImage) ColorModel() color.Model { return s.source.ColorModel() }

// At 返回原图颜色，不重新采样或量化
// 入参: x 横向显示坐标, y 纵向显示坐标
// 返回: color.Color 像素颜色，区域外透明
func (s *orientedTIFFImage) At(x, y int) color.Color {
	p, ok := s.sourcePoint(x, y)
	if !ok {
		return color.NRGBA64{}
	}
	return s.source.At(p.X, p.Y)
}

// NRGBA64At 读取非预乘十六位颜色，保留透明像素中的原始颜色
// 入参: x 横向显示坐标, y 纵向显示坐标
// 返回: color.NRGBA64 像素颜色
func (s *orientedTIFFImage) NRGBA64At(x, y int) color.NRGBA64 {
	p, ok := s.sourcePoint(x, y)
	if !ok {
		return color.NRGBA64{}
	}
	return NRGBA64At(s.source, p.X, p.Y)
}

// RGBA64At 返回预乘十六位像素，保留原始颜色精度
// 入参: x 横向显示坐标, y 纵向显示坐标
// 返回: color.RGBA64 像素颜色
func (s *orientedTIFFImage) RGBA64At(x, y int) color.RGBA64 {
	r, g, b, a := s.At(x, y).RGBA()
	return color.RGBA64{R: uint16(r), G: uint16(g), B: uint16(b), A: uint16(a)}
}

// sourcePoint 将显示坐标映射为存储坐标
// 入参: x 横向显示坐标, y 纵向显示坐标
// 返回: image.Point 原始坐标, bool 是否位于显示区域内
func (s *orientedTIFFImage) sourcePoint(x, y int) (image.Point, bool) {
	if !image.Pt(x, y).In(s.Bounds()) {
		return image.Point{}, false
	}
	w, h := s.Width, s.Height
	switch s.Orientation {
	case 2:
		x = w - 1 - x
	case 3:
		x, y = w-1-x, h-1-y
	case 4:
		y = h - 1 - y
	case 5:
		x, y = y, x
	case 6:
		x, y = y, h-1-x
	case 7:
		x, y = w-1-y, h-1-x
	case 8:
		x, y = w-1-y, x
	}
	b := s.source.Bounds()
	return image.Pt(b.Min.X+x, b.Min.Y+y), true
}

// size 返回应用方向后的显示尺寸
// 返回: image.Point 像素宽高
func (l TIFFLayout) size() image.Point {
	if l.Orientation >= 5 {
		return image.Pt(l.Height, l.Width)
	}
	return image.Pt(l.Width, l.Height)
}
