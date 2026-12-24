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

package ofdgo

import (
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"fmt"
	"image"
	"image/color"
	"io"
	"math"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/xiaoqidun/gfxgo"
	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	"github.com/xiaoqidun/ooxgo"
	"github.com/xiaoqidun/pdfgo"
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

// ooxPDFPageEmbedFont 保存单页提取到的待按页序去重归集的嵌入字体记录
type ooxPDFPageEmbedFont struct {
	sum  [32]byte
	font ooxExportEmbeddedFont
}

// ooxPDFDirectCache 在单次PDF直连Office导出会话中并发安全复用图像编码、父节点索引与嵌入式字体集合
type ooxPDFDirectCache struct {
	imagesMu      sync.Mutex
	images        map[ooxPDFImageCacheKey]ooxExportImageEntry
	inflight      map[ooxPDFImageCacheKey]*ooxPDFImageCacheCall
	semParents    map[*pdfgo.SemanticNode]*pdfgo.SemanticNode
	embedFontMu   sync.Mutex
	embedFontSeen map[[32]byte]bool
	embedFonts    []ooxExportEmbeddedFont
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

// ooxExtractPDFPageAnnotations 单遍扫描PDF页面注解同步提取Link外部超链接与文本/高亮批注
// 入参: ctx 取消Context, pr PDF阅读器, page 目标页面, pageMat 页面pt变换矩阵
// 返回: []ooxLinkPt 外部链接热区切片, []ooxExtractedComment 页面批注切片, error 取消错误
func ooxExtractPDFPageAnnotations(ctx context.Context, pr *pdfgo.Reader, page *pdfgo.Page, pageMat pdfgo.Matrix) ([]ooxLinkPt, []ooxExtractedComment, error) {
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
	for _, an := range annots {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, nil, ctxErr
		}
		p0 := pageMat.Apply(pdfgo.Point{X: an.Rect.XMin, Y: an.Rect.YMin})
		p1 := pageMat.Apply(pdfgo.Point{X: an.Rect.XMax, Y: an.Rect.YMax})
		rect := gfxgo.Rect{Min: gfxgo.Pt(min(p0.X, p1.X), min(p0.Y, p1.Y)), Max: gfxgo.Pt(max(p0.X, p1.X), max(p0.Y, p1.Y))}
		if an.Subtype == "Link" {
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
			if sVal, _ := pr.Resolve(dict["S"]); sVal != pdfgo.Name("URI") {
				continue
			}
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
		hasHeaderFeat := ooxPopulateTableCellsContent(cells, cellTexts, xs, ys, fnames)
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
			table:     tbl,
			framePt:   frame,
			fontNames: fnames,
			order:     tc.minOrder,
			semantic:  true,
		})
	}
	return tables, consumed
}

// ooxExtractPDFPageScene 直接消费pdfgo.PageScene与SemanticTree构建ooxExtractedPage，保留透明组内可编辑字与原生流一步压缩
// 入参: ctx 取消Context, pr PDF阅读器, page PDF页面, scene 页面场景树, semTree 文档语义树, cache 跨页直连缓存, options 转换选项
// 返回: *ooxExtractedPage 页面提取结果, error 提取或取消错误
func ooxExtractPDFPageScene(ctx context.Context, pr *pdfgo.Reader, page *pdfgo.Page, scene *pdfgo.PageScene, semTree *pdfgo.SemanticTree, cache *ooxPDFDirectCache, options ConvertOptions) (*ooxExtractedPage, error) {
	ep, pageFonts, err := ooxExtractPDFPageSceneCollect(ctx, pr, page, scene, semTree, cache, options)
	if err != nil {
		return nil, err
	}
	if cache != nil && len(pageFonts) > 0 {
		cache.embedFontMu.Lock()
		if cache.embedFontSeen == nil {
			cache.embedFontSeen = make(map[[32]byte]bool)
		}
		for _, pf := range pageFonts {
			if !cache.embedFontSeen[pf.sum] {
				cache.embedFontSeen[pf.sum] = true
				cache.embedFonts = append(cache.embedFonts, pf.font)
			}
		}
		cache.embedFontMu.Unlock()
	}
	return ep, nil
}

// ooxExtractPDFPageSceneCollect 并发安全地消费pdfgo.PageScene构建ooxExtractedPage并返回本页嵌入字体候选供主Goroutine按页序归集
// 入参: ctx 取消Context, pr PDF阅读器, page PDF页面, scene 页面场景树, semTree 文档语义树, cache 跨页直连缓存, options 转换选项
// 返回: *ooxExtractedPage 页面提取结果, []ooxPDFPageEmbedFont 本页发现的嵌入字体候选, error 提取或取消错误
func ooxExtractPDFPageSceneCollect(ctx context.Context, pr *pdfgo.Reader, page *pdfgo.Page, scene *pdfgo.PageScene, semTree *pdfgo.SemanticTree, cache *ooxPDFDirectCache, options ConvertOptions) (*ooxExtractedPage, []ooxPDFPageEmbedFont, error) {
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
	linksPt, pageComments, linkErr := ooxExtractPDFPageAnnotations(ctx, pr, page, pageMat)
	if linkErr != nil {
		return nil, nil, linkErr
	}
	matchLink := func(b gfxgo.Rect) string {
		for _, lk := range linksPt {
			if ooxBoxCenterInRect(b, lk.rect) {
				return lk.uri
			}
		}
		return ""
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
	var pageFonts []ooxPDFPageEmbedFont
	var localFontSeen map[[32]byte]bool
	order := 0
	collectEmbeddedFont := func(f *pdfgo.Font, fam string, bold, italic bool) {
		if !options.OOXExport.EmbedFonts || cache == nil || f == nil || len(f.Program) < 12 {
			return
		}
		tag := string(f.Program[:4])
		if tag != "\x00\x01\x00\x00" && tag != "OTTO" && tag != "true" {
			return
		}
		sum := sha256.Sum256(f.Program)
		if localFontSeen == nil {
			localFontSeen = make(map[[32]byte]bool, 8)
		}
		if localFontSeen[sum] {
			return
		}
		localFontSeen[sum] = true
		style := "regular"
		if bold && italic {
			style = "boldItalic"
		} else if bold {
			style = "bold"
		} else if italic {
			style = "italic"
		}
		pageFonts = append(pageFonts, ooxPDFPageEmbedFont{
			sum:  sum,
			font: ooxExportEmbeddedFont{family: fam, style: style, data: f.Program},
		})
	}
	intersectClips := func(clips []pdfgo.SceneClip) (gfxgo.Rect, bool, bool, string, map[string]float64, gfxgo.Path) {
		if len(clips) == 0 {
			return gfxgo.Rect{}, false, false, "", nil, gfxgo.Path{}
		}
		cur := pageRect
		hasClip := false
		presetGeom := ""
		var adjVals map[string]float64
		var nonRectPath gfxgo.Path
		for _, cl := range clips {
			gp, cb, ok := ooxPDFPathToGFX(cl.Path, pageMat)
			if !ok {
				return gfxgo.Rect{}, true, true, "", nil, gfxgo.Path{}
			}
			cur = cur.Intersect(cb)
			hasClip = true
			if cur.Empty() {
				return gfxgo.Rect{}, true, true, "", nil, gfxgo.Path{}
			}
			if cl.Geometry != pdfgo.PathGeometryRect {
				prName, isCust, isLn, _, _, _, cornerR := ooxClassifyGFXPath(gp, cb)
				if !isLn && !isCust && (prName == "roundRect" || prName == "ellipse") {
					presetGeom = prName
					if prName == "roundRect" && cornerR > 0 {
						adjVals = map[string]float64{"adj": cornerR}
					}
					nonRectPath = gfxgo.Path{}
				} else if isCust {
					nonRectPath = gp
					presetGeom = ""
					adjVals = nil
				}
			}
		}
		return cur, hasClip, false, presetGeom, adjVals, nonRectPath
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
				collectEmbeddedFont(mark.Font, fam, bold, italic)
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
						linkURI:       matchLink(segBounds),
						semHeading:    semMeta.heading,
						semList:       semMeta.isList,
						semListLevel:  semMeta.listLevel,
						artifactRole:  semMeta.artifactRole,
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
				clipRect, hasClip, emptyClip, presetGeom, adjVals, nonRectClip := intersectClips(node.Clips)
				if emptyClip {
					continue
				}
				origBounds := boundsPt
				var crop gfxgo.Rect
				visRect := boundsPt.Intersect(pageRect)
				if hasClip {
					visRect = visRect.Intersect(clipRect)
				}
				if visRect.Empty() || visRect.Width() < 0.5 || visRect.Height() < 0.5 {
					continue
				}
				if math.Abs(rotDeg) < 0.05 && !flipH && !flipV && nonRectClip.Empty() && (visRect.Min.X > boundsPt.Min.X+0.25 || visRect.Min.Y > boundsPt.Min.Y+0.25 || visRect.Max.X < boundsPt.Max.X-0.25 || visRect.Max.Y < boundsPt.Max.Y-0.25) {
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
				useCache := cache != nil && (ref.Number > 0 || resKey != "") && nonRectClip.Empty()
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
						if !hasMask && nonRectClip.Empty() && rawInfo.IsJPEG && rawInfo.ColorSpaceName != "DeviceCMYK" && (comp.Mode != CompressionLossy || !needsResize) {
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
						if !nonRectClip.Empty() && decoded != nil {
							if clippedBytes, clippedFmt, clippedRect, okC := ooxApplyClipMaskToImage(ctx, decoded, origBounds, nonRectClip, visRect, comp); okC {
								data, imgFmt, okImg = clippedBytes, clippedFmt, true
								boundsPt = clippedRect
								crop = gfxgo.Rect{}
							} else if err := ctx.Err(); err != nil {
								return failCache(err)
							}
						}
						if !okImg {
							preferJPEG := rawInfo.IsJPEG || rawInfo.IsJPX
							data, imgFmt, okImg = ooxEncodeExportImage(ctx, decoded, rawBytes, rawFmt, origBounds, comp, preferJPEG)
							if !okImg {
								if err := ctx.Err(); err != nil {
									return failCache(err)
								}
							}
						}
						if cacheOwner {
							cache.imagesMu.Lock()
							if okImg && len(data) > 0 {
								entry := ooxExportImageEntry{data: data, format: imgFmt, ok: true}
								cacheCall.entry = entry
								if cache.images == nil {
									cache.images = make(map[ooxPDFImageCacheKey]ooxExportImageEntry)
								}
								cache.images[cacheKey] = entry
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
					linkURI:      matchLink(boundsPt),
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
	if len(invisTexts) > 0 && !hasScanBgImage && len(texts) == 0 {
		texts = append(texts, invisTexts...)
	}
	texts = ooxDeduplicateShadowTexts(texts)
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
	ep := &ooxExtractedPage{
		width:       pageW,
		height:      pageH,
		tables:      builtSemTables,
		texts:       texts,
		paths:       paths,
		images:      images,
		comments:    pageComments,
		compression: options.Compression,
		fallbackDPI: options.FallbackRasterDPI,
		ooxExport:   options.OOXExport,
	}
	ep.darkPageBg = ooxDetectDarkPageBackground(ep)
	ooxDetectGridTables(ep)
	return ep, pageFonts, nil
}

// ooxPDFDocProperties 从PDF文档信息字典构造ooxgo标准文档属性
// 入参: pr PDF阅读器
// 返回: ooxgo.DocProperties 文档属性
func ooxPDFDocProperties(pr *pdfgo.Reader) ooxgo.DocProperties {
	props := ooxgo.DocProperties{Creator: ofdCreator}
	if pr == nil {
		return props
	}
	if info, err := pr.Info(); err == nil {
		props.Title = info.Title
		props.Subject = info.Subject
		props.Keywords = info.Keywords
		if info.Author != "" {
			props.Creator = info.Author
		}
	}
	return props
}

// ooxPDFDestTopPt 从PDF跳转目标参数计算目标页内距顶纵坐标（单位pt）
// 入参: pr PDF阅读器, page 目标PDF页面, dest 解析后的PDF目标
// 返回: float64 距页面顶部纵坐标pt, bool 是否解析出有效纵坐标
func ooxPDFDestTopPt(pr *pdfgo.Reader, page *pdfgo.Page, dest pdfgo.Destination) (float64, bool) {
	if pr == nil || page == nil || len(dest.Parameters) == 0 {
		return 0, false
	}
	var topObj pdfgo.Object
	switch dest.Mode {
	case pdfgo.Name("XYZ"):
		if len(dest.Parameters) >= 2 {
			topObj = dest.Parameters[1]
		}
	case pdfgo.Name("FitH"), pdfgo.Name("FitBH"):
		topObj = dest.Parameters[0]
	default:
		return 0, false
	}
	if topObj == nil {
		return 0, false
	}
	val, err := pr.Resolve(topObj)
	if err != nil {
		return 0, false
	}
	var topPDF float64
	switch v := val.(type) {
	case pdfgo.Real:
		topPDF = float64(v)
	case pdfgo.Integer:
		topPDF = float64(v)
	default:
		return 0, false
	}
	if !finite(topPDF) {
		return 0, false
	}
	crop := page.CropBox
	if crop.XMax-crop.XMin <= 0 || crop.YMax-crop.YMin <= 0 {
		crop = page.MediaBox
	}
	pageH := crop.YMax - crop.YMin
	if pageH <= 0 {
		return 0, false
	}
	return min(max(crop.YMax-topPDF, 0.0), pageH), true
}

// ooxPDFOutlineData 遍历PDF书签大纲构建规范化标题文本到层级（1至6）的映射及目标页书签列表
// 入参: ctx 取消Context, pr PDF阅读器, allPages 源页面切片, indices 选中页索引切片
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
func ooxDirectWriteOptions(props ooxgo.DocProperties, comp CompressionOptions, outPassword []byte) ([]ooxgo.WriteOption, func()) {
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

// convertPDFDirectToOOX 绕过OFD中转直接消费pdfgo.ExtractPageScene与ReadSemanticTree将PDF导出为DOCX、XLSX或PPTX
// 入参: ctx 取消Context, input PDF输入源, size 输入字节数, writer 输出流, format 目标Office格式, options 转换选项, password 解密口令, outPassword 输出加密口令, report 转换报告模板, progress 进度回调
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
	var resolvedOutPwd []byte
	if len(options.RendererOptions) > 0 {
		var tmp Renderer
		for _, opt := range options.RendererOptions {
			if opt != nil {
				opt(&tmp)
			}
		}
		defer clear(tmp.outputPassword)
		if options.OOXExport == (OOXExportOptions{}) && tmp.ooxExport != (OOXExportOptions{}) {
			options.OOXExport = cloneOOXExportOptions(tmp.ooxExport)
		}
		if options.Compression == (CompressionOptions{}) && tmp.compression != (CompressionOptions{}) {
			options.Compression = tmp.compression
		}
		if options.FallbackRasterDPI <= 0 && tmp.dpi > 0 {
			options.FallbackRasterDPI = tmp.dpi
		}
		if len(outPassword) == 0 && len(tmp.outputPassword) > 0 {
			resolvedOutPwd = slices.Clone(tmp.outputPassword)
			defer clear(resolvedOutPwd)
			outPassword = resolvedOutPwd
		}
	}
	if err := options.Compression.Validate(); err != nil {
		return report, err
	}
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
	pdfOpts := pdfgo.ReaderOptions{Password: password, PasswordUTF8: options.PasswordUTF8, Workers: conversionWorkers(ctx), CachePolicy: pdfgo.CacheStreaming}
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
	cache := &ooxPDFDirectCache{
		images:        make(map[ooxPDFImageCacheKey]ooxExportImageEntry),
		inflight:      make(map[ooxPDFImageCacheKey]*ooxPDFImageCacheCall),
		semParents:    ooxBuildSemParentIndex(semTree),
		embedFontSeen: make(map[[32]byte]bool),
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
	mergePageFonts := func(list []ooxPDFPageEmbedFont) {
		for _, pf := range list {
			if !cache.embedFontSeen[pf.sum] {
				cache.embedFontSeen[pf.sum] = true
				cache.embedFonts = append(cache.embedFonts, pf.font)
			}
		}
	}
	var outlineLevels map[string]int
	var bookmarks []ooxDocxBookmarkTarget
	if format == FormatDOCX {
		var oErr error
		outlineLevels, bookmarks, oErr = ooxPDFOutlineData(ctx, pr, allPages, indices)
		if oErr != nil {
			flushWarnings()
			return report, oErr
		}
	}
	streamPPTX := format == FormatPPTX && len(indices) >= ooxStreamPageThreshold
	streamXLSX := format == FormatXLSX && len(indices) >= ooxStreamPageThreshold
	streamDOCX := format == FormatDOCX && (options.OOXExport.LayoutMode == OOXLayoutExact || len(indices) >= ooxStreamPageThreshold)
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
		mergePageFonts(pageFonts)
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
		for pos, pIdx := range indices {
			if err := ctx.Err(); err != nil {
				abortStreams()
				flushWarnings()
				return report, err
			}
			pg := allPages[pIdx]
			sc, scErr := pr.ExtractPageScene(ctx, pg, sceneOpts)
			if scErr != nil {
				abortStreams()
				flushWarnings()
				return report, fmt.Errorf("extract PDF page %d scene: %w", pIdx+1, scErr)
			}
			ep, pageFonts, eErr := ooxExtractPDFPageSceneCollect(ctx, pr, pg, sc, semTree, cache, options)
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
					sc, scErr := reader.ExtractPageScene(runCtx, pg, sceneOpts)
					if scErr != nil {
						hasJob = false
						select {
						case results <- pdfOOXRes{pos: job.pos, pIdx: job.pIdx, err: fmt.Errorf("extract PDF page %d scene: %w", job.pIdx+1, scErr)}:
						case <-runCtx.Done():
						}
						cancel()
						continue
					}
					ep, pageFonts, eErr := ooxExtractPDFPageSceneCollect(runCtx, reader, pg, sc, semTree, cache, options)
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
	cache.inflight = nil
	var writeErr error
	switch {
	case streamPPTX:
		var embedFonts []ooxExportEmbeddedFont
		if options.OOXExport.EmbedFonts {
			embedFonts = cache.embedFonts
		}
		writeErr = pptxStream.Close(ctx, embedFonts)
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
		if writeErr == nil && options.OOXExport.EmbedFonts && len(cache.embedFonts) > 0 {
			for _, ef := range cache.embedFonts {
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
		writeErr = ooxWriteExtractedDOCXWithBookmarks(ctx, bufferedOut, extracted, props, outlineLevels, bookmarks, cache.embedFonts, options.OOXExport, writeOpts)
	case format == FormatPPTX:
		var embedFonts []ooxExportEmbeddedFont
		if options.OOXExport.EmbedFonts {
			embedFonts = cache.embedFonts
		}
		writeErr = ooxWriteExtractedPPTX(ctx, bufferedOut, extracted, props, embedFonts, writeOpts)
	case format == FormatXLSX:
		writeErr = ooxWriteExtractedXLSX(ctx, bufferedOut, extracted, nil, props, writeOpts)
	default:
		writeErr = fmt.Errorf("unsupported direct Office format %s", format)
	}
	if writeErr == nil && flushOut != nil {
		writeErr = flushOut()
	}
	flushWarnings()
	return report, writeErr
}
