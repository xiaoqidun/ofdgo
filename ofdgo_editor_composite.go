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
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"maps"
	"math"
	"slices"
	"strings"
)

// ObjectPath 定位页面顶层对象、模板页对象或注解外观内的成员，Children为从0开始的逐层绘制序号
// Template非空时定位对应模板页内容，ID留空，Children首个序号定位模板页按绘制顺序排列的图元
// Annotation非空时定位该注解的Appearance，ID留空
// Signature非空时ID定位该签名的StampAnnot，不包含内部成员
// 路径不依赖资源标识，几何变换、资源隔离及撤销重做不改变路径；成员增删或排序后需重新枚举
type ObjectPath struct {
	ID         string `json:"id"`
	Template   string `json:"template,omitempty"`
	Annotation string `json:"annotation,omitempty"`
	Signature  string `json:"signature,omitempty"`
	Children   []int  `json:"children,omitempty"`
}

// CompositeMember 复合对象的直接成员快照，Object包含有效样式，不用于整体替换原对象
// Bounds与Contours使用页面毫米坐标，StrokeScale为描边倍率，Matrix将对象局部坐标映射至页面
// Position表示当前范围内的直接容器位置，结构操作后需重新枚举
type CompositeMember struct {
	Object       GraphicObject
	Bounds       Box
	ImageBounds  Box
	Contours     []ObjectContour
	StrokeScale  float64
	Matrix       Matrix
	Capabilities ObjectCapabilities
	Position     ObjectPosition
	Transform    bool
	Cropped      bool
	pageScope    []*parsedRes
	templateID   string
}

// editorCompositeNode 保留原始XML及实例上下文，不修改共享资源
type editorCompositeNode struct {
	data            []byte
	node            *editorXML
	object          GraphicObject
	unit            *CompositeGraphicUnit
	pageID          string
	templateID      string
	parent          Matrix
	boundaryInCTM   bool
	defaults        *DrawParam
	drawParams      []string
	clip            *GeometryPath
	visible         bool
	alpha           *int
	ref             *editorCompositeNode
	children        []*editorCompositeNode
	subTemplates    []*editorCompositeNode
	orderedChildren []*editorCompositeNode
	pageScope       []*parsedRes
	expanded        bool
	changed         bool
	span            *editorXML
	owner           *editorCompositeNode
	patches         []editorXMLPatch
	index           int
	states          map[string]editorCompositeState
	inheritedStates map[string]editorCompositeState
	remaps          []map[string]string
	assignID        string
}

// editorCompositeState 保存内部对象的会话排版及可还原裁剪，不写入OFD
type editorCompositeState struct {
	layout *textLayout
	crop   *editorCompositeCrop
	origin [2]float64
}

// editorCompositeCrop 记录本次编辑新增的裁剪序号及原节点存在性
type editorCompositeCrop struct {
	indexes []int
	exists  bool
}

// editorResourceRollback 保存失败时需原子恢复的会话资源表快照
type editorResourceRollback struct {
	resources    int
	maxID        uint64
	idsReady     bool
	promoted     map[string]string
	images       map[string]image.Point
	resourceID   map[editorResourceKey]string
	pendingFonts map[string]bool
}

// newEditorCompositeNode 解析独立图形片段，保留全部原始属性
// 入参: data XML片段
// 返回: *editorCompositeNode 节点, error 错误信息
func newEditorCompositeNode(data []byte) (*editorCompositeNode, error) {
	node, err := parseEditorXML(data)
	if err != nil {
		return nil, err
	}
	var object GraphicObject
	var unit *CompositeGraphicUnit
	object.Type = node.name.Local
	switch object.Type {
	case "Page":
		object = GraphicObject{Type: "Page"}
	case "Appearance":
		var appearance Appearance
		err = xml.Unmarshal(data, &appearance)
		object = GraphicObject{Type: "CompositeObject", CompositeObject: &CompositeObject{Boundary: appearance.Boundary}}
		unit = &CompositeGraphicUnit{Objects: appearance.Objects, TextObject: appearance.TextObject, PathObject: appearance.PathObject, ImageObject: appearance.ImageObject, CompositeObject: appearance.CompositeObject}
	case "TextObject":
		object.TextObject = new(TextObject)
		err = xml.Unmarshal(data, object.TextObject)
	case "PathObject":
		object.PathObject = new(PathObject)
		err = xml.Unmarshal(data, object.PathObject)
	case "ImageObject":
		object.ImageObject = new(ImageObject)
		err = xml.Unmarshal(data, object.ImageObject)
	case "CompositeObject":
		object.CompositeObject = new(CompositeObject)
		err = xml.Unmarshal(data, object.CompositeObject)
	case "CompositeGraphicUnit":
		unit = new(CompositeGraphicUnit)
		err = xml.Unmarshal(data, unit)
	default:
		err = fmt.Errorf("unsupported composite member %q", object.Type)
	}
	return &editorCompositeNode{data: data, node: node, object: object, unit: unit}, err
}

// remapCompositeStates 随XML标识重映射会话记录，仅保留当前子树的对象
// 入参: states 原记录, ids 标识映射
// 返回: map[string]editorCompositeState 新记录
func remapCompositeStates(states map[string]editorCompositeState, ids map[string]string) map[string]editorCompositeState {
	var result map[string]editorCompositeState
	for id, next := range ids {
		if state, ok := states[id]; ok {
			if result == nil {
				result = make(map[string]editorCompositeState)
			}
			result[next] = state
		}
	}
	return result
}

// removeCompositeStates 清除子树旧记录，再由写入结果合并新记录
// 入参: states 目标记录, node 子树根节点
func removeCompositeStates(states map[string]editorCompositeState, node *editorXML) {
	delete(states, node.attr("ID"))
	for _, child := range node.children {
		removeCompositeStates(states, child)
	}
}

// compositeOrientation 将旋转或镜像中心移至选区中心
// 入参: box 选区, matrix 方向矩阵
// 返回: Matrix 页面变换
func compositeOrientation(box Box, matrix Matrix) Matrix {
	x, y := box.X+box.W/2, box.Y+box.H/2
	return TranslationMatrix(x, y).Multiply(matrix).Multiply(TranslationMatrix(-x, -y))
}

// transformCompositeOffsets 变换旧式内联复合成员的页面偏移，资源引用保持原坐标约定
// 入参: data 修改后的复合片段, matrix 页面变换
// 返回: []byte 同步内部边界及非随动裁剪后的片段, error 错误信息
func transformCompositeOffsets(data []byte, matrix Matrix) ([]byte, error) {
	root, err := parseEditorXML(data)
	if err != nil {
		return nil, err
	}
	var patches []editorXMLPatch
	var visit func(*editorXML) error
	visit = func(node *editorXML) error {
		for _, child := range node.children {
			switch child.name.Local {
			case "Content", "PageBlock", "CompositeObject", "CompositeGraphicUnit":
				if err := visit(child); err != nil {
					return err
				}
			case "TextObject", "PathObject", "ImageObject":
				fragment, err := editorXMLStandalone(data[child.start:child.end], child)
				if err != nil {
					return err
				}
				n, err := newEditorCompositeNode(fragment)
				if err != nil {
					return err
				}
				object := cloneEditorData(n.object)
				object = compositeBoundary(object, Matrix{a: matrix.a, b: matrix.b, c: matrix.c, d: matrix.d}, false)
				if clips := editorObjectClips(&object); *clips != nil && !(*clips).usesObjectMatrix() {
					*clips = transformObjectClips(*clips, TranslationMatrix(matrix.e, matrix.f))
				}
				fragment, err = editorXMLObject(n.data, n.node, n.object, object)
				if err != nil {
					return err
				}
				patches = append(patches, editorXMLPatch{child.start, child.end, fragment})
			}
		}
		return nil
	}
	if err = visit(root); err != nil {
		return nil, err
	}
	return editorPatchXML(data, patches), nil
}

// compositeBoundary 在边界参与和不参与父变换的坐标约定之间转换
// 入参: object 基本对象, parent 父矩阵, inward 是否转换到父坐标
// 返回: GraphicObject 转换后的对象
func compositeBoundary(object GraphicObject, parent Matrix, inward bool) GraphicObject {
	matrix := parent
	matrix.e, matrix.f = 0, 0
	if inward {
		matrix, _ = matrix.Invert()
	}
	boundary, _ := editorGeometry(object)
	box, _ := ParseBox(boundary)
	box.X, box.Y = matrix.a*box.X+matrix.c*box.Y, matrix.b*box.X+matrix.d*box.Y
	switch object.Type {
	case "TextObject":
		copied := *object.TextObject
		copied.Boundary = editorBoxString(box)
		object.TextObject = &copied
	case "PathObject":
		copied := *object.PathObject
		copied.Boundary = editorBoxString(box)
		object.PathObject = &copied
	case "ImageObject":
		copied := *object.ImageObject
		copied.Boundary = editorBoxString(box)
		object.ImageObject = &copied
	}
	return object
}

// editorResourceReferences 收集标准资源XML中的对象引用
// 入参: data 资源XML
// 返回: []string 引用标识, error 错误信息
func editorResourceReferences(data []byte) ([]string, error) {
	return editorResourceReferencesContext(nil, data)
}

// editorResourceReferencesContext 收集标准资源引用，在解析及遍历期间响应取消
// 入参: ctx 取消上下文，可为nil, data 资源XML
// 返回: []string 引用标识, error 解析或取消错误
func editorResourceReferencesContext(ctx context.Context, data []byte) ([]string, error) {
	root, err := parseEditorXMLContext(ctx, data)
	if err != nil {
		return nil, err
	}
	refs := make(map[string]bool)
	var collect func(*editorXML) error
	collect = func(node *editorXML) error {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if classifyOFDNamespace(node.name.Space) != ofdXMLUnknown {
			if node.name.Local == "Thumbnail" || node.name.Local == "Substitution" {
				if id := editorResourceID(editorImportText(data, node)); id != "" {
					refs[id] = true
				}
			}
			for _, attr := range node.attrs {
				if attr.Name.Space == "" && editorObjectReference(attr.Name.Local) {
					refs[attr.Value] = true
				}
			}
		}
		for _, child := range node.children {
			if err := collect(child); err != nil {
				return err
			}
		}
		return nil
	}
	if err := collect(root); err != nil {
		return nil, err
	}
	normalizeResourceReferences(refs)
	result := slices.Sorted(maps.Keys(refs))
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// collectCompositeReferences 收集复合对象引用的新资源
// 入参: composite 复合对象, used 引用集合
func collectCompositeReferences(composite CompositeObject, used map[string]bool) {
	used[composite.ResourceID] = true
	used[composite.DrawParam] = true
}

// compositeNodePageScope 获取复合节点实际所属页面或模板的局部资源作用域
// 入参: node 复合节点
// 返回: []*parsedRes 局部资源列表
func compositeNodePageScope(node *editorCompositeNode) []*parsedRes {
	if node == nil {
		return nil
	}
	if node.owner != nil && node.owner.object.Type == "Page" {
		return node.owner.pageScope
	}
	return node.pageScope
}

// compositeNodeInUnit 判断复合节点是否位于CompositeGraphicUnit资源定义内部
// 入参: node 复合节点
// 返回: bool 是否处于复合图形单元内部
func compositeNodeInUnit(node *editorCompositeNode) bool {
	if node == nil {
		return false
	}
	for cur := node.owner; cur != nil; cur = cur.owner {
		if cur.object.Type == "CompositeGraphicUnit" {
			return true
		}
	}
	return false
}

// CompositeObjects 枚举复合对象的直接可绘制成员，资源引用层不占用路径层级
// 入参: page 页面索引, path 复合对象路径
// 返回: []CompositeMember 按绘制顺序排列的成员, error 错误信息
func (e *Editor) CompositeObjects(page int, path ObjectPath) ([]CompositeMember, error) {
	return e.CompositeObjectsContext(context.Background(), page, path)
}

// CompositeObjectsContext 按Context取消枚举复合对象的直接可绘制成员，资源引用层不占用路径层级
// 入参: ctx 取消Context，nil使用后台Context, page 页面索引, path 复合对象路径
// 返回: []CompositeMember 按绘制顺序排列的成员, error 路径、度量或取消错误
func (e *Editor) CompositeObjectsContext(ctx context.Context, page int, path ObjectPath) ([]CompositeMember, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	restore, err := e.bindPageIndexContext(ctx, page)
	if err != nil {
		return nil, err
	}
	defer restore()
	_, renderer, _, members, cleanup, err := e.compositeScopeContext(ctx, page, path)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	return e.measureCompositeMembersContext(ctx, renderer, members)
}

// CompositeObject 读取指定内部成员，仅度量该成员并保留完整容器位置
// 入参: page 页面索引, path 父复合路径, index 成员序号
// 返回: CompositeMember 独立成员快照, error 错误信息
func (e *Editor) CompositeObject(page int, path ObjectPath, index int) (CompositeMember, error) {
	members, err := e.CompositeObjectsAt(page, path, []int{index})
	if err != nil {
		return CompositeMember{}, err
	}
	return members[0], nil
}

// CompositeObjectsAt 按输入顺序读取指定成员，一次解析范围且仅度量选区
// 入参: page 页面索引, path 父复合路径, indexes 不重复的成员序号
// 返回: []CompositeMember 独立成员快照, error 错误信息
func (e *Editor) CompositeObjectsAt(page int, path ObjectPath, indexes []int) ([]CompositeMember, error) {
	defer e.bindPageIndex(page)()
	_, renderer, _, nodes, cleanup, err := e.compositeScopeContext(context.Background(), page, path)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	return e.measureCompositeSelection(renderer, nodes, indexes)
}

// TransformCompositeObjects 在页面坐标中等比缩放并平移内部选区，只隔离被修改实例的资源
// 入参: page 页面索引, path 父复合对象路径, indexes 成员序号, dx 横向位移, dy 纵向位移, scale 正缩放比例
// 返回: error 错误信息
func (e *Editor) TransformCompositeObjects(page int, path ObjectPath, indexes []int, dx, dy, scale float64) error {
	if !finite(dx) || !finite(dy) || !finite(scale) || scale <= 0 {
		return fmt.Errorf("invalid composite transform")
	}
	return e.changeCompositeObjects(page, path, indexes, func(Box) Matrix { return Matrix{a: scale, d: scale, e: dx, f: dy} })
}

// TransformCompositeObjectsMatrix 对内部选区施加可逆页面仿射变换，只隔离被修改实例的资源
// 入参: page 页面索引, path 父复合对象路径, indexes 成员序号, matrix 有限可逆页面变换
// 返回: error 错误信息
func (e *Editor) TransformCompositeObjectsMatrix(page int, path ObjectPath, indexes []int, matrix Matrix) error {
	if _, ok := matrix.Invert(); !ok {
		return fmt.Errorf("composite transform must be finite and invertible")
	}
	return e.changeCompositeObjects(page, path, indexes, func(Box) Matrix { return matrix })
}

// RotateCompositeObjects 绕内部选区的可见中心旋转，提交一次撤销记录
// 入参: page 页面索引, path 父复合对象路径, indexes 成员序号, degrees 顺时针角度
// 返回: error 错误信息
func (e *Editor) RotateCompositeObjects(page int, path ObjectPath, indexes []int, degrees int) error {
	return e.RotateCompositeObjectsAngle(page, path, indexes, float64(degrees))
}

// RotateCompositeObjectsAngle 绕内部选区的可见中心按任意角度旋转，提交一次撤销记录
// 入参: page 页面索引, path 父复合对象路径, indexes 成员序号, degrees 顺时针角度，单位为度
// 返回: error 错误信息
func (e *Editor) RotateCompositeObjectsAngle(page int, path ObjectPath, indexes []int, degrees float64) error {
	m, err := editorRotationAngle(degrees)
	if err != nil {
		return err
	}
	return e.orientCompositeObjects(page, path, indexes, m)
}

// FlipCompositeObjects 绕内部选区的可见中心镜像
// 入参: page 页面索引, path 父复合对象路径, indexes 成员序号, axis 为horizontal或vertical
// 返回: error 错误信息
func (e *Editor) FlipCompositeObjects(page int, path ObjectPath, indexes []int, axis string) error {
	m, err := editorFlip(axis)
	if err != nil {
		return err
	}
	return e.orientCompositeObjects(page, path, indexes, m)
}

// orientCompositeObjects 校验内部选区具有可见边界后绕中心施加旋转或镜像
// 入参: page 页面索引, path 父复合对象路径, indexes 成员序号, m 线性旋转或镜像矩阵
// 返回: error 错误信息
func (e *Editor) orientCompositeObjects(page int, path ObjectPath, indexes []int, m Matrix) error {
	return e.editCompositeObjects(page, path, indexes, func(renderer *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		var box Box
		for i := range nodes {
			if !members[i].Capabilities.Transform {
				return members[i].Capabilities.editError()
			}
			box = unionTextBox(box, members[i].Bounds)
		}
		if m == IdentityMatrix() {
			return nil
		}
		if box.W <= 0 || box.H <= 0 {
			return fmt.Errorf("composite selection has no visible bounds")
		}
		matrix := compositeOrientation(box, m)
		for _, node := range nodes {
			if err := e.transformCompositeMember(renderer, node, matrix); err != nil {
				return err
			}
		}
		return nil
	})
}

// ResizeCompositeObjects 按内部选区范围计算变换，图片及纯图片资源支持独立宽高，描边遵循OFD变换规则
// 入参: page 页面索引, path 父复合对象路径, indexes 成员序号, box 页面毫米目标范围
// 返回: error 错误信息
func (e *Editor) ResizeCompositeObjects(page int, path ObjectPath, indexes []int, box Box) error {
	if err := validateCreationBox(box); err != nil {
		return err
	}
	return e.editCompositeObjects(page, path, indexes, func(renderer *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		var before Box
		for _, member := range members {
			if !member.Capabilities.Transform {
				return member.Capabilities.editError()
			}
			before = unionTextBox(before, member.Bounds)
		}
		if before.W <= 0 || before.H <= 0 {
			return fmt.Errorf("selection has no visible bounds")
		}
		sx, sy := box.W/before.W, box.H/before.H
		uniform := math.Abs(sx-sy) <= 1e-9*math.Max(sx, sy)
		if !uniform {
			for _, node := range nodes {
				if !e.objectStretchable(node.object, make(map[string]bool)) {
					return fmt.Errorf("nonuniform resizing requires images or image-only groups")
				}
			}
		} else {
			sy = sx
		}
		matrix := Matrix{a: sx, d: sy, e: box.X - before.X*sx, f: box.Y - before.Y*sy}
		for _, node := range nodes {
			if err := e.transformCompositeMember(renderer, node, matrix); err != nil {
				return err
			}
		}
		return nil
	})
}

// StyleCompositeObjects 原子修改成员显隐、透明度及文字、路径的填充和描边
// 不重排文字，不改写继承参数；显式实线覆盖原虚线继承
// 入参: page 页面索引, path 父路径, indexes 成员序号, style 待修改属性，线宽、虚线长度及偏移使用页面毫米
// 返回: error 错误信息
func (e *Editor) StyleCompositeObjects(page int, path ObjectPath, indexes []int, style ObjectStyle) error {
	if style.DashPattern != nil {
		if err := validateEditorStroke(PathObject{DashPattern: *style.DashPattern}); err != nil {
			return err
		}
	}
	return e.editCompositeObjects(page, path, indexes, func(renderer *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		paint := style.Fill != nil || style.Stroke != nil || style.FillColor != nil || style.StrokeColor != nil || style.LineWidth != nil || style.MiterLimit != nil || style.DashPattern != nil || style.DashOffset != nil || style.Cap != nil || style.Join != nil
		for i, node := range nodes {
			capability := members[i].Capabilities
			if paint && !capability.Paint || (paint || style.Alpha != nil) && !capability.Transform {
				return fmt.Errorf("composite member %d cannot accept this style: %w", indexes[i], capability.editError())
			}
			local := style
			var painted PathObject
			switch members[i].Object.Type {
			case "TextObject":
				painted = members[i].Object.TextObject.pathStyle()
			case "PathObject":
				painted = *members[i].Object.PathObject
			}
			if members[i].Object.Type == "TextObject" || members[i].Object.Type == "PathObject" {
				local.FillColor = editorStyleColor(style.FillColor, painted.FillColor)
				local.StrokeColor = (*StrokeColor)(editorStyleColor((*FillColor)(style.StrokeColor), (*FillColor)(painted.StrokeColor)))
				strokeScale := safeStrokeScale(members[i].StrokeScale)
				if style.LineWidth != nil {
					width := *style.LineWidth / strokeScale
					local.LineWidth = &width
				}
				if style.DashPattern != nil {
					dash, err := scaleTextNumbers(*style.DashPattern, 1/strokeScale)
					if err != nil {
						return err
					}
					local.DashPattern = &dash
				}
				if style.DashOffset != nil {
					offset := *style.DashOffset / strokeScale
					local.DashOffset = &offset
				}
			}
			restoreNode := e.bindCompositeNodeScope(renderer, node)
			object, err := e.styleObject(node.object, local)
			restoreNode()
			if err != nil {
				return err
			}
			if err := node.update(object); err != nil {
				return err
			}
		}
		return nil
	})
}

// AlignCompositeObjects 将内部多选成员对齐至选区边界，单选时对齐页面
// 入参: page 页面索引, path 父路径, indexes 成员序号, alignment 为left、center、right、top、middle或bottom
// 返回: error 错误信息
func (e *Editor) AlignCompositeObjects(page int, path ObjectPath, indexes []int, alignment string) error {
	if !slices.Contains([]string{"left", "center", "right", "top", "middle", "bottom"}, alignment) {
		return fmt.Errorf("invalid alignment %q", alignment)
	}
	return e.arrangeCompositeObjects(page, path, indexes, func(boxes []Box) ([]Matrix, error) {
		var target Box
		if len(boxes) == 1 {
			var err error
			target, err = e.pageAreaBox(page)
			if err != nil {
				return nil, err
			}
		} else {
			for _, box := range boxes {
				target = unionTextBox(target, box)
			}
		}
		matrices := make([]Matrix, len(boxes))
		for i, box := range boxes {
			matrices[i] = editorAlignment(box, target, alignment)
		}
		return matrices, nil
	})
}

// DistributeCompositeObjects 按可见范围等距分布内部成员，固定两端并保留绘制顺序
// 入参: page 页面索引, path 父路径, indexes 成员序号, axis 为horizontal或vertical
// 返回: error 错误信息
func (e *Editor) DistributeCompositeObjects(page int, path ObjectPath, indexes []int, axis string) error {
	if axis != "horizontal" && axis != "vertical" {
		return fmt.Errorf("invalid distribution axis %q", axis)
	}
	return e.arrangeCompositeObjects(page, path, indexes, func(boxes []Box) ([]Matrix, error) {
		positions := make([]editorObjectPosition, len(indexes))
		for i, index := range indexes {
			positions[i].index = index
		}
		return editorDistribution(boxes, positions, axis)
	})
}

// measureCompositeSelection 复用已解析范围，按输入索引度量成员并保留容器位置
// 入参: renderer 资源渲染器, nodes 范围内全部成员, indexes 不重复的成员序号
// 返回: []CompositeMember 独立成员快照, error 索引或度量错误
func (e *Editor) measureCompositeSelection(renderer *Renderer, nodes []*editorCompositeNode, indexes []int) ([]CompositeMember, error) {
	selected := make([]*editorCompositeNode, len(indexes))
	seen := make(map[int]bool, len(indexes))
	for i, index := range indexes {
		if index < 0 || index >= len(nodes) || seen[index] {
			return nil, fmt.Errorf("invalid composite member index %d", index)
		}
		seen[index] = true
		selected[i] = nodes[index]
	}
	positions := make([]ObjectPosition, len(nodes))
	containers := make(map[*editorXML]ObjectPosition)
	for i, node := range nodes {
		position := containers[node.span.parent]
		if position.Count == 0 {
			position.Container = fmt.Sprint(i)
		}
		positions[i] = ObjectPosition{Container: position.Container, Index: position.Count}
		position.Count++
		containers[node.span.parent] = position
	}
	members, err := e.measureCompositeMembers(renderer, selected)
	if err != nil {
		return nil, err
	}
	for i, index := range indexes {
		members[i].Position = positions[index]
		members[i].Position.Count = containers[nodes[index].span.parent].Count
	}
	return members, nil
}

// compositeScope 加载所需的复合路径及直接成员，返回可独立关闭的预览阅读器，不展开无关子树
// 入参: page 页面索引, path 复合对象路径
// 返回: *Reader 预览读取器, *Renderer 度量器, *editorCompositeNode 顶层节点, []*editorCompositeNode 成员, error 错误信息
func (e *Editor) compositeScope(page int, path ObjectPath) (*Reader, *Renderer, *editorCompositeNode, []*editorCompositeNode, error) {
	reader, renderer, root, members, _, err := e.compositeScopeContext(context.Background(), page, path)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if e.source != nil && reader == e.source.reader {
		safe := cloneEditorReader(reader)
		if renderer != nil {
			renderer.reader = safe
		}
		reader = safe
	}
	return reader, renderer, root, members, nil
}

// compositeScopeContext 按Context取消加载所需的复合路径及直接成员，满足只读条件时复用源Reader
// 入参: ctx 取消Context, page 页面索引, path 复合对象路径
// 返回: *Reader 预览读取器, *Renderer 度量器, *editorCompositeNode 顶层节点, []*editorCompositeNode 成员, func() 清理函数, error 错误信息
func (e *Editor) compositeScopeContext(ctx context.Context, page int, path ObjectPath) (*Reader, *Renderer, *editorCompositeNode, []*editorCompositeNode, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, nil, nil, err
	}
	restore, err := e.bindPageIndexContext(ctx, page)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	defer restore()
	if path.Signature != "" {
		return nil, nil, nil, nil, nil, fmt.Errorf("signature appearances have no editable children")
	}
	if path.Template != "" {
		return e.templateScopeContext(ctx, page, path)
	}
	if path.Annotation != "" {
		reader, renderer, root, members, err := e.annotationScope(page, path)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		if renderer != nil {
			renderer.pageContext = ctx
		}
		return reader, renderer, root, members, func() { _ = reader.Close() }, nil
	}
	layer, index, err := e.findObject(page, path.ID)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	object := layer.Objects[index]
	origin := e.objectOrigin(path.ID)
	var data []byte
	if origin == nil {
		data, err = editorObjectXML(object)
	} else {
		data, err = editorXMLObject(origin.data, origin.node, origin.object, object)
		if err == nil {
			data, err = editorXMLStandalone(data, origin.node)
		}
	}
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	root, err := newEditorCompositeNode(data)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	root.node.parent = &editorXML{name: xml.Name{Local: "Layer"}, attrs: []xml.Attr{{Name: xml.Name{Local: "ID"}, Value: layer.ID}, {Name: xml.Name{Local: "DrawParam"}, Value: layer.DrawParam}}, parent: &editorXML{name: xml.Name{Local: "Content"}}}
	root.pageID = e.pages[page].ID
	if object.Type == "CompositeObject" {
		root.setStates(object.CompositeObject.states)
	}
	var reader *Reader
	cleanup := func() {}
	if e.canReuseSourceReader() {
		reader = e.source.reader
	} else {
		reader, err = e.readerContext(ctx, nil)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		cleanup = func() { _ = reader.Close() }
	}
	content, err := reader.PageContentByIndexContext(ctx, page)
	if err != nil {
		cleanup()
		return nil, nil, nil, nil, nil, err
	}
	renderer := e.newRenderer(reader)
	renderer.pageContext = ctx
	renderer.bindPageResources(content)
	root.parent, root.visible, root.defaults = IdentityMatrix(), true, renderer.drawParamDefaults(layer.DrawParam, nil)
	root.drawParams = []string{layer.DrawParam}
	scope := root
	for depth := 0; ; depth++ {
		if err = ctx.Err(); err != nil {
			break
		}
		var members []*editorCompositeNode
		members, err = e.compositeMembers(scope, reader, renderer, make(map[string]bool))
		if err != nil {
			break
		}
		if depth == len(path.Children) {
			for i, member := range members {
				member.index = i
			}
			return reader, renderer, root, members, cleanup, nil
		}
		i := path.Children[depth]
		if i < 0 || i >= len(members) {
			err = fmt.Errorf("composite member index %d out of range", i)
			break
		}
		scope = members[i]
	}
	cleanup()
	return nil, nil, nil, nil, nil, err
}

// compositeMembers 展开当前复合实例的资源引用与直接绘制成员
// 入参: n 当前节点, reader 资源读取器, renderer 渲染上下文, visiting 当前资源链
// 返回: []*editorCompositeNode 成员, error 错误信息
func (e *Editor) compositeMembers(n *editorCompositeNode, reader *Reader, renderer *Renderer, visiting map[string]bool) ([]*editorCompositeNode, error) {
	if n.object.Type != "CompositeObject" && n.object.Type != "CompositeGraphicUnit" {
		return nil, fmt.Errorf("object is not composite")
	}
	if !n.expanded {
		matrix := n.parent
		clip := n.clip
		defaults := n.defaults
		drawParams := slices.Clone(n.drawParams)
		visible := n.visible
		alpha := n.alpha
		var err error
		if n.object.Type == "CompositeObject" {
			c := n.object.CompositeObject
			box, _ := ParseBox(c.Boundary)
			boundary := n.parent.Multiply(TranslationMatrix(box.X, box.Y))
			matrix = boundary.Multiply(NewMatrix(c.CTM))
			clips, clipMatrix := c.Clips, matrix
			if !clips.usesObjectMatrix() {
				clipMatrix = boundary
			}
			if c.Boundary != "" {
				clip, err = renderer.geometryExtentClip(box.W, box.H, boundary, clip)
				if err != nil {
					return nil, err
				}
			}
			if clips != nil {
				geometry, err := renderer.Geometry()
				if err != nil {
					return nil, err
				}
				clip, err = geometry.Clip(renderer, clips, clipMatrix, clip)
				if err != nil {
					return nil, err
				}
			}
			defaults = renderer.compositeObjectDefaults(*c, n.defaults)
			drawParams = append(drawParams, c.DrawParam)
			visible = n.visible && (c.Visible == nil || *c.Visible)
			alpha = mergeAlpha(n.alpha, c.Alpha)
			if c.ResourceID != "" {
				var name string
				if renderer != nil {
					for i := len(renderer.pageResources) - 1; i >= 0; i-- {
						if parsed := renderer.pageResources[i]; parsed != nil && parsed.path != "" && parsedHasResource(parsed, c.ResourceID, "CompositeGraphicUnit") {
							name = parsed.path
							break
						}
					}
				}
				if name == "" {
					name, _ = reader.resourceFileByKind("CompositeGraphicUnit", c.ResourceID)
				}
				if name == "" {
					name, _ = e.sourceResourceFile(c.ResourceID, "CompositeGraphicUnit")
				}
				if name == "" {
					return nil, fmt.Errorf("composite resource %q not found", c.ResourceID)
				}
				data, err := reader.readFile(name)
				if err != nil {
					return nil, err
				}
				root, err := parseEditorXML(data)
				if err != nil {
					return nil, err
				}
				resource := editorResourceNode(root, "CompositeGraphicUnits", "CompositeGraphicUnit", c.ResourceID)
				if resource == nil {
					return nil, fmt.Errorf("composite resource %q not found", c.ResourceID)
				}
				fragment, err := editorXMLFragment(data, resource)
				if err != nil {
					return nil, err
				}
				n.ref, err = newEditorCompositeNode(fragment)
				if err != nil {
					return nil, err
				}
				states := maps.Clone(n.inheritedStates)
				for _, resource := range e.resources {
					if sameResourceID(resource.composite, c.ResourceID) {
						if states == nil {
							states = maps.Clone(resource.states)
						} else {
							maps.Copy(states, resource.states)
						}
						break
					}
				}
				n.ref.pageID = n.pageID
				n.ref.templateID = n.templateID
				n.ref.pageScope = n.pageScope
				n.ref.setStates(states)
				n.ref.parent, n.ref.boundaryInCTM, n.ref.defaults, n.ref.clip, n.ref.visible = matrix, true, defaults, clip, visible
				n.ref.drawParams = drawParams
				n.ref.alpha = alpha
			}
		} else if n.unit != nil {
			clip, err = renderer.compositeExtentClip(*n.unit, matrix, clip)
			if err != nil {
				return nil, err
			}
		}
		var collect func(*editorXML) error
		collect = func(container *editorXML) error {
			for _, child := range container.children {
				if classifyOFDNamespace(child.name.Space) == ofdXMLUnknown {
					continue
				}
				switch child.name.Local {
				case "Content", "PageBlock":
					if err := collect(child); err != nil {
						return err
					}
				case "TextObject", "PathObject", "ImageObject", "CompositeObject", "CompositeGraphicUnit":
					data, err := editorXMLFragment(n.data, child)
					if err != nil {
						return err
					}
					item, err := newEditorCompositeNode(data)
					if err != nil {
						return err
					}
					item.pageID = n.pageID
					item.templateID = n.templateID
					item.pageScope = n.pageScope
					mergedStates := n.states
					if len(n.inheritedStates) != 0 {
						mergedStates = maps.Clone(n.inheritedStates)
						maps.Copy(mergedStates, n.states)
					}
					item.setStates(mergedStates)
					e.restoreCompositeNodeTextLayout(item)
					item.parent, item.boundaryInCTM, item.defaults, item.clip, item.visible, item.span = matrix, n.boundaryInCTM, defaults, clip, visible, child
					item.drawParams = drawParams
					item.alpha = alpha
					item.owner = n
					n.children = append(n.children, item)
				}
			}
			return nil
		}
		if err := collect(n.node); err != nil {
			return nil, err
		}
		n.expanded = true
	}
	var result []*editorCompositeNode
	if n.ref != nil {
		id := n.object.CompositeObject.ResourceID
		if key := editorResourceID(id); key != "" {
			id = key
		}
		if visiting[id] {
			return nil, fmt.Errorf("cyclic composite resource %q", id)
		}
		visiting[id] = true
		members, err := e.compositeMembers(n.ref, reader, renderer, visiting)
		delete(visiting, id)
		if err != nil {
			return nil, err
		}
		result = append(result, members...)
	}
	return append(result, n.children...), nil
}

// measureCompositeMembers 按父变换、裁剪和继承样式度量成员，透明与隐藏对象保留选区，未着色路径按轮廓度量
// 入参: renderer 渲染器, nodes 成员
// 返回: []CompositeMember 独立快照及操作能力, error 度量错误
func (e *Editor) measureCompositeMembers(renderer *Renderer, nodes []*editorCompositeNode) ([]CompositeMember, error) {
	return e.measureCompositeMembersContext(context.Background(), renderer, nodes)
}

// measureCompositeMembersContext 按Context取消与父变换、裁剪和继承样式度量成员
// 入参: ctx 取消Context, renderer 渲染器, nodes 成员
// 返回: []CompositeMember 独立快照及操作能力, error 度量或取消错误
func (e *Editor) measureCompositeMembersContext(ctx context.Context, renderer *Renderer, nodes []*editorCompositeNode) ([]CompositeMember, error) {
	return e.measureCompositeMembersOptionsContext(ctx, renderer, nodes, true, false)
}

// measureCompositeMembersOptionsContext 按Context取消与可选轮廓及仅文字能力模式度量复合对象成员
// 入参: ctx 取消Context, renderer 渲染器, nodes 成员, contours 是否生成碰撞轮廓, textOnly 是否仅为文字对象计算完整能力
// 返回: []CompositeMember 独立快照及操作能力, error 度量或取消错误
func (e *Editor) measureCompositeMembersOptionsContext(ctx context.Context, renderer *Renderer, nodes []*editorCompositeNode, contours, textOnly bool) ([]CompositeMember, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if renderer != nil {
		prevCtx := renderer.pageContext
		renderer.pageContext = ctx
		defer func() { renderer.pageContext = prevCtx }()
		prevScope := e.pageScope
		e.pageScope = renderer.pageResources
		defer func() { e.pageScope = prevScope }()
	}
	result := make([]CompositeMember, len(nodes))
	positions := make(map[*editorXML]ObjectPosition)
	orderable := make(map[*editorXML]bool)
	for _, node := range nodes {
		parent := node.span.parent
		position := positions[parent]
		if position.Count == 0 {
			position.Container = fmt.Sprint(node.index)
			orderable[parent] = editorContainerOrderable(parent)
		}
		position.Count++
		positions[parent] = position
	}
	for i, node := range nodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		activeScope := e.pageScope
		restoreNodeScope := e.bindCompositeNodeScope(renderer, node)
		if node.templateID != "" {
			activeScope = compositeNodePageScope(node)
		}
		var bounds ObjectMeasurement
		object := node.object
		switch object.Type {
		case "TextObject":
			copied := *object.TextObject
			copied.Alpha = nil
			copied.Visible = nil
			object.TextObject = &copied
		case "PathObject":
			copied := *object.PathObject
			copied.Alpha = nil
			copied.Visible = nil
			if copied.Stroke != nil && !*copied.Stroke && (copied.Fill == nil || !*copied.Fill) {
				copied.Stroke = nil
			}
			object.PathObject = &copied
		case "ImageObject":
			copied := *object.ImageObject
			copied.Alpha = nil
			copied.Visible = nil
			object.ImageObject = &copied
		case "CompositeObject":
			copied := *object.CompositeObject
			copied.Alpha = nil
			copied.Visible = nil
			object.CompositeObject = &copied
		}
		if node.visible {
			var err error
			bounds, err = renderer.MeasureObject(object, MeasureOptions{Defaults: node.defaults, Parent: &node.parent, BoundaryInCTM: node.boundaryInCTM, Clip: node.clip, Contours: contours})
			if err != nil {
				restoreNodeScope()
				return nil, err
			}
		}
		if textOnly && node.object.Type != "TextObject" {
			position := positions[node.span.parent]
			result[i] = CompositeMember{Object: node.object, Bounds: bounds.Bounds, Matrix: node.matrix(true), Position: position, Transform: node.transformable(), pageScope: activeScope, templateID: node.templateID}
			position.Index++
			positions[node.span.parent] = position
			restoreNodeScope()
			continue
		}
		transform := node.transformable()
		capability := ObjectCapabilities{Transform: transform, Arrange: transform && bounds.Bounds.W > 0 && bounds.Bounds.H > 0,
			Delete: true, Copy: transform && editorXMLCopyable(node.node), Order: orderable[node.span.parent], ReplaceImage: node.object.Type == "ImageObject"}
		capability.Ungroup = transform && capability.Order && e.compositeUngroupable(node.node) && node.object.Type == "CompositeObject" && node.object.CompositeObject.ResourceID != ""
		capability.Stretch = transform && e.objectStretchable(node.object, make(map[string]bool))
		style, err := e.compositeMemberStyle(node)
		unsupportedColor := err != nil && editReason(err) == EditUnsupportedColor
		if style.Type == "" {
			style = cloneEditorData(node.object)
		}
		if !transform {
			capability.ReasonCode, capability.Reason = EditUnsupportedContainer, "composite member cannot be transformed"
		} else if err != nil {
			if unsupportedColor {
				capability.Paint = (node.object.Type == "TextObject" || node.object.Type == "PathObject") && e.editorPaintable(style)
			}
			if !capability.Paint {
				capability.ReasonCode, capability.Reason = editReason(err), err.Error()
			}
		} else {
			capability.Paint = e.editorPaintable(style)
		}
		styleOK := err == nil || unsupportedColor
		if transform && styleOK && node.object.Type == "TextObject" && editorXMLTextEditable(node.node) {
			capability.ReplaceFont = true
			text := cloneEditorData(style.TextObject)
			if err := e.prepareText(text); err != nil {
				capability.ReasonCode, capability.Reason = editReason(err), err.Error()
				errors.As(err, &capability.MissingGlyphs)
			} else {
				capability.TextContent = text.ReadDirection == 0 && text.CharDirection == 0 && (text.layout != nil || len(text.CGTransform) == 0 && !textHasComplexHorizontalOffsets(*text))
				if _, err := text.TextFrame(); err == nil {
					capability.Reflow = capability.TextContent
					capability.LayoutKnown = text.layout != nil
				}
			}
		}
		if transform && styleOK && node.object.Type == "TextObject" {
			capability.RewriteText = capability.TextContent
			if !capability.RewriteText {
				text := cloneEditorData(style.TextObject)
				capability.RewriteText = e.RewriteText(text, text.Text()) == nil
			}
		}
		var imageBounds Box
		cropped := false
		if node.object.Type == "ImageObject" && node.object.ImageObject != nil {
			localFull, imgErr := node.object.ImageObject.ImageBounds()
			if imgErr == nil {
				pageFull := node.matrix(true).TransformBox(Box{W: 1, H: 1})
				if finite(pageFull.X) && finite(pageFull.Y) && finite(pageFull.W) && finite(pageFull.H) && pageFull.W > 0 && pageFull.H > 0 {
					imageBounds = pageFull
				}
			}
			hasSessionCrop := node.states[editorObjectID(node.object)].crop != nil
			hasClips := node.object.ImageObject.Clips != nil && len(node.object.ImageObject.Clips.Clip) > 0
			localExceeds := false
			if imgErr == nil {
				if b, bErr := ParseBox(node.object.ImageObject.Boundary); bErr == nil && b.W > 0 && b.H > 0 {
					eps := math.Max(0.05, math.Max(localFull.W, localFull.H)*1e-3)
					localExceeds = localFull.X < b.X-eps || localFull.Y < b.Y-eps || localFull.X+localFull.W > b.X+b.W+eps || localFull.Y+localFull.H > b.Y+b.H+eps
				}
			}
			pageExceeds := false
			if node.clip == nil && imageBounds.W > 0 && imageBounds.H > 0 && bounds.Bounds.W > 0 && bounds.Bounds.H > 0 {
				eps := math.Max(0.05, math.Max(imageBounds.W, imageBounds.H)*1e-3)
				pageExceeds = imageBounds.X < bounds.Bounds.X-eps || imageBounds.Y < bounds.Bounds.Y-eps || imageBounds.X+imageBounds.W > bounds.Bounds.X+bounds.Bounds.W+eps || imageBounds.Y+imageBounds.H > bounds.Bounds.Y+bounds.Bounds.H+eps
			}
			cropped = hasSessionCrop || hasClips || localExceeds || pageExceeds
			if transform && bounds.Bounds.W > 0 && bounds.Bounds.H > 0 {
				clips := node.object.ImageObject.Clips
				_, capability.CropImage = node.matrix(clips.usesObjectMatrix()).Invert()
				_, fitErr := imageFitBasis(node.object.ImageObject.CTM)
				capability.FitImage = capability.CropImage && fitErr == nil
				capability.ResetCrop = cropped
			}
		}
		_, ctm := editorGeometry(node.object)
		matrix := node.parent.Multiply(NewMatrix(ctm))
		position := positions[node.span.parent]
		result[i] = CompositeMember{Object: style, Bounds: bounds.Bounds, ImageBounds: imageBounds, Contours: bounds.Contours, Matrix: node.matrix(true), StrokeScale: math.Sqrt(math.Abs(matrix.a*matrix.d - matrix.b*matrix.c)), Capabilities: capability, Position: position, Transform: transform, Cropped: cropped, pageScope: activeScope, templateID: node.templateID}
		position.Index++
		positions[node.span.parent] = position
		restoreNodeScope()
	}
	return result, nil
}

// compositeMemberStyle 解析成员的继承样式，忽略无效参数引用，仅在循环参数时阻断改色
// 入参: node 成员节点
// 返回: GraphicObject 有效外观, error 错误信息
func (e *Editor) compositeMemberStyle(node *editorCompositeNode) (GraphicObject, error) {
	for _, id := range node.drawParams {
		if _, err := e.editorDrawParamOptional(id, make(map[string]bool)); err != nil {
			return GraphicObject{}, err
		}
	}
	base := node.defaults
	if base == nil {
		base = &DrawParam{}
	}
	object, err := e.resolveEditorStyleDefaults(node.object, base)
	if (err == nil || editReason(err) == EditUnsupportedColor) && object.Type == "PathObject" && object.PathObject.LineWidth == 0 && !object.PathObject.LineWidthSet {
		object.PathObject.LineWidth = defaultPathLineWidth
	}
	return object, err
}

// arrangeCompositeObjects 按成员实际轮廓计算独立页面变换并提交一次历史记录
// 入参: page 页面索引, path 父路径, indexes 成员序号, arrange 排列计算
// 返回: error 错误信息
func (e *Editor) arrangeCompositeObjects(page int, path ObjectPath, indexes []int, arrange func([]Box) ([]Matrix, error)) error {
	return e.editCompositeObjects(page, path, indexes, func(renderer *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		boxes := make([]Box, len(members))
		for i, member := range members {
			if !member.Capabilities.Arrange {
				return fmt.Errorf("composite member has no editable bounds")
			}
			boxes[i] = member.Bounds
		}
		matrices, err := arrange(boxes)
		if err != nil {
			return err
		}
		for i, matrix := range matrices {
			if err := e.transformCompositeMember(renderer, nodes[i], matrix); err != nil {
				return err
			}
		}
		return nil
	})
}

// changeCompositeObjects 原子变换内部选区，沿改动路径复制共享资源
// 入参: page 页面索引, path 父路径, indexes 成员序号, transform 页面变换生成器
// 返回: error 错误信息
func (e *Editor) changeCompositeObjects(page int, path ObjectPath, indexes []int, transform func(Box) Matrix) error {
	return e.editCompositeObjects(page, path, indexes, func(renderer *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		var box Box
		for i := range nodes {
			if !members[i].Capabilities.Transform {
				return members[i].Capabilities.editError()
			}
			box = unionTextBox(box, members[i].Bounds)
		}
		matrix := transform(box)
		for _, node := range nodes {
			if err := e.transformCompositeMember(renderer, node, matrix); err != nil {
				return err
			}
		}
		return nil
	})
}

// transformCompositeMemberMatrices 在单次复合容器作用域内为多个成员各自应用独立变换矩阵，避免重复克隆资源
// 入参: page 零基页码, path 父容器路径, indexes 成员序号列表, matrices 对应变换矩阵列表
// 返回: error 校验或变换错误
func (e *Editor) transformCompositeMemberMatrices(page int, path ObjectPath, indexes []int, matrices []Matrix) error {
	if len(indexes) == 0 {
		return nil
	}
	return e.editCompositeObjects(page, path, indexes, func(renderer *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		for i := range nodes {
			if !members[i].Capabilities.Transform {
				return members[i].Capabilities.editError()
			}
		}
		for i, node := range nodes {
			if matrices[i] == IdentityMatrix() {
				continue
			}
			if err := e.transformCompositeMember(renderer, node, matrices[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

// editCompositeObjects 校验选区并原子提交成员改动，失败时回收本次分配的资源
// 入参: page 页面索引, path 父路径, indexes 成员序号, edit 修改回调
// 返回: error 错误信息
func (e *Editor) editCompositeObjects(page int, path ObjectPath, indexes []int, edit func(*Renderer, []*editorCompositeNode, []CompositeMember) error) (err error) {
	return e.editCompositeScope(page, path, func(renderer *Renderer, _ *editorCompositeNode, nodes []*editorCompositeNode) error {
		selected := make(map[int]bool)
		var selectedNodes []*editorCompositeNode
		for _, i := range indexes {
			if i < 0 || i >= len(nodes) || selected[i] {
				return fmt.Errorf("invalid composite selection")
			}
			selected[i] = true
			selectedNodes = append(selectedNodes, nodes[i])
		}
		if len(selected) == 0 {
			return nil
		}
		members, err := e.measureCompositeMembers(renderer, selectedNodes)
		if err != nil {
			return err
		}
		if path.Template != "" && len(selectedNodes) > 0 && selectedNodes[0].templateID != "" {
			sameTemplate := true
			for _, node := range selectedNodes[1:] {
				if !sameResourceID(node.templateID, selectedNodes[0].templateID) {
					sameTemplate = false
					break
				}
			}
			if sameTemplate {
				defer e.bindCompositeNodeScope(renderer, selectedNodes[0])()
			}
		}
		return edit(renderer, selectedNodes, members)
	})
}

// bindCompositeNodeScope 将编辑器与渲染器局部资源作用域切换至目标复合节点所属模板
// 入参: renderer 可选渲染器, node 目标复合节点
// 返回: func() 恢复原作用域的函数
func (e *Editor) bindCompositeNodeScope(renderer *Renderer, node *editorCompositeNode) func() {
	if node == nil || node.templateID == "" {
		return func() {}
	}
	scope := compositeNodePageScope(node)
	prev := e.pageScope
	e.pageScope = scope
	var restoreRenderer func()
	if renderer != nil {
		restoreRenderer = renderer.bindParsedResources(scope)
	}
	return func() {
		if restoreRenderer != nil {
			restoreRenderer()
		}
		e.pageScope = prev
	}
}

// snapshotResources 记录当前资源表状态用于操作失败或无变更时原子回滚
// 返回: editorResourceRollback 资源表快照
func (e *Editor) snapshotResources() editorResourceRollback {
	return editorResourceRollback{
		resources:    len(e.resources),
		maxID:        e.maxID,
		idsReady:     e.source != nil && e.source.idsReady,
		promoted:     maps.Clone(e.promoted),
		images:       maps.Clone(e.images),
		resourceID:   maps.Clone(e.resourceID),
		pendingFonts: maps.Clone(e.pendingFonts),
	}
}

// restoreResources 在操作失败或无变更时原子恢复会话资源表、待嵌入字体及最大标识
// 入参: state 操作前保存的资源表快照
func (e *Editor) restoreResources(state editorResourceRollback) {
	clear(e.resources[state.resources:])
	e.resources, e.maxID = e.resources[:state.resources], state.maxID
	e.promoted, e.images, e.resourceID, e.pendingFonts = state.promoted, state.images, state.resourceID, state.pendingFonts
	if e.source != nil {
		e.source.idsReady = state.idsReady
	}
}

// editCompositeScope 原子提交内部范围修改，支持向空容器粘贴并在失败或无变更时回收新增资源
// 入参: page 页面索引, path 父路径, edit 修改回调
// 返回: error 错误信息
func (e *Editor) editCompositeScope(page int, path ObjectPath, edit func(*Renderer, *editorCompositeNode, []*editorCompositeNode) error) (err error) {
	defer e.bindPageIndex(page)()
	_, renderer, root, nodes, cleanup, err := e.compositeScopeContext(context.Background(), page, path)
	if err != nil {
		return err
	}
	defer cleanup()
	if path.Template != "" {
		defer e.bindCompositeNodeScope(renderer, root.loadedScope(path.Children))()
	}
	rollback := e.snapshotResources()
	committed := false
	defer func() {
		if err != nil || !committed {
			e.restoreResources(rollback)
		}
	}()
	if err = e.prepareSourceIDs(); err != nil {
		return err
	}
	if err = edit(renderer, root, nodes); err != nil {
		return err
	}
	if path.Template != "" {
		var changed bool
		changed, err = e.writeTemplateTree(page, root)
		if err != nil || !changed {
			return err
		}
		committed = true
		return nil
	}
	data, changed, err := e.writeCompositeNode(root)
	if err != nil || !changed {
		return err
	}
	if path.Annotation != "" {
		err = e.remapStructureObjects(page, root.remaps, func() error {
			return e.writeAnnotationScope(page, path.Annotation, data, root.states)
		})
		committed = err == nil
		return err
	}
	next, err := newEditorCompositeNode(data)
	if err != nil {
		return err
	}
	next.setStates(root.states)
	if next.object.Type == "CompositeObject" {
		next.object.CompositeObject.states = next.states
	}
	origin := e.objectOrigin(path.ID)
	next.node.parent = root.node.parent
	updated := &editorObjectOrigin{data: data, node: next.node, object: next.object}
	if origin != nil {
		next.node.parent = origin.node.parent
		updated.page = origin.page
	}
	err = e.remapStructureObjects(page, root.remaps, func() error {
		return e.updateObjectOrigins(page, []GraphicObject{next.object}, true, map[string]*editorObjectOrigin{path.ID: updated})
	})
	committed = err == nil
	return err
}

// transformCompositeMember 将页面变换换算至成员坐标，保留边框及旧式边界约定
// 入参: renderer 渲染器, n 成员, matrix 页面变换
// 返回: error 错误信息
func (e *Editor) transformCompositeMember(renderer *Renderer, n *editorCompositeNode, matrix Matrix) (err error) {
	if matrix == IdentityMatrix() {
		return nil
	}
	defer e.bindCompositeNodeScope(renderer, n)()
	object := cloneEditorData(n.object)
	inverse, _ := n.parent.Invert()
	basic := object.Type != "CompositeObject" && object.Type != "CompositeGraphicUnit"
	if basic && !n.boundaryInCTM {
		object = compositeBoundary(object, n.parent, true)
	}
	local := inverse.Multiply(matrix).Multiply(n.parent)
	layerDrawParam := ""
	for i := len(n.drawParams) - 1; i >= 0; i-- {
		if n.drawParams[i] != "" {
			layerDrawParam = n.drawParams[i]
			break
		}
	}
	var unitExtent Box
	if object.Type == "CompositeObject" && n.ref != nil && n.ref.unit != nil && n.ref.unit.Width > 0 && n.ref.unit.Height > 0 {
		unitExtent = Box{W: n.ref.unit.Width, H: n.ref.unit.Height}
	}
	intrinsic, needsClipContainer := objectClippedByBoundary(object, local, renderer, layerDrawParam, unitExtent)
	if needsClipContainer || objectNeedsContainerTransform(object, local, renderer) {
		object.setCompositeState(n.states[editorObjectID(object)])
		origin := &editorObjectOrigin{data: n.data, node: n.node, object: n.object}
		object, err = e.transformObjectResource(object, local, origin, renderer, layerDrawParam)
		if err != nil {
			return err
		}
	} else {
		object = transformEditorMatrixWithExtent(object, local, intrinsic)
	}
	if basic && object.Type == n.object.Type && !n.boundaryInCTM {
		object = compositeBoundary(object, n.parent, false)
	}
	if err = validateEditorGeometry(object); err != nil {
		return err
	}
	n.data, err = editorXMLObject(n.data, n.node, n.object, object)
	if err != nil {
		return err
	}
	if !basic && !n.boundaryInCTM {
		n.data, err = transformCompositeOffsets(n.data, matrix)
		if err != nil {
			return err
		}
	}
	updated, err := newEditorCompositeNode(n.data)
	if err != nil {
		return err
	}
	n.node, n.object, n.unit, n.changed = updated.node, updated.object, updated.unit, true
	if n.object.Type == "TextObject" {
		if state, ok := n.states[editorObjectID(n.object)]; ok && state.layout != nil {
			n.object.TextObject.layout = state.layout
		}
	}
	return nil
}

// writeCompositeNode 保留原文逐级合并内部修改，仅复制发生变化的资源分支
// 内容变化的矢量资源移除旧缩略图和替换图，不影响原资源及其引用者
// 入参: node 实例节点
// 返回: []byte 新片段, bool 是否变化, error 错误信息
func (e *Editor) writeCompositeNode(node *editorCompositeNode) ([]byte, bool, error) {
	patches := slices.Clone(node.patches)
	states := maps.Clone(node.states)
	if states == nil {
		states = make(map[string]editorCompositeState)
	}
	for _, child := range node.children {
		data, changed, err := e.writeCompositeNode(child)
		if err != nil {
			return nil, false, err
		}
		if changed {
			if child.span.parent != nil {
				data, err = editorXMLStripInheritedNamespaces(data, child.span.parent)
				if err != nil {
					return nil, false, err
				}
			}
			patches = append(patches, editorXMLPatch{child.span.start, child.span.end, data})
			node.remaps = append(node.remaps, child.remaps...)
			removeCompositeStates(states, child.node)
			maps.Copy(states, child.states)
		}
	}
	changed := node.changed || len(patches) != 0
	if changed && node.node.name.Local == "CompositeGraphicUnit" {
		for _, name := range []string{"Thumbnail", "Substitution"} {
			if child := node.node.child(name); child != nil {
				patches = append(patches, editorXMLPatch{start: child.start, end: child.end})
			}
		}
	}
	data := editorPatchXML(node.data, patches)
	node.states = states
	if node.ref != nil {
		fragment, dirty, err := e.writeCompositeNode(node.ref)
		if err != nil {
			return nil, false, err
		}
		if dirty {
			node.remaps = append(node.remaps, node.ref.remaps...)
			id, err := e.addCompositeResource(fragment, node.ref.states)
			if err != nil {
				return nil, false, err
			}
			node.remaps = append(node.remaps, e.resources[len(e.resources)-1].objectIDs)
			root, err := parseEditorXML(data)
			if err != nil {
				return nil, false, err
			}
			after := node.object
			copiedComp := *after.CompositeObject
			copiedComp.ResourceID = id
			after.CompositeObject = &copiedComp
			data, err = editorXMLObject(data, root, node.object, after)
			if err != nil {
				return nil, false, err
			}
			changed = true
		}
	}
	if node.assignID != "" {
		parsed, err := parseEditorXML(data)
		if err != nil {
			return nil, false, err
		}
		patch, err := editorXMLAttributePatch(data, parsed, "ID", node.assignID)
		if err != nil {
			return nil, false, err
		}
		data = editorPatchXML(data, []editorXMLPatch{patch})
		changed = true
	}
	return data, changed, nil
}

// addCompositeResource 注册独立复合资源并重映射内部标识，保留未知XML
// 入参: data 复合资源片段, states 内部会话记录
// 返回: string 新资源标识, error 错误信息
func (e *Editor) addCompositeResource(data []byte, states map[string]editorCompositeState) (string, error) {
	root, err := parseEditorXML(data)
	if err != nil {
		return "", err
	}
	if !editorXMLCopyable(root) {
		return "", fmt.Errorf("composite contains unsupported identifiers")
	}
	ids := make(map[string]string)
	if err := e.collectCompositeIDs(root, ids); err != nil {
		return "", err
	}
	id := ids[editorResourceID(root.attr("ID"))]
	data, err = editorXMLRemapIDs(data, root, ids)
	if err != nil {
		return "", err
	}
	data, err = editorXMLContainer("CompositeGraphicUnits", nil, bytes.TrimPrefix(data, []byte(xml.Header)))
	if err != nil {
		return "", err
	}
	data, err = editorXMLContainer("Res", ofdAttrs{{Name: xml.Name{Local: "BaseLoc"}, Value: "."}}, bytes.TrimPrefix(data, []byte(xml.Header)))
	if err != nil {
		return "", err
	}
	resource, err := e.compositeResource(id, data)
	if err != nil {
		return "", err
	}
	resource.states = remapCompositeStates(states, ids)
	resource.objectIDs = ids
	e.resources = append(e.resources, resource)
	return id, nil
}

// compositeResource 记录生成复合资源的完整引用，从当前页局部作用域提升资源以消除跨页冲突
// 入参: id 资源标识, data 资源XML
// 返回: editorResource 资源, error 错误信息
func (e *Editor) compositeResource(id string, data []byte) (resource editorResource, err error) {
	if e.source != nil && len(e.pageScope) > 0 {
		rollback := e.snapshotResources()
		defer func() {
			if err != nil {
				e.restoreResources(rollback)
			}
		}()
		data, err = e.promoteScopeXMLToDocument(data, e.pageScope)
		if err != nil {
			return editorResource{}, err
		}
	}
	refs, err := editorResourceReferences(data)
	if err != nil {
		return editorResource{}, err
	}
	return editorResource{name: e.packageName("Res/Composites/Composite_" + id + ".xml"), data: data, composite: id, references: refs}, nil
}

// promoteScopeXMLToDocument 将XML片段引用的局部页面资源克隆提升为无冲突文档级资源并重写引用
// 入参: data XML数据, scope 当前页面局部资源作用域
// 返回: []byte 重写后的XML数据, error 资源读取、克隆或编码错误
func (e *Editor) promoteScopeXMLToDocument(data []byte, scope []*parsedRes) ([]byte, error) {
	if e.source == nil || len(scope) == 0 {
		return data, nil
	}
	initialRefs, err := editorResourceReferences(data)
	if err != nil || len(initialRefs) == 0 {
		return data, err
	}
	if err := e.prepareSourceIDs(); err != nil {
		return nil, err
	}
	if err := e.prepromoteSelfRelativeDrawParams(scope); err != nil {
		return nil, err
	}
	root, err := parseEditorXML(data)
	if err != nil {
		return nil, err
	}
	remapped, changed, err := e.remapXMLResources(data, root, scope, nil, true, make(map[string]bool))
	if err != nil {
		return nil, err
	}
	if changed {
		return remapped, nil
	}
	return data, nil
}

// prepromoteSelfRelativeDrawParams 预先提升局部资源中继承上级同名参数的DrawParam，避免同名Relative被误判为自环
// 入参: scope 页面局部资源作用域
// 返回: error 读取或提升错误
func (e *Editor) prepromoteSelfRelativeDrawParams(scope []*parsedRes) error {
	reader := e.source.reader
	for idx, parsed := range scope {
		if parsed.path == "" {
			continue
		}
		for _, rawID := range slices.Sorted(maps.Keys(parsed.drawParams.exact)) {
			dp := parsed.drawParams.exact[rawID]
			if dp == nil || dp.Relative == "" || !sameResourceID(dp.Relative, dp.ID) {
				continue
			}
			key := editorResourceID(dp.ID)
			if key == "" {
				continue
			}
			cacheKey := parsed.path + "\x00" + key
			if cached := e.promoted[cacheKey]; cached != "" && strings.HasPrefix(e.resolveScopeResourceFile(nil, cached), "@editor/") {
				continue
			}
			parentScope := scope[:idx]
			parentID, _, err := e.promoteScopedResource(dp.Relative, "DrawParam", parentScope, nil, true, make(map[string]bool))
			if err != nil {
				return err
			}
			if e.resolveScopeResourceFile(parentScope, parentID) == "" {
				return fmt.Errorf("draw parameter %q not found", dp.Relative)
			}
			resData, err := reader.readFile(parsed.path)
			if err != nil {
				return err
			}
			resRoot, err := parseEditorXML(resData)
			if err != nil {
				return err
			}
			resNode := editorResourceNode(resRoot, "DrawParams", "DrawParam", key)
			if resNode == nil {
				return fmt.Errorf("draw parameter %q not found in %s", key, parsed.path)
			}
			baseLoc := resRoot.attr("BaseLoc")
			standalone, err := editorXMLStandalone(resData[resNode.start:resNode.end], resNode)
			if err != nil {
				return err
			}
			if linkLoc := strings.TrimSpace(resNode.attr("Link")); linkLoc != "" {
				extPath := resolveResourcePath(parsed.path, baseLoc, linkLoc)
				extData, readErr := reader.readFile(extPath)
				if readErr != nil {
					return readErr
				}
				extRoot, parseErr := parseEditorXML(extData)
				if parseErr != nil {
					return parseErr
				}
				standalone, err = editorXMLStandalone(extData[extRoot.start:extRoot.end], extRoot)
				if err != nil {
					return err
				}
				extRoot, err = parseEditorXML(standalone)
				if err != nil {
					return err
				}
				standalone, err = editorXMLAttribute(standalone, extRoot, "ID", key)
				if err != nil {
					return err
				}
			}
			dpRoot, err := parseEditorXML(standalone)
			if err != nil {
				return err
			}
			clearRel, err := editorXMLAttributeChange(standalone, dpRoot, "Relative", nil)
			if err != nil {
				return err
			}
			standalone = editorPatchXML(standalone, []editorXMLPatch{clearRel})
			var promotedDP DrawParam
			wrapped, objIDs, err := e.promoteXMLResource(standalone, "DrawParams", &promotedDP, scope[:idx+1], nil, make(map[string]bool))
			if err != nil {
				return err
			}
			newID := objIDs[key]
			wrappedRoot, err := parseEditorXML(wrapped)
			if err != nil {
				return err
			}
			wrappedNode := editorResourceNode(wrappedRoot, "DrawParams", "DrawParam", newID)
			setRel, err := editorXMLAttributePatch(wrapped, wrappedNode, "Relative", parentID)
			if err != nil {
				return err
			}
			wrapped = editorPatchXML(wrapped, []editorXMLPatch{setRel})
			promotedDP.Relative = parentID
			refs, err := editorResourceReferences(wrapped)
			if err != nil {
				return err
			}
			e.resources = append(e.resources, editorResource{name: e.packageName("Res/DrawParams/DrawParam_" + newID + ".xml"), data: wrapped, draw: &promotedDP, references: refs})
			e.promoted[cacheKey] = newID
		}
	}
	return nil
}

// setStates 独立保存当前XML子树的会话信息，共享不可变记录
// 入参: states 来源记录
func (n *editorCompositeNode) setStates(states map[string]editorCompositeState) {
	n.inheritedStates = states
	n.states = make(map[string]editorCompositeState)
	var visit func(*editorXML)
	visit = func(node *editorXML) {
		if state, ok := states[node.attr("ID")]; ok {
			n.states[node.attr("ID")] = state
		}
		for _, child := range node.children {
			visit(child)
		}
	}
	visit(n.node)
	if n.object.Type == "TextObject" {
		if state, ok := n.states[editorObjectID(n.object)]; ok {
			n.object.TextObject.layout = state.layout
		}
	}
}

// setState 替换当前对象的会话记录并计入本次事务
// 入参: state 新记录
func (n *editorCompositeNode) setState(state editorCompositeState) {
	id := editorObjectID(n.object)
	if compositeStateEqual(n.states[id], state) {
		return
	}
	if n.states == nil {
		n.states = make(map[string]editorCompositeState)
	}
	if state == (editorCompositeState{}) {
		delete(n.states, id)
	} else {
		n.states[id] = state
	}
	if n.object.Type == "TextObject" {
		n.object.TextObject.layout = state.layout
	}
	n.changed = true
}

// transformable 校验内部对象能否保留原文进行几何操作，不执行绘制测量
// 返回: bool 是否支持
func (n *editorCompositeNode) transformable() bool {
	_, invertible := n.parent.Invert()
	return invertible && editorXMLTransformable(n.node) && validateEditorGeometry(n.object) == nil
}

// validateVector 校验共享矢量资源及嵌套绘制引用，不修改资源内容
// 入参: id 矢量资源标识
// 返回: error 尺寸、内容或引用错误
func (v *editorValidation) validateVector(id string) error {
	if key := editorResourceID(id); key != "" {
		id = key
	}
	if v.composites[id] {
		return fmt.Errorf("cyclic composite resource %q", id)
	}
	if v.vectors[id] {
		return nil
	}
	if res, ok := v.lookupCompositeResourceEntry(id); ok && res.ownedValidated && len(v.pageScope) == 0 && res.ownedFontRev == v.fontRevision && res.ownedSourceEpoch == v.sourceEpoch && v.documentIdentity().matches(res.ownedDocID) {
		if v.vectors == nil {
			v.vectors = make(map[string]bool)
		}
		v.vectors[id] = true
		return nil
	}
	if v.composites == nil {
		v.composites = make(map[string]bool)
	}
	v.composites[id] = true
	defer delete(v.composites, id)
	node, err := v.compositeDefinition(id)
	if err != nil {
		return err
	}
	if node.unit == nil {
		return fmt.Errorf("invalid vector resource")
	}
	unit := *node.unit
	if node.node.attr("Width") == "" || node.node.attr("Height") == "" || !finite(unit.Width) || !finite(unit.Height) || unit.Width < 0 || unit.Height < 0 {
		return fmt.Errorf("invalid vector dimensions")
	}
	if node.node.child("Content") == nil {
		return fmt.Errorf("vector content is missing")
	}
	for _, image := range []string{unit.Thumbnail, unit.Substitution} {
		if image != "" {
			if _, err := v.editorImage(image); err != nil {
				return err
			}
		}
	}
	for object := range unit.objects() {
		if _, err := v.prepareObject(editorObjectID(object), object); err != nil {
			return err
		}
	}
	if v.vectors == nil {
		v.vectors = make(map[string]bool)
	}
	v.vectors[id] = true
	return nil
}
