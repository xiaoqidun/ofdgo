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
	"context"
	"encoding/xml"
	"fmt"
	"slices"
)

// AnnotationLink 表示外部地址或文档内目标，两者必须且只能指定一项
type AnnotationLink struct {
	URI  *URI
	Dest *Dest
}

// LinkAnnotation 描述待添加的标准链接注解参数，区域位于页面毫米坐标
type LinkAnnotation struct {
	Box     Box
	Target  AnnotationLink
	Creator string
}

// validateActionEvents 按动作归属校验事件类型和动作结构
// 入参: actions 动作列表, event 允许的事件
// 返回: error 事件或动作错误
func validateActionEvents(actions []Action, event string) error {
	for _, action := range actions {
		if action.Event != event {
			return fmt.Errorf("expected %s action event", event)
		}
	}
	return validateActions(actions)
}

// validateActions 校验动作结构，目标不必可达
// 入参: actions 动作列表
// 返回: error 错误信息
func validateActions(actions []Action) error {
	for _, action := range actions {
		if !slices.Contains([]string{"CLICK", "DO", "PO"}, action.Event) {
			return fmt.Errorf("unsupported action event %q", action.Event)
		}
		count := 0
		for _, present := range []bool{action.URI != nil, action.Goto != nil, action.GotoA != nil, action.Sound != nil, action.Movie != nil} {
			if present {
				count++
			}
		}
		if count != 1 {
			return fmt.Errorf("specify one action target")
		}
		if action.GotoA != nil && action.GotoA.AttachID == "" {
			return fmt.Errorf("attachment action requires an attachment ID")
		}
		if sound := action.Sound; sound != nil {
			if sound.ResourceID == "" || sound.Volume != nil && (*sound.Volume < 0 || *sound.Volume > 100) {
				return fmt.Errorf("invalid sound action resource or volume")
			}
		}
		if movie := action.Movie; movie != nil {
			if movie.ResourceID == "" || !slices.Contains([]string{"", "Play", "Stop", "Pause", "Resume"}, movie.Operator) {
				return fmt.Errorf("invalid movie action resource or operator")
			}
		}
		if action.Goto != nil {
			if (action.Goto.Dest == nil) == (action.Goto.Bookmark == nil) {
				return fmt.Errorf("specify one destination or bookmark")
			}
			if action.Goto.Dest != nil {
				if _, err := annotationLinkXML(AnnotationLink{Dest: action.Goto.Dest}); err != nil {
					return err
				}
			}
		}
		if action.Region != nil {
			if err := validateActionRegion(action.Region); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateActionRegion 校验动作区域，保留标准允许的曲线缺省值和圆弧异常处理
// 入参: region 区域
// 返回: error 路径或参数错误
func validateActionRegion(region *Region) error {
	if len(region.Area) == 0 {
		return fmt.Errorf("action region requires an area")
	}
	for _, area := range region.Area {
		values, err := creationNumbers(area.Start, 2)
		if err != nil {
			return err
		}
		current := Point{X: values[0], Y: values[1]}
		start := current
		if len(area.Command) == 0 {
			return fmt.Errorf("action area requires a path command")
		}
		for _, command := range area.Command {
			var points []string
			switch command.Type {
			case "Move", "Line":
				points = []string{command.Point1}
			case "QuadraticBezier":
				points = []string{command.Point1, command.Point2}
			case "CubicBezier":
				for _, control := range []string{command.Point1, command.Point2} {
					if control != "" {
						points = append(points, control)
					}
				}
				points = append(points, command.Point3)
			case "Arc":
				if _, err := creationNumbers(command.EllipseSize, 2); err != nil {
					return err
				}
				if _, err := creationNumbers(command.RotationAngle, 1); err != nil {
					return err
				}
				for _, flag := range []string{command.LargeArc, command.SweepDirection} {
					if !slices.Contains([]string{"true", "false", "1", "0"}, flag) {
						return fmt.Errorf("invalid arc boolean %q", flag)
					}
				}
				points = []string{command.EndPoint}
			case "Close":
				current = start
				continue
			default:
				return fmt.Errorf("unsupported action region command %q", command.Type)
			}
			var end Point
			for _, point := range points {
				values, err := creationNumbers(point, 2)
				if err != nil {
					return err
				}
				end = Point{X: values[0], Y: values[1]}
			}
			if command.Type == "Arc" && end == current {
				return fmt.Errorf("arc endpoint equals current point")
			}
			current = end
			if command.Type == "Move" {
				start = current
			}
		}
	}
	return nil
}

// editorActionsXML 复用动作编码并补齐独立片段的命名空间，空列表不输出节点
// 入参: actions 动作列表
// 返回: []byte 动作片段, error 编码错误
func editorActionsXML(actions []Action) ([]byte, error) {
	if len(actions) == 0 {
		return nil, nil
	}
	data, err := encodeOFDXML(func(x *ofdXML) {
		x.root("Document", nil)
		x.actions(actions)
		x.end("Document")
	})
	if err != nil {
		return nil, err
	}
	root, err := parseEditorXML(data)
	if err != nil {
		return nil, err
	}
	node := root.child("Actions")
	return editorXMLStandalone(data[node.start:node.end], node)
}

// setObjectLinkOnGraphic 更新单个图元的点击链接动作，保留其他动作和点击区域，nil移除链接
// 入参: object 目标图元指针, label 错误诊断中的对象描述, link 链接目标
// 返回: error 类型或重复链接错误
func setObjectLinkOnGraphic(object *GraphicObject, label string, link *AnnotationLink) error {
	var actions *[]Action
	switch object.Type {
	case "TextObject":
		actions = &object.TextObject.Actions
	case "PathObject", "Path":
		actions = &object.PathObject.Actions
	case "ImageObject":
		actions = &object.ImageObject.Actions
	case "CompositeObject":
		actions = &object.CompositeObject.Actions
	default:
		return fmt.Errorf("object %q cannot contain links", label)
	}
	*actions = cloneEditorData(*actions)
	index := -1
	for j, action := range *actions {
		if action.Event == "CLICK" && (action.URI != nil || action.Goto != nil) {
			if index >= 0 {
				return fmt.Errorf("object %q contains multiple click links", label)
			}
			index = j
		}
	}
	if link == nil {
		if index >= 0 {
			*actions = slices.Delete(*actions, index, index+1)
		}
		return nil
	}
	if index < 0 {
		index = len(*actions)
		*actions = append(*actions, Action{Event: "CLICK"})
	}
	action := &(*actions)[index]
	action.URI, action.Goto = cloneEditorData(link.URI), nil
	if link.Dest != nil {
		action.Goto = &Goto{Dest: cloneEditorData(link.Dest)}
	}
	return nil
}

// setObjectActionsOnGraphic 替换单个图元的完整动作列表，空列表清除动作
// 入参: object 目标图元指针, label 错误诊断中的对象描述, actions 新动作列表
// 返回: error 不支持动作的类型错误
func setObjectActionsOnGraphic(object *GraphicObject, label string, actions []Action) error {
	switch object.Type {
	case "TextObject":
		object.TextObject.Actions = cloneEditorData(actions)
	case "PathObject", "Path":
		object.PathObject.Actions = cloneEditorData(actions)
	case "ImageObject":
		object.ImageObject.Actions = cloneEditorData(actions)
	case "CompositeObject":
		object.CompositeObject.Actions = cloneEditorData(actions)
	default:
		return fmt.Errorf("object %q cannot contain actions", label)
	}
	return nil
}

// buildLinkAnnotation 根据链接参数构造带点击跳转动作的标准链接注解
// 入参: item 链接注解参数
// 返回: Annotation 链接注解, error 校验错误
func buildLinkAnnotation(item LinkAnnotation) (Annotation, error) {
	if err := validateCreationBox(item.Box); err != nil {
		return Annotation{}, err
	}
	if _, err := annotationLinkXML(item.Target); err != nil {
		return Annotation{}, err
	}
	object, err := NewShape(ShapeRectangle, Box{W: item.Box.W, H: item.Box.H})
	if err != nil {
		return Annotation{}, err
	}
	no := false
	object.Fill, object.Stroke = &no, &no
	action := Action{Event: "CLICK", URI: cloneEditorData(item.Target.URI)}
	if item.Target.Dest != nil {
		action.Goto = &Goto{Dest: cloneEditorData(item.Target.Dest)}
	}
	object.Actions = []Action{action}
	return Annotation{
		Type:    "Link",
		Creator: item.Creator,
		Appearance: &Appearance{
			Boundary: editorBoxString(item.Box),
			Objects:  []GraphicObject{{Type: "PathObject", PathObject: &object}},
		},
	}, nil
}

// collectActionReferences 收集播放动作引用的音视频资源
// 入参: actions 动作列表, used 引用集合
func collectActionReferences(actions []Action, used map[string]bool) {
	for _, action := range actions {
		if action.Sound != nil {
			used[action.Sound.ResourceID] = true
		}
		if action.Movie != nil {
			used[action.Movie.ResourceID] = true
		}
	}
}

// annotationLinkNodes 获取外观内的点击跳转和基本对象，不进入私有扩展
// 入参: root 注解根节点
// 返回: []*editorXML 跳转目标, []*editorXML 基本对象
func annotationLinkNodes(root *editorXML) ([]*editorXML, []*editorXML) {
	var targets, objects []*editorXML
	var walk func(*editorXML)
	walk = func(n *editorXML) {
		if n.name.Space != root.name.Space {
			return
		}
		if n.name.Local == "Action" && n.attr("Event") == "CLICK" {
			for _, child := range n.children {
				if child.name.Space == n.name.Space && (child.name.Local == "URI" || child.name.Local == "Goto") {
					targets = append(targets, child)
				}
			}
		}
		if slices.Contains([]string{"TextObject", "PathObject", "ImageObject"}, n.name.Local) {
			objects = append(objects, n)
		}
		for _, child := range n.children {
			walk(child)
		}
	}
	if appearance := root.child("Appearance"); appearance != nil {
		walk(appearance)
	}
	return targets, objects
}

// annotationLinkXML 序列化标准跳转目标，不改写其他动作或命名空间
// 入参: target 跳转目标
// 返回: []byte 独立XML片段, error 错误信息
func annotationLinkXML(target AnnotationLink) ([]byte, error) {
	if (target.URI == nil) == (target.Dest == nil) {
		return nil, fmt.Errorf("specify one URI or destination")
	}
	var data []byte
	var err error
	if target.URI != nil {
		attrs := ofdAttrs{{Name: xml.Name{Local: "URI"}, Value: target.URI.URI}}
		attrs.add("Base", target.URI.Base)
		attrs.add("Target", target.URI.Target)
		data, err = editorXMLContainer("URI", attrs, nil)
	} else {
		dest := target.Dest
		var attrs ofdAttrs
		attrs, err = dest.attributes()
		if err != nil {
			return nil, err
		}
		data, err = editorXMLContainer("Dest", attrs, nil)
		if err == nil {
			data, err = editorXMLContainer("Goto", nil, bytes.TrimPrefix(data, []byte(xml.Header)))
		}
	}
	return bytes.TrimPrefix(data, []byte(xml.Header)), err
}

// DocumentActions 获取文档打开动作的独立副本，不执行动作
// 返回: []Action 动作列表
func (e *Editor) DocumentActions() []Action {
	if e.source == nil {
		return nil
	}
	return cloneEditorData(e.source.document.Actions)
}

// SetDocumentActions 替换文档打开动作，空列表清除动作并记录撤销
// 入参: actions 事件为DO的动作及已注册的资源引用
// 返回: error 结构、编码或提交错误
func (e *Editor) SetDocumentActions(actions []Action) error {
	if err := validateActionEvents(actions, "DO"); err != nil {
		return err
	}
	current := e.DocumentActions()
	if actionsEqual(current, actions) || len(current) == 0 && len(actions) == 0 {
		return nil
	}
	base := e.source
	var err error
	if base == nil {
		base, err = e.importBase()
		if err != nil {
			return err
		}
	}
	name := base.reader.documentRoot
	data, err := base.reader.readFile(name)
	if err != nil {
		return err
	}
	root, err := parseEditorXML(data)
	if err != nil {
		return err
	}
	encoded, err := editorActionsXML(actions)
	if err != nil {
		return err
	}
	patch := editorXMLPatch{root.close, root.close, encoded}
	ctx := root
	if node := root.child("Actions"); node != nil {
		patch.start, patch.end = node.start, node.end
		ctx = node
	} else {
		for _, child := range root.children {
			if child.matchesOFD(child.name.Local) && slices.Contains([]string{"VPreferences", "Bookmarks", "Annotations", "CustomTags", "Attachments", "Extensions"}, child.name.Local) {
				patch.start, patch.end = child.start, child.start
				break
			}
		}
	}
	patch.data, err = editorXMLGenerated(encoded, ctx.name.Space)
	if err != nil {
		return err
	}
	return e.commitAnnotationParts(base, map[string][]byte{name: editorPatchXML(data, []editorXMLPatch{patch})})
}

// SetPageActions 替换页面打开动作，输入独立保存，空列表清除动作
// 入参: index 页面索引, actions 事件为PO的动作及已注册的资源引用
// 返回: error 页码或动作错误
func (e *Editor) SetPageActions(index int, actions []Action) error {
	if err := validateActionEvents(actions, "PO"); err != nil {
		return err
	}
	page, err := e.page(index)
	if err != nil {
		return err
	}
	if actionsEqual(page.Actions, actions) || len(page.Actions) == 0 && len(actions) == 0 {
		return nil
	}
	before, after := cloneEditorData(page.Actions), cloneEditorData(actions)
	prevRev := e.revision
	keepPrecollect := e.precollectedFontValid && e.precollectedFontRevision == prevRev
	page.Actions = cloneEditorData(after)
	if change := e.recordChange(index); change != nil {
		change.undo = func(e *Editor) {
			e.cowPreparePage(index)
			e.pages[index].Actions = cloneEditorData(before)
		}
		change.redo = func(e *Editor) {
			e.cowPreparePage(index)
			e.pages[index].Actions = cloneEditorData(after)
		}
	}
	if keepPrecollect {
		e.precollectedFontRevision = e.revision
	}
	return nil
}

// PageActions 获取当前文档及版本中页面自身的完整动作独立副本，不合并模板或执行动作
// 入参: page 从0开始的页面索引
// 返回: []Action 原顺序动作，未设置时为nil, error 页面或解析错误
func (e *Editor) PageActions(page int) ([]Action, error) {
	content, err := e.page(page)
	if err != nil {
		return nil, err
	}
	return cloneEditorData(content.Actions), nil
}

// ObjectActions 获取普通页面图元自身的完整动作独立副本，不展开共享复合资源或执行动作
// 入参: page 从0开始的页面索引, id 与SetObjectActions相同的对象标识
// 返回: []Action 原顺序动作，未设置时为nil, error 页面、对象或类型错误
func (e *Editor) ObjectActions(page int, id string) ([]Action, error) {
	layer, index, err := e.findObject(page, id)
	if err != nil {
		return nil, err
	}
	actions, err := resourceObjectActions(layer.Objects[index])
	if err != nil {
		return nil, err
	}
	return cloneEditorData(actions), nil
}

// OutlineActions 获取当前目录节点自身的完整动作独立副本，不含子目录或执行动作
// 入参: path 从0开始的非空层级索引
// 返回: []Action 原顺序动作，未设置时为nil, error 路径或解析错误
func (e *Editor) OutlineActions(path []int) ([]Action, error) {
	if len(path) == 0 {
		return nil, fmt.Errorf("outline path must not be empty")
	}
	data, err := e.outlineXML()
	if err != nil {
		return nil, err
	}
	root, err := parseEditorXML(data)
	if err != nil {
		return nil, err
	}
	node, err := editorOutlineNode(root, path)
	if err != nil {
		return nil, err
	}
	node = node.child("Actions")
	if node == nil {
		return nil, nil
	}
	data, err = editorXMLStandalone(data[node.start:node.end], node)
	if err != nil {
		return nil, err
	}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	start, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	var actions []Action
	if err := decodeOFDActions(decoder, start.(xml.StartElement), &actions); err != nil {
		return nil, err
	}
	return actions, nil
}

// ValidateActionTargets 校验动作结构及当前文档、版本内的页面、书签、附件和音视频引用
// 可用于提交前检查，不改变现有Set方法允许悬空目标的语义；不检查事件归属或访问外部URI
// 已注册但未绑定的媒体也可引用；仅检查资源声明及类型，不解码媒体或执行动作
// 入参: ctx 取消上下文, actions 待校验动作列表
// 返回: error 首个错误及从0开始的动作索引，取消错误支持errors.Is
func (e *Editor) ValidateActionTargets(ctx context.Context, actions []Action) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var resources []ResourceInfo
	resourcesLoaded := false
	for index, action := range actions {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := validateActions([]Action{action}); err != nil {
			return fmt.Errorf("action %d: %w", index, err)
		}
		if action.Goto != nil {
			dest := action.Goto.Dest
			if bookmark := action.Goto.Bookmark; bookmark != nil {
				if e.source != nil {
					for _, entry := range e.source.document.Bookmarks.Bookmark {
						if err := ctx.Err(); err != nil {
							return err
						}
						if entry.Name == bookmark.Name {
							value := entry.Dest
							dest = &value
						}
					}
				}
				if dest == nil {
					return fmt.Errorf("action %d: bookmark %q not found", index, bookmark.Name)
				}
			}
			if _, err := dest.attributes(); err != nil {
				return fmt.Errorf("action %d: %w", index, err)
			}
			found := false
			for _, page := range e.pages {
				if err := ctx.Err(); err != nil {
					return err
				}
				if sameResourceID(page.ID, dest.PageID) {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("action %d: destination page %q not found", index, dest.PageID)
			}
		}
		var kind, id string
		switch {
		case action.GotoA != nil:
			kind, id = "Attachment", action.GotoA.AttachID
		case action.Sound != nil:
			kind, id = "Audio", action.Sound.ResourceID
		case action.Movie != nil:
			kind, id = "Video", action.Movie.ResourceID
		default:
			continue
		}
		registered := false
		if kind != "Attachment" {
			for _, resource := range e.resources {
				if err := ctx.Err(); err != nil {
					return err
				}
				if media := resource.image; media != nil && media.Type == kind && sameResourceID(media.ID, id) {
					registered = true
					break
				}
			}
		}
		if registered {
			continue
		}
		if !resourcesLoaded {
			var err error
			resources, err = e.Resources(ctx)
			if err != nil {
				return fmt.Errorf("action %d: %w", index, err)
			}
			resourcesLoaded = true
		}
		if _, err := findResource(resources, kind, id); err != nil {
			return fmt.Errorf("action %d: %w", index, err)
		}
	}
	return ctx.Err()
}

// SetObjectLink 修改对象的单个点击链接，保留其他事件和点击区域，nil移除链接
// 入参: page 页面索引, ids 对象标识, link 链接目标，不检查可达性
// 返回: error 错误信息
func (e *Editor) SetObjectLink(page int, ids []string, link *AnnotationLink) error {
	if link != nil {
		if _, err := annotationLinkXML(*link); err != nil {
			return err
		}
	}
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil {
		return err
	}
	for i := range objects {
		if err := setObjectLinkOnGraphic(&objects[i], ids[i], link); err != nil {
			return err
		}
	}
	return e.updateObjects(page, objects, true)
}

// SetObjectActions 原子替换普通对象的动作，空列表移除动作
// 入参: page 页面索引, ids 对象标识, actions 动作及已注册的资源引用
// 返回: error 错误信息
func (e *Editor) SetObjectActions(page int, ids []string, actions []Action) error {
	if err := validateActionEvents(actions, "CLICK"); err != nil {
		return err
	}
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil {
		return err
	}
	for i := range objects {
		if err := setObjectActionsOnGraphic(&objects[i], ids[i], actions); err != nil {
			return err
		}
	}
	return e.updateObjects(page, objects, true)
}

// AnnotationLink 读取注解中唯一的点击跳转，书签目标保持原始动作
// 入参: page 页面索引, id 注解标识
// 返回: Action 跳转动作, error 错误信息
func (e *Editor) AnnotationLink(page int, id string) (Action, error) {
	data, err := e.annotationXML(page, id)
	if err != nil {
		return Action{}, err
	}
	root, err := parseEditorXML(data)
	if err != nil {
		return Action{}, err
	}
	targets, _ := annotationLinkNodes(root)
	if len(targets) != 1 {
		return Action{}, fmt.Errorf("annotation does not contain one link target")
	}
	var action Action
	node := targets[0].parent
	err = xml.Unmarshal(data[node.start:node.end], &action)
	return action, err
}

// AddLinkAnnotation 新增标准链接注解，区域位于页面毫米坐标，不检查目标是否可达
// 入参: page 页面索引, box 点击区域, target 链接目标, creator 作者
// 返回: string 注解标识, error 错误信息
func (e *Editor) AddLinkAnnotation(page int, box Box, target AnnotationLink, creator string) (string, error) {
	ids, err := e.AddLinkAnnotationsContext(context.Background(), []int{page}, []LinkAnnotation{{Box: box, Target: target, Creator: creator}})
	if err != nil {
		return "", err
	}
	return ids[0], nil
}

// AddLinkAnnotations 批量新增标准链接注解并单次提交，支持多页共用单个参数或按页一一对应
// 同一页面可重复出现，返回的新注解标识与pages一一对应，一次批量操作计入一条撤销记录
// 入参: pages 目标页面索引列表, links 单个或与页码等长的链接注解参数
// 返回: []string 新注解标识列表, error 错误信息
func (e *Editor) AddLinkAnnotations(pages []int, links []LinkAnnotation) ([]string, error) {
	return e.AddLinkAnnotationsContext(context.Background(), pages, links)
}

// AddLinkAnnotationsContext 批量新增标准链接注解并单次提交，准备和提交过程响应取消
// 入参: ctx 取消上下文, pages 目标页面索引列表, links 单个或与页码等长的链接注解参数
// 返回: []string 新注解标识列表, error 参数、校验或取消错误
func (e *Editor) AddLinkAnnotationsContext(ctx context.Context, pages []int, links []LinkAnnotation) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(pages) == 0 {
		if len(links) <= 1 {
			return nil, nil
		}
		return nil, fmt.Errorf("link annotation count %d does not match page count %d", len(links), len(pages))
	}
	if len(links) != 1 && len(links) != len(pages) {
		return nil, fmt.Errorf("link annotation count %d does not match page count %d", len(links), len(pages))
	}
	annotations := make([]Annotation, len(links))
	for i, item := range links {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		annotation, err := buildLinkAnnotation(item)
		if err != nil {
			return nil, err
		}
		annotations[i] = annotation
	}
	return e.AddAnnotationsContext(ctx, pages, annotations)
}

// UpdateAnnotationLink 修改注解中唯一的点击跳转，保留动作区域、其他动作及扩展属性
// 无跳转时仅允许在单个基本对象上添加，多个跳转不隐式合并
// 入参: page 页面索引, id 注解标识, target 新目标，不验证目标可达性
// 返回: error 错误信息
func (e *Editor) UpdateAnnotationLink(page int, id string, target AnnotationLink) error {
	link, err := annotationLinkXML(target)
	if err != nil {
		return err
	}
	return e.editAnnotations(page, []string{id}, func(data []byte, node *editorXML) ([]byte, error) {
		data, err := editorXMLStandalone(data[node.start:node.end], node)
		if err != nil {
			return nil, err
		}
		root, err := parseEditorXML(data)
		if err != nil {
			return nil, err
		}
		targets, objects := annotationLinkNodes(root)
		if len(targets) > 1 {
			return nil, fmt.Errorf("annotation contains multiple link targets")
		}
		if len(targets) == 1 {
			n := targets[0]
			updated, err := editorXMLGenerated(link, n.name.Space)
			if err != nil {
				return nil, err
			}
			if n.name.Local == "URI" && target.URI != nil {
				var old URI
				if err := xml.Unmarshal(data[n.start:n.end], &old); err != nil {
					return nil, err
				}
				before, err := annotationLinkXML(AnnotationLink{URI: &old})
				if err != nil {
					return nil, err
				}
				updated, err = editorXMLMerge(data, n, before, link)
				if err != nil {
					return nil, err
				}
			} else if n.name.Local == "Goto" && target.Dest != nil && n.child("Dest") != nil {
				var old Goto
				if err := xml.Unmarshal(data[n.start:n.end], &old); err != nil {
					return nil, err
				}
				before, err := annotationLinkXML(AnnotationLink{Dest: old.Dest})
				if err != nil {
					return nil, err
				}
				updated, err = editorXMLMerge(data, n, before, link)
				if err != nil {
					return nil, err
				}
			} else {
				var check func(*editorXML) bool
				check = func(node *editorXML) bool {
					allowed := map[string]string{"URI": "URI Base Target", "Goto": "", "Dest": "Type PageID Left Right Top Bottom Zoom", "Bookmark": "Name"}
					attrs, known := allowed[node.name.Local]
					if !known || node.name.Space != root.name.Space || !editorXMLAttributes(node, attrs) {
						return false
					}
					for _, attr := range node.attrs {
						if attr.Name.Space != "" && attr.Name.Space != "xmlns" {
							return false
						}
					}
					for _, child := range node.children {
						if !check(child) {
							return false
						}
					}
					return true
				}
				if !check(n) {
					return nil, fmt.Errorf("changing link type would discard extension data")
				}
			}
			data = editorPatchXML(data, []editorXMLPatch{{n.start, n.end, updated}})
		} else {
			if len(objects) != 1 {
				return nil, fmt.Errorf("a new link requires one appearance object")
			}
			action, err := editorXMLContainer("Action", ofdAttrs{{Name: xml.Name{Local: "Event"}, Value: "CLICK"}}, link)
			if err != nil {
				return nil, err
			}
			action = bytes.TrimPrefix(action, []byte(xml.Header))
			if actions := objects[0].child("Actions"); actions != nil {
				action, err = editorXMLGenerated(action, actions.name.Space)
				if err != nil {
					return nil, err
				}
				data = editorPatchXML(data, []editorXMLPatch{editorXMLContent(data, actions, append(bytes.Clone(data[actions.open:actions.close]), action...))})
			} else {
				actions, err := editorXMLContainer("Actions", nil, action)
				if err != nil {
					return nil, err
				}
				actions, err = editorXMLGenerated(actions, objects[0].name.Space)
				if err != nil {
					return nil, err
				}
				actions = bytes.TrimPrefix(actions, []byte(xml.Header))
				if objects[0].open == objects[0].end {
					data = editorPatchXML(data, []editorXMLPatch{editorXMLContent(data, objects[0], actions)})
				} else {
					position := objects[0].open
					data = editorPatchXML(data, []editorXMLPatch{{position, position, actions}})
				}
			}
		}
		return editorAnnotationDate(data)
	})
}
