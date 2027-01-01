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
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"maps"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"github.com/xiaoqidun/gfxgo"
	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	"github.com/xiaoqidun/ooxgo"
	"github.com/xiaoqidun/pdfgo"
)

// ooxPDFImageCacheMaxBytes与字体解析缓存上限控制PDF直连导出会话常驻内存占用
const (
	ooxPDFImageCacheMaxBytes     = 64 << 20
	ooxPDFTTCFaceCacheMaxEntries = 16
	ooxPDFTTCFaceCacheMaxBytes   = 64 << 20
	ooxPDFToUniCacheMaxEntries   = 128
	ooxPDFToUniCacheMaxPairs     = 262144
)

// ooxPDFImageCacheKey 区分直连PDF导出Office时的图像对象引用、资源键、模板填充色、目标像素、透明度与压缩配置
type ooxPDFImageCacheKey struct {
	ref         pdfgo.Reference
	resourceKey string
	imageMask   bool
	fillTint    color.NRGBA64
	targetW     int
	targetH     int
	alpha       uint8
	compMode    CompressionMode
	compLevel   CompressionLevel
	compQuality int
	compDPI     int
}

// ooxPDFImageCacheCall 承载PDF直连导出期间跨工作Goroutine单飞共享的图像编码状态
type ooxPDFImageCacheCall struct {
	done  chan struct{}
	entry ooxExportImageEntry
	err   error
}

// ooxPDFEmbedSlotKey 标识OOXML字体表中按字族名与字形样式划分的唯一嵌入槽位
type ooxPDFEmbedSlotKey struct {
	family string
	style  string
}

// ooxPDFEmbedRawStyleKey 标识同一原始PDF字体程序流在特定粗斜样式下的嵌入槽位归属
type ooxPDFEmbedRawStyleKey struct {
	rawSum [32]byte
	style  string
}

// ooxPDFEmbedRawAgg 汇总跨多页复用同一原始PDF字体程序流的完整ToUnicode与实测字符到GID映射
type ooxPDFEmbedRawAgg struct {
	rawSum            [32]byte
	program           []byte
	fontName          string
	rawName           string
	toUniMap          map[rune]uint16
	usedRuneToGID     map[rune]uint16
	vertToUniMap      map[rune]uint16
	vertUsedRuneToGID map[rune]uint16
	deferredFonts     []*pdfgo.Font
	deferredVertFonts []*pdfgo.Font
	sfnt              *basefont.SFNT
	numGlyphs         uint16
	hasValidCmap      bool
	parsedBasic       bool
	nativeCmapOK      bool
}

// ooxPDFEmbedSlotRec 记录单个导出嵌入字体槽位对应的原始字体程序与分配字族名
type ooxPDFEmbedSlotRec struct {
	rawSum       [32]byte
	origRawSums  [][32]byte
	origFam      string
	assignedFam  string
	style        string
	bold         bool
	italic       bool
	rawName      string
	verified     bool
	verifiedData []byte
}

// ooxPDFPageEmbedFont 保存单页提取到的待按页序聚合归集的嵌入字体程序与字符映射记录
type ooxPDFPageEmbedFont struct {
	rawSum            [32]byte
	program           []byte
	fontName          string
	rawName           string
	fam               string
	aliasFams         []string
	style             string
	bold              bool
	italic            bool
	toUniMap          map[rune]uint16
	usedRuneToGID     map[rune]uint16
	vertToUniMap      map[rune]uint16
	vertUsedRuneToGID map[rune]uint16
	deferredFonts     []*pdfgo.Font
	deferredVertFonts []*pdfgo.Font
}

// ooxPDFTTCFaceCacheKey 标识同一TTC字体合集字节流下的单个字面索引缓存键
type ooxPDFTTCFaceCacheKey struct {
	ttcSum  [32]byte
	faceIdx int
}

// ooxPDFTTCFaceEntry 保存TTC合集解封装后的单字面SFNT字节及其内容哈希
type ooxPDFTTCFaceEntry struct {
	single []byte
	sum    [32]byte
}

// ooxPDFToUniCacheKey 按不可变对象引用与字体元数据标识ToUnicode映射缓存键，避免强引用*pdfgo.Font
type ooxPDFToUniCacheKey struct {
	progRef       pdfgo.Reference
	descRef       pdfgo.Reference
	toUniRef      pdfgo.Reference
	encRef        pdfgo.Reference
	descendantRef pdfgo.Reference
	encName       pdfgo.Name
	subtype       pdfgo.Name
	name          string
	vertical      bool
	numGlyphs     uint16
}

// ooxPDFDirectCache 在单次PDF直连Office导出会话中并发安全复用图像编码、父节点索引与嵌入式字体集合
type ooxPDFDirectCache struct {
	imagesMu               sync.Mutex
	images                 map[ooxPDFImageCacheKey]ooxExportImageEntry
	imageOrder             []ooxPDFImageCacheKey
	imagesBytes            int64
	imageMaxBytes          int64
	inflight               map[ooxPDFImageCacheKey]*ooxPDFImageCacheCall
	semParents             map[*pdfgo.SemanticNode]*pdfgo.SemanticNode
	targetFormat           string
	pageRefToLocal         map[pdfgo.Reference]int
	selectedPages          []*pdfgo.Page
	pageBookmarks          map[int]string
	pageSheetNames         map[int]string
	xlsxLinkUsePlaceholder bool
	addWarning             func(Diagnostic)
	internalTargetMu       sync.Mutex
	internalTargetTop      map[int]float64
	ttcFacesMu             sync.Mutex
	ttcFaces               map[ooxPDFTTCFaceCacheKey]ooxPDFTTCFaceEntry
	ttcFacesOrder          []ooxPDFTTCFaceCacheKey
	ttcFacesBytes          int64
	progDigestMu           sync.Mutex
	progDigests            map[ooxFontPtrKey][32]byte
	progDigestOrder        []ooxFontPtrKey
	progDigestKeep         [][]byte
	toUniMu                sync.Mutex
	toUniCache             map[ooxPDFToUniCacheKey]map[rune]uint16
	toUniOrder             []ooxPDFToUniCacheKey
	toUniPairs             int
	embedFontMu            sync.Mutex
	streamEmbedMode        bool
	embedRawAgg            map[[32]byte]*ooxPDFEmbedRawAgg
	embedSlotByRaw         map[ooxPDFEmbedRawStyleKey]*ooxPDFEmbedSlotRec
	embedSlotOwner         map[ooxPDFEmbedSlotKey][32]byte
	embedSlotOrder         []*ooxPDFEmbedSlotRec
	embedDropped           map[ooxPDFEmbedRawStyleKey]bool
	embedFonts             []ooxExportEmbeddedFont
}

// ooxPDFSemTextMeta 保存单条文本节点从PDF语义结构树解析出的标题级别、列表标记与嵌套深度及表格单元格归属
type ooxPDFSemTextMeta struct {
	heading      int
	isList       bool
	listLevel    int
	artifactRole string
	tableNode    *pdfgo.SemanticNode
	rowNode      *pdfgo.SemanticNode
	cellNode     *pdfgo.SemanticNode
	isHeaderCell bool
	colSpan      int
	rowSpan      int
}

// ooxPDFSemCellBucket 汇聚归属同一Tagged PDF语义表单元格内的全部提取文本片段
type ooxPDFSemCellBucket struct {
	cellNode *pdfgo.SemanticNode
	isHeader bool
	colSpan  int
	rowSpan  int
	texts    []ooxExtractedText
}

// ooxPDFSemTableCollector 按页面语义树收集属于同一语义表的行与单元格内容
type ooxPDFSemTableCollector struct {
	tableNode *pdfgo.SemanticNode
	rowOrder  []*pdfgo.SemanticNode
	rowCells  map[*pdfgo.SemanticNode][]*ooxPDFSemCellBucket
	cellMap   map[*pdfgo.SemanticNode]*ooxPDFSemCellBucket
	minOrder  int
}

// ooxPDFPageMatrixPt 计算PDF页面用户坐标到左上原点向下Y轴pt坐标系的仿射矩阵与物理宽高
// 入参: page PDF页面指针
// 返回: pdfgo.Matrix 仿射变换矩阵, float64 页面宽pt, float64 页面高pt
func ooxPDFPageMatrixPt(page *pdfgo.Page) (pdfgo.Matrix, float64, float64) {
	mb := page.MediaBox
	b := page.CropBox
	hasMB := mb.XMax > mb.XMin && mb.YMax > mb.YMin
	hasCB := b.XMax > b.XMin && b.YMax > b.YMin
	switch {
	case hasMB && hasCB:
		inter := pdfgo.Rectangle{
			XMin: max(mb.XMin, b.XMin),
			YMin: max(mb.YMin, b.YMin),
			XMax: min(mb.XMax, b.XMax),
			YMax: min(mb.YMax, b.YMax),
		}
		if inter.XMax > inter.XMin && inter.YMax > inter.YMin {
			b = inter
		} else {
			b = mb
		}
	case hasMB:
		b = mb
	}
	scale := page.UserUnit
	if !finite(scale) || scale <= 0 {
		scale = 1.0
	}
	w, h := (b.XMax-b.XMin)*scale, (b.YMax-b.YMin)*scale
	m := pdfgo.Matrix{scale, 0, 0, -scale, -b.XMin * scale, b.YMax * scale}
	switch ((page.Rotation % 360) + 360) % 360 {
	case 90:
		m = pdfgo.Matrix{0, 1, -1, 0, h, 0}.Mul(m)
		w, h = h, w
	case 180:
		m = pdfgo.Matrix{-1, 0, 0, -1, w, h}.Mul(m)
	case 270:
		m = pdfgo.Matrix{0, -1, 1, 0, 0, w}.Mul(m)
		w, h = h, w
	}
	return m, w, h
}

// ooxPDFPathToGFX 将PDF用户空间路径经页面矩阵转换为左上原点pt坐标的gfxgo.Path
// 入参: p PDF路径, m 页面pt变换矩阵
// 返回: gfxgo.Path 转换后的路径, gfxgo.Rect 外接包围盒, bool 是否包含有效几何段
func ooxPDFPathToGFX(p pdfgo.Path, m pdfgo.Matrix) (gfxgo.Path, gfxgo.Rect, bool) {
	if len(p.Ops) == 0 || len(p.Points) == 0 {
		return gfxgo.Path{}, gfxgo.Rect{}, false
	}
	var pb gfxgo.PathBuilder
	ptOff := 0
	hasAny := false
	for _, op := range p.Ops {
		switch op {
		case pdfgo.PathMoveTo:
			if ptOff >= len(p.Points) {
				break
			}
			pt := m.Apply(p.Points[ptOff])
			ptOff++
			pb.MoveTo(gfxgo.Pt(pt.X, pt.Y))
			hasAny = true
		case pdfgo.PathLineTo:
			if ptOff >= len(p.Points) {
				break
			}
			pt := m.Apply(p.Points[ptOff])
			ptOff++
			pb.LineTo(gfxgo.Pt(pt.X, pt.Y))
			hasAny = true
		case pdfgo.PathCurveTo:
			if ptOff+2 >= len(p.Points) {
				break
			}
			c1 := m.Apply(p.Points[ptOff])
			c2 := m.Apply(p.Points[ptOff+1])
			end := m.Apply(p.Points[ptOff+2])
			ptOff += 3
			pb.CubicTo(gfxgo.Pt(c1.X, c1.Y), gfxgo.Pt(c2.X, c2.Y), gfxgo.Pt(end.X, end.Y))
			hasAny = true
		case pdfgo.PathClose:
			pb.Close()
		}
	}
	if !hasAny {
		return gfxgo.Path{}, gfxgo.Rect{}, false
	}
	built := pb.Build()
	bounds := built.Bounds()
	if bounds.Empty() && bounds.Width() < 1e-4 && bounds.Height() < 1e-4 {
		return gfxgo.Path{}, gfxgo.Rect{}, false
	}
	return built, bounds, true
}

// ooxClassifyGFXPath 对已是页面pt坐标的gfxgo.Path执行直线、矩形、圆角矩形、椭圆与自定义路径分类
// 入参: path 页面pt坐标路径, bounds 路径外接矩形
// 返回: string 预设名, bool 是否自定义路径, bool 是否直线, gfxgo.Point 起点, gfxgo.Point 终点, float64 旋转角, float64 圆角比
func ooxClassifyGFXPath(path gfxgo.Path, bounds gfxgo.Rect) (string, bool, bool, gfxgo.Point, gfxgo.Point, float64, float64) {
	moves, lines, curves, closes := 0, 0, 0, 0
	var linePts []gfxgo.Point
	var firstPt, lastPt gfxgo.Point
	for seg := range path.Segments() {
		switch seg.Verb {
		case gfxgo.VerbMove:
			moves++
			if moves == 1 {
				firstPt = seg.P0
				linePts = append(linePts, seg.P0)
			}
			lastPt = seg.P0
		case gfxgo.VerbLine:
			lines++
			if math.Hypot(seg.P0.X-lastPt.X, seg.P0.Y-lastPt.Y) > 1e-3 {
				linePts = append(linePts, seg.P0)
			}
			lastPt = seg.P0
		case gfxgo.VerbQuad:
			curves++
			lastPt = seg.P1
		case gfxgo.VerbCubic:
			curves++
			lastPt = seg.P2
		case gfxgo.VerbClose:
			closes++
		}
	}
	if moves == 1 && lines == 1 && curves == 0 && closes == 0 {
		return "line", false, true, firstPt, lastPt, 0, 0
	}
	w, h := bounds.Width(), bounds.Height()
	tol := max(min(w, h)*0.015, 0.35)
	if moves == 1 && curves == 0 && w > 1e-3 && h > 1e-3 {
		pts := linePts
		if len(pts) >= 2 && math.Hypot(pts[0].X-pts[len(pts)-1].X, pts[0].Y-pts[len(pts)-1].Y) <= tol {
			pts = pts[:len(pts)-1]
		}
		if len(pts) == 4 && (closes > 0 || math.Hypot(firstPt.X-lastPt.X, firstPt.Y-lastPt.Y) <= tol) {
			axisAligned := true
			for _, pt := range pts {
				onX := math.Abs(pt.X-bounds.Min.X) <= tol || math.Abs(pt.X-bounds.Max.X) <= tol
				onY := math.Abs(pt.Y-bounds.Min.Y) <= tol || math.Abs(pt.Y-bounds.Max.Y) <= tol
				if !onX || !onY {
					axisAligned = false
					break
				}
			}
			if axisAligned {
				return "rect", false, false, firstPt, lastPt, 0, 0
			}
		}
	}
	if moves == 1 && lines == 0 && curves == 4 && closes > 0 && w > 1e-3 && h > 1e-3 {
		cx, cy := bounds.Center().X, bounds.Center().Y
		rx, ry := w*0.5, h*0.5
		isEllipse := true
		for seg := range path.Segments() {
			if seg.Verb == gfxgo.VerbMove || seg.Verb == gfxgo.VerbCubic {
				ep := seg.P0
				if seg.Verb == gfxgo.VerbCubic {
					ep = seg.P2
				}
				nx := (ep.X - cx) / rx
				ny := (ep.Y - cy) / ry
				if math.Abs(nx*nx+ny*ny-1.0) > 0.06 || (math.Abs(nx) > 0.08 && math.Abs(ny) > 0.08) {
					isEllipse = false
					break
				}
			}
		}
		if isEllipse {
			return "ellipse", false, false, firstPt, lastPt, 0, 0
		}
	}
	if moves == 1 && lines == 4 && curves == 4 && closes > 0 && w > 1e-3 && h > 1e-3 {
		horizLen, vertLen := 0.0, 0.0
		hCnt, vCnt := 0, 0
		validRR := true
		prev := firstPt
		for seg := range path.Segments() {
			switch seg.Verb {
			case gfxgo.VerbMove:
				prev = seg.P0
			case gfxgo.VerbLine:
				dx, dy := math.Abs(seg.P0.X-prev.X), math.Abs(seg.P0.Y-prev.Y)
				if dy <= tol && dx > tol {
					hCnt++
					horizLen += dx
				} else if dx <= tol && dy > tol {
					vCnt++
					vertLen += dy
				} else {
					validRR = false
				}
				prev = seg.P0
			case gfxgo.VerbQuad:
				prev = seg.P1
			case gfxgo.VerbCubic:
				prev = seg.P2
			}
		}
		if validRR && hCnt == 2 && vCnt == 2 {
			rx := max(0.0, (w-horizLen*0.5)*0.5)
			ry := max(0.0, (h-vertLen*0.5)*0.5)
			r := 0.5 * (rx + ry)
			shortSide := min(w, h)
			if r > tol && math.Abs(rx-ry) <= max(r*0.25, tol) && shortSide > 1e-3 {
				return "roundRect", false, false, firstPt, lastPt, 0, min(max(r/shortSide, 0.0), 0.5)
			}
		}
	}
	return "rect", true, false, firstPt, lastPt, 0, 0
}

// ooxPDFPaintToScene 将PDF画刷转换为ooxgo.ScenePaint（支持实色、轴向与径向渐变，含组透明度合成）
// 入参: paint PDF画刷, pageMat 页面pt变换矩阵, groupAlpha 外层透明组不透明度
// 返回: *ooxgo.ScenePaint 场景画刷，不可见或需光栅回退时返回nil
func ooxPDFPaintToScene(paint pdfgo.Paint, pageMat pdfgo.Matrix, groupAlpha float64) *ooxgo.ScenePaint {
	if paint.None {
		return nil
	}
	alpha := paint.Alpha * groupAlpha
	if !finite(alpha) {
		alpha = 1.0
	}
	alpha = min(max(alpha, 0.0), 1.0)
	if alpha <= 0.004 {
		return nil
	}
	clamp01 := func(v float64) float32 {
		if !finite(v) {
			return 0
		}
		return float32(min(max(v, 0.0), 1.0))
	}
	if paint.Axial != nil && len(paint.Axial.Stops) >= 2 {
		gm := pageMat
		if paint.Axial.Matrix != (pdfgo.Matrix{}) {
			gm = pageMat.Mul(paint.Axial.Matrix)
		}
		s := gm.Apply(paint.Axial.Start)
		e := gm.Apply(paint.Axial.End)
		stops := make([]ooxgo.SceneGradientStop, len(paint.Axial.Stops))
		for i, st := range paint.Axial.Stops {
			stops[i] = ooxgo.SceneGradientStop{
				Offset: st.Position,
				Color:  gfxgo.Color{R: clamp01(st.RGB[0]), G: clamp01(st.RGB[1]), B: clamp01(st.RGB[2]), A: float32(alpha)},
			}
		}
		sp := ooxgo.LinearScenePaint(gfxgo.Pt(s.X, s.Y), gfxgo.Pt(e.X, e.Y), stops)
		return &sp
	}
	if paint.Radial != nil && len(paint.Radial.Stops) >= 2 {
		gm := pageMat
		if paint.Radial.Matrix != (pdfgo.Matrix{}) {
			gm = pageMat.Mul(paint.Radial.Matrix)
		}
		c := gm.Apply(paint.Radial.End)
		scale := math.Sqrt(math.Abs(gm[0]*gm[3] - gm[1]*gm[2]))
		if !finite(scale) || scale <= 0 {
			scale = 1.0
		}
		stops := make([]ooxgo.SceneGradientStop, len(paint.Radial.Stops))
		for i, st := range paint.Radial.Stops {
			stops[i] = ooxgo.SceneGradientStop{
				Offset: st.Position,
				Color:  gfxgo.Color{R: clamp01(st.RGB[0]), G: clamp01(st.RGB[1]), B: clamp01(st.RGB[2]), A: float32(alpha)},
			}
		}
		sp := ooxgo.RadialScenePaint(gfxgo.Pt(c.X, c.Y), max(paint.Radial.EndRadius*scale, 1.0), stops)
		return &sp
	}
	if paint.Function != nil || paint.Mesh != nil || paint.Tiling != nil || paint.Shading != nil {
		return nil
	}
	sp := ooxgo.SolidScenePaint(gfxgo.Color{R: clamp01(paint.RGB[0]), G: clamp01(paint.RGB[1]), B: clamp01(paint.RGB[2]), A: float32(alpha)})
	return &sp
}

// ooxBuildSemParentIndex 预构建SemanticTree子节点到父节点的映射以便O(1)沿祖先链查询语义角色
// 入参: tree PDF语义结构树
// 返回: map[*pdfgo.SemanticNode]*pdfgo.SemanticNode 子到父指针映射
func ooxBuildSemParentIndex(tree *pdfgo.SemanticTree) map[*pdfgo.SemanticNode]*pdfgo.SemanticNode {
	if tree == nil {
		return nil
	}
	parents := make(map[*pdfgo.SemanticNode]*pdfgo.SemanticNode, 256)
	var walk func(node, parent *pdfgo.SemanticNode)
	walk = func(node, parent *pdfgo.SemanticNode) {
		if node == nil {
			return
		}
		if parent != nil {
			parents[node] = parent
		}
		for _, ch := range node.Children {
			walk(ch, node)
		}
	}
	for _, root := range tree.Roots {
		walk(root, nil)
	}
	return parents
}

// ooxLookupSemTextMeta 按页面与MCID或Artifact信息查询文本图元的标题级、列表标记、Artifact角色与语义表单元格归属
// 入参: tree 语义树, parents 父节点映射, pageRef 页面间接引用, node 场景节点
// 返回: ooxPDFSemTextMeta 解析出的语义元数据
func ooxLookupSemTextMeta(tree *pdfgo.SemanticTree, parents map[*pdfgo.SemanticNode]*pdfgo.SemanticNode, pageRef pdfgo.Reference, node *pdfgo.SceneNode) ooxPDFSemTextMeta {
	var meta ooxPDFSemTextMeta
	if node != nil && node.Artifact != nil {
		sub := strings.ToLower(string(node.Artifact.Subtype))
		typ := strings.ToLower(string(node.Artifact.Type))
		switch {
		case sub == "header":
			meta.artifactRole = "header"
		case sub == "footer":
			meta.artifactRole = "footer"
		case typ == "pagination":
			meta.artifactRole = "pagination"
		}
	}
	if tree == nil || node == nil || !node.HasMCID {
		return meta
	}
	pageMap := tree.ByPage[pageRef]
	if pageMap == nil {
		return meta
	}
	leaf := pageMap[node.MCID]
	listDepth := 0
	for cur := leaf; cur != nil; cur = parents[cur] {
		role := string(cur.Role)
		if meta.heading == 0 {
			switch role {
			case "H1", "Title":
				meta.heading = 1
			case "H2":
				meta.heading = 2
			case "H3":
				meta.heading = 3
			case "H4":
				meta.heading = 4
			case "H5":
				meta.heading = 5
			case "H6":
				meta.heading = 6
			}
		}
		if role == "LI" || role == "LBody" || role == "Lbl" {
			meta.isList = true
		}
		if role == "L" {
			listDepth++
		}
		if (role == "TD" || role == "TH") && meta.cellNode == nil {
			meta.cellNode = cur
			meta.isHeaderCell = role == "TH"
			meta.colSpan = 1
			meta.rowSpan = 1
			if cur.Table != nil {
				if cur.Table.ColSpan > 1 {
					meta.colSpan = cur.Table.ColSpan
				}
				if cur.Table.RowSpan > 1 {
					meta.rowSpan = cur.Table.RowSpan
				}
			}
		} else if role == "TR" && meta.rowNode == nil {
			meta.rowNode = cur
		} else if role == "Table" && meta.tableNode == nil {
			meta.tableNode = cur
		}
	}
	if meta.isList && listDepth > 0 {
		meta.listLevel = min(listDepth, 9)
	}
	return meta
}

// ooxApplyAlphaToImage 对图像应用非1.0组透明度以供高压缩透明PNG编码
// 入参: src 源图像, alpha 不透明度(0至1)
// 返回: image.Image 带透明度的RGBA图像
func ooxApplyAlphaToImage(src image.Image, alpha float64) image.Image {
	if src == nil || alpha >= 0.999 {
		return src
	}
	b := src.Bounds()
	dst := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := color.NRGBAModel.Convert(src.At(x, y)).(color.NRGBA)
			c.A = uint8(min(max(math.Round(float64(c.A)*alpha), 0), 255))
			dst.SetNRGBA(x-b.Min.X, y-b.Min.Y, c)
		}
	}
	return dst
}

// ooxDecomposePDFImageMatrix 将PDF图像单位方形[0,1]x[0,1]在页面pt坐标下的仿射变换精确分解为外接框、旋转角与翻转标志
// 入参: m 组合后的单位方形到页面pt变换矩阵
// 返回: gfxgo.Rect 未旋转居中包围盒pt, float64 顺时针旋转角度, bool 水平翻转, bool 垂直翻转
func ooxDecomposePDFImageMatrix(m pdfgo.Matrix) (gfxgo.Rect, float64, bool, bool) {
	tl := m.Apply(pdfgo.Point{X: 0, Y: 1})
	tr := m.Apply(pdfgo.Point{X: 1, Y: 1})
	bl := m.Apply(pdfgo.Point{X: 0, Y: 0})
	center := m.Apply(pdfgo.Point{X: 0.5, Y: 0.5})
	ux, uy := tr.X-tl.X, tr.Y-tl.Y
	vx, vy := bl.X-tl.X, bl.Y-tl.Y
	w := math.Hypot(ux, uy)
	h := math.Hypot(vx, vy)
	bounds := gfxgo.RectXYWH(center.X-w*0.5, center.Y-h*0.5, w, h)
	det := ux*vy - uy*vx
	var rot float64
	var flipH, flipV bool
	if det < 0 {
		if ux < 0 && math.Abs(uy) < 1e-4 && vy > 0 {
			flipH = true
		} else {
			flipV = true
			rot = math.Atan2(uy, ux) * 180.0 / math.Pi
		}
	} else {
		rot = math.Atan2(uy, ux) * 180.0 / math.Pi
	}
	if math.Abs(rot) < 0.05 {
		rot = 0
	}
	return bounds, rot, flipH, flipV
}

// ooxPDFDictTextString 解析PDF字典指定键的Unicode或PDFDocEncoding文本字符串值
// 入参: pr PDF阅读器, dict 源字典, key 键名
// 返回: string 解码后的纯文本字符串
func ooxPDFDictTextString(pr *pdfgo.Reader, dict pdfgo.Dictionary, key pdfgo.Name) string {
	raw, ok := dict[key]
	if !ok {
		return ""
	}
	resolved, err := pr.Resolve(raw)
	if err != nil {
		return ""
	}
	sVal, ok := resolved.(pdfgo.String)
	if !ok {
		return ""
	}
	decoded, dErr := pdfgo.DecodeTextString(sVal)
	if dErr != nil {
		return strings.TrimSpace(string(sVal))
	}
	return strings.TrimSpace(decoded)
}

// ooxExtractPDFPageAnnotationsWithCache 单遍扫描PDF页面注解提取外部URI、内部Dest/GoTo跳转链接与批注，并按目标格式转换内部跳转目标
// 入参: ctx 取消上下文, pr PDF阅读器, page 目标页面, pageMat 页面pt变换矩阵, cache 可选直连导出缓存（提供目标页索引与格式转换上下文）
// 返回: []ooxLinkPt 链接热区切片, []ooxExtractedComment 页面批注切片, error 取消错误
func ooxExtractPDFPageAnnotationsWithCache(ctx context.Context, pr *pdfgo.Reader, page *pdfgo.Page, pageMat pdfgo.Matrix, cache *ooxPDFDirectCache) ([]ooxLinkPt, []ooxExtractedComment, error) {
	annots, err := page.AnnotationsContext(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, nil, ctxErr
		}
		return nil, nil, nil
	}
	if len(annots) == 0 {
		return nil, nil, nil
	}
	baseURI, _ := pr.BaseURI()
	var links []ooxLinkPt
	var comments []ooxExtractedComment
	resolveInternalLink := func(destObj pdfgo.Object, rect gfxgo.Rect) {
		if destObj == nil || rect.Empty() {
			return
		}
		dest, dErr := pr.ReadDestination(ctx, destObj)
		if dErr != nil || dest.Page.Number <= 0 {
			return
		}
		targetPageObj := page
		localIdx := -1
		if cache != nil && len(cache.pageRefToLocal) > 0 {
			if idx, ok := cache.pageRefToLocal[dest.Page]; ok && idx >= 0 && idx < len(cache.selectedPages) {
				localIdx = idx
				targetPageObj = cache.selectedPages[idx]
			} else {
				return
			}
		} else if dest.Page != page.Reference {
			targetPageObj = nil
		}
		var topPt float64
		var hasTop bool
		if targetPageObj != nil {
			topPt, hasTop = ooxPDFDestTopPt(pr, targetPageObj, dest)
		}
		ofdDest := &Dest{
			Type:   string(dest.Mode),
			PageID: fmt.Sprintf("%d %d", dest.Page.Number, dest.Page.Generation),
		}
		if ofdDest.Type == "" {
			ofdDest.Type = "XYZ"
		}
		if hasTop {
			topMM := topPt * ooxMMPerPt
			ofdDest.Top = &topMM
		}
		var uri string
		if cache != nil && localIdx >= 0 {
			switch cache.targetFormat {
			case FormatPPTX:
				uri = fmt.Sprintf("ppt/slides/slide%d.xml", localIdx+1)
			case FormatDOCX:
				if bmName := cache.pageBookmarks[localIdx]; bmName != "" {
					uri = "#" + bmName
					cache.recordInternalTarget(localIdx, topPt, hasTop)
				}
			case FormatXLSX:
				if cache.xlsxLinkUsePlaceholder {
					uri = fmt.Sprintf("#%s%d__", ooxXLSXPageLinkPrefix, localIdx)
				} else {
					shName := cache.pageSheetNames[localIdx]
					if shName == "" {
						shName = fmt.Sprintf("第%d页", localIdx+1)
					}
					uri = fmt.Sprintf("#'%s'!A1", strings.ReplaceAll(shName, "'", "''"))
				}
			}
		}
		links = append(links, ooxLinkPt{uri: uri, dest: ofdDest, rect: rect})
	}
	for _, an := range annots {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, nil, ctxErr
		}
		p0 := pageMat.Apply(pdfgo.Point{X: an.Rect.XMin, Y: an.Rect.YMin})
		p1 := pageMat.Apply(pdfgo.Point{X: an.Rect.XMax, Y: an.Rect.YMax})
		rect := gfxgo.Rect{Min: gfxgo.Pt(min(p0.X, p1.X), min(p0.Y, p1.Y)), Max: gfxgo.Pt(max(p0.X, p1.X), max(p0.Y, p1.Y))}
		if an.Subtype == "Link" {
			if destObj, okDest := an.Dictionary["Dest"]; okDest && destObj != nil {
				resolveInternalLink(destObj, rect)
				continue
			}
			actObj, ok := an.Dictionary["A"]
			if !ok {
				continue
			}
			resolved, rErr := pr.Resolve(actObj)
			if rErr != nil {
				continue
			}
			dict, ok := resolved.(pdfgo.Dictionary)
			if !ok {
				continue
			}
			sVal, _ := pr.Resolve(dict["S"])
			switch sVal {
			case pdfgo.Name("URI"):
				uVal, uErr := pr.Resolve(dict["URI"])
				if uErr != nil {
					continue
				}
				uStr, ok := uVal.(pdfgo.String)
				if !ok || strings.TrimSpace(string(uStr)) == "" {
					continue
				}
				uri := strings.TrimSpace(string(uStr))
				if baseURI != "" && !strings.Contains(uri, "://") && !strings.HasPrefix(uri, "mailto:") {
					uri = strings.TrimRight(baseURI, "/") + "/" + strings.TrimLeft(uri, "/")
				}
				if !rect.Empty() {
					links = append(links, ooxLinkPt{uri: uri, rect: rect})
				}
			case pdfgo.Name("GoTo"):
				resolveInternalLink(dict["D"], rect)
			}
			continue
		}
		switch an.Subtype {
		case "Text", "FreeText", "Highlight", "Underline", "Squiggly", "StrikeOut", "Caret":
			content := ooxPDFDictTextString(pr, an.Dictionary, "Contents")
			if content == "" {
				continue
			}
			author := ooxPDFDictTextString(pr, an.Dictionary, "T")
			if author == "" {
				author = "Author"
			}
			date := ooxPDFDictTextString(pr, an.Dictionary, "M")
			if date == "" {
				date = ooxPDFDictTextString(pr, an.Dictionary, "CreationDate")
			}
			date = ooxNormalizeISODateTime(date)
			if rect.Empty() {
				rect = gfxgo.RectXYWH(36, 36, 16, 16)
			}
			comments = append(comments, ooxExtractedComment{
				author:  author,
				date:    date,
				text:    content,
				bounds:  rect,
				subtype: string(an.Subtype),
			})
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return links, comments, nil
}

// ooxBuildSemTables 将单页Tagged PDF收集到的语义表格构建为结构化ooxExportTable切片并返回已消耗文本顺序集合
// 入参: collectors 本页语义表收集器列表
// 返回: []ooxExportTable 结构化语义表格切片, map[int]bool 已被语义表吸收的文本order集合
func ooxBuildSemTables(collectors []*ooxPDFSemTableCollector) ([]ooxExportTable, map[int]bool) {
	if len(collectors) == 0 {
		return nil, nil
	}
	consumed := make(map[int]bool)
	var tables []ooxExportTable
	for _, tc := range collectors {
		if len(tc.rowOrder) < 2 {
			continue
		}
		nRows := len(tc.rowOrder)
		nCols := 0
		type placedCell struct {
			r, c, rs, cs int
			bucket       *ooxPDFSemCellBucket
		}
		var placed []placedCell
		occ := make([][]bool, nRows)
		for r, rNode := range tc.rowOrder {
			buckets := tc.rowCells[rNode]
			cCur := 0
			for _, b := range buckets {
				for cCur < len(occ[r]) && occ[r][cCur] {
					cCur++
				}
				cs := max(b.colSpan, 1)
				rs := min(max(b.rowSpan, 1), nRows-r)
				needCols := cCur + cs
				if needCols > nCols {
					nCols = needCols
				}
				for dr := 0; dr < rs; dr++ {
					for len(occ[r+dr]) < needCols {
						occ[r+dr] = append(occ[r+dr], false)
					}
					for dc := 0; dc < cs; dc++ {
						occ[r+dr][cCur+dc] = true
					}
				}
				placed = append(placed, placedCell{r: r, c: cCur, rs: rs, cs: cs, bucket: b})
				cCur += cs
			}
		}
		if nCols < 2 || len(placed) < 4 {
			continue
		}
		colMinX := make([]float64, nCols)
		colMaxX := make([]float64, nCols)
		rowMinY := make([]float64, nRows)
		rowMaxY := make([]float64, nRows)
		for c := range nCols {
			colMinX[c], colMaxX[c] = math.Inf(1), math.Inf(-1)
		}
		for r := range nRows {
			rowMinY[r], rowMaxY[r] = math.Inf(1), math.Inf(-1)
		}
		var frame gfxgo.Rect
		hasFrame := false
		for _, pc := range placed {
			for _, tx := range pc.bucket.texts {
				if !hasFrame {
					frame, hasFrame = tx.bounds, true
				} else {
					frame = frame.Union(tx.bounds)
				}
				if pc.cs == 1 {
					colMinX[pc.c] = min(colMinX[pc.c], tx.bounds.Min.X)
					colMaxX[pc.c] = max(colMaxX[pc.c], tx.bounds.Max.X)
				}
				if pc.rs == 1 {
					rowMinY[pc.r] = min(rowMinY[pc.r], tx.bounds.Min.Y)
					rowMaxY[pc.r] = max(rowMaxY[pc.r], tx.bounds.Max.Y)
				}
			}
		}
		if !hasFrame || frame.Width() < 24.0 || frame.Height() < 12.0 {
			continue
		}
		xs := make([]float64, nCols+1)
		xs[0] = frame.Min.X
		xs[nCols] = frame.Max.X
		for c := 1; c < nCols; c++ {
			if finite(colMaxX[c-1]) && finite(colMinX[c]) && colMinX[c] >= colMaxX[c-1]-4.0 {
				xs[c] = 0.5 * (colMaxX[c-1] + colMinX[c])
			} else {
				xs[c] = frame.Min.X + frame.Width()*float64(c)/float64(nCols)
			}
			if xs[c] <= xs[c-1]+6.0 {
				xs[c] = xs[c-1] + max(frame.Width()/float64(nCols), 12.0)
			}
		}
		if xs[nCols] <= xs[nCols-1]+6.0 {
			xs[nCols] = xs[nCols-1] + 24.0
		}
		ys := make([]float64, nRows+1)
		ys[0] = frame.Min.Y
		ys[nRows] = frame.Max.Y
		for r := 1; r < nRows; r++ {
			if finite(rowMaxY[r-1]) && finite(rowMinY[r]) && rowMinY[r] >= rowMaxY[r-1]-4.0 {
				ys[r] = 0.5 * (rowMaxY[r-1] + rowMinY[r])
			} else {
				ys[r] = frame.Min.Y + frame.Height()*float64(r)/float64(nRows)
			}
			if ys[r] <= ys[r-1]+4.0 {
				ys[r] = ys[r-1] + max(frame.Height()/float64(nRows), 10.0)
			}
		}
		if ys[nRows] <= ys[nRows-1]+4.0 {
			ys[nRows] = ys[nRows-1] + 14.0
		}
		cells := make([][]TableCell, nRows)
		cellTexts := make([][][]ooxExtractedText, nRows)
		for r := range nRows {
			cells[r] = make([]TableCell, nCols)
			cellTexts[r] = make([][]ooxExtractedText, nCols)
			for c := range nCols {
				cells[r][c] = TableCell{RowSpan: 1, ColSpan: 1}
			}
		}
		headerRow := false
		for _, pc := range placed {
			cells[pc.r][pc.c] = TableCell{RowSpan: pc.rs, ColSpan: pc.cs}
			cellTexts[pc.r][pc.c] = pc.bucket.texts
			if pc.r == 0 && pc.bucket.isHeader {
				headerRow = true
			}
			for dr := 0; dr < pc.rs; dr++ {
				for dc := 0; dc < pc.cs; dc++ {
					if dr != 0 || dc != 0 {
						cells[pc.r+dr][pc.c+dc] = TableCell{Covered: true}
					}
				}
			}
		}
		fnames := make(map[string]string)
		hasHeaderFeat, runEmbedKeys, runLinkURIs := ooxPopulateTableCellsContent(cells, cellTexts, xs, ys, fnames)
		cols := make([]TableColumn, nCols)
		for c := range nCols {
			cols[c] = TableColumn{Width: max((xs[c+1]-xs[c])*ooxMMPerPt, 1.0)}
		}
		rows := make([]TableRow, nRows)
		for r := range nRows {
			rows[r] = TableRow{Height: max((ys[r+1]-ys[r])*ooxMMPerPt, 1.0), Header: r == 0 && (headerRow || hasHeaderFeat)}
		}
		tbl := Table{
			Columns: cols,
			Rows:    rows,
			Cells:   cells,
			Style:   TableStyle{Border: TableBorder{Style: TableBorderSolid, Width: 0.25, Color: "160 170 185"}},
		}
		if !tableGridValid(tbl) {
			continue
		}
		for _, pc := range placed {
			for _, tx := range pc.bucket.texts {
				consumed[tx.order] = true
			}
		}
		tables = append(tables, ooxExportTable{
			table:        tbl,
			framePt:      frame,
			fontNames:    fnames,
			runEmbedKeys: runEmbedKeys,
			runLinkURIs:  runLinkURIs,
			order:        tc.minOrder,
			semantic:     true,
		})
	}
	return tables, consumed
}

// ooxParseSFNTBasic 解析单字面SFNT基础表目录、字形数、轮廓格式与Unicode cmap存在性
// 入参: single 单字面SFNT字节
// 返回: *basefont.SFNT 已解析字体对象, map[string][]byte 表目录映射, uint16 字形总数, bool 是否TrueType轮廓, bool 是否含有效Unicode cmap, bool 是否解析成功
func ooxParseSFNTBasic(single []byte) (*basefont.SFNT, map[string][]byte, uint16, bool, bool, bool) {
	sfnt, err := basefont.ParseSFNT(single)
	if err == nil && sfnt != nil && sfnt.NumGlyphs() > 0 {
		return sfnt, sfnt.Tables, sfnt.NumGlyphs(), sfnt.IsTrueType, sfnt.HasUnicodeCmap(), true
	}
	if len(single) < 12 {
		return nil, nil, 0, false, false, false
	}
	sfntVer := binary.BigEndian.Uint32(single[0:4])
	if sfntVer != 0x00010000 && sfntVer != 0x4F54544F && sfntVer != 0x74727565 {
		return nil, nil, 0, false, false, false
	}
	isTrueType := sfntVer != 0x4F54544F
	nTbl := int(binary.BigEndian.Uint16(single[4:6]))
	if nTbl <= 0 || len(single) < 12+nTbl*16 {
		return nil, nil, 0, false, false, false
	}
	rawTables := make(map[string][]byte, nTbl+1)
	for i := 0; i < nTbl; i++ {
		off := 12 + i*16
		tag := string(single[off : off+4])
		tOff := uint64(binary.BigEndian.Uint32(single[off+8 : off+12]))
		tLen := uint64(binary.BigEndian.Uint32(single[off+12 : off+16]))
		if tOff+tLen > uint64(len(single)) {
			return nil, nil, 0, false, false, false
		}
		rawTables[tag] = single[tOff : tOff+tLen]
	}
	maxp := rawTables["maxp"]
	if len(rawTables["head"]) < 54 || len(rawTables["hhea"]) < 36 || len(maxp) < 6 || len(rawTables["hmtx"]) == 0 {
		return nil, nil, 0, false, false, false
	}
	numGlyphs := binary.BigEndian.Uint16(maxp[4:6])
	if numGlyphs == 0 {
		return nil, nil, 0, false, false, false
	}
	return nil, rawTables, numGlyphs, isTrueType, false, true
}

// ooxExtractPDFToUniMap 经pdfgo字体编码与CMap管线将内容流字符码精准映射为单字面真实GID
// 入参: ctx 取消上下文, f PDF字体对象, numGlyphs 字体总字形数
// 返回: map[rune]uint16 字符到真实GID映射表
func ooxExtractPDFToUniMap(ctx context.Context, f *pdfgo.Font, numGlyphs uint16) map[rune]uint16 {
	if f == nil || numGlyphs == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if gm, err := f.GlyphMapContext(ctx); err == nil {
		if len(gm) == 0 {
			return nil
		}
		toUniMap := make(map[rune]uint16, len(gm))
		for r, gid := range gm {
			if r > 0 && gid > 0 && gid < numGlyphs {
				toUniMap[r] = gid
			}
		}
		if len(toUniMap) == 0 {
			return nil
		}
		return toUniMap
	} else if ctx.Err() != nil {
		return nil
	}
	if len(f.Unicode) == 0 {
		return nil
	}
	codes := make([]string, 0, len(f.Unicode))
	for codeBytes := range f.Unicode {
		if len(codeBytes) > 0 {
			codes = append(codes, codeBytes)
		}
	}
	slices.Sort(codes)
	toUniMap := make(map[rune]uint16, len(codes))
	glyphBuf := make([]pdfgo.Glyph, 0, 2)
	for _, codeBytes := range codes {
		uniText := f.Unicode[codeBytes]
		if uniText == "" {
			continue
		}
		r, sz := utf8.DecodeRuneInString(uniText)
		if r == utf8.RuneError || sz != len(uniText) || r == 0 {
			continue
		}
		glyphs, err := f.DecodeInto(ctx, []byte(codeBytes), glyphBuf[:0])
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			continue
		}
		if len(glyphs) != 1 {
			continue
		}
		g := glyphs[0]
		if !g.HasID || g.ID == 0 || g.ID >= numGlyphs || g.Name == ".notdef" {
			continue
		}
		if f.Subtype == pdfgo.Name("Type0") && g.CID == 0 {
			continue
		}
		if _, exists := toUniMap[r]; !exists {
			toUniMap[r] = g.ID
		}
	}
	if len(toUniMap) == 0 {
		return nil
	}
	return toUniMap
}

// ooxBuildSFNTNameTable 构造仅含目标字族与粗斜元信息的OpenType标准Format0 name表
// 入参: family 目标导出字族名, bold 是否粗体, italic 是否斜体
// 返回: []byte 规范OpenType name表字节
func ooxBuildSFNTNameTable(family string, bold, italic bool) []byte {
	fam := strings.TrimSpace(family)
	if fam == "" {
		return nil
	}
	if famRunes := []rune(fam); len(famRunes) > 256 {
		fam = strings.TrimSpace(string(famRunes[:256]))
		if fam == "" {
			return nil
		}
	}
	subfam := "Regular"
	if bold && italic {
		subfam = "Bold Italic"
	} else if bold {
		subfam = "Bold"
	} else if italic {
		subfam = "Italic"
	}
	fullName := fam
	if subfam != "Regular" {
		fullName = fam + " " + subfam
	}
	var psBuf strings.Builder
	for _, r := range fam {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			psBuf.WriteRune(r)
			if psBuf.Len() >= 63 {
				break
			}
		}
	}
	psName := psBuf.String()
	if psName == "" {
		psName = "EmbeddedFont"
	}
	type nameEntry struct {
		platformID uint16
		encodingID uint16
		langID     uint16
		nameID     uint16
		data       []byte
	}
	encodeUTF16BE := func(s string) []byte {
		u16 := utf16.Encode([]rune(s))
		out := make([]byte, len(u16)*2)
		for i, v := range u16 {
			binary.BigEndian.PutUint16(out[i*2:i*2+2], v)
		}
		return out
	}
	isPureASCII := func(s string) bool {
		for i := 0; i < len(s); i++ {
			if s[i] < 0x20 || s[i] > 0x7E {
				return false
			}
		}
		return true
	}
	var entries []nameEntry
	if isPureASCII(fam) {
		entries = append(entries,
			nameEntry{platformID: 1, encodingID: 0, langID: 0, nameID: 1, data: []byte(fam)},
			nameEntry{platformID: 1, encodingID: 0, langID: 0, nameID: 2, data: []byte(subfam)},
			nameEntry{platformID: 1, encodingID: 0, langID: 0, nameID: 4, data: []byte(fullName)},
			nameEntry{platformID: 1, encodingID: 0, langID: 0, nameID: 6, data: []byte(psName)},
		)
	}
	entries = append(entries,
		nameEntry{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 1, data: encodeUTF16BE(fam)},
		nameEntry{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 2, data: encodeUTF16BE(subfam)},
		nameEntry{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 4, data: encodeUTF16BE(fullName)},
		nameEntry{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 6, data: encodeUTF16BE(psName)},
	)
	strOff := 6 + len(entries)*12
	strLen := 0
	for _, ent := range entries {
		strLen += len(ent.data)
	}
	buf := make([]byte, strOff+strLen)
	binary.BigEndian.PutUint16(buf[0:2], 0)
	binary.BigEndian.PutUint16(buf[2:4], uint16(len(entries)))
	binary.BigEndian.PutUint16(buf[4:6], uint16(strOff))
	curStr := 0
	for i, ent := range entries {
		recOff := 6 + i*12
		binary.BigEndian.PutUint16(buf[recOff:recOff+2], ent.platformID)
		binary.BigEndian.PutUint16(buf[recOff+2:recOff+4], ent.encodingID)
		binary.BigEndian.PutUint16(buf[recOff+4:recOff+6], ent.langID)
		binary.BigEndian.PutUint16(buf[recOff+6:recOff+8], ent.nameID)
		binary.BigEndian.PutUint16(buf[recOff+8:recOff+10], uint16(len(ent.data)))
		binary.BigEndian.PutUint16(buf[recOff+10:recOff+12], uint16(curStr))
		copy(buf[strOff+curStr:], ent.data)
		curStr += len(ent.data)
	}
	return buf
}

// ooxAllocUniqueEmbedFamily 为同字族同样式但底层子集不同的PDF嵌入字体分配长度安全且全局唯一的区分字族名
// 入参: origFam 原始规范化字族名, style 字体样式名, owners 已占用(family,style)槽位映射
// 返回: string 唯一区分字族名
func ooxAllocUniqueEmbedFamily(origFam, style string, owners map[ooxPDFEmbedSlotKey][32]byte) string {
	base := strings.TrimSpace(origFam)
	if base == "" {
		base = "EmbeddedFont"
	}
	baseRunes := []rune(base)
	for seq := 2; ; seq++ {
		suffix := "_" + strconv.Itoa(seq)
		maxPrefix := max(31-len(suffix), 1)
		prefix := base
		if len(baseRunes) > maxPrefix {
			prefix = string(baseRunes[:maxPrefix])
		}
		cand := prefix + suffix
		if _, exists := owners[ooxPDFEmbedSlotKey{family: cand, style: style}]; !exists {
			return cand
		}
	}
}

// ooxEmbedStyleName 按粗斜标志返回OOXML嵌入字体标准样式名
// 入参: bold 是否粗体, italic 是否斜体
// 返回: string 样式名
func ooxEmbedStyleName(bold, italic bool) string {
	if bold && italic {
		return "boldItalic"
	}
	if bold {
		return "bold"
	}
	if italic {
		return "italic"
	}
	return "regular"
}

// ooxRevokePageEmbedFonts 撤销单页内被丢弃嵌入字体在正文、OCR与表格Run上的嵌入标记并还原曾被重定位的原字族与双槽字族
// 入参: ep 单页提取结果, dropped 被丢弃的原始字体哈希与样式集合
func ooxRevokePageEmbedFonts(ep *ooxExtractedPage, dropped map[ooxPDFEmbedRawStyleKey]bool) {
	if ep == nil || len(dropped) == 0 {
		return
	}
	var zero [32]byte
	revokeTexts := func(list []ooxExtractedText) bool {
		changed := false
		for i := range list {
			tx := &list[i]
			if !tx.hasEmbedFont && !tx.embedRetargeted && tx.origEmbedFam == "" {
				continue
			}
			if !dropped[ooxPDFEmbedRawStyleKey{rawSum: tx.embedFontKey, style: ooxEmbedStyleName(tx.bold, tx.italic)}] {
				continue
			}
			if tx.origEmbedFam != "" {
				tx.fontFamily = tx.origEmbedFam
				tx.origEmbedFam = ""
			}
			tx.fontAscii, tx.fontEastAsia = ooxSplitRunFonts(tx.fontFamily)
			tx.embedRetargeted = false
			tx.hasEmbedFont = false
			tx.embedFontKey = zero
			changed = true
		}
		return changed
	}
	changed := revokeTexts(ep.texts)
	if revokeTexts(ep.ocrTexts) {
		changed = true
	}
	for ti := range ep.tables {
		et := &ep.tables[ti]
		if len(et.runEmbedKeys) == 0 {
			continue
		}
		for rIdx := range et.table.Cells {
			for cIdx := range et.table.Cells[rIdx] {
				pos := [2]int{rIdx, cIdx}
				cellKeys := et.runEmbedKeys[pos]
				if len(cellKeys) == 0 {
					continue
				}
				runs := et.table.Cells[rIdx][cIdx].Content.Runs
				anyRemain := false
				for ri := range cellKeys {
					if !cellKeys[ri].has {
						continue
					}
					bold, italic := false, false
					if ri < len(runs) {
						bold = runs[ri].Format.Bold
						italic = runs[ri].Format.Italic
					}
					if dropped[ooxPDFEmbedRawStyleKey{rawSum: cellKeys[ri].key, style: ooxEmbedStyleName(bold, italic)}] {
						cellKeys[ri].has = false
						cellKeys[ri].key = zero
						if ri < len(runs) && cellKeys[ri].origFont != "" {
							runs[ri].Format.Font = cellKeys[ri].origFont
							if et.fontNames != nil {
								et.fontNames[cellKeys[ri].origFont] = cellKeys[ri].origFont
							}
							cellKeys[ri].origFont = ""
						}
					} else {
						anyRemain = true
					}
				}
				if !anyRemain {
					delete(et.runEmbedKeys, pos)
				}
			}
		}
		if len(et.runEmbedKeys) == 0 {
			et.runEmbedKeys = nil
		}
	}
	if changed {
		ep.linesReady = false
	}
}

// ooxPruneUnembeddedPageFontFlags 仅保留确认进入最终嵌入字族集合的文本与表格嵌入标记并对其余项恢复正常回退字体
// 入参: pages 页面提取结果切片, embedFonts 最终确认成功嵌入的字体列表
func ooxPruneUnembeddedPageFontFlags(pages []*ooxExtractedPage, embedFonts []ooxExportEmbeddedFont) {
	if len(pages) == 0 {
		return
	}
	embedded := make(map[ooxPDFEmbedSlotKey]bool, len(embedFonts))
	for _, ef := range embedFonts {
		if ef.family != "" && len(ef.data) >= 12 {
			st := ef.style
			if st == "" {
				st = "regular"
			}
			embedded[ooxPDFEmbedSlotKey{family: ef.family, style: st}] = true
		}
	}
	var zero [32]byte
	pruneTexts := func(list []ooxExtractedText) bool {
		changed := false
		for i := range list {
			tx := &list[i]
			if !tx.hasEmbedFont && !tx.embedRetargeted && tx.origEmbedFam == "" {
				continue
			}
			st := ooxEmbedStyleName(tx.bold, tx.italic)
			if tx.hasEmbedFont && embedded[ooxPDFEmbedSlotKey{family: tx.fontFamily, style: st}] {
				continue
			}
			tx.hasEmbedFont = false
			tx.embedRetargeted = false
			tx.embedFontKey = zero
			if tx.origEmbedFam != "" {
				tx.fontFamily = tx.origEmbedFam
				tx.origEmbedFam = ""
			}
			tx.fontAscii, tx.fontEastAsia = ooxSplitRunFonts(tx.fontFamily)
			changed = true
		}
		return changed
	}
	for _, ep := range pages {
		if ep == nil {
			continue
		}
		changed := pruneTexts(ep.texts)
		if pruneTexts(ep.ocrTexts) {
			changed = true
		}
		for ti := range ep.tables {
			et := &ep.tables[ti]
			if len(et.runEmbedKeys) == 0 {
				continue
			}
			for rIdx := range et.table.Cells {
				for cIdx := range et.table.Cells[rIdx] {
					pos := [2]int{rIdx, cIdx}
					cellKeys := et.runEmbedKeys[pos]
					if len(cellKeys) == 0 {
						continue
					}
					runs := et.table.Cells[rIdx][cIdx].Content.Runs
					anyRemain := false
					for ri := range cellKeys {
						if !cellKeys[ri].has {
							continue
						}
						if ri >= len(runs) {
							cellKeys[ri].has = false
							cellKeys[ri].key = zero
							cellKeys[ri].origFont = ""
							continue
						}
						rf := &runs[ri].Format
						fam := ooxResolveTableFontFamily(et.fontNames, rf.Font)
						st := ooxEmbedStyleName(rf.Bold, rf.Italic)
						if embedded[ooxPDFEmbedSlotKey{family: fam, style: st}] {
							anyRemain = true
							continue
						}
						cellKeys[ri].has = false
						cellKeys[ri].key = zero
						if cellKeys[ri].origFont != "" {
							rf.Font = cellKeys[ri].origFont
							if et.fontNames != nil {
								et.fontNames[cellKeys[ri].origFont] = cellKeys[ri].origFont
							}
							cellKeys[ri].origFont = ""
						}
					}
					if !anyRemain {
						delete(et.runEmbedKeys, pos)
					}
				}
			}
			if len(et.runEmbedKeys) == 0 {
				et.runEmbedKeys = nil
			}
		}
		if changed {
			ep.linesReady = false
		}
	}
}

// ooxRetargetPageEmbedFontFamily 将单页内归属冲突子集或同源别名字体的正文、OCR与表格Run字族引用同步改写为目标嵌入字族名
// 入参: ep 单页提取结果, rawSum 原始PDF字体程序哈希, origFams 关联原规范化字族名列表, assignedFam 分配的目标字族名, bold 是否粗体, italic 是否斜体, usedRuneToGID 本页字符到GID映射, toUniMap 本页ToUnicode映射
func ooxRetargetPageEmbedFontFamily(ep *ooxExtractedPage, rawSum [32]byte, origFams []string, assignedFam string, bold, italic bool, usedRuneToGID, toUniMap map[rune]uint16) {
	if ep == nil || assignedFam == "" {
		return
	}
	origSet := make(map[string]bool, len(origFams))
	for _, f := range origFams {
		if f != "" {
			origSet[f] = true
		}
	}
	hasRune := func(r rune) bool {
		if _, ok := usedRuneToGID[r]; ok {
			return true
		}
		if gid, ok := toUniMap[r]; ok && gid > 0 {
			return true
		}
		return false
	}
	updateTexts := func(list []ooxExtractedText) bool {
		changed := false
		for i := range list {
			tx := &list[i]
			if !tx.hasEmbedFont || tx.embedFontKey != rawSum || tx.bold != bold || tx.italic != italic {
				continue
			}
			prevFam := tx.fontFamily
			newFam := assignedFam
			newAscii := tx.fontAscii
			newEA := tx.fontEastAsia
			if newAscii == "" || newAscii == prevFam || origSet[newAscii] {
				newAscii = assignedFam
			}
			if newEA == "" || newEA == prevFam || origSet[newEA] {
				newEA = assignedFam
			}
			for _, r := range tx.text {
				if unicode.IsSpace(r) {
					continue
				}
				if hasRune(r) {
					if r <= 0x7F {
						newAscii = assignedFam
					} else {
						newEA = assignedFam
					}
				}
			}
			if newFam == prevFam && newAscii == tx.fontAscii && newEA == tx.fontEastAsia {
				continue
			}
			if tx.origEmbedFam == "" && prevFam != "" {
				tx.origEmbedFam = prevFam
			}
			tx.embedRetargeted = true
			tx.fontFamily = newFam
			tx.fontAscii = newAscii
			tx.fontEastAsia = newEA
			changed = true
		}
		return changed
	}
	changed := updateTexts(ep.texts)
	if updateTexts(ep.ocrTexts) {
		changed = true
	}
	for ti := range ep.tables {
		et := &ep.tables[ti]
		if len(et.runEmbedKeys) == 0 {
			continue
		}
		tblChanged := false
		for rIdx := range et.table.Cells {
			for cIdx := range et.table.Cells[rIdx] {
				cellKeys := et.runEmbedKeys[[2]int{rIdx, cIdx}]
				if len(cellKeys) == 0 {
					continue
				}
				runs := et.table.Cells[rIdx][cIdx].Content.Runs
				for ri := range runs {
					if ri >= len(cellKeys) || !cellKeys[ri].has || cellKeys[ri].key != rawSum {
						continue
					}
					rf := &runs[ri].Format
					curFam := ooxResolveTableFontFamily(et.fontNames, rf.Font)
					if rf.Bold == bold && rf.Italic == italic && (rf.Font != assignedFam || curFam != assignedFam) {
						if cellKeys[ri].origFont == "" && rf.Font != "" {
							cellKeys[ri].origFont = rf.Font
						}
						rf.Font = assignedFam
						tblChanged = true
					}
				}
			}
		}
		if tblChanged {
			if et.fontNames == nil {
				et.fontNames = make(map[string]string)
			}
			et.fontNames[assignedFam] = assignedFam
		}
	}
	if changed {
		ep.linesReady = false
	}
}

// ooxValidatePDFEmbeddedFontWithVert 零序列化校验PDF嵌入字体的SFNT结构与Unicode覆盖率，避免每页空跑SerializeOTF与ParseSFNT
// 入参: program 原始SFNT字体字节, fontName PDF内部字体名, toUniMap 横排ToUnicode映射, usedRuneToGID 横排实测字符到GID映射, vertToUniMap 竖排ToUnicode映射, vertUsedRuneToGID 竖排实测字符到GID映射, rawName 原始PDF字体名, fam 原规范化字族名, bold 是否粗体, italic 是否斜体
// 返回: bool 是否满足安全嵌入覆盖率要求
func ooxValidatePDFEmbeddedFontWithVert(program []byte, fontName string, toUniMap, usedRuneToGID, vertToUniMap, vertUsedRuneToGID map[rune]uint16, rawName, fam string, bold, italic bool) bool {
	if len(program) < 12 {
		return false
	}
	single, ok := ooxExtractSingleFaceSFNT(program, []string{rawName, fontName, fam}, bold, italic)
	if !ok {
		return false
	}
	sfnt, rawTables, numGlyphs, _, hasValidCmap, okBasic := ooxParseSFNTBasic(single)
	if !okBasic {
		return false
	}
	usedTotal, usedHit, usedMismatch := 0, 0, 0
	for r, gid := range usedRuneToGID {
		if unicode.IsSpace(r) || r == 0 {
			continue
		}
		usedTotal++
		if hasValidCmap && sfnt != nil {
			cg := sfnt.GlyphIndex(r)
			if cg != 0 && cg < numGlyphs {
				usedHit++
				if gid > 0 && gid < numGlyphs && cg != gid {
					usedMismatch++
				}
			}
		}
	}
	vertMissingInNative := false
	if hasValidCmap && sfnt != nil {
		for r, vgid := range vertUsedRuneToGID {
			if unicode.IsSpace(r) || r == 0 {
				continue
			}
			cg := sfnt.GlyphIndex(r)
			if cg == 0 || cg >= numGlyphs {
				gid := vgid
				if gid == 0 {
					gid = vertToUniMap[r]
				}
				if gid > 0 && gid < numGlyphs {
					vertMissingInNative = true
					break
				}
			}
		}
	}
	if hasValidCmap && !vertMissingInNative && (usedTotal == 0 || (usedHit == usedTotal && usedMismatch == 0)) {
		return true
	}
	hasHorizMap := func(r rune) bool {
		if g := usedRuneToGID[r]; g > 0 && g < numGlyphs {
			return true
		}
		if g := toUniMap[r]; g > 0 && g < numGlyphs {
			return true
		}
		return false
	}
	hasVertMap := func(r rune) bool {
		if g := vertUsedRuneToGID[r]; g > 0 && g < numGlyphs {
			return true
		}
		if g := vertToUniMap[r]; g > 0 && g < numGlyphs {
			return true
		}
		return false
	}
	hasAnyEntry := false
	for r, g := range toUniMap {
		if r > 0 && g > 0 && g < numGlyphs {
			hasAnyEntry = true
			break
		}
	}
	if !hasAnyEntry {
		for r, g := range usedRuneToGID {
			if r > 0 && g > 0 && g < numGlyphs {
				hasAnyEntry = true
				break
			}
		}
	}
	pureVertOnly := usedTotal == 0 && !hasAnyEntry && (len(vertToUniMap) > 0 || len(vertUsedRuneToGID) > 0)
	if !hasAnyEntry && !pureVertOnly {
		if !hasValidCmap {
			return false
		}
		if cmapRaw := rawTables["cmap"]; len(cmapRaw) == 0 {
			return false
		}
	}
	if usedTotal > 0 {
		keepNativeBase := hasValidCmap && usedMismatch == 0
		if hasValidCmap && usedMismatch > 0 {
			pureCovered := 0
			for r := range usedRuneToGID {
				if unicode.IsSpace(r) || r == 0 {
					continue
				}
				if hasHorizMap(r) {
					pureCovered++
				}
			}
			if pureCovered*10 < usedTotal*9 && usedHit > usedMismatch {
				keepNativeBase = true
			}
		}
		covered := 0
		for r := range usedRuneToGID {
			if unicode.IsSpace(r) || r == 0 {
				continue
			}
			if hasHorizMap(r) || (keepNativeBase && sfnt != nil && sfnt.GlyphIndex(r) > 0 && sfnt.GlyphIndex(r) < numGlyphs) {
				covered++
			}
		}
		return covered*10 >= usedTotal*9
	}
	if pureVertOnly && !hasValidCmap {
		vertTotal, vertCovered := 0, 0
		for r := range vertUsedRuneToGID {
			if unicode.IsSpace(r) || r == 0 {
				continue
			}
			vertTotal++
			if hasVertMap(r) {
				vertCovered++
			}
		}
		return vertTotal == 0 || vertCovered*10 >= vertTotal*9
	}
	return true
}

// ooxSanitizePDFEmbeddedFontDataWithVert 隔离横排标准cmap校验与竖排变体GID并按需重建安全Unicode cmap及name表
// 入参: program 原始SFNT字体字节, fontName PDF内部字体名, toUniMap 横排ToUnicode映射, usedRuneToGID 横排实测字符到GID映射, vertToUniMap 竖排ToUnicode映射, vertUsedRuneToGID 竖排实测字符到GID映射, rawName 原始PDF字体名, fam 原规范化字族名, targetFam 目标导出字族名, bold 是否粗体, italic 是否斜体
// 返回: []byte 可安全嵌入的完整SFNT字节, bool 是否通过完整性校验
func ooxSanitizePDFEmbeddedFontDataWithVert(program []byte, fontName string, toUniMap, usedRuneToGID, vertToUniMap, vertUsedRuneToGID map[rune]uint16, rawName, fam, targetFam string, bold, italic bool) ([]byte, bool) {
	if len(program) < 12 {
		return nil, false
	}
	single, ok := ooxExtractSingleFaceSFNT(program, []string{rawName, fontName, fam}, bold, italic)
	if !ok {
		return nil, false
	}
	sfnt, rawTables, numGlyphs, _, hasValidCmap, okBasic := ooxParseSFNTBasic(single)
	if !okBasic {
		return nil, false
	}
	mergedToUni := make(map[rune]uint16, len(toUniMap)+len(usedRuneToGID))
	for r, gid := range toUniMap {
		if r > 0 && gid > 0 && gid < numGlyphs {
			mergedToUni[r] = gid
		}
	}
	for r, gid := range usedRuneToGID {
		if r > 0 && gid > 0 && gid < numGlyphs {
			mergedToUni[r] = gid
		}
	}
	mergedVertToUni := make(map[rune]uint16, len(vertToUniMap)+len(vertUsedRuneToGID))
	for r, gid := range vertToUniMap {
		if r > 0 && gid > 0 && gid < numGlyphs {
			mergedVertToUni[r] = gid
		}
	}
	for r, gid := range vertUsedRuneToGID {
		if r > 0 && gid > 0 && gid < numGlyphs {
			mergedVertToUni[r] = gid
		}
	}
	usedTotal, usedHit, usedMismatch := 0, 0, 0
	for r, gid := range usedRuneToGID {
		if unicode.IsSpace(r) || r == 0 {
			continue
		}
		usedTotal++
		if hasValidCmap && sfnt != nil {
			cg := sfnt.GlyphIndex(r)
			if cg != 0 && cg < numGlyphs {
				usedHit++
				if gid > 0 && gid < numGlyphs && cg != gid {
					usedMismatch++
				}
			}
		}
	}
	vertMissingInNative := false
	if hasValidCmap && sfnt != nil {
		for r := range vertUsedRuneToGID {
			if unicode.IsSpace(r) || r == 0 {
				continue
			}
			cg := sfnt.GlyphIndex(r)
			if cg == 0 || cg >= numGlyphs {
				if gid := mergedVertToUni[r]; gid > 0 && gid < numGlyphs {
					vertMissingInNative = true
					break
				}
			}
		}
	}
	needRename := targetFam != "" && targetFam != fam
	if hasValidCmap && !vertMissingInNative && (usedTotal == 0 || (usedHit == usedTotal && usedMismatch == 0)) {
		if !needRename {
			return single, true
		}
		if nameTbl := ooxBuildSFNTNameTable(targetFam, bold, italic); len(nameTbl) > 0 {
			tables := maps.Clone(rawTables)
			tables["name"] = nameTbl
			if rebuilt, err := basefont.SerializeOTF(tables); err == nil && len(rebuilt) >= 12 {
				if checkSF, pErr := basefont.ParseSFNT(rebuilt); pErr == nil && checkSF != nil && checkSF.HasUnicodeCmap() {
					return rebuilt, true
				}
			}
		}
		return single, true
	}
	loadNativeCmap := func(dst map[rune]uint16) {
		if cmapRaw := rawTables["cmap"]; len(cmapRaw) > 0 {
			for r, gid := range basefont.ParseCmapMappings(cmapRaw) {
				if r > 0 && gid > 0 && gid < numGlyphs {
					dst[r] = gid
				}
			}
		}
	}
	pureVertOnly := usedTotal == 0 && len(mergedToUni) == 0 && len(mergedVertToUni) > 0
	mapping := make(map[rune]uint16, len(mergedToUni)+len(mergedVertToUni))
	if pureVertOnly {
		if hasValidCmap {
			loadNativeCmap(mapping)
			for r, gid := range mergedVertToUni {
				if _, exists := mapping[r]; !exists {
					mapping[r] = gid
				}
			}
		} else {
			for r, gid := range mergedVertToUni {
				mapping[r] = gid
			}
		}
	} else {
		keepNativeBase := hasValidCmap && usedMismatch == 0
		if hasValidCmap && usedMismatch > 0 && usedTotal > 0 {
			pureCovered := 0
			for r := range usedRuneToGID {
				if unicode.IsSpace(r) || r == 0 {
					continue
				}
				if gid := mergedToUni[r]; gid > 0 && gid < numGlyphs {
					pureCovered++
				}
			}
			if pureCovered*10 < usedTotal*9 && usedHit > usedMismatch {
				keepNativeBase = true
			}
		}
		if keepNativeBase {
			loadNativeCmap(mapping)
		}
		for r, gid := range mergedToUni {
			if r > 0 && gid > 0 && gid < numGlyphs {
				mapping[r] = gid
			}
		}
		for r, gid := range mergedVertToUni {
			if _, exists := mapping[r]; !exists {
				if _, isHoriz := usedRuneToGID[r]; !isHoriz {
					mapping[r] = gid
				}
			}
		}
	}
	if len(mapping) == 0 {
		return nil, false
	}
	if usedTotal > 0 {
		covered := 0
		for r := range usedRuneToGID {
			if unicode.IsSpace(r) || r == 0 {
				continue
			}
			if gid := mapping[r]; gid > 0 && gid < numGlyphs {
				covered++
			}
		}
		if covered*10 < usedTotal*9 {
			return nil, false
		}
	} else if pureVertOnly && !hasValidCmap {
		vertTotal, vertCovered := 0, 0
		for r := range vertUsedRuneToGID {
			if unicode.IsSpace(r) || r == 0 {
				continue
			}
			vertTotal++
			if gid := mapping[r]; gid > 0 && gid < numGlyphs {
				vertCovered++
			}
		}
		if vertTotal > 0 && vertCovered*10 < vertTotal*9 {
			return nil, false
		}
	}
	cmapTable := basefont.BuildCmapTable(numGlyphs, mapping)
	if len(cmapTable) == 0 {
		return nil, false
	}
	tables := maps.Clone(rawTables)
	tables["cmap"] = cmapTable
	if needRename {
		if nameTbl := ooxBuildSFNTNameTable(targetFam, bold, italic); len(nameTbl) > 0 {
			tables["name"] = nameTbl
		}
	}
	rebuilt, err := basefont.SerializeOTF(tables)
	if err != nil || len(rebuilt) < 12 {
		return nil, false
	}
	if checkSF, pErr := basefont.ParseSFNT(rebuilt); pErr != nil || checkSF == nil || !checkSF.HasUnicodeCmap() {
		return nil, false
	}
	return rebuilt, true
}

// ooxPDFToUniKey 从pdfgo.Font提取稳定可比较的缓存键，仅当对象具备明确间接引用身份且无内联匿名流/字典时返回true
// 入参: f PDF字体指针, numGlyphs 字形总数
// 返回: ooxPDFToUniCacheKey 稳定缓存键, bool 是否适合缓存
func ooxPDFToUniKey(f *pdfgo.Font, numGlyphs uint16) (ooxPDFToUniCacheKey, bool) {
	if f == nil || numGlyphs == 0 {
		return ooxPDFToUniCacheKey{}, false
	}
	key := ooxPDFToUniCacheKey{
		progRef:   f.ProgramRef(),
		descRef:   f.DescriptorRef(),
		subtype:   f.Subtype,
		name:      f.Name,
		vertical:  f.Vertical,
		numGlyphs: numGlyphs,
	}
	if f.Dictionary != nil {
		if tu, ok := f.Dictionary["ToUnicode"]; ok && tu != nil {
			ref, okRef := tu.(pdfgo.Reference)
			if !okRef || ref.Number <= 0 {
				return ooxPDFToUniCacheKey{}, false
			}
			key.toUniRef = ref
		}
		if enc, ok := f.Dictionary["Encoding"]; ok && enc != nil {
			switch ev := enc.(type) {
			case pdfgo.Name:
				key.encName = ev
			case pdfgo.Reference:
				if ev.Number <= 0 {
					return ooxPDFToUniCacheKey{}, false
				}
				key.encRef = ev
			default:
				return ooxPDFToUniCacheKey{}, false
			}
		}
		if df, ok := f.Dictionary["DescendantFonts"]; ok && df != nil {
			switch dv := df.(type) {
			case pdfgo.Reference:
				if dv.Number <= 0 {
					return ooxPDFToUniCacheKey{}, false
				}
				key.descendantRef = dv
			case pdfgo.Array:
				if len(dv) == 1 {
					if ref, okRef := dv[0].(pdfgo.Reference); okRef && ref.Number > 0 {
						key.descendantRef = ref
					} else {
						return ooxPDFToUniCacheKey{}, false
					}
				} else if len(dv) > 1 {
					return ooxPDFToUniCacheKey{}, false
				}
			default:
				return ooxPDFToUniCacheKey{}, false
			}
		}
	}
	if key.progRef.Number <= 0 && key.descRef.Number <= 0 && key.toUniRef.Number <= 0 && key.descendantRef.Number <= 0 {
		return ooxPDFToUniCacheKey{}, false
	}
	return key, true
}

// ooxExtractPDFPageSceneCollectWithAnnotations 并发安全地消费pdfgo.PageScene并按开关决定是否提取页面注解与批注
// 入参: ctx 取消上下文, pr PDF阅读器, page PDF页面, scene 页面场景树, semTree 文档语义树, cache 跨页直连缓存, options 转换选项, renderAnnotations 是否提取页面注解与批注
// 返回: *ooxExtractedPage 页面提取结果, []ooxPDFPageEmbedFont 本页发现的嵌入字体候选, error 提取或取消错误
func ooxExtractPDFPageSceneCollectWithAnnotations(ctx context.Context, pr *pdfgo.Reader, page *pdfgo.Page, scene *pdfgo.PageScene, semTree *pdfgo.SemanticTree, cache *ooxPDFDirectCache, options ConvertOptions, renderAnnotations bool) (*ooxExtractedPage, []ooxPDFPageEmbedFont, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	pageMat, pageW, pageH := ooxPDFPageMatrixPt(page)
	if pageW <= 0 {
		pageW = ooxDefaultWidthPt
	}
	if pageH <= 0 {
		pageH = ooxDefaultHeightPt
	}
	pageRect := gfxgo.RectXYWH(0, 0, pageW, pageH)
	var linksPt []ooxLinkPt
	var pageComments []ooxExtractedComment
	if renderAnnotations {
		var linkErr error
		linksPt, pageComments, linkErr = ooxExtractPDFPageAnnotationsWithCache(ctx, pr, page, pageMat, cache)
		if linkErr != nil {
			return nil, nil, linkErr
		}
	}
	matchLink := func(b gfxgo.Rect) (string, *Dest) {
		for _, lk := range linksPt {
			if ooxBoxCenterInRect(b, lk.rect) {
				var d *Dest
				if lk.dest != nil {
					cp := *lk.dest
					d = &cp
				}
				return lk.uri, d
			}
		}
		return "", nil
	}
	nodeHint := len(scene.Nodes)
	texts := make([]ooxExtractedText, 0, min(max(nodeHint, 16), 2048))
	var invisTexts []ooxExtractedText
	paths := make([]ooxExtractedPath, 0, min(max(nodeHint/2, 8), 512))
	var images []ooxExtractedImage
	type pdfFontNameCacheEntry struct {
		fam    string
		asciiF string
		eaF    string
		bold   bool
		italic bool
	}
	var lastRawFont string
	var lastFontEntry pdfFontNameCacheEntry
	hasLastFont := false
	var fontNameCache map[string]pdfFontNameCacheEntry
	resolveFontName := func(raw string) pdfFontNameCacheEntry {
		if hasLastFont && raw == lastRawFont {
			return lastFontEntry
		}
		if entry, ok := fontNameCache[raw]; ok {
			lastRawFont = raw
			lastFontEntry = entry
			hasLastFont = true
			return entry
		}
		fam, famBold, famItalic := ooxNormalizeFontFamily(raw)
		asciiF, eaF := ooxSplitRunFonts(fam)
		entry := pdfFontNameCacheEntry{fam: fam, asciiF: asciiF, eaF: eaF, bold: famBold, italic: famItalic}
		if fontNameCache == nil {
			fontNameCache = make(map[string]pdfFontNameCacheEntry, 8)
		}
		fontNameCache[raw] = entry
		lastRawFont = raw
		lastFontEntry = entry
		hasLastFont = true
		return entry
	}
	var semTables []*ooxPDFSemTableCollector
	semTableByNode := make(map[*pdfgo.SemanticNode]*ooxPDFSemTableCollector)
	type pdfFontCollectRec struct {
		rawSum        [32]byte
		single        []byte
		font          *pdfgo.Font
		horizFonts    []*pdfgo.Font
		vertFonts     []*pdfgo.Font
		rawName       string
		fam           string
		aliasFams     []string
		style         string
		bold          bool
		italic        bool
		runeToGID     map[rune]uint16
		vertRuneToGID map[rune]uint16
	}
	type pdfFontFaceKey struct {
		font    *pdfgo.Font
		rawName string
		fam     string
		bold    bool
		italic  bool
	}
	type pdfFontFaceVal struct {
		single []byte
		sum    [32]byte
		ok     bool
	}
	var faceResolveCache map[pdfFontFaceKey]pdfFontFaceVal
	var fontCollectOrder []ooxPDFEmbedRawStyleKey
	fontCollectMap := make(map[ooxPDFEmbedRawStyleKey]*pdfFontCollectRec)
	order := 0
	recordEmbeddedFontGlyphs := func(f *pdfgo.Font, rawName, fam string, bold, italic bool, glyphs []pdfgo.Glyph) ([32]byte, bool) {
		var zero [32]byte
		if !options.OOXExport.EmbedFonts || cache == nil || f == nil || len(f.Program) < 12 {
			return zero, false
		}
		fk := pdfFontFaceKey{font: f, rawName: rawName, fam: fam, bold: bold, italic: italic}
		fv, cached := faceResolveCache[fk]
		if !cached {
			single, faceSum, okFace := cache.resolveSingleFaceSFNT(f.Program, []string{rawName, f.Name, fam}, bold, italic)
			fv = pdfFontFaceVal{single: single, sum: faceSum, ok: okFace}
			if faceResolveCache == nil {
				faceResolveCache = make(map[pdfFontFaceKey]pdfFontFaceVal, 8)
			}
			faceResolveCache[fk] = fv
		}
		if !fv.ok {
			return zero, false
		}
		style := ooxEmbedStyleName(bold, italic)
		key := ooxPDFEmbedRawStyleKey{rawSum: fv.sum, style: style}
		rec := fontCollectMap[key]
		if rec == nil {
			rec = &pdfFontCollectRec{
				rawSum:  fv.sum,
				single:  fv.single,
				font:    f,
				rawName: rawName,
				fam:     fam,
				style:   style,
				bold:    bold,
				italic:  italic,
			}
			if fam != "" {
				rec.aliasFams = []string{fam}
			}
			fontCollectMap[key] = rec
			fontCollectOrder = append(fontCollectOrder, key)
		} else if fam != "" && !slices.Contains(rec.aliasFams, fam) {
			rec.aliasFams = append(rec.aliasFams, fam)
		}
		var targetMap map[rune]uint16
		if f.Vertical {
			if !slices.Contains(rec.vertFonts, f) {
				rec.vertFonts = append(rec.vertFonts, f)
			}
			if rec.vertRuneToGID == nil {
				rec.vertRuneToGID = make(map[rune]uint16, 16)
			}
			targetMap = rec.vertRuneToGID
		} else {
			if !slices.Contains(rec.horizFonts, f) {
				rec.horizFonts = append(rec.horizFonts, f)
			}
			if rec.runeToGID == nil {
				rec.runeToGID = make(map[rune]uint16, 32)
			}
			targetMap = rec.runeToGID
		}
		for _, g := range glyphs {
			if g.Text == "" {
				continue
			}
			r, sz := utf8.DecodeRuneInString(g.Text)
			if r == utf8.RuneError || sz != len(g.Text) || r == 0 {
				continue
			}
			if g.HasID && g.ID > 0 {
				targetMap[r] = g.ID
			} else if _, exists := targetMap[r]; !exists {
				targetMap[r] = 0
			}
		}
		return fv.sum, true
	}
	type pdfClipMemoKey struct {
		ptr *pdfgo.SceneClip
		n   int
	}
	type pdfClipMemoVal struct {
		cur          gfxgo.Rect
		hasClip      bool
		empty        bool
		presetGeom   string
		adjVals      map[string]float64
		nonRectClips []ooxClipPathRule
	}
	clipMemo := make(map[pdfClipMemoKey]pdfClipMemoVal, 16)
	intersectClips := func(clips []pdfgo.SceneClip) (gfxgo.Rect, bool, bool, string, map[string]float64, []ooxClipPathRule) {
		if len(clips) == 0 {
			return gfxgo.Rect{}, false, false, "", nil, nil
		}
		mKey := pdfClipMemoKey{ptr: unsafe.SliceData(clips), n: len(clips)}
		if cached, hit := clipMemo[mKey]; hit {
			return cached.cur, cached.hasClip, cached.empty, cached.presetGeom, cached.adjVals, cached.nonRectClips
		}
		cur := pageRect
		hasClip := false
		presetGeom := ""
		var adjVals map[string]float64
		var nonRectClips []ooxClipPathRule
		for _, cl := range clips {
			gp, cb, ok := ooxPDFPathToGFX(cl.Path, pageMat)
			if !ok {
				clipMemo[mKey] = pdfClipMemoVal{hasClip: true, empty: true}
				return gfxgo.Rect{}, true, true, "", nil, nil
			}
			cur = cur.Intersect(cb)
			hasClip = true
			if cur.Empty() {
				clipMemo[mKey] = pdfClipMemoVal{hasClip: true, empty: true}
				return gfxgo.Rect{}, true, true, "", nil, nil
			}
			if cl.Geometry != pdfgo.PathGeometryRect {
				rule := gfxgo.FillNonZero
				if cl.Path.EvenOdd {
					rule = gfxgo.FillEvenOdd
				}
				nonRectClips = append(nonRectClips, ooxClipPathRule{path: gp, rule: rule})
				if len(nonRectClips) == 1 && !cl.Path.EvenOdd {
					prName, isCust, isLn, _, _, _, cornerR := ooxClassifyGFXPath(gp, cb)
					if !isLn && !isCust && (prName == "roundRect" || prName == "ellipse") {
						presetGeom = prName
						if prName == "roundRect" && cornerR > 0 {
							adjVals = map[string]float64{"adj": cornerR}
						}
					}
				} else {
					presetGeom = ""
					adjVals = nil
				}
			}
		}
		if presetGeom != "" && len(nonRectClips) == 1 {
			cb := nonRectClips[0].path.Bounds()
			if cur.Min.X > cb.Min.X+0.5 || cur.Min.Y > cb.Min.Y+0.5 || cur.Max.X < cb.Max.X-0.5 || cur.Max.Y < cb.Max.Y-0.5 {
				presetGeom = ""
				adjVals = nil
			}
		}
		clipMemo[mKey] = pdfClipMemoVal{cur: cur, hasClip: hasClip, empty: false, presetGeom: presetGeom, adjVals: adjVals, nonRectClips: nonRectClips}
		return cur, hasClip, false, presetGeom, adjVals, nonRectClips
	}
	var walkNodes func(nodes []*pdfgo.SceneNode, groupAlpha float64) error
	walkNodes = func(nodes []*pdfgo.SceneNode, groupAlpha float64) error {
		for _, node := range nodes {
			if err := ctx.Err(); err != nil {
				return err
			}
			if node == nil {
				continue
			}
			switch node.Kind {
			case pdfgo.SceneNodeGroup:
				if node.Group == nil {
					continue
				}
				nextAlpha := groupAlpha
				if finite(node.Group.Alpha) && node.Group.Alpha >= 0 && node.Group.Alpha <= 1.0 {
					nextAlpha *= node.Group.Alpha
				}
				if nextAlpha <= 0.004 {
					continue
				}
				if err := walkNodes(node.Group.Children, nextAlpha); err != nil {
					return err
				}
			case pdfgo.SceneNodeText:
				st := node.Text
				if st == nil {
					continue
				}
				clipRect, hasClip, emptyClip, _, _, _ := intersectClips(node.Clips)
				if emptyClip {
					continue
				}
				mark := st.Mark
				rawFontName := st.FontName
				if rawFontName == "" && st.Descriptor != nil {
					if st.Descriptor.FontFamily != "" {
						rawFontName = st.Descriptor.FontFamily
					} else {
						rawFontName = st.Descriptor.FontName
					}
				}
				fnEntry := resolveFontName(rawFontName)
				fam, famBold, famItalic := fnEntry.fam, fnEntry.bold, fnEntry.italic
				bold := famBold
				italic := famItalic
				if st.Descriptor != nil {
					if st.Descriptor.ForceBold || st.Descriptor.FontWeight >= 600 {
						bold = true
					}
					if st.Descriptor.Italic || math.Abs(st.Descriptor.ItalicAngle) >= 4.0 {
						italic = true
					}
				}
				if mark.Mode == 2 && mark.Style.Stroke.Alpha > 0 {
					bold = true
				}
				embFontKey, hasEmbFont := recordEmbeddedFontGlyphs(mark.Font, rawFontName, fam, bold, italic, mark.Glyphs)
				isMathFont := ooxIsMathFontName(rawFontName)
				if !isMathFont && mark.Font != nil && mark.Font.Name != "" {
					isMathFont = ooxIsMathFontName(mark.Font.Name)
				}
				asciiF, eaF := fnEntry.asciiF, fnEntry.eaF
				ptTextMat := pageMat.Mul(mark.Matrix)
				scaleY := math.Hypot(ptTextMat[2], ptTextMat[3])
				if !finite(scaleY) || scaleY <= 0 {
					scaleY = 1.0
				}
				fontSizePt := st.Size * math.Sqrt(math.Abs(pageMat[0]*pageMat[3]-pageMat[1]*pageMat[2]))
				if !finite(fontSizePt) || fontSizePt <= 0.5 {
					fontSizePt = max(mark.Size*scaleY, 8.0)
				}
				rotDeg := math.Atan2(ptTextMat[1], ptTextMat[0]) * 180.0 / math.Pi
				if math.Abs(rotDeg) < 0.05 {
					rotDeg = 0
				}
				hScale := mark.HorizontalScale
				if !finite(hScale) || hScale <= 0 {
					hScale = 1.0
				}
				readDir := 0
				if mark.Font != nil && mark.Font.Vertical {
					readDir = 90
				}
				clr := gfxgo.Black
				if !mark.Style.Fill.None && mark.Style.Fill.Alpha*groupAlpha > 0.004 {
					clr = gfxgo.Color{
						R: float32(min(max(mark.Style.Fill.RGB[0], 0), 1)),
						G: float32(min(max(mark.Style.Fill.RGB[1], 0), 1)),
						B: float32(min(max(mark.Style.Fill.RGB[2], 0), 1)),
						A: float32(min(max(mark.Style.Fill.Alpha*groupAlpha, 0), 1)),
					}
				} else if mark.Mode == 1 && !mark.Style.Stroke.None {
					clr = gfxgo.Color{
						R: float32(min(max(mark.Style.Stroke.RGB[0], 0), 1)),
						G: float32(min(max(mark.Style.Stroke.RGB[1], 0), 1)),
						B: float32(min(max(mark.Style.Stroke.RGB[2], 0), 1)),
						A: float32(min(max(mark.Style.Stroke.Alpha*groupAlpha, 0), 1)),
					}
				}
				var semParents map[*pdfgo.SemanticNode]*pdfgo.SemanticNode
				if cache != nil {
					semParents = cache.semParents
				}
				semMeta := ooxLookupSemTextMeta(semTree, semParents, page.Reference, node)
				emitText := func(segText string, segBounds gfxgo.Rect, baseY float64) {
					segText = strings.ReplaceAll(segText, "\x00", "")
					segText = strings.ReplaceAll(segText, "\uFFFC", "")
					if strings.TrimSpace(segText) == "" || segBounds.Empty() {
						return
					}
					if hasClip {
						inter := segBounds.Intersect(clipRect)
						if inter.Empty() || inter.Width()*inter.Height() < segBounds.Width()*segBounds.Height()*0.05 {
							return
						}
						segBounds = inter
					}
					if segBounds.Max.X < -4.0 || segBounds.Min.X > pageW+4.0 || segBounds.Max.Y < -4.0 || segBounds.Min.Y > pageH+4.0 {
						return
					}
					order++
					linkURI, linkDest := matchLink(segBounds)
					rec := ooxExtractedText{
						text:          segText,
						bounds:        segBounds,
						unrotBounds:   segBounds,
						baselineY:     baseY,
						fontFamily:    fam,
						fontAscii:     asciiF,
						fontEastAsia:  eaF,
						fontSize:      fontSizePt,
						bold:          bold,
						italic:        italic,
						rotation:      rotDeg,
						readDirection: readDir,
						hScale:        hScale,
						color:         clr,
						linkURI:       linkURI,
						linkDest:      linkDest,
						semHeading:    semMeta.heading,
						semList:       semMeta.isList,
						semListLevel:  semMeta.listLevel,
						artifactRole:  semMeta.artifactRole,
						isMathFont:    isMathFont,
						embedFontKey:  embFontKey,
						hasEmbedFont:  hasEmbFont,
						order:         order,
					}
					if st.Hidden || st.RawMode == 3 {
						invisTexts = append(invisTexts, rec)
						return
					}
					texts = append(texts, rec)
					if semMeta.tableNode != nil && semMeta.rowNode != nil && semMeta.cellNode != nil {
						tc := semTableByNode[semMeta.tableNode]
						if tc == nil {
							tc = &ooxPDFSemTableCollector{
								tableNode: semMeta.tableNode,
								rowCells:  make(map[*pdfgo.SemanticNode][]*ooxPDFSemCellBucket),
								cellMap:   make(map[*pdfgo.SemanticNode]*ooxPDFSemCellBucket),
								minOrder:  order,
							}
							semTableByNode[semMeta.tableNode] = tc
							semTables = append(semTables, tc)
						}
						bucket := tc.cellMap[semMeta.cellNode]
						if bucket == nil {
							if _, rowExists := tc.rowCells[semMeta.rowNode]; !rowExists {
								tc.rowOrder = append(tc.rowOrder, semMeta.rowNode)
							}
							bucket = &ooxPDFSemCellBucket{
								cellNode: semMeta.cellNode,
								isHeader: semMeta.isHeaderCell,
								colSpan:  semMeta.colSpan,
								rowSpan:  semMeta.rowSpan,
							}
							tc.cellMap[semMeta.cellNode] = bucket
							tc.rowCells[semMeta.rowNode] = append(tc.rowCells[semMeta.rowNode], bucket)
						}
						bucket.texts = append(bucket.texts, rec)
					}
				}
				if st.ActualText != "" && st.HasBounds {
					p0 := pageMat.Apply(pdfgo.Point{X: st.Bounds.XMin, Y: st.Bounds.YMin})
					p1 := pageMat.Apply(pdfgo.Point{X: st.Bounds.XMax, Y: st.Bounds.YMax})
					bPt := gfxgo.Rect{Min: gfxgo.Pt(min(p0.X, p1.X), min(p0.Y, p1.Y)), Max: gfxgo.Pt(max(p0.X, p1.X), max(p0.Y, p1.Y))}
					emitText(st.ActualText, bPt, bPt.Min.Y+bPt.Height()*0.80)
					continue
				}
				if len(mark.Glyphs) == 0 {
					if st.Text != "" && st.HasBounds {
						p0 := pageMat.Apply(pdfgo.Point{X: st.Bounds.XMin, Y: st.Bounds.YMin})
						p1 := pageMat.Apply(pdfgo.Point{X: st.Bounds.XMax, Y: st.Bounds.YMax})
						bPt := gfxgo.Rect{Min: gfxgo.Pt(min(p0.X, p1.X), min(p0.Y, p1.Y)), Max: gfxgo.Pt(max(p0.X, p1.X), max(p0.Y, p1.Y))}
						emitText(st.Text, bPt, bPt.Min.Y+bPt.Height()*0.80)
					}
					continue
				}
				var segBuf strings.Builder
				var segRect gfxgo.Rect
				hasSeg := false
				segBaseY := 0.0
				var prevBox gfxgo.Rect
				var prevRune rune
				splitThresh := max(fontSizePt*1.5, 10.0)
				spaceThresh := max(fontSizePt*0.22, 1.4)
				flushSeg := func() {
					if hasSeg && segBuf.Len() > 0 {
						emitText(segBuf.String(), segRect, segBaseY)
					}
					segBuf.Reset()
					hasSeg = false
					prevRune = 0
				}
				for gi, g := range mark.Glyphs {
					txt := g.Text
					if txt == "" {
						continue
					}
					gb, okB := mark.GlyphBounds(gi)
					if !okB {
						if gi < len(mark.Positions) {
							pos := mark.Positions[gi]
							wAdv := g.Width / 1000.0 * mark.Size
							if !finite(wAdv) || wAdv <= 0 {
								wAdv = mark.Size * 0.5
							}
							p0 := mark.Matrix.Apply(pdfgo.Point{X: pos.X, Y: pos.Y - mark.Size*0.2})
							p1 := mark.Matrix.Apply(pdfgo.Point{X: pos.X + wAdv, Y: pos.Y + mark.Size*0.85})
							p2 := mark.Matrix.Apply(pdfgo.Point{X: pos.X, Y: pos.Y + mark.Size*0.85})
							p3 := mark.Matrix.Apply(pdfgo.Point{X: pos.X + wAdv, Y: pos.Y - mark.Size*0.2})
							gb = pdfgo.Rectangle{
								XMin: min(min(p0.X, p1.X), min(p2.X, p3.X)),
								YMin: min(min(p0.Y, p1.Y), min(p2.Y, p3.Y)),
								XMax: max(max(p0.X, p1.X), max(p2.X, p3.X)),
								YMax: max(max(p0.Y, p1.Y), max(p2.Y, p3.Y)),
							}
						} else {
							continue
						}
					}
					c0 := pageMat.Apply(pdfgo.Point{X: gb.XMin, Y: gb.YMin})
					c1 := pageMat.Apply(pdfgo.Point{X: gb.XMax, Y: gb.YMax})
					c2 := pageMat.Apply(pdfgo.Point{X: gb.XMin, Y: gb.YMax})
					c3 := pageMat.Apply(pdfgo.Point{X: gb.XMax, Y: gb.YMin})
					gBox := gfxgo.Rect{
						Min: gfxgo.Pt(min(min(c0.X, c1.X), min(c2.X, c3.X)), min(min(c0.Y, c1.Y), min(c2.Y, c3.Y))),
						Max: gfxgo.Pt(max(max(c0.X, c1.X), max(c2.X, c3.X)), max(max(c0.Y, c1.Y), max(c2.Y, c3.Y))),
					}
					baseY := gBox.Min.Y + gBox.Height()*0.80
					if gi < len(mark.Positions) {
						bp := pageMat.Apply(mark.Matrix.Apply(mark.Positions[gi]))
						if finite(bp.Y) {
							baseY = bp.Y
						}
					}
					firstR, _ := utf8.DecodeRuneInString(txt)
					if hasSeg {
						if readDir == 0 && math.Abs(rotDeg) <= 2.0 {
							gap := gBox.Min.X - prevBox.Max.X
							dy := math.Abs(gBox.Center().Y - prevBox.Center().Y)
							if dy > max(fontSizePt*0.55, 4.0) || gap > splitThresh || gBox.Min.X < prevBox.Min.X-fontSizePt*0.5 {
								flushSeg()
							} else if gap >= spaceThresh && !strings.HasSuffix(segBuf.String(), " ") && !strings.HasPrefix(txt, " ") {
								if !ooxShouldSuppressAutoSpace(prevRune, firstR, gap/max(fontSizePt, 1.0), segBuf.String(), txt) {
									segBuf.WriteByte(' ')
								}
							}
						} else if readDir != 0 {
							dx := math.Abs(gBox.Center().X - prevBox.Center().X)
							if dx > max(fontSizePt*0.55, 4.0) {
								flushSeg()
							}
						}
					}
					if !hasSeg {
						segRect = gBox
						segBaseY = baseY
						hasSeg = true
					} else {
						segRect = segRect.Union(gBox)
					}
					segBuf.WriteString(txt)
					prevBox = gBox
					lastR, _ := utf8.DecodeLastRuneInString(txt)
					prevRune = lastR
				}
				flushSeg()
			case pdfgo.SceneNodePath:
				sp := node.Path
				if sp == nil || (!sp.Fill && !sp.Stroke) {
					continue
				}
				clipRect, hasClip, emptyClip, _, _, _ := intersectClips(node.Clips)
				if emptyClip {
					continue
				}
				gp, boundsPt, ok := ooxPDFPathToGFX(sp.Path, pageMat)
				if !ok {
					continue
				}
				if hasClip {
					if boundsPt.Max.X < clipRect.Min.X-0.5 || boundsPt.Min.X > clipRect.Max.X+0.5 || boundsPt.Max.Y < clipRect.Min.Y-0.5 || boundsPt.Min.Y > clipRect.Max.Y+0.5 {
						continue
					}
				}
				preset, custom, isLine, p0, p1, rotDeg, cornerRatio := ooxClassifyGFXPath(gp, boundsPt)
				if hasClip && !custom && !isLine && preset == "rect" && math.Abs(rotDeg) < 0.05 {
					inter := boundsPt.Intersect(clipRect)
					if inter.Empty() {
						continue
					}
					boundsPt = inter
				}
				var fillPaint *ooxgo.ScenePaint
				if sp.Fill {
					fillPaint = ooxPDFPaintToScene(sp.Style.Fill, pageMat, groupAlpha)
				}
				var stroke *ooxgo.SceneStroke
				if sp.Stroke {
					if scPaint := ooxPDFPaintToScene(sp.Style.Stroke, pageMat, groupAlpha); scPaint != nil {
						scale := math.Sqrt(math.Abs(pageMat[0]*pageMat[3] - pageMat[1]*pageMat[2]))
						if sp.StrokeMatrix != (pdfgo.Matrix{}) {
							sm := pageMat.Mul(sp.StrokeMatrix)
							scale = math.Sqrt(math.Abs(sm[0]*sm[3] - sm[1]*sm[2]))
						}
						if !finite(scale) || scale <= 0 {
							scale = 1.0
						}
						var dashes []float64
						for _, d := range sp.Style.Dash {
							dashes = append(dashes, d*scale)
						}
						capMode := gfxgo.CapButt
						switch sp.Style.Cap {
						case 1:
							capMode = gfxgo.CapRound
						case 2:
							capMode = gfxgo.CapSquare
						}
						joinMode := gfxgo.JoinMiter
						switch sp.Style.Join {
						case 1:
							joinMode = gfxgo.JoinRound
						case 2:
							joinMode = gfxgo.JoinBevel
						}
						stroke = &ooxgo.SceneStroke{
							Paint:      *scPaint,
							Width:      max(sp.Style.LineWidth*scale, 0.25),
							Cap:        capMode,
							Join:       joinMode,
							MiterLimit: sp.Style.MiterLimit,
							Dash:       dashes,
							DashOffset: sp.Style.DashPhase * scale,
						}
					}
				}
				if fillPaint == nil && stroke == nil {
					continue
				}
				fillRule := gfxgo.FillNonZero
				if sp.Path.EvenOdd {
					fillRule = gfxgo.FillEvenOdd
				}
				order++
				paths = append(paths, ooxExtractedPath{
					bounds:      boundsPt,
					preset:      preset,
					path:        gp,
					custom:      custom,
					isLine:      isLine,
					p0:          p0,
					p1:          p1,
					rotation:    rotDeg,
					cornerRatio: cornerRatio,
					fill:        fillPaint,
					fillRule:    fillRule,
					stroke:      stroke,
					order:       order,
				})
			case pdfgo.SceneNodeShading:
				sh := node.Shading
				if sh == nil {
					continue
				}
				clipRect, hasClip, emptyClip, _, _, _ := intersectClips(node.Clips)
				if emptyClip {
					continue
				}
				gp, boundsPt, ok := ooxPDFPathToGFX(sh.Path, pageMat)
				if !ok {
					p0 := pageMat.Apply(pdfgo.Point{X: sh.Bounds.XMin, Y: sh.Bounds.YMin})
					p1 := pageMat.Apply(pdfgo.Point{X: sh.Bounds.XMax, Y: sh.Bounds.YMax})
					boundsPt = gfxgo.Rect{Min: gfxgo.Pt(min(p0.X, p1.X), min(p0.Y, p1.Y)), Max: gfxgo.Pt(max(p0.X, p1.X), max(p0.Y, p1.Y))}
					var pb gfxgo.PathBuilder
					pb.AddRect(boundsPt)
					gp = pb.Build()
				}
				if hasClip {
					boundsPt = boundsPt.Intersect(clipRect)
				}
				if boundsPt.Empty() || boundsPt.Width() < 1.0 || boundsPt.Height() < 1.0 {
					continue
				}
				if fillPaint := ooxPDFPaintToScene(sh.Paint, pageMat, groupAlpha); fillPaint != nil {
					preset, custom, isLine, p0, p1, rotDeg, cornerRatio := ooxClassifyGFXPath(gp, boundsPt)
					order++
					paths = append(paths, ooxExtractedPath{
						bounds:      boundsPt,
						preset:      preset,
						path:        gp,
						custom:      custom,
						isLine:      isLine,
						p0:          p0,
						p1:          p1,
						rotation:    rotDeg,
						cornerRatio: cornerRatio,
						fill:        fillPaint,
						order:       order,
					})
				}
			case pdfgo.SceneNodeImage:
				si := node.Image
				if si == nil || si.Image == nil {
					continue
				}
				effAlpha := groupAlpha
				if finite(si.Style.Fill.Alpha) && si.Style.Fill.Alpha >= 0 && si.Style.Fill.Alpha <= 1.0 {
					effAlpha *= si.Style.Fill.Alpha
				}
				if effAlpha <= 0.004 {
					continue
				}
				imgMat := pageMat.Mul(si.Matrix)
				boundsPt, rotDeg, flipH, flipV := ooxDecomposePDFImageMatrix(imgMat)
				if boundsPt.Width() < 0.5 || boundsPt.Height() < 0.5 {
					continue
				}
				unitToPage := imgMat.Mul(pdfgo.Matrix{1, 0, 0, -1, 0, 1})
				unitToPageGFX := gfxgo.Affine(unitToPage[0], unitToPage[1], unitToPage[2], unitToPage[3], unitToPage[4], unitToPage[5])
				worldBounds := gfxgo.RectXYWH(0, 0, 1, 1).Transform(unitToPageGFX)
				clipRect, hasClip, emptyClip, presetGeom, adjVals, nonRectClips := intersectClips(node.Clips)
				if emptyClip {
					continue
				}
				origBounds := boundsPt
				var crop gfxgo.Rect
				visRect := worldBounds.Intersect(pageRect)
				if hasClip {
					visRect = visRect.Intersect(clipRect)
				}
				if visRect.Empty() || visRect.Width() < 0.5 || visRect.Height() < 0.5 {
					continue
				}
				rectClipped := visRect.Min.X > worldBounds.Min.X+0.25 || visRect.Min.Y > worldBounds.Min.Y+0.25 || visRect.Max.X < worldBounds.Max.X-0.25 || visRect.Max.Y < worldBounds.Max.Y-0.25
				hasTransform := math.Abs(rotDeg) >= 0.05 || flipH || flipV
				nativePresetClip := len(nonRectClips) == 1 && presetGeom != "" && !hasTransform
				if nativePresetClip {
					cb := nonRectClips[0].path.Bounds()
					if visRect.Min.X > cb.Min.X+0.5 || visRect.Min.Y > cb.Min.Y+0.5 || visRect.Max.X < cb.Max.X-0.5 || visRect.Max.Y < cb.Max.Y-0.5 {
						nativePresetClip = false
						presetGeom = ""
						adjVals = nil
					}
				}
				needClipRaster := (len(nonRectClips) > 0 && !nativePresetClip) || (hasTransform && rectClipped)
				if !hasTransform && !needClipRaster && rectClipped {
					crop = gfxgo.Rect{
						Min: gfxgo.Pt((visRect.Min.X-boundsPt.Min.X)/boundsPt.Width(), (visRect.Min.Y-boundsPt.Min.Y)/boundsPt.Height()),
						Max: gfxgo.Pt((visRect.Max.X-boundsPt.Min.X)/boundsPt.Width(), (visRect.Max.Y-boundsPt.Min.Y)/boundsPt.Height()),
					}
					boundsPt = visRect
				}
				comp := options.Compression
				maxDPI := 0
				if comp.Mode == CompressionLossy {
					maxDPI = comp.ImageDPI()
				}
				tw, th := ooxTargetPixelsForBounds(origBounds, maxDPI)
				alphaByte := uint8(min(max(math.Round(effAlpha*255.0), 0), 255))
				var fillTint color.NRGBA64
				if si.Image.ImageMask {
					clamp16 := func(v float64) uint16 {
						if !finite(v) {
							return 0
						}
						return uint16(min(max(math.Round(v*65535.0), 0), 65535))
					}
					fillTint = color.NRGBA64{
						R: clamp16(si.Style.Fill.RGB[0]),
						G: clamp16(si.Style.Fill.RGB[1]),
						B: clamp16(si.Style.Fill.RGB[2]),
						A: clamp16(effAlpha),
					}
				}
				var ref pdfgo.Reference
				if si.Image.Stream != nil {
					ref = si.Image.Stream.Reference
				}
				resKey := si.Image.ResourceKey()
				useCache := cache != nil && (ref.Number > 0 || resKey != "") && !needClipRaster
				cacheKey := ooxPDFImageCacheKey{
					ref:         ref,
					resourceKey: resKey,
					imageMask:   si.Image.ImageMask,
					fillTint:    fillTint,
					targetW:     tw,
					targetH:     th,
					alpha:       alphaByte,
					compMode:    comp.Mode,
					compLevel:   comp.Level,
					compQuality: comp.ImageQuality(),
					compDPI:     maxDPI,
				}
				var data []byte
				var imgFmt string
				var okImg bool
				if err := func() error {
					var cacheCall *ooxPDFImageCacheCall
					cacheOwner := false
					if useCache {
						cache.imagesMu.Lock()
						if cached, hit := cache.images[cacheKey]; hit {
							data, imgFmt, okImg = cached.data, cached.format, cached.ok
						} else if existing, wait := cache.inflight[cacheKey]; wait {
							cacheCall = existing
						} else {
							if cache.inflight == nil {
								cache.inflight = make(map[ooxPDFImageCacheKey]*ooxPDFImageCacheCall)
							}
							cacheCall = &ooxPDFImageCacheCall{done: make(chan struct{})}
							cache.inflight[cacheKey] = cacheCall
							cacheOwner = true
						}
						cache.imagesMu.Unlock()
						if cacheCall != nil && !cacheOwner {
							select {
							case <-cacheCall.done:
								if cacheCall.err != nil {
									return cacheCall.err
								}
								data, imgFmt, okImg = cacheCall.entry.data, cacheCall.entry.format, cacheCall.entry.ok
								return nil
							case <-ctx.Done():
								return ctx.Err()
							}
						}
					}
					cacheDone := false
					if cacheOwner {
						defer func() {
							if !cacheDone {
								if rv := recover(); rv != nil {
									cacheCall.err = fmt.Errorf("extract PDF image panic: %v", rv)
									cache.imagesMu.Lock()
									delete(cache.inflight, cacheKey)
									cache.imagesMu.Unlock()
									close(cacheCall.done)
									panic(rv)
								}
								cache.imagesMu.Lock()
								delete(cache.inflight, cacheKey)
								cache.imagesMu.Unlock()
								close(cacheCall.done)
							}
						}()
					}
					failCache := func(err error) error {
						if cacheOwner {
							cacheCall.err = err
						}
						return err
					}
					if !okImg && (!useCache || cacheOwner) {
						hasMask := si.Image.SoftMask != nil || si.Image.Mask != nil || si.Image.ImageMask || alphaByte < 255
						rawInfo, rawErr := si.Image.RawEncodingInfo(ctx)
						if rawErr != nil {
							if err := ctx.Err(); err != nil {
								return failCache(err)
							}
							rawInfo = pdfgo.ImageRawEncodingInfo{}
						}
						var rawBytes []byte
						rawFmt := ""
						needsResize := tw > 0 && th > 0 && (si.Image.Width > tw || si.Image.Height > th)
						if !hasMask && !needClipRaster && rawInfo.IsJPEG && rawInfo.ColorSpaceName != "DeviceCMYK" && (comp.Mode != CompressionLossy || !needsResize) {
							jpgRaw, jErr := si.Image.JPEGFileWithOptions(ctx, pdfgo.JPEGFileOptions{})
							if jErr != nil {
								if err := ctx.Err(); err != nil {
									return failCache(err)
								}
							} else if len(jpgRaw) > 0 {
								rawBytes = jpgRaw
								rawFmt = "jpeg"
							}
						}
						var decoded image.Image
						if len(rawBytes) == 0 || comp.Mode == CompressionLossy {
							var dErr error
							if needsResize && !hasMask {
								decoded, dErr = si.Image.DecodeImageSizeContext(ctx, image.Pt(tw, th))
								if dErr != nil {
									if err := ctx.Err(); err != nil {
										return failCache(err)
									}
								}
							}
							if decoded == nil || dErr != nil {
								decoded, dErr = si.Image.DecodeImageContext(ctx)
								if dErr != nil {
									if err := ctx.Err(); err != nil {
										return failCache(err)
									}
								}
							}
							if (dErr != nil || decoded == nil) && len(rawBytes) == 0 {
								if dErr != nil && (errors.Is(dErr, context.Canceled) || errors.Is(dErr, context.DeadlineExceeded)) {
									return failCache(dErr)
								}
								imgErr := dErr
								if imgErr == nil {
									imgErr = fmt.Errorf("decode PDF image failed")
								}
								if options.Strict {
									return failCache(fmt.Errorf("decode PDF image: %w", imgErr))
								}
								if cache != nil && cache.addWarning != nil {
									cache.addWarning(Diagnostic{Element: "Image", Message: imgErr.Error()})
								}
								return nil
							}
							if decoded != nil {
								if si.Image.ImageMask {
									decoded = &codecpdf.StencilImage{Source: decoded, Fill: fillTint}
								} else if alphaByte < 255 {
									decoded = ooxApplyAlphaToImage(decoded, effAlpha)
								}
							}
						}
						if needClipRaster {
							if decoded == nil {
								if options.Strict {
									return failCache(fmt.Errorf("clip PDF image: decoded image unavailable"))
								}
								if cache != nil && cache.addWarning != nil {
									cache.addWarning(Diagnostic{Element: "Image", Message: "clip PDF image: decoded image unavailable"})
								}
								return nil
							}
							if clippedBytes, clippedFmt, clippedRect, okC := ooxApplyClipMasksToTransformedImage(ctx, decoded, unitToPageGFX, nonRectClips, visRect, comp); okC {
								data, imgFmt, okImg = clippedBytes, clippedFmt, true
								boundsPt = clippedRect
								rotDeg = 0
								flipH = false
								flipV = false
								crop = gfxgo.Rect{}
								presetGeom = ""
								adjVals = nil
							} else {
								if err := ctx.Err(); err != nil {
									return failCache(err)
								}
								if options.Strict {
									return failCache(fmt.Errorf("clip PDF image failed"))
								}
								if cache != nil && cache.addWarning != nil {
									cache.addWarning(Diagnostic{Element: "Image", Message: "clip PDF image failed"})
								}
								return nil
							}
						}
						if !okImg {
							preferJPEG := rawInfo.IsJPEG || rawInfo.IsJPX
							data, imgFmt, okImg = ooxEncodeExportImage(ctx, decoded, rawBytes, rawFmt, origBounds, comp, preferJPEG)
							if !okImg {
								if err := ctx.Err(); err != nil {
									return failCache(err)
								}
								if options.Strict {
									return failCache(fmt.Errorf("encode PDF image failed"))
								}
								if cache != nil && cache.addWarning != nil {
									cache.addWarning(Diagnostic{Element: "Image", Message: "encode PDF image failed"})
								}
							}
						}
						if cacheOwner {
							cache.imagesMu.Lock()
							if okImg && len(data) > 0 {
								entry := ooxExportImageEntry{data: data, format: imgFmt, ok: true}
								cacheCall.entry = entry
								cache.putImageLocked(cacheKey, entry)
							}
							delete(cache.inflight, cacheKey)
							cache.imagesMu.Unlock()
							cacheDone = true
							close(cacheCall.done)
						}
					}
					return nil
				}(); err != nil {
					return err
				}
				if !okImg || len(data) == 0 {
					continue
				}
				order++
				imgLinkURI, imgLinkDest := matchLink(boundsPt)
				images = append(images, ooxExtractedImage{
					bounds:       boundsPt,
					rotation:     rotDeg,
					flipH:        flipH,
					flipV:        flipV,
					crop:         crop,
					presetGeom:   presetGeom,
					adjustValues: adjVals,
					data:         data,
					format:       imgFmt,
					linkURI:      imgLinkURI,
					linkDest:     imgLinkDest,
					order:        order,
				})
			}
		}
		return nil
	}
	if err := walkNodes(scene.Nodes, 1.0); err != nil {
		return nil, nil, err
	}
	hasScanBgImage := false
	for _, im := range images {
		if im.bounds.Width()*im.bounds.Height() >= pageW*pageH*0.55 {
			hasScanBgImage = true
			break
		}
	}
	var ocrTexts []ooxExtractedText
	if len(invisTexts) > 0 {
		if hasScanBgImage {
			ocrTexts = ooxDeduplicateShadowTextsInPlace(invisTexts)
		} else if len(texts) == 0 {
			texts = append(texts, invisTexts...)
		}
	}
	texts = ooxDeduplicateShadowTextsInPlace(texts)
	builtSemTables, semConsumed := ooxBuildSemTables(semTables)
	if len(semConsumed) > 0 {
		kept := texts[:0]
		for _, tx := range texts {
			if !semConsumed[tx.order] {
				kept = append(kept, tx)
			}
		}
		texts = kept
	}
	var pageFonts []ooxPDFPageEmbedFont
	var droppedKeys map[ooxPDFEmbedRawStyleKey]bool
	markDropped := func(k ooxPDFEmbedRawStyleKey) {
		if droppedKeys == nil {
			droppedKeys = make(map[ooxPDFEmbedRawStyleKey]bool, 4)
		}
		droppedKeys[k] = true
	}
	if len(fontCollectOrder) > 0 {
		pageFonts = make([]ooxPDFPageEmbedFont, 0, len(fontCollectOrder))
		for _, collectKey := range fontCollectOrder {
			rec := fontCollectMap[collectKey]
			single := rec.single
			if len(single) < 12 {
				markDropped(collectKey)
				continue
			}
			sfnt, _, numGlyphs, _, hasValidCmap, okBasic := ooxParseSFNTBasic(single)
			if !okBasic {
				markDropped(collectKey)
				continue
			}
			needToUni := !hasValidCmap || sfnt == nil
			if !needToUni {
				for r, gid := range rec.runeToGID {
					if unicode.IsSpace(r) || r == 0 {
						continue
					}
					cg := sfnt.GlyphIndex(r)
					if cg == 0 || cg >= numGlyphs || (gid > 0 && gid < numGlyphs && cg != gid) {
						needToUni = true
						break
					}
				}
			}
			needVertToUni := !hasValidCmap || sfnt == nil
			if !needVertToUni && len(rec.vertRuneToGID) > 0 {
				for r := range rec.vertRuneToGID {
					if unicode.IsSpace(r) || r == 0 {
						continue
					}
					cg := sfnt.GlyphIndex(r)
					if cg == 0 || cg >= numGlyphs {
						needVertToUni = true
						break
					}
				}
			}
			var toUniMap map[rune]uint16
			var deferredFonts []*pdfgo.Font
			multiHoriz := len(rec.horizFonts) > 1
			for _, rf := range rec.horizFonts {
				if rf == nil {
					continue
				}
				if !needToUni && !multiHoriz && len(rf.Unicode) > 2048 {
					deferredFonts = append(deferredFonts, rf)
					continue
				}
				subToUni := cache.extractToUniCached(ctx, rf, numGlyphs)
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
				if len(subToUni) == 0 {
					continue
				}
				if toUniMap == nil {
					toUniMap = make(map[rune]uint16, len(subToUni))
				}
				for r, gid := range subToUni {
					if r > 0 && gid > 0 {
						if _, exists := toUniMap[r]; !exists {
							toUniMap[r] = gid
						}
					}
				}
			}
			if hasValidCmap && sfnt != nil && len(deferredFonts) > 0 {
				for r, gid := range rec.runeToGID {
					if unicode.IsSpace(r) || r == 0 || gid > 0 {
						continue
					}
					if cg := sfnt.GlyphIndex(r); cg > 0 && cg < numGlyphs {
						rec.runeToGID[r] = cg
						if toUniMap == nil {
							toUniMap = make(map[rune]uint16, len(rec.runeToGID))
						}
						if _, exists := toUniMap[r]; !exists {
							toUniMap[r] = cg
						}
					}
				}
			}
			var vertToUniMap map[rune]uint16
			var deferredVertFonts []*pdfgo.Font
			multiVert := len(rec.vertFonts) > 1
			for _, rf := range rec.vertFonts {
				if rf == nil {
					continue
				}
				if !needVertToUni && !multiVert && len(rf.Unicode) > 2048 {
					deferredVertFonts = append(deferredVertFonts, rf)
					continue
				}
				subToUni := cache.extractToUniCached(ctx, rf, numGlyphs)
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
				if len(subToUni) == 0 {
					continue
				}
				if vertToUniMap == nil {
					vertToUniMap = make(map[rune]uint16, len(subToUni))
				}
				for r, gid := range subToUni {
					if r > 0 && gid > 0 {
						if _, exists := vertToUniMap[r]; !exists {
							vertToUniMap[r] = gid
						}
					}
				}
			}
			if !hasValidCmap && len(toUniMap) == 0 && len(rec.runeToGID) == 0 && len(vertToUniMap) == 0 && len(rec.vertRuneToGID) == 0 {
				markDropped(collectKey)
				continue
			}
			if !ooxValidatePDFEmbeddedFontWithVert(single, rec.font.Name, toUniMap, rec.runeToGID, vertToUniMap, rec.vertRuneToGID, rec.rawName, rec.fam, rec.bold, rec.italic) {
				markDropped(collectKey)
				continue
			}
			pageFonts = append(pageFonts, ooxPDFPageEmbedFont{
				rawSum:            rec.rawSum,
				program:           single,
				fontName:          rec.font.Name,
				rawName:           rec.rawName,
				fam:               rec.fam,
				aliasFams:         rec.aliasFams,
				style:             rec.style,
				bold:              rec.bold,
				italic:            rec.italic,
				toUniMap:          toUniMap,
				usedRuneToGID:     rec.runeToGID,
				vertToUniMap:      vertToUniMap,
				vertUsedRuneToGID: rec.vertRuneToGID,
				deferredFonts:     deferredFonts,
				deferredVertFonts: deferredVertFonts,
			})
		}
	}
	var pageLinks []PageLink
	if len(linksPt) > 0 {
		pageLinks = make([]PageLink, 0, len(linksPt))
		for _, lk := range linksPt {
			if lk.rect.Empty() {
				continue
			}
			var destCopy *Dest
			if lk.dest != nil {
				cp := *lk.dest
				destCopy = &cp
			}
			pageLinks = append(pageLinks, PageLink{
				Box: Box{
					X: lk.rect.Min.X * ooxMMPerPt,
					Y: lk.rect.Min.Y * ooxMMPerPt,
					W: lk.rect.Width() * ooxMMPerPt,
					H: lk.rect.Height() * ooxMMPerPt,
				},
				URI:  lk.uri,
				Dest: destCopy,
			})
		}
	}
	ep := &ooxExtractedPage{
		width:       pageW,
		height:      pageH,
		tables:      builtSemTables,
		texts:       texts,
		ocrTexts:    ocrTexts,
		paths:       paths,
		images:      images,
		comments:    pageComments,
		links:       pageLinks,
		compression: options.Compression,
		fallbackDPI: options.FallbackRasterDPI,
		ooxExport:   options.OOXExport,
	}
	if len(droppedKeys) > 0 {
		ooxRevokePageEmbedFonts(ep, droppedKeys)
	}
	ep.darkPageBg = ooxDetectDarkPageBackground(ep)
	ooxDetectGridTables(ep)
	return ep, pageFonts, nil
}

// ooxPDFDocProperties 从PDF文档信息字典构造ooxgo标准文档属性
// 入参: pr PDF阅读器
// 返回: ooxgo.DocumentProperties 文档属性
func ooxPDFDocProperties(pr *pdfgo.Reader) ooxgo.DocumentProperties {
	props := ooxgo.DocumentProperties{Application: ofdCreator}
	if pr == nil {
		return props
	}
	if info, err := pr.Info(); err == nil {
		props.Title = strings.TrimSpace(sanitizeXMLString(info.Title))
		props.Subject = strings.TrimSpace(sanitizeXMLString(info.Subject))
		props.Keywords = strings.TrimSpace(sanitizeXMLString(info.Keywords))
		props.Creator = strings.TrimSpace(sanitizeXMLString(info.Author))
		if creator := strings.TrimSpace(sanitizeXMLString(info.Creator)); creator != "" {
			props.Application = creator
		}
	}
	return props
}

// ooxPDFDestTopPt 从PDF跳转目标参数结合UserUnit、页面旋转与CropBox计算目标页内距顶纵坐标（单位pt）
// 入参: pr PDF阅读器, page 目标PDF页面, dest 解析后的PDF目标
// 返回: float64 距页面顶部纵坐标pt, bool 是否解析出有效纵坐标
func ooxPDFDestTopPt(pr *pdfgo.Reader, page *pdfgo.Page, dest pdfgo.Destination) (float64, bool) {
	if pr == nil || page == nil || len(dest.Parameters) == 0 {
		return 0, false
	}
	resolveNum := func(obj pdfgo.Object) (float64, bool) {
		if obj == nil {
			return 0, false
		}
		val, err := pr.Resolve(obj)
		if err != nil {
			return 0, false
		}
		var v float64
		switch n := val.(type) {
		case pdfgo.Real:
			v = float64(n)
		case pdfgo.Integer:
			v = float64(n)
		default:
			return 0, false
		}
		if !finite(v) {
			return 0, false
		}
		return v, true
	}
	pageMat, _, pageH := ooxPDFPageMatrixPt(page)
	if !finite(pageH) || pageH <= 0 {
		return 0, false
	}
	rot := ((page.Rotation % 360) + 360) % 360
	clampY := func(y float64) (float64, bool) {
		if !finite(y) {
			return 0, false
		}
		return min(max(y, 0.0), pageH), true
	}
	switch dest.Mode {
	case pdfgo.Name("XYZ"):
		var leftPDF, topPDF float64
		var hasLeft, hasTop bool
		if len(dest.Parameters) >= 1 {
			leftPDF, hasLeft = resolveNum(dest.Parameters[0])
		}
		if len(dest.Parameters) >= 2 {
			topPDF, hasTop = resolveNum(dest.Parameters[1])
		}
		if rot == 90 || rot == 270 {
			if !hasLeft {
				return 0, false
			}
			pt := pageMat.Apply(pdfgo.Point{X: leftPDF, Y: topPDF})
			return clampY(pt.Y)
		}
		if !hasTop {
			return 0, false
		}
		pt := pageMat.Apply(pdfgo.Point{X: leftPDF, Y: topPDF})
		return clampY(pt.Y)
	case pdfgo.Name("FitH"), pdfgo.Name("FitBH"):
		topPDF, ok := resolveNum(dest.Parameters[0])
		if !ok || rot == 90 || rot == 270 {
			return 0, false
		}
		pt := pageMat.Apply(pdfgo.Point{X: 0, Y: topPDF})
		return clampY(pt.Y)
	case pdfgo.Name("FitV"), pdfgo.Name("FitBV"):
		leftPDF, ok := resolveNum(dest.Parameters[0])
		if !ok || (rot != 90 && rot != 270) {
			return 0, false
		}
		pt := pageMat.Apply(pdfgo.Point{X: leftPDF, Y: 0})
		return clampY(pt.Y)
	case pdfgo.Name("FitR"):
		if len(dest.Parameters) < 4 {
			return 0, false
		}
		x0, ok0 := resolveNum(dest.Parameters[0])
		y0, ok1 := resolveNum(dest.Parameters[1])
		x1, ok2 := resolveNum(dest.Parameters[2])
		y1, ok3 := resolveNum(dest.Parameters[3])
		if !ok0 || !ok1 || !ok2 || !ok3 {
			return 0, false
		}
		p0 := pageMat.Apply(pdfgo.Point{X: x0, Y: y0})
		p1 := pageMat.Apply(pdfgo.Point{X: x1, Y: y1})
		p2 := pageMat.Apply(pdfgo.Point{X: x0, Y: y1})
		p3 := pageMat.Apply(pdfgo.Point{X: x1, Y: y0})
		return clampY(min(min(p0.Y, p1.Y), min(p2.Y, p3.Y)))
	default:
		return 0, false
	}
}

// ooxPDFOutlineData 遍历PDF书签大纲构建规范化标题文本到层级（1至6）的映射及目标页书签列表
// 入参: ctx 取消上下文, pr PDF阅读器, allPages 源页面切片, indices 选中页索引切片
// 返回: map[string]int 大纲标题层级映射, []ooxDocxBookmarkTarget 书签目标切片, error 取消错误
func ooxPDFOutlineData(ctx context.Context, pr *pdfgo.Reader, allPages []*pdfgo.Page, indices []int) (map[string]int, []ooxDocxBookmarkTarget, error) {
	levels := make(map[string]int)
	if pr == nil {
		return levels, nil, nil
	}
	localByRef := make(map[pdfgo.Reference]int, len(indices))
	for pos, pIdx := range indices {
		if pIdx >= 0 && pIdx < len(allPages) && allPages[pIdx] != nil && allPages[pIdx].Reference.Number > 0 {
			localByRef[allPages[pIdx].Reference] = pos
		}
	}
	var bookmarks []ooxDocxBookmarkTarget
	err := pr.WalkOutlines(ctx, func(level int, item pdfgo.OutlineItem) error {
		title := strings.TrimSpace(item.Title)
		key := ooxNormalizeHeadingKey(title)
		if key != "" {
			lvl := min(max(level+1, 1), 6)
			if _, exists := levels[key]; !exists {
				levels[key] = lvl
			}
		}
		targetPage := -1
		topPt := 0.0
		destObj := item.Destination
		if destObj == nil && item.Action != nil {
			if resolved, rErr := pr.Resolve(item.Action); rErr == nil {
				if dict, ok := resolved.(pdfgo.Dictionary); ok {
					if sVal, _ := pr.Resolve(dict["S"]); sVal == pdfgo.Name("GoTo") {
						destObj = dict["D"]
					}
				}
			}
		}
		if destObj != nil {
			if dest, dErr := pr.ReadDestination(ctx, destObj); dErr == nil {
				if pos, okPos := localByRef[dest.Page]; okPos {
					targetPage = pos
					if top, okTop := ooxPDFDestTopPt(pr, allPages[indices[pos]], dest); okTop {
						topPt = top
					}
				}
			}
		}
		if title != "" && targetPage >= 0 {
			bookmarks = append(bookmarks, ooxDocxBookmarkTarget{
				name:       title,
				pageIdx:    targetPage,
				topPt:      topPt,
				headingKey: key,
			})
		}
		return nil
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, nil, ctxErr
		}
	}
	return levels, bookmarks, nil
}

// ooxDirectWriteOptions 根据压缩选项与输出密码组装直连导出的ooxgo写出选项，克隆密码并在清理时清零
// 入参: props 文档属性, comp 压缩选项, outPassword 可选输出密码
// 返回: []ooxgo.WriteOption 写出选项切片, func() 密码清理函数
func ooxDirectWriteOptions(props ooxgo.DocumentProperties, comp CompressionOptions, outPassword []byte) ([]ooxgo.WriteOption, func()) {
	opts := []ooxgo.WriteOption{ooxgo.WithProperties(props)}
	if comp.Mode != CompressionUnchanged {
		opts = append(opts, ooxgo.WithCompressionLevel(flate.BestCompression))
	}
	var cleanup func()
	if len(outPassword) > 0 {
		pwd := slices.Clone(outPassword)
		opts = append(opts, ooxgo.WithEncryption(ooxgo.EncryptionOptions{Password: pwd}))
		cleanup = func() { clear(pwd) }
	}
	return opts, cleanup
}

// ooxBackendsAreDefault 判断给定后端组合是否完全等同于内置默认后端（任意自定义或显式置nil禁用均返回false）
// 入参: b 渲染后端组合
// 返回: bool 是否完全未改动默认后端
func ooxBackendsAreDefault(b RenderBackends) bool {
	def := defaultRenderBackends()
	return sameBackend(b.FontResources, def.FontResources) &&
		sameBackend(b.Fonts, def.Fonts) &&
		sameBackend(b.Geometry, def.Geometry) &&
		sameBackend(b.Compiler, def.Compiler) &&
		sameBackend(b.Raster, def.Raster) &&
		sameBackend(b.SVG, def.SVG) &&
		sameBackend(b.PDF, def.PDF) &&
		sameBackend(b.XPS, def.XPS)
}

// convertPDFDirectFallbackToOFDOOX 在PDF转Office存在自定义字体源、后端配置、兼容开关或OnPageText回调时经完整OFD导入与渲染链路透传全部配置
// 入参: ctx 取消上下文, input PDF输入源, writer 输出流, format 目标Office格式, options 转换选项, parsedReaderOpts 已解析的阅读选项, effectiveCompat 合并后的兼容选项, password 解密口令, outPassword 输出加密口令, report 转换报告模板, progress 进度回调
// 返回: ConvertReport 转换报告, error 转换错误
func convertPDFDirectFallbackToOFDOOX(ctx context.Context, input *Input, writer io.Writer, format string, options ConvertOptions, parsedReaderOpts readerOptions, effectiveCompat CompatibilityOptions, password, outPassword []byte, report ConvertReport, progress func(string, int, int) error) (ConvertReport, error) {
	if writer == nil {
		return report, fmt.Errorf("missing output writer")
	}
	rt := options.Runtime
	if rt == nil {
		rt = parsedReaderOpts.runtime
	}
	ownsRuntime := false
	if rt == nil {
		var rtErr error
		rt, rtErr = NewRuntime(RuntimeOptions{})
		if rtErr != nil {
			return report, rtErr
		}
		ownsRuntime = true
	}
	if ownsRuntime {
		defer rt.Clear()
	}
	renderOpts := slices.Clone(options.RendererOptions)
	if effectiveCompat != (CompatibilityOptions{}) {
		renderOpts = append(renderOpts, WithRenderCompatibility(effectiveCompat))
	}
	if options.Backends != nil {
		renderOpts = append(renderOpts, WithRenderBackends(*options.Backends))
	}
	importOpts := ImportOptions{
		Runtime:           rt,
		InputFormat:       FormatPDF,
		Password:          password,
		PasswordUTF8:      options.PasswordUTF8,
		Credentials:       options.Credentials,
		RendererOptions:   renderOpts,
		OnProgress:        progress,
		Strict:            options.Strict,
		FallbackRasterDPI: options.FallbackRasterDPI,
		Compression:       options.Compression,
		ResolveFile:       options.ResolveFile,
		ResolveReference:  options.ResolveReference,
	}
	editor, importReport, pushedPages, err := importPDFForConvert(ctx, input, importOpts, options.Pages, options.PageRange)
	report.Warnings = importReport.Warnings
	if err != nil {
		return report, err
	}
	defer editor.Close()
	ofdReader, err := editor.Reader(ctx)
	if err != nil {
		return report, err
	}
	defer ofdReader.Close()
	pageCount, err := ofdReader.DocumentPageCountContext(ctx, ofdReader.documentIndex)
	if err != nil {
		return report, err
	}
	var indices []int
	if pushedPages {
		indices = make([]int, pageCount)
		for i := range pageCount {
			indices[i] = i
		}
	} else {
		indices, err = resolveConvertPageIndices(pageCount, options.Pages, options.PageRange)
		if err != nil {
			return report, err
		}
	}
	report.Pages = len(indices)
	renderer := NewRenderer(ofdReader, renderOpts...)
	defer renderer.Close()
	if err := renderer.compatibility.Validate(); err != nil {
		return report, err
	}
	renderer.SetCompression(options.Compression)
	if options.OOXExport != (OOXExportOptions{}) {
		renderer.SetOOXExport(options.OOXExport)
	}
	if len(outPassword) > 0 {
		renderer.SetOutputPassword(outPassword)
		defer renderer.SetOutputPassword(nil)
	}
	renderer.OnExportProgress = func(completed, total int) error {
		return progress("export", completed, total)
	}
	countingWriter := convertWriter{ctx: ctx, writer: writer, count: &report.Bytes}
	bufferedOut, flushOut, releaseOut := acquireConvertOutput(writer, countingWriter)
	defer releaseOut()
	switch format {
	case FormatDOCX:
		err = renderer.RenderToMultiPageDOCXContext(ctx, bufferedOut, indices...)
	case FormatXLSX:
		err = renderer.RenderToMultiPageXLSXContext(ctx, bufferedOut, indices...)
	case FormatPPTX:
		err = renderer.RenderToMultiPagePPTXContext(ctx, bufferedOut, indices...)
	default:
		err = fmt.Errorf("unsupported direct Office format %s", format)
	}
	if err == nil && flushOut != nil {
		err = flushOut()
	}
	return report, err
}

// convertPDFDirectToOOX 绕过OFD中转直接消费pdfgo.ExtractPageScene与ReadSemanticTree将PDF导出为DOCX、XLSX或PPTX
// 入参: ctx 取消上下文, input PDF输入源, size 输入字节数, writer 输出流, format 目标Office格式, options 转换选项, password 解密口令, outPassword 输出加密口令, report 转换报告模板, progress 进度回调
// 返回: ConvertReport 转换报告, error 转换错误
func convertPDFDirectToOOX(ctx context.Context, input *Input, size int64, writer io.Writer, format string, options ConvertOptions, password, outPassword []byte, report ConvertReport, progress func(string, int, int) error) (ConvertReport, error) {
	var parsedReaderOpts readerOptions
	for _, opt := range options.ReaderOptions {
		if opt != nil {
			opt(&parsedReaderOpts)
		}
	}
	defer func() {
		for i := range parsedReaderOpts.credentials {
			clear(parsedReaderOpts.credentials[i].Password)
		}
	}()
	if len(password) == 0 {
		for _, cred := range parsedReaderOpts.credentials {
			if len(cred.Password) > 0 {
				password = cred.Password
				break
			}
		}
	}
	if err := options.Compatibility.Validate(); err != nil {
		return report, err
	}
	if err := parsedReaderOpts.compatibility.Validate(); err != nil {
		return report, err
	}
	probe := Renderer{renderAnnotations: true, backends: defaultRenderBackends()}
	defer probe.Close()
	if len(options.RendererOptions) > 0 {
		for _, opt := range options.RendererOptions {
			if opt != nil {
				opt(&probe)
			}
		}
		if options.OOXExport == (OOXExportOptions{}) && probe.ooxExport != (OOXExportOptions{}) {
			options.OOXExport = cloneOOXExportOptions(probe.ooxExport)
		}
		if options.Compression == (CompressionOptions{}) && probe.compression != (CompressionOptions{}) {
			options.Compression = probe.compression
		}
		if options.FallbackRasterDPI <= 0 && probe.dpi > 0 {
			options.FallbackRasterDPI = probe.dpi
		}
	}
	if options.Backends != nil {
		WithRenderBackends(*options.Backends)(&probe)
	}
	if len(outPassword) == 0 {
		if renPwd := extractRendererOutputPassword(options.RendererOptions); len(renPwd) > 0 {
			outPassword = renPwd
			defer clear(renPwd)
		}
	}
	if err := probe.compatibility.Validate(); err != nil {
		return report, err
	}
	if err := options.Compression.Validate(); err != nil {
		return report, err
	}
	effectiveCompat := probe.compatibility
	if effectiveCompat == (CompatibilityOptions{}) {
		effectiveCompat = options.Compatibility
	}
	if effectiveCompat == (CompatibilityOptions{}) {
		effectiveCompat = parsedReaderOpts.compatibility
	}
	if len(probe.fontDirs) > 0 || len(probe.fontFS) > 0 || probe.OnPageText != nil || effectiveCompat != (CompatibilityOptions{}) || !ooxBackendsAreDefault(probe.backends) || probe.rasterDisabled {
		return convertPDFDirectFallbackToOFDOOX(ctx, input, writer, format, options, parsedReaderOpts, effectiveCompat, password, outPassword, report, progress)
	}
	renderAnnotations := probe.renderAnnotations
	var warnMu sync.Mutex
	var warnList []Diagnostic
	warnSeen := make(map[Diagnostic]bool)
	flushWarnings := func() {
		warnMu.Lock()
		if len(warnList) > 0 {
			report.Warnings = slices.Clone(warnList)
		}
		warnMu.Unlock()
	}
	effectiveRuntime := options.Runtime
	if effectiveRuntime == nil {
		effectiveRuntime = parsedReaderOpts.runtime
	}
	pdfOpts := pdfgo.ReaderOptions{Password: password, PasswordUTF8: options.PasswordUTF8, Workers: conversionWorkers(ctx), CachePolicy: pdfgo.CacheStreaming, MaxStreamBytes: effectiveRuntime.pdfMaxStreamBytes()}
	if !options.Strict {
		pdfOpts.Warning = func(w pdfgo.Diagnostic) {
			if w.Message == "" {
				return
			}
			entry := Diagnostic{Page: w.Page, Offset: w.Offset, Message: w.Message}
			warnMu.Lock()
			if !warnSeen[entry] {
				warnSeen[entry] = true
				warnList = append(warnList, entry)
			}
			warnMu.Unlock()
		}
	}
	pr, openErr := pdfgo.NewReaderWithOptions(input, size, pdfOpts)
	if openErr != nil {
		flushWarnings()
		return report, wrapPDFOpenError(openErr, len(password) > 0)
	}
	defer pr.Close()
	var allPages []*pdfgo.Page
	if err := pr.WalkPages(ctx, func(_ int, pg *pdfgo.Page) error {
		allPages = append(allPages, pg)
		return nil
	}); err != nil {
		flushWarnings()
		return report, err
	}
	selected := options.Pages
	if strings.TrimSpace(options.PageRange) != "" {
		var rErr error
		selected, rErr = ParsePageRange(options.PageRange, len(allPages))
		if rErr != nil {
			flushWarnings()
			return report, rErr
		}
	}
	indices, idxErr := exportPageIndices(len(allPages), selected)
	if idxErr != nil {
		flushWarnings()
		return report, idxErr
	}
	report.Pages = len(indices)
	semTree, semErr := pr.ReadSemanticTree(ctx)
	if semErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			flushWarnings()
			return report, ctxErr
		}
		semTree = nil
	}
	pageRefToLocal := make(map[pdfgo.Reference]int, len(indices))
	selectedPages := make([]*pdfgo.Page, len(indices))
	hasAnyAnnots := false
	for pos, pIdx := range indices {
		pg := allPages[pIdx]
		selectedPages[pos] = pg
		if pg != nil {
			if pg.Reference.Number > 0 {
				pageRefToLocal[pg.Reference] = pos
			}
			if pg.Dictionary != nil && pg.Dictionary["Annots"] != nil {
				hasAnyAnnots = true
			}
		}
	}
	cache := &ooxPDFDirectCache{
		images:         make(map[ooxPDFImageCacheKey]ooxExportImageEntry),
		imageMaxBytes:  ooxPDFImageCacheMaxBytes,
		inflight:       make(map[ooxPDFImageCacheKey]*ooxPDFImageCacheCall),
		semParents:     ooxBuildSemParentIndex(semTree),
		targetFormat:   format,
		pageRefToLocal: pageRefToLocal,
		selectedPages:  selectedPages,
		addWarning: func(entry Diagnostic) {
			if entry.Message == "" {
				return
			}
			warnMu.Lock()
			if !warnSeen[entry] {
				warnSeen[entry] = true
				warnList = append(warnList, entry)
			}
			warnMu.Unlock()
		},
		embedRawAgg:    make(map[[32]byte]*ooxPDFEmbedRawAgg),
		embedSlotByRaw: make(map[ooxPDFEmbedRawStyleKey]*ooxPDFEmbedSlotRec),
		embedSlotOwner: make(map[ooxPDFEmbedSlotKey][32]byte),
	}
	props := ooxPDFDocProperties(pr)
	writeOpts, cleanupWriteOpts := ooxDirectWriteOptions(props, options.Compression, outPassword)
	if cleanupWriteOpts != nil {
		defer cleanupWriteOpts()
	}
	countingWriter := convertWriter{ctx: ctx, writer: writer, count: &report.Bytes}
	var bufferedOut io.Writer = countingWriter
	var flushOut func() error
	if writer != nil {
		switch writer.(type) {
		case *bufio.Writer, *bytes.Buffer:
		default:
			bw := acquireConvertBufioWriter(countingWriter)
			defer releaseConvertBufioWriter(bw)
			bufferedOut = bw
			flushOut = bw.Flush
		}
	}
	includeHidden := true
	sceneOpts := pdfgo.PageSceneOptions{IncludeHiddenText: &includeHidden}
	if !options.Strict {
		sceneOpts.Warning = pdfOpts.Warning
	}
	fileResolver := adaptPDFFileResolver(options.ResolveFile)
	refResolver := adaptPDFReferenceResolver(options.ResolveReference)
	makeRefResolver := func(cache *codecpdf.ReferenceCache) pdfgo.ReferenceResolver {
		return func(refCtx context.Context, source *pdfgo.Reader, reference pdfgo.ReferenceXObject) (*pdfgo.Page, error) {
			return cache.Resolve(refCtx, source, reference, fileResolver, refResolver, pdfOpts.Warning)
		}
	}
	var outlineLevels map[string]int
	var bookmarks []ooxDocxBookmarkTarget
	var pageOutlineTitles map[int]string
	if format == FormatDOCX || format == FormatXLSX {
		var oErr error
		outlineLevels, bookmarks, oErr = ooxPDFOutlineData(ctx, pr, allPages, indices)
		if oErr != nil {
			flushWarnings()
			return report, oErr
		}
		if format == FormatXLSX && len(bookmarks) > 0 {
			pageOutlineTitles = make(map[int]string, len(bookmarks))
			for _, bm := range bookmarks {
				if bm.pageIdx >= 0 && strings.TrimSpace(bm.name) != "" {
					if _, exists := pageOutlineTitles[bm.pageIdx]; !exists {
						pageOutlineTitles[bm.pageIdx] = strings.TrimSpace(bm.name)
					}
				}
			}
		}
	}
	streamPPTX := format == FormatPPTX && len(indices) >= ooxStreamPageThreshold
	streamXLSX := format == FormatXLSX && len(indices) >= ooxStreamPageThreshold
	streamDOCX := format == FormatDOCX && (options.OOXExport.LayoutMode == OOXLayoutExact || len(indices) >= ooxStreamPageThreshold)
	if format == FormatDOCX {
		usedBM := make(map[string]bool, len(bookmarks)+len(indices))
		pageBookmarks := make(map[int]string, len(indices))
		for _, bm := range bookmarks {
			sanitized := ooxSanitizeBookmarkName(bm.name, usedBM)
			if bm.pageIdx >= 0 {
				if _, exists := pageBookmarks[bm.pageIdx]; !exists {
					pageBookmarks[bm.pageIdx] = sanitized
				}
			}
		}
		for pos := range indices {
			if _, exists := pageBookmarks[pos]; !exists {
				name := ooxSanitizeBookmarkName("pdf_page_"+strconv.Itoa(pos+1), usedBM)
				pageBookmarks[pos] = name
				if streamDOCX && hasAnyAnnots {
					bookmarks = append(bookmarks, ooxDocxBookmarkTarget{name: name, pageIdx: pos})
				}
			}
		}
		cache.pageBookmarks = pageBookmarks
		if !streamDOCX {
			cache.internalTargetTop = make(map[int]float64)
		}
	} else if format == FormatXLSX {
		if streamXLSX {
			if hasAnyAnnots {
				pageSheets := make(map[int]string, len(indices))
				usedSheets := make(map[string]bool, len(indices))
				for pos := range indices {
					rawTitle := ""
					if pageOutlineTitles != nil {
						rawTitle = pageOutlineTitles[pos]
					}
					pageSheets[pos] = ooxSanitizeXLSXSheetName(rawTitle, pos+1, usedSheets)
				}
				cache.pageSheetNames = pageSheets
			}
		} else {
			cache.xlsxLinkUsePlaceholder = true
		}
	}
	cache.streamEmbedMode = options.OOXExport.EmbedFonts && (streamDOCX || streamPPTX)
	var pptxStream *ooxPPTXStreamSession
	var xlsxStream *ooxXLSXStreamSession
	var docxStream *ooxgo.WordStreamWriter
	var docxSink *ooxDocxStreamSink
	var docxEmitter *ooxDocxEmitter
	var streamSampleBuf []*ooxExtractedPage
	streamSampleLimit := min(len(indices), 8)
	if streamDOCX && options.OOXExport.LayoutMode == OOXLayoutExact {
		streamSampleLimit = 1
	}
	xlsxFlushedSamples := false
	var extracted []*ooxExtractedPage
	if !streamPPTX && !streamXLSX && !streamDOCX {
		extracted = make([]*ooxExtractedPage, 0, len(indices))
	}
	if streamPPTX {
		sizes := make([][2]float64, len(indices))
		for pos, pIdx := range indices {
			_, pw, ph := ooxPDFPageMatrixPt(allPages[pIdx])
			sizes[pos] = [2]float64{pw, ph}
		}
		slideW, slideH := ooxSelectMajoritySlideSize(sizes)
		var sErr error
		pptxStream, sErr = newOOXPPTXStreamSession(bufferedOut, slideW, slideH, writeOpts)
		if sErr != nil {
			flushWarnings()
			return report, sErr
		}
	} else if streamXLSX {
		var sErr error
		xlsxStream, sErr = newOOXXLSXStreamSession(bufferedOut, writeOpts)
		if sErr != nil {
			flushWarnings()
			return report, sErr
		}
		xlsxStream.SetPageOutlineTitles(pageOutlineTitles)
		if len(cache.pageSheetNames) > 0 {
			xlsxStream.SetFixedSheetNames(cache.pageSheetNames)
		}
	} else if streamDOCX {
		var sErr error
		docxStream, sErr = ooxgo.NewWordStreamWriter(bufferedOut, writeOpts...)
		if sErr != nil {
			flushWarnings()
			return report, sErr
		}
		docxSink = newOOXDocxStreamSink(docxStream)
	}
	abortStreams := func() {
		if pptxStream != nil {
			pptxStream.Abort()
		}
		if xlsxStream != nil {
			xlsxStream.Abort()
		}
		if docxStream != nil {
			docxStream.Abort()
		}
	}
	flushXLSXSamples := func() error {
		if xlsxFlushedSamples {
			return nil
		}
		xlsxFlushedSamples = true
		xlsxStream.InitHeaderFooter(streamSampleBuf)
		for i, sep := range streamSampleBuf {
			if err := xlsxStream.PushPage(ctx, i+1, sep, nil); err != nil {
				return err
			}
			streamSampleBuf[i] = nil
		}
		streamSampleBuf = nil
		return nil
	}
	flushDOCXSamples := func() error {
		if docxEmitter != nil {
			return nil
		}
		bodySize := ooxInferBodyFontSize(streamSampleBuf)
		docxEmitter = newOOXDocxEmitter(docxSink, nil, streamSampleBuf, len(indices), bodySize, outlineLevels, bookmarks, options.OOXExport)
		for i, sep := range streamSampleBuf {
			if err := docxEmitter.PushPage(ctx, i, sep, true); err != nil {
				return err
			}
			streamSampleBuf[i] = nil
		}
		streamSampleBuf = nil
		return nil
	}
	consumePage := func(pos int, ep *ooxExtractedPage, pageFonts []ooxPDFPageEmbedFont) error {
		cache.mergePageFontsContext(ctx, ep, pageFonts)
		switch {
		case streamPPTX:
			return pptxStream.PushPage(ctx, pos, ep)
		case streamXLSX:
			if !xlsxFlushedSamples {
				streamSampleBuf = append(streamSampleBuf, ep)
				if len(streamSampleBuf) < streamSampleLimit {
					return nil
				}
				return flushXLSXSamples()
			}
			return xlsxStream.PushPage(ctx, pos+1, ep, nil)
		case streamDOCX:
			ep.ooxExport = options.OOXExport
			if docxEmitter == nil {
				streamSampleBuf = append(streamSampleBuf, ep)
				if len(streamSampleBuf) < streamSampleLimit {
					return nil
				}
				return flushDOCXSamples()
			}
			return docxEmitter.PushPage(ctx, pos, ep, true)
		default:
			extracted = append(extracted, ep)
			return nil
		}
	}
	workers := 1
	if len(indices) > 1 && runtime.GOOS != "js" && runtime.GOARCH != "wasm" {
		workers = min(len(indices), conversionWorkers(ctx))
	}
	if workers <= 1 {
		refCache := &codecpdf.ReferenceCache{MaxStreamBytes: pdfOpts.MaxStreamBytes}
		defer refCache.Close()
		serialSceneOpts := sceneOpts
		serialSceneOpts.Reference = makeRefResolver(refCache)
		for pos, pIdx := range indices {
			if err := ctx.Err(); err != nil {
				abortStreams()
				flushWarnings()
				return report, err
			}
			pg := allPages[pIdx]
			sc, scErr := pr.ExtractPageScene(ctx, pg, serialSceneOpts)
			if scErr != nil {
				abortStreams()
				flushWarnings()
				return report, fmt.Errorf("extract PDF page %d scene: %w", pIdx+1, scErr)
			}
			ep, pageFonts, eErr := ooxExtractPDFPageSceneCollectWithAnnotations(ctx, pr, pg, sc, semTree, cache, options, renderAnnotations)
			if eErr != nil {
				abortStreams()
				flushWarnings()
				return report, fmt.Errorf("convert PDF page %d scene: %w", pIdx+1, eErr)
			}
			if cErr := consumePage(pos, ep, pageFonts); cErr != nil {
				abortStreams()
				flushWarnings()
				return report, cErr
			}
			if err := progress("export", pos+1, len(indices)); err != nil {
				abortStreams()
				flushWarnings()
				return report, err
			}
		}
	} else {
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		inputCache := newPDFInputPageCache(input)
		workerReaders := make([]*pdfgo.Reader, 0, workers)
		for range workers {
			wIn := &pdfWorkerInput{input: input, cache: inputCache, ctx: runCtx}
			workerReaders = append(workerReaders, pr.Fork(pdfgo.ForkOptions{Source: wIn, Warning: pdfOpts.Warning}))
		}
		defer func() {
			for _, opened := range workerReaders {
				_ = opened.Close()
			}
		}()
		type pdfOOXJob struct {
			pos  int
			pIdx int
		}
		type pdfOOXRes struct {
			pos   int
			pIdx  int
			ep    *ooxExtractedPage
			fonts []ooxPDFPageEmbedFont
			err   error
		}
		window := min(len(indices), workers*2)
		jobs := make(chan pdfOOXJob, window)
		results := make(chan pdfOOXRes, window)
		var wg sync.WaitGroup
		for _, wr := range workerReaders {
			wg.Add(1)
			go func(reader *pdfgo.Reader) {
				defer wg.Done()
				workerRefCache := &codecpdf.ReferenceCache{MaxStreamBytes: pdfOpts.MaxStreamBytes}
				defer workerRefCache.Close()
				workerSceneOpts := sceneOpts
				workerSceneOpts.Reference = makeRefResolver(workerRefCache)
				var curJob pdfOOXJob
				hasJob := false
				defer func() {
					if rv := recover(); rv != nil {
						var pErr error
						if hasJob {
							pErr = fmt.Errorf("convert PDF page %d scene: panic: %v", curJob.pIdx+1, rv)
						} else {
							pErr = fmt.Errorf("convert PDF scene worker panic: %v", rv)
						}
						select {
						case results <- pdfOOXRes{pos: curJob.pos, pIdx: curJob.pIdx, err: pErr}:
						case <-runCtx.Done():
							select {
							case results <- pdfOOXRes{pos: curJob.pos, pIdx: curJob.pIdx, err: pErr}:
							default:
							}
						}
						cancel()
					}
				}()
				for job := range jobs {
					if runCtx.Err() != nil {
						select {
						case results <- pdfOOXRes{pos: job.pos, pIdx: job.pIdx, err: runCtx.Err()}:
						case <-runCtx.Done():
						}
						continue
					}
					curJob = job
					hasJob = true
					pg := reader.BindPage(allPages[job.pIdx])
					sc, scErr := reader.ExtractPageScene(runCtx, pg, workerSceneOpts)
					if scErr != nil {
						hasJob = false
						select {
						case results <- pdfOOXRes{pos: job.pos, pIdx: job.pIdx, err: fmt.Errorf("extract PDF page %d scene: %w", job.pIdx+1, scErr)}:
						case <-runCtx.Done():
						}
						cancel()
						continue
					}
					ep, pageFonts, eErr := ooxExtractPDFPageSceneCollectWithAnnotations(runCtx, reader, pg, sc, semTree, cache, options, renderAnnotations)
					hasJob = false
					if eErr != nil {
						select {
						case results <- pdfOOXRes{pos: job.pos, pIdx: job.pIdx, err: fmt.Errorf("convert PDF page %d scene: %w", job.pIdx+1, eErr)}:
						case <-runCtx.Done():
						}
						cancel()
						continue
					}
					select {
					case results <- pdfOOXRes{pos: job.pos, pIdx: job.pIdx, ep: ep, fonts: pageFonts}:
					case <-runCtx.Done():
					}
				}
			}(wr)
		}
		go func() {
			wg.Wait()
			close(results)
		}()
		dispatched := 0
		jobsClosed := false
		closeJobs := func() {
			if !jobsClosed {
				close(jobs)
				jobsClosed = true
			}
		}
		ready := make(map[int]pdfOOXRes, window)
		var pipeErr error
		for nextCommit := 0; nextCommit < len(indices); nextCommit++ {
			for !jobsClosed && dispatched < len(indices) && dispatched-nextCommit < window {
				select {
				case jobs <- pdfOOXJob{pos: dispatched, pIdx: indices[dispatched]}:
					dispatched++
				case res, ok := <-results:
					if !ok {
						if pipeErr == nil {
							pipeErr = fmt.Errorf("convert PDF scene workers exited unexpectedly")
						}
						closeJobs()
						break
					}
					if res.err != nil && pipeErr == nil {
						pipeErr = res.err
						cancel()
						closeJobs()
					}
					ready[res.pos] = res
				case <-ctx.Done():
					pipeErr = ctx.Err()
					cancel()
					closeJobs()
				}
				if pipeErr != nil {
					break
				}
			}
			if pipeErr != nil {
				break
			}
			if dispatched == len(indices) {
				closeJobs()
			}
			for {
				if _, ok := ready[nextCommit]; ok {
					break
				}
				select {
				case res, ok := <-results:
					if !ok {
						if pipeErr == nil {
							pipeErr = fmt.Errorf("convert PDF scene workers exited unexpectedly")
						}
						closeJobs()
						break
					}
					if res.err != nil && pipeErr == nil {
						pipeErr = res.err
						cancel()
						closeJobs()
					}
					ready[res.pos] = res
				case <-ctx.Done():
					pipeErr = ctx.Err()
					cancel()
					closeJobs()
				}
				if pipeErr != nil {
					break
				}
			}
			if pipeErr != nil {
				break
			}
			res := ready[nextCommit]
			delete(ready, nextCommit)
			if res.err != nil {
				pipeErr = res.err
				break
			}
			if cErr := consumePage(nextCommit, res.ep, res.fonts); cErr != nil {
				pipeErr = cErr
				break
			}
			if err := progress("export", nextCommit+1, len(indices)); err != nil {
				pipeErr = err
				break
			}
		}
		cancel()
		closeJobs()
		for res := range results {
			if res.err != nil && pipeErr == nil {
				pipeErr = res.err
			}
		}
		if pipeErr != nil {
			abortStreams()
			flushWarnings()
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			return report, pipeErr
		}
	}
	cache.images = nil
	cache.imageOrder = nil
	cache.imagesBytes = 0
	cache.inflight = nil
	if format == FormatDOCX && !streamDOCX && len(cache.internalTargetTop) > 0 {
		existingPage := make(map[int]bool, len(bookmarks))
		for _, bm := range bookmarks {
			if bm.pageIdx >= 0 {
				existingPage[bm.pageIdx] = true
			}
		}
		targetPages := make([]int, 0, len(cache.internalTargetTop))
		for pIdx := range cache.internalTargetTop {
			if !existingPage[pIdx] && cache.pageBookmarks[pIdx] != "" {
				targetPages = append(targetPages, pIdx)
			}
		}
		slices.Sort(targetPages)
		for _, pIdx := range targetPages {
			bookmarks = append(bookmarks, ooxDocxBookmarkTarget{
				name:    cache.pageBookmarks[pIdx],
				pageIdx: pIdx,
				topPt:   cache.internalTargetTop[pIdx],
			})
		}
	}
	var finalEmbedFonts []ooxExportEmbeddedFont
	if options.OOXExport.EmbedFonts {
		finalEmbedFonts = cache.finalizeEmbedFonts(ctx)
		if len(extracted) > 0 {
			cache.revokeDroppedPageFonts(extracted)
		}
	}
	cache.ttcFaces = nil
	cache.ttcFacesOrder = nil
	cache.ttcFacesBytes = 0
	cache.toUniCache = nil
	cache.toUniOrder = nil
	cache.toUniPairs = 0
	var writeErr error
	switch {
	case streamPPTX:
		writeErr = pptxStream.Close(ctx, finalEmbedFonts)
	case streamXLSX:
		if !xlsxFlushedSamples && len(streamSampleBuf) > 0 {
			writeErr = flushXLSXSamples()
		}
		if writeErr == nil {
			writeErr = xlsxStream.Close(ctx)
		} else {
			xlsxStream.Abort()
		}
	case streamDOCX:
		if docxEmitter == nil && len(streamSampleBuf) > 0 {
			writeErr = flushDOCXSamples()
		}
		if writeErr == nil {
			writeErr = docxSink.Flush()
		}
		if writeErr == nil && len(finalEmbedFonts) > 0 {
			for _, ef := range finalEmbedFonts {
				if err := docxStream.AddEmbeddedFont(ooxgo.WordEmbeddedFont{
					Family: ef.family,
					Style:  ef.style,
					Data:   ef.data,
					Subset: true,
				}); err != nil {
					writeErr = err
					break
				}
			}
		}
		if writeErr == nil {
			writeErr = docxStream.CloseContext(ctx)
		} else {
			docxStream.Abort()
		}
	case format == FormatDOCX:
		writeErr = ooxWriteExtractedDOCXWithBookmarks(ctx, bufferedOut, extracted, props, outlineLevels, bookmarks, finalEmbedFonts, options.OOXExport, writeOpts)
	case format == FormatPPTX:
		writeErr = ooxWriteExtractedPPTX(ctx, bufferedOut, extracted, props, finalEmbedFonts, writeOpts)
	case format == FormatXLSX:
		writeErr = ooxWriteExtractedXLSXWithOutlines(ctx, bufferedOut, extracted, nil, props, pageOutlineTitles, writeOpts)
	default:
		writeErr = fmt.Errorf("unsupported direct Office format %s", format)
	}
	if writeErr == nil && flushOut != nil {
		writeErr = flushOut()
	}
	flushWarnings()
	return report, writeErr
}

// putImageLocked 在持锁状态下向有界图像编码缓存写入条目并按字节预算FIFO淘汰最旧缓存
// 入参: key 图像缓存键, entry 已编码图像缓存条目
func (c *ooxPDFDirectCache) putImageLocked(key ooxPDFImageCacheKey, entry ooxExportImageEntry) {
	if !entry.ok || len(entry.data) == 0 {
		return
	}
	maxBytes := c.imageMaxBytes
	if maxBytes <= 0 {
		maxBytes = ooxPDFImageCacheMaxBytes
	}
	entryBytes := int64(len(entry.data))
	if entryBytes > maxBytes {
		return
	}
	if c.images == nil {
		c.images = make(map[ooxPDFImageCacheKey]ooxExportImageEntry)
	}
	if prev, exists := c.images[key]; exists {
		c.imagesBytes -= int64(len(prev.data))
		c.images[key] = entry
		c.imagesBytes += entryBytes
	} else {
		c.images[key] = entry
		c.imageOrder = append(c.imageOrder, key)
		c.imagesBytes += entryBytes
	}
	for c.imagesBytes > maxBytes && len(c.imageOrder) > 0 {
		oldest := c.imageOrder[0]
		c.imageOrder = c.imageOrder[1:]
		if oldest == key {
			c.imageOrder = append(c.imageOrder, oldest)
			break
		}
		if prev, ok := c.images[oldest]; ok {
			delete(c.images, oldest)
			c.imagesBytes -= int64(len(prev.data))
		}
	}
	if len(c.imageOrder) == 0 {
		c.imageOrder = nil
	} else if cap(c.imageOrder) > 64 && len(c.imageOrder)*2 < cap(c.imageOrder) {
		c.imageOrder = slices.Clone(c.imageOrder)
	}
}

// recordInternalTarget 并发安全记录DOCX内部链接实际引用到的目标页与首选距顶纵坐标
// 入参: localPage 目标局部零基页码, topPt 距页顶纵坐标pt, hasTop 是否有效纵坐标
func (c *ooxPDFDirectCache) recordInternalTarget(localPage int, topPt float64, hasTop bool) {
	if c == nil || c.internalTargetTop == nil || localPage < 0 {
		return
	}
	c.internalTargetMu.Lock()
	if prev, exists := c.internalTargetTop[localPage]; !exists || (hasTop && (prev == 0 || topPt < prev)) {
		if hasTop {
			c.internalTargetTop[localPage] = topPt
		} else if !exists {
			c.internalTargetTop[localPage] = 0
		}
	}
	c.internalTargetMu.Unlock()
}

// programDigestCached 按只读切片首地址与长度在有界512项缓存内复用SHA-256摘要，消除同字体程序跨页重复哈希
// 入参: program 原始字体程序字节
// 返回: [32]byte SHA-256内容摘要
func (c *ooxPDFDirectCache) programDigestCached(program []byte) [32]byte {
	if len(program) == 0 {
		return [32]byte{}
	}
	if c == nil {
		return sha256.Sum256(program)
	}
	pk := ooxFontPtrKey{ptr: unsafe.SliceData(program), size: len(program)}
	c.progDigestMu.Lock()
	if sum, hit := c.progDigests[pk]; hit {
		c.progDigestMu.Unlock()
		return sum
	}
	c.progDigestMu.Unlock()
	sum := sha256.Sum256(program)
	c.progDigestMu.Lock()
	if c.progDigests == nil {
		c.progDigests = make(map[ooxFontPtrKey][32]byte, 32)
	}
	if _, exists := c.progDigests[pk]; !exists {
		const maxProgDigests = 512
		if len(c.progDigestOrder) >= maxProgDigests {
			clear(c.progDigests)
			c.progDigestOrder = c.progDigestOrder[:0]
			c.progDigestKeep = c.progDigestKeep[:0]
		}
		c.progDigests[pk] = sum
		c.progDigestOrder = append(c.progDigestOrder, pk)
		c.progDigestKeep = append(c.progDigestKeep, program)
	}
	c.progDigestMu.Unlock()
	return sum
}

// resolveSingleFaceSFNT 将TTF/OTF或TTC字体程序解析为独立单字面SFNT字节并按单字面计算SHA-256哈希
// 入参: program 原始PDF字体程序字节, names 候选字体名称列表, bold 是否粗体, italic 是否斜体
// 返回: []byte 单字面SFNT字节, [32]byte 单字面内容哈希, bool 是否为合法可嵌入SFNT
func (c *ooxPDFDirectCache) resolveSingleFaceSFNT(program []byte, names []string, bold, italic bool) ([]byte, [32]byte, bool) {
	var zero [32]byte
	if len(program) < 12 {
		return nil, zero, false
	}
	tag := string(program[:4])
	if tag == "\x00\x01\x00\x00" || tag == "OTTO" || tag == "true" {
		return program, c.programDigestCached(program), true
	}
	if tag != "ttcf" {
		return nil, zero, false
	}
	candNames := make([]string, 0, len(names)*2)
	seenName := make(map[string]bool, len(names)*2)
	addName := func(s string) {
		tr := strings.TrimSpace(s)
		if tr == "" || seenName[tr] {
			return
		}
		seenName[tr] = true
		candNames = append(candNames, tr)
	}
	for _, n := range names {
		addName(n)
		norm, _, _ := ooxNormalizeFontFamily(n)
		addName(norm)
	}
	faceIdx := basefont.CollectionIndex(program, candNames, bold, italic)
	ttcSum := c.programDigestCached(program)
	ck := ooxPDFTTCFaceCacheKey{ttcSum: ttcSum, faceIdx: faceIdx}
	if c != nil {
		c.ttcFacesMu.Lock()
		if ent, ok := c.ttcFaces[ck]; ok {
			c.ttcFacesMu.Unlock()
			return ent.single, ent.sum, true
		}
		c.ttcFacesMu.Unlock()
	}
	single, err := basefont.ExtractCollectionFont(program, faceIdx)
	if (err != nil || len(single) < 12) && faceIdx != 0 {
		single, err = basefont.ExtractCollectionFont(program, 0)
	}
	if err != nil || len(single) < 12 {
		return nil, zero, false
	}
	sTag := string(single[:4])
	if sTag != "\x00\x01\x00\x00" && sTag != "OTTO" && sTag != "true" {
		return nil, zero, false
	}
	faceSum := sha256.Sum256(single)
	if c != nil && int64(len(single)) <= ooxPDFTTCFaceCacheMaxBytes {
		if sz := int64(len(single)); sz <= ooxPDFTTCFaceCacheMaxBytes {
			c.ttcFacesMu.Lock()
			if c.ttcFaces == nil {
				c.ttcFaces = make(map[ooxPDFTTCFaceCacheKey]ooxPDFTTCFaceEntry, 4)
			}
			if _, exists := c.ttcFaces[ck]; !exists {
				for len(c.ttcFacesOrder) > 0 && (len(c.ttcFacesOrder) >= ooxPDFTTCFaceCacheMaxEntries || c.ttcFacesBytes+sz > ooxPDFTTCFaceCacheMaxBytes) {
					oldKey := c.ttcFacesOrder[0]
					copy(c.ttcFacesOrder, c.ttcFacesOrder[1:])
					c.ttcFacesOrder[len(c.ttcFacesOrder)-1] = ooxPDFTTCFaceCacheKey{}
					c.ttcFacesOrder = c.ttcFacesOrder[:len(c.ttcFacesOrder)-1]
					if oldEnt, ok := c.ttcFaces[oldKey]; ok {
						delete(c.ttcFaces, oldKey)
						c.ttcFacesBytes -= int64(len(oldEnt.single))
					}
				}
				c.ttcFaces[ck] = ooxPDFTTCFaceEntry{single: single, sum: faceSum}
				c.ttcFacesOrder = append(c.ttcFacesOrder, ck)
				c.ttcFacesBytes += sz
			}
			c.ttcFacesMu.Unlock()
		}
	}
	return single, faceSum, true
}

// extractToUniCached 并发安全按稳定对象键有界缓存pdfgo.Font的ToUnicode到GID映射，避免跨页重复扫描与强引用滞留
// 入参: ctx 取消上下文, f PDF字体对象, numGlyphs 字体总字形数
// 返回: map[rune]uint16 字符到真实GID映射表
func (c *ooxPDFDirectCache) extractToUniCached(ctx context.Context, f *pdfgo.Font, numGlyphs uint16) map[rune]uint16 {
	if f == nil || numGlyphs == 0 {
		return nil
	}
	cacheKey, cacheable := ooxPDFToUniKey(f, numGlyphs)
	if c != nil && cacheable {
		c.toUniMu.Lock()
		if cached, ok := c.toUniCache[cacheKey]; ok {
			c.toUniMu.Unlock()
			return cached
		}
		c.toUniMu.Unlock()
	}
	res := ooxExtractPDFToUniMap(ctx, f, numGlyphs)
	if ctx != nil && ctx.Err() != nil {
		return nil
	}
	if c != nil && cacheable && len(res) <= ooxPDFToUniCacheMaxPairs {
		c.toUniMu.Lock()
		if c.toUniCache == nil {
			c.toUniCache = make(map[ooxPDFToUniCacheKey]map[rune]uint16, 16)
		}
		if _, exists := c.toUniCache[cacheKey]; !exists {
			pairs := len(res)
			for len(c.toUniOrder) > 0 && (len(c.toUniOrder) >= ooxPDFToUniCacheMaxEntries || c.toUniPairs+pairs > ooxPDFToUniCacheMaxPairs) {
				oldKey := c.toUniOrder[0]
				copy(c.toUniOrder, c.toUniOrder[1:])
				c.toUniOrder[len(c.toUniOrder)-1] = ooxPDFToUniCacheKey{}
				c.toUniOrder = c.toUniOrder[:len(c.toUniOrder)-1]
				if oldMap, ok := c.toUniCache[oldKey]; ok {
					delete(c.toUniCache, oldKey)
					c.toUniPairs -= len(oldMap)
				}
			}
			c.toUniCache[cacheKey] = res
			c.toUniOrder = append(c.toUniOrder, cacheKey)
			c.toUniPairs += pairs
		}
		c.toUniMu.Unlock()
	}
	return res
}

// hydrateDeferredToUni 对延迟跳过的原生大字体补采ToUnicode映射并并入聚合表以防重建cmap时覆盖率不足
// 入参: ctx 取消上下文, agg 字体聚合记录, dstToUni 横排ToUnicode目标表, dstVertToUni 竖排ToUnicode目标表
func (c *ooxPDFDirectCache) hydrateDeferredToUni(ctx context.Context, agg *ooxPDFEmbedRawAgg, dstToUni, dstVertToUni map[rune]uint16) {
	if agg == nil || (len(agg.deferredFonts) == 0 && len(agg.deferredVertFonts) == 0) {
		return
	}
	if !agg.parsedBasic {
		sfnt, _, numGlyphs, _, hasValidCmap, okBasic := ooxParseSFNTBasic(agg.program)
		agg.parsedBasic = true
		if okBasic {
			agg.sfnt = sfnt
			agg.numGlyphs = numGlyphs
			agg.hasValidCmap = hasValidCmap
		}
	}
	if agg.numGlyphs == 0 {
		agg.deferredFonts = nil
		agg.deferredVertFonts = nil
		return
	}
	for _, rf := range agg.deferredFonts {
		sub := c.extractToUniCached(ctx, rf, agg.numGlyphs)
		for r, gid := range sub {
			if r > 0 && gid > 0 {
				if _, exists := dstToUni[r]; !exists {
					dstToUni[r] = gid
				}
			}
		}
	}
	for _, rf := range agg.deferredVertFonts {
		sub := c.extractToUniCached(ctx, rf, agg.numGlyphs)
		for r, gid := range sub {
			if r > 0 && gid > 0 {
				if _, exists := dstVertToUni[r]; !exists {
					dstVertToUni[r] = gid
				}
			}
		}
	}
	agg.deferredFonts = nil
	agg.deferredVertFonts = nil
}

// mergePageFontsContext 按页序聚合PDF字体映射，流式模式下在落盘前实时清洗校验并隔离撤销不合格页引用
// 入参: ctx 取消上下文, ep 当前页提取结果, list 当前页收集到的嵌入字体候选列表
func (c *ooxPDFDirectCache) mergePageFontsContext(ctx context.Context, ep *ooxExtractedPage, list []ooxPDFPageEmbedFont) {
	if c == nil {
		return
	}
	c.embedFontMu.Lock()
	defer c.embedFontMu.Unlock()
	if c.embedRawAgg == nil {
		c.embedRawAgg = make(map[[32]byte]*ooxPDFEmbedRawAgg)
	}
	if c.embedSlotByRaw == nil {
		c.embedSlotByRaw = make(map[ooxPDFEmbedRawStyleKey]*ooxPDFEmbedSlotRec)
	}
	if c.embedSlotOwner == nil {
		c.embedSlotOwner = make(map[ooxPDFEmbedSlotKey][32]byte)
	}
	mergeIntoMap := func(dst, src map[rune]uint16, overwritePositive bool) bool {
		changed := false
		for r, gid := range src {
			if r <= 0 {
				continue
			}
			if gid > 0 {
				if prev, exists := dst[r]; !exists || (overwritePositive && prev != gid) {
					dst[r] = gid
					changed = true
				}
			} else if overwritePositive {
				if _, exists := dst[r]; !exists {
					dst[r] = 0
					changed = true
				}
			}
		}
		return changed
	}
	appendDeferred := func(dst, src []*pdfgo.Font) []*pdfgo.Font {
		for _, rf := range src {
			if rf != nil && !slices.Contains(dst, rf) {
				dst = append(dst, rf)
			}
		}
		return dst
	}
	checkNativeOK := func(sfnt *basefont.SFNT, numGlyphs uint16, hasValidCmap bool, horizUsed, vertUsed map[rune]uint16) bool {
		if !hasValidCmap || sfnt == nil || numGlyphs == 0 {
			return false
		}
		for r, gid := range horizUsed {
			if unicode.IsSpace(r) || r == 0 {
				continue
			}
			cg := sfnt.GlyphIndex(r)
			if cg == 0 || cg >= numGlyphs || (gid > 0 && gid < numGlyphs && cg != gid) {
				return false
			}
		}
		for r := range vertUsed {
			if unicode.IsSpace(r) || r == 0 {
				continue
			}
			cg := sfnt.GlyphIndex(r)
			if cg == 0 || cg >= numGlyphs {
				return false
			}
		}
		return true
	}
	revokePageFont := func(origRawSum, faceSum [32]byte, style string) {
		if ep == nil {
			return
		}
		dropped := map[ooxPDFEmbedRawStyleKey]bool{{rawSum: origRawSum, style: style}: true}
		if faceSum != origRawSum {
			dropped[ooxPDFEmbedRawStyleKey{rawSum: faceSum, style: style}] = true
		}
		ooxRevokePageEmbedFonts(ep, dropped)
	}
	retargetPageFont := func(origRawSum, faceSum [32]byte, pf ooxPDFPageEmbedFont, assignedFam string) {
		if ep == nil {
			return
		}
		origFams := pf.aliasFams
		if len(origFams) == 0 && pf.fam != "" {
			origFams = []string{pf.fam}
		}
		combinedUsed := pf.usedRuneToGID
		if len(pf.vertUsedRuneToGID) > 0 {
			combinedUsed = make(map[rune]uint16, len(pf.usedRuneToGID)+len(pf.vertUsedRuneToGID))
			maps.Copy(combinedUsed, pf.vertUsedRuneToGID)
			maps.Copy(combinedUsed, pf.usedRuneToGID)
		}
		combinedToUni := pf.toUniMap
		if len(pf.vertToUniMap) > 0 {
			combinedToUni = make(map[rune]uint16, len(pf.toUniMap)+len(pf.vertToUniMap))
			maps.Copy(combinedToUni, pf.vertToUniMap)
			maps.Copy(combinedToUni, pf.toUniMap)
		}
		ooxRetargetPageEmbedFontFamily(ep, origRawSum, origFams, assignedFam, pf.bold, pf.italic, combinedUsed, combinedToUni)
		if faceSum != origRawSum {
			ooxRetargetPageEmbedFontFamily(ep, faceSum, origFams, assignedFam, pf.bold, pf.italic, combinedUsed, combinedToUni)
		}
	}
	for _, pf := range list {
		origRawSum := pf.rawSum
		program := pf.program
		faceSum := pf.rawSum
		if len(program) >= 4 && string(program[:4]) == "ttcf" {
			single, resolvedSum, ok := c.resolveSingleFaceSFNT(program, []string{pf.rawName, pf.fontName, pf.fam}, pf.bold, pf.italic)
			if !ok {
				revokePageFont(origRawSum, origRawSum, pf.style)
				continue
			}
			program = single
			faceSum = resolvedSum
		}
		rk := ooxPDFEmbedRawStyleKey{rawSum: faceSum, style: pf.style}
		if c.streamEmbedMode {
			agg := c.embedRawAgg[faceSum]
			rec := c.embedSlotByRaw[rk]
			if agg == nil {
				assignedFam := pf.fam
				sk := ooxPDFEmbedSlotKey{family: pf.fam, style: pf.style}
				if owner, taken := c.embedSlotOwner[sk]; taken && owner != faceSum {
					assignedFam = ooxAllocUniqueEmbedFamily(pf.fam, pf.style, c.embedSlotOwner)
				}
				trialToUni := make(map[rune]uint16, len(pf.toUniMap))
				mergeIntoMap(trialToUni, pf.toUniMap, false)
				trialUsed := make(map[rune]uint16, len(pf.usedRuneToGID))
				mergeIntoMap(trialUsed, pf.usedRuneToGID, true)
				trialVertToUni := make(map[rune]uint16, len(pf.vertToUniMap))
				mergeIntoMap(trialVertToUni, pf.vertToUniMap, false)
				trialVertUsed := make(map[rune]uint16, len(pf.vertUsedRuneToGID))
				mergeIntoMap(trialVertUsed, pf.vertUsedRuneToGID, true)
				trialAgg := &ooxPDFEmbedRawAgg{
					rawSum:            faceSum,
					program:           program,
					fontName:          pf.fontName,
					rawName:           pf.rawName,
					toUniMap:          trialToUni,
					usedRuneToGID:     trialUsed,
					vertToUniMap:      trialVertToUni,
					vertUsedRuneToGID: trialVertUsed,
					deferredFonts:     appendDeferred(nil, pf.deferredFonts),
					deferredVertFonts: appendDeferred(nil, pf.deferredVertFonts),
				}
				sfnt, _, numGlyphs, _, hasValidCmap, okBasic := ooxParseSFNTBasic(program)
				if !okBasic {
					revokePageFont(origRawSum, faceSum, pf.style)
					continue
				}
				trialAgg.parsedBasic = true
				trialAgg.sfnt = sfnt
				trialAgg.numGlyphs = numGlyphs
				trialAgg.hasValidCmap = hasValidCmap
				okClean := ooxValidatePDFEmbeddedFontWithVert(program, pf.fontName, trialToUni, trialUsed, trialVertToUni, trialVertUsed, pf.rawName, pf.fam, pf.bold, pf.italic)
				if !okClean && (len(trialAgg.deferredFonts) > 0 || len(trialAgg.deferredVertFonts) > 0) {
					c.hydrateDeferredToUni(ctx, trialAgg, trialToUni, trialVertToUni)
					okClean = ooxValidatePDFEmbeddedFontWithVert(program, pf.fontName, trialToUni, trialUsed, trialVertToUni, trialVertUsed, pf.rawName, pf.fam, pf.bold, pf.italic)
				}
				if !okClean {
					revokePageFont(origRawSum, faceSum, pf.style)
					continue
				}
				trialAgg.nativeCmapOK = checkNativeOK(sfnt, numGlyphs, hasValidCmap, trialUsed, trialVertUsed)
				c.embedRawAgg[faceSum] = trialAgg
				c.embedSlotOwner[ooxPDFEmbedSlotKey{family: assignedFam, style: pf.style}] = faceSum
				rec = &ooxPDFEmbedSlotRec{
					rawSum:      faceSum,
					origFam:     pf.fam,
					assignedFam: assignedFam,
					style:       pf.style,
					bold:        pf.bold,
					italic:      pf.italic,
					rawName:     pf.rawName,
					verified:    true,
				}
				if origRawSum != faceSum {
					rec.origRawSums = [][32]byte{origRawSum}
				}
				c.embedSlotByRaw[rk] = rec
				c.embedSlotOrder = append(c.embedSlotOrder, rec)
			} else {
				fastNative := rec != nil && (rec.verified || len(rec.verifiedData) >= 12) && agg.nativeCmapOK && checkNativeOK(agg.sfnt, agg.numGlyphs, agg.hasValidCmap, pf.usedRuneToGID, pf.vertUsedRuneToGID)
				if fastNative {
					mergeIntoMap(agg.toUniMap, pf.toUniMap, false)
					mergeIntoMap(agg.usedRuneToGID, pf.usedRuneToGID, true)
					mergeIntoMap(agg.vertToUniMap, pf.vertToUniMap, false)
					mergeIntoMap(agg.vertUsedRuneToGID, pf.vertUsedRuneToGID, true)
					agg.deferredFonts = appendDeferred(agg.deferredFonts, pf.deferredFonts)
					agg.deferredVertFonts = appendDeferred(agg.deferredVertFonts, pf.deferredVertFonts)
					if origRawSum != faceSum && !slices.Contains(rec.origRawSums, origRawSum) {
						rec.origRawSums = append(rec.origRawSums, origRawSum)
					}
				} else {
					trialToUni := maps.Clone(agg.toUniMap)
					if trialToUni == nil {
						trialToUni = make(map[rune]uint16, len(pf.toUniMap))
					}
					trialUsed := maps.Clone(agg.usedRuneToGID)
					if trialUsed == nil {
						trialUsed = make(map[rune]uint16, len(pf.usedRuneToGID))
					}
					trialVertToUni := maps.Clone(agg.vertToUniMap)
					if trialVertToUni == nil {
						trialVertToUni = make(map[rune]uint16, len(pf.vertToUniMap))
					}
					trialVertUsed := maps.Clone(agg.vertUsedRuneToGID)
					if trialVertUsed == nil {
						trialVertUsed = make(map[rune]uint16, len(pf.vertUsedRuneToGID))
					}
					changed := mergeIntoMap(trialToUni, pf.toUniMap, false)
					if mergeIntoMap(trialUsed, pf.usedRuneToGID, true) {
						changed = true
					}
					if mergeIntoMap(trialVertToUni, pf.vertToUniMap, false) {
						changed = true
					}
					if mergeIntoMap(trialVertUsed, pf.vertUsedRuneToGID, true) {
						changed = true
					}
					trialDeferred := appendDeferred(slices.Clone(agg.deferredFonts), pf.deferredFonts)
					trialVertDeferred := appendDeferred(slices.Clone(agg.deferredVertFonts), pf.deferredVertFonts)
					isNewRec := rec == nil
					assignedFam := pf.fam
					origFam := pf.fam
					rawName := pf.rawName
					bold := pf.bold
					italic := pf.italic
					if isNewRec {
						sk := ooxPDFEmbedSlotKey{family: pf.fam, style: pf.style}
						if owner, taken := c.embedSlotOwner[sk]; taken && owner != faceSum {
							assignedFam = ooxAllocUniqueEmbedFamily(pf.fam, pf.style, c.embedSlotOwner)
						}
					} else {
						assignedFam = rec.assignedFam
						origFam = rec.origFam
						rawName = rec.rawName
						bold = rec.bold
						italic = rec.italic
					}
					if isNewRec || changed || (!rec.verified && len(rec.verifiedData) < 12) {
						okClean := ooxValidatePDFEmbeddedFontWithVert(agg.program, agg.fontName, trialToUni, trialUsed, trialVertToUni, trialVertUsed, rawName, origFam, bold, italic)
						if !okClean && (len(trialDeferred) > 0 || len(trialVertDeferred) > 0) {
							tmpAgg := &ooxPDFEmbedRawAgg{
								program:           agg.program,
								parsedBasic:       agg.parsedBasic,
								sfnt:              agg.sfnt,
								numGlyphs:         agg.numGlyphs,
								hasValidCmap:      agg.hasValidCmap,
								deferredFonts:     trialDeferred,
								deferredVertFonts: trialVertDeferred,
							}
							c.hydrateDeferredToUni(ctx, tmpAgg, trialToUni, trialVertToUni)
							trialDeferred = nil
							trialVertDeferred = nil
							okClean = ooxValidatePDFEmbeddedFontWithVert(agg.program, agg.fontName, trialToUni, trialUsed, trialVertToUni, trialVertUsed, rawName, origFam, bold, italic)
						}
						if !okClean {
							revokePageFont(origRawSum, faceSum, pf.style)
							continue
						}
						agg.toUniMap = trialToUni
						agg.usedRuneToGID = trialUsed
						agg.vertToUniMap = trialVertToUni
						agg.vertUsedRuneToGID = trialVertUsed
						agg.deferredFonts = trialDeferred
						agg.deferredVertFonts = trialVertDeferred
						agg.nativeCmapOK = checkNativeOK(agg.sfnt, agg.numGlyphs, agg.hasValidCmap, trialUsed, trialVertUsed)
						if isNewRec {
							c.embedSlotOwner[ooxPDFEmbedSlotKey{family: assignedFam, style: pf.style}] = faceSum
							rec = &ooxPDFEmbedSlotRec{
								rawSum:      faceSum,
								origFam:     pf.fam,
								assignedFam: assignedFam,
								style:       pf.style,
								bold:        pf.bold,
								italic:      pf.italic,
								rawName:     pf.rawName,
								verified:    true,
							}
							c.embedSlotByRaw[rk] = rec
							c.embedSlotOrder = append(c.embedSlotOrder, rec)
						} else {
							rec.verified = true
							rec.verifiedData = nil
						}
						for _, other := range c.embedSlotOrder {
							if other.rawSum == faceSum && other != rec {
								other.verifiedData = nil
							}
						}
					}
					if origRawSum != faceSum && !slices.Contains(rec.origRawSums, origRawSum) {
						rec.origRawSums = append(rec.origRawSums, origRawSum)
					}
				}
			}
		} else {
			agg := c.embedRawAgg[faceSum]
			if agg == nil {
				agg = &ooxPDFEmbedRawAgg{
					rawSum:            faceSum,
					program:           program,
					fontName:          pf.fontName,
					rawName:           pf.rawName,
					toUniMap:          make(map[rune]uint16, len(pf.toUniMap)),
					usedRuneToGID:     make(map[rune]uint16, len(pf.usedRuneToGID)),
					vertToUniMap:      make(map[rune]uint16, len(pf.vertToUniMap)),
					vertUsedRuneToGID: make(map[rune]uint16, len(pf.vertUsedRuneToGID)),
				}
				c.embedRawAgg[faceSum] = agg
			}
			mergeIntoMap(agg.toUniMap, pf.toUniMap, false)
			mergeIntoMap(agg.usedRuneToGID, pf.usedRuneToGID, true)
			mergeIntoMap(agg.vertToUniMap, pf.vertToUniMap, false)
			mergeIntoMap(agg.vertUsedRuneToGID, pf.vertUsedRuneToGID, true)
			agg.deferredFonts = appendDeferred(agg.deferredFonts, pf.deferredFonts)
			agg.deferredVertFonts = appendDeferred(agg.deferredVertFonts, pf.deferredVertFonts)
			rec := c.embedSlotByRaw[rk]
			if rec == nil {
				assignedFam := pf.fam
				sk := ooxPDFEmbedSlotKey{family: pf.fam, style: pf.style}
				if owner, taken := c.embedSlotOwner[sk]; taken && owner != faceSum {
					assignedFam = ooxAllocUniqueEmbedFamily(pf.fam, pf.style, c.embedSlotOwner)
				}
				c.embedSlotOwner[ooxPDFEmbedSlotKey{family: assignedFam, style: pf.style}] = faceSum
				rec = &ooxPDFEmbedSlotRec{
					rawSum:      faceSum,
					origFam:     pf.fam,
					assignedFam: assignedFam,
					style:       pf.style,
					bold:        pf.bold,
					italic:      pf.italic,
					rawName:     pf.rawName,
				}
				c.embedSlotByRaw[rk] = rec
				c.embedSlotOrder = append(c.embedSlotOrder, rec)
			}
			if origRawSum != faceSum && !slices.Contains(rec.origRawSums, origRawSum) {
				rec.origRawSums = append(rec.origRawSums, origRawSum)
			}
		}
		rec := c.embedSlotByRaw[rk]
		if rec == nil {
			continue
		}
		needRetarget := rec.assignedFam != pf.fam
		if !needRetarget {
			for _, af := range pf.aliasFams {
				if af != "" && af != rec.assignedFam {
					needRetarget = true
					break
				}
			}
		}
		if ep != nil && needRetarget {
			retargetPageFont(origRawSum, faceSum, pf, rec.assignedFam)
		}
	}
	if c.streamEmbedMode && ep != nil {
		validKeys := make(map[ooxPDFEmbedRawStyleKey]bool, len(c.embedSlotOrder)*2)
		for _, rec := range c.embedSlotOrder {
			if !rec.verified && len(rec.verifiedData) < 12 {
				continue
			}
			validKeys[ooxPDFEmbedRawStyleKey{rawSum: rec.rawSum, style: rec.style}] = true
			for _, osum := range rec.origRawSums {
				validKeys[ooxPDFEmbedRawStyleKey{rawSum: osum, style: rec.style}] = true
			}
		}
		var unverified map[ooxPDFEmbedRawStyleKey]bool
		checkTexts := func(items []ooxExtractedText) {
			for i := range items {
				tx := &items[i]
				if !tx.hasEmbedFont {
					continue
				}
				k := ooxPDFEmbedRawStyleKey{rawSum: tx.embedFontKey, style: ooxEmbedStyleName(tx.bold, tx.italic)}
				if !validKeys[k] {
					if unverified == nil {
						unverified = make(map[ooxPDFEmbedRawStyleKey]bool, 4)
					}
					unverified[k] = true
				}
			}
		}
		checkTexts(ep.texts)
		checkTexts(ep.ocrTexts)
		for ti := range ep.tables {
			et := &ep.tables[ti]
			for pos, cellKeys := range et.runEmbedKeys {
				rIdx, cIdx := pos[0], pos[1]
				if rIdx < 0 || rIdx >= len(et.table.Cells) || cIdx < 0 || cIdx >= len(et.table.Cells[rIdx]) {
					continue
				}
				runs := et.table.Cells[rIdx][cIdx].Content.Runs
				for ri, ck := range cellKeys {
					if !ck.has {
						continue
					}
					bold, italic := false, false
					if ri < len(runs) {
						bold = runs[ri].Format.Bold
						italic = runs[ri].Format.Italic
					}
					k := ooxPDFEmbedRawStyleKey{rawSum: ck.key, style: ooxEmbedStyleName(bold, italic)}
					if !validKeys[k] {
						if unverified == nil {
							unverified = make(map[ooxPDFEmbedRawStyleKey]bool, 4)
						}
						unverified[k] = true
					}
				}
			}
		}
		if len(unverified) > 0 {
			ooxRevokePageEmbedFonts(ep, unverified)
		}
	}
}

// finalizeEmbedFonts 基于全文档聚合后的字符映射一次性重建完整Unicode cmap并生成无槽位冲突的嵌入字体列表
// 入参: ctx 取消上下文
// 返回: []ooxExportEmbeddedFont 最终可写出至DOCX/PPTX的嵌入字体列表
func (c *ooxPDFDirectCache) finalizeEmbedFonts(ctx context.Context) []ooxExportEmbeddedFont {
	if c == nil {
		return nil
	}
	c.embedFontMu.Lock()
	defer c.embedFontMu.Unlock()
	c.embedDropped = nil
	if len(c.embedSlotOrder) == 0 {
		c.embedFonts = nil
		return nil
	}
	markSlotDropped := func(rec *ooxPDFEmbedSlotRec) {
		if c.embedDropped == nil {
			c.embedDropped = make(map[ooxPDFEmbedRawStyleKey]bool, 4)
		}
		c.embedDropped[ooxPDFEmbedRawStyleKey{rawSum: rec.rawSum, style: rec.style}] = true
		for _, osum := range rec.origRawSums {
			c.embedDropped[ooxPDFEmbedRawStyleKey{rawSum: osum, style: rec.style}] = true
		}
	}
	out := make([]ooxExportEmbeddedFont, 0, len(c.embedSlotOrder))
	for _, rec := range c.embedSlotOrder {
		if c.streamEmbedMode && len(rec.verifiedData) >= 12 {
			out = append(out, ooxExportEmbeddedFont{
				family: rec.assignedFam,
				style:  rec.style,
				data:   rec.verifiedData,
			})
			continue
		}
		agg := c.embedRawAgg[rec.rawSum]
		if agg == nil || len(agg.program) < 12 {
			markSlotDropped(rec)
			continue
		}
		cleanData, ok := ooxSanitizePDFEmbeddedFontDataWithVert(agg.program, agg.fontName, agg.toUniMap, agg.usedRuneToGID, agg.vertToUniMap, agg.vertUsedRuneToGID, rec.rawName, rec.origFam, rec.assignedFam, rec.bold, rec.italic)
		if (!ok || len(cleanData) < 12) && (len(agg.deferredFonts) > 0 || len(agg.deferredVertFonts) > 0) {
			if ctx == nil {
				ctx = context.Background()
			}
			if ctx.Err() != nil {
				markSlotDropped(rec)
				continue
			}
			c.hydrateDeferredToUni(ctx, agg, agg.toUniMap, agg.vertToUniMap)
			cleanData, ok = ooxSanitizePDFEmbeddedFontDataWithVert(agg.program, agg.fontName, agg.toUniMap, agg.usedRuneToGID, agg.vertToUniMap, agg.vertUsedRuneToGID, rec.rawName, rec.origFam, rec.assignedFam, rec.bold, rec.italic)
		}
		if !ok || len(cleanData) < 12 {
			markSlotDropped(rec)
			continue
		}
		out = append(out, ooxExportEmbeddedFont{
			family: rec.assignedFam,
			style:  rec.style,
			data:   cleanData,
		})
	}
	c.embedFonts = out
	return out
}

// revokeDroppedPageFonts 撤销所有在finalizeEmbedFonts中被丢弃的嵌入字体在内存页面文本与表格上的标记并还原原字族
// 入参: pages 待写出的内存页面提取结果切片
func (c *ooxPDFDirectCache) revokeDroppedPageFonts(pages []*ooxExtractedPage) {
	if c == nil || len(pages) == 0 {
		return
	}
	c.embedFontMu.Lock()
	dropped := c.embedDropped
	c.embedFontMu.Unlock()
	if len(dropped) == 0 {
		return
	}
	for _, ep := range pages {
		ooxRevokePageEmbedFonts(ep, dropped)
	}
}
