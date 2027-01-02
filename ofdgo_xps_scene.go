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
	"image"
	"math"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	codecxps "github.com/xiaoqidun/ofdgo/internal/codec/xps"
	"github.com/xiaoqidun/xpsgo"
)

// xpsFontFastMetrics 缓存字体预计算度量、TrueType字形头表切片与ASCII直查表，消除重复解析与轮廓展开
type xpsFontFastMetrics struct {
	sfnt         *basefont.SFNT
	loca         []byte
	glyf         []byte
	locaFormat   uint16
	numGlyphs    uint16
	upem         float64
	ascentRatio  float64
	descentRatio float64
	isTrueType   bool
	hasASCII     bool
	asciiGID     [128]uint16
	glyphBounds  FontGlyphBounds
}

// xpsClipCacheKey 以裁剪几何指针与累计仿射矩阵标识单次遍历内的共享裁剪路径
type xpsClipCacheKey struct {
	geo *xpsgo.Geometry
	mat xpsgo.Matrix
}

// xpsClipCacheEntry 缓存单个裁剪路径的轴对齐判定、毫米外接框与序列化路径指令
type xpsClipCacheEntry struct {
	empty     bool
	isRect    bool
	rect      xpsgo.Rect
	clipBox   Box
	abbr      string
	sizeStr   string
	abbrReady bool
	evenOdd   bool
}

// xpsClipArena 按递增固定块批量分配裁剪结构节点，消除逐图元小切片堆分配
type xpsClipArena struct {
	clips     []Clips
	clipItems []Clip
	clipAreas []ClipArea
	clipPaths []PathObject
}

// xpsImportGlyphBoundsKey 以只读字体快速度量指针与字形编号标识字形无量纲边界缓存项
type xpsImportGlyphBoundsKey struct {
	fast *xpsFontFastMetrics
	gid  uint16
}

// xpsUnitBox 保存字体设计单位（每em坐标、Y轴向下）下的字形外接框
type xpsUnitBox struct {
	x0    float64
	y0    float64
	x1    float64
	y1    float64
	valid bool
}

// xpsTextScratch 保存XPS文字转换期间跨对象复用的临时切片与字符串构建缓冲
type xpsTextScratch struct {
	dxVals      []float64
	dyVals      []float64
	units       []uint16
	runes       []rune
	cgs         []CGTransform
	textBuilder strings.Builder
	gidBuilder  strings.Builder
	numBuf      []byte
	deltaBuf    []byte
}

// xpsSceneConverter 驱动单页或拼版纸面的统一场景遍历，生成OFD图形对象序列
type xpsSceneConverter struct {
	importer         *xpsImporter
	ctx              context.Context
	pageIndex        int
	objects          []GraphicObject
	arena            graphicObjectArena
	clipArena        xpsClipArena
	scratch          *xpsTextScratch
	clipCache        map[xpsClipCacheKey]xpsClipCacheEntry
	glyphBounds      map[xpsImportGlyphBoundsKey]xpsUnitBox
	fontUsage        map[string]*editorPageFontUsage
	hasPageState     bool
	pageWidth        float64
	pageHeight       float64
	pageContentBox   xpsgo.Rect
	pageBleedBox     xpsgo.Rect
	lastImageLinkGeo *xpsgo.Geometry
	lastImageLinkURI string
	lastImageLinkMat xpsgo.Matrix
}

// newXPSFontFastMetrics 预提取字体垂直比例、TrueType字形头表与ASCII字形编号直查表
// 入参: metrics 字体度量接口
// 返回: *xpsFontFastMetrics 只读快速度量缓存
func newXPSFontFastMetrics(metrics FontMetrics) *xpsFontFastMetrics {
	if metrics == nil {
		return nil
	}
	fm := &xpsFontFastMetrics{
		numGlyphs:    metrics.NumGlyphs(),
		upem:         float64(metrics.UnitsPerEm()),
		ascentRatio:  0.9,
		descentRatio: 0.25,
	}
	if fm.upem > 0 {
		asc, desc, _ := metrics.VerticalMetrics()
		if asc > 0 || desc > 0 {
			fm.ascentRatio = float64(asc) / fm.upem
			fm.descentRatio = float64(desc) / fm.upem
		}
	}
	if fm.ascentRatio < 0.5 {
		fm.ascentRatio = 0.85
	}
	if fm.descentRatio < 0.1 {
		fm.descentRatio = 0.2
	}
	for ch := range 128 {
		fm.asciiGID[ch] = metrics.GlyphIndex(rune(ch))
	}
	fm.hasASCII = true
	fm.glyphBounds, _ = metrics.(FontGlyphBounds)
	switch m := metrics.(type) {
	case sfntFontMetrics:
		fm.sfnt = m.SFNT
	case *sfntFontMetrics:
		if m != nil {
			fm.sfnt = m.SFNT
		}
	case sfntResourceMetrics:
		fm.sfnt = m.SFNT
	case *sfntResourceMetrics:
		if m != nil {
			fm.sfnt = m.SFNT
		}
	}
	if fm.sfnt != nil && fm.sfnt.IsTrueType {
		head, loca, glyf := fm.sfnt.Tables["head"], fm.sfnt.Tables["loca"], fm.sfnt.Tables["glyf"]
		if len(head) >= 52 && len(loca) > 0 && len(glyf) > 0 {
			locaFormat := binary.BigEndian.Uint16(head[50:52])
			if locaFormat <= 1 {
				fm.isTrueType = true
				fm.loca = loca
				fm.glyf = glyf
				fm.locaFormat = locaFormat
			}
		}
	}
	return fm
}

// xpsBoxFinite 判断外接矩形坐标与端点是否全部有限且尺寸为正
// 入参: b 毫米外接框
// 返回: bool 是否合法有限
func xpsBoxFinite(b Box) bool {
	return finite(b.X) && finite(b.Y) && finite(b.W) && finite(b.H) && finite(b.X+b.W) && finite(b.Y+b.H) && b.W > 0 && b.H > 0
}

// formatCompactBox 使用1纳米精度紧凑格式化OFD四参数Boundary字符串
// 入参: b 毫米外接框
// 返回: string Boundary文本
func formatCompactBox(b Box) string {
	var buf [96]byte
	out := appendCompactNumber(buf[:0], b.X)
	out = append(out, ' ')
	out = appendCompactNumber(out, b.Y)
	out = append(out, ' ')
	out = appendCompactNumber(out, b.W)
	out = append(out, ' ')
	out = appendCompactNumber(out, b.H)
	return string(out)
}

// formatClipBoundary 复用已缓存宽高文本快速拼接裁剪相对Boundary
// 入参: dx 相对横坐标, dy 相对纵坐标, sizeStr 已格式化的宽高文本
// 返回: string 裁剪Boundary文本
func formatClipBoundary(dx, dy float64, sizeStr string) string {
	var buf [96]byte
	out := appendCompactNumber(buf[:0], dx)
	out = append(out, ' ')
	out = appendCompactNumber(out, dy)
	out = append(out, ' ')
	out = append(out, sizeStr...)
	return string(out)
}

// formatRepeatedZeroDelta 按GB/T 33190-2016标准格式化全零偏移数组
// 入参: count 偏移数量
// 返回: string 紧凑零偏移数组
func formatRepeatedZeroDelta(count int) string {
	if count <= 0 {
		return ""
	}
	if count == 1 {
		return "0"
	}
	if count == 2 {
		return "0 0"
	}
	var buf [24]byte
	out := append(buf[:0], 'g', ' ')
	out = strconv.AppendInt(out, int64(count), 10)
	out = append(out, ' ', '0')
	return string(out)
}

// formatCompactDeltas 按1纳米精度量化位移数组并启用GB/T 33190-2016标准g N V游程压缩
// 入参: vals 位移浮点切片, dst 可复用字节缓冲
// 返回: string 紧凑位移数组文本, []byte 复用后的字节缓冲
func formatCompactDeltas(vals []float64, dst []byte) (string, []byte) {
	dst = dst[:0]
	var runBuf [32]byte
	var runSlice []byte
	var curBuf [32]byte
	var nBuf [20]byte
	runCount := 0
	first := true
	for _, v := range vals {
		cur := appendCompactNumber(curBuf[:0], v)
		if runCount > 0 && bytes.Equal(runSlice, cur) {
			runCount++
			continue
		}
		if runCount > 0 {
			if !first {
				dst = append(dst, ' ')
			}
			first = false
			if runCount >= 3 {
				nBytes := strconv.AppendInt(nBuf[:0], int64(runCount), 10)
				if 3+len(nBytes)+len(runSlice) < runCount*(len(runSlice)+1)-1 {
					dst = append(dst, 'g', ' ')
					dst = append(dst, nBytes...)
					dst = append(dst, ' ')
					dst = append(dst, runSlice...)
					runCount = 0
				}
			}
			for k := range runCount {
				if k > 0 {
					dst = append(dst, ' ')
				}
				dst = append(dst, runSlice...)
			}
		}
		runSlice = append(runBuf[:0], cur...)
		runCount = 1
	}
	if runCount > 0 {
		if !first {
			dst = append(dst, ' ')
		}
		if runCount >= 3 {
			nBytes := strconv.AppendInt(nBuf[:0], int64(runCount), 10)
			if 3+len(nBytes)+len(runSlice) < runCount*(len(runSlice)+1)-1 {
				dst = append(dst, 'g', ' ')
				dst = append(dst, nBytes...)
				dst = append(dst, ' ')
				dst = append(dst, runSlice...)
				runCount = 0
			}
		}
		for k := range runCount {
			if k > 0 {
				dst = append(dst, ' ')
			}
			dst = append(dst, runSlice...)
		}
	}
	return string(dst), dst
}

// isUnicodeVariationSelector 判断单个字符是否为Unicode变体选择符
// 入参: r Unicode字符
// 返回: bool 是否为变体选择符
func isUnicodeVariationSelector(r rune) bool {
	return r >= 0x180B && r <= 0x180D || r == 0x180F || r >= 0xFE00 && r <= 0xFE0F || r >= 0xE0100 && r <= 0xE01EF
}

// xpsCountDrawOps 递归统计元素子树内实际绘制操作次数，达到limit即早停
// 入参: elem XPS视觉元素, limit 计数上限
// 返回: int 绘制操作次数
func xpsCountDrawOps(elem xpsgo.Element, limit int) int {
	if elem == nil || limit <= 0 {
		return 0
	}
	switch v := elem.(type) {
	case *xpsgo.Canvas:
		total := 0
		for _, child := range v.Elements {
			total += xpsCountDrawOps(child, limit-total)
			if total >= limit {
				return limit
			}
		}
		return total
	case *xpsgo.Path:
		if v.Data == nil {
			return 0
		}
		ops := 0
		if v.Fill != nil {
			ops++
		}
		if v.Stroke != nil && v.StrokeThickness > 0 {
			ops++
		}
		return min(ops, limit)
	case *xpsgo.Glyphs:
		if v.Fill == nil {
			return 0
		}
		return 1
	default:
		return 1
	}
}

// glyphOutlinesComplete 判断字形事件是否具备完整可用的矢量轮廓，避免纯位图字体或缺失轮廓被静默丢弃
// 入参: ev 字形绘制事件
// 返回: bool 轮廓是否完整可用
func glyphOutlinesComplete(ev xpsgo.WalkGlyphsEvent) bool {
	if len(ev.Outlines) != len(ev.Glyphs) || len(ev.Outlines) == 0 {
		return false
	}
	var units []uint16
	nonEmpty := 0
	for i, outline := range ev.Outlines {
		if outline != nil && len(outline.Figures) > 0 {
			nonEmpty++
			continue
		}
		g := ev.Glyphs[i]
		if g.TextStart < 0 || g.TextEnd <= g.TextStart {
			return false
		}
		if units == nil {
			units = utf16.Encode([]rune(ev.Text))
		}
		if g.TextEnd > len(units) {
			return false
		}
		chunk := string(utf16.Decode(units[g.TextStart:g.TextEnd]))
		if chunk == "" {
			return false
		}
		for _, r := range chunk {
			if !unicode.IsSpace(r) {
				return false
			}
		}
	}
	return nonEmpty > 0
}

// glyphsBoundsMMCached 计算OFD TextObject毫米外接框，TrueType直读glyf头10字节，其余复用无量纲字形边界缓存
// 入参: boundsCache 可选字体字形边界缓存, ev 字形绘制事件, font 已注册字体, sizeMM 毫米字号, linearMat 线性矩阵, boldSim 是否粗体模拟, useCTM 是否非单位矩阵
// 返回: Box 毫米外接框
func glyphsBoundsMMCached(boundsCache map[xpsImportGlyphBoundsKey]xpsUnitBox, ev xpsgo.WalkGlyphsEvent, font *xpsImportedFont, sizeMM float64, linearMat xpsgo.Matrix, boldSim, useCTM bool) Box {
	ascentMM, descentMM := sizeMM*0.9, sizeMM*0.25
	var upem float64
	var fm *xpsFontFastMetrics
	var glyphBounds FontGlyphBounds
	if font != nil {
		fm = font.fast
		if fm != nil {
			upem = fm.upem
			ascentMM = sizeMM * fm.ascentRatio
			descentMM = sizeMM * fm.descentRatio
			glyphBounds = fm.glyphBounds
		} else if font.metrics != nil {
			upem = float64(font.metrics.UnitsPerEm())
			if upem > 0 {
				asc, desc, _ := font.metrics.VerticalMetrics()
				if asc > 0 || desc > 0 {
					ascentMM = float64(asc) * sizeMM / upem
					descentMM = float64(desc) * sizeMM / upem
				}
			}
			if ascentMM < sizeMM*0.5 {
				ascentMM = sizeMM * 0.85
			}
			if descentMM < sizeMM*0.1 {
				descentMM = sizeMM * 0.2
			}
			glyphBounds, _ = font.metrics.(FontGlyphBounds)
		}
	}
	scaleUnit := 0.0
	if upem > 0 {
		scaleUnit = sizeMM / upem
	}
	boldPad := 0.0
	if boldSim {
		boldPad = sizeMM * 0.04
	}
	var minX, minY, maxX, maxY float64
	found := false
	isTT := fm != nil && fm.isTrueType && scaleUnit > 0
	var metrics FontMetrics
	if font != nil {
		metrics = font.metrics
	}
	for i := range ev.Glyphs {
		g := &ev.Glyphs[i]
		gx := g.Transform.E * codecxps.MMPerUnit
		gy := g.Transform.F * codecxps.MMPerUnit
		advMM := sizeMM * 0.5
		if metrics != nil && scaleUnit > 0 {
			if adv := metrics.GlyphAdvance(g.Index); adv > 0 {
				advMM = float64(adv) * scaleUnit
			}
		}
		lx0, ly0, lx1, ly1 := 0.0, -ascentMM, advMM, descentMM
		handled := false
		if isTT {
			if x0, y0, x1, y1, ok, empty := fm.trueTypeUnitBounds(g.Index); ok {
				handled = true
				if !empty {
					lx0 = min(lx0, x0*scaleUnit)
					ly0 = min(ly0, y0*scaleUnit)
					lx1 = max(lx1, x1*scaleUnit)
					ly1 = max(ly1, y1*scaleUnit)
				}
			}
		}
		if !handled && glyphBounds != nil {
			if fm != nil && boundsCache != nil && scaleUnit > 0 {
				key := xpsImportGlyphBoundsKey{fast: fm, gid: g.Index}
				ub, hit := boundsCache[key]
				if !hit {
					if gb, err := glyphBounds.GlyphBounds(g.Index, upem); err == nil && gb.W > 0 && gb.H > 0 {
						ub = xpsUnitBox{x0: gb.X, y0: gb.Y, x1: gb.X + gb.W, y1: gb.Y + gb.H, valid: true}
					}
					boundsCache[key] = ub
				}
				if ub.valid {
					lx0 = min(lx0, ub.x0*scaleUnit)
					ly0 = min(ly0, ub.y0*scaleUnit)
					lx1 = max(lx1, ub.x1*scaleUnit)
					ly1 = max(ly1, ub.y1*scaleUnit)
				}
			} else if gb, err := glyphBounds.GlyphBounds(g.Index, sizeMM); err == nil && gb.W > 0 && gb.H > 0 {
				lx0 = min(lx0, gb.X)
				ly0 = min(ly0, gb.Y)
				lx1 = max(lx1, gb.X+gb.W)
				ly1 = max(ly1, gb.Y+gb.H)
			}
		}
		lx0 -= boldPad
		ly0 -= boldPad
		lx1 += boldPad
		ly1 += boldPad
		if !useCTM {
			x0, y0, x1, y1 := gx+lx0, gy+ly0, gx+lx1, gy+ly1
			if finite(x0) && finite(y0) && finite(x1) && finite(y1) {
				if !found {
					minX, maxX, minY, maxY, found = x0, x1, y0, y1, true
				} else {
					minX, maxX = min(minX, x0), max(maxX, x1)
					minY, maxY = min(minY, y0), max(maxY, y1)
				}
			}
			continue
		}
		corners := [4]xpsgo.Point{
			{X: lx0, Y: ly0},
			{X: lx1, Y: ly0},
			{X: lx1, Y: ly1},
			{X: lx0, Y: ly1},
		}
		for _, pt := range corners {
			p := codecxps.ApplyPoint(linearMat, pt)
			x, y := gx+p.X, gy+p.Y
			if !finite(x) || !finite(y) {
				continue
			}
			if !found {
				minX, maxX, minY, maxY, found = x, x, y, y, true
			} else {
				minX, maxX = min(minX, x), max(maxX, x)
				minY, maxY = min(minY, y), max(maxY, y)
			}
		}
	}
	if !found {
		first := ev.Glyphs[0]
		px := first.Transform.E * codecxps.MMPerUnit
		py := first.Transform.F * codecxps.MMPerUnit
		minX, maxX = px-sizeMM*0.5, px+sizeMM*0.5
		minY, maxY = py-sizeMM, py+sizeMM*0.3
	}
	scale := 1.0
	if useCTM {
		scale = max(1.0, max(math.Hypot(linearMat.A, linearMat.B), math.Hypot(linearMat.C, linearMat.D)))
	}
	margin := max(0.05, sizeMM*scale*0.03)
	minX -= margin
	minY -= margin
	maxX += margin
	maxY += margin
	return xpsRectToBox(xpsgo.Rect{X: minX, Y: minY, Width: maxX - minX, Height: maxY - minY})
}

// buildOFDTextPayloadWithUsage 构造OFD TextCode与最小必要CGTransform，按GB/T 33190-2016省略一对一冗余映射并启用g游程压缩，同步记录用字
// 入参: ev 字形绘制事件, font 已注册字体, box 对象毫米外接框, invLin 线性逆矩阵, useCTM 是否启用对象CTM, scratch 可复用缓冲, arena 可选块分配器, usageRec 可选页级字体用字记录
// 返回: string 文本内容, []CGTransform 字形映射, float64 起始X, float64 起始Y, string 横向步进, string 纵向步进, error 越界字形或非有限坐标错误
func buildOFDTextPayloadWithUsage(ev xpsgo.WalkGlyphsEvent, font *xpsImportedFont, box Box, invLin xpsgo.Matrix, useCTM bool, scratch *xpsTextScratch, arena *graphicObjectArena, usageRec *editorPageFontUsage) (string, []CGTransform, float64, float64, string, string, error) {
	n := len(ev.Glyphs)
	if n == 0 {
		return "", nil, 0, 0, "", "", nil
	}
	if scratch == nil {
		scratch = &xpsTextScratch{}
	}
	firstRel := xpsgo.Point{
		X: ev.Glyphs[0].Transform.E*codecxps.MMPerUnit - box.X,
		Y: ev.Glyphs[0].Transform.F*codecxps.MMPerUnit - box.Y,
	}
	if useCTM {
		firstRel = codecxps.ApplyPoint(invLin, firstRel)
	}
	if !finite(firstRel.X) || !finite(firstRel.Y) {
		return "", nil, 0, 0, "", "", fmt.Errorf("invalid text origin")
	}
	startX, startY := firstRel.X, firstRel.Y
	dxStr, dyStr := "", ""
	if n > 1 {
		m := n - 1
		if cap(scratch.dxVals) < m {
			scratch.dxVals = make([]float64, m)
		}
		if cap(scratch.dyVals) < m {
			scratch.dyVals = make([]float64, m)
		}
		dxVals := scratch.dxVals[:m]
		dyVals := scratch.dyVals[:m]
		hasDX, hasDY := false, false
		prevX, prevY := startX, startY
		for i := 1; i < n; i++ {
			rel := xpsgo.Point{
				X: ev.Glyphs[i].Transform.E*codecxps.MMPerUnit - box.X,
				Y: ev.Glyphs[i].Transform.F*codecxps.MMPerUnit - box.Y,
			}
			if useCTM {
				rel = codecxps.ApplyPoint(invLin, rel)
			}
			dx := rel.X - prevX
			dy := rel.Y - prevY
			if !finite(dx) || !finite(dy) {
				return "", nil, 0, 0, "", "", fmt.Errorf("invalid text delta")
			}
			if math.Abs(dx) >= 5e-7 {
				hasDX = true
			}
			if math.Abs(dy) >= 5e-7 {
				hasDY = true
			}
			dxVals[i-1] = dx
			dyVals[i-1] = dy
			prevX, prevY = rel.X, rel.Y
		}
		if hasDX {
			dxStr, scratch.deltaBuf = formatCompactDeltas(dxVals, scratch.deltaBuf)
		}
		if hasDY {
			dyStr, scratch.deltaBuf = formatCompactDeltas(dyVals, scratch.deltaBuf)
		}
		if dxStr == "" && dyStr == "" {
			dxStr = formatRepeatedZeroDelta(m)
		}
	}
	units := scratch.units[:0]
	for _, r := range ev.Text {
		if r <= 0xFFFF {
			units = append(units, uint16(r))
		} else {
			r1, r2 := utf16.EncodeRune(r)
			units = append(units, uint16(r1), uint16(r2))
		}
	}
	scratch.units = units
	scratch.textBuilder.Reset()
	scratch.textBuilder.Grow(len(ev.Text))
	scratch.cgs = scratch.cgs[:0]
	numGlyphs := uint32(1 << 16)
	hasMetrics := font != nil && font.metrics != nil
	if hasMetrics {
		if font.fast != nil {
			numGlyphs = uint32(font.fast.numGlyphs)
		} else {
			numGlyphs = uint32(font.metrics.NumGlyphs())
		}
	}
	bidiRTL := ev.BidiLevel&1 == 1
	codePos := 0
	for i := 0; i < n; {
		clusterID := ev.Glyphs[i].Cluster
		j := i + 1
		for j < n && ev.Glyphs[j].Cluster == clusterID {
			j++
		}
		tStart, tEnd := ev.Glyphs[i].TextStart, ev.Glyphs[i].TextEnd
		for k := i + 1; k < j; k++ {
			if ev.Glyphs[k].TextStart < tStart {
				tStart = ev.Glyphs[k].TextStart
			}
			if ev.Glyphs[k].TextEnd > tEnd {
				tEnd = ev.Glyphs[k].TextEnd
			}
		}
		runes := scratch.runes[:0]
		if tStart >= 0 && tEnd > tStart && tEnd <= len(units) {
			for u := tStart; u < tEnd; u++ {
				r1 := rune(units[u])
				if r1 < 0xD800 || r1 > 0xDFFF {
					runes = append(runes, r1)
				} else if r1 <= 0xDBFF && u+1 < tEnd && units[u+1] >= 0xDC00 && units[u+1] <= 0xDFFF {
					runes = append(runes, utf16.DecodeRune(r1, rune(units[u+1])))
					u++
				} else {
					runes = append(runes, utf8.RuneError)
				}
			}
		}
		hadText := len(runes) > 0
		if !hadText {
			runes = append(runes, ' ')
		}
		scratch.runes = runes
		codeCount := len(runes)
		glyphCount := j - i
		for _, char := range runes {
			if char < ' ' || char == '\\' || char == '\ufffe' || char == '\uffff' {
				fmt.Fprintf(&scratch.textBuilder, "\\%04X", char)
			} else {
				scratch.textBuilder.WriteRune(char)
			}
			if usageRec != nil {
				if uint32(char) < 128 {
					usageRec.ascii[uint32(char)>>6] |= 1 << (uint32(char) & 63)
				} else {
					if usageRec.chars == nil {
						usageRec.chars = make(map[rune]bool, 32)
					}
					usageRec.chars[char] = true
				}
			}
		}
		needCG := codeCount != 1 || glyphCount != 1 || bidiRTL || !hadText || !hasMetrics
		if !needCG {
			r := runes[0]
			gid := ev.Glyphs[i].Index
			if gid == 0 || r < ' ' || r == '\ufffe' || r == '\uffff' || r == utf8.RuneError || isUnicodeVariationSelector(r) || font.glyphIndex(r) != gid {
				needCG = true
			}
		}
		if needCG {
			scratch.gidBuilder.Reset()
			for k := i; k < j; k++ {
				gid := ev.Glyphs[k].Index
				if hasMetrics && uint32(gid) >= numGlyphs {
					return "", nil, 0, 0, "", "", fmt.Errorf("invalid glyph index %q", strconv.FormatUint(uint64(gid), 10))
				}
				if usageRec != nil {
					if usageRec.glyphs == nil {
						usageRec.glyphs = make(map[uint16]bool, 16)
					}
					usageRec.glyphs[gid] = true
					usageRec.mapped = true
				}
				if k > i {
					scratch.gidBuilder.WriteByte(' ')
				}
				scratch.numBuf = strconv.AppendUint(scratch.numBuf[:0], uint64(gid), 10)
				scratch.gidBuilder.Write(scratch.numBuf)
			}
			scratch.cgs = append(scratch.cgs, CGTransform{
				CodePosition: codePos,
				CodeCount:    codeCount,
				GlyphCount:   glyphCount,
				Glyphs:       scratch.gidBuilder.String(),
			})
		}
		codePos += codeCount
		i = j
	}
	var cgs []CGTransform
	if len(scratch.cgs) > 0 {
		if arena != nil {
			cgs = arena.allocCGTransforms(scratch.cgs)
		} else {
			cgs = append([]CGTransform(nil), scratch.cgs...)
		}
	}
	return scratch.textBuilder.String(), cgs, startX, startY, dxStr, dyStr, nil
}

// pngHasCICP 检查PNG数据块头是否包含cICP色彩空间描述块
// 入参: data 原始PNG字节
// 返回: bool 是否含cICP块
func pngHasCICP(data []byte) bool {
	if len(data) < 20 {
		return false
	}
	pos := 8
	for pos+12 <= len(data) {
		chunkLen := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		chunkType := string(data[pos+4 : pos+8])
		if chunkType == "cICP" {
			return true
		}
		if chunkType == "IDAT" || chunkType == "IEND" {
			return false
		}
		next := pos + 12 + chunkLen
		if chunkLen < 0 || next <= pos || next > len(data) {
			return false
		}
		pos = next
	}
	return false
}

// encodeXPSImportedImageContext 按压缩选项将解码后的NRGBA图像使用gfxgo编码为最优JPEG或紧凑无损PNG
// 入参: ctx 取消上下文, img NRGBA图像, compression 压缩配置
// 返回: []byte 编码字节, error 编码或取消错误
func encodeXPSImportedImageContext(ctx context.Context, img *image.NRGBA, compression CompressionOptions) ([]byte, error) {
	stats := pdfInspectImage(img)
	if compression.Mode == CompressionLossy && stats.opaque {
		quality := compression.ImageQuality()
		if quality <= 0 {
			quality = 85
		}
		var buf bytes.Buffer
		if err := encodePDFJPEGContext(ctx, &buf, img, quality, 1); err == nil {
			return buf.Bytes(), nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	var buf bytes.Buffer
	if err := encodePDFPNGInspectContext(ctx, &buf, img, stats, 1, 5, false); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// trueTypeUnitBounds 直接读取TrueType glyf表前10字节头获取设计单位外接框，免轮廓解析与贝塞尔展开
// 入参: gid 字形编号
// 返回: x0/y0/x1/y1 Y轴向下设计单位包围盒, ok 是否成功读取, empty 是否空字形
func (fm *xpsFontFastMetrics) trueTypeUnitBounds(gid uint16) (float64, float64, float64, float64, bool, bool) {
	var start, end uint64
	if fm.locaFormat == 0 {
		off := int(gid) * 2
		if off+4 > len(fm.loca) {
			return 0, 0, 0, 0, false, false
		}
		start = uint64(binary.BigEndian.Uint16(fm.loca[off:off+2])) * 2
		end = uint64(binary.BigEndian.Uint16(fm.loca[off+2:off+4])) * 2
	} else {
		off := int(gid) * 4
		if off+8 > len(fm.loca) {
			return 0, 0, 0, 0, false, false
		}
		start = uint64(binary.BigEndian.Uint32(fm.loca[off : off+4]))
		end = uint64(binary.BigEndian.Uint32(fm.loca[off+4 : off+8]))
	}
	if start > end || end > uint64(len(fm.glyf)) {
		return 0, 0, 0, 0, false, false
	}
	if start == end {
		return 0, 0, 0, 0, true, true
	}
	if end-start < 10 {
		return 0, 0, 0, 0, false, false
	}
	g := fm.glyf[start : start+10]
	if int16(binary.BigEndian.Uint16(g[0:2])) == 0 {
		return 0, 0, 0, 0, true, true
	}
	xMin := int16(binary.BigEndian.Uint16(g[2:4]))
	yMin := int16(binary.BigEndian.Uint16(g[4:6]))
	xMax := int16(binary.BigEndian.Uint16(g[6:8]))
	yMax := int16(binary.BigEndian.Uint16(g[8:10]))
	if xMax <= xMin || yMax <= yMin {
		return 0, 0, 0, 0, false, false
	}
	return float64(xMin), -float64(yMax), float64(xMax), -float64(yMin), true, false
}

// glyphIndex 优先走ASCII直查表返回字符对应的字形编号
// 入参: r Unicode字符
// 返回: uint16 字形编号
func (f *xpsImportedFont) glyphIndex(r rune) uint16 {
	if f.fast != nil && f.fast.hasASCII && uint32(r) < 128 {
		return f.fast.asciiGID[r]
	}
	return f.metrics.GlyphIndex(r)
}

// allocClips 从块分配器一次分配单个Clips及其n层独立容量受限的Clip、ClipArea与PathObject切片
// 入参: n 裁剪层数
// 返回: *Clips 裁剪集合, []Clip 裁剪层切片, []ClipArea 裁剪区域切片, []PathObject 裁剪路径切片
func (a *xpsClipArena) allocClips(n int) (*Clips, []Clip, []ClipArea, []PathObject) {
	if len(a.clips) == cap(a.clips) {
		size := 16
		if cap(a.clips) > 0 {
			size = min(cap(a.clips)*2, 256)
		}
		a.clips = make([]Clips, 0, size)
	}
	ci := len(a.clips)
	a.clips = a.clips[:ci+1]
	if cap(a.clipItems)-len(a.clipItems) < n {
		size := 32
		if cap(a.clipItems) > 0 {
			size = min(cap(a.clipItems)*2, 512)
		}
		if size < n {
			size = n
		}
		a.clipItems = make([]Clip, 0, size)
	}
	ii := len(a.clipItems)
	a.clipItems = a.clipItems[:ii+n]
	if cap(a.clipAreas)-len(a.clipAreas) < n {
		size := 32
		if cap(a.clipAreas) > 0 {
			size = min(cap(a.clipAreas)*2, 512)
		}
		if size < n {
			size = n
		}
		a.clipAreas = make([]ClipArea, 0, size)
	}
	ai := len(a.clipAreas)
	a.clipAreas = a.clipAreas[:ai+n]
	if cap(a.clipPaths)-len(a.clipPaths) < n {
		size := 32
		if cap(a.clipPaths) > 0 {
			size = min(cap(a.clipPaths)*2, 512)
		}
		if size < n {
			size = n
		}
		a.clipPaths = make([]PathObject, 0, size)
	}
	pi := len(a.clipPaths)
	a.clipPaths = a.clipPaths[:pi+n]
	return &a.clips[ci], a.clipItems[ii : ii+n : ii+n], a.clipAreas[ai : ai+n : ai+n], a.clipPaths[pi : pi+n : pi+n]
}

// fontUsageRecord 按字体标识惰性获取当前页字体用字记录
// 入参: fontID 字体标识或占位标识
// 返回: *editorPageFontUsage 页级字体用字记录
func (c *xpsSceneConverter) fontUsageRecord(fontID string) *editorPageFontUsage {
	if fontID == "" {
		return nil
	}
	if c.fontUsage == nil {
		c.fontUsage = make(map[string]*editorPageFontUsage, 4)
	}
	rec := c.fontUsage[fontID]
	if rec == nil {
		rec = &editorPageFontUsage{}
		c.fontUsage[fontID] = rec
	}
	return rec
}

// capturePageState 在首次场景事件到达时记录页面纯值宽高、内容框与出血框，不持有WalkState指针切片引用
// 入参: state 场景遍历图形状态
func (c *xpsSceneConverter) capturePageState(state xpsgo.WalkState) {
	if !c.hasPageState && state.PageWidth > 0 && state.PageHeight > 0 {
		c.hasPageState = true
		c.pageWidth = state.PageWidth
		c.pageHeight = state.PageHeight
		c.pageContentBox = state.PageContentBox
		c.pageBleedBox = state.PageBleedBox
	}
}

// capturedPageHeader 由已捕获的遍历状态构造轻量PageHeader，空白页无事件时返回nil
// 返回: *xpsgo.PageHeader 页面头信息
func (c *xpsSceneConverter) capturedPageHeader() *xpsgo.PageHeader {
	if !c.hasPageState {
		return nil
	}
	header := &xpsgo.PageHeader{
		Width:  c.pageWidth,
		Height: c.pageHeight,
	}
	if c.pageContentBox.Width > 0 && c.pageContentBox.Height > 0 && (c.pageContentBox.X != 0 || c.pageContentBox.Y != 0 || c.pageContentBox.Width != c.pageWidth || c.pageContentBox.Height != c.pageHeight) {
		header.HasContentBox = true
		header.ContentBox = c.pageContentBox
	}
	if c.pageBleedBox.Width > 0 && c.pageBleedBox.Height > 0 && (c.pageBleedBox.X != 0 || c.pageBleedBox.Y != 0 || c.pageBleedBox.Width != c.pageWidth || c.pageBleedBox.Height != c.pageHeight) {
		header.HasBleedBox = true
		header.BleedBox = c.pageBleedBox
	}
	return header
}

// setPendingImageLink 记录刚由ImageBrush填充绑定的路径链接，避免紧随其后的描边事件重复记链
// 入参: geo 宿主几何指针, uri 链接目标, mat 宿主变换矩阵
func (c *xpsSceneConverter) setPendingImageLink(geo *xpsgo.Geometry, uri string, mat xpsgo.Matrix) {
	c.lastImageLinkGeo = geo
	c.lastImageLinkURI = uri
	c.lastImageLinkMat = mat
}

// clearPendingImageLink 清空待消重的图像路径链接标记
func (c *xpsSceneConverter) clearPendingImageLink() {
	c.lastImageLinkGeo = nil
	c.lastImageLinkURI = ""
	c.lastImageLinkMat = xpsgo.Matrix{}
}

// consumePendingImageLink 判断当前描边路径是否已由前序ImageBrush填充绑定过同一链接，命中时消费标记
// 入参: geo 路径几何指针, uri 链接目标, mat 路径变换矩阵
// 返回: bool 是否应跳过重复链接绑定
func (c *xpsSceneConverter) consumePendingImageLink(geo *xpsgo.Geometry, uri string, mat xpsgo.Matrix) bool {
	matched := c.lastImageLinkGeo != nil && c.lastImageLinkGeo == geo && c.lastImageLinkURI == uri && c.lastImageLinkMat == mat
	c.clearPendingImageLink()
	return matched
}

// visitor 返回绑定当前转换器的xpsgo.SceneVisitor回调集
// 返回: *xpsgo.SceneVisitor 场景访问器
func (c *xpsSceneConverter) visitor() *xpsgo.SceneVisitor {
	return &xpsgo.SceneVisitor{
		EnterPlacement: c.onEnterPlacement,
		EnterGroup:     c.onEnterGroup,
		LeaveGroup:     c.onLeaveGroup,
		Path:           c.onPath,
		Glyphs:         c.onGlyphs,
		Image:          c.onImage,
		Diagnostic:     c.onDiagnostic,
	}
}

// onEnterPlacement 处理拼版纸面源页放置事件，检测缺失水印字体等放置级回退标记
// 入参: ev 放置事件
// 返回: error 严格模式错误
func (c *xpsSceneConverter) onEnterPlacement(ev xpsgo.WalkPlacementEvent) error {
	c.clearPendingImageLink()
	if c.clipCache != nil {
		clear(c.clipCache)
	}
	if ev.FallbackReasons&xpsgo.FallbackMissingWatermarkFont != 0 {
		if c.importer.strict {
			return fmt.Errorf("XPS print watermark requires watermark font in strict mode")
		}
		c.importer.addWarning(Diagnostic{
			Document: c.importer.docIndex + 1,
			Page:     c.pageIndex + 1,
			Part:     ev.State.PagePart,
			Element:  "Watermark",
			Message:  "XPS print watermark skipped: watermark font unavailable",
		})
	}
	return nil
}

// commit 将本页收集的全部图形对象经受信任快速路径原子追加至目标OFD页面
// 返回: error 提交错误
func (c *xpsSceneConverter) commit() error {
	if c.clipCache != nil {
		clear(c.clipCache)
	}
	c.clearPendingImageLink()
	if len(c.objects) == 0 {
		return nil
	}
	targetIdx := c.importer.editorPageIndex(c.pageIndex)
	if targetIdx < 0 {
		c.objects = nil
		c.fontUsage = nil
		return nil
	}
	val := &editorValidation{Editor: c.importer.editor}
	if err := val.appendValidatedObjects(c.ctx, targetIdx, c.objects, c.importer.trackFontUsage, c.fontUsage); err != nil {
		return err
	}
	c.objects = nil
	c.fontUsage = nil
	return nil
}

// onDiagnostic 记录场景遍历过程中产生的非致命诊断信息
// 入参: diag 源诊断信息
func (c *xpsSceneConverter) onDiagnostic(diag xpsgo.Diagnostic) {
	c.importer.addWarning(Diagnostic{
		Document: c.importer.docIndex + 1,
		Page:     c.pageIndex + 1,
		Part:     diag.Part,
		Element:  diag.Element,
		Message:  diag.Message,
	})
}

// onEnterGroup 处理Canvas与VisualBrush隔离组，对需要组混合或带OpacityMask的子树执行局部光栅回退
// 入参: ctx 取消上下文, ev 隔离组进入事件
// 返回: error 遍历错误或xpsgo.ErrSkipGroup
func (c *xpsSceneConverter) onEnterGroup(ctx context.Context, ev xpsgo.WalkGroupEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.capturePageState(ev.State)
	if c.importer.collectStreamLinks && ev.State.Name != "" {
		c.importer.streamAnchors[ev.State.Name] = append(c.importer.streamAnchors[ev.State.Name], xpsStreamAnchor{pageIdx: c.pageIndex})
	}
	c.clearPendingImageLink()
	otherReasons := ev.FallbackReasons &^ xpsgo.FallbackMissingWatermarkFont
	needFallback := ev.State.OpacityMask != nil || (ev.NeedsRasterFallback && (otherReasons != 0 || ev.FallbackReasons == xpsgo.FallbackNone))
	if !needFallback && ev.LocalOpacity < 0.9999 {
		if ev.Kind == xpsgo.WalkGroupCanvas {
			if canvas, ok := ev.Element().(*xpsgo.Canvas); ok && xpsCountDrawOps(canvas, 2) > 1 {
				needFallback = true
			}
		} else if ev.Kind == xpsgo.WalkGroupVisualBrush && ev.Brush != nil && ev.Brush.Visual != nil && xpsCountDrawOps(ev.Brush.Visual, 2) > 1 {
			needFallback = true
		}
	}
	if needFallback {
		if c.importer.strict {
			return fmt.Errorf("XPS isolated group requires raster fallback in strict mode")
		}
		if elem := ev.Element(); elem != nil {
			if c.importer.collectStreamLinks {
				if canvas, ok := elem.(*xpsgo.Canvas); ok {
					c.importer.recordStreamCanvasChildrenAnchors(canvas.Elements, ev.State.Matrix, c.pageIndex)
				}
			}
			if err := c.rasterizeElement(ctx, elem, ev.State); err != nil {
				return err
			}
			return xpsgo.ErrSkipGroup
		}
		if ev.Kind == xpsgo.WalkGroupVisualBrush && ev.HostData != nil && ev.Brush != nil {
			brushCopy := *ev.Brush
			brushCopy.Opacity = 1
			hostState := ev.State
			hostState.Matrix = ev.HostMatrix
			tmp := xpsgo.NewPath(ev.HostData)
			tmp.Fill = &brushCopy
			if err := c.rasterizeElement(ctx, tmp, hostState); err != nil {
				return err
			}
			return xpsgo.ErrSkipGroup
		}
	}
	return nil
}

// onLeaveGroup 退出隔离组并检查取消状态
// 入参: ctx 取消上下文, ev 隔离组离开事件
// 返回: error 取消错误
func (c *xpsSceneConverter) onLeaveGroup(ctx context.Context, _ xpsgo.WalkGroupEvent) error {
	c.clearPendingImageLink()
	return ctx.Err()
}

// onPath 将XPS路径绘制事件转换为OFD PathObject，支持局部光栅回退与复杂描边展开
// 入参: ctx 取消上下文, ev 路径绘制事件
// 返回: error 转换错误
func (c *xpsSceneConverter) onPath(ctx context.Context, ev xpsgo.WalkPathEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.capturePageState(ev.State)
	if c.importer.collectStreamLinks && ev.State.Name != "" {
		anchor := xpsStreamAnchor{pageIdx: c.pageIndex}
		if ev.Data != nil {
			if bounds, ok := codecxps.GeometryBounds(ev.Data, ev.State.Matrix); ok {
				anchor.hasPos = true
				anchor.x = bounds.X * codecxps.MMPerUnit
				anchor.y = bounds.Y * codecxps.MMPerUnit
			}
		}
		c.importer.streamAnchors[ev.State.Name] = append(c.importer.streamAnchors[ev.State.Name], anchor)
	}
	if ev.Fill == nil && ev.State.NavigateURI != "" && c.consumePendingImageLink(ev.Data, ev.State.NavigateURI, ev.State.Matrix) {
		ev.State.NavigateURI = ""
	} else {
		c.clearPendingImageLink()
	}
	if ev.Data == nil || (ev.Fill == nil && ev.Stroke == nil) {
		return nil
	}
	forceFallback := ev.State.OpacityMask != nil || ev.State.Negative || ev.State.PrintColor.Mode == xpsgo.PrintColorGrayscale || ev.State.PrintColor.Mode == xpsgo.PrintColorMonochrome
	if !forceFallback && ev.NeedsRasterFallback {
		otherReasons := ev.FallbackReasons &^ (xpsgo.FallbackVisualBrushTile | xpsgo.FallbackImageTile | xpsgo.FallbackImageViewbox | xpsgo.FallbackMissingWatermarkFont)
		if otherReasons != 0 || ev.FallbackReasons == xpsgo.FallbackNone {
			forceFallback = true
		}
	}
	if !forceFallback && ev.Fill != nil && ev.Stroke != nil && ev.StrokeThickness > 0 && (ev.LocalOpacity < 0.9999 || ev.State.Opacity < 0.9999) {
		forceFallback = true
	}
	if forceFallback {
		if c.importer.strict {
			return fmt.Errorf("XPS path requires raster fallback in strict mode")
		}
		if elem := ev.Element(); elem != nil {
			return c.rasterizeElement(ctx, elem, ev.State)
		}
	}
	toMM := codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit)
	pageMatrix := codecxps.Multiply(toMM, ev.State.Matrix)
	effMatrix := codecxps.EffectiveMatrix(ev.Data, pageMatrix)
	actions := c.resolveActions(ctx, ev.State)
	strokeEv := ev
	if ev.Fill != nil {
		if _, err := c.emitFilledGeometry(ctx, ev.Data, pageMatrix, ev.Fill, ev.State, ev.State.Opacity, actions, nil); err != nil {
			return err
		}
		actions = nil
		strokeEv.State.NavigateURI = ""
	}
	if strokeEv.Stroke != nil && strokeEv.StrokeThickness > 0 {
		if codecxps.NeedsStrokeOutline(strokeEv, effMatrix) {
			if pathElem, ok := strokeEv.Element().(*xpsgo.Path); ok && pathElem != nil {
				outlined, err := xpsgo.StrokeOutline(ctx, pathElem, strokeEv.State.Matrix, nil)
				if err != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
				} else {
					if outlined == nil || len(outlined.Figures) == 0 {
						if len(actions) > 0 || strokeEv.State.NavigateURI != "" {
							if bounds, ok := codecxps.GeometryBounds(strokeEv.Data, pageMatrix); ok {
								box := xpsRectToBox(bounds)
								clips, emptyClip := c.buildClips(strokeEv.State.Clip, box)
								if !emptyClip {
									if len(actions) == 0 {
										c.deferStreamLinkIfNeeded(strokeEv.State, nil, box, clips)
									} else if abbr, valid := codecxps.GeometryToAbbreviatedData(strokeEv.Data, pageMatrix, box.X, box.Y, false); valid {
										hotspot := c.arena.allocPath()
										hotspot.Boundary = formatCompactBox(box)
										hotspot.Fill = c.arena.allocBool(false)
										hotspot.Stroke = c.arena.allocBool(false)
										hotspot.AbbreviatedData = abbr
										hotspot.Actions = actions
										if clips != nil {
											hotspot.Clips = clips
										}
										c.objects = append(c.objects, GraphicObject{Type: "PathObject", PathObject: hotspot})
										c.importer.report.PathObjects++
									}
								}
							}
						}
						return nil
					}
					strokeOnly := *pathElem
					strokeOnly.Fill = nil
					_, err = c.emitFilledGeometry(ctx, outlined, toMM, strokeEv.Stroke, strokeEv.State, strokeEv.State.Opacity, actions, &strokeOnly)
					return err
				}
			}
		}
		return c.emitStrokedPath(ctx, strokeEv, pageMatrix, effMatrix, actions)
	}
	return nil
}

// emitFilledGeometry 将填充几何与画刷输出为OFD PathObject
// 入参: ctx 取消上下文, geo XPS几何, pageMatrix 变换到毫米页面坐标的矩阵, brush 填充画刷, state 图形状态, opacity 累计不透明度, actions 附加动作, fallbackElem 画刷光栅回退时的原始元素
// 返回: bool 是否触发整体元素光栅回退, error 转换错误
func (c *xpsSceneConverter) emitFilledGeometry(ctx context.Context, geo *xpsgo.Geometry, pageMatrix xpsgo.Matrix, brush *xpsgo.Brush, state xpsgo.WalkState, opacity float64, actions []Action, fallbackElem xpsgo.Element) (bool, error) {
	bounds, ok := codecxps.GeometryBounds(geo, pageMatrix)
	if !ok {
		return false, nil
	}
	box := xpsRectToBox(bounds)
	if !xpsBoxFinite(box) {
		return false, nil
	}
	abbr, valid := codecxps.GeometryToAbbreviatedData(geo, pageMatrix, box.X, box.Y, true)
	if !valid {
		return false, nil
	}
	fillColor, fallback, err := c.importer.buildBrush(ctx, brush, state, opacity, box)
	if err != nil {
		return false, err
	}
	if fallback {
		if c.importer.strict {
			return false, fmt.Errorf("XPS brush requires raster fallback in strict mode")
		}
		if fallbackElem != nil {
			return true, c.rasterizeElement(ctx, fallbackElem, state)
		}
		return true, c.rasterizePathGeometry(ctx, geo, brush, state)
	}
	if fillColor == nil {
		clips, emptyClip := c.buildClips(state.Clip, box)
		if emptyClip {
			return false, nil
		}
		if len(actions) == 0 {
			c.deferStreamLinkIfNeeded(state, nil, box, clips)
			return false, nil
		}
		hotspot := c.arena.allocPath()
		hotspot.Boundary = formatCompactBox(box)
		hotspot.Fill = c.arena.allocBool(false)
		hotspot.Stroke = c.arena.allocBool(false)
		hotspot.AbbreviatedData = abbr
		hotspot.Actions = actions
		if clips != nil {
			hotspot.Clips = clips
		}
		c.objects = append(c.objects, GraphicObject{Type: "PathObject", PathObject: hotspot})
		c.importer.report.PathObjects++
		return false, nil
	}
	clips, emptyClip := c.buildClips(state.Clip, box)
	if emptyClip {
		return false, nil
	}
	pathObj := c.arena.allocPath()
	pathObj.Boundary = formatCompactBox(box)
	pathObj.Fill = c.arena.allocBool(true)
	pathObj.Stroke = c.arena.allocBool(false)
	pathObj.FillColor = fillColor
	pathObj.AbbreviatedData = abbr
	pathObj.Actions = actions
	if geo.FillRule == xpsgo.GeometryEvenOdd {
		pathObj.Rule = "Even-Odd"
	}
	if clips != nil {
		pathObj.Clips = clips
	}
	c.deferStreamLinkIfNeeded(state, actions, box, clips)
	c.objects = append(c.objects, GraphicObject{Type: "PathObject", PathObject: pathObj})
	c.importer.report.PathObjects++
	return false, nil
}

// emitStrokedPath 将常规均匀描边路径输出为OFD PathObject
// 入参: ctx 取消上下文, ev 路径事件, pageMatrix 页面毫米矩阵, effMatrix 有效几何矩阵, actions 附加动作
// 返回: error 转换错误
func (c *xpsSceneConverter) emitStrokedPath(ctx context.Context, ev xpsgo.WalkPathEvent, pageMatrix, effMatrix xpsgo.Matrix, actions []Action) error {
	bounds, ok := codecxps.GeometryBounds(ev.Data, pageMatrix)
	if !ok {
		return nil
	}
	scale, _ := codecxps.IsUniformScale(effMatrix)
	if scale <= 0 {
		scale = codecxps.MMPerUnit
	}
	lineWidth := ev.StrokeThickness * scale
	pad := lineWidth * max(1.0, ev.StrokeMiterLimit)
	bounds.X -= pad
	bounds.Y -= pad
	bounds.Width += pad * 2
	bounds.Height += pad * 2
	box := xpsRectToBox(bounds)
	if !xpsBoxFinite(box) {
		return nil
	}
	abbr, valid := codecxps.GeometryToAbbreviatedData(ev.Data, pageMatrix, box.X, box.Y, false)
	if !valid {
		return nil
	}
	fillColor, fallback, err := c.importer.buildBrush(ctx, ev.Stroke, ev.State, ev.State.Opacity, box)
	if err != nil {
		return err
	}
	if fallback {
		if c.importer.strict {
			return fmt.Errorf("XPS stroke brush requires raster fallback in strict mode")
		}
		if pathElem, ok := ev.Element().(*xpsgo.Path); ok && pathElem != nil {
			strokeOnly := *pathElem
			strokeOnly.Fill = nil
			return c.rasterizeElement(ctx, &strokeOnly, ev.State)
		}
		if elem := ev.Element(); elem != nil {
			return c.rasterizeElement(ctx, elem, ev.State)
		}
		return nil
	}
	if fillColor == nil {
		clips, emptyClip := c.buildClips(ev.State.Clip, box)
		if emptyClip {
			return nil
		}
		if len(actions) == 0 {
			c.deferStreamLinkIfNeeded(ev.State, nil, box, clips)
			return nil
		}
		hotspot := c.arena.allocPath()
		hotspot.Boundary = formatCompactBox(box)
		hotspot.Fill = c.arena.allocBool(false)
		hotspot.Stroke = c.arena.allocBool(false)
		hotspot.AbbreviatedData = abbr
		hotspot.Actions = actions
		if clips != nil {
			hotspot.Clips = clips
		}
		c.objects = append(c.objects, GraphicObject{Type: "PathObject", PathObject: hotspot})
		c.importer.report.PathObjects++
		return nil
	}
	clips, emptyClip := c.buildClips(ev.State.Clip, box)
	if emptyClip {
		return nil
	}
	strokeColor := (*StrokeColor)(fillColor)
	pathObj := c.arena.allocPath()
	pathObj.Boundary = formatCompactBox(box)
	pathObj.Fill = c.arena.allocBool(false)
	pathObj.Stroke = c.arena.allocBool(true)
	pathObj.StrokeColor = strokeColor
	pathObj.LineWidth = lineWidth
	pathObj.LineWidthSet = true
	pathObj.Cap = codecxps.MapLineCap(ev.StrokeStartLineCap)
	pathObj.Join = codecxps.MapLineJoin(ev.StrokeLineJoin)
	pathObj.AbbreviatedData = abbr
	pathObj.Actions = actions
	if ev.StrokeMiterLimit > 0 {
		pathObj.MiterLimit = ev.StrokeMiterLimit
		pathObj.MiterLimitSet = true
	}
	if len(ev.StrokeDashArray) > 0 {
		scaled := make([]float64, len(ev.StrokeDashArray))
		for i, d := range ev.StrokeDashArray {
			scaled[i] = d * lineWidth
		}
		if len(scaled) == 1 {
			scaled = append(scaled, scaled[0])
		}
		pathObj.DashPattern = codecxps.FormatNumbers(scaled...)
		pathObj.DashPatternSet = true
		if ev.StrokeDashOffset != 0 {
			pathObj.DashOffset = c.arena.allocFloat64(ev.StrokeDashOffset * lineWidth)
		}
	}
	if clips != nil {
		pathObj.Clips = clips
	}
	c.deferStreamLinkIfNeeded(ev.State, actions, box, clips)
	c.objects = append(c.objects, GraphicObject{Type: "PathObject", PathObject: pathObj})
	c.importer.report.PathObjects++
	return nil
}

// resolveClipEntry 查询或构建单层裁剪路径的缓存条目，命中后避免重复几何变换与路径序列化
// 入参: entry 裁剪路径项, toMM 单位到毫米缩放矩阵
// 返回: xpsClipCacheKey 缓存键, xpsClipCacheEntry 缓存条目
func (c *xpsSceneConverter) resolveClipEntry(entry xpsgo.WalkClip, toMM xpsgo.Matrix) (xpsClipCacheKey, xpsClipCacheEntry) {
	key := xpsClipCacheKey{geo: entry.Geometry, mat: entry.Matrix}
	if c.clipCache != nil {
		if cached, ok := c.clipCache[key]; ok {
			return key, cached
		}
	} else {
		c.clipCache = make(map[xpsClipCacheKey]xpsClipCacheEntry, 8)
	}
	mat := codecxps.Multiply(toMM, entry.Matrix)
	var cached xpsClipCacheEntry
	if rect, isRect := codecxps.AxisAlignedRect(entry.Geometry, mat); isRect {
		if rect.Width <= 0 || rect.Height <= 0 {
			cached.empty = true
		} else {
			cached.isRect = true
			cached.rect = rect
		}
		c.clipCache[key] = cached
		return key, cached
	}
	clipBounds, hasBounds := codecxps.GeometryBounds(entry.Geometry, mat)
	if !hasBounds || clipBounds.Width <= 0 || clipBounds.Height <= 0 {
		cached.empty = true
		c.clipCache[key] = cached
		return key, cached
	}
	clipBox := xpsRectToBox(clipBounds)
	if !xpsBoxFinite(clipBox) {
		cached.empty = true
		c.clipCache[key] = cached
		return key, cached
	}
	abbr, ok := codecxps.GeometryToAbbreviatedData(entry.Geometry, mat, clipBox.X, clipBox.Y, true)
	if !ok {
		cached.empty = true
		c.clipCache[key] = cached
		return key, cached
	}
	var sizeBuf [48]byte
	sOut := appendCompactNumber(sizeBuf[:0], clipBox.W)
	sOut = append(sOut, ' ')
	sOut = appendCompactNumber(sOut, clipBox.H)
	cached.clipBox = clipBox
	cached.abbr = abbr
	cached.sizeStr = string(sOut)
	cached.abbrReady = true
	cached.evenOdd = entry.Geometry.FillRule == xpsgo.GeometryEvenOdd
	c.clipCache[key] = cached
	return key, cached
}

// ensureClipEntrySerialized 对需实际输出的矩形裁剪惰性序列化路径数据并写回缓存
// 入参: key 缓存键, entry 裁剪路径项, cached 缓存条目, toMM 单位到毫米缩放矩阵
// 返回: xpsClipCacheEntry 已就绪缓存条目
func (c *xpsSceneConverter) ensureClipEntrySerialized(key xpsClipCacheKey, entry xpsgo.WalkClip, cached xpsClipCacheEntry, toMM xpsgo.Matrix) xpsClipCacheEntry {
	if cached.abbrReady || cached.empty {
		return cached
	}
	mat := codecxps.Multiply(toMM, entry.Matrix)
	clipBounds, hasBounds := codecxps.GeometryBounds(entry.Geometry, mat)
	if !hasBounds || clipBounds.Width <= 0 || clipBounds.Height <= 0 {
		cached.empty = true
		c.clipCache[key] = cached
		return cached
	}
	clipBox := xpsRectToBox(clipBounds)
	if !xpsBoxFinite(clipBox) {
		cached.empty = true
		c.clipCache[key] = cached
		return cached
	}
	abbr, ok := codecxps.GeometryToAbbreviatedData(entry.Geometry, mat, clipBox.X, clipBox.Y, true)
	if !ok {
		cached.empty = true
		c.clipCache[key] = cached
		return cached
	}
	var sizeBuf [48]byte
	sOut := appendCompactNumber(sizeBuf[:0], clipBox.W)
	sOut = append(sOut, ' ')
	sOut = appendCompactNumber(sOut, clipBox.H)
	cached.clipBox = clipBox
	cached.abbr = abbr
	cached.sizeStr = string(sOut)
	cached.abbrReady = true
	cached.evenOdd = entry.Geometry.FillRule == xpsgo.GeometryEvenOdd
	c.clipCache[key] = cached
	return cached
}

// buildClips 将XPS多层裁剪路径栈转换为OFD图元Clips节点，空裁剪返回empty为true
// 入参: stack 裁剪路径栈, objBox 宿主对象毫米外接框
// 返回: *Clips OFD裁剪集合, bool 是否裁剪为空
func (c *xpsSceneConverter) buildClips(stack []xpsgo.WalkClip, objBox Box) (*Clips, bool) {
	return c.buildClipsWithExtra(stack, nil, objBox)
}

// buildClipsWithExtra 合并基础裁剪栈与可选附加裁剪路径并按缓存与块分配生成OFD Clips节点
// 入参: stack 基础裁剪栈, extra 可选末尾附加裁剪, objBox 宿主对象毫米外接框
// 返回: *Clips OFD裁剪集合, bool 是否裁剪为空
func (c *xpsSceneConverter) buildClipsWithExtra(stack []xpsgo.WalkClip, extra *xpsgo.WalkClip, objBox Box) (*Clips, bool) {
	total := len(stack)
	if extra != nil {
		total++
	}
	if total == 0 {
		return nil, false
	}
	const tol = 1e-4
	toMM := codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit)
	var pendingBuf [4]xpsClipCacheEntry
	pending := pendingBuf[:0]
	for idx := range total {
		var entry xpsgo.WalkClip
		if idx < len(stack) {
			entry = stack[idx]
		} else {
			entry = *extra
		}
		if entry.Geometry == nil {
			continue
		}
		if len(entry.Geometry.Figures) == 0 {
			return nil, true
		}
		key, cached := c.resolveClipEntry(entry, toMM)
		if cached.empty {
			return nil, true
		}
		if cached.isRect {
			rect := cached.rect
			if rect.Width <= 0 || rect.Height <= 0 || rect.X+rect.Width <= objBox.X-tol || rect.Y+rect.Height <= objBox.Y-tol || rect.X >= objBox.X+objBox.W+tol || rect.Y >= objBox.Y+objBox.H+tol {
				return nil, true
			}
			if rect.X <= objBox.X+tol && rect.Y <= objBox.Y+tol && rect.X+rect.Width >= objBox.X+objBox.W-tol && rect.Y+rect.Height >= objBox.Y+objBox.H-tol {
				continue
			}
			cached = c.ensureClipEntrySerialized(key, entry, cached, toMM)
			if cached.empty {
				return nil, true
			}
		}
		pending = append(pending, cached)
	}
	if len(pending) == 0 {
		return nil, false
	}
	clipsNode, clipItems, clipAreas, clipPaths := c.clipArena.allocClips(len(pending))
	for i := range pending {
		item := pending[i]
		clipPaths[i] = PathObject{
			Boundary:        formatClipBoundary(item.clipBox.X-objBox.X, item.clipBox.Y-objBox.Y, item.sizeStr),
			AbbreviatedData: item.abbr,
		}
		if item.evenOdd {
			clipPaths[i].Rule = "Even-Odd"
		}
		clipAreas[i] = ClipArea{Path: clipPaths[i : i+1 : i+1]}
		clipItems[i] = Clip{Area: clipAreas[i : i+1 : i+1]}
	}
	clipsNode.Clip = clipItems
	return clipsNode, false
}

// rasterizeElement 通过SceneSource.RenderElementMapped将复杂元素隔离光栅化为定位精确的OFD图像对象
// 入参: ctx 取消上下文, elem XPS视觉元素, state 图形状态
// 返回: error 渲染或编码错误
func (c *xpsSceneConverter) rasterizeElement(ctx context.Context, elem xpsgo.Element, state xpsgo.WalkState) error {
	rendered, err := c.importer.source.RenderElementMapped(ctx, elem, state, &xpsgo.RenderOptions{DPI: c.importer.rasterDPI})
	if err != nil {
		return err
	}
	if rendered == nil || rendered.Image == nil || rendered.Image.Bounds().Empty() || rendered.PageRect.Width <= 0 || rendered.PageRect.Height <= 0 {
		return nil
	}
	var pngBuf bytes.Buffer
	if err := encodePDFPNGContext(ctx, &pngBuf, rendered.Image, pdfImageOpaque(rendered.Image), 1); err != nil {
		return err
	}
	resID, err := c.importer.registerEncodedImage(ctx, pngBuf.Bytes(), rendered.Image)
	if err != nil {
		return err
	}
	box := xpsRectToBox(xpsgo.Rect{
		X:      rendered.PageRect.X * codecxps.MMPerUnit,
		Y:      rendered.PageRect.Y * codecxps.MMPerUnit,
		Width:  rendered.PageRect.Width * codecxps.MMPerUnit,
		Height: rendered.PageRect.Height * codecxps.MMPerUnit,
	})
	actions := c.resolveActions(ctx, state)
	imgObj := c.arena.allocImage()
	imgObj.Boundary = codecxps.FormatNumbers(box.X, box.Y, box.W, box.H)
	imgObj.CTM = codecxps.FormatNumbers(box.W, 0, 0, box.H, 0, 0)
	imgObj.ResourceID = resID
	imgObj.Actions = actions
	c.deferStreamLinkIfNeeded(state, actions, box, nil)
	c.objects = append(c.objects, GraphicObject{Type: "ImageObject", ImageObject: imgObj})
	c.importer.report.ImageObjects++
	return nil
}

// rasterizePathGeometry 构造临时Path节点并执行局部隔离光栅回退
// 入参: ctx 取消上下文, geo 路径几何, fill 填充画刷, state 图形状态
// 返回: error 渲染错误
func (c *xpsSceneConverter) rasterizePathGeometry(ctx context.Context, geo *xpsgo.Geometry, fill *xpsgo.Brush, state xpsgo.WalkState) error {
	tmp := xpsgo.NewPath(geo)
	tmp.Fill = fill
	return c.rasterizeElement(ctx, tmp, state)
}

// resolveActions 将元素声明的NavigateURI解析为OFD跳转或外部URI动作列表
// 入参: ctx 取消上下文, state 图形状态
// 返回: []Action 动作列表
func (c *xpsSceneConverter) resolveActions(ctx context.Context, state xpsgo.WalkState) []Action {
	if state.NavigateURI == "" {
		return nil
	}
	actions := c.importer.resolveLinkAction(ctx, state.PagePart, state.NavigateURI)
	if len(actions) > 0 {
		c.importer.report.Links += len(actions)
	}
	return actions
}

// deferStreamLinkIfNeeded 在流式导入模式下暂存尚未解析到的前向内部跳转热区，待全流消费后统一回填
// 入参: state 图形状态, actions 当前已解析动作, box 热区毫米外接框, clips 可选裁剪区域
func (c *xpsSceneConverter) deferStreamLinkIfNeeded(state xpsgo.WalkState, actions []Action, box Box, clips *Clips) {
	if !c.importer.collectStreamLinks || state.NavigateURI == "" || len(actions) > 0 || box.W <= 0 || box.H <= 0 {
		return
	}
	c.importer.deferredLinks = append(c.importer.deferredLinks, xpsDeferredStreamLink{
		pageIdx:  c.pageIndex,
		basePart: state.PagePart,
		uri:      state.NavigateURI,
		box:      box,
		clips:    clips,
	})
}

// resolveGlyphOutlines 仅在必须退化为矢量轮廓时按需单行解析字形几何，命中xpsgo跨页轮廓缓存
// 入参: ctx 取消上下文, ev 字形绘制事件
// 返回: xpsgo.WalkGlyphsEvent 附带轮廓的事件, bool 轮廓是否完整可用, error 取消错误
func (c *xpsSceneConverter) resolveGlyphOutlines(ctx context.Context, ev xpsgo.WalkGlyphsEvent) (xpsgo.WalkGlyphsEvent, bool, error) {
	if glyphOutlinesComplete(ev) {
		return ev, true, nil
	}
	if c.importer == nil || c.importer.source == nil {
		return ev, false, nil
	}
	outlines, err := c.importer.source.ResolveGlyphsOutlines(ctx, ev)
	if err != nil {
		if ctx.Err() != nil {
			return ev, false, ctx.Err()
		}
		return ev, false, nil
	}
	ev.Outlines = outlines
	return ev, glyphOutlinesComplete(ev), nil
}

// onGlyphs 将XPS字形序列转换为OFD TextObject，支持ODTTF解混淆、TTC拆面、字形簇与轮廓回退
// 入参: ctx 取消上下文, ev 字形绘制事件
// 返回: error 转换错误
func (c *xpsSceneConverter) onGlyphs(ctx context.Context, ev xpsgo.WalkGlyphsEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.capturePageState(ev.State)
	if c.importer.collectStreamLinks && ev.State.Name != "" {
		pt := codecxps.ApplyPoint(ev.State.Matrix, ev.Origin)
		c.importer.streamAnchors[ev.State.Name] = append(c.importer.streamAnchors[ev.State.Name], xpsStreamAnchor{
			pageIdx: c.pageIndex,
			hasPos:  true,
			x:       pt.X * codecxps.MMPerUnit,
			y:       pt.Y * codecxps.MMPerUnit,
		})
	}
	c.clearPendingImageLink()
	if len(ev.Glyphs) == 0 {
		return nil
	}
	if ev.Fill != nil {
		hasSpecialEffect := ev.State.OpacityMask != nil || ev.State.Negative || ev.State.PrintColor.Mode == xpsgo.PrintColorGrayscale || ev.State.PrintColor.Mode == xpsgo.PrintColorMonochrome
		otherReasons := ev.FallbackReasons &^ (xpsgo.FallbackVisualBrushTile | xpsgo.FallbackImageTile | xpsgo.FallbackMissingWatermarkFont)
		if !hasSpecialEffect && ev.NeedsRasterFallback && otherReasons == xpsgo.FallbackBitmapFont {
			resolvedEv, ok, err := c.resolveGlyphOutlines(ctx, ev)
			if err != nil {
				return err
			}
			if ok {
				return c.emitGlyphOutlines(ctx, resolvedEv)
			}
		}
		if hasSpecialEffect || (ev.NeedsRasterFallback && (otherReasons != 0 || ev.FallbackReasons == xpsgo.FallbackNone)) {
			if c.importer.strict {
				return fmt.Errorf("XPS glyphs require raster fallback in strict mode")
			}
			if elem := ev.Element(); elem != nil {
				return c.rasterizeElement(ctx, elem, ev.State)
			}
			return nil
		}
	}
	importedFont, err := c.importer.loadFont(ctx, ev.FontURI, ev.CollectionIndex, ev.HasCollectionIndex)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrBackendUnavailable) || c.importer.strict {
			return err
		}
		resolvedEv, ok, outlineErr := c.resolveGlyphOutlines(ctx, ev)
		if outlineErr != nil {
			return outlineErr
		}
		if ok {
			return c.emitGlyphOutlines(ctx, resolvedEv)
		}
		c.importer.addWarning(Diagnostic{Document: c.importer.docIndex + 1, Page: c.pageIndex + 1, Part: ev.FontPart, Element: "Glyphs", Message: err.Error()})
		if elem := ev.Element(); elem != nil {
			return c.rasterizeElement(ctx, elem, ev.State)
		}
		return nil
	}
	return c.emitTextWithExactPositions(ctx, ev, importedFont)
}

// emitTextWithExactPositions 构建带精确定位、字体模拟与最小必要CGTransform映射的OFD TextObject
// 入参: ctx 取消上下文, ev 字形绘制事件, font 已注册字体
// 返回: error 转换错误
func (c *xpsSceneConverter) emitTextWithExactPositions(ctx context.Context, ev xpsgo.WalkGlyphsEvent, font *xpsImportedFont) error {
	sizeMM := ev.FontSize * codecxps.MMPerUnit
	if !finite(sizeMM) || sizeMM <= 1e-6 {
		return nil
	}
	boldSim := ev.StyleSimulations == xpsgo.StyleSimulationBold || ev.StyleSimulations == xpsgo.StyleSimulationBoldItalic
	italicSim := ev.StyleSimulations == xpsgo.StyleSimulationItalic || ev.StyleSimulations == xpsgo.StyleSimulationBoldItalic
	linearMat := xpsgo.Matrix{A: ev.State.Matrix.A, B: ev.State.Matrix.B, C: ev.State.Matrix.C, D: ev.State.Matrix.D}
	shear := math.Tan(20 * math.Pi / 180)
	if ev.IsSideways && italicSim {
		linearMat = codecxps.Multiply(linearMat, xpsgo.Matrix{A: shear, B: -1, C: 1, D: 0})
	} else if ev.IsSideways {
		linearMat = codecxps.Multiply(linearMat, xpsgo.Matrix{A: 0, B: -1, C: 1, D: 0})
	} else if italicSim {
		linearMat = codecxps.Multiply(linearMat, xpsgo.Matrix{A: 1, B: 0, C: -shear, D: 1})
	}
	useCTM := !codecxps.IsIdentity(linearMat)
	if c.glyphBounds == nil && font != nil && font.fast != nil && !font.fast.isTrueType && font.fast.glyphBounds != nil {
		c.glyphBounds = make(map[xpsImportGlyphBoundsKey]xpsUnitBox, 64)
	}
	box := glyphsBoundsMMCached(c.glyphBounds, ev, font, sizeMM, linearMat, boldSim, useCTM)
	if !xpsBoxFinite(box) {
		return nil
	}
	fillColor, fallback, err := c.importer.buildBrush(ctx, ev.Fill, ev.State, ev.State.Opacity, box)
	if err != nil {
		return err
	}
	if fallback {
		if c.importer.strict {
			return fmt.Errorf("XPS glyphs brush requires raster fallback in strict mode")
		}
		if elem := ev.Element(); elem != nil {
			return c.rasterizeElement(ctx, elem, ev.State)
		}
		return nil
	}
	clips, emptyClip := c.buildClips(ev.State.Clip, box)
	if emptyClip {
		return nil
	}
	invLin := codecxps.Identity()
	if useCTM {
		var ok bool
		invLin, ok = codecxps.Invert(linearMat)
		if !ok {
			resolvedEv, okOutline, outlineErr := c.resolveGlyphOutlines(ctx, ev)
			if outlineErr != nil {
				return outlineErr
			}
			if okOutline {
				return c.emitGlyphOutlines(ctx, resolvedEv)
			}
			return nil
		}
	}
	if c.scratch == nil {
		c.scratch = &xpsTextScratch{}
	}
	var usageRec *editorPageFontUsage
	if c.importer != nil && c.importer.trackFontUsage && font != nil {
		usageRec = c.fontUsageRecord(font.id)
	}
	textStr, cgs, startX, startY, deltaX, deltaY, err := buildOFDTextPayloadWithUsage(ev, font, box, invLin, useCTM, c.scratch, &c.arena, usageRec)
	if err != nil {
		return err
	}
	if textStr == "" {
		return nil
	}
	tc := TextCode{
		X:      ofdCompactNumber(startX),
		Y:      ofdCompactNumber(startY),
		DeltaX: deltaX,
		DeltaY: deltaY,
		Value:  textStr,
	}
	actions := c.resolveActions(ctx, ev.State)
	textObj := c.arena.allocText()
	textObj.Boundary = formatCompactBox(box)
	textObj.Font = font.id
	textObj.Size = sizeMM
	textObj.Fill = c.arena.allocBool(fillColor != nil)
	textObj.Stroke = c.arena.allocBool(false)
	textObj.FillColor = fillColor
	textObj.TextCode = c.arena.allocTextCode(tc)
	textObj.CGTransform = cgs
	textObj.Actions = actions
	if useCTM {
		textObj.CTM = codecxps.FormatMatrix(linearMat)
	}
	if boldSim {
		textObj.Weight = 700
		textObj.WeightSet = true
		if fillColor != nil && !font.bold && basefont.NoSyntheticBold(font.fontName, font.familyName) {
			textObj.Stroke = c.arena.allocBool(true)
			textObj.StrokeColor = (*StrokeColor)(fillColor)
			textObj.LineWidth = sizeMM * 0.02
			textObj.LineWidthSet = true
		}
	}
	if clips != nil {
		textObj.Clips = clips
	}
	c.deferStreamLinkIfNeeded(ev.State, actions, box, clips)
	c.objects = append(c.objects, GraphicObject{Type: "TextObject", TextObject: textObj})
	c.importer.report.TextObjects++
	return nil
}

// emitGlyphOutlines 将字形矢量轮廓直接输出为OFD PathObject集合
// 入参: ctx 取消上下文, ev 字形绘制事件
// 返回: error 转换错误
func (c *xpsSceneConverter) emitGlyphOutlines(ctx context.Context, ev xpsgo.WalkGlyphsEvent) error {
	toMM := codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit)
	state := ev.State
	actions := c.resolveActions(ctx, state)
	elem := ev.Element()
	for i, outline := range ev.Outlines {
		if outline == nil || len(outline.Figures) == 0 {
			continue
		}
		glyphMat := toMM
		if outline.Transform == nil && i < len(ev.Glyphs) {
			glyphMat = codecxps.Multiply(toMM, ev.Glyphs[i].Transform)
		}
		beforeObjs := len(c.objects)
		beforeDeferred := len(c.importer.deferredLinks)
		rasterized, err := c.emitFilledGeometry(ctx, outline, glyphMat, ev.Fill, state, state.Opacity, actions, elem)
		if err != nil {
			return err
		}
		if rasterized {
			return nil
		}
		if len(c.objects) > beforeObjs || len(c.importer.deferredLinks) > beforeDeferred {
			actions = nil
			state.NavigateURI = ""
		}
	}
	return nil
}

// onImage 将XPS ImageBrush驱动的图像绘制事件转换为OFD ImageObject或平铺图案路径
// 入参: ctx 取消上下文, ev 图像绘制事件
// 返回: error 转换错误
func (c *xpsSceneConverter) onImage(ctx context.Context, ev xpsgo.WalkImageEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.capturePageState(ev.State)
	if c.importer.collectStreamLinks && ev.State.Name != "" {
		anchor := xpsStreamAnchor{pageIdx: c.pageIndex}
		if ev.ClipPath != nil {
			if bounds, ok := codecxps.GeometryBounds(ev.ClipPath, ev.State.Matrix); ok {
				anchor.hasPos = true
				anchor.x = bounds.X * codecxps.MMPerUnit
				anchor.y = bounds.Y * codecxps.MMPerUnit
			}
		}
		c.importer.streamAnchors[ev.State.Name] = append(c.importer.streamAnchors[ev.State.Name], anchor)
	}
	c.clearPendingImageLink()
	forceFallback := ev.State.OpacityMask != nil || ev.State.Negative || ev.State.PrintColor.Mode == xpsgo.PrintColorGrayscale || ev.State.PrintColor.Mode == xpsgo.PrintColorMonochrome
	if !forceFallback && ev.TileMode != xpsgo.TileNone {
		if ev.ClipPath != nil && ev.Brush != nil {
			toMM := codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit)
			pageMatrix := codecxps.Multiply(toMM, ev.State.Matrix)
			beforeObjs := len(c.objects)
			beforeDeferred := len(c.importer.deferredLinks)
			brushCopy := *ev.Brush
			brushCopy.Opacity = 1
			_, err := c.emitFilledGeometry(ctx, ev.ClipPath, pageMatrix, &brushCopy, ev.State, ev.State.Opacity, c.resolveActions(ctx, ev.State), ev.Element())
			if err == nil && ev.State.NavigateURI != "" && (len(c.objects) > beforeObjs || len(c.importer.deferredLinks) > beforeDeferred) {
				c.setPendingImageLink(ev.ClipPath, ev.State.NavigateURI, ev.State.Matrix)
			}
			return err
		}
	}
	if !forceFallback && ev.NeedsRasterFallback {
		otherReasons := ev.FallbackReasons &^ (xpsgo.FallbackImageViewbox | xpsgo.FallbackImageTile | xpsgo.FallbackMissingWatermarkFont)
		if otherReasons != 0 || ev.FallbackReasons == xpsgo.FallbackNone || ev.ImageExtent.X <= 0 || ev.ImageExtent.Y <= 0 {
			forceFallback = true
		} else if ev.FallbackReasons&xpsgo.FallbackImageViewbox != 0 {
			if ev.Brush == nil || !finite(ev.Brush.Viewbox.X) || !finite(ev.Brush.Viewbox.Y) || !finite(ev.Brush.Viewbox.Width) || !finite(ev.Brush.Viewbox.Height) || ev.Brush.Viewbox.Width <= 0 || ev.Brush.Viewbox.Height <= 0 || !finite(ev.Brush.Viewport.X) || !finite(ev.Brush.Viewport.Y) || !finite(ev.Brush.Viewport.Width) || !finite(ev.Brush.Viewport.Height) || ev.Brush.Viewport.Width <= 0 || ev.Brush.Viewport.Height <= 0 {
				forceFallback = true
			} else if _, invOK := codecxps.Invert(ev.ImageTransform); !invOK {
				forceFallback = true
			}
		}
	}
	if forceFallback {
		if c.importer.strict {
			return fmt.Errorf("XPS image requires raster fallback in strict mode")
		}
		if elem := ev.Element(); elem != nil {
			beforeObjs := len(c.objects)
			beforeDeferred := len(c.importer.deferredLinks)
			if err := c.rasterizeElement(ctx, elem, ev.State); err != nil {
				return err
			}
			if ev.ClipPath != nil && ev.State.NavigateURI != "" && (len(c.objects) > beforeObjs || len(c.importer.deferredLinks) > beforeDeferred) {
				c.setPendingImageLink(ev.ClipPath, ev.State.NavigateURI, ev.State.Matrix)
			}
		}
		return nil
	}
	resID, err := c.importer.loadImage(ctx, ev.ImagePart, ev.ImageProfilePart)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if c.importer.strict {
			return err
		}
		c.importer.addWarning(Diagnostic{Document: c.importer.docIndex + 1, Page: c.pageIndex + 1, Part: ev.ImagePart, Element: "ImageBrush", Message: err.Error()})
		if elem := ev.Element(); elem != nil {
			return c.rasterizeElement(ctx, elem, ev.State)
		}
		return nil
	}
	toMM := codecxps.Scale(codecxps.MMPerUnit, codecxps.MMPerUnit)
	unitToExtent := codecxps.Scale(ev.ImageExtent.X, ev.ImageExtent.Y)
	imgToPageMM := codecxps.Multiply(toMM, codecxps.Multiply(ev.ImageTransform, unitToExtent))
	imgRect := codecxps.TransformRect(imgToPageMM, xpsgo.Rect{Width: 1, Height: 1})
	box := xpsRectToBox(imgRect)
	if ev.ClipPath != nil {
		pageMat := codecxps.Multiply(toMM, ev.State.Matrix)
		if clipBounds, ok := codecxps.GeometryBounds(ev.ClipPath, pageMat); ok {
			box = xpsRectToBox(clipBounds)
		}
	}
	if !xpsBoxFinite(box) {
		return nil
	}
	ctm := xpsgo.Matrix{
		A: imgToPageMM.A,
		B: imgToPageMM.B,
		C: imgToPageMM.C,
		D: imgToPageMM.D,
		E: imgToPageMM.E - box.X,
		F: imgToPageMM.F - box.Y,
	}
	if !finite(ctm.A) || !finite(ctm.B) || !finite(ctm.C) || !finite(ctm.D) || !finite(ctm.E) || !finite(ctm.F) {
		return nil
	}
	var extraClip *xpsgo.WalkClip
	if ev.ClipPath != nil {
		extra := xpsgo.WalkClip{Geometry: ev.ClipPath, Matrix: ev.State.Matrix}
		extraClip = &extra
	}
	clips, emptyClip := c.buildClipsWithExtra(ev.State.Clip, extraClip, box)
	if emptyClip {
		return nil
	}
	actions := c.resolveActions(ctx, ev.State)
	imgObj := c.arena.allocImage()
	imgObj.Boundary = formatCompactBox(box)
	imgObj.CTM = codecxps.FormatMatrix(ctm)
	imgObj.ResourceID = resID
	imgObj.Actions = actions
	alphaByte := clampUnitByte(ev.State.Opacity)
	if alphaByte < 255 {
		imgObj.Alpha = c.arena.allocInt(alphaByte)
	}
	if clips != nil {
		imgObj.Clips = clips
	}
	c.deferStreamLinkIfNeeded(ev.State, actions, box, clips)
	if ev.ClipPath != nil && ev.State.NavigateURI != "" {
		c.setPendingImageLink(ev.ClipPath, ev.State.NavigateURI, ev.State.Matrix)
	}
	c.objects = append(c.objects, GraphicObject{Type: "ImageObject", ImageObject: imgObj})
	c.importer.report.ImageObjects++
	return nil
}

// loadFont 读取、解混淆并拆包XPS字体，按内容哈希去重注册至OFD编辑器，并发模式下写入页级暂存区
// 入参: ctx 取消上下文, fontURI 字体部件URI, collectionIndex TTC面索引, hasCollection 是否声明集合索引
// 返回: *xpsImportedFont 已注册或暂存字体记录, error 加载或解析错误
func (p *xpsImporter) loadFont(ctx context.Context, fontURI string, collectionIndex uint32, hasCollection bool) (*xpsImportedFont, error) {
	baseURI, _, _ := strings.Cut(fontURI, "#")
	lookupURI := fontURI
	cacheKey := baseURI
	if hasCollection {
		cacheKey = baseURI + "#" + strconv.FormatUint(uint64(collectionIndex), 10)
		lookupURI = cacheKey
	}
	if cached, ok := p.fonts[cacheKey]; ok {
		return cached, nil
	}
	readFont := func() (*xpsCachedFont, error) {
		fontRes, err := p.source.Font(ctx, lookupURI)
		if err != nil {
			return nil, fmt.Errorf("load XPS font %s: %w", fontURI, err)
		}
		sfnt, err := fontRes.StandaloneData(ctx)
		if err != nil {
			return nil, fmt.Errorf("extract XPS font %s: %w", fontURI, err)
		}
		if len(sfnt) == 0 {
			return nil, fmt.Errorf("empty XPS font %s", fontURI)
		}
		if p.fontResources == nil || p.fontBackend == nil {
			return nil, fmt.Errorf("font backend: %w", ErrBackendUnavailable)
		}
		fontName := fontRes.PostScriptName
		if fontName == "" {
			fontName = fontRes.FullName
		}
		if fontName == "" {
			fontName = fontRes.FamilyName
		}
		if fontName == "" {
			fontName = strings.TrimSuffix(path.Base(fontRes.Part), path.Ext(fontRes.Part))
		}
		ext := ".ttf"
		if fontRes.IsCFF {
			ext = ".otf"
		}
		if fixed, repaired, _, fixErr := basefont.FixDataForNative(sfnt, false); fixErr == nil && fixed && len(repaired) > 0 {
			sfnt = repaired
		}
		parsed, err := p.fontResources.OpenFontResource(FontFile{Name: fontName + ext, Data: sfnt}, 0)
		if err != nil {
			if fixed, repaired, _, _, fixErr := basefont.FixDataAggressive(sfnt, true, true); fixErr == nil && fixed && len(repaired) > 0 {
				if retryParsed, retryErr := p.fontResources.OpenFontResource(FontFile{Name: fontName + ext, Data: repaired}, 0); retryErr == nil {
					parsed, err, sfnt = retryParsed, nil, repaired
				}
			}
		}
		if err != nil {
			return nil, fmt.Errorf("parse XPS font %s: %w", fontURI, err)
		}
		hash := sha256.Sum256(parsed.Data)
		metrics, err := openFontWithDigest(p.fontBackend, parsed.Data, hash, true)
		if err != nil {
			return nil, fmt.Errorf("open XPS font metrics %s: %w", fontURI, err)
		}
		return &xpsCachedFont{hash: hash, parsed: parsed, metrics: metrics, fast: newXPSFontFastMetrics(metrics)}, nil
	}
	var loaded *xpsCachedFont
	var err error
	if p.workerFonts != nil {
		loaded = p.workerFonts[cacheKey]
	}
	if loaded == nil {
		if p.shared != nil {
			loaded, err = p.shared.loadFont(ctx, cacheKey, readFont)
		} else {
			loaded, err = readFont()
		}
		if err != nil {
			return nil, err
		}
		if p.workerFonts != nil {
			p.workerFonts[cacheKey] = loaded
		}
	}
	if existing, ok := p.fontByHash[loaded.hash]; ok {
		p.fonts[cacheKey] = existing
		return existing, nil
	}
	var id string
	if p.hub != nil && p.stage != nil {
		entry, regErr := p.hub.registerFont(cacheKey, loaded)
		if regErr != nil {
			return nil, fmt.Errorf("register XPS font %s: %w", fontURI, regErr)
		}
		p.stage.addFont(entry)
		id = entry.id
	} else {
		id, err = p.editor.addFontResource(loaded.parsed, loaded.hash)
		if err != nil {
			return nil, fmt.Errorf("register XPS font %s: %w", fontURI, err)
		}
		p.editor.fontMetrics[id] = loaded.metrics
	}
	imported := &xpsImportedFont{
		id:         id,
		metrics:    loaded.metrics,
		fast:       loaded.fast,
		fontName:   loaded.parsed.Font.FontName,
		familyName: loaded.parsed.Font.FamilyName,
		bold:       loaded.parsed.Font.Bold,
	}
	p.fonts[cacheKey] = imported
	p.fontByHash[loaded.hash] = imported
	return imported, nil
}

// decodeXPSImage 读取并按压缩与色彩策略直通或解码编码XPS图像部件
// 入参: ctx 取消上下文, imagePart 图像部件URI, profilePart 可选外部ICC部件URI
// 返回: *xpsCachedImage 缓存图像结果, error 读取、解码或编码错误
func (p *xpsImporter) decodeXPSImage(ctx context.Context, imagePart, profilePart string) (*xpsCachedImage, error) {
	if profilePart == "" && p.compression.Mode != CompressionLossy {
		if raw, err := p.source.ReadPart(ctx, imagePart); err == nil && len(raw) > 0 {
			if (baseimage.IsPNG(raw) && !pngHasCICP(raw)) || baseimage.IsJPEG(raw) {
				if cfg, format, cfgErr := baseimage.DecodeConfigDataContext(ctx, raw); cfgErr == nil && (format == "png" || format == "jpeg") && cfg.Width > 0 && cfg.Height > 0 && validateImageStructure(ctx, raw, format) == nil {
					return &xpsCachedImage{digest: sha256.Sum256(raw), raw: raw, size: image.Point{X: cfg.Width, Y: cfg.Height}, format: format, isRaw: true}, nil
				}
			}
		} else if err != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	imgRes, err := p.source.Image(ctx, imagePart)
	if err != nil {
		return nil, fmt.Errorf("decode XPS image %s: %w", imagePart, err)
	}
	var convertOpts *xpsgo.ImageConvertOptions
	if profilePart != "" {
		prof, pErr := p.source.ReadPart(ctx, profilePart)
		if pErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if p.strict {
				return nil, fmt.Errorf("read XPS image profile %s: %w", profilePart, pErr)
			}
			p.addWarning(Diagnostic{Document: p.docIndex + 1, Part: profilePart, Element: "ImageBrush", Message: pErr.Error()})
		} else if len(prof) > 0 {
			convertOpts = &xpsgo.ImageConvertOptions{Profile: prof}
		}
	}
	nrgba, err := imgRes.ToNRGBA(ctx, convertOpts)
	if err != nil {
		return nil, fmt.Errorf("convert XPS image %s: %w", imagePart, err)
	}
	encoded, err := encodeXPSImportedImageContext(ctx, nrgba, p.compression)
	if err != nil {
		return nil, err
	}
	format := "png"
	if baseimage.IsJPEG(encoded) {
		format = "jpeg"
	}
	return &xpsCachedImage{digest: sha256.Sum256(encoded), raw: encoded, decoded: nrgba, size: nrgba.Bounds().Size(), format: format, isRaw: false}, nil
}

// loadImage 读取XPS图像部件并按压缩与色彩策略直通或转码注册为OFD媒体资源，并发模式下直取共享中心最终ID
// 入参: ctx 取消上下文, imagePart 图像部件URI, profilePart 可选外部ICC部件URI
// 返回: string 媒体资源ID, error 解码或注册错误
func (p *xpsImporter) loadImage(ctx context.Context, imagePart, profilePart string) (string, error) {
	cacheKey := xpsImageCacheKey{imagePart: imagePart, profilePart: profilePart}
	if id, ok := p.images[cacheKey]; ok {
		return id, nil
	}
	if p.hub != nil && p.stage != nil {
		if entry := p.hub.lookupImageByKey(cacheKey); entry != nil {
			p.stage.addImage(entry)
			p.images[cacheKey] = entry.id
			p.imageByHash[entry.digest] = entry.id
			return entry.id, nil
		}
		var loaded *xpsCachedImage
		var err error
		if p.shared != nil {
			loaded, err = p.shared.loadImage(ctx, xpsImageSharedKey(cacheKey), func() (*xpsCachedImage, error) {
				return p.decodeXPSImage(ctx, imagePart, profilePart)
			})
		} else {
			loaded, err = p.decodeXPSImage(ctx, imagePart, profilePart)
		}
		if err != nil {
			return "", err
		}
		if id, ok := p.imageByHash[loaded.digest]; ok {
			p.images[cacheKey] = id
			return id, nil
		}
		entry, regErr := p.hub.registerImage(cacheKey, imagePart, profilePart, loaded)
		if regErr != nil {
			return "", regErr
		}
		p.stage.addImage(entry)
		p.images[cacheKey] = entry.id
		p.imageByHash[loaded.digest] = entry.id
		return entry.id, nil
	}
	loaded, err := p.decodeXPSImage(ctx, imagePart, profilePart)
	if err != nil {
		return "", err
	}
	if id, ok := p.imageByHash[loaded.digest]; ok {
		p.images[cacheKey] = id
		return id, nil
	}
	var id string
	if loaded.isRaw {
		id, err = p.editor.AddImageContext(ctx, loaded.raw)
		if err != nil {
			imgRes, decErr := p.source.Image(ctx, imagePart)
			if decErr != nil {
				return "", err
			}
			nrgba, convErr := imgRes.ToNRGBA(ctx, nil)
			if convErr != nil {
				return "", convErr
			}
			encoded, encErr := encodeXPSImportedImageContext(ctx, nrgba, p.compression)
			if encErr != nil {
				return "", encErr
			}
			loaded = &xpsCachedImage{digest: sha256.Sum256(encoded), raw: encoded, decoded: nrgba}
			if existID, ok := p.imageByHash[loaded.digest]; ok {
				p.images[cacheKey] = existID
				return existID, nil
			}
			id, err = p.editor.addDecodedImageContext(ctx, loaded.raw, loaded.decoded)
		}
	} else {
		id, err = p.editor.addDecodedImageContext(ctx, loaded.raw, loaded.decoded)
	}
	if err != nil {
		return "", err
	}
	p.images[cacheKey] = id
	p.imageByHash[loaded.digest] = id
	return id, nil
}
