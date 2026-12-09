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
	"encoding/xml"
	"fmt"
)

// PageContent 页面内容
type PageContent struct {
	XMLName       xml.Name     `xml:"Page"`
	ID            string       `xml:"-"`
	Area          PageArea     `xml:"Area"`
	Template      []Template   `xml:"Template"`
	PageRes       []string     `xml:"PageRes"`
	Content       Content      `xml:"Content"`
	Actions       []Action     `xml:"Actions>Action"`
	pageResources []*parsedRes `xml:"-"`
}

// Template 页面模板引用
type Template struct {
	TemplateID string `xml:"TemplateID,attr"`
	ZOrder     string `xml:"ZOrder,attr"`
}

// Content 页面内容节点
type Content struct {
	Layer []Layer `xml:"Layer"`
}

// Layer 图层
// Objects非空时按其顺序渲染，图元修改应作用于Objects中的对象
type Layer struct {
	ID              string            `xml:"ID,attr"`
	Type            string            `xml:"Type,attr"`
	DrawParam       string            `xml:"DrawParam,attr"`
	Objects         []GraphicObject   `xml:"-"`
	TextObject      []TextObject      `xml:"TextObject"`
	PathObject      []PathObject      `xml:"PathObject"`
	ImageObject     []ImageObject     `xml:"ImageObject"`
	CompositeObject []CompositeObject `xml:"CompositeObject"`
	PageBlock       []PageBlock       `xml:"PageBlock"`
}

// PageBlock 页块对象
type PageBlock struct {
	ID              string            `xml:"ID,attr"`
	Objects         []GraphicObject   `xml:"-"`
	TextObject      []TextObject      `xml:"TextObject"`
	PathObject      []PathObject      `xml:"PathObject"`
	ImageObject     []ImageObject     `xml:"ImageObject"`
	CompositeObject []CompositeObject `xml:"CompositeObject"`
	PageBlock       []PageBlock       `xml:"PageBlock"`
}

// GraphicObject 图形对象
type GraphicObject struct {
	Type            string
	TextObject      *TextObject
	PathObject      *PathObject
	ImageObject     *ImageObject
	CompositeObject *CompositeObject
	origin          *editorObjectOrigin
	state           *editorCompositeState
	richText        *richTextSnapshot
	pageBlocks      []string
}

// graphicObjectArena 按递增固定块批量分配图元与常见标量指针，消除逐对象小堆分配与扩容重定位
type graphicObjectArena struct {
	texts        []TextObject
	paths        []PathObject
	images       []ImageObject
	composites   []CompositeObject
	textCodes    []TextCode
	cgTransforms []CGTransform
	fillColors   []FillColor
	bools        []bool
	ints         []int
	floats       []float64
}

// CompositeObject 复合图元引用对象
// MiterLimitSet为true时，零截断值覆盖继承值，否则零值表示未指定
type CompositeObject struct {
	ID             string   `xml:"ID,attr"`
	Name           string   `xml:"Name,attr"`
	Boundary       string   `xml:"Boundary,attr"`
	CTM            string   `xml:"CTM,attr"`
	ResourceID     string   `xml:"ResourceID,attr"`
	DrawParam      string   `xml:"DrawParam,attr"`
	LineWidth      float64  `xml:"LineWidth,attr"`
	Cap            string   `xml:"Cap,attr"`
	Join           string   `xml:"Join,attr"`
	MiterLimit     float64  `xml:"MiterLimit,attr"`
	DashOffset     *float64 `xml:"DashOffset,attr"`
	DashPattern    string   `xml:"DashPattern,attr"`
	Alpha          *int     `xml:"Alpha,attr"`
	Visible        *bool    `xml:"Visible,attr"`
	Clips          *Clips   `xml:"Clips"`
	Actions        []Action `xml:"Actions>Action"`
	LineWidthSet   bool     `xml:"-"`
	MiterLimitSet  bool     `xml:"-"`
	DashPatternSet bool     `xml:"-"`
	states         map[string]editorCompositeState
}

// Clips 相对于对象外接矩形的裁剪集合
// TransFlag仅兼容旧式扩展，写入时折算为Area的CTM
type Clips struct {
	TransFlag *bool  `xml:"TransFlag,attr"`
	Clip      []Clip `xml:"Clip"`
}

// Clip 裁剪
type Clip struct {
	Area []ClipArea `xml:"Area"`
}

// ClipArea 裁剪区域
type ClipArea struct {
	DrawParam string       `xml:"DrawParam,attr"`
	CTM       string       `xml:"CTM,attr"`
	Path      []PathObject `xml:"Path"`
	Text      []TextObject `xml:"Text"`
}

// TextObject 文本对象
// MiterLimitSet为true时，零截断值覆盖继承值，否则零值表示未指定
type TextObject struct {
	ID             string        `xml:"ID,attr"`
	Name           string        `xml:"Name,attr"`
	Boundary       string        `xml:"Boundary,attr"`
	DrawParam      string        `xml:"DrawParam,attr"`
	LineWidth      float64       `xml:"LineWidth,attr"`
	Cap            string        `xml:"Cap,attr"`
	DashPattern    string        `xml:"DashPattern,attr"`
	DashOffset     *float64      `xml:"DashOffset,attr"`
	Join           string        `xml:"Join,attr"`
	MiterLimit     float64       `xml:"MiterLimit,attr"`
	Font           string        `xml:"Font,attr"`
	Size           float64       `xml:"Size,attr"`
	Weight         int           `xml:"Weight,attr"`
	Italic         bool          `xml:"Italic,attr"`
	HScale         float64       `xml:"HScale,attr"`
	ReadDirection  int           `xml:"ReadDirection,attr"`
	CharDirection  int           `xml:"CharDirection,attr"`
	CTM            string        `xml:"CTM,attr"`
	Alpha          *int          `xml:"Alpha,attr"`
	Visible        *bool         `xml:"Visible,attr"`
	Fill           *bool         `xml:"Fill,attr"`
	Stroke         *bool         `xml:"Stroke,attr"`
	StrokeColor    *StrokeColor  `xml:"StrokeColor"`
	FillColor      *FillColor    `xml:"FillColor"`
	CGTransform    []CGTransform `xml:"CGTransform"`
	TextCode       []TextCode    `xml:"TextCode"`
	Clips          *Clips        `xml:"Clips"`
	Actions        []Action      `xml:"Actions>Action"`
	LineWidthSet   bool          `xml:"-"`
	MiterLimitSet  bool          `xml:"-"`
	WeightSet      bool          `xml:"-"`
	ItalicSet      bool          `xml:"-"`
	DashPatternSet bool          `xml:"-"`
	layout         *textLayout
}

// FillColor 填充颜色
type FillColor struct {
	Value        string        `xml:"Value,attr"`
	Index        *int          `xml:"Index,attr"`
	ColorSpace   string        `xml:"ColorSpace,attr"`
	Alpha        *int          `xml:"Alpha,attr"`
	Pattern      *Pattern      `xml:"Pattern"`
	AxialShd     *AxialShd     `xml:"AxialShd"`
	RadialShd    *RadialShd    `xml:"RadialShd"`
	GouraudShd   *GouraudShd   `xml:"GouraudShd"`
	LaGouraudShd *LaGouraudShd `xml:"LaGouraudShd"`
	unsupported  bool
}

// Pattern 图案填充
type Pattern struct {
	Width         float64        `xml:"Width,attr"`
	Height        float64        `xml:"Height,attr"`
	XStep         float64        `xml:"XStep,attr"`
	YStep         float64        `xml:"YStep,attr"`
	ReflectMethod string         `xml:"ReflectMethod,attr"`
	RelativeTo    string         `xml:"RelativeTo,attr"`
	CTM           string         `xml:"CTM,attr"`
	CellContent   PatternContent `xml:"CellContent"`
}

// PatternContent 图案单元内容
// Objects非空时保留绘制顺序，否则依次使用文字、路径、图片、复合图元和页块数组
type PatternContent struct {
	Thumbnail       string            `xml:"Thumbnail,attr"`
	Objects         []GraphicObject   `xml:"-"`
	TextObject      []TextObject      `xml:"TextObject"`
	PathObject      []PathObject      `xml:"PathObject"`
	ImageObject     []ImageObject     `xml:"ImageObject"`
	CompositeObject []CompositeObject `xml:"CompositeObject"`
	PageBlock       []PageBlock       `xml:"PageBlock"`
}

// TextCode 文本内容节点
type TextCode struct {
	X      string `xml:"X,attr"`
	Y      string `xml:"Y,attr"`
	DeltaX string `xml:"DeltaX,attr"`
	DeltaY string `xml:"DeltaY,attr"`
	Index  string `xml:"Index,attr"`
	Value  string `xml:",chardata"`
}

// CGTransform 字符到字形的映射
// CodePosition在内存中为整个TextObject的字符索引，保存时转换为所在TextCode的局部索引
type CGTransform struct {
	CodePosition int    `xml:"CodePosition,attr"`
	CodeCount    int    `xml:"CodeCount,attr"`
	GlyphCount   int    `xml:"GlyphCount,attr"`
	Glyphs       string `xml:"Glyphs"`
}

// PathObject 路径对象
// MiterLimitSet为true时，零截断值覆盖继承值，否则零值表示未指定
type PathObject struct {
	ID              string       `xml:"ID,attr"`
	Name            string       `xml:"Name,attr"`
	Boundary        string       `xml:"Boundary,attr"`
	DrawParam       string       `xml:"DrawParam,attr"`
	LineWidth       float64      `xml:"LineWidth,attr"`
	Join            string       `xml:"Join,attr"`
	Cap             string       `xml:"Cap,attr"`
	DashOffset      *float64     `xml:"DashOffset,attr"`
	DashPattern     string       `xml:"DashPattern,attr"`
	MiterLimit      float64      `xml:"MiterLimit,attr"`
	CTM             string       `xml:"CTM,attr"`
	Alpha           *int         `xml:"Alpha,attr"`
	Visible         *bool        `xml:"Visible,attr"`
	Stroke          *bool        `xml:"Stroke,attr"`
	Fill            *bool        `xml:"Fill,attr"`
	Rule            string       `xml:"Rule,attr"`
	StrokeColor     *StrokeColor `xml:"StrokeColor"`
	FillColor       *FillColor   `xml:"FillColor"`
	AbbreviatedData string       `xml:"AbbreviatedData"`
	Clips           *Clips       `xml:"Clips"`
	Actions         []Action     `xml:"Actions>Action"`
	LineWidthSet    bool         `xml:"-"`
	MiterLimitSet   bool         `xml:"-"`
	DashPatternSet  bool         `xml:"-"`
}

// StrokeColor 勾边颜色
type StrokeColor FillColor

// AxialShd 轴向渐变
type AxialShd struct {
	MapType    string       `xml:"MapType,attr"`
	MapUnit    float64      `xml:"MapUnit,attr"`
	Extend     string       `xml:"Extend,attr"`
	StartPoint string       `xml:"StartPoint,attr"`
	EndPoint   string       `xml:"EndPoint,attr"`
	Segment    []ShdSegment `xml:"Segment"`
}

// RadialShd 径向渐变
type RadialShd struct {
	MapType      string       `xml:"MapType,attr"`
	MapUnit      float64      `xml:"MapUnit,attr"`
	Eccentricity float64      `xml:"Eccentricity,attr"`
	Angle        float64      `xml:"Angle,attr"`
	Extend       string       `xml:"Extend,attr"`
	StartPoint   string       `xml:"StartPoint,attr"`
	StartRadius  float64      `xml:"StartRadius,attr"`
	EndPoint     string       `xml:"EndPoint,attr"`
	EndRadius    float64      `xml:"EndRadius,attr"`
	Segment      []ShdSegment `xml:"Segment"`
}

// ShdSegment 渐变分段
type ShdSegment struct {
	Position        float64  `xml:"Position,attr"`
	Color           ShdColor `xml:"Color"`
	positionMissing bool
}

// ShdColor 渐变颜色
type ShdColor struct {
	Value      string `xml:"Value,attr"`
	Index      *int   `xml:"Index,attr"`
	ColorSpace string `xml:"ColorSpace,attr"`
	Alpha      *int   `xml:"Alpha,attr"`
}

// ImageObject 图片对象
type ImageObject struct {
	ID             string       `xml:"ID,attr"`
	Name           string       `xml:"Name,attr"`
	Boundary       string       `xml:"Boundary,attr"`
	DrawParam      string       `xml:"DrawParam,attr"`
	LineWidth      float64      `xml:"LineWidth,attr"`
	Cap            string       `xml:"Cap,attr"`
	Join           string       `xml:"Join,attr"`
	MiterLimit     float64      `xml:"MiterLimit,attr"`
	DashOffset     *float64     `xml:"DashOffset,attr"`
	DashPattern    string       `xml:"DashPattern,attr"`
	ResourceID     string       `xml:"ResourceID,attr"`
	Substitution   string       `xml:"Substitution,attr"`
	ImageMask      string       `xml:"ImageMask,attr"`
	CTM            string       `xml:"CTM,attr"`
	Alpha          *int         `xml:"Alpha,attr"`
	Visible        *bool        `xml:"Visible,attr"`
	Border         *ImageBorder `xml:"Border"`
	Clips          *Clips       `xml:"Clips"`
	Actions        []Action     `xml:"Actions>Action"`
	LineWidthSet   bool         `xml:"-"`
	MiterLimitSet  bool         `xml:"-"`
	DashPatternSet bool         `xml:"-"`
	interpolate    *bool
}

// ImageBorder 图像边框
type ImageBorder struct {
	LineWidth             *float64     `xml:"LineWidth,attr"`
	HorizonalCornerRadius float64      `xml:"HorizonalCornerRadius,attr"`
	VerticalCornerRadius  float64      `xml:"VerticalCornerRadius,attr"`
	DashOffset            float64      `xml:"DashOffset,attr"`
	DashPattern           string       `xml:"DashPattern,attr"`
	BorderColor           *StrokeColor `xml:"BorderColor"`
}

// UnmarshalXML 读取页面直接子节点，扩展内容不作为页面区域、资源或图层使用
// 入参: d XML解码器, start 起始节点
// 返回: error 解析错误
func (page *PageContent) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	if start.Name.Local != "Page" {
		return fmt.Errorf("expected Page root, got %s", start.Name.Local)
	}
	*page = PageContent{XMLName: start.Name}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		switch node.Name.Local {
		case "Area":
			return d.DecodeElement(&page.Area, &node)
		case "Template":
			var template Template
			if err := d.DecodeElement(&template, &node); err != nil {
				return err
			}
			page.Template = append(page.Template, template)
		case "PageRes":
			var location string
			if err := d.DecodeElement(&location, &node); err != nil {
				return err
			}
			page.PageRes = append(page.PageRes, location)
		case "Content":
			return d.DecodeElement(&page.Content, &node)
		case "Actions":
			return decodeOFDActions(d, node, &page.Actions)
		default:
			return d.Skip()
		}
		return nil
	})
}

// UnmarshalXML 读取页面图层，不将外部命名空间中的Layer作为图层
// 入参: d XML解码器, start 起始节点
// 返回: error 解析错误
func (content *Content) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*content = Content{}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		if node.Name.Local != "Layer" {
			return d.Skip()
		}
		var layer Layer
		if err := d.DecodeElement(&layer, &node); err != nil {
			return err
		}
		content.Layer = append(content.Layer, layer)
		return nil
	})
}

// compositeState 读取图形对象关联的会话排版与裁剪状态副本
// 返回: editorCompositeState 会话状态
func (o GraphicObject) compositeState() editorCompositeState {
	if o.state == nil {
		return editorCompositeState{}
	}
	return *o.state
}

// setCompositeState 更新图形对象关联的会话排版与裁剪状态，零值时释放指针
// 入参: state 会话状态
func (o *GraphicObject) setCompositeState(state editorCompositeState) {
	if state == (editorCompositeState{}) {
		o.state = nil
		return
	}
	copied := state
	o.state = &copied
}

// allocText 从块分配器获取一个零值TextObject指针
// 返回: *TextObject 文本对象指针
func (a *graphicObjectArena) allocText() *TextObject {
	if len(a.texts) == cap(a.texts) {
		size := 16
		if cap(a.texts) > 0 {
			size = min(cap(a.texts)*2, 256)
		}
		a.texts = make([]TextObject, 0, size)
	}
	idx := len(a.texts)
	a.texts = a.texts[:idx+1]
	return &a.texts[idx]
}

// allocPath 从块分配器获取一个零值PathObject指针
// 返回: *PathObject 路径对象指针
func (a *graphicObjectArena) allocPath() *PathObject {
	if len(a.paths) == cap(a.paths) {
		size := 16
		if cap(a.paths) > 0 {
			size = min(cap(a.paths)*2, 256)
		}
		a.paths = make([]PathObject, 0, size)
	}
	idx := len(a.paths)
	a.paths = a.paths[:idx+1]
	return &a.paths[idx]
}

// allocImage 从块分配器获取一个零值ImageObject指针
// 返回: *ImageObject 图像对象指针
func (a *graphicObjectArena) allocImage() *ImageObject {
	if len(a.images) == cap(a.images) {
		size := 4
		if cap(a.images) > 0 {
			size = min(cap(a.images)*2, 64)
		}
		a.images = make([]ImageObject, 0, size)
	}
	idx := len(a.images)
	a.images = a.images[:idx+1]
	return &a.images[idx]
}

// allocComposite 从块分配器获取一个零值CompositeObject指针
// 返回: *CompositeObject 复合对象指针
func (a *graphicObjectArena) allocComposite() *CompositeObject {
	if len(a.composites) == cap(a.composites) {
		size := 4
		if cap(a.composites) > 0 {
			size = min(cap(a.composites)*2, 64)
		}
		a.composites = make([]CompositeObject, 0, size)
	}
	idx := len(a.composites)
	a.composites = a.composites[:idx+1]
	return &a.composites[idx]
}

// allocTextCode 从块分配器获取容量锁死为1的单元素TextCode切片
// 入参: code 文本编码内容
// 返回: []TextCode 单元素切片
func (a *graphicObjectArena) allocTextCode(code TextCode) []TextCode {
	if len(a.textCodes) == cap(a.textCodes) {
		size := 16
		if cap(a.textCodes) > 0 {
			size = min(cap(a.textCodes)*2, 256)
		}
		a.textCodes = make([]TextCode, 0, size)
	}
	idx := len(a.textCodes)
	a.textCodes = a.textCodes[:idx+1]
	a.textCodes[idx] = code
	return a.textCodes[idx : idx+1 : idx+1]
}

// allocTextCodes 从块分配器批量复制TextCode切片，消除逐元素append倍增拷贝
// 入参: src 临时收集的文本编码切片
// 返回: []TextCode 容量锁死的文本编码切片
func (a *graphicObjectArena) allocTextCodes(src []TextCode) []TextCode {
	n := len(src)
	if n == 0 {
		return nil
	}
	if cap(a.textCodes)-len(a.textCodes) < n {
		size := 32
		if cap(a.textCodes) > 0 {
			size = min(cap(a.textCodes)*2, 512)
		}
		if size < n {
			size = n
		}
		a.textCodes = make([]TextCode, 0, size)
	}
	start := len(a.textCodes)
	a.textCodes = a.textCodes[:start+n]
	copy(a.textCodes[start:], src)
	return a.textCodes[start : start+n : start+n]
}

// allocCGTransforms 从块分配器批量复制CGTransform切片，消除逐对象小切片堆分配
// 入参: src 临时收集的字符字形映射切片
// 返回: []CGTransform 容量锁死的字符字形映射切片
func (a *graphicObjectArena) allocCGTransforms(src []CGTransform) []CGTransform {
	n := len(src)
	if n == 0 {
		return nil
	}
	if cap(a.cgTransforms)-len(a.cgTransforms) < n {
		size := 32
		if cap(a.cgTransforms) > 0 {
			size = min(cap(a.cgTransforms)*2, 512)
		}
		if size < n {
			size = n
		}
		a.cgTransforms = make([]CGTransform, 0, size)
	}
	start := len(a.cgTransforms)
	a.cgTransforms = a.cgTransforms[:start+n]
	copy(a.cgTransforms[start:], src)
	return a.cgTransforms[start : start+n : start+n]
}

// allocFillColor 从块分配器获取一个零值FillColor指针
// 返回: *FillColor 颜色指针
func (a *graphicObjectArena) allocFillColor() *FillColor {
	if len(a.fillColors) == cap(a.fillColors) {
		size := 16
		if cap(a.fillColors) > 0 {
			size = min(cap(a.fillColors)*2, 256)
		}
		a.fillColors = make([]FillColor, 0, size)
	}
	idx := len(a.fillColors)
	a.fillColors = a.fillColors[:idx+1]
	return &a.fillColors[idx]
}

// allocBool 从块分配器分配布尔指针，避免单字节逃逸分配
// 入参: v 布尔值
// 返回: *bool 布尔指针
func (a *graphicObjectArena) allocBool(v bool) *bool {
	if len(a.bools) == cap(a.bools) {
		size := 32
		if cap(a.bools) > 0 {
			size = min(cap(a.bools)*2, 256)
		}
		a.bools = make([]bool, 0, size)
	}
	idx := len(a.bools)
	a.bools = a.bools[:idx+1]
	a.bools[idx] = v
	return &a.bools[idx]
}

// allocInt 从块分配器分配整数指针，避免单字逃逸分配
// 入参: v 整数值
// 返回: *int 整数指针
func (a *graphicObjectArena) allocInt(v int) *int {
	if len(a.ints) == cap(a.ints) {
		size := 16
		if cap(a.ints) > 0 {
			size = min(cap(a.ints)*2, 128)
		}
		a.ints = make([]int, 0, size)
	}
	idx := len(a.ints)
	a.ints = a.ints[:idx+1]
	a.ints[idx] = v
	return &a.ints[idx]
}

// allocFloat64 从块分配器分配浮点指针，避免单字逃逸分配
// 入参: v 浮点值
// 返回: *float64 浮点指针
func (a *graphicObjectArena) allocFloat64(v float64) *float64 {
	if len(a.floats) == cap(a.floats) {
		size := 16
		if cap(a.floats) > 0 {
			size = min(cap(a.floats)*2, 128)
		}
		a.floats = make([]float64, 0, size)
	}
	idx := len(a.floats)
	a.floats = a.floats[:idx+1]
	a.floats[idx] = v
	return &a.floats[idx]
}
