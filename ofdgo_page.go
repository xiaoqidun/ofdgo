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
	"iter"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
	"unsafe"
)

// 页面页块、对象裁剪与底纹最大递归嵌套深度限制
const (
	maxPageBlockDepth = 64
	maxClipDepth      = 32
	maxPatternDepth   = 16
)

// XMLNamespace 表示XML预定义命名空间
const XMLNamespace = "http://www.w3.org/XML/1998/namespace"

// XMLSchemaInstanceNamespace 表示XMLSchema实例命名空间
const XMLSchemaInstanceNamespace = "http://www.w3.org/2001/XMLSchema-instance"

// XLinkNamespace 表示XML链接命名空间
const XLinkNamespace = "http://www.w3.org/1999/xlink"

// xmlDeclarationNamespace 表示XML命名空间声明标识
const xmlDeclarationNamespace = "http://www.w3.org/2000/xmlns/"

// 旧版与2016版OFD命名空间
const (
	ofdNamespaceLegacy = "http://www.ofdspec.org"
	ofdNamespace2016   = "http://www.ofdspec.org/2016"
)

// 未声明、未知、旧版及2016版OFD命名空间，不限制已知内容的读取
const (
	ofdXMLUnqualified ofdXMLNamespace = iota
	ofdXMLUnknown
	ofdXMLLegacy
	ofdXML2016
)

// pageContentArenaPool 池化只读批量渲染与导出链路使用的页面对象分配器
var pageContentArenaPool = sync.Pool{
	New: func() any {
		texts := make([]TextObject, 0, 128)
		paths := make([]PathObject, 0, 128)
		images := make([]ImageObject, 0, 16)
		composites := make([]CompositeObject, 0, 16)
		textCodes := make([]TextCode, 0, 256)
		cgTransforms := make([]CGTransform, 0, 64)
		fillColors := make([]FillColor, 0, 128)
		bools := make([]bool, 0, 128)
		ints := make([]int, 0, 64)
		floats := make([]float64, 0, 64)
		return &pageContentArena{
			arena: graphicObjectArena{
				texts:            texts,
				paths:            paths,
				images:           images,
				composites:       composites,
				textCodes:        textCodes,
				cgTransforms:     cgTransforms,
				fillColors:       fillColors,
				bools:            bools,
				ints:             ints,
				floats:           floats,
				textSlabs:        [][]TextObject{texts},
				pathSlabs:        [][]PathObject{paths},
				imageSlabs:       [][]ImageObject{images},
				compositeSlabs:   [][]CompositeObject{composites},
				textCodeSlabs:    [][]TextCode{textCodes},
				cgTransformSlabs: [][]CGTransform{cgTransforms},
				fillColorSlabs:   [][]FillColor{fillColors},
				boolSlabs:        [][]bool{bools},
				intSlabs:         [][]int{ints},
				floatSlabs:       [][]float64{floats},
				objects:          make([]GraphicObject, 0, 256),
				layers:           make([]Layer, 0, 4),
				pooled:           true,
			},
		}
	},
}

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

// graphicObjectArena 按递增固定块批量分配图元、常见标量指针与只读属性字符串，消除逐对象小堆分配与扩容重定位
type graphicObjectArena struct {
	texts            []TextObject
	paths            []PathObject
	images           []ImageObject
	composites       []CompositeObject
	textCodes        []TextCode
	cgTransforms     []CGTransform
	fillColors       []FillColor
	bools            []bool
	ints             []int
	floats           []float64
	textSlabs        [][]TextObject
	pathSlabs        [][]PathObject
	imageSlabs       [][]ImageObject
	compositeSlabs   [][]CompositeObject
	textCodeSlabs    [][]TextCode
	cgTransformSlabs [][]CGTransform
	fillColorSlabs   [][]FillColor
	boolSlabs        [][]bool
	intSlabs         [][]int
	floatSlabs       [][]float64
	textSlabIdx      int
	pathSlabIdx      int
	imageSlabIdx     int
	compositeSlabIdx int
	textCodeSlabIdx  int
	cgSlabIdx        int
	fillColorSlabIdx int
	boolSlabIdx      int
	intSlabIdx       int
	floatSlabIdx     int
	objects          []GraphicObject
	layers           []Layer
	strSlab          []byte
	pooled           bool
}

// pageContentArena 封装可池化复用的只读页面对象分配器，消费结束后通过Release归还对象池
type pageContentArena struct {
	arena   graphicObjectArena
	inUse   atomic.Bool
	release func()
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

// graphicObjectTarget 图形对象集合
type graphicObjectTarget struct {
	objects   *[]GraphicObject
	text      *[]TextObject
	path      *[]PathObject
	image     *[]ImageObject
	composite *[]CompositeObject
	blocks    *[]PageBlock
	stack     []string
}

// ofdXMLNamespace 标识XML命名空间，不代表文档版本或功能支持范围
type ofdXMLNamespace uint8

// acquirePageContentArena 从全局对象池借用只读页面对象分配器
// 返回: *pageContentArena 池化分配器
func acquirePageContentArena() *pageContentArena {
	a := pageContentArenaPool.Get().(*pageContentArena)
	a.inUse.Store(true)
	a.arena.pooled = true
	if a.release == nil {
		a.release = a.Release
	}
	return a
}

// Release 清理所有指针与字符串引用并将多块slab截断至常规上限后归还对象池，压降跨页堆分配
func (p *pageContentArena) Release() {
	if p == nil || !p.inUse.CompareAndSwap(true, false) {
		return
	}
	a := &p.arena
	a.strSlab = nil
	if a.textSlabIdx < len(a.textSlabs) {
		a.textSlabs[a.textSlabIdx] = a.texts
	}
	for i := 0; i < len(a.textSlabs); i++ {
		if i <= a.textSlabIdx {
			clear(a.textSlabs[i])
		}
		if cap(a.textSlabs[i]) > 4096 {
			a.textSlabs[i] = nil
		} else {
			a.textSlabs[i] = a.textSlabs[i][:0]
		}
	}
	if len(a.textSlabs) > 16 {
		clear(a.textSlabs[16:])
		a.textSlabs = a.textSlabs[:16]
	}
	a.textSlabIdx = 0
	if len(a.textSlabs) > 0 {
		a.texts = a.textSlabs[0][:0]
	} else {
		a.texts = nil
	}
	if a.pathSlabIdx < len(a.pathSlabs) {
		a.pathSlabs[a.pathSlabIdx] = a.paths
	}
	for i := 0; i < len(a.pathSlabs); i++ {
		if i <= a.pathSlabIdx {
			clear(a.pathSlabs[i])
		}
		if cap(a.pathSlabs[i]) > 4096 {
			a.pathSlabs[i] = nil
		} else {
			a.pathSlabs[i] = a.pathSlabs[i][:0]
		}
	}
	if len(a.pathSlabs) > 16 {
		clear(a.pathSlabs[16:])
		a.pathSlabs = a.pathSlabs[:16]
	}
	a.pathSlabIdx = 0
	if len(a.pathSlabs) > 0 {
		a.paths = a.pathSlabs[0][:0]
	} else {
		a.paths = nil
	}
	if a.imageSlabIdx < len(a.imageSlabs) {
		a.imageSlabs[a.imageSlabIdx] = a.images
	}
	for i := 0; i < len(a.imageSlabs); i++ {
		if i <= a.imageSlabIdx {
			clear(a.imageSlabs[i])
		}
		if cap(a.imageSlabs[i]) > 4096 {
			a.imageSlabs[i] = nil
		} else {
			a.imageSlabs[i] = a.imageSlabs[i][:0]
		}
	}
	if len(a.imageSlabs) > 8 {
		clear(a.imageSlabs[8:])
		a.imageSlabs = a.imageSlabs[:8]
	}
	a.imageSlabIdx = 0
	if len(a.imageSlabs) > 0 {
		a.images = a.imageSlabs[0][:0]
	} else {
		a.images = nil
	}
	if a.compositeSlabIdx < len(a.compositeSlabs) {
		a.compositeSlabs[a.compositeSlabIdx] = a.composites
	}
	for i := 0; i < len(a.compositeSlabs); i++ {
		if i <= a.compositeSlabIdx {
			clear(a.compositeSlabs[i])
		}
		if cap(a.compositeSlabs[i]) > 4096 {
			a.compositeSlabs[i] = nil
		} else {
			a.compositeSlabs[i] = a.compositeSlabs[i][:0]
		}
	}
	if len(a.compositeSlabs) > 8 {
		clear(a.compositeSlabs[8:])
		a.compositeSlabs = a.compositeSlabs[:8]
	}
	a.compositeSlabIdx = 0
	if len(a.compositeSlabs) > 0 {
		a.composites = a.compositeSlabs[0][:0]
	} else {
		a.composites = nil
	}
	if a.textCodeSlabIdx < len(a.textCodeSlabs) {
		a.textCodeSlabs[a.textCodeSlabIdx] = a.textCodes
	}
	for i := 0; i < len(a.textCodeSlabs); i++ {
		if i <= a.textCodeSlabIdx {
			clear(a.textCodeSlabs[i])
		}
		if cap(a.textCodeSlabs[i]) > 4096 {
			a.textCodeSlabs[i] = nil
		} else {
			a.textCodeSlabs[i] = a.textCodeSlabs[i][:0]
		}
	}
	if len(a.textCodeSlabs) > 16 {
		clear(a.textCodeSlabs[16:])
		a.textCodeSlabs = a.textCodeSlabs[:16]
	}
	a.textCodeSlabIdx = 0
	if len(a.textCodeSlabs) > 0 {
		a.textCodes = a.textCodeSlabs[0][:0]
	} else {
		a.textCodes = nil
	}
	if a.cgSlabIdx < len(a.cgTransformSlabs) {
		a.cgTransformSlabs[a.cgSlabIdx] = a.cgTransforms
	}
	for i := 0; i < len(a.cgTransformSlabs); i++ {
		if i <= a.cgSlabIdx {
			clear(a.cgTransformSlabs[i])
		}
		if cap(a.cgTransformSlabs[i]) > 4096 {
			a.cgTransformSlabs[i] = nil
		} else {
			a.cgTransformSlabs[i] = a.cgTransformSlabs[i][:0]
		}
	}
	if len(a.cgTransformSlabs) > 8 {
		clear(a.cgTransformSlabs[8:])
		a.cgTransformSlabs = a.cgTransformSlabs[:8]
	}
	a.cgSlabIdx = 0
	if len(a.cgTransformSlabs) > 0 {
		a.cgTransforms = a.cgTransformSlabs[0][:0]
	} else {
		a.cgTransforms = nil
	}
	if a.fillColorSlabIdx < len(a.fillColorSlabs) {
		a.fillColorSlabs[a.fillColorSlabIdx] = a.fillColors
	}
	for i := 0; i < len(a.fillColorSlabs); i++ {
		if i <= a.fillColorSlabIdx {
			clear(a.fillColorSlabs[i])
		}
		if cap(a.fillColorSlabs[i]) > 4096 {
			a.fillColorSlabs[i] = nil
		} else {
			a.fillColorSlabs[i] = a.fillColorSlabs[i][:0]
		}
	}
	if len(a.fillColorSlabs) > 16 {
		clear(a.fillColorSlabs[16:])
		a.fillColorSlabs = a.fillColorSlabs[:16]
	}
	a.fillColorSlabIdx = 0
	if len(a.fillColorSlabs) > 0 {
		a.fillColors = a.fillColorSlabs[0][:0]
	} else {
		a.fillColors = nil
	}
	if a.boolSlabIdx < len(a.boolSlabs) {
		a.boolSlabs[a.boolSlabIdx] = a.bools
	}
	for i := 0; i < len(a.boolSlabs); i++ {
		if cap(a.boolSlabs[i]) > 4096 {
			a.boolSlabs[i] = nil
		} else {
			a.boolSlabs[i] = a.boolSlabs[i][:0]
		}
	}
	if len(a.boolSlabs) > 16 {
		clear(a.boolSlabs[16:])
		a.boolSlabs = a.boolSlabs[:16]
	}
	a.boolSlabIdx = 0
	if len(a.boolSlabs) > 0 {
		a.bools = a.boolSlabs[0][:0]
	} else {
		a.bools = nil
	}
	if a.intSlabIdx < len(a.intSlabs) {
		a.intSlabs[a.intSlabIdx] = a.ints
	}
	for i := 0; i < len(a.intSlabs); i++ {
		if cap(a.intSlabs[i]) > 4096 {
			a.intSlabs[i] = nil
		} else {
			a.intSlabs[i] = a.intSlabs[i][:0]
		}
	}
	if len(a.intSlabs) > 16 {
		clear(a.intSlabs[16:])
		a.intSlabs = a.intSlabs[:16]
	}
	a.intSlabIdx = 0
	if len(a.intSlabs) > 0 {
		a.ints = a.intSlabs[0][:0]
	} else {
		a.ints = nil
	}
	if a.floatSlabIdx < len(a.floatSlabs) {
		a.floatSlabs[a.floatSlabIdx] = a.floats
	}
	for i := 0; i < len(a.floatSlabs); i++ {
		if cap(a.floatSlabs[i]) > 4096 {
			a.floatSlabs[i] = nil
		} else {
			a.floatSlabs[i] = a.floatSlabs[i][:0]
		}
	}
	if len(a.floatSlabs) > 16 {
		clear(a.floatSlabs[16:])
		a.floatSlabs = a.floatSlabs[:16]
	}
	a.floatSlabIdx = 0
	if len(a.floatSlabs) > 0 {
		a.floats = a.floatSlabs[0][:0]
	} else {
		a.floats = nil
	}
	if cap(a.objects) > 0 {
		clear(a.objects[:cap(a.objects)])
	}
	if cap(a.layers) > 0 {
		clear(a.layers[:cap(a.layers)])
	}
	if cap(a.objects) > 4096 {
		a.objects = make([]GraphicObject, 0, 256)
	} else {
		a.objects = a.objects[:0]
	}
	if cap(a.layers) > 64 {
		a.layers = make([]Layer, 0, 4)
	} else {
		a.layers = a.layers[:0]
	}
	pageContentArenaPool.Put(p)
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
		if a.pooled {
			if a.textSlabIdx < len(a.textSlabs) {
				a.textSlabs[a.textSlabIdx] = a.texts
			}
			a.textSlabIdx++
			if a.textSlabIdx < len(a.textSlabs) {
				a.texts = a.textSlabs[a.textSlabIdx][:0]
			} else {
				size := 256
				a.texts = make([]TextObject, 0, size)
				if len(a.textSlabs) < 16 {
					a.textSlabs = append(a.textSlabs, a.texts)
				}
			}
		} else {
			size := 16
			if cap(a.texts) > 0 {
				size = min(cap(a.texts)*2, 256)
			}
			a.texts = make([]TextObject, 0, size)
		}
	}
	idx := len(a.texts)
	a.texts = a.texts[:idx+1]
	return &a.texts[idx]
}

// allocPath 从块分配器获取一个零值PathObject指针
// 返回: *PathObject 路径对象指针
func (a *graphicObjectArena) allocPath() *PathObject {
	if len(a.paths) == cap(a.paths) {
		if a.pooled {
			if a.pathSlabIdx < len(a.pathSlabs) {
				a.pathSlabs[a.pathSlabIdx] = a.paths
			}
			a.pathSlabIdx++
			if a.pathSlabIdx < len(a.pathSlabs) {
				a.paths = a.pathSlabs[a.pathSlabIdx][:0]
			} else {
				size := 256
				a.paths = make([]PathObject, 0, size)
				if len(a.pathSlabs) < 16 {
					a.pathSlabs = append(a.pathSlabs, a.paths)
				}
			}
		} else {
			size := 16
			if cap(a.paths) > 0 {
				size = min(cap(a.paths)*2, 256)
			}
			a.paths = make([]PathObject, 0, size)
		}
	}
	idx := len(a.paths)
	a.paths = a.paths[:idx+1]
	return &a.paths[idx]
}

// allocImage 从块分配器获取一个零值ImageObject指针
// 返回: *ImageObject 图像对象指针
func (a *graphicObjectArena) allocImage() *ImageObject {
	if len(a.images) == cap(a.images) {
		if a.pooled {
			if a.imageSlabIdx < len(a.imageSlabs) {
				a.imageSlabs[a.imageSlabIdx] = a.images
			}
			a.imageSlabIdx++
			if a.imageSlabIdx < len(a.imageSlabs) {
				a.images = a.imageSlabs[a.imageSlabIdx][:0]
			} else {
				size := 64
				a.images = make([]ImageObject, 0, size)
				if len(a.imageSlabs) < 8 {
					a.imageSlabs = append(a.imageSlabs, a.images)
				}
			}
		} else {
			size := 4
			if cap(a.images) > 0 {
				size = min(cap(a.images)*2, 64)
			}
			a.images = make([]ImageObject, 0, size)
		}
	}
	idx := len(a.images)
	a.images = a.images[:idx+1]
	return &a.images[idx]
}

// allocComposite 从块分配器获取一个零值CompositeObject指针
// 返回: *CompositeObject 复合对象指针
func (a *graphicObjectArena) allocComposite() *CompositeObject {
	if len(a.composites) == cap(a.composites) {
		if a.pooled {
			if a.compositeSlabIdx < len(a.compositeSlabs) {
				a.compositeSlabs[a.compositeSlabIdx] = a.composites
			}
			a.compositeSlabIdx++
			if a.compositeSlabIdx < len(a.compositeSlabs) {
				a.composites = a.compositeSlabs[a.compositeSlabIdx][:0]
			} else {
				size := 64
				a.composites = make([]CompositeObject, 0, size)
				if len(a.compositeSlabs) < 8 {
					a.compositeSlabs = append(a.compositeSlabs, a.composites)
				}
			}
		} else {
			size := 4
			if cap(a.composites) > 0 {
				size = min(cap(a.composites)*2, 64)
			}
			a.composites = make([]CompositeObject, 0, size)
		}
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
		if a.pooled {
			if a.textCodeSlabIdx < len(a.textCodeSlabs) {
				a.textCodeSlabs[a.textCodeSlabIdx] = a.textCodes
			}
			a.textCodeSlabIdx++
			if a.textCodeSlabIdx < len(a.textCodeSlabs) {
				a.textCodes = a.textCodeSlabs[a.textCodeSlabIdx][:0]
			} else {
				a.textCodes = make([]TextCode, 0, 512)
				if len(a.textCodeSlabs) < 16 {
					a.textCodeSlabs = append(a.textCodeSlabs, a.textCodes)
				}
			}
		} else {
			size := 16
			if cap(a.textCodes) > 0 {
				size = min(cap(a.textCodes)*2, 256)
			}
			a.textCodes = make([]TextCode, 0, size)
		}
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
	if a.pooled && n > 512 {
		out := make([]TextCode, n)
		copy(out, src)
		return out
	}
	if cap(a.textCodes)-len(a.textCodes) < n {
		if a.pooled {
			if a.textCodeSlabIdx < len(a.textCodeSlabs) {
				a.textCodeSlabs[a.textCodeSlabIdx] = a.textCodes
			}
			a.textCodeSlabIdx++
			if a.textCodeSlabIdx < len(a.textCodeSlabs) && cap(a.textCodeSlabs[a.textCodeSlabIdx]) >= n {
				a.textCodes = a.textCodeSlabs[a.textCodeSlabIdx][:0]
			} else {
				a.textCodes = make([]TextCode, 0, 512)
				if a.textCodeSlabIdx < len(a.textCodeSlabs) {
					a.textCodeSlabs[a.textCodeSlabIdx] = a.textCodes
				} else if len(a.textCodeSlabs) < 16 {
					a.textCodeSlabs = append(a.textCodeSlabs, a.textCodes)
				}
			}
		} else {
			size := 32
			if cap(a.textCodes) > 0 {
				size = min(cap(a.textCodes)*2, 512)
			}
			if size < n {
				size = n
			}
			a.textCodes = make([]TextCode, 0, size)
		}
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
	if a.pooled && n > 512 {
		out := make([]CGTransform, n)
		copy(out, src)
		return out
	}
	if cap(a.cgTransforms)-len(a.cgTransforms) < n {
		if a.pooled {
			if a.cgSlabIdx < len(a.cgTransformSlabs) {
				a.cgTransformSlabs[a.cgSlabIdx] = a.cgTransforms
			}
			a.cgSlabIdx++
			if a.cgSlabIdx < len(a.cgTransformSlabs) && cap(a.cgTransformSlabs[a.cgSlabIdx]) >= n {
				a.cgTransforms = a.cgTransformSlabs[a.cgSlabIdx][:0]
			} else {
				a.cgTransforms = make([]CGTransform, 0, 512)
				if a.cgSlabIdx < len(a.cgTransformSlabs) {
					a.cgTransformSlabs[a.cgSlabIdx] = a.cgTransforms
				} else if len(a.cgTransformSlabs) < 8 {
					a.cgTransformSlabs = append(a.cgTransformSlabs, a.cgTransforms)
				}
			}
		} else {
			size := 32
			if cap(a.cgTransforms) > 0 {
				size = min(cap(a.cgTransforms)*2, 512)
			}
			if size < n {
				size = n
			}
			a.cgTransforms = make([]CGTransform, 0, size)
		}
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
		if a.pooled {
			if a.fillColorSlabIdx < len(a.fillColorSlabs) {
				a.fillColorSlabs[a.fillColorSlabIdx] = a.fillColors
			}
			a.fillColorSlabIdx++
			if a.fillColorSlabIdx < len(a.fillColorSlabs) {
				a.fillColors = a.fillColorSlabs[a.fillColorSlabIdx][:0]
			} else {
				a.fillColors = make([]FillColor, 0, 256)
				if len(a.fillColorSlabs) < 16 {
					a.fillColorSlabs = append(a.fillColorSlabs, a.fillColors)
				}
			}
		} else {
			size := 16
			if cap(a.fillColors) > 0 {
				size = min(cap(a.fillColors)*2, 256)
			}
			a.fillColors = make([]FillColor, 0, size)
		}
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
		if a.pooled {
			if a.boolSlabIdx < len(a.boolSlabs) {
				a.boolSlabs[a.boolSlabIdx] = a.bools
			}
			a.boolSlabIdx++
			if a.boolSlabIdx < len(a.boolSlabs) {
				a.bools = a.boolSlabs[a.boolSlabIdx][:0]
			} else {
				a.bools = make([]bool, 0, 256)
				if len(a.boolSlabs) < 16 {
					a.boolSlabs = append(a.boolSlabs, a.bools)
				}
			}
		} else {
			size := 32
			if cap(a.bools) > 0 {
				size = min(cap(a.bools)*2, 256)
			}
			a.bools = make([]bool, 0, size)
		}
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
		if a.pooled {
			if a.intSlabIdx < len(a.intSlabs) {
				a.intSlabs[a.intSlabIdx] = a.ints
			}
			a.intSlabIdx++
			if a.intSlabIdx < len(a.intSlabs) {
				a.ints = a.intSlabs[a.intSlabIdx][:0]
			} else {
				a.ints = make([]int, 0, 128)
				if len(a.intSlabs) < 16 {
					a.intSlabs = append(a.intSlabs, a.ints)
				}
			}
		} else {
			size := 16
			if cap(a.ints) > 0 {
				size = min(cap(a.ints)*2, 128)
			}
			a.ints = make([]int, 0, size)
		}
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
		if a.pooled {
			if a.floatSlabIdx < len(a.floatSlabs) {
				a.floatSlabs[a.floatSlabIdx] = a.floats
			}
			a.floatSlabIdx++
			if a.floatSlabIdx < len(a.floatSlabs) {
				a.floats = a.floatSlabs[a.floatSlabIdx][:0]
			} else {
				a.floats = make([]float64, 0, 128)
				if len(a.floatSlabs) < 16 {
					a.floatSlabs = append(a.floatSlabs, a.floats)
				}
			}
		} else {
			size := 16
			if cap(a.floats) > 0 {
				size = min(cap(a.floats)*2, 128)
			}
			a.floats = make([]float64, 0, size)
		}
	}
	idx := len(a.floats)
	a.floats = a.floats[:idx+1]
	a.floats[idx] = v
	return &a.floats[idx]
}

// allocString 在不可变分块字节Arena上拷贝切片并零额外分配返回只读字符串，满块切换新块绝不原地覆写
// 入参: raw 原始UTF-8字节切片
// 返回: string 只读字符串
func (a *graphicObjectArena) allocString(raw []byte) string {
	n := len(raw)
	if n == 0 {
		return ""
	}
	if n > 4096 {
		return string(raw)
	}
	if cap(a.strSlab)-len(a.strSlab) < n {
		size := 4 << 10
		if cap(a.strSlab) > 0 {
			size = 16 << 10
		}
		if size < n {
			size = n
		}
		a.strSlab = make([]byte, 0, size)
	}
	start := len(a.strSlab)
	a.strSlab = append(a.strSlab, raw...)
	return unsafe.String(&a.strSlab[start], n)
}

// allocObjects 在池化只读模式下优先借用预分配图元切片，否则按预估容量独立分配
// 入参: est 预估图元数量
// 返回: []GraphicObject 图元缓冲切片
func (a *graphicObjectArena) allocObjects(est int) []GraphicObject {
	if a.pooled && cap(a.objects)-len(a.objects) >= est {
		start := len(a.objects)
		return a.objects[start:start:cap(a.objects)]
	}
	return make([]GraphicObject, 0, est)
}

// commitObjects 在池化只读模式下推进共享objects切片游标并锁死单图层切片容量
// 入参: slice 当前图层已填充图元切片
// 返回: []GraphicObject 容量锁死的图元切片
func (a *graphicObjectArena) commitObjects(slice []GraphicObject) []GraphicObject {
	if !a.pooled || len(slice) == 0 || cap(a.objects) == 0 {
		return slice
	}
	base := a.objects[:cap(a.objects)]
	start := len(a.objects)
	if start < len(base) && &slice[0] == &base[start] {
		end := start + len(slice)
		a.objects = a.objects[:end]
		return base[start:end:end]
	}
	return slice
}

// allocLayers 在池化只读模式下借用预分配图层切片，否则返回nil按需增长
// 返回: []Layer 图层切片
func (a *graphicObjectArena) allocLayers() []Layer {
	if a.pooled && len(a.layers) == 0 && cap(a.layers) > 0 {
		return a.layers[:0]
	}
	return nil
}

// parseXMLFloat 解析XML浮点属性，语义与标准库encoding/xml保持一致
// 入参: raw 属性原文
// 返回: float64 浮点值, error 语法错误
func parseXMLFloat(raw string) (float64, error) {
	trimmed := strings.TrimSpace(raw)
	if v, ok := parseOFDFastFloat(trimmed); ok {
		return v, nil
	}
	return strconv.ParseFloat(trimmed, 64)
}

// parseXMLInt 解析XML整数属性，语义与标准库encoding/xml保持一致
// 入参: raw 属性原文
// 返回: int 整数值, error 语法错误
func parseXMLInt(raw string) (int, error) {
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 0)
	return int(v), err
}

// parseXMLBool 解析XML布尔属性，语义与标准库encoding/xml保持一致
// 入参: raw 属性原文
// 返回: bool 布尔值, error 语法错误
func parseXMLBool(raw string) (bool, error) {
	return strconv.ParseBool(strings.TrimSpace(raw))
}

// decodeGraphicObject 解析图形对象
// 入参: d XML解码器, start 起始节点, target 解码目标
// 返回: bool 是否命中图形对象, error 解码错误
func decodeGraphicObject(d *xml.Decoder, start xml.StartElement, target graphicObjectTarget) (bool, error) {
	var blocks []string
	if len(target.stack) != 0 {
		blocks = slices.Clone(target.stack)
	}
	switch start.Name.Local {
	case "TextObject":
		obj := new(TextObject)
		if err := d.DecodeElement(obj, &start); err != nil {
			return true, err
		}
		*target.text = append(*target.text, *obj)
		*target.objects = append(*target.objects, GraphicObject{Type: start.Name.Local, TextObject: obj, pageBlocks: blocks})
	case "PathObject":
		obj := new(PathObject)
		if err := d.DecodeElement(obj, &start); err != nil {
			return true, err
		}
		*target.path = append(*target.path, *obj)
		*target.objects = append(*target.objects, GraphicObject{Type: start.Name.Local, PathObject: obj, pageBlocks: blocks})
	case "ImageObject":
		obj := new(ImageObject)
		if err := d.DecodeElement(obj, &start); err != nil {
			return true, err
		}
		*target.image = append(*target.image, *obj)
		*target.objects = append(*target.objects, GraphicObject{Type: start.Name.Local, ImageObject: obj, pageBlocks: blocks})
	case "CompositeObject":
		obj := new(CompositeObject)
		if err := d.DecodeElement(obj, &start); err != nil {
			return true, err
		}
		*target.composite = append(*target.composite, *obj)
		*target.objects = append(*target.objects, GraphicObject{Type: "CompositeObject", CompositeObject: obj, pageBlocks: blocks})
	default:
		return false, nil
	}
	return true, nil
}

// decodePageBlock 递归解析页块并保留嵌套层级标识与扁平对象序列
// 入参: d XML解码器, start 起始节点, target 解码目标
// 返回: error 解码错误
func decodePageBlock(d *xml.Decoder, start xml.StartElement, target graphicObjectTarget) error {
	if len(target.stack) >= maxPageBlockDepth {
		return fmt.Errorf("page block nesting depth exceeds limit %d", maxPageBlockDepth)
	}
	block := PageBlock{ID: attrValue(start, "ID")}
	nextStack := append(slices.Clone(target.stack), block.ID)
	nested := target
	nested.blocks = &block.PageBlock
	nested.stack = nextStack
	err := decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		before := len(*nested.objects)
		decoded, err := decodeGraphicObject(d, node, nested)
		if err != nil {
			return err
		}
		if decoded {
			obj := (*nested.objects)[before]
			block.Objects = append(block.Objects, obj)
			switch obj.Type {
			case "TextObject":
				block.TextObject = append(block.TextObject, *obj.TextObject)
			case "PathObject":
				block.PathObject = append(block.PathObject, *obj.PathObject)
			case "ImageObject":
				block.ImageObject = append(block.ImageObject, *obj.ImageObject)
			case "CompositeObject":
				block.CompositeObject = append(block.CompositeObject, *obj.CompositeObject)
			}
			return nil
		}
		if node.Name.Local == "PageBlock" {
			beforeChild := len(*nested.objects)
			if err := decodePageBlock(d, node, nested); err != nil {
				return err
			}
			for i := beforeChild; i < len(*nested.objects); i++ {
				obj := (*nested.objects)[i]
				block.Objects = append(block.Objects, obj)
			}
			return nil
		}
		return d.Skip()
	})
	if err != nil {
		return err
	}
	if target.blocks != nil {
		*target.blocks = append(*target.blocks, block)
	}
	return nil
}

// UnmarshalXML 解析页块及其嵌套图元与子页块
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (b *PageBlock) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*b = PageBlock{ID: attrValue(start, "ID")}
	target := graphicObjectTarget{
		objects:   &b.Objects,
		text:      &b.TextObject,
		path:      &b.PathObject,
		image:     &b.ImageObject,
		composite: &b.CompositeObject,
		blocks:    &b.PageBlock,
		stack:     []string{b.ID},
	}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		if decoded, err := decodeGraphicObject(d, node, target); decoded || err != nil {
			return err
		}
		if node.Name.Local == "PageBlock" {
			return decodePageBlock(d, node, target)
		}
		return d.Skip()
	})
}

// attrValue 获取无命名空间的XML属性值
// 入参: start 起始节点, name 属性名
// 返回: string 属性值
func attrValue(start xml.StartElement, name string) string {
	for _, attr := range start.Attr {
		if attr.Name.Space == "" && attr.Name.Local == name {
			return attr.Value
		}
	}
	return ""
}

// Actions 返回对象动作的独立副本，不修改原对象
// 返回: []Action 动作列表
func (o GraphicObject) Actions() []Action {
	switch o.Type {
	case "TextObject":
		if o.TextObject != nil {
			return cloneEditorData(o.TextObject.Actions)
		}
	case "PathObject", "Path":
		if o.PathObject != nil {
			return cloneEditorData(o.PathObject.Actions)
		}
	case "ImageObject":
		if o.ImageObject != nil {
			return cloneEditorData(o.ImageObject.Actions)
		}
	case "CompositeObject":
		if o.CompositeObject != nil {
			return cloneEditorData(o.CompositeObject.Actions)
		}
	}
	return nil
}

// UnmarshalXML 兼容旧命名空间的对象变换裁剪，显式TransFlag优先
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (clips *Clips) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	return clips.unmarshalXMLDepth(d, start, 1)
}

// unmarshalXMLDepth 按深度限制解析裁剪集合
// 入参: d XML解码器, start 起始节点, depth 当前嵌套深度
// 返回: error 解码或超深错误
func (clips *Clips) unmarshalXMLDepth(d *xml.Decoder, start xml.StartElement, depth int) error {
	if depth > maxClipDepth {
		return fmt.Errorf("clip nesting depth exceeds limit %d", maxClipDepth)
	}
	*clips = Clips{}
	if classifyOFDNamespace(start.Name.Space) == ofdXMLLegacy {
		transform := true
		clips.TransFlag = &transform
	}
	for _, attr := range start.Attr {
		if attr.Name.Space == "" && attr.Name.Local == "TransFlag" {
			transform, err := strconv.ParseBool(strings.TrimSpace(attr.Value))
			if err != nil {
				return err
			}
			clips.TransFlag = &transform
		}
	}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		if node.Name.Local != "Clip" {
			return d.Skip()
		}
		var item Clip
		if err := item.unmarshalXMLDepth(d, node, depth); err != nil {
			return err
		}
		clips.Clip = append(clips.Clip, item)
		return nil
	})
}

// UnmarshalXML 解析裁剪分区，不将外部同名节点作为裁剪区域
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (clip *Clip) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	return clip.unmarshalXMLDepth(d, start, 1)
}

// unmarshalXMLDepth 按深度限制解析裁剪分区
// 入参: d XML解码器, start 起始节点, depth 当前嵌套深度
// 返回: error 解码或超深错误
func (clip *Clip) unmarshalXMLDepth(d *xml.Decoder, start xml.StartElement, depth int) error {
	*clip = Clip{}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		if node.Name.Local != "Area" {
			return d.Skip()
		}
		var item ClipArea
		if err := item.unmarshalXMLDepth(d, node, depth); err != nil {
			return err
		}
		clip.Area = append(clip.Area, item)
		return nil
	})
}

// UnmarshalXML 解析裁剪区域的变换和路径或文字内容
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (area *ClipArea) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	return area.unmarshalXMLDepth(d, start, 1)
}

// unmarshalXMLDepth 按深度限制解析裁剪区域及其路径与文字对象
// 入参: d XML解码器, start 起始节点, depth 当前嵌套深度
// 返回: error 解码或超深错误
func (area *ClipArea) unmarshalXMLDepth(d *xml.Decoder, start xml.StartElement, depth int) error {
	*area = ClipArea{DrawParam: attrValue(start, "DrawParam"), CTM: attrValue(start, "CTM")}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		switch node.Name.Local {
		case "Path":
			var item PathObject
			if err := item.unmarshalXMLDepth(d, node, depth); err != nil {
				return err
			}
			area.Path = append(area.Path, item)
			return nil
		case "Text":
			var item TextObject
			if err := item.unmarshalXMLDepth(d, node, depth); err != nil {
				return err
			}
			area.Text = append(area.Text, item)
			return nil
		}
		return d.Skip()
	})
}

// UnmarshalXML 解析路径并区分省略样式、显式实线与零值描边参数
// 入参: d XML解码器, start 起始节点
// 返回: error 错误信息
func (p *PathObject) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	return p.unmarshalXMLDepth(d, start, 0)
}

// unmarshalXMLDepth 按裁剪嵌套深度限制解析路径对象
// 入参: d XML解码器, start 起始节点, depth 当前裁剪嵌套深度
// 返回: error 解码错误
func (p *PathObject) unmarshalXMLDepth(d *xml.Decoder, start xml.StartElement, depth int) error {
	*p = PathObject{}
	for _, attr := range start.Attr {
		if attr.Name.Space != "" {
			continue
		}
		switch attr.Name.Local {
		case "ID":
			p.ID = attr.Value
		case "Name":
			p.Name = attr.Value
		case "Boundary":
			p.Boundary = attr.Value
		case "DrawParam":
			p.DrawParam = attr.Value
		case "LineWidth":
			v, err := parseXMLFloat(attr.Value)
			if err != nil {
				return err
			}
			p.LineWidth = v
			p.LineWidthSet = v == 0
		case "Join":
			p.Join = attr.Value
		case "Cap":
			p.Cap = attr.Value
		case "DashOffset":
			v, err := parseXMLFloat(attr.Value)
			if err != nil {
				return err
			}
			p.DashOffset = &v
		case "DashPattern":
			p.DashPattern = attr.Value
			p.DashPatternSet = attr.Value == ""
		case "MiterLimit":
			v, err := parseXMLFloat(attr.Value)
			if err != nil {
				return err
			}
			p.MiterLimit = v
			p.MiterLimitSet = v == 0
		case "CTM":
			p.CTM = attr.Value
		case "Alpha":
			v, err := parseXMLInt(attr.Value)
			if err != nil {
				return err
			}
			p.Alpha = &v
		case "Visible":
			v, err := parseXMLBool(attr.Value)
			if err != nil {
				return err
			}
			p.Visible = &v
		case "Stroke":
			v, err := parseXMLBool(attr.Value)
			if err != nil {
				return err
			}
			p.Stroke = &v
		case "Fill":
			v, err := parseXMLBool(attr.Value)
			if err != nil {
				return err
			}
			p.Fill = &v
		case "Rule":
			p.Rule = attr.Value
		}
	}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		switch node.Name.Local {
		case "FillColor":
			return d.DecodeElement(&p.FillColor, &node)
		case "StrokeColor":
			return d.DecodeElement(&p.StrokeColor, &node)
		case "AbbreviatedData":
			text, err := decodeXMLCharData(d, node)
			if err != nil {
				return err
			}
			p.AbbreviatedData = text
			return nil
		case "Clips":
			var clips Clips
			if err := clips.unmarshalXMLDepth(d, node, depth+1); err != nil {
				return err
			}
			p.Clips = &clips
			return nil
		case "Actions":
			return decodeOFDActions(d, node, &p.Actions)
		}
		return d.Skip()
	})
}

// UnmarshalXML 解析图片及其边框、裁剪和动作，区分省略样式与显式零值描边参数
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (image *ImageObject) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*image = ImageObject{}
	for _, attr := range start.Attr {
		if attr.Name.Space != "" {
			continue
		}
		switch attr.Name.Local {
		case "ID":
			image.ID = attr.Value
		case "Name":
			image.Name = attr.Value
		case "Boundary":
			image.Boundary = attr.Value
		case "DrawParam":
			image.DrawParam = attr.Value
		case "LineWidth":
			v, err := parseXMLFloat(attr.Value)
			if err != nil {
				return err
			}
			image.LineWidth = v
			image.LineWidthSet = v == 0
		case "Cap":
			image.Cap = attr.Value
		case "Join":
			image.Join = attr.Value
		case "MiterLimit":
			v, err := parseXMLFloat(attr.Value)
			if err != nil {
				return err
			}
			image.MiterLimit = v
			image.MiterLimitSet = v == 0
		case "DashOffset":
			v, err := parseXMLFloat(attr.Value)
			if err != nil {
				return err
			}
			image.DashOffset = &v
		case "DashPattern":
			image.DashPattern = attr.Value
			image.DashPatternSet = attr.Value == ""
		case "ResourceID":
			image.ResourceID = attr.Value
		case "Substitution":
			image.Substitution = attr.Value
		case "ImageMask":
			image.ImageMask = attr.Value
		case "CTM":
			image.CTM = attr.Value
		case "Alpha":
			v, err := parseXMLInt(attr.Value)
			if err != nil {
				return err
			}
			image.Alpha = &v
		case "Visible":
			v, err := parseXMLBool(attr.Value)
			if err != nil {
				return err
			}
			image.Visible = &v
		}
	}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		switch node.Name.Local {
		case "Border":
			return d.DecodeElement(&image.Border, &node)
		case "Clips":
			return d.DecodeElement(&image.Clips, &node)
		case "Actions":
			return decodeOFDActions(d, node, &image.Actions)
		}
		return d.Skip()
	})
}

// UnmarshalXML 解析图片边框，保留省略线宽与显式零值的区别
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (border *ImageBorder) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*border = ImageBorder{}
	for _, attr := range start.Attr {
		if attr.Name.Space != "" {
			continue
		}
		switch attr.Name.Local {
		case "LineWidth":
			v, err := parseXMLFloat(attr.Value)
			if err != nil {
				return err
			}
			border.LineWidth = &v
		case "HorizonalCornerRadius":
			v, err := parseXMLFloat(attr.Value)
			if err != nil {
				return err
			}
			border.HorizonalCornerRadius = v
		case "VerticalCornerRadius":
			v, err := parseXMLFloat(attr.Value)
			if err != nil {
				return err
			}
			border.VerticalCornerRadius = v
		case "DashOffset":
			v, err := parseXMLFloat(attr.Value)
			if err != nil {
				return err
			}
			border.DashOffset = v
		case "DashPattern":
			border.DashPattern = attr.Value
		}
	}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		if node.Name.Local == "BorderColor" {
			return d.DecodeElement(&border.BorderColor, &node)
		}
		return d.Skip()
	})
}

// decodeXMLCharData 无反射读取元素内全部字符数据并跳过嵌套子元素直至配对结束标签
// 入参: d XML解码器, start 元素起始标记
// 返回: string 字符文本, error 解码错误
func decodeXMLCharData(d *xml.Decoder, start xml.StartElement) (string, error) {
	var text strings.Builder
	var first string
	hasFirst := false
	for {
		tok, err := d.Token()
		if err != nil {
			return "", err
		}
		switch v := tok.(type) {
		case xml.CharData:
			if !hasFirst {
				first = string(v)
				hasFirst = true
			} else {
				if text.Len() == 0 {
					text.WriteString(first)
				}
				text.Write(v)
			}
		case xml.StartElement:
			if err := d.Skip(); err != nil {
				return "", err
			}
		case xml.EndElement:
			if v.Name == start.Name {
				if text.Len() > 0 {
					return text.String(), nil
				}
				return first, nil
			}
		}
	}
}

// UnmarshalXML 解析绘制参数并保留显式实线和零值参数对基础参数的覆盖
// 入参: d XML解码器, start 起始节点
// 返回: error 错误信息
func (p *DrawParam) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*p = DrawParam{
		ID: attrValue(start, "ID"), Relative: attrValue(start, "Relative"), Join: attrValue(start, "Join"),
		Cap: attrValue(start, "Cap"), DashPattern: attrValue(start, "DashPattern"),
	}
	for _, attr := range start.Attr {
		if attr.Name.Space != "" {
			continue
		}
		var target *float64
		switch attr.Name.Local {
		case "LineWidth":
			target = &p.LineWidth
		case "MiterLimit":
			target = &p.MiterLimit
		case "DashOffset":
			p.DashOffset = new(float64)
			target = p.DashOffset
		case "DashPattern":
			p.DashPatternSet = p.DashPattern == ""
		}
		if value := strings.TrimSpace(attr.Value); target != nil && value != "" {
			number, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return err
			}
			*target = number
		}
		if attr.Name.Local == "LineWidth" {
			p.LineWidthSet = p.LineWidth == 0
		}
		if attr.Name.Local == "MiterLimit" {
			p.MiterLimitSet = p.MiterLimit == 0
		}
	}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		switch node.Name.Local {
		case "FillColor":
			return d.DecodeElement(&p.FillColor, &node)
		case "StrokeColor":
			return d.DecodeElement(&p.StrokeColor, &node)
		}
		return d.Skip()
	})
}

// UnmarshalXML 解析填充颜色并区分未支持的复杂颜色
// 入参: d XML解码器, start 起始节点
// 返回: error 错误信息
func (c *FillColor) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	var base ShdColor
	if err := base.decodeAttributes(start); err != nil {
		return err
	}
	*c = FillColor{Value: base.Value, Index: base.Index, ColorSpace: base.ColorSpace, Alpha: base.Alpha}
	var schemaMesh *LaGouraudShd
	err := decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		var target any
		switch node.Name.Local {
		case "Pattern":
			target = &c.Pattern
		case "AxialShd":
			target = &c.AxialShd
		case "RadialShd":
			target = &c.RadialShd
		case "GouraudShd":
			target = &c.GouraudShd
		case "LaGouraudShd":
			target = &c.LaGouraudShd
		case "LaGourandShd":
			target = &schemaMesh
		default:
			c.unsupported = true
			return d.Skip()
		}
		return d.DecodeElement(target, &node)
	})
	if c.LaGouraudShd == nil {
		c.LaGouraudShd = schemaMesh
	}
	return err
}

// UnmarshalXML 解析勾边颜色并区分未支持的复杂颜色
// 入参: d XML解码器, start 起始节点
// 返回: error 错误信息
func (c *StrokeColor) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	return (*FillColor)(c).UnmarshalXML(d, start)
}

// UnmarshalXML 解析图层并保留对象顺序
// 入参: d XML解码器, start 起始节点
// 返回: error 错误信息
func (l *Layer) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*l = Layer{}
	l.ID = attrValue(start, "ID")
	l.Type = attrValue(start, "Type")
	l.DrawParam = attrValue(start, "DrawParam")
	return decodeOFDChildren(d, start, l.decodeObject)
}

// UnmarshalXML 解析复合图元资源定义并保留内容对象顺序
// 入参: d XML解码器, start 起始节点
// 返回: error 错误信息
func (c *CompositeGraphicUnit) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*c = CompositeGraphicUnit{ID: attrValue(start, "ID")}
	for _, dimension := range []struct {
		name  string
		value *float64
	}{{"Width", &c.Width}, {"Height", &c.Height}} {
		if value := attrValue(start, dimension.name); value != "" {
			c.extentSet = true
			var err error
			*dimension.value, err = strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err != nil {
				return fmt.Errorf("invalid vector %s: %w", dimension.name, err)
			}
		}
	}
	return decodeOFDChildren(d, start, c.decodeObject)
}

// UnmarshalXML 解析复合图元引用对象，属性格式非法时返回错误
// 入参: d XML解码器, start 起始节点
// 返回: error 错误信息
func (c *CompositeObject) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*c = CompositeObject{
		ID: attrValue(start, "ID"), Name: attrValue(start, "Name"),
		ResourceID: attrValue(start, "ResourceID"), Boundary: attrValue(start, "Boundary"), CTM: attrValue(start, "CTM"),
		DrawParam: attrValue(start, "DrawParam"), Cap: attrValue(start, "Cap"), Join: attrValue(start, "Join"),
		DashPattern: attrValue(start, "DashPattern"),
	}
	for _, attr := range start.Attr {
		if attr.Name.Space != "" {
			continue
		}
		switch attr.Name.Local {
		case "LineWidth":
			if value := strings.TrimSpace(attr.Value); value != "" {
				v, err := strconv.ParseFloat(value, 64)
				if err != nil {
					return err
				}
				c.LineWidth = v
				c.LineWidthSet = v == 0
			}
		case "MiterLimit":
			if value := strings.TrimSpace(attr.Value); value != "" {
				v, err := strconv.ParseFloat(value, 64)
				if err != nil {
					return err
				}
				c.MiterLimit = v
				c.MiterLimitSet = v == 0
			}
		case "DashOffset":
			if value := strings.TrimSpace(attr.Value); value != "" {
				v, err := strconv.ParseFloat(value, 64)
				if err != nil {
					return err
				}
				c.DashOffset = &v
			}
		case "DashPattern":
			c.DashPatternSet = c.DashPattern == ""
		case "Alpha":
			if value := strings.TrimSpace(attr.Value); value != "" {
				alpha, err := strconv.Atoi(value)
				if err != nil {
					return err
				}
				c.Alpha = &alpha
			}
		case "Visible":
			if value := strings.TrimSpace(attr.Value); value != "" {
				visible, err := strconv.ParseBool(value)
				if err != nil {
					return err
				}
				c.Visible = &visible
			}
		}
	}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		switch node.Name.Local {
		case "Clips":
			var clips Clips
			if err := d.DecodeElement(&clips, &node); err != nil {
				return err
			}
			c.Clips = &clips
		case "Actions":
			return decodeOFDActions(d, node, &c.Actions)
		default:
			return d.Skip()
		}
		return nil
	})
}

// UnmarshalXML 解析注释外观并保留对象顺序
// 入参: d XML解码器, start 起始节点
// 返回: error 错误信息
func (a *Appearance) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*a = Appearance{}
	a.Boundary = attrValue(start, "Boundary")
	return decodeOFDChildren(d, start, a.decodeObject)
}

// UnmarshalXML 解析图案单元内容并保留对象顺序
// 入参: d XML解码器, start 起始节点
// 返回: error 错误信息
func (p *PatternContent) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*p = PatternContent{Thumbnail: attrValue(start, "Thumbnail")}
	return decodeOFDChildren(d, start, p.decodeObject)
}

// UnmarshalXML 解析渐变分段并保留位置的缺省状态
// 入参: d XML解码器, start 起始节点
// 返回: error 错误信息
func (s *ShdSegment) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*s = ShdSegment{positionMissing: attrValue(start, "Position") == ""}
	if value := strings.TrimSpace(attrValue(start, "Position")); value != "" {
		position, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return err
		}
		s.Position = position
	}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		if node.Name.Local == "Color" {
			return d.DecodeElement(&s.Color, &node)
		}
		return d.Skip()
	})
}

// UnmarshalXML 解析图案参数及所属命名空间中的单元内容
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (p *Pattern) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*p = Pattern{ReflectMethod: attrValue(start, "ReflectMethod"), RelativeTo: attrValue(start, "RelativeTo"), CTM: attrValue(start, "CTM")}
	for _, field := range []struct {
		name   string
		target *float64
	}{
		{"Width", &p.Width}, {"Height", &p.Height}, {"XStep", &p.XStep}, {"YStep", &p.YStep},
	} {
		if value := strings.TrimSpace(attrValue(start, field.name)); value != "" {
			number, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return err
			}
			*field.target = number
		}
	}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		if node.Name.Local == "CellContent" {
			return d.DecodeElement(&p.CellContent, &node)
		}
		return d.Skip()
	})
}

// UnmarshalXML 解析轴向渐变参数及有序颜色分段
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (s *AxialShd) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*s = AxialShd{MapType: attrValue(start, "MapType"), Extend: attrValue(start, "Extend"), StartPoint: attrValue(start, "StartPoint"), EndPoint: attrValue(start, "EndPoint")}
	if value := strings.TrimSpace(attrValue(start, "MapUnit")); value != "" {
		number, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return err
		}
		s.MapUnit = number
	}
	return decodeOFDCollection(d, start, "Segment", &s.Segment)
}

// UnmarshalXML 解析径向渐变参数及有序颜色分段
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (s *RadialShd) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*s = RadialShd{MapType: attrValue(start, "MapType"), Extend: attrValue(start, "Extend"), StartPoint: attrValue(start, "StartPoint"), EndPoint: attrValue(start, "EndPoint")}
	for _, field := range []struct {
		name   string
		target *float64
	}{
		{"MapUnit", &s.MapUnit}, {"Eccentricity", &s.Eccentricity}, {"Angle", &s.Angle}, {"StartRadius", &s.StartRadius}, {"EndRadius", &s.EndRadius},
	} {
		if value := strings.TrimSpace(attrValue(start, field.name)); value != "" {
			number, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return err
			}
			*field.target = number
		}
	}
	return decodeOFDCollection(d, start, "Segment", &s.Segment)
}

// UnmarshalXML 解析渐变使用的基本颜色，不读取扩展子节点
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (c *ShdColor) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	if err := c.decodeAttributes(start); err != nil {
		return err
	}
	return d.Skip()
}

// usesObjectMatrix 判断旧式扩展是否要求裁剪跟随对象变换，标准裁剪以外接矩形为基准
// 返回: bool 是否叠加对象CTM
func (clips *Clips) usesObjectMatrix() bool {
	return clips != nil && clips.TransFlag != nil && *clips.TransFlag
}

// objects 按绘制顺序访问底纹单元，Objects优先于分类数组
// 返回: iter.Seq[GraphicObject] 图形对象序列
func (p PatternContent) objects() iter.Seq[GraphicObject] {
	return func(yield func(GraphicObject) bool) {
		if len(p.Objects) != 0 {
			for _, object := range p.Objects {
				if !yield(object) {
					return
				}
			}
			return
		}
		for i := range p.TextObject {
			if !yield(GraphicObject{Type: "TextObject", TextObject: &p.TextObject[i]}) {
				return
			}
		}
		for i := range p.PathObject {
			if !yield(GraphicObject{Type: "PathObject", PathObject: &p.PathObject[i]}) {
				return
			}
		}
		for i := range p.ImageObject {
			if !yield(GraphicObject{Type: "ImageObject", ImageObject: &p.ImageObject[i]}) {
				return
			}
		}
		for i := range p.CompositeObject {
			if !yield(GraphicObject{Type: "CompositeObject", CompositeObject: &p.CompositeObject[i]}) {
				return
			}
		}
		for _, block := range p.PageBlock {
			if !yieldPageBlockObjects(block, nil, yield) {
				return
			}
		}
	}
}

// yieldPageBlockObjects 递归按绘制顺序遍历页块中的图形对象
// 入参: block 页块, prefix 父级页块标识栈, yield 回调函数
// 返回: bool 是否继续遍历
func yieldPageBlockObjects(block PageBlock, prefix []string, yield func(GraphicObject) bool) bool {
	stack := append(slices.Clone(prefix), block.ID)
	if len(block.Objects) != 0 {
		for _, object := range block.Objects {
			if len(object.pageBlocks) == 0 {
				object.pageBlocks = stack
			}
			if !yield(object) {
				return false
			}
		}
		return true
	}
	for i := range block.TextObject {
		if !yield(GraphicObject{Type: "TextObject", TextObject: &block.TextObject[i], pageBlocks: stack}) {
			return false
		}
	}
	for i := range block.PathObject {
		if !yield(GraphicObject{Type: "PathObject", PathObject: &block.PathObject[i], pageBlocks: stack}) {
			return false
		}
	}
	for i := range block.ImageObject {
		if !yield(GraphicObject{Type: "ImageObject", ImageObject: &block.ImageObject[i], pageBlocks: stack}) {
			return false
		}
	}
	for i := range block.CompositeObject {
		if !yield(GraphicObject{Type: "CompositeObject", CompositeObject: &block.CompositeObject[i], pageBlocks: stack}) {
			return false
		}
	}
	for _, child := range block.PageBlock {
		if !yieldPageBlockObjects(child, stack, yield) {
			return false
		}
	}
	return true
}

// objects 按绘制顺序访问矢量内容，Objects优先于分类数组
// 返回: iter.Seq[GraphicObject] 对象序列
func (c CompositeGraphicUnit) objects() iter.Seq[GraphicObject] {
	return (PatternContent{Objects: c.Objects, TextObject: c.TextObject, PathObject: c.PathObject, ImageObject: c.ImageObject, CompositeObject: c.CompositeObject, PageBlock: c.PageBlock}).objects()
}

// empty 检查底纹单元是否没有绘制内容，缩略图不参与绘制
// 返回: bool 是否为空
func (p PatternContent) empty() bool {
	return len(p.Objects) == 0 && len(p.TextObject) == 0 && len(p.PathObject) == 0 && len(p.ImageObject) == 0 && len(p.CompositeObject) == 0 && len(p.PageBlock) == 0
}

// decodeAttributes 解析基本颜色属性，忽略带命名空间的扩展属性
// 入参: start 颜色起始节点
// 返回: error 属性格式错误
func (c *ShdColor) decodeAttributes(start xml.StartElement) error {
	*c = ShdColor{Value: attrValue(start, "Value"), ColorSpace: attrValue(start, "ColorSpace")}
	for _, attr := range start.Attr {
		if attr.Name.Space != "" {
			continue
		}
		var target **int
		switch attr.Name.Local {
		case "Index":
			target = &c.Index
		case "Alpha":
			target = &c.Alpha
		default:
			continue
		}
		*target = new(int)
		if value := strings.TrimSpace(attr.Value); value != "" {
			number, err := strconv.Atoi(value)
			if err != nil {
				return err
			}
			**target = number
		}
	}
	return nil
}

// decodeObject 解析图层子对象
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (l *Layer) decodeObject(d *xml.Decoder, start xml.StartElement) error {
	target := graphicObjectTarget{
		objects:   &l.Objects,
		text:      &l.TextObject,
		path:      &l.PathObject,
		image:     &l.ImageObject,
		composite: &l.CompositeObject,
		blocks:    &l.PageBlock,
	}
	if decoded, err := decodeGraphicObject(d, start, target); decoded || err != nil {
		return err
	}
	if start.Name.Local == "PageBlock" {
		return decodePageBlock(d, start, target)
	}
	return d.Skip()
}

// decodeObject 解析复合图元资源子对象
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (c *CompositeGraphicUnit) decodeObject(d *xml.Decoder, start xml.StartElement) error {
	target := graphicObjectTarget{
		objects:   &c.Objects,
		text:      &c.TextObject,
		path:      &c.PathObject,
		image:     &c.ImageObject,
		composite: &c.CompositeObject,
		blocks:    &c.PageBlock,
	}
	if decoded, err := decodeGraphicObject(d, start, target); decoded || err != nil {
		return err
	}
	switch start.Name.Local {
	case "Thumbnail", "Substitution":
		var reference string
		if err := d.DecodeElement(&reference, &start); err != nil {
			return err
		}
		if start.Name.Local == "Thumbnail" {
			c.Thumbnail = strings.TrimSpace(reference)
		} else {
			c.Substitution = strings.TrimSpace(reference)
		}
	case "Content":
		return decodeOFDChildren(d, start, c.decodeObject)
	case "PageBlock":
		return decodePageBlock(d, start, target)
	default:
		return d.Skip()
	}
	return nil
}

// decodeObject 解析注释外观子对象
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (a *Appearance) decodeObject(d *xml.Decoder, start xml.StartElement) error {
	target := graphicObjectTarget{
		objects:   &a.Objects,
		text:      &a.TextObject,
		path:      &a.PathObject,
		image:     &a.ImageObject,
		composite: &a.CompositeObject,
		blocks:    &a.PageBlock,
	}
	if decoded, err := decodeGraphicObject(d, start, target); decoded || err != nil {
		return err
	}
	if start.Name.Local == "PageBlock" {
		return decodePageBlock(d, start, target)
	}
	return d.Skip()
}

// decodeObject 解析图案单元内容子对象
// 入参: d XML解码器, start 起始节点
// 返回: error 解码错误
func (p *PatternContent) decodeObject(d *xml.Decoder, start xml.StartElement) error {
	target := graphicObjectTarget{
		objects:   &p.Objects,
		text:      &p.TextObject,
		path:      &p.PathObject,
		image:     &p.ImageObject,
		composite: &p.CompositeObject,
		blocks:    &p.PageBlock,
	}
	if decoded, err := decodeGraphicObject(d, start, target); decoded || err != nil {
		return err
	}
	if start.Name.Local == "PageBlock" {
		return decodePageBlock(d, start, target)
	}
	return d.Skip()
}

// ofdXMLChild 判断子节点是否属于可识别的OFD命名空间或父节点所在的未知命名空间
// 入参: parent 父节点名称, child 子节点名称
// 返回: bool 是否属于同一OFD结构
func ofdXMLChild(parent, child xml.Name) bool {
	return classifyOFDNamespace(child.Space) != ofdXMLUnknown || child.Space == parent.Space
}

// ofdXMLStart 保留OFD节点的无命名空间属性，不修改解码器返回的属性切片
// 入参: start 起始节点
// 返回: xml.StartElement 供标准结构解码使用的节点
func ofdXMLStart(start xml.StartElement) xml.StartElement {
	for i, attr := range start.Attr {
		if attr.Name.Space == "" {
			continue
		}
		attrs := make([]xml.Attr, i, len(start.Attr)-1)
		copy(attrs, start.Attr[:i])
		for _, attr := range start.Attr[i+1:] {
			if attr.Name.Space == "" {
				attrs = append(attrs, attr)
			}
		}
		start.Attr = attrs
		break
	}
	return start
}

// decodeOFDChildren 按命名空间解析直接子节点，跳过外部扩展而不提升其内部节点
// 入参: d XML解码器, start 容器起始节点, decode 子节点解码函数
// 返回: error 解析错误
func decodeOFDChildren(d *xml.Decoder, start xml.StartElement, decode func(*xml.Decoder, xml.StartElement) error) error {
	for {
		token, err := d.Token()
		if err != nil {
			return err
		}
		switch node := token.(type) {
		case xml.StartElement:
			if !ofdXMLChild(start.Name, node.Name) {
				if err := d.Skip(); err != nil {
					return err
				}
				continue
			}
			node = ofdXMLStart(node)
			if err := decode(d, node); err != nil {
				return err
			}
		case xml.EndElement:
			if node.Name == start.Name {
				return nil
			}
		}
	}
}

// decodeOFDCollection 按命名空间追加同类子节点，保留重复资源集合的记录
// 入参: d XML解码器, start 集合起始节点, name 子节点名称, values 接收结果的切片
// 返回: error 解析错误
func decodeOFDCollection[T any](d *xml.Decoder, start xml.StartElement, name string, values *[]T) error {
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		if node.Name.Local == name {
			return d.DecodeElement(values, &node)
		}
		return d.Skip()
	})
}

// classifyOFDNamespace 识别OFD命名空间，未声明与未知版本分别处理
// 入参: namespace XML命名空间
// 返回: ofdXMLNamespace 命名空间类别
func classifyOFDNamespace(namespace string) ofdXMLNamespace {
	switch namespace {
	case "":
		return ofdXMLUnqualified
	case ofdNamespaceLegacy:
		return ofdXMLLegacy
	case ofdNamespace2016:
		return ofdXML2016
	default:
		return ofdXMLUnknown
	}
}

// ofdXMLIDValid 按XML 1.0的NCName规则校验xs:ID，不用于数值型ST_ID
// 入参: id 标识
// 返回: bool 是否有效
func ofdXMLIDValid(id string) bool {
	if id == "" || !utf8.ValidString(id) {
		return false
	}
	for i, c := range id {
		if c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' ||
			c >= 0xC0 && c <= 0xD6 || c >= 0xD8 && c <= 0xF6 ||
			c >= 0xF8 && c <= 0x2FF || c >= 0x370 && c <= 0x37D ||
			c >= 0x37F && c <= 0x1FFF || c >= 0x200C && c <= 0x200D ||
			c >= 0x2070 && c <= 0x218F || c >= 0x2C00 && c <= 0x2FEF ||
			c >= 0x3001 && c <= 0xD7FF || c >= 0xF900 && c <= 0xFDCF ||
			c >= 0xFDF0 && c <= 0xFFFD || c >= 0x10000 && c <= 0xEFFFF {
			continue
		}
		if i == 0 || !(c == '-' || c == '.' || c >= '0' && c <= '9' ||
			c == 0xB7 || c >= 0x300 && c <= 0x36F || c >= 0x203F && c <= 0x2040) {
			return false
		}
	}
	return true
}
