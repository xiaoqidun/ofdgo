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

	"github.com/go-text/typesetting/font/opentype/tables"
)

// Subsettable 判断默认资源后端能否无损裁剪该字体
// 入参: sfnt 已解析字体
// 返回: bool 是否支持裁剪
func Subsettable(sfnt *SFNT) bool {
	if sfnt.hasColorTables() {
		return false
	}
	if sfnt.IsCFF {
		if sfnt.hasTable("fvar") {
			return false
		}
		font, err := readType2Font(sfnt.Tables["CFF "])
		if err == nil && !font.cid {
			return len(font.chars) == int(sfnt.NumGlyphs())
		}
		cid, err := readCIDSubsetFont(sfnt.Tables["CFF "])
		return err == nil && len(cid.fonts[0].chars) == int(sfnt.NumGlyphs())
	}
	return sfnt.IsTrueType && (!sfnt.hasTable("fvar") || variableSFNTSubsettable(sfnt))
}

// SFNTName 获取字体中的名称
// 入参: sfnt 字体, names 名称类型，按顺序查找
// 返回: string 字体名称
func SFNTName(sfnt *SFNT, names ...uint16) string {
	records, values := fontNameValues(sfnt.Tables["name"])
	for _, name := range names {
		for _, record := range records {
			if record.Name != name {
				continue
			}
			if value := values[[4]uint16{record.Platform, record.Encoding, record.Language, name}]; value != "" {
				return value
			}
		}
	}
	return ""
}

// SubsetSFNT 按实际用字裁剪字体，保留字符映射、名称及度量
// 入参: data 字体数据, glyphs 已排序的字形编号，包含0, mapped 是否保留显式字形编号
// 返回: []byte 字体子集, error 错误信息
func SubsetSFNT(data []byte, glyphs []uint16, mapped bool) ([]byte, error) {
	data, err := DefaultCFF2Font(data)
	if err != nil {
		return nil, err
	}
	sfnt, err := ParseSFNT(data)
	if err != nil {
		return nil, err
	}
	return SubsetSFNTParsed(sfnt, data, glyphs, mapped)
}

// SubsetSFNTParsed 复用已解析字体按实际用字裁剪，不修改传入字体表，避免重复解析
// 入参: sfnt 已解析字体, data 原始字体数据(可为nil), glyphs 已排序的字形编号，包含0, mapped 是否保留显式字形编号
// 返回: []byte 字体子集, error 错误信息
func SubsetSFNTParsed(sfnt *SFNT, data []byte, glyphs []uint16, mapped bool) ([]byte, error) {
	if sfnt == nil {
		return nil, fmt.Errorf("nil SFNT font")
	}
	if sfnt.hasColorTables() {
		if data != nil {
			return bytes.Clone(data), nil
		}
		return sfnt.Write(), nil
	}
	if sfnt.IsCFF {
		if !mapped {
			keep := map[uint16]bool{0: true}
			chars := make(map[rune]bool)
			for _, gid := range glyphs {
				if gid >= sfnt.NumGlyphs() {
					return nil, fmt.Errorf("CFF glyph index out of range")
				}
				keep[gid] = true
				for _, char := range sfnt.glyphCharacters(gid) {
					chars[char] = true
				}
			}
			var variations []byte
			if sfnt.hasCmapVariations && !sfnt.isSymbolFont() {
				var ok bool
				variations, ok = subsetCmapVariationsForGlyphs(sfnt.Tables["cmap"], chars, keep, sfnt.NumGlyphs())
				if !ok {
					return nil, fmt.Errorf("invalid cmap variation table")
				}
			}
			if compact, ids, err := compactCFFDirect(sfnt.Tables["CFF "], int(sfnt.NumGlyphs()), keep); err == nil {
				if result, err := compactCFFTables(sfnt, compact, ids, nil, variations); err == nil {
					return result, nil
				}
			}
		}
		count, err := parseCFFAndCountGlyphs(sfnt.Tables["CFF "])
		if err != nil {
			return nil, err
		}
		if count != int(sfnt.NumGlyphs()) {
			return nil, fmt.Errorf("CFF glyph count does not match maxp")
		}
		return subsetCFFFont(sfnt, glyphs, mapped)
	}
	if sfnt.hasTable("fvar") {
		return subsetVariableSFNTFont(sfnt, glyphs)
	}
	if sfnt.hasBitmapTables() {
		hasOutline := false
		for _, id := range append([]uint16{0}, glyphs...) {
			if outline, err := sfnt.trueTypeGlyphData(id); err == nil && len(outline) > 0 {
				hasOutline = true
				break
			}
		}
		if !hasOutline {
			return nil, nil
		}
	}
	if mapped {
		usage := newUsage()
		for _, id := range glyphs {
			if id >= sfnt.NumGlyphs() {
				return nil, fmt.Errorf("font glyph index out of range")
			}
			usage.Glyphs[id] = true
			for _, char := range sfnt.glyphCharacters(id) {
				usage.Characters[char] = true
			}
		}
		if sfntSourceTablesAllowed(sfnt) {
			origSize := len(data)
			if origSize == 0 {
				var err error
				origSize, err = sfnt.serializedSizeEstimate()
				if err != nil {
					return nil, err
				}
			}
			if subset := subsetSourceSFNTTables(sfnt, sfnt.Tables, usage, origSize); subset != nil {
				return subset, nil
			}
		}
		if data != nil {
			return bytes.Clone(data), nil
		}
		return sfnt.Write(), nil
	}
	var variations []byte
	if sfnt.hasCmapVariations && !sfnt.isSymbolFont() {
		keep := map[uint16]bool{0: true}
		chars := make(map[rune]bool)
		for _, gid := range glyphs {
			if gid >= sfnt.NumGlyphs() {
				return nil, fmt.Errorf("font glyph index out of range")
			}
			keep[gid] = true
			for _, char := range sfnt.glyphCharacters(gid) {
				chars[char] = true
			}
		}
		var ok bool
		variations, ok = subsetCmapVariationsForGlyphs(sfnt.Tables["cmap"], chars, keep, sfnt.NumGlyphs())
		if !ok {
			return nil, fmt.Errorf("invalid cmap variation table")
		}
		extra := make([]uint16, 0, len(keep))
		for gid := range keep {
			extra = append(extra, gid)
		}
		slices.Sort(extra)
		glyphs = extra
	}
	return subsetCompactSFNTFont(sfnt, glyphs, nil, variations)
}

// SubsetSourceSFNT 裁剪静态TrueType或CFF原有字体，保留组合依赖、度量和提示指令
// 安全删除点阵和辅助提示表，在无显式编号及布局表依赖时优先产出紧凑子集
// 入参: data 字体数据, usage 全包用字记录
// 返回: []byte 更小的字体子集，无确定收益时为空
func SubsetSourceSFNT(data []byte, usage *Usage) []byte {
	if usage == nil || usage.Unsafe || len(usage.Characters)+len(usage.Glyphs) == 0 || bytes.HasPrefix(data, []byte("ttcf")) {
		return nil
	}
	fontTables, err := FileTables(data, 0)
	if err != nil || !sourceSFNTTablesAllowed(fontTables) {
		return nil
	}
	sfnt, err := ParseSFNTTables(fontTables)
	if err != nil {
		return nil
	}
	return subsetSourceSFNTTables(sfnt, sfnt.Tables, usage, len(data))
}

// SubsetSourceSFNTParsed 复用已解析字体裁剪原有静态TrueType或CFF字体，不修改传入字体表
// 入参: sfnt 已解析字体, usage 全包用字记录, size 原字体字节长度
// 返回: []byte 更小的字体子集，无确定收益时为空
func SubsetSourceSFNTParsed(sfnt *SFNT, usage *Usage, size int) []byte {
	if sfnt == nil || usage == nil || usage.Unsafe || len(usage.Characters)+len(usage.Glyphs) == 0 || !sfntSourceTablesAllowed(sfnt) {
		return nil
	}
	return subsetSourceSFNTTables(sfnt, sfnt.Tables, usage, size)
}

// SubsetSFNTCompactWithRemap 按紧凑字形编号裁剪静态TrueType或非CID CFF字体，并返回原GID到新GID的重映射表
// 入参: sfnt 已解析字体, glyphs 已排序的保留字形编号
// 返回: []byte 紧凑字体子集, map[uint16]uint16 原GID到新GID映射, error 裁剪或格式错误
func SubsetSFNTCompactWithRemap(sfnt *SFNT, glyphs []uint16) ([]byte, map[uint16]uint16, error) {
	if sfnt == nil {
		return nil, nil, fmt.Errorf("nil SFNT font")
	}
	if sfnt.hasTable("fvar") || sfnt.hasColorTables() || sfnt.hasCmapVariations {
		return nil, nil, fmt.Errorf("font does not support compact remap subsetting")
	}
	if sfnt.IsCFF {
		if len(sfnt.CFFCIDToGID()) > 0 {
			return nil, nil, fmt.Errorf("CID CFF font does not support direct GID remap subsetting")
		}
		keep := make(map[uint16]bool, len(glyphs)+1)
		keep[0] = true
		for _, gid := range glyphs {
			if gid >= sfnt.NumGlyphs() {
				return nil, nil, fmt.Errorf("CFF glyph index out of range")
			}
			keep[gid] = true
		}
		compact, ids, err := compactCFFDirect(sfnt.Tables["CFF "], int(sfnt.NumGlyphs()), keep)
		if err != nil {
			return nil, nil, err
		}
		result, err := compactCFFTables(sfnt, compact, ids, nil, nil)
		if err != nil {
			return nil, nil, err
		}
		remap := make(map[uint16]uint16, len(ids))
		for newID, oldID := range ids {
			remap[oldID] = uint16(newID)
		}
		return result, remap, nil
	}
	if !sfnt.IsTrueType || sfnt.hasBitmapTables() {
		return nil, nil, fmt.Errorf("unsupported SFNT outline format")
	}
	return subsetCompactSFNTFontWithRemap(sfnt, glyphs, nil, nil)
}

// parseBareCIDCFFForPDF 解析并校验CFF字体是否满足以裸CIDFontType0C流嵌入PDF的全部规范前置条件
// 入参: sfnt 已解析字体
// 返回: *cidSubsetFont 已解析的CID子集字体, bool 是否满足裸CIDFontType0C准入条件
func parseBareCIDCFFForPDF(sfnt *SFNT) (*cidSubsetFont, bool) {
	if sfnt == nil || !sfnt.IsCFF || len(sfnt.Tables["CFF "]) == 0 {
		return nil, false
	}
	if sfnt.hasTable("fvar") || sfnt.hasColorTables() {
		return nil, false
	}
	upem := sfnt.UnitsPerEm()
	if upem == 0 {
		return nil, false
	}
	cid, err := readCIDSubsetFont(sfnt.Tables["CFF "])
	if err != nil {
		return nil, false
	}
	topMat, err := readCFFMatrix(cid.top, [6]float64{0.001, 0, 0, 0.001, 0, 0})
	if err != nil {
		return nil, false
	}
	upemF := float64(upem)
	for _, fdDict := range cid.dicts {
		fdMat, err := readCFFMatrix(fdDict, [6]float64{1, 0, 0, 1, 0, 0})
		if err != nil {
			return nil, false
		}
		a := topMat[0]*fdMat[0] + topMat[2]*fdMat[1]
		b := topMat[1]*fdMat[0] + topMat[3]*fdMat[1]
		c := topMat[0]*fdMat[2] + topMat[2]*fdMat[3]
		d := topMat[1]*fdMat[2] + topMat[3]*fdMat[3]
		e := topMat[0]*fdMat[4] + topMat[2]*fdMat[5] + topMat[4]
		f := topMat[1]*fdMat[4] + topMat[3]*fdMat[5] + topMat[5]
		if math.Abs(b) > 1e-9 || math.Abs(c) > 1e-9 || math.Abs(e) > 1e-9 || math.Abs(f) > 1e-9 {
			return nil, false
		}
		if a <= 0 || d <= 0 || math.Abs(a*upemF-1) > 1e-5 || math.Abs(d*upemF-1) > 1e-5 {
			return nil, false
		}
	}
	return cid, true
}

// CanUseBareCIDCFFForPDF 判断CFF字体是否满足以裸CIDFontType0C流嵌入PDF的全部规范前置条件
// 要求为标准CID-keyed CFF（含有效ROS、FDArray与FDSelect）、无变体表与彩色表，且有效FontMatrix缩放与head.unitsPerEm一致
// 入参: sfnt 已解析字体
// 返回: bool 是否允许输出裸CIDFontType0C流
func CanUseBareCIDCFFForPDF(sfnt *SFNT) bool {
	_, ok := parseBareCIDCFFForPDF(sfnt)
	return ok
}

// SubsetCFFForPDFParsed 为PDF CIDFontType0C导出生成按目标字形顺序重排的标准裸CID-keyed CFF子集流
// 入参: sfnt 已解析的CFF OpenType字体, glyphs 按子集CID排列的源字形编号，首项为0
// 返回: []byte 裸CFF字体流, error 格式或裁剪错误
func SubsetCFFForPDFParsed(sfnt *SFNT, glyphs []uint16) ([]byte, error) {
	cid, ok := parseBareCIDCFFForPDF(sfnt)
	if !ok {
		return nil, fmt.Errorf("font does not support bare CIDFontType0C subsetting")
	}
	ids := make([]uint16, 1, len(glyphs)+1)
	keep := make(map[uint16]bool, len(glyphs)+1)
	seen := make(map[uint16]bool, len(glyphs)+1)
	keep[0], seen[0] = true, true
	for _, gid := range glyphs {
		if !keep[gid] {
			keep[gid] = true
			seen[gid] = true
			ids = append(ids, gid)
		}
	}
	compact, _, err := compactParsedCIDCFFOrdered(cid, int(sfnt.NumGlyphs()), ids, keep, seen)
	if err != nil || len(compact) == 0 {
		if err == nil {
			err = fmt.Errorf("empty CFF subset")
		}
		return nil, err
	}
	return compact, nil
}

// SubsetSFNTForPDFParsed 按PDF子集CID顺序裁剪静态TrueType或CFF字体，保持前len(glyphs)项字形编号恒等映射
// 对CIDFontType2依据ISO 32000-1第9.9节表126剥离冗余多语言name与cmap表，免除全量reverseCmap反建并按需懒读字形
// 入参: sfnt 已解析字体, glyphs 按子集CID排列的源字形编号，首项为0
// 返回: []byte 紧凑字体子集, error 格式或裁剪错误
func SubsetSFNTForPDFParsed(sfnt *SFNT, glyphs []uint16) ([]byte, error) {
	if sfnt == nil {
		return nil, fmt.Errorf("nil SFNT font")
	}
	if sfnt.hasTable("fvar") || sfnt.hasColorTables() {
		return nil, fmt.Errorf("font does not support PDF subsetting")
	}
	if sfnt.IsCFF {
		compact, ids, err := compactCFFOrdered(sfnt.Tables["CFF "], int(sfnt.NumGlyphs()), glyphs)
		if err != nil {
			return nil, err
		}
		return compactCFFTablesMode(sfnt, compact, ids, nil, nil, false)
	}
	if !sfnt.IsTrueType {
		return nil, fmt.Errorf("unsupported SFNT outline format")
	}
	result, err := subsetCompactSFNTForPDF(sfnt, glyphs)
	if err != nil || len(result) == 0 {
		if err == nil {
			err = fmt.Errorf("empty TrueType subset")
		}
		return nil, err
	}
	return result, nil
}

// sourceSFNTTableTagAllowed 校验单个OpenType表标签是否属于安全可裁剪的标准表集合
// 入参: tag 四字节表标签
// 返回: bool 是否允许裁剪
func sourceSFNTTableTagAllowed(tag string) bool {
	switch tag {
	case "cmap", "head", "hhea", "hmtx", "maxp", "OS/2", "post", "name", "glyf", "loca", "CFF ", "cvt ", "fpgm", "prep", "gasp", "kern", "vhea", "vmtx", "VORG", "GDEF", "GPOS", "GSUB", "BASE", "MATH", "meta", "PCLT", "FFTM", "STAT", "EBDT", "EBLC", "EBSC", "JSTF", "hdmx", "LTSH", "VDMX", "DSIG", "MERG", "TSI0", "TSI1", "TSI2", "TSI3", "TSI4", "TSI5", "TSIB", "TSID", "TSIJ", "TSIP", "TSIS", "TSIV", "PfEd", "Debg":
		return true
	default:
		return false
	}
}

// sourceSFNTTablesAllowed 校验原有字体是否仅包含安全可裁剪的标准表集合
// 入参: fontTables 字体表映射
// 返回: bool 是否允许裁剪
func sourceSFNTTablesAllowed(fontTables map[string][]byte) bool {
	for tag := range fontTables {
		if !sourceSFNTTableTagAllowed(tag) {
			return false
		}
	}
	return true
}

// sfntSourceTablesAllowed 校验已解析字体及其懒加载目录是否仅包含安全可裁剪的标准表集合
// 入参: sfnt 已解析字体
// 返回: bool 是否允许裁剪
func sfntSourceTablesAllowed(sfnt *SFNT) bool {
	if sfnt == nil {
		return false
	}
	if sfnt.IsLazy() {
		for _, rec := range sfnt.lazy.dirRecords {
			if !sourceSFNTTableTagAllowed(rec.tag) {
				return false
			}
		}
		return true
	}
	return sourceSFNTTablesAllowed(sfnt.Tables)
}

// materializeSFNT 将懒加载字体按需物化为包含完整表的内存SFNT实例
// 入参: sfnt 已解析字体
// 返回: *SFNT 完整内存字体, error 物化或解析错误
func materializeSFNT(sfnt *SFNT) (*SFNT, error) {
	if sfnt == nil || !sfnt.IsLazy() {
		return sfnt, nil
	}
	raw, err := sfnt.MaterializeOTF()
	if err != nil {
		return nil, err
	}
	return ParseSFNT(raw)
}

// hasColorTables 判断字体是否包含彩色字形表
// 入参: tables 字体表映射
// 返回: bool 是否含彩色字体表
func hasColorTables(tables map[string][]byte) bool {
	return tables["COLR"] != nil || tables["CBDT"] != nil || tables["sbix"] != nil || tables["SVG "] != nil
}

// hasBitmapTables 判断字体是否包含嵌入式点阵表
// 入参: tables 字体表映射
// 返回: bool 是否含点阵表
func hasBitmapTables(tables map[string][]byte) bool {
	return tables["EBDT"] != nil || tables["EBLC"] != nil || tables["EBSC"] != nil
}

// isTransientSubsetTableTag 判断表标签是否为轮廓裁剪后失效的瞬态表
// 入参: tag 四字节表标签
// 返回: bool 是否为瞬态表
func isTransientSubsetTableTag(tag string) bool {
	switch tag {
	case "DSIG", "EBDT", "EBLC", "EBSC", "JSTF", "hdmx", "LTSH", "VDMX", "MERG", "TSI0", "TSI1", "TSI2", "TSI3", "TSI4", "TSI5", "TSIB", "TSID", "TSIJ", "TSIP", "TSIS", "TSIV", "PfEd", "Debg":
		return true
	default:
		return false
	}
}

// dropTransientSubsetTables 删除轮廓裁剪后失效的点阵、辅助提示、构建调试和签名表
// 入参: tables 字体表映射
func dropTransientSubsetTables(tables map[string][]byte) {
	for _, tag := range []string{"DSIG", "EBDT", "EBLC", "EBSC", "JSTF", "hdmx", "LTSH", "VDMX", "MERG", "TSI0", "TSI1", "TSI2", "TSI3", "TSI4", "TSI5", "TSIB", "TSID", "TSIJ", "TSIP", "TSIS", "TSIV", "PfEd", "Debg"} {
		delete(tables, tag)
	}
}

// hasValidNameRecords 检查name表是否包含至少一条合法名称记录
// 入参: data name表数据
// 返回: bool 是否包含合法记录
func hasValidNameRecords(data []byte) bool {
	if len(data) < 6 || binary.BigEndian.Uint16(data) > 1 {
		return false
	}
	count := int(binary.BigEndian.Uint16(data[2:]))
	storage := int(binary.BigEndian.Uint16(data[4:]))
	return count > 0 && 6+count*12 <= storage && storage <= len(data)
}

// normalizeSubsetTables 按OpenType与OTS规范规整子集表集合，剔除零长度可选表并补齐必需表长度
// 入参: tables 待序列化的字体表映射, isCFF 是否为CFF轮廓字体
func normalizeSubsetTables(tables map[string][]byte, isCFF bool) {
	normalizeSubsetTablesMode(tables, isCFF, true)
}

// normalizeSubsetTablesMode 规整子集表集合并按需决定是否强制补齐name表
// 入参: tables 待序列化的字体表映射, isCFF 是否为CFF轮廓字体, requireName 是否要求包含合法name表
func normalizeSubsetTablesMode(tables map[string][]byte, isCFF, requireName bool) {
	if !isCFF {
		if glyf, ok := tables["glyf"]; ok && len(glyf) == 0 {
			tables["glyf"] = []byte{0, 0}
		}
	}
	for tag, data := range tables {
		if len(data) == 0 {
			delete(tables, tag)
		}
	}
	if os2, ok := tables["OS/2"]; ok {
		os2 = NormalizeOS2(os2)
		if len(os2) >= 2 {
			version := binary.BigEndian.Uint16(os2)
			switch len(os2) {
			case 78:
				if version > 0 {
					os2 = bytes.Clone(os2)
					binary.BigEndian.PutUint16(os2, 0)
				}
			case 86:
				if version > 1 {
					os2 = bytes.Clone(os2)
					binary.BigEndian.PutUint16(os2, 1)
				}
			case 96:
				if version > 4 {
					os2 = bytes.Clone(os2)
					binary.BigEndian.PutUint16(os2, 4)
				}
			}
		}
		tables["OS/2"] = os2
	}
	if requireName && !hasValidNameRecords(tables["name"]) {
		tables["name"] = buildNameTable()
	}
	if post := tables["post"]; len(post) < 32 {
		tables["post"] = BuildPostTable()
	} else if len(post) > 32 && binary.BigEndian.Uint32(post) == 0x00030000 {
		tables["post"] = post[:32]
	}
	if maxp := tables["maxp"]; len(maxp) >= 6 {
		numGlyphs := binary.BigEndian.Uint16(maxp[4:6])
		if isCFF {
			if len(maxp) != 6 || binary.BigEndian.Uint32(maxp) != 0x00005000 {
				tables["maxp"] = buildCFFMaxpTable(numGlyphs)
			}
		} else {
			if len(maxp) > 32 && binary.BigEndian.Uint32(maxp) == 0x00010000 {
				tables["maxp"] = maxp[:32]
			} else if len(maxp) < 32 {
				tables["maxp"] = buildTrueTypeMaxpTable(numGlyphs)
			}
		}
	}
	if head := tables["head"]; len(head) > 54 {
		tables["head"] = head[:54]
	}
	if hhea := tables["hhea"]; len(hhea) > 36 && binary.BigEndian.Uint32(hhea) == 0x00010000 {
		tables["hhea"] = hhea[:36]
	}
	if vhea := tables["vhea"]; len(vhea) > 36 {
		tables["vhea"] = vhea[:36]
	}
	if maxp, hhea, hmtx := tables["maxp"], tables["hhea"], tables["hmtx"]; len(maxp) >= 6 && len(hhea) >= 36 {
		numGlyphs := binary.BigEndian.Uint16(maxp[4:6])
		numHMetrics := binary.BigEndian.Uint16(hhea[34:36])
		if numHMetrics > 0 && numHMetrics <= numGlyphs {
			expect := int(numHMetrics)*4 + int(numGlyphs-numHMetrics)*2
			if len(hmtx) > expect {
				tables["hmtx"] = hmtx[:expect]
			}
		}
	}
	if maxp, vhea, vmtx := tables["maxp"], tables["vhea"], tables["vmtx"]; len(maxp) >= 6 && len(vhea) >= 36 {
		numGlyphs := binary.BigEndian.Uint16(maxp[4:6])
		numVMetrics := binary.BigEndian.Uint16(vhea[34:36])
		if numVMetrics > 0 && numVMetrics <= numGlyphs {
			expect := int(numVMetrics)*4 + int(numGlyphs-numVMetrics)*2
			if len(vmtx) > expect {
				tables["vmtx"] = vmtx[:expect]
			}
		}
	}
}

// subsetSourceSFNTTables 复用已校验的字体表裁剪字形，可紧凑时直走紧凑路径，仅返回小于原编码的结果
// 入参: sfnt 已解析字体, baseTables 参与输出的表映射, usage 用字记录, size 原编码长度
// 返回: []byte 更小的字体子集，无确定收益时为空
func subsetSourceSFNTTables(sfnt *SFNT, baseTables map[string][]byte, usage *Usage, size int) []byte {
	if usage == nil || usage.Unsafe || len(usage.Characters)+len(usage.Glyphs) == 0 || !sfnt.IsTrueType && !sfnt.IsCFF {
		return nil
	}
	var primaryTables []sfntCmap
	symbolFont := sfnt.isSymbolFont()
	for _, record := range sfnt.cmaps {
		if record.duplicate {
			continue
		}
		if !symbolFont && record.isUnicode() || symbolFont && record.isSymbol() {
			primaryTables = append(primaryTables, record)
		}
	}
	if len(primaryTables) == 0 {
		return nil
	}
	glyphs := make(map[uint16]bool, len(usage.Glyphs)+1)
	var cidToGID map[uint16]uint16
	if sfnt.IsCFF && len(usage.Glyphs) > 0 {
		cidToGID = sfnt.CFFCIDToGID()
	}
	if len(cidToGID) > 0 {
		for id := range usage.Glyphs {
			if id < sfnt.NumGlyphs() {
				glyphs[id] = true
			}
			if gid, ok := cidToGID[id]; ok && gid < sfnt.NumGlyphs() {
				glyphs[gid] = true
			} else if id >= sfnt.NumGlyphs() {
				glyphs[id] = true
			}
		}
	} else {
		maps.Copy(glyphs, usage.Glyphs)
	}
	glyphs[0] = true
	mapping := make(map[rune]uint16, len(usage.Characters))
	for char := range usage.Characters {
		var id uint16
		if symbolFont {
			for _, cmap := range primaryTables {
				if gid, ok := cmap.lookup(char); ok && gid != 0 {
					id = gid
					break
				}
			}
		} else {
			id = sfnt.GlyphIndex(char)
		}
		for _, cmap := range primaryTables {
			if alternate, ok := cmap.lookup(char); ok && alternate != id {
				return nil
			}
		}
		glyphs[id] = true
		if id != 0 {
			mapping[char] = id
		}
	}
	var variations []byte
	if !symbolFont && sfnt.hasCmapVariations {
		var ok bool
		variations, ok = subsetCmapVariations(baseTables["cmap"], usage.Characters, glyphs, sfnt.NumGlyphs())
		if !ok {
			return nil
		}
	}
	canCompact := len(usage.Glyphs) == 0 && !sfnt.hasTable("GSUB") && !sfnt.hasTable("GPOS") && !sfnt.hasTable("GDEF") && !sfnt.hasTable("kern") && !sfnt.hasTable("MATH")
	directCompact := canCompact && len(glyphs) < int(sfnt.NumGlyphs())
	var override io.ReaderAt
	closeOverride := func() {}
	ensureOverride := func() error {
		if override != nil || !sfnt.IsLazy() {
			return nil
		}
		r, closeFn, err := sfnt.openLazyDiskReader()
		if err != nil {
			return err
		}
		override = r
		closeOverride = closeFn
		return nil
	}
	defer func() { closeOverride() }()
	var gsubTable []byte
	if sfnt.hasTable("GSUB") {
		if err := ensureOverride(); err != nil {
			return nil
		}
		var err error
		gsubTable, err = sfnt.readTableWithReader("GSUB", override)
		if err != nil {
			return nil
		}
	}
	if !retainSFNTSubstitutions(gsubTable, glyphs, sfnt.NumGlyphs()) {
		return nil
	}
	collectNonTransientTables := func(skipGlyfLoca bool) (map[string][]byte, error) {
		if !sfnt.IsLazy() {
			tables := maps.Clone(baseTables)
			dropTransientSubsetTables(tables)
			return tables, nil
		}
		if err := ensureOverride(); err != nil {
			return nil, err
		}
		tables := make(map[string][]byte, len(sfnt.lazy.dirRecords))
		for _, rec := range sfnt.lazy.dirRecords {
			tag := rec.tag
			if isTransientSubsetTableTag(tag) || tag == "cmap" {
				continue
			}
			if skipGlyfLoca && (tag == "glyf" || tag == "loca") {
				continue
			}
			if tag == "GSUB" && gsubTable != nil {
				tables[tag] = gsubTable
				continue
			}
			tbl, err := sfnt.readTableWithReader(tag, override)
			if err != nil {
				return nil, err
			}
			if tbl != nil {
				tables[tag] = tbl
			}
		}
		return tables, nil
	}
	if sfnt.IsCFF {
		if directCompact {
			if compact, ids, err := compactCFFDirect(baseTables["CFF "], int(sfnt.NumGlyphs()), glyphs); err == nil {
				if candidate, err := compactCFFTables(sfnt, compact, ids, mapping, variations); err == nil && len(candidate) < size {
					return candidate
				}
			}
		}
		cffData := baseTables["CFF "]
		if cffData == nil && sfnt.IsLazy() {
			if err := ensureOverride(); err != nil {
				return nil
			}
			var err error
			cffData, err = sfnt.readTableWithReader("CFF ", override)
			if err != nil {
				return nil
			}
		}
		count, err := parseCFFAndCountGlyphs(cffData)
		if err != nil || count != int(sfnt.NumGlyphs()) {
			return nil
		}
		cff, err := subsetCFFCharstrings(cffData, glyphs)
		if err != nil {
			return nil
		}
		tables, err := collectNonTransientTables(false)
		if err != nil {
			return nil
		}
		tables["CFF "] = cff
		if symbolFont {
			tables["cmap"] = buildSymbolCmapTable(sfnt.NumGlyphs(), mapping)
		} else {
			tables["cmap"] = buildCmapWithVariations(sfnt.NumGlyphs(), mapping, variations)
		}
		normalizeSubsetTables(tables, true)
		best, err := SerializeOTF(tables)
		if err != nil || len(best) >= size {
			best = nil
		}
		if canCompact && !directCompact {
			if compact, ids, err := compactCFFGlyphs(cff, glyphs); err == nil {
				if candidate, err := compactCFFTables(sfnt, compact, ids, mapping, variations); err == nil && len(candidate) < size && (best == nil || len(candidate) < len(best)) {
					best = candidate
				}
			}
		}
		return best
	}
	if directCompact {
		if candidate, err := subsetCompactSFNTFont(sfnt, slices.Sorted(maps.Keys(glyphs)), mapping, variations); err == nil {
			if len(candidate) == 0 && sfnt.hasBitmapTables() {
				return nil
			}
			if len(candidate) > 0 && len(candidate) < size {
				return candidate
			}
		}
	}
	if sfnt.IsLazy() {
		if err := ensureOverride(); err != nil {
			return nil
		}
	}
	dependencies, err := sfnt.glyphDependenciesWithReader(override, slices.Collect(maps.Keys(glyphs))...)
	if err != nil {
		return nil
	}
	for _, dependency := range dependencies {
		glyphs[dependency] = true
	}
	keptIDs := make([]uint16, 0, len(glyphs))
	for id, retained := range glyphs {
		if retained {
			keptIDs = append(keptIDs, id)
		}
	}
	slices.Sort(keptIDs)
	bodies := make([][]byte, len(keptIDs))
	glyfSize := 0
	for i, id := range keptIDs {
		data, gErr := sfnt.trueTypeGlyphDataWithReader(id, override)
		if gErr != nil {
			return nil
		}
		bodies[i] = data
		glyfSize += len(data) + len(data)%2
	}
	if glyfSize == 0 && sfnt.hasBitmapTables() {
		return nil
	}
	locaFormat := uint16(1)
	if glyfSize <= 0x1fffe {
		locaFormat = 0
	}
	numGlyphs := int(sfnt.NumGlyphs())
	glyf := make([]byte, 0, glyfSize)
	loca := make([]byte, 0, (numGlyphs+1)*(2+2*int(locaFormat)))
	ki := 0
	for id := 0; id <= numGlyphs; id++ {
		if locaFormat == 0 {
			loca = binary.BigEndian.AppendUint16(loca, uint16(len(glyf)/2))
		} else {
			loca = binary.BigEndian.AppendUint32(loca, uint32(len(glyf)))
		}
		if ki < len(keptIDs) && int(keptIDs[ki]) == id {
			data := bodies[ki]
			ki++
			if len(data) > 0 {
				glyf = append(glyf, data...)
				if len(glyf)%2 != 0 {
					glyf = append(glyf, 0)
				}
			}
		}
	}
	tables, err := collectNonTransientTables(true)
	if err != nil {
		return nil
	}
	tables["glyf"], tables["loca"] = glyf, loca
	if symbolFont {
		tables["cmap"] = buildSymbolCmapTable(sfnt.NumGlyphs(), mapping)
	} else {
		tables["cmap"] = buildCmapWithVariations(sfnt.NumGlyphs(), mapping, variations)
	}
	tables["head"] = bytes.Clone(tables["head"])
	binary.BigEndian.PutUint16(tables["head"][50:], locaFormat)
	clear(tables["head"][8:12])
	normalizeSubsetTables(tables, false)
	best, err := SerializeOTF(tables)
	if err != nil || len(best) >= size {
		best = nil
	}
	if canCompact && !directCompact {
		if candidate, err := subsetCompactSFNTFont(sfnt, slices.Sorted(maps.Keys(glyphs)), mapping, variations); err == nil && len(candidate) > 0 && len(candidate) < size && (best == nil || len(candidate) < len(best)) {
			best = candidate
		}
	}
	return best
}

// retainSFNTSubstitutions 按当前字形集合做GSUB迭代不动点闭包，仅保留可达替换结果
// 入参: data 替换表, glyphs 待保留字形, count 字形总数
// 返回: bool 替换表及结果编号是否有效
func retainSFNTSubstitutions(data []byte, glyphs map[uint16]bool, count uint16) bool {
	if len(data) == 0 {
		return true
	}
	if len(data) < 10 || binary.BigEndian.Uint16(data) != 1 || binary.BigEndian.Uint16(data[2:]) > 1 {
		return false
	}
	if binary.BigEndian.Uint16(data[2:]) == 1 && (len(data) < 14 || binary.BigEndian.Uint32(data[10:]) != 0) {
		return false
	}
	layout, _, err := tables.ParseLayout(data)
	if err != nil {
		return false
	}
	var active []tables.GSUBLookup
	for _, lookup := range layout.LookupList.Lookups {
		subtables, err := lookup.AsGSUBLookups()
		if err != nil {
			return false
		}
		for _, subtable := range subtables {
			if extension, ok := subtable.(tables.ExtensionSubs); ok {
				if extension.ExtensionOffset < 8 || uint64(extension.ExtensionOffset) > uint64(len(extension.RawData)) {
					return false
				}
				subtable, err = extension.Resolve()
				if err != nil {
					return false
				}
			}
			switch sub := subtable.(type) {
			case tables.SingleSubs:
				switch sub.Data.(type) {
				case tables.SingleSubstData1, tables.SingleSubstData2:
					active = append(active, sub)
				default:
					return false
				}
			case tables.MultipleSubs, tables.AlternateSubs, tables.LigatureSubs, tables.ReverseChainSingleSubs:
				active = append(active, sub)
			case tables.ContextualSubs, tables.ChainedContextualSubs:
			default:
				return false
			}
		}
	}
	if len(active) == 0 {
		return true
	}
	all := make([]uint16, 0, len(glyphs))
	for id, retained := range glyphs {
		if retained && id < count {
			all = append(all, id)
		}
	}
	frontier := all
	for len(frontier) > 0 {
		var next []uint16
		add := func(id tables.GlyphID) bool {
			if uint16(id) >= count {
				return false
			}
			if !glyphs[uint16(id)] {
				glyphs[uint16(id)] = true
				next = append(next, uint16(id))
			}
			return true
		}
		for _, subtable := range active {
			switch sub := subtable.(type) {
			case tables.SingleSubs:
				switch data := sub.Data.(type) {
				case tables.SingleSubstData1:
					for _, id := range frontier {
						if _, ok := data.Coverage.Index(tables.GlyphID(id)); ok {
							if !add(tables.GlyphID(id + uint16(data.DeltaGlyphID))) {
								return false
							}
						}
					}
				case tables.SingleSubstData2:
					for _, id := range frontier {
						if idx, ok := data.Coverage.Index(tables.GlyphID(id)); ok {
							if idx < 0 || idx >= len(data.SubstituteGlyphIDs) || !add(data.SubstituteGlyphIDs[idx]) {
								return false
							}
						}
					}
				}
			case tables.MultipleSubs:
				for _, id := range frontier {
					if idx, ok := sub.Coverage.Index(tables.GlyphID(id)); ok {
						if idx < 0 || idx >= len(sub.Sequences) {
							return false
						}
						for _, out := range sub.Sequences[idx].SubstituteGlyphIDs {
							if !add(out) {
								return false
							}
						}
					}
				}
			case tables.AlternateSubs:
				for _, id := range frontier {
					if idx, ok := sub.Coverage.Index(tables.GlyphID(id)); ok {
						if idx < 0 || idx >= len(sub.AlternateSets) {
							return false
						}
						for _, out := range sub.AlternateSets[idx].AlternateGlyphIDs {
							if !add(out) {
								return false
							}
						}
					}
				}
			case tables.ReverseChainSingleSubs:
				for _, id := range frontier {
					if idx, ok := sub.Cov().Index(tables.GlyphID(id)); ok {
						if idx < 0 || idx >= len(sub.SubstituteGlyphIDs) || !add(sub.SubstituteGlyphIDs[idx]) {
							return false
						}
					}
				}
			case tables.LigatureSubs:
				for _, id := range all {
					if idx, ok := sub.Coverage.Index(tables.GlyphID(id)); ok {
						if idx < 0 || idx >= len(sub.LigatureSets) {
							return false
						}
						for _, ligature := range sub.LigatureSets[idx].Ligatures {
							matched := true
							for _, comp := range ligature.ComponentGlyphIDs {
								if !glyphs[uint16(comp)] {
									matched = false
									break
								}
							}
							if matched && !add(ligature.LigatureGlyph) {
								return false
							}
						}
					}
				}
			}
		}
		all = append(all, next...)
		frontier = next
	}
	return true
}

// buildCompactCmap 按重排后的字形编号构建字符映射及格式14变体子表
// 入参: sfnt 原字体, ids 新编号对应的原编号, remap 原编号到新编号映射, sourceMapping 指定字符映射(nil时按原映射反查), variations 格式14变体子表
// 返回: []byte 字符映射表, error 变体映射错误
func buildCompactCmap(sfnt *SFNT, ids []uint16, remap map[uint16]uint16, sourceMapping map[rune]uint16, variations []byte) ([]byte, error) {
	mapping := make(map[rune]uint16)
	if sourceMapping == nil {
		for index, gid := range ids {
			for _, char := range sfnt.glyphCharacters(gid) {
				mapping[char] = uint16(index)
			}
		}
	} else {
		for char, gid := range sourceMapping {
			if mapped, ok := remap[gid]; ok && mapped != 0 {
				mapping[char] = mapped
			}
		}
	}
	if sfnt.isSymbolFont() {
		return buildSymbolCmapTable(uint16(len(ids)), mapping), nil
	}
	remappedVariations, ok := remapCmapVariations(variations, remap)
	if !ok {
		return nil, fmt.Errorf("invalid cmap variation glyph remap")
	}
	return buildCmapWithVariations(uint16(len(ids)), mapping, remappedVariations), nil
}

// subsetCompactSFNTFont 重排静态TrueType字形，同步复合引用、字符映射、格式14变体和度量
// 入参: sfnt 字体, glyphs 使用字形, sourceMapping 指定字符映射(nil时按原映射反查), variations 格式14变体子表
// 返回: []byte 紧凑字体子集, error 字形数据错误
func subsetCompactSFNTFont(sfnt *SFNT, glyphs []uint16, sourceMapping map[rune]uint16, variations []byte) ([]byte, error) {
	data, _, err := subsetCompactSFNTFontWithRemap(sfnt, glyphs, sourceMapping, variations)
	return data, err
}

// subsetCompactSFNTForPDF 依据ISO 32000-1第9.9节表126生成CIDFontType2嵌入子集，剥离name与cmap并按需懒读字形
// 入参: sfnt 已解析静态TrueType字体, glyphs 按子集CID顺序排列的源字形编号
// 返回: []byte 紧凑TrueType子集, error 格式或读取错误
func subsetCompactSFNTForPDF(sfnt *SFNT, glyphs []uint16) ([]byte, error) {
	ids := make([]uint16, 1, len(glyphs)+1)
	remap := make(map[uint16]uint16, len(glyphs)+1)
	remap[0] = 0
	for _, id := range glyphs {
		if id >= sfnt.NumGlyphs() {
			return nil, fmt.Errorf("font glyph index out of range")
		}
		if _, ok := remap[id]; !ok {
			remap[id] = uint16(len(ids))
			ids = append(ids, id)
		}
	}
	var override io.ReaderAt
	if sfnt.IsLazy() && sfnt.lazy.diskPath != "" {
		file, err := os.Open(sfnt.lazy.diskPath)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		override = file
	}
	dependencies, err := sfnt.glyphDependenciesWithReader(override, ids...)
	if err != nil {
		return nil, err
	}
	for _, id := range dependencies {
		if _, ok := remap[id]; !ok {
			remap[id] = uint16(len(ids))
			ids = append(ids, id)
		}
	}
	table := make(map[string][]byte, 14)
	for _, tag := range []string{"head", "hhea", "maxp", "OS/2", "post", "cvt ", "fpgm", "prep", "gasp", "vhea"} {
		if data := sfnt.Tables[tag]; data != nil {
			table[tag] = bytes.Clone(data)
		}
	}
	bodies := make([][]byte, len(ids))
	glyfSize := 0
	for idx, id := range ids {
		data, err := sfnt.trueTypeGlyphDataWithReader(id, override)
		if err != nil {
			return nil, err
		}
		bodies[idx] = data
		glyfSize += (len(data) + 3) &^ 3
	}
	if glyfSize == 0 && sfnt.hasBitmapTables() {
		return nil, nil
	}
	glyf := make([]byte, 0, glyfSize)
	hmtx := make([]byte, 0, len(ids)*4)
	var vmtx []byte
	if sfnt.vertical != 0 {
		vmtx = make([]byte, 0, len(ids)*4)
	}
	offsets := make([]int, len(ids)+1)
	for idx, id := range ids {
		start := len(glyf)
		offsets[idx] = start
		data := bodies[idx]
		glyf = append(glyf, data...)
		if len(data) >= 10 && int16(binary.BigEndian.Uint16(data)) < 0 {
			written := glyf[start:]
			for pos := 10; ; {
				flags := binary.BigEndian.Uint16(written[pos:])
				child := binary.BigEndian.Uint16(written[pos+2:])
				binary.BigEndian.PutUint16(written[pos+2:], remap[child])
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
				}
				if flags&0x20 == 0 {
					break
				}
			}
		}
		for len(glyf)%4 != 0 {
			glyf = append(glyf, 0)
		}
		hmtx = binary.BigEndian.AppendUint16(hmtx, sfnt.GlyphAdvance(id))
		hmtx = binary.BigEndian.AppendUint16(hmtx, uint16(sfnt.sideBearing(id, false)))
		if sfnt.vertical != 0 {
			vmtx = binary.BigEndian.AppendUint16(vmtx, sfnt.GlyphVerticalAdvance(id))
			vmtx = binary.BigEndian.AppendUint16(vmtx, uint16(sfnt.sideBearing(id, true)))
		}
	}
	offsets[len(ids)] = len(glyf)
	locaFormat := uint16(1)
	if len(glyf) <= 0x1fffe {
		locaFormat = 0
	}
	loca := make([]byte, 0, len(offsets)*(2+2*int(locaFormat)))
	for _, off := range offsets {
		if locaFormat == 0 {
			loca = binary.BigEndian.AppendUint16(loca, uint16(off/2))
		} else {
			loca = binary.BigEndian.AppendUint32(loca, uint32(off))
		}
	}
	table["glyf"], table["loca"], table["hmtx"] = glyf, loca, hmtx
	binary.BigEndian.PutUint16(table["head"][50:], locaFormat)
	binary.BigEndian.PutUint16(table["hhea"][34:], uint16(len(ids)))
	binary.BigEndian.PutUint16(table["maxp"][4:], uint16(len(ids)))
	if len(table["post"]) >= 32 {
		table["post"] = table["post"][:32]
		binary.BigEndian.PutUint32(table["post"], 0x30000)
	}
	if sfnt.vertical != 0 {
		table["vmtx"] = vmtx
		binary.BigEndian.PutUint16(table["vhea"][34:], uint16(len(ids)))
	}
	normalizeSubsetTablesMode(table, false, false)
	return SerializeOTF(table)
}

// subsetCompactSFNTFontWithRemap 重排静态TrueType字形并返回原GID到新GID映射
// 入参: sfnt 字体, glyphs 使用字形, sourceMapping 指定字符映射(nil时按原映射反查), variations 格式14变体子表
// 返回: []byte 紧凑字体子集, map[uint16]uint16 原GID到新GID映射, error 字形数据错误
func subsetCompactSFNTFontWithRemap(sfnt *SFNT, glyphs []uint16, sourceMapping map[rune]uint16, variations []byte) ([]byte, map[uint16]uint16, error) {
	ids := []uint16{0}
	remap := map[uint16]uint16{0: 0}
	for _, id := range glyphs {
		if id >= sfnt.NumGlyphs() {
			return nil, nil, fmt.Errorf("font glyph index out of range")
		}
		if _, ok := remap[id]; !ok {
			remap[id] = uint16(len(ids))
			ids = append(ids, id)
		}
	}
	var override io.ReaderAt
	if sfnt.IsLazy() && sfnt.lazy.diskPath != "" {
		r, closeFn, openErr := sfnt.openLazyDiskReader()
		if openErr != nil {
			return nil, nil, openErr
		}
		defer closeFn()
		override = r
	}
	dependencies, err := sfnt.glyphDependenciesWithReader(override, ids...)
	if err != nil {
		return nil, nil, err
	}
	for _, id := range dependencies {
		if _, ok := remap[id]; !ok {
			remap[id] = uint16(len(ids))
			ids = append(ids, id)
		}
	}
	table := make(map[string][]byte, 16)
	for _, tag := range []string{"head", "hhea", "maxp", "OS/2", "post", "name", "cvt ", "fpgm", "prep", "gasp", "vhea"} {
		data, err := sfnt.readTableWithReader(tag, override)
		if err != nil {
			return nil, nil, err
		}
		if data != nil {
			table[tag] = bytes.Clone(data)
		}
	}
	bodies := make([][]byte, len(ids))
	glyfSize := 0
	for idx, id := range ids {
		data, err := sfnt.trueTypeGlyphDataWithReader(id, override)
		if err != nil {
			return nil, nil, err
		}
		bodies[idx] = data
		glyfSize += (len(data) + 3) &^ 3
	}
	glyf := make([]byte, 0, glyfSize)
	hmtx := make([]byte, 0, len(ids)*4)
	var vmtx []byte
	if sfnt.vertical != 0 {
		vmtx = make([]byte, 0, len(ids)*4)
	}
	offsets := make([]int, len(ids)+1)
	for idx, id := range ids {
		start := len(glyf)
		offsets[idx] = start
		data := bodies[idx]
		glyf = append(glyf, data...)
		if len(data) >= 10 && int16(binary.BigEndian.Uint16(data)) < 0 {
			written := glyf[start:]
			for pos := 10; ; {
				flags := binary.BigEndian.Uint16(written[pos:])
				child := binary.BigEndian.Uint16(written[pos+2:])
				binary.BigEndian.PutUint16(written[pos+2:], remap[child])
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
				}
				if flags&0x20 == 0 {
					break
				}
			}
		}
		for len(glyf)%4 != 0 {
			glyf = append(glyf, 0)
		}
		hmtx = binary.BigEndian.AppendUint16(hmtx, sfnt.GlyphAdvance(id))
		hmtx = binary.BigEndian.AppendUint16(hmtx, uint16(sfnt.sideBearing(id, false)))
		if sfnt.vertical != 0 {
			vmtx = binary.BigEndian.AppendUint16(vmtx, sfnt.GlyphVerticalAdvance(id))
			vmtx = binary.BigEndian.AppendUint16(vmtx, uint16(sfnt.sideBearing(id, true)))
		}
	}
	offsets[len(ids)] = len(glyf)
	if len(glyf) == 0 && sfnt.hasBitmapTables() {
		return nil, nil, nil
	}
	cmap, err := buildCompactCmap(sfnt, ids, remap, sourceMapping, variations)
	if err != nil {
		return nil, nil, err
	}
	locaFormat := uint16(1)
	if len(glyf) <= 0x1fffe {
		locaFormat = 0
	}
	loca := make([]byte, 0, len(offsets)*(2+2*int(locaFormat)))
	for _, off := range offsets {
		if locaFormat == 0 {
			loca = binary.BigEndian.AppendUint16(loca, uint16(off/2))
		} else {
			loca = binary.BigEndian.AppendUint32(loca, uint32(off))
		}
	}
	table["glyf"], table["loca"], table["hmtx"], table["cmap"] = glyf, loca, hmtx, cmap
	binary.BigEndian.PutUint16(table["head"][50:], locaFormat)
	binary.BigEndian.PutUint16(table["hhea"][34:], uint16(len(ids)))
	binary.BigEndian.PutUint16(table["maxp"][4:], uint16(len(ids)))
	if len(table["post"]) >= 32 {
		table["post"] = table["post"][:32]
		binary.BigEndian.PutUint32(table["post"], 0x30000)
	}
	if sfnt.vertical != 0 {
		table["vmtx"] = vmtx
		binary.BigEndian.PutUint16(table["vhea"][34:], uint16(len(ids)))
	}
	normalizeSubsetTables(table, false)
	out, err := SerializeOTF(table)
	if err != nil {
		return nil, nil, err
	}
	return out, remap, nil
}
