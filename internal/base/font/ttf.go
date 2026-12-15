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
	"cmp"
	"encoding/binary"
	"slices"
)

// kernPair 保存kern格式0字偶距对的键值与调整值
type kernPair struct {
	key   uint32
	value uint16
}

// NormalizeKern 校验并修复kern表子表计数与格式0对表结构，无效表返回nil
// 入参: data 原始kern表数据, numGlyphs 字形总数
// 返回: []byte 规范化kern表数据, bool 是否发生修改或移除
func NormalizeKern(data []byte, numGlyphs uint16) ([]byte, bool) {
	if len(data) == 0 {
		return nil, false
	}
	if len(data) < 4 {
		return nil, true
	}
	if binary.BigEndian.Uint32(data[0:4]) == 0x00010000 {
		return normalizeAppleKern(data)
	}
	if binary.BigEndian.Uint16(data[0:2]) != 0 {
		return nil, true
	}
	declared := int(binary.BigEndian.Uint16(data[2:4]))
	if declared == 0 {
		return nil, true
	}
	var subtables [][]byte
	offset := 4
	rewrote := false
	for i := 0; i < declared; i++ {
		if offset+6 > len(data) {
			rewrote = true
			break
		}
		subVersion := binary.BigEndian.Uint16(data[offset : offset+2])
		subLen := int(binary.BigEndian.Uint16(data[offset+2 : offset+4]))
		coverage := binary.BigEndian.Uint16(data[offset+4 : offset+6])
		if subVersion != 0 || subLen < 6 || offset+subLen > len(data) {
			rewrote = true
			break
		}
		sub := data[offset : offset+subLen]
		offset += subLen
		if coverage>>8 == 0 {
			norm, changed, ok := normalizeKernFormat0(sub, coverage, numGlyphs)
			if !ok {
				rewrote = true
				continue
			}
			if changed {
				rewrote = true
			}
			subtables = append(subtables, norm)
			continue
		}
		subtables = append(subtables, sub)
	}
	if offset != len(data) {
		rewrote = true
	}
	if len(subtables) == 0 {
		return nil, true
	}
	if !rewrote {
		return data, false
	}
	total := 4
	for _, sub := range subtables {
		total += len(sub)
	}
	out := make([]byte, 4, total)
	binary.BigEndian.PutUint16(out[2:4], uint16(len(subtables)))
	for _, sub := range subtables {
		out = append(out, sub...)
	}
	return out, true
}

// NormalizeOS2 去除已知版本OS/2表的冗余零尾部，保留所有标准字段
// 入参: data 原始表数据
// 返回: []byte 规范化表数据，未知版本、截断或非零尾部保持原样
func NormalizeOS2(data []byte) []byte {
	if len(data) < 2 {
		return data
	}
	var size int
	switch binary.BigEndian.Uint16(data) {
	case 0:
		size = 78
	case 1:
		size = 86
	case 2, 3, 4:
		size = 96
	case 5:
		size = 100
	default:
		return data
	}
	if len(data) <= size {
		return data
	}
	for _, value := range data[size:] {
		if value != 0 {
			return data
		}
	}
	return data[:size]
}

// fixTrueType 尝试修复TrueType/OpenType字体数据
// 入参: data 原始字体数据, fixCmap 是否修复cmap, fixName 是否修复name
// 返回: bool 是否修复, []byte 修复后数据, map[rune]uint16 字符映射, bool 是否缺失cmap, error 错误信息
func fixTrueType(data []byte, fixCmap, fixName bool) (bool, []byte, map[rune]uint16, bool, error) {
	return fixTrueTypeMode(data, fixCmap, false, fixName)
}

// fixTrueTypeMode 按需修复TrueType/OpenType字体表，repairMissingCmap仅在缺失可用cmap时补建标准cmap
// 入参: data 原始字体数据, fixCmap 是否强制重建含私用区cmap, repairMissingCmap 缺失cmap时是否补建标准cmap, fixName 是否修复name
// 返回: bool 是否修复, []byte 修复后数据, map[rune]uint16 字符映射, bool 是否缺失cmap, error 错误信息
func fixTrueTypeMode(data []byte, fixCmap, repairMissingCmap, fixName bool) (bool, []byte, map[rune]uint16, bool, error) {
	original := data
	data, err := DefaultCFF2Font(data)
	if err != nil {
		return false, original, nil, false, err
	}
	if len(data) < 12 {
		return false, data, nil, false, nil
	}
	sfntTag := string(data[0:4])
	isCFFSfnt := sfntTag == "OTTO"
	numTables := binary.BigEndian.Uint16(data[4:6])
	existingTables := make(map[string][]byte, numTables)
	malformedDirectory := !bytes.Equal(original, data)
	pos := 12
	for i := 0; i < int(numTables); i++ {
		if len(data) < pos+16 {
			malformedDirectory = true
			break
		}
		tag := string(data[pos : pos+4])
		offset := binary.BigEndian.Uint32(data[pos+8 : pos+12])
		length := binary.BigEndian.Uint32(data[pos+12 : pos+16])
		if uint64(offset)+uint64(length) <= uint64(len(data)) {
			end := int(offset) + int(length)
			existingTables[tag] = data[int(offset):end:end]
			padding := (4 - (length & 3)) & 3
			if offset%4 != 0 || len(data)-int(offset)-int(length) < int(padding) {
				malformedDirectory = true
			}
		} else {
			malformedDirectory = true
		}
		pos += 16
	}
	var headUnits uint16
	missingHead := existingTables["head"] == nil
	if !missingHead {
		head := existingTables["head"]
		if len(head) > 54 {
			head = head[:54]
			existingTables["head"] = head
			malformedDirectory = true
		}
		if len(head) == 54 {
			if u := binary.BigEndian.Uint16(head[18:20]); u >= 16 && u <= 16384 {
				headUnits = u
			} else {
				missingHead = true
			}
		} else {
			missingHead = true
		}
	}
	rawCFF := existingTables["CFF "]
	if rawCFF != nil {
		isCFFSfnt = true
		sanitized, err := SanitizeCFF(rawCFF)
		if err != nil {
			return false, data, nil, false, err
		}
		normalized, err := NormalizeCFFCharstringsAt(sanitized, headUnits)
		if err != nil {
			return false, data, nil, false, err
		}
		if !bytes.Equal(normalized, rawCFF) {
			existingTables["CFF "] = normalized
			malformedDirectory = true
		}
	}
	cmap, err := normalizeCmap(existingTables["cmap"])
	if err != nil {
		return false, data, nil, false, err
	}
	if !bytes.Equal(cmap, existingTables["cmap"]) {
		existingTables["cmap"] = cmap
		malformedDirectory = true
	}
	if os2 := NormalizeOS2(existingTables["OS/2"]); len(os2) != len(existingTables["OS/2"]) {
		existingTables["OS/2"] = os2
		malformedDirectory = true
	}
	missingMaxp := existingTables["maxp"] == nil
	missingHhea := existingTables["hhea"] == nil
	missingHmtx := existingTables["hmtx"] == nil
	missingOS2 := existingTables["OS/2"] == nil
	missingCmap := existingTables["cmap"] == nil
	if !missingCmap {
		if !hasUsableCmap(existingTables["cmap"]) {
			missingCmap = true
		}
	}
	missingName := existingTables["name"] == nil
	if !missingName && fixName && SFNTName(&SFNT{Tables: existingTables}, 6, 4, 1) == "" {
		missingName = true
	}
	missingPost := existingTables["post"] == nil
	var numGlyphs uint16
	if !missingMaxp {
		maxp := existingTables["maxp"]
		if len(maxp) >= 6 {
			numGlyphs = binary.BigEndian.Uint16(maxp[4:6])
		}
		if numGlyphs == 0 ||
			isCFFSfnt && (len(maxp) != 6 || binary.BigEndian.Uint32(maxp[0:4]) != 0x00005000) ||
			!isCFFSfnt && (len(maxp) < 32 || binary.BigEndian.Uint32(maxp[0:4]) != 0x00010000) {
			missingMaxp = true
		}
	}
	if numGlyphs == 0 && isCFFSfnt {
		if cff := existingTables["CFF "]; cff != nil {
			if n, err := parseCFFAndCountGlyphs(cff); err == nil && n > 0 {
				if n > 0xFFFF {
					numGlyphs = 0xFFFF
				} else {
					numGlyphs = uint16(n)
				}
			}
		}
	}
	if numGlyphs == 0 && !isCFFSfnt {
		numGlyphs = inferTrueTypeNumGlyphs(existingTables, !missingHead)
	}
	if numGlyphs == 0 {
		numGlyphs = 255
	}
	if !missingHhea && !missingHmtx {
		hhea := existingTables["hhea"]
		hmtx := existingTables["hmtx"]
		if len(hhea) < 36 {
			missingHhea = true
		} else {
			numMetrics := binary.BigEndian.Uint16(hhea[34:36])
			if numMetrics == 0 || numMetrics > numGlyphs {
				missingHhea = true
			} else {
				expectHmtx := int(numMetrics)*4 + int(numGlyphs-numMetrics)*2
				if len(hmtx) < expectHmtx {
					missingHmtx = true
				} else if len(hmtx) > expectHmtx {
					existingTables["hmtx"] = hmtx[:expectHmtx]
					malformedDirectory = true
				}
			}
		}
	}
	if missingHhea && !missingHmtx {
		hmtx := existingTables["hmtx"]
		expectHmtx := int(numGlyphs) * 4
		if len(hmtx) < expectHmtx {
			missingHmtx = true
		} else if len(hmtx) > expectHmtx {
			existingTables["hmtx"] = hmtx[:expectHmtx]
			malformedDirectory = true
		}
	}
	if missingHmtx && !missingHhea && len(existingTables["hhea"]) < 36 {
		missingHhea = true
	}
	if !missingPost && hasBadPostTable(existingTables["post"], numGlyphs, !isCFFSfnt) {
		missingPost = true
	}
	if rawKern, ok := existingTables["kern"]; ok {
		if len(rawKern) == 0 {
			delete(existingTables, "kern")
			malformedDirectory = true
		} else if kern, changed := NormalizeKern(rawKern, numGlyphs); changed {
			if kern == nil {
				delete(existingTables, "kern")
			} else {
				existingTables["kern"] = kern
			}
			malformedDirectory = true
		}
	}
	needCmapFix := fixCmap || (repairMissingCmap && missingCmap)
	if !needCmapFix && !missingHead && !missingMaxp && !missingHhea && !missingHmtx &&
		!missingOS2 && !(missingName && fixName) && !missingPost && !malformedDirectory {
		return false, data, nil, missingCmap, nil
	}
	newTables := make(map[string][]byte, len(existingTables))
	for k, v := range existingTables {
		newTables[k] = v
	}
	unitsPerEm := headUnits
	if missingHead {
		unitsPerEm = 1000
		if isCFFSfnt && newTables["CFF "] != nil {
			if u := inferCFFUnitsPerEm(newTables["CFF "]); u != 0 {
				unitsPerEm = u
			}
		}
		newTables["head"] = buildHeadTable(unitsPerEm)
	}
	if missingMaxp {
		if isCFFSfnt {
			newTables["maxp"] = buildCFFMaxpTable(numGlyphs)
		} else {
			newTables["maxp"] = buildTrueTypeMaxpTable(numGlyphs)
		}
	}
	if missingHmtx {
		var defWidths []uint16
		if isCFFSfnt {
			if widths, err := parseCFFWidths(newTables["CFF "], int(numGlyphs)); err == nil {
				defWidths = widths
			}
		}
		if len(defWidths) == 0 {
			defaultWidth := unitsPerEm / 2
			defWidths = make([]uint16, numGlyphs)
			for i := range defWidths {
				defWidths[i] = defaultWidth
			}
		}
		newTables["hmtx"] = buildHmtxTable(defWidths)
		if !missingHhea {
			hhea := bytes.Clone(newTables["hhea"])
			binary.BigEndian.PutUint16(hhea[34:36], numGlyphs)
			newTables["hhea"] = hhea
		}
	}
	if missingHhea {
		maxWidth := maxHmtxAdvanceWidth(newTables["hmtx"], numGlyphs)
		newTables["hhea"] = buildHheaTableForUnits(numGlyphs, unitsPerEm, maxWidth)
	}
	ascender, descender := defaultVerticalMetrics(unitsPerEm)
	if hhea, ok := newTables["hhea"]; ok && len(hhea) >= 10 {
		ascender = int16(binary.BigEndian.Uint16(hhea[4:6]))
		descender = int16(binary.BigEndian.Uint16(hhea[6:8]))
	}
	if missingOS2 {
		newTables["OS/2"] = BuildOS2TableWithMetrics(ascender, descender)
	}
	var mapping map[rune]uint16
	if needCmapFix {
		if !missingCmap {
			mapping = ParseCmapMappings(newTables["cmap"])
		}
		if len(mapping) == 0 && isCFFSfnt {
			mapping = getCmapFromCFF(rawCFF, int(numGlyphs))
		}
		if mapping == nil {
			mapping = make(map[rune]uint16, numGlyphs)
		}
		if fixCmap {
			newTables["cmap"] = buildPackedCmapTable(numGlyphs, mapping)
			AddPackedGlyphMapping(mapping, numGlyphs)
		} else {
			newTables["cmap"] = BuildCmapTable(numGlyphs, mapping)
			mapping = nil
		}
	}
	if missingName && fixName {
		newTables["name"] = buildNameTable()
	}
	if missingPost {
		newTables["post"] = BuildPostTable()
	}
	finalData, err := SerializeOTF(newTables)
	if err != nil {
		return false, data, nil, missingCmap, err
	}
	return true, finalData, mapping, missingCmap, nil
}

// inferCFFUnitsPerEm 从CFF表顶层字典的FontMatrix计算设计单位
// 入参: cffData CFF表数据
// 返回: uint16 设计单位，无法解析时返回0
func inferCFFUnitsPerEm(cffData []byte) uint16 {
	if len(cffData) < 4 || int(cffData[2]) >= len(cffData) {
		return 0
	}
	headerEnd := int(cffData[2])
	_, nameSize := getCFFIndexCount(cffData, headerEnd)
	if nameSize == 0 {
		return 0
	}
	topData, _ := getCFFIndexData(cffData, headerEnd+nameSize)
	if topData == nil {
		return 0
	}
	top, err := readCFFDict(topData)
	if err != nil {
		return 0
	}
	matrix, err := readCFFMatrix(top, [6]float64{0.001, 0, 0, 0.001, 0, 0})
	if err != nil {
		return 0
	}
	return cffUnitsPerEm(matrix)
}

// inferTrueTypeNumGlyphs 依次从loca、hhea与hmtx推导TrueType字形总数
// 入参: tables 字体表集合, validHead head表是否有效
// 返回: uint16 推导出的字形总数，无法推导时返回0
func inferTrueTypeNumGlyphs(tables map[string][]byte, validHead bool) uint16 {
	if validHead {
		if head, loca := tables["head"], tables["loca"]; len(head) >= 54 && len(loca) > 0 {
			switch binary.BigEndian.Uint16(head[50:52]) {
			case 0:
				if n := len(loca)/2 - 1; n >= 1 && n <= 0xFFFF {
					return uint16(n)
				}
			case 1:
				if n := len(loca)/4 - 1; n >= 1 && n <= 0xFFFF {
					return uint16(n)
				}
			}
		}
	}
	if hhea := tables["hhea"]; len(hhea) >= 36 {
		if numMetrics := binary.BigEndian.Uint16(hhea[34:36]); numMetrics > 0 {
			if hmtx := tables["hmtx"]; len(hmtx) >= int(numMetrics)*4 {
				if n := int(numMetrics) + (len(hmtx)-int(numMetrics)*4)/2; n <= 0xFFFF {
					return uint16(n)
				}
			}
			return numMetrics
		}
	}
	if hmtx := tables["hmtx"]; len(hmtx) >= 4 {
		if n := len(hmtx) / 4; n >= 1 && n <= 0xFFFF {
			return uint16(n)
		}
	}
	return 0
}

// hasBadPostTable 检查post表的版本、长度及字形数量是否存在已知不兼容
// 入参: data post表数据, numGlyphs 字形总数, isTrueType 是否使用TrueType轮廓
// 返回: bool 是否需要替换post表
func hasBadPostTable(data []byte, numGlyphs uint16, isTrueType bool) bool {
	if len(data) < 32 {
		return true
	}
	version := binary.BigEndian.Uint32(data[0:4])
	switch version {
	case 0x00010000:
		return !isTrueType || len(data) != 32
	case 0x00020000:
		if len(data) < 34 {
			return true
		}
		postGlyphs := binary.BigEndian.Uint16(data[32:34])
		if postGlyphs != numGlyphs {
			return true
		}
		return len(data) < 34+int(postGlyphs)*2
	case 0x00030000:
		return len(data) != 32
	default:
		return true
	}
}

// hasUsableCmap 检查是否存在可用的cmap子表
// 入参: data cmap表数据
// 返回: bool 是否可用
func hasUsableCmap(data []byte) bool {
	if len(data) < 4 {
		return false
	}
	numTables := binary.BigEndian.Uint16(data[2:4])
	pos := 4
	usable := false
	for i := 0; i < int(numTables); i++ {
		if len(data) < pos+8 {
			break
		}
		platformID := binary.BigEndian.Uint16(data[pos : pos+2])
		encodingID := binary.BigEndian.Uint16(data[pos+2 : pos+4])
		offset := binary.BigEndian.Uint32(data[pos+4 : pos+8])
		if uint64(offset)+2 > uint64(len(data)) {
			return false
		}
		format := binary.BigEndian.Uint16(data[offset : offset+2])
		if !supportedCmapFormat(format, platformID, encodingID) {
			return false
		}
		if platformID == 0 || platformID == 3 {
			usable = true
		}
		pos += 8
	}
	return usable
}

// supportedCmapFormat 判断cmap子表格式是否可用
// 入参: format cmap子表格式, platformID 平台ID, encodingID 编码ID
// 返回: bool 是否可用
func supportedCmapFormat(format, platformID, encodingID uint16) bool {
	switch format {
	case 0, 4, 6, 12:
		return true
	case 14:
		return platformID == 0 && encodingID == 5
	default:
		return false
	}
}

// normalizeAppleKern 校验并修复Apple AAT格式kern表的子表计数与边界
// 入参: data 原始kern表数据
// 返回: []byte 规范化kern表数据, bool 是否发生修改或移除
func normalizeAppleKern(data []byte) ([]byte, bool) {
	if len(data) < 8 {
		return nil, true
	}
	declared := binary.BigEndian.Uint32(data[4:8])
	if declared == 0 {
		return nil, true
	}
	offset := 8
	valid := uint32(0)
	for valid < declared {
		if offset+8 > len(data) {
			break
		}
		subLen := binary.BigEndian.Uint32(data[offset : offset+4])
		if subLen < 8 || uint64(offset)+uint64(subLen) > uint64(len(data)) {
			break
		}
		offset += int(subLen)
		valid++
	}
	if valid == 0 {
		return nil, true
	}
	if valid == declared && offset == len(data) {
		return data, false
	}
	out := make([]byte, offset)
	copy(out, data[:offset])
	binary.BigEndian.PutUint32(out[4:8], valid)
	return out, true
}

// kernBinarySearchHeader 计算kern格式0子表二分查找头参数
// 入参: count 字偶距对数
// 返回: uint16 搜索范围, uint16 入口选择器, uint16 范围偏移
func kernBinarySearchHeader(count int) (uint16, uint16, uint16) {
	pow2, entrySelector := 1, uint16(0)
	for pow2*2 <= count {
		pow2 *= 2
		entrySelector++
	}
	searchRange := uint16(pow2 * 6)
	rangeShift := uint16(count*6) - searchRange
	return searchRange, entrySelector, rangeShift
}

// normalizeKernFormat0 校验并规范化OpenType kern格式0子表
// 入参: sub 原始格式0子表, coverage 子表覆盖标记, numGlyphs 字形总数
// 返回: []byte 规范化子表, bool 是否修改, bool 是否有效
func normalizeKernFormat0(sub []byte, coverage, numGlyphs uint16) ([]byte, bool, bool) {
	if len(sub) < 14 {
		return nil, true, false
	}
	nPairs := int(binary.BigEndian.Uint16(sub[6:8]))
	if nPairs == 0 || 14+nPairs*6 > len(sub) || 14+nPairs*6 > 0xFFFF {
		return nil, true, false
	}
	expectSearch, entrySelector, expectShift := kernBinarySearchHeader(nPairs)
	clean := len(sub) == 14+nPairs*6 &&
		binary.BigEndian.Uint16(sub[8:10]) == expectSearch &&
		binary.BigEndian.Uint16(sub[10:12]) == entrySelector &&
		binary.BigEndian.Uint16(sub[12:14]) == expectShift
	if clean {
		var prev uint32
		for i := 0; i < nPairs; i++ {
			off := 14 + i*6
			left := binary.BigEndian.Uint16(sub[off : off+2])
			right := binary.BigEndian.Uint16(sub[off+2 : off+4])
			key := uint32(left)<<16 | uint32(right)
			if numGlyphs > 0 && (left >= numGlyphs || right >= numGlyphs) || i > 0 && key <= prev {
				clean = false
				break
			}
			prev = key
		}
	}
	if clean {
		return sub, false, true
	}
	pairs := make([]kernPair, 0, nPairs)
	for i := 0; i < nPairs; i++ {
		off := 14 + i*6
		left := binary.BigEndian.Uint16(sub[off : off+2])
		right := binary.BigEndian.Uint16(sub[off+2 : off+4])
		if numGlyphs > 0 && (left >= numGlyphs || right >= numGlyphs) {
			continue
		}
		pairs = append(pairs, kernPair{
			key:   uint32(left)<<16 | uint32(right),
			value: binary.BigEndian.Uint16(sub[off+4 : off+6]),
		})
	}
	if len(pairs) == 0 {
		return nil, true, false
	}
	slices.SortStableFunc(pairs, func(a, b kernPair) int {
		return cmp.Compare(a.key, b.key)
	})
	dedup := pairs[:0]
	for _, pair := range pairs {
		if len(dedup) > 0 && pair.key == dedup[len(dedup)-1].key {
			continue
		}
		dedup = append(dedup, pair)
	}
	subLen := 14 + len(dedup)*6
	searchRange, entrySelector, rangeShift := kernBinarySearchHeader(len(dedup))
	out := make([]byte, subLen)
	binary.BigEndian.PutUint16(out[2:4], uint16(subLen))
	binary.BigEndian.PutUint16(out[4:6], coverage)
	binary.BigEndian.PutUint16(out[6:8], uint16(len(dedup)))
	binary.BigEndian.PutUint16(out[8:10], searchRange)
	binary.BigEndian.PutUint16(out[10:12], entrySelector)
	binary.BigEndian.PutUint16(out[12:14], rangeShift)
	for i, pair := range dedup {
		off := 14 + i*6
		binary.BigEndian.PutUint16(out[off:off+2], uint16(pair.key>>16))
		binary.BigEndian.PutUint16(out[off+2:off+4], uint16(pair.key))
		binary.BigEndian.PutUint16(out[off+4:off+6], pair.value)
	}
	return out, true, true
}
