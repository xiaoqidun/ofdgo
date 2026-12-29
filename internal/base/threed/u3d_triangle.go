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

package threed

import (
	"fmt"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
)

// Tile光栅化尺寸与批处理刷新阈值常量
const (
	u3dTileSize                  = 32
	u3dBatchMaxTris              = 2048
	u3dBatchFlushArea            = 4 << 20
	u3dBatchMaxTransparentTris   = 256
	u3dBatchFlushTransparentArea = 512 << 10
	u3dTileMinArea               = 16384
)

// u3dTileBatchPool 复用Tile分桶与光栅化批处理缓冲，避免逐网格重复分配
var u3dTileBatchPool = sync.Pool{
	New: func() any {
		return &u3dTileBatch{}
	},
}

// u3dVertex 保存裁剪前后的相机坐标、未预乘颜色及纹理插值输入
type u3dVertex struct {
	point           u3dVector
	color           [4]float64
	texture         [8][3]float64
	textureMask     uint8
	opacityOverride bool
}

// u3dResolvedShader 保存按着色槽位预解析的样式与纹理组
type u3dResolvedShader struct {
	style    u3dRenderStyle
	textures *u3dTextureSet
	cacheGen uint32
}

// u3dShadingSlot 缓存单个网格着色槽位在本轮次中的解析结果
type u3dShadingSlot struct {
	passChecked bool
	active      bool
	resolved    bool
	items       []u3dResolvedShader
}

// u3dShadeCacheEntry 缓存网格顶点的最近一次光照着色结果，避免共享顶点重复着色
type u3dShadeCacheEntry struct {
	gen      uint32
	normal   uint32
	diffuse  uint32
	specular uint32
	front    bool
	color    [4]float64
}

// u3dRasterTriLayerUV 紧凑保存单个激活纹理层的基准坐标与重心差分
type u3dRasterTriLayerUV struct {
	layer uint8
	t0    [3]float64
	duv1  [3]float64
	duv2  [3]float64
}

// u3dRasterTri 保存预投影屏幕三角面参数供多核Tile分桶光栅化复用
type u3dRasterTri struct {
	x, y            [3]float64
	dx0, dy0        float64
	dx1, dy1        float64
	dx2, dy2        float64
	invDy0          float64
	invDy1          float64
	invDy2          float64
	tol0            float64
	tol1            float64
	tol2            float64
	invArea         float64
	r0, r1, r2      float64
	z0, dz1, dz2    float64
	c0              [4]float64
	dc1             [4]float64
	dc2             [4]float64
	leftInt         int
	rightInt        int
	topInt          int
	bottomInt       int
	order           uint64
	shader          U3DShader
	textures        *u3dTextureSet
	fog             *u3dPassFog
	uvStart         int32
	uvCount         uint8
	inc0            bool
	inc1            bool
	inc2            bool
	opacityOverride bool
}

// u3dWorkerFrag 保存工作协程在Tile光栅化期间收集的局部透明片元
type u3dWorkerFrag struct {
	pixel int
	frag  u3dFragment
}

// u3dWorkerFragQuota 管理工作协程在并行光栅化期间的透明片元原子预算租约
type u3dWorkerFragQuota struct {
	shared  *atomic.Int64
	workers int64
	local   int64
}

// u3dTileBatch 保存可池化复用的屏幕Tile分桶与多核光栅化临时切片
type u3dTileBatch struct {
	tris            []u3dRasterTri
	uvLayers        []u3dRasterTriLayerUV
	area            int64
	transparentTris int
	transparentArea int64
	tileCounts      []int32
	tileOffsets     []int32
	tileCursor      []int32
	tileIndices     []int32
	activeTiles     []int32
	workerFrags     [][]u3dWorkerFrag
}

// drawMesh 按实例复用顶点变换，着色列表按指定顺序绘制
// 入参: instance 场景实例, node 模型节点, mesh 网格, fog 雾效常量, passIndex 轮次索引
// 返回: error 几何、资源或取消错误
func (r *Renderer) drawMesh(instance u3dInstance, node *U3DNode, mesh *U3DMesh, fog *u3dPassFog, passIndex int) error {
	if r.mode >= U3DRenderBoundingBox && r.mode <= U3DRenderBoundingBoxOutline {
		return r.drawBounds(instance, node, mesh, fog, passIndex)
	}
	if r.opacity == 0 && len(r.sections) == 0 && r.mode == U3DRenderSolid {
		return r.ctx.Err()
	}
	shaded := r.mode.shaded() && !r.depthOnly
	var outline *u3dOutline
	if r.mode.silhouette() {
		if err := r.Reserve(1, 1024); err != nil {
			return err
		}
		outline = &u3dOutline{index: make(map[[2]u3dVector]int)}
		defer func() { r.remaining += 1024 + uint64(len(outline.edges))*1024 }()
	}
	if r.mode == U3DRenderShadedWireframe || r.mode == U3DRenderShadedVertices {
		if err := r.Reserve(1, 1024); err != nil {
			return err
		}
		r.primitives = make(map[u3dPrimitiveKey]struct{})
		defer func() {
			r.remaining += 1024 + uint64(len(r.primitives))*512 + uint64(len(r.texturedPrimitives))*1024
			r.primitives = nil
			r.texturedPrimitives = nil
		}()
	}
	normalCount := 0
	if shaded {
		normalCount = len(mesh.Normals)
	}
	count := uint64(len(mesh.Positions)) + uint64(normalCount)
	if err := r.Reserve(count, 24); err != nil {
		return err
	}
	defer func() { r.remaining += count * 24 }()
	camBytes := uint64(len(mesh.Positions)) * 25
	if camBytes > 0 {
		if err := r.Reserve(uint64(len(mesh.Positions)), 25); err != nil {
			return err
		}
		defer func() { r.remaining += camBytes }()
	}
	positions := make([]u3dVector, len(mesh.Positions))
	camPositions := make([]u3dVector, len(mesh.Positions))
	outcodes := make([]uint8, len(mesh.Positions))
	normals := make([]u3dVector, normalCount)
	inverse, invertible := instance.world.inverse()
	frustum := r.frustum
	clipFar := r.clipFar
	for i, p := range mesh.Positions {
		if i&1023 == 0 {
			if err := r.ctx.Err(); err != nil {
				return err
			}
		}
		wp := instance.world.point(u3dVector{float64(p[0]), float64(p[1]), float64(p[2])})
		if !finite(wp[0]) || !finite(wp[1]) || !finite(wp[2]) {
			return fmt.Errorf("invalid U3D transformed position")
		}
		positions[i] = wp
		cp := r.toCamera.point(wp)
		camPositions[i] = cp
		if !finite(cp[0]) || !finite(cp[1]) || !finite(cp[2]) {
			outcodes[i] = 0x80
			continue
		}
		var code uint8
		for pi := range 6 {
			if pi == 1 && !clipFar {
				continue
			}
			plane := frustum[pi]
			d := plane[0]*cp[0] + plane[1]*cp[1] + plane[2]*cp[2] + plane[3]
			if !finite(d) {
				code |= 0x40
			} else if d < 0 {
				code |= 1 << pi
			}
		}
		outcodes[i] = code
	}
	for i, n := range mesh.Normals[:normalCount] {
		if i&1023 == 0 {
			if err := r.ctx.Err(); err != nil {
				return err
			}
		}
		if !finite(float64(n[0])) || !finite(float64(n[1])) || !finite(float64(n[2])) {
			return fmt.Errorf("invalid U3D normal")
		}
		if invertible {
			normals[i] = inverse.normal(u3dVector{float64(n[0]), float64(n[1]), float64(n[2])})
		}
	}
	if err := r.drawPrimitives(instance, node, mesh, positions, camPositions, outcodes, normals, fog, passIndex); err != nil {
		return err
	}
	slots := make([]u3dShadingSlot, len(mesh.Shadings))
	passMask := uint32(1) << passIndex
	visibility := instance.modelVisibility(node)
	fastSurfaceMode := len(r.sections) == 0 && (r.depthOnly || r.mode == U3DRenderSolid || r.mode.silhouette())
	cullFrustum := outline == nil && len(r.sections) == 0
	defaultNames := []string{""}
	var shadeCache []u3dShadeCacheEntry
	if shaded && !mesh.ExcludeNormals && invertible && len(mesh.Positions) > 0 && len(mesh.Faces) >= 4 {
		if r.Reserve(uint64(len(mesh.Positions)), 56) == nil {
			shadeCache = make([]u3dShadeCacheEntry, len(mesh.Positions))
			defer func() { r.remaining += uint64(len(mesh.Positions)) * 56 }()
		}
	}
	var nextCacheGen uint32
	var batch *u3dTileBatch
	if fastSurfaceMode && runtime.GOMAXPROCS(0) > 1 && r.output.Rect.Dx()*r.output.Rect.Dy() >= u3dTileMinArea {
		batch = u3dTileBatchPool.Get().(*u3dTileBatch)
		batch.tris = batch.tris[:0]
		batch.uvLayers = batch.uvLayers[:0]
		batch.area = 0
		batch.transparentTris = 0
		batch.transparentArea = 0
		defer func() {
			clear(batch.tris)
			batch.tris = batch.tris[:0]
			batch.uvLayers = batch.uvLayers[:0]
			batch.area = 0
			batch.transparentTris = 0
			batch.transparentArea = 0
			batch.workerFrags = batch.workerFrags[:cap(batch.workerFrags)]
			for i := range batch.workerFrags {
				if cap(batch.workerFrags[i]) > 16384 {
					batch.workerFrags[i] = nil
				} else {
					batch.workerFrags[i] = batch.workerFrags[i][:0]
				}
			}
			if cap(batch.tris) <= u3dBatchMaxTris*2 && cap(batch.uvLayers) <= u3dBatchMaxTris*4 && cap(batch.tileIndices) <= 65536 {
				u3dTileBatchPool.Put(batch)
			}
		}()
	}
	for index, face := range mesh.Faces {
		if index&127 == 0 {
			if err := r.ctx.Err(); err != nil {
				return err
			}
		}
		if uint64(face.Shading) >= uint64(len(mesh.Shadings)) {
			return fmt.Errorf("invalid U3D render shading index")
		}
		shading := mesh.Shadings[face.Shading]
		if shading.Attributes > 3 || len(shading.TextureDimensions) > 8 {
			return fmt.Errorf("invalid U3D render shading")
		}
		var world [3]u3dVector
		var vertices [3]u3dVertex
		var codes [3]uint8
		for i, corner := range face.Corners {
			if uint64(corner.Position) >= uint64(len(positions)) || shaded && (!mesh.ExcludeNormals && uint64(corner.Normal) >= uint64(len(normals)) || shading.Attributes&1 != 0 && uint64(corner.Diffuse) >= uint64(len(mesh.Diffuse)) || shading.Attributes&2 != 0 && uint64(corner.Specular) >= uint64(len(mesh.Specular))) {
				return fmt.Errorf("invalid U3D render corner index")
			}
			codes[i] = outcodes[corner.Position]
			if codes[i]&0x80 != 0 {
				return fmt.Errorf("invalid U3D camera position")
			}
			world[i] = positions[corner.Position]
			vertices[i].point = camPositions[corner.Position]
		}
		p0, p1, p2 := vertices[0].point, vertices[1].point, vertices[2].point
		var facing float64
		if r.camera.Perspective {
			facing = p0[0]*(p1[1]*p2[2]-p1[2]*p2[1]) + p0[1]*(p1[2]*p2[0]-p1[0]*p2[2]) + p0[2]*(p1[0]*p2[1]-p1[1]*p2[0])
			if !finite(facing) || facing == 0 {
				facing = p0.unit().dot(p1.unit().cross(p2.unit()))
			}
		} else {
			facing = (p1[0]-p0[0])*(p2[1]-p0[1]) - (p1[1]-p0[1])*(p2[0]-p0[0])
		}
		if !finite(facing) {
			return fmt.Errorf("invalid U3D face orientation")
		}
		front := facing < 0
		surfaceVisible := facing != 0 && (front && visibility&1 != 0 || !front && visibility&2 != 0)
		if r.mode == U3DRenderHiddenWireframe && !front || (r.mode == U3DRenderSolid || r.mode == U3DRenderSolidWireframe || r.depthOnly) && !surfaceVisible {
			continue
		}
		orCode := codes[0] | codes[1] | codes[2]
		if cullFrustum && orCode&0x40 == 0 && (codes[0]&codes[1]&codes[2]&0x3f) != 0 {
			continue
		}
		slot := &slots[face.Shading]
		shaderNames := defaultNames
		if uint64(face.Shading) < uint64(len(node.Shaders)) {
			shaderNames = node.Shaders[face.Shading]
		}
		if outline != nil {
			if !slot.passChecked {
				for si, name := range shaderNames {
					if si&127 == 0 {
						if err := r.ctx.Err(); err != nil {
							return err
						}
					}
					if r.shaderPass(name)&passMask != 0 {
						slot.active = true
						break
					}
				}
				slot.passChecked = true
			}
			if slot.active {
				if err := r.outlineFace(outline, world, vertices, front, surfaceVisible); err != nil {
					return err
				}
			}
			if !surfaceVisible {
				continue
			}
		}
		if !slot.resolved {
			slot.items = make([]u3dResolvedShader, 0, len(shaderNames))
			for shaderIndex, name := range shaderNames {
				if shaderIndex&127 == 0 {
					if err := r.ctx.Err(); err != nil {
						return err
					}
				}
				style := u3dRenderStyle{shader: U3DShader{Blend: 0x606, RenderPass: r.shaderPass(name)}}
				var err error
				if shaded {
					style, err = r.style(name)
					if err != nil {
						return err
					}
				}
				if style.shader.RenderPass&passMask == 0 {
					continue
				}
				if instance.opacity >= 0 || r.opacity >= 0 {
					style.shader.Blend = 0x606
				}
				textures, err := r.shaderTextures(style.shader)
				if err != nil {
					return err
				}
				nextCacheGen++
				slot.items = append(slot.items, u3dResolvedShader{style: style, textures: textures, cacheGen: nextCacheGen})
			}
			slot.resolved = true
		}
		if len(slot.items) == 0 {
			continue
		}
		var faceNormal u3dVector
		if shaded && (mesh.ExcludeNormals || !invertible) {
			faceNormal = u3dTriangleNormal(world)
		}
		for itemIndex := range slot.items {
			if itemIndex&127 == 0 && itemIndex > 0 {
				if err := r.ctx.Err(); err != nil {
					return err
				}
			}
			item := &slot.items[itemIndex]
			style, textures := item.style, item.textures
			curGen := item.cacheGen
			hasDiffAttr := shading.Attributes&1 != 0
			hasSpecAttr := shading.Attributes&2 != 0
			for i, corner := range face.Corners {
				normal := faceNormal
				if shaded && !mesh.ExcludeNormals && invertible {
					normal = normals[corner.Normal]
				}
				if !front {
					normal[0], normal[1], normal[2] = -normal[0], -normal[1], -normal[2]
				}
				if err := textures.coordinates(&vertices[i], mesh, shading, corner, normal); err != nil {
					return err
				}
				if !shaded {
					vertices[i].color = [4]float64{r.auxiliaryColor[0], r.auxiliaryColor[1], r.auxiliaryColor[2], 1}
					if r.mode == U3DRenderIllustration {
						alpha := 1.0
						if instance.opacity >= 0 {
							alpha = instance.opacity
						}
						if r.opacity >= 0 {
							alpha *= r.opacity
						}
						vertices[i].color = [4]float64{r.faceColor[0], r.faceColor[1], r.faceColor[2], alpha}
					}
					continue
				}
				if shadeCache != nil {
					var diffIdx, specIdx uint32
					if hasDiffAttr {
						diffIdx = corner.Diffuse
					}
					if hasSpecAttr {
						specIdx = corner.Specular
					}
					entry := &shadeCache[corner.Position]
					if entry.gen == curGen && entry.normal == corner.Normal && entry.diffuse == diffIdx && entry.specular == specIdx && entry.front == front {
						vertices[i].color = entry.color
						vertices[i].opacityOverride = instance.opacity >= 0
						continue
					}
					var diffuse, specular *[4]float32
					if hasDiffAttr {
						diffuse = &mesh.Diffuse[diffIdx]
					}
					if hasSpecAttr {
						specular = &mesh.Specular[specIdx]
					}
					col, err := r.shade(world[i], normal, style, diffuse, specular)
					if err != nil {
						return err
					}
					if instance.opacity >= 0 {
						col[3] = instance.opacity
						vertices[i].opacityOverride = true
					} else {
						vertices[i].opacityOverride = false
					}
					if r.opacity >= 0 && textures == nil {
						col[3] *= r.opacity
					}
					vertices[i].color = col
					*entry = u3dShadeCacheEntry{
						gen:      curGen,
						normal:   corner.Normal,
						diffuse:  diffIdx,
						specular: specIdx,
						front:    front,
						color:    col,
					}
					continue
				}
				var diffuse, specular *[4]float32
				if hasDiffAttr {
					diffuse = &mesh.Diffuse[corner.Diffuse]
				}
				if hasSpecAttr {
					specular = &mesh.Specular[corner.Specular]
				}
				var err error
				vertices[i].color, err = r.shade(world[i], normal, style, diffuse, specular)
				if err != nil {
					return err
				}
				if instance.opacity >= 0 {
					vertices[i].color[3] = instance.opacity
					vertices[i].opacityOverride = true
				} else {
					vertices[i].opacityOverride = false
				}
				if r.opacity >= 0 && textures == nil {
					vertices[i].color[3] *= r.opacity
				}
			}
			r.order++
			if fastSurfaceMode && orCode&0x7f == 0 {
				if textures == nil && style.shader.Blend == 0x606 && vertices[0].color[3] == 0 && vertices[1].color[3] == 0 && vertices[2].color[3] == 0 {
					if err := r.ctx.Err(); err != nil {
						return err
					}
					continue
				}
				if batch != nil {
					if err := r.enqueueRasterTriangle(batch, vertices, style.shader, textures, fog); err != nil {
						return err
					}
					continue
				}
				if err := r.rasterTriangle(vertices, style.shader, textures, fog); err != nil {
					return err
				}
				continue
			}
			if batch != nil {
				if err := r.flushRasterBatch(batch); err != nil {
					return err
				}
			}
			if err := r.modeTriangle(vertices, style.shader, textures, fog); err != nil {
				return err
			}
		}
	}
	if batch != nil {
		if err := r.flushRasterBatch(batch); err != nil {
			return err
		}
	}
	if outline != nil {
		return r.drawOutline(outline, fog)
	}
	return nil
}

// clipTriangle 在透视除法前裁剪六个视锥面，完全可见或完全不可见时跳过多边形缓存分配
// 入参: triangle 三角面, shader 着色器, textures 预解析纹理组, fog 雾效常量
// 返回: error 数值、资源或取消错误
func (r *Renderer) clipTriangle(triangle [3]u3dVertex, shader U3DShader, textures *u3dTextureSet, fog *u3dPassFog) error {
	if textures == nil && shader.Blend == 0x606 && triangle[0].color[3] == 0 && triangle[1].color[3] == 0 && triangle[2].color[3] == 0 {
		return r.ctx.Err()
	}
	var codes [3]uint8
	for i := range 3 {
		p := triangle[i].point
		var code uint8
		for planeIndex := range 6 {
			if planeIndex == 1 && !r.clipFar {
				continue
			}
			plane := r.frustum[planeIndex]
			d := plane[0]*p[0] + plane[1]*p[1] + plane[2]*p[2] + plane[3]
			if !finite(d) {
				return fmt.Errorf("invalid U3D clip distance")
			}
			if d < 0 {
				code |= 1 << planeIndex
			}
		}
		codes[i] = code
	}
	if codes[0]&codes[1]&codes[2] != 0 {
		return nil
	}
	if codes[0]|codes[1]|codes[2] == 0 {
		return r.rasterTriangle(triangle, shader, textures, fog)
	}
	return r.clipTrianglePolygon(triangle, codes[0]|codes[1]|codes[2], shader, textures, fog)
}

// clipTrianglePolygon 对跨越视锥平面的三角面执行Sutherland-Hodgman多边形裁剪
// 入参: triangle 三角面, clipMask 待裁剪平面位图, shader 着色器, textures 预解析纹理组, fog 雾效常量
// 返回: error 数值、资源或取消错误
func (r *Renderer) clipTrianglePolygon(triangle [3]u3dVertex, clipMask uint8, shader U3DShader, textures *u3dTextureSet, fog *u3dPassFog) error {
	var storage [2][12]u3dVertex
	copy(storage[0][:], triangle[:])
	size, current := 3, 0
	for planeIndex, plane := range r.frustum {
		if planeIndex == 1 && !r.clipFar || clipMask&(1<<planeIndex) == 0 {
			continue
		}
		output, next := 0, 1-current
		previous := storage[current][size-1]
		previousDistance := plane[0]*previous.point[0] + plane[1]*previous.point[1] + plane[2]*previous.point[2] + plane[3]
		for _, vertex := range storage[current][:size] {
			d := plane[0]*vertex.point[0] + plane[1]*vertex.point[1] + plane[2]*vertex.point[2] + plane[3]
			if !finite(d) || !finite(previousDistance) {
				return fmt.Errorf("invalid U3D clip distance")
			}
			if (d >= 0) != (previousDistance >= 0) {
				t := u3dClipFraction(previousDistance, d)
				intersection := u3dInterpolate(previous, vertex, t)
				if output == len(storage[next]) {
					return fmt.Errorf("invalid U3D clipped polygon")
				}
				storage[next][output] = intersection
				output++
			}
			if d >= 0 {
				if output == len(storage[next]) {
					return fmt.Errorf("invalid U3D clipped polygon")
				}
				storage[next][output] = vertex
				output++
			}
			previous, previousDistance = vertex, d
		}
		if output < 3 {
			return nil
		}
		current, size = next, output
	}
	for i := 1; i+1 < size; i++ {
		if err := r.rasterTriangle([3]u3dVertex{storage[current][0], storage[current][i], storage[current][i+1]}, shader, textures, fog); err != nil {
			return err
		}
	}
	return nil
}

// prepareRasterTriangle 将已裁剪三角面投影并预计算光栅化屏幕边方程与重心常数
// 入参: triangle 已裁剪三角面, shader 着色器, textures 预解析纹理组, fog 雾效常量, dstTri 输出三角面, uvBuf 紧凑纹理层输出切片指针
// 返回: bool 三角面是否在视口内可见, error 投影或数值错误
func (r *Renderer) prepareRasterTriangle(triangle [3]u3dVertex, shader U3DShader, textures *u3dTextureSet, fog *u3dPassFog, dstTri *u3dRasterTri, uvBuf *[]u3dRasterTriLayerUV) (bool, error) {
	var x, y, reciprocal [3]float64
	cx, cy := r.projCenterX, r.projCenterY
	scaleX, scaleY := r.camera.ScaleX, r.camera.ScaleY
	perspective := r.camera.Perspective
	for i := range 3 {
		v := triangle[i]
		reciprocal[i] = 1
		if perspective {
			if !finite(v.point[2]) || v.point[2] <= 0 {
				return false, fmt.Errorf("invalid U3D projected point")
			}
			reciprocal[i] = 1 / v.point[2]
		}
		x[i] = cx + v.point[0]*scaleX*reciprocal[i]
		y[i] = cy - v.point[1]*scaleY*reciprocal[i]
		if !finite(x[i]) || !finite(y[i]) || !finite(reciprocal[i]) {
			return false, fmt.Errorf("invalid U3D projected point")
		}
	}
	area := (x[1]-x[0])*(y[2]-y[0]) - (y[1]-y[0])*(x[2]-x[0])
	if !finite(area) {
		return false, fmt.Errorf("invalid U3D projected area")
	}
	if area == 0 {
		return false, nil
	}
	if area < 0 {
		triangle[1], triangle[2] = triangle[2], triangle[1]
		x[1], x[2] = x[2], x[1]
		y[1], y[2] = y[2], y[1]
		reciprocal[1], reciprocal[2] = reciprocal[2], reciprocal[1]
		area = -area
	}
	invArea := 1 / area
	if !finite(invArea) {
		return false, fmt.Errorf("invalid U3D barycentric coordinates")
	}
	width, height := r.output.Rect.Dx(), r.output.Rect.Dy()
	left := max(0, math.Ceil(min(x[0], x[1], x[2])-.5))
	right := min(float64(width-1), math.Floor(max(x[0], x[1], x[2])-.5))
	top := max(0, math.Ceil(min(y[0], y[1], y[2])-.5))
	bottom := min(float64(height-1), math.Floor(max(y[0], y[1], y[2])-.5))
	if left > right || top > bottom {
		return false, nil
	}
	dx0, dy0 := x[1]-x[0], y[1]-y[0]
	dx1, dy1 := x[2]-x[1], y[2]-y[1]
	dx2, dy2 := x[0]-x[2], y[0]-y[2]
	var invDy0, invDy1, invDy2 float64
	if dy0 != 0 {
		invDy0 = 1 / dy0
	}
	if dy1 != 0 {
		invDy1 = 1 / dy1
	}
	if dy2 != 0 {
		invDy2 = 1 / dy2
	}
	c0 := triangle[0].color
	z0 := triangle[0].point[2]
	uvStart := int32(0)
	uvCount := uint8(0)
	if textures != nil && uvBuf != nil {
		uvStart = int32(len(*uvBuf))
		for layer := range 8 {
			if textures.mask&(1<<layer) == 0 {
				continue
			}
			t0, t1, t2 := triangle[0].texture[layer], triangle[1].texture[layer], triangle[2].texture[layer]
			*uvBuf = append(*uvBuf, u3dRasterTriLayerUV{
				layer: uint8(layer),
				t0:    t0,
				duv1:  [3]float64{t1[0] - t0[0], t1[1] - t0[1], t1[2] - t0[2]},
				duv2:  [3]float64{t2[0] - t0[0], t2[1] - t0[1], t2[2] - t0[2]},
			})
			uvCount++
		}
	}
	*dstTri = u3dRasterTri{
		x:               x,
		y:               y,
		dx0:             dx0,
		dy0:             dy0,
		dx1:             dx1,
		dy1:             dy1,
		dx2:             dx2,
		dy2:             dy2,
		invDy0:          invDy0,
		invDy1:          invDy1,
		invDy2:          invDy2,
		tol0:            1e-9 * max(1, math.Abs(dy0), math.Abs(dx0)),
		tol1:            1e-9 * max(1, math.Abs(dy1), math.Abs(dx1)),
		tol2:            1e-9 * max(1, math.Abs(dy2), math.Abs(dx2)),
		invArea:         invArea,
		r0:              reciprocal[0] * invArea,
		r1:              reciprocal[1] * invArea,
		r2:              reciprocal[2] * invArea,
		z0:              z0,
		dz1:             triangle[1].point[2] - z0,
		dz2:             triangle[2].point[2] - z0,
		c0:              c0,
		dc1:             [4]float64{triangle[1].color[0] - c0[0], triangle[1].color[1] - c0[1], triangle[1].color[2] - c0[2], triangle[1].color[3] - c0[3]},
		dc2:             [4]float64{triangle[2].color[0] - c0[0], triangle[2].color[1] - c0[1], triangle[2].color[2] - c0[2], triangle[2].color[3] - c0[3]},
		leftInt:         int(left),
		rightInt:        int(right),
		topInt:          int(top),
		bottomInt:       int(bottom),
		order:           r.order,
		shader:          shader,
		textures:        textures,
		fog:             fog,
		uvStart:         uvStart,
		uvCount:         uvCount,
		inc0:            y[1] < y[0] || y[1] == y[0] && x[1] > x[0],
		inc1:            y[2] < y[1] || y[2] == y[1] && x[2] > x[1],
		inc2:            y[0] < y[2] || y[0] == y[2] && x[0] > x[2],
		opacityOverride: triangle[0].opacityOverride,
	}
	return true, nil
}

// enqueueRasterTriangle 将预投影三角面加入Tile批处理队列，满批或面积达阈值时并行写出
// 入参: batch 池化批处理容器, triangle 已裁剪三角面, shader 着色器, textures 预解析纹理组, fog 雾效常量
// 返回: error 投影、数值、预算或取消错误
func (r *Renderer) enqueueRasterTriangle(batch *u3dTileBatch, triangle [3]u3dVertex, shader U3DShader, textures *u3dTextureSet, fog *u3dPassFog) error {
	var tri u3dRasterTri
	visible, err := r.prepareRasterTriangle(triangle, shader, textures, fog, &tri, &batch.uvLayers)
	if err != nil || !visible {
		return err
	}
	triArea := int64(tri.rightInt-tri.leftInt+1) * int64(tri.bottomInt-tri.topInt+1)
	batch.tris = append(batch.tris, tri)
	batch.area += triArea
	opaque := r.depthOnly || (textures == nil && ((shader.Blend == 0x606 && triangle[0].color[3] == 1 && triangle[1].color[3] == 1 && triangle[2].color[3] == 1) || (shader.Blend == 0x607 && triangle[0].color[3] == 0 && triangle[1].color[3] == 0 && triangle[2].color[3] == 0)))
	if !opaque {
		batch.transparentTris++
		batch.transparentArea += triArea
	}
	if len(batch.tris) >= u3dBatchMaxTris || batch.area >= u3dBatchFlushArea || batch.transparentTris >= u3dBatchMaxTransparentTris || batch.transparentArea >= u3dBatchFlushTransparentArea {
		return r.flushRasterBatch(batch)
	}
	return nil
}

// flushRasterBatch 按32x32屏幕Tile分桶并多核并行光栅化当前三角面批次，保持每像素绘制顺序与单线程完全一致
// 入参: batch 池化批处理容器
// 返回: error 光栅化、预算或取消错误
func (r *Renderer) flushRasterBatch(batch *u3dTileBatch) error {
	nTris := len(batch.tris)
	if nTris == 0 {
		return nil
	}
	tris := batch.tris
	uvs := batch.uvLayers
	totalArea := batch.area
	defer func() {
		clear(batch.tris)
		batch.tris = batch.tris[:0]
		batch.uvLayers = batch.uvLayers[:0]
		batch.area = 0
		batch.transparentTris = 0
		batch.transparentArea = 0
	}()
	if totalArea < u3dTileMinArea && nTris < 32 {
		for i := range tris {
			tri := &tris[i]
			var layers []u3dRasterTriLayerUV
			if tri.uvCount > 0 {
				layers = uvs[tri.uvStart : tri.uvStart+int32(tri.uvCount)]
			}
			if err := r.rasterPreparedTriangle(tri, layers, tri.leftInt, tri.rightInt, tri.topInt, tri.bottomInt, nil, nil); err != nil {
				return err
			}
		}
		return nil
	}
	width, height := r.output.Rect.Dx(), r.output.Rect.Dy()
	tilesX := (width + u3dTileSize - 1) / u3dTileSize
	tilesY := (height + u3dTileSize - 1) / u3dTileSize
	numTiles := tilesX * tilesY
	if cap(batch.tileCounts) < numTiles {
		batch.tileCounts = make([]int32, numTiles)
		batch.tileOffsets = make([]int32, numTiles+1)
		batch.tileCursor = make([]int32, numTiles)
	} else {
		batch.tileCounts = batch.tileCounts[:numTiles]
		batch.tileOffsets = batch.tileOffsets[:numTiles+1]
		batch.tileCursor = batch.tileCursor[:numTiles]
		clear(batch.tileCounts)
	}
	totalEntries := 0
	for i := range tris {
		tri := &tris[i]
		tx0 := tri.leftInt / u3dTileSize
		tx1 := tri.rightInt / u3dTileSize
		ty0 := tri.topInt / u3dTileSize
		ty1 := tri.bottomInt / u3dTileSize
		for ty := ty0; ty <= ty1; ty++ {
			rowBase := ty * tilesX
			for tx := tx0; tx <= tx1; tx++ {
				batch.tileCounts[rowBase+tx]++
				totalEntries++
			}
		}
	}
	batch.activeTiles = batch.activeTiles[:0]
	offset := int32(0)
	for t := range numTiles {
		batch.tileOffsets[t] = offset
		batch.tileCursor[t] = offset
		if c := batch.tileCounts[t]; c > 0 {
			offset += c
			batch.activeTiles = append(batch.activeTiles, int32(t))
		}
	}
	batch.tileOffsets[numTiles] = offset
	if len(batch.activeTiles) <= 1 {
		for i := range tris {
			tri := &tris[i]
			var layers []u3dRasterTriLayerUV
			if tri.uvCount > 0 {
				layers = uvs[tri.uvStart : tri.uvStart+int32(tri.uvCount)]
			}
			if err := r.rasterPreparedTriangle(tri, layers, tri.leftInt, tri.rightInt, tri.topInt, tri.bottomInt, nil, nil); err != nil {
				return err
			}
		}
		return nil
	}
	if cap(batch.tileIndices) < totalEntries {
		batch.tileIndices = make([]int32, totalEntries)
	} else {
		batch.tileIndices = batch.tileIndices[:totalEntries]
	}
	for i := range tris {
		tri := &tris[i]
		tx0 := tri.leftInt / u3dTileSize
		tx1 := tri.rightInt / u3dTileSize
		ty0 := tri.topInt / u3dTileSize
		ty1 := tri.bottomInt / u3dTileSize
		idx32 := int32(i)
		for ty := ty0; ty <= ty1; ty++ {
			rowBase := ty * tilesX
			for tx := tx0; tx <= tx1; tx++ {
				t := rowBase + tx
				pos := batch.tileCursor[t]
				batch.tileIndices[pos] = idx32
				batch.tileCursor[t] = pos + 1
			}
		}
	}
	workers := min(runtime.GOMAXPROCS(0), len(batch.activeTiles))
	if cap(batch.workerFrags) < workers {
		batch.workerFrags = make([][]u3dWorkerFrag, workers)
	} else {
		batch.workerFrags = batch.workerFrags[:workers]
	}
	availInChunk := uint64(0)
	if allocated := uint64(len(r.chunks)) * 512; allocated > uint64(r.fragments) {
		availInChunk = allocated - uint64(r.fragments)
	}
	const chunkCost = uint64(512*56 + 48)
	maxByMem := availInChunk
	if chunksAvail := r.remaining / chunkCost; chunksAvail > (math.MaxUint64-availInChunk)/512 {
		maxByMem = math.MaxInt32
	} else {
		maxByMem += chunksAvail * 512
	}
	maxByCount := uint64(0)
	if r.fragments < math.MaxInt32 {
		maxByCount = uint64(math.MaxInt32 - r.fragments)
	}
	var fragBudget atomic.Int64
	fragBudget.Store(int64(min(maxByMem, maxByCount)))
	var nextTile atomic.Int64
	var failed atomic.Bool
	var firstErr error
	var errMu sync.Mutex
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		batch.workerFrags[w] = batch.workerFrags[w][:0]
		go func(workerID int) {
			defer wg.Done()
			local := batch.workerFrags[workerID]
			quota := u3dWorkerFragQuota{shared: &fragBudget, workers: int64(workers)}
			defer quota.release()
			for {
				if failed.Load() || r.ctx.Err() != nil {
					return
				}
				slot := int(nextTile.Add(1) - 1)
				if slot >= len(batch.activeTiles) {
					break
				}
				tileID := int(batch.activeTiles[slot])
				tx := tileID % tilesX
				ty := tileID / tilesX
				tLeft := tx * u3dTileSize
				tRight := min(width-1, tLeft+u3dTileSize-1)
				tTop := ty * u3dTileSize
				tBottom := min(height-1, tTop+u3dTileSize-1)
				start := batch.tileOffsets[tileID]
				end := batch.tileOffsets[tileID+1]
				for p := start; p < end; p++ {
					tri := &tris[batch.tileIndices[p]]
					var layers []u3dRasterTriLayerUV
					if tri.uvCount > 0 {
						layers = uvs[tri.uvStart : tri.uvStart+int32(tri.uvCount)]
					}
					if err := r.rasterPreparedTriangle(tri, layers, max(tri.leftInt, tLeft), min(tri.rightInt, tRight), max(tri.topInt, tTop), min(tri.bottomInt, tBottom), &local, &quota); err != nil {
						if failed.CompareAndSwap(false, true) {
							errMu.Lock()
							firstErr = err
							errMu.Unlock()
						}
						return
					}
				}
				quota.release()
			}
			batch.workerFrags[workerID] = local
		}(w)
	}
	wg.Wait()
	if firstErr != nil {
		for w := range workers {
			batch.workerFrags[w] = batch.workerFrags[w][:0]
		}
		return firstErr
	}
	if err := r.ctx.Err(); err != nil {
		for w := range workers {
			batch.workerFrags[w] = batch.workerFrags[w][:0]
		}
		return err
	}
	for w := range workers {
		for _, item := range batch.workerFrags[w] {
			if err := r.appendFragment(item.pixel, item.frag); err != nil {
				for k := w; k < workers; k++ {
					batch.workerFrags[k] = batch.workerFrags[k][:0]
				}
				return err
			}
		}
		batch.workerFrags[w] = batch.workerFrags[w][:0]
	}
	return nil
}

// take 从批次共享原子片元配额中扣减单条透明片元额度，富余时按64条批领，逼近上限时逐条精确扣减
// 返回: bool 是否仍有剩余配额
func (q *u3dWorkerFragQuota) take() bool {
	if q.local > 0 {
		q.local--
		return true
	}
	for {
		rem := q.shared.Load()
		if rem <= 0 {
			return false
		}
		step := int64(1)
		if rem > q.workers*64 {
			step = 64
		}
		if q.shared.CompareAndSwap(rem, rem-step) {
			q.local = step - 1
			return true
		}
	}
}

// release 将工作协程尚未使用的本地透明片元配额原子归还至共享预算计数器
func (q *u3dWorkerFragQuota) release() {
	if q.local > 0 {
		q.shared.Add(q.local)
		q.local = 0
	}
}

// rasterTriangle 使用像素中心和左上边规则光栅化，透视插值保持颜色与深度一致
// 入参: triangle 已裁剪三角面, shader 着色器, textures 预解析纹理组, fog 雾效常量
// 返回: error 数值、预算或取消错误
func (r *Renderer) rasterTriangle(triangle [3]u3dVertex, shader U3DShader, textures *u3dTextureSet, fog *u3dPassFog) error {
	var tri u3dRasterTri
	var uvStack [8]u3dRasterTriLayerUV
	uvs := uvStack[:0]
	visible, err := r.prepareRasterTriangle(triangle, shader, textures, fog, &tri, &uvs)
	if err != nil || !visible {
		return err
	}
	return r.rasterPreparedTriangle(&tri, uvs, tri.leftInt, tri.rightInt, tri.topInt, tri.bottomInt, nil, nil)
}

// rasterPreparedTriangle 在指定屏幕矩形窗口内光栅化已预计算的三角面，支持无锁Tile并发写入SoA帧缓冲
// 入参: tri 预计算三角面, layers 紧凑激活纹理层微分切片, clipLeft 左边界, clipRight 右边界, clipTop 上边界, clipBottom 下边界, localFrags 并发模式局部片元缓冲, fragQuota 并发片元预算租约
// 返回: error 数值、预算或取消错误
func (r *Renderer) rasterPreparedTriangle(tri *u3dRasterTri, layers []u3dRasterTriLayerUV, clipLeft, clipRight, clipTop, clipBottom int, localFrags *[]u3dWorkerFrag, fragQuota *u3dWorkerFragQuota) error {
	if clipLeft > clipRight || clipTop > clipBottom {
		return nil
	}
	width := r.output.Rect.Dx()
	cx, cy := r.projCenterX, r.projCenterY
	perspective := r.camera.Perspective
	invScaleX, invScaleY := r.invScaleX, r.invScaleY
	x, y := tri.x, tri.y
	dx0, dy0 := tri.dx0, tri.dy0
	dx1, dy1 := tri.dx1, tri.dy1
	dx2, dy2 := tri.dx2, tri.dy2
	invDy0, invDy1, invDy2 := tri.invDy0, tri.invDy1, tri.invDy2
	tol0, tol1, tol2 := tri.tol0, tri.tol1, tri.tol2
	inc0, inc1, inc2 := tri.inc0, tri.inc1, tri.inc2
	invArea := tri.invArea
	r0, r1, r2 := tri.r0, tri.r1, tri.r2
	z0, dz1, dz2 := tri.z0, tri.dz1, tri.dz2
	c0, dc1, dc2 := tri.c0, tri.dc1, tri.dc2
	shader := tri.shader
	textures := tri.textures
	fog := tri.fog
	needPos := fog != nil || textures != nil && textures.reflection
	depths := r.depths
	colors := r.colors
	orders := r.orders
	depthOnly := r.depthOnly
	triOrder := tri.order
	opacityOverride := tri.opacityOverride
	for row := clipTop; row <= clipBottom; row++ {
		if row&15 == 0 {
			if err := r.ctx.Err(); err != nil {
				return err
			}
		}
		py := float64(row) + .5
		colStart, colEnd := clipLeft, clipRight
		rowY0, rowY1, rowY2 := py-y[0], py-y[1], py-y[2]
		if dy0 == 0 {
			val := dx0 * rowY0
			if val < 0 || val == 0 && !inc0 {
				continue
			}
		} else if finite(invDy0) {
			xCross := x[0] + dx0*rowY0*invDy0
			if finite(xCross) {
				if dy0 > 0 {
					if v := math.Floor(xCross + .5); v < float64(colEnd) {
						if v < float64(colStart) {
							colEnd = colStart - 1
						} else {
							colEnd = int(v)
						}
					}
				} else {
					if v := math.Ceil(xCross - 1.5); v > float64(colStart) {
						if v > float64(colEnd) {
							colStart = colEnd + 1
						} else {
							colStart = int(v)
						}
					}
				}
			}
		}
		if dy1 == 0 {
			val := dx1 * rowY1
			if val < 0 || val == 0 && !inc1 {
				continue
			}
		} else if finite(invDy1) {
			xCross := x[1] + dx1*rowY1*invDy1
			if finite(xCross) {
				if dy1 > 0 {
					if v := math.Floor(xCross + .5); v < float64(colEnd) {
						if v < float64(colStart) {
							colEnd = colStart - 1
						} else {
							colEnd = int(v)
						}
					}
				} else {
					if v := math.Ceil(xCross - 1.5); v > float64(colStart) {
						if v > float64(colEnd) {
							colStart = colEnd + 1
						} else {
							colStart = int(v)
						}
					}
				}
			}
		}
		if dy2 == 0 {
			val := dx2 * rowY2
			if val < 0 || val == 0 && !inc2 {
				continue
			}
		} else if finite(invDy2) {
			xCross := x[2] + dx2*rowY2*invDy2
			if finite(xCross) {
				if dy2 > 0 {
					if v := math.Floor(xCross + .5); v < float64(colEnd) {
						if v < float64(colStart) {
							colEnd = colStart - 1
						} else {
							colEnd = int(v)
						}
					}
				} else {
					if v := math.Ceil(xCross - 1.5); v > float64(colStart) {
						if v > float64(colEnd) {
							colStart = colEnd + 1
						} else {
							colStart = int(v)
						}
					}
				}
			}
		}
		if colStart > colEnd {
			continue
		}
		pxStart := float64(colStart) + .5
		e0 := dx0*rowY0 - dy0*(pxStart-x[0])
		e1 := dx1*rowY1 - dy1*(pxStart-x[1])
		e2 := dx2*rowY2 - dy2*(pxStart-x[2])
		rowOffset := row * width
		for column := colStart; column <= colEnd; column++ {
			if column&1023 == 0 {
				if err := r.ctx.Err(); err != nil {
					return err
				}
			}
			if e0 < -tol0 || e1 < -tol1 || e2 < -tol2 {
				e0 -= dy0
				e1 -= dy1
				e2 -= dy2
				continue
			}
			ce0, ce1, ce2 := e0, e1, e2
			if ce0 <= tol0 || ce1 <= tol1 || ce2 <= tol2 {
				px := float64(column) + .5
				ce0 = dx0*rowY0 - dy0*(px-x[0])
				ce1 = dx1*rowY1 - dy1*(px-x[1])
				ce2 = dx2*rowY2 - dy2*(px-x[2])
				if ce0 < 0 || ce0 == 0 && !inc0 || ce1 < 0 || ce1 == 0 && !inc1 || ce2 < 0 || ce2 == 0 && !inc2 {
					e0 -= dy0
					e1 -= dy1
					e2 -= dy2
					continue
				}
			}
			pixel := rowOffset + column
			var w1, w2, depth float64
			if perspective {
				q := ce1*r0 + ce2*r1 + ce0*r2
				if !finite(q) || q <= 0 {
					return fmt.Errorf("invalid U3D perspective depth")
				}
				invQ := 1 / q
				if !finite(invQ) {
					return fmt.Errorf("invalid U3D perspective depth")
				}
				depth = invQ
				if depth > depths[pixel] {
					e0 -= dy0
					e1 -= dy1
					e2 -= dy2
					continue
				}
				if depthOnly {
					depths[pixel] = depth
					e0 -= dy0
					e1 -= dy1
					e2 -= dy2
					continue
				}
				w1 = ce2 * r1 * invQ
				w2 = ce0 * r2 * invQ
				if !finite(w1) || !finite(w2) {
					return fmt.Errorf("invalid U3D perspective depth")
				}
			} else {
				w1, w2 = ce2*invArea, ce0*invArea
				if !finite(w1) || !finite(w2) {
					return fmt.Errorf("invalid U3D barycentric coordinates")
				}
				depth = z0 + w1*dz1 + w2*dz2
				if !finite(depth) {
					return fmt.Errorf("invalid U3D perspective depth")
				}
				if depth > depths[pixel] {
					e0 -= dy0
					e1 -= dy1
					e2 -= dy2
					continue
				}
				if depthOnly {
					depths[pixel] = depth
					e0 -= dy0
					e1 -= dy1
					e2 -= dy2
					continue
				}
			}
			color := [4]float64{
				c0[0] + w1*dc1[0] + w2*dc2[0],
				c0[1] + w1*dc1[1] + w2*dc2[1],
				c0[2] + w1*dc1[2] + w2*dc2[2],
				c0[3] + w1*dc1[3] + w2*dc2[3],
			}
			var position u3dVector
			if needPos {
				px := float64(column) + .5
				position = u3dVector{(px - cx) * invScaleX, (cy - py) * invScaleY, depth}
				if perspective {
					position[0] *= depth
					position[1] *= depth
				}
			}
			if textures != nil {
				var coords [8][3]float64
				for li := range layers {
					lv := &layers[li]
					t0, d1, d2 := lv.t0, lv.duv1, lv.duv2
					coords[lv.layer] = [3]float64{
						t0[0] + w1*d1[0] + w2*d2[0],
						t0[1] + w1*d1[1] + w2*d2[1],
						t0[2] + w1*d1[2] + w2*d2[2],
					}
				}
				if err := r.textureColor(textures, &color, &coords, position, opacityOverride); err != nil {
					return err
				}
			}
			visible, err := u3dFragmentColor(&color, position, &shader, fog)
			if err != nil {
				return err
			}
			if visible {
				if !finite(depth) {
					return fmt.Errorf("invalid U3D fragment depth")
				}
				if shader.Blend == 0x606 && color[3] == 1 || shader.Blend == 0x607 && color[3] == 0 {
					depths[pixel] = depth
					orders[pixel] = triOrder
					colors[pixel] = [3]float64{color[0], color[1], color[2]}
				} else if !(shader.Blend == 0x606 && color[3] == 0 || shader.Blend == 0x607 && color[3] == 1) {
					if localFrags != nil {
						if fragQuota != nil && !fragQuota.take() {
							return fmt.Errorf("U3D render memory exceeds limit")
						}
						*localFrags = append(*localFrags, u3dWorkerFrag{
							pixel: pixel,
							frag:  u3dFragment{color: color, depth: depth, order: triOrder, blend: shader.Blend},
						})
					} else if err := r.appendFragment(pixel, u3dFragment{color: color, depth: depth, order: triOrder, blend: shader.Blend}); err != nil {
						return err
					}
				}
			}
			e0 -= dy0
			e1 -= dy1
			e2 -= dy2
		}
	}
	return nil
}

// appendFragment 向全局透明片元块池追加一条待混合片元并挂接像素链表
// 入参: pixel 像素索引, frag 透明片元
// 返回: error 预算或片元上限错误
func (r *Renderer) appendFragment(pixel int, frag u3dFragment) error {
	if r.fragments >= math.MaxInt32 {
		return fmt.Errorf("U3D fragment count exceeds limit")
	}
	chunk := r.fragments / 512
	if chunk == len(r.chunks) {
		if err := r.Reserve(1, 512*56+48); err != nil {
			return err
		}
		r.chunks = append(r.chunks, make([]u3dFragment, 512))
	}
	frag.next = r.heads[pixel]
	r.chunks[chunk][r.fragments%512] = frag
	r.heads[pixel] = int32(r.fragments)
	r.fragments++
	return nil
}

// fragment 直接保存不透明覆盖，透明及其他混合方式保留逐像素深度
// 入参: pixel 像素索引, depth 深度, color 颜色, blend 混合方式
// 返回: error 预算或取消错误
func (r *Renderer) fragment(pixel int, depth float64, color [4]float64, blend uint32) error {
	if !finite(depth) {
		return fmt.Errorf("invalid U3D fragment depth")
	}
	if blend == 0x606 && color[3] == 1 || blend == 0x607 && color[3] == 0 {
		r.depths[pixel] = depth
		r.orders[pixel] = r.order
		r.colors[pixel] = [3]float64{color[0], color[1], color[2]}
		return nil
	}
	if blend == 0x606 && color[3] == 0 || blend == 0x607 && color[3] == 1 {
		return nil
	}
	return r.appendFragment(pixel, u3dFragment{color: color, depth: depth, order: r.order, blend: blend})
}

// resolveFragments 按每个像素的远近排序，正确处理相交透明面和着色器叠加，大透明面并行解析
// 返回: error 预算或取消错误
func (r *Renderer) resolveFragments() error {
	if r.fragments == 0 {
		return r.ctx.Err()
	}
	get := func(i int) *u3dFragment { return &r.chunks[i>>9][i&511] }
	heads := r.heads
	depths := r.depths
	orders := r.orders
	colors := r.colors
	workers := runtime.GOMAXPROCS(0)
	if workers > 1 && r.fragments >= 2048 && len(heads) >= 4096 {
		chunkPixels := max(1024, (len(heads)+workers*4-1)/(workers*4))
		var nextIdx atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				var stackBuf [16]int
				scratch := stackBuf[:0]
				for {
					if r.ctx.Err() != nil {
						return
					}
					start := int(nextIdx.Add(int64(chunkPixels))) - chunkPixels
					if start >= len(heads) {
						return
					}
					end := min(start+chunkPixels, len(heads))
					for i := start; i < end; i++ {
						if i&1023 == 0 {
							if err := r.ctx.Err(); err != nil {
								return
							}
						}
						head := heads[i]
						if head < 0 {
							continue
						}
						pDepth := depths[i]
						pOrder := orders[i]
						scratch = scratch[:0]
						steps := 0
						for index := head; index >= 0; {
							steps++
							if steps&1023 == 0 && r.ctx.Err() != nil {
								return
							}
							current := int(index)
							fragment := get(current)
							index = fragment.next
							if fragment.depth > pDepth || fragment.depth == pDepth && fragment.order < pOrder {
								continue
							}
							scratch = append(scratch, current)
						}
						if len(scratch) == 0 {
							continue
						}
						if len(scratch) > 1 {
							slices.SortFunc(scratch, func(a, b int) int {
								x, y := get(a), get(b)
								if x.depth > y.depth {
									return -1
								}
								if x.depth < y.depth {
									return 1
								}
								if x.order < y.order {
									return -1
								}
								if x.order > y.order {
									return 1
								}
								return 0
							})
						}
						col := colors[i]
						for layer, index := range scratch {
							if layer&1023 == 0 && layer > 0 && r.ctx.Err() != nil {
								return
							}
							fragment := get(index)
							alpha := fragment.color[3]
							if fragment.blend == 0x607 {
								alpha = 1 - alpha
							}
							for c := range 3 {
								switch fragment.blend {
								case 0x604:
									col[c] += fragment.color[c]
								case 0x605:
									col[c] *= fragment.color[c]
								default:
									col[c] = fragment.color[c]*alpha + col[c]*(1-alpha)
								}
								col[c] = min(1, max(0, col[c]))
							}
						}
						colors[i] = col
					}
				}
			}()
		}
		wg.Wait()
		return r.ctx.Err()
	}
	for i := range heads {
		if i&1023 == 0 {
			if err := r.ctx.Err(); err != nil {
				return err
			}
		}
		head := heads[i]
		if head < 0 {
			continue
		}
		pDepth := depths[i]
		pOrder := orders[i]
		r.scratch = r.scratch[:0]
		for index := head; index >= 0; {
			if len(r.scratch)&1023 == 0 && len(r.scratch) > 0 {
				if err := r.ctx.Err(); err != nil {
					return err
				}
			}
			current := int(index)
			fragment := get(current)
			index = fragment.next
			if fragment.depth > pDepth || fragment.depth == pDepth && fragment.order < pOrder {
				continue
			}
			if len(r.scratch) == cap(r.scratch) {
				capacity := max(8, cap(r.scratch)*2)
				if err := r.Reserve(uint64(capacity), 8); err != nil {
					return err
				}
				values := make([]int, len(r.scratch), capacity)
				copy(values, r.scratch)
				r.remaining += uint64(cap(r.scratch)) * 8
				r.scratch = values
			}
			r.scratch = append(r.scratch, current)
		}
		if len(r.scratch) == 0 {
			continue
		}
		if len(r.scratch) > 1 {
			slices.SortFunc(r.scratch, func(a, b int) int {
				x, y := get(a), get(b)
				if x.depth > y.depth {
					return -1
				}
				if x.depth < y.depth {
					return 1
				}
				if x.order < y.order {
					return -1
				}
				if x.order > y.order {
					return 1
				}
				return 0
			})
		}
		col := colors[i]
		for layer, index := range r.scratch {
			if layer&1023 == 0 && layer > 0 {
				if err := r.ctx.Err(); err != nil {
					return err
				}
			}
			fragment := get(index)
			alpha := fragment.color[3]
			if fragment.blend == 0x607 {
				alpha = 1 - alpha
			}
			for c := range 3 {
				switch fragment.blend {
				case 0x604:
					col[c] += fragment.color[c]
				case 0x605:
					col[c] *= fragment.color[c]
				default:
					col[c] = fragment.color[c]*alpha + col[c]*(1-alpha)
				}
				col[c] = min(1, max(0, col[c]))
			}
		}
		colors[i] = col
	}
	return r.ctx.Err()
}
