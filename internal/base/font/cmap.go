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
	"slices"
	"unicode/utf16"
	"unicode/utf8"
)

// maxExtendedCmapMappings 限制扩展cmap格式13允许展开的最大码点数，防止微小字体触发内存放大
const maxExtendedCmapMappings = 65536

// cmapSegment cmap表段结构，记录起止字符编码与压缩模式
type cmapSegment struct {
	start, end uint16
	delta      uint16
	useArray   bool
}

// cmapGroup 格式12连续字符映射区间组
type cmapGroup struct {
	startChar uint32
	endChar   uint32
	startGID  uint32
}

// normalizeCmap 转换扩展字符子表，保留各编码记录及原字形编号
// 入参: data 字符映射表
// 返回: []byte 等价字符映射表, error 子表错误
func normalizeCmap(data []byte) ([]byte, error) {
	if len(data) < 4 {
		return data, nil
	}
	count := int(binary.BigEndian.Uint16(data[2:]))
	if count > (len(data)-4)/8 {
		return nil, fmt.Errorf("invalid cmap encoding records")
	}
	var out []byte
	converted := make(map[uint32]uint32)
	for n := 0; n < count; n++ {
		record := 8 + 8*n
		offset := binary.BigEndian.Uint32(data[record:])
		if uint64(offset)+2 > uint64(len(data)) {
			return nil, fmt.Errorf("invalid cmap subtable offset")
		}
		format := binary.BigEndian.Uint16(data[offset:])
		if format != 2 && format != 8 && format != 10 && format != 13 {
			continue
		}
		if out == nil {
			out = bytes.Clone(data)
		}
		next, ok := converted[offset]
		if !ok {
			var mapping map[rune]uint16
			var err error
			language := uint32(0)
			if format == 2 {
				mapping, err = parseCmapFormat2(data[offset:])
				if err == nil {
					language = uint32(binary.BigEndian.Uint16(data[offset+4:]))
				}
			} else {
				mapping, err = parseCmapExtended(data[offset:])
				if err == nil {
					language = binary.BigEndian.Uint32(data[offset+8:])
				}
			}
			if err != nil {
				return nil, err
			}
			var subtable []byte
			codes, needFormat12 := sortedCmapCodes(mapping)
			if language > 65535 || needFormat12 {
				subtable = buildCmapFormat12Subtable(buildCmapFormat12Groups(mapping, codes, 0))
				binary.BigEndian.PutUint32(subtable[8:], language)
			} else {
				subtable, _ = tryBuildCmapFormat4Subtable(0, mapping, codes)
				binary.BigEndian.PutUint16(subtable[4:], uint16(language))
			}
			if uint64(len(out))+uint64(len(subtable)) > 1<<32-1 {
				return nil, fmt.Errorf("normalized cmap exceeds offset range")
			}
			next = uint32(len(out))
			converted[offset] = next
			out = append(out, subtable...)
		}
		binary.BigEndian.PutUint32(out[record:], next)
	}
	if out == nil {
		return data, nil
	}
	return out, nil
}

// PackedGlyphRune 获取包装字体字符
// 入参: gid 字形ID
// 返回: rune 包装字体字符
func PackedGlyphRune(gid uint16) rune {
	return 0xF0000 + rune(gid)
}

// ParseCmapMappings 解析cmap字符映射
// 入参: data cmap表数据
// 返回: map[rune]uint16 字符到字形映射
func ParseCmapMappings(data []byte) map[rune]uint16 {
	if len(data) < 4 {
		return nil
	}
	numTables := int(binary.BigEndian.Uint16(data[2:4]))
	result := make(map[rune]uint16)
	for i := 0; i < numTables; i++ {
		pos := 4 + i*8
		if pos+8 > len(data) {
			break
		}
		platformID := binary.BigEndian.Uint16(data[pos : pos+2])
		if platformID != 0 && platformID != 3 {
			continue
		}
		offset := uint64(binary.BigEndian.Uint32(data[pos+4 : pos+8]))
		if offset+2 > uint64(len(data)) {
			continue
		}
		switch binary.BigEndian.Uint16(data[offset : offset+2]) {
		case 0:
			parseCmapFormat0(data[offset:], result)
		case 4:
			parseCmapFormat4(data[offset:], result)
		case 6:
			parseCmapFormat6(data[offset:], result)
		case 12:
			parseCmapFormat12(data[offset:], result)
		case 2, 8, 10, 13:
			var mapping map[rune]uint16
			var err error
			if binary.BigEndian.Uint16(data[offset:]) == 2 {
				mapping, err = parseCmapFormat2(data[offset:])
			} else {
				mapping, err = parseCmapExtended(data[offset:])
			}
			if err == nil {
				for char, glyph := range mapping {
					result[char] = glyph
				}
			}
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// CmapHasOutOfRangeGlyph 无分配快速判断cmap表中是否存在越界字形编号
// 入参: data cmap表数据, count 字体总字形数
// 返回: bool 是否可能存在大于等于count的字形编号
func CmapHasOutOfRangeGlyph(data []byte, count uint16) bool {
	if len(data) < 4 {
		return false
	}
	numTables := int(binary.BigEndian.Uint16(data[2:4]))
	for i := range numTables {
		pos := 4 + i*8
		if pos+8 > len(data) {
			break
		}
		platformID := binary.BigEndian.Uint16(data[pos : pos+2])
		if platformID != 0 && platformID != 3 {
			continue
		}
		offset := uint64(binary.BigEndian.Uint32(data[pos+4 : pos+8]))
		if offset+2 > uint64(len(data)) {
			continue
		}
		sub := data[offset:]
		switch binary.BigEndian.Uint16(sub[0:2]) {
		case 0:
			if len(sub) >= 262 {
				for c := range 256 {
					if gid := uint16(sub[6+c]); gid != 0 && gid >= count {
						return true
					}
				}
			}
		case 4:
			if cmapFormat4HasOutOfRange(sub, count) {
				return true
			}
		case 6:
			if len(sub) >= 10 {
				entryCount := int(binary.BigEndian.Uint16(sub[8:10]))
				for j := 0; j < entryCount && 10+j*2+2 <= len(sub); j++ {
					if gid := binary.BigEndian.Uint16(sub[10+j*2:]); gid != 0 && gid >= count {
						return true
					}
				}
			}
		case 12:
			if len(sub) >= 16 {
				length := uint64(binary.BigEndian.Uint32(sub[4:8]))
				nGroups := uint64(binary.BigEndian.Uint32(sub[12:16]))
				if length >= 16 && length <= uint64(len(sub)) && nGroups <= (length-16)/12 {
					for j := uint64(0); j < nGroups; j++ {
						gPos := 16 + int(j)*12
						startChar := binary.BigEndian.Uint32(sub[gPos:])
						endChar := binary.BigEndian.Uint32(sub[gPos+4:])
						startGID := binary.BigEndian.Uint32(sub[gPos+8:])
						if startChar > endChar || startGID > 65535 || startChar > utf8.MaxRune {
							continue
						}
						last := min(uint64(endChar), uint64(startChar)+65535-uint64(startGID), uint64(utf8.MaxRune))
						if uint64(startGID)+last-uint64(startChar) < uint64(count) {
							continue
						}
						for c := uint64(startChar); c <= last; c++ {
							gid := uint64(startGID) + c - uint64(startChar)
							if gid != 0 && gid >= uint64(count) && utf8.ValidRune(rune(c)) {
								return true
							}
						}
					}
				}
			}
		case 2, 8, 10, 13:
			return true
		}
	}
	return false
}

// cmapFormat4HasOutOfRange 无分配检查Format4子表是否含越界字形编号
// 入参: data Format4子表数据, count 字体总字形数
// 返回: bool 是否存在大于等于count的非零字形编号
func cmapFormat4HasOutOfRange(data []byte, count uint16) bool {
	if len(data) < 16 {
		return false
	}
	length := int(binary.BigEndian.Uint16(data[2:4]))
	if length > len(data) {
		length = len(data)
	}
	segCount := int(binary.BigEndian.Uint16(data[6:8]) / 2)
	endPos := 14
	startPos := endPos + segCount*2 + 2
	deltaPos := startPos + segCount*2
	rangePos := deltaPos + segCount*2
	if rangePos+segCount*2 > length {
		return false
	}
	for i := 0; i < segCount; i++ {
		end := binary.BigEndian.Uint16(data[endPos+i*2:])
		start := binary.BigEndian.Uint16(data[startPos+i*2:])
		if start == 0xFFFF && end == 0xFFFF {
			continue
		}
		delta := int16(binary.BigEndian.Uint16(data[deltaPos+i*2:]))
		rangeOffsetPos := rangePos + i*2
		rangeOffset := binary.BigEndian.Uint16(data[rangeOffsetPos:])
		for c := start; c <= end; c++ {
			var gid uint16
			if rangeOffset == 0 {
				gid = uint16(int(c) + int(delta))
			} else {
				gidPos := rangeOffsetPos + int(rangeOffset) + int(c-start)*2
				if gidPos+2 > length {
					continue
				}
				gid = binary.BigEndian.Uint16(data[gidPos:])
				if gid != 0 {
					gid = uint16(int(gid) + int(delta))
				}
			}
			if gid != 0 && gid >= count {
				return true
			}
			if c == 0xFFFF {
				break
			}
		}
	}
	return false
}

// HasSFNTCmapMapping 快速判断独立SFNT数据是否包含非空的Unicode字符映射表
// 入参: data 字体数据
// 返回: bool 是否含有效非空映射
func HasSFNTCmapMapping(data []byte) bool {
	if len(data) < 12 || isBareCFFData(data) {
		return false
	}
	numTables := int(binary.BigEndian.Uint16(data[4:6]))
	if len(data) < 12+numTables*16 {
		return false
	}
	var cmapData []byte
	for i := range numTables {
		pos := 12 + i*16
		if data[pos] == 'c' && data[pos+1] == 'm' && data[pos+2] == 'a' && data[pos+3] == 'p' {
			off := uint64(binary.BigEndian.Uint32(data[pos+8 : pos+12]))
			length := uint64(binary.BigEndian.Uint32(data[pos+12 : pos+16]))
			if off+length > uint64(len(data)) {
				return false
			}
			cmapData = data[int(off) : int(off)+int(length)]
			break
		}
	}
	return hasCmapMapping(cmapData)
}

// hasCmapMapping 无分配检查cmap表是否存在至少一条有效的非零字形映射
// 入参: data cmap表数据
// 返回: bool 是否含非空映射
func hasCmapMapping(data []byte) bool {
	if len(data) < 4 {
		return false
	}
	numTables := int(binary.BigEndian.Uint16(data[2:4]))
	for i := range numTables {
		pos := 4 + i*8
		if pos+8 > len(data) {
			break
		}
		platformID := binary.BigEndian.Uint16(data[pos : pos+2])
		if platformID != 0 && platformID != 3 {
			continue
		}
		offset := uint64(binary.BigEndian.Uint32(data[pos+4 : pos+8]))
		if offset+2 > uint64(len(data)) {
			continue
		}
		sub := data[offset:]
		switch binary.BigEndian.Uint16(sub[0:2]) {
		case 0:
			if len(sub) >= 262 {
				for c := range 256 {
					if sub[6+c] != 0 {
						return true
					}
				}
			}
		case 4:
			if hasCmapFormat4Mapping(sub) {
				return true
			}
		case 6:
			if len(sub) >= 10 {
				entryCount := int(binary.BigEndian.Uint16(sub[8:10]))
				if len(sub) >= 10+entryCount*2 {
					for j := range entryCount {
						if binary.BigEndian.Uint16(sub[10+j*2:12+j*2]) != 0 {
							return true
						}
					}
				}
			}
		case 12:
			if len(sub) >= 16 {
				length := uint64(binary.BigEndian.Uint32(sub[4:8]))
				count := uint64(binary.BigEndian.Uint32(sub[12:16]))
				if length >= 16 && length <= uint64(len(sub)) && count <= (length-16)/12 {
					for j := range int(count) {
						off := 16 + j*12
						first := binary.BigEndian.Uint32(sub[off : off+4])
						last := binary.BigEndian.Uint32(sub[off+4 : off+8])
						glyph := binary.BigEndian.Uint32(sub[off+8 : off+12])
						if format12GroupValidCount(first, last, glyph) > 0 {
							return true
						}
					}
				}
			}
		case 2:
			if mapping, err := parseCmapFormat2(sub); err == nil && len(mapping) > 0 {
				return true
			}
		case 8, 10, 13:
			if mapping, err := parseCmapExtended(sub); err == nil && len(mapping) > 0 {
				return true
			}
		}
	}
	return false
}

// hasCmapFormat4Mapping 无分配判断Format4子表是否包含有效非零字形映射
// 入参: sub Format4子表数据
// 返回: bool 是否含非空映射
func hasCmapFormat4Mapping(sub []byte) bool {
	if len(sub) < 14 {
		return false
	}
	segCount := int(binary.BigEndian.Uint16(sub[6:8])) / 2
	endOff := 14
	startOff := endOff + segCount*2 + 2
	deltaOff := startOff + segCount*2
	rangeOff := deltaOff + segCount*2
	if len(sub) < rangeOff+segCount*2 {
		return false
	}
	for i := range segCount {
		end := binary.BigEndian.Uint16(sub[endOff+i*2 : endOff+i*2+2])
		start := binary.BigEndian.Uint16(sub[startOff+i*2 : startOff+i*2+2])
		if start == 0xFFFF && end == 0xFFFF || start > end {
			continue
		}
		delta := binary.BigEndian.Uint16(sub[deltaOff+i*2 : deltaOff+i*2+2])
		ro := binary.BigEndian.Uint16(sub[rangeOff+i*2 : rangeOff+i*2+2])
		for c := uint32(start); c <= uint32(end); c++ {
			if c >= 0xD800 && c <= 0xDFFF {
				continue
			}
			var gid uint16
			if ro == 0 {
				gid = uint16(c) + delta
			} else {
				addr := rangeOff + i*2 + int(ro) + int(c-uint32(start))*2
				if addr+2 > len(sub) {
					break
				}
				gid = binary.BigEndian.Uint16(sub[addr : addr+2])
				if gid != 0 {
					gid += delta
				}
			}
			if gid != 0 {
				return true
			}
		}
	}
	return false
}

// ReverseCmap 从OpenType cmap表构建字形编号到Unicode码点的反查表
// 入参: data cmap表数据
// 返回: map[uint16]rune 字形编号到Unicode字符的映射
func ReverseCmap(data []byte) map[uint16]rune {
	result := make(map[uint16]rune)
	if len(data) < 4 {
		return result
	}
	numTables := int(binary.BigEndian.Uint16(data[2:4]))
	if numTables > (len(data)-4)/8 {
		return result
	}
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
				idDelta := int32(int16(binary.BigEndian.Uint16(sub[deltaOff+s*2:])))
				idRangeOffset := uint64(binary.BigEndian.Uint16(sub[rangeOff+s*2:]))
				for code := startCode; code <= endCode; code++ {
					var gid uint16
					if idRangeOffset == 0 {
						gid = uint16((int32(code) + idDelta) & 0xFFFF)
					} else {
						pos := uint64(rangeOff) + uint64(s)*2 + idRangeOffset + uint64(code-startCode)*2
						if pos+2 > uint64(len(sub)) {
							continue
						}
						raw := binary.BigEndian.Uint16(sub[int(pos):])
						if raw != 0 {
							gid = uint16((int32(raw) + idDelta) & 0xFFFF)
						}
					}
					if gid != 0 && utf8.ValidRune(rune(code)) {
						if _, exists := result[gid]; !exists {
							result[gid] = rune(code)
						}
					}
				}
			}
		case 12:
			if len(sub) < 16 {
				continue
			}
			numGroups := uint64(binary.BigEndian.Uint32(sub[12:16]))
			if numGroups > uint64(len(sub)-16)/12 {
				continue
			}
			for g := uint64(0); g < numGroups; g++ {
				group := sub[16+int(g)*12:]
				startChar := binary.BigEndian.Uint32(group[0:4])
				endChar := binary.BigEndian.Uint32(group[4:8])
				startGID := binary.BigEndian.Uint32(group[8:12])
				if endChar < startChar || startChar > utf8.MaxRune {
					continue
				}
				limit := min(endChar, uint32(utf8.MaxRune))
				if limit-startChar > 65535 {
					limit = startChar + 65535
				}
				for code := startChar; code <= limit; code++ {
					gid := uint64(startGID) + uint64(code-startChar)
					if gid > 0 && gid <= 0xFFFF && utf8.ValidRune(rune(code)) {
						if _, exists := result[uint16(gid)]; !exists {
							result[uint16(gid)] = rune(code)
						}
					}
				}
			}
		}
	}
	return result
}

// AddPackedGlyphMapping 添加字形ID私有映射
// 入参: mapping 字符映射, numGlyphs 字形数量
func AddPackedGlyphMapping(mapping map[rune]uint16, numGlyphs uint16) {
	for i := uint16(0); i < numGlyphs; i++ {
		mapping[PackedGlyphRune(i)] = i
	}
}

// BuildCmapTable 构建格式4或格式12字符映射，需格式12且含BMP码点时同步输出双子表
// 入参: numGlyphs 字形数量, mapping 字符映射
// 返回: []byte cmap表数据
func BuildCmapTable(numGlyphs uint16, mapping map[rune]uint16) []byte {
	format4, format12 := buildCmapSubtables(numGlyphs, mapping)
	return assembleCmapTable(format4, format12, nil)
}

// parseCmapExtended 读取混合字符、扩展数组及常量分组，限制到有效Unicode范围
// 入参: data 格式8、10或13子表
// 返回: map[rune]uint16 独立字符映射, error 结构或映射错误
func parseCmapExtended(data []byte) (map[rune]uint16, error) {
	if len(data) < 12 {
		return nil, fmt.Errorf("truncated extended cmap")
	}
	length := uint64(binary.BigEndian.Uint32(data[4:]))
	if length < 12 || length > uint64(len(data)) {
		return nil, fmt.Errorf("invalid extended cmap length")
	}
	data = data[:int(length)]
	format := binary.BigEndian.Uint16(data)
	result := make(map[rune]uint16)
	add := func(code uint32, glyph uint16) error {
		char := rune(code)
		if code > utf8.MaxRune {
			high, low := rune(code>>16), rune(code&65535)
			if format != 8 || high < 0xd800 || high > 0xdbff || low < 0xdc00 || low > 0xdfff {
				return fmt.Errorf("invalid extended cmap character")
			}
			char = utf16.DecodeRune(high, low)
		}
		if glyph != 0 && utf8.ValidRune(char) {
			if previous, exists := result[char]; exists && previous != glyph {
				return fmt.Errorf("ambiguous extended cmap character")
			}
			result[char] = glyph
		}
		return nil
	}
	if format == 10 {
		if len(data) < 20 {
			return nil, fmt.Errorf("truncated cmap format 10")
		}
		first, count := uint64(binary.BigEndian.Uint32(data[12:])), uint64(binary.BigEndian.Uint32(data[16:]))
		if count > uint64((len(data)-20)/2) || first+count > utf8.MaxRune+1 {
			return nil, fmt.Errorf("invalid cmap format 10 range")
		}
		for index := uint64(0); index < count; index++ {
			if err := add(uint32(first+index), binary.BigEndian.Uint16(data[20+int(index)*2:])); err != nil {
				return nil, err
			}
		}
		return result, nil
	}
	offset := 16
	if format == 8 {
		offset = 8208
	} else if format != 13 {
		return nil, fmt.Errorf("invalid extended cmap format %d", format)
	}
	if len(data) < offset {
		return nil, fmt.Errorf("truncated cmap format %d", format)
	}
	count := uint64(binary.BigEndian.Uint32(data[offset-4:]))
	if count > uint64((len(data)-offset)/12) {
		return nil, fmt.Errorf("invalid extended cmap group count")
	}
	var previous uint32
	var mapped uint64
	for index := uint64(0); index < count; index++ {
		group := data[offset+int(index)*12:]
		first, last, glyph := binary.BigEndian.Uint32(group), binary.BigEndian.Uint32(group[4:]), uint64(binary.BigEndian.Uint32(group[8:]))
		if first > last || index != 0 && first <= previous {
			return nil, fmt.Errorf("invalid extended cmap group order")
		}
		previous = last
		span := uint64(last) - uint64(first) + 1
		if format == 13 && (span > maxExtendedCmapMappings || mapped > maxExtendedCmapMappings-span) {
			return nil, fmt.Errorf("extended cmap format 13 mapping count exceeds limit")
		}
		mapped += span
		endGlyph := glyph
		if format == 8 {
			endGlyph += uint64(last) - uint64(first)
			if first <= 65535 && last > 65535 {
				return nil, fmt.Errorf("mixed cmap character range")
			}
			if last > utf8.MaxRune && (first>>16 != last>>16 || first>>16 < 0xd800 || last>>16 > 0xdbff || first&65535 < 0xdc00 || last&65535 > 0xdfff) {
				return nil, fmt.Errorf("invalid UTF-16 cmap group")
			}
		} else if last > utf8.MaxRune {
			return nil, fmt.Errorf("invalid cmap Unicode range")
		}
		if endGlyph > 65535 {
			return nil, fmt.Errorf("extended cmap glyph index overflow")
		}
		for code := uint64(first); code <= uint64(last); code++ {
			if format == 8 {
				word := code
				if code > 65535 {
					word >>= 16
				}
				if (data[12+word/8]&(1<<(7-word%8)) != 0) != (code > 65535) {
					return nil, fmt.Errorf("invalid cmap character width")
				}
			}
			id := glyph
			if format == 8 {
				id += code - uint64(first)
			}
			if err := add(uint32(code), uint16(id)); err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

// parseCmapFormat2 解析混合单字节与双字节字符的子头映射
// 入参: data format 2子表
// 返回: map[rune]uint16 编码值到字形编号, error 子头或字形数组越界
func parseCmapFormat2(data []byte) (map[rune]uint16, error) {
	if len(data) < 526 {
		return nil, fmt.Errorf("truncated cmap format 2")
	}
	length := int(binary.BigEndian.Uint16(data[2:]))
	if length < 526 || length > len(data) {
		return nil, fmt.Errorf("invalid cmap format 2 length")
	}
	data = data[:length]
	maxKey := 0
	for n := 0; n < 256; n++ {
		key := int(binary.BigEndian.Uint16(data[6+2*n:]))
		if key%8 != 0 || 518+key+8 > len(data) {
			return nil, fmt.Errorf("invalid cmap format 2 subheader")
		}
		maxKey = max(maxKey, key)
	}
	mapping := make(map[rune]uint16)
	for high := 0; high < 256; high++ {
		key := 0
		if high != 0 {
			key = int(binary.BigEndian.Uint16(data[6+2*high:]))
			if key == 0 {
				continue
			}
		}
		pos := 518 + key
		first, count := int(binary.BigEndian.Uint16(data[pos:])), int(binary.BigEndian.Uint16(data[pos+2:]))
		delta := binary.BigEndian.Uint16(data[pos+4:])
		start := pos + 6 + int(binary.BigEndian.Uint16(data[pos+6:]))
		if first+count > 256 || count > 0 && (start < 526+maxKey || start+count*2 > len(data)) {
			return nil, fmt.Errorf("invalid cmap format 2 glyph array")
		}
		for n := 0; n < count; n++ {
			low := first + n
			if high == 0 && binary.BigEndian.Uint16(data[6+2*low:]) != 0 {
				continue
			}
			glyph := binary.BigEndian.Uint16(data[start+2*n:])
			if glyph != 0 {
				mapping[rune(high*256+low)] = glyph + delta
			}
		}
	}
	return mapping, nil
}

// parseCmapFormat0 解析cmap format 0
// 入参: data 子表数据, result 字符映射
func parseCmapFormat0(data []byte, result map[rune]uint16) {
	if len(data) < 262 {
		return
	}
	for i := 0; i < 256; i++ {
		gid := uint16(data[6+i])
		if gid != 0 {
			result[rune(i)] = gid
		}
	}
}

// parseCmapFormat4 解析cmap format 4
// 入参: data 子表数据, result 字符映射
func parseCmapFormat4(data []byte, result map[rune]uint16) {
	if len(data) < 16 {
		return
	}
	length := int(binary.BigEndian.Uint16(data[2:4]))
	if length > len(data) {
		length = len(data)
	}
	segCount := int(binary.BigEndian.Uint16(data[6:8]) / 2)
	endPos := 14
	startPos := endPos + segCount*2 + 2
	deltaPos := startPos + segCount*2
	rangePos := deltaPos + segCount*2
	if rangePos+segCount*2 > length {
		return
	}
	for i := 0; i < segCount; i++ {
		end := binary.BigEndian.Uint16(data[endPos+i*2:])
		start := binary.BigEndian.Uint16(data[startPos+i*2:])
		delta := int16(binary.BigEndian.Uint16(data[deltaPos+i*2:]))
		rangeOffsetPos := rangePos + i*2
		rangeOffset := binary.BigEndian.Uint16(data[rangeOffsetPos:])
		if start == 0xFFFF && end == 0xFFFF {
			continue
		}
		for c := start; c <= end; c++ {
			var gid uint16
			if rangeOffset == 0 {
				gid = uint16(int(c) + int(delta))
			} else {
				gidPos := rangeOffsetPos + int(rangeOffset) + int(c-start)*2
				if gidPos+2 > length {
					continue
				}
				gid = binary.BigEndian.Uint16(data[gidPos:])
				if gid != 0 {
					gid = uint16(int(gid) + int(delta))
				}
			}
			if gid != 0 {
				result[rune(c)] = gid
			}
			if c == 0xFFFF {
				break
			}
		}
	}
}

// parseCmapFormat6 解析cmap format 6
// 入参: data 子表数据, result 字符映射
func parseCmapFormat6(data []byte, result map[rune]uint16) {
	if len(data) < 10 {
		return
	}
	firstCode := int(binary.BigEndian.Uint16(data[6:8]))
	entryCount := int(binary.BigEndian.Uint16(data[8:10]))
	for i := 0; i < entryCount && 10+i*2+2 <= len(data); i++ {
		gid := binary.BigEndian.Uint16(data[10+i*2:])
		if gid != 0 {
			result[rune(firstCode+i)] = gid
		}
	}
}

// parseCmapFormat12 解析cmap format 12
// 入参: data 子表数据, result 字符映射
func parseCmapFormat12(data []byte, result map[rune]uint16) {
	if len(data) < 16 {
		return
	}
	length := uint64(binary.BigEndian.Uint32(data[4:8]))
	if length < 16 || length > uint64(len(data)) {
		return
	}
	nGroups := uint64(binary.BigEndian.Uint32(data[12:16]))
	if nGroups > (length-16)/12 {
		return
	}
	for i := uint64(0); i < nGroups; i++ {
		pos := 16 + int(i)*12
		startChar := binary.BigEndian.Uint32(data[pos:])
		endChar := binary.BigEndian.Uint32(data[pos+4:])
		startGID := binary.BigEndian.Uint32(data[pos+8:])
		if startChar > endChar || startGID > 65535 || startChar > utf8.MaxRune {
			continue
		}
		last := min(uint64(endChar), uint64(startChar)+65535-uint64(startGID), uint64(utf8.MaxRune))
		for c := uint64(startChar); c <= last; c++ {
			gid := uint64(startGID) + c - uint64(startChar)
			if gid != 0 && utf8.ValidRune(rune(c)) {
				result[rune(c)] = uint16(gid)
			}
		}
	}
}

// sortedCmapCodes 单次提取有效码点并排序，同时判断是否需要格式12子表
// 入参: mapping 字符到字形的映射
// 返回: []rune 升序码点切片, bool 是否需要构建format 12子表
func sortedCmapCodes(mapping map[rune]uint16) ([]rune, bool) {
	if len(mapping) == 0 {
		return nil, false
	}
	codes := make([]rune, 0, len(mapping))
	needFormat12 := false
	for r, gid := range mapping {
		if !utf8.ValidRune(r) || gid == 0 {
			continue
		}
		if r >= 0xFFFF {
			needFormat12 = true
		}
		codes = append(codes, r)
	}
	slices.Sort(codes)
	if !needFormat12 && len(codes) > 0 {
		segs, glyphCount := buildCmapFormat4Segments(mapping, codes)
		if 16+len(segs)*8+glyphCount*2 > 0xFFFF {
			needFormat12 = true
		}
	}
	return codes, needFormat12
}

// buildCmapSubtables 按码点范围和容量构建格式4与格式12子表
// 入参: numGlyphs 字形数量, mapping 字符映射
// 返回: []byte 格式4子表, []byte 格式12子表
func buildCmapSubtables(numGlyphs uint16, mapping map[rune]uint16) ([]byte, []byte) {
	if mapping == nil {
		sub4, _ := tryBuildCmapFormat4Subtable(numGlyphs, nil, nil)
		return sub4, nil
	}
	codes, needFormat12 := sortedCmapCodes(mapping)
	if !needFormat12 {
		if sub4, ok := tryBuildCmapFormat4Subtable(numGlyphs, mapping, codes); ok {
			return sub4, nil
		}
	}
	format12 := buildCmapFormat12Subtable(buildCmapFormat12Groups(mapping, codes, 0))
	var format4 []byte
	bmpEnd := len(codes)
	for i, r := range codes {
		if r >= 0xFFFF {
			bmpEnd = i
			break
		}
	}
	if bmpEnd > 0 {
		if sub4, ok := tryBuildCmapFormat4Subtable(numGlyphs, mapping, codes[:bmpEnd]); ok {
			format4 = sub4
		}
	}
	return format4, format12
}

// assembleCmapTable 按平台与编码升序组装完整cmap表，共享同内容子表偏移
// 入参: format4 格式4子表, format12 格式12子表, format14 格式14变体子表
// 返回: []byte 完整cmap表数据
func assembleCmapTable(format4, format12, format14 []byte) []byte {
	numTables := 0
	if len(format4) > 0 {
		numTables += 2
	}
	if len(format12) > 0 {
		numTables += 2
	}
	if len(format14) > 0 {
		numTables++
	}
	headerLen := 4 + numTables*8
	off4 := uint32(headerLen)
	cur := off4 + uint32(len(format4))
	off12 := cur
	cur += uint32(len(format12))
	off14 := cur
	cur += uint32(len(format14))
	out := make([]byte, headerLen, int(cur))
	binary.BigEndian.PutUint16(out[2:], uint16(numTables))
	pos := 4
	writeRecord := func(platform, encoding uint16, offset uint32) {
		binary.BigEndian.PutUint16(out[pos:], platform)
		binary.BigEndian.PutUint16(out[pos+2:], encoding)
		binary.BigEndian.PutUint32(out[pos+4:], offset)
		pos += 8
	}
	if len(format4) > 0 {
		writeRecord(0, 3, off4)
	}
	if len(format12) > 0 {
		writeRecord(0, 4, off12)
	}
	if len(format14) > 0 {
		writeRecord(0, 5, off14)
	}
	if len(format4) > 0 {
		writeRecord(3, 1, off4)
	}
	if len(format12) > 0 {
		writeRecord(3, 10, off12)
	}
	out = append(out, format4...)
	out = append(out, format12...)
	return append(out, format14...)
}

// buildSymbolCmapTable 构建Windows符号字体(3, 0)格式4字符映射表
// 入参: numGlyphs 字形数量, mapping 符号字符映射
// 返回: []byte cmap表数据
func buildSymbolCmapTable(numGlyphs uint16, mapping map[rune]uint16) []byte {
	var codes []rune
	if mapping != nil {
		codes = make([]rune, 0, len(mapping))
		for r, gid := range mapping {
			if r >= 0 && r < 0xFFFF && utf8.ValidRune(r) && gid != 0 {
				codes = append(codes, r)
			}
		}
		slices.Sort(codes)
	}
	sub, ok := tryBuildCmapFormat4Subtable(numGlyphs, mapping, codes)
	if !ok {
		sub, _ = tryBuildCmapFormat4Subtable(0, map[rune]uint16{}, nil)
	}
	out := make([]byte, 12+len(sub))
	binary.BigEndian.PutUint16(out[2:], 1)
	binary.BigEndian.PutUint16(out[4:], 3)
	binary.BigEndian.PutUint16(out[6:], 0)
	binary.BigEndian.PutUint32(out[8:], 12)
	copy(out[12:], sub)
	return out
}

// buildCmapFormat4Segments 对已排序BMP码点按idDelta与字形数组混合压缩分段
// 入参: mapping 字符映射, codes 已排序BMP码点
// 返回: []cmapSegment 含终结段的有序分段, int 字形数组元素数
func buildCmapFormat4Segments(mapping map[rune]uint16, codes []rune) ([]cmapSegment, int) {
	var segs []cmapSegment
	glyphCount := 0
	var runs []cmapSegment
	flushShortRuns := func(items []cmapSegment) {
		if len(items) == 0 {
			return
		}
		totalChars := int(items[len(items)-1].end) - int(items[0].start) + 1
		if 8*len(items) <= 8+2*totalChars {
			segs = append(segs, items...)
			return
		}
		segs = append(segs, cmapSegment{start: items[0].start, end: items[len(items)-1].end, useArray: true})
		glyphCount += totalChars
	}
	for i := 0; i < len(codes); {
		blockEnd := i + 1
		for blockEnd < len(codes) && codes[blockEnd] == codes[blockEnd-1]+1 {
			blockEnd++
		}
		runs = runs[:0]
		for j := i; j < blockEnd; {
			start := uint16(codes[j])
			delta := mapping[codes[j]] - start
			end := start
			j++
			for j < blockEnd {
				curr := uint16(codes[j])
				if mapping[codes[j]]-curr != delta {
					break
				}
				end = curr
				j++
			}
			runs = append(runs, cmapSegment{start: start, end: end, delta: delta})
		}
		if len(runs) == 1 {
			segs = append(segs, runs[0])
		} else {
			shortStart := 0
			for idx, r := range runs {
				runLen := int(r.end) - int(r.start) + 1
				isAnchor := runLen >= 8 || (idx == 0 || idx == len(runs)-1) && runLen >= 4
				if isAnchor {
					flushShortRuns(runs[shortStart:idx])
					segs = append(segs, r)
					shortStart = idx + 1
				}
			}
			flushShortRuns(runs[shortStart:])
		}
		i = blockEnd
	}
	segs = append(segs, cmapSegment{start: 0xFFFF, end: 0xFFFF, delta: 1})
	return segs, glyphCount
}

// tryBuildCmapFormat4Subtable 尝试将BMP码点编码为单个格式4子表
// 入参: numGlyphs 字形数量, mapping 字符映射, codes 已排序BMP码点
// 返回: []byte 格式4子表数据, bool 是否在格式4容量上限内
func tryBuildCmapFormat4Subtable(numGlyphs uint16, mapping map[rune]uint16, codes []rune) ([]byte, bool) {
	var segs []cmapSegment
	glyphCount := 0
	if mapping == nil {
		if numGlyphs > 0 {
			segs = append(segs, cmapSegment{start: 0, end: numGlyphs - 1})
		}
		segs = append(segs, cmapSegment{start: 0xFFFF, end: 0xFFFF, delta: 1})
	} else {
		segs, glyphCount = buildCmapFormat4Segments(mapping, codes)
	}
	if 16+len(segs)*8+glyphCount*2 > 0xFFFF {
		return nil, false
	}
	return buildCmapFormat4SubtableFromSegments(segs, glyphCount, mapping), true
}

// buildCmapFormat4SubtableFromSegments 按已计算分段序列化格式4子表
// 入参: segs 含终结段的有序分段, glyphCount 字形数组元素数, mapping 字符映射
// 返回: []byte 格式4子表数据
func buildCmapFormat4SubtableFromSegments(segs []cmapSegment, glyphCount int, mapping map[rune]uint16) []byte {
	segCount := len(segs)
	searchRange := uint16(1)
	entrySelector := uint16(0)
	for int(searchRange)*2 <= segCount {
		searchRange *= 2
		entrySelector++
	}
	searchRange *= 2
	rangeShift := uint16(segCount*2) - searchRange
	subLen := 16 + segCount*8 + glyphCount*2
	sub := make([]byte, subLen)
	binary.BigEndian.PutUint16(sub, 4)
	binary.BigEndian.PutUint16(sub[2:], uint16(subLen))
	binary.BigEndian.PutUint16(sub[6:], uint16(segCount*2))
	binary.BigEndian.PutUint16(sub[8:], searchRange)
	binary.BigEndian.PutUint16(sub[10:], entrySelector)
	binary.BigEndian.PutUint16(sub[12:], rangeShift)
	endPos := 14
	startPos := 16 + segCount*2
	deltaPos := 16 + segCount*4
	rangePos := 16 + segCount*6
	glyphPos := 16 + segCount*8
	glyphIdx := 0
	for idx, s := range segs {
		binary.BigEndian.PutUint16(sub[endPos+idx*2:], s.end)
		binary.BigEndian.PutUint16(sub[startPos+idx*2:], s.start)
		if !s.useArray {
			binary.BigEndian.PutUint16(sub[deltaPos+idx*2:], s.delta)
			continue
		}
		offset := (segCount-idx)*2 + glyphIdx*2
		binary.BigEndian.PutUint16(sub[rangePos+idx*2:], uint16(offset))
		for c := int(s.start); c <= int(s.end); c++ {
			binary.BigEndian.PutUint16(sub[glyphPos+glyphIdx*2:], mapping[rune(c)])
			glyphIdx++
		}
	}
	return sub
}

// buildPackedCmapTable 将显式字符映射与字形私有区区间合并编码为cmap表
// 入参: numGlyphs 字形数量, mapping 显式字符映射
// 返回: []byte cmap表数据
func buildPackedCmapTable(numGlyphs uint16, mapping map[rune]uint16) []byte {
	if numGlyphs <= 1 {
		if numGlyphs == 1 && mapping[0xF0000] != 0 {
			cloned := make(map[rune]uint16, len(mapping))
			for r, gid := range mapping {
				if r != 0xF0000 {
					cloned[r] = gid
				}
			}
			return BuildCmapTable(numGlyphs, cloned)
		}
		return BuildCmapTable(numGlyphs, mapping)
	}
	packEnd := rune(0xF0000) + rune(numGlyphs-1)
	codes := make([]rune, 0, len(mapping))
	for r, gid := range mapping {
		if utf8.ValidRune(r) && gid != 0 && (r < 0xF0000 || r > packEnd) {
			codes = append(codes, r)
		}
	}
	slices.Sort(codes)
	return encodeCmapFormat12(mapping, codes, numGlyphs-1)
}

// encodeCmapFormat12 合并已排序显式映射与私有区连续映射区间组并编码，含BMP码点时同步输出格式4子表
// 入参: mapping 显式字符映射, codes 升序显式码点, maxPackedGID 最大私有映射字形ID
// 返回: []byte cmap表数据
func encodeCmapFormat12(mapping map[rune]uint16, codes []rune, maxPackedGID uint16) []byte {
	format12 := buildCmapFormat12Subtable(buildCmapFormat12Groups(mapping, codes, maxPackedGID))
	var format4 []byte
	bmpEnd := len(codes)
	for i, r := range codes {
		if r >= 0xFFFF {
			bmpEnd = i
			break
		}
	}
	if bmpEnd > 0 {
		if sub4, ok := tryBuildCmapFormat4Subtable(0, mapping, codes[:bmpEnd]); ok {
			format4 = sub4
		}
	}
	return assembleCmapTable(format4, format12, nil)
}

// buildCmapFormat12Groups 合并已排序显式映射与私有区连续映射为格式12区间组
// 入参: mapping 显式字符映射, codes 升序显式码点, maxPackedGID 最大私有映射字形ID
// 返回: []cmapGroup 有序区间组
func buildCmapFormat12Groups(mapping map[rune]uint16, codes []rune, maxPackedGID uint16) []cmapGroup {
	packCur := uint32(0xF0001)
	packEnd := uint32(0xF0000) + uint32(maxPackedGID)
	if maxPackedGID == 0 {
		packCur = 1
		packEnd = 0
	}
	var groups []cmapGroup
	for i := 0; i < len(codes); {
		startChar := uint32(codes[i])
		if maxPackedGID > 0 && startChar == 0xF0000 {
			i++
			continue
		}
		if packCur <= packEnd && startChar >= packCur {
			groups = appendCmapGroup(groups, packCur, packEnd, packCur-0xF0000)
			packCur = packEnd + 1
		}
		if maxPackedGID > 0 && startChar >= 0xF0001 && startChar <= packEnd {
			i++
			continue
		}
		startGID := uint32(mapping[codes[i]])
		endChar := startChar
		prevGID := startGID
		i++
		for i < len(codes) {
			nextChar := uint32(codes[i])
			if maxPackedGID > 0 && nextChar >= 0xF0000 && nextChar <= packEnd {
				break
			}
			nextGID := uint32(mapping[codes[i]])
			if nextChar != endChar+1 || nextGID != prevGID+1 {
				break
			}
			endChar = nextChar
			prevGID = nextGID
			i++
		}
		groups = appendCmapGroup(groups, startChar, endChar, startGID)
	}
	if packCur <= packEnd {
		groups = appendCmapGroup(groups, packCur, packEnd, packCur-0xF0000)
	}
	return groups
}

// appendCmapGroup 追加或合并连续递增的Format 12映射区间组
// 入参: groups 已有区间组, startChar 起始码点, endChar 结束码点, startGID 起始字形ID
// 返回: []cmapGroup 更新后的区间组
func appendCmapGroup(groups []cmapGroup, startChar, endChar, startGID uint32) []cmapGroup {
	if n := len(groups); n > 0 {
		last := &groups[n-1]
		if last.endChar+1 == startChar && last.startGID+(last.endChar-last.startChar)+1 == startGID {
			last.endChar = endChar
			return groups
		}
	}
	return append(groups, cmapGroup{startChar: startChar, endChar: endChar, startGID: startGID})
}

// buildCmapFormat12Subtable 将区间组编码为单个格式12子表
// 入参: groups 有序区间组
// 返回: []byte 格式12子表数据
func buildCmapFormat12Subtable(groups []cmapGroup) []byte {
	sub := make([]byte, 16+12*len(groups))
	binary.BigEndian.PutUint16(sub, 12)
	binary.BigEndian.PutUint32(sub[4:], uint32(len(sub)))
	binary.BigEndian.PutUint32(sub[12:], uint32(len(groups)))
	for index, group := range groups {
		position := 16 + 12*index
		binary.BigEndian.PutUint32(sub[position:], group.startChar)
		binary.BigEndian.PutUint32(sub[position+4:], group.endChar)
		binary.BigEndian.PutUint32(sub[position+8:], group.startGID)
	}
	return sub
}
