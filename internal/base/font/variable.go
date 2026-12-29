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
	"encoding/binary"
	"fmt"
	"maps"
	"math"
	"slices"
)

// variableSFNTSubsettable 核对TrueType可变轴与字形变化表的基本结构
// 入参: sfnt 已解析字体
// 返回: bool 是否具备可裁剪的变化数据
func variableSFNTSubsettable(sfnt *SFNT) bool {
	if sfnt.IsLazy() && (sfnt.Tables["fvar"] == nil || sfnt.Tables["gvar"] == nil || (sfnt.hasTable("GSUB") && sfnt.Tables["GSUB"] == nil)) {
		full, err := materializeSFNT(sfnt)
		if err != nil {
			return false
		}
		sfnt = full
	}
	fvar, gvar := sfnt.Tables["fvar"], sfnt.Tables["gvar"]
	if len(fvar) < 16 || len(gvar) < 20 || binary.BigEndian.Uint32(fvar) != 0x10000 || binary.BigEndian.Uint32(gvar) != 0x10000 {
		return false
	}
	axes := int(binary.BigEndian.Uint16(fvar[8:]))
	offset, size := int(binary.BigEndian.Uint16(fvar[4:])), int(binary.BigEndian.Uint16(fvar[10:]))
	if !(axes > 0 && size >= 20 && offset >= 16 && offset <= len(fvar) && axes <= (len(fvar)-offset)/size &&
		int(binary.BigEndian.Uint16(gvar[4:])) == axes && binary.BigEndian.Uint16(gvar[12:]) == sfnt.NumGlyphs()) {
		return false
	}
	return retainSFNTSubstitutions(sfnt.Tables["GSUB"], map[uint16]bool{0: true}, sfnt.NumGlyphs())
}

// subsetVariableSFNTFont 保留字形编号、可变轴、布局表与变体映射，仅裁剪未使用的轮廓和字形变化数据
// 入参: sfnt 已解析字体, glyphs 使用的字形
// 返回: []byte 字体子集, error 字形或变化表错误
func subsetVariableSFNTFont(sfnt *SFNT, glyphs []uint16) ([]byte, error) {
	if sfnt.IsLazy() {
		full, err := materializeSFNT(sfnt)
		if err != nil {
			return nil, err
		}
		sfnt = full
	}
	if !variableSFNTSubsettable(sfnt) {
		return nil, fmt.Errorf("invalid TrueType variation tables")
	}
	usage := newUsage()
	usage.Glyphs[0] = true
	mapping := make(map[rune]uint16)
	for _, gid := range glyphs {
		if gid >= sfnt.NumGlyphs() {
			return nil, fmt.Errorf("variable font glyph index out of range")
		}
		usage.Glyphs[gid] = true
		for _, char := range sfnt.glyphCharacters(gid) {
			usage.Characters[char] = true
			if gid != 0 {
				mapping[char] = gid
			}
		}
	}
	var variations []byte
	symbolFont := sfnt.isSymbolFont()
	if !symbolFont && sfnt.hasCmapVariations {
		var ok bool
		variations, ok = subsetCmapVariationsForGlyphs(sfnt.Tables["cmap"], usage.Characters, usage.Glyphs, sfnt.NumGlyphs())
		if !ok {
			return nil, fmt.Errorf("invalid cmap variation table")
		}
	}
	retainLayout := retainSFNTSubstitutions(sfnt.Tables["GSUB"], usage.Glyphs, sfnt.NumGlyphs())
	if sfnt.Tables["GSUB"] != nil && !retainLayout {
		return nil, fmt.Errorf("variable font GSUB layout cannot be retained")
	}
	dependencies, err := sfnt.glyphDependencies(slices.Collect(maps.Keys(usage.Glyphs))...)
	if err != nil {
		return nil, err
	}
	for _, dependency := range dependencies {
		usage.Glyphs[dependency] = true
	}
	table := make(map[string][]byte)
	for _, tag := range []string{"head", "hhea", "hmtx", "maxp", "OS/2", "post", "name", "glyf", "loca", "cvt ", "fpgm", "prep", "gasp", "vhea", "vmtx", "kern"} {
		if data := sfnt.Tables[tag]; data != nil {
			table[tag] = data
		}
	}
	if retainLayout {
		for _, tag := range []string{"GSUB", "GPOS", "GDEF"} {
			if data := sfnt.Tables[tag]; data != nil {
				table[tag] = data
			}
		}
	}
	if symbolFont {
		table["cmap"] = buildSymbolCmapTable(sfnt.NumGlyphs(), mapping)
	} else {
		table["cmap"] = buildCmapWithVariations(sfnt.NumGlyphs(), mapping, variations)
	}
	valid := true
	for id := 0; id < int(sfnt.NumGlyphs()); id++ {
		if _, err := trueTypeGlyphData(table, uint16(id)); err != nil {
			valid = false
			break
		}
	}
	if valid {
		glyfSize := 0
		for id, retained := range usage.Glyphs {
			if retained {
				data, _ := trueTypeGlyphData(table, id)
				glyfSize += len(data) + len(data)%2
			}
		}
		if glyfSize > 0 || !hasBitmapTables(sfnt.Tables) {
			locaFormat := uint16(1)
			if glyfSize <= 0x1fffe {
				locaFormat = 0
			}
			glyf := make([]byte, 0, glyfSize)
			loca := make([]byte, 0, (int(sfnt.NumGlyphs())+1)*(2+2*int(locaFormat)))
			for id := 0; id <= int(sfnt.NumGlyphs()); id++ {
				if locaFormat == 0 {
					loca = binary.BigEndian.AppendUint16(loca, uint16(len(glyf)/2))
				} else {
					loca = binary.BigEndian.AppendUint32(loca, uint32(len(glyf)))
				}
				if id < int(sfnt.NumGlyphs()) && usage.Glyphs[uint16(id)] {
					data, _ := trueTypeGlyphData(table, uint16(id))
					glyf = append(glyf, data...)
					if len(glyf)%2 != 0 {
						glyf = append(glyf, 0)
					}
				}
			}
			if len(glyf) == 0 {
				glyf = []byte{0, 0}
			}
			if len(glyf)+len(loca) < len(table["glyf"])+len(table["loca"]) {
				head := make([]byte, len(table["head"]))
				copy(head, table["head"])
				binary.BigEndian.PutUint16(head[50:], locaFormat)
				clear(head[8:12])
				table["glyf"], table["loca"], table["head"] = glyf, loca, head
			}
		}
	}
	table["gvar"], err = subsetGlyphVariations(sfnt.Tables["gvar"], usage.Glyphs)
	if err != nil {
		return nil, err
	}
	for _, tag := range []string{"fvar", "avar", "cvar", "HVAR", "VVAR", "MVAR", "STAT"} {
		if data := sfnt.Tables[tag]; data != nil {
			table[tag] = data
		}
	}
	normalizeSubsetTables(table, false)
	return SerializeOTF(table)
}

// subsetGlyphVariations 按原字形编号重建gvar偏移表，保留共享元组及使用字形的完整变化数据
// 入参: data gvar表, glyphs 保留字形集合
// 返回: []byte 裁剪后的gvar表, error 表结构错误
func subsetGlyphVariations(data []byte, glyphs map[uint16]bool) ([]byte, error) {
	if len(data) < 20 || binary.BigEndian.Uint32(data) != 0x10000 {
		return nil, fmt.Errorf("invalid gvar header")
	}
	axes := uint64(binary.BigEndian.Uint16(data[4:]))
	tuples := uint64(binary.BigEndian.Uint16(data[6:]))
	shared := uint64(binary.BigEndian.Uint32(data[8:]))
	count := int(binary.BigEndian.Uint16(data[12:]))
	flags := binary.BigEndian.Uint16(data[14:])
	start := uint64(binary.BigEndian.Uint32(data[16:]))
	width := 2
	if flags&1 != 0 {
		width = 4
	}
	sharedSize := axes * tuples * 2
	headerEnd := uint64(20 + (count+1)*width)
	if flags > 1 || headerEnd > uint64(len(data)) || start < headerEnd || start > uint64(len(data)) || shared > uint64(len(data)) || sharedSize > uint64(len(data))-shared || sharedSize != 0 && shared < headerEnd {
		return nil, fmt.Errorf("invalid gvar offsets")
	}
	readOffset := func(index int) uint64 {
		if width == 2 {
			return uint64(binary.BigEndian.Uint16(data[20+index*2:])) * 2
		}
		return uint64(binary.BigEndian.Uint32(data[20+index*4:]))
	}
	var totalVarSize uint64
	allEven := true
	for gid := range count {
		first, last := readOffset(gid), readOffset(gid+1)
		if last < first || last > uint64(len(data))-start {
			return nil, fmt.Errorf("invalid gvar glyph offsets")
		}
		if last > first && sharedSize != 0 && start+first < shared+sharedSize && shared < start+last {
			return nil, fmt.Errorf("overlapping gvar glyph and shared tuple data")
		}
		if glyphs[uint16(gid)] && last > first {
			segLen := last - first
			totalVarSize += segLen
			if segLen%2 != 0 {
				allEven = false
			}
		}
	}
	outFlags := uint16(1)
	outWidth := 4
	if allEven && totalVarSize <= 0x1fffe {
		outFlags = 0
		outWidth = 2
	}
	headerSize := uint64(20 + (count+1)*outWidth)
	outSharedOffset := uint32(0)
	if tuples > 0 && sharedSize > 0 {
		outSharedOffset = uint32(headerSize)
	}
	base := headerSize + sharedSize
	if base+totalVarSize > math.MaxUint32 {
		return nil, fmt.Errorf("gvar table too large")
	}
	output := make([]byte, int(headerSize), int(base+totalVarSize))
	copy(output, data[:20])
	binary.BigEndian.PutUint32(output[8:], outSharedOffset)
	binary.BigEndian.PutUint16(output[14:], outFlags)
	binary.BigEndian.PutUint32(output[16:], uint32(base))
	if sharedSize > 0 {
		output = append(output, data[shared:shared+sharedSize]...)
	}
	for gid := range count {
		cur := len(output) - int(base)
		if outWidth == 2 {
			binary.BigEndian.PutUint16(output[20+gid*2:], uint16(cur/2))
		} else {
			binary.BigEndian.PutUint32(output[20+gid*4:], uint32(cur))
		}
		if glyphs[uint16(gid)] {
			first, last := readOffset(gid), readOffset(gid+1)
			output = append(output, data[start+first:start+last]...)
		}
	}
	finalOff := len(output) - int(base)
	if outWidth == 2 {
		binary.BigEndian.PutUint16(output[20+count*2:], uint16(finalOff/2))
	} else {
		binary.BigEndian.PutUint32(output[20+count*4:], uint32(finalOff))
	}
	return output, nil
}
