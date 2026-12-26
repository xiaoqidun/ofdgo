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

package pdf

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sync"

	"github.com/xiaoqidun/pdfgo"
)

// maxMeshSubdividedTriangles 限制双三次网格渐变跨补片预细分总三角形预算上限，防止高曲率补片触发内存耗尽
const maxMeshSubdividedTriangles = 262144

// meshSampleGridPool 复用网格光栅化超采样缓冲，避免每个瓦片重复分配与清零整块网格
var meshSampleGridPool sync.Pool

// meshSubTriangle 保存预细分后的单个网格三角形及其包围盒与来源补片编号
type meshSubTriangle struct {
	v0, v1, v2             meshVertex
	minX, minY, maxX, maxY float64
	patchID                int
}

// meshSpatialIndex 为预细分三角形提供均匀网格空间索引，支持跨瓦片O(1)相交查询
type meshSpatialIndex struct {
	minX, minY float64
	invW, invH float64
	cols, rows int
	cells      [][]int
}

// MeshPrepared 保存变换后的网格补片、三角形及按DPI复用的预细分空间索引
type MeshPrepared struct {
	patches      []meshPreparedPatch
	triangles    []meshPreparedTriangle
	minX, minY   float64
	maxX, maxY   float64
	hasBounds    bool
	subMu        sync.Mutex
	subDPI       float64
	subReady     bool
	subTriangles []meshSubTriangle
	subIndex     *meshSpatialIndex
}

// meshPreparedPatch 保存单个变换后的双三次曲面控制点及包围盒
type meshPreparedPatch struct {
	points                 [4][4]pdfgo.Point
	minX, minY, maxX, maxY float64
	index                  int
}

// meshPreparedTriangle 保存单个变换后的直接三角形及包围盒
type meshPreparedTriangle struct {
	vertices               [3]meshVertex
	minX, minY, maxX, maxY float64
	patch                  int
}

// MeshRasterOptions 保存网格采样的坐标、精度及并行配置
// Matrix将PDF页面坐标转换为毫米，Origin为输出块的毫米原点
type MeshRasterOptions struct {
	Matrix        pdfgo.Matrix
	Origin        pdfgo.Point
	DPI           float64
	Width, Height int
	Workers       int
	SoftMask      bool
}

// meshVertex 保存局部毫米坐标及原曲面参数
type meshVertex struct {
	point pdfgo.Point
	u, v  float64
}

// meshSample 保存采样点参数，patch为一基编号，零表示未覆盖
type meshSample struct {
	u, v  float64
	patch int
}

// MeshEdge 按坐标及颜色分量匹配相邻三角形的共享边，不改变顶点顺序
// 入参: previous 前一三角形, current 当前三角形
// 返回: int OFD共享边标志，零表示独立三角形
func MeshEdge(previous, current pdfgo.MeshTriangle) int {
	if previous.Points[2] != current.Points[1] || !slices.Equal(previous.Colors[2], current.Colors[1]) {
		return 0
	}
	for _, index := range [2]int{1, 0} {
		if previous.Points[index] == current.Points[0] && slices.Equal(previous.Colors[index], current.Colors[0]) {
			return 2 - index
		}
	}
	return 0
}

// PrepareMesh 预处理网格控制点与包围盒，避免预先展开全部细分三角形
// 入参: ctx 取消上下文, mesh 原始曲面, matrix 页面变换
// 返回: *MeshPrepared 预处理网格, error 取消或坐标错误
func PrepareMesh(ctx context.Context, mesh *pdfgo.MeshGradient, matrix pdfgo.Matrix) (*MeshPrepared, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	matrix = matrix.Mul(mesh.Matrix)
	prepared := &MeshPrepared{
		patches:   make([]meshPreparedPatch, len(mesh.Patches)),
		triangles: make([]meshPreparedTriangle, len(mesh.Triangles)),
	}
	for index, patch := range mesh.Patches {
		if index%CompositeTileSize == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		var out meshPreparedPatch
		out.index = index
		minX, minY := math.Inf(1), math.Inf(1)
		maxX, maxY := math.Inf(-1), math.Inf(-1)
		for i := range patch.Points {
			for j := range patch.Points[i] {
				pt := matrix.Apply(patch.Points[i][j])
				if !finite(pt.X) || !finite(pt.Y) {
					return nil, fmt.Errorf("invalid mesh patch coordinates")
				}
				out.points[i][j] = pt
				if pt.X < minX {
					minX = pt.X
				}
				if pt.X > maxX {
					maxX = pt.X
				}
				if pt.Y < minY {
					minY = pt.Y
				}
				if pt.Y > maxY {
					maxY = pt.Y
				}
			}
		}
		out.minX, out.minY, out.maxX, out.maxY = minX, minY, maxX, maxY
		prepared.patches[index] = out
		if !prepared.hasBounds {
			prepared.minX, prepared.minY, prepared.maxX, prepared.maxY = minX, minY, maxX, maxY
			prepared.hasBounds = true
		} else {
			if minX < prepared.minX {
				prepared.minX = minX
			}
			if minY < prepared.minY {
				prepared.minY = minY
			}
			if maxX > prepared.maxX {
				prepared.maxX = maxX
			}
			if maxY > prepared.maxY {
				prepared.maxY = maxY
			}
		}
	}
	for index, triangle := range mesh.Triangles {
		if index%CompositeTileSize == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		p0, p1, p2 := matrix.Apply(triangle.Points[0]), matrix.Apply(triangle.Points[1]), matrix.Apply(triangle.Points[2])
		if !finite(p0.X) || !finite(p0.Y) || !finite(p1.X) || !finite(p1.Y) || !finite(p2.X) || !finite(p2.Y) {
			return nil, fmt.Errorf("invalid mesh triangle coordinates")
		}
		tMinX := math.Min(p0.X, math.Min(p1.X, p2.X))
		tMinY := math.Min(p0.Y, math.Min(p1.Y, p2.Y))
		tMaxX := math.Max(p0.X, math.Max(p1.X, p2.X))
		tMaxY := math.Max(p0.Y, math.Max(p1.Y, p2.Y))
		prepared.triangles[index] = meshPreparedTriangle{
			vertices: [3]meshVertex{{p0, 0, 0}, {p1, 1, 0}, {p2, 0, 1}},
			minX:     tMinX,
			minY:     tMinY,
			maxX:     tMaxX,
			maxY:     tMaxY,
			patch:    len(mesh.Patches) + index,
		}
		if !prepared.hasBounds {
			prepared.minX, prepared.minY, prepared.maxX, prepared.maxY = tMinX, tMinY, tMaxX, tMaxY
			prepared.hasBounds = true
		} else {
			if tMinX < prepared.minX {
				prepared.minX = tMinX
			}
			if tMinY < prepared.minY {
				prepared.minY = tMinY
			}
			if tMaxX > prepared.maxX {
				prepared.maxX = tMaxX
			}
			if tMaxY > prepared.maxY {
				prepared.maxY = tMaxY
			}
		}
	}
	return prepared, nil
}

// meshSplitCubic 将三次贝塞尔曲线按中点一分为二
// 入参: p0 起点, p1 第一控制点, p2 第二控制点, p3 终点
// 返回: [4]pdfgo.Point 左半段控制点, [4]pdfgo.Point 右半段控制点
func meshSplitCubic(p0, p1, p2, p3 pdfgo.Point) ([4]pdfgo.Point, [4]pdfgo.Point) {
	m01 := pdfgo.Point{X: (p0.X + p1.X) * 0.5, Y: (p0.Y + p1.Y) * 0.5}
	m12 := pdfgo.Point{X: (p1.X + p2.X) * 0.5, Y: (p1.Y + p2.Y) * 0.5}
	m23 := pdfgo.Point{X: (p2.X + p3.X) * 0.5, Y: (p2.Y + p3.Y) * 0.5}
	m012 := pdfgo.Point{X: (m01.X + m12.X) * 0.5, Y: (m01.Y + m12.Y) * 0.5}
	m123 := pdfgo.Point{X: (m12.X + m23.X) * 0.5, Y: (m12.Y + m23.Y) * 0.5}
	mid := pdfgo.Point{X: (m012.X + m123.X) * 0.5, Y: (m012.Y + m123.Y) * 0.5}
	return [4]pdfgo.Point{p0, m01, m012, mid}, [4]pdfgo.Point{mid, m123, m23, p3}
}

// meshSplitPatchU 将双三次曲面沿u中点切分为左右两片
// 入参: p 曲面控制点网格
// 返回: [4][4]pdfgo.Point 左半片控制点, [4][4]pdfgo.Point 右半片控制点
func meshSplitPatchU(p [4][4]pdfgo.Point) ([4][4]pdfgo.Point, [4][4]pdfgo.Point) {
	var left, right [4][4]pdfgo.Point
	for j := range 4 {
		l, r := meshSplitCubic(p[0][j], p[1][j], p[2][j], p[3][j])
		for i := range 4 {
			left[i][j], right[i][j] = l[i], r[i]
		}
	}
	return left, right
}

// meshSplitPatchV 将双三次曲面沿v中点切分为上下两片
// 入参: p 曲面控制点网格
// 返回: [4][4]pdfgo.Point 下半片控制点, [4][4]pdfgo.Point 上半片控制点
func meshSplitPatchV(p [4][4]pdfgo.Point) ([4][4]pdfgo.Point, [4][4]pdfgo.Point) {
	var bottom, top [4][4]pdfgo.Point
	for i := range 4 {
		bottom[i], top[i] = meshSplitCubic(p[i][0], p[i][1], p[i][2], p[i][3])
	}
	return bottom, top
}

// rasterMeshTriangle 使用增量重心坐标将单个三角形光栅化到超采样网格
// 入参: grid 超采样网格, w 网格宽度, h 网格高度, scale 毫米到子像素缩放比例, originX 瓦片毫米原点X, originY 瓦片毫米原点Y, v0 顶点0, v1 顶点1, v2 顶点2, patchID 补片一基编号
func rasterMeshTriangle(grid []meshSample, w, h int, scale, originX, originY float64, v0, v1, v2 meshVertex, patchID int) {
	ax, ay := (v0.point.X-originX)*scale, (v0.point.Y-originY)*scale
	bx, by := (v1.point.X-originX)*scale, (v1.point.Y-originY)*scale
	dx, dy := (v2.point.X-originX)*scale, (v2.point.Y-originY)*scale
	denominator := (by-dy)*(ax-dx) + (dx-bx)*(ay-dy)
	if denominator == 0 {
		return
	}
	minX := math.Min(ax, math.Min(bx, dx))
	maxX := math.Max(ax, math.Max(bx, dx))
	minY := math.Min(ay, math.Min(by, dy))
	maxY := math.Max(ay, math.Max(by, dy))
	if maxX < 0 || maxY < 0 || minX >= float64(w) || minY >= float64(h) {
		return
	}
	startX := int(math.Max(0, math.Floor(minX)))
	startY := int(math.Max(0, math.Floor(minY)))
	endX := int(math.Min(float64(w), math.Ceil(maxX)))
	endY := int(math.Min(float64(h), math.Ceil(maxY)))
	invDen := 1 / denominator
	dl0x := (by - dy) * invDen
	dl0y := (dx - bx) * invDen
	dl1x := (dy - ay) * invDen
	dl1y := (ax - dx) * invDen
	px0, py0 := float64(startX)+0.5-dx, float64(startY)+0.5-dy
	l0Row := dl0x*px0 + dl0y*py0
	l1Row := dl1x*px0 + dl1y*py0
	for y := startY; y < endY; y++ {
		l0, l1 := l0Row, l1Row
		rowOff := y * w
		for x := startX; x < endX; x++ {
			l2 := 1 - l0 - l1
			if l0 >= -1e-10 && l1 >= -1e-10 && l2 >= -1e-10 {
				u := l0*v0.u + l1*v1.u + l2*v2.u
				if u < 0 {
					u = 0
				} else if u > 1 {
					u = 1
				}
				v := l0*v0.v + l1*v1.v + l2*v2.v
				if v < 0 {
					v = 0
				} else if v > 1 {
					v = 1
				}
				current := &grid[rowOff+x]
				if patchID > current.patch || patchID == current.patch && (v > current.v || v == current.v && u > current.u) {
					*current = meshSample{u, v, patchID}
				}
			}
			l0 += dl0x
			l1 += dl1x
		}
		l0Row += dl0y
		l1Row += dl1y
	}
}

// meshExceedsFlatLimit 使用纯平方距离判别式判断a+b是否严格超过平直度阈值，彻底消除math.Sqrt
// 入参: a2 第一项平方, b2 第二项平方, limit2 阈值平方
// 返回: bool 是否需要继续细分
func meshExceedsFlatLimit(a2, b2, limit2 float64) bool {
	sum := a2 + b2
	if sum > limit2 {
		return true
	}
	if 2*sum <= limit2 {
		return false
	}
	rem := limit2 - sum
	return 4*a2*b2 > rem*rem
}

// acquireMeshGrid 从对象池借用并仅清零紧致尺寸的超采样网格切片
// 入参: count 所需采样点数量
// 返回: []meshSample 已清零切片
func acquireMeshGrid(count int) []meshSample {
	if count <= 0 {
		return nil
	}
	if v := meshSampleGridPool.Get(); v != nil {
		buf := *v.(*[]meshSample)
		if cap(buf) >= count {
			buf = buf[:count]
			clear(buf)
			return buf
		}
	}
	return make([]meshSample, count)
}

// releaseMeshGrid 将容量在合理上限内的超采样网格归还对象池
// 入参: grid 待归还网格切片
func releaseMeshGrid(grid []meshSample) {
	if cap(grid) == 0 || cap(grid) > 1<<20 {
		return
	}
	buf := grid[:0]
	meshSampleGridPool.Put(&buf)
}

// appendMeshSubTriangle 向预细分列表追加有效包围盒的网格三角形
// 入参: dst 目标三角形列表指针, v0 顶点0, v1 顶点1, v2 顶点2, patchID 补片一基编号
func appendMeshSubTriangle(dst *[]meshSubTriangle, v0, v1, v2 meshVertex, patchID int) {
	ax, ay := v0.point.X, v0.point.Y
	bx, by := v1.point.X, v1.point.Y
	cx, cy := v2.point.X, v2.point.Y
	if (by-cy)*(ax-cx)+(cx-bx)*(ay-cy) == 0 {
		return
	}
	minX := math.Min(ax, math.Min(bx, cx))
	maxX := math.Max(ax, math.Max(bx, cx))
	minY := math.Min(ay, math.Min(by, cy))
	maxY := math.Max(ay, math.Max(by, cy))
	*dst = append(*dst, meshSubTriangle{
		v0: v0, v1: v1, v2: v2,
		minX: minX, minY: minY, maxX: maxX, maxY: maxY,
		patchID: patchID,
	})
}

// subdivideMeshPatch 对单个双三次曲面按平方距离平坦度判别递归预细分并收集三角形，超预算后按当前层级输出叶子
// 入参: ctx 取消上下文, dst 目标三角形列表指针, flatLimit2 平直度阈值平方, subPxMM 子像素毫米尺寸, pts 曲面控制点, u0 起始u, u1 结束u, v0 起始v, v1 结束v, patchID 补片一基编号, depth 递归深度, triLimit 三角形总数预算上限, steps 步数计数
// 返回: error 取消错误
func subdivideMeshPatch(ctx context.Context, dst *[]meshSubTriangle, flatLimit2, subPxMM float64, pts [4][4]pdfgo.Point, u0, u1, v0, v1 float64, patchID, depth, triLimit int, steps *int) error {
	*steps++
	if *steps&1023 == 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	minX, minY := pts[0][0].X, pts[0][0].Y
	maxX, maxY := minX, minY
	for i := range 4 {
		for j := range 4 {
			pt := pts[i][j]
			if pt.X < minX {
				minX = pt.X
			} else if pt.X > maxX {
				maxX = pt.X
			}
			if pt.Y < minY {
				minY = pt.Y
			} else if pt.Y > maxY {
				maxY = pt.Y
			}
		}
	}
	var needU, needV bool
	if depth < 11 && len(*dst)+2 < triLimit && (maxX-minX > subPxMM || maxY-minY > subPxMM) {
		var duu2, dvv2, duv2 float64
		for i := range 4 {
			for j := range 4 {
				a := pts[i][j]
				if i < 2 {
					b, c := pts[i+1][j], pts[i+2][j]
					dx, dy := c.X-2*b.X+a.X, c.Y-2*b.Y+a.Y
					if d := dx*dx + dy*dy; d > duu2 {
						duu2 = d
					}
				}
				if j < 2 {
					b, c := pts[i][j+1], pts[i][j+2]
					dx, dy := c.X-2*b.X+a.X, c.Y-2*b.Y+a.Y
					if d := dx*dx + dy*dy; d > dvv2 {
						dvv2 = d
					}
				}
				if i < 3 && j < 3 {
					b, c, d := pts[i+1][j], pts[i][j+1], pts[i+1][j+1]
					dx, dy := d.X-b.X-c.X+a.X, d.Y-b.Y-c.Y+a.Y
					if v := dx*dx + dy*dy; v > duv2 {
						duv2 = v
					}
				}
			}
		}
		needU = meshExceedsFlatLimit(36*duu2, 81*duv2, flatLimit2)
		needV = meshExceedsFlatLimit(36*dvv2, 81*duv2, flatLimit2)
	}
	if !needU && !needV {
		p00 := meshVertex{pts[0][0], u0, v0}
		p10 := meshVertex{pts[3][0], u1, v0}
		p01 := meshVertex{pts[0][3], u0, v1}
		p11 := meshVertex{pts[3][3], u1, v1}
		appendMeshSubTriangle(dst, p00, p10, p01, patchID)
		appendMeshSubTriangle(dst, p10, p11, p01, patchID)
		return nil
	}
	if needU && needV {
		um, vm := (u0+u1)*0.5, (v0+v1)*0.5
		left, right := meshSplitPatchU(pts)
		lb, lt := meshSplitPatchV(left)
		rb, rt := meshSplitPatchV(right)
		if err := subdivideMeshPatch(ctx, dst, flatLimit2, subPxMM, lb, u0, um, v0, vm, patchID, depth+1, triLimit, steps); err != nil {
			return err
		}
		if err := subdivideMeshPatch(ctx, dst, flatLimit2, subPxMM, rb, um, u1, v0, vm, patchID, depth+1, triLimit, steps); err != nil {
			return err
		}
		if err := subdivideMeshPatch(ctx, dst, flatLimit2, subPxMM, lt, u0, um, vm, v1, patchID, depth+1, triLimit, steps); err != nil {
			return err
		}
		return subdivideMeshPatch(ctx, dst, flatLimit2, subPxMM, rt, um, u1, vm, v1, patchID, depth+1, triLimit, steps)
	}
	if needU {
		um := (u0 + u1) * 0.5
		left, right := meshSplitPatchU(pts)
		if err := subdivideMeshPatch(ctx, dst, flatLimit2, subPxMM, left, u0, um, v0, v1, patchID, depth+1, triLimit, steps); err != nil {
			return err
		}
		return subdivideMeshPatch(ctx, dst, flatLimit2, subPxMM, right, um, u1, v0, v1, patchID, depth+1, triLimit, steps)
	}
	vm := (v0 + v1) * 0.5
	bottom, top := meshSplitPatchV(pts)
	if err := subdivideMeshPatch(ctx, dst, flatLimit2, subPxMM, bottom, u0, u1, v0, vm, patchID, depth+1, triLimit, steps); err != nil {
		return err
	}
	return subdivideMeshPatch(ctx, dst, flatLimit2, subPxMM, top, u0, u1, vm, v1, patchID, depth+1, triLimit, steps)
}

// buildMeshSpatialIndex 为预细分三角形列表建立均匀网格空间索引以加速跨瓦片查询
// 入参: tris 预细分三角形列表, minX 总左界, minY 总下界, maxX 总右界, maxY 总上界
// 返回: *meshSpatialIndex 空间索引，三角形很少时返回nil
func buildMeshSpatialIndex(tris []meshSubTriangle, minX, minY, maxX, maxY float64) *meshSpatialIndex {
	if len(tris) < 32 {
		return nil
	}
	spanX, spanY := maxX-minX, maxY-minY
	if spanX <= 0 || spanY <= 0 {
		return nil
	}
	dim := min(64, max(4, int(math.Sqrt(float64(len(tris))/4))))
	cols, rows := dim, dim
	invW, invH := float64(cols)/spanX, float64(rows)/spanY
	idx := &meshSpatialIndex{
		minX: minX, minY: minY,
		invW: invW, invH: invH,
		cols: cols, rows: rows,
		cells: make([][]int, cols*rows),
	}
	for i := range tris {
		t := &tris[i]
		c0 := max(0, min(cols-1, int(math.Floor((t.minX-minX)*invW))))
		c1 := max(0, min(cols-1, int(math.Floor((t.maxX-minX)*invW))))
		r0 := max(0, min(rows-1, int(math.Floor((t.minY-minY)*invH))))
		r1 := max(0, min(rows-1, int(math.Floor((t.maxY-minY)*invH))))
		for r := r0; r <= r1; r++ {
			off := r * cols
			for c := c0; c <= c1; c++ {
				idx.cells[off+c] = append(idx.cells[off+c], i)
			}
		}
	}
	return idx
}

// meshLinearAffineSpace 判断网格源颜色空间到混合目标空间的转换是否严格线性仿射
// 入参: src 源颜色空间, dst 目标混合空间
// 返回: bool 转换是否严格线性仿射
func meshLinearAffineSpace(src, dst *pdfgo.ColorSpace) bool {
	if src == nil || dst == nil {
		return false
	}
	if src.Equal(dst) {
		return true
	}
	if src.Calibrated() || dst.Calibrated() {
		return false
	}
	return (src.Model == "DeviceRGB" || src.Model == "DeviceGray") && (dst.Model == "DeviceRGB" || dst.Model == "DeviceGray")
}

// meshLinearPatches 逐补片验证无着色函数、线性色彩空间且四角双线性交叉项为零
// 入参: mesh 网格着色对象, space 目标混合空间
// 返回: []bool 逐补片是否满足严格仿射线性均值快路
func meshLinearPatches(mesh *pdfgo.MeshGradient, space *pdfgo.ColorSpace) []bool {
	if mesh == nil || mesh.Bounds != nil || mesh.UsesFunction() || len(mesh.Patches) == 0 || !meshLinearAffineSpace(mesh.Space, space) {
		return nil
	}
	comp := mesh.Space.Components()
	if comp <= 0 {
		return nil
	}
	flags := make([]bool, len(mesh.Patches))
	anyLinear := false
	for i, patch := range mesh.Patches {
		c00, c01, c11, c10 := patch.Colors[0], patch.Colors[1], patch.Colors[2], patch.Colors[3]
		if len(c00) != comp || len(c01) != comp || len(c11) != comp || len(c10) != comp {
			continue
		}
		affine := true
		for k := range comp {
			if math.Abs(c00[k]-c10[k]-c01[k]+c11[k]) > 1e-12 {
				affine = false
				break
			}
		}
		if affine {
			flags[i] = true
			anyLinear = true
		}
	}
	if !anyLinear {
		return nil
	}
	return flags
}

// MeshRasterPrepared 对预处理网格按当前瓦片紧致包围盒查询预细分索引并池化采样
// 入参: ctx 取消上下文, mesh 原曲面, prepared 预处理网格, space 混合空间, converter 已准备的颜色转换, options 采样配置
// 返回: []ShadingPixel 颜色及覆盖, error 几何、颜色或取消错误
func MeshRasterPrepared(ctx context.Context, mesh *pdfgo.MeshGradient, prepared *MeshPrepared, space *pdfgo.ColorSpace, converter pdfgo.ColorConverter, options MeshRasterOptions) ([]ShadingPixel, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	const samples = 4
	pxMM := 25.4 / options.DPI
	tileMinX, tileMinY := options.Origin.X, options.Origin.Y
	tileMaxX, tileMaxY := tileMinX+float64(options.Width)*pxMM, tileMinY+float64(options.Height)*pxMM
	if !prepared.hasBounds || prepared.maxX < tileMinX || prepared.minX > tileMaxX || prepared.maxY < tileMinY || prepared.minY > tileMaxY {
		if mesh.Background == nil {
			return make([]ShadingPixel, options.Width*options.Height), nil
		}
		return sampleMeshGrid(ctx, mesh, nil, 0, 0, 0, 0, 0, float64(samples)/pxMM, samples, space, converter, options)
	}
	tris, idx, err := prepared.ensureSubdivided(ctx, options.DPI, samples)
	if err != nil {
		return nil, err
	}
	var hitTris []int
	bMinX, bMinY := math.Inf(1), math.Inf(1)
	bMaxX, bMaxY := math.Inf(-1), math.Inf(-1)
	collectTri := func(ti int) {
		t := &tris[ti]
		if t.maxX < tileMinX || t.minX > tileMaxX || t.maxY < tileMinY || t.minY > tileMaxY {
			return
		}
		hitTris = append(hitTris, ti)
		if t.minX < bMinX {
			bMinX = t.minX
		}
		if t.minY < bMinY {
			bMinY = t.minY
		}
		if t.maxX > bMaxX {
			bMaxX = t.maxX
		}
		if t.maxY > bMaxY {
			bMaxY = t.maxY
		}
	}
	if idx != nil {
		c0 := max(0, min(idx.cols-1, int(math.Floor((tileMinX-idx.minX)*idx.invW))))
		c1 := max(0, min(idx.cols-1, int(math.Floor((tileMaxX-idx.minX)*idx.invW))))
		r0 := max(0, min(idx.rows-1, int(math.Floor((tileMinY-idx.minY)*idx.invH))))
		r1 := max(0, min(idx.rows-1, int(math.Floor((tileMaxY-idx.minY)*idx.invH))))
		seen := make(map[int]struct{})
		for r := r0; r <= r1; r++ {
			off := r * idx.cols
			for c := c0; c <= c1; c++ {
				for _, ti := range idx.cells[off+c] {
					if _, dup := seen[ti]; dup {
						continue
					}
					seen[ti] = struct{}{}
					collectTri(ti)
				}
			}
		}
		if len(hitTris) > 1 {
			slices.Sort(hitTris)
		}
	} else {
		for ti := range tris {
			collectTri(ti)
		}
	}
	if len(hitTris) == 0 {
		if mesh.Background == nil {
			return make([]ShadingPixel, options.Width*options.Height), nil
		}
		return sampleMeshGrid(ctx, mesh, nil, 0, 0, 0, 0, 0, float64(samples)/pxMM, samples, space, converter, options)
	}
	pixX0 := max(0, int(math.Floor((bMinX-tileMinX)/pxMM)))
	pixY0 := max(0, int(math.Floor((bMinY-tileMinY)/pxMM)))
	pixX1 := min(options.Width, int(math.Ceil((bMaxX-tileMinX)/pxMM)))
	pixY1 := min(options.Height, int(math.Ceil((bMaxY-tileMinY)/pxMM)))
	if pixX1 <= pixX0 || pixY1 <= pixY0 {
		if mesh.Background == nil {
			return make([]ShadingPixel, options.Width*options.Height), nil
		}
		return sampleMeshGrid(ctx, mesh, nil, 0, 0, 0, 0, 0, float64(samples)/pxMM, samples, space, converter, options)
	}
	gw, gh := (pixX1-pixX0)*samples, (pixY1-pixY0)*samples
	grid := acquireMeshGrid(gw * gh)
	defer releaseMeshGrid(grid)
	scale := float64(samples) / pxMM
	subOriginX := tileMinX + float64(pixX0)*pxMM
	subOriginY := tileMinY + float64(pixY0)*pxMM
	for i, ti := range hitTris {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		t := &tris[ti]
		rasterMeshTriangle(grid, gw, gh, scale, subOriginX, subOriginY, t.v0, t.v1, t.v2, t.patchID)
	}
	return sampleMeshGrid(ctx, mesh, grid, gw, pixX0, pixY0, pixX1, pixY1, scale, samples, space, converter, options)
}

// sampleMeshGrid 对紧致超采样网格执行颜色插值、批量色空间转换、边界裁切与箱式下采样
// 入参: ctx 取消上下文, mesh 原曲面, grid 紧致超采样网格, gw 网格宽度, pixX0 紧致左像素, pixY0 紧致上像素, pixX1 紧致右像素, pixY1 紧致下像素, scale 毫米到子像素缩放比例, samples 单轴超采样倍数, space 混合空间, converter 已准备的颜色转换, options 采样配置
// 返回: []ShadingPixel 颜色及覆盖, error 几何、颜色或取消错误
func sampleMeshGrid(ctx context.Context, mesh *pdfgo.MeshGradient, grid []meshSample, gw, pixX0, pixY0, pixX1, pixY1 int, scale float64, samples int, space *pdfgo.ColorSpace, converter pdfgo.ColorConverter, options MeshRasterOptions) ([]ShadingPixel, error) {
	pixels := make([]ShadingPixel, options.Width*options.Height)
	var background [4]float64
	if mesh.Background != nil {
		var err error
		background, err = converter.Convert(mesh.Background[:mesh.Space.Components()])
		if err != nil {
			return nil, err
		}
	}
	var inverse pdfgo.Matrix
	if mesh.Bounds != nil {
		var ok bool
		inverse, ok = options.Matrix.Mul(mesh.Matrix).Inverse()
		if !ok {
			return nil, fmt.Errorf("singular mesh bounds transform")
		}
	}
	sameSpace := mesh.Space != nil && space != nil && mesh.Space.Equal(space)
	linearFlags := meshLinearPatches(mesh, space)
	srcComp := 0
	dstComp := 0
	useBatchConvert := false
	if !sameSpace && mesh.Space != nil && mesh.Space.Model != "Lab" {
		srcComp = converter.SourceComponents()
		dstComp = converter.DestinationComponents()
		useBatchConvert = srcComp > 0 && dstComp > 0
	}
	rowStartY, rowEndY := pixY0, pixY1
	colStartX, colEndX := pixX0, pixX1
	if mesh.Background != nil {
		rowStartY, rowEndY = 0, options.Height
		colStartX, colEndX = 0, options.Width
	}
	sampleRows := func(start, end int) error {
		colorants := PrepareShadingColorants(pdfgo.Paint{Mesh: mesh}, space, options.SoftMask)
		var sampler *pdfgo.MeshSampler
		if colorants == nil {
			sampler = mesh.NewSampler()
		}
		useFastPixel := linearFlags != nil && colorants == nil && samples == 4
		components := mesh.Space.Components()
		var batchSrc []float64
		var batchDst []float64
		var batchIdx []int
		var batchWeight []float64
		batchEnabled := useBatchConvert && colorants == nil
		if batchEnabled {
			capPixels := max(1, colEndX-colStartX)
			batchSrc = make([]float64, 0, capPixels*srcComp)
			batchDst = make([]float64, 0, capPixels*dstComp)
			batchIdx = make([]int, 0, capPixels)
			batchWeight = make([]float64, 0, capPixels)
		}
		flushBatch := func() error {
			if len(batchIdx) == 0 {
				return nil
			}
			n := len(batchIdx)
			if cap(batchDst) < n*dstComp {
				batchDst = make([]float64, n*dstComp)
			} else {
				batchDst = batchDst[:n*dstComp]
			}
			if err := converter.ConvertSlice(batchDst, batchSrc); err != nil {
				return err
			}
			for i, pIdx := range batchIdx {
				wt := batchWeight[i]
				off := i * dstComp
				px := &pixels[pIdx]
				for ch := range dstComp {
					px.Values[ch] += batchDst[off+ch] * wt
				}
				px.Shape += wt
			}
			batchSrc = batchSrc[:0]
			batchIdx = batchIdx[:0]
			batchWeight = batchWeight[:0]
			return nil
		}
		for py := start; py < end; py++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			inGridY := py >= pixY0 && py < pixY1
			y0 := (py - pixY0) * samples
			pixRowOff := py * options.Width
			for px := colStartX; px < colEndX; px++ {
				inGrid := inGridY && px >= pixX0 && px < pixX1
				if !inGrid {
					if mesh.Background == nil {
						continue
					}
					if mesh.Bounds == nil {
						pixels[pixRowOff+px] = ShadingPixel{Values: [4]float64{background[0] * 16, background[1] * 16, background[2] * 16, background[3] * 16}, Shape: 16}
						continue
					}
				}
				if useFastPixel && inGrid {
					x0 := (px - pixX0) * samples
					r0 := y0*gw + x0
					r1 := r0 + gw
					r2 := r1 + gw
					r3 := r2 + gw
					p0 := grid[r0].patch
					if p0 == 0 && mesh.Background == nil &&
						grid[r0+1].patch == 0 && grid[r0+2].patch == 0 && grid[r0+3].patch == 0 &&
						grid[r1].patch == 0 && grid[r1+1].patch == 0 && grid[r1+2].patch == 0 && grid[r1+3].patch == 0 &&
						grid[r2].patch == 0 && grid[r2+1].patch == 0 && grid[r2+2].patch == 0 && grid[r2+3].patch == 0 &&
						grid[r3].patch == 0 && grid[r3+1].patch == 0 && grid[r3+2].patch == 0 && grid[r3+3].patch == 0 {
						continue
					}
					if p0 > 0 && p0 <= len(linearFlags) && linearFlags[p0-1] &&
						grid[r0+1].patch == p0 && grid[r0+2].patch == p0 && grid[r0+3].patch == p0 &&
						grid[r1].patch == p0 && grid[r1+1].patch == p0 && grid[r1+2].patch == p0 && grid[r1+3].patch == p0 &&
						grid[r2].patch == p0 && grid[r2+1].patch == p0 && grid[r2+2].patch == p0 && grid[r2+3].patch == p0 &&
						grid[r3].patch == p0 && grid[r3+1].patch == p0 && grid[r3+2].patch == p0 && grid[r3+3].patch == p0 {
						uSum := grid[r0].u + grid[r0+1].u + grid[r0+2].u + grid[r0+3].u +
							grid[r1].u + grid[r1+1].u + grid[r1+2].u + grid[r1+3].u +
							grid[r2].u + grid[r2+1].u + grid[r2+2].u + grid[r2+3].u +
							grid[r3].u + grid[r3+1].u + grid[r3+2].u + grid[r3+3].u
						vSum := grid[r0].v + grid[r0+1].v + grid[r0+2].v + grid[r0+3].v +
							grid[r1].v + grid[r1+1].v + grid[r1+2].v + grid[r1+3].v +
							grid[r2].v + grid[r2+1].v + grid[r2+2].v + grid[r2+3].v +
							grid[r3].v + grid[r3+1].v + grid[r3+2].v + grid[r3+3].v
						values, err := sampler.ValuesAt(p0-1, uSum*0.0625, vSum*0.0625)
						if err != nil {
							return err
						}
						if sameSpace {
							pixels[pixRowOff+px] = ShadingPixel{Values: [4]float64{values[0] * 16, values[1] * 16, values[2] * 16, values[3] * 16}, Shape: 16}
						} else if batchEnabled {
							batchSrc = append(batchSrc, values[:srcComp]...)
							batchIdx = append(batchIdx, pixRowOff+px)
							batchWeight = append(batchWeight, 16)
						} else {
							values, err = converter.Convert(values[:components])
							if err != nil {
								return err
							}
							pixels[pixRowOff+px] = ShadingPixel{Values: [4]float64{values[0] * 16, values[1] * 16, values[2] * 16, values[3] * 16}, Shape: 16}
						}
						continue
					}
				}
				pixel := &pixels[pixRowOff+px]
				for syLocal := range samples {
					syAbs := py*samples + syLocal
					rowOff := (y0 + syLocal) * gw
					for sxLocal := range samples {
						sxAbs := px*samples + sxLocal
						if box := mesh.Bounds; box != nil {
							point := inverse.Apply(pdfgo.Point{X: options.Origin.X + (float64(sxAbs)+.5)/scale, Y: options.Origin.Y + (float64(syAbs)+.5)/scale})
							if point.X < box.XMin || point.X > box.XMax || point.Y < box.YMin || point.Y > box.YMax {
								continue
							}
						}
						var sample meshSample
						if inGrid {
							sample = grid[rowOff+(px-pixX0)*samples+sxLocal]
						}
						if sample.patch == 0 && mesh.Background == nil {
							continue
						}
						if sample.patch == 0 {
							for i, value := range background {
								pixel.Values[i] += value
							}
							pixel.Shape++
							continue
						}
						var values [4]float64
						var err error
						if colorants != nil {
							values, err = colorants.MeshAt(sample.patch-1, sample.u, sample.v)
						} else {
							values, err = sampler.ValuesAt(sample.patch-1, sample.u, sample.v)
						}
						if err != nil {
							return err
						}
						if sameSpace || colorants != nil {
							for i, value := range values {
								pixel.Values[i] += value
							}
							pixel.Shape++
						} else if batchEnabled {
							batchSrc = append(batchSrc, values[:srcComp]...)
							batchIdx = append(batchIdx, pixRowOff+px)
							batchWeight = append(batchWeight, 1)
						} else {
							values, err = converter.Convert(values[:components])
							if err != nil {
								return err
							}
							for i, value := range values {
								pixel.Values[i] += value
							}
							pixel.Shape++
						}
					}
				}
			}
			if batchEnabled {
				if err := flushBatch(); err != nil {
					return err
				}
			}
		}
		return ctx.Err()
	}
	activeRows := rowEndY - rowStartY
	workers := min(max(1, options.Workers), max(1, activeRows/32))
	if activeRows <= 0 {
		return pixels, nil
	}
	if workers == 1 {
		if err := sampleRows(rowStartY, rowEndY); err != nil {
			return nil, err
		}
	} else {
		var group sync.WaitGroup
		errs := make([]error, workers)
		for worker := range workers {
			s := rowStartY + worker*activeRows/workers
			e := rowStartY + (worker+1)*activeRows/workers
			group.Go(func() {
				errs[worker] = sampleRows(s, e)
			})
		}
		group.Wait()
		for _, err := range errs {
			if err != nil {
				return nil, err
			}
		}
	}
	invSamples2 := 1.0 / float64(samples*samples)
	for py := rowStartY; py < rowEndY; py++ {
		off := py * options.Width
		for px := colStartX; px < colEndX; px++ {
			pixel := &pixels[off+px]
			if pixel.Shape == 0 {
				continue
			}
			inv := 1.0 / pixel.Shape
			pixel.Values[0] *= inv
			pixel.Values[1] *= inv
			pixel.Values[2] *= inv
			pixel.Values[3] *= inv
			pixel.Shape *= invSamples2
		}
	}
	return pixels, nil
}

// ensureSubdivided 按目标DPI预细分网格一次并建立空间索引供所有瓦片并发复用
// 入参: ctx 取消上下文, dpi 光栅分辨率, samples 单轴超采样倍数
// 返回: []meshSubTriangle 预细分三角形列表, *meshSpatialIndex 空间索引, error 取消错误
func (p *MeshPrepared) ensureSubdivided(ctx context.Context, dpi float64, samples int) ([]meshSubTriangle, *meshSpatialIndex, error) {
	p.subMu.Lock()
	defer p.subMu.Unlock()
	if p.subReady && p.subDPI == dpi {
		return p.subTriangles, p.subIndex, nil
	}
	pxMM := 25.4 / dpi
	flatLimit := pxMM / 8.0
	flatLimit2 := flatLimit * flatLimit
	subPxMM := pxMM / float64(samples)
	initCap := min(len(p.patches)*8+len(p.triangles), maxMeshSubdividedTriangles)
	tris := make([]meshSubTriangle, 0, initCap)
	steps := 0
	for i := range p.patches {
		patch := &p.patches[i]
		remainingMin := (len(p.patches) - 1 - i) * 2
		triLimit := max(len(tris)+2, maxMeshSubdividedTriangles-remainingMin)
		if err := subdivideMeshPatch(ctx, &tris, flatLimit2, subPxMM, patch.points, 0, 1, 0, 1, patch.index+1, 0, triLimit, &steps); err != nil {
			return nil, nil, err
		}
	}
	for i := range p.triangles {
		if i%CompositeTileSize == 0 {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
		}
		t := &p.triangles[i]
		appendMeshSubTriangle(&tris, t.vertices[0], t.vertices[1], t.vertices[2], t.patch+1)
	}
	idx := buildMeshSpatialIndex(tris, p.minX, p.minY, p.maxX, p.maxY)
	p.subDPI = dpi
	p.subTriangles = tris
	p.subIndex = idx
	p.subReady = true
	return tris, idx, nil
}
