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
	"slices"
	"strings"
	"time"
)

// loadHeaderFooterEntries 读取当前文档全部页眉页脚托管规则及受管图元映射，不创建页面快照
// 入参: ctx 取消Context
// 返回: []headerFooterStoredEntry 规则列表, error 读取或解析错误
func (e *Editor) loadHeaderFooterEntries(ctx context.Context) ([]headerFooterStoredEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.source == nil {
		return nil, nil
	}
	tags, err := e.source.reader.CustomTagsContext(ctx)
	if err != nil {
		return nil, err
	}
	var entries []headerFooterStoredEntry
	for i, tag := range tags {
		if tag.TypeID != headerFooterTagType || tag.NameSpace != headerFooterNamespace || tag.SchemaLoc != "" {
			continue
		}
		tagPath := e.source.reader.ResPath(tag.FileLoc)
		data, err := e.readStructureTagMaterialized(ctx, e.source, i, tagPath)
		if err != nil {
			return nil, fmt.Errorf("header/footer metadata: %w", err)
		}
		root, err := parseStructure(ctx, data, tag)
		if err != nil {
			return nil, fmt.Errorf("header/footer metadata: %w", err)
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
				return nil, fmt.Errorf("header/footer metadata: %w", err)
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
	return entries, nil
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

// writeHeaderFooterEntries 实时定位页眉页脚标引入口并将全部托管规则原子写回文档自定义标引文件
// 入参: ctx 取消Context, entries 托管规则列表
// 返回: error 编码或提交错误
func (e *Editor) writeHeaderFooterEntries(ctx context.Context, entries []headerFooterStoredEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var existingIndices []int
	if e.source != nil {
		tags, err := e.source.reader.CustomTagsContext(ctx)
		if err != nil {
			return err
		}
		for i, tag := range tags {
			if tag.TypeID == headerFooterTagType && tag.NameSpace == headerFooterNamespace && tag.SchemaLoc == "" {
				existingIndices = append(existingIndices, i)
			}
		}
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
// 入参: isFooter 是否页脚, band 带配置, slots 当前页生效模板, phys 页面物理边界, fontID 共享字体标识, metrics 字体度量, vars 当前页变量集合
// 返回: headerFooterBandRender 构建结果, error 排版或字形错误
func (e *Editor) buildHeaderFooterBandObjects(isFooter bool, band HeaderFooterBand, slots HeaderFooterSlots, phys Box, fontID string, metrics FontMetrics, vars headerFooterTemplateVars) (headerFooterBandRender, error) {
	leftText := expandHeaderFooterTemplate(slots.Left, vars)
	centerText := expandHeaderFooterTemplate(slots.Center, vars)
	rightText := expandHeaderFooterTemplate(slots.Right, vars)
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
				FillColor: fillColorFromString(textColor),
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

// transformPageContentExcluding 对指定页面非排除对象、模板与注解施加仿射变换
// 入参: page 零基页码, matrix 仿射矩阵, excludedIDs 不参与变换的受管对象集合, cache 模板复用缓存, destTargets 跳转目标矩阵映射, skipTemplates 是否跳过模板变换
// 返回: error 变换错误
func (e *Editor) transformPageContentExcluding(page int, matrix Matrix, excludedIDs map[string]bool, cache map[pageTemplateTransformKey]string, destTargets map[string]Matrix, skipTemplates bool) error {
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
	if !skipTemplates {
		if err := e.transformPageTemplates(page, matrix, phys, false, cache, nil); err != nil {
			return err
		}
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
	if err := e.transformPageSignatureStamps(context.Background(), page, matrix, nil); err != nil {
		return err
	}
	if targetID := editorResourceID(content.ID); targetID != "" && matrix != IdentityMatrix() {
		destTargets[targetID] = matrix
	}
	return nil
}

// applyHeaderFooterShrink 对指定页面执行避让缩容并记录可逆变换与原模板映射
// 入参: page 零基页码, matrix 缩容仿射矩阵, excludedIDs 不参与缩放的受管对象集合, cache 模板复用缓存, destTargets 跳转目标矩阵映射
// 返回: headerFooterShrinkState 可逆缩容状态, error 签章保护或变换错误
func (e *Editor) applyHeaderFooterShrink(page int, matrix Matrix, excludedIDs map[string]bool, cache map[pageTemplateTransformKey]string, destTargets map[string]Matrix) (headerFooterShrinkState, error) {
	stamps, err := e.PageSignatureStampCapabilities(page)
	if err != nil {
		return headerFooterShrinkState{}, err
	}
	if len(stamps) > 0 {
		return headerFooterShrinkState{}, fmt.Errorf("cannot shrink page %d containing signature stamps", page+1)
	}
	beforeTemplates, err := e.PageTemplates(page)
	if err != nil {
		return headerFooterShrinkState{}, err
	}
	if err := e.transformPageContentExcluding(page, matrix, excludedIDs, cache, destTargets, false); err != nil {
		return headerFooterShrinkState{}, err
	}
	var templateRemaps map[string]string
	if len(beforeTemplates) > 0 {
		afterTemplates, err := e.PageTemplates(page)
		if err != nil {
			return headerFooterShrinkState{}, err
		}
		if len(afterTemplates) == len(beforeTemplates) {
			for i := range beforeTemplates {
				beforeID := beforeTemplates[i].TemplateID
				afterKey := editorResourceID(afterTemplates[i].TemplateID)
				if afterKey != "" && editorResourceID(beforeID) != "" && afterKey != editorResourceID(beforeID) {
					if templateRemaps == nil {
						templateRemaps = make(map[string]string)
					}
					templateRemaps[afterKey] = beforeID
				}
			}
		}
	}
	return headerFooterShrinkState{
		Scale:          matrix.a,
		TX:             matrix.e,
		TY:             matrix.f,
		TemplateRemaps: templateRemaps,
	}, nil
}

// restoreHeaderFooterShrink 按缩容记录逆向还原单页正文、原缩容模板、注解与跳转目标，不干扰缩容后新增模板
// 入参: page 零基页码, rec 缩容状态记录, excludedIDs 不参与还原的受管对象集合, existingTemplates 文档现存模板归一化标识集合, cache 模板复用缓存, destTargets 跳转目标矩阵映射, retiredTemplates 待回收的缩容克隆模板列表指针
// 返回: error 签章保护或还原错误
func (e *Editor) restoreHeaderFooterShrink(page int, rec headerFooterShrinkState, excludedIDs map[string]bool, existingTemplates map[string]bool, cache map[pageTemplateTransformKey]string, destTargets map[string]Matrix, retiredTemplates *[]string) error {
	if !rec.valid() {
		return nil
	}
	stamps, err := e.PageSignatureStampCapabilities(page)
	if err != nil {
		return err
	}
	if len(stamps) > 0 {
		return fmt.Errorf("cannot restore shrunk page %d containing signature stamps", page+1)
	}
	inverse := rec.inverseMatrix()
	if len(rec.TemplateRemaps) > 0 {
		curTemplates, err := e.PageTemplates(page)
		if err != nil {
			return err
		}
		if len(curTemplates) > 0 {
			var replacements map[string]string
			var fallbackOnly map[string]bool
			for _, tpl := range curTemplates {
				key := editorResourceID(tpl.TemplateID)
				origID, mapped := rec.TemplateRemaps[key]
				if !mapped {
					continue
				}
				*retiredTemplates = append(*retiredTemplates, tpl.TemplateID)
				if origID != "" && existingTemplates[editorResourceID(origID)] {
					if replacements == nil {
						replacements = make(map[string]string)
					}
					replacements[tpl.TemplateID] = origID
				} else {
					if fallbackOnly == nil {
						fallbackOnly = make(map[string]bool)
					}
					fallbackOnly[key] = true
				}
			}
			if len(replacements) > 0 {
				if err := e.replacePageTemplates(page, replacements); err != nil {
					return err
				}
			}
			if len(fallbackOnly) > 0 {
				effectiveArea, err := e.resolvedPageArea(page)
				if err != nil {
					return err
				}
				phys, err := parsePageAreaBox(effectiveArea)
				if err != nil {
					return err
				}
				if err := e.transformPageTemplates(page, inverse, phys, false, cache, fallbackOnly); err != nil {
					return err
				}
			}
		}
	}
	return e.transformPageContentExcluding(page, inverse, excludedIDs, cache, destTargets, true)
}

// restoreHeaderFooterShrunkPages 批量逆向还原多页避让缩容并回收废弃模板副本
// 入参: pages 待还原页缩容记录映射, skipPages 需跳过的页标识集合, pageIndexByID 当前页标识到零基页码映射, excludedByPage 各页需排除的受管对象集合
// 返回: error 还原或模板清理错误
func (e *Editor) restoreHeaderFooterShrunkPages(pages map[string]headerFooterShrinkState, skipPages map[string]bool, pageIndexByID map[string]int, excludedByPage map[string]map[string]bool) error {
	if len(pages) == 0 {
		return nil
	}
	type restoreItem struct {
		pageIdx int
		pid     string
		rec     headerFooterShrinkState
	}
	ordered := make([]restoreItem, 0, len(pages))
	needTemplates := false
	for pid, rec := range pages {
		key := editorResourceID(pid)
		if key == "" || !rec.valid() || skipPages[key] {
			continue
		}
		pageIdx, ok := pageIndexByID[key]
		if !ok {
			continue
		}
		if len(rec.TemplateRemaps) > 0 {
			needTemplates = true
		}
		ordered = append(ordered, restoreItem{pageIdx: pageIdx, pid: key, rec: rec})
	}
	if len(ordered) == 0 {
		return nil
	}
	slices.SortFunc(ordered, func(a, b restoreItem) int {
		return a.pageIdx - b.pageIdx
	})
	var existingTemplates map[string]bool
	if needTemplates {
		tpls, err := e.Templates()
		if err != nil {
			return err
		}
		existingTemplates = make(map[string]bool, len(tpls))
		for _, tpl := range tpls {
			if key := editorResourceID(tpl.ID); key != "" {
				existingTemplates[key] = true
			}
		}
	}
	tplCache := make(map[pageTemplateTransformKey]string)
	destTargets := make(map[string]Matrix)
	var retiredTemplates []string
	for _, item := range ordered {
		if err := e.restoreHeaderFooterShrink(item.pageIdx, item.rec, excludedByPage[item.pid], existingTemplates, tplCache, destTargets, &retiredTemplates); err != nil {
			return err
		}
	}
	if len(destTargets) > 0 {
		if err := e.transformPageDestinationsBatch(destTargets); err != nil {
			return err
		}
	}
	return e.retireUnreferencedTemplates(retiredTemplates)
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
	if e.hasRichTextMetadata(page, toDelete) {
		if err := e.cleanupRichTextMetadata(page, toDelete); err != nil {
			return err
		}
	}
	return e.deleteObjects(page, toDelete)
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
			if err := e.deleteObjects(pageIdx, toDelete); err != nil {
				return err
			}
		}
	}
	return nil
}

// applySingleHeaderFooterRule 在现有事务内执行单条规则的清理、防重叠缩容还原与应用及标准图元生成
// 入参: ctx 取消Context, rule 规整并校验后的规则, prevRefs 原规则受管对象, ownShrunk 本规则历史缩容记录, ownLegacyShrunk 本规则历史只读缩容页列表, otherShrunk 其他规则已缩容页集合, otherRefsByPage 其他规则受管对象集合, refresh 是否为刷新流程, now 当前时间
// 返回: headerFooterStoredEntry 更新后的规则条目, HeaderFooterResult 应用统计结果, error 排版或写入错误
func (e *Editor) applySingleHeaderFooterRule(ctx context.Context, rule HeaderFooterRule, prevRefs map[string][]string, ownShrunk map[string]headerFooterShrinkState, ownLegacyShrunk []string, otherShrunk map[string]bool, otherRefsByPage map[string]map[string]bool, refresh bool, now time.Time) (headerFooterStoredEntry, HeaderFooterResult, error) {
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
	pageIndexByID := e.headerFooterPageIndexMap()
	var keptLegacy []string
	var legacySet map[string]bool
	if len(ownLegacyShrunk) > 0 {
		legacySet = make(map[string]bool, len(ownLegacyShrunk))
		for _, pid := range ownLegacyShrunk {
			key := editorResourceID(pid)
			if key == "" || legacySet[key] {
				continue
			}
			if _, ok := pageIndexByID[key]; !ok {
				continue
			}
			legacySet[key] = true
			keptLegacy = append(keptLegacy, key)
		}
	}
	if len(rangePages) == 0 {
		if err := e.restoreHeaderFooterShrunkPages(ownShrunk, otherShrunk, pageIndexByID, otherRefsByPage); err != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, err
		}
		return headerFooterStoredEntry{
			meta: headerFooterMetadata{Version: 1, Rule: rule, LegacyShrunkPages: keptLegacy},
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
	sectionTotal := len(rangePages)
	docTotal := len(e.pages)
	totalStr := FormatPageNumber(sectionTotal, rule.PageStyle, sectionTotal)
	docTotalStr := FormatPageNumber(docTotal, rule.PageStyle, docTotal)
	dateStr := strings.TrimSpace(rule.Date)
	if dateStr == "" {
		dateStr = formatHeaderFooterDate(rule.DateFormat, now)
	}
	title := strings.TrimSpace(e.Info.Title)
	author := strings.TrimSpace(e.Info.Author)
	filename := strings.TrimSpace(rule.Filename)
	if filename == "" {
		filename = title
	}
	var headingAny, headingTop []string
	if headerFooterRuleUsesHeading(rule) {
		if outlines, err := e.Outlines(); err == nil {
			headingAny, headingTop = buildHeaderFooterHeadingMaps(outlines, docTotal)
		}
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
	type pagePlan struct {
		pageIdx      int
		pid          string
		phys         Box
		headerRender headerFooterBandRender
		footerRender headerFooterBandRender
		shrinkMatrix Matrix
		needShrink   bool
	}
	if e.source != nil && len(rangePages) >= 32 {
		selected := make([]Page, 0, len(rangePages))
		for _, pageIdx := range rangePages {
			if isUnloadedSourcePagePtr(&e.pages[pageIdx]) {
				if src := e.source.page(e.pages[pageIdx].ID); src != nil {
					selected = append(selected, src.ref)
				}
			}
		}
		if len(selected) > 0 {
			if err := e.source.reader.preloadPageHeadersContext(ctx, selected); err != nil {
				return headerFooterStoredEntry{}, HeaderFooterResult{}, err
			}
		}
	}
	plans := make([]pagePlan, 0, len(rangePages))
	keepShrunk := make(map[string]headerFooterShrinkState)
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
		area, err := e.headerFooterPageArea(ctx, pageIdx)
		if err != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, err
		}
		phys, err := parsePageAreaBox(area)
		if err != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, err
		}
		vars := headerFooterTemplateVars{
			page:     pageStr,
			total:    totalStr,
			docTotal: docTotalStr,
			date:     dateStr,
			bates:    batesStr,
			title:    title,
			author:   author,
			filename: filename,
		}
		if pageIdx < len(headingAny) {
			vars.heading = headingAny[pageIdx]
		}
		if pageIdx < len(headingTop) {
			vars.heading1 = headingTop[pageIdx]
		}
		headerRender, err := e.buildHeaderFooterBandObjects(false, rule.Header, headerSlots, phys, headerFontID, headerMetrics, vars)
		if err != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, err
		}
		footerRender, err := e.buildHeaderFooterBandObjects(true, rule.Footer, footerSlots, phys, footerFontID, footerMetrics, vars)
		if err != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, err
		}
		if !headerRender.active && !footerRender.active {
			continue
		}
		applied++
		pid := editorResourceID(e.pages[pageIdx].ID)
		var shrinkMatrix Matrix
		needShrink := false
		if rule.Overlap == HeaderFooterOverlapShrink && !otherShrunk[pid] && !legacySet[pid] {
			shrinkMatrix, needShrink = headerFooterShrinkMatrix(phys, headerRender, footerRender)
			if needShrink {
				if oldRec, ok := ownShrunk[pid]; ok && oldRec.valid() && oldRec.equalTransform(shrinkMatrix) {
					keepShrunk[pid] = oldRec
					needShrink = false
				}
			}
		}
		plans = append(plans, pagePlan{
			pageIdx:      pageIdx,
			pid:          pid,
			phys:         phys,
			headerRender: headerRender,
			footerRender: footerRender,
			shrinkMatrix: shrinkMatrix,
			needShrink:   needShrink,
		})
	}
	if len(ownShrunk) > 0 {
		toRestore := make(map[string]headerFooterShrinkState)
		for pid, rec := range ownShrunk {
			key := editorResourceID(pid)
			if key == "" || !rec.valid() || otherShrunk[key] {
				continue
			}
			if _, keep := keepShrunk[key]; !keep {
				toRestore[key] = rec
			}
		}
		if err := e.restoreHeaderFooterShrunkPages(toRestore, otherShrunk, pageIndexByID, otherRefsByPage); err != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, err
		}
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
	nextRefs := make(map[string][]string, len(plans))
	headerCounts := make(map[string]int, len(plans))
	nextShrunk := make(map[string]headerFooterShrinkState)
	tplCache := make(map[pageTemplateTransformKey]string)
	destTargets := make(map[string]Matrix)
	if len(plans) > 0 {
		if err := e.prepareSourceIDs(); err != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, err
		}
	}
	validation := &editorValidation{Editor: e}
	touchedPages := make([]int, 0, len(plans))
	for _, plan := range plans {
		if err := ctx.Err(); err != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, err
		}
		protected := otherRefsByPage[plan.pid]
		if keptRec, ok := keepShrunk[plan.pid]; ok {
			nextShrunk[plan.pid] = keptRec
		} else if plan.needShrink {
			rec, err := e.applyHeaderFooterShrink(plan.pageIdx, plan.shrinkMatrix, protected, tplCache, destTargets)
			if err != nil {
				return headerFooterStoredEntry{}, HeaderFooterResult{}, err
			}
			nextShrunk[plan.pid] = rec
		}
		if !refresh && rule.Overlap == HeaderFooterOverlapOverwrite {
			if err := e.overwriteHeaderFooterZones(plan.pageIdx, plan.phys, plan.headerRender, plan.footerRender, protected, overwriteReader, overwriteRenderer); err != nil {
				return headerFooterStoredEntry{}, HeaderFooterResult{}, err
			}
		}
		pageObjects := make([]GraphicObject, 0, len(plan.headerRender.objects)+len(plan.footerRender.objects))
		pageObjects = append(pageObjects, plan.headerRender.objects...)
		pageObjects = append(pageObjects, plan.footerRender.objects...)
		addedIDs, err := e.appendHeaderFooterPageObjects(ctx, validation, plan.pageIdx, pageObjects)
		if err != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, err
		}
		if len(addedIDs) > 0 {
			touchedPages = append(touchedPages, plan.pageIdx)
		}
		for _, id := range addedIDs {
			if key := editorResourceID(id); key != "" {
				nextRefs[plan.pid] = append(nextRefs[plan.pid], key)
			}
		}
		headerCounts[plan.pid] = len(plan.headerRender.objects)
	}
	if len(touchedPages) > 0 {
		e.recordChangeScope(EditorChanges{Pages: touchedPages})
	}
	if len(destTargets) > 0 {
		if err := e.transformPageDestinationsBatch(destTargets); err != nil {
			return headerFooterStoredEntry{}, HeaderFooterResult{}, err
		}
	}
	if len(nextShrunk) == 0 {
		nextShrunk = nil
	}
	entry := headerFooterStoredEntry{
		meta: headerFooterMetadata{
			Version:           1,
			Rule:              rule,
			Shrunk:            nextShrunk,
			LegacyShrunkPages: keptLegacy,
			HeaderCounts:      headerCounts,
		},
		refs: nextRefs,
	}
	res := HeaderFooterResult{RuleID: rule.ID, AppliedPages: applied}
	if usesBates {
		res.NextBates = batesStart + applied*batesStep
	}
	return entry, res, nil
}

// headerFooterPageArea 通过内存页或已预热的轻量页头读取单页物理区域，避免规划阶段解析整页正文
// 入参: ctx 取消Context, pageIdx 零基页码
// 返回: PageArea 页面有效区域, error 读取错误
func (e *Editor) headerFooterPageArea(ctx context.Context, pageIdx int) (PageArea, error) {
	if pageIdx < 0 || pageIdx >= len(e.pages) {
		return PageArea{}, fmt.Errorf("page index %d out of range", pageIdx)
	}
	if e.source == nil {
		return e.pages[pageIdx].Area, nil
	}
	if !isUnloadedSourcePagePtr(&e.pages[pageIdx]) {
		return e.source.reader.resolvePageAreaContext(ctx, e.pages[pageIdx].Area, e.pages[pageIdx].Template)
	}
	src := e.source.page(e.pages[pageIdx].ID)
	if src == nil {
		return e.source.reader.resolvePageAreaContext(ctx, e.pages[pageIdx].Area, e.pages[pageIdx].Template)
	}
	header, err := e.source.reader.readPageHeaderContext(ctx, src.ref)
	if err != nil {
		return PageArea{}, err
	}
	return e.source.reader.resolvePageAreaContext(ctx, header.Area, header.Template)
}

// appendHeaderFooterPageObjects 在外层页眉页脚事务内无嵌套事务、零资源快照克隆地向单页追加标准图元
// 入参: ctx 取消Context, validation 复用的对象校验会话, page 目标零基页码, objects 待追加的标准文字与路径对象
// 返回: []string 分配的新对象标识, error 加载、校验或标识溢出错误
func (e *Editor) appendHeaderFooterPageObjects(ctx context.Context, validation *editorValidation, page int, objects []GraphicObject) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(objects) == 0 {
		return nil, nil
	}
	if _, err := e.pageContext(ctx, page); err != nil {
		return nil, err
	}
	unbind, err := e.bindPageIndexContext(ctx, page)
	if err != nil {
		return nil, err
	}
	defer unbind()
	if uint64(len(objects)) > maxUnitID-e.maxID {
		return nil, fmt.Errorf("MaxUnitID exceeds uint32 range")
	}
	baseMaxID := e.maxID
	e.maxID += uint64(len(objects))
	dstScope := e.pageLocalScope(page)
	prepared := make([]GraphicObject, len(objects))
	result := make([]string, len(objects))
	for i, object := range objects {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id := formatUnitID(baseMaxID + uint64(i) + 1)
		result[i] = id
		copied, err := validation.prepareCopiedObject(id, object)
		if err != nil {
			return nil, err
		}
		if e.source != nil && len(dstScope) > 0 {
			copied, _, err = e.remapCopiedObject(copied, nil, nil, dstScope, page)
			if err != nil {
				return nil, err
			}
		}
		prepared[i] = copied
	}
	layers := copyEditorPage(e.pages[page]).Content.Layer
	target := 0
	if e.originalPage(page) {
		target = len(e.source.page(e.pages[page].ID).original.Content.Layer)
	}
	if target < len(layers) {
		target = len(layers) - 1
	}
	if target == len(layers) || layers[target].DrawParam != "" {
		layerID, err := e.nextID()
		if err != nil {
			return nil, err
		}
		layers = append(layers, Layer{ID: layerID, Type: "Body"})
		target = len(layers) - 1
	}
	if len(layers[target].Objects) == 0 {
		layers[target].Objects = prepared
	} else {
		layers[target].Objects = append(layers[target].Objects, prepared...)
	}
	if e.maxID > maxUnitID {
		return nil, fmt.Errorf("MaxUnitID %d exceeds uint32 range", e.maxID)
	}
	e.cowPreparePage(page)
	e.pages[page].Content.Layer = layers
	return result, nil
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
	return e.HeaderFooterSnapshotContext(context.Background())
}

// HeaderFooterSnapshotContext 按取消上下文单次读取当前文档全部页眉页脚规则及按规则分组的零基页码受管对象表
// 入参: ctx 取消上下文，nil使用后台上下文
// 返回: []HeaderFooterRule 规则列表, map[string]map[int][]string 规则ID到页码再到对象ID列表映射, error 读取、解析或取消错误
func (e *Editor) HeaderFooterSnapshotContext(ctx context.Context) ([]HeaderFooterRule, map[string]map[int][]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	entries, err := e.loadHeaderFooterEntries(ctx)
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
	return e.HeaderFooterRulesContext(context.Background())
}

// HeaderFooterRulesContext 按取消上下文读取当前文档全部托管的页眉页脚与贝茨编号规则
// 入参: ctx 取消上下文，nil使用后台上下文
// 返回: []HeaderFooterRule 规则列表（已恢复当前文档字体编号）, error 读取、解析或取消错误
func (e *Editor) HeaderFooterRulesContext(ctx context.Context) ([]HeaderFooterRule, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := e.loadHeaderFooterEntries(ctx)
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
	entries, err := e.loadHeaderFooterEntries(context.Background())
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
	entries, err := e.loadHeaderFooterEntries(context.Background())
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
		entries, err := e.loadHeaderFooterEntries(ctx)
		if err != nil {
			return err
		}
		targetIdx := -1
		var prevRefs map[string][]string
		var ownShrunk map[string]headerFooterShrinkState
		var ownLegacyShrunk []string
		for i, entry := range entries {
			if entry.meta.Rule.ID == normalized.ID {
				targetIdx = i
				prevRefs = entry.refs
				ownShrunk = entry.meta.Shrunk
				ownLegacyShrunk = entry.meta.LegacyShrunkPages
				break
			}
		}
		otherShrunk := collectOtherHeaderFooterShrunk(entries, targetIdx)
		otherRefsByPage := collectOtherHeaderFooterRefs(entries, targetIdx)
		updated, res, err := e.applySingleHeaderFooterRule(ctx, normalized, prevRefs, ownShrunk, ownLegacyShrunk, otherShrunk, otherRefsByPage, false, time.Now())
		if err != nil {
			return err
		}
		if targetIdx >= 0 {
			entries[targetIdx] = updated
		} else {
			entries = append(entries, updated)
		}
		if err := e.writeHeaderFooterEntries(ctx, entries); err != nil {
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

// RemoveHeaderFooter 移除指定标识或全部托管的页眉页脚与贝茨规则、清理页面图元并还原缩容页面，整批写入单步撤销事务
// 入参: ctx 取消Context（可为nil）, ruleID 规则标识，为空字符串时清除全部托管规则
// 返回: error 读取、删除、还原或提交错误
func (e *Editor) RemoveHeaderFooter(ctx context.Context, ruleID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ruleID = strings.TrimSpace(ruleID)
	return e.Transaction(func(e *Editor) error {
		entries, err := e.loadHeaderFooterEntries(ctx)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return nil
		}
		var kept []headerFooterStoredEntry
		var removed []headerFooterStoredEntry
		for _, entry := range entries {
			if ruleID == "" || entry.meta.Rule.ID == ruleID {
				removed = append(removed, entry)
				continue
			}
			kept = append(kept, entry)
		}
		if len(removed) == 0 {
			return nil
		}
		for _, entry := range removed {
			if err := e.deleteRuleObjectsOnPages(ctx, entry.refs); err != nil {
				return err
			}
		}
		keptShrunk := collectOtherHeaderFooterShrunk(kept, -1)
		keptRefsByPage := collectOtherHeaderFooterRefs(kept, -1)
		toRestore := make(map[string]headerFooterShrinkState)
		for _, entry := range removed {
			for pid, rec := range entry.meta.Shrunk {
				key := editorResourceID(pid)
				if key != "" && rec.valid() && !keptShrunk[key] {
					toRestore[key] = rec
				}
			}
		}
		if err := e.restoreHeaderFooterShrunkPages(toRestore, keptShrunk, e.headerFooterPageIndexMap(), keptRefsByPage); err != nil {
			return err
		}
		return e.writeHeaderFooterEntries(ctx, kept)
	})
}

// detachHeaderFooterObjects 在页面图元被删除或擦除时解绑页眉页脚托管引用并同步维护页眉计数
// 入参: ctx 取消Context, page 零基页码, ids 被删除的对象标识列表
// 返回: error 读取或写回错误
func (e *Editor) detachHeaderFooterObjects(ctx context.Context, page int, ids []string) error {
	if page < 0 || page >= len(e.pages) || len(ids) == 0 {
		return nil
	}
	has, err := e.HasHeaderFooterRules(ctx)
	if err != nil || !has {
		return err
	}
	removed := make(map[string]bool, len(ids))
	for _, id := range ids {
		if key := editorResourceID(id); key != "" {
			removed[key] = true
		}
	}
	if len(removed) == 0 {
		return nil
	}
	pid := editorResourceID(e.pages[page].ID)
	if pid == "" {
		return nil
	}
	entries, err := e.loadHeaderFooterEntries(ctx)
	if err != nil || len(entries) == 0 {
		return err
	}
	changed := false
	kept := make([]headerFooterStoredEntry, 0, len(entries))
	for _, entry := range entries {
		pageChanged := false
		oids := entry.refs[pid]
		if len(oids) > 0 {
			headerCount, hasCounts := entry.meta.HeaderCounts[pid]
			if hasCounts {
				headerCount = max(0, min(headerCount, len(oids)))
			}
			next := make([]string, 0, len(oids))
			nextHeaderCount := headerCount
			for pos, oid := range oids {
				if removed[editorResourceID(oid)] {
					pageChanged = true
					if hasCounts && pos < headerCount && nextHeaderCount > 0 {
						nextHeaderCount--
					}
					continue
				}
				next = append(next, oid)
			}
			if pageChanged {
				changed = true
				if len(next) == 0 {
					delete(entry.refs, pid)
					delete(entry.meta.HeaderCounts, pid)
				} else {
					entry.refs[pid] = next
					if hasCounts {
						entry.meta.HeaderCounts[pid] = nextHeaderCount
					}
				}
			}
		}
		if pageChanged && len(entry.refs) == 0 && len(entry.meta.Shrunk) == 0 && len(entry.meta.LegacyShrunkPages) == 0 {
			changed = true
			continue
		}
		kept = append(kept, entry)
	}
	if !changed {
		return nil
	}
	return e.writeHeaderFooterEntries(ctx, kept)
}

// cleanupHeaderFooterRedaction 在永久脱敏命中页眉或页脚图元时清除标引明文并剥离受管引用以防止刷新复活
// 入参: ctx 取消Context, page 零基页码, affectedIDs 脱敏删除或改写的对象标识列表
// 返回: error 读取或写回错误
func (e *Editor) cleanupHeaderFooterRedaction(ctx context.Context, page int, affectedIDs []string) error {
	if page < 0 || page >= len(e.pages) || len(affectedIDs) == 0 {
		return nil
	}
	has, err := e.HasHeaderFooterRules(ctx)
	if err != nil || !has {
		return err
	}
	affected := make(map[string]bool, len(affectedIDs))
	for _, id := range affectedIDs {
		if key := editorResourceID(id); key != "" {
			affected[key] = true
		}
	}
	if len(affected) == 0 {
		return nil
	}
	pid := editorResourceID(e.pages[page].ID)
	if pid == "" {
		return nil
	}
	entries, err := e.loadHeaderFooterEntries(ctx)
	if err != nil || len(entries) == 0 {
		return err
	}
	changed := false
	kept := make([]headerFooterStoredEntry, 0, len(entries))
	for _, entry := range entries {
		oids := entry.refs[pid]
		hitHeader, hitFooter := false, false
		if len(oids) > 0 {
			headerCount, hasCounts := entry.meta.HeaderCounts[pid]
			for pos, oid := range oids {
				if !affected[editorResourceID(oid)] {
					continue
				}
				if !hasCounts {
					hitHeader, hitFooter = true, true
					break
				}
				if pos < headerCount {
					hitHeader = true
				} else {
					hitFooter = true
				}
			}
		}
		if !hitHeader && !hitFooter {
			kept = append(kept, entry)
			continue
		}
		changed = true
		if hitHeader {
			clearHeaderFooterBand(&entry.meta.Rule.Header)
		}
		if hitFooter {
			clearHeaderFooterBand(&entry.meta.Rule.Footer)
		}
		if !headerFooterRuleUsesBates(entry.meta.Rule) {
			entry.meta.Rule.Bates.Prefix = ""
			entry.meta.Rule.Bates.Suffix = ""
		}
		if !headerFooterRuleUsesToken(entry.meta.Rule, "filename") {
			entry.meta.Rule.Filename = ""
		}
		if !headerFooterRuleUsesToken(entry.meta.Rule, "date") {
			entry.meta.Rule.Date = ""
			entry.meta.Rule.DateFormat = ""
		}
		for p, list := range entry.refs {
			hc, hasCounts := entry.meta.HeaderCounts[p]
			if !hasCounts || (hitHeader && hitFooter) {
				delete(entry.refs, p)
				delete(entry.meta.HeaderCounts, p)
				continue
			}
			hc = max(0, min(hc, len(list)))
			var remaining []string
			if hitHeader {
				remaining = list[hc:]
				hc = 0
			} else {
				remaining = list[:hc]
			}
			if len(remaining) == 0 {
				delete(entry.refs, p)
				delete(entry.meta.HeaderCounts, p)
			} else {
				entry.refs[p] = append([]string(nil), remaining...)
				entry.meta.HeaderCounts[p] = hc
			}
		}
		rule := entry.meta.Rule
		if !rule.Header.HasContent(rule.DifferentFirst, rule.DifferentOddEven) && !rule.Footer.HasContent(rule.DifferentFirst, rule.DifferentOddEven) {
			continue
		}
		kept = append(kept, entry)
	}
	if !changed {
		return nil
	}
	return e.writeHeaderFooterEntries(ctx, kept)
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
		entries, err := e.loadHeaderFooterEntries(ctx)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return nil
		}
		pageIndexByID := e.headerFooterPageIndexMap()
		hydrated := make([]HeaderFooterRule, len(entries))
		for i, entry := range entries {
			hydrated[i] = e.hydrateHeaderFooterFonts(entry, pageIndexByID)
		}
		now := time.Now()
		nextEntries := make([]headerFooterStoredEntry, len(entries))
		copy(nextEntries, entries)
		for i, rule := range hydrated {
			otherShrunk := collectOtherHeaderFooterShrunk(nextEntries, i)
			otherRefsByPage := collectOtherHeaderFooterRefs(nextEntries, i)
			updated, _, err := e.applySingleHeaderFooterRule(ctx, rule.Normalize(), entries[i].refs, entries[i].meta.Shrunk, entries[i].meta.LegacyShrunkPages, otherShrunk, otherRefsByPage, true, now)
			if err != nil {
				return err
			}
			nextEntries[i] = updated
		}
		return e.writeHeaderFooterEntries(ctx, nextEntries)
	})
}
