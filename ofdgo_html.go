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
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/xiaoqidun/gfxgo"
	baseimage "github.com/xiaoqidun/ofdgo/internal/base/image"
	"github.com/xiaoqidun/ooxgo"
)

// HTML导出模式枚举常量
const (
	// HTMLModeAuto 根据源文档自动选择最佳HTML模式（多页PPTX或含动画、页面切换效果的PPTX选演示模式，其余DOCX、XLSX、单页静态PPTX与OFD选固定版式）
	HTMLModeAuto HTMLMode = iota
	// HTMLModeFixed 高保真固定版式单文件HTML
	HTMLModeFixed
	// HTMLModeFlow 流式语义HTML
	HTMLModeFlow
	// HTMLModeSlides 动态交互幻灯片HTML
	HTMLModeSlides
)

// HTML默认语言与内置图标SVG常量
const (
	htmlDefaultLang = "zh-CN"
	htmlIconSide    = `<svg width="15" height="15" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.45" stroke-linecap="round" stroke-linejoin="round"><rect x="2" y="2.5" width="12" height="11" rx="2"/><path d="M5.8 2.5v11"/></svg>`
	htmlIconPrev    = `<svg width="15" height="15" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M10 3.5L5.5 8 10 12.5"/></svg>`
	htmlIconNext    = `<svg width="15" height="15" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M6 3.5L10.5 8 6 12.5"/></svg>`
	htmlIconNotes   = `<svg width="15" height="15" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.45" stroke-linecap="round" stroke-linejoin="round"><rect x="2.5" y="2.5" width="11" height="11" rx="2"/><path d="M5 6h6M5 9.2h4"/></svg>`
	htmlIconTheme   = `<svg width="15" height="15" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.45" stroke-linecap="round" stroke-linejoin="round"><circle cx="8" cy="8" r="2.8"/><path d="M8 1.8v1.4M8 12.8v1.4M1.8 8h1.4M12.8 8h1.4M3.6 3.6l1 1M11.4 11.4l1 1M12.4 3.6l-1 1M4.6 11.4l-1 1"/></svg>`
	htmlIconFS      = `<svg width="15" height="15" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.45" stroke-linecap="round" stroke-linejoin="round"><path d="M2.5 5.8V3.5a1 1 0 0 1 1-1h2.3M10.2 2.5h2.3a1 1 0 0 1 1 1v2.3M13.5 10.2v2.3a1 1 0 0 1-1 1h-2.3M5.8 13.5H3.5a1 1 0 0 1-1-1v-2.3"/></svg>`
	htmlIconClose   = `<svg width="15" height="15" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"><path d="M4 4l8 8M12 4l-8 8"/></svg>`
)

// 流式语义HTML内容块类型枚举
const (
	flowBlockLine uint8 = iota
	flowBlockTable
	flowBlockImage
	flowBlockMath
	flowBlockVector
)

// HTMLMode 表示HTML导出的版面与交互模式
type HTMLMode uint8

// HTMLOptions 配置HTML导出的版面模式、语言、交互与嵌入选项
// TextAsPath仅在OOX源文档直出HTML的SVG内联阶段将文字转为矢量路径，原生OFD导出忽略该项
type HTMLOptions struct {
	Title                 string   `json:"title,omitempty"`
	Lang                  string   `json:"lang,omitempty"`
	Mode                  HTMLMode `json:"mode,omitempty"`
	IncludeOutline        *bool    `json:"includeOutline,omitempty"`
	IncludeNotes          bool     `json:"includeNotes,omitempty"`
	InteractiveAnimations *bool    `json:"interactiveAnimations,omitempty"`
	AutoPlayMs            int      `json:"autoPlayMs,omitempty"`
	TextAsPath            bool     `json:"textAsPath,omitempty"`
	Embed                 bool     `json:"embed,omitempty"`
}

// htmlL10n 保存单文件HTML导出按语言自适应的界面提示文案集合
type htmlL10n struct {
	docTitle    string
	presTitle   string
	outlineBtn  string
	notesBtn    string
	fsBtn       string
	prevBtn     string
	nextBtn     string
	themeBtn    string
	collapseBtn string
	expandBtn   string
	pageFmt     string
	attachLabel string
	attachHead  string
}

// htmlOutlineNode 保存HTML大纲侧边栏导航树节点
type htmlOutlineNode struct {
	title        string
	page         int
	anchorID     string
	href         string
	isAttachment bool
	children     []htmlOutlineNode
}

// htmlDestAnchor 保存页面内基于物理坐标生成的精准跳转定位锚点
type htmlDestAnchor struct {
	id      string
	pageIdx int
	hasLeft bool
	leftMM  float64
	hasTop  bool
	topMM   float64
}

// htmlAttachmentItem 保存HTML文档附件清单中单条可见附件元数据与可选内联下载载荷
type htmlAttachmentItem struct {
	id        string
	safeID    string
	name      string
	format    string
	sizeBytes int64
	dataURI   string
}

// htmlPageSizeDef 保存按毫米尺寸去重后的命名CSS@page规则
type htmlPageSizeDef struct {
	name   string
	width  float64
	height float64
}

// htmlSharedImageAsset 保存跨页去重后的单张内嵌图像Data URI与可选SVG符号定义参数
type htmlSharedImageAsset struct {
	id      string
	dataURI string
	width   int
	height  int
	useSym  bool
}

// htmlFontDedupKey 按字体族名、归一化字重与样式组合去重@font-face定义
type htmlFontDedupKey struct {
	name   string
	weight int
	style  string
}

// htmlRenderedSVGPage 保存单页固定版式或幻灯片SVG片段、物理尺寸、原点偏移、批注与坐标锚点
type htmlRenderedSVGPage struct {
	originXMM float64
	originYMM float64
	widthMM   float64
	heightMM  float64
	sizeClass string
	svgHTML   string
	title     string
	notes     []ooxExtractedComment
	anchors   []htmlDestAnchor
}

// htmlFlowVectorBlock 保存流式HTML中聚类导出的内联矢量SVG块及位置
type htmlFlowVectorBlock struct {
	bounds  gfxgo.Rect
	svgHTML string
	order   int
}

// htmlFlowRunItem 保存流式HTML单行解析后的富文本片段及其行级上下标与底纹状态
type htmlFlowRunItem struct {
	item        ooxExtractedText
	sup         bool
	sub         bool
	bg          *gfxgo.Color
	spaceBefore bool
}

// htmlFlowBlockItem 表示流式语义HTML单页按纵坐标排序的内容块
type htmlFlowBlockItem struct {
	kind    uint8
	y       float64
	order   int
	line    *ooxVisualLine
	table   *ooxExportTable
	image   *ooxExtractedImage
	math    *ooxExtractedMath
	mathSVG string
	vector  *htmlFlowVectorBlock
}

// htmlFlowListFrame 保存多级嵌套流式HTML列表单层标签与列表项开闭状态
type htmlFlowListFrame struct {
	tag      string
	openItem bool
}

// htmlFlowListWriter 维护流式HTML多级嵌套有序或无序列表的开闭状态与缩进阶梯
type htmlFlowListWriter struct {
	bw      *bufio.Writer
	stack   []htmlFlowListFrame
	indents []float64
}

// htmlFlowCSSFlags 记录流式HTML页面实际使用到的区块类型以按需输出最小样式表
type htmlFlowCSSFlags struct {
	hasOutline bool
	hasTable   bool
	hasFig     bool
	hasVector  bool
	hasMath    bool
	hasNote    bool
	hasHeader  bool
	hasFooter  bool
	hasAttach  bool
	hasList    bool
	embed      bool
}

// htmlPageWorkResult 保存并发单遍渲染单页SVG、资源、文本层、链接与批注的中间结果
type htmlPageWorkResult struct {
	box        Box
	wMM        float64
	hMM        float64
	svgRaw     string
	res        SVGResources
	rasterUsed bool
	rasterRes  SVGResources
	rasterRaw  string
	pageText   *PageText
	links      []PageLink
	notes      []ooxExtractedComment
	err        error
}

// cloneHTMLOptions 深拷贝HTML导出选项以隔离指针引用
// 入参: options 源HTML导出选项
// 返回: HTMLOptions 独立副本
func cloneHTMLOptions(options HTMLOptions) HTMLOptions {
	if options.IncludeOutline != nil {
		v := *options.IncludeOutline
		options.IncludeOutline = &v
	}
	if options.InteractiveAnimations != nil {
		v := *options.InteractiveAnimations
		options.InteractiveAnimations = &v
	}
	return options
}

// htmlOptionsActive 判断HTML导出选项是否包含非零配置
// 入参: options HTML导出选项
// 返回: bool 是否含非默认配置
func htmlOptionsActive(options HTMLOptions) bool {
	return strings.TrimSpace(options.Title) != "" || strings.TrimSpace(options.Lang) != "" || options.Mode != HTMLModeAuto || options.IncludeOutline != nil || options.IncludeNotes || options.InteractiveAnimations != nil || options.AutoPlayMs > 0 || options.TextAsPath || options.Embed
}

// htmlEffectiveLang 返回生效的HTML文档语言标识，缺省回退zh-CN
// 入参: options HTML导出选项
// 返回: string HTML lang属性值
func htmlEffectiveLang(options HTMLOptions) string {
	if lang := strings.TrimSpace(options.Lang); lang != "" {
		return lang
	}
	return htmlDefaultLang
}

// htmlStringsForLang 根据HTML语言标识返回风格一致的中英文界面文案集合
// 入参: lang HTML lang属性值
// 返回: htmlL10n 本地化文案集合
func htmlStringsForLang(lang string) htmlL10n {
	low := strings.ToLower(strings.TrimSpace(lang))
	if low == "" || strings.HasPrefix(low, "zh") {
		return htmlL10n{
			docTitle:    "文档",
			presTitle:   "演示",
			outlineBtn:  "目录",
			notesBtn:    "备注",
			fsBtn:       "全屏",
			prevBtn:     "上页",
			nextBtn:     "下页",
			themeBtn:    "主题",
			collapseBtn: "收起",
			expandBtn:   "目录",
			pageFmt:     "第%d页",
			attachLabel: "附件",
			attachHead:  "附件",
		}
	}
	return htmlL10n{
		docTitle:    "Document",
		presTitle:   "Presentation",
		outlineBtn:  "Outline",
		notesBtn:    "Notes",
		fsBtn:       "Fullscreen",
		prevBtn:     "Previous",
		nextBtn:     "Next",
		themeBtn:    "Theme",
		collapseBtn: "Collapse",
		expandBtn:   "Outline",
		pageFmt:     "Page %d",
		attachLabel: "Attachment",
		attachHead:  "Attachments",
	}
}

// htmlInteractiveAnimationsValue 解析InteractiveAnimations有效开关，未显式设置时默认开启
// 入参: options HTML导出选项
// 返回: bool 是否启用交互动画
func htmlInteractiveAnimationsValue(options HTMLOptions) bool {
	if options.InteractiveAnimations != nil {
		return *options.InteractiveAnimations
	}
	return true
}

// htmlResolveOutlines 依据三态IncludeOutline策略决定最终是否渲染目录侧栏与目录节点
// 入参: options HTML导出选项, realOutlines 文档真实大纲节点, pageCount 导出总页数, pageTitles 可选页标题切片
// 返回: bool 是否渲染目录侧栏, []htmlOutlineNode 生效目录节点
func htmlResolveOutlines(options HTMLOptions, realOutlines []htmlOutlineNode, pageCount int, pageTitles []string) (bool, []htmlOutlineNode) {
	if options.IncludeOutline != nil {
		if !*options.IncludeOutline {
			return false, nil
		}
		if len(realOutlines) > 0 {
			return true, realOutlines
		}
		if pageCount > 1 {
			l10n := htmlStringsForLang(htmlEffectiveLang(options))
			auto := make([]htmlOutlineNode, pageCount)
			for i := range pageCount {
				t := fmt.Sprintf(l10n.pageFmt, i+1)
				if i < len(pageTitles) && strings.TrimSpace(pageTitles[i]) != "" {
					t = pageTitles[i]
				}
				auto[i] = htmlOutlineNode{title: t, page: i, anchorID: "page-" + strconv.Itoa(i+1)}
			}
			return true, auto
		}
		return false, nil
	}
	if pageCount > 1 && len(realOutlines) > 0 {
		return true, realOutlines
	}
	return false, nil
}

// htmlFormatMM 将毫米坐标紧凑格式化为CSS数值字符串，保留负值坐标语义
// 入参: v 毫米数值
// 返回: string 紧凑浮点文本
func htmlFormatMM(v float64) string {
	if !finite(v) || math.Abs(v) < 0.005 {
		return "0"
	}
	s := strconv.FormatFloat(v, 'f', 2, 64)
	s = strings.TrimRight(s, "0")
	s = strings.TrimRight(s, ".")
	if s == "-0" {
		return "0"
	}
	return s
}

// htmlFormatNonNegMM 将非负毫米尺寸紧凑格式化为CSS数值字符串
// 入参: v 非负毫米尺寸
// 返回: string 紧凑浮点文本
func htmlFormatNonNegMM(v float64) string {
	if !finite(v) || v <= 0 {
		return "0"
	}
	return htmlFormatMM(v)
}

// htmlFormatMatrixVal 将仿射变换矩阵分量紧凑格式化为高精度SVG数值字符串
// 入参: v 矩阵分量
// 返回: string 紧凑数值串
func htmlFormatMatrixVal(v float64) string {
	if !finite(v) || math.Abs(v) < 1e-6 {
		return "0"
	}
	s := strconv.FormatFloat(v, 'f', 4, 64)
	s = strings.TrimRight(s, "0")
	s = strings.TrimRight(s, ".")
	if s == "-0" {
		return "0"
	}
	return s
}

// htmlAllocPageSizeMM 按0.01毫米精度去重分配命名CSS@page标识以支持横竖混排与异形页精确打印
// 入参: wMM 页宽(毫米), hMM 页高(毫米), reg 尺寸键到规则名映射, defs 规则切片指针
// 返回: string 命名@page标识
func htmlAllocPageSizeMM(wMM, hMM float64, reg map[string]string, defs *[]htmlPageSizeDef) string {
	rw := math.Round(wMM*100) / 100
	rh := math.Round(hMM*100) / 100
	key := htmlFormatNonNegMM(rw) + "x" + htmlFormatNonNegMM(rh)
	if name, ok := reg[key]; ok {
		return name
	}
	name := "ofdp" + strconv.Itoa(len(*defs))
	reg[key] = name
	*defs = append(*defs, htmlPageSizeDef{name: name, width: rw, height: rh})
	return name
}

// htmlIsExternalHTTPURI 判断已净化链接地址是否为外部HTTP或HTTPS网址
// 入参: href 安全链接地址
// 返回: bool 是否为外部HTTP/HTTPS链接
func htmlIsExternalHTTPURI(href string) bool {
	low := strings.ToLower(strings.TrimSpace(href))
	return strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://")
}

// sanitizeLinkURI 校验并过滤超链接目标地址，放行安全协议、页内锚点与安全相对路径并拦截危险协议与协议相对外链
// 入参: raw 原始链接地址, allowFragment 是否允许页内锚点(#开头)
// 返回: string 安全链接地址，不合法返回空串
func sanitizeLinkURI(raw string, allowFragment bool) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	if strings.HasPrefix(s, "//") {
		return ""
	}
	if strings.HasPrefix(s, "#") {
		if allowFragment && len(s) > 1 {
			return s
		}
		return ""
	}
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") || strings.HasPrefix(low, "mailto:") || strings.HasPrefix(low, "tel:") {
		return s
	}
	if strings.ContainsRune(s, '\\') {
		return ""
	}
	colonIdx := strings.IndexByte(s, ':')
	if colonIdx >= 0 {
		sepIdx := strings.IndexAny(s, "/?#")
		if sepIdx < 0 || colonIdx < sepIdx {
			return ""
		}
	}
	return s
}

// htmlWriteAnchorOpen 写出经过安全协议校验的超链接起始标签，仅外部HTTP/HTTPS链接添加新窗口打开属性
// 入参: bw 输出缓冲写入器, href 安全链接地址, className 可选CSS类名, title 可选悬浮提示, dataPage 可选目标页零基索引（负值省略）
func htmlWriteAnchorOpen(bw *bufio.Writer, href, className, title string, dataPage int) {
	_, _ = bw.WriteString(`<a`)
	if className != "" {
		_, _ = bw.WriteString(` class="`)
		_, _ = bw.WriteString(html.EscapeString(className))
		_ = bw.WriteByte('"')
	}
	_, _ = bw.WriteString(` href="`)
	_, _ = bw.WriteString(html.EscapeString(href))
	_ = bw.WriteByte('"')
	if htmlIsExternalHTTPURI(href) {
		_, _ = bw.WriteString(` target="_blank" rel="noopener noreferrer"`)
	}
	if title != "" {
		_, _ = bw.WriteString(` title="`)
		_, _ = bw.WriteString(html.EscapeString(title))
		_ = bw.WriteByte('"')
	}
	if dataPage >= 0 {
		_, _ = bw.WriteString(` data-target-page="`)
		_, _ = bw.WriteString(strconv.Itoa(dataPage))
		_ = bw.WriteByte('"')
	}
	_ = bw.WriteByte('>')
}

// htmlSafeAnchorID 将任意标识符规范化为仅含字母数字与连字符的安全HTML锚点后缀
// 入参: raw 原始标识, fallback 回退序号标识
// 返回: string 安全锚点标识
func htmlSafeAnchorID(raw, fallback string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return fallback
	}
	return b.String()
}

// htmlBuildPageIndexByID 构建页面资源ID到导出页零基索引的映射表
// 入参: pages 导出页面切片
// 返回: map[string]int 页面ID索引表
func htmlBuildPageIndexByID(pages []RenderDocumentPage) map[string]int {
	pageIndexByID := make(map[string]int, len(pages))
	for i, pg := range pages {
		id := editorResourceID(pg.Source.ID)
		if id == "" && pg.Content != nil {
			id = editorResourceID(pg.Content.ID)
		}
		if id != "" {
			pageIndexByID[id] = i
		}
	}
	return pageIndexByID
}

// htmlDocumentTitle 读取OFD文档标题，缺失时回退为默认标题
// 入参: reader OFD阅读器, fallback 默认回退标题
// 返回: string 文档标题
func htmlDocumentTitle(reader *Reader, fallback string) string {
	if reader != nil {
		if info, err := reader.DocInfo(); err == nil && info != nil {
			if title := strings.TrimSpace(info.Title); title != "" {
				return title
			}
		}
	}
	if fallback != "" {
		return fallback
	}
	return "文档"
}

// htmlCollectAttachments 收集OFD文档可见附件清单及内联下载数据URI，自动过滤隐藏附件
// 入参: ctx 取消上下文, reader OFD阅读器
// 返回: []htmlAttachmentItem 可见附件列表, map[string]htmlAttachmentItem 按原始与规范ID索引的可见附件映射
func htmlCollectAttachments(ctx context.Context, reader *Reader) ([]htmlAttachmentItem, map[string]htmlAttachmentItem) {
	if reader == nil {
		return nil, nil
	}
	atts, err := reader.AttachmentsContext(ctx)
	if err != nil || len(atts) == 0 {
		return nil, nil
	}
	items := make([]htmlAttachmentItem, 0, len(atts))
	byID := make(map[string]htmlAttachmentItem, len(atts)*2)
	usedSafeIDs := make(map[string]bool, len(atts))
	for i, att := range atts {
		if !att.Visible {
			continue
		}
		name := strings.TrimSpace(att.Name)
		if name == "" {
			name = strings.TrimSpace(att.FileLoc)
		}
		if name == "" {
			name = fmt.Sprintf("附件%d", i+1)
		}
		baseID := "att-" + htmlSafeAnchorID(att.ID, strconv.Itoa(i+1))
		safeID := baseID
		for seq := 2; usedSafeIDs[safeID]; seq++ {
			safeID = baseID + "-" + strconv.Itoa(seq)
		}
		usedSafeIDs[safeID] = true
		item := htmlAttachmentItem{
			id:     att.ID,
			safeID: safeID,
			name:   name,
			format: strings.TrimSpace(att.Format),
		}
		if att.Size != nil && *att.Size > 0 {
			item.sizeBytes = int64(math.Round(*att.Size * 1024))
		}
		if att.ID != "" {
			if data, dErr := reader.AttachmentDataContext(ctx, att.ID); dErr == nil && len(data) > 0 {
				item.sizeBytes = int64(len(data))
				item.dataURI = "data:application/octet-stream;base64," + base64.StdEncoding.EncodeToString(data)
			}
		}
		items = append(items, item)
		if att.ID != "" {
			byID[att.ID] = item
			byID[editorResourceID(att.ID)] = item
		}
	}
	return items, byID
}

// htmlWriteAttachmentsSection 写出文档附件列表语义区块，支持点击下载或展示附件元数据
// 入参: bw 输出缓冲写入器, attachments 附件列表, l10n 本地化文案
func htmlWriteAttachmentsSection(bw *bufio.Writer, attachments []htmlAttachmentItem, l10n htmlL10n) {
	if len(attachments) == 0 {
		return
	}
	_, _ = bw.WriteString(`<section id="ofdAttachments" class="ofd-attach"><h2 class="ofd-attach-head">`)
	_, _ = bw.WriteString(html.EscapeString(l10n.attachHead))
	_, _ = bw.WriteString(`</h2><ul class="ofd-attach-list">`)
	for _, att := range attachments {
		_, _ = bw.WriteString(`<li id="`)
		_, _ = bw.WriteString(html.EscapeString(att.safeID))
		_, _ = bw.WriteString(`">`)
		if att.dataURI != "" {
			_, _ = bw.WriteString(`<a class="ofd-attach-link" href="`)
			_, _ = bw.WriteString(html.EscapeString(att.dataURI))
			_, _ = bw.WriteString(`" download="`)
			_, _ = bw.WriteString(html.EscapeString(att.name))
			_, _ = bw.WriteString(`">`)
			_, _ = bw.WriteString(html.EscapeString(att.name))
			_, _ = bw.WriteString(`</a>`)
		} else {
			_, _ = bw.WriteString(`<span class="ofd-attach-name">`)
			_, _ = bw.WriteString(html.EscapeString(att.name))
			_, _ = bw.WriteString(`</span>`)
		}
		if att.format != "" || att.sizeBytes > 0 {
			_, _ = bw.WriteString(`<span class="ofd-attach-meta">`)
			if att.format != "" {
				_, _ = bw.WriteString(html.EscapeString(strings.ToUpper(att.format)))
			}
			if att.sizeBytes > 0 {
				if att.format != "" {
					_, _ = bw.WriteString(" · ")
				}
				if att.sizeBytes >= 1024*1024 {
					_, _ = bw.WriteString(fmt.Sprintf("%.1f MB", float64(att.sizeBytes)/(1024*1024)))
				} else if att.sizeBytes >= 1024 {
					_, _ = bw.WriteString(fmt.Sprintf("%.1f KB", float64(att.sizeBytes)/1024))
				} else {
					_, _ = bw.WriteString(strconv.FormatInt(att.sizeBytes, 10) + " B")
				}
			}
			_, _ = bw.WriteString(`</span>`)
		}
		_, _ = bw.WriteString(`</li>`)
	}
	_, _ = bw.WriteString(`</ul></section>`)
}

// htmlRegisterDestAnchor 为含坐标信息的页内跳转目标登记定位锚点并返回唯一锚点ID
// 入参: pageIdx 目标零基页索引, dest 目标定位信息, byPage 按页归组的锚点映射, seen 去重集合
// 返回: string 目标锚点ID（无精确坐标时返回page-N）
func htmlRegisterDestAnchor(pageIdx int, dest *Dest, byPage map[int][]htmlDestAnchor, seen map[string]bool) string {
	baseID := "page-" + strconv.Itoa(pageIdx+1)
	if dest == nil || (dest.Top == nil && dest.Left == nil) {
		return baseID
	}
	leftMM, topMM := 0.0, 0.0
	hasLeft, hasTop := false, false
	if dest.Left != nil && finite(*dest.Left) {
		hasLeft = true
		leftMM = *dest.Left
	}
	if dest.Top != nil && finite(*dest.Top) {
		hasTop = true
		topMM = *dest.Top
	}
	if !hasLeft && !hasTop {
		return baseID
	}
	leftPart := "x"
	if hasLeft {
		leftPart = strconv.Itoa(int(math.Round(leftMM * 10)))
	}
	topPart := "x"
	if hasTop {
		topPart = strconv.Itoa(int(math.Round(topMM * 10)))
	}
	id := "dest-p" + strconv.Itoa(pageIdx+1) + "-" + leftPart + "-" + topPart
	if byPage != nil && !seen[id] {
		seen[id] = true
		byPage[pageIdx] = append(byPage[pageIdx], htmlDestAnchor{id: id, pageIdx: pageIdx, hasLeft: hasLeft, leftMM: leftMM, hasTop: hasTop, topMM: topMM})
	}
	return id
}

// htmlWriteHeadStart 写出HTML5文档声明、动态语言标识、嵌入标记、元信息、生成器标识与标题并开启样式块
// 入参: bw 输出缓冲写入器, title 文档标题, lang 文档语言标识, embed 是否启用无外框纯净嵌入模式
func htmlWriteHeadStart(bw *bufio.Writer, title, lang string, embed bool) {
	if strings.TrimSpace(lang) == "" {
		lang = htmlDefaultLang
	}
	if strings.TrimSpace(title) == "" {
		title = htmlStringsForLang(lang).docTitle
	}
	_, _ = bw.WriteString(`<!DOCTYPE html><html lang="`)
	_, _ = bw.WriteString(html.EscapeString(lang))
	_ = bw.WriteByte('"')
	if embed {
		_, _ = bw.WriteString(` data-embed="1"`)
	}
	_, _ = bw.WriteString(`><head><meta charset="UTF-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta name="generator" content="`)
	_, _ = bw.WriteString(html.EscapeString(ofdCreator))
	_, _ = bw.WriteString(`"><title>`)
	_, _ = bw.WriteString(html.EscapeString(title))
	_, _ = bw.WriteString(`</title><style>`)
}

// htmlWriteOutlineCSS 写出左侧可折叠极简目录列、左下角唤醒浮标、1040px窄屏毛玻璃抽屉及可选页码胶囊样式
// 入参: bw 输出缓冲写入器, includePill 是否输出右下角页码胶囊样式
func htmlWriteOutlineCSS(bw *bufio.Writer, includePill bool) {
	_, _ = bw.WriteString(`.ofd-shell{display:flex;min-height:100%;width:100%}`)
	_, _ = bw.WriteString(`.ofd-side{width:240px;min-width:240px;flex-shrink:0;background:var(--surface);border-right:1px solid var(--border);position:sticky;top:0;height:100dvh;padding:8px;overflow:auto;scrollbar-width:thin;display:flex;flex-direction:column;gap:2px;transition:width .18s ease,min-width .18s ease,padding .18s ease,border-width .18s ease,opacity .18s ease}`)
	_, _ = bw.WriteString(`.ofd-side.collapsed{width:0;min-width:0;padding:0;border-right-width:0;opacity:0;overflow:hidden;pointer-events:none}`)
	_, _ = bw.WriteString(`.ofd-side-hd{display:flex;align-items:center;justify-content:space-between;padding:0 0 6px 8px;font-size:12px;font-weight:600;color:var(--muted);letter-spacing:.04em}`)
	_, _ = bw.WriteString(`.ofd-icon-btn{width:26px;height:26px;border:none;border-radius:6px;background:transparent;color:var(--muted);display:inline-flex;align-items:center;justify-content:center;cursor:pointer}.ofd-icon-btn:hover{background:var(--hover);color:var(--ink)}`)
	_, _ = bw.WriteString(`.ofd-ol-list{list-style:none;margin:0;padding:0;display:flex;flex-direction:column;gap:1px}.ofd-ol-list .ofd-ol-list{padding-left:10px}.ofd-ol-item{display:flex;justify-content:space-between;align-items:center;gap:8px;padding:5px 8px;border-radius:6px;color:var(--muted);text-decoration:none;font-size:13px;white-space:nowrap;transition:background .15s,color .15s}.ofd-ol-item span:first-child{overflow:hidden;text-overflow:ellipsis}.ofd-ol-item:hover,.ofd-ol-item.active{background:var(--hover);color:var(--ink)}.ofd-ol-pg{font-size:11px;opacity:.6;font-variant-numeric:tabular-nums}`)
	_, _ = bw.WriteString(`.ofd-toggle{position:fixed;bottom:10px;left:10px;z-index:30;width:32px;height:32px;border-radius:8px;border:1px solid var(--border);background:var(--glass);backdrop-filter:blur(10px);color:var(--ink);display:none;align-items:center;justify-content:center;cursor:pointer;opacity:.85;transition:opacity .22s,box-shadow .15s}.ofd-toggle:hover,.ofd-toggle:focus-visible{opacity:1;box-shadow:0 4px 12px rgba(15,23,42,.1)}.ofd-toggle.show{display:inline-flex}.ofd-toggle.idle{opacity:0;pointer-events:none}`)
	_, _ = bw.WriteString(`.ofd-backdrop{position:fixed;inset:0;z-index:35;background:rgba(15,23,42,.16);opacity:0;pointer-events:none;transition:opacity .18s}.ofd-backdrop.open{opacity:1;pointer-events:auto}`)
	if includePill {
		_, _ = bw.WriteString(`.ofd-pill{position:fixed;right:10px;bottom:10px;z-index:25;padding:3px 9px;border-radius:999px;border:1px solid var(--border);background:var(--glass);backdrop-filter:blur(10px);color:var(--muted);font-size:11.5px;font-variant-numeric:tabular-nums;white-space:nowrap;opacity:0;pointer-events:none;transition:opacity .22s}.ofd-pill.show{opacity:1}`)
		_, _ = bw.WriteString(`html[data-embed="1"] .ofd-side,html[data-embed="1"] .ofd-toggle,html[data-embed="1"] .ofd-pill{display:none!important}`)
	} else {
		_, _ = bw.WriteString(`html[data-embed="1"] .ofd-side,html[data-embed="1"] .ofd-toggle{display:none!important}`)
	}
	_, _ = bw.WriteString(`@media(max-width:1040px){.ofd-side{position:fixed;top:0;left:0;bottom:0;height:auto;z-index:40;width:min(248px,80vw);min-width:0;background:var(--glass);backdrop-filter:blur(18px);border-right:1px solid var(--border);box-shadow:8px 0 30px rgba(15,23,42,.12);transform:translateX(-100%);opacity:1;padding:8px;overflow:auto;pointer-events:auto}.ofd-side.collapsed{width:min(248px,80vw);min-width:0;padding:8px;border-right-width:1px;opacity:1;overflow:auto;pointer-events:auto}.ofd-side.open{transform:translateX(0)}.ofd-toggle{display:inline-flex}}`)
}

// htmlWriteOutlineSidebar 写出左下角目录唤醒浮标、抽屉蒙层、布局容器与左侧可折叠目录导航栏
// 入参: bw 输出缓冲写入器, outlines 目录节点切片, showPageNum 是否显示页码徽章, l10n 本地化文案
func htmlWriteOutlineSidebar(bw *bufio.Writer, outlines []htmlOutlineNode, showPageNum bool, l10n htmlL10n) {
	_, _ = bw.WriteString(`<button id="ofdToggle" class="ofd-toggle" type="button" title="`)
	_, _ = bw.WriteString(html.EscapeString(l10n.expandBtn))
	_, _ = bw.WriteString(`">`)
	_, _ = bw.WriteString(htmlIconSide)
	_, _ = bw.WriteString(`</button><div id="ofdBackdrop" class="ofd-backdrop"></div><div class="ofd-shell"><aside id="ofdSide" class="ofd-side"><div class="ofd-side-hd"><span>`)
	_, _ = bw.WriteString(html.EscapeString(l10n.outlineBtn))
	_, _ = bw.WriteString(`</span><button id="ofdCollapse" class="ofd-icon-btn" type="button" title="`)
	_, _ = bw.WriteString(html.EscapeString(l10n.collapseBtn))
	_, _ = bw.WriteString(`">`)
	_, _ = bw.WriteString(htmlIconSide)
	_, _ = bw.WriteString(`</button></div>`)
	htmlWriteOutlineTree(bw, outlines, showPageNum, l10n)
	_, _ = bw.WriteString(`</aside>`)
}

// htmlWriteOutlineToggleScript 写出宽屏目录折叠与1040px窄屏抽屉交互脚本
// 入参: bw 输出缓冲写入器, isFixed 是否为固定版式（启用滚动页码胶囊）, pageCount 页面总数
func htmlWriteOutlineToggleScript(bw *bufio.Writer, isFixed bool, pageCount int) {
	if isFixed {
		_, _ = bw.WriteString(`<div id="ofdPill" class="ofd-pill">1 / `)
		_, _ = bw.WriteString(strconv.Itoa(max(pageCount, 1)))
		_, _ = bw.WriteString(`</div><script>(function(){var b=document.getElementById('ofdToggle'),c=document.getElementById('ofdCollapse'),s=document.getElementById('ofdSide'),k=document.getElementById('ofdBackdrop'),pill=document.getElementById('ofdPill'),pages=Array.from(document.querySelectorAll('.ofd-page')),links=Array.from(document.querySelectorAll('.ofd-ol-item')),mq=window.matchMedia('(max-width:1040px)'),hideT=0,btnT=0;function hideBtn(force){if(!b)return;clearTimeout(btnT);if(!force&&((b.matches&&(b.matches(':hover')||b.matches(':focus-visible')))||(s&&s.classList.contains('open'))))return;b.classList.add('idle');}function wakeBtn(){if(!b)return;b.classList.remove('idle');clearTimeout(btnT);btnT=setTimeout(function(){hideBtn(false);},1200);}function sync(){if(!s)return;if(mq.matches){s.classList.remove('collapsed');if(k)k.classList.toggle('open',s.classList.contains('open'));}else{if(k)k.classList.remove('open');s.classList.remove('open');if(b)b.classList.toggle('show',s.classList.contains('collapsed'));}wakeBtn();}function toggle(f){if(!s)return;if(mq.matches){var v=typeof f==='boolean'?f:!s.classList.contains('open');s.classList.toggle('open',v);}else{var col=typeof f==='boolean'?!f:!s.classList.contains('collapsed');s.classList.toggle('collapsed',col);}sync();}if(b){b.onclick=function(){toggle(true);};b.addEventListener('mouseleave',wakeBtn);b.addEventListener('focus',wakeBtn);}if(c)c.onclick=function(){toggle(false);};if(k)k.onclick=function(){toggle(false);};function setCur(i){if(i<0||i>=pages.length)return;if(pill)pill.textContent=(i+1)+' / '+pages.length;links.forEach(function(a){a.classList.toggle('active',a.hasAttribute('data-target-page')&&Number(a.getAttribute('data-target-page'))===i);});}links.forEach(function(a){a.addEventListener('click',function(){if(mq.matches)toggle(false);});});document.addEventListener('pointermove',wakeBtn,{passive:true});document.addEventListener('pointerdown',wakeBtn,{passive:true});document.addEventListener('mouseleave',function(){hideBtn(false);});window.addEventListener('blur',function(){hideBtn(true);if(pill){clearTimeout(hideT);pill.classList.remove('show');}});window.addEventListener('scroll',function(){wakeBtn();if(pill&&pages.length>1){pill.classList.add('show');clearTimeout(hideT);hideT=setTimeout(function(){pill.classList.remove('show');},1200);}var mid=window.innerHeight*0.35;pages.forEach(function(p,i){var r=p.getBoundingClientRect();if(r.top<=mid&&r.bottom>mid)setCur(i);});},{passive:true});mq.addEventListener&&mq.addEventListener('change',sync);sync();})();</script>`)
		return
	}
	_, _ = bw.WriteString(`<script>(function(){var b=document.getElementById('ofdToggle'),c=document.getElementById('ofdCollapse'),s=document.getElementById('ofdSide'),k=document.getElementById('ofdBackdrop'),links=Array.from(document.querySelectorAll('.ofd-ol-item')),mq=window.matchMedia('(max-width:1040px)'),btnT=0;function hideBtn(force){if(!b)return;clearTimeout(btnT);if(!force&&((b.matches&&(b.matches(':hover')||b.matches(':focus-visible')))||(s&&s.classList.contains('open'))))return;b.classList.add('idle');}function wakeBtn(){if(!b)return;b.classList.remove('idle');clearTimeout(btnT);btnT=setTimeout(function(){hideBtn(false);},1200);}function sync(){if(!s)return;if(mq.matches){s.classList.remove('collapsed');if(k)k.classList.toggle('open',s.classList.contains('open'));}else{if(k)k.classList.remove('open');s.classList.remove('open');if(b)b.classList.toggle('show',s.classList.contains('collapsed'));}wakeBtn();}function toggle(f){if(!s)return;if(mq.matches){var v=typeof f==='boolean'?f:!s.classList.contains('open');s.classList.toggle('open',v);}else{var col=typeof f==='boolean'?!f:!s.classList.contains('collapsed');s.classList.toggle('collapsed',col);}sync();}if(b){b.onclick=function(){toggle(true);};b.addEventListener('mouseleave',wakeBtn);b.addEventListener('focus',wakeBtn);}if(c)c.onclick=function(){toggle(false);};if(k)k.onclick=function(){toggle(false);};links.forEach(function(a){a.addEventListener('click',function(){links.forEach(function(x){x.classList.remove('active');});a.classList.add('active');if(mq.matches)toggle(false);});});document.addEventListener('pointermove',wakeBtn,{passive:true});document.addEventListener('pointerdown',wakeBtn,{passive:true});document.addEventListener('mouseleave',function(){hideBtn(false);});window.addEventListener('blur',function(){hideBtn(true);});window.addEventListener('scroll',wakeBtn,{passive:true});mq.addEventListener&&mq.addEventListener('change',sync);sync();})();</script>`)
}

// htmlWriteNoteAside 写出带可选作者前缀的备注或批注侧栏卡片
// 入参: bw 输出缓冲写入器, author 作者名（可为空）, text 备注正文
func htmlWriteNoteAside(bw *bufio.Writer, author, text string) {
	txt := strings.TrimSpace(text)
	if txt == "" {
		return
	}
	_, _ = bw.WriteString(`<aside class="ofd-note">`)
	if strings.TrimSpace(author) != "" {
		_, _ = bw.WriteString(`<strong>`)
		_, _ = bw.WriteString(html.EscapeString(author))
		_, _ = bw.WriteString(`: </strong>`)
	}
	_, _ = bw.WriteString(strings.ReplaceAll(html.EscapeString(txt), "\n", "<br>"))
	_, _ = bw.WriteString(`</aside>`)
}

// htmlCollectOFDOutlinesWithExtras 将OFD文档大纲树映射为支持书签、坐标锚点、GotoA附件与URI链接的HTML目录树
// 入参: reader OFD阅读器, pages 导出页面切片, attachByID 附件映射, destAnchors 按页收集的坐标锚点表, anchorSeen 锚点去重集
// 返回: []htmlOutlineNode 目录节点切片
func htmlCollectOFDOutlinesWithExtras(reader *Reader, pages []RenderDocumentPage, attachByID map[string]htmlAttachmentItem, destAnchors map[int][]htmlDestAnchor, anchorSeen map[string]bool) []htmlOutlineNode {
	if reader == nil || len(pages) == 0 {
		return nil
	}
	outlines, err := reader.Outlines()
	if err != nil || len(outlines) == 0 {
		return nil
	}
	pageIndexByID := htmlBuildPageIndexByID(pages)
	bookmarks := make(map[string]Dest)
	if bms, bErr := reader.Bookmarks(); bErr == nil {
		for _, bm := range bms {
			if bm.Name != "" {
				bookmarks[bm.Name] = bm.Dest
			}
		}
	}
	var convert func(list []OutlineElem) []htmlOutlineNode
	convert = func(list []OutlineElem) []htmlOutlineNode {
		var out []htmlOutlineNode
		for _, item := range list {
			title := strings.TrimSpace(item.Title)
			if title == "" {
				continue
			}
			target := -1
			anchorID := ""
			href := ""
			isAtt := false
			for _, act := range item.Actions {
				if act.Goto != nil {
					dest := gotoDest(act.Goto, bookmarks)
					if dest != nil && dest.PageID != "" {
						if idx, ok := pageIndexByID[editorResourceID(dest.PageID)]; ok {
							target = idx
							anchorID = htmlRegisterDestAnchor(idx, dest, destAnchors, anchorSeen)
							break
						}
					}
				}
				if act.GotoA != nil && strings.TrimSpace(act.GotoA.AttachID) != "" {
					if att, ok := attachByID[act.GotoA.AttachID]; ok {
						anchorID = att.safeID
						href = "#" + att.safeID
						isAtt = true
						break
					}
					if att, ok := attachByID[editorResourceID(act.GotoA.AttachID)]; ok {
						anchorID = att.safeID
						href = "#" + att.safeID
						isAtt = true
						break
					}
				}
				if act.URI != nil {
					if safe := sanitizeLinkURI(resolveActionURI(URI{URI: strings.TrimSpace(act.URI.URI), Base: strings.TrimSpace(act.URI.Base)}), true); safe != "" {
						href = safe
						break
					}
				}
			}
			children := convert(item.OutlineElem)
			if target < 0 && href == "" && len(children) == 0 {
				continue
			}
			if target < 0 && href == "" && len(children) > 0 {
				target = children[0].page
				anchorID = children[0].anchorID
			}
			if anchorID == "" && target >= 0 {
				anchorID = "page-" + strconv.Itoa(target+1)
			}
			out = append(out, htmlOutlineNode{
				title:        title,
				page:         target,
				anchorID:     anchorID,
				href:         href,
				isAttachment: isAtt,
				children:     children,
			})
		}
		return out
	}
	return convert(outlines)
}

// htmlBindFlowHeadingAnchors 将文档大纲树中与流式页面标题匹配的页级锚点精细化为标题元素锚点，完整保留原有多级结构
// 入参: nodes 文档大纲节点切片, headings 流式正文检测到的标题锚点切片
func htmlBindFlowHeadingAnchors(nodes []htmlOutlineNode, headings []htmlOutlineNode) {
	if len(nodes) == 0 || len(headings) == 0 {
		return
	}
	type pageTitleKey struct {
		page int
		key  string
	}
	headingByPageTitle := make(map[pageTitleKey]string, len(headings))
	for _, h := range headings {
		if h.anchorID == "" {
			continue
		}
		k := pageTitleKey{page: h.page, key: ooxNormalizeHeadingKey(h.title)}
		if k.key != "" {
			if _, exists := headingByPageTitle[k]; !exists {
				headingByPageTitle[k] = h.anchorID
			}
		}
	}
	var bind func(list []htmlOutlineNode)
	bind = func(list []htmlOutlineNode) {
		for i := range list {
			n := &list[i]
			if n.href == "" && !n.isAttachment && n.page >= 0 && n.anchorID == "page-"+strconv.Itoa(n.page+1) {
				if aid, ok := headingByPageTitle[pageTitleKey{page: n.page, key: ooxNormalizeHeadingKey(n.title)}]; ok {
					n.anchorID = aid
				}
			}
			if len(n.children) > 0 {
				bind(n.children)
			}
		}
	}
	bind(nodes)
}

// htmlWriteOutlineTree 递归写出HTML目录侧边栏嵌套导航列表
// 入参: bw 输出缓冲写入器, nodes 目录节点切片, showPageNum 是否显示页码徽章, l10n 本地化文案
func htmlWriteOutlineTree(bw *bufio.Writer, nodes []htmlOutlineNode, showPageNum bool, l10n htmlL10n) {
	if len(nodes) == 0 {
		return
	}
	_, _ = bw.WriteString(`<ul class="ofd-ol-list">`)
	for _, n := range nodes {
		href := n.href
		dataPage := n.page
		if href == "" {
			aid := n.anchorID
			if aid == "" {
				aid = "page-" + strconv.Itoa(max(n.page, 0)+1)
			}
			href = "#" + aid
		}
		_, _ = bw.WriteString(`<li>`)
		htmlWriteAnchorOpen(bw, href, "ofd-ol-item", "", dataPage)
		_, _ = bw.WriteString(`<span>`)
		_, _ = bw.WriteString(html.EscapeString(n.title))
		_, _ = bw.WriteString(`</span>`)
		if n.isAttachment {
			_, _ = bw.WriteString(`<span class="ofd-ol-pg">`)
			_, _ = bw.WriteString(html.EscapeString(l10n.attachLabel))
			_, _ = bw.WriteString(`</span>`)
		} else if showPageNum && n.page >= 0 {
			_, _ = bw.WriteString(`<span class="ofd-ol-pg">`)
			_, _ = bw.WriteString(strconv.Itoa(n.page + 1))
			_, _ = bw.WriteString(`</span>`)
		}
		_, _ = bw.WriteString(`</a>`)
		if len(n.children) > 0 {
			htmlWriteOutlineTree(bw, n.children, showPageNum, l10n)
		}
		_, _ = bw.WriteString(`</li>`)
	}
	_, _ = bw.WriteString(`</ul>`)
}

// htmlSanitizeImageMIME 按安全白名单校验并归一化图像MIME，截断参数并对非法值回退image/png
// 入参: raw 原始MIME字符串
// 返回: string 安全规范的图像MIME类型
func htmlSanitizeImageMIME(raw string) string {
	base := raw
	if cut, _, ok := strings.Cut(raw, ";"); ok {
		base = cut
	}
	mime := strings.ToLower(strings.TrimSpace(base))
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp", "image/svg+xml", "image/avif":
		return mime
	case "image/jpg":
		return "image/jpeg"
	default:
		return "image/png"
	}
}

// htmlFontKey 构造包含字体名、字重与规范样式的复合去重键
// 入参: f SVG字体资源
// 返回: htmlFontDedupKey 字体复合去重键
func htmlFontKey(f SVGFont) htmlFontDedupKey {
	weight := f.Weight
	if weight <= 0 {
		weight = 400
	}
	return htmlFontDedupKey{
		name:   f.Name,
		weight: weight,
		style:  htmlSanitizeFontStyle(f.Style),
	}
}

// htmlWrapUntrustedSVGAsImage 将无法光栅降级的非受信SVG封装于独立data URI图像标签中隔离脚本与DOM注入
// 入参: rawSVG 非受信原始SVG字节, wMM 页宽(毫米), hMM 页高(毫米)
// 返回: string 受控安全SVG包装片段
func htmlWrapUntrustedSVGAsImage(rawSVG []byte, wMM, hMM float64) string {
	wStr := htmlFormatNonNegMM(wMM)
	hStr := htmlFormatNonNegMM(hMM)
	return `<svg xmlns="http://www.w3.org/2000/svg" width="` + wStr + `mm" height="` + hStr + `mm" viewBox="0 0 ` + wStr + ` ` + hStr + `"><image width="` + wStr + `" height="` + hStr + `" preserveAspectRatio="none" href="data:image/svg+xml;base64,` + base64.StdEncoding.EncodeToString(rawSVG) + `"/></svg>`
}

// htmlRegisterSharedImage 将分离的SVG外部图像登记至跨页去重资源表并返回共享符号与Data URI元数据
// 入参: img 外部图像资源, byName 名称索引表, list 顺序资产切片指针
func htmlRegisterSharedImage(img SVGImage, byName map[string]*htmlSharedImageAsset, list *[]*htmlSharedImageAsset) {
	if img.Name == "" || len(img.Data) == 0 {
		return
	}
	if _, exists := byName[img.Name]; exists {
		return
	}
	mime := htmlSanitizeImageMIME(img.MIME)
	id := "ofd_res_" + strconv.Itoa(len(*list))
	uri := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(img.Data)
	w, h := 0, 0
	useSym := false
	if cfg, _, err := baseimage.DecodeConfig(bytes.NewReader(img.Data)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
		w, h = cfg.Width, cfg.Height
		useSym = true
	}
	asset := &htmlSharedImageAsset{
		id:      id,
		dataURI: uri,
		width:   w,
		height:  h,
		useSym:  useSym,
	}
	byName[img.Name] = asset
	*list = append(*list, asset)
}

// htmlRewriteSVGTagHref 去重合并SVG标签属性并将xlink:href或href替换为目标地址，防止产生重复href属性
// 入参: tag 原始标签文本, targetTag 目标标签名, newHref 新链接地址
// 返回: string 属性去重后的新标签文本
func htmlRewriteSVGTagHref(tag, targetTag, newHref string) string {
	selfClose := len(tag) >= 2 && tag[len(tag)-2] == '/'
	bodyEnd := len(tag) - 1
	if selfClose {
		bodyEnd--
	}
	nameEnd := 1
	for nameEnd < bodyEnd && tag[nameEnd] != ' ' && tag[nameEnd] != '\t' && tag[nameEnd] != '\n' && tag[nameEnd] != '\r' {
		nameEnd++
	}
	attrs := htmlParseTagAttrs(tag[nameEnd:bodyEnd])
	var out strings.Builder
	out.Grow(len(tag) + len(newHref) + 8)
	out.WriteByte('<')
	out.WriteString(targetTag)
	wroteHref := false
	seen := make(map[string]bool, len(attrs)+1)
	for _, attr := range attrs {
		low := strings.ToLower(attr[0])
		if low == "href" || low == "xlink:href" {
			if !wroteHref {
				out.WriteString(` href="`)
				out.WriteString(html.EscapeString(newHref))
				out.WriteByte('"')
				wroteHref = true
			}
			continue
		}
		if seen[low] {
			continue
		}
		seen[low] = true
		out.WriteByte(' ')
		out.WriteString(attr[0])
		out.WriteString(`="`)
		out.WriteString(html.EscapeString(attr[1]))
		out.WriteByte('"')
	}
	if !wroteHref {
		out.WriteString(` href="`)
		out.WriteString(html.EscapeString(newHref))
		out.WriteByte('"')
	}
	if selfClose {
		out.WriteString("/>")
	} else {
		out.WriteByte('>')
	}
	return out.String()
}

// htmlParseTagAttrs 解析XML/SVG开标签属性段为保序键值对切片，忽略引号内空白与尖括号
// 入参: raw 仅含属性部分的字符串
// 返回: [][2]string 按出现顺序排列的(属性名,解转义属性值)切片
func htmlParseTagAttrs(raw string) [][2]string {
	var out [][2]string
	i, n := 0, len(raw)
	for i < n {
		for i < n && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r') {
			i++
		}
		if i >= n {
			break
		}
		nameStart := i
		for i < n && raw[i] != '=' && raw[i] != ' ' && raw[i] != '\t' && raw[i] != '\n' && raw[i] != '\r' {
			i++
		}
		name := raw[nameStart:i]
		for i < n && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r') {
			i++
		}
		if name == "" {
			i++
			continue
		}
		if i >= n || raw[i] != '=' {
			out = append(out, [2]string{name, ""})
			continue
		}
		i++
		for i < n && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r') {
			i++
		}
		if i >= n {
			out = append(out, [2]string{name, ""})
			break
		}
		quote := raw[i]
		var val string
		if quote == '"' || quote == '\'' {
			i++
			valStart := i
			for i < n && raw[i] != quote {
				i++
			}
			val = html.UnescapeString(raw[valStart:i])
			if i < n {
				i++
			}
		} else {
			valStart := i
			for i < n && raw[i] != ' ' && raw[i] != '\t' && raw[i] != '\n' && raw[i] != '\r' {
				i++
			}
			val = html.UnescapeString(raw[valStart:i])
		}
		out = append(out, [2]string{name, val})
	}
	return out
}

// htmlWriteSVGOpenTagMerged 将去重合并属性后的SVG根开标签直接写入目标Builder，返回开标签结束后的字节偏移
// 入参: out 目标Builder, svgRaw 原始SVG字符串, setAttrs 需合并或覆写的属性列表
// 返回: int 开标签之后的正文起始偏移，未找到<svg时返回-1
func htmlWriteSVGOpenTagMerged(out *strings.Builder, svgRaw string, setAttrs [][2]string) int {
	idx := strings.Index(svgRaw, "<svg")
	if idx < 0 {
		return -1
	}
	inQuote := byte(0)
	tagEnd := -1
	for i := idx + 4; i < len(svgRaw); i++ {
		ch := svgRaw[i]
		if inQuote != 0 {
			if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			inQuote = ch
			continue
		}
		if ch == '>' {
			tagEnd = i
			break
		}
	}
	if tagEnd < idx+4 {
		return -1
	}
	selfClose := tagEnd > idx+4 && svgRaw[tagEnd-1] == '/'
	attrEnd := tagEnd
	if selfClose {
		attrEnd--
	}
	parsed := htmlParseTagAttrs(svgRaw[idx+4 : attrEnd])
	merged := make([][2]string, 0, len(parsed)+len(setAttrs))
	posByKey := make(map[string]int, len(parsed)+len(setAttrs))
	mergeOne := func(name, val string, overwrite bool) {
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" {
			return
		}
		if pos, exists := posByKey[key]; exists {
			if !overwrite {
				return
			}
			switch key {
			case "class":
				prev := strings.Fields(merged[pos][1])
				seenCls := make(map[string]bool, len(prev)+2)
				for _, c := range prev {
					seenCls[c] = true
				}
				for _, c := range strings.Fields(val) {
					if !seenCls[c] {
						seenCls[c] = true
						prev = append(prev, c)
					}
				}
				merged[pos][1] = strings.Join(prev, " ")
			case "style":
				prev := strings.TrimSpace(strings.TrimRight(merged[pos][1], ";"))
				next := strings.TrimSpace(val)
				if prev != "" && next != "" {
					merged[pos][1] = prev + ";" + next
				} else if next != "" {
					merged[pos][1] = next
				}
			default:
				merged[pos][1] = val
			}
			return
		}
		posByKey[key] = len(merged)
		merged = append(merged, [2]string{name, val})
	}
	for _, attr := range parsed {
		mergeOne(attr[0], attr[1], false)
	}
	for _, attr := range setAttrs {
		mergeOne(attr[0], attr[1], true)
	}
	out.WriteString(svgRaw[:idx])
	out.WriteString("<svg")
	for _, attr := range merged {
		out.WriteByte(' ')
		out.WriteString(attr[0])
		out.WriteString(`="`)
		out.WriteString(html.EscapeString(attr[1]))
		out.WriteByte('"')
	}
	if selfClose {
		out.WriteString("/>")
	} else {
		out.WriteByte('>')
	}
	return tagEnd + 1
}

// htmlWriteRewrittenSVGImages 将svg片段中的<image>标签按共享资产表流式改写写入目标Builder，避免中间串拷贝
// 入参: out 目标Builder, chunk 待扫描SVG片段, assets 图像资产表, allowSymbol 是否允许复用跨页symbol
func htmlWriteRewrittenSVGImages(out *strings.Builder, chunk string, assets map[string]*htmlSharedImageAsset, allowSymbol bool) {
	if len(assets) == 0 || !strings.Contains(chunk, "<image") {
		out.WriteString(chunk)
		return
	}
	pos := 0
	for pos < len(chunk) {
		idx := strings.IndexByte(chunk[pos:], '<')
		if idx < 0 {
			out.WriteString(chunk[pos:])
			break
		}
		start := pos + idx
		if strings.HasPrefix(chunk[start:], "<!--") {
			end := strings.Index(chunk[start+4:], "-->")
			if end < 0 {
				out.WriteString(chunk[pos:])
				break
			}
			nextPos := start + 4 + end + 3
			out.WriteString(chunk[pos:nextPos])
			pos = nextPos
			continue
		}
		if strings.HasPrefix(chunk[start:], "<![CDATA[") {
			end := strings.Index(chunk[start+9:], "]]>")
			if end < 0 {
				out.WriteString(chunk[pos:])
				break
			}
			nextPos := start + 9 + end + 3
			out.WriteString(chunk[pos:nextPos])
			pos = nextPos
			continue
		}
		if !strings.HasPrefix(chunk[start:], "<image") {
			out.WriteString(chunk[pos : start+1])
			pos = start + 1
			continue
		}
		nextIdx := start + len("<image")
		if nextIdx < len(chunk) && chunk[nextIdx] != ' ' && chunk[nextIdx] != '\t' && chunk[nextIdx] != '\n' && chunk[nextIdx] != '\r' && chunk[nextIdx] != '/' && chunk[nextIdx] != '>' {
			out.WriteString(chunk[pos:nextIdx])
			pos = nextIdx
			continue
		}
		out.WriteString(chunk[pos:start])
		inQuote := byte(0)
		tagClose := -1
		for i := nextIdx; i < len(chunk); i++ {
			ch := chunk[i]
			if inQuote != 0 {
				if ch == inQuote {
					inQuote = 0
				}
				continue
			}
			if ch == '"' || ch == '\'' {
				inQuote = ch
				continue
			}
			if ch == '>' {
				tagClose = i
				break
			}
		}
		if tagClose < 0 {
			out.WriteString(chunk[start:])
			break
		}
		tagEnd := tagClose + 1
		tag := chunk[start:tagEnd]
		selfClose := len(tag) >= 2 && tag[len(tag)-2] == '/'
		bodyEnd := len(tag) - 1
		if selfClose {
			bodyEnd--
		}
		attrs := htmlParseTagAttrs(tag[len("<image"):bodyEnd])
		name := ""
		hasHref := false
		hasXLinkHref := false
		hasPreserve := false
		preserveNone := false
		attrW := 0.0
		attrH := 0.0
		hasW := false
		hasH := false
		for _, attr := range attrs {
			low := strings.ToLower(attr[0])
			if low == "xlink:href" {
				if !hasXLinkHref {
					name = attr[1]
					hasHref = true
					hasXLinkHref = true
				}
			} else if low == "href" && !hasHref {
				name = attr[1]
				hasHref = true
			} else if low == "preserveaspectratio" {
				hasPreserve = true
				preserveNone = strings.EqualFold(strings.TrimSpace(attr[1]), "none")
			} else if low == "width" {
				if v, err := strconv.ParseFloat(strings.TrimSpace(attr[1]), 64); err == nil && v > 0 {
					attrW, hasW = v, true
				}
			} else if low == "height" {
				if v, err := strconv.ParseFloat(strings.TrimSpace(attr[1]), 64); err == nil && v > 0 {
					attrH, hasH = v, true
				}
			}
		}
		if !hasHref {
			out.WriteString(tag)
			pos = tagEnd
			continue
		}
		asset, ok := assets[name]
		if !ok {
			out.WriteString(tag)
			pos = tagEnd
			continue
		}
		canUseSymbol := preserveNone
		if !hasPreserve {
			if !hasW && !hasH {
				canUseSymbol = true
			} else if hasW && hasH && asset.width > 0 && asset.height > 0 {
				lhs := attrW * float64(asset.height)
				rhs := attrH * float64(asset.width)
				canUseSymbol = math.Abs(lhs-rhs) <= 1e-6*max(lhs, rhs)
			}
		}
		if allowSymbol && selfClose && asset.useSym && canUseSymbol {
			out.WriteString(htmlRewriteSVGTagHref(tag, "use", "#"+asset.id))
		} else {
			out.WriteString(htmlRewriteSVGTagHref(tag, "image", asset.dataURI))
		}
		pos = tagEnd
	}
}

// htmlWriteSVGOverlaysToBuilder 将页面选字层与链接热区直接写入目标Builder，避免额外字符串拷贝
// 入参: out 目标Builder, pageBox 页面物理毫米框, pageText 页面提取文本层, links 页面链接列表, pageIndexByID 页ID索引表, attachByID 附件映射, destAnchors 目标锚点表, anchorSeen 锚点去重集, attachLabel 附件提示前缀
func htmlWriteSVGOverlaysToBuilder(out *strings.Builder, pageBox Box, pageText *PageText, links []PageLink, pageIndexByID map[string]int, attachByID map[string]htmlAttachmentItem, destAnchors map[int][]htmlDestAnchor, anchorSeen map[string]bool, attachLabel string) {
	if pageText != nil && len(pageText.Runs) > 0 {
		var textLayer strings.Builder
		for _, run := range pageText.Runs {
			if strings.TrimSpace(run.Text) == "" {
				continue
			}
			runes := []rune(run.Text)
			emittedSpan := false
			if len(run.Spans) > 0 {
				for _, sp := range run.Spans {
					start := max(sp.Start, 0)
					end := min(sp.End, len(runes))
					if end <= start {
						continue
					}
					sub := string(runes[start:end])
					if strings.TrimSpace(sub) == "" {
						continue
					}
					beforeLen := textLayer.Len()
					htmlWriteOverlaySpanText(&textLayer, sub, pageBox, sp.Matrix)
					if textLayer.Len() > beforeLen {
						emittedSpan = true
					}
				}
			}
			if emittedSpan {
				continue
			}
			var box Box
			hasBox := false
			for _, b := range run.Boxes {
				if b.W <= 0 && b.H <= 0 {
					continue
				}
				if !hasBox {
					box = b
					hasBox = true
				} else {
					x1 := min(box.X, b.X)
					y1 := min(box.Y, b.Y)
					x2 := max(box.X+box.W, b.X+b.W)
					y2 := max(box.Y+box.H, b.Y+b.H)
					box = Box{X: x1, Y: y1, W: x2 - x1, H: y2 - y1}
				}
			}
			if !hasBox || box.W <= 0 || box.H <= 0 {
				continue
			}
			if htmlBoxesAreVertical(run.Boxes) {
				fs := max(box.W*0.85, 0.5)
				textLayer.WriteString(`<text x="`)
				textLayer.WriteString(htmlFormatMM(box.X - pageBox.X + box.W*0.5))
				textLayer.WriteString(`" y="`)
				textLayer.WriteString(htmlFormatMM(box.Y - pageBox.Y))
				textLayer.WriteString(`" font-size="`)
				textLayer.WriteString(htmlFormatNonNegMM(fs))
				textLayer.WriteString(`" textLength="`)
				textLayer.WriteString(htmlFormatNonNegMM(box.H))
				textLayer.WriteString(`" lengthAdjust="spacingAndGlyphs" style="writing-mode:vertical-rl">`)
				textLayer.WriteString(html.EscapeString(run.Text))
				textLayer.WriteString(`</text>`)
				continue
			}
			fs := max(box.H*0.85, 0.5)
			textLayer.WriteString(`<text x="`)
			textLayer.WriteString(htmlFormatMM(box.X - pageBox.X))
			textLayer.WriteString(`" y="`)
			textLayer.WriteString(htmlFormatMM(box.Y - pageBox.Y + box.H*0.82))
			textLayer.WriteString(`" font-size="`)
			textLayer.WriteString(htmlFormatNonNegMM(fs))
			textLayer.WriteString(`" textLength="`)
			textLayer.WriteString(htmlFormatNonNegMM(box.W))
			textLayer.WriteString(`" lengthAdjust="spacingAndGlyphs">`)
			textLayer.WriteString(html.EscapeString(run.Text))
			textLayer.WriteString(`</text>`)
		}
		if textLayer.Len() > 0 {
			out.WriteString(`<g class="ofd-text-layer" fill="transparent" stroke="none">`)
			out.WriteString(textLayer.String())
			out.WriteString(`</g>`)
		}
	}
	if len(links) > 0 {
		for _, lk := range links {
			if lk.Box.W <= 0 || lk.Box.H <= 0 {
				continue
			}
			href := ""
			targetAttr := ""
			dataPage := ""
			destAttr := ""
			titleText := ""
			if lk.Dest != nil && lk.Dest.PageID != "" {
				if targetIdx, ok := pageIndexByID[editorResourceID(lk.Dest.PageID)]; ok {
					aid := htmlRegisterDestAnchor(targetIdx, lk.Dest, destAnchors, anchorSeen)
					href = "#" + aid
					dataPage = ` data-target-page="` + strconv.Itoa(targetIdx) + `"`
					if lk.Dest.Top != nil && finite(*lk.Dest.Top) {
						destAttr += ` data-dest-top="` + htmlFormatMM(*lk.Dest.Top) + `"`
					}
					if lk.Dest.Left != nil && finite(*lk.Dest.Left) {
						destAttr += ` data-dest-left="` + htmlFormatMM(*lk.Dest.Left) + `"`
					}
				}
			}
			if href == "" && len(attachByID) > 0 && strings.TrimSpace(lk.Attachment) != "" {
				prefix := strings.TrimSpace(attachLabel)
				if prefix == "" {
					prefix = "附件"
				}
				if att, ok := attachByID[lk.Attachment]; ok {
					href = "#" + att.safeID
					titleText = prefix + ": " + att.name
				} else if att, ok := attachByID[editorResourceID(lk.Attachment)]; ok {
					href = "#" + att.safeID
					titleText = prefix + ": " + att.name
				}
			}
			if href == "" && lk.URI != "" {
				href = sanitizeLinkURI(lk.URI, true)
				if htmlIsExternalHTTPURI(href) {
					targetAttr = ` target="_blank" rel="noopener noreferrer"`
				}
			}
			if href == "" {
				continue
			}
			out.WriteString(`<a class="ofd-link" href="`)
			out.WriteString(html.EscapeString(href))
			out.WriteByte('"')
			out.WriteString(targetAttr)
			out.WriteString(dataPage)
			out.WriteString(destAttr)
			out.WriteByte('>')
			if titleText != "" {
				out.WriteString(`<title>`)
				out.WriteString(html.EscapeString(titleText))
				out.WriteString(`</title>`)
			}
			out.WriteString(`<rect x="`)
			out.WriteString(htmlFormatMM(lk.Box.X - pageBox.X))
			out.WriteString(`" y="`)
			out.WriteString(htmlFormatMM(lk.Box.Y - pageBox.Y))
			out.WriteString(`" width="`)
			out.WriteString(htmlFormatNonNegMM(lk.Box.W))
			out.WriteString(`" height="`)
			out.WriteString(htmlFormatNonNegMM(lk.Box.H))
			out.WriteString(`" fill="none" pointer-events="all"/></a>`)
		}
	}
}

// htmlFinalizePageSVG 单遍融合SVG根属性合并、外部图片引用重写与交互叠层注入，彻底消除三遍全串扫描与多次整串分配
// 入参: svgRaw 单页原始SVG字符串, rewriteImages 是否重写外部图片, assets 共享图像资产表, pageBox 页框, pageText 提取文本, links 页链接, pageIndexByID 页索引映射, attachByID 附件映射, destAnchors 目标锚点表, anchorSeen 锚点去重集, attachLabel 附件提示前缀
// 返回: string 最终内嵌SVG HTML片段
func htmlFinalizePageSVG(svgRaw string, rewriteImages bool, assets map[string]*htmlSharedImageAsset, pageBox Box, pageText *PageText, links []PageLink, pageIndexByID map[string]int, attachByID map[string]htmlAttachmentItem, destAnchors map[int][]htmlDestAnchor, anchorSeen map[string]bool, attachLabel string) string {
	var out strings.Builder
	out.Grow(len(svgRaw) + 256)
	bodyStart := htmlWriteSVGOpenTagMerged(&out, svgRaw, nil)
	if bodyStart < 0 {
		bodyStart = 0
	}
	closePos := strings.LastIndex(svgRaw, "</svg>")
	if closePos < bodyStart {
		if rewriteImages {
			htmlWriteRewrittenSVGImages(&out, svgRaw[bodyStart:], assets, true)
		} else {
			out.WriteString(svgRaw[bodyStart:])
		}
		return out.String()
	}
	body := svgRaw[bodyStart:closePos]
	if rewriteImages {
		htmlWriteRewrittenSVGImages(&out, body, assets, true)
	} else {
		out.WriteString(body)
	}
	htmlWriteSVGOverlaysToBuilder(&out, pageBox, pageText, links, pageIndexByID, attachByID, destAnchors, anchorSeen, attachLabel)
	out.WriteString(svgRaw[closePos:])
	return out.String()
}

// htmlWriteBase64Chunked 使用base64.NewEncoder分块直写二进制数据至目标流，避免大图像整块临时字符串分配
// 入参: w 目标写入器, data 原始二进制字节
func htmlWriteBase64Chunked(w io.Writer, data []byte) {
	if len(data) == 0 {
		return
	}
	enc := base64.NewEncoder(base64.StdEncoding, w)
	_, _ = enc.Write(data)
	_ = enc.Close()
}

// htmlMergeSVGOpenTagAttrs 解析并去重SVG根开标签属性，安全合并class、style与覆写属性以彻底消除重复属性风险
// 入参: svgRaw 原始SVG字符串, setAttrs 需合并或覆写的(属性名,属性值)切片
// 返回: string 属性去重合并后的SVG字符串
func htmlMergeSVGOpenTagAttrs(svgRaw string, setAttrs [][2]string) string {
	idx := strings.Index(svgRaw, "<svg")
	if idx < 0 {
		return svgRaw
	}
	inQuote := byte(0)
	tagEnd := -1
	for i := idx + 4; i < len(svgRaw); i++ {
		ch := svgRaw[i]
		if inQuote != 0 {
			if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			inQuote = ch
			continue
		}
		if ch == '>' {
			tagEnd = i
			break
		}
	}
	if tagEnd < idx+4 {
		return svgRaw
	}
	selfClose := tagEnd > idx+4 && svgRaw[tagEnd-1] == '/'
	attrEnd := tagEnd
	if selfClose {
		attrEnd--
	}
	parsed := htmlParseTagAttrs(svgRaw[idx+4 : attrEnd])
	merged := make([][2]string, 0, len(parsed)+len(setAttrs))
	posByKey := make(map[string]int, len(parsed)+len(setAttrs))
	mergeOne := func(name, val string, overwrite bool) {
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" {
			return
		}
		if pos, exists := posByKey[key]; exists {
			if !overwrite {
				return
			}
			switch key {
			case "class":
				prev := strings.Fields(merged[pos][1])
				seenCls := make(map[string]bool, len(prev)+2)
				for _, c := range prev {
					seenCls[c] = true
				}
				for _, c := range strings.Fields(val) {
					if !seenCls[c] {
						seenCls[c] = true
						prev = append(prev, c)
					}
				}
				merged[pos][1] = strings.Join(prev, " ")
			case "style":
				prev := strings.TrimSpace(strings.TrimRight(merged[pos][1], ";"))
				next := strings.TrimSpace(val)
				if prev != "" && next != "" {
					merged[pos][1] = prev + ";" + next
				} else if next != "" {
					merged[pos][1] = next
				}
			default:
				merged[pos][1] = val
			}
			return
		}
		posByKey[key] = len(merged)
		merged = append(merged, [2]string{name, val})
	}
	for _, attr := range parsed {
		mergeOne(attr[0], attr[1], false)
	}
	for _, attr := range setAttrs {
		mergeOne(attr[0], attr[1], true)
	}
	var out strings.Builder
	out.Grow(len(svgRaw) + 64)
	out.WriteString(svgRaw[:idx])
	out.WriteString("<svg")
	for _, attr := range merged {
		out.WriteByte(' ')
		out.WriteString(attr[0])
		out.WriteString(`="`)
		out.WriteString(html.EscapeString(attr[1]))
		out.WriteByte('"')
	}
	if selfClose {
		out.WriteString("/>")
	} else {
		out.WriteByte('>')
	}
	out.WriteString(svgRaw[tagEnd+1:])
	return out.String()
}

// htmlInlineSVGExternalImages 将SVG中的外部图像引用全部内联为独立Data URI以供沙箱img自包含渲染
// 入参: svgRaw 页面原始SVG字符串, assets 图像资产表
// 返回: string 全内联Data URI后的SVG字符串
func htmlInlineSVGExternalImages(svgRaw string, assets map[string]*htmlSharedImageAsset) string {
	return htmlRewriteSVGImages(svgRaw, assets, false)
}

// htmlRewriteSVGImages 扫描SVG中的image标签并按需重写为跨页共享symbol或内联Data URI，跳过注释、CDATA与引号内尖括号
// 入参: svgRaw 页面原始SVG字符串, assets 图像资产表, allowSymbol 是否允许复用跨页symbol
// 返回: string 重写后的SVG字符串
func htmlRewriteSVGImages(svgRaw string, assets map[string]*htmlSharedImageAsset, allowSymbol bool) string {
	if len(assets) == 0 || !strings.Contains(svgRaw, "<image") {
		return svgRaw
	}
	var out strings.Builder
	out.Grow(len(svgRaw))
	pos := 0
	for pos < len(svgRaw) {
		idx := strings.IndexByte(svgRaw[pos:], '<')
		if idx < 0 {
			out.WriteString(svgRaw[pos:])
			break
		}
		start := pos + idx
		if strings.HasPrefix(svgRaw[start:], "<!--") {
			end := strings.Index(svgRaw[start+4:], "-->")
			if end < 0 {
				out.WriteString(svgRaw[pos:])
				break
			}
			nextPos := start + 4 + end + 3
			out.WriteString(svgRaw[pos:nextPos])
			pos = nextPos
			continue
		}
		if strings.HasPrefix(svgRaw[start:], "<![CDATA[") {
			end := strings.Index(svgRaw[start+9:], "]]>")
			if end < 0 {
				out.WriteString(svgRaw[pos:])
				break
			}
			nextPos := start + 9 + end + 3
			out.WriteString(svgRaw[pos:nextPos])
			pos = nextPos
			continue
		}
		if !strings.HasPrefix(svgRaw[start:], "<image") {
			out.WriteString(svgRaw[pos : start+1])
			pos = start + 1
			continue
		}
		nextIdx := start + len("<image")
		if nextIdx < len(svgRaw) && svgRaw[nextIdx] != ' ' && svgRaw[nextIdx] != '\t' && svgRaw[nextIdx] != '\n' && svgRaw[nextIdx] != '\r' && svgRaw[nextIdx] != '/' && svgRaw[nextIdx] != '>' {
			out.WriteString(svgRaw[pos:nextIdx])
			pos = nextIdx
			continue
		}
		out.WriteString(svgRaw[pos:start])
		inQuote := byte(0)
		tagClose := -1
		for i := nextIdx; i < len(svgRaw); i++ {
			ch := svgRaw[i]
			if inQuote != 0 {
				if ch == inQuote {
					inQuote = 0
				}
				continue
			}
			if ch == '"' || ch == '\'' {
				inQuote = ch
				continue
			}
			if ch == '>' {
				tagClose = i
				break
			}
		}
		if tagClose < 0 {
			out.WriteString(svgRaw[start:])
			break
		}
		tagEnd := tagClose + 1
		tag := svgRaw[start:tagEnd]
		selfClose := len(tag) >= 2 && tag[len(tag)-2] == '/'
		bodyEnd := len(tag) - 1
		if selfClose {
			bodyEnd--
		}
		attrs := htmlParseTagAttrs(tag[len("<image"):bodyEnd])
		name := ""
		hasHref := false
		hasXLinkHref := false
		hasPreserve := false
		preserveNone := false
		attrW := 0.0
		attrH := 0.0
		hasW := false
		hasH := false
		for _, attr := range attrs {
			low := strings.ToLower(attr[0])
			if low == "xlink:href" {
				if !hasXLinkHref {
					name = attr[1]
					hasHref = true
					hasXLinkHref = true
				}
			} else if low == "href" && !hasHref {
				name = attr[1]
				hasHref = true
			} else if low == "preserveaspectratio" {
				hasPreserve = true
				preserveNone = strings.EqualFold(strings.TrimSpace(attr[1]), "none")
			} else if low == "width" {
				if v, err := strconv.ParseFloat(strings.TrimSpace(attr[1]), 64); err == nil && v > 0 {
					attrW, hasW = v, true
				}
			} else if low == "height" {
				if v, err := strconv.ParseFloat(strings.TrimSpace(attr[1]), 64); err == nil && v > 0 {
					attrH, hasH = v, true
				}
			}
		}
		if !hasHref {
			out.WriteString(tag)
			pos = tagEnd
			continue
		}
		asset, ok := assets[name]
		if !ok {
			out.WriteString(tag)
			pos = tagEnd
			continue
		}
		canUseSymbol := preserveNone
		if !hasPreserve {
			if !hasW && !hasH {
				canUseSymbol = true
			} else if hasW && hasH && asset.width > 0 && asset.height > 0 {
				lhs := attrW * float64(asset.height)
				rhs := attrH * float64(asset.width)
				canUseSymbol = math.Abs(lhs-rhs) <= 1e-6*max(lhs, rhs)
			}
		}
		if allowSymbol && selfClose && asset.useSym && canUseSymbol {
			out.WriteString(htmlRewriteSVGTagHref(tag, "use", "#"+asset.id))
		} else {
			out.WriteString(htmlRewriteSVGTagHref(tag, "image", asset.dataURI))
		}
		pos = tagEnd
	}
	return out.String()
}

// htmlHasCJKRune 判断字符串中是否包含中日韩汉字或全角标点
// 入参: s 待检查文本
// 返回: bool 是否含CJK字符
func htmlHasCJKRune(s string) bool {
	for _, r := range s {
		if isCJKTextRune(r) {
			return true
		}
	}
	return false
}

// htmlBoxesAreVertical 判断逐字符包围盒序列是否呈现竖排自上而下排布特征
// 入参: boxes 字符包围盒切片
// 返回: bool 是否为竖排文字
func htmlBoxesAreVertical(boxes []Box) bool {
	var valid []Box
	for _, b := range boxes {
		if b.W > 0 && b.H > 0 {
			valid = append(valid, b)
		}
	}
	if len(valid) < 2 {
		return false
	}
	stepDown := 0
	for i := 1; i < len(valid); i++ {
		dx := math.Abs((valid[i].X + valid[i].W*0.5) - (valid[i-1].X + valid[i-1].W*0.5))
		dy := (valid[i].Y + valid[i].H*0.5) - (valid[i-1].Y + valid[i-1].H*0.5)
		if dy >= valid[i-1].H*0.45 && dx <= max(valid[i-1].W*0.65, 1.5) {
			stepDown++
		}
	}
	return stepDown*2 >= len(valid)-1 && stepDown >= 1
}

// htmlWriteOverlaySpanText 根据TextSpan仿射变换矩阵写出水平、旋转或竖排透明选字SVG文本元素
// 入参: dst SVG文本累加缓冲, text 片段正文, pageBox 页面物理毫米框, m TextSpan仿射矩阵[a,b,c,d,e,f]
func htmlWriteOverlaySpanText(dst *strings.Builder, text string, pageBox Box, m [6]float64) {
	if strings.TrimSpace(text) == "" {
		return
	}
	a, b, c, d, e, f := m[0], m[1], m[2], m[3], m[4], m[5]
	spanW := math.Hypot(a, b)
	spanH := math.Hypot(c, d)
	if !finite(spanW) || !finite(spanH) || spanW <= 1e-4 || spanH <= 1e-4 {
		return
	}
	tx := e - pageBox.X
	ty := f - pageBox.Y
	fs := max(spanH*0.85, 0.5)
	if math.Abs(b) <= spanW*1e-3 && math.Abs(c) <= spanH*1e-3 && a > 0 && d > 0 {
		dst.WriteString(`<text x="`)
		dst.WriteString(htmlFormatMM(tx))
		dst.WriteString(`" y="`)
		dst.WriteString(htmlFormatMM(ty + spanH*0.82))
		dst.WriteString(`" font-size="`)
		dst.WriteString(htmlFormatNonNegMM(fs))
		dst.WriteString(`" textLength="`)
		dst.WriteString(htmlFormatNonNegMM(spanW))
		dst.WriteString(`" lengthAdjust="spacingAndGlyphs">`)
		dst.WriteString(html.EscapeString(text))
		dst.WriteString(`</text>`)
		return
	}
	if math.Abs(a) <= spanW*0.08 && b > 0 && math.Abs(d) <= spanH*0.08 && c < 0 && htmlHasCJKRune(text) {
		cx := tx + c*0.5
		dst.WriteString(`<text x="`)
		dst.WriteString(htmlFormatMM(cx))
		dst.WriteString(`" y="`)
		dst.WriteString(htmlFormatMM(ty))
		dst.WriteString(`" font-size="`)
		dst.WriteString(htmlFormatNonNegMM(fs))
		dst.WriteString(`" textLength="`)
		dst.WriteString(htmlFormatNonNegMM(spanW))
		dst.WriteString(`" lengthAdjust="spacingAndGlyphs" style="writing-mode:vertical-rl">`)
		dst.WriteString(html.EscapeString(text))
		dst.WriteString(`</text>`)
		return
	}
	ma, mb := a/spanW, b/spanW
	mc, md := c/spanH, d/spanH
	dst.WriteString(`<text x="0" y="`)
	dst.WriteString(htmlFormatMM(spanH * 0.82))
	dst.WriteString(`" font-size="`)
	dst.WriteString(htmlFormatNonNegMM(fs))
	dst.WriteString(`" textLength="`)
	dst.WriteString(htmlFormatNonNegMM(spanW))
	dst.WriteString(`" lengthAdjust="spacingAndGlyphs" transform="matrix(`)
	dst.WriteString(htmlFormatMatrixVal(ma))
	dst.WriteByte(' ')
	dst.WriteString(htmlFormatMatrixVal(mb))
	dst.WriteByte(' ')
	dst.WriteString(htmlFormatMatrixVal(mc))
	dst.WriteByte(' ')
	dst.WriteString(htmlFormatMatrixVal(md))
	dst.WriteByte(' ')
	dst.WriteString(htmlFormatMM(tx))
	dst.WriteByte(' ')
	dst.WriteString(htmlFormatMM(ty))
	dst.WriteString(`)">`)
	dst.WriteString(html.EscapeString(text))
	dst.WriteString(`</text>`)
}

// htmlEscapeCSSString 安全转义CSS双引号字符串中的反斜杠、引号、换行及尖括号以防止样式块注入
// 入参: s 原始字符串
// 返回: string 安全转义后的CSS字符串内容
func htmlEscapeCSSString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\r':
			b.WriteString(`\d `)
		case '\n':
			b.WriteString(`\a `)
		case '<':
			b.WriteString(`\3c `)
		case 0:
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// htmlSanitizeFontStyle 白名单校验CSS font-style取值，非法值统一回退normal
// 入参: style 原始字体样式字符串
// 返回: string 合法CSS font-style关键字
func htmlSanitizeFontStyle(style string) string {
	switch strings.ToLower(strings.TrimSpace(style)) {
	case "normal", "italic", "oblique":
		return strings.ToLower(strings.TrimSpace(style))
	default:
		return "normal"
	}
}

// htmlSanitizeCSSFontFamily 清洗并校验用于内联CSS的字体族名称，过滤不安全字符与过长无效串
// 入参: raw 原始字体族名称
// 返回: string 可安全嵌入CSS的字体族名称
func htmlSanitizeCSSFontFamily(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 96 {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == ';' || r == '{' || r == '}' || r == '<' || r == '>' || r == '"' || r == '\'' || r == '\\' {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// htmlDetectFontMIME 根据嵌入字体字节魔数识别正确的字体MIME类型
// 入参: data 字体原始字节
// 返回: string 对应MIME类型(font/woff2、font/woff、font/otf或font/ttf)
func htmlDetectFontMIME(data []byte) string {
	if len(data) >= 4 {
		switch string(data[:4]) {
		case "wOF2":
			return "font/woff2"
		case "wOFF":
			return "font/woff"
		case "OTTO":
			return "font/otf"
		}
	}
	return "font/ttf"
}

// htmlWriteFontFaceCSS 将跨页收集的唯一外置SVG字体以@font-face形式写入样式表
// 入参: bw 输出缓冲写入器, fonts 去重字体列表
func htmlWriteFontFaceCSS(bw *bufio.Writer, fonts []SVGFont) {
	for _, f := range fonts {
		if f.Name == "" || len(f.Data) == 0 {
			continue
		}
		_, _ = bw.WriteString(`@font-face{font-family:"`)
		_, _ = bw.WriteString(htmlEscapeCSSString(f.Name))
		_, _ = bw.WriteString(`";`)
		if f.Weight > 0 {
			_, _ = bw.WriteString(`font-weight:`)
			_, _ = bw.WriteString(strconv.Itoa(f.Weight))
			_ = bw.WriteByte(';')
		}
		if f.Style != "" {
			_, _ = bw.WriteString(`font-style:`)
			_, _ = bw.WriteString(htmlSanitizeFontStyle(f.Style))
			_ = bw.WriteByte(';')
		}
		_, _ = bw.WriteString(`src:url(data:`)
		_, _ = bw.WriteString(htmlDetectFontMIME(f.Data))
		_, _ = bw.WriteString(`;base64,`)
		htmlWriteBase64Chunked(bw, f.Data)
		_, _ = bw.WriteString(`)}`)
	}
}

// htmlFormatCSSColor 将gfxgo.Color转换为标准CSS十六进制或rgba颜色串
// 入参: c 源颜色
// 返回: string CSS颜色字符串
func htmlFormatCSSColor(c gfxgo.Color) string {
	hex, a := ooxFormatSVGColor(c)
	if a >= 0.995 {
		return hex
	}
	return fmt.Sprintf("rgba(%d,%d,%d,%.3f)", clampUnitByte(float64(c.R)), clampUnitByte(float64(c.G)), clampUnitByte(float64(c.B)), a)
}

// htmlIsNearBlackColor 判断颜色是否为默认深黑文字色以减少冗余行内color样式
// 入参: c 源颜色
// 返回: bool 是否接近默认纯黑
func htmlIsNearBlackColor(c gfxgo.Color) bool {
	if c.A < 0.985 {
		return false
	}
	r := clampUnitByte(float64(c.R))
	g := clampUnitByte(float64(c.G))
	b := clampUnitByte(float64(c.B))
	return r <= 24 && g <= 24 && b <= 24
}

// htmlIsNearWhiteColor 判断颜色是否为近白页面底色以过滤无效高亮色块
// 入参: c 源颜色
// 返回: bool 是否接近纯白或完全透明
func htmlIsNearWhiteColor(c gfxgo.Color) bool {
	if c.A < 0.04 {
		return true
	}
	r := clampUnitByte(float64(c.R))
	g := clampUnitByte(float64(c.G))
	b := clampUnitByte(float64(c.B))
	return r >= 248 && g >= 248 && b >= 248
}

// htmlTableBorderCSS 将表格单边TableBorder配置转换为标准CSS边框声明值
// 入参: side 单元格单边边框覆写（nil表示沿用默认）, def 表格默认边框
// 返回: string CSS边框值，空串表示无需单独覆写
func htmlTableBorderCSS(side *TableBorder, def TableBorder) string {
	var b TableBorder
	if side != nil {
		b = *side
	} else {
		b = def
	}
	if b.Style == TableBorderNone {
		return "none"
	}
	if side == nil && b.Style == "" && b.Width <= 0 && strings.TrimSpace(b.Color) == "" {
		return ""
	}
	style := "solid"
	switch b.Style {
	case TableBorderDashed:
		style = "dashed"
	case TableBorderDotted:
		style = "dotted"
	}
	wPt := b.Width * ooxPtPerMM
	if !finite(wPt) || wPt <= 0 {
		wPt = 0.75
	}
	wPt = max(min(wPt, 6.0), 0.5)
	clr := "#d1d5db"
	if parsed, ok := ooxParseRGBString(b.Color); ok {
		clr = htmlFormatCSSColor(parsed)
	}
	return htmlFormatNonNegMM(wPt) + "pt " + style + " " + clr
}

// htmlFlowDetectHeading 结合文档大纲层级、字号与粗体特征判定视觉行的语义标题级别(1..6，0表示正文)
// 入参: ln 视觉行, bodySize 正文字号pt, outlineLevels 大纲标题映射
// 返回: int 标题级别(0..6)
func htmlFlowDetectHeading(ln ooxVisualLine, bodySize float64, outlineLevels map[string]int) int {
	return ooxDetectVisualLineHeading(&ln, bodySize, outlineLevels, nil)
}

// htmlAttachTextHighlights 从页面实心色块路径中识别覆盖文本的底纹高亮并记录被消费路径索引
// 入参: texts 页面正文文本切片, paths 页面路径切片, pageW 页宽pt, bodySize 正文字号pt
// 返回: map[int]gfxgo.Color 文本order到底纹颜色映射, map[int]bool 被底纹吸收的路径索引集
func htmlAttachTextHighlights(texts []ooxExtractedText, paths []ooxExtractedPath, pageW, bodySize float64) (map[int]gfxgo.Color, map[int]bool) {
	if len(texts) == 0 || len(paths) == 0 {
		return nil, nil
	}
	textBg := make(map[int]gfxgo.Color)
	usedPath := make(map[int]bool)
	maxH := max(bodySize*2.8, 38.0)
	for pi, p := range paths {
		if p.isLine || p.custom || (p.preset != "rect" && p.preset != "roundRect") {
			continue
		}
		if p.fill == nil || p.fill.Kind != ooxgo.ScenePaintSolid || p.stroke != nil {
			continue
		}
		if htmlIsNearWhiteColor(p.fill.Color) {
			continue
		}
		pw, ph := p.bounds.Width(), p.bounds.Height()
		if pw < 4.0 || ph < 4.0 || ph > maxH || (pageW > 0 && pw >= pageW*0.92) {
			continue
		}
		var matched []int
		for _, it := range texts {
			if strings.TrimSpace(it.text) == "" {
				continue
			}
			tb := it.bounds
			if tb.Empty() || ph > max(tb.Height()*2.4, it.fontSize*2.6) {
				continue
			}
			inter := p.bounds.Intersect(tb)
			if inter.Empty() {
				continue
			}
			tbArea := max(tb.Width()*tb.Height(), 1.0)
			if inter.Width()*inter.Height() >= tbArea*0.62 {
				matched = append(matched, it.order)
			}
		}
		if len(matched) > 0 {
			for _, ord := range matched {
				if _, exists := textBg[ord]; !exists {
					textBg[ord] = p.fill.Color
				}
			}
			usedPath[pi] = true
		}
	}
	return textBg, usedPath
}

// htmlBuildPathGeometry 获取路径的有效gfxgo.Path几何对象
// 入参: p 提取出的矢量路径
// 返回: gfxgo.Path 矢量路径
func htmlBuildPathGeometry(p ooxExtractedPath) gfxgo.Path {
	if !p.path.Empty() {
		return p.path
	}
	var pb gfxgo.PathBuilder
	if p.isLine {
		pb.MoveTo(p.p0)
		pb.LineTo(p.p1)
	} else if p.preset == "ellipse" {
		pb.AddEllipse(p.bounds.Center(), p.bounds.Width()*0.5, p.bounds.Height()*0.5)
	} else if !p.bounds.Empty() {
		pb.AddRect(p.bounds)
	}
	return pb.Build()
}

// htmlPathsCanUseSceneSVG 判断矢量路径集合是否可直接由gfxgo/svg矢量编码保留纯色、渐变与图案
// 入参: paths 路径集合
// 返回: bool 是否可交由gfxgo/svg编码
func htmlPathsCanUseSceneSVG(paths []ooxExtractedPath) bool {
	for _, p := range paths {
		if p.fill != nil && p.fill.Kind == ooxgo.ScenePaintSweep {
			return false
		}
		if p.stroke != nil && p.stroke.Paint.Kind == ooxgo.ScenePaintSweep {
			return false
		}
	}
	return true
}

// htmlAppendSVGGradientStops 向SVG渐变定义写入标准stop节点序列
// 入参: defs 定义缓冲, stops 渐变停靠点切片
func htmlAppendSVGGradientStops(defs *strings.Builder, stops []ooxgo.SceneGradientStop) {
	sorted := make([]ooxgo.SceneGradientStop, len(stops))
	copy(sorted, stops)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Offset < sorted[j].Offset })
	for _, st := range sorted {
		off := min(max(st.Offset, 0.0), 1.0) * 100.0
		hex, op := ooxFormatSVGColor(st.Color)
		defs.WriteString(`<stop offset="`)
		defs.WriteString(htmlFormatNonNegMM(off))
		defs.WriteString(`%" stop-color="`)
		defs.WriteString(hex)
		defs.WriteByte('"')
		if op < 0.995 {
			defs.WriteString(` stop-opacity="`)
			defs.WriteString(htmlFormatNonNegMM(op))
			defs.WriteByte('"')
		}
		defs.WriteString(`/>`)
	}
}

// htmlEncodeDirectSVGPaint 将场景画刷编码为SVG fill/stroke属性值并按需向defs注册渐变或图案定义
// 入参: paint 场景画刷, ox/oy 局部原点偏移pt, idPrefix 唯一ID前缀, defSeq 定义序号指针, defs 定义缓冲
// 返回: string 颜色或url(#...)值, float64 不透明度, bool 是否有效可见
func htmlEncodeDirectSVGPaint(paint *ooxgo.ScenePaint, ox, oy float64, idPrefix string, defSeq *int, defs *strings.Builder) (string, float64, bool) {
	if paint == nil || paint.Kind == ooxgo.ScenePaintNone {
		return "none", 1.0, false
	}
	spreadAttr := func(sp gfxgo.SpreadMode) string {
		switch sp {
		case gfxgo.SpreadRepeat:
			return ` spreadMethod="repeat"`
		case gfxgo.SpreadReflect:
			return ` spreadMethod="reflect"`
		default:
			return ""
		}
	}
	switch paint.Kind {
	case ooxgo.ScenePaintSolid:
		if paint.Color.A <= 1e-6 {
			return "none", 0, false
		}
		hex, op := ooxFormatSVGColor(paint.Color)
		return hex, op, true
	case ooxgo.ScenePaintLinear:
		if len(paint.Stops) == 0 {
			return "none", 0, false
		}
		*defSeq++
		id := idPrefix + "d" + strconv.Itoa(*defSeq)
		defs.WriteString(`<linearGradient id="`)
		defs.WriteString(html.EscapeString(id))
		defs.WriteString(`" gradientUnits="userSpaceOnUse" x1="`)
		defs.WriteString(htmlFormatMM(paint.Start.X - ox))
		defs.WriteString(`" y1="`)
		defs.WriteString(htmlFormatMM(paint.Start.Y - oy))
		defs.WriteString(`" x2="`)
		defs.WriteString(htmlFormatMM(paint.End.X - ox))
		defs.WriteString(`" y2="`)
		defs.WriteString(htmlFormatMM(paint.End.Y - oy))
		defs.WriteByte('"')
		defs.WriteString(spreadAttr(paint.Spread))
		defs.WriteByte('>')
		htmlAppendSVGGradientStops(defs, paint.Stops)
		defs.WriteString(`</linearGradient>`)
		return "url(#" + id + ")", 1.0, true
	case ooxgo.ScenePaintRadial, ooxgo.ScenePaintPathGradient:
		if len(paint.Stops) == 0 {
			return "none", 0, false
		}
		cx, cy := paint.End.X-ox, paint.End.Y-oy
		fx, fy := paint.Start.X-ox, paint.Start.Y-oy
		r := paint.Radius
		if paint.Kind == ooxgo.ScenePaintPathGradient && !paint.Bounds.Empty() {
			center, pr := ooxPathGradientCenterRadius(paint.Bounds, paint.FillToRect)
			cx, cy = center.X-ox, center.Y-oy
			fx, fy = cx, cy
			r = pr
		}
		if r <= 0 {
			r = 1.0
		}
		*defSeq++
		id := idPrefix + "d" + strconv.Itoa(*defSeq)
		defs.WriteString(`<radialGradient id="`)
		defs.WriteString(html.EscapeString(id))
		defs.WriteString(`" gradientUnits="userSpaceOnUse" cx="`)
		defs.WriteString(htmlFormatMM(cx))
		defs.WriteString(`" cy="`)
		defs.WriteString(htmlFormatMM(cy))
		defs.WriteString(`" r="`)
		defs.WriteString(htmlFormatNonNegMM(r))
		defs.WriteString(`" fx="`)
		defs.WriteString(htmlFormatMM(fx))
		defs.WriteString(`" fy="`)
		defs.WriteString(htmlFormatMM(fy))
		defs.WriteByte('"')
		if paint.StartRadius > 0 {
			defs.WriteString(` fr="`)
			defs.WriteString(htmlFormatNonNegMM(paint.StartRadius))
			defs.WriteByte('"')
		}
		defs.WriteString(spreadAttr(paint.Spread))
		defs.WriteByte('>')
		htmlAppendSVGGradientStops(defs, paint.Stops)
		defs.WriteString(`</radialGradient>`)
		return "url(#" + id + ")", 1.0, true
	case ooxgo.ScenePaintPattern:
		bits, ok := ooxgo.PatternBits(paint.Pattern)
		if !ok {
			bits, _ = ooxgo.PatternBits("pct50")
		}
		*defSeq++
		id := idPrefix + "d" + strconv.Itoa(*defSeq)
		fgHex, fgOp := ooxFormatSVGColor(paint.Color)
		bgHex, bgOp := ooxFormatSVGColor(paint.BackgroundColor)
		defs.WriteString(`<pattern id="`)
		defs.WriteString(html.EscapeString(id))
		defs.WriteString(`" width="6" height="6" patternUnits="userSpaceOnUse">`)
		if bgOp > 0.005 {
			defs.WriteString(`<rect width="6" height="6" fill="`)
			defs.WriteString(bgHex)
			defs.WriteByte('"')
			if bgOp < 0.995 {
				defs.WriteString(` fill-opacity="`)
				defs.WriteString(htmlFormatNonNegMM(bgOp))
				defs.WriteByte('"')
			}
			defs.WriteString(`/>`)
		}
		if fgOp > 0.005 {
			for y := range 8 {
				for x := range 8 {
					if (bits[y]>>(7-uint(x)))&1 == 0 {
						continue
					}
					defs.WriteString(`<rect x="`)
					defs.WriteString(htmlFormatNonNegMM(float64(x) * 0.75))
					defs.WriteString(`" y="`)
					defs.WriteString(htmlFormatNonNegMM(float64(y) * 0.75))
					defs.WriteString(`" width="0.75" height="0.75" fill="`)
					defs.WriteString(fgHex)
					defs.WriteByte('"')
					if fgOp < 0.995 {
						defs.WriteString(` fill-opacity="`)
						defs.WriteString(htmlFormatNonNegMM(fgOp))
						defs.WriteByte('"')
					}
					defs.WriteString(`/>`)
				}
			}
		}
		defs.WriteString(`</pattern>`)
		return "url(#" + id + ")", 1.0, true
	case ooxgo.ScenePaintImage:
		if len(paint.ImageData) == 0 {
			return "none", 0, false
		}
		w := max(paint.Bounds.Width(), 8.0)
		h := max(paint.Bounds.Height(), 8.0)
		*defSeq++
		id := idPrefix + "d" + strconv.Itoa(*defSeq)
		mime := htmlImageMIMEByFormat(paint.ImageFormat)
		defs.WriteString(`<pattern id="`)
		defs.WriteString(html.EscapeString(id))
		defs.WriteString(`" patternUnits="userSpaceOnUse" x="`)
		defs.WriteString(htmlFormatMM(paint.Bounds.Min.X - ox))
		defs.WriteString(`" y="`)
		defs.WriteString(htmlFormatMM(paint.Bounds.Min.Y - oy))
		defs.WriteString(`" width="`)
		defs.WriteString(htmlFormatNonNegMM(w))
		defs.WriteString(`" height="`)
		defs.WriteString(htmlFormatNonNegMM(h))
		defs.WriteString(`"><image width="`)
		defs.WriteString(htmlFormatNonNegMM(w))
		defs.WriteString(`" height="`)
		defs.WriteString(htmlFormatNonNegMM(h))
		defs.WriteString(`" preserveAspectRatio="none" href="data:`)
		defs.WriteString(mime)
		defs.WriteString(`;base64,`)
		defs.WriteString(base64.StdEncoding.EncodeToString(paint.ImageData))
		defs.WriteString(`"/></pattern>`)
		return "url(#" + id + ")", 1.0, true
	default:
		if c := ooxPaintPrimaryColor(paint); c != nil {
			hex, op := ooxFormatSVGColor(*c)
			return hex, op, op > 1e-6
		}
		return "none", 0, false
	}
}

// htmlDirectPathsToSVGWithPrefix 按指定唯一ID前缀将矢量路径与二维文本序列化为保留evenodd、渐变与图案的标准内联SVG片段
// 入参: paths 矢量路径切片, texts 可选二维文本切片, boundsPt 局部裁剪包围盒pt, className CSS类名, ariaLabel 可选无障碍标签, idPrefix 唯一ID前缀
// 返回: string 内联SVG标签片段
func htmlDirectPathsToSVGWithPrefix(paths []ooxExtractedPath, texts []ooxExtractedText, boundsPt gfxgo.Rect, className, ariaLabel, idPrefix string) string {
	w := boundsPt.Width()
	h := boundsPt.Height()
	if !finite(w) || !finite(h) || w < 0.5 || h < 0.5 {
		return ""
	}
	var defs strings.Builder
	var body strings.Builder
	defSeq := 0
	ox, oy := boundsPt.Min.X, boundsPt.Min.Y
	hasBody := false
	for _, p := range paths {
		gp := htmlBuildPathGeometry(p)
		if gp.Empty() {
			continue
		}
		curves := gp.ToCurves(0.05)
		var d strings.Builder
		for seg := range curves.Segments() {
			switch seg.Verb {
			case gfxgo.VerbMove:
				d.WriteString("M")
				d.WriteString(htmlFormatMM(seg.P0.X - ox))
				d.WriteByte(' ')
				d.WriteString(htmlFormatMM(seg.P0.Y - oy))
			case gfxgo.VerbLine:
				d.WriteString("L")
				d.WriteString(htmlFormatMM(seg.P0.X - ox))
				d.WriteByte(' ')
				d.WriteString(htmlFormatMM(seg.P0.Y - oy))
			case gfxgo.VerbQuad:
				d.WriteString("Q")
				d.WriteString(htmlFormatMM(seg.P0.X - ox))
				d.WriteByte(' ')
				d.WriteString(htmlFormatMM(seg.P0.Y - oy))
				d.WriteByte(' ')
				d.WriteString(htmlFormatMM(seg.P1.X - ox))
				d.WriteByte(' ')
				d.WriteString(htmlFormatMM(seg.P1.Y - oy))
			case gfxgo.VerbCubic:
				d.WriteString("C")
				d.WriteString(htmlFormatMM(seg.P0.X - ox))
				d.WriteByte(' ')
				d.WriteString(htmlFormatMM(seg.P0.Y - oy))
				d.WriteByte(' ')
				d.WriteString(htmlFormatMM(seg.P1.X - ox))
				d.WriteByte(' ')
				d.WriteString(htmlFormatMM(seg.P1.Y - oy))
				d.WriteByte(' ')
				d.WriteString(htmlFormatMM(seg.P2.X - ox))
				d.WriteByte(' ')
				d.WriteString(htmlFormatMM(seg.P2.Y - oy))
			case gfxgo.VerbClose:
				d.WriteByte('Z')
			}
		}
		if d.Len() == 0 {
			continue
		}
		hasBody = true
		body.WriteString(`<path d="`)
		body.WriteString(d.String())
		body.WriteByte('"')
		if p.fill != nil {
			if fillVal, op, ok := htmlEncodeDirectSVGPaint(p.fill, ox, oy, idPrefix, &defSeq, &defs); ok {
				body.WriteString(` fill="`)
				body.WriteString(fillVal)
				body.WriteByte('"')
				if op < 0.995 {
					body.WriteString(` fill-opacity="`)
					body.WriteString(htmlFormatNonNegMM(op))
					body.WriteByte('"')
				}
				if p.fillRule == gfxgo.FillEvenOdd {
					body.WriteString(` fill-rule="evenodd"`)
				}
			} else {
				body.WriteString(` fill="none"`)
			}
		} else {
			body.WriteString(` fill="none"`)
		}
		if p.stroke != nil {
			if strokeVal, op, ok := htmlEncodeDirectSVGPaint(&p.stroke.Paint, ox, oy, idPrefix, &defSeq, &defs); ok {
				body.WriteString(` stroke="`)
				body.WriteString(strokeVal)
				body.WriteByte('"')
				if op < 0.995 {
					body.WriteString(` stroke-opacity="`)
					body.WriteString(htmlFormatNonNegMM(op))
					body.WriteByte('"')
				}
				sw := max(p.stroke.Width, 0.4)
				body.WriteString(` stroke-width="`)
				body.WriteString(htmlFormatNonNegMM(sw))
				body.WriteByte('"')
				if len(p.stroke.Dash) > 0 {
					body.WriteString(` stroke-dasharray="`)
					for di, dv := range p.stroke.Dash {
						if di > 0 {
							body.WriteByte(' ')
						}
						body.WriteString(htmlFormatNonNegMM(dv))
					}
					body.WriteByte('"')
				}
			}
		}
		body.WriteString(`/>`)
	}
	for _, tx := range texts {
		txt := strings.TrimSpace(tx.text)
		if txt == "" {
			continue
		}
		hasBody = true
		x := tx.bounds.Min.X - ox
		y := tx.baselineY - oy
		if tx.baselineY <= 0 {
			y = tx.bounds.Max.Y - oy - max(tx.fontSize*0.18, 1.0)
		}
		fs := max(tx.fontSize, 5.0)
		fam := htmlSanitizeCSSFontFamily(tx.fontFamily)
		if fam == "" {
			fam = "Cambria Math,serif"
		}
		hexClr, op := ooxFormatSVGColor(tx.color)
		body.WriteString(`<text x="`)
		body.WriteString(htmlFormatMM(x))
		body.WriteString(`" y="`)
		body.WriteString(htmlFormatMM(y))
		body.WriteString(`" font-family="`)
		body.WriteString(html.EscapeString(fam))
		body.WriteString(`" font-size="`)
		body.WriteString(htmlFormatNonNegMM(fs))
		body.WriteString(`" fill="`)
		body.WriteString(hexClr)
		body.WriteByte('"')
		if op < 0.995 {
			body.WriteString(` fill-opacity="`)
			body.WriteString(htmlFormatNonNegMM(op))
			body.WriteByte('"')
		}
		if tx.bold {
			body.WriteString(` font-weight="bold"`)
		}
		if tx.italic {
			body.WriteString(` font-style="italic"`)
		}
		body.WriteByte('>')
		body.WriteString(html.EscapeString(txt))
		body.WriteString(`</text>`)
	}
	if !hasBody {
		return ""
	}
	var sb strings.Builder
	sb.WriteString(`<svg`)
	if className != "" {
		sb.WriteString(` class="`)
		sb.WriteString(html.EscapeString(className))
		sb.WriteByte('"')
	}
	if ariaLabel != "" {
		sb.WriteString(` role="img" aria-label="`)
		sb.WriteString(html.EscapeString(ariaLabel))
		sb.WriteByte('"')
	}
	sb.WriteString(` xmlns="http://www.w3.org/2000/svg" viewBox="0 0 `)
	sb.WriteString(htmlFormatNonNegMM(w))
	sb.WriteByte(' ')
	sb.WriteString(htmlFormatNonNegMM(h))
	sb.WriteString(`" style="width:min(100%,`)
	sb.WriteString(htmlFormatNonNegMM(w))
	sb.WriteString(`pt);height:auto;display:block;margin:0 auto">`)
	if defs.Len() > 0 {
		sb.WriteString(`<defs>`)
		sb.WriteString(defs.String())
		sb.WriteString(`</defs>`)
	}
	sb.WriteString(body.String())
	sb.WriteString(`</svg>`)
	return sb.String()
}

// htmlPathsToInlineSVGWithPrefix 按唯一ID前缀将矢量路径转换为保留evenodd、渐变与图案的内联SVG片段
// 入参: ctx 取消上下文, paths 矢量路径切片, texts 可选附带文本切片, boundsPt 原始包围盒pt, className CSS类名, ariaLabel 可选无障碍标签, idPrefix 唯一ID前缀
// 返回: string 内联SVG标签片段
func htmlPathsToInlineSVGWithPrefix(ctx context.Context, paths []ooxExtractedPath, texts []ooxExtractedText, boundsPt gfxgo.Rect, className, ariaLabel, idPrefix string) string {
	if len(paths) == 0 && len(texts) == 0 {
		return ""
	}
	pad := 1.5
	for _, p := range paths {
		if p.stroke != nil && p.stroke.Width > 0 {
			pad = max(pad, p.stroke.Width*1.2)
		}
	}
	rBounds := gfxgo.Rect{
		Min: gfxgo.Pt(boundsPt.Min.X-pad, boundsPt.Min.Y-pad),
		Max: gfxgo.Pt(boundsPt.Max.X+pad, boundsPt.Max.Y+pad),
	}
	if rBounds.Width() < 1.0 || rBounds.Height() < 1.0 {
		return ""
	}
	if len(paths) > 0 && htmlPathsCanUseSceneSVG(paths) {
		rec := gfxgo.NewRecorder()
		drewAny := false
		for _, p := range paths {
			gp := htmlBuildPathGeometry(p)
			if gp.Empty() {
				continue
			}
			if p.fill != nil {
				if fp, ok := ooxScenePaintToGFX(ctx, *p.fill, 1.0); ok {
					rec.Fill(gp, p.fillRule, fp)
					drewAny = true
				}
			}
			if p.stroke != nil {
				if sp, ok := ooxScenePaintToGFX(ctx, p.stroke.Paint, 1.0); ok {
					ooxRecordSceneStrokeGFX(rec, gp, p.stroke, sp)
					drewAny = true
				}
			}
		}
		if drewAny {
			scene := rec.Finish()
			if rawSVG, ok := ooxSceneToSVGWithIDPrefix(ctx, scene, rBounds, texts, idPrefix); ok && len(rawSVG) > 0 {
				s := string(rawSVG)
				if idx := strings.Index(s, "<svg"); idx >= 0 {
					s = s[idx:]
				}
				var setAttrs [][2]string
				if className != "" {
					setAttrs = append(setAttrs, [2]string{"class", className})
				}
				if ariaLabel != "" {
					setAttrs = append(setAttrs, [2]string{"role", "img"}, [2]string{"aria-label", ariaLabel})
				}
				setAttrs = append(setAttrs, [2]string{"style", "width:min(100%," + htmlFormatNonNegMM(rBounds.Width()) + "pt);height:auto;display:block;margin:0 auto"})
				return htmlMergeSVGOpenTagAttrs(s, setAttrs)
			}
		}
	}
	return htmlDirectPathsToSVGWithPrefix(paths, texts, rBounds, className, ariaLabel, idPrefix)
}

// htmlRectsOverlap 判断两个包围盒（包含零厚度水平或垂直线段）是否存在重叠或接触
// 入参: a 包围盒A, b 包围盒B
// 返回: bool 是否相交或接触
func htmlRectsOverlap(a, b gfxgo.Rect) bool {
	return a.Max.X >= b.Min.X && a.Min.X <= b.Max.X && a.Max.Y >= b.Min.Y && a.Min.Y <= b.Max.Y
}

// htmlRectUnion 合并两个包围盒并保留零厚度水平或垂直线段的真实外包范围
// 入参: a 包围盒A, b 包围盒B
// 返回: gfxgo.Rect 合并后的外包矩形
func htmlRectUnion(a, b gfxgo.Rect) gfxgo.Rect {
	return gfxgo.Rect{
		Min: gfxgo.Pt(min(a.Min.X, b.Min.X), min(a.Min.Y, b.Min.Y)),
		Max: gfxgo.Pt(max(a.Max.X, b.Max.X), max(a.Max.Y, b.Max.Y)),
	}
}

// htmlClusterVectorPaths 将页面剩余的视觉矢量路径（红头横线、电子印章、矢量图表、装饰边框、矢量二维码等）按空间邻近聚类为唯一前缀嵌入式SVG块
// 入参: ctx 取消上下文, ep 页面提取结果, consumedPaths 已被公式/底纹/页眉线消费的路径索引集, svgSeq 文档级唯一内联SVG序号指针
// 返回: []htmlFlowVectorBlock 矢量SVG块列表
func htmlClusterVectorPaths(ctx context.Context, ep *ooxExtractedPage, consumedPaths map[int]bool, svgSeq *int) []htmlFlowVectorBlock {
	if ep == nil || len(ep.paths) == 0 {
		return nil
	}
	var cand []int
	for i, p := range ep.paths {
		if consumedPaths[i] {
			continue
		}
		if p.fill == nil && p.stroke == nil {
			continue
		}
		if !p.isLine && !p.custom && p.stroke == nil && p.fill != nil && ep.width > 0 && ep.height > 0 && p.bounds.Width() >= ep.width*0.92 && p.bounds.Height() >= ep.height*0.92 {
			continue
		}
		if p.bounds.Width() < 0.25 && p.bounds.Height() < 0.25 {
			continue
		}
		cand = append(cand, i)
	}
	if len(cand) == 0 {
		return nil
	}
	sort.SliceStable(cand, func(i, j int) bool {
		bi, bj := ep.paths[cand[i]].bounds, ep.paths[cand[j]].bounds
		if bi.Min.Y != bj.Min.Y {
			return bi.Min.Y < bj.Min.Y
		}
		return bi.Min.X < bj.Min.X
	})
	parent := make([]int, len(cand))
	for i := range parent {
		parent[i] = i
	}
	find := func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	isRule := make([]bool, len(cand))
	for i, pi := range cand {
		isRule[i] = ooxIsHorizontalRule(ep.paths[pi], max(ep.width*0.20, 48.0))
	}
	for a := 0; a < len(cand); a++ {
		ba := ep.paths[cand[a]].bounds
		padA := 10.0
		if isRule[a] {
			padA = 6.0
		}
		expA := gfxgo.Rect{Min: gfxgo.Pt(ba.Min.X-padA, ba.Min.Y-padA), Max: gfxgo.Pt(ba.Max.X+padA, ba.Max.Y+padA)}
		for b := a + 1; b < len(cand); b++ {
			bb := ep.paths[cand[b]].bounds
			if bb.Min.Y > expA.Max.Y+12.0 {
				break
			}
			if isRule[a] != isRule[b] {
				continue
			}
			if htmlRectsOverlap(expA, bb) {
				ra, rb := find(a), find(b)
				if ra != rb {
					parent[ra] = rb
				}
			}
		}
	}
	groups := make(map[int][]int)
	var groupOrder []int
	for i := range cand {
		r := find(i)
		if _, ok := groups[r]; !ok {
			groupOrder = append(groupOrder, r)
		}
		groups[r] = append(groups[r], cand[i])
	}
	out := make([]htmlFlowVectorBlock, 0, len(groupOrder))
	for _, root := range groupOrder {
		idxs := groups[root]
		ub := ep.paths[idxs[0]].bounds
		minOrd := ep.paths[idxs[0]].order
		paths := make([]ooxExtractedPath, 0, len(idxs))
		for _, pi := range idxs {
			p := ep.paths[pi]
			ub = htmlRectUnion(ub, p.bounds)
			if p.order < minOrd {
				minOrd = p.order
			}
			paths = append(paths, p)
		}
		if ub.Width() < 2.0 && ub.Height() < 0.5 {
			continue
		}
		prefix := "v" + strconv.Itoa(len(out)+1) + "_"
		if svgSeq != nil {
			*svgSeq++
			prefix = "fv" + strconv.Itoa(*svgSeq) + "_"
		}
		svgHTML := htmlPathsToInlineSVGWithPrefix(ctx, paths, nil, ub, "ofd-vec-svg", "", prefix)
		if svgHTML == "" {
			continue
		}
		out = append(out, htmlFlowVectorBlock{
			bounds:  ub,
			svgHTML: svgHTML,
			order:   minOrd,
		})
	}
	return out
}

// htmlBuildMathInlineSVG 将公式区域的原始矢量路径与二维坐标字形文本渲染为精准内联SVG
// 入参: ctx 取消上下文, mf 识别出的公式对象, bodyTexts 页面正文文本切片, mathTextUsed 公式占用文本索引集, paths 页面路径切片, mathPathUsed 公式占用路径索引集, svgSeq 文档级唯一内联SVG序号指针
// 返回: string 保留二维数学结构的内联SVG，无有效几何时返回空串
func htmlBuildMathInlineSVG(ctx context.Context, mf ooxExtractedMath, bodyTexts []ooxExtractedText, mathTextUsed map[int]bool, paths []ooxExtractedPath, mathPathUsed map[int]bool, svgSeq *int) string {
	exp := gfxgo.Rect{
		Min: gfxgo.Pt(mf.bounds.Min.X-4.0, mf.bounds.Min.Y-4.0),
		Max: gfxgo.Pt(mf.bounds.Max.X+4.0, mf.bounds.Max.Y+4.0),
	}
	ub := mf.bounds
	var mPaths []ooxExtractedPath
	for pi, p := range paths {
		if mathPathUsed[pi] && htmlRectsOverlap(exp, p.bounds) {
			mPaths = append(mPaths, p)
			ub = htmlRectUnion(ub, p.bounds)
		}
	}
	var mTexts []ooxExtractedText
	for _, it := range bodyTexts {
		if mathTextUsed[it.order] && htmlRectsOverlap(exp, it.bounds) {
			mTexts = append(mTexts, it)
			ub = htmlRectUnion(ub, it.bounds)
		}
	}
	if len(mPaths) == 0 && len(mTexts) == 0 {
		return ""
	}
	pad := 3.0
	rBounds := gfxgo.Rect{Min: gfxgo.Pt(ub.Min.X-pad, ub.Min.Y-pad), Max: gfxgo.Pt(ub.Max.X+pad, ub.Max.Y+pad)}
	prefix := "fm_"
	if svgSeq != nil {
		*svgSeq++
		prefix = "fm" + strconv.Itoa(*svgSeq) + "_"
	}
	return htmlDirectPathsToSVGWithPrefix(mPaths, mTexts, rBounds, "ofd-math-svg", strings.TrimSpace(mf.expr), prefix)
}

// htmlPrepareLineRunItems 为单行视觉文本计算行级上下标与高亮底纹元数据
// 入参: ln 视觉行, textBg 文本order到底纹颜色映射
// 返回: []htmlFlowRunItem 增强后的行内富文本条目切片
func htmlPrepareLineRunItems(ln *ooxVisualLine, textBg map[int]gfxgo.Color) []htmlFlowRunItem {
	if ln == nil || len(ln.items) == 0 {
		return nil
	}
	mainFS := ln.fontSize
	mainBaseY := ln.baselineY
	mainMidY := ln.bounds.Center().Y
	bestScore := -1
	for _, it := range ln.items {
		if it.inlineMath != nil {
			continue
		}
		cnt := utf8.RuneCountInString(strings.TrimSpace(it.text))
		if cnt > bestScore && it.fontSize > 0 {
			bestScore = cnt
			mainFS = it.fontSize
			if it.baselineY > 0 {
				mainBaseY = it.baselineY
			}
			mainMidY = it.bounds.Center().Y
		}
	}
	runs := make([]htmlFlowRunItem, 0, len(ln.items))
	for k, it := range ln.items {
		isSup, isSub := false, false
		if it.inlineMath == nil && mainFS > 0 && it.fontSize > 0 && it.fontSize <= mainFS*0.85 && utf8.RuneCountInString(strings.TrimSpace(it.text)) <= 12 {
			if mainBaseY > 0 && it.baselineY > 0 {
				if it.baselineY < mainBaseY-mainFS*0.18 {
					isSup = true
				} else if it.baselineY > mainBaseY+mainFS*0.12 {
					isSub = true
				}
			} else if !it.bounds.Empty() {
				cy := it.bounds.Center().Y
				if cy < mainMidY-mainFS*0.20 {
					isSup = true
				} else if cy > mainMidY+mainFS*0.18 {
					isSub = true
				}
			}
		}
		var bg *gfxgo.Color
		if c, ok := textBg[it.order]; ok {
			cp := c
			bg = &cp
		}
		spBefore := false
		if k > 0 {
			gap := it.bounds.Min.X - ln.items[k-1].bounds.Max.X
			minFS := max(min(it.fontSize, ln.items[k-1].fontSize), 4.0)
			if gap > max(minFS*0.25, 1.8) && !strings.HasPrefix(it.text, " ") {
				spBefore = true
			}
		}
		runs = append(runs, htmlFlowRunItem{
			item:        it,
			sup:         isSup,
			sub:         isSub,
			bg:          bg,
			spaceBefore: spBefore,
		})
	}
	return runs
}

// htmlDetectParagraphAlign 根据段落各视觉行相对页面有效版心左右边界的位置推断真实对齐方式
// 入参: lines 组成段落的视觉行列表, contentLeft 版心左缘pt, contentRight 版心右缘pt
// 返回: string 对齐方式("center"/"right"/"justify"，左对齐或默认返回空串)
func htmlDetectParagraphAlign(lines []*ooxVisualLine, contentLeft, contentRight float64) string {
	contentW := contentRight - contentLeft
	if len(lines) == 0 || contentW < 60.0 {
		return ""
	}
	allCentered := true
	allRight := true
	fullLines := 0
	for i, ln := range lines {
		leftGap := ln.bounds.Min.X - contentLeft
		rightGap := contentRight - ln.bounds.Max.X
		if math.Abs(leftGap-rightGap) > max(12.0, contentW*0.045) || leftGap < max(16.0, contentW*0.07) {
			allCentered = false
		}
		if rightGap > 12.0 || leftGap < max(36.0, contentW*0.18) {
			allRight = false
		}
		if i < len(lines)-1 && leftGap <= max(ln.fontSize*2.6, 28.0) && rightGap <= 10.0 && ln.bounds.Width() >= contentW*0.72 {
			fullLines++
		}
	}
	if allCentered {
		return "center"
	}
	if allRight {
		return "right"
	}
	if len(lines) >= 3 && fullLines >= len(lines)-1 {
		return "justify"
	}
	return ""
}

// htmlMatchCellLink 查找中心点落在指定单元格物理毫米区域内的页面超链接目标
// 入参: cellBox 单元格物理毫米框, links 页面超链接切片, pageIndexByID 页面ID索引表, attachByID 附件映射, attachLabel 附件提示标签
// 返回: string 安全链接地址, string 提示标题, int 目标零基页索引（非页内跳转返回-1）
func htmlMatchCellLink(cellBox Box, links []PageLink, pageIndexByID map[string]int, attachByID map[string]htmlAttachmentItem, attachLabel string) (string, string, int) {
	if len(links) == 0 || cellBox.W <= 0 || cellBox.H <= 0 {
		return "", "", -1
	}
	prefix := strings.TrimSpace(attachLabel)
	if prefix == "" {
		prefix = "附件"
	}
	for _, lk := range links {
		if lk.Box.W <= 0 || lk.Box.H <= 0 {
			continue
		}
		cx := lk.Box.X + lk.Box.W*0.5
		cy := lk.Box.Y + lk.Box.H*0.5
		if cx < cellBox.X-1.0 || cx > cellBox.X+cellBox.W+1.0 || cy < cellBox.Y-1.0 || cy > cellBox.Y+cellBox.H+1.0 {
			continue
		}
		if lk.Dest != nil && lk.Dest.PageID != "" {
			if idx, ok := pageIndexByID[editorResourceID(lk.Dest.PageID)]; ok {
				return "#page-" + strconv.Itoa(idx+1), "", idx
			}
		}
		if strings.TrimSpace(lk.Attachment) != "" {
			if att, ok := attachByID[lk.Attachment]; ok {
				return "#" + att.safeID, prefix + ": " + att.name, -1
			}
			if att, ok := attachByID[editorResourceID(lk.Attachment)]; ok {
				return "#" + att.safeID, prefix + ": " + att.name, -1
			}
		}
		if safe := sanitizeLinkURI(lk.URI, true); safe != "" {
			return safe, "", -1
		}
	}
	return "", "", -1
}

// htmlWriteFlowTable 将结构化表格输出为含合并单元格、内嵌图像、富文本样式、超链接与真实边框的语义HTML5表格
// 入参: bw 输出缓冲写入器, et 结构化表格, pageBox 页面物理毫米框, pageLinks 页面超链接列表, pageIndexByID 页面ID索引表, attachByID 附件映射, bodySize 正文字号pt, attachLabel 附件提示标签
func htmlWriteFlowTable(bw *bufio.Writer, et ooxExportTable, pageBox Box, pageLinks []PageLink, pageIndexByID map[string]int, attachByID map[string]htmlAttachmentItem, bodySize float64, attachLabel string) {
	tbl := et.table
	nRows := len(tbl.Rows)
	nCols := len(tbl.Columns)
	if nRows == 0 || nCols == 0 {
		return
	}
	covered := make([][]bool, nRows)
	for r := range nRows {
		covered[r] = make([]bool, nCols)
	}
	colOffsets := make([]float64, nCols+1)
	for c := range nCols {
		colOffsets[c+1] = colOffsets[c] + max(tbl.Columns[c].Width, 0.0)
	}
	rowOffsets := make([]float64, nRows+1)
	for r := range nRows {
		rowOffsets[r+1] = rowOffsets[r] + max(tbl.Rows[r].Height, 0.0)
	}
	tblOriginXMM := pageBox.X + et.framePt.Min.X*ooxMMPerPt
	tblOriginYMM := pageBox.Y + et.framePt.Min.Y*ooxMMPerPt
	headerRows := 0
	for r := 0; r < nRows && tbl.Rows[r].Header; r++ {
		headerRows++
	}
	theadRows := headerRows
	for theadRows > 0 {
		cross := false
		for r := 0; r < theadRows && !cross; r++ {
			if r >= len(tbl.Cells) {
				continue
			}
			for c := 0; c < nCols && c < len(tbl.Cells[r]); c++ {
				cell := tbl.Cells[r][c]
				if cell.Covered {
					continue
				}
				rs := min(max(cell.RowSpan, 1), nRows-r)
				if r+rs > theadRows {
					cross = true
					break
				}
			}
		}
		if !cross {
			break
		}
		theadRows--
	}
	_, _ = bw.WriteString(`<div class="ofd-table-wrap"><table class="ofd-table">`)
	writeRow := func(r int, inHead bool) {
		_, _ = bw.WriteString(`<tr>`)
		for c := 0; c < nCols; c++ {
			if covered[r][c] {
				continue
			}
			var cell TableCell
			if r < len(tbl.Cells) && c < len(tbl.Cells[r]) {
				cell = tbl.Cells[r][c]
			}
			if cell.Covered {
				continue
			}
			rs := min(max(cell.RowSpan, 1), nRows-r)
			cs := min(max(cell.ColSpan, 1), nCols-c)
			for dr := range rs {
				for dc := range cs {
					if dr != 0 || dc != 0 {
						covered[r+dr][c+dc] = true
					}
				}
			}
			tag := "td"
			if inHead {
				tag = "th"
			}
			_ = bw.WriteByte('<')
			_, _ = bw.WriteString(tag)
			if rs > 1 {
				_, _ = bw.WriteString(` rowspan="`)
				_, _ = bw.WriteString(strconv.Itoa(rs))
				_ = bw.WriteByte('"')
			}
			if cs > 1 {
				_, _ = bw.WriteString(` colspan="`)
				_, _ = bw.WriteString(strconv.Itoa(cs))
				_ = bw.WriteByte('"')
			}
			var style strings.Builder
			if bg, ok := ooxParseRGBString(cell.Background); ok {
				style.WriteString("background-color:")
				style.WriteString(htmlFormatCSSColor(bg))
				style.WriteByte(';')
			}
			switch strings.ToLower(strings.TrimSpace(cell.Content.Layout.Align)) {
			case "center":
				style.WriteString("text-align:center;")
			case "right":
				style.WriteString("text-align:right;")
			case "justify":
				style.WriteString("text-align:justify;")
			}
			va := cell.VAlign
			if va == "" {
				va = tbl.Style.VAlign
			}
			switch va {
			case TableVAlignTop:
				style.WriteString("vertical-align:top;")
			case TableVAlignBottom:
				style.WriteString("vertical-align:bottom;")
			}
			if bt := htmlTableBorderCSS(cell.Borders.Top, tbl.Style.Border); bt != "" {
				style.WriteString("border-top:")
				style.WriteString(bt)
				style.WriteByte(';')
			}
			if br := htmlTableBorderCSS(cell.Borders.Right, tbl.Style.Border); br != "" {
				style.WriteString("border-right:")
				style.WriteString(br)
				style.WriteByte(';')
			}
			if bb := htmlTableBorderCSS(cell.Borders.Bottom, tbl.Style.Border); bb != "" {
				style.WriteString("border-bottom:")
				style.WriteString(bb)
				style.WriteByte(';')
			}
			if bl := htmlTableBorderCSS(cell.Borders.Left, tbl.Style.Border); bl != "" {
				style.WriteString("border-left:")
				style.WriteString(bl)
				style.WriteByte(';')
			}
			if style.Len() > 0 {
				_, _ = bw.WriteString(` style="`)
				_, _ = bw.WriteString(style.String())
				_ = bw.WriteByte('"')
			}
			_ = bw.WriteByte('>')
			cellBox := Box{
				X: tblOriginXMM + colOffsets[c],
				Y: tblOriginYMM + rowOffsets[r],
				W: colOffsets[c+cs] - colOffsets[c],
				H: rowOffsets[r+rs] - rowOffsets[r],
			}
			cellHref, cellTitle, cellDataPage := htmlMatchCellLink(cellBox, pageLinks, pageIndexByID, attachByID, attachLabel)
			hasRunText := false
			for _, run := range cell.Content.Runs {
				if run.Text != "" {
					hasRunText = true
					break
				}
			}
			hasContent := false
			if cellHref != "" && hasRunText {
				htmlWriteAnchorOpen(bw, cellHref, "", cellTitle, cellDataPage)
			}
			for _, run := range cell.Content.Runs {
				if run.Text == "" {
					continue
				}
				hasContent = true
				var rStyle strings.Builder
				if clr, ok := ooxParseRGBString(run.Format.Color); ok && !htmlIsNearBlackColor(clr) {
					rStyle.WriteString("color:")
					rStyle.WriteString(htmlFormatCSSColor(clr))
					rStyle.WriteByte(';')
				}
				if bg, ok := ooxParseRGBString(run.Format.Background); ok && !htmlIsNearWhiteColor(bg) {
					rStyle.WriteString("background-color:")
					rStyle.WriteString(htmlFormatCSSColor(bg))
					rStyle.WriteString(";padding:0 2px;")
				}
				if run.Format.Size > 0 {
					pt := run.Format.Size * ooxPtPerMM
					if finite(pt) && pt >= 4.0 && (bodySize <= 0 || math.Abs(pt-bodySize) >= 0.8) {
						rStyle.WriteString("font-size:")
						rStyle.WriteString(htmlFormatNonNegMM(pt))
						rStyle.WriteString("pt;")
					}
				}
				if run.Format.Font != "" && len(et.fontNames) > 0 {
					if fam := htmlSanitizeCSSFontFamily(et.fontNames[run.Format.Font]); fam != "" {
						rStyle.WriteString(`font-family:"`)
						rStyle.WriteString(htmlEscapeCSSString(fam))
						rStyle.WriteString(`",sans-serif;`)
					}
				}
				if rStyle.Len() > 0 {
					_, _ = bw.WriteString(`<span style="`)
					_, _ = bw.WriteString(html.EscapeString(rStyle.String()))
					_, _ = bw.WriteString(`">`)
				}
				if run.Format.Bold {
					_, _ = bw.WriteString("<strong>")
				}
				if run.Format.Italic {
					_, _ = bw.WriteString("<em>")
				}
				if run.Format.Underline {
					_, _ = bw.WriteString("<u>")
				}
				if run.Format.Strikeout {
					_, _ = bw.WriteString("<s>")
				}
				_, _ = bw.WriteString(strings.ReplaceAll(html.EscapeString(run.Text), "\n", "<br>"))
				if run.Format.Strikeout {
					_, _ = bw.WriteString("</s>")
				}
				if run.Format.Underline {
					_, _ = bw.WriteString("</u>")
				}
				if run.Format.Italic {
					_, _ = bw.WriteString("</em>")
				}
				if run.Format.Bold {
					_, _ = bw.WriteString("</strong>")
				}
				if rStyle.Len() > 0 {
					_, _ = bw.WriteString("</span>")
				}
			}
			if cellHref != "" && hasRunText {
				_, _ = bw.WriteString("</a>")
			}
			if imgs := et.cellImages[[2]int{r, c}]; len(imgs) > 0 {
				for _, im := range imgs {
					if len(im.data) == 0 {
						continue
					}
					hasContent = true
					mime := htmlImageMIMEByFormat(im.format)
					href, imgTitle, dataPage := htmlResolveExtractedLink(im.linkURI, im.linkDest, im.linkAttachment, pageIndexByID, attachByID, attachLabel)
					if href != "" {
						htmlWriteAnchorOpen(bw, href, "", imgTitle, dataPage)
					}
					_, _ = bw.WriteString(`<img class="ofd-cell-img" src="data:`)
					_, _ = bw.WriteString(mime)
					_, _ = bw.WriteString(`;base64,`)
					htmlWriteBase64Chunked(bw, im.data)
					_, _ = bw.WriteString(`" alt="">`)
					if href != "" {
						_, _ = bw.WriteString(`</a>`)
					}
				}
			}
			if !hasContent {
				_, _ = bw.WriteString("&nbsp;")
			}
			_, _ = bw.WriteString(`</`)
			_, _ = bw.WriteString(tag)
			_ = bw.WriteByte('>')
		}
		_, _ = bw.WriteString(`</tr>`)
	}
	if theadRows > 0 {
		_, _ = bw.WriteString(`<thead>`)
		for r := 0; r < theadRows; r++ {
			writeRow(r, true)
		}
		_, _ = bw.WriteString(`</thead>`)
	}
	if theadRows < nRows {
		_, _ = bw.WriteString(`<tbody>`)
		for r := theadRows; r < nRows; r++ {
			writeRow(r, tbl.Rows[r].Header)
		}
		_, _ = bw.WriteString(`</tbody>`)
	}
	_, _ = bw.WriteString(`</table></div>`)
}

// htmlResolveExtractedLink 将提取图元上的页内跳转、附件链接与外部URI统一解析为安全HTML链接属性
// 入参: linkURI 外部URI, dest 页内跳转目标, attachment 附件标识, pageIndexByID 页面ID索引表, attachByID 附件映射, attachLabel 附件提示标签
// 返回: string 安全链接地址, string 悬浮提示, int 目标零基页索引（非页内跳转返回-1）
func htmlResolveExtractedLink(linkURI string, dest *Dest, attachment string, pageIndexByID map[string]int, attachByID map[string]htmlAttachmentItem, attachLabel string) (string, string, int) {
	if dest != nil && dest.PageID != "" && len(pageIndexByID) > 0 {
		if idx, ok := pageIndexByID[editorResourceID(dest.PageID)]; ok {
			return "#page-" + strconv.Itoa(idx+1), "", idx
		}
	}
	if len(attachByID) > 0 && strings.TrimSpace(attachment) != "" {
		prefix := strings.TrimSpace(attachLabel)
		if prefix == "" {
			prefix = "附件"
		}
		if att, ok := attachByID[attachment]; ok {
			return "#" + att.safeID, prefix + ": " + att.name, -1
		}
		if att, ok := attachByID[editorResourceID(attachment)]; ok {
			return "#" + att.safeID, prefix + ": " + att.name, -1
		}
	}
	if safe := sanitizeLinkURI(linkURI, true); safe != "" {
		return safe, "", -1
	}
	return "", "", -1
}

// htmlInferParagraphBaseFont 按字符权重推断段落或行内片段集合的主流基础字体族名称
// 入参: runs 行内富文本片段切片
// 返回: string 归一化基础字体族名称，无显式字体时返回空串
func htmlInferParagraphBaseFont(runs []htmlFlowRunItem) string {
	counts := make(map[string]int)
	bestFam := ""
	bestCnt := 0
	for _, r := range runs {
		if r.item.inlineMath != nil {
			continue
		}
		fam := htmlSanitizeCSSFontFamily(r.item.fontFamily)
		if fam == "" {
			continue
		}
		n := utf8.RuneCountInString(strings.TrimSpace(r.item.text))
		if n <= 0 {
			continue
		}
		key := strings.ToLower(fam)
		counts[key] += n
		if counts[key] > bestCnt {
			bestCnt = counts[key]
			bestFam = fam
		}
	}
	return bestFam
}

// htmlInferDocBaseFont 按字符权重统计整份流式文档的主流正文字体族名称
// 入参: extracted 提取出的页面切片
// 返回: string 文档主流字体族名称
func htmlInferDocBaseFont(extracted []*ooxExtractedPage) string {
	counts := make(map[string]int)
	bestFam := ""
	bestCnt := 0
	for _, ep := range extracted {
		if ep == nil {
			continue
		}
		for _, it := range ep.texts {
			if it.inlineMath != nil {
				continue
			}
			fam := htmlSanitizeCSSFontFamily(it.fontFamily)
			if fam == "" {
				continue
			}
			n := utf8.RuneCountInString(strings.TrimSpace(it.text))
			if n <= 0 {
				continue
			}
			key := strings.ToLower(fam)
			counts[key] += n
			if counts[key] > bestCnt {
				bestCnt = counts[key]
				bestFam = fam
			}
		}
	}
	return bestFam
}

// htmlWriteFlowInlineRuns 将富文本片段、颜色字号字体底纹、上下标、内联公式与页内/附件/外部超链接序列化为HTML5内联节点
// 入参: bw 输出缓冲写入器, runs 增强行内片段切片, stripPrefix 需剥离的列表前缀, bodySize 正文字号pt, baseFont 段落基础字体族, isHeading 是否为标题行, pageIndexByID 页面ID索引表, attachByID 附件映射, attachLabel 附件提示标签
func htmlWriteFlowInlineRuns(bw *bufio.Writer, runs []htmlFlowRunItem, stripPrefix string, bodySize float64, baseFont string, isHeading bool, pageIndexByID map[string]int, attachByID map[string]htmlAttachmentItem, attachLabel string) {
	remStrip := stripPrefix
	for _, r := range runs {
		it := r.item
		if it.inlineMath != nil && strings.TrimSpace(it.inlineMath.expr) != "" {
			if r.spaceBefore {
				_ = bw.WriteByte(' ')
			}
			_, _ = bw.WriteString(`<span class="ofd-math">`)
			_, _ = bw.WriteString(html.EscapeString(it.inlineMath.expr))
			_, _ = bw.WriteString(`</span>`)
			continue
		}
		txt := it.text
		if remStrip != "" {
			trimmed := strings.TrimLeftFunc(txt, unicode.IsSpace)
			want := strings.TrimSpace(remStrip)
			if strings.HasPrefix(trimmed, remStrip) {
				txt = strings.TrimLeftFunc(strings.TrimPrefix(trimmed, remStrip), unicode.IsSpace)
				remStrip = ""
			} else if want != "" && strings.HasPrefix(trimmed, want) {
				txt = strings.TrimLeftFunc(strings.TrimPrefix(trimmed, want), unicode.IsSpace)
				remStrip = ""
			} else if strings.HasPrefix(remStrip, trimmed) && trimmed != "" {
				remStrip = strings.TrimPrefix(remStrip, trimmed)
				continue
			} else if want != "" && strings.HasPrefix(want, trimmed) && trimmed != "" {
				remStrip = strings.TrimPrefix(want, trimmed)
				continue
			} else {
				remStrip = ""
			}
		}
		if txt == "" {
			continue
		}
		if r.spaceBefore {
			_ = bw.WriteByte(' ')
		}
		href, linkTitle, dataPage := htmlResolveExtractedLink(it.linkURI, it.linkDest, it.linkAttachment, pageIndexByID, attachByID, attachLabel)
		if href != "" {
			htmlWriteAnchorOpen(bw, href, "", linkTitle, dataPage)
		}
		var style strings.Builder
		if !htmlIsNearBlackColor(it.color) && it.color.A > 0.01 {
			style.WriteString("color:")
			style.WriteString(htmlFormatCSSColor(it.color))
			style.WriteByte(';')
		}
		if r.bg != nil && !htmlIsNearWhiteColor(*r.bg) {
			style.WriteString("background-color:")
			style.WriteString(htmlFormatCSSColor(*r.bg))
			style.WriteString(";padding:0 2px;border-radius:2px;")
		}
		if !isHeading && !r.sup && !r.sub && it.fontSize > 0 && bodySize > 0 && math.Abs(it.fontSize-bodySize) >= 0.8 {
			style.WriteString("font-size:")
			style.WriteString(htmlFormatNonNegMM(it.fontSize))
			style.WriteString("pt;")
		}
		if fam := htmlSanitizeCSSFontFamily(it.fontFamily); fam != "" && !strings.EqualFold(fam, baseFont) {
			style.WriteString(`font-family:"`)
			style.WriteString(htmlEscapeCSSString(fam))
			style.WriteString(`",sans-serif;`)
		}
		if style.Len() > 0 {
			_, _ = bw.WriteString(`<span style="`)
			_, _ = bw.WriteString(html.EscapeString(style.String()))
			_, _ = bw.WriteString(`">`)
		}
		if r.sup {
			_, _ = bw.WriteString("<sup>")
		} else if r.sub {
			_, _ = bw.WriteString("<sub>")
		}
		if it.bold {
			_, _ = bw.WriteString("<strong>")
		}
		if it.italic {
			_, _ = bw.WriteString("<em>")
		}
		if it.underline {
			_, _ = bw.WriteString("<u>")
		}
		if it.strikeout {
			_, _ = bw.WriteString("<s>")
		}
		_, _ = bw.WriteString(html.EscapeString(txt))
		if it.strikeout {
			_, _ = bw.WriteString("</s>")
		}
		if it.underline {
			_, _ = bw.WriteString("</u>")
		}
		if it.italic {
			_, _ = bw.WriteString("</em>")
		}
		if it.bold {
			_, _ = bw.WriteString("</strong>")
		}
		if r.sup {
			_, _ = bw.WriteString("</sup>")
		} else if r.sub {
			_, _ = bw.WriteString("</sub>")
		}
		if style.Len() > 0 {
			_, _ = bw.WriteString("</span>")
		}
		if href != "" {
			_, _ = bw.WriteString("</a>")
		}
	}
}

// htmlImageMIMEByFormat 将图像格式标识归一化为标准Data URI MIME类型
// 入参: format 图像格式名
// 返回: string MIME类型
func htmlImageMIMEByFormat(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "jpg", "jpeg":
		return "image/jpeg"
	case "gif":
		return "image/gif"
	case "webp":
		return "image/webp"
	case "svg":
		return "image/svg+xml"
	case "bmp":
		return "image/bmp"
	default:
		return "image/png"
	}
}

// htmlWriteFlowDocumentHead 写出流式语义HTML5的按需精简样式表、左侧可折叠轻目录与洁净无界文档外壳
// 入参: bw 输出缓冲写入器, title 文档标题, lang 文档语言标识, docBaseFont 文档主流基础字体族, flags 按需CSS标记集, outlines 目录节点列表
func htmlWriteFlowDocumentHead(bw *bufio.Writer, title, lang, docBaseFont string, flags htmlFlowCSSFlags, outlines []htmlOutlineNode) {
	l10n := htmlStringsForLang(lang)
	if strings.TrimSpace(title) == "" {
		title = l10n.docTitle
	}
	htmlWriteHeadStart(bw, title, lang, flags.embed)
	_, _ = bw.WriteString(`:root{--bg:#ffffff;--surface:#ffffff;--ink:#18181b;--body:#374151;--muted:#6b7280;--border:#eceef2;--soft:#f8f9fb;--note-bg:#faf9f6;--note-bd:#d6ccb8;--glass:rgba(255,255,255,.88);--hover:rgba(15,23,42,.045);--doc-pad:18px 28px 36px}`)
	_, _ = bw.WriteString(`html[data-theme="dark"]{--bg:#131418;--surface:#181a1f;--ink:#f4f4f5;--body:#d1d5db;--muted:#9ca3af;--border:#252832;--soft:#1a1d24;--note-bg:#1b1a17;--note-bd:#5c5340;--glass:rgba(24,26,31,.9);--hover:rgba(255,255,255,.08)}`)
	_, _ = bw.WriteString(`*{box-sizing:border-box}html,body{margin:0;padding:0;min-height:100%;background:var(--bg);color:var(--body);font-family:-apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif;font-size:15.5px;line-height:1.78;-webkit-font-smoothing:antialiased}`)
	showOutline := flags.hasOutline && len(outlines) > 0
	if showOutline {
		htmlWriteOutlineCSS(bw, false)
	}
	_, _ = bw.WriteString(`.ofd-flow-wrap{flex:1;min-width:0;padding:var(--doc-pad)}.ofd-flow{max-width:1060px;margin:0 auto;padding:0}html[data-embed="1"] .ofd-flow-wrap{padding:12px 18px 24px}`)
	if docBaseFont != "" {
		_, _ = bw.WriteString(`.ofd-flow{font-family:"`)
		_, _ = bw.WriteString(htmlEscapeCSSString(docBaseFont))
		_, _ = bw.WriteString(`",-apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif}`)
	}
	_, _ = bw.WriteString(`.ofd-flow h1,.ofd-flow h2,.ofd-flow h3,.ofd-flow h4,.ofd-flow h5,.ofd-flow h6{color:var(--ink);line-height:1.35;margin:1.5em 0 .6em}.ofd-flow h1{font-size:1.78em;font-weight:700;margin-top:0;letter-spacing:-.015em}.ofd-flow h2{font-size:1.25em;font-weight:650}.ofd-flow h3{font-size:1.1em;font-weight:600}`)
	_, _ = bw.WriteString(`.ofd-flow p{margin:.65em 0;text-align:left;word-break:break-word}.ofd-flow a{color:var(--ink);text-decoration-color:var(--border);text-underline-offset:3px}.ofd-flow a:hover{text-decoration-color:var(--ink)}`)
	if flags.hasList {
		_, _ = bw.WriteString(`.ofd-flow ul,.ofd-flow ol{margin:.5em 0 .9em 1.4em;padding:0}.ofd-flow li{margin:.25em 0}.ofd-flow li>ul,.ofd-flow li>ol{margin:.25em 0 .25em 1.35em}`)
	}
	if flags.hasTable {
		_, _ = bw.WriteString(`.ofd-table-wrap{overflow-x:auto;margin:1.1em 0;border:1px solid var(--border);border-radius:6px}.ofd-table{width:100%;border-collapse:collapse;font-size:14px}.ofd-table th,.ofd-table td{border-bottom:1px solid var(--border);border-right:1px solid var(--border);padding:8px 12px;vertical-align:middle;font-variant-numeric:tabular-nums}.ofd-table th:last-child,.ofd-table td:last-child{border-right:none}.ofd-table tbody tr:last-child td{border-bottom:none}.ofd-table th{background:var(--soft);color:var(--ink);font-weight:600;font-size:13px}.ofd-cell-img{max-width:100%;height:auto;display:block;margin:4px auto}`)
	}
	if flags.hasFig {
		_, _ = bw.WriteString(`.ofd-fig{margin:1.1em 0;text-align:center}.ofd-fig img{max-width:100%;height:auto}`)
	}
	if flags.hasVector {
		_, _ = bw.WriteString(`.ofd-vec{margin:.9em 0;text-align:center;overflow-x:auto}.ofd-vec-svg{max-width:100%;height:auto;display:block;margin:0 auto}`)
	}
	if flags.hasMath {
		_, _ = bw.WriteString(`.ofd-math{font-family:"Cambria Math","Times New Roman",serif;font-style:italic;background:var(--soft);padding:0 4px;border-radius:3px}.ofd-math-block{position:relative;margin:1.1em 0;padding:12px 14px;background:var(--soft);border-radius:6px;text-align:center;color:var(--ink);font-family:"Cambria Math","Times New Roman",serif;overflow-x:auto}.ofd-math-svg{max-width:100%;height:auto;display:block;margin:0 auto}.ofd-sr-only{position:absolute;width:1px;height:1px;padding:0;margin:-1px;overflow:hidden;clip:rect(0,0,0,0);white-space:nowrap;border:0}`)
	}
	if flags.hasHeader {
		_, _ = bw.WriteString(`.ofd-hdr{margin:0 0 16px;padding:4px 0;border-bottom:1px solid var(--border);color:var(--muted);font-size:12px}`)
	}
	if flags.hasFooter {
		_, _ = bw.WriteString(`.ofd-ftr{margin:20px 0 4px;padding-top:8px;border-top:1px solid var(--border);color:var(--muted);font-size:12px}`)
	}
	if flags.hasNote {
		_, _ = bw.WriteString(`.ofd-note{margin:1.1em 0;padding:11px 15px;background:var(--note-bg);border-left:2.5px solid var(--note-bd);border-radius:0 6px 6px 0;font-size:14px;color:var(--ink)}`)
	}
	if flags.hasAttach {
		_, _ = bw.WriteString(`.ofd-attach{margin:20px 0 0;padding-top:12px;border-top:1px solid var(--border)}.ofd-attach-head{font-size:13px;color:var(--muted);margin:0 0 8px}.ofd-attach-list{list-style:none;margin:0;padding:0;display:flex;flex-direction:column;gap:6px}.ofd-attach-list li{display:flex;align-items:center;gap:10px;font-size:13.5px}.ofd-attach-link{color:var(--ink);text-decoration:none;border-bottom:1px solid var(--border)}.ofd-attach-link:hover{border-bottom-color:var(--ink)}.ofd-attach-meta{color:var(--muted);font-size:12px}`)
	}
	_, _ = bw.WriteString(`.ofd-page-anchor{height:0;overflow:hidden}`)
	if showOutline {
		_, _ = bw.WriteString(`@media(max-width:1040px){.ofd-flow-wrap{padding:14px 16px 32px}}`)
		_, _ = bw.WriteString(`@media print{html,body{background:#fff}.ofd-side,.ofd-backdrop,.ofd-toggle{display:none!important}.ofd-shell{display:block}.ofd-flow-wrap{padding:0}.ofd-flow{max-width:none;padding:0}}`)
	} else {
		_, _ = bw.WriteString(`@media(max-width:768px){.ofd-flow-wrap{padding:12px 14px 24px}}@media print{html,body{background:#fff}.ofd-flow-wrap{padding:0}.ofd-flow{max-width:none;padding:0}}`)
	}
	_, _ = bw.WriteString(`</style></head><body>`)
	if showOutline {
		htmlWriteOutlineSidebar(bw, outlines, false, l10n)
	}
	_, _ = bw.WriteString(`<main class="ofd-flow-wrap"><article class="ofd-flow">`)
}

// htmlWriteFlowDocumentTail 写出流式语义HTML5的按需目录折叠脚本与文档闭合标签
// 入参: bw 输出缓冲写入器, hasOutline 是否启用目录侧栏
func htmlWriteFlowDocumentTail(bw *bufio.Writer, hasOutline bool) {
	_, _ = bw.WriteString(`</article></main>`)
	if hasOutline {
		_, _ = bw.WriteString(`</div>`)
		htmlWriteOutlineToggleScript(bw, false, 0)
	}
	_, _ = bw.WriteString(`</body></html>`)
}

// resolveLevel 综合语义列表层级、缩进阶梯与编号前缀特征确定零基嵌套深度
// 入参: spec 列表规格, indent 左缩进pt, semLevel PDF/OFD语义深度, fontSize 字号pt
// 返回: int 零基列表嵌套层级(0..5)
func (l *htmlFlowListWriter) resolveLevel(spec ooxListSpec, indent float64, semLevel int, fontSize float64) int {
	if semLevel >= 1 {
		return min(semLevel-1, 5)
	}
	stepTol := max(fontSize*0.85, 8.0)
	lvl := 0
	if len(l.indents) == 0 {
		l.indents = []float64{indent}
		lvl = 0
	} else {
		matched := -1
		for idx, base := range l.indents {
			if math.Abs(indent-base) <= stepTol {
				matched = idx
				break
			}
		}
		if matched >= 0 {
			lvl = matched
			l.indents = l.indents[:matched+1]
		} else if indent > l.indents[len(l.indents)-1]+stepTol {
			l.indents = append(l.indents, indent)
			lvl = min(len(l.indents)-1, 5)
		} else {
			for len(l.indents) > 1 && indent < l.indents[len(l.indents)-1]-stepTol {
				l.indents = l.indents[:len(l.indents)-1]
			}
			lvl = min(len(l.indents)-1, 5)
		}
	}
	if spec.levelHint > lvl && (indent > l.indents[0]+stepTol*0.6 || spec.multiSegment) {
		lvl = min(spec.levelHint, 5)
	}
	return lvl
}

// openItem 按目标嵌套层级与列表标签自动维护合法的HTML5多级嵌套<ul>/<ol>结构并开启新<li>
// 入参: level 零基嵌套层级, tag 目标列表标签("ul"或"ol")
func (l *htmlFlowListWriter) openItem(level int, tag string) {
	if level < 0 {
		level = 0
	}
	targetDepth := level + 1
	for len(l.stack) > targetDepth {
		top := &l.stack[len(l.stack)-1]
		if top.openItem {
			_, _ = l.bw.WriteString(`</li>`)
		}
		_, _ = l.bw.WriteString(`</`)
		_, _ = l.bw.WriteString(top.tag)
		_ = l.bw.WriteByte('>')
		l.stack = l.stack[:len(l.stack)-1]
	}
	if len(l.stack) == targetDepth {
		top := &l.stack[len(l.stack)-1]
		if top.tag != tag {
			if top.openItem {
				_, _ = l.bw.WriteString(`</li>`)
			}
			_, _ = l.bw.WriteString(`</`)
			_, _ = l.bw.WriteString(top.tag)
			_ = l.bw.WriteByte('>')
			l.stack = l.stack[:len(l.stack)-1]
		} else if top.openItem {
			_, _ = l.bw.WriteString(`</li>`)
			top.openItem = false
		}
	}
	for len(l.stack) < targetDepth {
		if len(l.stack) > 0 {
			parent := &l.stack[len(l.stack)-1]
			if !parent.openItem {
				_, _ = l.bw.WriteString(`<li>`)
				parent.openItem = true
			}
		}
		_ = l.bw.WriteByte('<')
		_, _ = l.bw.WriteString(tag)
		_ = l.bw.WriteByte('>')
		l.stack = append(l.stack, htmlFlowListFrame{tag: tag})
	}
	_, _ = l.bw.WriteString(`<li>`)
	l.stack[len(l.stack)-1].openItem = true
}

// close 依次闭合当前全部嵌套层级的列表项与列表标签并重置缩进状态
func (l *htmlFlowListWriter) close() {
	for i := len(l.stack) - 1; i >= 0; i-- {
		if l.stack[i].openItem {
			_, _ = l.bw.WriteString(`</li>`)
		}
		_, _ = l.bw.WriteString(`</`)
		_, _ = l.bw.WriteString(l.stack[i].tag)
		_ = l.bw.WriteByte('>')
	}
	l.stack = l.stack[:0]
	l.indents = l.indents[:0]
}

// HTML 返回渲染器当前配置的HTML导出选项副本
// 返回: HTMLOptions HTML导出选项
func (r *Renderer) HTML() HTMLOptions {
	if r == nil {
		return HTMLOptions{}
	}
	return cloneHTMLOptions(r.htmlOptions)
}

// SetHTML 设置渲染器的HTML导出模式与交互选项
// 入参: options HTML导出选项
func (r *Renderer) SetHTML(options HTMLOptions) {
	if r != nil {
		r.htmlOptions = cloneHTMLOptions(options)
	}
}

// RenderToHTML 将单个页面渲染为独立自包含HTML5文档
// 入参: page 页面内容, writer 输出流
// 返回: error 渲染或写入错误
func (r *Renderer) RenderToHTML(page *PageContent, writer io.Writer) error {
	return r.RenderToHTMLContext(context.Background(), page, writer)
}

// RenderToHTMLContext 按取消上下文将单个页面渲染为独立自包含HTML5文档
// 入参: ctx 取消上下文，nil使用后台上下文, page 页面内容, writer 输出流
// 返回: error 渲染、写入或取消错误
func (r *Renderer) RenderToHTMLContext(ctx context.Context, page *PageContent, writer io.Writer) error {
	if r == nil {
		return fmt.Errorf("renderer is nil")
	}
	if writer == nil {
		return fmt.Errorf("missing output writer")
	}
	if page == nil {
		return fmt.Errorf("page is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	box, err := r.PageBoxContext(ctx, page)
	if err != nil {
		return err
	}
	pages := []RenderDocumentPage{{Content: page, Box: box}}
	return r.renderHTMLPagesContext(ctx, pages, writer)
}

// RenderToMultiPageHTML 将文档所选页面导出为单文件多页HTML5文档
// 入参: writer 输出流, pageIndices 零基页面索引，省略则全部，按原页序去重
// 返回: error 导出错误
func (r *Renderer) RenderToMultiPageHTML(writer io.Writer, pageIndices ...int) error {
	return r.RenderToMultiPageHTMLContext(context.Background(), writer, pageIndices...)
}

// RenderToMultiPageHTMLContext 按取消上下文将文档所选页面导出为单文件多页HTML5文档
// 入参: ctx 取消上下文，nil使用后台上下文, writer 输出流, pageIndices 零基页面索引，省略则全部，按原页序去重
// 返回: error 导出或取消错误
func (r *Renderer) RenderToMultiPageHTMLContext(ctx context.Context, writer io.Writer, pageIndices ...int) error {
	if r == nil {
		return fmt.Errorf("renderer is nil")
	}
	if writer == nil {
		return fmt.Errorf("missing output writer")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	pages, err := r.collectExportPages(ctx, pageIndices)
	if err != nil {
		return err
	}
	return r.renderHTMLPagesContext(ctx, pages, writer)
}

// renderHTMLPagesContext 按当前HTMLOptions模式分流输出固定版式、流式语义或幻灯片交互单文件HTML5
// 入参: ctx 取消上下文, pages 待导出页面列表, writer 输出流
// 返回: error 渲染或写入错误
func (r *Renderer) renderHTMLPagesContext(ctx context.Context, pages []RenderDocumentPage, writer io.Writer) error {
	if len(pages) == 0 {
		return fmt.Errorf("no pages found")
	}
	if err := r.compression.Validate(); err != nil {
		return err
	}
	if err := r.compatibility.Validate(); err != nil {
		return err
	}
	ctx = r.runtime().context(ctx)
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	mode := r.htmlOptions.Mode
	if mode == HTMLModeAuto {
		mode = HTMLModeFixed
	}
	if mode == HTMLModeFlow {
		return r.renderFlowHTMLPagesContext(ctx, pages, writer)
	}
	return r.renderFixedOrSlidesHTMLPagesContext(ctx, pages, writer, mode == HTMLModeSlides)
}

// renderFixedOrSlidesHTMLPagesContext 基于单遍高精度SVG渲染与有界多核流水线生成固定版式或幻灯片交互单文件HTML5
// 入参: ctx 取消上下文, pages 待导出页面列表, writer 输出流, slidesMode 是否启用幻灯片翻页交互外壳
// 返回: error 渲染或写入错误
func (r *Renderer) renderFixedOrSlidesHTMLPagesContext(ctx context.Context, pages []RenderDocumentPage, writer io.Writer, slidesMode bool) error {
	if err := r.exportProgress(0, len(pages)); err != nil {
		return err
	}
	lang := htmlEffectiveLang(r.htmlOptions)
	l10n := htmlStringsForLang(lang)
	pageIndexByID := htmlBuildPageIndexByID(pages)
	attachments, attachByID := htmlCollectAttachments(ctx, r.reader)
	destAnchors := make(map[int][]htmlDestAnchor)
	anchorSeen := make(map[string]bool)
	knownRes := make(map[string]bool)
	imageAssets := make(map[string]*htmlSharedImageAsset)
	var imageList []*htmlSharedImageAsset
	fontSeen := make(map[htmlFontDedupKey]bool)
	var fontList []SVGFont
	sizeReg := make(map[string]string)
	var pageSizes []htmlPageSizeDef
	rendered := make([]htmlRenderedSVGPage, 0, len(pages))
	hasAnyNotes := false
	renderCtx := ctx
	if len(pages) > 1 {
		renderCtx = withBatchVectorExport(ctx)
	}
	isDefaultSVG := rendererUsesDefaultBackends(r.backends)
	renderOnePage := func(runCtx context.Context, worker *Renderer, i int, pg RenderDocumentPage, known map[string]bool, svgBuf *bytes.Buffer) htmlPageWorkResult {
		if err := runCtx.Err(); err != nil {
			return htmlPageWorkResult{err: err}
		}
		content, err := pg.ReadContent(runCtx, worker.reader)
		if err != nil {
			return htmlPageWorkResult{err: fmt.Errorf("failed to read page %d: %w", i+1, err)}
		}
		box := pg.Box
		if box.W <= 0 || box.H <= 0 {
			if b, bErr := worker.PageBoxContext(runCtx, content); bErr == nil {
				box = b
			}
		}
		wMM := max(box.W, 1.0)
		hMM := max(box.H, 1.0)
		svgBuf.Reset()
		var pageText *PageText
		var links []PageLink
		hasSinglePassText := false
		hasSinglePassLinks := false
		pageCtx := runCtx
		prevOnText := worker.OnPageText
		if isDefaultSVG {
			worker.OnPageText = func(_ *PageContent, pt *PageText) {
				pageText = pt
				hasSinglePassText = true
			}
			pageCtx = context.WithValue(runCtx, svgPreviewConfigKey{}, svgPreviewConfig{
				knownResource: func(name string) bool {
					return known != nil && known[name]
				},
				readOnlyResources: true,
				omitMetadata:      true,
				onPageLinks: func(lks []PageLink) {
					links = lks
					hasSinglePassLinks = true
				},
			})
		}
		res, err := worker.RenderPreviewContext(pageCtx, content, svgBuf, PreviewOptions{
			KnownResources:    known,
			ReadOnlyResources: true,
			IDPrefix:          "p" + strconv.Itoa(i) + "_",
			OmitMetadata:      true,
		})
		if isDefaultSVG {
			worker.OnPageText = prevOnText
		}
		if err != nil {
			return htmlPageWorkResult{err: fmt.Errorf("failed to render page %d to SVG: %w", i+1, err)}
		}
		out := htmlPageWorkResult{
			box:    box,
			wMM:    wMM,
			hMM:    hMM,
			svgRaw: svgBuf.String(),
			res:    res,
		}
		if !res.TrustedSVG {
			svgBuf.Reset()
			rasterRes, rErr := worker.RenderPreviewContext(runCtx, content, svgBuf, PreviewOptions{
				Raster:            true,
				KnownResources:    known,
				ReadOnlyResources: true,
				IDPrefix:          "p" + strconv.Itoa(i) + "_",
				OmitMetadata:      true,
			})
			if rErr != nil {
				if runCtx.Err() != nil {
					return htmlPageWorkResult{err: runCtx.Err()}
				}
			} else {
				out.rasterUsed = true
				out.rasterRes = rasterRes
				out.rasterRaw = svgBuf.String()
			}
		}
		if !hasSinglePassText {
			if pt, tErr := worker.PageTextContext(runCtx, content); tErr == nil {
				pageText = pt
			}
		}
		if !hasSinglePassLinks {
			if lks, lErr := worker.PageLinksContext(runCtx, content); lErr == nil {
				links = lks
			}
		}
		out.pageText = pageText
		out.links = links
		if worker.htmlOptions.IncludeNotes && worker.reader != nil {
			pageID := editorResourceID(pg.Source.ID)
			if pageID == "" && content != nil {
				pageID = editorResourceID(content.ID)
			}
			if pageID != "" {
				out.notes = ooxCollectOFDPageComments(runCtx, worker.reader, pageID, box)
			}
		}
		return out
	}
	consumePage := func(i int, item htmlPageWorkResult) error {
		if item.err != nil {
			return item.err
		}
		var svgHTML string
		if item.res.TrustedSVG {
			for _, f := range item.res.Fonts {
				fk := htmlFontKey(f)
				if f.Name != "" && len(f.Data) > 0 && !fontSeen[fk] {
					fontSeen[fk] = true
					fontList = append(fontList, SVGFont{Name: f.Name, Weight: f.Weight, Style: f.Style, Data: bytes.Clone(f.Data)})
				}
			}
			for _, im := range item.res.Images {
				if im.Name != "" && len(im.Data) > 0 {
					knownRes[im.Name] = true
					htmlRegisterSharedImage(im, imageAssets, &imageList)
				}
			}
			svgHTML = htmlFinalizePageSVG(item.svgRaw, true, imageAssets, item.box, item.pageText, item.links, pageIndexByID, attachByID, destAnchors, anchorSeen, l10n.attachLabel)
		} else {
			inlineUntrusted := func() []byte {
				untrustedAssets := make(map[string]*htmlSharedImageAsset, len(imageAssets)+len(item.res.Images))
				for k, v := range imageAssets {
					untrustedAssets[k] = v
				}
				for _, im := range item.res.Images {
					if im.Name != "" && len(im.Data) > 0 {
						mime := htmlSanitizeImageMIME(im.MIME)
						untrustedAssets[im.Name] = &htmlSharedImageAsset{
							dataURI: "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(im.Data),
						}
					}
				}
				if len(untrustedAssets) == 0 {
					return []byte(item.svgRaw)
				}
				return []byte(htmlInlineSVGExternalImages(item.svgRaw, untrustedAssets))
			}
			if item.rasterUsed && item.rasterRes.TrustedSVG {
				for _, im := range item.rasterRes.Images {
					if im.Name != "" && len(im.Data) > 0 {
						knownRes[im.Name] = true
						htmlRegisterSharedImage(im, imageAssets, &imageList)
					}
				}
				svgHTML = htmlFinalizePageSVG(item.rasterRaw, true, imageAssets, item.box, item.pageText, item.links, pageIndexByID, attachByID, destAnchors, anchorSeen, l10n.attachLabel)
			} else {
				wrapped := htmlWrapUntrustedSVGAsImage(inlineUntrusted(), item.wMM, item.hMM)
				svgHTML = htmlFinalizePageSVG(wrapped, false, nil, item.box, item.pageText, item.links, pageIndexByID, attachByID, destAnchors, anchorSeen, l10n.attachLabel)
			}
		}
		if len(item.notes) > 0 {
			hasAnyNotes = true
		}
		sizeClass := htmlAllocPageSizeMM(item.wMM, item.hMM, sizeReg, &pageSizes)
		rendered = append(rendered, htmlRenderedSVGPage{
			originXMM: item.box.X,
			originYMM: item.box.Y,
			widthMM:   item.wMM,
			heightMM:  item.hMM,
			sizeClass: sizeClass,
			svgHTML:   svgHTML,
			title:     fmt.Sprintf("第%d页", i+1),
			notes:     item.notes,
		})
		return r.exportProgress(i+1, len(pages))
	}
	totalWorkers := max(1, conversionWorkers(ctx))
	canParallel := len(pages) > 1 && totalWorkers > 1 && r.OnPageText == nil && r.reader != nil && isDefaultSVG
	var forked []*Renderer
	if canParallel {
		pageWorkers := min(len(pages), totalWorkers)
		forked = make([]*Renderer, 0, pageWorkers)
		defer func() {
			for _, w := range forked {
				_ = w.Close()
			}
		}()
		for range pageWorkers {
			w, fErr := r.Fork(ctx)
			if fErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				break
			}
			forked = append(forked, w)
		}
	}
	if len(forked) <= 1 {
		var svgBuf bytes.Buffer
		for i, pg := range pages {
			if err := consumePage(i, renderOnePage(renderCtx, r, i, pg, knownRes, &svgBuf)); err != nil {
				return err
			}
		}
	} else {
		window := min(len(pages), min(len(forked)*2, 8))
		runCtx, cancelRun := context.WithCancel(renderCtx)
		defer cancelRun()
		jobs := make(chan int, window)
		slots := make([]chan htmlPageWorkResult, window)
		for k := range window {
			slots[k] = make(chan htmlPageWorkResult, 1)
		}
		var wg sync.WaitGroup
		activeWorkers := min(len(forked), window)
		for wi := range activeWorkers {
			worker := forked[wi]
			wg.Add(1)
			go func() {
				defer wg.Done()
				var svgBuf bytes.Buffer
				svgBuf.Grow(64 << 10)
				for idx := range jobs {
					if runCtx.Err() != nil {
						slots[idx%window] <- htmlPageWorkResult{err: runCtx.Err()}
						continue
					}
					slots[idx%window] <- renderOnePage(runCtx, worker, idx, pages[idx], nil, &svgBuf)
					if svgBuf.Cap() > 2<<20 {
						svgBuf = bytes.Buffer{}
					}
				}
			}()
		}
		nextSend := 0
		for nextSend < window {
			jobs <- nextSend
			nextSend++
		}
		var closeJobsOnce sync.Once
		closeJobs := func() {
			closeJobsOnce.Do(func() { close(jobs) })
		}
		var loopErr error
		for i := range len(pages) {
			item := <-slots[i%window]
			if item.err != nil {
				loopErr = item.err
				cancelRun()
				closeJobs()
				for k := i + 1; k < nextSend; k++ {
					<-slots[k%window]
				}
				break
			}
			if nextSend < len(pages) {
				jobs <- nextSend
				nextSend++
			}
			if err := consumePage(i, item); err != nil {
				loopErr = err
				cancelRun()
				closeJobs()
				for k := i + 1; k < nextSend; k++ {
					<-slots[k%window]
				}
				break
			}
		}
		closeJobs()
		wg.Wait()
		if loopErr != nil {
			return loopErr
		}
	}
	fallbackTitle := l10n.docTitle
	if slidesMode {
		fallbackTitle = l10n.presTitle
	}
	title := strings.TrimSpace(r.htmlOptions.Title)
	if title == "" {
		title = htmlDocumentTitle(r.reader, fallbackTitle)
	}
	realOutlines := htmlCollectOFDOutlinesWithExtras(r.reader, pages, attachByID, destAnchors, anchorSeen)
	for i := range rendered {
		if ancs := destAnchors[i]; len(ancs) > 0 {
			rendered[i].anchors = ancs
		}
		rendered[i].title = fmt.Sprintf(l10n.pageFmt, i+1)
	}
	pageTitles := make([]string, len(rendered))
	for i, rp := range rendered {
		pageTitles[i] = rp.title
	}
	hasOutline, outlines := htmlResolveOutlines(r.htmlOptions, realOutlines, len(rendered), pageTitles)
	interactive := htmlInteractiveAnimationsValue(r.htmlOptions)
	hasAttach := len(attachments) > 0
	hasDestAnchors := len(destAnchors) > 0
	bw := bufio.NewWriterSize(writer, 64<<10)
	htmlWriteHeadStart(bw, title, lang, r.htmlOptions.Embed)
	htmlWriteFontFaceCSS(bw, fontList)
	for _, ps := range pageSizes {
		_, _ = bw.WriteString(`@page `)
		_, _ = bw.WriteString(ps.name)
		_, _ = bw.WriteString(`{size:`)
		_, _ = bw.WriteString(htmlFormatNonNegMM(ps.width))
		_, _ = bw.WriteString(`mm `)
		_, _ = bw.WriteString(htmlFormatNonNegMM(ps.height))
		_, _ = bw.WriteString(`mm;margin:0}.ofd-ps-`)
		_, _ = bw.WriteString(ps.name)
		_, _ = bw.WriteString(`{page:`)
		_, _ = bw.WriteString(ps.name)
		_ = bw.WriteByte('}')
	}
	if slidesMode {
		_, _ = bw.WriteString(`:root{--stage:#ffffff;--pill:rgba(255,255,255,.88);--pill-bd:rgba(15,23,42,.1);--pill-ink:#18181b;--pill-muted:#6b7280;--prog:#18181b;--slide-bd:rgba(15,23,42,.06)}html[data-theme="dark"]{--stage:#0e1014;--pill:rgba(20,22,28,.76);--pill-bd:rgba(255,255,255,.12);--pill-ink:#f4f4f5;--pill-muted:#9ca3af;--prog:rgba(255,255,255,.82);--slide-bd:transparent}`)
		_, _ = bw.WriteString(`*{box-sizing:border-box}html,body{margin:0;padding:0;width:100%;height:100%;background:var(--stage);color:var(--pill-ink);font-family:system-ui,-apple-system,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif;overflow:hidden;-webkit-font-smoothing:antialiased}`)
		_, _ = bw.WriteString(`.ofd-app{position:relative;width:100%;height:100%;display:flex;flex-direction:column}`)
		_, _ = bw.WriteString(`.ofd-stage{position:relative;flex:1;min-height:0;width:100%;container-type:size;display:flex;align-items:center;justify-content:center;padding:0;overflow:hidden;cursor:pointer}`)
		_, _ = bw.WriteString(`.ofd-page{display:none;position:relative;width:min(100cqw,calc(100cqh * var(--ar,16/9)));aspect-ratio:var(--ar,16/9);max-width:100%;max-height:100%;background:#fff;border:1px solid var(--slide-bd);overflow:hidden}.ofd-page.active{display:flex;align-items:center;justify-content:center}`)
		if interactive {
			_, _ = bw.WriteString(`@keyframes ofd_slide_in{0%{opacity:0;transform:translateX(16px)}100%{opacity:1;transform:none}}.ofd-page.active{animation:ofd_slide_in .28s ease both}`)
		}
		_, _ = bw.WriteString(`.ofd-page svg{width:100%;height:100%;display:block}.ofd-text-layer{user-select:text}`)
		if hasOutline {
			_, _ = bw.WriteString(`.ofd-side{position:absolute;top:0;left:0;bottom:0;width:min(240px,78vw);background:var(--pill);backdrop-filter:blur(18px);border-right:1px solid var(--pill-bd);color:var(--pill-ink);padding:8px;overflow:auto;scrollbar-width:thin;z-index:30;transform:translateX(-100%);transition:transform .2s ease;display:flex;flex-direction:column;gap:2px}.ofd-side.open{transform:translateX(0)}`)
			_, _ = bw.WriteString(`.ofd-side-hd{display:flex;align-items:center;justify-content:space-between;padding:0 0 6px 8px;font-size:12px;font-weight:600;color:var(--pill-muted)}.ofd-side-close{width:26px;height:26px;border:none;border-radius:6px;background:transparent;color:var(--pill-muted);display:inline-flex;align-items:center;justify-content:center;cursor:pointer}.ofd-side-close:hover{background:rgba(128,128,128,.16);color:var(--pill-ink)}`)
			_, _ = bw.WriteString(`.ofd-ol-list{list-style:none;margin:0;padding:0;display:flex;flex-direction:column;gap:1px}.ofd-ol-list .ofd-ol-list{padding-left:10px}.ofd-ol-item{display:flex;justify-content:space-between;align-items:center;gap:8px;padding:5px 8px;border-radius:6px;color:var(--pill-ink);text-decoration:none;font-size:13px;white-space:nowrap}.ofd-ol-item span:first-child{overflow:hidden;text-overflow:ellipsis}.ofd-ol-item:hover,.ofd-ol-item.active{background:rgba(128,128,128,.16)}.ofd-ol-pg{color:var(--pill-muted);font-size:11px;font-variant-numeric:tabular-nums}`)
		}
		if r.htmlOptions.IncludeNotes && hasAnyNotes {
			_, _ = bw.WriteString(`.ofd-notes{display:none;position:absolute;left:50%;bottom:54px;transform:translateX(-50%);width:min(640px,calc(100% - 24px));max-height:28%;overflow:auto;padding:10px 14px;border-radius:8px;background:var(--pill);backdrop-filter:blur(16px);border:1px solid var(--pill-bd);color:var(--pill-ink);font-size:13px;line-height:1.6;white-space:pre-wrap;z-index:22}.ofd-notes.open{display:block}`)
		}
		if hasAttach {
			_, _ = bw.WriteString(`.ofd-attach{display:none;position:absolute;left:50%;bottom:54px;transform:translateX(-50%);width:min(520px,calc(100% - 24px));max-height:36%;overflow:auto;padding:10px 14px;border-radius:8px;background:var(--pill);backdrop-filter:blur(16px);border:1px solid var(--pill-bd);color:var(--pill-ink);z-index:24}.ofd-attach.open{display:block}.ofd-attach-head{font-size:12.5px;color:var(--pill-muted);margin:0 0 8px}.ofd-attach-list{list-style:none;margin:0;padding:0;display:flex;flex-direction:column;gap:6px}.ofd-attach-list li{display:flex;align-items:center;gap:10px;font-size:13px;padding:3px 6px;border-radius:5px}.ofd-attach-list li.active{background:rgba(128,128,128,.16)}.ofd-attach-link{color:var(--pill-ink);text-decoration:none;border-bottom:1px solid var(--pill-bd)}.ofd-attach-link:hover{border-bottom-color:var(--pill-ink)}.ofd-attach-meta{color:var(--pill-muted);font-size:12px}`)
		}
		_, _ = bw.WriteString(`.ofd-bar{position:absolute;left:50%;bottom:14px;transform:translateX(-50%);z-index:20;display:flex;align-items:center;gap:2px;padding:3px 7px;max-width:calc(100% - 16px);white-space:nowrap;border-radius:999px;background:var(--pill);backdrop-filter:blur(14px);border:1px solid var(--pill-bd);color:var(--pill-ink);box-shadow:0 4px 18px rgba(0,0,0,.12);transition:opacity .28s ease}.ofd-bar.idle{opacity:0;pointer-events:none}.ofd-bar:hover,.ofd-bar:focus-within{opacity:1;pointer-events:auto}`)
		_, _ = bw.WriteString(`.ofd-bar button{width:28px;height:28px;flex-shrink:0;border:none;border-radius:999px;background:transparent;color:var(--pill-ink);display:inline-flex;align-items:center;justify-content:center;cursor:pointer;padding:0;transition:background .15s}.ofd-bar button:hover{background:rgba(128,128,128,.16)}`)
		_, _ = bw.WriteString(`.ofd-cnt{font-size:11.5px;color:var(--pill-muted);padding:0 5px;font-variant-numeric:tabular-nums;min-width:40px;text-align:center;white-space:nowrap;flex-shrink:0}.ofd-sep{width:1px;height:13px;flex-shrink:0;background:var(--pill-bd);margin:0 2px}`)
		_, _ = bw.WriteString(`.ofd-prog{position:absolute;left:0;right:0;bottom:0;height:2px;background:rgba(128,128,128,.12);z-index:25}.ofd-prog-fill{height:100%;background:var(--prog);width:0;transition:width .24s ease}`)
		_, _ = bw.WriteString(`html[data-embed="1"] .ofd-page{border:none}html[data-embed="1"] .ofd-btn-fs{display:none}`)
		_, _ = bw.WriteString(`@media print{html,body{height:auto;background:#fff;overflow:visible}.ofd-side,.ofd-bar,.ofd-prog,.ofd-notes,.ofd-attach{display:none!important}.ofd-app,.ofd-stage{display:block;height:auto;width:auto;padding:0;overflow:visible}.ofd-page{display:block!important;border:none;break-after:page;page-break-after:always;width:100%!important;max-width:none;max-height:none;margin:0;animation:none!important}.ofd-page:last-child{break-after:auto;page-break-after:auto}.ofd-page svg{width:100%;height:auto}}`)
	} else {
		_, _ = bw.WriteString(`:root{--bg:#ffffff;--surface:#ffffff;--ink:#18181b;--muted:#6b7280;--border:#eceef2;--glass:rgba(255,255,255,.88);--hover:rgba(15,23,42,.045);--note-bg:#faf9f6;--note-bd:#d6ccb8}html[data-theme="dark"]{--bg:#111215;--surface:#181a1f;--ink:#f4f4f5;--muted:#9ca3af;--border:#252832;--glass:rgba(24,26,31,.88);--hover:rgba(255,255,255,.08);--note-bg:#1b1a17;--note-bd:#5c5340}`)
		_, _ = bw.WriteString(`*{box-sizing:border-box}html,body{margin:0;padding:0;min-height:100%;background:var(--bg);color:var(--ink);font-family:system-ui,-apple-system,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif;-webkit-font-smoothing:antialiased}`)
		if hasOutline {
			htmlWriteOutlineCSS(bw, true)
		}
		_, _ = bw.WriteString(`.ofd-main{flex:1;min-width:0;padding:0;display:flex;flex-direction:column;align-items:center;gap:0}.ofd-page{position:relative;background:transparent;line-height:0;max-width:100%}.ofd-page+.ofd-page{border-top:1px solid var(--border)}.ofd-page svg{display:block;width:100%;height:auto}.ofd-text-layer{user-select:text}html[data-embed="1"] .ofd-page{width:100%!important;max-width:none}`)
		if hasDestAnchors {
			_, _ = bw.WriteString(`.ofd-dest-anchor{position:absolute;width:1px;height:1px;pointer-events:none}`)
		}
		if hasAnyNotes {
			_, _ = bw.WriteString(`.ofd-page-notes{width:min(100%,1000px);margin:0 auto;display:flex;flex-direction:column;gap:0}.ofd-note{padding:10px 16px;background:var(--note-bg);border-left:2.5px solid var(--note-bd);font-size:13.5px;line-height:1.65;color:var(--ink)}`)
		}
		if hasAttach {
			_, _ = bw.WriteString(`.ofd-attach{width:min(100%,1000px);margin:0 auto;padding:12px 16px;background:var(--surface);border-top:1px solid var(--border)}.ofd-attach-head{font-size:13px;color:var(--muted);margin:0 0 8px}.ofd-attach-list{list-style:none;margin:0;padding:0;display:flex;flex-direction:column;gap:6px}.ofd-attach-list li{display:flex;align-items:center;gap:10px;font-size:13px}.ofd-attach-link{color:var(--ink);text-decoration:none;border-bottom:1px solid var(--border)}.ofd-attach-link:hover{border-bottom-color:var(--ink)}.ofd-attach-meta{color:var(--muted);font-size:12px}`)
		}
		if hasOutline {
			_, _ = bw.WriteString(`@media print{html,body{background:#fff}.ofd-side,.ofd-backdrop,.ofd-toggle,.ofd-pill{display:none!important}.ofd-shell,.ofd-main{display:block;padding:0;gap:0}.ofd-page{border:none!important;margin:0;break-after:page;page-break-after:always;width:100%!important;max-width:none}.ofd-page:last-child{break-after:auto;page-break-after:auto}.ofd-page svg{width:100%;height:auto}}`)
		} else {
			_, _ = bw.WriteString(`@media print{html,body{background:#fff}.ofd-main{display:block;padding:0;gap:0}.ofd-page{border:none!important;margin:0;break-after:page;page-break-after:always;width:100%!important;max-width:none}.ofd-page:last-child{break-after:auto;page-break-after:auto}.ofd-page svg{width:100%;height:auto}}`)
		}
	}
	_, _ = bw.WriteString(`</style></head><body>`)
	hasSharedSyms := false
	for _, asset := range imageList {
		if asset.useSym {
			hasSharedSyms = true
			break
		}
	}
	if hasSharedSyms {
		_, _ = bw.WriteString(`<svg aria-hidden="true" style="position:absolute;width:0;height:0;overflow:hidden"><defs>`)
		for _, asset := range imageList {
			if !asset.useSym {
				continue
			}
			_, _ = bw.WriteString(`<symbol id="`)
			_, _ = bw.WriteString(html.EscapeString(asset.id))
			_, _ = bw.WriteString(`" viewBox="0 0 `)
			_, _ = bw.WriteString(strconv.Itoa(asset.width))
			_ = bw.WriteByte(' ')
			_, _ = bw.WriteString(strconv.Itoa(asset.height))
			_, _ = bw.WriteString(`" preserveAspectRatio="none"><image width="`)
			_, _ = bw.WriteString(strconv.Itoa(asset.width))
			_, _ = bw.WriteString(`" height="`)
			_, _ = bw.WriteString(strconv.Itoa(asset.height))
			_, _ = bw.WriteString(`" href="`)
			_, _ = bw.WriteString(html.EscapeString(asset.dataURI))
			_, _ = bw.WriteString(`"/></symbol>`)
		}
		_, _ = bw.WriteString(`</defs></svg>`)
	}
	if slidesMode {
		_, _ = bw.WriteString(`<div class="ofd-app">`)
		if hasOutline {
			_, _ = bw.WriteString(`<aside id="ofdSide" class="ofd-side"><div class="ofd-side-hd"><span>`)
			_, _ = bw.WriteString(html.EscapeString(l10n.outlineBtn))
			_, _ = bw.WriteString(`</span><button id="ofdSideClose" class="ofd-side-close" type="button" title="`)
			_, _ = bw.WriteString(html.EscapeString(l10n.collapseBtn))
			_, _ = bw.WriteString(`">`)
			_, _ = bw.WriteString(htmlIconClose)
			_, _ = bw.WriteString(`</button></div>`)
			htmlWriteOutlineTree(bw, outlines, false, l10n)
			_, _ = bw.WriteString(`</aside>`)
		}
		_, _ = bw.WriteString(`<main id="ofdStage" class="ofd-stage">`)
		slideNotes := make([]string, len(rendered))
		for i, rp := range rendered {
			_, _ = bw.WriteString(`<section id="page-`)
			_, _ = bw.WriteString(strconv.Itoa(i + 1))
			_, _ = bw.WriteString(`" class="ofd-page ofd-ps-`)
			_, _ = bw.WriteString(rp.sizeClass)
			if i == 0 {
				_, _ = bw.WriteString(` active`)
			}
			_, _ = bw.WriteString(`" data-slide-index="`)
			_, _ = bw.WriteString(strconv.Itoa(i))
			_, _ = bw.WriteString(`" style="--ar:`)
			_, _ = bw.WriteString(htmlFormatNonNegMM(rp.widthMM))
			_ = bw.WriteByte('/')
			_, _ = bw.WriteString(htmlFormatNonNegMM(rp.heightMM))
			_, _ = bw.WriteString(`">`)
			_, _ = bw.WriteString(rp.svgHTML)
			_, _ = bw.WriteString(`</section>`)
			if len(rp.notes) > 0 {
				var nb strings.Builder
				for ni, cm := range rp.notes {
					if ni > 0 {
						nb.WriteByte('\n')
					}
					if a := strings.TrimSpace(cm.author); a != "" {
						nb.WriteString(a)
						nb.WriteString(": ")
					}
					nb.WriteString(strings.TrimSpace(cm.text))
				}
				slideNotes[i] = nb.String()
			}
		}
		showNotesPanel := r.htmlOptions.IncludeNotes && hasAnyNotes
		if showNotesPanel {
			_, _ = bw.WriteString(`<section id="ofdNotes" class="ofd-notes"></section>`)
		}
		if hasAttach {
			htmlWriteAttachmentsSection(bw, attachments, l10n)
		}
		_, _ = bw.WriteString(`<footer id="ofdBar" class="ofd-bar">`)
		if hasOutline {
			_, _ = bw.WriteString(`<button id="ofdBtnOut" type="button" title="`)
			_, _ = bw.WriteString(html.EscapeString(l10n.outlineBtn))
			_, _ = bw.WriteString(`">`)
			_, _ = bw.WriteString(htmlIconSide)
			_, _ = bw.WriteString(`</button><span class="ofd-sep"></span>`)
		}
		_, _ = bw.WriteString(`<button id="ofdPrev" type="button" title="`)
		_, _ = bw.WriteString(html.EscapeString(l10n.prevBtn))
		_, _ = bw.WriteString(`">`)
		_, _ = bw.WriteString(htmlIconPrev)
		_, _ = bw.WriteString(`</button><span id="ofdCounter" class="ofd-cnt">1 / `)
		_, _ = bw.WriteString(strconv.Itoa(max(len(rendered), 1)))
		_, _ = bw.WriteString(`</span><button id="ofdNext" type="button" title="`)
		_, _ = bw.WriteString(html.EscapeString(l10n.nextBtn))
		_, _ = bw.WriteString(`">`)
		_, _ = bw.WriteString(htmlIconNext)
		_, _ = bw.WriteString(`</button><span class="ofd-sep"></span>`)
		if showNotesPanel {
			_, _ = bw.WriteString(`<button id="ofdBtnNotes" type="button" title="`)
			_, _ = bw.WriteString(html.EscapeString(l10n.notesBtn))
			_, _ = bw.WriteString(`">`)
			_, _ = bw.WriteString(htmlIconNotes)
			_, _ = bw.WriteString(`</button>`)
		}
		_, _ = bw.WriteString(`<button id="ofdBtnTheme" type="button" title="`)
		_, _ = bw.WriteString(html.EscapeString(l10n.themeBtn))
		_, _ = bw.WriteString(`">`)
		_, _ = bw.WriteString(htmlIconTheme)
		_, _ = bw.WriteString(`</button><button id="ofdBtnFS" class="ofd-btn-fs" type="button" title="`)
		_, _ = bw.WriteString(html.EscapeString(l10n.fsBtn))
		_, _ = bw.WriteString(`">`)
		_, _ = bw.WriteString(htmlIconFS)
		_, _ = bw.WriteString(`</button></footer><div class="ofd-prog"><div id="ofdProg" class="ofd-prog-fill"></div></div></main></div>`)
		cfgPayload, _ := json.Marshal(struct {
			Interactive bool     `json:"interactive"`
			AutoPlayMs  int      `json:"autoPlayMs"`
			Notes       []string `json:"notes,omitempty"`
		}{
			Interactive: interactive,
			AutoPlayMs:  max(r.htmlOptions.AutoPlayMs, 0),
			Notes:       slideNotes,
		})
		safeCfg := strings.ReplaceAll(string(cfgPayload), "</", `<\/`)
		_, _ = bw.WriteString(`<script>(function(){var C=`)
		_, _ = bw.WriteString(safeCfg)
		_, _ = bw.WriteString(`;var slides=Array.from(document.querySelectorAll('.ofd-page')),cur=0,idleT=0,counter=document.getElementById('ofdCounter'),prog=document.getElementById('ofdProg'),side=document.getElementById('ofdSide'),notes=document.getElementById('ofdNotes'),attPanel=document.getElementById('ofdAttachments'),stage=document.getElementById('ofdStage'),bar=document.getElementById('ofdBar');function keepBar(){return(bar&&bar.matches&&(bar.matches(':hover')||bar.matches(':focus-within')))||(side&&side.classList.contains('open'))||(notes&&notes.classList.contains('open'))||(attPanel&&attPanel.classList.contains('open'));}function hideBar(force){if(!bar)return;clearTimeout(idleT);if(!force&&keepBar())return;bar.classList.add('idle');}function wake(){if(!bar)return;bar.classList.remove('idle');clearTimeout(idleT);idleT=setTimeout(function(){hideBar(false);},1200);}function openAtt(hash){if(!attPanel)return;attPanel.classList.add('open');if(notes)notes.classList.remove('open');attPanel.querySelectorAll('li').forEach(function(li){li.classList.remove('active');});var id=hash&&hash.charAt(0)==='#'?hash.slice(1):'';if(id&&id!=='ofdAttachments'){var t=document.getElementById(id);if(t){t.classList.add('active');t.scrollIntoView&&t.scrollIntoView({block:'nearest'});}}wake();}function show(idx){if(!slides.length)return;if(idx<0)idx=0;if(idx>=slides.length)idx=slides.length-1;slides.forEach(function(s,i){s.classList.toggle('active',i===idx);});cur=idx;if(counter)counter.textContent=(cur+1)+' / '+slides.length;if(prog)prog.style.width=((cur+1)/slides.length*100)+'%';if(notes&&C.notes)notes.textContent=C.notes[cur]||'';document.querySelectorAll('.ofd-ol-item').forEach(function(a){a.classList.toggle('active',a.hasAttribute('data-target-page')&&Number(a.getAttribute('data-target-page'))===cur);});wake();}function next(){if(cur+1<slides.length)show(cur+1);else if(C.autoPlayMs>0)show(0);}function prev(){if(cur>0)show(cur-1);}document.getElementById('ofdNext').onclick=function(e){e.stopPropagation();next();};document.getElementById('ofdPrev').onclick=function(e){e.stopPropagation();prev();};if(C.interactive&&stage){var downX=0,downY=0,dragged=false;stage.addEventListener('pointerdown',function(e){downX=e.clientX;downY=e.clientY;dragged=false;},{passive:true});stage.addEventListener('pointermove',function(e){if(Math.hypot(e.clientX-downX,e.clientY-downY)>5)dragged=true;},{passive:true});stage.onclick=function(e){if(e.target.closest('a,button,.ofd-bar,.ofd-notes,.ofd-attach,.ofd-side'))return;if(dragged||Math.hypot(e.clientX-downX,e.clientY-downY)>5)return;var sel=window.getSelection&&window.getSelection();if(sel&&!sel.isCollapsed&&String(sel).trim()!=='')return;if(side)side.classList.remove('open');if(attPanel)attPanel.classList.remove('open');next();};}var bo=document.getElementById('ofdBtnOut'),bc=document.getElementById('ofdSideClose'),bn=document.getElementById('ofdBtnNotes'),bt=document.getElementById('ofdBtnTheme'),bfs=document.getElementById('ofdBtnFS');if(bo&&side)bo.onclick=function(e){e.stopPropagation();side.classList.toggle('open');wake();};if(bc&&side)bc.onclick=function(e){e.stopPropagation();side.classList.remove('open');wake();};if(bn&&notes)bn.onclick=function(e){e.stopPropagation();if(attPanel)attPanel.classList.remove('open');notes.classList.toggle('open');wake();};if(bt)bt.onclick=function(e){e.stopPropagation();var t=document.documentElement.getAttribute('data-theme')==='dark'?'light':'dark';if(t==='dark')document.documentElement.setAttribute('data-theme','dark');else document.documentElement.removeAttribute('data-theme');wake();};if(bfs)bfs.onclick=function(e){e.stopPropagation();if(!document.fullscreenElement)document.documentElement.requestFullscreen&&document.documentElement.requestFullscreen();else document.exitFullscreen&&document.exitFullscreen();wake();};document.querySelectorAll('[data-target-page]').forEach(function(a){a.addEventListener('click',function(e){e.preventDefault();e.stopPropagation();var p=Number(a.getAttribute('data-target-page'));if(!isNaN(p)){show(p);if(side)side.classList.remove('open');}});});if(attPanel){document.querySelectorAll('a[href^="#att-"],a[href="#ofdAttachments"]').forEach(function(a){a.addEventListener('click',function(e){e.preventDefault();e.stopPropagation();openAtt(a.getAttribute('href'));if(side)side.classList.remove('open');});});}if(bar)bar.addEventListener('mouseleave',wake);document.addEventListener('pointermove',wake,{passive:true});document.addEventListener('pointerdown',wake,{passive:true});document.addEventListener('focusin',wake);document.addEventListener('mouseleave',function(){hideBar(false);});window.addEventListener('blur',function(){hideBar(true);});document.addEventListener('keydown',function(e){wake();if(e.key==='Escape'){if(attPanel)attPanel.classList.remove('open');if(notes)notes.classList.remove('open');if(side)side.classList.remove('open');}else if(e.key==='ArrowRight'||e.key===' '||e.key==='Enter'||e.key==='PageDown'){e.preventDefault();next();}else if(e.key==='ArrowLeft'||e.key==='Backspace'||e.key==='PageUp'){e.preventDefault();prev();}else if(e.key==='Home'){show(0);}else if(e.key==='End'){show(slides.length-1);}else if((e.key==='n'||e.key==='N')&&notes){notes.classList.toggle('open');}else if((e.key==='o'||e.key==='O')&&side){side.classList.toggle('open');}else if((e.key==='f'||e.key==='F')&&bfs){bfs.click();}});show(0);if(C.autoPlayMs>0){setInterval(next,C.autoPlayMs);}})();</script>`)
	} else {
		if hasOutline {
			htmlWriteOutlineSidebar(bw, outlines, true, l10n)
		}
		pageMaxW := "1000px"
		if len(rendered) <= 1 && !hasOutline {
			pageMaxW = "1120px"
		}
		_, _ = bw.WriteString(`<main class="ofd-main">`)
		for i, rp := range rendered {
			_, _ = bw.WriteString(`<section id="page-`)
			_, _ = bw.WriteString(strconv.Itoa(i + 1))
			_, _ = bw.WriteString(`" class="ofd-page ofd-ps-`)
			_, _ = bw.WriteString(rp.sizeClass)
			_, _ = bw.WriteString(`" data-page-index="`)
			_, _ = bw.WriteString(strconv.Itoa(i))
			_, _ = bw.WriteString(`" style="width:min(100%,`)
			_, _ = bw.WriteString(pageMaxW)
			_, _ = bw.WriteString(`);aspect-ratio:`)
			_, _ = bw.WriteString(htmlFormatNonNegMM(rp.widthMM))
			_ = bw.WriteByte('/')
			_, _ = bw.WriteString(htmlFormatNonNegMM(rp.heightMM))
			_, _ = bw.WriteString(`">`)
			for _, anc := range rp.anchors {
				relTop := 0.0
				if anc.hasTop {
					relTop = anc.topMM - rp.originYMM
				}
				relLeft := 0.0
				if anc.hasLeft {
					relLeft = anc.leftMM - rp.originXMM
				}
				topPct := min(max(relTop/rp.heightMM*100.0, 0.0), 100.0)
				leftPct := min(max(relLeft/rp.widthMM*100.0, 0.0), 100.0)
				_, _ = bw.WriteString(`<span id="`)
				_, _ = bw.WriteString(html.EscapeString(anc.id))
				_, _ = bw.WriteString(`" class="ofd-dest-anchor" style="top:`)
				_, _ = bw.WriteString(htmlFormatNonNegMM(topPct))
				_, _ = bw.WriteString(`%;left:`)
				_, _ = bw.WriteString(htmlFormatNonNegMM(leftPct))
				_, _ = bw.WriteString(`%"></span>`)
			}
			_, _ = bw.WriteString(rp.svgHTML)
			_, _ = bw.WriteString(`</section>`)
			if len(rp.notes) > 0 {
				_, _ = bw.WriteString(`<div class="ofd-page-notes">`)
				for _, cm := range rp.notes {
					htmlWriteNoteAside(bw, cm.author, cm.text)
				}
				_, _ = bw.WriteString(`</div>`)
			}
		}
		if hasAttach {
			htmlWriteAttachmentsSection(bw, attachments, l10n)
		}
		_, _ = bw.WriteString(`</main>`)
		if hasOutline {
			_, _ = bw.WriteString(`</div>`)
			htmlWriteOutlineToggleScript(bw, true, len(rendered))
		}
	}
	_, _ = bw.WriteString(`</body></html>`)
	return bw.Flush()
}

// renderFlowHTMLPagesContext 直接复用OFD版面分析管线将页面结构化导出为高保真响应式流式语义HTML5
// 入参: ctx 取消上下文, pages 待导出页面列表, writer 输出流
// 返回: error 提取或写入错误
func (r *Renderer) renderFlowHTMLPagesContext(ctx context.Context, pages []RenderDocumentPage, writer io.Writer) error {
	tablesByPage := ooxCollectPageTables(ctx, r.reader)
	extracted, err := r.extractOOXPagesContext(ctx, pages, tablesByPage, nil)
	if err != nil {
		return err
	}
	ooxDetectContinuedTables(extracted)
	bodySize := ooxInferBodyFontSize(extracted)
	pageIndexByID := htmlBuildPageIndexByID(pages)
	attachments, attachByID := htmlCollectAttachments(ctx, r.reader)
	pageLines := make([][]ooxVisualLine, len(extracted))
	for i, ep := range extracted {
		pageLines[i] = ooxPageVisualLines(ep)
	}
	hf := ooxDetectDocxHeadersFooters(extracted, pageLines)
	outlineLevels := make(map[string]int)
	if r.reader != nil {
		if outlines, oErr := r.reader.Outlines(); oErr == nil && len(outlines) > 0 {
			ooxCollectOutlineLevels(outlines, 1, outlineLevels)
		}
	}
	lang := htmlEffectiveLang(r.htmlOptions)
	l10n := htmlStringsForLang(lang)
	title := strings.TrimSpace(r.htmlOptions.Title)
	if title == "" {
		title = htmlDocumentTitle(r.reader, l10n.docTitle)
	}
	docBaseFont := htmlInferDocBaseFont(extracted)
	var bodyBuf bytes.Buffer
	bodyW := bufio.NewWriter(&bodyBuf)
	var headingOutlines []htmlOutlineNode
	headingSeq := 0
	inlineSVGSeq := 0
	flags := htmlFlowCSSFlags{embed: r.htmlOptions.Embed}
	for pIdx, ep := range extracted {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ep == nil {
			continue
		}
		_, _ = bodyW.WriteString(`<div id="page-`)
		_, _ = bodyW.WriteString(strconv.Itoa(pIdx + 1))
		_, _ = bodyW.WriteString(`" class="ofd-page-anchor"></div>`)
		rawLines := pageLines[pIdx]
		skipLines := hf.skipByPage[pIdx]
		var headerLines []ooxVisualLine
		var footerLines []ooxVisualLine
		skipTextOrders := make(map[int]bool)
		for li, ln := range rawLines {
			if skipLines[li] {
				if ln.bounds.Center().Y <= ep.height*0.5 {
					headerLines = append(headerLines, ln)
				} else {
					footerLines = append(footerLines, ln)
				}
				for _, it := range ln.items {
					skipTextOrders[it.order] = true
				}
			}
		}
		bodyTexts := make([]ooxExtractedText, 0, len(ep.texts))
		for _, it := range ep.texts {
			if !skipTextOrders[it.order] {
				bodyTexts = append(bodyTexts, it)
			}
		}
		textBg, highlightPaths := htmlAttachTextHighlights(bodyTexts, ep.paths, ep.width, bodySize)
		allMath, mathTextUsed, mathPathUsed := ooxDetectMathFormulas(bodyTexts, ep.paths, max(ep.width-72.0, 200.0))
		consumedPaths := make(map[int]bool)
		for pi := range highlightPaths {
			consumedPaths[pi] = true
		}
		for pi := range mathPathUsed {
			consumedPaths[pi] = true
		}
		for pi := range hf.skipPathsByPage[pIdx] {
			consumedPaths[pi] = true
		}
		vecBlocks := htmlClusterVectorPaths(ctx, ep, consumedPaths, &inlineSVGSeq)
		if len(headerLines) > 0 {
			flags.hasHeader = true
			_, _ = bodyW.WriteString(`<header class="ofd-hdr">`)
			for hi := range headerLines {
				if hi > 0 {
					_, _ = bodyW.WriteString(`<br>`)
				}
				htmlWriteFlowInlineRuns(bodyW, htmlPrepareLineRunItems(&headerLines[hi], textBg), "", bodySize, docBaseFont, false, pageIndexByID, attachByID, l10n.attachLabel)
			}
			_, _ = bodyW.WriteString(`</header>`)
		}
		var displayMaths []ooxExtractedMath
		var displayMathSVGs []string
		remTexts := make([]ooxExtractedText, 0, len(bodyTexts))
		for _, it := range bodyTexts {
			if !mathTextUsed[it.order] {
				remTexts = append(remTexts, it)
			}
		}
		for i := range allMath {
			mf := allMath[i]
			if mf.display {
				displayMaths = append(displayMaths, mf)
				displayMathSVGs = append(displayMathSVGs, htmlBuildMathInlineSVG(ctx, mf, bodyTexts, mathTextUsed, ep.paths, mathPathUsed, &inlineSVGSeq))
			} else {
				cp := mf
				flags.hasMath = true
				remTexts = append(remTexts, ooxExtractedText{
					text:       mf.expr,
					bounds:     mf.bounds,
					baselineY:  mf.bounds.Max.Y,
					fontSize:   bodySize,
					inlineMath: &cp,
					order:      mf.order,
				})
			}
		}
		lines := ooxClusterTextLinesInPlace(remTexts)
		contentLeft, contentRight := ep.width, 0.0
		for i := range lines {
			contentLeft = min(contentLeft, lines[i].bounds.Min.X)
			contentRight = max(contentRight, lines[i].bounds.Max.X)
		}
		if contentRight <= contentLeft {
			contentLeft = min(ep.width*0.1, 54.0)
			contentRight = max(ep.width-contentLeft, contentLeft+100.0)
		}
		blocks := make([]htmlFlowBlockItem, 0, len(lines)+len(ep.tables)+len(ep.images)+len(displayMaths)+len(vecBlocks))
		for i := range lines {
			blocks = append(blocks, htmlFlowBlockItem{kind: flowBlockLine, y: lines[i].bounds.Min.Y, order: lines[i].minOrder, line: &lines[i]})
		}
		for i := range ep.tables {
			blocks = append(blocks, htmlFlowBlockItem{kind: flowBlockTable, y: ep.tables[i].framePt.Min.Y, order: ep.tables[i].order, table: &ep.tables[i]})
		}
		for i := range ep.images {
			if len(ep.images[i].data) > 0 {
				blocks = append(blocks, htmlFlowBlockItem{kind: flowBlockImage, y: ep.images[i].bounds.Min.Y, order: ep.images[i].order, image: &ep.images[i]})
			}
		}
		for i := range displayMaths {
			blocks = append(blocks, htmlFlowBlockItem{kind: flowBlockMath, y: displayMaths[i].bounds.Min.Y, order: displayMaths[i].order, math: &displayMaths[i], mathSVG: displayMathSVGs[i]})
		}
		for i := range vecBlocks {
			blocks = append(blocks, htmlFlowBlockItem{kind: flowBlockVector, y: vecBlocks[i].bounds.Min.Y, order: vecBlocks[i].order, vector: &vecBlocks[i]})
		}
		sort.SliceStable(blocks, func(i, j int) bool {
			if math.Abs(blocks[i].y-blocks[j].y) > 2.0 {
				return blocks[i].y < blocks[j].y
			}
			return blocks[i].order < blocks[j].order
		})
		listW := htmlFlowListWriter{bw: bodyW}
		var paraRuns []htmlFlowRunItem
		var paraLines []*ooxVisualLine
		var prevLine *ooxVisualLine
		flushPara := func() {
			if len(paraRuns) == 0 {
				return
			}
			align := htmlDetectParagraphAlign(paraLines, contentLeft, contentRight)
			paraFont := htmlInferParagraphBaseFont(paraRuns)
			effFont := docBaseFont
			var pStyle strings.Builder
			if align != "" {
				pStyle.WriteString("text-align:")
				pStyle.WriteString(align)
				pStyle.WriteByte(';')
			}
			if paraFont != "" {
				effFont = paraFont
				if !strings.EqualFold(paraFont, docBaseFont) {
					pStyle.WriteString(`font-family:"`)
					pStyle.WriteString(htmlEscapeCSSString(paraFont))
					pStyle.WriteString(`",sans-serif;`)
				}
			}
			if pStyle.Len() > 0 {
				_, _ = bodyW.WriteString(`<p style="`)
				_, _ = bodyW.WriteString(html.EscapeString(pStyle.String()))
				_, _ = bodyW.WriteString(`">`)
			} else {
				_, _ = bodyW.WriteString(`<p>`)
			}
			htmlWriteFlowInlineRuns(bodyW, paraRuns, "", bodySize, effFont, false, pageIndexByID, attachByID, l10n.attachLabel)
			_, _ = bodyW.WriteString(`</p>`)
			paraRuns = paraRuns[:0]
			paraLines = paraLines[:0]
			prevLine = nil
		}
		for _, blk := range blocks {
			switch blk.kind {
			case flowBlockTable:
				flushPara()
				listW.close()
				flags.hasTable = true
				htmlWriteFlowTable(bodyW, *blk.table, ep.pageBox, ep.links, pageIndexByID, attachByID, bodySize, l10n.attachLabel)
			case flowBlockImage:
				flushPara()
				listW.close()
				flags.hasFig = true
				mime := htmlImageMIMEByFormat(blk.image.format)
				href, imgTitle, dataPage := htmlResolveExtractedLink(blk.image.linkURI, blk.image.linkDest, blk.image.linkAttachment, pageIndexByID, attachByID, l10n.attachLabel)
				_, _ = bodyW.WriteString(`<figure class="ofd-fig">`)
				if href != "" {
					htmlWriteAnchorOpen(bodyW, href, "", imgTitle, dataPage)
				}
				_, _ = bodyW.WriteString(`<img src="data:`)
				_, _ = bodyW.WriteString(mime)
				_, _ = bodyW.WriteString(`;base64,`)
				htmlWriteBase64Chunked(bodyW, blk.image.data)
				_, _ = bodyW.WriteString(`" alt="">`)
				if href != "" {
					_, _ = bodyW.WriteString(`</a>`)
				}
				_, _ = bodyW.WriteString(`</figure>`)
			case flowBlockVector:
				flushPara()
				listW.close()
				if blk.vector != nil && blk.vector.svgHTML != "" {
					flags.hasVector = true
					_, _ = bodyW.WriteString(`<figure class="ofd-vec">`)
					_, _ = bodyW.WriteString(blk.vector.svgHTML)
					_, _ = bodyW.WriteString(`</figure>`)
				}
			case flowBlockMath:
				flushPara()
				listW.close()
				expr := strings.TrimSpace(blk.math.expr)
				if blk.mathSVG != "" {
					flags.hasMath = true
					_, _ = bodyW.WriteString(`<div class="ofd-math-block">`)
					_, _ = bodyW.WriteString(blk.mathSVG)
					if expr != "" {
						_, _ = bodyW.WriteString(`<span class="ofd-sr-only">`)
						_, _ = bodyW.WriteString(html.EscapeString(expr))
						_, _ = bodyW.WriteString(`</span>`)
					}
					_, _ = bodyW.WriteString(`</div>`)
				} else if expr != "" {
					flags.hasMath = true
					_, _ = bodyW.WriteString(`<div class="ofd-math-block">`)
					_, _ = bodyW.WriteString(html.EscapeString(expr))
					_, _ = bodyW.WriteString(`</div>`)
				}
			case flowBlockLine:
				ln := blk.line
				if ln == nil || strings.TrimSpace(ln.text) == "" {
					continue
				}
				lineRuns := htmlPrepareLineRunItems(ln, textBg)
				if lvl := htmlFlowDetectHeading(*ln, bodySize, outlineLevels); lvl > 0 {
					flushPara()
					listW.close()
					headingSeq++
					hid := "h-" + strconv.Itoa(headingSeq)
					headingOutlines = append(headingOutlines, htmlOutlineNode{
						title:    strings.TrimSpace(ln.text),
						page:     pIdx,
						anchorID: hid,
					})
					headFont := htmlInferParagraphBaseFont(lineRuns)
					effHeadFont := docBaseFont
					_, _ = bodyW.WriteString(`<h`)
					_, _ = bodyW.WriteString(strconv.Itoa(lvl))
					_, _ = bodyW.WriteString(` id="`)
					_, _ = bodyW.WriteString(hid)
					_ = bodyW.WriteByte('"')
					if headFont != "" {
						effHeadFont = headFont
						if !strings.EqualFold(headFont, docBaseFont) {
							_, _ = bodyW.WriteString(` style="font-family:`)
							_, _ = bodyW.WriteString(html.EscapeString(`"` + htmlEscapeCSSString(headFont) + `",sans-serif`))
							_ = bodyW.WriteByte('"')
						}
					}
					_ = bodyW.WriteByte('>')
					htmlWriteFlowInlineRuns(bodyW, lineRuns, "", bodySize, effHeadFont, true, pageIndexByID, attachByID, l10n.attachLabel)
					_, _ = bodyW.WriteString(`</h`)
					_, _ = bodyW.WriteString(strconv.Itoa(lvl))
					_ = bodyW.WriteByte('>')
					continue
				}
				if listSpec, isList := ooxDetectListSpec(ln.text); isList {
					flushPara()
					flags.hasList = true
					tag := "ol"
					if listSpec.bullet {
						tag = "ul"
					}
					semLvl := 0
					if len(ln.items) > 0 {
						semLvl = ln.items[0].semListLevel
					}
					level := listW.resolveLevel(listSpec, ln.bounds.Min.X, semLvl, max(ln.fontSize, bodySize))
					listW.openItem(level, tag)
					htmlWriteFlowInlineRuns(bodyW, lineRuns, listSpec.label, bodySize, docBaseFont, false, pageIndexByID, attachByID, l10n.attachLabel)
					continue
				}
				listW.close()
				canMerge := false
				if prevLine != nil {
					vGap := ln.bounds.Min.Y - prevLine.bounds.Max.Y
					lineH := max(prevLine.bounds.Height(), prevLine.fontSize)
					sameSize := math.Abs(ln.fontSize-prevLine.fontSize) <= 1.2
					newIndent := ln.bounds.Min.X-prevLine.bounds.Min.X > max(bodySize*1.2, 12.0)
					if !newIndent && sameSize && vGap >= -2.0 && vGap <= max(lineH*0.95, bodySize*1.15) {
						canMerge = true
					}
				}
				if !canMerge {
					flushPara()
				} else if len(paraRuns) > 0 && len(lineRuns) > 0 {
					prevTxt := strings.TrimSpace(paraRuns[len(paraRuns)-1].item.text)
					nextTxt := strings.TrimSpace(lineRuns[0].item.text)
					if prevTxt != "" && nextTxt != "" {
						lr, _ := utf8.DecodeLastRuneInString(prevTxt)
						fr, _ := utf8.DecodeRuneInString(nextTxt)
						if lr < 128 && fr < 128 && lr != '-' {
							lineRuns[0].spaceBefore = true
						}
					}
				}
				paraRuns = append(paraRuns, lineRuns...)
				paraLines = append(paraLines, ln)
				prevLine = ln
			}
		}
		flushPara()
		listW.close()
		if len(footerLines) > 0 {
			flags.hasFooter = true
			_, _ = bodyW.WriteString(`<footer class="ofd-ftr">`)
			for fi := range footerLines {
				if fi > 0 {
					_, _ = bodyW.WriteString(`<br>`)
				}
				htmlWriteFlowInlineRuns(bodyW, htmlPrepareLineRunItems(&footerLines[fi], textBg), "", bodySize, docBaseFont, false, pageIndexByID, attachByID, l10n.attachLabel)
			}
			_, _ = bodyW.WriteString(`</footer>`)
		}
		if r.htmlOptions.IncludeNotes && len(ep.comments) > 0 {
			flags.hasNote = true
			for _, cm := range ep.comments {
				htmlWriteNoteAside(bodyW, cm.author, cm.text)
			}
		}
	}
	if len(attachments) > 0 {
		flags.hasAttach = true
		htmlWriteAttachmentsSection(bodyW, attachments, l10n)
	}
	_ = bodyW.Flush()
	realOutlines := htmlCollectOFDOutlinesWithExtras(r.reader, pages, attachByID, nil, nil)
	if len(realOutlines) > 0 {
		htmlBindFlowHeadingAnchors(realOutlines, headingOutlines)
	} else {
		realOutlines = headingOutlines
	}
	hasOutline, outlines := htmlResolveOutlines(r.htmlOptions, realOutlines, len(pages), nil)
	flags.hasOutline = hasOutline
	bw := bufio.NewWriterSize(writer, 64<<10)
	htmlWriteFlowDocumentHead(bw, title, lang, docBaseFont, flags, outlines)
	_, _ = bw.Write(bodyBuf.Bytes())
	htmlWriteFlowDocumentTail(bw, hasOutline && len(outlines) > 0)
	return bw.Flush()
}
