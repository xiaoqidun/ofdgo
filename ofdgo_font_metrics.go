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

package ofdgo

import (
	"bytes"
	"cmp"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/go-text/typesetting/di"
	typefont "github.com/go-text/typesetting/font"
	"github.com/go-text/typesetting/harfbuzz"
	"github.com/go-text/typesetting/language"
	"github.com/go-text/typesetting/shaping"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	"golang.org/x/image/math/fixed"
	"golang.org/x/text/encoding/charmap"
)

// fontShapingBufferLimit 限制字体实例长期保留的字形缓冲容量
const (
	fontShapingBufferLimit     = 4096
	shapeFontCacheMaxEntries   = 64
	shapeFontCacheMaxBytes     = 64 << 20
	shapeFontCacheMaxItemBytes = 32 << 20
)

// globalShapeFontCache与bidiShapeStatePool缓存进程级只读塑形字体并复用双向塑形状态
var (
	globalShapeFontCache = &shapeFontLRUCache{
		entries: make(map[shapeFontCacheKey]*list.Element, shapeFontCacheMaxEntries),
		order:   list.New(),
	}
	bidiShapeStatePool = sync.Pool{
		New: func() any {
			state := &bidiShapeState{}
			state.shaper.SetFontCacheSize(4)
			return state
		},
	}
)

// shapeFontCacheKey 按内容SHA-256摘要和字节数标识进程级塑形字体缓存条目
type shapeFontCacheKey struct {
	digest [32]byte
	size   int
}

// shapeFontCacheEntry 保存有界LRU缓存中的只读塑形字库实例及估算字节占用
type shapeFontCacheEntry struct {
	key  shapeFontCacheKey
	font *typefont.Font
	cost int
}

// shapeFontLRUCache 为不可变*typefont.Font提供并发安全的64MB有界LRU共享缓存
type shapeFontLRUCache struct {
	mu      sync.Mutex
	entries map[shapeFontCacheKey]*list.Element
	order   *list.List
	bytes   int
}

// bidiShapeState 池化单行双向塑形使用的分段器、HarfBuzz塑形器与行排列器
type bidiShapeState struct {
	segmenter shaping.Segmenter
	shaper    shaping.HarfbuzzShaper
	wrapper   shaping.LineWrapper
}

// FontMetrics 提供不依赖绘图库的字体度量，所有整数尺寸使用字体设计单位
// VerticalMetrics依次返回非负的上升高度、下降高度和行间隙
// Write返回独立的SFNT数据，调用方不得修改字体实例
type FontMetrics interface {
	UnitsPerEm() uint16
	NumGlyphs() uint16
	GlyphIndex(rune) uint16
	GlyphAdvance(uint16) uint16
	VerticalMetrics() (uint16, uint16, uint16)
	Write() []byte
}

// FontOutlines 提供基线原点、纵轴向下的字形轮廓，不绑定字体实现
// GlyphOutline返回只读路径，字号与路径单位为毫米
type FontOutlines interface {
	FontMetrics
	GlyphOutline(glyph uint16, size float64) (GeometryPath, error)
}

// FontOutlineBatch 批量提取指定字形，不经过字符映射或文字塑形
// 返回路径与输入编号一一对应，允许重复编号和空轮廓，路径只读
type FontOutlineBatch interface {
	FontOutlines
	GlyphOutlines(glyphs []uint16, size float64) ([]GeometryPath, error)
}

// FontGlyphDiagnostics 提供已提取字形的恢复提示，不将提示作为轮廓解析失败
// 字形不存在或不支持的指令仍由GlyphOutline返回错误
type FontGlyphDiagnostics interface {
	FontMetrics
	GlyphWarning(glyph uint16) error
}

// FontGlyphBounds 提供与字形轮廓一致的边界，字号及边界单位为毫米
// 不使用字体全局边界替代单个字形，空轮廓返回零边界
type FontGlyphBounds interface {
	FontOutlines
	GlyphBounds(glyph uint16, size float64) (Box, error)
}

// FontShaper 提供可选的横向文字塑形，仅用于显式新建或重排
// 字形按逻辑簇顺序排列，Cluster使用原文的符文索引，坐标为毫米且纵轴向下
type FontShaper interface {
	FontMetrics
	ShapeText(value string, size float64) ([]ShapedGlyph, error)
}

// TextShapeOptions 指定文字塑形参数，Bidi启用双向及脚本分段，不执行字体回退
// Direction为空或ltr时从左向右，rtl时从右向左；Script为四字母ISO15924代码，空值自动检测
// Bidi启用时Direction指定段落方向，各文字片段按双向算法排列
// Language为语言标签，Features为逗号分隔的全局OpenType特性，如kern=0,liga=1，不接受字符区间
// 零值保持原有FontShaper行为，非零值要求FontShaperOptions能力
type TextShapeOptions struct {
	Bidi      bool
	Direction string
	Script    string
	Language  string
	Features  string
}

// FontShaperOptions 提供显式可配置塑形，簇与坐标遵循FontShaper约定
// 右向左文字仍按逻辑簇返回，视觉顺序由X和Y保留
type FontShaperOptions interface {
	FontShaper
	ShapeTextWithOptions(value string, size float64, options TextShapeOptions) ([]ShapedGlyph, error)
}

// FontShaperRun 保留完整单行原文的上下文，仅塑形指定区间，不执行字体回退
// start和end为原文的符文索引，区间左闭右开，返回Cluster仍使用原文索引
// 调用方负责方向和脚本分段，options.Bidi须为false；坐标相对当前区间的基线起点
// value为已校验的原文符文序列，调用期间不得修改，返回结果不引用该切片
type FontShaperRun interface {
	FontShaperOptions
	ShapeTextRun(value []rune, start, end int, size float64, options TextShapeOptions) ([]ShapedGlyph, error)
}

// ShapedGlyph 保存塑形后的字形、原文簇和基线定位
// VisualOrder为簇从左到右的零起始顺序，同簇字形共用顺序
type ShapedGlyph struct {
	Glyph         uint16
	Cluster       int
	VisualOrder   int
	X, Y, Advance float64
}

// ResolvedFont 保存字体来源和只读字体数据，不将外部字体写入文档
type ResolvedFont struct {
	Data        []byte
	Source      string
	Face        *FontFace
	Exact       bool
	digest      [32]byte
	lazyMetrics *sfntFontMetrics
}

// PreparedFont 保存绘制用字体及GID、CID到包装字符的映射，所有数据只读
// Data可与源编码不同，原始资源仍由ResolveFont和Reader保留
type PreparedFont struct {
	ResolvedFont
	Glyphs     map[uint16]rune
	CIDs       map[uint16]rune
	cidToGID   map[uint16]uint16
	numGlyphs  uint16
	preferCID  bool
	hasPacked  bool
	definition *Font
}

// preparedFontCacheKey 按原始字体摘要与是否构建私用区映射隔离准备结果
type preparedFontCacheKey struct {
	digest  [32]byte
	fixCmap bool
}

// FontBackend 统一字体来源与度量，exact禁止使用无关回退字体
// ResolveFont不得递归调用Renderer.ResolveFont，OpenFont不得修改输入数据
type FontBackend interface {
	Backend
	ResolveFont(renderer *Renderer, id string, exact bool) (ResolvedFont, error)
	OpenFont(data []byte) (FontMetrics, error)
}

// FontDigestBackend 可选提供复用SHA-256内容摘要打开字体的能力，避免重复计算哈希
type FontDigestBackend interface {
	FontBackend
	OpenFontByDigest(data []byte, digest [32]byte) (FontMetrics, error)
}

// resolvedFontKey 区分只读资源的字体标识与精确匹配要求
type resolvedFontKey struct {
	id         string
	exact      bool
	definition *Font
}

// resolvedFontResult 缓存字体解析结果及不可用原因
type resolvedFontResult struct {
	font ResolvedFont
	err  error
}

// sfntGlyphBoundsSlot 保存单个字形的无量纲设计单位边界及原子状态
type sfntGlyphBoundsSlot struct {
	state atomic.Uint32
	box   Box
}

// sfntGlyphBoundsBlock 保存256个连续字形的无量纲边界
type sfntGlyphBoundsBlock [256]sfntGlyphBoundsSlot

// sfntFastGlyphBoundsSlot 保存单个字形的原始设计单位整数边界及无锁原子状态
type sfntFastGlyphBoundsSlot struct {
	state atomic.Uint32
	bbox  [4]int16
}

// sfntFastGlyphBoundsBlock 保存256个连续字形的快速边界缓存块
type sfntFastGlyphBoundsBlock [256]sfntFastGlyphBoundsSlot

// FontResource 保存独立字体数据、标准元信息与只读度量，不包含绘图库类型
type FontResource struct {
	FontMetrics
	Data      []byte
	Font      Font
	Extension string
	CanSubset bool
}

// FontUsage 描述全包已确认的字体引用，Unsafe禁止裁剪
type FontUsage struct {
	Characters []rune
	Glyphs     []uint16
	Unsafe     bool
}

// FontResourceBackend 解析和裁剪保存资源，独立于显示字体后端
// SubsetFont的preserve为true时不得改变字形编号，SubsetSourceFont无安全收益时返回nil
type FontResourceBackend interface {
	Backend
	OpenFontResource(file FontFile, index int) (*FontResource, error)
	SubsetFont(data []byte, glyphs []uint16, preserve bool) ([]byte, error)
	SubsetSourceFont(data []byte, usage FontUsage) ([]byte, error)
}

// SFNTBackend 提供独立的OpenType字体度量、轮廓和资源处理
type SFNTBackend struct{}

// sfntFontMetrics 保留默认字体度量，写出时不更新原始时间
type sfntFontMetrics struct {
	*basefont.SFNT
	*fontShaper
	raw      []byte
	digest   [32]byte
	outlines *basefont.Outliner
	bounds   *sfntFontBounds
}

// sfntFontBounds 缓存已成功提取的无量纲字形边界、快速整数边界与只读写出数据，不保留轮廓
type sfntFontBounds struct {
	blocks                [256]atomic.Pointer[sfntGlyphBoundsBlock]
	fastGlyphBoundsBlocks [256]atomic.Pointer[sfntFastGlyphBoundsBlock]
	writeOnce             sync.Once
	written               []byte
	digest                [32]byte
	faceOnce              sync.Once
	face                  FontFace
	faceErr               error
	styleOnce             sync.Once
	styleBold             bool
	styleItalic           bool
}

// glyphGeometry 将字体轮廓转换为纵轴向下的几何路径
type glyphGeometry struct{ path GeometryPath }

// sfntResourceMetrics 隔离资源解析器的度量实现
type sfntResourceMetrics struct{ *basefont.SFNT }

// fontShapeState 保存单次并发塑形独占的字体视图、HarfBuzz引擎与复写缓冲，避免并发共享Face缓存竞态
type fontShapeState struct {
	face *typefont.Face
	font *harfbuzz.Font
	buf  *harfbuzz.Buffer
}

// fontShaper 使用字体度量和原始数据提供可配置塑形，不依赖绘图后端
type fontShaper struct {
	metrics     FontMetrics
	shapeOnce   sync.Once
	shapeOTFont *typefont.Font
	shapeErr    error
	shapePool   sync.Pool
}

// shapingFace 固定双向排版的字体来源，不隐式替换字体
type shapingFace struct{ face *typefont.Face }

// sfntDataNumGlyphs 零分配读取独立SFNT数据maxp表中的字形总数
// 入参: data SFNT字体字节
// 返回: uint16 字形总数，无法识别时返回0
func sfntDataNumGlyphs(data []byte) uint16 {
	if len(data) < 12 {
		return 0
	}
	numTables := int(binary.BigEndian.Uint16(data[4:6]))
	if len(data) < 12+numTables*16 {
		return 0
	}
	for i := range numTables {
		pos := 12 + i*16
		if data[pos] == 'm' && data[pos+1] == 'a' && data[pos+2] == 'x' && data[pos+3] == 'p' {
			off := uint64(binary.BigEndian.Uint32(data[pos+8 : pos+12]))
			length := uint64(binary.BigEndian.Uint32(data[pos+12 : pos+16]))
			if length >= 6 && off+6 <= uint64(len(data)) {
				return binary.BigEndian.Uint16(data[int(off)+4 : int(off)+6])
			}
			return 0
		}
	}
	return 0
}

// sfntSerif 从OpenType OS/2表家族分类与PANOSE参数识别衬线字体
// 入参: os2 OS/2表字节
// 返回: bool 是否为衬线字体
func sfntSerif(os2 []byte) bool {
	if len(os2) >= 32 {
		switch os2[30] {
		case 1, 2, 3, 4, 5, 7:
			return true
		}
	}
	return len(os2) >= 42 && os2[32] == 2 && os2[33] >= 2 && os2[33] <= 10
}

// fontNameTokenStyle 识别单个小写字体名称词元携带的粗体与斜体语义
// 入参: token 小写名称词元
// 返回: bool 是否粗体, bool 是否斜体
func fontNameTokenStyle(token string) (bool, bool) {
	if token == "" {
		return false, false
	}
	base := token
	if len(base) > 2 && strings.HasSuffix(base, "mt") {
		base = base[:len(base)-2]
	}
	switch base {
	case "bolditalic", "boldoblique", "boldslanted", "italicbold", "obliquebold", "slantedbold",
		"semibolditalic", "demibolditalic", "extrabolditalic", "ultrabolditalic",
		"semiboldoblique", "demiboldoblique", "extraboldoblique", "ultraboldoblique",
		"heavyitalic", "heavyoblique", "blackitalic", "blackoblique", "demiitalic", "demioblique":
		return true, true
	case "bold", "semibold", "demibold", "extrabold", "ultrabold", "heavy", "black", "demi":
		return true, false
	case "italic", "oblique", "slanted":
		return false, true
	}
	for _, suffix := range [...]struct {
		text   string
		bold   bool
		italic bool
	}{
		{"semibolditalic", true, true},
		{"demibolditalic", true, true},
		{"extrabolditalic", true, true},
		{"ultrabolditalic", true, true},
		{"semiboldoblique", true, true},
		{"demiboldoblique", true, true},
		{"heavyitalic", true, true},
		{"blackitalic", true, true},
		{"bolditalic", true, true},
		{"boldoblique", true, true},
		{"boldslanted", true, true},
		{"italicbold", true, true},
		{"obliquebold", true, true},
		{"slantedbold", true, true},
		{"semibold", true, false},
		{"demibold", true, false},
		{"extrabold", true, false},
		{"ultrabold", true, false},
		{"bold", true, false},
		{"heavy", true, false},
		{"black", true, false},
		{"italic", false, true},
		{"oblique", false, true},
		{"slanted", false, true},
	} {
		if len(base) > len(suffix.text) && strings.HasSuffix(base, suffix.text) {
			return suffix.bold, suffix.italic
		}
	}
	return false, false
}

// fontNameExtraStyleFlags 基于已清理字体名与初步样式标志补充识别中文粗斜体词与英文分词样式
// 入参: clean 已剥离子集前缀的字体名称, bold 已有粗体标志, italic 已有斜体标志
// 返回: bool 合并后的粗体标志, bool 合并后的斜体标志
func fontNameExtraStyleFlags(clean string, bold, italic bool) (bool, bool) {
	if clean == "" || bold && italic {
		return bold, italic
	}
	if !bold && (strings.Contains(clean, "粗") || strings.Contains(clean, "大黑") || strings.Contains(clean, "特黑") || strings.Contains(clean, "超黑") || strings.Contains(clean, "重黑")) {
		bold = true
	}
	if !italic && (strings.Contains(clean, "斜体") || strings.Contains(clean, "倾斜")) {
		italic = true
	}
	if bold && italic {
		return true, true
	}
	for _, part := range strings.FieldsFunc(clean, func(r rune) bool {
		return r == ' ' || r == '-' || r == '_' || r == ',' || r == '/' || r == '.' || r == '(' || r == ')' || r == '\t'
	}) {
		tb, ti := fontNameTokenStyle(strings.ToLower(part))
		bold = bold || tb
		italic = italic || ti
		if bold && italic {
			return true, true
		}
	}
	return bold, italic
}

// fontNameStyleFlags 从清理后的字体名、字族名与子族名样式词提取粗斜体标志
// 入参: names 候选名称列表
// 返回: bool 是否粗体, bool 是否斜体
func fontNameStyleFlags(names ...string) (bool, bool) {
	var bold, italic bool
	for _, raw := range names {
		clean := codecpdf.EmbeddedFontName(strings.TrimSpace(raw))
		if clean == "" {
			continue
		}
		_, nb, ni := basefont.SplitNameStyle(clean)
		bold, italic = fontNameExtraStyleFlags(clean, bold || nb, italic || ni)
		if bold && italic {
			return true, true
		}
	}
	return bold, italic
}

// sfntDecodeNameTable 单次解码OpenType name表并同时提取主名称、字族名、子族名与去重全量名称列表
// 入参: data name表原始字节
// 返回: string 字体主名称, string 字体家族名称, string 字体子族名称, []string 去重全量名称列表
func sfntDecodeNameTable(data []byte) (string, string, string, []string) {
	if len(data) < 6 || binary.BigEndian.Uint16(data) > 1 {
		return "", "", "", nil
	}
	count := int(binary.BigEndian.Uint16(data[2:]))
	storage := int(binary.BigEndian.Uint16(data[4:]))
	if 6+count*12 > storage || storage > len(data) {
		return "", "", "", nil
	}
	type nameRec struct {
		platform uint16
		encoding uint16
		language uint16
		nameID   uint16
	}
	records := make([]nameRec, 0, count)
	values := make(map[[4]uint16]string)
	for i := range count {
		off := 6 + i*12
		rec := nameRec{
			platform: binary.BigEndian.Uint16(data[off:]),
			encoding: binary.BigEndian.Uint16(data[off+2:]),
			language: binary.BigEndian.Uint16(data[off+4:]),
			nameID:   binary.BigEndian.Uint16(data[off+6:]),
		}
		records = append(records, rec)
		switch rec.nameID {
		case 1, 2, 4, 6, 16, 17:
		default:
			continue
		}
		length := int(binary.BigEndian.Uint16(data[off+8:]))
		start := storage + int(binary.BigEndian.Uint16(data[off+10:]))
		end := start + length
		if end > len(data) {
			continue
		}
		var text string
		switch {
		case rec.platform == 0 || rec.platform == 3 && (rec.encoding == 0 || rec.encoding == 1 || rec.encoding == 10):
			if length%2 != 0 {
				continue
			}
			chars := make([]uint16, length/2)
			for j := range chars {
				chars[j] = binary.BigEndian.Uint16(data[start+j*2:])
			}
			text = string(utf16.Decode(chars))
		case rec.platform == 1 && rec.encoding == 0:
			text, _ = charmap.Macintosh.NewDecoder().String(string(data[start:end]))
		default:
			continue
		}
		values[[4]uint16{rec.platform, rec.encoding, rec.language, rec.nameID}] = text
	}
	pickFirst := func(ids ...uint16) string {
		for _, id := range ids {
			for _, rec := range records {
				if rec.nameID != id {
					continue
				}
				if v := values[[4]uint16{rec.platform, rec.encoding, rec.language, id}]; v != "" {
					return v
				}
			}
		}
		return ""
	}
	var allNames []string
	seen := make(map[string]bool)
	for _, rec := range records {
		key := [4]uint16{rec.platform, rec.encoding, rec.language, rec.nameID}
		text := values[key]
		switch rec.nameID {
		case 1, 16:
			key[3]++
			if style := values[key]; style != "" && text != "" {
				text += " " + style
			}
		case 4, 6:
		default:
			continue
		}
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			continue
		}
		norm := basefont.NormalizeName(trimmed)
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		allNames = append(allNames, trimmed)
	}
	return pickFirst(6, 4, 1), pickFirst(16, 1), pickFirst(17, 2), allNames
}

// sfntBinaryStyleFlags 从head与OS/2二进制表解析字体固有粗斜体标志
// 入参: tables OpenType字表映射
// 返回: bool 是否粗体, bool 是否斜体
func sfntBinaryStyleFlags(tables map[string][]byte) (bool, bool) {
	var bold, italic bool
	if head := tables["head"]; len(head) >= 46 {
		style := binary.BigEndian.Uint16(head[44:46])
		bold = style&1 != 0
		italic = style&2 != 0
	}
	if os2 := tables["OS/2"]; len(os2) >= 6 {
		weight := binary.BigEndian.Uint16(os2[4:6])
		if weight >= 600 && weight <= 1000 {
			bold = true
		}
		if len(os2) >= 64 {
			sel := binary.BigEndian.Uint16(os2[62:64])
			if sel&32 != 0 {
				bold = true
			}
			if sel&(1|512) != 0 {
				italic = true
			}
		}
	}
	return bold, italic
}

// sfntTableStyleFlags 综合head、OS/2与name表解析字体真实粗斜体元数据
// 入参: tables OpenType字表映射
// 返回: bool 是否粗体, bool 是否斜体
func sfntTableStyleFlags(tables map[string][]byte) (bool, bool) {
	bold, italic := sfntBinaryStyleFlags(tables)
	if (!bold || !italic) && len(tables["name"]) > 0 {
		nb, ni := fontNameStyleFlags(basefont.NamesFromTable(tables["name"])...)
		bold = bold || nb
		italic = italic || ni
	}
	return bold, italic
}

// isBuiltinSFNTBackend 判断字体后端是否使用内置SFNT实现
// 入参: backend 字体后端
// 返回: bool 是否为内置SFNT后端
func isBuiltinSFNTBackend(backend FontBackend) bool {
	switch backend.(type) {
	case SFNTBackend, *SFNTBackend, DefaultBackend, *DefaultBackend:
		return true
	default:
		return false
	}
}

// openFontWithDigest 优先透传已知SHA-256摘要打开字体，对内置只读字节免除大字体克隆
// 入参: backend 字体后端, data 字体字节, digest 可选SHA-256摘要, immutable 调用方是否保证data只读不可变
// 返回: FontMetrics 字体度量, error 解析错误
func openFontWithDigest(backend FontBackend, data []byte, digest [32]byte, immutable bool) (FontMetrics, error) {
	if isBuiltinSFNTBackend(backend) {
		return openSFNTFont(data, digest, immutable)
	}
	if digestBackend, ok := backend.(FontDigestBackend); ok {
		return digestBackend.OpenFontByDigest(data, digest)
	}
	return backend.OpenFont(data)
}

// openFontMetricsFromResource 优先直接复用FontResource内已解析的只读SFNT构造字体度量，免除双倍克隆、哈希与解析
// 入参: backend 字体后端, resource 已解析字体资源, digest 可选内容SHA-256摘要, immutable 调用方是否保证数据只读不可变
// 返回: FontMetrics 字体度量, error 解析错误
func openFontMetricsFromResource(backend FontBackend, resource *FontResource, digest [32]byte, immutable bool) (FontMetrics, error) {
	if resource == nil {
		return nil, fmt.Errorf("empty font resource")
	}
	if immutable && isBuiltinSFNTBackend(backend) {
		if sfnt := fontResourceSFNT(resource); sfnt != nil {
			return newSFNTFontMetricsFromCached(sfnt, resource.Data, digest), nil
		}
	}
	if digest == ([32]byte{}) && len(resource.Data) > 0 {
		if _, ok := backend.(FontDigestBackend); ok {
			digest = sha256.Sum256(resource.Data)
		}
	}
	return openFontWithDigest(backend, resource.Data, digest, immutable)
}

// isBuiltinSFNTFontResourceBackend 判断字体资源后端是否使用内置SFNT实现
// 入参: backend 字体资源后端
// 返回: bool 是否为内置SFNT资源后端
func isBuiltinSFNTFontResourceBackend(backend FontResourceBackend) bool {
	switch backend.(type) {
	case SFNTBackend, *SFNTBackend:
		return true
	default:
		return false
	}
}

// openFontResourceWithDigest 优先透传已知SHA-256摘要解析字体资源，对内置只读字节免除大字体克隆
// 入参: backend 字体资源后端, file 字体文件, index 集合索引, digest 可选SHA-256摘要, immutable 调用方是否保证数据只读不可变
// 返回: *FontResource 字体资源, error 解析错误
func openFontResourceWithDigest(backend FontResourceBackend, file FontFile, index int, digest [32]byte, immutable bool) (*FontResource, error) {
	if isBuiltinSFNTFontResourceBackend(backend) {
		return openSFNTFontResource(file, index, digest, immutable)
	}
	return backend.OpenFontResource(file, index)
}

// openSFNTFontResource 提取独立字体并按可选摘要复用进程级SFNT缓存构造字体资源
// 入参: file 字体文件, index 集合索引, digest 可选SHA-256摘要, immutable 调用方是否保证数据只读不可变
// 返回: *FontResource 字体资源, error 解析错误
func openSFNTFontResource(file FontFile, index int, digest [32]byte, immutable bool) (*FontResource, error) {
	var data []byte
	var err error
	if immutable {
		raw, derr := decodeFontContainer(file.Data)
		if derr != nil {
			return nil, derr
		}
		data, err = basefont.ExtractFaceImmutable(raw, index)
	} else {
		data, err = file.Face(index)
	}
	if err != nil {
		return nil, err
	}
	data, err = basefont.DefaultCFF2Font(data)
	if err != nil {
		return nil, err
	}
	if digest != ([32]byte{}) && (len(data) != len(file.Data) || len(data) == 0 || &data[0] != &file.Data[0]) {
		digest = [32]byte{}
	}
	var sfnt *basefont.SFNT
	if immutable {
		sfnt, err = basefont.ParseSFNTCachedImmutableByDigest(digest, data)
	} else {
		sfnt, err = basefont.ParseSFNTCachedByDigest(digest, data)
	}
	if err != nil {
		return nil, err
	}
	rawName, rawFamily, rawSubfamily, allNames := sfntDecodeNameTable(sfnt.Tables["name"])
	name := codecpdf.EmbeddedFontName(strings.TrimSpace(rawName))
	if name == "" {
		return nil, fmt.Errorf("font has no name")
	}
	family := codecpdf.EmbeddedFontName(strings.TrimSpace(rawFamily))
	bold, italic := sfntBinaryStyleFlags(sfnt.Tables)
	if !bold || !italic {
		nb, ni := fontNameStyleFlags(allNames...)
		bold = bold || nb
		italic = italic || ni
		if !bold || !italic {
			sb, si := fontNameStyleFlags(name, family, rawSubfamily)
			bold = bold || sb
			italic = italic || si
		}
	}
	extension := ".ttf"
	if sfnt.IsCFF {
		extension = ".otf"
	}
	return &FontResource{
		FontMetrics: sfntResourceMetrics{sfnt}, Data: data, Extension: extension,
		Font:      Font{FontName: name, FamilyName: family, Charset: "unicode", Bold: bold, Italic: italic, Serif: sfntSerif(sfnt.Tables["OS/2"]), FixedWidth: len(sfnt.Tables["post"]) >= 16 && binary.BigEndian.Uint32(sfnt.Tables["post"][12:]) != 0},
		CanSubset: basefont.Subsettable(sfnt),
	}, nil
}

// newSFNTFontMetricsFromCached 基于已缓存的只读SFNT与完整只读字节构造字体度量实例，跨渲染器复用托管于globalSFNTCache的Outliner与sfntFontBounds
// 入参: sfnt 只读SFNT实例, raw 完整只读独立字体字节, digest 内容摘要
// 返回: *sfntFontMetrics 字体度量实例
func newSFNTFontMetricsFromCached(sfnt *basefont.SFNT, raw []byte, digest [32]byte) *sfntFontMetrics {
	var singleRaw []byte
	if len(raw) >= 12 && !bytes.HasPrefix(raw, []byte("ttcf")) {
		singleRaw = raw
	}
	bounds := sfnt.SharedAux(func() any { return &sfntFontBounds{} }).(*sfntFontBounds)
	if digest != ([32]byte{}) && len(singleRaw) > 0 {
		bounds.writeOnce.Do(func() {
			bounds.written = singleRaw
			bounds.digest = digest
		})
	}
	metrics := &sfntFontMetrics{SFNT: sfnt, raw: singleRaw, digest: digest, outlines: sfnt.SharedOutliner(), bounds: bounds}
	metrics.fontShaper = &fontShaper{metrics: metrics}
	return metrics
}

// newLazySFNTFontMetrics 基于表级按需SFNT与元数据表目录指纹构造零整文件读盘的字体度量实例，跨渲染器复用托管于globalSFNTCache的Outliner与sfntFontBounds
// 入参: sfnt 表级按需SFNT实例, digest 元数据表目录指纹
// 返回: *sfntFontMetrics 懒加载字体度量实例
func newLazySFNTFontMetrics(sfnt *basefont.SFNT, digest [32]byte) *sfntFontMetrics {
	bounds := sfnt.SharedAux(func() any { return &sfntFontBounds{digest: digest} }).(*sfntFontBounds)
	metrics := &sfntFontMetrics{SFNT: sfnt, digest: digest, outlines: sfnt.SharedOutliner(), bounds: bounds}
	metrics.fontShaper = &fontShaper{metrics: metrics}
	return metrics
}

// openSFNTFont 按可选摘要复用进程级只读SFNT缓存构建字体度量
// 入参: data 字体字节, digest 可选SHA-256摘要, immutable 调用方是否保证data只读不可变
// 返回: FontMetrics 字体度量, error 解析错误
func openSFNTFont(data []byte, digest [32]byte, immutable bool) (FontMetrics, error) {
	converted, err := basefont.DefaultCFF2Font(data)
	if err != nil {
		return nil, err
	}
	convertedImmutable := immutable
	if len(converted) != len(data) || (len(data) > 0 && &converted[0] != &data[0]) {
		digest = [32]byte{}
		convertedImmutable = true
	}
	if !convertedImmutable {
		converted = bytes.Clone(converted)
		convertedImmutable = true
	}
	sfnt, err := basefont.ParseSFNTCachedImmutableByDigest(digest, converted)
	if err != nil {
		return nil, err
	}
	return newSFNTFontMetricsFromCached(sfnt, converted, digest), nil
}

// canonicalLanguageTag 按BCP47语法校验并规范化语言标签，不引入外部语言包
// 入参: raw 原始语言标签
// 返回: string 规范化语言标签, error 语法错误
func canonicalLanguageTag(raw string) (string, error) {
	normalized := strings.ReplaceAll(raw, "_", "-")
	if normalized == "" || strings.HasPrefix(normalized, "-") || strings.HasSuffix(normalized, "-") {
		return "", fmt.Errorf("invalid language tag %q", raw)
	}
	parts := strings.Split(normalized, "-")
	for i, part := range parts {
		if len(part) == 0 || len(part) > 8 {
			return "", fmt.Errorf("invalid language tag %q", raw)
		}
		alphaOnly := true
		for j := 0; j < len(part); j++ {
			c := part[j]
			isAlpha := c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
			isDigit := c >= '0' && c <= '9'
			if !isAlpha && !isDigit {
				return "", fmt.Errorf("invalid language tag %q", raw)
			}
			if !isAlpha {
				alphaOnly = false
			}
		}
		if i == 0 {
			if part == "x" || part == "X" {
				if len(parts) < 2 {
					return "", fmt.Errorf("invalid language tag %q", raw)
				}
				parts[i] = "x"
				continue
			}
			if !alphaOnly || len(part) == 1 || len(part) == 4 {
				return "", fmt.Errorf("invalid language tag %q", raw)
			}
			parts[i] = strings.ToLower(part)
			continue
		}
		if len(part) == 1 {
			if i == len(parts)-1 {
				return "", fmt.Errorf("invalid language tag %q", raw)
			}
			parts[i] = strings.ToLower(part)
		} else if len(part) == 4 && alphaOnly && len(parts[i-1]) > 1 {
			parts[i] = strings.ToUpper(part[:1]) + strings.ToLower(part[1:])
		} else if (len(part) == 2 && alphaOnly || len(part) == 3 && !alphaOnly) && len(parts[i-1]) > 1 {
			parts[i] = strings.ToUpper(part)
		} else {
			parts[i] = strings.ToLower(part)
		}
	}
	return strings.Join(parts, "-"), nil
}

// getOrParse 从64MB有界LRU缓存读取或解析只读*typefont.Font，免除跨渲染器重复解析整字体
// 入参: data 只读字体字节, digest 可选内容SHA-256摘要
// 返回: *typefont.Font 只读字库, error 解析错误
func (c *shapeFontLRUCache) getOrParse(data []byte, digest [32]byte) (*typefont.Font, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("empty shaping font data")
	}
	if len(data) > shapeFontCacheMaxItemBytes {
		face, err := typefont.ParseTTF(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		return face.Font, nil
	}
	if digest == ([32]byte{}) {
		digest = sha256.Sum256(data)
	}
	key := shapeFontCacheKey{digest: digest, size: len(data)}
	c.mu.Lock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		font := elem.Value.(*shapeFontCacheEntry).font
		c.mu.Unlock()
		return font, nil
	}
	c.mu.Unlock()
	face, err := typefont.ParseTTF(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	parsed := face.Font
	cost := len(data) + 4096
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		return elem.Value.(*shapeFontCacheEntry).font, nil
	}
	for c.order.Len() > 0 && (c.order.Len() >= shapeFontCacheMaxEntries || c.bytes+cost > shapeFontCacheMaxBytes) {
		tail := c.order.Back()
		c.order.Remove(tail)
		evicted := tail.Value.(*shapeFontCacheEntry)
		delete(c.entries, evicted.key)
		c.bytes -= evicted.cost
	}
	elem := c.order.PushFront(&shapeFontCacheEntry{key: key, font: parsed, cost: cost})
	c.entries[key] = elem
	c.bytes += cost
	return parsed, nil
}

// available 判断已准备字体是否具备可用字库数据或表级按需度量实例
// 返回: bool 是否可用
func (p *PreparedFont) available() bool {
	return p != nil && (len(p.Data) > 0 || p.lazyMetrics != nil)
}

// materializeData 按需物化已准备字体的完整只读独立SFNT字节，已物化时零拷贝返回
// 返回: []byte 只读完整字体字节, error 不可用或读盘错误
func (p *PreparedFont) materializeData() ([]byte, error) {
	if p == nil {
		return nil, fmt.Errorf("empty font data")
	}
	if len(p.Data) > 0 && !isLightMetricsSentinel(p.Data) {
		return p.Data, nil
	}
	if p.lazyMetrics != nil {
		return p.lazyMetrics.materializeData()
	}
	return nil, fmt.Errorf("empty font data")
}

// ResolveFont 使用配置的字体后端解析资源，保留精确匹配与回退的区别
// 页面取消及后端取消、超时结果不缓存，后续调用可重试
// 入参: id 字体资源标识, exact 是否要求精确匹配
// 返回: ResolvedFont 字体与来源, error 解析错误
func (r *Renderer) ResolveFont(id string, exact bool) (ResolvedFont, error) {
	if r.pageContext != nil {
		if err := r.pageContext.Err(); err != nil {
			return ResolvedFont{}, err
		}
	}
	fontsBackend := r.backendState.font()
	if fontsBackend == nil {
		return ResolvedFont{}, fmt.Errorf("fonts: %w", ErrBackendUnavailable)
	}
	key := resolvedFontKey{id: id, exact: exact, definition: r.fontDefinition(id)}
	if key.definition != nil && key.definition.ID != "" {
		key.id = key.definition.ID
	}
	if cached, ok := r.resolvedFonts[key]; ok {
		return cached.font, cached.err
	}
	resolved, err := fontsBackend.ResolveFont(r, key.id, exact)
	if r.pageContext != nil {
		if err := r.pageContext.Err(); err != nil {
			return ResolvedFont{}, err
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ResolvedFont{}, err
	}
	if isLightMetricsSentinel(resolved.Data) {
		return resolved, err
	}
	key.definition = r.fontDefinition(id)
	if key.definition != nil && key.definition.ID != "" {
		key.id = key.definition.ID
	}
	r.resolvedFonts[key] = resolvedFontResult{font: resolved, err: err}
	return resolved, err
}

// PrepareFont 统一处理内嵌字体包装和索引映射，供各编译器复用并合并并发修复请求
// 子渲染器按原始内容复用只读包装结果，各文档及页面作用域保留独立的来源信息
// 入参: id 字体资源标识
// 返回: *PreparedFont 绘制字体, error 字体解析错误
func (r *Renderer) PrepareFont(id string) (*PreparedFont, error) {
	return r.prepareFont(id, true)
}

// prepareFontNative 为库内原生渲染与导出准备字体，默认后端跳过私用区cmap重建并启用系统字体表级懒读
// 入参: id 字体资源标识
// 返回: *PreparedFont 绘制字体, error 字体解析错误
func (r *Renderer) prepareFontNative(id string) (*PreparedFont, error) {
	if r.backendState.isBuiltinSFNT() {
		return r.prepareFontLazy(id)
	}
	return r.prepareFont(id, true)
}

// prepareFontLazy 为支持表级懒加载的原生渲染与导出路径准备字体，外部磁盘字体零整文件物化
// 入参: id 字体资源标识
// 返回: *PreparedFont 绘制字体, error 字体解析错误
func (r *Renderer) prepareFontLazy(id string) (*PreparedFont, error) {
	if r.pageContext != nil {
		if err := r.pageContext.Err(); err != nil {
			return nil, err
		}
	}
	if !r.backendState.isBuiltinSFNT() {
		return r.prepareFont(id, true)
	}
	origID := id
	definition := r.fontDefinition(id)
	if definition != nil && definition.ID != "" {
		id = definition.ID
	}
	if definition != nil && definition.FontFile != "" {
		return r.prepareFont(id, false)
	}
	if r.fontSourcesCache != nil && r.fontSourcesCache.preparedLazy != nil {
		if cached := r.fontSourcesCache.preparedLazy[id]; cached != nil && cached.definition == definition {
			if origID != id {
				r.fontSourcesCache.preparedLazy[origID] = cached
			}
			return cached, nil
		}
	}
	if r.textContentOnly && r.fontSourcesCache != nil && r.fontSourcesCache.preparedLight != nil {
		if cached := r.fontSourcesCache.preparedLight[id]; cached != nil && cached.definition == definition {
			if origID != id {
				r.fontSourcesCache.preparedLight[origID] = cached
			}
			return cached, nil
		}
	}
	resolved, err := r.resolveFontSourceMode(r.backendState.font(), id, false, true)
	if err != nil {
		return nil, err
	}
	definition = r.fontDefinition(id)
	if definition != nil && definition.ID != "" {
		id = definition.ID
	}
	if definition != nil && definition.FontFile != "" {
		return r.prepareFont(id, false)
	}
	prepared := &PreparedFont{ResolvedFont: resolved, definition: definition}
	if isLightMetricsSentinel(resolved.Data) {
		if r.textContentOnly && r.fontSourcesCache != nil {
			if r.fontSourcesCache.preparedLight == nil {
				r.fontSourcesCache.preparedLight = make(map[string]*PreparedFont)
			}
			r.fontSourcesCache.preparedLight[id] = prepared
			if origID != id {
				r.fontSourcesCache.preparedLight[origID] = prepared
			}
		}
		return prepared, nil
	}
	if r.fontSourcesCache != nil {
		if r.fontSourcesCache.preparedLazy == nil {
			r.fontSourcesCache.preparedLazy = make(map[string]*PreparedFont)
		}
		r.fontSourcesCache.preparedLazy[id] = prepared
		if origID != id {
			r.fontSourcesCache.preparedLazy[origID] = prepared
		}
	}
	return prepared, nil
}

// preparedMetricsLazy 优先零锁返回表级懒加载度量，否则回退标准度量缓存
// 入参: prepared 已准备字体
// 返回: FontMetrics 字体度量, error 解析错误
func (r *Renderer) preparedMetricsLazy(prepared *PreparedFont) (FontMetrics, error) {
	if prepared != nil && prepared.lazyMetrics != nil {
		return prepared.lazyMetrics, nil
	}
	return r.preparedMetrics(prepared)
}

// prepareFont 按是否构建私用区映射准备并缓存字体，健康SFNT在原生路径零拷贝直通
// 入参: id 字体资源标识, fixCmap 是否强制重建含私用区cmap及Glyphs映射
// 返回: *PreparedFont 绘制字体, error 字体解析错误
func (r *Renderer) prepareFont(id string, fixCmap bool) (*PreparedFont, error) {
	if r.pageContext != nil {
		if err := r.pageContext.Err(); err != nil {
			return nil, err
		}
	}
	origID := id
	definition := r.fontDefinition(id)
	if definition != nil && definition.ID != "" {
		id = definition.ID
	}
	localCache := r.preparedFonts
	if !fixCmap {
		localCache = r.preparedNativeFonts
	}
	if cached := localCache[id]; cached != nil && cached.definition == definition {
		if origID != id {
			localCache[origID] = cached
		}
		return cached, nil
	}
	if r.textContentOnly && r.fontSourcesCache != nil && r.fontSourcesCache.preparedLight != nil {
		if cached := r.fontSourcesCache.preparedLight[id]; cached != nil && cached.definition == definition {
			if origID != id {
				r.fontSourcesCache.preparedLight[origID] = cached
			}
			return cached, nil
		}
	}
	var resolved ResolvedFont
	var err error
	if r.backendState.isBuiltinSFNT() && definition != nil && definition.FontFile != "" {
		resolved, err = r.resolveFontSourceOptions(r.backendState.font(), id, false, false, false)
	} else {
		resolved, err = r.ResolveFont(id, false)
	}
	if err != nil {
		return nil, err
	}
	definition = r.fontDefinition(id)
	if definition != nil && definition.ID != "" {
		id = definition.ID
	}
	prepared := &PreparedFont{ResolvedFont: resolved, definition: definition}
	if isLightMetricsSentinel(resolved.Data) {
		if r.textContentOnly && resolved.digest != ([32]byte{}) && r.fontSourcesCache != nil {
			if r.fontSourcesCache.preparedLight == nil {
				r.fontSourcesCache.preparedLight = make(map[string]*PreparedFont)
			}
			r.fontSourcesCache.preparedLight[id] = prepared
			if origID != id {
				r.fontSourcesCache.preparedLight[origID] = prepared
			}
		}
		return prepared, nil
	}
	if definition != nil && definition.FontFile != "" && len(resolved.Data) > 0 {
		digest := resolved.digest
		if digest == ([32]byte{}) {
			digest = r.fontDigest(resolved.Data)
		}
		key := preparedFontCacheKey{digest: digest, fixCmap: fixCmap}
		ctx := r.pageContext
		if ctx == nil {
			ctx = r.outputContext()
		}
		content, err := r.fontPreparations.load(ctx, key, func() (PreparedFont, int, error) {
			out := PreparedFont{ResolvedFont: ResolvedFont{Data: resolved.Data, digest: digest}, hasPacked: fixCmap}
			if !fixCmap {
				if fixed, data, missingCmap, fixErr := basefont.FixDataForNative(resolved.Data, true); fixErr == nil {
					out.Data = data
					if fixed {
						out.digest = r.fontDigest(data)
					}
					out.numGlyphs = sfntDataNumGlyphs(out.Data)
					if cidToGID := basefont.CFFCIDToGID(resolved.Data); len(cidToGID) > 0 {
						out.cidToGID = cidToGID
						if missingCmap || !basefont.HasSFNTCmapMapping(resolved.Data) {
							out.preferCID = true
						}
					}
				} else {
					out.numGlyphs = sfntDataNumGlyphs(out.Data)
					out.cidToGID = basefont.CFFCIDToGID(resolved.Data)
				}
			} else if fixed, data, mapping, missingCmap, fixErr := basefont.FixDataAggressive(resolved.Data, true, true); fixErr == nil {
				out.Data = data
				if fixed {
					out.digest = r.fontDigest(data)
				}
				out.numGlyphs = sfntDataNumGlyphs(out.Data)
				cidToGID := basefont.CFFCIDToGID(resolved.Data)
				if len(cidToGID) > 0 {
					out.cidToGID = cidToGID
				}
				if mapping != nil {
					glyphCap := len(mapping)
					if out.numGlyphs > 0 && int(out.numGlyphs) < glyphCap {
						glyphCap = int(out.numGlyphs)
					}
					out.Glyphs = make(map[uint16]rune, glyphCap)
					for character, glyph := range mapping {
						if character == basefont.PackedGlyphRune(glyph) {
							out.Glyphs[glyph] = character
						}
					}
					for character, glyph := range mapping {
						if _, ok := out.Glyphs[glyph]; !ok {
							out.Glyphs[glyph] = character
						}
					}
					if len(cidToGID) > 0 {
						cids := make(map[uint16]rune, len(cidToGID))
						for cid, gid := range cidToGID {
							if mapped, ok := out.Glyphs[gid]; ok {
								cids[cid] = mapped
							}
						}
						out.CIDs = cids
						if missingCmap || !basefont.HasSFNTCmapMapping(resolved.Data) {
							out.preferCID = true
						}
					}
				}
			} else {
				out.CIDs = basefont.GetCFFCIDRuneMap(resolved.Data)
				out.cidToGID = basefont.CFFCIDToGID(resolved.Data)
				out.numGlyphs = sfntDataNumGlyphs(out.Data)
			}
			cost := len(out.Data) + (len(out.Glyphs)+len(out.CIDs)+len(out.cidToGID))*16 + 512
			return out, cost, nil
		})
		if err != nil {
			return nil, err
		}
		prepared.Data, prepared.Glyphs, prepared.CIDs, prepared.cidToGID, prepared.numGlyphs, prepared.preferCID, prepared.hasPacked, prepared.digest = content.Data, content.Glyphs, content.CIDs, content.cidToGID, content.numGlyphs, content.preferCID, content.hasPacked, content.digest
	}
	localCache[id] = prepared
	if origID != id {
		localCache[origID] = prepared
	}
	return prepared, nil
}

// fontDigest 计算字体字节内容的SHA-256摘要
// 入参: data 字体数据
// 返回: [32]byte 字体摘要
func (r *Renderer) fontDigest(data []byte) [32]byte {
	return sha256.Sum256(data)
}

// resetFontCache 重置字体解析及字形缓存，替换为新本地实例而不清空跨Fork共享缓存
func (r *Renderer) resetFontCache() {
	r.fontSourcesCache = newFontSourceCache(r.runtime())
	r.resetFontBackendCache()
}

// resetFontBackendCache 重置后端字体对象缓存，替换为新本地实例而不清空跨Fork共享缓存
func (r *Renderer) resetFontBackendCache() {
	runtime := r.runtime()
	r.sharedBackendMu.Lock()
	r.sharedBackendStates = make(map[any]any)
	r.sharedBackendMu.Unlock()
	r.preparedFonts = make(map[string]*PreparedFont)
	r.preparedNativeFonts = make(map[string]*PreparedFont)
	r.fontPreparations = newRenderCache[preparedFontCacheKey, PreparedFont](runtime, 64<<20)
	r.resolvedFonts = make(map[resolvedFontKey]resolvedFontResult)
	if r.fontSourcesCache != nil {
		r.fontSourcesCache.fallback = ResolvedFont{}
		r.fontSourcesCache.fallbackRead = false
		r.fontSourcesCache.lazyFallback = ResolvedFont{}
		r.fontSourcesCache.lazyFallbackRead = false
		r.fontSourcesCache.preparedLazy = nil
		r.fontSourcesCache.preparedLight = nil
	}
	r.fontMetrics = newRenderCache[[32]byte, FontMetrics](runtime, 64<<20)
	r.glyphOutlines = newShardedGlyphOutlineCache(runtime, 16<<20)
	for _, state := range r.backendStates {
		if fonts, ok := state.(interface{ resetFonts() }); ok {
			fonts.resetFonts()
		}
	}
}

// ResolveFont 按需加载字体资源，保留内嵌数据及外部字体的名称、样式和集合索引匹配
// 入参: r 渲染器, id 字体标识, exact 是否禁止无关回退
// 返回: ResolvedFont 字体与来源, error 字体不可用错误
func (b SFNTBackend) ResolveFont(r *Renderer, id string, exact bool) (ResolvedFont, error) {
	return r.resolveFontSource(b, id, exact)
}

// OpenFont 解析独立SFNT数据，度量与原有编辑排版保持一致
// 入参: data 字体数据
// 返回: FontMetrics 字体度量, error 解析错误
func (SFNTBackend) OpenFont(data []byte) (FontMetrics, error) {
	return openSFNTFont(data, [32]byte{}, false)
}

// OpenFontByDigest 校验缓存命中字节一致以避免重复SHA-256，未命中或外部伪造摘要时按真实摘要解析
// 入参: data 字体数据, digest 可选内容SHA-256摘要
// 返回: FontMetrics 字体度量, error 解析错误
func (SFNTBackend) OpenFontByDigest(data []byte, digest [32]byte) (FontMetrics, error) {
	if digest != ([32]byte{}) && len(data) > 0 {
		if sfnt, raw, ok := basefont.LookupSFNTCachedVerified(digest, data); ok {
			return newSFNTFontMetricsFromCached(sfnt, raw, digest), nil
		}
	}
	var verified [32]byte
	if len(data) > 0 {
		verified = sha256.Sum256(data)
	}
	return openSFNTFont(data, verified, false)
}

// Name 返回资源后端标识
// 返回: string 后端标识
func (SFNTBackend) Name() string { return "sfnt" }

// OpenFontResource 提取独立字体并读取名称、样式和裁剪能力
// CFF2使用默认实例的静态轮廓，不改变原字体文件
// 入参: file 字体文件, index 集合索引
// 返回: *FontResource 字体资源, error 解析错误
func (SFNTBackend) OpenFontResource(file FontFile, index int) (*FontResource, error) {
	return openSFNTFontResource(file, index, [32]byte{}, false)
}

// SubsetFont 裁剪新建字体并按要求保留显式字形编号
// 入参: data 字体数据, glyphs 用字, preserve 是否保留编号
// 返回: []byte 子集, error 裁剪错误
func (SFNTBackend) SubsetFont(data []byte, glyphs []uint16, preserve bool) ([]byte, error) {
	return basefont.SubsetSFNT(data, glyphs, preserve)
}

// SubsetSourceFont 按全包引用裁剪原字体，不确定时保留原资源
// 入参: data 字体数据, usage 用字信息
// 返回: []byte 子集, error 裁剪错误
func (SFNTBackend) SubsetSourceFont(data []byte, usage FontUsage) ([]byte, error) {
	u := &basefont.Usage{Characters: make(map[rune]bool), Glyphs: make(map[uint16]bool), Unsafe: usage.Unsafe}
	for _, char := range usage.Characters {
		u.Characters[char] = true
	}
	for _, glyph := range usage.Glyphs {
		u.Glyphs[glyph] = true
	}
	return basefont.SubsetSourceSFNT(data, u), nil
}

// cachedWrite 返回只读缓存的字体字节与摘要，未修改表时零拷贝复用原独立字体切片，懒字体按需物化
// 返回: []byte 只读字体数据, [32]byte 内容或表目录摘要
func (f sfntFontMetrics) cachedWrite() ([]byte, [32]byte) {
	f.bounds.writeOnce.Do(func() {
		if len(f.raw) > 0 {
			f.bounds.written = f.raw
		} else if data, err := f.SFNT.MaterializeOTF(); err == nil {
			f.bounds.written = data
		}
		if f.bounds.digest == ([32]byte{}) {
			if f.digest != ([32]byte{}) {
				f.bounds.digest = f.digest
			} else {
				f.bounds.digest = sha256.Sum256(f.bounds.written)
			}
		}
	})
	if len(f.raw) > 0 {
		digest := f.digest
		if digest == ([32]byte{}) {
			digest = f.bounds.digest
		}
		return f.raw, digest
	}
	return f.bounds.written, f.bounds.digest
}

// materializeData 按需物化只读完整单字体字节，懒加载字体仅在显式需要整字体字节时读盘
// 返回: []byte 只读独立SFNT字节, error 读取或序列化错误
func (f sfntFontMetrics) materializeData() ([]byte, error) {
	if len(f.raw) > 0 {
		return f.raw, nil
	}
	return f.SFNT.MaterializeOTF()
}

// Write 返回字体数据，不修改字体元信息
// 返回: []byte 独立SFNT数据
func (f sfntFontMetrics) Write() []byte {
	data, _ := f.cachedWrite()
	return slices.Clone(data)
}

// resolvedFace 仅读取已加载name、head与OS/2小表获取字面信息，不触发懒字体整文件物化
// 返回: FontFace 字面信息, error 名称表错误
func (f sfntFontMetrics) resolvedFace() (FontFace, error) {
	f.bounds.faceOnce.Do(func() {
		face := basefont.TableFaceInfo(f.Tables, 0, 0xffff, 0xffff)
		if face.FullName == "" {
			f.bounds.faceErr = fmt.Errorf("font 0 has no usable name")
			return
		}
		f.bounds.face = FontFace(face)
	})
	if f.bounds.faceErr != nil {
		return FontFace{}, f.bounds.faceErr
	}
	return f.bounds.face, nil
}

// styleFlags 惰性解析并缓存当前字体的真实粗斜体属性
// 返回: bool 是否粗体, bool 是否斜体
func (f sfntFontMetrics) styleFlags() (bool, bool) {
	f.bounds.styleOnce.Do(func() {
		f.bounds.styleBold, f.bounds.styleItalic = sfntTableStyleFlags(f.Tables)
	})
	return f.bounds.styleBold, f.bounds.styleItalic
}

// resolvedWrite 复用只读写出数据、摘要与首个字面信息，避免重复解析SFNT表
// 返回: []byte 字体字节, [32]byte 内容摘要, FontFace 字面信息, error 解析错误
func (f sfntFontMetrics) resolvedWrite() ([]byte, [32]byte, FontFace, error) {
	data, digest := f.cachedWrite()
	face, err := f.resolvedFace()
	if err != nil {
		return nil, [32]byte{}, FontFace{}, err
	}
	return data, digest, face, nil
}

// GlyphOutline 返回基线原点、纵轴向下的字形轮廓
// 入参: glyph 字形编号, size 字号，单位为毫米
// 返回: GeometryPath 字形路径, error 字形解析错误
func (f sfntFontMetrics) GlyphOutline(glyph uint16, size float64) (GeometryPath, error) {
	if !rasterPositive(size) || glyph >= f.NumGlyphs() {
		return nil, fmt.Errorf("invalid glyph or size")
	}
	path := &glyphGeometry{}
	if err := f.outlines.Path(path, glyph, size/float64(f.UnitsPerEm())); err != nil {
		return nil, err
	}
	return path.path, nil
}

// cachedGlyphBounds 仅从无锁原子边界缓存读取已计算的字形边界，未命中时不触发轮廓解析
// 入参: glyph 字形编号, size 字号，单位为毫米
// 返回: Box 字形边界, bool 是否命中缓存
func (f sfntFontMetrics) cachedGlyphBounds(glyph uint16, size float64) (Box, bool) {
	if !rasterPositive(size) || glyph >= f.NumGlyphs() {
		return Box{}, false
	}
	block := f.bounds.blocks[glyph>>8].Load()
	if block == nil {
		return Box{}, false
	}
	slot := &block[glyph&0xFF]
	switch slot.state.Load() {
	case 1:
		scale := size / float64(f.UnitsPerEm())
		b := slot.box
		return Box{X: b.X * scale, Y: b.Y * scale, W: b.W * scale, H: b.H * scale}, true
	case 2:
		return Box{}, true
	default:
		return Box{}, false
	}
}

// fontGlobalBounds 返回字体head表全局FontBBox缩放后的保守超集边界，无效时返回false
// 入参: size 字号，单位为毫米
// 返回: Box 全局保守边界, bool 是否可用
func (f sfntFontMetrics) fontGlobalBounds(size float64) (Box, bool) {
	if !rasterPositive(size) || f.SFNT == nil {
		return Box{}, false
	}
	xMin, yMin, xMax, yMax, ok := f.SFNT.FontBBox()
	if !ok {
		return Box{}, false
	}
	scale := size / float64(f.UnitsPerEm())
	pad := 2 * scale
	return Box{
		X: float64(xMin)*scale - pad,
		Y: -float64(yMax)*scale - pad,
		W: float64(xMax-xMin)*scale + 2*pad,
		H: float64(yMax-yMin)*scale + 2*pad,
	}, true
}

// storeFastGlyphBounds 原子写入单字形快速整数边界或空/无效标记至两级无锁块缓存
// 入参: glyph 字形编号, state 状态码(1有效带pad/2空/4无效/5有效精确), bbox 原始设计单位整数边界
func (f sfntFontMetrics) storeFastGlyphBounds(glyph uint16, state uint32, bbox [4]int16) {
	bi, si := glyph>>8, glyph&0xFF
	block := f.bounds.fastGlyphBoundsBlocks[bi].Load()
	if block == nil {
		created := new(sfntFastGlyphBoundsBlock)
		if f.bounds.fastGlyphBoundsBlocks[bi].CompareAndSwap(nil, created) {
			block = created
		} else {
			block = f.bounds.fastGlyphBoundsBlocks[bi].Load()
		}
	}
	slot := &block[si]
	if slot.state.CompareAndSwap(0, 3) {
		slot.bbox = bbox
		slot.state.Store(state)
	}
}

// cachedFastGlyphBounds 仅从无锁精确与整数块缓存查询字形边界，未命中时不触发任何字库表读取
// 入参: glyph 字形编号, size 字号，单位为毫米
// 返回: Box 字形边界, bool 边界是否有效, bool 是否命中内存缓存
func (f sfntFontMetrics) cachedFastGlyphBounds(glyph uint16, size float64) (Box, bool, bool) {
	if cached, ok := f.cachedGlyphBounds(glyph, size); ok {
		return cached, true, true
	}
	if !rasterPositive(size) || glyph >= f.NumGlyphs() {
		return Box{}, false, true
	}
	if block := f.bounds.fastGlyphBoundsBlocks[glyph>>8].Load(); block != nil {
		slot := &block[glyph&0xFF]
		switch slot.state.Load() {
		case 1:
			scale := size / float64(f.UnitsPerEm())
			pad := 2 * scale
			b := slot.bbox
			return Box{
				X: float64(b[0])*scale - pad,
				Y: -float64(b[3])*scale - pad,
				W: float64(b[2]-b[0])*scale + 2*pad,
				H: float64(b[3]-b[1])*scale + 2*pad,
			}, true, true
		case 2:
			return Box{}, true, true
		case 4:
			return Box{}, false, true
		case 5:
			scale := size / float64(f.UnitsPerEm())
			b := slot.bbox
			return Box{
				X: float64(b[0]) * scale,
				Y: -float64(b[3]) * scale,
				W: float64(b[2]-b[0]) * scale,
				H: float64(b[3]-b[1]) * scale,
			}, true, true
		}
	}
	return Box{}, false, false
}

// fastGlyphBounds 快速获取字形保守边界，优先命中无锁精确或整数块缓存，TrueType直读glyf头，CFF缓存精确与整数结果
// 入参: glyph 字形编号, size 字号，单位为毫米
// 返回: Box 字形边界, bool 是否成功获取
func (f sfntFontMetrics) fastGlyphBounds(glyph uint16, size float64) (Box, bool) {
	if box, ok, hit := f.cachedFastGlyphBounds(glyph, size); hit {
		return box, ok
	}
	if f.IsTrueType {
		xMin, yMin, xMax, yMax, empty, ok := f.outlines.FastGlyphBounds(glyph)
		if !ok {
			f.storeFastGlyphBounds(glyph, 4, [4]int16{})
			return Box{}, false
		}
		if empty {
			f.storeFastGlyphBounds(glyph, 2, [4]int16{})
			return Box{}, true
		}
		f.storeFastGlyphBounds(glyph, 1, [4]int16{xMin, yMin, xMax, yMax})
		scale := size / float64(f.UnitsPerEm())
		pad := 2 * scale
		return Box{
			X: float64(xMin)*scale - pad,
			Y: -float64(yMax)*scale - pad,
			W: float64(xMax-xMin)*scale + 2*pad,
			H: float64(yMax-yMin)*scale + 2*pad,
		}, true
	}
	box, err := f.GlyphBounds(glyph, size)
	if err != nil {
		f.storeFastGlyphBounds(glyph, 4, [4]int16{})
		return Box{}, false
	}
	if box == (Box{}) {
		f.storeFastGlyphBounds(glyph, 2, [4]int16{})
		return Box{}, true
	}
	inv := float64(f.UnitsPerEm()) / size
	x0, x1 := math.Floor(box.X*inv), math.Ceil((box.X+box.W)*inv)
	y0, y1 := math.Floor(-(box.Y+box.H)*inv), math.Ceil(-box.Y*inv)
	if x0 >= math.MinInt16 && x1 <= math.MaxInt16 && y0 >= math.MinInt16 && y1 <= math.MaxInt16 {
		f.storeFastGlyphBounds(glyph, 5, [4]int16{int16(x0), int16(y0), int16(x1), int16(y1)})
	}
	return box, true
}

// GlyphBounds 返回字形轮廓的精确边界，按无量纲数组索引缓存消除锁争用与满表清空
// 入参: glyph 字形编号, size 字号，单位为毫米
// 返回: Box 字形边界, error 字形解析错误
func (f sfntFontMetrics) GlyphBounds(glyph uint16, size float64) (Box, error) {
	if !rasterPositive(size) || glyph >= f.NumGlyphs() {
		return Box{}, fmt.Errorf("invalid glyph or size")
	}
	if cached, ok := f.cachedGlyphBounds(glyph, size); ok {
		return cached, nil
	}
	scale := size / float64(f.UnitsPerEm())
	bi, si := glyph>>8, glyph&0xFF
	var unitBox Box
	empty, err := f.outlines.EmptyGlyph(glyph)
	if err != nil {
		return Box{}, err
	}
	if !empty {
		outline, outlineErr := f.GlyphOutline(glyph, float64(f.UnitsPerEm()))
		if outlineErr != nil {
			return Box{}, outlineErr
		}
		unitBox, outlineErr = outline.Bounds()
		if outlineErr != nil {
			return Box{}, outlineErr
		}
		empty = unitBox == (Box{})
	}
	block := f.bounds.blocks[bi].Load()
	if block == nil {
		created := new(sfntGlyphBoundsBlock)
		if f.bounds.blocks[bi].CompareAndSwap(nil, created) {
			block = created
		} else {
			block = f.bounds.blocks[bi].Load()
		}
	}
	slot := &block[si]
	if slot.state.CompareAndSwap(0, 3) {
		if empty {
			slot.state.Store(2)
		} else {
			slot.box = unitBox
			slot.state.Store(1)
		}
	}
	if empty {
		return Box{}, nil
	}
	return Box{X: unitBox.X * scale, Y: unitBox.Y * scale, W: unitBox.W * scale, H: unitBox.H * scale}, nil
}

// GlyphWarning 返回无效字形指令后保留设计轮廓的提示，原始字体不变
// 入参: glyph 字形编号
// 返回: error 恢复原因，无恢复时为空
func (f sfntFontMetrics) GlyphWarning(glyph uint16) error {
	return f.outlines.GlyphWarning(glyph)
}

// GlyphOutlines 批量提取字形轮廓，重复编号只解析一次
// 入参: glyphs 字形编号, size 毫米字号
// 返回: []GeometryPath 同序只读轮廓, error 轮廓错误
func (f sfntFontMetrics) GlyphOutlines(glyphs []uint16, size float64) ([]GeometryPath, error) {
	if !rasterPositive(size) {
		return nil, fmt.Errorf("invalid glyph size")
	}
	result := make([]GeometryPath, len(glyphs))
	paths := make(map[uint16]GeometryPath, len(glyphs))
	for i, glyph := range glyphs {
		path, ok := paths[glyph]
		if !ok {
			var err error
			path, err = f.GlyphOutline(glyph, size)
			if err != nil {
				return nil, err
			}
			paths[glyph] = path
		}
		result[i] = path
	}
	return result, nil
}

// MoveTo 开始子路径
// 入参: x 横坐标, y 纵坐标
func (p *glyphGeometry) MoveTo(x, y float64) {
	p.path = append(p.path, GeometrySegment{Verb: GeometryMove, End: Point{X: x, Y: -y}})
}

// LineTo 添加直线
// 入参: x 横坐标, y 纵坐标
func (p *glyphGeometry) LineTo(x, y float64) {
	p.path = append(p.path, GeometrySegment{Verb: GeometryLine, End: Point{X: x, Y: -y}})
}

// QuadTo 添加二次贝塞尔曲线
// 入参: cx 控制点横坐标, cy 控制点纵坐标, x 终点横坐标, y 终点纵坐标
func (p *glyphGeometry) QuadTo(cx, cy, x, y float64) {
	p.path = append(p.path, GeometrySegment{Verb: GeometryQuad, Control1: Point{X: cx, Y: -cy}, End: Point{X: x, Y: -y}})
}

// CubeTo 添加三次贝塞尔曲线
// 入参: ax 第一控制点横坐标, ay 第一控制点纵坐标, bx 第二控制点横坐标, by 第二控制点纵坐标, x 终点横坐标, y 终点纵坐标
func (p *glyphGeometry) CubeTo(ax, ay, bx, by, x, y float64) {
	p.path = append(p.path, GeometrySegment{Verb: GeometryCubic, Control1: Point{X: ax, Y: -ay}, Control2: Point{X: bx, Y: -by}, End: Point{X: x, Y: -y}})
}

// Close 闭合当前子路径
func (p *glyphGeometry) Close() { p.path = append(p.path, GeometrySegment{Verb: GeometryClose}) }

// Write 返回未改动元信息的独立字体数据副本
// 返回: []byte 字体数据
func (f sfntResourceMetrics) Write() []byte {
	data, err := f.SFNT.SerializedOTF()
	if err != nil {
		return nil
	}
	return slices.Clone(data)
}

// ShapeText 使用默认选项塑形单行文字，不改动原文定位
// 入参: value 单行原文, size 毫米字号
// 返回: []ShapedGlyph 定位字形, error 塑形错误
func (f *fontShaper) ShapeText(value string, size float64) ([]ShapedGlyph, error) {
	return f.ShapeTextWithOptions(value, size, TextShapeOptions{})
}

// ShapeTextWithOptions 使用纯Go塑形引擎保留逻辑簇和视觉位置，可显式启用双向分段
// 入参: value 单行原文, size 毫米字号, options 塑形选项
// 返回: []ShapedGlyph 定位字形, error 字符或选项错误
func (f *fontShaper) ShapeTextWithOptions(value string, size float64, options TextShapeOptions) ([]ShapedGlyph, error) {
	if !rasterPositive(size) || !utf8.ValidString(value) {
		return nil, fmt.Errorf("invalid shaping text or size")
	}
	runes := []rune(value)
	return f.shapeTextRun(runes, 0, len(runes), size, options)
}

// ShapeTextRun 利用原文上下文塑形指定区间，保留原文簇索引
// 入参: value 已校验的原文符文, start 起始符文索引, end 结束符文索引, size 毫米字号, options 已分段的塑形选项
// 返回: []ShapedGlyph 原文簇索引及区间内定位字形, error 区间、字符或选项错误
func (f *fontShaper) ShapeTextRun(value []rune, start, end int, size float64, options TextShapeOptions) ([]ShapedGlyph, error) {
	if options.Bidi {
		return nil, fmt.Errorf("bidirectional segmentation is not valid for an individual shaping run")
	}
	return f.shapeTextRun(value, start, end, size, options)
}

// shapeTextRun 共用完整行与局部区间的选项校验、字体初始化及字形塑形
// 入参: runes 原文符文, start 起始符文索引, end 结束符文索引, size 毫米字号, options 塑形选项
// 返回: []ShapedGlyph 定位字形, error 字体、区间或选项错误
func (f *fontShaper) shapeTextRun(runes []rune, start, end int, size float64, options TextShapeOptions) ([]ShapedGlyph, error) {
	if !rasterPositive(size) {
		return nil, fmt.Errorf("invalid shaping size")
	}
	if start < 0 || end < start || end > len(runes) {
		return nil, fmt.Errorf("invalid shaping text range")
	}
	for _, char := range runes[start:end] {
		if !utf8.ValidRune(char) || unicode.IsControl(char) || char == '\u2028' || char == '\u2029' {
			return nil, fmt.Errorf("shaping requires a single text line")
		}
	}
	props := harfbuzz.SegmentProperties{Direction: harfbuzz.LeftToRight}
	switch options.Direction {
	case "", "ltr":
	case "rtl":
		props.Direction = harfbuzz.RightToLeft
	default:
		return nil, fmt.Errorf("shaping direction %q: %w", options.Direction, ErrBackendUnavailable)
	}
	if options.Script != "" {
		if len(options.Script) != 4 || strings.ContainsFunc(options.Script, func(c rune) bool { return c < 'A' || c > 'Z' && c < 'a' || c > 'z' }) {
			return nil, fmt.Errorf("invalid shaping script %q", options.Script)
		}
		props.Script, _ = language.ParseScript(options.Script)
	}
	if options.Language != "" {
		tag, err := canonicalLanguageTag(options.Language)
		if err != nil {
			return nil, fmt.Errorf("shaping language: %w", err)
		}
		props.Language = language.NewLanguage(tag)
	}
	var features []harfbuzz.Feature
	if options.Features != "" {
		for _, setting := range strings.Split(options.Features, ",") {
			setting = strings.TrimSpace(setting)
			if strings.ContainsAny(setting, "[]") {
				return nil, fmt.Errorf("shaping feature ranges: %w", ErrBackendUnavailable)
			}
			tag, value, hasValue := strings.Cut(setting, "=")
			if len(tag) != 4 || strings.ContainsFunc(tag, func(c rune) bool { return c < '0' || c > '9' && c < 'A' || c > 'Z' && c < 'a' || c > 'z' }) {
				return nil, fmt.Errorf("invalid shaping feature %q", setting)
			}
			if hasValue {
				if _, err := strconv.ParseUint(value, 10, 32); err != nil {
					return nil, fmt.Errorf("shaping feature %q: %w", setting, err)
				}
			}
			feature, err := harfbuzz.ParseFeature(setting)
			if err != nil {
				return nil, fmt.Errorf("shaping feature %q: %w", setting, err)
			}
			if feature.Start != harfbuzz.FeatureGlobalStart || feature.End != harfbuzz.FeatureGlobalEnd {
				return nil, fmt.Errorf("shaping feature ranges: %w", ErrBackendUnavailable)
			}
			features = append(features, feature)
		}
	}
	if start == end {
		return nil, nil
	}
	f.shapeOnce.Do(func() {
		var data []byte
		var digest [32]byte
		if typed, ok := f.metrics.(*sfntFontMetrics); ok && typed != nil {
			data, digest = typed.cachedWrite()
		} else if typed, ok := f.metrics.(sfntFontMetrics); ok {
			data, digest = typed.cachedWrite()
		} else {
			data = f.metrics.Write()
		}
		otFont, err := globalShapeFontCache.getOrParse(data, digest)
		if err != nil {
			f.shapeErr = fmt.Errorf("shaping font: %w", err)
			return
		}
		f.shapeOTFont = otFont
		face := typefont.NewFace(otFont)
		f.shapePool.Put(&fontShapeState{face: face, font: harfbuzz.NewFont(face), buf: harfbuzz.NewBuffer()})
	})
	if f.shapeErr != nil {
		return nil, f.shapeErr
	}
	state := f.acquireShapeState()
	defer f.releaseShapeState(state)
	if options.Bidi {
		return f.shapeBidiText(state.face, runes, size, props, features)
	}
	buffer := state.buf
	buffer.Clear()
	buffer.Props = props
	buffer.AddRunes(runes, start, end-start)
	buffer.GuessSegmentProperties()
	buffer.Shape(state.font, features)
	unit := size / float64(f.metrics.UnitsPerEm())
	result := make([]ShapedGlyph, len(buffer.Info))
	var x, y float64
	previous, order := -1, -1
	for i, info := range buffer.Info {
		if info.Glyph >= typefont.GID(f.metrics.NumGlyphs()) {
			return nil, fmt.Errorf("invalid shaped glyph index %d", info.Glyph)
		}
		if info.Cluster < start || info.Cluster >= end {
			return nil, fmt.Errorf("invalid shaped cluster index %d", info.Cluster)
		}
		if info.Cluster != previous {
			previous = info.Cluster
			order++
		}
		position := buffer.Pos[i]
		result[i] = ShapedGlyph{Glyph: uint16(info.Glyph), Cluster: info.Cluster, VisualOrder: order,
			X: (x + float64(position.XOffset)) * unit, Y: -(y + float64(position.YOffset)) * unit,
			Advance: float64(position.XAdvance) * unit}
		if !finite(result[i].X) || !finite(result[i].Y) || !finite(result[i].Advance) {
			return nil, fmt.Errorf("shaped position exceeds finite range")
		}
		x += float64(position.XAdvance)
		y += float64(position.YAdvance)
	}
	slices.SortStableFunc(result, func(a, b ShapedGlyph) int { return cmp.Compare(a.Cluster, b.Cluster) })
	return result, nil
}

// acquireShapeState 从字体实例池借出独占塑形状态，池空时基于只读字库创建新视图
// 返回: *fontShapeState 独占塑形状态
func (f *fontShaper) acquireShapeState() *fontShapeState {
	if state, ok := f.shapePool.Get().(*fontShapeState); ok && state != nil {
		return state
	}
	face := typefont.NewFace(f.shapeOTFont)
	return &fontShapeState{face: face, font: harfbuzz.NewFont(face), buf: harfbuzz.NewBuffer()}
}

// releaseShapeState 清理原文上下文并归还独占塑形状态到字体实例池
// 入参: state 待归还塑形状态
func (f *fontShaper) releaseShapeState(state *fontShapeState) {
	if state == nil {
		return
	}
	if state.buf == nil || cap(state.buf.Info) > fontShapingBufferLimit || cap(state.buf.Pos) > fontShapingBufferLimit {
		state.buf = harfbuzz.NewBuffer()
	} else {
		state.buf.Clear()
		state.buf.AddRunes(nil, 0, 0)
	}
	f.shapePool.Put(state)
}

// shapeBidiText 使用现有分段和行排列引擎生成单行双向字形
// 入参: face 独占字体视图, runes 原文, size 毫米字号, props 段落属性, features 字体特性
// 返回: []ShapedGlyph 字形, error 错误信息
func (f *fontShaper) shapeBidiText(face *typefont.Face, runes []rune, size float64, props harfbuzz.SegmentProperties, features []harfbuzz.Feature) ([]ShapedGlyph, error) {
	if len(runes) == 0 {
		return nil, nil
	}
	direction := di.DirectionLTR
	if props.Direction == harfbuzz.RightToLeft {
		direction = di.DirectionRTL
	}
	input := shaping.Input{Text: runes, RunEnd: len(runes), Direction: direction, Face: face, Size: fixed.I(int(f.metrics.UnitsPerEm())), Script: props.Script, Language: props.Language}
	for _, feature := range features {
		input.FontFeatures = append(input.FontFeatures, shaping.FontFeature{Tag: feature.Tag, Value: feature.Value})
	}
	state := bidiShapeStatePool.Get().(*bidiShapeState)
	defer bidiShapeStatePool.Put(state)
	parts := state.segmenter.Split(input, shapingFace{face})
	runs := make([]shaping.Output, 0, len(parts))
	var advance int64
	for _, part := range parts {
		if props.Script != 0 {
			part.Script = props.Script
		}
		if props.Language != "" {
			part.Language = props.Language
		}
		run := state.shaper.Shape(part)
		for _, glyph := range run.Glyphs {
			advance += int64(glyph.Advance)
		}
		if advance < 0 || advance >= math.MaxInt32 {
			return nil, fmt.Errorf("shaped line exceeds coordinate range")
		}
		runs = append(runs, run)
	}
	lines, truncated := state.wrapper.WrapParagraphF(shaping.WrapConfig{Direction: direction, DisableTrailingWhitespaceTrim: true}, fixed.Int26_6(math.MaxInt32), runes, shaping.NewSliceIterator(runs))
	if truncated != 0 || len(lines) != 1 {
		return nil, fmt.Errorf("shaping requires a single text line")
	}
	slices.SortFunc(lines[0], func(a, b shaping.Output) int { return cmp.Compare(a.VisualIndex, b.VisualIndex) })
	unit := size / float64(f.metrics.UnitsPerEm()) / 64
	result := make([]ShapedGlyph, 0, len(runes))
	var x float64
	visual := make(map[int]int, len(runes))
	for _, run := range lines[0] {
		for _, glyph := range run.Glyphs {
			if glyph.GlyphID >= typefont.GID(f.metrics.NumGlyphs()) {
				return nil, fmt.Errorf("invalid shaped glyph index %d", glyph.GlyphID)
			}
			cluster := glyph.TextIndex()
			if cluster < 0 || cluster >= len(runes) {
				return nil, fmt.Errorf("invalid shaped cluster index %d", cluster)
			}
			order, exists := visual[cluster]
			if !exists {
				order = len(visual)
				visual[cluster] = order
			}
			shaped := ShapedGlyph{Glyph: uint16(glyph.GlyphID), Cluster: cluster, VisualOrder: order, X: (x + float64(glyph.XOffset)) * unit, Y: -float64(glyph.YOffset) * unit, Advance: float64(glyph.Advance) * unit}
			if !finite(shaped.X) || !finite(shaped.Y) || !finite(shaped.Advance) {
				return nil, fmt.Errorf("shaped position exceeds finite range")
			}
			result = append(result, shaped)
			x += float64(glyph.Advance)
		}
	}
	slices.SortStableFunc(result, func(a, b ShapedGlyph) int { return cmp.Compare(a.Cluster, b.Cluster) })
	return result, nil
}

// ResolveFace 返回指定字体
// 入参: char 字符
// 返回: *typefont.Face 字体
func (f shapingFace) ResolveFace(char rune) *typefont.Face { return f.face }
