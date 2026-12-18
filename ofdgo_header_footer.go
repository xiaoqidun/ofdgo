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
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// headerFooterTagType 标识页眉页脚与贝茨编号内部标引，正文使用标准文字和路径图元
const headerFooterTagType = "OFDGo.HeaderFooter"

// headerFooterNamespace 标识页眉页脚编辑语义命名空间，版本仅随不兼容语义变更升级
const headerFooterNamespace = "https://ofdgo.aite.me/ns/header-footer/1"

const (
	// HeaderFooterParityAll 应用于范围内全部页面
	HeaderFooterParityAll HeaderFooterParity = "all"
	// HeaderFooterParityOdd 仅应用于范围内奇数页（按1基物理页序）
	HeaderFooterParityOdd HeaderFooterParity = "odd"
	// HeaderFooterParityEven 仅应用于范围内偶数页（按1基物理页序）
	HeaderFooterParityEven HeaderFooterParity = "even"
	// HeaderFooterOverlapOverlay 直接叠加绘制在页面顶层
	HeaderFooterOverlapOverlay HeaderFooterOverlap = "overlay"
	// HeaderFooterOverlapShrink 等比微缩页面内容以腾出页眉页脚安全带
	HeaderFooterOverlapShrink HeaderFooterOverlap = "shrink"
	// HeaderFooterOverlapOverwrite 清理安全带内原有边缘文字与横线后再写入
	HeaderFooterOverlapOverwrite HeaderFooterOverlap = "overwrite"
	// HeaderFooterLineNone 无分隔线
	HeaderFooterLineNone HeaderFooterLineStyle = "none"
	// HeaderFooterLineSolid 单实线分隔线
	HeaderFooterLineSolid HeaderFooterLineStyle = "solid"
	// HeaderFooterLineDashed 虚线分隔线
	HeaderFooterLineDashed HeaderFooterLineStyle = "dashed"
	// HeaderFooterLineDouble 双平行分隔线
	HeaderFooterLineDouble HeaderFooterLineStyle = "double"
	// PageNumberArabic 阿拉伯数字页码（1,2,3）
	PageNumberArabic PageNumberStyle = "arabic"
	// PageNumberPadded 补零阿拉伯数字页码（01,02,03）
	PageNumberPadded PageNumberStyle = "padded"
	// PageNumberChinese 简体中文数字页码（一,二,三）
	PageNumberChinese PageNumberStyle = "chinese"
	// PageNumberChineseUpper 中文大写数字页码（壹,贰,叁）
	PageNumberChineseUpper PageNumberStyle = "chineseUpper"
	// PageNumberRomanUpper 大写罗马数字页码（I,II,III）
	PageNumberRomanUpper PageNumberStyle = "romanUpper"
	// PageNumberRomanLower 小写罗马数字页码（i,ii,iii）
	PageNumberRomanLower PageNumberStyle = "romanLower"
	// PageNumberAlphaUpper 大写英文字母页码（A,B,C）
	PageNumberAlphaUpper PageNumberStyle = "alphaUpper"
	// PageNumberAlphaLower 小写英文字母页码（a,b,c）
	PageNumberAlphaLower PageNumberStyle = "alphaLower"
)

const (
	// defaultHeaderFooterSize 页眉页脚默认字号（9pt换算为毫米）
	defaultHeaderFooterSize = 3.175
	// defaultHeaderFooterColor 页眉页脚默认前景色RGB三元组
	defaultHeaderFooterColor = "90 98 106"
	// defaultHeaderFooterPortraitEdgeOffset 竖版页面默认距纸边垂直偏移（毫米）
	defaultHeaderFooterPortraitEdgeOffset = 12.5
	// defaultHeaderFooterPortraitMargin 竖版页面默认左右页边距（毫米）
	defaultHeaderFooterPortraitMargin = 25.0
	// defaultHeaderFooterLandscapeEdgeOffset 横版页面默认距纸边垂直偏移（毫米）
	defaultHeaderFooterLandscapeEdgeOffset = 10.0
	// defaultHeaderFooterLandscapeMargin 横版页面默认左右页边距（毫米）
	defaultHeaderFooterLandscapeMargin = 20.0
	// defaultHeaderFooterLineWidth 分隔线默认线宽（毫米）
	defaultHeaderFooterLineWidth = 0.25
	// defaultHeaderFooterLineColor 分隔线默认颜色RGB三元组
	defaultHeaderFooterLineColor = "180 188 196"
	// defaultHeaderFooterLineGap 分隔线与文字块默认间距（毫米）
	defaultHeaderFooterLineGap = 1.6
	// defaultHeaderFooterDateFormat 日期占位符默认格式
	defaultHeaderFooterDateFormat = "2006-01-02"
	// defaultBatesDigits 贝茨编号默认数字位数
	defaultBatesDigits = 6
	// defaultBatesStep 贝茨编号默认递增步长
	defaultBatesStep = 1
)

// HeaderFooterParity 页眉页脚奇偶页筛选模式
type HeaderFooterParity string

// HeaderFooterOverlap 页眉页脚防重叠策略
type HeaderFooterOverlap string

// HeaderFooterLineStyle 页眉页脚分隔线样式
type HeaderFooterLineStyle string

// PageNumberStyle 自动页码编号样式
type PageNumberStyle string

// HeaderFooterSlots 左中右三栏文本模板，支持变量占位符与多行换行
type HeaderFooterSlots struct {
	Left   string `json:"left,omitempty"`
	Center string `json:"center,omitempty"`
	Right  string `json:"right,omitempty"`
}

// HeaderFooterLine 页眉页脚分隔线样式，线宽单位为毫米
type HeaderFooterLine struct {
	Style HeaderFooterLineStyle `json:"style,omitempty"`
	Width float64               `json:"width,omitempty"`
	Color string                `json:"color,omitempty"`
}

// HeaderFooterBand 单个页眉或页脚区域的独立内容、排版与样式配置，长度单位均为毫米
type HeaderFooterBand struct {
	Normal      HeaderFooterSlots `json:"normal,omitempty"`
	First       HeaderFooterSlots `json:"first,omitempty"`
	Even        HeaderFooterSlots `json:"even,omitempty"`
	Font        string            `json:"font,omitempty"`
	Size        float64           `json:"size,omitempty"`
	Color       string            `json:"color,omitempty"`
	Bold        bool              `json:"bold,omitempty"`
	Italic      bool              `json:"italic,omitempty"`
	Underline   bool              `json:"underline,omitempty"`
	Opacity     float64           `json:"opacity,omitempty"`
	LineHeight  float64           `json:"lineHeight,omitempty"`
	EdgeOffset  float64           `json:"edgeOffset,omitempty"`
	MarginLeft  float64           `json:"marginLeft,omitempty"`
	MarginRight float64           `json:"marginRight,omitempty"`
	Line        HeaderFooterLine  `json:"line,omitempty"`
}

// BatesOptions 贝茨编号配置，支持自定义前后缀、零填充位数、起始序号与步长
type BatesOptions struct {
	Prefix string `json:"prefix,omitempty"`
	Suffix string `json:"suffix,omitempty"`
	Digits int    `json:"digits,omitempty"`
	Start  int    `json:"start,omitempty"`
	Step   int    `json:"step,omitempty"`
}

// HeaderFooterRule 完整的页眉、页脚、自动页码与贝茨编号规则
type HeaderFooterRule struct {
	ID               string              `json:"id,omitempty"`
	Name             string              `json:"name,omitempty"`
	Pages            string              `json:"pages,omitempty"`
	Parity           HeaderFooterParity  `json:"parity,omitempty"`
	DifferentFirst   bool                `json:"differentFirst,omitempty"`
	DifferentOddEven bool                `json:"differentOddEven,omitempty"`
	Header           HeaderFooterBand    `json:"header,omitempty"`
	Footer           HeaderFooterBand    `json:"footer,omitempty"`
	PageStart        int                 `json:"pageStart,omitempty"`
	PageStyle        PageNumberStyle     `json:"pageStyle,omitempty"`
	DateFormat       string              `json:"dateFormat,omitempty"`
	Date             string              `json:"date,omitempty"`
	Filename         string              `json:"filename,omitempty"`
	Bates            BatesOptions        `json:"bates,omitempty"`
	Overlap          HeaderFooterOverlap `json:"overlap,omitempty"`
}

// HeaderFooterResult 应用页眉页脚规则后的结果汇总
type HeaderFooterResult struct {
	RuleID       string `json:"ruleID"`
	AppliedPages int    `json:"appliedPages"`
	NextBates    int    `json:"nextBates,omitempty"`
}

// headerFooterShrinkState 记录单页避让缩容变换参数与原模板映射
type headerFooterShrinkState struct {
	Scale          float64           `json:"scale"`
	TX             float64           `json:"tx"`
	TY             float64           `json:"ty"`
	TemplateRemaps map[string]string `json:"templateRemaps,omitempty"`
}

// headerFooterMetadata 持久化到内部标引的规则语义，不包含字体资源编号
type headerFooterMetadata struct {
	Version           int                                `json:"version"`
	Rule              HeaderFooterRule                   `json:"rule"`
	Shrunk            map[string]headerFooterShrinkState `json:"shrunk,omitempty"`
	LegacyShrunkPages []string                           `json:"shrunkPages,omitempty"`
	HeaderCounts      map[string]int                     `json:"headerCounts,omitempty"`
}

// headerFooterStoredEntry 表示内存中解析出的单条托管规则及其跨页对象绑定
type headerFooterStoredEntry struct {
	meta headerFooterMetadata
	refs map[string][]string
}

// headerFooterSlotBox 描述单栏排版后的物理包围盒与文字对齐配置
type headerFooterSlotBox struct {
	text  string
	align string
	x     float64
	w     float64
	wrap  bool
}

// headerFooterBandRender 保存单页单侧页眉或页脚构建完成的标准图元及占用边界
type headerFooterBandRender struct {
	objects []GraphicObject
	top     float64
	bottom  float64
	active  bool
}

// FormatPageNumber 按指定样式格式化正整数页码
// 入参: n 页码数值, style 页码样式, total 参考总页数（用于补零位数推导）
// 返回: string 格式化页码
func FormatPageNumber(n int, style PageNumberStyle, total int) string {
	if n < 0 {
		return strconv.Itoa(n)
	}
	switch style {
	case "", PageNumberArabic:
		return strconv.Itoa(n)
	case PageNumberPadded:
		width := max(2, len(strconv.Itoa(max(n, total))))
		return fmt.Sprintf("%0*d", width, n)
	case PageNumberChinese:
		return formatChineseNumber(n, false)
	case PageNumberChineseUpper:
		return formatChineseNumber(n, true)
	case PageNumberRomanUpper:
		return formatRomanNumber(n, false)
	case PageNumberRomanLower:
		return formatRomanNumber(n, true)
	case PageNumberAlphaUpper:
		return formatAlphaNumber(n, false)
	case PageNumberAlphaLower:
		return formatAlphaNumber(n, true)
	default:
		return strconv.Itoa(n)
	}
}

// FormatBatesNumber 按贝茨配置格式化序号，支持自定义前后缀及零填充位数
// 入参: opts 贝茨配置, seq 序号值
// 返回: string 完整贝茨编号
func FormatBatesNumber(opts BatesOptions, seq int) string {
	digits := opts.Digits
	if digits <= 0 {
		digits = defaultBatesDigits
	}
	if seq < 0 {
		seq = 0
	}
	return opts.Prefix + fmt.Sprintf("%0*d", digits, seq) + opts.Suffix
}

// formatChineseNumber 将非负整数转换为简体中文或中文大写数字
// 入参: n 非负整数, upper 是否使用中文大写财务数字
// 返回: string 中文数字表示
func formatChineseNumber(n int, upper bool) string {
	digits := [10]string{"零", "一", "二", "三", "四", "五", "六", "七", "八", "九"}
	small := [4]string{"", "十", "百", "千"}
	if upper {
		digits = [10]string{"零", "壹", "贰", "叁", "肆", "伍", "陆", "柒", "捌", "玖"}
		small = [4]string{"", "拾", "佰", "仟"}
	}
	if n == 0 {
		return digits[0]
	}
	big := [3]string{"", "万", "亿"}
	formatGroup := func(v int, leading bool) string {
		var sb strings.Builder
		zero := false
		for i := 3; i >= 0; i-- {
			div := 1
			for range i {
				div *= 10
			}
			d := (v / div) % 10
			if d == 0 {
				if sb.Len() > 0 {
					zero = true
				}
				continue
			}
			if zero {
				sb.WriteString(digits[0])
				zero = false
			}
			if !upper && !leading && i == 1 && d == 1 && sb.Len() == 0 {
				sb.WriteString(small[i])
			} else {
				sb.WriteString(digits[d])
				sb.WriteString(small[i])
			}
		}
		return sb.String()
	}
	var parts []int
	for v := n; v > 0; v /= 10000 {
		parts = append(parts, v%10000)
	}
	var out strings.Builder
	needZero := false
	for i := len(parts) - 1; i >= 0; i-- {
		g := parts[i]
		if g == 0 {
			needZero = out.Len() > 0
			continue
		}
		if needZero || (out.Len() > 0 && g < 1000) {
			out.WriteString(digits[0])
		}
		needZero = false
		out.WriteString(formatGroup(g, out.Len() > 0))
		if i < len(big) {
			out.WriteString(big[i])
		}
	}
	return out.String()
}

// formatRomanNumber 将正整数转换为罗马数字，超出3999回退为阿拉伯数字
// 入参: n 整数值, lower 是否输出小写
// 返回: string 罗马数字文本
func formatRomanNumber(n int, lower bool) string {
	if n <= 0 || n > 3999 {
		return strconv.Itoa(n)
	}
	vals := []int{1000, 900, 500, 400, 100, 90, 50, 40, 10, 9, 5, 4, 1}
	syms := []string{"M", "CM", "D", "CD", "C", "XC", "L", "XL", "X", "IX", "V", "IV", "I"}
	var sb strings.Builder
	for i, v := range vals {
		for n >= v {
			sb.WriteString(syms[i])
			n -= v
		}
	}
	if lower {
		return strings.ToLower(sb.String())
	}
	return sb.String()
}

// formatAlphaNumber 将正整数转换为Excel列标形式字母序列（A..Z,AA..）
// 入参: n 整数值, lower 是否输出小写
// 返回: string 字母序号文本
func formatAlphaNumber(n int, lower bool) string {
	if n <= 0 {
		return strconv.Itoa(n)
	}
	var buf []byte
	base := byte('A')
	if lower {
		base = 'a'
	}
	for n > 0 {
		n--
		buf = append(buf, base+byte(n%26))
		n /= 26
	}
	slices.Reverse(buf)
	return string(buf)
}

// formatHeaderFooterDate 格式化日期文本，同时兼容Go时间布局与YYYY/MM/DD常用占位符
// 入参: format 日期格式字符串, now 当前时间
// 返回: string 格式化后的日期字符串
func formatHeaderFooterDate(format string, now time.Time) string {
	format = strings.TrimSpace(format)
	if format == "" {
		return now.Format(defaultHeaderFooterDateFormat)
	}
	if strings.ContainsAny(format, "YyMDdHms") && !strings.Contains(format, "2006") {
		replacer := strings.NewReplacer(
			"YYYY", "2006",
			"yyyy", "2006",
			"YY", "06",
			"yy", "06",
			"MM", "01",
			"DD", "02",
			"dd", "02",
			"HH", "15",
			"mm", "04",
			"ss", "05",
		)
		return now.Format(replacer.Replace(format))
	}
	return now.Format(format)
}

// normalizeHeaderFooterColor 将OFD RGB三元组或十六进制颜色归一化为标准OFD RGB字符串
// 入参: raw 颜色文本
// 返回: string 标准RGB三元组, error 格式错误
func normalizeHeaderFooterColor(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if strings.HasPrefix(s, "#") {
		hexStr := s[1:]
		if len(hexStr) == 3 {
			hexStr = string([]byte{hexStr[0], hexStr[0], hexStr[1], hexStr[1], hexStr[2], hexStr[2]})
		}
		if len(hexStr) != 6 {
			return "", fmt.Errorf("invalid hex color %q", raw)
		}
		b, err := hex.DecodeString(hexStr)
		if err != nil {
			return "", fmt.Errorf("invalid hex color %q: %w", raw, err)
		}
		return fmt.Sprintf("%d %d %d", b[0], b[1], b[2]), nil
	}
	if err := validateTableColor(s); err != nil {
		return "", err
	}
	values, _ := creationNumbers(s, 3)
	return fmt.Sprintf("%d %d %d", int(math.Round(values[0])), int(math.Round(values[1])), int(math.Round(values[2]))), nil
}

// normalizeHeaderFooterBand 规整单侧页眉或页脚颜色字段
// 入参: band 原始配置
// 返回: HeaderFooterBand 规整后的配置
func normalizeHeaderFooterBand(band HeaderFooterBand) HeaderFooterBand {
	if c, err := normalizeHeaderFooterColor(band.Color); err == nil && c != "" {
		band.Color = c
	}
	if c, err := normalizeHeaderFooterColor(band.Line.Color); err == nil && c != "" {
		band.Line.Color = c
	}
	if band.Line.Style == "" {
		band.Line.Style = HeaderFooterLineNone
	}
	return band
}

// validateHeaderFooterBand 校验单侧页眉或页脚的全部参数范围与文本有效性
// 入参: side 区域标识名, band 待校验配置
// 返回: error 校验失败原因
func validateHeaderFooterBand(side string, band HeaderFooterBand) error {
	if !finite(band.Size) || band.Size < 0 {
		return fmt.Errorf("invalid %s font size", side)
	}
	if !finite(band.Opacity) || band.Opacity < 0 || band.Opacity > 1 {
		return fmt.Errorf("invalid %s opacity", side)
	}
	if !finite(band.LineHeight) || band.LineHeight < 0 {
		return fmt.Errorf("invalid %s line height", side)
	}
	if !finite(band.EdgeOffset) || band.EdgeOffset < 0 {
		return fmt.Errorf("invalid %s edge offset", side)
	}
	if !finite(band.MarginLeft) || band.MarginLeft < 0 || !finite(band.MarginRight) || band.MarginRight < 0 {
		return fmt.Errorf("invalid %s margins", side)
	}
	if band.Color != "" {
		if _, err := normalizeHeaderFooterColor(band.Color); err != nil {
			return fmt.Errorf("invalid %s color: %w", side, err)
		}
	}
	switch band.Line.Style {
	case "", HeaderFooterLineNone, HeaderFooterLineSolid, HeaderFooterLineDashed, HeaderFooterLineDouble:
	default:
		return fmt.Errorf("invalid %s line style %q", side, band.Line.Style)
	}
	if !finite(band.Line.Width) || band.Line.Width < 0 {
		return fmt.Errorf("invalid %s line width", side)
	}
	if band.Line.Color != "" {
		if _, err := normalizeHeaderFooterColor(band.Line.Color); err != nil {
			return fmt.Errorf("invalid %s line color: %w", side, err)
		}
	}
	for _, slots := range []HeaderFooterSlots{band.Normal, band.First, band.Even} {
		if !utf8.ValidString(slots.Left) || !utf8.ValidString(slots.Center) || !utf8.ValidString(slots.Right) {
			return fmt.Errorf("invalid UTF-8 in %s text", side)
		}
	}
	return nil
}

// headerFooterRuleUsesBates 判断规则的任意有效槽位是否包含贝茨编号占位符
// 入参: rule 规则模型
// 返回: bool 是否使用贝茨编号
func headerFooterRuleUsesBates(rule HeaderFooterRule) bool {
	return headerFooterRuleUsesToken(rule, "bates")
}

// headerFooterRuleUsesToken 判断规则的任意有效槽位是否包含指定占位符名称
// 入参: rule 规则模型, name 占位符名称
// 返回: bool 是否包含占位符
func headerFooterRuleUsesToken(rule HeaderFooterRule, name string) bool {
	hasToken := func(tmpl string) bool {
		for i := 0; i < len(tmpl); {
			if tmpl[i] == '{' {
				if end := strings.IndexByte(tmpl[i:], '}'); end > 1 {
					if strings.EqualFold(strings.TrimSpace(tmpl[i+1:i+end]), name) {
						return true
					}
					i += end + 1
					continue
				}
			}
			i++
		}
		return false
	}
	checkSlots := func(s HeaderFooterSlots) bool {
		return hasToken(s.Left) || hasToken(s.Center) || hasToken(s.Right)
	}
	checkBand := func(b HeaderFooterBand) bool {
		if checkSlots(b.Normal) {
			return true
		}
		if rule.DifferentFirst && checkSlots(b.First) {
			return true
		}
		return rule.DifferentOddEven && checkSlots(b.Even)
	}
	return checkBand(rule.Header) || checkBand(rule.Footer)
}

// headerFooterTemplateVars 汇总页眉页脚模板变量展开所需的当前页值集合
type headerFooterTemplateVars struct {
	page     string
	total    string
	docTotal string
	date     string
	bates    string
	title    string
	author   string
	filename string
	heading  string
	heading1 string
}

// headerFooterRuleUsesHeading 判断页眉页脚规则任意启用槽位是否包含动态章节标题占位符
// 入参: rule 页眉页脚规则
// 返回: bool 是否使用{heading}或{heading1}
func headerFooterRuleUsesHeading(rule HeaderFooterRule) bool {
	hasHeading := func(s string) bool {
		low := strings.ToLower(s)
		return strings.Contains(low, "{heading}") || strings.Contains(low, "{heading1}")
	}
	checkSlots := func(s HeaderFooterSlots) bool {
		return hasHeading(s.Left) || hasHeading(s.Center) || hasHeading(s.Right)
	}
	checkBand := func(b HeaderFooterBand) bool {
		if checkSlots(b.Normal) {
			return true
		}
		if rule.DifferentFirst && checkSlots(b.First) {
			return true
		}
		return rule.DifferentOddEven && checkSlots(b.Even)
	}
	return checkBand(rule.Header) || checkBand(rule.Footer)
}

// buildHeaderFooterHeadingMaps 根据文档目录树构造每页对应的当前章标题与当前节标题映射表
// 入参: outlines 文档目录树, pageCount 总页数
// 返回: []string 每页最近任意级标题, []string 每页最近一级章标题
func buildHeaderFooterHeadingMaps(outlines []OutlineInfo, pageCount int) ([]string, []string) {
	if pageCount <= 0 || len(outlines) == 0 {
		return nil, nil
	}
	anyByPage := make([]string, pageCount)
	topByPage := make([]string, pageCount)
	var walk func([]OutlineInfo, int)
	walk = func(items []OutlineInfo, depth int) {
		for _, it := range items {
			title := strings.TrimSpace(it.Title)
			if title != "" && it.Page >= 1 && it.Page <= pageCount {
				idx := it.Page - 1
				if anyByPage[idx] == "" {
					anyByPage[idx] = title
				}
				if depth == 1 && topByPage[idx] == "" {
					topByPage[idx] = title
				}
			}
			if len(it.Children) > 0 {
				walk(it.Children, depth+1)
			}
		}
	}
	walk(outlines, 1)
	curAny, curTop := "", ""
	for i := range pageCount {
		if anyByPage[i] != "" {
			curAny = anyByPage[i]
		} else {
			anyByPage[i] = curAny
		}
		if topByPage[i] != "" {
			curTop = topByPage[i]
		} else {
			topByPage[i] = curTop
		}
	}
	return anyByPage, topByPage
}

// clearHeaderFooterBand 清空单侧页眉或页脚带的全部文本槽位与分隔线
// 入参: band 目标页眉或页脚带指针
func clearHeaderFooterBand(band *HeaderFooterBand) {
	band.Normal = HeaderFooterSlots{}
	band.First = HeaderFooterSlots{}
	band.Even = HeaderFooterSlots{}
	band.Line.Style = HeaderFooterLineNone
}

// expandHeaderFooterTemplate 展开页眉页脚槽位中的全部内置变量占位符
// 入参: tmpl 模板字符串, vars 当前页变量集合
// 返回: string 展开并规整后的待排版文本
func expandHeaderFooterTemplate(tmpl string, vars headerFooterTemplateVars) string {
	if tmpl == "" {
		return ""
	}
	var out strings.Builder
	out.Grow(len(tmpl) + 16)
	for i := 0; i < len(tmpl); {
		if tmpl[i] == '{' {
			if end := strings.IndexByte(tmpl[i:], '}'); end > 1 {
				token := strings.ToLower(strings.TrimSpace(tmpl[i+1 : i+end]))
				switch token {
				case "page":
					out.WriteString(vars.page)
					i += end + 1
					continue
				case "total":
					out.WriteString(vars.total)
					i += end + 1
					continue
				case "doc_total":
					out.WriteString(vars.docTotal)
					i += end + 1
					continue
				case "date":
					out.WriteString(vars.date)
					i += end + 1
					continue
				case "bates":
					out.WriteString(vars.bates)
					i += end + 1
					continue
				case "title":
					out.WriteString(vars.title)
					i += end + 1
					continue
				case "author":
					out.WriteString(vars.author)
					i += end + 1
					continue
				case "filename":
					out.WriteString(vars.filename)
					i += end + 1
					continue
				case "heading":
					out.WriteString(vars.heading)
					i += end + 1
					continue
				case "heading1":
					out.WriteString(vars.heading1)
					i += end + 1
					continue
				}
			}
		}
		out.WriteByte(tmpl[i])
		i++
	}
	text := strings.ReplaceAll(strings.ReplaceAll(out.String(), "\r\n", "\n"), "\r", "\n")
	text = strings.ReplaceAll(text, "\t", " ")
	if strings.TrimSpace(text) == "" {
		return ""
	}
	return text
}

// resolveBandSlots 根据首页不同与奇偶页不同配置选取当前页生效的三栏模板
// 入参: band 单侧配置, differentFirst 是否首页不同, differentOddEven 是否奇偶页不同, isFirst 是否范围首页, isEven 是否偶数页
// 返回: HeaderFooterSlots 当前页生效的三栏模板
func resolveBandSlots(band HeaderFooterBand, differentFirst, differentOddEven, isFirst, isEven bool) HeaderFooterSlots {
	if differentFirst && isFirst {
		return band.First
	}
	if differentOddEven && isEven {
		return band.Even
	}
	return band.Normal
}

// newHeaderFooterRuleID 生成随机规则标识
// 返回: string 唯一规则标识
func newHeaderFooterRuleID() string {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	return "hf-" + hex.EncodeToString(raw[:])
}

// headerFooterMetadataFontSafe 核对页眉页脚内部标引JSON不包含字体资源编号或未知字段
// 入参: value 标引条目JSON文本
// 返回: bool 是否可安全交由标准图元统计字体引用
func headerFooterMetadataFontSafe(value string) bool {
	var meta headerFooterMetadata
	decoder := json.NewDecoder(bytes.NewBufferString(value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&meta); err != nil {
		return false
	}
	if decoder.Decode(new(any)) != io.EOF || meta.Version != 1 || strings.TrimSpace(meta.Rule.ID) == "" {
		return false
	}
	if meta.Rule.Header.Font != "" || meta.Rule.Footer.Font != "" {
		return false
	}
	return meta.Rule.Validate() == nil
}

// parseHeaderFooterMetadata 解析并校验单条页眉页脚标引JSON
// 入参: text 原始JSON文本, meta 输出结构指针
// 返回: error 解析或校验错误
func parseHeaderFooterMetadata(text string, meta *headerFooterMetadata) error {
	if err := json.Unmarshal([]byte(text), meta); err != nil {
		return err
	}
	if meta.Version != 1 || strings.TrimSpace(meta.Rule.ID) == "" {
		return fmt.Errorf("invalid header/footer metadata version or id")
	}
	return meta.Rule.Validate()
}

// encodeHeaderFooterEntryFragment 编码单条页眉页脚标引Entry及其多页ObjectRef子节点
// 入参: entry 规则元数据与页对象引用映射
// 返回: []byte Entry XML片段, error 编码错误
func encodeHeaderFooterEntryFragment(entry headerFooterStoredEntry) ([]byte, error) {
	stored := entry.meta
	stored.Version = 1
	stored.Rule.Header.Font = ""
	stored.Rule.Footer.Font = ""
	payload, err := json.Marshal(stored)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.Grow(len(payload) + len(entry.refs)*32 + 32)
	buf.WriteString("<Entry>")
	if err := xml.EscapeText(&buf, payload); err != nil {
		return nil, err
	}
	pageIDs := make([]string, 0, len(entry.refs))
	for pid := range entry.refs {
		pageIDs = append(pageIDs, pid)
	}
	slices.Sort(pageIDs)
	for _, pid := range pageIDs {
		ids := entry.refs[pid]
		if len(ids) == 0 {
			continue
		}
		buf.WriteString(`<ObjectRef PageRef="`)
		if err := xml.EscapeText(&buf, []byte(pid)); err != nil {
			return nil, err
		}
		buf.WriteString(`">`)
		if err := xml.EscapeText(&buf, []byte(strings.Join(ids, ","))); err != nil {
			return nil, err
		}
		buf.WriteString("</ObjectRef>")
	}
	buf.WriteString("</Entry>")
	return buf.Bytes(), nil
}

// measureHeaderFooterLineWidth 估算多行文本最长行的自然排版宽度（毫米）
// 入参: text 文本内容, size 字号（毫米）, metrics 字体度量
// 返回: float64 最大单行宽度（毫米）
func measureHeaderFooterLineWidth(text string, size float64, metrics FontMetrics) float64 {
	if text == "" || metrics == nil || metrics.UnitsPerEm() == 0 {
		return 0
	}
	unit := size / float64(metrics.UnitsPerEm())
	maxW := 0.0
	for _, line := range strings.Split(text, "\n") {
		w := 0.0
		for _, r := range line {
			w += float64(metrics.GlyphAdvance(metrics.GlyphIndex(r))) * unit
		}
		if w > maxW {
			maxW = w
		}
	}
	return maxW
}

// allocateHeaderFooterSlots 根据左中右三栏实测宽度智能分配互不碰撞的水平栏位
// 入参: leftText 左栏文本, centerText 中栏文本, rightText 右栏文本, contentLeft 内容区左边界, availW 可用总宽度, size 字号, metrics 字体度量
// 返回: []headerFooterSlotBox 分配完成的非空栏位切片
func allocateHeaderFooterSlots(leftText, centerText, rightText string, contentLeft, availW, size float64, metrics FontMetrics) []headerFooterSlotBox {
	hasL, hasC, hasR := leftText != "", centerText != "", rightText != ""
	count := 0
	if hasL {
		count++
	}
	if hasC {
		count++
	}
	if hasR {
		count++
	}
	if count == 0 {
		return nil
	}
	if count == 1 {
		switch {
		case hasL:
			return []headerFooterSlotBox{{text: leftText, align: "left", x: contentLeft, w: availW, wrap: true}}
		case hasC:
			return []headerFooterSlotBox{{text: centerText, align: "center", x: contentLeft, w: availW, wrap: true}}
		default:
			return []headerFooterSlotBox{{text: rightText, align: "right", x: contentLeft, w: availW, wrap: true}}
		}
	}
	gap := min(availW*0.08, max(2.0, size*0.6))
	wL := measureHeaderFooterLineWidth(leftText, size, metrics)
	wC := measureHeaderFooterLineWidth(centerText, size, metrics)
	wR := measureHeaderFooterLineWidth(rightText, size, metrics)
	pad := 0.6
	if hasL && hasR && !hasC {
		if wL+wR+gap+pad*2 <= availW {
			leftW := min(availW-gap, wL+pad)
			rightW := min(availW-gap-leftW, wR+pad)
			return []headerFooterSlotBox{
				{text: leftText, align: "left", x: contentLeft, w: max(1, leftW), wrap: false},
				{text: rightText, align: "right", x: contentLeft + availW - max(1, rightW), w: max(1, rightW), wrap: false},
			}
		}
		budget := max(2, availW-gap)
		ratio := 0.5
		if wL+wR > 0 {
			ratio = min(0.75, max(0.25, wL/(wL+wR)))
		}
		leftW := budget * ratio
		rightW := budget - leftW
		return []headerFooterSlotBox{
			{text: leftText, align: "left", x: contentLeft, w: leftW, wrap: true},
			{text: rightText, align: "right", x: contentLeft + leftW + gap, w: rightW, wrap: true},
		}
	}
	mid := availW / 2
	centerHalf := wC/2 + pad/2
	leftFits := !hasL || wL+pad+gap <= mid-centerHalf
	rightFits := !hasR || mid+centerHalf+gap <= availW-wR-pad
	if leftFits && rightFits {
		var out []headerFooterSlotBox
		if hasL {
			lw := max(1, min(mid-centerHalf-gap, wL+pad))
			out = append(out, headerFooterSlotBox{text: leftText, align: "left", x: contentLeft, w: lw, wrap: false})
		}
		cw := max(1, min(availW, wC+pad))
		out = append(out, headerFooterSlotBox{text: centerText, align: "center", x: contentLeft + (availW-cw)/2, w: cw, wrap: false})
		if hasR {
			rw := max(1, min(availW-(mid+centerHalf+gap), wR+pad))
			out = append(out, headerFooterSlotBox{text: rightText, align: "right", x: contentLeft + availW - rw, w: rw, wrap: false})
		}
		return out
	}
	if hasL && hasC && !hasR {
		budget := max(2, availW-gap)
		cW := min(budget*0.6, max(budget*0.35, wC+pad))
		lW := max(1, budget-cW)
		return []headerFooterSlotBox{
			{text: leftText, align: "left", x: contentLeft, w: lW, wrap: true},
			{text: centerText, align: "center", x: contentLeft + lW + gap, w: cW, wrap: true},
		}
	}
	if !hasL && hasC && hasR {
		budget := max(2, availW-gap)
		cW := min(budget*0.6, max(budget*0.35, wC+pad))
		rW := max(1, budget-cW)
		return []headerFooterSlotBox{
			{text: centerText, align: "center", x: contentLeft, w: cW, wrap: true},
			{text: rightText, align: "right", x: contentLeft + cW + gap, w: rW, wrap: true},
		}
	}
	budget := max(3, availW-gap*2)
	cW := min(budget*0.46, max(budget*0.28, wC+pad))
	sideW := max(1, (budget-cW)/2)
	return []headerFooterSlotBox{
		{text: leftText, align: "left", x: contentLeft, w: sideW, wrap: true},
		{text: centerText, align: "center", x: contentLeft + sideW + gap, w: cW, wrap: true},
		{text: rightText, align: "right", x: contentLeft + sideW + gap + cW + gap, w: sideW, wrap: true},
	}
}

// buildHeaderFooterUnderlinePaths 按排版后的文字基线和每行真实宽度生成标准下划线路径图元
// 入参: obj 已排版文字对象, box 文字对象页面包围盒, color 线条RGB颜色, alpha 透明度指针, metrics 字体度量
// 返回: []GraphicObject 下划线路径图元列表
func buildHeaderFooterUnderlinePaths(obj *TextObject, box Box, color string, alpha *int, metrics FontMetrics) []GraphicObject {
	if obj == nil || len(obj.TextCode) == 0 || metrics == nil || metrics.UnitsPerEm() == 0 {
		return nil
	}
	unit := obj.Size / float64(metrics.UnitsPerEm())
	thickness := max(0.05, obj.Size*0.05)
	offset := obj.Size * 0.1
	var paths []GraphicObject
	for _, tc := range obj.TextCode {
		runes := textCodeRunes(tc.Value)
		if len(runes) == 0 {
			continue
		}
		xVal, errX := strconv.ParseFloat(strings.TrimSpace(tc.X), 64)
		yVal, errY := strconv.ParseFloat(strings.TrimSpace(tc.Y), 64)
		if errX != nil || errY != nil {
			continue
		}
		lineW := 0.0
		if len(runes) > 1 {
			vals := textPositionValues{data: tc.DeltaX, compressed: true}
			for range len(runes) - 1 {
				if v, ok := vals.next(); ok {
					lineW += v
				}
			}
		}
		last := runes[len(runes)-1]
		lineW += float64(metrics.GlyphAdvance(metrics.GlyphIndex(last))) * unit
		if lineW <= 0 {
			continue
		}
		rect := Box{X: box.X + xVal, Y: box.Y + yVal + offset, W: lineW, H: thickness}
		fill, stroke := true, false
		p := &PathObject{
			Boundary:        editorBoxString(rect),
			Fill:            &fill,
			Stroke:          &stroke,
			Alpha:           alpha,
			FillColor:       &FillColor{Value: color},
			AbbreviatedData: fmt.Sprintf("M 0 0 L %s 0 L %s %s L 0 %s C", ofdNumber(rect.W), ofdNumber(rect.W), ofdNumber(rect.H), ofdNumber(rect.H)),
		}
		paths = append(paths, GraphicObject{Type: "PathObject", PathObject: p})
	}
	return paths
}

// buildHeaderFooterRuleLine 生成页眉或页脚的水平分隔线路径图元（支持实线、虚线与双线）
// 入参: x1 起点X, x2 终点X, y 中心线Y, line 分隔线样式, alpha 透明度指针
// 返回: []GraphicObject 分隔线路径图元, float64 线组总高度
func buildHeaderFooterRuleLine(x1, x2, y float64, line HeaderFooterLine, alpha *int) ([]GraphicObject, float64) {
	if line.Style == "" || line.Style == HeaderFooterLineNone || x2 <= x1 {
		return nil, 0
	}
	w := line.Width
	if w <= 0 {
		w = defaultHeaderFooterLineWidth
	}
	color := line.Color
	if color == "" {
		color = defaultHeaderFooterLineColor
	}
	makeSingle := func(cy float64, dashed bool) GraphicObject {
		half := w / 2
		box := Box{X: x1, Y: cy - half, W: x2 - x1, H: max(w, 0.01)}
		fill, stroke := false, true
		p := &PathObject{
			Boundary:        editorBoxString(box),
			Fill:            &fill,
			Stroke:          &stroke,
			Alpha:           alpha,
			LineWidth:       w,
			LineWidthSet:    true,
			Cap:             "Butt",
			StrokeColor:     &StrokeColor{Value: color},
			AbbreviatedData: fmt.Sprintf("M 0 %s L %s %s", ofdNumber(half), ofdNumber(box.W), ofdNumber(half)),
		}
		if dashed {
			p.DashPattern = fmt.Sprintf("%s %s", ofdNumber(max(0.8, w*3.2)), ofdNumber(max(0.6, w*2.2)))
			p.DashPatternSet = true
		}
		return GraphicObject{Type: "PathObject", PathObject: p}
	}
	switch line.Style {
	case HeaderFooterLineDashed:
		return []GraphicObject{makeSingle(y, true)}, w
	case HeaderFooterLineDouble:
		sep := max(0.6, w*2.4)
		return []GraphicObject{makeSingle(y-sep/2, false), makeSingle(y+sep/2, false)}, sep + w
	default:
		return []GraphicObject{makeSingle(y, false)}, w
	}
}

// resolveHeaderFooterBandMetrics 按页面方向与物理尺寸解析页眉或页脚实际距纸边偏移及左右页边距
// 入参: band 单侧配置, phys 页面物理边界
// 返回: edge 垂直距纸边偏移, ml 左边距, mr 右边距（均为毫米）
func resolveHeaderFooterBandMetrics(band HeaderFooterBand, phys Box) (edge, ml, mr float64) {
	defEdge := defaultHeaderFooterPortraitEdgeOffset
	defMargin := defaultHeaderFooterPortraitMargin
	if phys.W > phys.H {
		defEdge = defaultHeaderFooterLandscapeEdgeOffset
		defMargin = defaultHeaderFooterLandscapeMargin
	}
	edge = band.EdgeOffset
	if edge <= 0 {
		edge = min(defEdge, phys.H*0.08)
	}
	if maxEdge := phys.H * 0.45; edge > maxEdge {
		edge = maxEdge
	}
	ml = band.MarginLeft
	if ml <= 0 {
		ml = min(defMargin, phys.W*0.12)
	}
	mr = band.MarginRight
	if mr <= 0 {
		mr = min(defMargin, phys.W*0.12)
	}
	if ml+mr >= phys.W-4 {
		scale := max(0.0, phys.W-4) / max(1, ml+mr)
		ml *= scale
		mr *= scale
	}
	return edge, ml, mr
}

// resolveHeaderFooterTargetPages 解析规则匹配的零基页码序列，refresh为true时自动裁剪失效高页码
// 入参: pagesExpr 页码范围表达式, count 当前总页数, refresh 是否为刷新模式
// 返回: []int 零基页码列表, error 范围表达式错误
func resolveHeaderFooterTargetPages(pagesExpr string, count int, refresh bool) ([]int, error) {
	if count == 0 {
		return nil, fmt.Errorf("document has no pages")
	}
	expr := strings.TrimSpace(pagesExpr)
	if expr == "" {
		out := make([]int, count)
		for i := range count {
			out[i] = i
		}
		return out, nil
	}
	if !refresh {
		return ParsePageRange(expr, count)
	}
	parsed, err := ParsePageRange(expr, count)
	if err == nil {
		return parsed, nil
	}
	var out []int
	seen := make(map[int]bool)
	for _, part := range strings.Split(strings.ReplaceAll(expr, "，", ","), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if dash := strings.IndexByte(part, '-'); dash >= 0 {
			a, errA := strconv.Atoi(strings.TrimSpace(part[:dash]))
			b, errB := strconv.Atoi(strings.TrimSpace(part[dash+1:]))
			if errA != nil || errB != nil || a < 1 || b < a {
				continue
			}
			for p := a; p <= min(b, count); p++ {
				if !seen[p-1] {
					seen[p-1] = true
					out = append(out, p-1)
				}
			}
		} else {
			p, errP := strconv.Atoi(part)
			if errP != nil || p < 1 || p > count {
				continue
			}
			if !seen[p-1] {
				seen[p-1] = true
				out = append(out, p-1)
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// collectOtherHeaderFooterRefs 汇总除指定索引外其他页眉页脚规则在各页上的受管对象标识集合
// 入参: entries 托管规则列表, skipIdx 需跳过的目标规则索引（负值表示不跳过）
// 返回: map[string]map[string]bool 页标识到受管对象集合的映射
func collectOtherHeaderFooterRefs(entries []headerFooterStoredEntry, skipIdx int) map[string]map[string]bool {
	otherRefsByPage := make(map[string]map[string]bool)
	for i, entry := range entries {
		if i == skipIdx {
			continue
		}
		for pid, oids := range entry.refs {
			if otherRefsByPage[pid] == nil {
				otherRefsByPage[pid] = make(map[string]bool, len(oids))
			}
			for _, oid := range oids {
				otherRefsByPage[pid][editorResourceID(oid)] = true
			}
		}
	}
	return otherRefsByPage
}

// valid 判断缩容变换参数是否有效且为真实缩小变换
// 返回: bool 参数是否有效
func (s headerFooterShrinkState) valid() bool {
	return finite(s.Scale) && finite(s.TX) && finite(s.TY) && s.Scale > 1e-6 && s.Scale < 1
}

// inverseMatrix 返回单页缩容变换对应的解析逆矩阵
// 返回: Matrix 还原仿射矩阵
func (s headerFooterShrinkState) inverseMatrix() Matrix {
	inv := 1 / s.Scale
	return Matrix{a: inv, d: inv, e: -s.TX * inv, f: -s.TY * inv}
}

// equalTransform 判断两次缩容的缩放与平移是否在误差容限内一致
// 入参: other 待比较的缩容矩阵
// 返回: bool 是否一致
func (s headerFooterShrinkState) equalTransform(other Matrix) bool {
	return math.Abs(s.Scale-other.a) <= 1e-5 && math.Abs(s.TX-other.e) <= 1e-3 && math.Abs(s.TY-other.f) <= 1e-3
}

// headerFooterShrinkMatrix 计算页面为避让页眉页脚所需的等比缩容仿射矩阵
// 入参: phys 页面物理边界, headerRender 页眉构建结果, footerRender 页脚构建结果
// 返回: Matrix 缩容矩阵, bool 是否需要缩容
func headerFooterShrinkMatrix(phys Box, headerRender, footerRender headerFooterBandRender) (Matrix, bool) {
	padTop := 0.0
	if headerRender.active {
		padTop = max(0, headerRender.bottom-phys.Y+2.0)
	}
	padBottom := 0.0
	if footerRender.active {
		padBottom = max(0, phys.Y+phys.H-footerRender.top+2.0)
	}
	if (padTop <= 0 && padBottom <= 0) || padTop+padBottom >= phys.H*0.6 {
		return IdentityMatrix(), false
	}
	scale := (phys.H - padTop - padBottom) / phys.H
	tx := phys.X + (phys.W-phys.W*scale)/2 - phys.X*scale
	ty := phys.Y + padTop - phys.Y*scale
	return Matrix{a: scale, d: scale, e: tx, f: ty}, true
}

// collectOtherHeaderFooterShrunk 汇总除指定索引外其他规则持有的已缩容页标识集合
// 入参: entries 托管规则列表, skipIdx 需跳过的目标规则索引（负值表示不跳过）
// 返回: map[string]bool 已缩容页标识集合
func collectOtherHeaderFooterShrunk(entries []headerFooterStoredEntry, skipIdx int) map[string]bool {
	out := make(map[string]bool)
	for i, entry := range entries {
		if i == skipIdx {
			continue
		}
		for pid, rec := range entry.meta.Shrunk {
			if key := editorResourceID(pid); key != "" && rec.valid() {
				out[key] = true
			}
		}
		for _, pid := range entry.meta.LegacyShrunkPages {
			if key := editorResourceID(pid); key != "" {
				out[key] = true
			}
		}
	}
	return out
}

// IsEmpty 判断三栏文本模板是否全部为空
// 返回: bool 是否全空
func (s HeaderFooterSlots) IsEmpty() bool {
	return strings.TrimSpace(s.Left) == "" && strings.TrimSpace(s.Center) == "" && strings.TrimSpace(s.Right) == ""
}

// hasText 判断页眉或页脚带在当前页型设置下是否包含非空文本模板
// 入参: differentFirst 是否启用首页不同, differentOddEven 是否启用奇偶页不同
// 返回: bool 是否包含文本内容
func (b HeaderFooterBand) hasText(differentFirst, differentOddEven bool) bool {
	if !b.Normal.IsEmpty() {
		return true
	}
	if differentFirst && !b.First.IsEmpty() {
		return true
	}
	return differentOddEven && !b.Even.IsEmpty()
}

// HasContent 判断页眉或页脚带在当前页型设置下是否包含任何文本或分隔线内容
// 入参: differentFirst 是否启用首页不同, differentOddEven 是否启用奇偶页不同
// 返回: bool 是否包含有效配置
func (b HeaderFooterBand) HasContent(differentFirst, differentOddEven bool) bool {
	if b.hasText(differentFirst, differentOddEven) {
		return true
	}
	return b.Line.Style != "" && b.Line.Style != HeaderFooterLineNone
}

// Format 按贝茨编号配置格式化指定序号
// 入参: seq 序号值
// 返回: string 格式化后的贝茨编号字符串
func (o BatesOptions) Format(seq int) string {
	return FormatBatesNumber(o, seq)
}

// Clone 返回页眉页脚规则的独立副本
// 返回: HeaderFooterRule 规则副本
func (r HeaderFooterRule) Clone() HeaderFooterRule {
	return r
}

// Normalize 规整规则中的颜色、默认枚举与零值字段，不修改原值
// 返回: HeaderFooterRule 规整后的规则副本
func (r HeaderFooterRule) Normalize() HeaderFooterRule {
	out := r
	out.ID = strings.TrimSpace(out.ID)
	out.Name = strings.TrimSpace(out.Name)
	out.Pages = strings.TrimSpace(out.Pages)
	if out.Parity == "" {
		out.Parity = HeaderFooterParityAll
	}
	if out.Overlap == "" {
		out.Overlap = HeaderFooterOverlapOverlay
	}
	if out.PageStyle == "" {
		out.PageStyle = PageNumberArabic
	}
	if out.PageStart <= 0 {
		out.PageStart = 1
	}
	if strings.TrimSpace(out.DateFormat) == "" {
		out.DateFormat = defaultHeaderFooterDateFormat
	}
	out.Header = normalizeHeaderFooterBand(out.Header)
	out.Footer = normalizeHeaderFooterBand(out.Footer)
	return out
}

// Validate 校验规则字段合法性及颜色、尺寸、枚举范围
// 返回: error 校验失败原因
func (r HeaderFooterRule) Validate() error {
	switch r.Parity {
	case "", HeaderFooterParityAll, HeaderFooterParityOdd, HeaderFooterParityEven:
	default:
		return fmt.Errorf("invalid header/footer parity %q", r.Parity)
	}
	switch r.Overlap {
	case "", HeaderFooterOverlapOverlay, HeaderFooterOverlapShrink, HeaderFooterOverlapOverwrite:
	default:
		return fmt.Errorf("invalid header/footer overlap mode %q", r.Overlap)
	}
	switch r.PageStyle {
	case "", PageNumberArabic, PageNumberPadded, PageNumberChinese, PageNumberChineseUpper, PageNumberRomanUpper, PageNumberRomanLower, PageNumberAlphaUpper, PageNumberAlphaLower:
	default:
		return fmt.Errorf("invalid page number style %q", r.PageStyle)
	}
	if r.PageStart < 0 {
		return fmt.Errorf("invalid header/footer page start %d", r.PageStart)
	}
	if r.Bates.Digits < 0 || r.Bates.Start < 0 || r.Bates.Step < 0 {
		return fmt.Errorf("invalid bates numbering options")
	}
	if err := validateHeaderFooterBand("header", r.Header); err != nil {
		return err
	}
	if err := validateHeaderFooterBand("footer", r.Footer); err != nil {
		return err
	}
	if !r.Header.HasContent(r.DifferentFirst, r.DifferentOddEven) && !r.Footer.HasContent(r.DifferentFirst, r.DifferentOddEven) {
		return fmt.Errorf("header/footer rule must specify header or footer content")
	}
	return nil
}
