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

package pdf

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/adler32"
	"image"
	"image/color"
	"io"
	"math"
	"sync"

	"github.com/xiaoqidun/gfxgo"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	"github.com/xiaoqidun/pdfgo"
)

// cmykStripTargetBytes 控制CMYK压缩TIFF单个Strip的目标未压缩字节数
const cmykStripTargetBytes = 128 << 10

// cmykRowBufPool 复用CMYK TIFF行差分缓冲以减少大图重复分配
var cmykRowBufPool sync.Pool

// cmykZlibStreamWriter 基于gfxgo高速DEFLATE封装标准RFC 1950 zlib压缩流
type cmykZlibStreamWriter struct {
	dst   *bytes.Buffer
	fw    *gfxgo.FlateWriter
	adler uint32
}

// StencilImage 按当前填充色读取模板图像，不分配整幅彩色样本
type StencilImage struct {
	Source image.Image
	Fill   color.NRGBA64
}

// NativeImage 按源像素输出原生过程色，不分配完整显示颜色缓冲
type NativeImage struct {
	Source *pdfgo.ImageProcess
	Space  *pdfgo.ColorSpace
}

// cmykTIFFHeaderLayout 保存CMYK TIFF头部各数据段偏移与IFD目录项骨架
type cmykTIFFHeaderLayout struct {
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

// EncodeCMYKTIFF 将直接四色图像保存为无损TIFF，八位不透明图采用四通道八位压缩，不经过显示颜色转换
// 入参: ctx 取消上下文, source PDF源图像
// 返回: []byte 含ICC和非预乘透明度的TIFF，非四色图像为nil, error 解码或编码错误
func EncodeCMYKTIFF(ctx context.Context, source *pdfgo.Image) ([]byte, error) {
	return EncodeCMYKTIFFWithReader(ctx, nil, source)
}

// EncodeCMYKTIFFWithReader 将直接四色图像保存为无损TIFF，满足单级Flate条件时直接封壳零解压直通
// 入参: ctx 取消上下文, reader 可选PDF阅读器用于解析间接对象, source PDF源图像
// 返回: []byte 含ICC和非预乘透明度的TIFF，非四色图像为nil, error 解码或编码错误
func EncodeCMYKTIFFWithReader(ctx context.Context, reader *pdfgo.Reader, source *pdfgo.Image) ([]byte, error) {
	if ctx == nil || source == nil {
		return nil, fmt.Errorf("missing CMYK image context or source")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if source.ImageMask {
		return nil, nil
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
	if direct, ok, err := tryDirectCMYKFlateTIFF(ctx, reader, source, family); err != nil {
		return nil, err
	} else if ok {
		return direct, nil
	}
	components, err := source.DecodeComponentsViewContext(ctx)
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
	if source.BitsPerComponent <= 8 && isDefaultCMYKDecode(reader, source.Decode) {
		data, ok, err := encodeCMYKTIFFPixels(ctx, components, width, height, profile, true)
		if err != nil {
			return nil, err
		}
		if ok {
			return data, nil
		}
	}
	data, _, err := encodeCMYKTIFFPixels(ctx, components, width, height, profile, false)
	return data, err
}

// resolvePDFObject 借助可选阅读器解析PDF间接引用对象
// 入参: reader 可选PDF阅读器, obj PDF对象
// 返回: pdfgo.Object 解析结果, error 解析错误
func resolvePDFObject(reader *pdfgo.Reader, obj pdfgo.Object) (pdfgo.Object, error) {
	if obj == nil || reader == nil {
		return obj, nil
	}
	return reader.Resolve(obj)
}

// pdfObjectNumber 提取PDF整数或实数对象为float64
// 入参: reader 可选PDF阅读器, obj PDF对象
// 返回: float64 数值, bool 是否为有限数值
func pdfObjectNumber(reader *pdfgo.Reader, obj pdfgo.Object) (float64, bool) {
	resolved, err := resolvePDFObject(reader, obj)
	if err != nil || resolved == nil {
		return 0, false
	}
	switch v := resolved.(type) {
	case pdfgo.Integer:
		return float64(v), true
	case pdfgo.Real:
		f := float64(v)
		return f, !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	return 0, false
}

// isDefaultCMYKDecode 判断Decode数组是否为空或严格等于CMYK默认区间[0 1 0 1 0 1 0 1]
// 入参: reader 可选PDF阅读器, decode PDF Decode数组
// 返回: bool 是否为默认四色区间
func isDefaultCMYKDecode(reader *pdfgo.Reader, decode pdfgo.Array) bool {
	if len(decode) == 0 {
		return true
	}
	if len(decode) != 8 {
		return false
	}
	for i := range 8 {
		v, ok := pdfObjectNumber(reader, decode[i])
		if !ok {
			return false
		}
		want := 0.0
		if i&1 == 1 {
			want = 1.0
		}
		if v != want {
			return false
		}
	}
	return true
}

// tryDirectCMYKFlateTIFF 在严格满足8位无遮罩单级Flate(Predictor=1或2)条件时直接封壳为TIFF Tag 259=8
// 入参: ctx 取消上下文, reader 可选PDF阅读器, source PDF源图像, family 已判定的颜色空间家族
// 返回: []byte 封壳TIFF字节, bool 是否命中直通, error 取消或不可恢复错误
func tryDirectCMYKFlateTIFF(ctx context.Context, reader *pdfgo.Reader, source *pdfgo.Image, family pdfgo.Name) ([]byte, bool, error) {
	if source.BitsPerComponent != 8 || source.ImageMask || source.Mask != nil || source.SoftMask != nil || source.Stream == nil || source.Stream.Dictionary == nil {
		return nil, false, nil
	}
	width, height := source.Width, source.Height
	if width <= 0 || height <= 0 || width > int(^uint(0)>>1)/10 || uint64(width) > uint64(^uint32(0))/10 || uint64(height) > uint64(^uint32(0)) {
		return nil, false, nil
	}
	if uint64(width)*4 > uint64(^uint32(0))/uint64(height) {
		return nil, false, nil
	}
	if !isDefaultCMYKDecode(reader, source.Decode) {
		return nil, false, nil
	}
	dict := source.Stream.Dictionary
	if dict["Mask"] != nil || dict["SMask"] != nil || dict["Matte"] != nil || dict["F"] != nil || dict["FFilter"] != nil || dict["FDecodeParms"] != nil {
		return nil, false, nil
	}
	if smaskInData := dict["SMaskInData"]; smaskInData != nil {
		if v, ok := pdfObjectNumber(reader, smaskInData); !ok || v != 0 {
			return nil, false, nil
		}
	}
	if decObj := dict["Decode"]; decObj != nil {
		resolved, err := resolvePDFObject(reader, decObj)
		if err != nil {
			return nil, false, nil
		}
		if resolved != nil {
			arr, ok := resolved.(pdfgo.Array)
			if !ok || !isDefaultCMYKDecode(reader, arr) {
				return nil, false, nil
			}
		}
	}
	masked, err := source.HasMask()
	if err != nil || masked {
		return nil, false, err
	}
	filterObj, err := resolvePDFObject(reader, dict["Filter"])
	if err != nil || filterObj == nil {
		return nil, false, nil
	}
	var filterName pdfgo.Name
	switch v := filterObj.(type) {
	case pdfgo.Name:
		filterName = v
	case pdfgo.Array:
		if len(v) != 1 {
			return nil, false, nil
		}
		elem, err := resolvePDFObject(reader, v[0])
		if err != nil {
			return nil, false, nil
		}
		filterName, _ = elem.(pdfgo.Name)
	default:
		return nil, false, nil
	}
	if filterName != "FlateDecode" && filterName != "Fl" {
		return nil, false, nil
	}
	predictor := 1
	if dpObj := dict["DecodeParms"]; dpObj != nil {
		resolved, err := resolvePDFObject(reader, dpObj)
		if err != nil {
			return nil, false, nil
		}
		if arr, ok := resolved.(pdfgo.Array); ok {
			if len(arr) > 1 {
				return nil, false, nil
			}
			if len(arr) == 1 {
				resolved, err = resolvePDFObject(reader, arr[0])
				if err != nil {
					return nil, false, nil
				}
			} else {
				resolved = nil
			}
		}
		if resolved != nil {
			dpDict, ok := resolved.(pdfgo.Dictionary)
			if !ok {
				return nil, false, nil
			}
			if predObj := dpDict["Predictor"]; predObj != nil {
				pred, ok := pdfObjectNumber(reader, predObj)
				if !ok || (pred != 1 && pred != 2) {
					return nil, false, nil
				}
				predictor = int(pred)
			}
			if predictor == 2 {
				colors := 1.0
				if colorsObj := dpDict["Colors"]; colorsObj != nil {
					v, ok := pdfObjectNumber(reader, colorsObj)
					if !ok {
						return nil, false, nil
					}
					colors = v
				}
				bpc := 8.0
				if bpcObj := dpDict["BitsPerComponent"]; bpcObj != nil {
					v, ok := pdfObjectNumber(reader, bpcObj)
					if !ok {
						return nil, false, nil
					}
					bpc = v
				}
				cols := 1.0
				if colsObj := dpDict["Columns"]; colsObj != nil {
					v, ok := pdfObjectNumber(reader, colsObj)
					if !ok {
						return nil, false, nil
					}
					cols = v
				}
				if colors != 4 || bpc != 8 || int(cols) != width {
					return nil, false, nil
				}
			}
		}
	}
	var profile []byte
	if family == "ICCBased" {
		csObj, err := resolvePDFObject(reader, source.ColorSpace)
		if err != nil {
			return nil, false, nil
		}
		arr, ok := csObj.(pdfgo.Array)
		if !ok || len(arr) < 2 {
			return nil, false, nil
		}
		iccObj, err := resolvePDFObject(reader, arr[1])
		if err != nil {
			return nil, false, nil
		}
		iccStream, ok := iccObj.(*pdfgo.Stream)
		if !ok || iccStream == nil {
			return nil, false, nil
		}
		if iccStream.Dictionary != nil {
			if nObj := iccStream.Dictionary["N"]; nObj != nil {
				if nVal, ok := pdfObjectNumber(reader, nObj); !ok || nVal != 4 {
					return nil, false, nil
				}
			}
			if rangeObj := iccStream.Dictionary["Range"]; rangeObj != nil {
				resolvedRange, err := resolvePDFObject(reader, rangeObj)
				if err != nil {
					return nil, false, nil
				}
				if resolvedRange != nil {
					rangeArr, ok := resolvedRange.(pdfgo.Array)
					if !ok || !isDefaultCMYKDecode(reader, rangeArr) {
						return nil, false, nil
					}
				}
			}
		}
		var iccBytes []byte
		if reader != nil {
			iccBytes, err = reader.DecodeStreamContext(ctx, iccStream)
		} else {
			iccBytes, err = iccStream.DecodeContext(ctx)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			return nil, false, nil
		}
		space, err := pdfgo.NewICCColorSpace(iccBytes)
		if err != nil || space == nil || space.Model != "DeviceCMYK" || space.Components() != 4 {
			return nil, false, nil
		}
		profile = space.ICCProfile(source.Intent)
	}
	raw := source.Stream.Data
	if len(raw) < 6 {
		return nil, false, nil
	}
	if lenObj := dict["Length"]; lenObj != nil {
		if declared, ok := pdfObjectNumber(reader, lenObj); ok && int64(declared) != int64(len(raw)) {
			return nil, false, nil
		}
	}
	cmf, flg := raw[0], raw[1]
	if cmf&0x0F != 8 || (cmf>>4) > 7 || (uint16(cmf)<<8|uint16(flg))%31 != 0 || flg&0x20 != 0 {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if !verifyCMYKFlateStream(ctx, raw, uint64(width)*uint64(height)*4) {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
	data, err := packCMYKTIFF(width, height, 4, 8, predictor, profile, raw)
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

// verifyCMYKFlateStream 流式验证CMYK原始Flate解压总字节数与Adler-32校验和完整性
// 入参: ctx 取消Context, raw 原始Deflate压缩数据, wantBytes 期望解压字节数
// 返回: bool 压缩流是否完整无误
func verifyCMYKFlateStream(ctx context.Context, raw []byte, wantBytes uint64) bool {
	zr, err := gfxgo.AcquireZlibReader(bytes.NewReader(raw))
	if err != nil {
		return false
	}
	defer gfxgo.ReleaseZlibReader(zr)
	var buf [32 << 10]byte
	var total uint64
	for {
		if ctx.Err() != nil {
			return false
		}
		n, readErr := zr.Read(buf[:])
		if n > 0 {
			total += uint64(n)
			if total > wantBytes {
				return false
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return false
		}
	}
	if total != wantBytes {
		return false
	}
	return zr.Close() == nil
}

// buildCMYKTIFFHeaderLayout 计算单或多Strip CMYK TIFF的IFD骨架与预留头部偏移
// 入参: width 图像宽度, height 图像高度, samples 通道数, rowsPerStrip 每个Strip行数, stripCount Strip数量, predictor 预测器编号, profileLen ICC字节长度
// 返回: cmykTIFFHeaderLayout 头部布局, error 超限错误
func buildCMYKTIFFHeaderLayout(width, height, samples, rowsPerStrip, stripCount, predictor, profileLen int) (cmykTIFFHeaderLayout, error) {
	entries := cmykTIFFEntries(width, height, samples, rowsPerStrip, stripCount, predictor, profileLen)
	layout := cmykTIFFHeaderLayout{entries: entries, bitsIdx: -1, offsetsIdx: -1, countsIdx: -1, profileIdx: -1}
	for i, e := range entries {
		switch e[0] {
		case 258:
			layout.bitsIdx = i
		case 273:
			layout.offsetsIdx = i
		case 279:
			layout.countsIdx = i
		case 34675:
			layout.profileIdx = i
		}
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

// writeCMYKTIFFHeader 将TIFF头、IFD、BitsPerSample、Strip索引表与ICC配置原地写入预留头部空间
// 入参: dst 完整TIFF目标缓冲, layout 头部布局, samples 通道数, depth 位深, profile 可选ICC配置, stripOffsets 各Strip偏移, stripCounts 各Strip字节长度
func writeCMYKTIFFHeader(dst []byte, layout cmykTIFFHeaderLayout, samples, depth int, profile []byte, stripOffsets, stripCounts []uint32) {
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
		p := dst[10+i*12:]
		binary.LittleEndian.PutUint16(p, uint16(entry[0]))
		binary.LittleEndian.PutUint16(p[2:], uint16(entry[1]))
		binary.LittleEndian.PutUint32(p[4:], entry[2])
		binary.LittleEndian.PutUint32(p[8:], entry[3])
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

// packCMYKTIFF 将已压缩单Strip Deflate字节流按标准Little-Endian TIFF格式预留头部单次分配封壳
// 入参: width 图像宽度, height 图像高度, samples 通道数, depth 位深, predictor 预测器编号, profile 可选ICC配置, compressed Deflate压缩载荷
// 返回: []byte 完整TIFF字节, error 尺寸超限错误
func packCMYKTIFF(width, height, samples, depth, predictor int, profile, compressed []byte) ([]byte, error) {
	layout, err := buildCMYKTIFFHeaderLayout(width, height, samples, height, 1, predictor, len(profile))
	if err != nil {
		return nil, err
	}
	total := layout.dataOffset + uint64(len(compressed))
	if total > uint64(^uint32(0)) || total > uint64(int(^uint(0)>>1)) {
		return nil, fmt.Errorf("CMYK TIFF exceeds size limit")
	}
	data := make([]byte, int(total))
	writeCMYKTIFFHeader(data, layout, samples, depth, profile, []uint32{uint32(layout.dataOffset)}, []uint32{uint32(len(compressed))})
	copy(data[int(layout.dataOffset):], compressed)
	return data, nil
}

// cmykRowsPerStrip 按64至256KB目标Strip原始容量计算每Strip行数
// 入参: width 图像宽度, height 图像高度, pixelBytes 单像素字节数
// 返回: int 每Strip行数
func cmykRowsPerStrip(width, height, pixelBytes int) int {
	rowBytes := width * pixelBytes
	if rowBytes <= 0 {
		return height
	}
	rows := max(1, cmykStripTargetBytes/rowBytes)
	if rows > height {
		return height
	}
	return rows
}

// cmykHorizontalDiff8 对8位多通道扫描行执行TIFF Tag 317=2水平差分编码
// 入参: dst 输出差分行, src 源扫描行, samples 通道数
func cmykHorizontalDiff8(dst, src []byte, samples int) {
	copy(dst[:samples], src[:samples])
	for i := samples; i < len(src); i++ {
		dst[i] = src[i] - src[i-samples]
	}
}

// cmykHorizontalDiff16LE 对16位多通道uint16行执行TIFF Tag 317=2按样本水平差分并输出Little-Endian字节
// 入参: dst 输出字节行, src 源uint16像素行, samples 通道数
func cmykHorizontalDiff16LE(dst []byte, src []uint16, samples int) {
	for i := 0; i < samples; i++ {
		binary.LittleEndian.PutUint16(dst[i*2:], src[i])
	}
	for i := samples; i < len(src); i++ {
		binary.LittleEndian.PutUint16(dst[i*2:], src[i]-src[i-samples])
	}
}

// cmykPixEightBitCheck 在纯整数下检查16位交错分量是否可无损表达为8位不透明CMYK
// 入参: ctx 取消上下文, pix 16位交错分量切片, width 宽度, height 高度
// 返回: bool 是否完全不透明且可无损降为8位, error 取消错误
func cmykPixEightBitCheck(ctx context.Context, pix []uint16, width, height int) (bool, error) {
	total := width * height
	for i := 0; i < total; i++ {
		if i&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		off := i * 5
		if pix[off+4] != 65535 || pix[off]%257 != 0 || pix[off+1]%257 != 0 || pix[off+2]%257 != 0 || pix[off+3]%257 != 0 {
			return false, nil
		}
	}
	return true, nil
}

// ImageProcessColorants 识别可在四色设备上直接绘制的专色色料
// 入参: image PDF图像
// 返回: [4]bool 参与绘制的四色通道, bool 是否全部属于印刷原色, error 色空间错误
func ImageProcessColorants(image *pdfgo.Image) ([4]bool, bool, error) {
	source, err := image.ColorantSpace()
	if err != nil {
		return [4]bool{}, false, err
	}
	space, err := pdfgo.NewDeviceColorSpace("DeviceCMYK")
	if err != nil {
		return [4]bool{}, false, err
	}
	device, err := pdfgo.NewColorantDevice(space, nil)
	if err != nil {
		return [4]bool{}, false, err
	}
	process := source.PrepareProcess(device, space, false)
	mask := process.Mask()
	return mask, mask != ([4]bool{}), nil
}

// acquireCMYKZlib 从gfxgo全局强热池借用高速DEFLATE并初始化RFC 1950 zlib流写入器
// 入参: dst 输出缓冲
// 返回: *cmykZlibStreamWriter 压缩写入器
func acquireCMYKZlib(dst *bytes.Buffer) *cmykZlibStreamWriter {
	return &cmykZlibStreamWriter{
		dst:   dst,
		fw:    gfxgo.AcquireFlateWriter(dst, 6),
		adler: 1,
	}
}

// releaseCMYKZlib 归还底层gfxgo高速DEFLATE压缩器
// 入参: w 待归还压缩写入器
func releaseCMYKZlib(w *cmykZlibStreamWriter) {
	if w == nil || w.fw == nil {
		return
	}
	gfxgo.ReleaseFlateWriter(w.fw)
	w.fw = nil
	w.dst = nil
}

// updateAdler32 增量更新RFC 1950 Adler-32校验和
// 入参: s 当前校验状态, p 新增数据切片
// 返回: uint32 更新后的校验状态
func updateAdler32(s uint32, p []byte) uint32 {
	if len(p) == 0 {
		return s
	}
	if s == 1 {
		return adler32.Checksum(p)
	}
	const mod = 65521
	s1 := s & 0xffff
	s2 := s >> 16
	for len(p) > 0 {
		var chunk []byte
		if len(p) > 5552 {
			chunk, p = p[:5552], p[5552:]
		} else {
			chunk, p = p, nil
		}
		for _, b := range chunk {
			s1 += uint32(b)
			s2 += s1
		}
		s1 %= mod
		s2 %= mod
	}
	return s2<<16 | s1
}

// encodeCMYKTIFFPixels 默认启用Tag 317=2水平差分与多Strip压缩编码CMYK无损TIFF，预留头部避免二次拷贝
// 入参: ctx 取消上下文, components 四色分量视图, width 图像宽度, height 图像高度, profile 可选ICC配置, eightBit 是否尝试八位编码
// 返回: []byte TIFF字节, bool 是否完成编码, error 编码或取消错误
func encodeCMYKTIFFPixels(ctx context.Context, components *pdfgo.ImageComponents, width, height int, profile []byte, eightBit bool) ([]byte, bool, error) {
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
	if eightBit && hasPix16 {
		ok, err := cmykPixEightBitCheck(ctx, components.Pix, width, height)
		if err != nil || !ok {
			return nil, false, err
		}
	}
	rowsPerStrip := cmykRowsPerStrip(width, height, pixelBytes)
	stripCount := (height + rowsPerStrip - 1) / rowsPerStrip
	layout, err := buildCMYKTIFFHeaderLayout(width, height, samples, rowsPerStrip, stripCount, 2, len(profile))
	if err != nil {
		return nil, false, err
	}
	headerLen := int(layout.dataOffset)
	estSize := headerLen + min(width*height*pixelBytes/2+stripCount*64, 32<<20)
	buf := bytes.NewBuffer(make([]byte, headerLen, estSize))
	stripOffsets := make([]uint32, stripCount)
	stripCounts := make([]uint32, stripCount)
	rowBytes := width * pixelBytes
	var row []byte
	var rowPtr *[]byte
	if rowBytes <= 1<<20 {
		if pooled, ok := cmykRowBufPool.Get().(*[]byte); ok && cap(*pooled) >= rowBytes {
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
		defer cmykRowBufPool.Put(rowPtr)
	}
	var rowRaw8 []byte
	var rowRaw16 []uint16
	if !hasCMYK8 && eightBit {
		rowRaw8 = make([]byte, width*4)
	}
	if !eightBit && !hasPix16 {
		rowRaw16 = make([]uint16, width*5)
	}
	writer := acquireCMYKZlib(buf)
	defer releaseCMYKZlib(writer)
	bounds := components.Rect
	for s := range stripCount {
		yStart := s * rowsPerStrip
		yEnd := min(height, yStart+rowsPerStrip)
		stripStart := uint64(buf.Len())
		if stripStart > uint64(^uint32(0)) {
			return nil, false, fmt.Errorf("CMYK TIFF exceeds size limit")
		}
		stripOffsets[s] = uint32(stripStart)
		writer.Reset(buf)
		for y := yStart; y < yEnd; y++ {
			if err := ctx.Err(); err != nil {
				_ = writer.Close()
				return nil, false, err
			}
			if hasCMYK8 {
				cmykHorizontalDiff8(row, cmyk8Pix[y*cmyk8Stride:y*cmyk8Stride+rowBytes], 4)
			} else if eightBit && hasPix16 {
				pixRow := components.Pix[y*width*5 : (y+1)*width*5]
				for x := range width {
					srcOff := x * 5
					dstOff := x * 4
					rowRaw8[dstOff] = byte(pixRow[srcOff] >> 8)
					rowRaw8[dstOff+1] = byte(pixRow[srcOff+1] >> 8)
					rowRaw8[dstOff+2] = byte(pixRow[srcOff+2] >> 8)
					rowRaw8[dstOff+3] = byte(pixRow[srcOff+3] >> 8)
				}
				cmykHorizontalDiff8(row, rowRaw8, 4)
			} else if !eightBit && hasPix16 {
				cmykHorizontalDiff16LE(row, components.Pix[y*width*5:(y+1)*width*5], 5)
			} else if eightBit {
				for x := range width {
					if x&1023 == 0 {
						if err := ctx.Err(); err != nil {
							_ = writer.Close()
							return nil, false, err
						}
					}
					values, alpha := components.ValuesAt(bounds.Min.X+x, bounds.Min.Y+y)
					if math.IsNaN(alpha) || math.IsInf(alpha, 0) || alpha < 0 || alpha > 1 {
						_ = writer.Close()
						return nil, false, fmt.Errorf("invalid CMYK TIFF component")
					}
					if uint16(alpha*65535+0.5) != 65535 {
						_ = writer.Close()
						return nil, false, nil
					}
					dstOff := x * 4
					for channel := range 4 {
						value := values[channel]
						if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
							_ = writer.Close()
							return nil, false, fmt.Errorf("invalid CMYK TIFF component")
						}
						word := uint16(value*65535 + 0.5)
						if word%257 != 0 {
							_ = writer.Close()
							return nil, false, nil
						}
						rowRaw8[dstOff+channel] = byte(word >> 8)
					}
				}
				cmykHorizontalDiff8(row, rowRaw8, 4)
			} else {
				for x := range width {
					if x&1023 == 0 {
						if err := ctx.Err(); err != nil {
							_ = writer.Close()
							return nil, false, err
						}
					}
					values, alpha := components.ValuesAt(bounds.Min.X+x, bounds.Min.Y+y)
					dstOff := x * 5
					for channel, value := range [5]float64{values[0], values[1], values[2], values[3], alpha} {
						if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
							_ = writer.Close()
							return nil, false, fmt.Errorf("invalid CMYK TIFF component")
						}
						rowRaw16[dstOff+channel] = uint16(value*65535 + 0.5)
					}
				}
				cmykHorizontalDiff16LE(row, rowRaw16, 5)
			}
			if _, err := writer.Write(row); err != nil {
				_ = writer.Close()
				return nil, false, err
			}
		}
		if err := writer.Close(); err != nil {
			return nil, false, err
		}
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
	writeCMYKTIFFHeader(out, layout, samples, depth, profile, stripOffsets, stripCounts)
	return out, true, nil
}

// cmykTIFFEntries 构建CMYK无损TIFF目录项骨架，严格按Tag升序排列
// 入参: width 图像宽度, height 图像高度, samples 通道数, rowsPerStrip 每Strip行数, stripCount Strip数量, predictor 预测器编号, profileLen ICC字节长度
// 返回: [][4]uint32 目录项列表
func cmykTIFFEntries(width, height, samples, rowsPerStrip, stripCount, predictor, profileLen int) [][4]uint32 {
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
	)
	if predictor == 2 {
		entries = append(entries, [4]uint32{317, 3, 1, 2})
	}
	entries = append(entries, [4]uint32{332, 3, 1, 1})
	if samples == 5 {
		entries = append(entries, [4]uint32{338, 3, 1, 2})
	}
	if profileLen != 0 {
		entries = append(entries, [4]uint32{34675, 7, uint32(profileLen), 0})
	}
	return entries
}

// ColorModel 保留填充色和模板的有效采样精度
// 返回: color.Model 非预乘颜色模型
func (s *StencilImage) ColorModel() color.Model {
	model := s.Source.ColorModel()
	if s.Fill.R%257 == 0 && s.Fill.G%257 == 0 && s.Fill.B%257 == 0 && (model == color.GrayModel || model == color.NRGBAModel || model == color.RGBAModel) {
		return color.NRGBAModel
	}
	return color.NRGBA64Model
}

// Bounds 返回模板图像的采样边界
// 返回: image.Rectangle 图像边界
func (s *StencilImage) Bounds() image.Rectangle { return s.Source.Bounds() }

// At 以模板灰度计算填充覆盖率，不重复变换颜色
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Color 非预乘颜色
func (s *StencilImage) At(x, y int) color.Color {
	return s.NRGBA64At(x, y)
}

// NRGBA64At 直接读取模板覆盖率，保留填充色的有效精度
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.NRGBA64 非预乘颜色
func (s *StencilImage) NRGBA64At(x, y int) color.NRGBA64 {
	if !image.Pt(x, y).In(s.Bounds()) {
		return color.NRGBA64{}
	}
	gray := baseimage.NRGBA64At(s.Source, x, y)
	pixel := s.Fill
	pixel.A = uint16(65535 - gray.R)
	return pixel
}

// ColorModel 保留16位原生分量与源透明度
// 返回: color.Model 非预乘颜色模型
func (s *NativeImage) ColorModel() color.Model { return color.NRGBA64Model }

// Bounds 返回源图像的完整采样边界
// 返回: image.Rectangle 原始像素边界
func (s *NativeImage) Bounds() image.Rectangle { return s.Source.Bounds() }

// Opaque 检查原生过程色图像透明度，不执行逐像素色域变换
// 返回: bool 是否完全不透明
func (s *NativeImage) Opaque() bool {
	return s != nil && s.Source.Opaque()
}

// At 获取按OFD输出映射的原生颜色
// 入参: x 横坐标, y 纵坐标
// 返回: color.Color 非预乘颜色
func (s *NativeImage) At(x, y int) color.Color { return s.NRGBA64At(x, y) }

// NRGBA64At 按原始精度转换设备过程色，不进行页面采样或备用变换
// 入参: x 横坐标, y 纵坐标
// 返回: color.NRGBA64 非预乘颜色
func (s *NativeImage) NRGBA64At(x, y int) color.NRGBA64 {
	if !image.Pt(x, y).In(s.Bounds()) {
		return color.NRGBA64{}
	}
	values, alpha := s.Source.ValuesAt(x, y)
	rgb, _ := OutputColor(s.Space, values)
	return color.NRGBA64{R: uint16(math.Round(rgb[0] * 65535)), G: uint16(math.Round(rgb[1] * 65535)), B: uint16(math.Round(rgb[2] * 65535)), A: uint16(math.Round(alpha * 65535))}
}

// Reset 重置zlib流并写入标准两字节默认压缩头
// 入参: dst 目标输出缓冲
func (w *cmykZlibStreamWriter) Reset(dst *bytes.Buffer) {
	w.dst = dst
	w.adler = 1
	dst.WriteByte(0x78)
	dst.WriteByte(0x9c)
	w.fw.Reset(dst)
}

// Write 压缩字节并增量更新Adler-32校验和
// 入参: p 输入像素行
// 返回: int 写入字节数, error 压缩错误
func (w *cmykZlibStreamWriter) Write(p []byte) (int, error) {
	w.adler = updateAdler32(w.adler, p)
	return w.fw.Write(p)
}

// Close 结束DEFLATE块并追加四字节大端Adler-32尾校验
// 返回: error 冲刷错误
func (w *cmykZlibStreamWriter) Close() error {
	if err := w.fw.Close(); err != nil {
		return err
	}
	var tail [4]byte
	binary.BigEndian.PutUint32(tail[:], w.adler)
	_, err := w.dst.Write(tail[:])
	return err
}
