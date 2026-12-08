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
	"compress/zlib"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"io"
	"math"
	"sync"

	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	"github.com/xiaoqidun/pdfgo"
)

// cmykZlibPool 复用CMYK TIFF行级压缩使用的默认级别zlib写入器
var cmykZlibPool sync.Pool

// cmykZlibReaderPool 复用CMYK直通校验使用的zlib解压器
var cmykZlibReaderPool sync.Pool

// emptyCMYKZlibStream 为最小合法空zlib压缩流，用于归还解压器前释放源切片引用
var emptyCMYKZlibStream = []byte{0x78, 0x01, 0x01, 0x00, 0x00, 0xff, 0xff, 0x00, 0x00, 0x00, 0x01}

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

// tryDirectCMYKFlateTIFF 在严格满足8位无遮罩单级Flate(Predictor=1)条件时直接封壳为TIFF Tag 259=8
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
				if pred, ok := pdfObjectNumber(reader, predObj); !ok || pred != 1 {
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
	data, err := packCMYKTIFF(width, height, 4, 8, profile, raw)
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

// acquireCMYKZlibReader 从对象池借用并重置zlib解压器
// 入参: src 源字节读取器
// 返回: io.ReadCloser zlib解压器, error 流头错误
func acquireCMYKZlibReader(src io.Reader) (io.ReadCloser, error) {
	if v := cmykZlibReaderPool.Get(); v != nil {
		zr := v.(io.ReadCloser)
		if err := zr.(zlib.Resetter).Reset(src, nil); err != nil {
			_ = zr.(zlib.Resetter).Reset(bytes.NewReader(emptyCMYKZlibStream), nil)
			cmykZlibReaderPool.Put(zr)
			return nil, err
		}
		return zr, nil
	}
	return zlib.NewReader(src)
}

// releaseCMYKZlibReader 解除源引用并将zlib解压器归还对象池
// 入参: zr zlib解压器
func releaseCMYKZlibReader(zr io.ReadCloser) {
	if zr == nil {
		return
	}
	if zr.(zlib.Resetter).Reset(bytes.NewReader(emptyCMYKZlibStream), nil) == nil {
		cmykZlibReaderPool.Put(zr)
	}
}

// verifyCMYKFlateStream 流式验证CMYK原始Flate解压总字节数与Adler-32校验和完整性
// 入参: ctx 取消Context, raw 原始Deflate压缩数据, wantBytes 期望解压字节数
// 返回: bool 压缩流是否完整无误
func verifyCMYKFlateStream(ctx context.Context, raw []byte, wantBytes uint64) bool {
	zr, err := acquireCMYKZlibReader(bytes.NewReader(raw))
	if err != nil {
		return false
	}
	defer releaseCMYKZlibReader(zr)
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

// packCMYKTIFF 将已压缩Deflate字节流按标准Little-Endian TIFF格式封壳
// 入参: width 图像宽度, height 图像高度, samples 通道数, depth 位深, profile 可选ICC配置, compressed Deflate压缩载荷
// 返回: []byte 完整TIFF字节, error 尺寸超限错误
func packCMYKTIFF(width, height, samples, depth int, profile, compressed []byte) ([]byte, error) {
	entries := cmykTIFFEntries(width, height, samples, len(profile))
	bitsOffset := uint64(8 + 2 + len(entries)*12 + 4)
	profileOffset := bitsOffset + uint64(samples*2)
	stripOffset := (profileOffset + uint64(len(profile)) + 1) &^ uint64(1)
	if stripOffset > uint64(^uint32(0)) {
		return nil, fmt.Errorf("CMYK TIFF profile exceeds size limit")
	}
	total := stripOffset + uint64(len(compressed))
	if total > uint64(^uint32(0)) || total > uint64(int(^uint(0)>>1)) {
		return nil, fmt.Errorf("CMYK TIFF exceeds size limit")
	}
	entries[2][3] = uint32(bitsOffset)
	entries[5][3] = uint32(stripOffset)
	entries[8][3] = uint32(len(compressed))
	if len(profile) != 0 {
		entries[len(entries)-1][3] = uint32(profileOffset)
	}
	data := make([]byte, int(total))
	copy(data, "II")
	binary.LittleEndian.PutUint16(data[2:], 42)
	binary.LittleEndian.PutUint32(data[4:], 8)
	binary.LittleEndian.PutUint16(data[8:], uint16(len(entries)))
	for i, entry := range entries {
		p := data[10+i*12:]
		binary.LittleEndian.PutUint16(p, uint16(entry[0]))
		binary.LittleEndian.PutUint16(p[2:], uint16(entry[1]))
		binary.LittleEndian.PutUint32(p[4:], entry[2])
		binary.LittleEndian.PutUint32(p[8:], entry[3])
	}
	for i := range samples {
		binary.LittleEndian.PutUint16(data[int(bitsOffset)+2*i:], uint16(depth))
	}
	copy(data[int(profileOffset):], profile)
	copy(data[int(stripOffset):], compressed)
	return data, nil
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

// acquireCMYKZlib 从对象池获取复用默认压缩级别的zlib写入器
// 入参: dst 输出缓冲
// 返回: *zlib.Writer 压缩写入器
func acquireCMYKZlib(dst *bytes.Buffer) *zlib.Writer {
	if cached := cmykZlibPool.Get(); cached != nil {
		w := cached.(*zlib.Writer)
		w.Reset(dst)
		return w
	}
	return zlib.NewWriter(dst)
}

// encodeCMYKTIFFPixels 压缩编码四通道八位或五通道十六位CMYK无损TIFF，优先走8位零浮点快路
// 入参: ctx 取消上下文, components 四色分量视图, width 图像宽度, height 图像高度, profile 可选ICC配置, eightBit 是否尝试八位编码
// 返回: []byte TIFF字节, bool 是否完成编码, error 编码或取消错误
func encodeCMYKTIFFPixels(ctx context.Context, components *pdfgo.ImageComponents, width, height int, profile []byte, eightBit bool) ([]byte, bool, error) {
	if eightBit {
		if pix, stride, ok := components.CMYK8Bytes(); ok && stride >= width*4 && len(pix) >= (height-1)*stride+width*4 {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			var compressed []byte
			if stride == width*4 {
				var err error
				compressed, _, err = pdfgo.CompressFlate(nil, nil, zlib.DefaultCompression, pix[:height*stride])
				if err != nil {
					return nil, false, err
				}
			} else {
				var buf bytes.Buffer
				writer := acquireCMYKZlib(&buf)
				rowBytes := width * 4
				for y := range height {
					if err := ctx.Err(); err != nil {
						_ = writer.Close()
						return nil, false, err
					}
					if _, err := writer.Write(pix[y*stride : y*stride+rowBytes]); err != nil {
						_ = writer.Close()
						return nil, false, err
					}
				}
				if err := writer.Close(); err != nil {
					return nil, false, err
				}
				writer.Reset(io.Discard)
				cmykZlibPool.Put(writer)
				compressed = buf.Bytes()
			}
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			data, err := packCMYKTIFF(width, height, 4, 8, profile, compressed)
			if err != nil {
				return nil, false, err
			}
			return data, true, nil
		}
	}
	samples, depth, pixelBytes := 5, 16, 10
	if eightBit {
		samples, depth, pixelBytes = 4, 8, 4
	}
	entries := cmykTIFFEntries(width, height, samples, len(profile))
	bitsOffset := uint64(8 + 2 + len(entries)*12 + 4)
	profileOffset := bitsOffset + uint64(samples*2)
	stripOffset := (profileOffset + uint64(len(profile)) + 1) &^ uint64(1)
	if stripOffset > uint64(^uint32(0)) {
		return nil, false, fmt.Errorf("CMYK TIFF profile exceeds size limit")
	}
	bounds := components.Rect
	var compressed bytes.Buffer
	writer := acquireCMYKZlib(&compressed)
	row := make([]byte, width*pixelBytes)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			if (x-bounds.Min.X)%1024 == 0 {
				if err := ctx.Err(); err != nil {
					_ = writer.Close()
					return nil, false, err
				}
			}
			values, alpha := components.ValuesAt(x, y)
			pixel := row[(x-bounds.Min.X)*pixelBytes:]
			if eightBit {
				if math.IsNaN(alpha) || math.IsInf(alpha, 0) || alpha < 0 || alpha > 1 {
					_ = writer.Close()
					return nil, false, fmt.Errorf("invalid CMYK TIFF component")
				}
				if uint16(math.Round(alpha*65535)) != 65535 {
					_ = writer.Close()
					return nil, false, nil
				}
				for channel := range 4 {
					value := values[channel]
					if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
						_ = writer.Close()
						return nil, false, fmt.Errorf("invalid CMYK TIFF component")
					}
					word := uint16(math.Round(value * 65535))
					if word%257 != 0 {
						_ = writer.Close()
						return nil, false, nil
					}
					pixel[channel] = byte(word / 257)
				}
			} else {
				for channel, value := range [5]float64{values[0], values[1], values[2], values[3], alpha} {
					if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
						_ = writer.Close()
						return nil, false, fmt.Errorf("invalid CMYK TIFF component")
					}
					binary.LittleEndian.PutUint16(pixel[channel*2:], uint16(math.Round(value*65535)))
				}
			}
		}
		if _, err := writer.Write(row); err != nil {
			_ = writer.Close()
			return nil, false, err
		}
		if stripOffset+uint64(compressed.Len()) > uint64(^uint32(0)) {
			_ = writer.Close()
			return nil, false, fmt.Errorf("CMYK TIFF exceeds size limit")
		}
	}
	if err := writer.Close(); err != nil {
		return nil, false, err
	}
	writer.Reset(io.Discard)
	cmykZlibPool.Put(writer)
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	data, err := packCMYKTIFF(width, height, samples, depth, profile, compressed.Bytes())
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

// cmykTIFFEntries 构建CMYK无损TIFF目录项骨架
// 入参: width 图像宽度, height 图像高度, samples 通道数, profileLen ICC字节长度
// 返回: [][4]uint32 目录项列表
func cmykTIFFEntries(width, height, samples, profileLen int) [][4]uint32 {
	entries := [][4]uint32{
		{256, 4, 1, uint32(width)}, {257, 4, 1, uint32(height)},
		{258, 3, uint32(samples), 0}, {259, 3, 1, 8}, {262, 3, 1, 5},
		{273, 4, 1, 0}, {277, 3, 1, uint32(samples)}, {278, 4, 1, uint32(height)},
		{279, 4, 1, 0}, {284, 3, 1, 1}, {332, 3, 1, 1},
	}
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
