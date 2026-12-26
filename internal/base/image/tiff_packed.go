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
	"compress/zlib"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"io"

	tifflzw "golang.org/x/image/tiff/lzw"
)

// maxTIFFPackedTilePixels与maxTIFFPackedTileBytes限制单个紧凑瓦片的像素数与字节数上限，防止超大瓦片触发OOM或整型溢出
const (
	maxTIFFPackedTilePixels uint64 = 64 << 20
	maxTIFFPackedTileBytes  uint64 = 128 << 20
)

// packed2BitTo16与packed2BitTo8将2位像素值快速扩展为16位或8位灰度值
var (
	packed2BitTo16 = [4]uint16{0x0000, 0x5555, 0xaaaa, 0xffff}
	packed2BitTo8  = [4]uint8{0x00, 0x55, 0xaa, 0xff}
)

// packedBitsPlane 以原生2位或4位紧凑位流保存TIFF单平面或交错像素
type packedBitsPlane struct {
	pix     []byte
	stride  int
	width   int
	height  int
	bits    uint8
	samples int
}

// tiffPackedSpec 保存原生2位或4位紧凑平面的解码规格
type tiffPackedSpec struct {
	bits        uint8
	samples     int
	compression uint32
	predictor   uint32
	tileWidth   int
	tileHeight  int
	rowsPerStr  int
	blockStart  uint32
	blockCount  uint32
	locEntry    []byte
	lenEntry    []byte
}

// canDecodeTIFFPacked 判断压缩方式是否支持原生2位或4位紧凑位流解码
// 入参: compression TIFF压缩方式
// 返回: bool 是否支持原生紧凑解码
func canDecodeTIFFPacked(compression uint32) bool {
	return compression == 1 || compression == 5 || compression == 8 || compression == 32946 || compression == 32773
}

// decodeTIFFPackedPlane 直接将2位或4位TIFF条带/瓦片解码到原生紧凑位缓冲
// 入参: ctx 取消上下文, data TIFF原始数据, order 字节序, width 图像宽度, height 图像高度, spec 解码规格
// 返回: *packedBitsPlane 紧凑位平面, error 解码或取消错误
func decodeTIFFPackedPlane(ctx context.Context, data []byte, order binary.ByteOrder, width, height int, spec tiffPackedSpec) (*packedBitsPlane, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if width <= 0 || height <= 0 || spec.samples <= 0 || (spec.bits != 2 && spec.bits != 4) {
		return nil, fmt.Errorf("TIFF packed plane dimensions exceed capacity")
	}
	maxInt := uint64(int(^uint(0) >> 1))
	uWidth, uHeight, uSamples, uBits := uint64(width), uint64(height), uint64(spec.samples), uint64(spec.bits)
	if uWidth > maxInt/uSamples || uWidth*uSamples > (maxInt-7)/uBits {
		return nil, fmt.Errorf("TIFF packed plane dimensions exceed capacity")
	}
	uRowBytes := (uWidth*uSamples*uBits + 7) / 8
	if uRowBytes == 0 || uRowBytes > maxInt/uHeight {
		return nil, fmt.Errorf("TIFF packed plane dimensions exceed capacity")
	}
	rowBytes := int(uRowBytes)
	plane := &packedBitsPlane{
		pix:     make([]byte, rowBytes*height),
		stride:  rowBytes,
		width:   width,
		height:  height,
		bits:    spec.bits,
		samples: spec.samples,
	}
	if spec.tileWidth > 0 {
		if spec.tileHeight <= 0 {
			return nil, fmt.Errorf("invalid TIFF packed tile dimensions")
		}
		uTileW, uTileH := uint64(spec.tileWidth), uint64(spec.tileHeight)
		if uTileW > maxTIFFPackedTilePixels/uTileH {
			return nil, fmt.Errorf("TIFF packed tile dimensions exceed capacity")
		}
		if uTileW > maxInt/uSamples || uTileW*uSamples > (maxInt-7)/uBits {
			return nil, fmt.Errorf("TIFF packed tile dimensions exceed capacity")
		}
		uTileRowBytes := (uTileW*uSamples*uBits + 7) / 8
		tileLimit := min(maxTIFFPackedTileBytes, maxInt)
		if uTileRowBytes == 0 || uTileRowBytes > tileLimit/uTileH {
			return nil, fmt.Errorf("TIFF packed tile dimensions exceed capacity")
		}
		uTilesAcross := (uWidth-1)/uTileW + 1
		if uTilesAcross > maxInt {
			return nil, fmt.Errorf("TIFF packed tile dimensions exceed capacity")
		}
		tileRowBytes := int(uTileRowBytes)
		tileBytes := int(uTileRowBytes * uTileH)
		blockBuf := make([]byte, tileBytes)
		for i := uint32(0); i < spec.blockCount; i++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			raw, err := tiffPackedBlockData(data, order, spec.locEntry, spec.lenEntry, spec.blockStart+i)
			if err != nil {
				return nil, err
			}
			decoded, err := decompressTIFFBlock(ctx, raw, spec.compression, blockBuf[:tileBytes])
			if err != nil {
				return nil, err
			}
			tx := uint64(i) % uTilesAcross
			ty := uint64(i) / uTilesAcross
			if tx > maxInt/uTileW || ty > maxInt/uTileH {
				continue
			}
			x0 := int(tx * uTileW)
			y0 := int(ty * uTileH)
			copyW := min(spec.tileWidth, width-x0)
			copyH := min(spec.tileHeight, height-y0)
			if copyW <= 0 || copyH <= 0 {
				continue
			}
			dstByteOff := int(uint64(x0) * uSamples * uBits / 8)
			copyBytes := min(int((uint64(copyW)*uSamples*uBits+7)/8), plane.stride-dstByteOff)
			for r := range copyH {
				srcRow := decoded[r*tileRowBytes : (r+1)*tileRowBytes]
				dstRow := plane.pix[(y0+r)*plane.stride+dstByteOff : (y0+r)*plane.stride+dstByteOff+copyBytes]
				copy(dstRow, srcRow[:copyBytes])
				if spec.predictor == 2 {
					restorePackedPredictionRow(dstRow, copyW*spec.samples, spec.samples, spec.bits)
				}
			}
		}
		return plane, ctx.Err()
	}
	if spec.rowsPerStr <= 0 {
		return nil, fmt.Errorf("invalid TIFF packed strip rows")
	}
	for i := uint32(0); i < spec.blockCount; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if uint64(i) > uint64(height-1)/uint64(spec.rowsPerStr) {
			break
		}
		y0 := int(i) * spec.rowsPerStr
		rows := min(spec.rowsPerStr, height-y0)
		if rows <= 0 {
			break
		}
		raw, err := tiffPackedBlockData(data, order, spec.locEntry, spec.lenEntry, spec.blockStart+i)
		if err != nil {
			return nil, err
		}
		need := rows * rowBytes
		dst := plane.pix[y0*plane.stride : (y0+rows)*plane.stride]
		decoded, err := decompressTIFFBlock(ctx, raw, spec.compression, dst[:need])
		if err != nil {
			return nil, err
		}
		if len(decoded) > 0 && &decoded[0] != &dst[0] {
			copy(dst, decoded[:need])
		}
		if spec.predictor == 2 {
			for r := range rows {
				restorePackedPredictionRow(dst[r*rowBytes:(r+1)*rowBytes], width*spec.samples, spec.samples, spec.bits)
			}
		}
	}
	return plane, ctx.Err()
}

// tiffPackedBlockData 读取指定条带或瓦片的原始压缩字节切片
// 入参: data TIFF编码, order 字节序, locEntry 偏移条目, lenEntry 长度条目, index 块序号
// 返回: []byte 块字节切片, error 越界或格式错误
func tiffPackedBlockData(data []byte, order binary.ByteOrder, locEntry, lenEntry []byte, index uint32) ([]byte, error) {
	at, err := tiffPlaneValue(data, order, locEntry, index)
	if err != nil {
		return nil, err
	}
	size, err := tiffPlaneValue(data, order, lenEntry, index)
	if err != nil || size == 0 || uint64(at)+uint64(size) > uint64(len(data)) {
		return nil, fmt.Errorf("truncated TIFF plane block")
	}
	return data[uint64(at) : uint64(at)+uint64(size)], nil
}

// decompressTIFFBlock 将单个TIFF条带或瓦片按标准压缩方式解压到目标缓冲
// 入参: ctx 取消上下文, raw 压缩字节, compression 压缩算法, dst 目标缓冲
// 返回: []byte 解压后的字节视图, error 解压或取消错误
func decompressTIFFBlock(ctx context.Context, raw []byte, compression uint32, dst []byte) ([]byte, error) {
	switch compression {
	case 1:
		if len(raw) < len(dst) {
			return nil, fmt.Errorf("truncated uncompressed TIFF block")
		}
		return raw[:len(dst)], nil
	case 32773:
		return decodeTIFFPackBits(ctx, raw, dst)
	case 8, 32946:
		zr, err := zlib.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		_, err = io.ReadFull(contextInput{ReadCloser: zr, ctx: ctx}, dst)
		closeErr := zr.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		return dst, nil
	case 5:
		lr := tifflzw.NewReader(bytes.NewReader(raw), tifflzw.MSB, 8)
		_, err := io.ReadFull(contextInput{ReadCloser: lr, ctx: ctx}, dst)
		closeErr := lr.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		return dst, nil
	default:
		return nil, fmt.Errorf("unsupported TIFF packed plane compression")
	}
}

// decodeTIFFPackBits 按TIFF 6.0第9节解码PackBits压缩块
// 入参: ctx 取消上下文, src 压缩字节, dst 目标缓冲
// 返回: []byte 解压结果, error 截断或取消错误
func decodeTIFFPackBits(ctx context.Context, src, dst []byte) ([]byte, error) {
	si, di := 0, 0
	for di < len(dst) {
		if di&8191 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if si >= len(src) {
			return nil, fmt.Errorf("truncated TIFF PackBits block")
		}
		n := int(int8(src[si]))
		si++
		if n >= 0 {
			count := n + 1
			if si+count > len(src) {
				return nil, fmt.Errorf("truncated TIFF PackBits literal")
			}
			take := min(count, len(dst)-di)
			copy(dst[di:di+take], src[si:si+take])
			si += count
			di += take
		} else if n >= -127 {
			if si >= len(src) {
				return nil, fmt.Errorf("truncated TIFF PackBits run")
			}
			val := src[si]
			si++
			count := -n + 1
			take := min(count, len(dst)-di)
			for i := range take {
				dst[di+i] = val
			}
			di += take
		}
	}
	return dst, nil
}

// restorePackedPredictionRow 在2位或4位紧凑行缓冲上原地恢复TIFF水平差分预测
// 入参: row 紧凑行字节, totalSamples 总采样数, stride 每像素通道数, bits 位深
func restorePackedPredictionRow(row []byte, totalSamples, stride int, bits uint8) {
	if bits == 4 {
		for col := stride; col < totalSamples; col++ {
			prevCol := col - stride
			pb := row[prevCol>>1]
			var prev byte
			if prevCol&1 == 0 {
				prev = pb >> 4
			} else {
				prev = pb & 0x0f
			}
			cb := row[col>>1]
			if col&1 == 0 {
				cur := ((cb >> 4) + prev) & 0x0f
				row[col>>1] = (cur << 4) | (cb & 0x0f)
			} else {
				cur := ((cb & 0x0f) + prev) & 0x0f
				row[col>>1] = (cb & 0xf0) | cur
			}
		}
		return
	}
	for col := stride; col < totalSamples; col++ {
		prevCol := col - stride
		prevShift := uint(6 - (prevCol&3)*2)
		prev := (row[prevCol>>2] >> prevShift) & 3
		curShift := uint(6 - (col&3)*2)
		cb := row[col>>2]
		cur := (((cb >> curShift) & 3) + prev) & 3
		mask := byte(3) << curShift
		row[col>>2] = (cb &^ mask) | (cur << curShift)
	}
}

// Bounds 返回紧凑位平面的采样坐标范围
// 返回: image.Rectangle 采样边界
func (p *packedBitsPlane) Bounds() image.Rectangle {
	return image.Rect(0, 0, p.width*p.samples, p.height)
}

// ColorModel 返回灰度颜色模型
// 返回: color.Model 灰度模型
func (p *packedBitsPlane) ColorModel() color.Model { return color.GrayModel }

// At 读取指定采样位置的灰度颜色
// 入参: x 采样列号, y 行号
// 返回: color.Color 灰度颜色
func (p *packedBitsPlane) At(x, y int) color.Color {
	return color.Gray{Y: p.sampleAt8(x, y)}
}

// sampleAt 读取紧凑位流中的单个采样并扩展为16位无符号值
// 入参: col 采样列号, y 行号
// 返回: uint16 16位归一化采样
func (p *packedBitsPlane) sampleAt(col, y int) uint16 {
	if y < 0 || y >= p.height || col < 0 || col >= p.width*p.samples {
		return 0
	}
	if p.bits == 4 {
		b := p.pix[y*p.stride+(col>>1)]
		if col&1 == 0 {
			return uint16(b>>4) * 0x1111
		}
		return uint16(b&0x0f) * 0x1111
	}
	b := p.pix[y*p.stride+(col>>2)]
	return packed2BitTo16[(b>>uint(6-(col&3)*2))&3]
}

// sampleAt8 读取紧凑位流中的单个采样并扩展为8位无符号值
// 入参: col 采样列号, y 行号
// 返回: uint8 8位归一化采样
func (p *packedBitsPlane) sampleAt8(col, y int) uint8 {
	if y < 0 || y >= p.height || col < 0 || col >= p.width*p.samples {
		return 0
	}
	if p.bits == 4 {
		b := p.pix[y*p.stride+(col>>1)]
		if col&1 == 0 {
			return (b >> 4) * 0x11
		}
		return (b & 0x0f) * 0x11
	}
	b := p.pix[y*p.stride+(col>>2)]
	return packed2BitTo8[(b>>uint(6-(col&3)*2))&3]
}
