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
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"image"
	"image/color"
	"maps"
	"math"
	"slices"
	"strings"
)

// GradientStop 定义渐变色标偏移与颜色（支持#RGB/#RGBA/#RRGGBB/#RRGGBBAA或OFD RGB/RGBA）
type GradientStop struct {
	Offset float64 `json:"offset"`
	Color  string  `json:"color"`
}

// Gradient 定义线性或径向标准OFD矢量渐变填充，支持角度与色标透明度
type Gradient struct {
	Type  string         `json:"type,omitempty"`
	Angle float64        `json:"angle,omitempty"`
	Stops []GradientStop `json:"stops"`
}

// PatternStyle 图案尺寸、步进和变换增量，nil字段保持原值，单位为毫米
type PatternStyle struct {
	Width  *float64
	Height *float64
	XStep  *float64
	YStep  *float64
	CTM    *string
}

// editorValidation 保存同次对象校验的引用路径及已验证几何，允许共享但拒绝循环
type editorValidation struct {
	*Editor
	patterns   map[*Pattern]bool
	composites map[string]bool
	vectors    map[string]bool
	paths      map[string]bool
}

// parseColorRGBA 解析#RGB/#RGBA/#RRGGBB/#RRGGBBAA或OFD RGB/RGBA空格色值为非预乘RGBA
// 入参: raw 原始颜色文本
// 返回: color.NRGBA 非预乘颜色, bool 是否解析成功
func parseColorRGBA(raw string) (color.NRGBA, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return color.NRGBA{}, false
	}
	if strings.HasPrefix(s, "#") {
		hexStr := s[1:]
		switch len(hexStr) {
		case 3:
			hexStr = string([]byte{hexStr[0], hexStr[0], hexStr[1], hexStr[1], hexStr[2], hexStr[2], 'f', 'f'})
		case 4:
			hexStr = string([]byte{hexStr[0], hexStr[0], hexStr[1], hexStr[1], hexStr[2], hexStr[2], hexStr[3], hexStr[3]})
		case 6:
			hexStr += "ff"
		case 8:
		default:
			return color.NRGBA{}, false
		}
		b, err := hex.DecodeString(hexStr)
		if err != nil || len(b) != 4 {
			return color.NRGBA{}, false
		}
		return color.NRGBA{R: b[0], G: b[1], B: b[2], A: b[3]}, true
	}
	fields := strings.Fields(s)
	if len(fields) != 3 && len(fields) != 4 {
		return color.NRGBA{}, false
	}
	values, err := creationNumbers(s, len(fields))
	if err != nil {
		return color.NRGBA{}, false
	}
	for _, v := range values {
		if v < 0 || v > 255 {
			return color.NRGBA{}, false
		}
	}
	a := uint8(255)
	if len(values) == 4 {
		a = uint8(math.Round(values[3]))
	}
	return color.NRGBA{R: uint8(math.Round(values[0])), G: uint8(math.Round(values[1])), B: uint8(math.Round(values[2])), A: a}, true
}

// formatOFDRGBA 将非预乘RGBA格式化为OFD空格RGB（不透明）或RGBA（半透明）文本
// 入参: c 非预乘颜色
// 返回: string 规整颜色文本
func formatOFDRGBA(c color.NRGBA) string {
	if c.A == 255 {
		return fmt.Sprintf("%d %d %d", c.R, c.G, c.B)
	}
	return fmt.Sprintf("%d %d %d %d", c.R, c.G, c.B, c.A)
}

// validateRGBAColor 校验三或四分量OFD空格RGB/RGBA颜色字符串
// 入参: value 颜色文本
// 返回: error 格式或越界错误
func validateRGBAColor(value string) error {
	fields := strings.Fields(value)
	if len(fields) != 3 && len(fields) != 4 {
		return fmt.Errorf("color requires 3 RGB or 4 RGBA components")
	}
	values, err := creationNumbers(value, len(fields))
	if err != nil {
		return fmt.Errorf("invalid color components: %w", err)
	}
	for _, component := range values {
		if component < 0 || component > 255 {
			return fmt.Errorf("color components must be between 0 and 255")
		}
	}
	return nil
}

// fillColorFromString 将支持RGBA透明度的颜色文本转换为标准OFD FillColor
// 入参: raw 颜色文本
// 返回: *FillColor 标准填充色
func fillColorFromString(raw string) *FillColor {
	if c, ok := parseColorRGBA(raw); ok {
		fc := &FillColor{Value: fmt.Sprintf("%d %d %d", c.R, c.G, c.B)}
		if c.A < 255 {
			a := int(c.A)
			fc.Alpha = &a
		}
		return fc
	}
	return &FillColor{Value: raw}
}

// strokeColorFromString 将支持RGBA透明度的颜色文本转换为标准OFD StrokeColor
// 入参: raw 颜色文本
// 返回: *StrokeColor 标准描边色
func strokeColorFromString(raw string) *StrokeColor {
	fc := fillColorFromString(raw)
	sc := StrokeColor(*fc)
	return &sc
}

// isStandardRGBColorSpace 判断颜色空间是否为无配置文件且无调色板的8位标准RGB
// 入参: space 颜色空间定义
// 返回: bool 是否为标准8位RGB
func isStandardRGBColorSpace(space *ColorSpace) bool {
	return space != nil && strings.EqualFold(space.Type, "RGB") && space.Profile == "" && (space.BitsPerComponent == 0 || space.BitsPerComponent == 8) && len(space.Palette) == 0
}

// collectPaintReferences 收集纯色、渐变和图案引用的资源
// 入参: paint 绘制颜色, used 引用集合
func collectPaintReferences(paint *FillColor, used map[string]bool) {
	if paint == nil {
		return
	}
	used[paint.ColorSpace] = true
	var segments []ShdSegment
	if paint.AxialShd != nil {
		segments = paint.AxialShd.Segment
	}
	if paint.RadialShd != nil {
		segments = paint.RadialShd.Segment
	}
	for _, segment := range segments {
		used[segment.Color.ColorSpace] = true
	}
	var points []ShdPoint
	var back *ShdColor
	if node := paint.GouraudShd; node != nil {
		points, back = node.Point, node.BackColor
	}
	if node := paint.LaGouraudShd; node != nil {
		points, back = node.Point, node.BackColor
	}
	for _, point := range points {
		used[point.Color.ColorSpace] = true
	}
	if back != nil {
		used[back.ColorSpace] = true
	}
	if paint.Pattern != nil {
		used[paint.Pattern.CellContent.Thumbnail] = true
		for object := range paint.Pattern.CellContent.objects() {
			collectObjectReferences(object, used)
		}
	}
}

// collectObjectReferences 收集对象和嵌套绘制内容引用的资源
// 入参: object 图形对象, used 引用集合
func collectObjectReferences(object GraphicObject, used map[string]bool) {
	var clips *Clips
	var actions []Action
	switch object.Type {
	case "TextObject", "Text":
		used[object.TextObject.Font], used[object.TextObject.DrawParam] = true, true
		collectPaintReferences(object.TextObject.FillColor, used)
		collectPaintReferences((*FillColor)(object.TextObject.StrokeColor), used)
		clips = object.TextObject.Clips
		actions = object.TextObject.Actions
	case "PathObject", "Path":
		used[object.PathObject.DrawParam] = true
		collectPaintReferences(object.PathObject.FillColor, used)
		collectPaintReferences((*FillColor)(object.PathObject.StrokeColor), used)
		clips = object.PathObject.Clips
		actions = object.PathObject.Actions
	case "ImageObject":
		used[object.ImageObject.ResourceID], used[object.ImageObject.ImageMask] = true, true
		used[object.ImageObject.Substitution], used[object.ImageObject.DrawParam] = true, true
		if object.ImageObject.Border != nil {
			collectPaintReferences((*FillColor)(object.ImageObject.Border.BorderColor), used)
		}
		clips = object.ImageObject.Clips
		actions = object.ImageObject.Actions
	case "CompositeObject":
		collectCompositeReferences(*object.CompositeObject, used)
		actions = object.CompositeObject.Actions
	}
	collectActionReferences(actions, used)
	if clips == nil {
		return
	}
	for _, clip := range clips.Clip {
		for _, area := range clip.Area {
			used[area.DrawParam] = true
			for i := range area.Path {
				collectObjectReferences(GraphicObject{Type: "Path", PathObject: &area.Path[i]}, used)
			}
			for i := range area.Text {
				collectObjectReferences(GraphicObject{Type: "Text", TextObject: &area.Text[i]}, used)
			}
		}
	}
}

// validatePatternStyle 校验图案布局增量的尺寸、步进及变换矩阵
// 入参: style 图案布局增量
// 返回: error 校验错误
func validatePatternStyle(style PatternStyle) error {
	for _, size := range []*float64{style.Width, style.Height} {
		if size != nil && (!finite(*size) || *size <= 0) {
			return fmt.Errorf("pattern dimensions must be positive and finite")
		}
	}
	for _, step := range []*float64{style.XStep, style.YStep} {
		if step != nil && (!finite(*step) || *step < 0) {
			return fmt.Errorf("pattern steps must be nonnegative and finite")
		}
	}
	if style.CTM != nil && *style.CTM != "" {
		if _, err := creationNumbers(*style.CTM, 6); err != nil {
			return err
		}
	}
	return nil
}

// applyPatternStyle 将已校验的图案布局增量应用到目标底纹，保留单元内容与扩展属性
// 入参: pattern 目标底纹指针, style 图案布局增量
func applyPatternStyle(pattern *Pattern, style PatternStyle) {
	for _, pair := range []struct{ value, target *float64 }{{style.Width, &pattern.Width}, {style.Height, &pattern.Height}, {style.XStep, &pattern.XStep}, {style.YStep, &pattern.YStep}} {
		if pair.value != nil {
			*pair.target = *pair.value
		}
	}
	if style.CTM != nil {
		pattern.CTM = *style.CTM
	}
}

// Validate 校验渐变类型、角度与色标列表合法性
// 返回: error 校验错误
func (g Gradient) Validate() error {
	kind := strings.ToLower(strings.TrimSpace(g.Type))
	if kind != "" && kind != "linear" && kind != "radial" {
		return fmt.Errorf("unsupported gradient type %q", g.Type)
	}
	if !finite(g.Angle) {
		return fmt.Errorf("gradient angle must be finite")
	}
	if len(g.Stops) < 2 {
		return fmt.Errorf("gradient requires at least 2 stops")
	}
	for i, stop := range g.Stops {
		if !finite(stop.Offset) || stop.Offset < 0 || stop.Offset > 1 {
			return fmt.Errorf("gradient stop %d offset must be between 0 and 1", i)
		}
		if _, ok := parseColorRGBA(stop.Color); !ok {
			return fmt.Errorf("gradient stop %d has invalid color %q", i, stop.Color)
		}
	}
	return nil
}

// GradientFillColor 按局部包围盒构造标准OFD线性或径向渐变填充色并绑定有效RGB颜色空间
// 入参: box 局部坐标包围盒（毫米）, gradient 渐变定义
// 返回: *FillColor 标准渐变填充色, error 参数或颜色空间错误
func (e *Editor) GradientFillColor(box Box, gradient Gradient) (*FillColor, error) {
	if err := gradient.Validate(); err != nil {
		return nil, err
	}
	if !finite(box.X) || !finite(box.Y) || !finite(box.W) || !finite(box.H) || box.W <= 0 || box.H <= 0 {
		return nil, fmt.Errorf("gradient target box must have positive finite dimensions")
	}
	baseColor, err := e.RGBColor(color.NRGBA{R: 0, G: 0, B: 0, A: 255})
	if err != nil {
		return nil, err
	}
	stops := slices.Clone(gradient.Stops)
	slices.SortStableFunc(stops, func(a, b GradientStop) int { return cmp.Compare(a.Offset, b.Offset) })
	segments := make([]ShdSegment, 0, len(stops))
	for _, stop := range stops {
		c, _ := parseColorRGBA(stop.Color)
		shdColor := ShdColor{Value: fmt.Sprintf("%d %d %d", c.R, c.G, c.B), ColorSpace: baseColor.ColorSpace}
		if c.A < 255 {
			a := int(c.A)
			shdColor.Alpha = &a
		}
		segments = append(segments, ShdSegment{Position: stop.Offset, Color: shdColor})
	}
	cx, cy := box.X+box.W/2, box.Y+box.H/2
	if strings.EqualFold(strings.TrimSpace(gradient.Type), "radial") {
		rEnd := max(0.01, math.Hypot(box.W/2, box.H/2))
		return &FillColor{
			RadialShd: &RadialShd{
				MapType:     "Direct",
				StartPoint:  fmt.Sprintf("%s %s", ofdNumber(cx), ofdNumber(cy)),
				StartRadius: 0,
				EndPoint:    fmt.Sprintf("%s %s", ofdNumber(cx), ofdNumber(cy)),
				EndRadius:   rEnd,
				Extend:      "3",
				Segment:     segments,
			},
		}, nil
	}
	rad := gradient.Angle * math.Pi / 180
	dx, dy := math.Cos(rad), math.Sin(rad)
	halfSpan := (math.Abs(dx)*box.W + math.Abs(dy)*box.H) / 2
	x1, y1 := cx-dx*halfSpan, cy-dy*halfSpan
	x2, y2 := cx+dx*halfSpan, cy+dy*halfSpan
	return &FillColor{
		AxialShd: &AxialShd{
			MapType:    "Direct",
			StartPoint: fmt.Sprintf("%s %s", ofdNumber(x1), ofdNumber(y1)),
			EndPoint:   fmt.Sprintf("%s %s", ofdNumber(x2), ofdNumber(y2)),
			Extend:     "3",
			Segment:    segments,
		},
	}, nil
}

// AddColorSpace 注册颜色空间和可选ICC快照，相同配置共用文件，ID与Profile由库生成
// 入参: space 模型、位深和调色板, profile ICC文件，无配置时为nil
// 返回: string 资源标识, error 定义或配置错误
func (e *Editor) AddColorSpace(space ColorSpace, profile []byte) (string, error) {
	space.ID, space.Profile, space.profile = "", "", nil
	space.Type = strings.ToUpper(space.Type)
	count := map[string]int{"GRAY": 1, "RGB": 3, "CMYK": 4}[space.Type]
	if count == 0 {
		return "", fmt.Errorf("unsupported color space %q", space.Type)
	}
	if space.BitsPerComponent == 0 {
		space.BitsPerComponent = 8
	}
	if !slices.Contains([]int{1, 2, 4, 8, 16}, space.BitsPerComponent) {
		return "", fmt.Errorf("unsupported color depth %d", space.BitsPerComponent)
	}
	limit := 1<<space.BitsPerComponent - 1
	for _, entry := range space.Palette {
		fields := strings.Fields(entry)
		if len(fields) != count {
			return "", fmt.Errorf("expected %d palette components", count)
		}
		for _, field := range fields {
			value, err := parseColorComponent(field)
			if err != nil || value < 0 || value > limit {
				return "", fmt.Errorf("invalid palette component %q", field)
			}
		}
	}
	var key editorResourceKey
	if len(profile) != 0 {
		key = editorResourceKey{checksum: sha256.Sum256(profile), index: -1, kind: "ColorSpace/" + space.Type}
		if id := e.resourceID[key]; id != "" {
			for _, resource := range e.resources {
				if resource.space != nil && resource.space.ID == id && bytes.Equal(resource.data, profile) {
					space.profile, space.Profile = resource.space.profile, resource.space.Profile
					break
				}
			}
			if space.Profile == "" {
				resource := e.registeredResource(id)
				if resource.space != nil && resource.space.Type == space.Type {
					space.Profile = "/" + resource.name
				}
			}
		}
		if space.profile == nil {
			var err error
			space.profile, err = parseColorProfile(space.Type, profile)
			if err != nil {
				return "", err
			}
		}
	}
	if err := e.prepareSourceIDs(); err != nil {
		return "", err
	}
	spaceID, err := e.nextID()
	if err != nil {
		return "", err
	}
	space.ID = spaceID
	space.Palette = slices.Clone(space.Palette)
	resource := editorResource{space: &space, pinned: true}
	if space.profile != nil && space.Profile == "" {
		resource.name = e.packageName("Res/ColorSpaces/ColorSpace_" + space.ID + ".icc")
		resource.data = bytes.Clone(profile)
		space.Profile = "/" + resource.name
		e.resourceID[key] = space.ID
	}
	e.resources = append(e.resources, resource)
	return space.ID, nil
}

// GradientStops 解析当前文档的渐变分段，保留顺序并合并透明度
// 入参: segments 渐变分段, alpha 外层透明度
// 返回: []ColorStop 后端无关的渐变色标, error 颜色解析错误
func (e *Editor) GradientStops(segments []ShdSegment, alpha *int) ([]ColorStop, error) {
	positions := gradientPositions(segments)
	stops := make([]ColorStop, len(segments))
	for i, segment := range segments {
		c, err := e.Color(&FillColor{Value: segment.Color.Value, Index: segment.Color.Index, ColorSpace: segment.Color.ColorSpace, Alpha: mergeAlpha(segment.Color.Alpha, alpha)})
		if err != nil {
			return nil, err
		}
		stops[i] = ColorStop{Offset: positions[i], Color: colorToRGBA(c)}
	}
	return stops, nil
}

// StylePatterns 修改已有图案布局，保留单元内容、资源引用和未知扩展
// 入参: page 页面索引, ids 对象标识, stroke 是否修改描边, style 图案布局增量
// 返回: error 错误信息
func (e *Editor) StylePatterns(page int, ids []string, stroke bool, style PatternStyle) error {
	if err := validatePatternStyle(style); err != nil {
		return err
	}
	objects, indexes, err := e.selectedObjects(page, ids)
	if err != nil {
		return err
	}
	defer e.bindPageIndex(page)()
	for i := range objects {
		objects[i] = cloneEditorData(objects[i])
		object := &objects[i]
		var fill *FillColor
		var draw string
		switch object.Type {
		case "TextObject":
			draw = object.TextObject.DrawParam
			fill = object.TextObject.FillColor
			if stroke {
				fill = (*FillColor)(object.TextObject.StrokeColor)
			}
		case "PathObject", "Path":
			draw = object.PathObject.DrawParam
			fill = object.PathObject.FillColor
			if stroke {
				fill = (*FillColor)(object.PathObject.StrokeColor)
			}
		default:
			return fmt.Errorf("object %q does not use a pattern", ids[i])
		}
		if fill == nil {
			base, err := e.editorDrawParamOptional(e.pages[page].Content.Layer[indexes[i].layer].DrawParam, make(map[string]bool))
			if err != nil {
				return err
			}
			param, err := e.editorDrawParamOptional(draw, make(map[string]bool))
			if err != nil {
				return err
			}
			paint := mergeDrawParam(*base, param)
			fill = paint.FillColor
			if stroke {
				fill = (*FillColor)(paint.StrokeColor)
			}
			fill = cloneEditorData(fill)
			if object.Type == "TextObject" {
				if stroke {
					object.TextObject.StrokeColor = (*StrokeColor)(fill)
				} else {
					object.TextObject.FillColor = fill
				}
			} else if object.Type == "PathObject" || object.Type == "Path" {
				if stroke {
					object.PathObject.StrokeColor = (*StrokeColor)(fill)
				} else {
					object.PathObject.FillColor = fill
				}
			}
		}
		if fill == nil || fill.Pattern == nil {
			return fmt.Errorf("object %q does not use a pattern", ids[i])
		}
		applyPatternStyle(fill.Pattern, style)
	}
	return e.updateObjects(page, objects, true)
}

// Color 解析当前文档的纯色，支持RGB、灰度、CMYK、调色板及ICC配置，不修改原颜色
// 入参: value 颜色，nil表示默认黑色
// 返回: color.NRGBA 非预乘颜色, error 错误信息
func (e *Editor) Color(value *FillColor) (color.NRGBA, error) {
	space := &ColorSpace{Type: "RGB", BitsPerComponent: 8}
	if value == nil {
		return color.NRGBA{A: 255}, nil
	}
	if value.Pattern != nil || value.AxialShd != nil || value.RadialShd != nil || value.GouraudShd != nil || value.LaGouraudShd != nil || value.unsupported {
		return color.NRGBA{}, fmt.Errorf("color is not a supported solid color")
	}
	id := value.ColorSpace
	if id == "" && e.source != nil && e.source.document.CommonData.DefaultCS != 0 {
		id = formatUnitID(e.source.document.CommonData.DefaultCS)
	}
	if id != "" {
		var found *ColorSpace
		if e.source != nil {
			found, _ = e.sourceColorSpace(id)
		}
		for _, resource := range e.resources {
			if resource.space != nil && sameResourceID(resource.space.ID, id) {
				found = resource.space
				break
			}
		}
		if found == nil {
			return color.NRGBA{}, fmt.Errorf("color space %q not found", id)
		}
		space = found
	}
	bits := space.BitsPerComponent
	if bits == 0 {
		bits = 8
	}
	if bits != 1 && bits != 2 && bits != 4 && bits != 8 && bits != 16 {
		return color.NRGBA{}, fmt.Errorf("unsupported color depth %d", bits)
	}
	count := 3
	kind := strings.ToUpper(space.Type)
	switch kind {
	case "RGB":
	case "GRAY":
		count = 1
	case "CMYK":
		count = 4
	default:
		return color.NRGBA{}, fmt.Errorf("unsupported color space %q", space.Type)
	}
	text := value.Value
	if strings.TrimSpace(text) == "" && value.Index != nil {
		if *value.Index < 0 || *value.Index >= len(space.Palette) {
			return color.NRGBA{}, fmt.Errorf("color palette index out of range")
		}
		text = space.Palette[*value.Index]
	}
	fields := strings.Fields(text)
	if len(fields) != 0 && len(fields) != count {
		return color.NRGBA{}, fmt.Errorf("expected %d color components", count)
	}
	var normalized [4]float64
	limit := 1<<bits - 1
	for i, field := range fields {
		v, err := parseColorComponent(field)
		if err != nil || v < 0 || v > limit {
			return color.NRGBA{}, fmt.Errorf("invalid color component %q", field)
		}
		normalized[i] = float64(v) / float64(limit)
	}
	var reader *Reader
	if e.source != nil {
		reader = e.source.reader
	}
	profile, err := reader.colorProfile(space)
	if err != nil {
		return color.NRGBA{}, err
	}
	rgb, err := displayColor(kind, normalized, profile)
	if err != nil {
		return color.NRGBA{}, err
	}
	a := 255
	if value.Alpha != nil {
		a = *value.Alpha
		if a < 0 || a > 255 {
			return color.NRGBA{}, fmt.Errorf("color alpha must be between 0 and 255")
		}
	}
	return color.NRGBA{R: meshByte(rgb[0]), G: meshByte(rgb[1]), B: meshByte(rgb[2]), A: uint8(a)}, nil
}

// RGBColor 创建浏览器等调用方使用的RGB纯色，非RGB文档按需注册独立颜色空间
// 不修改文档默认颜色空间，未使用的新增颜色空间不写出
// 入参: value 非预乘颜色
// 返回: *FillColor OFD颜色, error 错误信息
func (e *Editor) RGBColor(value color.NRGBA) (*FillColor, error) {
	result := &FillColor{Value: fmt.Sprintf("%d %d %d", value.R, value.G, value.B)}
	if value.A != 255 {
		alpha := int(value.A)
		result.Alpha = &alpha
	}
	if e.source == nil || e.source.document.CommonData.DefaultCS == 0 {
		return result, nil
	}
	defaultID := formatUnitID(e.source.document.CommonData.DefaultCS)
	if e.sourceRGB() && !e.colorSpaceShadowedNonRGB(defaultID) {
		return result, nil
	}
	for _, id := range slices.Sorted(maps.Keys(e.source.reader.colorSpaceCache)) {
		space := e.source.reader.colorSpaceCache[id]
		if isStandardRGBColorSpace(space) && !e.colorSpaceShadowedNonRGB(id) {
			result.ColorSpace = id
			return result, nil
		}
	}
	for _, resource := range e.resources {
		space := resource.space
		if isStandardRGBColorSpace(space) && !e.colorSpaceShadowedNonRGB(space.ID) {
			result.ColorSpace = space.ID
			return result, nil
		}
	}
	if err := e.prepareSourceIDs(); err != nil {
		return nil, err
	}
	spaceID, err := e.nextID()
	if err != nil {
		return nil, err
	}
	result.ColorSpace = spaceID
	e.resources = append(e.resources, editorResource{space: &ColorSpace{ID: result.ColorSpace, Type: "RGB", BitsPerComponent: 8}})
	return result, nil
}

// PaintObjects 更新文字或路径的填充或描边，保留定位、其他样式和原文扩展
// 入参: page 页面索引, ids 对象标识, paint 绘制颜色，nil恢复默认, stroke 是否修改描边
// 返回: error 错误信息
func (e *Editor) PaintObjects(page int, ids []string, paint *FillColor, stroke bool) error {
	defer e.bindPageIndex(page)()
	if err := e.editorColor(paint); err != nil {
		return err
	}
	objects, _, err := e.selectedObjects(page, ids)
	if err != nil {
		return err
	}
	for i := range objects {
		object := &objects[i]
		switch object.Type {
		case "TextObject":
			if stroke {
				object.TextObject.StrokeColor = (*StrokeColor)(cloneEditorData(paint))
			} else {
				object.TextObject.FillColor = cloneEditorData(paint)
			}
		case "PathObject":
			if stroke {
				object.PathObject.StrokeColor = (*StrokeColor)(cloneEditorData(paint))
			} else {
				object.PathObject.FillColor = cloneEditorData(paint)
			}
		default:
			return fmt.Errorf("object %q does not have text or path paint", editorObjectID(*object))
		}
	}
	return e.updateObjects(page, objects, true)
}

// editorColor 沿当前引用路径校验底纹单元及绘制颜色
// 入参: value 颜色
// 返回: error 错误信息
func (v *editorValidation) editorColor(value *FillColor) error {
	e := v.Editor
	if value != nil && value.Pattern != nil {
		pattern := value.Pattern
		if v.patterns[pattern] {
			return fmt.Errorf("cyclic pattern paint")
		}
		if v.patterns == nil {
			v.patterns = make(map[*Pattern]bool)
		}
		v.patterns[pattern] = true
		defer delete(v.patterns, pattern)
	}
	if value != nil && (value.GouraudShd != nil || value.LaGouraudShd != nil) {
		return e.editorMeshColor(value)
	}
	if value != nil && value.Pattern != nil {
		pattern := value.Pattern
		if value.unsupported || value.AxialShd != nil || value.RadialShd != nil || !finite(pattern.Width) || !finite(pattern.Height) || pattern.Width <= 0 || pattern.Height <= 0 || !finite(pattern.XStep) || !finite(pattern.YStep) {
			return fmt.Errorf("invalid pattern paint")
		}
		if !slices.Contains([]string{"", "Normal", "Row", "Column", "RowAndColumn"}, pattern.ReflectMethod) {
			return fmt.Errorf("invalid pattern reflection")
		}
		if pattern.RelativeTo != "" && pattern.RelativeTo != "Page" && pattern.RelativeTo != "Object" {
			return fmt.Errorf("invalid pattern reference")
		}
		if pattern.CTM != "" {
			if _, err := creationNumbers(pattern.CTM, 6); err != nil {
				return err
			}
		}
		base := *value
		base.Pattern = nil
		if base.Value == "" && base.Index == nil {
			if base.Alpha != nil && (*base.Alpha < 0 || *base.Alpha > 255) {
				return fmt.Errorf("color alpha must be between 0 and 255")
			}
		} else if _, err := e.Color(&base); err != nil {
			return err
		}
		if pattern.CellContent.Thumbnail != "" {
			if _, err := e.editorImage(pattern.CellContent.Thumbnail); err != nil {
				return err
			}
		}
		for object := range pattern.CellContent.objects() {
			if _, err := v.prepareObject("", object); err != nil {
				return err
			}
		}
		return nil
	}
	if value == nil || value.AxialShd == nil && value.RadialShd == nil {
		_, err := e.Color(value)
		return err
	}
	if value.unsupported || value.Pattern != nil || value.AxialShd != nil && value.RadialShd != nil || value.Value != "" || value.Index != nil {
		return fmt.Errorf("specify one paint source")
	}
	if value.Alpha != nil && (*value.Alpha < 0 || *value.Alpha > 255) {
		return fmt.Errorf("color alpha must be between 0 and 255")
	}
	var mapType, extend, start, end string
	var unit float64
	var segments []ShdSegment
	if node := value.AxialShd; node != nil {
		mapType, unit, extend, start, end, segments = node.MapType, node.MapUnit, node.Extend, node.StartPoint, node.EndPoint, node.Segment
	} else {
		node := value.RadialShd
		mapType, unit, extend, start, end, segments = node.MapType, node.MapUnit, node.Extend, node.StartPoint, node.EndPoint, node.Segment
		if !finite(node.StartRadius) || !finite(node.EndRadius) || node.StartRadius < 0 || node.EndRadius < 0 || !finite(node.Eccentricity) || node.Eccentricity < 0 || node.Eccentricity >= 1 || !finite(node.Angle) {
			return fmt.Errorf("invalid radial gradient geometry")
		}
	}
	if !slices.Contains([]string{"", "Direct", "Repeat", "Reflect"}, mapType) || !finite(unit) || unit < 0 || (mapType == "Repeat" || mapType == "Reflect") && unit == 0 || !slices.Contains([]string{"", "0", "1", "2", "3"}, extend) {
		return fmt.Errorf("invalid gradient mapping")
	}
	for _, point := range []string{start, end} {
		if _, err := creationNumbers(point, 2); err != nil {
			return err
		}
	}
	if len(segments) < 2 {
		return fmt.Errorf("gradient requires at least two stops")
	}
	previous := -1.0
	positions := gradientPositions(segments)
	for index, segment := range segments {
		position := positions[index]
		if !finite(position) || position < previous || position < 0 || position > 1 {
			return fmt.Errorf("gradient stops must be ordered within zero and one")
		}
		previous = position
		color := segment.Color
		if _, err := e.Color(&FillColor{Value: color.Value, Index: color.Index, ColorSpace: color.ColorSpace, Alpha: color.Alpha}); err != nil {
			return err
		}
	}
	return nil
}

// colorSpaceShadowedNonRGB 检查指定颜色空间标识是否在当前页或任一页的局部资源中被非标准RGB遮蔽
// 入参: id 颜色空间标识
// 返回: bool 是否存在非标准RGB同名遮蔽
func (e *Editor) colorSpaceShadowedNonRGB(id string) bool {
	checkList := func(list []*parsedRes) bool {
		for _, parsed := range list {
			if space, ok := parsed.colorSpaces.get(id); ok && !isStandardRGBColorSpace(space) {
				return true
			}
		}
		return false
	}
	if checkList(e.pageScope) {
		return true
	}
	for i := range e.pages {
		if checkList(e.pages[i].pageResources) {
			return true
		}
	}
	return e.source != nil && checkList(e.ensureSourcePageResources())
}

// editorPaintable 判断文字与路径颜色能否在保留其他字段的前提下修改
// 入参: object 图形对象
// 返回: bool 是否支持绘制颜色编辑
func (e *Editor) editorPaintable(object GraphicObject) bool {
	var fill, stroke *FillColor
	switch object.Type {
	case "TextObject":
		fill, stroke = object.TextObject.FillColor, (*FillColor)(object.TextObject.StrokeColor)
	case "PathObject":
		fill, stroke = object.PathObject.FillColor, (*FillColor)(object.PathObject.StrokeColor)
	default:
		return false
	}
	for _, value := range []*FillColor{fill, stroke} {
		if err := e.editorColor(value); err != nil {
			return false
		}
	}
	return true
}

// editorMeshColor 校验网格拓扑和文档颜色引用
// 入参: value 网格颜色
// 返回: error 非法拓扑或颜色
func (e *Editor) editorMeshColor(value *FillColor) error {
	if value.unsupported || value.Pattern != nil || value.AxialShd != nil || value.RadialShd != nil || value.GouraudShd != nil && value.LaGouraudShd != nil || value.Value != "" || value.Index != nil {
		return fmt.Errorf("specify one paint source")
	}
	if value.Alpha != nil && (*value.Alpha < 0 || *value.Alpha > 255) {
		return fmt.Errorf("color alpha must be between 0 and 255")
	}
	var points []ShdPoint
	var back *ShdColor
	var columns, extend int
	if node := value.GouraudShd; node != nil {
		points, back, extend = node.Point, node.BackColor, node.Extend
	} else {
		points, back = value.LaGouraudShd.Point, value.LaGouraudShd.BackColor
		columns, extend = value.LaGouraudShd.VerticesPerRow, value.LaGouraudShd.Extend
		if columns == 0 {
			return fmt.Errorf("invalid lattice shading dimensions")
		}
	}
	colors := make([]ShdColor, 0, len(points)+1)
	for _, point := range points {
		colors = append(colors, point.Color)
	}
	if back != nil {
		colors = append(colors, *back)
	}
	for _, color := range colors {
		if _, err := e.Color(&FillColor{Value: color.Value, Index: color.Index, ColorSpace: color.ColorSpace, Alpha: color.Alpha}); err != nil {
			return err
		}
	}
	_, err := meshTriangleIndices(points, columns, extend)
	return err
}

// editorColor 校验当前文档的纯色、渐变和底纹
// 入参: value 颜色
// 返回: error 错误信息
func (e *Editor) editorColor(value *FillColor) error {
	return (&editorValidation{Editor: e}).editorColor(value)
}

// addOwnedVector 将本库生成的独立对象注册为标准矢量资源，不保留内联复合内容
// 入参: ctx 取消上下文, objects 无原文和标识的对象, width 资源宽度, height 资源高度
// 返回: string 资源编号, error 校验、编码或取消错误
func (e *Editor) addOwnedVector(ctx context.Context, objects []GraphicObject, width, height float64) (string, error) {
	return (&editorValidation{Editor: e}).addOwnedVector(ctx, objects, width, height)
}

// addOwnedVectorWithDigest 注册标准矢量资源并直接基于规范化内存对象计算内容摘要，避免二次XML解析
// 入参: ctx 取消上下文, objects 无原文和标识的对象, width 资源宽度, height 资源高度
// 返回: string 资源编号, string 内容摘要, error 校验、编码或取消错误
func (e *Editor) addOwnedVectorWithDigest(ctx context.Context, objects []GraphicObject, width, height float64) (string, string, error) {
	id, err := (&editorValidation{Editor: e}).addOwnedVector(ctx, objects, width, height)
	if err != nil {
		return "", "", err
	}
	if digest, ok := richTextDigestNormalized(objects); ok {
		return id, digest, nil
	}
	unit, err := e.compositeDefinition(id)
	if err != nil {
		return "", "", err
	}
	if unit == nil || unit.unit == nil {
		return "", "", fmt.Errorf("composite resource %q is empty", id)
	}
	return id, richTextDigest(unit.unit.Objects), nil
}

// addOwnedVector 在资源不变的构建会话内登记矢量资源，复用资源校验结果并精准回滚
// 入参: ctx 取消上下文, objects 无原文和标识的对象, width 资源宽度, height 资源高度
// 返回: string 资源编号, error 校验、编码或取消错误
func (v *editorValidation) addOwnedVector(ctx context.Context, objects []GraphicObject, width, height float64) (string, error) {
	e := v.Editor
	if !finite(width) || !finite(height) || width < 0 || height < 0 {
		return "", fmt.Errorf("invalid vector dimensions")
	}
	resLen := len(e.resources)
	prevMaxID := e.maxID
	prevIDsReady := e.source != nil && e.source.idsReady
	var prevImages map[string]image.Point
	hasImages := false
	for i := range objects {
		if objects[i].Type == "ImageObject" || objects[i].Type == "CompositeObject" {
			hasImages = true
			break
		}
	}
	if hasImages {
		prevImages = maps.Clone(e.images)
	}
	committed := false
	defer func() {
		if !committed {
			clear(e.resources[resLen:])
			e.resources = e.resources[:resLen]
			if e.sharedIDAlloc == nil {
				e.maxID = prevMaxID
			}
			if e.source != nil {
				e.source.idsReady = prevIDsReady
			}
			if hasImages {
				e.images = prevImages
			}
		}
	}()
	for index, object := range objects {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		objID, err := e.nextID()
		if err != nil {
			return "", err
		}
		prepared, err := v.prepareObject(objID, object)
		if err != nil {
			return "", err
		}
		objects[index] = prepared
	}
	id, err := e.nextID()
	if err != nil {
		return "", err
	}
	name := e.packageName("Res/Composites/Composite_" + id + ".xml")
	scan := &editorReferenceScan{refs: &editorResourceRefs{ids: make(map[string]bool), files: make(map[string]bool), fonts: make(map[string]*editorFontUsage)}, objects: make(map[string]bool), name: name, safe: true}
	data, err := encodeOFDXMLContext(ctx, func(x *ofdXML) {
		x.references = scan
		x.root("Res", ofdAttrs{{Name: xml.Name{Local: "BaseLoc"}, Value: "."}})
		x.start("CompositeGraphicUnits", nil)
		x.start("CompositeGraphicUnit", ofdAttrs{{Name: xml.Name{Local: "ID"}, Value: id},
			{Name: xml.Name{Local: "Width"}, Value: ofdNumber(width)}, {Name: xml.Name{Local: "Height"}, Value: ofdNumber(height)}})
		x.start("Content", nil)
		for _, object := range objects {
			if err := ctx.Err(); err != nil {
				x.err = err
				return
			}
			x.object(object, false)
		}
		x.end("Content")
		x.end("CompositeGraphicUnit")
		x.end("CompositeGraphicUnits")
		x.end("Res")
	})
	if err != nil {
		return "", err
	}
	resource := editorResource{name: name, data: data, composite: id}
	if scan.safe && scan.seen && len(scan.stack) == 0 {
		resource.references = slices.Sorted(maps.Keys(scan.objects))
		resource.usage = scan.vectorUsage(data)
	} else {
		resource, err = e.compositeResource(id, data)
		if err != nil {
			return "", err
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(e.pageScope) == 0 {
		resource.ownedValidated = true
		resource.ownedFontRev = e.fontRevision
		resource.ownedSourceEpoch = e.sourceEpoch
		resource.ownedDocID = e.documentIdentity()
	}
	e.resources = append(e.resources, resource)
	if v.vectors == nil {
		v.vectors = make(map[string]bool)
	}
	v.vectors[id] = true
	committed = true
	return id, nil
}
