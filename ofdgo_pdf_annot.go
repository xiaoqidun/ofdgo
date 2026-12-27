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
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"math"
	"strconv"

	codecpdf "github.com/xiaoqidun/ofdgo/internal/codec/pdf"
	"github.com/xiaoqidun/pdfgo"
)

// pdfPreparedAnnotation 保存工作Goroutine预处理的批注外观及结构树绑定，待主Goroutine映射资源标识后提交
type pdfPreparedAnnotation struct {
	annotation      Annotation
	contentBindings []pdfStructureBinding
	annotRef        pdfgo.Reference
	hasStructParent bool
}

// pdfPreRenderedWidget 保存工作Goroutine并发预渲染的表单控件外观与统计，待主Goroutine精确校验后复用
type pdfPreRenderedWidget struct {
	annotRef         pdfgo.Reference
	sourceBox        Box
	box              Box
	hasActions       bool
	objects          []GraphicObject
	contentBindings  []pdfStructureBinding
	report           ImportReport
	warnings         []pdfWarningEntry
	rasterWarned     bool
	transferBackdrop bool
}

// pdfDestinationFontBackend 禁止内容度量忽略实际绘制所需的缺失字体
type pdfDestinationFontBackend struct {
	FontBackend
}

// pdfOutlineNode 暂存选页裁剪阶段的PDF目录层级节点
type pdfOutlineNode struct {
	title     string
	expanded  bool
	hadTarget bool
	actions   []Action
	children  []*pdfOutlineNode
}

// pdfAnnotationType 将具有静态外观的PDF注解类别对应到OFD注解类别
// 入参: subtype PDF注解类别
// 返回: string OFD注解类别，空字符串表示需单独处理
func pdfAnnotationType(subtype pdfgo.Name) string {
	switch subtype {
	case "Stamp":
		return "Stamp"
	case "Watermark":
		return "Watermark"
	case "Highlight", "Underline", "Squiggly", "StrikeOut":
		return "Highlight"
	case "Text", "FreeText", "Line", "Square", "Circle", "Polygon", "PolyLine", "Caret", "Ink", "FileAttachment", "Sound", "Movie", "Screen", "Link", "Popup", "Widget", "PrinterMark", "TrapNet", "3D", "RichMedia", "Redact", "Projection":
		return "Path"
	}
	if !(pdfgo.Annotation{Subtype: subtype}).IsStandard() {
		return "Path"
	}
	return ""
}

// pdfResolveNumber 解析PDF整数或实数为有限浮点数
// 入参: reader PDF阅读器, object PDF对象
// 返回: float64 数值, bool 是否为有效有限数值
func pdfResolveNumber(reader *pdfgo.Reader, object pdfgo.Object) (float64, bool) {
	resolved, err := reader.Resolve(object)
	if err != nil || resolved == nil {
		return 0, false
	}
	switch v := resolved.(type) {
	case pdfgo.Integer:
		return float64(v), true
	case pdfgo.Real:
		n := float64(v)
		return n, finite(n)
	}
	return 0, false
}

// pdfAnnotationAppearanceBox 从注解外观顶层透明组提取页面坐标下的实际边界
// 入参: matrix 页面到OFD的坐标变换, nodes 已收集的注解外观节点
// 返回: Box OFD毫米边界, bool 是否存在有效边界
func pdfAnnotationAppearanceBox(matrix pdfgo.Matrix, nodes []pdfCompositeNode) (Box, bool) {
	var points []pdfgo.Point
	for _, node := range nodes {
		if g := node.group; g != nil && g.Bounds.XMax > g.Bounds.XMin && g.Bounds.YMax > g.Bounds.YMin {
			m := matrix.Mul(g.Matrix)
			b := g.Bounds
			points = append(points,
				m.Apply(pdfgo.Point{X: b.XMin, Y: b.YMin}),
				m.Apply(pdfgo.Point{X: b.XMax, Y: b.YMin}),
				m.Apply(pdfgo.Point{X: b.XMax, Y: b.YMax}),
				m.Apply(pdfgo.Point{X: b.XMin, Y: b.YMax}),
			)
		}
	}
	if len(points) == 0 {
		return Box{}, false
	}
	box := pdfBounds(points)
	if box.W <= 0 || box.H <= 0 || !finite(box.X) || !finite(box.Y) || !finite(box.W) || !finite(box.H) {
		return Box{}, false
	}
	return box, true
}

// prunePDFOutlineNodes 剪枝指向未选页且无有效子节点的目录条目
// 入参: nodes 同级目录节点切片
// 返回: []*pdfOutlineNode 过滤后的节点切片
func prunePDFOutlineNodes(nodes []*pdfOutlineNode) []*pdfOutlineNode {
	kept := nodes[:0]
	for _, node := range nodes {
		node.children = prunePDFOutlineNodes(node.children)
		if len(node.actions) > 0 || !node.hadTarget || len(node.children) > 0 {
			kept = append(kept, node)
		}
	}
	return kept
}

// recoverAnnotationObject 在非严格模式下保留或告警跳过故障注解，不吞掉取消与底层读取错误
// 入参: ctx 取消上下文, name 来源字段, object 原始对象, cause 故障原因
// 返回: error 严格模式、取消或不可恢复错误
func (p *pdfImporter) recoverAnnotationObject(ctx context.Context, name string, object pdfgo.Object, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.warning == nil || !pdfAuxiliaryError(cause) {
		return cause
	}
	if err := p.recoverPDFObject(ctx, name, object, cause); err != nil {
		if ctx.Err() != nil || !pdfAuxiliaryError(err) {
			return err
		}
		p.warning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PDF " + name + " skipped: " + cause.Error()})
	}
	return nil
}

// recoverAnnotationAuxiliary 仅在存在有效正常外观时保留辅助错误，外观仍由调用方实际绘制
// 入参: ctx 取消上下文, annotation 原始注解, name 辅助字段名, object 原始对象, cause 辅助错误
// 返回: error 严格模式、缺少有效外观或不可恢复错误
func (p *pdfImporter) recoverAnnotationAuxiliary(ctx context.Context, annotation pdfgo.Annotation, name string, object pdfgo.Object, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.warning == nil || !pdfAuxiliaryError(cause) {
		return cause
	}
	appearance, err := p.reader.ReadAnnotationAppearance(annotation)
	if err != nil {
		return err
	}
	if appearance == nil {
		return cause
	}
	return p.recoverPDFObject(ctx, name, object, cause)
}

// popupAnnotation 单独恢复弹窗的打开状态和父引用，不忽略外观或几何错误
// 入参: ctx 取消上下文, object 原始弹窗对象
// 返回: pdfgo.PopupAnnotation 弹窗信息, error 读取或不可恢复错误
func (p *pdfImporter) popupAnnotation(ctx context.Context, object pdfgo.Object) (pdfgo.PopupAnnotation, error) {
	value, err := p.reader.Resolve(object)
	if err != nil {
		return pdfgo.PopupAnnotation{}, p.recoverPDFObject(ctx, "Annotation.Popup", object, err)
	}
	if value == nil {
		return pdfgo.PopupAnnotation{}, nil
	}
	dict, ok := value.(pdfgo.Dictionary)
	if !ok {
		return pdfgo.PopupAnnotation{}, p.recoverPDFObject(ctx, "Annotation.Popup", object, fmt.Errorf("invalid popup annotation"))
	}
	dict = maps.Clone(dict)
	open, err := p.reader.Resolve(dict["Open"])
	if err == nil && open != nil && open != pdfgo.Boolean(false) && open != pdfgo.Boolean(true) {
		err = fmt.Errorf("invalid popup open state")
	}
	if err != nil {
		if err := p.recoverPDFObject(ctx, "Annotation.Popup.Open", dict["Open"], err); err != nil {
			return pdfgo.PopupAnnotation{}, err
		}
		delete(dict, "Open")
	}
	if object := dict["Parent"]; object != nil {
		parent, reference := object.(pdfgo.Reference)
		value, err := p.reader.Resolve(object)
		if err == nil && value != nil {
			parentDict, ok := value.(pdfgo.Dictionary)
			if !reference || !ok {
				err = fmt.Errorf("invalid popup parent annotation")
			} else {
				subtype, resolveErr := p.reader.Resolve(parentDict["Subtype"])
				err = resolveErr
				if kind, ok := subtype.(pdfgo.Name); err == nil && (!ok || kind == "Popup") {
					err = fmt.Errorf("invalid popup parent subtype")
				}
			}
		} else if err == nil && !reference {
			err = fmt.Errorf("invalid popup parent reference")
		}
		if err != nil {
			if err := p.recoverPDFObject(ctx, "Annotation.Popup.Parent", object, err); err != nil {
				return pdfgo.PopupAnnotation{}, err
			}
			delete(dict, "Parent")
		} else {
			dict["Parent"] = parent
		}
	}
	return p.reader.ReadPopupAnnotation(dict)
}

// annotationOpen 读取文本注解初始打开状态，单独保留无效辅助字段
// 入参: ctx 取消上下文, dict 注解字典
// 返回: pdfgo.Object 打开状态, error 不可恢复错误
func (p *pdfImporter) annotationOpen(ctx context.Context, dict pdfgo.Dictionary) (pdfgo.Object, error) {
	value, err := p.reader.Resolve(dict["Open"])
	if err == nil && value != nil && value != pdfgo.Boolean(false) && value != pdfgo.Boolean(true) {
		err = fmt.Errorf("invalid PDF text annotation open state")
	}
	if err != nil {
		return nil, p.recoverPDFObject(ctx, "Annotation.Open", dict["Open"], err)
	}
	return value, nil
}

// appearanceAnnotation 将PDF静态外观转换为对应类型的OFD注解
// 入参: ctx 取消上下文, page PDF页面, annotation PDF注解, actions 外观区域的动作
// 返回: error 外观或转换错误
func (p *pdfImporter) appearanceAnnotation(ctx context.Context, page *pdfgo.Page, annotation pdfgo.Annotation, actions ...Action) error {
	if annotation.Rect.XMin == annotation.Rect.XMax || annotation.Rect.YMin == annotation.Rect.YMax {
		return p.paintedAnnotation(ctx, page, annotation, nil, actions...)
	}
	if !annotation.IsStandard() {
		flags, err := p.reader.ReadAnnotationFlags(annotation)
		if err != nil {
			return err
		}
		if flags&1 != 0 {
			return p.paintedAnnotation(ctx, page, annotation, nil, actions...)
		}
	}
	if p.warning != nil && annotation.Dictionary["AP"] == nil && annotation.Dictionary["BS"] == nil && annotation.Dictionary["Border"] != nil {
		border, err := p.reader.Resolve(annotation.Dictionary["Border"])
		if err != nil {
			return err
		}
		if array, ok := border.(pdfgo.Array); ok && len(array) == 0 {
			if err := p.preservePDFObject(ctx, "Annotation.Border", annotation.Dictionary["Border"]); err != nil {
				return err
			}
		}
	}
	if annotation.Dictionary["AP"] != nil {
		if _, err := p.reader.ReadAnnotationAppearance(annotation); err != nil {
			if !errors.Is(err, pdfgo.ErrInvalidAnnotationAppearance) {
				return err
			}
			if p.warning == nil {
				return err
			}
			if err := p.preservePDFObject(ctx, "Annotation.Appearance", annotation.Dictionary); err != nil {
				return err
			}
		}
	}
	switch annotation.Subtype {
	case "PrinterMark", "TrapNet", "3D", "RichMedia", "Watermark":
		appearance, err := p.reader.Resolve(annotation.Dictionary["AP"])
		if err != nil {
			return err
		}
		if appearance == nil {
			return p.recoverPDFObject(ctx, "Annotation.Appearance", annotation.Dictionary, &pdfgo.UnsupportedError{Feature: "annotation without static appearance"})
		}
	}
	return p.paintedAnnotation(ctx, page, annotation, nil, actions...)
}

// linkAppearanceEmpty 判断无AP的Link注解是否因边框宽为零或颜色为空而必然产出空外观
// 入参: annotation PDF注解
// 返回: bool 是否可安全跳过外观遍历与合成
func (p *pdfImporter) linkAppearanceEmpty(annotation pdfgo.Annotation) bool {
	if p.warning == nil || annotation.Subtype != "Link" || annotation.Dictionary["OC"] != nil || annotation.Rect.XMin >= annotation.Rect.XMax || annotation.Rect.YMin >= annotation.Rect.YMax {
		return false
	}
	if annotation.Dictionary["AP"] != nil {
		ap, err := p.reader.Resolve(annotation.Dictionary["AP"])
		if err != nil || ap != nil {
			return false
		}
	}
	width := 1.0
	if bsObj := annotation.Dictionary["BS"]; bsObj != nil {
		resolved, err := p.reader.Resolve(bsObj)
		if err != nil {
			return false
		}
		if resolved != nil {
			bs, ok := resolved.(pdfgo.Dictionary)
			if !ok {
				return false
			}
			if bs["W"] != nil {
				w, ok := pdfResolveNumber(p.reader, bs["W"])
				if !ok || w < 0 {
					return false
				}
				width = w
			}
			style := pdfgo.Name("S")
			if bs["S"] != nil {
				sv, err := p.reader.Resolve(bs["S"])
				if err != nil {
					return false
				}
				if sv != nil {
					name, ok := sv.(pdfgo.Name)
					if !ok {
						return false
					}
					style = name
				}
			}
			if style == "D" && bs["D"] != nil {
				dv, err := p.reader.Resolve(bs["D"])
				if err != nil {
					return false
				}
				if dv != nil {
					if _, ok := dv.(pdfgo.Array); !ok {
						return false
					}
				}
			}
		}
	} else if borderObj := annotation.Dictionary["Border"]; borderObj != nil {
		resolved, err := p.reader.Resolve(borderObj)
		if err != nil {
			return false
		}
		if resolved != nil {
			border, ok := resolved.(pdfgo.Array)
			if !ok || len(border) < 3 || len(border) > 4 {
				return false
			}
			rx, ok0 := pdfResolveNumber(p.reader, border[0])
			ry, ok1 := pdfResolveNumber(p.reader, border[1])
			w, ok2 := pdfResolveNumber(p.reader, border[2])
			if !ok0 || !ok1 || !ok2 || rx < 0 || ry < 0 || w < 0 {
				return false
			}
			if len(border) == 4 {
				dv, err := p.reader.Resolve(border[3])
				if err != nil {
					return false
				}
				if _, ok := dv.(pdfgo.Array); !ok {
					return false
				}
			}
			width = w
		}
	}
	hasColor := true
	if cObj := annotation.Dictionary["C"]; cObj != nil {
		resolved, err := p.reader.Resolve(cObj)
		if err != nil {
			return false
		}
		if resolved != nil {
			arr, ok := resolved.(pdfgo.Array)
			if !ok {
				return false
			}
			hasColor = len(arr) != 0
		}
	}
	return width == 0 || !hasColor
}

// paintedAnnotation 复用注解坐标、标志与元数据处理，允许替换静态绘制内容
// 入参: ctx 取消上下文, page PDF页面, annotation PDF注解, paint 绘制回调，空值使用原外观, actions 外观区域的动作
// 返回: error 外观或转换错误
func (p *pdfImporter) paintedAnnotation(ctx context.Context, page *pdfgo.Page, annotation pdfgo.Annotation, paint func(*pdfImporter) error, actions ...Action) error {
	if annotation.Subtype == "Projection" {
		if _, err := p.reader.ReadProjectionAnnotation(annotation); err != nil {
			if p.warning == nil || !pdfAuxiliaryError(err) {
				return err
			}
			if _, err := p.reader.ReadAnnotationAppearance(annotation); err != nil {
				return err
			}
			if err := p.recoverPDFObject(ctx, "Annotation.Projection.ExData", annotation.Dictionary["ExData"], err); err != nil {
				return err
			}
			annotation.Dictionary = maps.Clone(annotation.Dictionary)
			delete(annotation.Dictionary, "ExData")
		}
	}
	clicks, err := p.annotationTriggerActions(ctx, annotation, "CLICK")
	if err != nil {
		return err
	}
	for _, key := range []pdfgo.Name{"OC", "A"} {
		if annotation.Subtype == "Widget" && key == "A" {
			continue
		}
		if key == "A" && (annotation.Subtype == "Link" || annotation.Subtype == "Movie") {
			continue
		}
		value, err := p.reader.Resolve(annotation.Dictionary[key])
		if value != nil || err != nil {
			if err == nil {
				err = &pdfgo.UnsupportedError{Feature: fmt.Sprintf("annotation field %q", key)}
			}
			if err := p.recoverPDFObject(ctx, "Annotation."+string(key), annotation.Dictionary[key], err); err != nil {
				return err
			}
		}
	}
	remark, err := p.reader.ReadAnnotationText(ctx, annotation, "Contents")
	if err != nil {
		return err
	}
	if annotation.Subtype == "FreeText" || annotation.Subtype == "Line" {
		annotation.Dictionary = maps.Clone(annotation.Dictionary)
		annotation.Dictionary["Contents"] = pdfgo.String("\xef\xbb\xbf" + remark)
	}
	flags, err := p.reader.ReadAnnotationFlags(annotation)
	if err != nil {
		return err
	}
	if flags&64 != 0 && annotation.Subtype != "Widget" {
		actions, clicks = nil, nil
	}
	invisible := flags&1 != 0 && !annotation.IsStandard()
	if flags&256 != 0 {
		if err := p.recoverPDFObject(ctx, "Annotation.F", annotation.Dictionary["F"], &pdfgo.UnsupportedError{Feature: "annotation ToggleNoView flag"}); err != nil {
			return err
		}
	}
	box := pdfBounds([]pdfgo.Point{
		p.matrix.Apply(pdfgo.Point{X: annotation.Rect.XMin, Y: annotation.Rect.YMin}),
		p.matrix.Apply(pdfgo.Point{X: annotation.Rect.XMax, Y: annotation.Rect.YMin}),
		p.matrix.Apply(pdfgo.Point{X: annotation.Rect.XMax, Y: annotation.Rect.YMax}),
		p.matrix.Apply(pdfgo.Point{X: annotation.Rect.XMin, Y: annotation.Rect.YMax}),
	})
	if len(clicks) != 0 && annotation.Subtype == "Link" {
		region, err := p.linkRegion(annotation, box)
		if err != nil {
			if err := p.recoverPDFObject(ctx, "Annotation.QuadPoints", annotation.Dictionary["QuadPoints"], err); err != nil {
				return err
			}
		}
		for i := range clicks {
			clicks[i].Region = region
		}
	}
	actions = append(actions, clicks...)
	playback, err := p.annotationMovieBounds(actions, box, int64(flags))
	if err != nil {
		return err
	}
	source := box
	if playback != source {
		x, y := math.Min(source.X, playback.X), math.Min(source.Y, playback.Y)
		box = Box{X: x, Y: y, W: math.Max(source.X+source.W, playback.X+playback.W) - x, H: math.Max(source.Y+source.H, playback.Y+playback.H) - y}
	}
	skipAppearance := paint == nil && p.linkAppearanceEmpty(annotation)
	var preRendered *pdfPreRenderedWidget
	if paint == nil && !skipAppearance && p.preRenderChainValid && p.currentAnnotIndex >= 0 && len(p.preRenderedWidgets) != 0 {
		if pw, ok := p.preRenderedWidgets[p.currentAnnotIndex]; ok && pw.annotRef == annotation.Reference && pw.sourceBox == source && playback == source && pw.hasActions == (len(actions) != 0) {
			preRendered = &pw
			box = pw.box
		} else if flags&(2|32) == 0 && !invisible {
			p.preRenderChainValid = false
		}
	}
	var nodes []pdfCompositeNode
	var collectErr error
	var objects []GraphicObject
	var stamp pdfImporter
	paintFailed := false
	if preRendered != nil {
		objects = preRendered.objects
	} else {
		if paint == nil && !skipAppearance {
			nodes, collectErr = p.collectCompositeNodes(func(visitor pdfgo.Visitor) error {
				return p.reader.WalkAnnotationAppearance(ctx, page, annotation, visitor)
			}, annotation.Subtype == "Widget")
			if collectErr == nil {
				if appearanceBox, ok := pdfAnnotationAppearanceBox(p.matrix, nodes); ok {
					if len(actions) == 0 {
						box = appearanceBox
					} else {
						x, y := math.Min(box.X, appearanceBox.X), math.Min(box.Y, appearanceBox.Y)
						box = Box{X: x, Y: y, W: math.Max(box.X+box.W, appearanceBox.X+appearanceBox.W) - x, H: math.Max(box.Y+box.H, appearanceBox.Y+appearanceBox.H) - y}
					}
				}
			}
		}
		stamp = *p
		stamp.matrix = (pdfgo.Matrix{1, 0, 0, 1, -box.X, -box.Y}).Mul(p.matrix)
		stamp.patternOffset = pdfgo.Point{X: p.patternOffset.X + box.X, Y: p.patternOffset.Y + box.Y}
		stamp.localCoords = true
		stamp.objects = nil
		stamp.recentTexts = nil
		stamp.report = ImportReport{}
		stamp.resetWarnings()
		stamp.collectAnnotations = false
		stamp.preparedAnnotations = nil
		stamp.preRenderedWidgets = nil
		stamp.preRenderChainValid = false
		stamp.currentAnnotIndex = -1
		stamp.compositeCache = p.compositingCache().forAnnotation()
		stamp.compositeNodes = p.compositeNodes[:len(p.compositeNodes):len(p.compositeNodes)]
		if !skipAppearance {
			stamp.clipTexts = make(map[*pdfgo.TextClip]pdfClipTextEntry)
		}
		stamp.pageWidth, stamp.pageHeight = box.W, box.H
		defer func() {
			if stamp.references != nil && stamp.references != p.references {
				if p.references == nil {
					p.references = stamp.references
				} else {
					stamp.references.Close()
				}
			}
			p.usedReferences = p.usedReferences || stamp.usedReferences
		}()
		if paint != nil {
			if err := paint(&stamp); err != nil {
				if err := p.recoverAnnotationObject(ctx, "Annotation.Appearance", annotation.Dictionary, err); err != nil {
					return err
				}
				paintFailed = true
			}
		} else if !skipAppearance {
			err := collectErr
			if err == nil {
				err = stamp.compositeObjects(nodes)
			}
			if err != nil {
				if err := p.recoverAnnotationObject(ctx, "Annotation.Appearance", annotation.Dictionary, err); err != nil {
					return err
				}
				paintFailed = true
			}
		}
		if paintFailed {
			if len(actions) == 0 {
				return nil
			}
			stamp.objects = nil
		}
		objects, err = stamp.objects.data(ctx)
		if err != nil {
			return err
		}
	}
	converted := Annotation{Type: pdfAnnotationType(annotation.Subtype), Subtype: string(annotation.Subtype), Remark: remark, Appearance: &Appearance{Boundary: pdfBoundary(box), Objects: objects}}
	if annotation.Subtype == "Projection" {
		projection, err := p.reader.ReadProjectionAnnotation(annotation)
		if err != nil {
			return err
		}
		converted.Parameters = &AnnotationParameters{Parameter: []AnnotationParameter{{Name: "PDF.Projection.Runtime", Value: "unavailable"}}}
		if projection.Measurement != nil {
			data, err := json.Marshal(projection.Measurement)
			if err != nil {
				return err
			}
			converted.Parameters.Parameter = append(converted.Parameters.Parameter, AnnotationParameter{Name: "PDF.Projection.Measurement", Value: string(data)})
		}
		p.warning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PDF projection annotation metadata and static appearance retained; runtime rendering not transferred"})
	}
	if annotation.Subtype == "Redact" {
		converted.Parameters = &AnnotationParameters{Parameter: []AnnotationParameter{{Name: "PDF.Redact.Pending", Value: "true"}}}
	}
	if annotation.Subtype == "Text" {
		value, err := p.annotationOpen(ctx, annotation.Dictionary)
		if err != nil {
			return err
		}
		converted.Parameters = &AnnotationParameters{Parameter: []AnnotationParameter{{Name: "PDF.Text.Open", Value: strconv.FormatBool(value == pdfgo.Boolean(true))}}}
	}
	popupObject := annotation.Dictionary["Popup"]
	if annotation.Subtype == "Popup" {
		popupObject = annotation.Dictionary
	}
	if popupObject != nil {
		popup, err := p.popupAnnotation(ctx, popupObject)
		if err != nil {
			return err
		}
		if converted.Parameters == nil {
			converted.Parameters = &AnnotationParameters{}
		}
		converted.Parameters.Parameter = append(converted.Parameters.Parameter, []AnnotationParameter{
			{Name: "PDF.Popup.Open", Value: strconv.FormatBool(popup.Open)},
			{Name: "PDF.Popup.Rect", Value: pdfNumbers(popup.Rect.XMin, popup.Rect.YMin, popup.Rect.XMax, popup.Rect.YMax)},
		}...)
	}
	if annotation.Subtype != "Popup" {
		if converted.Parameters == nil {
			converted.Parameters = &AnnotationParameters{}
		}
		converted.Parameters.Parameter = append(converted.Parameters.Parameter, AnnotationParameter{Name: "PDF.Printable", Value: strconv.FormatBool(flags&4 != 0 && flags&2 == 0 && !invisible)})
	}
	if len(actions) != 0 {
		region, err := NewShape(ShapeRectangle, Box{X: playback.X - box.X, Y: playback.Y - box.Y, W: playback.W, H: playback.H})
		if err != nil {
			return err
		}
		no := false
		if playback != source {
			region.CTM = pdfNumbers(1, 0, 0, 1, source.X-playback.X, source.Y-playback.Y)
			for i := range actions {
				if actions[i].Region == nil {
					actions[i].Region = &Region{Area: []RegionArea{{Start: "0 0", Command: []RegionCommand{
						{Type: "Line", Point1: pdfNumbers(source.W, 0)},
						{Type: "Line", Point1: pdfNumbers(source.W, source.H)},
						{Type: "Line", Point1: pdfNumbers(0, source.H)}, {Type: "Close"},
					}}}}
				}
			}
		}
		region.Fill, region.Stroke, region.Actions = &no, &no, actions
		converted.Appearance.Objects = append(converted.Appearance.Objects, GraphicObject{Type: "PathObject", PathObject: &region})
	}
	if flags&(2|32) != 0 || invisible {
		visible := false
		converted.Visible = &visible
	}
	converted.NoZoom = flags&8 != 0 || annotation.Subtype == "Text"
	converted.NoRotate = flags&16 != 0 || annotation.Subtype == "Text"
	converted.Creator, err = p.reader.ReadAnnotationText(ctx, annotation, "T")
	if err != nil {
		return err
	}
	modified, err := p.reader.ReadAnnotationText(ctx, annotation, "M")
	if err != nil {
		return err
	}
	if modified != "" {
		if date, err := pdfgo.ParseDate(modified); err == nil && date.Year() > 0 {
			converted.LastModDate = date.Format("2006-01-02")
		}
		if converted.Parameters == nil {
			converted.Parameters = &AnnotationParameters{}
		}
		converted.Parameters.Parameter = append(converted.Parameters.Parameter, AnnotationParameter{Name: "PDF.M", Value: modified})
	}
	if p.collectAnnotations {
		var contentBindings []pdfStructureBinding
		if p.structureBindings != nil {
			if preRendered != nil {
				contentBindings = preRendered.contentBindings
			} else {
				contentBindings, err = stamp.objects.structureBindings(ctx)
				if err != nil {
					return err
				}
			}
		}
		hasStructParent := p.structureBindings != nil && annotation.Reference != (pdfgo.Reference{}) && annotation.Dictionary["StructParent"] != nil
		p.preparedAnnotations = append(p.preparedAnnotations, pdfPreparedAnnotation{
			annotation:      converted,
			contentBindings: contentBindings,
			annotRef:        annotation.Reference,
			hasStructParent: hasStructParent,
		})
	} else {
		targetIdx := p.targetEditorPage()
		if targetIdx < 0 {
			return nil
		}
		_, objectIDs, data, err := p.editor.prepareAnnotationWithIDs(targetIdx, converted)
		if err != nil {
			return fmt.Errorf("PDF annotation: %w", err)
		}
		var binding pdfStructureObjectBinding
		if p.structureBindings != nil {
			if preRendered != nil {
				binding.content = preRendered.contentBindings
			} else {
				binding.content, err = stamp.objects.structureBindings(ctx)
				if err != nil {
					return err
				}
			}
			if annotation.Reference != (pdfgo.Reference{}) && annotation.Dictionary["StructParent"] != nil {
				binding.source = pdfStructureObject{reader: p.reader, page: page.Reference, object: annotation.Reference}
			}
		}
		if binding.source.object != (pdfgo.Reference{}) || len(binding.content) != 0 {
			binding.ids = objectIDs
			p.annotationBindings = append(p.annotationBindings, binding)
		}
		p.annotationData = append(p.annotationData, bytes.TrimPrefix(data, []byte(xml.Header))...)
	}
	if preRendered != nil {
		p.report.Pages += preRendered.report.Pages
		p.report.TextObjects += preRendered.report.TextObjects
		p.report.PathObjects += preRendered.report.PathObjects
		p.report.ImageObjects += preRendered.report.ImageObjects
		p.report.Links += preRendered.report.Links
		for _, entry := range preRendered.warnings {
			p.addWarningCount(entry.diagnostic, entry.count)
		}
		p.rasterWarned = p.rasterWarned || preRendered.rasterWarned
		if flags&(2|32) == 0 && !invisible {
			p.transferBackdrop = preRendered.transferBackdrop
		}
	} else if !paintFailed {
		p.mergeAnnotationStamp(&stamp)
		if flags&(2|32) == 0 && !invisible {
			p.compositeNodes = stamp.compositeNodes
			p.transferBackdrop = stamp.transferBackdrop
			p.compositeBackdropLoaded = stamp.compositeBackdropLoaded
			p.compositeBackdropNodes = stamp.compositeBackdropNodes
		} else if !p.compositeBackdropLoaded && stamp.compositeBackdropLoaded {
			p.compositeBackdropLoaded = true
			p.compositeBackdropNodes = stamp.compositeBackdropNodes
			if len(stamp.compositeBackdropNodes) != 0 {
				combined := make([]pdfCompositeNode, 0, len(stamp.compositeBackdropNodes)+len(p.compositeNodes))
				combined = append(combined, stamp.compositeBackdropNodes...)
				combined = append(combined, p.compositeNodes...)
				p.compositeNodes = combined
			}
		}
	}
	if len(actions) != 0 && annotation.Subtype == "Link" || len(clicks) != 0 {
		p.report.Links++
	}
	return nil
}

// preRenderPageWidgets 在工作Goroutine顺序预渲染混合批注页内的独立表单控件外观，消除主线程串行瓶颈
// 入参: ctx 工作上下文, page 绑定阅读器的页面, annotations 页内全部注解
// 返回: map[int]pdfPreRenderedWidget 按注解索引保存的预渲染结果, bool 是否触发不可并发副作用需回退整页串行
func (p *pdfImporter) preRenderPageWidgets(ctx context.Context, page *pdfgo.Page, annotations []pdfgo.Annotation) (map[int]pdfPreRenderedWidget, bool) {
	if len(annotations) == 0 || p.editor.source != nil {
		return nil, false
	}
	markups, err := p.reader.ReadThreeDMarkups(ctx, annotations)
	if err != nil || len(markups) != 0 {
		return nil, false
	}
	for _, annot := range annotations {
		if annot.Subtype == "Popup" {
			return nil, false
		}
	}
	p.compositeBackdropLoaded = true
	var result map[int]pdfPreRenderedWidget
	for i, annot := range annotations {
		if ctx.Err() != nil {
			break
		}
		if annot.Subtype == "Link" {
			if p.linkAppearanceEmpty(annot) {
				continue
			}
			break
		}
		if annot.Subtype != "Widget" {
			break
		}
		if annot.Rect.XMin >= annot.Rect.XMax || annot.Rect.YMin >= annot.Rect.YMax || annot.Dictionary["OC"] != nil {
			break
		}
		field, err := p.reader.ReadField(annot)
		if err != nil || field["FT"] == pdfgo.Name("Sig") || field["OC"] != nil || field["AA"] != nil || annot.Dictionary["AA"] != nil {
			break
		}
		annot.Dictionary = field
		flags, err := p.reader.ReadAnnotationFlags(annot)
		if err != nil {
			break
		}
		if flags&(2|32) != 0 {
			continue
		}
		if annot.Dictionary["AP"] != nil {
			if _, err := p.reader.ReadAnnotationAppearance(annot); err != nil {
				break
			}
		}
		sourceBox := pdfBounds([]pdfgo.Point{
			p.matrix.Apply(pdfgo.Point{X: annot.Rect.XMin, Y: annot.Rect.YMin}),
			p.matrix.Apply(pdfgo.Point{X: annot.Rect.XMax, Y: annot.Rect.YMin}),
			p.matrix.Apply(pdfgo.Point{X: annot.Rect.XMax, Y: annot.Rect.YMax}),
			p.matrix.Apply(pdfgo.Point{X: annot.Rect.XMin, Y: annot.Rect.YMax}),
		})
		nodes, err := p.collectCompositeNodes(func(visitor pdfgo.Visitor) error {
			return p.reader.WalkAnnotationAppearance(ctx, page, annot, visitor)
		}, true)
		if err != nil {
			break
		}
		box := sourceBox
		if appearanceBox, ok := pdfAnnotationAppearanceBox(p.matrix, nodes); ok {
			box = appearanceBox
		}
		stamp := *p
		stamp.matrix = (pdfgo.Matrix{1, 0, 0, 1, -box.X, -box.Y}).Mul(p.matrix)
		stamp.patternOffset = pdfgo.Point{X: p.patternOffset.X + box.X, Y: p.patternOffset.Y + box.Y}
		stamp.localCoords = true
		stamp.objects = nil
		stamp.recentTexts = nil
		stamp.report = ImportReport{}
		stamp.resetWarnings()
		stamp.collectAnnotations = false
		stamp.preparedAnnotations = nil
		stamp.preRenderedWidgets = nil
		stamp.preRenderChainValid = false
		stamp.currentAnnotIndex = -1
		stamp.compositeCache = p.compositingCache().forAnnotation()
		stamp.compositeNodes = p.compositeNodes[:len(p.compositeNodes):len(p.compositeNodes)]
		stamp.clipTexts = make(map[*pdfgo.TextClip]pdfClipTextEntry)
		stamp.pageWidth, stamp.pageHeight = box.W, box.H
		err = stamp.compositeObjects(nodes)
		if stamp.references != nil {
			stamp.references.Close()
			stamp.references = nil
			return nil, true
		}
		if p.editor.source != nil || stamp.usedReferences {
			return nil, true
		}
		if err != nil {
			break
		}
		objects, err := stamp.objects.data(ctx)
		if err != nil {
			break
		}
		var contentBindings []pdfStructureBinding
		if p.structureBindings != nil {
			contentBindings, err = stamp.objects.structureBindings(ctx)
			if err != nil {
				break
			}
		}
		p.compositeNodes = stamp.compositeNodes
		p.transferBackdrop = stamp.transferBackdrop
		if result == nil {
			result = make(map[int]pdfPreRenderedWidget)
		}
		result[i] = pdfPreRenderedWidget{
			annotRef:         annot.Reference,
			sourceBox:        sourceBox,
			box:              box,
			hasActions:       false,
			objects:          objects,
			contentBindings:  contentBindings,
			report:           stamp.report,
			warnings:         stamp.warningEntries(),
			rasterWarned:     stamp.rasterWarned,
			transferBackdrop: stamp.transferBackdrop,
		}
	}
	return result, false
}

// commitAnnotations 提交注解后登记最终外观标识，失败时保留待提交状态
// 返回: error 注解提交错误
func (p *pdfImporter) commitAnnotations() error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	if len(p.annotationData) == 0 {
		return nil
	}
	targetIdx := p.targetEditorPage()
	if targetIdx < 0 {
		p.annotationData, p.annotationBindings = nil, nil
		return nil
	}
	if err := p.editor.appendAnnotations(targetIdx, p.annotationData, true); err != nil {
		return err
	}
	for _, binding := range p.annotationBindings {
		pageID := p.editor.pages[targetIdx].ID
		p.recordCommittedAnnotObjects(pageID, binding.ids)
		if binding.source.object != (pdfgo.Reference{}) {
			if p.structureBindings.objects == nil {
				p.structureBindings.objects = make(map[pdfStructureObject][]StructureReference)
			}
			p.structureBindings.objects[binding.source] = append(p.structureBindings.objects[binding.source], StructureReference{PageID: pageID, ObjectIDs: binding.ids})
		}
		for _, content := range binding.content {
			ref := p.structureBindings.reference(pageID, content.sequence)
			ref.ObjectIDs = append(ref.ObjectIDs, binding.ids[content.start:content.end]...)
		}
	}
	p.annotationData, p.annotationBindings = nil, nil
	return nil
}

// formWidget 将表单当前外观转换为注解并报告交互语义差异
// 入参: ctx 取消上下文, page PDF页面, annotation 表单控件, strict 严格检查开关
// 返回: error 外观或转换错误
func (p *pdfImporter) formWidget(ctx context.Context, page *pdfgo.Page, annotation pdfgo.Annotation, strict bool) error {
	if strict {
		return &pdfgo.UnsupportedError{Feature: "interactive PDF form conversion"}
	}
	flags, err := p.reader.ReadAnnotationFlags(annotation)
	if err != nil {
		return err
	}
	if flags&(2|32) != 0 {
		p.addWarning(pdfgo.Diagnostic{Page: p.page + 1, Message: "hidden PDF form field not transferred"})
		return nil
	}
	if oc := annotation.Dictionary["OC"]; oc != nil {
		optional, err := p.reader.Resolve(oc)
		if err != nil {
			if err := p.recoverPDFObject(ctx, "Annotation.OC", oc, err); err != nil {
				return err
			}
			annotation.Dictionary = maps.Clone(annotation.Dictionary)
			delete(annotation.Dictionary, "OC")
		} else if optional != nil {
			return &pdfgo.UnsupportedError{Feature: "widget viewing behavior"}
		}
	}
	if err := p.appearanceAnnotation(ctx, page, annotation); err != nil {
		return err
	}
	p.addWarning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PDF form field appearance imported; interactive behavior not transferred"})
	return nil
}

// signatureWidget 转换可见签名外观，不将PDF签名误写成OFD签名
// 入参: ctx 取消上下文, page PDF页面, annotation 签名控件, strict 严格检查开关
// 返回: error 外观或转换错误
func (p *pdfImporter) signatureWidget(ctx context.Context, page *pdfgo.Page, annotation pdfgo.Annotation, strict bool) error {
	if strict {
		return &pdfgo.UnsupportedError{Feature: "PDF digital signature conversion"}
	}
	flags, err := p.reader.ReadAnnotationFlags(annotation)
	if err != nil {
		return err
	}
	if flags&(2|32) != 0 {
		p.addWarning(pdfgo.Diagnostic{Page: p.page + 1, Message: "hidden PDF signature not transferred"})
		return nil
	}
	if err := p.appearanceAnnotation(ctx, page, annotation); err != nil {
		return err
	}
	p.addWarning(pdfgo.Diagnostic{Page: p.page + 1, Message: "PDF signature appearance imported; digital signature not transferred"})
	return nil
}

// mergeAnnotationStamp 将注解局部值拷贝期间产生的统计、告警及惰性缓存状态回写到主导入器
// 入参: stamp 注解绘制使用的局部导入器
func (p *pdfImporter) mergeAnnotationStamp(stamp *pdfImporter) {
	p.report.Pages += stamp.report.Pages
	p.report.TextObjects += stamp.report.TextObjects
	p.report.PathObjects += stamp.report.PathObjects
	p.report.ImageObjects += stamp.report.ImageObjects
	p.report.Links += stamp.report.Links
	for _, entry := range stamp.warningEntries() {
		p.addWarningCount(entry.diagnostic, entry.count)
	}
	p.rasterWarned = p.rasterWarned || stamp.rasterWarned
	if p.cmykSpace == "" {
		p.cmykSpace = stamp.cmykSpace
	}
	if p.rgbSpace == "" {
		p.rgbSpace = stamp.rgbSpace
	}
	if p.fontPrograms == nil {
		p.fontPrograms = stamp.fontPrograms
	}
	if p.symbolFonts == nil {
		p.symbolFonts = stamp.symbolFonts
	}
	if p.externalFonts == nil {
		p.externalFonts = stamp.externalFonts
	}
	if p.compositeCache != nil && stamp.compositeCache != nil {
		if p.compositeCache.linearMeshes == nil {
			p.compositeCache.linearMeshes = stamp.compositeCache.linearMeshes
		}
		p.compositeCache.transfers = stamp.compositeCache.transfers
	}
	if p.fontWarnings == nil {
		p.fontWarnings = stamp.fontWarnings
	}
	if p.textOrigins == nil {
		p.textOrigins = stamp.textOrigins
	}
	if p.clipPaths == nil {
		p.clipPaths = stamp.clipPaths
	}
	if p.iccSpaces == nil {
		p.iccSpaces = stamp.iccSpaces
	}
	if p.formResources == nil {
		p.formResources = stamp.formResources
	}
	if p.validation == nil {
		p.validation = stamp.validation
	}
	if p.imageIDs == nil {
		p.imageIDs = stamp.imageIDs
	}
	if p.imageContents == nil {
		p.imageContents = stamp.imageContents
	}
	if p.attachmentIDs == nil {
		p.attachmentIDs = stamp.attachmentIDs
	}
	if p.modelAttachments == nil {
		p.modelAttachments = stamp.modelAttachments
	}
	if p.mediaResources == nil {
		p.mediaResources = stamp.mediaResources
	}
	if p.mediaInstances == nil {
		p.mediaInstances = stamp.mediaInstances
	}
	if p.movieBounds == nil {
		p.movieBounds = stamp.movieBounds
	}
	if p.renditions == nil {
		p.renditions = stamp.renditions
	}
	if p.maskClips == nil {
		p.maskClips = stamp.maskClips
	}
	if p.patternCells == nil {
		p.patternCells = stamp.patternCells
	}
	if p.patternOrigins == nil {
		p.patternOrigins = stamp.patternOrigins
	}
	if p.references == nil {
		p.references = stamp.references
	}
	p.usedReferences = p.usedReferences || stamp.usedReferences
	if p.halftoneWarnings == nil {
		p.halftoneWarnings = stamp.halftoneWarnings
	}
	if p.isolatedGroupImages == nil {
		p.isolatedGroupImages = stamp.isolatedGroupImages
	}
	if len(stamp.formRecords) != 0 {
		if p.formRecords == nil {
			p.formRecords = stamp.formRecords
		} else {
			maps.Copy(p.formRecords, stamp.formRecords)
		}
	}
}

// ResolveFont 沿用字体匹配，只在实际绘制缺少字体数据时中止度量
// 入参: renderer 度量渲染器, id 字体标识, exact 是否禁止无关回退
// 返回: ResolvedFont 字体资源, error 解析或缺失错误
func (b pdfDestinationFontBackend) ResolveFont(renderer *Renderer, id string, exact bool) (ResolvedFont, error) {
	font, err := b.FontBackend.ResolveFont(renderer, id, exact)
	if err == nil && len(font.Data) == 0 {
		err = fmt.Errorf("PDF destination font %q unavailable", id)
	}
	return font, err
}

// documentOpenActions 转换文档初始目标与打开动作，不执行脚本或打开资源
// 入参: ctx 取消上下文
// 返回: error 动作、编码或取消错误
func (p *pdfImporter) documentOpenActions(ctx context.Context) error {
	raw, err := p.pdfCatalogObject("OpenAction")
	if err != nil {
		return err
	}
	opened, err := p.reader.ReadOpenAction(ctx)
	if err != nil {
		if err := p.recoverPDFObject(ctx, "OpenAction", raw, err); err != nil {
			return err
		}
	}
	var object pdfgo.Object
	if opened.Action != nil {
		object = opened.Entry()
	}
	if dest := opened.Destination; dest != nil {
		array := append(pdfgo.Array{dest.Page, dest.Mode}, dest.Parameters...)
		object = pdfgo.Dictionary{"S": pdfgo.Name("GoTo"), "D": array}
	}
	currentPage := 0
	actions, err := p.eventActions(ctx, object, "DO", pdfgo.Annotation{}, &currentPage, raw)
	if err != nil {
		return err
	}
	if err := p.editor.SetDocumentActions(actions); err != nil {
		return err
	}
	triggers, err := p.reader.ReadDocumentTriggers(ctx)
	if err != nil {
		object, readErr := p.pdfCatalogObject("AA")
		if readErr != nil {
			return readErr
		}
		return p.recoverPDFObject(ctx, "Document.AA", object, err)
	}
	for _, trigger := range triggers {
		if _, err := p.reader.ReadJavaScriptAction(ctx, trigger.Action); err != nil {
			if err := p.recoverPDFObject(ctx, "Document.AA."+string(trigger.Event), trigger.Action, err); err != nil {
				return err
			}
			continue
		}
		if err := p.unmappedTrigger(ctx, "document", trigger); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// pageOpenActions 将页面打开动作放在注解打开动作之前，关闭事件不改为打开事件
// 入参: ctx 取消上下文, page PDF页面
// 返回: error 事件、动作或取消错误
func (p *pdfImporter) pageOpenActions(ctx context.Context, page *pdfgo.Page) error {
	p.pageActionPage = p.page
	triggers, err := p.reader.ReadPageTriggers(ctx, page)
	if err != nil {
		return p.recoverPDFObject(ctx, "Page.AA", page.Dictionary["AA"], err)
	}
	for _, trigger := range triggers {
		if trigger.Event != "O" {
			if err := p.unmappedTrigger(ctx, "page", trigger); err != nil {
				return err
			}
			continue
		}
		actions, err := p.eventActions(ctx, trigger.Entry(), "PO", pdfgo.Annotation{}, &p.pageActionPage, trigger.Action)
		if err != nil {
			return err
		}
		if err := p.editor.SetPageActions(p.page, actions); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// eventActions 按原顺序转换动作链，保留事件类型与链内跳转页状态
// 入参: ctx 取消上下文, object 动作对象, event OFD事件, source 触发注解，零值表示非图元动作, currentPage 当前页面, original 可选原始来源
// 返回: []Action 转换动作, error 动作或取消错误
func (p *pdfImporter) eventActions(ctx context.Context, object pdfgo.Object, event string, source pdfgo.Annotation, currentPage *int, original ...pdfgo.Object) ([]Action, error) {
	raw := object
	if len(original) != 0 {
		raw = original[0]
	}
	retained, warned := false, false
	warning := p.warning
	if warning != nil {
		p.warning = func(diagnostic pdfgo.Diagnostic) {
			warned = true
			warning(diagnostic)
		}
		defer func() { p.warning = warning }()
	}
	retain := func(cause error) error {
		if cause != nil && (p.warning == nil || !pdfAuxiliaryError(cause)) {
			return cause
		}
		if retained {
			if cause != nil {
				p.warning(pdfgo.Diagnostic{Message: "PDF Action." + event + " retained as metadata: " + cause.Error()})
			}
			return ctx.Err()
		}
		var err error
		if cause != nil {
			err = p.recoverPDFObject(ctx, "Action."+event, raw, cause)
		} else if p.warning != nil {
			err = p.preservePDFObject(ctx, "Action."+event, raw)
		}
		retained = err == nil
		return err
	}
	var actions []Action
	var conversionErr error
	err := p.reader.WalkActions(ctx, object, func(info pdfgo.ActionInfo) error {
		annotation := source
		annotation.Dictionary = pdfgo.Dictionary{"A": info.Dictionary}
		warned = false
		p.prunedAction = false
		warnings := p.warningTotal
		converted, err := p.convertLinkActions(annotation, p.warning == nil, currentPage)
		if err != nil {
			conversionErr = retain(err)
			*currentPage = -1
			return conversionErr
		}
		if p.warning != nil && ((converted == nil && !p.prunedAction) || warned || p.warningTotal != warnings) {
			if err := retain(nil); err != nil {
				conversionErr = err
				return err
			}
		}
		for _, action := range converted {
			action.Event = event
			actions = append(actions, action)
		}
		return nil
	})
	if conversionErr != nil {
		return nil, conversionErr
	}
	if err != nil {
		if err := retain(err); err != nil {
			return nil, err
		}
		*currentPage = -1
	}
	return actions, ctx.Err()
}

// unmappedTrigger 校验无法映射的事件链，按导入策略报告而不改变触发条件
// 入参: ctx 取消上下文, owner 事件归属, trigger PDF事件
// 返回: error 动作链、取消或严格模式错误
func (p *pdfImporter) unmappedTrigger(ctx context.Context, owner string, trigger pdfgo.ActionTrigger) error {
	if err := p.reader.WalkActions(ctx, trigger.Entry(), func(pdfgo.ActionInfo) error { return nil }); err != nil {
		return p.recoverPDFObject(ctx, owner+".AA."+string(trigger.Event), trigger.Action, err)
	}
	feature := owner + " trigger " + string(trigger.Event)
	return p.recoverPDFObject(ctx, owner+".AA."+string(trigger.Event), trigger.Action, &pdfgo.UnsupportedError{Feature: feature})
}

// annotationTriggerActions 按事件转换注解动作，页面打开动作独立于注解外观
// 入参: ctx 取消上下文, annotation PDF注解, event OFD事件
// 返回: []Action 动作序列, error 事件、动作或取消错误
func (p *pdfImporter) annotationTriggerActions(ctx context.Context, annotation pdfgo.Annotation, event string) ([]Action, error) {
	if annotation.Subtype == "Widget" && event == "CLICK" {
		return nil, ctx.Err()
	}
	triggers, err := p.reader.ReadAnnotationTriggers(ctx, annotation)
	if err != nil {
		return nil, p.recoverPDFObject(ctx, "Annotation.AA", annotation.Dictionary["AA"], err)
	}
	if len(triggers) == 0 {
		return nil, ctx.Err()
	}
	flags, err := p.reader.ReadAnnotationFlags(annotation)
	if err != nil {
		return nil, err
	}
	var converted []Action
	for _, trigger := range triggers {
		if trigger.Event == "PC" || trigger.Event == "PV" || trigger.Event == "PI" {
			if event == "PO" {
				if err := p.unmappedTrigger(ctx, "annotation", trigger); err != nil {
					return nil, err
				}
			}
			continue
		}
		if (trigger.Event == "PO") != (event == "PO") {
			continue
		}
		if flags&64 != 0 && (trigger.Event == "E" || trigger.Event == "X" || trigger.Event == "D" || trigger.Event == "U") {
			continue
		}
		switch trigger.Event {
		case "U", "PO":
		default:
			if err := p.unmappedTrigger(ctx, "annotation", trigger); err != nil {
				return nil, err
			}
			continue
		}
		currentPage := p.page
		if event == "PO" {
			currentPage = p.pageActionPage
		}
		var source pdfgo.Annotation
		if event == "CLICK" {
			source = annotation
		}
		actions, err := p.eventActions(ctx, trigger.Entry(), event, source, &currentPage, trigger.Action)
		if err != nil {
			return nil, err
		}
		converted = append(converted, actions...)
		if event == "PO" {
			p.pageActionPage = currentPage
		}
	}
	if event == "PO" && len(converted) != 0 && (p.page < 0 || p.page >= len(p.editor.pages)) {
		return nil, fmt.Errorf("invalid annotation trigger page")
	}
	return converted, ctx.Err()
}

// destinationBounds 度量目标页内容并缓存页面内范围，不包含注解或像素取整
// 入参: page PDF目标页
// 返回: Box OFD内容范围, error 度量错误
func (p *pdfImporter) destinationBounds(page *pdfgo.Page) (Box, error) {
	if err := p.ctx.Err(); err != nil {
		return Box{}, err
	}
	if box, ok := p.destinationBoxes[page.Reference]; ok {
		return box, nil
	}
	if index, ok := p.pageIndexes[page.Reference]; ok {
		previous := p.page
		p.page = index
		defer func() { p.page = previous }()
	}
	matrix, width, height := codecpdf.PageMatrix(page)
	editor := NewEditor()
	defer editor.Close()
	editor.SetRuntime(p.runtime)
	editor.SetRenderBackends(p.editor.Backends())
	editor.SetFontDirs(p.editor.fontDirs...)
	editor.SetFontFS(p.editor.fontFS...)
	editor.fontSourcesCache = p.renderer.fontSourcesCache
	editor.validatedPaths = p.editor.pathValidationCache()
	if _, err := editor.AddPage(width, height); err != nil {
		return Box{}, err
	}
	local := pdfImporter{
		runtime: p.runtime,
		ctx:     p.ctx, reader: p.reader, editor: editor, renderer: p.renderer,
		warning: p.warning,
		matrix:  matrix, pageBox: page.CropBox, pageWidth: width, pageHeight: height,
		rasterDPI: p.rasterDPI, fontIDs: make(map[*pdfgo.Font]string),
		resolveFile: p.resolveFile, resolveReference: p.resolveReference,
		references:       &codecpdf.ReferenceCache{MaxStreamBytes: p.runtime.pdfMaxStreamBytes()},
		halftoneWarnings: make(map[*pdfgo.Halftone]bool),
	}
	defer local.references.Close()
	if err := local.compositePage(nil, func(visitor pdfgo.Visitor) error {
		return p.reader.WalkPage(p.ctx, page, visitor)
	}); err != nil {
		return Box{}, fmt.Errorf("PDF destination content: %w", err)
	}
	if err := local.commitObjects(); err != nil {
		return Box{}, err
	}
	reader, err := local.temporaryReader()
	if err != nil {
		return Box{}, err
	}
	defer reader.Close()
	renderer := p.renderer.syncChildRenderer(reader)
	renderer.transparentBackground = true
	renderer.renderAnnotations = false
	if renderer.backends.Fonts != nil {
		renderer.backends.Fonts = pdfDestinationFontBackend{renderer.backends.Fonts}
	}
	scene, err := renderer.CompilePageContext(p.ctx, &editor.pages[0])
	if err != nil {
		return Box{}, err
	}
	if scene == nil {
		return Box{}, fmt.Errorf("PDF destination content scene unavailable")
	}
	geometry, err := renderer.Geometry()
	if err != nil {
		return Box{}, err
	}
	box, err := scene.BoundsContext(p.ctx, geometry)
	if err != nil {
		return Box{}, err
	}
	left, top := math.Max(0, box.X), math.Max(0, box.Y)
	right, bottom := math.Min(width, box.X+box.W), math.Min(height, box.Y+box.H)
	box = Box{X: left, Y: top, W: right - left, H: bottom - top}
	if !finite(left) || !finite(top) || !finite(right) || !finite(bottom) || box.W <= 0 || box.H <= 0 {
		return Box{}, fmt.Errorf("PDF destination content bounds empty or invalid")
	}
	if err := p.ctx.Err(); err != nil {
		return Box{}, err
	}
	if p.destinationBoxes == nil {
		p.destinationBoxes = make(map[pdfgo.Reference]Box)
	}
	p.destinationBoxes[page.Reference] = box
	return box, nil
}

// outlines 按先序批量转换目录，保留层级、展开状态和动作顺序
// 入参: ctx 取消上下文
// 返回: error 严格模式转换错误或取消错误
func (p *pdfImporter) outlines(ctx context.Context) error {
	if p.selectedOnly {
		return p.outlinesSelected(ctx)
	}
	count := 0
	var conversionErr error
	data, err := encodeOFDXMLContext(ctx, func(x *ofdXML) {
		x.root("Outlines", nil)
		depth := 0
		err := p.reader.WalkOutlines(ctx, func(level int, item pdfgo.OutlineItem) error {
			actions, err := p.outlineActions(ctx, item)
			if err != nil {
				conversionErr = err
				return err
			}
			for depth > level {
				x.end("OutlineElem")
				depth--
			}
			attrs := ofdAttrs{{Name: xml.Name{Local: "Title"}, Value: item.Title}}
			attrs.add("Expanded", strconv.FormatBool(item.Expanded))
			x.start("OutlineElem", attrs)
			x.actions(actions)
			depth++
			count++
			return x.err
		})
		if err != nil {
			x.err = err
			return
		}
		for depth > 0 {
			x.end("OutlineElem")
			depth--
		}
		x.end("Outlines")
	})
	if conversionErr != nil {
		return conversionErr
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if p.warning == nil || !pdfAuxiliaryError(err) {
			return err
		}
		object, readErr := p.pdfCatalogObject("Outlines")
		if readErr != nil {
			return readErr
		}
		return p.recoverPDFObject(ctx, "Outlines", object, err)
	}
	if count > 0 {
		p.editor.outlines = bytes.TrimPrefix(data, []byte(xml.Header))
	}
	return nil
}

// outlinesSelected 在按需选页模式下收集、剪枝并编码保留指向已选页的目录树
// 入参: ctx 取消上下文
// 返回: error 严格模式转换错误或取消错误
func (p *pdfImporter) outlinesSelected(ctx context.Context) error {
	var roots []*pdfOutlineNode
	var stack []*pdfOutlineNode
	var conversionErr error
	err := p.reader.WalkOutlines(ctx, func(level int, item pdfgo.OutlineItem) error {
		actions, err := p.outlineActions(ctx, item)
		if err != nil {
			conversionErr = err
			return err
		}
		node := &pdfOutlineNode{
			title:     item.Title,
			expanded:  item.Expanded,
			hadTarget: item.Action != nil || item.Destination != nil,
			actions:   actions,
		}
		if level < 0 {
			level = 0
		}
		if level < len(stack) {
			stack = stack[:level]
		}
		if len(stack) == 0 {
			roots = append(roots, node)
		} else {
			parent := stack[len(stack)-1]
			parent.children = append(parent.children, node)
		}
		stack = append(stack, node)
		return nil
	})
	if conversionErr != nil {
		return conversionErr
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if p.warning == nil || !pdfAuxiliaryError(err) {
			return err
		}
		object, readErr := p.pdfCatalogObject("Outlines")
		if readErr != nil {
			return readErr
		}
		return p.recoverPDFObject(ctx, "Outlines", object, err)
	}
	roots = prunePDFOutlineNodes(roots)
	if len(roots) == 0 {
		return nil
	}
	data, err := encodeOFDXMLContext(ctx, func(x *ofdXML) {
		x.root("Outlines", nil)
		var writeNodes func(nodes []*pdfOutlineNode)
		writeNodes = func(nodes []*pdfOutlineNode) {
			for _, node := range nodes {
				if x.err != nil {
					return
				}
				attrs := ofdAttrs{{Name: xml.Name{Local: "Title"}, Value: node.title}}
				attrs.add("Expanded", strconv.FormatBool(node.expanded))
				x.start("OutlineElem", attrs)
				x.actions(node.actions)
				writeNodes(node.children)
				x.end("OutlineElem")
			}
		}
		writeNodes(roots)
		x.end("Outlines")
	})
	if err != nil {
		return err
	}
	p.editor.outlines = bytes.TrimPrefix(data, []byte(xml.Header))
	return nil
}

// outlineActions 转换目录目标及动作链，不为无目标节点补充跳转
// 入参: ctx 取消上下文, item PDF目录节点
// 返回: []Action OFD动作序列, error 动作或取消错误
func (p *pdfImporter) outlineActions(ctx context.Context, item pdfgo.OutlineItem) ([]Action, error) {
	raw := item.Action
	object, err := p.reader.Resolve(item.Action)
	if err != nil {
		return nil, p.recoverPDFObject(ctx, "Outline.A", item.Action, err)
	}
	dest, err := p.reader.Resolve(item.Destination)
	if err != nil {
		return nil, p.recoverPDFObject(ctx, "Outline.Dest", item.Destination, err)
	}
	if dest != nil {
		if object != nil {
			return nil, p.recoverPDFObject(ctx, "Outline", pdfgo.Dictionary{"A": item.Action, "Dest": item.Destination}, fmt.Errorf("PDF outline has both destination and action"))
		}
		object = pdfgo.Dictionary{"S": pdfgo.Name("GoTo"), "D": dest}
		raw = item.Destination
	}
	currentPage := -1
	return p.eventActions(ctx, object, "CLICK", pdfgo.Annotation{}, &currentPage, raw)
}
