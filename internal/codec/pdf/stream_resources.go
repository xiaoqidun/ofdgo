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

package pdf

import (
	"cmp"
	"math"
	"slices"
	"strconv"
	"sync"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/pdfgo"
)

// GraphicResourceRegistry 管理文档级去重ExtGState、ShadingPattern、内置Type1字体与Resources字典对象
type GraphicResourceRegistry struct {
	mu           sync.Mutex
	allocRef     func() pdfgo.Reference
	extGStates   map[uint32]pdfgo.Reference
	stdFonts     map[string]patternItem
	patterns     map[string]patternItem
	patternSeq   int
	pendingObjs  []pendingDictObj
	resourceRefs map[string]pdfgo.Reference
}

// pendingDictObj 记录待流式写出的非流字典资源对象
type pendingDictObj struct {
	ref  pdfgo.Reference
	dict pdfgo.Dictionary
}

// patternItem 保存已登记的渐变Pattern资源名与引用
type patternItem struct {
	name pdfgo.Name
	ref  pdfgo.Reference
}

// gradSeg 表示规范化后的单段渐变色标区间
type gradSeg struct {
	t0, t1 float64
	c0, c1 gfxgo.Color
}

// pdfBlendModeName 将gfxgo混合模式映射为PDF标准ExtGState混合模式名，正常覆盖返回空名
// 入参: blend gfxgo混合模式
// 返回: pdfgo.Name PDF混合模式名
func pdfBlendModeName(blend gfxgo.BlendMode) pdfgo.Name {
	if blend == gfxgo.BlendMultiply {
		return pdfgo.Name("Multiply")
	}
	return ""
}

// NewGraphicResourceRegistry 创建文档级图形资源去重注册表
// 入参: allocRef 对象引用分配器
// 返回: *GraphicResourceRegistry 图形资源注册表
func NewGraphicResourceRegistry(allocRef func() pdfgo.Reference) *GraphicResourceRegistry {
	return &GraphicResourceRegistry{
		allocRef:     allocRef,
		extGStates:   make(map[uint32]pdfgo.Reference),
		stdFonts:     make(map[string]patternItem),
		patterns:     make(map[string]patternItem),
		resourceRefs: make(map[string]pdfgo.Reference),
	}
}

// FormXObjectDict 构造标准PDF Form XObject流字典，可选附加透明组隔离字典
// 入参: widthMM 表单宽度(毫米), heightMM 表单高度(毫米), resourcesRef 资源字典引用, transparencyGroup 是否开启隔离透明组
// 返回: pdfgo.Dictionary Form流字典
func FormXObjectDict(widthMM, heightMM float64, resourcesRef pdfgo.Reference, transparencyGroup bool) pdfgo.Dictionary {
	dict := pdfgo.Dictionary{
		"Type":      pdfgo.Name("XObject"),
		"Subtype":   pdfgo.Name("Form"),
		"FormType":  pdfgo.Integer(1),
		"BBox":      pdfgo.Array{pdfgo.Integer(0), pdfgo.Integer(0), pdfgo.Real(widthMM * PtPerMM), pdfgo.Real(heightMM * PtPerMM)},
		"Resources": resourcesRef,
	}
	if transparencyGroup {
		dict["Group"] = pdfgo.Dictionary{
			"Type": pdfgo.Name("Group"),
			"S":    pdfgo.Name("Transparency"),
			"I":    pdfgo.Boolean(true),
			"CS":   pdfgo.Name("DeviceRGB"),
		}
	}
	return dict
}

// TilingPatternDict 构造标准ISO 32000-1彩色平铺底纹(PatternType 1, PaintType 1)流字典
// 入参: widthMM 平铺单元宽(毫米), heightMM 平铺单元高(毫米), xStepMM 水平步距(毫米), yStepMM 垂直步距(毫米), matrix Pattern空间到默认用户空间(点)变换矩阵, resourcesRef 资源字典引用
// 返回: pdfgo.Dictionary Tiling Pattern流字典
func TilingPatternDict(widthMM, heightMM, xStepMM, yStepMM float64, matrix [6]float64, resourcesRef pdfgo.Reference) pdfgo.Dictionary {
	return pdfgo.Dictionary{
		"Type":        pdfgo.Name("Pattern"),
		"PatternType": pdfgo.Integer(1),
		"PaintType":   pdfgo.Integer(1),
		"TilingType":  pdfgo.Integer(1),
		"BBox":        pdfgo.Array{pdfgo.Integer(0), pdfgo.Integer(0), pdfgo.Real(widthMM * PtPerMM), pdfgo.Real(heightMM * PtPerMM)},
		"XStep":       pdfgo.Real(xStepMM * PtPerMM),
		"YStep":       pdfgo.Real(yStepMM * PtPerMM),
		"Matrix": pdfgo.Array{
			pdfgo.Real(matrix[0]), pdfgo.Real(matrix[1]),
			pdfgo.Real(matrix[2]), pdfgo.Real(matrix[3]),
			pdfgo.Real(matrix[4]), pdfgo.Real(matrix[5]),
		},
		"Resources": resourcesRef,
	}
}

// collectGradientSegs 将色标限幅、稳定排序并拼接覆盖[0,1]的连续分段，复用调用方栈切片实现零堆分配
// 入参: grad 原始色标, stopBuf 复用色标缓冲, segBuf 复用分段缓冲
// 返回: []gradSeg 规范化渐变分段
func collectGradientSegs(grad []gfxgo.ColorStop, stopBuf []gfxgo.ColorStop, segBuf []gradSeg) []gradSeg {
	if len(grad) == 0 {
		return nil
	}
	stops := append(stopBuf[:0], grad...)
	for i := range stops {
		if stops[i].Offset < 0 {
			stops[i].Offset = 0
		} else if stops[i].Offset > 1 {
			stops[i].Offset = 1
		}
	}
	slices.SortStableFunc(stops, func(a, b gfxgo.ColorStop) int { return cmp.Compare(a.Offset, b.Offset) })
	segs := segBuf[:0]
	if stops[0].Offset > 0 {
		segs = append(segs, gradSeg{t0: 0, t1: stops[0].Offset, c0: stops[0].Color, c1: stops[0].Color})
	}
	for i := 0; i < len(stops)-1; i++ {
		if stops[i+1].Offset > stops[i].Offset {
			segs = append(segs, gradSeg{t0: stops[i].Offset, t1: stops[i+1].Offset, c0: stops[i].Color, c1: stops[i+1].Color})
		}
	}
	if stops[len(stops)-1].Offset < 1 {
		last := stops[len(stops)-1]
		segs = append(segs, gradSeg{t0: last.Offset, t1: 1, c0: last.Color, c1: last.Color})
	}
	if len(segs) == 0 {
		c := stops[len(stops)-1].Color
		segs = append(segs, gradSeg{t0: 0, t1: 1, c0: c, c1: c})
	}
	return segs
}

// appendShadingPatternKey 零分配生成与buildShadingPatternDictFromSegs严格等价的去重键，命中缓存时避免任何字典与切片构造
// 入参: dst 目标栈缓冲, paint 渐变画刷, m 变换矩阵, segs 已规范化的渐变分段
// 返回: []byte 完整签名键
func appendShadingPatternKey(dst []byte, paint gfxgo.Paint, m gfxgo.Matrix, segs []gradSeg) []byte {
	g := paint.Gradient
	if g != nil && (paint.Kind == gfxgo.PaintLinear || paint.Kind == gfxgo.PaintRadial) {
		if paint.Kind == gfxgo.PaintLinear {
			dst = append(dst, 'L')
			dst = pdfgo.AppendNumber(dst, g.Start.X*PtPerMM, 6)
			dst = append(dst, ',')
			dst = pdfgo.AppendNumber(dst, g.Start.Y*PtPerMM, 6)
			dst = append(dst, ',')
			dst = pdfgo.AppendNumber(dst, g.End.X*PtPerMM, 6)
			dst = append(dst, ',')
			dst = pdfgo.AppendNumber(dst, g.End.Y*PtPerMM, 6)
		} else {
			dst = append(dst, 'R')
			dst = pdfgo.AppendNumber(dst, g.Start.X*PtPerMM, 6)
			dst = append(dst, ',')
			dst = pdfgo.AppendNumber(dst, g.Start.Y*PtPerMM, 6)
			dst = append(dst, ',')
			dst = pdfgo.AppendNumber(dst, g.R0*PtPerMM, 6)
			dst = append(dst, ',')
			dst = pdfgo.AppendNumber(dst, g.End.X*PtPerMM, 6)
			dst = append(dst, ',')
			dst = pdfgo.AppendNumber(dst, g.End.Y*PtPerMM, 6)
			dst = append(dst, ',')
			dst = pdfgo.AppendNumber(dst, g.R1*PtPerMM, 6)
		}
		extStart, extEnd := g.ExtendStart, g.ExtendEnd
		if g.Spread == gfxgo.SpreadNone {
			extStart, extEnd = false, false
		}
		if extStart {
			dst = append(dst, '1')
		} else {
			dst = append(dst, '0')
		}
		if extEnd {
			dst = append(dst, '1')
		} else {
			dst = append(dst, '0')
		}
		for i, seg := range segs {
			if i > 0 {
				dst = append(dst, '|')
				dst = pdfgo.AppendNumber(dst, seg.t0, 6)
			}
			dst = append(dst, ':')
			dst = pdfgo.AppendNumber(dst, clampUnitChannel(float64(seg.c0.R)), 6)
			dst = append(dst, ',')
			dst = pdfgo.AppendNumber(dst, clampUnitChannel(float64(seg.c0.G)), 6)
			dst = append(dst, ',')
			dst = pdfgo.AppendNumber(dst, clampUnitChannel(float64(seg.c0.B)), 6)
			dst = append(dst, ';')
			dst = pdfgo.AppendNumber(dst, clampUnitChannel(float64(seg.c1.R)), 6)
			dst = append(dst, ',')
			dst = pdfgo.AppendNumber(dst, clampUnitChannel(float64(seg.c1.G)), 6)
			dst = append(dst, ',')
			dst = pdfgo.AppendNumber(dst, clampUnitChannel(float64(seg.c1.B)), 6)
		}
	} else {
		dst = append(dst, 'N')
	}
	p := m.AffineParams()
	dst = append(dst, '@')
	dst = pdfgo.AppendNumber(dst, p[0], 6)
	dst = append(dst, ',')
	dst = pdfgo.AppendNumber(dst, p[1], 6)
	dst = append(dst, ',')
	dst = pdfgo.AppendNumber(dst, p[2], 6)
	dst = append(dst, ',')
	dst = pdfgo.AppendNumber(dst, p[3], 6)
	dst = append(dst, ',')
	dst = pdfgo.AppendNumber(dst, p[4]*PtPerMM, 6)
	dst = append(dst, ',')
	dst = pdfgo.AppendNumber(dst, p[5]*PtPerMM, 6)
	return dst
}

// clampUnitChannel 将归一化浮点通道限幅至[0,1]范围并过滤非有限数值
// 入参: v 浮点通道值
// 返回: float64 限幅后的通道值
func clampUnitChannel(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	if v >= 1 {
		return 1
	}
	return v
}

// ShadingPaintUniformAlpha 校验渐变是否可由原生PDF PatternType 2搭配单一透明状态表达并返回统一不透明度
// 入参: paint gfxgo着色画刷
// 返回: uint8 统一八位不透明度, bool 是否支持原生PDF着色图案
func ShadingPaintUniformAlpha(paint gfxgo.Paint) (uint8, bool) {
	if (paint.Kind != gfxgo.PaintLinear && paint.Kind != gfxgo.PaintRadial) || paint.Gradient == nil {
		return 0, false
	}
	g := paint.Gradient
	if len(g.Stops) == 0 || g.Sample != nil || g.Period != 0 {
		return 0, false
	}
	if g.Spread == gfxgo.SpreadRepeat || g.Spread == gfxgo.SpreadReflect {
		return 0, false
	}
	if !g.Matrix.IsZero() && !g.Matrix.IsIdentity() {
		return 0, false
	}
	if !finite(g.Start.X) || !finite(g.Start.Y) || !finite(g.End.X) || !finite(g.End.Y) {
		return 0, false
	}
	if paint.Kind == gfxgo.PaintRadial && (!finite(g.R0) || !finite(g.R1) || g.R0 < 0 || g.R1 < 0) {
		return 0, false
	}
	a0f := float64(g.Stops[0].Color.A)
	if !finite(a0f) {
		return 0, false
	}
	a0 := uint8(math.Round(clampUnitChannel(a0f) * 255.0))
	for _, st := range g.Stops[1:] {
		af := float64(st.Color.A)
		if !finite(af) {
			return 0, false
		}
		if uint8(math.Round(clampUnitChannel(af)*255.0)) != a0 {
			return 0, false
		}
	}
	return a0, true
}

// buildShadingPatternDictFromSegs 基于预规范化分段构造PatternType 2字典，预分配字典容量消除哈希扩容
// 入参: paint gfxgo渐变着色器, m 变换矩阵, segs 已规范化分段
// 返回: pdfgo.Dictionary Pattern字典
func buildShadingPatternDictFromSegs(paint gfxgo.Paint, m gfxgo.Matrix, segs []gradSeg) pdfgo.Dictionary {
	shading := make(pdfgo.Dictionary, 5)
	shading["ColorSpace"] = pdfgo.Name("DeviceRGB")
	g := paint.Gradient
	if g != nil && len(segs) > 0 {
		extStart, extEnd := g.ExtendStart, g.ExtendEnd
		if g.Spread == gfxgo.SpreadNone {
			extStart, extEnd = false, false
		}
		switch paint.Kind {
		case gfxgo.PaintLinear:
			shading["ShadingType"] = pdfgo.Integer(2)
			shading["Coords"] = pdfgo.Array{pdfgo.Real(g.Start.X * PtPerMM), pdfgo.Real(g.Start.Y * PtPerMM), pdfgo.Real(g.End.X * PtPerMM), pdfgo.Real(g.End.Y * PtPerMM)}
			shading["Function"] = buildGradientFunctionFromSegs(segs)
			shading["Extend"] = pdfgo.Array{pdfgo.Boolean(extStart), pdfgo.Boolean(extEnd)}
		case gfxgo.PaintRadial:
			shading["ShadingType"] = pdfgo.Integer(3)
			shading["Coords"] = pdfgo.Array{pdfgo.Real(g.Start.X * PtPerMM), pdfgo.Real(g.Start.Y * PtPerMM), pdfgo.Real(g.R0 * PtPerMM), pdfgo.Real(g.End.X * PtPerMM), pdfgo.Real(g.End.Y * PtPerMM), pdfgo.Real(g.R1 * PtPerMM)}
			shading["Function"] = buildGradientFunctionFromSegs(segs)
			shading["Extend"] = pdfgo.Array{pdfgo.Boolean(extStart), pdfgo.Boolean(extEnd)}
		}
	}
	p := m.AffineParams()
	dict := make(pdfgo.Dictionary, 4)
	dict["Type"] = pdfgo.Name("Pattern")
	dict["PatternType"] = pdfgo.Integer(2)
	dict["Shading"] = shading
	dict["Matrix"] = pdfgo.Array{
		pdfgo.Real(p[0]), pdfgo.Real(p[1]),
		pdfgo.Real(p[2]), pdfgo.Real(p[3]),
		pdfgo.Real(p[4] * PtPerMM), pdfgo.Real(p[5] * PtPerMM),
	}
	return dict
}

// buildGradientFunctionFromSegs 基于预规范化分段构造Type 2或Type 3插值函数字典
// 入参: segs 已规范化分段
// 返回: pdfgo.Dictionary 函数字典
func buildGradientFunctionFromSegs(segs []gradSeg) pdfgo.Dictionary {
	if len(segs) == 0 {
		return pdfgo.Dictionary{}
	}
	domain01 := pdfgo.Array{pdfgo.Integer(0), pdfgo.Integer(1)}
	makeLinear := func(c0, c1 gfxgo.Color) pdfgo.Dictionary {
		d := make(pdfgo.Dictionary, 5)
		d["FunctionType"] = pdfgo.Integer(2)
		d["Domain"] = domain01
		d["N"] = pdfgo.Integer(1)
		d["C0"] = pdfgo.Array{pdfgo.Real(clampUnitChannel(float64(c0.R))), pdfgo.Real(clampUnitChannel(float64(c0.G))), pdfgo.Real(clampUnitChannel(float64(c0.B)))}
		d["C1"] = pdfgo.Array{pdfgo.Real(clampUnitChannel(float64(c1.R))), pdfgo.Real(clampUnitChannel(float64(c1.G))), pdfgo.Real(clampUnitChannel(float64(c1.B)))}
		return d
	}
	if len(segs) == 1 {
		return makeLinear(segs[0].c0, segs[0].c1)
	}
	fs := make(pdfgo.Array, 0, len(segs))
	bounds := make(pdfgo.Array, 0, len(segs)-1)
	encode := make(pdfgo.Array, 0, 2*len(segs))
	for i, seg := range segs {
		fs = append(fs, makeLinear(seg.c0, seg.c1))
		if i > 0 {
			bounds = append(bounds, pdfgo.Real(seg.t0))
		}
		encode = append(encode, pdfgo.Integer(0), pdfgo.Integer(1))
	}
	d := make(pdfgo.Dictionary, 5)
	d["FunctionType"] = pdfgo.Integer(3)
	d["Domain"] = domain01
	d["Bounds"] = bounds
	d["Encode"] = encode
	d["Functions"] = fs
	return d
}

// OpacityGS 获取或创建指定八位透明度对应的共享ExtGState对象
// 入参: alpha 八位透明度值
// 返回: pdfgo.Name 状态名, pdfgo.Reference 对象引用
func (r *GraphicResourceRegistry) OpacityGS(alpha uint8) (pdfgo.Name, pdfgo.Reference) {
	return r.OpacityPairGS(alpha, alpha)
}

// OpacityPairGS 获取或创建独立填充与描边透明度对应的共享ExtGState对象
// 入参: fillAlpha 非描边填充八位透明度, strokeAlpha 描边八位透明度
// 返回: pdfgo.Name 状态名, pdfgo.Reference 对象引用
func (r *GraphicResourceRegistry) OpacityPairGS(fillAlpha, strokeAlpha uint8) (pdfgo.Name, pdfgo.Reference) {
	name := pdfgo.Name("GS" + strconv.Itoa(int(fillAlpha)))
	if fillAlpha != strokeAlpha {
		name = pdfgo.Name("GS" + strconv.Itoa(int(fillAlpha)) + "_" + strconv.Itoa(int(strokeAlpha)))
	}
	key := uint32(fillAlpha)<<8 | uint32(strokeAlpha)
	r.mu.Lock()
	defer r.mu.Unlock()
	if ref, ok := r.extGStates[key]; ok {
		return name, ref
	}
	ref := r.allocRef()
	dict := pdfgo.Dictionary{
		"Type": pdfgo.Name("ExtGState"),
		"ca":   pdfgo.Real(float64(fillAlpha) / 255.0),
		"CA":   pdfgo.Real(float64(strokeAlpha) / 255.0),
	}
	r.extGStates[key] = ref
	r.pendingObjs = append(r.pendingObjs, pendingDictObj{ref: ref, dict: dict})
	return name, ref
}

// OpacityBlendGS 获取或创建带不透明度与混合模式的共享ExtGState对象
// 入参: alpha 八位不透明度, blend 混合模式
// 返回: pdfgo.Name 状态名, pdfgo.Reference 对象引用
func (r *GraphicResourceRegistry) OpacityBlendGS(alpha uint8, blend gfxgo.BlendMode) (pdfgo.Name, pdfgo.Reference) {
	bm := pdfBlendModeName(blend)
	if bm == "" {
		return r.OpacityPairGS(alpha, alpha)
	}
	name := pdfgo.Name("GSM" + strconv.Itoa(int(alpha)))
	key := uint32(blend)<<16 | uint32(alpha)<<8 | uint32(alpha)
	r.mu.Lock()
	defer r.mu.Unlock()
	if ref, ok := r.extGStates[key]; ok {
		return name, ref
	}
	ref := r.allocRef()
	dict := pdfgo.Dictionary{
		"Type": pdfgo.Name("ExtGState"),
		"ca":   pdfgo.Real(float64(alpha) / 255.0),
		"CA":   pdfgo.Real(float64(alpha) / 255.0),
		"BM":   bm,
	}
	r.extGStates[key] = ref
	r.pendingObjs = append(r.pendingObjs, pendingDictObj{ref: ref, dict: dict})
	return name, ref
}

// StandardType1Font 获取或创建内置标准Type1字体资源对象
// 入参: baseFont 标准字体名
// 返回: pdfgo.Name 字体资源名, pdfgo.Reference 对象引用
func (r *GraphicResourceRegistry) StandardType1Font(baseFont string) (pdfgo.Name, pdfgo.Reference) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if item, ok := r.stdFonts[baseFont]; ok {
		return item.name, item.ref
	}
	ref := r.allocRef()
	name := pdfgo.Name("FS" + baseFont)
	dict := pdfgo.Dictionary{
		"Type":     pdfgo.Name("Font"),
		"Subtype":  pdfgo.Name("Type1"),
		"BaseFont": pdfgo.Name(baseFont),
	}
	if baseFont != "Symbol" && baseFont != "ZapfDingbats" {
		dict["Encoding"] = pdfgo.Name("WinAnsiEncoding")
	}
	r.stdFonts[baseFont] = patternItem{name: name, ref: ref}
	r.pendingObjs = append(r.pendingObjs, pendingDictObj{ref: ref, dict: dict})
	return name, ref
}

// ShadingPattern 获取或创建按完整字典内容去重的渐变Pattern对象，缓存命中时零字典与字符串分配
// 入参: paint gfxgo渐变着色器, m 变换矩阵
// 返回: pdfgo.Name Pattern名, pdfgo.Reference 对象引用
func (r *GraphicResourceRegistry) ShadingPattern(paint gfxgo.Paint, m gfxgo.Matrix) (pdfgo.Name, pdfgo.Reference) {
	var stopBuf [16]gfxgo.ColorStop
	var segBuf [18]gradSeg
	var segs []gradSeg
	if paint.Gradient != nil {
		segs = collectGradientSegs(paint.Gradient.Stops, stopBuf[:0], segBuf[:0])
	}
	var keyBuf [512]byte
	keyBytes := appendShadingPatternKey(keyBuf[:0], paint, m, segs)
	r.mu.Lock()
	if item, ok := r.patterns[string(keyBytes)]; ok {
		r.mu.Unlock()
		return item.name, item.ref
	}
	dict := buildShadingPatternDictFromSegs(paint, m, segs)
	ref := r.allocRef()
	name := pdfgo.Name("P" + strconv.Itoa(r.patternSeq))
	r.patternSeq++
	r.patterns[string(keyBytes)] = patternItem{name: name, ref: ref}
	r.pendingObjs = append(r.pendingObjs, pendingDictObj{ref: ref, dict: dict})
	r.mu.Unlock()
	return name, ref
}

// FlushPending 将新增的ExtGState与ShadingPattern字典流式写入对象流并清空待写队列
// 入参: writer 流式PDF写出器
// 返回: error 写入错误
func (r *GraphicResourceRegistry) FlushPending(writer *pdfgo.StreamWriter) error {
	r.mu.Lock()
	items := r.pendingObjs
	r.pendingObjs = nil
	r.mu.Unlock()
	for _, item := range items {
		if err := writer.WriteObject(item.ref, item.dict); err != nil {
			return err
		}
	}
	return nil
}

// LookupResourceDictRef 零分配按字节签名查询已登记的Resources间接对象引用
// 入参: key 资源签名字节切片
// 返回: pdfgo.Reference 资源引用, bool 是否命中
func (r *GraphicResourceRegistry) LookupResourceDictRef(key []byte) (pdfgo.Reference, bool) {
	r.mu.Lock()
	ref, ok := r.resourceRefs[string(key)]
	r.mu.Unlock()
	return ref, ok
}

// ResourceDictRef 复用或流式写出完全相同的Resources间接字典对象，供同资源页面共享
// 入参: writer 流式PDF写出器, res 资源集合
// 返回: pdfgo.Reference 资源字典引用, error 写入错误
func (r *GraphicResourceRegistry) ResourceDictRef(writer *pdfgo.StreamWriter, res *ContentResources) (pdfgo.Reference, error) {
	var buf [256]byte
	return r.ResourceDictRefWithKey(writer, res, res.AppendKey(buf[:0], nil))
}

// ResourceDictRefWithKey 使用预计算字节签名复用或流式写出Resources间接字典对象
// 入参: writer 流式PDF写出器, res 资源集合, keyBytes 资源签名字节切片
// 返回: pdfgo.Reference 资源字典引用, error 写入错误
func (r *GraphicResourceRegistry) ResourceDictRefWithKey(writer *pdfgo.StreamWriter, res *ContentResources, keyBytes []byte) (pdfgo.Reference, error) {
	r.mu.Lock()
	if ref, ok := r.resourceRefs[string(keyBytes)]; ok {
		r.mu.Unlock()
		return ref, nil
	}
	ref := r.allocRef()
	r.resourceRefs[string(keyBytes)] = ref
	r.mu.Unlock()
	if err := writer.WriteObject(ref, res.Dictionary()); err != nil {
		return pdfgo.Reference{}, err
	}
	return ref, nil
}
