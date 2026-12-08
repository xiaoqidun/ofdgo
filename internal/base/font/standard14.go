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

package font

// Standard14Metrics 提供PDF标准14种字体的轻量内置度量，免触盘即可查询字宽与行高
type Standard14Metrics struct {
	name         string
	ascender     uint16
	descender    uint16
	defaultWidth uint16
	bbox         [4]int16
	widths       *[95]uint16
}

// 标准14字体字宽表、主索引及常见别名映射
var (
	std14CourierWidths = [95]uint16{
		600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600,
		600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600,
		600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600,
		600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600,
		600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600,
		600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600, 600,
	}
	std14HelveticaWidths = [95]uint16{
		278, 278, 355, 556, 556, 889, 667, 222, 333, 333, 389, 584, 278, 333, 278, 278,
		556, 556, 556, 556, 556, 556, 556, 556, 556, 556, 278, 278, 584, 584, 584, 556,
		1015, 667, 667, 722, 722, 667, 611, 778, 722, 278, 500, 667, 556, 833, 722, 778,
		667, 778, 722, 667, 611, 722, 667, 944, 667, 667, 611, 278, 278, 278, 469, 556,
		222, 556, 556, 500, 556, 556, 278, 556, 556, 222, 222, 500, 222, 833, 556, 556,
		556, 556, 333, 500, 278, 556, 500, 722, 500, 500, 500, 334, 260, 334, 584,
	}
	std14HelveticaBoldWidths = [95]uint16{
		278, 333, 474, 556, 556, 889, 722, 278, 333, 333, 389, 584, 278, 333, 278, 278,
		556, 556, 556, 556, 556, 556, 556, 556, 556, 556, 333, 333, 584, 584, 584, 611,
		975, 722, 722, 722, 722, 667, 611, 778, 722, 278, 556, 722, 611, 833, 722, 778,
		667, 778, 722, 667, 611, 722, 667, 944, 667, 667, 611, 333, 278, 333, 584, 556,
		278, 556, 611, 556, 611, 556, 333, 611, 611, 278, 278, 556, 278, 889, 611, 611,
		611, 611, 389, 556, 333, 611, 556, 778, 556, 556, 500, 389, 280, 389, 584,
	}
	std14TimesRomanWidths = [95]uint16{
		250, 333, 408, 500, 500, 833, 778, 333, 333, 333, 500, 564, 250, 333, 250, 278,
		500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 278, 278, 564, 564, 564, 444,
		921, 722, 667, 667, 722, 611, 556, 722, 722, 333, 389, 722, 611, 889, 722, 722,
		556, 722, 667, 556, 611, 722, 722, 944, 722, 722, 611, 333, 278, 333, 469, 500,
		333, 444, 500, 444, 500, 444, 333, 500, 500, 278, 278, 500, 278, 778, 500, 500,
		500, 500, 333, 389, 278, 500, 500, 722, 500, 500, 444, 480, 200, 480, 541,
	}
	std14TimesBoldWidths = [95]uint16{
		250, 333, 555, 500, 500, 1000, 833, 333, 333, 333, 500, 570, 250, 333, 250, 278,
		500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 333, 333, 570, 570, 570, 500,
		930, 722, 667, 722, 722, 667, 611, 778, 778, 389, 500, 778, 667, 944, 722, 778,
		611, 778, 722, 556, 667, 722, 722, 1000, 722, 722, 667, 333, 278, 333, 581, 500,
		333, 500, 556, 444, 556, 444, 333, 500, 556, 278, 333, 556, 278, 833, 556, 500,
		556, 556, 444, 389, 333, 556, 500, 722, 500, 500, 444, 394, 220, 394, 520,
	}
	std14TimesItalicWidths = [95]uint16{
		250, 333, 420, 500, 500, 833, 778, 333, 333, 333, 500, 675, 250, 333, 250, 278,
		500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 333, 333, 675, 675, 675, 500,
		920, 611, 611, 667, 722, 611, 611, 722, 722, 333, 444, 667, 556, 833, 667, 722,
		611, 722, 611, 500, 556, 722, 611, 833, 611, 556, 556, 389, 278, 389, 422, 500,
		333, 500, 500, 444, 500, 444, 278, 500, 500, 278, 278, 444, 278, 722, 500, 500,
		500, 500, 389, 389, 278, 500, 444, 667, 444, 444, 389, 400, 275, 400, 541,
	}
	std14TimesBoldItalicWidths = [95]uint16{
		250, 389, 555, 500, 500, 833, 778, 333, 333, 333, 500, 570, 250, 333, 250, 278,
		500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 333, 333, 570, 570, 570, 500,
		832, 667, 667, 667, 722, 667, 667, 722, 778, 389, 500, 667, 611, 889, 722, 722,
		611, 722, 667, 556, 611, 722, 667, 889, 667, 611, 611, 333, 278, 333, 570, 500,
		333, 500, 500, 444, 500, 444, 333, 500, 556, 278, 278, 500, 278, 778, 556, 500,
		500, 500, 389, 389, 278, 556, 444, 667, 500, 444, 389, 348, 220, 348, 570,
	}
	std14SymbolWidths = [95]uint16{
		250, 333, 713, 500, 549, 833, 778, 439, 333, 333, 500, 549, 250, 549, 250, 278,
		500, 500, 500, 500, 500, 500, 500, 500, 500, 500, 278, 278, 549, 549, 549, 444,
		549, 722, 667, 722, 612, 611, 763, 603, 722, 333, 631, 722, 686, 889, 722, 722,
		768, 741, 556, 592, 611, 690, 439, 768, 645, 795, 611, 333, 863, 333, 658, 500,
		500, 631, 549, 549, 494, 439, 521, 411, 603, 329, 603, 549, 549, 576, 521, 549,
		549, 521, 549, 603, 439, 576, 713, 686, 493, 686, 494, 480, 200, 480, 549,
	}
	std14ZapfDingbatsWidths = [95]uint16{
		278, 974, 961, 974, 980, 719, 789, 790, 791, 690, 960, 939, 549, 855, 911, 933,
		911, 945, 974, 755, 846, 762, 761, 571, 677, 763, 760, 759, 754, 494, 552, 537,
		577, 692, 786, 788, 788, 790, 793, 794, 816, 823, 789, 841, 823, 833, 816, 831,
		923, 744, 723, 749, 790, 792, 695, 776, 768, 792, 759, 707, 708, 682, 701, 826,
		815, 789, 789, 707, 687, 696, 689, 786, 787, 713, 791, 785, 791, 873, 761, 762,
		762, 759, 759, 892, 892, 788, 784, 438, 138, 277, 415, 392, 392, 668, 668,
	}
	standard14Table = map[string]*Standard14Metrics{
		"courier":              {name: "Courier", ascender: 629, descender: 157, defaultWidth: 600, bbox: [4]int16{-23, -250, 715, 805}, widths: &std14CourierWidths},
		"courierbold":          {name: "Courier-Bold", ascender: 629, descender: 157, defaultWidth: 600, bbox: [4]int16{-113, -250, 749, 801}, widths: &std14CourierWidths},
		"courieroblique":       {name: "Courier-Oblique", ascender: 629, descender: 157, defaultWidth: 600, bbox: [4]int16{-27, -250, 849, 805}, widths: &std14CourierWidths},
		"courierboldoblique":   {name: "Courier-BoldOblique", ascender: 629, descender: 157, defaultWidth: 600, bbox: [4]int16{-57, -250, 869, 801}, widths: &std14CourierWidths},
		"helvetica":            {name: "Helvetica", ascender: 718, descender: 207, defaultWidth: 556, bbox: [4]int16{-166, -225, 1000, 931}, widths: &std14HelveticaWidths},
		"helveticabold":        {name: "Helvetica-Bold", ascender: 718, descender: 207, defaultWidth: 556, bbox: [4]int16{-170, -228, 1003, 962}, widths: &std14HelveticaBoldWidths},
		"helveticaoblique":     {name: "Helvetica-Oblique", ascender: 718, descender: 207, defaultWidth: 556, bbox: [4]int16{-170, -225, 1116, 931}, widths: &std14HelveticaWidths},
		"helveticaboldoblique": {name: "Helvetica-BoldOblique", ascender: 718, descender: 207, defaultWidth: 556, bbox: [4]int16{-174, -228, 1114, 962}, widths: &std14HelveticaBoldWidths},
		"timesroman":           {name: "Times-Roman", ascender: 683, descender: 217, defaultWidth: 500, bbox: [4]int16{-168, -218, 1000, 898}, widths: &std14TimesRomanWidths},
		"timesbold":            {name: "Times-Bold", ascender: 683, descender: 217, defaultWidth: 500, bbox: [4]int16{-168, -218, 1000, 935}, widths: &std14TimesBoldWidths},
		"timesitalic":          {name: "Times-Italic", ascender: 683, descender: 217, defaultWidth: 500, bbox: [4]int16{-169, -217, 1010, 883}, widths: &std14TimesItalicWidths},
		"timesbolditalic":      {name: "Times-BoldItalic", ascender: 683, descender: 217, defaultWidth: 500, bbox: [4]int16{-200, -218, 996, 921}, widths: &std14TimesBoldItalicWidths},
		"symbol":               {name: "Symbol", ascender: 750, descender: 250, defaultWidth: 500, bbox: [4]int16{-180, -293, 1090, 1010}, widths: &std14SymbolWidths},
		"zapfdingbats":         {name: "ZapfDingbats", ascender: 750, descender: 250, defaultWidth: 750, bbox: [4]int16{-1, -143, 981, 820}, widths: &std14ZapfDingbatsWidths},
	}
	standard14Aliases = map[string]string{
		"couriernew":                  "courier",
		"couriernewpsmt":              "courier",
		"courierregular":              "courier",
		"couriernewbold":              "courierbold",
		"couriernewpsboldmt":          "courierbold",
		"courieritalic":               "courieroblique",
		"couriernewitalic":            "courieroblique",
		"couriernewpsitalicmt":        "courieroblique",
		"courierbolditalic":           "courierboldoblique",
		"couriernewbolditalic":        "courierboldoblique",
		"couriernewpsbolditalicmt":    "courierboldoblique",
		"arial":                       "helvetica",
		"arialmt":                     "helvetica",
		"helveticaregular":            "helvetica",
		"arialbold":                   "helveticabold",
		"arialboldmt":                 "helveticabold",
		"arialitalic":                 "helveticaoblique",
		"arialitalicmt":               "helveticaoblique",
		"helveticaitalic":             "helveticaoblique",
		"arialbolditalic":             "helveticaboldoblique",
		"arialbolditalicmt":           "helveticaboldoblique",
		"helveticabolditalic":         "helveticaboldoblique",
		"times":                       "timesroman",
		"timesnewroman":               "timesroman",
		"timesnewromanpsmt":           "timesroman",
		"timesnewromanregular":        "timesroman",
		"timesnewromanbold":           "timesbold",
		"timesnewromanpsboldmt":       "timesbold",
		"timesnewromanitalic":         "timesitalic",
		"timesnewromanpsitalicmt":     "timesitalic",
		"timesoblique":                "timesitalic",
		"timesnewromanbolditalic":     "timesbolditalic",
		"timesnewromanpsbolditalicmt": "timesbolditalic",
		"timesboldoblique":            "timesbolditalic",
		"symbolmt":                    "symbol",
		"standardsymbolsl":            "symbol",
		"itczapfdingbats":             "zapfdingbats",
		"dingbats":                    "zapfdingbats",
	}
)

// LookupStandard14 按规范字体名称与粗斜体样式查找PDF标准14字体内置度量
// 入参: names 字体名称列表, bold 是否粗体, italic 是否斜体
// 返回: *Standard14Metrics 内置度量, bool 是否命中
func LookupStandard14(names []string, bold, italic bool) (*Standard14Metrics, bool) {
	for _, raw := range names {
		norm := NormalizeName(raw)
		if norm == "" {
			continue
		}
		if m, ok := standard14Table[norm]; ok {
			return applyStandard14Style(m, bold, italic), true
		}
		if canonical, ok := standard14Aliases[norm]; ok {
			if m, found := standard14Table[canonical]; found {
				return applyStandard14Style(m, bold, italic), true
			}
		}
		base, nb, ni := SplitNameStyle(raw)
		baseNorm := NormalizeName(base)
		if baseNorm != "" && baseNorm != norm {
			if canonical, ok := standard14Aliases[baseNorm]; ok {
				baseNorm = canonical
			}
			if m, ok := standard14Table[baseNorm]; ok {
				return applyStandard14Style(m, bold || nb, italic || ni), true
			}
		}
	}
	return nil, false
}

// Name 返回标准14字体PostScript名称
// 返回: string 字体名称
func (m *Standard14Metrics) Name() string { return m.name }

// UnitsPerEm 返回标准Type1设计单位1000
// 返回: uint16 每em单位数
func (m *Standard14Metrics) UnitsPerEm() uint16 { return 1000 }

// NumGlyphs 返回内置ASCII可打印区与缺省字形数量
// 返回: uint16 字形数
func (m *Standard14Metrics) NumGlyphs() uint16 { return 96 }

// GlyphIndex 将可打印ASCII字符映射为内置字形索引，超出范围返回0
// 入参: char 字符
// 返回: uint16 字形编号
func (m *Standard14Metrics) GlyphIndex(char rune) uint16 {
	if char >= 32 && char <= 126 {
		return uint16(char - 31)
	}
	return 0
}

// GlyphAdvance 返回指定字形的千分之一em水平字宽
// 入参: gid 字形编号
// 返回: uint16 水平字宽
func (m *Standard14Metrics) GlyphAdvance(gid uint16) uint16 {
	if gid >= 1 && gid <= 95 {
		return m.widths[gid-1]
	}
	return m.defaultWidth
}

// VerticalMetrics 返回上升高度、下降高度及行间隙
// 返回: uint16 上升高度, uint16 下降高度, uint16 行间隙
func (m *Standard14Metrics) VerticalMetrics() (uint16, uint16, uint16) {
	return m.ascender, m.descender, 0
}

// BBox 返回字体全局包围盒，依次为xMin、yMin、xMax、yMax
// 返回: [4]int16 包围盒坐标
func (m *Standard14Metrics) BBox() [4]int16 { return m.bbox }

// applyStandard14Style 按粗斜体请求选择同族标准14字体变体
// 入参: base 基础度量, bold 是否粗体, italic 是否斜体
// 返回: *Standard14Metrics 匹配样式的度量
func applyStandard14Style(base *Standard14Metrics, bold, italic bool) *Standard14Metrics {
	if !bold && !italic {
		return base
	}
	switch base.name {
	case "Courier":
		if bold && italic {
			return standard14Table["courierboldoblique"]
		}
		if bold {
			return standard14Table["courierbold"]
		}
		return standard14Table["courieroblique"]
	case "Courier-Bold":
		if italic {
			return standard14Table["courierboldoblique"]
		}
	case "Courier-Oblique":
		if bold {
			return standard14Table["courierboldoblique"]
		}
	case "Helvetica":
		if bold && italic {
			return standard14Table["helveticaboldoblique"]
		}
		if bold {
			return standard14Table["helveticabold"]
		}
		return standard14Table["helveticaoblique"]
	case "Helvetica-Bold":
		if italic {
			return standard14Table["helveticaboldoblique"]
		}
	case "Helvetica-Oblique":
		if bold {
			return standard14Table["helveticaboldoblique"]
		}
	case "Times-Roman":
		if bold && italic {
			return standard14Table["timesbolditalic"]
		}
		if bold {
			return standard14Table["timesbold"]
		}
		return standard14Table["timesitalic"]
	case "Times-Bold":
		if italic {
			return standard14Table["timesbolditalic"]
		}
	case "Times-Italic":
		if bold {
			return standard14Table["timesbolditalic"]
		}
	}
	return base
}
