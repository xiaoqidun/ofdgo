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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"image/color"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// richTextTagType 标识富文本编辑标引，正文使用标准复合资源和图元
const richTextTagType = "OFDGo.RichText"

// richTextNamespace 标识富文本编辑语义的命名空间，版本仅随不兼容的语义变更升级
const richTextNamespace = "https://ofdgo.aite.me/ns/rich-text/1"

// richTextMetadata 不保存字体编号，以标准主文字对象序号恢复当前文档字体
type richTextMetadata struct {
	Version int        `json:"version"`
	Value   RichText   `json:"value"`
	Frame   Box        `json:"frame"`
	Extent  Box        `json:"extent"`
	Offset  [2]float64 `json:"offset"`
	Anchors []int      `json:"anchors"`
	Digest  string     `json:"digest"`
}

// richTextSnapshot 保存对象及嵌套成员的不可变编辑语义，成员按绘制顺序定位
type richTextSnapshot struct {
	metadata *richTextMetadata
	table    *tableMetadata
	barcode  *barcodeMetadata
	children map[int]*richTextSnapshot
}

// richTextEntry 保存标引入口及延迟报告的损坏诊断
type richTextEntry struct {
	index     int
	aggregate bool
	metadata  richTextMetadata
	err       error
}

// textLayoutEntry 保存普通文字的标引入口与可恢复排版语义
type textLayoutEntry struct {
	index    int
	metadata textMetadata
}

// richTextIndex 缓存当前文档修订的标引，不创建页面预览快照
type richTextIndex struct {
	source        *editorSource
	revision      uint64
	remaps        map[string]int
	entries       map[string]richTextEntry
	hasObj        map[string]bool
	layouts       map[string]textLayoutEntry
	objectLayouts map[string]textLayoutEntry
	ambiguousObjs map[string]bool
	err           error
}

// textLayoutGroup 聚合相同普通文字排版语义的页面对象引用
type textLayoutGroup struct {
	metadata string
	refs     []StructureReference
}

// richTextMetadataItem 表示单条待批量写入聚合富文本标引的元数据条目
type richTextMetadataItem struct {
	page    int
	pageID  string
	id      string
	payload []byte
}

// memberTemplateID 返回成员实际归属的模板标识，优先取嵌套子模板标识，其次取路径模板标识
// 入参: member 复合成员快照, path 父容器路径
// 返回: string 归属模板标识，非模板对象返回空字符串
func memberTemplateID(member CompositeMember, path ObjectPath) string {
	if member.templateID != "" {
		return member.templateID
	}
	return path.Template
}

// isRichTextAggregateRoot 判断富文本标引根节点是否采用多条目聚合结构
// 入参: root 标引根节点
// 返回: bool 是否为聚合格式
func isRichTextAggregateRoot(root *StructureNode) bool {
	if root == nil || strings.TrimSpace(root.Text) != "" || len(root.Children) == 0 {
		return false
	}
	for _, child := range root.Children {
		if child.Name == "ObjectRef" && child.Namespace == richTextNamespace {
			return false
		}
	}
	return true
}

// parseRichTextMetadata 解码并校验单条富文本语义JSON
// 入参: text 原始JSON文本, meta 输出结构
// 返回: error 解码或字段范围错误
func parseRichTextMetadata(text string, meta *richTextMetadata) error {
	if err := json.Unmarshal([]byte(text), meta); err != nil {
		return err
	}
	if meta.Version != 1 || meta.Frame.X != 0 || meta.Frame.Y != 0 || !finite(meta.Frame.W) || !finite(meta.Frame.H) || meta.Frame.W <= 0 || meta.Frame.H <= 0 || len(meta.Digest) != 64 {
		return fmt.Errorf("invalid rich text metadata version or frame")
	}
	if meta.Extent.X != 0 || meta.Extent.Y != 0 || !finite(meta.Extent.W) || !finite(meta.Extent.H) || meta.Extent.W <= 0 || meta.Extent.H <= 0 || !finite(meta.Offset[0]) || !finite(meta.Offset[1]) || meta.Offset[0] < 0 || meta.Offset[1] < 0 || meta.Offset[0] > meta.Extent.W || meta.Offset[1] > meta.Extent.H || len(meta.Anchors) != len(meta.Value.Runs) {
		return fmt.Errorf("invalid rich text metadata extent or anchors")
	}
	return nil
}

// appendXMLEscapedText 将字节切片按与encoding/xml.EscapeText一致的规则分块转义追加至目标缓冲
// 入参: buf 目标字节缓冲, data 原始文本字节
func appendXMLEscapedText(buf *bytes.Buffer, data []byte) {
	last := 0
	for i := 0; i < len(data); {
		b := data[i]
		if b >= utf8.RuneSelf {
			r, width := utf8.DecodeRune(data[i:])
			if r == utf8.RuneError && width == 1 {
				buf.Write(data[last:i])
				buf.WriteString("\uFFFD")
				i++
				last = i
				continue
			}
			if !xmlCharValid(r) {
				buf.Write(data[last:i])
				buf.WriteString("\uFFFD")
				i += width
				last = i
				continue
			}
			i += width
			continue
		}
		var esc string
		switch b {
		case '"':
			esc = "&#34;"
		case '\'':
			esc = "&#39;"
		case '&':
			esc = "&amp;"
		case '<':
			esc = "&lt;"
		case '>':
			esc = "&gt;"
		case '\t':
			esc = "&#x9;"
		case '\n':
			esc = "&#xA;"
		case '\r':
			esc = "&#xD;"
		default:
			if b < 0x20 {
				esc = "\uFFFD"
			} else {
				i++
				continue
			}
		}
		buf.Write(data[last:i])
		buf.WriteString(esc)
		i++
		last = i
	}
	buf.Write(data[last:])
}

// xmlCharValid 判断Unicode码点是否符合XML 1.0字符规范
// 入参: r Unicode码点
// 返回: bool 是否合法XML字符
func xmlCharValid(r rune) bool {
	return r == 0x09 || r == 0x0A || r == 0x0D || (r >= 0x20 && r <= 0xD7FF) || (r >= 0xE000 && r <= 0xFFFD) || (r >= 0x10000 && r <= 0x10FFFF)
}

// appendRichTextEntryFragment 将单条聚合标引Entry片段直接追加编码至目标缓冲，避免中间缓冲分配拷贝
// 入参: buf 目标字节缓冲, pageID 页面标识, objectID 对象标识, payload 序列化后的元数据JSON
func appendRichTextEntryFragment(buf *bytes.Buffer, pageID, objectID string, payload []byte) {
	buf.WriteString("<Entry>")
	appendXMLEscapedText(buf, payload)
	buf.WriteString(`<ObjectRef PageRef="`)
	appendXMLEscapedText(buf, []byte(pageID))
	buf.WriteString(`">`)
	appendXMLEscapedText(buf, []byte(objectID))
	buf.WriteString("</ObjectRef></Entry>")
}

// encodeRichTextEntryFragment 编码聚合富文本标引内的单条Entry片段
// 入参: pageID 页面标识, objectID 对象标识, payload 序列化后的元数据JSON
// 返回: []byte Entry XML片段
func encodeRichTextEntryFragment(pageID, objectID string, payload []byte) []byte {
	var buf bytes.Buffer
	buf.Grow(len(payload)*2 + len(pageID) + len(objectID) + 64)
	appendRichTextEntryFragment(&buf, pageID, objectID, payload)
	return buf.Bytes()
}

// richTextPlacement 根据局部逻辑坐标确定物理组合边界，负向装饰不会被资源裁剪
// 入参: meta 编辑框与资源尺寸, matrix 逻辑坐标到页面变换
// 返回: CompositeObject 组合几何
func richTextPlacement(meta richTextMetadata, matrix Matrix) CompositeObject {
	matrix = matrix.Multiply(TranslationMatrix(-meta.Offset[0], -meta.Offset[1]))
	box := matrix.TransformBox(meta.Extent)
	return CompositeObject{Boundary: editorBoxString(box), CTM: TranslationMatrix(-box.X, -box.Y).Multiply(matrix).String()}
}

// richTextAutoWidthOffset 计算固定宽切回自动贴合时的局部水平锚点补偿，保持居中或右齐文字原位不动
// 入参: current 原富文本, next 新富文本, oldWidth 原局部框宽, newWidth 新局部框宽
// 返回: float64 局部水平偏移补偿
func richTextAutoWidthOffset(current, next RichText, oldWidth, newWidth float64) float64 {
	if (current.AutoWidth && !current.Layout.Wrap) || !next.AutoWidth || next.Layout.Wrap || !finite(oldWidth) || !finite(newWidth) || oldWidth <= 0 || newWidth <= 0 || oldWidth == newWidth || (!current.Layout.Wrap && oldWidth < newWidth) {
		return 0
	}
	align := next.ParagraphLayout(0).Align
	if align != "center" && align != "right" {
		return 0
	}
	for i := 1; i < len(next.Paragraphs); i++ {
		if next.ParagraphLayout(i).Align != align {
			return 0
		}
	}
	if align == "center" {
		return (oldWidth - newWidth) / 2
	}
	return oldWidth - newWidth
}

// richTextDigest 对已编码图元计算不含字体、颜色空间和字形编号的内容摘要
// 入参: objects 标准子对象
// 返回: string 稳定内容摘要
func richTextDigest(objects []GraphicObject) string {
	clearPaintSpace := func(paint *FillColor) {
		if paint == nil {
			return
		}
		paint.ColorSpace = ""
		if paint.AxialShd != nil {
			for i := range paint.AxialShd.Segment {
				paint.AxialShd.Segment[i].Color.ColorSpace = ""
			}
		}
		if paint.RadialShd != nil {
			for i := range paint.RadialShd.Segment {
				paint.RadialShd.Segment[i].Color.ColorSpace = ""
			}
		}
	}
	copy := cloneEditorData(objects)
	for i := range copy {
		o := &copy[i]
		o.origin = nil
		o.state = nil
		if o.TextObject != nil {
			o.TextObject.ID = ""
			o.TextObject.Font = ""
			o.TextObject.CGTransform = nil
			o.TextObject.layout = nil
			clearPaintSpace(o.TextObject.FillColor)
			clearPaintSpace((*FillColor)(o.TextObject.StrokeColor))
		}
		if o.PathObject != nil {
			o.PathObject.ID = ""
			clearPaintSpace(o.PathObject.FillColor)
			clearPaintSpace((*FillColor)(o.PathObject.StrokeColor))
		}
	}
	data, _ := json.Marshal(copy)
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

// compactListString 按OFD紧凑数字列表规则规范化属性字符串
// 入参: value 原始列表文本
// 返回: string 规范化结果
func compactListString(value string) string {
	if value == "" || isCompactNumberList(value) {
		return value
	}
	var stack [128]byte
	if out, ok := appendCompactList(stack[:0], value); ok {
		return string(out)
	}
	return value
}

// compactCTMString 按OFD紧凑变换矩阵规则规范化CTM属性
// 入参: value 原始CTM文本, omitIdentity 是否省略单位阵
// 返回: string 规范化结果
func compactCTMString(value string, omitIdentity bool) string {
	if compact, omit := isCompactCTMString(value, omitIdentity); compact {
		if omit {
			return ""
		}
		return value
	}
	var stack [128]byte
	if out, valid, omit := appendCompactCTM(stack[:0], value, omitIdentity); valid {
		if omit {
			return ""
		}
		return string(out)
	}
	return value
}

// compactDeltaString 按OFD紧凑位移数组规则规范化DeltaX或DeltaY属性
// 入参: value 原始位移数组文本
// 返回: string 规范化结果
func compactDeltaString(value string) string {
	if value == "" || isCompactDeltaFast(value) {
		return value
	}
	var stack [256]byte
	if out, ok := appendCompactDelta(stack[:0], value); ok {
		return string(out)
	}
	return value
}

// compactFloat64 按OFD6位小数规则量化非零浮点数
// 入参: value 原始浮点数
// 返回: float64 量化并还原后的浮点数
func compactFloat64(value float64) float64 {
	if value == 0 {
		return 0
	}
	var buf [32]byte
	out := appendCompactNumber(buf[:0], value)
	v, err := strconv.ParseFloat(string(out), 64)
	if err != nil {
		return value
	}
	return v
}

// normDigestFlagDefault 省略等于XML规范默认值的布尔指针
// 入参: value 原始布尔指针, def XML规范默认值
// 返回: *bool 规范化布尔指针
func normDigestFlagDefault(value *bool, def bool) *bool {
	if value == nil || *value == def {
		return nil
	}
	v := *value
	return &v
}

// normDigestAlphaDefault 省略等于255默认值的透明度指针
// 入参: value 原始透明度指针
// 返回: *int 规范化透明度指针
func normDigestAlphaDefault(value *int) *int {
	if value == nil || *value == 255 {
		return nil
	}
	v := *value
	return &v
}

// normDigestColor 规范化纯色节点并清除颜色空间，含渐变或图案时返回false交由XML路径兜底
// 入参: c 原颜色指针
// 返回: *FillColor 规范化纯色, bool 是否支持内存直算
func normDigestColor(c *FillColor) (*FillColor, bool) {
	if c == nil {
		return nil, true
	}
	if c.Pattern != nil || c.AxialShd != nil || c.RadialShd != nil || c.GouraudShd != nil || c.LaGouraudShd != nil || c.unsupported {
		return nil, false
	}
	out := &FillColor{
		Value: c.Value,
		Alpha: normDigestAlphaDefault(c.Alpha),
	}
	if c.Index != nil {
		idx := *c.Index
		out.Index = &idx
	}
	return out, true
}

// normDigestPathObject 规范化路径对象使其与XML往返反序列化结果逐字段一致
// 入参: src 源路径对象, omitDefaults 是否按PathObject规则省略Stroke和Fill默认值
// 返回: PathObject 规范化路径对象, bool 是否支持内存直算
func normDigestPathObject(src PathObject, omitDefaults bool) (PathObject, bool) {
	if len(src.Actions) != 0 {
		return PathObject{}, false
	}
	fillColor, ok := normDigestColor(src.FillColor)
	if !ok {
		return PathObject{}, false
	}
	strokeColor, ok := normDigestColor((*FillColor)(src.StrokeColor))
	if !ok {
		return PathObject{}, false
	}
	var clips *Clips
	if omitDefaults && src.Clips != nil {
		var okClips bool
		clips, okClips = normDigestClips(src.Clips, src.CTM)
		if !okClips {
			return PathObject{}, false
		}
	}
	dst := PathObject{
		Name:            src.Name,
		Boundary:        compactListString(src.Boundary),
		DrawParam:       src.DrawParam,
		LineWidth:       src.LineWidth,
		Join:            src.Join,
		Cap:             src.Cap,
		DashOffset:      src.DashOffset,
		DashPattern:     src.DashPattern,
		MiterLimit:      src.MiterLimit,
		CTM:             compactCTMString(src.CTM, true),
		Alpha:           normDigestAlphaDefault(src.Alpha),
		Visible:         normDigestFlagDefault(src.Visible, true),
		Rule:            src.Rule,
		FillColor:       fillColor,
		StrokeColor:     (*StrokeColor)(strokeColor),
		AbbreviatedData: src.AbbreviatedData,
		Clips:           clips,
		LineWidthSet:    src.LineWidth == 0 && src.LineWidthSet,
		MiterLimitSet:   src.MiterLimit == 0 && src.MiterLimitSet,
		DashPatternSet:  src.DashPattern == "" && src.DashPatternSet,
	}
	if omitDefaults {
		dst.Stroke = normDigestFlagDefault(src.Stroke, true)
		dst.Fill = normDigestFlagDefault(src.Fill, false)
	} else {
		dst.Stroke = src.Stroke
		dst.Fill = src.Fill
	}
	return dst, true
}

// normDigestClips 规范化纯路径裁剪集合使其与XML往返结果一致
// 入参: src 源裁剪集合, ctm 宿主对象CTM
// 返回: *Clips 规范化裁剪集合, bool 是否支持内存直算
func normDigestClips(src *Clips, ctm string) (*Clips, bool) {
	if src == nil {
		return nil, true
	}
	useObjMat := src.usesObjectMatrix()
	var objMat Matrix
	if useObjMat {
		objMat = NewMatrix(ctm)
	}
	var clips []Clip
	if len(src.Clip) != 0 {
		clips = make([]Clip, len(src.Clip))
		for i, c := range src.Clip {
			var areas []ClipArea
			for _, a := range c.Area {
				if len(a.Text) != 0 {
					return nil, false
				}
				areaCTM := a.CTM
				if useObjMat {
					areaCTM = objMat.Multiply(NewMatrix(a.CTM)).String()
				}
				for _, p := range a.Path {
					np, ok := normDigestPathObject(p, false)
					if !ok {
						return nil, false
					}
					areas = append(areas, ClipArea{
						DrawParam: a.DrawParam,
						CTM:       areaCTM,
						Path:      []PathObject{np},
					})
				}
			}
			clips[i] = Clip{Area: areas}
		}
	}
	return &Clips{Clip: clips}, true
}

// richTextDigestNormalized 直接对规范化后的内存标准图元计算内容摘要，与XML往返后的richTextDigest完全等价
// 入参: objects 已通过prepareObject校验的标准子对象切片
// 返回: string 稳定内容摘要, bool 是否命中内存直算
func richTextDigestNormalized(objects []GraphicObject) (string, bool) {
	norm := make([]GraphicObject, len(objects))
	for i := range objects {
		src := objects[i]
		switch src.Type {
		case "TextObject":
			if src.TextObject == nil || len(src.TextObject.Actions) != 0 {
				return "", false
			}
			t := src.TextObject
			fillColor, ok := normDigestColor(t.FillColor)
			if !ok {
				return "", false
			}
			strokeColor, ok := normDigestColor((*FillColor)(t.StrokeColor))
			if !ok {
				return "", false
			}
			clips, ok := normDigestClips(t.Clips, t.CTM)
			if !ok {
				return "", false
			}
			var codes []TextCode
			if len(t.TextCode) != 0 {
				codes = make([]TextCode, len(t.TextCode))
				preserve := t.layout != nil
				for j, c := range t.TextCode {
					val := textCodeXMLValue(c.Value)
					if strings.ContainsRune(val, '\r') {
						return "", false
					}
					if preserve {
						codes[j] = TextCode{X: c.X, Y: c.Y, DeltaX: c.DeltaX, DeltaY: c.DeltaY, Value: val}
					} else {
						codes[j] = TextCode{
							X:      compactListString(c.X),
							Y:      compactListString(c.Y),
							DeltaX: compactDeltaString(c.DeltaX),
							DeltaY: compactDeltaString(c.DeltaY),
							Value:  val,
						}
					}
				}
			}
			hscale := t.HScale
			if hscale == 1 {
				hscale = 0
			}
			nt := &TextObject{
				Name:           t.Name,
				Boundary:       compactListString(t.Boundary),
				DrawParam:      t.DrawParam,
				LineWidth:      t.LineWidth,
				Cap:            t.Cap,
				DashPattern:    t.DashPattern,
				DashOffset:     t.DashOffset,
				Join:           t.Join,
				MiterLimit:     t.MiterLimit,
				Size:           compactFloat64(t.Size),
				Weight:         t.Weight,
				Italic:         t.Italic,
				HScale:         hscale,
				ReadDirection:  t.ReadDirection,
				CharDirection:  t.CharDirection,
				CTM:            compactCTMString(t.CTM, true),
				Alpha:          normDigestAlphaDefault(t.Alpha),
				Visible:        normDigestFlagDefault(t.Visible, true),
				Fill:           normDigestFlagDefault(t.Fill, true),
				Stroke:         normDigestFlagDefault(t.Stroke, false),
				StrokeColor:    (*StrokeColor)(strokeColor),
				FillColor:      fillColor,
				TextCode:       codes,
				Clips:          clips,
				LineWidthSet:   t.LineWidth == 0 && t.LineWidthSet,
				MiterLimitSet:  t.MiterLimit == 0 && t.MiterLimitSet,
				WeightSet:      t.Weight != 0 || t.WeightSet,
				ItalicSet:      t.Italic || t.ItalicSet,
				DashPatternSet: t.DashPattern == "" && t.DashPatternSet,
			}
			norm[i] = GraphicObject{Type: "TextObject", TextObject: nt}
		case "PathObject":
			if src.PathObject == nil {
				return "", false
			}
			np, ok := normDigestPathObject(*src.PathObject, true)
			if !ok {
				return "", false
			}
			norm[i] = GraphicObject{Type: "PathObject", PathObject: &np}
		default:
			return "", false
		}
	}
	data, err := json.Marshal(norm)
	if err != nil {
		return "", false
	}
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:]), true
}

// buildTextLayoutNode 构造独立命名空间下的普通文字自定义标引树
// 入参: group 聚合标引组
// 返回: StructureNode 标引根节点
func buildTextLayoutNode(group textLayoutGroup) StructureNode {
	children := make([]StructureNode, 0, len(group.refs))
	for _, ref := range group.refs {
		children = append(children, StructureNode{
			Name:       "ObjectRef",
			Namespace:  textNamespace,
			Attributes: []StructureAttribute{{Name: "PageRef", Value: ref.PageID}},
			Text:       strings.Join(ref.ObjectIDs, " "),
		})
	}
	return StructureNode{Name: "Text", Namespace: textNamespace, Text: group.metadata, Children: children}
}

// richTextTagsFontSafeTracked 零建树单遍流式校验自定义标引是否不含字体资源引用并收集涉及的标引文件路径
// 入参: ctx 取消Context, reader 包阅读器, index 文档索引
// 返回: bool 是否可以排除字体引用, map[string]bool 涉及的标引包内路径集合, error 读取或取消错误
func richTextTagsFontSafeTracked(ctx context.Context, reader *Reader, index int) (bool, map[string]bool, error) {
	view, err := editorDocumentViewContext(ctx, reader, index)
	if err != nil {
		return false, nil, err
	}
	defer view.Close()
	tags, err := view.CustomTagsContext(ctx)
	if err != nil {
		return false, nil, err
	}
	var tagFiles map[string]bool
	recordFile := func(loc string) {
		if strings.TrimSpace(loc) == "" {
			return
		}
		if tagFiles == nil {
			tagFiles = make(map[string]bool, len(tags)+1)
		}
		resolved := view.ResPath(loc)
		tagFiles[resolved] = true
		if actual := view.resolvePackagePath(resolved); actual != "" {
			tagFiles[actual] = true
		}
	}
	if doc, docErr := view.docContext(ctx); docErr == nil && doc != nil && strings.TrimSpace(doc.CustomTags.Path) != "" {
		recordFile(doc.CustomTags.Path)
	}
	for _, tag := range tags {
		if err := ctx.Err(); err != nil {
			return false, tagFiles, err
		}
		recordFile(tag.FileLoc)
		if tag.SchemaLoc != "" {
			recordFile(tag.SchemaLoc)
		}
		if tag.TypeID == textTagType && tag.NameSpace == textNamespace {
			if tag.SchemaLoc != "" {
				return false, tagFiles, nil
			}
			data, err := view.readFileViewContext(ctx, view.ResPath(tag.FileLoc))
			if err != nil {
				return false, tagFiles, fmt.Errorf("read custom tag %s: %w", tag.FileLoc, err)
			}
			safe, err := verifyStructureStream(ctx, data, tag, structureVerifyTextTag)
			if err != nil {
				return false, tagFiles, fmt.Errorf("read custom tag %s: %w", tag.FileLoc, err)
			}
			if !safe {
				return false, tagFiles, nil
			}
			continue
		}
		if tag.TypeID == richTextTagType && tag.NameSpace == richTextNamespace {
			if tag.SchemaLoc != "" {
				return false, tagFiles, nil
			}
			data, err := view.readFileViewContext(ctx, view.ResPath(tag.FileLoc))
			if err != nil {
				return false, tagFiles, fmt.Errorf("read custom tag %s: %w", tag.FileLoc, err)
			}
			safe, err := verifyStructureStream(ctx, data, tag, structureVerifyRichTextTag)
			if err != nil {
				return false, tagFiles, fmt.Errorf("read custom tag %s: %w", tag.FileLoc, err)
			}
			if !safe {
				return false, tagFiles, nil
			}
			continue
		}
		if tag.TypeID == tableTagType && tag.NameSpace == tableNamespace {
			if tag.SchemaLoc != "" {
				return false, tagFiles, nil
			}
			data, err := view.readFileViewContext(ctx, view.ResPath(tag.FileLoc))
			if err != nil {
				return false, tagFiles, fmt.Errorf("read custom tag %s: %w", tag.FileLoc, err)
			}
			safe, err := verifyStructureStream(ctx, data, tag, structureVerifyTableTag)
			if err != nil {
				return false, tagFiles, fmt.Errorf("read custom tag %s: %w", tag.FileLoc, err)
			}
			if !safe {
				return false, tagFiles, nil
			}
			continue
		}
		if tag.TypeID == headerFooterTagType && tag.NameSpace == headerFooterNamespace {
			if tag.SchemaLoc != "" {
				return false, tagFiles, nil
			}
			data, err := view.readFileViewContext(ctx, view.ResPath(tag.FileLoc))
			if err != nil {
				return false, tagFiles, fmt.Errorf("read custom tag %s: %w", tag.FileLoc, err)
			}
			safe, err := verifyStructureStream(ctx, data, tag, structureVerifyHeaderFooterTag)
			if err != nil {
				return false, tagFiles, fmt.Errorf("read custom tag %s: %w", tag.FileLoc, err)
			}
			if !safe {
				return false, tagFiles, nil
			}
			continue
		}
		if tag.TypeID == barcodeTagType && tag.NameSpace == barcodeNamespace {
			if tag.SchemaLoc != "" {
				return false, tagFiles, nil
			}
			data, err := view.readFileViewContext(ctx, view.ResPath(tag.FileLoc))
			if err != nil {
				return false, tagFiles, fmt.Errorf("read custom tag %s: %w", tag.FileLoc, err)
			}
			safe, err := verifyStructureStream(ctx, data, tag, structureVerifyBarcodeTag)
			if err != nil {
				return false, tagFiles, fmt.Errorf("read custom tag %s: %w", tag.FileLoc, err)
			}
			if !safe {
				return false, tagFiles, nil
			}
			continue
		}
		if strings.TrimSpace(tag.FileLoc) == "" || !isKnownResourceSafeTagMeta(tag) {
			return false, tagFiles, nil
		}
		if tag.SchemaLoc != "" {
			schemaFile, err := view.openFile(view.ResPath(tag.SchemaLoc))
			if err != nil {
				return false, tagFiles, nil
			}
			_ = schemaFile.Close()
		}
		data, err := view.readFileViewContext(ctx, view.ResPath(tag.FileLoc))
		if err != nil {
			return false, tagFiles, ctx.Err()
		}
		safe, err := verifyStructureStream(ctx, data, tag, structureVerifyKnownResource)
		if err != nil {
			return false, tagFiles, ctx.Err()
		}
		if !safe {
			return false, tagFiles, nil
		}
	}
	return true, tagFiles, ctx.Err()
}

// textMetadataFontSafe 核对本库普通文字元数据不包含字体资源编号或未知字段
// 入参: value 元数据JSON
// 返回: bool 是否可由标准图元完整统计字体引用
func textMetadataFontSafe(value string) bool {
	var plain textMetadata
	decoder := json.NewDecoder(bytes.NewBufferString(value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&plain); err != nil {
		return false
	}
	if decoder.Decode(new(any)) != io.EOF || len(plain.Digest) != 64 {
		return false
	}
	return validateRichLayout(plain.Layout) == nil && structureXMLText(plain.Text)
}

// richTextMetadataFontSafe 核对本库富文本元数据不包含字体资源编号或未知字段
// 入参: value 元数据JSON
// 返回: bool 是否可由标准图元完整统计字体引用
func richTextMetadataFontSafe(value string) bool {
	var meta richTextMetadata
	decoder := json.NewDecoder(bytes.NewBufferString(value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&meta); err != nil {
		return false
	}
	if decoder.Decode(new(any)) != io.EOF || meta.Version != 1 {
		return false
	}
	for i := range meta.Value.Runs {
		if meta.Value.Runs[i].Format.Font != "" {
			return false
		}
		meta.Value.Runs[i].Format.Font = "1"
	}
	if err := meta.Value.Validate(); err != nil {
		return false
	}
	return true
}

// AddRichText 原子添加标准组合及持久化编辑标引，成功时只产生一条历史
// 按给定宽度排版，高度随内容自适应
// 入参: page 页面索引, box 页面编辑框, value 富文本内容
// 返回: string 组合对象标识, error 排版、资源或持久化错误
func (e *Editor) AddRichText(page int, box Box, value RichText) (string, error) {
	var id string
	err := e.Transaction(func(e *Editor) error {
		if _, err := e.page(page); err != nil {
			return err
		}
		defer e.bindPageIndex(page)()
		if _, err := creationBox(editorBoxString(box)); err != nil {
			return err
		}
		object, meta, err := e.prepareRichText(box, value)
		if err != nil {
			return err
		}
		id, err = e.AddObject(page, object)
		if err != nil {
			return err
		}
		return e.putRichTextMetadata(page, id, meta, -1)
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// UpdateRichText 原子替换富文本内容，保留对象标识、段落宽度及页面变换，高度随内容调整
// 安全普通文字显式重排后提升为组合；不修改共享的旧组合资源
// 入参: page 页面索引, id 对象标识, value 完整富文本
// 返回: error 识别、排版或提交错误
func (e *Editor) UpdateRichText(page int, id string, value RichText) error {
	return e.updateRichTextFrame(page, id, value, 0, 0, false, false)
}

// UpdateRichTextFlow 原子替换富文本内容并自动顺延或收拢下方同栏段落、表格、分隔线与配图，防止改稿叠字
// 入参: page 页面索引, id 对象标识, value 完整富文本
// 返回: error 识别、排版或提交错误
func (e *Editor) UpdateRichTextFlow(page int, id string, value RichText) error {
	return e.updateRichTextFrame(page, id, value, 0, 0, false, true)
}

// UpdateTargetRichText 一次提交正文或组合内富文本的内容和局部宽度，保留页面变换
// 入参: page 页面索引, path 完整对象路径, value 富文本, offset 局部偏移, width 宽度，零值保留宽度模式
// 返回: error 路径、尺寸或排版错误
func (e *Editor) UpdateTargetRichText(page int, path ObjectPath, value RichText, offset, width float64) error {
	return e.updateTargetRichText(page, path, value, offset, width, false)
}

// UpdateTargetRichTextFlow 一次提交正文或组合内富文本内容和局部宽度，顶层对象自动顺延下方同栏内容防叠字
// 入参: page 页面索引, path 完整对象路径, value 富文本, offset 局部偏移, width 宽度，零值保留宽度模式
// 返回: error 路径、尺寸或排版错误
func (e *Editor) UpdateTargetRichTextFlow(page int, path ObjectPath, value RichText, offset, width float64) error {
	return e.updateTargetRichText(page, path, value, offset, width, true)
}

// updateTargetRichText 统一分发正文或组合内富文本更新与可选下方顺延
// 入参: page 页面索引, path 完整对象路径, value 富文本, offset 局部偏移, width 可选宽度, shiftFollowing 是否自动顺延下方内容
// 返回: error 路径、尺寸或排版错误
func (e *Editor) updateTargetRichText(page int, path ObjectPath, value RichText, offset, width float64, shiftFollowing bool) error {
	if !finite(offset) || !finite(width) || width < 0 || width == 0 && offset != 0 {
		return fmt.Errorf("invalid text frame")
	}
	if len(path.Children) == 0 {
		if path.Annotation != "" || path.Template != "" {
			return ErrNotRichText
		}
		return e.updateRichTextFrame(page, path.ID, value, offset, width, false, shiftFollowing)
	}
	index := path.Children[len(path.Children)-1]
	path.Children = path.Children[:len(path.Children)-1]
	return e.updateCompositeRichText(page, path, index, value, offset, width, false)
}

// ResizeRichTextFrame 调整局部左边界与段落宽度并原子重排，保留页面方向和缩放
// 入参: page 页面索引, id 对象标识, offset 局部横向偏移, width 新的局部段落宽度
// 返回: error 尺寸、排版或提交错误
func (e *Editor) ResizeRichTextFrame(page int, id string, offset, width float64) error {
	if !finite(offset) || !finite(width) || width <= 0 {
		return fmt.Errorf("rich text width must be positive and finite")
	}
	value, err := e.RichText(page, id)
	if err != nil {
		return err
	}
	return e.updateRichTextFrame(page, id, value, offset, width, false, false)
}

// DeleteRichText 原子删除富文本及其标引，不删除其他实例引用的共享资源
// 入参: page 页面索引, id 对象标识
// 返回: error 识别或删除错误
func (e *Editor) DeleteRichText(page int, id string) error {
	return e.Transaction(func(e *Editor) error {
		defer e.bindPageIndex(page)()
		object, err := e.Object(page, id)
		if err != nil {
			return err
		}
		if _, err = e.RichText(page, id); err != nil {
			return err
		}
		if object.Type == "CompositeObject" {
			entry, err := e.richTextEntry(page, id)
			if err != nil {
				return err
			}
			if err := e.deleteRichTextMetadata(page, id, entry); err != nil {
				return err
			}
		}
		return e.DeleteObject(page, id)
	})
}

// RichText 返回独立的富文本编辑值，未标引组合返回ErrNotRichText，损坏标引返回诊断
// 普通文字仅在定位和外观可以安全提升时返回单片段，否则明确拒绝
// 入参: page 页面索引, id 对象标识
// 返回: RichText 编辑内容, error 识别或持久化错误
func (e *Editor) RichText(page int, id string) (RichText, error) {
	defer e.bindPageIndex(page)()
	object, err := e.Object(page, id)
	if err != nil {
		return RichText{}, err
	}
	return e.richTextObject(page, object)
}

// RichTextFrame 返回原始局部编辑框及局部到页面的完整变换，不按组合缩放重新解释宽度
// 入参: page 页面索引, id 富文本或安全普通文字对象标识
// 返回: Box 局部编辑框, Matrix 页面变换, error 识别或几何错误
func (e *Editor) RichTextFrame(page int, id string) (Box, Matrix, error) {
	defer e.bindPageIndex(page)()
	object, err := e.Object(page, id)
	if err != nil {
		return Box{}, Matrix{}, err
	}
	if object.Type == "TextObject" {
		_, frame, matrix, err := e.PrepareRichText(page, ObjectPath{ID: id}, false)
		return frame, matrix, err
	}
	if object.Type != "CompositeObject" {
		return Box{}, Matrix{}, ErrNotRichText
	}
	entry, err := e.richTextEntry(page, id)
	if err != nil {
		return Box{}, Matrix{}, err
	}
	box, err := creationBox(object.CompositeObject.Boundary)
	if err != nil {
		return Box{}, Matrix{}, err
	}
	return entry.metadata.Frame, TranslationMatrix(box.X, box.Y).Multiply(NewMatrix(object.CompositeObject.CTM)).Multiply(TranslationMatrix(entry.metadata.Offset[0], entry.metadata.Offset[1])), nil
}

// AddCompositeRichText 向内部范围添加富文本，使用页面坐标并保存编辑标引
// 入参: page 页面索引, path 父路径, box 页面编辑框, value 富文本
// 返回: int 新成员序号, error 排版或提交错误
func (e *Editor) AddCompositeRichText(page int, path ObjectPath, box Box, value RichText) (int, error) {
	var index int
	err := e.Transaction(func(e *Editor) error {
		if _, err := e.page(page); err != nil {
			return err
		}
		restore, err := e.bindObjectPathScope(context.Background(), page, path)
		if err != nil {
			return err
		}
		defer restore()
		if _, err := creationBox(editorBoxString(box)); err != nil {
			return err
		}
		object, meta, err := e.prepareRichText(box, value)
		if err != nil {
			return err
		}
		index, err = e.AddCompositeObject(page, path, object)
		if err != nil {
			return err
		}
		member, err := e.CompositeObject(page, path, index)
		if err != nil {
			return err
		}
		return e.putCompositeRichTextMetadata(page, e.richTextScopePageID(page, memberTemplateID(member, path)), member.Object, meta, -1)
	})
	return index, err
}

// CompositeRichText 读取内部富文本值及局部编辑框，不提升未标引的普通文字
// 入参: page 页面索引, member 当前内部成员快照
// 返回: RichText 编辑内容, Box 局部编辑框, Matrix 页面变换, error 识别或持久化错误
func (e *Editor) CompositeRichText(page int, member CompositeMember) (RichText, Box, Matrix, error) {
	if _, err := e.page(page); err != nil {
		return RichText{}, Box{}, Matrix{}, err
	}
	if member.templateID != "" || len(member.pageScope) > 0 {
		prev := e.pageScope
		e.pageScope = member.pageScope
		defer func() { e.pageScope = prev }()
	} else if len(e.pageScope) == 0 {
		defer e.bindPageIndex(page)()
	}
	if member.Object.Type != "CompositeObject" {
		return RichText{}, Box{}, Matrix{}, ErrNotRichText
	}
	value, err := e.richTextObjectForTemplate(page, member.templateID, member.Object)
	if err != nil {
		return RichText{}, Box{}, Matrix{}, err
	}
	entry, err := e.richTextEntryForTemplate(page, member.templateID, editorObjectID(member.Object))
	if err != nil {
		return RichText{}, Box{}, Matrix{}, err
	}
	return value, entry.metadata.Frame, member.Matrix.Multiply(TranslationMatrix(entry.metadata.Offset[0], entry.metadata.Offset[1])), nil
}

// UpdateCompositeRichText 原子重排内部富文本，保留父变换并隔离共享实例
// 入参: page 页面索引, path 父路径, index 成员序号, value 富文本, offset 局部横向偏移, width 新段落宽度，零值沿用原宽度模式
// 返回: error 校验或提交错误
func (e *Editor) UpdateCompositeRichText(page int, path ObjectPath, index int, value RichText, offset, width float64) error {
	return e.updateCompositeRichText(page, path, index, value, offset, width, false)
}

// TargetRichText 读取完整路径文字的富文本模型，普通文字仅在可验证布局时提升
// 入参: page 页面索引, path 完整对象路径
// 返回: RichText 独立模型, error 路径或不安全提升错误
func (e *Editor) TargetRichText(page int, path ObjectPath) (RichText, error) {
	value, _, _, err := e.PrepareRichText(page, path, false)
	return value, err
}

// PrepareRichText 读取独立富文本模型和局部编辑框，定位文字采用自然宽度，已知段落保留宽度
// 显式重排保留原首行起点及页面变换，不从原始Boundary推断段落宽度
// 入参: page 页面索引, path 完整对象路径, reflow 是否允许重排普通文字
// 返回: RichText 内容, Box 局部编辑框, Matrix 页面变换, error 路径、外观或排版错误
func (e *Editor) PrepareRichText(page int, path ObjectPath, reflow bool) (RichText, Box, Matrix, error) {
	restore, err := e.bindObjectPathScope(context.Background(), page, path)
	if err != nil {
		return RichText{}, Box{}, Matrix{}, err
	}
	defer restore()
	var text TextObject
	var matrix Matrix
	if len(path.Children) == 0 {
		if path.Annotation != "" || path.Template != "" {
			return RichText{}, Box{}, Matrix{}, ErrNotRichText
		}
		object, err := e.Object(page, path.ID)
		if err != nil {
			return RichText{}, Box{}, Matrix{}, err
		}
		if object.Type != "TextObject" {
			value, err := e.RichText(page, path.ID)
			if err != nil {
				return RichText{}, Box{}, Matrix{}, err
			}
			frame, matrix, err := e.RichTextFrame(page, path.ID)
			return value, frame, matrix, err
		}
		if origin := e.objectOrigin(path.ID); origin != nil && !editorXMLSupported(origin.node) {
			return RichText{}, Box{}, Matrix{}, ErrNotRichText
		}
		layer, _, err := e.findObject(page, path.ID)
		if err != nil {
			return RichText{}, Box{}, Matrix{}, err
		}
		object, err = e.resolveEditorStyle(object, layer.DrawParam)
		if err != nil {
			return RichText{}, Box{}, Matrix{}, err
		}
		text = *object.TextObject
		box, err := creationBox(text.Boundary)
		if err != nil {
			return RichText{}, Box{}, Matrix{}, err
		}
		matrix = TranslationMatrix(box.X, box.Y).Multiply(NewMatrix(text.CTM))
	} else {
		index := path.Children[len(path.Children)-1]
		path.Children = path.Children[:len(path.Children)-1]
		member, err := e.CompositeObject(page, path, index)
		if err != nil {
			return RichText{}, Box{}, Matrix{}, err
		}
		if member.Object.Type != "TextObject" {
			return e.CompositeRichText(page, member)
		}
		text, matrix = *member.Object.TextObject, member.Matrix
	}
	frame, err := text.TextFrame()
	if err != nil {
		return RichText{}, Box{}, Matrix{}, err
	}
	dx, dy, err := e.richPlainOffset(text)
	if err != nil {
		return RichText{}, Box{}, Matrix{}, err
	}
	autoWidth := text.layout == nil || text.layout.autoWidth
	if reflow {
		value, layout := text.TextLayout()
		layout.AutoBidi = true
		if err := e.LayoutText(&text, value, layout); err != nil {
			return RichText{}, Box{}, Matrix{}, err
		}
	}
	value, err := e.promoteTextValue(text)
	if err != nil {
		return RichText{}, Box{}, Matrix{}, err
	}
	value.AutoWidth = autoWidth
	if autoWidth {
		result, err := e.layoutRichText(value, frame.W)
		if err != nil {
			return RichText{}, Box{}, Matrix{}, err
		}
		frame.W, frame.H = result.width, result.bounds.Y+result.bounds.H
	}
	return value, Box{W: frame.W, H: frame.H}, matrix.Multiply(TranslationMatrix(dx, dy)), nil
}

// ReflowRichText 原子重排完整路径文字，保留局部宽度、页面变换及共享实例隔离
// 入参: page 页面索引, path 完整对象路径, value 新的富文本内容
// 返回: error 路径、排版或提交错误
func (e *Editor) ReflowRichText(page int, path ObjectPath, value RichText) error {
	if len(path.Children) == 0 {
		if path.Annotation != "" || path.Template != "" {
			return ErrNotRichText
		}
		return e.updateRichTextFrame(page, path.ID, value, 0, 0, true, false)
	}
	index := path.Children[len(path.Children)-1]
	path.Children = path.Children[:len(path.Children)-1]
	return e.updateCompositeRichText(page, path, index, value, 0, 0, true)
}

// LayoutTextFrame 统一调整普通文字及富文本的段落选项和局部宽度，保留原首行起点与页面变换
// 对齐应用于所有段落；定位文字沿用自然宽度，显式改宽后采用固定宽度，提交一条撤销记录
// 入参: page 页面索引, path 完整对象路径, options 段落选项, offset 左边界局部偏移, width 新宽度，零值保留宽度模式
// 返回: error 路径、尺寸或排版错误
func (e *Editor) LayoutTextFrame(page int, path ObjectPath, options TextLayout, offset, width float64) error {
	if !finite(offset) || !finite(width) || width < 0 || width == 0 && offset != 0 {
		return fmt.Errorf("invalid text frame")
	}
	value, _, _, err := e.PrepareRichText(page, path, true)
	if err != nil {
		return err
	}
	prevWrap := value.Layout.Wrap
	value.Layout, value.Paragraphs = options, nil
	if width == 0 && options.Wrap != prevWrap {
		value.AutoWidth = !options.Wrap
	}
	if len(path.Children) == 0 {
		return e.updateRichTextFrame(page, path.ID, value, offset, width, true, false)
	}
	index := path.Children[len(path.Children)-1]
	path.Children = path.Children[:len(path.Children)-1]
	return e.updateCompositeRichText(page, path, index, value, offset, width, true)
}

// updateRichTextFrame 统一提交正文或编辑框变化，width为零时沿用原宽度模式，可选自动顺延下方同栏内容
// 入参: page 页面索引, id 对象标识, value 新内容, offset 局部偏移, width 可选宽度, reflow 是否显式重排原文, shiftFollowing 是否自动顺延下方内容
// 返回: error 校验或提交错误
func (e *Editor) updateRichTextFrame(page int, id string, value RichText, offset, width float64, reflow, shiftFollowing bool) error {
	err := e.Transaction(func(e *Editor) error {
		defer e.bindPageIndex(page)()
		old, err := e.Object(page, id)
		if err != nil {
			return err
		}
		oldBox, hasOldBox := objectBoundaryBox(old)
		current, frame, matrix, err := e.PrepareRichText(page, ObjectPath{ID: id}, reflow)
		if err != nil {
			return err
		}
		if err := value.Validate(); err != nil {
			return err
		}
		if width > 0 {
			value.AutoWidth = false
		}
		if old.Type == "CompositeObject" && offset == 0 && (width == 0 || width == frame.W) && richTextEqual(normalizeRichText(current), normalizeRichText(value)) {
			return nil
		}
		if width > 0 {
			frame.W = width
			matrix = matrix.Multiply(TranslationMatrix(offset, 0))
		}
		object, meta, err := e.prepareRichText(Box{W: frame.W, H: frame.H}, value)
		if err != nil {
			return err
		}
		if offset == 0 && width == 0 {
			if shift := richTextAutoWidthOffset(current, value, frame.W, meta.Frame.W); shift != 0 {
				matrix = matrix.Multiply(TranslationMatrix(shift, 0))
			}
		}
		object.CompositeObject.ID = id
		placement := richTextPlacement(meta, matrix)
		object.CompositeObject.Boundary = placement.Boundary
		object.CompositeObject.CTM = placement.CTM
		if old.Type == "CompositeObject" {
			unit := old.CompositeObject
			if unit.Clips != nil {
				return fmt.Errorf("clipped rich text requires explicit clip removal before reflow")
			}
			unit.ResourceID = object.CompositeObject.ResourceID
			unit.Boundary = placement.Boundary
			unit.CTM = placement.CTM
			object.CompositeObject = unit
		}
		index := -1
		if old.Type == "CompositeObject" {
			entry, err := e.richTextEntry(page, id)
			if err != nil {
				return err
			}
			index = entry.index
		}
		if err := e.updateObjects(page, []GraphicObject{object}, true); err != nil {
			return err
		}
		if err := e.putRichTextMetadata(page, id, meta, index); err != nil {
			return err
		}
		if shiftFollowing && hasOldBox {
			if newBox, ok := objectBoundaryBox(object); ok {
				lh := value.Layout.LineHeight
				if lh <= 0 && len(value.Runs) > 0 {
					lh = value.Runs[0].Format.Size * 1.4
				}
				return e.shiftFollowingParagraphs(page, nil, id, -1, oldBox, newBox, lh)
			}
		}
		return nil
	})
	return e.enrichMissingGlyphError(err, "")
}

// richTextObject 读取对象的编辑标引并校验标准内容
// 入参: page 页面索引, object 当前对象
// 返回: RichText 编辑内容, error 识别或持久化错误
func (e *Editor) richTextObject(page int, object GraphicObject) (RichText, error) {
	return e.richTextObjectForTemplate(page, "", object)
}

// richTextObjectForTemplate 按指定模板或页面作用域读取对象富文本标引并校验标准内容
// 入参: page 页面索引, templateID 归属模板标识，非模板对象为空, object 当前对象
// 返回: RichText 编辑内容, error 识别或持久化错误
func (e *Editor) richTextObjectForTemplate(page int, templateID string, object GraphicObject) (RichText, error) {
	if object.Type == "TextObject" {
		return e.promoteRichText(page, object)
	}
	if object.Type != "CompositeObject" {
		return RichText{}, ErrNotRichText
	}
	entry, err := e.richTextEntryForTemplate(page, templateID, editorObjectID(object))
	if err != nil {
		return RichText{}, err
	}
	unit, err := e.compositeDefinition(object.CompositeObject.ResourceID)
	if err != nil || unit.unit == nil {
		return RichText{}, fmt.Errorf("rich text resource: %w", err)
	}
	objects := unit.unit.Objects
	if richTextDigest(objects) != entry.metadata.Digest {
		return RichText{}, fmt.Errorf("rich text content no longer matches its editing metadata")
	}
	value := cloneEditorData(entry.metadata.Value)
	if len(entry.metadata.Anchors) != len(value.Runs) {
		return RichText{}, fmt.Errorf("invalid rich text font anchors")
	}
	for i, anchor := range entry.metadata.Anchors {
		if anchor < 0 || anchor >= len(objects) || objects[anchor].Type != "TextObject" {
			return RichText{}, fmt.Errorf("invalid rich text font anchor %d", i)
		}
		value.Runs[i].Format.Font = objects[anchor].TextObject.Font
	}
	if err := value.Validate(); err != nil {
		return RichText{}, fmt.Errorf("invalid rich text metadata: %w", err)
	}
	return value, nil
}

// updateCompositeRichText 统一处理内部文字的安全提升与显式重排
// 入参: page 页面索引, path 父路径, index 成员序号, value 富文本, offset 局部偏移, width 可选宽度, reflow 是否显式重排
// 返回: error 校验或提交错误
func (e *Editor) updateCompositeRichText(page int, path ObjectPath, index int, value RichText, offset, width float64, reflow bool) error {
	if !finite(offset) || !finite(width) || width < 0 || width == 0 && offset != 0 {
		return fmt.Errorf("invalid rich text frame")
	}
	if width > 0 {
		value.AutoWidth = false
	}
	return e.Transaction(func(e *Editor) error {
		restore, err := e.bindObjectPathScope(context.Background(), page, path)
		if err != nil {
			return err
		}
		defer restore()
		member, err := e.CompositeObject(page, path, index)
		if err != nil {
			return err
		}
		if member.Object.Type == "TextObject" {
			return e.updateCompositePlainRichText(page, path, index, value, offset, width, reflow)
		}
		var metadata richTextMetadata
		entryIndex := -1
		changed := false
		err = e.editCompositeObjects(page, path, []int{index}, func(_ *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
			node := nodes[0]
			current, frame, _, err := e.CompositeRichText(page, members[0])
			if err != nil {
				return fmt.Errorf("read composite member %s: %w", editorObjectID(members[0].Object), err)
			}
			if err := value.Validate(); err != nil {
				return err
			}
			if offset == 0 && (width == 0 || width == frame.W) && richTextEqual(normalizeRichText(current), normalizeRichText(value)) {
				return nil
			}
			if node.object.CompositeObject.Clips != nil {
				return fmt.Errorf("clipped rich text requires explicit clip removal before reflow")
			}
			entry, err := e.richTextEntryForTemplate(page, memberTemplateID(members[0], path), editorObjectID(node.object))
			if err != nil {
				return fmt.Errorf("read composite node %s: %w", editorObjectID(node.object), err)
			}
			object := cloneEditorData(node.object)
			if !node.boundaryInCTM {
				object = compositeBoundary(object, node.parent, true)
			}
			unit := object.CompositeObject
			box, err := creationBox(unit.Boundary)
			if err != nil {
				return err
			}
			matrix := TranslationMatrix(box.X, box.Y).Multiply(NewMatrix(unit.CTM)).Multiply(TranslationMatrix(entry.metadata.Offset[0]+offset, entry.metadata.Offset[1]))
			if width > 0 {
				frame.W = width
			}
			next, meta, err := e.prepareRichText(frame, value)
			if err != nil {
				return err
			}
			if offset == 0 && width == 0 {
				if shift := richTextAutoWidthOffset(current, value, frame.W, meta.Frame.W); shift != 0 {
					matrix = matrix.Multiply(TranslationMatrix(shift, 0))
				}
			}
			placement := richTextPlacement(meta, matrix)
			unit.ResourceID, unit.Boundary, unit.CTM = next.CompositeObject.ResourceID, placement.Boundary, placement.CTM
			if !node.boundaryInCTM {
				object = compositeBoundary(object, node.parent, false)
			}
			metadata, entryIndex, changed = meta, entry.index, true
			return node.update(object)
		})
		if err != nil || !changed {
			return err
		}
		member, err = e.CompositeObject(page, path, index)
		if err != nil {
			return err
		}
		tplID := memberTemplateID(member, path)
		if entry, err := e.richTextEntryForTemplate(page, tplID, editorObjectID(member.Object)); err == nil {
			entryIndex = entry.index
		} else if !errors.Is(err, ErrNotRichText) {
			return err
		}
		return e.putCompositeRichTextMetadata(page, e.richTextScopePageID(page, tplID), member.Object, metadata, entryIndex)
	})
}

// richTextScopePageID 返回普通页或模板路径写入CustomTags PageRef的规范化标识
// 入参: page 页面索引, templateID 模板标识，为空时使用页面标识
// 返回: string 规范化PageRef标识
func (e *Editor) richTextScopePageID(page int, templateID string) string {
	if templateID != "" {
		if key := editorResourceID(templateID); key != "" {
			return key
		}
		return templateID
	}
	return e.pages[page].ID
}

// putCompositeRichTextMetadata 在容器坐标规范化后更新标准内容摘要和编辑标引
// 入参: page 页面索引, scopePageID 目标CustomTags PageRef标识，为空使用普通页标识, object 当前成员, meta 编辑信息, index 原入口或-1
// 返回: error 资源或提交错误
func (e *Editor) putCompositeRichTextMetadata(page int, scopePageID string, object GraphicObject, meta richTextMetadata, index int) error {
	unit, err := e.compositeDefinition(object.CompositeObject.ResourceID)
	if err != nil || unit.unit == nil {
		return err
	}
	meta.Digest = richTextDigest(unit.unit.Objects)
	return e.putRichTextMetadataForPage(page, scopePageID, editorObjectID(object), meta, index)
}

// putCompositeRichTextCopies 一次读取复制后的选区，按对象顺序恢复富文本与表格标引
// 入参: page 页面索引, path 父路径, indexes 新成员序号, metadata 选区位置对应的编辑语义
// 返回: error 读取或提交错误
func (e *Editor) putCompositeRichTextCopies(page int, path ObjectPath, indexes []int, metadata map[int]*richTextSnapshot) error {
	if len(metadata) == 0 {
		return nil
	}
	selected := make([]int, 0, len(metadata))
	values := make([]*richTextSnapshot, 0, len(metadata))
	for i, index := range indexes {
		if meta, ok := metadata[i]; ok {
			selected = append(selected, index)
			values = append(values, meta)
		}
	}
	members, err := e.CompositeObjectsAt(page, path, selected)
	if err != nil {
		return err
	}
	var tableItems []tableMetadataItem
	var barcodeItems []barcodeMetadataItem
	for i, member := range members {
		scopePageID := e.richTextScopePageID(page, memberTemplateID(member, path))
		if err := e.putRichTextSnapshotInto(page, scopePageID, member.Object, values[i], &tableItems, &barcodeItems); err != nil {
			return err
		}
	}
	if err := e.putTableMetadataBatch(context.Background(), page, tableItems); err != nil {
		return err
	}
	return e.putBarcodeMetadataBatch(context.Background(), page, barcodeItems)
}

// prepareRichText 构造独立组合资源和不含字体编号的编辑标引，高度随排版内容自适应
// 入参: box 页面或局部编辑框, value 富文本
// 返回: GraphicObject 标准组合, richTextMetadata 标引, error 准备错误
func (e *Editor) prepareRichText(box Box, value RichText) (GraphicObject, richTextMetadata, error) {
	if err := value.Validate(); err != nil {
		return GraphicObject{}, richTextMetadata{}, err
	}
	if box.W <= 0 || box.H <= 0 {
		return GraphicObject{}, richTextMetadata{}, fmt.Errorf("rich text frame must be positive")
	}
	result, err := e.layoutRichText(value, box.W)
	if err != nil {
		return GraphicObject{}, richTextMetadata{}, err
	}
	return e.prepareRichTextFromLayout(box, value, result)
}

// prepareRichTextFromLayout 基于已完成的富文本排版结果构建标准复合对象与标引，避免重复排版
// 入参: box 目标外框, value 富文本内容, result 已计算的排版结果
// 返回: GraphicObject 标准组合, richTextMetadata 标引, error 准备错误
func (e *Editor) prepareRichTextFromLayout(box Box, value RichText, result richLayout) (GraphicObject, richTextMetadata, error) {
	box.W, box.H = result.width, result.bounds.Y+result.bounds.H
	padX, padY := -min(0, result.bounds.X), -min(0, result.bounds.Y)
	extent := Box{W: max(box.W, result.bounds.X+result.bounds.W) + padX, H: box.H + padY}
	if !finite(extent.W) || !finite(extent.H) || extent.W <= 0 || extent.H <= 0 {
		return GraphicObject{}, richTextMetadata{}, fmt.Errorf("rich text extent exceeds finite range")
	}
	if err := e.prepareSourceIDs(); err != nil {
		return GraphicObject{}, richTextMetadata{}, err
	}
	for i := range result.objects {
		if padX != 0 || padY != 0 {
			result.objects[i] = transformEditorMatrix(result.objects[i], TranslationMatrix(padX, padY))
		}
		if err := e.richTextColors(&result.objects[i]); err != nil {
			return GraphicObject{}, richTextMetadata{}, err
		}
		if result.objects[i].Type == "TextObject" && e.source != nil && len(e.pageScope) > 0 {
			mapped, _, err := e.promoteScopedResource(result.objects[i].TextObject.Font, "Font", e.pageScope, nil, true, make(map[string]bool))
			if err != nil {
				return GraphicObject{}, richTextMetadata{}, err
			}
			result.objects[i].TextObject.Font = mapped
		}
	}
	resource, digest, err := e.addOwnedVectorWithDigest(context.Background(), result.objects, extent.W, extent.H)
	if err != nil {
		return GraphicObject{}, richTextMetadata{}, err
	}
	meta := richTextMetadata{Version: 1, Value: cloneEditorData(value), Frame: Box{W: box.W, H: box.H}, Extent: extent, Offset: [2]float64{padX, padY}, Anchors: result.anchors, Digest: digest}
	for i := range meta.Value.Runs {
		meta.Value.Runs[i].Format.Font = ""
	}
	placement := richTextPlacement(meta, TranslationMatrix(box.X, box.Y))
	object := GraphicObject{Type: "CompositeObject", CompositeObject: &placement}
	object.CompositeObject.ResourceID = resource
	return object, meta, nil
}

// richTextEntry 从当前文档标引缓存定位对象，损坏项不降级为普通组合
// 入参: page 页面索引, id 组合标识
// 返回: richTextEntry 标引, error 缺失或损坏错误
func (e *Editor) richTextEntry(page int, id string) (richTextEntry, error) {
	return e.richTextEntryForTemplate(page, "", id)
}

// richTextEntryForTemplate 按模板优先或页面优先顺序从文档标引缓存定位富文本对象
// 入参: page 页面索引, templateID 优先匹配的模板标识，为空时按普通页优先, id 组合标识
// 返回: richTextEntry 标引, error 缺失或损坏错误
func (e *Editor) richTextEntryForTemplate(page int, templateID, id string) (richTextEntry, error) {
	if page < 0 || page >= len(e.pages) {
		return richTextEntry{}, ErrNotRichText
	}
	index := e.richTextMetadataIndex()
	if index.err != nil {
		return richTextEntry{}, index.err
	}
	if len(index.entries) == 0 {
		return richTextEntry{}, ErrNotRichText
	}
	objKey := editorResourceID(id)
	if objKey == "" || !index.hasObj[objKey] {
		return richTextEntry{}, ErrNotRichText
	}
	var entry richTextEntry
	ok := false
	lookupTemplateTree := func(roots []string) bool {
		if e.source == nil || e.source.document == nil {
			for _, tid := range roots {
				if key := editorResourceID(tid); key != "" {
					if candidate, exists := index.entries[key+"/"+objKey]; exists {
						entry, ok = candidate, true
						return true
					}
				}
			}
			return false
		}
		tplByID := make(map[string]TemplatePage, len(e.source.document.CommonData.TemplatePage))
		for _, def := range e.source.document.CommonData.TemplatePage {
			if key := editorResourceID(def.ID); key != "" {
				tplByID[key] = def
			}
		}
		seen := make(map[string]bool)
		queue := make([]string, 0, len(roots))
		for _, tid := range roots {
			if key := editorResourceID(tid); key != "" && !seen[key] {
				seen[key] = true
				queue = append(queue, key)
			}
		}
		for len(queue) != 0 {
			cur := queue[0]
			queue = queue[1:]
			if candidate, exists := index.entries[cur+"/"+objKey]; exists {
				entry, ok = candidate, true
				return true
			}
			def, exists := tplByID[cur]
			if !exists {
				continue
			}
			if header, err := e.source.reader.readPageHeaderContext(context.Background(), Page{ID: def.ID, BaseLoc: def.BaseLoc}); err == nil {
				for _, ref := range header.Template {
					if subKey := editorResourceID(ref.TemplateID); subKey != "" && !seen[subKey] {
						seen[subKey] = true
						queue = append(queue, subKey)
					}
				}
			}
		}
		return false
	}
	if templateID != "" {
		if !lookupTemplateTree([]string{templateID}) {
			entry, ok = index.entries[editorResourceID(e.pages[page].ID)+"/"+objKey]
		}
	} else {
		entry, ok = index.entries[editorResourceID(e.pages[page].ID)+"/"+objKey]
		if !ok {
			if templates, err := e.PageTemplates(page); err == nil && len(templates) != 0 {
				roots := make([]string, 0, len(templates))
				for _, tpl := range templates {
					roots = append(roots, tpl.TemplateID)
				}
				lookupTemplateTree(roots)
			}
		}
	}
	if !ok {
		return richTextEntry{}, ErrNotRichText
	}
	if entry.err != nil {
		return entry, entry.err
	}
	return entry, nil
}

// richTextMetadataIndex 按来源和修订缓存标引，仅读取标引文件，不生成Reader快照
// 返回: *richTextIndex 只读缓存
func (e *Editor) richTextMetadataIndex() *richTextIndex {
	if index := e.richIndex; index != nil && index.source == e.source && index.revision == e.revision {
		valid := len(index.remaps) == len(e.structureRemaps)
		for page, remaps := range e.structureRemaps {
			valid = valid && index.remaps[page] == len(remaps)
		}
		if valid {
			return index
		}
	}
	index := &richTextIndex{source: e.source, revision: e.revision, remaps: e.structureRemapStarts(), entries: make(map[string]richTextEntry), hasObj: make(map[string]bool), layouts: make(map[string]textLayoutEntry), objectLayouts: make(map[string]textLayoutEntry), ambiguousObjs: make(map[string]bool)}
	e.richIndex = index
	if e.source == nil {
		return index
	}
	tags, err := e.source.reader.CustomTags()
	if err != nil {
		index.err = err
		return index
	}
	for i, tag := range tags {
		if tag.TypeID == textTagType && tag.NameSpace == textNamespace {
			structure, err := e.source.reader.readStructureContext(context.Background(), tag)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					index.err = err
					return index
				}
				continue
			}
			root := structure.Root
			var plain textMetadata
			if root.Name != "Text" || root.Namespace != textNamespace || json.Unmarshal([]byte(root.Text), &plain) != nil || len(plain.Digest) != 64 || validateRichLayout(plain.Layout) != nil || !structureXMLText(plain.Text) {
				continue
			}
			for _, child := range root.Children {
				for _, ref := range child.References {
					pageKey := editorResourceID(ref.PageID)
					if pageKey == "" {
						continue
					}
					for _, id := range ref.ObjectIDs {
						objKey := editorResourceID(id)
						if objKey == "" {
							continue
						}
						entry := textLayoutEntry{index: i, metadata: plain}
						index.layouts[pageKey+"/"+objKey] = entry
						if prev, exists := index.objectLayouts[objKey]; exists && prev.metadata != plain {
							delete(index.objectLayouts, objKey)
							index.ambiguousObjs[objKey] = true
						} else if !index.ambiguousObjs[objKey] {
							index.objectLayouts[objKey] = entry
						}
					}
				}
			}
			continue
		}
		if tag.TypeID != richTextTagType || tag.NameSpace != richTextNamespace {
			continue
		}
		structure, err := e.source.reader.readStructureContext(context.Background(), tag)
		if err != nil {
			index.err = fmt.Errorf("rich text metadata: %w", err)
			return index
		}
		root := structure.Root
		if root.Name != "RichText" || root.Namespace != richTextNamespace {
			entry := richTextEntry{index: i, err: fmt.Errorf("invalid rich text metadata root")}
			for _, child := range root.Children {
				for _, ref := range child.References {
					for _, id := range ref.ObjectIDs {
						objKey := editorResourceID(id)
						key := editorResourceID(ref.PageID) + "/" + objKey
						index.entries[key] = entry
						if objKey != "" {
							index.hasObj[objKey] = true
						}
					}
				}
			}
			continue
		}
		if isRichTextAggregateRoot(root) {
			for _, item := range root.Children {
				entry := richTextEntry{index: i, aggregate: true}
				if item.Name != "Entry" || item.Namespace != richTextNamespace {
					entry.err = fmt.Errorf("invalid rich text metadata entry")
				} else {
					entry.err = parseRichTextMetadata(item.Text, &entry.metadata)
				}
				for _, child := range item.Children {
					for _, ref := range child.References {
						for _, id := range ref.ObjectIDs {
							objKey := editorResourceID(id)
							key := editorResourceID(ref.PageID) + "/" + objKey
							if _, exists := index.entries[key]; exists {
								entry.err = fmt.Errorf("ambiguous rich text metadata")
							}
							index.entries[key] = entry
							if objKey != "" {
								index.hasObj[objKey] = true
							}
						}
					}
				}
			}
			continue
		}
		entry := richTextEntry{index: i}
		entry.err = parseRichTextMetadata(root.Text, &entry.metadata)
		for _, child := range root.Children {
			for _, ref := range child.References {
				for _, id := range ref.ObjectIDs {
					objKey := editorResourceID(id)
					key := editorResourceID(ref.PageID) + "/" + objKey
					if _, exists := index.entries[key]; exists {
						entry.err = fmt.Errorf("ambiguous rich text metadata")
					}
					index.entries[key] = entry
					if objKey != "" {
						index.hasObj[objKey] = true
					}
				}
			}
		}
	}
	for page, remaps := range e.structureRemaps {
		for step, ids := range remaps {
			for from, to := range ids {
				if _, exists := index.entries[page+"/"+to]; !exists {
					if entry, ok := index.entries[page+"/"+from]; ok {
						if step >= e.source.structureStarts[entry.index][page] {
							index.entries[page+"/"+to] = entry
							if to != "" {
								index.hasObj[to] = true
							}
						}
					}
				}
				if _, exists := index.layouts[page+"/"+to]; !exists {
					if entry, ok := index.layouts[page+"/"+from]; ok {
						if step >= e.source.structureStarts[entry.index][page] {
							index.layouts[page+"/"+to] = entry
							if !index.ambiguousObjs[to] {
								if prev, has := index.objectLayouts[to]; has && prev.metadata != entry.metadata {
									delete(index.objectLayouts, to)
									index.ambiguousObjs[to] = true
								} else {
									index.objectLayouts[to] = entry
								}
							}
						}
					}
				}
			}
		}
	}
	return index
}

// putRichTextMetadata 添加或替换带有标准标引引用的富文本语义，新条目聚合到统一富文本标引文件
// 入参: page 页面索引, id 对象标识, meta 编辑信息, index 原入口或-1
// 返回: error 编码或提交错误
func (e *Editor) putRichTextMetadata(page int, id string, meta richTextMetadata, index int) error {
	return e.putRichTextMetadataForPage(page, e.pages[page].ID, id, meta, index)
}

// putRichTextMetadataForPage 按指定PageRef添加或替换富文本标引，支持模板标识与普通页标识
// 入参: page 页面索引, pageID 目标PageRef标识，为空使用当前页标识, id 对象标识, meta 编辑信息, index 原入口或-1
// 返回: error 编码或提交错误
func (e *Editor) putRichTextMetadataForPage(page int, pageID, id string, meta richTextMetadata, index int) error {
	if pageID == "" {
		pageID = e.pages[page].ID
	}
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	targetKey := editorResourceID(pageID)
	curPageKey := editorResourceID(e.pages[page].ID)
	if index >= 0 {
		if handled, err := e.updateRichTextAggregateMetadata(page, pageID, id, data, index); err != nil || handled {
			return err
		}
		root := StructureNode{Name: "RichText", Namespace: richTextNamespace, Text: string(data)}
		separate := false
		migrated := false
		err := e.editStructure(index, func(raw []byte, node *editorXML, tag CustomTag) ([]byte, error) {
			updated, err := rewriteStructureReferences(context.Background(), raw, tag, func(refPageID string, ids []string) (string, []string, error) {
				refKey := editorResourceID(refPageID)
				var remaining []string
				for _, objectID := range ids {
					matched := (refKey == targetKey || targetKey != curPageKey && refKey == curPageKey) && editorResourceID(objectID) == editorResourceID(id)
					if !matched {
						remaining = append(remaining, objectID)
						separate = true
					} else if refKey != targetKey {
						migrated = true
					}
				}
				return refPageID, remaining, nil
			})
			if err != nil || separate || migrated {
				return updated, err
			}
			return updateStructureNodeXML(raw, node, root)
		})
		if err != nil || !separate && !migrated {
			return err
		}
	}
	return e.appendRichTextAggregateMetadataBatch(context.Background(), []richTextMetadataItem{{page: page, pageID: pageID, id: id, payload: data}})
}

// findRichTextAggregateTag 查找并缓存当前文档的统一内部富文本聚合标引文件
// 入参: ctx 取消上下文, base 编辑包快照
// 返回: string 文件路径, int 标引序号, bool 是否存在, error 读取或取消错误
func (e *Editor) findRichTextAggregateTag(ctx context.Context, base *editorSource) (string, int, bool, error) {
	if base.richTextTagKnown {
		return base.richTextTagPath, base.richTextTagIndex, base.richTextTagPath != "", nil
	}
	tags, err := base.reader.CustomTagsContext(ctx)
	if err != nil {
		return "", -1, false, err
	}
	for i, tag := range tags {
		if tag.TypeID != richTextTagType || tag.NameSpace != richTextNamespace || tag.SchemaLoc != "" {
			continue
		}
		name := base.reader.ResPath(tag.FileLoc)
		raw, readErr := base.reader.readFileViewContext(ctx, name)
		if readErr != nil {
			continue
		}
		root, parseErr := parseEditorXMLContext(ctx, raw)
		if parseErr != nil || root.name.Local != "RichText" || root.name.Space != richTextNamespace {
			continue
		}
		isAggregate := false
		for _, child := range root.children {
			if child.name.Local == "Entry" && child.name.Space == richTextNamespace {
				isAggregate = true
				break
			}
		}
		if !isAggregate {
			continue
		}
		shared := false
		for j, other := range tags {
			if j != i && base.reader.ResPath(other.FileLoc) == name {
				shared = true
				break
			}
		}
		if shared {
			continue
		}
		base.richTextTagPath = name
		base.richTextTagIndex = i
		base.richTextTagKnown = true
		return name, i, true, nil
	}
	base.richTextTagPath = ""
	base.richTextTagIndex = -1
	base.richTextTagKnown = true
	return "", -1, false, nil
}

// invalidateCustomTagsCache 清除外部CustomTags清单的内存切片缓存，避免后续读取陈旧标引列表
func (e *Editor) invalidateCustomTagsCache() {
	if e.source == nil {
		return
	}
	if e.source.document != nil && strings.TrimSpace(e.source.document.CustomTags.Path) != "" {
		e.source.document.CustomTags.CustomTag = nil
	}
	if e.source.reader != nil && e.source.reader.doc != nil && strings.TrimSpace(e.source.reader.doc.CustomTags.Path) != "" {
		e.source.reader.doc.CustomTags.CustomTag = nil
	}
}

// updateRichTextTagCache 提交富文本聚合标引后按文档隔离策略同步路径缓存，避免版本或多文档写时复制后回写旧路径
// 入参: ctx 取消上下文, tagPath 提交前预期的标引路径, tagIndex 标引入口序号
func (e *Editor) updateRichTextTagCache(ctx context.Context, tagPath string, tagIndex int) {
	if e.source == nil || e.source.reader == nil {
		return
	}
	if !e.source.reader.currentVersioned() && e.source.reader.DocumentCount() <= 1 {
		e.source.richTextTagPath = tagPath
		e.source.richTextTagIndex = tagIndex
		e.source.richTextTagKnown = true
		return
	}
	e.invalidateCustomTagsCache()
	e.source.richTextTagPath = ""
	e.source.richTextTagIndex = -1
	e.source.richTextTagKnown = false
	tags, err := e.source.reader.CustomTagsContext(ctx)
	if err != nil || tagIndex < 0 || tagIndex >= len(tags) {
		return
	}
	tag := tags[tagIndex]
	if tag.TypeID != richTextTagType || tag.NameSpace != richTextNamespace || tag.SchemaLoc != "" {
		return
	}
	actual := e.source.reader.ResPath(tag.FileLoc)
	if actual == "" {
		return
	}
	for i, other := range tags {
		if i != tagIndex && e.source.reader.ResPath(other.FileLoc) == actual {
			return
		}
	}
	e.source.richTextTagPath = actual
	e.source.richTextTagIndex = tagIndex
	e.source.richTextTagKnown = true
}

// appendRichTextAggregateMetadataBatch 将多条富文本语义一次性追加到统一内部富文本标引文件
// 入参: ctx 取消Context, items 待写入的富文本标引条目
// 返回: error 编码或提交错误
func (e *Editor) appendRichTextAggregateMetadataBatch(ctx context.Context, items []richTextMetadataItem) error {
	if len(items) == 0 {
		return nil
	}
	base := e.source
	var err error
	if base == nil {
		base, err = e.importBaseContext(ctx)
		if err != nil {
			return err
		}
	}
	var fragBuf bytes.Buffer
	objects := make(map[string]map[string]bool, len(items))
	for _, item := range items {
		pageID := item.pageID
		if pageID == "" {
			pageID = e.pages[item.page].ID
		}
		fragment := encodeRichTextEntryFragment(pageID, item.id, item.payload)
		fragBuf.Write(fragment)
		pageKey := editorResourceID(pageID)
		if objects[pageKey] == nil {
			objects[pageKey] = make(map[string]bool)
		}
		objects[pageKey][editorResourceID(item.id)] = true
	}
	fragment := fragBuf.Bytes()
	tagPath, tagIndex, found, err := e.findRichTextAggregateTag(ctx, base)
	if err != nil {
		return err
	}
	if found {
		existing, err := e.readStructureTagMaterialized(ctx, base, tagIndex, tagPath)
		if err != nil {
			return err
		}
		updated, ok := appendNamespacedXMLBeforeClosing(existing, "RichText", richTextNamespace, fragment)
		if !ok {
			root, parseErr := parseEditorXMLContext(ctx, existing)
			if parseErr != nil {
				return parseErr
			}
			if root.open == root.end {
				updated = editorPatchXML(existing, []editorXMLPatch{editorXMLContent(existing, root, fragment)})
			} else {
				updated = editorPatchXML(existing, []editorXMLPatch{{root.close, root.close, fragment}})
			}
		}
		if err := e.commitStructurePartsContext(ctx, base, map[string][]byte{tagPath: updated}, objects, tagIndex, true); err != nil {
			return err
		}
		e.updateRichTextTagCache(ctx, tagPath, tagIndex)
		return nil
	}
	var docBuf bytes.Buffer
	docBuf.Grow(len(xml.Header) + len(richTextNamespace) + len(fragment) + 48)
	docBuf.WriteString(xml.Header)
	docBuf.WriteString(`<RichText xmlns="`)
	docBuf.WriteString(richTextNamespace)
	docBuf.WriteString(`">`)
	docBuf.Write(fragment)
	docBuf.WriteString("</RichText>")
	tagData := docBuf.Bytes()
	filePath := packageAvailableName(base.reader, nil, e.packageName("Tags/RichText.xml"))
	attrs := ofdAttrs{}
	attrs.add("TypeID", richTextTagType)
	attrs.add("NameSpace", richTextNamespace)
	if base.document.CustomTags.Path != "" && base.customTagCountReady {
		indexName := base.reader.ResPath(base.document.CustomTags.Path)
		if existing, readErr := base.reader.readFileViewContext(ctx, indexName); readErr == nil {
			entry, encErr := editorXMLContainer("CustomTag", attrs, editorXMLText("FileLoc", "/"+filePath))
			if encErr == nil {
				entry = bytes.TrimPrefix(entry, []byte(xml.Header))
				if patched, ok := appendOFDXMLBeforeClosing(existing, "CustomTags", entry); ok {
					idx := base.customTagCount
					parts := map[string][]byte{filePath: tagData, indexName: patched}
					if err := e.commitStructurePartsContext(ctx, base, parts, objects, idx, false); err != nil {
						return err
					}
					e.invalidateCustomTagsCache()
					if e.source != nil && e.source.reader != nil && !e.source.reader.currentVersioned() && e.source.reader.DocumentCount() <= 1 {
						e.source.customTagCount = idx + 1
						e.source.customTagCountReady = true
					}
					e.updateRichTextTagCache(ctx, filePath, idx)
					return nil
				}
			}
		}
	}
	name, indexData, container, entries, err := editorStructureIndexContext(ctx, base, nil)
	if err != nil {
		return err
	}
	entry, err := container.containerXML("CustomTag", attrs, container.textXML("FileLoc", "/"+filePath))
	if err != nil {
		return err
	}
	parts := map[string][]byte{filePath: tagData}
	if container.open != container.end {
		entry = append(bytes.Clone(indexData[container.open:container.close]), entry...)
	}
	parts[name] = editorPatchXML(indexData, []editorXMLPatch{editorXMLContent(indexData, container, entry)})
	if base.document.CustomTags.Path == "" && name != base.reader.documentRoot {
		docName := base.reader.documentRoot
		docData, err := base.reader.readFileViewContext(ctx, docName)
		if err != nil {
			return err
		}
		doc, err := parseEditorXMLContext(ctx, docData)
		if err != nil {
			return err
		}
		parts[docName], err = editorXMLSetText(docData, doc, [][2]string{{"CustomTags", "/" + name}})
		if err != nil {
			return err
		}
	}
	idx := len(entries)
	if err := e.commitStructurePartsContext(ctx, base, parts, objects, idx, false); err != nil {
		return err
	}
	e.invalidateCustomTagsCache()
	if e.source != nil && e.source.reader != nil && !e.source.reader.currentVersioned() && e.source.reader.DocumentCount() <= 1 {
		e.source.customTagCount = idx + 1
		e.source.customTagCountReady = true
	}
	e.updateRichTextTagCache(ctx, filePath, idx)
	return nil
}

// updateRichTextAggregateMetadata 更新聚合富文本标引文件中的指定条目，共享引用时自动拆出独立条目
// 入参: page 页面索引, pageID 目标PageRef标识，为空使用页面标识, id 对象标识, payload 新元数据JSON, index 标引入口序号
// 返回: bool 是否由聚合格式处理, error 读取或提交错误
func (e *Editor) updateRichTextAggregateMetadata(page int, pageID, id string, payload []byte, index int) (bool, error) {
	if e.source == nil {
		return false, nil
	}
	ctx := context.Background()
	tags, err := e.source.reader.CustomTagsContext(ctx)
	if err != nil || index < 0 || index >= len(tags) {
		return false, err
	}
	tag := tags[index]
	name := e.source.reader.ResPath(tag.FileLoc)
	raw, err := e.readStructureTagMaterialized(ctx, e.source, index, name)
	if err != nil {
		return false, err
	}
	root, err := parseEditorXMLContext(ctx, raw)
	if err != nil {
		return false, err
	}
	hasEntry := false
	for _, child := range root.children {
		if child.name.Local == "Entry" && child.name.Space == richTextNamespace {
			hasEntry = true
			break
		}
	}
	if !hasEntry {
		return false, nil
	}
	if pageID == "" {
		pageID = e.pages[page].ID
	}
	curPageKey := editorResourceID(e.pages[page].ID)
	targetPage, targetObj := editorResourceID(pageID), editorResourceID(id)
	fragment := encodeRichTextEntryFragment(pageID, id, payload)
	var patches []editorXMLPatch
	matched := false
	separated := false
	for _, entryNode := range root.children {
		if entryNode.name.Local != "Entry" || entryNode.name.Space != richTextNamespace {
			continue
		}
		var refPatches []editorXMLPatch
		hasTarget, hasOther := false, false
		for _, child := range entryNode.children {
			if child.name.Local != "ObjectRef" || child.name.Space != richTextNamespace {
				continue
			}
			refPage := child.attr("PageRef")
			refKey := editorResourceID(refPage)
			ids := structureObjectIDs(editorImportText(raw, child))
			var kept []string
			changed := false
			for _, objID := range ids {
				if (refKey == targetPage || targetPage != curPageKey && refKey == curPageKey) && editorResourceID(objID) == targetObj {
					hasTarget = true
					changed = true
				} else {
					hasOther = true
					kept = append(kept, objID)
				}
			}
			if changed {
				if len(kept) == 0 {
					refPatches = append(refPatches, editorXMLPatch{start: child.start, end: child.end})
				} else {
					refPatches = append(refPatches, editorXMLContent(raw, child, []byte(strings.Join(kept, ","))))
				}
			}
		}
		if !hasTarget {
			continue
		}
		matched = true
		if !hasOther {
			patches = append(patches, editorXMLPatch{start: entryNode.start, end: entryNode.end, data: fragment})
		} else {
			patches = append(patches, refPatches...)
			separated = true
		}
	}
	if !matched || separated {
		patches = append(patches, editorXMLPatch{start: root.close, end: root.close, data: fragment})
	}
	updated := editorPatchXML(raw, patches)
	parts := make(map[string][]byte)
	name, err = e.isolateSharedTagFile(ctx, tags, index, name, "Tags/RichText.xml", parts)
	if err != nil {
		return true, err
	}
	parts[name] = updated
	objects := map[string]map[string]bool{targetPage: {targetObj: true}}
	if err := e.commitStructurePartsContext(ctx, e.source, parts, objects, index, true); err != nil {
		return true, err
	}
	e.updateRichTextTagCache(ctx, name, index)
	return true, nil
}

// deleteRichTextMetadata 删除单个富文本标引引用，共享非聚合与聚合标引均仅剔除目标并在清空时移除入口
// 入参: page 页面索引, id 对象标识, entry 目标富文本标引记录
// 返回: error 删除或提交错误
func (e *Editor) deleteRichTextMetadata(page int, id string, entry richTextEntry) error {
	targetPage, targetObj := editorResourceID(e.pages[page].ID), editorResourceID(id)
	if !entry.aggregate {
		empty := false
		if err := e.editStructure(entry.index, func(raw []byte, _ *editorXML, tag CustomTag) ([]byte, error) {
			kept := 0
			updated, err := rewriteStructureReferences(context.Background(), raw, tag, func(pageID string, ids []string) (string, []string, error) {
				if editorResourceID(pageID) != targetPage {
					kept += len(ids)
					return pageID, ids, nil
				}
				var remaining []string
				for _, objectID := range ids {
					if editorResourceID(objectID) != targetObj {
						remaining = append(remaining, objectID)
					}
				}
				kept += len(remaining)
				return pageID, remaining, nil
			})
			if err != nil {
				return nil, err
			}
			if kept == 0 {
				empty = true
				return raw, nil
			}
			return updated, nil
		}); err != nil {
			return err
		}
		if empty {
			if err := e.DeleteStructure(entry.index); err != nil {
				return err
			}
			e.invalidateCustomTagsCache()
		}
		return nil
	}
	ctx := context.Background()
	tags, err := e.source.reader.CustomTagsContext(ctx)
	if err != nil || entry.index < 0 || entry.index >= len(tags) {
		return err
	}
	tag := tags[entry.index]
	name := e.source.reader.ResPath(tag.FileLoc)
	raw, err := e.readStructureTagMaterialized(ctx, e.source, entry.index, name)
	if err != nil {
		return err
	}
	root, err := parseEditorXMLContext(ctx, raw)
	if err != nil {
		return err
	}
	var patches []editorXMLPatch
	remainingEntries := 0
	for _, entryNode := range root.children {
		if entryNode.name.Local != "Entry" || entryNode.name.Space != richTextNamespace {
			continue
		}
		var refPatches []editorXMLPatch
		hasTarget, hasOther := false, false
		for _, child := range entryNode.children {
			if child.name.Local != "ObjectRef" || child.name.Space != richTextNamespace {
				continue
			}
			refPage := child.attr("PageRef")
			ids := structureObjectIDs(editorImportText(raw, child))
			var kept []string
			changed := false
			for _, objID := range ids {
				if editorResourceID(refPage) == targetPage && editorResourceID(objID) == targetObj {
					hasTarget = true
					changed = true
				} else {
					hasOther = true
					kept = append(kept, objID)
				}
			}
			if changed {
				if len(kept) == 0 {
					refPatches = append(refPatches, editorXMLPatch{start: child.start, end: child.end})
				} else {
					refPatches = append(refPatches, editorXMLContent(raw, child, []byte(strings.Join(kept, ","))))
				}
			}
		}
		if !hasTarget {
			remainingEntries++
			continue
		}
		if !hasOther {
			patches = append(patches, editorXMLPatch{start: entryNode.start, end: entryNode.end})
		} else {
			patches = append(patches, refPatches...)
			remainingEntries++
		}
	}
	if remainingEntries == 0 {
		if err := e.DeleteStructure(entry.index); err != nil {
			return err
		}
		e.invalidateCustomTagsCache()
		return nil
	}
	if len(patches) == 0 {
		return nil
	}
	updated := editorPatchXML(raw, patches)
	parts := make(map[string][]byte)
	name, err = e.isolateSharedTagFile(ctx, tags, entry.index, name, "Tags/RichText.xml", parts)
	if err != nil {
		return err
	}
	parts[name] = updated
	if err := e.commitStructurePartsContext(ctx, e.source, parts, nil, entry.index, true); err != nil {
		return err
	}
	e.updateRichTextTagCache(ctx, name, entry.index)
	return nil
}

// lookupTextLayout 按页面标识、图元标识及定位摘要匹配普通文字排版语义
// 入参: pageID 页面标识，为空时按无歧义图元标识匹配, objectID 图元标识, digest 文字定位摘要
// 返回: *textLayout 独立排版语义，无匹配或摘要变化时返回nil
func (e *Editor) lookupTextLayout(pageID, objectID, digest string) *textLayout {
	if e == nil || digest == "" {
		return nil
	}
	objKey := editorResourceID(objectID)
	if objKey == "" {
		return nil
	}
	index := e.richTextMetadataIndex()
	if index == nil || len(index.layouts) == 0 {
		return nil
	}
	pageKey := editorResourceID(pageID)
	if pageKey != "" {
		if entry, ok := index.layouts[pageKey+"/"+objKey]; ok && entry.metadata.Digest == digest {
			meta := entry.metadata
			return &textLayout{value: meta.Text, options: meta.Layout, autoWidth: meta.AutoWidth}
		}
	}
	if entry, ok := index.objectLayouts[objKey]; ok && entry.metadata.Digest == digest {
		meta := entry.metadata
		return &textLayout{value: meta.Text, options: meta.Layout, autoWidth: meta.AutoWidth}
	}
	if pageKey == "" && index.ambiguousObjs[objKey] {
		suffix := "/" + objKey
		var matched textMetadata
		found := false
		for key, entry := range index.layouts {
			if strings.HasSuffix(key, suffix) && entry.metadata.Digest == digest {
				if found && matched != entry.metadata {
					return nil
				}
				matched, found = entry.metadata, true
			}
		}
		if found {
			return &textLayout{value: matched.Text, options: matched.Layout, autoWidth: matched.AutoWidth}
		}
	}
	return nil
}

// textLayoutOrigin 计算复合容器内已知排版文字的局部基线起点，字体暂不可用时回退首段定位坐标
// 入参: text 文字图元
// 返回: [2]float64 基线起点坐标, error 坐标或排版校验错误
func (e *Editor) textLayoutOrigin(text TextObject) ([2]float64, error) {
	if len(text.TextCode) == 0 {
		return [2]float64{}, fmt.Errorf("text codes are empty")
	}
	y, err := strconv.ParseFloat(text.TextCode[0].Y, 64)
	if err != nil || !finite(y) {
		return [2]float64{}, fmt.Errorf("invalid text baseline")
	}
	dx, _, offsetErr := e.richPlainOffset(text)
	if offsetErr == nil {
		return [2]float64{dx, y}, nil
	}
	if editReason(offsetErr) != EditFontUnavailable {
		return [2]float64{}, offsetErr
	}
	x, xErr := strconv.ParseFloat(text.TextCode[0].X, 64)
	if xErr != nil || !finite(x) {
		return [2]float64{}, offsetErr
	}
	return [2]float64{x, y}, nil
}

// restoreCompositeNodeTextLayout 在展开复合或注解节点时按需恢复文字排版语义与会话状态
// 入参: n 复合成员节点
func (e *Editor) restoreCompositeNodeTextLayout(n *editorCompositeNode) {
	if e == nil || n == nil || n.object.Type != "TextObject" {
		return
	}
	id := editorObjectID(n.object)
	if id == "" {
		return
	}
	if state, ok := n.states[id]; ok && state.layout != nil {
		n.object.TextObject.layout = state.layout
		return
	}
	if state, ok := resourceValue(n.states, id); ok && state.layout != nil {
		n.object.TextObject.layout = state.layout
		n.states[id] = state
		return
	}
	layout := n.object.TextObject.layout
	if layout == nil {
		layout = e.lookupTextLayout(n.pageID, id, n.object.TextObject.textDigest())
	}
	if layout == nil {
		return
	}
	n.object.TextObject.layout = layout
	if n.states == nil {
		n.states = make(map[string]editorCompositeState)
	}
	state := n.states[id]
	state.layout = layout
	if origin, err := e.textLayoutOrigin(*n.object.TextObject); err == nil {
		state.origin = origin
	}
	n.states[id] = state
}

// collectCompositeStates 汇总复合对象及其引用的会话资源内部的全部成员编辑状态
// 入参: obj 复合对象
// 返回: map[string]editorCompositeState 合并后的成员状态
func (e *Editor) collectCompositeStates(obj CompositeObject) map[string]editorCompositeState {
	var result map[string]editorCompositeState
	visiting := make(map[string]bool)
	var visitComposite func(CompositeObject)
	var visitUnit func(CompositeGraphicUnit)
	visitComposite = func(cur CompositeObject) {
		if len(cur.states) != 0 {
			if result == nil {
				result = make(map[string]editorCompositeState)
			}
			maps.Copy(result, cur.states)
		}
		if cur.ResourceID != "" {
			key := editorResourceID(cur.ResourceID)
			if key == "" {
				key = cur.ResourceID
			}
			if !visiting[key] {
				visiting[key] = true
				for _, resource := range e.resources {
					if sameResourceID(resource.composite, cur.ResourceID) && len(resource.states) != 0 {
						if result == nil {
							result = make(map[string]editorCompositeState)
						}
						maps.Copy(result, resource.states)
						break
					}
				}
				if def, err := e.compositeDefinition(cur.ResourceID); err == nil && def.unit != nil {
					visitUnit(*def.unit)
				}
				delete(visiting, key)
			}
		}
	}
	visitUnit = func(unit CompositeGraphicUnit) {
		for child := range unit.objects() {
			if child.Type == "CompositeObject" {
				visitComposite(*child.CompositeObject)
			}
		}
	}
	visitComposite(obj)
	return result
}

// restorePageTextLayouts 从普通文字自定义标引恢复页面内顶层、内联复合及外部复合资源的文字排版元数据
// 入参: page 已解析页面内容
func (e *Editor) restorePageTextLayouts(page *PageContent) {
	if e == nil || page == nil || page.ID == "" {
		return
	}
	index := e.richTextMetadataIndex()
	if index == nil || len(index.layouts) == 0 {
		return
	}
	for i := range page.Content.Layer {
		for j := range page.Content.Layer[i].Objects {
			e.restoreObjectTextLayouts(page.ID, &page.Content.Layer[i].Objects[j], nil)
		}
	}
}

// restoreObjectTextLayouts 递归恢复单个图元及嵌套复合资源的文字排版元数据
// 入参: pageID 页面标识, object 目标图元, reverseIDs 解组编号反向映射，可为nil
func (e *Editor) restoreObjectTextLayouts(pageID string, object *GraphicObject, reverseIDs map[string]string) {
	lookup := func(id, digest string) *textLayout {
		if layout := e.lookupTextLayout(pageID, id, digest); layout != nil {
			return layout
		}
		cur := editorResourceID(id)
		seen := make(map[string]bool)
		for cur != "" && !seen[cur] {
			seen[cur] = true
			prev := reverseIDs[cur]
			if prev == "" {
				break
			}
			if layout := e.lookupTextLayout(pageID, prev, digest); layout != nil {
				return layout
			}
			cur = prev
		}
		return nil
	}
	switch object.Type {
	case "TextObject":
		if object.TextObject.layout == nil {
			object.TextObject.layout = lookup(object.TextObject.ID, object.TextObject.textDigest())
		}
	case "CompositeObject":
		states := maps.Clone(object.CompositeObject.states)
		recordText := func(text *TextObject) {
			if text.ID == "" {
				return
			}
			if st, ok := resourceValue(states, text.ID); ok && st.layout != nil {
				text.layout = st.layout
				return
			}
			layout := text.layout
			if layout == nil {
				layout = lookup(text.ID, text.textDigest())
			}
			if layout == nil {
				return
			}
			text.layout = layout
			if states == nil {
				states = make(map[string]editorCompositeState)
			}
			st := states[text.ID]
			st.layout = layout
			if origin, err := e.textLayoutOrigin(*text); err == nil {
				st.origin = origin
			}
			states[text.ID] = st
		}
		visiting := make(map[string]bool)
		var visitObject func(*CompositeObject)
		var visitUnit func(*CompositeGraphicUnit)
		visitObject = func(comp *CompositeObject) {
			if comp.ResourceID == "" {
				return
			}
			resKey := editorResourceID(comp.ResourceID)
			if resKey == "" {
				resKey = comp.ResourceID
			}
			if visiting[resKey] {
				return
			}
			visiting[resKey] = true
			for _, res := range e.resources {
				if sameResourceID(res.composite, comp.ResourceID) && len(res.states) != 0 {
					if states == nil {
						states = make(map[string]editorCompositeState)
					}
					for k, v := range res.states {
						if _, exists := states[k]; !exists {
							states[k] = v
						}
					}
					break
				}
			}
			if def, err := e.compositeDefinition(comp.ResourceID); err == nil && def.unit != nil {
				visitUnit(def.unit)
			}
			delete(visiting, resKey)
		}
		visitUnit = func(unit *CompositeGraphicUnit) {
			for i := range unit.Objects {
				switch unit.Objects[i].Type {
				case "TextObject":
					recordText(unit.Objects[i].TextObject)
				case "CompositeObject":
					visitObject(unit.Objects[i].CompositeObject)
				}
			}
			for i := range unit.TextObject {
				recordText(&unit.TextObject[i])
			}
			for i := range unit.CompositeObject {
				visitObject(&unit.CompositeObject[i])
			}
		}
		visitObject(object.CompositeObject)
		if len(states) != 0 {
			object.CompositeObject.states = states
		}
	}
}

// restoreUngroupedLayouts 恢复解组展开后的顶层文字及嵌套复合对象的排版语义
// 入参: pageID 页面标识, objects 展开后的图元切片, remaps 解组编号迁移记录
func (e *Editor) restoreUngroupedLayouts(pageID string, objects []GraphicObject, remaps []map[string]string) {
	if e == nil || len(objects) == 0 {
		return
	}
	var reverse map[string]string
	for _, m := range remaps {
		for from, to := range m {
			fromKey, toKey := editorResourceID(from), editorResourceID(to)
			if fromKey != "" && toKey != "" && fromKey != toKey {
				if reverse == nil {
					reverse = make(map[string]string)
				}
				reverse[toKey] = fromKey
			}
		}
	}
	for i := range objects {
		e.restoreObjectTextLayouts(pageID, &objects[i], reverse)
	}
}

// collectTextLayoutGroups 按编码内容聚合页面图层、复合单元资源、模板页及注释外观中普通文字的排版语义引用
// 入参: ctx 取消上下文, pages 页面列表, collectPages 仅收集指定页面标识集合，nil表示全部页面
// 返回: []textLayoutGroup 聚合标引组, error 编码或取消错误
func (e *Editor) collectTextLayoutGroups(ctx context.Context, pages []PageContent, collectPages map[string]bool) ([]textLayoutGroup, error) {
	var groups []textLayoutGroup
	groupIndex := make(map[string]int)
	seenRef := make(map[string]bool)
	recordText := func(pageID string, obj TextObject, layout *textLayout) error {
		if obj.ID == "" || layout == nil {
			return nil
		}
		pageKey, objKey := editorResourceID(pageID), editorResourceID(obj.ID)
		if pageKey == "" || objKey == "" || seenRef[pageKey+"/"+objKey] {
			return nil
		}
		obj.layout = layout
		meta, err := obj.textMetadata()
		if err != nil || meta == "" {
			return err
		}
		seenRef[pageKey+"/"+objKey] = true
		idx, ok := groupIndex[meta]
		if !ok {
			idx = len(groups)
			groupIndex[meta] = idx
			groups = append(groups, textLayoutGroup{metadata: meta})
		}
		refs := &groups[idx].refs
		if len(*refs) > 0 && (*refs)[len(*refs)-1].PageID == pageID {
			(*refs)[len(*refs)-1].ObjectIDs = append((*refs)[len(*refs)-1].ObjectIDs, obj.ID)
		} else {
			*refs = append(*refs, StructureReference{PageID: pageID, ObjectIDs: []string{obj.ID}})
		}
		return nil
	}
	var visitComposite func(string, string, CompositeObject, map[string]editorCompositeState, map[string]bool) error
	var visitUnit func(string, string, CompositeGraphicUnit, map[string]editorCompositeState, map[string]bool) error
	visitComposite = func(pageID, altPageID string, comp CompositeObject, inherited map[string]editorCompositeState, visiting map[string]bool) error {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		states := inherited
		if len(comp.states) != 0 {
			states = maps.Clone(inherited)
			if states == nil {
				states = make(map[string]editorCompositeState, len(comp.states))
			}
			maps.Copy(states, comp.states)
		}
		if comp.ResourceID != "" && e != nil {
			resKey := editorResourceID(comp.ResourceID)
			if resKey == "" {
				resKey = comp.ResourceID
			}
			if !visiting[resKey] {
				visiting[resKey] = true
				resStates := states
				for _, res := range e.resources {
					if sameResourceID(res.composite, comp.ResourceID) && len(res.states) != 0 {
						resStates = maps.Clone(states)
						if resStates == nil {
							resStates = make(map[string]editorCompositeState, len(res.states))
						}
						maps.Copy(resStates, res.states)
						break
					}
				}
				if def, err := e.compositeDefinition(comp.ResourceID); err == nil && def.unit != nil {
					if err := visitUnit(pageID, altPageID, *def.unit, resStates, visiting); err != nil {
						delete(visiting, resKey)
						return err
					}
				}
				delete(visiting, resKey)
			}
		}
		return nil
	}
	visitUnit = func(pageID, altPageID string, unit CompositeGraphicUnit, states map[string]editorCompositeState, visiting map[string]bool) error {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		for child := range unit.objects() {
			switch child.Type {
			case "TextObject":
				layout := child.TextObject.layout
				if layout == nil {
					if st, ok := resourceValue(states, child.TextObject.ID); ok && st.layout != nil {
						layout = st.layout
					}
				}
				if layout == nil && e != nil {
					digest := child.TextObject.textDigest()
					layout = e.lookupTextLayout(pageID, child.TextObject.ID, digest)
					if layout == nil && altPageID != "" {
						layout = e.lookupTextLayout(altPageID, child.TextObject.ID, digest)
					}
				}
				if err := recordText(pageID, *child.TextObject, layout); err != nil {
					return err
				}
			case "CompositeObject":
				if err := visitComposite(pageID, altPageID, *child.CompositeObject, states, visiting); err != nil {
					return err
				}
			}
		}
		return nil
	}
	hasIndexedLayouts := false
	if e != nil {
		if idx := e.richTextMetadataIndex(); idx != nil && len(idx.layouts) > 0 {
			hasIndexedLayouts = true
		}
	}
	visitObjects := func(pageID, altPageID string, objects []GraphicObject, states map[string]editorCompositeState) error {
		for i := range objects {
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			switch objects[i].Type {
			case "TextObject":
				layout := objects[i].TextObject.layout
				if layout == nil && objects[i].state != nil && objects[i].state.layout != nil {
					layout = objects[i].state.layout
				}
				if layout == nil && len(states) != 0 {
					if st, ok := resourceValue(states, objects[i].TextObject.ID); ok && st.layout != nil {
						layout = st.layout
					}
				}
				if layout == nil && hasIndexedLayouts {
					digest := objects[i].TextObject.textDigest()
					layout = e.lookupTextLayout(pageID, objects[i].TextObject.ID, digest)
					if layout == nil && altPageID != "" {
						layout = e.lookupTextLayout(altPageID, objects[i].TextObject.ID, digest)
					}
				}
				if err := recordText(pageID, *objects[i].TextObject, layout); err != nil {
					return err
				}
			case "CompositeObject":
				compStates := objects[i].CompositeObject.states
				if len(compStates) == 0 && len(states) != 0 {
					compStates = states
				}
				if err := visitComposite(pageID, altPageID, *objects[i].CompositeObject, compStates, make(map[string]bool)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	var annotReader *Reader
	var cachedTemplates map[string]*PageContent
	for _, page := range pages {
		if page.ID == "" {
			continue
		}
		pageKey := editorResourceID(page.ID)
		if collectPages != nil && !collectPages[pageKey] {
			continue
		}
		for _, layer := range page.Content.Layer {
			if err := visitObjects(page.ID, "", layer.Objects, nil); err != nil {
				return nil, err
			}
		}
		pageTemplates := page.Template
		if len(pageTemplates) == 0 && e != nil && e.source != nil {
			if src := e.source.page(page.ID); src != nil && src.original == nil {
				readCtx := ctx
				if readCtx == nil {
					readCtx = context.Background()
				}
				header, hdrErr := e.source.reader.readPageHeaderContext(readCtx, src.ref)
				if hdrErr != nil {
					if readCtx.Err() != nil {
						return nil, readCtx.Err()
					}
				} else {
					pageTemplates = header.Template
				}
			}
		}
		if e != nil && e.source != nil && len(pageTemplates) != 0 {
			for _, tplRef := range pageTemplates {
				tplKey := editorResourceID(tplRef.TemplateID)
				if tplKey == "" {
					continue
				}
				var tplContent *PageContent
				if cachedTemplates != nil {
					tplContent = cachedTemplates[tplKey]
				}
				var tplID string
				for _, def := range e.source.document.CommonData.TemplatePage {
					if editorResourceID(def.ID) == tplKey {
						tplID = def.ID
						if tplContent == nil {
							readCtx := ctx
							if readCtx == nil {
								readCtx = context.Background()
							}
							if loaded, err := e.source.reader.PageContentContext(readCtx, Page{ID: def.ID, BaseLoc: def.BaseLoc}); err == nil {
								tplContent = loaded
								if cachedTemplates == nil {
									cachedTemplates = make(map[string]*PageContent)
								}
								cachedTemplates[tplKey] = tplContent
							}
						}
						break
					}
				}
				if tplContent != nil {
					tplStates := e.source.templateStates[tplKey]
					if tplStates == nil && tplID != "" {
						tplStates = e.source.templateStates[tplID]
					}
					for _, layer := range tplContent.Content.Layer {
						if err := visitObjects(page.ID, tplID, layer.Objects, tplStates); err != nil {
							return nil, err
						}
					}
				}
			}
		}
		if e != nil && e.source != nil && (len(e.source.reader.annots[page.ID]) != 0 || len(e.source.reader.pageAnnotFiles) != 0 || e.source.document.Annotations != "") {
			annots := e.source.reader.annots[page.ID]
			if !e.source.reader.pageAnnotsLoaded[page.ID] {
				if annotReader == nil {
					annotReader = cloneEditorReader(e.source.reader)
				}
				readCtx := ctx
				if readCtx == nil {
					readCtx = context.Background()
				}
				annots, _ = annotReader.pageAnnotationsContext(readCtx, page.ID)
			}
			for _, annot := range annots {
				if annot.Appearance == nil {
					continue
				}
				annotStates := e.source.annotationStates[page.ID+"/"+editorResourceID(annot.ID)]
				if annotStates == nil {
					annotStates = e.source.annotationStates[page.ID+"/"+annot.ID]
				}
				unit := CompositeGraphicUnit{
					Objects:         annot.Appearance.Objects,
					TextObject:      annot.Appearance.TextObject,
					PathObject:      annot.Appearance.PathObject,
					ImageObject:     annot.Appearance.ImageObject,
					CompositeObject: annot.Appearance.CompositeObject,
				}
				if err := visitUnit(page.ID, "", unit, annotStates, make(map[string]bool)); err != nil {
					return nil, err
				}
			}
		}
	}
	return groups, nil
}

// syncSourceTextMetadata 将已加载页面与已修改注释的普通文字排版语义同步写入输出条目，并返回淘汰的旧标引路径
// 入参: ctx 取消上下文, parts 本次输出条目映射
// 返回: map[string]bool 已淘汰的原包旧标引路径, error 读取、编码或解析错误
func (e *Editor) syncSourceTextMetadata(ctx context.Context, parts map[string][]byte) (map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.source == nil {
		return nil, nil
	}
	activePages := make(map[string]bool, len(e.pages))
	loadedPages := make(map[string]bool, len(e.pages)+len(e.removedPages))
	for _, page := range e.pages {
		pageKey := editorResourceID(page.ID)
		activePages[pageKey] = true
		src := e.source.page(page.ID)
		if src == nil || src.original != nil {
			loadedPages[pageKey] = true
		}
	}
	var sourceTemplates []TemplatePage
	if e.source.document != nil {
		sourceTemplates = e.source.document.CommonData.TemplatePage
	} else if e.source.reader != nil {
		sourceTemplates = e.source.reader.currentTemplates()
	}
	activeTemplates := make(map[string]bool, len(sourceTemplates))
	for _, tpl := range sourceTemplates {
		if key := editorResourceID(tpl.ID); key != "" {
			activeTemplates[key] = true
		}
	}
	e.source.forEachPage(func(pageID string, _ *editorSourcePage) bool {
		if key := editorResourceID(pageID); key != "" && !activePages[key] {
			loadedPages[key] = true
		}
		return true
	})
	for pageID, removed := range e.removedPages {
		if removed {
			if key := editorResourceID(pageID); key != "" {
				loadedPages[key] = true
			}
		}
	}
	collectPages := maps.Clone(loadedPages)
	annotChangedPages := make(map[string]bool)
	for pageID := range e.source.annotationPages {
		if key := editorResourceID(pageID); key != "" && activePages[key] {
			collectPages[key] = true
			annotChangedPages[key] = true
		}
	}
	for stateKey := range e.source.annotationStates {
		if slash := strings.IndexByte(stateKey, '/'); slash > 0 {
			if key := editorResourceID(stateKey[:slash]); key != "" && activePages[key] {
				collectPages[key] = true
				annotChangedPages[key] = true
			}
		}
	}
	dirtyTemplates := make(map[string]bool, len(e.source.templateStates))
	for key := range e.source.templateStates {
		dirtyTemplates[key] = true
	}
	if e.source.document != nil && e.source.reader != nil {
		dirtyPaths := make(map[string]bool, len(parts))
		for name := range parts {
			dirtyPaths[cleanPackagePath(e.source.reader.resolvePackagePath(name))] = true
		}
		for name, data := range e.source.reader.files {
			clean := cleanPackagePath(e.source.reader.resolvePackagePath(name))
			if initial, ok := e.source.initialFiles[clean]; !ok || !sameByteSlice(initial, data) {
				dirtyPaths[clean] = true
			}
		}
		if len(dirtyPaths) != 0 {
			for _, tpl := range e.source.document.CommonData.TemplatePage {
				tplPath := cleanPackagePath(e.source.reader.resolvePackagePath(e.source.reader.ResPath(tpl.BaseLoc)))
				if dirtyPaths[tplPath] {
					dirtyTemplates[templateStateKey(tpl.ID)] = true
				}
			}
		}
	}
	templateChangedPages := make(map[string]bool)
	if len(dirtyTemplates) != 0 {
		for _, page := range e.pages {
			pageKey := editorResourceID(page.ID)
			if pageKey == "" || !activePages[pageKey] {
				continue
			}
			templates := page.Template
			if len(templates) == 0 {
				if src := e.source.page(page.ID); src != nil && src.original == nil {
					header, hdrErr := e.source.reader.readPageHeaderContext(ctx, src.ref)
					if hdrErr != nil {
						if ctx.Err() != nil {
							return nil, ctx.Err()
						}
					} else {
						templates = header.Template
					}
				}
			}
			for _, tplRef := range templates {
				if dirtyTemplates[templateStateKey(tplRef.TemplateID)] {
					collectPages[pageKey] = true
					templateChangedPages[pageKey] = true
					break
				}
			}
		}
	}
	groups, err := e.collectTextLayoutGroups(ctx, e.pages, collectPages)
	if err != nil {
		return nil, err
	}
	collectedObjects := make(map[string]map[string]bool)
	for _, group := range groups {
		for _, ref := range group.refs {
			pKey := editorResourceID(ref.PageID)
			if collectedObjects[pKey] == nil {
				collectedObjects[pKey] = make(map[string]bool)
			}
			for _, id := range ref.ObjectIDs {
				collectedObjects[pKey][editorResourceID(id)] = true
			}
		}
	}
	existing := e.richTextMetadataIndex()
	hasExistingTouched := false
	if existing != nil {
		for key := range existing.layouts {
			if slash := strings.IndexByte(key, '/'); slash > 0 {
				pKey := key[:slash]
				if loadedPages[pKey] || annotChangedPages[pKey] || templateChangedPages[pKey] || dirtyTemplates[pKey] || (!activePages[pKey] && !activeTemplates[pKey]) || e.pruneComposites {
					hasExistingTouched = true
					break
				}
			}
		}
	}
	if len(groups) == 0 && !hasExistingTouched {
		return e.collectRetiredBarcodeTags(ctx, parts, nil)
	}
	indexName, indexData, container, entries, err := editorStructureIndexContext(ctx, e.source, parts)
	if err != nil {
		return nil, err
	}
	pathCounts := make(map[string]int, len(entries))
	for _, entry := range entries {
		if locNode := entry.child("FileLoc"); locNode != nil {
			if locText := strings.TrimSpace(editorImportText(indexData, locNode)); locText != "" {
				pathCounts[cleanPackagePath(resolveResourcePath(indexName, "", locText))]++
			}
		}
	}
	var patches []editorXMLPatch
	var retired map[string]bool
	var liveObjects map[string]map[string]bool
	baseDir := indexName
	for _, entry := range entries {
		if entry.attr("TypeID") != textTagType || entry.attr("NameSpace") != textNamespace {
			continue
		}
		locNode := entry.child("FileLoc")
		if locNode == nil {
			continue
		}
		locText := strings.TrimSpace(editorImportText(indexData, locNode))
		if locText == "" {
			continue
		}
		tagPath := cleanPackagePath(resolveResourcePath(baseDir, "", locText))
		tagData, ok := parts[tagPath]
		if !ok {
			tagData, err = e.source.reader.readFileViewContext(ctx, tagPath)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				continue
			}
		}
		tagMeta := CustomTag{TypeID: textTagType, NameSpace: textNamespace, FileLoc: locText}
		keptCount := 0
		updatedTag, rwErr := rewriteStructureReferences(ctx, tagData, tagMeta, func(pageID string, ids []string) (string, []string, error) {
			pKey := editorResourceID(pageID)
			if loadedPages[pKey] || (!activePages[pKey] && !activeTemplates[pKey]) {
				return pageID, nil, nil
			}
			var live map[string]bool
			needLive := e.pruneComposites || templateChangedPages[pKey] || dirtyTemplates[pKey]
			if needLive {
				if liveObjects == nil {
					liveObjects = make(map[string]map[string]bool)
				}
				var loaded bool
				if live, loaded = liveObjects[pKey]; !loaded {
					var srcPage *editorSourcePage
					if sp := e.source.page(pageID); sp != nil {
						srcPage = sp
					} else {
						e.source.forEachPage(func(id string, sp *editorSourcePage) bool {
							if editorResourceID(id) == pKey {
								srcPage = sp
								return false
							}
							return true
						})
					}
					if srcPage != nil {
						var liveErr error
						live, liveErr = structurePageObjectIDs(ctx, e.source.reader, srcPage.ref)
						if liveErr != nil {
							return pageID, nil, liveErr
						}
					} else {
						for _, tpl := range sourceTemplates {
							if editorResourceID(tpl.ID) == pKey {
								var liveErr error
								live, liveErr = structurePageObjectIDs(ctx, e.source.reader, Page{ID: tpl.ID, BaseLoc: tpl.BaseLoc})
								if liveErr != nil {
									return pageID, nil, liveErr
								}
								break
							}
						}
					}
					liveObjects[pKey] = live
				}
			}
			if !needLive && len(collectedObjects[pKey]) == 0 && len(e.source.structureObjects[pKey]) == 0 {
				keptCount += len(ids)
				return pageID, ids, nil
			}
			var remaining []string
			for _, id := range ids {
				oKey := editorResourceID(id)
				if collectedObjects[pKey][oKey] || e.source.structureObjects[pKey][oKey] {
					continue
				}
				if needLive && !live[oKey] {
					continue
				}
				remaining = append(remaining, id)
			}
			keptCount += len(remaining)
			return pageID, remaining, nil
		})
		if rwErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		if keptCount == 0 {
			patches = append(patches, editorXMLPatch{start: entry.start, end: entry.end})
			delete(parts, tagPath)
			pathCounts[tagPath]--
			if pathCounts[tagPath] <= 0 {
				if retired == nil {
					retired = make(map[string]bool)
				}
				retired[tagPath] = true
			}
		} else if !bytes.Equal(updatedTag, tagData) {
			parts[tagPath] = updatedTag
		}
	}
	var addedEntries []byte
	for _, group := range groups {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		tagXML, encErr := encodeStructureNodeContext(ctx, buildTextLayoutNode(group))
		if encErr != nil {
			return nil, encErr
		}
		fileLoc := packageAvailableName(e.source.reader, parts, e.packageName("Tags/Tag.xml"))
		parts[fileLoc] = tagXML
		delete(retired, cleanPackagePath(fileLoc))
		attrs := ofdAttrs{{Name: xml.Name{Local: "TypeID"}, Value: textTagType}, {Name: xml.Name{Local: "NameSpace"}, Value: textNamespace}}
		entryBytes, cErr := container.containerXML("CustomTag", attrs, container.textXML("FileLoc", "/"+fileLoc))
		if cErr != nil {
			return nil, cErr
		}
		addedEntries = append(addedEntries, bytes.TrimPrefix(entryBytes, []byte(xml.Header))...)
	}
	if len(patches) == 0 && len(addedEntries) == 0 {
		return e.collectRetiredBarcodeTags(ctx, parts, retired)
	}
	if len(patches) > 0 {
		indexData = editorPatchXML(indexData, patches)
		container, err = parseEditorXMLContext(ctx, indexData)
		if err != nil {
			return nil, err
		}
		if e.source.document.CustomTags.Path == "" && indexName == e.source.reader.documentRoot {
			if sub := container.child("CustomTags"); sub != nil {
				container = sub
			}
		}
	}
	if len(addedEntries) > 0 {
		if container.open != container.end {
			addedEntries = append(bytes.Clone(indexData[container.open:container.close]), addedEntries...)
		}
		indexData = editorPatchXML(indexData, []editorXMLPatch{editorXMLContent(indexData, container, addedEntries)})
		if e.source.document.CustomTags.Path == "" && indexName != e.source.reader.documentRoot {
			docName := e.source.reader.documentRoot
			docData, ok := parts[docName]
			if !ok {
				docData, err = e.source.reader.readFileViewContext(ctx, docName)
				if err != nil {
					return nil, err
				}
			}
			docRoot, pErr := parseEditorXMLContext(ctx, docData)
			if pErr != nil {
				return nil, pErr
			}
			parts[docName], err = editorXMLSetText(docData, docRoot, [][2]string{{"CustomTags", "/" + indexName}})
			if err != nil {
				return nil, err
			}
		}
	}
	parts[indexName] = indexData
	return e.collectRetiredBarcodeTags(ctx, parts, retired)
}

// collectRetiredBarcodeTags 收集已被移除出标引索引且无其他入口引用的空OFDGo.Barcode标引文件路径
// 入参: ctx 取消Context, parts 输出覆盖条目, retired 已有淘汰路径集合
// 返回: map[string]bool 更新后的淘汰路径集合, error 读取或取消错误
func (e *Editor) collectRetiredBarcodeTags(ctx context.Context, parts map[string][]byte, retired map[string]bool) (map[string]bool, error) {
	if e.source == nil || e.source.document == nil {
		return retired, ctx.Err()
	}
	if e.source.document.CustomTags.Path == "" && len(e.source.document.CustomTags.CustomTag) == 0 {
		return retired, ctx.Err()
	}
	indexName := e.source.reader.documentRoot
	if e.source.document.CustomTags.Path != "" {
		indexName = e.source.reader.ResPath(e.source.document.CustomTags.Path)
	}
	if _, changed := parts[indexName]; !changed {
		return retired, ctx.Err()
	}
	origTags, err := e.source.reader.CustomTagsContext(ctx)
	if err != nil {
		return nil, err
	}
	var origBarcodePaths []string
	for _, tag := range origTags {
		if tag.TypeID != barcodeTagType || tag.NameSpace != barcodeNamespace {
			continue
		}
		if p := cleanPackagePath(e.source.reader.ResPath(tag.FileLoc)); p != "" && p != "." {
			origBarcodePaths = append(origBarcodePaths, p)
		}
	}
	if len(origBarcodePaths) == 0 {
		return retired, ctx.Err()
	}
	curName, curData, _, curEntries, err := editorStructureIndexContext(ctx, e.source, parts)
	if err != nil {
		return nil, err
	}
	livePaths := make(map[string]bool, len(curEntries))
	for _, entry := range curEntries {
		if locNode := entry.child("FileLoc"); locNode != nil {
			if locText := strings.TrimSpace(editorImportText(curData, locNode)); locText != "" {
				livePaths[cleanPackagePath(resolveResourcePath(curName, "", locText))] = true
				livePaths[cleanPackagePath(e.source.reader.ResPath(locText))] = true
			}
		}
	}
	for _, tagPath := range origBarcodePaths {
		if livePaths[tagPath] {
			continue
		}
		if _, inParts := parts[tagPath]; inParts {
			continue
		}
		if retired == nil {
			retired = make(map[string]bool)
		}
		retired[tagPath] = true
	}
	return retired, ctx.Err()
}

// promoteRichText 仅提升已有明确排版或可验证单行定位的普通文字
// 入参: page 页面索引, object 普通文字快照
// 返回: RichText 单片段, error 不安全提升错误
func (e *Editor) promoteRichText(page int, object GraphicObject) (RichText, error) {
	layer, _, err := e.findObject(page, object.TextObject.ID)
	if err != nil {
		return RichText{}, err
	}
	if origin := e.objectOrigin(object.TextObject.ID); origin != nil && !editorXMLSupported(origin.node) {
		return RichText{}, &EditError{Code: EditLayoutRequired, Err: fmt.Errorf("text cannot be safely promoted to rich text")}
	}
	object, err = e.resolveEditorStyle(object, layer.DrawParam)
	if err != nil {
		return RichText{}, err
	}
	return e.promoteTextValue(*object.TextObject)
}

// promoteTextValue 校验普通文字是否可无损提升，保留明确段落或可验证单行布局
// 入参: t 有效文字样式与局部定位
// 返回: RichText 单片段, error 布局或格式错误
func (e *Editor) promoteTextValue(t TextObject) (RichText, error) {
	unsupported := func() (RichText, error) {
		return RichText{}, &EditError{Code: EditLayoutRequired, Err: fmt.Errorf("text cannot be safely promoted to rich text")}
	}
	if t.DrawParam != "" || t.Clips != nil || len(t.Actions) != 0 || t.Alpha != nil && *t.Alpha != 255 || t.Visible != nil && !*t.Visible || t.Stroke != nil && *t.Stroke || t.Fill != nil && !*t.Fill || t.HScale != 0 && t.HScale != 1 || t.ReadDirection != 0 || t.CharDirection != 0 || t.Weight != 0 && t.Weight != 400 && t.Weight != 700 {
		return unsupported()
	}
	if _, err := t.TextFrame(); err != nil {
		return unsupported()
	}
	value, layout := t.TextLayout()
	if t.layout == nil {
		if len(t.TextCode) != 1 || len(t.CGTransform) != 0 {
			return unsupported()
		}
		check := t
		if err := e.LayoutText(&check, value, TextLayout{}); err != nil {
			return RichText{}, err
		}
		actual, expected := t.TextCode[0], check.TextCode[0]
		if actual.Index != "" || len(textCodeRunes(actual.Value)) != len(textCodeRunes(expected.Value)) {
			return unsupported()
		}
		if !equalSliceStrict(parseFloatsWithG(actual.DeltaX), parseFloatsWithG(expected.DeltaX)) {
			return unsupported()
		}
		for _, dy := range parseFloatsWithG(actual.DeltaY) {
			if dy != 0 {
				return unsupported()
			}
		}
		if _, _, err := e.richPlainOffset(t); err != nil {
			return unsupported()
		}
	}
	color := "0 0 0"
	if t.FillColor != nil {
		c := t.FillColor
		if c.Pattern != nil || c.AxialShd != nil || c.RadialShd != nil || c.GouraudShd != nil || c.LaGouraudShd != nil || c.Alpha != nil && *c.Alpha != 255 || c.unsupported {
			return unsupported()
		}
		resolved, err := e.Color(c)
		if err != nil {
			return RichText{}, err
		}
		r, g, b, a := resolved.RGBA()
		if a != 65535 {
			return unsupported()
		}
		color = fmt.Sprintf("%d %d %d", r>>8, g>>8, b>>8)
	}
	result := RichText{AutoWidth: t.layout == nil || t.layout.autoWidth, Runs: []RichTextRun{{Text: value, Format: TextFormat{Font: t.Font, Size: t.Size, Color: color, Bold: t.Weight == 700, Italic: t.Italic}}}, Layout: layout}
	return result, result.Validate()
}

// richPlainOffset 计算原首行相对标准排版的位移，保留既有段落和组合内基线
// 入参: text 已校验的普通文字
// 返回: float64 横向偏移, float64 基线偏移, error 无效坐标
func (e *Editor) richPlainOffset(text TextObject) (float64, float64, error) {
	if len(text.TextCode) == 0 {
		return 0, 0, fmt.Errorf("text codes are empty")
	}
	value, layout := text.TextLayout()
	check := text
	if err := e.LayoutText(&check, value, layout); err != nil {
		return 0, 0, err
	}
	x, err := strconv.ParseFloat(text.TextCode[0].X, 64)
	if err != nil || !finite(x) {
		return 0, 0, fmt.Errorf("invalid text origin")
	}
	y, err := strconv.ParseFloat(text.TextCode[0].Y, 64)
	if err != nil || !finite(y) {
		return 0, 0, fmt.Errorf("invalid text baseline")
	}
	baseline, err := strconv.ParseFloat(check.TextCode[0].Y, 64)
	if err != nil {
		return 0, 0, err
	}
	origin, err := strconv.ParseFloat(check.TextCode[0].X, 64)
	if err != nil {
		return 0, 0, err
	}
	return x - origin, y - baseline, nil
}

// copyRichTextMetadata 迁移选区及其组合、注解内部的编辑标引，复用标准内容中的字体引用
// 入参: ctx 取消上下文, source 来源编辑器, sourcePage 来源页, ids 正文标识, annotations 注解标识, page 目标页, copied 新正文标识, copiedNotes 新注解标识
// 返回: error 元数据损坏、结构不一致或提交错误
func (e *Editor) copyRichTextMetadata(ctx context.Context, source *Editor, sourcePage int, ids, annotations []string, page int, copied, copiedNotes []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.copyImportedTextLayouts(ctx, source, sourcePage, ids, annotations, page, copied, copiedNotes); err != nil {
		return err
	}
	if err := e.copyTableMetadata(ctx, source, sourcePage, ids, annotations, page, copied, copiedNotes); err != nil {
		return err
	}
	if err := e.copyBarcodeMetadata(ctx, source, sourcePage, ids, annotations, page, copied, copiedNotes); err != nil {
		return err
	}
	metadata := source.richTextMetadataIndex()
	if metadata.err != nil || len(metadata.entries) == 0 {
		return metadata.err
	}
	copyObject := func(before, after GraphicObject) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		snapshot, err := source.captureRichTextSnapshotMode(sourcePage, before, false)
		if err != nil || snapshot == nil {
			return err
		}
		if err := e.putRichTextSnapshot(page, after, snapshot); err != nil {
			return err
		}
		return ctx.Err()
	}
	for i, id := range ids {
		before, err := source.Object(sourcePage, id)
		if err != nil {
			return err
		}
		after, err := e.Object(page, copied[i])
		if err != nil {
			return err
		}
		if err := copyObject(before, after); err != nil {
			return err
		}
	}
	for i, id := range annotations {
		before, err := source.Annotation(sourcePage, id)
		if err != nil {
			return err
		}
		after, err := e.Annotation(page, copiedNotes[i])
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if before.Appearance == nil || after.Appearance == nil {
			continue
		}
		snapshot, err := source.captureRichTextSnapshotObjectsMode(sourcePage, before.Appearance.Objects, false)
		if err != nil {
			return err
		}
		if snapshot != nil {
			if err := e.putRichTextSnapshotObjects(page, after.Appearance.Objects, snapshot); err != nil {
				return err
			}
		}
	}
	return nil
}

// richTextColors 为自产RGB颜色指定文档内有效颜色空间，不改变默认颜色空间
// 入参: object 排版生成的标准图元
// 返回: error 颜色或资源错误
func (e *Editor) richTextColors(object *GraphicObject) error {
	var colors []*FillColor
	switch object.Type {
	case "TextObject":
		colors = []*FillColor{object.TextObject.FillColor, (*FillColor)(object.TextObject.StrokeColor)}
	case "PathObject":
		colors = []*FillColor{object.PathObject.FillColor, (*FillColor)(object.PathObject.StrokeColor)}
	default:
		return fmt.Errorf("rich text layout must emit standard text or path objects")
	}
	for _, paint := range colors {
		if paint == nil {
			continue
		}
		if paint.AxialShd != nil {
			rgb, err := e.RGBColor(color.NRGBA{R: 0, G: 0, B: 0, A: 255})
			if err != nil {
				return err
			}
			for i := range paint.AxialShd.Segment {
				paint.AxialShd.Segment[i].Color.ColorSpace = rgb.ColorSpace
			}
			continue
		}
		if paint.RadialShd != nil {
			rgb, err := e.RGBColor(color.NRGBA{R: 0, G: 0, B: 0, A: 255})
			if err != nil {
				return err
			}
			for i := range paint.RadialShd.Segment {
				paint.RadialShd.Segment[i].Color.ColorSpace = rgb.ColorSpace
			}
			continue
		}
		var r, g, b float64
		if _, err := fmt.Sscan(paint.Value, &r, &g, &b); err != nil {
			return err
		}
		rgb, err := e.RGBColor(color.NRGBA{R: uint8(r), G: uint8(g), B: uint8(b), A: 255})
		if err != nil {
			return err
		}
		paint.ColorSpace = rgb.ColorSpace
	}
	return nil
}

// copiedRichTextMetadata 检查当前文档对象快照的富文本、表格与条码标引，不将外部同号对象误认成本地对象
// 入参: objects 待复制快照
// 返回: map[int]*richTextSnapshot 需要复制的语义, error 损坏诊断
func (e *Editor) copiedRichTextMetadata(objects []GraphicObject) (map[int]*richTextSnapshot, error) {
	result := make(map[int]*richTextSnapshot)
	var richIndex *richTextIndex
	var tableIndex *tableIndex
	var barcodeIndex *barcodeIndex
	for i, object := range objects {
		if object.Type != "CompositeObject" {
			continue
		}
		if object.origin != nil && e.snapshotOrigin(object) == nil {
			continue
		}
		if object.richText != nil {
			result[i] = object.richText
			continue
		}
		if richIndex == nil {
			richIndex = e.richTextMetadataIndex()
			if richIndex.err != nil {
				return nil, richIndex.err
			}
			tableIndex = e.tableMetadataIndex()
			if tableIndex.err != nil {
				return nil, tableIndex.err
			}
			barcodeIndex = e.barcodeMetadataIndex()
			if barcodeIndex.err != nil {
				return nil, barcodeIndex.err
			}
		}
		if len(richIndex.entries) == 0 && len(tableIndex.entries) == 0 && len(barcodeIndex.entries) == 0 {
			continue
		}
		for page := range e.pages {
			snapshot, err := e.captureRichTextSnapshot(page, object)
			if err != nil {
				return nil, err
			}
			if snapshot != nil {
				result[i] = snapshot
				break
			}
		}
	}
	return result, nil
}

// attachRichTextSnapshot 为对象快照附加嵌套编辑语义，来源删除后仍可跨页粘贴
// 入参: page 页面索引, object 对象快照
// 返回: error 标引或资源错误
func (e *Editor) attachRichTextSnapshot(page int, object *GraphicObject) error {
	snapshot, err := e.captureRichTextSnapshot(page, *object)
	object.richText = snapshot
	return err
}

// captureRichTextSnapshot 捕获组合树内的富文本与表格标引，不复制共享二进制资源
// 入参: page 页面索引, object 根对象
// 返回: *richTextSnapshot 不可变快照，无标引时为空, error 标引或资源错误
func (e *Editor) captureRichTextSnapshot(page int, object GraphicObject) (*richTextSnapshot, error) {
	return e.captureRichTextSnapshotMode(page, object, true)
}

// captureRichTextSnapshotMode 按需捕获组合树内的富文本、表格与条码标引，不复制共享二进制资源
// 入参: page 页面索引, object 根对象, includeTable 是否包含表格与条码标引
// 返回: *richTextSnapshot 不可变快照，无标引时为空, error 标引或资源错误
func (e *Editor) captureRichTextSnapshotMode(page int, object GraphicObject, includeTable bool) (*richTextSnapshot, error) {
	if object.Type != "CompositeObject" || object.CompositeObject == nil {
		return nil, nil
	}
	richIndex := e.richTextMetadataIndex()
	if richIndex.err != nil {
		return nil, richIndex.err
	}
	var tableEntries int
	var barcodeEntries int
	if includeTable {
		tableIndex := e.tableMetadataIndex()
		if tableIndex.err != nil {
			return nil, tableIndex.err
		}
		tableEntries = len(tableIndex.entries)
		barcodeIndex := e.barcodeMetadataIndex()
		if barcodeIndex.err != nil {
			return nil, barcodeIndex.err
		}
		barcodeEntries = len(barcodeIndex.entries)
	}
	if len(richIndex.entries) == 0 && tableEntries == 0 && barcodeEntries == 0 {
		return nil, nil
	}
	active := make(map[string]bool)
	var capture func(GraphicObject) (*richTextSnapshot, error)
	capture = func(object GraphicObject) (*richTextSnapshot, error) {
		if object.Type != "CompositeObject" || object.CompositeObject == nil {
			return nil, nil
		}
		if len(richIndex.entries) > 0 {
			entry, err := e.richTextEntry(page, editorObjectID(object))
			if err == nil {
				if _, err := e.richTextObject(page, object); err != nil {
					return nil, err
				}
				meta := cloneEditorData(entry.metadata)
				return &richTextSnapshot{metadata: &meta}, nil
			}
			if !errors.Is(err, ErrNotRichText) {
				return nil, err
			}
		}
		if includeTable && tableEntries > 0 {
			entry, err := e.tableEntry(page, editorObjectID(object))
			if err == nil {
				if _, _, err := e.verifyTableObject(object, entry); err != nil {
					return nil, err
				}
				meta := cloneTableMetadata(entry.metadata)
				return &richTextSnapshot{table: &meta}, nil
			}
			if !errors.Is(err, ErrNotTable) {
				return nil, err
			}
		}
		if includeTable && barcodeEntries > 0 {
			entry, err := e.barcodeEntry(page, editorObjectID(object))
			if err == nil {
				if _, err := e.verifyBarcodeObject(object, entry); err != nil {
					return nil, err
				}
				meta := barcodeMetadata{
					Version: entry.metadata.Version,
					Options: cloneBarcodeOptions(entry.metadata.Options),
					Digest:  entry.metadata.Digest,
				}
				return &richTextSnapshot{barcode: &meta}, nil
			}
			if !errors.Is(err, ErrNotBarcode) {
				return nil, err
			}
		}
		resID := object.CompositeObject.ResourceID
		if resID == "" {
			return nil, nil
		}
		if active[resID] {
			return nil, fmt.Errorf("cyclic composite resource")
		}
		active[resID] = true
		defer delete(active, resID)
		definition, err := e.compositeDefinition(resID)
		if err != nil {
			return nil, err
		}
		if definition == nil || definition.unit == nil {
			return nil, nil
		}
		var snapshot *richTextSnapshot
		i := 0
		for child := range definition.unit.objects() {
			value, err := capture(child)
			if err != nil {
				return nil, err
			}
			if value != nil {
				if snapshot == nil {
					snapshot = &richTextSnapshot{children: make(map[int]*richTextSnapshot)}
				}
				snapshot.children[i] = value
			}
			i++
		}
		return snapshot, nil
	}
	return capture(object)
}

// captureRichTextSnapshotObjects 捕获对象列表内的富文本、表格与条码标引快照
// 入参: page 页面索引, objects 图形对象列表
// 返回: *richTextSnapshot 不可变快照，无标引时为空, error 标引或资源错误
func (e *Editor) captureRichTextSnapshotObjects(page int, objects []GraphicObject) (*richTextSnapshot, error) {
	return e.captureRichTextSnapshotObjectsMode(page, objects, true)
}

// captureRichTextSnapshotObjectsMode 按需捕获对象列表内的富文本、表格与条码标引快照
// 入参: page 页面索引, objects 图形对象列表, includeTable 是否包含表格与条码标引
// 返回: *richTextSnapshot 不可变快照，无标引时为空, error 标引或资源错误
func (e *Editor) captureRichTextSnapshotObjectsMode(page int, objects []GraphicObject, includeTable bool) (*richTextSnapshot, error) {
	richIndex := e.richTextMetadataIndex()
	if richIndex.err != nil {
		return nil, richIndex.err
	}
	var tableEntries int
	var barcodeEntries int
	if includeTable {
		tableIndex := e.tableMetadataIndex()
		if tableIndex.err != nil {
			return nil, tableIndex.err
		}
		tableEntries = len(tableIndex.entries)
		barcodeIndex := e.barcodeMetadataIndex()
		if barcodeIndex.err != nil {
			return nil, barcodeIndex.err
		}
		barcodeEntries = len(barcodeIndex.entries)
	}
	if len(richIndex.entries) == 0 && tableEntries == 0 && barcodeEntries == 0 {
		return nil, nil
	}
	var snapshot *richTextSnapshot
	for i, child := range objects {
		value, err := e.captureRichTextSnapshotMode(page, child, includeTable)
		if err != nil {
			return nil, err
		}
		if value != nil {
			if snapshot == nil {
				snapshot = &richTextSnapshot{children: make(map[int]*richTextSnapshot)}
			}
			snapshot.children[i] = value
		}
	}
	return snapshot, nil
}

// putRichTextSnapshot 恢复复制后的嵌套富文本、表格与条码标引，按目标标准内容更新摘要和字体映射
// 入参: page 目标页, object 复制后的对象, snapshot 来源不可变语义
// 返回: error 结构或标引错误
func (e *Editor) putRichTextSnapshot(page int, object GraphicObject, snapshot *richTextSnapshot) error {
	var tableItems []tableMetadataItem
	var barcodeItems []barcodeMetadataItem
	if err := e.putRichTextSnapshotInto(page, "", object, snapshot, &tableItems, &barcodeItems); err != nil {
		return err
	}
	if err := e.putTableMetadataBatch(context.Background(), page, tableItems); err != nil {
		return err
	}
	return e.putBarcodeMetadataBatch(context.Background(), page, barcodeItems)
}

// putRichTextSnapshotInto 递归写入富文本标引并将表格与条码标引收集到批处理切片
// 入参: page 目标页, scopePageID 目标PageRef标识，为空使用当前页标识, object 复制后的对象, snapshot 来源不可变语义, tableItems 表格待写批次, barcodeItems 条码待写批次
// 返回: error 结构或标引错误
func (e *Editor) putRichTextSnapshotInto(page int, scopePageID string, object GraphicObject, snapshot *richTextSnapshot, tableItems *[]tableMetadataItem, barcodeItems *[]barcodeMetadataItem) error {
	if snapshot.metadata != nil {
		index := -1
		templateID := ""
		if scopePageID != "" && !sameResourceID(scopePageID, e.pages[page].ID) {
			templateID = scopePageID
		}
		if entry, err := e.richTextEntryForTemplate(page, templateID, editorObjectID(object)); err == nil {
			index = entry.index
		} else if !errors.Is(err, ErrNotRichText) {
			return err
		}
		return e.putCompositeRichTextMetadata(page, scopePageID, object, *snapshot.metadata, index)
	}
	if snapshot.table != nil {
		item, err := e.prepareTableMetadataItem(object, *snapshot.table)
		if err != nil {
			return err
		}
		if scopePageID != "" && !sameResourceID(scopePageID, e.pages[page].ID) {
			item.scopeID = scopePageID
		}
		*tableItems = append(*tableItems, item)
		return nil
	}
	if snapshot.barcode != nil {
		item, err := e.prepareBarcodeMetadataItem(page, object, *snapshot.barcode)
		if err != nil {
			return err
		}
		if scopePageID != "" && !sameResourceID(scopePageID, e.pages[page].ID) {
			item.scopeID = scopePageID
		}
		*barcodeItems = append(*barcodeItems, item)
		return nil
	}
	if object.Type != "CompositeObject" || object.CompositeObject == nil {
		if len(snapshot.children) != 0 {
			return fmt.Errorf("copied composite structure differs")
		}
		return nil
	}
	resID := object.CompositeObject.ResourceID
	if resID == "" {
		if len(snapshot.children) != 0 {
			return fmt.Errorf("copied composite structure differs")
		}
		return nil
	}
	definition, err := e.compositeDefinition(resID)
	if err != nil {
		return err
	}
	if definition == nil || definition.unit == nil {
		if len(snapshot.children) != 0 {
			return fmt.Errorf("copied composite structure differs")
		}
		return nil
	}
	i, count := 0, 0
	for child := range definition.unit.objects() {
		if value := snapshot.children[i]; value != nil {
			if err := e.putRichTextSnapshotInto(page, scopePageID, child, value, tableItems, barcodeItems); err != nil {
				return err
			}
			count++
		}
		i++
	}
	if count != len(snapshot.children) {
		return fmt.Errorf("copied composite structure differs")
	}
	return nil
}

// putRichTextSnapshotObjects 恢复对象列表中的嵌套富文本、表格与条码标引
// 入参: page 目标页, objects 目标图形对象列表, snapshot 来源不可变语义
// 返回: error 结构或标引错误
func (e *Editor) putRichTextSnapshotObjects(page int, objects []GraphicObject, snapshot *richTextSnapshot) error {
	var tableItems []tableMetadataItem
	var barcodeItems []barcodeMetadataItem
	count := 0
	for i, child := range objects {
		if value := snapshot.children[i]; value != nil {
			if err := e.putRichTextSnapshotInto(page, "", child, value, &tableItems, &barcodeItems); err != nil {
				return err
			}
			count++
		}
	}
	if count != len(snapshot.children) {
		return fmt.Errorf("copied composite structure differs")
	}
	if err := e.putTableMetadataBatch(context.Background(), page, tableItems); err != nil {
		return err
	}
	return e.putBarcodeMetadataBatch(context.Background(), page, barcodeItems)
}

// formatCompositeText 修改内部富文本格式，普通文字安全提升后保留原实例变换
// 入参: page 页面索引, path 父路径, index 成员序号, patch 格式增量, reflow 显式重排
// 返回: error 识别、排版或提交错误
func (e *Editor) formatCompositeText(page int, path ObjectPath, index int, patch TextFormatPatch, reflow bool) error {
	value, _, _, err := e.PrepareRichText(page, ObjectPath{ID: path.ID, Template: path.Template, Annotation: path.Annotation, Children: append(slices.Clone(path.Children), index)}, reflow)
	if err != nil {
		return err
	}
	if err := value.ApplyFormat(0, value.Len(), patch); err != nil {
		return err
	}
	return e.updateCompositeRichText(page, path, index, value, 0, 0, reflow)
}

// updateCompositePlainRichText 将可验证布局的内部文字提升为富文本并保留实例坐标
// 入参: page 页面索引, path 父路径, index 成员序号, value 富文本内容, offset 局部偏移, width 可选宽度, reflow 是否显式重排
// 返回: error 校验或提交错误
func (e *Editor) updateCompositePlainRichText(page int, path ObjectPath, index int, value RichText, offset, width float64, reflow bool) error {
	target := ObjectPath{ID: path.ID, Template: path.Template, Annotation: path.Annotation, Children: append(slices.Clone(path.Children), index)}
	current, frame, matrix, err := e.PrepareRichText(page, target, reflow)
	if err != nil {
		return err
	}
	matrix = matrix.Multiply(TranslationMatrix(offset, 0))
	if width > 0 {
		frame.W = width
	}
	var metadata richTextMetadata
	if err := e.editCompositeObjects(page, path, []int{index}, func(_ *Renderer, nodes []*editorCompositeNode, members []CompositeMember) error {
		node := nodes[0]
		if node.object.Type != "TextObject" || !editorXMLSupported(node.span) {
			return ErrNotRichText
		}
		inverse, ok := node.parent.Invert()
		if !ok {
			return fmt.Errorf("invalid composite parent transform")
		}
		next, meta, err := e.prepareRichText(Box{W: frame.W, H: frame.H}, value)
		if err != nil {
			return err
		}
		targetMatrix := matrix
		if offset == 0 && width == 0 {
			if shift := richTextAutoWidthOffset(current, value, frame.W, meta.Frame.W); shift != 0 {
				targetMatrix = targetMatrix.Multiply(TranslationMatrix(shift, 0))
			}
		}
		unit := richTextPlacement(meta, inverse.Multiply(targetMatrix))
		unit.ID, unit.ResourceID = node.object.TextObject.ID, next.CompositeObject.ResourceID
		next.CompositeObject = &unit
		if !node.boundaryInCTM {
			next = compositeBoundary(next, node.parent, false)
		}
		metadata = meta
		return node.update(next)
	}); err != nil {
		return err
	}
	member, err := e.CompositeObject(page, path, index)
	if err != nil {
		return err
	}
	return e.putCompositeRichTextMetadata(page, e.richTextScopePageID(page, memberTemplateID(member, path)), member.Object, metadata, -1)
}

// copyImportedTextLayouts 在跨文档迁移选区后同步递归恢复正文、复合资源及注解内部的普通文字排版语义
// 入参: ctx 取消上下文, source 来源编辑器, sourcePage 来源页, ids 来源正文标识, annotations 来源注解标识, page 目标页, copied 目标正文标识, copiedNotes 目标注解标识
// 返回: error 读取或取消错误
func (e *Editor) copyImportedTextLayouts(ctx context.Context, source *Editor, sourcePage int, ids, annotations []string, page int, copied, copiedNotes []string) error {
	if source == nil || e == nil || sourcePage < 0 || sourcePage >= len(source.pages) || page < 0 || page >= len(e.pages) {
		return nil
	}
	srcPageID, dstPageID := source.pages[sourcePage].ID, e.pages[page].ID
	type capturedText struct {
		digest string
		layout *textLayout
	}
	captureUnitTree := func(ed *Editor, pageID string, rootUnit CompositeGraphicUnit, baseStates map[string]editorCompositeState) []capturedText {
		var list []capturedText
		visiting := make(map[string]bool)
		var visitComposite func(CompositeObject, map[string]editorCompositeState)
		var visitUnit func(CompositeGraphicUnit, map[string]editorCompositeState)
		visitComposite = func(comp CompositeObject, inherited map[string]editorCompositeState) {
			states := inherited
			if len(comp.states) != 0 {
				states = maps.Clone(inherited)
				if states == nil {
					states = make(map[string]editorCompositeState, len(comp.states))
				}
				maps.Copy(states, comp.states)
			}
			if comp.ResourceID != "" {
				resKey := editorResourceID(comp.ResourceID)
				if resKey == "" {
					resKey = comp.ResourceID
				}
				if !visiting[resKey] {
					visiting[resKey] = true
					resStates := states
					for _, res := range ed.resources {
						if sameResourceID(res.composite, comp.ResourceID) && len(res.states) != 0 {
							resStates = maps.Clone(states)
							if resStates == nil {
								resStates = make(map[string]editorCompositeState, len(res.states))
							}
							maps.Copy(resStates, res.states)
							break
						}
					}
					if def, err := ed.compositeDefinition(comp.ResourceID); err == nil && def.unit != nil {
						visitUnit(*def.unit, resStates)
					}
					delete(visiting, resKey)
				}
			}
		}
		visitUnit = func(unit CompositeGraphicUnit, states map[string]editorCompositeState) {
			for child := range unit.objects() {
				switch child.Type {
				case "TextObject":
					digest := child.TextObject.textDigest()
					layout := child.TextObject.layout
					if layout == nil {
						if st, ok := resourceValue(states, child.TextObject.ID); ok && st.layout != nil {
							layout = st.layout
						}
					}
					if layout == nil {
						layout = ed.lookupTextLayout(pageID, child.TextObject.ID, digest)
					}
					list = append(list, capturedText{digest: digest, layout: layout})
				case "CompositeObject":
					visitComposite(*child.CompositeObject, states)
				}
			}
		}
		visitUnit(rootUnit, baseStates)
		return list
	}
	captureTree := func(ed *Editor, pageID string, obj GraphicObject, baseStates map[string]editorCompositeState) []capturedText {
		switch obj.Type {
		case "TextObject":
			digest := obj.TextObject.textDigest()
			layout := obj.TextObject.layout
			if layout == nil {
				layout = ed.lookupTextLayout(pageID, obj.TextObject.ID, digest)
			}
			return []capturedText{{digest: digest, layout: layout}}
		case "CompositeObject":
			return captureUnitTree(ed, pageID, CompositeGraphicUnit{Objects: []GraphicObject{obj}}, baseStates)
		}
		return nil
	}
	applyUnitStates := func(rootUnit CompositeGraphicUnit, captured []capturedText, existing map[string]editorCompositeState) map[string]editorCompositeState {
		cursor := 0
		states := maps.Clone(existing)
		visiting := make(map[string]bool)
		var visitComposite func(CompositeObject)
		var visitUnit func(CompositeGraphicUnit)
		visitComposite = func(comp CompositeObject) {
			if comp.ResourceID != "" {
				resKey := editorResourceID(comp.ResourceID)
				if resKey == "" {
					resKey = comp.ResourceID
				}
				if !visiting[resKey] {
					visiting[resKey] = true
					if def, err := e.compositeDefinition(comp.ResourceID); err == nil && def.unit != nil {
						visitUnit(*def.unit)
					}
					delete(visiting, resKey)
				}
			}
		}
		visitUnit = func(unit CompositeGraphicUnit) {
			for child := range unit.objects() {
				switch child.Type {
				case "TextObject":
					if cursor < len(captured) {
						item := captured[cursor]
						cursor++
						if item.layout != nil && child.TextObject.ID != "" && child.TextObject.textDigest() == item.digest {
							if states == nil {
								states = make(map[string]editorCompositeState)
							}
							st := states[child.TextObject.ID]
							st.layout = item.layout
							if origin, err := e.textLayoutOrigin(*child.TextObject); err == nil {
								st.origin = origin
							}
							states[child.TextObject.ID] = st
						}
					}
				case "CompositeObject":
					visitComposite(*child.CompositeObject)
				}
			}
		}
		visitUnit(rootUnit)
		return states
	}
	positions := e.objectPositions(&e.pages[page])
	for i := 0; i < len(ids) && i < len(copied); i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		before, err := source.Object(sourcePage, ids[i])
		if err != nil {
			return err
		}
		var beforeStates map[string]editorCompositeState
		if before.Type == "CompositeObject" {
			beforeStates = before.CompositeObject.states
		}
		captured := captureTree(source, srcPageID, before, beforeStates)
		hasAny := slices.ContainsFunc(captured, func(c capturedText) bool { return c.layout != nil })
		if !hasAny {
			continue
		}
		pos, ok := positions[copied[i]]
		if !ok {
			continue
		}
		e.cowPreparePage(page)
		target := &e.pages[page].Content.Layer[pos.layer].Objects[pos.index]
		if target.Type == "TextObject" && len(captured) == 1 && captured[0].layout != nil && target.TextObject.textDigest() == captured[0].digest {
			target.TextObject.layout = captured[0].layout
			if origin := e.origins[copied[i]]; origin != nil {
				copiedOrigin := *origin
				copiedOrigin.object = copyEditorGraphicObject(origin.object)
				if copiedOrigin.object.Type == "TextObject" {
					copiedOrigin.object.TextObject.layout = captured[0].layout
				}
				e.ensureMutableOrigins()
				e.origins[copied[i]] = &copiedOrigin
			}
		} else if target.Type == "CompositeObject" {
			target.CompositeObject.states = applyUnitStates(CompositeGraphicUnit{Objects: []GraphicObject{*target}}, captured, target.CompositeObject.states)
			if origin := e.origins[copied[i]]; origin != nil {
				copiedOrigin := *origin
				copiedOrigin.object = copyEditorGraphicObject(origin.object)
				if copiedOrigin.object.Type == "CompositeObject" {
					copiedOrigin.object.CompositeObject.states = target.CompositeObject.states
				}
				e.ensureMutableOrigins()
				e.origins[copied[i]] = &copiedOrigin
			}
		}
	}
	for i := 0; i < len(annotations) && i < len(copiedNotes); i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		before, err := source.Annotation(sourcePage, annotations[i])
		if err != nil {
			return err
		}
		after, err := e.Annotation(page, copiedNotes[i])
		if err != nil {
			return err
		}
		if before.Appearance == nil || after.Appearance == nil {
			continue
		}
		var srcStates map[string]editorCompositeState
		if source.source != nil {
			srcStates = source.source.annotationStates[srcPageID+"/"+editorResourceID(annotations[i])]
			if srcStates == nil {
				srcStates = source.source.annotationStates[srcPageID+"/"+annotations[i]]
			}
		}
		srcUnit := CompositeGraphicUnit{Objects: before.Appearance.Objects, TextObject: before.Appearance.TextObject, PathObject: before.Appearance.PathObject, ImageObject: before.Appearance.ImageObject, CompositeObject: before.Appearance.CompositeObject}
		captured := captureUnitTree(source, srcPageID, srcUnit, srcStates)
		if !slices.ContainsFunc(captured, func(c capturedText) bool { return c.layout != nil }) {
			continue
		}
		dstUnit := CompositeGraphicUnit{Objects: after.Appearance.Objects, TextObject: after.Appearance.TextObject, PathObject: after.Appearance.PathObject, ImageObject: after.Appearance.ImageObject, CompositeObject: after.Appearance.CompositeObject}
		key := dstPageID + "/" + editorResourceID(copiedNotes[i])
		var existing map[string]editorCompositeState
		if e.source != nil {
			existing = e.source.annotationStates[key]
		}
		updatedStates := applyUnitStates(dstUnit, captured, existing)
		if len(updatedStates) != 0 && e.source != nil {
			statesByID := maps.Clone(e.source.annotationStates)
			if statesByID == nil {
				statesByID = make(map[string]map[string]editorCompositeState)
			}
			statesByID[key] = updatedStates
			e.source.annotationStates = statesByID
		}
	}
	return ctx.Err()
}
