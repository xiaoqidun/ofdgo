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
	"errors"
	"fmt"
	"image/color"
	"io"
	"math"
	"strconv"
	"strings"
)

// SVG矢量导入安全上限与标准错误定义
const (
	maxSVGInputBytes = 4 << 20
	maxSVGNodes      = 8192
	maxSVGDepth      = 64
	svgDefaultPXToMM = 25.4 / 96.0
)

// ErrUnsupportedSVGFeature 表示SVG包含无法以纯矢量表达的超集特性（如滤镜、外嵌HTML或蒙版）
var ErrUnsupportedSVGFeature = errors.New("unsupported svg feature")

// svgNamedColors 映射SVG与CSS标准命名颜色到OFD空格RGB三元组
var svgNamedColors = map[string]string{
	"aliceblue": "240 248 255", "antiquewhite": "250 235 215", "aqua": "0 255 255",
	"aquamarine": "127 255 212", "azure": "240 255 255", "beige": "245 245 220",
	"bisque": "255 228 196", "black": "0 0 0", "blanchedalmond": "255 235 205",
	"blue": "0 0 255", "blueviolet": "138 43 226", "brown": "165 42 42",
	"burlywood": "222 184 135", "cadetblue": "95 158 160", "chartreuse": "127 255 0",
	"chocolate": "210 105 30", "coral": "255 127 80", "cornflowerblue": "100 149 237",
	"cornsilk": "255 248 220", "crimson": "220 20 60", "cyan": "0 255 255",
	"darkblue": "0 0 139", "darkcyan": "0 139 139", "darkgoldenrod": "184 134 11",
	"darkgray": "169 169 169", "darkgreen": "0 100 0", "darkgrey": "169 169 169",
	"darkkhaki": "189 183 107", "darkmagenta": "139 0 139", "darkolivegreen": "85 107 47",
	"darkorange": "255 140 0", "darkorchid": "153 50 204", "darkred": "139 0 0",
	"darksalmon": "233 150 122", "darkseagreen": "143 188 143", "darkslateblue": "72 61 139",
	"darkslategray": "47 79 79", "darkslategrey": "47 79 79", "darkturquoise": "0 206 209",
	"darkviolet": "148 0 211", "deeppink": "255 20 147", "deepskyblue": "0 191 255",
	"dimgray": "105 105 105", "dimgrey": "105 105 105", "dodgerblue": "30 144 255",
	"firebrick": "178 34 34", "floralwhite": "255 250 240", "forestgreen": "34 139 34",
	"fuchsia": "255 0 255", "gainsboro": "220 220 220", "ghostwhite": "248 248 255",
	"gold": "255 215 0", "goldenrod": "218 165 32", "gray": "128 128 128",
	"green": "0 128 0", "greenyellow": "173 255 47", "grey": "128 128 128",
	"honeydew": "240 255 240", "hotpink": "255 105 180", "indianred": "205 92 92",
	"indigo": "75 0 130", "ivory": "255 255 240", "khaki": "240 230 140",
	"lavender": "230 230 250", "lavenderblush": "255 240 245", "lawngreen": "124 252 0",
	"lemonchiffon": "255 250 205", "lightblue": "173 216 230", "lightcoral": "240 128 128",
	"lightcyan": "224 255 255", "lightgoldenrodyellow": "250 250 210", "lightgray": "211 211 211",
	"lightgreen": "144 238 144", "lightgrey": "211 211 211", "lightpink": "255 182 193",
	"lightsalmon": "255 160 122", "lightseagreen": "32 178 170", "lightskyblue": "135 206 250",
	"lightslategray": "119 136 153", "lightslategrey": "119 136 153", "lightsteelblue": "176 196 222",
	"lightyellow": "255 255 224", "lime": "0 255 0", "limegreen": "50 205 50",
	"linen": "250 240 230", "magenta": "255 0 255", "maroon": "128 0 0",
	"mediumaquamarine": "102 205 170", "mediumblue": "0 0 205", "mediumorchid": "186 85 211",
	"mediumpurple": "147 112 219", "mediumseagreen": "60 179 113", "mediumslateblue": "123 104 238",
	"mediumspringgreen": "0 250 154", "mediumturquoise": "72 209 204", "mediumvioletred": "199 21 133",
	"midnightblue": "25 25 112", "mintcream": "245 255 250", "mistyrose": "255 228 225",
	"moccasin": "255 228 181", "navajowhite": "255 222 173", "navy": "0 0 128",
	"oldlace": "253 245 230", "olive": "128 128 0", "olivedrab": "107 142 35",
	"orange": "255 165 0", "orangered": "255 69 0", "orchid": "218 112 214",
	"palegoldenrod": "238 232 170", "palegreen": "152 251 152", "paleturquoise": "175 238 238",
	"palevioletred": "219 112 147", "papayawhip": "255 239 213", "peachpuff": "255 218 185",
	"peru": "205 133 63", "pink": "255 192 203", "plum": "221 160 221",
	"powderblue": "176 224 230", "purple": "128 0 128", "rebeccapurple": "102 51 153",
	"red": "255 0 0", "rosybrown": "188 143 143", "royalblue": "65 105 225",
	"saddlebrown": "139 69 19", "salmon": "250 128 114", "sandybrown": "244 164 96",
	"seagreen": "46 139 87", "seashell": "255 245 238", "sienna": "160 82 45",
	"silver": "192 192 192", "skyblue": "135 206 235", "slateblue": "106 90 205",
	"slategray": "112 128 144", "slategrey": "112 128 144", "snow": "255 250 250",
	"springgreen": "0 255 127", "steelblue": "70 130 180", "tan": "210 180 140",
	"teal": "0 128 128", "thistle": "216 191 216", "tomato": "255 99 71",
	"turquoise": "64 224 208", "violet": "238 130 238", "wheat": "245 222 179",
	"white": "255 255 255", "whitesmoke": "245 245 245", "yellow": "255 255 0",
	"yellowgreen": "154 205 50",
}

// SVGOptions 配置原生SVG转OFD矢量导入选项
type SVGOptions struct {
	Font string `json:"font,omitempty"`
}

// svgNode 表示解析后的轻量SVG元素树节点
type svgNode struct {
	name     string
	attrs    map[string]string
	children []*svgNode
	text     string
}

// svgPaint 描述SVG填充或描边的纯色、渐变引用与不透明度
type svgPaint struct {
	none        bool
	current     bool
	urlID       string
	rgb         string
	alpha       float64
	hasExplicit bool
}

// svgClipRef 记录生效裁切路径标识及其定义时的变换矩阵
type svgClipRef struct {
	id  string
	mat Matrix
}

// svgStyle 保存沿SVG元素树继承的当前绘制与文字样式
type svgStyle struct {
	fill             svgPaint
	stroke           svgPaint
	fillOpacity      float64
	strokeOpacity    float64
	opacity          float64
	strokeWidth      float64
	lineCap          string
	lineJoin         string
	miterLimit       float64
	dashPattern      []float64
	dashOffset       float64
	fillRule         string
	fontSize         float64
	bold             bool
	italic           bool
	textAnchor       string
	dominantBaseline string
	color            string
	markerStart      string
	markerEnd        string
	clipPath         string
	clipPaths        []svgClipRef
	hidden           bool
}

// svgGradient 描述线性或径向渐变定义
type svgGradient struct {
	kind  string
	attrs map[string]string
	href  string
	stops []svgGradientStop
}

// svgGradientStop 描述单个渐变色标
type svgGradientStop struct {
	offset  float64
	rgb     string
	opacity float64
}

// svgConverter 维护单次SVG到OFD图元转换的引用索引、样式继承与资源状态
type svgConverter struct {
	ctx         context.Context
	editor      *Editor
	fontID      string
	fontReady   bool
	defs        map[string]*svgNode
	grads       map[string]*svgGradient
	clips       map[string]*svgNode
	markers     map[string]*svgNode
	objects     []GraphicObject
	viewBox     Box
	targetW     float64
	targetH     float64
	useStack    map[string]bool
	markerStack map[string]bool
}

// parseSVGDimensions 无副作用解析SVG文档的固有毫米宽高（基于viewBox或width/height属性）
// 入参: svgData SVG源码字节
// 返回: float64 固有宽毫米, float64 固有高毫米, error 解析或安全校验错误
func parseSVGDimensions(svgData []byte) (float64, float64, error) {
	_, _, w, h, err := parseSVGDocument(svgData)
	return w, h, err
}

// resolveSVGTargetSize 结合调用方给定目标宽高与SVG固有毫米宽高推算最终目标尺寸
// 入参: wantW/wantH 请求宽高（0表示自动）, natW/natH SVG固有毫米宽高
// 返回: float64 最终宽毫米, float64 最终高毫米
func resolveSVGTargetSize(wantW, wantH, natW, natH float64) (float64, float64) {
	aspect := natH / max(natW, 1e-6)
	switch {
	case wantW > 0 && wantH > 0:
		return wantW, wantH
	case wantW > 0:
		return wantW, max(1.0, wantW*aspect)
	case wantH > 0:
		return max(1.0, wantH/max(aspect, 1e-6)), wantH
	default:
		return max(1.0, natW), max(1.0, natH)
	}
}

// parseSVGDocument 解析并安全校验SVG XML文档，返回根节点、viewBox及固有毫米宽高
// 入参: data SVG源码字节
// 返回: *svgNode 根节点, Box viewBox用户坐标系, float64 固有宽毫米, float64 固有高毫米, error 解析或安全错误
func parseSVGDocument(data []byte) (*svgNode, Box, float64, float64, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, Box{}, 0, 0, fmt.Errorf("svg content is empty")
	}
	if len(trimmed) > maxSVGInputBytes {
		return nil, Box{}, 0, 0, fmt.Errorf("svg content exceeds size limit")
	}
	dec := xml.NewDecoder(bytes.NewReader(trimmed))
	dec.Strict = false
	var root *svgNode
	var stack []*svgNode
	nodeCount := 0
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, Box{}, 0, 0, fmt.Errorf("parse svg xml: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := strings.ToLower(strings.TrimSpace(t.Name.Local))
			if name == "script" {
				return nil, Box{}, 0, 0, fmt.Errorf("svg script element is not allowed")
			}
			if isUnsupportedSVGElement(name) {
				return nil, Box{}, 0, 0, fmt.Errorf("%w: element <%s>", ErrUnsupportedSVGFeature, name)
			}
			nodeCount++
			if nodeCount > maxSVGNodes {
				return nil, Box{}, 0, 0, fmt.Errorf("svg exceeds maximum node limit")
			}
			if len(stack) >= maxSVGDepth {
				return nil, Box{}, 0, 0, fmt.Errorf("svg exceeds maximum nesting depth")
			}
			attrs := make(map[string]string, len(t.Attr))
			for _, a := range t.Attr {
				k := strings.ToLower(strings.TrimSpace(a.Name.Local))
				v := strings.TrimSpace(a.Value)
				if strings.HasPrefix(k, "on") {
					return nil, Box{}, 0, 0, fmt.Errorf("svg event handler attribute %q is not allowed", k)
				}
				if strings.Contains(strings.ToLower(v), "javascript:") {
					return nil, Box{}, 0, 0, fmt.Errorf("svg javascript URI is not allowed")
				}
				if k == "filter" && v != "" && !strings.EqualFold(v, "none") {
					return nil, Box{}, 0, 0, fmt.Errorf("%w: filter attribute", ErrUnsupportedSVGFeature)
				}
				if k == "mask" && v != "" && !strings.EqualFold(v, "none") {
					return nil, Box{}, 0, 0, fmt.Errorf("%w: mask attribute", ErrUnsupportedSVGFeature)
				}
				attrs[k] = v
			}
			if styleVal := attrs["style"]; styleVal != "" {
				for _, decl := range strings.Split(styleVal, ";") {
					k, v, ok := strings.Cut(decl, ":")
					if !ok {
						continue
					}
					ck := strings.ToLower(strings.TrimSpace(k))
					cv := strings.TrimSpace(v)
					if (ck == "filter" || ck == "mask") && cv != "" && !strings.EqualFold(cv, "none") {
						return nil, Box{}, 0, 0, fmt.Errorf("%w: style %s", ErrUnsupportedSVGFeature, ck)
					}
				}
			}
			node := &svgNode{name: name, attrs: attrs}
			if len(stack) == 0 {
				if name != "svg" {
					return nil, Box{}, 0, 0, fmt.Errorf("svg root element must be <svg>, got <%s>", name)
				}
				root = node
			} else {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, node)
			}
			stack = append(stack, node)
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			if len(stack) > 0 {
				cur := stack[len(stack)-1]
				if cur.name == "text" || cur.name == "tspan" {
					s := string(t)
					if len(cur.children) == 0 {
						cur.text += s
					} else if strings.TrimSpace(s) != "" {
						cur.children = append(cur.children, &svgNode{name: "#text", text: s})
					}
				}
			}
		}
	}
	if root == nil {
		return nil, Box{}, 0, 0, fmt.Errorf("missing <svg> root element")
	}
	vb, hasVB := parseSVGViewBox(root.attrs["viewbox"])
	attrW, hasW := parseSVGLengthMM(root.attrs["width"], 0)
	attrH, hasH := parseSVGLengthMM(root.attrs["height"], 0)
	var natW, natH float64
	if hasVB && vb.W > 0 && vb.H > 0 {
		if hasW && hasH {
			natW, natH = attrW, attrH
		} else if hasW {
			natW = attrW
			natH = attrW * (vb.H / vb.W)
		} else if hasH {
			natH = attrH
			natW = attrH * (vb.W / vb.H)
		} else {
			natW, natH = vb.W*svgDefaultPXToMM, vb.H*svgDefaultPXToMM
		}
	} else {
		if !hasW {
			attrW = 300 * svgDefaultPXToMM
		}
		if !hasH {
			attrH = 150 * svgDefaultPXToMM
		}
		natW, natH = max(1.0, attrW), max(1.0, attrH)
		vb = Box{X: 0, Y: 0, W: natW / svgDefaultPXToMM, H: natH / svgDefaultPXToMM}
	}
	return root, vb, max(1.0, natW), max(1.0, natH), nil
}

// isUnsupportedSVGElement 判断元素名是否属于纯矢量引擎不支持的超集特性
// 入参: name 小写元素名
// 返回: bool 是否为超集元素
func isUnsupportedSVGElement(name string) bool {
	if strings.HasPrefix(name, "fe") {
		return true
	}
	switch name {
	case "filter", "foreignobject", "mask", "pattern", "image", "style", "switch", "animate", "animatetransform", "set":
		return true
	default:
		return false
	}
}

// bindSVGObjectColors 为SVG生成的图元纯色与渐变色标绑定文档sRGB色彩空间
// 入参: object 图形对象指针, colorSpaceID sRGB色彩空间标识
func bindSVGObjectColors(object *GraphicObject, colorSpaceID string) {
	var colors []*FillColor
	switch object.Type {
	case "TextObject":
		if object.TextObject != nil {
			colors = []*FillColor{object.TextObject.FillColor, (*FillColor)(object.TextObject.StrokeColor)}
		}
	case "PathObject":
		if object.PathObject != nil {
			colors = []*FillColor{object.PathObject.FillColor, (*FillColor)(object.PathObject.StrokeColor)}
		}
	}
	for _, paint := range colors {
		if paint == nil {
			continue
		}
		if paint.AxialShd != nil {
			for i := range paint.AxialShd.Segment {
				paint.AxialShd.Segment[i].Color.ColorSpace = colorSpaceID
			}
			continue
		}
		if paint.RadialShd != nil {
			for i := range paint.RadialShd.Segment {
				paint.RadialShd.Segment[i].Color.ColorSpace = colorSpaceID
			}
			continue
		}
		if paint.Value != "" {
			paint.ColorSpace = colorSpaceID
		}
	}
}

// defaultSVGStyle 返回符合SVG规范初始继承值的默认样式
// 返回: svgStyle 默认样式
func defaultSVGStyle() svgStyle {
	return svgStyle{
		fill:          svgPaint{rgb: "0 0 0", alpha: 1},
		stroke:        svgPaint{none: true, alpha: 1},
		fillOpacity:   1,
		strokeOpacity: 1,
		opacity:       1,
		strokeWidth:   1,
		lineCap:       "Butt",
		lineJoin:      "Miter",
		miterLimit:    4,
		fillRule:      "NonZero",
		fontSize:      14,
		textAnchor:    "start",
		color:         "0 0 0",
	}
}

// parseSVGGradient 解析线性或径向渐变节点及其色标列表
// 入参: node 渐变节点
// 返回: *svgGradient 渐变定义
func parseSVGGradient(node *svgNode) *svgGradient {
	g := &svgGradient{
		kind:  node.name,
		attrs: node.attrs,
		href:  strings.TrimPrefix(strings.TrimSpace(firstNonEmpty(node.attrs["href"], node.attrs["xlink:href"])), "#"),
	}
	for _, ch := range node.children {
		if ch.name != "stop" {
			continue
		}
		attrs := mergedSVGStyleAttrs(ch)
		offset := parseSVGNumberOrPercent(attrs["offset"], 0, 1)
		offset = min(1, max(0, offset))
		paint := parseSVGPaint(attrs["stop-color"], "0 0 0")
		if paint.none {
			paint.rgb = "0 0 0"
			paint.alpha = 0
		}
		op := parseSVGFloat(attrs["stop-opacity"], 1)
		op = min(1, max(0, op))
		g.stops = append(g.stops, svgGradientStop{offset: offset, rgb: paint.rgb, opacity: paint.alpha * op})
	}
	return g
}

// mergedSVGStyleAttrs 合并节点演示属性与内联style声明，内联style优先级更高
// 入参: node SVG元素节点
// 返回: map[string]string 合并后的小写属性映射
func mergedSVGStyleAttrs(node *svgNode) map[string]string {
	out := make(map[string]string, len(node.attrs)+4)
	for k, v := range node.attrs {
		out[k] = v
	}
	if styleVal := strings.TrimSpace(node.attrs["style"]); styleVal != "" {
		for _, decl := range strings.Split(styleVal, ";") {
			k, v, ok := strings.Cut(decl, ":")
			if !ok {
				continue
			}
			ck := strings.ToLower(strings.TrimSpace(k))
			cv := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "!important"))
			if ck != "" && cv != "" {
				out[ck] = cv
			}
		}
	}
	return out
}

// parseSVGPaint 解析SVG颜色值、透明色、命名色与url(#id)引用
// 入参: raw 原始颜色文本, currentColor 当前继承color
// 返回: svgPaint 解析后的画笔
func parseSVGPaint(raw, currentColor string) svgPaint {
	s := strings.TrimSpace(raw)
	if s == "" {
		return svgPaint{none: true, alpha: 1}
	}
	low := strings.ToLower(s)
	if low == "none" {
		return svgPaint{none: true, alpha: 1, hasExplicit: true}
	}
	if low == "transparent" {
		return svgPaint{rgb: "0 0 0", alpha: 0, hasExplicit: true}
	}
	if low == "currentcolor" {
		return svgPaint{current: true, rgb: firstNonEmpty(currentColor, "0 0 0"), alpha: 1, hasExplicit: true}
	}
	if ref := parseSVGURLRef(s); ref != "" {
		return svgPaint{urlID: ref, rgb: "0 0 0", alpha: 1, hasExplicit: true}
	}
	if strings.HasPrefix(low, "#") {
		hex := low[1:]
		switch len(hex) {
		case 3, 4:
			r, e1 := strconv.ParseUint(strings.Repeat(hex[0:1], 2), 16, 8)
			g, e2 := strconv.ParseUint(strings.Repeat(hex[1:2], 2), 16, 8)
			b, e3 := strconv.ParseUint(strings.Repeat(hex[2:3], 2), 16, 8)
			a := 1.0
			if len(hex) == 4 {
				av, e4 := strconv.ParseUint(strings.Repeat(hex[3:4], 2), 16, 8)
				if e4 == nil {
					a = float64(av) / 255.0
				}
			}
			if e1 == nil && e2 == nil && e3 == nil {
				return svgPaint{rgb: fmt.Sprintf("%d %d %d", r, g, b), alpha: a, hasExplicit: true}
			}
		case 6, 8:
			r, e1 := strconv.ParseUint(hex[0:2], 16, 8)
			g, e2 := strconv.ParseUint(hex[2:4], 16, 8)
			b, e3 := strconv.ParseUint(hex[4:6], 16, 8)
			a := 1.0
			if len(hex) == 8 {
				av, e4 := strconv.ParseUint(hex[6:8], 16, 8)
				if e4 == nil {
					a = float64(av) / 255.0
				}
			}
			if e1 == nil && e2 == nil && e3 == nil {
				return svgPaint{rgb: fmt.Sprintf("%d %d %d", r, g, b), alpha: a, hasExplicit: true}
			}
		}
	}
	if strings.HasPrefix(low, "rgb(") || strings.HasPrefix(low, "rgba(") {
		open := strings.IndexByte(low, '(')
		closeIdx := strings.LastIndexByte(low, ')')
		if open > 0 && closeIdx > open {
			parts := strings.FieldsFunc(low[open+1:closeIdx], func(r rune) bool {
				return r == ',' || r == ' ' || r == '\t' || r == '/'
			})
			if len(parts) >= 3 {
				parseChan := func(tok string) int {
					if strings.HasSuffix(tok, "%") {
						v, _ := strconv.ParseFloat(strings.TrimSuffix(tok, "%"), 64)
						return int(math.Round(min(255, max(0, v*2.55))))
					}
					v, _ := strconv.ParseFloat(tok, 64)
					return int(math.Round(min(255, max(0, v))))
				}
				a := 1.0
				if len(parts) >= 4 {
					if strings.HasSuffix(parts[3], "%") {
						v, _ := strconv.ParseFloat(strings.TrimSuffix(parts[3], "%"), 64)
						a = min(1, max(0, v/100.0))
					} else {
						v, _ := strconv.ParseFloat(parts[3], 64)
						a = min(1, max(0, v))
					}
				}
				return svgPaint{
					rgb:         fmt.Sprintf("%d %d %d", parseChan(parts[0]), parseChan(parts[1]), parseChan(parts[2])),
					alpha:       a,
					hasExplicit: true,
				}
			}
		}
	}
	if rgb, ok := svgNamedColors[low]; ok {
		return svgPaint{rgb: rgb, alpha: 1, hasExplicit: true}
	}
	return svgPaint{rgb: "0 0 0", alpha: 1}
}

// parseSVGURLRef 从url(#id)或url('#id')文本中提取内部引用标识
// 入参: raw 属性值
// 返回: string 引用标识（非url引用返回空）
func parseSVGURLRef(raw string) string {
	s := strings.TrimSpace(raw)
	low := strings.ToLower(s)
	idx := strings.Index(low, "url(")
	if idx < 0 {
		return ""
	}
	rest := s[idx+4:]
	end := strings.IndexByte(rest, ')')
	if end < 0 {
		return ""
	}
	inner := strings.Trim(strings.TrimSpace(rest[:end]), `"' `)
	if !strings.HasPrefix(inner, "#") {
		return ""
	}
	return strings.TrimPrefix(inner, "#")
}

// parseSVGViewBox 解析SVG viewBox四元组
// 入参: raw viewBox文本
// 返回: Box 视口范围, bool 是否有效
func parseSVGViewBox(raw string) (Box, bool) {
	nums := parseSVGFloatList(raw)
	if len(nums) != 4 || nums[2] <= 0 || nums[3] <= 0 {
		return Box{}, false
	}
	return Box{X: nums[0], Y: nums[1], W: nums[2], H: nums[3]}, true
}

// parseSVGLengthMM 将SVG带单位的长度解析为毫米
// 入参: raw 长度文本, ref 百分比基准毫米
// 返回: float64 毫米长度, bool 是否有效
func parseSVGLengthMM(raw string, ref float64) (float64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	unit := ""
	numStr := s
	for _, suf := range []string{"mm", "cm", "in", "pt", "pc", "px", "%"} {
		if strings.HasSuffix(strings.ToLower(s), suf) {
			unit = suf
			numStr = strings.TrimSpace(s[:len(s)-len(suf)])
			break
		}
	}
	v, err := strconv.ParseFloat(numStr, 64)
	if err != nil || !finite(v) || v <= 0 {
		return 0, false
	}
	switch unit {
	case "mm":
		return v, true
	case "cm":
		return v * 10, true
	case "in":
		return v * 25.4, true
	case "pt":
		return v * 25.4 / 72.0, true
	case "pc":
		return v * 25.4 / 6.0, true
	case "%":
		if ref <= 0 {
			return 0, false
		}
		return ref * v / 100.0, true
	default:
		return v * svgDefaultPXToMM, true
	}
}

// parseSVGLengthUser 将SVG带单位的长度解析为用户坐标系数值
// 入参: raw 长度文本, ref 百分比或相对单位基准值
// 返回: float64 用户单位长度, bool 是否有效
func parseSVGLengthUser(raw string, ref float64) (float64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	unit := ""
	numStr := s
	for _, suf := range []string{"px", "pt", "mm", "cm", "in", "em", "rem", "%"} {
		if strings.HasSuffix(strings.ToLower(s), suf) {
			unit = suf
			numStr = strings.TrimSpace(s[:len(s)-len(suf)])
			break
		}
	}
	v, err := strconv.ParseFloat(numStr, 64)
	if err != nil || !finite(v) {
		return 0, false
	}
	switch unit {
	case "pt":
		return v * 96.0 / 72.0, true
	case "mm":
		return v / svgDefaultPXToMM, true
	case "cm":
		return (v * 10) / svgDefaultPXToMM, true
	case "in":
		return v * 96.0, true
	case "em", "rem":
		return v * max(ref, 12.0), true
	case "%":
		return ref * v / 100.0, true
	default:
		return v, true
	}
}

// parseSVGCoord 解析SVG元素坐标属性，支持像素数值与百分比
// 入参: raw 原始属性文本, ref 百分比基准
// 返回: float64 坐标数值
func parseSVGCoord(raw string, ref float64) float64 {
	v, ok := parseSVGLengthUser(raw, ref)
	if !ok {
		return 0
	}
	return v
}

// parseSVGNumberOrPercent 解析普通浮点数或百分比数值
// 入参: raw 原始文本, fallback 默认值, ref 百分比100%对应基准
// 返回: float64 解析结果
func parseSVGNumberOrPercent(raw string, fallback, ref float64) float64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	if strings.HasSuffix(s, "%") {
		v, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(s, "%")), 64)
		if err != nil || !finite(v) {
			return fallback
		}
		return ref * v / 100.0
	}
	return parseSVGFloat(s, fallback)
}

// parseSVGFloat 解析单个有限浮点数，失败时返回默认值
// 入参: raw 文本, fallback 默认值
// 返回: float64 浮点结果
func parseSVGFloat(raw string, fallback float64) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || !finite(v) {
		return fallback
	}
	return v
}

// parseSVGFloatList 提取文本中以空白或逗号分隔的全部浮点数序列
// 入参: raw 原始数值列表文本
// 返回: []float64 浮点数切片
func parseSVGFloatList(raw string) []float64 {
	var out []float64
	i := 0
	n := len(raw)
	for i < n {
		for i < n && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r' || raw[i] == ',') {
			i++
		}
		if i >= n {
			break
		}
		v, next, ok := scanSVGNumber(raw, i)
		if !ok {
			i++
			continue
		}
		out = append(out, v)
		i = next
	}
	return out
}

// scanSVGNumber 从指定偏移按SVG语法扫描单个浮点数（兼容符号与小数点紧连格式）
// 入参: s 源文本, pos 起始字节索引
// 返回: float64 数值, int 结束位置, bool 是否成功
func scanSVGNumber(s string, pos int) (float64, int, bool) {
	n := len(s)
	i := pos
	for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' || s[i] == ',') {
		i++
	}
	start := i
	if i < n && (s[i] == '+' || s[i] == '-') {
		i++
	}
	digits := 0
	for i < n && s[i] >= '0' && s[i] <= '9' {
		i++
		digits++
	}
	if i < n && s[i] == '.' {
		i++
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
			digits++
		}
	}
	if digits == 0 {
		return 0, pos, false
	}
	if i < n && (s[i] == 'e' || s[i] == 'E') {
		expPos := i
		i++
		if i < n && (s[i] == '+' || s[i] == '-') {
			i++
		}
		expDigits := 0
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
			expDigits++
		}
		if expDigits == 0 {
			i = expPos
		}
	}
	v, err := strconv.ParseFloat(s[start:i], 64)
	if err != nil || !finite(v) {
		return 0, pos, false
	}
	return v, i, true
}

// parseSVGTransform 解析SVG transform属性中的任意矩阵变换组合
// 入参: raw transform属性文本
// 返回: Matrix 合并后的2D仿射矩阵, error 语法错误
func parseSVGTransform(raw string) (Matrix, error) {
	m := IdentityMatrix()
	s := strings.TrimSpace(raw)
	for len(s) > 0 {
		open := strings.IndexByte(s, '(')
		if open < 0 {
			break
		}
		closeIdx := strings.IndexByte(s[open+1:], ')')
		if closeIdx < 0 {
			return Matrix{}, fmt.Errorf("invalid svg transform %q", raw)
		}
		fn := strings.ToLower(strings.Trim(strings.TrimSpace(s[:open]), ","))
		args := parseSVGFloatList(s[open+1 : open+1+closeIdx])
		s = strings.TrimSpace(s[open+2+closeIdx:])
		var step Matrix
		switch fn {
		case "matrix":
			if len(args) != 6 {
				continue
			}
			step = Matrix{a: args[0], b: args[1], c: args[2], d: args[3], e: args[4], f: args[5]}
		case "translate":
			if len(args) == 0 {
				continue
			}
			ty := 0.0
			if len(args) >= 2 {
				ty = args[1]
			}
			step = TranslationMatrix(args[0], ty)
		case "scale":
			if len(args) == 0 {
				continue
			}
			sy := args[0]
			if len(args) >= 2 {
				sy = args[1]
			}
			step = Matrix{a: args[0], d: sy}
		case "rotate":
			if len(args) == 0 {
				continue
			}
			rad := args[0] * math.Pi / 180
			cosA, sinA := math.Cos(rad), math.Sin(rad)
			rot := Matrix{a: cosA, b: sinA, c: -sinA, d: cosA}
			if len(args) >= 3 {
				step = TranslationMatrix(args[1], args[2]).Multiply(rot).Multiply(TranslationMatrix(-args[1], -args[2]))
			} else {
				step = rot
			}
		case "skewx":
			if len(args) == 0 {
				continue
			}
			step = Matrix{a: 1, c: math.Tan(args[0] * math.Pi / 180), d: 1}
		case "skewy":
			if len(args) == 0 {
				continue
			}
			step = Matrix{a: 1, b: math.Tan(args[0] * math.Pi / 180), d: 1}
		default:
			continue
		}
		m = m.Multiply(step)
	}
	return m, nil
}

// buildSVGRectPath 将<rect>及可选圆角rx/ry构造为GeometryPath
// 入参: attrs 元素属性, vb 视口范围
// 返回: GeometryPath 矩形路径
func buildSVGRectPath(attrs map[string]string, vb Box) GeometryPath {
	x := parseSVGCoord(attrs["x"], vb.W)
	y := parseSVGCoord(attrs["y"], vb.H)
	w := parseSVGCoord(attrs["width"], vb.W)
	h := parseSVGCoord(attrs["height"], vb.H)
	if w <= 0 || h <= 0 {
		return nil
	}
	rx, hasRX := parseSVGLengthUser(attrs["rx"], vb.W)
	ry, hasRY := parseSVGLengthUser(attrs["ry"], vb.H)
	if !hasRX && hasRY {
		rx = ry
	}
	if hasRX && !hasRY {
		ry = rx
	}
	rx = min(max(0, rx), w/2)
	ry = min(max(0, ry), h/2)
	if rx <= 0 || ry <= 0 {
		return GeometryPath{
			{Verb: GeometryMove, End: Point{X: x, Y: y}},
			{Verb: GeometryLine, End: Point{X: x + w, Y: y}},
			{Verb: GeometryLine, End: Point{X: x + w, Y: y + h}},
			{Verb: GeometryLine, End: Point{X: x, Y: y + h}},
			{Verb: GeometryClose},
		}
	}
	const k = 0.5522847498307936
	kx, ky := rx*k, ry*k
	return GeometryPath{
		{Verb: GeometryMove, End: Point{X: x + rx, Y: y}},
		{Verb: GeometryLine, End: Point{X: x + w - rx, Y: y}},
		{Verb: GeometryCubic, Control1: Point{X: x + w - rx + kx, Y: y}, Control2: Point{X: x + w, Y: y + ry - ky}, End: Point{X: x + w, Y: y + ry}},
		{Verb: GeometryLine, End: Point{X: x + w, Y: y + h - ry}},
		{Verb: GeometryCubic, Control1: Point{X: x + w, Y: y + h - ry + ky}, Control2: Point{X: x + w - rx + kx, Y: y + h}, End: Point{X: x + w - rx, Y: y + h}},
		{Verb: GeometryLine, End: Point{X: x + rx, Y: y + h}},
		{Verb: GeometryCubic, Control1: Point{X: x + rx - kx, Y: y + h}, Control2: Point{X: x, Y: y + h - ry + ky}, End: Point{X: x, Y: y + h - ry}},
		{Verb: GeometryLine, End: Point{X: x, Y: y + ry}},
		{Verb: GeometryCubic, Control1: Point{X: x, Y: y + ry - ky}, Control2: Point{X: x + rx - kx, Y: y}, End: Point{X: x + rx, Y: y}},
		{Verb: GeometryClose},
	}
}

// buildSVGCirclePath 将<circle>构造为4段高精度三次贝塞尔闭合路径
// 入参: attrs 元素属性, vb 视口范围
// 返回: GeometryPath 圆形路径
func buildSVGCirclePath(attrs map[string]string, vb Box) GeometryPath {
	cx := parseSVGCoord(attrs["cx"], vb.W)
	cy := parseSVGCoord(attrs["cy"], vb.H)
	r := parseSVGCoord(attrs["r"], math.Hypot(vb.W, vb.H)/math.Sqrt2)
	if r <= 0 {
		return nil
	}
	return buildEllipseCubicPath(cx, cy, r, r)
}

// buildSVGEllipsePath 将<ellipse>构造为4段高精度三次贝塞尔闭合路径
// 入参: attrs 元素属性, vb 视口范围
// 返回: GeometryPath 椭圆路径
func buildSVGEllipsePath(attrs map[string]string, vb Box) GeometryPath {
	cx := parseSVGCoord(attrs["cx"], vb.W)
	cy := parseSVGCoord(attrs["cy"], vb.H)
	rx := parseSVGCoord(attrs["rx"], vb.W)
	ry := parseSVGCoord(attrs["ry"], vb.H)
	if rx <= 0 || ry <= 0 {
		return nil
	}
	return buildEllipseCubicPath(cx, cy, rx, ry)
}

// buildEllipseCubicPath 用4段三次贝塞尔曲线构造轴对齐椭圆闭合路径
// 入参: cx/cy 圆心坐标, rx/ry 横纵半径
// 返回: GeometryPath 椭圆闭合路径
func buildEllipseCubicPath(cx, cy, rx, ry float64) GeometryPath {
	const k = 0.5522847498307936
	kx, ky := rx*k, ry*k
	return GeometryPath{
		{Verb: GeometryMove, End: Point{X: cx + rx, Y: cy}},
		{Verb: GeometryCubic, Control1: Point{X: cx + rx, Y: cy + ky}, Control2: Point{X: cx + kx, Y: cy + ry}, End: Point{X: cx, Y: cy + ry}},
		{Verb: GeometryCubic, Control1: Point{X: cx - kx, Y: cy + ry}, Control2: Point{X: cx - rx, Y: cy + ky}, End: Point{X: cx - rx, Y: cy}},
		{Verb: GeometryCubic, Control1: Point{X: cx - rx, Y: cy - ky}, Control2: Point{X: cx - kx, Y: cy - ry}, End: Point{X: cx, Y: cy - ry}},
		{Verb: GeometryCubic, Control1: Point{X: cx + kx, Y: cy - ry}, Control2: Point{X: cx + rx, Y: cy - ky}, End: Point{X: cx + rx, Y: cy}},
		{Verb: GeometryClose},
	}
}

// buildSVGLinePath 将<line>构造为直线段路径
// 入参: attrs 元素属性, vb 视口范围
// 返回: GeometryPath 直线路径
func buildSVGLinePath(attrs map[string]string, vb Box) GeometryPath {
	x1 := parseSVGCoord(attrs["x1"], vb.W)
	y1 := parseSVGCoord(attrs["y1"], vb.H)
	x2 := parseSVGCoord(attrs["x2"], vb.W)
	y2 := parseSVGCoord(attrs["y2"], vb.H)
	return GeometryPath{
		{Verb: GeometryMove, End: Point{X: x1, Y: y1}},
		{Verb: GeometryLine, End: Point{X: x2, Y: y2}},
	}
}

// buildSVGPolyPath 将<polyline>或<polygon>的points属性构造为折线或闭合多边形路径
// 入参: raw points属性文本, closed 是否闭合
// 返回: GeometryPath 折线或多边形路径
func buildSVGPolyPath(raw string, closed bool) GeometryPath {
	nums := parseSVGFloatList(raw)
	if len(nums) < 4 {
		return nil
	}
	out := make(GeometryPath, 0, len(nums)/2+1)
	out = append(out, GeometrySegment{Verb: GeometryMove, End: Point{X: nums[0], Y: nums[1]}})
	for i := 2; i+1 < len(nums); i += 2 {
		out = append(out, GeometrySegment{Verb: GeometryLine, End: Point{X: nums[i], Y: nums[i+1]}})
	}
	if closed {
		out = append(out, GeometrySegment{Verb: GeometryClose})
	}
	return out
}

// parseSVGPathData 完整解析SVG 1.1全部20种路径命令（含隐式重复与紧凑弧标志位）为GeometryPath
// 入参: d SVG路径d属性字符串
// 返回: GeometryPath 独立几何路径, error 语法错误
func parseSVGPathData(d string) (GeometryPath, error) {
	var out GeometryPath
	n := len(d)
	i := 0
	var cmd byte
	var cur, start, lastC2, lastQ1 Point
	var prevCmd byte
	skipSep := func() {
		for i < n && (d[i] == ' ' || d[i] == '\t' || d[i] == '\n' || d[i] == '\r' || d[i] == ',') {
			i++
		}
	}
	readNum := func() (float64, bool) {
		v, next, ok := scanSVGNumber(d, i)
		if !ok {
			return 0, false
		}
		i = next
		return v, true
	}
	readFlag := func() (bool, bool) {
		skipSep()
		if i >= n || (d[i] != '0' && d[i] != '1') {
			return false, false
		}
		flag := d[i] == '1'
		i++
		return flag, true
	}
	for {
		skipSep()
		if i >= n {
			break
		}
		ch := d[i]
		if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') {
			cmd = ch
			i++
		} else if cmd == 0 {
			return nil, fmt.Errorf("invalid svg path command at %d", i)
		}
		switch cmd {
		case 'M', 'm':
			x, ok1 := readNum()
			y, ok2 := readNum()
			if !ok1 || !ok2 {
				return out, nil
			}
			if cmd == 'm' {
				x += cur.X
				y += cur.Y
			}
			cur = Point{X: x, Y: y}
			start = cur
			out = append(out, GeometrySegment{Verb: GeometryMove, End: cur})
			prevCmd = cmd
			if cmd == 'M' {
				cmd = 'L'
			} else {
				cmd = 'l'
			}
		case 'L', 'l':
			x, ok1 := readNum()
			y, ok2 := readNum()
			if !ok1 || !ok2 {
				return out, nil
			}
			if cmd == 'l' {
				x += cur.X
				y += cur.Y
			}
			cur = Point{X: x, Y: y}
			out = append(out, GeometrySegment{Verb: GeometryLine, End: cur})
			prevCmd = cmd
		case 'H', 'h':
			x, ok := readNum()
			if !ok {
				return out, nil
			}
			if cmd == 'h' {
				x += cur.X
			}
			cur.X = x
			out = append(out, GeometrySegment{Verb: GeometryLine, End: cur})
			prevCmd = cmd
		case 'V', 'v':
			y, ok := readNum()
			if !ok {
				return out, nil
			}
			if cmd == 'v' {
				y += cur.Y
			}
			cur.Y = y
			out = append(out, GeometrySegment{Verb: GeometryLine, End: cur})
			prevCmd = cmd
		case 'C', 'c':
			x1, ok1 := readNum()
			y1, ok2 := readNum()
			x2, ok3 := readNum()
			y2, ok4 := readNum()
			x, ok5 := readNum()
			y, ok6 := readNum()
			if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 {
				return out, nil
			}
			if cmd == 'c' {
				x1, y1 = x1+cur.X, y1+cur.Y
				x2, y2 = x2+cur.X, y2+cur.Y
				x, y = x+cur.X, y+cur.Y
			}
			c1, c2, end := Point{X: x1, Y: y1}, Point{X: x2, Y: y2}, Point{X: x, Y: y}
			out = append(out, GeometrySegment{Verb: GeometryCubic, Control1: c1, Control2: c2, End: end})
			lastC2, cur, prevCmd = c2, end, cmd
		case 'S', 's':
			x2, ok1 := readNum()
			y2, ok2 := readNum()
			x, ok3 := readNum()
			y, ok4 := readNum()
			if !ok1 || !ok2 || !ok3 || !ok4 {
				return out, nil
			}
			c1 := cur
			if prevCmd == 'C' || prevCmd == 'c' || prevCmd == 'S' || prevCmd == 's' {
				c1 = Point{X: 2*cur.X - lastC2.X, Y: 2*cur.Y - lastC2.Y}
			}
			if cmd == 's' {
				x2, y2 = x2+cur.X, y2+cur.Y
				x, y = x+cur.X, y+cur.Y
			}
			c2, end := Point{X: x2, Y: y2}, Point{X: x, Y: y}
			out = append(out, GeometrySegment{Verb: GeometryCubic, Control1: c1, Control2: c2, End: end})
			lastC2, cur, prevCmd = c2, end, cmd
		case 'Q', 'q':
			x1, ok1 := readNum()
			y1, ok2 := readNum()
			x, ok3 := readNum()
			y, ok4 := readNum()
			if !ok1 || !ok2 || !ok3 || !ok4 {
				return out, nil
			}
			if cmd == 'q' {
				x1, y1 = x1+cur.X, y1+cur.Y
				x, y = x+cur.X, y+cur.Y
			}
			q1, end := Point{X: x1, Y: y1}, Point{X: x, Y: y}
			out = append(out, GeometrySegment{Verb: GeometryQuad, Control1: q1, End: end})
			lastQ1, cur, prevCmd = q1, end, cmd
		case 'T', 't':
			x, ok1 := readNum()
			y, ok2 := readNum()
			if !ok1 || !ok2 {
				return out, nil
			}
			q1 := cur
			if prevCmd == 'Q' || prevCmd == 'q' || prevCmd == 'T' || prevCmd == 't' {
				q1 = Point{X: 2*cur.X - lastQ1.X, Y: 2*cur.Y - lastQ1.Y}
			}
			if cmd == 't' {
				x, y = x+cur.X, y+cur.Y
			}
			end := Point{X: x, Y: y}
			out = append(out, GeometrySegment{Verb: GeometryQuad, Control1: q1, End: end})
			lastQ1, cur, prevCmd = q1, end, cmd
		case 'A', 'a':
			rx, ok1 := readNum()
			ry, ok2 := readNum()
			rot, ok3 := readNum()
			large, ok4 := readFlag()
			sweep, ok5 := readFlag()
			x, ok6 := readNum()
			y, ok7 := readNum()
			if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 {
				return out, nil
			}
			if cmd == 'a' {
				x += cur.X
				y += cur.Y
			}
			end := Point{X: x, Y: y}
			if rx == 0 || ry == 0 {
				out = append(out, GeometrySegment{Verb: GeometryLine, End: end})
			} else {
				out = append(out, GeometrySegment{
					Verb:     GeometryArc,
					RadiusX:  math.Abs(rx),
					RadiusY:  math.Abs(ry),
					Rotation: rot,
					Large:    large,
					Sweep:    sweep,
					End:      end,
				})
			}
			cur, prevCmd = end, cmd
		case 'Z', 'z':
			out = append(out, GeometrySegment{Verb: GeometryClose})
			cur, prevCmd, cmd = start, cmd, 0
		default:
			return nil, fmt.Errorf("unsupported svg path command %q", cmd)
		}
	}
	return out, nil
}

// pathEndTangents 提取路径首段出发点与切向、末段终点与切向，用于展开箭头标记
// 入参: p 原始路径
// 返回: Point 起点, Point 起切向, Point 终点, Point 末切向, bool 是否有效
func pathEndTangents(p GeometryPath) (Point, Point, Point, Point, bool) {
	if len(p) < 2 {
		return Point{}, Point{}, Point{}, Point{}, false
	}
	var startPt, endPt, startDir, endDir Point
	hasStart, hasEnd := false, false
	cur := Point{}
	for _, seg := range p {
		switch seg.Verb {
		case GeometryMove:
			cur = seg.End
			if !hasStart {
				startPt = cur
			}
		case GeometryLine:
			if !hasStart {
				startDir = Point{X: seg.End.X - cur.X, Y: seg.End.Y - cur.Y}
				hasStart = true
			}
			endDir = Point{X: seg.End.X - cur.X, Y: seg.End.Y - cur.Y}
			endPt = seg.End
			hasEnd = true
			cur = seg.End
		case GeometryQuad:
			if !hasStart {
				startDir = Point{X: seg.Control1.X - cur.X, Y: seg.Control1.Y - cur.Y}
				hasStart = true
			}
			endDir = Point{X: seg.End.X - seg.Control1.X, Y: seg.End.Y - seg.Control1.Y}
			endPt = seg.End
			hasEnd = true
			cur = seg.End
		case GeometryCubic:
			if !hasStart {
				startDir = Point{X: seg.Control1.X - cur.X, Y: seg.Control1.Y - cur.Y}
				hasStart = true
			}
			endDir = Point{X: seg.End.X - seg.Control2.X, Y: seg.End.Y - seg.Control2.Y}
			endPt = seg.End
			hasEnd = true
			cur = seg.End
		case GeometryArc:
			if !hasStart {
				startDir = Point{X: seg.End.X - cur.X, Y: seg.End.Y - cur.Y}
				hasStart = true
			}
			endDir = Point{X: seg.End.X - cur.X, Y: seg.End.Y - cur.Y}
			endPt = seg.End
			hasEnd = true
			cur = seg.End
		}
	}
	return startPt, startDir, endPt, endDir, hasStart && hasEnd
}

// collapseSVGTextSpace 折叠SVG文本节点中的连续空白字符并去除首尾空白
// 入参: s 原始文本
// 返回: string 规整后单行文本
func collapseSVGTextSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// clampAlphaByte 将0至1浮点不透明度映射为OFD 0至255整数Alpha
// 入参: v 浮点不透明度
// 返回: int 0至255整数Alpha
func clampAlphaByte(v float64) int {
	if !finite(v) {
		return 255
	}
	return int(math.Round(min(255, max(0, v*255))))
}

// firstNonEmpty 返回首个去除空白后非空的字符串
// 入参: values 候选字符串序列
// 返回: string 首个非空值
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// AddSVG 将SVG源码解析为原生OFD矢量复合图元并插入指定页面，单次提交计入一条撤销记录
// 入参: page 零基页面索引, box 目标毫米位置与尺寸（宽或高为0时按SVG固有比例推导）, svgData SVG字节, options 导入选项
// 返回: string 新建复合对象标识, error 校验、超集特性、缺字或提交错误
func (e *Editor) AddSVG(page int, box Box, svgData []byte, options SVGOptions) (string, error) {
	return e.AddSVGContext(context.Background(), page, box, svgData, options)
}

// AddSVGContext 带取消上下文将SVG源码解析为原生OFD矢量复合图元并插入指定页面
// 入参: ctx 取消Context, page 零基页面索引, box 目标毫米位置与尺寸, svgData SVG字节, options 导入选项
// 返回: string 新建复合对象标识, error 校验、超集特性、缺字或提交错误
func (e *Editor) AddSVGContext(ctx context.Context, page int, box Box, svgData []byte, options SVGOptions) (string, error) {
	if e == nil {
		return "", fmt.Errorf("editor is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !finite(box.X) || !finite(box.Y) || !finite(box.W) || !finite(box.H) || box.W < 0 || box.H < 0 {
		return "", fmt.Errorf("invalid svg target box")
	}
	root, viewBox, natWMM, natHMM, err := parseSVGDocument(svgData)
	if err != nil {
		return "", err
	}
	targetW, targetH := resolveSVGTargetSize(box.W, box.H, natWMM, natHMM)
	var id string
	err = e.Transaction(func(e *Editor) error {
		if _, err := e.page(page); err != nil {
			return err
		}
		defer e.bindPageIndex(page)()
		obj, err := e.buildSVGComposite(ctx, root, viewBox, Box{X: box.X, Y: box.Y, W: targetW, H: targetH}, options)
		if err != nil {
			return err
		}
		addedID, err := e.AddObject(page, obj)
		if err != nil {
			return err
		}
		id = addedID
		return nil
	})
	if err != nil {
		return "", e.enrichMissingGlyphError(err, "")
	}
	return id, nil
}

// buildSVGComposite 将已解析的SVG文档转换为可落盘的标准OFD复合对象并注册独立复合矢量资源
// 入参: ctx 取消Context, root SVG根节点, viewBox 用户视口, box 目标页面毫米框, options 导入选项
// 返回: GraphicObject 标准复合对象, error 转换、缺字或资源注册错误
func (e *Editor) buildSVGComposite(ctx context.Context, root *svgNode, viewBox, box Box, options SVGOptions) (GraphicObject, error) {
	conv := &svgConverter{
		ctx:         ctx,
		editor:      e,
		fontID:      strings.TrimSpace(options.Font),
		defs:        make(map[string]*svgNode),
		grads:       make(map[string]*svgGradient),
		clips:       make(map[string]*svgNode),
		markers:     make(map[string]*svgNode),
		viewBox:     viewBox,
		targetW:     box.W,
		targetH:     box.H,
		useStack:    make(map[string]bool),
		markerStack: make(map[string]bool),
	}
	conv.collectDefs(root)
	sx := box.W / max(viewBox.W, 1e-6)
	sy := box.H / max(viewBox.H, 1e-6)
	scale := min(sx, sy)
	offX := (box.W - viewBox.W*scale) / 2
	offY := (box.H - viewBox.H*scale) / 2
	rootMat := Matrix{a: scale, d: scale, e: offX - viewBox.X*scale, f: offY - viewBox.Y*scale}
	baseStyle := defaultSVGStyle()
	if err := conv.walkChildren(root, rootMat, baseStyle); err != nil {
		return GraphicObject{}, err
	}
	if len(conv.objects) == 0 {
		return GraphicObject{}, fmt.Errorf("svg contains no drawable vector objects")
	}
	if err := e.prepareSourceIDs(); err != nil {
		return GraphicObject{}, err
	}
	baseRGB, err := e.RGBColor(color.NRGBA{R: 0, G: 0, B: 0, A: 255})
	if err != nil {
		return GraphicObject{}, err
	}
	for i := range conv.objects {
		bindSVGObjectColors(&conv.objects[i], baseRGB.ColorSpace)
		if conv.objects[i].Type == "TextObject" && e.source != nil && len(e.pageScope) > 0 {
			mapped, _, err := e.promoteScopedResource(conv.objects[i].TextObject.Font, "Font", e.pageScope, nil, true, make(map[string]bool))
			if err != nil {
				return GraphicObject{}, err
			}
			conv.objects[i].TextObject.Font = mapped
		}
	}
	resourceID, err := e.addOwnedVector(ctx, conv.objects, box.W, box.H)
	if err != nil {
		return GraphicObject{}, err
	}
	return GraphicObject{
		Type: "CompositeObject",
		CompositeObject: &CompositeObject{
			ResourceID: resourceID,
			Boundary:   editorBoxString(box),
		},
	}, nil
}

// collectDefs 递归收集SVG文档中的id定义、渐变、裁切路径与箭头标记
// 入参: node 当前节点
func (c *svgConverter) collectDefs(node *svgNode) {
	if id := strings.TrimSpace(node.attrs["id"]); id != "" {
		c.defs[id] = node
		switch node.name {
		case "lineargradient", "radialgradient":
			c.grads[id] = parseSVGGradient(node)
		case "clippath":
			c.clips[id] = node
		case "marker":
			c.markers[id] = node
		}
	}
	for _, ch := range node.children {
		c.collectDefs(ch)
	}
}

// walkChildren 按绘制顺序遍历子节点并转换为OFD图元
// 入参: parent 父节点, mat 当前累积矩阵, parentStyle 父级继承样式
// 返回: error 转换或取消错误
func (c *svgConverter) walkChildren(parent *svgNode, mat Matrix, parentStyle svgStyle) error {
	for _, ch := range parent.children {
		if err := c.ctx.Err(); err != nil {
			return err
		}
		if err := c.walkNode(ch, mat, parentStyle); err != nil {
			return err
		}
	}
	return nil
}

// walkNode 处理单个SVG元素的样式继承、矩阵变换与图元发射
// 入参: node 当前元素, parentMat 父级变换矩阵, parentStyle 父级样式
// 返回: error 转换或缺字错误
func (c *svgConverter) walkNode(node *svgNode, parentMat Matrix, parentStyle svgStyle) error {
	switch node.name {
	case "defs", "title", "desc", "metadata", "lineargradient", "radialgradient", "clippath", "marker", "symbol", "#text":
		return nil
	}
	st, err := c.inheritStyle(node, parentStyle)
	if err != nil {
		return err
	}
	if st.hidden {
		return nil
	}
	mat := parentMat
	if tf := strings.TrimSpace(node.attrs["transform"]); tf != "" {
		local, err := parseSVGTransform(tf)
		if err != nil {
			return err
		}
		mat = mat.Multiply(local)
	}
	if st.clipPath != "" {
		nextClips := make([]svgClipRef, len(st.clipPaths), len(st.clipPaths)+1)
		copy(nextClips, st.clipPaths)
		st.clipPaths = append(nextClips, svgClipRef{id: st.clipPath, mat: mat})
		st.clipPath = ""
	}
	switch node.name {
	case "g", "a", "svg":
		if node.name == "svg" {
			tx := parseSVGCoord(node.attrs["x"], c.viewBox.W)
			ty := parseSVGCoord(node.attrs["y"], c.viewBox.H)
			if tx != 0 || ty != 0 {
				mat = mat.Multiply(TranslationMatrix(tx, ty))
			}
		}
		return c.walkChildren(node, mat, st)
	case "use":
		return c.emitUse(node, mat, st)
	case "path":
		path, err := parseSVGPathData(node.attrs["d"])
		if err != nil || len(path) == 0 {
			return err
		}
		return c.emitPath(path, mat, st)
	case "rect":
		path := buildSVGRectPath(node.attrs, c.viewBox)
		if len(path) == 0 {
			return nil
		}
		return c.emitPath(path, mat, st)
	case "circle":
		path := buildSVGCirclePath(node.attrs, c.viewBox)
		if len(path) == 0 {
			return nil
		}
		return c.emitPath(path, mat, st)
	case "ellipse":
		path := buildSVGEllipsePath(node.attrs, c.viewBox)
		if len(path) == 0 {
			return nil
		}
		return c.emitPath(path, mat, st)
	case "line":
		path := buildSVGLinePath(node.attrs, c.viewBox)
		if len(path) == 0 {
			return nil
		}
		return c.emitPath(path, mat, st)
	case "polyline":
		path := buildSVGPolyPath(node.attrs["points"], false)
		if len(path) == 0 {
			return nil
		}
		return c.emitPath(path, mat, st)
	case "polygon":
		path := buildSVGPolyPath(node.attrs["points"], true)
		if len(path) == 0 {
			return nil
		}
		return c.emitPath(path, mat, st)
	case "text":
		return c.emitText(node, mat, st)
	}
	return nil
}

// emitUse 展开<use>引用节点并防止循环引用
// 入参: node use元素, mat 当前矩阵, st 当前样式
// 返回: error 转换错误
func (c *svgConverter) emitUse(node *svgNode, mat Matrix, st svgStyle) error {
	ref := strings.TrimPrefix(strings.TrimSpace(firstNonEmpty(node.attrs["href"], node.attrs["xlink:href"])), "#")
	if ref == "" || c.useStack[ref] {
		return nil
	}
	target := c.defs[ref]
	if target == nil {
		return nil
	}
	c.useStack[ref] = true
	defer delete(c.useStack, ref)
	tx := parseSVGCoord(node.attrs["x"], c.viewBox.W)
	ty := parseSVGCoord(node.attrs["y"], c.viewBox.H)
	if tx != 0 || ty != 0 {
		mat = mat.Multiply(TranslationMatrix(tx, ty))
	}
	if target.name == "symbol" {
		return c.walkChildren(target, mat, st)
	}
	return c.walkNode(target, mat, st)
}

// emitPath 将GeometryPath经矩阵变换、渐变与裁切处理后输出为标准OFD PathObject及可选箭头标记
// 入参: rawPath SVG用户坐标系路径, mat 到目标毫米的变换矩阵, st 当前样式
// 返回: error 几何或渐变错误
func (c *svgConverter) emitPath(rawPath GeometryPath, mat Matrix, st svgStyle) error {
	doFill := !st.fill.none && st.fill.alpha*st.fillOpacity*st.opacity > 0.001
	doStroke := !st.stroke.none && st.strokeWidth > 0 && st.stroke.alpha*st.strokeOpacity*st.opacity > 0.001
	if !doFill && !doStroke {
		return nil
	}
	scaleFactor := math.Sqrt(math.Abs(mat.a*mat.d - mat.b*mat.c))
	if !finite(scaleFactor) || scaleFactor <= 0 {
		scaleFactor = 1
	}
	curves, err := rawPath.Curves(0.05 / max(scaleFactor, 1e-3))
	if err != nil {
		return err
	}
	transformed, err := curves.Transform(mat)
	if err != nil {
		return err
	}
	bounds, err := transformed.Bounds()
	if err != nil {
		return err
	}
	lineWidth := st.strokeWidth * scaleFactor
	pad := 0.0
	if doStroke {
		pad = max(lineWidth, 0.2) * 0.6
	}
	objBox := Box{
		X: bounds.X - pad,
		Y: bounds.Y - pad,
		W: max(0.1, bounds.W+pad*2),
		H: max(0.1, bounds.H+pad*2),
	}
	localPath, err := transformed.Transform(TranslationMatrix(-objBox.X, -objBox.Y))
	if err != nil {
		return err
	}
	abbr, err := localPath.OFD()
	if err != nil || abbr == "" {
		return err
	}
	pathObj := &PathObject{
		Boundary:        editorBoxString(objBox),
		AbbreviatedData: abbr,
		Fill:            &doFill,
		Stroke:          &doStroke,
		Rule:            st.fillRule,
	}
	if doFill {
		fc := c.buildFillColor(st.fill, st.fillOpacity*st.opacity, bounds, objBox, mat)
		pathObj.FillColor = &fc
	}
	if doStroke {
		sc := c.buildFillColor(st.stroke, st.strokeOpacity*st.opacity, bounds, objBox, mat)
		strokeColor := StrokeColor(sc)
		pathObj.StrokeColor = &strokeColor
		pathObj.LineWidth = max(0.05, lineWidth)
		pathObj.LineWidthSet = true
		pathObj.Cap = st.lineCap
		pathObj.Join = st.lineJoin
		if st.miterLimit > 0 {
			pathObj.MiterLimit = st.miterLimit
			pathObj.MiterLimitSet = true
		}
		if len(st.dashPattern) > 0 {
			parts := make([]string, len(st.dashPattern))
			for i, d := range st.dashPattern {
				parts[i] = ofdNumber(max(0.05, d*scaleFactor))
			}
			pathObj.DashPattern = strings.Join(parts, " ")
			pathObj.DashPatternSet = true
			if st.dashOffset != 0 {
				off := st.dashOffset * scaleFactor
				pathObj.DashOffset = &off
			}
		}
	}
	if len(st.clipPaths) > 0 {
		if clips, err := c.buildClips(st.clipPaths, objBox); err == nil && clips != nil {
			pathObj.Clips = clips
		}
	}
	c.objects = append(c.objects, GraphicObject{Type: "PathObject", PathObject: pathObj})
	if st.markerStart != "" || st.markerEnd != "" {
		if err := c.emitMarkers(rawPath, mat, st); err != nil {
			return err
		}
	}
	return nil
}

// emitMarkers 在路径首尾节点处按切线方向展开SVG <marker>箭头图元
// 入参: rawPath 原始用户坐标路径, mat 变换矩阵, st 当前样式
// 返回: error 展开错误
func (c *svgConverter) emitMarkers(rawPath GeometryPath, mat Matrix, st svgStyle) error {
	p0, dir0, p1, dir1, ok := pathEndTangents(rawPath)
	if !ok {
		return nil
	}
	place := func(markerID string, pt Point, dir Point, isStart bool) error {
		if markerID == "" || c.markerStack[markerID] || len(c.markerStack) >= 8 {
			return nil
		}
		mNode := c.markers[markerID]
		if mNode == nil {
			return nil
		}
		c.markerStack[markerID] = true
		defer delete(c.markerStack, markerID)
		refX := parseSVGFloat(mNode.attrs["refx"], 0)
		refY := parseSVGFloat(mNode.attrs["refy"], 0)
		mW := parseSVGFloat(mNode.attrs["markerwidth"], 3)
		mH := parseSVGFloat(mNode.attrs["markerheight"], 3)
		units := strings.TrimSpace(mNode.attrs["markerunits"])
		scaleUnit := st.strokeWidth
		if strings.EqualFold(units, "userSpaceOnUse") || scaleUnit <= 0 {
			scaleUnit = 1
		}
		orient := strings.TrimSpace(mNode.attrs["orient"])
		if isStart && strings.EqualFold(orient, "auto-start-reverse") {
			dir = Point{X: -dir.X, Y: -dir.Y}
		}
		angle := math.Atan2(dir.Y, dir.X)
		if orient != "" && !strings.EqualFold(orient, "auto") && !strings.EqualFold(orient, "auto-start-reverse") {
			if deg, err := strconv.ParseFloat(strings.TrimSuffix(orient, "deg"), 64); err == nil && finite(deg) {
				angle = deg * math.Pi / 180
			}
		}
		cosA, sinA := math.Cos(angle), math.Sin(angle)
		localMat := Matrix{a: cosA, b: sinA, c: -sinA, d: cosA, e: pt.X, f: pt.Y}
		vb, hasVB := parseSVGViewBox(mNode.attrs["viewbox"])
		if hasVB && vb.W > 0 && vb.H > 0 {
			sx := (mW * scaleUnit) / vb.W
			sy := (mH * scaleUnit) / vb.H
			localMat = localMat.Multiply(Matrix{a: sx, d: sy, e: -refX * sx, f: -refY * sy})
		} else {
			localMat = localMat.Multiply(Matrix{a: scaleUnit, d: scaleUnit, e: -refX * scaleUnit, f: -refY * scaleUnit})
		}
		mStyle := defaultSVGStyle()
		mStyle.fill = st.stroke
		if mStyle.fill.none {
			mStyle.fill = st.fill
		}
		mStyle.opacity = st.opacity
		return c.walkChildren(mNode, mat.Multiply(localMat), mStyle)
	}
	if st.markerStart != "" {
		if err := place(st.markerStart, p0, dir0, true); err != nil {
			return err
		}
	}
	if st.markerEnd != "" {
		if err := place(st.markerEnd, p1, dir1, false); err != nil {
			return err
		}
	}
	return nil
}

// buildFillColor 构造纯色或轴向/径向渐变OFD FillColor结构
// 入参: paint SVG画笔, opacity 综合不透明度, geomBounds 路径全局边界, objBox 对象包围盒, mat 变换矩阵
// 返回: FillColor OFD填充色
func (c *svgConverter) buildFillColor(paint svgPaint, opacity float64, geomBounds, objBox Box, mat Matrix) FillColor {
	alpha := clampAlphaByte(paint.alpha * opacity)
	if paint.urlID != "" {
		if g := c.resolveGradient(paint.urlID); g != nil && len(g.stops) >= 2 {
			if fc, ok := c.buildGradientFillColor(g, opacity, geomBounds, objBox, mat); ok {
				return fc
			}
		}
	}
	rgb := paint.rgb
	if rgb == "" {
		rgb = "0 0 0"
	}
	fc := FillColor{Value: rgb}
	if alpha < 255 {
		fc.Alpha = &alpha
	}
	return fc
}

// resolveGradient 沿xlink:href/href继承链解析渐变属性与色标
// 入参: id 渐变标识
// 返回: *svgGradient 合并后的渐变定义
func (c *svgConverter) resolveGradient(id string) *svgGradient {
	visited := make(map[string]bool)
	var chain []*svgGradient
	cur := id
	for cur != "" && !visited[cur] {
		visited[cur] = true
		g := c.grads[cur]
		if g == nil {
			break
		}
		chain = append(chain, g)
		cur = g.href
	}
	if len(chain) == 0 {
		return nil
	}
	merged := &svgGradient{kind: chain[0].kind, attrs: make(map[string]string)}
	for i := len(chain) - 1; i >= 0; i-- {
		for k, v := range chain[i].attrs {
			merged.attrs[k] = v
		}
		if len(chain[i].stops) > 0 {
			merged.stops = chain[i].stops
		}
	}
	return merged
}

// buildGradientFillColor 将SVG线性或径向渐变映射为OFD标准AxialShd或RadialShd
// 入参: g 合并后的渐变定义, opacity 综合不透明度, geomBounds 几何边界, objBox 对象包围盒, mat 变换矩阵
// 返回: FillColor 渐变填充色, bool 是否构造成功
func (c *svgConverter) buildGradientFillColor(g *svgGradient, opacity float64, geomBounds, objBox Box, mat Matrix) (FillColor, bool) {
	segments := make([]ShdSegment, 0, len(g.stops))
	prevOff := 0.0
	for _, s := range g.stops {
		off := min(1, max(prevOff, s.offset))
		prevOff = off
		a := clampAlphaByte(s.opacity * opacity)
		col := ShdColor{Value: s.rgb}
		if a < 255 {
			col.Alpha = &a
		}
		segments = append(segments, ShdSegment{Position: off, Color: col})
	}
	if len(segments) < 2 {
		return FillColor{}, false
	}
	userSpace := strings.EqualFold(strings.TrimSpace(g.attrs["gradientunits"]), "userSpaceOnUse")
	gradMat := IdentityMatrix()
	if tf := strings.TrimSpace(g.attrs["gradienttransform"]); tf != "" {
		if parsed, err := parseSVGTransform(tf); err == nil {
			gradMat = parsed
		}
	}
	mapPoint := func(px, py float64) (float64, float64) {
		if userSpace {
			tx, ty := mat.Multiply(gradMat).Transform(px, py)
			return tx - objBox.X, ty - objBox.Y
		}
		tx, ty := gradMat.Transform(px, py)
		return (geomBounds.X + tx*geomBounds.W) - objBox.X, (geomBounds.Y + ty*geomBounds.H) - objBox.Y
	}
	extend := "3"
	mapType := "Direct"
	switch strings.ToLower(strings.TrimSpace(g.attrs["spreadmethod"])) {
	case "repeat":
		mapType = "Repeat"
	case "reflect":
		mapType = "Reflect"
	}
	if g.kind == "lineargradient" {
		refW, refH := 1.0, 1.0
		if userSpace {
			refW, refH = c.viewBox.W, c.viewBox.H
		}
		x1 := parseSVGNumberOrPercent(g.attrs["x1"], 0, refW)
		y1 := parseSVGNumberOrPercent(g.attrs["y1"], 0, refH)
		x2 := parseSVGNumberOrPercent(g.attrs["x2"], refW, refW)
		y2 := parseSVGNumberOrPercent(g.attrs["y2"], 0, refH)
		sx, sy := mapPoint(x1, y1)
		ex, ey := mapPoint(x2, y2)
		mapUnit := 0.0
		if mapType == "Repeat" || mapType == "Reflect" {
			span := math.Hypot(ex-sx, ey-sy)
			if finite(span) && span > 1e-6 {
				mapUnit = span
			} else {
				mapType = "Direct"
			}
		}
		return FillColor{
			AxialShd: &AxialShd{
				MapType:    mapType,
				MapUnit:    mapUnit,
				Extend:     extend,
				StartPoint: fmt.Sprintf("%s %s", ofdNumber(sx), ofdNumber(sy)),
				EndPoint:   fmt.Sprintf("%s %s", ofdNumber(ex), ofdNumber(ey)),
				Segment:    segments,
			},
		}, true
	}
	refW, refH := 1.0, 1.0
	if userSpace {
		refW, refH = c.viewBox.W, c.viewBox.H
	}
	cx := parseSVGNumberOrPercent(g.attrs["cx"], 0.5*refW, refW)
	cy := parseSVGNumberOrPercent(g.attrs["cy"], 0.5*refH, refH)
	r := parseSVGNumberOrPercent(g.attrs["r"], 0.5*refW, refW)
	fx := parseSVGNumberOrPercent(g.attrs["fx"], cx, refW)
	fy := parseSVGNumberOrPercent(g.attrs["fy"], cy, refH)
	sx, sy := mapPoint(fx, fy)
	ex, ey := mapPoint(cx, cy)
	endR := r * max(geomBounds.W, geomBounds.H)
	if userSpace {
		scaleF := math.Sqrt(math.Abs(mat.a*mat.d - mat.b*mat.c))
		endR = r * max(scaleF, 1e-6)
	}
	effEndR := max(0.01, endR)
	mapUnit := 0.0
	if mapType == "Repeat" || mapType == "Reflect" {
		if finite(effEndR) && effEndR > 1e-6 {
			mapUnit = effEndR
		} else {
			mapType = "Direct"
		}
	}
	return FillColor{
		RadialShd: &RadialShd{
			MapType:     mapType,
			MapUnit:     mapUnit,
			Extend:      extend,
			StartPoint:  fmt.Sprintf("%s %s", ofdNumber(sx), ofdNumber(sy)),
			StartRadius: 0,
			EndPoint:    fmt.Sprintf("%s %s", ofdNumber(ex), ofdNumber(ey)),
			EndRadius:   effEndR,
			Segment:     segments,
		},
	}, true
}

// buildClips 将累积的SVG <clipPath>引用链转换为OFD标准Clips裁剪结构
// 入参: clipRefs 生效裁切引用链, objBox 当前对象包围盒
// 返回: *Clips OFD裁剪结构, error 转换错误
func (c *svgConverter) buildClips(clipRefs []svgClipRef, objBox Box) (*Clips, error) {
	var clips []Clip
	for _, ref := range clipRefs {
		node := c.clips[ref.id]
		if node == nil {
			continue
		}
		var areas []ClipArea
		for _, ch := range node.children {
			var p GeometryPath
			var err error
			switch ch.name {
			case "path":
				p, err = parseSVGPathData(ch.attrs["d"])
			case "rect":
				p = buildSVGRectPath(ch.attrs, c.viewBox)
			case "circle":
				p = buildSVGCirclePath(ch.attrs, c.viewBox)
			case "ellipse":
				p = buildSVGEllipsePath(ch.attrs, c.viewBox)
			case "polygon":
				p = buildSVGPolyPath(ch.attrs["points"], true)
			}
			if err != nil || len(p) == 0 {
				continue
			}
			cm := ref.mat
			if tf := strings.TrimSpace(ch.attrs["transform"]); tf != "" {
				if local, tErr := parseSVGTransform(tf); tErr == nil {
					cm = cm.Multiply(local)
				}
			}
			sf := math.Sqrt(math.Abs(cm.a*cm.d - cm.b*cm.c))
			if !finite(sf) || sf <= 0 {
				sf = 1
			}
			curves, err := p.Curves(0.05 / max(sf, 1e-3))
			if err != nil {
				continue
			}
			shifted, err := curves.Transform(TranslationMatrix(-objBox.X, -objBox.Y).Multiply(cm))
			if err != nil {
				continue
			}
			abbr, err := shifted.OFD()
			if err != nil || abbr == "" {
				continue
			}
			fill := true
			areas = append(areas, ClipArea{
				Path: []PathObject{{
					Boundary:        editorBoxString(Box{W: objBox.W, H: objBox.H}),
					Fill:            &fill,
					AbbreviatedData: abbr,
				}},
			})
		}
		if len(areas) > 0 {
			clips = append(clips, Clip{Area: areas})
		}
	}
	if len(clips) == 0 {
		return nil, nil
	}
	return &Clips{Clip: clips}, nil
}

// ensureFont 解析并缓存SVG文字渲染所需的精确文档字体标识
// 返回: string 文档字体标识, FontMetrics 字体度量, error 字体不可用错误
func (c *svgConverter) ensureFont() (string, FontMetrics, error) {
	if c.fontReady {
		m, err := c.editor.editorFont(c.fontID)
		return c.fontID, m, err
	}
	resolved, m, err := c.editor.resolveHeaderFooterBandFont(c.ctx, c.fontID, true)
	if err != nil {
		return "", nil, fmt.Errorf("svg text requires an available font: %w", err)
	}
	c.fontID = resolved
	c.fontReady = true
	return resolved, m, nil
}

// emitText 将SVG <text>及子<tspan>转换为原生可搜索、可旋转缩放的OFD TextObject
// 入参: node text节点, mat 变换矩阵, st 当前样式
// 返回: error 字体或排版错误
func (c *svgConverter) emitText(node *svgNode, mat Matrix, st svgStyle) error {
	if st.fill.none || st.fill.alpha*st.fillOpacity*st.opacity <= 0.001 {
		return nil
	}
	type textSeg struct {
		text  string
		x     float64
		y     float64
		hasX  bool
		hasY  bool
		dx    float64
		dy    float64
		style svgStyle
	}
	baseX := parseSVGCoord(node.attrs["x"], c.viewBox.W) + parseSVGCoord(node.attrs["dx"], c.viewBox.W)
	baseY := parseSVGCoord(node.attrs["y"], c.viewBox.H) + parseSVGCoord(node.attrs["dy"], c.viewBox.H)
	var segs []textSeg
	if len(node.children) == 0 {
		if t := collapseSVGTextSpace(node.text); t != "" {
			segs = append(segs, textSeg{text: t, x: baseX, y: baseY, hasX: true, hasY: true, style: st})
		}
	} else {
		if t := collapseSVGTextSpace(node.text); t != "" {
			segs = append(segs, textSeg{text: t, x: baseX, y: baseY, hasX: true, hasY: true, style: st})
		}
		for _, ch := range node.children {
			if ch.name == "#text" {
				if t := collapseSVGTextSpace(ch.text); t != "" {
					segs = append(segs, textSeg{text: t, style: st})
				}
				continue
			}
			if ch.name != "tspan" {
				continue
			}
			cst, err := c.inheritStyle(ch, st)
			if err != nil {
				return err
			}
			if cst.hidden {
				continue
			}
			t := collapseSVGTextSpace(ch.text)
			if t == "" {
				continue
			}
			_, hasX := ch.attrs["x"]
			_, hasY := ch.attrs["y"]
			segs = append(segs, textSeg{
				text:  t,
				x:     parseSVGCoord(ch.attrs["x"], c.viewBox.W),
				y:     parseSVGCoord(ch.attrs["y"], c.viewBox.H),
				hasX:  hasX,
				hasY:  hasY,
				dx:    parseSVGCoord(ch.attrs["dx"], c.viewBox.W),
				dy:    parseSVGCoord(ch.attrs["dy"], c.viewBox.H),
				style: cst,
			})
		}
	}
	if len(segs) == 0 {
		return nil
	}
	fontID, metrics, err := c.ensureFont()
	if err != nil {
		return err
	}
	upem := float64(max(metrics.UnitsPerEm(), 1))
	curX, curY := baseX, baseY
	for _, seg := range segs {
		if seg.hasX {
			curX = seg.x
		}
		if seg.hasY {
			curY = seg.y
		}
		curX += seg.dx
		curY += seg.dy
		runes := []rune(seg.text)
		var missing []rune
		advances := make([]float64, len(runes))
		totalW := 0.0
		fontSize := max(1e-3, seg.style.fontSize)
		scale := fontSize / upem
		for ri, r := range runes {
			gid := metrics.GlyphIndex(r)
			if gid == 0 {
				missing = append(missing, r)
				continue
			}
			adv := float64(metrics.GlyphAdvance(gid)) * scale
			advances[ri] = adv
			totalW += adv
		}
		if err := missingGlyphError(fontID, missing); err != nil {
			return err
		}
		startX := curX
		switch seg.style.textAnchor {
		case "middle":
			startX -= totalW / 2
		case "end":
			startX -= totalW
		}
		baselineY := curY
		switch seg.style.dominantBaseline {
		case "middle", "central":
			baselineY += fontSize * 0.35
		case "hanging", "text-before-edge":
			baselineY += fontSize * 0.82
		}
		ascent := fontSize * 0.88
		descent := fontSize * 0.25
		localBox := Box{
			X: startX,
			Y: baselineY - ascent,
			W: max(0.2, totalW),
			H: max(0.2, ascent+descent),
		}
		worldBox := mat.TransformBox(localBox)
		worldBox.W = max(0.2, worldBox.W)
		worldBox.H = max(0.2, worldBox.H)
		textCTM := TranslationMatrix(-worldBox.X, -worldBox.Y).Multiply(mat)
		deltaParts := make([]string, 0, max(0, len(advances)-1))
		for ri := 0; ri+1 < len(advances); ri++ {
			deltaParts = append(deltaParts, ofdNumber(advances[ri]))
		}
		alpha := clampAlphaByte(seg.style.fill.alpha * seg.style.fillOpacity * seg.style.opacity)
		fc := FillColor{Value: firstNonEmpty(seg.style.fill.rgb, "0 0 0")}
		if alpha < 255 {
			fc.Alpha = &alpha
		}
		weight := 400
		if seg.style.bold {
			weight = 700
		}
		textObj := &TextObject{
			Boundary:  editorBoxString(worldBox),
			CTM:       textCTM.String(),
			Font:      fontID,
			Size:      fontSize,
			Weight:    weight,
			Italic:    seg.style.italic,
			FillColor: &fc,
			TextCode: []TextCode{{
				X:      ofdNumber(startX),
				Y:      ofdNumber(baselineY),
				DeltaX: strings.Join(deltaParts, " "),
				Value:  escapeOFDText(seg.text),
			}},
		}
		if len(seg.style.clipPaths) > 0 {
			if clips, err := c.buildClips(seg.style.clipPaths, worldBox); err == nil && clips != nil {
				textObj.Clips = clips
			}
		}
		c.objects = append(c.objects, GraphicObject{Type: "TextObject", TextObject: textObj})
		curX = startX + totalW
	}
	return nil
}

// inheritStyle 按SVG演示属性与内联style规则从父级样式推导当前节点样式
// 入参: node 当前元素, parent 父级样式
// 返回: svgStyle 当前样式, error 解析错误
func (c *svgConverter) inheritStyle(node *svgNode, parent svgStyle) (svgStyle, error) {
	st := parent
	st.clipPath = ""
	attrs := mergedSVGStyleAttrs(node)
	if strings.EqualFold(attrs["display"], "none") || strings.EqualFold(attrs["visibility"], "hidden") {
		st.hidden = true
		return st, nil
	}
	if v, ok := attrs["color"]; ok && v != "" {
		if p := parseSVGPaint(v, st.color); !p.none && !p.current && p.rgb != "" {
			st.color = p.rgb
		}
	}
	if v, ok := attrs["opacity"]; ok && v != "" {
		st.opacity *= min(1, max(0, parseSVGFloat(v, 1)))
	}
	if v, ok := attrs["fill"]; ok && v != "" {
		st.fill = parseSVGPaint(v, st.color)
	}
	if v, ok := attrs["fill-opacity"]; ok && v != "" {
		st.fillOpacity = min(1, max(0, parseSVGFloat(v, 1)))
	}
	if v, ok := attrs["fill-rule"]; ok && v != "" {
		if strings.EqualFold(v, "evenodd") {
			st.fillRule = "Even-Odd"
		} else {
			st.fillRule = "NonZero"
		}
	}
	if v, ok := attrs["stroke"]; ok && v != "" {
		st.stroke = parseSVGPaint(v, st.color)
	}
	if v, ok := attrs["stroke-opacity"]; ok && v != "" {
		st.strokeOpacity = min(1, max(0, parseSVGFloat(v, 1)))
	}
	if v, ok := attrs["stroke-width"]; ok && v != "" {
		if w, ok := parseSVGLengthUser(v, c.viewBox.W); ok && w >= 0 {
			st.strokeWidth = w
		}
	}
	if v, ok := attrs["stroke-linecap"]; ok && v != "" {
		switch strings.ToLower(v) {
		case "round":
			st.lineCap = "Round"
		case "square":
			st.lineCap = "Square"
		default:
			st.lineCap = "Butt"
		}
	}
	if v, ok := attrs["stroke-linejoin"]; ok && v != "" {
		switch strings.ToLower(v) {
		case "round":
			st.lineJoin = "Round"
		case "bevel":
			st.lineJoin = "Bevel"
		default:
			st.lineJoin = "Miter"
		}
	}
	if v, ok := attrs["stroke-miterlimit"]; ok && v != "" {
		if ml := parseSVGFloat(v, 4); ml > 0 {
			st.miterLimit = ml
		}
	}
	if v, ok := attrs["stroke-dasharray"]; ok && v != "" {
		if strings.EqualFold(v, "none") {
			st.dashPattern = nil
		} else {
			st.dashPattern = parseSVGFloatList(v)
		}
	}
	if v, ok := attrs["stroke-dashoffset"]; ok && v != "" {
		st.dashOffset = parseSVGFloat(v, 0)
	}
	if v, ok := attrs["font-size"]; ok && v != "" {
		if sz, ok := parseSVGLengthUser(v, st.fontSize); ok && sz > 0 {
			st.fontSize = sz
		}
	}
	if v, ok := attrs["font-weight"]; ok && v != "" {
		low := strings.ToLower(v)
		if low == "bold" || low == "bolder" {
			st.bold = true
		} else if low == "normal" || low == "lighter" {
			st.bold = false
		} else if w, err := strconv.Atoi(low); err == nil {
			st.bold = w >= 600
		}
	}
	if v, ok := attrs["font-style"]; ok && v != "" {
		low := strings.ToLower(v)
		st.italic = low == "italic" || low == "oblique"
	}
	if v, ok := attrs["text-anchor"]; ok && v != "" {
		st.textAnchor = strings.ToLower(v)
	}
	if v, ok := attrs["dominant-baseline"]; ok && v != "" {
		st.dominantBaseline = strings.ToLower(v)
	}
	if v, ok := attrs["marker-start"]; ok {
		st.markerStart = parseSVGURLRef(v)
	}
	if v, ok := attrs["marker-end"]; ok {
		st.markerEnd = parseSVGURLRef(v)
	}
	if v, ok := attrs["clip-path"]; ok {
		st.clipPath = parseSVGURLRef(v)
	}
	if st.fill.current {
		st.fill.rgb = st.color
	}
	if st.stroke.current {
		st.stroke.rgb = st.color
	}
	return st, nil
}
