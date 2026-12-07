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
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// RedactionOptions 指定永久密文脱敏的填充色、覆盖文字及元数据清理选项
type RedactionOptions struct {
	FillColor       string
	OverlayText     string
	OverlayColor    string
	OverlayFont     string
	OverlayFontData []byte
	OverlaySize     float64
	CleanRemarks    bool
}

// RedactionRegion 表示待永久脱敏的单页页面毫米区域
type RedactionRegion struct {
	Page int `json:"page"`
	Box  Box `json:"box"`
}

// RedactionReport 返回永久密文脱敏执行的物理销毁统计
type RedactionReport struct {
	Pages              []int `json:"pages,omitempty"`
	RemovedText        int   `json:"removedText"`
	MaskedImages       int   `json:"maskedImages"`
	MaskedPaths        int   `json:"maskedPaths"`
	RemovedAnnotations int   `json:"removedAnnotations"`
}

// editorObjectClips 获取基本对象的裁剪字段
// 入参: object 文字、路径、图片或复合对象
// 返回: **Clips 裁剪字段地址，不支持的对象返回nil
func editorObjectClips(object *GraphicObject) **Clips {
	switch object.Type {
	case "TextObject":
		return &object.TextObject.Clips
	case "PathObject":
		return &object.PathObject.Clips
	case "ImageObject":
		return &object.ImageObject.Clips
	case "CompositeObject":
		return &object.CompositeObject.Clips
	}
	return nil
}

// EraseObjects 擦除同页对象与矩形区域重叠的可见部分，一次撤销恢复全部
// 全部覆盖时删除对象；局部覆盖使用OFD路径裁剪，保留原文字和资源，不用于敏感信息脱敏
// 不改变未相交对象，无法保真编辑时返回错误且不提交修改
// 入参: page 页面索引, ids 对象标识, box 页面毫米坐标中的擦除范围
// 返回: error 错误信息
func (e *Editor) EraseObjects(page int, ids []string, box Box) error {
	if err := validateCreationBox(box); err != nil {
		return err
	}
	return e.eraseObjects(page, ids, box, nil, nil)
}

// EraseObjectsPath 擦除同页对象与闭合折线区域重叠的可见部分，末点自动连接起点
// 自交区域使用奇偶规则；复用矩形擦除的裁剪、原子修改和撤销逻辑，不用于敏感信息脱敏
// 入参: page 页面索引, ids 对象标识, points 页面毫米坐标，至少三个点
// 返回: error 错误信息
func (e *Editor) EraseObjectsPath(page int, ids []string, points []Point) error {
	region, err := e.editorEraseRegion(points)
	if err != nil || len(region) == 0 {
		return err
	}
	bounds, err := e.backends.Geometry.Bounds(region)
	if err != nil {
		return err
	}
	return e.eraseObjects(page, ids, bounds, points, region)
}

// EraseCompositeObjects 擦除内部成员与矩形相交的部分，保留原始属性及共享资源
// 全部覆盖时删除成员，部分覆盖追加标准裁剪，不用于敏感信息脱敏
// 入参: page 页面索引, path 父路径, indexes 成员序号, box 页面毫米范围
// 返回: error 错误信息
func (e *Editor) EraseCompositeObjects(page int, path ObjectPath, indexes []int, box Box) error {
	if err := validateCreationBox(box); err != nil {
		return err
	}
	return e.eraseCompositeObjects(page, path, indexes, geometryRectangle(box))
}

// EraseCompositeObjectsPath 按闭合折线擦除内部成员，末点自动连接起点
// 与矩形擦除共用原子提交和撤销逻辑，不用于敏感信息脱敏
// 入参: page 页面索引, path 父路径, indexes 成员序号, points 页面毫米坐标
// 返回: error 错误信息
func (e *Editor) EraseCompositeObjectsPath(page int, path ObjectPath, indexes []int, points []Point) error {
	region, err := e.editorEraseRegion(points)
	if err != nil || len(region) == 0 {
		return err
	}
	return e.eraseCompositeObjects(page, path, indexes, region)
}

// editorEraseRegion 校验闭合折线并按奇偶规则构建擦除区域
// 入参: points 页面毫米坐标
// 返回: GeometryPath 擦除区域, error 错误信息
func (e *Editor) editorEraseRegion(points []Point) (GeometryPath, error) {
	geometry, err := e.Geometry()
	if err != nil {
		return nil, err
	}
	if len(points) < 3 {
		return nil, fmt.Errorf("erase path requires at least three points")
	}
	region := make(GeometryPath, 0, len(points)+1)
	for i, point := range points {
		if !finite(point.X) || !finite(point.Y) {
			return nil, fmt.Errorf("invalid erase path point %d", i)
		}
		verb := GeometryLine
		if i == 0 {
			verb = GeometryMove
		}
		region = append(region, GeometrySegment{Verb: verb, End: point})
	}
	region = append(region, GeometrySegment{Verb: GeometryClose, End: points[0]})
	return geometry.Normalize(region, true)
}

// eraseCompositeObjects 按页面区域裁剪内部成员，全部成功后提交一次历史
// 入参: page 页面索引, path 父路径, indexes 成员序号, region 擦除区域
// 返回: error 错误信息
func (e *Editor) eraseCompositeObjects(page int, path ObjectPath, indexes []int, region GeometryPath) error {
	geometry, err := e.Geometry()
	if err != nil {
		return err
	}
	return e.editCompositeObjects(page, path, indexes, func(_ *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		for i, node := range nodes {
			box := members[i].Bounds
			if box.W <= 0 || box.H <= 0 {
				continue
			}
			bounds := geometryRectangle(box)
			intersection, err := geometry.Combine(bounds, region, GeometryIntersect)
			if err != nil {
				return err
			}
			if len(intersection) == 0 {
				continue
			}
			remainder, err := geometry.Combine(bounds, region, GeometrySubtract)
			if err != nil {
				return err
			}
			if len(remainder) == 0 {
				node.owner.patches = append(node.owner.patches, editorXMLPatch{node.span.start, node.span.end, nil})
				continue
			}
			if !members[i].Capabilities.Arrange {
				return fmt.Errorf("composite member cannot be erased")
			}
			clips := *editorObjectClips(&node.object)
			inverse, ok := node.matrix(clips.usesObjectMatrix()).Invert()
			if !ok {
				return fmt.Errorf("composite clip transform is not invertible")
			}
			outer := geometryRectangle(Box{X: box.X - 1, Y: box.Y - 1, W: box.W + 2, H: box.H + 2})
			remainder, err = geometry.Combine(outer, region, GeometrySubtract)
			if err != nil {
				return err
			}
			shape, err := geometryClipPath(remainder)
			if err != nil {
				return err
			}
			if err := appendCompositeClip(node, shape, inverse, false); err != nil {
				return err
			}
		}
		return nil
	})
}

// eraseObjects 按矩形或闭合路径裁剪对象，只在全部对象处理成功后提交修改
// 入参: page 页面索引, ids 对象标识, box 区域边界, points 折线点, region 奇偶填充后的路径
// 返回: error 错误信息
func (e *Editor) eraseObjects(page int, ids []string, box Box, points []Point, region GeometryPath) error {
	objects, indexes, err := e.selectedObjects(page, ids)
	if err != nil || len(objects) == 0 {
		return err
	}
	boxes, err := e.objectBounds(page, objects)
	if err != nil {
		return err
	}
	layers := copyEditorPage(e.pages[page]).Content.Layer
	removed := make(map[string]bool)
	changed := false
	for i, object := range objects {
		bounds := boxes[i]
		x, y := math.Max(box.X, bounds.X), math.Max(box.Y, bounds.Y)
		right, bottom := math.Min(box.X+box.W, bounds.X+bounds.W), math.Min(box.Y+box.H, bounds.Y+bounds.H)
		if right <= x || bottom <= y {
			continue
		}
		covered := x == bounds.X && y == bounds.Y && right == bounds.X+bounds.W && bottom == bounds.Y+bounds.H
		if region != nil {
			path := geometryRectangle(bounds)
			intersection, err := e.backends.Geometry.Combine(path, region, GeometryIntersect)
			if err != nil {
				return err
			}
			if len(intersection) == 0 {
				continue
			}
			remainder, err := e.backends.Geometry.Combine(path, region, GeometrySubtract)
			if err != nil {
				return err
			}
			covered = len(remainder) == 0
		}
		if covered {
			key := editorResourceID(ids[i])
			if key == "" {
				key = ids[i]
			}
			removed[key] = true
			changed = true
			continue
		}
		object, err := cloneEditorObject(object)
		if err != nil {
			return err
		}
		boundary, ctm := editorGeometry(object)
		frame, _ := ParseBox(boundary)
		outer := unionTextBox(bounds, frame)
		outer.X, outer.Y, outer.W, outer.H = outer.X-1, outer.Y-1, outer.W+2, outer.H+2
		x, y = math.Max(box.X, outer.X), math.Max(box.Y, outer.Y)
		right, bottom = math.Min(box.X+box.W, outer.X+outer.W), math.Min(box.Y+box.H, outer.Y+outer.H)
		clips := editorObjectClips(&object)
		if *clips == nil {
			*clips = &Clips{}
		}
		matrix := IdentityMatrix()
		if (*clips).usesObjectMatrix() {
			if object.Type == "ImageObject" && ctm == "" {
				ctm = Matrix{a: frame.W, d: frame.H}.String()
			}
			var ok bool
			matrix, ok = NewMatrix(ctm).Invert()
			if !ok {
				return fmt.Errorf("object %q transform is not invertible", ids[i])
			}
		}
		clip := Clip{}
		areas := []Box{
			{X: outer.X, Y: outer.Y, W: outer.W, H: y - outer.Y},
			{X: outer.X, Y: bottom, W: outer.W, H: outer.Y + outer.H - bottom},
			{X: outer.X, Y: y, W: x - outer.X, H: bottom - y},
			{X: right, Y: y, W: outer.X + outer.W - right, H: bottom - y},
		}
		if region != nil {
			areas = []Box{unionTextBox(outer, box)}
		}
		for _, area := range areas {
			if area.W <= 0 || area.H <= 0 {
				continue
			}
			area.X, area.Y = area.X-frame.X, area.Y-frame.Y
			path, err := NewShape(ShapeRectangle, area)
			if err != nil {
				return err
			}
			fill, stroke := true, false
			path.Fill, path.Stroke = &fill, &stroke
			if region != nil {
				var data strings.Builder
				data.WriteString(path.AbbreviatedData)
				for i, point := range points {
					command := "L"
					if i == 0 {
						command = "M"
					}
					data.WriteByte(' ')
					data.WriteString(command)
					data.WriteByte(' ')
					data.WriteString(ofdNumber(point.X - frame.X - area.X))
					data.WriteByte(' ')
					data.WriteString(ofdNumber(point.Y - frame.Y - area.Y))
				}
				data.WriteString(" C")
				path.AbbreviatedData, path.Rule = data.String(), "Even-Odd"
			}
			clip.Area = append(clip.Area, ClipArea{CTM: matrix.String(), Path: []PathObject{path}})
		}
		if slices.ContainsFunc((*clips).Clip, func(previous Clip) bool { return reflect.DeepEqual(previous, clip) }) {
			continue
		}
		(*clips).Clip = append((*clips).Clip, clip)
		changed = true
		position := indexes[i]
		layers[position.layer].Objects[position.index] = object
	}
	if changed {
		var removedIDs []string
		for i := range layers {
			objects := layers[i].Objects[:0]
			for _, object := range layers[i].Objects {
				rawID := editorObjectID(object)
				key := editorResourceID(rawID)
				if key == "" {
					key = rawID
				}
				if !removed[key] {
					objects = append(objects, object)
				} else {
					removedIDs = append(removedIDs, rawID)
				}
			}
			layers[i].Objects = objects
		}
		if e.hasRichTextMetadata(page, removedIDs) {
			return e.Transaction(func(e *Editor) error {
				if err := e.cleanupRichTextMetadata(page, removedIDs); err != nil {
					return err
				}
				e.replaceLayers(page, layers)
				return nil
			})
		}
		e.replaceLayers(page, layers)
	}
	return nil
}

// RedactRegions 对指定页面区域执行永久密文脱敏，物理销毁落入区域的文本、像素和路径并覆盖遮罩，整批单次撤销
// 入参: regions 待脱敏页面区域列表, options 脱敏配置
// 返回: RedactionReport 脱敏执行统计, error 参数或编辑错误
func (e *Editor) RedactRegions(regions []RedactionRegion, options RedactionOptions) (RedactionReport, error) {
	if len(regions) == 0 {
		return RedactionReport{}, fmt.Errorf("redaction requires at least one region")
	}
	byPage := make(map[int][]Box)
	for _, r := range regions {
		if r.Page < 0 || r.Page >= e.PageCount() {
			return RedactionReport{}, fmt.Errorf("page index %d out of range", r.Page)
		}
		if err := validateCreationBox(r.Box); err != nil {
			return RedactionReport{}, err
		}
		byPage[r.Page] = append(byPage[r.Page], r.Box)
	}
	return e.applyRedactions(byPage, nil, options)
}

// RedactSearch 按搜索条件全本或指定页查找并永久脱敏全部命中区域，整批写入单次撤销事务
// 入参: pages 零基页码列表（空为全部页面）, query 搜索关键词或正则, search 搜索选项, options 脱敏配置
// 返回: RedactionReport 脱敏执行统计, error 搜索或脱敏错误
func (e *Editor) RedactSearch(pages []int, query string, search SearchOptions, options RedactionOptions) (RedactionReport, error) {
	if query == "" {
		return RedactionReport{}, fmt.Errorf("redaction search query is empty")
	}
	compiled, err := compileSearchQuery(query, search)
	if err != nil {
		return RedactionReport{}, err
	}
	indices, err := exportPageIndices(e.PageCount(), pages)
	if err != nil {
		return RedactionReport{}, err
	}
	reader, err := e.Reader(context.Background())
	if err != nil {
		return RedactionReport{}, err
	}
	defer reader.Close()
	renderer := e.newRenderer(reader)
	byPage := make(map[int][]Box)
	forceAnnotsByPage := make(map[int]map[string]bool)
	for _, page := range indices {
		pageBox, boxErr := e.pageAreaBox(page)
		if boxErr != nil {
			return RedactionReport{}, boxErr
		}
		text, textErr := renderer.PageTextByIndex(page)
		if textErr != nil {
			return RedactionReport{}, textErr
		}
		annots, annotErr := e.Annotations(page)
		if annotErr != nil {
			return RedactionReport{}, annotErr
		}
		if err := text.searchCompiled(context.Background(), compiled, func(match TextMatch) error {
			for _, b := range mergeLineBoxes(match.Boxes) {
				rb := Box{X: b.X + pageBox.X, Y: b.Y + pageBox.Y, W: b.W, H: b.H}
				byPage[page] = append(byPage[page], rb)
				for _, annot := range annots {
					if annot.ID == "" || (annot.Width <= 0 && annot.Height <= 0) {
						continue
					}
					ab := Box{X: annot.X, Y: annot.Y, W: annot.Width, H: annot.Height}
					if boxesIntersect(ab, rb) {
						if forceAnnotsByPage[page] == nil {
							forceAnnotsByPage[page] = make(map[string]bool)
						}
						forceAnnotsByPage[page][annot.ID] = true
					}
				}
			}
			return nil
		}); err != nil {
			return RedactionReport{}, err
		}
	}
	if len(byPage) == 0 {
		return RedactionReport{}, nil
	}
	return e.applyRedactions(byPage, forceAnnotsByPage, options)
}

// applyRedactions 校验脱敏样式并在单次撤销事务中批量执行各页物理脱敏
// 入参: byPage 按零基页码分组的脱敏框, forceAnnots 按页强制清理的注解集合, options 脱敏配置
// 返回: RedactionReport 脱敏执行统计, error 校验或编辑错误
func (e *Editor) applyRedactions(byPage map[int][]Box, forceAnnots map[int]map[string]bool, options RedactionOptions) (RedactionReport, error) {
	fillColor := strings.TrimSpace(options.FillColor)
	if fillColor == "" {
		fillColor = "0 0 0"
	}
	if err := creationColor(&FillColor{Value: fillColor}); err != nil {
		return RedactionReport{}, err
	}
	fillRGBA := parseRGBString(fillColor, color.NRGBA{A: 255})
	overlayColor := strings.TrimSpace(options.OverlayColor)
	if overlayColor == "" {
		overlayColor = "255 255 255"
	}
	if options.OverlayText != "" {
		if !checkValidRedactText(options.OverlayText) {
			return RedactionReport{}, fmt.Errorf("redaction overlay text is invalid")
		}
		if err := creationColor(&FillColor{Value: overlayColor}); err != nil {
			return RedactionReport{}, err
		}
	}
	pageList := make([]int, 0, len(byPage))
	for page := range byPage {
		pageList = append(pageList, page)
	}
	slices.Sort(pageList)
	var report RedactionReport
	err := e.Transaction(func(e *Editor) error {
		overlayFont := options.OverlayFont
		if options.OverlayText != "" && len(options.OverlayFontData) > 0 {
			id, addErr := e.AddFont(FontFile{Data: options.OverlayFontData}, 0)
			if addErr != nil {
				return addErr
			}
			overlayFont = id
		}
		for _, page := range pageList {
			if err := e.redactPage(page, byPage[page], fillColor, fillRGBA, options.OverlayText, overlayColor, overlayFont, options.OverlaySize, options.CleanRemarks, forceAnnots[page], &report); err != nil {
				return err
			}
			report.Pages = append(report.Pages, page)
		}
		if !e.pruneComposites {
			if change := e.recordChange(); change != nil {
				change.undo = func(ed *Editor) { ed.pruneComposites = false }
				change.redo = func(ed *Editor) { ed.pruneComposites = true }
			}
			e.pruneComposites = true
		}
		return nil
	})
	if err != nil {
		return RedactionReport{}, err
	}
	return report, nil
}

// redactPage 对单页执行文字拆删、图片涂黑、路径切除、模板与批注清理及顶层遮罩绘制
// 入参: page 零基页码, boxes 页面物理坐标系脱敏框列表, fillColor 填充RGB, fillRGBA 填充像素色, overlayText 覆盖文字, overlayColor 覆盖色, overlayFont 覆盖字体, overlaySize 覆盖字号, cleanRemarks 是否清理全部相交注解, forceAnnots 强制清理的注解集合, report 统计累计
// 返回: error 执行错误
func (e *Editor) redactPage(page int, boxes []Box, fillColor string, fillRGBA color.NRGBA, overlayText, overlayColor, overlayFont string, overlaySize float64, cleanRemarks bool, forceAnnots map[string]bool, report *RedactionReport) error {
	defer e.bindPageIndex(page)()
	stamps, err := e.PageSignatureStampCapabilities(page)
	if err != nil {
		return err
	}
	for _, st := range stamps {
		if boxIntersectsAny(st.Stamp.Box, boxes) {
			return fmt.Errorf("cannot redact page %d over signature stamp %q", page+1, st.Stamp.ID)
		}
	}
	content, err := e.page(page)
	if err != nil {
		return err
	}
	pageBox, err := e.pageAreaBox(page)
	if err != nil {
		return err
	}
	reader, err := e.Reader(context.Background())
	if err != nil {
		return err
	}
	defer reader.Close()
	doc, err := reader.docInternal()
	if err != nil {
		return err
	}
	loadedPage, err := reader.readPageContent(context.Background(), doc.Pages.Page[page], false, false)
	if err != nil {
		return err
	}
	if overlayText != "" && strings.TrimSpace(overlayFont) == "" {
		overlayFont = e.resolveRedactionOverlayFont(reader, content, overlayText)
		if overlayFont == "" {
			return fmt.Errorf("redaction overlay text requires a font")
		}
	}
	renderer := e.newRenderer(reader)
	defer renderer.bindPageResources(loadedPage)()
	bodyRenderer := e.newRenderer(reader)
	bodyRenderer.SetRenderAnnotations(false)
	bodyOnly := stripCompositeObjectsForText(*loadedPage)
	bodyOnly.Template = nil
	bodyText, err := bodyRenderer.PageTextContext(context.Background(), &bodyOnly)
	if err != nil {
		return err
	}
	textRunsByID := make(map[string][]TextRun)
	for _, run := range bodyText.Runs {
		if run.ID != "" {
			textRunsByID[run.ID] = append(textRunsByID[run.ID], run)
		}
	}
	var toDelete []string
	var toUpdate []GraphicObject
	var compositeIDs []string
	for _, layer := range content.Content.Layer {
		for _, object := range layer.Objects {
			switch object.Type {
			case "TextObject":
				t := object.TextObject
				runs := textRunsByID[t.ID]
				action, nextText := e.redactTextObject(t, runs, boxes, pageBox)
				if action == 2 {
					toDelete = append(toDelete, t.ID)
					report.RemovedText++
				} else if action == 1 {
					toUpdate = append(toUpdate, GraphicObject{Type: "TextObject", TextObject: nextText})
					report.RemovedText++
				}
			case "ImageObject":
				img := object.ImageObject
				imgBox, ok := objectBoundaryBox(object)
				if !ok || !boxIntersectsAny(imgBox, boxes) {
					continue
				}
				masked, err := e.redactImagePixels(renderer, img, IdentityMatrix(), boxes, fillRGBA)
				if err != nil {
					return err
				}
				if masked != nil {
					resID, err := e.AddImage(masked)
					if err != nil {
						return err
					}
					updated := cloneEditorData(img)
					updated.ResourceID = resID
					updated.Substitution = ""
					updated.ImageMask = ""
					toUpdate = append(toUpdate, GraphicObject{Type: "ImageObject", ImageObject: updated})
					report.MaskedImages++
				}
			case "PathObject":
				pathObj := object.PathObject
				pathBox, ok := objectBoundaryBox(object)
				if !ok || !boxIntersectsAny(pathBox, boxes) {
					continue
				}
				action, nextPath := e.redactPathObject(pathObj, pathBox, boxes)
				if action == 2 {
					toDelete = append(toDelete, pathObj.ID)
					report.MaskedPaths++
				} else if action == 1 {
					toUpdate = append(toUpdate, GraphicObject{Type: "PathObject", PathObject: nextPath})
					report.MaskedPaths++
				}
			case "CompositeObject":
				comp := object.CompositeObject
				compBox, ok := objectBoundaryBox(object)
				if !ok || !boxIntersectsAny(compBox, boxes) {
					continue
				}
				if boxContainedInAny(compBox, boxes) {
					toDelete = append(toDelete, comp.ID)
					e.countCompositeRedactionStats(page, ObjectPath{ID: comp.ID}, report)
					continue
				}
				compositeIDs = append(compositeIDs, comp.ID)
			}
		}
	}
	if len(toUpdate) > 0 {
		if err := e.updateObjects(page, toUpdate, true); err != nil {
			return err
		}
	}
	if len(toDelete) > 0 {
		if err := e.DeleteObjects(page, toDelete); err != nil {
			return err
		}
	}
	for _, compID := range compositeIDs {
		if _, err := e.redactCompositePath(page, ObjectPath{ID: compID}, boxes, fillRGBA, report); err != nil {
			return err
		}
	}
	if err := e.redactPageTemplates(page, boxes, pageBox, fillRGBA, report); err != nil {
		return err
	}
	if cleanRemarks || len(forceAnnots) > 0 {
		annots, err := e.Annotations(page)
		if err != nil {
			return err
		}
		var delAnnots []string
		for _, annot := range annots {
			if annot.ID == "" {
				continue
			}
			if forceAnnots[annot.ID] {
				delAnnots = append(delAnnots, annot.ID)
				continue
			}
			if !cleanRemarks || (annot.Width <= 0 && annot.Height <= 0) {
				continue
			}
			ab := Box{X: annot.X, Y: annot.Y, W: annot.Width, H: annot.Height}
			if boxIntersectsAny(ab, boxes) {
				delAnnots = append(delAnnots, annot.ID)
			}
		}
		if len(delAnnots) > 0 {
			if err := e.DeleteAnnotations(page, delAnnots); err != nil {
				return err
			}
			report.RemovedAnnotations += len(delAnnots)
		}
	}
	var addedMaskIDs []string
	for _, rb := range boxes {
		fill, stroke := true, false
		maskPath := PathObject{
			Boundary:        editorBoxString(rb),
			Fill:            &fill,
			Stroke:          &stroke,
			FillColor:       &FillColor{Value: fillColor},
			AbbreviatedData: fmt.Sprintf("M 0 0 L %s 0 L %s %s L 0 %s C", ofdNumber(rb.W), ofdNumber(rb.W), ofdNumber(rb.H), ofdNumber(rb.H)),
		}
		maskID, err := e.AddObject(page, GraphicObject{Type: "PathObject", PathObject: maskPath})
		if err != nil {
			return err
		}
		addedMaskIDs = append(addedMaskIDs, maskID)
		if overlayText != "" {
			txt, err := e.buildRedactionOverlayText(rb, overlayText, overlayColor, overlayFont, overlaySize)
			if err != nil {
				return err
			}
			txtID, err := e.AddObject(page, GraphicObject{Type: "TextObject", TextObject: txt})
			if err != nil {
				return err
			}
			addedMaskIDs = append(addedMaskIDs, txtID)
		}
	}
	if len(addedMaskIDs) > 0 {
		if layers, err := e.Layers(page); err == nil {
			fgLayerID := ""
			for _, layer := range layers {
				if layer.Type == "Foreground" && layer.ID != "" {
					fgLayerID = layer.ID
				}
			}
			if fgLayerID != "" {
				if err := e.MoveObjectsToLayer(page, addedMaskIDs, fgLayerID); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// resolveRedactionOverlayFont 在未显式提供覆盖字体时，从文档已有字体中挑选首个完整覆盖目标文本的字体标识
// 入参: reader 当前阅读器, content 当前页内容, text 覆盖文字
// 返回: string 可用字体标识（无匹配时为空）
func (e *Editor) resolveRedactionOverlayFont(reader *Reader, content *PageContent, text string) string {
	var candidates []string
	seen := make(map[string]bool)
	addCandidate := func(id string) {
		if id = strings.TrimSpace(id); id == "" || seen[id] {
			return
		}
		seen[id] = true
		candidates = append(candidates, id)
	}
	for _, res := range e.resources {
		if res.font != nil {
			addCandidate(res.font.ID)
		}
	}
	if content != nil {
		for _, layer := range content.Content.Layer {
			for _, obj := range layer.Objects {
				if obj.Type == "TextObject" {
					addCandidate(obj.TextObject.Font)
				}
			}
		}
	}
	if reader != nil {
		if fonts, err := reader.DocumentFonts(); err == nil {
			for _, f := range fonts {
				addCandidate(f.ID)
			}
		}
	}
	for _, id := range candidates {
		metrics, err := e.editorFont(id)
		if err != nil {
			continue
		}
		covered := true
		for _, ch := range text {
			if unicode.IsSpace(ch) {
				continue
			}
			if metrics.GlyphIndex(ch) == 0 {
				covered = false
				break
			}
		}
		if covered {
			return id
		}
	}
	return ""
}

// buildRedactionOverlayText 构造适配脱敏框宽高且垂直居中的覆盖文字对象
// 入参: rb 脱敏框矩形, overlayText 覆盖文字, overlayColor 文字RGB, overlayFont 字体标识, overlaySize 指定字号（0为自适应）
// 返回: TextObject 排版完成的文字对象, error 字体或排版错误
func (e *Editor) buildRedactionOverlayText(rb Box, overlayText, overlayColor, overlayFont string, overlaySize float64) (TextObject, error) {
	metrics, err := e.editorFont(overlayFont)
	if err != nil {
		return TextObject{}, err
	}
	size := overlaySize
	if size <= 0 {
		size = math.Max(1.2, math.Min(4.5, rb.H*0.55))
	}
	txt := TextObject{
		Boundary:  editorBoxString(rb),
		Font:      overlayFont,
		Size:      size,
		FillColor: &FillColor{Value: overlayColor},
	}
	if err := LayoutText(&txt, overlayText, TextLayout{Align: "center", AutoBidi: true}, metrics); err != nil {
		return TextObject{}, err
	}
	if overlaySize <= 0 && rb.W > 0 {
		if lineW := estimateRedactionTextWidth(txt, metrics); lineW > rb.W*0.92 && lineW > 0 {
			scaled := math.Max(1.2, size*(rb.W*0.90/lineW))
			if scaled < size-0.05 {
				txt.Size = scaled
				txt.TextCode = nil
				txt.CGTransform = nil
				if err := LayoutText(&txt, overlayText, TextLayout{Align: "center", AutoBidi: true}, metrics); err != nil {
					return TextObject{}, err
				}
			}
		}
	}
	upem := float64(max(uint16(1), metrics.UnitsPerEm()))
	ascent, descent, _ := metrics.VerticalMetrics()
	ascMM := float64(ascent) / upem * txt.Size
	descMM := float64(descent) / upem * txt.Size
	if len(txt.TextCode) > 0 && ascMM+descMM > 0 {
		minY, maxY := math.Inf(1), math.Inf(-1)
		ys := make([]float64, len(txt.TextCode))
		validY := true
		for i, tc := range txt.TextCode {
			y, yErr := strconv.ParseFloat(strings.TrimSpace(tc.Y), 64)
			if yErr != nil || !finite(y) {
				validY = false
				break
			}
			ys[i] = y
			if y < minY {
				minY = y
			}
			if y > maxY {
				maxY = y
			}
		}
		if validY {
			top := minY - ascMM
			bottom := maxY + descMM
			shift := (rb.H-(bottom-top))/2 - top
			if finite(shift) && math.Abs(shift) > 1e-4 {
				for i := range txt.TextCode {
					txt.TextCode[i].Y = ofdNumber(ys[i] + shift)
				}
			}
		}
	}
	return txt, nil
}

// estimateRedactionTextWidth 估算排版后单行覆盖文字的视觉宽度毫米值
// 入参: txt 已排版的文字对象, metrics 字体度量
// 返回: float64 估算宽度毫米
func estimateRedactionTextWidth(txt TextObject, metrics FontMetrics) float64 {
	upem := float64(max(uint16(1), metrics.UnitsPerEm()))
	total := 0.0
	for _, tc := range txt.TextCode {
		for _, ch := range tc.Value {
			if ch == '\n' {
				continue
			}
			gid := metrics.GlyphIndex(ch)
			if gid == 0 {
				total += txt.Size * 0.6
			} else {
				total += float64(metrics.GlyphAdvance(gid)) / upem * txt.Size
			}
		}
	}
	return total
}

// redactPathObject 对与脱敏框相交的路径执行物理矢量差集切除或整对象销毁，绝不以裁剪掩盖明文
// 入参: pathObj 原路径对象, pathBox 路径页面边界, boxes 页面脱敏框列表
// 返回: int 0不变、1差集重写、2整对象删除, PathObject 差集重写后的路径对象
func (e *Editor) redactPathObject(pathObj PathObject, pathBox Box, boxes []Box) (int, PathObject) {
	if boxContainedInAny(pathBox, boxes) {
		return 2, PathObject{}
	}
	geom, err := e.Geometry()
	if err != nil {
		return 2, PathObject{}
	}
	if pathObj.DrawParam != "" || pathObj.Clips != nil || pathObj.DashPattern != "" {
		return 2, PathObject{}
	}
	if (pathObj.FillColor != nil && colorHasLocalShading(pathObj.FillColor)) || (pathObj.StrokeColor != nil && colorHasLocalShading((*FillColor)(pathObj.StrokeColor))) {
		return 2, PathObject{}
	}
	fill := pathObj.Fill != nil && *pathObj.Fill
	stroke := pathObj.Stroke == nil || *pathObj.Stroke
	if fill && stroke {
		return 2, PathObject{}
	}
	srcPath, err := geom.Path(pathObj)
	if err != nil || len(srcPath) == 0 {
		return 2, PathObject{}
	}
	var working GeometryPath
	if fill {
		working, err = geom.Normalize(srcPath, strings.EqualFold(pathObj.Rule, "Even-Odd"))
		if err != nil || len(working) == 0 {
			return 2, PathObject{}
		}
	} else if stroke {
		lw := 0.353
		if pathObj.LineWidth > 0 {
			lw = pathObj.LineWidth
		}
		if pathObj.CTM != "" {
			if scale, ok := editorMatrixSimilarity(NewMatrix(pathObj.CTM)); ok {
				lw *= scale
			} else {
				return 2, PathObject{}
			}
		}
		opts := StrokeOptions{Width: lw, Cap: pathObj.Cap, Join: pathObj.Join}
		if pathObj.MiterLimitSet || pathObj.MiterLimit > 0 {
			opts.MiterLimit = pathObj.MiterLimit
			opts.MiterLimitSet = true
		}
		working, err = geom.Stroke(srcPath, opts)
		if err != nil || len(working) == 0 {
			return 2, PathObject{}
		}
	} else {
		return 2, PathObject{}
	}
	intersected := false
	rem := working
	for _, rb := range boxes {
		if !boxesIntersect(pathBox, rb) {
			continue
		}
		rect := geometryRectangle(rb)
		inter, iErr := geom.Combine(rem, rect, GeometryIntersect)
		if iErr != nil {
			return 2, PathObject{}
		}
		if len(inter) == 0 {
			continue
		}
		intersected = true
		rem, err = geom.Combine(rem, rect, GeometrySubtract)
		if err != nil {
			return 2, PathObject{}
		}
		if len(rem) == 0 {
			return 2, PathObject{}
		}
	}
	if !intersected {
		return 0, PathObject{}
	}
	remBox, err := geom.Bounds(rem)
	if err != nil || remBox.W <= 0 || remBox.H <= 0 {
		return 2, PathObject{}
	}
	shifted, err := geom.Transform(rem, TranslationMatrix(-remBox.X, -remBox.Y))
	if err != nil {
		return 2, PathObject{}
	}
	abbr, err := shifted.OFD()
	if err != nil || abbr == "" {
		return 2, PathObject{}
	}
	next := cloneEditorData(pathObj)
	next.Boundary = editorBoxString(remBox)
	next.CTM = ""
	next.AbbreviatedData = abbr
	next.Rule = ""
	if stroke && !fill {
		t, f := true, false
		next.Fill = &t
		next.Stroke = &f
		if pathObj.StrokeColor != nil {
			fc := cloneEditorData(FillColor(*pathObj.StrokeColor))
			next.FillColor = &fc
		} else {
			next.FillColor = &FillColor{Value: "0 0 0"}
		}
		next.StrokeColor = nil
		next.LineWidth = 0
		next.LineWidthSet = false
	}
	return 1, next
}

// redactTextObject 物理删除与脱敏框相交的字形字符并按簇保留多对多CGTransform，返回0不变、1局部改写、2全部删除
// 入参: t 原文字对象, runs 对应主页面字形度量结果, boxes 页面脱敏框列表, pageBox 页面物理边界
// 返回: int 处理动作, TextObject 局部改写后的文字对象
func (e *Editor) redactTextObject(t TextObject, runs []TextRun, boxes []Box, pageBox Box) (int, TextObject) {
	boundary, boundErr := ParseBox(t.Boundary)
	var charBoxes []Box
	for _, run := range runs {
		for _, b := range run.Boxes {
			charBoxes = append(charBoxes, Box{X: b.X + pageBox.X, Y: b.Y + pageBox.Y, W: b.W, H: b.H})
		}
	}
	boundaryHit := boundErr == nil && boxIntersectsAny(boundary, boxes)
	charHit := false
	for _, cb := range charBoxes {
		if boxIntersectsAny(cb, boxes) {
			charHit = true
			break
		}
	}
	if !boundaryHit && !charHit {
		return 0, TextObject{}
	}
	if boundErr == nil && boxContainedInAny(boundary, boxes) {
		return 2, TextObject{}
	}
	chars := []rune(t.Text())
	if len(chars) == 0 {
		return 0, TextObject{}
	}
	if len(charBoxes) != len(chars) {
		if boundaryHit {
			return 2, TextObject{}
		}
		return 0, TextObject{}
	}
	type effChar struct {
		charIdx int
		ch      rune
		keep    bool
	}
	var clipPoints []Point
	var clipPtErr error
	var objMat Matrix
	if t.Clips != nil && boundErr == nil {
		clipPoints, clipPtErr = e.selectionTextPoints(t)
		objMat = TranslationMatrix(boundary.X, boundary.Y).Multiply(NewMatrix(t.CTM))
	}
	effective := make([]effChar, 0, len(chars))
	removedAny := false
	lines := newTextLineScanner(t)
	charIdx := 0
	for _, tc := range t.TextCode {
		if lines.next(tc) {
			charIdx++
		}
		tcRunes := textCodeRunes(tc.Value)
		if tc.Index != "" {
			tcRunes = []rune{'\uFFFC'}
		}
		for _, ch := range tcRunes {
			if charIdx >= len(charBoxes) {
				if boundaryHit {
					return 2, TextObject{}
				}
				return 0, TextObject{}
			}
			cb := charBoxes[charIdx]
			hit := boxIntersectsAny(cb, boxes)
			if !hit && t.Clips != nil && !unicode.IsSpace(ch) && (cb.W <= 0 || cb.H <= 0) {
				if boundErr == nil && clipPtErr == nil && charIdx < len(clipPoints) {
					px, py := objMat.Transform(clipPoints[charIdx].X, clipPoints[charIdx].Y)
					sz := max(t.Size, 1.0)
					approx := Box{X: px - sz*0.25, Y: py - sz, W: sz, H: sz * 1.2}
					if boxIntersectsAny(approx, boxes) {
						hit = true
					}
				} else if boundaryHit {
					hit = true
				}
			}
			if hit {
				removedAny = true
			}
			effective = append(effective, effChar{charIdx: charIdx, ch: ch, keep: !hit})
			charIdx++
		}
	}
	if !removedAny {
		return 0, TextObject{}
	}
	type cgCluster struct {
		mapping CGTransform
		start   int
		end     int
		valid   bool
	}
	clusters := make([]cgCluster, 0, len(t.CGTransform))
	for _, m := range t.CGTransform {
		codeCount := m.CodeCount
		if codeCount <= 0 {
			codeCount = 1
		}
		start := m.CodePosition
		end := start + codeCount
		if start < 0 || end > len(effective) {
			continue
		}
		clusterRemoved := false
		for idx := start; idx < end; idx++ {
			if !effective[idx].keep {
				clusterRemoved = true
				break
			}
		}
		if clusterRemoved {
			for idx := start; idx < end; idx++ {
				effective[idx].keep = false
			}
			continue
		}
		clusters = append(clusters, cgCluster{mapping: m, start: start, end: end, valid: true})
	}
	keptCount := 0
	for _, ec := range effective {
		if ec.keep {
			keptCount++
		}
	}
	if keptCount == 0 {
		return 2, TextObject{}
	}
	points, err := e.selectionTextPoints(t)
	if err != nil || len(points) != len(chars) {
		return 2, TextObject{}
	}
	clusterByStart := make(map[int]cgCluster, len(clusters))
	for _, c := range clusters {
		if c.valid {
			clusterByStart[c.start] = c
		}
	}
	oldToNew := make([]int, len(effective))
	for i := range oldToNew {
		oldToNew[i] = -1
	}
	var codes []TextCode
	keptIdx := 0
	emitRange := func(start, end int) {
		for idx := start; idx < end; {
			if c, ok := clusterByStart[idx]; ok && c.end <= end {
				pt := points[effective[c.start].charIdx]
				var sb strings.Builder
				for k := c.start; k < c.end; k++ {
					sb.WriteRune(effective[k].ch)
					oldToNew[k] = keptIdx
					keptIdx++
				}
				tc := TextCode{X: ofdNumber(pt.X), Y: ofdNumber(pt.Y), Value: escapeOFDText(sb.String())}
				if c.mapping.GlyphCount > 1 && c.end-c.start == c.mapping.GlyphCount {
					dxVals := make([]string, 0, c.end-c.start-1)
					dyVals := make([]string, 0, c.end-c.start-1)
					hasDY := false
					for k := c.start + 1; k < c.end; k++ {
						prevPt := points[effective[k-1].charIdx]
						curPt := points[effective[k].charIdx]
						dxVals = append(dxVals, ofdNumber(curPt.X-prevPt.X))
						dy := curPt.Y - prevPt.Y
						if math.Abs(dy) > 1e-6 {
							hasDY = true
						}
						dyVals = append(dyVals, ofdNumber(dy))
					}
					tc.DeltaX = strings.Join(dxVals, " ")
					if hasDY {
						tc.DeltaY = strings.Join(dyVals, " ")
					}
				}
				codes = append(codes, tc)
				idx = c.end
				continue
			}
			ec := effective[idx]
			if ec.keep {
				pt := points[ec.charIdx]
				codes = append(codes, TextCode{X: ofdNumber(pt.X), Y: ofdNumber(pt.Y), Value: escapeOFDText(string(ec.ch))})
				oldToNew[idx] = keptIdx
				keptIdx++
			}
			idx++
		}
	}
	offset := 0
	for _, tc := range t.TextCode {
		n := len(textCodeRunes(tc.Value))
		if n == 0 || offset+n > len(effective) {
			break
		}
		allKeep := true
		for k := offset; k < offset+n; k++ {
			if !effective[k].keep {
				allKeep = false
				break
			}
		}
		if allKeep {
			codes = append(codes, cloneEditorData(tc))
			for k := offset; k < offset+n; k++ {
				oldToNew[k] = keptIdx
				keptIdx++
			}
		} else {
			emitRange(offset, offset+n)
		}
		offset += n
	}
	if offset < len(effective) {
		emitRange(offset, len(effective))
	}
	var transforms []CGTransform
	for _, c := range clusters {
		if !c.valid || oldToNew[c.start] < 0 {
			continue
		}
		nextMap := c.mapping
		nextMap.CodePosition = oldToNew[c.start]
		transforms = append(transforms, nextMap)
	}
	next := cloneEditorData(t)
	next.TextCode = codes
	next.CGTransform = transforms
	next.layout = nil
	return 1, next
}

// redactImagePixels 将图片中落入页面脱敏区域的像素永久覆写为实心遮罩色并编码为PNG，支持蒙版预合成与旋转精确涂黑
// 入参: renderer 页面渲染器, img 图片对象, parentMatrix 父级页面变换矩阵, boxes 页面脱敏框列表, fillRGBA 遮罩像素色
// 返回: []byte 脱敏后PNG字节（未相交返回nil）, error 解码或编码错误
func (e *Editor) redactImagePixels(renderer *Renderer, img ImageObject, parentMatrix Matrix, boxes []Box, fillRGBA color.NRGBA) ([]byte, error) {
	boundary, err := ParseBox(img.Boundary)
	if err != nil || boundary.W <= 0 || boundary.H <= 0 {
		return nil, nil
	}
	ctm := NewMatrix(img.CTM)
	if img.CTM == "" {
		ctm = Matrix{a: boundary.W, d: boundary.H}
	}
	toPage := parentMatrix.Multiply(TranslationMatrix(boundary.X, boundary.Y)).Multiply(ctm)
	inv, ok := toPage.Invert()
	if !ok {
		return nil, nil
	}
	srcImg, err := renderer.ImageResource(img.ResourceID)
	if err != nil || srcImg == nil {
		return nil, err
	}
	if img.ImageMask != "" {
		mask, maskErr := renderer.imageObjectMask(img, srcImg)
		if maskErr != nil {
			return nil, maskErr
		}
		srcImg, err = imageWithEffectsCompat(context.Background(), srcImg, mask, nil, renderer.compatibility.RelaxImageMask, false)
		if err != nil {
			return nil, err
		}
	}
	bounds := srcImg.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return nil, nil
	}
	axisAligned := math.Abs(toPage.b) <= 1e-9 && math.Abs(toPage.c) <= 1e-9
	type pixelTask struct {
		rect image.Rectangle
		box  Box
	}
	var tasks []pixelTask
	for _, rb := range boxes {
		corners := [4]Point{
			{X: rb.X, Y: rb.Y},
			{X: rb.X + rb.W, Y: rb.Y},
			{X: rb.X + rb.W, Y: rb.Y + rb.H},
			{X: rb.X, Y: rb.Y + rb.H},
		}
		minU, minV := math.Inf(1), math.Inf(1)
		maxU, maxV := math.Inf(-1), math.Inf(-1)
		for _, pt := range corners {
			u, v := inv.Transform(pt.X, pt.Y)
			if u < minU {
				minU = u
			}
			if u > maxU {
				maxU = u
			}
			if v < minV {
				minV = v
			}
			if v > maxV {
				maxV = v
			}
		}
		x0 := max(0, int(math.Floor(minU*float64(w))))
		y0 := max(0, int(math.Floor(minV*float64(h))))
		x1 := min(w, int(math.Ceil(maxU*float64(w))))
		y1 := min(h, int(math.Ceil(maxV*float64(h))))
		if x1 > x0 && y1 > y0 {
			tasks = append(tasks, pixelTask{rect: image.Rect(x0, y0, x1, y1), box: rb})
		}
	}
	if len(tasks) == 0 {
		return nil, nil
	}
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), srcImg, bounds.Min, draw.Src)
	fillImg := image.NewUniform(fillRGBA)
	painted := false
	for _, task := range tasks {
		if axisAligned {
			draw.Draw(dst, task.rect, fillImg, image.Point{}, draw.Src)
			painted = true
			continue
		}
		rb := task.box
		invW, invH := 1.0/float64(w), 1.0/float64(h)
		halfX := 0.5 * (math.Abs(toPage.a*invW) + math.Abs(toPage.c*invH))
		halfY := 0.5 * (math.Abs(toPage.b*invW) + math.Abs(toPage.d*invH))
		for py := task.rect.Min.Y; py < task.rect.Max.Y; py++ {
			v := (float64(py) + 0.5) * invH
			for px := task.rect.Min.X; px < task.rect.Max.X; px++ {
				u := (float64(px) + 0.5) * invW
				pageX, pageY := toPage.Transform(u, v)
				if pageX+halfX >= rb.X && pageX-halfX <= rb.X+rb.W && pageY+halfY >= rb.Y && pageY-halfY <= rb.Y+rb.H {
					dst.SetNRGBA(px, py, fillRGBA)
					painted = true
				}
			}
		}
	}
	if !painted {
		return nil, nil
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, dst); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// redactCompositePath 递归物理销毁复合对象内部与脱敏框相交的文字、路径及局部像素图片，并同步清除富文本明文元数据
// 入参: page 零基页码, path 复合对象路径, boxes 页面脱敏框列表, fillRGBA 遮罩像素色, report 统计累计
// 返回: bool 该复合对象是否已被整体删空, error 编辑错误
func (e *Editor) redactCompositePath(page int, path ObjectPath, boxes []Box, fillRGBA color.NRGBA, report *RedactionReport) (bool, error) {
	members, err := e.CompositeObjects(page, path)
	if err != nil {
		return false, err
	}
	var delIndexes []int
	var partialImages []int
	var partialTexts []int
	var partialPaths []int
	modified := false
	for i, m := range members {
		if !boxIntersectsAny(m.Bounds, boxes) {
			continue
		}
		switch m.Object.Type {
		case "TextObject":
			if boxContainedInAny(m.Bounds, boxes) {
				delIndexes = append(delIndexes, i)
				report.RemovedText++
			} else {
				partialTexts = append(partialTexts, i)
			}
		case "PathObject":
			if boxContainedInAny(m.Bounds, boxes) {
				delIndexes = append(delIndexes, i)
				report.MaskedPaths++
			} else {
				partialPaths = append(partialPaths, i)
			}
		case "ImageObject":
			if boxContainedInAny(m.Bounds, boxes) {
				delIndexes = append(delIndexes, i)
				report.MaskedImages++
			} else {
				partialImages = append(partialImages, i)
			}
		case "CompositeObject":
			subPath := ObjectPath{ID: path.ID, Children: append(slices.Clone(path.Children), i)}
			if boxContainedInAny(m.Bounds, boxes) {
				delIndexes = append(delIndexes, i)
				e.countCompositeRedactionStats(page, subPath, report)
			} else {
				emptied, subErr := e.redactCompositePath(page, subPath, boxes, fillRGBA, report)
				if subErr != nil {
					return false, subErr
				}
				if emptied {
					delIndexes = append(delIndexes, i)
				} else {
					modified = true
				}
			}
		}
	}
	for _, txtIdx := range partialTexts {
		deleteMember := false
		err := e.editCompositeObjects(page, path, []int{txtIdx}, func(r *Renderer, nodes []*editorCompositeNode, _ []CompositeMember) error {
			node := nodes[0]
			t := node.object.TextObject
			if !node.boundaryInCTM || !matrixAxisAligned(node.parent) {
				deleteMember = true
				return nil
			}
			inv, ok := node.parent.Invert()
			if !ok {
				deleteMember = true
				return nil
			}
			localBoxes := make([]Box, len(boxes))
			for bi, rb := range boxes {
				localBoxes[bi] = inv.TransformBox(rb)
			}
			positioned, posErr := r.positionText(t, RenderState{}, textPosMetricsOnly)
			if posErr != nil {
				deleteMember = true
				return nil
			}
			action, nextText := e.redactTextObject(t, []TextRun{positioned.Run}, localBoxes, Box{})
			if action == 0 {
				return nil
			}
			if action == 2 {
				deleteMember = true
				return nil
			}
			nextObj := cloneEditorData(node.object)
			nextObj.TextObject = nextText
			if err := node.update(nextObj); err != nil {
				return err
			}
			modified = true
			report.RemovedText++
			return nil
		})
		if err != nil {
			return false, err
		}
		if deleteMember {
			delIndexes = append(delIndexes, txtIdx)
			report.RemovedText++
		}
	}
	for _, pathIdx := range partialPaths {
		deleteMember := false
		err := e.editCompositeObjects(page, path, []int{pathIdx}, func(_ *Renderer, nodes []*editorCompositeNode, _ []CompositeMember) error {
			node := nodes[0]
			p := node.object.PathObject
			if !node.boundaryInCTM || !matrixAxisAligned(node.parent) {
				deleteMember = true
				return nil
			}
			inv, ok := node.parent.Invert()
			if !ok {
				deleteMember = true
				return nil
			}
			localBoxes := make([]Box, len(boxes))
			for bi, rb := range boxes {
				localBoxes[bi] = inv.TransformBox(rb)
			}
			localBox, ok := objectBoundaryBox(node.object)
			if !ok {
				deleteMember = true
				return nil
			}
			action, nextPath := e.redactPathObject(p, localBox, localBoxes)
			if action == 0 {
				return nil
			}
			if action == 2 {
				deleteMember = true
				return nil
			}
			nextObj := cloneEditorData(node.object)
			nextObj.PathObject = nextPath
			if err := node.update(nextObj); err != nil {
				return err
			}
			modified = true
			report.MaskedPaths++
			return nil
		})
		if err != nil {
			return false, err
		}
		if deleteMember {
			delIndexes = append(delIndexes, pathIdx)
			report.MaskedPaths++
		}
	}
	for _, imgIdx := range partialImages {
		err := e.editCompositeObjects(page, path, []int{imgIdx}, func(r *Renderer, nodes []*editorCompositeNode, _ []CompositeMember) error {
			node := nodes[0]
			if node.object.Type != "ImageObject" {
				return nil
			}
			img := node.object.ImageObject
			parentMat := node.parent
			if !node.boundaryInCTM {
				b, bErr := ParseBox(img.Boundary)
				if bErr == nil {
					imgCopy := img
					imgCopy.Boundary = editorBoxString(Box{X: 0, Y: 0, W: b.W, H: b.H})
					parentMat = TranslationMatrix(b.X, b.Y).Multiply(node.parent)
					img = imgCopy
				}
			}
			masked, maskErr := e.redactImagePixels(r, img, parentMat, boxes, fillRGBA)
			if maskErr != nil || masked == nil {
				return maskErr
			}
			resID, addErr := e.AddImage(masked)
			if addErr != nil {
				return addErr
			}
			nextObj := cloneEditorData(node.object)
			nextObj.ImageObject.ResourceID = resID
			nextObj.ImageObject.Substitution = ""
			nextObj.ImageObject.ImageMask = ""
			if err := node.update(nextObj); err != nil {
				return err
			}
			modified = true
			report.MaskedImages++
			return nil
		})
		if err != nil {
			return false, err
		}
	}
	if len(delIndexes) == len(members) && len(members) > 0 {
		if len(path.Children) == 0 {
			return true, e.DeleteObject(page, path.ID)
		}
		return true, nil
	}
	if len(delIndexes) > 0 {
		if err := e.DeleteCompositeObjects(page, path, delIndexes); err != nil {
			return false, err
		}
		modified = true
	}
	if modified && len(path.Children) == 0 && e.hasRichTextMetadata(page, []string{path.ID}) {
		if err := e.cleanupRichTextMetadata(page, []string{path.ID}); err != nil {
			return false, err
		}
	}
	return false, nil
}

// redactPageTemplates 检查并隔离脱敏当前页绑定的模板页中被脱敏框命中的内容，避免污染其他页面
// 入参: page 零基页码, boxes 页面脱敏框列表, pageBox 页面物理边界, fillRGBA 遮罩像素色, report 统计累计
// 返回: error 模板读写或脱敏错误
func (e *Editor) redactPageTemplates(page int, boxes []Box, pageBox Box, fillRGBA color.NRGBA, report *RedactionReport) error {
	templates, err := e.PageTemplates(page)
	if err != nil || len(templates) == 0 {
		return err
	}
	if err := e.prepareSourceIDs(); err != nil {
		return err
	}
	r, err := e.reader(nil)
	if err != nil {
		return err
	}
	defer r.Close()
	pendingParts := make(map[string][]byte)
	type pendingTpl struct {
		oldID    string
		newID    string
		location string
		zOrder   string
		name     string
	}
	var pendingDefs []pendingTpl
	replacements := make(map[string]string)
	var retiredCandidates []string
	var redactOne func(tplID string, visiting map[string]bool) (string, bool, error)
	redactOne = func(tplID string, visiting map[string]bool) (string, bool, error) {
		normID := editorResourceID(tplID)
		if normID == "" {
			normID = tplID
		}
		if visiting[normID] {
			return "", false, fmt.Errorf("circular template reference %q", tplID)
		}
		visiting[normID] = true
		defer delete(visiting, normID)
		tplDef, err := editorTemplateDefinition(r, tplID)
		if err != nil {
			return "", false, err
		}
		tplContent, err := r.readPageContent(context.Background(), Page{ID: tplDef.ID, BaseLoc: tplDef.BaseLoc}, false, false)
		if err != nil {
			return "", false, err
		}
		cloned := cloneEditorData(*tplContent)
		tplChanged := false
		if len(cloned.Template) > 0 {
			nextTemplates := make([]Template, len(cloned.Template))
			for ti, nested := range cloned.Template {
				nextTemplates[ti] = nested
				nestedNewID, nestedChanged, nestedErr := redactOne(nested.TemplateID, visiting)
				if nestedErr != nil {
					return "", false, nestedErr
				}
				if nestedChanged {
					retiredCandidates = append(retiredCandidates, nested.TemplateID)
					nextTemplates[ti].TemplateID = nestedNewID
					tplChanged = true
				}
			}
			cloned.Template = nextTemplates
		}
		tplRenderer := e.newRenderer(r)
		tplRenderer.SetRenderAnnotations(false)
		unbindTpl := tplRenderer.bindPageResources(tplContent)
		tplOnly := stripCompositeObjectsForText(*tplContent)
		tplOnly.Template = nil
		tplBox, _ := tplRenderer.PageBoxContext(context.Background(), &tplOnly)
		tplText, err := tplRenderer.PageTextContext(context.Background(), &tplOnly)
		if err != nil {
			unbindTpl()
			return "", false, err
		}
		runsByID := make(map[string][]TextRun)
		for _, run := range tplText.Runs {
			if run.ID != "" {
				runsByID[run.ID] = append(runsByID[run.ID], run)
			}
		}
		restoreScope := e.bindParsedScope(tplContent.pageResources)
		for li := range cloned.Content.Layer {
			layer := &cloned.Content.Layer[li]
			kept := make([]GraphicObject, 0, len(layer.Objects))
			for _, obj := range layer.Objects {
				switch obj.Type {
				case "TextObject":
					action, nextText := e.redactTextObject(obj.TextObject, runsByID[obj.TextObject.ID], boxes, tplBox)
					if action == 2 {
						tplChanged = true
						report.RemovedText++
						continue
					}
					if action == 1 {
						tplChanged = true
						report.RemovedText++
						kept = append(kept, GraphicObject{Type: "TextObject", TextObject: nextText})
						continue
					}
				case "ImageObject":
					if imgBox, ok := objectBoundaryBox(obj); ok && boxIntersectsAny(imgBox, boxes) {
						masked, maskErr := e.redactImagePixels(tplRenderer, obj.ImageObject, IdentityMatrix(), boxes, fillRGBA)
						if maskErr != nil {
							restoreScope()
							unbindTpl()
							return "", false, maskErr
						}
						if masked != nil {
							resID, addErr := e.AddImage(masked)
							if addErr != nil {
								restoreScope()
								unbindTpl()
								return "", false, addErr
							}
							nextImg := cloneEditorData(obj.ImageObject)
							nextImg.ResourceID = resID
							nextImg.Substitution = ""
							nextImg.ImageMask = ""
							tplChanged = true
							report.MaskedImages++
							kept = append(kept, GraphicObject{Type: "ImageObject", ImageObject: nextImg})
							continue
						}
					}
				case "PathObject":
					if pathBox, ok := objectBoundaryBox(obj); ok && boxIntersectsAny(pathBox, boxes) {
						action, nextPath := e.redactPathObject(obj.PathObject, pathBox, boxes)
						if action == 2 {
							tplChanged = true
							report.MaskedPaths++
							continue
						}
						if action == 1 {
							tplChanged = true
							report.MaskedPaths++
							kept = append(kept, GraphicObject{Type: "PathObject", PathObject: nextPath})
							continue
						}
					}
				case "CompositeObject":
					if compBox, ok := objectBoundaryBox(obj); ok && boxIntersectsAny(compBox, boxes) {
						tplChanged = true
						e.countCompositeObjectStats(obj.CompositeObject.ResourceID, report, make(map[string]bool))
						continue
					}
				}
				kept = append(kept, obj)
			}
			layer.Objects = kept
		}
		restoreScope()
		unbindTpl()
		if !tplChanged {
			return tplID, false, nil
		}
		tplPath := r.ResPath(tplDef.BaseLoc)
		tplDir := path.Dir(tplPath)
		cloned.PageRes = resolveTemplatePageRes(r, tplDir, cloned.PageRes)
		xmlBytes, err := marshalTransformedTemplateXML(&cloned)
		if err != nil {
			return "", false, err
		}
		root, err := parseEditorXML(xmlBytes)
		if err != nil {
			return "", false, err
		}
		ids := make(map[string]string)
		if err := e.collectCompositeIDs(root, ids); err != nil {
			return "", false, err
		}
		xmlBytes, err = editorXMLRemapOnlyIDs(xmlBytes, root, ids)
		if err != nil {
			return "", false, err
		}
		newID, err := e.nextID()
		if err != nil {
			return "", false, err
		}
		location := packageAvailableName(r, pendingParts, path.Join(tplDir, "Template_"+newID+".xml"))
		pendingParts[location] = xmlBytes
		pendingDefs = append(pendingDefs, pendingTpl{oldID: tplID, newID: newID, location: location, zOrder: tplDef.ZOrder, name: tplDef.Name})
		return newID, true, nil
	}
	visiting := make(map[string]bool)
	for _, ref := range templates {
		newID, changed, err := redactOne(ref.TemplateID, visiting)
		if err != nil {
			return err
		}
		if changed {
			replacements[ref.TemplateID] = newID
			retiredCandidates = append(retiredCandidates, ref.TemplateID)
		}
	}
	if len(pendingDefs) == 0 {
		return nil
	}
	document, err := r.readFile(r.documentRoot)
	if err != nil {
		return err
	}
	entry, err := parseEditorXML(document)
	if err != nil {
		return err
	}
	common := entry.child("CommonData")
	if common == nil {
		return fmt.Errorf("document has no CommonData")
	}
	var fragments []byte
	for _, item := range pendingDefs {
		attrs := ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: item.newID}, {Name: xml.Name{Local: "BaseLoc"}, Value: "/" + item.location}, {Name: xml.Name{Local: "ZOrder"}, Value: editorTemplateOrder(item.zOrder)}}
		if item.name != "" {
			attrs.add("Name", item.name)
		}
		fragment, err := common.containerXML("TemplatePage", attrs, nil)
		if err != nil {
			return err
		}
		fragments = append(fragments, fragment...)
	}
	at := common.close
	if node := common.child("DefaultCS"); node != nil {
		at = node.start
	}
	pendingParts[r.documentRoot] = editorPatchXML(document, []editorXMLPatch{{at, at, fragments}})
	if err := e.commitLayerTemplateParts(r, pendingParts); err != nil {
		return err
	}
	if err := e.replacePageTemplates(page, replacements); err != nil {
		return err
	}
	return e.retireUnreferencedTemplates(retiredCandidates)
}

// stripCompositeObjectsForText 复制页面图层结构并剥离顶层CompositeObject，避免复合体子文字ID与顶层TextObject冲突
// 入参: page 页面内容
// 返回: PageContent 仅保留顶层非复合图元的浅拷贝页面
func stripCompositeObjectsForText(page PageContent) PageContent {
	if len(page.Content.Layer) == 0 {
		return page
	}
	layers := make([]Layer, len(page.Content.Layer))
	for i, src := range page.Content.Layer {
		layer := src
		layer.CompositeObject = nil
		layer.PageBlock = nil
		if len(src.Objects) > 0 {
			filtered := make([]GraphicObject, 0, len(src.Objects))
			for _, obj := range src.Objects {
				if obj.Type != "CompositeObject" {
					filtered = append(filtered, obj)
				}
			}
			layer.Objects = filtered
		}
		layers[i] = layer
	}
	page.Content.Layer = layers
	return page
}

// countCompositeRedactionStats 按复合对象实际成员类型累计脱敏删除计数
// 入参: page 零基页码, path 复合对象路径, report 统计累计
func (e *Editor) countCompositeRedactionStats(page int, path ObjectPath, report *RedactionReport) {
	members, err := e.CompositeObjects(page, path)
	if err != nil || len(members) == 0 {
		report.RemovedText++
		return
	}
	for i, m := range members {
		switch m.Object.Type {
		case "TextObject":
			report.RemovedText++
		case "ImageObject":
			report.MaskedImages++
		case "PathObject":
			report.MaskedPaths++
		case "CompositeObject":
			subPath := ObjectPath{ID: path.ID, Children: append(slices.Clone(path.Children), i)}
			e.countCompositeRedactionStats(page, subPath, report)
		}
	}
}

// countCompositeObjectStats 按复合资源定义递归统计成员对象类型计数
// 入参: resourceID 复合资源标识, report 统计累计, visiting 防循环访问集合
func (e *Editor) countCompositeObjectStats(resourceID string, report *RedactionReport, visiting map[string]bool) {
	key := editorResourceID(resourceID)
	if key == "" || visiting[key] {
		return
	}
	visiting[key] = true
	defer delete(visiting, key)
	res, err := e.compositeDefinition(resourceID)
	if err != nil || res.unit == nil || len(res.unit.Objects) == 0 {
		report.RemovedText++
		return
	}
	for _, obj := range res.unit.Objects {
		switch obj.Type {
		case "TextObject":
			report.RemovedText++
		case "ImageObject":
			report.MaskedImages++
		case "PathObject":
			report.MaskedPaths++
		case "CompositeObject":
			e.countCompositeObjectStats(obj.CompositeObject.ResourceID, report, visiting)
		}
	}
}

// mergeLineBoxes 将同行相邻字符框合并为紧凑行矩形以减少冗余遮罩数量，避开竖排、反序或大倾角误合并
// 入参: boxes 原始字符框列表
// 返回: []Box 合并后的行矩形列表
func mergeLineBoxes(boxes []Box) []Box {
	var merged []Box
	for _, b := range boxes {
		if b.W <= 0 || b.H <= 0 {
			continue
		}
		if len(merged) > 0 {
			last := &merged[len(merged)-1]
			lastMidY := last.Y + last.H/2
			curMidY := b.Y + b.H/2
			minH := math.Min(last.H, b.H)
			maxH := math.Max(last.H, b.H)
			heightClose := maxH <= minH*1.8+0.5
			yAligned := math.Abs(lastMidY-curMidY) <= math.Max(0.6, minH*0.35)
			xGap := b.X - (last.X + last.W)
			xAdjacent := xGap >= -math.Min(last.W, b.W)*0.5 && xGap <= math.Max(1.5, minH*1.2)
			if heightClose && yAligned && xAdjacent {
				x1 := math.Min(last.X, b.X)
				y1 := math.Min(last.Y, b.Y)
				x2 := math.Max(last.X+last.W, b.X+b.W)
				y2 := math.Max(last.Y+last.H, b.Y+b.H)
				cand := Box{X: x1, Y: y1, W: x2 - x1, H: y2 - y1}
				if cand.H <= maxH*1.4+0.5 {
					*last = cand
					continue
				}
			}
		}
		merged = append(merged, b)
	}
	return merged
}

// boxIntersectsAny 判断矩形是否与任一候选区域相交
// 入参: box 目标矩形, list 候选区域列表
// 返回: bool 是否存在相交
func boxIntersectsAny(box Box, list []Box) bool {
	for _, item := range list {
		if boxesIntersect(box, item) {
			return true
		}
	}
	return false
}

// boxContainedInAny 判断矩形是否完全落入任一候选区域内
// 入参: box 目标矩形, list 候选区域列表
// 返回: bool 是否完全包含
func boxContainedInAny(box Box, list []Box) bool {
	const eps = 1e-4
	for _, item := range list {
		if box.X >= item.X-eps && box.Y >= item.Y-eps && box.X+box.W <= item.X+item.W+eps && box.Y+box.H <= item.Y+item.H+eps {
			return true
		}
	}
	return false
}

// parseRGBString 解析空格分隔的RGB颜色字符串为不透明NRGBA像素值
// 入参: raw RGB字符串, fallback 默认颜色
// 返回: color.NRGBA 解析结果
func parseRGBString(raw string, fallback color.NRGBA) color.NRGBA {
	var r, g, b int
	if n, err := fmt.Sscan(raw, &r, &g, &b); err == nil && n == 3 {
		return color.NRGBA{R: uint8(max(0, min(255, r))), G: uint8(max(0, min(255, g))), B: uint8(max(0, min(255, b))), A: 255}
	}
	return fallback
}

// checkValidRedactText 校验脱敏覆盖文字编码合法性
// 入参: text 待校验文字
// 返回: bool 是否有效
func checkValidRedactText(text string) bool {
	return utf8.ValidString(text) && !strings.ContainsAny(text, "\r\t")
}
