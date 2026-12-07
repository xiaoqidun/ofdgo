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
	"bytes"
	"encoding/xml"
	"fmt"
	"math"
	"slices"
)

// editorRotationAngle 返回顺时针任意角度的旋转矩阵，90度整数倍使用精确直角矩阵
// 入参: degrees 顺时针角度，单位为度
// 返回: Matrix 旋转, error 角度错误
func editorRotationAngle(degrees float64) (Matrix, error) {
	if !finite(degrees) {
		return Matrix{}, fmt.Errorf("rotation angle must be finite")
	}
	normalized := math.Mod(degrees, 360)
	if normalized < 0 {
		normalized += 360
	}
	quarter := math.Round(normalized / 90)
	if math.Abs(normalized-quarter*90) <= 1e-12 {
		turn := int(quarter) % 4
		return [...]Matrix{IdentityMatrix(), {b: 1, c: -1}, {a: -1, d: -1}, {b: -1, c: 1}}[turn], nil
	}
	rad := normalized * math.Pi / 180
	cos, sin := math.Cos(rad), math.Sin(rad)
	return Matrix{a: cos, b: sin, c: -sin, d: cos}, nil
}

// clipsContainedInBox 判断既有裁剪集合是否已将绘制范围严格约束在指定边界内
// 入参: clips 变换前的裁剪集合, objectCTM 对象变换前的CTM, before 对象变换前的尺寸边界
// 返回: bool 是否已被更紧裁剪包含，为true时追加外框裁剪数学等价冗余
func clipsContainedInBox(clips *Clips, objectCTM Matrix, before Box) bool {
	if clips == nil || len(clips.Clip) == 0 || before.W <= 0 || before.H <= 0 {
		return false
	}
	const eps = 1e-5
	usesObj := clips.usesObjectMatrix()
	for _, clip := range clips.Clip {
		if len(clip.Area) != 1 || len(clip.Area[0].Path) != 1 || len(clip.Area[0].Text) != 0 {
			continue
		}
		area := clip.Area[0]
		path := area.Path[0]
		bounds, err := ParseBox(path.Boundary)
		if err != nil || bounds.W <= 0 || bounds.H <= 0 {
			continue
		}
		m := NewMatrix(area.CTM)
		if usesObj {
			m = objectCTM.Multiply(m)
		}
		box := m.TransformBox(bounds)
		if !finite(box.X) || !finite(box.Y) || !finite(box.W) || !finite(box.H) {
			continue
		}
		if box.X >= -eps && box.Y >= -eps && box.X+box.W <= before.W+eps && box.Y+box.H <= before.H+eps {
			return true
		}
	}
	return false
}

// editorFlip 返回指定方向的镜像矩阵
// 入参: axis 为horizontal或vertical
// 返回: Matrix 镜像, error 方向错误
func editorFlip(axis string) (Matrix, error) {
	matrix := IdentityMatrix()
	switch axis {
	case "horizontal":
		matrix.a = -1
	case "vertical":
		matrix.d = -1
	default:
		return Matrix{}, fmt.Errorf("invalid flip axis %q", axis)
	}
	return matrix, nil
}

// imageTransformNeedsContainer 判断图片变换是否需保留边框或隐式坐标中的动作
// 入参: object 图片对象, matrix 所在坐标系中的变换
// 返回: bool 是否需要复合资源
func imageTransformNeedsContainer(object ImageObject, matrix Matrix) bool {
	return object.Border != nil || object.CTM == "" && len(object.Actions) != 0 && (matrix.a != 1 || matrix.b != 0 || matrix.c != 0 || matrix.d != 1)
}

// transformEditorMatrix 在所在坐标系中变换对象，保留局部绘制数据和裁剪
// 入参: object 对象, matrix 所在坐标系中的变换
// 返回: GraphicObject 变换后的独立对象
func transformEditorMatrix(object GraphicObject, matrix Matrix) GraphicObject {
	var boundary, ctm *string
	switch object.Type {
	case "TextObject":
		boundary, ctm = &object.TextObject.Boundary, &object.TextObject.CTM
	case "PathObject":
		boundary, ctm = &object.PathObject.Boundary, &object.PathObject.CTM
	case "ImageObject":
		boundary, ctm = &object.ImageObject.Boundary, &object.ImageObject.CTM
	case "CompositeObject":
		boundary, ctm = &object.CompositeObject.Boundary, &object.CompositeObject.CTM
	}
	before, _ := ParseBox(*boundary)
	beforeCTM := NewMatrix(*ctm)
	if object.Type == "ImageObject" && *ctm == "" {
		beforeCTM = Matrix{a: before.W, d: before.H}
	}
	beforeClipped := clipsContainedInBox(*editorObjectClips(&object), beforeCTM, before)
	after := matrix.TransformBox(before)
	if object.Type == "ImageObject" && *ctm == "" {
		if matrix.a == 1 && matrix.b == 0 && matrix.c == 0 && matrix.d == 1 {
			*boundary = editorBoxString(after)
			return object
		}
		*ctm = Matrix{a: before.W, d: before.H}.String()
	}
	local := TranslationMatrix(-after.X, -after.Y).Multiply(matrix).Multiply(TranslationMatrix(before.X, before.Y))
	*ctm = local.Multiply(NewMatrix(*ctm)).String()
	*boundary = editorBoxString(after)
	if clips := editorObjectClips(&object); *clips != nil && !(*clips).usesObjectMatrix() {
		*clips = transformObjectClips(*clips, local)
	}
	if !matrixAxisAligned(matrix) && !beforeClipped && before.W > 0 && before.H > 0 {
		clips := editorObjectClips(&object)
		if *clips == nil {
			*clips = &Clips{}
		} else {
			copy := **clips
			copy.Clip = slices.Clone(copy.Clip)
			*clips = &copy
		}
		clipMatrix := local
		if (*clips).usesObjectMatrix() {
			if inverse, ok := NewMatrix(*ctm).Invert(); ok {
				clipMatrix = inverse.Multiply(local)
			} else {
				*clips = transformObjectClips(*clips, NewMatrix(*ctm))
				(*clips).TransFlag = nil
			}
		}
		fill, stroke := true, false
		path := PathObject{Boundary: editorBoxString(Box{W: before.W, H: before.H}), Fill: &fill, Stroke: &stroke,
			AbbreviatedData: "M 0 0 L " + ofdNumber(before.W) + " 0 L " + ofdNumber(before.W) + " " + ofdNumber(before.H) + " L 0 " + ofdNumber(before.H) + " C"}
		(*clips).Clip = append((*clips).Clip, Clip{Area: []ClipArea{{CTM: clipMatrix.String(), Path: []PathObject{path}}}})
	}
	return object
}

// transformObjectClips 变换裁剪区域，不修改原始裁剪数据
// 入参: clips 裁剪集合, matrix 对象边界坐标中的变换
// 返回: *Clips 变换后的裁剪集合
func transformObjectClips(clips *Clips, matrix Matrix) *Clips {
	result := *clips
	result.Clip = slices.Clone(clips.Clip)
	for i := range result.Clip {
		result.Clip[i].Area = slices.Clone(clips.Clip[i].Area)
		for j := range result.Clip[i].Area {
			area := &result.Clip[i].Area[j]
			area.CTM = matrix.Multiply(NewMatrix(area.CTM)).String()
		}
	}
	return &result
}

// cropImageObject 更新图片副本的裁剪和局部坐标，不修改资源
// 入参: image 图片对象副本, box 页面毫米坐标中的保留范围
// 返回: error 错误信息
func cropImageObject(image *ImageObject, box Box) error {
	full, err := image.ImageBounds()
	if err != nil {
		return err
	}
	if err := validateCreationBox(box); err != nil {
		return err
	}
	if box.X < full.X-1e-9 || box.Y < full.Y-1e-9 || box.X+box.W > full.X+full.W+1e-9 || box.Y+box.H > full.Y+full.H+1e-9 {
		return fmt.Errorf("crop must stay within the image bounds")
	}
	before, _ := ParseBox(image.Boundary)
	matrix := NewMatrix(image.CTM)
	if image.CTM == "" {
		matrix = Matrix{a: before.W, d: before.H}
	}
	if box.X != before.X || box.Y != before.Y {
		x, y := matrix.e+(before.X-box.X), matrix.f+(before.Y-box.Y)
		if !finite(x) {
			x = before.X + matrix.e - box.X
		}
		if !finite(y) {
			y = before.Y + matrix.f - box.Y
		}
		matrix.e, matrix.f = x, y
	}
	if !finite(matrix.e) || !finite(matrix.f) {
		return fmt.Errorf("crop transform exceeds finite range")
	}
	next := *image
	if image.CTM == "" || box.X != before.X || box.Y != before.Y {
		next.CTM = matrix.String()
	}
	next.Boundary, next.Clips = editorBoxString(box), nil
	if box != full {
		path, err := NewShape(ShapeRectangle, Box{W: box.W, H: box.H})
		if err != nil {
			return err
		}
		fill, stroke := true, false
		path.Fill, path.Stroke = &fill, &stroke
		next.Clips = &Clips{Clip: []Clip{{Area: []ClipArea{{Path: []PathObject{path}}}}}}
	}
	*image = next
	return nil
}

// imageFitBasis 提取图片变换的单位轴方向，保留旋转、镜像和斜切夹角
// 入参: ctm 原始变换，空值使用默认方向
// 返回: Matrix 单位轴矩阵, error 无效或退化变换
func imageFitBasis(ctm string) (Matrix, error) {
	if ctm != "" {
		if _, err := creationNumbers(ctm, 6); err != nil {
			return Matrix{}, err
		}
	}
	m := NewMatrix(ctm)
	x, y := math.Hypot(m.a, m.b), math.Hypot(m.c, m.d)
	if x == 0 || y == 0 || !finite(x) || !finite(y) {
		return Matrix{}, fmt.Errorf("image fitting requires nonzero finite axes")
	}
	m.a, m.b, m.c, m.d = m.a/x, m.b/x, m.c/y, m.d/y
	m.e, m.f = 0, 0
	if _, ok := m.Invert(); !ok {
		return Matrix{}, fmt.Errorf("image fitting requires an invertible transform")
	}
	return m, nil
}

// editorBoxString 使用统一精度序列化创作边界
// 入参: box 矩形范围
// 返回: string 标准Boundary属性值
func editorBoxString(box Box) string {
	return fmt.Sprintf("%s %s %s %s", ofdNumber(box.X), ofdNumber(box.Y), ofdNumber(box.W), ofdNumber(box.H))
}

// TransformObjectsMatrix 对同页对象施加可逆页面变换，保留原文、资源与裁剪
// 入参: page 页面索引, ids 对象标识, matrix 页面变换
// 返回: error 错误信息
func (e *Editor) TransformObjectsMatrix(page int, ids []string, matrix Matrix) error {
	if _, ok := matrix.Invert(); !ok {
		return fmt.Errorf("object transform must be finite and invertible")
	}
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil || len(objects) == 0 {
		return err
	}
	return e.transformObjects(page, objects, func(object GraphicObject) (GraphicObject, error) {
		return e.transformMatrix(object, matrix)
	})
}

// RotateObject 绕对象可见范围中心旋转
// 入参: page 页面索引, id 对象标识, degrees 顺时针角度
// 返回: error 错误信息
func (e *Editor) RotateObject(page int, id string, degrees int) error {
	return e.RotateObjectsAngle(page, []string{id}, float64(degrees))
}

// RotateObjectAngle 绕对象可见范围中心按任意角度旋转
// 入参: page 页面索引, id 对象标识, degrees 顺时针角度，单位为度
// 返回: error 错误信息
func (e *Editor) RotateObjectAngle(page int, id string, degrees float64) error {
	return e.RotateObjectsAngle(page, []string{id}, degrees)
}

// RotateObjects 绕同页选区的可见范围中心旋转
// 保留相对位置及资源，一次撤销恢复全部
// 必要时将图片转为复合对象，保留原内容及标识
// 入参: page 页面索引, ids 对象标识, degrees 顺时针角度
// 返回: error 错误信息
func (e *Editor) RotateObjects(page int, ids []string, degrees int) error {
	return e.RotateObjectsAngle(page, ids, float64(degrees))
}

// RotateObjectsAngle 绕同页选区的可见范围中心按任意角度旋转
// 保留相对位置及资源，90度整数倍保持零浮点误差，一次撤销恢复全部
// 必要时将图片转为复合对象，保留原内容及标识
// 入参: page 页面索引, ids 对象标识, degrees 顺时针角度，单位为度
// 返回: error 错误信息
func (e *Editor) RotateObjectsAngle(page int, ids []string, degrees float64) error {
	matrix, err := editorRotationAngle(degrees)
	if err != nil {
		return err
	}
	return e.orientObjects(page, ids, matrix)
}

// FlipObject 绕对象可见范围中心镜像
// 入参: page 页面索引, id 对象标识, axis 为horizontal或vertical
// 返回: error 错误信息
func (e *Editor) FlipObject(page int, id, axis string) error {
	return e.FlipObjects(page, []string{id}, axis)
}

// FlipObjects 以同页选区中心镜像，保留资源及绘制顺序，一次撤销恢复全部
// 以对象可见范围计算选区
// 入参: page 页面索引, ids 对象标识, axis 为horizontal或vertical
// 返回: error 错误信息
func (e *Editor) FlipObjects(page int, ids []string, axis string) error {
	matrix, err := editorFlip(axis)
	if err != nil {
		return err
	}
	return e.orientObjects(page, ids, matrix)
}

// ResizeObjects 按选区可见范围计算目标矩形的变换，图片及纯图片资源支持独立宽高，描边遵循OFD变换规则
// 不重排文字或重采样图片，一次撤销恢复全部；基本图形独立调整宽高可使用PathObject.Reshape
// 入参: page 页面索引, ids 对象标识, box 页面毫米坐标中的目标范围
// 返回: error 错误信息
func (e *Editor) ResizeObjects(page int, ids []string, box Box) error {
	defer e.bindPageIndex(page)()
	if err := validateCreationBox(box); err != nil {
		return err
	}
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil || len(objects) == 0 {
		return err
	}
	boxes, err := e.objectBounds(page, objects)
	if err != nil {
		return err
	}
	var before Box
	for _, bounds := range boxes {
		before = unionTextBox(before, bounds)
	}
	if before.W <= 0 || before.H <= 0 {
		return fmt.Errorf("selection has no visible bounds")
	}
	sx, sy := box.W/before.W, box.H/before.H
	uniform := math.Abs(sx-sy) <= 1e-9*math.Max(sx, sy)
	matrix := Matrix{a: sx, d: sy, e: box.X - before.X*sx, f: box.Y - before.Y*sy}
	return e.transformObjects(page, objects, func(object GraphicObject) (GraphicObject, error) {
		if uniform {
			return e.transformObject(object, matrix.e, matrix.f, sx)
		} else if e.objectStretchable(object, make(map[string]bool)) {
			return e.transformMatrix(object, matrix)
		}
		return GraphicObject{}, fmt.Errorf("nonuniform resizing requires images or image-only groups")
	})
}

// CropImage 按页面毫米坐标重设图片裁剪，保留原始资源及像素，可再次扩大裁剪区域
// 使用ImageObject.ImageBounds返回的范围可还原完整图片；提交一次撤销记录
// 入参: page 页面索引, id 图片对象标识, box 页面毫米坐标中的保留范围
// 返回: error 错误信息
func (e *Editor) CropImage(page int, id string, box Box) error {
	defer e.bindPageIndex(page)()
	object, err := e.Object(page, id)
	if err != nil {
		return err
	}
	if object.Type != "ImageObject" {
		return fmt.Errorf("object %q is not an image", id)
	}
	image := &object.ImageObject
	if err := cropImageObject(image, box); err != nil {
		return err
	}
	object.state.crop = nil
	return e.UpdateObject(page, id, object)
}

// FitImage 按原始像素比例居中适应或填充当前Boundary，保留旋转、镜像及斜切方向
// 保留原始图片，不重采样；重设裁剪，一次撤销恢复原布局
// 入参: page 页面索引, id 图片对象标识, mode 为contain（完整显示）或cover（填满裁剪）
// 返回: error 错误信息
func (e *Editor) FitImage(page int, id, mode string) error {
	defer e.bindPageIndex(page)()
	object, err := e.Object(page, id)
	if err != nil {
		return err
	}
	if object.Type != "ImageObject" {
		return fmt.Errorf("object %q is not an image", id)
	}
	if err := e.fitImage(&object.ImageObject, mode); err != nil {
		return err
	}
	object.state.crop = nil
	return e.UpdateObject(page, id, object)
}

// ImageBounds 返回完整图片经Boundary位移及CTM变换后的轴对齐边界，不应用裁剪或父级变换
// 返回: Box 所在坐标系中的完整图片边界, error 错误信息
func (obj ImageObject) ImageBounds() (Box, error) {
	box, err := creationBox(obj.Boundary)
	if err != nil {
		return Box{}, err
	}
	if obj.CTM == "" {
		return box, nil
	}
	values, err := creationNumbers(obj.CTM, 6)
	if err != nil {
		return Box{}, err
	}
	box = TranslationMatrix(box.X, box.Y).Multiply(MatrixFromValues([6]float64(values))).TransformBox(Box{W: 1, H: 1})
	if !finite(box.X) || !finite(box.Y) || !finite(box.W) || !finite(box.H) || !finite(box.X+box.W) || !finite(box.Y+box.H) {
		return Box{}, fmt.Errorf("image bounds exceed finite range")
	}
	return box, nil
}

// TextFrame 将对象Boundary逆变换到本地坐标并返回轴对齐边界
// 直角旋转与翻转不改变本地段落宽度
// 返回: Box 对象本地坐标中的边界, error 错误信息
func (obj TextObject) TextFrame() (Box, error) {
	box, err := creationBox(obj.Boundary)
	if err != nil {
		return Box{}, err
	}
	if obj.CTM != "" {
		if _, err := creationNumbers(obj.CTM, 6); err != nil {
			return Box{}, err
		}
	}
	m, ok := NewMatrix(obj.CTM).Invert()
	if !ok {
		return Box{}, fmt.Errorf("text transform is not invertible")
	}
	frame := m.TransformBox(Box{W: box.W, H: box.H})
	if !finite(frame.X) || !finite(frame.Y) || !finite(frame.W) || !finite(frame.H) || frame.W <= 0 || frame.H <= 0 {
		return Box{}, fmt.Errorf("text frame exceeds finite range")
	}
	return frame, nil
}

// ResizeTextFrame 调整文字本地坐标的左侧偏移及宽度，保留页面方向；重新排版后通过UpdateObject提交
// 支持轴向缩放、直角旋转与镜像，不支持斜切或其他角度旋转
// 入参: offset 本地左侧位移, width 新的本地排版宽度，单位为毫米
// 返回: TextObject 调整后的文字对象, error 错误信息
func (obj TextObject) ResizeTextFrame(offset, width float64) (TextObject, error) {
	frame, err := obj.TextFrame()
	if err != nil {
		return TextObject{}, err
	}
	if !matrixAxisAligned(NewMatrix(obj.CTM)) {
		return TextObject{}, fmt.Errorf("text frame resizing requires an axis-aligned transform")
	}
	if !finite(offset) || !finite(width) || width <= 0 {
		return TextObject{}, fmt.Errorf("text frame requires a finite offset and a positive width")
	}
	boundary, _ := ParseBox(obj.Boundary)
	m := TranslationMatrix(boundary.X, boundary.Y).Multiply(NewMatrix(obj.CTM))
	frame.X += offset
	frame.W = width
	box := m.TransformBox(frame)
	if !finite(box.X) || !finite(box.Y) || !finite(box.W) || !finite(box.H) || box.W <= 0 || box.H <= 0 {
		return TextObject{}, fmt.Errorf("resized text frame exceeds finite range")
	}
	obj.CTM = TranslationMatrix(-box.X, -box.Y).Multiply(m).Multiply(TranslationMatrix(offset, 0)).String()
	if _, err := creationNumbers(obj.CTM, 6); err != nil {
		return TextObject{}, err
	}
	obj.Boundary = editorBoxString(box)
	return obj, nil
}

// transformObject 对原有复杂对象仅更新变换，不重建其文字、画刷或其他局部属性
// 入参: object 对象, dx 页面横向位移, dy 页面纵向位移, scale 缩放比例
// 返回: GraphicObject 新对象, error 错误信息
func (e *Editor) transformObject(object GraphicObject, dx, dy, scale float64) (GraphicObject, error) {
	if object.Type == "ImageObject" && scale != 1 && imageTransformNeedsContainer(object.ImageObject, Matrix{a: scale, d: scale}) {
		return e.transformMatrix(object, Matrix{a: scale, d: scale, e: dx, f: dy})
	}
	if origin := e.objectOrigin(editorObjectID(object)); origin != nil && (!editorXMLSupported(origin.node) || origin.reason != nil) {
		return transformEditorMatrix(object, Matrix{a: scale, d: scale, e: dx, f: dy}), nil
	}
	return transformEditorObject(object, dx, dy, scale)
}

// orientObjects 更新Boundary与CTM，不重排文字或重采样图片
// 入参: page 页面索引, ids 对象标识, matrix 直角旋转或镜像矩阵
// 返回: error 错误信息
func (e *Editor) orientObjects(page int, ids []string, matrix Matrix) error {
	defer e.bindPageIndex(page)()
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil || len(objects) == 0 || matrix == IdentityMatrix() {
		return err
	}
	boxes, err := e.objectBounds(page, objects)
	if err != nil {
		return err
	}
	var box Box
	for _, item := range boxes {
		box = unionTextBox(box, item)
	}
	x, y := box.X+box.W/2, box.Y+box.H/2
	matrix = TranslationMatrix(x, y).Multiply(matrix).Multiply(TranslationMatrix(-x, -y))
	return e.transformObjects(page, objects, func(object GraphicObject) (GraphicObject, error) {
		return e.transformMatrix(object, matrix)
	})
}

// transformObjects 原子变换对象副本，失败不保留新复合资源及其标识
// 入参: page 页面索引, objects 选区快照, transform 单对象变换
// 返回: error 错误信息
func (e *Editor) transformObjects(page int, objects []GraphicObject, transform func(GraphicObject) (GraphicObject, error)) (err error) {
	defer e.bindPageIndex(page)()
	rollback := e.snapshotResources()
	defer func() {
		if err != nil {
			e.restoreResources(rollback)
		}
	}()
	after := make([]GraphicObject, len(objects))
	for i, object := range objects {
		object, err = cloneEditorObject(object)
		if err != nil {
			return err
		}
		after[i], err = transform(object)
		if err != nil {
			return err
		}
	}
	return e.updateObjects(page, after, true)
}

// transformMatrix 将带边框图片封装为标准复合资源后整体变换，不改变原边框及裁剪语义
// 入参: object 对象, matrix 页面变换
// 返回: GraphicObject 变换后的对象, error 错误信息
func (e *Editor) transformMatrix(object GraphicObject, matrix Matrix) (GraphicObject, error) {
	if object.Type != "ImageObject" || !imageTransformNeedsContainer(object.ImageObject, matrix) {
		return transformEditorMatrix(object, matrix), nil
	}
	origin := e.objectOrigin(object.ImageObject.ID)
	reader, err := e.reader(nil)
	if err != nil {
		return GraphicObject{}, err
	}
	defer reader.Close()
	renderer := e.newRenderer(reader)
	defer renderer.bindParsedResources(e.pageScope)()
	return e.transformImageResource(object, matrix, origin, renderer)
}

// objectStretchable 允许图片及纯图片资源独立调整宽高
// 入参: object 对象, visiting 当前资源链
// 返回: bool 是否支持独立宽高
func (e *Editor) objectStretchable(object GraphicObject, visiting map[string]bool) bool {
	if object.Type != "ImageObject" && (object.Type != "CompositeObject" || object.CompositeObject.ResourceID == "") {
		return false
	}
	return e.objectImagesOnly(object, visiting)
}

// objectImagesOnly 检查资源链中是否只有图片，保留原边框与裁剪语义
// 入参: object 对象, visiting 当前资源链
// 返回: bool 是否只包含图片
func (e *Editor) objectImagesOnly(object GraphicObject, visiting map[string]bool) bool {
	if object.Type == "ImageObject" {
		return true
	}
	if object.Type != "CompositeObject" {
		return false
	}
	id := object.CompositeObject.ResourceID
	if id == "" || visiting[id] {
		return false
	}
	visiting[id] = true
	defer delete(visiting, id)
	resource, err := e.compositeDefinition(id)
	if err != nil || resource.unit == nil || len(resource.unit.Objects) == 0 {
		return false
	}
	for _, child := range resource.unit.Objects {
		if !e.objectImagesOnly(child, visiting) {
			return false
		}
	}
	return true
}

// transformImageResource 将图片封装为复合资源，保留边框、裁剪及动作
// 入参: object 图片对象, matrix 变换, origin 原文来源，可为空, renderer 资源度量器
// 返回: GraphicObject 变换结果, error 错误信息
func (e *Editor) transformImageResource(object GraphicObject, matrix Matrix, origin *editorObjectOrigin, renderer *Renderer) (GraphicObject, error) {
	if err := e.prepareSourceIDs(); err != nil {
		return GraphicObject{}, err
	}
	box, err := creationBox(object.ImageObject.Boundary)
	if err != nil {
		return GraphicObject{}, err
	}
	visible, err := renderer.ObjectBounds(object, "")
	if err != nil {
		return GraphicObject{}, err
	}
	extent := unionTextBox(box, visible)
	child := cloneEditorData(object)
	childID, err := e.nextID()
	if err != nil {
		return GraphicObject{}, err
	}
	child.ImageObject.ID = childID
	child.ImageObject.Boundary = editorBoxString(Box{X: box.X - extent.X, Y: box.Y - extent.Y, W: box.W, H: box.H})
	var data []byte
	if origin == nil {
		data, err = editorObjectXML(child)
	} else {
		data, err = editorXMLObject(origin.data, origin.node, origin.object, child)
		if err == nil {
			data, err = editorXMLStandalone(data, origin.node)
		}
	}
	if err != nil {
		return GraphicObject{}, err
	}
	content, err := editorXMLContainer("Content", nil, data)
	if err != nil {
		return GraphicObject{}, err
	}
	id, err := e.nextID()
	if err != nil {
		return GraphicObject{}, err
	}
	attrs := ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: id}, {Name: xml.Name{Local: "Width"}, Value: ofdNumber(extent.W)}, {Name: xml.Name{Local: "Height"}, Value: ofdNumber(extent.H)}}
	data, err = editorXMLContainer("CompositeGraphicUnit", attrs, bytes.TrimPrefix(content, []byte(xml.Header)))
	if err != nil {
		return GraphicObject{}, err
	}
	data, err = editorXMLContainer("CompositeGraphicUnits", nil, bytes.TrimPrefix(data, []byte(xml.Header)))
	if err != nil {
		return GraphicObject{}, err
	}
	data, err = editorXMLContainer("Res", ofdAttrs{{Name: xml.Name{Local: "BaseLoc"}, Value: "."}}, bytes.TrimPrefix(data, []byte(xml.Header)))
	if err != nil {
		return GraphicObject{}, err
	}
	resource, err := e.compositeResource(id, data)
	if err != nil {
		return GraphicObject{}, err
	}
	resource.states = map[string]editorCompositeState{child.ImageObject.ID: object.state}
	e.resources = append(e.resources, resource)
	object = GraphicObject{Type: "CompositeObject", CompositeObject: CompositeObject{ID: object.ImageObject.ID, ResourceID: id, Boundary: editorBoxString(extent)}}
	return transformEditorMatrix(object, matrix), nil
}

// fitImage 按原像素比例和轴方向布局，适应使用变换后边界，填充使用逆变换后的框范围
// 入参: obj 图片对象副本, mode 为contain或cover
// 返回: error 错误信息
func (e *Editor) fitImage(obj *ImageObject, mode string) error {
	if mode != "contain" && mode != "cover" {
		return fmt.Errorf("invalid image fit %q", mode)
	}
	box, err := creationBox(obj.Boundary)
	if err != nil {
		return err
	}
	m, err := imageFitBasis(obj.CTM)
	if err != nil {
		return err
	}
	size, err := e.editorImage(obj.ResourceID)
	if err != nil {
		return err
	}
	w, h := float64(size.X), float64(size.Y)
	m.a, m.b, m.c, m.d = m.a*w, m.b*w, m.c*h, m.d*h
	full := m.TransformBox(Box{W: 1, H: 1})
	scale := math.Min(box.W/full.W, box.H/full.H)
	if mode == "cover" {
		inverse, _ := m.Invert()
		frame := inverse.TransformBox(Box{W: box.W, H: box.H})
		scale = math.Max(frame.W, frame.H)
	}
	m.a, m.b, m.c, m.d = m.a*scale, m.b*scale, m.c*scale, m.d*scale
	full = m.TransformBox(Box{W: 1, H: 1})
	m.e, m.f = (box.W-full.W)/2-full.X, (box.H-full.H)/2-full.Y
	values, original := m.Values(), NewMatrix(obj.CTM).Values()
	for _, value := range values {
		if !finite(value) {
			return fmt.Errorf("image fit exceeds finite range")
		}
	}
	if obj.CTM == "" || !slices.EqualFunc(values[:], original[:], func(a, b float64) bool {
		return math.Abs(a-b) <= 1e-12*max(box.W, box.H, math.Abs(a), math.Abs(b))
	}) {
		obj.CTM = m.String()
	}
	obj.Clips = nil
	if mode == "cover" {
		return cropImageObject(obj, box)
	}
	return nil
}
