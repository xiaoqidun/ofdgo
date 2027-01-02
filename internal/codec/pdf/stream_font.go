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

package pdf

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/xiaoqidun/gfxgo"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	"github.com/xiaoqidun/pdfgo"
)

// cmapChunkLimit 为ISO 32000-1规定的ToUnicode CMap单段最大映射条数
const cmapChunkLimit = 100

// glyphCIDBlock 保存256个连续源GID到子集CID+1的无锁原子映射槽
type glyphCIDBlock [256]atomic.Uint32

// glyphUnicodeBlock 保存256个连续源GID到Unicode码点+1的无锁原子绑定槽
type glyphUnicodeBlock [256]atomic.Uint32

// FontSource 描述独立于绘图库的PDF输出字体来源与只读SFNT解析结构
type FontSource struct {
	Digest [32]byte
	Name   string
	Bold   bool
	Italic bool
	Data   []byte
	SFNT   *basefont.SFNT
}

// glyphSubsetter 维护源字形编号到连续子集CID的单调双向映射
type glyphSubsetter struct {
	index map[uint16]uint16
	list  []uint16
}

// FontEntry 保存单个PDF输出字体的对象引用、资源名及并发安全无锁字形子集表
type FontEntry struct {
	Ref           pdfgo.Reference
	Name          pdfgo.Name
	Font          *FontSource
	Vertical      bool
	StandardName  string
	mu            sync.Mutex
	cidBlocks     [256]atomic.Pointer[glyphCIDBlock]
	unicodeBlocks [256]atomic.Pointer[glyphUnicodeBlock]
	subset        *glyphSubsetter
}

// FontRegistry 管理文档级PDF字体对象去重、并发字形收集与并行子集写出
type FontRegistry struct {
	mu       sync.RWMutex
	allocRef func() pdfgo.Reference
	entries  map[fontRegistryKey]*FontEntry
	order    []*FontEntry
	subset   bool
	compress bool
	level    int
}

// fontRegistryKey 按字体内容摘要与书写方向隔离PDF字体对象
type fontRegistryKey struct {
	digest   [32]byte
	stdName  string
	vertical bool
}

// compiledFont 保存单个字体并行子集化与压缩后的待写出字节数据
type compiledFont struct {
	entry            *FontEntry
	dict             pdfgo.Dictionary
	toUnicodeData    []byte
	fontFileData     []byte
	fontFileDict     pdfgo.Dictionary
	fontFileKey      pdfgo.Name
	cidMapData       []byte
	encodingCMapData []byte
	encodingCMapDict pdfgo.Dictionary
	subsetTag        string
	baseFontName     string
	err              error
}

// fastDetMix64 对64位整数执行SplitMix64确定性雪崩混淆
// 入参: x 输入64位值
// 返回: uint64 混淆后的64位值
func fastDetMix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// fastDetHash128 计算跨平台确定性128位非密码学高速指纹，用于字体去重与稳定子集标签
// 入参: data 输入字节
// 返回: uint64 低64位摘要, uint64 高64位摘要
func fastDetHash128(data []byte) (uint64, uint64) {
	const (
		p1 = 0x9e3779b185ebca87
		p2 = 0xc2b2ae3d27d4eb4f
		p3 = 0x165667b19e3779f9
		p4 = 0x85ebca77c2b2ae63
	)
	n := uint64(len(data))
	h1 := n ^ p1
	h2 := n*p2 ^ p3
	i := 0
	for ; i+16 <= len(data); i += 16 {
		k1 := binary.LittleEndian.Uint64(data[i:])
		k2 := binary.LittleEndian.Uint64(data[i+8:])
		h1 = bits.RotateLeft64(h1^(k1*p2), 27)*p1 + p4
		h2 = bits.RotateLeft64(h2^(k2*p3), 31)*p2 + p1
	}
	if i+8 <= len(data) {
		k1 := binary.LittleEndian.Uint64(data[i:])
		h1 = bits.RotateLeft64(h1^(k1*p2), 27)*p1 + p4
		i += 8
	}
	var tail uint64
	for shift := uint(0); i < len(data); i, shift = i+1, shift+8 {
		tail |= uint64(data[i]) << shift
	}
	if tail != 0 {
		h2 ^= tail * p3
	}
	h1 = fastDetMix64(h1 ^ n ^ (h2 >> 17))
	h2 = fastDetMix64(h2 ^ (n * p4) ^ (h1 >> 23))
	return h1, h2
}

// fastFontDigest32 将128位确定性非加密指纹扩展为32字节键以兼容FontSource.Digest
// 入参: data 输入字节
// 返回: [32]byte 确定性摘要键
func fastFontDigest32(data []byte) [32]byte {
	h1, h2 := fastDetHash128(data)
	var out [32]byte
	binary.LittleEndian.PutUint64(out[0:8], h1)
	binary.LittleEndian.PutUint64(out[8:16], h2)
	binary.LittleEndian.PutUint64(out[16:24], uint64(len(data)))
	binary.LittleEndian.PutUint64(out[24:32], fastDetMix64(h1^h2^uint64(len(data))))
	return out
}

// NewFontSource 从只读SFNT字体字节解析并构造PDF输出字体来源
// 入参: name 字体名称, data SFNT字节, bold 是否粗体, italic 是否斜体
// 返回: *FontSource 字体来源, error 解析错误
func NewFontSource(name string, data []byte, bold, italic bool) (*FontSource, error) {
	sfnt, err := basefont.ParseSFNT(data)
	if err != nil {
		return nil, err
	}
	return NewFontSourceFromSFNT(name, data, sfnt, fastFontDigest32(data), bold, italic)
}

// NewFontSourceFromSFNT 复用已解析的只读SFNT与内容摘要构造PDF输出字体来源
// 入参: name 字体名称, data SFNT字节, sfnt 已解析字体, digest 内容摘要, bold 是否粗体, italic 是否斜体
// 返回: *FontSource 字体来源, error 解析错误
func NewFontSourceFromSFNT(name string, data []byte, sfnt *basefont.SFNT, digest [32]byte, bold, italic bool) (*FontSource, error) {
	if sfnt == nil {
		return NewFontSource(name, data, bold, italic)
	}
	if strings.TrimSpace(name) == "" {
		name = basefont.SFNTName(sfnt, 6, 4, 1)
	}
	if digest == ([32]byte{}) {
		digest = fastFontDigest32(data)
	}
	return &FontSource{
		Digest: digest,
		Name:   name,
		Bold:   bold,
		Italic: italic,
		Data:   data,
		SFNT:   sfnt,
	}, nil
}

// newGlyphSubsetter 创建预置.notdef(0)字形的子集映射器
// 返回: *glyphSubsetter 子集映射器
func newGlyphSubsetter() *glyphSubsetter {
	return &glyphSubsetter{
		index: map[uint16]uint16{0: 0},
		list:  []uint16{0},
	}
}

// NewFontRegistry 创建文档级并发安全字体注册表
// 入参: allocRef 对象引用分配器, subset 是否启用字形子集化, compress 是否压缩字体流, level zlib压缩级别
// 返回: *FontRegistry 字体注册表
func NewFontRegistry(allocRef func() pdfgo.Reference, subset, compress bool, level int) *FontRegistry {
	return &FontRegistry{
		allocRef: allocRef,
		entries:  make(map[fontRegistryKey]*FontEntry),
		subset:   subset,
		compress: compress,
		level:    level,
	}
}

// fontCompressLevel 将外部传入的zlib压缩级别规整到gfxgo池化压缩器的有效范围，默认使用级别6
// 入参: level 原始压缩级别
// 返回: int 有效压缩级别
func fontCompressLevel(level int) int {
	if level < 0 || level > 9 {
		return 6
	}
	return level
}

// compressFontFlate 复用gfxgo池化ZlibWriter与目标缓冲执行RFC 1950无损Flate压缩
// 入参: zw 可选复用ZlibWriter, zbuf 可选复用缓冲, level 压缩级别, raw 原始字节
// 返回: []byte 独立压缩字节, error 压缩错误
func compressFontFlate(zw *gfxgo.ZlibWriter, zbuf *bytes.Buffer, level int, raw []byte) ([]byte, error) {
	if zbuf == nil {
		zbuf = new(bytes.Buffer)
	}
	zbuf.Reset()
	owned := false
	if zw == nil {
		zw = gfxgo.AcquireZlibWriter(zbuf, fontCompressLevel(level))
		owned = true
	} else {
		zw.Reset(zbuf)
	}
	_, werr := zw.Write(raw)
	cerr := zw.Close()
	if owned {
		gfxgo.ReleaseZlibWriter(zw)
	}
	if werr != nil {
		return nil, werr
	}
	if cerr != nil {
		return nil, cerr
	}
	return bytes.Clone(zbuf.Bytes()), nil
}

// compileFontEntry 将单个字体登记项编译为Type1或Type0+CIDFont字典及压缩字体流
// 入参: entry 字体登记项, doSubset 是否子集化, compress 是否Flate压缩, level zlib级别, zw 复用压缩器, zbuf 复用缓冲
// 返回: compiledFont 编译结果, *gfxgo.ZlibWriter 复用后的压缩器
func compileFontEntry(entry *FontEntry, doSubset, compress bool, level int, zw *gfxgo.ZlibWriter, zbuf *bytes.Buffer) (compiledFont, *gfxgo.ZlibWriter) {
	if entry.StandardName != "" {
		dict := pdfgo.Dictionary{
			"Type":     pdfgo.Name("Font"),
			"Subtype":  pdfgo.Name("Type1"),
			"BaseFont": pdfgo.Name(entry.StandardName),
		}
		if entry.StandardName != "Symbol" && entry.StandardName != "ZapfDingbats" {
			dict["Encoding"] = pdfgo.Name("WinAnsiEncoding")
		}
		return compiledFont{entry: entry, dict: dict}, zw
	}
	src := entry.Font
	if src == nil || src.SFNT == nil || src.SFNT.UnitsPerEm() == 0 {
		return compiledFont{entry: entry, err: fmt.Errorf("invalid PDF font unitsPerEm")}, zw
	}
	parsed := src.SFNT
	glyphIDs := entry.subset.glyphs()
	var fontProgram []byte
	subsetOK := false
	isBareCFF := false
	allowBareCFF := parsed.IsCFF && basefont.CanUseBareCIDCFFForPDF(parsed)
	if doSubset {
		if allowBareCFF {
			if subsetData, err := basefont.SubsetCFFForPDFParsed(parsed, glyphIDs); err == nil && len(subsetData) > 0 {
				fontProgram = subsetData
				subsetOK = true
				isBareCFF = true
			}
		}
		if !subsetOK {
			if subsetData, err := basefont.SubsetSFNTForPDFParsed(parsed, glyphIDs); err == nil && len(subsetData) > 0 {
				fontProgram = subsetData
				subsetOK = true
			}
		}
	}
	if !subsetOK {
		if allowBareCFF {
			fontProgram = parsed.Tables["CFF "]
			isBareCFF = true
		} else {
			fontProgram = src.Data
			if len(fontProgram) == 0 {
				fontProgram = parsed.Write()
			}
		}
	}
	f := 1000.0 / float64(parsed.UnitsPerEm())
	widths := make([]int, len(glyphIDs))
	for subsetGID, gid := range glyphIDs {
		widths[subsetGID] = int(math.Round(f * float64(parsed.GlyphAdvance(gid))))
	}
	dw := defaultFontWidth(widths)
	customCMap := !subsetOK && !parsed.IsTrueType
	registry, ordering, supplement := "Adobe", "Identity", 0
	var targetCIDs []uint16
	if customCMap {
		targetCIDs = make([]uint16, len(glyphIDs))
		rawCIDs, reg, ord, sup, isCID := basefont.CFFCIDInfo(parsed)
		if isCID && reg != "" && ord != "" {
			registry, ordering, supplement = reg, ord, sup
		}
		for i, gid := range glyphIDs {
			if isCID && int(gid) < len(rawCIDs) {
				targetCIDs[i] = rawCIDs[gid]
			} else {
				targetCIDs[i] = gid
			}
		}
	}
	var wArr pdfgo.Array
	if customCMap {
		wArr = buildCIDWidthsArray(targetCIDs, widths, dw)
	} else {
		wArr = buildFontWidthsArray(widths, dw)
	}
	toUnicodeRaw := buildToUnicodeCMapForEntry(parsed, glyphIDs, entry)
	toUnicodeData := toUnicodeRaw
	var err error
	if compress {
		toUnicodeData, err = compressFontFlate(zw, zbuf, level, toUnicodeRaw)
		if err != nil {
			return compiledFont{entry: entry, err: err}, zw
		}
	}
	fontFileData := fontProgram
	fontFileDict := pdfgo.Dictionary{}
	if compress {
		fontFileData, err = compressFontFlate(zw, zbuf, level, fontProgram)
		if err != nil {
			return compiledFont{entry: entry, err: err}, zw
		}
		fontFileDict["Filter"] = pdfgo.Name("FlateDecode")
	}
	var cidSubtype pdfgo.Name
	var fontFileKey pdfgo.Name
	if parsed.IsTrueType {
		cidSubtype = "CIDFontType2"
		fontFileKey = "FontFile2"
	} else {
		cidSubtype = "CIDFontType0"
		fontFileKey = "FontFile3"
		if isBareCFF {
			fontFileDict["Subtype"] = pdfgo.Name("CIDFontType0C")
		} else {
			fontFileDict["Subtype"] = pdfgo.Name("OpenType")
		}
	}
	name := src.Name
	if psName := basefont.SFNTName(parsed, 6); psName != "" {
		name = psName
	}
	baseFontName := strings.ReplaceAll(name, " ", "")
	if baseFontName == "" {
		baseFontName = "Font"
	}
	baseFont := baseFontName
	subsetTag := ""
	if subsetOK {
		subsetTag = fontSubsetTag(fontProgram, entry.Ref.Number, entry.Vertical)
		baseFont = subsetTag + "+" + baseFontName
	}
	encoding := pdfgo.Name("Identity-H")
	if entry.Vertical {
		encoding = "Identity-V"
	}
	ascent, descent := sfntAscentDescent(parsed, f)
	italicAngle := sfntItalicAngle(parsed)
	capHeight := sfntCapHeight(parsed, f)
	xMin, yMin, xMax, yMax := sfntHeadBBox(parsed, f)
	cidDict := pdfgo.Dictionary{
		"Type":     pdfgo.Name("Font"),
		"Subtype":  cidSubtype,
		"BaseFont": pdfgo.Name(baseFont),
		"DW":       pdfgo.Integer(dw),
		"CIDSystemInfo": pdfgo.Dictionary{
			"Registry":   pdfgo.String(registry),
			"Ordering":   pdfgo.String(ordering),
			"Supplement": pdfgo.Integer(supplement),
		},
		"FontDescriptor": pdfgo.Dictionary{
			"Type":        pdfgo.Name("FontDescriptor"),
			"FontName":    pdfgo.Name(baseFont),
			"Flags":       pdfgo.Integer(4),
			"FontBBox":    pdfgo.Array{pdfgo.Integer(xMin), pdfgo.Integer(yMin), pdfgo.Integer(xMax), pdfgo.Integer(yMax)},
			"ItalicAngle": pdfgo.Real(italicAngle),
			"Ascent":      pdfgo.Integer(ascent),
			"Descent":     pdfgo.Integer(descent),
			"CapHeight":   pdfgo.Integer(capHeight),
			"StemV":       pdfgo.Integer(80),
		},
	}
	if len(wArr) > 0 {
		cidDict["W"] = wArr
	}
	if entry.Vertical {
		dw2, w2 := buildFontVerticalMetrics(parsed, glyphIDs, targetCIDs, widths, f)
		cidDict["DW2"] = dw2
		if len(w2) > 0 {
			cidDict["W2"] = w2
		}
	}
	var cidMapData []byte
	var encodingCMapData []byte
	var encodingCMapDict pdfgo.Dictionary
	if parsed.IsTrueType {
		if subsetOK {
			cidDict["CIDToGIDMap"] = pdfgo.Name("Identity")
		} else {
			rawMap := make([]byte, 2*len(glyphIDs))
			for subsetGID, gid := range glyphIDs {
				rawMap[subsetGID*2] = byte(gid >> 8)
				rawMap[subsetGID*2+1] = byte(gid)
			}
			cidMapData = rawMap
			if compress {
				cidMapData, err = compressFontFlate(zw, zbuf, level, rawMap)
				if err != nil {
					return compiledFont{entry: entry, err: err}, zw
				}
			}
		}
	} else if !subsetOK {
		cmapName := fmt.Sprintf("CMap%d", entry.Ref.Number)
		wMode := 0
		if entry.Vertical {
			wMode = 1
		}
		cmapRaw := buildCIDEncodingCMap(cmapName, registry, ordering, supplement, wMode, targetCIDs)
		encodingCMapData = cmapRaw
		encodingCMapDict = pdfgo.Dictionary{
			"Type":     pdfgo.Name("CMap"),
			"CMapName": pdfgo.Name(cmapName),
			"CIDSystemInfo": pdfgo.Dictionary{
				"Registry":   pdfgo.String(registry),
				"Ordering":   pdfgo.String(ordering),
				"Supplement": pdfgo.Integer(supplement),
			},
			"WMode": pdfgo.Integer(wMode),
		}
		if compress {
			encodingCMapData, err = compressFontFlate(zw, zbuf, level, cmapRaw)
			if err != nil {
				return compiledFont{entry: entry, err: err}, zw
			}
			encodingCMapDict["Filter"] = pdfgo.Name("FlateDecode")
		}
	}
	dict := pdfgo.Dictionary{
		"Type":            pdfgo.Name("Font"),
		"Subtype":         pdfgo.Name("Type0"),
		"BaseFont":        pdfgo.Name(baseFont),
		"Encoding":        encoding,
		"DescendantFonts": pdfgo.Array{cidDict},
	}
	return compiledFont{
		entry:            entry,
		dict:             dict,
		toUnicodeData:    toUnicodeData,
		fontFileData:     fontFileData,
		fontFileDict:     fontFileDict,
		fontFileKey:      fontFileKey,
		cidMapData:       cidMapData,
		encodingCMapData: encodingCMapData,
		encodingCMapDict: encodingCMapDict,
		subsetTag:        subsetTag,
		baseFontName:     baseFontName,
	}, zw
}

// sfntAscentDescent 从hhea表读取上升高度与下降高度并按math.Round缩放至千分单位
// 入参: parsed 已解析SFNT, f 缩放因子
// 返回: int 上升高度, int 下降高度(<=0)
func sfntAscentDescent(parsed *basefont.SFNT, f float64) (int, int) {
	hhea := parsed.Tables["hhea"]
	if len(hhea) < 10 {
		return 0, 0
	}
	ascent := int(math.Round(f * float64(int16(binary.BigEndian.Uint16(hhea[4:6])))))
	descent := int(math.Round(f * float64(int16(binary.BigEndian.Uint16(hhea[6:8])))))
	if descent > 0 {
		descent = -descent
	}
	return ascent, descent
}

// sfntItalicAngle 从post表解析斜体倾斜角
// 入参: parsed 已解析SFNT
// 返回: float64 倾斜角度
func sfntItalicAngle(parsed *basefont.SFNT) float64 {
	post := parsed.Tables["post"]
	if len(post) < 8 {
		return 0
	}
	fixed := int32(binary.BigEndian.Uint32(post[4:8]))
	angle := float64(fixed) / 65536.0
	if !finite(angle) {
		return 0
	}
	return angle
}

// sfntCapHeight 从OS/2表读取大写字母高度并按math.Round缩放至千分单位
// 入参: parsed 已解析SFNT, f 缩放因子
// 返回: int 大写高度
func sfntCapHeight(parsed *basefont.SFNT, f float64) int {
	os2 := parsed.Tables["OS/2"]
	if len(os2) < 90 || binary.BigEndian.Uint16(os2[0:2]) < 2 {
		return 0
	}
	return int(math.Round(f * float64(int16(binary.BigEndian.Uint16(os2[88:90])))))
}

// sfntHeadBBox 从head表读取字形包围盒并按math.Round缩放至千分单位
// 入参: parsed 已解析SFNT, f 缩放因子
// 返回: int xMin, int yMin, int xMax, int yMax
func sfntHeadBBox(parsed *basefont.SFNT, f float64) (int, int, int, int) {
	head := parsed.Tables["head"]
	if len(head) < 44 {
		return 0, 0, 0, 0
	}
	return int(math.Round(f * float64(int16(binary.BigEndian.Uint16(head[36:38]))))),
		int(math.Round(f * float64(int16(binary.BigEndian.Uint16(head[38:40]))))),
		int(math.Round(f * float64(int16(binary.BigEndian.Uint16(head[40:42]))))),
		int(math.Round(f * float64(int16(binary.BigEndian.Uint16(head[42:44])))))
}

// defaultFontWidth 从有效字形widths[1:]中选取众数宽度作为CIDFont的DW缺省宽度
// 入参: widths 按子集CID排列的字宽切片，索引0为.notdef
// 返回: int 缺省字宽
func defaultFontWidth(widths []int) int {
	if len(widths) == 0 {
		return 1000
	}
	if len(widths) == 1 {
		return widths[0]
	}
	freq := make(map[int]int, min(len(widths)-1, 64))
	bestW := widths[1]
	bestCount := 0
	for _, w := range widths[1:] {
		c := freq[w] + 1
		freq[w] = c
		if c > bestCount || (c == bestCount && w < bestW) {
			bestCount = c
			bestW = w
		}
	}
	return bestW
}

// buildFontWidthsArray 省略全部等于DW的宽度并按[c1 c2 w]与[c1 [w1 w2 ...]]紧凑压缩构造CIDFont的W宽度数组
// 入参: widths 按子集CID排列的字宽切片, dw 缺省宽度
// 返回: pdfgo.Array PDF宽度数组
func buildFontWidthsArray(widths []int, dw int) pdfgo.Array {
	var w pdfgo.Array
	n := len(widths)
	for i := 0; i < n; {
		if widths[i] == dw {
			i++
			continue
		}
		j := i + 1
		for j < n && widths[j] == widths[i] {
			j++
		}
		if j-i >= 3 {
			w = append(w, pdfgo.Integer(i), pdfgo.Integer(j-1), pdfgo.Integer(widths[i]))
			i = j
			continue
		}
		end := i + 1
		for end < n && widths[end] != dw {
			if end+2 < n && widths[end+1] == widths[end] && widths[end+2] == widths[end] {
				break
			}
			end++
		}
		arr := make(pdfgo.Array, 0, end-i)
		for _, v := range widths[i:end] {
			arr = append(arr, pdfgo.Integer(v))
		}
		w = append(w, pdfgo.Integer(i), arr)
		i = end
	}
	return w
}

// appendHex4 以零分配方式将16位整数按四位大写十六进制包裹尖括号写入缓冲
// 入参: dst 目标字节缓冲, v 16位数值
// 返回: []byte 追加后的字节缓冲
func appendHex4(dst []byte, v uint16) []byte {
	const digits = "0123456789ABCDEF"
	return append(dst, '<', digits[(v>>12)&0xF], digits[(v>>8)&0xF], digits[(v>>4)&0xF], digits[v&0xF], '>')
}

// appendHex8 以零分配方式将32位整数按八位大写十六进制包裹尖括号写入缓冲
// 入参: dst 目标字节缓冲, v 32位数值
// 返回: []byte 追加后的字节缓冲
func appendHex8(dst []byte, v uint32) []byte {
	const digits = "0123456789ABCDEF"
	return append(dst, '<', digits[(v>>28)&0xF], digits[(v>>24)&0xF], digits[(v>>20)&0xF], digits[(v>>16)&0xF], digits[(v>>12)&0xF], digits[(v>>8)&0xF], digits[(v>>4)&0xF], digits[v&0xF], '>')
}

// buildLocalGlyphUnicodeMap 单遍扫描SFNT cmap表为目标字形集合构建本地最小Unicode反查表
// 入参: parsed 已解析标准SFNT字体, need 待反查字形集合
// 返回: map[uint16]rune 本地反查表, bool 是否完整覆盖全部有效Unicode子表
func buildLocalGlyphUnicodeMap(parsed *basefont.SFNT, need map[uint16]struct{}) (map[uint16]rune, bool) {
	if parsed == nil || len(need) == 0 || !parsed.HasUnicodeCmap() {
		return nil, false
	}
	data := parsed.Tables["cmap"]
	if len(data) < 4 {
		return nil, false
	}
	numTables := int(binary.BigEndian.Uint16(data[2:4]))
	if numTables <= 0 || numTables > (len(data)-4)/8 {
		return nil, false
	}
	result := make(map[uint16]rune, len(need))
	accept := func(gid uint16, char rune) {
		if gid == 0 || !utf8.ValidRune(char) {
			return
		}
		if _, wanted := need[gid]; !wanted {
			return
		}
		if prev, exists := result[gid]; exists && char >= prev {
			return
		}
		if parsed.GlyphIndex(char) == gid {
			result[gid] = char
		}
	}
	complete := true
	for i := range numTables {
		rec := data[4+i*8:]
		platform := binary.BigEndian.Uint16(rec[0:2])
		encoding := binary.BigEndian.Uint16(rec[2:4])
		offset := uint64(binary.BigEndian.Uint32(rec[4:8]))
		if !(platform == 0 || platform == 3 && (encoding == 1 || encoding == 10)) {
			continue
		}
		if offset+4 > uint64(len(data)) {
			continue
		}
		sub := data[int(offset):]
		switch binary.BigEndian.Uint16(sub[0:2]) {
		case 4:
			if len(sub) < 14 {
				continue
			}
			segCount := int(binary.BigEndian.Uint16(sub[6:8])) / 2
			endOff := 14
			startOff := endOff + segCount*2 + 2
			deltaOff := startOff + segCount*2
			rangeOff := deltaOff + segCount*2
			if rangeOff+segCount*2 > len(sub) {
				continue
			}
			for s := range segCount {
				endCode := uint32(binary.BigEndian.Uint16(sub[endOff+s*2:]))
				startCode := uint32(binary.BigEndian.Uint16(sub[startOff+s*2:]))
				if startCode == 0xFFFF && endCode == 0xFFFF {
					break
				}
				if endCode < startCode {
					continue
				}
				delta := binary.BigEndian.Uint16(sub[deltaOff+s*2:])
				rangeOffsetPos := rangeOff + s*2
				rangeOffset := binary.BigEndian.Uint16(sub[rangeOffsetPos:])
				if rangeOffset == 0 {
					span := int(endCode - startCode + 1)
					if len(need) < span {
						for gid := range need {
							code := uint16(gid - delta)
							if uint32(code) >= startCode && uint32(code) <= endCode {
								accept(gid, rune(code))
							}
						}
					} else {
						for code := startCode; code <= endCode; code++ {
							accept(uint16(uint16(code)+delta), rune(code))
						}
					}
					continue
				}
				for code := startCode; code <= endCode; code++ {
					gidPos := rangeOffsetPos + int(rangeOffset) + int(code-startCode)*2
					if gidPos+2 > len(sub) {
						continue
					}
					raw := binary.BigEndian.Uint16(sub[gidPos:])
					if raw != 0 {
						accept(uint16(raw+delta), rune(code))
					}
				}
			}
		case 12:
			if len(sub) < 16 {
				continue
			}
			nGroups := int(binary.BigEndian.Uint32(sub[12:16]))
			if 16+uint64(nGroups)*12 > uint64(len(sub)) {
				continue
			}
			for g := range nGroups {
				off := 16 + g*12
				first := binary.BigEndian.Uint32(sub[off:])
				last := binary.BigEndian.Uint32(sub[off+4:])
				startGlyph := binary.BigEndian.Uint32(sub[off+8:])
				if first > last || first > utf8.MaxRune || startGlyph > 65535 {
					continue
				}
				span := uint64(last) - uint64(first) + 1
				if uint64(len(need)) < span {
					for gid := range need {
						gid32 := uint32(gid)
						if gid32 >= startGlyph {
							d := uint64(gid32 - startGlyph)
							if d < span {
								code := uint64(first) + d
								if code <= utf8.MaxRune {
									accept(gid, rune(code))
								}
							}
						}
					}
				} else {
					for d := uint64(0); d < span; d++ {
						gid32 := startGlyph + uint32(d)
						if gid32 > 65535 {
							break
						}
						code := uint64(first) + d
						if code > utf8.MaxRune {
							break
						}
						accept(uint16(gid32), rune(code))
					}
				}
			}
		case 14:
		default:
			complete = false
		}
	}
	return result, complete
}

// buildToUnicodeCMapForEntry 优先使用渲染阶段传入的(gid->rune)映射并按需单遍反查构建ToUnicode CMap
// 入参: parsed 已解析标准SFNT字体, glyphIDs 子集字形列表, entry 可选字体登记项
// 返回: []byte ToUnicode CMap流
func buildToUnicodeCMapForEntry(parsed *basefont.SFNT, glyphIDs []uint16, entry *FontEntry) []byte {
	type bfRangeItem struct {
		start, end uint16
		unicode    uint32
	}
	type bfCharItem struct {
		cid     uint16
		unicode uint32
	}
	var ranges []bfRangeItem
	var chars []bfCharItem
	startGID := uint32(0)
	startUni := uint32('\uFFFD')
	length := uint32(1)
	flush := func() {
		if length > 1 {
			ranges = append(ranges, bfRangeItem{start: uint16(startGID), end: uint16(startGID + length - 1), unicode: startUni})
		} else {
			chars = append(chars, bfCharItem{cid: uint16(startGID), unicode: startUni})
		}
	}
	if len(glyphIDs) > 1 {
		var missing map[uint16]struct{}
		missingCount := 0
		for _, gid := range glyphIDs[1:] {
			if entry != nil {
				if _, ok := entry.RecordedUnicode(gid); ok {
					continue
				}
			}
			missingCount++
			if missingCount == 3 {
				missing = make(map[uint16]struct{}, len(glyphIDs))
				for _, prevGID := range glyphIDs[1:] {
					if entry != nil {
						if _, ok := entry.RecordedUnicode(prevGID); ok {
							continue
						}
					}
					missing[prevGID] = struct{}{}
				}
				break
			}
		}
		var localRev map[uint16]rune
		useLocalRev := false
		if len(missing) >= 3 {
			localRev, useLocalRev = buildLocalGlyphUnicodeMap(parsed, missing)
		}
		for subsetIdx, gid := range glyphIDs[1:] {
			if subsetIdx+1 > 0xFFFF {
				break
			}
			var r rune
			ok := false
			if entry != nil {
				r, ok = entry.RecordedUnicode(gid)
			}
			if !ok {
				if useLocalRev {
					r, ok = localRev[gid]
				} else {
					r, ok = parsed.LookupGlyphUnicode(gid)
				}
			}
			if !ok {
				continue
			}
			uni := uint32(r)
			if uni >= 0x10000 && uni <= 0x10FFFF {
				uni -= 0x10000
				uni = (0xD800+(uni>>10)&0x3FF)<<16 + 0xDC00 + uni&0x3FF
			}
			cid := uint32(subsetIdx + 1)
			if cid == startGID+length && (startGID>>8) == (cid>>8) && uni == startUni+length && (startUni>>8) == (uni>>8) {
				length++
			} else {
				flush()
				startGID = cid
				startUni = uni
				length = 1
			}
		}
	}
	flush()
	const header = "/CIDInit /ProcSet findresource begin\n12 dict begin\nbegincmap\n/CIDSystemInfo <</Registry(Adobe)/Ordering(UCS)/Supplement 0>> def\n/CMapName /Adobe-Identity-UCS def\n/CMapType 2 def\n1 begincodespacerange\n<0000> <FFFF> endcodespacerange"
	const trailer = "\nendcmap\nCMapName currentdict /CMap defineresource pop\nend\nend"
	buf := make([]byte, 0, len(header)+len(trailer)+len(ranges)*28+len(chars)*20+64)
	buf = append(buf, header...)
	for i := 0; i < len(ranges); i += cmapChunkLimit {
		chunk := ranges[i:min(i+cmapChunkLimit, len(ranges))]
		buf = append(buf, '\n')
		buf = strconv.AppendInt(buf, int64(len(chunk)), 10)
		buf = append(buf, " beginbfrange"...)
		for _, item := range chunk {
			buf = append(buf, '\n')
			buf = appendHex4(buf, item.start)
			buf = append(buf, ' ')
			buf = appendHex4(buf, item.end)
			buf = append(buf, ' ')
			if item.unicode > 0xFFFF {
				buf = appendHex8(buf, item.unicode)
			} else {
				buf = appendHex4(buf, uint16(item.unicode))
			}
		}
		buf = append(buf, "\nendbfrange"...)
	}
	for i := 0; i < len(chars); i += cmapChunkLimit {
		chunk := chars[i:min(i+cmapChunkLimit, len(chars))]
		buf = append(buf, '\n')
		buf = strconv.AppendInt(buf, int64(len(chunk)), 10)
		buf = append(buf, " beginbfchar"...)
		for _, item := range chunk {
			buf = append(buf, '\n')
			buf = appendHex4(buf, item.cid)
			buf = append(buf, ' ')
			if item.unicode > 0xFFFF {
				buf = appendHex8(buf, item.unicode)
			} else {
				buf = appendHex4(buf, uint16(item.unicode))
			}
		}
		buf = append(buf, "\nendbfchar"...)
	}
	buf = append(buf, trailer...)
	return buf
}

// buildCIDWidthsArray 按稀疏目标CID排序并压缩构造CIDFont的W宽度数组
// 入参: targetCIDs 按子集索引排列的目标CID切片, widths 对应字宽切片, dw 缺省宽度
// 返回: pdfgo.Array PDF宽度数组
func buildCIDWidthsArray(targetCIDs []uint16, widths []int, dw int) pdfgo.Array {
	type item struct {
		cid   uint16
		width int
	}
	list := make([]item, 0, len(targetCIDs))
	for i, cid := range targetCIDs {
		if i < len(widths) && widths[i] != dw {
			list = append(list, item{cid: cid, width: widths[i]})
		}
	}
	if len(list) == 0 {
		return nil
	}
	slices.SortFunc(list, func(a, b item) int { return cmp.Compare(a.cid, b.cid) })
	var dedup []item
	for _, it := range list {
		if len(dedup) == 0 || dedup[len(dedup)-1].cid != it.cid {
			dedup = append(dedup, it)
		}
	}
	var w pdfgo.Array
	for i := 0; i < len(dedup); {
		j := i + 1
		for j < len(dedup) && dedup[j].cid == dedup[j-1].cid+1 && dedup[j].width == dedup[i].width {
			j++
		}
		if j-i >= 4 {
			w = append(w, pdfgo.Integer(dedup[i].cid), pdfgo.Integer(dedup[j-1].cid), pdfgo.Integer(dedup[i].width))
			i = j
			continue
		}
		end := i + 1
		for end < len(dedup) && dedup[end].cid == dedup[end-1].cid+1 {
			if end+3 < len(dedup) && dedup[end+1].cid == dedup[end].cid+1 && dedup[end+2].cid == dedup[end].cid+2 && dedup[end+3].cid == dedup[end].cid+3 && dedup[end+1].width == dedup[end].width && dedup[end+2].width == dedup[end].width && dedup[end+3].width == dedup[end].width {
				break
			}
			end++
		}
		arr := make(pdfgo.Array, 0, end-i)
		for _, it := range dedup[i:end] {
			arr = append(arr, pdfgo.Integer(it.width))
		}
		w = append(w, pdfgo.Integer(dedup[i].cid), arr)
		i = end
	}
	return w
}

// buildFontVerticalMetrics 构造竖排CIDFont的DW2默认垂直度量与W2差异度量数组
// 入参: parsed 已解析SFNT字体, glyphIDs 源字形编号列表, targetCIDs 目标CID映射(可为空), widths 水平字宽, f 缩放因子
// 返回: pdfgo.Array DW2数组, pdfgo.Array W2数组
func buildFontVerticalMetrics(parsed *basefont.SFNT, glyphIDs, targetCIDs []uint16, widths []int, f float64) (pdfgo.Array, pdfgo.Array) {
	if !finite(f) || f <= 0 {
		f = 1
	}
	defaultOriginY, vorgOverrides, hasVORG := parseVORGTable(parsed.Tables["VORG"])
	defaultVY, _ := sfntAscentDescent(parsed, f)
	if hasVORG {
		defaultVY = int(math.Round(f * float64(defaultOriginY)))
	} else if defaultVY == 0 {
		defaultVY = 880
	}
	type vMetric struct {
		cid uint16
		w1y int
		vx  int
		vy  int
	}
	metrics := make([]vMetric, len(glyphIDs))
	freq := make(map[int]int, len(glyphIDs))
	defaultW1Y := -1000
	bestCount := 0
	for i, gid := range glyphIDs {
		cid := uint16(i)
		if len(targetCIDs) == len(glyphIDs) {
			cid = targetCIDs[i]
		}
		w1y := -int(math.Round(f * float64(parsed.GlyphVerticalAdvance(gid))))
		vx := widths[i] / 2
		vy := defaultVY
		if hasVORG {
			if override, ok := vorgOverrides[gid]; ok {
				vy = int(math.Round(f * float64(override)))
			}
		}
		metrics[i] = vMetric{cid: cid, w1y: w1y, vx: vx, vy: vy}
		freq[w1y]++
		if freq[w1y] > bestCount || (freq[w1y] == bestCount && w1y < defaultW1Y) {
			bestCount = freq[w1y]
			defaultW1Y = w1y
		}
	}
	dw2 := pdfgo.Array{pdfgo.Integer(defaultVY), pdfgo.Integer(defaultW1Y)}
	var nonDefault []vMetric
	for _, m := range metrics {
		if m.w1y != defaultW1Y || m.vy != defaultVY {
			nonDefault = append(nonDefault, m)
		}
	}
	if len(nonDefault) == 0 {
		return dw2, nil
	}
	slices.SortFunc(nonDefault, func(a, b vMetric) int { return cmp.Compare(a.cid, b.cid) })
	var dedup []vMetric
	for _, m := range nonDefault {
		if len(dedup) == 0 || dedup[len(dedup)-1].cid != m.cid {
			dedup = append(dedup, m)
		}
	}
	var w2 pdfgo.Array
	for i := 0; i < len(dedup); {
		j := i + 1
		for j < len(dedup) && dedup[j].cid == dedup[j-1].cid+1 && dedup[j].w1y == dedup[i].w1y && dedup[j].vx == dedup[i].vx && dedup[j].vy == dedup[i].vy {
			j++
		}
		if j-i >= 2 {
			w2 = append(w2, pdfgo.Integer(dedup[i].cid), pdfgo.Integer(dedup[j-1].cid), pdfgo.Integer(dedup[i].w1y), pdfgo.Integer(dedup[i].vx), pdfgo.Integer(dedup[i].vy))
			i = j
			continue
		}
		end := i + 1
		for end < len(dedup) && dedup[end].cid == dedup[end-1].cid+1 {
			if end+1 < len(dedup) && dedup[end+1].cid == dedup[end].cid+1 && dedup[end+1].w1y == dedup[end].w1y && dedup[end+1].vx == dedup[end].vx && dedup[end+1].vy == dedup[end].vy {
				break
			}
			end++
		}
		arr := make(pdfgo.Array, 0, (end-i)*3)
		for _, m := range dedup[i:end] {
			arr = append(arr, pdfgo.Integer(m.w1y), pdfgo.Integer(m.vx), pdfgo.Integer(m.vy))
		}
		w2 = append(w2, pdfgo.Integer(dedup[i].cid), arr)
		i = end
	}
	return dw2, w2
}

// parseVORGTable 解析OpenType VORG表的默认垂直原点与逐字形覆写表
// 入参: data VORG原始字节
// 返回: int16 默认垂直原点Y, map[uint16]int16 逐字形垂直原点映射, bool 表是否合法
func parseVORGTable(data []byte) (int16, map[uint16]int16, bool) {
	if len(data) < 8 || binary.BigEndian.Uint32(data[:4]) != 0x00010000 {
		return 0, nil, false
	}
	defaultY := int16(binary.BigEndian.Uint16(data[4:6]))
	count := int(binary.BigEndian.Uint16(data[6:8]))
	if 8+count*4 > len(data) {
		return 0, nil, false
	}
	var overrides map[uint16]int16
	if count > 0 {
		overrides = make(map[uint16]int16, count)
		for i := range count {
			pos := 8 + i*4
			gid := binary.BigEndian.Uint16(data[pos : pos+2])
			y := int16(binary.BigEndian.Uint16(data[pos+2 : pos+4]))
			overrides[gid] = y
		}
	}
	return defaultY, overrides, true
}

// buildCIDEncodingCMap 生成将两字节子集代码映射到源CFF真实CID或GID的自定义PDF CMap流
// 入参: cmapName CMap名称, registry 注册机构, ordering 排序名, supplement 补充版本, wMode 书写模式, targetCIDs 目标CID映射表
// 返回: []byte 标准PostScript CMap流字节
func buildCIDEncodingCMap(cmapName, registry, ordering string, supplement, wMode int, targetCIDs []uint16) []byte {
	type cidRangeItem struct {
		start, end uint16
		cid        uint16
	}
	type cidCharItem struct {
		code uint16
		cid  uint16
	}
	var ranges []cidRangeItem
	var chars []cidCharItem
	if len(targetCIDs) > 0 {
		startCode := uint32(0)
		startCID := uint32(targetCIDs[0])
		length := uint32(1)
		flush := func() {
			if length > 1 {
				ranges = append(ranges, cidRangeItem{start: uint16(startCode), end: uint16(startCode + length - 1), cid: uint16(startCID)})
			} else {
				chars = append(chars, cidCharItem{code: uint16(startCode), cid: uint16(startCID)})
			}
		}
		for idx := 1; idx < len(targetCIDs) && idx <= 0xFFFF; idx++ {
			code := uint32(idx)
			cid := uint32(targetCIDs[idx])
			if code == startCode+length && cid == startCID+length && (startCode>>8) == (code>>8) {
				length++
			} else {
				flush()
				startCode = code
				startCID = cid
				length = 1
			}
		}
		flush()
	}
	buf := make([]byte, 0, 256+len(ranges)*24+len(chars)*16)
	buf = append(buf, "/CIDInit /ProcSet findresource begin\n12 dict begin\nbegincmap\n/CIDSystemInfo <</Registry"...)
	buf = pdfgo.AppendString(buf, []byte(registry))
	buf = append(buf, "/Ordering"...)
	buf = pdfgo.AppendString(buf, []byte(ordering))
	buf = append(buf, "/Supplement "...)
	buf = strconv.AppendInt(buf, int64(supplement), 10)
	buf = append(buf, ">> def\n/CMapName "...)
	buf = pdfgo.AppendName(buf, cmapName)
	buf = append(buf, " def\n/CMapType 1 def\n/WMode "...)
	buf = strconv.AppendInt(buf, int64(wMode), 10)
	buf = append(buf, " def\n1 begincodespacerange\n<0000> <FFFF>\nendcodespacerange"...)
	for i := 0; i < len(ranges); i += cmapChunkLimit {
		chunk := ranges[i:min(i+cmapChunkLimit, len(ranges))]
		buf = append(buf, '\n')
		buf = strconv.AppendInt(buf, int64(len(chunk)), 10)
		buf = append(buf, " begincidrange"...)
		for _, item := range chunk {
			buf = append(buf, '\n')
			buf = appendHex4(buf, item.start)
			buf = append(buf, ' ')
			buf = appendHex4(buf, item.end)
			buf = append(buf, ' ')
			buf = strconv.AppendUint(buf, uint64(item.cid), 10)
		}
		buf = append(buf, "\nendcidrange"...)
	}
	for i := 0; i < len(chars); i += cmapChunkLimit {
		chunk := chars[i:min(i+cmapChunkLimit, len(chars))]
		buf = append(buf, '\n')
		buf = strconv.AppendInt(buf, int64(len(chunk)), 10)
		buf = append(buf, " begincidchar"...)
		for _, item := range chunk {
			buf = append(buf, '\n')
			buf = appendHex4(buf, item.code)
			buf = append(buf, ' ')
			buf = strconv.AppendUint(buf, uint64(item.cid), 10)
		}
		buf = append(buf, "\nendcidchar"...)
	}
	buf = append(buf, "\nendcmap\nCMapName currentdict /CMap defineresource pop\nend\nend"...)
	return buf
}

// fontSubsetTag 按字体程序、对象编号与书写方向生成高熵确定性六位大写子集前缀
// 入参: program 字体程序字节, refNum 对象编号, vertical 是否竖排
// 返回: string 六位子集前缀
func fontSubsetTag(program []byte, refNum int64, vertical bool) string {
	h1, h2 := fastDetHash128(program)
	meta := uint64(refNum) * 0x9e3779b185ebca87
	if vertical {
		meta ^= 0xc2b2ae3d27d4eb4f
	}
	val := fastDetMix64(h1 ^ bits.RotateLeft64(h2, 19) ^ meta)
	var tag [6]byte
	for i := range 6 {
		tag[i] = 'A' + byte(val%26)
		val /= 26
	}
	return string(tag[:])
}

// nextSubsetTag 将六位大写字母子集前缀按26进制递增以消除文档内极小概率碰撞
// 入参: tag 当前六位前缀
// 返回: string 递增后的六位前缀
func nextSubsetTag(tag string) string {
	var out [6]byte
	copy(out[:], tag)
	for i := 5; i >= 0; i-- {
		if out[i] < 'Z' {
			out[i]++
			break
		}
		out[i] = 'A'
	}
	return string(out[:])
}

// standardPDFFontName 仅在无嵌入字体数据时精确匹配PDF 14种内置Type1标准字体名称
// 入参: src 字体来源
// 返回: string 标准字体名，不匹配时为空
func standardPDFFontName(src *FontSource) string {
	if src == nil || src.SFNT != nil || len(src.Data) > 0 {
		return ""
	}
	name := strings.TrimSpace(src.Name)
	switch name {
	case "Courier", "Courier-Bold", "Courier-Oblique", "Courier-BoldOblique",
		"Helvetica", "Helvetica-Bold", "Helvetica-Oblique", "Helvetica-BoldOblique",
		"Times-Roman", "Times-Bold", "Times-Italic", "Times-BoldItalic",
		"Symbol", "ZapfDingbats":
		return name
	}
	switch strings.ToLower(name) {
	case "courier":
		switch {
		case src.Bold && src.Italic:
			return "Courier-BoldOblique"
		case src.Bold:
			return "Courier-Bold"
		case src.Italic:
			return "Courier-Oblique"
		default:
			return "Courier"
		}
	case "zapfdingbats":
		if !src.Bold && !src.Italic {
			return "ZapfDingbats"
		}
	case "helvetica":
		switch {
		case src.Bold && src.Italic:
			return "Helvetica-BoldOblique"
		case src.Bold:
			return "Helvetica-Bold"
		case src.Italic:
			return "Helvetica-Oblique"
		default:
			return "Helvetica"
		}
	case "symbol":
		if !src.Bold && !src.Italic {
			return "Symbol"
		}
	case "times", "times-roman":
		switch {
		case src.Bold && src.Italic:
			return "Times-BoldItalic"
		case src.Bold:
			return "Times-Bold"
		case src.Italic:
			return "Times-Italic"
		default:
			return "Times-Roman"
		}
	}
	return ""
}

// get 登记源GID并返回连续子集CID编号
// 入参: gid 源字体字形编号
// 返回: uint16 子集编号
func (s *glyphSubsetter) get(gid uint16) uint16 {
	if mapped, ok := s.index[gid]; ok {
		return mapped
	}
	next := uint16(len(s.list))
	s.index[gid] = next
	s.list = append(s.list, gid)
	return next
}

// glyphs 返回按子集CID顺序排列的源GID切片副本
// 返回: []uint16 源GID列表
func (s *glyphSubsetter) glyphs() []uint16 {
	return slices.Clone(s.list)
}

// MapGlyph 通过覆盖全65536字形的两级无锁原子表登记源字形编号并返回子集连续CID编号
// 入参: gid 源字体字形编号
// 返回: uint16 子集字形编号
func (e *FontEntry) MapGlyph(gid uint16) uint16 {
	bi, si := gid>>8, gid&0xFF
	if block := e.cidBlocks[bi].Load(); block != nil {
		if v := block[si].Load(); v != 0 {
			return uint16(v - 1)
		}
	}
	e.mu.Lock()
	cid := e.subset.get(gid)
	block := e.cidBlocks[bi].Load()
	if block == nil {
		block = new(glyphCIDBlock)
		e.cidBlocks[bi].Store(block)
	}
	block[si].Store(uint32(cid) + 1)
	e.mu.Unlock()
	return cid
}

// BindUnicode 无锁记录源字形编号对应的原始Unicode码点，先到者生效并返回最终绑定的码点
// 入参: gid 源字体字形编号, r 待绑定Unicode码点
// 返回: rune 生效的Unicode码点
func (e *FontEntry) BindUnicode(gid uint16, r rune) rune {
	if e == nil || r < 0 || r > 0x10FFFF {
		return -1
	}
	bi, si := gid>>8, gid&0xFF
	block := e.unicodeBlocks[bi].Load()
	if block != nil {
		if v := block[si].Load(); v != 0 {
			return rune(v - 1)
		}
	} else {
		created := new(glyphUnicodeBlock)
		if e.unicodeBlocks[bi].CompareAndSwap(nil, created) {
			block = created
		} else {
			block = e.unicodeBlocks[bi].Load()
		}
	}
	encoded := uint32(r) + 1
	if block[si].CompareAndSwap(0, encoded) {
		return r
	}
	return rune(block[si].Load() - 1)
}

// RecordedUnicode 无锁读取已记录的源字形编号对应Unicode码点
// 入参: gid 源字体字形编号
// 返回: rune 对应Unicode码点, bool 是否已记录
func (e *FontEntry) RecordedUnicode(gid uint16) (rune, bool) {
	if e == nil {
		return 0, false
	}
	block := e.unicodeBlocks[gid>>8].Load()
	if block == nil {
		return 0, false
	}
	v := block[gid&0xFF].Load()
	if v == 0 {
		return 0, false
	}
	return rune(v - 1), true
}

// Register 线程安全地获取或注册字体对应的PDF资源名、间接引用与字形映射项
// 入参: font 字体来源, vertical 是否竖排
// 返回: pdfgo.Name 资源名, pdfgo.Reference 对象引用, *FontEntry 字体登记项
func (r *FontRegistry) Register(font *FontSource, vertical bool) (pdfgo.Name, pdfgo.Reference, *FontEntry) {
	std := standardPDFFontName(font)
	key := fontRegistryKey{stdName: std, vertical: vertical && std == ""}
	if font != nil && std == "" {
		key.digest = font.Digest
	}
	r.mu.RLock()
	if entry, ok := r.entries[key]; ok {
		r.mu.RUnlock()
		return entry.Name, entry.Ref, entry
	}
	r.mu.RUnlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry, ok := r.entries[key]; ok {
		return entry.Name, entry.Ref, entry
	}
	ref := r.allocRef()
	name := pdfgo.Name("F" + strconv.Itoa(len(r.order)))
	entry := &FontEntry{
		Ref:          ref,
		Name:         name,
		Font:         font,
		Vertical:     key.vertical,
		StandardName: std,
	}
	if std == "" {
		entry.subset = newGlyphSubsetter()
	}
	r.entries[key] = entry
	r.order = append(r.order, entry)
	return name, ref, entry
}

// WriteAll 多核并发完成全部字体的子集化、ToUnicode构建与Flate压缩，并按序流式写出
// 入参: ctx 取消上下文, writer 流式PDF写出器, workers 并发工作协程数
// 返回: error 子集化或写出错误
func (r *FontRegistry) WriteAll(ctx context.Context, writer *pdfgo.StreamWriter, workers int) error {
	r.mu.Lock()
	list := slices.Clone(r.order)
	r.mu.Unlock()
	if len(list) == 0 {
		return ctx.Err()
	}
	slices.SortFunc(list, func(a, b *FontEntry) int { return cmp.Compare(a.Ref.Number, b.Ref.Number) })
	results := make([]compiledFont, len(list))
	if workers < 1 {
		workers = 1
	}
	if workers > len(list) {
		workers = len(list)
	}
	if workers == 1 {
		var zw *gfxgo.ZlibWriter
		var zbuf bytes.Buffer
		if r.compress {
			zw = gfxgo.AcquireZlibWriter(&zbuf, fontCompressLevel(r.level))
			defer gfxgo.ReleaseZlibWriter(zw)
		}
		for i, entry := range list {
			if err := ctx.Err(); err != nil {
				return err
			}
			results[i], zw = compileFontEntry(entry, r.subset, r.compress, r.level, zw, &zbuf)
			if results[i].err != nil {
				return results[i].err
			}
		}
	} else {
		jobs := make(chan int, len(list))
		for i := range list {
			jobs <- i
		}
		close(jobs)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var zw *gfxgo.ZlibWriter
				var zbuf bytes.Buffer
				if r.compress {
					zw = gfxgo.AcquireZlibWriter(&zbuf, fontCompressLevel(r.level))
					defer gfxgo.ReleaseZlibWriter(zw)
				}
				for i := range jobs {
					if ctx.Err() != nil {
						return
					}
					results[i], zw = compileFontEntry(list[i], r.subset, r.compress, r.level, zw, &zbuf)
				}
			}()
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	usedTags := make(map[string]bool, len(results))
	for i := range results {
		res := &results[i]
		if res.err != nil {
			return res.err
		}
		if res.entry.StandardName != "" {
			if err := writer.WriteObject(res.entry.Ref, res.dict); err != nil {
				return err
			}
			continue
		}
		toUnicodeRef := writer.AllocRef()
		toUnicodeDict := pdfgo.Dictionary{}
		if r.compress {
			toUnicodeDict["Filter"] = pdfgo.Name("FlateDecode")
		}
		if err := writer.WritePreencodedStream(toUnicodeRef, toUnicodeDict, res.toUnicodeData); err != nil {
			return err
		}
		res.toUnicodeData = nil
		fontFileRef := writer.AllocRef()
		if err := writer.WritePreencodedStream(fontFileRef, res.fontFileDict, res.fontFileData); err != nil {
			return err
		}
		res.fontFileData = nil
		res.dict["ToUnicode"] = toUnicodeRef
		descendants := res.dict["DescendantFonts"].(pdfgo.Array)
		cidFont := descendants[0].(pdfgo.Dictionary)
		descriptor := cidFont["FontDescriptor"].(pdfgo.Dictionary)
		descriptor[res.fontFileKey] = fontFileRef
		if res.subsetTag != "" {
			tag := res.subsetTag
			for usedTags[tag] {
				tag = nextSubsetTag(tag)
			}
			usedTags[tag] = true
			if tag != res.subsetTag {
				fullName := pdfgo.Name(tag + "+" + res.baseFontName)
				res.dict["BaseFont"] = fullName
				cidFont["BaseFont"] = fullName
				descriptor["FontName"] = fullName
			}
		}
		if res.encodingCMapData != nil {
			encRef := writer.AllocRef()
			if err := writer.WritePreencodedStream(encRef, res.encodingCMapDict, res.encodingCMapData); err != nil {
				return err
			}
			res.encodingCMapData = nil
			res.encodingCMapDict = nil
			res.dict["Encoding"] = encRef
		}
		if res.cidMapData != nil {
			cidMapRef := writer.AllocRef()
			cidMapDict := pdfgo.Dictionary{}
			if r.compress {
				cidMapDict["Filter"] = pdfgo.Name("FlateDecode")
			}
			if err := writer.WritePreencodedStream(cidMapRef, cidMapDict, res.cidMapData); err != nil {
				return err
			}
			res.cidMapData = nil
			cidFont["CIDToGIDMap"] = cidMapRef
		}
		if err := writer.WriteObject(res.entry.Ref, res.dict); err != nil {
			return err
		}
	}
	return ctx.Err()
}
