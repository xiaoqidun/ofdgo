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
	"cmp"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Res 资源文件结构
type Res struct {
	XMLName               xml.Name              `xml:"Res"`
	BaseLoc               string                `xml:"BaseLoc,attr"`
	ColorSpaces           ColorSpaces           `xml:"ColorSpaces"`
	Fonts                 Fonts                 `xml:"Fonts"`
	MultiMedias           MultiMedias           `xml:"MultiMedias"`
	DrawParams            DrawParams            `xml:"DrawParams"`
	CompositeGraphicUnits CompositeGraphicUnits `xml:"CompositeGraphicUnits"`
}

// ColorSpaces 颜色空间集合
type ColorSpaces struct {
	ColorSpace []ColorSpace `xml:"ColorSpace"`
}

// ColorSpace 颜色空间定义
type ColorSpace struct {
	ID               string   `xml:"ID,attr"`
	Type             string   `xml:"Type,attr"`
	BitsPerComponent int      `xml:"BitsPerComponent,attr"`
	Profile          string   `xml:"Profile,attr,omitempty"`
	Palette          []string `xml:"Palette>CV"`
	profile          *colorProfile
	bitsSet          bool
}

// Fonts 字体集合
type Fonts struct {
	Font []Font `xml:"Font"`
}

// Font 字体定义
type Font struct {
	ID         string `xml:"ID,attr"`
	FontName   string `xml:"FontName,attr"`
	FamilyName string `xml:"FamilyName,attr"`
	Charset    string `xml:"Charset,attr"`
	Italic     bool   `xml:"Italic,attr"`
	Bold       bool   `xml:"Bold,attr"`
	Serif      bool   `xml:"Serif,attr"`
	FixedWidth bool   `xml:"FixedWidth,attr"`
	FontFile   string `xml:"FontFile"`
}

// MultiMedias 多媒体集合
type MultiMedias struct {
	MultiMedia []MultiMedia `xml:"MultiMedia"`
}

// MultiMedia 多媒体定义
type MultiMedia struct {
	ID        string `xml:"ID,attr"`
	Type      string `xml:"Type,attr"`
	Format    string `xml:"Format,attr"`
	MediaFile string `xml:"MediaFile"`
}

// DrawParams 绘制参数集合
type DrawParams struct {
	DrawParam []DrawParam `xml:"DrawParam"`
}

// DrawParam 绘制参数
// Cap为端点样式，Join为转角样式，MiterLimit为尖角截断值，DashPattern为虚线间隔序列
// MiterLimitSet为true时，零截断值覆盖继承值，否则零值表示未指定
type DrawParam struct {
	ID             string       `xml:"ID,attr"`
	Relative       string       `xml:"Relative,attr"`
	LineWidth      float64      `xml:"LineWidth,attr"`
	Join           string       `xml:"Join,attr"`
	Cap            string       `xml:"Cap,attr"`
	DashOffset     *float64     `xml:"DashOffset,attr"`
	DashPattern    string       `xml:"DashPattern,attr"`
	MiterLimit     float64      `xml:"MiterLimit,attr"`
	FillColor      *FillColor   `xml:"FillColor"`
	StrokeColor    *StrokeColor `xml:"StrokeColor"`
	LineWidthSet   bool         `xml:"-"`
	MiterLimitSet  bool         `xml:"-"`
	DashPatternSet bool         `xml:"-"`
}

// CompositeGraphicUnits 复合图元集合
type CompositeGraphicUnits struct {
	CompositeGraphicUnit []CompositeGraphicUnit `xml:"CompositeGraphicUnit"`
}

// CompositeGraphicUnit 复合图元资源定义
type CompositeGraphicUnit struct {
	ID              string            `xml:"ID,attr"`
	Width           float64           `xml:"Width,attr"`
	Height          float64           `xml:"Height,attr"`
	Thumbnail       string            `xml:"Thumbnail"`
	Substitution    string            `xml:"Substitution"`
	Objects         []GraphicObject   `xml:"-"`
	TextObject      []TextObject      `xml:"TextObject"`
	PathObject      []PathObject      `xml:"PathObject"`
	ImageObject     []ImageObject     `xml:"ImageObject"`
	CompositeObject []CompositeObject `xml:"CompositeObject"`
	PageBlock       []PageBlock       `xml:"PageBlock"`
	extentSet       bool
}

// resourceIndex 提供原始标识与标准十进制标识的常数时间查找索引
type resourceIndex[T comparable] struct {
	exact     map[string]T
	canonical map[string]T
	ambiguous map[string]bool
}

// parsedRes 保存单个资源描述文件的局部解析结果与常数时间索引
type parsedRes struct {
	path        string
	colorSpaces resourceIndex[*ColorSpace]
	medias      resourceIndex[MultiMedia]
	resPaths    resourceIndex[string]
	fonts       resourceIndex[*Font]
	drawParams  resourceIndex[*DrawParam]
	composites  resourceIndex[*CompositeGraphicUnit]
}

// ResourceInfo 描述当前文档及所选版本的资源，Size为文件字节数
// Kind为Font、Image、Audio、Video、Attachment、ColorSpace或DrawParam
// Complete表示已完整识别引用；不包含其他文档和历史版本的引用
// ColorSpace的File为ICC文件，未声明ICC及内联DrawParam的File为空且Missing为false
// Missing表示声明的文件不在包内，与外部字体及零字节文件区分，不表示文件解码结果
type ResourceInfo struct {
	Kind       string              `json:"kind"`
	ID         string              `json:"id"`
	Name       string              `json:"name"`
	Format     string              `json:"format"`
	File       string              `json:"file"`
	Size       uint64              `json:"size"`
	Missing    bool                `json:"missing"`
	Complete   bool                `json:"complete"`
	References []ResourceReference `json:"references"`
}

// ResourceSummary 保存资源摘要及引用总数，内嵌ResourceInfo的References为空
type ResourceSummary struct {
	ResourceInfo
	ReferenceCount int `json:"referenceCount"`
}

// ResourceReference 记录资源引用所在的XML及字段，PageIndex为零基页码，非页面或多实例文件为-1
// Object为最近的图元标识，模板、注解、图案和复合资源通过File区分，不推断其页面实例数
type ResourceReference struct {
	File      string `json:"file"`
	PageIndex int    `json:"pageIndex"`
	Object    string `json:"object"`
	Role      string `json:"role"`
}

// ResourceLocation 保存资源引用的页面实例范围，Page从1开始，Bounds单位为毫米
// Object为承载引用的图元标识；隐藏或完全裁剪的图元不产生定位结果
type ResourceLocation struct {
	Page   int    `json:"page"`
	Object string `json:"object"`
	Bounds Box    `json:"bounds"`
}

// resourceCatalog 保存当前资源声明和原文位置，供查询及隔离修改复用
type resourceCatalog struct {
	scan        *editorFontDocument
	docRes      map[string]bool
	docScope    []string
	pageScopes  map[string][]string
	fileScopes  map[string][]string
	annotByPage map[string][]string
	extParents  map[string]string
	resKinds    map[string]map[string]string
	itemIndex   map[string]int
	items       []ResourceInfo
	itemFiles   []string
	nodes       map[string]editorFontText
	images      []editorFontText
	fileIDs     map[string]string
}

// resourcePageFrame 保存流式页面扫描的图元归属及直接文本位置
type resourcePageFrame struct {
	name   string
	object string
	start  int
	role   string
	link   bool
}

// rawResourceRef 记录尚未按作用域归属的原始资源引用事件
type rawResourceRef struct {
	ref   ResourceReference
	elem  string
	value string
}

// resourceListStore 在只读阅读器及Fork间并发共享资源摘要与Singleflight加载状态
type resourceListStore struct {
	mu         sync.Mutex
	ready      bool
	ignoreCase bool
	items      []ResourceInfo
	loading    chan struct{}
}

// resourcePageFastFrame 保存字节级页面资源扫描的轻量化元素栈帧
type resourcePageFastFrame struct {
	prefix    []byte
	local     []byte
	object    string
	role      string
	link      bool
	textStart int
}

// resourcePageAttrRef 暂存单标签内尚未绑定对象标识的原始引用属性
type resourcePageAttrRef struct {
	role []byte
	val  []byte
}

// cloneResourceIndexPtr 按指针映射深拷贝指针型资源索引表
// 入参: idx 源索引, memo 指针映射表, copyFn 单项深拷贝函数
// 返回: *resourceIndex[*T] 独立索引副本
func cloneResourceIndexPtr[T any](idx *resourceIndex[*T], memo map[*T]*T, copyFn func(*T) *T) *resourceIndex[*T] {
	if idx == nil {
		return &resourceIndex[*T]{}
	}
	mapPtr := func(src *T) *T {
		if src == nil {
			return nil
		}
		if dst, ok := memo[src]; ok {
			return dst
		}
		dst := copyFn(src)
		memo[src] = dst
		return dst
	}
	out := &resourceIndex[*T]{}
	if len(idx.exact) != 0 {
		out.exact = make(map[string]*T, len(idx.exact))
		for k, v := range idx.exact {
			out.exact[k] = mapPtr(v)
		}
	}
	if len(idx.canonical) != 0 {
		out.canonical = make(map[string]*T, len(idx.canonical))
		for k, v := range idx.canonical {
			out.canonical[k] = mapPtr(v)
		}
	}
	if len(idx.ambiguous) != 0 {
		out.ambiguous = maps.Clone(idx.ambiguous)
	}
	return out
}

// cloneResourceMapPtr 按指针映射深拷贝指针型资源字典
// 入参: values 源字典, memo 指针映射表, copyFn 单项深拷贝函数
// 返回: map[string]*T 独立字典副本
func cloneResourceMapPtr[T any](values map[string]*T, memo map[*T]*T, copyFn func(*T) *T) map[string]*T {
	if values == nil {
		return nil
	}
	out := make(map[string]*T, len(values))
	for k, v := range values {
		if v == nil {
			out[k] = nil
			continue
		}
		dst, ok := memo[v]
		if !ok {
			dst = copyFn(v)
			memo[v] = dst
		}
		out[k] = dst
	}
	return out
}

// cloneColorSpacePtr 深拷贝颜色空间定义及调色板切片
// 入参: cs 原颜色空间
// 返回: *ColorSpace 独立颜色空间副本
func cloneColorSpacePtr(cs *ColorSpace) *ColorSpace {
	cloned := *cs
	cloned.Palette = slices.Clone(cs.Palette)
	return &cloned
}

// cloneFontPtr 深拷贝字体声明定义
// 入参: f 原字体定义
// 返回: *Font 独立字体副本
func cloneFontPtr(f *Font) *Font {
	cloned := *f
	return &cloned
}

// cloneDrawParamPtr 零反射深拷贝绘制参数定义及嵌套颜色结构
// 入参: dp 原绘制参数
// 返回: *DrawParam 独立绘制参数副本
func cloneDrawParamPtr(dp *DrawParam) *DrawParam {
	return copyEditorDrawParamPtr(dp)
}

// cloneCompositeUnitPtr 深拷贝复合图元定义及成员切片
// 入参: cgu 原复合图元
// 返回: *CompositeGraphicUnit 独立复合图元副本
func cloneCompositeUnitPtr(cgu *CompositeGraphicUnit) *CompositeGraphicUnit {
	cloned := copyEditorCompositeGraphicUnit(*cgu)
	return &cloned
}

// sameResourceID 判断资源标识是否相同，数字标识按数值比较
// 入参: first 第一个标识, second 第二个标识
// 返回: bool 是否相同
func sameResourceID(first, second string) bool {
	if first == second {
		return true
	}
	id := editorResourceID(first)
	return id != "" && id == editorResourceID(second)
}

// resourceValue 优先查找原标识与标准十进制标识，回退时检查别名冲突
// 入参: values 已加载资源, id 标识文本
// 返回: T 资源值, bool 是否存在唯一结果
func resourceValue[T comparable](values map[string]T, id string) (T, bool) {
	if value, ok := values[id]; ok {
		return value, true
	}
	var value T
	key := editorResourceID(id)
	if key == "" {
		return value, false
	}
	if value, ok := values[key]; ok {
		return value, true
	}
	found := false
	for alias, candidate := range values {
		if len(alias) == 0 || alias[0] != '0' || editorResourceID(alias) != key {
			continue
		}
		if found && value != candidate {
			var zero T
			return zero, false
		}
		value, found = candidate, true
	}
	return value, found
}

// UnmarshalXML 解析资源文件，隔离外部命名空间的同名集合
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (res *Res) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	if start.Name.Local != "Res" {
		return fmt.Errorf("expected Res element, got %s", start.Name.Local)
	}
	*res = Res{XMLName: start.Name, BaseLoc: attrValue(start, "BaseLoc")}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		var target any
		switch node.Name.Local {
		case "ColorSpaces":
			target = &res.ColorSpaces
		case "Fonts":
			target = &res.Fonts
		case "MultiMedias":
			target = &res.MultiMedias
		case "DrawParams":
			target = &res.DrawParams
		case "CompositeGraphicUnits":
			target = &res.CompositeGraphicUnits
		default:
			return d.Skip()
		}
		return d.DecodeElement(target, &node)
	})
}

// UnmarshalXML 解析颜色空间集合
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (spaces *ColorSpaces) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	return decodeOFDCollection(d, start, "ColorSpace", &spaces.ColorSpace)
}

// UnmarshalXML 解析颜色空间属性及调色板
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (space *ColorSpace) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*space = ColorSpace{ID: attrValue(start, "ID"), Type: attrValue(start, "Type"), BitsPerComponent: 8, Profile: attrValue(start, "Profile")}
	if value := strings.TrimSpace(attrValue(start, "BitsPerComponent")); value != "" {
		bits, err := strconv.Atoi(value)
		if err != nil {
			return err
		}
		space.BitsPerComponent = bits
		space.bitsSet = true
	}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		if node.Name.Local == "Palette" {
			return decodeOFDCollection(d, node, "CV", &space.Palette)
		}
		return d.Skip()
	})
}

// UnmarshalXML 解析字体集合
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (fonts *Fonts) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	return decodeOFDCollection(d, start, "Font", &fonts.Font)
}

// UnmarshalXML 解析字体声明及内嵌字体路径
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (font *Font) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	charset := attrValue(start, "Charset")
	if strings.TrimSpace(charset) == "" {
		charset = "unicode"
	}
	*font = Font{ID: attrValue(start, "ID"), FontName: attrValue(start, "FontName"), FamilyName: attrValue(start, "FamilyName"), Charset: charset}
	for _, attr := range start.Attr {
		if attr.Name.Space != "" {
			continue
		}
		var target *bool
		switch attr.Name.Local {
		case "Italic":
			target = &font.Italic
		case "Bold":
			target = &font.Bold
		case "Serif":
			target = &font.Serif
		case "FixedWidth":
			target = &font.FixedWidth
		}
		if value := strings.TrimSpace(attr.Value); target != nil && value != "" {
			flag, err := strconv.ParseBool(value)
			if err != nil {
				return err
			}
			*target = flag
		}
	}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		if node.Name.Local == "FontFile" {
			return d.DecodeElement(&font.FontFile, &node)
		}
		return d.Skip()
	})
}

// UnmarshalXML 解析多媒体集合
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (media *MultiMedias) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	return decodeOFDCollection(d, start, "MultiMedia", &media.MultiMedia)
}

// UnmarshalXML 解析多媒体声明及包内文件路径
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (media *MultiMedia) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*media = MultiMedia{ID: attrValue(start, "ID"), Type: attrValue(start, "Type"), Format: attrValue(start, "Format")}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		if node.Name.Local == "MediaFile" {
			return d.DecodeElement(&media.MediaFile, &node)
		}
		return d.Skip()
	})
}

// UnmarshalXML 解析绘制参数集合
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (params *DrawParams) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	return decodeOFDCollection(d, start, "DrawParam", &params.DrawParam)
}

// UnmarshalXML 解析复合图元资源集合
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (units *CompositeGraphicUnits) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	return decodeOFDCollection(d, start, "CompositeGraphicUnit", &units.CompositeGraphicUnit)
}

// put 写入资源项并同步维护无歧义十进制标准键
// 入参: id 原始标识, value 资源值
func (idx *resourceIndex[T]) put(id string, value T) {
	if idx.exact == nil {
		idx.exact = make(map[string]T)
	}
	idx.exact[id] = value
	key := editorResourceID(id)
	if key == "" {
		return
	}
	if idx.ambiguous[key] {
		return
	}
	if idx.canonical == nil {
		idx.canonical = make(map[string]T)
	}
	if prev, exists := idx.canonical[key]; exists && prev != value {
		delete(idx.canonical, key)
		if idx.ambiguous == nil {
			idx.ambiguous = make(map[string]bool)
		}
		idx.ambiguous[key] = true
		return
	}
	idx.canonical[key] = value
}

// get 按原始标识或唯一标准十进制标识查找资源
// 入参: id 待查标识
// 返回: T 资源值, bool 是否命中
func (idx *resourceIndex[T]) get(id string) (T, bool) {
	var zero T
	if idx == nil || id == "" {
		return zero, false
	}
	if value, ok := idx.exact[id]; ok {
		return value, true
	}
	key := editorResourceID(id)
	if key == "" {
		return zero, false
	}
	if value, ok := idx.exact[key]; ok {
		return value, true
	}
	if idx.ambiguous[key] {
		return zero, false
	}
	value, ok := idx.canonical[key]
	return value, ok
}

// clone 复制资源索引表供派生阅读器独立扩展
// 返回: *resourceIndex[T] 索引副本
func (idx *resourceIndex[T]) clone() *resourceIndex[T] {
	if idx == nil {
		return &resourceIndex[T]{}
	}
	out := &resourceIndex[T]{}
	if len(idx.exact) != 0 {
		out.exact = make(map[string]T, len(idx.exact))
		for k, v := range idx.exact {
			out.exact[k] = v
		}
	}
	if len(idx.canonical) != 0 {
		out.canonical = make(map[string]T, len(idx.canonical))
		for k, v := range idx.canonical {
			out.canonical[k] = v
		}
	}
	if len(idx.ambiguous) != 0 {
		out.ambiguous = make(map[string]bool, len(idx.ambiguous))
		for k, v := range idx.ambiguous {
			out.ambiguous[k] = v
		}
	}
	return out
}

// cloneWith 按共享指针映射表深拷贝局部资源表，保持同一阅读器内的指针等价关系
// 入参: spaces 颜色空间映射, fonts 字体映射, drawParams 绘制参数映射, composites 复合图元映射
// 返回: *parsedRes 独立局部资源表副本
func (p *parsedRes) cloneWith(spaces map[*ColorSpace]*ColorSpace, fonts map[*Font]*Font, drawParams map[*DrawParam]*DrawParam, composites map[*CompositeGraphicUnit]*CompositeGraphicUnit) *parsedRes {
	if p == nil {
		return nil
	}
	return &parsedRes{
		path:        p.path,
		colorSpaces: *cloneResourceIndexPtr(&p.colorSpaces, spaces, cloneColorSpacePtr),
		medias:      *p.medias.clone(),
		resPaths:    *p.resPaths.clone(),
		fonts:       *cloneResourceIndexPtr(&p.fonts, fonts, cloneFontPtr),
		drawParams:  *cloneResourceIndexPtr(&p.drawParams, drawParams, cloneDrawParamPtr),
		composites:  *cloneResourceIndexPtr(&p.composites, composites, cloneCompositeUnitPtr),
	}
}

// scanResourcePageResult 流式收集常规页面引用与PageRes声明，优先使用零反射字节快扫并在特殊结构时回退标准XML解码
// 入参: ctx 取消上下文, file 页面原文, pages 文件页码
// 返回: editorStreamResult 无副作用单页扫描结果, error 解析或取消错误
func scanResourcePageResult(ctx context.Context, file *editorFontXML, pages map[string]int) (editorStreamResult, error) {
	if res, ok := scanResourcePageFast(ctx, file, pages); ok {
		return res, nil
	}
	if err := ctx.Err(); err != nil {
		return editorStreamResult{handled: true}, err
	}
	return scanResourcePageSlow(ctx, file, pages)
}

// scanResourcePageFast 零反射字节级扫描常规页面的资源引用与PageRes声明，遇特殊结构或语法歧义返回false回退标准解码
// 入参: ctx 取消上下文, file 页面原文, pages 文件页码
// 返回: editorStreamResult 单页扫描结果, bool 是否完成快速扫描
func scanResourcePageFast(ctx context.Context, file *editorFontXML, pages map[string]int) (editorStreamResult, bool) {
	data := file.data
	n := len(data)
	i := 0
	if n >= 3 && data[0] == 0xef && data[1] == 0xbb && data[2] == 0xbf {
		i = 3
	}
	cleanName := cleanPackagePath(file.name)
	page, exists := pages[cleanName]
	if !exists {
		page = -1
	}
	var stackBuf [32]resourcePageFastFrame
	stack := stackBuf[:0]
	var prefixBuf [4][]byte
	prefixes := prefixBuf[:0]
	var links []string
	var localPageRes []string
	var localRefs []rawResourceRef
	var lastObjBytes []byte
	var lastObjStr string
	var lastValBytes []byte
	var lastValStr string
	seen, unsafe := false, false
	tagCount := 0
	hasPrefix := func(p []byte) bool {
		for _, item := range prefixes {
			if bytes.Equal(item, p) {
				return true
			}
		}
		return false
	}
	add := func(role, value, object, elem string) {
		if value != "" {
			localRefs = append(localRefs, rawResourceRef{
				ref:   ResourceReference{File: file.name, PageIndex: page, Object: object, Role: role},
				elem:  elem,
				value: value,
			})
		}
	}
	for i < n {
		rel := bytes.IndexByte(data[i:], '<')
		if rel < 0 {
			if len(stack) == 0 && bytes.IndexFunc(data[i:], func(c rune) bool { return c != ' ' && c != '\t' && c != '\r' && c != '\n' }) >= 0 {
				return editorStreamResult{}, false
			}
			break
		}
		if len(stack) == 0 && rel > 0 {
			for k := i; k < i+rel; k++ {
				if !isXMLByteSpace(data[k]) {
					return editorStreamResult{}, false
				}
			}
		}
		i += rel
		if i+1 >= n {
			return editorStreamResult{}, false
		}
		next := data[i+1]
		if next == '?' {
			end := bytes.Index(data[i+2:], []byte("?>"))
			if end < 0 {
				return editorStreamResult{}, false
			}
			i += 2 + end + 2
			continue
		}
		if next == '!' {
			if i+4 <= n && data[i+2] == '-' && data[i+3] == '-' {
				end := bytes.Index(data[i+4:], []byte("-->"))
				if end < 0 {
					return editorStreamResult{}, false
				}
				i += 4 + end + 3
				continue
			}
			if i+9 <= n && bytes.Equal(data[i+2:i+9], []byte("[CDATA[")) {
				end := bytes.Index(data[i+9:], []byte("]]>"))
				if end < 0 {
					return editorStreamResult{}, false
				}
				i += 9 + end + 3
				continue
			}
			return editorStreamResult{}, false
		}
		tagCount++
		if tagCount&255 == 0 && ctx.Err() != nil {
			return editorStreamResult{}, false
		}
		if next == '/' {
			closeStart := i
			nameStart := i + 2
			pos := nameStart
			for pos < n && !isXMLByteSpace(data[pos]) && data[pos] != '>' && data[pos] != '/' {
				pos++
			}
			name := data[nameStart:pos]
			for pos < n && isXMLByteSpace(data[pos]) {
				pos++
			}
			if pos >= n || data[pos] != '>' || len(stack) == 0 {
				return editorStreamResult{}, false
			}
			prefix, local, ok := splitXMLByteName(name)
			top := stack[len(stack)-1]
			if !ok || !bytes.Equal(prefix, top.prefix) || !bytes.Equal(local, top.local) {
				return editorStreamResult{}, false
			}
			stack = stack[:len(stack)-1]
			if top.role != "" || top.link {
				rawText := data[top.textStart:closeStart]
				if bytes.IndexByte(rawText, '&') >= 0 || bytes.IndexByte(rawText, '<') >= 0 {
					return editorStreamResult{}, false
				}
				value := strings.TrimSpace(string(rawText))
				if top.role != "" {
					add(top.role, value, top.object, string(top.local))
				}
				if top.link && value != "" {
					resolved := resolveResourcePath(file.name, "", value)
					links = append(links, resolved)
					if bytes.Equal(top.local, []byte("PageRes")) && len(stack) == 1 && bytes.Equal(stack[0].local, []byte("Page")) {
						localPageRes = append(localPageRes, cleanPackagePath(resolved))
					}
				}
			}
			i = pos + 1
			continue
		}
		nameStart := i + 1
		pos := nameStart
		for pos < n && !isXMLByteSpace(data[pos]) && data[pos] != '>' && data[pos] != '/' {
			pos++
		}
		if pos == nameStart || pos >= n {
			return editorStreamResult{}, false
		}
		prefix, local, ok := splitXMLByteName(data[nameStart:pos])
		if !ok {
			return editorStreamResult{}, false
		}
		depth := len(stack)
		isRoot := depth == 0
		if isRoot {
			if seen || !bytes.Equal(local, []byte("Page")) {
				return editorStreamResult{}, false
			}
			seen = true
		}
		if isResourcePageExcludedElem(local) {
			return editorStreamResult{}, false
		}
		var parentLocal []byte
		object := ""
		if depth != 0 {
			outer := stack[depth-1]
			if outer.role != "" || outer.link {
				return editorStreamResult{}, false
			}
			object, parentLocal = outer.object, outer.local
		}
		isGraphicObj := bytes.Equal(local, []byte("TextObject")) || bytes.Equal(local, []byte("PathObject")) || bytes.Equal(local, []byte("ImageObject")) || bytes.Equal(local, []byte("CompositeObject"))
		isTextCheck := bytes.Equal(local, []byte("TextObject")) || bytes.Equal(local, []byte("Text")) && bytes.Equal(parentLocal, []byte("Area"))
		wantsBaseLoc := bytes.Equal(local, []byte("Page")) || bytes.Equal(local, []byte("TemplatePage")) || bytes.Equal(local, []byte("CompositeGraphicUnit"))
		wantsLink := bytes.Equal(local, []byte("DrawParam"))
		var objIDBytes []byte
		var fontBytes []byte
		var linkBytes []byte
		var pendingBuf [8]resourcePageAttrRef
		pending := pendingBuf[:0]
		selfClose := false
		for {
			for pos < n && isXMLByteSpace(data[pos]) {
				pos++
			}
			if pos >= n {
				return editorStreamResult{}, false
			}
			if data[pos] == '>' {
				pos++
				break
			}
			if data[pos] == '/' {
				if pos+1 >= n || data[pos+1] != '>' {
					return editorStreamResult{}, false
				}
				selfClose = true
				pos += 2
				break
			}
			attrStart := pos
			for pos < n && !isXMLByteSpace(data[pos]) && data[pos] != '=' && data[pos] != '>' && data[pos] != '/' {
				pos++
			}
			attrName := data[attrStart:pos]
			if len(attrName) == 0 {
				return editorStreamResult{}, false
			}
			for pos < n && isXMLByteSpace(data[pos]) {
				pos++
			}
			if pos >= n || data[pos] != '=' {
				return editorStreamResult{}, false
			}
			pos++
			for pos < n && isXMLByteSpace(data[pos]) {
				pos++
			}
			if pos >= n || (data[pos] != '"' && data[pos] != '\'') {
				return editorStreamResult{}, false
			}
			quote := data[pos]
			pos++
			valStart := pos
			valEnd := bytes.IndexByte(data[valStart:], quote)
			if valEnd < 0 {
				return editorStreamResult{}, false
			}
			attrVal := data[valStart : valStart+valEnd]
			pos = valStart + valEnd + 1
			if bytes.Equal(attrName, []byte("xmlns")) {
				if !isRoot || hasXMLSpecialAttrByte(attrVal) || classifyOFDNamespace(string(attrVal)) == ofdXMLUnknown {
					return editorStreamResult{}, false
				}
				continue
			}
			if colon := bytes.IndexByte(attrName, ':'); colon >= 0 {
				attrPrefix := attrName[:colon]
				if bytes.Equal(attrPrefix, []byte("xmlns")) {
					if !isRoot || hasXMLSpecialAttrByte(attrVal) || classifyOFDNamespace(string(attrVal)) == ofdXMLUnknown {
						return editorStreamResult{}, false
					}
					p := attrName[colon+1:]
					if len(p) == 0 || bytes.IndexByte(p, ':') >= 0 {
						return editorStreamResult{}, false
					}
					if !hasPrefix(p) {
						if len(prefixes) >= len(prefixBuf) {
							return editorStreamResult{}, false
						}
						prefixes = append(prefixes, p)
					}
					continue
				}
				if bytes.Equal(attrPrefix, []byte("xml")) {
					continue
				}
				return editorStreamResult{}, false
			}
			if isGraphicObj && bytes.Equal(attrName, []byte("ID")) {
				if hasXMLSpecialAttrByte(attrVal) {
					return editorStreamResult{}, false
				}
				objIDBytes = attrVal
			}
			if isTextCheck && bytes.Equal(attrName, []byte("Font")) {
				if hasXMLSpecialAttrByte(attrVal) {
					return editorStreamResult{}, false
				}
				fontBytes = attrVal
			}
			if isResourceRefIDAttrBytes(attrName) {
				if hasXMLSpecialAttrByte(attrVal) {
					return editorStreamResult{}, false
				}
				if len(attrVal) != 0 {
					pending = append(pending, resourcePageAttrRef{role: attrName, val: attrVal})
				}
			}
			if wantsBaseLoc && bytes.Equal(attrName, []byte("BaseLoc")) || wantsLink && bytes.Equal(attrName, []byte("Link")) {
				if hasXMLSpecialAttrByte(attrVal) {
					return editorStreamResult{}, false
				}
				linkBytes = attrVal
			}
		}
		if len(prefix) != 0 && !hasPrefix(prefix) {
			return editorStreamResult{}, false
		}
		if isGraphicObj {
			if len(objIDBytes) != 0 {
				if bytes.Equal(objIDBytes, lastObjBytes) {
					object = lastObjStr
				} else {
					lastObjBytes = objIDBytes
					lastObjStr = string(objIDBytes)
					object = lastObjStr
				}
			} else {
				object = ""
			}
		}
		if isTextCheck && !unsafe {
			if len(fontBytes) == 0 || editorResourceIDBytes(fontBytes) == "" {
				unsafe = true
			}
		}
		if len(pending) != 0 {
			elemName := resourceFastElemName(local)
			for _, ref := range pending {
				var val string
				if bytes.Equal(ref.val, lastValBytes) {
					val = lastValStr
				} else {
					lastValBytes = ref.val
					lastValStr = string(ref.val)
					val = lastValStr
				}
				add(resourceRefIDAttrName(ref.role), val, object, elemName)
			}
		}
		if len(linkBytes) != 0 {
			links = append(links, resolveResourcePath(file.name, "", string(linkBytes)))
		}
		role := ""
		if bytes.Equal(local, []byte("Thumbnail")) || bytes.Equal(local, []byte("Substitution")) || bytes.Equal(local, []byte("DefaultCS")) {
			role = string(local)
		}
		isLinkElem := bytes.Equal(local, []byte("PublicRes")) || bytes.Equal(local, []byte("DocumentRes")) || bytes.Equal(local, []byte("PageRes"))
		if !selfClose {
			stack = append(stack, resourcePageFastFrame{
				prefix:    prefix,
				local:     local,
				object:    object,
				role:      role,
				link:      isLinkElem,
				textStart: pos,
			})
		}
		i = pos
	}
	if !seen || len(stack) != 0 {
		return editorStreamResult{}, false
	}
	return editorStreamResult{
		handled:      true,
		unsafe:       unsafe,
		links:        links,
		cleanName:    cleanName,
		localPageRes: localPageRes,
		localRefs:    localRefs,
	}, true
}

// isResourcePageExcludedElem 判断元素是否为需交由完整XML节点扫描的特殊容器
// 入参: local 元素本地名字节切片
// 返回: bool 是否应回退完整扫描
func isResourcePageExcludedElem(local []byte) bool {
	switch len(local) {
	case 4:
		return bytes.Equal(local, []byte("Data"))
	case 9:
		return bytes.Equal(local, []byte("PageAnnot"))
	case 10:
		return bytes.Equal(local, []byte("Signatures")) || bytes.Equal(local, []byte("CustomTags")) || bytes.Equal(local, []byte("Extensions")) || bytes.Equal(local, []byte("ExtendData"))
	case 11:
		return bytes.Equal(local, []byte("Annotations")) || bytes.Equal(local, []byte("Attachments"))
	default:
		return false
	}
}

// isResourceRefIDAttrBytes 零分配判断属性名是否为标准资源标识引用或AttachID
// 入参: name 无命名空间属性名字节切片
// 返回: bool 是否为资源标识引用属性
func isResourceRefIDAttrBytes(name []byte) bool {
	return resourceRefIDAttrName(name) != ""
}

// resourceRefIDAttrName 将标准资源标识引用属性字节映射为编译期常量字符串以消除堆分配
// 入参: name 无命名空间属性名字节切片
// 返回: string 对应常量属性名，非引用属性时为空
func resourceRefIDAttrName(name []byte) string {
	switch len(name) {
	case 4:
		if bytes.Equal(name, []byte("Font")) {
			return "Font"
		}
	case 5:
		if bytes.Equal(name, []byte("RefId")) {
			return "RefId"
		}
	case 6:
		if bytes.Equal(name, []byte("PageID")) {
			return "PageID"
		}
	case 7:
		if bytes.Equal(name, []byte("PageRef")) {
			return "PageRef"
		}
	case 8:
		if bytes.Equal(name, []byte("Relative")) {
			return "Relative"
		}
		if bytes.Equal(name, []byte("AttachID")) {
			return "AttachID"
		}
	case 9:
		if bytes.Equal(name, []byte("DrawParam")) {
			return "DrawParam"
		}
		if bytes.Equal(name, []byte("ImageMask")) {
			return "ImageMask"
		}
		if bytes.Equal(name, []byte("DefaultCS")) {
			return "DefaultCS"
		}
		if bytes.Equal(name, []byte("Thumbnail")) {
			return "Thumbnail"
		}
	case 10:
		if bytes.Equal(name, []byte("ResourceID")) {
			return "ResourceID"
		}
		if bytes.Equal(name, []byte("ColorSpace")) {
			return "ColorSpace"
		}
		if bytes.Equal(name, []byte("TemplateID")) {
			return "TemplateID"
		}
	case 12:
		if bytes.Equal(name, []byte("Substitution")) {
			return "Substitution"
		}
	}
	return ""
}

// resourceFastElemName 将页面高频元素本地名字节映射为编译期常量字符串，非常规元素按需转换
// 入参: local 元素本地名字节切片
// 返回: string 元素本地名
func resourceFastElemName(local []byte) string {
	switch len(local) {
	case 4:
		if bytes.Equal(local, []byte("Text")) {
			return "Text"
		}
	case 5:
		if bytes.Equal(local, []byte("Layer")) {
			return "Layer"
		}
	case 8:
		if bytes.Equal(local, []byte("Template")) {
			return "Template"
		}
	case 9:
		if bytes.Equal(local, []byte("FillColor")) {
			return "FillColor"
		}
	case 10:
		if bytes.Equal(local, []byte("TextObject")) {
			return "TextObject"
		}
		if bytes.Equal(local, []byte("PathObject")) {
			return "PathObject"
		}
	case 11:
		if bytes.Equal(local, []byte("ImageObject")) {
			return "ImageObject"
		}
		if bytes.Equal(local, []byte("StrokeColor")) {
			return "StrokeColor"
		}
		if bytes.Equal(local, []byte("BorderColor")) {
			return "BorderColor"
		}
	case 15:
		if bytes.Equal(local, []byte("CompositeObject")) {
			return "CompositeObject"
		}
	}
	return string(local)
}

// editorResourceIDBytes 零分配校验非空正十进制ST_ID字节，非法时返回空字符串
// 入参: raw 原始标识字节切片
// 返回: string 规范化十进制标识
func editorResourceIDBytes(raw []byte) string {
	start, end := 0, len(raw)
	for start < end && isXMLByteSpace(raw[start]) {
		start++
	}
	for end > start && isXMLByteSpace(raw[end-1]) {
		end--
	}
	if start == end {
		return ""
	}
	var value uint64
	for i := start; i < end; i++ {
		c := raw[i]
		if c < '0' || c > '9' {
			return ""
		}
		value = value*10 + uint64(c-'0')
		if value > 0xffffffff {
			return ""
		}
	}
	if value == 0 {
		return ""
	}
	return "1"
}

// scanResourcePageSlow 使用标准XML解码器流式收集页面引用与PageRes声明，供特殊结构或语法校验回退
// 入参: ctx 取消上下文, file 页面原文, pages 文件页码
// 返回: editorStreamResult 无副作用单页扫描结果, error 解析或取消错误
func scanResourcePageSlow(ctx context.Context, file *editorFontXML, pages map[string]int) (editorStreamResult, error) {
	d := xml.NewDecoder(&editorXMLReader{data: file.data, ctx: ctx})
	var stack []resourcePageFrame
	var links []string
	var localPageRes []string
	var localRefs []rawResourceRef
	cleanName := cleanPackagePath(file.name)
	page, exists := pages[cleanName]
	if !exists {
		page = -1
	}
	seen, unsafe := false, false
	add := func(role, value, object, elem string) {
		if value != "" {
			localRefs = append(localRefs, rawResourceRef{
				ref:   ResourceReference{File: file.name, PageIndex: page, Object: object, Role: role},
				elem:  elem,
				value: value,
			})
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return editorStreamResult{handled: true}, err
		}
		start := int(d.InputOffset())
		token, err := d.Token()
		if err == io.EOF {
			if !seen {
				return editorStreamResult{}, nil
			}
			return editorStreamResult{
				handled:      true,
				unsafe:       unsafe,
				links:        links,
				cleanName:    cleanName,
				localPageRes: localPageRes,
				localRefs:    localRefs,
			}, nil
		}
		if err != nil {
			return editorStreamResult{handled: true}, err
		}
		switch token := token.(type) {
		case xml.StartElement:
			if len(stack) == 0 {
				if seen {
					return editorStreamResult{handled: true}, fmt.Errorf("multiple XML roots")
				}
				if token.Name.Local != "Page" {
					return editorStreamResult{}, nil
				}
				seen = true
			}
			if classifyOFDNamespace(token.Name.Space) == ofdXMLUnknown || slices.Contains([]string{"Annotations", "PageAnnot", "Attachments", "Signatures", "CustomTags", "Extensions", "ExtendData", "Data"}, token.Name.Local) {
				return editorStreamResult{}, nil
			}
			for _, attr := range token.Attr {
				if attr.Name.Space != "" && attr.Name.Space != "xmlns" && attr.Name.Space != XMLNamespace {
					return editorStreamResult{}, nil
				}
			}
			frame := resourcePageFrame{name: token.Name.Local, start: start}
			parent := ""
			if len(stack) != 0 {
				outer := stack[len(stack)-1]
				if outer.role != "" || outer.link {
					return editorStreamResult{}, nil
				}
				frame.object, parent = outer.object, outer.name
			}
			node := editorXML{name: token.Name, attrs: token.Attr}
			if slices.Contains([]string{"TextObject", "PathObject", "ImageObject", "CompositeObject"}, frame.name) {
				frame.object = node.attr("ID")
			}
			if frame.name == "TextObject" || frame.name == "Text" && parent == "Area" {
				unsafe = unsafe || editorResourceID(node.attr("Font")) == ""
			}
			for _, attr := range token.Attr {
				if attr.Name.Space == "" && (editorResourceReferenceKind(attr.Name.Local, false) == editorReferenceID || attr.Name.Local == "AttachID") {
					add(attr.Name.Local, attr.Value, frame.object, frame.name)
				}
			}
			if slices.Contains([]string{"Thumbnail", "Substitution", "DefaultCS"}, frame.name) {
				frame.role = frame.name
			}
			value := ""
			switch frame.name {
			case "PublicRes", "DocumentRes", "PageRes":
				frame.link = true
			case "Page", "TemplatePage", "CompositeGraphicUnit":
				value = node.attr("BaseLoc")
			case "DrawParam":
				value = node.attr("Link")
			}
			if value != "" {
				links = append(links, resolveResourcePath(file.name, "", value))
			}
			stack = append(stack, frame)
		case xml.EndElement:
			frame := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if frame.role != "" || frame.link {
				node := editorXML{start: frame.start, end: int(d.InputOffset())}
				value := strings.TrimSpace(editorImportText(file.data, &node))
				if frame.role != "" {
					add(frame.role, value, frame.object, frame.name)
				}
				if frame.link && value != "" {
					resolved := resolveResourcePath(file.name, "", value)
					links = append(links, resolved)
					if frame.name == "PageRes" && len(stack) == 1 && stack[0].name == "Page" {
						localPageRes = append(localPageRes, cleanPackagePath(resolved))
					}
				}
			}
		}
	}
}

// resourceMatches 判断资源条目是否匹配指定的资源类型与标识
// 入参: item 资源条目, kind 资源类型, id 资源标识
// 返回: bool 是否匹配
func resourceMatches(item ResourceInfo, kind, id string) bool {
	return item.Kind == kind && (item.ID == id || kind != "Attachment" && sameResourceID(item.ID, id))
}

// findResource 查找当前视图内的资源，不接受调用方提供的任意包路径
// 入参: items 资源列表, kind 资源类型, id 资源标识
// 返回: ResourceInfo 资源信息, error 未找到资源
func findResource(items []ResourceInfo, kind, id string) (ResourceInfo, error) {
	item, _, err := findResourceWithCount(items, kind, id)
	return item, err
}

// findResourceWithCount 查找首个匹配资源并统计同名同类型声明数量
// 入参: items 资源列表, kind 资源类型, id 资源标识
// 返回: ResourceInfo 首个匹配资源, int 匹配总数, error 未找到资源
func findResourceWithCount(items []ResourceInfo, kind, id string) (ResourceInfo, int, error) {
	var first ResourceInfo
	count := 0
	for _, item := range items {
		if resourceMatches(item, kind, id) {
			if count == 0 {
				first = item
			}
			count++
		}
	}
	if count == 0 {
		return ResourceInfo{}, 0, fmt.Errorf("resource not found: %s/%s", kind, id)
	}
	return first, count, nil
}

// findResourceRefTarget 按Resources与ResourceReferences一致的顺序定位引用所属声明与引用项
// 入参: items 资源列表, kind 资源类型, id 资源标识, reference 全局引用下标
// 返回: int 声明条目索引, ResourceReference 命中引用, error 未找到资源或引用错误
func findResourceRefTarget(items []ResourceInfo, kind, id string, reference int) (int, ResourceReference, error) {
	found := false
	rem := reference
	for i, item := range items {
		if !resourceMatches(item, kind, id) {
			continue
		}
		found = true
		if rem >= 0 && rem < len(item.References) {
			return i, item.References[rem], nil
		}
		rem -= len(item.References)
	}
	if !found {
		return -1, ResourceReference{}, fmt.Errorf("resource not found: %s/%s", kind, id)
	}
	return -1, ResourceReference{}, fmt.Errorf("resource reference not found")
}

// resourceExpectedKind 根据承载元素与引用角色推断标准目标资源类别
// 入参: elem 元素局部名, role 引用字段名
// 返回: string 目标资源类别，不确定时为空
func resourceExpectedKind(elem, role string) string {
	switch role {
	case "AttachID":
		return "Attachment"
	case "Font":
		return "Font"
	case "DrawParam", "Relative":
		return "DrawParam"
	case "ColorSpace", "DefaultCS":
		return "ColorSpace"
	case "ImageMask", "Substitution", "Thumbnail":
		return "Image"
	case "ResourceID":
		switch elem {
		case "ImageObject":
			return "Image"
		case "Sound":
			return "Audio"
		case "Movie":
			return "Video"
		case "DrawParam":
			return "DrawParam"
		case "CompositeObject", "CompositeGraphicUnit":
			return "CompositeGraphicUnit"
		}
	}
	return ""
}

// appendUniquePath 向切片追加不重复的非空路径并保持首次出现顺序
// 入参: list 原路径列表, value 待追加路径
// 返回: []string 追加后的路径列表
func appendUniquePath(list []string, value string) []string {
	if value == "" || value == "." || slices.Contains(list, value) {
		return list
	}
	return append(list, value)
}

// recordSingleOwner 记录文件唯一归属者，多归属时标记为星号避免错误绑定单一页面作用域
// 入参: owners 归属映射, key 被引用文件, owner 归属标识
func recordSingleOwner(owners map[string]string, key, owner string) {
	if key == "" || owner == "" {
		return
	}
	if prev, exists := owners[key]; exists && prev != owner {
		owners[key] = "*"
		return
	}
	owners[key] = owner
}

// resourceReferenceOwner 查找承载引用的资源定义或最外层图元，图层只承接其自身的绘制参数
// 入参: node 引用节点
// 返回: string 图元或资源标识，无法映射时为空
func resourceReferenceOwner(node *editorXML) string {
	id := ""
	for current := node; current != nil; current = current.parent {
		if !current.matchesOFD(current.name.Local) {
			return ""
		}
		if slices.Contains([]string{"TextObject", "PathObject", "ImageObject", "CompositeObject", "CompositeGraphicUnit"}, current.name.Local) || current.parent != nil && current.name.Local == editorResourceElement(current.parent.name.Local) {
			id = editorResourceID(current.attr("ID"))
		}
		if id == "" && current.matchesOFD("Layer") {
			id = editorResourceID(current.attr("ID"))
		}
	}
	return id
}

// Resources 列出当前文档及所选版本的资源，标记缺失文件，不读取二进制内容或执行媒体动作
// 重复查询复用已完成的扫描，返回值及引用位置与阅读器相互独立
// 入参: ctx 取消上下文
// 返回: []ResourceInfo 资源及引用位置, error 结构或读取错误
func (r *Reader) Resources(ctx context.Context) ([]ResourceInfo, error) {
	items, err := r.resourceList(ctx)
	if err != nil {
		return nil, err
	}
	result := slices.Clone(items)
	for i := range result {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result[i].References = slices.Clone(result[i].References)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// ResourceSummaries 列出资源摘要及引用总数，不复制引用明细
// 入参: ctx 取消上下文
// 返回: []ResourceSummary 资源摘要, error 查询错误
func (r *Reader) ResourceSummaries(ctx context.Context) ([]ResourceSummary, error) {
	items, err := r.resourceList(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]ResourceSummary, len(items))
	for i, item := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result[i] = ResourceSummary{ResourceInfo: item, ReferenceCount: len(item.References)}
		result[i].References = nil
	}
	return result, ctx.Err()
}

// DeclaredResourceSummaries 列出文档级声明资源与附件摘要而不扫描页面引用，已存在完整摘要缓存时直接复用
// 入参: ctx 取消上下文
// 返回: []ResourceSummary 文档级资源摘要, error 读取或取消错误
func (r *Reader) DeclaredResourceSummaries(ctx context.Context) ([]ResourceSummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.resourceInfoCache != nil {
		return r.ResourceSummaries(ctx)
	}
	if r.sharedResourceList != nil && r.liveState == nil && len(r.currentFiles()) == 0 && len(r.currentMemPages()) == 0 {
		r.sharedResourceList.mu.Lock()
		ready := r.sharedResourceList.ready && r.sharedResourceList.ignoreCase == r.compatibility.IgnorePathCase
		cached := r.sharedResourceList.items
		r.sharedResourceList.mu.Unlock()
		if ready {
			result := make([]ResourceSummary, len(cached))
			for i, item := range cached {
				result[i] = ResourceSummary{ResourceInfo: item, ReferenceCount: len(item.References)}
				result[i].References = nil
			}
			return result, nil
		}
	}
	doc, err := r.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	var resPaths []string
	seenRes := make(map[string]bool, len(doc.CommonData.PublicRes)+len(doc.CommonData.DocumentRes))
	for _, list := range [][]string{doc.CommonData.PublicRes, doc.CommonData.DocumentRes} {
		for _, loc := range list {
			full := cleanPackagePath(r.ResPath(loc))
			if full == "" || full == "." || seenRes[full] {
				continue
			}
			seenRes[full] = true
			resPaths = append(resPaths, full)
		}
	}
	slices.Sort(resPaths)
	items := make([]ResourceSummary, 0, len(r.fontCache)+len(r.mediaCache)+len(r.colorSpaceCache)+len(r.drawParamCache))
	fillMeta := func(item *ResourceInfo) {
		if item.File != "" {
			actual := r.resolvePackagePath(item.File)
			files := r.currentFiles()
			if data, ok := files[actual]; ok {
				item.Size = uint64(len(data))
			} else if file, ok := r.packageFile(actual); ok {
				item.Size = file.UncompressedSize64
			} else if size, ok := r.encryptedSource().size(actual); ok {
				item.Size = size
			} else {
				item.Missing = true
			}
		} else {
			item.Missing = item.Kind != "Font" && item.Kind != "ColorSpace" && item.Kind != "DrawParam"
		}
	}
	for _, resPath := range resPaths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		parsed, parseErr := r.parseResFileContext(ctx, resPath)
		if parseErr != nil {
			return nil, parseErr
		}
		if parsed == nil {
			continue
		}
		for _, id := range slices.Sorted(maps.Keys(parsed.colorSpaces.exact)) {
			cs := parsed.colorSpaces.exact[id]
			if cs == nil {
				continue
			}
			item := ResourceInfo{Kind: "ColorSpace", ID: editorResourceID(cs.ID), Name: cs.Type}
			if item.ID == "" {
				continue
			}
			if profile := strings.TrimSpace(cs.Profile); profile != "" {
				item.File = r.ResPath(profile)
				item.Format = "ICC"
			}
			if item.Name == "" && item.File != "" {
				item.Name = path.Base(item.File)
			}
			fillMeta(&item)
			items = append(items, ResourceSummary{ResourceInfo: item})
		}
		for _, id := range slices.Sorted(maps.Keys(parsed.fonts.exact)) {
			f := parsed.fonts.exact[id]
			if f == nil {
				continue
			}
			item := ResourceInfo{Kind: "Font", ID: editorResourceID(f.ID), Name: f.FontName}
			if item.ID == "" {
				continue
			}
			if f.FontFile != "" {
				item.File = r.ResPath(f.FontFile)
			}
			if item.Name == "" && item.File != "" {
				item.Name = path.Base(item.File)
			}
			fillMeta(&item)
			items = append(items, ResourceSummary{ResourceInfo: item})
		}
		for _, id := range slices.Sorted(maps.Keys(parsed.medias.exact)) {
			m := parsed.medias.exact[id]
			if !slices.Contains([]string{"Image", "Audio", "Video"}, m.Type) {
				continue
			}
			item := ResourceInfo{Kind: m.Type, ID: editorResourceID(m.ID), Format: m.Format}
			if item.ID == "" {
				continue
			}
			if m.MediaFile != "" {
				item.File = r.ResPath(m.MediaFile)
			}
			if item.Name == "" && item.File != "" {
				item.Name = path.Base(item.File)
			}
			fillMeta(&item)
			items = append(items, ResourceSummary{ResourceInfo: item})
		}
		for _, id := range slices.Sorted(maps.Keys(parsed.drawParams.exact)) {
			dp := parsed.drawParams.exact[id]
			if dp == nil {
				continue
			}
			normID := editorResourceID(dp.ID)
			if normID == "" {
				continue
			}
			item := ResourceInfo{Kind: "DrawParam", ID: normID, Name: "DrawParam " + normID}
			fillMeta(&item)
			items = append(items, ResourceSummary{ResourceInfo: item})
		}
	}
	attachments, err := r.attachmentsContext(ctx, true)
	if err != nil {
		return nil, err
	}
	for _, att := range attachments {
		item := ResourceInfo{Kind: "Attachment", ID: att.ID, Name: att.Name, Format: att.Format, File: r.ResPath(att.FileLoc)}
		fillMeta(&item)
		items = append(items, ResourceSummary{ResourceInfo: item})
	}
	return items, ctx.Err()
}

// ResourceReferences 分页读取当前文档及版本的资源引用，顺序与Resources一致
// 入参: ctx 取消上下文, kind 类型, id 标识, offset 起始位置, limit 最大数量
// 返回: []ResourceReference 独立引用副本, error 查询或分页参数错误
func (r *Reader) ResourceReferences(ctx context.Context, kind, id string, offset, limit int) ([]ResourceReference, error) {
	if offset < 0 || limit < 1 {
		return nil, fmt.Errorf("invalid resource reference range")
	}
	items, err := r.resourceList(ctx)
	if err != nil {
		return nil, err
	}
	var refs []ResourceReference
	found := false
	for _, item := range items {
		if resourceMatches(item, kind, id) {
			found = true
			refs = append(refs, item.References...)
		}
	}
	if !found {
		return nil, fmt.Errorf("resource not found: %s/%s", kind, id)
	}
	if offset >= len(refs) {
		return []ResourceReference{}, ctx.Err()
	}
	return slices.Clone(refs[offset : offset+min(limit, len(refs)-offset)]), ctx.Err()
}

// OpenResource 打开当前资源的原始文件，ColorSpace导出ICC，无ICC或内联DrawParam不提供文件流
// 外部字体同样无可导出的内嵌文件，定义读取使用ColorSpace或DrawParam
// 入参: ctx 取消上下文, kind 资源类型, id 资源标识
// 返回: io.ReadCloser 文件流，由调用方关闭, error 资源或文件错误
func (r *Reader) OpenResource(ctx context.Context, kind, id string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if kind == "Attachment" {
		return r.OpenAttachmentContext(ctx, id)
	}
	if r.resourceInfoCache != nil {
		item, count, err := findResourceWithCount(r.resourceInfoCache, kind, id)
		if err != nil {
			return nil, err
		}
		if count == 1 {
			if item.File == "" {
				return nil, fmt.Errorf("resource has no embedded file")
			}
			stream, err := r.openFile(item.File)
			if err != nil {
				return nil, err
			}
			return imageInput{ReadCloser: stream, ctx: ctx}, nil
		}
	}
	fileLoc, found, err := r.locateResourceFileContext(ctx, kind, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("resource not found: %s/%s", kind, id)
	}
	if fileLoc == "" {
		return nil, fmt.Errorf("resource has no embedded file")
	}
	stream, err := r.openFile(r.ResPath(fileLoc))
	if err != nil {
		return nil, err
	}
	return imageInput{ReadCloser: stream, ctx: ctx}, nil
}

// Media 获取已加载的音视频资源，页面资源须先读取所属页面
// 不加载注解或签名
// 入参: id 资源标识
// 返回: MultiMedia 资源信息, error 资源缺失或类型错误
func (r *Reader) Media(id string) (MultiMedia, error) {
	if _, err := r.docStructure(); err != nil {
		return MultiMedia{}, err
	}
	media, ok := r.docMedias.get(id)
	if !ok || (media.Type != "Audio" && media.Type != "Video") {
		if candidate, found := resourceValue(r.mediaCache, id); found && (candidate.Type == "Audio" || candidate.Type == "Video") {
			media, ok = candidate, true
		} else {
			ok = false
		}
	}
	if !ok {
		for _, name := range slices.Sorted(maps.Keys(r.resFileCache)) {
			if parsed := r.resFileCache[name]; parsed != nil {
				if candidate, found := parsed.medias.get(id); found && (candidate.Type == "Audio" || candidate.Type == "Video") {
					media, ok = candidate, true
					break
				}
			}
		}
	}
	if !ok || media.Type != "Audio" && media.Type != "Video" {
		return MultiMedia{}, fmt.Errorf("audio or video resource %q is unavailable", id)
	}
	return media, nil
}

// OpenMedia 打开文档内音视频原始数据，不解码或执行播放
// 入参: id 资源标识
// 返回: io.ReadCloser 数据流，由调用方关闭, error 资源或文件读取错误
func (r *Reader) OpenMedia(id string) (io.ReadCloser, error) {
	media, err := r.Media(id)
	if err != nil {
		return nil, err
	}
	return r.openFile(r.ResPath(media.MediaFile))
}

// ResourceLocations 定位当前文档及版本内的一处资源引用，返回各页面上的可见使用范围
// 模板、图案和复合资源沿引用关系定位承载图元，不将资源声明位置当作页面位置
// 入参: ctx 取消上下文, kind 资源类型, id 资源标识, reference 为Resources返回的引用索引
// 返回: []ResourceLocation 页面位置，无可见图元时为空, error 引用、度量或取消错误
func (r *Renderer) ResourceLocations(ctx context.Context, kind, id string, reference int) ([]ResourceLocation, error) {
	catalog, err := r.reader.resourceCatalog(ctx)
	if err != nil {
		return nil, err
	}
	targetIdx, ref, err := findResourceRefTarget(catalog.items, kind, id, reference)
	if err != nil {
		return nil, err
	}
	doc, err := r.reader.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	wanted := make(map[string]bool)
	users := make(map[string][]string)
	for extFile, parentRes := range catalog.extParents {
		if parentRes != "" && parentRes != "*" {
			users["file:"+extFile] = append(users["file:"+extFile], parentRes)
		}
	}
	for _, fileName := range slices.Sorted(maps.Keys(catalog.scan.files)) {
		file := catalog.scan.files[fileName]
		cleanName := cleanPackagePath(file.name)
		root, err := parseEditorXMLContext(ctx, file.data)
		if err != nil {
			return nil, err
		}
		isResRoot := root.matchesOFD("Res")
		_, isExtFile := catalog.extParents[cleanName]
		var visit func(*editorXML, string) error
		visit = func(node *editorXML, object string) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !node.matchesOFD(node.name.Local) || node.matchesOFD("Attachments") {
				return nil
			}
			if slices.Contains([]string{"TextObject", "PathObject", "ImageObject", "CompositeObject"}, node.name.Local) {
				object = node.attr("ID")
			}
			ownerID := resourceReferenceOwner(node)
			ownerNode := ""
			if ownerID != "" {
				if isResRoot {
					if declKind := catalog.resKinds[cleanName][ownerID]; declKind != "" {
						ownerNode = "res:" + cleanName + ":" + declKind + ":" + ownerID
					}
				} else if isExtFile {
					ownerNode = "file:" + cleanName
				} else {
					ownerNode = "obj:" + cleanName + ":" + ownerID
				}
			}
			if ownerNode != "" && resourceColorNode(node) && node.attr("ColorSpace") == "" && doc.CommonData.DefaultCS != 0 {
				defCS := fmt.Sprint(doc.CommonData.DefaultCS)
				if depNode := catalog.resolveScopedDepNode(cleanName, node.name.Local, "ColorSpace", defCS); depNode != "" && depNode != ownerNode {
					users[depNode] = append(users[depNode], ownerNode)
				}
				if ref.Role == "DefaultCS" {
					if idx, ok := catalog.resolveRefIndex(cleanName, node.name.Local, "ColorSpace", defCS); ok && idx == targetIdx {
						wanted[ownerNode] = true
					}
				}
			}
			add := func(role, value string) {
				if ownerNode == "" {
					return
				}
				if role != "AttachID" {
					if depNode := catalog.resolveScopedDepNode(cleanName, node.name.Local, role, value); depNode != "" && depNode != ownerNode {
						users[depNode] = append(users[depNode], ownerNode)
					}
				}
				if file.name == ref.File && object == ref.Object && role == ref.Role {
					if idx, ok := catalog.resolveRefIndex(cleanName, node.name.Local, role, value); ok && idx == targetIdx {
						wanted[ownerNode] = true
					}
				}
			}
			for _, attr := range node.attrs {
				if attr.Name.Space == "" && (editorResourceReferenceKind(attr.Name.Local, isResRoot) == editorReferenceID || attr.Name.Local == "AttachID") {
					add(attr.Name.Local, attr.Value)
				}
			}
			if slices.Contains([]string{"Thumbnail", "Substitution"}, node.name.Local) {
				add(node.name.Local, strings.TrimSpace(editorImportText(file.data, node)))
			}
			parent := node.parent
			for parent != nil && parent.matchesOFD("PageBlock") {
				parent = parent.parent
			}
			if !isResRoot && !isExtFile && ownerNode != "" && parent != nil && parent.matchesOFD("Layer") {
				if layer := editorResourceID(parent.attr("ID")); layer != "" {
					layerNode := "obj:" + cleanName + ":" + layer
					if layerNode != ownerNode {
						users[layerNode] = append(users[layerNode], ownerNode)
					}
				}
			}
			for _, child := range node.children {
				if err := visit(child, object); err != nil {
					return err
				}
			}
			return nil
		}
		if err := visit(root, ""); err != nil {
			return nil, err
		}
	}
	queue := slices.Sorted(maps.Keys(wanted))
	for len(queue) != 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		current := queue[0]
		queue = queue[1:]
		for _, user := range users[current] {
			if !wanted[user] {
				wanted[user] = true
				queue = append(queue, user)
			}
		}
	}
	hasObjectWanted := false
	for node := range wanted {
		if strings.HasPrefix(node, "obj:") {
			hasObjectWanted = true
			break
		}
	}
	collectTargets := func(files ...string) map[string]*StructureTarget {
		var targets map[string]*StructureTarget
		for _, cf := range files {
			prefix := "obj:" + cf + ":"
			for node := range wanted {
				if strings.HasPrefix(node, prefix) {
					objID := strings.TrimPrefix(node, prefix)
					if objID != "" {
						if targets == nil {
							targets = make(map[string]*StructureTarget)
						}
						if targets[objID] == nil {
							targets[objID] = &StructureTarget{ID: objID}
						}
					}
				}
			}
		}
		return targets
	}
	var result []ResourceLocation
	for page := range doc.Pages.Page {
		if ref.PageIndex >= 0 && ref.PageIndex != page || !hasObjectWanted {
			continue
		}
		content, err := r.reader.readPageContentByIndexReadOnly(ctx, page, false)
		if err != nil {
			return nil, err
		}
		pageRef := doc.Pages.Page[page]
		var pageHits []ResourceLocation
		walkPart := func(part PageContent, renderAnnots bool, targets map[string]*StructureTarget) error {
			if len(targets) == 0 {
				return nil
			}
			prevAnnots, prevPageCtx := r.renderAnnotations, r.pageContext
			r.renderAnnotations, r.pageContext = renderAnnots, ctx
			defer func() { r.renderAnnotations, r.pageContext = prevAnnots, prevPageCtx }()
			visitor := &structureVisitor{ctx: ctx, renderer: r, targets: targets, boundsOnly: true}
			if err := r.WalkPageContext(ctx, &part, visitor); err != nil {
				return err
			}
			for _, objID := range slices.Sorted(maps.Keys(targets)) {
				box := targets[objID].Bounds
				if box.W > 0 && box.H > 0 {
					pageHits = append(pageHits, ResourceLocation{Page: page + 1, Object: objID, Bounds: box})
				}
			}
			return nil
		}
		for _, tplRef := range content.Template {
			for _, tpl := range doc.CommonData.TemplatePage {
				if sameResourceID(tpl.ID, tplRef.TemplateID) {
					tplPart := *content
					tplPart.Content = Content{}
					tplPart.Template = []Template{tplRef}
					if err := walkPart(tplPart, false, collectTargets(cleanPackagePath(r.reader.ResPath(tpl.BaseLoc)))); err != nil {
						return nil, err
					}
					break
				}
			}
		}
		pagePart := *content
		pagePart.Template = nil
		if err := walkPart(pagePart, false, collectTargets(cleanPackagePath(r.reader.ResPath(pageRef.BaseLoc)))); err != nil {
			return nil, err
		}
		if pageKey := editorResourceID(pageRef.ID); pageKey != "" {
			annotPart := *content
			annotPart.Content = Content{}
			annotPart.Template = nil
			if err := walkPart(annotPart, true, collectTargets(catalog.annotByPage[pageKey]...)); err != nil {
				return nil, err
			}
		}
		slices.SortStableFunc(pageHits, func(a, b ResourceLocation) int {
			return cmp.Compare(a.Object, b.Object)
		})
		result = append(result, pageHits...)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// add 加入资源声明，拒绝同一资源文件内的重复标识，允许不同资源文件声明同名标识
// 入参: item 资源信息, node 声明位置
// 返回: error 标识冲突
func (c *resourceCatalog) add(item ResourceInfo, node editorFontText) error {
	if item.Kind == "Attachment" {
		key := "Attachment/" + item.ID
		if _, exists := c.nodes[key]; exists {
			return fmt.Errorf("duplicate resource %s", key)
		}
		c.nodes[key] = node
		c.items = append(c.items, item)
		c.itemFiles = append(c.itemFiles, "")
		return nil
	}
	fileName := ""
	if node.file != nil {
		fileName = cleanPackagePath(node.file.name)
	}
	if fileName != "" {
		fileKey := fileName + "\x00" + item.ID
		if prevKind, exists := c.fileIDs[fileKey]; exists {
			if prevKind == item.Kind {
				return fmt.Errorf("duplicate resource %s/%s", item.Kind, item.ID)
			}
			return fmt.Errorf("conflicting resource ID %s", item.ID)
		}
		c.fileIDs[fileKey] = item.Kind
		if c.resKinds[fileName] == nil {
			c.resKinds[fileName] = make(map[string]string)
		}
		c.resKinds[fileName][item.ID] = item.Kind
	}
	key := item.Kind + "/" + item.ID
	if _, exists := c.nodes[key]; !exists {
		c.nodes[key] = node
	}
	if fileName != "" {
		c.nodes[fileName+":"+key] = node
	}
	c.items = append(c.items, item)
	c.itemFiles = append(c.itemFiles, fileName)
	return nil
}

// scopeForFile 返回指定XML文件在资源解析时遵循的局部至文档级作用域链
// 入参: name 包内XML路径
// 返回: []string 按优先级排列的资源文件路径
func (c *resourceCatalog) scopeForFile(name string) []string {
	if scope, ok := c.fileScopes[cleanPackagePath(name)]; ok {
		return scope
	}
	return c.docScope
}

// resolveRefIndex 按引用所在文件的作用域链与期望类型定位实际命中的资源条目索引
// 入参: file 引用所在文件, elem 引用所在元素名, role 引用字段角色, rawValue 原始标识文本
// 返回: int 命中的catalog.items索引, bool 是否命中公开资源
func (c *resourceCatalog) resolveRefIndex(file, elem, role, rawValue string) (int, bool) {
	if role == "AttachID" {
		idx, ok := c.itemIndex["Attachment\x00"+rawValue]
		return idx, ok
	}
	if slices.Contains([]string{"TemplateID", "PageID", "PageRef", "RefId"}, role) {
		return -1, false
	}
	id := editorResourceID(rawValue)
	if id == "" {
		return -1, false
	}
	expected := resourceExpectedKind(elem, role)
	scope := c.scopeForFile(file)
	if expected == "CompositeGraphicUnit" {
		for _, resFile := range scope {
			if c.resKinds[resFile][id] == "CompositeGraphicUnit" {
				return -1, false
			}
		}
	} else if expected != "" {
		for _, resFile := range scope {
			if idx, ok := c.itemIndex[resFile+"\x00"+expected+"\x00"+id]; ok {
				return idx, true
			}
		}
	}
	for _, resFile := range scope {
		kind := c.resKinds[resFile][id]
		if kind == "" || kind == "CompositeGraphicUnit" {
			continue
		}
		if idx, ok := c.itemIndex[resFile+"\x00"+kind+"\x00"+id]; ok {
			return idx, true
		}
	}
	return -1, false
}

// resolveScopedDepNode 解析引用在当前文件作用域内命中的资源声明图节点键
// 入参: file 引用所在文件, elem 引用所在元素名, role 引用字段角色, rawValue 原始标识文本
// 返回: string 作用域限定的资源声明图节点键
func (c *resourceCatalog) resolveScopedDepNode(file, elem, role, rawValue string) string {
	if role == "AttachID" || slices.Contains([]string{"TemplateID", "PageID", "PageRef", "RefId"}, role) {
		return ""
	}
	id := editorResourceID(rawValue)
	if id == "" {
		return ""
	}
	expected := resourceExpectedKind(elem, role)
	scope := c.scopeForFile(file)
	if expected != "" {
		for _, resFile := range scope {
			if c.resKinds[resFile][id] == expected {
				return "res:" + resFile + ":" + expected + ":" + id
			}
		}
	}
	for _, resFile := range scope {
		if kind := c.resKinds[resFile][id]; kind != "" {
			return "res:" + resFile + ":" + kind + ":" + id
		}
	}
	return ""
}

// resourceList 缓存当前阅读视图的资源摘要，支持只读Fork间并发共享与Singleflight合并，不保留扫描使用的XML树
// 入参: ctx 取消上下文
// 返回: []ResourceInfo 内部只读摘要, error 扫描或取消错误
func (r *Reader) resourceList(ctx context.Context) ([]ResourceInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.resourceInfoCache != nil {
		return r.resourceInfoCache, nil
	}
	canShare := r.sharedResourceList != nil && r.liveState == nil && len(r.currentFiles()) == 0 && len(r.currentMemPages()) == 0
	var store *resourceListStore
	var loadingCh chan struct{}
	if canShare {
		store = r.sharedResourceList
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			store.mu.Lock()
			if store.ready && store.ignoreCase == r.compatibility.IgnorePathCase {
				cached := store.items
				store.mu.Unlock()
				r.resourceInfoCache = cached
				return cached, nil
			}
			if store.loading != nil {
				ch := store.loading
				store.mu.Unlock()
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-ch:
					continue
				}
			}
			loadingCh = make(chan struct{})
			store.loading = loadingCh
			store.mu.Unlock()
			break
		}
		defer func() {
			if loadingCh != nil {
				store.mu.Lock()
				if store.loading == loadingCh {
					store.loading = nil
				}
				store.mu.Unlock()
				close(loadingCh)
			}
		}()
	}
	catalog, err := r.resourceCatalogMode(ctx, false)
	if err != nil {
		return nil, err
	}
	r.resourceInfoCache = catalog.items
	if canShare && ctx.Err() == nil {
		store.mu.Lock()
		store.items = catalog.items
		store.ignoreCase = r.compatibility.IgnorePathCase
		store.ready = true
		store.mu.Unlock()
	}
	return r.resourceInfoCache, nil
}

// resourceCatalog 单次解析标准内容路径，复用字体扫描的XML树收集资源声明及引用
// 结果按文件名及原节点顺序归集，不把任意数字属性作为资源引用
// 入参: ctx 取消上下文
// 返回: *resourceCatalog 资源索引, error 结构或读取错误
func (r *Reader) resourceCatalog(ctx context.Context) (*resourceCatalog, error) {
	return r.resourceCatalogMode(ctx, true)
}

// resourceCatalogMode 只读查询不保留图元节点及页面原文，编辑查询保留原节点
// 入参: ctx 取消上下文, retain 是否保留编辑节点及原文
// 返回: *resourceCatalog 资源索引, error 结构或读取错误
func (r *Reader) resourceCatalogMode(ctx context.Context, retain bool) (*resourceCatalog, error) {
	catalog := &resourceCatalog{
		docRes:      make(map[string]bool),
		pageScopes:  make(map[string][]string),
		fileScopes:  make(map[string][]string),
		annotByPage: make(map[string][]string),
		extParents:  make(map[string]string),
		resKinds:    make(map[string]map[string]string),
		items:       []ResourceInfo{},
		nodes:       make(map[string]editorFontText),
		fileIDs:     make(map[string]string),
	}
	pages := make(map[string]int)
	pageIDToFile := make(map[string]string)
	isPageOrTpl := make(map[string]bool)
	doc, err := r.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	for _, list := range [][]string{doc.CommonData.DocumentRes, doc.CommonData.PublicRes} {
		for _, loc := range slices.Backward(list) {
			if name := r.ResPath(loc); name != "" && name != "." {
				catalog.docRes[name] = true
				catalog.docScope = appendUniquePath(catalog.docScope, name)
			}
		}
	}
	for i, page := range doc.Pages.Page {
		name := cleanPackagePath(r.ResPath(page.BaseLoc))
		isPageOrTpl[name] = true
		if _, exists := pages[name]; exists {
			pages[name] = -1
		} else {
			pages[name] = i
		}
		if id := editorResourceID(page.ID); id != "" {
			if prev, exists := pageIDToFile[id]; exists && prev != name {
				pageIDToFile[id] = "*"
			} else {
				pageIDToFile[id] = name
			}
		}
	}
	for _, page := range doc.CommonData.TemplatePage {
		name := cleanPackagePath(r.ResPath(page.BaseLoc))
		isPageOrTpl[name] = true
		pages[name] = -1
	}
	var rawRefs []rawResourceRef
	declaredPageRes := make(map[string][]string)
	annotOwners := make(map[string]string)
	extResOwners := make(map[string]string)
	scan, err := scanEditorFontFilesMode(ctx, r, r.DocumentIndex(), func(file *editorFontXML, root *editorXML) error {
		name := file.name
		cleanName := cleanPackagePath(name)
		if root.matchesOFD("Res") {
			base := root.attr("BaseLoc")
			for _, group := range root.children {
				for _, node := range group.children {
					if group.matchesOFD("CompositeGraphicUnits") && node.matchesOFD("CompositeGraphicUnit") {
						cguID := editorResourceID(node.attr("ID"))
						if cguID != "" {
							if catalog.resKinds[cleanName] == nil {
								catalog.resKinds[cleanName] = make(map[string]string)
							}
							if catalog.resKinds[cleanName][cguID] == "" {
								catalog.resKinds[cleanName][cguID] = "CompositeGraphicUnit"
							}
							if loc := strings.TrimSpace(node.attr("BaseLoc")); loc != "" {
								extFile := cleanPackagePath(resolveResourcePath(name, base, loc))
								recordSingleOwner(catalog.extParents, extFile, "res:"+cleanName+":CompositeGraphicUnit:"+cguID)
								recordSingleOwner(extResOwners, extFile, cleanName)
							}
						}
						continue
					}
					item := ResourceInfo{ID: editorResourceID(node.attr("ID"))}
					field := ""
					if group.matchesOFD("Fonts") && node.matchesOFD("Font") {
						item.Kind, item.Name, field = "Font", node.attr("FontName"), "FontFile"
					} else if group.matchesOFD("MultiMedias") && node.matchesOFD("MultiMedia") && slices.Contains([]string{"Image", "Audio", "Video"}, node.attr("Type")) {
						item.Kind, item.Format, field = node.attr("Type"), node.attr("Format"), "MediaFile"
					} else if group.matchesOFD("ColorSpaces") && node.matchesOFD("ColorSpace") {
						item.Kind, item.Name = "ColorSpace", node.attr("Type")
						if profile := strings.TrimSpace(node.attr("Profile")); profile != "" {
							item.File = resolveResourcePath(name, base, profile)
							item.Format = "ICC"
						}
					} else if group.matchesOFD("DrawParams") && node.matchesOFD("DrawParam") {
						item.Kind, item.Name = "DrawParam", "DrawParam "+item.ID
						if loc := strings.TrimSpace(node.attr("Link")); loc != "" && item.ID != "" {
							extFile := cleanPackagePath(resolveResourcePath(name, base, loc))
							recordSingleOwner(catalog.extParents, extFile, "res:"+cleanName+":DrawParam:"+item.ID)
							recordSingleOwner(extResOwners, extFile, cleanName)
						}
					} else {
						continue
					}
					if item.ID == "" {
						return fmt.Errorf("invalid resource ID")
					}
					if target := node.child(field); target != nil {
						location := strings.TrimSpace(editorImportText(file.data, target))
						if location != "" {
							item.File = resolveResourcePath(name, base, location)
						}
					}
					if item.Name == "" {
						item.Name = path.Base(item.File)
					}
					if err := catalog.add(item, editorFontText{file: file, node: node}); err != nil {
						return err
					}
				}
			}
		}
		if root.matchesOFD("Page") {
			for _, child := range root.children {
				if child.matchesOFD("PageRes") {
					loc := strings.TrimSpace(editorImportText(file.data, child))
					if loc != "" {
						declaredPageRes[cleanName] = append(declaredPageRes[cleanName], cleanPackagePath(resolveResourcePath(name, "", loc)))
					}
				}
			}
		}
		if root.matchesOFD("Annotations") {
			for _, child := range root.children {
				if !child.matchesOFD("Page") {
					continue
				}
				pageID := editorResourceID(child.attr("PageID"))
				loc := strings.TrimSpace(child.attr("FileLoc"))
				if loc == "" {
					if locNode := child.child("FileLoc"); locNode != nil {
						loc = strings.TrimSpace(editorImportText(file.data, locNode))
					}
				}
				if loc == "" || pageID == "" {
					continue
				}
				annotFile := cleanPackagePath(resolveResourcePath(name, "", loc))
				catalog.annotByPage[pageID] = appendUniquePath(catalog.annotByPage[pageID], annotFile)
				recordSingleOwner(annotOwners, annotFile, pageIDToFile[pageID])
			}
		}
		page := -1
		if index, ok := pages[cleanName]; ok {
			page = index
		}
		isResRoot := root.matchesOFD("Res")
		var visit func(*editorXML, string) error
		visit = func(node *editorXML, object string) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !node.matchesOFD(node.name.Local) || node.matchesOFD("Attachments") {
				return nil
			}
			if slices.Contains([]string{"TextObject", "PathObject", "ImageObject", "CompositeObject"}, node.name.Local) {
				object = node.attr("ID")
			}
			if retain && node.matchesOFD("ImageObject") {
				catalog.images = append(catalog.images, editorFontText{file: file, node: node})
			}
			add := func(role, value string) {
				if value != "" {
					rawRefs = append(rawRefs, rawResourceRef{
						ref:   ResourceReference{File: name, PageIndex: page, Object: object, Role: role},
						elem:  node.name.Local,
						value: value,
					})
				}
			}
			for _, attr := range node.attrs {
				if attr.Name.Space == "" && (editorResourceReferenceKind(attr.Name.Local, isResRoot) == editorReferenceID || attr.Name.Local == "AttachID") {
					add(attr.Name.Local, attr.Value)
				}
			}
			if slices.Contains([]string{"Thumbnail", "Substitution", "DefaultCS"}, node.name.Local) {
				add(node.name.Local, strings.TrimSpace(editorImportText(file.data, node)))
			}
			for _, child := range node.children {
				if err := visit(child, object); err != nil {
					return err
				}
			}
			return nil
		}
		return visit(root, "")
	}, retain, func(scanCtx context.Context, file *editorFontXML) (editorStreamResult, error) {
		return scanResourcePageResult(scanCtx, file, pages)
	}, func(res editorStreamResult) {
		if len(res.localPageRes) > 0 {
			declaredPageRes[res.cleanName] = append(declaredPageRes[res.cleanName], res.localPageRes...)
		}
		if len(res.localRefs) > 0 {
			rawRefs = append(rawRefs, res.localRefs...)
		}
	})
	if err != nil {
		return nil, err
	}
	catalog.scan = scan
	order := make([]int, len(catalog.items))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Compare(catalog.itemFiles[a], catalog.itemFiles[b])
	})
	sortedItems := make([]ResourceInfo, len(catalog.items))
	sortedFiles := make([]string, len(catalog.itemFiles))
	for i, idx := range order {
		sortedItems[i] = catalog.items[idx]
		sortedFiles[i] = catalog.itemFiles[idx]
	}
	catalog.items = sortedItems
	catalog.itemFiles = sortedFiles
	for i := len(catalog.items) - 1; i >= 0; i-- {
		key := catalog.items[i].Kind + "/" + catalog.items[i].ID
		if node, ok := catalog.nodes[catalog.itemFiles[i]+":"+key]; ok {
			catalog.nodes[key] = node
		}
	}
	slices.SortStableFunc(catalog.images, func(a, b editorFontText) int {
		return cmp.Compare(a.file.name, b.file.name)
	})
	attachments, err := r.attachmentsContext(ctx, true)
	if err != nil {
		return nil, err
	}
	for _, attachment := range attachments {
		item := ResourceInfo{Kind: "Attachment", ID: attachment.ID, Name: attachment.Name, Format: attachment.Format, File: r.ResPath(attachment.FileLoc), Complete: !scan.unsafe}
		if err := catalog.add(item, editorFontText{}); err != nil {
			return nil, err
		}
	}
	resPageOwners := make(map[string][]string)
	for pFile := range isPageOrTpl {
		var scope []string
		for _, res := range slices.Backward(declaredPageRes[pFile]) {
			scope = appendUniquePath(scope, res)
			resPageOwners[res] = appendUniquePath(resPageOwners[res], pFile)
		}
		for _, dRes := range catalog.docScope {
			scope = appendUniquePath(scope, dRes)
		}
		catalog.pageScopes[pFile] = scope
		catalog.fileScopes[pFile] = scope
	}
	for pFile, local := range declaredPageRes {
		if _, exists := catalog.pageScopes[pFile]; exists {
			continue
		}
		var scope []string
		for _, res := range slices.Backward(local) {
			scope = appendUniquePath(scope, res)
			resPageOwners[res] = appendUniquePath(resPageOwners[res], pFile)
		}
		for _, dRes := range catalog.docScope {
			scope = appendUniquePath(scope, dRes)
		}
		catalog.pageScopes[pFile] = scope
		catalog.fileScopes[pFile] = scope
	}
	for resFile := range catalog.resKinds {
		if catalog.docRes[resFile] {
			catalog.fileScopes[resFile] = catalog.docScope
			continue
		}
		if owners := resPageOwners[resFile]; len(owners) == 1 {
			catalog.fileScopes[resFile] = catalog.pageScopes[owners[0]]
		} else {
			scope := []string{resFile}
			for _, dRes := range catalog.docScope {
				scope = appendUniquePath(scope, dRes)
			}
			catalog.fileScopes[resFile] = scope
		}
	}
	for annotFile, ownerPage := range annotOwners {
		if ownerPage != "" && ownerPage != "*" {
			catalog.fileScopes[annotFile] = catalog.scopeForFile(ownerPage)
		}
	}
	for extFile, ownerRes := range extResOwners {
		if ownerRes != "" && ownerRes != "*" {
			catalog.fileScopes[extFile] = catalog.scopeForFile(ownerRes)
		}
	}
	catalog.itemIndex = make(map[string]int, len(catalog.items))
	for i, item := range catalog.items {
		if item.Kind == "Attachment" {
			catalog.itemIndex["Attachment\x00"+item.ID] = i
		} else {
			catalog.itemIndex[catalog.itemFiles[i]+"\x00"+item.Kind+"\x00"+item.ID] = i
		}
	}
	itemRefs := make([][]ResourceReference, len(catalog.items))
	for _, raw := range rawRefs {
		if idx, ok := catalog.resolveRefIndex(raw.ref.File, raw.elem, raw.ref.Role, raw.value); ok {
			itemRefs[idx] = append(itemRefs[idx], raw.ref)
		}
	}
	files := r.currentFiles()
	for i := range catalog.items {
		item := &catalog.items[i]
		item.Complete = !scan.unsafe
		item.References = itemRefs[i]
		slices.SortStableFunc(item.References, func(a, b ResourceReference) int {
			return cmp.Compare(a.File, b.File)
		})
		if item.File != "" {
			actual := r.resolvePackagePath(item.File)
			if data, ok := files[actual]; ok {
				item.Size = uint64(len(data))
			} else if file, ok := r.packageFile(actual); ok {
				item.Size = file.UncompressedSize64
			} else if size, ok := r.encryptedSource().size(actual); ok {
				item.Size = size
			} else {
				item.Missing = true
			}
		} else {
			item.Missing = item.Kind != "Font" && item.Kind != "ColorSpace" && item.Kind != "DrawParam"
		}
	}
	return catalog, ctx.Err()
}

// locateResourceFileContext 仅扫描资源索引文件定位单个资源路径，优先返回含有效内嵌文件的定义
// 入参: ctx 取消上下文, kind 资源类型, id 资源标识
// 返回: string 资源文件路径, bool 是否找到声明, error 读取或取消错误
func (r *Reader) locateResourceFileContext(ctx context.Context, kind, id string) (string, bool, error) {
	doc, err := r.docStructureContext(ctx)
	if err != nil {
		return "", false, err
	}
	matchIn := func(parsed *parsedRes) (string, bool) {
		if parsed == nil {
			return "", false
		}
		switch kind {
		case "Font":
			if f, ok := parsed.fonts.get(id); ok && f != nil {
				return f.FontFile, true
			}
		case "Image", "Audio", "Video":
			if m, ok := parsed.medias.get(id); ok && m.Type == kind {
				return m.MediaFile, true
			}
		case "ColorSpace":
			if cs, ok := parsed.colorSpaces.get(id); ok && cs != nil {
				return cs.Profile, true
			}
		case "DrawParam":
			if dp, ok := parsed.drawParams.get(id); ok && dp != nil {
				return "", true
			}
		}
		return "", false
	}
	foundAny := false
	fallbackLoc := ""
	consider := func(loc string) bool {
		foundAny = true
		if loc == "" {
			return false
		}
		if r.hasPackageFile(r.ResPath(loc)) {
			fallbackLoc = loc
			return true
		}
		if fallbackLoc == "" {
			fallbackLoc = loc
		}
		return false
	}
	seenRes := make(map[string]bool)
	for _, list := range [][]string{doc.CommonData.DocumentRes, doc.CommonData.PublicRes} {
		for _, res := range slices.Backward(list) {
			resFull := cleanPackagePath(r.ResPath(res))
			if resFull == "" || resFull == "." || seenRes[resFull] {
				continue
			}
			seenRes[resFull] = true
			parsed, err := r.parseResFileContext(ctx, resFull)
			if err != nil {
				return "", false, err
			}
			if loc, ok := matchIn(parsed); ok && consider(loc) {
				return fallbackLoc, true, nil
			}
		}
	}
	checkPageHeader := func(p Page) (bool, error) {
		hdr, hdrErr := r.readPageHeaderContext(ctx, p)
		if hdrErr != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, nil
		}
		pageFullPath := r.ResPath(p.BaseLoc)
		for _, res := range slices.Backward(hdr.PageRes) {
			resFull := cleanPackagePath(resolveResourcePath(pageFullPath, "", res))
			if resFull == "" || resFull == "." || seenRes[resFull] {
				continue
			}
			seenRes[resFull] = true
			parsed, parseErr := r.parseResFileContext(ctx, resFull)
			if parseErr != nil {
				return false, parseErr
			}
			if loc, ok := matchIn(parsed); ok && consider(loc) {
				return true, nil
			}
		}
		return false, nil
	}
	for _, p := range doc.Pages.Page {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		if done, err := checkPageHeader(p); err != nil || done {
			return fallbackLoc, done, err
		}
	}
	for _, tpl := range doc.CommonData.TemplatePage {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		if done, err := checkPageHeader(Page{BaseLoc: tpl.BaseLoc}); err != nil || done {
			return fallbackLoc, done, err
		}
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	return fallbackLoc, foundAny, nil
}
