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
	"maps"
	"os"
	"path"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	basefont "github.com/xiaoqidun/ofdgo/internal/base/font"
)

const (
	// FontStatusEmbedded 内嵌字体可用
	FontStatusEmbedded = "embedded"
	// FontStatusMatched 外部字体匹配
	FontStatusMatched = "matched"
	// FontStatusFallback 外部字体回退
	FontStatusFallback = "fallback"
	// FontStatusMissing 字体资源缺失
	FontStatusMissing = "missing"
)

// FontInfo 文档字体诊断信息，MatchedFace为实际匹配字体及原文件中的零起始索引，无法读取时为空
type FontInfo struct {
	ID          string    `json:"id"`
	FontName    string    `json:"fontName"`
	FamilyName  string    `json:"familyName"`
	Charset     string    `json:"charset"`
	FontFile    string    `json:"fontFile"`
	Embedded    bool      `json:"embedded"`
	Status      string    `json:"status"`
	Matched     string    `json:"matched"`
	MatchedFace *FontFace `json:"matchedFace,omitempty"`
	Detail      string    `json:"detail"`
	Used        int       `json:"used"`
	fontPath    string
	bold        bool
	italic      bool
}

// FontInfoScanner 逐页统计字体用量，不保留页面图元，扫描期间不得修改阅读器或渲染器配置
type FontInfoScanner struct {
	renderer *Renderer
	doc      *Document
	index    int
	usage    map[string]int
	pages    []map[string]int
	pending  []int
	err      error
}

// declaredFontEntry 关联字体声明、所属资源文件作用域键及其包内字体路径
type declaredFontEntry struct {
	key      string
	fontPath string
	font     Font
}

// declaredFontMatch 记录首个声明某字体标识的页面局部资源序号与字体定义
type declaredFontMatch struct {
	order int
	font  *Font
}

// declaredFontsStore 在只读阅读器及Fork间并发共享全书已声明字体与页面局部字体只读索引
type declaredFontsStore struct {
	mu         sync.Mutex
	ready      bool
	ignoreCase bool
	entries    []declaredFontEntry
	exactFonts map[string]declaredFontMatch
	canonFonts map[string]declaredFontMatch
	loading    chan struct{}
}

// fontFaceStore 在只读阅读器及Fork间并发共享内嵌字体名称表解析结果
type fontFaceStore struct {
	mu         sync.RWMutex
	ignoreCase bool
	entries    map[string][]*FontFace
}

// fontScanTag 保存单页快速扫描中的轻量化XML元素栈帧
type fontScanTag struct {
	prefix  []byte
	local   []byte
	inScope bool
}

// fontUsagePage 逐图元统计字体的页面解码器
type fontUsagePage struct {
	renderer *Renderer
	usage    map[string]int
}

// fontUsageReferences 保存字体统计中的当前引用路径，不合并共享内容的用量
type fontUsageReferences struct {
	composites map[*CompositeGraphicUnit]bool
	patterns   map[*Pattern]bool
}

// fontUsageObject 仅读取图元的字体、画刷及裁剪依赖，不构造坐标和路径数据
type fontUsageObject struct {
	Font        string       `xml:"Font,attr"`
	DrawParam   string       `xml:"DrawParam,attr"`
	Fill        *bool        `xml:"Fill,attr"`
	Stroke      *bool        `xml:"Stroke,attr"`
	FillColor   *FillColor   `xml:"FillColor"`
	StrokeColor *StrokeColor `xml:"StrokeColor"`
	Clips       *Clips       `xml:"Clips"`
	Border      *ImageBorder `xml:"Border"`
}

// isKnownBinaryPackageExt 判断包内路径扩展名是否属于确定非XML资源文件的二进制类型
// 入参: name 规范化包内路径
// 返回: bool 是否属于已知二进制资源扩展名
func isKnownBinaryPackageExt(name string) bool {
	dot := strings.LastIndexByte(name, '.')
	if dot < 0 || dot < strings.LastIndexByte(name, '/') {
		return false
	}
	switch strings.ToLower(name[dot+1:]) {
	case "ttf", "otf", "ttc", "woff", "woff2", "png", "jpg", "jpeg", "gif", "webp", "bmp", "tif", "tiff", "jb2", "jbig2", "jp2", "j2k", "jxl", "jxr", "icc", "icm", "dat", "esl", "bin", "mp3", "mp4", "wav", "pdf":
		return true
	default:
		return false
	}
}

// isXMLByteSpace 判断单字节是否为XML空白字符
// 入参: c 待判定字节
// 返回: bool 是否为空白字节
func isXMLByteSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

// splitXMLByteName 拆分XML限定名为前缀与本地名，含多冒号或空段时返回false
// 入参: name 原始限定名字节切片
// 返回: []byte 前缀, []byte 本地名, bool 是否合法
func splitXMLByteName(name []byte) ([]byte, []byte, bool) {
	if len(name) == 0 {
		return nil, nil, false
	}
	colon := bytes.IndexByte(name, ':')
	if colon < 0 {
		return nil, name, true
	}
	if colon == 0 || colon == len(name)-1 || bytes.IndexByte(name[colon+1:], ':') >= 0 {
		return nil, nil, false
	}
	return name[:colon], name[colon+1:], true
}

// hasXMLSpecialAttrByte 判断属性值是否包含需XML实体反转义或空白规范化的特殊字符
// 入参: val 属性值字节切片
// 返回: bool 是否包含特殊字节
func hasXMLSpecialAttrByte(val []byte) bool {
	for _, c := range val {
		if c == '&' || c == '<' || c == '\r' || c == '\n' || c == '\t' {
			return true
		}
	}
	return false
}

// isSimpleXMLBoolBytes 快速校验常见无空白布尔属性字面量
// 入参: val 属性值字节切片
// 返回: bool 是否为常规布尔字面量
func isSimpleXMLBoolBytes(val []byte) bool {
	return bytes.Equal(val, []byte("true")) || bytes.Equal(val, []byte("false")) || bytes.Equal(val, []byte("1")) || bytes.Equal(val, []byte("0"))
}

// Refresh 为同一文档的局部编辑建立增量扫描，接续未完成扫描并重算已扫描的变化页
// 调用方须保证页序、模板和共享资源语义不变，并提供全部变化页码
// 入参: renderer 新快照的渲染器, pages 变化页码
// 返回: *FontInfoScanner 独立增量扫描器, error 页面不匹配
func (s *FontInfoScanner) Refresh(renderer *Renderer, pages []int) (*FontInfoScanner, error) {
	if s == nil || s.doc == nil || s.renderer == nil {
		return nil, fmt.Errorf("font info scanner is not initialized")
	}
	doc, err := renderer.fontInfoDocument()
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(s.doc.Pages, doc.Pages) || !reflect.DeepEqual(s.doc.CommonData.TemplatePage, doc.CommonData.TemplatePage) || s.renderer.renderAnnotations != renderer.renderAnnotations || s.renderer.renderAnnotations && s.renderer.printing != renderer.printing {
		return nil, fmt.Errorf("font info pages changed")
	}
	pending := slices.Clone(s.pending)
	for _, index := range pages {
		if index < 0 || index >= len(s.pages) {
			return nil, fmt.Errorf("font info page out of range: %d", index)
		}
		if index < s.index && !slices.Contains(pending, index) {
			pending = append(pending, index)
		}
	}
	return &FontInfoScanner{renderer: renderer, doc: doc, index: s.index, usage: maps.Clone(s.usage), pages: slices.Clone(s.pages), pending: pending}, nil
}

// Next 统计下一页的字体用量，遇Context取消时不跳页并记录取消错误
// 返回: bool 是否处理了页面，false表示扫描结束或已取消
func (s *FontInfoScanner) Next() bool {
	ctx := context.Background()
	if s != nil && s.renderer != nil && s.renderer.pageContext != nil {
		ctx = s.renderer.pageContext
	}
	ok, _ := s.NextContext(ctx)
	return ok
}

// NextContext 按取消Context统计下一页的字体用量，遇取消或超时立即返回错误且不推进页码与待刷队列
// 入参: ctx 取消Context，nil使用后台Context
// 返回: bool 是否处理了页面, error 取消或超时错误
func (s *FontInfoScanner) NextContext(ctx context.Context) (bool, error) {
	if s == nil || s.doc == nil || s.renderer == nil {
		return false, nil
	}
	if len(s.pending) == 0 && s.index >= len(s.doc.Pages.Page) {
		s.err = nil
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		s.err = err
		return false, err
	}
	fromPending := len(s.pending) != 0
	index := s.index
	if fromPending {
		index = s.pending[0]
	}
	counts, err := s.renderer.readPageFontUsageContext(ctx, s.doc.Pages.Page[index])
	if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil) {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		s.err = err
		return false, err
	}
	s.err = nil
	if fromPending {
		s.pending = s.pending[1:]
		for id, count := range s.pages[index] {
			s.usage[id] -= count
			if s.usage[id] == 0 {
				delete(s.usage, id)
			}
		}
		s.pages[index] = nil
	} else {
		s.index++
	}
	if err == nil {
		s.pages[index] = counts
		for id, count := range counts {
			s.usage[id] += count
		}
	}
	return true, nil
}

// ScanAllContext 完成全部剩余及待重算页面的字体用量统计，多核可用时并行扫描并按页序归并
// 入参: ctx 取消Context，nil使用后台Context
// 返回: error 取消或超时错误
func (s *FontInfoScanner) ScanAllContext(ctx context.Context) error {
	if s == nil || s.doc == nil || s.renderer == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		s.err = err
		return err
	}
	pageCount := len(s.doc.Pages.Page)
	pendingCount := len(s.pending)
	remCount := max(0, pageCount-s.index)
	total := pendingCount + remCount
	if total == 0 {
		s.err = nil
		return nil
	}
	runCtx := ctx
	if rt := s.renderer.runtime(); rt != nil {
		runCtx = rt.context(ctx)
	}
	workers := conversionWorkers(runCtx)
	if rt := s.renderer.runtime(); rt != nil && ctx.Value(conversionPoolKey{}) == nil {
		if limit := rt.parallelism(); limit > 0 && limit < workers {
			workers = limit
		}
	}
	if workers > 1 && total >= 8 && s.renderer.reader != nil {
		if workers > total/4 {
			workers = max(1, total/4)
		}
		if workers > 1 {
			if err := s.scanAllParallel(ctx, workers, pendingCount, pageCount); err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				return err
			}
		}
	}
	for {
		more, err := s.NextContext(ctx)
		if err != nil {
			return err
		}
		if !more {
			return nil
		}
	}
}

// Infos 获取扫描结束后的字体诊断，不返回未完成的用量统计
// 返回: []FontInfo 字体诊断列表, error 错误信息
func (s *FontInfoScanner) Infos() ([]FontInfo, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.index < len(s.doc.Pages.Page) || len(s.pending) != 0 {
		return nil, fmt.Errorf("font info scan is not complete")
	}
	return s.renderer.fontInfos(s.usage)
}

// Fonts 获取OFD声明的文档及页面局部字体列表，保留不同页面资源文件的同名局部字体且不加载注解或签名
// 返回: []Font 字体列表, error 错误信息
func (r *Reader) Fonts() ([]Font, error) {
	return r.FontsContext(context.Background())
}

// FontsContext 按取消Context获取OFD声明的文档及页面局部字体列表，保留不同页面资源文件的同名局部字体且不加载注解或签名
// 入参: ctx 取消Context，nil使用后台Context
// 返回: []Font 字体列表, error 结构读取或取消错误
func (r *Reader) FontsContext(ctx context.Context) ([]Font, error) {
	entries, err := r.declaredFontsContext(ctx)
	if err != nil {
		return nil, err
	}
	fonts := make([]Font, len(entries))
	for i, entry := range entries {
		fonts[i] = entry.font
	}
	return fonts, nil
}

// FontData 读取内嵌字体，集合按声明名称和样式提取为独立字体，其他格式保留原始字节
// 入参: id 字体资源标识
// 返回: []byte 字体数据, error 资源缺失或集合解析错误
func (r *Reader) FontData(id string) ([]byte, error) {
	return r.fontData(id, false)
}

// FontFace 读取指定内嵌资源的本地化字体信息，集合按资源声明选取，不依赖系统字体
// 入参: id 字体资源标识, platform 名称表平台标识, language 名称表语言标识
// 返回: *FontFace 独立字体信息, error 资源或解析错误
func (r *Reader) FontFace(id string, platform, language uint16) (*FontFace, error) {
	font, err := r.embeddedFontDefinition(id)
	if err != nil {
		return nil, err
	}
	if font == nil || font.FontFile == "" {
		return nil, fmt.Errorf("embedded font %q not found", id)
	}
	return r.localizedFontFaceAt(*font, r.ResPath(font.FontFile), platform, language)
}

// LocalizeFontInfos 按各自包内字体路径更新内嵌字体的本地化名称，消除同名局部字体串台
// 入参: fonts 字体诊断列表, platform 名称表平台标识, language 名称表语言标识
func (r *Renderer) LocalizeFontInfos(fonts []FontInfo, platform, language uint16) {
	if r == nil || r.reader == nil {
		return
	}
	for i := range fonts {
		if !fonts[i].Embedded {
			continue
		}
		fontPath := fonts[i].fontPath
		if fontPath == "" && fonts[i].FontFile != "" {
			fontPath = r.reader.ResPath(fonts[i].FontFile)
		}
		if fontPath == "" {
			continue
		}
		font := Font{ID: fonts[i].ID, FontName: fonts[i].FontName, FamilyName: fonts[i].FamilyName, FontFile: fonts[i].FontFile, Bold: fonts[i].bold, Italic: fonts[i].italic}
		if face, err := r.reader.localizedFontFaceAt(font, fontPath, platform, language); err == nil {
			fonts[i].MatchedFace = face
		}
	}
}

// FontInfos 获取文档字体诊断信息
// 返回: []FontInfo 字体诊断列表, error 错误信息
func (r *Renderer) FontInfos() ([]FontInfo, error) {
	ctx := context.Background()
	if r != nil && r.pageContext != nil {
		ctx = r.pageContext
	}
	return r.FontInfosContext(ctx)
}

// FontInfosContext 按取消Context获取文档字体诊断信息，多核可用时并行扫描页面用量
// 入参: ctx 取消Context，nil使用后台Context
// 返回: []FontInfo 字体诊断列表, error 错误信息
func (r *Renderer) FontInfosContext(ctx context.Context) ([]FontInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil || r.reader == nil {
		return nil, fmt.Errorf("ofd renderer is not initialized")
	}
	prevCtx := r.pageContext
	r.pageContext = ctx
	defer func() { r.pageContext = prevCtx }()
	scanner, err := r.ScanFontInfos()
	if err != nil {
		return nil, err
	}
	if err := scanner.ScanAllContext(ctx); err != nil {
		return nil, err
	}
	return scanner.Infos()
}

// ScanFontInfos 创建分步字体诊断，页面读取失败的处理与FontInfos一致
// 返回: *FontInfoScanner 字体诊断扫描器, error 错误信息
func (r *Renderer) ScanFontInfos() (*FontInfoScanner, error) {
	doc, err := r.fontInfoDocument()
	if err != nil {
		return nil, err
	}
	return &FontInfoScanner{renderer: r, doc: doc, usage: make(map[string]int), pages: make([]map[string]int, len(doc.Pages.Page))}, nil
}

// DeclaredFontInfos 获取已声明字体的匹配结果，不扫描页面用量
// 返回: []FontInfo 字体诊断列表, error 错误信息
func (r *Renderer) DeclaredFontInfos() ([]FontInfo, error) {
	if r == nil || r.reader == nil {
		return nil, fmt.Errorf("ofd renderer is not initialized")
	}
	return r.fontInfos(nil)
}

// FontInfosFromPages 从页面内容获取文档字体诊断信息
// 入参: pages 页面内容列表
// 返回: []FontInfo 字体诊断列表, error 错误信息
func (r *Renderer) FontInfosFromPages(pages []*PageContent) ([]FontInfo, error) {
	if _, err := r.fontInfoDocument(); err != nil {
		return nil, err
	}
	return r.fontInfos(r.fontUsage(pages))
}

// UnmarshalXML 解析页面内容中的图层字体
// 入参: d XML解码器, start 页面起始节点
// 返回: error 错误信息
func (p *fontUsagePage) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	if start.Name.Local != "Page" {
		return fmt.Errorf("expected element type <Page> but have <%s>", start.Name.Local)
	}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		if node.Name.Local != "Content" {
			return d.Skip()
		}
		return decodeOFDChildren(d, node, func(d *xml.Decoder, layer xml.StartElement) error {
			if layer.Name.Local != "Layer" {
				return d.Skip()
			}
			return p.decodeObjects(d, layer, p.renderer.drawParamDefaults(attrValue(layer, "DrawParam"), nil))
		})
	})
}

// decodeObjects 逐个读取图元并复用字体统计规则
// 入参: d XML解码器, start 容器起始节点, defaults 默认绘制参数
// 返回: error 错误信息
func (p *fontUsagePage) decodeObjects(d *xml.Decoder, start xml.StartElement, defaults *DrawParam) error {
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		switch node.Name.Local {
		case "PageBlock":
			return p.decodeObjects(d, node, defaults)
		case "TextObject", "PathObject", "ImageObject":
			var obj fontUsageObject
			if err := d.DecodeElement(&obj, &node); err != nil {
				return err
			}
			graphic := GraphicObject{Type: node.Name.Local}
			switch node.Name.Local {
			case "TextObject":
				graphic.TextObject = &TextObject{Font: obj.Font, DrawParam: obj.DrawParam, Fill: obj.Fill, Stroke: obj.Stroke, FillColor: obj.FillColor, StrokeColor: obj.StrokeColor, Clips: obj.Clips}
			case "PathObject":
				graphic.PathObject = &PathObject{DrawParam: obj.DrawParam, Fill: obj.Fill, Stroke: obj.Stroke, FillColor: obj.FillColor, StrokeColor: obj.StrokeColor, Clips: obj.Clips}
			case "ImageObject":
				graphic.ImageObject = &ImageObject{Border: obj.Border, Clips: obj.Clips}
			}
			p.renderer.countObjectFonts(graphic, p.usage, defaults, nil)
			return nil
		}
		var layer Layer
		if err := layer.decodeObject(d, node); err != nil {
			return err
		}
		for _, obj := range layer.Objects {
			p.renderer.countObjectFonts(obj, p.usage, defaults, nil)
		}
		return nil
	})
}

// UnmarshalXML 读取标准命名空间内的字体依赖，跳过无关图元内容
// 入参: d XML解码器, start 图元起始节点
// 返回: error 解析错误
func (o *fontUsageObject) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	*o = fontUsageObject{}
	for _, attr := range start.Attr {
		if attr.Name.Space != "" {
			continue
		}
		switch attr.Name.Local {
		case "Font":
			o.Font = attr.Value
		case "DrawParam":
			o.DrawParam = attr.Value
		case "Fill":
			v, err := parseXMLBool(attr.Value)
			if err != nil {
				return err
			}
			o.Fill = &v
		case "Stroke":
			v, err := parseXMLBool(attr.Value)
			if err != nil {
				return err
			}
			o.Stroke = &v
		}
	}
	return decodeOFDChildren(d, start, func(d *xml.Decoder, node xml.StartElement) error {
		switch node.Name.Local {
		case "FillColor":
			return d.DecodeElement(&o.FillColor, &node)
		case "StrokeColor":
			return d.DecodeElement(&o.StrokeColor, &node)
		case "Clips":
			return d.DecodeElement(&o.Clips, &node)
		case "Border":
			return d.DecodeElement(&o.Border, &node)
		}
		return d.Skip()
	})
}

// isReady 判断共享字体表是否已完成完整扫描且路径大小写规则与当前一致
// 入参: ignoreCase 是否忽略路径大小写
// 返回: bool 是否可直接复用
func (s *declaredFontsStore) isReady(ignoreCase bool) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	ok := s.ready && s.ignoreCase == ignoreCase
	s.mu.Unlock()
	return ok
}

// findFont 在共享扫描完成的页面局部字体只读索引中按常数时间查找指定字体定义
// 入参: id 字体资源标识, ignoreCase 是否忽略路径大小写
// 返回: *Font 字体定义
func (s *declaredFontsStore) findFont(id string, ignoreCase bool) *Font {
	if s == nil || id == "" {
		return nil
	}
	s.mu.Lock()
	if !s.ready || s.ignoreCase != ignoreCase {
		s.mu.Unlock()
		return nil
	}
	exactFonts := s.exactFonts
	canonFonts := s.canonFonts
	s.mu.Unlock()
	exact, hasExact := exactFonts[id]
	if key := editorResourceID(id); key != "" {
		if canon, hasCanon := canonFonts[key]; hasCanon && (!hasExact || canon.order < exact.order) {
			return canon.font
		}
	}
	if hasExact {
		return exact.font
	}
	return nil
}

// get 读取共享缓存中的内嵌字体名称表，路径大小写规则不匹配时视为未命中
// 入参: key 规范化缓存键, ignoreCase 是否忽略路径大小写
// 返回: []*FontFace 字体名称列表, bool 是否命中
func (s *fontFaceStore) get(key string, ignoreCase bool) ([]*FontFace, bool) {
	if s == nil {
		return nil, false
	}
	if ignoreCase {
		key = strings.ToLower(key)
	}
	s.mu.RLock()
	if s.ignoreCase != ignoreCase || s.entries == nil {
		s.mu.RUnlock()
		return nil, false
	}
	faces, ok := s.entries[key]
	s.mu.RUnlock()
	return faces, ok
}

// put 写入共享缓存中的内嵌字体名称表
// 入参: key 规范化缓存键, faces 字体名称列表, ignoreCase 是否忽略路径大小写
func (s *fontFaceStore) put(key string, faces []*FontFace, ignoreCase bool) {
	if s == nil {
		return
	}
	if ignoreCase {
		key = strings.ToLower(key)
	}
	s.mu.Lock()
	if s.ignoreCase != ignoreCase {
		s.entries = nil
		s.ignoreCase = ignoreCase
	}
	if s.entries == nil {
		s.entries = make(map[string][]*FontFace)
	}
	s.entries[key] = faces
	s.mu.Unlock()
}

// deletePath 移除指定字体路径对应的默认及本地化名称缓存
// 入参: name 规范化字体路径或标识
func (s *fontFaceStore) deletePath(name string) {
	if s == nil || name == "" {
		return
	}
	s.mu.Lock()
	if s.entries != nil {
		target := name
		if s.ignoreCase {
			target = strings.ToLower(name)
		}
		prefix := target + "\x00"
		delete(s.entries, target)
		for key := range s.entries {
			if strings.HasPrefix(key, prefix) {
				delete(s.entries, key)
			}
		}
	}
	s.mu.Unlock()
}

// canShareFontFace 判断指定包内字体路径是否允许读写跨Fork共享名称表缓存
// 入参: name 规范化包内路径
// 返回: bool 是否可共享
func (r *Reader) canShareFontFace(name string) bool {
	if r == nil || r.sharedFontFaces == nil || name == "" {
		return false
	}
	checkOverridden := func(files map[string][]byte) bool {
		if len(files) == 0 {
			return false
		}
		if _, overridden := files[name]; overridden {
			return true
		}
		if resolved := r.resolvePackagePath(name); resolved != name {
			if _, overridden := files[resolved]; overridden {
				return true
			}
		}
		return false
	}
	if checkOverridden(r.currentFiles()) || checkOverridden(r.files) {
		return false
	}
	return true
}

// deleteCachedFontFaces 清理本地及共享字体名称表缓存中对应路径的默认与本地化条目
// 入参: name 规范化字体路径或标识
func (r *Reader) deleteCachedFontFaces(name string) {
	if r == nil || name == "" {
		return
	}
	if r.fontFaces != nil {
		if r.compatibility.IgnorePathCase {
			lower := strings.ToLower(name)
			lowerPrefix := lower + "\x00"
			for key := range r.fontFaces {
				lk := strings.ToLower(key)
				if lk == lower || strings.HasPrefix(lk, lowerPrefix) {
					delete(r.fontFaces, key)
				}
			}
		} else {
			prefix := name + "\x00"
			delete(r.fontFaces, name)
			for key := range r.fontFaces {
				if strings.HasPrefix(key, prefix) {
					delete(r.fontFaces, key)
				}
			}
		}
	}
	r.sharedFontFaces.deletePath(name)
}

// localizedFontFaceAt 按指定包内路径读取内嵌字体的本地化名称信息
// 入参: font 字体定义, fontPath 已解析的包内字体路径, platform 名称表平台标识, language 名称表语言标识
// 返回: *FontFace 独立字体信息, error 资源或解析错误
func (r *Reader) localizedFontFaceAt(font Font, fontPath string, platform, language uint16) (*FontFace, error) {
	name := cleanPackagePath(fontPath)
	key := fmt.Sprintf("%s\x00%d:%d", name, platform, language)
	shareable := r.canShareFontFace(name)
	faces, ok := r.fontFaces[key]
	if !ok && shareable {
		faces, ok = r.sharedFontFaces.get(key, r.compatibility.IgnorePathCase)
		if ok {
			if r.fontFaces == nil {
				r.fontFaces = make(map[string][]*FontFace)
			}
			r.fontFaces[key] = faces
		}
	}
	if !ok {
		data, release, err := r.readFileViewPooledContext(context.Background(), name)
		if err != nil {
			return nil, err
		}
		values, err := (FontFile{Data: data}).LocalizedFaces(platform, language)
		release()
		if err != nil {
			return nil, err
		}
		faces = make([]*FontFace, len(values))
		for index := range values {
			faces[index] = &values[index]
		}
		if r.fontFaces == nil {
			r.fontFaces = make(map[string][]*FontFace)
		}
		r.fontFaces[key] = faces
		if shareable {
			r.sharedFontFaces.put(key, faces, r.compatibility.IgnorePathCase)
		}
	}
	if len(faces) == 0 {
		return nil, fmt.Errorf("font faces empty")
	}
	names := make([][]string, len(faces))
	for index, face := range faces {
		names[index] = face.Names
	}
	face := *faces[basefont.NameIndex(names, []string{font.FontName, font.FamilyName}, font.Bold, font.Italic)]
	face.Names = slices.Clone(face.Names)
	return &face, nil
}

// declaredFontsContext 按取消Context收集文档级与页面局部资源中声明的独立字体条目，支持跨Fork并发共享
// 入参: ctx 取消Context，nil使用后台Context
// 返回: []declaredFontEntry 绑定作用域键的字体列表, error 结构读取或取消错误
func (r *Reader) declaredFontsContext(ctx context.Context) ([]declaredFontEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	doc, err := r.docStructureContext(ctx)
	if err != nil {
		return nil, err
	}
	canShare := r.declaredFonts != nil && r.liveState == nil && len(r.currentFiles()) == 0 && len(r.currentMemPages()) == 0
	var store *declaredFontsStore
	var loadingCh chan struct{}
	if canShare {
		store = r.declaredFonts
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			store.mu.Lock()
			if store.ready && store.ignoreCase == r.compatibility.IgnorePathCase {
				cached := store.entries
				store.mu.Unlock()
				r.fontResourcesRead = true
				return slices.Clone(cached), nil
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
	var scannedRes map[string]*parsedRes
	scanned := false
	if !r.fontResourcesRead || (canShare && r.forked) {
		if r.hasCandidatePageResFiles(doc) {
			if err := r.preloadPageHeadersContext(ctx, doc.Pages.Page); err != nil {
				return nil, err
			}
			for _, page := range doc.Pages.Page {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				header, err := r.readPageHeaderContext(ctx, page)
				if err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					continue
				}
				collected, resErr := r.collectPageResourcesContext(ctx, r.ResPath(page.BaseLoc), &header)
				if resErr != nil && ctx.Err() != nil {
					return nil, ctx.Err()
				}
				for _, parsed := range collected {
					if parsed != nil {
						if scannedRes == nil {
							scannedRes = make(map[string]*parsedRes)
						}
						scannedRes[cleanPackagePath(parsed.path)] = parsed
					}
				}
			}
			for _, template := range doc.CommonData.TemplatePage {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				ref := Page{BaseLoc: template.BaseLoc}
				header, err := r.readPageHeaderContext(ctx, ref)
				if err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					continue
				}
				collected, resErr := r.collectPageResourcesContext(ctx, r.ResPath(ref.BaseLoc), &header)
				if resErr != nil && ctx.Err() != nil {
					return nil, ctx.Err()
				}
				for _, parsed := range collected {
					if parsed != nil {
						if scannedRes == nil {
							scannedRes = make(map[string]*parsedRes)
						}
						scannedRes[cleanPackagePath(parsed.path)] = parsed
					}
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r.fontResourcesRead = true
		scanned = true
		if !canShare && len(scannedRes) > 0 {
			if r.resFileCache == nil {
				r.resFileCache = make(map[string]*parsedRes, len(scannedRes))
			}
			for cleanName, parsed := range scannedRes {
				if parsed != nil {
					r.resFileCache[cleanName] = parsed
				}
			}
		}
	}
	resourcesRead := r.resourcesRead
	if snap := r.activeLiveSnapshot(); snap != nil {
		resourcesRead = snap.resourcesRead
	}
	docResFiles := make(map[string]bool, len(doc.CommonData.PublicRes)+len(doc.CommonData.DocumentRes)+len(resourcesRead))
	for _, loc := range doc.CommonData.PublicRes {
		docResFiles[cleanPackagePath(r.ResPath(loc))] = true
	}
	for _, loc := range doc.CommonData.DocumentRes {
		docResFiles[cleanPackagePath(r.ResPath(loc))] = true
	}
	for name, ok := range resourcesRead {
		if ok {
			docResFiles[cleanPackagePath(name)] = true
		}
	}
	localResMap := make(map[string]*parsedRes, len(r.resFileCache)+len(scannedRes))
	for name, parsed := range r.resFileCache {
		if parsed != nil {
			cleanName := cleanPackagePath(name)
			if !docResFiles[cleanName] {
				localResMap[cleanName] = parsed
			}
		}
	}
	for cleanName, parsed := range scannedRes {
		if parsed != nil && !docResFiles[cleanName] {
			localResMap[cleanName] = parsed
		}
	}
	_, fontCache := r.currentFonts()
	seen := make(map[string]bool, len(fontCache))
	entries := make([]declaredFontEntry, 0, len(fontCache))
	addEntry := func(prefix string, font *Font) {
		if font == nil {
			return
		}
		key := prefix + "\x00" + imageResourceKey(font.ID)
		if seen[key] {
			return
		}
		seen[key] = true
		fontPath := ""
		if font.FontFile != "" {
			fontPath = r.ResPath(font.FontFile)
		}
		entries = append(entries, declaredFontEntry{key: key, fontPath: fontPath, font: *font})
	}
	for _, id := range slices.Sorted(maps.Keys(fontCache)) {
		addEntry("", fontCache[id])
	}
	localNames := slices.Sorted(maps.Keys(localResMap))
	var exactFonts map[string]declaredFontMatch
	var canonFonts map[string]declaredFontMatch
	for order, cleanName := range localNames {
		parsed := localResMap[cleanName]
		for _, id := range slices.Sorted(maps.Keys(parsed.fonts.exact)) {
			font := parsed.fonts.exact[id]
			addEntry(cleanName, font)
			if font == nil {
				continue
			}
			if exactFonts == nil {
				exactFonts = make(map[string]declaredFontMatch)
			}
			if _, exists := exactFonts[id]; !exists {
				exactFonts[id] = declaredFontMatch{order: order, font: font}
			}
			if key := editorResourceID(id); key != "" {
				if _, exists := canonFonts[key]; !exists {
					if exact, ok := parsed.fonts.exact[key]; ok && exact != nil {
						if canonFonts == nil {
							canonFonts = make(map[string]declaredFontMatch)
						}
						canonFonts[key] = declaredFontMatch{order: order, font: exact}
					} else if !parsed.fonts.ambiguous[key] {
						if canon, ok := parsed.fonts.canonical[key]; ok && canon != nil {
							if canonFonts == nil {
								canonFonts = make(map[string]declaredFontMatch)
							}
							canonFonts[key] = declaredFontMatch{order: order, font: canon}
						}
					}
				}
			}
		}
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].font.ID < entries[j].font.ID
	})
	if canShare && ctx.Err() == nil && (scanned || !r.forked) {
		store.mu.Lock()
		store.entries = slices.Clone(entries)
		store.exactFonts = exactFonts
		store.canonFonts = canonFonts
		store.ignoreCase = r.compatibility.IgnorePathCase
		store.ready = true
		store.mu.Unlock()
	}
	return entries, nil
}

// fontData 按调用方所有权读取内嵌字体，集合字体始终独立提取
// 入参: id 字体资源标识, readonly 是否允许借用只读资源
// 返回: []byte 字体数据, error 资源或集合错误
func (r *Reader) fontData(id string, readonly bool) ([]byte, error) {
	f, err := r.embeddedFontDefinition(id)
	if err != nil {
		return nil, err
	}
	if f == nil || f.FontFile == "" {
		return nil, fmt.Errorf("embedded font %q not found", id)
	}
	return r.readFontData(f, readonly)
}

// embeddedFontDefinition 按标准优先级定位含有效内嵌文件的字体定义，不被无文件外部声明遮蔽
// 入参: id 字体资源标识
// 返回: *Font 内嵌字体定义, error 结构或资源解析错误
func (r *Reader) embeddedFontDefinition(id string) (*Font, error) {
	if id == "" {
		return nil, nil
	}
	doc, err := r.docStructure()
	if err != nil {
		return nil, err
	}
	var fallback *Font
	consider := func(f *Font) bool {
		if f == nil || f.FontFile == "" {
			return false
		}
		if r.hasPackageFile(r.ResPath(f.FontFile)) {
			fallback = f
			return true
		}
		if fallback == nil {
			fallback = f
		}
		return false
	}
	if f, ok := r.docFonts.get(id); ok && consider(f) {
		return fallback, nil
	}
	if f, ok := resourceValue(r.fontCache, id); ok && consider(f) {
		return fallback, nil
	}
	for _, list := range [][]string{doc.CommonData.DocumentRes, doc.CommonData.PublicRes} {
		for _, loc := range slices.Backward(list) {
			parsed, err := r.parseResFileContext(context.Background(), r.ResPath(loc))
			if err != nil {
				return nil, err
			}
			if parsed != nil {
				if f, ok := parsed.fonts.get(id); ok && consider(f) {
					return fallback, nil
				}
			}
		}
	}
	if !r.fontResourcesRead {
		if _, err := r.declaredFontsContext(context.Background()); err != nil {
			return nil, err
		}
	}
	seenRes := make(map[string]bool)
	checkPage := func(p Page) *Font {
		hdr, err := r.readPageHeaderContext(context.Background(), p)
		if err != nil {
			return nil
		}
		pagePath := r.ResPath(p.BaseLoc)
		for _, res := range slices.Backward(hdr.PageRes) {
			resFull := cleanPackagePath(resolveResourcePath(pagePath, "", res))
			if resFull == "" || resFull == "." || seenRes[resFull] {
				continue
			}
			seenRes[resFull] = true
			parsed := r.resFileCache[resFull]
			if parsed == nil && r.resFiles != nil {
				parsed, _ = r.resFiles.get(resFull)
			}
			if parsed == nil {
				parsed, _ = r.parseResFileContext(context.Background(), resFull)
			}
			if parsed != nil {
				if f, ok := parsed.fonts.get(id); ok && consider(f) {
					return fallback
				}
			}
		}
		return nil
	}
	for _, p := range doc.Pages.Page {
		if hit := checkPage(p); hit != nil {
			return hit, nil
		}
	}
	for _, tpl := range doc.CommonData.TemplatePage {
		if hit := checkPage(Page{BaseLoc: tpl.BaseLoc}); hit != nil {
			return hit, nil
		}
	}
	for _, name := range slices.Sorted(maps.Keys(r.resFileCache)) {
		if seenRes[cleanPackagePath(name)] {
			continue
		}
		if parsed := r.resFileCache[name]; parsed != nil {
			if f, ok := parsed.fonts.get(id); ok && consider(f) {
				return fallback, nil
			}
		}
	}
	return fallback, nil
}

// readFontData 按指定字体定义与调用方所有权读取内嵌字体，集合字体独立提取
// 入参: f 字体定义, readonly 是否允许借用只读资源
// 返回: []byte 字体数据, error 资源或集合错误
func (r *Reader) readFontData(f *Font, readonly bool) ([]byte, error) {
	if f == nil || f.FontFile == "" {
		return nil, fmt.Errorf("embedded font not found")
	}
	read := r.readFile
	if readonly {
		read = r.readFileView
	}
	data, err := read(r.ResPath(f.FontFile))
	if err != nil {
		return nil, err
	}
	if bytes.HasPrefix(data, []byte("ttcf")) {
		index := basefont.CollectionIndex(data, []string{f.FontName, f.FamilyName}, f.Bold, f.Italic)
		extracted, extErr := extractCollectionFontCached(data, index)
		if extErr != nil {
			return nil, extErr
		}
		if !readonly {
			return slices.Clone(extracted), nil
		}
		return extracted, nil
	}
	return data, nil
}

// fontDefinition 按文档级优先查找已加载的字体，未命中时兼容已解析局部资源
// 入参: id 字体资源标识
// 返回: *Font 字体定义，未找到或别名冲突时为nil
func (r *Reader) fontDefinition(id string) *Font {
	if id == "" {
		return nil
	}
	if font, ok := r.docFonts.get(id); ok && font != nil {
		return font
	}
	if font, ok := resourceValue(r.fontCache, id); ok && font != nil {
		return font
	}
	for _, name := range slices.Sorted(maps.Keys(r.resFileCache)) {
		if font, ok := r.resFileCache[name].fonts.get(id); ok && font != nil {
			return font
		}
	}
	if r.declaredFonts != nil && len(r.files) == 0 && len(r.memPages) == 0 {
		if font := r.declaredFonts.findFont(id, r.compatibility.IgnorePathCase); font != nil {
			return font
		}
	}
	return nil
}

// embeddedFontFace 按资源缓存内嵌字体名称并返回独立副本，不解析字形轮廓
// 入参: of OFD字体定义
// 返回: *FontFace 字体信息, error 资源读取错误
func (r *Reader) embeddedFontFace(of Font) (*FontFace, error) {
	return r.embeddedFontFaceAt(of, r.ResPath(of.FontFile))
}

// embeddedFontFaceAt 按指定包内字体路径读取并缓存内嵌字体名称，单次解压同步提取默认与常用中文名称表
// 入参: of OFD字体定义, fontPath 已解析的包内字体文件路径
// 返回: *FontFace 字体信息, error 资源读取错误
func (r *Reader) embeddedFontFaceAt(of Font, fontPath string) (*FontFace, error) {
	name := cleanPackagePath(fontPath)
	shareable := r.canShareFontFace(name)
	faces, ok := r.fontFaces[name]
	if !ok && shareable {
		faces, ok = r.sharedFontFaces.get(name, r.compatibility.IgnorePathCase)
		if ok {
			if r.fontFaces == nil {
				r.fontFaces = make(map[string][]*FontFace)
			}
			r.fontFaces[name] = faces
		}
	}
	if !ok {
		data, release, err := r.readFileViewPooledContext(context.Background(), name)
		if err != nil {
			return nil, err
		}
		decoded, decErr := decodeFontContainer(data)
		if decErr != nil {
			release()
			return nil, decErr
		}
		count, cntErr := basefont.FileCount(decoded)
		if cntErr != nil {
			release()
			return nil, cntErr
		}
		if count <= 0 {
			release()
			return nil, fmt.Errorf("font faces empty")
		}
		faces = make([]*FontFace, count)
		zhFaces := make([]*FontFace, count)
		zhComplete := true
		validFaces := 0
		var firstErr error
		for index := range faces {
			tables, tblErr := basefont.FileTables(decoded, index)
			if tblErr != nil {
				zhComplete = false
				if firstErr == nil {
					firstErr = tblErr
				}
				continue
			}
			validFaces++
			info := FontFace(basefont.TableFaceInfo(tables, index, 0xffff, 0xffff))
			faces[index] = &info
			if zhComplete {
				zhInfo := FontFace(basefont.TableFaceInfo(tables, index, 3, 0x0804))
				if zhInfo.FullName != "" {
					zhFaces[index] = &zhInfo
				} else {
					zhComplete = false
				}
			}
		}
		release()
		if validFaces == 0 {
			if firstErr != nil {
				return nil, firstErr
			}
			return nil, fmt.Errorf("invalid embedded font %q", name)
		}
		if r.fontFaces == nil {
			r.fontFaces = make(map[string][]*FontFace)
		}
		r.fontFaces[name] = faces
		if shareable {
			r.sharedFontFaces.put(name, faces, r.compatibility.IgnorePathCase)
		}
		if zhComplete {
			zhKey := name + "\x003:2052"
			r.fontFaces[zhKey] = zhFaces
			if shareable {
				r.sharedFontFaces.put(zhKey, zhFaces, r.compatibility.IgnorePathCase)
			}
		}
	}
	if len(faces) == 0 {
		return nil, fmt.Errorf("font faces empty")
	}
	names := make([][]string, len(faces))
	for index, face := range faces {
		if face != nil {
			names[index] = face.Names
		}
	}
	index := basefont.NameIndex(names, []string{of.FontName, of.FamilyName}, of.Bold, of.Italic)
	if faces[index] == nil {
		return nil, fmt.Errorf("invalid embedded font %q", name)
	}
	face := *faces[index]
	face.Names = slices.Clone(face.Names)
	return &face, nil
}

// hasCandidatePageResFiles 通过包内文件目录快筛是否存在潜在页面局部资源文件，无候选时免扫全书页头
// 入参: doc 当前文档结构
// 返回: bool 是否需要扫描页面头部查找PageRes
func (r *Reader) hasCandidatePageResFiles(doc *Document) bool {
	if r == nil || doc == nil || len(r.currentMemPages()) != 0 || len(r.memPages) != 0 || r.compatibility.IgnorePathCase {
		return true
	}
	files := r.currentFiles()
	enc := r.encryptedSource()
	if r.archiveEntryCount() == 0 && len(r.fileNames) == 0 && len(files) == 0 && enc == nil {
		return true
	}
	pageCount := len(doc.Pages.Page) + len(doc.CommonData.TemplatePage)
	if pageCount < 16 {
		return true
	}
	fixed := make(map[string]struct{}, len(doc.CommonData.PublicRes)+len(doc.CommonData.DocumentRes)+8)
	markFixed := func(loc string) {
		if clean := cleanPackagePath(loc); clean != "" && clean != "." {
			fixed[clean] = struct{}{}
		}
	}
	markFixed("OFD.xml")
	markFixed(r.documentRoot)
	for _, loc := range doc.CommonData.PublicRes {
		markFixed(r.ResPath(loc))
	}
	for _, loc := range doc.CommonData.DocumentRes {
		markFixed(r.ResPath(loc))
	}
	if loc := strings.TrimSpace(doc.Annotations); loc != "" {
		markFixed(r.ResPath(loc))
	}
	if loc := strings.TrimSpace(doc.Signatures); loc != "" {
		markFixed(r.ResPath(loc))
	}
	if loc := strings.TrimSpace(doc.Attachments.Path); loc != "" {
		markFixed(r.ResPath(loc))
	}
	if loc := strings.TrimSpace(doc.CustomTags.Path); loc != "" {
		markFixed(r.ResPath(loc))
	}
	if loc := strings.TrimSpace(doc.Extensions.Path); loc != "" {
		markFixed(r.ResPath(loc))
	}
	rootDir := strings.TrimPrefix(strings.ReplaceAll(r.rootDir, "\\", "/"), "/")
	if r.fastZip != nil && r.zip == nil && enc == nil && len(r.fileNames) == 0 && len(files) == 0 && r.fastZip.fileCount() > 0 {
		seen := make([]uint64, (r.fastZip.fileCount()+63)/64)
		markPageIdx := func(loc string) {
			name := resPathFast(r, rootDir, loc)
			if !isCleanValidPackagePath(name) {
				name = cleanPackagePath(name)
			}
			if idx, ok := r.fastZip.lookup(name); ok {
				seen[idx>>6] |= 1 << (idx & 63)
			}
		}
		for _, page := range doc.Pages.Page {
			markPageIdx(page.BaseLoc)
		}
		for _, tpl := range doc.CommonData.TemplatePage {
			markPageIdx(tpl.BaseLoc)
		}
		for idx := range r.fastZip.fileCount() {
			if seen[idx>>6]&(1<<(idx&63)) != 0 {
				continue
			}
			name := r.fastZip.name(idx)
			if _, ok := fixed[name]; ok {
				continue
			}
			if !isKnownBinaryPackageExt(name) {
				return true
			}
		}
		return false
	}
	if r.zip != nil && enc == nil && len(r.fileNames) == 0 && len(files) == 0 && len(r.fileIndex) > 0 {
		seen := make([]uint64, (len(r.zip.File)+63)/64)
		markPageIdx := func(loc string) {
			name := resPathFast(r, rootDir, loc)
			if !isCleanValidPackagePath(name) {
				name = cleanPackagePath(name)
			}
			if idx, ok := r.fileIndex[name]; ok {
				seen[idx>>6] |= 1 << (idx & 63)
			}
		}
		for _, page := range doc.Pages.Page {
			markPageIdx(page.BaseLoc)
		}
		for _, tpl := range doc.CommonData.TemplatePage {
			markPageIdx(tpl.BaseLoc)
		}
		for name, idx := range r.fileIndex {
			if seen[idx>>6]&(1<<(idx&63)) != 0 {
				continue
			}
			if _, ok := fixed[name]; ok {
				continue
			}
			if !isKnownBinaryPackageExt(name) {
				return true
			}
		}
		return false
	}
	known := make(map[string]struct{}, pageCount+len(fixed))
	for k := range fixed {
		known[k] = struct{}{}
	}
	mark := func(loc string) {
		if clean := cleanPackagePath(loc); clean != "" && clean != "." {
			known[clean] = struct{}{}
		}
	}
	for _, page := range doc.Pages.Page {
		mark(resPathFast(r, rootDir, page.BaseLoc))
	}
	for _, tpl := range doc.CommonData.TemplatePage {
		mark(resPathFast(r, rootDir, tpl.BaseLoc))
	}
	checkName := func(raw string) bool {
		clean := raw
		if !isCleanValidPackagePath(clean) {
			clean = cleanPackagePath(raw)
		}
		if clean == "" || clean == "." {
			return false
		}
		if _, exists := known[clean]; exists {
			return false
		}
		return !isKnownBinaryPackageExt(clean)
	}
	foundCandidate := false
	r.forEachArchivePath(func(name string) bool {
		if checkName(name) {
			foundCandidate = true
			return false
		}
		return true
	})
	if foundCandidate {
		return true
	}
	for name := range r.fileNames {
		if checkName(name) {
			return true
		}
	}
	for name := range files {
		if checkName(name) {
			return true
		}
	}
	if enc != nil {
		for _, name := range enc.names() {
			if checkName(name) {
				return true
			}
		}
	}
	return false
}

// fontInfoDocument 获取字体诊断文档结构
// 返回: *Document 文档结构, error 错误信息
func (r *Renderer) fontInfoDocument() (*Document, error) {
	if r == nil || r.reader == nil {
		return nil, fmt.Errorf("ofd renderer is not initialized")
	}
	doc, err := r.reader.docStructureContext(r.outputContext())
	if err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, fmt.Errorf("ofd document is not opened")
	}
	return doc, nil
}

// fontInfos 获取文档字体诊断信息
// 入参: usage 字体使用次数
// 返回: []FontInfo 字体诊断列表, error 错误信息
func (r *Renderer) fontInfos(usage map[string]int) ([]FontInfo, error) {
	entries, err := r.reader.declaredFontsContext(r.outputContext())
	if err != nil {
		return nil, err
	}
	infos := make([]FontInfo, 0, len(entries)+len(usage))
	for _, entry := range entries {
		info := r.fontInfo(entry.font, entry.fontPath)
		info.Used = usage[entry.key]
		infos = append(infos, info)
	}
	for _, id := range slices.Sorted(maps.Keys(usage)) {
		used := usage[id]
		if used <= 0 || strings.Contains(id, "\x00") {
			continue
		}
		info := r.fontInfo(Font{ID: id}, "")
		info.FontName, info.Used = id, used
		info.Detail = "字体资源未被声明"
		if info.Status == FontStatusFallback {
			info.Detail += "，使用外部字体回退"
		}
		infos = append(infos, info)
	}
	sort.SliceStable(infos, func(i, j int) bool {
		if infos[i].Used == 0 && infos[j].Used > 0 {
			return false
		}
		if infos[i].Used > 0 && infos[j].Used == 0 {
			return true
		}
		return infos[i].ID < infos[j].ID
	})
	return infos, nil
}

// fontInfo 按条目自身的包内字体路径获取字体诊断信息
// 入参: font 字体定义, fontPath 已解析的包内字体文件路径
// 返回: FontInfo 字体诊断信息
func (r *Renderer) fontInfo(font Font, fontPath string) FontInfo {
	info := FontInfo{
		ID:         font.ID,
		FontName:   font.FontName,
		FamilyName: font.FamilyName,
		Charset:    font.Charset,
		FontFile:   font.FontFile,
		Embedded:   font.FontFile != "",
	}
	if info.Embedded {
		if fontPath == "" {
			fontPath = r.reader.ResPath(font.FontFile)
		}
		info.fontPath = fontPath
		info.bold = font.Bold
		info.italic = font.Italic
		face, err := r.reader.embeddedFontFaceAt(font, fontPath)
		if err == nil {
			info.Status = FontStatusEmbedded
			info.Matched = path.Base(fontPath)
			info.MatchedFace = face
			info.Detail = "使用内嵌字体文件"
		} else {
			info.Status = FontStatusMissing
			if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "file not found") {
				info.Detail = "内嵌字体文件缺失"
			} else {
				info.Detail = "内嵌字体文件损坏"
			}
		}
		return info
	}
	if r.backends.Fonts != nil {
		if source, metrics := r.fontSourceMatch(r.backends.Fonts, font.ID, &font, false); metrics != nil {
			var face FontFace
			var faceOK bool
			if typed, ok := metrics.(*sfntFontMetrics); ok {
				if _, _, resolvedFace, faceErr := typed.resolvedWrite(); faceErr == nil {
					face = resolvedFace
					faceOK = true
				}
			} else if data, err := r.readFontSource(source, &font); err == nil {
				if faces, faceErr := (FontFile{Data: data}).Faces(); faceErr == nil && len(faces) != 0 {
					face = faces[0]
					faceOK = true
				}
			}
			if faceOK {
				face.Index = source.face
				info.Matched = source.name
				info.MatchedFace = &face
				if source.exact {
					info.Status = FontStatusMatched
					info.Detail = "使用外部字体文件"
				} else {
					info.Status = FontStatusFallback
					info.Detail = "使用外部字体回退"
				}
				return info
			}
		}
	}
	info.Status = FontStatusMissing
	info.Detail = "可用字体文件缺失"
	return info
}

// fontUsage 统计文档字体使用次数
// 入参: pages 页面内容列表
// 返回: map[string]int 字体使用次数
func (r *Renderer) fontUsage(pages []*PageContent) map[string]int {
	usage := make(map[string]int)
	for _, page := range pages {
		if page != nil {
			r.countPageFonts(page, usage)
		}
	}
	return usage
}

// readPageFontUsageContext 按取消Context读取页面及绑定模板的字体用量并隔离局部资源作用域
// 入参: ctx 取消Context, page 页面引用
// 返回: map[string]int 字体使用次数, error 错误信息
func (r *Renderer) readPageFontUsageContext(ctx context.Context, page Page) (map[string]int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pagePath := r.reader.ResPath(page.BaseLoc)
	cleanPath := r.reader.resolvePackagePath(pagePath)
	if memPage := r.reader.currentMemPages()[cleanPath]; memPage != nil {
		restore := r.bindPageResources(memPage)
		usage := make(map[string]int)
		for _, layer := range memPage.Content.Layer {
			r.countLayerFonts(layer, usage)
		}
		if err := r.countAnnotationFonts(ctx, page.ID, usage); err != nil {
			restore()
			return nil, err
		}
		restore()
		for _, ref := range memPage.Template {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if tpl := r.loadTemplate(ref.TemplateID); tpl != nil {
				r.countTemplateFonts(tpl, usage)
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return usage, nil
	}
	data, release, err := r.reader.readFileViewPooledContext(ctx, pagePath)
	if err != nil {
		return nil, err
	}
	header, hasHeader := r.reader.cachedPageHeader(cleanPath)
	var hdrErr error
	if !hasHeader && (bytes.Contains(data, []byte("PageRes")) || bytes.Contains(data, []byte("Template"))) {
		header, hdrErr = parsePageHeaderReaderContext(ctx, bytes.NewReader(data))
		if hdrErr != nil && (errors.Is(hdrErr, context.Canceled) || errors.Is(hdrErr, context.DeadlineExceeded) || ctx.Err() != nil) {
			release()
			return nil, hdrErr
		}
		if hdrErr == nil {
			r.reader.storePageHeader(cleanPath, header)
		}
	}
	var pageRes []*parsedRes
	if hdrErr == nil && len(header.PageRes) > 0 {
		var resErr error
		pageRes, resErr = r.reader.collectPageResourcesContext(ctx, pagePath, &header)
		if resErr != nil && (errors.Is(resErr, context.Canceled) || errors.Is(resErr, context.DeadlineExceeded) || ctx.Err() != nil) {
			release()
			return nil, resErr
		}
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	restore := r.bindParsedResources(pageRes)
	var usage map[string]int
	fastOK := false
	if !r.hasPatternDrawParam() && !bytes.Contains(data, []byte("Pattern")) && !bytes.Contains(data, []byte("CompositeObject")) && !bytes.Contains(data, []byte("<!DOCTYPE")) {
		usage, fastOK = r.scanSimplePageTextFonts(ctx, data)
	}
	if !fastOK {
		if err := ctx.Err(); err != nil {
			release()
			restore()
			return nil, err
		}
		content := fontUsagePage{renderer: r, usage: make(map[string]int)}
		decErr := xml.NewDecoder(bytes.NewReader(data)).Decode(&content)
		if err := ctx.Err(); err != nil {
			release()
			restore()
			return nil, err
		}
		if decErr != nil {
			release()
			restore()
			return nil, decErr
		}
		usage = content.usage
	}
	release()
	if err := ctx.Err(); err != nil {
		restore()
		return nil, err
	}
	if err := r.countAnnotationFonts(ctx, page.ID, usage); err != nil {
		restore()
		return nil, err
	}
	restore()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if hdrErr == nil {
		for _, ref := range header.Template {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if tpl := r.loadTemplate(ref.TemplateID); tpl != nil {
				r.countTemplateFonts(tpl, usage)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return usage, nil
}

// cachedPageHeader 从阅读器本地或共享页头缓存中查询已解析页面头部
// 入参: cleanPath 规范化包内路径
// 返回: PageContent 页面头部, bool 是否命中
func (r *Reader) cachedPageHeader(cleanPath string) (PageContent, bool) {
	if content, ok := r.pageHeaderCache[cleanPath]; ok {
		return content, true
	}
	fileData, inFiles := r.currentFiles()[cleanPath]
	return r.pageHeaders.get(cleanPath, fileData, inFiles)
}

// storePageHeader 将已解析页面头部写入共享页头缓存
// 入参: cleanPath 规范化包内路径, content 页面头部
func (r *Reader) storePageHeader(cleanPath string, content PageContent) {
	if r.pageHeaders == nil {
		r.pageHeaders = &pageHeaderStore{items: make(map[string]pageHeaderEntry)}
	}
	fileData, inFiles := r.currentFiles()[cleanPath]
	var source []byte
	if inFiles {
		source = fileData
	}
	r.pageHeaders.put(cleanPath, content, source)
}

// scanAllParallel 使用多个只读Fork渲染器并行扫描全部待统计页面并按页序确定性归并
// 入参: ctx 取消Context, workers 并行度, pendingCount 待重算页数, pageCount 文档总页数
// 返回: error 取消或派生失败错误
func (s *FontInfoScanner) scanAllParallel(ctx context.Context, workers, pendingCount, pageCount int) error {
	if _, err := s.renderer.reader.declaredFontsContext(ctx); err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil) {
		s.err = err
		return err
	}
	forked := make([]*Renderer, 0, workers)
	closeWorkers := func() {
		for _, worker := range forked {
			_ = worker.Close()
		}
	}
	for range workers {
		worker, err := s.renderer.Fork(ctx)
		if err != nil {
			closeWorkers()
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				s.err = err
			}
			return err
		}
		forked = append(forked, worker)
	}
	defer closeWorkers()
	remCount := pageCount - s.index
	targets := make([]int, 0, pendingCount+remCount)
	targets = append(targets, s.pending...)
	for i := s.index; i < pageCount; i++ {
		targets = append(targets, i)
	}
	type pageScanOut struct {
		usage map[string]int
		ok    bool
	}
	results := make([]pageScanOut, len(targets))
	chunkSize := 16
	if len(targets) > 1024 {
		chunkSize = 128
	}
	scanCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var next atomic.Int64
	var cancelMu sync.Mutex
	var cancelErr error
	var wg sync.WaitGroup
	for _, worker := range forked {
		wg.Add(1)
		go func(wr *Renderer) {
			defer wg.Done()
			for {
				if scanCtx.Err() != nil {
					return
				}
				start := int(next.Add(int64(chunkSize))) - chunkSize
				if start >= len(targets) {
					return
				}
				end := min(start+chunkSize, len(targets))
				for pos := start; pos < end; pos++ {
					counts, err := wr.readPageFontUsageContext(scanCtx, s.doc.Pages.Page[targets[pos]])
					if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || scanCtx.Err() != nil) {
						cancelMu.Lock()
						if cancelErr == nil {
							if ctx.Err() != nil {
								cancelErr = ctx.Err()
							} else {
								cancelErr = err
							}
						}
						cancelMu.Unlock()
						cancel()
						return
					}
					if err == nil {
						results[pos] = pageScanOut{usage: counts, ok: true}
					}
				}
			}
		}(worker)
	}
	wg.Wait()
	if cancelErr != nil || ctx.Err() != nil {
		if cancelErr == nil {
			cancelErr = ctx.Err()
		}
		s.err = cancelErr
		return cancelErr
	}
	s.err = nil
	for pos := 0; pos < pendingCount; pos++ {
		pageIdx := targets[pos]
		for id, count := range s.pages[pageIdx] {
			s.usage[id] -= count
			if s.usage[id] == 0 {
				delete(s.usage, id)
			}
		}
		s.pages[pageIdx] = nil
		if results[pos].ok {
			s.pages[pageIdx] = results[pos].usage
			for id, count := range results[pos].usage {
				s.usage[id] += count
			}
		}
	}
	s.pending = nil
	for pos := pendingCount; pos < len(targets); pos++ {
		pageIdx := targets[pos]
		if results[pos].ok {
			s.pages[pageIdx] = results[pos].usage
			for id, count := range results[pos].usage {
				s.usage[id] += count
			}
		}
	}
	s.index = pageCount
	return nil
}

// hasPatternDrawParam 检查当前文档及页面作用域内的绘制参数是否包含底纹单元
// 返回: bool 是否存在含Pattern的DrawParam
func (r *Renderer) hasPatternDrawParam() bool {
	hasPattern := func(params map[string]*DrawParam) bool {
		for _, dp := range params {
			if dp != nil && (dp.FillColor != nil && dp.FillColor.Pattern != nil || dp.StrokeColor != nil && dp.StrokeColor.Pattern != nil) {
				return true
			}
		}
		return false
	}
	if hasPattern(r.drawParams) {
		return true
	}
	if r.reader != nil {
		if _, params := r.reader.currentDrawParams(); hasPattern(params) {
			return true
		}
	}
	for _, res := range r.pageResources {
		if res != nil && hasPattern(res.drawParams.exact) {
			return true
		}
	}
	return false
}

// scanSimplePageTextFonts 零反射字节级扫描常规页面的TextObject字体引用，遇特殊结构返回false以回退标准解码
// 入参: ctx 取消Context, data 页面XML原文
// 返回: map[string]int 字体使用次数, bool 是否完成快速扫描
func (r *Renderer) scanSimplePageTextFonts(ctx context.Context, data []byte) (map[string]int, bool) {
	n := len(data)
	i := 0
	if n >= 3 && data[0] == 0xef && data[1] == 0xbb && data[2] == 0xbf {
		i = 3
	}
	var stackBuf [32]fontScanTag
	stack := stackBuf[:0]
	var prefixBuf [4][]byte
	prefixes := prefixBuf[:0]
	rootSeen := false
	usage := make(map[string]int)
	var lastFontBytes []byte
	var lastUsageKey string
	tagCount := 0
	hasPrefix := func(p []byte) bool {
		for _, item := range prefixes {
			if bytes.Equal(item, p) {
				return true
			}
		}
		return false
	}
	for i < n {
		rel := bytes.IndexByte(data[i:], '<')
		if rel < 0 {
			if len(stack) == 0 && bytes.IndexFunc(data[i:], func(c rune) bool { return c != ' ' && c != '\t' && c != '\r' && c != '\n' }) >= 0 {
				return nil, false
			}
			break
		}
		if len(stack) == 0 && rel > 0 {
			for k := i; k < i+rel; k++ {
				c := data[k]
				if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
					return nil, false
				}
			}
		}
		i += rel
		if i+1 >= n {
			return nil, false
		}
		next := data[i+1]
		if next == '?' {
			end := bytes.Index(data[i+2:], []byte("?>"))
			if end < 0 {
				return nil, false
			}
			i += 2 + end + 2
			continue
		}
		if next == '!' {
			if i+4 <= n && data[i+2] == '-' && data[i+3] == '-' {
				end := bytes.Index(data[i+4:], []byte("-->"))
				if end < 0 {
					return nil, false
				}
				i += 4 + end + 3
				continue
			}
			if i+9 <= n && bytes.Equal(data[i+2:i+9], []byte("[CDATA[")) {
				end := bytes.Index(data[i+9:], []byte("]]>"))
				if end < 0 {
					return nil, false
				}
				i += 9 + end + 3
				continue
			}
			return nil, false
		}
		tagCount++
		if tagCount&255 == 0 && ctx.Err() != nil {
			return nil, false
		}
		if next == '/' {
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
				return nil, false
			}
			prefix, local, ok := splitXMLByteName(name)
			top := stack[len(stack)-1]
			if !ok || !bytes.Equal(prefix, top.prefix) || !bytes.Equal(local, top.local) {
				return nil, false
			}
			stack = stack[:len(stack)-1]
			i = pos + 1
			continue
		}
		nameStart := i + 1
		pos := nameStart
		for pos < n && !isXMLByteSpace(data[pos]) && data[pos] != '>' && data[pos] != '/' {
			pos++
		}
		if pos == nameStart || pos >= n {
			return nil, false
		}
		prefix, local, ok := splitXMLByteName(data[nameStart:pos])
		if !ok {
			return nil, false
		}
		if bytes.Equal(local, []byte("Text")) {
			return nil, false
		}
		depth := len(stack)
		isRoot := depth == 0
		if isRoot {
			if rootSeen || !bytes.Equal(local, []byte("Page")) {
				return nil, false
			}
			rootSeen = true
		}
		parentInScope := depth > 0 && stack[depth-1].inScope
		isTextObj := parentInScope && depth >= 3 && bytes.Equal(local, []byte("TextObject"))
		isPathObj := parentInScope && depth >= 3 && bytes.Equal(local, []byte("PathObject"))
		isImageObj := parentInScope && depth >= 3 && bytes.Equal(local, []byte("ImageObject"))
		isPageBlock := parentInScope && depth >= 3 && bytes.Equal(local, []byte("PageBlock"))
		if parentInScope && depth >= 3 && !isTextObj && !isPathObj && !isImageObj && !isPageBlock {
			return nil, false
		}
		var fontVal []byte
		selfClose := false
		for {
			for pos < n && isXMLByteSpace(data[pos]) {
				pos++
			}
			if pos >= n {
				return nil, false
			}
			if data[pos] == '>' {
				pos++
				break
			}
			if data[pos] == '/' {
				if pos+1 >= n || data[pos+1] != '>' {
					return nil, false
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
				return nil, false
			}
			for pos < n && isXMLByteSpace(data[pos]) {
				pos++
			}
			if pos >= n || data[pos] != '=' {
				return nil, false
			}
			pos++
			for pos < n && isXMLByteSpace(data[pos]) {
				pos++
			}
			if pos >= n || (data[pos] != '"' && data[pos] != '\'') {
				return nil, false
			}
			quote := data[pos]
			pos++
			valStart := pos
			valEnd := bytes.IndexByte(data[valStart:], quote)
			if valEnd < 0 {
				return nil, false
			}
			attrVal := data[valStart : valStart+valEnd]
			pos = valStart + valEnd + 1
			if bytes.Equal(attrName, []byte("xmlns")) {
				if !isRoot || hasXMLSpecialAttrByte(attrVal) || classifyOFDNamespace(string(attrVal)) == ofdXMLUnknown {
					return nil, false
				}
				continue
			}
			if len(attrName) > 6 && bytes.Equal(attrName[:6], []byte("xmlns:")) {
				if !isRoot || hasXMLSpecialAttrByte(attrVal) || classifyOFDNamespace(string(attrVal)) == ofdXMLUnknown {
					return nil, false
				}
				p := attrName[6:]
				if !hasPrefix(p) {
					if len(prefixes) >= len(prefixBuf) {
						return nil, false
					}
					prefixes = append(prefixes, p)
				}
				continue
			}
			if isTextObj {
				if bytes.Equal(attrName, []byte("Font")) {
					if hasXMLSpecialAttrByte(attrVal) {
						return nil, false
					}
					fontVal = attrVal
				} else if bytes.Equal(attrName, []byte("Fill")) || bytes.Equal(attrName, []byte("Stroke")) {
					if !isSimpleXMLBoolBytes(attrVal) {
						return nil, false
					}
				}
			} else if isPathObj {
				if bytes.Equal(attrName, []byte("Fill")) || bytes.Equal(attrName, []byte("Stroke")) {
					if !isSimpleXMLBoolBytes(attrVal) {
						return nil, false
					}
				}
			}
		}
		if len(prefix) != 0 && !hasPrefix(prefix) {
			return nil, false
		}
		if isTextObj && len(fontVal) != 0 {
			if bytes.Equal(fontVal, lastFontBytes) {
				usage[lastUsageKey]++
			} else {
				lastFontBytes = fontVal
				lastUsageKey = r.scopedFontUsageKey(string(fontVal))
				usage[lastUsageKey]++
			}
		}
		if !selfClose {
			nextInScope := false
			switch depth {
			case 0:
				nextInScope = true
			case 1:
				nextInScope = bytes.Equal(local, []byte("Content"))
			case 2:
				nextInScope = parentInScope && bytes.Equal(local, []byte("Layer"))
			default:
				nextInScope = isPageBlock
			}
			stack = append(stack, fontScanTag{prefix: prefix, local: local, inScope: nextInScope})
		}
		i = pos
	}
	if !rootSeen || len(stack) != 0 {
		return nil, false
	}
	return usage, true
}

// countPageFonts 统计页面及其实际绑定模板的字体使用次数
// 入参: page 页面内容, usage 字体使用次数
func (r *Renderer) countPageFonts(page *PageContent, usage map[string]int) {
	restore := r.bindPageResources(page)
	for _, layer := range page.Content.Layer {
		r.countLayerFonts(layer, usage)
	}
	_ = r.countAnnotationFonts(r.outputContext(), page.ID, usage)
	restore()
	for _, ref := range page.Template {
		if tpl := r.loadTemplate(ref.TemplateID); tpl != nil {
			r.countTemplateFonts(tpl, usage)
		}
	}
}

// countTemplateFonts 绑定模板页自身局部资源作用域并统计其图层字体使用次数
// 入参: tpl 模板页面内容, usage 字体使用次数
func (r *Renderer) countTemplateFonts(tpl *PageContent, usage map[string]int) {
	defer r.bindParsedResources(tpl.pageResources)()
	for _, layer := range tpl.Content.Layer {
		r.countLayerFonts(layer, usage)
	}
}

// countAnnotationFonts 按取消Context统计页面注释中的字体使用次数
// 入参: ctx 取消Context, pageID 页面标识, usage 字体使用次数
// 返回: error 取消或超时错误
func (r *Renderer) countAnnotationFonts(ctx context.Context, pageID string, usage map[string]int) error {
	if r.renderAnnotations && r.reader != nil {
		if ctx == nil {
			ctx = r.outputContext()
		}
		annots, err := r.reader.pageAnnotationsContext(ctx, pageID)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				return err
			}
			return nil
		}
		for _, annot := range annots {
			if err := ctx.Err(); err != nil {
				return err
			}
			if r.printing && annot.Print != nil && !*annot.Print {
				continue
			}
			if annot.Visible != nil && !*annot.Visible {
				continue
			}
			for obj := range annot.Appearance.objects() {
				r.countObjectFonts(*obj, usage, nil, nil)
			}
		}
	}
	return nil
}

// countLayerFonts 统计图层字体使用次数
// 入参: layer 图层, usage 字体使用次数
func (r *Renderer) countLayerFonts(layer Layer, usage map[string]int) {
	defaults := r.drawParamDefaults(layer.DrawParam, nil)
	if len(layer.Objects) > 0 {
		for _, obj := range layer.Objects {
			r.countObjectFonts(obj, usage, defaults, nil)
		}
		return
	}
	for i := range layer.TextObject {
		r.countObjectFonts(GraphicObject{Type: "TextObject", TextObject: &layer.TextObject[i]}, usage, defaults, nil)
	}
	for i := range layer.PathObject {
		r.countObjectFonts(GraphicObject{Type: "PathObject", PathObject: &layer.PathObject[i]}, usage, defaults, nil)
	}
	for i := range layer.ImageObject {
		r.countObjectFonts(GraphicObject{Type: "ImageObject", ImageObject: &layer.ImageObject[i]}, usage, defaults, nil)
	}
	for _, obj := range layer.CompositeObject {
		r.countCompositeFonts(obj, usage, defaults, nil)
	}
	r.countPageBlockFonts(layer.PageBlock, usage, defaults)
}

// countPageBlockFonts 递归统计页块中的字体使用次数
// 入参: blocks 页块列表, usage 字体使用次数, defaults 默认绘制参数
func (r *Renderer) countPageBlockFonts(blocks []PageBlock, usage map[string]int, defaults *DrawParam) {
	for _, block := range blocks {
		if len(block.Objects) > 0 {
			for _, obj := range block.Objects {
				r.countObjectFonts(obj, usage, defaults, nil)
			}
			continue
		}
		for i := range block.TextObject {
			r.countObjectFonts(GraphicObject{Type: "TextObject", TextObject: &block.TextObject[i]}, usage, defaults, nil)
		}
		for i := range block.PathObject {
			r.countObjectFonts(GraphicObject{Type: "PathObject", PathObject: &block.PathObject[i]}, usage, defaults, nil)
		}
		for i := range block.ImageObject {
			r.countObjectFonts(GraphicObject{Type: "ImageObject", ImageObject: &block.ImageObject[i]}, usage, defaults, nil)
		}
		for _, obj := range block.CompositeObject {
			r.countCompositeFonts(obj, usage, defaults, nil)
		}
		r.countPageBlockFonts(block.PageBlock, usage, defaults)
	}
}

// countObjectFonts 统计图元字体使用次数
// 入参: obj 图元对象, usage 字体使用次数, defaults 默认绘制参数, visited 当前引用路径
func (r *Renderer) countObjectFonts(obj GraphicObject, usage map[string]int, defaults *DrawParam, visited *fontUsageReferences) {
	var fill *FillColor
	var stroke *StrokeColor
	var shouldFill, shouldStroke bool
	switch obj.Type {
	case "TextObject":
		text := obj.TextObject
		defaults = r.drawParamDefaults(text.DrawParam, defaults)
		r.countTextFont(*text, usage)
		fill, stroke = text.FillColor, text.StrokeColor
		shouldFill = text.Fill == nil || *text.Fill
		shouldStroke = text.Stroke != nil && *text.Stroke
	case "PathObject":
		path := obj.PathObject
		r.countClipFonts(path.Clips, usage)
		defaults = r.drawParamDefaults(path.DrawParam, defaults)
		fill, stroke = path.FillColor, path.StrokeColor
		shouldFill = path.Fill != nil && *path.Fill
		shouldStroke = path.Stroke == nil || *path.Stroke
	case "ImageObject":
		r.countClipFonts(obj.ImageObject.Clips, usage)
		if border := obj.ImageObject.Border; border != nil && (border.LineWidth == nil || *border.LineWidth != 0) {
			r.countPatternFonts((*FillColor)(border.BorderColor), usage, visited)
		}
		return
	case "CompositeObject":
		r.countCompositeFonts(*obj.CompositeObject, usage, defaults, visited)
		return
	}
	if defaults != nil {
		if fill == nil {
			fill = defaults.FillColor
		}
		if stroke == nil {
			stroke = defaults.StrokeColor
		}
	}
	if shouldFill {
		r.countPatternFonts(fill, usage, visited)
	}
	if shouldStroke {
		r.countPatternFonts((*FillColor)(stroke), usage, visited)
	}
}

// countCompositeFonts 统计复合图元字体使用次数
// 入参: obj 复合图元对象, usage 字体使用次数, defaults 默认绘制参数, visited 当前引用路径
func (r *Renderer) countCompositeFonts(obj CompositeObject, usage map[string]int, defaults *DrawParam, visited *fontUsageReferences) {
	r.countClipFonts(obj.Clips, usage)
	defaults = r.compositeObjectDefaults(obj, defaults)
	if obj.ResourceID == "" {
		return
	}
	ref := r.compositeDefinition(obj.ResourceID)
	if ref == nil {
		return
	}
	if visited == nil {
		visited = &fontUsageReferences{}
	}
	if visited.composites[ref] {
		return
	}
	if visited.composites == nil {
		visited.composites = make(map[*CompositeGraphicUnit]bool)
	}
	visited.composites[ref] = true
	defer delete(visited.composites, ref)
	for object := range ref.objects() {
		r.countObjectFonts(object, usage, defaults, visited)
	}
}

// countPatternFonts 统计底纹单元字体使用次数
// 入参: fill 填充或描边颜色, usage 字体使用次数, visited 当前引用路径
func (r *Renderer) countPatternFonts(fill *FillColor, usage map[string]int, visited *fontUsageReferences) {
	if fill == nil || fill.Pattern == nil {
		return
	}
	if visited == nil {
		visited = &fontUsageReferences{}
	}
	if visited.patterns[fill.Pattern] {
		return
	}
	if visited.patterns == nil {
		visited.patterns = make(map[*Pattern]bool)
	}
	visited.patterns[fill.Pattern] = true
	defer delete(visited.patterns, fill.Pattern)
	for obj := range fill.Pattern.CellContent.objects() {
		r.countObjectFonts(obj, usage, nil, visited)
	}
}

// scopedFontUsageKey 按当前页面局部资源优先的作用域解析字体统计键
// 入参: id 字体引用标识
// 返回: string 绑定声明文件的作用域键或未声明原始标识
func (r *Renderer) scopedFontUsageKey(id string) string {
	if r.reader == nil || id == "" {
		return id
	}
	for i := len(r.pageResources) - 1; i >= 0; i-- {
		if font, ok := r.pageResources[i].fonts.get(id); ok && font != nil {
			return cleanPackagePath(r.pageResources[i].path) + "\x00" + imageResourceKey(font.ID)
		}
	}
	if font, ok := r.reader.docFonts.get(id); ok && font != nil {
		return "\x00" + imageResourceKey(font.ID)
	}
	if font, ok := resourceValue(r.reader.fontCache, id); ok && font != nil {
		return "\x00" + imageResourceKey(font.ID)
	}
	return id
}

// countTextFont 统计文本字体使用次数
// 入参: text 文本对象, usage 字体使用次数
func (r *Renderer) countTextFont(text TextObject, usage map[string]int) {
	if fontID := r.textObjectFontID(text); fontID != "" {
		usage[r.scopedFontUsageKey(fontID)]++
	}
	r.countClipFonts(text.Clips, usage)
}

// countClipFonts 统计裁剪文字字体使用次数
// 入参: clips 裁剪区域集合, usage 字体使用次数
func (r *Renderer) countClipFonts(clips *Clips, usage map[string]int) {
	if clips == nil {
		return
	}
	for _, clip := range clips.Clip {
		for _, area := range clip.Area {
			for _, text := range area.Text {
				r.countTextFont(text, usage)
			}
		}
	}
}
