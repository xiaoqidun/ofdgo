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
	"hash/maphash"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// cffCleanLimit、cffParsedLimit、字节预算上限与cffArenaPool上限控制CFF清洗缓存、解析缓存与多FD清洗复用池容量
const (
	cffCleanLimit          = 512
	cffParsedLimit         = 128
	cffCleanCacheMaxBytes  = 48 << 20
	cffParsedCacheMaxBytes = 32 << 20
	cffCacheMaxItemBytes   = 16 << 20
	cffArenaPoolMaxBytes   = 32 << 20
	cffEndsPoolMaxLen      = 131072
)

// CFF清洗缓存的三态阶段枚举
const (
	cffStageSanitized cffCleanStage = iota
	cffStageNormalized
	cffStageSanitizedNormalized
)

// cffCleanMu、cffCleanKnown、cffParsedCache与cffSanitizePool分别维护CFF清洗结果缓存、解析结构缓存与多FD清洗复用缓冲池
var (
	cffHashSeed1    = maphash.MakeSeed()
	cffHashSeed2    = maphash.MakeSeed()
	cffCleanMu      sync.RWMutex
	cffCleanKnown   = make(map[cffCleanKey][]byte)
	cffCleanBytes   int64
	cffParsedCache  = make(map[cffParsedKey]*cffParsedEntry)
	cffParsedBytes  int64
	cffSanitizePool = sync.Pool{
		New: func() any {
			return &cffSanitizeScratch{}
		},
	}
)

// cffCleanStage 区分CFF清洗缓存条目的处理阶段，防止仅规范化记录被清洗加规范化路径误命中
type cffCleanStage uint8

// cffDict 使用float64存储所有数值，以统一处理整数和实数
type cffDict map[int][]float64

// cffCleanKey 区分已通过清洗或规范化的CFF字节指纹、设计单位与处理阶段
type cffCleanKey struct {
	sum   [16]byte
	size  int
	units uint16
	stage cffCleanStage
}

// cffParsedKey 标识进程级只读CFF解析结果与字宽缓存条目
type cffParsedKey struct {
	sum  [16]byte
	size int
}

// cffParsedEntry 保存只读单FD Type2执行资源、已计算字宽切片及估算字节占用
type cffParsedEntry struct {
	font   *type2Font
	widths []float64
	bytes  int64
}

// cffSanitizeScratch 复用多FD CFF清洗过程中的连续字形缓冲、偏移表与单字形输出缓冲
type cffSanitizeScratch struct {
	arena  []byte
	ends   []int
	output bytes.Buffer
}

// cffIndexPayload 描述待写入CFF输出流的字形索引载荷，支持既有索引字节或原地编码arena视图
type cffIndexPayload struct {
	raw     []byte
	arena   []byte
	ends    []int
	offSize int
	size    int
}

// cffFastHash128 使用双种子硬件加速maphash计算进程内128位高速非加密指纹
// 入参: data 输入字节
// 返回: [16]byte 128位指纹
func cffFastHash128(data []byte) [16]byte {
	var sum [16]byte
	binary.LittleEndian.PutUint64(sum[:8], maphash.Bytes(cffHashSeed1, data))
	binary.LittleEndian.PutUint64(sum[8:], maphash.Bytes(cffHashSeed2, data))
	return sum
}

// lookupCFFClean 查询指定CFF数据是否命中对应处理阶段的结果缓存
// 入参: data CFF字节, units 设计单位, stage 处理阶段
// 返回: []byte 缓存的清洗结果字节, bool 是否命中
func lookupCFFClean(data []byte, units uint16, stage cffCleanStage) ([]byte, bool) {
	if len(data) < 4 {
		return nil, false
	}
	key := cffCleanKey{sum: cffFastHash128(data), size: len(data), units: units, stage: stage}
	cffCleanMu.RLock()
	cached, ok := cffCleanKnown[key]
	cffCleanMu.RUnlock()
	if !ok {
		return nil, false
	}
	if cached == nil {
		return data, true
	}
	return cached, true
}

// markCFFClean 记录已处于指定阶段与设计单位不动点的CFF指纹
// 入参: data CFF字节, units 设计单位, stage 处理阶段
func markCFFClean(data []byte, units uint16, stage cffCleanStage) {
	if len(data) < 4 {
		return
	}
	key := cffCleanKey{sum: cffFastHash128(data), size: len(data), units: units, stage: stage}
	cffCleanMu.Lock()
	if len(cffCleanKnown) >= cffCleanLimit {
		clear(cffCleanKnown)
		cffCleanBytes = 0
	}
	if old, ok := cffCleanKnown[key]; ok {
		cffCleanBytes -= int64(len(old))
	}
	cffCleanKnown[key] = nil
	cffCleanMu.Unlock()
}

// storeCFFCleanResult 缓存原始CFF输入到指定阶段只读输出字节的映射并同时登记输出不动点
// 入参: in 原始CFF字节, out 清洗或规范化输出字节, units 设计单位, stage 处理阶段
func storeCFFCleanResult(in, out []byte, units uint16, stage cffCleanStage) {
	if len(out) < 4 {
		return
	}
	same := len(in) == len(out) && (len(in) == 0 || &in[0] == &out[0] || bytes.Equal(in, out))
	storeMapping := !same && len(in) >= 4 && len(out) <= cffCacheMaxItemBytes
	outKey := cffCleanKey{sum: cffFastHash128(out), size: len(out), units: units, stage: stage}
	var inKey cffCleanKey
	if storeMapping {
		inKey = cffCleanKey{sum: cffFastHash128(in), size: len(in), units: units, stage: stage}
	}
	cffCleanMu.Lock()
	if storeMapping {
		addBytes := int64(len(out))
		if old, ok := cffCleanKnown[inKey]; ok {
			addBytes -= int64(len(old))
		}
		if len(cffCleanKnown)+2 > cffCleanLimit || cffCleanBytes+addBytes > cffCleanCacheMaxBytes {
			clear(cffCleanKnown)
			cffCleanBytes = 0
		}
		if old, ok := cffCleanKnown[outKey]; ok {
			cffCleanBytes -= int64(len(old))
		}
		cffCleanKnown[outKey] = nil
		if old, ok := cffCleanKnown[inKey]; ok {
			cffCleanBytes -= int64(len(old))
		}
		cffCleanKnown[inKey] = out
		cffCleanBytes += int64(len(out))
	} else {
		if len(cffCleanKnown) >= cffCleanLimit {
			clear(cffCleanKnown)
			cffCleanBytes = 0
		}
		if old, ok := cffCleanKnown[outKey]; ok {
			cffCleanBytes -= int64(len(old))
		}
		cffCleanKnown[outKey] = nil
	}
	cffCleanMu.Unlock()
}

// estimateCFFParsedBytes 估算单条CFF解析缓存条目占用的字节数
// 入参: data CFF字节, font 只读执行资源, widths 可选字宽切片
// 返回: int64 估算字节数
func estimateCFFParsedBytes(data []byte, font *type2Font, widths []float64) int64 {
	size := int64(len(data)) + int64(len(widths))*8
	if font != nil {
		size += int64(len(font.chars)+len(font.locals)+len(font.globals)) * 24
	}
	return size
}

// lookupCFFParsed 查询已缓存的单FD Type2解析结构与可选字宽列表，调用方如需修改font字段须浅拷贝
// 入参: data CFF字节
// 返回: *cffParsedEntry 只读解析缓存条目，未命中返回nil
func lookupCFFParsed(data []byte) *cffParsedEntry {
	if len(data) < 4 || len(data) > cffCacheMaxItemBytes {
		return nil
	}
	key := cffParsedKey{sum: cffFastHash128(data), size: len(data)}
	cffCleanMu.RLock()
	entry := cffParsedCache[key]
	cffCleanMu.RUnlock()
	return entry
}

// storeCFFParsed 缓存只读单FD Type2执行资源及可选精确字宽切片
// 入参: data CFF字节, font 只读执行资源, widths 可选精确字宽切片
func storeCFFParsed(data []byte, font *type2Font, widths []float64) {
	if len(data) < 4 || len(data) > cffCacheMaxItemBytes || font == nil {
		return
	}
	entryBytes := estimateCFFParsedBytes(data, font, widths)
	if entryBytes > cffParsedCacheMaxBytes {
		return
	}
	key := cffParsedKey{sum: cffFastHash128(data), size: len(data)}
	cffCleanMu.Lock()
	if existing := cffParsedCache[key]; existing != nil {
		if existing.widths == nil && widths != nil {
			extra := int64(len(widths)) * 8
			if cffParsedBytes+extra > cffParsedCacheMaxBytes {
				clear(cffParsedCache)
				cffParsedBytes = 0
				cffParsedCache[key] = &cffParsedEntry{font: existing.font, widths: widths, bytes: entryBytes}
				cffParsedBytes = entryBytes
			} else {
				cffParsedCache[key] = &cffParsedEntry{font: existing.font, widths: widths, bytes: existing.bytes + extra}
				cffParsedBytes += extra
			}
		}
		cffCleanMu.Unlock()
		return
	}
	if len(cffParsedCache) >= cffParsedLimit || cffParsedBytes+entryBytes > cffParsedCacheMaxBytes {
		clear(cffParsedCache)
		cffParsedBytes = 0
	}
	cffParsedCache[key] = &cffParsedEntry{font: font, widths: widths, bytes: entryBytes}
	cffParsedBytes += entryBytes
	cffCleanMu.Unlock()
}

// sanitizeAndNormalizeCFF 一次性执行CFF清洗与设计坐标规范化并缓存原始到规范化结果的只读映射
// 入参: data 原始CFF字节, unitsPerEm 目标设计单位，0表示由字体矩阵确定
// 返回: []byte 清洗并规范化后的只读CFF字节, error 错误信息
func sanitizeAndNormalizeCFF(data []byte, unitsPerEm uint16) ([]byte, error) {
	if cached, ok := lookupCFFClean(data, unitsPerEm, cffStageSanitizedNormalized); ok {
		return cached, nil
	}
	sanitized, err := sanitizeCFFReadOnly(data)
	if err != nil {
		return nil, err
	}
	normalized, err := normalizeCFFCharstringsAtReadOnly(sanitized, unitsPerEm)
	if err != nil {
		return nil, err
	}
	storeCFFCleanResult(data, normalized, unitsPerEm, cffStageSanitizedNormalized)
	return normalized, nil
}

// WrapCFFToOTFTables 将CFF裸数据清洗并构建OpenType各表与字符映射，避免调用方二次解包与序列化
// 入参: cffData CFF字体数据
// 返回: map[string][]byte OpenType表映射, map[rune]uint16 字符映射, error 错误信息
func WrapCFFToOTFTables(cffData []byte) (map[string][]byte, map[rune]uint16, error) {
	numGlyphs, err := parseCFFAndCountGlyphs(cffData)
	if err != nil {
		return nil, nil, err
	}
	mapping := getCmapFromCFF(cffData, int(numGlyphs))
	cffData, err = sanitizeAndNormalizeCFF(cffData, 0)
	if err != nil {
		return nil, nil, err
	}
	widths, err := parseCFFWidths(cffData, numGlyphs)
	if err != nil {
		return nil, nil, fmt.Errorf("CFF glyph widths: %w", err)
	}
	_, nameSize := getCFFIndexCount(cffData, int(cffData[2]))
	topData, _ := getCFFIndexData(cffData, int(cffData[2])+nameSize)
	top, err := readCFFDict(topData)
	if err != nil {
		return nil, nil, err
	}
	matrix, err := readCFFMatrix(top, [6]float64{0.001, 0, 0, 0.001, 0, 0})
	if err != nil {
		return nil, nil, err
	}
	unitsPerEm := cffUnitsPerEm(matrix)
	if mapping == nil {
		mapping = make(map[rune]uint16)
	}
	maxGlyphs := uint16(min(numGlyphs, 0xFFFF))
	var maxWidth uint16
	for _, w := range widths {
		if w > maxWidth {
			maxWidth = w
		}
	}
	ascender, descender := defaultVerticalMetrics(unitsPerEm)
	tables := make(map[string][]byte, 9)
	tables["CFF "] = cffData
	tables["head"] = buildHeadTable(unitsPerEm)
	tables["hhea"] = buildHheaTableForUnits(maxGlyphs, unitsPerEm, maxWidth)
	tables["maxp"] = buildCFFMaxpTable(maxGlyphs)
	tables["OS/2"] = BuildOS2TableWithMetrics(ascender, descender)
	tables["name"] = buildNameTable()
	tables["post"] = BuildPostTable()
	tables["hmtx"] = buildHmtxTable(widths)
	tables["cmap"] = buildPackedCmapTable(maxGlyphs, mapping)
	AddPackedGlyphMapping(mapping, maxGlyphs)
	return tables, mapping, nil
}

// WrapCFFToOTF 将CFF裸数据包装为OpenType字体格式
// 入参: cffData CFF字体数据
// 返回: []byte OTF字体数据, map[rune]uint16 字符映射, error 错误信息
func WrapCFFToOTF(cffData []byte) ([]byte, map[rune]uint16, error) {
	tables, mapping, err := WrapCFFToOTFTables(cffData)
	if err != nil {
		return nil, nil, err
	}
	data, err := SerializeOTF(tables)
	return data, mapping, err
}

// NormalizeCFFCharstringsAt 统一CFF设计坐标，现有OpenType字体使用head表的设计单位
// 入参: data CFF字体数据, unitsPerEm 设计单位，0时由字体矩阵确定
// 返回: []byte 标准化后的CFF数据副本, error 错误信息
func NormalizeCFFCharstringsAt(data []byte, unitsPerEm uint16) ([]byte, error) {
	out, err := normalizeCFFCharstringsAtReadOnly(data, unitsPerEm)
	if err != nil {
		return nil, err
	}
	return bytes.Clone(out), nil
}

// normalizeCFFCharstringsAtReadOnly 统一CFF设计坐标并返回可供内部只读零拷贝复用的结果切片
// 入参: data CFF字体数据, unitsPerEm 设计单位，0时由字体矩阵确定
// 返回: []byte 标准化后的只读CFF数据, error 错误信息
func normalizeCFFCharstringsAtReadOnly(data []byte, unitsPerEm uint16) ([]byte, error) {
	if cached, ok := lookupCFFClean(data, unitsPerEm, cffStageNormalized); ok {
		return cached, nil
	}
	if len(data) < 4 || int(data[2]) >= len(data) {
		return nil, fmt.Errorf("invalid CFF header")
	}
	reqUnits := unitsPerEm
	headerEnd := int(data[2])
	_, nameSize := getCFFIndexCount(data, headerEnd)
	topStart := headerEnd + nameSize
	topData, topSize := getCFFIndexData(data, topStart)
	if topData == nil || topStart+topSize > len(data) {
		return nil, fmt.Errorf("invalid CFF top dictionary")
	}
	dict, err := readCFFDict(topData)
	if err != nil {
		return nil, err
	}
	charStart, err := cffDictOffset(data, dict, 17)
	if err != nil {
		return nil, err
	}
	_, charSize := getCFFIndexCount(data, charStart)
	if charStart < topStart+topSize || charSize == 0 || charStart+charSize > len(data) {
		return nil, fmt.Errorf("invalid CFF charstrings")
	}
	matrix, err := readCFFMatrix(dict, [6]float64{0.001, 0, 0, 0.001, 0, 0})
	if err != nil {
		return nil, err
	}
	if unitsPerEm == 0 {
		unitsPerEm = cffUnitsPerEm(matrix)
	}
	if unitsPerEm < 16 || unitsPerEm > 16384 {
		return nil, fmt.Errorf("invalid CFF design units")
	}
	var transform *[6]float64
	for i := range matrix {
		matrix[i] *= float64(unitsPerEm)
	}
	if !isIdentityCFFMatrix(matrix) {
		transform = &matrix
	}
	chars, widths, parsedFont, changed, err := normalizeType2ProgramsMatrixWithWidths(data, transform)
	if err != nil {
		return nil, err
	}
	if _, cid := dict[1230]; !cid {
		for op := 1231; op <= 1238; op++ {
			if _, exists := dict[op]; exists {
				delete(dict, op)
				changed = true
			}
		}
	}
	if transform != nil {
		scale := 1 / float64(unitsPerEm)
		dict[1207] = []float64{scale, 0, 0, scale, 0, 0}
		if _, cid := dict[1230]; !cid {
			dict[18] = []float64{0, 0}
		}
		if err := transformCFFBounds(dict, matrix); err != nil {
			return nil, err
		}
		changed = true
	}
	var explicitCharset []byte
	if charset := dict[15]; len(charset) == 1 && (charset[0] == 1 || charset[0] == 2) {
		sids, _, _, _, ok := getCFFCharsetInfo(data, len(chars))
		if !ok {
			return nil, fmt.Errorf("invalid CFF charset")
		}
		explicitCharset = make([]byte, 1+2*(len(sids)-1))
		for gid := 1; gid < len(sids); gid++ {
			binary.BigEndian.PutUint16(explicitCharset[1+2*(gid-1):], uint16(sids[gid]))
		}
		changed = true
	}
	if !changed {
		markCFFClean(data, reqUnits, cffStageNormalized)
		if reqUnits != unitsPerEm {
			markCFFClean(data, unitsPerEm, cffStageNormalized)
		}
		if parsedFont != nil && widths != nil {
			storeCFFParsed(data, parsedFont, widths)
		}
		return data, nil
	}
	var out []byte
	if ros, cid := dict[1230]; cid {
		fdArrOff, err := cffDictOffset(data, dict, 1236)
		if err != nil {
			return nil, err
		}
		fds, _, err := readType2Index(data, fdArrOff)
		if err != nil || len(fds) != 1 {
			return nil, fmt.Errorf("CID CFF requires FD normalization")
		}
		fdDict, err := readCFFDict(fds[0])
		if err != nil {
			return nil, err
		}
		var privData, localData []byte
		if transform == nil && len(fdDict[18]) == 2 && fdDict[18][0] > 0 {
			pDict, err := readType2Private(data, fdDict[18], &type2Font{})
			if err != nil {
				return nil, err
			}
			if values := pDict[19]; len(values) != 0 {
				start := int(fdDict[18][1]) + int(values[0])
				_, end, err := readType2Index(data, start)
				if err != nil {
					return nil, err
				}
				localData = data[start:end]
				pDict[19] = []float64{0}
				converged := false
				for range 16 {
					length := len(encodeCFFDict(pDict))
					if pDict[19][0] == float64(length) {
						converged = true
						break
					}
					pDict[19][0] = float64(length)
				}
				if !converged {
					return nil, fmt.Errorf("CFF private subrs offset did not converge")
				}
			}
			privData = encodeCFFDict(pDict)
		}
		_, stringEnd, err := readType2Index(data, topStart+topSize)
		if err != nil {
			return nil, err
		}
		_, globalEnd, err := readType2Index(data, stringEnd)
		if err != nil {
			return nil, err
		}
		encodedChars, err := encodeCFFIndexChecked(chars)
		if err != nil {
			return nil, err
		}
		cidCharset := readRawCFFCharset(data, dict, len(chars))
		fdExtra := maps.Clone(fdDict)
		delete(fdExtra, 18)
		if transform != nil {
			delete(fdExtra, 1207)
		}
		out, err = encodeSanitizedCIDCFF(data[:headerEnd], data[headerEnd:topStart], dict, slices.Clone(ros), data[topStart+topSize:stringEnd], data[stringEnd:globalEnd], len(chars), cidCharset, encodedChars, fdExtra, privData, localData)
	} else {
		out, err = replaceCFFCharstrings(data, dict, topStart, topSize, charStart, charSize, chars, explicitCharset)
	}
	if err != nil {
		return nil, err
	}
	storeCFFCleanResult(data, out, unitsPerEm, cffStageNormalized)
	if reqUnits != unitsPerEm {
		storeCFFCleanResult(data, out, reqUnits, cffStageNormalized)
	}
	if widths != nil {
		if outFont, parseErr := readType2FontDirect(out); parseErr == nil {
			storeCFFParsed(out, outFont, widths)
		}
	}
	return out, nil
}

// SanitizeCFF 尝试清洗CFF数据，转换CID字体并合并FontMatrix
// 入参: data 原始CFF数据
// 返回: []byte 清洗后的CFF数据副本, error 错误信息
func SanitizeCFF(data []byte) ([]byte, error) {
	out, err := sanitizeCFFReadOnly(data)
	if err != nil {
		return nil, err
	}
	return bytes.Clone(out), nil
}

// sanitizeCFFReadOnly 清洗CFF数据并返回可供内部只读零拷贝复用的结果切片
// 入参: data 原始CFF数据
// 返回: []byte 清洗后的只读CFF数据, error 错误信息
func sanitizeCFFReadOnly(data []byte) ([]byte, error) {
	if cached, ok := lookupCFFClean(data, 0, cffStageSanitized); ok {
		return cached, nil
	}
	if !isBareCFFData(data) {
		return nil, fmt.Errorf("invalid CFF header")
	}
	hdrSize := int(data[2])
	offset := hdrSize
	names, end, err := readType2Index(data, offset)
	if err != nil {
		return nil, err
	}
	if len(names) != 1 {
		return nil, fmt.Errorf("multi-font cff not supported")
	}
	nameIndexData := data[offset:end]
	tops, end, err := readType2Index(data, end)
	if err != nil {
		return nil, err
	}
	if len(tops) != 1 {
		return nil, fmt.Errorf("top dict count != 1")
	}
	_, stringEnd, err := readType2Index(data, end)
	if err != nil {
		return nil, err
	}
	stringIndexData := data[end:stringEnd]
	_, globalEnd, err := readType2Index(data, stringEnd)
	if err != nil {
		return nil, err
	}
	globalSubrIndexData := data[stringEnd:globalEnd]
	topDict, err := readCFFDict(tops[0])
	if err != nil {
		return nil, err
	}
	kind, err := cffCharstringType(topDict)
	if err != nil {
		return nil, err
	}
	if _, isCID := topDict[1230]; !isCID {
		result := data
		if kind == 1 {
			result, err = normalizeCFFType1(data, topDict)
			if err != nil {
				return nil, err
			}
		} else {
			private, err := readType2Private(data, topDict[18], &type2Font{})
			if err != nil {
				return nil, err
			}
			count := len(private)
			if err := normalizeCFFPrivate(private); err != nil {
				return nil, err
			}
			if len(private) != count {
				font, err := readType2Font(data)
				if err != nil {
					return nil, err
				}
				result, err = rebuildNamedCFF(data, font, font.chars, nil, false)
				if err != nil {
					return nil, err
				}
			}
		}
		if int(result[2]) != 4 {
			out, err := normalizeCFFHeader(result)
			if err == nil {
				storeCFFCleanResult(data, out, 0, cffStageSanitized)
			}
			return out, err
		}
		storeCFFCleanResult(data, result, 0, cffStageSanitized)
		return result, nil
	}
	fdArrOff, err := cffDictOffset(data, topDict, 1236)
	if err != nil {
		return nil, err
	}
	fdItems, _, err := readType2Index(data, fdArrOff)
	if err != nil {
		return nil, err
	}
	fdCount := len(fdItems)
	if fdCount != 1 {
		return sanitizeMultiFDCFF(data, nameIndexData, topDict, stringIndexData, globalSubrIndexData, fdArrOff, fdCount)
	}
	fontDict, err := readCFFDict(fdItems[0])
	if err != nil {
		return nil, err
	}
	fdMatrix, err := readCFFMatrix(fontDict, [6]float64{1, 0, 0, 1, 0, 0})
	if err != nil {
		return nil, err
	}
	_, topHasMatrix := topDict[1207]
	_, fdHasMatrix := fontDict[1207]
	if kind == 1 || !isIdentityCFFMatrix(fdMatrix) || !topHasMatrix && fdHasMatrix {
		return sanitizeMultiFDCFF(data, nameIndexData, topDict, stringIndexData, globalSubrIndexData, fdArrOff, fdCount)
	}
	charStringsOff, err := cffDictOffset(data, topDict, 17)
	if err != nil {
		return nil, err
	}
	chars, charEnd, err := readType2Index(data, charStringsOff)
	if err != nil || len(chars) == 0 {
		return nil, fmt.Errorf("invalid CFF charstrings")
	}
	selectOffset, err := cffDictOffset(data, topDict, 1237)
	if err != nil {
		return nil, err
	}
	if _, err := readType2FDSelect(data, selectOffset, len(chars), 1); err != nil {
		return nil, err
	}
	pDict, err := readType2Private(data, fontDict[18], &type2Font{})
	if err != nil {
		return nil, err
	}
	var localSubrData []byte
	if values := pDict[19]; len(values) != 0 {
		start := int(fontDict[18][1]) + int(values[0])
		_, end, err := readType2Index(data, start)
		if err != nil {
			return nil, err
		}
		localSubrData = data[start:end]
	}
	charStringsData := data[charStringsOff:charEnd]
	ros := slices.Clone(topDict[1230])
	cidCharset := readRawCFFCharset(data, topDict, len(chars))
	for op := 1230; op <= 1238; op++ {
		delete(topDict, op)
	}
	delete(topDict, 15)
	delete(topDict, 16)
	var finalPrivData []byte
	if len(pDict) > 0 {
		if err := normalizeCFFPrivate(pDict); err != nil {
			return nil, err
		}
		if _, ok := pDict[19]; ok || len(localSubrData) > 0 {
			pDict[19] = []float64{0}
			converged := false
			for range 16 {
				length := len(encodeCFFDict(pDict))
				if pDict[19][0] == float64(length) {
					converged = true
					break
				}
				pDict[19][0] = float64(length)
			}
			if !converged {
				return nil, fmt.Errorf("CFF private subrs offset did not converge")
			}
		}
		finalPrivData = encodeCFFDict(pDict)
	}
	var out []byte
	if len(chars)-1 > 64999 && len(ros) == 3 {
		out, err = encodeSanitizedCIDCFF([]byte{1, 0, 4, 4}, nameIndexData, topDict, ros, stringIndexData, globalSubrIndexData, len(chars), cidCharset, charStringsData, nil, finalPrivData, localSubrData)
	} else {
		var charsetData []byte
		stringIndexData, charsetData, err = sanitizedCFFCharset(stringIndexData, len(chars))
		if err != nil {
			return nil, err
		}
		out, err = encodeSanitizedCFF([]byte{1, 0, 4, 4}, nameIndexData, topDict, stringIndexData, globalSubrIndexData, charsetData, charStringsData, finalPrivData, localSubrData)
	}
	if err != nil {
		return nil, err
	}
	storeCFFCleanResult(data, out, 0, cffStageSanitized)
	return out, nil
}

// GetCFFCIDRuneMap 获取CID到包装字体字符的映射
// 入参: data CFF或OpenType字体数据
// 返回: map[uint16]rune CID映射
func GetCFFCIDRuneMap(data []byte) map[uint16]rune {
	cffData := getCFFData(data)
	if cffData == nil {
		return nil
	}
	numGlyphs, err := parseCFFAndCountGlyphs(cffData)
	if err != nil {
		return nil
	}
	sids, registry, ordering, stringIndexOff, ok := getCFFCharsetInfo(cffData, numGlyphs)
	if !ok || registry == "" {
		return nil
	}
	var gidRunes map[uint16]rune
	if !hasUsableSFNTCmap(data) {
		mapping := cffCharsetMapping(cffData, sids, registry, ordering, stringIndexOff)
		if len(mapping) != 0 {
			gidRunes = make(map[uint16]rune, len(mapping))
			for run, gid := range mapping {
				if run != PackedGlyphRune(gid) {
					gidRunes[gid] = run
				}
			}
		}
	}
	result := make(map[uint16]rune, max(0, len(sids)-1))
	for gid, cid := range sids {
		if gid == 0 || cid < 0 || cid > 0xFFFF {
			continue
		}
		if run, ok := gidRunes[uint16(gid)]; ok {
			result[uint16(cid)] = run
		} else {
			result[uint16(cid)] = PackedGlyphRune(uint16(gid))
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// hasUsableSFNTCmap 判断SFNT字体是否自带非空的可用Unicode字符映射表
// 入参: data 字体数据
// 返回: bool 是否含有效字符映射
func hasUsableSFNTCmap(data []byte) bool {
	if isBareCFFData(data) || len(data) < 12 {
		return false
	}
	tables, err := FileTables(data, 0)
	if err != nil {
		return false
	}
	cmap := tables["cmap"]
	return hasUsableCmap(cmap) && len(ParseCmapMappings(cmap)) > 0
}

// CFFCIDToGID 返回CID编码CFF字体的CID到GID反查表，非CID字体返回nil
// 入参: data CFF或OpenType字体数据
// 返回: map[uint16]uint16 CID到GID映射
func CFFCIDToGID(data []byte) map[uint16]uint16 {
	return cffCIDToGIDFromCFF(getCFFData(data))
}

// cffCIDToGIDFromCFF 从已提取的CFF表构造CID到GID反查表，非CID字体返回nil
// 入参: cffData 裸CFF数据
// 返回: map[uint16]uint16 CID到GID映射
func cffCIDToGIDFromCFF(cffData []byte) map[uint16]uint16 {
	if cffData == nil {
		return nil
	}
	numGlyphs, err := parseCFFAndCountGlyphs(cffData)
	if err != nil || numGlyphs <= 0 {
		return nil
	}
	sids, registry, _, _, ok := getCFFCharsetInfo(cffData, numGlyphs)
	if !ok || registry == "" {
		return nil
	}
	result := make(map[uint16]uint16, len(sids))
	for gid, cid := range sids {
		if gid > 0 && gid <= 0xFFFF && cid >= 0 && cid <= 0xFFFF {
			result[uint16(cid)] = uint16(gid)
		}
	}
	return result
}

// replaceCFFCharstrings 替换字形索引并调整后续数据及顶层字典的偏移
// 入参: data 原始字体, dict 输出字典, topStart 顶层索引起点, topSize 顶层索引大小, charStart 字形索引起点, charSize 字形索引大小, chars 字形程序, explicitCharset 追加字符集
// 返回: []byte 重建后的字体数据, error 索引编码或收敛错误
func replaceCFFCharstrings(data []byte, dict cffDict, topStart, topSize, charStart, charSize int, chars [][]byte, explicitCharset []byte) ([]byte, error) {
	if topStart < 0 || topSize <= 0 || topStart+topSize > len(data) || charStart < topStart+topSize || charSize <= 0 || charStart+charSize > len(data) {
		return nil, fmt.Errorf("invalid CFF section bounds")
	}
	encodedChars, err := encodeCFFIndexChecked(chars)
	if err != nil {
		return nil, err
	}
	topEnd := topStart + topSize
	topData, _ := getCFFIndexData(data, topStart)
	if topData == nil {
		return nil, fmt.Errorf("invalid CFF top dictionary")
	}
	originalDict, err := readCFFDict(topData)
	if err != nil {
		return nil, err
	}
	for _, op := range []int{15, 16, 17, 1236, 1237} {
		if op == 15 && explicitCharset != nil {
			continue
		}
		values := dict[op]
		if len(values) != 1 || op == 15 && values[0] <= 2 || op == 16 && values[0] <= 1 {
			continue
		}
		if original := originalDict[op]; len(original) < 1 || !finite(original[0]) {
			return nil, fmt.Errorf("invalid original CFF dictionary offset %d", op)
		}
	}
	if values := dict[18]; len(values) == 2 && values[0] != 0 {
		if original := originalDict[18]; len(original) < 2 || !finite(original[1]) {
			return nil, fmt.Errorf("invalid original CFF private dictionary offset")
		}
	}
	newTop, err := encodeCFFIndexChecked([][]byte{encodeCFFDict(dict)})
	if err != nil {
		return nil, err
	}
	converged := false
	for range 32 {
		shift := len(newTop) - topSize
		shiftTail := shift + len(encodedChars) - charSize
		for _, op := range []int{15, 16, 17, 1236, 1237} {
			if op == 15 && explicitCharset != nil {
				target := len(data) + shiftTail
				if target < 0 {
					return nil, fmt.Errorf("invalid CFF charset offset %d", target)
				}
				dict[op] = []float64{float64(target)}
				continue
			}
			values := dict[op]
			if len(values) != 1 || op == 15 && values[0] <= 2 || op == 16 && values[0] <= 1 {
				continue
			}
			original := originalDict[op]
			offset := int(original[0])
			if offset >= charStart+charSize {
				target := offset + shiftTail
				if target < 0 {
					return nil, fmt.Errorf("invalid CFF offset %d for operator %d", target, op)
				}
				dict[op] = []float64{float64(target)}
			} else if offset >= topEnd {
				target := offset + shift
				if target < 0 {
					return nil, fmt.Errorf("invalid CFF offset %d for operator %d", target, op)
				}
				dict[op] = []float64{float64(target)}
			}
		}
		if values := dict[18]; len(values) == 2 && values[0] != 0 {
			original := originalDict[18]
			offset := int(original[1])
			if offset >= charStart+charSize {
				target := offset + shiftTail
				if target < 0 {
					return nil, fmt.Errorf("invalid CFF private offset %d", target)
				}
				dict[18] = []float64{values[0], float64(target)}
			} else if offset >= topEnd {
				target := offset + shift
				if target < 0 {
					return nil, fmt.Errorf("invalid CFF private offset %d", target)
				}
				dict[18] = []float64{values[0], float64(target)}
			}
		}
		updated, err := encodeCFFIndexChecked([][]byte{encodeCFFDict(dict)})
		if err != nil {
			return nil, err
		}
		if len(updated) == len(newTop) {
			newTop = updated
			converged = true
			break
		}
		newTop = updated
	}
	if !converged {
		return nil, fmt.Errorf("CFF top dictionary offsets did not converge")
	}
	result := make([]byte, 0, len(data)+len(newTop)-topSize+len(encodedChars)-charSize+len(explicitCharset))
	result = append(result, data[:topStart]...)
	result = append(result, newTop...)
	result = append(result, data[topEnd:charStart]...)
	result = append(result, encodedChars...)
	result = append(result, data[charStart+charSize:]...)
	result = append(result, explicitCharset...)
	return result, nil
}

// normalizeCFFPrivate 移除废弃的加粗阈值及未加密标记，拒绝加密字形程序
// 入参: dict 私有字典
// 返回: error 不支持的旧版行为
func normalizeCFFPrivate(dict cffDict) error {
	if values, ok := dict[1215]; ok {
		if len(values) != 1 || !finite(values[0]) {
			return fmt.Errorf("invalid legacy CFF bold threshold")
		}
		delete(dict, 1215)
	}
	if values, ok := dict[1216]; ok {
		if len(values) != 1 || values[0] != -1 {
			return fmt.Errorf("unsupported legacy CFF private operator 1216")
		}
		delete(dict, 1216)
	}
	return nil
}

// sanitizeMultiFDCFF 清洗多FD的CID CFF数据
// 入参: data 原始CFF数据, nameIndexData 名称索引, topDict 顶层字典, stringIndexData 字符串索引, globalSubrIndexData 全局子程序索引, fdArrOff FDArray偏移, fdCount FD数量
// 返回: []byte 清洗后的CFF数据, error 错误信息
func sanitizeMultiFDCFF(data []byte, nameIndexData []byte, topDict cffDict, stringIndexData []byte, globalSubrIndexData []byte, fdArrOff int, fdCount int) ([]byte, error) {
	kind, err := cffCharstringType(topDict)
	if err != nil {
		return nil, err
	}
	charStringsOff, err := cffDictOffset(data, topDict, 17)
	if err != nil {
		return nil, err
	}
	charStrings, _, err := readType2Index(data, charStringsOff)
	if err != nil {
		return nil, err
	}
	if len(charStrings) == 0 {
		return nil, fmt.Errorf("missing charstrings")
	}
	fdSelectVals := topDict[1237]
	if len(fdSelectVals) != 1 || !finite(fdSelectVals[0]) || fdSelectVals[0] < 0 || fdSelectVals[0] >= float64(len(data)) || fdSelectVals[0] != math.Trunc(fdSelectVals[0]) {
		return nil, fmt.Errorf("invalid CFF FDSelect offset")
	}
	fdSelect, err := readType2FDSelect(data, int(fdSelectVals[0]), len(charStrings), fdCount)
	if err != nil {
		return nil, err
	}
	globalSubrs, _, err := readType2Index(globalSubrIndexData, 0)
	if err != nil {
		return nil, err
	}
	fdItems, _, err := readType2Index(data, fdArrOff)
	if err != nil {
		return nil, err
	}
	if len(fdItems) != fdCount {
		return nil, fmt.Errorf("invalid CFF FDArray count")
	}
	fonts := make([]type2Font, fdCount)
	var type1Fonts []*Type1Program
	if kind == 1 {
		type1Fonts = make([]*Type1Program, fdCount)
	}
	fontDicts := make([]cffDict, fdCount)
	fdMatrices := make([][6]float64, fdCount)
	fdHasMatrices := make([]bool, fdCount)
	for fd, item := range fdItems {
		fontDict, dictErr := readCFFDict(item)
		if dictErr != nil {
			return nil, dictErr
		}
		fdMatrix, matrixErr := readCFFMatrix(fontDict, [6]float64{1, 0, 0, 1, 0, 0})
		if matrixErr != nil {
			return nil, fmt.Errorf("CFF font dictionary %d: %w", fd, matrixErr)
		}
		fontDicts[fd] = fontDict
		fdMatrices[fd] = fdMatrix
		_, fdHasMatrices[fd] = fontDict[1207]
	}
	privateDicts := make([]cffDict, fdCount)
	combined := make([][6]float64, fdCount)
	matrices := make([][6]float64, fdCount)
	transformed := false
	topMatrix, err := readCFFMatrix(topDict, [6]float64{0.001, 0, 0, 0.001, 0, 0})
	if err != nil {
		return nil, err
	}
	_, topHasMatrix := topDict[1207]
	firstMatrixFD := -1
	for fd := range fdCount {
		baseMatrix := topMatrix
		if !topHasMatrix && fdHasMatrices[fd] {
			baseMatrix = [6]float64{1, 0, 0, 1, 0, 0}
		}
		combined[fd], err = readCFFMatrix(cffDict{1207: multiplyAffine(baseMatrix[:], fdMatrices[fd][:])}, [6]float64{})
		if err != nil {
			return nil, fmt.Errorf("CFF font dictionary %d: %w", fd, err)
		}
		if firstMatrixFD < 0 && fdHasMatrices[fd] {
			firstMatrixFD = fd
		}
	}
	units := cffUnitsPerEm(topMatrix)
	if firstMatrixFD >= 0 {
		units = cffUnitsPerEm(combined[firstMatrixFD])
	}
	for fd := range fdCount {
		fonts[fd] = type2Font{data: data, chars: charStrings, globals: globalSubrs, seed: 1}
		fontDict := fontDicts[fd]
		scaled := combined[fd]
		for i := range scaled {
			scaled[i] *= float64(units)
		}
		matrices[fd], err = readCFFMatrix(cffDict{1207: scaled[:]}, [6]float64{})
		if err != nil {
			return nil, fmt.Errorf("CFF font dictionary %d: %w", fd, err)
		}
		transformed = transformed || !isIdentityCFFMatrix(matrices[fd])
		privateDicts[fd], err = readType2Private(data, fontDict[18], &fonts[fd])
		if err != nil {
			return nil, fmt.Errorf("CFF font dictionary %d: %w", fd, err)
		}
		if err := normalizeCFFPrivate(privateDicts[fd]); err != nil {
			return nil, fmt.Errorf("CFF font dictionary %d: %w", fd, err)
		}
		if kind == 1 {
			type1Fonts[fd], err = readCFFType1Program(data, charStrings, fontDict[18], true)
			if err != nil {
				return nil, fmt.Errorf("CFF font dictionary %d: %w", fd, err)
			}
			fonts[fd].def, fonts[fd].nominal = 0, 0
		}
	}
	target := &fonts[0]
	if transformed {
		target = &type2Font{}
	}
	scratch := acquireCFFSanitizeScratch(len(data), len(charStrings))
	defer releaseCFFSanitizeScratch(scratch)
	arena := scratch.arena
	ends := scratch.ends
	var stack [48]float64
	var steps int
	widths := make([]float64, len(charStrings))
	widthsValid := true
	for gid, cs := range charStrings {
		font := &fonts[fdSelect[gid]]
		if kind == 1 {
			cs, err = type1Fonts[fdSelect[gid]].outline(type1Glyph{name: fmt.Sprintf("gid%d", gid), data: cs})
			if err != nil {
				return nil, err
			}
		}
		steps = 0
		baseOff := len(arena)
		state := type2State{font: font, args: stack[:0], widthTarget: target, width: font.def, seed: font.seed + uint64(gid), steps: &steps, out: &arena, outBase: baseOff, stripHints: true}
		if !isIdentityCFFMatrix(matrices[fdSelect[gid]]) {
			state.matrix = &matrices[fdSelect[gid]]
		}
		cs = normalizeCFFCharstring(cs)
		if _, err := state.run(cs, 0); err != nil {
			return nil, fmt.Errorf("CFF glyph %d: %w", gid, err)
		}
		if !state.widthSet && font.def != target.def {
			widthsValid = false
		}
		w := state.width
		if state.matrix != nil {
			w *= state.matrix[0]
		}
		widths[gid] = w
		ends = append(ends, len(arena))
	}
	scratch.arena = arena
	scratch.ends = ends
	ros := slices.Clone(topDict[1230])
	cidCharset := readRawCFFCharset(data, topDict, len(charStrings))
	for op := 1230; op <= 1238; op++ {
		delete(topDict, op)
	}
	delete(topDict, 15)
	delete(topDict, 16)
	delete(topDict, 1206)
	if transformed || firstMatrixFD >= 0 {
		scale := 1 / float64(units)
		topDict[1207] = []float64{scale, 0, 0, scale, 0, 0}
		var boundsMatrix [6]float64
		if firstMatrixFD >= 0 {
			boundsMatrix = matrices[firstMatrixFD]
		} else {
			boundsMatrix = topMatrix
			for i := range boundsMatrix {
				boundsMatrix[i] *= float64(units)
			}
		}
		if !isIdentityCFFMatrix(boundsMatrix) {
			if err := transformCFFBounds(topDict, boundsMatrix); err != nil {
				return nil, err
			}
		}
	}
	privateDict := make(cffDict)
	for _, pd := range privateDicts[:min(1, len(privateDicts))] {
		for k, v := range pd {
			privateDict[k] = v
		}
	}
	delete(privateDict, 19)
	if transformed || kind == 1 {
		privateDict = cffDict{20: {0}, 21: {0}}
	}
	if err := normalizeCFFPrivate(privateDict); err != nil {
		return nil, err
	}
	finalPrivData := encodeCFFDict(privateDict)
	charPayload, err := makeCFFArenaPayload(arena, ends)
	if err != nil {
		return nil, err
	}
	numGlyphs := len(ends)
	var out []byte
	if numGlyphs-1 > 64999 && len(ros) == 3 {
		out, err = encodeSanitizedCIDCFFPayload([]byte{1, 0, 4, 4}, nameIndexData, topDict, ros, stringIndexData, []byte{0, 0}, numGlyphs, cidCharset, charPayload, nil, finalPrivData, nil)
	} else {
		var charsetData []byte
		stringIndexData, charsetData, err = sanitizedCFFCharset(stringIndexData, numGlyphs)
		if err != nil {
			return nil, err
		}
		out, err = encodeSanitizedCFFPayload([]byte{1, 0, 4, 4}, nameIndexData, topDict, stringIndexData, []byte{0, 0}, charsetData, charPayload, finalPrivData, nil)
	}
	if err != nil {
		return nil, err
	}
	storeCFFCleanResult(data, out, 0, cffStageSanitized)
	storeCFFCleanResult(data, out, 0, cffStageSanitizedNormalized)
	storeCFFCleanResult(data, out, units, cffStageSanitizedNormalized)
	markCFFClean(out, 0, cffStageNormalized)
	markCFFClean(out, units, cffStageNormalized)
	if widthsValid {
		if outFont, parseErr := readType2FontDirect(out); parseErr == nil {
			storeCFFParsed(out, outFont, widths)
		}
	}
	return out, nil
}

// normalizeCFFHeader 将带扩展字节的合法非CID CFF头部规范化为标准4字节头并重算顶层偏移
// 入参: data 原始非CID CFF数据
// 返回: []byte 规范化后的CFF数据, error 错误信息
func normalizeCFFHeader(data []byte) ([]byte, error) {
	if !isBareCFFData(data) {
		return nil, fmt.Errorf("invalid CFF header")
	}
	hdrSize := int(data[2])
	_, nameSize := getCFFIndexCount(data, hdrSize)
	if nameSize <= 0 {
		return nil, fmt.Errorf("invalid CFF name index")
	}
	topStart := hdrSize + nameSize
	topData, topSize := getCFFIndexData(data, topStart)
	if topData == nil || topStart+topSize > len(data) {
		return nil, fmt.Errorf("invalid CFF top dictionary")
	}
	originalDict, err := readCFFDict(topData)
	if err != nil {
		return nil, err
	}
	dict := make(cffDict, len(originalDict))
	for op, vals := range originalDict {
		dict[op] = append([]float64(nil), vals...)
	}
	topEnd := topStart + topSize
	newTop, err := encodeCFFIndexChecked([][]byte{encodeCFFDict(dict)})
	if err != nil {
		return nil, err
	}
	converged := false
	for range 32 {
		shift := (4 - hdrSize) + (len(newTop) - topSize)
		for _, op := range []int{15, 16, 17} {
			values := originalDict[op]
			if len(values) != 1 || op == 15 && values[0] <= 2 || op == 16 && values[0] <= 1 {
				continue
			}
			offset := int(values[0])
			if offset >= topEnd {
				target := offset + shift
				if target < 0 {
					return nil, fmt.Errorf("invalid CFF header offset %d for operator %d", target, op)
				}
				dict[op] = []float64{float64(target)}
			}
		}
		if values := originalDict[18]; len(values) == 2 && values[0] != 0 {
			offset := int(values[1])
			if offset >= topEnd {
				target := offset + shift
				if target < 0 {
					return nil, fmt.Errorf("invalid CFF header private offset %d", target)
				}
				dict[18] = []float64{values[0], float64(target)}
			}
		}
		updated, err := encodeCFFIndexChecked([][]byte{encodeCFFDict(dict)})
		if err != nil {
			return nil, err
		}
		if len(updated) == len(newTop) {
			newTop = updated
			converged = true
			break
		}
		newTop = updated
	}
	if !converged {
		return nil, fmt.Errorf("CFF header offsets did not converge")
	}
	result := make([]byte, 0, 4+nameSize+len(newTop)+len(data)-topEnd)
	result = append(result, 1, 0, 4, 4)
	result = append(result, data[hdrSize:topStart]...)
	result = append(result, newTop...)
	result = append(result, data[topEnd:]...)
	return result, nil
}

// sanitizedCFFCharset 为转换后的非CID字体生成显式字符集并按需补充字符串索引
// 入参: stringIndexData 原始字符串索引, numGlyphs 字形总数
// 返回: []byte 字符串索引数据, []byte 字符集数据, error 超限或索引错误
func sanitizedCFFCharset(stringIndexData []byte, numGlyphs int) ([]byte, []byte, error) {
	if numGlyphs <= 1 {
		return stringIndexData, nil, nil
	}
	const maxCFFSID = 64999
	if numGlyphs-1 > maxCFFSID {
		return nil, nil, fmt.Errorf("CFF glyph count %d exceeds maximum SID %d", numGlyphs, maxCFFSID)
	}
	nLeft := numGlyphs - 2
	singleRange := []byte{2, 0, 1, byte(nLeft >> 8), byte(nLeft)}
	maxStd := len(cffStandardStrings) - 1
	if numGlyphs-1 <= maxStd {
		return stringIndexData, singleRange, nil
	}
	origStrings, _, err := readType2Index(stringIndexData, 0)
	if err != nil {
		return nil, nil, err
	}
	if len(origStrings) > maxCFFSID-maxStd {
		return nil, nil, fmt.Errorf("CFF string index exceeds maximum SID %d", maxCFFSID)
	}
	extendStrings := func(startSID, count int) ([]byte, error) {
		combined := make([][]byte, len(origStrings)+count)
		copy(combined, origStrings)
		strBuf := make([]byte, 0, count*7)
		for i := range count {
			start := len(strBuf)
			strBuf = append(strBuf, 'g')
			strBuf = strconv.AppendInt(strBuf, int64(startSID+i), 10)
			combined[len(origStrings)+i] = strBuf[start:len(strBuf)]
		}
		return encodeCFFIndexChecked(combined)
	}
	if numGlyphs-1+len(origStrings) <= maxCFFSID {
		extended, err := extendStrings(maxStd+1, numGlyphs-1-maxStd)
		if err != nil {
			return nil, nil, err
		}
		if len(origStrings) == 0 {
			return extended, singleRange, nil
		}
		stdLeft := maxStd - 1
		first2 := maxStd + 1 + len(origStrings)
		nLeft2 := numGlyphs - 2 - maxStd
		return extended, []byte{2, 0, 1, byte(stdLeft >> 8), byte(stdLeft), byte(first2 >> 8), byte(first2), byte(nLeft2 >> 8), byte(nLeft2)}, nil
	}
	if need := numGlyphs - 1 - maxStd - len(origStrings); need > 0 {
		extended, err := extendStrings(maxStd+1+len(origStrings), need)
		if err != nil {
			return nil, nil, err
		}
		stringIndexData = extended
	}
	return stringIndexData, singleRange, nil
}

// encodeSanitizedCFF 按字典编码长度收敛偏移并组装规范化字体
// 入参: header 头部, names 名称索引, dict 顶层字典, strings 字符串索引, globals 全局子程序索引, charset 字符集, chars 字形索引, private 私有字典, locals 局部子程序索引
// 返回: []byte CFF字体数据, error 索引编码错误
func encodeSanitizedCFF(header, names []byte, dict cffDict, strings, globals, charset, chars, private, locals []byte) ([]byte, error) {
	return encodeSanitizedCFFPayload(header, names, dict, strings, globals, charset, cffIndexPayload{raw: chars, size: len(chars)}, private, locals)
}

// encodeSanitizedCFFPayload 按字典编码长度收敛偏移并一次性分配组装规范化字体
// 入参: header 头部, names 名称索引, dict 顶层字典, strings 字符串索引, globals 全局子程序索引, charset 字符集, chars 字形索引载荷, private 私有字典, locals 局部子程序索引
// 返回: []byte CFF字体数据, error 索引编码错误
func encodeSanitizedCFFPayload(header, names []byte, dict cffDict, strings, globals, charset []byte, chars cffIndexPayload, private, locals []byte) ([]byte, error) {
	if len(charset) > 0 {
		dict[15] = []float64{0}
	}
	dict[17] = []float64{0}
	dict[18] = []float64{float64(len(private)), 0}
	prefix := len(header) + len(names) + len(strings) + len(globals)
	var top []byte
	converged := false
	for range 16 {
		var err error
		top, err = encodeCFFIndexChecked([][]byte{encodeCFFDict(dict)})
		if err != nil {
			return nil, err
		}
		charsetOffset := prefix + len(top)
		charOffset := charsetOffset + len(charset)
		privateOffset := charOffset + chars.size
		if (len(charset) == 0 || dict[15][0] == float64(charsetOffset)) && dict[17][0] == float64(charOffset) && dict[18][1] == float64(privateOffset) {
			converged = true
			break
		}
		if len(charset) > 0 {
			dict[15][0] = float64(charsetOffset)
		}
		dict[17][0] = float64(charOffset)
		dict[18][1] = float64(privateOffset)
	}
	if !converged {
		return nil, fmt.Errorf("CFF offsets did not converge")
	}
	total := prefix + len(top) + len(charset) + chars.size + len(private) + len(locals)
	out := make([]byte, total)
	pos := 0
	pos += copy(out[pos:], header)
	pos += copy(out[pos:], names)
	pos += copy(out[pos:], top)
	pos += copy(out[pos:], strings)
	pos += copy(out[pos:], globals)
	pos += copy(out[pos:], charset)
	pos += chars.writeTo(out[pos : pos+chars.size])
	pos += copy(out[pos:], private)
	copy(out[pos:], locals)
	return out, nil
}

// readRawCFFCharset 从原始CFF字典提取有效CID/SID字符集并编码为紧凑格式
// 入参: data 原始CFF字节, dict 顶层字典, numGlyphs 字形总数
// 返回: []byte 编码后的字符集，无有效自定义字符集时返回nil
func readRawCFFCharset(data []byte, dict cffDict, numGlyphs int) []byte {
	off, err := cffDictOffset(data, dict, 15)
	if err != nil || off <= 2 {
		return nil
	}
	ids, err := parseCFFCharset(data, off, numGlyphs)
	if err != nil || len(ids) != numGlyphs {
		return nil
	}
	return encodeCFFSubsetCharset(ids)
}

// encodeSanitizedCIDCFF 按单字体字典格式组装字形数超SID上限的标准CID CFF字体
// 入参: header 头部, names 名称索引, dict 顶层字典, ros 注册排序补充信息, strings 字符串索引, globals 全局子程序索引, numGlyphs 字形总数, charset 可选字符集字节, chars 字形索引, fdExtra 可选FD附加字段, private 私有字典, locals 局部子程序索引
// 返回: []byte CID CFF字体数据, error 字形数或偏移错误
func encodeSanitizedCIDCFF(header, names []byte, dict cffDict, ros []float64, strings, globals []byte, numGlyphs int, charset, chars []byte, fdExtra cffDict, private, locals []byte) ([]byte, error) {
	return encodeSanitizedCIDCFFPayload(header, names, dict, ros, strings, globals, numGlyphs, charset, cffIndexPayload{raw: chars, size: len(chars)}, fdExtra, private, locals)
}

// encodeSanitizedCIDCFFPayload 按单字体字典格式一次性分配组装标准CID CFF字体
// 入参: header 头部, names 名称索引, dict 顶层字典, ros 注册排序补充信息, strings 字符串索引, globals 全局子程序索引, numGlyphs 字形总数, charset 可选字符集字节, chars 字形索引载荷, fdExtra 可选FD附加字段, private 私有字典, locals 局部子程序索引
// 返回: []byte CID CFF字体数据, error 字形数或偏移错误
func encodeSanitizedCIDCFFPayload(header, names []byte, dict cffDict, ros []float64, strings, globals []byte, numGlyphs int, charset []byte, chars cffIndexPayload, fdExtra cffDict, private, locals []byte) ([]byte, error) {
	if numGlyphs < 2 || numGlyphs > 65535 {
		return nil, fmt.Errorf("invalid CID CFF glyph count %d", numGlyphs)
	}
	delete(dict, 18)
	dict[1230] = ros
	dict[1234] = []float64{float64(numGlyphs)}
	if len(charset) == 0 {
		nLeft := numGlyphs - 2
		charset = []byte{2, 0, 1, byte(nLeft >> 8), byte(nLeft)}
	}
	fdSelect := []byte{3, 0, 1, 0, 0, 0, byte(numGlyphs >> 8), byte(numGlyphs)}
	fdDict := maps.Clone(fdExtra)
	if fdDict == nil {
		fdDict = make(cffDict)
	}
	fdDict[18] = []float64{float64(len(private)), 0}
	prefix := len(header) + len(names) + len(strings) + len(globals)
	for range 16 {
		top, err := encodeCFFIndexChecked([][]byte{encodeCFFDict(dict)})
		if err != nil {
			return nil, err
		}
		fdArray, err := encodeCFFIndexChecked([][]byte{encodeCFFDict(fdDict)})
		if err != nil {
			return nil, err
		}
		charsetOff := prefix + len(top)
		selectOff := charsetOff + len(charset)
		charOff := selectOff + len(fdSelect)
		arrayOff := charOff + chars.size
		privOff := arrayOff + len(fdArray)
		dict[15] = []float64{float64(charsetOff)}
		dict[1237] = []float64{float64(selectOff)}
		dict[17] = []float64{float64(charOff)}
		dict[1236] = []float64{float64(arrayOff)}
		fdDict[18] = []float64{float64(len(private)), float64(privOff)}
		nextTop, err := encodeCFFIndexChecked([][]byte{encodeCFFDict(dict)})
		if err != nil {
			return nil, err
		}
		nextArray, err := encodeCFFIndexChecked([][]byte{encodeCFFDict(fdDict)})
		if err != nil {
			return nil, err
		}
		if len(nextTop) == len(top) && len(nextArray) == len(fdArray) {
			out := make([]byte, privOff+len(private)+len(locals))
			pos := 0
			pos += copy(out[pos:], header)
			pos += copy(out[pos:], names)
			pos += copy(out[pos:], nextTop)
			pos += copy(out[pos:], strings)
			pos += copy(out[pos:], globals)
			pos += copy(out[pos:], charset)
			pos += copy(out[pos:], fdSelect)
			pos += chars.writeTo(out[pos : pos+chars.size])
			pos += copy(out[pos:], nextArray)
			pos += copy(out[pos:], private)
			copy(out[pos:], locals)
			return out, nil
		}
	}
	return nil, fmt.Errorf("CID CFF offsets did not converge")
}

// parseCFFAndCountGlyphs 解析CFF头部并统计字形数量
// 入参: data CFF数据
// 返回: int 字形数量, error 错误信息
func parseCFFAndCountGlyphs(data []byte) (int, error) {
	if !isBareCFFData(data) {
		return 0, fmt.Errorf("invalid CFF header")
	}
	hdrSize := int(data[2])
	offset := hdrSize
	if offset >= len(data) {
		return 0, fmt.Errorf("truncated")
	}
	count, sz := getCFFIndexCount(data, offset)
	if count != 1 {
		return 0, fmt.Errorf("multi-font cff not supported")
	}
	offset += sz
	if offset >= len(data) {
		return 0, fmt.Errorf("truncated")
	}
	count, _ = getCFFIndexCount(data, offset)
	if count != 1 {
		return 0, fmt.Errorf("top dict count mismatch")
	}
	topDictData, _ := getCFFIndexData(data, offset)
	if topDictData != nil {
		dict, err := readCFFDict(topDictData)
		if err != nil {
			return 0, err
		}
		charStrOff, err := cffDictOffset(data, dict, 17)
		if err != nil {
			return 0, err
		}
		count, size := getCFFIndexCount(data, charStrOff)
		if count > 0 && size > 0 {
			return count, nil
		}
	}
	return 0, fmt.Errorf("failed to parse top dict")
}

// multiplyAffine 2x3仿射矩阵乘法
// 入参: a 矩阵A, b 矩阵B
// 返回: []float64 结果矩阵
func multiplyAffine(a, b []float64) []float64 {
	return []float64{
		a[0]*b[0] + a[2]*b[1],
		a[1]*b[0] + a[3]*b[1],
		a[0]*b[2] + a[2]*b[3],
		a[1]*b[2] + a[3]*b[3],
		a[0]*b[4] + a[2]*b[5] + a[4],
		a[1]*b[4] + a[3]*b[5] + a[5],
	}
}

// isIdentityCFFMatrix 判断字体矩阵在浮点容差内是否为单位阵
// 入参: m 字体仿射矩阵
// 返回: bool 是否为单位阵
func isIdentityCFFMatrix(m [6]float64) bool {
	return math.Abs(m[0]-1) <= 1e-9 && math.Abs(m[1]) <= 1e-9 &&
		math.Abs(m[2]) <= 1e-9 && math.Abs(m[3]-1) <= 1e-9 &&
		math.Abs(m[4]) <= 1e-9 && math.Abs(m[5]) <= 1e-9
}

// parseCFFDict 读取可选CFF字典，编码无效时返回nil
// 入参: data 字典数据
// 返回: cffDict 解析后的字典映射
func parseCFFDict(data []byte) cffDict {
	dict, _ := readCFFDict(data)
	return dict
}

// readCFFDict 校验CFF字典编码、数值和48项操作数上限
// 入参: data 字典数据
// 返回: cffDict 字典映射, error 编码或操作数错误
func readCFFDict(data []byte) (cffDict, error) {
	return readCFFDictionary(data, false)
}

// readCFFDictionary 读取字体字典，CFF2顶层字典允许变化存储偏移操作符
// 入参: data 字典数据, cff2 是否为CFF2顶层字典
// 返回: cffDict 字典映射, error 编码或操作数错误
func readCFFDictionary(data []byte, cff2 bool) (cffDict, error) {
	dict := make(cffDict)
	var operands []float64
	i := 0
	for i < len(data) {
		b := data[i]
		i++
		if b <= 21 || cff2 && b == 24 {
			op := int(b)
			if b == 12 {
				if i >= len(data) {
					return nil, fmt.Errorf("truncated CFF operator")
				}
				op = 1200 + int(data[i])
				i++
			}
			if len(operands) == 0 && !(op >= 6 && op <= 9 || op == 1212 || op == 1213) {
				return nil, fmt.Errorf("missing CFF dictionary operands")
			}
			dict[op] = operands
			operands = nil
		} else if b == 28 {
			if len(data)-i < 2 {
				return nil, fmt.Errorf("truncated CFF integer")
			}
			val := int(int16(binary.BigEndian.Uint16(data[i:])))
			operands = append(operands, float64(val))
			i += 2
		} else if b == 29 {
			if len(data)-i < 4 {
				return nil, fmt.Errorf("truncated CFF integer")
			}
			val := int(int32(binary.BigEndian.Uint32(data[i:])))
			operands = append(operands, float64(val))
			i += 4
		} else if b == 30 {
			s, n := parseCFFReal(data[i:])
			f, err := strconv.ParseFloat(s, 64)
			if n == 0 || err != nil || !finite(f) {
				return nil, fmt.Errorf("invalid CFF real")
			}
			operands = append(operands, f)
			i += n
		} else if b >= 32 && b <= 246 {
			operands = append(operands, float64(int(b)-139))
		} else if b >= 247 && b <= 250 {
			if i == len(data) {
				return nil, fmt.Errorf("truncated CFF integer")
			}
			b1 := int(data[i])
			i++
			operands = append(operands, float64((int(b)-247)*256+b1+108))
		} else if b >= 251 && b <= 254 {
			if i == len(data) {
				return nil, fmt.Errorf("truncated CFF integer")
			}
			b1 := int(data[i])
			i++
			operands = append(operands, float64(-(int(b)-251)*256-b1-108))
		} else {
			return nil, fmt.Errorf("invalid CFF dictionary byte")
		}
		if len(operands) > 48 {
			return nil, fmt.Errorf("CFF dictionary operand limit exceeded")
		}
	}
	if len(operands) != 0 {
		return nil, fmt.Errorf("unused CFF dictionary operands")
	}
	return dict, nil
}

// parseCFFReal 解析CFF实数编码
// 入参: data 数据切片
// 返回: string 实数字符串, int 消耗字节数
func parseCFFReal(data []byte) (string, int) {
	var sb strings.Builder
	i := 0
	done := false
	for i < len(data) && !done {
		b := data[i]
		i++
		nibbles := []byte{b >> 4, b & 0x0F}
		for _, n := range nibbles {
			if n == 0xF {
				if b>>4 == 15 && b&15 != 15 {
					return "", 0
				}
				done = true
				break
			}
			if n <= 9 {
				sb.WriteString(strconv.Itoa(int(n)))
			}
			if n == 0xA {
				sb.WriteString(".")
			}
			if n == 0xB {
				sb.WriteString("E")
			}
			if n == 0xC {
				sb.WriteString("E-")
			}
			if n == 0xE {
				sb.WriteString("-")
			}
			if n == 0xD {
				return "", 0
			}
		}
	}
	if !done {
		return "", 0
	}
	return sb.String(), i
}

// encodeCFFDict 编码CFF字典，将字体类型标识置于首项
// 入参: dict CFF字典映射
// 返回: []byte 编码后的字典数据
func encodeCFFDict(dict cffDict) []byte {
	var keyStack [64]int
	var keys []int
	if len(dict) <= len(keyStack) {
		keys = keyStack[:0]
	} else {
		keys = make([]int, 0, len(dict))
	}
	for k := range dict {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for index, op := range keys {
		if op == 1220 || op == 1230 {
			copy(keys[1:index+1], keys[:index])
			keys[0] = op
			break
		}
	}
	out := make([]byte, 0, len(dict)*12)
	for _, op := range keys {
		vals := dict[op]
		if len(vals) == 0 && (op >= 6 && op <= 9 || op == 1212 || op == 1213) {
			continue
		}
		for _, val := range vals {
			out = appendNumberCFF(out, val)
		}
		if op >= 1200 {
			out = append(out, 12, byte(op-1200))
		} else {
			out = append(out, byte(op))
		}
	}
	return out
}

// appendNumberCFF 将单个数值按CFF格式零反射追加到字节切片
// 入参: dst 目标字节切片, val 数值
// 返回: []byte 追加后的字节切片
func appendNumberCFF(dst []byte, val float64) []byte {
	if val == math.Trunc(val) && val >= math.MinInt32 && val <= math.MaxInt32 {
		iv := int(val)
		if iv >= -107 && iv <= 107 {
			return append(dst, byte(iv+139))
		}
		if iv >= 108 && iv <= 1131 {
			iv -= 108
			return append(dst, byte((iv>>8)+247), byte(iv&0xFF))
		}
		if iv >= -1131 && iv <= -108 {
			iv = -iv - 108
			return append(dst, byte((iv>>8)+251), byte(iv&0xFF))
		}
		if iv >= -32768 && iv <= 32767 {
			dst = append(dst, 28)
			return binary.BigEndian.AppendUint16(dst, uint16(int16(iv)))
		}
		dst = append(dst, 29)
		return binary.BigEndian.AppendUint32(dst, uint32(int32(iv)))
	}
	var numStack [32]byte
	s := strconv.AppendFloat(numStack[:0], val, 'g', -1, 64)
	dst = append(dst, 30)
	var nibbleStack [64]byte
	nibbles := nibbleStack[:0]
	for i := 0; i < len(s); i++ {
		c := s[i]
		var n byte
		switch c {
		case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			n = c - '0'
		case '.':
			n = 0xA
		case 'E', 'e':
			n = 0xB
			if i+1 < len(s) && s[i+1] == '-' {
				n = 0xC
				i++
			} else if i+1 < len(s) && s[i+1] == '+' {
				i++
			}
		case '-':
			n = 0xE
		}
		nibbles = append(nibbles, n)
	}
	nibbles = append(nibbles, 0xF)
	if len(nibbles)%2 != 0 {
		nibbles = append(nibbles, 0xF)
	}
	for i := 0; i < len(nibbles); i += 2 {
		dst = append(dst, (nibbles[i]<<4)|nibbles[i+1])
	}
	return dst
}

// acquireCFFSanitizeScratch 从复用池借用多FD清洗临时缓冲并按需预留容量
// 入参: dataLen 原始CFF字节长度, glyphCount 字形总数
// 返回: *cffSanitizeScratch 临时缓冲实例
func acquireCFFSanitizeScratch(dataLen, glyphCount int) *cffSanitizeScratch {
	scratch := cffSanitizePool.Get().(*cffSanitizeScratch)
	arenaCap := max(dataLen, glyphCount*16)
	if cap(scratch.arena) < arenaCap {
		scratch.arena = make([]byte, 0, arenaCap)
	} else {
		scratch.arena = scratch.arena[:0]
	}
	if cap(scratch.ends) < glyphCount {
		scratch.ends = make([]int, 0, glyphCount)
	} else {
		scratch.ends = scratch.ends[:0]
	}
	scratch.output.Reset()
	if scratch.output.Cap() < 256 {
		scratch.output.Grow(256)
	}
	return scratch
}

// releaseCFFSanitizeScratch 归还多FD清洗临时缓冲并释放超限切片以防大内存常驻
// 入参: scratch 临时缓冲实例
func releaseCFFSanitizeScratch(scratch *cffSanitizeScratch) {
	if cap(scratch.arena) > cffArenaPoolMaxBytes {
		scratch.arena = nil
	} else {
		scratch.arena = scratch.arena[:0]
	}
	if cap(scratch.ends) > cffEndsPoolMaxLen {
		scratch.ends = nil
	} else {
		scratch.ends = scratch.ends[:0]
	}
	if scratch.output.Cap() > 65536 {
		scratch.output = bytes.Buffer{}
	} else {
		scratch.output.Reset()
	}
	cffSanitizePool.Put(scratch)
}

// cffIndexLayout 校验索引项数与字节总量并计算偏移宽度与总编码长度
// 入参: count 项数, totalSize 条目字节总长
// 返回: int 偏移宽度(1..4), int 编码总字节数, error 超限错误
func cffIndexLayout(count int, totalSize uint64) (int, int, error) {
	if count == 0 {
		return 0, 2, nil
	}
	if count > math.MaxUint16 {
		return 0, 0, fmt.Errorf("CFF index count %d exceeds %d", count, math.MaxUint16)
	}
	if totalSize+1 > math.MaxUint32 {
		return 0, 0, fmt.Errorf("CFF index size %d exceeds uint32 limit", totalSize)
	}
	offSize := 1
	if totalSize+1 > 255 {
		offSize = 2
	}
	if totalSize+1 > 65535 {
		offSize = 3
	}
	if totalSize+1 > 16777215 {
		offSize = 4
	}
	base := uint64(3) + uint64(count+1)*uint64(offSize)
	if base+totalSize > uint64(int(^uint(0)>>1)) {
		return 0, 0, fmt.Errorf("CFF index buffer exceeds capacity")
	}
	return offSize, int(base + totalSize), nil
}

// makeCFFArenaPayload 校验连续arena字形切片并构造原地编码索引载荷
// 入参: arena 连续字形字节, ends 各字形结束偏移
// 返回: cffIndexPayload 索引载荷, error 超限错误
func makeCFFArenaPayload(arena []byte, ends []int) (cffIndexPayload, error) {
	offSize, total, err := cffIndexLayout(len(ends), uint64(len(arena)))
	if err != nil {
		return cffIndexPayload{}, err
	}
	return cffIndexPayload{arena: arena, ends: ends, offSize: offSize, size: total}, nil
}

// encodeCFFIndexChecked 校验项数和偏移范围后一次性精确分配并编码CFF索引结构
// 入参: items 数据项列表
// 返回: []byte 编码后的索引数据, error 项数或大小超限错误
func encodeCFFIndexChecked(items [][]byte) ([]byte, error) {
	count := len(items)
	if count == 0 {
		return []byte{0, 0}, nil
	}
	var totalSize uint64
	for _, item := range items {
		totalSize += uint64(len(item))
	}
	offSize, total, err := cffIndexLayout(count, totalSize)
	if err != nil {
		return nil, err
	}
	data := make([]byte, total)
	binary.BigEndian.PutUint16(data[0:2], uint16(count))
	data[2] = byte(offSize)
	offPos := 3
	offset := uint32(1)
	switch offSize {
	case 1:
		data[offPos] = 1
		offPos++
		for _, item := range items {
			offset += uint32(len(item))
			data[offPos] = byte(offset)
			offPos++
		}
	case 2:
		binary.BigEndian.PutUint16(data[offPos:], 1)
		offPos += 2
		for _, item := range items {
			offset += uint32(len(item))
			binary.BigEndian.PutUint16(data[offPos:], uint16(offset))
			offPos += 2
		}
	case 3:
		data[offPos], data[offPos+1], data[offPos+2] = 0, 0, 1
		offPos += 3
		for _, item := range items {
			offset += uint32(len(item))
			data[offPos], data[offPos+1], data[offPos+2] = byte(offset>>16), byte(offset>>8), byte(offset)
			offPos += 3
		}
	default:
		binary.BigEndian.PutUint32(data[offPos:], 1)
		offPos += 4
		for _, item := range items {
			offset += uint32(len(item))
			binary.BigEndian.PutUint32(data[offPos:], offset)
			offPos += 4
		}
	}
	dataPos := offPos
	for _, item := range items {
		dataPos += copy(data[dataPos:], item)
	}
	return data, nil
}

// getCFFIndexCount 读取CFF索引的计数和大小
// 入参: data CFF数据, offset 偏移量
// 返回: int 数量, int 索引结构总大小
func getCFFIndexCount(data []byte, offset int) (int, int) {
	count, _, end, err := scanCFFIndex(data, offset)
	if err != nil {
		return 0, 0
	}
	return count, end - offset
}

// scanCFFIndex 无分配校验索引偏移、顺序和全部数据范围
// 入参: data CFF数据, offset 索引偏移
// 返回: int 项数, int 数据起点, int 索引终点, error 索引错误
func scanCFFIndex(data []byte, offset int) (int, int, int, error) {
	if offset < 0 || offset > len(data)-2 {
		return 0, 0, 0, fmt.Errorf("truncated CFF index")
	}
	count := int(binary.BigEndian.Uint16(data[offset:]))
	if count == 0 {
		return 0, offset + 2, offset + 2, nil
	}
	if offset > len(data)-3 {
		return 0, 0, 0, fmt.Errorf("truncated CFF index header")
	}
	width := int(data[offset+2])
	if width < 1 || width > 4 || count+1 > (len(data)-offset-3)/width {
		return 0, 0, 0, fmt.Errorf("invalid CFF index offsets")
	}
	base := offset + 3 + (count+1)*width
	previous := uint64(0)
	for index := 0; index <= count; index++ {
		value := uint64(0)
		for _, b := range data[offset+3+index*width : offset+3+(index+1)*width] {
			value = value<<8 | uint64(b)
		}
		if value < 1 || value-1 > uint64(len(data)-base) || value < previous || index == 0 && value != 1 {
			return 0, 0, 0, fmt.Errorf("invalid CFF index range")
		}
		previous = value
	}
	return count, base, base + int(previous) - 1, nil
}

// cffDictOffset 读取必须为单个整数且位于字体数据内的字典偏移
// 入参: data 字体数据, dict 字典, op 偏移操作符
// 返回: int 偏移值, error 字典或范围错误
func cffDictOffset(data []byte, dict cffDict, op int) (int, error) {
	values := dict[op]
	if len(values) != 1 || !finite(values[0]) || values[0] < 0 || values[0] >= float64(len(data)) || values[0] != math.Trunc(values[0]) {
		return 0, fmt.Errorf("invalid CFF dictionary offset %d", op)
	}
	return int(values[0]), nil
}

// getCFFIndexData 读取CFF索引的数据块
// 入参: data CFF数据, offset 偏移量
// 返回: []byte 索引数据(已去除offsets), int 索引结构总大小
func getCFFIndexData(data []byte, offset int) ([]byte, int) {
	count, base, end, err := scanCFFIndex(data, offset)
	if err != nil {
		return nil, 0
	}
	if count == 0 {
		return nil, end - offset
	}
	offSize := int(data[offset+2])
	off1 := readCFFOffset(data, offset+3+offSize, offSize)
	return data[base : base+off1-1], end - offset
}

// cffSubrBias 获取Type2子程序偏移
// 入参: count 子程序数量
// 返回: int 偏移量
func cffSubrBias(count int) int {
	if count < 1240 {
		return 107
	}
	if count < 33900 {
		return 1131
	}
	return 32768
}

// parseCFFWidths 从Type2执行状态获取字宽，保留首个清栈指令的宽度语义
// 入参: data CFF数据, numGlyphs 字形数量
// 返回: []uint16 宽度列表, error 字体或执行错误
func parseCFFWidths(data []byte, numGlyphs int) ([]uint16, error) {
	if cached := lookupCFFParsed(data); cached != nil && len(cached.widths) == numGlyphs {
		if numGlyphs == 0 || cached.widths[0] >= 0 {
			widths := make([]uint16, numGlyphs)
			for gid, w := range cached.widths {
				if !finite(w) || w < 0 || w > math.MaxUint16 {
					return nil, fmt.Errorf("CFF glyph %d width cannot be represented", gid)
				}
				widths[gid] = uint16(math.Round(w))
			}
			return widths, nil
		}
	}
	font, err := readType2Font(data)
	if err != nil {
		return nil, err
	}
	if len(font.chars) != numGlyphs {
		return nil, fmt.Errorf("CFF glyph count differs from metrics")
	}
	widths := make([]uint16, numGlyphs)
	rawWidths := make([]float64, numGlyphs)
	var stack [48]float64
	var steps int
	for gid, program := range font.chars {
		program = normalizeCFFCharstring(program)
		steps = 0
		state := type2State{font: font, args: stack[:0], width: font.def, widthOnly: true, seed: font.seed + uint64(gid), steps: &steps}
		if _, err := state.run(program, 0); err != nil && !state.widthSet {
			state.width = font.def
		}
		if gid == 0 && state.width < 0 {
			steps = 0
			empty := type2State{font: font, args: stack[:0], width: font.def, seed: font.seed, steps: &steps}
			_, err := empty.run(program, 0)
			if err == nil && !empty.pathStarted && !empty.changed {
				state.width = 0
			}
		}
		if !finite(state.width) || state.width < 0 || state.width > math.MaxUint16 {
			return nil, fmt.Errorf("CFF glyph %d width cannot be represented", gid)
		}
		rawWidths[gid] = state.width
		widths[gid] = uint16(math.Round(state.width))
	}
	storeCFFParsed(data, font, rawWidths)
	return widths, nil
}

// parseNumberType2 解析Number (Type 2)
// 入参: data 数据, idx 索引
// 返回: float64 浮点值
func parseNumberType2(data []byte, idx int) float64 {
	b := data[idx]
	if b >= 32 && b <= 246 {
		return float64(int(b) - 139)
	}
	if b >= 247 && b <= 250 {
		return float64((int(b)-247)*256 + int(data[idx+1]) + 108)
	}
	if b >= 251 && b <= 254 {
		return float64(-(int(b)-251)*256 - int(data[idx+1]) - 108)
	}
	if b == 28 {
		return float64(int16(binary.BigEndian.Uint16(data[idx+1:])))
	}
	if b == 255 {
		return float64(int16(binary.BigEndian.Uint16(data[idx+1:]))) + float64(binary.BigEndian.Uint16(data[idx+3:]))/65536.0
	}
	return 0
}

// readCFFOffset 读取指定大小的偏移量
// 入参: data 数据, pos 位置, size 大小
// 返回: int 偏移量
func readCFFOffset(data []byte, pos, size int) int {
	var val int
	for i := 0; i < size; i++ {
		if pos+i < len(data) {
			val = (val << 8) | int(data[pos+i])
		}
	}
	return val
}

// getCFFCharsetInfo 读取CFF字符集和ROS信息
// 入参: data CFF数据, numGlyphs 字形数量
// 返回: []int SID或CID列表, string Registry, string Ordering, int 字符串索引偏移, bool 是否成功
func getCFFCharsetInfo(data []byte, numGlyphs int) ([]int, string, string, int, bool) {
	if len(data) < 4 {
		return nil, "", "", 0, false
	}
	hdrSize := int(data[2])
	offset := hdrSize
	_, sz := getCFFIndexCount(data, offset)
	offset += sz
	_, szTD := getCFFIndexCount(data, offset)
	topDictData, _ := getCFFIndexData(data, offset)
	offset += szTD
	stringIndexOff := offset
	if topDictData == nil {
		return nil, "", "", 0, false
	}
	if _, _, _, err := scanCFFIndex(data, stringIndexOff); err != nil {
		return nil, "", "", 0, false
	}
	td := parseCFFDict(topDictData)
	registry, ordering := getCFFROS(data, stringIndexOff, td)
	actual, err := parseCFFAndCountGlyphs(data)
	if err != nil || numGlyphs < 1 || actual != numGlyphs {
		return nil, "", "", 0, false
	}
	charsetOff := 0
	if values, ok := td[15]; ok {
		if len(values) != 1 || !finite(values[0]) || values[0] < 0 || values[0] > float64(len(data)) || values[0] != math.Trunc(values[0]) {
			return nil, "", "", 0, false
		}
		charsetOff = int(values[0])
	}
	if values, cid := td[1230]; cid && (len(values) != 3 || charsetOff <= 2) {
		return nil, "", "", 0, false
	}
	sids, err := parseCFFCharset(data, charsetOff, numGlyphs)
	if err != nil {
		return nil, "", "", 0, false
	}
	return sids, registry, ordering, stringIndexOff, true
}

// getCmapFromCFF 从CFF数据中恢复Unicode映射
// 入参: data CFF数据, numGlyphs 字形数量
// 返回: map[rune]uint16 恢复的映射表
func getCmapFromCFF(data []byte, numGlyphs int) map[rune]uint16 {
	sids, registry, ordering, stringIndexOff, ok := getCFFCharsetInfo(data, numGlyphs)
	if !ok {
		return nil
	}
	return cffCharsetMapping(data, sids, registry, ordering, stringIndexOff)
}

// cffCharsetMapping 根据已解析的CFF字符集恢复Unicode及字形私有映射
// 入参: data CFF数据, sids 字符标识, registry 注册机构, ordering 字符集, stringIndexOff 字符串索引偏移
// 返回: map[rune]uint16 恢复的映射表
func cffCharsetMapping(data []byte, sids []int, registry, ordering string, stringIndexOff int) map[rune]uint16 {
	numGlyphs := uint16(min(len(sids), 0xFFFF))
	if registry == "Adobe" && ordering == "GB1" {
		mapping := make(map[rune]uint16, len(sids))
		for gid, cid := range sids {
			if gid == 0 {
				continue
			}
			if r, ok := adobeGB1CIDToUnicode(cid); ok && r != 0 {
				mapping[r] = uint16(gid)
			}
		}
		AddPackedGlyphMapping(mapping, numGlyphs)
		return mapping
	}
	if registry != "" {
		if numGlyphs == 0 {
			return nil
		}
		mapping := make(map[rune]uint16, numGlyphs)
		AddPackedGlyphMapping(mapping, numGlyphs)
		return mapping
	}
	mapping := make(map[rune]uint16, len(sids))
	for gid, sid := range sids {
		if gid == 0 {
			continue
		}
		var name string
		if sid <= 390 {
			if sid >= 0 && sid < len(cffStandardStrings) {
				name = cffStandardStrings[sid]
			}
		} else {
			idx := sid - 391
			name = string(readStringIndexItem(data, stringIndexOff, idx))
		}
		if name != "" {
			if r := getUnicodeFromName(name); r != 0 {
				mapping[r] = uint16(gid)
			}
		}
	}
	AddPackedGlyphMapping(mapping, numGlyphs)
	return mapping
}

// getCFFData 获取字体中的CFF数据
// 入参: data 字体数据
// 返回: []byte CFF数据
func getCFFData(data []byte) []byte {
	if isBareCFFData(data) {
		return data
	}
	if len(data) < 12 {
		return nil
	}
	tag := string(data[0:4])
	u32Tag := binary.BigEndian.Uint32(data[0:4])
	if tag != "OTTO" && tag != "true" && u32Tag != 0x00010000 {
		return nil
	}
	numTables := int(binary.BigEndian.Uint16(data[4:6]))
	for i := 0; i < numTables; i++ {
		pos := 12 + i*16
		if pos+16 > len(data) {
			return nil
		}
		if string(data[pos:pos+4]) != "CFF " {
			continue
		}
		offset := int(binary.BigEndian.Uint32(data[pos+8 : pos+12]))
		length := int(binary.BigEndian.Uint32(data[pos+12 : pos+16]))
		if offset < 0 || length < 0 || offset > len(data) || length > len(data)-offset {
			return nil
		}
		return data[offset : offset+length]
	}
	return nil
}

// parseCFFCharset 按CFF规范第13节及附录C读取字符集，保留GID顺序
// 入参: data CFF数据, offset 字符集预定义值或偏移, count 字形数量
// 返回: []int SID或CID列表, error 错误信息
func parseCFFCharset(data []byte, offset, count int) ([]int, error) {
	charset := make([]int, count)
	if offset <= 2 {
		if offset == 0 {
			if count > 229 {
				return nil, fmt.Errorf("invalid ISOAdobe charset length")
			}
			for gid := range charset {
				charset[gid] = gid
			}
		} else {
			predefined := cffExpertCharset[:]
			if offset == 2 {
				predefined = cffExpertSubsetCharset[:]
			}
			if count > len(predefined) {
				return nil, fmt.Errorf("invalid predefined CFF charset length")
			}
			for gid := range charset {
				charset[gid] = int(predefined[gid])
			}
		}
		return charset, nil
	}
	if offset >= len(data) {
		return nil, fmt.Errorf("invalid CFF charset offset")
	}
	format, pos := data[offset], offset+1
	if format > 2 {
		return nil, fmt.Errorf("invalid CFF charset format")
	}
	seen := map[int]bool{0: true}
	for gid := 1; gid < count; {
		if pos+2 > len(data) {
			return nil, fmt.Errorf("truncated CFF charset")
		}
		first := int(binary.BigEndian.Uint16(data[pos:]))
		pos += 2
		run := 1
		switch format {
		case 1:
			if pos == len(data) {
				return nil, fmt.Errorf("truncated CFF charset range")
			}
			run += int(data[pos])
			pos++
		case 2:
			if pos+2 > len(data) {
				return nil, fmt.Errorf("truncated CFF charset range")
			}
			run += int(binary.BigEndian.Uint16(data[pos:]))
			pos += 2
		}
		if run > count-gid || first+run > 65536 {
			return nil, fmt.Errorf("invalid CFF charset range")
		}
		for n := 0; n < run; n++ {
			sid := first + n
			if seen[sid] {
				return nil, fmt.Errorf("duplicate CFF charset identifier")
			}
			seen[sid] = true
			charset[gid] = sid
			gid++
		}
	}
	return charset, nil
}

// readStringIndexItem 读取CFF字符串索引项
// 入参: data CFF数据, offset 索引偏移, idx 索引号
// 返回: []byte 共享原始数据的只读字符串，索引无效时为nil
func readStringIndexItem(data []byte, offset int, idx int) []byte {
	if offset < 0 || offset > len(data)-2 || idx < 0 {
		return nil
	}
	count := int(binary.BigEndian.Uint16(data[offset:]))
	if idx >= count || offset > len(data)-3 {
		return nil
	}
	offSize := int(data[offset+2])
	if offSize < 1 || offSize > 4 || count+1 > (len(data)-offset-3)/offSize {
		return nil
	}
	offArrayStart := offset + 3
	p1 := offArrayStart + idx*offSize
	p2 := p1 + offSize
	loc1 := readCFFOffset(data, p1, offSize)
	loc2 := readCFFOffset(data, p2, offSize)
	dataStart := offArrayStart + (count+1)*offSize
	if loc1 < 1 || loc2 < loc1 || loc2-1 > len(data)-dataStart {
		return nil
	}
	return data[dataStart+loc1-1 : dataStart+loc2-1]
}

// getCFFROS 读取CID字体ROS信息
// 入参: data CFF数据, stringIndexOff 字符串索引偏移, td 顶层字典
// 返回: string Registry, string Ordering
func getCFFROS(data []byte, stringIndexOff int, td cffDict) (string, string) {
	vals, ok := td[1230]
	if !ok || len(vals) < 2 {
		return "", ""
	}
	registry := getCFFSIDString(data, stringIndexOff, int(vals[0]))
	ordering := getCFFSIDString(data, stringIndexOff, int(vals[1]))
	return registry, ordering
}

// getCFFSIDString 读取CFF SID字符串
// 入参: data CFF数据, stringIndexOff 字符串索引偏移, sid 字符串ID
// 返回: string 字符串内容
func getCFFSIDString(data []byte, stringIndexOff int, sid int) string {
	if sid >= 0 && sid < len(cffStandardStrings) {
		return cffStandardStrings[sid]
	}
	if sid > 390 {
		return string(readStringIndexItem(data, stringIndexOff, sid-391))
	}
	return ""
}

// adobeGB1CIDToUnicode 将Adobe-GB1 CID转为Unicode
// 入参: cid 字符CID
// 返回: rune Unicode字符, bool 是否成功
func adobeGB1CIDToUnicode(cid int) (rune, bool) {
	switch cid {
	case 329:
		return '“', true
	case 330:
		return '”', true
	case 821:
		return '、', true
	case 822:
		return '。', true
	case 829:
		return '《', true
	case 830:
		return '》', true
	}
	n := cid + 471
	if n <= 0 {
		return 0, false
	}
	row := (n-1)/94 + 1
	cell := (n-1)%94 + 1
	if row < 16 || row > 87 || cell < 1 || cell > 94 {
		return 0, false
	}
	gbk := [2]byte{byte(row + 0xA0), byte(cell + 0xA0)}
	var decoded [2 * utf8.UTFMax]byte
	nDst, nSrc, err := simplifiedchinese.GBK.NewDecoder().Transform(decoded[:], gbk[:], true)
	if err != nil || nDst == 0 || nSrc != len(gbk) {
		return 0, false
	}
	r, size := utf8.DecodeRune(decoded[:nDst])
	if size != nDst {
		return 0, false
	}
	return r, true
}

// getUnicodeFromName 根据字形名称获取对应的Unicode字符
// 入参: name 字形名称
// 返回: rune Unicode字符
func getUnicodeFromName(name string) rune {
	name, _, _ = strings.Cut(name, ".")
	digits := ""
	if strings.HasPrefix(name, "uni") && len(name) == 7 {
		digits = name[3:]
	} else if strings.HasPrefix(name, "u") && len(name) >= 5 && len(name) <= 7 {
		digits = name[1:]
	}
	if digits != "" {
		value, err := strconv.ParseUint(digits, 16, 32)
		if err == nil && value <= utf8.MaxRune && utf8.ValidRune(rune(value)) {
			return rune(value)
		}
	}
	switch name {
	case "space":
		return ' '
	case "exclam":
		return '!'
	case "quotedbl":
		return '"'
	case "numbersign":
		return '#'
	case "dollar":
		return '$'
	case "percent":
		return '%'
	case "ampersand":
		return '&'
	case "quotesingle":
		return '\''
	case "parenleft":
		return '('
	case "parenright":
		return ')'
	case "asterisk":
		return '*'
	case "plus":
		return '+'
	case "comma":
		return ','
	case "hyphen":
		return '-'
	case "period":
		return '.'
	case "slash":
		return '/'
	case "zero":
		return '0'
	case "one":
		return '1'
	case "two":
		return '2'
	case "three":
		return '3'
	case "four":
		return '4'
	case "five":
		return '5'
	case "six":
		return '6'
	case "seven":
		return '7'
	case "eight":
		return '8'
	case "nine":
		return '9'
	case "colon":
		return ':'
	case "semicolon":
		return ';'
	case "less":
		return '<'
	case "equal":
		return '='
	case "greater":
		return '>'
	case "question":
		return '?'
	case "at":
		return '@'
	case "bracketleft":
		return '['
	case "backslash":
		return '\\'
	case "bracketright":
		return ']'
	case "asciicircum":
		return '^'
	case "underscore":
		return '_'
	case "grave":
		return '`'
	case "braceleft":
		return '{'
	case "bar":
		return '|'
	case "braceright":
		return '}'
	case "asciitilde":
		return '~'
	}
	if len(name) == 1 {
		return rune(name[0])
	}
	return 0
}

// writeTo 将索引载荷一次性写入预分配目标切片并返回写入字节数
// 入参: dst 目标切片（长度精确等于p.size）
// 返回: int 写入字节数
func (p cffIndexPayload) writeTo(dst []byte) int {
	if p.raw != nil {
		return copy(dst, p.raw)
	}
	count := len(p.ends)
	if count == 0 {
		dst[0], dst[1] = 0, 0
		return 2
	}
	binary.BigEndian.PutUint16(dst[0:2], uint16(count))
	dst[2] = byte(p.offSize)
	offPos := 3
	switch p.offSize {
	case 1:
		dst[offPos] = 1
		offPos++
		for _, end := range p.ends {
			dst[offPos] = byte(end + 1)
			offPos++
		}
	case 2:
		binary.BigEndian.PutUint16(dst[offPos:], 1)
		offPos += 2
		for _, end := range p.ends {
			binary.BigEndian.PutUint16(dst[offPos:], uint16(end+1))
			offPos += 2
		}
	case 3:
		dst[offPos], dst[offPos+1], dst[offPos+2] = 0, 0, 1
		offPos += 3
		for _, end := range p.ends {
			v := uint32(end + 1)
			dst[offPos], dst[offPos+1], dst[offPos+2] = byte(v>>16), byte(v>>8), byte(v)
			offPos += 3
		}
	default:
		binary.BigEndian.PutUint32(dst[offPos:], 1)
		offPos += 4
		for _, end := range p.ends {
			binary.BigEndian.PutUint32(dst[offPos:], uint32(end+1))
			offPos += 4
		}
	}
	copy(dst[offPos:], p.arena)
	return p.size
}
