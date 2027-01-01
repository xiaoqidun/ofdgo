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
	"fmt"
	"math"
	"strconv"
	"time"
)

// watermarkSkeletonCacheLimit 限制单次批量水印调用内按页框缓存的预编码骨架上限
const watermarkSkeletonCacheLimit = 64

// watermarkArenaChunk 限制单块连续图元切片的分配规模，兼顾局部性与大网格内存安全
const watermarkArenaChunk = 1024

// watermarkXMLSkeleton 缓存同尺寸无局部作用域页面的预编码水印注解固定片段
type watermarkXMLSkeleton struct {
	parts    [][]byte
	objCount int
	fixedLen int
}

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
	annotation.Appearance.Objects = make([]GraphicObject, 0, min(total, watermarkArenaChunk))
	isText := base.Type == "TextObject"
	var textArena []TextObject
	var imageArena []ImageObject
	arenaPos := 0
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
			if isText {
				if arenaPos == len(textArena) {
					rem := total - len(annotation.Appearance.Objects)
					textArena = make([]TextObject, min(rem, watermarkArenaChunk))
					arenaPos = 0
				}
				textArena[arenaPos] = *object.TextObject
				textArena[arenaPos].Boundary = boundary
				object.TextObject = &textArena[arenaPos]
				arenaPos++
			} else {
				if arenaPos == len(imageArena) {
					rem := total - len(annotation.Appearance.Objects)
					imageArena = make([]ImageObject, min(rem, watermarkArenaChunk))
					arenaPos = 0
				}
				imageArena[arenaPos] = *object.ImageObject
				imageArena[arenaPos].Boundary = boundary
				object.ImageObject = &imageArena[arenaPos]
				arenaPos++
			}
			annotation.Appearance.Objects = append(annotation.Appearance.Objects, object)
		}
	}
	return annotation, nil
}

// prepareWatermarkAnnotationWithSkeleton 仅校验一次基准平铺图元并构建可复用的水印注解XML骨架
// 入参: index 页面索引, annotation 水印注解, validation 复用的校验上下文, date 统一修改日期
// 返回: string 注解标识, []byte 注解XML, *watermarkXMLSkeleton 可复用骨架, error 校验或编码错误
func (e *Editor) prepareWatermarkAnnotationWithSkeleton(index int, annotation Annotation, validation *editorValidation, date string) (string, []byte, *watermarkXMLSkeleton, error) {
	if index < 0 || index >= len(e.pages) {
		return "", nil, nil, fmt.Errorf("page index %d out of range", index)
	}
	if annotation.Appearance == nil {
		return "", nil, nil, fmt.Errorf("annotation has no appearance")
	}
	if _, err := creationBox(annotation.Appearance.Boundary); err != nil {
		return "", nil, nil, err
	}
	if err := e.prepareSourceIDs(); err != nil {
		return "", nil, nil, err
	}
	objects := annotation.Appearance.Objects
	if uint64(len(objects)+1) > maxUnitID-e.maxID {
		return "", nil, nil, fmt.Errorf("MaxUnitID exceeds uint32 range")
	}
	id, err := e.nextID()
	if err != nil {
		return "", nil, nil, err
	}
	var out bytes.Buffer
	out.Grow(256 + len(objects)*192)
	idSpans := make([][2]int, 0, len(objects)+1)
	out.WriteString(`<ofd:Annot ID="`)
	idStart := out.Len()
	_ = xml.EscapeText(&out, []byte(id))
	idSpans = append(idSpans, [2]int{idStart, out.Len()})
	out.WriteString(`" Type="`)
	_ = xml.EscapeText(&out, []byte(annotation.Type))
	out.WriteString(`" Creator="`)
	_ = xml.EscapeText(&out, []byte(annotation.Creator))
	out.WriteString(`" LastModDate="`)
	_ = xml.EscapeText(&out, []byte(date))
	out.WriteString(`" xmlns:ofd="`)
	out.WriteString(ofdNamespace2016)
	out.WriteString(`"><ofd:Appearance Boundary="`)
	_ = xml.EscapeText(&out, []byte(annotation.Appearance.Boundary))
	out.WriteString(`">`)
	var templatePrepared GraphicObject
	canReuseTemplate := false
	for i, object := range objects {
		objID, err := e.nextID()
		if err != nil {
			return "", nil, nil, err
		}
		var prepared GraphicObject
		if i == 0 {
			prepared, err = validation.prepareObject(objID, object)
			if err != nil {
				return "", nil, nil, err
			}
			templatePrepared = prepared
			canReuseTemplate = true
		} else if canReuseTemplate {
			prepared = templatePrepared
			if prepared.Type == "TextObject" && prepared.TextObject != nil && object.TextObject != nil {
				copied := *prepared.TextObject
				copied.ID = objID
				copied.Boundary = object.TextObject.Boundary
				prepared.TextObject = &copied
			} else if prepared.Type == "ImageObject" && prepared.ImageObject != nil && object.ImageObject != nil {
				copied := *prepared.ImageObject
				copied.ID = objID
				copied.Boundary = object.ImageObject.Boundary
				prepared.ImageObject = &copied
			} else {
				prepared, err = validation.prepareObject(objID, object)
				if err != nil {
					return "", nil, nil, err
				}
			}
		}
		encoded, err := editorObjectXML(prepared)
		if err != nil {
			return "", nil, nil, err
		}
		trimmed := bytes.TrimPrefix(encoded, []byte(xml.Header))
		prefixLen := len(`<ofd:`) + len(prepared.Type) + len(` ID="`)
		objBase := out.Len()
		out.Write(trimmed)
		idSpans = append(idSpans, [2]int{objBase + prefixLen, objBase + prefixLen + len(objID)})
	}
	out.WriteString(`</ofd:Appearance></ofd:Annot>`)
	raw := out.Bytes()
	parts := make([][]byte, len(idSpans)+1)
	cursor := 0
	fixedLen := 0
	for i, span := range idSpans {
		parts[i] = raw[cursor:span[0]]
		fixedLen += len(parts[i])
		cursor = span[1]
	}
	parts[len(idSpans)] = raw[cursor:]
	fixedLen += len(parts[len(idSpans)])
	skel := &watermarkXMLSkeleton{
		parts:    parts,
		objCount: len(objects),
		fixedLen: fixedLen,
	}
	return id, raw, skel, nil
}

// instantiateWatermarkSkeleton 通过替换递增对象标识零解析实例化缓存的水印注解XML骨架
// 入参: skel 预编码水印XML骨架
// 返回: string 注解标识, []byte 独立注解XML, error 标识溢出错误
func (e *Editor) instantiateWatermarkSkeleton(skel *watermarkXMLSkeleton) (string, []byte, error) {
	if uint64(skel.objCount+1) > maxUnitID-e.maxID {
		return "", nil, fmt.Errorf("MaxUnitID exceeds uint32 range")
	}
	buf := make([]byte, 0, skel.fixedLen+(skel.objCount+1)*10)
	e.maxID++
	annotNum := e.maxID
	buf = append(buf, skel.parts[0]...)
	buf = strconv.AppendUint(buf, annotNum, 10)
	for i := range skel.objCount {
		e.maxID++
		buf = append(buf, skel.parts[i+1]...)
		buf = strconv.AppendUint(buf, e.maxID, 10)
	}
	buf = append(buf, skel.parts[skel.objCount+1]...)
	return formatUnitID(annotNum), buf, nil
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
				if isUnloadedSourcePagePtr(&edit.pages[index]) {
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
		dateStr := time.Now().Format("2006-01-02")
		skeletons := make(map[Box]*watermarkXMLSkeleton, 4)
		var sharedPageObject GraphicObject
		hasSharedPageObject := false
		sharedValidation := &editorValidation{Editor: edit}
		for _, index := range indexes {
			if err := ctx.Err(); err != nil {
				return err
			}
			dstScope, area, err := edit.watermarkPageMeta(ctx, index)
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
			if len(dstScope) == 0 {
				if skel := skeletons[pageBox]; skel != nil {
					id, data, err := edit.instantiateWatermarkSkeleton(skel)
					if err != nil {
						return err
					}
					ids = append(ids, id)
					items = append(items, data)
					continue
				}
				if !hasSharedPageObject {
					sharedPageObject, _, err = edit.remapCopiedObject(cloneEditorData(baseObject), srcOrigin, srcScope, nil, index)
					if err != nil {
						return err
					}
					hasSharedPageObject = true
				}
				annotation, err := layoutWatermark(ctx, sharedPageObject, bounds, box, options, pageBox)
				if err != nil {
					return err
				}
				id, data, skel, err := edit.prepareWatermarkAnnotationWithSkeleton(index, annotation, sharedValidation, dateStr)
				if err != nil {
					return err
				}
				if len(skeletons) < watermarkSkeletonCacheLimit {
					skeletons[pageBox] = skel
				}
				ids = append(ids, id)
				items = append(items, data)
				continue
			}
			pageObject, _, err := edit.remapCopiedObject(cloneEditorData(baseObject), srcOrigin, srcScope, dstScope, index)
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
		needComposites := false
		if baseObject.Type == "TextObject" && baseObject.TextObject != nil {
			t := baseObject.TextObject
			needComposites = t.DrawParam != "" || (t.FillColor != nil && t.FillColor.Pattern != nil) || (t.StrokeColor != nil && t.StrokeColor.Pattern != nil)
		} else if baseObject.Type == "ImageObject" && baseObject.ImageObject != nil {
			im := baseObject.ImageObject
			needComposites = im.DrawParam != "" || (im.Border != nil && im.Border.BorderColor != nil && im.Border.BorderColor.Pattern != nil)
		}
		for _, res := range e.resources {
			if res.composite != "" && !needComposites {
				continue
			}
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
	if !isUnloadedSourcePagePtr(&e.pages[index]) {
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
