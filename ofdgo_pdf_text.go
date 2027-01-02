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
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"github.com/go-text/typesetting/font/opentype/tables"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	"github.com/xiaoqidun/pdfgo"
)

// 文本解析行分桶粒度、OCR语义标签及字宽分组容差常量
const (
	pdfMicroOffsetRowBucketMM        = 1.0
	pdfOCRTextObjectName             = "PDF.OCR"
	pdfSimpleFontScaleThreshold      = 0.08
	pdfSimpleFontScaleGroupTolerance = 0.05
)

// pdfGSUBVertCache 按字体字节摘要有界缓存只读的OpenType竖排替换映射表
var pdfGSUBVertCache = pdfBoundedTableCache[map[uint16]uint16]{limit: 512}

// pdfExternalCIDCmapCache 按字体字节摘要有界缓存只读的GID到Unicode反向映射表
var pdfExternalCIDCmapCache = pdfBoundedTableCache[map[uint16]rune]{limit: 512}

// pdfCIDCMapSuffixes 列出PDF非内嵌Type0字体名称尾部常见的标准CID映射后缀
var pdfCIDCMapSuffixes = []string{
	"-UniGB-UTF16-H", "-UniGB-UTF16-V", "-UniGB-UCS2-H", "-UniGB-UCS2-V",
	"-UniCNS-UTF16-H", "-UniCNS-UTF16-V", "-UniCNS-UCS2-H", "-UniCNS-UCS2-V",
	"-UniJIS-UTF16-H", "-UniJIS-UTF16-V", "-UniJIS-UCS2-H", "-UniJIS-UCS2-V",
	"-UniKS-UTF16-H", "-UniKS-UTF16-V", "-UniKS-UCS2-H", "-UniKS-UCS2-V",
	"-Identity-H", "-Identity-V",
	"-GBpc-EUC-H", "-GBpc-EUC-V", "-GBK-EUC-H", "-GBK-EUC-V", "-GB-EUC-H", "-GB-EUC-V", "-GBK2K-H", "-GBK2K-V",
	"-ETen-B5-H", "-ETen-B5-V", "-B5pc-H", "-B5pc-V",
	"-90ms-RKSJ-H", "-90ms-RKSJ-V", "-KSCms-UHC-H", "-KSCms-UHC-V",
}

// pdfRecentTextRecord 记录同页近期输出文本的位置、字号、裁剪、结构来源、颜色与首次绘制对象引用以识别极微偏移叠加绘制
type pdfRecentTextRecord struct {
	text       string
	effSize    float64
	m0         float64
	m1         float64
	m2         float64
	m3         float64
	first      pdfgo.Point
	last       pdfgo.Point
	clips      *pdfgo.ClipNode
	origin     pdfObjectOrigin
	matched    int
	offset     float64
	fill       bool
	stroke     bool
	solidFill  bool
	fillRGB    [3]float64
	fillAlpha  float64
	fontBold   bool
	box        Box
	obj        *TextObject
	objIndex   int
	mark       pdfgo.TextMark
	widthScale float64
	fauxBold   bool
}

// pdfPendingText 保存尚未格式化OFD字符串的候选同行文本结构化状态，用于页尾零反序列化单遍合并
type pdfPendingText struct {
	objIdx int
	obj    *TextObject
	box    Box
	m      pdfgo.Matrix
	items  []pdfTextGlyphItem
	clips  *pdfgo.ClipNode
}

// pdfBoundedTableCache 按字体摘要有界缓存只读OpenType映射表，避免长期运行进程内存无界增长
type pdfBoundedTableCache[V any] struct {
	mu    sync.RWMutex
	limit int
	items map[[32]byte]V
}

// pdfImportedFont 保存单次导入共用的字体资源、度量、源字形映射及跨工作协程共享的边界与Hinting诊断缓存
type pdfImportedFont struct {
	resource        *FontResource
	checksum        [32]byte
	metrics         FontMetrics
	type1Glyphs     map[string]uint16
	repairLimit     uint16
	revOnce         sync.Once
	revCmap         map[uint16]rune
	outlinesMu      sync.Mutex
	glyphOutlines   map[pdfGlyphOutlineKey]GeometryPath
	boundsMu        sync.RWMutex
	glyphUnitBounds map[uint16]pdfCachedGlyphBounds
	warnMu          sync.RWMutex
	glyphWarnings   map[uint16]error
}

// pdfGlyphOutlineKey 区分字形编号及精确毫米字号
type pdfGlyphOutlineKey struct {
	gid  uint16
	size uint64
}

// pdfGlyphBoundsKey 按只读SFNT实例或外部度量提供者与字形编号索引单位字号包围盒缓存
type pdfGlyphBoundsKey struct {
	sfnt     *basefont.SFNT
	provider FontGlyphBounds
	gid      uint16
}

// pdfCachedGlyphBounds 保存单位字号下已计算的字形设计包围盒及错误状态
type pdfCachedGlyphBounds struct {
	unitBox Box
	upem    float64
	err     error
}

// pdfGlyphWarnKey 按只读SFNT实例或外部诊断接口与字形编号索引无锁提示告警缓存
type pdfGlyphWarnKey struct {
	sfnt *basefont.SFNT
	diag FontGlyphDiagnostics
	gid  uint16
}

// pdfFontDescriptorMeta 保存可按FontDescriptor间接引用跨页跨Goroutine复用的描述符样式元数据
type pdfFontDescriptorMeta struct {
	fontName  string
	family    string
	weight    uint16
	bold      bool
	italic    bool
	embBold   bool
	embItalic bool
}

// pdfSharedFontRefKey 按主文档不可变PDF间接引用组合键实现跨工作Goroutine的O(1)字体去重
type pdfSharedFontRefKey struct {
	descRef      pdfgo.Reference
	progRef      pdfgo.Reference
	toUnicodeRef pdfgo.Reference
	encodingRef  pdfgo.Reference
	encodingName pdfgo.Name
	cidToGIDRef  pdfgo.Reference
	cidToGIDName pdfgo.Name
	name         string
	subtype      pdfgo.Name
	programType  pdfgo.Name
	progLen      int
	strict       bool
}

// pdfWorkerRefFont 保存工作Goroutine私有按间接引用缓存的导入字体及恢复提示状态
type pdfWorkerRefFont struct {
	font             *pdfImportedFont
	programRecovered bool
	repairLocations  bool
}

// pdfSharedSourceKey 区分跨工作Goroutine按只读PDF源字体指针索引的解析条目
type pdfSharedSourceKey struct {
	source *pdfgo.Font
	strict bool
}

// pdfSharedFontKey 区分跨工作Goroutine共享的源字体字节、类型、编码映射、名称、描述符样式与严格模式
type pdfSharedFontKey struct {
	sum         [16]byte
	size        int
	name        string
	subtype     pdfgo.Name
	programType pdfgo.Name
	glyphMapSum [16]byte
	hasGlyphMap bool
	descWeight  uint16
	descBold    bool
	descItalic  bool
	strict      bool
}

// pdfSharedFontEntry 保存单次导入并发共享的字体解析结果
type pdfSharedFontEntry struct {
	done             chan struct{}
	font             *pdfImportedFont
	programRecovered bool
	repairLocations  bool
	err              error
}

// pdfExternalFontKey 区分规范化的非内嵌外部字体特征及精确匹配模式
type pdfExternalFontKey struct {
	fontName   string
	familyName string
	charset    string
	bold       bool
	italic     bool
	exact      bool
}

// pdfSharedExternalFontEntry 保存导入级并发共享的外部字体度量、映射表与只读字形轮廓缓存
type pdfSharedExternalFontEntry struct {
	done          chan struct{}
	metrics       FontMetrics
	data          []byte
	digest        [32]byte
	vertOnce      sync.Once
	vert          map[uint16]uint16
	gidToRune     map[uint16]rune
	missing       bool
	outlinesMu    sync.Mutex
	glyphOutlines map[pdfGlyphOutlineKey]GeometryPath
}

// pdfSharedFontCache 跨并行工作Goroutine共享内嵌字体、描述符元数据与外部字体解析结果
type pdfSharedFontCache struct {
	mu        sync.Mutex
	byRef     map[pdfSharedFontRefKey]*pdfSharedFontEntry
	bySource  map[pdfSharedSourceKey]*pdfSharedFontEntry
	entries   map[pdfSharedFontKey]*pdfSharedFontEntry
	descMu    sync.RWMutex
	descByRef map[pdfgo.Reference]pdfFontDescriptorMeta
	extMu     sync.Mutex
	external  map[pdfExternalFontKey]*pdfSharedExternalFontEntry
}

// pdfFontProgramKey 区分字体封装内容、描述符样式及交给资源后端的来源名称
type pdfFontProgramKey struct {
	checksum   [16]byte
	name       string
	descBold   bool
	descItalic bool
}

// pdfTextReplacement 记录一个完整替换区段的文字数量与转换状态
type pdfTextReplacement struct {
	text     *pdfgo.ReplacementText
	count    int
	matched  int
	offset   int64
	blocked  bool
	applied  bool
	identity bool
}

// pdfTextReplacements 按绘制顺序收集替换区段，避免拆分或重复写入原文
type pdfTextReplacements struct {
	importer *pdfImporter
	spans    map[*pdfgo.ReplacementText]*pdfTextReplacement
	order    []*pdfTextReplacement
	widget   bool
}

// pdfFallbackVertHolder 在Editor字体度量表中附带缓存竖排替换表，不改变主度量契约
type pdfFallbackVertHolder struct {
	FontMetrics
	vert map[uint16]uint16
}

// pdfExactCIDFontHolder 在Editor字体度量表中缓存精确匹配外部CID字体的度量及反向字形映射
type pdfExactCIDFontHolder struct {
	FontMetrics
	gidToRune map[uint16]rune
	missing   bool
}

// pdfTextGlyphItem 保存单字形或连字多字形簇的基线坐标、转义原文及字形索引，用于同行合并
type pdfTextGlyphItem struct {
	x            float64
	y            float64
	text         string
	runes        int
	hasTransform bool
	gid          uint16
	gids         []uint16
	xs           []float64
	ys           []float64
}

// pdfEmptyLigatureGlyph 保存待并入相邻含文本字形的显式空串字形坐标与编号
type pdfEmptyLigatureGlyph struct {
	x   float64
	y   float64
	gid uint16
}

// pdfClipTextEntry 保存文字裁剪转换得到的文本对象及竖排替形或旋转后的轮廓路径
type pdfClipTextEntry struct {
	texts []TextObject
	paths []PathObject
}

// newPDFSharedFontCache 创建跨工作Goroutine字体解析缓存
// 返回: *pdfSharedFontCache 并发安全的字体缓存
func newPDFSharedFontCache() *pdfSharedFontCache {
	return &pdfSharedFontCache{
		byRef:     make(map[pdfSharedFontRefKey]*pdfSharedFontEntry),
		bySource:  make(map[pdfSharedSourceKey]*pdfSharedFontEntry),
		entries:   make(map[pdfSharedFontKey]*pdfSharedFontEntry),
		descByRef: make(map[pdfgo.Reference]pdfFontDescriptorMeta),
		external:  make(map[pdfExternalFontKey]*pdfSharedExternalFontEntry),
	}
}

// canShareImportedFont 判断当前后端组合是否支持跨工作Goroutine共享只读字体实例
// 入参: backends 渲染与字体后端集合
// 返回: bool 是否允许跨Goroutine共享
func canShareImportedFont(backends RenderBackends) bool {
	switch backends.FontResources.(type) {
	case SFNTBackend, *SFNTBackend:
	default:
		return false
	}
	switch backends.Fonts.(type) {
	case DefaultBackend, *DefaultBackend, SFNTBackend, *SFNTBackend:
		return true
	default:
		return false
	}
}

// pdfGlyphExplicitEmpty 判断字形是否在ToUnicode映射中显式映射为空串，与缺失映射区分开
// 入参: font 源PDF字体, glyph 待检查字形
// 返回: bool 是否为显式空串映射
func pdfGlyphExplicitEmpty(font *pdfgo.Font, glyph pdfgo.Glyph) bool {
	if glyph.Name == ".notdef" || font == nil || len(font.Unicode) == 0 {
		return false
	}
	code := glyph.Code
	var buf [4]byte
	if font.Subtype == "Type0" || code > 0xff {
		if code <= 0xffff {
			buf[0], buf[1] = byte(code>>8), byte(code)
			if text, ok := font.Unicode[string(buf[:2])]; ok {
				return text == ""
			}
		} else {
			if code <= 0xffffff {
				buf[0], buf[1], buf[2] = byte(code>>16), byte(code>>8), byte(code)
				if text, ok := font.Unicode[string(buf[:3])]; ok {
					return text == ""
				}
			}
			buf[0], buf[1], buf[2], buf[3] = byte(code>>24), byte(code>>16), byte(code>>8), byte(code)
			if text, ok := font.Unicode[string(buf[:4])]; ok {
				return text == ""
			}
		}
	}
	if code <= 0xff {
		buf[0] = byte(code)
		if text, ok := font.Unicode[string(buf[:1])]; ok {
			return text == ""
		}
	}
	return false
}

// pdfStripIntraMarkMicroOffset 剥离单个TextMark内部由TJ负步进产生的极微偏移同字重绘并返回保留与重绘分片
// 入参: mark 源文本图元, m 毫米变换矩阵, pageMatrix 页面变换矩阵
// 返回: pdfgo.TextMark 去重后文本图元, pdfgo.TextMark 被剥离的重绘字形图元, bool 是否检出重绘, bool 是否构成微偏移加粗
func pdfStripIntraMarkMicroOffset(mark pdfgo.TextMark, m, pageMatrix pdfgo.Matrix) (pdfgo.TextMark, pdfgo.TextMark, bool, bool) {
	n := len(mark.Glyphs)
	if n < 2 || n != len(mark.Positions) {
		return mark, pdfgo.TextMark{}, false, false
	}
	if mark.Font != nil && len(mark.Font.Unicode) > 0 {
		for _, g := range mark.Glyphs {
			if pdfGlyphExplicitEmpty(mark.Font, g) {
				return mark, pdfgo.TextMark{}, false, false
			}
		}
	}
	const unit = 25.4 / 72
	effSize := math.Abs(mark.Size*unit) * math.Hypot(m[2], m[3])
	if effSize <= 0 || !finite(effSize) {
		return mark, pdfgo.TextMark{}, false, false
	}
	maxOffset := 0.08 * effSize
	tm := pageMatrix.Mul(mark.Matrix)
	var ptsArr [32]pdfgo.Point
	var pts []pdfgo.Point
	if n <= len(ptsArr) {
		pts = ptsArr[:n]
	} else {
		pts = make([]pdfgo.Point, n)
	}
	needCheck := false
	hasDir := false
	var ux, uy float64
	for i := range n {
		pts[i] = tm.Apply(mark.Positions[i])
		if i > 0 && !needCheck {
			dx := pts[i].X - pts[i-1].X
			dy := pts[i].Y - pts[i-1].Y
			if !hasDir {
				d := math.Hypot(dx, dy)
				if d < maxOffset {
					needCheck = true
				} else if d > 0 && finite(d) {
					ux, uy = dx/d, dy/d
					hasDir = true
				}
			} else if dx*ux+dy*uy < maxOffset {
				needCheck = true
			}
		}
	}
	if !needCheck {
		return mark, pdfgo.TextMark{}, false, false
	}
	sameGlyph := func(a, b pdfgo.Glyph) bool {
		if a.Text != "" || b.Text != "" {
			return a.Text == b.Text && a.Name == b.Name
		}
		return a.HasID && b.HasID && a.ID == b.ID && a.Name == b.Name
	}
	var keptIdx []int
	var dupIdx []int
	fauxBold := false
	for i := range n {
		gi := mark.Glyphs[i]
		isDup := false
		for k := len(keptIdx) - 1; k >= 0; k-- {
			j := keptIdx[k]
			if !sameGlyph(gi, mark.Glyphs[j]) {
				continue
			}
			d := math.Hypot(pts[i].X-pts[j].X, pts[i].Y-pts[j].Y)
			if d < maxOffset {
				isDup = true
				if d > 1e-4*effSize {
					fauxBold = true
				}
				break
			}
		}
		if isDup {
			dupIdx = append(dupIdx, i)
		} else {
			keptIdx = append(keptIdx, i)
		}
	}
	if len(dupIdx) == 0 || len(keptIdx) == 0 {
		return mark, pdfgo.TextMark{}, false, false
	}
	kept := mark
	kept.Glyphs = make([]pdfgo.Glyph, len(keptIdx))
	kept.Positions = make([]pdfgo.Point, len(keptIdx))
	for out, idx := range keptIdx {
		kept.Glyphs[out] = mark.Glyphs[idx]
		kept.Positions[out] = mark.Positions[idx]
	}
	dup := mark
	dup.Glyphs = make([]pdfgo.Glyph, len(dupIdx))
	dup.Positions = make([]pdfgo.Point, len(dupIdx))
	for out, idx := range dupIdx {
		dup.Glyphs[out] = mark.Glyphs[idx]
		dup.Positions[out] = mark.Positions[idx]
	}
	return kept, dup, true, fauxBold
}

// pdfItemsCanDeferMerge 判断结构化字形项与变换矩阵是否满足页尾零反序列化单行合并前提
// 入参: items 结构化字形项, m 毫米变换矩阵, obj 候选文字对象
// 返回: bool 是否可延迟格式化参与页尾结构化合并
func pdfItemsCanDeferMerge(items []pdfTextGlyphItem, m pdfgo.Matrix, obj *TextObject) bool {
	if len(items) == 0 || obj == nil || obj.Font == "" || obj.Size <= 0 || obj.ReadDirection != 0 || obj.CharDirection != 0 || len(obj.Actions) != 0 {
		return false
	}
	if obj.Alpha != nil && *obj.Alpha != 255 {
		return false
	}
	if math.Abs(m[1]) > 1e-9 || math.Abs(m[2]) > 1e-9 || m[0] <= 0 || m[3] <= 0 || !finite(m[0]) || !finite(m[3]) || !finite(m[4]) || !finite(m[5]) {
		return false
	}
	y0 := items[0].y
	for i := range items {
		if !pdfItemFlat(items[i]) || math.Abs(items[i].y-y0) > 1e-5 {
			return false
		}
	}
	last := items[len(items)-1]
	return last.text != "" && !strings.HasSuffix(last.text, "\\")
}

// pdfPendingLastX 返回单行平直字形项切片最后一个字形的局部X坐标
// 入参: items 字形项切片
// 返回: float64 末字形局部X坐标
func pdfPendingLastX(items []pdfTextGlyphItem) float64 {
	last := items[len(items)-1]
	if len(last.xs) > 0 {
		return last.xs[len(last.xs)-1]
	}
	return last.x
}

// pdfPendingFirstX 返回单行平直字形项切片首个字形的局部X坐标
// 入参: items 字形项切片
// 返回: float64 首字形局部X坐标
func pdfPendingFirstX(items []pdfTextGlyphItem) float64 {
	first := items[0]
	if len(first.xs) > 0 {
		return first.xs[0]
	}
	return first.x
}

// pdfPendingCanMergePair 按原生浮点坐标判断两个紧邻待格式化文本对象能否无损合并
// 入参: base 首段状态, curBox 当前合并包围盒, curLastX 当前末字局部X, curLastText 当前末段文本, next 待并入段
// 返回: float64 目标段平移到首段局部坐标的X偏移, bool 是否可无损合并
func pdfPendingCanMergePair(base *pdfPendingText, curBox Box, curLastX float64, curLastText string, next *pdfPendingText) (float64, bool) {
	if !pdfTextStylesMatch(base.obj, next.obj) || !sameClipChain(base.clips, next.clips) {
		return 0, false
	}
	if math.Abs(next.m[0]-base.m[0]) > 1e-6 || math.Abs(next.m[3]-base.m[3]) > 1e-6 {
		return 0, false
	}
	pageLastYA := base.m[5] + base.m[3]*base.items[0].y
	pageFirstYB := next.m[5] + next.m[3]*next.items[0].y
	if math.Abs(pageFirstYB-pageLastYA) > 1e-4 {
		return 0, false
	}
	pageLastXA := base.m[4] + base.m[0]*curLastX
	firstXB := pdfPendingFirstX(next.items)
	pageFirstXB := next.m[4] + next.m[0]*firstXB
	hscale := base.obj.HScale
	if hscale <= 0 {
		hscale = 1
	}
	effSizeMM := base.obj.Size * base.m[0] * hscale
	stepMM := pageFirstXB - pageLastXA
	gapMM := next.box.X - (curBox.X + curBox.W)
	minStep := -0.05 * effSizeMM
	minBoxX := curBox.X - 0.05*effSizeMM
	if pdfIsKerningPair(curLastText, next.items[0].text) {
		minStep = -0.25 * effSizeMM
		minBoxX = curBox.X - 0.15*effSizeMM
	}
	if stepMM < minStep || pageFirstXB < minBoxX || stepMM > 4.0*effSizeMM || gapMM > 2.5*effSizeMM {
		return 0, false
	}
	shiftX := (next.m[4] - base.m[4]) / base.m[0]
	if !finite(shiftX) {
		return 0, false
	}
	return shiftX, true
}

// pdfParseGSUBVertical 解析OpenType字体GSUB表的vert与vrt2单字形竖排替换映射
// 入参: data 字体原始字节
// 返回: map[uint16]uint16 横排字形到竖排字形的映射表
func pdfParseGSUBVertical(data []byte) map[uint16]uint16 {
	tbls, err := basefont.FileTables(data, 0)
	if err != nil || len(tbls["GSUB"]) == 0 {
		return nil
	}
	layout, _, err := tables.ParseLayout(tbls["GSUB"])
	if err != nil {
		return nil
	}
	var vertLookups, vrt2Lookups []uint16
	for i, rec := range layout.FeatureList.Records {
		if i >= len(layout.FeatureList.Features) {
			break
		}
		tag := rec.Tag.String()
		if tag == "vert" {
			vertLookups = append(vertLookups, layout.FeatureList.Features[i].LookupListIndices...)
		} else if tag == "vrt2" {
			vrt2Lookups = append(vrt2Lookups, layout.FeatureList.Features[i].LookupListIndices...)
		}
	}
	if len(vertLookups) == 0 && len(vrt2Lookups) == 0 {
		return nil
	}
	result := make(map[uint16]uint16)
	applyLookup := func(li uint16, overwrite bool) {
		if int(li) >= len(layout.LookupList.Lookups) {
			return
		}
		subtables, err := layout.LookupList.Lookups[li].AsGSUBLookups()
		if err != nil {
			return
		}
		for _, st := range subtables {
			if ext, ok := st.(tables.ExtensionSubs); ok {
				if ext.ExtensionOffset < 8 || uint64(ext.ExtensionOffset) > uint64(len(ext.RawData)) {
					continue
				}
				st, err = ext.Resolve()
				if err != nil {
					continue
				}
			}
			single, ok := st.(tables.SingleSubs)
			if !ok {
				continue
			}
			add := func(src, dst uint16) {
				if src == 0 || dst == 0 {
					return
				}
				if overwrite || result[src] == 0 {
					result[src] = dst
				}
			}
			switch d := single.Data.(type) {
			case tables.SingleSubstData1:
				switch cov := d.Coverage.(type) {
				case tables.Coverage1:
					for _, gid := range cov.Glyphs {
						add(uint16(gid), uint16(int32(gid)+int32(d.DeltaGlyphID)))
					}
				case tables.Coverage2:
					for _, rg := range cov.Ranges {
						for gid := rg.StartGlyphID; gid <= rg.EndGlyphID; gid++ {
							add(uint16(gid), uint16(int32(gid)+int32(d.DeltaGlyphID)))
							if gid == math.MaxUint16 {
								break
							}
						}
					}
				}
			case tables.SingleSubstData2:
				switch cov := d.Coverage.(type) {
				case tables.Coverage1:
					for idx, gid := range cov.Glyphs {
						if idx < len(d.SubstituteGlyphIDs) {
							add(uint16(gid), uint16(d.SubstituteGlyphIDs[idx]))
						}
					}
				case tables.Coverage2:
					for _, rg := range cov.Ranges {
						for gid := rg.StartGlyphID; gid <= rg.EndGlyphID; gid++ {
							idx := int(rg.StartCoverageIndex) + int(gid-rg.StartGlyphID)
							if idx < len(d.SubstituteGlyphIDs) {
								add(uint16(gid), uint16(d.SubstituteGlyphIDs[idx]))
							}
							if gid == math.MaxUint16 {
								break
							}
						}
					}
				}
			}
		}
	}
	for _, li := range vertLookups {
		applyLookup(li, true)
	}
	for _, li := range vrt2Lookups {
		applyLookup(li, false)
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// pdfVerticalFallbackRune 在回退字体中解析竖排字符字形，兼容波浪号与破折号缺字回退
// 入参: metrics 回退字体度量, r 原Unicode字符
// 返回: uint16 字形编号, bool 是否发生了等价字符替换
func pdfVerticalFallbackRune(metrics FontMetrics, r rune) (uint16, bool) {
	if gid := metrics.GlyphIndex(r); gid != 0 {
		return gid, false
	}
	switch r {
	case '\u301c':
		if gid := metrics.GlyphIndex('\uff5e'); gid != 0 {
			return gid, true
		}
	case '\u2015':
		if gid := metrics.GlyphIndex('\u2014'); gid != 0 {
			return gid, true
		}
	}
	return 0, false
}

// pdfVerticalRotateRune 判断竖排排版中缺少vert字形时需顺时针旋转90度的标点与符号
// 入参: r Unicode字符
// 返回: bool 是否需要顺时针旋转90度
func pdfVerticalRotateRune(r rune) bool {
	switch r {
	case '\u301c', '\uff5e', '\u30fc', '\u2015', '\u2014', '\u2013', '\u2026', '\u2025',
		'\uff08', '\uff09', '\u3014', '\u3015', '\uff3b', '\uff3d', '\uff5b', '\uff5d',
		'\u3008', '\u3009', '\u300a', '\u300b', '\u300c', '\u300d', '\u300e', '\u300f',
		'\u3010', '\u3011', '\u3016', '\u3017', '\u3018', '\u3019', '\u301a', '\u301b',
		'\uff1d', '\uff0d', '\uff1a', '\uff1b', '(', ')', '[', ']', '{', '}':
		return true
	}
	return false
}

// pdfRotateVerticalGlyph 将横排字形轮廓围绕字形框中心顺时针旋转90度
// 入参: path 横排字形轮廓, metrics 字体度量, gid 字形编号, size 毫米字号
// 返回: GeometryPath 旋转后轮廓, error 变换错误
func pdfRotateVerticalGlyph(path GeometryPath, metrics FontMetrics, gid uint16, size float64) (GeometryPath, error) {
	if len(path) == 0 {
		return path, nil
	}
	cx, cy := 0.5*size, -0.38*size
	if upem := float64(metrics.UnitsPerEm()); upem > 0 {
		if adv := float64(metrics.GlyphAdvance(gid)) * size / upem; adv > 0 {
			cx = adv / 2
		}
		if asc, desc, _ := metrics.VerticalMetrics(); asc != 0 || desc != 0 {
			cy = -(float64(asc) - float64(desc)) / 2 * size / upem
		}
	}
	return path.Transform(Matrix{a: 0, b: 1, c: -1, d: 0, e: cx + cy, f: cy - cx})
}

// pdfItemFlat 判断字形项的所有字形是否位于同一水平基线
// 入参: item 字形项
// 返回: bool 是否同基线
func pdfItemFlat(item pdfTextGlyphItem) bool {
	if len(item.gids) <= 1 {
		return item.hasTransform || item.runes == 1
	}
	for i := 1; i < len(item.ys); i++ {
		if math.Abs(item.ys[i]-item.ys[0]) > 1e-9 {
			return false
		}
	}
	return true
}

// pdfFormatGlyphIDs 将字形编号列表格式化为空格分隔的CGTransform序列
// 入参: gids 字形编号切片
// 返回: string 空格分隔字符串
func pdfFormatGlyphIDs(gids []uint16) string {
	var buf strings.Builder
	for i, gid := range gids {
		if i > 0 {
			buf.WriteByte(' ')
		}
		buf.WriteString(strconv.Itoa(int(gid)))
	}
	return buf.String()
}

// pdfApplyReplacement 将整段原文映射到全部字形，字形位移遵循GB/T 33190的文字定位规则
// 入参: object 文字对象, text 整段原文, positions 原始字形位置
func pdfApplyReplacement(object *TextObject, text string, positions []pdfgo.Point) {
	const unit = 25.4 / 72
	glyphs := make([]string, len(object.CGTransform))
	for i, transform := range object.CGTransform {
		glyphs[i] = transform.Glyphs
	}
	dx, dy := make([]float64, len(positions)-1), make([]float64, len(positions)-1)
	for i := 1; i < len(positions); i++ {
		dx[i-1] = (positions[i].X - positions[i-1].X) * unit
		dy[i-1] = -(positions[i].Y - positions[i-1].Y) * unit
	}
	object.TextCode = []TextCode{{X: pdfNumbers(positions[0].X * unit), Y: pdfNumbers(-positions[0].Y * unit), DeltaX: pdfNumbers(dx...), DeltaY: pdfNumbers(dy...), Value: pdfEscapeOFDText(text)}}
	object.CGTransform = []CGTransform{{CodeCount: utf8.RuneCountInString(text), GlyphCount: len(glyphs), Glyphs: strings.Join(glyphs, " ")}}
}

// pdfEscapeOFDText 快速检测并转义OFD文本控制字符，无需转义时零分配原样返回
// 入参: value 原始文本
// 返回: string OFD转义后文本
func pdfEscapeOFDText(value string) string {
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b < ' ' || b == '\\' {
			return escapeOFDText(value)
		}
		if b >= 0x80 {
			for _, ch := range value[i:] {
				if ch < ' ' || ch == '\\' || ch == '\ufffe' || ch == '\uffff' {
					return escapeOFDText(value)
				}
			}
			return value
		}
	}
	return value
}

// pdfCompactTextRuns 将同基线连续字形合并为单条TextCode与DeltaX，并输出多字形连字CGTransform
// 入参: object 目标文字对象, items 字形项序列
func pdfCompactTextRuns(object *TextObject, items []pdfTextGlyphItem) {
	if len(items) == 0 {
		return
	}
	object.TextCode = make([]TextCode, 0, 1)
	var textArr [128]byte
	var glyphArr [128]byte
	var deltasArr [32]float64
	textBuf := textArr[:0]
	glyphBuf := glyphArr[:0]
	deltas := deltasArr[:0]
	pos := 0
	for start := 0; start < len(items); {
		first := items[start]
		if len(first.gids) > 1 && !pdfItemFlat(first) {
			dx := make([]float64, len(first.xs)-1)
			dy := make([]float64, len(first.ys)-1)
			for k := 1; k < len(first.xs); k++ {
				dx[k-1] = first.xs[k] - first.xs[k-1]
				dy[k-1] = first.ys[k] - first.ys[k-1]
			}
			object.CGTransform = append(object.CGTransform, CGTransform{CodePosition: pos, CodeCount: first.runes, GlyphCount: len(first.gids), Glyphs: pdfFormatGlyphIDs(first.gids)})
			object.TextCode = append(object.TextCode, TextCode{X: pdfNumbers(first.xs[0]), Y: pdfNumbers(first.ys[0]), DeltaX: pdfNumbers(dx...), DeltaY: pdfNumbers(dy...), Value: first.text})
			pos += first.runes
			start++
			continue
		}
		end := start + 1
		if pdfItemFlat(first) {
			for end < len(items) && math.Abs(items[end].y-first.y) <= 1e-5 && pdfItemFlat(items[end]) {
				end++
			}
		}
		textBuf = textBuf[:0]
		deltas = deltas[:0]
		curX := first.x
		runStart, runCount := -1, 0
		glyphBuf = glyphBuf[:0]
		flushTransform := func() {
			if runCount == 0 {
				return
			}
			object.CGTransform = append(object.CGTransform, CGTransform{CodePosition: runStart, CodeCount: runCount, GlyphCount: runCount, Glyphs: string(glyphBuf)})
			runStart, runCount = -1, 0
			glyphBuf = glyphBuf[:0]
		}
		for i := start; i < end; i++ {
			item := items[i]
			textBuf = append(textBuf, item.text...)
			if len(item.gids) > 1 {
				for k, gx := range item.xs {
					if i > start || k > 0 {
						dx := gx - curX
						deltas = append(deltas, dx)
						curX += dx
					}
				}
				flushTransform()
				object.CGTransform = append(object.CGTransform, CGTransform{CodePosition: pos, CodeCount: item.runes, GlyphCount: len(item.gids), Glyphs: pdfFormatGlyphIDs(item.gids)})
			} else {
				if i > start {
					dx := item.x - curX
					deltas = append(deltas, dx)
					curX += dx
				}
				if !item.hasTransform {
					flushTransform()
				} else if item.runes == 1 {
					if runCount == 0 {
						runStart = pos
					} else {
						glyphBuf = append(glyphBuf, ' ')
					}
					glyphBuf = strconv.AppendInt(glyphBuf, int64(item.gid), 10)
					runCount++
				} else {
					flushTransform()
					object.CGTransform = append(object.CGTransform, CGTransform{CodePosition: pos, CodeCount: item.runes, GlyphCount: 1, Glyphs: strconv.Itoa(int(item.gid))})
				}
			}
			pos += item.runes
		}
		flushTransform()
		val := first.text
		if end-start > 1 {
			val = string(textBuf)
		}
		code := TextCode{X: pdfNumbers(first.x), Y: pdfNumbers(first.y), Value: val}
		if len(deltas) > 0 {
			code.DeltaX = pdfNumbers(deltas...)
		}
		object.TextCode = append(object.TextCode, code)
		start = end
	}
}

// pdfSolidPaint 判断画刷是否为无渐变与图案的纯色画刷
// 入参: paint PDF画刷
// 返回: bool 是否为纯色画刷
func pdfSolidPaint(paint pdfgo.Paint) bool {
	return paint.Tiling == nil && paint.Axial == nil && paint.Radial == nil && paint.Mesh == nil && paint.Function == nil && paint.Shading == nil
}

// pdfSameSolidPaintColor 判断两个纯色PDF画刷的可见RGB颜色与不透明度是否在容差内一致
// 入参: a 首画刷, b 次画刷
// 返回: bool 是否同色可见纯色
func pdfSameSolidPaintColor(a, b pdfgo.Paint) bool {
	if a.None || b.None || a.Alpha <= 0 || b.Alpha <= 0 || !pdfSolidPaint(a) || !pdfSolidPaint(b) {
		return false
	}
	if math.Abs(a.Alpha-b.Alpha) > 1e-3 {
		return false
	}
	return math.Abs(a.RGB[0]-b.RGB[0]) <= 1e-3 && math.Abs(a.RGB[1]-b.RGB[1]) <= 1e-3 && math.Abs(a.RGB[2]-b.RGB[2]) <= 1e-3
}

// pdfStrokeSimulatedBold 判断Fill+Stroke文字图元是否为同色细描边模拟加粗
// 入参: mark PDF文字图元, pageMatrix 页面变换矩阵, textMatrix OFD毫米文字矩阵
// 返回: bool 是否属于描边模拟加粗
func pdfStrokeSimulatedBold(mark pdfgo.TextMark, pageMatrix, textMatrix pdfgo.Matrix) bool {
	if mark.Mode%4 != 2 || len(mark.Style.Dash) != 0 || !pdfSameSolidPaintColor(mark.Style.Fill, mark.Style.Stroke) {
		return false
	}
	const unit = 25.4 / 72
	effSize := math.Abs(mark.Size*unit) * math.Hypot(textMatrix[2], textMatrix[3])
	if effSize <= 0 || !finite(effSize) {
		return false
	}
	strokeMatrix := mark.StrokeMatrix
	if strokeMatrix == (pdfgo.Matrix{}) {
		strokeMatrix = pdfgo.Identity()
	}
	strokeScale := 0.5 * (math.Hypot(strokeMatrix[0], strokeMatrix[1]) + math.Hypot(strokeMatrix[2], strokeMatrix[3]))
	lineWidth := mark.Style.LineWidth * math.Hypot(pageMatrix[0], pageMatrix[1]) * strokeScale
	if !finite(lineWidth) || lineWidth < 0 {
		return false
	}
	return lineWidth <= effSize*0.25
}

// pdfIsMicroOffsetFauxBold 判断命中的极微偏移重复绘制是否构成同色填充模拟加粗
// 入参: prev 首次绘制记录, cur 当前绘制记录
// 返回: bool 是否应为首次绘制保留粗体语义
func pdfIsMicroOffsetFauxBold(prev *pdfRecentTextRecord, cur pdfRecentTextRecord) bool {
	if prev.fauxBold || prev.obj == nil {
		return false
	}
	if !prev.fill || prev.stroke || !prev.solidFill || prev.fillAlpha <= 0 {
		return false
	}
	if !cur.fill || cur.stroke || !cur.solidFill || cur.fillAlpha <= 0 {
		return false
	}
	if cur.offset <= 1e-4*cur.effSize {
		return false
	}
	if math.Abs(prev.fillAlpha-cur.fillAlpha) > 1e-3 {
		return false
	}
	return math.Abs(prev.fillRGB[0]-cur.fillRGB[0]) <= 1e-3 && math.Abs(prev.fillRGB[1]-cur.fillRGB[1]) <= 1e-3 && math.Abs(prev.fillRGB[2]-cur.fillRGB[2]) <= 1e-3
}

// pdfIsBareCFF 判断字节序列是否为未封装SFNT头部的裸CFF字体程序
// 入参: data 字体原始字节
// 返回: bool 是否为裸CFF数据
func pdfIsBareCFF(data []byte) bool {
	return len(data) >= 4 && data[0] == 1 && data[1] == 0 && data[2] >= 4 && data[3] >= 1 && data[3] <= 4
}

// pdfFontIdentity 返回去除PDF子集前缀后的字体名称或由原始程序生成的稳定封装标识
// 入参: source PDF字体
// 返回: string 字体标识
func pdfFontIdentity(source *pdfgo.Font) string {
	if name := codecpdf.EmbeddedFontName(strings.TrimSpace(source.Name)); name != "" {
		return name
	}
	checksum := sha256.Sum256(source.Program)
	return fmt.Sprintf("PDF-%x", checksum[:28])
}

// pdfCmapNeedsRebuild 检查字体封装cmap表是否缺失可用Unicode/Windows映射或存在结构错误
// 入参: data cmap表数据
// 返回: bool 是否需要按PDF显式字形编号重建
func pdfCmapNeedsRebuild(data []byte) bool {
	if len(data) < 4 || binary.BigEndian.Uint16(data) != 0 {
		return true
	}
	count := int(binary.BigEndian.Uint16(data[2:]))
	if count == 0 || count > (len(data)-4)/8 {
		return true
	}
	hasUsable := false
	for index := range count {
		record := data[4+8*index:]
		platform := binary.BigEndian.Uint16(record)
		encoding := binary.BigEndian.Uint16(record[2:])
		offset := uint64(binary.BigEndian.Uint32(record[4:]))
		if offset < uint64(4+8*count) || offset > uint64(len(data)) || uint64(len(data))-offset < 2 {
			return true
		}
		sub := data[int(offset):]
		format := binary.BigEndian.Uint16(sub)
		switch format {
		case 0:
			if len(sub) < 262 {
				return true
			}
		case 4:
			if len(sub) < 16 {
				return true
			}
			length := int(binary.BigEndian.Uint16(sub[2:]))
			segmentBytes := int(binary.BigEndian.Uint16(sub[6:]))
			segments := segmentBytes / 2
			if segmentBytes == 0 || segmentBytes%2 != 0 || length%2 != 0 || length > len(sub) || 16+8*segments > length {
				return true
			}
			glyphStart := 16 + 8*segments
			previous := -1
			for i := 0; i < segments; i++ {
				end := int(binary.BigEndian.Uint16(sub[14+2*i:]))
				start := int(binary.BigEndian.Uint16(sub[16+2*segments+2*i:]))
				if end < start || start <= previous || i == segments-1 && (start != 65535 || end != 65535) {
					return true
				}
				previous = end
				position := 16 + 6*segments + 2*i
				rangeOffset := int(binary.BigEndian.Uint16(sub[position:]))
				if rangeOffset != 0 && (rangeOffset%2 != 0 || position+rangeOffset < glyphStart || position+rangeOffset+2*(end-start+1) > length) {
					return true
				}
			}
		case 6:
			if len(sub) < 10 {
				return true
			}
			length := int(binary.BigEndian.Uint16(sub[2:]))
			first, glyphs := int(binary.BigEndian.Uint16(sub[6:])), int(binary.BigEndian.Uint16(sub[8:]))
			if length%2 != 0 || length > len(sub) || 10+2*glyphs > length || first+glyphs > 65536 {
				return true
			}
		case 12:
			if len(sub) < 16 {
				return true
			}
			length := uint64(binary.BigEndian.Uint32(sub[4:]))
			groups := uint64(binary.BigEndian.Uint32(sub[12:]))
			if length < 16 || length > uint64(len(sub)) || groups > (length-16)/12 {
				return true
			}
		case 14:
			if platform != 0 || encoding != 5 {
				return true
			}
		case 2, 8, 10, 13:
		default:
			return true
		}
		if (platform == 0 || platform == 3) && format != 14 {
			hasUsable = true
		}
	}
	return !hasUsable
}

// pdfSFNTMissingPadding 判断字体表目录是否引用了未写入的末尾4字节对齐填充
// 入参: program OpenType字体数据
// 返回: bool 是否需要重新序列化
func pdfSFNTMissingPadding(program []byte) bool {
	if len(program) < 12 {
		return true
	}
	size := uint64(len(program))
	count := uint64(binary.BigEndian.Uint16(program[4:6]))
	if count > (size-12)/16 {
		return true
	}
	for index := uint64(0); index < count; index++ {
		record := program[12+16*index:]
		offset := uint64(binary.BigEndian.Uint32(record[8:12]))
		length := uint64(binary.BigEndian.Uint32(record[12:16]))
		pad := (4 - length%4) % 4
		if offset > size || length > size-offset || pad > size-offset-length {
			return true
		}
	}
	return false
}

// pdfMissingLeftBearings 从TrueType轮廓边界恢复缺失的尾部左侧边距
// 入参: tbls 字体表映射, start 首个缺失字形, count 字形总数
// 返回: []byte 补齐的hmtx尾部数据, error 无法读取轮廓
func pdfMissingLeftBearings(tbls map[string][]byte, start, count int) ([]byte, error) {
	head, loca, glyf := tbls["head"], tbls["loca"], tbls["glyf"]
	if len(head) < 54 || len(glyf) == 0 {
		return nil, fmt.Errorf("embedded font lacks glyph outlines for missing metrics")
	}
	format := int(int16(binary.BigEndian.Uint16(head[50:52])))
	entrySize := 2
	if format == 1 {
		entrySize = 4
	} else if format != 0 {
		return nil, fmt.Errorf("invalid embedded font location format")
	}
	if len(loca) < (count+1)*entrySize {
		return nil, fmt.Errorf("incomplete embedded font glyph locations")
	}
	location := func(index int) uint64 {
		if format == 0 {
			return uint64(binary.BigEndian.Uint16(loca[index*2:])) * 2
		}
		return uint64(binary.BigEndian.Uint32(loca[index*4:]))
	}
	missing := make([]byte, 2*(count-start))
	for glyph := start; glyph < count; glyph++ {
		begin, end := location(glyph), location(glyph+1)
		if end < begin || end > uint64(len(glyf)) {
			return nil, fmt.Errorf("invalid embedded font glyph location")
		}
		var lsb uint16
		if end-begin >= 4 {
			lsb = binary.BigEndian.Uint16(glyf[begin+2:])
		}
		binary.BigEndian.PutUint16(missing[(glyph-start)*2:], lsb)
	}
	return missing, nil
}

// pdfTablesNeedGlyphMap 基于已单次拆出的SFNT表判断是否需要PDF源字体GlyphMap重建cmap
// 入参: tbls 已拆解的SFNT表映射, subtype PDF字体子类型, recovered 是否发生了容器恢复
// 返回: bool 是否需要计算GlyphMap
func pdfTablesNeedGlyphMap(tbls map[string][]byte, subtype pdfgo.Name, recovered bool) bool {
	if len(tbls) == 0 || len(tbls["maxp"]) < 6 {
		return true
	}
	if recovered {
		return true
	}
	cmapData := tbls["cmap"]
	if len(cmapData) == 0 {
		return true
	}
	if (subtype == "Type0" || subtype == "TrueType") && pdfCmapNeedsRebuild(cmapData) {
		return true
	}
	if subtype == "Type0" {
		count := binary.BigEndian.Uint16(tbls["maxp"][4:6])
		if basefont.CmapHasOutOfRangeGlyph(cmapData, count) {
			for _, glyph := range basefont.ParseCmapMappings(cmapData) {
				if glyph >= count {
					return true
				}
			}
		}
	}
	return false
}

// pdfExtractEmbeddedTables 对非Type1非裸CFF的SFNT内嵌字体执行单次拆表与可选容器规范化
// 入参: data 原始内嵌字体字节, recoverProgram 是否允许容器恢复
// 返回: map[string][]byte 拆解后的表映射, []byte 基础SFNT字节, bool 是否发生容器恢复, bool 是否已由WrapCFF封装, error 容器错误
func pdfExtractEmbeddedTables(data []byte, recoverProgram bool) (map[string][]byte, []byte, bool, bool, error) {
	if len(data) < 12 || string(data[:4]) != "OTTO" && string(data[:4]) != "\x00\x01\x00\x00" && string(data[:4]) != "true" {
		tbls, err := basefont.FileTables(data, 0)
		return tbls, data, false, false, err
	}
	baseData := data
	recovered := false
	if recoverProgram {
		count := int(binary.BigEndian.Uint16(data[4:6]))
		if count == 0 || count > (len(data)-12)/16 {
			return nil, nil, false, false, fmt.Errorf("unrecoverable font directory size")
		}
		first := len(data)
		for n := 0; n < count; n++ {
			record := data[12+n*16:]
			start, size := uint64(binary.BigEndian.Uint32(record[8:])), uint64(binary.BigEndian.Uint32(record[12:]))
			if size != 0 && start >= 12 && start+size <= uint64(len(data)) {
				first = min(first, int(start))
			}
		}
		if first < 12+count*16 {
			if (first-12)%16 != 0 {
				return nil, nil, false, false, fmt.Errorf("ambiguous font directory overlap")
			}
			actual := (first - 12) / 16
			for n := 0; n < count; n++ {
				record := data[12+n*16:]
				printable := true
				for _, b := range record[:4] {
					printable = printable && b >= 32 && b <= 126
				}
				if printable != (n < actual) {
					return nil, nil, false, false, fmt.Errorf("ambiguous font table count")
				}
				if n < actual {
					start, size := uint64(binary.BigEndian.Uint32(record[8:])), uint64(binary.BigEndian.Uint32(record[12:]))
					if size != 0 && (start < uint64(first) || start+size > uint64(len(data))) {
						return nil, nil, false, false, fmt.Errorf("incomplete font table")
					}
				}
			}
			baseData = bytes.Clone(data)
			binary.BigEndian.PutUint16(baseData[4:6], uint16(actual))
			recovered = true
		}
	}
	tbls, err := basefont.FileTables(baseData, 0)
	if err != nil {
		return nil, nil, false, false, err
	}
	if !recoverProgram {
		return tbls, baseData, false, false, nil
	}
	if head := tbls["head"]; len(head) > 54 && len(head) <= 57 {
		tbls["head"] = head[:54]
		recovered = true
	}
	if hhea := tbls["hhea"]; len(hhea) > 36 && len(hhea) <= 39 && binary.BigEndian.Uint32(hhea) == 0x00010000 {
		tbls["hhea"] = hhea[:36]
		recovered = true
	}
	if maxp := tbls["maxp"]; tbls["glyf"] != nil && len(maxp) > 32 && len(maxp) <= 35 && binary.BigEndian.Uint32(maxp) == 0x00010000 {
		tbls["maxp"] = maxp[:32]
		recovered = true
	}
	if post := tbls["post"]; len(post) > 32 && binary.BigEndian.Uint32(post) == 0x00030000 {
		tbls["post"] = post[:32]
		recovered = true
	}
	if cvt := tbls["cvt "]; len(cvt)%2 != 0 && cvt[len(cvt)-1] == 0 {
		tbls["cvt "] = cvt[:len(cvt)-1]
		recovered = true
	}
	if len(tbls["CFF "]) != 0 && len(tbls["head"]) == 0 && len(tbls["maxp"]) == 0 && len(tbls["hhea"]) == 0 && len(tbls["hmtx"]) == 0 {
		rebuilt, _, wErr := basefont.WrapCFFToOTFTables(tbls["CFF "])
		if wErr != nil {
			return nil, nil, false, false, wErr
		}
		return rebuilt, nil, true, true, nil
	}
	if maxp := tbls["maxp"]; len(tbls["CFF "]) != 0 && tbls["glyf"] == nil && len(maxp) >= 6 && (binary.BigEndian.Uint32(maxp) == 0x00010000 || binary.BigEndian.Uint32(maxp) == 0x00005000 && len(maxp) != 6) {
		normData, normRec, normErr := basefont.NormalizePDFProgram(data)
		if normErr != nil {
			return nil, nil, false, false, normErr
		}
		rebuilt, rErr := basefont.FileTables(normData, 0)
		if rErr != nil {
			return nil, nil, false, false, rErr
		}
		return rebuilt, normData, normRec, false, nil
	}
	return tbls, baseData, recovered, false, nil
}

// pdfApplyStyleToTables 在单遍拆表流水线中原地补齐缺失的head与OS/2粗斜体二进制标志
// 入参: tbls 字体表映射, descWeight PDF描述符FontWeight, descBold 是否粗体, descItalic 是否斜体
// 返回: bool 是否修改了任意表数据
func pdfApplyStyleToTables(tbls map[string][]byte, descWeight uint16, descBold, descItalic bool) bool {
	if !descBold && !descItalic {
		return false
	}
	curBold, curItalic := sfntBinaryStyleFlags(tbls)
	needBold := descBold && !curBold
	needItalic := descItalic && !curItalic
	if !needBold && !needItalic {
		return false
	}
	changed := false
	if head := tbls["head"]; len(head) >= 54 {
		style := binary.BigEndian.Uint16(head[44:46])
		nextStyle := style
		if needBold {
			nextStyle |= 1
		}
		if needItalic {
			nextStyle |= 2
		}
		if nextStyle != style {
			cloned := bytes.Clone(head)
			binary.BigEndian.PutUint16(cloned[44:46], nextStyle)
			tbls["head"] = cloned
			changed = true
		}
	}
	if os2 := tbls["OS/2"]; len(os2) >= 6 {
		targetWeight := binary.BigEndian.Uint16(os2[4:6])
		if needBold {
			targetWeight = descWeight
			if targetWeight < 600 || targetWeight > 1000 {
				targetWeight = 700
			}
		}
		weightChanged := needBold && binary.BigEndian.Uint16(os2[4:6]) != targetWeight
		selChanged := false
		var nextSel uint16
		if len(os2) >= 64 {
			sel := binary.BigEndian.Uint16(os2[62:64])
			nextSel = sel
			if needBold {
				nextSel |= 32
				nextSel &^= 64
			}
			if needItalic {
				nextSel |= 1
				nextSel &^= 64
			}
			selChanged = nextSel != sel
		}
		if weightChanged || selChanged {
			cloned := bytes.Clone(os2)
			if weightChanged {
				binary.BigEndian.PutUint16(cloned[4:6], targetWeight)
			}
			if selChanged {
				binary.BigEndian.PutUint16(cloned[62:64], nextSel)
			}
			tbls["OS/2"] = cloned
			changed = true
		}
	}
	return changed
}

// pdfBuildEmbeddedFontProgram 将容器恢复、SFNT表修复、cmap重建与粗斜体写回合并为单遍拆表与至多一次SerializeOTF流水线
// 入参: ctx 取消上下文, source 源PDF字体, descWeight 描述符字重, descBold 是否粗体, descItalic 是否斜体, recoverProgram 是否允许容器恢复, strict 是否严格模式, preTables 可选预拆表, preBaseData 预拆表对应字节, preRecovered 预拆阶段是否容器恢复, preWrapped 预拆阶段是否已封装CFF, precomputedGlyphMap 可选预计算字形映射
// 返回: []byte 封装后SFNT字节, codecpdf.FontRepair 修复范围, map[string]uint16 Type1字形映射, bool 是否容器恢复, error 封装错误
func pdfBuildEmbeddedFontProgram(ctx context.Context, source *pdfgo.Font, descWeight uint16, descBold, descItalic, recoverProgram, strict bool, preTables map[string][]byte, preBaseData []byte, preRecovered, preWrapped bool, precomputedGlyphMap map[rune]uint16) ([]byte, codecpdf.FontRepair, map[string]uint16, bool, error) {
	var repair codecpdf.FontRepair
	var type1Glyphs map[string]uint16
	program := source.Program
	programRecovered := preRecovered
	wrappedCFF := preWrapped
	tbls := preTables
	baseData := preBaseData
	if source.ProgramType == "FontFile" {
		if recoverProgram {
			var err error
			program, programRecovered, err = basefont.NormalizePDFType1(program)
			if err != nil {
				return nil, repair, nil, false, fmt.Errorf("PDF font %s container: %w", source.Name, err)
			}
		}
		parsed, err := basefont.ParseType1Program(program)
		if err != nil {
			return nil, repair, nil, false, fmt.Errorf("PDF font %s program: %w", source.Name, err)
		}
		type1Glyphs = parsed.GlyphIDs()
		if programRecovered {
			precomputedGlyphMap = nil
		}
		cffData, err := parsed.ToCFF(pdfFontIdentity(source))
		if err != nil {
			return nil, repair, nil, false, fmt.Errorf("PDF font %s program: %w", source.Name, err)
		}
		tbls, _, err = basefont.WrapCFFToOTFTables(cffData)
		if err != nil {
			return nil, repair, nil, false, fmt.Errorf("PDF font %s program: %w", source.Name, err)
		}
		baseData = nil
		wrappedCFF = true
	} else if source.ProgramType == "Type1C" || source.ProgramType == "CIDFontType0C" || pdfIsBareCFF(program) {
		var err error
		tbls, _, err = basefont.WrapCFFToOTFTables(program)
		if err != nil {
			return nil, repair, nil, false, fmt.Errorf("PDF font %s program: %w", source.Name, err)
		}
		baseData = nil
		wrappedCFF = true
	} else if tbls == nil {
		var err error
		tbls, baseData, programRecovered, wrappedCFF, err = pdfExtractEmbeddedTables(program, recoverProgram)
		if err != nil {
			if recoverProgram {
				return nil, repair, nil, false, fmt.Errorf("PDF font %s container: %w", source.Name, err)
			}
			return nil, repair, nil, false, fmt.Errorf("PDF font %s program: %w", source.Name, err)
		}
		if programRecovered {
			precomputedGlyphMap = nil
		}
	}
	if len(tbls["head"]) < 54 || len(tbls["maxp"]) < 6 || len(tbls["hhea"]) < 36 || len(tbls["hmtx"]) == 0 {
		return nil, repair, nil, programRecovered, fmt.Errorf("PDF font %s program: embedded font lacks required metrics", source.Name)
	}
	count := binary.BigEndian.Uint16(tbls["maxp"][4:6])
	if count == 0 {
		return nil, repair, nil, programRecovered, fmt.Errorf("PDF font %s program: embedded font has no glyphs", source.Name)
	}
	var err error
	repair.Locations, err = basefont.NormalizeTrueTypeLocations(tbls)
	if err != nil {
		return nil, repair, nil, programRecovered, fmt.Errorf("PDF font %s program: %w", source.Name, err)
	}
	if repair.Locations && strict {
		return nil, repair, nil, programRecovered, fmt.Errorf("PDF font %s program: %w", source.Name, basefont.ErrTTInvalidLocations)
	}
	changed := programRecovered || repair.Locations
	if os2 := basefont.NormalizeOS2(tbls["OS/2"]); len(os2) != len(tbls["OS/2"]) {
		tbls["OS/2"] = os2
		changed = true
	}
	if head := tbls["head"]; len(head) == 56 && binary.BigEndian.Uint32(head[:4]) == 0x00010000 && head[54] == 0 && head[55] == 0 {
		tbls["head"] = head[:54]
		changed = true
	}
	if cff := tbls["CFF "]; len(cff) != 0 && !wrappedCFF {
		sanitized, sErr := basefont.SanitizeCFF(cff)
		if sErr != nil {
			return nil, repair, nil, programRecovered, fmt.Errorf("PDF font %s program: %w", source.Name, sErr)
		}
		normalized, nErr := basefont.NormalizeCFFCharstringsAt(sanitized, binary.BigEndian.Uint16(tbls["head"][18:20]))
		if nErr != nil {
			return nil, repair, nil, programRecovered, fmt.Errorf("PDF font %s program: %w", source.Name, nErr)
		}
		if !bytes.Equal(normalized, cff) {
			tbls["CFF "] = normalized
			changed = true
		}
	}
	metrics := int(binary.BigEndian.Uint16(tbls["hhea"][34:36]))
	if metrics == 0 || metrics > int(count) {
		return nil, repair, nil, programRecovered, fmt.Errorf("PDF font %s program: invalid embedded font metric count", source.Name)
	}
	metricLength := 4*metrics + 2*(int(count)-metrics)
	if len(tbls["hmtx"]) < metricLength {
		if len(tbls["hmtx"]) < 4*metrics || len(tbls["hmtx"])%2 != 0 {
			return nil, repair, nil, programRecovered, fmt.Errorf("PDF font %s program: incomplete embedded font metrics: have %d, need %d", source.Name, len(tbls["hmtx"]), metricLength)
		}
		limit := metrics + (len(tbls["hmtx"])-4*metrics)/2
		missing, mErr := pdfMissingLeftBearings(tbls, limit, int(count))
		if mErr != nil {
			return nil, repair, nil, programRecovered, fmt.Errorf("PDF font %s program: %w", source.Name, mErr)
		}
		tbls["hmtx"] = append(bytes.Clone(tbls["hmtx"]), missing...)
		repair.MetricsLimit = uint16(limit)
		changed = true
	}
	if len(tbls["hmtx"]) > metricLength {
		tbls["hmtx"] = tbls["hmtx"][:metricLength]
		changed = true
	}
	invalidCmap := false
	if (source.Subtype == "TrueType" || source.Subtype == "Type0") && basefont.CmapHasOutOfRangeGlyph(tbls["cmap"], count) {
		mapping := basefont.ParseCmapMappings(tbls["cmap"])
		for char, glyph := range mapping {
			if glyph >= count {
				delete(mapping, char)
				invalidCmap = true
			}
		}
		if invalidCmap && source.Subtype == "TrueType" {
			tbls["cmap"] = basefont.BuildCmapTable(count, mapping)
			changed = true
		}
	}
	if len(tbls["cmap"]) == 0 || source.Subtype == "Type0" && invalidCmap || (source.Subtype == "Type0" || source.Subtype == "TrueType") && pdfCmapNeedsRebuild(tbls["cmap"]) {
		var mapping map[rune]uint16
		if precomputedGlyphMap != nil {
			mapping = maps.Clone(precomputedGlyphMap)
		} else {
			mapping, err = source.GlyphMapContext(ctx)
			if err != nil {
				return nil, repair, nil, programRecovered, fmt.Errorf("PDF font %s program: %w", source.Name, err)
			}
		}
		for _, glyph := range mapping {
			if glyph >= count {
				return nil, repair, nil, programRecovered, fmt.Errorf("PDF font %s program: glyph %d exceeds glyph count %d", source.Name, glyph, count)
			}
		}
		basefont.AddPackedGlyphMapping(mapping, count)
		tbls["cmap"] = basefont.BuildCmapTable(count, mapping)
		changed = true
	}
	if len(basefont.NamesFromTable(tbls["name"])) == 0 || wrappedCFF && strings.TrimSpace(source.Name) != "" {
		fontName := pdfFontIdentity(source)
		name := utf16.Encode([]rune(fontName))
		if len(name) > 32767 {
			return nil, repair, nil, programRecovered, fmt.Errorf("PDF font %s program: name exceeds name table capacity", source.Name)
		}
		data := make([]byte, 42+len(name)*2)
		binary.BigEndian.PutUint16(data[2:], 3)
		binary.BigEndian.PutUint16(data[4:], 42)
		for n, id := range []uint16{1, 4, 6} {
			record := data[6+n*12:]
			binary.BigEndian.PutUint16(record, 3)
			binary.BigEndian.PutUint16(record[2:], 1)
			binary.BigEndian.PutUint16(record[4:], 0x409)
			binary.BigEndian.PutUint16(record[6:], id)
			binary.BigEndian.PutUint16(record[8:], uint16(len(name)*2))
		}
		for n, v := range name {
			binary.BigEndian.PutUint16(data[42+n*2:], v)
		}
		tbls["name"] = data
		changed = true
	}
	if len(tbls["post"]) == 0 {
		tbls["post"] = basefont.BuildPostTable()
		changed = true
	}
	if len(tbls["OS/2"]) == 0 {
		hhea := tbls["hhea"]
		tbls["OS/2"] = basefont.BuildOS2TableWithMetrics(int16(binary.BigEndian.Uint16(hhea[4:6])), int16(binary.BigEndian.Uint16(hhea[6:8])))
		changed = true
	}
	for _, tag := range []string{"cvt ", "fpgm", "prep"} {
		if data, ok := tbls[tag]; ok && len(data) == 0 {
			delete(tbls, tag)
			changed = true
		}
	}
	if pdfApplyStyleToTables(tbls, descWeight, descBold, descItalic) {
		changed = true
	}
	if !changed && len(baseData) > 0 && !pdfSFNTMissingPadding(baseData) {
		return baseData, repair, type1Glyphs, programRecovered, nil
	}
	out, err := basefont.SerializeOTF(tbls)
	if err != nil {
		return nil, repair, nil, programRecovered, fmt.Errorf("PDF font %s program: %w", source.Name, err)
	}
	return out, repair, type1Glyphs, programRecovered, nil
}

// pdfMatrixSimilarity 判断矩阵是否为非退化正交等比相似矩阵
// 入参: m 二维仿射矩阵
// 返回: bool 是否为相似矩阵
func pdfMatrixSimilarity(m pdfgo.Matrix) bool {
	sx, sy := math.Hypot(m[0], m[1]), math.Hypot(m[2], m[3])
	if sx == 0 || math.IsNaN(sx) || math.IsInf(sx, 0) || math.IsNaN(sy) || math.IsInf(sy, 0) {
		return false
	}
	return math.Abs(sx-sy) <= 1e-8*math.Max(1, sx) && math.Abs(m[0]*m[2]+m[1]*m[3]) <= 1e-8*math.Max(1, sx*sy)
}

// pdfCanNativeStrokeText 判断描边文字是否满足标准OFD原生TextObject描边无损白名单
// 入参: mark 文字图元, pageMatrix 页变换矩阵, textMatrix OFD文字矩阵, widthScale 外部宽度缩放, embedded 是否内嵌字体, fill 是否填充, stroke 是否描边, forceOutlineFill 是否强制填充转轮廓, verticalRotate 是否竖排旋转, verticalFallback 是否竖排回退轮廓, hasExternalCID 是否含外部CID字形, hasNotdef 是否含缺省字形
// 返回: bool 是否可无损输出原生TextObject描边
func pdfCanNativeStrokeText(mark pdfgo.TextMark, pageMatrix, textMatrix pdfgo.Matrix, widthScale float64, embedded, fill, stroke, forceOutlineFill, verticalRotate, verticalFallback, hasExternalCID, hasNotdef bool) bool {
	if !stroke || !embedded || forceOutlineFill || verticalRotate || verticalFallback || hasExternalCID || hasNotdef || mark.Clip != nil {
		return false
	}
	if mark.HorizontalScale*widthScale != 1 {
		return false
	}
	if !pdfMatrixSimilarity(pageMatrix) || !pdfMatrixSimilarity(textMatrix) {
		return false
	}
	scale := math.Sqrt(math.Abs(textMatrix[0]*textMatrix[3] - textMatrix[1]*textMatrix[2]))
	if scale == 0 || math.IsNaN(scale) || math.IsInf(scale, 0) {
		return false
	}
	strokeMatrix := mark.StrokeMatrix
	if strokeMatrix == (pdfgo.Matrix{}) {
		strokeMatrix = pdfgo.Identity()
	}
	if !pdfMatrixSimilarity(strokeMatrix) {
		return false
	}
	if mark.Style.Stroke.None || mark.Style.Stroke.Alpha != 1 || !pdfSolidPaint(mark.Style.Stroke) {
		return false
	}
	if fill && (mark.Style.Fill.None || mark.Style.Fill.Alpha != 1 || !pdfSolidPaint(mark.Style.Fill)) {
		return false
	}
	return true
}

// pdfFloatPtrEqual 比较两个浮点指针值是否语义相等
// 入参: a 左值指针, b 右值指针
// 返回: bool 是否相等
func pdfFloatPtrEqual(a, b *float64) bool {
	if a == b {
		return true
	}
	return a != nil && b != nil && *a == *b
}

// pdfBoolPtrEqual 比较两个布尔指针值是否语义相等
// 入参: a 左值指针, b 右值指针
// 返回: bool 是否相等
func pdfBoolPtrEqual(a, b *bool) bool {
	if a == b {
		return true
	}
	return a != nil && b != nil && *a == *b
}

// pdfStyleEqual 零反射快速比较两个文字图形样式是否完全等价
// 入参: a 左样式, b 右样式
// 返回: bool 是否完全等价
func pdfStyleEqual(a, b pdfgo.Style) bool {
	return codecpdf.EqualStyle(a, b)
}

// pdfCanMergeEmptyLigature 检查两个连续文字图元是否同组同样式且可无损合并连字字形
// 入参: first 首个文字图元, next 后续文字图元
// 返回: bool 是否可合并
func pdfCanMergeEmptyLigature(first, next *pdfgo.TextMark) bool {
	if first == nil || next == nil || first.Font == nil || len(first.Font.Program) == 0 || first.Font != next.Font {
		return false
	}
	if first.Object != next.Object || first.Sequence != next.Sequence || first.Replacement != nil || next.Replacement != nil {
		return false
	}
	if first.Mode != 0 || next.Mode != 0 || first.Size <= 0 || first.Size != next.Size || first.HorizontalScale <= 0 || first.HorizontalScale != next.HorizontalScale || first.Clip != nil || next.Clip != nil {
		return false
	}
	if first.Matrix[0] != next.Matrix[0] || first.Matrix[1] != next.Matrix[1] || first.Matrix[2] != next.Matrix[2] || first.Matrix[3] != next.Matrix[3] {
		return false
	}
	style := first.Style
	paint := style.Fill
	if style.SoftMask != nil || style.Transfer != nil || style.Halftone != nil || style.AlphaIsShape || style.FillOverprint || paint.Alpha != 1 || !codecpdf.NormalBlend(style.BlendMode) || !pdfSolidPaint(paint) {
		return false
	}
	return pdfStyleEqual(style, next.Style)
}

// pdfParseExternalCIDCmap 解析OpenType字体cmap表的确定性GID到Unicode反向映射
// 入参: data 字体原始字节
// 返回: map[uint16]rune GID到Unicode反向映射表
func pdfParseExternalCIDCmap(data []byte) map[uint16]rune {
	tbls, tblErr := basefont.FileTables(data, 0)
	if tblErr != nil || len(tbls["cmap"]) == 0 {
		return nil
	}
	cmap := basefont.ParseCmapMappings(tbls["cmap"])
	gidToRune := make(map[uint16]rune, len(cmap))
	for r, gid := range cmap {
		if gid == 0 || r == 0 {
			continue
		}
		prev, exists := gidToRune[gid]
		if !exists || pdfPreferMappedRune(r, prev) {
			gidToRune[gid] = r
		}
	}
	return gidToRune
}

// pdfIsPrivateUseRune 判断Unicode码点是否位于私用区，反向映射优先选用标准码点
// 入参: r Unicode码点
// 返回: bool 是否位于私用区
func pdfIsPrivateUseRune(r rune) bool {
	return r >= 0xE000 && r <= 0xF8FF || r >= 0xF0000 && r <= 0xFFFFD || r >= 0x100000 && r <= 0x10FFFD
}

// pdfPreferMappedRune 比较同一字形编号对应的两个Unicode码点，保证反向映射顺序确定
// 入参: next 新候选码点, prev 已有码点
// 返回: bool 是否应使用新候选码点
func pdfPreferMappedRune(next, prev rune) bool {
	nextPUA, prevPUA := pdfIsPrivateUseRune(next), pdfIsPrivateUseRune(prev)
	if nextPUA != prevPUA {
		return !nextPUA
	}
	return next < prev
}

// stripPDFCIDFontSuffix 剥离PDF非内嵌Type0字体名称尾部的标准CMap后缀
// 入参: name 字体名称
// 返回: string 剥离后的基础字体名称
func stripPDFCIDFontSuffix(name string) string {
	trimmed := strings.TrimSpace(name)
	lower := strings.ToLower(trimmed)
	for _, suffix := range pdfCIDCMapSuffixes {
		if len(trimmed) > len(suffix) && strings.HasSuffix(lower, strings.ToLower(suffix)) {
			return strings.TrimSpace(trimmed[:len(trimmed)-len(suffix)])
		}
	}
	return trimmed
}

// pdfReverseGlyphMap 将PDF源字体rune到GID映射反转为确定性GID到rune映射表
// 入参: mapping 源字体字形映射
// 返回: map[uint16]rune 反向映射表
func pdfReverseGlyphMap(mapping map[rune]uint16) map[uint16]rune {
	if len(mapping) == 0 {
		return nil
	}
	rev := make(map[uint16]rune, len(mapping))
	for r, gid := range mapping {
		if gid == 0 {
			continue
		}
		if prev, exists := rev[gid]; !exists || pdfPreferMappedRune(r, prev) {
			rev[gid] = r
		}
	}
	return rev
}

// pdfIntersectBoxes 计算两个矩形区域的交集并返回交集是否为空
// 入参: a 区域A, b 区域B
// 返回: Box 交集矩形, bool 是否为空
func pdfIntersectBoxes(a, b Box) (Box, bool) {
	x0 := math.Max(a.X, b.X)
	y0 := math.Max(a.Y, b.Y)
	x1 := math.Min(a.X+a.W, b.X+b.W)
	y1 := math.Min(a.Y+a.H, b.Y+b.H)
	if x1 <= x0 || y1 <= y0 {
		return Box{}, true
	}
	return Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}, false
}

// pdfExtractPlainText 拼接文本图元中的非空Unicode正文用于叠加文本比对
// 入参: glyphs 字形序列
// 返回: string 去除首尾空白后的纯文本
func pdfExtractPlainText(glyphs []pdfgo.Glyph) string {
	nonEmpty := 0
	totalLen := 0
	only := ""
	for _, g := range glyphs {
		if g.Text != "" {
			nonEmpty++
			totalLen += len(g.Text)
			only = g.Text
		}
	}
	if nonEmpty == 0 {
		return ""
	}
	if nonEmpty == 1 {
		return strings.TrimSpace(only)
	}
	var sb strings.Builder
	sb.Grow(totalLen)
	for _, g := range glyphs {
		if g.Text != "" {
			sb.WriteString(g.Text)
		}
	}
	return strings.TrimSpace(sb.String())
}

// pdfExtractTextOutlinePaths 按指定字体度量与轮廓提取PDF文字图元的精确页面字形路径
// 入参: mark PDF文字图元, widthScale 显式Widths缩放, embedded 是否内嵌字体, reused 是否复用内嵌字体, imported 导入字体实例, metrics 字体度量, outline 字形轮廓接口, verticalFallback 是否竖排回退轮廓, vertMap 竖排替换表
// 返回: []pdfgo.Path 字形路径列表, bool 是否全部成功提取
func pdfExtractTextOutlinePaths(mark pdfgo.TextMark, widthScale float64, embedded, reused bool, imported *pdfImportedFont, metrics FontMetrics, outline FontOutlines, verticalFallback bool, vertMap map[uint16]uint16) ([]pdfgo.Path, bool) {
	if outline == nil || metrics == nil || embedded && imported == nil || len(mark.Glyphs) == 0 || len(mark.Glyphs) != len(mark.Positions) {
		return nil, false
	}
	const unit = 25.4 / 72
	size := pdfRoundMM(mark.Size * unit)
	if size <= 0 {
		return nil, false
	}
	paths := make([]pdfgo.Path, 0, len(mark.Glyphs))
	for n, glyph := range mark.Glyphs {
		gid := glyph.ID
		undefined := glyph.Name == ".notdef"
		if !embedded && undefined {
			gid = 0
		}
		if embedded && !reused && mark.Font != nil && mark.Font.ProgramType == "FontFile" {
			gid = imported.type1Glyphs[glyph.Name]
			glyph.HasID = true
		}
		if embedded && !glyph.HasID {
			if utf8.RuneCountInString(glyph.Text) != 1 {
				return nil, false
			}
			ch, _ := utf8.DecodeRuneInString(glyph.Text)
			gid = metrics.GlyphIndex(ch)
			if gid == 0 && ch != 0 {
				return nil, false
			}
		}
		if embedded && gid >= metrics.NumGlyphs() {
			return nil, false
		}
		rotateOutline := false
		if !embedded && !undefined {
			if glyph.HasID {
				gid = glyph.ID
			} else {
				if utf8.RuneCountInString(glyph.Text) != 1 {
					return nil, false
				}
				ch, _ := utf8.DecodeRuneInString(glyph.Text)
				if verticalFallback {
					baseGID, _ := pdfVerticalFallbackRune(metrics, ch)
					if vgid := vertMap[baseGID]; vgid != 0 {
						gid = vgid
					} else {
						gid = baseGID
						rotateOutline = baseGID != 0 && pdfVerticalRotateRune(ch)
					}
				} else {
					gid = metrics.GlyphIndex(ch)
				}
			}
		}
		var path GeometryPath
		var err error
		if embedded {
			path, err = imported.cachedGlyphOutline(outline, gid, size)
		} else {
			path, err = outline.GlyphOutline(gid, size)
		}
		if err != nil {
			return nil, false
		}
		if rotateOutline {
			path, err = pdfRotateVerticalGlyph(path, metrics, gid, size)
			if err != nil {
				return nil, false
			}
		}
		origin := mark.Positions[n]
		matrix := mark.Matrix.Mul(pdfgo.Matrix{mark.HorizontalScale * widthScale / unit, 0, 0, -1 / unit, origin.X, origin.Y})
		glyphPath, err := pdfGlyphPath(path, matrix)
		if err != nil {
			return nil, false
		}
		if len(glyphPath.Ops) != 0 {
			paths = append(paths, glyphPath)
		}
	}
	return paths, true
}

// pdfMissingWidthFallbackAdvance 计算缺Widths非内嵌简单字体的回退千分之一字宽
// 入参: metrics 实际渲染的外部字体度量, text 字符文本
// 返回: float64 千分之一字号进位宽
func pdfMissingWidthFallbackAdvance(metrics FontMetrics, text string) float64 {
	if utf8.RuneCountInString(text) == 1 {
		ch, _ := utf8.DecodeRuneInString(text)
		if metrics != nil {
			if upem := float64(metrics.UnitsPerEm()); upem > 0 {
				if gid := metrics.GlyphIndex(ch); gid != 0 {
					if adv := float64(metrics.GlyphAdvance(gid)) * 1000 / upem; adv > 0 {
						return adv
					}
				}
			}
		}
		if unicode.IsSpace(ch) {
			return 250
		}
		if ch >= 0x2E80 {
			return 1000
		}
	}
	return 500
}

// pdfSimpleFontWidthScales 按非内嵌简单字体显式Widths与回退字形进位宽计算逐字水平缩放比例
// 入参: font 源PDF字体, glyphs 字形序列, metrics 回退字体度量
// 返回: []float64 逐字缩放比例, bool 是否存在显著偏差
func pdfSimpleFontWidthScales(font *pdfgo.Font, glyphs []pdfgo.Glyph, metrics FontMetrics) ([]float64, bool) {
	if font == nil || font.Vertical || font.Dictionary == nil || font.Dictionary["Widths"] == nil || metrics == nil || len(glyphs) == 0 {
		return nil, false
	}
	if font.Subtype != "Type1" && font.Subtype != "TrueType" && font.Subtype != "MMType1" {
		return nil, false
	}
	upem := float64(metrics.UnitsPerEm())
	if upem <= 0 {
		return nil, false
	}
	scales := make([]float64, len(glyphs))
	changed := false
	for i, glyph := range glyphs {
		scales[i] = 1
		if glyph.Width <= 0 || glyph.Name == ".notdef" || utf8.RuneCountInString(glyph.Text) != 1 {
			continue
		}
		char, _ := utf8.DecodeRuneInString(glyph.Text)
		if unicode.IsSpace(char) {
			continue
		}
		gid := metrics.GlyphIndex(char)
		if gid == 0 {
			continue
		}
		adv := float64(metrics.GlyphAdvance(gid)) * 1000 / upem
		if adv <= 0 {
			continue
		}
		ratio := glyph.Width / adv
		if math.Abs(ratio-1) > pdfSimpleFontScaleThreshold && ratio >= 0.05 && ratio <= 20 {
			scales[i] = ratio
			changed = true
		}
	}
	return scales, changed
}

// pdfClipsIntersectionBox 计算所有几何裁剪路径在OFD页面坐标下的保守外接框交集
// 入参: clips PDF裁剪路径序列, matrix PDF到OFD毫米的页面矩阵
// 返回: Box 保守裁剪交集矩形, bool 是否存在有效几何裁剪, bool 裁剪交集是否为空
func pdfClipsIntersectionBox(clips *pdfgo.ClipNode, matrix pdfgo.Matrix) (Box, bool, bool) {
	hasClip := false
	var interMinX, interMinY, interMaxX, interMaxY float64
	for cur := clips; cur != nil; cur = cur.Parent {
		clip := cur.Path
		if len(clip.Text) != 0 {
			continue
		}
		if len(clip.Ops) == 0 {
			return Box{}, true, true
		}
		minX, minY := math.Inf(1), math.Inf(1)
		maxX, maxY := math.Inf(-1), math.Inf(-1)
		hasPts := false
		for _, pt := range clip.Points {
			mp := matrix.Apply(pt)
			if !finite(mp.X) || !finite(mp.Y) {
				return Box{}, false, false
			}
			if mp.X < minX {
				minX = mp.X
			}
			if mp.X > maxX {
				maxX = mp.X
			}
			if mp.Y < minY {
				minY = mp.Y
			}
			if mp.Y > maxY {
				maxY = mp.Y
			}
			hasPts = true
		}
		if !hasPts || maxX <= minX || maxY <= minY {
			return Box{}, true, true
		}
		if !hasClip {
			interMinX, interMinY, interMaxX, interMaxY = minX, minY, maxX, maxY
			hasClip = true
		} else {
			if minX > interMinX {
				interMinX = minX
			}
			if minY > interMinY {
				interMinY = minY
			}
			if maxX < interMaxX {
				interMaxX = maxX
			}
			if maxY < interMaxY {
				interMaxY = maxY
			}
			if interMaxX <= interMinX || interMaxY <= interMinY {
				return Box{}, true, true
			}
		}
	}
	if !hasClip {
		return Box{}, false, false
	}
	return Box{X: interMinX, Y: interMinY, W: interMaxX - interMinX, H: interMaxY - interMinY}, true, false
}

// pdfBoxIntersectsClip 判断矩形边界与裁剪外接框在容差内是否相交
// 入参: box 对象外接框, clip 裁剪交集框, eps 浮点边界容差
// 返回: bool 是否相交
func pdfBoxIntersectsClip(box, clip Box, eps float64) bool {
	return box.X+box.W > clip.X-eps && box.X < clip.X+clip.W+eps && box.Y+box.H > clip.Y-eps && box.Y < clip.Y+clip.H+eps
}

// pdfSharedFontGlyphMap 计算PDF源字体字典字形映射及其指纹以隔离共享缓存键并供封装复用
// 入参: ctx 取消上下文, source PDF源字体
// 返回: map[rune]uint16 字形映射, [16]byte 映射摘要, bool 是否存在非空映射, bool 计算是否有效
func pdfSharedFontGlyphMap(ctx context.Context, source *pdfgo.Font) (map[rune]uint16, [16]byte, bool, bool) {
	var zero [16]byte
	mapping, err := source.GlyphMapContext(ctx)
	if err != nil {
		return nil, zero, false, false
	}
	if len(mapping) == 0 {
		return mapping, zero, false, true
	}
	h := newPDFDualMapHash()
	var buf [6]byte
	for _, r := range slices.Sorted(maps.Keys(mapping)) {
		binary.BigEndian.PutUint32(buf[:4], uint32(r))
		binary.BigEndian.PutUint16(buf[4:], mapping[r])
		_, _ = h.Write(buf[:])
	}
	var sum [16]byte
	copy(sum[:], h.Sum(nil))
	return mapping, sum, true, true
}

// pdfOriginHasStructure 判断对象来源是否承载逻辑结构标签或混色多区段
// 入参: origin 对象来源
// 返回: bool 是否含结构绑定或混色区段
func pdfOriginHasStructure(origin pdfObjectOrigin) bool {
	if len(origin.related) != 0 {
		return true
	}
	return pdfSequenceHasStructure(origin.sequence)
}

// pdfTextBoolEqual 按默认值比较两个布尔指针
// 入参: a 首指针, b 次指针, def nil时的默认值
// 返回: bool 是否语义相等
func pdfTextBoolEqual(a, b *bool, def bool) bool {
	va, vb := def, def
	if a != nil {
		va = *a
	}
	if b != nil {
		vb = *b
	}
	return va == vb
}

// pdfTextFloatPtrEqual 比较两个浮点指针是否在容差内等价
// 入参: a 首指针, b 次指针
// 返回: bool 是否等价
func pdfTextFloatPtrEqual(a, b *float64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return math.Abs(*a-*b) <= 1e-6
}

// pdfSameSolidOFDColor 判断两个OFD颜色是否为完全等价且完全不透明的纯色
// 入参: a 首颜色, b 次颜色
// 返回: bool 是否等价纯色
func pdfSameSolidOFDColor(a, b *FillColor) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.AxialShd != nil || b.AxialShd != nil || a.RadialShd != nil || b.RadialShd != nil || a.GouraudShd != nil || b.GouraudShd != nil || a.LaGouraudShd != nil || b.LaGouraudShd != nil || a.Pattern != nil || b.Pattern != nil {
		return false
	}
	if a.Alpha != nil && *a.Alpha != 255 || b.Alpha != nil && *b.Alpha != 255 {
		return false
	}
	return a.ColorSpace == b.ColorSpace && a.Value == b.Value
}

// pdfTextStylesMatch 校验两个TextObject在字体、字号、语义名称、颜色、描边、不透明度及阅读方向上是否完全一致
// 入参: a 首文字对象, b 次文字对象
// 返回: bool 是否满足同样式合并前提
func pdfTextStylesMatch(a, b *TextObject) bool {
	if a.Font == "" || a.Font != b.Font || a.Name != b.Name || a.Size <= 0 || math.Abs(a.Size-b.Size) > 1e-6 || a.Weight != b.Weight || a.Italic != b.Italic || math.Abs(a.HScale-b.HScale) > 1e-6 {
		return false
	}
	if a.ReadDirection != 0 || b.ReadDirection != 0 || a.CharDirection != 0 || b.CharDirection != 0 || a.DrawParam != b.DrawParam {
		return false
	}
	if len(a.Actions) != 0 || len(b.Actions) != 0 {
		return false
	}
	if a.Alpha != nil && *a.Alpha != 255 || b.Alpha != nil && *b.Alpha != 255 {
		return false
	}
	if !pdfTextBoolEqual(a.Fill, b.Fill, true) || !pdfTextBoolEqual(a.Stroke, b.Stroke, false) || !pdfTextBoolEqual(a.Visible, b.Visible, true) {
		return false
	}
	if !pdfSameSolidOFDColor(a.FillColor, b.FillColor) {
		return false
	}
	if b.Stroke != nil && *b.Stroke {
		if !pdfSameSolidOFDColor((*FillColor)(a.StrokeColor), (*FillColor)(b.StrokeColor)) {
			return false
		}
		if math.Abs(a.LineWidth-b.LineWidth) > 1e-6 || a.LineWidthSet != b.LineWidthSet || a.Cap != b.Cap || a.Join != b.Join || math.Abs(a.MiterLimit-b.MiterLimit) > 1e-6 || a.DashPattern != b.DashPattern || !pdfTextFloatPtrEqual(a.DashOffset, b.DashOffset) {
			return false
		}
	}
	return true
}

// pdfIsKerningLeadRune 判断字符是否为西文常见宽字头或斜边悬垂字偶距引导字符
// 入参: r Unicode码点
// 返回: bool 是否为字偶距引导字符
func pdfIsKerningLeadRune(r rune) bool {
	switch r {
	case 'W', 'T', 'V', 'Y', 'F', 'P', 'K', 'A', 'L', 'r', 'f':
		return true
	}
	return false
}

// pdfIsKerningPair 判断相邻文字段首尾是否构成西文字偶距紧排对，避免词内被误拆断
// 入参: prevText 前段文本, nextText 后段文本
// 返回: bool 是否构成西文字偶距紧排对
func pdfIsKerningPair(prevText, nextText string) bool {
	prevLast, _ := utf8.DecodeLastRuneInString(prevText)
	nextFirst, _ := utf8.DecodeRuneInString(nextText)
	if !pdfIsKerningLeadRune(prevLast) {
		return false
	}
	return unicode.IsLetter(nextFirst) || nextFirst == '.' || nextFirst == ',' || nextFirst == '-' || nextFirst == '\''
}

// reverseCmap 惰性返回内嵌字体的确定性GID到Unicode反向映射表
// 返回: map[uint16]rune GID到Unicode反向映射
func (f *pdfImportedFont) reverseCmap() map[uint16]rune {
	if f == nil {
		return nil
	}
	f.revOnce.Do(func() {
		if f.resource != nil && len(f.resource.Data) != 0 {
			if cached, ok := pdfExternalCIDCmapCache.get(f.checksum); ok {
				f.revCmap = cached
			} else {
				f.revCmap = pdfParseExternalCIDCmap(f.resource.Data)
				pdfExternalCIDCmapCache.put(f.checksum, f.revCmap)
			}
		}
	})
	return f.revCmap
}

// cachedGlyphOutline 按字形编号与毫米字号复用只读字形轮廓，控制缓存容量上限
// 入参: outline 轮廓提供方, gid 字形编号, size 毫米字号
// 返回: GeometryPath 字形轮廓, error 提取错误
func (f *pdfImportedFont) cachedGlyphOutline(outline FontOutlines, gid uint16, size float64) (GeometryPath, error) {
	if f == nil {
		return outline.GlyphOutline(gid, size)
	}
	key := pdfGlyphOutlineKey{gid: gid, size: math.Float64bits(size)}
	f.outlinesMu.Lock()
	if cached, ok := f.glyphOutlines[key]; ok {
		f.outlinesMu.Unlock()
		return cached, nil
	}
	f.outlinesMu.Unlock()
	path, err := outline.GlyphOutline(gid, size)
	if err != nil {
		return nil, err
	}
	f.outlinesMu.Lock()
	if f.glyphOutlines == nil {
		f.glyphOutlines = make(map[pdfGlyphOutlineKey]GeometryPath)
	}
	if len(f.glyphOutlines) < 2048 {
		f.glyphOutlines[key] = path
	}
	f.outlinesMu.Unlock()
	return path, nil
}

// get 查询缓存映射表
// 入参: key 字体字节摘要
// 返回: V 缓存值, bool 是否命中
func (c *pdfBoundedTableCache[V]) get(key [32]byte) (V, bool) {
	c.mu.RLock()
	v, ok := c.items[key]
	c.mu.RUnlock()
	return v, ok
}

// put 写入只读映射表，达到容量上限时重置以维持有界内存
// 入参: key 字体字节摘要, value 只读映射表
func (c *pdfBoundedTableCache[V]) put(key [32]byte, value V) {
	c.mu.Lock()
	if c.items == nil || len(c.items) >= c.limit {
		c.items = make(map[[32]byte]V)
	}
	c.items[key] = value
	c.mu.Unlock()
}

// verticalMap 仅在竖排文本需要时惰性解析并按字体摘要缓存GSUB竖排替换表
// 返回: map[uint16]uint16 竖排替换表
func (e *pdfSharedExternalFontEntry) verticalMap() map[uint16]uint16 {
	if e == nil || e.missing {
		return nil
	}
	e.vertOnce.Do(func() {
		if len(e.data) == 0 {
			return
		}
		if cached, ok := pdfGSUBVertCache.get(e.digest); ok {
			e.vert = cached
		} else {
			e.vert = pdfParseGSUBVertical(e.data)
			pdfGSUBVertCache.put(e.digest, e.vert)
		}
		e.data = nil
	})
	return e.vert
}

// cachedGlyphOutline 按字形编号与毫米字号复用外部字体的只读字形轮廓
// 入参: outline 轮廓提供方, gid 字形编号, size 毫米字号
// 返回: GeometryPath 字形轮廓, error 提取错误
func (e *pdfSharedExternalFontEntry) cachedGlyphOutline(outline FontOutlines, gid uint16, size float64) (GeometryPath, error) {
	if e == nil {
		return outline.GlyphOutline(gid, size)
	}
	key := pdfGlyphOutlineKey{gid: gid, size: math.Float64bits(size)}
	e.outlinesMu.Lock()
	if cached, ok := e.glyphOutlines[key]; ok {
		e.outlinesMu.Unlock()
		return cached, nil
	}
	e.outlinesMu.Unlock()
	path, err := outline.GlyphOutline(gid, size)
	if err != nil {
		return nil, err
	}
	e.outlinesMu.Lock()
	if e.glyphOutlines == nil {
		e.glyphOutlines = make(map[pdfGlyphOutlineKey]GeometryPath)
	}
	if len(e.glyphOutlines) < 2048 {
		e.glyphOutlines[key] = path
	}
	e.outlinesMu.Unlock()
	return path, nil
}

// acquireExternal 获取或占位指定规范特征的外部字体解析条目
// 入参: key 规范化外部字体特征键
// 返回: *pdfSharedExternalFontEntry 共享条目, bool 是否由当前调用方负责解析
func (c *pdfSharedFontCache) acquireExternal(key pdfExternalFontKey) (*pdfSharedExternalFontEntry, bool) {
	c.extMu.Lock()
	if c.external == nil {
		c.external = make(map[pdfExternalFontKey]*pdfSharedExternalFontEntry)
	}
	if entry, ok := c.external[key]; ok {
		c.extMu.Unlock()
		return entry, false
	}
	entry := &pdfSharedExternalFontEntry{done: make(chan struct{})}
	c.external[key] = entry
	c.extMu.Unlock()
	return entry, true
}

// finishExternal 完成共享外部字体条目解析并唤醒等待方
// 入参: entry 占位条目, metrics 字体度量, data 原始字体字节供竖排惰性解析, digest 字体摘要, gidToRune 反向字形映射, missing 是否缺失
func (c *pdfSharedFontCache) finishExternal(entry *pdfSharedExternalFontEntry, metrics FontMetrics, data []byte, digest [32]byte, gidToRune map[uint16]rune, missing bool) {
	entry.metrics = metrics
	entry.data = data
	entry.digest = digest
	entry.gidToRune = gidToRune
	entry.missing = missing
	close(entry.done)
}

// span 查找最外层替换区段，相邻区段即使原文相同也分别保留
// 入参: text 替换文本
// 返回: *pdfTextReplacement 区段状态，未声明时为空
func (r *pdfTextReplacements) span(text *pdfgo.ReplacementText) *pdfTextReplacement {
	if text == nil {
		return nil
	}
	if r.spans == nil {
		r.spans = make(map[*pdfgo.ReplacementText]*pdfTextReplacement)
	}
	first := text
	for text.Parent != nil && r.spans[text] == nil {
		text = text.Parent
	}
	span := r.spans[text]
	if span == nil {
		span = &pdfTextReplacement{text: text}
		r.spans[text] = span
		r.order = append(r.order, span)
	}
	for first != text {
		r.spans[first] = span
		first = first.Parent
	}
	return span
}

// block 标记无法仅用字符与字形变换表达的区段
// 入参: text 替换文本
func (r *pdfTextReplacements) block(text *pdfgo.ReplacementText) {
	if span := r.span(text); span != nil {
		span.blocked = true
	}
}

// markedContent 处理结构区段、可选内容及替换文本属性
// 入参: mark 内容标记
// 返回: error 未支持的语义错误
func (r *pdfTextReplacements) markedContent(mark pdfgo.MarkedContentMark) error {
	if mark.Operator == "EMC" {
		return nil
	}
	if r.importer.structureBindings != nil {
		if err := r.importer.prepareSourceStructure(r.importer.ctx, mark.Reader); err != nil {
			return err
		}
		r.importer.structureBindings.observe(r.importer.ctx, mark.Sequence)
		if mark.Sequence != nil && r.importer.structureBindings.marked != nil {
			key, ok, err := pdfStructureContentKey(mark.Sequence)
			if err != nil {
				return err
			}
			if ok && r.importer.structureBindings.marked[key] {
				return nil
			}
		}
	}
	if mark.Tag == "OC" {
		kind, err := mark.Reader.Resolve(mark.Properties["Type"])
		if err != nil {
			return err
		}
		if kind == pdfgo.Name("OCG") || kind == pdfgo.Name("OCMD") {
			return nil
		}
	}
	if r.widget && mark.Tag == "Tx" && len(mark.Properties) == 0 {
		return nil
	}
	if mark.Replacement != nil && len(mark.Properties) == 1 {
		return nil
	}
	if mark.Tag == "Artifact" && r.importer.warning != nil {
		if _, ok := pdfgo.ParseArtifact(mark.Sequence); ok {
			return nil
		}
	}
	if r.importer.warning == nil {
		return &pdfgo.UnsupportedError{Feature: "marked content requiring semantic preservation"}
	}
	r.importer.warning(pdfgo.Diagnostic{Offset: mark.Offset, Message: "marked content " + string(mark.Tag) + " not preserved"})
	return nil
}

// apply 合并可等价表示的替换区段及相邻显式空串连字，原文相同但样式不同的区段保留原图元
// 入参: nodes 原始图元
// 返回: []pdfCompositeNode 转换图元, error 取消或语义转换错误
func (r *pdfTextReplacements) apply(nodes []pdfCompositeNode) ([]pdfCompositeNode, error) {
	if len(r.order) != 0 {
		if err := r.count(nodes, false, r.importer.compositeSpace); err != nil {
			return nil, err
		}
		for _, span := range r.order {
			span.identity = !span.blocked && span.count > 0 && span.matched == len(span.text.Text)
		}
		var err error
		nodes, err = r.merge(nodes)
		if err != nil {
			return nil, err
		}
		for _, span := range r.order {
			if span.applied || span.identity || !span.blocked && span.count == 0 && span.text.Text == "" {
				continue
			}
			if r.importer.warning == nil {
				return nil, &pdfgo.UnsupportedError{Feature: "ActualText span without equivalent OFD glyph mapping"}
			}
			r.importer.warning(pdfgo.Diagnostic{Offset: span.offset, Message: "PDF ActualText span not preserved; original appearance retained"})
		}
		r.clear(nodes)
	}
	return r.mergeEmptyLigatures(nodes)
}

// isGlyphExplicitEmpty 判断PDF字形在ToUnicode映射中是否显式映射为空串，兼容pdfgo延迟解析ToUnicode的零分配快路径
// 入参: font 源PDF字体, glyph 待检查字形
// 返回: bool 是否为显式空串映射
func (p *pdfImporter) isGlyphExplicitEmpty(font *pdfgo.Font, glyph pdfgo.Glyph) bool {
	if glyph.Text != "" || glyph.Name == ".notdef" || font == nil {
		return false
	}
	if len(font.Unicode) > 0 {
		return pdfGlyphExplicitEmpty(font, glyph)
	}
	if font.Dictionary == nil || font.Dictionary["ToUnicode"] == nil || p == nil || p.reader == nil {
		return false
	}
	emptySet, cached := p.fontEmptyUnicode[font]
	if !cached {
		if p.fontEmptyUnicode == nil {
			p.fontEmptyUnicode = make(map[*pdfgo.Font]map[uint64]struct{}, 8)
		}
		if resolved, err := p.reader.Resolve(font.Dictionary["ToUnicode"]); err == nil {
			if stream, ok := resolved.(*pdfgo.Stream); ok && stream != nil && len(stream.Data) > 0 {
				if parsed, pErr := pdfgo.ParseUnicodeMapContext(p.ctx, stream.Data); pErr == nil {
					for k, v := range parsed {
						if v != "" || len(k) == 0 || len(k) > 4 {
							continue
						}
						var code uint32
						for i := range len(k) {
							code = code<<8 | uint32(k[i])
						}
						if emptySet == nil {
							emptySet = make(map[uint64]struct{}, 8)
						}
						emptySet[uint64(len(k))<<32|uint64(code)] = struct{}{}
					}
				}
			}
		}
		p.fontEmptyUnicode[font] = emptySet
	}
	if len(emptySet) == 0 {
		return false
	}
	code := glyph.Code
	if font.Subtype == "Type0" || code > 0xff {
		if code <= 0xffff {
			if _, ok := emptySet[2<<32|uint64(code)]; ok {
				return true
			}
		} else {
			if code <= 0xffffff {
				if _, ok := emptySet[3<<32|uint64(code)]; ok {
					return true
				}
			}
			if _, ok := emptySet[4<<32|uint64(code)]; ok {
				return true
			}
		}
	}
	if code <= 0xff {
		if _, ok := emptySet[1<<32|uint64(code)]; ok {
			return true
		}
	}
	return false
}

// mergeEmptyLigatures 将同对象同样式的显式空串连字图元并入相邻含文本文字图元，消除占位符污染
// 入参: nodes 同层图元列表
// 返回: []pdfCompositeNode 合并后的图元列表, error 取消错误
func (r *pdfTextReplacements) mergeEmptyLigatures(nodes []pdfCompositeNode) ([]pdfCompositeNode, error) {
	if len(nodes) == 0 {
		return nodes, nil
	}
	result := nodes[:0]
	for i := 0; i < len(nodes); {
		if err := r.importer.ctx.Err(); err != nil {
			return nil, err
		}
		node := nodes[i]
		var err error
		node.children, err = r.mergeEmptyLigatures(node.children)
		if err != nil {
			return nil, err
		}
		if node.text == nil || len(node.forms) != 0 || node.text.Font == nil || len(node.text.Font.Program) == 0 || (len(node.text.Font.Unicode) == 0 && (node.text.Font.Dictionary == nil || node.text.Font.Dictionary["ToUnicode"] == nil)) {
			result = append(result, node)
			i++
			continue
		}
		end := i + 1
		for end < len(nodes) && len(nodes[end].forms) == 0 && pdfCanMergeEmptyLigature(node.text, nodes[end].text) {
			end++
		}
		if end-i > 1 {
			hasEmpty, hasText := false, false
			for k := i; k < end; k++ {
				for _, g := range nodes[k].text.Glyphs {
					if r.importer.isGlyphExplicitEmpty(nodes[k].text.Font, g) {
						hasEmpty = true
					} else if g.Text != "" {
						hasText = true
					}
				}
			}
			if hasEmpty && hasText {
				marks := make([]*pdfgo.TextMark, 0, end-i)
				for k := i; k < end; k++ {
					marks = append(marks, nodes[k].text)
				}
				if merged, ok := codecpdf.MergeReplacement(marks, nil); ok {
					node.text = merged
					result = append(result, node)
					i = end
					continue
				}
			}
		}
		result = append(result, node)
		i++
	}
	clear(nodes[len(result):])
	return result, nil
}

// count 统计区段文字并逐字核对原文，排除需要组级合成的内容
// 入参: nodes 图元, blocked 上层组是否阻止直接转换, space 当前继承的混合色彩空间
// 返回: error 取消错误
func (r *pdfTextReplacements) count(nodes []pdfCompositeNode, blocked bool, space *pdfgo.ColorSpace) error {
	for _, node := range nodes {
		if err := r.importer.ctx.Err(); err != nil {
			return err
		}
		if node.text != nil {
			if span := r.span(node.text.Replacement); span != nil {
				span.count++
				span.blocked = span.blocked || blocked
				for i, glyph := range node.text.Glyphs {
					if span.matched < 0 {
						break
					}
					if i%256 == 0 {
						if err := r.importer.ctx.Err(); err != nil {
							return err
						}
					}
					if glyph.Text == "" || !strings.HasPrefix(span.text.Text[span.matched:], glyph.Text) {
						span.matched = -1
						break
					}
					span.matched += len(glyph.Text)
				}
			}
		}
		childSpace := space
		childBlocked := blocked
		if group := node.group; group != nil && node.textObject == nil {
			if group.ColorSpace != nil {
				childSpace = group.ColorSpace
			}
			opaque, err := r.importer.opaque(node, childSpace)
			if err := r.importer.ctx.Err(); err != nil {
				return err
			}
			childBlocked = childBlocked || !opaque || err != nil || childSpace != nil && !childSpace.SRGBEquivalent()
		}
		if err := r.count(node.children, childBlocked, childSpace); err != nil {
			return err
		}
	}
	return nil
}

// merge 合并同层连续图元，保留原始绘制顺序、字形坐标与合法表单复用区间
// 入参: nodes 图元
// 返回: []pdfCompositeNode 合并结果, error 取消错误
func (r *pdfTextReplacements) merge(nodes []pdfCompositeNode) ([]pdfCompositeNode, error) {
	type formRange struct {
		start int
		end   int
		mark  *pdfgo.FormMark
	}
	origLen := len(nodes)
	var origForms []formRange
	for idx := range nodes {
		for _, sp := range nodes[idx].forms {
			if sp.count > 0 && idx+sp.count <= origLen {
				origForms = append(origForms, formRange{start: idx, end: idx + sp.count, mark: sp.mark})
			}
		}
	}
	var oldToNew []int
	if len(origForms) != 0 {
		oldToNew = make([]int, origLen)
	}
	result := nodes[:0]
	for i := 0; i < len(nodes); {
		if err := r.importer.ctx.Err(); err != nil {
			return nil, err
		}
		node := nodes[i]
		var err error
		node.children, err = r.merge(node.children)
		if err != nil {
			return nil, err
		}
		end := i + 1
		combined := false
		first := node.text
		if first == nil && node.textObject != nil && len(node.children) != 0 {
			first = node.children[0].text
		}
		if first != nil {
			if span := r.span(first.Replacement); span != nil && !span.applied && !span.blocked && span.text.Text != "" && !(span.identity && span.count == 1) {
				var marks []*pdfgo.TextMark
				for end = i; end < len(nodes); end++ {
					current := nodes[end]
					children := current.children
					if current.text != nil {
						children = nodes[end : end+1]
					} else if current.textObject == nil {
						break
					}
					valid := len(children) != 0
					for _, child := range children {
						if child.text == nil || r.span(child.text.Replacement) != span {
							valid = false
							break
						}
					}
					if !valid {
						break
					}
					for _, child := range children {
						marks = append(marks, child.text)
					}
				}
				end = max(end, i+1)
				if len(marks) == span.count {
					if mark, ok := codecpdf.MergeReplacement(marks, span.text); ok {
						var origins pdfOriginSet
						for _, source := range marks {
							if err := r.importer.ctx.Err(); err != nil {
								return nil, err
							}
							origin := r.importer.textOrigin(*source)
							origins.add(origin.sequence)
							for _, sequence := range origin.related {
								origins.add(sequence)
							}
						}
						if len(origins.origin.related) != 0 {
							if r.importer.textOrigins == nil {
								r.importer.textOrigins = make(map[*pdfgo.ReplacementText]pdfObjectOrigin)
							}
							r.importer.textOrigins[span.text] = origins.origin
						}
						if node.text != nil {
							node.text = mark
						} else {
							node.children = []pdfCompositeNode{{text: mark}}
						}
						span.applied = true
						combined = true
					}
				}
			}
		}
		newIdx := len(result)
		result = append(result, node)
		if oldToNew != nil {
			if combined {
				for k := i; k < end; k++ {
					oldToNew[k] = newIdx
				}
			} else {
				oldToNew[i] = newIdx
			}
		}
		if !combined {
			for k := i + 1; k < end; k++ {
				if oldToNew != nil {
					oldToNew[k] = len(result)
				}
				result = append(result, nodes[k])
			}
		}
		i = end
	}
	if len(origForms) != 0 && len(result) != origLen {
		for k := range result {
			result[k].forms = nil
		}
		for _, fr := range origForms {
			if fr.start > 0 && oldToNew[fr.start] == oldToNew[fr.start-1] {
				continue
			}
			if fr.end < origLen && oldToNew[fr.end] == oldToNew[fr.end-1] {
				continue
			}
			newStart := oldToNew[fr.start]
			newEnd := oldToNew[fr.end-1] + 1
			if newEnd > newStart {
				result[newStart].forms = append(result[newStart].forms, pdfFormSpan{mark: fr.mark, count: newEnd - newStart})
			}
		}
	}
	clear(nodes[len(result):])
	return result, nil
}

// clear 清除无需替换及未转换的区段引用，防止局部绘制重复使用整段原文
// 入参: nodes 图元
func (r *pdfTextReplacements) clear(nodes []pdfCompositeNode) {
	for _, node := range nodes {
		if node.text != nil {
			if span := r.span(node.text.Replacement); span != nil && !span.applied {
				node.text.Replacement = nil
			}
		}
		r.clear(node.children)
	}
}

// lookupExternalFont 按资源标识在当前及父级编辑器中定位非内嵌字体定义
// 入参: id 字体资源标识
// 返回: *Font 外部字体定义，未找到返回nil
func (p *pdfImporter) lookupExternalFont(id string) *Font {
	if external, ok := p.externalFonts[id]; ok {
		return external
	}
	if p.editor != nil {
		for _, resource := range p.editor.resources {
			if resource.font != nil && resource.font.ID == id {
				if p.externalFonts == nil {
					p.externalFonts = make(map[string]*Font)
				}
				p.externalFonts[id] = resource.font
				return resource.font
			}
		}
	}
	for _, owner := range p.resourceOwners {
		for _, resource := range owner.resources {
			if resource.font != nil && resource.font.ID == id {
				if p.externalFonts == nil {
					p.externalFonts = make(map[string]*Font)
				}
				p.externalFonts[id] = resource.font
				return resource.font
			}
		}
	}
	return nil
}

// resolveExternalFontEntry 按规范字体特征解析并跨导入上下文共享外部字体度量与映射表
// 入参: external 外部字体定义, exact 是否要求精确同名匹配
// 返回: *pdfSharedExternalFontEntry 解析结果条目
func (p *pdfImporter) resolveExternalFontEntry(external *Font, exact bool) *pdfSharedExternalFontEntry {
	if external == nil || p.editor == nil || p.editor.backends.Fonts == nil {
		return &pdfSharedExternalFontEntry{missing: true}
	}
	key := pdfExternalFontKey{
		fontName:   strings.TrimSpace(external.FontName),
		familyName: strings.TrimSpace(external.FamilyName),
		charset:    strings.TrimSpace(external.Charset),
		bold:       external.Bold,
		italic:     external.Italic,
		exact:      exact,
	}
	if key.familyName == "" {
		key.familyName = key.fontName
	}
	useShared := p.sharedFonts != nil && canShareImportedFont(p.editor.backends)
	var sharedEntry *pdfSharedExternalFontEntry
	sharedOwner := false
	if useShared {
		sharedEntry, sharedOwner = p.sharedFonts.acquireExternal(key)
		if !sharedOwner {
			if p.ctx != nil {
				select {
				case <-sharedEntry.done:
					return sharedEntry
				case <-p.ctx.Done():
					return &pdfSharedExternalFontEntry{missing: true}
				}
			}
			<-sharedEntry.done
			return sharedEntry
		}
	}
	finished := false
	defer func() {
		if sharedOwner && !finished {
			p.sharedFonts.finishExternal(sharedEntry, nil, nil, [32]byte{}, nil, true)
		}
	}()
	finish := func(metrics FontMetrics, data []byte, digest [32]byte, gidToRune map[uint16]rune, missing bool) *pdfSharedExternalFontEntry {
		if sharedOwner {
			finished = true
			p.sharedFonts.finishExternal(sharedEntry, metrics, data, digest, gidToRune, missing)
			return sharedEntry
		}
		return &pdfSharedExternalFontEntry{metrics: metrics, data: data, digest: digest, gidToRune: gidToRune, missing: missing}
	}
	resolveID := external.ID
	if resolveID == "" {
		resolveID = "ext"
	}
	reader := &Reader{doc: &Document{}, fontResourcesRead: true, fontCache: map[string]*Font{resolveID: external}}
	resolved, err := p.editor.newRenderer(reader).ResolveFont(resolveID, exact)
	if err != nil || len(resolved.Data) == 0 {
		return finish(nil, nil, [32]byte{}, nil, true)
	}
	digest := resolved.digest
	if digest == ([32]byte{}) {
		digest = sha256.Sum256(resolved.Data)
	}
	metrics, err := openFontWithDigest(p.editor.backends.Fonts, resolved.Data, digest, true)
	if err != nil {
		return finish(nil, nil, [32]byte{}, nil, true)
	}
	var vertData []byte
	var gidToRune map[uint16]rune
	if exact {
		if cached, ok := pdfExternalCIDCmapCache.get(digest); ok {
			gidToRune = cached
		} else {
			gidToRune = pdfParseExternalCIDCmap(resolved.Data)
			pdfExternalCIDCmapCache.put(digest, gidToRune)
		}
	} else {
		vertData = resolved.Data
	}
	return finish(metrics, vertData, digest, gidToRune, false)
}

// fallbackExternalFontByPDF 按PDF源字体特征解析外部字体条目，无需向编辑器注册临时资源
// 入参: font 源PDF字体, exact 是否精确同名匹配
// 返回: *pdfSharedExternalFontEntry 共享外部字体条目, *Font 规范化外部字体定义, error 描述符错误
func (p *pdfImporter) fallbackExternalFontByPDF(font *pdfgo.Font, exact bool) (*pdfSharedExternalFontEntry, *Font, error) {
	if font == nil {
		return nil, nil, nil
	}
	if id := p.fontIDs[font]; id != "" {
		if external := p.lookupExternalFont(id); external != nil {
			return p.resolveExternalFontEntry(external, exact), external, nil
		}
	}
	family, bold, italic, err := p.externalFontDescriptor(font)
	if err != nil {
		return nil, nil, err
	}
	name := strings.TrimSpace(font.Name)
	if name == "" {
		return nil, nil, nil
	}
	family = strings.TrimSpace(family)
	if family == "" {
		family = name
	}
	external := &Font{ID: "ext", FontName: name, FamilyName: family, Bold: bold, Italic: italic}
	return p.resolveExternalFontEntry(external, exact), external, nil
}

// fallbackExternalFontMetrics 仅解析非内嵌字体系统回退度量，横排文本不触发GSUB竖排表解析
// 入参: id 字体资源标识
// 返回: FontMetrics 回退字体度量
func (p *pdfImporter) fallbackExternalFontMetrics(id string) FontMetrics {
	if p.editor == nil || p.editor.backends.Fonts == nil {
		return nil
	}
	cacheKey := "\x00fb:" + id
	if cached := p.editor.fontMetrics[cacheKey]; cached != nil {
		return cached
	}
	external := p.lookupExternalFont(id)
	if external == nil {
		return nil
	}
	entry := p.resolveExternalFontEntry(external, false)
	if entry == nil || entry.missing || entry.metrics == nil {
		return nil
	}
	if p.editor.fontMetrics == nil {
		p.editor.fontMetrics = make(map[string]FontMetrics)
	}
	p.editor.fontMetrics[cacheKey] = entry.metrics
	return entry.metrics
}

// fallbackExternalFont 解析非内嵌字体实际渲染所用的系统回退字体度量及惰性竖排替换映射
// 入参: id 字体资源标识
// 返回: FontMetrics 回退字体度量, map[uint16]uint16 竖排替换表
func (p *pdfImporter) fallbackExternalFont(id string) (FontMetrics, map[uint16]uint16) {
	if p.editor == nil || p.editor.backends.Fonts == nil {
		return nil, nil
	}
	cacheKey := "\x00fb:" + id
	if cached := p.editor.fontMetrics[cacheKey]; cached != nil {
		if holder, ok := p.editor.fontMetrics[cacheKey+":v"].(pdfFallbackVertHolder); ok {
			return cached, holder.vert
		}
	}
	external := p.lookupExternalFont(id)
	if external == nil {
		return nil, nil
	}
	entry := p.resolveExternalFontEntry(external, false)
	if entry == nil || entry.missing || entry.metrics == nil {
		return nil, nil
	}
	vert := entry.verticalMap()
	if p.editor.fontMetrics == nil {
		p.editor.fontMetrics = make(map[string]FontMetrics)
	}
	p.editor.fontMetrics[cacheKey] = entry.metrics
	p.editor.fontMetrics[cacheKey+":v"] = pdfFallbackVertHolder{vert: vert}
	return entry.metrics, vert
}

// cachedGlyphBounds 跨工作协程并发安全缓存单位字号字形设计包围盒
// 入参: provider 字形边界接口, metrics 字体度量, gid 字形编号, size 毫米字号
// 返回: Box 缩放后字形包围盒, error 轮廓错误
func (f *pdfImportedFont) cachedGlyphBounds(provider FontGlyphBounds, metrics FontMetrics, gid uint16, size float64) (Box, error) {
	if f == nil || metrics == nil || metrics.UnitsPerEm() <= 0 || size <= 0 {
		return provider.GlyphBounds(gid, size)
	}
	if sfnt, ok := asSFNTFontMetrics(metrics); ok && sfnt.SFNT != nil {
		if cached, hit := sfnt.cachedGlyphBounds(gid, size); hit {
			return cached, nil
		}
	}
	f.boundsMu.RLock()
	cached, ok := f.glyphUnitBounds[gid]
	f.boundsMu.RUnlock()
	if ok {
		if cached.err != nil {
			return Box{}, cached.err
		}
		if cached.unitBox == (Box{}) {
			return Box{}, nil
		}
		scale := size / cached.upem
		return Box{X: cached.unitBox.X * scale, Y: cached.unitBox.Y * scale, W: cached.unitBox.W * scale, H: cached.unitBox.H * scale}, nil
	}
	upem := float64(metrics.UnitsPerEm())
	unitBox, err := provider.GlyphBounds(gid, upem)
	f.boundsMu.Lock()
	if f.glyphUnitBounds == nil {
		f.glyphUnitBounds = make(map[uint16]pdfCachedGlyphBounds, 64)
	}
	f.glyphUnitBounds[gid] = pdfCachedGlyphBounds{unitBox: unitBox, upem: upem, err: err}
	f.boundsMu.Unlock()
	if err != nil || unitBox == (Box{}) {
		return Box{}, err
	}
	scale := size / upem
	return Box{X: unitBox.X * scale, Y: unitBox.Y * scale, W: unitBox.W * scale, H: unitBox.H * scale}, nil
}

// cachedGlyphWarning 跨工作协程并发安全缓存字形Hinting诊断结果，消除多核重复诊断开销
// 入参: diag 字形诊断接口, gid 字形编号
// 返回: error 诊断错误，无告警时为nil
func (f *pdfImportedFont) cachedGlyphWarning(diag FontGlyphDiagnostics, gid uint16) error {
	if f == nil {
		return diag.GlyphWarning(gid)
	}
	f.warnMu.RLock()
	err, ok := f.glyphWarnings[gid]
	f.warnMu.RUnlock()
	if ok {
		return err
	}
	err = diag.GlyphWarning(gid)
	f.warnMu.Lock()
	if f.glyphWarnings == nil {
		f.glyphWarnings = make(map[uint16]error, 64)
	}
	f.glyphWarnings[gid] = err
	f.warnMu.Unlock()
	return err
}

// detectMicroOffsetDuplicate 通过页级量化Y行分桶索引判断当前文本绘制是否为前序文本的极微偏移模拟粗体或阴影叠加遍
// 入参: mark 文本图元, m 毫米变换矩阵, fill 是否填充, stroke 是否描边
// 返回: pdfRecentTextRecord 当前记录, bool 是否命中极微偏移叠加
func (p *pdfImporter) detectMicroOffsetDuplicate(mark pdfgo.TextMark, m pdfgo.Matrix, fill, stroke bool) (pdfRecentTextRecord, bool) {
	if (!fill && !stroke) || mark.Clip != nil || mark.Replacement != nil || len(mark.Glyphs) == 0 || len(mark.Positions) != len(mark.Glyphs) {
		return pdfRecentTextRecord{}, false
	}
	plain := pdfExtractPlainText(mark.Glyphs)
	if plain == "" {
		return pdfRecentTextRecord{}, false
	}
	const unit = 25.4 / 72
	effSize := math.Abs(mark.Size*unit) * math.Hypot(m[2], m[3])
	if effSize <= 0 || math.IsNaN(effSize) || math.IsInf(effSize, 0) {
		return pdfRecentTextRecord{}, false
	}
	tm := p.matrix.Mul(mark.Matrix)
	first := tm.Apply(mark.Positions[0])
	last := tm.Apply(mark.Positions[len(mark.Positions)-1])
	origin := p.textOrigin(mark)
	rec := pdfRecentTextRecord{
		text:      plain,
		effSize:   effSize,
		m0:        m[0],
		m1:        m[1],
		m2:        m[2],
		m3:        m[3],
		first:     first,
		last:      last,
		clips:     mark.Style.Clips,
		origin:    origin,
		matched:   -1,
		fill:      fill,
		stroke:    stroke,
		solidFill: fill && !mark.Style.Fill.None && pdfSolidPaint(mark.Style.Fill),
		fillRGB:   mark.Style.Fill.RGB,
		fillAlpha: mark.Style.Fill.Alpha,
	}
	if len(p.recentTexts) == 0 {
		return rec, false
	}
	maxOffset := 0.08 * effSize
	matchCandidate := func(idx int) (float64, bool) {
		prev := &p.recentTexts[idx]
		if math.Abs(first.Y-prev.first.Y) >= maxOffset || math.Abs(first.X-prev.first.X) >= maxOffset {
			return 0, false
		}
		if prev.text != plain {
			return 0, false
		}
		if !sameClipChain(prev.clips, mark.Style.Clips) || !prev.origin.equal(origin) {
			return 0, false
		}
		if math.Abs(effSize-prev.effSize) > 0.02*math.Max(effSize, prev.effSize) {
			return 0, false
		}
		if math.Abs(m[0]-prev.m0) > 1e-3*math.Max(1, math.Abs(prev.m0)) ||
			math.Abs(m[1]-prev.m1) > 1e-3*math.Max(1, math.Abs(prev.m1)) ||
			math.Abs(m[2]-prev.m2) > 1e-3*math.Max(1, math.Abs(prev.m2)) ||
			math.Abs(m[3]-prev.m3) > 1e-3*math.Max(1, math.Abs(prev.m3)) {
			return 0, false
		}
		d1 := math.Hypot(first.X-prev.first.X, first.Y-prev.first.Y)
		d2 := math.Hypot(last.X-prev.last.X, last.Y-prev.last.Y)
		if d1 < maxOffset && d2 < maxOffset {
			return math.Max(d1, d2), true
		}
		return 0, false
	}
	yMin := int64(math.Floor((first.Y - maxOffset) / pdfMicroOffsetRowBucketMM))
	yMax := int64(math.Floor((first.Y + maxOffset) / pdfMicroOffsetRowBucketMM))
	if len(p.recentTextRows) > 0 && yMax >= yMin && yMax-yMin <= 16 {
		bestIdx := -1
		bestOff := 0.0
		for bucket := yMin; bucket <= yMax; bucket++ {
			ids := p.recentTextRows[bucket]
			for j := len(ids) - 1; j >= 0; j-- {
				idx := ids[j]
				if idx <= bestIdx {
					break
				}
				if off, ok := matchCandidate(idx); ok {
					bestIdx = idx
					bestOff = off
					break
				}
			}
		}
		if bestIdx >= 0 {
			rec.matched = bestIdx
			rec.offset = bestOff
			return rec, true
		}
		return rec, false
	}
	for i := len(p.recentTexts) - 1; i >= 0; i-- {
		if off, ok := matchCandidate(i); ok {
			rec.matched = i
			rec.offset = off
			return rec, true
		}
	}
	return rec, false
}

// skipCompositeDuplicateText 为光栅化透明组或混合模式的伴生文本层接入页级微偏移去重并登记未重复记录
// 入参: mark 原始文本图元, fill 原始填充标志, stroke 原始描边标志
// 返回: bool 是否命中重复应跳过输出
func (p *pdfImporter) skipCompositeDuplicateText(mark pdfgo.TextMark, fill, stroke bool) bool {
	if mark.Font == nil || mark.Font.Subtype == pdfgo.Name("Type3") || mark.Size == 0 || mark.HorizontalScale == 0 {
		return false
	}
	if mark.Size < 0 || mark.HorizontalScale < 0 {
		x, y := math.Copysign(1, mark.Size*mark.HorizontalScale), math.Copysign(1, mark.Size)
		mark.Matrix = mark.Matrix.Mul(pdfgo.Matrix{x, 0, 0, y, 0, 0})
		mark.Size, mark.HorizontalScale = math.Abs(mark.Size), math.Abs(mark.HorizontalScale)
		positions := make([]pdfgo.Point, len(mark.Positions))
		for index, position := range mark.Positions {
			positions[index] = pdfgo.Point{X: position.X * x, Y: position.Y * y}
		}
		mark.Positions = positions
	}
	const unit = 25.4 / 72
	m := p.matrix.Mul(mark.Matrix).Mul(pdfgo.Matrix{1 / unit, 0, 0, -1 / unit, 0, 0})
	rec, dup := p.detectMicroOffsetDuplicate(mark, m, fill, stroke)
	if dup {
		return true
	}
	if rec.text != "" {
		p.recordRecentText(rec)
	}
	return false
}

// canPromoteMicroOffsetFirstPass 检查首次绘制文本之后是否存在可能改变叠放次序的遮挡对象
// 入参: firstIdx 首次绘制对象索引, firstBox 首次绘制对象边界框
// 返回: bool 是否可安全将首次绘制文本切换为矢量轮廓加粗体伴生层
func (p *pdfImporter) canPromoteMicroOffsetFirstPass(firstIdx int, firstBox Box) bool {
	if p.objects == nil || firstIdx < 0 || firstIdx >= p.objects.len() {
		return false
	}
	idx := 0
	for _, part := range p.objects.parts {
		if idx+len(part) <= firstIdx+1 {
			idx += len(part)
			continue
		}
		start := 0
		if firstIdx+1 > idx {
			start = firstIdx + 1 - idx
		}
		for i := start; i < len(part); i++ {
			obj := part[i]
			switch obj.Type {
			case "TextObject":
			case "PathObject":
				if obj.PathObject == nil {
					continue
				}
				pb, pErr := ParseBox(obj.PathObject.Boundary)
				if pErr != nil {
					return false
				}
				if _, empty := pdfIntersectBoxes(firstBox, pb); !empty {
					return false
				}
			default:
				return false
			}
		}
		idx += len(part)
	}
	return true
}

// recordRecentText 将已输出的可见文本写入页级全量记录表与量化Y行分桶索引供极微偏移检测使用
// 入参: rec 文本记录
func (p *pdfImporter) recordRecentText(rec pdfRecentTextRecord) {
	if rec.text == "" {
		return
	}
	idx := len(p.recentTexts)
	p.recentTexts = append(p.recentTexts, rec)
	if p.recentTextRows == nil {
		p.recentTextRows = make(map[int64][]int, 32)
	}
	bucket := int64(math.Floor(rec.first.Y / pdfMicroOffsetRowBucketMM))
	p.recentTextRows[bucket] = append(p.recentTextRows[bucket], idx)
}

// exactExternalCIDFont 解析与非内嵌CID字体精确同名的外部字体及确定性GID到Unicode反向映射
// 入参: id 字体资源标识
// 返回: FontMetrics 精确匹配的外部字体度量, map[uint16]rune GID到Unicode反向映射表
func (p *pdfImporter) exactExternalCIDFont(id string) (FontMetrics, map[uint16]rune) {
	if p.editor == nil || p.editor.backends.Fonts == nil {
		return nil, nil
	}
	cacheKey := "\x00ecid:" + id
	if cached, ok := p.editor.fontMetrics[cacheKey].(pdfExactCIDFontHolder); ok {
		if cached.missing {
			return nil, nil
		}
		return cached.FontMetrics, cached.gidToRune
	}
	storeMissing := func() (FontMetrics, map[uint16]rune) {
		if p.editor.fontMetrics == nil {
			p.editor.fontMetrics = make(map[string]FontMetrics)
		}
		p.editor.fontMetrics[cacheKey] = pdfExactCIDFontHolder{missing: true}
		return nil, nil
	}
	external := p.lookupExternalFont(id)
	if external == nil {
		return storeMissing()
	}
	entry := p.resolveExternalFontEntry(external, true)
	if entry == nil || entry.missing || entry.metrics == nil {
		strippedName := stripPDFCIDFontSuffix(external.FontName)
		strippedFamily := stripPDFCIDFontSuffix(external.FamilyName)
		if (strippedName != "" && strippedName != external.FontName) || (strippedFamily != "" && strippedFamily != external.FamilyName) {
			alt := *external
			if strippedName != "" {
				alt.FontName = strippedName
			}
			if strippedFamily != "" {
				alt.FamilyName = strippedFamily
			} else if strippedName != "" {
				alt.FamilyName = strippedName
			}
			entry = p.resolveExternalFontEntry(&alt, true)
		}
	}
	if entry == nil || entry.missing || entry.metrics == nil {
		return storeMissing()
	}
	if p.editor.fontMetrics == nil {
		p.editor.fontMetrics = make(map[string]FontMetrics)
	}
	p.editor.fontMetrics[cacheKey] = pdfExactCIDFontHolder{FontMetrics: entry.metrics, gidToRune: entry.gidToRune}
	return entry.metrics, entry.gidToRune
}

// warnFontOnce 按消息内容去重发出字体级非阻断告警
// 入参: msg 告警文本
func (p *pdfImporter) warnFontOnce(msg string) {
	if p.warning == nil {
		return
	}
	if p.fontWarnings == nil {
		p.fontWarnings = make(map[string]bool)
	}
	if !p.fontWarnings[msg] {
		p.recordUndoFontWarning(msg)
		p.fontWarnings[msg] = true
		p.warning(pdfgo.Diagnostic{Message: msg})
	}
}

// text 保留字形及逐字基线，外部字体优先复用同名内嵌资源
// 入参: mark PDF文字绘制信息
// 返回: error 错误信息
func (p *pdfImporter) text(mark pdfgo.TextMark) error {
	return p.textRender(mark, 1, false, false, false)
}

// textRender 转换单段PDF文字，支持非内嵌简单字体宽度缩放与竖排字体回退旋转
// 入参: mark PDF文字绘制信息, widthScale 显式Widths水平缩放比例, skipSplit 是否已拆分, forceOutlineFill 是否以矢量轮廓填充, verticalRotateText 是否使用CharDirection旋转
// 返回: error 错误信息
func (p *pdfImporter) textRender(mark pdfgo.TextMark, widthScale float64, skipSplit, forceOutlineFill, verticalRotateText bool) error {
	if mark.Font.Subtype == pdfgo.Name("Type3") && mark.Mode == 3 {
		return nil
	}
	if mark.Style.BlendMode != "" && mark.Style.BlendMode != "Normal" && mark.Style.BlendMode != "Compatible" {
		return &pdfgo.UnsupportedError{Feature: "text blend mode " + string(mark.Style.BlendMode)}
	}
	if mark.Font.Subtype == pdfgo.Name("Type3") {
		visitor := p.visitor()
		for index := range mark.Glyphs {
			if err := p.reader.WalkType3Glyph(p.ctx, mark, index, visitor); err != nil {
				return err
			}
		}
		return p.ctx.Err()
	}
	if mark.Size == 0 || mark.HorizontalScale == 0 {
		return p.degenerateText(mark)
	}
	if mark.Size < 0 || mark.HorizontalScale < 0 {
		x, y := math.Copysign(1, mark.Size*mark.HorizontalScale), math.Copysign(1, mark.Size)
		mark.Matrix = mark.Matrix.Mul(pdfgo.Matrix{x, 0, 0, y, 0, 0})
		mark.Size, mark.HorizontalScale = math.Abs(mark.Size), math.Abs(mark.HorizontalScale)
		positions := make([]pdfgo.Point, len(mark.Positions))
		for index, position := range mark.Positions {
			positions[index] = pdfgo.Point{X: position.X * x, Y: position.Y * y}
		}
		mark.Positions = positions
	}
	var err error
	mark.Style, err = p.maskStyle(mark.Style)
	if err != nil {
		if mark.Clip == nil && p.rasterMaskAllowed(err) {
			mask := mark.Style.SoftMask
			mark.Style.SoftMask = nil
			masked := mark
			return p.rasterGroup(pdfgo.GroupMark{Alpha: 1, SoftMask: mask}, func(v pdfgo.Visitor) error { return v.Text(masked) })
		}
		return err
	}
	paintMode := mark.Mode % 4
	if (paintMode == 0 || paintMode == 2) && mark.Style.FillOverprint && codecpdf.OverprintNeedsSeparation(mark.Style.Fill) || (paintMode == 1 || paintMode == 2) && mark.Style.StrokeOverprint && codecpdf.OverprintNeedsSeparation(mark.Style.Stroke) {
		return &pdfgo.UnsupportedError{Feature: "text color separation overprint"}
	}
	if p.warning != nil && ((paintMode == 0 || paintMode == 2) && p.gradientError(mark.Style.Fill) != nil || (paintMode == 1 || paintMode == 2) && p.gradientError(mark.Style.Stroke) != nil) {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		gradient := mark
		return p.compositeRegion(nil, pdfCompositeNode{text: &gradient}, &pdfgo.ColorSpace{Model: "DeviceRGB"}, false)
	}
	font := mark.Font
	embedded := len(font.Program) != 0
	if embedded && font.ProgramType != "FontFile" && font.ProgramType != "FontFile2" && font.ProgramType != "OpenType" && font.ProgramType != "Type1C" && font.ProgramType != "CIDFontType0C" {
		return &pdfgo.UnsupportedError{Feature: "font program " + string(font.ProgramType)}
	}
	var imported *pdfImportedFont
	reused := false
	if embedded {
		imported, err = p.importedFont(font)
		if err != nil {
			return err
		}
	} else {
		imported = p.embeddedTextFont(font, mark.Glyphs)
		symbol := false
		if imported == nil {
			imported, err = p.symbolFont(font)
			if err != nil {
				return err
			}
			symbol = imported != nil
		}
		if imported != nil {
			reused, embedded = true, true
			mark.Glyphs = slices.Clone(mark.Glyphs)
			for index := range mark.Glyphs {
				glyph := &mark.Glyphs[index]
				if symbol {
					glyph.ID = imported.type1Glyphs[glyph.Name]
				} else {
					char, _ := utf8.DecodeRuneInString(glyph.Text)
					glyph.ID = imported.metrics.GlyphIndex(char)
				}
				glyph.HasID = true
			}
		}
	}
	id := p.fontIDs[font]
	if reused {
		if p.sharedHub != nil {
			id, err = p.registerHubFont(imported.resource, imported.metrics, imported.checksum)
		} else {
			id, err = p.editor.addFontResource(imported.resource, imported.checksum)
			if err == nil {
				p.editor.fontMetrics[id] = imported.metrics
				if p.workerFontChecksums != nil {
					p.workerFontChecksums[id] = imported.checksum
				}
			}
		}
		if err != nil {
			return fmt.Errorf("PDF font %s resource: %w", font.Name, err)
		}
	} else if id == "" {
		var err error
		if embedded {
			if imported.repairLimit != 0 {
				p.addWarning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PDF embedded font lacks trailing side bearings; unused metrics reconstructed from glyph bounds"})
			}
			if p.sharedHub != nil {
				id, err = p.registerHubFont(imported.resource, imported.metrics, imported.checksum)
			} else {
				id, err = p.editor.addFontResource(imported.resource, imported.checksum)
				if err == nil {
					p.editor.fontMetrics[id] = imported.metrics
					if p.workerFontChecksums != nil {
						p.workerFontChecksums[id] = imported.checksum
					}
				}
			}
		} else {
			if font.Recovered {
				if err := p.preservePDFObject(p.ctx, "Font", font.Dictionary); err != nil {
					return err
				}
			}
			family, bold, italic, descErr := p.externalFontDescriptor(font)
			if descErr != nil {
				return descErr
			}
			if p.sharedHub != nil {
				var extFont *Font
				id, extFont, err = p.registerHubExternalFont(font.Name, family, "", bold, italic)
				if err == nil && extFont != nil {
					if p.externalFonts == nil {
						p.externalFonts = make(map[string]*Font)
					}
					p.externalFonts[id] = extFont
				}
			} else {
				id, err = p.editor.addExternalFont(font.Name, family, "", bold, italic)
				if err == nil {
					if p.externalFonts == nil {
						p.externalFonts = make(map[string]*Font)
					}
					if len(p.editor.resources) > 0 {
						if last := p.editor.resources[len(p.editor.resources)-1]; last.font != nil && last.font.ID == id {
							p.externalFonts[id] = last.font
						}
					}
				}
			}
		}
		if err != nil {
			return fmt.Errorf("PDF font %s resource: %w", font.Name, err)
		}
		p.fontIDs[font] = id
	}
	if embedded && imported.repairLimit != 0 {
		for _, glyph := range mark.Glyphs {
			if glyph.HasID && glyph.ID >= imported.repairLimit {
				if p.warning == nil {
					return &pdfgo.UnsupportedError{Feature: "embedded font glyph with missing side bearing"}
				}
				if p.fontWarnings == nil {
					p.fontWarnings = make(map[string]bool)
				}
				msg := fmt.Sprintf("PDF embedded font %s uses glyph with reconstructed side bearing", font.Name)
				if !p.fontWarnings[msg] {
					p.recordUndoFontWarning(msg)
					p.fontWarnings[msg] = true
					p.warning(pdfgo.Diagnostic{Message: msg})
				}
				break
			}
		}
	}
	ocrHidden := mark.RawMode == 3
	fill, stroke, visible := paintMode == 0 || paintMode == 2, paintMode == 1 || paintMode == 2, true
	if !embedded && !skipSplit && !font.Vertical && font.MissingWidths && len(mark.Glyphs) > 0 && len(mark.Positions) == len(mark.Glyphs) {
		fbMetrics := p.fallbackExternalFontMetrics(id)
		glyphs := slices.Clone(mark.Glyphs)
		positions := slices.Clone(mark.Positions)
		extraX := 0.0
		for i := range glyphs {
			positions[i].X += extraX
			if glyphs[i].Width == 0 && glyphs[i].Name != ".notdef" {
				adv := pdfMissingWidthFallbackAdvance(fbMetrics, glyphs[i].Text)
				glyphs[i].Width = adv
				extraX += adv / 1000 * mark.Size * mark.HorizontalScale
			}
		}
		mark.Glyphs, mark.Positions = glyphs, positions
	}
	if !embedded && !skipSplit && font.Subtype == "Type0" && len(mark.Glyphs) > 0 {
		hasUnmappedCID := false
		for _, g := range mark.Glyphs {
			if g.Text == "" && g.Name != ".notdef" {
				hasUnmappedCID = true
				break
			}
		}
		if hasUnmappedCID {
			cidMetrics, gidToRune := p.exactExternalCIDFont(id)
			var glyphMapRev map[uint16]rune
			glyphMapLoaded := false
			loadGlyphMapRev := func() map[uint16]rune {
				if !glyphMapLoaded {
					glyphMapLoaded = true
					if mapping, mapErr := font.GlyphMapContext(p.ctx); mapErr == nil && len(mapping) > 0 {
						glyphMapRev = pdfReverseGlyphMap(mapping)
					}
				}
				return glyphMapRev
			}
			if cidMetrics == nil {
				rev := loadGlyphMapRev()
				if len(rev) > 0 {
					glyphs := slices.Clone(mark.Glyphs)
					stillUnmapped := false
					for i := range glyphs {
						if glyphs[i].Text == "" && glyphs[i].Name != ".notdef" {
							if gid, ok := font.CIDGlyphID(glyphs[i].CID); ok && gid != 0 {
								if ch, found := rev[gid]; found {
									glyphs[i].Text = string(ch)
								}
							}
							if glyphs[i].Text == "" {
								stillUnmapped = true
							}
						}
					}
					mark.Glyphs = glyphs
					hasUnmappedCID = stillUnmapped
				}
				if hasUnmappedCID && p.warning != nil {
					p.warnFontOnce(fmt.Sprintf("PDF unembedded CID font %s lacks ToUnicode and matching external font; unmapped glyphs omitted", font.Name))
					keptGlyphs := make([]pdfgo.Glyph, 0, len(mark.Glyphs))
					keptPositions := make([]pdfgo.Point, 0, len(mark.Positions))
					for i, g := range mark.Glyphs {
						if g.Text != "" || g.Name == ".notdef" {
							keptGlyphs = append(keptGlyphs, g)
							if i < len(mark.Positions) {
								keptPositions = append(keptPositions, mark.Positions[i])
							}
						}
					}
					if len(keptGlyphs) == 0 {
						return nil
					}
					mark.Glyphs, mark.Positions = keptGlyphs, keptPositions
				}
			} else {
				p.warnFontOnce(fmt.Sprintf("PDF unembedded CID font %s lacks ToUnicode; glyphs resolved via matched external font", font.Name))
				glyphs := slices.Clone(mark.Glyphs)
				_, hasOutline := cidMetrics.(FontOutlines)
				outlineFlags := make([]bool, len(glyphs))
				dropFlags := make([]bool, len(glyphs))
				anyOutline, allOutline, anyDrop := false, true, false
				for i := range glyphs {
					if glyphs[i].Text == "" && glyphs[i].Name != ".notdef" {
						gid, ok := font.CIDGlyphID(glyphs[i].CID)
						if !ok || gid >= cidMetrics.NumGlyphs() {
							gid = 0
						}
						if gid != 0 {
							if ch, found := gidToRune[gid]; found && cidMetrics.GlyphIndex(ch) == gid {
								glyphs[i].Text = string(ch)
							} else if rev := loadGlyphMapRev(); len(rev) > 0 {
								if ch, found := rev[gid]; found {
									glyphs[i].Text = string(ch)
								}
							}
						}
						if glyphs[i].Text == "" {
							if hasOutline && (fill || stroke || mark.Clip != nil) {
								glyphs[i].ID = gid
								glyphs[i].HasID = true
								outlineFlags[i] = true
							} else {
								dropFlags[i] = true
								anyDrop = true
							}
						}
					}
					if !dropFlags[i] {
						anyOutline = anyOutline || outlineFlags[i]
						allOutline = allOutline && outlineFlags[i]
					}
				}
				if anyDrop {
					keptGlyphs := make([]pdfgo.Glyph, 0, len(glyphs))
					keptPositions := make([]pdfgo.Point, 0, len(mark.Positions))
					keptOutline := make([]bool, 0, len(glyphs))
					for i := range glyphs {
						if dropFlags[i] {
							continue
						}
						keptGlyphs = append(keptGlyphs, glyphs[i])
						if i < len(mark.Positions) {
							keptPositions = append(keptPositions, mark.Positions[i])
						}
						keptOutline = append(keptOutline, outlineFlags[i])
					}
					if len(keptGlyphs) == 0 {
						return nil
					}
					glyphs, mark.Positions, outlineFlags = keptGlyphs, keptPositions, keptOutline
				}
				mark.Glyphs = glyphs
				if anyOutline {
					if allOutline || mark.Replacement != nil {
						forceOutlineFill = true
					} else {
						var clipEntry pdfClipTextEntry
						for s := 0; s < len(mark.Glyphs); {
							e := s + 1
							for e < len(mark.Glyphs) && outlineFlags[e] == outlineFlags[s] {
								e++
							}
							sub := mark
							sub.Glyphs, sub.Positions = mark.Glyphs[s:e], mark.Positions[s:e]
							if mark.Clip != nil {
								sub.Clip = new(pdfgo.TextClip)
							}
							if err := p.textRender(sub, widthScale, true, outlineFlags[s], false); err != nil {
								return err
							}
							if sub.Clip != nil {
								part := p.clipTexts[sub.Clip]
								clipEntry.texts = append(clipEntry.texts, part.texts...)
								clipEntry.paths = append(clipEntry.paths, part.paths...)
								delete(p.clipTexts, sub.Clip)
							}
							s = e
						}
						if mark.Clip != nil {
							if p.clipTexts == nil {
								p.clipTexts = make(map[*pdfgo.TextClip]pdfClipTextEntry)
							}
							p.clipTexts[mark.Clip] = clipEntry
						}
						return nil
					}
				}
			}
		}
	}
	var vertMap map[uint16]uint16
	if !embedded && !skipSplit && mark.Replacement == nil && len(mark.Glyphs) > 0 {
		if font.Vertical && (paintMode != 3 || mark.Clip != nil) {
			fbMetrics, fbVert := p.fallbackExternalFont(id)
			if fbOutline, ok := fbMetrics.(FontOutlines); ok && fbOutline != nil {
				if !stroke && (fill || mark.Clip != nil) {
					flags := make([]bool, len(mark.Glyphs))
					anyFlag, allFlag := false, true
					for i, glyph := range mark.Glyphs {
						if utf8.RuneCountInString(glyph.Text) == 1 {
							ch, _ := utf8.DecodeRuneInString(glyph.Text)
							baseGID, sub := pdfVerticalFallbackRune(fbMetrics, ch)
							if sub || fbVert[baseGID] != 0 || baseGID != 0 && pdfVerticalRotateRune(ch) {
								flags[i] = true
							}
						}
						anyFlag = anyFlag || flags[i]
						allFlag = allFlag && flags[i]
					}
					if allFlag {
						forceOutlineFill = true
					} else if anyFlag {
						var clipEntry pdfClipTextEntry
						for s := 0; s < len(mark.Glyphs); {
							e := s + 1
							for e < len(mark.Glyphs) && flags[e] == flags[s] {
								e++
							}
							sub := mark
							sub.Glyphs, sub.Positions = mark.Glyphs[s:e], mark.Positions[s:e]
							if mark.Clip != nil {
								sub.Clip = new(pdfgo.TextClip)
							}
							if err := p.textRender(sub, 1, true, flags[s], false); err != nil {
								return err
							}
							if sub.Clip != nil {
								part := p.clipTexts[sub.Clip]
								clipEntry.texts = append(clipEntry.texts, part.texts...)
								clipEntry.paths = append(clipEntry.paths, part.paths...)
								delete(p.clipTexts, sub.Clip)
							}
							s = e
						}
						if mark.Clip != nil {
							if p.clipTexts == nil {
								p.clipTexts = make(map[*pdfgo.TextClip]pdfClipTextEntry)
							}
							p.clipTexts[mark.Clip] = clipEntry
						}
						return nil
					}
				}
			} else {
				flags := make([]bool, len(mark.Glyphs))
				anyFlag, allFlag := false, true
				for i, glyph := range mark.Glyphs {
					if utf8.RuneCountInString(glyph.Text) == 1 {
						ch, _ := utf8.DecodeRuneInString(glyph.Text)
						flags[i] = pdfVerticalRotateRune(ch)
					}
					anyFlag = anyFlag || flags[i]
					allFlag = allFlag && flags[i]
				}
				if allFlag {
					verticalRotateText = true
				} else if anyFlag {
					var clipEntry pdfClipTextEntry
					for s := 0; s < len(mark.Glyphs); {
						e := s + 1
						for e < len(mark.Glyphs) && flags[e] == flags[s] {
							e++
						}
						sub := mark
						sub.Glyphs, sub.Positions = mark.Glyphs[s:e], mark.Positions[s:e]
						if mark.Clip != nil {
							sub.Clip = new(pdfgo.TextClip)
						}
						if err := p.textRender(sub, 1, true, false, flags[s]); err != nil {
							return err
						}
						if sub.Clip != nil {
							part := p.clipTexts[sub.Clip]
							clipEntry.texts = append(clipEntry.texts, part.texts...)
							clipEntry.paths = append(clipEntry.paths, part.paths...)
							delete(p.clipTexts, sub.Clip)
						}
						s = e
					}
					if mark.Clip != nil {
						if p.clipTexts == nil {
							p.clipTexts = make(map[*pdfgo.TextClip]pdfClipTextEntry)
						}
						p.clipTexts[mark.Clip] = clipEntry
					}
					return nil
				}
			}
		} else if !font.Vertical && mark.Clip == nil && !ocrHidden {
			fbMetrics := p.fallbackExternalFontMetrics(id)
			if scales, changed := pdfSimpleFontWidthScales(font, mark.Glyphs, fbMetrics); changed {
				same := true
				firstScale := scales[0]
				for i := 1; i < len(scales); i++ {
					if math.Abs(scales[i]-firstScale) > pdfSimpleFontScaleGroupTolerance {
						same = false
						break
					}
				}
				if same {
					widthScale = firstScale
				} else {
					for s := 0; s < len(mark.Glyphs); {
						e := s + 1
						for e < len(mark.Glyphs) && math.Abs(scales[e]-scales[s]) <= pdfSimpleFontScaleGroupTolerance {
							e++
						}
						sub := mark
						sub.Glyphs, sub.Positions = mark.Glyphs[s:e], mark.Positions[s:e]
						if err := p.textRender(sub, scales[s], true, false, false); err != nil {
							return err
						}
						s = e
					}
					return nil
				}
			}
		}
	}
	var metrics FontMetrics
	var outline FontOutlines
	if embedded {
		metrics = imported.metrics
		outline = metrics.(FontOutlines)
	}
	needOutline := stroke
	hasExternalCIDGlyph := false
	hasNotdef := false
	for _, glyph := range mark.Glyphs {
		if glyph.Name == ".notdef" {
			needOutline = true
			hasNotdef = true
		}
		if !embedded && glyph.HasID {
			hasExternalCIDGlyph = true
		}
	}
	verticalFallbackOutline := font.Vertical && !embedded && (stroke || forceOutlineFill)
	if hasExternalCIDGlyph && font.Subtype == "Type0" && (stroke || forceOutlineFill) {
		if cidMetrics, _ := p.exactExternalCIDFont(id); cidMetrics != nil {
			if provider, ok := cidMetrics.(FontOutlines); ok && provider != nil {
				metrics, outline = cidMetrics, provider
			}
		}
	}
	if verticalFallbackOutline && outline == nil {
		fbMetrics, fbVert := p.fallbackExternalFont(id)
		if provider, ok := fbMetrics.(FontOutlines); ok && provider != nil {
			metrics, outline, vertMap = fbMetrics, provider, fbVert
		}
	}
	if needOutline && !embedded && outline == nil {
		resolved, _ := p.exactExternalCIDFont(id)
		if resolved == nil && p.editor.source != nil {
			resolved, _ = p.editor.editorFont(id)
		}
		if resolved != nil {
			if provider, ok := resolved.(FontOutlines); ok {
				metrics, outline = resolved, provider
				for _, glyph := range mark.Glyphs {
					if glyph.Name == ".notdef" {
						continue
					}
					char, _ := utf8.DecodeRuneInString(glyph.Text)
					if utf8.RuneCountInString(glyph.Text) != 1 || resolved.GlyphIndex(char) == 0 && char != 0 {
						metrics, outline = nil, nil
						break
					}
				}
			}
		}
	}
	const unit = 25.4 / 72
	m := p.matrix.Mul(mark.Matrix).Mul(pdfgo.Matrix{1 / unit, 0, 0, -1 / unit, 0, 0})
	microRec, microDup := p.detectMicroOffsetDuplicate(mark, m, fill, stroke)
	if microDup && !embedded && outline == nil {
		resolved := p.fallbackExternalFontMetrics(id)
		if resolved == nil {
			resolved, _ = p.exactExternalCIDFont(id)
		}
		if provider, ok := resolved.(FontOutlines); ok && provider != nil {
			canOutline := true
			for _, glyph := range mark.Glyphs {
				if glyph.Name == ".notdef" || glyph.HasID {
					continue
				}
				if utf8.RuneCountInString(glyph.Text) != 1 {
					canOutline = false
					break
				}
				ch, _ := utf8.DecodeRuneInString(glyph.Text)
				if !unicode.IsSpace(ch) && resolved.GlyphIndex(ch) == 0 && ch != 0 {
					canOutline = false
					break
				}
			}
			if canOutline {
				metrics, outline = resolved, provider
			}
		}
	}
	if ocrHidden && mark.Clip == nil {
		forceOutlineFill = false
		microDup = false
	}
	var intraDupMark pdfgo.TextMark
	hasIntraDup, intraFauxBold := false, false
	if !ocrHidden && !microDup && mark.Clip == nil && mark.Replacement == nil && (fill || stroke) && len(mark.Glyphs) >= 2 && len(mark.Positions) == len(mark.Glyphs) {
		hasExplicitEmpty := false
		for _, g := range mark.Glyphs {
			if p.isGlyphExplicitEmpty(font, g) {
				hasExplicitEmpty = true
				break
			}
		}
		if !hasExplicitEmpty {
			var keptMark pdfgo.TextMark
			keptMark, intraDupMark, hasIntraDup, intraFauxBold = pdfStripIntraMarkMicroOffset(mark, m, p.matrix)
			if hasIntraDup {
				mark = keptMark
				if !embedded && outline == nil {
					resolved := p.fallbackExternalFontMetrics(id)
					if resolved == nil {
						resolved, _ = p.exactExternalCIDFont(id)
					}
					if provider, ok := resolved.(FontOutlines); ok && provider != nil {
						canOutline := true
						for _, glyph := range intraDupMark.Glyphs {
							if glyph.Name == ".notdef" || glyph.HasID {
								continue
							}
							if utf8.RuneCountInString(glyph.Text) != 1 {
								canOutline = false
								break
							}
							ch, _ := utf8.DecodeRuneInString(glyph.Text)
							if !unicode.IsSpace(ch) && resolved.GlyphIndex(ch) == 0 && ch != 0 {
								canOutline = false
								break
							}
						}
						if canOutline {
							metrics, outline = resolved, provider
						}
					}
				}
			}
		}
	}
	if microDup && outline == nil && microRec.matched >= 0 && microRec.matched < len(p.recentTexts) {
		prev := &p.recentTexts[microRec.matched]
		if pdfIsMicroOffsetFauxBold(prev, microRec) {
			prev.obj.Weight = 700
			prev.obj.WeightSet = true
			prev.fauxBold = true
			return nil
		}
		if microRec.offset <= 1e-4*microRec.effSize && prev.fill && !prev.stroke && prev.solidFill && prev.fill == microRec.fill && prev.stroke == microRec.stroke && prev.solidFill == microRec.solidFill && math.Abs(prev.fillAlpha-microRec.fillAlpha) <= 1e-3 && math.Abs(prev.fillRGB[0]-microRec.fillRGB[0]) <= 1e-3 && math.Abs(prev.fillRGB[1]-microRec.fillRGB[1]) <= 1e-3 && math.Abs(prev.fillRGB[2]-microRec.fillRGB[2]) <= 1e-3 {
			return nil
		}
	}
	skipTextObject := false
	nativeStroke := pdfCanNativeStrokeText(mark, p.matrix, m, widthScale, embedded, fill, stroke, forceOutlineFill, verticalRotateText, verticalFallbackOutline, hasExternalCIDGlyph, hasNotdef)
	if microDup && outline != nil {
		nativeStroke = false
		if fill && !stroke {
			forceOutlineFill = true
		}
		skipTextObject = true
	}
	mergeEmptyCluster := false
	allExplicitEmpty := false
	if embedded && mark.Replacement == nil && len(mark.Glyphs) > 0 {
		hasEmpty, hasText := false, false
		allEmpty := true
		for _, g := range mark.Glyphs {
			if p.isGlyphExplicitEmpty(font, g) {
				hasEmpty = true
			} else {
				allEmpty = false
				if g.Text != "" {
					hasText = true
				}
			}
		}
		mergeEmptyCluster = len(mark.Glyphs) > 1 && hasEmpty && hasText
		allExplicitEmpty = allEmpty
	}
	if allExplicitEmpty {
		if paintMode == 3 && mark.Clip == nil {
			return nil
		}
		if outline != nil && (fill || mark.Clip != nil) && !stroke {
			forceOutlineFill = true
		}
		skipTextObject = true
	}
	var intraDupPaths []pdfgo.Path
	intraDupOutlineBold := false
	if hasIntraDup && outline != nil && (fill || stroke) && len(intraDupMark.Glyphs) > 0 {
		if paths, ok := pdfExtractTextOutlinePaths(intraDupMark, widthScale, embedded, reused, imported, metrics, outline, verticalFallbackOutline, vertMap); ok && len(paths) > 0 {
			intraDupPaths = paths
			if intraFauxBold && fill && !stroke {
				forceOutlineFill = true
				intraDupOutlineBold = true
			}
		}
	}
	outlineStroke := stroke && !nativeStroke && outline != nil
	outlineFill := forceOutlineFill && (fill || mark.Clip != nil) && !stroke && outline != nil
	outlineDraw := outlineStroke || outlineFill
	if !skipTextObject && !embedded && outlineDraw && mark.Replacement == nil && len(mark.Glyphs) > 0 {
		allUnmappedExternal := true
		for _, g := range mark.Glyphs {
			if g.Text != "" || (!g.HasID && g.Name != ".notdef") {
				allUnmappedExternal = false
				break
			}
		}
		if allUnmappedExternal {
			skipTextObject = true
		}
	}
	strokeFauxBold := !ocrHidden && fill && stroke && pdfStrokeSimulatedBold(mark, p.matrix, m)
	var glyphPaths []pdfgo.Path
	var extent pdfPointBounds
	object := TextObject{Font: id, Size: pdfRoundMM(mark.Size * unit), HScale: mark.HorizontalScale * widthScale}
	if ocrHidden {
		object.Name = pdfOCRTextObjectName
	}
	if strokeFauxBold {
		if outlineDraw {
			object.Weight = 700
		} else {
			object.Weight = 600
		}
		object.WeightSet = true
	} else if hasIntraDup && intraFauxBold && fill && !stroke && (intraDupOutlineBold || (outline == nil && pdfSolidPaint(mark.Style.Fill))) {
		object.Weight = 700
		object.WeightSet = true
	}
	if verticalRotateText {
		object.CharDirection = 90
	}
	if cap(p.textItemsScratch) < len(mark.Glyphs) {
		p.textItemsScratch = make([]pdfTextGlyphItem, 0, max(16, len(mark.Glyphs)))
	}
	items := p.textItemsScratch[:0]
	var pendingEmpty []pdfEmptyLigatureGlyph
	if mark.Replacement != nil {
		object.TextCode = make([]TextCode, 0, len(mark.Glyphs))
		if embedded {
			object.CGTransform = make([]CGTransform, 0, len(mark.Glyphs))
		}
	}
	var clipBounds Box
	hasClipBounds, emptyClip := false, false
	if mark.Clip == nil && mark.Style.Clips != nil {
		clipBounds, hasClipBounds, emptyClip = pdfClipsIntersectionBox(mark.Style.Clips, p.matrix)
		if emptyClip {
			return nil
		}
		if !p.localCoords && hasClipBounds && p.pageWidth > 0 && p.pageHeight > 0 {
			if _, outside := pdfIntersectBoxes(clipBounds, Box{W: p.pageWidth, H: p.pageHeight}); outside {
				return nil
			}
		}
	}
	var glyphBoxes []Box
	if hasClipBounds && mark.Replacement == nil && !mergeEmptyCluster && len(mark.Glyphs) > 1 {
		glyphBoxes = make([]Box, len(mark.Glyphs))
	}
	position := 0
	var extMetrics FontMetrics
	if !embedded && !outlineDraw {
		extMetrics = p.fallbackExternalFontMetrics(id)
	}
	canOmitTransform := false
	if embedded {
		if sfnt, ok := asSFNTFontMetrics(metrics); ok {
			canOmitTransform = sfnt.HasUnicodeCmap()
		} else {
			canOmitTransform = true
		}
	}
	for n, glyph := range mark.Glyphs {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		gid := glyph.ID
		undefined := glyph.Name == ".notdef"
		isExplicitEmpty := embedded && mark.Replacement == nil && p.isGlyphExplicitEmpty(font, glyph)
		explicitEmpty := mergeEmptyCluster && isExplicitEmpty
		if !embedded && undefined {
			gid = 0
		}
		if embedded && !reused && font.ProgramType == "FontFile" {
			gid = imported.type1Glyphs[glyph.Name]
			glyph.HasID = true
		}
		if embedded && !isExplicitEmpty && !undefined && glyph.Text == "" && glyph.HasID && gid != 0 {
			if ch, ok := imported.reverseCmap()[gid]; ok {
				glyph.Text = string(ch)
			}
		}
		if !isExplicitEmpty && glyph.Text == "" && (glyph.HasID || undefined) {
			glyph.Text = "\u00a4"
		}
		if embedded && !glyph.HasID {
			if utf8.RuneCountInString(glyph.Text) != 1 {
				return &pdfgo.UnsupportedError{Feature: "simple font glyph ligature mapping"}
			}
			char, _ := utf8.DecodeRuneInString(glyph.Text)
			gid = metrics.GlyphIndex(char)
			if gid == 0 && char != 0 {
				return fmt.Errorf("missing PDF glyph for %U", char)
			}
		}
		if embedded && gid >= metrics.NumGlyphs() {
			return fmt.Errorf("PDF glyph index %d outside embedded font %s (%d glyphs)", gid, font.Name, metrics.NumGlyphs())
		}
		if !embedded && glyph.Text == "" && !glyph.HasID {
			return &pdfgo.UnsupportedError{Feature: "unmapped external font character"}
		}
		rotateOutline := false
		if outlineDraw && !embedded && !undefined {
			if glyph.HasID {
				gid = glyph.ID
			} else {
				char, _ := utf8.DecodeRuneInString(glyph.Text)
				if verticalFallbackOutline {
					baseGID, _ := pdfVerticalFallbackRune(metrics, char)
					if vgid := vertMap[baseGID]; vgid != 0 {
						gid = vgid
					} else {
						gid = baseGID
						rotateOutline = baseGID != 0 && pdfVerticalRotateRune(char)
					}
				} else {
					gid = metrics.GlyphIndex(char)
				}
			}
		}
		origin := mark.Positions[n]
		itemX, itemY := origin.X*unit, -origin.Y*unit
		if verticalRotateText {
			cx, cy := 0.5*object.Size, -0.38*object.Size
			itemX += cx + cy
			itemY += cy - cx
		}
		if explicitEmpty {
			if len(items) > 0 {
				last := &items[len(items)-1]
				if len(last.gids) == 0 {
					last.gids = []uint16{last.gid}
					last.xs = []float64{last.x}
					last.ys = []float64{last.y}
				}
				last.gids = append(last.gids, gid)
				last.xs = append(last.xs, itemX)
				last.ys = append(last.ys, itemY)
			} else {
				pendingEmpty = append(pendingEmpty, pdfEmptyLigatureGlyph{x: itemX, y: itemY, gid: gid})
			}
		} else if !isExplicitEmpty {
			escaped := pdfEscapeOFDText(glyph.Text)
			count := utf8.RuneCountInString(glyph.Text)
			hasTransform := undefined || count != 1 || (embedded && gid == 0)
			if !hasTransform && embedded {
				if !canOmitTransform {
					hasTransform = true
				} else {
					r, _ := utf8.DecodeRuneInString(glyph.Text)
					hasTransform = metrics.GlyphIndex(r) != gid
				}
			}
			if mark.Replacement != nil {
				object.TextCode = append(object.TextCode, TextCode{X: pdfNumbers(itemX), Y: pdfNumbers(itemY), Value: escaped})
				if embedded || hasTransform {
					object.CGTransform = append(object.CGTransform, CGTransform{CodePosition: position, CodeCount: count, GlyphCount: 1, Glyphs: strconv.Itoa(int(gid))})
				}
			} else if len(pendingEmpty) > 0 {
				gids := make([]uint16, 0, len(pendingEmpty)+1)
				xs := make([]float64, 0, len(pendingEmpty)+1)
				ys := make([]float64, 0, len(pendingEmpty)+1)
				for _, empty := range pendingEmpty {
					gids = append(gids, empty.gid)
					xs = append(xs, empty.x)
					ys = append(ys, empty.y)
				}
				gids = append(gids, gid)
				xs = append(xs, itemX)
				ys = append(ys, itemY)
				items = append(items, pdfTextGlyphItem{x: xs[0], y: ys[0], text: escaped, runes: count, hasTransform: true, gid: gids[0], gids: gids, xs: xs, ys: ys})
				pendingEmpty = pendingEmpty[:0]
			} else {
				items = append(items, pdfTextGlyphItem{x: itemX, y: itemY, text: escaped, runes: count, hasTransform: hasTransform, gid: gid})
			}
			position += count
		}
		if embedded || outlineDraw || undefined && outline != nil {
			var path GeometryPath
			var bounds Box
			var err error
			if provider, ok := outline.(FontGlyphBounds); ok && !outlineDraw {
				if embedded && imported != nil {
					bounds, err = imported.cachedGlyphBounds(provider, metrics, gid, object.Size)
				} else {
					bounds, err = p.cachedGlyphBounds(provider, metrics, gid, object.Size)
				}
			} else {
				if embedded && imported != nil {
					path, err = imported.cachedGlyphOutline(outline, gid, object.Size)
				} else {
					path, err = outline.GlyphOutline(gid, object.Size)
				}
				if err == nil && rotateOutline {
					path, err = pdfRotateVerticalGlyph(path, metrics, gid, object.Size)
				}
				if err == nil {
					bounds, err = path.Bounds()
				}
			}
			if err != nil {
				return fmt.Errorf("PDF font %s outline: %w", font.Name, err)
			}
			if diagnostics, ok := outline.(FontGlyphDiagnostics); ok && (p.warning == nil || !p.fontWarnings[id]) {
				var warnErr error
				if embedded && imported != nil {
					warnErr = imported.cachedGlyphWarning(diagnostics, gid)
				} else {
					warnErr = p.cachedGlyphWarning(diagnostics, metrics, gid)
				}
				if warnErr != nil {
					if p.warning == nil {
						return fmt.Errorf("PDF font %s glyph %d hinting: %w", font.Name, gid, warnErr)
					}
					if p.fontWarnings == nil {
						p.fontWarnings = make(map[string]bool)
					}
					msg := fmt.Sprintf("PDF font %s has invalid hinting instructions; design outlines and original font retained", font.Name)
					if !p.fontWarnings[id] && !p.fontWarnings[msg] {
						p.warning(pdfgo.Diagnostic{Message: msg})
						p.recordUndoFontWarning(id)
						p.fontWarnings[id] = true
						p.recordUndoFontWarning(msg)
						p.fontWarnings[msg] = true
					}
				}
			}
			var glyphExtent pdfPointBounds
			for _, point := range []pdfgo.Point{{X: bounds.X, Y: bounds.Y}, {X: bounds.X + bounds.W, Y: bounds.Y}, {X: bounds.X, Y: bounds.Y + bounds.H}, {X: bounds.X + bounds.W, Y: bounds.Y + bounds.H}} {
				pt := m.Apply(pdfgo.Point{X: origin.X*unit + point.X*mark.HorizontalScale*widthScale, Y: -origin.Y*unit + point.Y})
				extent.add(pt)
				if glyphBoxes != nil {
					glyphExtent.add(pt)
				}
			}
			if glyphBoxes != nil {
				glyphBoxes[n] = glyphExtent.box()
			}
			if outlineDraw {
				matrix := mark.Matrix.Mul(pdfgo.Matrix{mark.HorizontalScale * widthScale / unit, 0, 0, -1 / unit, origin.X, origin.Y})
				glyphPath, err := pdfGlyphPath(path, matrix)
				if err != nil {
					return err
				}
				glyphPaths = append(glyphPaths, glyphPath)
			}
		} else {
			width := glyph.Width / 1000 * object.Size * mark.HorizontalScale
			bounds := Box{X: 0, Y: -object.Size, W: width, H: object.Size * 1.25}
			if extMetrics != nil && extMetrics.UnitsPerEm() > 0 && utf8.RuneCountInString(glyph.Text) == 1 {
				char, _ := utf8.DecodeRuneInString(glyph.Text)
				var fbGID uint16
				if font.Vertical {
					fbGID, _ = pdfVerticalFallbackRune(extMetrics, char)
				} else {
					fbGID = extMetrics.GlyphIndex(char)
				}
				if fbGID != 0 {
					scaleX := mark.HorizontalScale * widthScale
					if fbWidth := float64(extMetrics.GlyphAdvance(fbGID)) / float64(extMetrics.UnitsPerEm()) * object.Size * scaleX; fbWidth > bounds.W {
						bounds.W = fbWidth
					}
					if provider, ok := extMetrics.(FontGlyphBounds); ok {
						if gb, gbErr := p.cachedGlyphBounds(provider, extMetrics, fbGID, object.Size); gbErr == nil && gb.W > 0 && gb.H > 0 {
							x0 := math.Min(bounds.X, gb.X*scaleX)
							y0 := math.Min(bounds.Y, gb.Y)
							x1 := math.Max(bounds.X+bounds.W, (gb.X+gb.W)*scaleX)
							y1 := math.Max(bounds.Y+bounds.H, gb.Y+gb.H)
							bounds = Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
						}
					}
				}
			}
			if bounds.W <= 0 && strings.TrimSpace(glyph.Text) != "" {
				bounds.W = object.Size * mark.HorizontalScale * widthScale
			}
			if undefined {
				b := font.BoundingBox
				if b == nil {
					b = font.FallbackBoundingBox
				}
				if b != nil {
					bounds = Box{X: b.XMin / 1000 * object.Size * mark.HorizontalScale, Y: -b.YMax / 1000 * object.Size, W: (b.XMax - b.XMin) / 1000 * object.Size * mark.HorizontalScale, H: (b.YMax - b.YMin) / 1000 * object.Size}
				}
			}
			var glyphExtent pdfPointBounds
			for _, point := range []pdfgo.Point{{X: bounds.X, Y: bounds.Y}, {X: bounds.X + bounds.W, Y: bounds.Y}, {X: bounds.X, Y: bounds.Y + bounds.H}, {X: bounds.X + bounds.W, Y: bounds.Y + bounds.H}} {
				pt := m.Apply(pdfgo.Point{X: origin.X*unit + point.X, Y: -origin.Y*unit + point.Y})
				extent.add(pt)
				if glyphBoxes != nil {
					glyphExtent.add(pt)
				}
			}
			if glyphBoxes != nil {
				glyphBoxes[n] = glyphExtent.box()
			}
		}
	}
	deferMerge := p.deferObjects != nil && p.objects == p.deferObjects && !p.localCoords && !skipTextObject && !outlineDraw && mark.Clip == nil && mark.Replacement == nil && !verticalRotateText && len(items) > 0 && pdfItemsCanDeferMerge(items, m, &object)
	var deferredItems []pdfTextGlyphItem
	if deferMerge {
		deferredItems = slices.Clone(items)
	} else if mark.Replacement != nil {
		pdfApplyReplacement(&object, mark.Replacement.Text, mark.Positions)
	} else {
		pdfCompactTextRuns(&object, items)
	}
	if len(items) != 0 {
		clear(items)
		p.textItemsScratch = items[:0]
	}
	box := extent.box()
	strokeMargin := 0.0
	if stroke && !outlineStroke {
		strokeMatrix := mark.StrokeMatrix
		if strokeMatrix == (pdfgo.Matrix{}) {
			strokeMatrix = pdfgo.Identity()
		}
		sx, sy := math.Hypot(strokeMatrix[0], strokeMatrix[1]), math.Hypot(strokeMatrix[2], strokeMatrix[3])
		if math.Abs(sx-sy) > 1e-8*math.Max(1, sx) || math.Abs(strokeMatrix[0]*strokeMatrix[2]+strokeMatrix[1]*strokeMatrix[3]) > 1e-8*math.Max(1, sx*sy) {
			return &pdfgo.UnsupportedError{Feature: "anisotropic text stroke"}
		}
		scale := math.Sqrt(math.Abs(m[0]*m[3] - m[1]*m[2]))
		if scale == 0 || math.IsNaN(scale) || math.IsInf(scale, 0) {
			return &pdfgo.UnsupportedError{Feature: "degenerate text stroke matrix"}
		}
		lineWidth := mark.Style.LineWidth * math.Hypot(p.matrix[0], p.matrix[1]) * sx
		margin := lineWidth / 2 * math.Max(1, mark.Style.MiterLimit)
		if mark.Style.LineWidth == 0 {
			margin = math.Max(margin, 0.25)
		}
		strokeMargin = margin
		box = Box{X: box.X - margin, Y: box.Y - margin, W: box.W + 2*margin, H: box.H + 2*margin}
		object.LineWidth = pdfRoundMM(lineWidth / scale)
		object.LineWidthSet = object.LineWidth == 0
		object.Cap = pdfLineCapName(mark.Style.Cap)
		object.Join = pdfLineJoinName(mark.Style.Join)
		object.MiterLimit = mark.Style.MiterLimit
		if len(mark.Style.Dash) > 0 {
			strokeScale := math.Hypot(p.matrix[0], p.matrix[1]) * sx / scale
			object.DashPattern = pdfDashPattern(mark.Style.Dash, strokeScale)
			phase := pdfRoundMM(mark.Style.DashPhase * strokeScale)
			object.DashOffset = &phase
		}
	}
	if hasClipBounds && mark.Clip == nil {
		if !pdfBoxIntersectsClip(box, clipBounds, 1e-4) {
			return nil
		}
		if glyphBoxes != nil {
			clippedOut := 0
			for i := range glyphBoxes {
				gb := glyphBoxes[i]
				if strokeMargin > 0 {
					gb = Box{X: gb.X - strokeMargin, Y: gb.Y - strokeMargin, W: gb.W + 2*strokeMargin, H: gb.H + 2*strokeMargin}
				}
				if !pdfBoxIntersectsClip(gb, clipBounds, 1e-4) {
					clippedOut++
				}
			}
			if clippedOut == len(glyphBoxes) {
				return nil
			}
			if clippedOut > 0 {
				keptGlyphs := make([]pdfgo.Glyph, 0, len(mark.Glyphs)-clippedOut)
				keptPositions := make([]pdfgo.Point, 0, len(mark.Positions)-clippedOut)
				for i := range glyphBoxes {
					gb := glyphBoxes[i]
					if strokeMargin > 0 {
						gb = Box{X: gb.X - strokeMargin, Y: gb.Y - strokeMargin, W: gb.W + 2*strokeMargin, H: gb.H + 2*strokeMargin}
					}
					if pdfBoxIntersectsClip(gb, clipBounds, 1e-4) {
						keptGlyphs = append(keptGlyphs, mark.Glyphs[i])
						keptPositions = append(keptPositions, mark.Positions[i])
					}
				}
				filtered := mark
				filtered.Glyphs, filtered.Positions = keptGlyphs, keptPositions
				return p.textRender(filtered, widthScale, true, forceOutlineFill, verticalRotateText)
			}
		}
	}
	if !deferMerge {
		object.Boundary = pdfBoundary(box)
	}
	if stroke && !outlineStroke {
		strokePaint, err := p.paintColor(mark.Style.Stroke, box, mark.Style.RenderingIntent)
		if err != nil {
			return err
		}
		color := StrokeColor(*strokePaint)
		object.StrokeColor = &color
	}
	outsidePage := !p.localCoords && p.pageWidth > 0 && p.pageHeight > 0 && (box.X >= p.pageWidth || box.Y >= p.pageHeight || box.X+box.W <= 0 || box.Y+box.H <= 0)
	if outsidePage && mark.Clip == nil {
		return nil
	}
	if !deferMerge {
		object.CTM = pdfMatrixNumbers(m[0], m[1], m[2], m[3], m[4]-box.X, m[5]-box.Y)
	}
	object.Fill = &fill
	object.Stroke = &stroke
	object.Visible = &visible
	if fill && (!outlineDraw || strokeFauxBold) {
		object.FillColor, err = p.paintColor(mark.Style.Fill, box, mark.Style.RenderingIntent)
		if err != nil {
			return err
		}
	}
	if !deferMerge {
		object.Clips, err = p.clips(mark.Style.Clips, box)
		if err != nil {
			return err
		}
	}
	if mark.Clip != nil {
		var entry pdfClipTextEntry
		if outlineDraw {
			for _, path := range glyphPaths {
				if len(path.Ops) == 0 {
					continue
				}
				encoded, clipErr := p.clipPath(path)
				if clipErr != nil {
					return clipErr
				}
				entry.paths = append(entry.paths, encoded.path[0])
			}
		} else {
			clipObject := object
			clipObject.Clips = nil
			clipObject.FillColor, clipObject.StrokeColor = nil, nil
			clipObject.Fill, clipObject.Stroke = new(bool), new(bool)
			*clipObject.Fill = true
			*clipObject.Stroke = false
			clipObject.Visible = nil
			entry.texts = []TextObject{clipObject}
		}
		if p.clipTexts == nil {
			p.clipTexts = make(map[*pdfgo.TextClip]pdfClipTextEntry)
		}
		p.clipTexts[mark.Clip] = entry
	}
	if outsidePage {
		return nil
	}
	if microDup && skipTextObject && microRec.matched >= 0 && microRec.matched < len(p.recentTexts) {
		prev := &p.recentTexts[microRec.matched]
		if pdfIsMicroOffsetFauxBold(prev, microRec) {
			if prev.fontBold {
				prev.obj.Weight = 700
				prev.obj.WeightSet = true
				prev.fauxBold = true
			} else if outlineDraw && outline != nil && prev.mark.Font == mark.Font && p.canPromoteMicroOffsetFirstPass(prev.objIndex, prev.box) {
				if firstPaths, ok := pdfExtractTextOutlinePaths(prev.mark, prev.widthScale, embedded, reused, imported, metrics, outline, verticalFallbackOutline, vertMap); ok && len(firstPaths) > 0 {
					for _, path := range firstPaths {
						if err := p.ctx.Err(); err != nil {
							return err
						}
						if err := p.appendPath(pdfgo.PathMark{Sequence: prev.mark.Sequence, Path: path, Style: prev.mark.Style, Fill: true, Stroke: false}); err != nil {
							return err
						}
					}
					prev.obj.Fill, prev.obj.Stroke = new(bool), new(bool)
					prev.obj.Weight = 700
					prev.obj.WeightSet = true
					prev.fauxBold = true
				}
			}
		}
	}
	if outlineDraw && (fill || outlineStroke) {
		matrix := mark.StrokeMatrix
		if matrix == (pdfgo.Matrix{}) {
			matrix = pdfgo.Identity()
		}
		strokePaint := mark.Style.Stroke
		canMergeStroke := outlineStroke && !fill && !forceOutlineFill && !verticalFallbackOutline && mark.Clip == nil && len(glyphPaths) > 1 &&
			strokePaint.Alpha >= 1 && strokePaint.Axial == nil && strokePaint.Radial == nil && strokePaint.Function == nil && strokePaint.Mesh == nil && strokePaint.Tiling == nil && strokePaint.Shading == nil
		if canMergeStroke {
			totalOps, totalPts := 0, 0
			for _, path := range glyphPaths {
				totalOps += len(path.Ops)
				totalPts += len(path.Points)
			}
			if totalOps > 0 {
				if err := p.ctx.Err(); err != nil {
					return err
				}
				merged := pdfgo.Path{Ops: make([]pdfgo.PathOp, 0, totalOps), Points: make([]pdfgo.Point, 0, totalPts)}
				for _, path := range glyphPaths {
					merged.Ops = append(merged.Ops, path.Ops...)
					merged.Points = append(merged.Points, path.Points...)
				}
				if err := p.appendPath(pdfgo.PathMark{Sequence: mark.Sequence, Path: merged, Style: mark.Style, Fill: fill, Stroke: outlineStroke, StrokeMatrix: matrix}); err != nil {
					return err
				}
			}
		} else {
			for _, path := range glyphPaths {
				if len(path.Ops) == 0 {
					continue
				}
				if err := p.ctx.Err(); err != nil {
					return err
				}
				if err := p.appendPath(pdfgo.PathMark{Sequence: mark.Sequence, Path: path, Style: mark.Style, Fill: fill, Stroke: outlineStroke, StrokeMatrix: matrix}); err != nil {
					return err
				}
			}
		}
		object.Fill, object.Stroke = new(bool), new(bool)
	}
	if len(intraDupPaths) > 0 {
		dupMatrix := intraDupMark.StrokeMatrix
		if dupMatrix == (pdfgo.Matrix{}) {
			dupMatrix = pdfgo.Identity()
		}
		for _, path := range intraDupPaths {
			if len(path.Ops) == 0 {
				continue
			}
			if err := p.ctx.Err(); err != nil {
				return err
			}
			if err := p.appendPath(pdfgo.PathMark{Sequence: intraDupMark.Sequence, Path: path, Style: intraDupMark.Style, Fill: fill, Stroke: stroke, StrokeMatrix: dupMatrix}); err != nil {
				return err
			}
		}
	}
	if skipTextObject {
		return nil
	}
	objIdx := p.objects.len()
	if !microDup && microRec.text != "" {
		if !outlineDraw && fill && !stroke && !verticalRotateText {
			firstFontBold := false
			if embedded && imported != nil && imported.resource != nil {
				firstFontBold = imported.resource.Font.Bold || basefont.NoSyntheticBold(imported.resource.Font.FontName, imported.resource.Font.FamilyName)
			} else if !embedded {
				if ext := p.lookupExternalFont(id); ext != nil {
					firstFontBold = basefont.NoSyntheticBold(ext.FontName, ext.FamilyName)
				}
				if !firstFontBold {
					if fb := p.fallbackExternalFontMetrics(id); fb != nil {
						if sfnt, ok := asSFNTFontMetrics(fb); ok {
							firstFontBold, _ = sfnt.styleFlags()
						}
					}
				}
			}
			microRec.box = box
			microRec.obj = &object
			microRec.objIndex = objIdx
			microRec.mark = mark
			microRec.widthScale = widthScale
			microRec.fontBold = firstFontBold
		}
		p.recordRecentText(microRec)
	}
	p.appendOriginObject(GraphicObject{Type: "TextObject", TextObject: &object}, p.textOrigin(mark))
	if deferMerge {
		p.objects.pendingTexts = append(p.objects.pendingTexts, pdfPendingText{
			objIdx: objIdx,
			obj:    &object,
			box:    box,
			m:      m,
			items:  deferredItems,
			clips:  mark.Style.Clips,
		})
	}
	p.report.TextObjects++
	return nil
}

// degenerateText 保留零字号或零水平缩放的逐字位置与退化字形
// 入参: mark PDF文字绘制信息
// 返回: error 转换错误
func (p *pdfImporter) degenerateText(mark pdfgo.TextMark) error {
	x, y := math.Copysign(1, mark.Size*mark.HorizontalScale), math.Copysign(1, mark.Size)
	size, scale := math.Abs(mark.Size), math.Abs(mark.HorizontalScale)
	if size == 0 {
		size, x, y = 1, 0, 0
	}
	if scale == 0 {
		scale, x = 1, 0
	}
	var clips pdfClipTextEntry
	for index, position := range mark.Positions {
		glyph := mark
		glyph.Size, glyph.HorizontalScale = size, scale
		glyph.Matrix = mark.Matrix.Mul(pdfgo.Matrix{1, 0, 0, 1, position.X, position.Y}).Mul(pdfgo.Matrix{x, 0, 0, y, 0, 0})
		glyph.Positions = []pdfgo.Point{{}}
		glyph.Glyphs = mark.Glyphs[index : index+1]
		if mark.Clip != nil {
			glyph.Clip = new(pdfgo.TextClip)
		}
		if err := p.text(glyph); err != nil {
			return err
		}
		if glyph.Clip != nil {
			part := p.clipTexts[glyph.Clip]
			clips.texts = append(clips.texts, part.texts...)
			clips.paths = append(clips.paths, part.paths...)
			delete(p.clipTexts, glyph.Clip)
		}
	}
	if mark.Clip != nil {
		if p.clipTexts == nil {
			p.clipTexts = make(map[*pdfgo.TextClip]pdfClipTextEntry)
		}
		p.clipTexts[mark.Clip] = clips
	}
	return nil
}

// resolveDirectTextOutlines 在内置字体后端下直接提取文本图元的缓存字形轮廓与坐标变换
// 入参: mark 文本图元, stroke 是否用于描边
// 返回: []GeometryPath 原始毫米字形轮廓, []pdfgo.Matrix 各字形到PDF坐标系的变换, bool 是否命中快路, error 字体解析错误
func (p *pdfImporter) resolveDirectTextOutlines(mark pdfgo.TextMark, stroke bool) ([]GeometryPath, []pdfgo.Matrix, bool, error) {
	font := mark.Font
	if font == nil || font.Subtype == "Type3" || mark.Size == 0 || mark.HorizontalScale == 0 || len(mark.Glyphs) == 0 || len(mark.Glyphs) != len(mark.Positions) {
		return nil, nil, false, nil
	}
	if p.editor == nil || !canShareImportedFont(p.editor.backends) {
		return nil, nil, false, nil
	}
	if mark.Size < 0 || mark.HorizontalScale < 0 {
		x, y := math.Copysign(1, mark.Size*mark.HorizontalScale), math.Copysign(1, mark.Size)
		mark.Matrix = mark.Matrix.Mul(pdfgo.Matrix{x, 0, 0, y, 0, 0})
		mark.Size, mark.HorizontalScale = math.Abs(mark.Size), math.Abs(mark.HorizontalScale)
		positions := make([]pdfgo.Point, len(mark.Positions))
		for i, pos := range mark.Positions {
			positions[i] = pdfgo.Point{X: pos.X * x, Y: pos.Y * y}
		}
		mark.Positions = positions
	}
	const unit = 25.4 / 72
	sizeMM := mark.Size * unit
	embedded := len(font.Program) != 0
	var imported *pdfImportedFont
	var extEntry *pdfSharedExternalFontEntry
	var metrics FontMetrics
	var outline FontOutlines
	reused, symbol := false, false
	if embedded {
		if font.ProgramType != "FontFile" && font.ProgramType != "FontFile2" && font.ProgramType != "OpenType" && font.ProgramType != "Type1C" && font.ProgramType != "CIDFontType0C" {
			return nil, nil, false, nil
		}
		var err error
		imported, err = p.importedFont(font)
		if err != nil {
			return nil, nil, false, err
		}
		if imported == nil || imported.repairLimit != 0 {
			return nil, nil, false, nil
		}
		var ok bool
		metrics = imported.metrics
		outline, ok = metrics.(FontOutlines)
		if !ok || outline == nil {
			return nil, nil, false, nil
		}
	} else {
		imported = p.embeddedTextFont(font, mark.Glyphs)
		if imported == nil {
			var err error
			imported, err = p.symbolFont(font)
			if err != nil {
				return nil, nil, false, err
			}
			symbol = imported != nil
		}
		if imported != nil {
			reused, embedded = true, true
			metrics = imported.metrics
			var ok bool
			outline, ok = metrics.(FontOutlines)
			if !ok || outline == nil {
				return nil, nil, false, nil
			}
		} else {
			if font.Vertical || font.MissingWidths || font.Recovered {
				return nil, nil, false, nil
			}
			if font.Subtype == "Type0" {
				for _, g := range mark.Glyphs {
					if g.Text == "" && g.Name != ".notdef" {
						return nil, nil, false, nil
					}
				}
			}
			entry, external, err := p.fallbackExternalFontByPDF(font, stroke)
			if err != nil {
				return nil, nil, false, err
			}
			if entry == nil || entry.missing || entry.metrics == nil || external == nil || external.Bold || external.Italic {
				return nil, nil, false, nil
			}
			if font.Dictionary != nil && font.Dictionary["Widths"] != nil {
				if _, changed := pdfSimpleFontWidthScales(font, mark.Glyphs, entry.metrics); changed {
					return nil, nil, false, nil
				}
			}
			var ok bool
			metrics = entry.metrics
			outline, ok = metrics.(FontOutlines)
			if !ok || outline == nil {
				return nil, nil, false, nil
			}
			extEntry = entry
		}
	}
	diagnostics, hasDiag := outline.(FontGlyphDiagnostics)
	outlines := make([]GeometryPath, 0, len(mark.Glyphs))
	transforms := make([]pdfgo.Matrix, 0, len(mark.Glyphs))
	for i, glyph := range mark.Glyphs {
		if err := p.ctx.Err(); err != nil {
			return nil, nil, false, err
		}
		var gid uint16
		if embedded {
			if reused {
				if symbol {
					gid = imported.type1Glyphs[glyph.Name]
				} else {
					if utf8.RuneCountInString(glyph.Text) != 1 {
						return nil, nil, false, nil
					}
					char, _ := utf8.DecodeRuneInString(glyph.Text)
					gid = metrics.GlyphIndex(char)
				}
			} else if font.ProgramType == "FontFile" {
				gid = imported.type1Glyphs[glyph.Name]
			} else if glyph.HasID {
				gid = glyph.ID
			} else {
				if glyph.Name == ".notdef" {
					gid = 0
				} else {
					if utf8.RuneCountInString(glyph.Text) != 1 {
						return nil, nil, false, nil
					}
					char, _ := utf8.DecodeRuneInString(glyph.Text)
					gid = metrics.GlyphIndex(char)
					if gid == 0 && char != 0 {
						return nil, nil, false, nil
					}
				}
			}
			if gid >= metrics.NumGlyphs() {
				return nil, nil, false, nil
			}
		} else {
			if glyph.Name == ".notdef" || glyph.HasID || utf8.RuneCountInString(glyph.Text) != 1 {
				return nil, nil, false, nil
			}
			char, _ := utf8.DecodeRuneInString(glyph.Text)
			gid = metrics.GlyphIndex(char)
			if gid == 0 && char != 0 {
				return nil, nil, false, nil
			}
		}
		if hasDiag && p.cachedGlyphWarning(diagnostics, metrics, gid) != nil {
			return nil, nil, false, nil
		}
		var gPath GeometryPath
		var err error
		if embedded && imported != nil {
			gPath, err = imported.cachedGlyphOutline(outline, gid, sizeMM)
		} else {
			gPath, err = extEntry.cachedGlyphOutline(outline, gid, sizeMM)
		}
		if err != nil {
			return nil, nil, false, err
		}
		if len(gPath) == 0 {
			continue
		}
		origin := mark.Positions[i]
		outlines = append(outlines, gPath)
		transforms = append(transforms, mark.Matrix.Mul(pdfgo.Matrix{mark.HorizontalScale / unit, 0, 0, -1 / unit, origin.X, origin.Y}))
	}
	return outlines, transforms, true, nil
}

// disjointText 检查实际字形轮廓是否互不相交，允许无重叠挖空文字直接保留
// 入参: node 隐式文字组
// 返回: bool 是否互不相交, error 轮廓编译错误
func (p *pdfImporter) disjointText(node pdfCompositeNode) (bool, error) {
	cache := p.compositingCache()
	key := node.groupCacheKey()
	if result, found := cache.textDisjoint[key]; found {
		return result, nil
	}
	geometry, err := p.renderer.Geometry()
	if err != nil {
		return false, err
	}
	defaultGeom := false
	switch geometry.(type) {
	case DefaultBackend, *DefaultBackend:
		defaultGeom = true
	}
	defaultComp := false
	switch p.editor.Backends().Compiler.(type) {
	case DefaultBackend, *DefaultBackend, OFDCompiler, *OFDCompiler:
		defaultComp = true
	}
	var inverse pdfgo.Matrix
	var boxes []Box
	for _, child := range node.children {
		mark := child.text
		if mark == nil {
			mark = child.glyph
		}
		if mark == nil || len(mark.Glyphs) != 1 {
			return false, nil
		}
		if inverse == (pdfgo.Matrix{}) {
			var ok bool
			inverse, ok = p.matrix.Mul(mark.Matrix).Inverse()
			if !ok {
				return false, nil
			}
		}
		var box Box
		fast := false
		if defaultGeom && defaultComp && child.group == nil && child.text != nil {
			style, fill, stroke := child.style()
			if fill && !stroke && style.Clips == nil {
				outlines, transforms, handled, err := p.resolveDirectTextOutlines(*child.text, false)
				if err != nil {
					return false, err
				}
				if handled {
					fast = true
					for i, gPath := range outlines {
						pageMat := p.matrix.Mul(transforms[i])
						pagePath, err := geometry.Transform(gPath, MatrixFromValues([6]float64(pageMat)))
						if err != nil {
							return false, err
						}
						pageBounds, err := geometry.Bounds(pagePath)
						if err != nil {
							return false, err
						}
						if pageBounds.W <= 0 || pageBounds.H <= 0 || pageBounds.X >= p.pageWidth || pageBounds.Y >= p.pageHeight || pageBounds.X+pageBounds.W <= 0 || pageBounds.Y+pageBounds.H <= 0 {
							continue
						}
						textPath, err := geometry.Transform(pagePath, MatrixFromValues([6]float64(inverse)))
						if err != nil {
							return false, err
						}
						bounds, err := geometry.Bounds(textPath)
						if err != nil {
							return false, err
						}
						box = unionTextBox(box, bounds)
					}
				}
			}
			if !fast && (fill || stroke) {
				var scenes []*RasterPage
				covOK := true
				for _, doStroke := range [2]bool{false, true} {
					if doStroke && !stroke || !doStroke && !fill {
						continue
					}
					cov, err := p.compileCoverage(child, doStroke)
					if err != nil {
						return false, err
					}
					if cov.clip != nil {
						covOK = false
						break
					}
					if cov.scene != nil {
						scenes = append(scenes, cov.scene)
					}
				}
				if covOK {
					fast = true
					for _, scene := range scenes {
						for _, command := range scene.Commands {
							path, err := rasterCommandGeometry(geometry, command)
							if err != nil {
								return false, err
							}
							path, err = geometry.Transform(path, MatrixFromValues([6]float64(inverse)))
							if err != nil {
								return false, err
							}
							bounds, err := geometry.Bounds(path)
							if err != nil {
								return false, err
							}
							box = unionTextBox(box, bounds)
						}
					}
				}
			}
		}
		if !fast {
			scene, _, err := p.compileGroup(func(local *pdfImporter) error {
				if child.group != nil {
					return child.coverage(local, false)
				}
				_, fill, stroke := child.style()
				if fill {
					if err := child.coverage(local, false); err != nil {
						return err
					}
				}
				if stroke {
					return child.coverage(local, true)
				}
				return nil
			})
			if err != nil {
				return false, err
			}
			if scene == nil {
				continue
			}
			for _, command := range scene.Commands {
				path, err := rasterCommandGeometry(geometry, command)
				if err != nil {
					return false, err
				}
				path, err = geometry.Transform(path, MatrixFromValues([6]float64(inverse)))
				if err != nil {
					return false, err
				}
				bounds, err := geometry.Bounds(path)
				if err != nil {
					return false, err
				}
				box = unionTextBox(box, bounds)
			}
		}
		if box.W <= 0 || box.H <= 0 {
			continue
		}
		for _, previous := range boxes {
			if box.X < previous.X+previous.W && previous.X < box.X+box.W && box.Y < previous.Y+previous.H && previous.Y < box.Y+box.H {
				if cache.textDisjoint == nil {
					cache.textDisjoint = make(map[pdfGroupCacheKey]bool)
				}
				cache.textDisjoint[key] = false
				return false, nil
			}
		}
		boxes = append(boxes, box)
	}
	if cache.textDisjoint == nil {
		cache.textDisjoint = make(map[pdfGroupCacheKey]bool)
	}
	cache.textDisjoint[key] = true
	return true, nil
}

// shapePDFText 使用导入字体塑形注释文字，将毫米坐标约定转换为PDF文字空间方向
// 入参: ctx 取消上下文, source 源字体, text 单行原文, rightToLeft 段落方向
// 返回: []pdfgo.ShapedGlyph 千分之一字号的定位字形, error 字体、塑形或取消错误
func (p *pdfImporter) shapePDFText(ctx context.Context, source *pdfgo.Font, text string, rightToLeft bool) ([]pdfgo.ShapedGlyph, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(source.Program) == 0 {
		return nil, &pdfgo.UnsupportedError{Feature: "annotation shaping without embedded font"}
	}
	font, err := p.importedFont(source)
	if err != nil {
		return nil, err
	}
	shaper, ok := font.metrics.(FontShaperOptions)
	if !ok {
		return nil, &pdfgo.UnsupportedError{Feature: "annotation text shaping backend"}
	}
	options := TextShapeOptions{Bidi: true}
	if rightToLeft {
		options.Direction = "rtl"
	}
	glyphs, err := shaper.ShapeTextWithOptions(text, 1000, options)
	if err != nil {
		return nil, err
	}
	result := make([]pdfgo.ShapedGlyph, len(glyphs))
	units := float64(font.metrics.UnitsPerEm())
	if units <= 0 {
		return nil, fmt.Errorf("invalid annotation font units")
	}
	for i, glyph := range glyphs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result[i] = pdfgo.ShapedGlyph{ID: glyph.Glyph, Cluster: glyph.Cluster, VisualOrder: glyph.VisualOrder, X: glyph.X, Y: -glyph.Y, Advance: glyph.Advance, Width: float64(font.metrics.GlyphAdvance(glyph.Glyph)) * 1000 / units}
	}
	return result, ctx.Err()
}

// embeddedTextFont 匹配同名内嵌字体，仅复用唯一且覆盖全部字符的字形程序
// 入参: source 外部字体, glyphs 当前文字字形
// 返回: *pdfImportedFont 可复用字体，无可靠匹配时为空
func (p *pdfImporter) embeddedTextFont(source *pdfgo.Font, glyphs []pdfgo.Glyph) *pdfImportedFont {
	name := codecpdf.EmbeddedFontName(source.Name)
	if name == "" || len(glyphs) == 0 {
		return nil
	}
	var matched *pdfImportedFont
	for _, imported := range p.fonts {
		if codecpdf.EmbeddedFontName(imported.resource.Font.FontName) != name {
			continue
		}
		if matched != nil && matched.checksum != imported.checksum {
			return nil
		}
		matched = imported
	}
	if matched == nil {
		return nil
	}
	boundsProvider, hasBounds := matched.metrics.(FontGlyphBounds)
	outlineProvider, hasOutline := matched.metrics.(FontOutlines)
	for _, glyph := range glyphs {
		if glyph.Name == ".notdef" || utf8.RuneCountInString(glyph.Text) != 1 {
			return nil
		}
		char, _ := utf8.DecodeRuneInString(glyph.Text)
		id := matched.metrics.GlyphIndex(char)
		if id == 0 || id >= matched.metrics.NumGlyphs() || matched.repairLimit != 0 && id >= matched.repairLimit {
			return nil
		}
		if !unicode.IsSpace(char) {
			if hasBounds {
				gb, err := p.cachedGlyphBounds(boundsProvider, matched.metrics, id, 1000)
				if err != nil || gb.W <= 0 && gb.H <= 0 {
					return nil
				}
			} else if hasOutline {
				path, err := matched.cachedGlyphOutline(outlineProvider, id, 1000)
				if err != nil || len(path) == 0 {
					return nil
				}
			}
		}
	}
	return matched
}

// cachedGlyphBounds 缓存工作Goroutine私有的单位字号字形设计包围盒，内置SFNT直接使用指针键免接口装箱
// 入参: provider 字形边界接口, metrics 字体度量, gid 字形编号, size 毫米字号
// 返回: Box 缩放后字形包围盒, error 轮廓错误
func (p *pdfImporter) cachedGlyphBounds(provider FontGlyphBounds, metrics FontMetrics, gid uint16, size float64) (Box, error) {
	sfnt, ok := asSFNTFontMetrics(metrics)
	if !ok || sfnt.SFNT == nil || metrics == nil || metrics.UnitsPerEm() <= 0 || size <= 0 {
		return provider.GlyphBounds(gid, size)
	}
	if cached, hit := sfnt.cachedGlyphBounds(gid, size); hit {
		return cached, nil
	}
	key := pdfGlyphBoundsKey{sfnt: sfnt.SFNT, gid: gid}
	if cached, ok := p.glyphUnitBounds[key]; ok {
		if cached.err != nil {
			return Box{}, cached.err
		}
		if cached.unitBox == (Box{}) {
			return Box{}, nil
		}
		scale := size / cached.upem
		return Box{X: cached.unitBox.X * scale, Y: cached.unitBox.Y * scale, W: cached.unitBox.W * scale, H: cached.unitBox.H * scale}, nil
	}
	upem := float64(metrics.UnitsPerEm())
	unitBox, err := provider.GlyphBounds(gid, upem)
	if p.glyphUnitBounds == nil {
		p.glyphUnitBounds = make(map[pdfGlyphBoundsKey]pdfCachedGlyphBounds, 64)
	}
	p.glyphUnitBounds[key] = pdfCachedGlyphBounds{unitBox: unitBox, upem: upem, err: err}
	if err != nil || unitBox == (Box{}) {
		return Box{}, err
	}
	scale := size / upem
	return Box{X: unitBox.X * scale, Y: unitBox.Y * scale, W: unitBox.W * scale, H: unitBox.H * scale}, nil
}

// cachedGlyphWarning 在工作Goroutine私有无锁映射中缓存字形hinting诊断结果，内置SFNT采用指针键消除锁争用与接口装箱
// 入参: diag 字形诊断接口, metrics 字体度量, gid 字形编号
// 返回: error 诊断错误，无告警时为nil
func (p *pdfImporter) cachedGlyphWarning(diag FontGlyphDiagnostics, metrics FontMetrics, gid uint16) error {
	var key pdfGlyphWarnKey
	if sfnt, ok := asSFNTFontMetrics(metrics); ok && sfnt.SFNT != nil {
		key = pdfGlyphWarnKey{sfnt: sfnt.SFNT, gid: gid}
	} else {
		key = pdfGlyphWarnKey{diag: diag, gid: gid}
	}
	if err, ok := p.glyphWarnings[key]; ok {
		return err
	}
	err := diag.GlyphWarning(gid)
	if p.glyphWarnings == nil {
		p.glyphWarnings = make(map[pdfGlyphWarnKey]error, 64)
	}
	p.glyphWarnings[key] = err
	return err
}

// sharedFontRefKey 提取主文档不可变PDF间接引用组合键，使跨工作Goroutine字体去重O(1)命中并跳过表拆解
// 入参: source PDF源字体
// 返回: pdfSharedFontRefKey 引用组合键, bool 是否满足安全引用去重条件
func (p *pdfImporter) sharedFontRefKey(source *pdfgo.Font) (pdfSharedFontRefKey, bool) {
	if p.hasReferenceDocuments() || p.reader == nil || source == nil || source.Recovered || source.Dictionary == nil {
		return pdfSharedFontRefKey{}, false
	}
	dict := source.Dictionary
	key := pdfSharedFontRefKey{
		name:        source.Name,
		subtype:     source.Subtype,
		programType: source.ProgramType,
		progLen:     len(source.Program),
		strict:      p.warning == nil,
	}
	if obj := dict["ToUnicode"]; obj != nil {
		ref, ok := obj.(pdfgo.Reference)
		if !ok {
			return pdfSharedFontRefKey{}, false
		}
		key.toUnicodeRef = ref
	}
	if obj := dict["Encoding"]; obj != nil {
		switch v := obj.(type) {
		case pdfgo.Name:
			key.encodingName = v
		case pdfgo.Reference:
			key.encodingRef = v
		default:
			return pdfSharedFontRefKey{}, false
		}
	}
	if source.Subtype == "Type0" {
		dfObj := dict["DescendantFonts"]
		resolved, err := p.reader.Resolve(dfObj)
		if err != nil {
			return pdfSharedFontRefKey{}, false
		}
		list, ok := resolved.(pdfgo.Array)
		if !ok || len(list) == 0 {
			return pdfSharedFontRefKey{}, false
		}
		descendant, err := p.reader.Resolve(list[0])
		if err != nil {
			return pdfSharedFontRefKey{}, false
		}
		descDict, ok := descendant.(pdfgo.Dictionary)
		if !ok {
			return pdfSharedFontRefKey{}, false
		}
		dict = descDict
		if obj := dict["CIDToGIDMap"]; obj != nil {
			switch v := obj.(type) {
			case pdfgo.Name:
				key.cidToGIDName = v
			case pdfgo.Reference:
				key.cidToGIDRef = v
			default:
				return pdfSharedFontRefKey{}, false
			}
		}
	}
	descRef := source.DescriptorRef()
	progRef := source.ProgramRef()
	if descRef != (pdfgo.Reference{}) && progRef != (pdfgo.Reference{}) {
		key.descRef, key.progRef = descRef, progRef
		return key, true
	}
	if descRef == (pdfgo.Reference{}) {
		ref, ok := dict["FontDescriptor"].(pdfgo.Reference)
		if !ok || ref == (pdfgo.Reference{}) {
			return pdfSharedFontRefKey{}, false
		}
		descRef = ref
	}
	key.descRef = descRef
	resolvedDesc, err := p.reader.Resolve(descRef)
	if err != nil {
		return pdfSharedFontRefKey{}, false
	}
	descDict, ok := resolvedDesc.(pdfgo.Dictionary)
	if !ok {
		return pdfSharedFontRefKey{}, false
	}
	if progRef == (pdfgo.Reference{}) {
		var progObj pdfgo.Object
		switch source.ProgramType {
		case "FontFile":
			progObj = descDict["FontFile"]
		case "FontFile2":
			progObj = descDict["FontFile2"]
		default:
			if descDict["FontFile3"] != nil {
				progObj = descDict["FontFile3"]
			} else if descDict["FontFile2"] != nil {
				progObj = descDict["FontFile2"]
			} else {
				progObj = descDict["FontFile"]
			}
		}
		ref, ok := progObj.(pdfgo.Reference)
		if !ok || ref == (pdfgo.Reference{}) {
			return pdfSharedFontRefKey{}, false
		}
		progRef = ref
	}
	key.progRef = progRef
	return key, true
}

// importedFont 按PDF间接引用和内容摘要复用内嵌字体单遍封装解析结果，失败结果不进入缓存
// 入参: source 源字体
// 返回: *pdfImportedFont 只读导入字体, error 字体程序或后端错误
func (p *pdfImporter) importedFont(source *pdfgo.Font) (*pdfImportedFont, error) {
	if cached := p.fonts[source]; cached != nil {
		return cached, nil
	}
	refKey, hasRefKey := p.sharedFontRefKey(source)
	if hasRefKey {
		if cached, ok := p.fontsByRef[refKey]; ok && cached.font != nil {
			if cached.programRecovered {
				if err := p.preservePDFObject(p.ctx, "Font", source.Dictionary); err != nil {
					return nil, err
				}
				if p.warning != nil {
					p.warning(pdfgo.Diagnostic{Message: fmt.Sprintf("PDF font %s container and metrics normalized from embedded program; original glyph IDs retained", source.Name)})
				}
			}
			if cached.repairLocations && p.warning != nil {
				p.warning(pdfgo.Diagnostic{Message: fmt.Sprintf("PDF font %s has invalid glyph locations; index rebuilt with original glyph IDs", source.Name)})
			}
			if p.fonts == nil {
				p.fonts = make(map[*pdfgo.Font]*pdfImportedFont)
			}
			p.fonts[source] = cached.font
			return cached.font, nil
		}
	}
	reuseShared := func(existing *pdfSharedFontEntry) (*pdfImportedFont, error) {
		if source.Recovered || existing.programRecovered {
			if err := p.preservePDFObject(p.ctx, "Font", source.Dictionary); err != nil {
				return nil, err
			}
		}
		if existing.programRecovered && p.warning != nil {
			p.warning(pdfgo.Diagnostic{Message: fmt.Sprintf("PDF font %s container and metrics normalized from embedded program; original glyph IDs retained", source.Name)})
		}
		if existing.repairLocations && p.warning != nil {
			p.warning(pdfgo.Diagnostic{Message: fmt.Sprintf("PDF font %s has invalid glyph locations; index rebuilt with original glyph IDs", source.Name)})
		}
		if p.fonts == nil {
			p.fonts = make(map[*pdfgo.Font]*pdfImportedFont)
		}
		p.fonts[source] = existing.font
		if hasRefKey {
			if p.fontsByRef == nil {
				p.fontsByRef = make(map[pdfSharedFontRefKey]pdfWorkerRefFont)
			}
			p.fontsByRef[refKey] = pdfWorkerRefFont{font: existing.font, programRecovered: existing.programRecovered, repairLocations: existing.repairLocations}
		}
		return existing.font, nil
	}
	var sharedEntry *pdfSharedFontEntry
	var sourceKey pdfSharedSourceKey
	var sharedKey pdfSharedFontKey
	registeredRef := false
	registeredEntry := false
	var precomputedGlyphMap map[rune]uint16
	useShared := p.sharedFonts != nil && canShareImportedFont(p.editor.backends)
	if useShared {
		sourceKey = pdfSharedSourceKey{source: source, strict: p.warning == nil}
		for {
			if p.ctx != nil {
				if err := p.ctx.Err(); err != nil {
					return nil, err
				}
			}
			p.sharedFonts.mu.Lock()
			if p.sharedFonts.bySource == nil {
				p.sharedFonts.bySource = make(map[pdfSharedSourceKey]*pdfSharedFontEntry)
			}
			var existing *pdfSharedFontEntry
			var ok bool
			if hasRefKey {
				if p.sharedFonts.byRef == nil {
					p.sharedFonts.byRef = make(map[pdfSharedFontRefKey]*pdfSharedFontEntry)
				}
				existing, ok = p.sharedFonts.byRef[refKey]
			}
			if !ok {
				existing, ok = p.sharedFonts.bySource[sourceKey]
			}
			if !ok {
				sharedEntry = &pdfSharedFontEntry{done: make(chan struct{})}
				p.sharedFonts.bySource[sourceKey] = sharedEntry
				if hasRefKey {
					p.sharedFonts.byRef[refKey] = sharedEntry
					registeredRef = true
				}
			}
			p.sharedFonts.mu.Unlock()
			if !ok {
				break
			}
			if p.ctx != nil {
				select {
				case <-existing.done:
				case <-p.ctx.Done():
					return nil, p.ctx.Err()
				}
			} else {
				<-existing.done
			}
			if existing.err != nil {
				if (errors.Is(existing.err, context.Canceled) || errors.Is(existing.err, context.DeadlineExceeded)) && (p.ctx == nil || p.ctx.Err() == nil) {
					continue
				}
				return nil, existing.err
			}
			if existing.font != nil {
				return reuseShared(existing)
			}
		}
	}
	finishShared := func(font *pdfImportedFont, recovered, locations bool, err error) {
		if sharedEntry == nil {
			return
		}
		if err != nil || font == nil {
			p.sharedFonts.mu.Lock()
			if p.sharedFonts.bySource[sourceKey] == sharedEntry {
				delete(p.sharedFonts.bySource, sourceKey)
			}
			if registeredRef && p.sharedFonts.byRef[refKey] == sharedEntry {
				delete(p.sharedFonts.byRef, refKey)
			}
			if registeredEntry && p.sharedFonts.entries[sharedKey] == sharedEntry {
				delete(p.sharedFonts.entries, sharedKey)
			}
			p.sharedFonts.mu.Unlock()
		}
		sharedEntry.font = font
		sharedEntry.programRecovered = recovered
		sharedEntry.repairLocations = locations
		sharedEntry.err = err
		close(sharedEntry.done)
		sharedEntry = nil
	}
	defer func() {
		if sharedEntry != nil {
			finishShared(nil, false, false, nil)
		}
	}()
	_, descWeight, _, _, descBold, descItalic, descErr := p.pdfFontDescriptorInfo(source)
	if descErr != nil {
		finishShared(nil, false, false, descErr)
		return nil, descErr
	}
	var preTables map[string][]byte
	var preBaseData []byte
	preRecovered := false
	preWrapped := false
	var srcProgramSum [16]byte
	hasSrcProgramSum := false
	if sharedEntry != nil {
		var glyphMapSum [16]byte
		hasGlyphMap := false
		keyValid := true
		needsGlyphMap := source.ProgramType == "FontFile" || source.ProgramType == "Type1C" || source.ProgramType == "CIDFontType0C" || pdfIsBareCFF(source.Program)
		if !needsGlyphMap {
			var extractErr error
			preTables, preBaseData, preRecovered, preWrapped, extractErr = pdfExtractEmbeddedTables(source.Program, p.warning != nil)
			if extractErr != nil {
				needsGlyphMap = true
				preTables, preBaseData, preRecovered, preWrapped = nil, nil, false, false
			} else {
				needsGlyphMap = pdfTablesNeedGlyphMap(preTables, source.Subtype, preRecovered)
			}
		}
		if needsGlyphMap {
			var ok bool
			precomputedGlyphMap, glyphMapSum, hasGlyphMap, ok = pdfSharedFontGlyphMap(p.ctx, source)
			if !ok {
				if err := p.ctx.Err(); err != nil {
					finishShared(nil, false, false, err)
					return nil, err
				}
				keyValid = false
			}
		}
		if keyValid {
			srcProgramSum = pdfFastHash128(source.Program)
			hasSrcProgramSum = true
			sharedKey = pdfSharedFontKey{sum: srcProgramSum, size: len(source.Program), name: source.Name, subtype: source.Subtype, programType: source.ProgramType, glyphMapSum: glyphMapSum, hasGlyphMap: hasGlyphMap, descWeight: descWeight, descBold: descBold, descItalic: descItalic, strict: p.warning == nil}
			for {
				if p.ctx != nil {
					if err := p.ctx.Err(); err != nil {
						finishShared(nil, false, false, err)
						return nil, err
					}
				}
				p.sharedFonts.mu.Lock()
				existing, ok := p.sharedFonts.entries[sharedKey]
				if !ok {
					p.sharedFonts.entries[sharedKey] = sharedEntry
					registeredEntry = true
				}
				p.sharedFonts.mu.Unlock()
				if !ok {
					break
				}
				if p.ctx != nil {
					select {
					case <-existing.done:
					case <-p.ctx.Done():
						err := p.ctx.Err()
						finishShared(nil, false, false, err)
						return nil, err
					}
				} else {
					<-existing.done
				}
				if existing.err != nil {
					if (errors.Is(existing.err, context.Canceled) || errors.Is(existing.err, context.DeadlineExceeded)) && (p.ctx == nil || p.ctx.Err() == nil) {
						continue
					}
					finishShared(nil, false, false, existing.err)
					return nil, existing.err
				}
				if existing.font != nil {
					finishShared(existing.font, existing.programRecovered, existing.repairLocations, nil)
					return reuseShared(existing)
				}
			}
		}
	}
	result := &pdfImportedFont{}
	program, repair, type1Glyphs, programRecovered, err := pdfBuildEmbeddedFontProgram(p.ctx, source, descWeight, descBold, descItalic, p.warning != nil, p.warning == nil, preTables, preBaseData, preRecovered, preWrapped, precomputedGlyphMap)
	if err != nil {
		finishShared(nil, false, false, err)
		return nil, err
	}
	result.type1Glyphs = type1Glyphs
	if p.editor.backends.FontResources == nil {
		err = fmt.Errorf("PDF font %s resource: %w", source.Name, ErrBackendUnavailable)
		finishShared(nil, false, false, err)
		return nil, err
	}
	if p.editor.backends.Fonts == nil {
		err = fmt.Errorf("PDF font backend unavailable")
		finishShared(nil, false, false, err)
		return nil, err
	}
	var programSum [16]byte
	if hasSrcProgramSum && len(program) == len(source.Program) && (len(program) == 0 || unsafe.SliceData(program) == unsafe.SliceData(source.Program) || bytes.Equal(program, source.Program)) {
		programSum = srcProgramSum
	} else {
		programSum = pdfFastHash128(program)
	}
	key := pdfFontProgramKey{checksum: programSum, name: source.Name, descBold: descBold, descItalic: descItalic}
	if cached := p.fontPrograms[key]; cached != nil {
		result.resource, result.metrics, result.checksum = cached.resource, cached.metrics, cached.checksum
	} else {
		result.resource, err = openFontResourceWithDigest(p.editor.backends.FontResources, FontFile{Name: source.Name + ".ttf", Data: program}, 0, [32]byte{}, true)
		if err != nil {
			err = fmt.Errorf("PDF font %s resource: %w", source.Name, err)
			finishShared(nil, false, false, err)
			return nil, err
		}
		if descBold && !result.resource.Font.Bold {
			result.resource.Font.Bold = true
		}
		if descItalic && !result.resource.Font.Italic {
			result.resource.Font.Italic = true
		}
		if len(result.resource.Data) == len(program) && (len(program) == 0 || unsafe.SliceData(result.resource.Data) == unsafe.SliceData(program) || bytes.Equal(result.resource.Data, program)) {
			var d [32]byte
			copy(d[:16], programSum[:])
			binary.LittleEndian.PutUint64(d[16:24], uint64(len(program)))
			d[24] = 0x5A
			result.checksum = d
		} else {
			result.checksum = pdfFastDigest32(result.resource.Data)
		}
		result.metrics, err = openFontMetricsFromResource(p.editor.backends.Fonts, result.resource, [32]byte{}, true)
		if err != nil {
			err = fmt.Errorf("PDF font %s metrics: %w", source.Name, err)
			finishShared(nil, false, false, err)
			return nil, err
		}
		if _, ok := result.metrics.(FontOutlines); !ok {
			err = fmt.Errorf("PDF font backend does not provide glyph outlines")
			finishShared(nil, false, false, err)
			return nil, err
		}
	}
	result.repairLimit = repair.MetricsLimit
	finishShared(result, programRecovered, repair.Locations, nil)
	if source.Recovered || programRecovered {
		if err := p.preservePDFObject(p.ctx, "Font", source.Dictionary); err != nil {
			return nil, err
		}
	}
	if programRecovered {
		p.warning(pdfgo.Diagnostic{Message: fmt.Sprintf("PDF font %s container and metrics normalized from embedded program; original glyph IDs retained", source.Name)})
	}
	if repair.Locations {
		p.warning(pdfgo.Diagnostic{Message: fmt.Sprintf("PDF font %s has invalid glyph locations; index rebuilt with original glyph IDs", source.Name)})
	}
	if p.fonts == nil {
		p.fonts = make(map[*pdfgo.Font]*pdfImportedFont)
	}
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	if p.fontPrograms == nil {
		p.fontPrograms = make(map[pdfFontProgramKey]*pdfImportedFont)
	}
	p.fontPrograms[key] = result
	p.fonts[source] = result
	if hasRefKey {
		if p.fontsByRef == nil {
			p.fontsByRef = make(map[pdfSharedFontRefKey]pdfWorkerRefFont)
		}
		p.fontsByRef[refKey] = pdfWorkerRefFont{font: result, programRecovered: programRecovered, repairLocations: repair.Locations}
	}
	return result, nil
}

// symbolFont 加载标准符号字体，保留原字形编号和源字形名称
// 入参: source 未嵌入的PDF字体
// 返回: *pdfImportedFont 可用的符号字体，无匹配时为空, error 字体或取消错误
func (p *pdfImporter) symbolFont(source *pdfgo.Font) (*pdfImportedFont, error) {
	name := codecpdf.EmbeddedFontName(source.Name)
	if source.Subtype != "Type1" || name != "Symbol" && name != "ZapfDingbats" {
		return nil, nil
	}
	if imported, ok := p.symbolFonts[source]; ok {
		return imported, nil
	}
	if p.symbolFonts == nil {
		p.symbolFonts = make(map[*pdfgo.Font]*pdfImportedFont)
	}
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	definition := &Font{ID: name, FontName: name, FamilyName: name}
	reader := &Reader{doc: &Document{}, fontResourcesRead: true, fontCache: map[string]*Font{name: definition}}
	resolved, err := p.editor.newRenderer(reader).ResolveFont(name, true)
	if err != nil || len(resolved.Data) == 0 || p.editor.backends.FontResources == nil {
		p.symbolFonts[source] = nil
		return nil, nil
	}
	program, names, err := basefont.SymbolProgram(p.ctx, resolved.Data, name)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		p.symbolFonts[source] = nil
		return nil, nil
	}
	resource, err := openFontResourceWithDigest(p.editor.backends.FontResources, FontFile{Name: name + ".ttf", Data: program}, 0, [32]byte{}, true)
	if err != nil {
		return nil, err
	}
	checksum := pdfFastDigest32(resource.Data)
	metrics, err := openFontMetricsFromResource(p.editor.backends.Fonts, resource, [32]byte{}, true)
	if err != nil {
		return nil, err
	}
	if _, ok := metrics.(FontOutlines); !ok {
		p.symbolFonts[source] = nil
		return nil, nil
	}
	result := &pdfImportedFont{resource: resource, checksum: checksum, metrics: metrics, type1Glyphs: names}
	p.symbolFonts[source] = result
	return result, nil
}

// textOrigin 获取文字对象的完整来源区段并标记替换文本区段以防止跨边界合并
// 入参: mark 文字图元
// 返回: pdfObjectOrigin 来源区段
func (p *pdfImporter) textOrigin(mark pdfgo.TextMark) pdfObjectOrigin {
	if origin, ok := p.textOrigins[mark.Replacement]; ok {
		origin.replacement = true
		return origin
	}
	return pdfObjectOrigin{sequence: mark.Sequence, replacement: mark.Replacement != nil}
}

// materializePendingText 将结构化待合并文本对象一次性格式化为OFD字符串字段
// 入参: pt 待格式化结构化文本, box 最终包围盒, items 最终字形项切片
// 返回: error 裁剪转换错误
func (p *pdfImporter) materializePendingText(pt *pdfPendingText, box Box, items []pdfTextGlyphItem) error {
	obj := pt.obj
	pdfCompactTextRuns(obj, items)
	obj.Boundary = pdfBoundary(box)
	obj.CTM = pdfMatrixNumbers(pt.m[0], pt.m[1], pt.m[2], pt.m[3], pt.m[4]-box.X, pt.m[5]-box.Y)
	if pt.clips != nil {
		clips, err := p.clips(pt.clips, box)
		if err != nil {
			return err
		}
		obj.Clips = clips
	}
	return nil
}

// finalizeTextObjects 对页内延迟格式化的结构化文本执行零反序列化单遍同行合并与一次成型OFD字符串编码
// 入参: objects 当前页面按绘制顺序排列的图形对象
// 返回: []GraphicObject 最终对象列表, int 合并减少的文本对象数量, error 裁剪或取消错误
func (p *pdfImporter) finalizeTextObjects(objects []GraphicObject) ([]GraphicObject, int, error) {
	if p.objects == nil || len(p.objects.pendingTexts) == 0 {
		return objects, 0, nil
	}
	pending := p.objects.pendingTexts
	hasDocStructure := p.structureBindings != nil && p.hasDocumentStructure()
	var output []GraphicObject
	var mapped pdfObjectBuffer
	var mergedItems []pdfTextGlyphItem
	mergedCount := 0
	pIdx := 0
	for i := 0; i < len(objects); {
		if i&255 == 0 {
			if err := p.ctx.Err(); err != nil {
				return nil, 0, err
			}
		}
		if pIdx >= len(pending) || pending[pIdx].objIdx != i {
			if output != nil {
				mapped.recordOrigin(len(output), p.objects.origin(i))
				output = append(output, objects[i])
			}
			i++
			continue
		}
		first := &pending[pIdx]
		origA := p.objects.origin(i)
		origAHasStruct := hasDocStructure || pdfOriginHasStructure(origA)
		curBox := first.box
		curLastX := pdfPendingLastX(first.items)
		curLastText := first.items[len(first.items)-1].text
		y0 := first.items[0].y
		endP := pIdx + 1
		if !origA.replacement {
			for endP < len(pending) && pending[endP].objIdx == i+(endP-pIdx) {
				nextIdx := pending[endP].objIdx
				origB := p.objects.origin(nextIdx)
				if origB.replacement {
					break
				}
				if !origA.equal(origB) && (origAHasStruct || pdfOriginHasStructure(origB)) {
					break
				}
				next := &pending[endP]
				shiftX, ok := pdfPendingCanMergePair(first, curBox, curLastX, curLastText, next)
				if !ok {
					break
				}
				if endP == pIdx+1 {
					mergedItems = append(mergedItems[:0], first.items...)
				}
				for _, item := range next.items {
					shifted := item
					shifted.x += shiftX
					shifted.y = y0
					if len(item.xs) > 0 {
						shifted.xs = make([]float64, len(item.xs))
						shifted.ys = make([]float64, len(item.ys))
						for k := range item.xs {
							shifted.xs[k] = item.xs[k] + shiftX
							shifted.ys[k] = y0
						}
					}
					mergedItems = append(mergedItems, shifted)
				}
				curBox = geometryBoxUnion(curBox, next.box, true)
				curLastX = pdfPendingLastX(mergedItems)
				curLastText = mergedItems[len(mergedItems)-1].text
				endP++
			}
		}
		if endP == pIdx+1 {
			if err := p.materializePendingText(first, first.box, first.items); err != nil {
				return nil, 0, err
			}
			if output != nil {
				mapped.recordOrigin(len(output), origA)
				output = append(output, objects[i])
			}
			pIdx++
			i++
			continue
		}
		if err := p.materializePendingText(first, curBox, mergedItems); err != nil {
			return nil, 0, err
		}
		if output == nil {
			output = append(make([]GraphicObject, 0, len(objects)), objects[:i]...)
			for _, run := range p.objects.sequences {
				if run.start >= i {
					break
				}
				mapped.sequences = append(mapped.sequences, run)
			}
		}
		mapped.recordOrigin(len(output), origA)
		output = append(output, objects[i])
		span := endP - pIdx
		mergedCount += span - 1
		pIdx = endP
		i += span
	}
	clear(pending)
	p.objects.pendingTexts = pending[:0]
	if output == nil {
		return objects, 0, nil
	}
	mapped.parts = [][]GraphicObject{output}
	mapped.size = len(output)
	*p.objects = mapped
	return output, mergedCount, nil
}

// externalFontDescriptor 从PDF字体名称与字体描述符提取家族名称及粗斜体样式
// 入参: font PDF字体定义
// 返回: string 字体家族名称, bool 是否粗体, bool 是否斜体, error 取消错误
func (p *pdfImporter) externalFontDescriptor(font *pdfgo.Font) (string, bool, bool, error) {
	family, _, bold, italic, _, _, err := p.pdfFontDescriptorInfo(font)
	return family, bold, italic, err
}

// pdfFontDescriptorInfo 解析PDF字体名称与FontDescriptor的家族名称、字重及粗斜体元数据
// 入参: font PDF字体定义
// 返回: string 家族名称, uint16 描述符字重, bool 外部字体粗体, bool 外部字体斜体, bool 内嵌字体粗体, bool 内嵌字体斜体, error 取消错误
func (p *pdfImporter) pdfFontDescriptorInfo(font *pdfgo.Font) (string, uint16, bool, bool, bool, bool, error) {
	if err := p.ctx.Err(); err != nil {
		return "", 0, false, false, false, false, err
	}
	cleanName := codecpdf.EmbeddedFontName(strings.TrimSpace(font.Name))
	family, bold, italic := basefont.SplitNameStyle(cleanName)
	bold, italic = fontNameExtraStyleFlags(cleanName, bold, italic)
	embBold, embItalic := bold, italic
	if desc := font.Descriptor; desc != nil {
		if descName := strings.TrimSpace(desc.FontName); descName != "" {
			descClean := codecpdf.EmbeddedFontName(descName)
			descFamily, descBold, descItalic := basefont.SplitNameStyle(descClean)
			descBold, descItalic = fontNameExtraStyleFlags(descClean, descBold, descItalic)
			if family == "" && descFamily != "" {
				family = descFamily
			}
			bold, italic = bold || descBold, italic || descItalic
			embBold, embItalic = embBold || descBold, embItalic || descItalic
		}
		if descFamily := strings.TrimSpace(desc.FontFamily); descFamily != "" {
			family = descFamily
		}
		var weight uint16
		if finite(desc.FontWeight) {
			if desc.FontWeight >= 100 && desc.FontWeight <= 1000 {
				weight = uint16(math.Round(desc.FontWeight))
			}
			if desc.FontWeight >= 600 {
				bold, embBold = true, true
			}
		}
		if desc.Italic || desc.Flags&(1<<6) != 0 || finite(desc.ItalicAngle) && desc.ItalicAngle != 0 {
			italic, embItalic = true, true
		}
		if desc.ForceBold || desc.Flags&(1<<18) != 0 {
			bold = true
		}
		return family, weight, bold, italic, embBold, embItalic, nil
	}
	if p.reader == nil || font.Dictionary == nil {
		return family, 0, bold, italic, embBold, embItalic, nil
	}
	dict := font.Dictionary
	if font.Subtype == "Type0" {
		if resolved, err := p.reader.Resolve(dict["DescendantFonts"]); err == nil {
			if list, ok := resolved.(pdfgo.Array); ok && len(list) > 0 {
				if descendant, err := p.reader.Resolve(list[0]); err == nil {
					if descendantDict, ok := descendant.(pdfgo.Dictionary); ok {
						dict = descendantDict
					}
				}
			}
		}
	}
	descObj := dict["FontDescriptor"]
	descRef := font.DescriptorRef()
	hasDescRef := descRef != (pdfgo.Reference{})
	if !hasDescRef {
		descRef, hasDescRef = descObj.(pdfgo.Reference)
	}
	if hasDescRef && descRef != (pdfgo.Reference{}) && !p.hasReferenceDocuments() && p.sharedFonts != nil {
		p.sharedFonts.descMu.RLock()
		meta, ok := p.sharedFonts.descByRef[descRef]
		p.sharedFonts.descMu.RUnlock()
		if ok {
			if family == "" && meta.fontName != "" {
				family = meta.fontName
			}
			if meta.family != "" {
				family = meta.family
			}
			return family, meta.weight, bold || meta.bold, italic || meta.italic, embBold || meta.embBold, embItalic || meta.embItalic, nil
		}
	}
	resolved, err := p.reader.Resolve(descObj)
	if err != nil {
		if err := p.ctx.Err(); err != nil {
			return "", 0, false, false, false, false, err
		}
		return family, 0, bold, italic, embBold, embItalic, nil
	}
	descriptor, ok := resolved.(pdfgo.Dictionary)
	if !ok {
		return family, 0, bold, italic, embBold, embItalic, nil
	}
	var meta pdfFontDescriptorMeta
	if descriptor["FontName"] != nil {
		if value, err := p.reader.Resolve(descriptor["FontName"]); err == nil {
			if name, ok := value.(pdfgo.Name); ok {
				descClean := codecpdf.EmbeddedFontName(strings.TrimSpace(string(name)))
				descFamily, descBold, descItalic := basefont.SplitNameStyle(descClean)
				descBold, descItalic = fontNameExtraStyleFlags(descClean, descBold, descItalic)
				meta.fontName = descFamily
				meta.bold = meta.bold || descBold
				meta.italic = meta.italic || descItalic
				meta.embBold = meta.embBold || descBold
				meta.embItalic = meta.embItalic || descItalic
			}
		}
	}
	if descriptor["FontFamily"] != nil {
		if value, err := p.reader.Resolve(descriptor["FontFamily"]); err == nil {
			if raw, ok := value.(pdfgo.String); ok {
				if text, err := pdfgo.DecodeTextString(raw); err == nil {
					if trimmed := strings.TrimSpace(text); trimmed != "" {
						meta.family = trimmed
					}
				}
			}
		} else if err := p.ctx.Err(); err != nil {
			return "", 0, false, false, false, false, err
		}
	}
	if descriptor["FontWeight"] != nil {
		if value, err := p.reader.Resolve(descriptor["FontWeight"]); err == nil {
			switch weight := value.(type) {
			case pdfgo.Integer:
				if weight >= 100 && weight <= 1000 {
					meta.weight = uint16(weight)
				}
				if weight >= 600 {
					meta.bold = true
					meta.embBold = true
				}
			case pdfgo.Real:
				if finite(float64(weight)) {
					if weight >= 100 && weight <= 1000 {
						meta.weight = uint16(math.Round(float64(weight)))
					}
					if float64(weight) >= 600 {
						meta.bold = true
						meta.embBold = true
					}
				}
			}
		}
	}
	if descriptor["Flags"] != nil {
		if value, err := p.reader.Resolve(descriptor["Flags"]); err == nil {
			if flags, ok := value.(pdfgo.Integer); ok {
				if flags&(1<<6) != 0 {
					meta.italic = true
					meta.embItalic = true
				}
				if flags&(1<<18) != 0 {
					meta.bold = true
				}
			}
		}
	}
	if descriptor["ItalicAngle"] != nil {
		if value, err := p.reader.Resolve(descriptor["ItalicAngle"]); err == nil {
			switch angle := value.(type) {
			case pdfgo.Integer:
				if angle != 0 {
					meta.italic = true
					meta.embItalic = true
				}
			case pdfgo.Real:
				if finite(float64(angle)) && float64(angle) != 0 {
					meta.italic = true
					meta.embItalic = true
				}
			}
		}
	}
	if err := p.ctx.Err(); err != nil {
		return "", 0, false, false, false, false, err
	}
	if hasDescRef && descRef != (pdfgo.Reference{}) && !p.hasReferenceDocuments() && p.sharedFonts != nil {
		p.sharedFonts.descMu.Lock()
		if p.sharedFonts.descByRef == nil {
			p.sharedFonts.descByRef = make(map[pdfgo.Reference]pdfFontDescriptorMeta)
		}
		p.sharedFonts.descByRef[descRef] = meta
		p.sharedFonts.descMu.Unlock()
	}
	if family == "" && meta.fontName != "" {
		family = meta.fontName
	}
	if meta.family != "" {
		family = meta.family
	}
	return family, meta.weight, bold || meta.bold, italic || meta.italic, embBold || meta.embBold, embItalic || meta.embItalic, nil
}
