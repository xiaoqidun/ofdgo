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
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"reflect"
	"slices"
	"strings"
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
	byPage := make(map[int][]Box)
	var pageList []int
	for _, r := range regions {
		if r.Page < 0 || r.Page >= e.PageCount() {
			return RedactionReport{}, fmt.Errorf("page index %d out of range", r.Page)
		}
		if err := validateCreationBox(r.Box); err != nil {
			return RedactionReport{}, err
		}
		if _, exists := byPage[r.Page]; !exists {
			pageList = append(pageList, r.Page)
		}
		byPage[r.Page] = append(byPage[r.Page], r.Box)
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
			if err := e.redactPage(page, byPage[page], fillColor, fillRGBA, options.OverlayText, overlayColor, overlayFont, options.OverlaySize, options.CleanRemarks, &report); err != nil {
				return err
			}
			report.Pages = append(report.Pages, page)
		}
		return nil
	})
	if err != nil {
		return RedactionReport{}, err
	}
	return report, nil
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
	var regions []RedactionRegion
	for _, page := range indices {
		pageBox, boxErr := e.pageAreaBox(page)
		if boxErr != nil {
			return RedactionReport{}, boxErr
		}
		text, textErr := renderer.PageTextByIndex(page)
		if textErr != nil {
			return RedactionReport{}, textErr
		}
		if err := text.searchCompiled(context.Background(), compiled, func(match TextMatch) error {
			for _, b := range mergeLineBoxes(match.Boxes) {
				regions = append(regions, RedactionRegion{
					Page: page,
					Box:  Box{X: b.X + pageBox.X, Y: b.Y + pageBox.Y, W: b.W, H: b.H},
				})
			}
			return nil
		}); err != nil {
			return RedactionReport{}, err
		}
	}
	if len(regions) == 0 {
		return RedactionReport{}, nil
	}
	return e.RedactRegions(regions, options)
}

// redactPage 对单页执行文字拆删、图片涂黑、路径切除、批注清理与遮罩绘制
// 入参: page 零基页码, boxes 页面物理坐标系脱敏框列表, fillColor 填充RGB, fillRGBA 填充像素色, overlayText 覆盖文字, overlayColor 覆盖色, overlayFont 覆盖字体, overlaySize 覆盖字号, cleanRemarks 是否清理相交注解, report 统计累计
// 返回: error 执行错误
func (e *Editor) redactPage(page int, boxes []Box, fillColor string, fillRGBA color.NRGBA, overlayText, overlayColor, overlayFont string, overlaySize float64, cleanRemarks bool, report *RedactionReport) error {
	defer e.bindPageIndex(page)()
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
	renderer := e.newRenderer(reader)
	pageText, err := renderer.PageTextByIndex(page)
	if err != nil {
		return err
	}
	textRunsByID := make(map[string][]TextRun)
	for _, run := range pageText.Runs {
		if run.ID != "" {
			textRunsByID[run.ID] = append(textRunsByID[run.ID], run)
		}
	}
	var toDelete []string
	var toUpdate []GraphicObject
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
				masked, err := e.redactImagePixels(renderer, img, boxes, fillRGBA)
				if err != nil {
					return err
				}
				if masked != nil {
					if err := e.ReplaceImage(page, img.ID, masked, ""); err != nil {
						return err
					}
					if img.ImageMask != "" {
						cleared := cloneEditorData(img)
						cleared.ImageMask = ""
						toUpdate = append(toUpdate, GraphicObject{Type: "ImageObject", ImageObject: cleared})
					}
					report.MaskedImages++
				}
			case "PathObject":
				pathObj := object.PathObject
				pathBox, ok := objectBoundaryBox(object)
				if !ok || !boxIntersectsAny(pathBox, boxes) {
					continue
				}
				if boxContainedInAny(pathBox, boxes) {
					toDelete = append(toDelete, pathObj.ID)
					report.MaskedPaths++
				} else {
					for _, rb := range boxes {
						if boxesIntersect(pathBox, rb) {
							if err := e.EraseObjects(page, []string{pathObj.ID}, rb); err == nil {
								report.MaskedPaths++
							}
						}
					}
				}
			case "CompositeObject":
				comp := object.CompositeObject
				compBox, ok := objectBoundaryBox(object)
				if !ok || !boxIntersectsAny(compBox, boxes) {
					continue
				}
				if boxContainedInAny(compBox, boxes) {
					toDelete = append(toDelete, comp.ID)
					report.RemovedText++
					continue
				}
				if err := e.redactCompositeObject(page, comp.ID, boxes, report); err != nil {
					return err
				}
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
	if cleanRemarks {
		if annots, err := e.Annotations(page); err == nil {
			var delAnnots []string
			for _, annot := range annots {
				if annot.Width <= 0 || annot.Height <= 0 {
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
	}
	for _, rb := range boxes {
		fill, stroke := true, false
		maskPath := PathObject{
			Boundary:        editorBoxString(rb),
			Fill:            &fill,
			Stroke:          &stroke,
			FillColor:       &FillColor{Value: fillColor},
			AbbreviatedData: fmt.Sprintf("M 0 0 L %s 0 L %s %s L 0 %s C", ofdNumber(rb.W), ofdNumber(rb.W), ofdNumber(rb.H), ofdNumber(rb.H)),
		}
		if _, err := e.AddObject(page, GraphicObject{Type: "PathObject", PathObject: maskPath}); err != nil {
			return err
		}
		if overlayText != "" && overlayFont != "" {
			size := overlaySize
			if size <= 0 {
				size = math.Max(2.0, math.Min(4.5, rb.H*0.55))
			}
			txt := TextObject{
				Boundary:  editorBoxString(rb),
				Font:      overlayFont,
				Size:      size,
				FillColor: &FillColor{Value: overlayColor},
			}
			if err := e.LayoutText(&txt, overlayText, TextLayout{Align: "center", AutoBidi: true}); err == nil {
				_, _ = e.AddObject(page, GraphicObject{Type: "TextObject", TextObject: txt})
			}
		}
	}
	return nil
}

// redactTextObject 物理删除与脱敏框相交的字形字符，返回0不变、1局部改写、2全部删除
// 入参: t 原文字对象, runs 对应字形度量结果, boxes 页面脱敏框列表, pageBox 页面物理边界
// 返回: int 处理动作, TextObject 局部改写后的文字对象
func (e *Editor) redactTextObject(t TextObject, runs []TextRun, boxes []Box, pageBox Box) (int, TextObject) {
	boundary, err := ParseBox(t.Boundary)
	if err != nil || !boxIntersectsAny(boundary, boxes) {
		return 0, TextObject{}
	}
	if boxContainedInAny(boundary, boxes) {
		return 2, TextObject{}
	}
	var charBoxes []Box
	for _, run := range runs {
		for _, b := range run.Boxes {
			charBoxes = append(charBoxes, Box{X: b.X + pageBox.X, Y: b.Y + pageBox.Y, W: b.W, H: b.H})
		}
	}
	chars := []rune(t.Text())
	if len(chars) == 0 {
		return 0, TextObject{}
	}
	if len(charBoxes) != len(chars) {
		return 2, TextObject{}
	}
	removedAny := false
	keptCount := 0
	keep := make([]bool, len(chars))
	for i, ch := range chars {
		if ch == '\n' {
			continue
		}
		if boxIntersectsAny(charBoxes[i], boxes) {
			removedAny = true
			continue
		}
		keep[i] = true
		keptCount++
	}
	if !removedAny {
		return 0, TextObject{}
	}
	if keptCount == 0 {
		return 2, TextObject{}
	}
	points, err := e.selectionTextPoints(t)
	if err != nil || len(points) != len(chars) {
		return 2, TextObject{}
	}
	glyphs := make(map[int]string)
	for _, mapping := range t.CGTransform {
		if mapping.CodeCount == mapping.GlyphCount {
			for j, g := range strings.Fields(mapping.Glyphs) {
				glyphs[mapping.CodePosition+j] = g
			}
		}
	}
	var codes []TextCode
	var transforms []CGTransform
	srcGlyphIdx := 0
	keptIdx := 0
	for i, ch := range chars {
		if ch == '\n' {
			continue
		}
		if keep[i] {
			pt := points[i]
			codes = append(codes, TextCode{X: ofdNumber(pt.X), Y: ofdNumber(pt.Y), Value: escapeOFDText(string(ch))})
			if g, ok := glyphs[srcGlyphIdx]; ok {
				transforms = append(transforms, CGTransform{CodePosition: keptIdx, CodeCount: 1, GlyphCount: 1, Glyphs: g})
			}
			keptIdx++
		}
		srcGlyphIdx++
	}
	next := cloneEditorData(t)
	next.TextCode = codes
	next.CGTransform = transforms
	next.layout = nil
	return 1, next
}

// redactImagePixels 将图片中落入页面脱敏区域的像素永久覆写为实心遮罩色并编码为PNG
// 入参: renderer 页面渲染器, img 图片对象, boxes 页面脱敏框列表, fillRGBA 遮罩像素色
// 返回: []byte 脱敏后PNG字节（未相交返回nil）, error 解码或编码错误
func (e *Editor) redactImagePixels(renderer *Renderer, img ImageObject, boxes []Box, fillRGBA color.NRGBA) ([]byte, error) {
	boundary, err := ParseBox(img.Boundary)
	if err != nil || boundary.W <= 0 || boundary.H <= 0 {
		return nil, nil
	}
	ctm := NewMatrix(img.CTM)
	if img.CTM == "" {
		ctm = Matrix{a: boundary.W, d: boundary.H}
	}
	toPage := TranslationMatrix(boundary.X, boundary.Y).Multiply(ctm)
	inv, ok := toPage.Invert()
	if !ok {
		return nil, nil
	}
	srcImg, err := renderer.ImageResource(img.ResourceID)
	if err != nil || srcImg == nil {
		return nil, err
	}
	bounds := srcImg.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return nil, nil
	}
	var pixelRects []image.Rectangle
	for _, rb := range boxes {
		if !boxesIntersect(boundary, rb) {
			continue
		}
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
			pixelRects = append(pixelRects, image.Rect(x0, y0, x1, y1))
		}
	}
	if len(pixelRects) == 0 {
		return nil, nil
	}
	dst := image.NewNRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), srcImg, bounds.Min, draw.Src)
	fillImg := image.NewUniform(fillRGBA)
	for _, rect := range pixelRects {
		draw.Draw(dst, rect, fillImg, image.Point{}, draw.Src)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, dst); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// redactCompositeObject 销毁复合对象内部与脱敏框相交的文字和图片成员
// 入参: page 零基页码, id 复合对象标识, boxes 页面脱敏框列表, report 统计累计
// 返回: error 编辑错误
func (e *Editor) redactCompositeObject(page int, id string, boxes []Box, report *RedactionReport) error {
	path := ObjectPath{ID: id}
	members, err := e.CompositeObjects(page, path)
	if err != nil {
		return err
	}
	var delIndexes []int
	for i, m := range members {
		if !boxIntersectsAny(m.Bounds, boxes) {
			continue
		}
		switch m.Object.Type {
		case "TextObject":
			delIndexes = append(delIndexes, i)
			report.RemovedText++
		case "PathObject":
			if boxContainedInAny(m.Bounds, boxes) {
				delIndexes = append(delIndexes, i)
				report.MaskedPaths++
			}
		case "ImageObject":
			if boxContainedInAny(m.Bounds, boxes) {
				delIndexes = append(delIndexes, i)
				report.MaskedImages++
			}
		}
	}
	if len(delIndexes) == 0 {
		return nil
	}
	if len(delIndexes) == len(members) {
		return e.DeleteObject(page, id)
	}
	return e.DeleteCompositeObjects(page, path, delIndexes)
}

// mergeLineBoxes 将同行相邻字符框合并为紧凑行矩形以减少冗余遮罩数量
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
			sameRow := math.Abs(last.Y-b.Y) <= math.Max(0.8, math.Min(last.H, b.H)*0.5) && b.X >= last.X-0.5 && b.X <= last.X+last.W+math.Max(2.0, last.H*1.5)
			if sameRow {
				x1 := math.Min(last.X, b.X)
				y1 := math.Min(last.Y, b.Y)
				x2 := math.Max(last.X+last.W, b.X+b.W)
				y2 := math.Max(last.Y+last.H, b.Y+b.H)
				*last = Box{X: x1, Y: y1, W: x2 - x1, H: y2 - y1}
				continue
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
