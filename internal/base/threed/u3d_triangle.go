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
	"slices"
)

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
}

// u3dShadingSlot 缓存单个网格着色槽位在本轮次中的解析结果
type u3dShadingSlot struct {
	passChecked bool
	active      bool
	resolved    bool
	items       []u3dResolvedShader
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
				slot.items = append(slot.items, u3dResolvedShader{style: style, textures: textures})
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
				var diffuse, specular *[4]float32
				if shading.Attributes&1 != 0 {
					diffuse = &mesh.Diffuse[corner.Diffuse]
				}
				if shading.Attributes&2 != 0 {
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
				if err := r.rasterTriangle(vertices, style.shader, textures, fog); err != nil {
					return err
				}
				continue
			}
			if err := r.modeTriangle(vertices, style.shader, textures, fog); err != nil {
				return err
			}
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

// rasterTriangle 使用像素中心和左上边规则光栅化，透视插值保持颜色与深度一致
// 入参: triangle 已裁剪三角面, shader 着色器, textures 预解析纹理组, fog 雾效常量
// 返回: error 数值、预算或取消错误
func (r *Renderer) rasterTriangle(triangle [3]u3dVertex, shader U3DShader, textures *u3dTextureSet, fog *u3dPassFog) error {
	var x, y, reciprocal [3]float64
	cx, cy := r.projCenterX, r.projCenterY
	scaleX, scaleY := r.camera.ScaleX, r.camera.ScaleY
	perspective := r.camera.Perspective
	for i := range 3 {
		v := triangle[i]
		reciprocal[i] = 1
		if perspective {
			if !finite(v.point[2]) || v.point[2] <= 0 {
				return fmt.Errorf("invalid U3D projected point")
			}
			reciprocal[i] = 1 / v.point[2]
		}
		x[i] = cx + v.point[0]*scaleX*reciprocal[i]
		y[i] = cy - v.point[1]*scaleY*reciprocal[i]
		if !finite(x[i]) || !finite(y[i]) || !finite(reciprocal[i]) {
			return fmt.Errorf("invalid U3D projected point")
		}
	}
	area := (x[1]-x[0])*(y[2]-y[0]) - (y[1]-y[0])*(x[2]-x[0])
	if !finite(area) {
		return fmt.Errorf("invalid U3D projected area")
	}
	if area == 0 {
		return nil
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
		return fmt.Errorf("invalid U3D barycentric coordinates")
	}
	width, height := r.output.Rect.Dx(), r.output.Rect.Dy()
	left := max(0, math.Ceil(min(x[0], x[1], x[2])-.5))
	right := min(float64(width-1), math.Floor(max(x[0], x[1], x[2])-.5))
	top := max(0, math.Ceil(min(y[0], y[1], y[2])-.5))
	bottom := min(float64(height-1), math.Floor(max(y[0], y[1], y[2])-.5))
	if left > right || top > bottom {
		return nil
	}
	leftInt, rightInt := int(left), int(right)
	topInt, bottomInt := int(top), int(bottom)
	dx0, dy0 := x[1]-x[0], y[1]-y[0]
	dx1, dy1 := x[2]-x[1], y[2]-y[1]
	dx2, dy2 := x[0]-x[2], y[0]-y[2]
	inc0 := y[1] < y[0] || y[1] == y[0] && x[1] > x[0]
	inc1 := y[2] < y[1] || y[2] == y[1] && x[2] > x[1]
	inc2 := y[0] < y[2] || y[0] == y[2] && x[0] > x[2]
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
	tol0 := 1e-9 * max(1, math.Abs(dy0), math.Abs(dx0))
	tol1 := 1e-9 * max(1, math.Abs(dy1), math.Abs(dx1))
	tol2 := 1e-9 * max(1, math.Abs(dy2), math.Abs(dx2))
	r0, r1, r2 := reciprocal[0]*invArea, reciprocal[1]*invArea, reciprocal[2]*invArea
	z0 := triangle[0].point[2]
	dz1, dz2 := triangle[1].point[2]-z0, triangle[2].point[2]-z0
	c0 := triangle[0].color
	dc1 := [4]float64{triangle[1].color[0] - c0[0], triangle[1].color[1] - c0[1], triangle[1].color[2] - c0[2], triangle[1].color[3] - c0[3]}
	dc2 := [4]float64{triangle[2].color[0] - c0[0], triangle[2].color[1] - c0[1], triangle[2].color[2] - c0[2], triangle[2].color[3] - c0[3]}
	needPos := fog != nil || textures != nil && textures.reflection
	invScaleX, invScaleY := r.invScaleX, r.invScaleY
	var duv1, duv2 [8][3]float64
	if textures != nil {
		for layer := range 8 {
			if textures.mask&(1<<layer) == 0 {
				continue
			}
			t0, t1, t2 := triangle[0].texture[layer], triangle[1].texture[layer], triangle[2].texture[layer]
			duv1[layer] = [3]float64{t1[0] - t0[0], t1[1] - t0[1], t1[2] - t0[2]}
			duv2[layer] = [3]float64{t2[0] - t0[0], t2[1] - t0[1], t2[2] - t0[2]}
		}
	}
	for row := topInt; row <= bottomInt; row++ {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		py := float64(row) + .5
		colStart, colEnd := leftInt, rightInt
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
				if depth > r.frame[pixel].depth {
					e0 -= dy0
					e1 -= dy1
					e2 -= dy2
					continue
				}
				if r.depthOnly {
					r.frame[pixel].depth = depth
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
				if depth > r.frame[pixel].depth {
					e0 -= dy0
					e1 -= dy1
					e2 -= dy2
					continue
				}
				if r.depthOnly {
					r.frame[pixel].depth = depth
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
				var uv [8][3]float64
				for layer := range 8 {
					if textures.mask&(1<<layer) == 0 {
						continue
					}
					t0 := triangle[0].texture[layer]
					d1, d2 := duv1[layer], duv2[layer]
					uv[layer] = [3]float64{
						t0[0] + w1*d1[0] + w2*d2[0],
						t0[1] + w1*d1[1] + w2*d2[1],
						t0[2] + w1*d1[2] + w2*d2[2],
					}
				}
				if err := r.textureColor(textures, &color, &uv, position, triangle[0].opacityOverride); err != nil {
					return err
				}
			}
			visible, err := u3dFragmentColor(&color, position, &shader, fog)
			if err != nil {
				return err
			}
			if visible {
				if err := r.fragment(pixel, depth, color, shader.Blend); err != nil {
					return err
				}
			}
			e0 -= dy0
			e1 -= dy1
			e2 -= dy2
		}
	}
	return nil
}

// fragment 直接保存不透明覆盖，透明及其他混合方式保留逐像素深度
// 入参: pixel 像素索引, depth 深度, color 颜色, blend 混合方式
// 返回: error 预算或取消错误
func (r *Renderer) fragment(pixel int, depth float64, color [4]float64, blend uint32) error {
	if !finite(depth) {
		return fmt.Errorf("invalid U3D fragment depth")
	}
	p := &r.frame[pixel]
	if blend == 0x606 && color[3] == 1 || blend == 0x607 && color[3] == 0 {
		p.depth = depth
		p.order = r.order
		copy(p.color[:], color[:3])
		return nil
	}
	if blend == 0x606 && color[3] == 0 || blend == 0x607 && color[3] == 1 {
		return nil
	}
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
	r.chunks[chunk][r.fragments%512] = u3dFragment{color: color, depth: depth, order: r.order, blend: blend, next: p.head}
	p.head = int32(r.fragments)
	r.fragments++
	return nil
}

// resolveFragments 按每个像素的远近排序，正确处理相交透明面和着色器叠加
// 返回: error 预算或取消错误
func (r *Renderer) resolveFragments() error {
	if r.fragments == 0 {
		return r.ctx.Err()
	}
	get := func(i int) *u3dFragment { return &r.chunks[i>>9][i&511] }
	for i := range r.frame {
		if i&1023 == 0 {
			if err := r.ctx.Err(); err != nil {
				return err
			}
		}
		pixel := &r.frame[i]
		if pixel.head < 0 {
			continue
		}
		r.scratch = r.scratch[:0]
		for index := pixel.head; index >= 0; {
			if len(r.scratch)&1023 == 0 && len(r.scratch) > 0 {
				if err := r.ctx.Err(); err != nil {
					return err
				}
			}
			current := int(index)
			fragment := get(current)
			index = fragment.next
			if fragment.depth > pixel.depth || fragment.depth == pixel.depth && fragment.order < pixel.order {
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
					pixel.color[c] += fragment.color[c]
				case 0x605:
					pixel.color[c] *= fragment.color[c]
				default:
					pixel.color[c] = fragment.color[c]*alpha + pixel.color[c]*(1-alpha)
				}
				pixel.color[c] = min(1, max(0, pixel.color[c]))
			}
		}
	}
	return r.ctx.Err()
}
