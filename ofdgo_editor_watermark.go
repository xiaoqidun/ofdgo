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
	"context"
	"encoding/xml"
	"fmt"
	"math"
)

// WatermarkOptions 配置水印旋转、居中和平铺，RelativeArea为页面归一化比例区域，nil使用整页
// Angle为顺时针角度，Gap为平铺最小毫米间距，零值使用10毫米
// 非平铺时RelativeArea宽高同时为零表示中心点定位，不缩放图元
type WatermarkOptions struct {
	Creator      string
	Angle        float64
	Tile         bool
	RelativeArea *Box
	Gap          float64
}

// layoutWatermark 按绘制范围布局独立水印外观，保留页面原点及图元变换
// 入参: ctx 取消上下文, base 水印图元, bounds 绘制范围, box 原始尺寸, options 布局选项, page 页面范围
// 返回: Annotation 水印注解, error 取消或布局错误
func layoutWatermark(ctx context.Context, base GraphicObject, bounds, box Box, options WatermarkOptions, page Box) (Annotation, error) {
	area := page
	if options.RelativeArea != nil {
		area = Box{X: page.X + options.RelativeArea.X*page.W, Y: page.Y + options.RelativeArea.Y*page.H, W: options.RelativeArea.W * page.W, H: options.RelativeArea.H * page.H}
	}
	if !finite(page.X) || !finite(page.Y) || !finite(page.W) || !finite(page.H) || page.W <= 0 || page.H <= 0 {
		return Annotation{}, fmt.Errorf("invalid watermark page area")
	}
	scale := 1.0
	if area.W > 0 && area.H > 0 {
		scale = math.Min(1, math.Min(area.W/bounds.W, area.H/bounds.H))
	}
	if scale != 1 {
		matrix := Matrix{a: scale, d: scale}
		base = transformEditorMatrix(base, matrix)
		bounds = matrix.TransformBox(bounds)
	}
	var extent Box
	switch base.Type {
	case "TextObject":
		if base.TextObject == nil {
			return Annotation{}, fmt.Errorf("invalid watermark object")
		}
		extent, _ = ParseBox(base.TextObject.Boundary)
	case "ImageObject":
		if base.ImageObject == nil {
			return Annotation{}, fmt.Errorf("invalid watermark object")
		}
		extent, _ = ParseBox(base.ImageObject.Boundary)
	default:
		return Annotation{}, fmt.Errorf("invalid watermark object")
	}
	columns, rows := 1.0, 1.0
	if options.Tile {
		angle := math.Mod(options.Angle, 360) * math.Pi / 180
		width := math.Max(bounds.W, (math.Abs(math.Cos(angle))*box.W+math.Abs(math.Sin(angle))*box.H)*scale)
		height := math.Max(bounds.H, (math.Abs(math.Sin(angle))*box.W+math.Abs(math.Cos(angle))*box.H)*scale)
		stepX, stepY := width+options.Gap, height+options.Gap
		if !finite(stepX) || !finite(stepY) || stepX <= 0 || stepY <= 0 {
			return Annotation{}, fmt.Errorf("invalid watermark tile step")
		}
		columns = math.Max(1, math.Floor((area.W+options.Gap)/stepX))
		rows = math.Max(1, math.Floor((area.H+options.Gap)/stepY))
	} else {
		area = Box{X: area.X + (area.W-bounds.W)/2, Y: area.Y + (area.H-bounds.H)/2, W: bounds.W, H: bounds.H}
	}
	maxCount := float64(math.MaxInt)
	if uint64(math.MaxInt) >= 1<<53 {
		maxCount = math.Nextafter(maxCount, 0)
	}
	if !finite(columns) || !finite(rows) || columns < 1 || rows < 1 || columns > maxCount || rows > maxCount {
		return Annotation{}, fmt.Errorf("invalid watermark tile count")
	}
	colCount, rowCount := int(columns), int(rows)
	if colCount < 1 || rowCount < 1 || colCount > math.MaxInt/rowCount {
		return Annotation{}, fmt.Errorf("invalid watermark tile count")
	}
	total := colCount * rowCount
	annotation := Annotation{Type: "Watermark", Creator: options.Creator, Appearance: &Appearance{Boundary: editorBoxString(area)}}
	annotation.Appearance.Objects = make([]GraphicObject, 0, min(total, 1024))
	for row := 0; row < rowCount; row++ {
		if err := ctx.Err(); err != nil {
			return Annotation{}, err
		}
		for column := 0; column < colCount; column++ {
			if column&1023 == 0 {
				if err := ctx.Err(); err != nil {
					return Annotation{}, err
				}
			}
			x := (float64(column)+0.5)*area.W/columns - bounds.X - bounds.W/2
			y := (float64(row)+0.5)*area.H/rows - bounds.Y - bounds.H/2
			object := base
			boundary := editorBoxString(Box{X: x, Y: y, W: extent.W, H: extent.H})
			if object.Type == "TextObject" {
				copied := *object.TextObject
				copied.Boundary = boundary
				object.TextObject = &copied
			} else {
				copied := *object.ImageObject
				copied.Boundary = boundary
				object.ImageObject = &copied
			}
			annotation.Appearance.Objects = append(annotation.Appearance.Objects, object)
		}
	}
	return annotation, nil
}

// AddWatermarks 向指定页面添加文字或图片水印，复用编辑器字体来源及后端，一次操作计入一条撤销记录
// 图元Boundary提供原始尺寸，忽略其位置；按实际绘制范围居中，超出区域时等比缩小
// 失败或取消时保留原文档，输入图元不被修改
// 入参: ctx 取消上下文, indexes 不重复的页面索引, object 水印图元, options 布局选项
// 返回: []string 按页面顺序排列的注解标识, error 错误信息
func (e *Editor) AddWatermarks(ctx context.Context, indexes []int, object GraphicObject, options WatermarkOptions) ([]string, error) {
	if e == nil {
		return nil, fmt.Errorf("editor is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := e.validatePageIndexes(indexes); err != nil {
		return nil, err
	}
	if !finite(options.Angle) || !finite(options.Gap) || options.Gap < 0 {
		return nil, fmt.Errorf("invalid watermark angle or gap")
	}
	if area := options.RelativeArea; area != nil {
		point := !options.Tile && area.W == 0 && area.H == 0
		if !finite(area.X) || !finite(area.Y) || !finite(area.W) || !finite(area.H) || area.X < 0 || area.Y < 0 || (!point && (area.W <= 0 || area.H <= 0)) || area.X+area.W > 1 || area.Y+area.H > 1 {
			return nil, fmt.Errorf("invalid watermark relative area")
		}
	}
	if options.Gap == 0 {
		options.Gap = 10
	}
	object = cloneEditorData(object)
	var boundary, ctm *string
	switch object.Type {
	case "TextObject":
		if object.TextObject == nil {
			return nil, fmt.Errorf("watermark requires text or image")
		}
		boundary, ctm = &object.TextObject.Boundary, &object.TextObject.CTM
	case "ImageObject":
		if object.ImageObject == nil {
			return nil, fmt.Errorf("watermark requires text or image")
		}
		boundary, ctm = &object.ImageObject.Boundary, &object.ImageObject.CTM
	default:
		return nil, fmt.Errorf("watermark requires text or image")
	}
	box, err := creationBox(*boundary)
	if err != nil || box.W <= 0 || box.H <= 0 {
		return nil, fmt.Errorf("invalid watermark dimensions")
	}
	if len(indexes) == 0 {
		return nil, nil
	}
	box.X, box.Y = 0, 0
	*boundary = editorBoxString(box)
	angle := math.Mod(options.Angle, 360) * math.Pi / 180
	rotation := Matrix{a: math.Cos(angle), b: math.Sin(angle), c: -math.Sin(angle), d: math.Cos(angle)}
	rotation = TranslationMatrix(box.W/2, box.H/2).Multiply(rotation).Multiply(TranslationMatrix(-box.W/2, -box.H/2))
	if *ctm != "" {
		if _, err := creationNumbers(*ctm, 6); err != nil {
			return nil, err
		}
	}
	object = transformEditorMatrix(object, rotation)
	if object.Type == "TextObject" {
		boundary = &object.TextObject.Boundary
	} else {
		boundary = &object.ImageObject.Boundary
	}
	extent, _ := ParseBox(*boundary)
	extent.X, extent.Y = 0, 0
	*boundary = editorBoxString(extent)
	var srcScope []*parsedRes
	srcOrigin := e.snapshotOrigin(object)
	if e.source != nil {
		if srcOrigin != nil && srcOrigin.page != nil {
			for pageIdx := range e.pages {
				if e.pages[pageIdx].ID == srcOrigin.page.ref.ID {
					if _, err := e.pageContext(ctx, pageIdx); err != nil {
						return nil, err
					}
					break
				}
			}
			if srcOrigin.page.original != nil {
				srcScope = srcOrigin.page.original.pageResources
			}
		} else {
			srcScope, err = e.watermarkPageScope(ctx, indexes[0])
			if err != nil {
				return nil, err
			}
		}
	}
	rawObject := cloneEditorData(object)
	var ids []string
	err = e.Transaction(func(edit *Editor) error {
		restoreSrc := edit.bindParsedScope(srcScope)
		validation := &editorValidation{Editor: edit}
		baseObject, prepErr := validation.prepareCopiedObject("", rawObject)
		restoreSrc()
		if prepErr != nil {
			return prepErr
		}
		measureReader, closeMeasure, readerErr := edit.watermarkMeasureReader(ctx, baseObject)
		if readerErr != nil {
			return readerErr
		}
		if closeMeasure {
			defer measureReader.Close()
		}
		renderer := edit.newRenderer(measureReader)
		unbindRenderer := renderer.bindParsedResources(srcScope)
		measured := cloneEditorData(baseObject)
		if measured.Type == "TextObject" {
			measured.TextObject.Alpha = nil
		} else {
			measured.ImageObject.Alpha = nil
		}
		bounds, boundsErr := renderer.ObjectBoundsContext(ctx, measured, "")
		unbindRenderer()
		if boundsErr != nil {
			return boundsErr
		}
		if !finite(bounds.X) || !finite(bounds.Y) || !finite(bounds.W) || !finite(bounds.H) || bounds.W <= 0 || bounds.H <= 0 {
			return fmt.Errorf("watermark has no visible content")
		}
		items := make([][]byte, 0, len(indexes))
		ids = make([]string, 0, len(indexes))
		if edit.source != nil && len(indexes) >= 32 {
			selected := make([]Page, 0, len(indexes))
			for _, index := range indexes {
				if isUnloadedSourcePage(edit.pages[index]) {
					if src := edit.source.page(edit.pages[index].ID); src != nil {
						selected = append(selected, src.ref)
					}
				}
			}
			if len(selected) > 0 {
				if err := edit.source.reader.preloadPageHeadersContext(ctx, selected); err != nil {
					return err
				}
			}
		}
		for _, index := range indexes {
			if err := ctx.Err(); err != nil {
				return err
			}
			dstScope, area, err := edit.watermarkPageMeta(ctx, index)
			if err != nil {
				return err
			}
			pageObject, _, err := edit.remapCopiedObject(cloneEditorData(baseObject), srcOrigin, srcScope, dstScope, index)
			if err != nil {
				return err
			}
			boxStr := area.PhysicalBox
			if boxStr == "" {
				boxStr = area.ApplicationBox
			}
			if boxStr == "" {
				boxStr = area.ContentBox
			}
			if boxStr == "" {
				boxStr = "0 0 210 297"
			}
			pageBox, err := ParseBox(boxStr)
			if err != nil {
				return err
			}
			annotation, err := layoutWatermark(ctx, pageObject, bounds, box, options, pageBox)
			if err != nil {
				return err
			}
			id, data, err := edit.prepareAnnotation(index, annotation)
			if err != nil {
				return err
			}
			ids = append(ids, id)
			items = append(items, data)
		}
		return edit.appendPageAnnotations(ctx, indexes, items, true)
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// watermarkMeasureReader 构造用于测量单个水印尺寸的最小资源阅读器，避免整文档快照与全页序列化
// 入参: ctx 取消Context, baseObject 待测量的水印基准对象
// 返回: *Reader 最小资源阅读器, bool 调用方是否需关闭, error 读取错误
func (e *Editor) watermarkMeasureReader(ctx context.Context, baseObject GraphicObject) (*Reader, bool, error) {
	if e.source != nil && e.source.reader != nil {
		if _, err := e.source.reader.docStructureContext(ctx); err != nil {
			return nil, false, err
		}
		if len(e.resources) == 0 {
			return e.source.reader, false, nil
		}
		r := cloneEditorReader(e.source.reader)
		if r.files == nil {
			r.files = make(map[string][]byte, len(e.resources))
		}
		for _, res := range e.resources {
			name := cleanPackagePath(res.name)
			if name == "." {
				name = ""
			}
			if name != "" && len(res.data) != 0 {
				r.files[name] = res.data
				r.clearPackageFileDeleted(name)
			}
			if res.font != nil {
				f := *res.font
				if r.fontCache == nil {
					r.fontCache = make(map[string]*Font)
				}
				r.fontCache[f.ID] = &f
				if r.docFonts != nil {
					r.docFonts.put(f.ID, &f)
				}
				r.deleteCachedFontFaces(f.ID)
				if f.FontFile != "" {
					if fontPath := cleanPackagePath(r.ResPath(f.FontFile)); fontPath != "" && fontPath != "." {
						r.deleteCachedFontFaces(fontPath)
					}
				}
				if name != "" {
					r.deleteCachedFontFaces(name)
					if r.resMap == nil {
						r.resMap = make(map[string]string)
					}
					r.resMap[f.ID] = name
					if r.docResPaths != nil {
						r.docResPaths.put(f.ID, name)
					}
				}
			}
			if res.image != nil {
				m := *res.image
				if r.mediaCache == nil {
					r.mediaCache = make(map[string]MultiMedia)
				}
				r.mediaCache[m.ID] = m
				if r.docMedias != nil {
					r.docMedias.put(m.ID, m)
				}
				if name != "" {
					if r.resMap == nil {
						r.resMap = make(map[string]string)
					}
					r.resMap[m.ID] = name
					if r.docResPaths != nil {
						r.docResPaths.put(m.ID, name)
					}
				}
			}
			if res.space != nil {
				cs := *res.space
				if r.colorSpaceCache == nil {
					r.colorSpaceCache = make(map[string]*ColorSpace)
				}
				r.colorSpaceCache[cs.ID] = &cs
				if r.docColorSpaces != nil {
					r.docColorSpaces.put(cs.ID, &cs)
				}
			}
			if res.draw != nil {
				dp := *res.draw
				if r.drawParamCache == nil {
					r.drawParamCache = make(map[string]*DrawParam)
				}
				r.drawParamCache[dp.ID] = &dp
				if r.docDrawParams != nil {
					r.docDrawParams.put(dp.ID, &dp)
				}
			}
			if res.composite != "" && len(res.data) != 0 {
				var parsed Res
				if xml.Unmarshal(res.data, &parsed) == nil {
					for i := range parsed.CompositeGraphicUnits.CompositeGraphicUnit {
						unit := parsed.CompositeGraphicUnits.CompositeGraphicUnit[i]
						if r.compositeGraphicUnitCache == nil {
							r.compositeGraphicUnitCache = make(map[string]*CompositeGraphicUnit)
						}
						r.compositeGraphicUnitCache[unit.ID] = &unit
						if r.docComposites != nil {
							r.docComposites.put(unit.ID, &unit)
						}
					}
				}
			}
		}
		return r, true, nil
	}
	mini := Editor{
		Info:          e.Info,
		resources:     e.resources,
		fonts:         e.fonts,
		images:        e.images,
		maxID:         e.maxID,
		runtime:       e.runtime,
		compatibility: e.compatibility,
	}
	sample := cloneEditorData(baseObject)
	sampleID, err := mini.nextID()
	if err != nil {
		return nil, false, err
	}
	layerID, err := mini.nextID()
	if err != nil {
		return nil, false, err
	}
	pageID, err := mini.nextID()
	if err != nil {
		return nil, false, err
	}
	switch sample.Type {
	case "TextObject":
		sample.TextObject.ID = sampleID
	case "ImageObject":
		sample.ImageObject.ID = sampleID
	case "PathObject":
		sample.PathObject.ID = sampleID
	case "CompositeObject":
		sample.CompositeObject.ID = sampleID
	}
	mini.pages = []PageContent{{
		ID:      pageID,
		Area:    PageArea{PhysicalBox: "0 0 210 297"},
		Content: Content{Layer: []Layer{{ID: layerID, Type: "Body", Objects: []GraphicObject{sample}}}},
	}}
	r, err := mini.readerContext(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	return r, true, nil
}

// watermarkPageScope 仅读取单页页头资源作用域，避免全量解析页面正文图元
// 入参: ctx 取消Context, index 页面索引
// 返回: []*parsedRes 页面局部资源作用域, error 读取或取消错误
func (e *Editor) watermarkPageScope(ctx context.Context, index int) ([]*parsedRes, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if scope := e.pageLocalScope(index); len(scope) > 0 {
		return scope, nil
	}
	if e.originalPage(index) {
		if source := e.source.page(e.pages[index].ID); source != nil {
			header, err := e.source.reader.readPageHeaderContext(ctx, source.ref)
			if err != nil {
				return nil, err
			}
			if len(header.PageRes) == 0 {
				return nil, nil
			}
			return e.source.reader.collectPageResourcesContext(ctx, e.source.reader.ResPath(source.ref.BaseLoc), &header)
		}
	}
	return nil, nil
}

// watermarkPageMeta 按内存页面或轻量页头获取水印目标页的资源作用域与页面尺寸，不解析未加载正文图元
// 入参: ctx 取消Context, index 页面索引
// 返回: []*parsedRes 页面局部资源作用域, PageArea 页面尺寸, error 读取或取消错误
func (e *Editor) watermarkPageMeta(ctx context.Context, index int) ([]*parsedRes, PageArea, error) {
	if err := ctx.Err(); err != nil {
		return nil, PageArea{}, err
	}
	if e.source == nil || e.source.fromNew && e.source.page(e.pages[index].ID) == nil {
		area := e.pages[index].Area
		if area == (PageArea{}) && len(e.pages) > 0 {
			area = e.pages[0].Area
		}
		return e.pageLocalScope(index), area, nil
	}
	reader := e.source.reader
	if !isUnloadedSourcePage(e.pages[index]) {
		scope := e.pageLocalScope(index)
		area, err := reader.resolvePageAreaContext(ctx, e.pages[index].Area, e.pages[index].Template)
		if err != nil {
			return nil, PageArea{}, err
		}
		return scope, area, nil
	}
	source := e.source.page(e.pages[index].ID)
	if source == nil {
		area, err := reader.resolvePageAreaContext(ctx, e.pages[index].Area, e.pages[index].Template)
		if err != nil {
			return nil, PageArea{}, err
		}
		if area == (PageArea{}) && len(e.pages) > 0 {
			area = e.pages[0].Area
		}
		return nil, area, nil
	}
	header, err := reader.readPageHeaderContext(ctx, source.ref)
	if err != nil {
		return nil, PageArea{}, err
	}
	var scope []*parsedRes
	if len(header.PageRes) != 0 {
		scope, err = reader.collectPageResourcesContext(ctx, reader.ResPath(source.ref.BaseLoc), &header)
		if err != nil {
			return nil, PageArea{}, err
		}
	}
	area, err := reader.resolvePageAreaContext(ctx, header.Area, header.Template)
	if err != nil {
		return nil, PageArea{}, err
	}
	return scope, area, nil
}
