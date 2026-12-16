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
	"math"
	"slices"
	"strings"
	"time"
)

// loadHeaderFooterEntries 读取当前文档全部页眉页脚托管规则及受管图元映射，不创建页面快照
// 入参: ctx 取消Context
// 返回: []headerFooterStoredEntry 规则列表, []int 涉及的标引入口序号, error 读取或解析错误
func (e *Editor) loadHeaderFooterEntries(ctx context.Context) ([]headerFooterStoredEntry, []int, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if e.source == nil {
		return nil, nil, nil
	}
	tags, err := e.source.reader.CustomTagsContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	var entries []headerFooterStoredEntry
	var tagIndices []int
	for i, tag := range tags {
		if tag.TypeID != headerFooterTagType || tag.NameSpace != headerFooterNamespace || tag.SchemaLoc != "" {
			continue
		}
		tagIndices = append(tagIndices, i)
		tagPath := e.source.reader.ResPath(tag.FileLoc)
		data, err := e.readStructureTagMaterialized(ctx, e.source, i, tagPath)
		if err != nil {
			return nil, nil, fmt.Errorf("header/footer metadata: %w", err)
		}
		root, err := parseStructure(ctx, data, tag)
		if err != nil {
			return nil, nil, fmt.Errorf("header/footer metadata: %w", err)
		}
		if root == nil || root.Name != "HeaderFooter" || root.Namespace != headerFooterNamespace {
			continue
		}
		for _, item := range root.Children {
			if item.Name != "Entry" || item.Namespace != headerFooterNamespace {
				continue
			}
			var meta headerFooterMetadata
			if err := parseHeaderFooterMetadata(item.Text, &meta); err != nil {
				return nil, nil, fmt.Errorf("header/footer metadata: %w", err)
			}
			refs := make(map[string][]string)
			for _, child := range item.Children {
				for _, ref := range child.References {
					pid := editorResourceID(ref.PageID)
					if pid == "" {
						continue
					}
					for _, oid := range ref.ObjectIDs {
						if key := editorResourceID(oid); key != "" && !slices.Contains(refs[pid], key) {
							refs[pid] = append(refs[pid], key)
						}
					}
				}
			}
			entries = append(entries, headerFooterStoredEntry{meta: meta, refs: refs})
		}
	}
	return entries, tagIndices, nil
}

// headerFooterPageIndexMap 构建当前文档页标识到零基页码的索引映射
// 返回: map[string]int 页标识到零基页码映射
func (e *Editor) headerFooterPageIndexMap() map[string]int {
	pageIndexByID := make(map[string]int, len(e.pages))
	for i := range e.pages {
		if pid := editorResourceID(e.pages[i].ID); pid != "" {
			pageIndexByID[pid] = i
		}
	}
	return pageIndexByID
}

// hydrateHeaderFooterFonts 从受管标准文字对象中恢复规则的页眉与页脚字体资源编号
// 入参: entry 托管规则条目, pageIndexByID 页标识到零基页码映射
// 返回: HeaderFooterRule 已恢复字体的规则副本
func (e *Editor) hydrateHeaderFooterFonts(entry headerFooterStoredEntry, pageIndexByID map[string]int) HeaderFooterRule {
	rule := entry.meta.Rule
	needHeader := rule.Header.hasText(rule.DifferentFirst, rule.DifferentOddEven)
	needFooter := rule.Footer.hasText(rule.DifferentFirst, rule.DifferentOddEven)
	if len(entry.refs) == 0 || (!needHeader && !needFooter) {
		return rule
	}
	type pageRef struct {
		pageIdx int
		pid     string
		objIDs  []string
	}
	ordered := make([]pageRef, 0, len(entry.refs))
	for pid, objIDs := range entry.refs {
		pageIdx, ok := pageIndexByID[pid]
		if !ok || len(objIDs) == 0 {
			continue
		}
		ordered = append(ordered, pageRef{pageIdx: pageIdx, pid: pid, objIDs: objIDs})
	}
	slices.SortFunc(ordered, func(a, b pageRef) int {
		return a.pageIdx - b.pageIdx
	})
	var sampled [3]bool
	for i, item := range ordered {
		slot := 1
		if i == 0 {
			slot = 0
		} else if (item.pageIdx+1)%2 == 0 {
			slot = 2
		}
		if sampled[slot] {
			continue
		}
		sampled[slot] = true
		content, err := e.page(item.pageIdx)
		if err != nil {
			continue
		}
		headerCount, hasCounts := entry.meta.HeaderCounts[item.pid]
		refPos := make(map[string]int, len(item.objIDs))
		for idx, oid := range item.objIDs {
			refPos[editorResourceID(oid)] = idx
		}
		var midY float64
		if !hasCounts {
			area, aErr := e.resolvedPageArea(item.pageIdx)
			if aErr != nil {
				continue
			}
			phys, pErr := parsePageAreaBox(area)
			if pErr != nil {
				continue
			}
			midY = phys.Y + phys.H/2
		}
		for _, layer := range content.Content.Layer {
			for _, obj := range layer.Objects {
				if obj.Type != "TextObject" || obj.TextObject == nil || obj.TextObject.Font == "" {
					continue
				}
				pos, ok := refPos[editorResourceID(obj.TextObject.ID)]
				if !ok {
					continue
				}
				isHeader := false
				if hasCounts {
					isHeader = pos < headerCount
				} else {
					box, bErr := ParseBox(obj.TextObject.Boundary)
					if bErr != nil {
						continue
					}
					isHeader = box.Y+box.H/2 < midY
				}
				if isHeader {
					if needHeader && rule.Header.Font == "" {
						rule.Header.Font = obj.TextObject.Font
					}
				} else if needFooter && rule.Footer.Font == "" {
					rule.Footer.Font = obj.TextObject.Font
				}
				if (!needHeader || rule.Header.Font != "") && (!needFooter || rule.Footer.Font != "") {
					return rule
				}
			}
		}
		if sampled[0] && sampled[1] && sampled[2] {
			break
		}
	}
	return rule
}

// writeHeaderFooterEntries 将全部托管页眉页脚规则原子写入文档自定义标引文件
// 入参: ctx 取消Context, entries 托管规则列表, existingIndices 现有页眉页脚标引入口索引
// 返回: error 编码或提交错误
func (e *Editor) writeHeaderFooterEntries(ctx context.Context, entries []headerFooterStoredEntry, existingIndices []int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(entries) == 0 {
		for _, idx := range slices.Backward(existingIndices) {
			if err := e.DeleteStructure(idx); err != nil {
				return err
			}
		}
		if len(existingIndices) > 0 {
			e.invalidateCustomTagsCache()
		}
		return nil
	}
	if len(existingIndices) > 1 {
		for _, idx := range slices.Backward(existingIndices[1:]) {
			if err := e.DeleteStructure(idx); err != nil {
				return err
			}
		}
		e.invalidateCustomTagsCache()
		existingIndices = existingIndices[:1]
	}
	var fragBuf bytes.Buffer
	objects := make(map[string]map[string]bool)
	for _, entry := range entries {
		frag, err := encodeHeaderFooterEntryFragment(entry)
		if err != nil {
			return err
		}
		fragBuf.Write(frag)
		for pid, oids := range entry.refs {
			if len(oids) == 0 {
				continue
			}
			if objects[pid] == nil {
				objects[pid] = make(map[string]bool, len(oids))
			}
			for _, oid := range oids {
				objects[pid][oid] = true
			}
		}
	}
	var docBuf bytes.Buffer
	docBuf.Grow(len(xml.Header) + len(headerFooterNamespace) + fragBuf.Len() + 48)
	docBuf.WriteString(xml.Header)
	docBuf.WriteString(`<HeaderFooter xmlns="`)
	docBuf.WriteString(headerFooterNamespace)
	docBuf.WriteString(`">`)
	docBuf.Write(fragBuf.Bytes())
	docBuf.WriteString("</HeaderFooter>")
	tagData := docBuf.Bytes()
	base := e.source
	var err error
	if base == nil {
		base, err = e.importBaseContext(ctx)
		if err != nil {
			return err
		}
	}
	if len(existingIndices) == 1 {
		tags, err := base.reader.CustomTagsContext(ctx)
		if err != nil {
			return err
		}
		tagIdx := existingIndices[0]
		if tagIdx >= 0 && tagIdx < len(tags) {
			name := base.reader.ResPath(tags[tagIdx].FileLoc)
			parts := make(map[string][]byte)
			name, err = e.isolateSharedTagFile(ctx, tags, tagIdx, name, "Tags/HeaderFooter.xml", parts)
			if err != nil {
				return err
			}
			parts[name] = tagData
			if err := e.commitStructurePartsPageContext(ctx, base, parts, objects, tagIdx, -1, true); err != nil {
				return err
			}
			e.invalidateCustomTagsCache()
			return nil
		}
	}
	filePath := packageAvailableName(base.reader, nil, e.packageName("Tags/HeaderFooter.xml"))
	attrs := ofdAttrs{}
	attrs.add("TypeID", headerFooterTagType)
	attrs.add("NameSpace", headerFooterNamespace)
	name, indexData, container, existingEntries, err := editorStructureIndexContext(ctx, base, nil)
	if err != nil {
		return err
	}
	entryXML, err := container.containerXML("CustomTag", attrs, container.textXML("FileLoc", "/"+filePath))
	if err != nil {
		return err
	}
	parts := map[string][]byte{filePath: tagData}
	if container.open != container.end {
		entryXML = append(bytes.Clone(indexData[container.open:container.close]), entryXML...)
	}
	parts[name] = editorPatchXML(indexData, []editorXMLPatch{editorXMLContent(indexData, container, entryXML)})
	if base.document.CustomTags.Path == "" && name != base.reader.documentRoot {
		docName := base.reader.documentRoot
		docData, err := base.reader.readFileViewContext(ctx, docName)
		if err != nil {
			return err
		}
		docXML, err := parseEditorXMLContext(ctx, docData)
		if err != nil {
			return err
		}
		parts[docName], err = editorXMLSetText(docData, docXML, [][2]string{{"CustomTags", "/" + name}})
		if err != nil {
			return err
		}
	}
	if err := e.commitStructurePartsPageContext(ctx, base, parts, objects, len(existingEntries), -1, false); err != nil {
		return err
	}
	e.invalidateCustomTagsCache()
	return nil
}

// hasDocumentSharedFont 判断指定字体标识是否已存在于文档级共享字体资源中
// 入参: fontID 字体标识
// 返回: bool 是否为文档级共享字体
func (e *Editor) hasDocumentSharedFont(fontID string) bool {
	key := editorResourceID(fontID)
	if key == "" {
		return false
	}
	for _, res := range e.resources {
		if res.font != nil && editorResourceID(res.font.ID) == key {
			return true
		}
	}
	if e.source != nil && e.source.reader != nil {
		if fonts, err := e.source.reader.DocumentFonts(); err == nil {
			for _, f := range fonts {
				if editorResourceID(f.ID) == key {
					return true
				}
			}
		}
	}
	return false
}

// resolveHeaderFooterBandFont 解析并校验单侧页眉或页脚使用的文档共享字体标识，必要时将局部页级字体提升到文档级
// 入参: ctx 取消Context, bandFont 指定字体标识（为空时选取默认字体）, needFont 是否存在文本需要字体
// 返回: string 有效共享字体标识, FontMetrics 字体度量, error 字体不可用错误
func (e *Editor) resolveHeaderFooterBandFont(ctx context.Context, bandFont string, needFont bool) (string, FontMetrics, error) {
	if !needFont {
		return "", nil, nil
	}
	fontID := strings.TrimSpace(bandFont)
	var pageScopes []*parsedRes
	loadPageScopes := func() ([]*parsedRes, error) {
		if pageScopes != nil || e.source == nil {
			return pageScopes, nil
		}
		list, err := e.ensureSourcePageResourcesContext(ctx)
		if err != nil {
			return nil, err
		}
		pageScopes = list
		return pageScopes, nil
	}
	if fontID == "" {
		fontID = e.defaultHeaderFooterFont()
		if fontID == "" {
			scopes, err := loadPageScopes()
			if err != nil {
				return "", nil, err
			}
			for _, scope := range scopes {
				if scope == nil || len(scope.fonts.exact) == 0 {
					continue
				}
				var best string
				for _, f := range scope.fonts.exact {
					if f != nil && f.ID != "" && (best == "" || f.ID < best) {
						best = f.ID
					}
				}
				if best != "" {
					fontID = best
					break
				}
			}
		}
	}
	if fontID == "" {
		return "", nil, &EditError{Code: EditFontUnavailable, Err: fmt.Errorf("header/footer requires an available font")}
	}
	if e.source != nil && !e.hasDocumentSharedFont(fontID) {
		scopes, err := loadPageScopes()
		if err != nil {
			return "", nil, err
		}
		if len(scopes) > 0 {
			if err := e.prepareSourceIDs(); err != nil {
				return "", nil, err
			}
			mapped, _, err := e.promoteScopedResource(fontID, "Font", scopes, nil, true, make(map[string]bool))
			if err != nil {
				return "", nil, err
			}
			fontID = mapped
		}
	}
	metrics, err := e.editorFont(fontID)
	if err != nil {
		return "", nil, err
	}
	return fontID, metrics, nil
}

// defaultHeaderFooterFont 查找当前编辑器中首个可用的文档级字体标识
// 返回: string 字体标识，无可用字体时为空
func (e *Editor) defaultHeaderFooterFont() string {
	for _, res := range e.resources {
		if res.font != nil && res.font.ID != "" {
			return res.font.ID
		}
	}
	if e.source != nil && e.source.reader != nil {
		if fonts, err := e.source.reader.DocumentFonts(); err == nil {
			for _, f := range fonts {
				if f.ID != "" {
					return f.ID
				}
			}
		}
	}
	return ""
}

// buildHeaderFooterBandObjects 构建单页一侧（页眉或页脚）的全部标准OFD图元并计算垂直安全带范围
// 入参: isFooter 是否页脚, band 带配置, slots 当前页生效模板, phys 页面物理边界, fontID 共享字体标识, metrics 字体度量, pageStr/totalStr/docTotalStr/dateStr/batesStr/title/filename 变量值
// 返回: headerFooterBandRender 构建结果, error 排版或字形错误
func (e *Editor) buildHeaderFooterBandObjects(isFooter bool, band HeaderFooterBand, slots HeaderFooterSlots, phys Box, fontID string, metrics FontMetrics, pageStr, totalStr, docTotalStr, dateStr, batesStr, title, filename string) (headerFooterBandRender, error) {
	leftText := expandHeaderFooterTemplate(slots.Left, pageStr, totalStr, docTotalStr, dateStr, batesStr, title, filename)
	centerText := expandHeaderFooterTemplate(slots.Center, pageStr, totalStr, docTotalStr, dateStr, batesStr, title, filename)
	rightText := expandHeaderFooterTemplate(slots.Right, pageStr, totalStr, docTotalStr, dateStr, batesStr, title, filename)
	hasText := leftText != "" || centerText != "" || rightText != ""
	hasLine := band.Line.Style != "" && band.Line.Style != HeaderFooterLineNone
	if !hasText && !hasLine {
		return headerFooterBandRender{}, nil
	}
	size := band.Size
	if size <= 0 {
		size = defaultHeaderFooterSize
	}
	textColor := band.Color
	if textColor == "" {
		textColor = defaultHeaderFooterColor
	}
	edge, ml, mr := resolveHeaderFooterBandMetrics(band, phys)
	availW := max(4.0, phys.W-ml-mr)
	contentLeft := phys.X + ml
	contentRight := contentLeft + availW
	var alpha *int
	if band.Opacity > 0 && band.Opacity < 1 {
		v := int(math.Round(band.Opacity * 255))
		alpha = &v
	}
	var lineH float64
	if hasText {
		if metrics == nil || metrics.UnitsPerEm() == 0 {
			return headerFooterBandRender{}, &EditError{Code: EditFontUnavailable, Err: fmt.Errorf("header/footer requires an available font")}
		}
		asc, desc, gap := metrics.VerticalMetrics()
		unit := size / float64(metrics.UnitsPerEm())
		lineH = band.LineHeight
		if lineH <= 0 {
			lineH = math.Max(size, float64(int(asc)+int(desc)+int(gap))*unit)
		}
	}
	type builtSlot struct {
		obj   *TextObject
		slot  headerFooterSlotBox
		slotH float64
	}
	var built []builtSlot
	maxTextH := 0.0
	if hasText {
		allocated := allocateHeaderFooterSlots(leftText, centerText, rightText, contentLeft, availW, size, metrics)
		fill, stroke := true, false
		weight := 400
		if band.Bold {
			weight = 700
		}
		for _, sb := range allocated {
			obj := &TextObject{
				Font:      fontID,
				Size:      size,
				Weight:    weight,
				WeightSet: band.Bold,
				Italic:    band.Italic,
				ItalicSet: band.Italic,
				Fill:      &fill,
				Stroke:    &stroke,
				Alpha:     alpha,
				FillColor: &FillColor{Value: textColor},
				Boundary:  editorBoxString(Box{X: sb.x, Y: phys.Y, W: sb.w, H: max(lineH*2, size*2)}),
			}
			opts := TextLayout{AutoBidi: true, Wrap: sb.wrap, Align: sb.align, LineHeight: band.LineHeight}
			if err := LayoutText(obj, sb.text, opts, metrics); err != nil {
				return headerFooterBandRender{}, err
			}
			slotH := float64(max(1, len(obj.TextCode))) * lineH
			if slotH > maxTextH {
				maxTextH = slotH
			}
			built = append(built, builtSlot{obj: obj, slot: sb, slotH: slotH})
		}
	}
	var objects []GraphicObject
	var top, bottom float64
	if !isFooter {
		textTop := phys.Y + edge
		top = textTop
		bottom = textTop + maxTextH
		for _, b := range built {
			box := Box{X: b.slot.x, Y: textTop, W: b.slot.w, H: max(b.slotH, size*1.2)}
			b.obj.Boundary = editorBoxString(box)
			objects = append(objects, GraphicObject{Type: "TextObject", TextObject: b.obj})
			if band.Underline {
				objects = append(objects, buildHeaderFooterUnderlinePaths(b.obj, box, textColor, alpha, metrics)...)
			}
		}
		if hasLine {
			lineY := textTop
			if hasText {
				lineY = textTop + maxTextH + defaultHeaderFooterLineGap
			}
			lines, lineTotalH := buildHeaderFooterRuleLine(contentLeft, contentRight, lineY, band.Line, alpha)
			objects = append(objects, lines...)
			bottom = max(bottom, lineY+lineTotalH/2)
		}
	} else {
		textBottom := phys.Y + phys.H - edge
		top = textBottom - maxTextH
		bottom = textBottom
		for _, b := range built {
			slotTop := textBottom - b.slotH
			box := Box{X: b.slot.x, Y: slotTop, W: b.slot.w, H: max(b.slotH, size*1.2)}
			b.obj.Boundary = editorBoxString(box)
			objects = append(objects, GraphicObject{Type: "TextObject", TextObject: b.obj})
			if band.Underline {
				objects = append(objects, buildHeaderFooterUnderlinePaths(b.obj, box, textColor, alpha, metrics)...)
			}
		}
		if hasLine {
			lineY := textBottom
			if hasText {
				lineY = textBottom - maxTextH - defaultHeaderFooterLineGap
			}
			lines, lineTotalH := buildHeaderFooterRuleLine(contentLeft, contentRight, lineY, band.Line, alpha)
			objects = append(objects, lines...)
			top = min(top, lineY-lineTotalH/2)
		}
	}
	return headerFooterBandRender{objects: objects, top: top, bottom: bottom, active: true}, nil
}

// shrinkPageContentExcluding 对指定页面非排除对象、模板与注解施加等比避让缩容变换
// 入参: page 零基页码, matrix 缩放平移矩阵, excludedIDs 不参与缩放的受管对象集合, cache 模板复用缓存, destTargets 跳转目标矩阵映射
// 返回: error 签章保护或变换错误
func (e *Editor) shrinkPageContentExcluding(page int, matrix Matrix, excludedIDs map[string]bool, cache map[pageTemplateTransformKey]string, destTargets map[string]Matrix) error {
	stamps, err := e.PageSignatureStampCapabilities(page)
	if err != nil {
		return err
	}
	if len(stamps) > 0 {
		return fmt.Errorf("cannot shrink page %d containing signature stamps", page+1)
	}
	content, err := e.page(page)
	if err != nil {
		return err
	}
	effectiveArea, err := e.resolvedPageArea(page)
	if err != nil {
		return err
	}
	phys, err := parsePageAreaBox(effectiveArea)
	if err != nil {
		return err
	}
	var objectIDs []string
	seenObjects := make(map[string]bool)
	for _, layer := range content.Content.Layer {
		for _, obj := range layer.Objects {
			id := editorObjectID(obj)
			key := editorResourceID(id)
			if id != "" && !seenObjects[key] && !excludedIDs[key] {
				seenObjects[key] = true
				objectIDs = append(objectIDs, id)
			}
		}
	}
	annots, err := e.Annotations(page)
	if err != nil {
		return err
	}
	var annotIDs []string
	for _, annot := range annots {
		if annot.ID != "" && (annot.Width > 0 || annot.Height > 0) {
			annotIDs = append(annotIDs, annot.ID)
		}
	}
	if err := e.transformPageTemplates(page, matrix, phys, false, cache); err != nil {
		return err
	}
	if len(objectIDs) > 0 {
		if err := e.TransformObjectsMatrix(page, objectIDs, matrix); err != nil {
			return err
		}
		if err := e.transformPageRelativePatterns(page, objectIDs, matrix); err != nil {
			return err
		}
	}
	if len(annotIDs) > 0 {
		if err := e.TransformAnnotations(page, annotIDs, matrix); err != nil {
			return err
		}
	}
	if targetID := editorResourceID(content.ID); targetID != "" && matrix != IdentityMatrix() {
		destTargets[targetID] = matrix
	}
	return nil
}

// overwriteHeaderFooterZones 清理完全落入目标页眉或页脚安全带内的原有外部可删文字与细分隔线，不误删签章页、不可删图元及其他托管规则
// 入参: page 零基页码, phys 页面物理边界, headerRender 页眉构建结果, footerRender 页脚构建结果, protectedIDs 受保护的其他规则对象集合, r 复用的只读快照Reader, renderer 复用的渲染器
// 返回: error 签章保护或删除错误
func (e *Editor) overwriteHeaderFooterZones(page int, phys Box, headerRender, footerRender headerFooterBandRender, protectedIDs map[string]bool, r *Reader, renderer *Renderer) error {
	if !headerRender.active && !footerRender.active {
		return nil
	}
	stamps, err := e.PageSignatureStampCapabilities(page)
	if err != nil {
		return err
	}
	if len(stamps) > 0 {
		return fmt.Errorf("cannot overwrite header/footer on page %d containing signature stamps", page+1)
	}
	content, err := e.page(page)
	if err != nil {
		return err
	}
	type candidate struct {
		obj       GraphicObject
		id        string
		drawParam string
	}
	var candidates []candidate
	seen := make(map[string]bool)
	for _, layer := range content.Content.Layer {
		for _, obj := range layer.Objects {
			if obj.Type != "TextObject" && obj.Type != "PathObject" {
				continue
			}
			id := editorObjectID(obj)
			key := editorResourceID(id)
			if id == "" || seen[key] || protectedIDs[key] || !e.objectCapabilities(obj, nil).Delete {
				continue
			}
			seen[key] = true
			candidates = append(candidates, candidate{obj: obj, id: id, drawParam: layer.DrawParam})
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	pageContent, err := r.PageContentByIndex(page)
	if err != nil {
		return err
	}
	defer renderer.bindPageResources(pageContent)()
	headerZoneBottom := headerRender.bottom + 2.0
	footerZoneTop := footerRender.top - 2.0
	var toDelete []string
	for _, cand := range candidates {
		box, bErr := renderer.ObjectBounds(cand.obj, cand.drawParam)
		if bErr != nil {
			continue
		}
		if cand.obj.Type == "PathObject" && box.H > 3.0 {
			continue
		}
		inHeader := headerRender.active && box.Y >= phys.Y-1.0 && box.Y+box.H <= headerZoneBottom
		inFooter := footerRender.active && box.Y >= footerZoneTop && box.Y+box.H <= phys.Y+phys.H+1.0
		if inHeader || inFooter {
			toDelete = append(toDelete, cand.id)
		}
	}
	if len(toDelete) == 0 {
		return nil
	}
	return e.DeleteObjects(page, toDelete)
}

// deleteRuleObjectsOnPages 按页清理指定规则已记录的全部现存受管对象
// 入参: ctx 取消Context, refs 规则的页标识到对象标识映射
// 返回: error 取消、读取或删除错误
func (e *Editor) deleteRuleObjectsOnPages(ctx context.Context, refs map[string][]string) error {
	if len(refs) == 0 {
		return nil
	}
	pageIndexByID := e.headerFooterPageIndexMap()
	for pid, oids := range refs {
		if err := ctx.Err(); err != nil {
			return err
		}
		pageIdx, ok := pageIndexByID[pid]
		if !ok || len(oids) == 0 {
			continue
		}
		content, err := e.pageContext(ctx, pageIdx)
		if err != nil {
			return err
		}
		present := make(map[string]string)
		for _, layer := range content.Content.Layer {
			for _, obj := range layer.Objects {
				if id := editorObjectID(obj); id != "" {
					present[editorResourceID(id)] = id
				}
			}
		}
		var toDelete []string
		for _, oid := range oids {
			if actual, exists := present[editorResourceID(oid)]; exists {
				toDelete = append(toDelete, actual)
			}
		}
		if len(toDelete) > 0 {
			if err := e.DeleteObjects(pageIdx, toDelete); err != nil {
				return err
			}
		}
	}
	return nil
}

// applySingleHeaderFooterRule 在现有事务内执行单条规则的清理、防重叠处理与标准图元生成
// 入参: ctx 取消Context, rule 规整并校验后的规则, prevRefs 原规则受管对象, prevShrunk 全局已缩容页集合, otherRefsByPage 其他规则受管对象集合, refresh 是否为刷新流程, now 当前时间
// 返回: headerFooterStoredEntry 更新后的规则条目, HeaderFooterResult 应用统计结果, error 排版或写入错误
func (e *Editor) applySingleHeaderFooterRule(ctx context.Context, rule HeaderFooterRule, prevRefs map[string][]string, prevShrunk map[string]bool, otherRefsByPage map[string]map[string]bool, refresh bool, now time.Time) (headerFooterStoredEntry, HeaderFooterResult, error) {
	if err := ctx.Err(); err != nil {
		return headerFooterStoredEntry{}, HeaderFooterResult{}, err
	}
	rangePages, err := resolveHeaderFooterTargetPages(rule.Pages, len(e.pages), refresh)
	if err != nil {
		return headerFooterStoredEntry{}, HeaderFooterResult{}, err
	}
	if err := e.deleteRuleObjectsOnPages(ctx, prevRefs); err != nil {
		return headerFooterStoredEntry{}, HeaderFooterResult{}, err
	}
	if len(rangePages) == 0 {
		return headerFooterStoredEntry{
			meta: headerFooterMetadata{Version: 1, Rule: rule},
			refs: map[string][]string{},
		}, HeaderFooterResult{RuleID: rule.ID}, nil
	}
	needHeaderFont := rule.Header.hasText(rule.DifferentFirst, rule.DifferentOddEven)
	needFooterFont := rule.Footer.hasText(rule.DifferentFirst, rule.DifferentOddEven)
	headerFontID, headerMetrics, err := e.resolveHeaderFooterBandFont(ctx, rule.Header.Font, needHeaderFont)
	if err != nil {
		return headerFooterStoredEntry{}, HeaderFooterResult{}, err
	}
	footerFontID, footerMetrics, err := e.resolveHeaderFooterBandFont(ctx, rule.Footer.Font, needFooterFont)
	if err != nil {
		return headerFooterStoredEntry{}, HeaderFooterResult{}, err
	}
	var overwriteReader *Reader
	var overwriteRenderer *Renderer
	if !refresh && rule.Overlap == HeaderFooterOverlapOverwrite {
		r, rErr := e.reader(nil)
		if rErr != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, rErr
		}
		defer r.Close()
		overwriteReader = r
		overwriteRenderer = e.newRenderer(r)
	}
	sectionTotal := len(rangePages)
	docTotal := len(e.pages)
	totalStr := FormatPageNumber(sectionTotal, rule.PageStyle, sectionTotal)
	docTotalStr := FormatPageNumber(docTotal, rule.PageStyle, docTotal)
	dateStr := strings.TrimSpace(rule.Date)
	if dateStr == "" {
		dateStr = formatHeaderFooterDate(rule.DateFormat, now)
	}
	title := strings.TrimSpace(e.Info.Title)
	filename := strings.TrimSpace(rule.Filename)
	if filename == "" {
		filename = title
	}
	usesBates := headerFooterRuleUsesBates(rule)
	batesStart := rule.Bates.Start
	if batesStart <= 0 {
		batesStart = 1
	}
	batesStep := rule.Bates.Step
	if batesStep <= 0 {
		batesStep = defaultBatesStep
	}
	nextRefs := make(map[string][]string, len(rangePages))
	headerCounts := make(map[string]int, len(rangePages))
	var shrunkList []string
	tplCache := make(map[pageTemplateTransformKey]string)
	destTargets := make(map[string]Matrix)
	applied := 0
	for i, pageIdx := range rangePages {
		if err := ctx.Err(); err != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, err
		}
		physPageNum := pageIdx + 1
		isEven := physPageNum%2 == 0
		if rule.Parity == HeaderFooterParityOdd && isEven {
			continue
		}
		if rule.Parity == HeaderFooterParityEven && !isEven {
			continue
		}
		logicalPage := rule.PageStart + i
		pageStr := FormatPageNumber(logicalPage, rule.PageStyle, max(rule.PageStart+sectionTotal-1, sectionTotal))
		batesSeq := batesStart + applied*batesStep
		batesStr := FormatBatesNumber(rule.Bates, batesSeq)
		isFirst := i == 0
		headerSlots := resolveBandSlots(rule.Header, rule.DifferentFirst, rule.DifferentOddEven, isFirst, isEven)
		footerSlots := resolveBandSlots(rule.Footer, rule.DifferentFirst, rule.DifferentOddEven, isFirst, isEven)
		area, err := e.resolvedPageArea(pageIdx)
		if err != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, err
		}
		phys, err := parsePageAreaBox(area)
		if err != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, err
		}
		headerRender, err := e.buildHeaderFooterBandObjects(false, rule.Header, headerSlots, phys, headerFontID, headerMetrics, pageStr, totalStr, docTotalStr, dateStr, batesStr, title, filename)
		if err != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, err
		}
		footerRender, err := e.buildHeaderFooterBandObjects(true, rule.Footer, footerSlots, phys, footerFontID, footerMetrics, pageStr, totalStr, docTotalStr, dateStr, batesStr, title, filename)
		if err != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, err
		}
		if !headerRender.active && !footerRender.active {
			continue
		}
		applied++
		pid := editorResourceID(e.pages[pageIdx].ID)
		protected := otherRefsByPage[pid]
		switch rule.Overlap {
		case HeaderFooterOverlapShrink:
			if !prevShrunk[pid] {
				padTop := 0.0
				if headerRender.active {
					padTop = max(0, headerRender.bottom-phys.Y+2.0)
				}
				padBottom := 0.0
				if footerRender.active {
					padBottom = max(0, phys.Y+phys.H-footerRender.top+2.0)
				}
				if (padTop > 0 || padBottom > 0) && padTop+padBottom < phys.H*0.6 {
					scale := (phys.H - padTop - padBottom) / phys.H
					tx := phys.X + (phys.W-phys.W*scale)/2 - phys.X*scale
					ty := phys.Y + padTop - phys.Y*scale
					matrix := Matrix{a: scale, d: scale, e: tx, f: ty}
					if err := e.shrinkPageContentExcluding(pageIdx, matrix, protected, tplCache, destTargets); err != nil {
						return headerFooterStoredEntry{}, HeaderFooterResult{}, err
					}
					prevShrunk[pid] = true
					shrunkList = append(shrunkList, pid)
				}
			}
		case HeaderFooterOverlapOverwrite:
			if !refresh {
				if err := e.overwriteHeaderFooterZones(pageIdx, phys, headerRender, footerRender, protected, overwriteReader, overwriteRenderer); err != nil {
					return headerFooterStoredEntry{}, HeaderFooterResult{}, err
				}
			}
		}
		pageObjects := make([]GraphicObject, 0, len(headerRender.objects)+len(footerRender.objects))
		pageObjects = append(pageObjects, headerRender.objects...)
		pageObjects = append(pageObjects, footerRender.objects...)
		addedIDs, err := e.CopyObjectsContext(ctx, pageIdx, pageObjects, 0, 0)
		if err != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, err
		}
		for _, id := range addedIDs {
			if key := editorResourceID(id); key != "" {
				nextRefs[pid] = append(nextRefs[pid], key)
			}
		}
		headerCounts[pid] = len(headerRender.objects)
	}
	if len(destTargets) > 0 {
		if err := e.transformPageDestinationsBatch(destTargets); err != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, err
		}
	}
	entry := headerFooterStoredEntry{
		meta: headerFooterMetadata{
			Version:      1,
			Rule:         rule,
			ShrunkPages:  shrunkList,
			HeaderCounts: headerCounts,
		},
		refs: nextRefs,
	}
	res := HeaderFooterResult{RuleID: rule.ID, AppliedPages: applied}
	if usesBates {
		res.NextBates = batesStart + applied*batesStep
	}
	return entry, res, nil
}

// HasHeaderFooterRules 轻量检查当前文档是否存在托管页眉页脚标引，不解析XML或页面内容
// 入参: ctx 取消Context（可为nil）
// 返回: bool 是否存在页眉页脚标引, error 读取错误
func (e *Editor) HasHeaderFooterRules(ctx context.Context) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if e.source == nil {
		return false, nil
	}
	tags, err := e.source.reader.CustomTagsContext(ctx)
	if err != nil {
		return false, err
	}
	for _, tag := range tags {
		if tag.TypeID == headerFooterTagType && tag.NameSpace == headerFooterNamespace && tag.SchemaLoc == "" {
			return true, nil
		}
	}
	return false, nil
}

// HeaderFooterSnapshot 单次读取当前文档全部页眉页脚规则及按规则分组的零基页码受管对象表
// 返回: []HeaderFooterRule 规则列表, map[string]map[int][]string 规则ID到页码再到对象ID列表映射, error 读取或解析错误
func (e *Editor) HeaderFooterSnapshot() ([]HeaderFooterRule, map[string]map[int][]string, error) {
	entries, _, err := e.loadHeaderFooterEntries(context.Background())
	if err != nil || len(entries) == 0 {
		return nil, nil, err
	}
	pageIndexByID := e.headerFooterPageIndexMap()
	rules := make([]HeaderFooterRule, len(entries))
	managed := make(map[string]map[int][]string, len(entries))
	for i, entry := range entries {
		rules[i] = e.hydrateHeaderFooterFonts(entry, pageIndexByID)
		if len(entry.refs) == 0 {
			continue
		}
		byPage := make(map[int][]string, len(entry.refs))
		for pid, oids := range entry.refs {
			pageIdx, ok := pageIndexByID[pid]
			if !ok || len(oids) == 0 {
				continue
			}
			byPage[pageIdx] = append(byPage[pageIdx], oids...)
		}
		if len(byPage) > 0 {
			managed[entry.meta.Rule.ID] = byPage
		}
	}
	return rules, managed, nil
}

// HeaderFooterRules 读取当前文档全部托管的页眉页脚与贝茨编号规则
// 返回: []HeaderFooterRule 规则列表（已恢复当前文档字体编号）, error 读取或解析错误
func (e *Editor) HeaderFooterRules() ([]HeaderFooterRule, error) {
	entries, _, err := e.loadHeaderFooterEntries(context.Background())
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	pageIndexByID := e.headerFooterPageIndexMap()
	rules := make([]HeaderFooterRule, len(entries))
	for i, entry := range entries {
		rules[i] = e.hydrateHeaderFooterFonts(entry, pageIndexByID)
	}
	return rules, nil
}

// HeaderFooterRule 按规则标识读取单条页眉页脚规则
// 入参: id 规则标识
// 返回: HeaderFooterRule 规则副本, bool 是否存在, error 读取或解析错误
func (e *Editor) HeaderFooterRule(id string) (HeaderFooterRule, bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return HeaderFooterRule{}, false, nil
	}
	entries, _, err := e.loadHeaderFooterEntries(context.Background())
	if err != nil {
		return HeaderFooterRule{}, false, err
	}
	pageIndexByID := e.headerFooterPageIndexMap()
	for _, entry := range entries {
		if entry.meta.Rule.ID == id {
			return e.hydrateHeaderFooterFonts(entry, pageIndexByID), true, nil
		}
	}
	return HeaderFooterRule{}, false, nil
}

// HeaderFooterObjectRefs 按零基页码返回指定页眉页脚规则托管的页面对象标识，ruleID为空时汇总全部规则
// 入参: ruleID 规则标识
// 返回: map[int][]string 零基页码到对象标识列表的映射, error 读取错误
func (e *Editor) HeaderFooterObjectRefs(ruleID string) (map[int][]string, error) {
	ruleID = strings.TrimSpace(ruleID)
	entries, _, err := e.loadHeaderFooterEntries(context.Background())
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	pageIndexByID := e.headerFooterPageIndexMap()
	out := make(map[int][]string)
	for _, entry := range entries {
		if ruleID != "" && entry.meta.Rule.ID != ruleID {
			continue
		}
		for pid, oids := range entry.refs {
			pageIdx, ok := pageIndexByID[pid]
			if !ok {
				continue
			}
			for _, oid := range oids {
				if !slices.Contains(out[pageIdx], oid) {
					out[pageIdx] = append(out[pageIdx], oid)
				}
			}
		}
	}
	return out, nil
}

// ApplyHeaderFooter 应用或原地更新单条页眉、页脚、自动页码与贝茨编号规则，整批写入单步撤销事务
// 入参: ctx 取消Context（可为nil）, rule 规则配置（ID为空时自动新建规则，ID命中已有规则时原地更新）
// 返回: HeaderFooterResult 应用统计及下一起始贝茨序号, error 校验、字体、排版或提交错误
func (e *Editor) ApplyHeaderFooter(ctx context.Context, rule HeaderFooterRule) (HeaderFooterResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return HeaderFooterResult{}, err
	}
	if err := rule.Validate(); err != nil {
		return HeaderFooterResult{}, err
	}
	normalized := rule.Normalize()
	if normalized.ID == "" {
		normalized.ID = newHeaderFooterRuleID()
	}
	var result HeaderFooterResult
	err := e.Transaction(func(e *Editor) error {
		entries, tagIndices, err := e.loadHeaderFooterEntries(ctx)
		if err != nil {
			return err
		}
		targetIdx := -1
		var prevRefs map[string][]string
		prevShrunk := make(map[string]bool)
		for i, entry := range entries {
			for _, pid := range entry.meta.ShrunkPages {
				prevShrunk[editorResourceID(pid)] = true
			}
			if entry.meta.Rule.ID == normalized.ID {
				targetIdx = i
				prevRefs = entry.refs
			}
		}
		otherRefsByPage := collectOtherHeaderFooterRefs(entries, targetIdx)
		updated, res, err := e.applySingleHeaderFooterRule(ctx, normalized, prevRefs, prevShrunk, otherRefsByPage, false, time.Now())
		if err != nil {
			return err
		}
		validPages := e.headerFooterPageIndexMap()
		if targetIdx >= 0 {
			updated.meta.ShrunkPages = mergeHeaderFooterShrunkPages(updated.meta.ShrunkPages, entries[targetIdx].meta.ShrunkPages, validPages)
			entries[targetIdx] = updated
		} else {
			entries = append(entries, updated)
		}
		if err := e.writeHeaderFooterEntries(ctx, entries, tagIndices); err != nil {
			return err
		}
		result = res
		return nil
	})
	if err != nil {
		return HeaderFooterResult{}, err
	}
	return result, nil
}

// RemoveHeaderFooter 移除指定标识或全部托管的页眉页脚与贝茨规则及其页面图元，整批写入单步撤销事务
// 入参: ctx 取消Context（可为nil）, ruleID 规则标识，为空字符串时清除全部托管规则
// 返回: error 读取、删除或提交错误
func (e *Editor) RemoveHeaderFooter(ctx context.Context, ruleID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ruleID = strings.TrimSpace(ruleID)
	return e.Transaction(func(e *Editor) error {
		entries, tagIndices, err := e.loadHeaderFooterEntries(ctx)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return nil
		}
		var kept []headerFooterStoredEntry
		changed := false
		for _, entry := range entries {
			if ruleID == "" || entry.meta.Rule.ID == ruleID {
				if err := e.deleteRuleObjectsOnPages(ctx, entry.refs); err != nil {
					return err
				}
				changed = true
				continue
			}
			kept = append(kept, entry)
		}
		if !changed {
			return nil
		}
		return e.writeHeaderFooterEntries(ctx, kept, tagIndices)
	})
}

// RefreshHeaderFooter 按当前文档页面顺序与总页数重新计算并刷新全部托管页眉页脚与贝茨编号，整批写入单步撤销事务
// 入参: ctx 取消Context（可为nil）
// 返回: error 刷新、排版或提交错误
func (e *Editor) RefreshHeaderFooter(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return e.Transaction(func(e *Editor) error {
		entries, tagIndices, err := e.loadHeaderFooterEntries(ctx)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return nil
		}
		pageIndexByID := e.headerFooterPageIndexMap()
		hydrated := make([]HeaderFooterRule, len(entries))
		prevShrunk := make(map[string]bool)
		for i, entry := range entries {
			hydrated[i] = e.hydrateHeaderFooterFonts(entry, pageIndexByID)
			for _, pid := range entry.meta.ShrunkPages {
				prevShrunk[editorResourceID(pid)] = true
			}
		}
		now := time.Now()
		nextEntries := make([]headerFooterStoredEntry, len(entries))
		copy(nextEntries, entries)
		for i, rule := range hydrated {
			otherRefsByPage := collectOtherHeaderFooterRefs(nextEntries, i)
			updated, _, err := e.applySingleHeaderFooterRule(ctx, rule.Normalize(), entries[i].refs, prevShrunk, otherRefsByPage, true, now)
			if err != nil {
				return err
			}
			updated.meta.ShrunkPages = mergeHeaderFooterShrunkPages(updated.meta.ShrunkPages, entries[i].meta.ShrunkPages, pageIndexByID)
			nextEntries[i] = updated
		}
		return e.writeHeaderFooterEntries(ctx, nextEntries, tagIndices)
	})
}
