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

package font

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/go-text/typesetting/font/opentype/tables"
	"golang.org/x/text/encoding/charmap"
)

// 磁盘懒读取小页块移位、块大小与环形槽数量常量
const (
	diskLazyPageShift = 14
	diskLazyPageSize  = 1 << diskLazyPageShift
	diskLazyPageSlots = 8
)

// sfntGlyphDataSlot 保存按需读取的单字形原始字节及无锁状态标记
type sfntGlyphDataSlot struct {
	state atomic.Uint32
	data  []byte
}

// sfntGlyphDataBlock 保存256个连续字形的按需字节缓存槽
type sfntGlyphDataBlock [256]sfntGlyphDataSlot

// diskLazyPage 保存磁盘字体按需读取的对齐16KB页块缓冲
type diskLazyPage struct {
	offset int64
	data   []byte
}

// diskLazyReaderAt 为磁盘字体提供短开只读及有界页块缓存的随机读取实现，绝不常驻文件句柄
type diskLazyReaderAt struct {
	path  string
	size  int64
	mu    sync.Mutex
	next  int
	pages [diskLazyPageSlots]diskLazyPage
}

// sfntReverseGroup 保存按起始字形编号排序的连续区间及前缀最大结束编号
type sfntReverseGroup struct {
	startGID  uint16
	endGID    uint16
	maxEndGID uint16
	startChar uint32
}

// sfntLazyState 保存表级懒加载字体的按需随机读句柄、目录元数据与单字形字节缓存
type sfntLazyState struct {
	reader     io.ReaderAt
	glyfOffset uint64
	glyfLength uint64
	sourceSize int64
	faceIndex  int
	diskPath   string
	dirRecords []sfntTableRecord
	hasColor   bool
	hasBitmap  bool
	hasFvar    bool
	memCost    int
	glyfBlocks [256]atomic.Pointer[sfntGlyphDataBlock]
}

// SFNT 保存独立字体表和基础度量，不包含绘图库对象，支持TrueType glyf按需读取
type SFNT struct {
	Tables                             map[string][]byte
	IsTrueType, IsCFF                  bool
	cmaps                              []sfntCmap
	hasUnicodeCmap                     bool
	hasSymbolCmap                      bool
	hasCmapVariations                  bool
	units, count, horizontal, vertical uint16
	reverseOnce                        sync.Once
	reverseReady                       atomic.Bool
	reverse                            map[uint16][]rune
	reverseGroups                      []sfntReverseGroup
	cidOnce                            sync.Once
	cidToGID                           map[uint16]uint16
	serializedOnce                     sync.Once
	serializedData                     []byte
	serializedErr                      error
	lazy                               *sfntLazyState
}

// sfntCmapFormat4 保存有序cmap format 4原始段表偏移，用于二分查找和按需反查
type sfntCmapFormat4 struct {
	data     []byte
	segCount int
	endPos   int
	startPos int
	deltaPos int
	rangePos int
}

// sfntCmap 保存编码记录及字符映射，连续区间与共享子表不重复展开
type sfntCmap struct {
	platform, encoding, format uint16
	offset                     uint32
	mapping                    map[rune]uint16
	groups                     []byte
	format4                    *sfntCmapFormat4
	entries                    uint64
	duplicate                  bool
}

// ParseSFNT 校验独立字体的必需表、度量范围及字符映射
// 入参: data 独立SFNT数据
// 返回: *SFNT 字体, error 格式错误
func ParseSFNT(data []byte) (*SFNT, error) {
	table, err := FileTables(data, 0)
	if err != nil {
		return nil, err
	}
	return ParseSFNTTables(table)
}

// ParseSFNTAt 通过io.ReaderAt按表级按需读取单字体或TTC集合指定字面，跳过整张TrueType glyf及无关大表
// 入参: reader 随机读取流, size 文件总字节数, faceIndex 集合字面索引
// 返回: *SFNT 支持按需读取单字形的字体实例, error 格式或读取错误
func ParseSFNTAt(reader io.ReaderAt, size int64, faceIndex int) (*SFNT, error) {
	records, _, hasCFF, err := readFaceDirectoryRawAt(reader, size, faceIndex)
	if err != nil {
		return nil, err
	}
	return parseSFNTFromDirectoryAt(reader, size, faceIndex, records, hasCFF)
}

// parseSFNTFromDirectoryAt 依据已解析表目录按需读取渲染与度量必需小表并构建支持懒读glyf的SFNT
// 入参: reader 随机读取流, size 文件总字节数, faceIndex 集合字面索引, records 表目录记录, hasCFF 是否含CFF表
// 返回: *SFNT 字体实例, error 格式或读取错误
func parseSFNTFromDirectoryAt(reader io.ReaderAt, size int64, faceIndex int, records []sfntTableRecord, hasCFF bool) (*SFNT, error) {
	var glyfRec sfntTableRecord
	hasGlyf, hasCFF1, hasCFF2 := false, false, false
	hasColor, hasBitmap, hasFvar := false, false, false
	for _, rec := range records {
		switch rec.tag {
		case "glyf":
			hasGlyf = true
			glyfRec = rec
		case "CFF ":
			hasCFF1 = true
		case "CFF2":
			hasCFF2 = true
		case "COLR", "CBDT", "sbix", "SVG ":
			hasColor = true
		case "EBDT", "EBLC", "EBSC":
			hasBitmap = true
		case "fvar":
			hasFvar = true
		}
	}
	if hasCFF2 && !hasCFF1 && !hasGlyf {
		extracted, err := ExtractCollectionFontAt(reader, size, faceIndex)
		if err != nil {
			return nil, err
		}
		converted, err := DefaultCFF2Font(extracted)
		if err != nil {
			return nil, err
		}
		return ParseSFNT(converted)
	}
	var totalBytes uint64
	loadCount := 0
	for _, rec := range records {
		if !isLazyLoadRequiredTable(rec.tag, hasGlyf, hasFvar) {
			continue
		}
		if rec.length > math.MaxUint32 || totalBytes > uint64(math.MaxInt)-rec.length {
			return nil, fmt.Errorf("font table %s too large", rec.tag)
		}
		totalBytes += rec.length
		loadCount++
	}
	table := make(map[string][]byte, loadCount)
	arena := make([]byte, int(totalBytes))
	cursor := 0
	for _, rec := range records {
		if !isLazyLoadRequiredTable(rec.tag, hasGlyf, hasFvar) {
			continue
		}
		n := int(rec.length)
		buf := arena[cursor : cursor+n : cursor+n]
		cursor += n
		if n > 0 {
			if err := readAtFull(reader, buf, int64(rec.start)); err != nil {
				return nil, err
			}
		}
		table[rec.tag] = buf
	}
	memCost := 512 + len(records)*32 + int(totalBytes)
	if rawCmap := table["cmap"]; len(rawCmap) > 0 {
		if normCmap, err := normalizeCmap(rawCmap); err == nil && !bytes.Equal(normCmap, rawCmap) {
			table["cmap"] = normCmap
		}
	}
	f, err := parseSFNTTablesCore(table, hasGlyf, hasCFF && hasCFF1)
	if err != nil {
		return nil, err
	}
	f.lazy = &sfntLazyState{
		reader:     reader,
		glyfOffset: glyfRec.start,
		glyfLength: glyfRec.length,
		sourceSize: size,
		faceIndex:  faceIndex,
		dirRecords: records,
		hasColor:   hasColor,
		hasBitmap:  hasBitmap,
		hasFvar:    hasFvar,
		memCost:    memCost,
	}
	return f, nil
}

// isLazyLoadRequiredTable 判断表标签是否为表级懒加载时需立即读入内存的度量、映射或轮廓必需表
// 入参: tag 四字节表标签, hasGlyf 是否为TrueType字体, hasFvar 是否含可变轴表
// 返回: bool 是否立即加载该表
func isLazyLoadRequiredTable(tag string, hasGlyf, hasFvar bool) bool {
	switch tag {
	case "head", "maxp", "hhea", "hmtx", "cmap", "loca", "OS/2", "name", "post", "vhea", "vmtx", "VORG", "cvt ", "fpgm", "prep", "gasp":
		return true
	case "CFF ":
		return !hasGlyf
	case "fvar", "gvar", "avar", "HVAR":
		return hasFvar
	default:
		return false
	}
}

// ParseSFNTTables 校验字体表并解析度量和字符映射，借用表数据且不修改其内容
// 入参: table 字体表
// 返回: *SFNT 字体, error 格式错误
func ParseSFNTTables(table map[string][]byte) (*SFNT, error) {
	return parseSFNTTablesCore(maps.Clone(table), table["glyf"] != nil, table["CFF "] != nil)
}

// parseSFNTTablesCore 统一校验核心表与字符映射并构建SFNT实例，支持TrueType glyf延迟加载
// 入参: table 字体表映射, isTrueType 是否含TrueType轮廓, isCFF 是否含CFF轮廓
// 返回: *SFNT 字体实例, error 格式错误
func parseSFNTTablesCore(table map[string][]byte, isTrueType, isCFF bool) (*SFNT, error) {
	head, maxp, hhea := table["head"], table["maxp"], table["hhea"]
	if len(head) != 54 || len(maxp) < 6 || len(hhea) < 36 {
		return nil, fmt.Errorf("missing or truncated font metrics")
	}
	f := &SFNT{Tables: table, IsTrueType: isTrueType, IsCFF: isCFF}
	f.units, f.count = binary.BigEndian.Uint16(head[18:]), binary.BigEndian.Uint16(maxp[4:])
	f.horizontal = binary.BigEndian.Uint16(hhea[34:])
	if f.units < 16 || f.units > 16384 || f.count == 0 || f.IsTrueType == f.IsCFF || !validSFNTMetrics(table["hmtx"], f.count, f.horizontal) {
		return nil, fmt.Errorf("invalid font outlines or horizontal metrics")
	}
	if vhea := table["vhea"]; vhea != nil {
		if len(vhea) < 36 {
			return nil, fmt.Errorf("truncated vertical metrics header")
		}
		f.vertical = binary.BigEndian.Uint16(vhea[34:])
		if !validSFNTMetrics(table["vmtx"], f.count, f.vertical) {
			return nil, fmt.Errorf("invalid vertical metrics")
		}
	}
	if f.IsTrueType {
		format := binary.BigEndian.Uint16(head[50:])
		if format > 1 || len(table["loca"]) < (int(f.count)+1)*(2+2*int(format)) {
			return nil, fmt.Errorf("invalid glyph location table")
		}
	}
	if err := f.loadCmaps(table["cmap"]); err != nil {
		return nil, err
	}
	return f, nil
}

// loadCmaps 解析并校验cmap表内容后更新SFNT字符映射状态
// 入参: cmapData 原始cmap表字节
// 返回: error 格式或字形编号越界错误
func (f *SFNT) loadCmaps(cmapData []byte) error {
	cmaps, err := readSFNTCmaps(cmapData)
	if err != nil {
		return err
	}
	f.cmaps = cmaps
	f.hasUnicodeCmap = slices.ContainsFunc(cmaps, func(c sfntCmap) bool { return c.isUnicode() })
	f.hasSymbolCmap = !f.hasUnicodeCmap && slices.ContainsFunc(cmaps, func(c sfntCmap) bool { return !c.duplicate && c.isSymbol() })
	f.hasCmapVariations = slices.ContainsFunc(cmaps, func(c sfntCmap) bool { return c.format == 14 })
	for _, cmap := range f.cmaps {
		if cmap.duplicate {
			continue
		}
		if cmap.format4 != nil {
			if cmap.format4.hasOutOfRange(f.count) {
				return fmt.Errorf("cmap glyph index out of range")
			}
			continue
		}
		if cmap.groups != nil {
			for offset := 0; offset+12 <= len(cmap.groups); offset += 12 {
				group := cmap.groups[offset:]
				first, last, glyph := binary.BigEndian.Uint32(group), binary.BigEndian.Uint32(group[4:]), binary.BigEndian.Uint32(group[8:])
				if maxGID, ok := format12GroupMaxGID(first, last, glyph); ok && maxGID >= f.count {
					return fmt.Errorf("cmap glyph index out of range")
				}
			}
			continue
		}
		for _, glyph := range cmap.mapping {
			if glyph >= f.count {
				return fmt.Errorf("cmap glyph index out of range")
			}
		}
	}
	return nil
}

// validSFNTMetrics 校验完整度量记录和末尾边距数组的范围
// 入参: data 度量表, count 字形数, metrics 完整度量记录数
// 返回: bool 是否有效
func validSFNTMetrics(data []byte, count, metrics uint16) bool {
	return metrics != 0 && metrics <= count && len(data) >= int(metrics)*4+int(count-metrics)*2
}

// readSFNTCmaps 校验各编码子表并保留原顺序，共享子表只解析一次
// 入参: data cmap表
// 返回: []sfntCmap 编码记录, error 表结构错误
func readSFNTCmaps(data []byte) ([]sfntCmap, error) {
	data, err := normalizeCmap(data)
	if err != nil {
		return nil, err
	}
	if _, _, err := tables.ParseCmap(data); err != nil {
		return nil, err
	}
	count := int(binary.BigEndian.Uint16(data[2:]))
	result := make([]sfntCmap, 0, count)
	parsed := make(map[uint32]sfntCmap)
	for i := range count {
		record := data[4+8*i:]
		offset := binary.BigEndian.Uint32(record[4:])
		if uint64(offset)+2 > uint64(len(data)) {
			return nil, fmt.Errorf("invalid cmap offset")
		}
		sub := data[offset:]
		format := binary.BigEndian.Uint16(sub)
		cmap, found := parsed[offset]
		if !found {
			cmap.mapping = make(map[rune]uint16)
			var err error
			switch format {
			case 0:
				parseCmapFormat0(sub, cmap.mapping)
			case 4:
				if f4, entries, ok := parseSFNTFormat4(sub); ok {
					cmap.format4 = f4
					cmap.entries = entries
					cmap.mapping = nil
				} else {
					parseCmapFormat4(sub, cmap.mapping)
				}
			case 6:
				parseCmapFormat6(sub, cmap.mapping)
			case 12:
				if len(sub) >= 16 {
					length := uint64(binary.BigEndian.Uint32(sub[4:]))
					count := uint64(binary.BigEndian.Uint32(sub[12:]))
					if length >= 16 && length <= uint64(len(sub)) && count <= (length-16)/12 {
						cmap.groups = sub[16 : 16+12*count]
						for offset := 0; offset < len(cmap.groups); offset += 12 {
							first := binary.BigEndian.Uint32(cmap.groups[offset:])
							last := binary.BigEndian.Uint32(cmap.groups[offset+4:])
							if first > last || offset != 0 && first <= binary.BigEndian.Uint32(cmap.groups[offset-8:]) {
								cmap.groups = nil
								parseCmapFormat12(sub, cmap.mapping)
								break
							}
						}
						if cmap.groups != nil {
							cmap.mapping = nil
							for offset := 0; offset+12 <= len(cmap.groups); offset += 12 {
								group := cmap.groups[offset:]
								cmap.entries += format12GroupValidCount(binary.BigEndian.Uint32(group), binary.BigEndian.Uint32(group[4:]), binary.BigEndian.Uint32(group[8:]))
							}
						}
					}
				}
			case 2:
				cmap.mapping, err = parseCmapFormat2(sub)
			case 8, 10, 13:
				cmap.mapping, err = parseCmapExtended(sub)
			case 14:
			default:
				return nil, fmt.Errorf("unsupported cmap format %d", format)
			}
			if err != nil {
				return nil, err
			}
			parsed[offset] = cmap
		}
		cmap.platform, cmap.encoding, cmap.format, cmap.offset = binary.BigEndian.Uint16(record), binary.BigEndian.Uint16(record[2:]), format, offset
		result = append(result, cmap)
	}
	slices.SortStableFunc(result, func(a, b sfntCmap) int { return a.priority() - b.priority() })
	seen := make(map[uint32]bool, len(result))
	for i := range result {
		result[i].duplicate = seen[result[i].offset]
		seen[result[i].offset] = true
	}
	return result, nil
}

// UnitsPerEm 返回字体设计单位
// 返回: uint16 每em单位数
func (f *SFNT) UnitsPerEm() uint16 { return f.units }

// NumGlyphs 返回字形总数
// 返回: uint16 字形数
func (f *SFNT) NumGlyphs() uint16 { return f.count }

// CmapEntries 返回各编码记录的映射项总数，共享子表按记录分别计数
// 返回: uint64 用于缓存预算的映射项数量
func (f *SFNT) CmapEntries() uint64 {
	var count uint64
	for _, cmap := range f.cmaps {
		count += uint64(len(cmap.mapping)) + cmap.entries
	}
	return count
}

// GlyphIndex 按Unicode优先级顺序查找字符，仅在无Unicode子表时回退非Unicode子表
// 入参: char 字符
// 返回: uint16 字形编号
func (f *SFNT) GlyphIndex(char rune) uint16 {
	for _, cmap := range f.cmaps {
		if f.skipCmap(cmap) {
			continue
		}
		if gid, ok := cmap.lookup(char); ok && gid != 0 {
			return gid
		}
	}
	return 0
}

// GlyphToUnicode 返回指定字形在Unicode优先级编码表下对应的全部字符
// 入参: gid 字形编号
// 返回: []rune 排序后的字符列表
func (f *SFNT) GlyphToUnicode(gid uint16) []rune {
	if f == nil {
		return nil
	}
	return f.glyphCharacters(gid)
}

// LookupGlyphUnicode 按需反查单个字形对应的最小Unicode码点，不构建整张反向映射表
// 入参: gid 字形编号
// 返回: rune 最小对应Unicode码点, bool 是否存在有效映射
func (f *SFNT) LookupGlyphUnicode(gid uint16) (rune, bool) {
	if f == nil || gid == 0 || gid >= f.count {
		return 0, false
	}
	if f.reverseReady.Load() {
		if rs := f.glyphCharacters(gid); len(rs) > 0 {
			return rs[0], true
		}
		return 0, false
	}
	var best rune
	found := false
	accept := func(char rune, isMac bool) {
		mapped := char
		if isMac {
			if char < 0 || char > 0xFF {
				return
			}
			if char >= 0x80 {
				mapped = charmap.Macintosh.DecodeByte(byte(char))
				if mapped == utf8.RuneError || !utf8.ValidRune(mapped) {
					return
				}
			}
		} else if !utf8.ValidRune(char) {
			return
		}
		if found && mapped >= best {
			return
		}
		if f.GlyphIndex(char) == gid {
			best = mapped
			found = true
		}
	}
	for _, cmap := range f.cmaps {
		if f.skipReverseCmap(cmap) {
			continue
		}
		isMac := !f.hasUnicodeCmap && !f.hasSymbolCmap && cmap.isMacRoman()
		if cmap.format4 != nil {
			f4 := cmap.format4
			for i := range f4.segCount {
				end := binary.BigEndian.Uint16(f4.data[f4.endPos+i*2:])
				start := binary.BigEndian.Uint16(f4.data[f4.startPos+i*2:])
				if start == 0xFFFF && end == 0xFFFF {
					continue
				}
				delta := binary.BigEndian.Uint16(f4.data[f4.deltaPos+i*2:])
				rangeOffsetPos := f4.rangePos + i*2
				rangeOffset := binary.BigEndian.Uint16(f4.data[rangeOffsetPos:])
				if rangeOffset == 0 {
					code := uint16(gid - delta)
					if code >= start && code <= end {
						accept(rune(code), isMac)
					}
					continue
				}
				for c := uint32(start); c <= uint32(end); c++ {
					gidPos := rangeOffsetPos + int(rangeOffset) + int(c-uint32(start))*2
					if gidPos+2 > len(f4.data) {
						continue
					}
					raw := binary.BigEndian.Uint16(f4.data[gidPos:])
					if raw != 0 && uint16(raw+delta) == gid {
						accept(rune(c), isMac)
					}
				}
			}
		}
		if cmap.groups != nil {
			gid32 := uint32(gid)
			for offset := 0; offset+12 <= len(cmap.groups); offset += 12 {
				group := cmap.groups[offset:]
				first, last, startGlyph := binary.BigEndian.Uint32(group), binary.BigEndian.Uint32(group[4:]), binary.BigEndian.Uint32(group[8:])
				if first > last || first > utf8.MaxRune || startGlyph > 65535 || gid32 < startGlyph {
					continue
				}
				delta := uint64(gid32 - startGlyph)
				if delta <= uint64(last)-uint64(first) {
					code := uint64(first) + delta
					if code <= utf8.MaxRune {
						accept(rune(code), false)
					}
				}
			}
		}
		for char, g := range cmap.mapping {
			if g == gid {
				accept(char, isMac)
			}
		}
	}
	return best, found
}

// GlyphAdvance 返回水平字宽
// 入参: gid 字形编号
// 返回: uint16 字宽
func (f *SFNT) GlyphAdvance(gid uint16) uint16 {
	if gid >= f.count {
		return 0
	}
	return binary.BigEndian.Uint16(f.Tables["hmtx"][int(min(gid, f.horizontal-1))*4:])
}

// GlyphVerticalAdvance 返回纵向字距，无垂直度量时使用em高度
// 入参: gid 字形编号
// 返回: uint16 纵向字距
func (f *SFNT) GlyphVerticalAdvance(gid uint16) uint16 {
	if f.vertical == 0 {
		return f.units
	}
	if gid >= f.count {
		return 0
	}
	return binary.BigEndian.Uint16(f.Tables["vmtx"][int(min(gid, f.vertical-1))*4:])
}

// VerticalMetrics 依据OS/2排版标志选择行度量，缺失时使用hhea
// 返回: uint16 上升高度, uint16 下降高度, uint16 行间隙
func (f *SFNT) VerticalMetrics() (uint16, uint16, uint16) {
	hhea, os2 := f.Tables["hhea"], f.Tables["OS/2"]
	a, d, gap := int(int16(binary.BigEndian.Uint16(hhea[4:]))), int(int16(binary.BigEndian.Uint16(hhea[6:]))), int(int16(binary.BigEndian.Uint16(hhea[8:])))
	if len(os2) >= 78 {
		if binary.BigEndian.Uint16(os2[62:])&0x80 != 0 {
			ta, td := int(int16(binary.BigEndian.Uint16(os2[68:]))), int(int16(binary.BigEndian.Uint16(os2[70:])))
			if ta > 0 && td < 0 {
				a, d, gap = ta, td, int(int16(binary.BigEndian.Uint16(os2[72:])))
			}
		} else {
			wa, wd := int(binary.BigEndian.Uint16(os2[74:])), int(binary.BigEndian.Uint16(os2[76:]))
			if wa != 0 && wd != 0 {
				gap, a, d = a-d+gap-wa-wd, wa, -wd
			}
		}
	}
	return uint16(max(0, a)), uint16(max(0, -d)), uint16(min(65535, max(0, gap)))
}

// Write 保留原始表数据并重新计算字体校验和，懒加载字体按需物化完整单字体
// 返回: []byte 独立字体
func (f *SFNT) Write() []byte {
	if f == nil {
		return nil
	}
	if f.IsLazy() {
		data, _ := f.MaterializeOTF()
		return bytes.Clone(data)
	}
	data, _ := SerializeOTF(f.Tables)
	return data
}

// IsLazy 判断当前字体实例是否处于跳过部分表或延迟读取glyf的模式
// 返回: bool 是否为懒加载模式
func (f *SFNT) IsLazy() bool {
	return f != nil && f.lazy != nil && len(f.lazy.dirRecords) > 0
}

// MemoryCost 返回当前字体已加载表的内存占用估算字节数
// 返回: int 字节占用估算
func (f *SFNT) MemoryCost() int {
	if f == nil {
		return 0
	}
	if f.lazy != nil && f.lazy.memCost > 0 {
		return f.lazy.memCost
	}
	cost := 512
	for _, data := range f.Tables {
		cost += len(data)
	}
	return cost
}

// MaterializeOTF 返回完整独立只读OTF字节，对懒加载字体按原表目录无损拼装并复用缓存
// 返回: []byte 只读独立OTF字节, error 读取或序列化错误
func (f *SFNT) MaterializeOTF() ([]byte, error) {
	if f == nil {
		return nil, fmt.Errorf("nil SFNT font")
	}
	if !f.IsLazy() {
		return f.SerializedOTF()
	}
	f.serializedOnce.Do(func() {
		if f.lazy.diskPath != "" {
			file, err := os.Open(f.lazy.diskPath)
			if err != nil {
				f.serializedErr = err
				return
			}
			f.serializedData, f.serializedErr = f.materializeFromReader(file)
			_ = file.Close()
			return
		}
		f.serializedData, f.serializedErr = f.materializeFromReader(f.lazy.reader)
	})
	return f.serializedData, f.serializedErr
}

// materializeFromReader 按原表目录合并已加载或已修补表与未加载表并一次分配序列化单字体
// 入参: reader 随机读取流
// 返回: []byte 完整独立单字体, error 读取或序列化错误
func (f *SFNT) materializeFromReader(reader io.ReaderAt) ([]byte, error) {
	if reader == nil || f.lazy == nil {
		return nil, fmt.Errorf("missing lazy font reader")
	}
	records := slices.Clone(f.lazy.dirRecords)
	slices.SortFunc(records, func(a, b sfntTableRecord) int {
		return strings.Compare(a.tag, b.tag)
	})
	headerSize := uint64(12 + 16*len(records))
	totalSize := headerSize
	for _, rec := range records {
		rawLen := rec.length
		if loaded := f.Tables[rec.tag]; loaded != nil {
			rawLen = uint64(len(loaded))
		}
		totalSize += (rawLen + 3) &^ 3
		if totalSize > math.MaxUint32 || totalSize > uint64(math.MaxInt) {
			return nil, fmt.Errorf("font table data too large")
		}
	}
	data := make([]byte, int(totalSize))
	numTables := len(records)
	entrySelector := 0
	for 1<<(entrySelector+1) <= numTables {
		entrySelector++
	}
	searchRange := 1 << (entrySelector + 4)
	rangeShift := numTables*16 - searchRange
	if f.IsCFF {
		copy(data, "OTTO")
	} else {
		binary.BigEndian.PutUint32(data, 0x00010000)
	}
	binary.BigEndian.PutUint16(data[4:], uint16(numTables))
	binary.BigEndian.PutUint16(data[6:], uint16(searchRange))
	binary.BigEndian.PutUint16(data[8:], uint16(entrySelector))
	binary.BigEndian.PutUint16(data[10:], uint16(rangeShift))
	offset, adjustment := int(headerSize), 0
	var checksum uint32
	for i, rec := range records {
		loaded := f.Tables[rec.tag]
		rawLen := int(rec.length)
		if loaded != nil {
			rawLen = len(loaded)
		}
		paddedLen := (rawLen + 3) &^ 3
		padded := data[offset : offset+paddedLen]
		if loaded != nil {
			copy(padded[:rawLen], loaded)
		} else if rawLen > 0 {
			if err := readAtFull(reader, padded[:rawLen], int64(rec.start)); err != nil {
				return nil, err
			}
		}
		if rec.tag == "head" && rawLen >= 12 {
			clear(padded[8:12])
			adjustment = offset + 8
		}
		record := data[12+i*16 : 28+i*16]
		copy(record, rec.tag)
		tableChecksum := calcTableChecksum(padded)
		checksum += tableChecksum
		binary.BigEndian.PutUint32(record[4:], tableChecksum)
		binary.BigEndian.PutUint32(record[8:], uint32(offset))
		binary.BigEndian.PutUint32(record[12:], uint32(rawLen))
		offset += paddedLen
	}
	if adjustment != 0 {
		binary.BigEndian.PutUint32(data[adjustment:], 0xB1B0AFBA-checksum-calcTableChecksum(data[:headerSize]))
	}
	return data, nil
}

// hasTable 判断原字体表目录或已加载表中是否存在指定表标签
// 入参: tag 四字节表标签
// 返回: bool 是否存在
func (f *SFNT) hasTable(tag string) bool {
	if f == nil {
		return false
	}
	if f.Tables[tag] != nil {
		return true
	}
	if f.lazy == nil {
		return false
	}
	if tag == "fvar" && f.lazy.hasFvar {
		return true
	}
	for _, rec := range f.lazy.dirRecords {
		if rec.tag == tag {
			return true
		}
	}
	return false
}

// hasColorTables 判断字体是否包含彩色字形表，兼容懒加载模式
// 返回: bool 是否含彩色表
func (f *SFNT) hasColorTables() bool {
	return f != nil && ((f.lazy != nil && f.lazy.hasColor) || hasColorTables(f.Tables))
}

// hasBitmapTables 判断字体是否包含嵌入式点阵表，兼容懒加载模式
// 返回: bool 是否含点阵表
func (f *SFNT) hasBitmapTables() bool {
	return f != nil && ((f.lazy != nil && f.lazy.hasBitmap) || hasBitmapTables(f.Tables))
}

// trueTypeGlyphRange 按loca表计算单个TrueType字形在glyf表内的字节起止偏移，不触碰glyf数据
// 入参: id 字形编号
// 返回: uint64 起始偏移, uint64 结束偏移, error 索引或边界错误
func (f *SFNT) trueTypeGlyphRange(id uint16) (uint64, uint64, error) {
	head, loca := f.Tables["head"], f.Tables["loca"]
	if len(head) < 52 {
		return 0, 0, fmt.Errorf("truncated TrueType head")
	}
	var start, end uint64
	switch binary.BigEndian.Uint16(head[50:]) {
	case 0:
		offset := int(id) * 2
		if offset+4 > len(loca) {
			return 0, 0, fmt.Errorf("truncated TrueType loca")
		}
		start, end = uint64(binary.BigEndian.Uint16(loca[offset:]))*2, uint64(binary.BigEndian.Uint16(loca[offset+2:]))*2
	case 1:
		offset := int(id) * 4
		if offset+8 > len(loca) {
			return 0, 0, fmt.Errorf("truncated TrueType loca")
		}
		start, end = uint64(binary.BigEndian.Uint32(loca[offset:])), uint64(binary.BigEndian.Uint32(loca[offset+4:]))
	default:
		return 0, 0, fmt.Errorf("invalid TrueType loca format")
	}
	var glyfLen uint64
	if glyf := f.Tables["glyf"]; glyf != nil {
		glyfLen = uint64(len(glyf))
	} else if f.lazy != nil {
		glyfLen = f.lazy.glyfLength
	}
	if start > end || end > glyfLen {
		return 0, 0, fmt.Errorf("invalid TrueType glyph %d range", id)
	}
	return start, end, nil
}

// trueTypeGlyphData 按loca索引读取单字形原始字节，glyf未全量加载时走无锁缓存及按需随机读
// 入参: id 字形编号
// 返回: []byte 只读字形原始字节, error 索引或读取错误
func (f *SFNT) trueTypeGlyphData(id uint16) ([]byte, error) {
	return f.trueTypeGlyphDataWithReader(id, nil)
}

// trueTypeGlyphDataWithReader 支持批处理复用单个外部打开只读句柄按需读取单字形原始字节
// 入参: id 字形编号, override 可选外部只读随机流
// 返回: []byte 只读字形原始字节, error 索引或读取错误
func (f *SFNT) trueTypeGlyphDataWithReader(id uint16, override io.ReaderAt) ([]byte, error) {
	if glyf := f.Tables["glyf"]; glyf != nil {
		return trueTypeGlyphData(f.Tables, id)
	}
	lazy := f.lazy
	if lazy == nil {
		return nil, fmt.Errorf("missing lazy glyf state")
	}
	start, end, err := f.trueTypeGlyphRange(id)
	if err != nil {
		return nil, err
	}
	if start == end {
		return nil, nil
	}
	bi, si := id>>8, id&0xFF
	if block := lazy.glyfBlocks[bi].Load(); block != nil {
		slot := &block[si]
		if slot.state.Load() == 2 {
			return slot.data, nil
		}
	}
	reader := override
	if reader == nil {
		reader = lazy.reader
	}
	if reader == nil {
		return nil, fmt.Errorf("missing lazy glyf reader")
	}
	buf := make([]byte, int(end-start))
	if err := readAtFull(reader, buf, int64(lazy.glyfOffset+start)); err != nil {
		return nil, err
	}
	block := lazy.glyfBlocks[bi].Load()
	if block == nil {
		created := new(sfntGlyphDataBlock)
		if lazy.glyfBlocks[bi].CompareAndSwap(nil, created) {
			block = created
		} else {
			block = lazy.glyfBlocks[bi].Load()
		}
	}
	slot := &block[si]
	if slot.state.CompareAndSwap(0, 1) {
		slot.data = buf
		slot.state.Store(2)
	}
	return buf, nil
}

// ReadAt 实现短开只读磁盘随机访问并使用有界16KB页块缓存合并相邻字形读取，绝不持有打开句柄
// 入参: p 目标缓冲, off 文件偏移
// 返回: int 实际读取字节数, error 读取错误
func (r *diskLazyReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if off < 0 || off >= r.size {
		return 0, io.EOF
	}
	avail := r.size - off
	want := len(p)
	eof := false
	if int64(want) > avail {
		want = int(avail)
		eof = true
	}
	endOff := off + int64(want) - 1
	if want <= diskLazyPageSize && (off>>diskLazyPageShift) == (endOff>>diskLazyPageShift) {
		pageOff := off &^ (diskLazyPageSize - 1)
		r.mu.Lock()
		for i := range r.pages {
			pg := &r.pages[i]
			if pg.offset == pageOff && len(pg.data) > 0 {
				localOff := int(off - pageOff)
				if localOff+want <= len(pg.data) {
					n := copy(p[:want], pg.data[localOff:localOff+want])
					r.mu.Unlock()
					if eof {
						return n, io.EOF
					}
					return n, nil
				}
			}
		}
		r.mu.Unlock()
		pageLen := int(min(int64(diskLazyPageSize), r.size-pageOff))
		pageBuf := make([]byte, pageLen)
		file, err := os.Open(r.path)
		if err != nil {
			return 0, err
		}
		err = readAtFull(file, pageBuf, pageOff)
		_ = file.Close()
		if err != nil {
			return 0, err
		}
		r.mu.Lock()
		dup := false
		for i := range r.pages {
			if r.pages[i].offset == pageOff && len(r.pages[i].data) > 0 {
				dup = true
				break
			}
		}
		if !dup {
			r.pages[r.next] = diskLazyPage{offset: pageOff, data: pageBuf}
			r.next = (r.next + 1) % diskLazyPageSlots
		}
		r.mu.Unlock()
		localOff := int(off - pageOff)
		n := copy(p[:want], pageBuf[localOff:localOff+want])
		if eof {
			return n, io.EOF
		}
		return n, nil
	}
	file, err := os.Open(r.path)
	if err != nil {
		return 0, err
	}
	n, err := file.ReadAt(p[:want], off)
	_ = file.Close()
	if err == nil && eof {
		return n, io.EOF
	}
	return n, err
}

// HasCmapVariations 判断已解析字体是否包含格式14变体序列子表
// 返回: bool 是否包含格式14子表
func (f *SFNT) HasCmapVariations() bool {
	return f != nil && f.hasCmapVariations
}

// CFFCIDToGID 返回CID编码CFF字体的CID到GID反查表，结果在字体实例内复用
// 返回: map[uint16]uint16 CID到GID映射，非CID字体返回nil
func (f *SFNT) CFFCIDToGID() map[uint16]uint16 {
	if f == nil || !f.IsCFF {
		return nil
	}
	f.cidOnce.Do(func() {
		f.cidToGID = cffCIDToGIDFromCFF(f.Tables["CFF "])
	})
	return f.cidToGID
}

// isUnicode 判断编码子表是否为常规Unicode字符映射
// 返回: bool 是否为Unicode映射子表
func (c sfntCmap) isUnicode() bool {
	return c.priority() <= 2
}

// isSymbol 判断编码子表是否为Windows符号映射
// 返回: bool 是否为(3, 0)符号映射子表
func (c sfntCmap) isSymbol() bool {
	return c.platform == 3 && c.encoding == 0
}

// isMacRoman 判断编码子表是否为Macintosh Roman映射
// 返回: bool 是否为(1, 0)MacRoman映射子表
func (c sfntCmap) isMacRoman() bool {
	return c.platform == 1 && c.encoding == 0
}

// isSymbolFont 判断字体是否为不含Unicode子表的Windows符号字体
// 返回: bool 是否为纯符号字体
func (f *SFNT) isSymbolFont() bool {
	return f != nil && f.hasSymbolCmap
}

// priority 返回编码子表的Unicode检索优先级，值越小越优先
// 返回: int 优先级数值
func (c sfntCmap) priority() int {
	if c.format == 14 {
		return 5
	}
	if c.platform == 0 && c.encoding == 4 || c.platform == 3 && c.encoding == 10 {
		return 0
	}
	if c.platform == 0 && c.encoding == 3 || c.platform == 3 && c.encoding == 1 {
		return 1
	}
	if c.platform == 0 && (c.encoding <= 2 || c.encoding == 6) {
		return 2
	}
	if c.platform == 3 && c.encoding == 0 {
		return 3
	}
	return 4
}

// parseSFNTFormat4 校验有序cmap format 4原始段表并统计有效映射数，无序时回退展开表
// 入参: sub Format4子表字节
// 返回: *sfntCmapFormat4 原始段表视图, uint64 有效映射数, bool 是否支持二分查找
func parseSFNTFormat4(sub []byte) (*sfntCmapFormat4, uint64, bool) {
	if len(sub) < 16 {
		return nil, 0, false
	}
	length := int(binary.BigEndian.Uint16(sub[2:4]))
	if length > len(sub) {
		length = len(sub)
	}
	segCount := int(binary.BigEndian.Uint16(sub[6:8]) / 2)
	endPos := 14
	startPos := endPos + segCount*2 + 2
	deltaPos := startPos + segCount*2
	rangePos := deltaPos + segCount*2
	if segCount == 0 || rangePos+segCount*2 > length {
		return nil, 0, false
	}
	var entries uint64
	hasPrev := false
	var prevEnd uint16
	for i := range segCount {
		end := binary.BigEndian.Uint16(sub[endPos+i*2:])
		start := binary.BigEndian.Uint16(sub[startPos+i*2:])
		if start > end {
			return nil, 0, false
		}
		if hasPrev && start <= prevEnd {
			return nil, 0, false
		}
		hasPrev = true
		prevEnd = end
		if start == 0xFFFF && end == 0xFFFF {
			continue
		}
		delta := binary.BigEndian.Uint16(sub[deltaPos+i*2:])
		rangeOffsetPos := rangePos + i*2
		rangeOffset := binary.BigEndian.Uint16(sub[rangeOffsetPos:])
		if rangeOffset == 0 {
			span := uint64(end) - uint64(start) + 1
			zeroCode := uint16(0 - delta)
			if zeroCode >= start && zeroCode <= end {
				span--
			}
			entries += span
			continue
		}
		for c := uint32(start); c <= uint32(end); c++ {
			gidPos := rangeOffsetPos + int(rangeOffset) + int(c-uint32(start))*2
			if gidPos+2 > length {
				continue
			}
			gid := binary.BigEndian.Uint16(sub[gidPos:])
			if gid != 0 && uint16(gid+delta) != 0 {
				entries++
			}
		}
	}
	return &sfntCmapFormat4{
		data:     sub[:length],
		segCount: segCount,
		endPos:   endPos,
		startPos: startPos,
		deltaPos: deltaPos,
		rangePos: rangePos,
	}, entries, true
}

// hasOutOfRange 检查原始Format4段表是否包含越界字形编号
// 入参: count 字体总字形数
// 返回: bool 是否存在越界非零字形编号
func (f4 *sfntCmapFormat4) hasOutOfRange(count uint16) bool {
	for i := range f4.segCount {
		end := binary.BigEndian.Uint16(f4.data[f4.endPos+i*2:])
		start := binary.BigEndian.Uint16(f4.data[f4.startPos+i*2:])
		if start == 0xFFFF && end == 0xFFFF {
			continue
		}
		delta := binary.BigEndian.Uint16(f4.data[f4.deltaPos+i*2:])
		rangeOffsetPos := f4.rangePos + i*2
		rangeOffset := binary.BigEndian.Uint16(f4.data[rangeOffsetPos:])
		if rangeOffset == 0 {
			lo := uint32(uint16(start + delta))
			span := uint32(end - start)
			maxGID := uint16(0xFFFF)
			if lo+span < 0x10000 {
				maxGID = uint16(lo + span)
			}
			if maxGID != 0 && maxGID >= count {
				return true
			}
			continue
		}
		for c := uint32(start); c <= uint32(end); c++ {
			gidPos := rangeOffsetPos + int(rangeOffset) + int(c-uint32(start))*2
			if gidPos+2 > len(f4.data) {
				continue
			}
			gid := binary.BigEndian.Uint16(f4.data[gidPos:])
			if gid != 0 {
				gid = uint16(gid + delta)
				if gid != 0 && gid >= count {
					return true
				}
			}
		}
	}
	return false
}

// lookup 在有序Format4原始段表上二分查找BMP码点对应的字形编号
// 入参: char 字符
// 返回: uint16 字形编号, bool 是否存在映射
func (f4 *sfntCmapFormat4) lookup(char rune) (uint16, bool) {
	if char < 0 || char > 0xFFFF {
		return 0, false
	}
	code := uint16(char)
	low, high := 0, f4.segCount
	for low < high {
		mid := low + (high-low)/2
		if binary.BigEndian.Uint16(f4.data[f4.endPos+mid*2:]) < code {
			low = mid + 1
		} else {
			high = mid
		}
	}
	if low >= f4.segCount {
		return 0, false
	}
	end := binary.BigEndian.Uint16(f4.data[f4.endPos+low*2:])
	start := binary.BigEndian.Uint16(f4.data[f4.startPos+low*2:])
	if code < start || code > end || start == 0xFFFF && end == 0xFFFF {
		return 0, false
	}
	delta := binary.BigEndian.Uint16(f4.data[f4.deltaPos+low*2:])
	rangeOffsetPos := f4.rangePos + low*2
	rangeOffset := binary.BigEndian.Uint16(f4.data[rangeOffsetPos:])
	var gid uint16
	if rangeOffset == 0 {
		gid = uint16(code + delta)
	} else {
		gidPos := rangeOffsetPos + int(rangeOffset) + int(code-start)*2
		if gidPos+2 > len(f4.data) {
			return 0, false
		}
		gid = binary.BigEndian.Uint16(f4.data[gidPos:])
		if gid != 0 {
			gid = uint16(gid + delta)
		}
	}
	return gid, gid != 0
}

// lookup 查找原字符映射，连续编码段使用有序区间查询
// 入参: char 字符
// 返回: uint16 字形编号, bool 是否存在映射
func (c sfntCmap) lookup(char rune) (uint16, bool) {
	if c.format4 != nil {
		return c.format4.lookup(char)
	}
	if glyph, ok := c.mapping[char]; ok {
		return glyph, true
	}
	if !utf8.ValidRune(char) {
		return 0, false
	}
	low, high := 0, len(c.groups)/12
	for low < high {
		middle := low + (high-low)/2
		group := c.groups[middle*12:]
		first, last := binary.BigEndian.Uint32(group), binary.BigEndian.Uint32(group[4:])
		if uint32(char) < first {
			high = middle
		} else if uint32(char) > last {
			low = middle + 1
		} else {
			glyph := uint64(binary.BigEndian.Uint32(group[8:])) + uint64(uint32(char)-first)
			return uint16(glyph), glyph > 0 && glyph <= 65535
		}
	}
	return 0, false
}

// skipCmap 判断查找字符映射时是否跳过该编码子表
// 入参: c 编码子表
// 返回: bool 是否跳过
func (f *SFNT) skipCmap(c sfntCmap) bool {
	return c.duplicate || c.format == 14 || f.hasUnicodeCmap && !c.isUnicode()
}

// skipReverseCmap 判断构建字形反查字符表时是否跳过该编码子表
// 入参: c 编码子表
// 返回: bool 是否跳过
func (f *SFNT) skipReverseCmap(c sfntCmap) bool {
	if c.duplicate || c.format == 14 {
		return true
	}
	if f.hasUnicodeCmap {
		return !c.isUnicode()
	}
	if f.hasSymbolCmap {
		return !c.isSymbol()
	}
	return !c.isMacRoman()
}

// format12GroupValidCount 按区间算术统计单个格式12分组内的有效非零映射数，精确排除代理区
// 入参: first 起始码点, last 结束码点, glyph 起始字形编号
// 返回: uint64 有效映射项数量
func format12GroupValidCount(first, last, glyph uint32) uint64 {
	if first > last || first > utf8.MaxRune || glyph > 65535 {
		return 0
	}
	lo := uint64(first)
	hi := min(uint64(last), uint64(first)+65535-uint64(glyph), uint64(utf8.MaxRune))
	if glyph == 0 {
		lo++
	}
	if lo > hi {
		return 0
	}
	total := hi - lo + 1
	if lo <= 0xDFFF && hi >= 0xD800 {
		total -= min(hi, 0xDFFF) - max(lo, 0xD800) + 1
	}
	return total
}

// format12GroupMaxGID 计算单个格式12分组内有效非零映射的最大字形编号，精确排除代理区
// 入参: first 起始码点, last 结束码点, glyph 起始字形编号
// 返回: uint16 最大字形编号, bool 是否存在有效映射
func format12GroupMaxGID(first, last, glyph uint32) (uint16, bool) {
	if first > last || first > utf8.MaxRune || glyph > 65535 {
		return 0, false
	}
	lo := uint64(first)
	hi := min(uint64(last), uint64(first)+65535-uint64(glyph), uint64(utf8.MaxRune))
	if glyph == 0 {
		lo++
	}
	if lo > hi {
		return 0, false
	}
	maxChar := hi
	if maxChar >= 0xD800 && maxChar <= 0xDFFF {
		if lo >= 0xD800 {
			return 0, false
		}
		maxChar = 0xD7FF
	}
	return uint16(uint64(glyph) + maxChar - uint64(first)), true
}

// glyphCharacters 返回指向指定字形的全部字符，连续区间通过排序前缀索引二分反查
// 入参: gid 字形编号
// 返回: []rune 排序后的字符
func (f *SFNT) glyphCharacters(gid uint16) []rune {
	f.reverseOnce.Do(func() {
		f.reverse = make(map[uint16][]rune)
		seen := make(map[rune]bool)
		var groupCap int
		for _, cmap := range f.cmaps {
			if f.skipReverseCmap(cmap) {
				continue
			}
			groupCap += len(cmap.groups) / 12
			if cmap.format4 != nil {
				groupCap += cmap.format4.segCount
				f4 := cmap.format4
				for i := range f4.segCount {
					end := binary.BigEndian.Uint16(f4.data[f4.endPos+i*2:])
					start := binary.BigEndian.Uint16(f4.data[f4.startPos+i*2:])
					if start == 0xFFFF && end == 0xFFFF {
						continue
					}
					rangeOffsetPos := f4.rangePos + i*2
					rangeOffset := binary.BigEndian.Uint16(f4.data[rangeOffsetPos:])
					if rangeOffset == 0 {
						continue
					}
					delta := binary.BigEndian.Uint16(f4.data[f4.deltaPos+i*2:])
					for c := uint32(start); c <= uint32(end); c++ {
						gidPos := rangeOffsetPos + int(rangeOffset) + int(c-uint32(start))*2
						if gidPos+2 > len(f4.data) {
							continue
						}
						glyph := binary.BigEndian.Uint16(f4.data[gidPos:])
						if glyph == 0 {
							continue
						}
						glyph = uint16(glyph + delta)
						if glyph == 0 {
							continue
						}
						char := rune(c)
						mapped := char
						if !f.hasUnicodeCmap && !f.hasSymbolCmap && cmap.isMacRoman() {
							if char < 0 || char > 0xFF {
								continue
							}
							if char >= 0x80 {
								mapped = charmap.Macintosh.DecodeByte(byte(char))
								if mapped == utf8.RuneError || !utf8.ValidRune(mapped) {
									continue
								}
							}
						}
						if !seen[mapped] && f.GlyphIndex(char) == glyph {
							f.reverse[glyph] = append(f.reverse[glyph], mapped)
							seen[mapped] = true
						}
					}
				}
			}
			for char, glyph := range cmap.mapping {
				if glyph == 0 {
					continue
				}
				mapped := char
				if !f.hasUnicodeCmap && !f.hasSymbolCmap && cmap.isMacRoman() {
					if char < 0 || char > 0xFF {
						continue
					}
					if char >= 0x80 {
						mapped = charmap.Macintosh.DecodeByte(byte(char))
						if mapped == utf8.RuneError || !utf8.ValidRune(mapped) {
							continue
						}
					}
				}
				if !seen[mapped] && f.GlyphIndex(char) == glyph {
					f.reverse[glyph] = append(f.reverse[glyph], mapped)
					seen[mapped] = true
				}
			}
		}
		if groupCap > 0 {
			groups := make([]sfntReverseGroup, 0, groupCap)
			for _, cmap := range f.cmaps {
				if f.skipReverseCmap(cmap) {
					continue
				}
				if cmap.format4 != nil {
					f4 := cmap.format4
					isMac := !f.hasUnicodeCmap && !f.hasSymbolCmap && cmap.isMacRoman()
					for i := range f4.segCount {
						end := binary.BigEndian.Uint16(f4.data[f4.endPos+i*2:])
						start := binary.BigEndian.Uint16(f4.data[f4.startPos+i*2:])
						if start == 0xFFFF && end == 0xFFFF {
							continue
						}
						if binary.BigEndian.Uint16(f4.data[f4.rangePos+i*2:]) != 0 {
							continue
						}
						delta := binary.BigEndian.Uint16(f4.data[f4.deltaPos+i*2:])
						if isMac {
							for c := uint32(start); c <= uint32(end) && c <= 0xFF; c++ {
								glyph := uint16(uint16(c) + delta)
								if glyph == 0 {
									continue
								}
								char := rune(c)
								mapped := char
								if char >= 0x80 {
									mapped = charmap.Macintosh.DecodeByte(byte(char))
									if mapped == utf8.RuneError || !utf8.ValidRune(mapped) {
										continue
									}
								}
								if !seen[mapped] && f.GlyphIndex(char) == glyph {
									f.reverse[glyph] = append(f.reverse[glyph], mapped)
									seen[mapped] = true
								}
							}
							continue
						}
						lo := uint32(uint16(start + delta))
						span := uint32(end - start)
						if lo+span < 0x10000 {
							sGID, sChar := lo, uint32(start)
							if sGID == 0 {
								if span == 0 {
									continue
								}
								sGID++
								sChar++
							}
							groups = append(groups, sfntReverseGroup{
								startGID:  uint16(sGID),
								endGID:    uint16(lo + span),
								startChar: sChar,
							})
						} else {
							firstLen := 0x10000 - lo
							if lo != 0 {
								groups = append(groups, sfntReverseGroup{
									startGID:  uint16(lo),
									endGID:    0xFFFF,
									startChar: uint32(start),
								})
							}
							rem := span + 1 - firstLen
							if rem > 1 {
								groups = append(groups, sfntReverseGroup{
									startGID:  1,
									endGID:    uint16(rem - 1),
									startChar: uint32(start) + firstLen + 1,
								})
							}
						}
					}
				}
				for offset := 0; offset+12 <= len(cmap.groups); offset += 12 {
					group := cmap.groups[offset:]
					first, last, glyph := binary.BigEndian.Uint32(group), binary.BigEndian.Uint32(group[4:]), binary.BigEndian.Uint32(group[8:])
					if first > last || first > utf8.MaxRune || glyph > 65535 {
						continue
					}
					lo := uint64(first)
					hi := min(uint64(last), uint64(first)+65535-uint64(glyph), uint64(utf8.MaxRune))
					if glyph == 0 {
						lo++
					}
					if lo > hi {
						continue
					}
					groups = append(groups, sfntReverseGroup{
						startGID:  uint16(uint64(glyph) + lo - uint64(first)),
						endGID:    uint16(uint64(glyph) + hi - uint64(first)),
						startChar: uint32(lo),
					})
				}
			}
			if len(groups) > 0 {
				slices.SortFunc(groups, func(a, b sfntReverseGroup) int {
					if a.startGID != b.startGID {
						return int(a.startGID) - int(b.startGID)
					}
					if a.endGID != b.endGID {
						return int(a.endGID) - int(b.endGID)
					}
					if a.startChar < b.startChar {
						return -1
					}
					if a.startChar > b.startChar {
						return 1
					}
					return 0
				})
				var maxEnd uint16
				for i := range groups {
					if groups[i].endGID > maxEnd {
						maxEnd = groups[i].endGID
					}
					groups[i].maxEndGID = maxEnd
				}
				f.reverseGroups = groups
			}
		}
		for _, chars := range f.reverse {
			slices.Sort(chars)
		}
		f.reverseReady.Store(true)
	})
	if gid == 0 {
		return nil
	}
	base := f.reverse[gid]
	if len(f.reverseGroups) == 0 {
		return slices.Clone(base)
	}
	groups := f.reverseGroups
	hi := sort.Search(len(groups), func(i int) bool { return groups[i].startGID > gid })
	var chars []rune
	if len(base) > 0 {
		chars = slices.Clone(base)
	}
	added := false
	for i := hi - 1; i >= 0 && groups[i].maxEndGID >= gid; i-- {
		if gid > groups[i].endGID {
			continue
		}
		char := rune(groups[i].startChar + uint32(gid-groups[i].startGID))
		if utf8.ValidRune(char) && f.GlyphIndex(char) == gid {
			chars = append(chars, char)
			added = true
		}
	}
	if added {
		slices.Sort(chars)
		return slices.Compact(chars)
	}
	return chars
}

// sideBearing 返回指定方向的字形边距
// 入参: gid 字形编号, vertical 是否读取顶部边距
// 返回: int16 边距
func (f *SFNT) sideBearing(gid uint16, vertical bool) int16 {
	data, count := f.Tables["hmtx"], f.horizontal
	if vertical {
		data, count = f.Tables["vmtx"], f.vertical
	}
	if count == 0 || gid >= f.count {
		return 0
	}
	offset := int(gid)*4 + 2
	if gid >= count {
		offset = int(count)*4 + int(gid-count)*2
	}
	return int16(binary.BigEndian.Uint16(data[offset:]))
}

// glyphDependencies 批量收集复合字形依赖，校验引用、记录长度和嵌套深度
// 入参: glyphs 字形编号
// 返回: []uint16 依赖字形, error 字形错误
func (f *SFNT) glyphDependencies(glyphs ...uint16) ([]uint16, error) {
	return f.glyphDependenciesWithReader(nil, glyphs...)
}

// glyphDependenciesWithReader 复用可选外部随机流按需递归收集复合字形依赖
// 入参: override 可选外部只读随机流, glyphs 字形编号
// 返回: []uint16 依赖字形, error 字形错误
func (f *SFNT) glyphDependenciesWithReader(override io.ReaderAt, glyphs ...uint16) ([]uint16, error) {
	heights, active := make(map[uint16]int), make(map[uint16]bool)
	var result []uint16
	var visit func(uint16) error
	visit = func(id uint16) error {
		if id >= f.count || active[id] || len(active) > 64 {
			return fmt.Errorf("invalid composite glyph reference")
		}
		if height := heights[id]; height != 0 {
			if len(active)+height > 65 {
				return fmt.Errorf("invalid composite glyph reference")
			}
			return nil
		}
		heights[id], active[id] = 1, true
		defer delete(active, id)
		data, err := f.trueTypeGlyphDataWithReader(id, override)
		if err != nil {
			return err
		}
		if len(data) == 0 {
			return nil
		}
		if len(data) < 10 {
			return fmt.Errorf("truncated glyph header")
		}
		if int16(binary.BigEndian.Uint16(data)) >= 0 {
			return nil
		}
		for pos := 10; ; {
			if len(data)-pos < 4 {
				return fmt.Errorf("truncated composite glyph")
			}
			flags, child := binary.BigEndian.Uint16(data[pos:]), binary.BigEndian.Uint16(data[pos+2:])
			pos += 6
			if flags&1 != 0 {
				pos += 2
			}
			switch flags & 0xc8 {
			case 8:
				pos += 2
			case 0x40:
				pos += 4
			case 0x80:
				pos += 8
			case 0:
			default:
				return fmt.Errorf("invalid composite transform")
			}
			if pos > len(data) {
				return fmt.Errorf("truncated composite transform")
			}
			if heights[child] == 0 {
				result = append(result, child)
			}
			if err := visit(child); err != nil {
				return err
			}
			heights[id] = max(heights[id], heights[child]+1)
			if flags&0x20 == 0 {
				break
			}
		}
		return nil
	}
	for _, id := range glyphs {
		if err := visit(id); err != nil {
			return nil, err
		}
	}
	return result, nil
}
