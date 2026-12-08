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
)

// U3DDirectionalLight 定义无限远光源，Direction为发射方向，CameraRelative使用相机坐标
type U3DDirectionalLight struct {
	Color, Direction [3]float64
	CameraRelative   bool
}

// U3DLighting 替换场景灯光，空灯光列表表示无光源，DiffuseOffset加到受光材质的漫反射颜色
// 颜色及漫反射增量的各分量取值为0到1；不修改材质自发光或不受光着色器
type U3DLighting struct {
	Lights        []U3DDirectionalLight
	DiffuseOffset [3]float64
}

// u3dPassFog 保存单轮预计算的雾效常量
type u3dPassFog struct {
	mode     uint32
	fogFar   float64
	span     float64
	invSpan  float64
	expScale float64
	color    [3]float64
}

// u3dRenderLight 保存世界空间的光源位置、方向与预计算光照常量
type u3dRenderLight struct {
	kind                  uint8
	specular, spotFalloff bool
	position, direction   u3dVector
	negDir                u3dVector
	color                 [3]float64
	intensity             float64
	attenuation           [3]float64
	cosHalfSpot           float64
	invSpotRange          float64
}

// u3dRenderStyle 保存当前着色器的有效材质参数
type u3dRenderStyle struct {
	shader                               U3DShader
	ambient, diffuse, specular, emissive [3]float64
	opacity, exponent                    float64
}

// u3dLength 计算三维向量模长，常规尺度单次开方避免重复缩放
// 入参: v 三维向量
// 返回: float64 向量模长
func u3dLength(v u3dVector) float64 {
	scale := max(math.Abs(v[0]), math.Abs(v[1]), math.Abs(v[2]))
	if scale == 0 || !finite(scale) {
		return scale
	}
	if scale > 1e-150 && scale < 1e150 {
		return math.Sqrt(v[0]*v[0] + v[1]*v[1] + v[2]*v[2])
	}
	inv := 1 / scale
	x, y, z := v[0]*inv, v[1]*inv, v[2]*inv
	return math.Sqrt(x*x+y*y+z*z) * scale
}

// u3dLengthAndUnit 单次开方同时返回向量模长与单位方向
// 入参: v 三维向量
// 返回: float64 向量模长, u3dVector 单位向量
func u3dLengthAndUnit(v u3dVector) (float64, u3dVector) {
	scale := max(math.Abs(v[0]), math.Abs(v[1]), math.Abs(v[2]))
	if scale == 0 || !finite(scale) {
		return scale, u3dVector{}
	}
	if scale > 1e-150 && scale < 1e150 {
		dist := math.Sqrt(v[0]*v[0] + v[1]*v[1] + v[2]*v[2])
		inv := 1 / dist
		return dist, u3dVector{v[0] * inv, v[1] * inv, v[2] * inv}
	}
	invScale := 1 / scale
	x, y, z := v[0]*invScale, v[1]*invScale, v[2]*invScale
	norm := math.Sqrt(x*x + y*y + z*z)
	if norm == 0 || !finite(norm) {
		return 0, u3dVector{}
	}
	invNorm := 1 / norm
	return norm * scale, u3dVector{x * invNorm, y * invNorm, z * invNorm}
}

// u3dFragmentColor 对点、线、面的插值颜色应用透明度测试和相机空间雾效
// 入参: color 待更新的未预乘颜色, position 相机位置, shader 着色器, fog 雾效常量
// 返回: bool 是否绘制, error 非有限颜色错误
func u3dFragmentColor(color *[4]float64, position u3dVector, shader *U3DShader, fog *u3dPassFog) (bool, error) {
	if !finite(color[0]) || !finite(color[1]) || !finite(color[2]) || !finite(color[3]) {
		return false, fmt.Errorf("invalid U3D fragment color")
	}
	color[3] = min(1, max(0, color[3]))
	if shader.Attributes&2 != 0 && !u3dAlphaTest(shader.AlphaFunction, color[3], float64(shader.AlphaReference)) {
		return false, nil
	}
	if fog != nil {
		distance := u3dLength(position)
		var factor float64
		if fog.mode == 0 {
			if finite(fog.invSpan) {
				factor = (fog.fogFar - distance) * fog.invSpan
			} else {
				factor = (fog.fogFar - distance) / fog.span
			}
		} else {
			amount := distance * fog.expScale
			if fog.mode == 2 {
				amount *= amount
			}
			factor = math.Exp(-amount)
		}
		if !finite(factor) {
			return false, fmt.Errorf("invalid U3D fog factor")
		}
		factor = min(1, max(0, factor))
		invFactor := 1 - factor
		color[0] = color[0]*factor + fog.color[0]*invFactor
		color[1] = color[1]*factor + fog.color[1]*invFactor
		color[2] = color[2]*factor + fog.color[2]*invFactor
	}
	color[0] = min(1, max(0, color[0]))
	color[1] = min(1, max(0, color[1]))
	color[2] = min(1, max(0, color[2]))
	return true, nil
}

// u3dAlphaTest 按ECMA-363枚举比较透明度，不套用图形接口的枚举顺序
// 入参: function 比较函数, value 透明度, reference 参考值
// 返回: bool 是否通过
func u3dAlphaTest(function uint32, value, reference float64) bool {
	switch function {
	case 0x610:
		return false
	case 0x611:
		return value < reference
	case 0x612:
		return value > reference
	case 0x613:
		return value == reference
	case 0x614:
		return value != reference
	case 0x615:
		return value <= reference
	case 0x616:
		return value >= reference
	case 0x617:
		return true
	}
	return false
}

// collectLights 收集本轮根节点下启用的光源实例
// 返回: error 参数、预算或取消错误
func (r *Renderer) collectLights() error {
	if r.lighting != nil {
		return nil
	}
	r.lights = r.lights[:0]
	for i, instance := range r.scene {
		if i%256 == 0 {
			if err := r.ctx.Err(); err != nil {
				return err
			}
		}
		node := r.model.Nodes[instance.node]
		if !r.members[i] || node.Kind != "Light" {
			continue
		}
		j, ok := r.lightIndex[node.Resource]
		if !ok && node.Resource != "" {
			continue
		}
		light := U3DLight{Attributes: 1, Color: [3]float32{.75, .75, .75}}
		if ok {
			light = r.model.Lights[j]
		}
		if light.Attributes&1 == 0 {
			continue
		}
		if light.Attributes > 7 || light.Kind > 3 {
			return fmt.Errorf("invalid U3D light")
		}
		for _, v := range light.Color {
			if !finite(float64(v)) {
				return fmt.Errorf("invalid U3D light color")
			}
		}
		if light.Kind != 0 && !finite(float64(light.Intensity)) {
			return fmt.Errorf("invalid U3D light intensity")
		}
		if light.Kind >= 2 {
			for _, v := range light.Attenuation {
				if !finite(float64(v)) {
					return fmt.Errorf("invalid U3D light attenuation")
				}
			}
		}
		if light.Kind == 3 && (!finite(float64(light.SpotAngle)) || light.SpotAngle <= 0 || light.SpotAngle > 180) {
			return fmt.Errorf("invalid U3D spot angle")
		}
		world := instance.world
		dir := (u3dVector{world[8], world[9], world[10]}).unit()
		if (light.Kind == 1 || light.Kind == 3) && dir == (u3dVector{}) {
			return fmt.Errorf("invalid U3D light direction")
		}
		item := u3dRenderLight{
			kind:        light.Kind,
			specular:    light.Attributes&2 != 0,
			position:    u3dVector{world[12], world[13], world[14]},
			direction:   dir,
			negDir:      u3dVector{-dir[0], -dir[1], -dir[2]},
			color:       [3]float64{float64(light.Color[0]), float64(light.Color[1]), float64(light.Color[2])},
			intensity:   float64(light.Intensity),
			attenuation: [3]float64{float64(light.Attenuation[0]), float64(light.Attenuation[1]), float64(light.Attenuation[2])},
		}
		if light.Kind == 3 {
			item.cosHalfSpot = math.Cos(float64(light.SpotAngle) * math.Pi / 360)
			if light.Attributes&4 != 0 && item.cosHalfSpot < 1 {
				item.spotFalloff = true
				item.invSpotRange = 1 / (1 - item.cosHalfSpot)
			}
		}
		if len(r.lights) == cap(r.lights) {
			capacity := max(8, cap(r.lights)*2)
			if err := r.Reserve(uint64(capacity), 128); err != nil {
				return err
			}
			values := make([]u3dRenderLight, len(r.lights), capacity)
			copy(values, r.lights)
			r.remaining += uint64(cap(r.lights)) * 128
			r.lights = values
		}
		r.lights = append(r.lights, item)
	}
	return nil
}

// overrideLighting 校验并建立替代光源，不依赖模型光源节点
// 入参: lighting 灯光覆盖，空值保留模型灯光
// 返回: error 参数、预算或取消错误
func (r *Renderer) overrideLighting(lighting *U3DLighting) error {
	if lighting == nil {
		return nil
	}
	for _, v := range lighting.DiffuseOffset {
		if !finite(v) || v < 0 || v > 1 {
			return fmt.Errorf("invalid U3D diffuse offset")
		}
	}
	if err := r.Reserve(uint64(len(lighting.Lights)), 128); err != nil {
		return err
	}
	r.lights = make([]u3dRenderLight, len(lighting.Lights))
	for i, light := range lighting.Lights {
		if i%256 == 0 {
			if err := r.ctx.Err(); err != nil {
				return err
			}
		}
		for j, v := range light.Color {
			if !finite(v) || v < 0 || v > 1 || !finite(light.Direction[j]) {
				return fmt.Errorf("invalid U3D directional light")
			}
		}
		direction := u3dVector(light.Direction).unit()
		if light.CameraRelative && r.camera.ToWorld != ([16]float64{}) {
			m := r.camera.ToWorld
			direction = u3dVector{m[0]*direction[0] + m[4]*direction[1] + m[8]*direction[2], m[1]*direction[0] + m[5]*direction[1] + m[9]*direction[2], m[2]*direction[0] + m[6]*direction[1] + m[10]*direction[2]}.unit()
		}
		if direction == (u3dVector{}) {
			return fmt.Errorf("invalid U3D directional light direction")
		}
		r.lights[i] = u3dRenderLight{
			kind:      1,
			specular:  true,
			direction: direction,
			negDir:    u3dVector{-direction[0], -direction[1], -direction[2]},
			color:     light.Color,
			intensity: 1,
		}
	}
	r.lighting = lighting
	return nil
}

// shaderPass 返回着色器的绘制轮次位图，默认着色器仅参与第一轮
// 入参: name 着色器名
// 返回: uint32 绘制轮次位图
func (r *Renderer) shaderPass(name string) uint32 {
	if index, exists := r.shaders[name]; exists {
		return r.model.Shaders[index].RenderPass
	}
	return 1
}

// style 解析着色器与材质，缺失资源采用ECMA-363第8.4节的默认资源
// 入参: name 着色器名
// 返回: u3dRenderStyle 有效绘制参数, error 参数错误
func (r *Renderer) style(name string) (u3dRenderStyle, error) {
	style := u3dRenderStyle{shader: U3DShader{Attributes: 1, Blend: 0x606, AlphaFunction: 0x617, RenderPass: 1}, ambient: [3]float64{.75, .75, .75}, opacity: 1}
	if index, ok := r.shaders[name]; ok {
		style.shader = r.model.Shaders[index]
	}
	shader := style.shader
	if shader.Attributes > 7 || shader.Blend < 0x604 || shader.Blend > 0x607 || shader.AlphaFunction < 0x610 || shader.AlphaFunction > 0x617 || shader.Attributes&2 != 0 && !finite(float64(shader.AlphaReference)) {
		return style, fmt.Errorf("invalid U3D render shader")
	}
	if index, ok := r.materials[shader.Material]; ok {
		material := r.model.Materials[index]
		style.ambient, style.diffuse = [3]float64{.2, .2, .2}, [3]float64{.8, .8, .8}
		if material.Attributes > 63 {
			return style, fmt.Errorf("invalid U3D render material")
		}
		for i, item := range []struct {
			source [3]float32
			target *[3]float64
		}{{material.Ambient, &style.ambient}, {material.Diffuse, &style.diffuse}, {material.Specular, &style.specular}, {material.Emissive, &style.emissive}} {
			if material.Attributes&(1<<i) != 0 {
				for j, v := range item.source {
					if !finite(float64(v)) {
						return style, fmt.Errorf("invalid U3D material color")
					}
					item.target[j] = float64(v)
				}
			}
		}
		if material.Attributes&16 != 0 {
			if !finite(float64(material.Reflectivity)) {
				return style, fmt.Errorf("invalid U3D reflectivity")
			}
			style.exponent = min(1, max(0, float64(material.Reflectivity))) * 128
		}
		if material.Attributes&32 != 0 {
			if !finite(float64(material.Opacity)) {
				return style, fmt.Errorf("invalid U3D opacity")
			}
			style.opacity = min(1, max(0, float64(material.Opacity)))
		}
	}
	return style, nil
}

// shade 按世界坐标计算逐顶点漫反射、镜面与环境光
// 入参: position 顶点, normal 法线, style 材质, diffuse 顶点漫反射, specular 顶点镜面颜色
// 返回: [4]float64 直通RGBA, error 参数或取消错误
func (r *Renderer) shade(position, normal u3dVector, style u3dRenderStyle, diffuse, specular *[4]float32) ([4]float64, error) {
	color := [4]float64{style.diffuse[0], style.diffuse[1], style.diffuse[2], style.opacity}
	if style.shader.Attributes&4 != 0 {
		if diffuse != nil {
			for i, v := range diffuse {
				if !finite(float64(v)) {
					return color, fmt.Errorf("invalid U3D vertex color")
				}
				if i < 3 {
					color[i] = float64(v)
					style.diffuse[i] = float64(v)
					style.ambient[i] = float64(v)
				} else {
					color[3] *= min(1, max(0, float64(v)))
				}
			}
		}
		if specular != nil {
			for i, v := range specular[:3] {
				if !finite(float64(v)) {
					return color, fmt.Errorf("invalid U3D vertex specular color")
				}
				style.specular[i] = float64(v)
			}
		}
	}
	if style.shader.Attributes&1 == 0 {
		return color, nil
	}
	copy(color[:3], style.emissive[:])
	if r.mode == U3DRenderShadedIllustration {
		for c := range 3 {
			color[c] += max(0, style.diffuse[c]) / 4
		}
	}
	if r.lighting != nil {
		for c := range 3 {
			style.diffuse[c] += r.lighting.DiffuseOffset[c]
		}
	}
	eye := r.orthoEye
	if r.camera.Perspective {
		_, eye = u3dLengthAndUnit(r.camWorldPos.sub(position))
	}
	for i := range r.lights {
		if i&255 == 0 {
			if err := r.ctx.Err(); err != nil {
				return color, err
			}
		}
		light := &r.lights[i]
		if light.kind == 0 {
			color[0] += style.ambient[0] * light.color[0]
			color[1] += style.ambient[1] * light.color[1]
			color[2] += style.ambient[2] * light.color[2]
			continue
		}
		incoming := light.negDir
		factor := light.intensity
		if light.kind >= 2 {
			var distance float64
			distance, incoming = u3dLengthAndUnit(light.position.sub(position))
			denominator := light.attenuation[0] + light.attenuation[1]*distance + light.attenuation[2]*distance*distance
			if !finite(denominator) || denominator == 0 {
				return color, fmt.Errorf("invalid U3D point attenuation")
			}
			factor /= denominator
			if light.kind == 3 {
				cosine := -(incoming[0]*light.direction[0] + incoming[1]*light.direction[1] + incoming[2]*light.direction[2])
				if cosine < light.cosHalfSpot {
					continue
				}
				if light.spotFalloff {
					factor *= min(1, max(0, (cosine-light.cosHalfSpot)*light.invSpotRange))
				}
			}
		}
		diffuseAmount := max(0, normal[0]*incoming[0]+normal[1]*incoming[1]+normal[2]*incoming[2])
		specularAmount := 0.0
		if diffuseAmount > 0 && style.exponent > 0 && light.specular {
			d2 := 2 * diffuseAmount
			dotEye := (d2*normal[0]-incoming[0])*eye[0] + (d2*normal[1]-incoming[1])*eye[1] + (d2*normal[2]-incoming[2])*eye[2]
			if dotEye > 0 {
				specularAmount = math.Pow(dotEye, style.exponent)
			}
		}
		color[0] += light.color[0] * factor * (style.diffuse[0]*diffuseAmount + style.specular[0]*specularAmount)
		color[1] += light.color[1] * factor * (style.diffuse[1]*diffuseAmount + style.specular[1]*specularAmount)
		color[2] += light.color[2] * factor * (style.diffuse[2]*diffuseAmount + style.specular[2]*specularAmount)
	}
	if !finite(color[0]) || !finite(color[1]) || !finite(color[2]) || !finite(color[3]) {
		return color, fmt.Errorf("invalid U3D lighting result")
	}
	return color, nil
}
